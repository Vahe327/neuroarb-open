package risk

import (
	"time"

	"github.com/shopspring/decimal"
)

// RiskLevel represents the risk level
type RiskLevel string

const (
	RiskLevelLow      RiskLevel = "low"
	RiskLevelMedium   RiskLevel = "medium"
	RiskLevelHigh     RiskLevel = "high"
	RiskLevelCritical RiskLevel = "critical"
)

// RiskAssessment represents a risk assessment result
type RiskAssessment struct {
	Level             RiskLevel       `json:"level"`
	Score             int             `json:"score"` // 0-100, lower is safer
	Approved          bool            `json:"approved"`
	Reasons           []string        `json:"reasons"`
	Warnings          []string        `json:"warnings"`
	Suggestions       []string        `json:"suggestions"`
	MaxAmount         decimal.Decimal `json:"max_amount"`         // Maximum allowed amount in USD
	RecommendedAmount decimal.Decimal `json:"recommended_amount"` // Recommended amount in USD
	AssessedAt        time.Time       `json:"assessed_at"`
}

// RiskLimits represents trading limits
type RiskLimits struct {
	// Position limits
	MaxPositionUSD    decimal.Decimal `json:"max_position_usd"`
	MaxPositionPct    decimal.Decimal `json:"max_position_pct"` // Percentage of balance
	MaxDailyVolumeUSD decimal.Decimal `json:"max_daily_volume_usd"`

	// Loss limits
	MaxDailyLossUSD      decimal.Decimal `json:"max_daily_loss_usd"`
	MaxDailyLossPct      decimal.Decimal `json:"max_daily_loss_pct"` // Percentage of balance
	MaxTotalLossUSD      decimal.Decimal `json:"max_total_loss_usd"`
	MaxConsecutiveLosses int             `json:"max_consecutive_losses"`

	// Trade limits
	MaxTradesPerDay      int           `json:"max_trades_per_day"`
	MaxTradesPerHour     int           `json:"max_trades_per_hour"`
	MinTimeBetweenTrades time.Duration `json:"min_time_between_trades"`

	// Gas limits
	MaxGasCostUSD   decimal.Decimal `json:"max_gas_cost_usd"`
	MaxGasPriceGwei decimal.Decimal `json:"max_gas_price_gwei"`

	// Slippage limits
	MaxSlippagePct    decimal.Decimal `json:"max_slippage_pct"`
	MaxPriceImpactPct decimal.Decimal `json:"max_price_impact_pct"`

	// Liquidity requirements
	MinLiquidityUSD   decimal.Decimal `json:"min_liquidity_usd"`
	MinLiquidityRatio decimal.Decimal `json:"min_liquidity_ratio"` // Trade size / liquidity

	// Token safety
	MinSafetyScore int             `json:"min_safety_score"`
	MaxBuyTax      decimal.Decimal `json:"max_buy_tax"`
	MaxSellTax     decimal.Decimal `json:"max_sell_tax"`

	// Risk level thresholds (percentage of MaxDailyLossUSD)
	HighRiskLossThreshold   decimal.Decimal `json:"high_risk_loss_threshold"`   // Default 0.8 (80%)
	MediumRiskLossThreshold decimal.Decimal `json:"medium_risk_loss_threshold"` // Default 0.5 (50%)
}

// DailyStats represents daily trading statistics
type DailyStats struct {
	Date              time.Time       `json:"date"`
	TradesExecuted    int             `json:"trades_executed"`
	TradesSuccessful  int             `json:"trades_successful"`
	TradesFailed      int             `json:"trades_failed"`
	VolumeUSD         decimal.Decimal `json:"volume_usd"`
	ProfitUSD         decimal.Decimal `json:"profit_usd"`
	LossUSD           decimal.Decimal `json:"loss_usd"`
	NetPnLUSD         decimal.Decimal `json:"net_pnl_usd"`
	GasCostUSD        decimal.Decimal `json:"gas_cost_usd"`
	WinRate           decimal.Decimal `json:"win_rate"`
	AverageProfit     decimal.Decimal `json:"average_profit"`
	AverageSlippage   decimal.Decimal `json:"average_slippage"`
	ConsecutiveLosses int             `json:"consecutive_losses"`
	ConsecutiveWins   int             `json:"consecutive_wins"`
	PeakPnL           decimal.Decimal `json:"peak_pnl"`
	Drawdown          decimal.Decimal `json:"drawdown"`
	MaxDrawdown       decimal.Decimal `json:"max_drawdown"`
	TradesPerHour     map[int]int     `json:"trades_per_hour"`
}

// RiskContext represents current risk context
type RiskContext struct {
	// Balance
	TotalBalanceUSD     decimal.Decimal `json:"total_balance_usd"`
	AvailableBalanceUSD decimal.Decimal `json:"available_balance_usd"`
	InPositionUSD       decimal.Decimal `json:"in_position_usd"`

	// Daily stats
	DailyStats *DailyStats `json:"daily_stats"`

	// Market conditions
	MarketVolatility  decimal.Decimal `json:"market_volatility"`
	GasPriceLevel     string          `json:"gas_price_level"` // low, normal, high
	NetworkCongestion string          `json:"network_congestion"`

	// Recent performance
	RecentWinRate     decimal.Decimal `json:"recent_win_rate"`
	RecentAvgSlippage decimal.Decimal `json:"recent_avg_slippage"`
	LastTradeResult   string          `json:"last_trade_result"`
	LastTradeTime     time.Time       `json:"last_trade_time"`
}

// RiskEvent represents a risk event
type RiskEvent struct {
	Type      RiskEventType `json:"type"`
	Severity  RiskLevel     `json:"severity"`
	Message   string        `json:"message"`
	Data      interface{}   `json:"data,omitempty"`
	Timestamp time.Time     `json:"timestamp"`
	Handled   bool          `json:"handled"`
}

// RiskEventType represents the type of risk event
type RiskEventType string

const (
	RiskEventDailyLossLimit    RiskEventType = "daily_loss_limit"
	RiskEventConsecutiveLosses RiskEventType = "consecutive_losses"
	RiskEventHighDrawdown      RiskEventType = "high_drawdown"
	RiskEventHighSlippage      RiskEventType = "high_slippage"
	RiskEventHighGas           RiskEventType = "high_gas"
	RiskEventLowLiquidity      RiskEventType = "low_liquidity"
	RiskEventHoneypotDetected  RiskEventType = "honeypot_detected"
	RiskEventPositionLimit     RiskEventType = "position_limit"
	RiskEventTradeLimit        RiskEventType = "trade_limit"
	RiskEventEmergencyStop     RiskEventType = "emergency_stop"
)

// RiskConfig holds risk management configuration
type RiskConfig struct {
	// Limits
	Limits *RiskLimits `json:"limits"`

	// Thresholds
	HighRiskThreshold     int `json:"high_risk_threshold"`
	CriticalRiskThreshold int `json:"critical_risk_threshold"`

	// Circuit breakers
	EnableCircuitBreaker    bool          `json:"enable_circuit_breaker"`
	CircuitBreakerThreshold int           `json:"circuit_breaker_threshold"`
	CircuitBreakerCooldown  time.Duration `json:"circuit_breaker_cooldown"`

	// Adaptive settings
	EnableAdaptive bool          `json:"enable_adaptive"`
	AdaptiveWindow time.Duration `json:"adaptive_window"`

	// Notifications
	NotifyOnHighRisk bool `json:"notify_on_high_risk"`
	NotifyOnCritical bool `json:"notify_on_critical"`
}

// RiskStats holds risk manager statistics
type RiskStats struct {
	TotalAssessments    uint64    `json:"total_assessments"`
	ApprovedAssessments uint64    `json:"approved_assessments"`
	RejectedAssessments uint64    `json:"rejected_assessments"`
	CircuitBreakerTrips uint64    `json:"circuit_breaker_trips"`
	RiskEventsGenerated uint64    `json:"risk_events_generated"`
	CurrentRiskLevel    RiskLevel `json:"current_risk_level"`
	LastAssessmentTime  time.Time `json:"last_assessment_time"`
	TradingEnabled      bool      `json:"trading_enabled"`
}

// PortfolioState represents portfolio state
type PortfolioState struct {
	Balances   map[string]map[string]decimal.Decimal `json:"balances"` // chain -> token -> amount
	TotalUSD   decimal.Decimal                       `json:"total_usd"`
	LastUpdate time.Time                             `json:"last_update"`
}
