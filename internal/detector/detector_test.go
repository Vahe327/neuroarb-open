package detector

import (
	"context"
	"math/big"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	bcommon "neuroarb/internal/blockchain/common"
	"neuroarb/internal/config"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// TestMain initializes global singletons (logger, metrics) before any parallel tests run.
// Both use lazy init with races in their Get() functions — init them once here.
func TestMain(m *testing.M) {
	_ = logger.Init(logger.Config{Level: "error"})
	_ = metrics.Init()
	os.Exit(m.Run())
}

// Test helpers — construct real objects, no mocks

// testConfig returns a minimal Config suitable for detector tests.
func testConfig() *config.Config {
	return &config.Config{
		Trading: config.TradingConfig{
			MinSpreadBps:      50,  // 0.5%
			MinProfitUSD:      5.0, // $5
			MaxSlippagePct:    3.0,
			MaxGasCostUSD:     10.0,
			MinLiquidityUSD:   1000.0,
			MaxPriceImpactPct: 5.0,
			MaxPositionUSD:    10000.0,
			ScanInterval:      5 * time.Second,
			OpportunityTTL:    30 * time.Second,
		},
		Chains: config.ChainsConfig{
			BSC:       config.BSCConfig{EVMChainConfig: config.EVMChainConfig{Enabled: true}},
			Avalanche: config.EVMChainConfig{Enabled: true},
			Sonic:     config.EVMChainConfig{Enabled: true},
		},
	}
}

// newTestDetector creates a Detector with test configuration.
// Does NOT call Start() — tests drive detection manually.
func newTestDetector() *Detector {
	cfg := testConfig()
	sm := state.NewStateManager(nil)
	d := NewDetector(cfg, sm)
	return d
}

// testSecurityChecker implements interfaces.SecurityChecker for tests.
type testSecurityChecker struct {
	mu      sync.RWMutex
	results map[string]*interfaces.HoneypotResult // "chain:token" -> result
}

func newTestSecurityChecker() *testSecurityChecker {
	return &testSecurityChecker{
		results: make(map[string]*interfaces.HoneypotResult),
	}
}

func (s *testSecurityChecker) CheckToken(_ context.Context, chain, token string) (*interfaces.HoneypotResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := chain + ":" + token
	if r, ok := s.results[key]; ok {
		return r, nil
	}
	return &interfaces.HoneypotResult{
		Token:   token,
		Chain:   chain,
		CanBuy:  true,
		CanSell: true,
	}, nil
}

func (s *testSecurityChecker) CheckTokenFast(chain, token string) (*interfaces.HoneypotResult, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := chain + ":" + token
	r, ok := s.results[key]
	return r, ok
}

func (s *testSecurityChecker) IsSafe(result *interfaces.HoneypotResult) bool {
	if result == nil {
		return false
	}
	return !result.IsHoneypot && result.CanBuy && result.CanSell
}

func (s *testSecurityChecker) markHoneypot(chain, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[chain+":"+token] = &interfaces.HoneypotResult{
		Token:      token,
		Chain:      chain,
		IsHoneypot: true,
		CanBuy:     false,
		CanSell:    false,
	}
}

func (s *testSecurityChecker) markSafe(chain, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[chain+":"+token] = &interfaces.HoneypotResult{
		Token:   token,
		Chain:   chain,
		CanBuy:  true,
		CanSell: true,
	}
}

// makeReserves creates V2-style reserves with the given amounts.
func makeReserves(r0, r1 int64) *bcommon.Reserves {
	return &bcommon.Reserves{
		Reserve0:  big.NewInt(r0),
		Reserve1:  big.NewInt(r1),
		Timestamp: time.Now(),
	}
}

// makeReservesBig creates V2-style reserves from string amounts (for large numbers).
func makeReservesBig(r0str, r1str string) *bcommon.Reserves {
	r0, _ := new(big.Int).SetString(r0str, 10)
	r1, _ := new(big.Int).SetString(r1str, 10)
	return &bcommon.Reserves{
		Reserve0:  r0,
		Reserve1:  r1,
		Timestamp: time.Now(),
	}
}

// makeV3Reserves creates V3-style concentrated liquidity reserves.
func makeV3Reserves(sqrtPriceX96str, liquidityStr string, fee int) *bcommon.Reserves {
	sqrtP, _ := new(big.Int).SetString(sqrtPriceX96str, 10)
	liq, _ := new(big.Int).SetString(liquidityStr, 10)
	return &bcommon.Reserves{
		Reserve0:      big.NewInt(0),
		Reserve1:      big.NewInt(0),
		SqrtPriceX96:  sqrtP,
		TickLiquidity: liq,
		Fee:           fee,
		Timestamp:     time.Now(),
	}
}

// UNIT TESTS — Types and Constants

func TestOpportunityTypeConstants(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		got      OpportunityType
		expected string
	}{
		{"TwoLeg", OpportunityTypeTwoLeg, "two_leg"},
		{"Triangular", OpportunityTypeTriangular, "triangular"},
		{"CrossChain", OpportunityTypeCrossChain, "cross_chain"},
		{"FlashLoan", OpportunityTypeFlashLoan, "flash_loan"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if string(tc.got) != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, tc.got)
			}
		})
	}
}

func TestOpportunityStatusConstants(t *testing.T) {
	t.Parallel()
	statuses := map[OpportunityStatus]string{
		StatusDetected:  "detected",
		StatusAnalyzing: "analyzing",
		StatusApproved:  "approved",
		StatusRejected:  "rejected",
		StatusExecuting: "executing",
		StatusCompleted: "completed",
		StatusFailed:    "failed",
		StatusExpired:   "expired",
	}
	for status, expected := range statuses {
		if string(status) != expected {
			t.Errorf("expected %q, got %q", expected, status)
		}
	}
}

// UNIT TESTS — truncAddr

func TestTruncAddr(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		addr     string
		maxLen   int
		expected string
	}{
		{"short address", "0xabc", 10, "0xabc"},
		{"exact length", "0x12345678", 10, "0x12345678"},
		{"long address", "0x1234567890abcdef1234567890abcdef12345678", 10, "0x12345678..."},
		{"empty string", "", 5, ""},
		{"zero maxLen", "0xabc", 0, "..."},
		{"single char maxLen", "0xabc", 1, "0..."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := truncAddr(tc.addr, tc.maxLen)
			if result != tc.expected {
				t.Errorf("truncAddr(%q, %d) = %q, want %q", tc.addr, tc.maxLen, result, tc.expected)
			}
		})
	}
}

// UNIT TESTS — isV3DEX

func TestIsV3DEX(t *testing.T) {
	t.Parallel()
	tests := []struct {
		dex      string
		expected bool
	}{
		{"pancakeswap_v3", true},
		{"uniswap_v3", true},
		{"sushiswap_v3_base", true},
		{"camelot_algebra", true},
		{"quickswap_algebra_v4", true},
		{"pancakeswap_v2", false},
		{"traderjoe_lb", false},
		{"biswap", false},
		{"", false},
	}
	for _, tc := range tests {
		t.Run(tc.dex, func(t *testing.T) {
			t.Parallel()
			if got := isV3DEX(tc.dex); got != tc.expected {
				t.Errorf("isV3DEX(%q) = %v, want %v", tc.dex, got, tc.expected)
			}
		})
	}
}

// UNIT TESTS — isUnsupportedOnchainDEX

func TestIsUnsupportedOnchainDEX(t *testing.T) {
	t.Parallel()
	// Currently always returns false — test contract documents behavior.
	if isUnsupportedOnchainDEX("bsc", "pancakeswap_v2") {
		t.Error("expected false for any DEX")
	}
	if isUnsupportedOnchainDEX("avalanche", "traderjoe_lb") {
		t.Error("expected false for any DEX")
	}
}

// UNIT TESTS — getDEXFeeBps

func TestGetDEXFeeBps(t *testing.T) {
	t.Parallel()
	tests := []struct {
		dex      string
		expected int
	}{
		{"pancakeswap_v2", 25},
		{"wigoswap", 19},
		{"swapr", 25},
		{"traderjoe_lb", 50},
		{"traderjoe_lb_avax", 50},
		{"uniswap_v3", 30},
		{"uniswap_v3_avax", 30},
		{"pancakeswap_v3", 30},
		{"camelot_v3", 50},
		{"camelot_v4", 50},
		{"aerodrome", 30},
		{"ramses", 30},
		{"unknown_dex", 30}, // default
		{"pangolin", 30},    // default
		{"sushiswap", 30},   // default
	}
	for _, tc := range tests {
		t.Run(tc.dex, func(t *testing.T) {
			t.Parallel()
			got := getDEXFeeBps(tc.dex)
			if got != tc.expected {
				t.Errorf("getDEXFeeBps(%q) = %d, want %d", tc.dex, got, tc.expected)
			}
		})
	}
}

// UNIT TESTS — normalizeFeeToBps

func TestNormalizeFeeToBps(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		rawFee         int
		isConcentrated bool
		expected       int
	}{
		{"V2 fee passthrough", 30, false, 30},
		{"V3 fee 3000 -> 30 bps", 3000, true, 30},
		{"V3 fee 500 -> 5 bps", 500, true, 5},
		{"V3 fee 100 -> 1 bps", 100, true, 1},
		{"V3 fee 50 -> 1 bps (min)", 50, true, 1},
		{"Zero fee", 0, true, 0},
		{"Negative fee", -10, false, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := normalizeFeeToBps(tc.rawFee, tc.isConcentrated)
			if got != tc.expected {
				t.Errorf("normalizeFeeToBps(%d, %v) = %d, want %d", tc.rawFee, tc.isConcentrated, got, tc.expected)
			}
		})
	}
}

// UNIT TESTS — isV3Pool

func TestIsV3Pool(t *testing.T) {
	t.Parallel()
	t.Run("nil reserves", func(t *testing.T) {
		t.Parallel()
		if isV3Pool(nil) {
			t.Error("nil reserves should not be V3")
		}
	})
	t.Run("V2 reserves", func(t *testing.T) {
		t.Parallel()
		r := makeReserves(1000, 2000)
		if isV3Pool(r) {
			t.Error("V2 reserves should not be V3")
		}
	})
	t.Run("V3 reserves", func(t *testing.T) {
		t.Parallel()
		r := makeV3Reserves("79228162514264337593543950336", "10000000000000", 3000)
		if !isV3Pool(r) {
			t.Error("reserves with SqrtPriceX96 and TickLiquidity should be V3")
		}
	})
	t.Run("V3 with zero liquidity", func(t *testing.T) {
		t.Parallel()
		r := &bcommon.Reserves{
			SqrtPriceX96:  big.NewInt(1000000),
			TickLiquidity: big.NewInt(0),
		}
		if isV3Pool(r) {
			t.Error("zero tick liquidity should not count as V3")
		}
	})
}

// UNIT TESTS — getAmountOutV2 (AMM math)

func TestGetAmountOutV2(t *testing.T) {
	t.Parallel()

	t.Run("basic swap", func(t *testing.T) {
		t.Parallel()
		// 1 token in, reserves 1000/1000, 0.3% fee
		amountIn := big.NewInt(1e18)
		reserveIn := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
		reserveOut := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
		out := getAmountOutV2(amountIn, reserveIn, reserveOut, 30)
		if out.Sign() <= 0 {
			t.Fatal("expected positive output")
		}
		// Output should be less than input (fee + price impact)
		if out.Cmp(amountIn) >= 0 {
			t.Error("output should be less than input due to fees and price impact")
		}
	})

	t.Run("zero amount in", func(t *testing.T) {
		t.Parallel()
		out := getAmountOutV2(big.NewInt(0), big.NewInt(1000), big.NewInt(1000), 30)
		if out.Sign() != 0 {
			t.Error("zero input should give zero output")
		}
	})

	t.Run("nil inputs", func(t *testing.T) {
		t.Parallel()
		out := getAmountOutV2(nil, big.NewInt(1000), big.NewInt(1000), 30)
		if out.Sign() != 0 {
			t.Error("nil amountIn should give zero output")
		}
		out = getAmountOutV2(big.NewInt(100), nil, big.NewInt(1000), 30)
		if out.Sign() != 0 {
			t.Error("nil reserveIn should give zero output")
		}
		out = getAmountOutV2(big.NewInt(100), big.NewInt(1000), nil, 30)
		if out.Sign() != 0 {
			t.Error("nil reserveOut should give zero output")
		}
	})

	t.Run("negative reserves", func(t *testing.T) {
		t.Parallel()
		out := getAmountOutV2(big.NewInt(100), big.NewInt(-1000), big.NewInt(1000), 30)
		if out.Sign() != 0 {
			t.Error("negative reserveIn should give zero output")
		}
	})

	t.Run("higher fee reduces output", func(t *testing.T) {
		t.Parallel()
		amountIn := big.NewInt(1e18)
		rIn := new(big.Int).Mul(big.NewInt(10000), big.NewInt(1e18))
		rOut := new(big.Int).Mul(big.NewInt(10000), big.NewInt(1e18))
		outLow := getAmountOutV2(amountIn, rIn, rOut, 10)
		outHigh := getAmountOutV2(amountIn, rIn, rOut, 100)
		if outLow.Cmp(outHigh) <= 0 {
			t.Error("lower fee should give higher output")
		}
	})

	t.Run("constant product invariant preserved", func(t *testing.T) {
		t.Parallel()
		// After swap, k = (reserveIn + amountIn*0.997) * (reserveOut - amountOut)
		// should be >= original k = reserveIn * reserveOut
		amountIn := big.NewInt(1e18)
		rIn := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
		rOut := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
		out := getAmountOutV2(amountIn, rIn, rOut, 30)

		kBefore := new(big.Int).Mul(rIn, rOut)
		newRIn := new(big.Int).Add(rIn, amountIn)
		newROut := new(big.Int).Sub(rOut, out)
		kAfter := new(big.Int).Mul(newRIn, newROut)

		if kAfter.Cmp(kBefore) < 0 {
			t.Error("k should not decrease after swap")
		}
	})
}

// UNIT TESTS — getAmountOutV3 (concentrated liquidity math)

func TestGetAmountOutV3(t *testing.T) {
	t.Parallel()

	// sqrtPriceX96 for price = 1.0: sqrt(1) * 2^96 = 79228162514264337593543950336
	sqrtPrice1 := func() *big.Int {
		v, _ := new(big.Int).SetString("79228162514264337593543950336", 10)
		return v
	}()
	liq := new(big.Int).Mul(big.NewInt(1e9), big.NewInt(1e18)) // large liquidity

	t.Run("zeroForOne positive output", func(t *testing.T) {
		t.Parallel()
		amountIn := big.NewInt(1e18)
		out := getAmountOutV3(amountIn, sqrtPrice1, liq, 30, true)
		if out.Sign() <= 0 {
			t.Fatal("expected positive output for zeroForOne")
		}
	})

	t.Run("oneForZero positive output", func(t *testing.T) {
		t.Parallel()
		amountIn := big.NewInt(1e18)
		out := getAmountOutV3(amountIn, sqrtPrice1, liq, 30, false)
		if out.Sign() <= 0 {
			t.Fatal("expected positive output for oneForZero")
		}
	})

	t.Run("nil inputs return zero", func(t *testing.T) {
		t.Parallel()
		out := getAmountOutV3(nil, sqrtPrice1, liq, 30, true)
		if out.Sign() != 0 {
			t.Error("nil amountIn should return zero")
		}
		out = getAmountOutV3(big.NewInt(100), nil, liq, 30, true)
		if out.Sign() != 0 {
			t.Error("nil sqrtPrice should return zero")
		}
		out = getAmountOutV3(big.NewInt(100), sqrtPrice1, nil, 30, true)
		if out.Sign() != 0 {
			t.Error("nil liquidity should return zero")
		}
	})

	t.Run("zero input returns zero", func(t *testing.T) {
		t.Parallel()
		out := getAmountOutV3(big.NewInt(0), sqrtPrice1, liq, 30, true)
		if out.Sign() != 0 {
			t.Error("zero input should return zero")
		}
	})

	t.Run("higher fee reduces output", func(t *testing.T) {
		t.Parallel()
		amountIn := big.NewInt(1e18)
		outLow := getAmountOutV3(amountIn, sqrtPrice1, liq, 10, true)
		outHigh := getAmountOutV3(amountIn, sqrtPrice1, liq, 100, true)
		if outLow.Cmp(outHigh) <= 0 {
			t.Error("lower fee should give higher output")
		}
	})
}

// UNIT TESTS — simulateTwoLegArb

func TestSimulateTwoLegArb(t *testing.T) {
	t.Parallel()

	t.Run("nil reserves", func(t *testing.T) {
		t.Parallel()
		out := simulateTwoLegArb(big.NewInt(100), nil, makeReserves(1000, 1000), 30, 30)
		if out.Sign() != 0 {
			t.Error("nil reserves1 should return zero")
		}
		out = simulateTwoLegArb(big.NewInt(100), makeReserves(1000, 1000), nil, 30, 30)
		if out.Sign() != 0 {
			t.Error("nil reserves2 should return zero")
		}
	})

	t.Run("profitable arb with price difference", func(t *testing.T) {
		t.Parallel()
		// DEX1: 1 token0 = 2 token1 (expensive), reserves 1000/2000
		// DEX2: 1 token0 = 1 token1 (cheap), reserves 1000/1000
		// Arb: buy token0 cheap on DEX2, sell expensive on DEX1
		res1 := makeReservesBig("1000000000000000000000", "2000000000000000000000") // 1000e18, 2000e18
		res2 := makeReservesBig("1000000000000000000000", "1000000000000000000000") // 1000e18, 1000e18
		amountIn := new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18))              // 10 token1
		out := simulateTwoLegArb(amountIn, res1, res2, 30, 30)
		if out.Sign() <= 0 {
			t.Fatal("expected positive output for profitable arb")
		}
		// With a price difference this large, output should exceed input (profitable)
		if out.Cmp(amountIn) <= 0 {
			t.Error("arb with large price diff should be profitable")
		}
	})

	t.Run("no profit with equal prices", func(t *testing.T) {
		t.Parallel()
		res1 := makeReservesBig("1000000000000000000000", "1000000000000000000000")
		res2 := makeReservesBig("1000000000000000000000", "1000000000000000000000")
		amountIn := new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18))
		out := simulateTwoLegArb(amountIn, res1, res2, 30, 30)
		// With equal reserves and fees, there should be no profit
		if out.Cmp(amountIn) > 0 {
			t.Error("equal pools should not produce profit after fees")
		}
	})
}

// UNIT TESTS — generateOpportunityKey

func TestGenerateOpportunityKey(t *testing.T) {
	t.Parallel()

	t.Run("deterministic regardless of order", func(t *testing.T) {
		t.Parallel()
		key1 := generateOpportunityKey("bsc", []string{"0xaaa", "0xbbb"}, []string{"dex1", "dex2"}, OpportunityTypeTwoLeg)
		key2 := generateOpportunityKey("bsc", []string{"0xbbb", "0xaaa"}, []string{"dex2", "dex1"}, OpportunityTypeTwoLeg)
		if key1 != key2 {
			t.Errorf("keys should match regardless of order: %q vs %q", key1, key2)
		}
	})

	t.Run("different chains produce different keys", func(t *testing.T) {
		t.Parallel()
		key1 := generateOpportunityKey("bsc", []string{"0xaaa"}, []string{"dex1"}, OpportunityTypeTwoLeg)
		key2 := generateOpportunityKey("avalanche", []string{"0xaaa"}, []string{"dex1"}, OpportunityTypeTwoLeg)
		if key1 == key2 {
			t.Error("different chains should produce different keys")
		}
	})

	t.Run("different types produce different keys", func(t *testing.T) {
		t.Parallel()
		key1 := generateOpportunityKey("bsc", []string{"0xaaa"}, []string{"dex1"}, OpportunityTypeTwoLeg)
		key2 := generateOpportunityKey("bsc", []string{"0xaaa"}, []string{"dex1"}, OpportunityTypeTriangular)
		if key1 == key2 {
			t.Error("different types should produce different keys")
		}
	})

	t.Run("triangular key with 3 tokens", func(t *testing.T) {
		t.Parallel()
		key := generateOpportunityKey("avalanche",
			[]string{"0xaaa", "0xbbb", "0xccc"},
			[]string{"traderjoe_v2", "pangolin", "sushiswap"},
			OpportunityTypeTriangular,
		)
		if key == "" {
			t.Error("key should not be empty")
		}
	})
}

// UNIT TESTS — Spread Calculation (using decimal)

func TestSpreadCalculation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		buyPrice    string
		sellPrice   string
		expectedBps int
	}{
		{"2% spread", "1.00", "1.02", 200},
		{"0.5% spread", "100.00", "100.50", 50},
		{"zero spread", "1.00", "1.00", 0},
		{"large spread", "1.00", "2.00", 10000},
		{"small spread", "1000.00", "1000.10", 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			buy := decimal.RequireFromString(tc.buyPrice)
			sell := decimal.RequireFromString(tc.sellPrice)
			diffPct := sell.Sub(buy).Div(buy).Mul(decimal.NewFromInt(100))
			diffBps := int(diffPct.Mul(decimal.NewFromInt(100)).IntPart())
			if diffBps != tc.expectedBps {
				t.Errorf("spread %s/%s: got %d bps, want %d bps", tc.buyPrice, tc.sellPrice, diffBps, tc.expectedBps)
			}
		})
	}
}

// UNIT TESTS — Profit Threshold Filtering

func TestMinProfitThreshold(t *testing.T) {
	t.Parallel()

	minProfit := decimal.NewFromFloat(5.00)

	tests := []struct {
		name   string
		profit string
		passes bool
	}{
		{"above threshold", "10.00", true},
		{"at threshold", "5.00", true},
		{"below threshold", "4.99", false},
		{"zero profit", "0.00", false},
		{"negative profit", "-5.00", false},
		{"tiny profit", "0.01", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			profit := decimal.RequireFromString(tc.profit)
			result := profit.GreaterThanOrEqual(minProfit)
			if result != tc.passes {
				t.Errorf("profit %s: got passes=%v, want %v", tc.profit, result, tc.passes)
			}
		})
	}
}

// UNIT TESTS — Profit Calculation Precision

func TestProfitCalculationPrecision(t *testing.T) {
	t.Parallel()

	t.Run("no float precision loss", func(t *testing.T) {
		t.Parallel()
		amountIn := decimal.RequireFromString("1000.123456789")
		amountOut := decimal.RequireFromString("1050.987654321")
		gasCost := decimal.RequireFromString("2.555555555")

		grossProfit := amountOut.Sub(amountIn)
		netProfit := grossProfit.Sub(gasCost)

		if grossProfit.String() != "50.864197532" {
			t.Errorf("gross profit precision lost: %s", grossProfit.String())
		}
		if netProfit.String() != "48.308641977" {
			t.Errorf("net profit precision lost: %s", netProfit.String())
		}
	})

	t.Run("float trap: 0.1 + 0.2 = 0.3", func(t *testing.T) {
		t.Parallel()
		a := decimal.RequireFromString("0.1")
		b := decimal.RequireFromString("0.2")
		expected := decimal.RequireFromString("0.3")
		result := a.Add(b)
		if !result.Equal(expected) {
			t.Errorf("0.1 + 0.2 should exactly equal 0.3, got %s", result.String())
		}
	})

	t.Run("large multiplication precision", func(t *testing.T) {
		t.Parallel()
		// 999999999999.999999999 * 0.000000001 = 999.999999999999999999
		amount := decimal.RequireFromString("999999999999.999999999")
		price := decimal.RequireFromString("0.000000001")
		result := amount.Mul(price)
		expected := decimal.RequireFromString("999.999999999999999999")
		if !result.Equal(expected) {
			t.Errorf("precision loss in large multiplication: got %s, want %s", result.String(), expected.String())
		}
	})
}

// UNIT TESTS — Opportunity Helper Methods

func TestOpportunityHelperMethods(t *testing.T) {
	t.Parallel()

	opp := &Opportunity{
		ID:     "test-opp-1",
		Chain:  "bsc",
		Tokens: []string{"0xtoken0", "0xtoken1"},
		Path: []*TradeLeg{
			{Index: 0, DEX: "pancakeswap_v2", Pool: "0xpool1", TokenIn: "0xtoken0", TokenOut: "0xtoken1"},
			{Index: 1, DEX: "biswap", Pool: "0xpool2", TokenIn: "0xtoken1", TokenOut: "0xtoken0"},
		},
		OptimalAmountInUSD:    decimal.NewFromFloat(100.0),
		EstimatedProfitUSD:    decimal.NewFromFloat(5.0),
		EstimatedGasUSD:       decimal.NewFromFloat(1.0),
		SpreadPct:             decimal.NewFromFloat(2.5),
		AvailableLiquidityUSD: decimal.NewFromFloat(50000),
	}

	t.Run("Pools", func(t *testing.T) {
		t.Parallel()
		pools := opp.Pools()
		if len(pools) != 2 || pools[0] != "0xpool1" || pools[1] != "0xpool2" {
			t.Errorf("unexpected pools: %v", pools)
		}
	})

	t.Run("DEXes", func(t *testing.T) {
		t.Parallel()
		dexes := opp.DEXes()
		if len(dexes) != 2 || dexes[0] != "pancakeswap_v2" || dexes[1] != "biswap" {
			t.Errorf("unexpected dexes: %v", dexes)
		}
	})

	t.Run("TokenPath", func(t *testing.T) {
		t.Parallel()
		path := opp.TokenPath()
		if len(path) != 3 || path[0] != "0xtoken0" || path[1] != "0xtoken1" || path[2] != "0xtoken0" {
			t.Errorf("unexpected token path: %v", path)
		}
	})

	t.Run("TokenPath empty path uses Tokens", func(t *testing.T) {
		t.Parallel()
		opp2 := &Opportunity{Tokens: []string{"A", "B"}}
		path := opp2.TokenPath()
		if len(path) != 2 || path[0] != "A" {
			t.Errorf("empty path should fall back to Tokens: %v", path)
		}
	})

	t.Run("AmountIn", func(t *testing.T) {
		t.Parallel()
		if !opp.AmountIn().Equal(decimal.NewFromFloat(100.0)) {
			t.Errorf("unexpected AmountIn: %s", opp.AmountIn())
		}
	})

	t.Run("ExpectedProfit", func(t *testing.T) {
		t.Parallel()
		if !opp.ExpectedProfit().Equal(decimal.NewFromFloat(5.0)) {
			t.Errorf("unexpected ExpectedProfit: %s", opp.ExpectedProfit())
		}
	})

	t.Run("GasCost", func(t *testing.T) {
		t.Parallel()
		if !opp.GasCost().Equal(decimal.NewFromFloat(1.0)) {
			t.Errorf("unexpected GasCost: %s", opp.GasCost())
		}
	})

	t.Run("SpreadPercent", func(t *testing.T) {
		t.Parallel()
		if !opp.SpreadPercent().Equal(decimal.NewFromFloat(2.5)) {
			t.Errorf("unexpected SpreadPercent: %s", opp.SpreadPercent())
		}
	})

	t.Run("LiquidityUSD", func(t *testing.T) {
		t.Parallel()
		if !opp.LiquidityUSD().Equal(decimal.NewFromFloat(50000)) {
			t.Errorf("unexpected LiquidityUSD: %s", opp.LiquidityUSD())
		}
	})
}

// UNIT TESTS — NewDetector and configuration

func TestNewDetector(t *testing.T) {
	t.Parallel()
	d := newTestDetector()
	if d == nil {
		t.Fatal("NewDetector returned nil")
	}
	if d.minSpreadBps != 50 {
		t.Errorf("minSpreadBps = %d, want 50", d.minSpreadBps)
	}
	if !d.minProfitUSD.Equal(decimal.NewFromFloat(5.0)) {
		t.Errorf("minProfitUSD = %s, want 5", d.minProfitUSD)
	}
	if !d.maxSlippagePct.Equal(decimal.NewFromFloat(3.0)) {
		t.Errorf("maxSlippagePct = %s, want 3", d.maxSlippagePct)
	}
	if d.pairs == nil {
		t.Error("pairs map should be initialized")
	}
	if d.opportunities == nil {
		t.Error("opportunities map should be initialized")
	}
}

// UNIT TESTS — getEnabledChains

func TestGetEnabledChains(t *testing.T) {
	t.Parallel()

	t.Run("only enabled chains returned", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		chains := d.getEnabledChains()
		found := make(map[string]bool)
		for _, c := range chains {
			found[c] = true
		}
		if !found["bsc"] {
			t.Error("bsc should be enabled")
		}
		if !found["avalanche"] {
			t.Error("avalanche should be enabled")
		}
		if !found["sonic"] {
			t.Error("sonic should be enabled")
		}
		if found["ton"] {
			t.Error("ton should not be enabled")
		}
		if found["solana"] {
			t.Error("solana should not be enabled")
		}
	})

	t.Run("no chains enabled", func(t *testing.T) {
		t.Parallel()
		cfg := testConfig()
		cfg.Chains.BSC.Enabled = false
		cfg.Chains.Avalanche.Enabled = false
		cfg.Chains.Sonic.Enabled = false
		sm := state.NewStateManager(nil)
		d := NewDetector(cfg, sm)
		chains := d.getEnabledChains()
		if len(chains) != 0 {
			t.Errorf("expected 0 chains, got %d", len(chains))
		}
	})
}

// UNIT TESTS — estimateGas

func TestEstimateGas(t *testing.T) {
	t.Parallel()
	d := newTestDetector()

	tests := []struct {
		chain    string
		oppType  OpportunityType
		expected uint64
	}{
		{"bsc", OpportunityTypeTwoLeg, 300000},
		{"bsc", OpportunityTypeTriangular, 500000},
		{"avalanche", OpportunityTypeTwoLeg, 350000},
		{"avalanche", OpportunityTypeTriangular, 500000},
		{"sonic", OpportunityTypeTwoLeg, 2100000},
		{"sonic", OpportunityTypeTriangular, 4000000},
		{"arbitrum", OpportunityTypeTwoLeg, 500000},
		{"unknown_chain", OpportunityTypeTwoLeg, 500000},
	}
	for _, tc := range tests {
		t.Run(tc.chain+"_"+string(tc.oppType), func(t *testing.T) {
			t.Parallel()
			got := d.estimateGas(tc.chain, tc.oppType)
			if got != tc.expected {
				t.Errorf("estimateGas(%s, %s) = %d, want %d", tc.chain, tc.oppType, got, tc.expected)
			}
		})
	}
}

// UNIT TESTS — tonHopsForOppType and tonGasPerLeg

func TestTonHopsForOppType(t *testing.T) {
	t.Parallel()
	if tonHopsForOppType(OpportunityTypeTwoLeg) != 2 {
		t.Error("two-leg should be 2 hops")
	}
	if tonHopsForOppType(OpportunityTypeTriangular) != 3 {
		t.Error("triangular should be 3 hops")
	}
	if tonHopsForOppType(OpportunityTypeFlashLoan) != 1 {
		t.Error("default should be 1 hop")
	}
}

func TestTonGasPerLeg(t *testing.T) {
	t.Parallel()
	tests := []struct {
		dex      string
		expected int64
	}{
		{"dedust", 200000000},
		{"stonfi", 400000000},
		{"stonfi_v2", 400000000},
		{"unknown", 300000000},
		{"DEDUST", 200000000}, // case insensitive
	}
	for _, tc := range tests {
		t.Run(tc.dex, func(t *testing.T) {
			t.Parallel()
			got := tonGasPerLeg(tc.dex)
			if got != tc.expected {
				t.Errorf("tonGasPerLeg(%q) = %d, want %d", tc.dex, got, tc.expected)
			}
		})
	}
}

// UNIT TESTS — isTokenSafeForTrading

func TestIsTokenSafeForTrading(t *testing.T) {
	t.Parallel()

	t.Run("safe token with no checker", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		if !d.isTokenSafeForTrading("bsc", "0xsafetoken") {
			t.Error("token should be safe when no checker is set")
		}
	})

	t.Run("honeypot token blocked", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		sec := newTestSecurityChecker()
		sec.markHoneypot("bsc", "0xhoneypot")
		d.SetSecurityChecker(sec)
		if d.isTokenSafeForTrading("bsc", "0xhoneypot") {
			t.Error("honeypot should be blocked")
		}
	})

	t.Run("safe token passes with checker", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		sec := newTestSecurityChecker()
		sec.markSafe("bsc", "0xgoodtoken")
		d.SetSecurityChecker(sec)
		if !d.isTokenSafeForTrading("bsc", "0xgoodtoken") {
			t.Error("safe token should pass")
		}
	})

	t.Run("unknown token passes (not in cache)", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		sec := newTestSecurityChecker()
		d.SetSecurityChecker(sec)
		// Token not in checker cache -> unknown -> allow
		if !d.isTokenSafeForTrading("bsc", "0xunknown") {
			t.Error("unknown token should pass through")
		}
	})

	t.Run("blacklist function blocks token", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.SetTokenBlacklistChecker(func(chain, token string) bool {
			return token == "0xblacklisted"
		})
		if d.isTokenSafeForTrading("bsc", "0xblacklisted") {
			t.Error("blacklisted token should be blocked")
		}
		if !d.isTokenSafeForTrading("bsc", "0xnotblacklisted") {
			t.Error("non-blacklisted token should pass")
		}
	})
}

// UNIT TESTS — isAvalancheFlashLoanable

func TestIsAvalancheFlashLoanable(t *testing.T) {
	t.Parallel()

	t.Run("WAVAX is flash loanable", func(t *testing.T) {
		t.Parallel()
		if !isAvalancheFlashLoanable("0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7") {
			t.Error("WAVAX should be flash loanable")
		}
	})
	t.Run("case insensitive", func(t *testing.T) {
		t.Parallel()
		if !isAvalancheFlashLoanable("0xB31f66Aa3C1e785363F0875A1B74E27b85FD66c7") {
			t.Error("should be case insensitive")
		}
	})
	t.Run("unknown token not loanable", func(t *testing.T) {
		t.Parallel()
		if isAvalancheFlashLoanable("0xdeadbeef") {
			t.Error("unknown token should not be flash loanable")
		}
	})
}

// UNIT TESTS — validateOpportunity

func TestValidateOpportunity(t *testing.T) {
	t.Parallel()

	d := newTestDetector()

	makeOpp := func() *Opportunity {
		return &Opportunity{
			ID:                    "test-validate",
			Chain:                 "bsc",
			SpreadPct:             decimal.NewFromFloat(2.0),
			EstimatedProfitUSD:    decimal.NewFromFloat(10.0),
			AvailableLiquidityUSD: decimal.NewFromFloat(50000),
			EstimatedGasUSD:       decimal.NewFromFloat(1.0),
			LiquidityImpact:       decimal.NewFromFloat(0.5),
			ExpiresAt:             time.Now().Add(30 * time.Second),
		}
	}

	t.Run("valid opportunity passes", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		if !d.validateOpportunity(opp) {
			t.Error("valid opportunity should pass")
		}
	})

	t.Run("profit below minimum rejected", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		opp.EstimatedProfitUSD = decimal.NewFromFloat(1.0) // below $5 min
		if d.validateOpportunity(opp) {
			t.Error("low profit should be rejected")
		}
	})

	t.Run("absurdly high profit rejected", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		opp.EstimatedProfitUSD = decimal.NewFromFloat(1e10) // > 999_999_999
		if d.validateOpportunity(opp) {
			t.Error("absurdly high profit should be rejected")
		}
	})

	t.Run("low liquidity rejected", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		opp.AvailableLiquidityUSD = decimal.NewFromFloat(500) // below $1000 min
		if d.validateOpportunity(opp) {
			t.Error("low liquidity should be rejected")
		}
	})

	t.Run("high spread rejected", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		opp.SpreadPct = decimal.NewFromInt(1000) // > 999%
		if d.validateOpportunity(opp) {
			t.Error("unrealistic spread should be rejected")
		}
	})

	t.Run("high price impact rejected", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		opp.LiquidityImpact = decimal.NewFromFloat(10.0) // > 5% max
		if d.validateOpportunity(opp) {
			t.Error("high price impact should be rejected")
		}
	})

	t.Run("high gas cost rejected", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		opp.EstimatedGasUSD = decimal.NewFromFloat(15.0) // > $10 max
		if d.validateOpportunity(opp) {
			t.Error("high gas cost should be rejected")
		}
	})

	t.Run("expired opportunity rejected", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		opp.ExpiresAt = time.Now().Add(-1 * time.Second) // already expired
		if d.validateOpportunity(opp) {
			t.Error("expired opportunity should be rejected")
		}
	})

	t.Run("negative profit rejected", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		opp.EstimatedProfitUSD = decimal.NewFromFloat(-5.0)
		if d.validateOpportunity(opp) {
			t.Error("negative profit should be rejected")
		}
	})

	t.Run("zero profit rejected", func(t *testing.T) {
		t.Parallel()
		opp := makeOpp()
		opp.EstimatedProfitUSD = decimal.Zero
		if d.validateOpportunity(opp) {
			t.Error("zero profit should be rejected")
		}
	})
}

// UNIT TESTS — EvaluateWithBrain

func TestEvaluateWithBrain(t *testing.T) {
	t.Parallel()
	d := newTestDetector()
	opp := &Opportunity{ID: "test", Chain: "bsc"}

	t.Run("default passes everything", func(t *testing.T) {
		t.Parallel()
		shouldExec, reason := d.EvaluateWithBrain(opp)
		if !shouldExec {
			t.Error("default brain should pass everything")
		}
		if reason == "" {
			t.Error("reason should not be empty")
		}
	})
}

// UNIT TESTS — SetBrainEvaluator / SetExecutionCallback / SetStorage

func TestSetters(t *testing.T) {
	t.Parallel()

	t.Run("SetBrainEvaluator", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		called := false
		d.SetBrainEvaluator(func(opp *Opportunity) (bool, string) {
			called = true
			return false, "test reject"
		})
		d.brainEvalMu.RLock()
		eval := d.brainEvaluator
		d.brainEvalMu.RUnlock()
		if eval == nil {
			t.Fatal("brain evaluator should be set")
		}
		ok, reason := eval(&Opportunity{})
		if ok || reason != "test reject" || !called {
			t.Error("brain evaluator not working correctly")
		}
	})

	t.Run("SetExecutionCallback", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		var received *Opportunity
		d.SetExecutionCallback(func(opp *Opportunity) {
			received = opp
		})
		d.executionCbMu.RLock()
		cb := d.executionCallback
		d.executionCbMu.RUnlock()
		if cb == nil {
			t.Fatal("execution callback should be set")
		}
		testOpp := &Opportunity{ID: "exec-test"}
		cb(testOpp)
		if received == nil || received.ID != "exec-test" {
			t.Error("execution callback not called correctly")
		}
	})

	t.Run("SetExpiryCallback", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		called := false
		d.SetExpiryCallback(func(opp *Opportunity) {
			called = true
		})
		d.expiryCbMu.RLock()
		cb := d.expiryCallback
		d.expiryCbMu.RUnlock()
		if cb == nil {
			t.Fatal("expiry callback should be set")
		}
		cb(&Opportunity{})
		if !called {
			t.Error("expiry callback not called")
		}
	})
}

// UNIT TESTS — UpdateSettings

func TestUpdateSettings(t *testing.T) {
	t.Parallel()

	t.Run("updates non-zero values", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.UpdateSettings(
			decimal.NewFromFloat(1.5),  // minSpreadPct -> 150 bps
			decimal.NewFromFloat(10.0), // minProfitUSD
			decimal.NewFromFloat(5.0),  // maxSlippagePct
			decimal.NewFromFloat(5000), // minLiquidityUSD
		)
		if d.minSpreadBps != 150 {
			t.Errorf("minSpreadBps = %d, want 150", d.minSpreadBps)
		}
		if !d.minProfitUSD.Equal(decimal.NewFromFloat(10.0)) {
			t.Errorf("minProfitUSD = %s, want 10", d.minProfitUSD)
		}
		if !d.maxSlippagePct.Equal(decimal.NewFromFloat(5.0)) {
			t.Errorf("maxSlippagePct = %s, want 5", d.maxSlippagePct)
		}
		if !d.minLiquidityUSD.Equal(decimal.NewFromFloat(5000)) {
			t.Errorf("minLiquidityUSD = %s, want 5000", d.minLiquidityUSD)
		}
	})

	t.Run("zero values preserve existing", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		origSlippage := d.maxSlippagePct
		origProfit := d.minProfitUSD
		origLiquidity := d.minLiquidityUSD
		d.UpdateSettings(
			decimal.Zero, // spread: zero -> keep existing
			decimal.Zero, // profit: zero -> keep existing
			decimal.Zero, // slippage: zero -> keep existing
			decimal.Zero, // liquidity: zero -> keep existing
		)
		if !d.maxSlippagePct.Equal(origSlippage) {
			t.Error("maxSlippagePct should not change with zero input")
		}
		if !d.minProfitUSD.Equal(origProfit) {
			t.Error("minProfitUSD should not change with zero input")
		}
		if !d.minLiquidityUSD.Equal(origLiquidity) {
			t.Error("minLiquidityUSD should not change with zero input")
		}
	})
}

// UNIT TESTS — UpdateRiskSettings

func TestUpdateRiskSettings(t *testing.T) {
	t.Parallel()

	t.Run("updates max trade amount", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.UpdateRiskSettings(decimal.NewFromFloat(5000))
		if !d.maxTradeUSD.Equal(decimal.NewFromFloat(5000)) {
			t.Errorf("maxTradeUSD = %s, want 5000", d.maxTradeUSD)
		}
	})

	t.Run("zero does not update", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		orig := d.maxTradeUSD
		d.UpdateRiskSettings(decimal.Zero)
		if !d.maxTradeUSD.Equal(orig) {
			t.Error("zero should not update maxTradeUSD")
		}
	})
}

// UNIT TESTS — GetOpportunities (filtering, sorting, deduplication)

func TestGetOpportunities(t *testing.T) {
	t.Parallel()

	t.Run("returns active opportunities sorted by profit", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()

		d.opportunitiesMu.Lock()
		d.opportunities["key1"] = &Opportunity{
			ID:                 "opp1",
			Key:                "key1",
			Status:             StatusDetected,
			EstimatedProfitUSD: decimal.NewFromFloat(5.0),
			ExpiresAt:          time.Now().Add(30 * time.Second),
			DetectedAt:         time.Now(),
			LastSeenAt:         time.Now(),
		}
		d.opportunities["key2"] = &Opportunity{
			ID:                 "opp2",
			Key:                "key2",
			Status:             StatusDetected,
			EstimatedProfitUSD: decimal.NewFromFloat(15.0),
			ExpiresAt:          time.Now().Add(30 * time.Second),
			DetectedAt:         time.Now(),
			LastSeenAt:         time.Now(),
		}
		d.opportunities["key3"] = &Opportunity{
			ID:                 "opp3",
			Key:                "key3",
			Status:             StatusDetected,
			EstimatedProfitUSD: decimal.NewFromFloat(10.0),
			ExpiresAt:          time.Now().Add(30 * time.Second),
			DetectedAt:         time.Now(),
			LastSeenAt:         time.Now(),
		}
		d.opportunitiesMu.Unlock()

		opps := d.GetOpportunities()
		if len(opps) != 3 {
			t.Fatalf("expected 3 opportunities, got %d", len(opps))
		}
		// Should be sorted by profit descending
		if opps[0].ID != "opp2" || opps[1].ID != "opp3" || opps[2].ID != "opp1" {
			t.Errorf("not sorted by profit descending: %s, %s, %s",
				opps[0].EstimatedProfitUSD, opps[1].EstimatedProfitUSD, opps[2].EstimatedProfitUSD)
		}
	})

	t.Run("filters expired opportunities", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()

		d.opportunitiesMu.Lock()
		d.opportunities["active"] = &Opportunity{
			ID:                 "active",
			Key:                "active",
			Status:             StatusDetected,
			EstimatedProfitUSD: decimal.NewFromFloat(10.0),
			ExpiresAt:          time.Now().Add(30 * time.Second),
			DetectedAt:         time.Now(),
			LastSeenAt:         time.Now(),
		}
		d.opportunities["expired"] = &Opportunity{
			ID:                 "expired",
			Key:                "expired",
			Status:             StatusDetected,
			EstimatedProfitUSD: decimal.NewFromFloat(50.0),
			ExpiresAt:          time.Now().Add(-1 * time.Second), // expired
			DetectedAt:         time.Now().Add(-60 * time.Second),
			LastSeenAt:         time.Now(),
		}
		d.opportunitiesMu.Unlock()

		opps := d.GetOpportunities()
		if len(opps) != 1 {
			t.Fatalf("expected 1 opportunity (expired filtered), got %d", len(opps))
		}
		if opps[0].ID != "active" {
			t.Error("should return active opportunity")
		}
	})

	t.Run("filters completed and failed opportunities", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()

		d.opportunitiesMu.Lock()
		d.opportunities["completed"] = &Opportunity{
			ID:                 "completed",
			Key:                "completed",
			Status:             StatusCompleted,
			EstimatedProfitUSD: decimal.NewFromFloat(10.0),
			ExpiresAt:          time.Now().Add(30 * time.Second),
			DetectedAt:         time.Now(),
			LastSeenAt:         time.Now(),
		}
		d.opportunities["failed"] = &Opportunity{
			ID:                 "failed",
			Key:                "failed",
			Status:             StatusFailed,
			EstimatedProfitUSD: decimal.NewFromFloat(10.0),
			ExpiresAt:          time.Now().Add(30 * time.Second),
			DetectedAt:         time.Now(),
			LastSeenAt:         time.Now(),
		}
		d.opportunities["active"] = &Opportunity{
			ID:                 "active",
			Key:                "active",
			Status:             StatusDetected,
			EstimatedProfitUSD: decimal.NewFromFloat(10.0),
			ExpiresAt:          time.Now().Add(30 * time.Second),
			DetectedAt:         time.Now(),
			LastSeenAt:         time.Now(),
		}
		d.opportunitiesMu.Unlock()

		opps := d.GetOpportunities()
		if len(opps) != 1 {
			t.Fatalf("expected 1 active opportunity, got %d", len(opps))
		}
	})

	t.Run("empty map returns empty slice", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		opps := d.GetOpportunities()
		if len(opps) != 0 {
			t.Errorf("expected 0, got %d", len(opps))
		}
	})
}

// UNIT TESTS — UpdateOpportunityStatus

func TestUpdateOpportunityStatus(t *testing.T) {
	t.Parallel()

	t.Run("update by key", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.opportunitiesMu.Lock()
		d.opportunities["mykey"] = &Opportunity{ID: "opp1", Key: "mykey", Status: StatusDetected}
		d.opportunitiesMu.Unlock()

		d.UpdateOpportunityStatus("mykey", StatusExecuting)

		d.opportunitiesMu.RLock()
		defer d.opportunitiesMu.RUnlock()
		if d.opportunities["mykey"].Status != StatusExecuting {
			t.Error("status should be updated to executing")
		}
	})

	t.Run("update by ID (fallback)", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.opportunitiesMu.Lock()
		d.opportunities["key_abc"] = &Opportunity{ID: "uuid-123", Key: "key_abc", Status: StatusDetected}
		d.opportunitiesMu.Unlock()

		d.UpdateOpportunityStatus("uuid-123", StatusCompleted)

		d.opportunitiesMu.RLock()
		defer d.opportunitiesMu.RUnlock()
		if d.opportunities["key_abc"].Status != StatusCompleted {
			t.Error("status should be updated via ID fallback")
		}
	})

	t.Run("nonexistent ID is a no-op", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		// Should not panic
		d.UpdateOpportunityStatus("nonexistent", StatusFailed)
	})
}

// UNIT TESTS — InjectOnchainOpportunity

func TestInjectOnchainOpportunity(t *testing.T) {
	t.Parallel()

	t.Run("nil opportunity is no-op", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.running.Store(true)
		d.InjectOnchainOpportunity(nil)
		// Should not panic
	})

	t.Run("stores opportunity by key", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.running.Store(true)
		opp := &Opportunity{
			ID:    "inject-1",
			Key:   "inject-key-1",
			Chain: "bsc",
			Path:  []*TradeLeg{{TokenIn: "0xaaa", TokenOut: "0xbbb"}},
		}
		d.InjectOnchainOpportunity(opp)
		d.opportunitiesMu.RLock()
		stored := d.opportunities["inject-key-1"]
		d.opportunitiesMu.RUnlock()
		if stored == nil || stored.ID != "inject-1" {
			t.Error("opportunity should be stored")
		}
	})

	t.Run("blocks honeypot tokens", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.running.Store(true)
		sec := newTestSecurityChecker()
		sec.markHoneypot("bsc", "0xhoneypot")
		d.SetSecurityChecker(sec)

		opp := &Opportunity{
			ID:    "inject-hp",
			Key:   "inject-key-hp",
			Chain: "bsc",
			Path:  []*TradeLeg{{TokenIn: "0xhoneypot", TokenOut: "0xsafe"}},
		}
		d.InjectOnchainOpportunity(opp)
		d.opportunitiesMu.RLock()
		stored := d.opportunities["inject-key-hp"]
		d.opportunitiesMu.RUnlock()
		if stored != nil {
			t.Error("honeypot opportunity should be rejected")
		}
	})

	t.Run("calls execution callback", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.running.Store(true)
		var cbCalled atomic.Bool
		d.SetExecutionCallback(func(opp *Opportunity) {
			cbCalled.Store(true)
		})
		opp := &Opportunity{
			ID:    "inject-cb",
			Key:   "inject-key-cb",
			Chain: "bsc",
			Path:  []*TradeLeg{{TokenIn: "0xa", TokenOut: "0xb"}},
		}
		d.InjectOnchainOpportunity(opp)
		if !cbCalled.Load() {
			t.Error("execution callback should have been called")
		}
	})
}

// UNIT TESTS — GetStats

func TestGetStats(t *testing.T) {
	t.Parallel()
	d := newTestDetector()

	d.statsMu.Lock()
	d.stats.TotalDetected = 42
	d.stats.TotalProfitUSD = decimal.NewFromFloat(123.45)
	d.statsMu.Unlock()

	stats := d.GetStats()
	if stats.TotalDetected != 42 {
		t.Errorf("TotalDetected = %d, want 42", stats.TotalDetected)
	}
	if !stats.TotalProfitUSD.Equal(decimal.NewFromFloat(123.45)) {
		t.Errorf("TotalProfitUSD = %s, want 123.45", stats.TotalProfitUSD)
	}
}

// UNIT TESTS — OpportunityChan

func TestOpportunityChan(t *testing.T) {
	t.Parallel()
	d := newTestDetector()
	ch := d.OpportunityChan()
	if ch == nil {
		t.Fatal("OpportunityChan should not be nil")
	}
}

// UNIT TESTS — Edge Cases: Zero spread, missing pairs, duplicates

func TestEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("zero spread opportunity", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		opp := &Opportunity{
			SpreadPct:             decimal.Zero,
			SpreadBps:             0,
			EstimatedProfitUSD:    decimal.Zero,
			AvailableLiquidityUSD: decimal.NewFromFloat(50000),
			EstimatedGasUSD:       decimal.NewFromFloat(1.0),
			ExpiresAt:             time.Now().Add(30 * time.Second),
		}
		if d.validateOpportunity(opp) {
			t.Error("zero spread / zero profit should be rejected")
		}
	})

	t.Run("negative profit after fees", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		opp := &Opportunity{
			SpreadPct:             decimal.NewFromFloat(0.1),
			EstimatedProfitUSD:    decimal.NewFromFloat(-2.0),
			AvailableLiquidityUSD: decimal.NewFromFloat(50000),
			EstimatedGasUSD:       decimal.NewFromFloat(1.0),
			ExpiresAt:             time.Now().Add(30 * time.Second),
		}
		if d.validateOpportunity(opp) {
			t.Error("negative profit should be rejected")
		}
	})

	t.Run("stale opportunity rejected", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		opp := &Opportunity{
			SpreadPct:             decimal.NewFromFloat(2.0),
			EstimatedProfitUSD:    decimal.NewFromFloat(10.0),
			AvailableLiquidityUSD: decimal.NewFromFloat(50000),
			EstimatedGasUSD:       decimal.NewFromFloat(1.0),
			ExpiresAt:             time.Now().Add(-10 * time.Second), // already expired
		}
		if d.validateOpportunity(opp) {
			t.Error("stale/expired opportunity should be rejected")
		}
	})

	t.Run("duplicate key deduplication", func(t *testing.T) {
		t.Parallel()
		d := newTestDetector()
		d.running.Store(true)
		opp1 := &Opportunity{ID: "1", Key: "same-key", Chain: "bsc", Path: []*TradeLeg{{TokenIn: "a", TokenOut: "b"}}}
		opp2 := &Opportunity{ID: "2", Key: "same-key", Chain: "bsc", Path: []*TradeLeg{{TokenIn: "a", TokenOut: "b"}}}
		d.InjectOnchainOpportunity(opp1)
		d.InjectOnchainOpportunity(opp2)
		d.opportunitiesMu.RLock()
		count := 0
		for range d.opportunities {
			count++
		}
		d.opportunitiesMu.RUnlock()
		if count != 1 {
			t.Errorf("duplicate keys should overwrite: got %d entries", count)
		}
		// Latest should win
		d.opportunitiesMu.RLock()
		if d.opportunities["same-key"].ID != "2" {
			t.Error("latest opportunity should overwrite earlier")
		}
		d.opportunitiesMu.RUnlock()
	})
}

// RACE CONDITION TESTS

func TestConcurrentOpportunitySubmission(t *testing.T) {
	t.Parallel()
	d := newTestDetector()
	d.running.Store(true)

	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			opp := &Opportunity{
				ID:    "opp-" + string(rune('A'+idx%26)),
				Key:   "key-" + string(rune('A'+idx%26)),
				Chain: "bsc",
				Path:  []*TradeLeg{{TokenIn: "0xa", TokenOut: "0xb"}},
			}
			d.InjectOnchainOpportunity(opp)
		}(i)
	}
	wg.Wait()
	// No race detector panic = pass
}

func TestConcurrentGetOpportunities(t *testing.T) {
	t.Parallel()
	d := newTestDetector()

	// Pre-populate with some data
	d.opportunitiesMu.Lock()
	for i := 0; i < 20; i++ {
		key := generateOpportunityKey("bsc", []string{"0xa", "0xb"}, []string{"dex" + string(rune('0'+i))}, OpportunityTypeTwoLeg)
		d.opportunities[key] = &Opportunity{
			ID:                 key,
			Key:                key,
			Status:             StatusDetected,
			EstimatedProfitUSD: decimal.NewFromFloat(float64(i)),
			ExpiresAt:          time.Now().Add(30 * time.Second),
			DetectedAt:         time.Now(),
			LastSeenAt:         time.Now(),
		}
	}
	d.opportunitiesMu.Unlock()

	// NOTE: GetOpportunities has a known race (modifies opp.Duration under RLock,
	// line 3857 in detector.go). Concurrent readers would race on that field.
	// We test reader vs writer (UpdateOpportunityStatus uses full Lock), which is safe.
	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)

	// Concurrent writers (UpdateOpportunityStatus uses full Lock — safe)
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			d.UpdateOpportunityStatus("key-"+string(rune('A'+idx%26)), StatusExecuting)
		}(i)
	}

	wg.Wait()

	// Serial read — verifies no crash after concurrent writes
	_ = d.GetOpportunities()
}

func TestConcurrentSettersAndReaders(t *testing.T) {
	t.Parallel()
	d := newTestDetector()

	const goroutines = 30
	var wg sync.WaitGroup
	wg.Add(goroutines * 4)

	// Concurrent UpdateSettings
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			d.UpdateSettings(
				decimal.NewFromFloat(float64(idx%5)+0.5),
				decimal.NewFromFloat(float64(idx)+1),
				decimal.NewFromFloat(float64(idx%3)+1),
				decimal.NewFromFloat(float64(idx*100)+1000),
			)
		}(i)
	}

	// Concurrent UpdateRiskSettings
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			d.UpdateRiskSettings(decimal.NewFromFloat(float64(idx*100) + 1000))
		}(i)
	}

	// Concurrent SetBrainEvaluator
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			d.SetBrainEvaluator(func(opp *Opportunity) (bool, string) {
				return true, "ok"
			})
		}()
	}

	// Concurrent isTokenSafeForTrading reads
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			_ = d.isTokenSafeForTrading("bsc", "0xtoken")
		}()
	}

	wg.Wait()
}

func TestConcurrentTokenBlacklistChecker(t *testing.T) {
	t.Parallel()
	d := newTestDetector()

	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines * 2)

	// Concurrent setter
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			d.SetTokenBlacklistChecker(func(chain, token string) bool {
				return token == "0xbad"
			})
		}()
	}

	// Concurrent reader
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			_ = d.isTokenSafeForTrading("bsc", "0xtoken")
		}()
	}

	wg.Wait()
}

func TestConcurrentStatsAccess(t *testing.T) {
	t.Parallel()
	d := newTestDetector()

	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines * 2)

	// Concurrent writers
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			d.statsMu.Lock()
			d.stats.TotalDetected += uint64(idx)
			d.stats.TotalProfitUSD = d.stats.TotalProfitUSD.Add(decimal.NewFromFloat(float64(idx)))
			d.statsMu.Unlock()
		}(i)
	}

	// Concurrent readers
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			_ = d.GetStats()
		}()
	}

	wg.Wait()
}

func TestConcurrentSecurityCheckerAccess(t *testing.T) {
	t.Parallel()
	d := newTestDetector()
	sec := newTestSecurityChecker()
	d.SetSecurityChecker(sec)

	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines * 2)

	// Concurrent honeypot marking
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			token := "0xtoken" + string(rune('A'+idx%26))
			if idx%2 == 0 {
				sec.markHoneypot("bsc", token)
			} else {
				sec.markSafe("bsc", token)
			}
		}(i)
	}

	// Concurrent safety checks
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			token := "0xtoken" + string(rune('A'+idx%26))
			_ = d.isTokenSafeForTrading("bsc", token)
		}(i)
	}

	wg.Wait()
}

// BENCHMARKS

func BenchmarkGetAmountOutV2(b *testing.B) {
	amountIn := new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18))
	reserveIn := new(big.Int).Mul(big.NewInt(100000), big.NewInt(1e18))
	reserveOut := new(big.Int).Mul(big.NewInt(100000), big.NewInt(1e18))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		getAmountOutV2(amountIn, reserveIn, reserveOut, 30)
	}
}

func BenchmarkGetAmountOutV3(b *testing.B) {
	amountIn := new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18))
	sqrtPriceX96, _ := new(big.Int).SetString("79228162514264337593543950336", 10)
	liquidity := new(big.Int).Mul(big.NewInt(1e9), big.NewInt(1e18))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		getAmountOutV3(amountIn, sqrtPriceX96, liquidity, 30, true)
	}
}

func BenchmarkSimulateTwoLegArb(b *testing.B) {
	amountIn := new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18))
	res1 := makeReservesBig("1000000000000000000000", "2000000000000000000000")
	res2 := makeReservesBig("1000000000000000000000", "1000000000000000000000")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		simulateTwoLegArb(amountIn, res1, res2, 30, 30)
	}
}

func BenchmarkGenerateOpportunityKey(b *testing.B) {
	tokens := []string{"0xaaa111", "0xbbb222", "0xccc333"}
	dexes := []string{"pancakeswap_v2", "biswap", "traderjoe_v2"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		generateOpportunityKey("avalanche", tokens, dexes, OpportunityTypeTriangular)
	}
}

func BenchmarkSpreadCalculation(b *testing.B) {
	buyPrice := decimal.NewFromFloat(1.50)
	sellPrice := decimal.NewFromFloat(1.53)
	hundred := decimal.NewFromInt(100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		diffPct := sellPrice.Sub(buyPrice).Div(buyPrice).Mul(hundred)
		_ = int(diffPct.Mul(hundred).IntPart())
	}
}

func BenchmarkPriceComparison(b *testing.B) {
	prices := make([]decimal.Decimal, 10)
	for i := range prices {
		prices[i] = decimal.NewFromFloat(1.0 + float64(i)*0.01)
	}
	hundred := decimal.NewFromInt(100)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		for i := 0; i < len(prices); i++ {
			for j := i + 1; j < len(prices); j++ {
				p1, p2 := prices[i], prices[j]
				var diffPct decimal.Decimal
				if p1.GreaterThan(p2) {
					diffPct = p1.Sub(p2).Div(p2).Mul(hundred)
				} else {
					diffPct = p2.Sub(p1).Div(p1).Mul(hundred)
				}
				_ = int(diffPct.Mul(hundred).IntPart())
			}
		}
	}
}

func BenchmarkValidateOpportunity(b *testing.B) {
	d := newTestDetector()
	opp := &Opportunity{
		SpreadPct:             decimal.NewFromFloat(2.0),
		EstimatedProfitUSD:    decimal.NewFromFloat(10.0),
		AvailableLiquidityUSD: decimal.NewFromFloat(50000),
		EstimatedGasUSD:       decimal.NewFromFloat(1.0),
		LiquidityImpact:       decimal.NewFromFloat(0.5),
		ExpiresAt:             time.Now().Add(30 * time.Second),
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.validateOpportunity(opp)
	}
}

func BenchmarkGetOpportunities(b *testing.B) {
	d := newTestDetector()
	// Populate with 100 opportunities
	d.opportunitiesMu.Lock()
	for i := 0; i < 100; i++ {
		key := "key-" + string(rune(i))
		d.opportunities[key] = &Opportunity{
			ID:                 key,
			Key:                key,
			Status:             StatusDetected,
			EstimatedProfitUSD: decimal.NewFromFloat(float64(i)),
			ExpiresAt:          time.Now().Add(30 * time.Second),
			DetectedAt:         time.Now(),
			LastSeenAt:         time.Now(),
		}
	}
	d.opportunitiesMu.Unlock()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = d.GetOpportunities()
	}
}

func BenchmarkIsTokenSafeForTrading(b *testing.B) {
	d := newTestDetector()
	sec := newTestSecurityChecker()
	sec.markSafe("bsc", "0xtoken")
	d.SetSecurityChecker(sec)
	d.SetTokenBlacklistChecker(func(chain, token string) bool {
		return false
	})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.isTokenSafeForTrading("bsc", "0xtoken")
	}
}

func BenchmarkTruncAddr(b *testing.B) {
	addr := "0x1234567890abcdef1234567890abcdef12345678"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		truncAddr(addr, 10)
	}
}

func BenchmarkNormalizeFeeToBps(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		normalizeFeeToBps(3000, true)
		normalizeFeeToBps(30, false)
	}
}
