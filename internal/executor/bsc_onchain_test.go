package executor

import (
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

// newTestBSCOnchainExecutor creates a minimal BSCOnchainExecutor for testing.
// No real RPC or network connections — only in-memory state is initialized.
func newTestBSCOnchainExecutor() *BSCOnchainExecutor {
	boe := &BSCOnchainExecutor{
		pools:         make([]OnchainPoolInfo, 0),
		poolAddrToIdx: make(map[common.Address]int),

		reserves:         make([]OnchainReserveData, 0),
		reserveAddrToIdx: make(map[common.Address]int),

		blacklist:     make(map[common.Address]time.Time),
		permBlacklist: make(map[common.Address]struct{}),
		tempBlacklist: make(map[common.Address]time.Time),

		pendingTaxes: make(map[common.Address]*BSCTokenTaxInfo),

		poolDeactivations: make(map[common.Address]time.Time),

		cachedReservesMap:   make(map[uint64]*OnchainReserveData),
		deadPoolConsecutive: make(map[uint64]int),
		deadPoolSkipUntil:   make(map[uint64]time.Time),
		poolExecFails:       make(map[uint64]*poolFailState),
		routeFails:          make(map[string]*routeFailState),
		gasLimitCache:       make(map[string]gasLimitCacheEntry),
		prevReserves:        make(map[uint64]reserveFingerprint),
		cachedPoolMap:       make(map[uint64]*OnchainPoolInfo),
		dexScreenerPrices:   make(map[common.Address]decimal.Decimal),
		dirtyPools:          make(map[uint64]struct{}),
		knownGoodTokens:     make(map[common.Address]struct{}),

		minProfitUSD:  decimal.NewFromFloat(5.0),
		maxGasPrice:   big.NewInt(10_000_000_000), // 10 gwei
		onchainEvalCh: make(chan OnchainEvalEvent, 100),
	}

	return boe
}

// addTestPool registers a pool in the executor's pool and reserve slices.
func addTestPool(boe *BSCOnchainExecutor, idx uint64, poolAddr, token0, token1 common.Address, poolType uint8, fee uint32, active bool) {
	pool := OnchainPoolInfo{
		Index:     idx,
		Pool:      poolAddr,
		PoolType:  poolType,
		Token0:    token0,
		Token1:    token1,
		Decimals0: 18,
		Decimals1: 18,
		Fee:       fee,
		Active:    active,
	}

	boe.poolsMu.Lock()
	boe.poolAddrToIdx[poolAddr] = len(boe.pools)
	boe.pools = append(boe.pools, pool)
	boe.poolsMu.Unlock()

	reserve := OnchainReserveData{
		PoolIndex: idx,
		Success:   true,
		Reserve0:  big.NewInt(1_000_000_000_000_000_000), // 1e18
		Reserve1:  big.NewInt(1_000_000_000_000_000_000),
	}

	boe.reservesMu.Lock()
	boe.reserveAddrToIdx[poolAddr] = len(boe.reserves)
	boe.reserves = append(boe.reserves, reserve)
	boe.reservesMu.Unlock()
}

//  UNIT TESTS: Pool Registration and Lookup

func TestBSCPoolRegistrationAndLookup(t *testing.T) {
	t.Parallel()

	t.Run("register_single_pool", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		poolAddr := common.HexToAddress("0x0000000000000000000000000000000000000001")
		token0 := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c") // WBNB
		token1 := common.HexToAddress("0x55d398326f99059fF775485246999027B3197955") // USDT

		addTestPool(boe, 0, poolAddr, token0, token1, 0, 25, true)

		boe.poolsMu.RLock()
		if len(boe.pools) != 1 {
			t.Fatalf("expected 1 pool, got %d", len(boe.pools))
		}
		idx, found := boe.poolAddrToIdx[poolAddr]
		boe.poolsMu.RUnlock()

		if !found {
			t.Fatal("pool not found in poolAddrToIdx")
		}
		if idx != 0 {
			t.Fatalf("expected index 0, got %d", idx)
		}
	})

	t.Run("register_multiple_pools", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()

		for i := 0; i < 10; i++ {
			addr := common.BigToAddress(big.NewInt(int64(i + 1)))
			token0 := common.BigToAddress(big.NewInt(int64(100 + i)))
			token1 := common.BigToAddress(big.NewInt(int64(200 + i)))
			addTestPool(boe, uint64(i), addr, token0, token1, 0, 25, true)
		}

		boe.poolsMu.RLock()
		if len(boe.pools) != 10 {
			t.Fatalf("expected 10 pools, got %d", len(boe.pools))
		}
		boe.poolsMu.RUnlock()
	})

	t.Run("duplicate_pool_address_overwrites_index", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		poolAddr := common.HexToAddress("0x0000000000000000000000000000000000000001")
		token0 := common.BigToAddress(big.NewInt(100))
		token1 := common.BigToAddress(big.NewInt(200))

		addTestPool(boe, 0, poolAddr, token0, token1, 0, 25, true)
		addTestPool(boe, 1, poolAddr, token0, token1, 0, 25, true)

		boe.poolsMu.RLock()
		// Second registration overwrites the index in the map
		idx := boe.poolAddrToIdx[poolAddr]
		boe.poolsMu.RUnlock()

		if idx != 1 {
			t.Fatalf("expected overwritten index 1, got %d", idx)
		}
	})

	t.Run("lookup_nonexistent_pool", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		unknown := common.HexToAddress("0xDEADBEEF00000000000000000000000000000000")

		boe.poolsMu.RLock()
		_, found := boe.poolAddrToIdx[unknown]
		boe.poolsMu.RUnlock()

		if found {
			t.Fatal("expected pool NOT found")
		}
	})
}

//  UNIT TESTS: GetPoolStats

func TestBSCGetPoolStats(t *testing.T) {
	t.Parallel()

	boe := newTestBSCOnchainExecutor()
	token0 := common.BigToAddress(big.NewInt(100))
	token1 := common.BigToAddress(big.NewInt(200))

	addTestPool(boe, 0, common.BigToAddress(big.NewInt(1)), token0, token1, 0, 25, true)
	addTestPool(boe, 1, common.BigToAddress(big.NewInt(2)), token0, token1, 0, 25, true)
	addTestPool(boe, 2, common.BigToAddress(big.NewInt(3)), token0, token1, 0, 25, false) // inactive

	// Add honeypot tokens
	hp1 := common.HexToAddress("0x1111111111111111111111111111111111111111")
	hp2 := common.HexToAddress("0x2222222222222222222222222222222222222222")
	boe.permBlacklistMu.Lock()
	boe.permBlacklist[hp1] = struct{}{}
	boe.permBlacklist[hp2] = struct{}{}
	boe.permBlacklistMu.Unlock()

	total, active, honeypots := boe.GetPoolStats()
	if total != 3 {
		t.Errorf("expected totalPools=3, got %d", total)
	}
	if active != 2 {
		t.Errorf("expected activePools=2, got %d", active)
	}
	if honeypots != 2 {
		t.Errorf("expected honeypotTokens=2, got %d", honeypots)
	}
}

//  UNIT TESTS: Reserve Updates

func TestBSCReserveUpdate(t *testing.T) {
	t.Parallel()

	t.Run("update_existing_reserve", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		poolAddr := common.BigToAddress(big.NewInt(1))
		addTestPool(boe, 0, poolAddr, common.BigToAddress(big.NewInt(100)), common.BigToAddress(big.NewInt(200)), 0, 25, true)

		newR0 := big.NewInt(5_000_000_000_000_000_000)
		newR1 := big.NewInt(3_000_000_000_000_000_000)

		boe.reservesMu.Lock()
		if ri, ok := boe.reserveAddrToIdx[poolAddr]; ok {
			boe.reserves[ri].Reserve0 = newR0
			boe.reserves[ri].Reserve1 = newR1
		}
		boe.reservesMu.Unlock()

		boe.reservesMu.RLock()
		ri := boe.reserveAddrToIdx[poolAddr]
		r0 := boe.reserves[ri].Reserve0
		r1 := boe.reserves[ri].Reserve1
		boe.reservesMu.RUnlock()

		if r0.Cmp(newR0) != 0 {
			t.Errorf("reserve0 mismatch: got %s, want %s", r0, newR0)
		}
		if r1.Cmp(newR1) != 0 {
			t.Errorf("reserve1 mismatch: got %s, want %s", r1, newR1)
		}
	})

	t.Run("update_unknown_pool_noop", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		unknown := common.HexToAddress("0xDEAD000000000000000000000000000000000000")

		boe.reservesMu.RLock()
		_, ok := boe.reserveAddrToIdx[unknown]
		boe.reservesMu.RUnlock()

		if ok {
			t.Fatal("expected unknown pool NOT in reserveAddrToIdx")
		}
	})

	t.Run("zero_reserves", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		poolAddr := common.BigToAddress(big.NewInt(1))
		addTestPool(boe, 0, poolAddr, common.BigToAddress(big.NewInt(100)), common.BigToAddress(big.NewInt(200)), 0, 25, true)

		boe.reservesMu.Lock()
		ri := boe.reserveAddrToIdx[poolAddr]
		boe.reserves[ri].Reserve0 = big.NewInt(0)
		boe.reserves[ri].Reserve1 = big.NewInt(0)
		boe.reservesMu.Unlock()

		boe.reservesMu.RLock()
		r0 := boe.reserves[ri].Reserve0
		r1 := boe.reserves[ri].Reserve1
		boe.reservesMu.RUnlock()

		if r0.Sign() != 0 || r1.Sign() != 0 {
			t.Error("expected zero reserves")
		}
	})
}

//  UNIT TESTS: Blacklist Management

func TestBSCBlacklistManagement(t *testing.T) {
	t.Parallel()

	t.Run("permanent_blacklist", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		token := common.HexToAddress("0xAAAA000000000000000000000000000000000001")

		boe.permBlacklistMu.Lock()
		boe.permBlacklist[token] = struct{}{}
		boe.permBlacklistMu.Unlock()

		snapshot := boe.getBlacklistSnapshot()
		if _, found := snapshot[token]; !found {
			t.Error("permanently blacklisted token not in snapshot")
		}
	})

	t.Run("temp_blacklist_active", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		token := common.HexToAddress("0xBBBB000000000000000000000000000000000001")

		boe.tempBlacklistMu.Lock()
		boe.tempBlacklist[token] = time.Now().Add(1 * time.Hour) // expires in 1h
		boe.tempBlacklistMu.Unlock()

		snapshot := boe.getBlacklistSnapshot()
		if _, found := snapshot[token]; !found {
			t.Error("temp-blacklisted token should be in snapshot")
		}
	})

	t.Run("temp_blacklist_expired", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		token := common.HexToAddress("0xCCCC000000000000000000000000000000000001")

		boe.tempBlacklistMu.Lock()
		boe.tempBlacklist[token] = time.Now().Add(-1 * time.Hour) // expired 1h ago
		boe.tempBlacklistMu.Unlock()

		snapshot := boe.getBlacklistSnapshot()
		if _, found := snapshot[token]; found {
			t.Error("expired temp-blacklisted token should NOT be in snapshot")
		}
	})

	t.Run("dynamic_blacklist_active", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		token := common.HexToAddress("0xDDDD000000000000000000000000000000000001")

		boe.blacklistMu.Lock()
		boe.blacklist[token] = time.Now().Add(30 * time.Minute)
		boe.blacklistMu.Unlock()

		snapshot := boe.getBlacklistSnapshot()
		if _, found := snapshot[token]; !found {
			t.Error("dynamic-blacklisted token should be in snapshot")
		}
	})

	t.Run("dynamic_blacklist_expired", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		token := common.HexToAddress("0xEEEE000000000000000000000000000000000001")

		boe.blacklistMu.Lock()
		boe.blacklist[token] = time.Now().Add(-10 * time.Minute)
		boe.blacklistMu.Unlock()

		snapshot := boe.getBlacklistSnapshot()
		if _, found := snapshot[token]; found {
			t.Error("expired dynamic-blacklisted token should NOT be in snapshot")
		}
	})

	t.Run("combined_snapshot", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()

		permToken := common.HexToAddress("0x0001000000000000000000000000000000000001")
		tempToken := common.HexToAddress("0x0002000000000000000000000000000000000001")
		dynToken := common.HexToAddress("0x0003000000000000000000000000000000000001")
		expiredToken := common.HexToAddress("0x0004000000000000000000000000000000000001")

		boe.permBlacklistMu.Lock()
		boe.permBlacklist[permToken] = struct{}{}
		boe.permBlacklistMu.Unlock()

		boe.tempBlacklistMu.Lock()
		boe.tempBlacklist[tempToken] = time.Now().Add(1 * time.Hour)
		boe.tempBlacklist[expiredToken] = time.Now().Add(-1 * time.Hour)
		boe.tempBlacklistMu.Unlock()

		boe.blacklistMu.Lock()
		boe.blacklist[dynToken] = time.Now().Add(1 * time.Hour)
		boe.blacklistMu.Unlock()

		snapshot := boe.getBlacklistSnapshot()
		if len(snapshot) != 3 {
			t.Errorf("expected 3 tokens in snapshot, got %d", len(snapshot))
		}
		for _, tok := range []common.Address{permToken, tempToken, dynToken} {
			if _, ok := snapshot[tok]; !ok {
				t.Errorf("expected %s in snapshot", tok.Hex())
			}
		}
		if _, ok := snapshot[expiredToken]; ok {
			t.Error("expired token should not be in snapshot")
		}
	})

	t.Run("known_good_token_not_blacklisted", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		knownGood := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c") // WBNB
		boe.knownGoodTokens[knownGood] = struct{}{}

		// addToTempBlacklist should skip known-good tokens
		boe.addToTempBlacklist(knownGood, 1*time.Hour, "test")

		boe.tempBlacklistMu.RLock()
		_, found := boe.tempBlacklist[knownGood]
		boe.tempBlacklistMu.RUnlock()

		if found {
			t.Error("known-good token should NOT be temp-blacklisted")
		}
	})
}

//  UNIT TESTS: Pool Deactivation Management

func TestBSCPoolDeactivations(t *testing.T) {
	t.Parallel()

	t.Run("deactivate_and_retrieve", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		pool1 := common.HexToAddress("0x1111111111111111111111111111111111111111")
		pool2 := common.HexToAddress("0x2222222222222222222222222222222222222222")

		boe.poolDeactivationsMu.Lock()
		boe.poolDeactivations[pool1] = time.Now()
		boe.poolDeactivations[pool2] = time.Now()
		boe.poolDeactivationsMu.Unlock()

		deactivated := boe.getDeactivatedPools()
		if len(deactivated) != 2 {
			t.Fatalf("expected 2 deactivated pools, got %d", len(deactivated))
		}
		if _, ok := deactivated[pool1]; !ok {
			t.Error("pool1 should be deactivated")
		}
		if _, ok := deactivated[pool2]; !ok {
			t.Error("pool2 should be deactivated")
		}
	})

	t.Run("no_deactivations", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		deactivated := boe.getDeactivatedPools()
		if len(deactivated) != 0 {
			t.Fatalf("expected 0 deactivated pools, got %d", len(deactivated))
		}
	})
}

//  UNIT TESTS: Token Tax Info (pendingTaxes)

func TestBSCSetTokenTax(t *testing.T) {
	t.Parallel()

	t.Run("tax_buffered_when_no_graph", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		// No graph loaded → tax should be buffered
		tokenHex := "0xAAAA000000000000000000000000000000000001"
		boe.SetTokenTax(tokenHex, 300, 500)

		token := common.HexToAddress(tokenHex)
		boe.pendingTaxesMu.Lock()
		info, found := boe.pendingTaxes[token]
		boe.pendingTaxesMu.Unlock()

		if !found {
			t.Fatal("expected tax in pendingTaxes")
		}
		if info.BuyTaxBps != 300 || info.SellTaxBps != 500 {
			t.Errorf("tax mismatch: buy=%d sell=%d", info.BuyTaxBps, info.SellTaxBps)
		}
	})

	t.Run("tax_applied_to_graph_when_available", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()

		// Create a graph and store it
		g := &BSCGraph{
			adjacency:    make(map[common.Address][]GraphEdge),
			baseTokenSet: make(map[common.Address]struct{}),
			tokenTaxes:   make(map[common.Address]*BSCTokenTaxInfo),
		}
		boe.graph.Store(g)

		tokenHex := "0xBBBB000000000000000000000000000000000001"
		boe.SetTokenTax(tokenHex, 200, 400)

		token := common.HexToAddress(tokenHex)
		tax := g.getTokenTax(token)
		if tax == nil {
			t.Fatal("expected tax in graph")
		}
		if tax.BuyTaxBps != 200 || tax.SellTaxBps != 400 {
			t.Errorf("tax mismatch: buy=%d sell=%d", tax.BuyTaxBps, tax.SellTaxBps)
		}

		// pendingTaxes should NOT have it
		boe.pendingTaxesMu.Lock()
		_, inPending := boe.pendingTaxes[token]
		boe.pendingTaxesMu.Unlock()
		if inPending {
			t.Error("tax should NOT be in pendingTaxes when graph is available")
		}
	})
}

//  UNIT TESTS: Route Fail Tracking

func TestBSCRouteFailTracking(t *testing.T) {
	t.Parallel()

	t.Run("first_fail_cooldown", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		cooldown, blacklisted := boe.addRouteFail("0xAAA->WBNB->0xBBB", 100, "sim_revert")
		if cooldown != 10 {
			t.Errorf("expected cooldown=10, got %d", cooldown)
		}
		if blacklisted {
			t.Error("should not be blacklisted on first fail")
		}
	})

	t.Run("exponential_backoff", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		route := "0xAAA->WBNB->0xBBB"

		expected := []uint64{10, 50, 200, 500, 500, 500, 1000}
		for i, want := range expected {
			cooldown, _ := boe.addRouteFail(route, uint64(100+i*10), "sim_revert")
			if cooldown != want {
				t.Errorf("fail #%d: expected cooldown=%d, got %d", i+1, want, cooldown)
			}
		}
	})

	t.Run("base_token_route_never_blacklisted", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		route := "WBNB->USDT->WBNB"

		for i := 0; i < 200; i++ {
			_, blacklisted := boe.addRouteFail(route, uint64(100+i), "sim_revert")
			if blacklisted {
				t.Fatalf("base-token route should NEVER be blacklisted, blacklisted at fail #%d", i+1)
			}
		}
	})

	t.Run("non_base_route_blacklisted_at_100_fails", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		route := "0xAAA->WBNB->0xBBB"

		var blacklisted bool
		for i := 0; i < 100; i++ {
			_, blacklisted = boe.addRouteFail(route, uint64(100+i), "sim_revert")
		}
		if !blacklisted {
			t.Error("expected blacklisted=true at 100 fails")
		}
	})

	t.Run("cooldown_check", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		route := "0xAAA->WBNB->0xBBB"
		boe.addRouteFail(route, 100, "sim_revert")

		// Block 105: should still be cooling down (cooldown is 10 blocks from block 100)
		if !boe.IsRouteCoolingDown(route, 105) {
			t.Error("expected route to be cooling down at block 105")
		}

		// Block 111: cooldown expired (100 + 10 = 110)
		if boe.IsRouteCoolingDown(route, 111) {
			t.Error("expected route NOT cooling down at block 111")
		}
	})

	t.Run("route_success_resets_fails", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		route := "0xAAA->WBNB->0xBBB"

		for i := 0; i < 5; i++ {
			boe.addRouteFail(route, uint64(100+i), "sim_revert")
		}

		boe.recordRouteSuccess(route)

		boe.routeFailsMu.RLock()
		state := boe.routeFails[route]
		boe.routeFailsMu.RUnlock()

		if state.TotalFails != 0 {
			t.Errorf("expected TotalFails=0 after success, got %d", state.TotalFails)
		}
	})

	t.Run("fast_blacklist", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		route := "0xHONEYPOT->WBNB->0xVICTIM"

		boe.addRouteFailFast(route, 100, "fee-on-transfer")

		if !boe.IsRouteCoolingDown(route, 200) {
			t.Error("fast-blacklisted route should be cooling down forever")
		}

		boe.routeFailsMu.RLock()
		state := boe.routeFails[route]
		boe.routeFailsMu.RUnlock()

		if !state.Blacklisted {
			t.Error("expected route to be blacklisted")
		}
		if state.TotalFails != 3 {
			t.Errorf("expected TotalFails=3 (fast-track), got %d", state.TotalFails)
		}
	})
}

//  UNIT TESTS: routeFailCooldownBlocks

func TestRouteFailCooldownBlocks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fails    int
		expected uint64
	}{
		{0, 10},
		{1, 10},
		{2, 50},
		{3, 200},
		{4, 500},
		{5, 500},
		{6, 500},
		{7, 1000},
		{100, 1000},
	}

	for _, tc := range cases {
		got := routeFailCooldownBlocks(tc.fails)
		if got != tc.expected {
			t.Errorf("routeFailCooldownBlocks(%d) = %d, want %d", tc.fails, got, tc.expected)
		}
	}
}

//  UNIT TESTS: isBaseTokenOnlyRoute

func TestBSCIsBaseTokenOnlyRoute(t *testing.T) {
	t.Parallel()

	cases := []struct {
		route    string
		expected bool
	}{
		{"WBNB->USDT->WBNB", true},
		{"WBNB->USDC->BUSD->WBNB", true},
		{"0xAAA->WBNB->0xBBB", false},
		{"WBNB->0xAAA->USDT", false},
		{"WBNB", false}, // single segment
		{"", false},
	}

	for _, tc := range cases {
		got := isBaseTokenOnlyRoute(tc.route)
		if got != tc.expected {
			t.Errorf("isBaseTokenOnlyRoute(%q) = %v, want %v", tc.route, got, tc.expected)
		}
	}
}

//  UNIT TESTS: isZeroOutputRevert

func TestIsZeroOutputRevert(t *testing.T) {
	t.Parallel()

	t.Run("nil_error", func(t *testing.T) {
		if isZeroOutputRevert(nil) {
			t.Error("nil error should return false")
		}
	})

	t.Run("matching_error", func(t *testing.T) {
		// 4e88422a + 64 zero hex chars (32 bytes of 0)
		errMsg := "execution reverted: 4e88422a0000000000000000000000000000000000000000000000000000000000000000some_more"
		err := &testError{msg: errMsg}
		if !isZeroOutputRevert(err) {
			t.Error("expected true for zero output revert")
		}
	})

	t.Run("non_matching_selector", func(t *testing.T) {
		errMsg := "execution reverted: deadbeef0000000000000000000000000000000000000000000000000000000000000000"
		err := &testError{msg: errMsg}
		if isZeroOutputRevert(err) {
			t.Error("expected false for wrong selector")
		}
	})

	t.Run("non_zero_output", func(t *testing.T) {
		errMsg := "execution reverted: 4e88422a0000000000000000000000000000000000000000000000000000000000000001"
		err := &testError{msg: errMsg}
		if isZeroOutputRevert(err) {
			t.Error("expected false for non-zero output")
		}
	})
}

type testError struct {
	msg string
}

func (e *testError) Error() string { return e.msg }

//  UNIT TESTS: Reserve Fingerprint and Change Detection

func TestMakeFingerprint(t *testing.T) {
	t.Parallel()

	t.Run("normal_values", func(t *testing.T) {
		res := &OnchainReserveData{
			Reserve0: big.NewInt(1_000_000),
			Reserve1: big.NewInt(2_000_000),
		}
		fp := makeFingerprint(res)
		if fp.R0Low != 1_000_000 || fp.R1Low != 2_000_000 {
			t.Errorf("unexpected fingerprint: %+v", fp)
		}
	})

	t.Run("nil_reserves", func(t *testing.T) {
		res := &OnchainReserveData{}
		fp := makeFingerprint(res)
		if fp.R0Low != 0 || fp.R1Low != 0 {
			t.Errorf("expected zero fingerprint for nil reserves, got %+v", fp)
		}
	})

	t.Run("large_reserves", func(t *testing.T) {
		// >2^64
		large := new(big.Int).Lsh(big.NewInt(1), 128)
		res := &OnchainReserveData{
			Reserve0: large,
			Reserve1: big.NewInt(42),
		}
		fp := makeFingerprint(res)
		if fp.R0BitLen != 129 {
			t.Errorf("expected R0BitLen=129, got %d", fp.R0BitLen)
		}
	})
}

func TestBSCFindChangedPools(t *testing.T) {
	t.Parallel()

	boe := newTestBSCOnchainExecutor()

	// First call: all pools are "changed" (no previous state)
	boe.prevReserves = nil
	reserveMap := map[uint64]*OnchainReserveData{
		0: {Reserve0: big.NewInt(100), Reserve1: big.NewInt(200)},
		1: {Reserve0: big.NewInt(300), Reserve1: big.NewInt(400)},
	}
	changed := boe.findChangedPools(reserveMap)
	if len(changed) != 2 {
		t.Errorf("first call: expected 2 changed pools, got %d", len(changed))
	}

	// Second call: same reserves → no changes
	changed = boe.findChangedPools(reserveMap)
	if len(changed) != 0 {
		t.Errorf("second call (same): expected 0 changed pools, got %d", len(changed))
	}

	// Third call: one reserve changed
	reserveMap[0] = &OnchainReserveData{Reserve0: big.NewInt(999), Reserve1: big.NewInt(200)}
	changed = boe.findChangedPools(reserveMap)
	if len(changed) != 1 {
		t.Errorf("third call: expected 1 changed pool, got %d", len(changed))
	}
}

//  UNIT TESTS: Circuit Breaker

func TestBSCCircuitBreaker(t *testing.T) {
	t.Parallel()

	t.Run("not_open_initially", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		if boe.cbIsOpen() {
			t.Error("circuit breaker should not be open initially")
		}
	})

	t.Run("opens_after_consecutive_fails", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		// Default threshold in cbRecordFail is 20 consecutive fails
		for i := 0; i < 20; i++ {
			boe.cbRecordFail()
		}
		if !boe.cbIsOpen() {
			t.Error("circuit breaker should be open after 20 consecutive fails")
		}
	})

	t.Run("resets_on_success", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		for i := 0; i < 3; i++ {
			boe.cbRecordFail()
		}
		boe.cbRecordSuccess()
		boe.cbMu.Lock()
		fails := boe.cbConsecutiveFails
		boe.cbMu.Unlock()
		if fails != 0 {
			t.Errorf("expected 0 consecutive fails after success, got %d", fails)
		}
	})
}

//  UNIT TESTS: LastBlock

func TestBSCLastBlock(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	if boe.LastBlock() != 0 {
		t.Error("expected last block 0 initially")
	}

	boe.lastBlock.Store(12345)
	if boe.LastBlock() != 12345 {
		t.Errorf("expected last block 12345, got %d", boe.LastBlock())
	}
}

//  UNIT TESTS: Pending TX Guard

func TestBSCPendingTxGuard(t *testing.T) {
	t.Parallel()

	t.Run("no_pending_tx", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		if boe.isPendingTxActive(100) {
			t.Error("no pending TX should mean not active")
		}
	})

	t.Run("set_and_clear", func(t *testing.T) {
		t.Parallel()
		boe := newTestBSCOnchainExecutor()
		txHash := common.HexToHash("0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890")
		boe.setPendingTx(txHash, 42, 100)

		if !boe.isPendingTxActive(100) {
			t.Error("pending TX should be active")
		}

		boe.clearPendingTx()
		if boe.isPendingTxActive(100) {
			t.Error("pending TX should not be active after clear")
		}
	})
}

//  RACE CONDITION TESTS

func TestBSCRace_ConcurrentPoolRegistration(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 50

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			addr := common.BigToAddress(big.NewInt(int64(idx + 1)))
			token0 := common.BigToAddress(big.NewInt(int64(1000 + idx)))
			token1 := common.BigToAddress(big.NewInt(int64(2000 + idx)))
			addTestPool(boe, uint64(idx), addr, token0, token1, 0, 25, true)
		}(i)
	}

	wg.Wait()

	boe.poolsMu.RLock()
	count := len(boe.pools)
	boe.poolsMu.RUnlock()

	if count != numGoroutines {
		t.Errorf("expected %d pools, got %d", numGoroutines, count)
	}
}

func TestBSCRace_ConcurrentReserveUpdates(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	// Pre-register some pools
	for i := 0; i < 10; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		token0 := common.BigToAddress(big.NewInt(int64(100 + i)))
		token1 := common.BigToAddress(big.NewInt(int64(200 + i)))
		addTestPool(boe, uint64(i), addr, token0, token1, 0, 25, true)
	}

	var wg sync.WaitGroup
	const numWriters = 20
	const numReaders = 20

	// Writers: update reserves concurrently
	for i := 0; i < numWriters; i++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				poolIdx := w % 10
				addr := common.BigToAddress(big.NewInt(int64(poolIdx + 1)))
				boe.reservesMu.Lock()
				if ri, ok := boe.reserveAddrToIdx[addr]; ok {
					boe.reserves[ri].Reserve0 = big.NewInt(int64(w*100 + j))
					boe.reserves[ri].Reserve1 = big.NewInt(int64(w*100 + j + 1))
				}
				boe.reservesMu.Unlock()
			}
		}(i)
	}

	// Readers: read reserves concurrently
	for i := 0; i < numReaders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				boe.reservesMu.RLock()
				for _, r := range boe.reserves {
					_ = r.Reserve0
					_ = r.Reserve1
				}
				boe.reservesMu.RUnlock()
			}
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentBlacklistAccess(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 30

	// Writers: add to blacklist
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			token := common.BigToAddress(big.NewInt(int64(idx + 1)))
			boe.blacklistMu.Lock()
			boe.blacklist[token] = time.Now().Add(time.Duration(idx) * time.Minute)
			boe.blacklistMu.Unlock()
		}(i)
	}

	// Readers: take snapshots concurrently
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = boe.getBlacklistSnapshot()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentPermBlacklistAccess(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 30

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			token := common.BigToAddress(big.NewInt(int64(idx + 1)))
			boe.permBlacklistMu.Lock()
			boe.permBlacklist[token] = struct{}{}
			boe.permBlacklistMu.Unlock()
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			boe.permBlacklistMu.RLock()
			_ = len(boe.permBlacklist)
			boe.permBlacklistMu.RUnlock()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentTempBlacklistAccess(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 30

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			token := common.BigToAddress(big.NewInt(int64(idx + 1)))
			boe.addToTempBlacklist(token, 10*time.Minute, "race_test")
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = boe.getBlacklistSnapshot()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentPoolDeactivationsAccess(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 30

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			pool := common.BigToAddress(big.NewInt(int64(idx + 1)))
			boe.poolDeactivationsMu.Lock()
			boe.poolDeactivations[pool] = time.Now()
			boe.poolDeactivationsMu.Unlock()
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = boe.getDeactivatedPools()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentPendingTaxesAccess(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 30

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tokenHex := common.BigToAddress(big.NewInt(int64(idx + 1))).Hex()
			boe.SetTokenTax(tokenHex, uint16(idx*10), uint16(idx*20))
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			boe.pendingTaxesMu.Lock()
			_ = len(boe.pendingTaxes)
			boe.pendingTaxesMu.Unlock()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentRouteFailTracking(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 30

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			route := "0xAAA->WBNB->0xBBB"
			boe.addRouteFail(route, uint64(100+idx), "sim_revert")
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			route := "0xAAA->WBNB->0xBBB"
			_ = boe.IsRouteCoolingDown(route, uint64(100+idx))
		}(i)
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentDirtyPools(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 30

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			boe.dirtyPoolsMu.Lock()
			boe.dirtyPools[uint64(idx)] = struct{}{}
			boe.dirtyPoolsMu.Unlock()
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			boe.dirtyPoolsMu.Lock()
			_ = len(boe.dirtyPools)
			boe.dirtyPoolsMu.Unlock()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentCachedReservesMap(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 30

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			boe.cachedReservesMapMu.Lock()
			boe.cachedReservesMap[uint64(idx)] = &OnchainReserveData{
				PoolIndex: uint64(idx),
				Reserve0:  big.NewInt(int64(idx * 1000)),
				Reserve1:  big.NewInt(int64(idx * 2000)),
				Success:   true,
			}
			boe.cachedReservesMapMu.Unlock()
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			boe.cachedReservesMapMu.RLock()
			for _, r := range boe.cachedReservesMap {
				_ = r.Reserve0
			}
			boe.cachedReservesMapMu.RUnlock()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentDeadPoolTracking(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 20

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			boe.deadPoolConsecutiveMu.Lock()
			boe.deadPoolConsecutive[uint64(idx)]++
			boe.deadPoolConsecutiveMu.Unlock()

			boe.deadPoolSkipUntilMu.Lock()
			boe.deadPoolSkipUntil[uint64(idx)] = time.Now().Add(5 * time.Minute)
			boe.deadPoolSkipUntilMu.Unlock()
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			boe.deadPoolConsecutiveMu.RLock()
			_ = len(boe.deadPoolConsecutive)
			boe.deadPoolConsecutiveMu.RUnlock()

			boe.deadPoolSkipUntilMu.RLock()
			_ = len(boe.deadPoolSkipUntil)
			boe.deadPoolSkipUntilMu.RUnlock()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentAtomicValues(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 30

	// Concurrent atomic stores and loads
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			boe.lastBlock.Store(uint64(idx))
			boe.totalScans.Add(1)
			boe.totalOpps.Add(1)
			boe.totalExecs.Add(1)
			boe.lastKnownBNBPrice.Store(decimal.NewFromInt(int64(600 + idx)))
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = boe.lastBlock.Load()
			_ = boe.totalScans.Load()
			_ = boe.totalOpps.Load()
			_ = boe.totalExecs.Load()
			_ = boe.lastKnownBNBPrice.Load()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentPoolExecFails(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 20

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			boe.poolExecFailsMu.Lock()
			poolIdx := uint64(idx % 5)
			if _, ok := boe.poolExecFails[poolIdx]; !ok {
				boe.poolExecFails[poolIdx] = &poolFailState{}
			}
			boe.poolExecFails[poolIdx].ConsecFails++
			boe.poolExecFailsMu.Unlock()
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			boe.poolExecFailsMu.RLock()
			_ = len(boe.poolExecFails)
			boe.poolExecFailsMu.RUnlock()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentGasLimitCache(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 20

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := common.BigToAddress(big.NewInt(int64(idx))).Hex()
			boe.gasLimitCacheMu.Lock()
			boe.gasLimitCache[key] = gasLimitCacheEntry{
				gasLimit:  uint64(200000 + idx),
				updatedAt: time.Now(),
			}
			boe.gasLimitCacheMu.Unlock()
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			boe.gasLimitCacheMu.RLock()
			_ = len(boe.gasLimitCache)
			boe.gasLimitCacheMu.RUnlock()
		}()
	}

	wg.Wait()
}

func TestBSCRace_ConcurrentCircuitBreaker(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	var wg sync.WaitGroup
	const numGoroutines = 20

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%3 == 0 {
				boe.cbRecordFail()
			} else if idx%3 == 1 {
				boe.cbRecordSuccess()
			} else {
				_ = boe.cbIsOpen()
			}
		}(i)
	}

	wg.Wait()
}

//  BENCHMARKS

func BenchmarkBSCPoolLookup(b *testing.B) {
	boe := newTestBSCOnchainExecutor()

	// Register 1000 pools
	for i := 0; i < 1000; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		token0 := common.BigToAddress(big.NewInt(int64(10000 + i)))
		token1 := common.BigToAddress(big.NewInt(int64(20000 + i)))
		addTestPool(boe, uint64(i), addr, token0, token1, 0, 25, true)
	}

	lookupAddr := common.BigToAddress(big.NewInt(500))

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		boe.poolsMu.RLock()
		_, _ = boe.poolAddrToIdx[lookupAddr]
		boe.poolsMu.RUnlock()
	}
}

func BenchmarkBSCReserveUpdate(b *testing.B) {
	boe := newTestBSCOnchainExecutor()

	addr := common.BigToAddress(big.NewInt(1))
	token0 := common.BigToAddress(big.NewInt(100))
	token1 := common.BigToAddress(big.NewInt(200))
	addTestPool(boe, 0, addr, token0, token1, 0, 25, true)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		boe.reservesMu.Lock()
		if ri, ok := boe.reserveAddrToIdx[addr]; ok {
			boe.reserves[ri].Reserve0 = big.NewInt(int64(i * 1000))
			boe.reserves[ri].Reserve1 = big.NewInt(int64(i * 2000))
		}
		boe.reservesMu.Unlock()
	}
}

func BenchmarkBSCBlacklistCheck(b *testing.B) {
	boe := newTestBSCOnchainExecutor()

	// Add 100 perm + 100 temp + 100 dynamic blacklist entries
	for i := 0; i < 100; i++ {
		boe.permBlacklist[common.BigToAddress(big.NewInt(int64(i+1)))] = struct{}{}
		boe.tempBlacklist[common.BigToAddress(big.NewInt(int64(i+1001)))] = time.Now().Add(1 * time.Hour)
		boe.blacklist[common.BigToAddress(big.NewInt(int64(i+2001)))] = time.Now().Add(1 * time.Hour)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = boe.getBlacklistSnapshot()
	}
}

func BenchmarkBSCRouteFailCooldownCheck(b *testing.B) {
	boe := newTestBSCOnchainExecutor()

	// Pre-populate route fails
	for i := 0; i < 100; i++ {
		route := common.BigToAddress(big.NewInt(int64(i))).Hex() + "->WBNB->" + common.BigToAddress(big.NewInt(int64(i+1000))).Hex()
		boe.routeFails[route] = &routeFailState{
			TotalFails:  i % 10,
			CooldownEnd: uint64(100 + i*10),
		}
	}

	route := common.BigToAddress(big.NewInt(50)).Hex() + "->WBNB->" + common.BigToAddress(big.NewInt(1050)).Hex()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = boe.IsRouteCoolingDown(route, uint64(i%1000))
	}
}

func BenchmarkBSCFindChangedPools(b *testing.B) {
	boe := newTestBSCOnchainExecutor()

	reserveMap := make(map[uint64]*OnchainReserveData, 1000)
	for i := 0; i < 1000; i++ {
		reserveMap[uint64(i)] = &OnchainReserveData{
			Reserve0: big.NewInt(int64(i * 1000)),
			Reserve1: big.NewInt(int64(i * 2000)),
		}
	}

	// Initialize prevReserves
	boe.findChangedPools(reserveMap)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Mutate one reserve to simulate real-world scenario
		reserveMap[uint64(i%1000)].Reserve0 = big.NewInt(int64(i))
		_ = boe.findChangedPools(reserveMap)
	}
}

//  UNIT TESTS: BSCPoolSyncer basics

func TestBSCPoolSyncer_DiscoveredPoolTracking(t *testing.T) {
	t.Parallel()

	s := &BSCPoolSyncer{
		discovered:     make(map[common.Address]DiscoveredPool),
		registered:     make(map[common.Address]bool),
		decimalsCache:  make(map[common.Address]uint8),
		poolToFactory:  make(map[common.Address]string),
		bannedPools:    make([]BannedPoolInfo, 0),
		trendingTokens: make(map[common.Address]int64),
	}

	poolAddr := common.HexToAddress("0x1111111111111111111111111111111111111111")
	pool := DiscoveredPool{
		Pool:      poolAddr,
		PoolType:  0,
		Token0:    common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c"),
		Token1:    common.HexToAddress("0x55d398326f99059fF775485246999027B3197955"),
		Decimals0: 18,
		Decimals1: 18,
		Fee:       25,
		Factory:   "pancakeswap_v2",
	}

	s.discoveredMu.Lock()
	s.discovered[poolAddr] = pool
	s.discoveredMu.Unlock()

	s.discoveredMu.Lock()
	got, ok := s.discovered[poolAddr]
	s.discoveredMu.Unlock()

	if !ok {
		t.Fatal("pool not found in discovered")
	}
	if got.Factory != "pancakeswap_v2" {
		t.Errorf("expected factory pancakeswap_v2, got %s", got.Factory)
	}
}

func TestBSCPoolSyncer_RegisteredTracking(t *testing.T) {
	t.Parallel()

	s := &BSCPoolSyncer{
		discovered:     make(map[common.Address]DiscoveredPool),
		registered:     make(map[common.Address]bool),
		decimalsCache:  make(map[common.Address]uint8),
		poolToFactory:  make(map[common.Address]string),
		trendingTokens: make(map[common.Address]int64),
	}

	poolAddr := common.HexToAddress("0x1111111111111111111111111111111111111111")

	s.registeredMu.Lock()
	s.registered[poolAddr] = true
	s.registeredMu.Unlock()

	count := s.GetRegisteredCount()
	if count != 1 {
		t.Errorf("expected registered count 1, got %d", count)
	}
}

func TestBSCPoolSyncer_DEXNameLookup(t *testing.T) {
	t.Parallel()

	s := &BSCPoolSyncer{
		discovered:     make(map[common.Address]DiscoveredPool),
		registered:     make(map[common.Address]bool),
		decimalsCache:  make(map[common.Address]uint8),
		poolToFactory:  make(map[common.Address]string),
		trendingTokens: make(map[common.Address]int64),
	}

	poolAddr := common.HexToAddress("0x1111111111111111111111111111111111111111")
	s.poolToFactoryMu.Lock()
	s.poolToFactory[poolAddr] = "biswap_v2"
	s.poolToFactoryMu.Unlock()

	name := s.GetPoolDEXName(poolAddr)
	if name != "biswap_v2" {
		t.Errorf("expected biswap_v2, got %s", name)
	}

	unknownAddr := common.HexToAddress("0x2222222222222222222222222222222222222222")
	name = s.GetPoolDEXName(unknownAddr)
	if name != "" {
		t.Errorf("expected empty string for unknown pool, got %s", name)
	}
}

func TestBSCPoolSyncer_DecimalsCache(t *testing.T) {
	t.Parallel()

	s := &BSCPoolSyncer{
		discovered:     make(map[common.Address]DiscoveredPool),
		registered:     make(map[common.Address]bool),
		decimalsCache:  make(map[common.Address]uint8),
		poolToFactory:  make(map[common.Address]string),
		trendingTokens: make(map[common.Address]int64),
	}

	token := common.HexToAddress("0x55d398326f99059fF775485246999027B3197955")

	s.decimalsCacheMu.Lock()
	s.decimalsCache[token] = 18
	s.decimalsCacheMu.Unlock()

	got := s.getDecimalsCached(token)
	if got != 18 {
		t.Errorf("expected decimals 18, got %d", got)
	}

	unknown := common.HexToAddress("0x1111111111111111111111111111111111111111")
	got = s.getDecimalsCached(unknown)
	if got != 18 {
		t.Errorf("expected 18 (default) for uncached token, got %d", got)
	}
}

func TestBSCPoolSyncer_BannedPools(t *testing.T) {
	t.Parallel()

	s := &BSCPoolSyncer{
		discovered:     make(map[common.Address]DiscoveredPool),
		registered:     make(map[common.Address]bool),
		decimalsCache:  make(map[common.Address]uint8),
		poolToFactory:  make(map[common.Address]string),
		bannedPools:    make([]BannedPoolInfo, 0),
		trendingTokens: make(map[common.Address]int64),
	}

	pool := DiscoveredPool{
		Pool: common.HexToAddress("0xAAAA000000000000000000000000000000000001"),
	}
	s.addBannedPool(pool, "honeypot:token0:0xDEAD")

	banned := s.GetBannedPools()
	if len(banned) != 1 {
		t.Fatalf("expected 1 banned pool, got %d", len(banned))
	}
	if banned[0].BanReason != "honeypot:token0:0xDEAD" {
		t.Errorf("wrong ban reason: %s", banned[0].BanReason)
	}
}

func TestBSCPoolSyncer_TrendingTokens(t *testing.T) {
	t.Parallel()

	s := &BSCPoolSyncer{
		discovered:     make(map[common.Address]DiscoveredPool),
		registered:     make(map[common.Address]bool),
		decimalsCache:  make(map[common.Address]uint8),
		poolToFactory:  make(map[common.Address]string),
		trendingTokens: make(map[common.Address]int64),
	}

	token := common.HexToAddress("0xAAAA000000000000000000000000000000000001")
	s.AddTrendingToken(token)

	s.trendingTokensMu.RLock()
	ts, ok := s.trendingTokens[token]
	s.trendingTokensMu.RUnlock()

	if !ok {
		t.Fatal("trending token not found")
	}
	if ts <= 0 {
		t.Error("expected positive timestamp")
	}
}

//  RACE CONDITION TESTS: BSCPoolSyncer

func TestBSCRace_PoolSyncerDiscovered(t *testing.T) {
	t.Parallel()
	s := &BSCPoolSyncer{
		discovered:     make(map[common.Address]DiscoveredPool),
		registered:     make(map[common.Address]bool),
		decimalsCache:  make(map[common.Address]uint8),
		poolToFactory:  make(map[common.Address]string),
		trendingTokens: make(map[common.Address]int64),
	}

	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			addr := common.BigToAddress(big.NewInt(int64(idx + 1)))
			s.discoveredMu.Lock()
			s.discovered[addr] = DiscoveredPool{Pool: addr}
			s.discoveredMu.Unlock()
		}(i)
	}
	wg.Wait()
}

func TestBSCRace_PoolSyncerRegistered(t *testing.T) {
	t.Parallel()
	s := &BSCPoolSyncer{
		discovered:     make(map[common.Address]DiscoveredPool),
		registered:     make(map[common.Address]bool),
		decimalsCache:  make(map[common.Address]uint8),
		poolToFactory:  make(map[common.Address]string),
		trendingTokens: make(map[common.Address]int64),
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			addr := common.BigToAddress(big.NewInt(int64(idx + 1)))
			s.registeredMu.Lock()
			s.registered[addr] = true
			s.registeredMu.Unlock()
		}(i)
	}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.GetRegisteredCount()
		}()
	}
	wg.Wait()
}

func TestBSCRace_PoolSyncerTrendingTokens(t *testing.T) {
	t.Parallel()
	s := &BSCPoolSyncer{
		discovered:     make(map[common.Address]DiscoveredPool),
		registered:     make(map[common.Address]bool),
		decimalsCache:  make(map[common.Address]uint8),
		poolToFactory:  make(map[common.Address]string),
		trendingTokens: make(map[common.Address]int64),
	}

	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			token := common.BigToAddress(big.NewInt(int64(idx + 1)))
			s.AddTrendingToken(token)
		}(i)
	}
	wg.Wait()
}

//  EDGE CASE: gasLimitCacheEntry type check

func TestBSCGasLimitCacheEntry(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	now := time.Now()
	boe.gasLimitCacheMu.Lock()
	boe.gasLimitCache["testRoute"] = gasLimitCacheEntry{
		gasLimit:  250000,
		updatedAt: now,
	}
	boe.gasLimitCacheMu.Unlock()

	boe.gasLimitCacheMu.RLock()
	entry, ok := boe.gasLimitCache["testRoute"]
	boe.gasLimitCacheMu.RUnlock()

	if !ok {
		t.Fatal("expected cache entry")
	}
	if entry.gasLimit != 250000 {
		t.Errorf("expected gasLimit=250000, got %d", entry.gasLimit)
	}
	if !entry.updatedAt.Equal(now) {
		t.Errorf("expected updatedAt=%v, got %v", now, entry.updatedAt)
	}
}

//  UNIT TESTS: DexScreener Price Cache

func TestBSCDexScreenerPriceCache(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	token := common.HexToAddress("0xAAAA000000000000000000000000000000000001")
	price := decimal.NewFromFloat(42.50)

	boe.dexScreenerPricesMu.Lock()
	boe.dexScreenerPrices[token] = price
	boe.dexScreenerPricesMu.Unlock()

	boe.dexScreenerPricesMu.RLock()
	got, ok := boe.dexScreenerPrices[token]
	boe.dexScreenerPricesMu.RUnlock()

	if !ok {
		t.Fatal("expected price in cache")
	}
	if !got.Equal(price) {
		t.Errorf("expected price %s, got %s", price, got)
	}
}

//  EDGE CASE: Stats atomics

func TestBSCStatsAtomics(t *testing.T) {
	t.Parallel()
	boe := newTestBSCOnchainExecutor()

	boe.totalScans.Add(10)
	boe.totalOpps.Add(5)
	boe.totalExecs.Add(2)
	boe.totalReverts.Add(1)
	boe.totalPreflightReject.Add(3)
	boe.totalPreflightPass.Add(7)
	boe.totalProfit.Add(5000) // $50 in cents

	if boe.totalScans.Load() != 10 {
		t.Errorf("totalScans=%d, want 10", boe.totalScans.Load())
	}
	if boe.totalOpps.Load() != 5 {
		t.Errorf("totalOpps=%d, want 5", boe.totalOpps.Load())
	}
	if boe.totalExecs.Load() != 2 {
		t.Errorf("totalExecs=%d, want 2", boe.totalExecs.Load())
	}
	if boe.totalReverts.Load() != 1 {
		t.Errorf("totalReverts=%d, want 1", boe.totalReverts.Load())
	}
	if boe.totalProfit.Load() != 5000 {
		t.Errorf("totalProfit=%d, want 5000", boe.totalProfit.Load())
	}
}
