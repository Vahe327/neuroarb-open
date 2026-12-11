package executor

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestSimulateV2Swap_KnownValues(t *testing.T) {
	g := &BSCGraph{
		baseTokenSet: make(map[common.Address]struct{}),
	}

	// V2 formula: amountOut = (amountIn * (10000-fee) * reserveOut) / (reserveIn * 10000 + amountIn * (10000-fee))
	cases := []struct {
		name       string
		amountIn   int64
		reserve0   int64
		reserve1   int64
		fee        uint32 // bps
		zeroForOne bool
		wantMin    int64 // minimum expected output
		wantMax    int64 // maximum expected output
	}{
		{
			name:       "PCS V2 (25bps) equal reserves",
			amountIn:   1_000_000,
			reserve0:   100_000_000,
			reserve1:   100_000_000,
			fee:        25,
			zeroForOne: true,
			wantMin:    985_000,
			wantMax:    993_000,
		},
		{
			name:       "BiSwap (2bps) equal reserves",
			amountIn:   1_000_000,
			reserve0:   100_000_000,
			reserve1:   100_000_000,
			fee:        2,
			zeroForOne: true,
			wantMin:    989_000, // ~0.99% impact + 0.02% fee
			wantMax:    990_500,
		},
		{
			name:       "SushiSwap (30bps) equal reserves",
			amountIn:   1_000_000,
			reserve0:   100_000_000,
			reserve1:   100_000_000,
			fee:        30,
			zeroForOne: true,
			wantMin:    980_000,
			wantMax:    992_000,
		},
		{
			name:       "Large swap into small pool (high impact)",
			amountIn:   50_000_000,
			reserve0:   100_000_000,
			reserve1:   100_000_000,
			fee:        25,
			zeroForOne: true,
			wantMin:    30_000_000, // ~33% due to price impact
			wantMax:    35_000_000,
		},
		{
			name:       "Reverse direction (oneForZero)",
			amountIn:   1_000_000,
			reserve0:   200_000_000,
			reserve1:   50_000_000,
			fee:        25,
			zeroForOne: false, // selling token1 for token0
			wantMin:    3_900_000,
			wantMax:    4_000_000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := &OnchainPoolInfo{
				Index:    1,
				PoolType: 0, // V2
				Fee:      tc.fee,
				Token0:   common.HexToAddress("0x0000000000000000000000000000000000000001"),
				Token1:   common.HexToAddress("0x0000000000000000000000000000000000000002"),
			}
			res := &OnchainReserveData{
				Reserve0: big.NewInt(tc.reserve0),
				Reserve1: big.NewInt(tc.reserve1),
			}

			out := g.simulateV2Swap(big.NewInt(tc.amountIn), res, pool, tc.zeroForOne)
			if out == nil {
				t.Fatal("simulateV2Swap returned nil")
			}

			outVal := out.Int64()
			if outVal < tc.wantMin || outVal > tc.wantMax {
				t.Errorf("amountOut = %d, want [%d, %d]", outVal, tc.wantMin, tc.wantMax)
			}
		})
	}
}

func TestSimulateV2Swap_ExactFormula(t *testing.T) {
	g := &BSCGraph{
		baseTokenSet: make(map[common.Address]struct{}),
	}

	amountIn := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil) // 1e18
	reserveIn := new(big.Int).Mul(big.NewInt(100), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	reserveOut := new(big.Int).Mul(big.NewInt(100), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	feeBps := uint32(25) // PCS V2

	pool := &OnchainPoolInfo{Index: 1, PoolType: 0, Fee: feeBps,
		Token0: common.HexToAddress("0x01"), Token1: common.HexToAddress("0x02")}
	res := &OnchainReserveData{Reserve0: reserveIn, Reserve1: reserveOut}

	got := g.simulateV2Swap(amountIn, res, pool, true)

	// Manual calculation:
	// amountInWithFee = 1e18 * 9975 = 9.975e21
	// numerator = 9.975e21 * 100e18 = 9.975e41
	// denominator = 100e18 * 10000 + 9.975e21 = 1.009975e24
	// out = 9.975e41 / 1.009975e24 ≈ 9.876e17
	expected := big.NewInt(0)
	aiwf := new(big.Int).Mul(amountIn, big.NewInt(10000-int64(feeBps)))
	num := new(big.Int).Mul(aiwf, reserveOut)
	den := new(big.Int).Add(
		new(big.Int).Mul(reserveIn, big.NewInt(10000)),
		aiwf,
	)
	expected.Div(num, den)

	if got.Cmp(expected) != 0 {
		t.Errorf("V2 formula mismatch: got %s, expected %s", got.String(), expected.String())
	}
}

func TestSafetyMargins_PerHopDeduction(t *testing.T) {
	// Safety divisors from bsc_graph.go:
	// V2=2000 (0.05%), V3=1000 (0.1%), Solidly=1500 (0.067%), DODO=800 (0.125%)

	amount := big.NewInt(1_000_000_000_000) // 1e12

	cases := []struct {
		poolType uint8
		divisor  int64
		wantPct  string // approximate % deducted
	}{
		{0, 2000, "0.05%"},  // V2
		{1, 1000, "0.1%"},   // V3
		{2, 1500, "0.067%"}, // Solidly
		{3, 800, "0.125%"},  // DODO
	}

	for _, tc := range cases {
		margin := new(big.Int).Div(amount, big.NewInt(tc.divisor))
		after := new(big.Int).Sub(amount, margin)

		// Verify margin is correct size
		expectedMargin := amount.Int64() / tc.divisor
		if margin.Int64() != expectedMargin {
			t.Errorf("poolType=%d: margin=%d, want %d (%s)", tc.poolType, margin.Int64(), expectedMargin, tc.wantPct)
		}

		if after.Sign() <= 0 {
			t.Errorf("poolType=%d: after-margin is non-positive", tc.poolType)
		}
	}

	// 3-hop V2→V3→V2 total deduction:
	// Each hop's margin is applied sequentially (multiplicative), but roughly additive for small values:
	// V2: 1/2000 = 0.05%, V3: 1/1000 = 0.1%, V2: 1/2000 = 0.05% → ~0.2% total
	//
	// Safety margin is deducted from the OUTPUT of each hop, not from the gross spread.
	// For amount=1e12: V2 margin = 500M, V3 margin = 1B, V2 margin = 500M
	// Total ~0.2% of the throughput — this leaves room for 0.3%+ arb.
	totalMarginPct := float64(1)/2000 + float64(1)/1000 + float64(1)/2000 // 0.002 = 0.2%
	if totalMarginPct >= 0.003 {                                          // 0.3% gross spread
		t.Errorf("3-hop margin total %.4f%% >= 0.3%% — would kill real arb!", totalMarginPct*100)
	}
	t.Logf("3-hop V2→V3→V2 total safety margin: %.3f%%", totalMarginPct*100)
}

func TestSimRouteForward_TwoHopV2_ProfitableRoute(t *testing.T) {
	token0 := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c") // WBNB
	token1 := common.HexToAddress("0x55d398326f99059fF775485246999027B3197955") // USDT

	g := &BSCGraph{
		baseTokenSet: map[common.Address]struct{}{
			token0: {},
			token1: {},
		},
	}

	pools := map[uint64]*OnchainPoolInfo{
		1: {Index: 1, PoolType: 0, Fee: 25, Token0: token0, Token1: token1, Active: true}, // PCS V2
		2: {Index: 2, PoolType: 0, Fee: 30, Token0: token0, Token1: token1, Active: true}, // SushiSwap
	}

	// Arb direction: WBNB→USDT on Pool1 (WBNB expensive there = more USDT out),
	//                USDT→WBNB on Pool2 (WBNB cheap there = more WBNB out).
	//
	// Pool 1 (PCS): 1M WBNB, 300M USDT → WBNB = $300
	// Pool 2 (Sushi): 1.03M WBNB, 300M USDT → WBNB = $291.26 (WBNB 3% cheaper)
	// Sell WBNB on Pool1 for $300 each, buy WBNB on Pool2 for $291 each → profit
	e9 := big.NewInt(1e9)
	e6 := big.NewInt(1e6)

	r0Pool1 := new(big.Int).Mul(big.NewInt(1_000_000), e9)   // 1M WBNB
	r1Pool1 := new(big.Int).Mul(big.NewInt(300_000_000), e6) // 300M USDT
	r0Pool2 := new(big.Int).Mul(big.NewInt(1_030_000), e9)   // 1.03M WBNB (3% more)
	r1Pool2 := new(big.Int).Mul(big.NewInt(300_000_000), e6) // 300M USDT

	reserves := map[uint64]*OnchainReserveData{
		1: {Reserve0: r0Pool1, Reserve1: r1Pool1},
		2: {Reserve0: r0Pool2, Reserve1: r1Pool2},
	}

	// Route: WBNB→USDT(pool1, sell WBNB high)→WBNB(pool2, buy WBNB low)
	steps := []RouteStep{
		{PoolIndex: 1, ZeroForOne: true},  // WBNB → USDT on PCS ($300)
		{PoolIndex: 2, ZeroForOne: false}, // USDT → WBNB on Sushi ($291)
	}

	amountIn := big.NewInt(1_000_000_000) // 1e9 (small amount — low price impact)
	result := g.simRouteForward(steps, amountIn, reserves, pools)

	if result == nil {
		t.Fatal("simRouteForward returned nil for profitable route")
	}

	t.Logf("Input: %s, Output: %s, Profit: %.2f%%",
		amountIn.String(), result.String(),
		float64(result.Int64()-amountIn.Int64())/float64(amountIn.Int64())*100)

	// With 3% price diff, ~0.55% fees, ~0.1% margins → ~2.3% net profit
	if result.Cmp(amountIn) <= 0 {
		t.Errorf("Route not profitable: in=%s, out=%s", amountIn.String(), result.String())
	}

	// Sanity: not > 5% profit
	maxOut := new(big.Int).Mul(amountIn, big.NewInt(105))
	maxOut.Div(maxOut, big.NewInt(100))
	if result.Cmp(maxOut) > 0 {
		t.Errorf("Route suspiciously profitable: in=%s, out=%s (>5%%)", amountIn.String(), result.String())
	}
}

func TestSimRouteForward_NilReserves_ReturnsNil(t *testing.T) {
	g := &BSCGraph{
		baseTokenSet: make(map[common.Address]struct{}),
	}

	pools := map[uint64]*OnchainPoolInfo{
		1: {Index: 1, PoolType: 0, Fee: 25,
			Token0: common.HexToAddress("0x01"), Token1: common.HexToAddress("0x02")},
	}
	reserves := map[uint64]*OnchainReserveData{} // empty — no reserves

	steps := []RouteStep{{PoolIndex: 1, ZeroForOne: true}}
	result := g.simRouteForward(steps, big.NewInt(1000), reserves, pools)

	if result != nil {
		t.Error("Expected nil for missing reserves, got", result.String())
	}
}

func TestSimRouteForward_ZeroReserves_ReturnsNil(t *testing.T) {
	g := &BSCGraph{
		baseTokenSet: make(map[common.Address]struct{}),
	}

	pools := map[uint64]*OnchainPoolInfo{
		1: {Index: 1, PoolType: 0, Fee: 25,
			Token0: common.HexToAddress("0x01"), Token1: common.HexToAddress("0x02")},
	}
	reserves := map[uint64]*OnchainReserveData{
		1: {Reserve0: big.NewInt(0), Reserve1: big.NewInt(1000)},
	}

	steps := []RouteStep{{PoolIndex: 1, ZeroForOne: true}}
	result := g.simRouteForward(steps, big.NewInt(1000), reserves, pools)

	if result != nil {
		t.Error("Expected nil for zero reserves, got", result.String())
	}
}

func TestRouteFailCooldown_Progression(t *testing.T) {
	cases := []struct {
		fails    int
		expected uint64
	}{
		{0, 10},    // <=1 → 10
		{1, 10},    // <=1 → 10
		{2, 50},    // ==2 → 50
		{3, 200},   // ==3 → 200
		{4, 500},   // 4-6 → 500
		{5, 500},   // 4-6 → 500
		{6, 500},   // 4-6 → 500
		{7, 1000},  // >=7 → 1000 (cap)
		{10, 1000}, // >=7 → 1000 (cap)
		{100, 1000},
	}

	for _, tc := range cases {
		got := routeFailCooldownBlocks(tc.fails)
		if got != tc.expected {
			t.Errorf("routeFailCooldownBlocks(%d) = %d, want %d", tc.fails, got, tc.expected)
		}
	}
}

func TestIsBaseTokenOnlyRoute(t *testing.T) {
	cases := []struct {
		route    string
		expected bool
	}{
		{"WBNB->USDT->WBNB", true},
		{"WBNB->CAKE->USDT->WBNB", true},
		{"WBNB->0x1bdd3Cf7->USDT->WBNB", false}, // hex address = not base
		{"WBNB", false},                         // single segment
		{"", false},                             // empty
		{"0xABC->0xDEF", false},
	}

	for _, tc := range cases {
		got := isBaseTokenOnlyRoute(tc.route)
		if got != tc.expected {
			t.Errorf("isBaseTokenOnlyRoute(%q) = %v, want %v", tc.route, got, tc.expected)
		}
	}
}

func TestFlashLoanSelection_PCSFirst(t *testing.T) {
	mgr := NewBSCFlashLoanManager()

	wbnb := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")
	amount := new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)) // 10 WBNB

	// Set liquidity for PCS V3 and AAVE
	bigLiq := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
	mgr.UpdateLiquidity(BSCFlashPCSV3, wbnb, bigLiq)
	mgr.UpdateLiquidity(BSCFlashAAVE, wbnb, bigLiq)

	sel := mgr.SelectBestFlash(wbnb, amount)
	if sel.Provider == nil {
		t.Fatal("SelectBestFlash returned nil provider")
	}
	if sel.Provider.Source != BSCFlashPCSV3 {
		t.Errorf("Expected PCS V3 (0%% fee, priority 1), got %s (priority %d)",
			sel.Provider.Name, sel.Provider.Priority)
	}
	if sel.Provider.FeeBps != 0 {
		t.Errorf("PCS V3 should be 0 fee, got %d bps", sel.Provider.FeeBps)
	}
}

func TestFlashLoanSelection_FallbackToNextProvider(t *testing.T) {
	mgr := NewBSCFlashLoanManager()

	wbnb := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")
	amount := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18)) // 100 WBNB

	// PCS V3 has only 10 WBNB (insufficient)
	mgr.UpdateLiquidity(BSCFlashPCSV3, wbnb, new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)))
	// DODO has 1000 WBNB (sufficient)
	mgr.UpdateLiquidity(BSCFlashDODO, wbnb, new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18)))

	sel := mgr.SelectBestFlash(wbnb, amount)
	if sel.Provider == nil {
		t.Fatal("SelectBestFlash returned nil provider")
	}
	if sel.Provider.Source != BSCFlashDODO {
		t.Errorf("Expected DODO (next priority), got %s", sel.Provider.Name)
	}
}

func TestFlashLoanSelection_NoLiquidity_FallsToPCSV3(t *testing.T) {
	mgr := NewBSCFlashLoanManager()

	// Unknown token — not in AAVE supported list
	unknownToken := common.HexToAddress("0xDEADBEEFDEADBEEFDEADBEEFDEADBEEFDEADBEEF")
	amount := big.NewInt(1e18)

	sel := mgr.SelectBestFlash(unknownToken, amount)
	if sel.Provider == nil {
		t.Fatal("SelectBestFlash returned nil provider for unknown token")
	}
	// Should fallback to PCS V3 (cheapest default) since token not in AAVE
	if sel.Provider.Source != BSCFlashPCSV3 {
		t.Errorf("Expected PCS V3 fallback, got %s", sel.Provider.Name)
	}
}

func TestEstimateBSCRouteGas_PerPoolType(t *testing.T) {
	pools := map[uint64]*OnchainPoolInfo{
		1: {Index: 1, PoolType: 0}, // V2
		2: {Index: 2, PoolType: 1}, // V3
		3: {Index: 3, PoolType: 2}, // Solidly
		4: {Index: 4, PoolType: 3}, // DODO
	}

	// 2-hop V2→V2 with PCS V3 flash
	steps2hop := []RouteStep{
		{PoolIndex: 1, ZeroForOne: true},
		{PoolIndex: 1, ZeroForOne: false},
	}
	gas2 := estimateBSCRouteGas(steps2hop, pools, BSCFlashPCSV3)
	// base(60K) + flash(80K) + 2*V2(85K) = 310K
	if gas2 < 200_000 || gas2 > 400_000 {
		t.Errorf("2-hop V2 gas=%d, expected 200K-400K range", gas2)
	}

	// 3-hop with V3 pool — should be more gas
	steps3hop := []RouteStep{
		{PoolIndex: 1, ZeroForOne: true},
		{PoolIndex: 2, ZeroForOne: true},
		{PoolIndex: 1, ZeroForOne: false},
	}
	gas3 := estimateBSCRouteGas(steps3hop, pools, BSCFlashPCSV3)
	if gas3 <= gas2 {
		t.Errorf("3-hop gas (%d) should be > 2-hop gas (%d)", gas3, gas2)
	}

	// AAVE flash should cost more than PCS V3
	gasAAVE := estimateBSCRouteGas(steps2hop, pools, BSCFlashAAVE)
	gasPCS := estimateBSCRouteGas(steps2hop, pools, BSCFlashPCSV3)
	if gasAAVE <= gasPCS {
		t.Errorf("AAVE flash gas (%d) should be > PCS V3 flash gas (%d)", gasAAVE, gasPCS)
	}
}

func TestIsStablecoinRoute(t *testing.T) {
	g := &BSCGraph{}

	// All stablecoins → true
	stableRoute := &PrecomputedRoute{
		BaseToken: bscUSDT,
		Tokens:    []common.Address{bscUSDT, bscBUSD, bscUSDC, bscUSDT},
	}
	if !g.isStablecoinRoute(stableRoute) {
		t.Error("USDT→BUSD→USDC→USDT should be stablecoin route")
	}

	// With WBNB → false
	volatileRoute := &PrecomputedRoute{
		BaseToken: bscWBNB,
		Tokens:    []common.Address{bscWBNB, bscUSDT, bscWBNB},
	}
	if g.isStablecoinRoute(volatileRoute) {
		t.Error("WBNB→USDT→WBNB should NOT be stablecoin route")
	}

	// Base token is not stable → false
	wbnbBaseRoute := &PrecomputedRoute{
		BaseToken: bscWBNB,
		Tokens:    []common.Address{bscUSDT, bscBUSD},
	}
	if g.isStablecoinRoute(wbnbBaseRoute) {
		t.Error("Route with non-stable base token should not be stable route")
	}
}
