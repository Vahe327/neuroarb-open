package risk

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shopspring/decimal"
	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/internal/limits"
	"neuroarb/internal/security"
	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

const riskStateBackupFile = "data/risk_state_backup.json"

// DailyStatsPersistence is the interface for persisting risk daily stats.
// Implemented by clickhouse.RiskStatsStorage.
type DailyStatsPersistence interface {
	SaveDailyState(ctx context.Context, state *PersistentDailyState) error
	LoadTodayState(ctx context.Context) (*PersistentDailyState, error)
}

// PersistentDailyState is the serializable form of DailyStats + circuit breaker.
type PersistentDailyState struct {
	Date              time.Time
	TradesExecuted    int
	TradesSuccessful  int
	TradesFailed      int
	VolumeUSD         decimal.Decimal
	ProfitUSD         decimal.Decimal
	LossUSD           decimal.Decimal
	NetPnLUSD         decimal.Decimal
	GasCostUSD        decimal.Decimal
	WinRate           decimal.Decimal
	ConsecutiveLosses int
	ConsecutiveWins   int
	PeakPnL           decimal.Decimal
	Drawdown          decimal.Decimal
	MaxDrawdown       decimal.Decimal
	CircuitBreakerOn  bool
	CircuitBreakerEnd time.Time
}

// Manager handles risk management
type Manager struct {
	config *config.Config
	state  *state.StateManager

	// Limits
	limits *RiskLimits

	// Daily stats
	dailyStats   *DailyStats
	dailyStatsMu sync.RWMutex

	// Persistence (ClickHouse)
	persistence DailyStatsPersistence

	// Risk context
	riskContext   *RiskContext
	riskContextMu sync.RWMutex

	// Circuit breaker
	circuitBreakerTripped atomic.Bool
	circuitBreakerUntil   time.Time
	circuitBreakerMu      sync.RWMutex

	// Event channel
	eventChan chan *RiskEvent

	// Gas cost tracking for hourly budget enforcement
	gasSpentTotal decimal.Decimal
	gasSpentMu    sync.Mutex
	lastGasReset  time.Time

	// Stats
	stats   RiskStats
	statsMu sync.RWMutex

	// Trading enabled
	tradingEnabled atomic.Bool

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool
}

// NewManager creates a new risk manager
func NewManager(cfg *config.Config, stateManager *state.StateManager) *Manager {
	ctx, cancel := context.WithCancel(context.Background())

	limits := &RiskLimits{
		MaxPositionUSD:       decimal.NewFromFloat(cfg.Trading.MaxPositionUSD),
		MaxPositionPct:       decimal.NewFromFloat(cfg.Risk.MaxPositionPct),
		MaxDailyVolumeUSD:    decimal.NewFromFloat(cfg.Risk.MaxDailyVolumeUSD),
		MaxDailyLossUSD:      decimal.NewFromFloat(cfg.Risk.MaxDailyLossUSD),
		MaxDailyLossPct:      decimal.NewFromFloat(cfg.Risk.MaxDailyLossPct),
		MaxTotalLossUSD:      decimal.NewFromFloat(cfg.Risk.MaxTotalLossUSD),
		MaxConsecutiveLosses: cfg.Risk.MaxConsecutiveLosses,
		MaxTradesPerDay:      cfg.Risk.MaxTradesPerDay,
		MaxTradesPerHour:     cfg.Risk.MaxTradesPerHour,
		MinTimeBetweenTrades: cfg.Risk.MinTimeBetweenTrades,
		MaxGasCostUSD:        decimal.NewFromFloat(cfg.Trading.MaxGasCostUSD),
		MaxGasPriceGwei:      decimal.NewFromFloat(cfg.Risk.MaxGasPriceGwei),
		MaxSlippagePct:       decimal.NewFromFloat(cfg.Trading.MaxSlippagePct),
		MaxPriceImpactPct:    decimal.NewFromFloat(cfg.Trading.MaxPriceImpactPct),
		MinLiquidityUSD:      decimal.NewFromFloat(cfg.Trading.MinLiquidityUSD),
		MinLiquidityRatio:    decimal.NewFromFloat(cfg.Risk.MinLiquidityRatio),
		MinSafetyScore:       cfg.Security.MinSafetyScore,
		MaxBuyTax:            decimal.NewFromFloat(cfg.Security.MaxTaxThreshold),
		MaxSellTax:           decimal.NewFromFloat(cfg.Security.MaxTaxThreshold),
	}

	manager := &Manager{
		config: cfg,
		state:  stateManager,
		limits: limits,
		dailyStats: &DailyStats{
			Date:          time.Now().Truncate(24 * time.Hour),
			TradesPerHour: make(map[int]int),
		},
		riskContext: &RiskContext{},
		eventChan:   make(chan *RiskEvent, 100),
		stats: RiskStats{
			TradingEnabled: true,
		},
		ctx:    ctx,
		cancel: cancel,
	}

	manager.tradingEnabled.Store(true)

	return manager
}

// SetPersistence sets the persistence layer for daily stats.
// Must be called before Start() to enable save/load on startup.
func (m *Manager) SetPersistence(p DailyStatsPersistence) {
	m.persistence = p
	logger.Info("Risk manager persistence enabled (ClickHouse)")
}

// Start starts the risk manager
func (m *Manager) Start() error {
	if m.running.Load() {
		return fmt.Errorf("risk manager already running")
	}

	logger.Info("Starting risk manager",
		logger.String("max_position", m.limits.MaxPositionUSD.String()),
		logger.String("max_daily_loss", m.limits.MaxDailyLossUSD.String()),
	)

	// Load today's stats from ClickHouse on startup
	if m.persistence != nil {
		if err := m.loadDailyStatsFromDB(); err != nil {
			logger.Error("Failed to load daily stats from DB, trying file backup",
				logger.Err(err),
			)
			// File-based fallback when ClickHouse is down
			if fileErr := m.loadDailyStatsFromFile(); fileErr != nil {
				logger.Warn("No file backup available either, starting fresh",
					logger.Err(fileErr),
				)
			}
		}
	} else {
		// Even without ClickHouse persistence, try file backup
		if err := m.loadDailyStatsFromFile(); err != nil {
			logger.Debug("No file backup to load", logger.Err(err))
		}
	}

	m.running.Store(true)

	// Start daily stats reset routine
	m.wg.Add(1)
	go m.dailyStatsResetLoop()

	// Start risk monitoring
	m.wg.Add(1)
	go m.monitorRisk()

	logger.Info("Risk manager started")
	return nil
}

// Stop stops the risk manager
func (m *Manager) Stop() error {
	if !m.running.Load() {
		return nil
	}

	logger.Info("Stopping risk manager")
	m.running.Store(false)
	m.cancel()

	close(m.eventChan)
	m.wg.Wait()

	logger.Info("Risk manager stopped")
	return nil
}

// AssessOpportunity assesses an opportunity for risk
func (m *Manager) AssessOpportunity(ctx context.Context, opp *detector.Opportunity, securityResult *security.HoneypotResult) *RiskAssessment {
	assessment := &RiskAssessment{
		Level:      RiskLevelLow,
		Score:      0,
		Approved:   true,
		AssessedAt: time.Now(),
	}

	m.updateStats(func(s *RiskStats) {
		s.TotalAssessments++
		s.LastAssessmentTime = time.Now()
	})

	// Check if trading is enabled
	if !m.tradingEnabled.Load() {
		assessment.Level = RiskLevelCritical
		assessment.Score = 100
		assessment.Approved = false
		assessment.Reasons = append(assessment.Reasons, "Trading is disabled")
		return assessment
	}

	// Check circuit breaker
	if m.circuitBreakerTripped.Load() {
		m.circuitBreakerMu.RLock()
		until := m.circuitBreakerUntil
		m.circuitBreakerMu.RUnlock()

		if time.Now().Before(until) {
			assessment.Level = RiskLevelCritical
			assessment.Score = 100
			assessment.Approved = false
			assessment.Reasons = append(assessment.Reasons, fmt.Sprintf("Circuit breaker active until %s", until.Format(time.RFC3339)))
			return assessment
		}
		m.circuitBreakerTripped.Store(false)
	}

	// Get daily stats
	m.dailyStatsMu.RLock()
	dailyStats := *m.dailyStats
	m.dailyStatsMu.RUnlock()

	// Check daily trade limit
	if dailyStats.TradesExecuted >= m.limits.MaxTradesPerDay {
		assessment.Score += limits.Get().Risk.Penalties.DailyTradeLimit
		assessment.Reasons = append(assessment.Reasons, "Daily trade limit reached")
		assessment.Approved = false
	}

	// Check hourly trade limit
	currentHour := time.Now().Hour()
	if dailyStats.TradesPerHour[currentHour] >= m.limits.MaxTradesPerHour {
		assessment.Score += limits.Get().Risk.Penalties.HourlyTradeLimit
		assessment.Reasons = append(assessment.Reasons, "Hourly trade limit reached")
		assessment.Approved = false
	}

	// Check daily loss limit
	if dailyStats.LossUSD.GreaterThanOrEqual(m.limits.MaxDailyLossUSD) {
		assessment.Score += limits.Get().Risk.Penalties.DailyLossLimit
		assessment.Reasons = append(assessment.Reasons, "Daily loss limit reached")
		assessment.Approved = false
		m.emitEvent(RiskEventDailyLossLimit, RiskLevelCritical, "Daily loss limit reached", nil)
	}

	// Check consecutive losses
	if dailyStats.ConsecutiveLosses >= m.limits.MaxConsecutiveLosses {
		assessment.Score += limits.Get().Risk.Penalties.ConsecutiveLosses
		assessment.Reasons = append(assessment.Reasons, fmt.Sprintf("Consecutive losses: %d", dailyStats.ConsecutiveLosses))
		assessment.Approved = false
		m.emitEvent(RiskEventConsecutiveLosses, RiskLevelHigh, "Too many consecutive losses", nil)
	}

	// Check time between trades
	if m.limits.MinTimeBetweenTrades > 0 {
		m.riskContextMu.RLock()
		lastTradeTime := m.riskContext.LastTradeTime
		m.riskContextMu.RUnlock()

		if time.Since(lastTradeTime) < m.limits.MinTimeBetweenTrades {
			assessment.Score += limits.Get().Risk.Penalties.MinTimeBetween
			assessment.Warnings = append(assessment.Warnings, "Trading too frequently")
		}
	}

	// Check position size
	if opp.OptimalAmountInUSD.GreaterThan(m.limits.MaxPositionUSD) {
		assessment.Score += limits.Get().Risk.Penalties.PositionSize
		assessment.Warnings = append(assessment.Warnings, fmt.Sprintf("Position size ($%s) exceeds limit ($%s)", opp.OptimalAmountInUSD.StringFixed(2), m.limits.MaxPositionUSD.StringFixed(2)))
		assessment.MaxAmount = m.limits.MaxPositionUSD
	} else {
		assessment.MaxAmount = opp.OptimalAmountInUSD
	}

	// Check gas cost
	if opp.EstimatedGasUSD.GreaterThan(m.limits.MaxGasCostUSD) {
		assessment.Score += limits.Get().Risk.Penalties.HighGas
		assessment.Reasons = append(assessment.Reasons, fmt.Sprintf("Gas cost ($%s) exceeds limit ($%s)", opp.EstimatedGasUSD.StringFixed(2), m.limits.MaxGasCostUSD.StringFixed(2)))
		assessment.Approved = false
	}

	// Check liquidity
	if opp.AvailableLiquidityUSD.LessThan(m.limits.MinLiquidityUSD) {
		assessment.Score += limits.Get().Risk.Penalties.LowLiquidity
		assessment.Reasons = append(assessment.Reasons, fmt.Sprintf("Insufficient liquidity: $%s", opp.AvailableLiquidityUSD.StringFixed(2)))
		assessment.Approved = false
	}

	// Check liquidity impact
	if opp.LiquidityImpact.GreaterThan(m.limits.MaxPriceImpactPct) {
		assessment.Score += limits.Get().Risk.Penalties.HighImpact
		assessment.Warnings = append(assessment.Warnings, fmt.Sprintf("High liquidity impact: %s%%", opp.LiquidityImpact.StringFixed(2)))
	}

	// Check security result
	if securityResult != nil {
		if securityResult.IsHoneypot {
			assessment.Score += limits.Get().Risk.Penalties.Honeypot
			assessment.Reasons = append(assessment.Reasons, "Token identified as honeypot")
			assessment.Approved = false
			m.emitEvent(RiskEventHoneypotDetected, RiskLevelCritical, "Honeypot detected", securityResult)
		}

		if securityResult.SafetyScore < m.limits.MinSafetyScore {
			assessment.Score += limits.Get().Risk.Penalties.LowSafety
			assessment.Reasons = append(assessment.Reasons, fmt.Sprintf("Low safety score: %d", securityResult.SafetyScore))
			assessment.Approved = false
		}

		if securityResult.BuyTax.GreaterThan(m.limits.MaxBuyTax) {
			assessment.Score += limits.Get().Risk.Penalties.HighBuyTax
			assessment.Reasons = append(assessment.Reasons, fmt.Sprintf("High buy tax: %s%%", securityResult.BuyTax.StringFixed(2)))
			assessment.Approved = false
		}

		if securityResult.SellTax.GreaterThan(m.limits.MaxSellTax) {
			assessment.Score += limits.Get().Risk.Penalties.HighSellTax
			assessment.Reasons = append(assessment.Reasons, fmt.Sprintf("High sell tax: %s%%", securityResult.SellTax.StringFixed(2)))
			assessment.Approved = false
		}
	}

	// Check profit vs gas ratio
	profitGasRatio := decimal.Zero
	if !opp.EstimatedGasUSD.IsZero() {
		profitGasRatio = opp.EstimatedProfitUSD.Div(opp.EstimatedGasUSD)
	}
	if profitGasRatio.LessThan(decimal.NewFromFloat(limits.Get().Risk.MinProfitGasRatio)) {
		assessment.Score += limits.Get().Risk.Penalties.HighGas
		assessment.Warnings = append(assessment.Warnings, fmt.Sprintf("Low profit/gas ratio: %s", profitGasRatio.StringFixed(2)))
	}

	// Calculate recommended amount
	assessment.RecommendedAmount = m.calculateRecommendedAmount(opp, assessment)

	// Determine risk level
	assessment.Level = m.scoreToLevel(assessment.Score)

	// Final approval check
	if assessment.Score >= limits.Get().Risk.ApprovalThreshold {
		assessment.Approved = false
	}

	// Add suggestions
	if len(assessment.Warnings) > 0 && assessment.Approved {
		assessment.Suggestions = append(assessment.Suggestions, "Consider reducing position size")
	}

	if assessment.Approved {
		m.updateStats(func(s *RiskStats) {
			s.ApprovedAssessments++
		})
	} else {
		m.updateStats(func(s *RiskStats) {
			s.RejectedAssessments++
		})
	}

	metrics.Get().RiskScore.Set(float64(assessment.Score))

	logger.Debug("Risk assessment completed",
		logger.String("opp_id", opp.ID),
		logger.String("level", string(assessment.Level)),
		logger.Int("score", assessment.Score),
		logger.Bool("approved", assessment.Approved),
	)

	return assessment
}

// RecordTradeResult records the result of a trade.
// amountUSD is the input trade amount in USD (used for daily volume tracking).
func (m *Manager) RecordTradeResult(profitUSD decimal.Decimal, amountUSD decimal.Decimal, success bool) {
	m.dailyStatsMu.Lock()
	defer m.dailyStatsMu.Unlock()

	// Track daily volume for the daily volume limit.
	if amountUSD.GreaterThan(decimal.Zero) {
		m.dailyStats.VolumeUSD = m.dailyStats.VolumeUSD.Add(amountUSD)
	}

	m.dailyStats.TradesExecuted++
	currentHour := time.Now().Hour()
	m.dailyStats.TradesPerHour[currentHour]++

	if success {
		m.dailyStats.TradesSuccessful++
		if profitUSD.GreaterThan(decimal.Zero) {
			m.dailyStats.ProfitUSD = m.dailyStats.ProfitUSD.Add(profitUSD)
			m.dailyStats.ConsecutiveLosses = 0
			m.dailyStats.ConsecutiveWins++
		} else {
			m.dailyStats.LossUSD = m.dailyStats.LossUSD.Add(profitUSD.Neg())
			m.dailyStats.ConsecutiveLosses++
			m.dailyStats.ConsecutiveWins = 0
		}
	} else {
		m.dailyStats.TradesFailed++
		m.dailyStats.ConsecutiveLosses++
		m.dailyStats.ConsecutiveWins = 0
	}

	m.dailyStats.NetPnLUSD = m.dailyStats.ProfitUSD.Sub(m.dailyStats.LossUSD)

	if m.dailyStats.TradesSuccessful > 0 {
		m.dailyStats.WinRate = decimal.NewFromInt(int64(m.dailyStats.TradesSuccessful)).
			Div(decimal.NewFromInt(int64(m.dailyStats.TradesExecuted))).
			Mul(decimal.NewFromInt(100))
	}

	// Update peak and drawdown
	if m.dailyStats.NetPnLUSD.GreaterThan(m.dailyStats.PeakPnL) {
		m.dailyStats.PeakPnL = m.dailyStats.NetPnLUSD
	}

	if m.dailyStats.PeakPnL.GreaterThan(decimal.Zero) {
		m.dailyStats.Drawdown = m.dailyStats.PeakPnL.Sub(m.dailyStats.NetPnLUSD).
			Div(m.dailyStats.PeakPnL).Mul(decimal.NewFromInt(100))
		if m.dailyStats.Drawdown.GreaterThan(m.dailyStats.MaxDrawdown) {
			m.dailyStats.MaxDrawdown = m.dailyStats.Drawdown
		}
	}

	// Update risk context
	m.riskContextMu.Lock()
	m.riskContext.LastTradeTime = time.Now()
	m.riskContext.LastTradeResult = "success"
	if !success {
		m.riskContext.LastTradeResult = "failed"
	}
	m.riskContext.RecentWinRate = m.dailyStats.WinRate
	m.riskContextMu.Unlock()

	// Check for circuit breaker
	if m.dailyStats.ConsecutiveLosses >= m.limits.MaxConsecutiveLosses {
		m.tripCircuitBreaker("Too many consecutive losses")
	}

	if m.dailyStats.LossUSD.GreaterThanOrEqual(m.limits.MaxDailyLossUSD) {
		m.tripCircuitBreaker("Daily loss limit reached")
	}

	// Update metrics (Float64 precision loss acceptable for Prometheus)
	profitFloat, _ := m.dailyStats.ProfitUSD.Float64() // Accuracy ignored - metrics use float64
	lossFloat, _ := m.dailyStats.LossUSD.Float64()     // Accuracy ignored - metrics use float64
	winRateFloat, _ := m.dailyStats.WinRate.Float64()  // Accuracy ignored - metrics use float64
	metrics.Get().DailyProfit.Set(profitFloat)
	metrics.Get().DailyLoss.Set(lossFloat)
	metrics.Get().WinRate.Set(winRateFloat)

	// Persist to ClickHouse after every trade result.
	// Copy stats under lock, then save asynchronously to avoid blocking.
	if m.persistence != nil {
		statsCopy := m.dailyStatsToState()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := m.persistence.SaveDailyState(ctx, statsCopy); err != nil {
				logger.Error("Failed to persist daily stats to ClickHouse, saving to file backup",
					logger.Err(err),
				)
				// File-based fallback when ClickHouse is down
				if fileErr := saveRiskStateToFile(statsCopy); fileErr != nil {
					logger.Error("Failed to save risk state to file backup",
						logger.Err(fileErr),
					)
				}
			}
		}()
	}
}

// TrackGasCost records a gas expenditure for hourly budget tracking.
// Resets the running total automatically after 1 hour.
func (m *Manager) TrackGasCost(cost decimal.Decimal) {
	m.gasSpentMu.Lock()
	defer m.gasSpentMu.Unlock()

	// Reset hourly
	if time.Since(m.lastGasReset) > time.Hour {
		m.gasSpentTotal = decimal.Zero
		m.lastGasReset = time.Now()
	}

	m.gasSpentTotal = m.gasSpentTotal.Add(cost)
}

// IsGasBudgetExceeded returns true if hourly gas spending exceeds the given limit.
// The maxHourly parameter is the maximum allowed gas cost in USD per hour.
func (m *Manager) IsGasBudgetExceeded(maxHourly decimal.Decimal) bool {
	m.gasSpentMu.Lock()
	defer m.gasSpentMu.Unlock()

	// Reset hourly
	if time.Since(m.lastGasReset) > time.Hour {
		m.gasSpentTotal = decimal.Zero
		m.lastGasReset = time.Now()
		return false
	}

	return m.gasSpentTotal.GreaterThan(maxHourly)
}

// GetGasSpentHourly returns the current hourly gas spending in USD.
func (m *Manager) GetGasSpentHourly() decimal.Decimal {
	m.gasSpentMu.Lock()
	defer m.gasSpentMu.Unlock()

	if time.Since(m.lastGasReset) > time.Hour {
		return decimal.Zero
	}
	return m.gasSpentTotal
}

// tripCircuitBreaker trips the circuit breaker
func (m *Manager) tripCircuitBreaker(reason string) {
	m.circuitBreakerMu.Lock()
	m.circuitBreakerTripped.Store(true)
	m.circuitBreakerUntil = time.Now().Add(m.config.Risk.CircuitBreakerCooldown)
	m.circuitBreakerMu.Unlock()

	m.updateStats(func(s *RiskStats) {
		s.CircuitBreakerTrips++
	})

	logger.Warn("Circuit breaker tripped",
		logger.String("reason", reason),
		logger.Time("until", m.circuitBreakerUntil),
	)

	m.emitEvent(RiskEventEmergencyStop, RiskLevelCritical, reason, nil)
}

// calculateRecommendedAmount calculates recommended position size
func (m *Manager) calculateRecommendedAmount(opp *detector.Opportunity, assessment *RiskAssessment) decimal.Decimal {
	amount := opp.OptimalAmountInUSD

	// Cap at max position
	if amount.GreaterThan(m.limits.MaxPositionUSD) {
		amount = m.limits.MaxPositionUSD
	}

	// Reduce based on risk score
	if assessment.Score > 30 {
		reductionFactor := decimal.NewFromFloat(1.0).Sub(
			decimal.NewFromInt(int64(assessment.Score - 30)).Div(decimal.NewFromInt(100)),
		)
		if reductionFactor.LessThan(decimal.NewFromFloat(0.5)) {
			reductionFactor = decimal.NewFromFloat(0.5)
		}
		amount = amount.Mul(reductionFactor)
	}

	// Reduce based on consecutive losses
	m.dailyStatsMu.RLock()
	consecutiveLosses := m.dailyStats.ConsecutiveLosses
	m.dailyStatsMu.RUnlock()

	if consecutiveLosses > 0 {
		reductionFactor := decimal.NewFromFloat(1.0).Sub(
			decimal.NewFromInt(int64(consecutiveLosses)).Mul(decimal.NewFromFloat(0.1)),
		)
		if reductionFactor.LessThan(decimal.NewFromFloat(0.5)) {
			reductionFactor = decimal.NewFromFloat(0.5)
		}
		amount = amount.Mul(reductionFactor)
	}

	return amount
}

// scoreToLevel converts risk score to risk level
func (m *Manager) scoreToLevel(score int) RiskLevel {
	rl := limits.Get().Risk.Levels
	switch {
	case score >= rl.Critical:
		return RiskLevelCritical
	case score >= rl.High:
		return RiskLevelHigh
	case score >= rl.Medium:
		return RiskLevelMedium
	default:
		return RiskLevelLow
	}
}

// emitEvent emits a risk event
func (m *Manager) emitEvent(eventType RiskEventType, severity RiskLevel, message string, data interface{}) {
	event := &RiskEvent{
		Type:      eventType,
		Severity:  severity,
		Message:   message,
		Data:      data,
		Timestamp: time.Now(),
	}

	m.updateStats(func(s *RiskStats) {
		s.RiskEventsGenerated++
	})

	select {
	case m.eventChan <- event:
	default:
		logger.Warn("Risk event channel full, dropping event")
	}
}

// dailyStatsResetLoop resets daily stats at midnight
func (m *Manager) dailyStatsResetLoop() {
	defer m.wg.Done()

	for {
		now := time.Now()
		nextMidnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
		timer := time.NewTimer(time.Until(nextMidnight))

		select {
		case <-m.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			m.resetDailyStats()
		}
	}
}

// resetDailyStats resets daily statistics
func (m *Manager) resetDailyStats() {
	m.dailyStatsMu.Lock()

	// Final save of yesterday's stats before resetting
	if m.persistence != nil {
		statsCopy := m.dailyStatsToState()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := m.persistence.SaveDailyState(ctx, statsCopy); err != nil {
			logger.Error("Failed to persist final daily stats before reset",
				logger.Err(err),
			)
		}
		cancel()
	}

	logger.Info("Resetting daily stats",
		logger.String("previous_pnl", m.dailyStats.NetPnLUSD.String()),
		logger.Int("previous_trades", m.dailyStats.TradesExecuted),
	)

	m.dailyStats = &DailyStats{
		Date:          time.Now().Truncate(24 * time.Hour),
		TradesPerHour: make(map[int]int),
	}
	m.dailyStatsMu.Unlock()
}

// loadDailyStatsFromDB loads today's stats from ClickHouse on startup.
// Ensures daily loss limits survive restarts.
func (m *Manager) loadDailyStatsFromDB() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	state, err := m.persistence.LoadTodayState(ctx)
	if err != nil {
		return fmt.Errorf("load today risk state: %w", err)
	}

	if state == nil {
		logger.Info("No persisted risk state for today, starting fresh")
		return nil
	}

	m.dailyStatsMu.Lock()
	m.dailyStats = &DailyStats{
		Date:              state.Date,
		TradesExecuted:    state.TradesExecuted,
		TradesSuccessful:  state.TradesSuccessful,
		TradesFailed:      state.TradesFailed,
		VolumeUSD:         state.VolumeUSD,
		ProfitUSD:         state.ProfitUSD,
		LossUSD:           state.LossUSD,
		NetPnLUSD:         state.NetPnLUSD,
		GasCostUSD:        state.GasCostUSD,
		WinRate:           state.WinRate,
		ConsecutiveLosses: state.ConsecutiveLosses,
		ConsecutiveWins:   state.ConsecutiveWins,
		PeakPnL:           state.PeakPnL,
		Drawdown:          state.Drawdown,
		MaxDrawdown:       state.MaxDrawdown,
		TradesPerHour:     make(map[int]int),
	}
	m.dailyStatsMu.Unlock()

	// Restore circuit breaker state
	if state.CircuitBreakerOn && time.Now().Before(state.CircuitBreakerEnd) {
		m.circuitBreakerMu.Lock()
		m.circuitBreakerTripped.Store(true)
		m.circuitBreakerUntil = state.CircuitBreakerEnd
		m.circuitBreakerMu.Unlock()
		logger.Warn("Circuit breaker restored from DB",
			logger.Time("until", state.CircuitBreakerEnd),
		)
	}

	logger.Info("Daily stats loaded from ClickHouse",
		logger.Int("trades", state.TradesExecuted),
		logger.String("loss_usd", state.LossUSD.String()),
		logger.String("profit_usd", state.ProfitUSD.String()),
		logger.String("net_pnl", state.NetPnLUSD.String()),
		logger.Int("consecutive_losses", state.ConsecutiveLosses),
	)

	return nil
}

// dailyStatsToState converts current dailyStats to PersistentDailyState.
// MUST be called while holding dailyStatsMu lock.
func (m *Manager) dailyStatsToState() *PersistentDailyState {
	ds := m.dailyStats

	m.circuitBreakerMu.RLock()
	cbOn := m.circuitBreakerTripped.Load()
	cbEnd := m.circuitBreakerUntil
	m.circuitBreakerMu.RUnlock()

	return &PersistentDailyState{
		Date:              ds.Date,
		TradesExecuted:    ds.TradesExecuted,
		TradesSuccessful:  ds.TradesSuccessful,
		TradesFailed:      ds.TradesFailed,
		VolumeUSD:         ds.VolumeUSD,
		ProfitUSD:         ds.ProfitUSD,
		LossUSD:           ds.LossUSD,
		NetPnLUSD:         ds.NetPnLUSD,
		GasCostUSD:        ds.GasCostUSD,
		WinRate:           ds.WinRate,
		ConsecutiveLosses: ds.ConsecutiveLosses,
		ConsecutiveWins:   ds.ConsecutiveWins,
		PeakPnL:           ds.PeakPnL,
		Drawdown:          ds.Drawdown,
		MaxDrawdown:       ds.MaxDrawdown,
		CircuitBreakerOn:  cbOn,
		CircuitBreakerEnd: cbEnd,
	}
}

// monitorRisk continuously monitors risk levels
func (m *Manager) monitorRisk() {
	defer m.wg.Done()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.checkRiskLevels()
		}
	}
}

// checkRiskLevels checks current risk levels
func (m *Manager) checkRiskLevels() {
	m.dailyStatsMu.RLock()
	stats := *m.dailyStats
	m.dailyStatsMu.RUnlock()

	// Check drawdown
	if stats.Drawdown.GreaterThan(decimal.NewFromInt(20)) {
		m.emitEvent(RiskEventHighDrawdown, RiskLevelHigh, fmt.Sprintf("High drawdown: %s%%", stats.Drawdown.StringFixed(2)), nil)
	}

	// Update current risk level
	var level RiskLevel = RiskLevelLow

	// Use configurable thresholds (no hardcoded multipliers)
	highThreshold := m.limits.HighRiskLossThreshold
	if highThreshold.IsZero() {
		highThreshold = decimal.NewFromFloat(0.8) // fallback default 80%
	}
	mediumThreshold := m.limits.MediumRiskLossThreshold
	if mediumThreshold.IsZero() {
		mediumThreshold = decimal.NewFromFloat(0.5) // fallback default 50%
	}
	if stats.LossUSD.GreaterThan(m.limits.MaxDailyLossUSD.Mul(highThreshold)) {
		level = RiskLevelHigh
	} else if stats.LossUSD.GreaterThan(m.limits.MaxDailyLossUSD.Mul(mediumThreshold)) {
		level = RiskLevelMedium
	}

	if stats.ConsecutiveLosses >= m.limits.MaxConsecutiveLosses-1 {
		level = RiskLevelHigh
	}

	m.updateStats(func(s *RiskStats) {
		s.CurrentRiskLevel = level
		s.TradingEnabled = m.tradingEnabled.Load()
	})
}

// EnableTrading enables trading
func (m *Manager) EnableTrading() {
	m.tradingEnabled.Store(true)
	m.circuitBreakerTripped.Store(false)
	logger.Info("Trading enabled")
}

// DisableTrading disables trading
func (m *Manager) DisableTrading() {
	m.tradingEnabled.Store(false)
	logger.Info("Trading disabled")
}

// IsTradingEnabled returns true if trading is enabled
func (m *Manager) IsTradingEnabled() bool {
	return m.tradingEnabled.Load() && !m.circuitBreakerTripped.Load()
}

// EventChan returns the risk event channel
func (m *Manager) EventChan() <-chan *RiskEvent {
	return m.eventChan
}

// GetDailyStats returns current daily stats
func (m *Manager) GetDailyStats() *DailyStats {
	m.dailyStatsMu.RLock()
	defer m.dailyStatsMu.RUnlock()

	// Return a copy
	statsCopy := *m.dailyStats
	return &statsCopy
}

// CheckTrade checks if a trade is allowed based on current risk limits
func (m *Manager) CheckTrade(amountUSD decimal.Decimal) (bool, string) {
	// Check if trading is enabled
	if !m.tradingEnabled.Load() {
		return false, "trading is disabled"
	}

	// Check circuit breaker
	if m.circuitBreakerTripped.Load() {
		m.circuitBreakerMu.RLock()
		until := m.circuitBreakerUntil
		m.circuitBreakerMu.RUnlock()

		if time.Now().Before(until) {
			return false, fmt.Sprintf("circuit breaker active until %s", until.Format(time.RFC3339))
		}
		// Circuit breaker expired, reset it
		m.circuitBreakerTripped.Store(false)
	}

	// Check position limit
	if amountUSD.GreaterThan(m.limits.MaxPositionUSD) {
		return false, fmt.Sprintf("amount $%s exceeds max position $%s", amountUSD.StringFixed(2), m.limits.MaxPositionUSD.StringFixed(2))
	}

	// Copy the struct value under lock instead of storing a pointer
	// that can be concurrently modified by RecordTradeResult.
	m.dailyStatsMu.RLock()
	stats := *m.dailyStats
	m.dailyStatsMu.RUnlock()

	// Check daily volume limit
	if stats.VolumeUSD.Add(amountUSD).GreaterThan(m.limits.MaxDailyVolumeUSD) {
		return false, fmt.Sprintf("would exceed daily volume limit ($%s + $%s > $%s)",
			stats.VolumeUSD.StringFixed(2), amountUSD.StringFixed(2), m.limits.MaxDailyVolumeUSD.StringFixed(2))
	}

	// Check daily loss limit
	if stats.LossUSD.GreaterThanOrEqual(m.limits.MaxDailyLossUSD) {
		return false, fmt.Sprintf("daily loss limit reached ($%s >= $%s)",
			stats.LossUSD.StringFixed(2), m.limits.MaxDailyLossUSD.StringFixed(2))
	}

	// Check trades per day limit
	if stats.TradesExecuted >= m.limits.MaxTradesPerDay {
		return false, fmt.Sprintf("daily trade limit reached (%d >= %d)",
			stats.TradesExecuted, m.limits.MaxTradesPerDay)
	}

	// Check trades per hour limit
	currentHour := time.Now().Hour()
	if tradesThisHour, ok := stats.TradesPerHour[currentHour]; ok {
		if tradesThisHour >= m.limits.MaxTradesPerHour {
			return false, fmt.Sprintf("hourly trade limit reached (%d >= %d)",
				tradesThisHour, m.limits.MaxTradesPerHour)
		}
	}

	// Check consecutive losses
	if stats.ConsecutiveLosses >= m.limits.MaxConsecutiveLosses {
		return false, fmt.Sprintf("consecutive losses limit reached (%d >= %d)",
			stats.ConsecutiveLosses, m.limits.MaxConsecutiveLosses)
	}

	// Check minimum time between trades
	m.riskContextMu.RLock()
	lastTradeTime := m.riskContext.LastTradeTime
	m.riskContextMu.RUnlock()

	if !lastTradeTime.IsZero() && time.Since(lastTradeTime) < m.limits.MinTimeBetweenTrades {
		return false, fmt.Sprintf("minimum time between trades not met (wait %s)",
			m.limits.MinTimeBetweenTrades-time.Since(lastTradeTime))
	}

	return true, ""
}

// GetLimits returns current limits (return a copy to prevent mutation)
func (m *Manager) GetLimits() *RiskLimits {
	limitsCopy := *m.limits
	return &limitsCopy
}

// updateStats safely updates statistics
func (m *Manager) updateStats(updater func(*RiskStats)) {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	updater(&m.stats)
}

// GetStats returns risk manager statistics
func (m *Manager) GetStats() RiskStats {
	m.statsMu.RLock()
	defer m.statsMu.RUnlock()
	return m.stats
}

// EmergencyStop triggers an emergency stop
func (m *Manager) EmergencyStop(reason string) {
	m.tripCircuitBreaker(reason)
	m.DisableTrading()
	logger.Warn("Emergency stop triggered",
		logger.String("reason", reason),
	)
}

//  File-based backup for daily stats
//  When ClickHouse is down, stats are saved to/loaded from a JSON file.
//  This prevents "amnesia" where risk limits reset on restart.

// persistentDailyStateJSON is the JSON-serializable form of PersistentDailyState.
// decimal.Decimal serializes as string in JSON for precision.
type persistentDailyStateJSON struct {
	Date              time.Time `json:"date"`
	TradesExecuted    int       `json:"trades_executed"`
	TradesSuccessful  int       `json:"trades_successful"`
	TradesFailed      int       `json:"trades_failed"`
	VolumeUSD         string    `json:"volume_usd"`
	ProfitUSD         string    `json:"profit_usd"`
	LossUSD           string    `json:"loss_usd"`
	NetPnLUSD         string    `json:"net_pnl_usd"`
	GasCostUSD        string    `json:"gas_cost_usd"`
	WinRate           string    `json:"win_rate"`
	ConsecutiveLosses int       `json:"consecutive_losses"`
	ConsecutiveWins   int       `json:"consecutive_wins"`
	PeakPnL           string    `json:"peak_pnl"`
	Drawdown          string    `json:"drawdown"`
	MaxDrawdown       string    `json:"max_drawdown"`
	CircuitBreakerOn  bool      `json:"circuit_breaker_on"`
	CircuitBreakerEnd time.Time `json:"circuit_breaker_end"`
	SavedAt           time.Time `json:"saved_at"`
}

func stateToJSON(s *PersistentDailyState) *persistentDailyStateJSON {
	return &persistentDailyStateJSON{
		Date:              s.Date,
		TradesExecuted:    s.TradesExecuted,
		TradesSuccessful:  s.TradesSuccessful,
		TradesFailed:      s.TradesFailed,
		VolumeUSD:         s.VolumeUSD.String(),
		ProfitUSD:         s.ProfitUSD.String(),
		LossUSD:           s.LossUSD.String(),
		NetPnLUSD:         s.NetPnLUSD.String(),
		GasCostUSD:        s.GasCostUSD.String(),
		WinRate:           s.WinRate.String(),
		ConsecutiveLosses: s.ConsecutiveLosses,
		ConsecutiveWins:   s.ConsecutiveWins,
		PeakPnL:           s.PeakPnL.String(),
		Drawdown:          s.Drawdown.String(),
		MaxDrawdown:       s.MaxDrawdown.String(),
		CircuitBreakerOn:  s.CircuitBreakerOn,
		CircuitBreakerEnd: s.CircuitBreakerEnd,
		SavedAt:           time.Now(),
	}
}

func jsonToState(j *persistentDailyStateJSON) (*PersistentDailyState, error) {
	volumeUSD, err := decimal.NewFromString(j.VolumeUSD)
	if err != nil {
		return nil, fmt.Errorf("parse volume_usd: %w", err)
	}
	profitUSD, err := decimal.NewFromString(j.ProfitUSD)
	if err != nil {
		return nil, fmt.Errorf("parse profit_usd: %w", err)
	}
	lossUSD, err := decimal.NewFromString(j.LossUSD)
	if err != nil {
		return nil, fmt.Errorf("parse loss_usd: %w", err)
	}
	netPnLUSD, err := decimal.NewFromString(j.NetPnLUSD)
	if err != nil {
		return nil, fmt.Errorf("parse net_pnl_usd: %w", err)
	}
	gasCostUSD, err := decimal.NewFromString(j.GasCostUSD)
	if err != nil {
		return nil, fmt.Errorf("parse gas_cost_usd: %w", err)
	}
	winRate, err := decimal.NewFromString(j.WinRate)
	if err != nil {
		return nil, fmt.Errorf("parse win_rate: %w", err)
	}
	peakPnL, err := decimal.NewFromString(j.PeakPnL)
	if err != nil {
		return nil, fmt.Errorf("parse peak_pnl: %w", err)
	}
	drawdown, err := decimal.NewFromString(j.Drawdown)
	if err != nil {
		return nil, fmt.Errorf("parse drawdown: %w", err)
	}
	maxDrawdown, err := decimal.NewFromString(j.MaxDrawdown)
	if err != nil {
		return nil, fmt.Errorf("parse max_drawdown: %w", err)
	}

	return &PersistentDailyState{
		Date:              j.Date,
		TradesExecuted:    j.TradesExecuted,
		TradesSuccessful:  j.TradesSuccessful,
		TradesFailed:      j.TradesFailed,
		VolumeUSD:         volumeUSD,
		ProfitUSD:         profitUSD,
		LossUSD:           lossUSD,
		NetPnLUSD:         netPnLUSD,
		GasCostUSD:        gasCostUSD,
		WinRate:           winRate,
		ConsecutiveLosses: j.ConsecutiveLosses,
		ConsecutiveWins:   j.ConsecutiveWins,
		PeakPnL:           peakPnL,
		Drawdown:          drawdown,
		MaxDrawdown:       maxDrawdown,
		CircuitBreakerOn:  j.CircuitBreakerOn,
		CircuitBreakerEnd: j.CircuitBreakerEnd,
	}, nil
}

// saveRiskStateToFile writes the risk state to a JSON file as backup.
func saveRiskStateToFile(state *PersistentDailyState) error {
	dir := filepath.Dir(riskStateBackupFile)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create backup dir %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(stateToJSON(state), "", "  ")
	if err != nil {
		return fmt.Errorf("marshal risk state: %w", err)
	}

	// Write to temp file first, then rename for atomicity
	tmpFile := riskStateBackupFile + ".tmp"
	if err := os.WriteFile(tmpFile, data, 0o640); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := os.Rename(tmpFile, riskStateBackupFile); err != nil {
		return fmt.Errorf("rename backup file: %w", err)
	}

	logger.Info("Risk state saved to file backup",
		logger.String("file", riskStateBackupFile),
		logger.Int("trades", state.TradesExecuted),
	)
	return nil
}

// loadDailyStatsFromFile loads risk state from the JSON backup file.
func (m *Manager) loadDailyStatsFromFile() error {
	data, err := os.ReadFile(riskStateBackupFile)
	if err != nil {
		return fmt.Errorf("read backup file: %w", err)
	}

	var j persistentDailyStateJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return fmt.Errorf("unmarshal backup file: %w", err)
	}

	// Only load if the backup is from today (don't carry over yesterday's stats)
	today := time.Now().Truncate(24 * time.Hour)
	if j.Date.Truncate(24 * time.Hour).Before(today) {
		logger.Info("File backup is from a previous day, skipping",
			logger.Time("backup_date", j.Date),
		)
		return nil
	}

	// Check staleness: if backup is older than 1 hour, warn but still load
	if time.Since(j.SavedAt) > time.Hour {
		logger.Warn("File backup is stale (>1h old)",
			logger.Time("saved_at", j.SavedAt),
			logger.String("age", time.Since(j.SavedAt).String()),
		)
	}

	state, err := jsonToState(&j)
	if err != nil {
		return fmt.Errorf("convert json to state: %w", err)
	}

	m.dailyStatsMu.Lock()
	m.dailyStats = &DailyStats{
		Date:              state.Date,
		TradesExecuted:    state.TradesExecuted,
		TradesSuccessful:  state.TradesSuccessful,
		TradesFailed:      state.TradesFailed,
		VolumeUSD:         state.VolumeUSD,
		ProfitUSD:         state.ProfitUSD,
		LossUSD:           state.LossUSD,
		NetPnLUSD:         state.NetPnLUSD,
		GasCostUSD:        state.GasCostUSD,
		WinRate:           state.WinRate,
		ConsecutiveLosses: state.ConsecutiveLosses,
		ConsecutiveWins:   state.ConsecutiveWins,
		PeakPnL:           state.PeakPnL,
		Drawdown:          state.Drawdown,
		MaxDrawdown:       state.MaxDrawdown,
		TradesPerHour:     make(map[int]int),
	}
	m.dailyStatsMu.Unlock()

	// Restore circuit breaker
	if state.CircuitBreakerOn && time.Now().Before(state.CircuitBreakerEnd) {
		m.circuitBreakerMu.Lock()
		m.circuitBreakerTripped.Store(true)
		m.circuitBreakerUntil = state.CircuitBreakerEnd
		m.circuitBreakerMu.Unlock()
		logger.Warn("Circuit breaker restored from file backup",
			logger.Time("until", state.CircuitBreakerEnd),
		)
	}

	logger.Info("Daily stats loaded from file backup",
		logger.Int("trades", state.TradesExecuted),
		logger.String("loss_usd", state.LossUSD.String()),
		logger.String("profit_usd", state.ProfitUSD.String()),
		logger.String("net_pnl", state.NetPnLUSD.String()),
		logger.Int("consecutive_losses", state.ConsecutiveLosses),
		logger.Time("saved_at", j.SavedAt),
	)

	return nil
}
