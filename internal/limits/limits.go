// Package limits provides centralized access to ALL tunable constants.
// Configuration is loaded from configs/limits.yaml and can be overridden via
// environment variables (e.g. LIMITS_SCANNER_EVM_BATCH_SIZE=100).
package limits

import (
	"sync"
	"time"

	"github.com/spf13/viper"

	"neuroarb/pkg/logger"
)

// Global singleton

var (
	global *Limits
	once   sync.Once
)

// Get returns the global Limits instance (lazy-loaded).
func Get() *Limits {
	once.Do(func() {
		l, err := Load("")
		if err != nil {
			logger.Warn("Failed to load limits.yaml, using defaults", logger.Err(err))
			l = Defaults()
		}
		global = l
	})
	return global
}

// Load reads limits.yaml from configPath (or default locations) into Limits.
func Load(configPath string) (*Limits, error) {
	v := viper.New()
	v.SetConfigName("limits")
	v.SetConfigType("yaml")
	v.AddConfigPath(".")
	v.AddConfigPath("./configs")
	v.AddConfigPath("/etc/neuroarb")
	if configPath != "" {
		v.SetConfigFile(configPath)
	}
	v.SetEnvPrefix("LIMITS")
	v.AutomaticEnv()

	// Apply defaults first
	applyDefaults(v)

	if err := v.ReadInConfig(); err != nil {
		logger.Info("limits.yaml not found, using all defaults", logger.Err(err))
	} else {
		logger.Info("Limits loaded", logger.String("file", v.ConfigFileUsed()))
	}

	l := &Limits{}
	l.load(v)
	return l, nil
}

// Reload re-reads limits.yaml at runtime (hot-reload friendly).
func Reload() error {
	l, err := Load("")
	if err != nil {
		return err
	}
	global = l
	logger.Info("Limits reloaded")
	return nil
}

// Top-level struct

type Limits struct {
	Provider     ProviderLimits
	RPCPool      RPCPoolLimits
	Scanner      ScannerLimits
	Brain        BrainLimits
	Detector     DetectorLimits
	Executor     ExecutorLimits
	Risk         RiskLimits
	Security     SecurityLimits
	State        StateLimits
	Storage      StorageLimits
	TradingHours TradingHoursLimits
}

// Provider

type ProviderRateLimits struct {
	RPS   int `json:"rps"`
	Burst int `json:"burst"`
}

type ProviderLimits struct {
	QuickNode              ProviderRateLimits
	Alchemy                ProviderRateLimits
	GetBlock               ProviderRateLimits
	Chainstack             ProviderRateLimits
	Public                 ProviderRateLimits
	MaxConsecutiveErrors   int64
	HealthRecoveryInterval time.Duration
}

// RPC Pool

type RPCPoolLimits struct {
	HealthCheckInterval time.Duration
	ConnectionTimeout   time.Duration
	HealthCheckTimeout  time.Duration
}

// Scanner

type EVMLimits struct {
	BatchSize          int
	WorkerCount        int
	BatchDelayMs       int
	MulticallBatchSize int
	LocalNodeUnlimited bool
	RPCCallTimeout     time.Duration
	BlockSkip          map[string]uint64
}

type PollingLimits struct {
	Interval     time.Duration
	WSRetryAfter time.Duration
	BatchSize    int
}

type DiscoveryLimits struct {
	MaxPools         int
	MaxTargets       int
	MaxPairsPerDEX   int
	MaxPoolsPerDEX   int
	MinLiquidityUSD  float64
	Semaphore        int
	MaxDecimalsCache int
	Interval         time.Duration
	RateDelayMs      int
	EventRangeSize   uint64
	EventRangeMin    uint64
	EventMaxRetries  int
	SkipV3Pools      bool
}

type ChannelLimits struct {
	PriceUpdates    int
	ReservesUpdates int
	GasUpdates      int
	SwapEvents      int
	StatusBroadcast int
}

type SolanaLimits struct {
	MaxPoolsPerDEX       int
	MinLiquidityLamports int64
}

type TONLimits struct {
	MaxPoolsPerDEX       int
	QuoteRefreshInterval time.Duration
}

type ScannerTimeouts struct {
	TokenDecimals    time.Duration
	PoolDiscovery    time.Duration
	PoolLookup       time.Duration
	PriceQuote       time.Duration
	TokenLookup      time.Duration
	StreamEvent      time.Duration
	TONReserveFetch  time.Duration
	TONTokenFetch    time.Duration
	CommonPairLookup time.Duration
	FastQuote        time.Duration
	GenericHTTP      time.Duration
	STONFiPoolsAPI   time.Duration
	TONDEXPoolsAPI   time.Duration
	SolanaPoolsAPI   time.Duration
	TokenMetadataAPI time.Duration
	TxHistoryAPI     time.Duration
}

type AvalancheLimits struct {
	V2MaxPairs             uint64
	LBMaxPairs             uint64
	RegistrationIntervalMs int
}

type ScannerLimits struct {
	EVM       EVMLimits
	Polling   PollingLimits
	Discovery DiscoveryLimits
	Channels  ChannelLimits
	Solana    SolanaLimits
	TON       TONLimits
	Avalanche AvalancheLimits
	Timeouts  ScannerTimeouts
}

// Brain

type BrainCoreLimits struct {
	LearningRate   float64
	DecayRate      float64
	LifeForceDecay float64
	BirthThreshold float64
	DeathThreshold float64
	MaxNodes       int
	MaxConnections int
	MinProfitUSD   float64
	MaxSlippagePct float64
}

type PlasticityLimits struct {
	SuccessMultiplier  float64
	FailureMultiplier  float64
	AntiHebbianStr     float64
	SimulationDiscount float64
	LoopInterval       time.Duration
}

type NeurogenesisLimits struct {
	MinActivity           float64
	MinProfit             float64
	MinSuccessRate        float64
	MaxNodesPerHour       int
	MaxNodesPerChain      int
	MaxNodesPerDEX        int
	InitialConnWeight     float64
	AutoConnectThreshold  float64
	ProofPeriodHours      int
	MaxConnectionsPerPool int
	LoopInterval          time.Duration
}

type ApoptosisLimits struct {
	MinLifeForce            float64
	MinConfidence           float64
	MinConnections          int
	LifeForceGracePeriod    time.Duration
	InactivityPeriod        time.Duration
	MinNodeAge              time.Duration
	MinTradesBeforeDeath    int
	MaxDeathsPerCycle       int
	CleanupInterval         time.Duration
	WeakConnectionThreshold float64
}

type TopologyLimits struct {
	MaxPathLength    int
	PathCacheTTL     time.Duration
	MaxPathsPerQuery int
	RebuildInterval  time.Duration
}

type DecisionLimits struct {
	MinBrainScore   float64
	MinConfidence   float64
	MaxRiskScore    float64
	MinProfitUSD    float64
	MaxDailyTrades  int
	MaxDailyLossUSD float64
	MaxDecisionTime time.Duration
	OpportunityTTL  time.Duration
}

type PredictionWeights struct {
	Brain      float64
	History    float64
	Spread     float64
	Liquidity  float64
	Gas        float64
	Time       float64
	Complexity float64
}

type PredictionLimits struct {
	PriceHistoryWindow          time.Duration
	SpreadHistoryWindow         time.Duration
	MinDataPoints               int
	ConfidenceThreshold         float64
	CacheTTL                    time.Duration
	PatternMinOccurrences       int
	PatternDecayRate            float64
	Weights                     PredictionWeights
	SafeLiquidityMultiplier     float64
	ModerateLiquidityMultiplier float64
	LowLiquidityMultiplier      float64
	VeryLowLiquidityMultiplier  float64
	MaxSlippagePct              float64
	ConfidenceAdjustThreshold   float64
	MaxSafeAmountMultiplier     float64
	ProfitableThreshold         float64
	BreakevenThreshold          float64
	UncertainThreshold          float64
	GasPriceHistorySize         int
	ExecutionHistorySize        int
	VolumeHistorySize           int
}

type HypothesesLimits struct {
	MaxActive          int
	TTL                time.Duration
	MinTestsToConfirm  int
	GenerationInterval time.Duration
	CleanupInterval    time.Duration
}

type ShardingLimits struct {
	CrossChainTimeout    time.Duration
	ShardSyncInterval    time.Duration
	BridgeUpdateInterval time.Duration
	PathCacheTTL         time.Duration
}

type ScoreWeights struct {
	Confidence float64
	LifeForce  float64
	PathWeight float64
}

type BrainLimits struct {
	Core         BrainCoreLimits
	Plasticity   PlasticityLimits
	Neurogenesis NeurogenesisLimits
	Apoptosis    ApoptosisLimits
	Topology     TopologyLimits
	Decision     DecisionLimits
	Prediction   PredictionLimits
	Hypotheses   HypothesesLimits
	Sharding     ShardingLimits
	ScoreWeights ScoreWeights
}

// Detector

type DetectorLimits struct {
	OpportunityBuffer    int
	MinDetectionInterval time.Duration
	PriceGraphCacheTTL   time.Duration
	BaseTokensCacheTTL   time.Duration
	BatchInterval        time.Duration
	OpportunityTTL       time.Duration
	MainLoopInterval     time.Duration
	ContextTimeout       time.Duration
}

// Executor

type ExecutorLimits struct {
	TxDeadline               time.Duration
	ExecuteInterval          time.Duration
	NonceMonitorInterval     time.Duration
	PendingMonitorInterval   time.Duration
	PendingPollInterval      time.Duration
	DefaultGasLimit          uint64
	MaxGasLimit              uint64
	MaxGasPriceGwei          uint64
	TxTimeout                time.Duration
	ConfirmationBlocks       int
	MaxRetries               int
	RetryDelay               time.Duration
	NonceTimeout             time.Duration
	MinExecutionLiquidityUSD float64
}

// Risk

type RiskLevels struct {
	Critical int
	High     int
	Medium   int
}

type RiskPenalties struct {
	DailyTradeLimit   int
	HourlyTradeLimit  int
	DailyLossLimit    int
	ConsecutiveLosses int
	MinTimeBetween    int
	PositionSize      int
	HighGas           int
	LowLiquidity      int
	HighImpact        int
	Honeypot          int
	LowSafety         int
	HighBuyTax        int
	HighSellTax       int
}

type RiskLimits struct {
	ApprovalThreshold int
	MinProfitGasRatio float64
	Levels            RiskLevels
	Penalties         RiskPenalties
}

// Security

type SecurityPenalties struct {
	Honeypot          int
	CannotBuy         int
	CannotSell        int
	HighBuyTax        int
	HighSellTax       int
	NotVerified       int
	UsesProxy         int
	Mintable          int
	Pausable          int
	HasBlacklist      int
	OwnershipActive   int
	HighConcentration int
	CreatorHoldings   int
	LowHolders        int
	HighSlippage      int
	LowLiquidity      int
	UnusualHolders    int
	RecentContract    int
	SuspiciousName    int
	MissingMetadata   int
	SmallDecimals     int
	CriticalIssues    int
}

type OnchainLimits struct {
	LowScore               int
	LowConfidence          int
	ModerateScore          int
	ModerateConfidence     int
	NonStdDecimalsPenalty  int
	InvalidDecimalsPenalty int
	MaxValidDecimals       int
}

type SecurityLimits struct {
	HTTPTimeout          time.Duration
	CacheCleanupInterval time.Duration
	GoPlusConfidence     int
	HoneypotIsConfidence int
	BaseSafetyScore      int
	Penalties            SecurityPenalties
	Onchain              OnchainLimits
}

// State

type StateLimits struct {
	MaxPriceAge time.Duration
}

// Storage

type RedisLimits struct {
	MinIdleConns    int
	DialTimeout     time.Duration
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	HealthTimeout   time.Duration
	KeyPrefix       string
	TTL             time.Duration
	CleanupInterval time.Duration
}

type ClickHouseLimits struct {
	MaxExecutionTime time.Duration
	DialTimeout      time.Duration
	MaxOpenConns     int
	MaxIdleConns     int
	ConnMaxLifetime  time.Duration
	HealthTimeout    time.Duration
}

type StorageDefaults struct {
	MaxConsecutiveLosses int
	CooldownAfterLoss    time.Duration
	MinSafetyScore       int
}

type StorageLimits struct {
	Redis      RedisLimits
	ClickHouse ClickHouseLimits
	Defaults   StorageDefaults
}

// Trading Hours

type TradingHoursLimits struct {
	PeakStart  int
	PeakEnd    int
	HighStart  int
	HighEnd    int
	NightStart int
	NightEnd   int
}

// BlockSkip helper

// BlockSkipFor returns block skip interval for a chain.
func (s *ScannerLimits) BlockSkipFor(chain string) uint64 {
	if v, ok := s.EVM.BlockSkip[chain]; ok {
		return v
	}
	if v, ok := s.EVM.BlockSkip["default"]; ok {
		return v
	}
	return 2
}

// load from viper

func (l *Limits) load(v *viper.Viper) {
	// Provider
	l.Provider.QuickNode.RPS = v.GetInt("provider.quicknode.rps")
	l.Provider.QuickNode.Burst = v.GetInt("provider.quicknode.burst")
	l.Provider.Alchemy.RPS = v.GetInt("provider.alchemy.rps")
	l.Provider.Alchemy.Burst = v.GetInt("provider.alchemy.burst")
	l.Provider.GetBlock.RPS = v.GetInt("provider.getblock.rps")
	l.Provider.GetBlock.Burst = v.GetInt("provider.getblock.burst")
	l.Provider.Chainstack.RPS = v.GetInt("provider.chainstack.rps")
	l.Provider.Chainstack.Burst = v.GetInt("provider.chainstack.burst")
	l.Provider.Public.RPS = v.GetInt("provider.public.rps")
	l.Provider.Public.Burst = v.GetInt("provider.public.burst")
	l.Provider.MaxConsecutiveErrors = v.GetInt64("provider.max_consecutive_errors")
	l.Provider.HealthRecoveryInterval = v.GetDuration("provider.health_recovery_interval")

	// RPC Pool
	l.RPCPool.HealthCheckInterval = v.GetDuration("rpc_pool.health_check_interval")
	l.RPCPool.ConnectionTimeout = v.GetDuration("rpc_pool.connection_timeout")
	l.RPCPool.HealthCheckTimeout = v.GetDuration("rpc_pool.health_check_timeout")

	// Scanner EVM
	l.Scanner.EVM.BatchSize = v.GetInt("scanner.evm.batch_size")
	l.Scanner.EVM.WorkerCount = v.GetInt("scanner.evm.worker_count")
	l.Scanner.EVM.BatchDelayMs = v.GetInt("scanner.evm.batch_delay_ms")
	l.Scanner.EVM.MulticallBatchSize = v.GetInt("scanner.evm.multicall_batch_size")
	l.Scanner.EVM.LocalNodeUnlimited = v.GetBool("scanner.evm.local_node_unlimited")
	l.Scanner.EVM.RPCCallTimeout = v.GetDuration("scanner.evm.rpc_call_timeout")
	l.Scanner.EVM.BlockSkip = make(map[string]uint64)
	for k, val := range v.GetStringMap("scanner.evm.block_skip") {
		switch vv := val.(type) {
		case int:
			l.Scanner.EVM.BlockSkip[k] = uint64(vv)
		case int64:
			l.Scanner.EVM.BlockSkip[k] = uint64(vv)
		case float64:
			l.Scanner.EVM.BlockSkip[k] = uint64(vv)
		}
	}

	// Scanner Polling
	l.Scanner.Polling.Interval = v.GetDuration("scanner.polling.interval")
	l.Scanner.Polling.WSRetryAfter = v.GetDuration("scanner.polling.ws_retry_after")
	l.Scanner.Polling.BatchSize = v.GetInt("scanner.polling.batch_size")

	// Scanner Discovery
	l.Scanner.Discovery.MaxPools = v.GetInt("scanner.discovery.max_pools")
	l.Scanner.Discovery.MaxTargets = v.GetInt("scanner.discovery.max_targets")
	l.Scanner.Discovery.MaxPairsPerDEX = v.GetInt("scanner.discovery.max_pairs_per_dex")
	l.Scanner.Discovery.MaxPoolsPerDEX = v.GetInt("scanner.discovery.max_pools_per_dex")
	l.Scanner.Discovery.MinLiquidityUSD = v.GetFloat64("scanner.discovery.min_liquidity_usd")
	l.Scanner.Discovery.Semaphore = v.GetInt("scanner.discovery.semaphore")
	l.Scanner.Discovery.MaxDecimalsCache = v.GetInt("scanner.discovery.max_decimals_cache")
	l.Scanner.Discovery.Interval = v.GetDuration("scanner.discovery.interval")
	l.Scanner.Discovery.RateDelayMs = v.GetInt("scanner.discovery.rate_delay_ms")
	l.Scanner.Discovery.EventRangeSize = v.GetUint64("scanner.discovery.event_range_size")
	l.Scanner.Discovery.EventRangeMin = v.GetUint64("scanner.discovery.event_range_min")
	l.Scanner.Discovery.EventMaxRetries = v.GetInt("scanner.discovery.event_max_retries")
	l.Scanner.Discovery.SkipV3Pools = v.GetBool("scanner.discovery.skip_v3_pools")

	// Scanner Channels
	l.Scanner.Channels.PriceUpdates = v.GetInt("scanner.channels.price_updates")
	l.Scanner.Channels.ReservesUpdates = v.GetInt("scanner.channels.reserves_updates")
	l.Scanner.Channels.GasUpdates = v.GetInt("scanner.channels.gas_updates")
	l.Scanner.Channels.SwapEvents = v.GetInt("scanner.channels.swap_events")
	l.Scanner.Channels.StatusBroadcast = v.GetInt("scanner.channels.status_broadcast")

	// Scanner Solana / TON
	l.Scanner.Solana.MaxPoolsPerDEX = v.GetInt("scanner.solana.max_pools_per_dex")
	l.Scanner.Solana.MinLiquidityLamports = v.GetInt64("scanner.solana.min_liquidity_lamports")
	l.Scanner.TON.MaxPoolsPerDEX = v.GetInt("scanner.ton.max_pools_per_dex")
	l.Scanner.TON.QuoteRefreshInterval = v.GetDuration("scanner.ton.quote_refresh_interval")

	// Scanner Avalanche
	l.Scanner.Avalanche.V2MaxPairs = v.GetUint64("scanner.avalanche.v2_max_pairs")
	l.Scanner.Avalanche.LBMaxPairs = v.GetUint64("scanner.avalanche.lb_max_pairs")
	l.Scanner.Avalanche.RegistrationIntervalMs = v.GetInt("scanner.avalanche.registration_interval_ms")

	// Scanner Timeouts
	l.Scanner.Timeouts.TokenDecimals = v.GetDuration("scanner.timeouts.token_decimals")
	l.Scanner.Timeouts.PoolDiscovery = v.GetDuration("scanner.timeouts.pool_discovery")
	l.Scanner.Timeouts.PoolLookup = v.GetDuration("scanner.timeouts.pool_lookup")
	l.Scanner.Timeouts.PriceQuote = v.GetDuration("scanner.timeouts.price_quote")
	l.Scanner.Timeouts.TokenLookup = v.GetDuration("scanner.timeouts.token_lookup")
	l.Scanner.Timeouts.StreamEvent = v.GetDuration("scanner.timeouts.stream_event")
	l.Scanner.Timeouts.TONReserveFetch = v.GetDuration("scanner.timeouts.ton_reserve_fetch")
	l.Scanner.Timeouts.TONTokenFetch = v.GetDuration("scanner.timeouts.ton_token_fetch")
	l.Scanner.Timeouts.CommonPairLookup = v.GetDuration("scanner.timeouts.common_pair_lookup")
	l.Scanner.Timeouts.FastQuote = v.GetDuration("scanner.timeouts.fast_quote")
	l.Scanner.Timeouts.GenericHTTP = v.GetDuration("scanner.timeouts.generic_http")
	l.Scanner.Timeouts.STONFiPoolsAPI = v.GetDuration("scanner.timeouts.stonfi_pools_api")
	l.Scanner.Timeouts.TONDEXPoolsAPI = v.GetDuration("scanner.timeouts.ton_dex_pools_api")
	l.Scanner.Timeouts.SolanaPoolsAPI = v.GetDuration("scanner.timeouts.solana_pools_api")
	l.Scanner.Timeouts.TokenMetadataAPI = v.GetDuration("scanner.timeouts.token_metadata_api")
	l.Scanner.Timeouts.TxHistoryAPI = v.GetDuration("scanner.timeouts.tx_history_api")

	// Brain Core
	l.Brain.Core.LearningRate = v.GetFloat64("brain.core.learning_rate")
	l.Brain.Core.DecayRate = v.GetFloat64("brain.core.decay_rate")
	l.Brain.Core.LifeForceDecay = v.GetFloat64("brain.core.life_force_decay")
	l.Brain.Core.BirthThreshold = v.GetFloat64("brain.core.birth_threshold")
	l.Brain.Core.DeathThreshold = v.GetFloat64("brain.core.death_threshold")
	l.Brain.Core.MaxNodes = v.GetInt("brain.core.max_nodes")
	l.Brain.Core.MaxConnections = v.GetInt("brain.core.max_connections")
	l.Brain.Core.MinProfitUSD = v.GetFloat64("brain.core.min_profit_usd")
	l.Brain.Core.MaxSlippagePct = v.GetFloat64("brain.core.max_slippage_pct")

	// Brain Plasticity
	l.Brain.Plasticity.SuccessMultiplier = v.GetFloat64("brain.plasticity.success_multiplier")
	l.Brain.Plasticity.FailureMultiplier = v.GetFloat64("brain.plasticity.failure_multiplier")
	l.Brain.Plasticity.AntiHebbianStr = v.GetFloat64("brain.plasticity.anti_hebbian_strength")
	l.Brain.Plasticity.SimulationDiscount = v.GetFloat64("brain.plasticity.simulation_discount")
	l.Brain.Plasticity.LoopInterval = v.GetDuration("brain.plasticity.loop_interval")

	// Brain Neurogenesis
	l.Brain.Neurogenesis.MinActivity = v.GetFloat64("brain.neurogenesis.min_activity")
	l.Brain.Neurogenesis.MinProfit = v.GetFloat64("brain.neurogenesis.min_profit")
	l.Brain.Neurogenesis.MinSuccessRate = v.GetFloat64("brain.neurogenesis.min_success_rate")
	l.Brain.Neurogenesis.MaxNodesPerHour = v.GetInt("brain.neurogenesis.max_nodes_per_hour")
	l.Brain.Neurogenesis.MaxNodesPerChain = v.GetInt("brain.neurogenesis.max_nodes_per_chain")
	l.Brain.Neurogenesis.MaxNodesPerDEX = v.GetInt("brain.neurogenesis.max_nodes_per_dex")
	l.Brain.Neurogenesis.InitialConnWeight = v.GetFloat64("brain.neurogenesis.initial_connection_weight")
	l.Brain.Neurogenesis.AutoConnectThreshold = v.GetFloat64("brain.neurogenesis.auto_connect_threshold")
	l.Brain.Neurogenesis.ProofPeriodHours = v.GetInt("brain.neurogenesis.proof_period_hours")
	l.Brain.Neurogenesis.MaxConnectionsPerPool = v.GetInt("brain.neurogenesis.max_connections_per_pool")
	l.Brain.Neurogenesis.LoopInterval = v.GetDuration("brain.neurogenesis.loop_interval")

	// Brain Apoptosis
	l.Brain.Apoptosis.MinLifeForce = v.GetFloat64("brain.apoptosis.min_life_force")
	l.Brain.Apoptosis.MinConfidence = v.GetFloat64("brain.apoptosis.min_confidence")
	l.Brain.Apoptosis.MinConnections = v.GetInt("brain.apoptosis.min_connections")
	l.Brain.Apoptosis.LifeForceGracePeriod = v.GetDuration("brain.apoptosis.life_force_grace_period")
	l.Brain.Apoptosis.InactivityPeriod = v.GetDuration("brain.apoptosis.inactivity_period")
	l.Brain.Apoptosis.MinNodeAge = v.GetDuration("brain.apoptosis.min_node_age")
	l.Brain.Apoptosis.MinTradesBeforeDeath = v.GetInt("brain.apoptosis.min_trades_before_death")
	l.Brain.Apoptosis.MaxDeathsPerCycle = v.GetInt("brain.apoptosis.max_deaths_per_cycle")
	l.Brain.Apoptosis.CleanupInterval = v.GetDuration("brain.apoptosis.cleanup_interval")
	l.Brain.Apoptosis.WeakConnectionThreshold = v.GetFloat64("brain.apoptosis.weak_connection_threshold")

	// Brain Topology
	l.Brain.Topology.MaxPathLength = v.GetInt("brain.topology.max_path_length")
	l.Brain.Topology.PathCacheTTL = v.GetDuration("brain.topology.path_cache_ttl")
	l.Brain.Topology.MaxPathsPerQuery = v.GetInt("brain.topology.max_paths_per_query")
	l.Brain.Topology.RebuildInterval = v.GetDuration("brain.topology.rebuild_interval")

	// Brain Decision
	l.Brain.Decision.MinBrainScore = v.GetFloat64("brain.decision.min_brain_score")
	l.Brain.Decision.MinConfidence = v.GetFloat64("brain.decision.min_confidence")
	l.Brain.Decision.MaxRiskScore = v.GetFloat64("brain.decision.max_risk_score")
	l.Brain.Decision.MinProfitUSD = v.GetFloat64("brain.decision.min_profit_usd")
	l.Brain.Decision.MaxDailyTrades = v.GetInt("brain.decision.max_daily_trades")
	l.Brain.Decision.MaxDailyLossUSD = v.GetFloat64("brain.decision.max_daily_loss_usd")
	l.Brain.Decision.MaxDecisionTime = v.GetDuration("brain.decision.max_decision_time")
	l.Brain.Decision.OpportunityTTL = v.GetDuration("brain.decision.opportunity_ttl")

	// Brain Prediction
	l.Brain.Prediction.PriceHistoryWindow = v.GetDuration("brain.prediction.price_history_window")
	l.Brain.Prediction.SpreadHistoryWindow = v.GetDuration("brain.prediction.spread_history_window")
	l.Brain.Prediction.MinDataPoints = v.GetInt("brain.prediction.min_data_points")
	l.Brain.Prediction.ConfidenceThreshold = v.GetFloat64("brain.prediction.confidence_threshold")
	l.Brain.Prediction.CacheTTL = v.GetDuration("brain.prediction.cache_ttl")
	l.Brain.Prediction.PatternMinOccurrences = v.GetInt("brain.prediction.pattern_min_occurrences")
	l.Brain.Prediction.PatternDecayRate = v.GetFloat64("brain.prediction.pattern_decay_rate")
	l.Brain.Prediction.Weights.Brain = v.GetFloat64("brain.prediction.weights.brain")
	l.Brain.Prediction.Weights.History = v.GetFloat64("brain.prediction.weights.history")
	l.Brain.Prediction.Weights.Spread = v.GetFloat64("brain.prediction.weights.spread")
	l.Brain.Prediction.Weights.Liquidity = v.GetFloat64("brain.prediction.weights.liquidity")
	l.Brain.Prediction.Weights.Gas = v.GetFloat64("brain.prediction.weights.gas")
	l.Brain.Prediction.Weights.Time = v.GetFloat64("brain.prediction.weights.time")
	l.Brain.Prediction.Weights.Complexity = v.GetFloat64("brain.prediction.weights.complexity")
	l.Brain.Prediction.SafeLiquidityMultiplier = v.GetFloat64("brain.prediction.safe_liquidity_multiplier")
	l.Brain.Prediction.ModerateLiquidityMultiplier = v.GetFloat64("brain.prediction.moderate_liquidity_multiplier")
	l.Brain.Prediction.LowLiquidityMultiplier = v.GetFloat64("brain.prediction.low_liquidity_multiplier")
	l.Brain.Prediction.VeryLowLiquidityMultiplier = v.GetFloat64("brain.prediction.very_low_liquidity_multiplier")
	l.Brain.Prediction.MaxSlippagePct = v.GetFloat64("brain.prediction.max_slippage_pct")
	l.Brain.Prediction.ConfidenceAdjustThreshold = v.GetFloat64("brain.prediction.confidence_adjust_threshold")
	l.Brain.Prediction.MaxSafeAmountMultiplier = v.GetFloat64("brain.prediction.max_safe_amount_multiplier")
	l.Brain.Prediction.ProfitableThreshold = v.GetFloat64("brain.prediction.profitable_threshold")
	l.Brain.Prediction.BreakevenThreshold = v.GetFloat64("brain.prediction.breakeven_threshold")
	l.Brain.Prediction.UncertainThreshold = v.GetFloat64("brain.prediction.uncertain_threshold")
	l.Brain.Prediction.GasPriceHistorySize = v.GetInt("brain.prediction.gas_price_history_size")
	l.Brain.Prediction.ExecutionHistorySize = v.GetInt("brain.prediction.execution_history_size")
	l.Brain.Prediction.VolumeHistorySize = v.GetInt("brain.prediction.volume_history_size")

	// Brain Hypotheses
	l.Brain.Hypotheses.MaxActive = v.GetInt("brain.hypotheses.max_active")
	l.Brain.Hypotheses.TTL = v.GetDuration("brain.hypotheses.ttl")
	l.Brain.Hypotheses.MinTestsToConfirm = v.GetInt("brain.hypotheses.min_tests_to_confirm")
	l.Brain.Hypotheses.GenerationInterval = v.GetDuration("brain.hypotheses.generation_interval")
	l.Brain.Hypotheses.CleanupInterval = v.GetDuration("brain.hypotheses.cleanup_interval")

	// Brain Sharding
	l.Brain.Sharding.CrossChainTimeout = v.GetDuration("brain.sharding.cross_chain_timeout")
	l.Brain.Sharding.ShardSyncInterval = v.GetDuration("brain.sharding.shard_sync_interval")
	l.Brain.Sharding.BridgeUpdateInterval = v.GetDuration("brain.sharding.bridge_update_interval")
	l.Brain.Sharding.PathCacheTTL = v.GetDuration("brain.sharding.path_cache_ttl")

	// Brain Score Weights
	l.Brain.ScoreWeights.Confidence = v.GetFloat64("brain.score_weights.confidence")
	l.Brain.ScoreWeights.LifeForce = v.GetFloat64("brain.score_weights.life_force")
	l.Brain.ScoreWeights.PathWeight = v.GetFloat64("brain.score_weights.path_weight")

	// Detector
	l.Detector.OpportunityBuffer = v.GetInt("detector.opportunity_buffer")
	l.Detector.MinDetectionInterval = v.GetDuration("detector.min_detection_interval")
	l.Detector.PriceGraphCacheTTL = v.GetDuration("detector.price_graph_cache_ttl")
	l.Detector.BaseTokensCacheTTL = v.GetDuration("detector.base_tokens_cache_ttl")
	l.Detector.BatchInterval = v.GetDuration("detector.batch_interval")
	l.Detector.OpportunityTTL = v.GetDuration("detector.opportunity_ttl")
	l.Detector.MainLoopInterval = v.GetDuration("detector.main_loop_interval")
	l.Detector.ContextTimeout = v.GetDuration("detector.context_timeout")

	// Executor
	l.Executor.TxDeadline = v.GetDuration("executor.tx_deadline")
	l.Executor.ExecuteInterval = v.GetDuration("executor.execute_interval")
	l.Executor.NonceMonitorInterval = v.GetDuration("executor.nonce_monitor_interval")
	l.Executor.PendingMonitorInterval = v.GetDuration("executor.pending_monitor_interval")
	l.Executor.PendingPollInterval = v.GetDuration("executor.pending_poll_interval")
	l.Executor.DefaultGasLimit = uint64(v.GetInt64("executor.default_gas_limit"))
	l.Executor.MaxGasLimit = uint64(v.GetInt64("executor.max_gas_limit"))
	l.Executor.MaxGasPriceGwei = uint64(v.GetInt64("executor.max_gas_price_gwei"))
	l.Executor.TxTimeout = v.GetDuration("executor.tx_timeout")
	l.Executor.ConfirmationBlocks = v.GetInt("executor.confirmation_blocks")
	l.Executor.MaxRetries = v.GetInt("executor.max_retries")
	l.Executor.RetryDelay = v.GetDuration("executor.retry_delay")
	l.Executor.NonceTimeout = v.GetDuration("executor.nonce_timeout")
	l.Executor.MinExecutionLiquidityUSD = v.GetFloat64("executor.min_execution_liquidity_usd")

	// Risk
	l.Risk.ApprovalThreshold = v.GetInt("risk.approval_threshold")
	l.Risk.MinProfitGasRatio = v.GetFloat64("risk.min_profit_gas_ratio")
	l.Risk.Levels.Critical = v.GetInt("risk.levels.critical")
	l.Risk.Levels.High = v.GetInt("risk.levels.high")
	l.Risk.Levels.Medium = v.GetInt("risk.levels.medium")
	l.Risk.Penalties.DailyTradeLimit = v.GetInt("risk.penalties.daily_trade_limit")
	l.Risk.Penalties.HourlyTradeLimit = v.GetInt("risk.penalties.hourly_trade_limit")
	l.Risk.Penalties.DailyLossLimit = v.GetInt("risk.penalties.daily_loss_limit")
	l.Risk.Penalties.ConsecutiveLosses = v.GetInt("risk.penalties.consecutive_losses")
	l.Risk.Penalties.MinTimeBetween = v.GetInt("risk.penalties.min_time_between")
	l.Risk.Penalties.PositionSize = v.GetInt("risk.penalties.position_size")
	l.Risk.Penalties.HighGas = v.GetInt("risk.penalties.high_gas")
	l.Risk.Penalties.LowLiquidity = v.GetInt("risk.penalties.low_liquidity")
	l.Risk.Penalties.HighImpact = v.GetInt("risk.penalties.high_impact")
	l.Risk.Penalties.Honeypot = v.GetInt("risk.penalties.honeypot")
	l.Risk.Penalties.LowSafety = v.GetInt("risk.penalties.low_safety")
	l.Risk.Penalties.HighBuyTax = v.GetInt("risk.penalties.high_buy_tax")
	l.Risk.Penalties.HighSellTax = v.GetInt("risk.penalties.high_sell_tax")

	// Security
	l.Security.HTTPTimeout = v.GetDuration("security.http_timeout")
	l.Security.CacheCleanupInterval = v.GetDuration("security.cache_cleanup_interval")
	l.Security.GoPlusConfidence = v.GetInt("security.goplus_confidence")
	l.Security.HoneypotIsConfidence = v.GetInt("security.honeypot_is_confidence")
	l.Security.BaseSafetyScore = v.GetInt("security.base_safety_score")
	l.Security.Penalties.Honeypot = v.GetInt("security.penalties.honeypot")
	l.Security.Penalties.CannotBuy = v.GetInt("security.penalties.cannot_buy")
	l.Security.Penalties.CannotSell = v.GetInt("security.penalties.cannot_sell")
	l.Security.Penalties.HighBuyTax = v.GetInt("security.penalties.high_buy_tax")
	l.Security.Penalties.HighSellTax = v.GetInt("security.penalties.high_sell_tax")
	l.Security.Penalties.NotVerified = v.GetInt("security.penalties.not_verified")
	l.Security.Penalties.UsesProxy = v.GetInt("security.penalties.uses_proxy")
	l.Security.Penalties.Mintable = v.GetInt("security.penalties.mintable")
	l.Security.Penalties.Pausable = v.GetInt("security.penalties.pausable")
	l.Security.Penalties.HasBlacklist = v.GetInt("security.penalties.has_blacklist")
	l.Security.Penalties.OwnershipActive = v.GetInt("security.penalties.ownership_active")
	l.Security.Penalties.HighConcentration = v.GetInt("security.penalties.high_concentration")
	l.Security.Penalties.CreatorHoldings = v.GetInt("security.penalties.creator_holdings")
	l.Security.Penalties.LowHolders = v.GetInt("security.penalties.low_holders")
	l.Security.Penalties.HighSlippage = v.GetInt("security.penalties.high_slippage")
	l.Security.Penalties.LowLiquidity = v.GetInt("security.penalties.low_liquidity")
	l.Security.Penalties.UnusualHolders = v.GetInt("security.penalties.unusual_holders")
	l.Security.Penalties.RecentContract = v.GetInt("security.penalties.recent_contract")
	l.Security.Penalties.SuspiciousName = v.GetInt("security.penalties.suspicious_name")
	l.Security.Penalties.MissingMetadata = v.GetInt("security.penalties.missing_metadata")
	l.Security.Penalties.SmallDecimals = v.GetInt("security.penalties.small_decimals")
	l.Security.Penalties.CriticalIssues = v.GetInt("security.penalties.critical_issues")
	l.Security.Onchain.LowScore = v.GetInt("security.onchain.low_score")
	l.Security.Onchain.LowConfidence = v.GetInt("security.onchain.low_confidence")
	l.Security.Onchain.ModerateScore = v.GetInt("security.onchain.moderate_score")
	l.Security.Onchain.ModerateConfidence = v.GetInt("security.onchain.moderate_confidence")
	l.Security.Onchain.NonStdDecimalsPenalty = v.GetInt("security.onchain.non_standard_decimals_penalty")
	l.Security.Onchain.InvalidDecimalsPenalty = v.GetInt("security.onchain.invalid_decimals_penalty")
	l.Security.Onchain.MaxValidDecimals = v.GetInt("security.onchain.max_valid_decimals")

	// State
	l.State.MaxPriceAge = v.GetDuration("state.max_price_age")

	// Storage Redis
	l.Storage.Redis.MinIdleConns = v.GetInt("storage.redis.min_idle_conns")
	l.Storage.Redis.DialTimeout = v.GetDuration("storage.redis.dial_timeout")
	l.Storage.Redis.ReadTimeout = v.GetDuration("storage.redis.read_timeout")
	l.Storage.Redis.WriteTimeout = v.GetDuration("storage.redis.write_timeout")
	l.Storage.Redis.HealthTimeout = v.GetDuration("storage.redis.health_timeout")
	l.Storage.Redis.KeyPrefix = v.GetString("storage.redis.key_prefix")
	l.Storage.Redis.TTL = v.GetDuration("storage.redis.ttl")
	l.Storage.Redis.CleanupInterval = v.GetDuration("storage.redis.cleanup_interval")

	// Storage ClickHouse
	l.Storage.ClickHouse.MaxExecutionTime = v.GetDuration("storage.clickhouse.max_execution_time")
	l.Storage.ClickHouse.DialTimeout = v.GetDuration("storage.clickhouse.dial_timeout")
	l.Storage.ClickHouse.MaxOpenConns = v.GetInt("storage.clickhouse.max_open_conns")
	l.Storage.ClickHouse.MaxIdleConns = v.GetInt("storage.clickhouse.max_idle_conns")
	l.Storage.ClickHouse.ConnMaxLifetime = v.GetDuration("storage.clickhouse.conn_max_lifetime")
	l.Storage.ClickHouse.HealthTimeout = v.GetDuration("storage.clickhouse.health_timeout")

	// Storage Defaults
	l.Storage.Defaults.MaxConsecutiveLosses = v.GetInt("storage.defaults.max_consecutive_losses")
	l.Storage.Defaults.CooldownAfterLoss = v.GetDuration("storage.defaults.cooldown_after_loss")
	l.Storage.Defaults.MinSafetyScore = v.GetInt("storage.defaults.min_safety_score")

	// Trading Hours
	l.TradingHours.PeakStart = v.GetInt("trading_hours.peak_start")
	l.TradingHours.PeakEnd = v.GetInt("trading_hours.peak_end")
	l.TradingHours.HighStart = v.GetInt("trading_hours.high_start")
	l.TradingHours.HighEnd = v.GetInt("trading_hours.high_end")
	l.TradingHours.NightStart = v.GetInt("trading_hours.night_start")
	l.TradingHours.NightEnd = v.GetInt("trading_hours.night_end")
}
