package brain

import (
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

// NodeType represents the type of neural node
type NodeType string

const (
	NodeTypePool     NodeType = "pool"     // DEX pool node
	NodeTypeToken    NodeType = "token"    // Token node
	NodeTypeDEX      NodeType = "dex"      // DEX aggregator node
	NodeTypePath     NodeType = "path"     // Arbitrage path node
	NodeTypeChain    NodeType = "chain"    // Blockchain node
	NodeTypeResolver NodeType = "resolver" // Trade resolver node
)

// MaturityStage represents the brain's development stage
type MaturityStage string

const (
	StageEmbryo MaturityStage = "embryo" // 0-48h: only simulation, no real trades
	StageInfant MaturityStage = "infant" // 48h-7d: micro trades up to $10
	StageChild  MaturityStage = "child"  // 7d-30d: trades up to $100
	StageTeen   MaturityStage = "teen"   // 30d-90d: trades up to $500
	StageAdult  MaturityStage = "adult"  // 90d+: trades up to user limit
	StageMaster MaturityStage = "master" // 180d+: full autonomy with verified track record
)

// Node represents a neural node in the brain topology
type Node struct {
	ID      string   `json:"id"`
	Type    NodeType `json:"type"`
	Address string   `json:"address"` // Pool/token/DEX address
	Chain   string   `json:"chain"`   // Blockchain (ton, bsc, arbitrum, etc.)
	DEX     string   `json:"dex"`     // DEX name if applicable
	Token0  string   `json:"token0"`  // First token (for pool nodes)
	Token1  string   `json:"token1"`  // Second token (for pool nodes)

	// Life force metrics
	LifeForce  float64 `json:"life_force"` // 0.0-1.0, decreases without activity
	Confidence float64 `json:"confidence"` // 0.0-1.0, based on trade success rate
	Activity   float64 `json:"activity"`   // Recent activity score

	// Statistics
	TradeCount     int             `json:"trade_count"`
	SuccessCount   int             `json:"success_count"`
	FailCount      int             `json:"fail_count"`
	TotalProfit    decimal.Decimal `json:"total_profit"`
	TotalLoss      decimal.Decimal `json:"total_loss"`
	AvgProfitPct   decimal.Decimal `json:"avg_profit_pct"`
	LastTradeTime  time.Time       `json:"last_trade_time"`
	LastUpdateTime time.Time       `json:"last_update_time"`

	// Creation info
	CreatedAt     time.Time `json:"created_at"`
	CreatedReason string    `json:"created_reason"` // Why this node was born

	// Mutex for concurrent access
	mu sync.RWMutex
}

// Connection represents a synaptic connection between nodes
type Connection struct {
	ID       string `json:"id"`
	SourceID string `json:"source_id"` // Source node ID
	TargetID string `json:"target_id"` // Target node ID

	// Connection strength
	Weight   float64 `json:"weight"`   // -1.0 to 1.0 (inhibitory to excitatory)
	Strength float64 `json:"strength"` // 0.0-1.0, how strong the connection is

	// Statistics
	ActivationCount int       `json:"activation_count"`
	SuccessCount    int       `json:"success_count"`
	FailCount       int       `json:"fail_count"`
	LastActivation  time.Time `json:"last_activation"`

	// Plasticity metrics
	LTPCount int `json:"ltp_count"` // Long-term potentiation count
	LTDCount int `json:"ltd_count"` // Long-term depression count

	CreatedAt time.Time `json:"created_at"`

	mu sync.RWMutex
}

// PathTemplate represents a pre-computed arbitrage path
type PathTemplate struct {
	ID        string   `json:"id"`
	Nodes     []string `json:"nodes"`      // Ordered list of node IDs
	Pools     []string `json:"pools"`      // Pool addresses in the path
	DEXes     []string `json:"dexes"`      // DEX names
	TokenPath []string `json:"token_path"` // Token addresses in order
	Chain     string   `json:"chain"`

	// Path metrics
	TotalWeight   float64 `json:"total_weight"`
	AvgConfidence float64 `json:"avg_confidence"`

	// Statistics
	ExecutionCount int             `json:"execution_count"`
	SuccessCount   int             `json:"success_count"`
	TotalProfit    decimal.Decimal `json:"total_profit"`
	AvgLatencyMs   int64           `json:"avg_latency_ms"`

	LastUsed  time.Time `json:"last_used"`
	CreatedAt time.Time `json:"created_at"`
}

// TradeResult represents the outcome of a trade for plasticity learning
type TradeResult struct {
	PathID        string          `json:"path_id"`
	NodeIDs       []string        `json:"node_ids"`
	ConnectionIDs []string        `json:"connection_ids"`
	Success       bool            `json:"success"`
	ProfitUSD     decimal.Decimal `json:"profit_usd"`
	ProfitPct     decimal.Decimal `json:"profit_pct"`
	LatencyMs     int64           `json:"latency_ms"`
	GasCostUSD    decimal.Decimal `json:"gas_cost_usd"`
	SlippagePct   decimal.Decimal `json:"slippage_pct"`
	FailReason    string          `json:"fail_reason"`
	Timestamp     time.Time       `json:"timestamp"`
	IsSimulated   bool            `json:"is_simulated"`
}

// SimulationResult represents a simulated trade outcome
type SimulationResult struct {
	PathID            string          `json:"path_id"`
	ExpectedProfit    decimal.Decimal `json:"expected_profit"`
	EstimatedGas      decimal.Decimal `json:"estimated_gas"`
	EstimatedSlippage decimal.Decimal `json:"estimated_slippage"`
	WouldBeSuccess    bool            `json:"would_be_success"`
	BlockNumber       uint64          `json:"block_number"`
	Timestamp         time.Time       `json:"timestamp"`
}

// BrainConfig holds configuration for the neural brain
type BrainConfig struct {
	// Maturity settings
	MaturityStage MaturityStage `json:"maturity_stage"`
	BirthTime     time.Time     `json:"birth_time"`

	// Plasticity parameters
	LearningRate   float64 `json:"learning_rate"`    // 0.01-0.1
	DecayRate      float64 `json:"decay_rate"`       // Connection decay per hour
	LifeForceDecay float64 `json:"life_force_decay"` // Node life force decay per hour

	// Neurogenesis/Apoptosis thresholds
	BirthThreshold float64 `json:"birth_threshold"` // Min activity to spawn new node
	DeathThreshold float64 `json:"death_threshold"` // Min life force to survive
	MaxNodes       int     `json:"max_nodes"`       // Max nodes in topology
	MaxConnections int     `json:"max_connections"` // Max connections

	// Trade limits by maturity
	MaxTradeUSD    decimal.Decimal `json:"max_trade_usd"`
	MinProfitUSD   decimal.Decimal `json:"min_profit_usd"`
	MaxSlippagePct decimal.Decimal `json:"max_slippage_pct"`

	// Autonomous trading
	AutoTradeEnabled bool `json:"auto_trade_enabled"`
	SimulationOnly   bool `json:"simulation_only"` // True for embryo stage
}

// BrainStats holds real-time brain statistics
type BrainStats struct {
	TotalNodes       int `json:"total_nodes"`
	TotalConnections int `json:"total_connections"`
	TotalPaths       int `json:"total_paths"`

	ActiveNodes  int `json:"active_nodes"`  // Nodes with recent activity
	HealthyNodes int `json:"healthy_nodes"` // Nodes with LifeForce > 0.5
	DyingNodes   int `json:"dying_nodes"`   // Nodes with LifeForce < 0.2

	MaturityStage MaturityStage `json:"maturity_stage"`
	AgeHours      float64       `json:"age_hours"`

	TotalTrades      int     `json:"total_trades"`
	SuccessfulTrades int     `json:"successful_trades"`
	FailedTrades     int     `json:"failed_trades"`
	SuccessRate      float64 `json:"success_rate"`

	TotalProfit decimal.Decimal `json:"total_profit"`
	TotalLoss   decimal.Decimal `json:"total_loss"`
	NetProfit   decimal.Decimal `json:"net_profit"`

	SimulationCount int             `json:"simulation_count"`
	SimProfitIfReal decimal.Decimal `json:"sim_profit_if_real"` // Would-be profit from simulations

	LastUpdate time.Time `json:"last_update"`
}

// ArbitrageSignal represents a detected arbitrage opportunity from the brain
type ArbitrageSignal struct {
	ID             string          `json:"id"`
	PathTemplate   *PathTemplate   `json:"path_template"`
	ExpectedProfit decimal.Decimal `json:"expected_profit"`
	Confidence     float64         `json:"confidence"`
	BrainScore     float64         `json:"brain_score"` // Combined brain assessment

	// Execution parameters
	AmountIn     decimal.Decimal `json:"amount_in"`
	MinAmountOut decimal.Decimal `json:"min_amount_out"`
	MaxSlippage  decimal.Decimal `json:"max_slippage"`
	GasBudget    decimal.Decimal `json:"gas_budget"`
	Deadline     time.Time       `json:"deadline"`

	// Decision
	ShouldExecute bool   `json:"should_execute"`
	Reason        string `json:"reason"`

	DetectedAt time.Time `json:"detected_at"`
}

// UserFlags represents hard limits set by the user (CANNOT be violated)
type UserFlags struct {
	// Hard limits - brain CANNOT exceed these
	MaxTradeUSD      decimal.Decimal `json:"max_trade_usd"`
	MaxDailyLossUSD  decimal.Decimal `json:"max_daily_loss_usd"`
	MaxSingleLossUSD decimal.Decimal `json:"max_single_loss_usd"`
	MaxSlippagePct   decimal.Decimal `json:"max_slippage_pct"`

	// Chain permissions
	AllowedChains []string `json:"allowed_chains"`
	BlockedTokens []string `json:"blocked_tokens"`
	AllowedDEXes  []string `json:"allowed_dexes"`

	// Autonomous trading
	SwapAccessLevel    int `json:"swap_access_level"` // 0=off, 1=approve, 2=auto
	MaxAutoTradesDaily int `json:"max_auto_trades_daily"`

	// Safety
	RequireSimulation  bool `json:"require_simulation"`
	HoneypotCheckLevel int  `json:"honeypot_check_level"` // 0=off, 1=warn, 2=block

	UpdatedAt time.Time `json:"updated_at"`
}

// GetMaturityLimits returns trade limits based on maturity stage
func GetMaturityLimits(stage MaturityStage) (maxTradeUSD decimal.Decimal, description string) {
	switch stage {
	case StageEmbryo:
		return decimal.Zero, "Simulation only, no real trades"
	case StageInfant:
		return decimal.NewFromInt(10), "Micro trades up to $10"
	case StageChild:
		return decimal.NewFromInt(100), "Small trades up to $100"
	case StageTeen:
		return decimal.NewFromInt(500), "Medium trades up to $500"
	case StageAdult:
		return decimal.NewFromInt(10000), "Full trades up to user limit"
	case StageMaster:
		return decimal.NewFromInt(100000), "Expert trades with verified track record"
	default:
		return decimal.Zero, "Unknown stage"
	}
}

// GetMaturityFromAge determines maturity stage from age
func GetMaturityFromAge(birthTime time.Time) MaturityStage {
	age := time.Since(birthTime)

	switch {
	case age < 48*time.Hour:
		return StageEmbryo
	case age < 7*24*time.Hour:
		return StageInfant
	case age < 30*24*time.Hour:
		return StageChild
	case age < 90*24*time.Hour:
		return StageTeen
	case age < 180*24*time.Hour:
		return StageAdult
	default:
		return StageMaster
	}
}
