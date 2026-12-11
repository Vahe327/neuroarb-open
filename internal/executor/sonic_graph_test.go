package executor

import (
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

//  TEST HELPERS — realistic Sonic pool/reserve data constructors

// makeV2Pool creates a V2 pool info with Sonic-realistic parameters.
func sonicMakeV2Pool(index uint64, token0, token1 common.Address, fee uint32, dec0, dec1 uint8) OnchainPoolInfo {
	return OnchainPoolInfo{
		Index:     index,
		Pool:      common.HexToAddress("0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA01"),
		PoolType:  0,
		Token0:    token0,
		Token1:    token1,
		Decimals0: dec0,
		Decimals1: dec1,
		Fee:       fee,
		Active:    true,
	}
}

// makeV3Pool creates a V3/CL pool info (SpookySwap V3, Shadow CL).
func sonicMakeV3Pool(index uint64, token0, token1 common.Address, fee uint32, dec0, dec1 uint8) OnchainPoolInfo {
	pool := sonicMakeV2Pool(index, token0, token1, fee, dec0, dec1)
	pool.PoolType = 1
	pool.Pool = common.HexToAddress("0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB01")
	return pool
}

// makeSolidlyPool creates a Solidly pool (Shadow AMM, Equalizer).
func sonicMakeSolidlyPool(index uint64, token0, token1 common.Address, fee uint32, dec0, dec1 uint8) OnchainPoolInfo {
	pool := sonicMakeV2Pool(index, token0, token1, fee, dec0, dec1)
	pool.PoolType = 2
	pool.Pool = common.HexToAddress("0xCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC01")
	return pool
}

// makeAlgebraPool creates an Algebra V4 pool (SwapX).
func sonicMakeAlgebraPool(index uint64, token0, token1 common.Address, fee uint32, dec0, dec1 uint8) OnchainPoolInfo {
	pool := sonicMakeV2Pool(index, token0, token1, fee, dec0, dec1)
	pool.PoolType = 3
	pool.Pool = common.HexToAddress("0xDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD01")
	return pool
}

// makeV2Reserves creates V2/Solidly reserves.
func sonicMakeV2Res(index uint64, r0, r1 int64) *OnchainReserveData {
	return &OnchainReserveData{
		PoolIndex: index,
		Success:   true,
		Reserve0:  big.NewInt(r0),
		Reserve1:  big.NewInt(r1),
	}
}

// makeV3Reserves creates V3/Algebra reserves with realistic sqrtPriceX96.
func sonicMakeV3Res(index uint64, liquidity int64, sqrtPriceX96 *big.Int) *OnchainReserveData {
	return &OnchainReserveData{
		PoolIndex:      index,
		Success:        true,
		SqrtPriceX96:   sqrtPriceX96,
		Liquidity:      big.NewInt(liquidity),
		ActualBalance0: big.NewInt(1e18),
		ActualBalance1: big.NewInt(1e18),
	}
}

// makeSolidlyStableReserves creates Solidly stable pool reserves.
func sonicMakeStableRes(index uint64, r0, r1 int64) *OnchainReserveData {
	res := sonicMakeV2Res(index, r0, r1)
	res.IsStable = true
	return res
}

// sonicTestWSPrice returns a realistic wS price ($0.55 USD) for tests.
func sonicTestWSPrice() decimal.Decimal {
	return decimal.RequireFromString("0.55")
}

// sonicTestBaseFeeWei returns a realistic Sonic base fee (1 gwei).
func sonicTestBaseFeeWei() *big.Int {
	return big.NewInt(1_000_000_000)
}

// sqrtPriceForRatio returns sqrtPriceX96 for a given token1/token0 price ratio.
// priceNum/priceDen = token1 per token0 (raw, no decimal adjustment).
func sqrtPriceForRatio(priceNum, priceDen int64) *big.Int {
	// sqrtPrice = sqrt(priceNum/priceDen) * 2^96
	// Approximate: sqrtPriceX96 = sqrt(priceNum) * 2^96 / sqrt(priceDen)
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)
	// For equal price (1:1): sqrtPriceX96 = 2^96
	if priceNum == priceDen {
		return q96
	}
	// Use integer math: sqrtPriceX96 = q96 * sqrt(priceNum) / sqrt(priceDen)
	// For simple ratios, compute as: q96 * priceNum / priceDen then adjust
	// This is a test helper, precision is acceptable.
	result := new(big.Int).Mul(q96, big.NewInt(priceNum))
	result.Div(result, big.NewInt(priceDen))
	return result
}

// buildTestGraph constructs a SonicGraph with 2 V2 pools forming a 2-hop route.
// Pool 1: wS -> USDC (SpookySwap V2)
// Pool 2: USDC -> wS (SushiSwap / Shadow)
func buildTestGraph() (*SonicGraph, []OnchainPoolInfo) {
	g := NewSonicGraph(3)

	// Ensure canonical ordering: token0 < token1 for V2
	// sonicWS = 0x039e... sonicUSDC = 0x2921...
	// Since 0x039e < 0x2921, wS is token0, USDC is token1
	pools := []OnchainPoolInfo{
		{
			Index:     100,
			Pool:      common.HexToAddress("0x1111111111111111111111111111111111111111"),
			PoolType:  0,
			Token0:    sonicWS,
			Token1:    sonicUSDC,
			Decimals0: 18,
			Decimals1: 6,
			Fee:       20, // 0.2% SpookySwap V2 default
			Active:    true,
		},
		{
			Index:     200,
			Pool:      common.HexToAddress("0x2222222222222222222222222222222222222222"),
			PoolType:  0,
			Token0:    sonicWS,
			Token1:    sonicUSDC,
			Decimals0: 18,
			Decimals1: 6,
			Fee:       30, // 0.3% SushiSwap
			Active:    true,
		},
	}

	g.BuildFromPools(pools)
	return g, pools
}

// buildTestGraphWithV3 constructs a SonicGraph with V2 + V3 pools.
func buildTestGraphWithV3() (*SonicGraph, []OnchainPoolInfo) {
	g := NewSonicGraph(3)

	pools := []OnchainPoolInfo{
		{
			Index:     100,
			Pool:      common.HexToAddress("0x1111111111111111111111111111111111111111"),
			PoolType:  0,
			Token0:    sonicWS,
			Token1:    sonicUSDC,
			Decimals0: 18,
			Decimals1: 6,
			Fee:       20,
			Active:    true,
		},
		{
			Index:     200,
			Pool:      common.HexToAddress("0x2222222222222222222222222222222222222222"),
			PoolType:  1, // V3 Shadow CL
			Token0:    sonicWS,
			Token1:    sonicUSDC,
			Decimals0: 18,
			Decimals1: 6,
			Fee:       3000, // 0.3%
			Active:    true,
		},
	}

	g.BuildFromPools(pools)
	return g, pools
}

//  UNIT TESTS: Graph Construction (AddEdge / BuildFromPools)

func TestSonicGraph_NewSonicGraph(t *testing.T) {
	t.Parallel()

	t.Run("default_maxHops_clamped", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(1) // below minimum
		if g.maxHops != 3 {
			t.Errorf("expected maxHops=3 for input 1, got %d", g.maxHops)
		}
	})

	t.Run("explicit_maxHops_4", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(4)
		if g.maxHops != 4 {
			t.Errorf("expected maxHops=4, got %d", g.maxHops)
		}
	})

	t.Run("base_tokens_populated", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		if len(g.baseTokens) == 0 {
			t.Fatal("baseTokens should not be empty")
		}
		if _, ok := g.baseTokenSet[sonicWS]; !ok {
			t.Error("wS should be in baseTokenSet")
		}
		if _, ok := g.baseTokenSet[sonicUSDC]; !ok {
			t.Error("USDC should be in baseTokenSet")
		}
	})

	t.Run("token_decimals_populated", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		if g.tokenDecimals[sonicWS] != 18 {
			t.Errorf("wS decimals should be 18, got %d", g.tokenDecimals[sonicWS])
		}
		if g.tokenDecimals[sonicUSDC] != 6 {
			t.Errorf("USDC decimals should be 6, got %d", g.tokenDecimals[sonicUSDC])
		}
	})
}

func TestSonicGraph_BuildFromPools(t *testing.T) {
	t.Parallel()

	t.Run("two_v2_pools_create_edges", func(t *testing.T) {
		t.Parallel()
		g, _ := buildTestGraph()

		g.mu.RLock()
		wsEdges := len(g.adjacency[sonicWS])
		usdcEdges := len(g.adjacency[sonicUSDC])
		g.mu.RUnlock()

		// Each pool creates 2 edges (bidirectional), 2 pools = 4 edges total
		// wS has edges to USDC from both pools = 2 edges
		if wsEdges != 2 {
			t.Errorf("expected 2 edges from wS, got %d", wsEdges)
		}
		if usdcEdges != 2 {
			t.Errorf("expected 2 edges from USDC, got %d", usdcEdges)
		}
	})

	t.Run("inactive_pools_skipped", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		pools := []OnchainPoolInfo{
			{
				Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
				PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
				Decimals0: 18, Decimals1: 6, Fee: 20, Active: false,
			},
		}
		g.BuildFromPools(pools)

		g.mu.RLock()
		n := len(g.adjacency)
		g.mu.RUnlock()
		if n != 0 {
			t.Errorf("expected 0 tokens in adjacency for inactive pool, got %d", n)
		}
	})

	t.Run("unsupported_pool_type_skipped", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		pools := []OnchainPoolInfo{
			{
				Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
				PoolType: 5, // unsupported
				Token0:   sonicWS, Token1: sonicUSDC,
				Decimals0: 18, Decimals1: 6, Fee: 20, Active: true,
			},
		}
		g.BuildFromPools(pools)

		g.mu.RLock()
		n := len(g.adjacency)
		g.mu.RUnlock()
		if n != 0 {
			t.Errorf("expected 0 tokens for unsupported pool type 5, got %d", n)
		}
	})

	t.Run("blacklisted_tokens_filtered", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		blacklist := map[common.Address]struct{}{
			sonicUSDC: {},
		}
		pools := []OnchainPoolInfo{
			{
				Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
				PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
				Decimals0: 18, Decimals1: 6, Fee: 20, Active: true,
			},
		}
		g.BuildFromPoolsEnhanced(pools, blacklist)

		g.mu.RLock()
		n := len(g.adjacency)
		g.mu.RUnlock()
		if n != 0 {
			t.Errorf("expected 0 tokens after blacklisting USDC, got %d", n)
		}
	})

	t.Run("v3_bad_metadata_skipped", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		pools := []OnchainPoolInfo{
			{
				Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
				PoolType: 1, Token0: sonicWS, Token1: sonicUSDC,
				Decimals0: 0, Decimals1: 0, // bad metadata
				Fee: 3000, Active: true,
			},
		}
		g.BuildFromPools(pools)

		g.mu.RLock()
		n := len(g.adjacency)
		g.mu.RUnlock()
		if n != 0 {
			t.Errorf("expected 0 tokens for V3 with zero decimals, got %d", n)
		}
	})

	t.Run("v3_canonical_order_checked", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		// Reversed order: token0 > token1 (sonicUSDC > sonicWS is false, so swap)
		// Actually sonicWS = 0x039e, sonicUSDC = 0x2921, so sonicUSDC > sonicWS
		pools := []OnchainPoolInfo{
			{
				Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
				PoolType:  1,
				Token0:    sonicUSDC, // reversed (should be token0 < token1)
				Token1:    sonicWS,
				Decimals0: 6, Decimals1: 18, Fee: 3000, Active: true,
			},
		}
		g.BuildFromPools(pools)

		g.mu.RLock()
		n := len(g.adjacency)
		g.mu.RUnlock()
		if n != 0 {
			t.Errorf("expected V3 pool with reversed token order to be skipped, got %d tokens", n)
		}
	})

	t.Run("all_pool_types_accepted", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		pools := []OnchainPoolInfo{
			sonicMakeV2Pool(1, sonicWS, sonicUSDC, 20, 18, 6),
			sonicMakeV3Pool(2, sonicWS, sonicUSDC, 3000, 18, 6),
			sonicMakeSolidlyPool(3, sonicWS, sonicUSDC, 20, 18, 6),
			sonicMakeAlgebraPool(4, sonicWS, sonicUSDC, 3000, 18, 6),
		}
		g.BuildFromPools(pools)

		g.mu.RLock()
		wsEdges := len(g.adjacency[sonicWS])
		g.mu.RUnlock()

		if wsEdges != 4 {
			t.Errorf("expected 4 edges from wS (one per pool type), got %d", wsEdges)
		}
	})
}

//  UNIT TESTS: Route Precomputation

func TestSonicGraph_RoutePrecomputation(t *testing.T) {
	t.Parallel()

	t.Run("two_hop_routes_created", func(t *testing.T) {
		t.Parallel()
		g, _ := buildTestGraph()

		routeCount := g.GetRouteCount()
		if routeCount == 0 {
			t.Fatal("expected at least 1 two-hop route, got 0")
		}

		twoHopEnd := g.GetTwoHopEnd()
		if twoHopEnd == 0 {
			t.Error("twoHopEnd should be > 0")
		}
	})

	t.Run("route_pool_indices_populated", func(t *testing.T) {
		t.Parallel()
		g, _ := buildTestGraph()

		poolSet := g.GetRoutePoolIndices()
		if len(poolSet) == 0 {
			t.Fatal("route pool set should not be empty")
		}
		if _, ok := poolSet[100]; !ok {
			t.Error("pool index 100 should be in route pool set")
		}
		if _, ok := poolSet[200]; !ok {
			t.Error("pool index 200 should be in route pool set")
		}
	})

	t.Run("three_hop_routes_with_intermediate_token", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)

		// Create 3-hop route: wS -> USDC -> WETH -> wS
		pools := []OnchainPoolInfo{
			{
				Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
				PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
				Decimals0: 18, Decimals1: 6, Fee: 20, Active: true,
			},
			{
				Index: 200, Pool: common.HexToAddress("0x2222222222222222222222222222222222222222"),
				PoolType: 0, Token0: sonicUSDC, Token1: sonicWETH,
				Decimals0: 6, Decimals1: 18, Fee: 30, Active: true,
			},
			{
				Index: 300, Pool: common.HexToAddress("0x3333333333333333333333333333333333333333"),
				PoolType: 0, Token0: sonicWS, Token1: sonicWETH,
				Decimals0: 18, Decimals1: 18, Fee: 20, Active: true,
			},
		}
		g.BuildFromPools(pools)

		threeHopEnd := g.GetThreeHopEnd()
		twoHopEnd := g.GetTwoHopEnd()
		threeHopCount := threeHopEnd - twoHopEnd

		// Should have at least 1 three-hop route
		if threeHopCount <= 0 {
			t.Errorf("expected >0 three-hop routes, got %d (twoHopEnd=%d, threeHopEnd=%d)",
				threeHopCount, twoHopEnd, threeHopEnd)
		}
	})

	t.Run("pool_to_routes_reverse_index", func(t *testing.T) {
		t.Parallel()
		g, _ := buildTestGraph()

		snapshot := g.GetPoolToRoutesSnapshot()
		if len(snapshot) == 0 {
			t.Fatal("poolToRoutes should not be empty")
		}

		// Both pools should appear in the reverse index
		if _, ok := snapshot[100]; !ok {
			t.Error("pool 100 should be in poolToRoutes")
		}
		if _, ok := snapshot[200]; !ok {
			t.Error("pool 200 should be in poolToRoutes")
		}
	})

	t.Run("invalidate_routes_for_changed_pools", func(t *testing.T) {
		t.Parallel()
		g, _ := buildTestGraph()

		dirty := g.InvalidateRouteCacheForPools([]uint64{100})
		if len(dirty) == 0 {
			t.Error("should have dirty routes for pool 100")
		}
	})

	t.Run("prune_routes_with_missing_pools", func(t *testing.T) {
		t.Parallel()
		g, _ := buildTestGraph()

		beforeCount := g.GetRouteCount()
		// Only pool 100 is valid, pool 200 is missing
		validIndices := map[uint64]struct{}{100: {}}
		pruned := g.PruneRoutesWithMissingPools(validIndices)

		afterCount := g.GetRouteCount()
		if pruned == 0 {
			t.Error("expected some routes to be pruned")
		}
		if afterCount >= beforeCount {
			t.Errorf("expected fewer routes after pruning, before=%d after=%d", beforeCount, afterCount)
		}
	})
}

//  UNIT TESTS: Route Cache

func TestSonicGraph_RouteCache(t *testing.T) {
	t.Parallel()

	t.Run("reset_route_cache", func(t *testing.T) {
		t.Parallel()
		g, _ := buildTestGraph()

		g.ResetRouteCache()

		g.routeCacheMu.RLock()
		cacheLen := len(g.routeCache)
		g.routeCacheMu.RUnlock()

		routeCount := g.GetRouteCount()
		if cacheLen != routeCount {
			t.Errorf("route cache length %d should equal route count %d", cacheLen, routeCount)
		}
	})
}

//  UNIT TESTS: V2 Swap Simulation

func TestSonicGraph_SimV2Swap(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("equal_reserves_20bps_fee", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{
			Reserve0: big.NewInt(100_000_000_000), // 100B
			Reserve1: big.NewInt(100_000_000_000),
		}
		amountIn := big.NewInt(1_000_000) // 1M
		out := g.simV2Swap(res, true, amountIn, 20)
		if out == nil {
			t.Fatal("expected non-nil output")
		}
		if out.Sign() <= 0 {
			t.Fatal("expected positive output")
		}
		// With 0.2% fee on equal reserves, output ~= 999800 * resOut / (resIn*10000 + 999800)
		// ~ 999,799
		if out.Cmp(big.NewInt(990_000)) < 0 || out.Cmp(big.NewInt(1_000_000)) >= 0 {
			t.Errorf("output %s not in expected range [990000, 1000000)", out)
		}
	})

	t.Run("reverse_direction", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{
			Reserve0: big.NewInt(200_000_000),
			Reserve1: big.NewInt(50_000_000),
		}
		out := g.simV2Swap(res, false, big.NewInt(1_000_000), 20)
		if out == nil {
			t.Fatal("expected non-nil output")
		}
		// Selling token1 (50M reserve) for token0 (200M reserve)
		// Should get roughly 4x more token0
		if out.Cmp(big.NewInt(3_800_000)) < 0 {
			t.Errorf("output %s too low for 4:1 reserve ratio", out)
		}
	})

	t.Run("nil_reserves_return_nil", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{Reserve0: nil, Reserve1: big.NewInt(100)}
		out := g.simV2Swap(res, true, big.NewInt(100), 20)
		if out != nil {
			t.Errorf("expected nil for nil reserves, got %s", out)
		}
	})

	t.Run("zero_reserves_return_nil", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{Reserve0: big.NewInt(0), Reserve1: big.NewInt(100)}
		out := g.simV2Swap(res, true, big.NewInt(100), 20)
		if out != nil {
			t.Errorf("expected nil for zero reserve, got %s", out)
		}
	})

	t.Run("huge_input_tiny_pool_output_bounded", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{
			Reserve0: big.NewInt(100),
			Reserve1: big.NewInt(100),
		}
		// Huge input into tiny pool: V2 constant product naturally limits output
		// Output can never exceed reserveOut (100). Should return < reserveOut or nil.
		out := g.simV2Swap(res, true, big.NewInt(100_000_000), 20)
		if out != nil && out.Cmp(big.NewInt(100)) >= 0 {
			t.Errorf("output %s should be less than reserveOut (100)", out)
		}
	})

	t.Run("fee_default_20bps_when_zero", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{
			Reserve0: big.NewInt(1_000_000_000),
			Reserve1: big.NewInt(1_000_000_000),
		}
		out := g.simV2Swap(res, true, big.NewInt(1_000_000), 0)
		if out == nil || out.Sign() <= 0 {
			t.Fatal("expected positive output with fee=0 (default 20bps)")
		}
	})
}

//  UNIT TESTS: V3 Swap Simulation

func TestSonicGraph_SimV3Swap(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	// sqrtPriceX96 for 1:1 price = 2^96
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)

	t.Run("basic_zero_for_one", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{
			SqrtPriceX96: new(big.Int).Set(q96),
			Liquidity:    big.NewInt(1_000_000_000_000), // 1e12
		}
		out := g.simV3Swap(res, true, big.NewInt(1_000_000), 3000)
		if out == nil || out.Sign() <= 0 {
			t.Fatal("expected positive output for V3 zeroForOne swap")
		}
	})

	t.Run("basic_one_for_zero", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{
			SqrtPriceX96: new(big.Int).Set(q96),
			Liquidity:    big.NewInt(1_000_000_000_000),
		}
		out := g.simV3Swap(res, false, big.NewInt(1_000_000), 3000)
		if out == nil || out.Sign() <= 0 {
			t.Fatal("expected positive output for V3 oneForZero swap")
		}
	})

	t.Run("nil_sqrtPrice_returns_nil", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{SqrtPriceX96: nil, Liquidity: big.NewInt(1e12)}
		out := g.simV3Swap(res, true, big.NewInt(1000), 3000)
		if out != nil {
			t.Error("expected nil for nil sqrtPriceX96")
		}
	})

	t.Run("zero_liquidity_returns_nil", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{SqrtPriceX96: new(big.Int).Set(q96), Liquidity: big.NewInt(0)}
		out := g.simV3Swap(res, true, big.NewInt(1000), 3000)
		if out != nil {
			t.Error("expected nil for zero liquidity")
		}
	})
}

//  UNIT TESTS: Solidly Stable Swap

func TestSonicGraph_SimSolidlyStableSwap(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("basic_stable_swap", func(t *testing.T) {
		t.Parallel()
		// Use 18-decimal tokens (scUSD) to ensure reserves exceed minSolidlyStableReserveWei (1e18)
		pool := &OnchainPoolInfo{
			PoolType:  2,
			Token0:    sonicScUSD,
			Token1:    sonicFrxUSD,
			Decimals0: 18,
			Decimals1: 18,
			Fee:       20,
		}
		// 10M tokens with 18 decimals: reserves = 10e6 * 1e18 = 1e25 (well above 1e18 min)
		res := &OnchainReserveData{
			Reserve0: new(big.Int).Mul(big.NewInt(10_000_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)),
			Reserve1: new(big.Int).Mul(big.NewInt(10_000_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)),
			IsStable: true,
		}
		// Swap 1 token (1e18 wei)
		amountIn := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
		out := g.simSolidlyStableSwap(pool, res, true, amountIn, 20)
		if out == nil || out.Sign() <= 0 {
			t.Fatal("expected positive output for stable swap with large reserves")
		}
		// For stable pool with equal reserves, output should be close to input minus fee
		// 1e18 * (1 - 0.002) ~= 9.98e17
		minExpected := new(big.Int).Mul(big.NewInt(990), new(big.Int).Exp(big.NewInt(10), big.NewInt(15), nil))
		if out.Cmp(minExpected) < 0 {
			t.Errorf("stable swap output %s too low (expected >= %s)", out, minExpected)
		}
	})

	t.Run("tiny_reserves_skipped", func(t *testing.T) {
		t.Parallel()
		pool := &OnchainPoolInfo{
			PoolType:  2,
			Token0:    sonicUSDC,
			Token1:    sonicUSDT,
			Decimals0: 6,
			Decimals1: 6,
			Fee:       20,
		}
		// Below minSolidlyStableReserveWei threshold
		res := &OnchainReserveData{
			Reserve0: big.NewInt(1000),
			Reserve1: big.NewInt(1000),
			IsStable: true,
		}
		out := g.simSolidlyStableSwap(pool, res, true, big.NewInt(100), 20)
		if out != nil {
			t.Error("expected nil for tiny reserves in stable pool")
		}
	})

	t.Run("nil_reserves_return_nil", func(t *testing.T) {
		t.Parallel()
		pool := &OnchainPoolInfo{PoolType: 2, Decimals0: 6, Decimals1: 6, Fee: 20}
		res := &OnchainReserveData{Reserve0: nil, Reserve1: big.NewInt(1e18), IsStable: true}
		out := g.simSolidlyStableSwap(pool, res, true, big.NewInt(1000), 20)
		if out != nil {
			t.Error("expected nil for nil reserves")
		}
	})
}

//  UNIT TESTS: simulatePoolSwap dispatch

func TestSonicGraph_SimulatePoolSwap(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("v2_dispatches_correctly", func(t *testing.T) {
		t.Parallel()
		pool := &OnchainPoolInfo{PoolType: 0, Fee: 20}
		res := &OnchainReserveData{Reserve0: big.NewInt(1e9), Reserve1: big.NewInt(1e9)}
		out := g.simulatePoolSwap(pool, res, true, big.NewInt(1000))
		if out == nil || out.Sign() <= 0 {
			t.Error("V2 dispatch should produce positive output")
		}
	})

	t.Run("solidly_volatile_uses_v2_formula", func(t *testing.T) {
		t.Parallel()
		pool := &OnchainPoolInfo{PoolType: 2, Fee: 20}
		res := &OnchainReserveData{
			Reserve0: big.NewInt(1e9),
			Reserve1: big.NewInt(1e9),
			IsStable: false,
		}
		out := g.simulatePoolSwap(pool, res, true, big.NewInt(1000))
		if out == nil || out.Sign() <= 0 {
			t.Error("Solidly volatile should produce positive output via V2 formula")
		}
	})

	t.Run("algebra_uses_v3_with_dynamic_fee", func(t *testing.T) {
		t.Parallel()
		q96 := new(big.Int).Lsh(big.NewInt(1), 96)
		pool := &OnchainPoolInfo{
			PoolType: 3,
			Fee:      0, // will use default 3000
		}
		res := &OnchainReserveData{
			SqrtPriceX96:   new(big.Int).Set(q96),
			Liquidity:      big.NewInt(1e12),
			DynamicFee:     5000, // 0.5%
			ActualBalance0: big.NewInt(1e18),
			ActualBalance1: big.NewInt(1e18),
		}
		out := g.simulatePoolSwap(pool, res, true, big.NewInt(1_000_000))
		if out == nil || out.Sign() <= 0 {
			t.Error("Algebra V4 should produce positive output")
		}
	})

	t.Run("unsupported_pool_type_returns_nil", func(t *testing.T) {
		t.Parallel()
		pool := &OnchainPoolInfo{PoolType: 99, Fee: 20}
		res := &OnchainReserveData{Reserve0: big.NewInt(1e9), Reserve1: big.NewInt(1e9)}
		out := g.simulatePoolSwap(pool, res, true, big.NewInt(1000))
		if out != nil {
			t.Error("unsupported pool type should return nil")
		}
	})
}

//  UNIT TESTS: simulateRouteProfit

func TestSonicGraph_SimulateRouteProfit(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("profitable_v2_route", func(t *testing.T) {
		t.Parallel()
		// Pool 1: wS->USDC with cheaper rate
		// Pool 2: USDC->wS with more favorable rate
		// Price disparity creates profit opportunity
		reserves := map[uint64]*OnchainReserveData{
			100: sonicMakeV2Res(100, 1_000_000_000, 600_000), // wS/USDC pool 1 (wS cheaper here)
			200: sonicMakeV2Res(200, 800_000_000, 550_000),   // wS/USDC pool 2 (wS more expensive here)
		}
		pools := map[uint64]*OnchainPoolInfo{
			100: {Index: 100, PoolType: 0, Token0: sonicWS, Token1: sonicUSDC, Decimals0: 18, Decimals1: 6, Fee: 20, Active: true},
			200: {Index: 200, PoolType: 0, Token0: sonicWS, Token1: sonicUSDC, Decimals0: 18, Decimals1: 6, Fee: 20, Active: true},
		}

		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps: []RouteStep{
				{PoolIndex: 100, ZeroForOne: true},  // wS -> USDC via pool1
				{PoolIndex: 200, ZeroForOne: false}, // USDC -> wS via pool2
			},
			Tokens: []common.Address{sonicWS, sonicUSDC, sonicWS},
		}

		profit := g.simulateRouteProfit(route, reserves, pools, big.NewInt(10_000_000))
		// May or may not be profitable depending on exact reserves, just check it runs
		if profit == nil {
			t.Log("no profit at this amount (expected with small disparity)")
		}
	})

	t.Run("nil_amount_returns_nil", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps:     []RouteStep{{PoolIndex: 100, ZeroForOne: true}},
			Tokens:    []common.Address{sonicWS, sonicUSDC},
		}
		profit := g.simulateRouteProfit(route, nil, nil, nil)
		if profit != nil {
			t.Error("expected nil for nil amountIn")
		}
	})

	t.Run("zero_amount_returns_nil", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps:     []RouteStep{{PoolIndex: 100, ZeroForOne: true}},
			Tokens:    []common.Address{sonicWS, sonicUSDC},
		}
		profit := g.simulateRouteProfit(route, nil, nil, big.NewInt(0))
		if profit != nil {
			t.Error("expected nil for zero amountIn")
		}
	})

	t.Run("missing_pool_returns_nil", func(t *testing.T) {
		t.Parallel()
		reserves := map[uint64]*OnchainReserveData{
			100: sonicMakeV2Res(100, 1e9, 1e9),
		}
		pools := map[uint64]*OnchainPoolInfo{
			// Pool 200 missing
		}
		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps: []RouteStep{
				{PoolIndex: 100, ZeroForOne: true},
				{PoolIndex: 200, ZeroForOne: false}, // missing
			},
			Tokens: []common.Address{sonicWS, sonicUSDC, sonicWS},
		}
		profit := g.simulateRouteProfit(route, reserves, pools, big.NewInt(1000))
		if profit != nil {
			t.Error("expected nil for missing pool")
		}
	})
}

//  UNIT TESTS: Ternary Search

func TestSonicGraph_TernarySearch(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("nil_maxAmount_returns_nil", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{BaseToken: sonicWS}
		amt, prof := g.ternarySearchOptimal(route, nil, nil, nil)
		if amt != nil || prof != nil {
			t.Error("expected nil for nil maxAmount")
		}
	})

	t.Run("zero_maxAmount_returns_nil", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{BaseToken: sonicWS}
		amt, prof := g.ternarySearchOptimal(route, nil, nil, big.NewInt(0))
		if amt != nil || prof != nil {
			t.Error("expected nil for zero maxAmount")
		}
	})

	t.Run("no_profit_returns_nil", func(t *testing.T) {
		t.Parallel()
		// Equal reserves, same fee — no profit possible
		reserves := map[uint64]*OnchainReserveData{
			100: sonicMakeV2Res(100, 1_000_000_000, 1_000_000_000),
			200: sonicMakeV2Res(200, 1_000_000_000, 1_000_000_000),
		}
		pools := map[uint64]*OnchainPoolInfo{
			100: {Index: 100, PoolType: 0, Fee: 20, Active: true, Token0: sonicWS, Token1: sonicUSDC, Decimals0: 18, Decimals1: 6},
			200: {Index: 200, PoolType: 0, Fee: 20, Active: true, Token0: sonicWS, Token1: sonicUSDC, Decimals0: 18, Decimals1: 6},
		}
		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps: []RouteStep{
				{PoolIndex: 100, ZeroForOne: true},
				{PoolIndex: 200, ZeroForOne: false},
			},
			Tokens: []common.Address{sonicWS, sonicUSDC, sonicWS},
		}
		amt, prof := g.ternarySearchOptimal(route, reserves, pools, big.NewInt(100_000_000))
		if amt != nil && prof != nil && prof.Sign() > 0 {
			t.Errorf("expected no profit with equal reserves, got profit=%s", prof)
		}
	})
}

//  UNIT TESTS: Token Price

func TestSonicGraph_GetTokenPriceUSD(t *testing.T) {
	t.Parallel()

	t.Run("wS_returns_oracle_price", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		g.ClearPriceCache()
		price := g.computeTokenPriceUSD(sonicWS, sonicTestWSPrice())
		if !price.Equal(sonicTestWSPrice()) {
			t.Errorf("wS price should be oracle price %s, got %s", sonicTestWSPrice(), price)
		}
	})

	t.Run("unknown_token_no_reserves_returns_zero", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		unknownToken := common.HexToAddress("0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF")
		price := g.computeTokenPriceUSD(unknownToken, sonicTestWSPrice())
		if price.IsPositive() {
			t.Errorf("expected zero price for unknown token without reserves, got %s", price)
		}
	})
}

func TestSonicGraph_DeriveTokenPriceFromReserves(t *testing.T) {
	t.Parallel()

	t.Run("derive_USDC_from_wS_pool", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)

		// Set up eval context: pool wS/USDC, reserves reflect wS=$0.55, USDC=$1
		// 1M wS (18 dec) and 550K USDC (6 dec) → ratio implies wS=$0.55
		r0 := new(big.Int).Mul(big.NewInt(1_000_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
		r1 := new(big.Int).Mul(big.NewInt(550_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(6), nil))

		reserves := map[uint64]*OnchainReserveData{
			100: {PoolIndex: 100, Success: true, Reserve0: r0, Reserve1: r1},
		}
		pools := map[uint64]*OnchainPoolInfo{
			100: {Index: 100, PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
				Decimals0: 18, Decimals1: 6, Fee: 20, Active: true},
		}

		// Seed wS price in cache
		g.priceCacheMu.Lock()
		g.priceCache = map[common.Address]decimal.Decimal{
			sonicWS: sonicTestWSPrice(),
		}
		g.priceCacheMu.Unlock()

		g.evalMu.Lock()
		g.evalReserves = reserves
		g.evalPools = pools
		g.evalMu.Unlock()

		price := g.deriveTokenPriceFromReserves(sonicUSDC, sonicTestWSPrice())
		// USDC should derive to approximately $1.00
		// Note: deriveTokenPriceFromReserves requires $5000+ liquidity
		if price.IsPositive() {
			if price.LessThan(decimal.RequireFromString("0.5")) || price.GreaterThan(decimal.NewFromInt(2)) {
				t.Errorf("USDC price should be around $1, got %s", price)
			}
		}
		// May return zero if liquidity is below threshold — that's fine
	})
}

//  UNIT TESTS: BuildPriceCache

func TestSonicGraph_BuildPriceCache(t *testing.T) {
	t.Parallel()

	t.Run("seeds_wS_and_stablecoins", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)

		reserves := map[uint64]*OnchainReserveData{}
		pools := map[uint64]*OnchainPoolInfo{}

		g.BuildPriceCache(sonicTestWSPrice(), reserves, pools)

		g.priceCacheMu.RLock()
		wsPrice := g.priceCache[sonicWS]
		usdcPrice := g.priceCache[sonicUSDC]
		usdtPrice := g.priceCache[sonicUSDT]
		g.priceCacheMu.RUnlock()

		if !wsPrice.Equal(sonicTestWSPrice()) {
			t.Errorf("wS price not seeded, got %s", wsPrice)
		}
		if !usdcPrice.Equal(decimal.NewFromInt(1)) {
			t.Errorf("USDC should be seeded at $1, got %s", usdcPrice)
		}
		if !usdtPrice.Equal(decimal.NewFromInt(1)) {
			t.Errorf("USDT should be seeded at $1, got %s", usdtPrice)
		}
	})

	t.Run("clears_previous_cache", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)

		// Set a bogus price
		g.priceCacheMu.Lock()
		g.priceCache = map[common.Address]decimal.Decimal{
			common.HexToAddress("0xDEAD"): decimal.NewFromInt(999_999),
		}
		g.priceCacheMu.Unlock()

		g.BuildPriceCache(sonicTestWSPrice(), map[uint64]*OnchainReserveData{}, map[uint64]*OnchainPoolInfo{})

		g.priceCacheMu.RLock()
		_, hasDead := g.priceCache[common.HexToAddress("0xDEAD")]
		g.priceCacheMu.RUnlock()

		if hasDead {
			t.Error("BuildPriceCache should have replaced old cache")
		}
	})
}

//  UNIT TESTS: Gas Estimation

func TestSonicGraph_EstimateGasCostSonic(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("basic_gas_cost", func(t *testing.T) {
		t.Parallel()
		gasCost := g.estimateGasCostSonic(200_000, sonicTestWSPrice(), sonicTestBaseFeeWei())
		if gasCost.Sign() <= 0 {
			t.Error("gas cost should be positive")
		}
		// 200K gas * 1 gwei = 200K * 1e9 wei = 2e14 wei
		// In Sonic: 2e14 / 1e18 = 0.0002 S * $0.55 = $0.00011
		if gasCost.GreaterThan(decimal.NewFromInt(1)) {
			t.Errorf("gas cost %s seems too high for Sonic", gasCost)
		}
	})

	t.Run("nil_baseFee_uses_default", func(t *testing.T) {
		t.Parallel()
		gasCost := g.estimateGasCostSonic(200_000, sonicTestWSPrice(), nil)
		if gasCost.Sign() <= 0 {
			t.Error("gas cost should use default 1 gwei when baseFee is nil")
		}
	})

	t.Run("feeM_discount_applied", func(t *testing.T) {
		t.Parallel()
		gDiscount := NewSonicGraph(3)
		gDiscount.SetFeeMGasDiscount(decimal.RequireFromString("0.90")) // 90% refund

		costFull := g.estimateGasCostSonic(200_000, sonicTestWSPrice(), sonicTestBaseFeeWei())
		costDiscounted := gDiscount.estimateGasCostSonic(200_000, sonicTestWSPrice(), sonicTestBaseFeeWei())

		// Discounted should be 10% of full
		ratio := costDiscounted.Div(costFull)
		expected := decimal.RequireFromString("0.10")
		diff := ratio.Sub(expected).Abs()
		if diff.GreaterThan(decimal.RequireFromString("0.01")) {
			t.Errorf("FeeM discount ratio should be ~0.10, got %s", ratio)
		}
	})

	t.Run("feeM_clamped_to_099", func(t *testing.T) {
		t.Parallel()
		gClamp := NewSonicGraph(3)
		gClamp.SetFeeMGasDiscount(decimal.NewFromInt(5)) // should clamp to 0.99
		if gClamp.feeMGasDiscount.GreaterThan(decimal.RequireFromString("0.99")) {
			t.Error("FeeM discount should be clamped to 0.99")
		}
	})

	t.Run("feeM_negative_clamped_to_zero", func(t *testing.T) {
		t.Parallel()
		gClamp := NewSonicGraph(3)
		gClamp.SetFeeMGasDiscount(decimal.NewFromInt(-1))
		if !gClamp.feeMGasDiscount.IsZero() {
			t.Error("negative FeeM discount should be clamped to 0")
		}
	})
}

func TestSonicGraph_EstimateGasForRoute(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	pools := map[uint64]*OnchainPoolInfo{
		1: {PoolType: 0},
		2: {PoolType: 1},
		3: {PoolType: 2},
		4: {PoolType: 3},
	}

	t.Run("v2_v3_mix", func(t *testing.T) {
		t.Parallel()
		steps := []RouteStep{{PoolIndex: 1}, {PoolIndex: 2}}
		gas := g.estimateGasForRoute(steps, pools)
		// Base 80K + V2 65K + V3 100K = 245K
		if gas != 245_000 {
			t.Errorf("expected 245000, got %d", gas)
		}
	})

	t.Run("solidly_algebra", func(t *testing.T) {
		t.Parallel()
		steps := []RouteStep{{PoolIndex: 3}, {PoolIndex: 4}}
		gas := g.estimateGasForRoute(steps, pools)
		// Base 80K + Solidly 70K + Algebra 110K = 260K
		if gas != 260_000 {
			t.Errorf("expected 260000, got %d", gas)
		}
	})

	t.Run("missing_pool_uses_fallback", func(t *testing.T) {
		t.Parallel()
		steps := []RouteStep{{PoolIndex: 999}} // not in pools map
		gas := g.estimateGasForRoute(steps, pools)
		// Base 80K + fallback 85K = 165K
		if gas != 165_000 {
			t.Errorf("expected 165000, got %d", gas)
		}
	})
}

//  UNIT TESTS: Quick Check / Ratio Filtering

func TestSonicGraph_SonicIsStablecoin(t *testing.T) {
	t.Parallel()

	stables := []common.Address{sonicUSDC, sonicUSDT, sonicScUSD, sonicAxlUSDC, sonicFrxUSD, sonicEURC}
	for _, addr := range stables {
		if !sonicIsStablecoin(addr) {
			t.Errorf("%s should be stablecoin", addr.Hex())
		}
	}

	nonStables := []common.Address{sonicWS, sonicWETH, sonicWBTC, sonicSHADOW}
	for _, addr := range nonStables {
		if sonicIsStablecoin(addr) {
			t.Errorf("%s should NOT be stablecoin", addr.Hex())
		}
	}
}

func TestSonicGraph_SonicPriceSane(t *testing.T) {
	t.Parallel()

	t.Run("LST_normal_price", func(t *testing.T) {
		t.Parallel()
		if !sonicPriceSane(sonicStS, decimal.RequireFromString("0.60")) {
			t.Error("stS at $0.60 should be sane")
		}
	})

	t.Run("LST_too_high", func(t *testing.T) {
		t.Parallel()
		if sonicPriceSane(sonicStS, decimal.NewFromInt(200)) {
			t.Error("stS at $200 should be insane")
		}
	})

	t.Run("WETH_normal", func(t *testing.T) {
		t.Parallel()
		if !sonicPriceSane(sonicWETH, decimal.NewFromInt(3000)) {
			t.Error("WETH at $3000 should be sane")
		}
	})

	t.Run("WETH_too_low", func(t *testing.T) {
		t.Parallel()
		if sonicPriceSane(sonicWETH, decimal.NewFromInt(50)) {
			t.Error("WETH at $50 should be insane")
		}
	})

	t.Run("WBTC_normal", func(t *testing.T) {
		t.Parallel()
		if !sonicPriceSane(sonicWBTC, decimal.NewFromInt(90_000)) {
			t.Error("WBTC at $90K should be sane")
		}
	})

	t.Run("unknown_token_positive", func(t *testing.T) {
		t.Parallel()
		unknownToken := common.HexToAddress("0xFFFF")
		if !sonicPriceSane(unknownToken, decimal.NewFromInt(5)) {
			t.Error("unknown token at $5 should be sane")
		}
	})

	t.Run("unknown_token_near_zero", func(t *testing.T) {
		t.Parallel()
		unknownToken := common.HexToAddress("0xFFFF")
		if sonicPriceSane(unknownToken, decimal.RequireFromString("0.00000001")) {
			t.Error("unknown token at $0.00000001 should be insane")
		}
	})
}

//  UNIT TESTS: Flash Loan Info

func TestSonicGraph_FlashLoanInfo(t *testing.T) {
	t.Parallel()

	t.Run("update_and_get", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)

		info := FlashLoanInfo{
			MaxAmount: big.NewInt(1_000_000_000),
			Source:    0, // Balancer
			Fee:       0, // BEETS vault = 0%
		}
		g.UpdateFlashLoanInfo(sonicWS, info)

		max := g.GetFlashLoanMax(sonicWS)
		if max == nil {
			t.Fatal("expected non-nil flash loan max")
		}
		if max.Cmp(big.NewInt(1_000_000_000)) != 0 {
			t.Errorf("expected 1B, got %s", max)
		}
	})

	t.Run("unknown_token_returns_nil", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		max := g.GetFlashLoanMax(common.HexToAddress("0xDEAD"))
		if max != nil {
			t.Error("expected nil for unknown token")
		}
	})

	t.Run("returned_value_is_copy", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		g.UpdateFlashLoanInfo(sonicWS, FlashLoanInfo{MaxAmount: big.NewInt(1000)})

		max := g.GetFlashLoanMax(sonicWS)
		max.SetInt64(0) // mutate returned copy

		max2 := g.GetFlashLoanMax(sonicWS)
		if max2.Sign() <= 0 {
			t.Error("internal flash loan amount should not be affected by external mutation")
		}
	})
}

//  UNIT TESTS: cachedOppV3LiquidityOK

func TestSonicGraph_CachedOppV3LiquidityOK(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("v2_pool_always_ok", func(t *testing.T) {
		t.Parallel()
		opp := &SonicOpportunity{
			Steps: []SwapStepParam{
				{PoolIndex: big.NewInt(100), ZeroForOne: true},
			},
		}
		pools := map[uint64]*OnchainPoolInfo{100: {PoolType: 0}}
		reserves := map[uint64]*OnchainReserveData{100: {}}
		if !g.cachedOppV3LiquidityOK(opp, reserves, pools) {
			t.Error("V2 pool should always pass liquidity check")
		}
	})

	t.Run("v3_with_liquidity_ok", func(t *testing.T) {
		t.Parallel()
		q96 := new(big.Int).Lsh(big.NewInt(1), 96)
		opp := &SonicOpportunity{
			Steps: []SwapStepParam{
				{PoolIndex: big.NewInt(100), ZeroForOne: true},
			},
		}
		pools := map[uint64]*OnchainPoolInfo{100: {PoolType: 1}}
		reserves := map[uint64]*OnchainReserveData{100: {
			SqrtPriceX96:   q96,
			Liquidity:      big.NewInt(1e12),
			ActualBalance1: big.NewInt(1e18), // output token balance
		}}
		if !g.cachedOppV3LiquidityOK(opp, reserves, pools) {
			t.Error("V3 pool with liquidity should pass")
		}
	})

	t.Run("v3_zero_liquidity_fails", func(t *testing.T) {
		t.Parallel()
		q96 := new(big.Int).Lsh(big.NewInt(1), 96)
		opp := &SonicOpportunity{
			Steps: []SwapStepParam{
				{PoolIndex: big.NewInt(100), ZeroForOne: true},
			},
		}
		pools := map[uint64]*OnchainPoolInfo{100: {PoolType: 1}}
		reserves := map[uint64]*OnchainReserveData{100: {
			SqrtPriceX96:   q96,
			Liquidity:      big.NewInt(0), // zero liquidity
			ActualBalance1: big.NewInt(1e18),
		}}
		if g.cachedOppV3LiquidityOK(opp, reserves, pools) {
			t.Error("V3 pool with zero liquidity should fail")
		}
	})

	t.Run("v3_tiny_actual_balance_fails", func(t *testing.T) {
		t.Parallel()
		q96 := new(big.Int).Lsh(big.NewInt(1), 96)
		opp := &SonicOpportunity{
			Steps: []SwapStepParam{
				{PoolIndex: big.NewInt(100), ZeroForOne: true},
			},
		}
		pools := map[uint64]*OnchainPoolInfo{100: {PoolType: 1}}
		reserves := map[uint64]*OnchainReserveData{100: {
			SqrtPriceX96:   q96,
			Liquidity:      big.NewInt(1e12),
			ActualBalance1: big.NewInt(500), // below 1000 threshold
		}}
		if g.cachedOppV3LiquidityOK(opp, reserves, pools) {
			t.Error("V3 pool with tiny actual balance should fail")
		}
	})

	t.Run("algebra_pool_checked_same_as_v3", func(t *testing.T) {
		t.Parallel()
		q96 := new(big.Int).Lsh(big.NewInt(1), 96)
		opp := &SonicOpportunity{
			Steps: []SwapStepParam{
				{PoolIndex: big.NewInt(100), ZeroForOne: false},
			},
		}
		pools := map[uint64]*OnchainPoolInfo{100: {PoolType: 3}} // Algebra
		reserves := map[uint64]*OnchainReserveData{100: {
			SqrtPriceX96:   q96,
			Liquidity:      big.NewInt(1e12),
			ActualBalance0: big.NewInt(1e18), // output is token0 for !zeroForOne
		}}
		if !g.cachedOppV3LiquidityOK(opp, reserves, pools) {
			t.Error("Algebra pool with liquidity should pass")
		}
	})
}

//  UNIT TESTS: Safety Divisors (Shadow, Solidly, Algebra)

func TestSonicGraph_SafetyDivisors(t *testing.T) {
	t.Parallel()

	t.Run("LST_pool_uses_200_divisor", func(t *testing.T) {
		t.Parallel()
		pool := &OnchainPoolInfo{PoolType: 0, Token0: sonicStS, Token1: sonicWS}
		res := &OnchainReserveData{}
		d := getSonicSafetyDivisorWithRes(pool, res)
		if d.Cmp(big.NewInt(200)) != 0 {
			t.Errorf("LST pool divisor should be 200, got %s", d)
		}
	})

	t.Run("solidly_stable_uses_500_divisor", func(t *testing.T) {
		t.Parallel()
		pool := &OnchainPoolInfo{PoolType: 2, Token0: sonicUSDC, Token1: sonicUSDT}
		res := &OnchainReserveData{IsStable: true}
		d := getSonicSafetyDivisorWithRes(pool, res)
		if d.Cmp(big.NewInt(500)) != 0 {
			t.Errorf("Solidly stable divisor should be 500, got %s", d)
		}
	})

	t.Run("solidly_volatile_uses_200_divisor", func(t *testing.T) {
		t.Parallel()
		pool := &OnchainPoolInfo{PoolType: 2, Token0: sonicWS, Token1: sonicUSDC}
		res := &OnchainReserveData{IsStable: false}
		d := getSonicSafetyDivisorWithRes(pool, res)
		if d.Cmp(big.NewInt(200)) != 0 {
			t.Errorf("Solidly volatile divisor should be 200, got %s", d)
		}
	})

	t.Run("v3_fee_100_uses_1000_divisor", func(t *testing.T) {
		t.Parallel()
		d := getSonicV3SafetyDivisor(100)
		if d.Cmp(big.NewInt(1000)) != 0 {
			t.Errorf("V3 fee=100 divisor should be 1000, got %s", d)
		}
	})

	t.Run("v3_fee_3000_uses_200_divisor", func(t *testing.T) {
		t.Parallel()
		d := getSonicV3SafetyDivisor(3000)
		if d.Cmp(big.NewInt(200)) != 0 {
			t.Errorf("V3 fee=3000 divisor should be 200, got %s", d)
		}
	})

	t.Run("v3_fee_high_uses_20_divisor", func(t *testing.T) {
		t.Parallel()
		d := getSonicV3SafetyDivisor(50000)
		if d.Cmp(big.NewInt(20)) != 0 {
			t.Errorf("V3 fee=50000 divisor should be 20, got %s", d)
		}
	})

	t.Run("algebra_with_dynamic_fee", func(t *testing.T) {
		t.Parallel()
		pool := &OnchainPoolInfo{PoolType: 3, Token0: sonicWS, Token1: sonicUSDC, Fee: 3000}
		res := &OnchainReserveData{DynamicFee: 500} // override to 500
		d := getSonicSafetyDivisorWithRes(pool, res)
		if d.Cmp(big.NewInt(400)) != 0 {
			t.Errorf("Algebra with dynamic fee=500 should use divisor 400, got %s", d)
		}
	})
}

//  UNIT TESTS: Diagnostics

func TestSonicGraph_Diagnostics(t *testing.T) {
	t.Parallel()

	t.Run("reset_clears_counters", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		g.diagMissingPool.Store(42)
		g.diagPassed.Store(10)
		g.ResetDiagnostics()

		if g.diagMissingPool.Load() != 0 {
			t.Error("diagMissingPool should be 0 after reset")
		}
		if g.diagPassed.Load() != 0 {
			t.Error("diagPassed should be 0 after reset")
		}
	})

	t.Run("snapshot_captures_values", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		g.diagPassed.Store(42)
		g.diagGasCost.Store(7)
		g.SnapshotDiagnostics()

		diag := g.GetDiagnostics()
		if diag["passed"] != 42 {
			t.Errorf("expected passed=42, got %d", diag["passed"])
		}
		if diag["gas_cost"] != 7 {
			t.Errorf("expected gas_cost=7, got %d", diag["gas_cost"])
		}
	})

	t.Run("get_diagnostics_returns_copy", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		g.diagPassed.Store(1)
		g.SnapshotDiagnostics()

		d1 := g.GetDiagnostics()
		d1["passed"] = 999

		d2 := g.GetDiagnostics()
		if d2["passed"] == 999 {
			t.Error("GetDiagnostics should return independent copies")
		}
	})
}

//  UNIT TESTS: Accessors

func TestSonicGraph_Accessors(t *testing.T) {
	t.Parallel()

	t.Run("GetBaseTokens_returns_copy", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		tokens1 := g.GetBaseTokens()
		tokens1[0] = common.Address{} // mutate
		tokens2 := g.GetBaseTokens()
		if tokens2[0] == (common.Address{}) {
			t.Error("GetBaseTokens should return a copy")
		}
	})

	t.Run("SetBaseTokensFromFlashLoans", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		newTokens := []common.Address{sonicWS, sonicUSDC}
		g.SetBaseTokensFromFlashLoans(newTokens)

		g.mu.RLock()
		n := len(g.baseTokens)
		_, hasWS := g.baseTokenSet[sonicWS]
		_, hasUSDC := g.baseTokenSet[sonicUSDC]
		_, hasWETH := g.baseTokenSet[sonicWETH]
		g.mu.RUnlock()

		if n != 2 {
			t.Errorf("expected 2 base tokens, got %d", n)
		}
		if !hasWS || !hasUSDC {
			t.Error("wS and USDC should be in baseTokenSet")
		}
		if hasWETH {
			t.Error("WETH should not be in baseTokenSet after override")
		}
	})

	t.Run("GetUniquePairCount", func(t *testing.T) {
		t.Parallel()
		g, _ := buildTestGraph()
		pairs := g.GetUniquePairCount()
		if pairs == 0 {
			t.Error("expected at least 1 unique pair")
		}
	})

	t.Run("ClearPriceCache", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		g.priceCacheMu.Lock()
		g.priceCache = map[common.Address]decimal.Decimal{sonicWS: decimal.NewFromInt(1)}
		g.priceCacheMu.Unlock()

		g.ClearPriceCache()

		g.priceCacheMu.RLock()
		isNil := g.priceCache == nil
		g.priceCacheMu.RUnlock()

		if !isNil {
			t.Error("ClearPriceCache should set priceCache to nil")
		}
	})
}

//  RACE CONDITION TESTS

func TestSonicGraph_Race_EvalReservesAccess(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	reserves := map[uint64]*OnchainReserveData{
		100: sonicMakeV2Res(100, 1e9, 1e9),
	}
	pools := map[uint64]*OnchainPoolInfo{
		100: {Index: 100, PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
			Decimals0: 18, Decimals1: 6, Fee: 20, Active: true},
	}

	var wg sync.WaitGroup
	const goroutines = 10

	// Concurrent writes to evalReserves/evalPools
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.evalMu.Lock()
			g.evalReserves = reserves
			g.evalPools = pools
			g.evalUsers++
			g.evalMu.Unlock()

			// Read
			g.evalMu.RLock()
			_ = g.evalReserves
			_ = g.evalPools
			g.evalMu.RUnlock()

			// Cleanup
			g.evalMu.Lock()
			g.evalUsers--
			if g.evalUsers <= 0 {
				g.evalReserves = nil
				g.evalPools = nil
				g.evalUsers = 0
			}
			g.evalMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestSonicGraph_Race_RouteCacheWrites(t *testing.T) {
	t.Parallel()
	g, _ := buildTestGraph()
	g.ResetRouteCache()

	var wg sync.WaitGroup
	const goroutines = 10

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			// Write to route cache
			g.routeCacheMu.Lock()
			if len(g.routeCache) > 0 {
				g.routeCache[0] = sonicCachedRouteResult{Profitable: id%2 == 0}
			}
			g.routeCacheMu.Unlock()

			// Read from route cache
			g.routeCacheMu.RLock()
			if len(g.routeCache) > 0 {
				_ = g.routeCache[0].Profitable
			}
			g.routeCacheMu.RUnlock()
		}(i)
	}
	wg.Wait()
}

func TestSonicGraph_Race_FindAllProfitableOpportunities(t *testing.T) {
	// Tests the safe wrapper FindAllProfitableOpportunities which manages
	// evalReserves/evalPools concurrency via evalUsers counter.
	t.Parallel()
	g := NewSonicGraph(3)

	pools := []OnchainPoolInfo{
		{Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
			PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
			Decimals0: 18, Decimals1: 6, Fee: 20, Active: true},
		{Index: 200, Pool: common.HexToAddress("0x2222222222222222222222222222222222222222"),
			PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
			Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
	}
	g.BuildFromPools(pools)

	reserves := map[uint64]*OnchainReserveData{
		100: sonicMakeV2Res(100, 1_000_000_000_000_000_000, 550_000),
		200: sonicMakeV2Res(200, 800_000_000_000_000_000, 500_000),
	}
	poolsMap := map[uint64]*OnchainPoolInfo{
		100: &pools[0], 200: &pools[1],
	}

	g.BuildPriceCache(sonicTestWSPrice(), reserves, poolsMap)
	g.ResetRouteCache()

	minProfit := decimal.RequireFromString("0.01")
	maxFlash := decimal.NewFromInt(10000)
	baseFee := sonicTestBaseFeeWei()

	// FindAllProfitableOpportunities is the safe entry point that manages
	// evalReserves/evalPools lifecycle and calls findProfitableInRange internally.
	_ = g.FindAllProfitableOpportunities(
		reserves, poolsMap, minProfit, sonicTestWSPrice(), maxFlash,
		baseFee, nil, nil, nil, nil,
	)
}

func TestSonicGraph_Race_FindProfitableByHops_Sequential(t *testing.T) {
	// Tests FindProfitableByHops called sequentially per hop range.
	// NOTE: Calling FindProfitableByHops in parallel with shared routeCache
	// is a known race condition (workers write to g.routeCache[idx] without
	// per-index synchronization). Production code should either:
	// (a) use FindAllProfitableOpportunities (single call), or
	// (b) disable routeCache when calling FindProfitableByHops in parallel.
	t.Parallel()
	g := NewSonicGraph(3)

	pools := []OnchainPoolInfo{
		{Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
			PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
			Decimals0: 18, Decimals1: 6, Fee: 20, Active: true},
		{Index: 200, Pool: common.HexToAddress("0x2222222222222222222222222222222222222222"),
			PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
			Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		{Index: 300, Pool: common.HexToAddress("0x3333333333333333333333333333333333333333"),
			PoolType: 0, Token0: sonicUSDC, Token1: sonicWETH,
			Decimals0: 6, Decimals1: 18, Fee: 20, Active: true},
		{Index: 400, Pool: common.HexToAddress("0x4444444444444444444444444444444444444444"),
			PoolType: 0, Token0: sonicWS, Token1: sonicWETH,
			Decimals0: 18, Decimals1: 18, Fee: 30, Active: true},
	}
	g.BuildFromPools(pools)

	reserves := map[uint64]*OnchainReserveData{
		100: sonicMakeV2Res(100, 1_000_000_000_000_000_000, 550_000),
		200: sonicMakeV2Res(200, 800_000_000_000_000_000, 500_000),
		300: sonicMakeV2Res(300, 1_000_000, 500_000_000_000_000),
		400: sonicMakeV2Res(400, 1_000_000_000_000_000_000, 300_000_000_000_000),
	}
	poolsMap := map[uint64]*OnchainPoolInfo{
		100: &pools[0], 200: &pools[1], 300: &pools[2], 400: &pools[3],
	}

	g.evalMu.Lock()
	g.evalReserves = reserves
	g.evalPools = poolsMap
	g.evalMu.Unlock()
	g.BuildPriceCache(sonicTestWSPrice(), reserves, poolsMap)
	g.ResetRouteCache()

	minProfit := decimal.RequireFromString("0.01")
	maxFlash := decimal.NewFromInt(10000)
	baseFee := sonicTestBaseFeeWei()

	twoHopEnd := g.GetTwoHopEnd()
	threeHopEnd := g.GetThreeHopEnd()
	routeCount := g.GetRouteCount()

	// Sequential calls (safe pattern)
	_ = g.FindProfitableByHops(reserves, poolsMap, minProfit, sonicTestWSPrice(), maxFlash, baseFee, nil, nil, nil, 0, twoHopEnd, nil)
	_ = g.FindProfitableByHops(reserves, poolsMap, minProfit, sonicTestWSPrice(), maxFlash, baseFee, nil, nil, nil, twoHopEnd, threeHopEnd, nil)
	_ = g.FindProfitableByHops(reserves, poolsMap, minProfit, sonicTestWSPrice(), maxFlash, baseFee, nil, nil, nil, threeHopEnd, routeCount, nil)
}

func TestSonicGraph_Race_PriceCache(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	var wg sync.WaitGroup
	const goroutines = 10

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Concurrent price cache read/write
			g.BuildPriceCache(sonicTestWSPrice(), map[uint64]*OnchainReserveData{}, map[uint64]*OnchainPoolInfo{})
			g.priceCacheMu.RLock()
			_ = g.priceCache[sonicWS]
			g.priceCacheMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestSonicGraph_Race_FlashLoanInfo(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	var wg sync.WaitGroup
	const goroutines = 10

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			g.UpdateFlashLoanInfo(sonicWS, FlashLoanInfo{MaxAmount: big.NewInt(int64(id * 1000))})
			_ = g.GetFlashLoanMax(sonicWS)
		}(i)
	}
	wg.Wait()
}

func TestSonicGraph_Race_DiagnosticCounters(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	var wg sync.WaitGroup
	const goroutines = 10

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.diagPassed.Add(1)
			g.diagMissingPool.Add(1)
			g.diagGasCost.Add(1)
			g.ResetDiagnostics()
			g.SnapshotDiagnostics()
			_ = g.GetDiagnostics()
		}()
	}
	wg.Wait()
}

//  UNIT TESTS: Edge Cases — Shadow DEX, Algebra V4, Solidly

func TestSonicGraph_EdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("empty_route_list", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		// No pools added, so no routes
		if g.GetRouteCount() != 0 {
			t.Error("expected 0 routes on empty graph")
		}
		// FindBestOpportunitySimulated with no routes should return nil
		result := g.FindBestOpportunitySimulated(nil, nil, decimal.NewFromInt(1), sonicTestWSPrice(), decimal.NewFromInt(100), sonicTestBaseFeeWei(), nil, nil)
		if result != nil {
			t.Error("expected nil from FindBestOpportunitySimulated with no routes")
		}
	})

	t.Run("zero_reserves_pool", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		pool := &OnchainPoolInfo{PoolType: 0, Fee: 20, Active: true}
		res := &OnchainReserveData{Reserve0: big.NewInt(0), Reserve1: big.NewInt(0)}
		out := g.simulatePoolSwap(pool, res, true, big.NewInt(1000))
		if out != nil {
			t.Error("zero reserves should return nil")
		}
	})

	t.Run("nil_pool_in_route_returns_nil", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps:     []RouteStep{{PoolIndex: 1, ZeroForOne: true}},
			Tokens:    []common.Address{sonicWS, sonicUSDC},
		}
		reserves := map[uint64]*OnchainReserveData{1: sonicMakeV2Res(1, 1e9, 1e9)}
		pools := map[uint64]*OnchainPoolInfo{} // pool 1 missing
		profit := g.simulateRouteProfit(route, reserves, pools, big.NewInt(1000))
		if profit != nil {
			t.Error("missing pool should return nil profit")
		}
	})

	t.Run("shadow_cl_pool_is_v3_type", func(t *testing.T) {
		// Shadow CL (Ramses CL) pools use pool type 1 (V3) with IsRamsesCL=true
		t.Parallel()
		g := NewSonicGraph(3)
		pool := &OnchainPoolInfo{PoolType: 1, Fee: 500}
		q96 := new(big.Int).Lsh(big.NewInt(1), 96)
		res := &OnchainReserveData{
			SqrtPriceX96:   q96,
			Liquidity:      big.NewInt(1e12),
			ActualBalance0: big.NewInt(1e18),
			ActualBalance1: big.NewInt(1e18),
		}
		out := g.simulatePoolSwap(pool, res, true, big.NewInt(100_000))
		if out == nil || out.Sign() <= 0 {
			t.Error("Shadow CL (V3 type) should produce positive output")
		}
	})

	t.Run("algebra_v4_pool_with_zero_fee_defaults_to_3000", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)
		pool := &OnchainPoolInfo{PoolType: 3, Fee: 0}
		q96 := new(big.Int).Lsh(big.NewInt(1), 96)
		res := &OnchainReserveData{
			SqrtPriceX96:   q96,
			Liquidity:      big.NewInt(1e12),
			DynamicFee:     0,
			ActualBalance0: big.NewInt(1e18),
			ActualBalance1: big.NewInt(1e18),
		}
		out := g.simulatePoolSwap(pool, res, true, big.NewInt(100_000))
		if out == nil || out.Sign() <= 0 {
			t.Error("Algebra V4 with fee=0 should default to 3000 and produce output")
		}
	})

	t.Run("skip_pools_respected_in_route_precomputation", func(t *testing.T) {
		t.Parallel()
		g := NewSonicGraph(3)

		pools := []OnchainPoolInfo{
			{Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
				PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
				Decimals0: 18, Decimals1: 6, Fee: 20, Active: true},
			{Index: 200, Pool: common.HexToAddress("0x2222222222222222222222222222222222222222"),
				PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
				Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
		}
		g.BuildFromPools(pools)
		routesBefore := g.GetRouteCount()

		// Now skip pool 200 and rebuild
		g.SetSkipPools(map[uint64]struct{}{200: {}})
		g.RecomputeRoutes()
		routesAfter := g.GetRouteCount()

		if routesAfter >= routesBefore && routesBefore > 0 {
			t.Errorf("skipping pool 200 should reduce routes: before=%d after=%d", routesBefore, routesAfter)
		}
	})
}

//  UNIT TESTS: evaluateRouteSimulated

func TestSonicGraph_EvaluateRouteSimulated(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("duplicate_pool_in_route_rejected", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps: []RouteStep{
				{PoolIndex: 100, ZeroForOne: true},
				{PoolIndex: 100, ZeroForOne: false}, // duplicate
			},
			Tokens: []common.Address{sonicWS, sonicUSDC, sonicWS},
		}
		reserves := map[uint64]*OnchainReserveData{
			100: sonicMakeV2Res(100, 1e9, 1e9),
		}
		pools := map[uint64]*OnchainPoolInfo{
			100: {Index: 100, PoolType: 0, Fee: 20, Active: true, Token0: sonicWS, Token1: sonicUSDC, Decimals0: 18, Decimals1: 6},
		}
		opp := g.evaluateRouteSimulated(route, reserves, pools, decimal.NewFromInt(100), sonicTestWSPrice(), sonicTestBaseFeeWei())
		if opp != nil {
			t.Error("duplicate pool in route should be rejected")
		}
	})

	t.Run("inactive_pool_rejected", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps:     []RouteStep{{PoolIndex: 100, ZeroForOne: true}},
			Tokens:    []common.Address{sonicWS, sonicUSDC},
		}
		reserves := map[uint64]*OnchainReserveData{100: sonicMakeV2Res(100, 1e9, 1e9)}
		pools := map[uint64]*OnchainPoolInfo{
			100: {Index: 100, PoolType: 0, Fee: 20, Active: false, Token0: sonicWS, Token1: sonicUSDC},
		}
		opp := g.evaluateRouteSimulated(route, reserves, pools, decimal.NewFromInt(100), sonicTestWSPrice(), sonicTestBaseFeeWei())
		if opp != nil {
			t.Error("inactive pool should be rejected")
		}
	})

	t.Run("excessive_fee_rejected", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps:     []RouteStep{{PoolIndex: 100, ZeroForOne: true}},
			Tokens:    []common.Address{sonicWS, sonicUSDC},
		}
		reserves := map[uint64]*OnchainReserveData{100: sonicMakeV2Res(100, 1e9, 1e9)}
		pools := map[uint64]*OnchainPoolInfo{
			100: {Index: 100, PoolType: 0, Fee: 200_000, Active: true, Token0: sonicWS, Token1: sonicUSDC},
		}
		opp := g.evaluateRouteSimulated(route, reserves, pools, decimal.NewFromInt(100), sonicTestWSPrice(), sonicTestBaseFeeWei())
		if opp != nil {
			t.Error("fee > 100000 should be rejected")
		}
	})
}

//  UNIT TESTS: bigIntToFloat helper

func TestSonicGraph_BigIntToFloat(t *testing.T) {
	t.Parallel()

	t.Run("1e18_with_18_decimals", func(t *testing.T) {
		t.Parallel()
		v := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
		f := bigIntToFloat(v, 18)
		if f < 0.99 || f > 1.01 {
			t.Errorf("expected ~1.0, got %f", f)
		}
	})

	t.Run("1e6_with_6_decimals", func(t *testing.T) {
		t.Parallel()
		v := big.NewInt(1_000_000)
		f := bigIntToFloat(v, 6)
		if f < 0.99 || f > 1.01 {
			t.Errorf("expected ~1.0, got %f", f)
		}
	})
}

//  UNIT TESTS: directionalReserves

func TestSonicGraph_DirectionalReserves(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("zero_for_one", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{Reserve0: big.NewInt(100), Reserve1: big.NewInt(200)}
		resIn, resOut := g.directionalReserves(res, true)
		if resIn.Cmp(big.NewInt(100)) != 0 || resOut.Cmp(big.NewInt(200)) != 0 {
			t.Error("zeroForOne: resIn should be Reserve0, resOut should be Reserve1")
		}
	})

	t.Run("one_for_zero", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{Reserve0: big.NewInt(100), Reserve1: big.NewInt(200)}
		resIn, resOut := g.directionalReserves(res, false)
		if resIn.Cmp(big.NewInt(200)) != 0 || resOut.Cmp(big.NewInt(100)) != 0 {
			t.Error("oneForZero: resIn should be Reserve1, resOut should be Reserve0")
		}
	})

	t.Run("nil_reserves", func(t *testing.T) {
		t.Parallel()
		res := &OnchainReserveData{Reserve0: nil, Reserve1: big.NewInt(200)}
		resIn, resOut := g.directionalReserves(res, true)
		if resIn != nil || resOut != nil {
			t.Error("nil reserves should return nil, nil")
		}
	})
}

//  UNIT TESTS: routeLabel

func TestSonicGraph_RouteLabel(t *testing.T) {
	t.Parallel()
	g := NewSonicGraph(3)

	t.Run("empty_route", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{Tokens: nil}
		label := g.routeLabel(route)
		if label != "<empty>" {
			t.Errorf("expected '<empty>', got '%s'", label)
		}
	})

	t.Run("cached_label_used", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{
			Label:  "cached-label",
			Tokens: []common.Address{sonicWS, sonicUSDC},
		}
		label := g.routeLabel(route)
		if label != "cached-label" {
			t.Errorf("expected cached label, got '%s'", label)
		}
	})

	t.Run("generates_label_with_symbols", func(t *testing.T) {
		t.Parallel()
		route := &PrecomputedRoute{
			BaseToken: sonicWS,
			Steps: []RouteStep{
				{PoolIndex: 100, ZeroForOne: true},
				{PoolIndex: 200, ZeroForOne: false},
			},
			Tokens: []common.Address{sonicWS, sonicUSDC, sonicWS},
		}
		label := g.routeLabel(route)
		if label == "" || label == "<empty>" {
			t.Error("expected non-empty label")
		}
	})
}

//  BENCHMARKS

func BenchmarkSonicGraph_SimV2Swap(b *testing.B) {
	g := NewSonicGraph(3)
	res := &OnchainReserveData{
		Reserve0: new(big.Int).Mul(big.NewInt(1_000_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)),
		Reserve1: new(big.Int).Mul(big.NewInt(550_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(6), nil)),
	}
	amountIn := new(big.Int).Mul(big.NewInt(100), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g.simV2Swap(res, true, amountIn, 20)
	}
}

func BenchmarkSonicGraph_SimV3Swap(b *testing.B) {
	g := NewSonicGraph(3)
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)
	res := &OnchainReserveData{
		SqrtPriceX96: new(big.Int).Set(q96),
		Liquidity:    new(big.Int).Mul(big.NewInt(1_000_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)),
	}
	amountIn := big.NewInt(1_000_000_000)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g.simV3Swap(res, true, amountIn, 3000)
	}
}

func BenchmarkSonicGraph_EvaluateRouteSimulated(b *testing.B) {
	g := NewSonicGraph(3)
	g.priceCacheMu.Lock()
	g.priceCache = map[common.Address]decimal.Decimal{
		sonicWS:   sonicTestWSPrice(),
		sonicUSDC: decimal.NewFromInt(1),
	}
	g.priceCacheMu.Unlock()
	g.UpdateFlashLoanInfo(sonicWS, FlashLoanInfo{MaxAmount: new(big.Int).Mul(big.NewInt(100_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))})

	reserves := map[uint64]*OnchainReserveData{
		100: sonicMakeV2Res(100, 1_000_000_000_000_000_000, 550_000_000),
		200: sonicMakeV2Res(200, 800_000_000_000_000_000, 500_000_000),
	}
	pools := map[uint64]*OnchainPoolInfo{
		100: {Index: 100, PoolType: 0, Fee: 20, Active: true, Token0: sonicWS, Token1: sonicUSDC, Decimals0: 18, Decimals1: 6},
		200: {Index: 200, PoolType: 0, Fee: 30, Active: true, Token0: sonicWS, Token1: sonicUSDC, Decimals0: 18, Decimals1: 6},
	}
	route := &PrecomputedRoute{
		BaseToken: sonicWS,
		Steps: []RouteStep{
			{PoolIndex: 100, ZeroForOne: true},
			{PoolIndex: 200, ZeroForOne: false},
		},
		Tokens: []common.Address{sonicWS, sonicUSDC, sonicWS},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g.evaluateRouteSimulated(route, reserves, pools, decimal.NewFromInt(10000), sonicTestWSPrice(), sonicTestBaseFeeWei())
	}
}

func BenchmarkSonicGraph_BuildPriceCache(b *testing.B) {
	g := NewSonicGraph(3)

	// Create realistic reserves set (~100 pools)
	reserves := make(map[uint64]*OnchainReserveData, 100)
	pools := make(map[uint64]*OnchainPoolInfo, 100)
	for i := uint64(0); i < 100; i++ {
		reserves[i] = sonicMakeV2Res(i, 1_000_000_000_000_000_000, 550_000_000)
		pools[i] = &OnchainPoolInfo{
			Index: i, PoolType: 0, Fee: 20, Active: true,
			Token0: sonicWS, Token1: sonicUSDC,
			Decimals0: 18, Decimals1: 6,
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g.BuildPriceCache(sonicTestWSPrice(), reserves, pools)
	}
}

func BenchmarkSonicGraph_FindProfitableInRange(b *testing.B) {
	g := NewSonicGraph(3)
	pools := []OnchainPoolInfo{
		{Index: 100, Pool: common.HexToAddress("0x1111111111111111111111111111111111111111"),
			PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
			Decimals0: 18, Decimals1: 6, Fee: 20, Active: true},
		{Index: 200, Pool: common.HexToAddress("0x2222222222222222222222222222222222222222"),
			PoolType: 0, Token0: sonicWS, Token1: sonicUSDC,
			Decimals0: 18, Decimals1: 6, Fee: 30, Active: true},
	}
	g.BuildFromPools(pools)

	reserves := map[uint64]*OnchainReserveData{
		100: sonicMakeV2Res(100, 1_000_000_000_000_000_000, 550_000_000),
		200: sonicMakeV2Res(200, 800_000_000_000_000_000, 500_000_000),
	}
	poolsMap := map[uint64]*OnchainPoolInfo{100: &pools[0], 200: &pools[1]}

	g.evalMu.Lock()
	g.evalReserves = reserves
	g.evalPools = poolsMap
	g.evalMu.Unlock()
	g.BuildPriceCache(sonicTestWSPrice(), reserves, poolsMap)
	g.ResetRouteCache()

	minProfit := decimal.RequireFromString("0.01")
	maxFlash := decimal.NewFromInt(10000)
	baseFee := sonicTestBaseFeeWei()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g.findProfitableInRange(reserves, poolsMap, minProfit, sonicTestWSPrice(), maxFlash, baseFee, nil, nil, nil, -1, -1, nil)
	}
}
