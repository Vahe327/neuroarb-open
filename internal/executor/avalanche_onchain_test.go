package executor

import (
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/internal/config"
)

//  TEST HELPER: create a minimal AvalancheOnchainExecutor without RPC

func newTestAvalancheExecutor() *AvalancheOnchainExecutor {
	a := &AvalancheOnchainExecutor{
		contractAddr:  common.HexToAddress("0x1111111111111111111111111111111111111111"),
		balancerVault: common.HexToAddress("0xBA12222222228d8Ba445958a75a0704d566BF2C8"),
		aavePool:      common.HexToAddress("0x794a61358D6845594F94dc1DB02A252b5b4814aD"),
		v3Quoter:      common.HexToAddress("0xbe0F5544EC67e9B3b2D979aaA43f18Fd87E6257F"),

		pools:    make([]OnchainPoolInfo, 0),
		reserves: make([]OnchainReserveData, 0),

		eventCache:      make(map[uint64]*CachedReserve, 64),
		poolAddrToIndex: make(map[common.Address]uint64),

		gasCache:     make(map[string]gasLimitCacheEntry, 64),
		failedRoutes: make(map[string]*failedRouteEntry, 64),

		blacklistedTokens:  make(map[common.Address]time.Time, 64),
		tokenFailures:      make(map[common.Address]int, 64),
		permanentBlacklist: make(map[common.Address]permBlacklistEntry, 64),
		gasFailCount:       make(map[common.Address]int, 64),

		v3FactoryToQuoter: make(map[common.Address]common.Address),
		poolQuoterCache:   make(map[uint64]common.Address, 64),
		v3DeadDirs:        make(map[uint64]uint64, 64),

		persistentReserves: make(map[uint64]OnchainReserveData, 64),
		cachedReservesMap:  make(map[uint64]*OnchainReserveData, 64),
		lowLiqPools:        make(map[uint64]struct{}, 64),

		deadPoolConsecutive: make(map[uint64]uint32, 64),
		deadPoolSkipUntil:   make(map[uint64]uint64, 64),
		poolExecFails:       make(map[uint64]*poolFailState, 64),

		scanBlacklist:          make(map[common.Address]uint64, 64),
		sessionBlacklistRoutes: make(map[string]string, 64),

		hourlyRoutes:      make(map[string]struct{}, 64),
		hourlyReset:       time.Now().Add(time.Hour),
		totalProfit:       new(big.Int),
		onchainEvalCh:     make(chan OnchainEvalEvent, 100),
		minProfitAfterGas: decimal.RequireFromString("0.50"),
		maxFlashAmountUSD: decimal.NewFromInt(500000),
		maxGasPrice:       big.NewInt(100_000_000_000),
		maxHops:           3,
		coldScanInterval:  30,
	}
	return a
}

//  PURE / UTILITY FUNCTION TESTS

func TestGasLimitForHops(t *testing.T) {
	t.Parallel()
	tests := []struct {
		hops     int
		expected uint64
	}{
		{0, 550_000},    // clamped to 2 hops
		{1, 550_000},    // clamped to 2 hops
		{2, 550_000},    // 200K + 300K + 50K
		{3, 700_000},    // 200K + 450K + 50K
		{4, 850_000},    // 200K + 600K + 50K
		{10, 1_500_000}, // capped at 1.5M
	}
	for _, tc := range tests {
		got := gasLimitForHops(tc.hops)
		if got != tc.expected {
			t.Errorf("gasLimitForHops(%d) = %d, want %d", tc.hops, got, tc.expected)
		}
	}
}

func TestRouteSignature(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		t.Parallel()
		if got := routeSignature(nil); got != "" {
			t.Errorf("expected empty, got %q", got)
		}
	})
	t.Run("single_step", func(t *testing.T) {
		t.Parallel()
		steps := []SwapStepParam{
			{PoolIndex: big.NewInt(42), ZeroForOne: true, AmountOutMin: big.NewInt(0)},
		}
		got := routeSignature(steps)
		if got != "42:1" {
			t.Errorf("expected '42:1', got %q", got)
		}
	})
	t.Run("multi_step", func(t *testing.T) {
		t.Parallel()
		steps := []SwapStepParam{
			{PoolIndex: big.NewInt(1), ZeroForOne: true, AmountOutMin: big.NewInt(0)},
			{PoolIndex: big.NewInt(5), ZeroForOne: false, AmountOutMin: big.NewInt(0)},
			{PoolIndex: big.NewInt(99), ZeroForOne: true, AmountOutMin: big.NewInt(0)},
		}
		got := routeSignature(steps)
		if got != "1:1,5:0,99:1" {
			t.Errorf("expected '1:1,5:0,99:1', got %q", got)
		}
	})
}

func TestGetRouteCooldownFromConfig(t *testing.T) {
	t.Parallel()
	cfg := &config.ExecutorConfig{
		FailedRouteCooldownBlocks:    10,
		FailedRouteSimRevertCooldown: 50,
	}

	tests := []struct {
		reason    string
		failCount int
		expected  uint64
	}{
		{"no_profit", 1, 10},
		{"no_profit", 2, 20},
		{"no_profit", 3, 40},
		{"sim_revert", 1, 50},
		{"sim_revert", 2, 100},
		{"tx_fail", 1, 50},
		{"stale", 1, 50},
		{"unknown", 1, 10},
		// Test max cap at 9000
		{"no_profit", 20, 9000},
		{"sim_revert", 20, 9000},
	}
	for _, tc := range tests {
		got := getRouteCooldownFromConfig(cfg, tc.reason, tc.failCount)
		if got != tc.expected {
			t.Errorf("getRouteCooldownFromConfig(%q, %d) = %d, want %d",
				tc.reason, tc.failCount, got, tc.expected)
		}
	}

	// Test defaults when config has 0
	cfgZero := &config.ExecutorConfig{}
	if got := getRouteCooldownFromConfig(cfgZero, "no_profit", 1); got != 10 {
		t.Errorf("expected default 10, got %d", got)
	}
	if got := getRouteCooldownFromConfig(cfgZero, "sim_revert", 1); got != 50 {
		t.Errorf("expected default 50, got %d", got)
	}
}

func TestIsHoneypotError(t *testing.T) {
	t.Parallel()
	// Non-honeypot patterns
	nonHP := []string{
		"Joe: K",
		"TRANSFER_FAILED",
		"STF",
		"insufficient profit",
		"slippage",
		"context canceled",
		"ds-math-sub-underflow",
		"paused",
		"locked",
	}
	for _, msg := range nonHP {
		if isHoneypotError(msg) {
			t.Errorf("expected false for non-honeypot error: %q", msg)
		}
	}

	// Honeypot patterns
	hp := []string{
		"Trading not active",
		"not allowed",
		"FORBIDDEN",
		"antibot detected",
		"max wallet exceeded",
		"sell limit reached",
		"approve failed for token",
	}
	for _, msg := range hp {
		if !isHoneypotError(msg) {
			t.Errorf("expected true for honeypot error: %q", msg)
		}
	}
}

func TestPoolBackoffDuration(t *testing.T) {
	t.Parallel()
	// Non-hub pools
	if got := poolBackoffDuration(0, false); got != 15*time.Minute {
		t.Errorf("round 0 non-hub: got %v, want 15m", got)
	}
	if got := poolBackoffDuration(1, false); got != 1*time.Hour {
		t.Errorf("round 1 non-hub: got %v, want 1h", got)
	}
	if got := poolBackoffDuration(2, false); got != 3*time.Hour {
		t.Errorf("round 2 non-hub: got %v, want 3h", got)
	}
	if got := poolBackoffDuration(5, false); got != 6*time.Hour {
		t.Errorf("round 5 non-hub: got %v, want 6h", got)
	}

	// Hub pools — shorter backoff
	if got := poolBackoffDuration(0, true); got != 10*time.Minute {
		t.Errorf("round 0 hub: got %v, want 10m", got)
	}
	if got := poolBackoffDuration(1, true); got != 30*time.Minute {
		t.Errorf("round 1 hub: got %v, want 30m", got)
	}
	if got := poolBackoffDuration(5, true); got != 2*time.Hour {
		t.Errorf("round 5 hub: got %v, want 2h (cap)", got)
	}
}

func TestV3VirtualReservesOnchain(t *testing.T) {
	t.Parallel()
	t.Run("nil_inputs", func(t *testing.T) {
		t.Parallel()
		r0, r1 := v3VirtualReservesOnchain(nil, nil)
		if r0.Sign() != 0 || r1.Sign() != 0 {
			t.Error("expected zeros for nil input")
		}
	})
	t.Run("zero_price", func(t *testing.T) {
		t.Parallel()
		r0, r1 := v3VirtualReservesOnchain(big.NewInt(0), big.NewInt(1000))
		if r0.Sign() != 0 || r1.Sign() != 0 {
			t.Error("expected zeros for zero sqrtPriceX96")
		}
	})
	t.Run("valid_inputs", func(t *testing.T) {
		t.Parallel()
		// Use realistic sqrt price and liquidity
		sqrtPrice := new(big.Int).Lsh(big.NewInt(1), 96) // exactly 2^96 → price=1
		liq := big.NewInt(1_000_000)
		r0, r1 := v3VirtualReservesOnchain(sqrtPrice, liq)
		if r0.Sign() <= 0 || r1.Sign() <= 0 {
			t.Errorf("expected positive reserves, got r0=%s r1=%s", r0.String(), r1.String())
		}
		// At sqrtPrice=2^96, reserves should be equal
		if r0.Cmp(r1) != 0 {
			t.Errorf("at price=1, reserves should be equal: r0=%s r1=%s", r0, r1)
		}
	})
}

func TestBoolToUint64(t *testing.T) {
	t.Parallel()
	if boolToUint64(true) != 1 {
		t.Error("true should be 1")
	}
	if boolToUint64(false) != 0 {
		t.Error("false should be 0")
	}
}

//  RACE CONDITION TESTS — concurrent map accesses with -race detector

func TestAvalanche_RaceEventCache(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			a.eventCacheMu.Lock()
			a.eventCache[idx] = &CachedReserve{
				Data:        OnchainReserveData{PoolIndex: idx, Success: true, Reserve0: big.NewInt(1000), Reserve1: big.NewInt(2000)},
				BlockNumber: 100,
				UpdatedAt:   time.Now(),
			}
			a.eventCacheMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.eventCacheMu.RLock()
			_ = a.eventCache[idx]
			a.eventCacheMu.RUnlock()
		}()
	}
	wg.Wait()

	a.eventCacheMu.RLock()
	if len(a.eventCache) != n {
		t.Errorf("expected %d entries, got %d", n, len(a.eventCache))
	}
	a.eventCacheMu.RUnlock()
}

func TestAvalanche_RacePoolAddrToIndex(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		idx := uint64(i)
		go func() {
			defer wg.Done()
			a.poolAddrIndexMu.Lock()
			a.poolAddrToIndex[addr] = idx
			a.poolAddrIndexMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.poolAddrIndexMu.RLock()
			_ = a.poolAddrToIndex[addr]
			a.poolAddrIndexMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RacePersistentReserves(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			a.persistentReservesMu.Lock()
			a.persistentReserves[idx] = OnchainReserveData{
				PoolIndex: idx, Success: true,
				Reserve0: big.NewInt(5000), Reserve1: big.NewInt(6000),
			}
			a.persistentReservesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.persistentReservesMu.RLock()
			_ = a.persistentReserves[idx]
			a.persistentReservesMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RaceBlacklistedTokens(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1000)))
		go func() {
			defer wg.Done()
			a.blacklistedTokensMu.Lock()
			a.blacklistedTokens[addr] = time.Now().Add(time.Hour)
			a.blacklistedTokensMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.blacklistedTokensMu.RLock()
			_ = a.blacklistedTokens[addr]
			a.blacklistedTokensMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RacePermanentBlacklist(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 2000)))
		go func() {
			defer wg.Done()
			a.permanentBlacklistMu.Lock()
			a.permanentBlacklist[addr] = permBlacklistEntry{
				Reason:  "test",
				AddedAt: time.Now(),
			}
			a.permanentBlacklistMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.permanentBlacklistMu.RLock()
			_ = a.permanentBlacklist[addr]
			a.permanentBlacklistMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RaceTokenFailures(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 3000)))
		go func() {
			defer wg.Done()
			a.tokenFailuresMu.Lock()
			a.tokenFailures[addr]++
			a.tokenFailuresMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.tokenFailuresMu.RLock()
			_ = a.tokenFailures[addr]
			a.tokenFailuresMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RaceGasFailCount(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 4000)))
		go func() {
			defer wg.Done()
			a.gasFailCountMu.Lock()
			a.gasFailCount[addr]++
			a.gasFailCountMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.gasFailCountMu.Lock()
			_ = a.gasFailCount[addr]
			a.gasFailCountMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RaceFailedRoutes(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		key := "route_" + string(rune('A'+i%26))
		block := uint64(i)
		go func() {
			defer wg.Done()
			markRouteFailedEntry(a.failedRoutes, &a.failedRoutesMu, key, block, "no_profit")
		}()
		go func() {
			defer wg.Done()
			a.failedRoutesMu.RLock()
			_ = a.failedRoutes[key]
			a.failedRoutesMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RaceSessionBlacklistRoutes(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		key := "session_route_" + string(rune('A'+i%26))
		go func() {
			defer wg.Done()
			a.sessionBlacklistRoutesMu.Lock()
			a.sessionBlacklistRoutes[key] = "test reason"
			a.sessionBlacklistRoutesMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.sessionBlacklistRoutesMu.RLock()
			_ = a.sessionBlacklistRoutes[key]
			a.sessionBlacklistRoutesMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RaceScanBlacklist(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 5000)))
		go func() {
			defer wg.Done()
			a.scanBlacklistMu.Lock()
			a.scanBlacklist[addr] = 99999
			a.scanBlacklistMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.scanBlacklistMu.RLock()
			_ = a.scanBlacklist[addr]
			a.scanBlacklistMu.RUnlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RaceDeadPools(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 3)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			a.deadPoolMu.Lock()
			a.deadPoolConsecutive[idx]++
			a.deadPoolMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.deadPoolMu.Lock()
			a.deadPoolSkipUntil[idx] = 999999
			a.deadPoolMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.deadPoolMu.Lock()
			_ = a.deadPoolConsecutive[idx]
			_ = a.deadPoolSkipUntil[idx]
			a.deadPoolMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RacePoolExecFails(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		idx := uint64(i)
		go func() {
			defer wg.Done()
			a.poolExecFailsMu.Lock()
			a.poolExecFails[idx] = &poolFailState{ConsecFails: 1, TotalRounds: 0}
			a.poolExecFailsMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.poolExecFailsMu.Lock()
			_ = a.poolExecFails[idx]
			a.poolExecFailsMu.Unlock()
		}()
	}
	wg.Wait()
}

func TestAvalanche_RaceGasCache(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	var wg sync.WaitGroup
	const n = 100

	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		key := routeSignature([]SwapStepParam{
			{PoolIndex: big.NewInt(int64(i)), ZeroForOne: true, AmountOutMin: big.NewInt(0)},
		})
		go func() {
			defer wg.Done()
			a.gasCacheMu.Lock()
			a.gasCache[key] = gasLimitCacheEntry{gasLimit: 500000, updatedAt: time.Now()}
			a.gasCacheMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			a.gasCacheMu.RLock()
			_ = a.gasCache[key]
			a.gasCacheMu.RUnlock()
		}()
	}
	wg.Wait()
}

//  POOL REGISTRATION AND LOOKUP

func TestAvalanche_SetPoolsAndLookup(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	token0 := common.HexToAddress("0x0000000000000000000000000000000000000001")
	token1 := common.HexToAddress("0x0000000000000000000000000000000000000002")
	pool := common.HexToAddress("0x0000000000000000000000000000000000000ABC")

	pools := []OnchainPoolInfo{
		{Index: 0, Pool: pool, PoolType: 0, Token0: token0, Token1: token1, Active: true},
		{Index: 1, Pool: common.HexToAddress("0x000000000000000000000000000000000000DEF0"), PoolType: 1, Token0: token0, Token1: token1, Active: true},
	}

	a.poolsMu.Lock()
	a.pools = pools
	a.poolsMu.Unlock()
	a.buildPoolAddressIndex()

	// Verify pool address index
	a.poolAddrIndexMu.RLock()
	idx, ok := a.poolAddrToIndex[pool]
	a.poolAddrIndexMu.RUnlock()
	if !ok || idx != 0 {
		t.Errorf("expected pool at index 0, got idx=%d ok=%v", idx, ok)
	}

	// SetPoolActive
	a.SetPoolActive(0, false)
	a.poolsMu.RLock()
	if a.pools[0].Active {
		t.Error("pool 0 should be inactive")
	}
	a.poolsMu.RUnlock()

	a.SetPoolActive(0, true)
	a.poolsMu.RLock()
	if !a.pools[0].Active {
		t.Error("pool 0 should be active again")
	}
	a.poolsMu.RUnlock()
}

func TestAvalanche_GetPoolStats(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	pools := []OnchainPoolInfo{
		{Index: 0, Active: true},
		{Index: 1, Active: true},
		{Index: 2, Active: false},
	}
	a.poolsMu.Lock()
	a.pools = pools
	a.poolsMu.Unlock()

	total, active, hp := a.GetPoolStats()
	if total != 3 {
		t.Errorf("expected total=3, got %d", total)
	}
	if active != 2 {
		t.Errorf("expected active=2, got %d", active)
	}
	if hp != 0 {
		t.Errorf("expected honeypot=0, got %d", hp)
	}
}

func TestAvalanche_GetPoolsSnapshot(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	original := []OnchainPoolInfo{
		{Index: 0, Active: true},
		{Index: 1, Active: false},
	}
	a.poolsMu.Lock()
	a.pools = original
	a.poolsMu.Unlock()

	snap := a.GetPoolsSnapshot()
	if len(snap) != 2 {
		t.Fatalf("expected 2 pools, got %d", len(snap))
	}
	// Modify snapshot — original should not change
	snap[0].Active = false
	a.poolsMu.RLock()
	if !a.pools[0].Active {
		t.Error("modifying snapshot should not affect original")
	}
	a.poolsMu.RUnlock()
}

//  TOKEN BLACKLISTING

func TestAvalanche_BlacklistSnapshot(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	addrActive := common.HexToAddress("0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	addrExpired := common.HexToAddress("0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB")
	addrPerm := common.HexToAddress("0xCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC")

	// Active temp blacklist
	a.blacklistedTokensMu.Lock()
	a.blacklistedTokens[addrActive] = time.Now().Add(time.Hour)
	a.blacklistedTokens[addrExpired] = time.Now().Add(-time.Hour) // expired
	a.blacklistedTokensMu.Unlock()

	// Permanent blacklist
	a.permanentBlacklistMu.Lock()
	a.permanentBlacklist[addrPerm] = permBlacklistEntry{Reason: "test", AddedAt: time.Now()}
	a.permanentBlacklistMu.Unlock()

	snap := a.getBlacklistSnapshot()

	if _, ok := snap[addrActive]; !ok {
		t.Error("active temp blacklisted token should be in snapshot")
	}
	if _, ok := snap[addrExpired]; ok {
		t.Error("expired temp blacklisted token should NOT be in snapshot")
	}
	if _, ok := snap[addrPerm]; !ok {
		t.Error("permanent blacklisted token should be in snapshot")
	}
}

func TestAvalanche_CleanExpiredBlacklist(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	active := common.HexToAddress("0x1111111111111111111111111111111111111111")
	expired := common.HexToAddress("0x2222222222222222222222222222222222222222")

	a.blacklistedTokensMu.Lock()
	a.blacklistedTokens[active] = time.Now().Add(time.Hour)
	a.blacklistedTokens[expired] = time.Now().Add(-time.Minute)
	a.blacklistedTokensMu.Unlock()

	a.cleanExpiredBlacklist()

	a.blacklistedTokensMu.RLock()
	if _, ok := a.blacklistedTokens[active]; !ok {
		t.Error("active token should remain after cleanup")
	}
	if _, ok := a.blacklistedTokens[expired]; ok {
		t.Error("expired token should be removed after cleanup")
	}
	a.blacklistedTokensMu.RUnlock()
}

func TestAvalanche_IsTokenPermanentlyBlacklisted(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	addrFresh := common.HexToAddress("0xAAAA000000000000000000000000000000000001")
	addrExpired := common.HexToAddress("0xBBBB000000000000000000000000000000000002")

	a.permanentBlacklistMu.Lock()
	a.permanentBlacklist[addrFresh] = permBlacklistEntry{Reason: "fresh", AddedAt: time.Now()}
	a.permanentBlacklist[addrExpired] = permBlacklistEntry{Reason: "old", AddedAt: time.Now().Add(-2 * permanentBlacklistTTL)}
	a.permanentBlacklistMu.Unlock()

	if !a.IsTokenPermanentlyBlacklisted(addrFresh.Hex()) {
		t.Error("fresh entry should be blacklisted")
	}
	if a.IsTokenPermanentlyBlacklisted(addrExpired.Hex()) {
		t.Error("expired entry should NOT be blacklisted")
	}
	if a.IsTokenPermanentlyBlacklisted("0xDEAD000000000000000000000000000000000000") {
		t.Error("unknown token should NOT be blacklisted")
	}
}

func TestAvalanche_IsTokenBlacklisted_Both(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	addrTemp := common.HexToAddress("0x1111000000000000000000000000000000000001")
	addrPerm := common.HexToAddress("0x2222000000000000000000000000000000000002")
	addrNone := common.HexToAddress("0x3333000000000000000000000000000000000003")

	a.blacklistedTokensMu.Lock()
	a.blacklistedTokens[addrTemp] = time.Now().Add(time.Hour)
	a.blacklistedTokensMu.Unlock()

	a.permanentBlacklistMu.Lock()
	a.permanentBlacklist[addrPerm] = permBlacklistEntry{Reason: "test", AddedAt: time.Now()}
	a.permanentBlacklistMu.Unlock()

	if !a.IsTokenBlacklisted(addrTemp.Hex()) {
		t.Error("temp-blacklisted token should be blacklisted")
	}
	if !a.IsTokenBlacklisted(addrPerm.Hex()) {
		t.Error("perm-blacklisted token should be blacklisted")
	}
	if a.IsTokenBlacklisted(addrNone.Hex()) {
		t.Error("non-blacklisted token should NOT be blacklisted")
	}
}

//  FAILED ROUTE TRACKING

func TestMarkRouteFailedEntry(t *testing.T) {
	t.Parallel()
	routes := make(map[string]*failedRouteEntry)
	var mu sync.RWMutex

	markRouteFailedEntry(routes, &mu, "r1", 100, "no_profit")
	if routes["r1"].Count != 1 || routes["r1"].Block != 100 {
		t.Errorf("first failure: count=%d block=%d", routes["r1"].Count, routes["r1"].Block)
	}

	markRouteFailedEntry(routes, &mu, "r1", 200, "sim_revert")
	if routes["r1"].Count != 2 || routes["r1"].Block != 200 || routes["r1"].Reason != "sim_revert" {
		t.Error("second failure should increment and update")
	}
}

func TestAvalanche_MarkRouteFailedWithBlacklist(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	// Fail 4 times — should NOT blacklist
	for i := 0; i < 4; i++ {
		a.markRouteFailedWithBlacklist("testroute", uint64(i+1), "sim_revert")
	}
	a.sessionBlacklistRoutesMu.RLock()
	_, exists := a.sessionBlacklistRoutes["testroute"]
	a.sessionBlacklistRoutesMu.RUnlock()
	if exists {
		t.Error("should not be session-blacklisted after 4 failures")
	}

	// Fail 5th time — should blacklist
	a.markRouteFailedWithBlacklist("testroute", 5, "sim_revert")
	a.sessionBlacklistRoutesMu.RLock()
	reason, exists := a.sessionBlacklistRoutes["testroute"]
	a.sessionBlacklistRoutesMu.RUnlock()
	if !exists {
		t.Error("should be session-blacklisted after 5 sim_revert failures")
	}
	if reason == "" {
		t.Error("blacklist reason should not be empty")
	}
}

func TestAvalanche_MarkRouteFailedWithBlacklist_NonSimRevert(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	// no_profit failures should NOT trigger session blacklist
	for i := 0; i < 10; i++ {
		a.markRouteFailedWithBlacklist("profit_route", uint64(i+1), "no_profit")
	}
	a.sessionBlacklistRoutesMu.RLock()
	_, exists := a.sessionBlacklistRoutes["profit_route"]
	a.sessionBlacklistRoutesMu.RUnlock()
	if exists {
		t.Error("no_profit failures should NOT trigger session blacklist")
	}
}

//  DEAD POOL TRACKING

func TestAvalanche_DeadPoolTracking(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	a.deadPoolMu.Lock()
	a.deadPoolConsecutive[42] = 3
	a.deadPoolSkipUntil[42] = 100000
	a.deadPoolMu.Unlock()

	a.deadPoolMu.Lock()
	count := a.deadPoolConsecutive[42]
	skip := a.deadPoolSkipUntil[42]
	a.deadPoolMu.Unlock()

	if count != 3 {
		t.Errorf("expected consecutive=3, got %d", count)
	}
	if skip != 100000 {
		t.Errorf("expected skipUntil=100000, got %d", skip)
	}
}

//  CIRCUIT BREAKER

func TestAvalanche_CircuitBreaker(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	// Provide a minimal executor with config for circuit breaker
	a.executor = &Executor{
		config: &config.Config{
			ExecutionLoop: config.ExecutionLoopConfig{
				CircuitBreakerMax:   3,
				CircuitBreakerPause: 100 * time.Millisecond,
			},
		},
	}

	// Initially not open
	if a.cbIsOpen() {
		t.Error("circuit breaker should be closed initially")
	}

	// Record failures
	a.cbRecordFail()
	a.cbRecordFail()
	if a.cbIsOpen() {
		t.Error("should not be open after 2 failures (threshold=3)")
	}

	// 3rd failure trips it
	a.cbRecordFail()
	if !a.cbIsOpen() {
		t.Error("should be open after 3 failures")
	}

	// Wait for pause to expire
	time.Sleep(150 * time.Millisecond)
	if a.cbIsOpen() {
		t.Error("should be closed after pause expires")
	}
}

func TestAvalanche_CircuitBreakerSuccess(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()
	a.executor = &Executor{
		config: &config.Config{
			ExecutionLoop: config.ExecutionLoopConfig{
				CircuitBreakerMax:   3,
				CircuitBreakerPause: time.Hour,
			},
		},
	}

	a.cbRecordFail()
	a.cbRecordFail()
	a.cbRecordSuccess() // reset

	// After success reset, 2 more failures should not trip
	a.cbRecordFail()
	a.cbRecordFail()
	if a.cbIsOpen() {
		t.Error("should not trip after success reset + 2 failures")
	}
}

//  COMPETITION PROFIT PERCENTAGE

func TestAvalanche_CompetitionMinProfitPct(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	// Default with no data
	if got := a.competitionMinProfitPct(); got != 80 {
		t.Errorf("expected 80 with no data, got %d", got)
	}

	// Simulate high win rate: 5/5
	a.competitionTotal.Store(5)
	a.competitionWins.Store(5)
	a.competitionResetAt.Store(time.Now().Add(time.Hour).Unix())

	if got := a.competitionMinProfitPct(); got != 90 {
		t.Errorf("expected 90 for 100%% win rate, got %d", got)
	}

	// Low win rate: 1/5
	a.competitionWins.Store(1)
	if got := a.competitionMinProfitPct(); got != 60 {
		t.Errorf("expected 60 for 20%% win rate, got %d", got)
	}
}

func TestAvalanche_RecordCompetitionOutcome(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	a.recordCompetitionOutcome(true)
	a.recordCompetitionOutcome(true)
	a.recordCompetitionOutcome(false)

	if a.competitionTotal.Load() != 3 {
		t.Errorf("expected total=3, got %d", a.competitionTotal.Load())
	}
	if a.competitionWins.Load() != 2 {
		t.Errorf("expected wins=2, got %d", a.competitionWins.Load())
	}
}

//  GAS CACHE

func TestAvalanche_GasCacheTTL(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	key := "test_route"

	// Add entry
	a.gasCacheMu.Lock()
	a.gasCache[key] = gasLimitCacheEntry{gasLimit: 600000, updatedAt: time.Now()}
	a.gasCacheMu.Unlock()

	// Read it back
	a.gasCacheMu.RLock()
	entry, ok := a.gasCache[key]
	a.gasCacheMu.RUnlock()
	if !ok {
		t.Fatal("gas cache entry not found")
	}
	if entry.gasLimit != 600000 {
		t.Errorf("expected gasLimit=600000, got %d", entry.gasLimit)
	}
	if time.Since(entry.updatedAt) > gasLimitCacheTTL {
		t.Error("entry should not be expired immediately")
	}
}

//  RESERVE SNAPSHOT

func TestAvalanche_GetReserveForPool(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	// From event cache (priority)
	a.eventCacheMu.Lock()
	a.eventCache[10] = &CachedReserve{
		Data:        OnchainReserveData{PoolIndex: 10, Success: true, Reserve0: big.NewInt(1111), Reserve1: big.NewInt(2222)},
		BlockNumber: 50,
		UpdatedAt:   time.Now(),
	}
	a.eventCacheMu.Unlock()

	data, ok := a.GetReserveForPool(10)
	if !ok || data == nil {
		t.Fatal("expected reserve data from event cache")
	}
	if data.Reserve0.Int64() != 1111 {
		t.Errorf("expected Reserve0=1111, got %d", data.Reserve0.Int64())
	}

	// From reserves slice (fallback)
	a.reservesMu.Lock()
	a.reserves = []OnchainReserveData{
		{PoolIndex: 20, Success: true, Reserve0: big.NewInt(3333), Reserve1: big.NewInt(4444)},
	}
	a.reservesMu.Unlock()

	data, ok = a.GetReserveForPool(20)
	if !ok || data == nil {
		t.Fatal("expected reserve data from reserves slice")
	}
	if data.Reserve0.Int64() != 3333 {
		t.Errorf("expected Reserve0=3333, got %d", data.Reserve0.Int64())
	}

	// Not found
	_, ok = a.GetReserveForPool(999)
	if ok {
		t.Error("expected not found for unknown pool index")
	}
}

//  POOL EXEC FAILURE TRACKING

func TestAvalanche_ResetPoolExecFailure(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	// Pre-populate failure state
	a.poolExecFailsMu.Lock()
	a.poolExecFails[5] = &poolFailState{ConsecFails: 3, TotalRounds: 1}
	a.poolExecFails[10] = &poolFailState{ConsecFails: 7, TotalRounds: 2}
	a.poolExecFailsMu.Unlock()

	opp := &AvalancheOpportunity{
		Steps: []SwapStepParam{
			{PoolIndex: big.NewInt(5), ZeroForOne: true, AmountOutMin: big.NewInt(0)},
			{PoolIndex: big.NewInt(10), ZeroForOne: false, AmountOutMin: big.NewInt(0)},
		},
	}

	a.resetPoolExecFailure(opp)

	a.poolExecFailsMu.Lock()
	_, exists5 := a.poolExecFails[5]
	_, exists10 := a.poolExecFails[10]
	a.poolExecFailsMu.Unlock()

	if exists5 {
		t.Error("pool 5 failure state should be deleted after success")
	}
	if exists10 {
		t.Error("pool 10 failure state should be deleted after success")
	}
}

func TestAvalanche_ReactivateExpiredPools(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	// Set up a pool
	a.poolsMu.Lock()
	a.pools = []OnchainPoolInfo{
		{Index: 7, Active: false, Pool: common.HexToAddress("0x0000000000000000000000000000000000000007")},
	}
	a.poolsMu.Unlock()

	// Add pool failure with expired backoff
	a.poolExecFailsMu.Lock()
	a.poolExecFails[7] = &poolFailState{
		ConsecFails:   0,
		TotalRounds:   1,
		DeactivatedAt: time.Now().Add(-2 * time.Hour), // 2 hours ago
		BackoffDur:    1 * time.Hour,                  // 1 hour backoff (expired)
	}
	a.poolExecFailsMu.Unlock()

	a.reactivateExpiredPools()

	a.poolsMu.RLock()
	if !a.pools[0].Active {
		t.Error("pool should be reactivated after backoff expired")
	}
	a.poolsMu.RUnlock()
}

//  V3 DEAD DIRS SNAPSHOT

func TestAvalanche_GetV3DeadDirsSnapshot(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	currentBlock := uint64(1000)
	a.lastBlock.Store(currentBlock)

	a.v3DeadDirsMu.Lock()
	a.v3DeadDirs[1] = currentBlock - 10  // recent — should be included
	a.v3DeadDirs[2] = currentBlock - 200 // old — should be excluded
	a.v3DeadDirs[3] = currentBlock - 99  // boundary — included (< 100 blocks ago)
	a.v3DeadDirsMu.Unlock()

	snap := a.getV3DeadDirsSnapshot()
	if _, ok := snap[1]; !ok {
		t.Error("recent dead dir should be in snapshot")
	}
	if _, ok := snap[2]; ok {
		t.Error("old dead dir should NOT be in snapshot")
	}
	if _, ok := snap[3]; !ok {
		t.Error("boundary dead dir should be in snapshot")
	}
}

//  QUOTER CACHE

func TestAvalanche_GetQuoterForPool(t *testing.T) {
	t.Parallel()
	a := newTestAvalancheExecutor()

	custom := common.HexToAddress("0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	a.poolQuoterCacheMu.Lock()
	a.poolQuoterCache[42] = custom
	a.poolQuoterCacheMu.Unlock()

	got := a.getQuoterForPool(42)
	if got != custom {
		t.Errorf("expected custom quoter, got %s", got.Hex())
	}

	// Fallback to default
	got = a.getQuoterForPool(999)
	if got != a.v3Quoter {
		t.Errorf("expected default v3Quoter, got %s", got.Hex())
	}
}

//  STEPS TO STRING

func TestStepsToString(t *testing.T) {
	t.Parallel()
	steps := []SwapStepParam{
		{PoolIndex: big.NewInt(0), ZeroForOne: true, AmountOutMin: big.NewInt(100)},
		{PoolIndex: big.NewInt(5), ZeroForOne: false, AmountOutMin: big.NewInt(200)},
	}
	got := stepsToString(steps)
	if got == "" {
		t.Error("expected non-empty string")
	}
}

//  BENCHMARKS

func BenchmarkRouteSignature(b *testing.B) {
	steps := []SwapStepParam{
		{PoolIndex: big.NewInt(100), ZeroForOne: true, AmountOutMin: big.NewInt(0)},
		{PoolIndex: big.NewInt(200), ZeroForOne: false, AmountOutMin: big.NewInt(0)},
		{PoolIndex: big.NewInt(300), ZeroForOne: true, AmountOutMin: big.NewInt(0)},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routeSignature(steps)
	}
}

func BenchmarkGasLimitForHops(b *testing.B) {
	for i := 0; i < b.N; i++ {
		gasLimitForHops(3)
	}
}

func BenchmarkEventCacheLookup(b *testing.B) {
	a := newTestAvalancheExecutor()
	// Pre-populate
	for i := uint64(0); i < 1000; i++ {
		a.eventCache[i] = &CachedReserve{
			Data:        OnchainReserveData{PoolIndex: i, Success: true},
			BlockNumber: 100,
			UpdatedAt:   time.Now(),
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.eventCacheMu.RLock()
		_ = a.eventCache[uint64(i%1000)]
		a.eventCacheMu.RUnlock()
	}
}

func BenchmarkPoolAddrToIndexLookup(b *testing.B) {
	a := newTestAvalancheExecutor()
	addrs := make([]common.Address, 1000)
	for i := 0; i < 1000; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		addrs[i] = addr
		a.poolAddrToIndex[addr] = uint64(i)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.poolAddrIndexMu.RLock()
		_ = a.poolAddrToIndex[addrs[i%1000]]
		a.poolAddrIndexMu.RUnlock()
	}
}

func BenchmarkBlacklistSnapshotBuild(b *testing.B) {
	a := newTestAvalancheExecutor()
	// Pre-populate
	for i := 0; i < 200; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 10000)))
		a.blacklistedTokens[addr] = time.Now().Add(time.Hour)
	}
	for i := 0; i < 100; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 20000)))
		a.permanentBlacklist[addr] = permBlacklistEntry{Reason: "bench", AddedAt: time.Now()}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.getBlacklistSnapshot()
	}
}

func BenchmarkGetRouteCooldownFromConfig(b *testing.B) {
	cfg := &config.ExecutorConfig{
		FailedRouteCooldownBlocks:    10,
		FailedRouteSimRevertCooldown: 50,
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		getRouteCooldownFromConfig(cfg, "no_profit", 3)
	}
}

func BenchmarkIsHoneypotError(b *testing.B) {
	msg := "TRANSFER_FAILED: some long error message with details"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		isHoneypotError(msg)
	}
}

func BenchmarkV3VirtualReserves(b *testing.B) {
	sqrtPrice := new(big.Int).Lsh(big.NewInt(1), 96)
	liq := big.NewInt(1_000_000_000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v3VirtualReservesOnchain(sqrtPrice, liq)
	}
}
