package memory

import (
	"time"

	"github.com/shopspring/decimal"
)

// MemoryType represents the type of memory storage
type MemoryType string

const (
	MemoryShortTerm MemoryType = "short_term" // RAM, 30 min TTL
	MemoryMidTerm   MemoryType = "mid_term"   // PostgreSQL, 7 days
	MemoryLongTerm  MemoryType = "long_term"  // ClickHouse, forever (aggregated)
)

// PriceMemory stores price data
type PriceMemory struct {
	Chain       string          `json:"chain"`
	DEX         string          `json:"dex"`
	PoolAddress string          `json:"pool_address"`
	Token0      string          `json:"token0"`
	Token1      string          `json:"token1"`
	Price       decimal.Decimal `json:"price"`
	Reserve0    decimal.Decimal `json:"reserve0"`
	Reserve1    decimal.Decimal `json:"reserve1"`
	Liquidity   decimal.Decimal `json:"liquidity_usd"`
	BlockNumber uint64          `json:"block_number"`
	Timestamp   time.Time       `json:"timestamp"`
}

// TradeMemory stores trade execution data
type TradeMemory struct {
	ID          string          `json:"id"`
	Chain       string          `json:"chain"`
	DEX         string          `json:"dex"`
	PoolAddress string          `json:"pool_address"`
	TokenIn     string          `json:"token_in"`
	TokenOut    string          `json:"token_out"`
	AmountIn    decimal.Decimal `json:"amount_in"`
	AmountOut   decimal.Decimal `json:"amount_out"`
	ExpectedOut decimal.Decimal `json:"expected_out"`
	SlippagePct decimal.Decimal `json:"slippage_pct"`
	GasCost     decimal.Decimal `json:"gas_cost"`
	GasPrice    decimal.Decimal `json:"gas_price"`
	ProfitUSD   decimal.Decimal `json:"profit_usd"`
	ProfitPct   decimal.Decimal `json:"profit_pct"`
	Success     bool            `json:"success"`
	FailReason  string          `json:"fail_reason"`
	TxHash      string          `json:"tx_hash"`
	BlockNumber uint64          `json:"block_number"`
	LatencyMs   int64           `json:"latency_ms"`
	IsSimulated bool            `json:"is_simulated"`
	Timestamp   time.Time       `json:"timestamp"`
}

// ArbitrageMemory stores arbitrage opportunity data
type ArbitrageMemory struct {
	ID              string          `json:"id"`
	Chain           string          `json:"chain"`
	Type            string          `json:"type"` // two_leg, triangular
	Pools           []string        `json:"pools"`
	DEXes           []string        `json:"dexes"`
	TokenPath       []string        `json:"token_path"`
	SpreadBps       int             `json:"spread_bps"`
	ExpectedProfit  decimal.Decimal `json:"expected_profit"`
	ActualProfit    decimal.Decimal `json:"actual_profit"`
	WasExecuted     bool            `json:"was_executed"`
	WasSuccessful   bool            `json:"was_successful"`
	DetectionTimeMs int64           `json:"detection_time_ms"`
	ExecutionTimeMs int64           `json:"execution_time_ms"`
	Timestamp       time.Time       `json:"timestamp"`
}

// NodeMemory stores node state for persistence
type NodeMemory struct {
	NodeID      string          `json:"node_id"`
	Address     string          `json:"address"`
	Chain       string          `json:"chain"`
	DEX         string          `json:"dex"`
	LifeForce   float64         `json:"life_force"`
	Confidence  float64         `json:"confidence"`
	TradeCount  int             `json:"trade_count"`
	SuccessRate float64         `json:"success_rate"`
	TotalProfit decimal.Decimal `json:"total_profit"`
	Timestamp   time.Time       `json:"timestamp"`
}

// ConnectionMemory stores connection state for persistence
type ConnectionMemory struct {
	ConnectionID string    `json:"connection_id"`
	SourceID     string    `json:"source_id"`
	TargetID     string    `json:"target_id"`
	Weight       float64   `json:"weight"`
	Strength     float64   `json:"strength"`
	LTPCount     int       `json:"ltp_count"`
	LTDCount     int       `json:"ltd_count"`
	Timestamp    time.Time `json:"timestamp"`
}

// AggregatedStats for long-term memory
type AggregatedStats struct {
	Chain            string          `json:"chain"`
	DEX              string          `json:"dex"`
	Period           string          `json:"period"` // hourly, daily, weekly
	PeriodStart      time.Time       `json:"period_start"`
	TotalTrades      int             `json:"total_trades"`
	SuccessfulTrades int             `json:"successful_trades"`
	TotalVolume      decimal.Decimal `json:"total_volume"`
	TotalProfit      decimal.Decimal `json:"total_profit"`
	TotalLoss        decimal.Decimal `json:"total_loss"`
	AvgSlippage      decimal.Decimal `json:"avg_slippage"`
	AvgLatencyMs     int64           `json:"avg_latency_ms"`
	BestTrade        decimal.Decimal `json:"best_trade"`
	WorstTrade       decimal.Decimal `json:"worst_trade"`
}

// TokenStats for long-term token performance
type TokenStats struct {
	TokenAddress    string          `json:"token_address"`
	Chain           string          `json:"chain"`
	Period          string          `json:"period"`
	PeriodStart     time.Time       `json:"period_start"`
	TradeCount      int             `json:"trade_count"`
	TotalVolume     decimal.Decimal `json:"total_volume"`
	AvgPrice        decimal.Decimal `json:"avg_price"`
	MinPrice        decimal.Decimal `json:"min_price"`
	MaxPrice        decimal.Decimal `json:"max_price"`
	PriceVolatility decimal.Decimal `json:"price_volatility"`
	HoneypotFlags   int             `json:"honeypot_flags"`
}

// PoolStats for long-term pool performance
type PoolStats struct {
	PoolAddress      string          `json:"pool_address"`
	Chain            string          `json:"chain"`
	DEX              string          `json:"dex"`
	Period           string          `json:"period"`
	PeriodStart      time.Time       `json:"period_start"`
	TradeCount       int             `json:"trade_count"`
	ArbOpportunities int             `json:"arb_opportunities"`
	SuccessRate      float64         `json:"success_rate"`
	TotalProfit      decimal.Decimal `json:"total_profit"`
	AvgLiquidity     decimal.Decimal `json:"avg_liquidity"`
	AvgSlippage      decimal.Decimal `json:"avg_slippage"`
}

// ConsolidationTask represents a pending memory consolidation
type ConsolidationTask struct {
	SourceType MemoryType
	TargetType MemoryType
	DataType   string // price, trade, arb, node, connection
	OlderThan  time.Duration
	BatchSize  int
}
