package interfaces

import (
	"context"
	"math/big"
	"time"

	"github.com/shopspring/decimal"
)

// Application interface for app access
type Application interface {
	GetStatus() *AppStatus
	IsRunning() bool
	IsPaused() bool
	Pause()
	Resume()
}

// AppStatus represents application status
type AppStatus struct {
	Running          bool                   `json:"running"`
	Paused           bool                   `json:"paused"`
	Environment      string                 `json:"environment"`
	TradingMode      string                 `json:"trading_mode"`
	Uptime           time.Duration          `json:"uptime"`
	Chains           map[string]ChainStatus `json:"chains"`
	StateStats       interface{}            `json:"state_stats,omitempty"`
	YellowstoneStats interface{}            `json:"yellowstone_stats,omitempty"`
}

// ChainStatus represents a blockchain chain status
type ChainStatus struct {
	Enabled     bool   `json:"enabled"`
	Healthy     bool   `json:"healthy"`
	BlockNumber uint64 `json:"block_number,omitempty"`
	GasPrice    string `json:"gas_price,omitempty"`
}

// OpportunityProvider provides arbitrage opportunities
type OpportunityProvider interface {
	GetOpportunities() []*Opportunity
	GetOpportunity(id string) (*Opportunity, bool)
	GetOpportunityHistory(ctx context.Context, chain, oppType string, minProfit decimal.Decimal, offset, limit int) ([]*Opportunity, int64, error)
	OpportunityChan() <-chan *Opportunity
	// GetSettings returns current filter settings: minSpreadBps, minProfitUSD, maxSlippagePct, minLiquidityUSD
	GetSettings() (minSpreadBps int, minProfitUSD, maxSlippagePct, minLiquidityUSD decimal.Decimal)
}

// Opportunity represents an arbitrage opportunity
type Opportunity struct {
	ID                    string          `json:"id"`
	Type                  string          `json:"type"`
	Status                string          `json:"status"`
	Chain                 string          `json:"chain"`
	Tokens                []string        `json:"tokens"`
	BaseToken             string          `json:"base_token"`
	SpreadPct             decimal.Decimal `json:"spread_pct"`
	SpreadBps             int             `json:"spread_bps"`
	EstimatedProfitUSD    decimal.Decimal `json:"estimated_profit_usd"`
	EstimatedProfitPct    decimal.Decimal `json:"estimated_profit_pct"`
	OptimalAmountIn       *big.Int        `json:"optimal_amount_in"`
	OptimalAmountInUSD    decimal.Decimal `json:"optimal_amount_in_usd"`
	EstimatedGasUSD       decimal.Decimal `json:"estimated_gas_usd"`
	EstimatedGas          uint64          `json:"estimated_gas"`
	AvailableLiquidityUSD decimal.Decimal `json:"available_liquidity_usd"`
	LiquidityImpact       decimal.Decimal `json:"liquidity_impact"`
	DetectedAt            time.Time       `json:"detected_at"`
	LastSeenAt            time.Time       `json:"last_seen_at"`
	ExpiresAt             time.Time       `json:"expires_at"`
	ValidityWindow        time.Duration   `json:"validity_window"`
	Duration              time.Duration   `json:"duration"`
	DurationSec           float64         `json:"duration_sec"`
	GasPrice              uint64          `json:"gas_price"`
	Path                  []*TradeLeg     `json:"path"`
}

// TradeLeg represents a single leg of a trade
type TradeLeg struct {
	Index       int             `json:"index"`
	DEX         string          `json:"dex"`
	Pool        string          `json:"pool"`
	TokenIn     string          `json:"token_in"`
	TokenOut    string          `json:"token_out"`
	TokenInDec  uint8           `json:"token_in_dec"`
	TokenOutDec uint8           `json:"token_out_dec"`
	Price       decimal.Decimal `json:"price"`
	PoolFee     uint32          `json:"pool_fee"`
}

// TradeExecutor executes trades
type TradeExecutor interface {
	Execute(ctx context.Context, req *ExecutionRequest) (*ExecutionResult, error)
	IsPaused() bool
	Pause()
	Resume()
	GetPendingTrades() []*ExecutionResult
	CancelTrade(ctx context.Context, tradeID string) error
	WaitForPendingTrades(ctx context.Context, timeout time.Duration) error
	GetActiveWorkerCount() int
	ResultChan() <-chan *ExecutionResult
}

// PriceProvider provides price data
type PriceProvider interface {
	GetPrice(chain, dex, tokenIn, tokenOut string) (decimal.Decimal, bool)
	GetGasPrice(chain string) (decimal.Decimal, bool)
	GetChange24h(chain, token string) (decimal.Decimal, bool)
}

// ExecutionRequest is a request to execute a trade
type ExecutionRequest struct {
	OpportunityID string          `json:"opportunity_id"`
	Opportunity   *Opportunity    `json:"opportunity"`
	AmountIn      *big.Int        `json:"amount_in"`
	MaxSlippage   decimal.Decimal `json:"max_slippage"`
	Deadline      time.Time       `json:"deadline"`
}

// ExecutionResult is the result of a trade execution
type ExecutionResult struct {
	ID                string          `json:"id"`
	OpportunityID     string          `json:"opportunityId"`
	Status            string          `json:"status"`
	TxHash            string          `json:"txHash"`
	TxHashes          []string        `json:"txHashes,omitempty"`
	AmountIn          *big.Int        `json:"amountIn"`
	AmountOut         *big.Int        `json:"amountOut"`
	ExpectedOut       *big.Int        `json:"expectedOut"`
	ExpectedProfitUSD decimal.Decimal `json:"expectedProfitUsd"`
	ActualProfitUSD   decimal.Decimal `json:"profitUsd"`
	ActualSlippage    decimal.Decimal `json:"slippage"`
	GasUsed           uint64          `json:"gasUsed"`
	GasCostUSD        decimal.Decimal `json:"gasCostUsd"`
	ExecutionTime     time.Duration   `json:"executionTimeMs"`
	Latency           time.Duration   `json:"latency"`
	Error             string          `json:"errorMessage,omitempty"`
	SubmittedAt       time.Time       `json:"submittedAt"`
	ConfirmedAt       time.Time       `json:"confirmedAt,omitempty"`

	// Chain identification
	Chain string `json:"chain"` // "base", "arbitrum", "bsc", etc.

	// Execution mode tracking
	ExecutionMode   string `json:"executionMode"`             // "direct", "contract", "onchain"
	ContractAddress string `json:"contractAddress,omitempty"` // Smart contract called (0x...)
	FlashLoanSource string `json:"flashLoanSource,omitempty"` // "balancer", "uniswap_v2", "uniswap_v3", "own_funds"

	// Gas details
	GasPrice    uint64 `json:"gasPrice"`    // Gas price in wei
	BlockNumber uint64 `json:"blockNumber"` // Block number

	// Per-leg details
	Legs []*LegResult `json:"legs,omitempty"` // Swap leg details
}

// LegResult represents the result of a single swap leg
type LegResult struct {
	Index     int    `json:"index"`
	DEX       string `json:"dex"`
	Pool      string `json:"pool"` // Pool contract address
	TokenIn   string `json:"tokenIn"`
	TokenOut  string `json:"tokenOut"`
	AmountIn  string `json:"amountIn,omitempty"`  // String to avoid bigint issues
	AmountOut string `json:"amountOut,omitempty"` // String to avoid bigint issues
	Slippage  string `json:"slippage,omitempty"`  // decimal string
	GasUsed   uint64 `json:"gasUsed,omitempty"`
	TxHash    string `json:"txHash,omitempty"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
}

// RiskManager manages trading risk
type RiskManager interface {
	IsTradingEnabled() bool
	EnableTrading()
	DisableTrading()
	CheckTrade(amountUSD decimal.Decimal) (bool, string)
	GetDailyStats() *DailyStats
	GetLimits() *RiskLimits
	RecordTradeResult(profitUSD decimal.Decimal, amountUSD decimal.Decimal, success bool)
	EmergencyStop(reason string)
	EventChan() <-chan *RiskEvent
}

// RiskEvent represents a risk event
type RiskEvent struct {
	Type      string      `json:"type"`
	Severity  string      `json:"severity"`
	Message   string      `json:"message"`
	Data      interface{} `json:"data,omitempty"`
	Timestamp time.Time   `json:"timestamp"`
}

// DailyStats represents daily trading statistics
type DailyStats struct {
	Date              time.Time       `json:"date"`
	TradesExecuted    int             `json:"trades_executed"`
	TradesSuccessful  int             `json:"trades_successful"`
	TradesFailed      int             `json:"trades_failed"`
	ProfitUSD         decimal.Decimal `json:"profit_usd"`
	LossUSD           decimal.Decimal `json:"loss_usd"`
	NetPnLUSD         decimal.Decimal `json:"net_pnl_usd"`
	VolumeUSD         decimal.Decimal `json:"volume_usd"`
	WinRate           decimal.Decimal `json:"win_rate"`
	ConsecutiveLosses int             `json:"consecutive_losses"`
	ConsecutiveWins   int             `json:"consecutive_wins"`
	TradesPerHour     map[int]int     `json:"trades_per_hour"`
	PeakPnL           decimal.Decimal `json:"peak_pnl"`
	Drawdown          decimal.Decimal `json:"drawdown"`
	MaxDrawdown       decimal.Decimal `json:"max_drawdown"`
}

// RiskLimits represents risk limits
type RiskLimits struct {
	MaxPositionUSD       decimal.Decimal `json:"max_position_usd"`
	MaxPositionPct       decimal.Decimal `json:"max_position_pct"`
	MaxDailyVolumeUSD    decimal.Decimal `json:"max_daily_volume_usd"`
	MaxDailyLossUSD      decimal.Decimal `json:"max_daily_loss_usd"`
	MaxDailyLossPct      decimal.Decimal `json:"max_daily_loss_pct"`
	MaxTotalLossUSD      decimal.Decimal `json:"max_total_loss_usd"`
	MaxConsecutiveLosses int             `json:"max_consecutive_losses"`
	MaxTradesPerDay      int             `json:"max_trades_per_day"`
	MaxTradesPerHour     int             `json:"max_trades_per_hour"`
	MinTimeBetweenTrades time.Duration   `json:"min_time_between_trades"`
	MaxGasCostUSD        decimal.Decimal `json:"max_gas_cost_usd"`
	MaxGasPriceGwei      decimal.Decimal `json:"max_gas_price_gwei"`
	MaxSlippagePct       decimal.Decimal `json:"max_slippage_pct"`
	MaxPriceImpactPct    decimal.Decimal `json:"max_price_impact_pct"`
	MinLiquidityUSD      decimal.Decimal `json:"min_liquidity_usd"`
	MinLiquidityRatio    decimal.Decimal `json:"min_liquidity_ratio"`
	MinSafetyScore       int             `json:"min_safety_score"`
	MaxBuyTax            decimal.Decimal `json:"max_buy_tax"`
	MaxSellTax           decimal.Decimal `json:"max_sell_tax"`
}

// SecurityChecker checks token security
type SecurityChecker interface {
	CheckToken(ctx context.Context, chain, token string) (*HoneypotResult, error)
	CheckTokenFast(chain, token string) (*HoneypotResult, bool)
	IsSafe(result *HoneypotResult) bool
}

// ScannerProvider provides scanner status and token resolution
type ScannerProvider interface {
	GetStatus() *ScannerStatus
	StatusBroadcastChan() <-chan *ScannerStatus
	GetTokenSymbol(chain, address string) string
}

// ScannerStatus represents scanner status
type ScannerStatus struct {
	Running      bool                `json:"running"`
	Stats        ScannerStats        `json:"stats"`
	Discovery    DiscoveryStatus     `json:"discovery"`
	ActiveChains []string            `json:"active_chains"`
	DEXesByChain map[string][]string `json:"dexes_by_chain"`
}

// ScannerStats holds scanner statistics
type ScannerStats struct {
	PriceUpdates      uint64    `json:"price_updates"`
	ReservesUpdates   uint64    `json:"reserves_updates"`
	GasUpdates        uint64    `json:"gas_updates"`
	BlockUpdates      uint64    `json:"block_updates"`
	SwapEvents        uint64    `json:"swap_events"`
	SyncEvents        uint64    `json:"sync_events"`
	Errors            uint64    `json:"errors"`
	LastUpdateTime    time.Time `json:"last_update_time"`
	AverageLatencyMs  int64     `json:"average_latency_ms"`
	PoolsMonitored    int       `json:"pools_monitored"`
	TokensMonitored   int       `json:"tokens_monitored"`
	ActiveConnections int       `json:"active_connections"`
}

// DiscoveryStatus holds the current discovery progress
type DiscoveryStatus struct {
	Phase         string                     `json:"phase"` // "idle", "discovering", "scanning", "complete"
	CurrentChain  string                     `json:"current_chain,omitempty"`
	CurrentDEX    string                     `json:"current_dex,omitempty"`
	ChainProgress map[string]*ChainDiscovery `json:"chain_progress"`
	TotalPools    int                        `json:"total_pools"`
	CommonPairs   int                        `json:"common_pairs"`
	StartedAt     time.Time                  `json:"started_at"`
	LastUpdate    time.Time                  `json:"last_update"`
	Message       string                     `json:"message,omitempty"`
}

// ChainDiscovery holds discovery progress for a chain
type ChainDiscovery struct {
	Chain       string                   `json:"chain"`
	DEXes       map[string]*DEXDiscovery `json:"dexes"`
	TotalPools  int                      `json:"total_pools"`
	CommonPairs int                      `json:"common_pairs"`
	Status      string                   `json:"status"` // "pending", "discovering", "complete", "error"
	Error       string                   `json:"error,omitempty"`
}

// DEXDiscovery holds discovery progress for a DEX
type DEXDiscovery struct {
	DEX           string   `json:"dex"`
	PoolsFound    int      `json:"pools_found"`
	HoneypotPools int      `json:"honeypot_pools"`
	ActivePools   int      `json:"active_pools"`
	Status        string   `json:"status"` // "pending", "discovering", "complete", "error"
	Error         string   `json:"error,omitempty"`
	TopPairs      []string `json:"top_pairs,omitempty"`
}

// HoneypotResult is the result of a honeypot check
type HoneypotResult struct {
	Token            string          `json:"token"`
	Chain            string          `json:"chain"`
	IsHoneypot       bool            `json:"is_honeypot"`
	SafetyScore      int             `json:"safety_score"`
	BuyTax           decimal.Decimal `json:"buy_tax"`
	SellTax          decimal.Decimal `json:"sell_tax"`
	Reasons          []string        `json:"reasons,omitempty"`
	CanBuy           bool            `json:"can_buy"`
	CanSell          bool            `json:"can_sell"`
	CheckedAt        time.Time       `json:"checked_at"`
	CheckedBy        string          `json:"checked_by"`
	Confidence       int             `json:"confidence"`
	IsVerified       bool            `json:"is_verified"`
	HasProxy         bool            `json:"has_proxy"`
	HasMintFunction  bool            `json:"has_mint_function"`
	HasPauseFunction bool            `json:"has_pause_function"`
	HasBlacklist     bool            `json:"has_blacklist"`
	OwnerAddress     string          `json:"owner_address"`
	IsRenounced      bool            `json:"is_renounced"`
	HolderCount      int             `json:"holder_count"`
	TopHolderPct     decimal.Decimal `json:"top_holder_pct"`
	CreatorHoldings  decimal.Decimal `json:"creator_holdings"`
	LiquidityUSD     decimal.Decimal `json:"liquidity_usd"`
	LiquidityLocked  bool            `json:"liquidity_locked"`
	LiquidityLockEnd time.Time       `json:"liquidity_lock_end,omitempty"`
}
