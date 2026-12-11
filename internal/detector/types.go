package detector

import (
	"math/big"
	"time"

	"github.com/shopspring/decimal"
	"neuroarb/internal/blockchain/common"
)

// OpportunityType represents the type of arbitrage opportunity
type OpportunityType string

const (
	// OpportunityTypeTwoLeg is a simple two-leg arbitrage (buy on DEX A, sell on DEX B)
	OpportunityTypeTwoLeg OpportunityType = "two_leg"

	// OpportunityTypeTriangular is a triangular arbitrage (A->B->C->A)
	OpportunityTypeTriangular OpportunityType = "triangular"

	// OpportunityTypeCrossChain is a cross-chain arbitrage
	OpportunityTypeCrossChain OpportunityType = "cross_chain"

	// OpportunityTypeFlashLoan uses flash loan for capital
	OpportunityTypeFlashLoan OpportunityType = "flash_loan"
)

// OpportunityStatus represents the status of an opportunity
type OpportunityStatus string

const (
	StatusDetected  OpportunityStatus = "detected"
	StatusAnalyzing OpportunityStatus = "analyzing"
	StatusApproved  OpportunityStatus = "approved"
	StatusRejected  OpportunityStatus = "rejected"
	StatusExecuting OpportunityStatus = "executing"
	StatusCompleted OpportunityStatus = "completed"
	StatusFailed    OpportunityStatus = "failed"
	StatusExpired   OpportunityStatus = "expired"
)

// Opportunity represents an arbitrage opportunity
type Opportunity struct {
	// Identification
	ID     string            `json:"id"`
	Key    string            `json:"key"` // Unique key for deduplication (chain:tokens:dexes:type)
	Type   OpportunityType   `json:"type"`
	Status OpportunityStatus `json:"status"`

	// Chain and tokens
	Chain     string   `json:"chain"`
	Tokens    []string `json:"tokens"`
	BaseToken string   `json:"base_token"`

	// Trading path
	Path []*TradeLeg `json:"path"`

	// Financial metrics
	SpreadPct          decimal.Decimal `json:"spread_pct"`
	SpreadBps          int             `json:"spread_bps"`
	EstimatedProfitUSD decimal.Decimal `json:"estimated_profit_usd"`
	EstimatedProfitPct decimal.Decimal `json:"estimated_profit_pct"`
	MinProfitUSD       decimal.Decimal `json:"min_profit_usd"`
	MaxProfitUSD       decimal.Decimal `json:"max_profit_usd"`

	// Input amount
	OptimalAmountIn    *big.Int        `json:"optimal_amount_in"`
	OptimalAmountInUSD decimal.Decimal `json:"optimal_amount_in_usd"`
	MinAmountIn        *big.Int        `json:"min_amount_in"`
	MaxAmountIn        *big.Int        `json:"max_amount_in"`

	// Expected output
	ExpectedAmountOut    *big.Int        `json:"expected_amount_out"`
	ExpectedAmountOutUSD decimal.Decimal `json:"expected_amount_out_usd"`
	MinAmountOut         *big.Int        `json:"min_amount_out"`

	// Costs
	EstimatedGasUSD decimal.Decimal `json:"estimated_gas_usd"`
	EstimatedGas    uint64          `json:"estimated_gas"`
	SlippageRisk    decimal.Decimal `json:"slippage_risk"`

	// Liquidity
	AvailableLiquidityUSD decimal.Decimal `json:"available_liquidity_usd"`
	LiquidityImpact       decimal.Decimal `json:"liquidity_impact"`

	// Risk metrics
	RiskScore   int      `json:"risk_score"`
	RiskFactors []string `json:"risk_factors"`
	Confidence  int      `json:"confidence"`

	// Timing
	DetectedAt      time.Time     `json:"detected_at"`
	LastSeenAt      time.Time     `json:"last_seen_at"`        // Last time this opportunity was re-detected (spread still exists)
	ClosedAt        time.Time     `json:"closed_at,omitempty"` // When the opportunity expired/closed
	ExpiresAt       time.Time     `json:"expires_at"`
	ValidityWindow  time.Duration `json:"validity_window"`
	ExecutionWindow time.Duration `json:"execution_window"`
	Duration        time.Duration `json:"duration"` // How long the opportunity lasted (LastSeenAt - DetectedAt)

	// Market data
	BlockNumber      uint64          `json:"block_number"`
	GasPrice         uint64          `json:"gas_price"`
	NativeTokenPrice decimal.Decimal `json:"native_token_price"`

	// Competition
	CompetitorCount  int             `json:"competitor_count"`
	HasPendingTx     bool            `json:"has_pending_tx"`
	FrontrunningRisk decimal.Decimal `json:"frontrunning_risk"`
	MevRisk          decimal.Decimal `json:"mev_risk"` // Brain ML MEV risk score (0-1)

	// Decision
}

// TradeLeg represents a single trade in an arbitrage path
type TradeLeg struct {
	Index       int    `json:"index"`
	DEX         string `json:"dex"`
	Pool        string `json:"pool"`
	TokenIn     string `json:"token_in"`
	TokenOut    string `json:"token_out"`
	TokenInDec  uint8  `json:"token_in_dec"`
	TokenOutDec uint8  `json:"token_out_dec"`

	// Amounts
	AmountIn     *big.Int `json:"amount_in"`
	AmountOut    *big.Int `json:"amount_out"`
	MinAmountOut *big.Int `json:"min_amount_out"`

	// Prices
	Price       decimal.Decimal `json:"price"`
	PriceImpact decimal.Decimal `json:"price_impact"`

	// Pool data
	Reserves *common.Reserves `json:"reserves"`
	PoolFee  uint32           `json:"pool_fee"` // In basis points

	// For V3 pools
	IsV3         bool     `json:"is_v3"`
	SqrtPriceX96 *big.Int `json:"sqrt_price_x96,omitempty"`
	Tick         int32    `json:"tick,omitempty"`
	Liquidity    *big.Int `json:"liquidity,omitempty"`
}

// PriceDiff represents a price difference between DEXes
type PriceDiff struct {
	Chain      string          `json:"chain"`
	Token0     string          `json:"token0"`
	Token1     string          `json:"token1"`
	DEX1       string          `json:"dex1"`
	DEX2       string          `json:"dex2"`
	Price1     decimal.Decimal `json:"price1"`
	Price2     decimal.Decimal `json:"price2"`
	DiffPct    decimal.Decimal `json:"diff_pct"`
	DiffBps    int             `json:"diff_bps"`
	Liquidity1 decimal.Decimal `json:"liquidity1"`
	Liquidity2 decimal.Decimal `json:"liquidity2"`
	Timestamp  time.Time       `json:"timestamp"`
}

// TriangularPath represents a triangular arbitrage path
type TriangularPath struct {
	Chain     string          `json:"chain"`
	TokenA    string          `json:"token_a"`
	TokenB    string          `json:"token_b"`
	TokenC    string          `json:"token_c"`
	Legs      [3]*TradeLeg    `json:"legs"`
	ProfitPct decimal.Decimal `json:"profit_pct"`
}

// DetectorConfig holds detector configuration
type DetectorConfig struct {
	// Minimum spread to consider (basis points)
	MinSpreadBps int

	// Minimum profit to consider (USD)
	MinProfitUSD decimal.Decimal

	// Maximum slippage tolerance (percentage)
	MaxSlippagePct decimal.Decimal

	// Maximum gas cost (USD)
	MaxGasCostUSD decimal.Decimal

	// Minimum liquidity required (USD)
	MinLiquidityUSD decimal.Decimal

	// Maximum price impact (percentage)
	MaxPriceImpactPct decimal.Decimal

	// Enable triangular arbitrage detection
	EnableTriangular bool

	// Enable cross-chain detection
	EnableCrossChain bool

	// Opportunity validity window
	ValidityWindow time.Duration

	// Maximum concurrent detections
	MaxConcurrency int
}

// DetectorStats holds detector statistics
type DetectorStats struct {
	TotalDetected       uint64          `json:"total_detected"`
	TotalAnalyzed       uint64          `json:"total_analyzed"`
	TotalApproved       uint64          `json:"total_approved"`
	TotalRejected       uint64          `json:"total_rejected"`
	TotalExecuted       uint64          `json:"total_executed"`
	TotalProfitUSD      decimal.Decimal `json:"total_profit_usd"`
	AverageSpread       decimal.Decimal `json:"average_spread"`
	AverageProfit       decimal.Decimal `json:"average_profit"`
	AverageLatency      time.Duration   `json:"average_latency"`
	LastDetectionTime   time.Time       `json:"last_detection_time"`
	OpportunitiesPerMin decimal.Decimal `json:"opportunities_per_min"`
}

// TokenPair represents a token pair for tracking
type TokenPair struct {
	Token0    string
	Token1    string
	Token0Dec uint8
	Token1Dec uint8
	DEXes     []string
	MinSpread decimal.Decimal
}

// RouteResult represents the result of route calculation
type RouteResult struct {
	Path         []*TradeLeg
	AmountIn     *big.Int
	AmountOut    *big.Int
	PriceImpact  decimal.Decimal
	EstimatedGas uint64
	TotalFees    decimal.Decimal
}

// Opportunity Helper Methods

// Pools returns all pool addresses in the opportunity path
func (o *Opportunity) Pools() []string {
	pools := make([]string, len(o.Path))
	for i, leg := range o.Path {
		pools[i] = leg.Pool
	}
	return pools
}

// DEXes returns all DEX names in the opportunity path
func (o *Opportunity) DEXes() []string {
	dexes := make([]string, len(o.Path))
	for i, leg := range o.Path {
		dexes[i] = leg.DEX
	}
	return dexes
}

// TokenPath returns the token path for the opportunity
func (o *Opportunity) TokenPath() []string {
	if len(o.Path) == 0 {
		return o.Tokens
	}
	tokens := make([]string, 0, len(o.Path)+1)
	for _, leg := range o.Path {
		tokens = append(tokens, leg.TokenIn)
	}
	// Add the last token out
	if len(o.Path) > 0 {
		tokens = append(tokens, o.Path[len(o.Path)-1].TokenOut)
	}
	return tokens
}

// AmountIn returns the input amount as decimal.Decimal
func (o *Opportunity) AmountIn() decimal.Decimal {
	return o.OptimalAmountInUSD
}

// ExpectedProfit returns the expected profit
func (o *Opportunity) ExpectedProfit() decimal.Decimal {
	return o.EstimatedProfitUSD
}

// GasCost returns the estimated gas cost
func (o *Opportunity) GasCost() decimal.Decimal {
	return o.EstimatedGasUSD
}

// SpreadPct returns the spread percentage
func (o *Opportunity) SpreadPercent() decimal.Decimal {
	return o.SpreadPct
}

// LiquidityUSD returns the available liquidity in USD
func (o *Opportunity) LiquidityUSD() decimal.Decimal {
	return o.AvailableLiquidityUSD
}
