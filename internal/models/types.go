package models

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"
)

// Response is the standard API response format
type Response struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data,omitempty"`
	Error   string      `json:"error,omitempty"`
	Code    string      `json:"code,omitempty"`
	Time    time.Time   `json:"time"`
}

// PaginatedResponse is the standard paginated response format
type PaginatedResponse struct {
	Items      interface{} `json:"items"`
	Total      int64       `json:"total"`
	Page       int         `json:"page"`
	PageSize   int         `json:"pageSize"`
	TotalPages int         `json:"totalPages"`
}

// ChainType represents supported blockchain chains
type ChainType string

const (
	ChainTON      ChainType = "ton"
	ChainBSC      ChainType = "bsc"
	ChainArbitrum ChainType = "arbitrum"
	ChainBase     ChainType = "base"
	ChainSolana   ChainType = "solana"
)

// TradeStatus represents trade execution status
type TradeStatus string

const (
	TradeStatusPending  TradeStatus = "pending"
	TradeStatusSuccess  TradeStatus = "success"
	TradeStatusFailed   TradeStatus = "failed"
	TradeStatusReverted TradeStatus = "reverted"
)

// TradeType represents arbitrage trade type
type TradeType string

const (
	TradeTypeDirect     TradeType = "direct"
	TradeTypeTriangular TradeType = "triangular"
	TradeTypeMultiHop   TradeType = "multi_hop"
)

// TradingMode represents trading operation mode
type TradingMode string

const (
	TradingModeAuto   TradingMode = "auto"
	TradingModeAlert  TradingMode = "alert"
	TradingModeDryRun TradingMode = "dry_run"
)

// AIMode represents AI decision mode
type AIMode string

const (
	AIModeConservative AIMode = "conservative"
	AIModeModerate     AIMode = "moderate"
	AIModeAggressive   AIMode = "aggressive"
)

// AlertLevel represents notification alert level
type AlertLevel string

const (
	AlertLevelInfo    AlertLevel = "info"
	AlertLevelWarning AlertLevel = "warning"
	AlertLevelError   AlertLevel = "error"
)

// Auth Types

// User represents a user in the system
type User struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"createdAt"`
}

// AuthResponse is the response for auth endpoints
type AuthResponse struct {
	Token string `json:"token"`
	User  *User  `json:"user"`
}

// LoginRequest is the request for login
type LoginRequest struct {
	Email    string `json:"email" binding:"required,email"`
	Password string `json:"password" binding:"required,min=8"`
}

// RegisterRequest is the request for registration
type RegisterRequest struct {
	Email           string `json:"email" binding:"required,email"`
	Password        string `json:"password" binding:"required,min=8"`
	ConfirmPassword string `json:"confirmPassword" binding:"required,eqfield=Password"`
}

// ForgotPasswordRequest is the request for password reset initiation
type ForgotPasswordRequest struct {
	Email string `json:"email" binding:"required,email"`
}

// ResetPasswordRequest is the request for password reset
type ResetPasswordRequest struct {
	Token    string `json:"token" binding:"required"`
	Password string `json:"password" binding:"required,min=8"`
}

// Balance Types

// TokenBalance represents a token balance
type TokenBalance struct {
	Token      string          `json:"token"`
	Symbol     string          `json:"symbol"`
	Balance    string          `json:"balance"`
	BalanceUsd decimal.Decimal `json:"balanceUsd"`
	Decimals   int             `json:"decimals"`
	Price      decimal.Decimal `json:"price"`
	Change24h  decimal.Decimal `json:"change24h"`
}

// ChainBalance represents balance for a chain
type ChainBalance struct {
	Chain         ChainType       `json:"chain"`
	WalletAddress string          `json:"walletAddress"`
	TotalUsd      decimal.Decimal `json:"totalUsd"`
	GasBalance    string          `json:"gasBalance"`
	GasBalanceUsd decimal.Decimal `json:"gasBalanceUsd"`
	Tokens        []*TokenBalance `json:"tokens"`
}

// BalanceHistory represents historical balance data
type BalanceHistory struct {
	Timestamp time.Time       `json:"timestamp"`
	TotalUsd  decimal.Decimal `json:"totalUsd"`
}

// Trade Types

// Trade represents an executed trade
type Trade struct {
	ID              string          `json:"id"`
	Chain           ChainType       `json:"chain"`
	Type            TradeType       `json:"type"`
	Tokens          []string        `json:"tokens"`
	Dexes           []string        `json:"dexes"`
	AmountIn        string          `json:"amountIn"`
	AmountOut       string          `json:"amountOut"`
	ExpectedOut     string          `json:"expectedOut"`
	ProfitUsd       decimal.Decimal `json:"profitUsd"`
	GasCostUsd      decimal.Decimal `json:"gasCostUsd"`
	Slippage        decimal.Decimal `json:"slippage"`
	Status          TradeStatus     `json:"status"`
	TxHash          string          `json:"txHash"`
	Timestamp       time.Time       `json:"timestamp"`
	ExecutionTimeMs int64           `json:"executionTimeMs"`
	AIConfidence    int             `json:"aiConfidence"`
	AIRiskScore     int             `json:"aiRiskScore"`
	ErrorMessage    string          `json:"errorMessage,omitempty"`
}

// TradeStats represents trade statistics
type TradeStats struct {
	TotalTrades       int             `json:"totalTrades"`
	ProfitableTrades  int             `json:"profitableTrades"`
	TotalVolumeUsd    decimal.Decimal `json:"totalVolumeUsd"`
	GrossProfitUsd    decimal.Decimal `json:"grossProfitUsd"`
	GasCostsUsd       decimal.Decimal `json:"gasCostsUsd"`
	NetProfitUsd      decimal.Decimal `json:"netProfitUsd"`
	WinRate           decimal.Decimal `json:"winRate"`
	AvgProfitPerTrade decimal.Decimal `json:"avgProfitPerTrade"`
	AvgExecutionTime  decimal.Decimal `json:"avgExecutionTime"`
}

// TradeFilter represents filter parameters for trades
type TradeFilter struct {
	Chain    ChainType   `form:"chain"`
	Status   TradeStatus `form:"status"`
	Type     TradeType   `form:"type"`
	DateFrom string      `form:"dateFrom"`
	DateTo   string      `form:"dateTo"`
	Page     int         `form:"page,default=1"`
	PageSize int         `form:"pageSize,default=20"`
}

// Opportunity Types

// Opportunity represents an arbitrage opportunity
type Opportunity struct {
	ID                 string          `json:"id"`
	Chain              ChainType       `json:"chain"`
	Type               TradeType       `json:"type"`
	Tokens             []string        `json:"tokens"`
	Dexes              []string        `json:"dexes"`
	SpreadPercent      decimal.Decimal `json:"spreadPercent"`
	LiquidityUsd       decimal.Decimal `json:"liquidityUsd"`
	EstimatedProfitUsd decimal.Decimal `json:"estimatedProfitUsd"`
	GasCostUsd         decimal.Decimal `json:"gasCostUsd"`
	NetProfitUsd       decimal.Decimal `json:"netProfitUsd"`
	SafetyScore        int             `json:"safetyScore"`
	Timestamp          time.Time       `json:"timestamp"`
	ExpiresAt          time.Time       `json:"expiresAt"`
}

// OpportunityFilter represents filter parameters for opportunities
type OpportunityFilter struct {
	Chain     ChainType       `form:"chain"`
	Type      TradeType       `form:"type"`
	MinProfit decimal.Decimal `form:"minProfit"`
	DateFrom  time.Time       `form:"dateFrom"`
	DateTo    time.Time       `form:"dateTo"`
	Page      int             `form:"page,default=1"`
	PageSize  int             `form:"pageSize,default=20"`
	Offset    int             `form:"offset,default=0"`
	Limit     int             `form:"limit,default=50"`
}

// Settings Types

// AllSettings represents all system settings
type AllSettings struct {
	Trading       *TradingSettings      `json:"trading"`
	Risk          *RiskSettings         `json:"risk"`
	Security      *SecuritySettings     `json:"security"`
	AI            *AISettings           `json:"ai"`
	Notifications *NotificationSettings `json:"notifications"`
}

// TradingSettings represents trading configuration
type TradingSettings struct {
	Mode               TradingMode       `json:"mode"`
	BaseAssets         map[string]string `json:"baseAssets"`
	MinSpreadPercent   decimal.Decimal   `json:"minSpreadPercent"`
	MinLiquidityUsd    decimal.Decimal   `json:"minLiquidityUsd"`
	MaxSlippagePercent decimal.Decimal   `json:"maxSlippagePercent"`
	MinProfitUsd       decimal.Decimal   `json:"minProfitUsd"`
	GasMultiplier      decimal.Decimal   `json:"gasMultiplier"`
	MaxGasCostUsd      decimal.Decimal   `json:"maxGasCostUsd"`
	MaxPriceImpactPct  decimal.Decimal   `json:"maxPriceImpactPct"`
}

// RiskSettings represents risk management configuration
type RiskSettings struct {
	MaxTradeUsd              decimal.Decimal `json:"maxTradeUsd"`
	MaxTradePercent          decimal.Decimal `json:"maxTradePercent"`
	DailyLossLimitUsd        decimal.Decimal `json:"dailyLossLimitUsd"`
	MaxConsecutiveLosses     int             `json:"maxConsecutiveLosses"`
	CooldownAfterLossSeconds int             `json:"cooldownAfterLossSeconds"`
	StopLossEnabled          bool            `json:"stopLossEnabled"`
	StopLossPercent          decimal.Decimal `json:"stopLossPercent"`
	TakeProfitEnabled        bool            `json:"takeProfitEnabled"`
	TakeProfitPercent        decimal.Decimal `json:"takeProfitPercent"`
	MaxTradesPerDay          int             `json:"maxTradesPerDay"`
}

// SecuritySettings represents security configuration
type SecuritySettings struct {
	HoneypotCheck      bool `json:"honeypotCheck"`
	MinSafetyScore     int  `json:"minSafetyScore"`
	SimulationRequired bool `json:"simulationRequired"`
	WhitelistOnly      bool `json:"whitelistOnly"`
}

// AISettings represents AI configuration
type AISettings struct {
	Mode                AIMode `json:"mode"`
	EnableTriangular    bool   `json:"enableTriangular"`
	AllowNewTokens      bool   `json:"allowNewTokens"`
	Enabled             bool   `json:"enabled"`
	ConfidenceThreshold int    `json:"confidenceThreshold"`
	UseMarketSentiment  bool   `json:"useMarketSentiment"`
	UsePricePredictor   bool   `json:"usePricePredictor"`
	UseRiskAnalyzer     bool   `json:"useRiskAnalyzer"`
	ModelVersion        string `json:"modelVersion"`
	MinConfidence       int    `json:"minConfidence"`
	MaxRiskScore        int    `json:"maxRiskScore"`
}

// NotificationSettings represents notification configuration
type NotificationSettings struct {
	TelegramEnabled   bool            `json:"telegramEnabled"`
	TelegramChatId    string          `json:"telegramChatId"`
	NotifyOnTrade     bool            `json:"notifyOnTrade"`
	NotifyOnProfit    bool            `json:"notifyOnProfit"`
	NotifyOnLoss      bool            `json:"notifyOnLoss"`
	NotifyOnError     bool            `json:"notifyOnError"`
	DailyReportTime   string          `json:"dailyReportTime"`
	EmailEnabled      bool            `json:"emailEnabled"`
	MinProfitToNotify decimal.Decimal `json:"minProfitToNotify"`
}

// TokenListItem represents a token in whitelist/blacklist
type TokenListItem struct {
	Chain   ChainType `json:"chain"`
	Address string    `json:"address"`
	Symbol  string    `json:"symbol"`
	Name    string    `json:"name"`
	AddedAt time.Time `json:"addedAt"`
}

// AddTokenRequest is the request to add a token to list
type AddTokenRequest struct {
	Chain   ChainType `json:"chain" binding:"required"`
	Address string    `json:"address" binding:"required"`
	Symbol  string    `json:"symbol"` // Optional - user can provide if known
	Name    string    `json:"name"`   // Optional - user can provide if known
}

// Control/Status Types

// ChainStatus represents status of a blockchain connection
type ChainStatus struct {
	Connected     bool   `json:"connected"`
	LastBlock     uint64 `json:"lastBlock"`
	GasPrice      string `json:"gasPrice"`
	WalletAddress string `json:"walletAddress"`
}

// SystemStatus represents the full system status
type SystemStatus struct {
	Running       bool                    `json:"running"`
	IsRunning     bool                    `json:"isRunning"`
	Paused        bool                    `json:"paused"`
	Uptime        int64                   `json:"uptime"`
	LastTradeAt   *time.Time              `json:"lastTradeAt"`
	Chains        map[string]*ChainStatus `json:"chains"`
	WsConnected   bool                    `json:"wsConnected"`
	APILatencyMs  int64                   `json:"apiLatencyMs"`
	ActiveWorkers int                     `json:"activeWorkers"`
	QueueSize     int                     `json:"queueSize"`
	LastUpdated   time.Time               `json:"lastUpdated"`
}

// RebalanceRequest is the request for rebalancing
type RebalanceRequest struct {
	Chain ChainType `json:"chain,omitempty"`
}

// Analytics Types

// DailyStats represents daily trading statistics
type DailyStats struct {
	Date             string          `json:"date"`
	Chain            ChainType       `json:"chain"`
	TotalTrades      int             `json:"totalTrades"`
	ProfitableTrades int             `json:"profitableTrades"`
	TotalVolumeUsd   decimal.Decimal `json:"totalVolumeUsd"`
	GrossProfitUsd   decimal.Decimal `json:"grossProfitUsd"`
	GasCostsUsd      decimal.Decimal `json:"gasCostsUsd"`
	NetProfitUsd     decimal.Decimal `json:"netProfitUsd"`
	WinRate          decimal.Decimal `json:"winRate"`
}

// PnLEntry represents a P&L data point
type PnLEntry struct {
	Timestamp     time.Time       `json:"timestamp"`
	Equity        decimal.Decimal `json:"equity"`
	DailyPnl      decimal.Decimal `json:"dailyPnl"`
	CumulativePnl decimal.Decimal `json:"cumulativePnl"`
}

// TokenStats represents token-level statistics
type TokenStats struct {
	Token     string          `json:"token"`
	Symbol    string          `json:"symbol"`
	Trades    int             `json:"trades"`
	VolumeUsd decimal.Decimal `json:"volumeUsd"`
	ProfitUsd decimal.Decimal `json:"profitUsd"`
	WinRate   decimal.Decimal `json:"winRate"`
}

// ChainStats represents chain-level statistics
type ChainStats struct {
	Chain            ChainType       `json:"chain"`
	Trades           int             `json:"trades"`
	VolumeUsd        decimal.Decimal `json:"volumeUsd"`
	ProfitUsd        decimal.Decimal `json:"profitUsd"`
	WinRate          decimal.Decimal `json:"winRate"`
	AvgExecutionTime decimal.Decimal `json:"avgExecutionTime"`
}

// AnalyticsSummary represents overall analytics summary
type AnalyticsSummary struct {
	TotalProfitUsd decimal.Decimal `json:"totalProfitUsd"`
	TotalVolumeUsd decimal.Decimal `json:"totalVolumeUsd"`
	TotalTrades    int             `json:"totalTrades"`
	WinRate        decimal.Decimal `json:"winRate"`
	BestDay        *DayPnL         `json:"bestDay"`
	WorstDay       *DayPnL         `json:"worstDay"`
}

// DayPnL represents a day's P&L
type DayPnL struct {
	Date      string          `json:"date"`
	ProfitUsd decimal.Decimal `json:"profitUsd"`
}

// WebSocket Types

// WSMessage represents a WebSocket message
type WSMessage struct {
	Type string      `json:"type"`
	Data interface{} `json:"data,omitempty"`
	Time time.Time   `json:"time"`
}

// WSIncomingMessage represents an incoming WebSocket message
type WSIncomingMessage struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
}

// WSAlert represents an alert message
type WSAlert struct {
	Level   AlertLevel `json:"level"`
	Title   string     `json:"title"`
	Message string     `json:"message"`
}

// WSPriceUpdate represents a price update message
type WSPriceUpdate struct {
	Chain     ChainType       `json:"chain"`
	Pair      string          `json:"pair"`
	Dex       string          `json:"dex"`
	Price     string          `json:"price"`
	Change24h decimal.Decimal `json:"change24h"`
}

// WSBalanceUpdate represents a balance update message
type WSBalanceUpdate struct {
	Chain      ChainType       `json:"chain"`
	Token      string          `json:"token"`
	Balance    string          `json:"balance"`
	BalanceUsd decimal.Decimal `json:"balanceUsd"`
}
