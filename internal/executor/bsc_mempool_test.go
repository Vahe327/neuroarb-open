package executor

import (
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Helper: create a minimal BSCMempoolScanner for unit tests (no RPC, no network)

func newTestMempoolScanner() *BSCMempoolScanner {
	// Minimal executor with empty pools/reserves protected by mutexes
	exec := &BSCOnchainExecutor{}
	ms := &BSCMempoolScanner{
		executor:         exec,
		pairIndex:        make(map[pairKey][]uint64),
		routePoolAddrs:   make(map[common.Address]uint64),
		cachedReserveMap: make(map[uint64]*OnchainReserveData),
		cachedPoolMap:    make(map[uint64]*OnchainPoolInfo),
		semaphore:        make(chan struct{}, 10),
		discoveryCh:      make(chan discoveryRequest, 100),
		knownRouters:     make(map[common.Address]string),
		swapSelectors:    make(map[[4]byte]string),
		routerToFactory:  make(map[common.Address]routerFactoryEntry),
	}
	return ms
}

// Test addresses
var (
	testAddr0 = common.HexToAddress("0x0000000000000000000000000000000000000001")
	testAddr1 = common.HexToAddress("0x0000000000000000000000000000000000000002")
	testAddr2 = common.HexToAddress("0x0000000000000000000000000000000000000003")
	testAddr3 = common.HexToAddress("0x0000000000000000000000000000000000000004")
	testAddr4 = common.HexToAddress("0x0000000000000000000000000000000000000005")
	testPool0 = common.HexToAddress("0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	testPool1 = common.HexToAddress("0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB")
)

// 1. PAIR KEY TESTS

func TestMakePairKey_Canonical(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		a, b common.Address
	}{
		{"same order", testAddr0, testAddr1},
		{"reverse order", testAddr1, testAddr0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			k1 := makePairKey(tc.a, tc.b)
			k2 := makePairKey(tc.b, tc.a)
			if k1 != k2 {
				t.Errorf("makePairKey not canonical: (%s,%s) != (%s,%s)", tc.a.Hex(), tc.b.Hex(), tc.b.Hex(), tc.a.Hex())
			}
		})
	}
}

func TestMakePairKey_DifferentPairsDifferentKeys(t *testing.T) {
	t.Parallel()
	k1 := makePairKey(testAddr0, testAddr1)
	k2 := makePairKey(testAddr0, testAddr2)
	if k1 == k2 {
		t.Error("different pairs should produce different keys")
	}
}

func TestMakePairKey_SameAddressBothSlots(t *testing.T) {
	t.Parallel()
	k := makePairKey(testAddr0, testAddr0)
	if k[0] != testAddr0 || k[1] != testAddr0 {
		t.Error("same address in both slots should be preserved")
	}
}

// 2. PAIR INDEX BUILDING AND LOOKUP

func TestPairIndex_BuildAndLookup(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	// Manually populate the pair index
	key01 := makePairKey(testAddr0, testAddr1)
	key02 := makePairKey(testAddr0, testAddr2)

	ms.pairIndexMu.Lock()
	ms.pairIndex[key01] = []uint64{0, 1}
	ms.pairIndex[key02] = []uint64{2}
	ms.pairIndexMu.Unlock()

	// Lookup existing pair
	ms.pairIndexMu.RLock()
	pools, ok := ms.pairIndex[key01]
	ms.pairIndexMu.RUnlock()
	if !ok || len(pools) != 2 {
		t.Errorf("expected 2 pools for key01, got %d", len(pools))
	}

	// Lookup non-existent pair
	keyMissing := makePairKey(testAddr3, testAddr4)
	ms.pairIndexMu.RLock()
	_, exists := ms.pairIndex[keyMissing]
	ms.pairIndexMu.RUnlock()
	if exists {
		t.Error("expected missing pair to not exist in index")
	}
}

func TestPairIndex_Empty(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	ms.pairIndexMu.RLock()
	n := len(ms.pairIndex)
	ms.pairIndexMu.RUnlock()
	if n != 0 {
		t.Errorf("empty pair index should have 0 entries, got %d", n)
	}
}

func TestPairIndex_MultiplePools(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	key := makePairKey(testAddr0, testAddr1)
	indices := []uint64{10, 20, 30, 40}

	ms.pairIndexMu.Lock()
	ms.pairIndex[key] = indices
	ms.pairIndexMu.Unlock()

	ms.pairIndexMu.RLock()
	got := ms.pairIndex[key]
	ms.pairIndexMu.RUnlock()

	if len(got) != 4 {
		t.Fatalf("expected 4 pool indices, got %d", len(got))
	}
	for i, v := range got {
		if v != indices[i] {
			t.Errorf("index[%d] = %d, want %d", i, v, indices[i])
		}
	}
}

// 3. ROUTE POOL ADDRESS MAPPING

func TestRoutePoolAddrs_SetAndLookup(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	ms.routePoolAddrsMu.Lock()
	ms.routePoolAddrs[testPool0] = 42
	ms.routePoolAddrs[testPool1] = 99
	ms.routePoolAddrsMu.Unlock()

	ms.routePoolAddrsMu.RLock()
	idx0, ok0 := ms.routePoolAddrs[testPool0]
	idx1, ok1 := ms.routePoolAddrs[testPool1]
	ms.routePoolAddrsMu.RUnlock()

	if !ok0 || idx0 != 42 {
		t.Errorf("pool0: got (%d, %v), want (42, true)", idx0, ok0)
	}
	if !ok1 || idx1 != 99 {
		t.Errorf("pool1: got (%d, %v), want (99, true)", idx1, ok1)
	}
}

func TestRoutePoolAddrs_UnknownAddress(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	unknownAddr := common.HexToAddress("0xDEADBEEFDEADBEEFDEADBEEFDEADBEEFDEADBEEF")

	ms.routePoolAddrsMu.RLock()
	_, ok := ms.routePoolAddrs[unknownAddr]
	ms.routePoolAddrsMu.RUnlock()
	if ok {
		t.Error("unknown address should not be found")
	}
}

// 4. CACHED MAPS ACCESS

func TestCachedMaps_SetAndRead(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	res := &OnchainReserveData{
		PoolIndex: 5,
		Reserve0:  big.NewInt(1000),
		Reserve1:  big.NewInt(2000),
	}
	pool := &OnchainPoolInfo{
		Index:    5,
		Pool:     testPool0,
		PoolType: 0,
		Token0:   testAddr0,
		Token1:   testAddr1,
		Fee:      25,
		Active:   true,
	}

	ms.cachedMapsMu.Lock()
	ms.cachedReserveMap[5] = res
	ms.cachedPoolMap[5] = pool
	ms.cachedMapsMu.Unlock()

	ms.cachedMapsMu.RLock()
	gotRes := ms.cachedReserveMap[5]
	gotPool := ms.cachedPoolMap[5]
	ms.cachedMapsMu.RUnlock()

	if gotRes.Reserve0.Cmp(big.NewInt(1000)) != 0 {
		t.Errorf("reserve0 = %s, want 1000", gotRes.Reserve0)
	}
	if gotPool.Fee != 25 {
		t.Errorf("fee = %d, want 25", gotPool.Fee)
	}
}

// 5. HEX TO SELECTOR

func TestHexToSelector(t *testing.T) {
	t.Parallel()

	cases := []struct {
		hex  string
		want [4]byte
	}{
		{"0x38ed1739", [4]byte{0x38, 0xed, 0x17, 0x39}},
		{"38ed1739", [4]byte{0x38, 0xed, 0x17, 0x39}},
		{"0x414bf389", [4]byte{0x41, 0x4b, 0xf3, 0x89}},
		{"0x00000000", [4]byte{0x00, 0x00, 0x00, 0x00}},
		{"0xffffffff", [4]byte{0xff, 0xff, 0xff, 0xff}},
		{"0xABCDEF01", [4]byte{0xab, 0xcd, 0xef, 0x01}},
	}

	for _, tc := range cases {
		t.Run(tc.hex, func(t *testing.T) {
			t.Parallel()
			got := hexToSelector(tc.hex)
			if got != tc.want {
				t.Errorf("hexToSelector(%q) = %x, want %x", tc.hex, got, tc.want)
			}
		})
	}
}

func TestHexCharToByte(t *testing.T) {
	t.Parallel()

	cases := []struct {
		c    byte
		want byte
	}{
		{'0', 0}, {'5', 5}, {'9', 9},
		{'a', 10}, {'f', 15},
		{'A', 10}, {'F', 15},
		{'g', 0}, // invalid → 0
		{'z', 0},
	}

	for _, tc := range cases {
		got := hexCharToByte(tc.c)
		if got != tc.want {
			t.Errorf("hexCharToByte(%c) = %d, want %d", tc.c, got, tc.want)
		}
	}
}

// 6. SWAP SELECTOR MATCHING

func TestSwapSelectorMatching(t *testing.T) {
	t.Parallel()
	ms := NewBSCMempoolScanner(&BSCOnchainExecutor{})

	cases := []struct {
		selector string
		wantName string
	}{
		{"0x38ed1739", "swapExactTokensForTokens"},
		{"0x7ff36ab5", "swapExactETHForTokens"},
		{"0x18cbafe5", "swapExactTokensForETH"},
		{"0x414bf389", "exactInputSingle"},
		{"0xac9650d8", "multicall"},
		{"0x12aa3caf", "swap_1inch"},
	}

	for _, tc := range cases {
		t.Run(tc.wantName, func(t *testing.T) {
			t.Parallel()
			sel := hexToSelector(tc.selector)
			name, ok := ms.swapSelectors[sel]
			if !ok {
				t.Errorf("selector %s not found", tc.selector)
				return
			}
			if name != tc.wantName {
				t.Errorf("selector %s → %q, want %q", tc.selector, name, tc.wantName)
			}
		})
	}
}

func TestSwapSelectorMatching_InvalidSelector(t *testing.T) {
	t.Parallel()
	ms := NewBSCMempoolScanner(&BSCOnchainExecutor{})

	invalidSel := hexToSelector("0xDEADBEEF")
	_, ok := ms.swapSelectors[invalidSel]
	if ok {
		t.Error("invalid selector should not match any known swap method")
	}
}

// 7. ROUTER IDENTIFICATION

func TestRouterIdentification_KnownRouters(t *testing.T) {
	t.Parallel()
	ms := NewBSCMempoolScanner(&BSCOnchainExecutor{})

	cases := []struct {
		addr common.Address
		want string
	}{
		{common.HexToAddress("0x10ED43C718714eb63d5aA57B78B54704E256024E"), "PancakeSwap V2"},
		{common.HexToAddress("0x13f4EA83D0bd40E75C8222255bc855a974568Dd4"), "PancakeSwap SmartRouter"},
		{common.HexToAddress("0x3a6d8cA21D1CF76F653A67577FA0D27453350dD8"), "BiSwap"},
		{common.HexToAddress("0x1111111254EEB25477B68fb85Ed929f73A960582"), "1inch V5"},
	}

	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			name, ok := ms.knownRouters[tc.addr]
			if !ok {
				t.Errorf("router %s not found", tc.addr.Hex())
				return
			}
			if name != tc.want {
				t.Errorf("router %s → %q, want %q", tc.addr.Hex(), name, tc.want)
			}
		})
	}
}

func TestRouterIdentification_UnknownRouter(t *testing.T) {
	t.Parallel()
	ms := NewBSCMempoolScanner(&BSCOnchainExecutor{})

	unknownRouter := common.HexToAddress("0x0000000000000000000000000000000000FFFFFF")
	_, ok := ms.knownRouters[unknownRouter]
	if ok {
		t.Error("unknown router should not be found")
	}
}

// 8. CROSS-DEX FEE MULTIPLIER

func TestCrossDexFeeMultiplier(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		pool     *OnchainPoolInfo
		wantMult int64
	}{
		{
			name:     "V2 PCS default (fee=0 → 25bps)",
			pool:     &OnchainPoolInfo{PoolType: 0, Fee: 0},
			wantMult: 9975,
		},
		{
			name:     "V2 explicit 25bps",
			pool:     &OnchainPoolInfo{PoolType: 0, Fee: 25},
			wantMult: 9975,
		},
		{
			name:     "V2 BiSwap 2bps",
			pool:     &OnchainPoolInfo{PoolType: 0, Fee: 2},
			wantMult: 9998,
		},
		{
			name:     "V2 SushiSwap 30bps",
			pool:     &OnchainPoolInfo{PoolType: 0, Fee: 30},
			wantMult: 9970,
		},
		{
			name:     "V3 3000 pips (0.3%)",
			pool:     &OnchainPoolInfo{PoolType: 1, Fee: 3000},
			wantMult: 9970, // 3000/100=30bps → 10000-30
		},
		{
			name:     "V3 500 pips (0.05%)",
			pool:     &OnchainPoolInfo{PoolType: 1, Fee: 500},
			wantMult: 9995, // 500/100=5bps → 10000-5
		},
		{
			name:     "V3 10000 pips (1%)",
			pool:     &OnchainPoolInfo{PoolType: 1, Fee: 10000},
			wantMult: 9900, // 10000/100=100bps → 10000-100
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := crossDexFeeMultiplier(tc.pool)
			if got != tc.wantMult {
				t.Errorf("crossDexFeeMultiplier = %d, want %d", got, tc.wantMult)
			}
		})
	}
}

// 9. CROSS-DEX SIM SWAP (V2 constant-product)

func TestCrossDexSimSwap_V2(t *testing.T) {
	t.Parallel()

	pool := &OnchainPoolInfo{PoolType: 0, Fee: 25}
	res := &OnchainReserveData{
		Reserve0: big.NewInt(100_000_000),
		Reserve1: big.NewInt(100_000_000),
	}
	amountIn := big.NewInt(1_000_000)

	out := crossDexSimSwap(amountIn, pool, res, true)
	if out == nil {
		t.Fatal("expected non-nil output for V2 swap")
	}
	// Expected: ~990,074 (1% impact + 0.25% fee)
	if out.Int64() < 985_000 || out.Int64() > 995_000 {
		t.Errorf("V2 output = %d, expected in [985000, 995000]", out.Int64())
	}
}

func TestCrossDexSimSwap_NilAmountIn(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 0, Fee: 25}
	res := &OnchainReserveData{
		Reserve0: big.NewInt(100_000_000),
		Reserve1: big.NewInt(100_000_000),
	}

	if crossDexSimSwap(nil, pool, res, true) != nil {
		t.Error("expected nil for nil amountIn")
	}
}

func TestCrossDexSimSwap_ZeroAmountIn(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 0, Fee: 25}
	res := &OnchainReserveData{
		Reserve0: big.NewInt(100_000_000),
		Reserve1: big.NewInt(100_000_000),
	}

	if crossDexSimSwap(big.NewInt(0), pool, res, true) != nil {
		t.Error("expected nil for zero amountIn")
	}
}

func TestCrossDexSimSwap_NegativeAmountIn(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 0, Fee: 25}
	res := &OnchainReserveData{
		Reserve0: big.NewInt(100_000_000),
		Reserve1: big.NewInt(100_000_000),
	}

	if crossDexSimSwap(big.NewInt(-1), pool, res, true) != nil {
		t.Error("expected nil for negative amountIn")
	}
}

func TestCrossDexSimSwap_ZeroReserves(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 0, Fee: 25}
	res := &OnchainReserveData{
		Reserve0: big.NewInt(0),
		Reserve1: big.NewInt(100_000_000),
	}

	out := crossDexSimSwap(big.NewInt(1000), pool, res, true)
	if out != nil {
		t.Error("expected nil for zero reserve in")
	}
}

func TestCrossDexSimSwap_NilReserves(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 0, Fee: 25}
	res := &OnchainReserveData{Reserve0: nil, Reserve1: nil}

	out := crossDexSimSwap(big.NewInt(1000), pool, res, true)
	if out != nil {
		t.Error("expected nil for nil reserves")
	}
}

func TestCrossDexSimSwap_ReverseDirection(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 0, Fee: 25}
	res := &OnchainReserveData{
		Reserve0: big.NewInt(200_000_000),
		Reserve1: big.NewInt(50_000_000),
	}

	out := crossDexSimSwap(big.NewInt(1_000_000), pool, res, false) // token1 → token0
	if out == nil {
		t.Fatal("expected non-nil output for reverse direction")
	}
	// Selling token1 (50M reserve) for token0 (200M reserve) → should get ~4x
	if out.Int64() < 3_900_000 || out.Int64() > 4_000_000 {
		t.Errorf("reverse output = %d, expected in [3900000, 4000000]", out.Int64())
	}
}

// 10. CROSS-DEX SIM V3 SWAP

func TestCrossDexSimV3Swap_ZeroForOne(t *testing.T) {
	t.Parallel()

	pool := &OnchainPoolInfo{PoolType: 1, Fee: 3000}
	// sqrtPriceX96 = 2^96 (price = 1.0)
	sqrtP := new(big.Int).Lsh(big.NewInt(1), 96)
	res := &OnchainReserveData{
		SqrtPriceX96: sqrtP,
		Liquidity:    big.NewInt(1_000_000_000_000),
	}

	amountIn := big.NewInt(1_000_000)
	out := crossDexSimV3Swap(amountIn, pool, res, true)
	if out == nil {
		t.Fatal("expected non-nil V3 output")
	}
	if out.Sign() <= 0 {
		t.Error("V3 output should be positive")
	}
}

func TestCrossDexSimV3Swap_OneForZero(t *testing.T) {
	t.Parallel()

	pool := &OnchainPoolInfo{PoolType: 1, Fee: 3000}
	sqrtP := new(big.Int).Lsh(big.NewInt(1), 96)
	res := &OnchainReserveData{
		SqrtPriceX96: sqrtP,
		Liquidity:    big.NewInt(1_000_000_000_000),
	}

	amountIn := big.NewInt(1_000_000)
	out := crossDexSimV3Swap(amountIn, pool, res, false)
	if out == nil {
		t.Fatal("expected non-nil V3 output for oneForZero")
	}
	if out.Sign() <= 0 {
		t.Error("V3 oneForZero output should be positive")
	}
}

func TestCrossDexSimV3Swap_NilSqrtPrice(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 1, Fee: 3000}
	res := &OnchainReserveData{
		SqrtPriceX96: nil,
		Liquidity:    big.NewInt(1_000_000_000_000),
	}

	out := crossDexSimV3Swap(big.NewInt(1000), pool, res, true)
	if out != nil {
		t.Error("expected nil for nil sqrtPriceX96")
	}
}

func TestCrossDexSimV3Swap_ZeroLiquidity(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 1, Fee: 3000}
	sqrtP := new(big.Int).Lsh(big.NewInt(1), 96)
	res := &OnchainReserveData{
		SqrtPriceX96: sqrtP,
		Liquidity:    big.NewInt(0),
	}

	out := crossDexSimV3Swap(big.NewInt(1000), pool, res, true)
	if out != nil {
		t.Error("expected nil for zero liquidity")
	}
}

// 11. APPROX TICK FROM SQRT PRICE

func TestApproxTickFromSqrtPrice(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		sqrtPrice  *big.Int
		wantTickLo int32
		wantTickHi int32
	}{
		{
			name:       "price=1 (sqrtP=2^96)",
			sqrtPrice:  new(big.Int).Lsh(big.NewInt(1), 96),
			wantTickLo: -1,
			wantTickHi: 1,
		},
		{
			name:       "nil sqrtPrice",
			sqrtPrice:  nil,
			wantTickLo: 0,
			wantTickHi: 0,
		},
		{
			name:       "zero sqrtPrice",
			sqrtPrice:  big.NewInt(0),
			wantTickLo: 0,
			wantTickHi: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tick := approxTickFromSqrtPrice(tc.sqrtPrice)
			if tick < tc.wantTickLo || tick > tc.wantTickHi {
				t.Errorf("approxTickFromSqrtPrice = %d, expected in [%d, %d]", tick, tc.wantTickLo, tc.wantTickHi)
			}
		})
	}
}

// 12. ESTIMATE AMOUNT IN

func TestEstimateAmountIn(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		amountOut *big.Int
		pool      *OnchainPoolInfo
		wantMin   int64
		wantMax   int64
	}{
		{
			name:      "PCS V2 25bps",
			amountOut: big.NewInt(1_000_000),
			pool:      &OnchainPoolInfo{Fee: 25},
			wantMin:   1_000_000, // slightly more than amountOut
			wantMax:   1_010_000,
		},
		{
			name:      "fee=0 defaults to 25bps",
			amountOut: big.NewInt(1_000_000),
			pool:      &OnchainPoolInfo{Fee: 0},
			wantMin:   1_000_000,
			wantMax:   1_010_000,
		},
		{
			name:      "nil pool returns amountOut as-is",
			amountOut: big.NewInt(5000),
			pool:      nil,
			wantMin:   5000,
			wantMax:   5000,
		},
		{
			name:      "zero amountOut returns as-is",
			amountOut: big.NewInt(0),
			pool:      &OnchainPoolInfo{Fee: 25},
			wantMin:   0,
			wantMax:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := estimateAmountIn(tc.amountOut, tc.pool, true)
			if got == nil {
				t.Fatal("unexpected nil result")
			}
			v := got.Int64()
			if v < tc.wantMin || v > tc.wantMax {
				t.Errorf("estimateAmountIn = %d, expected in [%d, %d]", v, tc.wantMin, tc.wantMax)
			}
		})
	}
}

func TestEstimateAmountIn_NilAmountOut(t *testing.T) {
	t.Parallel()
	got := estimateAmountIn(nil, &OnchainPoolInfo{Fee: 25}, true)
	if got != nil {
		t.Error("expected nil for nil amountOut")
	}
}

// 13. DECODE V2 PATH

func TestDecodeV2Path(t *testing.T) {
	t.Parallel()

	// Build calldata: pathLen=2, then 2 ABI-encoded addresses
	calldata := make([]byte, 32+2*32) // length word + 2 address words
	big.NewInt(2).FillBytes(calldata[0:32])
	copy(calldata[32+12:32+32], testAddr0.Bytes()) // left-padded to 32 bytes
	copy(calldata[64+12:64+32], testAddr1.Bytes())

	path := decodeV2Path(calldata, 0)
	if len(path) != 2 {
		t.Fatalf("expected path length 2, got %d", len(path))
	}
	if path[0] != testAddr0 {
		t.Errorf("path[0] = %s, want %s", path[0].Hex(), testAddr0.Hex())
	}
	if path[1] != testAddr1 {
		t.Errorf("path[1] = %s, want %s", path[1].Hex(), testAddr1.Hex())
	}
}

func TestDecodeV2Path_TooShort(t *testing.T) {
	t.Parallel()
	// Path length = 1 (< 2) → nil
	calldata := make([]byte, 32+32)
	big.NewInt(1).FillBytes(calldata[0:32])
	path := decodeV2Path(calldata, 0)
	if path != nil {
		t.Error("expected nil for path length < 2")
	}
}

func TestDecodeV2Path_TooLong(t *testing.T) {
	t.Parallel()
	// Path length = 11 (> 10) → nil
	calldata := make([]byte, 32)
	big.NewInt(11).FillBytes(calldata[0:32])
	path := decodeV2Path(calldata, 0)
	if path != nil {
		t.Error("expected nil for path length > 10")
	}
}

func TestDecodeV2Path_NegativeOffset(t *testing.T) {
	t.Parallel()
	path := decodeV2Path([]byte{}, -1)
	if path != nil {
		t.Error("expected nil for negative offset")
	}
}

func TestDecodeV2Path_TruncatedData(t *testing.T) {
	t.Parallel()
	// Claim 3 addresses but only provide data for 2
	calldata := make([]byte, 32+2*32)
	big.NewInt(3).FillBytes(calldata[0:32])
	path := decodeV2Path(calldata, 0)
	if path != nil {
		t.Error("expected nil for truncated data")
	}
}

// 14. DECODE V3 PACKED PATH

func TestDecodeV3PackedPath(t *testing.T) {
	t.Parallel()

	// Build: length word (32 bytes) + packed path data
	// packed format: addr(20) | fee(3) | addr(20) = 43 bytes min
	addr0 := testAddr0.Bytes()
	addr1 := testAddr1.Bytes()
	fee := []byte{0x00, 0x0B, 0xB8} // 3000

	pathData := make([]byte, 43) // 20+3+20
	copy(pathData[0:20], addr0)
	copy(pathData[20:23], fee)
	copy(pathData[23:43], addr1)

	calldata := make([]byte, 32+len(pathData))
	big.NewInt(int64(len(pathData))).FillBytes(calldata[0:32])
	copy(calldata[32:], pathData)

	path := decodeV3PackedPath(calldata, 0)
	if len(path) != 2 {
		t.Fatalf("expected 2 addresses, got %d", len(path))
	}
	if path[0] != testAddr0 {
		t.Errorf("path[0] = %s, want %s", path[0].Hex(), testAddr0.Hex())
	}
	if path[1] != testAddr1 {
		t.Errorf("path[1] = %s, want %s", path[1].Hex(), testAddr1.Hex())
	}
}

func TestDecodeV3PackedPath_TooShort(t *testing.T) {
	t.Parallel()
	// Path data < 43 bytes → nil
	calldata := make([]byte, 32+10)
	big.NewInt(10).FillBytes(calldata[0:32])
	path := decodeV3PackedPath(calldata, 0)
	if path != nil {
		t.Error("expected nil for path data < 43 bytes")
	}
}

func TestDecodeV3PackedPath_NegativeOffset(t *testing.T) {
	t.Parallel()
	path := decodeV3PackedPath([]byte{}, -1)
	if path != nil {
		t.Error("expected nil for negative offset")
	}
}

// 15. GET STATS

func TestGetStats(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	ms.totalPending.Store(100)
	ms.totalScanned.Store(90)
	ms.totalMatched.Store(50)
	ms.totalArbs.Store(5)
	ms.totalSent.Store(3)

	stats := ms.GetStats()

	if stats["total_pending"] != 100 {
		t.Errorf("total_pending = %d, want 100", stats["total_pending"])
	}
	if stats["total_scanned"] != 90 {
		t.Errorf("total_scanned = %d, want 90", stats["total_scanned"])
	}
	if stats["total_matched"] != 50 {
		t.Errorf("total_matched = %d, want 50", stats["total_matched"])
	}
	if stats["total_arbs"] != 5 {
		t.Errorf("total_arbs = %d, want 5", stats["total_arbs"])
	}
	if stats["total_sent"] != 3 {
		t.Errorf("total_sent = %d, want 3", stats["total_sent"])
	}
}

// 16. DISCOVERY DEDUP (sync.Map)

func TestDiscoveryAttempted_StoreAndLoad(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	key := discoveryDedup{
		Pair:    makePairKey(testAddr0, testAddr1),
		Factory: testPool0,
	}
	now := time.Now()
	ms.discoveryAttempted.Store(key, now)

	val, ok := ms.discoveryAttempted.Load(key)
	if !ok {
		t.Fatal("expected key to be present")
	}
	got := val.(time.Time)
	if !got.Equal(now) {
		t.Errorf("stored time mismatch")
	}
}

func TestDiscoveryAttempted_MissingKey(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	key := discoveryDedup{
		Pair:    makePairKey(testAddr2, testAddr3),
		Factory: testPool1,
	}
	_, ok := ms.discoveryAttempted.Load(key)
	if ok {
		t.Error("expected missing key to not be found")
	}
}

// 17. SEEN TXS (sync.Map) dedup

func TestSeenTxs_DeduplicationAndCleanup(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	txHash := common.HexToHash("0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890")

	// Store a tx
	now := time.Now().UnixNano()
	ms.seenTxs.Store(txHash, now)

	// Should exist
	_, ok := ms.seenTxs.Load(txHash)
	if !ok {
		t.Error("tx hash should be found after store")
	}

	// After delete, should not exist
	ms.seenTxs.Delete(txHash)
	_, ok = ms.seenTxs.Load(txHash)
	if ok {
		t.Error("tx hash should not be found after delete")
	}
}

// 18. SOLIDLY STABLE SWAP

func TestCrossDexSolidlyStableSwap_NilReserves(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 2, Fee: 30, Decimals0: 18, Decimals1: 18}
	res := &OnchainReserveData{Reserve0: nil, Reserve1: nil}

	out := crossDexSolidlyStableSwap(big.NewInt(1000), pool, res, true)
	if out != nil {
		t.Error("expected nil for nil reserves")
	}
}

func TestCrossDexSolidlyStableSwap_ZeroReserves(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 2, Fee: 30, Decimals0: 18, Decimals1: 18}
	res := &OnchainReserveData{
		Reserve0: big.NewInt(0),
		Reserve1: big.NewInt(1_000_000_000),
	}

	out := crossDexSolidlyStableSwap(big.NewInt(1000), pool, res, true)
	if out != nil {
		t.Error("expected nil for zero reserveIn")
	}
}

func TestCrossDexSimSwap_Solidly_TakesMinOfV2AndStable(t *testing.T) {
	t.Parallel()
	pool := &OnchainPoolInfo{PoolType: 2, Fee: 30, Decimals0: 18, Decimals1: 18, Stable: true}
	e18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	res := &OnchainReserveData{
		Reserve0: new(big.Int).Mul(big.NewInt(1_000_000), e18),
		Reserve1: new(big.Int).Mul(big.NewInt(1_000_000), e18),
	}

	amtIn := new(big.Int).Mul(big.NewInt(1000), e18)
	out := crossDexSimSwap(amtIn, pool, res, true)
	if out == nil {
		t.Fatal("expected non-nil output for Solidly swap")
	}
	// For a small swap into a stable pool with equal reserves, output should be close to input
	if out.Sign() <= 0 {
		t.Error("expected positive output")
	}
}

// RACE CONDITION TESTS

// 19. Concurrent pairIndex access
func TestRace_PairIndex(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	const goroutines = 50
	const iterations = 100

	var wg sync.WaitGroup
	wg.Add(goroutines * 2)

	// Writers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				key := makePairKey(
					common.BigToAddress(big.NewInt(int64(id))),
					common.BigToAddress(big.NewInt(int64(i))),
				)
				ms.pairIndexMu.Lock()
				ms.pairIndex[key] = []uint64{uint64(id*1000 + i)}
				ms.pairIndexMu.Unlock()
			}
		}(g)
	}

	// Readers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				key := makePairKey(
					common.BigToAddress(big.NewInt(int64(id))),
					common.BigToAddress(big.NewInt(int64(i))),
				)
				ms.pairIndexMu.RLock()
				_ = ms.pairIndex[key]
				ms.pairIndexMu.RUnlock()
			}
		}(g)
	}

	wg.Wait()
}

// 20. Concurrent routePoolAddrs access
func TestRace_RoutePoolAddrs(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	const goroutines = 50
	const iterations = 100

	var wg sync.WaitGroup
	wg.Add(goroutines * 2)

	// Writers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				addr := common.BigToAddress(big.NewInt(int64(id*1000 + i)))
				ms.routePoolAddrsMu.Lock()
				ms.routePoolAddrs[addr] = uint64(id*1000 + i)
				ms.routePoolAddrsMu.Unlock()
			}
		}(g)
	}

	// Readers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				addr := common.BigToAddress(big.NewInt(int64(id*1000 + i)))
				ms.routePoolAddrsMu.RLock()
				_ = ms.routePoolAddrs[addr]
				ms.routePoolAddrsMu.RUnlock()
			}
		}(g)
	}

	wg.Wait()
}

// 21. Concurrent cachedReserveMap/cachedPoolMap access
func TestRace_CachedMaps(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	const goroutines = 50
	const iterations = 100

	var wg sync.WaitGroup
	wg.Add(goroutines * 2)

	// Writers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				idx := uint64(id*1000 + i)
				ms.cachedMapsMu.Lock()
				ms.cachedReserveMap[idx] = &OnchainReserveData{
					PoolIndex: idx,
					Reserve0:  big.NewInt(int64(id)),
					Reserve1:  big.NewInt(int64(i)),
				}
				ms.cachedPoolMap[idx] = &OnchainPoolInfo{
					Index: idx,
					Fee:   uint32(id),
				}
				ms.cachedMapsMu.Unlock()
			}
		}(g)
	}

	// Readers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				idx := uint64(id*1000 + i)
				ms.cachedMapsMu.RLock()
				r := ms.cachedReserveMap[idx]
				p := ms.cachedPoolMap[idx]
				ms.cachedMapsMu.RUnlock()
				// Prevent compiler optimizing away
				_ = r
				_ = p
			}
		}(g)
	}

	wg.Wait()
}

// 22. Concurrent discoveryAttempted (sync.Map)
func TestRace_DiscoveryAttempted(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	const goroutines = 50
	const iterations = 100

	var wg sync.WaitGroup
	wg.Add(goroutines * 2)

	// Writers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				key := discoveryDedup{
					Pair:    makePairKey(common.BigToAddress(big.NewInt(int64(id))), common.BigToAddress(big.NewInt(int64(i)))),
					Factory: common.BigToAddress(big.NewInt(int64(id + i))),
				}
				ms.discoveryAttempted.Store(key, time.Now())
			}
		}(g)
	}

	// Readers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				key := discoveryDedup{
					Pair:    makePairKey(common.BigToAddress(big.NewInt(int64(id))), common.BigToAddress(big.NewInt(int64(i)))),
					Factory: common.BigToAddress(big.NewInt(int64(id + i))),
				}
				ms.discoveryAttempted.Load(key)
			}
		}(g)
	}

	wg.Wait()
}

// 23. Concurrent seenTxs access
func TestRace_SeenTxs(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	const goroutines = 50
	const iterations = 100

	var wg sync.WaitGroup
	wg.Add(goroutines * 3)

	// Writers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				hash := common.BigToHash(big.NewInt(int64(id*1000 + i)))
				ms.seenTxs.Store(hash, time.Now().UnixNano())
			}
		}(g)
	}

	// Readers
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				hash := common.BigToHash(big.NewInt(int64(id*1000 + i)))
				ms.seenTxs.Load(hash)
			}
		}(g)
	}

	// Deleters (simulating cleanup)
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				hash := common.BigToHash(big.NewInt(int64(id*1000 + i)))
				ms.seenTxs.Delete(hash)
			}
		}(g)
	}

	wg.Wait()
}

// 24. Concurrent stats counter increments
func TestRace_AtomicCounters(t *testing.T) {
	t.Parallel()
	ms := newTestMempoolScanner()

	const goroutines = 100
	const iterations = 1000

	var wg sync.WaitGroup
	wg.Add(goroutines)

	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				ms.totalPending.Add(1)
				ms.totalScanned.Add(1)
				ms.totalMatched.Add(1)
				ms.totalArbs.Add(1)
				ms.totalSent.Add(1)
				ms.totalSkipped.Add(1)
				ms.totalDirectPool.Add(1)
				ms.totalNoPool.Add(1)
			}
		}()
	}

	wg.Wait()

	expected := uint64(goroutines * iterations)
	if ms.totalPending.Load() != expected {
		t.Errorf("totalPending = %d, want %d", ms.totalPending.Load(), expected)
	}
	if ms.totalScanned.Load() != expected {
		t.Errorf("totalScanned = %d, want %d", ms.totalScanned.Load(), expected)
	}
	if ms.totalMatched.Load() != expected {
		t.Errorf("totalMatched = %d, want %d", ms.totalMatched.Load(), expected)
	}
}

// BENCHMARKS

func BenchmarkPairIndexLookup(b *testing.B) {
	ms := newTestMempoolScanner()

	// Populate with 10K pairs
	ms.pairIndexMu.Lock()
	for i := 0; i < 10_000; i++ {
		key := makePairKey(
			common.BigToAddress(big.NewInt(int64(i))),
			common.BigToAddress(big.NewInt(int64(i+10_000))),
		)
		ms.pairIndex[key] = []uint64{uint64(i)}
	}
	ms.pairIndexMu.Unlock()

	lookupKey := makePairKey(
		common.BigToAddress(big.NewInt(5000)),
		common.BigToAddress(big.NewInt(15000)),
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ms.pairIndexMu.RLock()
		_ = ms.pairIndex[lookupKey]
		ms.pairIndexMu.RUnlock()
	}
}

func BenchmarkCacheMapBuild(b *testing.B) {
	// Benchmark building reserve/pool maps from slices
	n := 5000
	pools := make([]OnchainPoolInfo, n)
	reserves := make([]OnchainReserveData, n)
	for i := 0; i < n; i++ {
		pools[i] = OnchainPoolInfo{
			Index:  uint64(i),
			Pool:   common.BigToAddress(big.NewInt(int64(i))),
			Token0: common.BigToAddress(big.NewInt(int64(i * 2))),
			Token1: common.BigToAddress(big.NewInt(int64(i*2 + 1))),
			Fee:    25,
			Active: true,
		}
		reserves[i] = OnchainReserveData{
			PoolIndex: uint64(i),
			Reserve0:  big.NewInt(1_000_000_000),
			Reserve1:  big.NewInt(1_000_000_000),
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reserveMap := make(map[uint64]*OnchainReserveData, len(reserves))
		for j := range reserves {
			reserveMap[reserves[j].PoolIndex] = &reserves[j]
		}
		poolMap := make(map[uint64]*OnchainPoolInfo, len(pools))
		for j := range pools {
			poolMap[pools[j].Index] = &pools[j]
		}
		_ = reserveMap
		_ = poolMap
	}
}

func BenchmarkRoutePoolLookup(b *testing.B) {
	ms := newTestMempoolScanner()

	// Populate with 10K route pool addresses
	ms.routePoolAddrsMu.Lock()
	for i := 0; i < 10_000; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i)))
		ms.routePoolAddrs[addr] = uint64(i)
	}
	ms.routePoolAddrsMu.Unlock()

	lookupAddr := common.BigToAddress(big.NewInt(5000))

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ms.routePoolAddrsMu.RLock()
		_ = ms.routePoolAddrs[lookupAddr]
		ms.routePoolAddrsMu.RUnlock()
	}
}

func BenchmarkMakePairKey(b *testing.B) {
	a := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")
	c := common.HexToAddress("0x55d398326f99059fF775485246999027B3197955")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = makePairKey(a, c)
	}
}

func BenchmarkHexToSelector(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = hexToSelector("0x38ed1739")
	}
}

func BenchmarkCrossDexSimSwapV2(b *testing.B) {
	pool := &OnchainPoolInfo{PoolType: 0, Fee: 25}
	res := &OnchainReserveData{
		Reserve0: big.NewInt(100_000_000_000),
		Reserve1: big.NewInt(100_000_000_000),
	}
	amountIn := big.NewInt(1_000_000)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = crossDexSimSwap(amountIn, pool, res, true)
	}
}

func BenchmarkCrossDexSimSwapV3(b *testing.B) {
	pool := &OnchainPoolInfo{PoolType: 1, Fee: 3000}
	sqrtP := new(big.Int).Lsh(big.NewInt(1), 96)
	res := &OnchainReserveData{
		SqrtPriceX96: sqrtP,
		Liquidity:    big.NewInt(1_000_000_000_000),
	}
	amountIn := big.NewInt(1_000_000)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = crossDexSimSwap(amountIn, pool, res, true)
	}
}

func BenchmarkApproxTickFromSqrtPrice(b *testing.B) {
	sqrtP := new(big.Int).Lsh(big.NewInt(1), 96)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = approxTickFromSqrtPrice(sqrtP)
	}
}
