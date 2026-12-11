package sandbox

import (
	"time"

	"github.com/shopspring/decimal"
)

// SimulationType represents the type of simulation
type SimulationType string

const (
	SimTypeSwap       SimulationType = "swap"
	SimTypeArbitrage  SimulationType = "arbitrage"
	SimTypeTriangular SimulationType = "triangular"
	SimTypeMultiHop   SimulationType = "multi_hop"
)

// SimulationStatus represents the status of a simulation
type SimulationStatus string

const (
	SimStatusPending   SimulationStatus = "pending"
	SimStatusRunning   SimulationStatus = "running"
	SimStatusCompleted SimulationStatus = "completed"
	SimStatusFailed    SimulationStatus = "failed"
	SimStatusTimeout   SimulationStatus = "timeout"
)

// SimulationRequest represents a request to simulate a trade
type SimulationRequest struct {
	ID    string         `json:"id"`
	Type  SimulationType `json:"type"`
	Chain string         `json:"chain"`

	// Swap parameters
	TokenIn      string          `json:"token_in"`
	TokenOut     string          `json:"token_out"`
	AmountIn     decimal.Decimal `json:"amount_in"`
	MinAmountOut decimal.Decimal `json:"min_amount_out"`

	// Path for multi-hop
	Path []SwapStep `json:"path"`

	// DEX info
	DEX         string `json:"dex"`
	PoolAddress string `json:"pool_address"`

	// USD normalization (for converting RAW amounts back to USD in profit calc)
	AmountInUSD     decimal.Decimal `json:"amount_in_usd"`      // Original USD value before RAW conversion
	TokenInDecimals uint8           `json:"token_in_decimals"`  // Decimals of input token
	TokenInPriceUSD decimal.Decimal `json:"token_in_price_usd"` // Price of input token in USD

	// Execution parameters
	MaxSlippage decimal.Decimal `json:"max_slippage"`
	GasBudget   decimal.Decimal `json:"gas_budget"`
	Deadline    time.Time       `json:"deadline"`

	// Requester info
	RequestedBy string `json:"requested_by"` // "brain", "user", "auto"
	Priority    int    `json:"priority"`     // Higher = more urgent

	CreatedAt time.Time `json:"created_at"`
}

// SwapStep represents one step in a multi-hop swap
type SwapStep struct {
	DEX         string          `json:"dex"`
	PoolAddress string          `json:"pool_address"`
	TokenIn     string          `json:"token_in"`
	TokenOut    string          `json:"token_out"`
	AmountIn    decimal.Decimal `json:"amount_in"` // Calculated during simulation
}

// SimulationResult represents the result of a simulation
type SimulationResult struct {
	ID        string           `json:"id"`
	RequestID string           `json:"request_id"`
	Status    SimulationStatus `json:"status"`

	// Expected outputs
	ExpectedOut decimal.Decimal `json:"expected_out"`
	MinOut      decimal.Decimal `json:"min_out"`
	PriceImpact decimal.Decimal `json:"price_impact"`
	Slippage    decimal.Decimal `json:"slippage"`

	// Gas estimation
	EstimatedGas  uint64          `json:"estimated_gas"`
	GasPrice      decimal.Decimal `json:"gas_price"`
	GasCostNative decimal.Decimal `json:"gas_cost_native"`
	GasCostUSD    decimal.Decimal `json:"gas_cost_usd"`

	// Profit calculation
	GrossProfit    decimal.Decimal `json:"gross_profit"`
	NetProfit      decimal.Decimal `json:"net_profit"`
	ProfitPct      decimal.Decimal `json:"profit_pct"`
	WouldBeSuccess bool            `json:"would_be_success"`

	// Path results (for multi-hop)
	StepResults []StepResult `json:"step_results"`

	// Execution context
	BlockNumber uint64 `json:"block_number"`
	StateRoot   string `json:"state_root"`

	// Errors
	ErrorCode    string `json:"error_code"`
	ErrorMessage string `json:"error_message"`

	// Timing
	LatencyMs   int64     `json:"latency_ms"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
}

// StepResult represents the result of one swap step
type StepResult struct {
	StepIndex   int             `json:"step_index"`
	DEX         string          `json:"dex"`
	PoolAddress string          `json:"pool_address"`
	TokenIn     string          `json:"token_in"`
	TokenOut    string          `json:"token_out"`
	AmountIn    decimal.Decimal `json:"amount_in"`
	AmountOut   decimal.Decimal `json:"amount_out"`
	PriceImpact decimal.Decimal `json:"price_impact"`
	GasUsed     uint64          `json:"gas_used"`
	Success     bool            `json:"success"`
	Error       string          `json:"error"`
}

// SimulationStats tracks simulation statistics
type SimulationStats struct {
	TotalSimulations      int64 `json:"total_simulations"`
	SuccessfulSimulations int64 `json:"successful_simulations"`
	FailedSimulations     int64 `json:"failed_simulations"`
	TimeoutSimulations    int64 `json:"timeout_simulations"`

	TotalWouldBeProfit decimal.Decimal `json:"total_would_be_profit"`
	TotalWouldBeLoss   decimal.Decimal `json:"total_would_be_loss"`

	AvgLatencyMs float64 `json:"avg_latency_ms"`
	MaxLatencyMs int64   `json:"max_latency_ms"`

	// By chain
	ByChain map[string]*ChainSimStats `json:"by_chain"`

	LastUpdate time.Time `json:"last_update"`
}

// ChainSimStats tracks per-chain simulation statistics
type ChainSimStats struct {
	Chain            string          `json:"chain"`
	TotalSimulations int64           `json:"total_simulations"`
	SuccessRate      float64         `json:"success_rate"`
	AvgGasCostUSD    decimal.Decimal `json:"avg_gas_cost_usd"`
	AvgSlippage      decimal.Decimal `json:"avg_slippage"`
	AvgLatencyMs     float64         `json:"avg_latency_ms"`
}

// SandboxConfig holds sandbox configuration
type SandboxConfig struct {
	// Simulation limits
	MaxConcurrentSims int           `json:"max_concurrent_sims"`
	SimTimeout        time.Duration `json:"sim_timeout"`
	MaxQueueSize      int           `json:"max_queue_size"`

	// Validation
	RequireValidation  bool            `json:"require_validation"`
	MaxSlippageAllowed decimal.Decimal `json:"max_slippage_allowed"`
	MinProfitRequired  decimal.Decimal `json:"min_profit_required"`

	// Gas settings
	GasPriceMultiplier decimal.Decimal `json:"gas_price_multiplier"` // Safety margin
	GasLimitMultiplier decimal.Decimal `json:"gas_limit_multiplier"`

	// Caching
	CacheResults bool          `json:"cache_results"`
	CacheTTL     time.Duration `json:"cache_ttl"`

	// Integration
	UseForkedState  bool  `json:"use_forked_state"`  // Fork blockchain state for simulation
	ForkBlockOffset int64 `json:"fork_block_offset"` // Blocks behind current
}

// DefaultSandboxConfig returns default configuration
func DefaultSandboxConfig() *SandboxConfig {
	return &SandboxConfig{
		MaxConcurrentSims:  10,
		SimTimeout:         30 * time.Second,
		MaxQueueSize:       1000,
		RequireValidation:  true,
		MaxSlippageAllowed: decimal.NewFromFloat(5.0), // 5%
		MinProfitRequired:  decimal.NewFromFloat(1.0), // $1
		GasPriceMultiplier: decimal.NewFromFloat(1.1), // 10% buffer
		GasLimitMultiplier: decimal.NewFromFloat(1.2), // 20% buffer
		CacheResults:       true,
		CacheTTL:           5 * time.Second,
		UseForkedState:     false,
		ForkBlockOffset:    0,
	}
}

// ValidationError represents a simulation validation error
type ValidationError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field"`
}

// ValidateRequest validates a simulation request
func ValidateRequest(req *SimulationRequest) []ValidationError {
	var errors []ValidationError

	if req.Chain == "" {
		errors = append(errors, ValidationError{
			Code:    "MISSING_CHAIN",
			Message: "Chain is required",
			Field:   "chain",
		})
	}

	if req.TokenIn == "" {
		errors = append(errors, ValidationError{
			Code:    "MISSING_TOKEN_IN",
			Message: "TokenIn is required",
			Field:   "token_in",
		})
	}

	if req.TokenOut == "" {
		errors = append(errors, ValidationError{
			Code:    "MISSING_TOKEN_OUT",
			Message: "TokenOut is required",
			Field:   "token_out",
		})
	}

	if req.AmountIn.IsZero() || req.AmountIn.IsNegative() {
		errors = append(errors, ValidationError{
			Code:    "INVALID_AMOUNT",
			Message: "AmountIn must be positive",
			Field:   "amount_in",
		})
	}

	if req.DEX == "" && len(req.Path) == 0 {
		errors = append(errors, ValidationError{
			Code:    "MISSING_DEX",
			Message: "DEX or Path is required",
			Field:   "dex",
		})
	}

	return errors
}
