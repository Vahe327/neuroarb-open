package executor

import (
	"math/big"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"neuroarb/internal/detector"
)

// ExecutionStatus represents the status of an execution
type ExecutionStatus string

const (
	ExecutionStatusPending   ExecutionStatus = "pending"
	ExecutionStatusSubmitted ExecutionStatus = "submitted"
	ExecutionStatusConfirmed ExecutionStatus = "confirmed"
	ExecutionStatusFailed    ExecutionStatus = "failed"
	ExecutionStatusReverted  ExecutionStatus = "reverted"
	ExecutionStatusTimeout   ExecutionStatus = "timeout"
	ExecutionStatusCancelled ExecutionStatus = "cancelled"
)

// ExecutionResult represents the result of an execution
type ExecutionResult struct {
	// Identification
	ID            string                `json:"id"`
	OpportunityID string                `json:"opportunity_id"`
	Opportunity   *detector.Opportunity `json:"opportunity"`

	// Status
	Status ExecutionStatus `json:"status"`
	Error  string          `json:"error,omitempty"`

	// Transaction details
	TxHash      string   `json:"tx_hash"`
	TxHashes    []string `json:"tx_hashes"` // For multi-leg trades
	BlockNumber uint64   `json:"block_number"`
	BlockHash   string   `json:"block_hash"`

	// Amounts
	AmountIn    *big.Int `json:"amount_in"`
	AmountOut   *big.Int `json:"amount_out"`
	ExpectedOut *big.Int `json:"expected_out"`

	// Financial
	ActualProfitUSD   decimal.Decimal `json:"actual_profit_usd"`
	ExpectedProfitUSD decimal.Decimal `json:"expected_profit_usd"`
	GasCostUSD        decimal.Decimal `json:"gas_cost_usd"`
	GasUsed           uint64          `json:"gas_used"`
	GasPrice          uint64          `json:"gas_price"`

	// Slippage
	ActualSlippage   decimal.Decimal `json:"actual_slippage"`
	ExpectedSlippage decimal.Decimal `json:"expected_slippage"`

	// Timing
	SubmittedAt   time.Time     `json:"submitted_at"`
	ConfirmedAt   time.Time     `json:"confirmed_at"`
	ExecutionTime time.Duration `json:"execution_time"`
	Latency       time.Duration `json:"latency"`

	// Anti-MEV protection
	AntiMevStrategy string `json:"anti_mev_strategy,omitempty"`

	// Execution mode tracking
	Chain           string `json:"chain"`                       // "base", "arbitrum", "bsc", etc.
	ExecutionMode   string `json:"execution_mode"`              // "direct", "contract", "onchain"
	ContractAddress string `json:"contract_address,omitempty"`  // Smart contract called (0x...)
	FlashLoanSource string `json:"flash_loan_source,omitempty"` // "balancer", "uniswap_v2", "uniswap_v3", "own_funds"
	StrategyType    string `json:"strategy_type,omitempty"`     // "arbitrage", "backrun", "sandwich"

	// Details for each leg
	Legs []*LegResult `json:"legs"`
}

// LegResult represents the result of a single trade leg
type LegResult struct {
	Index       int             `json:"index"`
	DEX         string          `json:"dex"`
	Pool        string          `json:"pool"`
	TokenIn     string          `json:"token_in"`
	TokenOut    string          `json:"token_out"`
	AmountIn    *big.Int        `json:"amount_in"`
	AmountOut   *big.Int        `json:"amount_out"`
	ExpectedOut *big.Int        `json:"expected_out"`
	Slippage    decimal.Decimal `json:"slippage"`
	GasUsed     uint64          `json:"gas_used"`
	TxHash      string          `json:"tx_hash"`
	Status      ExecutionStatus `json:"status"`
	Error       string          `json:"error,omitempty"`
}

// ExecutionRequest represents a request to execute a trade
type ExecutionRequest struct {
	Opportunity        *detector.Opportunity `json:"opportunity"`
	AmountIn           *big.Int              `json:"amount_in"`
	MinAmountOut       *big.Int              `json:"min_amount_out"`
	Deadline           time.Time             `json:"deadline"`
	GasPrice           *big.Int              `json:"gas_price"`
	GasPriceMultiplier decimal.Decimal       `json:"gas_price_multiplier"`
	MaxGas             uint64                `json:"max_gas"`
	UseFlashLoan       bool                  `json:"use_flash_loan"`

	// Execution loop overrides (set by ExecutionLoop for chain-aware flash loan selection)
	FlashSourceOverride FlashSource     `json:"flash_source_override"` // 0=auto, 1=Balancer, 2=UniV2, 3=UniV3
	FlashPoolOverride   string          `json:"flash_pool_override"`   // Pool address for V2/V3 flash swaps
	TokenPriceUSD       decimal.Decimal `json:"token_price_usd"`       // Flash token price in USD (for minProfit calc)
}

// TransactionParams represents parameters for a transaction
type TransactionParams struct {
	To        string   `json:"to"`
	Value     *big.Int `json:"value"`
	Data      []byte   `json:"data"`
	GasLimit  uint64   `json:"gas_limit"`
	GasPrice  *big.Int `json:"gas_price"`
	GasTipCap *big.Int `json:"gas_tip_cap"` // For EIP-1559
	GasFeeCap *big.Int `json:"gas_fee_cap"` // For EIP-1559
	Nonce     uint64   `json:"nonce"`
}

// SwapParams represents parameters for a swap
type SwapParams struct {
	DEX          string   `json:"dex"`
	Router       string   `json:"router"`
	TokenIn      string   `json:"token_in"`
	TokenOut     string   `json:"token_out"`
	AmountIn     *big.Int `json:"amount_in"`
	AmountOutMin *big.Int `json:"amount_out_min"`
	Path         []string `json:"path"`
	Recipient    string   `json:"recipient"`
	Deadline     uint64   `json:"deadline"`

	// For V3
	Fee               uint32   `json:"fee,omitempty"`
	SqrtPriceLimitX96 *big.Int `json:"sqrt_price_limit_x96,omitempty"`
}

// ExecutorConfig holds executor configuration
type ExecutorConfig struct {
	// Gas settings
	DefaultGasLimit    uint64
	GasPriceMultiplier decimal.Decimal
	MaxGasPrice        uint64 // Max gas price in Gwei
	UseEIP1559         bool

	// Slippage
	DefaultSlippage decimal.Decimal
	MaxSlippage     decimal.Decimal

	// Timing
	TxTimeout          time.Duration
	ConfirmationBlocks int
	MaxRetries         int
	RetryDelay         time.Duration

	// Safety
	SimulateFirst   bool
	RequireApproval bool

	// Nonce management
	NonceTimeout time.Duration
}

// ExecutorStats holds executor statistics
type ExecutorStats struct {
	TotalExecutions      uint64          `json:"total_executions"`
	SuccessfulExecutions uint64          `json:"successful_executions"`
	FailedExecutions     uint64          `json:"failed_executions"`
	TotalProfitUSD       decimal.Decimal `json:"total_profit_usd"`
	TotalLossUSD         decimal.Decimal `json:"total_loss_usd"`
	TotalGasCostUSD      decimal.Decimal `json:"total_gas_cost_usd"`
	AverageProfit        decimal.Decimal `json:"average_profit"`
	AverageSlippage      decimal.Decimal `json:"average_slippage"`
	AverageLatency       time.Duration   `json:"average_latency"`
	WinRate              decimal.Decimal `json:"win_rate"`
	LastExecutionTime    time.Time       `json:"last_execution_time"`
	PendingTransactions  int             `json:"pending_transactions"`
}

// NonceManager manages transaction nonces per address.
// Each NonceManager has its own mutex so BSC and Avalanche nonce operations
// do not block each other (OPT-7: per-address nonce lock).
type NonceManager struct {
	mu      sync.Mutex
	chain   string
	address string
	current uint64
	pending map[uint64]time.Time
	epoch   uint64
}

// ApprovalStatus represents token approval status
type ApprovalStatus struct {
	Token     string   `json:"token"`
	Spender   string   `json:"spender"`
	Allowance *big.Int `json:"allowance"`
	Approved  bool     `json:"approved"`
}

// TradeResult represents the result of a trade for brain learning
// This is the format expected by the brain integration layer
type TradeResult struct {
	ID             string          `json:"id"`
	PathID         string          `json:"path_id"`
	Chain          string          `json:"chain"`
	Pools          []string        `json:"pools"`
	DEXes          []string        `json:"dexes"`
	TokenPath      []string        `json:"token_path"`
	AmountIn       decimal.Decimal `json:"amount_in"`
	AmountOut      decimal.Decimal `json:"amount_out"`
	ExpectedProfit decimal.Decimal `json:"expected_profit"`
	ActualProfit   decimal.Decimal `json:"actual_profit"`
	ProfitPct      decimal.Decimal `json:"profit_pct"`
	ActualSlippage decimal.Decimal `json:"actual_slippage"`
	GasCost        decimal.Decimal `json:"gas_cost"`
	Success        bool            `json:"success"`
	FailReason     string          `json:"fail_reason"`
	TxHash         string          `json:"tx_hash"`
	LatencyMs      int64           `json:"latency_ms"`
	IsSimulated    bool            `json:"is_simulated"`
	Timestamp      time.Time       `json:"timestamp"`

	// Opportunity context for ML training
	SpreadPct      decimal.Decimal `json:"spread_pct"`
	LiquidityUSD   decimal.Decimal `json:"liquidity_usd"`
	PoolReserveUSD decimal.Decimal `json:"pool_reserve_usd"`
}

// ToTradeResult converts an ExecutionResult to TradeResult for brain learning
func (er *ExecutionResult) ToTradeResult() *TradeResult {
	result := &TradeResult{
		ID:             er.ID,
		Chain:          er.Chain, // Use directly from ExecutionResult (always populated)
		TxHash:         er.TxHash,
		ActualProfit:   er.ActualProfitUSD,
		ExpectedProfit: er.ExpectedProfitUSD,
		ActualSlippage: er.ActualSlippage,
		GasCost:        er.GasCostUSD,
		Success:        er.Status == ExecutionStatusConfirmed,
		FailReason:     er.Error,
		LatencyMs:      er.Latency.Milliseconds(),
		Timestamp:      er.ConfirmedAt,
	}

	// Extract opportunity data if available
	if er.Opportunity != nil {
		result.PathID = er.OpportunityID
		if er.Chain == "" {
			result.Chain = er.Opportunity.Chain // Fallback for legacy code paths
		}
		result.Pools = er.Opportunity.Pools()
		result.DEXes = er.Opportunity.DEXes()
		result.TokenPath = er.Opportunity.TokenPath()
		result.AmountIn = er.Opportunity.AmountIn()

		// Opportunity context for ML training
		result.SpreadPct = er.Opportunity.SpreadPct
		result.LiquidityUSD = er.Opportunity.AvailableLiquidityUSD
		// Scale raw reserves by token decimals before summing.
		// Raw BigInts are in smallest units (e.g., USDC with 6 decimals: 1M USDC = 1e12).
		// Without scaling, the sum is meaninglessly large and breaks ML training.
		poolReserveUSD := decimal.Zero
		for _, leg := range er.Opportunity.Path {
			if leg != nil && leg.Reserves != nil {
				dec0 := int32(18) // default
				dec1 := int32(18)
				if leg.TokenInDec > 0 {
					dec0 = int32(leg.TokenInDec)
				}
				if leg.TokenOutDec > 0 {
					dec1 = int32(leg.TokenOutDec)
				}
				if leg.Reserves.Reserve0 != nil {
					poolReserveUSD = poolReserveUSD.Add(decimal.NewFromBigInt(leg.Reserves.Reserve0, -dec0))
				}
				if leg.Reserves.Reserve1 != nil {
					poolReserveUSD = poolReserveUSD.Add(decimal.NewFromBigInt(leg.Reserves.Reserve1, -dec1))
				}
			}
		}
		result.PoolReserveUSD = poolReserveUSD
	}

	// Calculate amounts from big.Int using actual token decimals from opportunity path.
	// Default to 18 only if the opportunity has no path info (should not happen in practice).
	inDecimals := int32(18)
	outDecimals := int32(18)
	if er.Opportunity != nil && len(er.Opportunity.Path) > 0 {
		firstLeg := er.Opportunity.Path[0]
		lastLeg := er.Opportunity.Path[len(er.Opportunity.Path)-1]
		if firstLeg != nil && firstLeg.TokenInDec > 0 {
			inDecimals = int32(firstLeg.TokenInDec)
		}
		if lastLeg != nil && lastLeg.TokenOutDec > 0 {
			outDecimals = int32(lastLeg.TokenOutDec)
		}
	}
	if er.AmountIn != nil {
		result.AmountIn = decimal.NewFromBigInt(er.AmountIn, -inDecimals)
	}
	if er.AmountOut != nil {
		result.AmountOut = decimal.NewFromBigInt(er.AmountOut, -outDecimals)
	}

	// Calculate profit percentage
	if !result.AmountIn.IsZero() {
		result.ProfitPct = result.ActualProfit.Div(result.AmountIn).Mul(decimal.NewFromInt(100))
	}

	return result
}
