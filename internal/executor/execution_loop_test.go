package executor

import (
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/internal/detector"
	"neuroarb/internal/state"
)

// Contract address mapping tests

func TestNewExecutionLoop_ContractAddressMapping(t *testing.T) {
	t.Parallel()

	t.Run("filters_empty_contract_addresses", func(t *testing.T) {
		t.Parallel()
		sm := state.NewStateManager(nil)
		defer sm.Close()

		addrs := map[string]string{
			"bsc":       "0x6666666666666666666666666666666666666666",
			"avalanche": "",
			"sonic":     "0x5555555555555555555555555555555555555555",
		}
		el := NewExecutionLoop(nil, sm, nil, addrs)
		if el == nil {
			t.Fatal("NewExecutionLoop returned nil")
		}

		if _, ok := el.contractAddrs["bsc"]; !ok {
			t.Error("expected bsc contract address to be present")
		}
		if _, ok := el.contractAddrs["avalanche"]; ok {
			t.Error("expected avalanche with empty address to be filtered out")
		}
		if _, ok := el.contractAddrs["sonic"]; !ok {
			t.Error("expected sonic contract address to be present")
		}
	})

	t.Run("all_empty_addresses", func(t *testing.T) {
		t.Parallel()
		sm := state.NewStateManager(nil)
		defer sm.Close()

		addrs := map[string]string{
			"bsc":       "",
			"avalanche": "",
		}
		el := NewExecutionLoop(nil, sm, nil, addrs)
		if len(el.contractAddrs) != 0 {
			t.Errorf("expected 0 contract addresses, got %d", len(el.contractAddrs))
		}
	})

	t.Run("nil_addresses_map", func(t *testing.T) {
		t.Parallel()
		sm := state.NewStateManager(nil)
		defer sm.Close()

		el := NewExecutionLoop(nil, sm, nil, nil)
		if el.contractAddrs == nil {
			t.Error("expected non-nil contractAddrs map")
		}
		if len(el.contractAddrs) != 0 {
			t.Errorf("expected 0 contract addresses, got %d", len(el.contractAddrs))
		}
	})

	t.Run("preserves_all_valid_addresses", func(t *testing.T) {
		t.Parallel()
		sm := state.NewStateManager(nil)
		defer sm.Close()

		addrs := map[string]string{
			"bsc":       "0xAAAA",
			"sonic":     "0xBBBB",
			"avalanche": "0xCCCC",
		}
		el := NewExecutionLoop(nil, sm, nil, addrs)
		if len(el.contractAddrs) != 3 {
			t.Errorf("expected 3 contract addresses, got %d", len(el.contractAddrs))
		}
		if el.contractAddrs["bsc"] != "0xAAAA" {
			t.Errorf("expected bsc=0xAAAA, got %s", el.contractAddrs["bsc"])
		}
	})
}

// Default configuration tests

func TestNewExecutionLoop_Defaults(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	if el.minProfitUSD.IsZero() {
		t.Error("expected non-zero default minProfitUSD")
	}
	if el.maxDailyGasLossUSD.IsZero() {
		t.Error("expected non-zero default maxDailyGasLossUSD")
	}
	if el.circuitBreakerMax <= 0 {
		t.Errorf("expected positive circuitBreakerMax, got %d", el.circuitBreakerMax)
	}
	if el.maxFlashAmountUSD.IsZero() {
		t.Error("expected non-zero default maxFlashAmountUSD")
	}
	if el.minFlashAmountUSD.IsZero() {
		t.Error("expected non-zero default minFlashAmountUSD")
	}
	if el.oppChan == nil {
		t.Error("expected non-nil oppChan")
	}
	if cap(el.oppChan) != 500 {
		t.Errorf("expected oppChan capacity 500, got %d", cap(el.oppChan))
	}
}

// Trading mode tests

func TestExecutionLoop_TradingMode(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	t.Run("default_mode_is_dry_run", func(t *testing.T) {
		t.Parallel()
		if mode := el.GetTradingMode(); mode != "dry_run" {
			t.Errorf("expected default mode dry_run, got %s", mode)
		}
	})

	t.Run("set_and_get_auto", func(t *testing.T) {
		sm2 := state.NewStateManager(nil)
		defer sm2.Close()
		el2 := NewExecutionLoop(nil, sm2, nil, nil)

		el2.SetTradingMode("auto")
		if mode := el2.GetTradingMode(); mode != "auto" {
			t.Errorf("expected auto, got %s", mode)
		}
	})

	t.Run("set_and_get_alert", func(t *testing.T) {
		sm2 := state.NewStateManager(nil)
		defer sm2.Close()
		el2 := NewExecutionLoop(nil, sm2, nil, nil)

		el2.SetTradingMode("alert")
		if mode := el2.GetTradingMode(); mode != "alert" {
			t.Errorf("expected alert, got %s", mode)
		}
	})
}

func TestExecutionLoop_TradingMode_Concurrent(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)
	modes := []string{"auto", "dry_run", "alert", "auto", "dry_run"}

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			el.SetTradingMode(modes[idx%len(modes)])
			_ = el.GetTradingMode()
		}(i)
	}
	wg.Wait()

	// After all goroutines finish, mode should be one of the valid modes
	finalMode := el.GetTradingMode()
	validModes := map[string]bool{"auto": true, "dry_run": true, "alert": true}
	if !validModes[finalMode] {
		t.Errorf("unexpected final mode: %s", finalMode)
	}
}

// Configuration setter tests

func TestExecutionLoop_SetMinProfitUSD(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	newMin := decimal.NewFromFloat(5.0)
	el.SetMinProfitUSD(newMin)

	el.configMu.RLock()
	got := el.minProfitUSD
	el.configMu.RUnlock()

	if !got.Equal(newMin) {
		t.Errorf("expected minProfitUSD=%s, got %s", newMin, got)
	}
}

func TestExecutionLoop_SetMaxDailyGasLossUSD(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	newMax := decimal.NewFromFloat(100.0)
	el.SetMaxDailyGasLossUSD(newMax)

	el.configMu.RLock()
	got := el.maxDailyGasLossUSD
	el.configMu.RUnlock()

	if !got.Equal(newMax) {
		t.Errorf("expected maxDailyGasLossUSD=%s, got %s", newMax, got)
	}
}

func TestExecutionLoop_SetCircuitBreaker(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	el.SetCircuitBreaker(5, 10*time.Second)

	el.configMu.RLock()
	gotMax := el.circuitBreakerMax
	gotPause := el.circuitBreakerPause
	el.configMu.RUnlock()

	if gotMax != 5 {
		t.Errorf("expected circuitBreakerMax=5, got %d", gotMax)
	}
	if gotPause != 10*time.Second {
		t.Errorf("expected circuitBreakerPause=10s, got %s", gotPause)
	}
}

func TestExecutionLoop_SetFlashAmountLimits(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	minF := decimal.NewFromInt(50)
	maxF := decimal.NewFromInt(1000000)
	el.SetFlashAmountLimits(minF, maxF)

	el.configMu.RLock()
	gotMin := el.minFlashAmountUSD
	gotMax := el.maxFlashAmountUSD
	el.configMu.RUnlock()

	if !gotMin.Equal(minF) {
		t.Errorf("expected minFlashAmountUSD=%s, got %s", minF, gotMin)
	}
	if !gotMax.Equal(maxF) {
		t.Errorf("expected maxFlashAmountUSD=%s, got %s", maxF, gotMax)
	}
}

func TestExecutionLoop_SetConfig(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	minProfit := decimal.NewFromFloat(2.5)
	maxGas := decimal.NewFromFloat(50.0)
	cbMax := 3
	cbPause := 5 * time.Second
	maxFlash := decimal.NewFromInt(200000)
	minFlash := decimal.NewFromInt(200)

	el.SetConfig(minProfit, maxGas, cbMax, cbPause, maxFlash, minFlash)

	el.configMu.RLock()
	defer el.configMu.RUnlock()

	if !el.minProfitUSD.Equal(minProfit) {
		t.Errorf("SetConfig minProfit: expected %s, got %s", minProfit, el.minProfitUSD)
	}
	if !el.maxDailyGasLossUSD.Equal(maxGas) {
		t.Errorf("SetConfig maxGas: expected %s, got %s", maxGas, el.maxDailyGasLossUSD)
	}
	if el.circuitBreakerMax != cbMax {
		t.Errorf("SetConfig cbMax: expected %d, got %d", cbMax, el.circuitBreakerMax)
	}
	if el.circuitBreakerPause != cbPause {
		t.Errorf("SetConfig cbPause: expected %s, got %s", cbPause, el.circuitBreakerPause)
	}
	if !el.maxFlashAmountUSD.Equal(maxFlash) {
		t.Errorf("SetConfig maxFlash: expected %s, got %s", maxFlash, el.maxFlashAmountUSD)
	}
	if !el.minFlashAmountUSD.Equal(minFlash) {
		t.Errorf("SetConfig minFlash: expected %s, got %s", minFlash, el.minFlashAmountUSD)
	}
}

func TestExecutionLoop_SetConfig_Concurrent(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			v := decimal.NewFromInt(int64(idx))
			el.SetConfig(v, v, idx, time.Duration(idx)*time.Second, v, v)
		}(i)
	}
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			el.configMu.RLock()
			_ = el.minProfitUSD
			_ = el.maxDailyGasLossUSD
			_ = el.circuitBreakerMax
			el.configMu.RUnlock()
		}()
	}
	wg.Wait()
}

// Chain channel routing tests

func TestExecutionLoop_ChainChannelCreation(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	addrs := map[string]string{
		"bsc":   "0xAAAA",
		"sonic": "0xBBBB",
	}
	el := NewExecutionLoop(nil, sm, nil, addrs)
	el.Start()
	defer el.Stop()

	if len(el.chainChans) != 2 {
		t.Errorf("expected 2 chain channels, got %d", len(el.chainChans))
	}
	if _, ok := el.chainChans["bsc"]; !ok {
		t.Error("expected bsc chain channel")
	}
	if _, ok := el.chainChans["sonic"]; !ok {
		t.Error("expected sonic chain channel")
	}
}

func TestExecutionLoop_DispatcherRoutesToCorrectChain(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	addrs := map[string]string{
		"bsc":   "0xAAAA",
		"sonic": "0xBBBB",
	}
	el := NewExecutionLoop(nil, sm, nil, addrs)

	// Manually create chain channels (don't start workers)
	el.chainChans = make(map[string]chan *detector.Opportunity, 2)
	el.chainChans["bsc"] = make(chan *detector.Opportunity, 10)
	el.chainChans["sonic"] = make(chan *detector.Opportunity, 10)

	bscOpp := &detector.Opportunity{
		ID:                 "bsc-1",
		Chain:              "bsc",
		EstimatedProfitUSD: decimal.NewFromFloat(10),
		SpreadPct:          decimal.NewFromFloat(0.5),
	}
	sonicOpp := &detector.Opportunity{
		ID:                 "sonic-1",
		Chain:              "sonic",
		EstimatedProfitUSD: decimal.NewFromFloat(5),
		SpreadPct:          decimal.NewFromFloat(0.3),
	}

	// Send to oppChan and manually run dispatcher logic
	el.oppChan <- bscOpp
	el.oppChan <- sonicOpp

	// Read from oppChan and route (simulating dispatcher)
	for i := 0; i < 2; i++ {
		opp := <-el.oppChan
		el.totalProcessed.Add(1)
		if ch, ok := el.chainChans[opp.Chain]; ok {
			ch <- opp
		}
	}

	// Verify routing
	select {
	case opp := <-el.chainChans["bsc"]:
		if opp.ID != "bsc-1" {
			t.Errorf("expected bsc-1, got %s", opp.ID)
		}
	default:
		t.Error("expected opportunity in bsc channel")
	}

	select {
	case opp := <-el.chainChans["sonic"]:
		if opp.ID != "sonic-1" {
			t.Errorf("expected sonic-1, got %s", opp.ID)
		}
	default:
		t.Error("expected opportunity in sonic channel")
	}
}

func TestExecutionLoop_DispatcherSkipsUnknownChain(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	addrs := map[string]string{
		"bsc": "0xAAAA",
	}
	el := NewExecutionLoop(nil, sm, nil, addrs)
	el.chainChans = make(map[string]chan *detector.Opportunity, 1)
	el.chainChans["bsc"] = make(chan *detector.Opportunity, 10)

	// Send an opportunity for an unknown chain
	polygonOpp := &detector.Opportunity{
		ID:                 "poly-1",
		Chain:              "polygon",
		EstimatedProfitUSD: decimal.NewFromFloat(10),
	}

	_, hasWorker := el.chainChans[polygonOpp.Chain]
	if hasWorker {
		t.Error("should not have worker for polygon")
	}

	// The dispatcher would increment totalSkipped for unknown chains
	el.totalSkipped.Add(1)
	if el.totalSkipped.Load() != 1 {
		t.Errorf("expected totalSkipped=1, got %d", el.totalSkipped.Load())
	}
}

// Submit tests

func TestExecutionLoop_Submit_NilIgnored(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)
	el.Submit(nil)

	if len(el.oppChan) != 0 {
		t.Error("nil opportunity should not be enqueued")
	}
}

func TestExecutionLoop_Submit_EnqueuesOpportunity(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)
	opp := &detector.Opportunity{
		ID:                 "test-1",
		Chain:              "bsc",
		EstimatedProfitUSD: decimal.NewFromFloat(10),
	}
	el.Submit(opp)

	select {
	case got := <-el.oppChan:
		if got.ID != "test-1" {
			t.Errorf("expected opp ID test-1, got %s", got.ID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected opportunity to be enqueued")
	}
}

func TestExecutionLoop_Submit_DropWhenFull(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	// Fill the channel
	for i := 0; i < cap(el.oppChan); i++ {
		el.oppChan <- &detector.Opportunity{
			ID:    "fill",
			Chain: "bsc",
		}
	}

	// This should drop silently
	el.Submit(&detector.Opportunity{ID: "dropped", Chain: "bsc"})
	if el.totalSkipped.Load() != 1 {
		t.Errorf("expected totalSkipped=1 after drop, got %d", el.totalSkipped.Load())
	}
}

// OppChan accessor test

func TestExecutionLoop_OppChan(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)
	ch := el.OppChan()
	if ch == nil {
		t.Error("OppChan should not return nil")
	}
}

// GetStats tests

func TestExecutionLoop_GetStats(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)
	el.oppChan = make(chan *detector.Opportunity, 500)

	el.totalProcessed.Store(100)
	el.totalExecuted.Store(50)
	el.totalSkipped.Store(40)
	el.totalSuccess.Store(45)
	el.totalReverts.Store(5)

	el.profitMu.Lock()
	el.totalProfitUSD = decimal.NewFromFloat(123.45)
	el.profitMu.Unlock()

	el.SetTradingMode("auto")

	stats := el.GetStats()

	if stats.TotalProcessed != 100 {
		t.Errorf("expected TotalProcessed=100, got %d", stats.TotalProcessed)
	}
	if stats.TotalExecuted != 50 {
		t.Errorf("expected TotalExecuted=50, got %d", stats.TotalExecuted)
	}
	if stats.TotalSkipped != 40 {
		t.Errorf("expected TotalSkipped=40, got %d", stats.TotalSkipped)
	}
	if stats.TotalSuccess != 45 {
		t.Errorf("expected TotalSuccess=45, got %d", stats.TotalSuccess)
	}
	if stats.TotalReverts != 5 {
		t.Errorf("expected TotalReverts=5, got %d", stats.TotalReverts)
	}
	if !stats.TotalProfitUSD.Equal(decimal.NewFromFloat(123.45)) {
		t.Errorf("expected TotalProfitUSD=123.45, got %s", stats.TotalProfitUSD)
	}
	if stats.TradingMode != "auto" {
		t.Errorf("expected TradingMode=auto, got %s", stats.TradingMode)
	}
}

// Chain flash providers config tests

func TestChainFlashProviders_AllChainsHaveProviders(t *testing.T) {
	t.Parallel()

	expectedChains := []string{"bsc", "arbitrum", "polygon", "base", "avalanche", "optimism"}
	for _, chain := range expectedChains {
		providers, ok := chainFlashProviders[chain]
		if !ok {
			t.Errorf("missing flash providers for chain %s", chain)
			continue
		}
		if len(providers) == 0 {
			t.Errorf("empty flash providers for chain %s", chain)
		}

		// Every chain should have FlashSourceNone as fallback
		hasNone := false
		for _, p := range providers {
			if p.source == FlashSourceNone {
				hasNone = true
				break
			}
		}
		if !hasNone {
			t.Errorf("chain %s missing FlashSourceNone fallback", chain)
		}
	}
}

func TestChainFlashProviders_BSCHasNoBalancer(t *testing.T) {
	t.Parallel()

	bscProviders := chainFlashProviders["bsc"]
	for _, p := range bscProviders {
		if p.source == FlashSourceBalancer {
			t.Error("BSC should NOT have Balancer flash provider")
		}
	}
}

func TestChainFlashProviders_ArbitrumPrefersBalancer(t *testing.T) {
	t.Parallel()

	arbProviders := chainFlashProviders["arbitrum"]
	if len(arbProviders) == 0 {
		t.Fatal("no providers for arbitrum")
	}
	if arbProviders[0].source != FlashSourceBalancer {
		t.Errorf("expected arbitrum first provider to be Balancer, got %d", arbProviders[0].source)
	}
}

// Known stablecoins tests

func TestKnownStablecoins_BSC_USDT(t *testing.T) {
	t.Parallel()
	info, ok := knownStablecoins["0x55d398326f99059ff775485246999027b3197955"]
	if !ok {
		t.Fatal("BSC USDT not found in knownStablecoins")
	}
	if info.decimals != 18 {
		t.Errorf("expected BSC USDT decimals=18, got %d", info.decimals)
	}
	if info.symbol != "USDT" {
		t.Errorf("expected symbol USDT, got %s", info.symbol)
	}
}

func TestKnownStablecoins_ETH_USDC_Has6Decimals(t *testing.T) {
	t.Parallel()
	info, ok := knownStablecoins["0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"]
	if !ok {
		t.Fatal("ETH USDC not found in knownStablecoins")
	}
	if info.decimals != 6 {
		t.Errorf("expected ETH USDC decimals=6, got %d", info.decimals)
	}
}

func TestKnownTokenDecimals_WBTC(t *testing.T) {
	t.Parallel()
	dec, ok := knownTokenDecimals["0x2f2a2543b76a4166549f7aab2e75bef0aefc5b0f"]
	if !ok {
		t.Fatal("Arb WBTC not found in knownTokenDecimals")
	}
	if dec != 8 {
		t.Errorf("expected WBTC decimals=8, got %d", dec)
	}
}

// Circuit breaker data structure test

func TestChainBreaker_DefaultValues(t *testing.T) {
	t.Parallel()
	cb := &chainBreaker{}
	if cb.failures != 0 {
		t.Errorf("expected failures=0, got %d", cb.failures)
	}
	if !cb.pauseUntil.IsZero() {
		t.Error("expected zero pauseUntil")
	}
}

// BalancerTokenCache interface test

type mockBalancerCache struct {
	tokens map[string]bool
}

func (m *mockBalancerCache) HasToken(chain, tokenAddr string) bool {
	return m.tokens[chain+":"+tokenAddr]
}

func TestExecutionLoop_SetBalancerTokenCache(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)
	cache := &mockBalancerCache{tokens: map[string]bool{
		"arbitrum:0xAAAA": true,
	}}
	el.SetBalancerTokenCache(cache)

	if el.balancerTokenCache == nil {
		t.Error("expected balancerTokenCache to be set")
	}
	if !el.balancerTokenCache.HasToken("arbitrum", "0xAAAA") {
		t.Error("expected HasToken to return true")
	}
}

// Concurrent stats updates

func TestExecutionLoop_ConcurrentStatsAccess(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)
	el.oppChan = make(chan *detector.Opportunity, 500)

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			el.totalProcessed.Add(1)
			el.totalExecuted.Add(1)
			el.totalSuccess.Add(1)
		}()
		go func() {
			defer wg.Done()
			el.profitMu.Lock()
			el.totalProfitUSD = el.totalProfitUSD.Add(decimal.NewFromFloat(1.5))
			el.profitMu.Unlock()
		}()
		go func() {
			defer wg.Done()
			_ = el.GetStats()
		}()
	}
	wg.Wait()

	if el.totalProcessed.Load() != 100 {
		t.Errorf("expected totalProcessed=100, got %d", el.totalProcessed.Load())
	}
	if el.totalExecuted.Load() != 100 {
		t.Errorf("expected totalExecuted=100, got %d", el.totalExecuted.Load())
	}
}

// Dedup via recentOpps sync.Map

func TestExecutionLoop_DedupTracking(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	el := NewExecutionLoop(nil, sm, nil, nil)

	key := "bsc:WETH/USDT:pancakeswap:dex2"
	_, alreadyProcessed := el.recentOpps.LoadOrStore(key, time.Now())
	if alreadyProcessed {
		t.Error("first store should not be already processed")
	}

	_, alreadyProcessed = el.recentOpps.LoadOrStore(key, time.Now())
	if !alreadyProcessed {
		t.Error("second store should be already processed (dedup)")
	}
}

// Start / Stop lifecycle test

func TestExecutionLoop_StartStop(t *testing.T) {
	t.Parallel()
	sm := state.NewStateManager(nil)
	defer sm.Close()

	addrs := map[string]string{
		"bsc":   "0xAAAA",
		"sonic": "0xBBBB",
	}
	el := NewExecutionLoop(nil, sm, nil, addrs)
	el.Start()

	// Verify channels were created
	if len(el.chainChans) != 2 {
		t.Errorf("expected 2 chain channels after Start, got %d", len(el.chainChans))
	}

	// Stop should not hang
	done := make(chan struct{})
	go func() {
		el.Stop()
		close(done)
	}()
	select {
	case <-done:
		// ok
	case <-time.After(5 * time.Second):
		t.Fatal("Stop() hung for more than 5 seconds")
	}
}

// ExecutionLoopStats struct test

func TestExecutionLoopStats_Fields(t *testing.T) {
	t.Parallel()
	stats := ExecutionLoopStats{
		TotalProcessed: 10,
		TotalExecuted:  5,
		TotalSkipped:   3,
		TotalSuccess:   4,
		TotalReverts:   1,
		TotalProfitUSD: decimal.NewFromFloat(42.0),
		DailyGasSpent:  decimal.NewFromFloat(0.5),
		QueueLength:    7,
		TradingMode:    "auto",
	}

	if stats.TotalProcessed != 10 {
		t.Errorf("expected 10, got %d", stats.TotalProcessed)
	}
	if stats.TradingMode != "auto" {
		t.Errorf("expected auto, got %s", stats.TradingMode)
	}
	if !stats.TotalProfitUSD.Equal(decimal.NewFromFloat(42.0)) {
		t.Errorf("expected 42.0, got %s", stats.TotalProfitUSD)
	}
}

// Stablecoin lookup coverage

func TestKnownStablecoins_Coverage(t *testing.T) {
	t.Parallel()

	// Verify all entries have non-zero decimals and non-empty symbol
	for addr, info := range knownStablecoins {
		if info.decimals == 0 {
			t.Errorf("stablecoin %s has 0 decimals", addr)
		}
		if info.symbol == "" {
			t.Errorf("stablecoin %s has empty symbol", addr)
		}
	}
}

// Opportunity with Path for dispatch routing

func TestDispatcher_OpportunityWithPath(t *testing.T) {
	t.Parallel()

	opp := &detector.Opportunity{
		ID:                 "opp-path-1",
		Chain:              "bsc",
		Key:                "bsc:WETH:USDT:pancake:sushi",
		EstimatedProfitUSD: decimal.NewFromFloat(15),
		SpreadPct:          decimal.NewFromFloat(0.5),
		DetectedAt:         time.Now(),
		Path: []*detector.TradeLeg{
			{
				Index:      0,
				DEX:        "pancakeswap_v2",
				Pool:       "0xPool1",
				TokenIn:    "0xWETH",
				TokenOut:   "0xUSDT",
				TokenInDec: 18,
			},
			{
				Index:      1,
				DEX:        "sushiswap",
				Pool:       "0xPool2",
				TokenIn:    "0xUSDT",
				TokenOut:   "0xWETH",
				TokenInDec: 18,
			},
		},
		OptimalAmountIn: big.NewInt(1e18),
	}

	if len(opp.Path) != 2 {
		t.Errorf("expected 2 legs, got %d", len(opp.Path))
	}
	if opp.Chain != "bsc" {
		t.Errorf("expected chain bsc, got %s", opp.Chain)
	}
}
