package scanner

import (
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	bcommon "neuroarb/internal/blockchain/common"
)

// Type construction tests

func TestPriceUpdateConstruction(t *testing.T) {
	now := time.Now()
	pu := PriceUpdate{
		Chain:     "bsc",
		DEX:       "pancakeswap",
		Pool:      "0xabc123",
		Token0:    "0xtoken0",
		Token1:    "0xtoken1",
		Token0Dec: 18,
		Token1Dec: 6,
		Price:     decimal.NewFromFloat(1500.5),
		Reserves: &bcommon.Reserves{
			Reserve0: big.NewInt(1e18),
			Reserve1: big.NewInt(1e6),
		},
		Timestamp: now,
		BlockNum:  12345,
	}

	if pu.Chain != "bsc" {
		t.Errorf("expected chain bsc, got %s", pu.Chain)
	}
	if pu.Token0Dec != 18 {
		t.Errorf("expected token0 decimals 18, got %d", pu.Token0Dec)
	}
	if !pu.Price.Equal(decimal.NewFromFloat(1500.5)) {
		t.Errorf("expected price 1500.5, got %s", pu.Price.String())
	}
	if pu.Reserves.Reserve0.Cmp(big.NewInt(1e18)) != 0 {
		t.Errorf("reserve0 mismatch")
	}
	if pu.BlockNum != 12345 {
		t.Errorf("expected block 12345, got %d", pu.BlockNum)
	}
}

func TestReservesUpdateConstruction(t *testing.T) {
	ru := ReservesUpdate{
		Chain: "arbitrum",
		DEX:   "uniswap",
		Pool:  "0xpool",
		Reserves: &bcommon.Reserves{
			Reserve0: big.NewInt(5000),
			Reserve1: big.NewInt(3000),
		},
		Timestamp: time.Now(),
		BlockNum:  999,
	}

	if ru.Chain != "arbitrum" {
		t.Errorf("expected chain arbitrum, got %s", ru.Chain)
	}
	if ru.BlockNum != 999 {
		t.Errorf("expected block 999, got %d", ru.BlockNum)
	}
}

func TestGasUpdateConstruction(t *testing.T) {
	gu := GasUpdate{
		Chain:       "bsc",
		GasPrice:    5000000000,
		BaseFee:     4000000000,
		PriorityFee: 1000000000,
		GasPriceUSD: decimal.NewFromFloat(0.05),
		Timestamp:   time.Now(),
	}

	if gu.GasPrice != 5000000000 {
		t.Errorf("expected gas price 5000000000, got %d", gu.GasPrice)
	}
	if !gu.GasPriceUSD.Equal(decimal.NewFromFloat(0.05)) {
		t.Errorf("expected gas price USD 0.05, got %s", gu.GasPriceUSD.String())
	}
}

func TestSwapEventConstruction(t *testing.T) {
	se := SwapEvent{
		Chain:       "bsc",
		DEX:         "pancakeswap",
		Pool:        "0xpool",
		TxHash:      "0xhash",
		Sender:      "0xsender",
		Recipient:   "0xrecipient",
		TokenIn:     "0xtoken0",
		TokenOut:    "0xtoken1",
		AmountIn:    "1000000000000000000",
		AmountOut:   "500000",
		BlockNumber: 100,
		Timestamp:   time.Now(),
	}

	if se.DEX != "pancakeswap" {
		t.Errorf("expected dex pancakeswap, got %s", se.DEX)
	}
	if se.AmountIn != "1000000000000000000" {
		t.Errorf("amount in mismatch")
	}
}

func TestSyncEventConstruction(t *testing.T) {
	se := SyncEvent{
		Chain:       "bsc",
		DEX:         "pancakeswap",
		Pool:        "0xpool",
		Reserve0:    "1000000000000000000",
		Reserve1:    "500000000",
		BlockNumber: 200,
		TxHash:      "0xhash",
		Timestamp:   time.Now(),
	}

	if se.Reserve0 != "1000000000000000000" {
		t.Errorf("reserve0 mismatch")
	}
	if se.BlockNumber != 200 {
		t.Errorf("expected block 200, got %d", se.BlockNumber)
	}
}

func TestMintEventConstruction(t *testing.T) {
	me := MintEvent{
		Chain:       "arbitrum",
		DEX:         "sushiswap",
		Pool:        "0xpool",
		Sender:      "0xsender",
		Amount0:     "1000",
		Amount1:     "2000",
		BlockNumber: 300,
		TxHash:      "0xtx",
	}

	if me.DEX != "sushiswap" {
		t.Errorf("expected dex sushiswap, got %s", me.DEX)
	}
}

func TestBurnEventConstruction(t *testing.T) {
	be := BurnEvent{
		Chain:       "bsc",
		DEX:         "pancakeswap",
		Pool:        "0xpool",
		Sender:      "0xsender",
		To:          "0xto",
		Amount0:     "500",
		Amount1:     "600",
		BlockNumber: 400,
		TxHash:      "0xtx",
	}

	if be.To != "0xto" {
		t.Errorf("expected to 0xto, got %s", be.To)
	}
}

func TestBlockUpdateConstruction(t *testing.T) {
	bu := BlockUpdate{
		Chain:     "bsc",
		Number:    12345678,
		Hash:      "0xblockhash",
		Timestamp: time.Now(),
	}

	if bu.Number != 12345678 {
		t.Errorf("expected block number 12345678, got %d", bu.Number)
	}
}

// ScannerConfig tests

func TestScannerConfigDefaults(t *testing.T) {
	cfg := ScannerConfig{
		PollingInterval: 500 * time.Millisecond,
		BlocksBack:      10,
		MaxConcurrency:  5,
		BatchSize:       100,
		EnableMempool:   true,
		MinLiquidityUSD: decimal.NewFromInt(10000),
	}

	if cfg.PollingInterval != 500*time.Millisecond {
		t.Errorf("polling interval mismatch")
	}
	if cfg.BlocksBack != 10 {
		t.Errorf("blocks back mismatch")
	}
	if !cfg.MinLiquidityUSD.Equal(decimal.NewFromInt(10000)) {
		t.Errorf("min liquidity mismatch")
	}
}

// ScanTarget tests

func TestScanTargetConstruction(t *testing.T) {
	target := ScanTarget{
		Chain:       "sonic",
		DEX:         "spookyswap",
		PoolAddr:    "0xpooladdr",
		Token0:      "0xtoken0",
		Token1:      "0xtoken1",
		Token0Dec:   18,
		Token1Dec:   6,
		IsV3:        true,
		Fee:         3000,
		TickSpacing: 60,
	}

	if target.Chain != "sonic" {
		t.Errorf("expected chain sonic, got %s", target.Chain)
	}
	if !target.IsV3 {
		t.Error("expected IsV3 true")
	}
	if target.Fee != 3000 {
		t.Errorf("expected fee 3000, got %d", target.Fee)
	}
	if target.TickSpacing != 60 {
		t.Errorf("expected tick spacing 60, got %d", target.TickSpacing)
	}
}

// Helper function tests

func TestNormalizeTONNativeAddr(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "pTON address should be normalized",
			input:    stonfiPTONAddr,
			expected: tonNativeAddr,
		},
		{
			name:     "native addr stays unchanged",
			input:    tonNativeAddr,
			expected: tonNativeAddr,
		},
		{
			name:     "arbitrary address stays unchanged",
			input:    "EQC_some_other_address",
			expected: "EQC_some_other_address",
		},
		{
			name:     "empty string stays empty",
			input:    "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeTONNativeAddr(tt.input)
			if got != tt.expected {
				t.Errorf("normalizeTONNativeAddr(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestToSTONfiAddr(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "native TON addr should become pTON",
			input:    tonNativeAddr,
			expected: stonfiPTONAddr,
		},
		{
			name:     "pTON addr stays unchanged",
			input:    stonfiPTONAddr,
			expected: stonfiPTONAddr,
		},
		{
			name:     "arbitrary address stays unchanged",
			input:    "EQC_some_address",
			expected: "EQC_some_address",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toSTONfiAddr(tt.input)
			if got != tt.expected {
				t.Errorf("toSTONfiAddr(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestTokenCacheKey(t *testing.T) {
	tests := []struct {
		name     string
		chain    string
		addr     string
		expected string
	}{
		{
			name:     "EVM address lowercased",
			chain:    "bsc",
			addr:     "0xABCDEF123456",
			expected: "bsc:0xabcdef123456",
		},
		{
			name:     "EVM address already lowercase",
			chain:    "arbitrum",
			addr:     "0xabcdef",
			expected: "arbitrum:0xabcdef",
		},
		{
			name:     "EVM address with 0X prefix",
			chain:    "bsc",
			addr:     "0XABCDEF",
			expected: "bsc:0xabcdef",
		},
		{
			name:     "TON address preserves case (Base64)",
			chain:    "ton",
			addr:     "EQC_SomeAddress",
			expected: "ton:EQC_SomeAddress",
		},
		{
			name:     "Solana address preserves case (Base58)",
			chain:    "solana",
			addr:     "SoMeBase58Addr",
			expected: "solana:SoMeBase58Addr",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tokenCacheKey(tt.chain, tt.addr)
			if got != tt.expected {
				t.Errorf("tokenCacheKey(%q, %q) = %q, want %q", tt.chain, tt.addr, got, tt.expected)
			}
		})
	}
}

func TestIsRateLimitError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
		{
			name:     "429 error",
			err:      &testError{"HTTP 429 Too Many Requests"},
			expected: true,
		},
		{
			name:     "rate limit error",
			err:      &testError{"rate limit exceeded"},
			expected: true,
		},
		{
			name:     "limit reached error",
			err:      &testError{"api limit reached"},
			expected: true,
		},
		{
			name:     "too many requests",
			err:      &testError{"Too Many Requests"},
			expected: true,
		},
		{
			name:     "limit exceeded",
			err:      &testError{"request limit exceeded"},
			expected: true,
		},
		{
			name:     "normal error",
			err:      &testError{"connection refused"},
			expected: false,
		},
		{
			name:     "timeout error",
			err:      &testError{"context deadline exceeded"},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isRateLimitError(tt.err)
			if got != tt.expected {
				t.Errorf("isRateLimitError(%v) = %v, want %v", tt.err, got, tt.expected)
			}
		})
	}
}

type testError struct {
	msg string
}

func (e *testError) Error() string {
	return e.msg
}

func TestMinUint64(t *testing.T) {
	tests := []struct {
		a, b, expected uint64
	}{
		{1, 2, 1},
		{2, 1, 1},
		{0, 0, 0},
		{100, 100, 100},
		{^uint64(0), 1, 1},
	}

	for _, tt := range tests {
		got := minUint64(tt.a, tt.b)
		if got != tt.expected {
			t.Errorf("minUint64(%d, %d) = %d, want %d", tt.a, tt.b, got, tt.expected)
		}
	}
}

func TestTruncAddr(t *testing.T) {
	tests := []struct {
		name     string
		addr     string
		maxLen   int
		expected string
	}{
		{
			name:     "short address unchanged",
			addr:     "0xabc",
			maxLen:   10,
			expected: "0xabc",
		},
		{
			name:     "exact length unchanged",
			addr:     "0xabcdef",
			maxLen:   8,
			expected: "0xabcdef",
		},
		{
			name:     "long address truncated",
			addr:     "0xabcdef1234567890",
			maxLen:   8,
			expected: "0xabcdef...",
		},
		{
			name:     "empty address",
			addr:     "",
			maxLen:   10,
			expected: "",
		},
		{
			name:     "zero max length",
			addr:     "0xabc",
			maxLen:   0,
			expected: "...",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncAddr(tt.addr, tt.maxLen)
			if got != tt.expected {
				t.Errorf("truncAddr(%q, %d) = %q, want %q", tt.addr, tt.maxLen, got, tt.expected)
			}
		})
	}
}

// Event signature tests

func TestEventSignaturesNotZero(t *testing.T) {
	sigs := []struct {
		name string
		sig  [32]byte
	}{
		{"syncEventSig", syncEventSig},
		{"swapV2EventSig", swapV2EventSig},
		{"swapV3EventSig", swapV3EventSig},
		{"v3PoolCreatedTopic", v3PoolCreatedTopic},
		{"algebraPoolCreatedTopic", algebraPoolCreatedTopic},
		{"algebraPoolTopic", algebraPoolTopic},
		{"v2PairCreatedTopic", v2PairCreatedTopic},
	}

	zero := [32]byte{}
	for _, s := range sigs {
		if s.sig == zero {
			t.Errorf("event signature %s is zero hash", s.name)
		}
	}
}

func TestEventSignaturesUnique(t *testing.T) {
	sigs := map[string][32]byte{
		"syncEventSig":            syncEventSig,
		"swapV2EventSig":          swapV2EventSig,
		"swapV3EventSig":          swapV3EventSig,
		"v3PoolCreatedTopic":      v3PoolCreatedTopic,
		"algebraPoolCreatedTopic": algebraPoolCreatedTopic,
		"v2PairCreatedTopic":      v2PairCreatedTopic,
	}

	seen := make(map[[32]byte]string)
	for name, sig := range sigs {
		if prev, ok := seen[sig]; ok {
			t.Errorf("signature collision: %s and %s have the same hash", name, prev)
		}
		seen[sig] = name
	}
}

// ScannerStats tests

func TestScannerStatsConstruction(t *testing.T) {
	stats := ScannerStats{
		PriceUpdates:    100,
		ReservesUpdates: 50,
		GasUpdates:      10,
		BlockUpdates:    5,
		SwapEvents:      200,
		SyncEvents:      150,
		Errors:          3,
		PoolsMonitored:  500,
		TokensMonitored: 100,
	}

	if stats.PriceUpdates != 100 {
		t.Errorf("expected 100 price updates, got %d", stats.PriceUpdates)
	}
	if stats.Errors != 3 {
		t.Errorf("expected 3 errors, got %d", stats.Errors)
	}
}

// Discovery status tests

func TestDiscoveryStatusConstruction(t *testing.T) {
	ds := DiscoveryStatus{
		Phase:         "discovering",
		CurrentChain:  "bsc",
		CurrentDEX:    "pancakeswap",
		ChainProgress: make(map[string]*ChainDiscovery),
		TotalPools:    1000,
		CommonPairs:   50,
	}

	ds.ChainProgress["bsc"] = &ChainDiscovery{
		Chain:      "bsc",
		TotalPools: 500,
		Status:     "complete",
		DEXes: map[string]*DEXDiscovery{
			"pancakeswap": {
				DEX:         "pancakeswap",
				PoolsFound:  300,
				ActivePools: 280,
				Status:      "complete",
			},
		},
	}

	if ds.Phase != "discovering" {
		t.Errorf("expected phase discovering, got %s", ds.Phase)
	}
	if ds.ChainProgress["bsc"].TotalPools != 500 {
		t.Errorf("expected 500 pools for bsc, got %d", ds.ChainProgress["bsc"].TotalPools)
	}
}

// PoolFilter tests

func TestPoolFilterConstruction(t *testing.T) {
	pf := PoolFilter{
		MinLiquidityUSD: decimal.NewFromInt(10000),
		MaxLiquidityUSD: decimal.NewFromInt(1000000),
		MinVolume24h:    decimal.NewFromInt(50000),
		TokenWhitelist:  []string{"0xtoken1", "0xtoken2"},
		TokenBlacklist:  []string{"0xscam"},
		DEXWhitelist:    []string{"pancakeswap"},
		DEXBlacklist:    []string{"unknown_dex"},
	}

	if !pf.MinLiquidityUSD.Equal(decimal.NewFromInt(10000)) {
		t.Errorf("min liquidity mismatch")
	}
	if len(pf.TokenWhitelist) != 2 {
		t.Errorf("expected 2 whitelist tokens, got %d", len(pf.TokenWhitelist))
	}
	if len(pf.DEXBlacklist) != 1 {
		t.Errorf("expected 1 blacklisted dex, got %d", len(pf.DEXBlacklist))
	}
}

// OnchainPool tests

func TestOnchainPoolConstruction(t *testing.T) {
	pool := OnchainPool{
		PoolAddr:  "0xpool",
		DEX:       "spookyswap",
		Token0:    "0xtok0",
		Token1:    "0xtok1",
		Decimals0: 18,
		Decimals1: 6,
		Fee:       3000,
		PoolType:  1,
		Active:    true,
	}

	if pool.PoolType != 1 {
		t.Errorf("expected pool type 1 (V3), got %d", pool.PoolType)
	}
	if !pool.Active {
		t.Error("expected active pool")
	}
}

// PriceUpdate pool (sync.Pool) tests

func TestPriceUpdatePool(t *testing.T) {
	// Get from pool
	obj := priceUpdatePool.Get()
	pu, ok := obj.(*PriceUpdate)
	if !ok {
		t.Fatal("priceUpdatePool should return *PriceUpdate")
	}

	// Modify and put back
	pu.Chain = "bsc"
	pu.DEX = "test"
	pu.Price = decimal.NewFromInt(100)
	priceUpdatePool.Put(pu)

	// Get again - may or may not be the same object
	obj2 := priceUpdatePool.Get()
	pu2, ok := obj2.(*PriceUpdate)
	if !ok {
		t.Fatal("priceUpdatePool should return *PriceUpdate on second Get")
	}
	_ = pu2
}

// Concurrent access tests

func TestPriceUpdatePoolConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	const goroutines = 100
	const iterations = 1000

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				obj := priceUpdatePool.Get().(*PriceUpdate)
				obj.Chain = "bsc"
				obj.Price = decimal.NewFromInt(int64(j))
				priceUpdatePool.Put(obj)
			}
		}()
	}

	wg.Wait()
}

func TestScanTargetSliceConcurrentRead(t *testing.T) {
	// Simulate concurrent reads of scan targets (as scanner does)
	targets := make([]*ScanTarget, 100)
	for i := 0; i < 100; i++ {
		targets[i] = &ScanTarget{
			Chain:    "bsc",
			DEX:      "pancakeswap",
			PoolAddr: "0xpool" + string(rune(i)),
			Token0:   "0xtoken0",
			Token1:   "0xtoken1",
		}
	}

	var mu sync.RWMutex
	var wg sync.WaitGroup

	// Concurrent readers
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				mu.RLock()
				for _, t := range targets {
					_ = t.Chain
					_ = t.PoolAddr
				}
				mu.RUnlock()
			}
		}()
	}

	// Single writer (adding targets)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 50; j++ {
			mu.Lock()
			targets = append(targets, &ScanTarget{
				Chain:    "bsc",
				DEX:      "sushiswap",
				PoolAddr: "0xnewpool",
			})
			mu.Unlock()
		}
	}()

	wg.Wait()
}

func TestDiscoveryStatusConcurrentAccess(t *testing.T) {
	var mu sync.RWMutex
	discovery := DiscoveryStatus{
		Phase:         "idle",
		ChainProgress: make(map[string]*ChainDiscovery),
	}

	var wg sync.WaitGroup

	// Writer
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			mu.Lock()
			discovery.Phase = "discovering"
			discovery.TotalPools = i
			discovery.LastUpdate = time.Now()
			mu.Unlock()
		}
	}()

	// Readers
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				mu.RLock()
				_ = discovery.Phase
				_ = discovery.TotalPools
				mu.RUnlock()
			}
		}()
	}

	wg.Wait()
}

// Benchmarks

func BenchmarkNormalizeTONNativeAddr(b *testing.B) {
	for i := 0; i < b.N; i++ {
		normalizeTONNativeAddr(stonfiPTONAddr)
	}
}

func BenchmarkNormalizeTONNativeAddr_NoMatch(b *testing.B) {
	for i := 0; i < b.N; i++ {
		normalizeTONNativeAddr("EQC_some_other_address")
	}
}

func BenchmarkTokenCacheKey_EVM(b *testing.B) {
	for i := 0; i < b.N; i++ {
		tokenCacheKey("bsc", "0xABCDEF123456789012345678901234567890ABCD")
	}
}

func BenchmarkTokenCacheKey_TON(b *testing.B) {
	for i := 0; i < b.N; i++ {
		tokenCacheKey("ton", "EQC_some_base64_address")
	}
}

func BenchmarkTruncAddr(b *testing.B) {
	addr := "0x1234567890abcdef1234567890abcdef12345678"
	for i := 0; i < b.N; i++ {
		truncAddr(addr, 10)
	}
}

func BenchmarkIsRateLimitError(b *testing.B) {
	err := &testError{"HTTP 429 Too Many Requests"}
	for i := 0; i < b.N; i++ {
		isRateLimitError(err)
	}
}

func BenchmarkPriceUpdatePool(b *testing.B) {
	for i := 0; i < b.N; i++ {
		obj := priceUpdatePool.Get().(*PriceUpdate)
		obj.Chain = "bsc"
		obj.Price = decimal.NewFromInt(100)
		priceUpdatePool.Put(obj)
	}
}

func BenchmarkMinUint64(b *testing.B) {
	for i := 0; i < b.N; i++ {
		minUint64(uint64(i), uint64(i+1))
	}
}

func BenchmarkPriceUpdateConstruction(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = PriceUpdate{
			Chain:     "bsc",
			DEX:       "pancakeswap",
			Pool:      "0xpool",
			Token0:    "0xtoken0",
			Token1:    "0xtoken1",
			Token0Dec: 18,
			Token1Dec: 6,
			Price:     decimal.NewFromInt(int64(i)),
			Timestamp: time.Now(),
			BlockNum:  uint64(i),
		}
	}
}

func BenchmarkScanTargetConstruction(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = ScanTarget{
			Chain:     "sonic",
			DEX:       "spookyswap",
			PoolAddr:  "0xpool",
			Token0:    "0xtoken0",
			Token1:    "0xtoken1",
			Token0Dec: 18,
			Token1Dec: 6,
			IsV3:      true,
			Fee:       3000,
		}
	}
}
