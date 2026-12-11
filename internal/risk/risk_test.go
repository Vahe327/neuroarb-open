package risk

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"neuroarb/internal/config"
	"neuroarb/internal/limits"
	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
)

// TestMain ensures logger and limits singletons are initialized before any test runs,
// avoiding data races from lazy initialization in concurrent goroutines.
func TestMain(m *testing.M) {
	_ = logger.Get() // force logger init
	_ = limits.Get() // force limits init
	os.Exit(m.Run())
}

// testConfig builds a minimal valid *config.Config for risk manager tests.
func testConfig() *config.Config {
	return &config.Config{
		Trading: config.TradingConfig{
			Mode:              "dry_run",
			MaxPositionUSD:    500,
			MaxSlippagePct:    2.0,
			MaxGasCostUSD:     5.0,
			MaxPriceImpactPct: 2.0,
			MinLiquidityUSD:   50000,
		},
		Risk: config.RiskConfig{
			MaxPositionPct:         10,
			MaxDailyVolumeUSD:      10000,
			MaxDailyLossUSD:        100,
			MaxDailyLossPct:        5,
			MaxTotalLossUSD:        500,
			MaxConsecutiveLosses:   5,
			MaxTradesPerDay:        100,
			MaxTradesPerHour:       20,
			MinTimeBetweenTrades:   5 * time.Second,
			MaxGasPriceGwei:        100,
			MinLiquidityRatio:      0.01,
			CircuitBreakerCooldown: 30 * time.Minute,
		},
		Security: config.SecurityConfig{
			MinSafetyScore:  50,
			MaxTaxThreshold: 10.0,
		},
	}
}

// newTestManager creates a risk manager for testing without starting background goroutines.
func newTestManager() *Manager {
	cfg := testConfig()
	sm := state.NewStateManager(nil) // nil redis is fine for unit tests
	return NewManager(cfg, sm)
}

// NewManager

func TestNewManager(t *testing.T) {
	m := newTestManager()
	require.NotNil(t, m)

	assert.True(t, m.IsTradingEnabled())
	assert.NotNil(t, m.limits)
	assert.NotNil(t, m.dailyStats)
	assert.NotNil(t, m.riskContext)
	assert.NotNil(t, m.eventChan)

	// Verify limits were populated from config
	assert.True(t, m.limits.MaxPositionUSD.Equal(decimal.NewFromFloat(500)))
	assert.True(t, m.limits.MaxDailyLossUSD.Equal(decimal.NewFromFloat(100)))
	assert.True(t, m.limits.MaxGasCostUSD.Equal(decimal.NewFromFloat(5)))
	assert.Equal(t, 5, m.limits.MaxConsecutiveLosses)
	assert.Equal(t, 100, m.limits.MaxTradesPerDay)
	assert.Equal(t, 20, m.limits.MaxTradesPerHour)
}

// EnableTrading / DisableTrading / IsTradingEnabled

func TestTradingToggle(t *testing.T) {
	m := newTestManager()

	assert.True(t, m.IsTradingEnabled())

	m.DisableTrading()
	assert.False(t, m.IsTradingEnabled())

	m.EnableTrading()
	assert.True(t, m.IsTradingEnabled())
}

func TestIsTradingEnabledConsidersCircuitBreaker(t *testing.T) {
	m := newTestManager()

	m.circuitBreakerTripped.Store(true)
	assert.False(t, m.IsTradingEnabled())

	m.circuitBreakerTripped.Store(false)
	assert.True(t, m.IsTradingEnabled())
}

// CheckTrade

func TestCheckTradeAllowed(t *testing.T) {
	m := newTestManager()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(100))
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestCheckTradeTradingDisabled(t *testing.T) {
	m := newTestManager()
	m.DisableTrading()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(100))
	assert.False(t, ok)
	assert.Contains(t, reason, "disabled")
}

func TestCheckTradeCircuitBreaker(t *testing.T) {
	m := newTestManager()
	m.circuitBreakerTripped.Store(true)
	m.circuitBreakerMu.Lock()
	m.circuitBreakerUntil = time.Now().Add(1 * time.Hour)
	m.circuitBreakerMu.Unlock()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(100))
	assert.False(t, ok)
	assert.Contains(t, reason, "circuit breaker")
}

func TestCheckTradeCircuitBreakerExpired(t *testing.T) {
	m := newTestManager()
	m.circuitBreakerTripped.Store(true)
	m.circuitBreakerMu.Lock()
	m.circuitBreakerUntil = time.Now().Add(-1 * time.Second)
	m.circuitBreakerMu.Unlock()

	ok, _ := m.CheckTrade(decimal.NewFromFloat(100))
	assert.True(t, ok)
	assert.False(t, m.circuitBreakerTripped.Load())
}

func TestCheckTradeExceedsMaxPosition(t *testing.T) {
	m := newTestManager()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(1000)) // limit is 500
	assert.False(t, ok)
	assert.Contains(t, reason, "exceeds max position")
}

func TestCheckTradeDailyVolumeLimit(t *testing.T) {
	m := newTestManager()

	m.dailyStatsMu.Lock()
	m.dailyStats.VolumeUSD = decimal.NewFromFloat(9999)
	m.dailyStatsMu.Unlock()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(100)) // 9999+100 > 10000
	assert.False(t, ok)
	assert.Contains(t, reason, "daily volume limit")
}

func TestCheckTradeDailyLossLimit(t *testing.T) {
	m := newTestManager()

	m.dailyStatsMu.Lock()
	m.dailyStats.LossUSD = decimal.NewFromFloat(100) // equals MaxDailyLossUSD
	m.dailyStatsMu.Unlock()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(10))
	assert.False(t, ok)
	assert.Contains(t, reason, "daily loss limit")
}

func TestCheckTradeMaxTradesPerDay(t *testing.T) {
	m := newTestManager()

	m.dailyStatsMu.Lock()
	m.dailyStats.TradesExecuted = 100
	m.dailyStatsMu.Unlock()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(10))
	assert.False(t, ok)
	assert.Contains(t, reason, "daily trade limit")
}

func TestCheckTradeMaxTradesPerHour(t *testing.T) {
	m := newTestManager()

	hour := time.Now().Hour()
	m.dailyStatsMu.Lock()
	m.dailyStats.TradesPerHour[hour] = 20
	m.dailyStatsMu.Unlock()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(10))
	assert.False(t, ok)
	assert.Contains(t, reason, "hourly trade limit")
}

func TestCheckTradeConsecutiveLosses(t *testing.T) {
	m := newTestManager()

	m.dailyStatsMu.Lock()
	m.dailyStats.ConsecutiveLosses = 5
	m.dailyStatsMu.Unlock()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(10))
	assert.False(t, ok)
	assert.Contains(t, reason, "consecutive losses")
}

func TestCheckTradeMinTimeBetweenTrades(t *testing.T) {
	m := newTestManager()

	m.riskContextMu.Lock()
	m.riskContext.LastTradeTime = time.Now() // just now
	m.riskContextMu.Unlock()

	ok, reason := m.CheckTrade(decimal.NewFromFloat(10))
	assert.False(t, ok)
	assert.Contains(t, reason, "minimum time")
}

// RecordTradeResult

func TestRecordTradeResultSuccess(t *testing.T) {
	m := newTestManager()

	m.RecordTradeResult(decimal.NewFromFloat(10), decimal.NewFromFloat(100), true)

	stats := m.GetDailyStats()
	assert.Equal(t, 1, stats.TradesExecuted)
	assert.Equal(t, 1, stats.TradesSuccessful)
	assert.Equal(t, 0, stats.TradesFailed)
	assert.True(t, stats.ProfitUSD.Equal(decimal.NewFromFloat(10)))
	assert.True(t, stats.VolumeUSD.Equal(decimal.NewFromFloat(100)))
	assert.True(t, stats.WinRate.Equal(decimal.NewFromFloat(100)))
	assert.Equal(t, 0, stats.ConsecutiveLosses)
	assert.Equal(t, 1, stats.ConsecutiveWins)
}

func TestRecordTradeResultFailure(t *testing.T) {
	m := newTestManager()

	m.RecordTradeResult(decimal.NewFromFloat(-5), decimal.NewFromFloat(50), false)

	stats := m.GetDailyStats()
	assert.Equal(t, 1, stats.TradesExecuted)
	assert.Equal(t, 0, stats.TradesSuccessful)
	assert.Equal(t, 1, stats.TradesFailed)
	assert.Equal(t, 1, stats.ConsecutiveLosses)
	assert.Equal(t, 0, stats.ConsecutiveWins)
}

func TestRecordTradeResultConsecutiveLossesTripsCircuitBreaker(t *testing.T) {
	m := newTestManager()

	// Record enough consecutive losses to trip circuit breaker
	for i := 0; i < 5; i++ {
		m.RecordTradeResult(decimal.NewFromFloat(-2), decimal.NewFromFloat(50), false)
	}

	assert.True(t, m.circuitBreakerTripped.Load())
}

func TestRecordTradeResultDailyLossTripsCircuitBreaker(t *testing.T) {
	m := newTestManager()

	// Record a single big loss >= MaxDailyLossUSD (100)
	m.RecordTradeResult(decimal.NewFromFloat(-100), decimal.NewFromFloat(500), true) // success but negative profit

	assert.True(t, m.circuitBreakerTripped.Load())
}

func TestRecordTradeResultDrawdown(t *testing.T) {
	m := newTestManager()

	// First trade: profit creates peak
	m.RecordTradeResult(decimal.NewFromFloat(20), decimal.NewFromFloat(100), true)
	stats := m.GetDailyStats()
	assert.True(t, stats.PeakPnL.Equal(decimal.NewFromFloat(20)))

	// Second trade: loss creates drawdown
	m.RecordTradeResult(decimal.NewFromFloat(-5), decimal.NewFromFloat(50), true) // success with loss
	stats = m.GetDailyStats()
	assert.True(t, stats.NetPnLUSD.Equal(decimal.NewFromFloat(15)))
	assert.True(t, stats.Drawdown.GreaterThan(decimal.Zero))
}

func TestRecordTradeResultWinRateCalculation(t *testing.T) {
	m := newTestManager()

	m.RecordTradeResult(decimal.NewFromFloat(10), decimal.NewFromFloat(100), true)
	m.RecordTradeResult(decimal.NewFromFloat(5), decimal.NewFromFloat(50), true)
	m.RecordTradeResult(decimal.NewFromFloat(-3), decimal.NewFromFloat(30), false)

	stats := m.GetDailyStats()
	// 2 successful out of 3 total = 66.67%
	expected := decimal.NewFromInt(2).Div(decimal.NewFromInt(3)).Mul(decimal.NewFromInt(100))
	assert.True(t, stats.WinRate.Equal(expected))
}

// TrackGasCost / IsGasBudgetExceeded / GetGasSpentHourly

func TestTrackGasCost(t *testing.T) {
	m := newTestManager()

	m.TrackGasCost(decimal.NewFromFloat(1.5))
	m.TrackGasCost(decimal.NewFromFloat(2.5))

	spent := m.GetGasSpentHourly()
	assert.True(t, spent.Equal(decimal.NewFromFloat(4.0)))
}

func TestIsGasBudgetExceeded(t *testing.T) {
	m := newTestManager()

	m.TrackGasCost(decimal.NewFromFloat(10))

	assert.True(t, m.IsGasBudgetExceeded(decimal.NewFromFloat(5)))
	assert.False(t, m.IsGasBudgetExceeded(decimal.NewFromFloat(15)))
}

func TestGasCostHourlyReset(t *testing.T) {
	m := newTestManager()

	m.gasSpentMu.Lock()
	m.gasSpentTotal = decimal.NewFromFloat(100)
	m.lastGasReset = time.Now().Add(-2 * time.Hour) // 2 hours ago
	m.gasSpentMu.Unlock()

	// GetGasSpentHourly should return zero after reset
	spent := m.GetGasSpentHourly()
	assert.True(t, spent.IsZero())

	// IsGasBudgetExceeded should reset and return false
	assert.False(t, m.IsGasBudgetExceeded(decimal.NewFromFloat(1)))
}

// EmergencyStop

func TestEmergencyStop(t *testing.T) {
	m := newTestManager()

	m.EmergencyStop("test emergency")

	assert.False(t, m.IsTradingEnabled())
	assert.True(t, m.circuitBreakerTripped.Load())
}

// GetLimits (returns copy)

func TestGetLimitsReturnsCopy(t *testing.T) {
	m := newTestManager()

	limits1 := m.GetLimits()
	limits2 := m.GetLimits()

	// Modifying one should not affect the other
	limits1.MaxPositionUSD = decimal.NewFromFloat(999999)
	assert.False(t, limits2.MaxPositionUSD.Equal(limits1.MaxPositionUSD))
}

// GetStats

func TestGetStats(t *testing.T) {
	m := newTestManager()

	stats := m.GetStats()
	assert.True(t, stats.TradingEnabled)
	assert.Equal(t, uint64(0), stats.TotalAssessments)
}

// GetDailyStats (returns copy)

func TestGetDailyStatsReturnsCopy(t *testing.T) {
	m := newTestManager()

	stats1 := m.GetDailyStats()
	stats1.TradesExecuted = 999

	stats2 := m.GetDailyStats()
	assert.NotEqual(t, 999, stats2.TradesExecuted)
}

// EventChan

func TestEventChan(t *testing.T) {
	m := newTestManager()

	ch := m.EventChan()
	assert.NotNil(t, ch)

	// Emit an event via emergency stop and check channel
	m.EmergencyStop("test")

	select {
	case event := <-ch:
		assert.Equal(t, RiskEventEmergencyStop, event.Type)
		assert.Equal(t, RiskLevelCritical, event.Severity)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected event on channel")
	}
}

// stateToJSON / jsonToState roundtrip

func TestStateJSONRoundtrip(t *testing.T) {
	original := &PersistentDailyState{
		Date:              time.Now().Truncate(24 * time.Hour),
		TradesExecuted:    42,
		TradesSuccessful:  30,
		TradesFailed:      12,
		VolumeUSD:         decimal.NewFromFloat(5000.50),
		ProfitUSD:         decimal.NewFromFloat(150.25),
		LossUSD:           decimal.NewFromFloat(50.75),
		NetPnLUSD:         decimal.NewFromFloat(99.50),
		GasCostUSD:        decimal.NewFromFloat(10.00),
		WinRate:           decimal.NewFromFloat(71.43),
		ConsecutiveLosses: 2,
		ConsecutiveWins:   0,
		PeakPnL:           decimal.NewFromFloat(200.00),
		Drawdown:          decimal.NewFromFloat(50.25),
		MaxDrawdown:       decimal.NewFromFloat(75.00),
		CircuitBreakerOn:  true,
		CircuitBreakerEnd: time.Now().Add(30 * time.Minute).Truncate(time.Millisecond),
	}

	j := stateToJSON(original)
	restored, err := jsonToState(j)
	require.NoError(t, err)

	assert.Equal(t, original.TradesExecuted, restored.TradesExecuted)
	assert.Equal(t, original.TradesSuccessful, restored.TradesSuccessful)
	assert.Equal(t, original.TradesFailed, restored.TradesFailed)
	assert.True(t, original.VolumeUSD.Equal(restored.VolumeUSD))
	assert.True(t, original.ProfitUSD.Equal(restored.ProfitUSD))
	assert.True(t, original.LossUSD.Equal(restored.LossUSD))
	assert.True(t, original.NetPnLUSD.Equal(restored.NetPnLUSD))
	assert.True(t, original.GasCostUSD.Equal(restored.GasCostUSD))
	assert.True(t, original.WinRate.Equal(restored.WinRate))
	assert.Equal(t, original.ConsecutiveLosses, restored.ConsecutiveLosses)
	assert.Equal(t, original.ConsecutiveWins, restored.ConsecutiveWins)
	assert.True(t, original.PeakPnL.Equal(restored.PeakPnL))
	assert.True(t, original.Drawdown.Equal(restored.Drawdown))
	assert.True(t, original.MaxDrawdown.Equal(restored.MaxDrawdown))
	assert.Equal(t, original.CircuitBreakerOn, restored.CircuitBreakerOn)
}

func TestJsonToStateInvalidDecimal(t *testing.T) {
	j := &persistentDailyStateJSON{
		VolumeUSD: "not_a_number",
		ProfitUSD: "0",
		LossUSD:   "0",
	}
	_, err := jsonToState(j)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volume_usd")
}

// Risk level types and constants

func TestRiskLevelConstants(t *testing.T) {
	assert.Equal(t, RiskLevel("low"), RiskLevelLow)
	assert.Equal(t, RiskLevel("medium"), RiskLevelMedium)
	assert.Equal(t, RiskLevel("high"), RiskLevelHigh)
	assert.Equal(t, RiskLevel("critical"), RiskLevelCritical)
}

func TestRiskEventTypeConstants(t *testing.T) {
	assert.Equal(t, RiskEventType("daily_loss_limit"), RiskEventDailyLossLimit)
	assert.Equal(t, RiskEventType("consecutive_losses"), RiskEventConsecutiveLosses)
	assert.Equal(t, RiskEventType("high_drawdown"), RiskEventHighDrawdown)
	assert.Equal(t, RiskEventType("honeypot_detected"), RiskEventHoneypotDetected)
	assert.Equal(t, RiskEventType("emergency_stop"), RiskEventEmergencyStop)
}

// Concurrent access tests

func TestConcurrentRecordTradeResult(t *testing.T) {
	m := newTestManager()

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			profit := decimal.NewFromFloat(float64(idx) * 0.1)
			m.RecordTradeResult(profit, decimal.NewFromFloat(10), idx%2 == 0)
		}(i)
	}
	wg.Wait()

	stats := m.GetDailyStats()
	assert.Equal(t, 100, stats.TradesExecuted)
}

func TestConcurrentCheckTrade(t *testing.T) {
	m := newTestManager()

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.CheckTrade(decimal.NewFromFloat(10))
		}()
	}
	wg.Wait()
}

func TestConcurrentTrackGasCost(t *testing.T) {
	m := newTestManager()

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.TrackGasCost(decimal.NewFromFloat(0.1))
		}()
	}
	wg.Wait()

	spent := m.GetGasSpentHourly()
	expected := decimal.NewFromFloat(10.0) // 100 * 0.1
	assert.True(t, spent.Equal(expected))
}

func TestConcurrentEnableDisableTrading(t *testing.T) {
	m := newTestManager()

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			m.EnableTrading()
		}()
		go func() {
			defer wg.Done()
			m.DisableTrading()
		}()
	}
	wg.Wait()
	// No panics = pass
}

func TestConcurrentGetStats(t *testing.T) {
	m := newTestManager()

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			m.GetStats()
		}()
		go func() {
			defer wg.Done()
			m.GetLimits()
		}()
		go func() {
			defer wg.Done()
			m.GetDailyStats()
		}()
	}
	wg.Wait()
}

// Start / Stop lifecycle

func TestStartStop(t *testing.T) {
	m := newTestManager()

	err := m.Start()
	require.NoError(t, err)

	assert.True(t, m.running.Load())

	// Starting again should fail
	err = m.Start()
	require.Error(t, err)

	err = m.Stop()
	require.NoError(t, err)

	assert.False(t, m.running.Load())

	// Stopping when not running should be a no-op
	err = m.Stop()
	require.NoError(t, err)
}

// Benchmarks

func BenchmarkCheckTrade(b *testing.B) {
	m := newTestManager()
	amount := decimal.NewFromFloat(100)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.CheckTrade(amount)
	}
}

func BenchmarkRecordTradeResult(b *testing.B) {
	m := newTestManager()
	profit := decimal.NewFromFloat(1.5)
	amount := decimal.NewFromFloat(100)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.RecordTradeResult(profit, amount, true)
	}
}

func BenchmarkTrackGasCost(b *testing.B) {
	m := newTestManager()
	cost := decimal.NewFromFloat(0.05)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.TrackGasCost(cost)
	}
}

func BenchmarkIsGasBudgetExceeded(b *testing.B) {
	m := newTestManager()
	m.TrackGasCost(decimal.NewFromFloat(5))
	limit := decimal.NewFromFloat(10)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.IsGasBudgetExceeded(limit)
	}
}

func BenchmarkGetDailyStats(b *testing.B) {
	m := newTestManager()
	m.RecordTradeResult(decimal.NewFromFloat(10), decimal.NewFromFloat(100), true)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.GetDailyStats()
	}
}

func BenchmarkConcurrentCheckTrade(b *testing.B) {
	m := newTestManager()
	amount := decimal.NewFromFloat(100)

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			m.CheckTrade(amount)
		}
	})
}
