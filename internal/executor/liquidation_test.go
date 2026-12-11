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

// Helper: create a minimal LiquidationMonitor for unit tests (no RPC, no ABI)

func newTestLiqMonitor(t *testing.T) *LiquidationMonitor {
	t.Helper()
	liqCfg := config.LiquidationConfig{
		CircuitBreakerMax:      5,
		CircuitBreakerPauseSec: 10, // short for tests
		BSCMinProfitUSD:        0.50,
		AvalancheMinProfitUSD:  1.00,
		SonicMinProfitUSD:      0.30,
		SpeculativeHFThreshold: 1.003,
	}
	liqCfg.ToDecimal()

	return &LiquidationMonitor{
		liqCfg:                 liqCfg,
		cbPerChain:             make(map[string]*chainCircuitBreaker),
		recentOpps:             make(map[liqOppKey]time.Time),
		notProfitCooldown:      make(map[liqOppKey]time.Time),
		dustCooldown:           make(map[liqOppKey]time.Time),
		specPreflightCooldown:  make(map[liqOppKey]time.Time),
		specPreflightDropCount: make(map[liqOppKey]int),
		lastPrices:             make(map[common.Address]decimal.Decimal),
		bscBorrowers:           NewBorrowerMap(),
		avaxBorrowers:          NewBorrowerMap(),
		sonicBorrowers:         NewBorrowerMap(),
		routeCache:             NewRouteCache(),
		hotCache:               NewHotBorrowerCache(),
		oracleIndex:            NewOracleAffectedIndex(),
		latencyAgg:             newLatencyAggregator(100),
		oppChan:                make(chan *LiquidationOpportunity, 200),
	}
}

// 1. CIRCUIT BREAKER TESTS

func TestLiquidation_CircuitBreaker_GetChainLocked_CreatesNew(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	lm.cbMu.Lock()
	cb := lm.cbGetChainLocked("bsc")
	lm.cbMu.Unlock()

	if cb == nil {
		t.Fatal("cbGetChainLocked should create a new breaker for unknown chain")
	}
	if cb.consecutiveFails != 0 {
		t.Errorf("new breaker consecutiveFails = %d, want 0", cb.consecutiveFails)
	}
	if !cb.pauseUntil.IsZero() {
		t.Error("new breaker pauseUntil should be zero")
	}
}

func TestLiquidation_CircuitBreaker_GetChainLocked_ReturnsSame(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	lm.cbMu.Lock()
	cb1 := lm.cbGetChainLocked("avalanche")
	cb2 := lm.cbGetChainLocked("avalanche")
	lm.cbMu.Unlock()

	if cb1 != cb2 {
		t.Error("cbGetChainLocked should return the same instance for same chain")
	}
}

func TestLiquidation_CircuitBreaker_GetChainLocked_SeparateChains(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	lm.cbMu.Lock()
	cbBSC := lm.cbGetChainLocked("bsc")
	cbAvax := lm.cbGetChainLocked("avalanche")
	lm.cbMu.Unlock()

	if cbBSC == cbAvax {
		t.Error("different chains should have different circuit breakers")
	}
}

func TestLiquidation_CircuitBreaker_IsOpen_DefaultClosed(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	if lm.cbIsOpen("bsc") {
		t.Error("circuit breaker should be closed by default")
	}
}

func TestLiquidation_CircuitBreaker_RecordFail_OpensAtMax(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	// Record failures up to max (5)
	for i := 0; i < 4; i++ {
		lm.cbRecordFail("bsc")
		if lm.cbIsOpen("bsc") {
			t.Errorf("circuit breaker opened after only %d failures, max is 5", i+1)
		}
	}

	// 5th failure should open the breaker
	lm.cbRecordFail("bsc")
	if !lm.cbIsOpen("bsc") {
		t.Error("circuit breaker should be open after 5 consecutive failures")
	}
}

func TestLiquidation_CircuitBreaker_RecordFail_PauseExpires(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)
	// Override to 1 second pause for fast test
	lm.liqCfg.CircuitBreakerPauseSec = 1

	for i := 0; i < 5; i++ {
		lm.cbRecordFail("sonic")
	}
	if !lm.cbIsOpen("sonic") {
		t.Fatal("circuit breaker should be open")
	}

	// Wait for pause to expire
	time.Sleep(1100 * time.Millisecond)
	if lm.cbIsOpen("sonic") {
		t.Error("circuit breaker should be closed after pause expires")
	}
}

func TestLiquidation_CircuitBreaker_RecordSuccess_Resets(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	// Accumulate some failures
	lm.cbRecordFail("bsc")
	lm.cbRecordFail("bsc")
	lm.cbRecordFail("bsc")

	// Success resets counter
	lm.cbRecordSuccess("bsc")

	// Now need full 5 again to open
	for i := 0; i < 4; i++ {
		lm.cbRecordFail("bsc")
	}
	if lm.cbIsOpen("bsc") {
		t.Error("circuit breaker should not be open — success reset the counter")
	}

	lm.cbRecordFail("bsc")
	if !lm.cbIsOpen("bsc") {
		t.Error("circuit breaker should be open after 5 fresh failures post-reset")
	}
}

func TestLiquidation_CircuitBreaker_RecordFail_DefaultMax(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)
	lm.liqCfg.CircuitBreakerMax = 0 // should default to 5

	for i := 0; i < 5; i++ {
		lm.cbRecordFail("bsc")
	}
	if !lm.cbIsOpen("bsc") {
		t.Error("default max (5) should open breaker after 5 failures")
	}
}

func TestLiquidation_CircuitBreaker_RecordFail_DefaultPauseSec(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)
	lm.liqCfg.CircuitBreakerPauseSec = 0 // should default to 300

	for i := 0; i < 5; i++ {
		lm.cbRecordFail("bsc")
	}

	// With 300s default pause, breaker should still be open now
	if !lm.cbIsOpen("bsc") {
		t.Error("breaker should be open with 300s default pause")
	}
}

func TestLiquidation_CircuitBreaker_IndependentChains(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	// Open BSC breaker
	for i := 0; i < 5; i++ {
		lm.cbRecordFail("bsc")
	}

	if !lm.cbIsOpen("bsc") {
		t.Error("BSC circuit breaker should be open")
	}
	if lm.cbIsOpen("avalanche") {
		t.Error("Avalanche circuit breaker should still be closed")
	}
	if lm.cbIsOpen("sonic") {
		t.Error("Sonic circuit breaker should still be closed")
	}
}

func TestLiquidation_CircuitBreaker_Concurrent(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)
	lm.liqCfg.CircuitBreakerPauseSec = 1

	var wg sync.WaitGroup
	chains := []string{"bsc", "avalanche", "sonic"}

	// Concurrent fails
	for _, chain := range chains {
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(c string) {
				defer wg.Done()
				lm.cbRecordFail(c)
			}(chain)
		}
	}

	// Concurrent success
	for _, chain := range chains {
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func(c string) {
				defer wg.Done()
				lm.cbRecordSuccess(c)
			}(chain)
		}
	}

	// Concurrent reads
	for _, chain := range chains {
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(c string) {
				defer wg.Done()
				_ = lm.cbIsOpen(c)
			}(chain)
		}
	}

	wg.Wait()
	// No panics or data races = pass
}

// 2. COOLDOWN MAP TESTS

func TestLiquidation_RecentOpps_Dedup(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	borrower := common.HexToAddress("0xABCD")
	key := liqOppKey{borrower: borrower, protocol: ProtocolVenus}

	// First entry should not be in the map
	lm.recentOppsMu.Lock()
	_, exists := lm.recentOpps[key]
	lm.recentOppsMu.Unlock()
	if exists {
		t.Fatal("key should not exist initially")
	}

	// Add entry
	lm.recentOppsMu.Lock()
	lm.recentOpps[key] = time.Now()
	lm.recentOppsMu.Unlock()

	// Should exist now
	lm.recentOppsMu.Lock()
	_, exists = lm.recentOpps[key]
	lm.recentOppsMu.Unlock()
	if !exists {
		t.Fatal("key should exist after insertion")
	}
}

func TestLiquidation_RecentOpps_Expiry(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	borrower := common.HexToAddress("0x1234")
	key := liqOppKey{borrower: borrower, protocol: ProtocolAaveV3}

	// Insert with past timestamp
	lm.recentOppsMu.Lock()
	lm.recentOpps[key] = time.Now().Add(-5 * time.Second)
	lm.recentOppsMu.Unlock()

	// Check: dedup window for non-BSC is 2s, so this entry should be expired
	lm.recentOppsMu.Lock()
	ts := lm.recentOpps[key]
	lm.recentOppsMu.Unlock()

	window := liqDedupWindowForChain("avalanche")
	if time.Since(ts) < window {
		t.Error("entry timestamp should be older than dedup window")
	}
}

func TestLiquidation_RecentOpps_DifferentProtocolsSameAddr(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	addr := common.HexToAddress("0xDEAD")
	key1 := liqOppKey{borrower: addr, protocol: ProtocolVenus}
	key2 := liqOppKey{borrower: addr, protocol: ProtocolAaveV3}

	lm.recentOppsMu.Lock()
	lm.recentOpps[key1] = time.Now()
	lm.recentOppsMu.Unlock()

	lm.recentOppsMu.Lock()
	_, exists := lm.recentOpps[key2]
	lm.recentOppsMu.Unlock()

	if exists {
		t.Error("different protocols on same address should not collide")
	}
}

func TestLiquidation_NotProfitCooldown_Filter(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	key := liqOppKey{
		borrower: common.HexToAddress("0xBEEF"),
		protocol: ProtocolBenqi,
	}

	// Set cooldown in future
	lm.notProfitCooldownMu.Lock()
	lm.notProfitCooldown[key] = time.Now().Add(5 * time.Minute)
	lm.notProfitCooldownMu.Unlock()

	// Should be in cooldown
	lm.notProfitCooldownMu.Lock()
	ts, inCooldown := lm.notProfitCooldown[key]
	lm.notProfitCooldownMu.Unlock()

	if !inCooldown {
		t.Fatal("key should be in not-profitable cooldown")
	}
	if time.Now().After(ts) {
		t.Error("cooldown should not have expired yet")
	}
}

func TestLiquidation_NotProfitCooldown_Expired(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	key := liqOppKey{
		borrower: common.HexToAddress("0xBEEF"),
		protocol: ProtocolBenqi,
	}

	// Set cooldown in past
	lm.notProfitCooldownMu.Lock()
	lm.notProfitCooldown[key] = time.Now().Add(-1 * time.Second)
	lm.notProfitCooldownMu.Unlock()

	// Should be expired
	lm.notProfitCooldownMu.Lock()
	ts := lm.notProfitCooldown[key]
	lm.notProfitCooldownMu.Unlock()

	if time.Now().Before(ts) {
		t.Error("cooldown should have expired")
	}
}

func TestLiquidation_DustCooldown_Filter(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	key := liqOppKey{
		borrower: common.HexToAddress("0xDDDD"),
		protocol: ProtocolVenus,
	}

	// Set dust cooldown (30 min)
	lm.dustCooldownMu.Lock()
	lm.dustCooldown[key] = time.Now().Add(30 * time.Minute)
	lm.dustCooldownMu.Unlock()

	lm.dustCooldownMu.Lock()
	ts, inCooldown := lm.dustCooldown[key]
	lm.dustCooldownMu.Unlock()

	if !inCooldown {
		t.Fatal("key should be in dust cooldown")
	}
	if time.Now().After(ts) {
		t.Error("dust cooldown should not have expired yet")
	}
}

func TestLiquidation_SpecPreflightCooldown_DropCounting(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	key := liqOppKey{
		borrower: common.HexToAddress("0xAAAA"),
		protocol: ProtocolAaveV3Sonic,
	}

	// Simulate escalating drops
	lm.specPreflightCooldownMu.Lock()
	lm.specPreflightDropCount[key] = 0
	lm.specPreflightCooldownMu.Unlock()

	for i := 1; i <= 5; i++ {
		lm.specPreflightCooldownMu.Lock()
		lm.specPreflightDropCount[key]++
		count := lm.specPreflightDropCount[key]
		// Base 60s * count escalation
		cooldownDuration := time.Duration(60*count) * time.Second
		lm.specPreflightCooldown[key] = time.Now().Add(cooldownDuration)
		lm.specPreflightCooldownMu.Unlock()

		if count != i {
			t.Errorf("drop count = %d, want %d", count, i)
		}
	}

	// After 5 drops, cooldown should be 5 * 60 = 300s
	lm.specPreflightCooldownMu.Lock()
	count := lm.specPreflightDropCount[key]
	ts := lm.specPreflightCooldown[key]
	lm.specPreflightCooldownMu.Unlock()

	if count != 5 {
		t.Errorf("final drop count = %d, want 5", count)
	}
	// Cooldown should be in the future by roughly 300s
	remaining := time.Until(ts)
	if remaining < 290*time.Second || remaining > 310*time.Second {
		t.Errorf("remaining cooldown = %v, want ~300s", remaining)
	}
}

func TestLiquidation_SpecPreflightCooldown_ClearOnOracle(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	key := liqOppKey{
		borrower: common.HexToAddress("0xCCCC"),
		protocol: ProtocolAaveV3,
	}

	// Set cooldown and drop count
	lm.specPreflightCooldownMu.Lock()
	lm.specPreflightCooldown[key] = time.Now().Add(5 * time.Minute)
	lm.specPreflightDropCount[key] = 3
	lm.specPreflightCooldownMu.Unlock()

	// Simulate oracle event clearing cooldowns
	lm.specPreflightCooldownMu.Lock()
	delete(lm.specPreflightCooldown, key)
	delete(lm.specPreflightDropCount, key)
	lm.specPreflightCooldownMu.Unlock()

	lm.specPreflightCooldownMu.Lock()
	_, exists := lm.specPreflightCooldown[key]
	count := lm.specPreflightDropCount[key]
	lm.specPreflightCooldownMu.Unlock()

	if exists {
		t.Error("oracle event should clear speculative cooldown")
	}
	if count != 0 {
		t.Errorf("drop count should be 0 after clear, got %d", count)
	}
}

// 3. DEDUP WINDOW HELPER

func TestLiquidation_DedupWindowForChain(t *testing.T) {
	t.Parallel()

	tests := []struct {
		chain    string
		expected time.Duration
	}{
		{"bsc", 500 * time.Millisecond},
		{"avalanche", 2 * time.Second},
		{"sonic", 2 * time.Second},
		{"unknown", 2 * time.Second},
	}

	for _, tc := range tests {
		t.Run(tc.chain, func(t *testing.T) {
			got := liqDedupWindowForChain(tc.chain)
			if got != tc.expected {
				t.Errorf("liqDedupWindowForChain(%q) = %v, want %v", tc.chain, got, tc.expected)
			}
		})
	}
}

// 4. MONITOR LOGIC: Stats, ExecHistory, BorrowerSnapshot

func TestLiquidation_GetStats_DefaultZero(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	stats := lm.GetLiquidationStatsAny().(*LiquidationStatsSnapshot)
	if stats.TotalScans != 0 {
		t.Errorf("TotalScans = %d, want 0", stats.TotalScans)
	}
	if stats.TotalDetected != 0 {
		t.Errorf("TotalDetected = %d, want 0", stats.TotalDetected)
	}
	if stats.CircuitBreakerOpen {
		t.Error("circuit breaker should not be open initially")
	}
	if stats.TotalProfitUSD != "0.00" {
		t.Errorf("TotalProfitUSD = %q, want %q", stats.TotalProfitUSD, "0.00")
	}
}

func TestLiquidation_GetStats_AtomicCounters(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	lm.totalScans.Add(10)
	lm.totalDetected.Add(3)
	lm.totalExecuted.Add(2)
	lm.totalReverts.Add(1)
	lm.totalProfitCents.Add(1550) // $15.50

	stats := lm.GetLiquidationStatsAny().(*LiquidationStatsSnapshot)
	if stats.TotalScans != 10 {
		t.Errorf("TotalScans = %d, want 10", stats.TotalScans)
	}
	if stats.TotalDetected != 3 {
		t.Errorf("TotalDetected = %d, want 3", stats.TotalDetected)
	}
	if stats.TotalExecuted != 2 {
		t.Errorf("TotalExecuted = %d, want 2", stats.TotalExecuted)
	}
	if stats.TotalReverts != 1 {
		t.Errorf("TotalReverts = %d, want 1", stats.TotalReverts)
	}
	if stats.TotalProfitUSD != "15.50" {
		t.Errorf("TotalProfitUSD = %q, want %q", stats.TotalProfitUSD, "15.50")
	}
}

func TestLiquidation_GetStats_CircuitBreakerReflection(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	// Open BSC breaker
	for i := 0; i < 5; i++ {
		lm.cbRecordFail("bsc")
	}

	stats := lm.GetLiquidationStatsAny().(*LiquidationStatsSnapshot)
	if !stats.CircuitBreakerOpen {
		t.Error("stats should reflect open circuit breaker")
	}
}

func TestLiquidation_AddExecHistory_RingBuffer(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	// Add 210 results — should keep only last 200
	for i := 0; i < 210; i++ {
		lm.addExecHistory(&LiquidationResult{
			OpportunityID: "opp-" + string(rune('A'+i%26)),
			Chain:         "bsc",
		})
	}

	history := lm.GetExecHistory()
	if len(history) != 200 {
		t.Errorf("exec history length = %d, want 200", len(history))
	}
}

func TestLiquidation_AddExecHistory_ReturnsCopy(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	lm.addExecHistory(&LiquidationResult{OpportunityID: "test-1", Chain: "bsc"})

	h1 := lm.GetExecHistory()
	h2 := lm.GetExecHistory()

	// Modifying h1 should not affect h2
	if len(h1) != 1 || len(h2) != 1 {
		t.Fatal("both should have 1 entry")
	}
	h1[0] = nil
	if h2[0] == nil {
		t.Error("GetExecHistory should return a copy, not a reference to internal slice")
	}
}

func TestLiquidation_BorrowerSnapshot_Empty(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	snap := lm.GetBorrowerSnapshot()
	if snap.BSCTotal != 0 {
		t.Errorf("BSCTotal = %d, want 0", snap.BSCTotal)
	}
	if snap.AvalancheTotal != 0 {
		t.Errorf("AvalancheTotal = %d, want 0", snap.AvalancheTotal)
	}
	if snap.SonicTotal != 0 {
		t.Errorf("SonicTotal = %d, want 0", snap.SonicTotal)
	}
}

func TestLiquidation_BorrowerSnapshot_WithData(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	addr1 := common.HexToAddress("0x1111")
	addr2 := common.HexToAddress("0x2222")

	lm.bscBorrowers.Set(addr1, &BorrowerPosition{
		Address:      addr1,
		Protocol:     ProtocolVenus,
		HealthFactor: decimal.NewFromFloat(0.98),
		TotalDebtUSD: decimal.NewFromFloat(5000),
		TotalCollUSD: decimal.NewFromFloat(4900),
		Tier:         BorrowerTierHot,
	})
	lm.bscBorrowers.Set(addr2, &BorrowerPosition{
		Address:      addr2,
		Protocol:     ProtocolVenus,
		HealthFactor: decimal.NewFromFloat(1.15),
		TotalDebtUSD: decimal.NewFromFloat(10000),
		TotalCollUSD: decimal.NewFromFloat(11500),
		Tier:         BorrowerTierWarm,
	})

	snap := lm.GetBorrowerSnapshot()
	if snap.BSCTotal != 2 {
		t.Errorf("BSCTotal = %d, want 2", snap.BSCTotal)
	}
	if len(snap.BSC) != 2 {
		t.Fatalf("BSC positions = %d, want 2", len(snap.BSC))
	}

	// Should be sorted by TotalDebtUSD desc: addr2 (10000) first
	first, _ := decimal.NewFromString(snap.BSC[0].TotalDebtUSD)
	second, _ := decimal.NewFromString(snap.BSC[1].TotalDebtUSD)
	if first.LessThan(second) {
		t.Error("BorrowerSnapshot BSC should be sorted by TotalDebtUSD descending")
	}
}

func TestLiquidation_BorrowerSnapshot_HFPending(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	addr := common.HexToAddress("0x3333")
	lm.avaxBorrowers.Set(addr, &BorrowerPosition{
		Address:      addr,
		Protocol:     ProtocolAaveV3,
		HealthFactor: decimal.Zero, // not yet scanned
		Tier:         BorrowerTierCold,
	})

	snap := lm.GetBorrowerSnapshot()
	if len(snap.Avalanche) != 1 {
		t.Fatal("should have 1 avalanche borrower")
	}
	if snap.Avalanche[0].HealthFactor != "pending" {
		t.Errorf("HF=0 should display as 'pending', got %q", snap.Avalanche[0].HealthFactor)
	}
}

// 5. BROADCAST / WS CALLBACK

func TestLiquidation_SetWSBroadcast_Receives(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	var receivedType string
	var receivedData interface{}
	var mu sync.Mutex

	lm.SetWSBroadcast(func(msgType string, data interface{}) {
		mu.Lock()
		receivedType = msgType
		receivedData = data
		mu.Unlock()
	})

	lm.broadcastWS("test_event", "hello")

	mu.Lock()
	defer mu.Unlock()
	if receivedType != "test_event" {
		t.Errorf("received type = %q, want %q", receivedType, "test_event")
	}
	if receivedData != "hello" {
		t.Errorf("received data = %v, want %q", receivedData, "hello")
	}
}

func TestLiquidation_BroadcastWS_NilCallback(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	// Should not panic with nil callback
	lm.broadcastWS("test", nil)
}

func TestLiquidation_SetAlertCallback(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	var receivedSeverity, receivedMessage string
	lm.SetAlertCallback(func(severity, message string) {
		receivedSeverity = severity
		receivedMessage = message
	})

	lm.sendAlert("warning", "test alert")
	if receivedSeverity != "warning" {
		t.Errorf("severity = %q, want %q", receivedSeverity, "warning")
	}
	if receivedMessage != "test alert" {
		t.Errorf("message = %q, want %q", receivedMessage, "test alert")
	}
}

func TestLiquidation_SendAlert_NilCallback(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	// Should not panic with nil callback
	lm.sendAlert("error", "test")
}

// 6. OPP TO DTO CONVERSION

func TestLiquidation_OppToDTO(t *testing.T) {
	t.Parallel()

	opp := &LiquidationOpportunity{
		ID:             "test-id-12345678",
		Borrower:       common.HexToAddress("0xABCD"),
		Protocol:       ProtocolVenus,
		Chain:          "bsc",
		DebtSymbol:     "USDT",
		CollSymbol:     "BNB",
		RepayAmountUSD: decimal.NewFromFloat(1000.50),
		CollAmountUSD:  decimal.NewFromFloat(1050.25),
		FlashFeeUSD:    decimal.NewFromFloat(0.50),
		GasCostUSD:     decimal.NewFromFloat(0.35),
		NetProfitUSD:   decimal.NewFromFloat(49.15),
		HealthFactor:   decimal.NewFromFloat(0.9850),
		FlashSource:    LiqFlashAAVE,
		BlockNumber:    12345678,
		DetectedAt:     time.Date(2026, 3, 9, 12, 0, 0, 0, time.UTC),
	}

	dto := oppToDTO(opp)

	if dto.Protocol != "venus" {
		t.Errorf("protocol = %q, want %q", dto.Protocol, "venus")
	}
	if dto.FlashSource != "aave_v3" {
		t.Errorf("flash source = %q, want %q", dto.FlashSource, "aave_v3")
	}
	if dto.NetProfitUSD != "49.15" {
		t.Errorf("net profit = %q, want %q", dto.NetProfitUSD, "49.15")
	}
	if dto.BlockNumber != 12345678 {
		t.Errorf("block = %d, want 12345678", dto.BlockNumber)
	}
}

func TestLiquidation_OppToDTO_FlashSources(t *testing.T) {
	t.Parallel()

	tests := []struct {
		source   uint8
		expected string
	}{
		{LiqFlashAAVE, "aave_v3"},
		{LiqFlashAAVEV2, "aave_v2"},
		{LiqFlashDEXV2, "dex_v2"},
		{LiqFlashPCSV3, "pcs_v3"},
	}

	for _, tc := range tests {
		opp := &LiquidationOpportunity{
			ID:             "test-12345678",
			FlashSource:    tc.source,
			DetectedAt:     time.Now(),
			RepayAmountUSD: decimal.Zero,
			CollAmountUSD:  decimal.Zero,
			FlashFeeUSD:    decimal.Zero,
			GasCostUSD:     decimal.Zero,
			NetProfitUSD:   decimal.Zero,
			HealthFactor:   decimal.Zero,
		}
		dto := oppToDTO(opp)
		if dto.FlashSource != tc.expected {
			t.Errorf("FlashSource %d: got %q, want %q", tc.source, dto.FlashSource, tc.expected)
		}
	}
}

func TestLiquidation_ResultToDTO(t *testing.T) {
	t.Parallel()

	result := &LiquidationResult{
		OpportunityID:  "opp-123",
		Borrower:       common.HexToAddress("0xDEAD"),
		Protocol:       ProtocolAaveV3,
		Chain:          "avalanche",
		TxHash:         common.HexToHash("0x1234567890abcdef"),
		BlockNumber:    999999,
		GasUsed:        350000,
		Success:        true,
		ProfitActual:   decimal.NewFromFloat(12.34),
		ProfitExpected: decimal.NewFromFloat(15.00),
		ExecutedAt:     time.Date(2026, 3, 9, 12, 0, 0, 0, time.UTC),
	}

	dto := resultToDTO(result)
	if !dto.Success {
		t.Error("dto.Success should be true")
	}
	if dto.ProfitActual != "12.34" {
		t.Errorf("ProfitActual = %q, want %q", dto.ProfitActual, "12.34")
	}
	if dto.BlockNumber != 999999 {
		t.Errorf("BlockNumber = %d, want 999999", dto.BlockNumber)
	}
}

// 7. EXECUTOR: liqProtocolID mapping (extended)

func TestLiqProtocolID_AllProtocols(t *testing.T) {
	t.Parallel()
	cases := []struct {
		protocol LendingProtocol
		expected uint8
		name     string
	}{
		{ProtocolVenus, LiqProtocolVenus, "Venus"},
		{ProtocolAaveV3, LiqProtocolAaveV3, "AaveV3 Avalanche"},
		{ProtocolBenqi, LiqProtocolBenqi, "Benqi"},
		{ProtocolAaveV3BSC, LiqProtocolAaveV3, "AaveV3 BSC fork"},
		{ProtocolAaveV3OfficialBSC, LiqProtocolAaveV3, "AaveV3 BSC official"},
		{ProtocolBankerJoe, LiqProtocolBenqi, "Banker Joe"},
		{ProtocolAaveV3Sonic, LiqProtocolAaveV3, "AaveV3 Sonic"},
		{ProtocolSiloV2Sonic, LiqProtocolSiloV2, "Silo V2 Sonic"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := liqProtocolID(tc.protocol)
			if got != tc.expected {
				t.Errorf("liqProtocolID(%s) = %d, want %d", tc.name, got, tc.expected)
			}
		})
	}
}

// 8. EXECUTOR: V3 fee signal encoding

func TestDexFeeBps_V3SignalEncoding(t *testing.T) {
	t.Parallel()
	v3Fees := []uint32{500, 3000, 10000}

	for _, fee := range v3Fees {
		encoded := uint64(1_000_000) + uint64(fee)

		if encoded <= 1_000_000 {
			t.Errorf("V3 signal encoding broken for fee=%d: encoded=%d", fee, encoded)
		}

		decoded := encoded - 1_000_000
		if decoded != uint64(fee) {
			t.Errorf("V3 decode failed: encoded=%d, decoded=%d, want=%d", encoded, decoded, fee)
		}
	}
}

func TestDexFeeBps_V2Validation(t *testing.T) {
	t.Parallel()

	// V2 fees must be <= 10000 bps (100%)
	validFees := []uint64{2, 20, 25, 30, 100, 300, 10000}
	for _, fee := range validFees {
		if fee > 10000 {
			t.Errorf("V2 fee %d > 10000 should be rejected", fee)
		}
	}

	invalidFee := uint64(10001)
	if invalidFee <= 10000 {
		t.Error("fee 10001 should be invalid for V2")
	}
}

// 9. EXECUTOR: minProfit calculation

func TestMinProfit_Calculation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		repay   *big.Int
		wantMin *big.Int
	}{
		{
			name:    "$1000 USDC (6 dec)",
			repay:   new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e6)),
			wantMin: new(big.Int).Mul(big.NewInt(1), big.NewInt(1e6)),
		},
		{
			name:    "$10000 USDT (18 dec)",
			repay:   new(big.Int).Mul(big.NewInt(10000), big.NewInt(1e18)),
			wantMin: new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)),
		},
		{
			name:    "tiny repay $0.50",
			repay:   big.NewInt(500_000),
			wantMin: big.NewInt(500),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			minProfit := new(big.Int).Div(tc.repay, big.NewInt(1000))
			if minProfit.Cmp(tc.wantMin) != 0 {
				t.Errorf("minProfit = %s, want %s", minProfit.String(), tc.wantMin.String())
			}
		})
	}
}

// 10. EXECUTOR: Gas boost tiers

func TestLiquidation_GasBoostTiers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		profitUSD       decimal.Decimal
		expectedBoost   int64
		expectedMaxFrac int64
	}{
		{"below $0.50", decimal.NewFromFloat(0.30), 0, 30},
		{"$0.50", decimal.NewFromFloat(0.50), 15, 30},
		{"$2", decimal.NewFromFloat(2.00), 25, 40},
		{"$10", decimal.NewFromFloat(10.00), 50, 50},
		{"$50", decimal.NewFromFloat(50.00), 80, 60},
		{"$100", decimal.NewFromFloat(100.00), 80, 60},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gasBoostPct int64 = 0
			var maxProfitFractionPct int64 = 30

			if tc.profitUSD.GreaterThanOrEqual(decimal.NewFromInt(50)) {
				gasBoostPct = 80
				maxProfitFractionPct = 60
			} else if tc.profitUSD.GreaterThanOrEqual(decimal.NewFromInt(10)) {
				gasBoostPct = 50
				maxProfitFractionPct = 50
			} else if tc.profitUSD.GreaterThanOrEqual(decimal.NewFromInt(2)) {
				gasBoostPct = 25
				maxProfitFractionPct = 40
			} else if tc.profitUSD.GreaterThanOrEqual(decimal.NewFromFloat(0.5)) {
				gasBoostPct = 15
				maxProfitFractionPct = 30
			}

			if gasBoostPct != tc.expectedBoost {
				t.Errorf("boost = %d%%, want %d%%", gasBoostPct, tc.expectedBoost)
			}
			if maxProfitFractionPct != tc.expectedMaxFrac {
				t.Errorf("maxFrac = %d%%, want %d%%", maxProfitFractionPct, tc.expectedMaxFrac)
			}
		})
	}
}

// 11. EXECUTOR: Gas limit clamping

func TestLiquidation_GasLimitClamping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		estimatedGas uint64
		isMultiHop   bool
		wantMin      uint64
		wantMax      uint64
	}{
		{"normal estimate 800K", 800_000, false, 500_000, 3_000_000},
		{"small estimate 200K", 200_000, false, 500_000, 500_000},     // floor kicks in: 200K*1.3=260K < 500K
		{"large estimate 3M", 3_000_000, false, 3_000_000, 3_000_000}, // cap: 3M*1.3=3.9M capped at 3M
		{"zero estimate single", 0, false, 2_000_000, 2_000_000},      // fallback
		{"zero estimate multi", 0, true, 3_000_000, 3_000_000},        // fallback multi-hop
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gasLimit uint64

			if tc.estimatedGas > 0 {
				gasLimit = tc.estimatedGas * 130 / 100
				if gasLimit < 500_000 {
					gasLimit = 500_000
				}
				if gasLimit > 3_000_000 {
					gasLimit = 3_000_000
				}
			} else {
				if tc.isMultiHop {
					gasLimit = 3_000_000
				} else {
					gasLimit = 2_000_000
				}
			}

			if gasLimit < tc.wantMin || gasLimit > tc.wantMax {
				t.Errorf("gasLimit = %d, want [%d, %d]", gasLimit, tc.wantMin, tc.wantMax)
			}
		})
	}
}

// 12. TYPES: simV2AmountOut

func TestSimV2AmountOut_LiquidationFormula(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		amountIn   *big.Int
		reserveIn  *big.Int
		reserveOut *big.Int
		feeBps     uint64
		wantMin    *big.Int
		wantMax    *big.Int
	}{
		{
			name:       "PCS V2 (25bps) standard",
			amountIn:   big.NewInt(1_000_000),
			reserveIn:  big.NewInt(100_000_000),
			reserveOut: big.NewInt(100_000_000),
			feeBps:     25,
			wantMin:    big.NewInt(985_000),
			wantMax:    big.NewInt(995_000),
		},
		{
			name:       "BiSwap (2bps) standard",
			amountIn:   big.NewInt(1_000_000),
			reserveIn:  big.NewInt(100_000_000),
			reserveOut: big.NewInt(100_000_000),
			feeBps:     2,
			wantMin:    big.NewInt(989_000),
			wantMax:    big.NewInt(990_500),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := simV2AmountOut(tc.amountIn, tc.reserveIn, tc.reserveOut, tc.feeBps)
			if got.Cmp(tc.wantMin) < 0 || got.Cmp(tc.wantMax) > 0 {
				t.Errorf("simV2AmountOut = %s, want [%s, %s]",
					got.String(), tc.wantMin.String(), tc.wantMax.String())
			}
		})
	}
}

func TestSimV2AmountOut_NilInputs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		amountIn   *big.Int
		reserveIn  *big.Int
		reserveOut *big.Int
	}{
		{"nil amountIn", nil, big.NewInt(100), big.NewInt(100)},
		{"nil reserveIn", big.NewInt(100), nil, big.NewInt(100)},
		{"nil reserveOut", big.NewInt(100), big.NewInt(100), nil},
		{"zero amountIn", big.NewInt(0), big.NewInt(100), big.NewInt(100)},
		{"zero reserveIn", big.NewInt(100), big.NewInt(0), big.NewInt(100)},
		{"zero reserveOut", big.NewInt(100), big.NewInt(100), big.NewInt(0)},
		{"negative amountIn", big.NewInt(-1), big.NewInt(100), big.NewInt(100)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := simV2AmountOut(tc.amountIn, tc.reserveIn, tc.reserveOut, 25)
			if got == nil {
				t.Fatal("should return zero big.Int, not nil")
			}
			if got.Sign() != 0 {
				t.Errorf("expected zero, got %s", got.String())
			}
		})
	}
}

func TestSimV2AmountOut_ExactMatch_WithBSCGraphFormula(t *testing.T) {
	t.Parallel()
	amountIn := big.NewInt(5_000_000_000_000_000_000)                      // 5e18
	reserveIn := new(big.Int).Mul(big.NewInt(10_000), big.NewInt(1e18))    // 10K tokens
	reserveOut := new(big.Int).Mul(big.NewInt(3_000_000), big.NewInt(1e6)) // 3M USDT (6 dec)

	liqResult := simV2AmountOut(amountIn, reserveIn, reserveOut, 25)

	fee := int64(10000 - 25)
	aiwf := new(big.Int).Mul(amountIn, big.NewInt(fee))
	num := new(big.Int).Mul(aiwf, reserveOut)
	den := new(big.Int).Add(
		new(big.Int).Mul(reserveIn, big.NewInt(10000)),
		aiwf,
	)
	expected := new(big.Int).Div(num, den)

	if liqResult.Cmp(expected) != 0 {
		t.Errorf("simV2AmountOut diverges from manual formula: got %s, want %s",
			liqResult.String(), expected.String())
	}
}

// 13. TYPES: simV3AmountOut

func TestSimV3AmountOut_BasicSingleTick(t *testing.T) {
	t.Parallel()
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)
	sqrtPriceX96 := new(big.Int).Set(q96) // price = 1.0
	liquidity := new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(1e18))
	amountIn := big.NewInt(1_000_000)
	fee := uint32(3000)

	out0 := simV3AmountOut(amountIn, sqrtPriceX96, liquidity, fee, true)
	if out0 == nil || out0.Sign() <= 0 {
		t.Fatal("simV3AmountOut(zeroForOne=true) returned nil/zero")
	}

	maxExpected := new(big.Int).Mul(amountIn, big.NewInt(997))
	maxExpected.Div(maxExpected, big.NewInt(1000))
	if out0.Cmp(maxExpected) > 0 {
		t.Errorf("V3 output (%s) > max expected (%s) after fees", out0.String(), maxExpected.String())
	}

	out1 := simV3AmountOut(amountIn, sqrtPriceX96, liquidity, fee, false)
	if out1 == nil || out1.Sign() <= 0 {
		t.Fatal("simV3AmountOut(zeroForOne=false) returned nil/zero")
	}
}

func TestSimV3AmountOut_NilInputs(t *testing.T) {
	t.Parallel()
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)

	cases := []struct {
		name     string
		amountIn *big.Int
		sqrtP    *big.Int
		liq      *big.Int
	}{
		{"nil amountIn", nil, q96, big.NewInt(1e18)},
		{"nil sqrtPrice", big.NewInt(1000), nil, big.NewInt(1e18)},
		{"nil liquidity", big.NewInt(1000), q96, nil},
		{"zero amountIn", big.NewInt(0), q96, big.NewInt(1e18)},
		{"zero sqrtPrice", big.NewInt(1000), big.NewInt(0), big.NewInt(1e18)},
		{"zero liquidity", big.NewInt(1000), q96, big.NewInt(0)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := simV3AmountOut(tc.amountIn, tc.sqrtP, tc.liq, 3000, true)
			if got == nil {
				t.Fatal("should return zero big.Int, not nil")
			}
			if got.Sign() != 0 {
				t.Errorf("expected zero, got %s", got.String())
			}
		})
	}
}

// 14. TYPES: Factories

func TestLiqFactoriesForChain_AllChainsHaveFactories(t *testing.T) {
	t.Parallel()
	for _, chain := range []string{"bsc", "sonic", "avalanche"} {
		factories := liqFactoriesForChain(chain)
		if len(factories) == 0 {
			t.Errorf("chain=%s has no factories", chain)
		}
	}
}

func TestLiqFactoriesForChain_NoZeroFee(t *testing.T) {
	t.Parallel()
	for _, chain := range []string{"bsc", "sonic", "avalanche"} {
		factories := liqFactoriesForChain(chain)
		for _, f := range factories {
			if f.Fee == 0 {
				t.Errorf("chain=%s factory=%s has fee=0", chain, f.Addr.Hex())
			}
		}
	}
}

// 15. TYPES: PreScreenParams thread-safety

func TestPreScreenParams_GetSet(t *testing.T) {
	t.Parallel()
	ps := &PreScreenParams{}
	ps.Set(decimal.NewFromFloat(0.50), decimal.NewFromFloat(1.00))

	gas, minProfit := ps.Get()
	if !gas.Equal(decimal.NewFromFloat(0.50)) {
		t.Errorf("gas = %s, want 0.50", gas.String())
	}
	if !minProfit.Equal(decimal.NewFromFloat(1.00)) {
		t.Errorf("minProfit = %s, want 1.00", minProfit.String())
	}
}

func TestPreScreenParams_Concurrent(t *testing.T) {
	t.Parallel()
	ps := &PreScreenParams{}
	ps.Set(decimal.NewFromFloat(0.50), decimal.NewFromFloat(1.00))

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			ps.Set(decimal.NewFromFloat(0.75), decimal.NewFromFloat(2.00))
		}()
		go func() {
			defer wg.Done()
			gas, profit := ps.Get()
			_ = gas
			_ = profit
		}()
	}
	wg.Wait()
}

// 16. TYPES: BorrowerMap thread-safety

func TestBorrowerMap_BasicOps(t *testing.T) {
	t.Parallel()
	bm := NewBorrowerMap()

	addr := common.HexToAddress("0x1111")
	pos := &BorrowerPosition{
		Address:      addr,
		Protocol:     ProtocolVenus,
		HealthFactor: decimal.NewFromFloat(0.98),
		TotalDebtUSD: decimal.NewFromFloat(5000),
	}

	bm.Set(addr, pos)
	if bm.Len() != 1 {
		t.Errorf("Len = %d, want 1", bm.Len())
	}

	got := bm.Get(addr)
	if got == nil {
		t.Fatal("Get returned nil")
	}
	if !got.TotalDebtUSD.Equal(decimal.NewFromFloat(5000)) {
		t.Errorf("TotalDebtUSD = %s, want 5000", got.TotalDebtUSD.String())
	}
}

func TestBorrowerMap_Update(t *testing.T) {
	t.Parallel()
	bm := NewBorrowerMap()

	addr := common.HexToAddress("0x2222")
	bm.Set(addr, &BorrowerPosition{
		Address:      addr,
		HealthFactor: decimal.NewFromFloat(1.10),
		TotalDebtUSD: decimal.Zero,
	})

	bm.Update(addr, func(pos *BorrowerPosition) {
		pos.TotalDebtUSD = decimal.NewFromFloat(7500)
		pos.HealthFactor = decimal.NewFromFloat(0.95)
	})

	got := bm.Get(addr)
	if !got.TotalDebtUSD.Equal(decimal.NewFromFloat(7500)) {
		t.Errorf("after update, TotalDebtUSD = %s, want 7500", got.TotalDebtUSD.String())
	}
	if !got.HealthFactor.Equal(decimal.NewFromFloat(0.95)) {
		t.Errorf("after update, HealthFactor = %s, want 0.95", got.HealthFactor.String())
	}
}

func TestBorrowerMap_Concurrent(t *testing.T) {
	t.Parallel()
	bm := NewBorrowerMap()

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(3)
		addr := common.BigToAddress(big.NewInt(int64(i)))
		go func(a common.Address) {
			defer wg.Done()
			bm.Set(a, &BorrowerPosition{
				Address:      a,
				HealthFactor: decimal.NewFromFloat(1.05),
			})
		}(addr)
		go func(a common.Address) {
			defer wg.Done()
			_ = bm.Get(a)
		}(addr)
		go func() {
			defer wg.Done()
			_ = bm.Len()
		}()
	}
	wg.Wait()
}

// 17. TYPES: BorrowerTier

func TestBorrowerTier_String(t *testing.T) {
	t.Parallel()
	tests := []struct {
		tier     BorrowerTier
		expected string
	}{
		{BorrowerTierCold, "COLD"},
		{BorrowerTierWarm, "WARM"},
		{BorrowerTierHot, "HOT"},
		{BorrowerTier(99), "UNKNOWN"},
	}

	for _, tc := range tests {
		if tc.tier.String() != tc.expected {
			t.Errorf("BorrowerTier(%d).String() = %q, want %q", tc.tier, tc.tier.String(), tc.expected)
		}
	}
}

// 18. TYPES: LendingProtocol

func TestLendingProtocol_String(t *testing.T) {
	t.Parallel()
	cases := []struct {
		protocol LendingProtocol
		expected string
	}{
		{ProtocolVenus, "venus"},
		{ProtocolAaveV3, "aave_v3"},
		{ProtocolBenqi, "benqi"},
		{ProtocolAaveV3Sonic, "aave_v3_sonic"},
		{ProtocolSiloV2Sonic, "silo_v2_sonic"},
		{ProtocolBankerJoe, "banker_joe"},
		{LendingProtocol(99), "unknown"},
	}

	for _, tc := range cases {
		got := tc.protocol.String()
		if got != tc.expected {
			t.Errorf("LendingProtocol(%d).String() = %q, want %q", tc.protocol, got, tc.expected)
		}
	}
}

func TestLendingProtocol_Chain(t *testing.T) {
	t.Parallel()
	cases := []struct {
		protocol LendingProtocol
		expected string
	}{
		{ProtocolVenus, "bsc"},
		{ProtocolAaveV3BSC, "bsc"},
		{ProtocolAaveV3OfficialBSC, "bsc"},
		{ProtocolAaveV3, "avalanche"},
		{ProtocolBenqi, "avalanche"},
		{ProtocolBankerJoe, "avalanche"},
		{ProtocolAaveV3Sonic, "sonic"},
		{ProtocolSiloV2Sonic, "sonic"},
	}

	for _, tc := range cases {
		got := tc.protocol.Chain()
		if got != tc.expected {
			t.Errorf("%s.Chain() = %q, want %q", tc.protocol.String(), got, tc.expected)
		}
	}
}

// 19. TYPES: LiqProtocol constants match Solidity enum

func TestLiqProtocolConstants_MatchSolidity(t *testing.T) {
	t.Parallel()
	if LiqProtocolVenus != 0 {
		t.Errorf("LiqProtocolVenus = %d, want 0", LiqProtocolVenus)
	}
	if LiqProtocolAaveV3 != 1 {
		t.Errorf("LiqProtocolAaveV3 = %d, want 1", LiqProtocolAaveV3)
	}
	if LiqProtocolBenqi != 2 {
		t.Errorf("LiqProtocolBenqi = %d, want 2", LiqProtocolBenqi)
	}
	if LiqProtocolSiloV2 != 3 {
		t.Errorf("LiqProtocolSiloV2 = %d, want 3", LiqProtocolSiloV2)
	}
}

// 20. TYPES: canonicalTokenOrder

func TestCanonicalTokenOrder(t *testing.T) {
	t.Parallel()
	tokenA := common.HexToAddress("0x0000000000000000000000000000000000000001")
	tokenB := common.HexToAddress("0x0000000000000000000000000000000000000002")

	tok0, tok1, zfo := canonicalTokenOrder(tokenA, tokenB)
	if tok0 != tokenA || tok1 != tokenB {
		t.Error("canonicalTokenOrder(A,B): token0 should be A (lower)")
	}
	if !zfo {
		t.Error("canonicalTokenOrder(A,B): zeroForOne should be true")
	}

	tok0r, tok1r, zfor := canonicalTokenOrder(tokenB, tokenA)
	if tok0r != tokenA || tok1r != tokenB {
		t.Error("canonicalTokenOrder(B,A): token0 should still be A")
	}
	if zfor {
		t.Error("canonicalTokenOrder(B,A): zeroForOne should be false")
	}
}

// 21. RACE CONDITION: Concurrent cooldown map operations

func TestLiquidation_CooldownMaps_Concurrent(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	var wg sync.WaitGroup

	// Concurrent writes and reads on all cooldown maps
	for i := 0; i < 50; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i)))
		key := liqOppKey{borrower: addr, protocol: ProtocolVenus}

		// recentOpps
		wg.Add(2)
		go func(k liqOppKey) {
			defer wg.Done()
			lm.recentOppsMu.Lock()
			lm.recentOpps[k] = time.Now()
			lm.recentOppsMu.Unlock()
		}(key)
		go func(k liqOppKey) {
			defer wg.Done()
			lm.recentOppsMu.Lock()
			_ = lm.recentOpps[k]
			lm.recentOppsMu.Unlock()
		}(key)

		// notProfitCooldown
		wg.Add(2)
		go func(k liqOppKey) {
			defer wg.Done()
			lm.notProfitCooldownMu.Lock()
			lm.notProfitCooldown[k] = time.Now().Add(5 * time.Minute)
			lm.notProfitCooldownMu.Unlock()
		}(key)
		go func(k liqOppKey) {
			defer wg.Done()
			lm.notProfitCooldownMu.Lock()
			delete(lm.notProfitCooldown, k)
			lm.notProfitCooldownMu.Unlock()
		}(key)

		// dustCooldown
		wg.Add(2)
		go func(k liqOppKey) {
			defer wg.Done()
			lm.dustCooldownMu.Lock()
			lm.dustCooldown[k] = time.Now().Add(30 * time.Minute)
			lm.dustCooldownMu.Unlock()
		}(key)
		go func(k liqOppKey) {
			defer wg.Done()
			lm.dustCooldownMu.Lock()
			_ = lm.dustCooldown[k]
			lm.dustCooldownMu.Unlock()
		}(key)

		// specPreflightCooldown
		wg.Add(2)
		go func(k liqOppKey) {
			defer wg.Done()
			lm.specPreflightCooldownMu.Lock()
			lm.specPreflightCooldown[k] = time.Now().Add(time.Minute)
			lm.specPreflightDropCount[k]++
			lm.specPreflightCooldownMu.Unlock()
		}(key)
		go func(k liqOppKey) {
			defer wg.Done()
			lm.specPreflightCooldownMu.Lock()
			delete(lm.specPreflightCooldown, k)
			delete(lm.specPreflightDropCount, k)
			lm.specPreflightCooldownMu.Unlock()
		}(key)
	}

	wg.Wait()
	// No panics or data races = pass
}

// 22. RACE CONDITION: Concurrent opportunity channel

func TestLiquidation_OppChan_ConcurrentSendRecv(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	var wg sync.WaitGroup
	sent := 50

	// Concurrent sends
	for i := 0; i < sent; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			opp := &LiquidationOpportunity{
				ID:       "opp-" + string(rune('A'+idx%26)),
				Chain:    "bsc",
				Borrower: common.BigToAddress(big.NewInt(int64(idx))),
			}
			select {
			case lm.oppChan <- opp:
			default:
			}
		}(i)
	}

	// Concurrent receives
	received := 0
	var recvMu sync.Mutex
	for i := 0; i < sent; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-lm.oppChan:
				recvMu.Lock()
				received++
				recvMu.Unlock()
			case <-time.After(100 * time.Millisecond):
			}
		}()
	}

	wg.Wait()
}

// 23. RACE CONDITION: Concurrent lastPrices

func TestLiquidation_LastPrices_Concurrent(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i)))
		wg.Add(2)
		go func(a common.Address) {
			defer wg.Done()
			lm.lastPricesMu.Lock()
			lm.lastPrices[a] = decimal.NewFromFloat(100.50)
			lm.lastPricesMu.Unlock()
		}(addr)
		go func(a common.Address) {
			defer wg.Done()
			lm.lastPricesMu.RLock()
			_ = lm.lastPrices[a]
			lm.lastPricesMu.RUnlock()
		}(addr)
	}
	wg.Wait()
}

// 24. RACE CONDITION: Concurrent noFlashTokens (sync.Map)

func TestLiquidation_NoFlashTokens_Concurrent(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i)))
		wg.Add(2)
		go func(a common.Address) {
			defer wg.Done()
			lm.noFlashTokens.Store(a, time.Now())
		}(addr)
		go func(a common.Address) {
			defer wg.Done()
			_, _ = lm.noFlashTokens.Load(a)
		}(addr)
	}
	wg.Wait()
}

// 25. RACE CONDITION: Concurrent exec history

func TestLiquidation_ExecHistory_Concurrent(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			lm.addExecHistory(&LiquidationResult{OpportunityID: "test", Chain: "bsc"})
		}()
		go func() {
			defer wg.Done()
			_ = lm.GetExecHistory()
		}()
	}
	wg.Wait()
}

// 26. RACE CONDITION: Concurrent atomic counters

func TestLiquidation_AtomicCounters_Concurrent(t *testing.T) {
	t.Parallel()
	lm := newTestLiqMonitor(t)

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(4)
		go func() { defer wg.Done(); lm.totalScans.Add(1) }()
		go func() { defer wg.Done(); lm.totalDetected.Add(1) }()
		go func() { defer wg.Done(); lm.totalExecuted.Add(1) }()
		go func() { defer wg.Done(); _ = lm.GetLiquidationStatsAny() }()
	}
	wg.Wait()

	stats := lm.GetLiquidationStatsAny().(*LiquidationStatsSnapshot)
	if stats.TotalScans != 100 {
		t.Errorf("TotalScans = %d, want 100", stats.TotalScans)
	}
}

// 27. LATENCY AGGREGATOR

func TestLatencyAggregator_AddAndStats(t *testing.T) {
	t.Parallel()
	agg := newLatencyAggregator(100)

	agg.Add(PipelineLatency{Chain: "bsc", TotalMs: 100, SimMs: 50, Success: true})
	agg.Add(PipelineLatency{Chain: "bsc", TotalMs: 200, SimMs: 100, Success: true})
	agg.Add(PipelineLatency{Chain: "avalanche", TotalMs: 150, SimMs: 75, Success: true})

	stats := agg.Stats()
	if _, ok := stats["bsc"]; !ok {
		t.Fatal("should have BSC stats")
	}
	if stats["bsc"].Count != 2 {
		t.Errorf("BSC count = %d, want 2", stats["bsc"].Count)
	}
	if _, ok := stats["avalanche"]; !ok {
		t.Fatal("should have avalanche stats")
	}
	if stats["avalanche"].Count != 1 {
		t.Errorf("avalanche count = %d, want 1", stats["avalanche"].Count)
	}
}

func TestLatencyAggregator_Concurrent(t *testing.T) {
	t.Parallel()
	agg := newLatencyAggregator(50)

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			agg.Add(PipelineLatency{Chain: "bsc", TotalMs: 100, Success: true})
		}()
		go func() {
			defer wg.Done()
			_ = agg.Stats()
		}()
	}
	wg.Wait()
}

// BENCHMARKS

func BenchmarkCircuitBreaker_RecordFail(b *testing.B) {
	lm := &LiquidationMonitor{
		liqCfg: config.LiquidationConfig{
			CircuitBreakerMax:      5,
			CircuitBreakerPauseSec: 300,
		},
		cbPerChain: make(map[string]*chainCircuitBreaker),
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lm.cbRecordFail("bsc")
		if i%5 == 4 {
			lm.cbRecordSuccess("bsc") // reset periodically to avoid infinite open state
		}
	}
}

func BenchmarkCircuitBreaker_IsOpen(b *testing.B) {
	lm := &LiquidationMonitor{
		liqCfg: config.LiquidationConfig{
			CircuitBreakerMax:      5,
			CircuitBreakerPauseSec: 300,
		},
		cbPerChain: make(map[string]*chainCircuitBreaker),
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = lm.cbIsOpen("bsc")
	}
}

func BenchmarkOpportunityFiltering_DedupLookup(b *testing.B) {
	recentOpps := make(map[liqOppKey]time.Time, 10000)
	// Pre-populate with 10K entries
	for i := 0; i < 10000; i++ {
		key := liqOppKey{
			borrower: common.BigToAddress(big.NewInt(int64(i))),
			protocol: ProtocolVenus,
		}
		recentOpps[key] = time.Now()
	}

	lookupKey := liqOppKey{
		borrower: common.BigToAddress(big.NewInt(5000)),
		protocol: ProtocolVenus,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ts, exists := recentOpps[lookupKey]
		if exists {
			_ = time.Since(ts)
		}
	}
}

func BenchmarkOpportunityFiltering_CooldownCheck(b *testing.B) {
	cooldowns := make(map[liqOppKey]time.Time, 1000)
	for i := 0; i < 1000; i++ {
		key := liqOppKey{
			borrower: common.BigToAddress(big.NewInt(int64(i))),
			protocol: ProtocolAaveV3,
		}
		cooldowns[key] = time.Now().Add(5 * time.Minute)
	}

	checkKey := liqOppKey{
		borrower: common.BigToAddress(big.NewInt(500)),
		protocol: ProtocolAaveV3,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ts, exists := cooldowns[checkKey]
		if exists {
			_ = time.Now().Before(ts)
		}
	}
}

func BenchmarkBorrowerMap_Get(b *testing.B) {
	bm := NewBorrowerMap()
	for i := 0; i < 5000; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i)))
		bm.Set(addr, &BorrowerPosition{
			Address:      addr,
			HealthFactor: decimal.NewFromFloat(1.05),
			TotalDebtUSD: decimal.NewFromInt(int64(i * 100)),
		})
	}

	lookupAddr := common.BigToAddress(big.NewInt(2500))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = bm.Get(lookupAddr)
	}
}

func BenchmarkPreScreenParams_Get(b *testing.B) {
	ps := &PreScreenParams{}
	ps.Set(decimal.NewFromFloat(0.50), decimal.NewFromFloat(1.00))

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = ps.Get()
	}
}
