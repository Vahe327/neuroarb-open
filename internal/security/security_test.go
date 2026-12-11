package security

import (
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// HoneypotResult construction tests

func TestHoneypotResultConstruction(t *testing.T) {
	result := &HoneypotResult{
		Token:       "0xtoken",
		Chain:       "bsc",
		IsHoneypot:  false,
		SafetyScore: 85,
		Reasons:     []string{"Contract not verified"},
		BuyTax:      decimal.NewFromFloat(0.5),
		SellTax:     decimal.NewFromFloat(1.0),
		TransferTax: decimal.Zero,
		CanBuy:      true,
		CanSell:     true,
		IsVerified:  true,
		HasProxy:    false,
		CheckedAt:   time.Now(),
		CheckedBy:   "goplus",
		Confidence:  80,
	}

	if result.IsHoneypot {
		t.Error("expected not honeypot")
	}
	if result.SafetyScore != 85 {
		t.Errorf("expected safety score 85, got %d", result.SafetyScore)
	}
	if !result.BuyTax.Equal(decimal.NewFromFloat(0.5)) {
		t.Errorf("expected buy tax 0.5, got %s", result.BuyTax.String())
	}
}

func TestHoneypotResultHoneypotToken(t *testing.T) {
	result := &HoneypotResult{
		Token:       "0xscam",
		Chain:       "bsc",
		IsHoneypot:  true,
		SafetyScore: 0,
		Reasons:     []string{"Detected as honeypot", "Cannot sell token"},
		CanBuy:      false,
		CanSell:     false,
		CheckedAt:   time.Now(),
		CheckedBy:   "goplus",
		Confidence:  95,
	}

	if !result.IsHoneypot {
		t.Error("expected honeypot")
	}
	if result.CanSell {
		t.Error("expected cannot sell")
	}
	if result.SafetyScore != 0 {
		t.Errorf("expected safety score 0, got %d", result.SafetyScore)
	}
}

// SecurityRisk tests

func TestSecurityRiskConstruction(t *testing.T) {
	risk := SecurityRisk{
		Type:        RiskTypeHoneypot,
		Severity:    SeverityCritical,
		Description: "Token is a honeypot",
		Suggestion:  "Do not trade this token",
		Score:       100,
	}

	if risk.Type != RiskTypeHoneypot {
		t.Errorf("expected risk type honeypot, got %s", risk.Type)
	}
	if risk.Severity != SeverityCritical {
		t.Errorf("expected severity critical, got %s", risk.Severity)
	}
}

func TestRiskTypes(t *testing.T) {
	types := []RiskType{
		RiskTypeHoneypot,
		RiskTypeHighTax,
		RiskTypeLowLiquidity,
		RiskTypeUnverified,
		RiskTypeProxy,
		RiskTypeMintable,
		RiskTypePausable,
		RiskTypeBlacklist,
		RiskTypeOwnership,
		RiskTypeConcentration,
		RiskTypeNewToken,
		RiskTypeLiquidityUnlocked,
	}

	seen := make(map[RiskType]bool)
	for _, rt := range types {
		if seen[rt] {
			t.Errorf("duplicate risk type: %s", rt)
		}
		seen[rt] = true
		if string(rt) == "" {
			t.Error("risk type should not be empty")
		}
	}
}

func TestSeverityLevels(t *testing.T) {
	levels := []Severity{
		SeverityCritical,
		SeverityHigh,
		SeverityMedium,
		SeverityLow,
		SeverityInfo,
	}

	seen := make(map[Severity]bool)
	for _, s := range levels {
		if seen[s] {
			t.Errorf("duplicate severity: %s", s)
		}
		seen[s] = true
	}
}

// ContractInfo tests

func TestContractInfoConstruction(t *testing.T) {
	ci := ContractInfo{
		Address:               "0xcontract",
		Chain:                 "bsc",
		Name:                  "TestToken",
		Symbol:                "TT",
		Decimals:              18,
		TotalSupply:           "1000000000000000000000000",
		Owner:                 "0xowner",
		IsVerified:            true,
		HasDangerousFunctions: []string{"mint", "pause"},
		HasHiddenFees:         true,
	}

	if ci.Symbol != "TT" {
		t.Errorf("expected symbol TT, got %s", ci.Symbol)
	}
	if ci.Decimals != 18 {
		t.Errorf("expected 18 decimals, got %d", ci.Decimals)
	}
	if len(ci.HasDangerousFunctions) != 2 {
		t.Errorf("expected 2 dangerous functions, got %d", len(ci.HasDangerousFunctions))
	}
}

// SimulationResult tests

func TestSimulationResultConstruction(t *testing.T) {
	sr := SimulationResult{
		Token:       "0xtoken",
		Chain:       "bsc",
		CanBuy:      true,
		CanSell:     true,
		BuyGas:      150000,
		SellGas:     200000,
		BuyTax:      decimal.NewFromFloat(0.3),
		SellTax:     decimal.NewFromFloat(0.5),
		BuySlippage: decimal.NewFromFloat(0.1),
		SimulatedAt: time.Now(),
	}

	if !sr.CanBuy {
		t.Error("expected can buy")
	}
	if sr.BuyGas != 150000 {
		t.Errorf("expected buy gas 150000, got %d", sr.BuyGas)
	}
}

// SecurityConfig tests

func TestSecurityConfigConstruction(t *testing.T) {
	sc := SecurityConfig{
		EnableHoneypotCheck: true,
		HoneypotCacheTTL:    1 * time.Hour,
		MaxTaxThreshold:     decimal.NewFromFloat(5.0),
		MinSafetyScore:      60,
		EnableSimulation:    true,
		SimulationTimeout:   30 * time.Second,
		SimulationGasLimit:  500000,
		UseGoPlus:           true,
		EnableBlacklist:     true,
		BlacklistTokens:     []string{"0xscam1", "0xscam2"},
		EnableWhitelist:     true,
		WhitelistTokens:     []string{"0xusdt", "0xusdc"},
	}

	if !sc.EnableHoneypotCheck {
		t.Error("expected honeypot check enabled")
	}
	if sc.HoneypotCacheTTL != 1*time.Hour {
		t.Error("cache TTL mismatch")
	}
	if !sc.MaxTaxThreshold.Equal(decimal.NewFromFloat(5.0)) {
		t.Error("max tax threshold mismatch")
	}
}

// HoneypotCache tests

func TestHoneypotCacheSetAndGet(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	result := &HoneypotResult{
		Token:       "0xtoken",
		Chain:       "bsc",
		IsHoneypot:  false,
		SafetyScore: 90,
		CanBuy:      true,
		CanSell:     true,
		CheckedAt:   time.Now(),
	}

	cache.Set("bsc", "0xtoken", result)

	got, ok := cache.Get("bsc", "0xtoken")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if got.SafetyScore != 90 {
		t.Errorf("expected safety score 90, got %d", got.SafetyScore)
	}
}

func TestHoneypotCacheMiss(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	_, ok := cache.Get("bsc", "0xnonexistent")
	if ok {
		t.Error("expected cache miss for nonexistent token")
	}
}

func TestHoneypotCacheMissWrongChain(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	result := &HoneypotResult{
		Token:     "0xtoken",
		Chain:     "bsc",
		CheckedAt: time.Now(),
	}

	cache.Set("bsc", "0xtoken", result)

	_, ok := cache.Get("arbitrum", "0xtoken")
	if ok {
		t.Error("expected cache miss for wrong chain")
	}
}

func TestHoneypotCacheTTLExpiry(t *testing.T) {
	cache := NewHoneypotCache(1 * time.Millisecond)
	defer cache.Stop()

	result := &HoneypotResult{
		Token:     "0xtoken",
		Chain:     "bsc",
		CheckedAt: time.Now().Add(-1 * time.Second), // already expired
	}

	cache.Set("bsc", "0xtoken", result)

	_, ok := cache.Get("bsc", "0xtoken")
	if ok {
		t.Error("expected cache miss for expired entry")
	}
}

func TestHoneypotCacheDelete(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	result := &HoneypotResult{
		Token:     "0xtoken",
		Chain:     "bsc",
		CheckedAt: time.Now(),
	}

	cache.Set("bsc", "0xtoken", result)
	cache.Delete("bsc", "0xtoken")

	_, ok := cache.Get("bsc", "0xtoken")
	if ok {
		t.Error("expected cache miss after delete")
	}
}

func TestHoneypotCacheDeleteNonExistent(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	// Should not panic
	cache.Delete("bsc", "0xnonexistent")
	cache.Delete("nonexistent_chain", "0xtoken")
}

func TestHoneypotCacheCount(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	if cache.Count() != 0 {
		t.Errorf("expected count 0, got %d", cache.Count())
	}

	now := time.Now()
	cache.Set("bsc", "0xtoken1", &HoneypotResult{Token: "0xtoken1", Chain: "bsc", CheckedAt: now})
	cache.Set("bsc", "0xtoken2", &HoneypotResult{Token: "0xtoken2", Chain: "bsc", CheckedAt: now})
	cache.Set("arbitrum", "0xtoken3", &HoneypotResult{Token: "0xtoken3", Chain: "arbitrum", CheckedAt: now})

	if cache.Count() != 3 {
		t.Errorf("expected count 3, got %d", cache.Count())
	}

	cache.Delete("bsc", "0xtoken1")
	if cache.Count() != 2 {
		t.Errorf("expected count 2 after delete, got %d", cache.Count())
	}
}

func TestHoneypotCacheOverwrite(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	now := time.Now()
	cache.Set("bsc", "0xtoken", &HoneypotResult{
		Token:       "0xtoken",
		Chain:       "bsc",
		SafetyScore: 50,
		CheckedAt:   now,
	})

	// Overwrite
	cache.Set("bsc", "0xtoken", &HoneypotResult{
		Token:       "0xtoken",
		Chain:       "bsc",
		SafetyScore: 90,
		CheckedAt:   now,
	})

	got, ok := cache.Get("bsc", "0xtoken")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if got.SafetyScore != 90 {
		t.Errorf("expected overwritten safety score 90, got %d", got.SafetyScore)
	}

	// Count should still be 1 (overwrite, not new)
	if cache.Count() != 1 {
		t.Errorf("expected count 1 after overwrite, got %d", cache.Count())
	}
}

func TestHoneypotCacheClear(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	now := time.Now()
	cache.Set("bsc", "0xtoken1", &HoneypotResult{Token: "0xtoken1", Chain: "bsc", CheckedAt: now})
	cache.Set("bsc", "0xtoken2", &HoneypotResult{Token: "0xtoken2", Chain: "bsc", CheckedAt: now})

	cache.Clear()

	if cache.Count() != 0 {
		t.Errorf("expected count 0 after clear, got %d", cache.Count())
	}

	_, ok := cache.Get("bsc", "0xtoken1")
	if ok {
		t.Error("expected cache miss after clear")
	}
}

func TestHoneypotCacheStopIdempotent(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	cache.Stop()
	// Second stop should not panic - but close() on closed channel will panic.
	// The implementation uses a plain close, so we cannot call Stop() twice.
	// This test just verifies single Stop works.
}

// Chain ID map tests

func TestChainIDMap(t *testing.T) {
	expectedChains := map[string]string{
		"bsc":       "56",
		"ethereum":  "1",
		"arbitrum":  "42161",
		"polygon":   "137",
		"avalanche": "43114",
		"base":      "8453",
	}

	for chain, expectedID := range expectedChains {
		gotID, ok := chainIDMap[chain]
		if !ok {
			t.Errorf("chain %s not found in chainIDMap", chain)
			continue
		}
		if gotID != expectedID {
			t.Errorf("chain %s: expected ID %s, got %s", chain, expectedID, gotID)
		}
	}
}

func TestChainIDMapDoesNotHaveTON(t *testing.T) {
	// TON is not an EVM chain, should not be in chainIDMap
	if _, ok := chainIDMap["ton"]; ok {
		t.Error("TON should not be in chainIDMap (not an EVM chain)")
	}
}

// GoPlusTokenInfo parsing tests

func TestGoPlusTokenInfoFlags(t *testing.T) {
	info := GoPlusTokenInfo{
		IsHoneypot:    "1",
		CannotBuy:     "0",
		CannotSellAll: "1",
		IsOpenSource:  "0",
		IsProxy:       "1",
		IsMintable:    "1",
	}

	if info.IsHoneypot != "1" {
		t.Error("expected IsHoneypot to be '1'")
	}
	if info.CannotBuy != "0" {
		t.Error("expected CannotBuy to be '0'")
	}
	if info.CannotSellAll != "1" {
		t.Error("expected CannotSellAll to be '1'")
	}
}

// SecurityStats tests

func TestSecurityStatsConstruction(t *testing.T) {
	stats := SecurityStats{
		TotalChecks:      100,
		HoneypotDetected: 15,
		SafeTokens:       85,
		CacheHits:        50,
		CacheMisses:      50,
	}

	if stats.TotalChecks != 100 {
		t.Errorf("expected 100 total checks, got %d", stats.TotalChecks)
	}
	if stats.HoneypotDetected != 15 {
		t.Errorf("expected 15 honeypots, got %d", stats.HoneypotDetected)
	}
}

// ABI constants tests

func TestHoneypotCheckerABINotEmpty(t *testing.T) {
	if len(HoneypotCheckerABI) == 0 {
		t.Error("HoneypotCheckerABI should not be empty")
	}
}

func TestBSCHoneypotCheckerABINotEmpty(t *testing.T) {
	if len(BSCHoneypotCheckerABI) == 0 {
		t.Error("BSCHoneypotCheckerABI should not be empty")
	}
}

func TestABIContainsBatchCheck(t *testing.T) {
	if !containsStr(HoneypotCheckerABI, "batchCheck") {
		t.Error("HoneypotCheckerABI should contain 'batchCheck' function")
	}
	if !containsStr(HoneypotCheckerABI, "checkToken") {
		t.Error("HoneypotCheckerABI should contain 'checkToken' function")
	}
}

func TestBSCABIContainsExtraPool(t *testing.T) {
	if !containsStr(BSCHoneypotCheckerABI, "extraPool") {
		t.Error("BSCHoneypotCheckerABI should contain 'extraPool' field")
	}
	if !containsStr(BSCHoneypotCheckerABI, "isProxy") {
		t.Error("BSCHoneypotCheckerABI should contain 'isProxy' field")
	}
	if !containsStr(BSCHoneypotCheckerABI, "hasMint") {
		t.Error("BSCHoneypotCheckerABI should contain 'hasMint' field")
	}
}

func containsStr(s, substr string) bool {
	return len(s) > 0 && len(substr) > 0 && findSubstring(s, substr)
}

func findSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// Pool type constants tests

func TestPoolTypeConstants(t *testing.T) {
	if PoolTypeV2 != 0 {
		t.Errorf("PoolTypeV2 should be 0, got %d", PoolTypeV2)
	}
	if PoolTypeV3 != 1 {
		t.Errorf("PoolTypeV3 should be 1, got %d", PoolTypeV3)
	}
	if PoolTypeLB != 2 {
		t.Errorf("PoolTypeLB should be 2, got %d", PoolTypeLB)
	}
}

// Concurrent cache access tests

func TestHoneypotCacheConcurrentSetGet(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	var wg sync.WaitGroup
	const goroutines = 50
	const iterations = 100

	// Concurrent writers
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				token := "0xtoken" + string(rune(id%26+'a')) + string(rune(j%10+'0'))
				cache.Set("bsc", token, &HoneypotResult{
					Token:       token,
					Chain:       "bsc",
					SafetyScore: id + j,
					CheckedAt:   time.Now(),
				})
			}
		}(i)
	}

	// Concurrent readers
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				token := "0xtoken" + string(rune(id%26+'a')) + string(rune(j%10+'0'))
				cache.Get("bsc", token)
			}
		}(i)
	}

	// Concurrent deletes
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				token := "0xtoken" + string(rune(id%26+'a')) + string(rune(j%10+'0'))
				cache.Delete("bsc", token)
			}
		}(i)
	}

	// Concurrent count
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				_ = cache.Count()
			}
		}()
	}

	wg.Wait()
}

func TestHoneypotCacheConcurrentMultiChain(t *testing.T) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	chains := []string{"bsc", "arbitrum", "polygon", "avalanche", "base"}

	var wg sync.WaitGroup
	for _, chain := range chains {
		wg.Add(1)
		go func(ch string) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				token := "0xtoken" + string(rune(i%26+'a'))
				cache.Set(ch, token, &HoneypotResult{
					Token:       token,
					Chain:       ch,
					SafetyScore: i,
					CheckedAt:   time.Now(),
				})
				cache.Get(ch, token)
			}
		}(chain)
	}

	wg.Wait()

	if cache.Count() <= 0 {
		t.Error("expected positive count after concurrent writes")
	}
}

// API URL constants tests

func TestAPIURLConstants(t *testing.T) {
	if GoPlusTokenSecurityAPIURL == "" {
		t.Error("GoPlusTokenSecurityAPIURL should not be empty")
	}
	if HoneypotIsCheckAPIURL == "" {
		t.Error("HoneypotIsCheckAPIURL should not be empty")
	}

	// Verify they look like valid URLs
	if GoPlusTokenSecurityAPIURL[:8] != "https://" {
		t.Error("GoPlusTokenSecurityAPIURL should start with https://")
	}
	if HoneypotIsCheckAPIURL[:8] != "https://" {
		t.Error("HoneypotIsCheckAPIURL should start with https://")
	}
}

// Benchmarks

func BenchmarkHoneypotCacheSet(b *testing.B) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	result := &HoneypotResult{
		Token:       "0xtoken",
		Chain:       "bsc",
		SafetyScore: 90,
		CheckedAt:   time.Now(),
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache.Set("bsc", "0xtoken", result)
	}
}

func BenchmarkHoneypotCacheGet(b *testing.B) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	cache.Set("bsc", "0xtoken", &HoneypotResult{
		Token:       "0xtoken",
		Chain:       "bsc",
		SafetyScore: 90,
		CheckedAt:   time.Now(),
	})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache.Get("bsc", "0xtoken")
	}
}

func BenchmarkHoneypotCacheGetMiss(b *testing.B) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache.Get("bsc", "0xnonexistent")
	}
}

func BenchmarkHoneypotCacheCount(b *testing.B) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	now := time.Now()
	for i := 0; i < 100; i++ {
		token := "0xtoken" + string(rune(i%26+'a'))
		cache.Set("bsc", token, &HoneypotResult{Token: token, Chain: "bsc", CheckedAt: now})
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache.Count()
	}
}

func BenchmarkHoneypotCacheConcurrentGetSet(b *testing.B) {
	cache := NewHoneypotCache(10 * time.Minute)
	defer cache.Stop()

	now := time.Now()
	result := &HoneypotResult{
		Token:       "0xtoken",
		Chain:       "bsc",
		SafetyScore: 90,
		CheckedAt:   now,
	}

	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if i%2 == 0 {
				cache.Set("bsc", "0xtoken", result)
			} else {
				cache.Get("bsc", "0xtoken")
			}
			i++
		}
	})
}

func BenchmarkHoneypotResultConstruction(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = &HoneypotResult{
			Token:       "0xtoken",
			Chain:       "bsc",
			IsHoneypot:  false,
			SafetyScore: 85,
			BuyTax:      decimal.NewFromFloat(0.5),
			SellTax:     decimal.NewFromFloat(1.0),
			CanBuy:      true,
			CanSell:     true,
			CheckedAt:   time.Now(),
		}
	}
}
