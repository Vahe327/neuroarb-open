package config

import (
	"time"

	"github.com/shopspring/decimal"
)

// Config is the root configuration structure
type Config struct {
	App           AppConfig           `mapstructure:"app"`
	Chains        ChainsConfig        `mapstructure:"chains"`
	Providers     ProviderConfig      `mapstructure:"providers"`
	Streaming     StreamingConfig     `mapstructure:"streaming"`
	Storage       StorageConfig       `mapstructure:"storage"`
	Trading       TradingConfig       `mapstructure:"trading"`
	Risk          RiskConfig          `mapstructure:"risk"`
	Security      SecurityConfig      `mapstructure:"security"`
	Telegram      TelegramConfig      `mapstructure:"telegram"`
	API           APIConfig           `mapstructure:"api"`
	Metrics       MetricsConfig       `mapstructure:"metrics"`
	Encryption    EncryptionConfig    `mapstructure:"encryption"`
	Executor      ExecutorConfig      `mapstructure:"executor"`
	ExecutionLoop ExecutionLoopConfig `mapstructure:"execution_loop"`
	Wallet        WalletManagerConfig `mapstructure:"wallet"`
	MEV           MEVConfig           `mapstructure:"mev"`
	Liquidation   LiquidationConfig   `mapstructure:"liquidation"`
	Keeper        KeeperConfig        `mapstructure:"keeper"`
}

// KeeperConfig holds configuration for the Beefy/YieldYak harvest keeper module.
type KeeperConfig struct {
	Enabled            bool    `mapstructure:"enabled"`
	MinProfitUSD       float64 `mapstructure:"min_profit_usd"`
	ScanIntervalSec    int     `mapstructure:"scan_interval_seconds"`
	MaxConcurrentCalls int     `mapstructure:"max_concurrent_calls"`

	Beefy struct {
		BSC struct {
			Enabled   bool    `mapstructure:"enabled"`
			MinTVLUSD float64 `mapstructure:"min_tvl_usd"`
		} `mapstructure:"bsc"`
		Avalanche struct {
			Enabled   bool    `mapstructure:"enabled"`
			MinTVLUSD float64 `mapstructure:"min_tvl_usd"`
		} `mapstructure:"avalanche"`
	} `mapstructure:"beefy"`

	YieldYak struct {
		Avalanche struct {
			Enabled      bool    `mapstructure:"enabled"`
			MinRewardUSD float64 `mapstructure:"min_reward_usd"`
		} `mapstructure:"avalanche"`
	} `mapstructure:"yield_yak"`
}

// MEVConfig holds configuration for the CEX-DEX MEV module.
type MEVConfig struct {
	Enabled           bool     `mapstructure:"enabled"`
	MinSpreadPct      float64  `mapstructure:"min_spread_pct"`      // 0.3 = 0.3%
	MinProfitUSD      float64  `mapstructure:"min_profit_usd"`      // 1.0 = $1
	MaxSpreadPct      float64  `mapstructure:"max_spread_pct"`      // 10.0 = 10%
	CooldownMs        int      `mapstructure:"cooldown_ms"`         // 2000 = 2 seconds
	CircuitBreakerMax int      `mapstructure:"circuit_breaker_max"` // 5 consecutive failures
	BinanceSymbols    []string `mapstructure:"binance_symbols"`     // ["ethusdt", "btcusdt", ...]

	// Base chain MEV
	BaseEnabled        bool     `mapstructure:"base_enabled"`
	BaseBinanceSymbols []string `mapstructure:"base_binance_symbols"` // ["ethusdt"]

	// Avalanche chain MEV
	AvalancheEnabled        bool     `mapstructure:"avalanche_enabled"`
	AvalancheBinanceSymbols []string `mapstructure:"avalanche_binance_symbols"` // ["avaxusdt"]
}

// ProviderConfig holds multi-provider RPC configuration.
// Actual RPC URLs are loaded from environment variables by the provider.ProviderManager.
type ProviderConfig struct {
	// HealthCheckInterval is how often to check provider health.
	HealthCheckInterval time.Duration `mapstructure:"health_check_interval"`
	// MaxConsecutiveErrors before marking a provider unhealthy.
	MaxConsecutiveErrors int `mapstructure:"max_consecutive_errors"`
	// QuickNodeRPS is the default rate limit for QuickNode (requests/sec).
	QuickNodeRPS int `mapstructure:"quicknode_rps"`
	// GetBlockRPS is the default rate limit for GetBlock (requests/sec).
	GetBlockRPS int `mapstructure:"getblock_rps"`
	// ChainstackRPS is the default rate limit for Chainstack (requests/sec).
	ChainstackRPS int `mapstructure:"chainstack_rps"`
	// OnlyEVMChains restricts provider manager to these EVM chains (empty = all enabled).
	OnlyEVMChains []string `mapstructure:"only_evm_chains"`
}

// StreamingConfig holds QuickNode Streams and Yellowstone gRPC configuration.
type StreamingConfig struct {
	// Enabled controls whether streaming is active.
	Enabled bool `mapstructure:"enabled"`
	// ReconnectInterval is the delay between reconnection attempts.
	ReconnectInterval time.Duration `mapstructure:"reconnect_interval"`
	// MaxReconnectAttempts is the maximum number of reconnection attempts before giving up.
	MaxReconnectAttempts int `mapstructure:"max_reconnect_attempts"`
	// Yellowstone holds Solana gRPC streaming config.
	Yellowstone YellowstoneConfig `mapstructure:"yellowstone"`
}

// YellowstoneConfig holds Solana Yellowstone gRPC streaming configuration.
type YellowstoneConfig struct {
	// Enabled controls whether Yellowstone gRPC is used for Solana.
	Enabled bool `mapstructure:"enabled"`
	// CommitmentLevel for Solana (confirmed, finalized, processed).
	CommitmentLevel string `mapstructure:"commitment_level"`
}

// WalletManagerConfig holds wallet manager configuration
type WalletManagerConfig struct {
	KeystorePath          string        `mapstructure:"keystore_path"`
	AutoLockTimeout       time.Duration `mapstructure:"auto_lock_timeout"`
	BalanceRefreshEnabled bool          `mapstructure:"balance_refresh_enabled"`
}

// AppConfig holds application-level configuration
type AppConfig struct {
	Name        string `mapstructure:"name"`
	Environment string `mapstructure:"environment"`
	LogLevel    string `mapstructure:"log_level"`
	LogFormat   string `mapstructure:"log_format"`
}

// ChainsConfig holds all blockchain configurations
type ChainsConfig struct {
	TON       TONConfig      `mapstructure:"ton"`
	BSC       BSCConfig      `mapstructure:"bsc"`
	Arbitrum  EVMChainConfig `mapstructure:"arbitrum"`
	Base      EVMChainConfig `mapstructure:"base"`
	Avalanche EVMChainConfig `mapstructure:"avalanche"`
	Sonic     EVMChainConfig `mapstructure:"sonic"`
	Solana    SolanaConfig   `mapstructure:"solana"`

	// EVM holds dynamic EVM chain configs (polygon, optimism, etc.)
	// BSC, Arbitrum, Base above are kept for backward compatibility.
	EVM map[string]EVMChainConfig `mapstructure:"evm"`
}

// BSCConfig extends EVMChainConfig with BSC-specific mempool, executor, and bloXroute settings.
type BSCConfig struct {
	EVMChainConfig `mapstructure:",squash"` // inherits Enabled, ChainID, RPC, Wallet, DEX
	Mempool        BSCMempoolConfig         `mapstructure:"mempool"`
	Executor       BSCExecutorConfig        `mapstructure:"executor"`
	Bloxroute      BSCBloxrouteConfig       `mapstructure:"bloxroute"`
}

// BSCMempoolConfig holds BSC mempool scanner configuration.
type BSCMempoolConfig struct {
	Enabled              bool    `mapstructure:"enabled"`
	SubscribePending     bool    `mapstructure:"subscribe_pending"`
	TxpoolPolling        bool    `mapstructure:"txpool_polling"`
	TxpoolPollIntervalMs int     `mapstructure:"txpool_poll_interval_ms"`
	DecodeSwapMethods    bool    `mapstructure:"decode_swap_methods"`
	MinValueUSD          float64 `mapstructure:"min_value_usd"`
	MaxPendingAgeMs      int     `mapstructure:"max_pending_age_ms"`
}

// BSCExecutorConfig holds BSC on-chain executor configuration.
type BSCExecutorConfig struct {
	FlashloanOnly          bool    `mapstructure:"flashloan_only"`
	MinProfitUSD           float64 `mapstructure:"min_profit_usd"`
	MaxGasGwei             float64 `mapstructure:"max_gas_gwei"`
	GasTipGwei             float64 `mapstructure:"gas_tip_gwei"`
	MaxHops                int     `mapstructure:"max_hops"`
	SimulationBeforeSend   bool    `mapstructure:"simulation_before_send"`
	PhantomProfitThreshold float64 `mapstructure:"phantom_profit_threshold"` // USD threshold for phantom profit detection (default: 5000)
}

// BSCBloxrouteConfig holds bloXroute BSC gateway configuration.
type BSCBloxrouteConfig struct {
	Enabled    bool   `mapstructure:"enabled"`
	WsURL      string `mapstructure:"ws_url"`
	AuthHeader string `mapstructure:"auth_header"`
}

// TONConfig holds TON blockchain configuration
type TONConfig struct {
	Enabled     bool               `mapstructure:"enabled"`
	Liteservers []LiteserverConfig `mapstructure:"liteservers"`
	Wallet      WalletConfig       `mapstructure:"wallet"`
	DEX         TONDEXConfig       `mapstructure:"dex"`
	TonAPIKey   string             `mapstructure:"tonapi_key"` // TonAPI key for enhanced simulation
}

// LiteserverConfig holds liteserver connection configuration
type LiteserverConfig struct {
	Host      string `mapstructure:"host"`
	PublicKey string `mapstructure:"public_key"`
}

// WalletConfig holds wallet configuration
type WalletConfig struct {
	Address          string `mapstructure:"address"`
	EncryptedKeyPath string `mapstructure:"encrypted_key_path"`
}

// TONDEXConfig holds TON DEX configurations
type TONDEXConfig struct {
	STONfi STONfiConfig `mapstructure:"stonfi"`
	Dedust DedustConfig `mapstructure:"dedust"`
}

// STONfiConfig holds STON.fi configuration
type STONfiConfig struct {
	RouterAddress  string `mapstructure:"router_address"`
	FactoryAddress string `mapstructure:"factory_address"`
	PTONWallet     string `mapstructure:"pton_wallet"`
}

// DedustConfig holds DeDust configuration
type DedustConfig struct {
	VaultAddress   string `mapstructure:"vault_address"`
	FactoryAddress string `mapstructure:"factory_address"`
}

// SolanaConfig holds Solana blockchain configuration
type SolanaConfig struct {
	Enabled bool            `mapstructure:"enabled"`
	RPC     SolanaRPCConfig `mapstructure:"rpc"`
	Wallet  WalletConfig    `mapstructure:"wallet"`
	DEX     SolanaDEXConfig `mapstructure:"dex"`
}

// SolanaRPCConfig holds Solana RPC connection configuration
type SolanaRPCConfig struct {
	Primary   string   `mapstructure:"primary"`    // HTTP RPC endpoint
	WSPrimary string   `mapstructure:"ws_primary"` // WebSocket endpoint
	Backup    []string `mapstructure:"backup"`     // Backup HTTP endpoints
	WSBackup  []string `mapstructure:"ws_backup"`  // Backup WebSocket endpoints
}

// SolanaDEXConfig holds Solana DEX configurations
type SolanaDEXConfig struct {
	Raydium RaydiumConfig `mapstructure:"raydium"`
	Orca    OrcaConfig    `mapstructure:"orca"`
	Jupiter JupiterConfig `mapstructure:"jupiter"`
}

// RaydiumConfig holds Raydium AMM V4 configuration
type RaydiumConfig struct {
	ProgramID string   `mapstructure:"program_id"` // Raydium AMM V4 program
	Pools     []string `mapstructure:"pools"`      // Pool addresses to monitor
	Fee       int      `mapstructure:"fee"`        // Fee in basis points (default 25)
}

// OrcaConfig holds Orca Whirlpool configuration
type OrcaConfig struct {
	ProgramID string   `mapstructure:"program_id"` // Orca Whirlpool program
	Pools     []string `mapstructure:"pools"`      // Pool addresses to monitor
	Fee       int      `mapstructure:"fee"`        // Default fee in basis points (default 30)
}

// JupiterConfig holds Jupiter/Meteora configuration
type JupiterConfig struct {
	ProgramID     string   `mapstructure:"program_id"`      // Meteora Dynamic AMM program
	DLMMProgramID string   `mapstructure:"dlmm_program_id"` // Meteora DLMM program
	Pools         []string `mapstructure:"pools"`           // Pool addresses to monitor
	Fee           int      `mapstructure:"fee"`             // Default fee in basis points (default 25)
}

// EVMChainConfig holds EVM-compatible chain configuration
type EVMChainConfig struct {
	Enabled bool         `mapstructure:"enabled"`
	ChainID int64        `mapstructure:"chain_id"`
	RPC     RPCConfig    `mapstructure:"rpc"`
	Wallet  WalletConfig `mapstructure:"wallet"`
	DEX     EVMDEXConfig `mapstructure:"dex"`
}

// RPCConfig holds RPC connection configuration
type RPCConfig struct {
	Primary      string   `mapstructure:"primary"`
	WSPrimary    string   `mapstructure:"ws_primary"` // WebSocket endpoint for events/subscriptions
	Backup       []string `mapstructure:"backup"`
	SequencerURL string   `mapstructure:"sequencer_url"` // Direct sequencer endpoint for TX submission (Arbitrum)
	SequencerWS  string   `mapstructure:"sequencer_ws"`  // Sequencer WebSocket feed

	// IPC — Unix socket for local node (fastest: ~0.1ms latency, no rate limits)
	// If set, used as PRIMARY connection instead of HTTP/WS RPC
	// Example: "/tmp/reth.ipc" or "/root/.local/share/reth/mainnet/reth.ipc"
	IPC string `mapstructure:"ipc"`

	// Flashblocks (Base L2) — 200ms sub-block streaming
	FlashblocksWS  string `mapstructure:"flashblocks_ws"`  // wss://mainnet.flashblocks.base.org/ws (raw stream, Brotli+JSON)
	FlashblocksRPC string `mapstructure:"flashblocks_rpc"` // https://mainnet-preconf.base.org (use "pending" tag)

	// Snowsight (Avalanche) — mempool stream from validator network
	SnowsightWS string `mapstructure:"snowsight_ws"` // ws://mempool-stream.snowsight.chainsight.dev:8589

	// MEV Zone (Avalanche) — Flashbots-style bundle builder for priority block inclusion
	MevZoneRPC string `mapstructure:"mev_zone_rpc"` // https://builder.mev.zone/ext/bc/C/rpc
	MevZoneTip string `mapstructure:"mev_zone_tip"` // 0x00b22a6a183ddbefe7b515a73ec2dc7c39bf82ce
}

// EVMDEXConfig holds EVM DEX configurations
type EVMDEXConfig struct {
	// BSC DEXes
	PancakeSwap UniswapV2Config `mapstructure:"pancakeswap"`
	BiSwap      UniswapV2Config `mapstructure:"biswap"`
	ApeSwap     UniswapV2Config `mapstructure:"apeswap"`
	MDEX        UniswapV2Config `mapstructure:"mdex"`
	BabySwap    UniswapV2Config `mapstructure:"babyswap"`
	// Arbitrum DEXes
	Uniswap   UniswapV3Config `mapstructure:"uniswap"`
	SushiSwap UniswapV2Config `mapstructure:"sushiswap"`
	Camelot   UniswapV2Config `mapstructure:"camelot"`
	Zyber     UniswapV2Config `mapstructure:"zyber"`
	TraderJoe UniswapV2Config `mapstructure:"traderjoe"`
}

// UniswapV2Config holds Uniswap V2 compatible DEX configuration
type UniswapV2Config struct {
	Router    string `mapstructure:"router"`
	RouterV2  string `mapstructure:"router_v2"`
	Factory   string `mapstructure:"factory"`
	FactoryV2 string `mapstructure:"factory_v2"`
	Fee       int    `mapstructure:"fee"` // Fee in basis points (e.g., 25 = 0.25%, 30 = 0.3%)
}

// UniswapV3Config holds Uniswap V3 compatible DEX configuration
type UniswapV3Config struct {
	RouterV3  string `mapstructure:"router_v3"`
	FactoryV3 string `mapstructure:"factory_v3"`
	QuoterV3  string `mapstructure:"quoter_v3"`
}

// StorageConfig holds storage configurations
type StorageConfig struct {
	Redis      RedisConfig      `mapstructure:"redis"`
	ClickHouse ClickHouseConfig `mapstructure:"clickhouse"`
	Postgres   PostgresConfig   `mapstructure:"postgres"`
}

// PostgresConfig holds PostgreSQL configuration
type PostgresConfig struct {
	Host            string        `mapstructure:"host"`
	Port            int           `mapstructure:"port"`
	User            string        `mapstructure:"user"`
	PasswordEnv     string        `mapstructure:"password_env"`
	Database        string        `mapstructure:"database"`
	SSLMode         string        `mapstructure:"sslmode"`
	MaxOpenConns    int           `mapstructure:"max_open_conns"`
	MaxIdleConns    int           `mapstructure:"max_idle_conns"`
	ConnMaxLifetime time.Duration `mapstructure:"conn_max_lifetime"`
}

// SQLiteConfig holds SQLite configuration (deprecated, kept for compatibility)
type SQLiteConfig struct {
	Path string `mapstructure:"path"`
}

// RedisConfig holds Redis configuration
type RedisConfig struct {
	Host        string `mapstructure:"host"`
	PasswordEnv string `mapstructure:"password_env"`
	DB          int    `mapstructure:"db"`
	PoolSize    int    `mapstructure:"pool_size"`
}

// ClickHouseConfig holds ClickHouse configuration
type ClickHouseConfig struct {
	Host        string `mapstructure:"host"`
	Database    string `mapstructure:"database"`
	Username    string `mapstructure:"username"`
	PasswordEnv string `mapstructure:"password_env"`
}

// TradingConfig holds trading parameters
type TradingConfig struct {
	Mode                  string            `mapstructure:"mode"`
	BaseAssets            map[string]string `mapstructure:"base_assets"`
	MinSpreadBps          int               `mapstructure:"min_spread_bps"`
	MinSpreadPct          float64           `mapstructure:"min_spread_pct"`
	MinLiquidityUSD       float64           `mapstructure:"min_liquidity_usd"`
	MaxSlippagePct        float64           `mapstructure:"max_slippage_pct"`
	MinProfitUSD          float64           `mapstructure:"min_profit_usd"`
	MaxGasCostUSD         float64           `mapstructure:"max_gas_cost_usd"`
	MaxPriceImpactPct     float64           `mapstructure:"max_price_impact_pct"`
	MaxPositionUSD        float64           `mapstructure:"max_position_usd"`
	MaxTradeUSD           decimal.Decimal   `mapstructure:"max_trade_usd"`      // Max single trade amount (HARD LIMIT)
	MaxDailyLossUSD       decimal.Decimal   `mapstructure:"max_daily_loss_usd"` // Max daily loss (HARD LIMIT)
	ScanInterval          time.Duration     `mapstructure:"scan_interval"`
	ExecutionTimeout      time.Duration     `mapstructure:"execution_timeout"`
	OpportunityTTL        time.Duration     `mapstructure:"opportunity_ttl"`
	BalanceUpdateInterval time.Duration     `mapstructure:"balance_update_interval"`
	GasUpdateInterval     time.Duration     `mapstructure:"gas_update_interval"`
	MaxGasPriceGwei       float64           `mapstructure:"max_gas_price_gwei"`

	// Target allocations for portfolio rebalancing (token -> percentage)
	TONTargetAllocation      map[string]float64 `mapstructure:"ton_target_allocation"`
	BSCTargetAllocation      map[string]float64 `mapstructure:"bsc_target_allocation"`
	ArbitrumTargetAllocation map[string]float64 `mapstructure:"arbitrum_target_allocation"`
	SolanaTargetAllocation   map[string]float64 `mapstructure:"solana_target_allocation"`

	// Decimal versions (populated by ToDecimal(), skip mapstructure)
	MinSpreadPctDec    decimal.Decimal `mapstructure:"-"`
	MinLiquidityDec    decimal.Decimal `mapstructure:"-"`
	MaxSlippageDec     decimal.Decimal `mapstructure:"-"`
	MinProfitDec       decimal.Decimal `mapstructure:"-"`
	MaxGasCostDec      decimal.Decimal `mapstructure:"-"`
	MaxPriceImpactDec  decimal.Decimal `mapstructure:"-"`
	MaxPositionDec     decimal.Decimal `mapstructure:"-"`
	MaxGasPriceGweiDec decimal.Decimal `mapstructure:"-"`
}

// ToDecimal converts all float64 financial fields to their decimal.Decimal counterparts.
// Must be called after config is loaded from YAML/mapstructure.
func (tc *TradingConfig) ToDecimal() {
	tc.MinSpreadPctDec = decimal.NewFromFloat(tc.MinSpreadPct)
	tc.MinLiquidityDec = decimal.NewFromFloat(tc.MinLiquidityUSD)
	tc.MaxSlippageDec = decimal.NewFromFloat(tc.MaxSlippagePct)
	tc.MinProfitDec = decimal.NewFromFloat(tc.MinProfitUSD)
	tc.MaxGasCostDec = decimal.NewFromFloat(tc.MaxGasCostUSD)
	tc.MaxPriceImpactDec = decimal.NewFromFloat(tc.MaxPriceImpactPct)
	tc.MaxPositionDec = decimal.NewFromFloat(tc.MaxPositionUSD)
	tc.MaxGasPriceGweiDec = decimal.NewFromFloat(tc.MaxGasPriceGwei)
}

// Decimal accessors for financial config fields to avoid float64 precision loss.
// The float64 fields are kept for mapstructure/YAML compatibility, but all code should use these.

// MinSpreadPctDecimal returns MinSpreadPct as decimal.Decimal
func (tc *TradingConfig) MinSpreadPctDecimal() decimal.Decimal {
	return decimal.NewFromFloat(tc.MinSpreadPct)
}

// MinLiquidityUSDDecimal returns MinLiquidityUSD as decimal.Decimal
func (tc *TradingConfig) MinLiquidityUSDDecimal() decimal.Decimal {
	return decimal.NewFromFloat(tc.MinLiquidityUSD)
}

// MinProfitUSDDecimal returns MinProfitUSD as decimal.Decimal
func (tc *TradingConfig) MinProfitUSDDecimal() decimal.Decimal {
	return decimal.NewFromFloat(tc.MinProfitUSD)
}

// MaxGasCostUSDDecimal returns MaxGasCostUSD as decimal.Decimal
func (tc *TradingConfig) MaxGasCostUSDDecimal() decimal.Decimal {
	return decimal.NewFromFloat(tc.MaxGasCostUSD)
}

// MaxPositionUSDDecimal returns MaxPositionUSD as decimal.Decimal
func (tc *TradingConfig) MaxPositionUSDDecimal() decimal.Decimal {
	return decimal.NewFromFloat(tc.MaxPositionUSD)
}

// MaxSlippagePctDecimal returns MaxSlippagePct as decimal.Decimal
func (tc *TradingConfig) MaxSlippagePctDecimal() decimal.Decimal {
	return decimal.NewFromFloat(tc.MaxSlippagePct)
}

// MaxPriceImpactPctDecimal returns MaxPriceImpactPct as decimal.Decimal
func (tc *TradingConfig) MaxPriceImpactPctDecimal() decimal.Decimal {
	return decimal.NewFromFloat(tc.MaxPriceImpactPct)
}

// MaxGasPriceGweiDecimal returns MaxGasPriceGwei as decimal.Decimal
func (tc *TradingConfig) MaxGasPriceGweiDecimal() decimal.Decimal {
	return decimal.NewFromFloat(tc.MaxGasPriceGwei)
}

// RiskConfig holds risk management parameters
type RiskConfig struct {
	MaxPositionPct         float64       `mapstructure:"max_position_pct"`
	MaxDailyVolumeUSD      float64       `mapstructure:"max_daily_volume_usd"`
	MaxDailyLossUSD        float64       `mapstructure:"max_daily_loss_usd"`
	MaxDailyLossPct        float64       `mapstructure:"max_daily_loss_pct"`
	MaxTotalLossUSD        float64       `mapstructure:"max_total_loss_usd"`
	MaxConsecutiveLosses   int           `mapstructure:"max_consecutive_losses"`
	MaxTradesPerDay        int           `mapstructure:"max_trades_per_day"`
	MaxTradesPerHour       int           `mapstructure:"max_trades_per_hour"`
	MinTimeBetweenTrades   time.Duration `mapstructure:"min_time_between_trades"`
	MaxGasPriceGwei        float64       `mapstructure:"max_gas_price_gwei"`
	MinLiquidityRatio      float64       `mapstructure:"min_liquidity_ratio"`
	CircuitBreakerCooldown time.Duration `mapstructure:"circuit_breaker_cooldown"`

	// Decimal versions (populated by ToDecimal(), skip mapstructure)
	MaxPositionPctDec    decimal.Decimal `mapstructure:"-"`
	MaxDailyVolumeUSDDec decimal.Decimal `mapstructure:"-"`
	MaxDailyLossUSDDec   decimal.Decimal `mapstructure:"-"`
	MaxDailyLossPctDec   decimal.Decimal `mapstructure:"-"`
	MaxTotalLossUSDDec   decimal.Decimal `mapstructure:"-"`
	MaxGasPriceGweiDec   decimal.Decimal `mapstructure:"-"`
	MinLiquidityRatioDec decimal.Decimal `mapstructure:"-"`
}

// ToDecimal converts all float64 financial fields to their decimal.Decimal counterparts.
func (rc *RiskConfig) ToDecimal() {
	rc.MaxPositionPctDec = decimal.NewFromFloat(rc.MaxPositionPct)
	rc.MaxDailyVolumeUSDDec = decimal.NewFromFloat(rc.MaxDailyVolumeUSD)
	rc.MaxDailyLossUSDDec = decimal.NewFromFloat(rc.MaxDailyLossUSD)
	rc.MaxDailyLossPctDec = decimal.NewFromFloat(rc.MaxDailyLossPct)
	rc.MaxTotalLossUSDDec = decimal.NewFromFloat(rc.MaxTotalLossUSD)
	rc.MaxGasPriceGweiDec = decimal.NewFromFloat(rc.MaxGasPriceGwei)
	rc.MinLiquidityRatioDec = decimal.NewFromFloat(rc.MinLiquidityRatio)
}

// SecurityConfig holds security parameters
type SecurityConfig struct {
	EnableHoneypotCheck bool          `mapstructure:"enable_honeypot_check"`
	HoneypotCacheTTL    time.Duration `mapstructure:"honeypot_cache_ttl"`
	MaxTaxThreshold     float64       `mapstructure:"max_tax_threshold"`
	MinSafetyScore      int           `mapstructure:"min_safety_score"`
	UseGoPlus           bool          `mapstructure:"use_goplus"`
	GoPlusAPIKeyEnv     string        `mapstructure:"goplus_api_key_env"`
	UseHoneypotIs       bool          `mapstructure:"use_honeypot_is"`
	BlacklistTokens     []string      `mapstructure:"blacklist_tokens"`
	BlacklistCreators   []string      `mapstructure:"blacklist_creators"`
	WhitelistTokens     []string      `mapstructure:"whitelist_tokens"`
	// HoneypotCheckerAddresses maps chain name to deployed HoneypotChecker (batch) contract address
	HoneypotCheckerAddresses map[string]string `mapstructure:"honeypot_checker_addresses"`
	// BatchScanInterval is how often to run batch honeypot scans (default 5m)
	BatchScanInterval time.Duration `mapstructure:"batch_scan_interval"`
	// BatchSize is the number of tokens per eth_call batch (default 30)
	BatchSize int `mapstructure:"batch_size"`
	// BatchConcurrency is the number of concurrent batch workers (default 3)
	BatchConcurrency int `mapstructure:"batch_concurrency"`
}

// TelegramConfig holds Telegram bot configuration
type TelegramConfig struct {
	Enabled             bool    `mapstructure:"enabled"`
	TokenEnv            string  `mapstructure:"token_env"`
	ChatID              int64   `mapstructure:"chat_id"`
	AdminID             int64   `mapstructure:"admin_id"`
	NotifyOnOpportunity bool    `mapstructure:"notify_on_opportunity"`
	NotifyOnExecution   bool    `mapstructure:"notify_on_execution"`
	NotifyOnError       bool    `mapstructure:"notify_on_error"`
	NotifyOnRiskEvent   bool    `mapstructure:"notify_on_risk_event"`
	MinProfitNotify     float64 `mapstructure:"min_profit_notify"`
}

// APIConfig holds API server configuration
type APIConfig struct {
	Host           string        `mapstructure:"host"`
	Port           int           `mapstructure:"port"`
	RateLimit      int           `mapstructure:"rate_limit"`
	AllowedOrigins []string      `mapstructure:"allowed_origins"`
	APIKeys        []string      `mapstructure:"api_keys"`
	ReadTimeout    time.Duration `mapstructure:"read_timeout"`
	WriteTimeout   time.Duration `mapstructure:"write_timeout"`
	JWTSecretEnv   string        `mapstructure:"jwt_secret_env"`
	// AllowRegistration permits accounts besides the owner.
	AllowRegistration bool `mapstructure:"allow_registration"`
}

// MetricsConfig holds metrics configuration
type MetricsConfig struct {
	Enabled bool `mapstructure:"enabled"`
	Port    int  `mapstructure:"port"`
}

// EncryptionConfig holds encryption configuration
type EncryptionConfig struct {
	KeyEnv    string `mapstructure:"key_env"`
	Algorithm string `mapstructure:"algorithm"`
}

// SafetyMarginsConfig holds per-pool-type safety divisors for off-chain simulation.
// Higher divisor = smaller margin = more opportunities pass filter.
type SafetyMarginsConfig struct {
	V2      int64 `yaml:"v2" mapstructure:"v2"`
	V3      int64 `yaml:"v3" mapstructure:"v3"`
	Algebra int64 `yaml:"algebra" mapstructure:"algebra"`
	LB      int64 `yaml:"lb" mapstructure:"lb"`
	Solidly int64 `yaml:"solidly" mapstructure:"solidly"`
}

// ExecutorConfig holds executor configuration
type ExecutorConfig struct {
	// Mode: "direct" = call routers directly (legacy), "contract" = call SafeFlashArbitrage contract (flash loans)
	Mode               string  `mapstructure:"mode"`
	GasPriceMultiplier float64 `mapstructure:"gas_price_multiplier"`
	MaxGasPrice        uint64  `mapstructure:"max_gas_price"`
	// Per-chain maxGasPrice overrides (wei). Falls back to MaxGasPrice if 0.
	MaxGasPriceArbitrum  uint64        `mapstructure:"max_gas_price_arbitrum"`  // default 1 gwei
	MaxGasPriceBase      uint64        `mapstructure:"max_gas_price_base"`      // default 0.1 gwei
	MaxGasPriceAvalanche uint64        `mapstructure:"max_gas_price_avalanche"` // default 50 gwei
	MaxGasPriceBSC       uint64        `mapstructure:"max_gas_price_bsc"`       // default 5 gwei
	MaxGasPriceSonic     uint64        `mapstructure:"max_gas_price_sonic"`     // default 200 gwei
	MaxSlippage          float64       `mapstructure:"max_slippage"`
	TxTimeout            time.Duration `mapstructure:"tx_timeout"`
	ConfirmationBlocks   int           `mapstructure:"confirmation_blocks"`
	MaxRetries           int           `mapstructure:"max_retries"`
	// ContractAddresses maps chain name to SafeFlashArbitrage contract address
	ContractAddresses map[string]string `mapstructure:"contract_addresses"`

	// ArbitrumFlashBotAddress is the deployed ArbitrumFlashBot contract address
	ArbitrumFlashBotAddress string `mapstructure:"arbitrum_flash_bot_address"`

	// BaseFlashBotAddress is the deployed FlashBot contract address on Base
	BaseFlashBotAddress string `mapstructure:"base_flash_bot_address"`

	// AvalancheFlashBotAddress is the deployed FlashBot contract address on Avalanche
	AvalancheFlashBotAddress string `mapstructure:"avalanche_flash_bot_address"`

	// BSCFlashBotAddress is the deployed BSCFlashArb contract address on BSC
	BSCFlashBotAddress string `mapstructure:"bsc_flash_bot_address"`

	// SonicFlashBotAddress is the deployed FlashBot contract address on Sonic
	SonicFlashBotAddress string `mapstructure:"sonic_flash_bot_address"`

	// OnchainExecutor config (used when Mode="onchain")
	ScanPoolsMax         int     `mapstructure:"scan_pools_max"`
	MinProfitAfterGasUSD float64 `mapstructure:"min_profit_after_gas_usd"`
	MaxFlashAmountUSD    float64 `mapstructure:"max_flash_amount_usd"`
	OptimalAmountIter    int     `mapstructure:"optimal_amount_iterations"`

	// Liquidity filter: pools below this USD threshold are deactivated (default $10000)
	MinPoolLiquidityUSD float64 `mapstructure:"min_pool_liquidity_usd"`

	// SafetyMargins overrides default per-pool-type safety divisors (0 = use code default).
	SafetyMargins SafetyMarginsConfig `mapstructure:"safety_margins"`

	// Per-chain max hops for route precomputation (2 = only 2-hop, 3 = 2+3-hop, 4 = 2+3+4-hop).
	// Default 3 for all chains. Set to 4 to enable 4-hop routes (expensive, high gas, high staleness).
	MaxHopsBSC       int `mapstructure:"max_hops_bsc"`
	MaxHopsAvalanche int `mapstructure:"max_hops_avalanche"`
	MaxHopsSonic     int `mapstructure:"max_hops_sonic"`

	// Failed route cooldown (in blocks). Lower = faster retry after market changes.
	// "no_profit" failures use FailedRouteCooldownBlocks (default 10, ~20s on Avalanche).
	// "sim_revert"/"tx_fail" failures use FailedRouteSimRevertCooldown (default 50, ~100s).
	FailedRouteCooldownBlocks    int `mapstructure:"failed_route_cooldown_blocks"`
	FailedRouteSimRevertCooldown int `mapstructure:"failed_route_sim_revert_cooldown"`

	// Per-chain min profit after gas (overrides global MinProfitAfterGasUSD)
	MinProfitAfterGasSonicUSD float64 `mapstructure:"min_profit_after_gas_sonic_usd"`
	// FeeM gas discount (0.0-1.0) — fraction of gas refunded by Sonic FeeM
	SonicFeeMGasDiscount float64 `mapstructure:"sonic_feem_gas_discount"`

	// Decimal versions (populated by ToDecimal(), skip mapstructure)
	GasPriceMultiplierDec     decimal.Decimal `mapstructure:"-"`
	MaxSlippageDec            decimal.Decimal `mapstructure:"-"`
	MinProfitAfterGasDec      decimal.Decimal `mapstructure:"-"`
	MinProfitAfterGasSonicDec decimal.Decimal `mapstructure:"-"`
	MaxFlashAmountDec         decimal.Decimal `mapstructure:"-"`
	MinPoolLiquidityDec       decimal.Decimal `mapstructure:"-"`
}

// ToDecimal converts all float64 financial fields to their decimal.Decimal counterparts.
func (ec *ExecutorConfig) ToDecimal() {
	ec.GasPriceMultiplierDec = decimal.NewFromFloat(ec.GasPriceMultiplier)
	ec.MaxSlippageDec = decimal.NewFromFloat(ec.MaxSlippage)
	ec.MinProfitAfterGasDec = decimal.NewFromFloat(ec.MinProfitAfterGasUSD)
	ec.MinProfitAfterGasSonicDec = decimal.NewFromFloat(ec.MinProfitAfterGasSonicUSD)
	ec.MaxFlashAmountDec = decimal.NewFromFloat(ec.MaxFlashAmountUSD)
	ec.MinPoolLiquidityDec = decimal.NewFromFloat(ec.MinPoolLiquidityUSD)
}

// GetMaxGasPriceForChain returns the per-chain maxGasPrice in wei.
// Falls back to global MaxGasPrice, then to a sensible per-chain default.
func (c *ExecutorConfig) GetMaxGasPriceForChain(chain string) uint64 {
	switch chain {
	case "arbitrum":
		if c.MaxGasPriceArbitrum > 0 {
			return c.MaxGasPriceArbitrum
		}
		if c.MaxGasPrice > 0 {
			return c.MaxGasPrice
		}
		return 1_000_000_000 // 1 gwei default for Arbitrum L2
	case "base":
		if c.MaxGasPriceBase > 0 {
			return c.MaxGasPriceBase
		}
		// Do NOT fall back to global MaxGasPrice for Base — 100 Gwei is ~1000x too high
		return 100_000_000 // 0.1 gwei default for Base L2 (typically 0.001-0.01 gwei)
	case "avalanche":
		if c.MaxGasPriceAvalanche > 0 {
			return c.MaxGasPriceAvalanche
		}
		if c.MaxGasPrice > 0 {
			return c.MaxGasPrice
		}
		return 50_000_000_000 // 50 gwei default for Avalanche L1
	case "bsc":
		if c.MaxGasPriceBSC > 0 {
			return c.MaxGasPriceBSC
		}
		if c.MaxGasPrice > 0 {
			return c.MaxGasPrice
		}
		return 5_000_000_000 // 5 gwei default for BSC (typical 1-3 gwei)
	case "sonic":
		if c.MaxGasPriceSonic > 0 {
			return c.MaxGasPriceSonic
		}
		return 200_000_000_000 // 200 gwei default for Sonic L1
	default:
		if c.MaxGasPrice > 0 {
			return c.MaxGasPrice
		}
		return 100_000_000_000 // 100 gwei default
	}
}

// ExecutionLoopConfig holds configuration for the automated execution loop
type ExecutionLoopConfig struct {
	Enabled             bool          `mapstructure:"enabled"`
	MinProfitUSD        float64       `mapstructure:"min_profit_usd"`
	MaxDailyGasLossUSD  float64       `mapstructure:"max_daily_gas_loss_usd"`
	CircuitBreakerMax   int           `mapstructure:"circuit_breaker_max"`
	CircuitBreakerPause time.Duration `mapstructure:"circuit_breaker_pause"`
	MaxFlashAmountUSD   float64       `mapstructure:"max_flash_amount_usd"`
	MinFlashAmountUSD   float64       `mapstructure:"min_flash_amount_usd"`

	// Decimal versions (populated by ToDecimal(), skip mapstructure)
	MinProfitDec       decimal.Decimal `mapstructure:"-"`
	MaxDailyGasLossDec decimal.Decimal `mapstructure:"-"`
	MaxFlashAmountDec  decimal.Decimal `mapstructure:"-"`
	MinFlashAmountDec  decimal.Decimal `mapstructure:"-"`
}

// ToDecimal converts all float64 financial fields to their decimal.Decimal counterparts.
func (el *ExecutionLoopConfig) ToDecimal() {
	el.MinProfitDec = decimal.NewFromFloat(el.MinProfitUSD)
	el.MaxDailyGasLossDec = decimal.NewFromFloat(el.MaxDailyGasLossUSD)
	el.MaxFlashAmountDec = decimal.NewFromFloat(el.MaxFlashAmountUSD)
	el.MinFlashAmountDec = decimal.NewFromFloat(el.MinFlashAmountUSD)
}

// Executor mode constants
const (
	ExecutorModeDirect   = "direct"   // Direct router calls (legacy)
	ExecutorModeContract = "contract" // SafeFlashArbitrage smart contract (flash loans)
	ExecutorModeOnchain  = "onchain"  // ArbitrumFlashBot on-chain executor (block-by-block)
)

// TradingMode constants
const (
	TradingModeAuto   = "auto"
	TradingModeAlert  = "alert"
	TradingModeDryRun = "dry_run"
)

// Environment constants
const (
	EnvProduction  = "production"
	EnvDevelopment = "development"
)

// LiquidationConfig holds configuration for the lending protocol liquidation module.
// Monitors Venus (BSC), Aave V3 (Avalanche), and Benqi (Avalanche) for underwater
// borrowers and executes profitable flash-loan-based liquidations.
type LiquidationConfig struct {
	Enabled bool `mapstructure:"enabled"`

	// BSC (Venus Protocol)
	BSCEnabled         bool    `mapstructure:"bsc_enabled"`
	BSCContractAddress string  `mapstructure:"bsc_contract_address"` // Deployed LiquidationBot on BSC
	BSCMinProfitUSD    float64 `mapstructure:"bsc_min_profit_usd"`   // Min net profit after gas ($)
	BSCMaxGasGwei      float64 `mapstructure:"bsc_max_gas_gwei"`     // Max gas price
	BSCMaxRepayUSD     float64 `mapstructure:"bsc_max_repay_usd"`    // Max single liquidation size ($)
	VenusComptroller   string  `mapstructure:"venus_comptroller"`
	VenusOracle        string  `mapstructure:"venus_oracle"`

	// Avalanche (Aave V3 + Benqi)
	AvalancheEnabled         bool    `mapstructure:"avalanche_enabled"`
	AvalancheContractAddress string  `mapstructure:"avalanche_contract_address"` // Deployed LiquidationBot on Avalanche
	AvalancheMinProfitUSD    float64 `mapstructure:"avalanche_min_profit_usd"`
	AvalancheMaxGasGwei      float64 `mapstructure:"avalanche_max_gas_gwei"`
	AvalancheMaxRepayUSD     float64 `mapstructure:"avalanche_max_repay_usd"`
	AaveV3Pool               string  `mapstructure:"aave_v3_pool"`      // 0x794a61358D6845594F94dc1DB02A252b5b4814aD
	BenqiComptroller         string  `mapstructure:"benqi_comptroller"` // 0x486Af39519B4Dc9a7fCcd318217352830D8B1cf0
	BenqiOracle              string  `mapstructure:"benqi_oracle"`

	// Sonic — Aave V3
	SonicEnabled                  bool    `mapstructure:"sonic_enabled"`
	SonicContractAddress          string  `mapstructure:"sonic_contract_address"`
	SonicMinProfitUSD             float64 `mapstructure:"sonic_min_profit_usd"`
	SonicMaxGasGwei               float64 `mapstructure:"sonic_max_gas_gwei"`
	SonicMaxRepayUSD              float64 `mapstructure:"sonic_max_repay_usd"`
	SonicAaveV3Pool               string  `mapstructure:"sonic_aave_v3_pool"`
	SonicHistoricalLookbackBlocks uint64  `mapstructure:"sonic_historical_lookback_blocks"`
	SonicDedicatedRPC             string  `mapstructure:"sonic_dedicated_rpc"`

	// Pyth oracle bundling (Sonic)
	SonicPythEnabled   bool   `mapstructure:"sonic_pyth_enabled"`
	SonicPythOracle    string `mapstructure:"sonic_pyth_oracle"`     // Pyth contract on Sonic (0x2880aB155794e7179c9eE2e38200202908C17B43)
	SonicPythHermesURL string `mapstructure:"sonic_pyth_hermes_url"` // Hermes SSE endpoint (https://hermes.pyth.network)

	// Monitoring parameters
	BorrowerScanIntervalMs            int     `mapstructure:"borrower_scan_interval_ms"`            // Health scan interval (default 500)
	MaxTrackedBorrowers               int     `mapstructure:"max_tracked_borrowers"`                // Cap on tracked borrowers (default 10000)
	BSCHistoricalLookbackBlocks       uint64  `mapstructure:"bsc_historical_lookback_blocks"`       // BSC lookback for Borrow events (default 10M ≈ 52 days)
	AvalancheHistoricalLookbackBlocks uint64  `mapstructure:"avalanche_historical_lookback_blocks"` // Avalanche lookback for Borrow events (default 5M ≈ 115 days)
	HFColdThreshold                   float64 `mapstructure:"hf_cold_threshold"`                    // 1.20 — scan rarely
	HFWarmThreshold                   float64 `mapstructure:"hf_warm_threshold"`                    // 1.05 — scan frequently
	PriceDropEmergencyPct             float64 `mapstructure:"price_drop_emergency_pct"`             // 2.0 = 2% drop triggers emergency rescan
	PriceDropWindowSec                int     `mapstructure:"price_drop_window_sec"`                // 30s window for price drop detection

	// Speculative liquidation: attempt liquidation when HF is above 1.0 but below this threshold.
	// Oracle latency means on-chain HF lags real HF by ~1-2 blocks. A position at HF=1.002
	// is likely already underwater by the time our TX lands. Default 1.003.
	SpeculativeHFThreshold float64 `mapstructure:"speculative_hf_threshold"`

	// Circuit breaker (separate from arbitrage)
	CircuitBreakerMax      int `mapstructure:"circuit_breaker_max"`       // Consecutive failures before pause
	CircuitBreakerPauseSec int `mapstructure:"circuit_breaker_pause_sec"` // Pause duration

	// Safety
	SimulateBeforeSend   bool    `mapstructure:"simulate_before_send"`    // Always simulate via eth_call
	GasSafetyMultiplier  float64 `mapstructure:"gas_safety_multiplier"`   // Profit must exceed gas*N
	NotProfitCooldownSec int     `mapstructure:"not_profit_cooldown_sec"` // Cooldown for unprofitable borrowers (max 300s)

	// Dedicated RPC endpoints for liquidation module (avoids IPC contention with arb Multicall3)
	BSCDedicatedRPC       string `mapstructure:"bsc_dedicated_rpc"`       // e.g. "ws://localhost:8546"
	AvalancheDedicatedRPC string `mapstructure:"avalanche_dedicated_rpc"` // e.g. "ws://localhost:9650/ext/bc/C/ws"

	// Decimal versions (populated by ToDecimal())
	BSCMinProfitDec        decimal.Decimal `mapstructure:"-"`
	AvalancheMinProfitDec  decimal.Decimal `mapstructure:"-"`
	SonicMinProfitDec      decimal.Decimal `mapstructure:"-"`
	BSCMaxRepayDec         decimal.Decimal `mapstructure:"-"`
	AvalancheMaxRepayDec   decimal.Decimal `mapstructure:"-"`
	SonicMaxRepayDec       decimal.Decimal `mapstructure:"-"`
	BSCMaxGasGweiDec       decimal.Decimal `mapstructure:"-"`
	AvalancheMaxGasGweiDec decimal.Decimal `mapstructure:"-"`
	SonicMaxGasGweiDec     decimal.Decimal `mapstructure:"-"`
	HFColdDec              decimal.Decimal `mapstructure:"-"`
	HFWarmDec              decimal.Decimal `mapstructure:"-"`
	GasSafetyDec           decimal.Decimal `mapstructure:"-"`
	SpeculativeHFDec       decimal.Decimal `mapstructure:"-"`
}

// ToDecimal converts float64 financial fields to decimal.Decimal .
// Called once at startup — all hot paths use pre-computed decimal values.
func (lc *LiquidationConfig) ToDecimal() {
	lc.BSCMinProfitDec = decimal.NewFromFloat(lc.BSCMinProfitUSD)
	lc.AvalancheMinProfitDec = decimal.NewFromFloat(lc.AvalancheMinProfitUSD)
	lc.SonicMinProfitDec = decimal.NewFromFloat(lc.SonicMinProfitUSD)
	lc.BSCMaxRepayDec = decimal.NewFromFloat(lc.BSCMaxRepayUSD)
	lc.AvalancheMaxRepayDec = decimal.NewFromFloat(lc.AvalancheMaxRepayUSD)
	lc.SonicMaxRepayDec = decimal.NewFromFloat(lc.SonicMaxRepayUSD)
	lc.BSCMaxGasGweiDec = decimal.NewFromFloat(lc.BSCMaxGasGwei)
	lc.AvalancheMaxGasGweiDec = decimal.NewFromFloat(lc.AvalancheMaxGasGwei)
	lc.SonicMaxGasGweiDec = decimal.NewFromFloat(lc.SonicMaxGasGwei)
	lc.HFColdDec = decimal.NewFromFloat(lc.HFColdThreshold)
	lc.HFWarmDec = decimal.NewFromFloat(lc.HFWarmThreshold)
	lc.GasSafetyDec = decimal.NewFromFloat(lc.GasSafetyMultiplier)
	if lc.SpeculativeHFThreshold <= 0 {
		lc.SpeculativeHFThreshold = 1.003 // default
	}
	lc.SpeculativeHFDec = decimal.NewFromFloat(lc.SpeculativeHFThreshold)
}

// GetAllEVMChains returns a unified map of all EVM chain configs.
// Merges legacy BSC/Arbitrum fields with dynamic EVM map.
func (c *ChainsConfig) GetAllEVMChains() map[string]EVMChainConfig {
	result := make(map[string]EVMChainConfig)

	// Add legacy named chains.
	if c.BSC.Enabled {
		result["bsc"] = c.BSC.EVMChainConfig
	}
	if c.Arbitrum.Enabled {
		result["arbitrum"] = c.Arbitrum
	}
	if c.Base.Enabled {
		result["base"] = c.Base
	}
	if c.Avalanche.Enabled {
		result["avalanche"] = c.Avalanche
	}
	if c.Sonic.Enabled {
		result["sonic"] = c.Sonic
	}

	// Add dynamic EVM chains (overrides legacy if same name).
	for name, cfg := range c.EVM {
		if cfg.Enabled {
			result[name] = cfg
		}
	}

	return result
}

// GetEVMChainConfig returns config for a specific EVM chain by name.
// Checks legacy fields first, then the dynamic EVM map.
func (c *ChainsConfig) GetEVMChainConfig(name string) (EVMChainConfig, bool) {
	switch name {
	case "bsc":
		if c.BSC.Enabled {
			return c.BSC.EVMChainConfig, true
		}
	case "arbitrum":
		if c.Arbitrum.Enabled {
			return c.Arbitrum, true
		}
	case "base":
		if c.Base.Enabled {
			return c.Base, true
		}
	case "avalanche":
		if c.Avalanche.Enabled {
			return c.Avalanche, true
		}
	case "sonic":
		if c.Sonic.Enabled {
			return c.Sonic, true
		}
	}
	if cfg, ok := c.EVM[name]; ok && cfg.Enabled {
		return cfg, true
	}
	return EVMChainConfig{}, false
}

// IsEVMChainEnabled returns true if an EVM chain is enabled.
func (c *ChainsConfig) IsEVMChainEnabled(name string) bool {
	_, ok := c.GetEVMChainConfig(name)
	return ok
}
