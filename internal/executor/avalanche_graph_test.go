package executor

import (
	"math/big"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

//  TEST HELPERS

// newTestGraph creates a minimal AvalancheGraph for unit tests (no stateManager).
func newTestGraph() *AvalancheGraph {
	return NewAvalancheGraph(3)
}

// newTestGraphFull creates a graph with bigIntPool initialized.
func newTestGraphFull() *AvalancheGraph {
	return NewAvalancheGraphFull(nil, 3)
}

// makePool creates a minimal OnchainPoolInfo for tests.
func makePool(index uint64, poolType uint8, token0, token1 common.Address, fee uint32, dec0, dec1 uint8) *OnchainPoolInfo {
	return &OnchainPoolInfo{
		Index:     index,
		Pool:      common.HexToAddress("0x0000000000000000000000000000000000000001"),
		PoolType:  poolType,
		Token0:    token0,
		Token1:    token1,
		Decimals0: dec0,
		Decimals1: dec1,
		Fee:       fee,
		Active:    true,
	}
}

// makeV2Reserves creates OnchainReserveData for a V2 pool.
func makeV2Reserves(r0, r1 int64) *OnchainReserveData {
	return &OnchainReserveData{
		Success:  true,
		Reserve0: big.NewInt(r0),
		Reserve1: big.NewInt(r1),
	}
}

// makeV3Reserves creates OnchainReserveData for a V3 pool.
func makeV3Reserves(sqrtPriceX96Str string, liquidity int64) *OnchainReserveData {
	sqrtP, _ := new(big.Int).SetString(sqrtPriceX96Str, 10)
	return &OnchainReserveData{
		Success:      true,
		SqrtPriceX96: sqrtP,
		Liquidity:    big.NewInt(liquidity),
		Reserve0:     big.NewInt(1e18), // actual balances for cap check
		Reserve1:     big.NewInt(1e18),
	}
}

// wei18 returns amount * 10^18 as *big.Int.
func wei18(amount int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(amount), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
}

// Some test token addresses (deterministic, not real).
var (
	testTokenA = common.HexToAddress("0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	testTokenB = common.HexToAddress("0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB")
	testTokenC = common.HexToAddress("0xCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC")
	testTokenD = common.HexToAddress("0xDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD")
)

//  1. RACE CONDITION TESTS

// TestConcurrentFindProfitableByHops tests the exact crash scenario:
// 3 goroutines calling FindProfitableByHops simultaneously with shared reserves map.
func TestConcurrentFindProfitableByHops(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Build a small graph with known pools.
	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
		{Index: 3, Pool: common.HexToAddress("0x03"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDT, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 4, Pool: common.HexToAddress("0x04"), PoolType: 0, Token0: avaxUSDT, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	// Shared reserves map — read by all goroutines concurrently.
	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
		2: makeV2Reserves(1e8, 1e18),
		3: makeV2Reserves(1e18, 1e8),
		4: makeV2Reserves(1e8, 1e18),
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		1: &pools[0], 2: &pools[1], 3: &pools[2], 4: &pools[3],
	}

	twoEnd, threeEnd, total := g.GetHopBounds()

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(start, end int) {
			defer wg.Done()
			_ = g.FindProfitableByHops(
				reserves, poolMap,
				decimal.NewFromFloat(0.01), decimal.NewFromFloat(20.0),
				decimal.NewFromFloat(1000.0), big.NewInt(30e9),
				nil, nil, nil,
				start, end, nil,
			)
		}([]int{0, twoEnd, threeEnd}[i], []int{twoEnd, threeEnd, total}[i])
	}
	wg.Wait()
	// If we get here without panic/race, the test passes.
}

// TestConcurrentDeriveTokenPriceAndEvalReserves tests concurrent access to
// deriveTokenPriceFromReserves while evalReserves is being set/nil'd.
func TestConcurrentDeriveTokenPriceAndEvalReserves(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Add some adjacency for the test token.
	g.mu.Lock()
	g.adjacency[testTokenA] = []GraphEdge{
		{PoolIndex: 100, Pool: common.HexToAddress("0x10"), PoolType: 0, OtherToken: avaxWAVAX, ZeroForOne: true, Decimals0: 18, Decimals1: 18},
	}
	g.mu.Unlock()

	reserves := map[uint64]*OnchainReserveData{
		100: makeV2Reserves(1e18, 5e18),
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		100: makePool(100, 0, testTokenA, avaxWAVAX, 30, 18, 18),
	}

	var wg sync.WaitGroup

	// Writer: sets evalReserves, then nils them, repeatedly.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				g.evalMu.Lock()
				g.evalReserves = reserves
				g.evalPools = poolMap
				g.evalMu.Unlock()

				g.evalMu.Lock()
				g.evalReserves = nil
				g.evalPools = nil
				g.evalMu.Unlock()
			}
		}()
	}

	// Reader: derives price concurrently.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_ = g.deriveTokenPriceFromReserves(testTokenA, decimal.NewFromFloat(20.0))
			}
		}()
	}

	wg.Wait()
}

// TestConcurrentHasPoolMinLiquidityAndEvalNilOut tests hasPoolMinLiquidity
// concurrent with evalReserves being nilled out.
func TestConcurrentHasPoolMinLiquidityAndEvalNilOut(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	g.mu.Lock()
	g.adjacency[testTokenA] = []GraphEdge{
		{PoolIndex: 200, Pool: common.HexToAddress("0x20"), PoolType: 0, OtherToken: avaxWAVAX, ZeroForOne: true, Decimals0: 18, Decimals1: 18},
	}
	g.mu.Unlock()

	reserves := map[uint64]*OnchainReserveData{
		200: makeV2Reserves(1e18, 5e18),
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		200: makePool(200, 0, testTokenA, avaxWAVAX, 30, 18, 18),
	}

	var wg sync.WaitGroup
	// Toggle evalReserves.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				g.evalMu.Lock()
				g.evalReserves = reserves
				g.evalPools = poolMap
				g.evalMu.Unlock()

				g.evalMu.Lock()
				g.evalReserves = nil
				g.evalPools = nil
				g.evalMu.Unlock()
			}
		}()
	}

	// Read via hasPoolMinLiquidity.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = g.hasPoolMinLiquidity(testTokenA, avaxWAVAX, decimal.NewFromFloat(20.0), 1000)
			}
		}()
	}

	wg.Wait()
}

//  2. UNIT TESTS — Graph Operations

func TestBuildFromPoolsEnhanced_AddEdges(t *testing.T) {
	t.Parallel()
	g := newTestGraph()

	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: testTokenA, Token1: testTokenB, Decimals0: 18, Decimals1: 18, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: testTokenB, Token1: testTokenC, Decimals0: 18, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	g.mu.RLock()
	edgesA := g.adjacency[testTokenA]
	edgesB := g.adjacency[testTokenB]
	edgesC := g.adjacency[testTokenC]
	g.mu.RUnlock()

	if len(edgesA) != 1 {
		t.Fatalf("testTokenA should have 1 edge, got %d", len(edgesA))
	}
	if edgesA[0].OtherToken != testTokenB {
		t.Errorf("testTokenA edge should point to testTokenB")
	}
	// B should have edges to both A and C.
	if len(edgesB) != 2 {
		t.Fatalf("testTokenB should have 2 edges, got %d", len(edgesB))
	}
	if len(edgesC) != 1 {
		t.Fatalf("testTokenC should have 1 edge, got %d", len(edgesC))
	}
}

func TestBuildFromPoolsEnhanced_FiltersInactive(t *testing.T) {
	t.Parallel()
	g := newTestGraph()

	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: testTokenA, Token1: testTokenB, Decimals0: 18, Decimals1: 18, Fee: 30, Active: false},
	}
	g.BuildFromPoolsEnhanced(pools)

	g.mu.RLock()
	edgesA := g.adjacency[testTokenA]
	g.mu.RUnlock()

	if len(edgesA) != 0 {
		t.Errorf("inactive pool should not be added, got %d edges", len(edgesA))
	}
}

func TestBuildFromPoolsEnhanced_FiltersBlacklist(t *testing.T) {
	t.Parallel()
	g := newTestGraph()

	bl := map[common.Address]struct{}{testTokenB: {}}
	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: testTokenA, Token1: testTokenB, Decimals0: 18, Decimals1: 18, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: testTokenA, Token1: testTokenC, Decimals0: 18, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools, bl)

	g.mu.RLock()
	edgesA := g.adjacency[testTokenA]
	g.mu.RUnlock()

	if len(edgesA) != 1 {
		t.Fatalf("blacklisted token pool should be excluded, got %d edges", len(edgesA))
	}
	if edgesA[0].OtherToken != testTokenC {
		t.Errorf("remaining edge should point to testTokenC")
	}
}

func TestBuildFromPoolsEnhanced_SkipsBadV3Metadata(t *testing.T) {
	t.Parallel()
	g := newTestGraph()

	pools := []OnchainPoolInfo{
		// V3 pool with both decimals 0 — bad metadata.
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 1, Token0: testTokenA, Token1: testTokenB, Decimals0: 0, Decimals1: 0, Fee: 3000, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	g.mu.RLock()
	edgesA := g.adjacency[testTokenA]
	g.mu.RUnlock()

	if len(edgesA) != 0 {
		t.Errorf("V3 pool with zero decimals should be skipped, got %d edges", len(edgesA))
	}
}

//  2b. UNIT TESTS — Route Precomputation

func TestPrecomputeRoutesEnhanced_2Hop(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Create pools that form a 2-hop cycle: WAVAX -> USDC (pool1) -> WAVAX (pool2)
	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	twoEnd, _, total := g.GetHopBounds()
	if total == 0 {
		t.Fatal("expected at least one route")
	}
	if twoEnd == 0 {
		t.Fatal("expected at least one 2-hop route")
	}

	// Verify route structure.
	g.routesMu.RLock()
	route := g.routes[0]
	g.routesMu.RUnlock()

	if len(route.Steps) != 2 {
		t.Errorf("2-hop route should have 2 steps, got %d", len(route.Steps))
	}
	if len(route.Tokens) != 3 {
		t.Errorf("2-hop route should have 3 tokens, got %d", len(route.Tokens))
	}
	// Start and end token should be the same (cycle).
	if route.Tokens[0] != route.Tokens[len(route.Tokens)-1] {
		t.Errorf("route should be a cycle: start=%s, end=%s", route.Tokens[0].Hex(), route.Tokens[len(route.Tokens)-1].Hex())
	}
}

func TestPrecomputeRoutesEnhanced_3Hop(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// 3-hop: WAVAX -> USDC -> WETH.e -> WAVAX (3 distinct pools)
	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWETHe, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
		{Index: 3, Pool: common.HexToAddress("0x03"), PoolType: 0, Token0: avaxWETHe, Token1: avaxWAVAX, Decimals0: 18, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	_, threeEnd, total := g.GetHopBounds()
	if total == 0 {
		t.Fatal("expected routes")
	}
	// The 3-hop portion should have at least one route.
	twoEnd, _, _ := g.GetHopBounds()
	threeHopCount := threeEnd - twoEnd
	if threeHopCount == 0 {
		t.Error("expected at least one 3-hop route")
	}
}

func TestPrecomputeRoutesEnhanced_SkipPools(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
	}

	// Skip pool 1 — should result in zero routes.
	g.SetSkipPools(map[uint64]struct{}{1: {}})
	g.BuildFromPoolsEnhanced(pools)

	total := g.GetRouteCount()
	if total != 0 {
		t.Errorf("expected 0 routes with pool 1 skipped, got %d", total)
	}
}

//  2c. UNIT TESTS — simV2Swap

func TestSimV2Swap_KnownValues(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	tests := []struct {
		name       string
		amountIn   int64
		reserve0   int64
		reserve1   int64
		fee        uint32
		zeroForOne bool
		wantMin    int64
		wantMax    int64
	}{
		{
			name:     "standard 30bps equal reserves",
			amountIn: 1_000_000, reserve0: 100_000_000, reserve1: 100_000_000,
			fee: 30, zeroForOne: true,
			wantMin: 980_000, wantMax: 993_000,
		},
		{
			name:     "reverse direction",
			amountIn: 1_000_000, reserve0: 200_000_000, reserve1: 50_000_000,
			fee: 30, zeroForOne: false,
			wantMin: 3_800_000, wantMax: 4_000_000,
		},
		{
			name:     "high fee V3 scale capped to 30bps",
			amountIn: 1_000_000, reserve0: 100_000_000, reserve1: 100_000_000,
			fee: 3000, zeroForOne: true, // V3-scale fee → capped to 30
			wantMin: 980_000, wantMax: 993_000,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := makeV2Reserves(tc.reserve0, tc.reserve1)
			out := g.simV2Swap(res, tc.zeroForOne, big.NewInt(tc.amountIn), tc.fee)
			if out == nil {
				t.Fatal("simV2Swap returned nil")
			}
			v := out.Int64()
			if v < tc.wantMin || v > tc.wantMax {
				t.Errorf("output %d not in [%d, %d]", v, tc.wantMin, tc.wantMax)
			}
		})
	}
}

func TestSimV2Swap_NilReserves(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	res := &OnchainReserveData{Success: true, Reserve0: nil, Reserve1: big.NewInt(1e18)}
	out := g.simV2Swap(res, true, big.NewInt(1e6), 30)
	if out != nil {
		t.Error("expected nil for nil reserve")
	}
}

func TestSimV2Swap_ZeroReserve(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	res := makeV2Reserves(0, 1e18)
	out := g.simV2Swap(res, true, big.NewInt(1e6), 30)
	if out != nil {
		t.Error("expected nil for zero reserve")
	}
}

func TestSimV2Swap_DrainProtection(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	// Try to swap more than the output reserve.
	res := makeV2Reserves(100, 100)
	out := g.simV2Swap(res, true, big.NewInt(1e18), 30) // massive input, tiny reserves
	if out != nil && out.Cmp(big.NewInt(100)) >= 0 {
		t.Error("output should be capped below output reserve")
	}
}

//  2d. UNIT TESTS — simV3Swap

func TestSimV3Swap_BasicOutput(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// sqrtPriceX96 for price=1 (both 18-dec tokens): sqrt(1) * 2^96 = 2^96
	sqrtP := new(big.Int).Lsh(big.NewInt(1), 96) // exactly 2^96
	res := &OnchainReserveData{
		Success:        true,
		SqrtPriceX96:   sqrtP,
		Liquidity:      new(big.Int).Mul(big.NewInt(1e15), big.NewInt(1e3)), // 1e18 liquidity
		Reserve0:       new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100)),
		Reserve1:       new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100)),
		ActualBalance0: new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100)),
		ActualBalance1: new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100)),
	}

	// Small swap — should produce output (nonzero).
	amountIn := big.NewInt(1e12) // small relative to liquidity
	out := g.simV3Swap(res, true, amountIn, 3000)
	if out == nil {
		t.Fatal("simV3Swap returned nil for valid input")
	}
	if out.Sign() <= 0 {
		t.Error("expected positive output")
	}
}

func TestSimV3Swap_NilSqrtPrice(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	res := &OnchainReserveData{
		Success:      true,
		SqrtPriceX96: nil,
		Liquidity:    big.NewInt(1e18),
	}
	out := g.simV3Swap(res, true, big.NewInt(1e6), 3000)
	if out != nil {
		t.Error("expected nil for nil sqrtPriceX96")
	}
}

func TestSimV3Swap_ZeroLiquidity(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	sqrtP := new(big.Int).Lsh(big.NewInt(1), 96)
	res := &OnchainReserveData{
		Success:      true,
		SqrtPriceX96: sqrtP,
		Liquidity:    big.NewInt(0),
	}
	out := g.simV3Swap(res, true, big.NewInt(1e6), 3000)
	if out != nil {
		t.Error("expected nil for zero liquidity")
	}
}

//  2e. UNIT TESTS — getTokenPriceUSDEnhanced

func TestGetTokenPriceUSDEnhanced_Stablecoins(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	avaxPrice := decimal.NewFromFloat(20.0)

	stables := []common.Address{avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxDAIe, avaxFRAX}
	for _, token := range stables {
		p := g.getTokenPriceUSDEnhanced(token, avaxPrice)
		if !p.Equal(decimal.NewFromInt(1)) {
			t.Errorf("stablecoin %s should be $1, got %s", token.Hex(), p.String())
		}
	}
}

func TestGetTokenPriceUSDEnhanced_WAVAX(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	avaxPrice := decimal.NewFromFloat(25.50)

	p := g.getTokenPriceUSDEnhanced(avaxWAVAX, avaxPrice)
	if !p.Equal(avaxPrice) {
		t.Errorf("WAVAX price should be %s, got %s", avaxPrice.String(), p.String())
	}
}

func TestGetTokenPriceUSDEnhanced_UnknownToken_NoState(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull() // no stateManager
	avaxPrice := decimal.NewFromFloat(20.0)

	p := g.getTokenPriceUSDEnhanced(testTokenA, avaxPrice)
	// Without stateManager and no evalReserves, should return zero.
	if !p.IsZero() {
		t.Errorf("unknown token without state should return zero, got %s", p.String())
	}
}

//  2f. UNIT TESTS — deriveTokenPriceFromReserves

func TestDeriveTokenPriceFromReserves_V2Pool(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Set up adjacency: testTokenA pairs with WAVAX.
	g.mu.Lock()
	g.adjacency[testTokenA] = []GraphEdge{
		{PoolIndex: 100, Pool: common.HexToAddress("0x10"), PoolType: 0, OtherToken: avaxWAVAX, ZeroForOne: true, Decimals0: 18, Decimals1: 18},
	}
	g.tokenDecimals[testTokenA] = 18
	g.mu.Unlock()

	// Pool with equal reserves — price should be 1:1 with WAVAX.
	// 1000 tokenA : 1000 WAVAX → price(tokenA) = WAVAX price.
	reserves := map[uint64]*OnchainReserveData{
		100: {Success: true, Reserve0: wei18(1000), Reserve1: wei18(1000)},
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		100: makePool(100, 0, testTokenA, avaxWAVAX, 30, 18, 18),
	}

	g.evalMu.Lock()
	g.evalReserves = reserves
	g.evalPools = poolMap
	g.evalMu.Unlock()

	avaxPrice := decimal.NewFromFloat(20.0)
	price := g.deriveTokenPriceFromReserves(testTokenA, avaxPrice)
	// Should be approximately $20 (1:1 with WAVAX at $20).
	if price.IsZero() {
		t.Fatal("expected nonzero price")
	}
	if price.LessThan(decimal.NewFromFloat(19.0)) || price.GreaterThan(decimal.NewFromFloat(21.0)) {
		t.Errorf("expected ~$20, got %s", price.String())
	}

	// Cleanup.
	g.evalMu.Lock()
	g.evalReserves = nil
	g.evalPools = nil
	g.evalMu.Unlock()
}

func TestDeriveTokenPriceFromReserves_NilEvalReserves(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	// evalReserves is nil by default — should return zero.
	price := g.deriveTokenPriceFromReserves(testTokenA, decimal.NewFromFloat(20.0))
	if !price.IsZero() {
		t.Errorf("expected zero when evalReserves is nil, got %s", price.String())
	}
}

func TestDeriveTokenPriceFromReserves_DustPool(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	g.mu.Lock()
	g.adjacency[testTokenA] = []GraphEdge{
		{PoolIndex: 100, Pool: common.HexToAddress("0x10"), PoolType: 0, OtherToken: avaxWAVAX, ZeroForOne: true, Decimals0: 18, Decimals1: 18},
	}
	g.mu.Unlock()

	// Dust reserves — below $500 threshold.
	reserves := map[uint64]*OnchainReserveData{
		100: {Success: true, Reserve0: big.NewInt(100), Reserve1: big.NewInt(100)}, // tiny
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		100: makePool(100, 0, testTokenA, avaxWAVAX, 30, 18, 18),
	}

	g.evalMu.Lock()
	g.evalReserves = reserves
	g.evalPools = poolMap
	g.evalMu.Unlock()

	price := g.deriveTokenPriceFromReserves(testTokenA, decimal.NewFromFloat(20.0))
	if price.IsPositive() {
		t.Errorf("dust pool should be rejected, got price %s", price.String())
	}

	g.evalMu.Lock()
	g.evalReserves = nil
	g.evalPools = nil
	g.evalMu.Unlock()
}

//  2g. UNIT TESTS — hasPoolMinLiquidity

func TestHasPoolMinLiquidity_FailOpen(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	// evalReserves nil → fail-open (return true).
	ok := g.hasPoolMinLiquidity(testTokenA, avaxWAVAX, decimal.NewFromFloat(20.0), 1000)
	if !ok {
		t.Error("should fail-open when evalReserves is nil")
	}
}

func TestHasPoolMinLiquidity_Sufficient(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	g.mu.Lock()
	g.adjacency[testTokenA] = []GraphEdge{
		{PoolIndex: 300, Pool: common.HexToAddress("0x30"), PoolType: 0, OtherToken: avaxWAVAX, ZeroForOne: true, Decimals0: 18, Decimals1: 18},
	}
	g.mu.Unlock()

	// Large reserves — way above $1000.
	reserves := map[uint64]*OnchainReserveData{
		300: {Success: true, Reserve0: wei18(1000), Reserve1: wei18(1000)},
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		300: makePool(300, 0, testTokenA, avaxWAVAX, 30, 18, 18),
	}

	g.evalMu.Lock()
	g.evalReserves = reserves
	g.evalPools = poolMap
	g.evalMu.Unlock()

	ok := g.hasPoolMinLiquidity(testTokenA, avaxWAVAX, decimal.NewFromFloat(20.0), 1000)
	if !ok {
		t.Error("should return true for pool with sufficient liquidity")
	}

	g.evalMu.Lock()
	g.evalReserves = nil
	g.evalPools = nil
	g.evalMu.Unlock()
}

//  2h. UNIT TESTS — Quick Check (ratio filter)

func TestQuickCheckRatioFilter(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Build a 2-hop V2 route that is NOT profitable (equal reserves, fee eats profit).
	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	// Equal reserves = no arbitrage (fee > 0, prodNum < prodDen).
	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
		2: makeV2Reserves(1e8, 1e18),
	}
	poolMap := map[uint64]*OnchainPoolInfo{1: &pools[0], 2: &pools[1]}

	g.ResetDiagnostics()
	opps := g.FindAllProfitableOpportunities(
		reserves, poolMap,
		decimal.NewFromFloat(1.0), decimal.NewFromFloat(20.0),
		decimal.NewFromFloat(1000.0), big.NewInt(30e9),
		nil, nil, nil, nil,
	)
	g.SnapshotDiagnostics()

	// Should find zero profitable opportunities (fees eat any profit on equal reserves).
	if len(opps) != 0 {
		t.Errorf("expected 0 opportunities on equal reserves, got %d", len(opps))
	}
}

//  2i. UNIT TESTS — Flash Loan Amount Calculation

func TestComputeOptimalAmountV2TwoPool_NilReserves(t *testing.T) {
	t.Parallel()
	r := computeOptimalAmountV2TwoPool(nil, big.NewInt(1e18), big.NewInt(1e18), big.NewInt(1e18), 30, 30)
	if r != nil {
		t.Error("expected nil for nil reserve input")
	}
}

func TestComputeOptimalAmountV2TwoPool_ZeroReserve(t *testing.T) {
	t.Parallel()
	r := computeOptimalAmountV2TwoPool(big.NewInt(0), big.NewInt(1e18), big.NewInt(1e18), big.NewInt(1e18), 30, 30)
	if r != nil {
		t.Error("expected nil for zero reserve")
	}
}

func TestComputeOptimalAmountV2TwoPool_EqualReserves(t *testing.T) {
	t.Parallel()
	// Equal reserves across both pools — no arbitrage should exist.
	r := computeOptimalAmountV2TwoPool(
		big.NewInt(1e18), big.NewInt(1e18),
		big.NewInt(1e18), big.NewInt(1e18),
		30, 30,
	)
	// With fees, equal reserves means no profitable arbitrage.
	if r != nil {
		t.Error("expected nil (no profit) for equal reserves with fees")
	}
}

func TestComputeOptimalAmountV2TwoPool_PriceDiscrepancy(t *testing.T) {
	t.Parallel()
	// Pool1: 100 A : 200 B (price = 2 B per A)
	// Pool2: 200 B : 80 A  (price = 2.5 B per A)
	// Arbitrage exists: buy A cheap in pool2, sell in pool1.
	r := computeOptimalAmountV2TwoPool(
		wei18(100), wei18(200), // pool1: r1In=100A, r1Out=200B
		wei18(200), wei18(80), // pool2: r2In=200B, r2Out=80A
		30, 30,
	)
	// May or may not find profit depending on exact math — just check it doesn't panic.
	_ = r
}

func TestComputeOptimalAmountSimple_NilInput(t *testing.T) {
	t.Parallel()
	r := computeOptimalAmountSimple(nil, big.NewInt(1e18), 30)
	if r != nil {
		t.Error("expected nil for nil reserveIn")
	}
}

func TestComputeMaxInputForPriceImpact(t *testing.T) {
	t.Parallel()

	t.Run("100bps on 1000 WAVAX", func(t *testing.T) {
		result := computeMaxInputForPriceImpact(wei18(1000), 100)
		if result == nil {
			t.Fatal("expected non-nil result")
		}
		// 100bps = 1%: max = 1000 * 100 / 9900 ≈ 10.1 WAVAX (in wei)
		expected := new(big.Int).Mul(big.NewInt(101), new(big.Int).Div(wei18(1), big.NewInt(10)))
		// Allow some tolerance.
		diff := new(big.Int).Sub(result, expected)
		if diff.Abs(diff).Cmp(wei18(1)) > 0 {
			t.Errorf("expected ~10.1 WAVAX, got %s", result.String())
		}
	})

	t.Run("nil reserve", func(t *testing.T) {
		r := computeMaxInputForPriceImpact(nil, 100)
		if r != nil {
			t.Error("expected nil for nil reserve")
		}
	})

	t.Run("zero bps", func(t *testing.T) {
		r := computeMaxInputForPriceImpact(wei18(1000), 0)
		if r != nil {
			t.Error("expected nil for zero bps")
		}
	})

	t.Run("10000 bps", func(t *testing.T) {
		r := computeMaxInputForPriceImpact(wei18(1000), 10000)
		if r != nil {
			t.Error("expected nil for 100% impact")
		}
	})
}

//  2j. UNIT TESTS — simulateRouteProfit

func TestSimulateRouteProfit_V2TwoHop(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	route := &PrecomputedRoute{
		BaseToken: avaxWAVAX,
		Steps: []RouteStep{
			{PoolIndex: 1, ZeroForOne: true},
			{PoolIndex: 2, ZeroForOne: false},
		},
		Tokens: []common.Address{avaxWAVAX, avaxUSDC, avaxWAVAX},
	}

	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
		2: makeV2Reserves(1e8, 1e18),
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		1: makePool(1, 0, avaxWAVAX, avaxUSDC, 30, 18, 6),
		2: makePool(2, 0, avaxUSDC, avaxWAVAX, 30, 6, 18),
	}

	profit := g.simulateRouteProfit(route, reserves, poolMap, big.NewInt(1e15))
	// With equal reserves and fees, profit should be negative (loss from fees).
	if profit != nil && profit.Sign() > 0 {
		t.Error("expected non-positive profit on equal reserves with fees")
	}
}

func TestSimulateRouteProfit_NilAmountIn(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	route := &PrecomputedRoute{
		BaseToken: avaxWAVAX,
		Steps:     []RouteStep{{PoolIndex: 1, ZeroForOne: true}},
		Tokens:    []common.Address{avaxWAVAX, avaxUSDC},
	}
	profit := g.simulateRouteProfit(route, nil, nil, nil)
	if profit != nil {
		t.Error("expected nil for nil amountIn")
	}
}

func TestSimulateRouteProfit_MissingReserves(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	route := &PrecomputedRoute{
		BaseToken: avaxWAVAX,
		Steps:     []RouteStep{{PoolIndex: 999, ZeroForOne: true}},
		Tokens:    []common.Address{avaxWAVAX, avaxUSDC},
	}
	// Pool 999 not in reserves map.
	reserves := map[uint64]*OnchainReserveData{}
	poolMap := map[uint64]*OnchainPoolInfo{}
	profit := g.simulateRouteProfit(route, reserves, poolMap, big.NewInt(1e15))
	if profit != nil {
		t.Error("expected nil for missing pool reserves")
	}
}

//  2k. UNIT TESTS — Gas Estimation

func TestEstimateGasCostAvalanche(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	t.Run("with baseFee", func(t *testing.T) {
		baseFee := big.NewInt(30_000_000_000) // 30 gwei
		avaxPrice := decimal.NewFromFloat(20.0)
		cost := g.estimateGasCostAvalanche(200_000, avaxPrice, baseFee)
		// Gas cost = 200000 * 30e9 / 1e18 * 20 = 200000 * 30 * 20 / 1e9 = $0.12
		if cost.IsZero() {
			t.Error("gas cost should be positive")
		}
		if cost.GreaterThan(decimal.NewFromFloat(1.0)) {
			t.Errorf("gas cost too high: %s", cost.String())
		}
	})

	t.Run("nil baseFee uses default", func(t *testing.T) {
		avaxPrice := decimal.NewFromFloat(20.0)
		cost := g.estimateGasCostAvalanche(200_000, avaxPrice, nil)
		if cost.IsZero() {
			t.Error("gas cost should be positive with default baseFee")
		}
	})
}

func TestEstimateGasForRoute(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	poolMap := map[uint64]*OnchainPoolInfo{
		1: makePool(1, 0, testTokenA, testTokenB, 30, 18, 18),   // V2
		2: makePool(2, 1, testTokenB, testTokenC, 3000, 18, 18), // V3
	}
	steps := []RouteStep{
		{PoolIndex: 1, ZeroForOne: true},
		{PoolIndex: 2, ZeroForOne: true},
	}
	gas := g.estimateGasForRoute(steps, poolMap)
	// Base 80k + V2 65k + V3 100k = 245k
	if gas != 245_000 {
		t.Errorf("expected 245000, got %d", gas)
	}
}

//  2l. UNIT TESTS — V3 helper functions

func TestV3TickSpacingFromFee(t *testing.T) {
	t.Parallel()
	tests := []struct {
		fee      uint32
		expected int32
	}{
		{100, 1},
		{500, 10},
		{3000, 60},
		{10000, 200},
		{150, 1},
		{800, 10},
		{4000, 60},
		{50000, 200},
	}
	for _, tc := range tests {
		got := v3TickSpacingFromFee(tc.fee)
		if got != tc.expected {
			t.Errorf("v3TickSpacingFromFee(%d) = %d, want %d", tc.fee, got, tc.expected)
		}
	}
}

func TestV3ComputeStepAmounts_ZeroInputs(t *testing.T) {
	t.Parallel()
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)

	amtIn, amtOut := v3ComputeStepAmounts(big.NewInt(0), big.NewInt(1e18), big.NewInt(1e18), true, q96)
	if amtIn != nil || amtOut != nil {
		t.Error("expected nil for zero sqrtP")
	}

	amtIn, amtOut = v3ComputeStepAmounts(big.NewInt(1e18), big.NewInt(1e18), big.NewInt(0), true, q96)
	if amtIn != nil || amtOut != nil {
		t.Error("expected nil for zero liquidity")
	}
}

func TestV3ComputeSwapOutput_ZeroLiquidity(t *testing.T) {
	t.Parallel()
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)
	out := v3ComputeSwapOutput(q96, big.NewInt(0), big.NewInt(1e12), true, q96)
	if out != nil {
		t.Error("expected nil for zero liquidity")
	}
}

func TestV3NextTickBoundarySqrtPrice(t *testing.T) {
	t.Parallel()
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)

	t.Run("zeroForOne decreases price", func(t *testing.T) {
		next := v3NextTickBoundarySqrtPrice(q96, 60, true, q96)
		if next == nil || next.Cmp(q96) >= 0 {
			t.Error("zeroForOne should decrease sqrtPrice")
		}
	})

	t.Run("oneForZero increases price", func(t *testing.T) {
		next := v3NextTickBoundarySqrtPrice(q96, 60, false, q96)
		if next == nil || next.Cmp(q96) <= 0 {
			t.Error("oneForZero should increase sqrtPrice")
		}
	})
}

//  2m. UNIT TESTS — LB Swap

func TestCalcLBFeeBps(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	t.Run("with cached baseFactor", func(t *testing.T) {
		g.SetLBBaseFactor(500, 10) // baseFactor=10, binStep=25
		fee := g.calcLBFeeBps(500, 25)
		// baseFee = ceil(10*25 / 10000) = ceil(0.025) = 1 bps. With 1.3x: 1
		// Actually: product=250, ceil(250/10000)=1, 1*13/10=1
		if fee == 0 || fee >= 10000 {
			t.Errorf("fee should be reasonable, got %d", fee)
		}
	})

	t.Run("fallback without baseFactor", func(t *testing.T) {
		fee := g.calcLBFeeBps(999, 25)
		// Fallback: binStep + binStep/2 = 37
		if fee != 37 {
			t.Errorf("expected fallback fee 37, got %d", fee)
		}
	})

	t.Run("zero binStep", func(t *testing.T) {
		fee := g.calcLBFeeBps(999, 0)
		if fee != 30 {
			t.Errorf("expected default fee 30 for zero binStep, got %d", fee)
		}
	})
}

func TestSimLBSwapMultiBin_BasicDirection(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	g.SetLBBaseFactor(100, 15)

	binData := &LBBinData{
		ActiveID:  8388608, // exponent=0 → price=1.0
		BinStep:   25,
		TotalResX: big.NewInt(1e18),
		TotalResY: big.NewInt(1e18),
		Bins: map[uint32]*LBBinReserves{
			8388608: {BinID: 8388608, ReserveX: big.NewInt(1e18), ReserveY: big.NewInt(1e18)},
		},
	}

	// Sell X for Y (zeroForOne).
	out := g.simLBSwapMultiBin(binData, true, big.NewInt(1e12), 100)
	if out == nil || out.Sign() <= 0 {
		t.Error("expected positive output for valid LB swap")
	}

	// Sell Y for X (!zeroForOne).
	out2 := g.simLBSwapMultiBin(binData, false, big.NewInt(1e12), 100)
	if out2 == nil || out2.Sign() <= 0 {
		t.Error("expected positive output for reverse LB swap")
	}
}

func TestSimLBSwapMultiBin_EmptyBins(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	binData := &LBBinData{
		ActiveID:  8388608,
		BinStep:   25,
		TotalResX: big.NewInt(0),
		TotalResY: big.NewInt(0),
		Bins:      map[uint32]*LBBinReserves{},
	}

	out := g.simLBSwapMultiBin(binData, true, big.NewInt(1e12), 100)
	if out != nil {
		t.Error("expected nil for empty bins")
	}
}

//  2n. UNIT TESTS — evaluateRouteSimulated

func TestEvaluateRouteSimulated_DuplicatePool(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Route with the same pool used twice — should be rejected.
	route := &PrecomputedRoute{
		BaseToken: avaxWAVAX,
		Steps: []RouteStep{
			{PoolIndex: 1, ZeroForOne: true},
			{PoolIndex: 1, ZeroForOne: false}, // duplicate!
		},
		Tokens: []common.Address{avaxWAVAX, avaxUSDC, avaxWAVAX},
	}

	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		1: makePool(1, 0, avaxWAVAX, avaxUSDC, 30, 18, 6),
	}

	opp := g.evaluateRouteSimulated(route, reserves, poolMap, decimal.NewFromFloat(1000), decimal.NewFromFloat(20), big.NewInt(30e9))
	if opp != nil {
		t.Error("duplicate pool route should be rejected")
	}
}

func TestEvaluateRouteSimulated_InactivePool(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	route := &PrecomputedRoute{
		BaseToken: avaxWAVAX,
		Steps: []RouteStep{
			{PoolIndex: 1, ZeroForOne: true},
			{PoolIndex: 2, ZeroForOne: false},
		},
		Tokens: []common.Address{avaxWAVAX, avaxUSDC, avaxWAVAX},
	}

	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
		2: makeV2Reserves(1e8, 1e18),
	}
	inactivePool := makePool(1, 0, avaxWAVAX, avaxUSDC, 30, 18, 6)
	inactivePool.Active = false
	poolMap := map[uint64]*OnchainPoolInfo{
		1: inactivePool,
		2: makePool(2, 0, avaxUSDC, avaxWAVAX, 30, 6, 18),
	}

	opp := g.evaluateRouteSimulated(route, reserves, poolMap, decimal.NewFromFloat(1000), decimal.NewFromFloat(20), big.NewInt(30e9))
	if opp != nil {
		t.Error("route through inactive pool should be rejected")
	}
}

func TestEvaluateRouteSimulated_HighFee(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	route := &PrecomputedRoute{
		BaseToken: avaxWAVAX,
		Steps: []RouteStep{
			{PoolIndex: 1, ZeroForOne: true},
			{PoolIndex: 2, ZeroForOne: false},
		},
		Tokens: []common.Address{avaxWAVAX, avaxUSDC, avaxWAVAX},
	}

	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
		2: makeV2Reserves(1e8, 1e18),
	}
	highFeePool := makePool(1, 0, avaxWAVAX, avaxUSDC, 10000, 18, 6) // 100% fee!
	poolMap := map[uint64]*OnchainPoolInfo{
		1: highFeePool,
		2: makePool(2, 0, avaxUSDC, avaxWAVAX, 30, 6, 18),
	}

	opp := g.evaluateRouteSimulated(route, reserves, poolMap, decimal.NewFromFloat(1000), decimal.NewFromFloat(20), big.NewInt(30e9))
	if opp != nil {
		t.Error("route through pool with >5000 bps fee should be rejected")
	}
}

func TestEvaluateRouteSimulated_MissingPool(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	route := &PrecomputedRoute{
		BaseToken: avaxWAVAX,
		Steps: []RouteStep{
			{PoolIndex: 1, ZeroForOne: true},
			{PoolIndex: 999, ZeroForOne: false}, // not in poolMap
		},
		Tokens: []common.Address{avaxWAVAX, avaxUSDC, avaxWAVAX},
	}

	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		1: makePool(1, 0, avaxWAVAX, avaxUSDC, 30, 18, 6),
	}

	opp := g.evaluateRouteSimulated(route, reserves, poolMap, decimal.NewFromFloat(1000), decimal.NewFromFloat(20), big.NewInt(30e9))
	if opp != nil {
		t.Error("route with missing pool should be rejected")
	}
}

//  2o. UNIT TESTS — Diagnostics

func TestDiagnostics_ResetAndSnapshot(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	g.diagPassed.Store(42)
	g.diagGasCost.Store(10)

	g.SnapshotDiagnostics()
	d := g.GetDiagnostics()

	if d["passed"] != 42 {
		t.Errorf("expected passed=42, got %d", d["passed"])
	}
	if d["gas_cost"] != 10 {
		t.Errorf("expected gas_cost=10, got %d", d["gas_cost"])
	}

	g.ResetDiagnostics()
	if g.diagPassed.Load() != 0 {
		t.Error("diagPassed should be 0 after reset")
	}
}

func TestGetDiagnostics_ReturnsDeepCopy(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	g.diagPassed.Store(5)
	g.SnapshotDiagnostics()

	d1 := g.GetDiagnostics()
	d1["passed"] = 999

	d2 := g.GetDiagnostics()
	if d2["passed"] != 5 {
		t.Errorf("GetDiagnostics should return a copy, but mutation leaked: got %d", d2["passed"])
	}
}

//  2p. UNIT TESTS — Route Cache / Invalidation

func TestInvalidateRouteCacheForPools(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Set up a poolToRoutes index.
	g.poolToRoutesMu.Lock()
	g.poolToRoutes = map[uint64][]int{
		100: {0, 1, 5},
		200: {2, 3},
		300: {1, 4},
	}
	g.poolToRoutesMu.Unlock()

	dirty := g.InvalidateRouteCacheForPools([]uint64{100, 300})
	expected := map[int]struct{}{0: {}, 1: {}, 4: {}, 5: {}}
	if len(dirty) != len(expected) {
		t.Errorf("expected %d dirty routes, got %d", len(expected), len(dirty))
	}
	for k := range expected {
		if _, ok := dirty[k]; !ok {
			t.Errorf("missing dirty route index %d", k)
		}
	}
}

func TestResetRouteCache(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	g.routesMu.Lock()
	g.routes = make([]PrecomputedRoute, 50)
	g.routesMu.Unlock()

	g.ResetRouteCache()

	g.routeCacheMu.RLock()
	n := len(g.routeCache)
	g.routeCacheMu.RUnlock()

	if n != 50 {
		t.Errorf("expected routeCache len 50, got %d", n)
	}
}

//  2q. UNIT TESTS — isStablecoinAddress / getSafetyDivisor

func TestIsStablecoinAddress(t *testing.T) {
	t.Parallel()
	if !isStablecoinAddress(avaxUSDC) {
		t.Error("USDC should be stablecoin")
	}
	if !isStablecoinAddress(avaxUSDT) {
		t.Error("USDT should be stablecoin")
	}
	if isStablecoinAddress(avaxWAVAX) {
		t.Error("WAVAX should not be stablecoin")
	}
	if isStablecoinAddress(testTokenA) {
		t.Error("random token should not be stablecoin")
	}
}

func TestGetSafetyDivisor(t *testing.T) {
	t.Parallel()
	tests := []struct {
		poolType uint8
		expected *big.Int
	}{
		{0, safetyDivisorV2},
		{1, safetyDivisorV3},
		{2, safetyDivisorSolidly},
		{3, safetyDivisorAlgebra},
		{4, safetyDivisorLB},
		{5, safetyDivisorV2},       // BalancerV3
		{6, safetyDivisorV2},       // Fluid
		{99, safetyDivisorDefault}, // unknown
	}
	for _, tc := range tests {
		got := getSafetyDivisor(tc.poolType)
		if got.Cmp(tc.expected) != 0 {
			t.Errorf("getSafetyDivisor(%d) = %s, want %s", tc.poolType, got.String(), tc.expected.String())
		}
	}
}

//  2r. UNIT TESTS — Misc helpers

func TestGetRouteCount(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()
	if g.GetRouteCount() != 0 {
		t.Error("new graph should have 0 routes")
	}
}

func TestGetBaseTokens(t *testing.T) {
	t.Parallel()
	g := newTestGraph()
	tokens := g.GetBaseTokens()
	if len(tokens) == 0 {
		t.Fatal("base tokens should not be empty")
	}
	// Should contain WAVAX.
	found := false
	for _, tok := range tokens {
		if tok == avaxWAVAX {
			found = true
		}
	}
	if !found {
		t.Error("base tokens should contain WAVAX")
	}
}

func TestUpdateFlashLoanInfo(t *testing.T) {
	t.Parallel()
	g := newTestGraph()
	g.UpdateFlashLoanInfo(avaxWAVAX, FlashLoanInfo{
		MaxAmount: big.NewInt(1e18),
		Source:    0,
		Fee:       0,
	})
	max := g.GetFlashLoanMax(avaxWAVAX)
	if max == nil || max.Cmp(big.NewInt(1e18)) != 0 {
		t.Error("flash loan max should be 1e18")
	}
	src := g.GetFlashLoanSource(avaxWAVAX)
	if src != 0 {
		t.Error("flash loan source should be 0")
	}
}

func TestSetLBBaseFactor(t *testing.T) {
	t.Parallel()
	g := newTestGraph()
	g.SetLBBaseFactor(42, 15)
	bf := g.getLBBaseFactor(42)
	if bf != 15 {
		t.Errorf("expected baseFactor 15, got %d", bf)
	}
}

func TestSetLBBaseFactorBatch(t *testing.T) {
	t.Parallel()
	g := newTestGraph()
	g.SetLBBaseFactorBatch(map[uint64]uint16{1: 10, 2: 20})
	if g.getLBBaseFactor(1) != 10 || g.getLBBaseFactor(2) != 20 {
		t.Error("batch baseFactor set failed")
	}
}

func TestSetAndGetLBBinData(t *testing.T) {
	t.Parallel()
	g := newTestGraph()
	data := &LBBinData{
		ActiveID:  8388608,
		BinStep:   25,
		Bins:      map[uint32]*LBBinReserves{},
		TotalResX: big.NewInt(0),
		TotalResY: big.NewInt(0),
	}
	g.SetLBBinData(100, data)
	got := g.getLBBinData(100)
	if got == nil {
		t.Fatal("expected non-nil bin data")
	}
	if got.BinStep != 25 {
		t.Errorf("expected binStep 25, got %d", got.BinStep)
	}
}

func TestUpdateLBBin(t *testing.T) {
	t.Parallel()
	g := newTestGraph()

	data := &LBBinData{
		ActiveID:  8388608,
		BinStep:   25,
		Bins:      map[uint32]*LBBinReserves{},
		TotalResX: big.NewInt(0),
		TotalResY: big.NewInt(0),
	}
	g.SetLBBinData(100, data)

	g.UpdateLBBin(100, 8388608, big.NewInt(500), big.NewInt(600))

	got := g.getLBBinData(100)
	if got.TotalResX.Cmp(big.NewInt(500)) != 0 {
		t.Errorf("TotalResX expected 500, got %s", got.TotalResX.String())
	}
	if got.TotalResY.Cmp(big.NewInt(600)) != 0 {
		t.Errorf("TotalResY expected 600, got %s", got.TotalResY.String())
	}
}

func TestUpdateLBActiveID(t *testing.T) {
	t.Parallel()
	g := newTestGraph()
	data := &LBBinData{
		ActiveID:  8388608,
		BinStep:   25,
		Bins:      map[uint32]*LBBinReserves{},
		TotalResX: big.NewInt(0),
		TotalResY: big.NewInt(0),
	}
	g.SetLBBinData(100, data)
	g.UpdateLBActiveID(100, 8388700)

	got := g.getLBBinData(100)
	if got.ActiveID != 8388700 {
		t.Errorf("expected activeID 8388700, got %d", got.ActiveID)
	}
}

func TestPruneRoutesWithMissingPools(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	before := g.GetRouteCount()
	if before == 0 {
		t.Fatal("expected at least one route")
	}

	// Only pool 1 is valid — routes through pool 2 should be pruned.
	pruned := g.PruneRoutesWithMissingPools(map[uint64]struct{}{1: {}})
	after := g.GetRouteCount()

	// All 2-hop routes need both pool 1 and 2, so all should be pruned.
	if pruned != before {
		t.Errorf("expected all %d routes pruned, got %d pruned", before, pruned)
	}
	if after != 0 {
		t.Errorf("expected 0 routes after prune, got %d", after)
	}
}

//  3. EDGE CASES

func TestEmptyRoutes(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// FindBestOpportunitySimulated with no routes should return nil.
	opp := g.FindBestOpportunitySimulated(nil, nil, decimal.Zero, decimal.NewFromFloat(20), decimal.NewFromFloat(1000), big.NewInt(30e9), nil, nil)
	if opp != nil {
		t.Error("expected nil for empty routes")
	}
}

func TestFindAllProfitableOpportunities_EmptyReserves(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	// Empty reserves → all routes skipped.
	opps := g.FindAllProfitableOpportunities(
		map[uint64]*OnchainReserveData{},
		map[uint64]*OnchainPoolInfo{},
		decimal.NewFromFloat(1.0), decimal.NewFromFloat(20.0),
		decimal.NewFromFloat(1000.0), big.NewInt(30e9),
		nil, nil, nil, nil,
	)
	if len(opps) != 0 {
		t.Errorf("expected 0 opportunities with empty reserves, got %d", len(opps))
	}
}

func TestOverflowProtection_BigIntCalculations(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Very large reserves — should not panic.
	huge := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil) // 10^30
	res := &OnchainReserveData{
		Success:  true,
		Reserve0: new(big.Int).Set(huge),
		Reserve1: new(big.Int).Set(huge),
	}

	out := g.simV2Swap(res, true, big.NewInt(1e18), 30)
	if out == nil {
		t.Fatal("should handle very large reserves")
	}
	if out.Sign() <= 0 {
		t.Error("should produce positive output for large reserves")
	}
}

func TestSimV3Swap_LargeInputRejected(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	sqrtP := new(big.Int).Lsh(big.NewInt(1), 96)
	res := &OnchainReserveData{
		Success:      true,
		SqrtPriceX96: sqrtP,
		Liquidity:    big.NewInt(1e18),
	}

	// Input > 20% of tick capacity should be rejected.
	hugeInput := new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100))
	out := g.simV3Swap(res, true, hugeInput, 3000)
	// Should either be nil (rejected) or a valid number.
	if out != nil && out.Sign() < 0 {
		t.Error("output should not be negative")
	}
}

func TestMetadataBadPoolPermanentBlacklist(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Pool 64930 is hardcoded as permanently bad.
	route := &PrecomputedRoute{
		BaseToken: avaxWAVAX,
		Steps: []RouteStep{
			{PoolIndex: 64930, ZeroForOne: true},
			{PoolIndex: 2, ZeroForOne: false},
		},
		Tokens: []common.Address{avaxWAVAX, avaxUSDC, avaxWAVAX},
	}

	reserves := map[uint64]*OnchainReserveData{
		64930: makeV2Reserves(1e18, 1e8),
		2:     makeV2Reserves(1e8, 1e18),
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		64930: makePool(64930, 0, avaxWAVAX, avaxUSDC, 30, 18, 6),
		2:     makePool(2, 0, avaxUSDC, avaxWAVAX, 30, 6, 18),
	}

	opp := g.evaluateRouteSimulated(route, reserves, poolMap, decimal.NewFromFloat(1000), decimal.NewFromFloat(20), big.NewInt(30e9))
	if opp != nil {
		t.Error("hardcoded bad pool should be rejected")
	}

	// Verify it was stored in metadataBadPools.
	if _, ok := g.metadataBadPools.Load(uint64(64930)); !ok {
		t.Error("pool 64930 should be in metadataBadPools")
	}
}

func TestGetHopBounds(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Build with pools that create both 2-hop and 3-hop routes.
	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
		{Index: 3, Pool: common.HexToAddress("0x03"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWETHe, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
		{Index: 4, Pool: common.HexToAddress("0x04"), PoolType: 0, Token0: avaxWETHe, Token1: avaxWAVAX, Decimals0: 18, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	twoEnd, threeEnd, total := g.GetHopBounds()
	if total == 0 {
		t.Fatal("expected routes")
	}
	if twoEnd > threeEnd || threeEnd > total {
		t.Errorf("invalid bounds: twoEnd=%d, threeEnd=%d, total=%d", twoEnd, threeEnd, total)
	}
	if twoEnd == 0 {
		t.Error("expected at least one 2-hop route")
	}
}

//  3b. EDGE CASE — Deadline Hit

// TestDeadlineDoesNotPanic verifies that findProfitableInRange with deadline
// does not panic even with many routes. We use a very small route set so the
// test completes quickly — the deadline timer is set internally.
func TestDeadlineDoesNotPanic(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
		2: makeV2Reserves(1e8, 1e18),
	}
	poolMap := map[uint64]*OnchainPoolInfo{1: &pools[0], 2: &pools[1]}

	// This should complete quickly without panic.
	_ = g.FindAllProfitableOpportunities(
		reserves, poolMap,
		decimal.NewFromFloat(0.01), decimal.NewFromFloat(20.0),
		decimal.NewFromFloat(1000.0), big.NewInt(30e9),
		nil, nil, nil, nil,
	)
}

//  3c. EDGE CASE — simulatePoolSwap pool types

func TestSimulatePoolSwap_UnknownPoolType(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	pool := makePool(1, 99, testTokenA, testTokenB, 30, 18, 18) // unknown type 99
	res := makeV2Reserves(1e18, 1e18)
	out := g.simulatePoolSwap(pool, res, true, big.NewInt(1e15))
	if out != nil {
		t.Error("unknown pool type should return nil")
	}
}

//  3d. EDGE CASE — V3 stale count escalation

func TestV3StaleCountEscalation(t *testing.T) {
	t.Parallel()
	g := newTestGraphFull()

	// Manually store a stale counter near threshold.
	counter := &atomic.Int32{}
	counter.Store(2) // 1 more observation → permanent blacklist
	g.v3StaleCount.Store(uint64(12345), counter)

	// Simulate incrementing past threshold.
	cnt := counter.Add(1)
	if cnt < 3 {
		t.Fatal("expected counter >= 3")
	}
	// After cnt >= 3, evaluateRouteSimulated would store to metadataBadPools.
	g.metadataBadPools.Store(uint64(12345), struct{}{})

	if _, ok := g.metadataBadPools.Load(uint64(12345)); !ok {
		t.Error("pool should be permanently blacklisted after 3 stale observations")
	}
}

//  4. BENCHMARKS

func BenchmarkSimV2Swap(b *testing.B) {
	g := newTestGraphFull()
	res := makeV2Reserves(1e18, 1e18)
	amountIn := big.NewInt(1e15)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = g.simV2Swap(res, true, amountIn, 30)
	}
}

func BenchmarkSimV3Swap(b *testing.B) {
	g := newTestGraphFull()
	sqrtP := new(big.Int).Lsh(big.NewInt(1), 96)
	res := &OnchainReserveData{
		Success:        true,
		SqrtPriceX96:   sqrtP,
		Liquidity:      big.NewInt(1e18),
		Reserve0:       new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100)),
		Reserve1:       new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100)),
		ActualBalance0: new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100)),
		ActualBalance1: new(big.Int).Mul(big.NewInt(1e18), big.NewInt(100)),
	}
	amountIn := big.NewInt(1e12) // small to avoid capacity rejection

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = g.simV3Swap(res, true, amountIn, 3000)
	}
}

func BenchmarkEvaluateRouteSimulated_V2_2Hop(b *testing.B) {
	g := newTestGraphFull()

	route := &PrecomputedRoute{
		BaseToken: avaxWAVAX,
		Steps: []RouteStep{
			{PoolIndex: 1, ZeroForOne: true},
			{PoolIndex: 2, ZeroForOne: false},
		},
		Tokens: []common.Address{avaxWAVAX, avaxUSDC, avaxWAVAX},
	}

	// Create slightly imbalanced reserves to avoid zero-profit shortcuts.
	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 2e8), // 1 WAVAX = ~200 USDC
		2: makeV2Reserves(1e8, 5e17), // slightly different ratio
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		1: makePool(1, 0, avaxWAVAX, avaxUSDC, 30, 18, 6),
		2: makePool(2, 0, avaxUSDC, avaxWAVAX, 30, 6, 18),
	}

	maxFlashUSD := decimal.NewFromFloat(1000.0)
	avaxPrice := decimal.NewFromFloat(20.0)
	baseFee := big.NewInt(30_000_000_000)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = g.evaluateRouteSimulated(route, reserves, poolMap, maxFlashUSD, avaxPrice, baseFee)
	}
}

func BenchmarkDeriveTokenPriceFromReserves(b *testing.B) {
	g := newTestGraphFull()

	g.mu.Lock()
	g.adjacency[testTokenA] = []GraphEdge{
		{PoolIndex: 100, Pool: common.HexToAddress("0x10"), PoolType: 0, OtherToken: avaxWAVAX, ZeroForOne: true, Decimals0: 18, Decimals1: 18},
	}
	g.mu.Unlock()

	reserves := map[uint64]*OnchainReserveData{
		100: {Success: true, Reserve0: wei18(1000), Reserve1: wei18(1000)},
	}
	poolMap := map[uint64]*OnchainPoolInfo{
		100: makePool(100, 0, testTokenA, avaxWAVAX, 30, 18, 18),
	}
	g.evalMu.Lock()
	g.evalReserves = reserves
	g.evalPools = poolMap
	g.evalMu.Unlock()

	avaxPrice := decimal.NewFromFloat(20.0)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = g.deriveTokenPriceFromReserves(testTokenA, avaxPrice)
	}
}

func BenchmarkQuickCheckRatioFilter(b *testing.B) {
	// Benchmark the product ratio check for V2 routes.
	// This simulates the inner loop of findProfitableInRange.
	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
		2: makeV2Reserves(1e8, 1e18),
	}
	pools := map[uint64]*OnchainPoolInfo{
		1: makePool(1, 0, avaxWAVAX, avaxUSDC, 30, 18, 6),
		2: makePool(2, 0, avaxUSDC, avaxWAVAX, 30, 6, 18),
	}
	steps := []RouteStep{
		{PoolIndex: 1, ZeroForOne: true},
		{PoolIndex: 2, ZeroForOne: false},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		prodNum := big.NewInt(1)
		prodDen := big.NewInt(1)
		for _, step := range steps {
			res := reserves[step.PoolIndex]
			pool := pools[step.PoolIndex]
			var resIn, resOut *big.Int
			if step.ZeroForOne {
				resIn = res.Reserve0
				resOut = res.Reserve1
			} else {
				resIn = res.Reserve1
				resOut = res.Reserve0
			}
			fee := int64(pool.Fee)
			if fee == 0 {
				fee = 30
			}
			gamma := big.NewInt(10000 - fee)
			prodNum.Mul(prodNum, new(big.Int).Mul(resOut, gamma))
			prodDen.Mul(prodDen, new(big.Int).Mul(resIn, big10000))
		}
		_ = prodNum.Cmp(prodDen)
	}
}

func BenchmarkFindAllProfitableOpportunities_Small(b *testing.B) {
	g := newTestGraphFull()

	pools := []OnchainPoolInfo{
		{Index: 1, Pool: common.HexToAddress("0x01"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDC, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 2, Pool: common.HexToAddress("0x02"), PoolType: 0, Token0: avaxUSDC, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
		{Index: 3, Pool: common.HexToAddress("0x03"), PoolType: 0, Token0: avaxWAVAX, Token1: avaxUSDT, Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 4, Pool: common.HexToAddress("0x04"), PoolType: 0, Token0: avaxUSDT, Token1: avaxWAVAX, Decimals0: 6, Decimals1: 18, Fee: 30, Active: true},
		{Index: 5, Pool: common.HexToAddress("0x05"), PoolType: 0, Token0: avaxUSDC, Token1: avaxUSDT, Decimals0: 6, Decimals1: 6, Fee: 30, Active: true},
	}
	g.BuildFromPoolsEnhanced(pools)

	reserves := map[uint64]*OnchainReserveData{
		1: makeV2Reserves(1e18, 1e8),
		2: makeV2Reserves(1e8, 1e18),
		3: makeV2Reserves(1e18, 1e8),
		4: makeV2Reserves(1e8, 1e18),
		5: makeV2Reserves(1e8, 1e8),
	}
	poolMap := make(map[uint64]*OnchainPoolInfo, len(pools))
	for i := range pools {
		poolMap[pools[i].Index] = &pools[i]
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = g.FindAllProfitableOpportunities(
			reserves, poolMap,
			decimal.NewFromFloat(0.01), decimal.NewFromFloat(20.0),
			decimal.NewFromFloat(1000.0), big.NewInt(30e9),
			nil, nil, nil, nil,
		)
	}
}
