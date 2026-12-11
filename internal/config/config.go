package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/shopspring/decimal"
	"github.com/spf13/viper"

	"neuroarb/pkg/logger"
)

var (
	globalConfig *Config
	configMu     sync.RWMutex

	ErrConfigNotLoaded      = errors.New("configuration not loaded")
	ErrMissingRequiredField = errors.New("missing required configuration field")
	ErrInvalidValue         = errors.New("invalid configuration value")
)

// Load loads configuration from file and environment variables
func Load(configPath string) (*Config, error) {
	v := viper.New()

	// Set config file path
	if configPath != "" {
		v.SetConfigFile(configPath)
	} else {
		v.SetConfigName("config")
		v.SetConfigType("yaml")
		v.AddConfigPath(".")
		v.AddConfigPath("./configs")
		v.AddConfigPath("/etc/neuroarb")
	}

	// Enable environment variable override
	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	// Set defaults
	setDefaults(v)

	// Read config file
	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, fmt.Errorf("error reading config file: %w", err)
		}
		logger.Warn("Config file not found, using defaults and environment variables")
	}

	// Unmarshal config
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("error unmarshaling config: %w", err)
	}

	// Resolve environment variables for sensitive fields
	resolveEnvVars(&cfg)

	// Validate config
	if err := validate(&cfg); err != nil {
		return nil, fmt.Errorf("config validation failed: %w", err)
	}

	// Convert float64 config fields to decimal.Decimal as early as possible (precision)
	convertConfigToDecimal(&cfg)

	// Set global config
	configMu.Lock()
	globalConfig = &cfg
	configMu.Unlock()

	logger.Info("Configuration loaded successfully",
		logger.String("environment", cfg.App.Environment),
		logger.String("config_file", v.ConfigFileUsed()),
	)

	return &cfg, nil
}

// Get returns the global configuration
func Get() *Config {
	configMu.RLock()
	defer configMu.RUnlock()

	if globalConfig == nil {
		return nil
	}

	return globalConfig
}

// Reload reloads the configuration from file
func Reload() error {
	configMu.RLock()
	currentConfig := globalConfig
	configMu.RUnlock()

	if currentConfig == nil {
		return ErrConfigNotLoaded
	}

	// Re-load configuration using same path as before
	v := viper.New()
	v.SetConfigName("config")
	v.SetConfigType("yaml")
	v.AddConfigPath(".")
	v.AddConfigPath("./configs")
	v.AddConfigPath("/etc/neuroarb")

	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	setDefaults(v)

	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return fmt.Errorf("error reading config file: %w", err)
		}
	}

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return fmt.Errorf("error unmarshaling config: %w", err)
	}

	resolveEnvVars(&cfg)

	if err := validate(&cfg); err != nil {
		return fmt.Errorf("config validation failed: %w", err)
	}

	// Convert float64 config fields to decimal.Decimal as early as possible (precision)
	convertConfigToDecimal(&cfg)

	configMu.Lock()
	globalConfig = &cfg
	configMu.Unlock()

	logger.Info("Configuration reloaded successfully")

	return nil
}

// MustGet returns the global configuration or panics if not loaded
// Deprecated: Use GetOrError in production code to avoid panics
func MustGet() *Config {
	cfg := Get()
	if cfg == nil {
		panic(ErrConfigNotLoaded)
	}
	return cfg
}

// GetOrError returns the global configuration or an error if not loaded
// Non-panicking alternative to MustGet for production use
func GetOrError() (*Config, error) {
	cfg := Get()
	if cfg == nil {
		return nil, ErrConfigNotLoaded
	}
	return cfg, nil
}

// setDefaults sets default values for configuration
func setDefaults(v *viper.Viper) {
	// App defaults
	v.SetDefault("app.name", "neuroarb")
	v.SetDefault("app.environment", "development")
	v.SetDefault("app.log_level", "info")
	v.SetDefault("app.log_format", "console")

	// Trading defaults
	v.SetDefault("trading.mode", "dry_run")
	v.SetDefault("trading.min_spread_pct", 1.0)
	v.SetDefault("trading.min_spread_bps", 100)
	v.SetDefault("trading.min_liquidity_usd", 50000)
	v.SetDefault("trading.max_slippage_pct", 1.0)
	v.SetDefault("trading.min_profit_usd", 5.0)
	v.SetDefault("trading.max_gas_cost_usd", 5.0)
	v.SetDefault("trading.max_price_impact_pct", 2.0)
	v.SetDefault("trading.max_position_usd", 500)
	v.SetDefault("trading.scan_interval", "5s") // Increased from 2s to keep CPU under 20%
	v.SetDefault("trading.execution_timeout", "30s")
	v.SetDefault("trading.opportunity_ttl", "30s")

	// Risk defaults
	v.SetDefault("risk.max_position_pct", 10)
	v.SetDefault("risk.max_daily_volume_usd", 10000)
	v.SetDefault("risk.max_daily_loss_usd", 100)
	v.SetDefault("risk.max_daily_loss_pct", 5)
	v.SetDefault("risk.max_total_loss_usd", 500)
	v.SetDefault("risk.max_consecutive_losses", 5)
	v.SetDefault("risk.max_trades_per_day", 100)
	v.SetDefault("risk.max_trades_per_hour", 20)
	v.SetDefault("risk.min_time_between_trades", "5s")
	v.SetDefault("risk.max_gas_price_gwei", 100)
	v.SetDefault("risk.min_liquidity_ratio", 0.01)
	v.SetDefault("risk.circuit_breaker_cooldown", "30m")

	// Security defaults
	v.SetDefault("security.enable_honeypot_check", true)
	v.SetDefault("security.honeypot_cache_ttl", "1h")
	v.SetDefault("security.max_tax_threshold", 10.0)
	v.SetDefault("security.min_safety_score", 50)
	v.SetDefault("security.use_goplus", true)
	v.SetDefault("security.use_honeypot_is", true)

	// API defaults
	v.SetDefault("api.host", "0.0.0.0")
	v.SetDefault("api.port", 8080)
	v.SetDefault("api.rate_limit", 100)
	v.SetDefault("api.read_timeout", "30s")
	v.SetDefault("api.write_timeout", "30s")

	// Metrics defaults
	v.SetDefault("metrics.enabled", true)
	v.SetDefault("metrics.port", 9090)

	// Storage defaults
	v.SetDefault("storage.redis.host", "localhost:6379")
	v.SetDefault("storage.redis.db", 0)
	v.SetDefault("storage.redis.pool_size", 10)
	v.SetDefault("storage.clickhouse.host", "localhost:9000")
	v.SetDefault("storage.clickhouse.database", "neuroarb")
	v.SetDefault("storage.clickhouse.username", "default")
	v.SetDefault("storage.sqlite.path", "./data/neuroarb.db")

	// Telegram defaults
	v.SetDefault("telegram.enabled", false)
	v.SetDefault("telegram.notify_on_opportunity", true)
	v.SetDefault("telegram.notify_on_execution", true)
	v.SetDefault("telegram.notify_on_error", true)
	v.SetDefault("telegram.notify_on_risk_event", true)
	v.SetDefault("telegram.min_profit_notify", 10.0)

	// Executor defaults
	v.SetDefault("executor.gas_price_multiplier", 1.1)
	v.SetDefault("executor.max_gas_price", 100000000000)
	v.SetDefault("executor.max_slippage", 2.0)
	v.SetDefault("executor.tx_timeout", "60s")
	v.SetDefault("executor.confirmation_blocks", 1)
	v.SetDefault("executor.max_retries", 3)
	v.SetDefault("executor.min_profit_after_gas_usd", 0.01)        // configurable min profit threshold
	v.SetDefault("executor.min_profit_after_gas_sonic_usd", 0.001) // FeeM: 90% gas refund, $0.001 profitable
	v.SetDefault("executor.sonic_feem_gas_discount", 0.90)         // Sonic FeeM: 90% gas refund

	// Execution Loop defaults
	v.SetDefault("execution_loop.enabled", true)
	v.SetDefault("execution_loop.min_profit_usd", 2.0)
	v.SetDefault("execution_loop.max_daily_gas_loss_usd", 50.0)
	v.SetDefault("execution_loop.circuit_breaker_max", 5)
	v.SetDefault("execution_loop.circuit_breaker_pause", "1m")
	v.SetDefault("execution_loop.max_flash_amount_usd", 500000.0)
	v.SetDefault("execution_loop.min_flash_amount_usd", 1000.0)

	// Encryption defaults
	v.SetDefault("encryption.algorithm", "AES-256-GCM")

	// Wallet defaults
	v.SetDefault("wallet.keystore_path", "./data/keystore")
	v.SetDefault("wallet.auto_lock_timeout", "30m")
	v.SetDefault("wallet.balance_refresh_enabled", true)

	// Additional trading defaults
	v.SetDefault("trading.balance_update_interval", "60s")
	v.SetDefault("trading.gas_update_interval", "30s")
	v.SetDefault("trading.max_gas_price_gwei", 500)

	// Liquidation defaults
	v.SetDefault("liquidation.borrower_scan_interval_ms", 500)
	v.SetDefault("liquidation.max_tracked_borrowers", 10000)
	v.SetDefault("liquidation.hf_cold_threshold", 1.20)
	v.SetDefault("liquidation.hf_warm_threshold", 1.05)
	v.SetDefault("liquidation.circuit_breaker_max", 5)
	v.SetDefault("liquidation.circuit_breaker_pause_sec", 300)
	v.SetDefault("liquidation.gas_safety_multiplier", 2.0)
	v.SetDefault("liquidation.simulate_before_send", true)
	v.SetDefault("liquidation.speculative_hf_threshold", 1.003)
	v.SetDefault("liquidation.bsc_min_profit_usd", 1.0)
	v.SetDefault("liquidation.avalanche_min_profit_usd", 0.5)
	v.SetDefault("liquidation.sonic_min_profit_usd", 0.1)
	v.SetDefault("liquidation.bsc_max_gas_gwei", 5.0)
	v.SetDefault("liquidation.avalanche_max_gas_gwei", 30.0)
	v.SetDefault("liquidation.sonic_max_gas_gwei", 100.0)

	// Provider defaults (RPC URLs come from env vars via ProviderManager)
	v.SetDefault("providers.health_check_interval", "15s")
	v.SetDefault("providers.max_consecutive_errors", 5)
	v.SetDefault("providers.quicknode_rps", 25)
	v.SetDefault("providers.getblock_rps", 10)
	v.SetDefault("providers.chainstack_rps", 10)
	v.SetDefault("providers.only_evm_chains", []string{})

	// Streaming defaults (QuickNode Streams + Yellowstone)
	v.SetDefault("streaming.enabled", true)
	v.SetDefault("streaming.reconnect_interval", "5s")
	v.SetDefault("streaming.max_reconnect_attempts", 10)
	v.SetDefault("streaming.yellowstone.enabled", true)
	v.SetDefault("streaming.yellowstone.commitment_level", "confirmed")

	// Chain defaults - BSC
	v.SetDefault("chains.bsc.enabled", true)
	v.SetDefault("chains.bsc.chain_id", 56)
	v.SetDefault("chains.bsc.rpc.primary", "http://127.0.0.1:8545")
	v.SetDefault("chains.bsc.rpc.backup", []string{
		"http://127.0.0.1:8545",
	})
	v.SetDefault("chains.bsc.dex.pancakeswap.router", "0x10ED43C718714eb63d5aA57B78B54704E256024E")
	v.SetDefault("chains.bsc.dex.pancakeswap.factory", "0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73")
	v.SetDefault("chains.bsc.dex.pancakeswap.fee", 25)
	v.SetDefault("chains.bsc.dex.biswap.router", "0x3a6d8cA21D1CF76F653A67577FA0D27453350dD8")
	v.SetDefault("chains.bsc.dex.biswap.factory", "0x858E3312ed3A876947EA49d572A7C42DE08af7EE")
	v.SetDefault("chains.bsc.dex.biswap.fee", 10)

	// Chain defaults - Arbitrum
	v.SetDefault("chains.arbitrum.enabled", true)
	v.SetDefault("chains.arbitrum.chain_id", 42161)
	v.SetDefault("chains.arbitrum.rpc.primary", "https://arb1.arbitrum.io/rpc")
	v.SetDefault("chains.arbitrum.rpc.backup", []string{
		"https://arbitrum-one.public.blastapi.io",
	})
	v.SetDefault("chains.arbitrum.dex.sushiswap.router", "0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506")
	v.SetDefault("chains.arbitrum.dex.sushiswap.factory", "0xc35DADB65012eC5796536bD9864eD8773aBc74C4")
	v.SetDefault("chains.arbitrum.dex.sushiswap.fee", 30)
	v.SetDefault("chains.arbitrum.dex.uniswap.router", "0xE592427A0AEce92De3Edee1F18E0157C05861564")
	v.SetDefault("chains.arbitrum.dex.uniswap.factory_v3", "0x1F98431c8aD98523631AE4a59f267346ea31F984")
	v.SetDefault("chains.arbitrum.dex.uniswap.quoter", "0xb27308f9F90D607463bb33eA1BeBb41C27CE5AB6")

	// Chain defaults - Base
	v.SetDefault("chains.base.enabled", false)
	v.SetDefault("chains.base.chain_id", 8453)
	v.SetDefault("chains.base.rpc.primary", "https://mainnet.base.org")
	v.SetDefault("chains.base.rpc.backup", []string{
		"https://base-rpc.publicnode.com",
	})

	// Chain defaults - Avalanche
	v.SetDefault("chains.avalanche.enabled", false)
	v.SetDefault("chains.avalanche.chain_id", 43114)
	v.SetDefault("chains.avalanche.rpc.primary", "http://localhost:9650/ext/bc/C/rpc")
	v.SetDefault("chains.avalanche.rpc.backup", []string{})

	// Chain defaults - TON
	v.SetDefault("chains.ton.enabled", true)
	// Public TON liteservers from ton.org global config
	v.SetDefault("chains.ton.liteservers", []map[string]string{
		{
			"host":       "65.21.141.231:17728",
			"public_key": "BYSVpL7aPk0kU5CtlsIae/8mf2B/NrBi7DKmepcjX6Q=",
		},
		{
			"host":       "65.21.141.231:30131",
			"public_key": "GRSy0F3Q0XjhMD9abRG5xHtKfWauP0WGwA+6oYe6p3g=",
		},
		{
			"host":       "135.181.177.59:53312",
			"public_key": "aF91CuUHuuOv9rm2W5+O/4h38M3sRm40DtSdRxQhmtQ=",
		},
	})
	// TON DEX - STON.fi V2 (router != factory)
	v.SetDefault("chains.ton.dex.stonfi.router_address", "EQCqX6RKMKFBvfJfUokC1HEFnOzajS9lC4ppVgMfji_pFRQH")
	v.SetDefault("chains.ton.dex.stonfi.factory_address", "EQB3ncyBUTjZUA5EnFKR5_EnOMI9V1tTEAAPaiU71gc4TiUt")
	v.SetDefault("chains.ton.dex.stonfi.pton_wallet", "EQBnGWMCf3-FZZq1W4IWcWiGAc3PHuZ0_H-7amSFMvDv0LRp")
	// TON DEX - DeDust
	v.SetDefault("chains.ton.dex.dedust.vault_address", "EQDa4VOnTYlLvDJ0gZjNYm5PXfSmmtL6Vs6A_CZEtXCNICq_")
	v.SetDefault("chains.ton.dex.dedust.factory_address", "EQBfBWT7X2BHg9tXAxzhz2aKiNTU1tpt5NsiK0uSDW_YAJ67")

	// Solana defaults
	v.SetDefault("chains.solana.enabled", true)

	// Dynamic EVM chain defaults (RPC URLs come from ProviderManager via env vars)
	// Polygon
	v.SetDefault("chains.evm.polygon.enabled", false)
	v.SetDefault("chains.evm.polygon.chain_id", 137)
	// Optimism
	v.SetDefault("chains.evm.optimism.enabled", false)
	v.SetDefault("chains.evm.optimism.chain_id", 10)
	// Base — now a legacy field (chains.base), not in chains.evm map
	// Avalanche — now a legacy field (chains.avalanche), not in chains.evm map
	// Fantom
	v.SetDefault("chains.evm.fantom.enabled", false)
	v.SetDefault("chains.evm.fantom.chain_id", 250)
	// Celo
	v.SetDefault("chains.evm.celo.enabled", false)
	v.SetDefault("chains.evm.celo.chain_id", 42220)
	// zkSync Era
	v.SetDefault("chains.evm.zksync.enabled", false)
	v.SetDefault("chains.evm.zksync.chain_id", 324)
	// Linea
	v.SetDefault("chains.evm.linea.enabled", false)
	v.SetDefault("chains.evm.linea.chain_id", 59144)
	// Scroll
	v.SetDefault("chains.evm.scroll.enabled", false)
	v.SetDefault("chains.evm.scroll.chain_id", 534352)
	// Blast
	v.SetDefault("chains.evm.blast.enabled", false)
	v.SetDefault("chains.evm.blast.chain_id", 81457)
	// Mantle
	v.SetDefault("chains.evm.mantle.enabled", false)
	v.SetDefault("chains.evm.mantle.chain_id", 5000)
}

// resolveEnvVars resolves environment variables for config fields that need
// eager resolution (e.g., contract addresses that must be available at startup).
// Most sensitive values (passwords, API keys, tokens) are still resolved lazily
// via Get*() methods (e.g., GetRedisPassword, GetGoPlusAPIKey).
func resolveEnvVars(cfg *Config) {
	// Resolve flash arbitrage contract addresses from environment
	if cfg.Executor.ContractAddresses == nil {
		cfg.Executor.ContractAddresses = make(map[string]string)
	}
	if v := os.Getenv("FLASH_ARB_CONTRACT_BSC"); v != "" {
		cfg.Executor.ContractAddresses["bsc"] = v
	}
	if v := os.Getenv("FLASH_ARB_CONTRACT_ARBITRUM"); v != "" {
		cfg.Executor.ContractAddresses["arbitrum"] = v
	}
	if v := os.Getenv("FLASH_ARB_CONTRACT_POLYGON"); v != "" {
		cfg.Executor.ContractAddresses["polygon"] = v
	}
	if v := os.Getenv("FLASH_ARB_CONTRACT_BASE"); v != "" {
		cfg.Executor.ContractAddresses["base"] = v
	}
	if v := os.Getenv("FLASH_ARB_CONTRACT_AVALANCHE"); v != "" {
		cfg.Executor.ContractAddresses["avalanche"] = v
	}
	if v := os.Getenv("FLASH_ARB_CONTRACT_SONIC"); v != "" {
		cfg.Executor.ContractAddresses["sonic"] = v
	}

	// Resolve ArbitrumFlashBot contract address from environment
	if v := os.Getenv("ARBITRUM_FLASH_BOT_ADDRESS"); v != "" {
		cfg.Executor.ArbitrumFlashBotAddress = v
	}

	// Resolve BaseFlashBot contract address from environment
	if v := os.Getenv("BASE_FLASH_BOT_ADDRESS"); v != "" {
		cfg.Executor.BaseFlashBotAddress = v
	}

	// Resolve AvalancheFlashBot contract address from environment
	if v := os.Getenv("AVALANCHE_FLASH_BOT_ADDRESS"); v != "" {
		cfg.Executor.AvalancheFlashBotAddress = v
	}

	// Resolve SonicFlashBot contract address from environment
	if v := os.Getenv("SONIC_FLASH_BOT_ADDRESS"); v != "" {
		cfg.Executor.SonicFlashBotAddress = v
	}
	// Register Sonic in ContractAddresses for execution loop worker
	if cfg.Executor.ContractAddresses["sonic"] == "" && cfg.Executor.SonicFlashBotAddress != "" {
		cfg.Executor.ContractAddresses["sonic"] = cfg.Executor.SonicFlashBotAddress
	}

	// TON-02 Resolve TonAPI key from environment
	if v := os.Getenv("TONAPI_KEY"); v != "" {
		cfg.Chains.TON.TonAPIKey = v
	}

}

// convertConfigToDecimal converts all float64 financial fields in config structs
// to their decimal.Decimal counterparts. Called once after config load to ensure
// all code paths use precise decimal arithmetic (no float for money).
func convertConfigToDecimal(cfg *Config) {
	cfg.Trading.ToDecimal()
	cfg.Risk.ToDecimal()
	cfg.Executor.ToDecimal()
	cfg.ExecutionLoop.ToDecimal()
	cfg.Liquidation.ToDecimal()
}

// validate validates the configuration
func validate(cfg *Config) error {
	var errs []string

	// Validate app config
	if cfg.App.Name == "" {
		errs = append(errs, "app.name is required")
	}

	validEnvs := map[string]bool{"production": true, "development": true}
	if !validEnvs[cfg.App.Environment] {
		errs = append(errs, "app.environment must be 'production' or 'development'")
	}

	// Validate at least one chain is enabled (skip in dry_run mode for testing)
	if cfg.Trading.Mode != TradingModeDryRun {
		hasEnabled := cfg.Chains.TON.Enabled || cfg.Chains.BSC.Enabled || cfg.Chains.Arbitrum.Enabled || cfg.Chains.Base.Enabled || cfg.Chains.Avalanche.Enabled || cfg.Chains.Solana.Enabled
		if !hasEnabled {
			for _, evmCfg := range cfg.Chains.EVM {
				if evmCfg.Enabled {
					hasEnabled = true
					break
				}
			}
		}
		if !hasEnabled {
			errs = append(errs, "at least one chain must be enabled for non-dry_run mode")
		}
	}

	// Validate TON config if enabled
	if cfg.Chains.TON.Enabled {
		if len(cfg.Chains.TON.Liteservers) == 0 {
			errs = append(errs, "chains.ton.liteservers is required when TON is enabled")
		}
		for i, ls := range cfg.Chains.TON.Liteservers {
			if ls.Host == "" {
				errs = append(errs, fmt.Sprintf("chains.ton.liteservers[%d].host is required", i))
			}
			if ls.PublicKey == "" {
				errs = append(errs, fmt.Sprintf("chains.ton.liteservers[%d].public_key is required", i))
			}
		}
	}

	// Validate EVM chains if enabled
	if cfg.Chains.BSC.Enabled {
		if cfg.Chains.BSC.RPC.Primary == "" {
			errs = append(errs, "chains.bsc.rpc.primary is required when BSC is enabled")
		}
		if cfg.Chains.BSC.ChainID == 0 {
			errs = append(errs, "chains.bsc.chain_id is required")
		}
	}

	if cfg.Chains.Arbitrum.Enabled {
		if cfg.Chains.Arbitrum.RPC.Primary == "" {
			errs = append(errs, "chains.arbitrum.rpc.primary is required when Arbitrum is enabled")
		}
		if cfg.Chains.Arbitrum.ChainID == 0 {
			errs = append(errs, "chains.arbitrum.chain_id is required")
		}
	}

	if cfg.Chains.Base.Enabled {
		if cfg.Chains.Base.RPC.Primary == "" {
			errs = append(errs, "chains.base.rpc.primary is required when Base is enabled")
		}
		if cfg.Chains.Base.ChainID == 0 {
			errs = append(errs, "chains.base.chain_id is required")
		}
	}

	if cfg.Chains.Avalanche.Enabled {
		if cfg.Chains.Avalanche.RPC.Primary == "" {
			errs = append(errs, "chains.avalanche.rpc.primary is required when Avalanche is enabled")
		}
		if cfg.Chains.Avalanche.ChainID == 0 {
			errs = append(errs, "chains.avalanche.chain_id is required")
		}
	}

	// Validate trading config
	validModes := map[string]bool{"auto": true, "alert": true, "dry_run": true}
	if !validModes[cfg.Trading.Mode] {
		errs = append(errs, "trading.mode must be 'auto', 'alert', or 'dry_run'")
	}

	if cfg.Trading.MinSpreadPct < 0 {
		errs = append(errs, "trading.min_spread_pct must be non-negative")
	}

	if cfg.Trading.MinLiquidityUSD < 0 {
		errs = append(errs, "trading.min_liquidity_usd must be non-negative")
	}

	// TON-12 Warn if TON contract addresses are testnet (kQ prefix) but mainnet liteservers are used
	if cfg.Chains.TON.Enabled {
		for key, addr := range cfg.Executor.ContractAddresses {
			if (key == "ton" || key == "ton_multihop") && len(addr) > 2 && addr[:2] == "kQ" {
				logger.Warn("TON contract address is TESTNET (kQ prefix) — will NOT work with mainnet liteservers!",
					logger.String("key", key),
					logger.String("address", addr),
				)
			}
		}
	}

	// TON-11 Hard cap on slippage to prevent catastrophic losses
	if cfg.Trading.MaxSlippagePct > 10.0 {
		logger.Warn("DANGEROUS: max_slippage_pct is above 10%, capping to 5%",
			logger.Float64("configured", cfg.Trading.MaxSlippagePct),
		)
		cfg.Trading.MaxSlippagePct = 5.0
	}

	if cfg.Trading.MaxSlippagePct < 0 || cfg.Trading.MaxSlippagePct > 100 {
		errs = append(errs, "trading.max_slippage_pct must be between 0 and 100")
	}

	if cfg.Trading.MaxPositionUSD <= 0 {
		errs = append(errs, "trading.max_position_usd must be positive")
	}

	// Validate risk config
	if cfg.Risk.MaxPositionPct <= 0 || cfg.Risk.MaxPositionPct > 100 {
		errs = append(errs, "risk.max_position_pct must be between 0 and 100")
	}

	if cfg.Risk.MaxDailyLossUSD < 0 {
		errs = append(errs, "risk.max_daily_loss_usd must be non-negative")
	}

	// Validate security config
	if cfg.Security.MinSafetyScore < 0 || cfg.Security.MinSafetyScore > 100 {
		errs = append(errs, "security.min_safety_score must be between 0 and 100")
	}

	// Validate API config
	if cfg.API.Port <= 0 || cfg.API.Port > 65535 {
		errs = append(errs, "api.port must be between 1 and 65535")
	}

	// Validate metrics config
	if cfg.Metrics.Enabled && (cfg.Metrics.Port <= 0 || cfg.Metrics.Port > 65535) {
		errs = append(errs, "metrics.port must be between 1 and 65535")
	}

	// Validate liquidation config
	if cfg.Liquidation.BSCEnabled || cfg.Liquidation.AvalancheEnabled || cfg.Liquidation.SonicEnabled {
		if cfg.Liquidation.GasSafetyMultiplier <= 0 {
			errs = append(errs, "liquidation.gas_safety_multiplier must be positive")
		}
		if cfg.Liquidation.SpeculativeHFThreshold > 1.5 {
			errs = append(errs, "liquidation.speculative_hf_threshold must be <= 1.5")
		}
		if cfg.Liquidation.HFWarmThreshold > 0 && cfg.Liquidation.HFColdThreshold > 0 &&
			cfg.Liquidation.HFWarmThreshold >= cfg.Liquidation.HFColdThreshold {
			errs = append(errs, "liquidation.hf_warm_threshold must be < hf_cold_threshold")
		}
		if cfg.Liquidation.BSCEnabled && cfg.Liquidation.BSCContractAddress == "" {
			errs = append(errs, "liquidation.bsc_contract_address required when bsc_enabled=true")
		}
		if cfg.Liquidation.SonicEnabled && cfg.Liquidation.SonicContractAddress == "" {
			errs = append(errs, "liquidation.sonic_contract_address required when sonic_enabled=true")
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%w: %s", ErrInvalidValue, strings.Join(errs, "; "))
	}

	return nil
}

// GetEnvOrDefault gets environment variable value or returns default
func GetEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// GetEnvRequired gets environment variable value or returns error
func GetEnvRequired(key string) (string, error) {
	value := os.Getenv(key)
	if value == "" {
		return "", fmt.Errorf("%w: environment variable %s is required", ErrMissingRequiredField, key)
	}
	return value, nil
}

// IsProduction returns true if running in production environment
func (c *Config) IsProduction() bool {
	return c.App.Environment == EnvProduction
}

// IsDevelopment returns true if running in development environment
func (c *Config) IsDevelopment() bool {
	return c.App.Environment == EnvDevelopment
}

// IsDryRun returns true if trading mode is dry_run
func (c *Config) IsDryRun() bool {
	return c.Trading.Mode == TradingModeDryRun
}

// IsAlertMode returns true if trading mode is alert
func (c *Config) IsAlertMode() bool {
	return c.Trading.Mode == TradingModeAlert
}

// IsAutoMode returns true if trading mode is auto
func (c *Config) IsAutoMode() bool {
	return c.Trading.Mode == TradingModeAuto
}

// GetEnabledChains returns list of enabled chain names
func (c *Config) GetEnabledChains() []string {
	var chains []string
	if c.Chains.TON.Enabled {
		chains = append(chains, "ton")
	}
	if c.Chains.BSC.Enabled {
		chains = append(chains, "bsc")
	}
	if c.Chains.Arbitrum.Enabled {
		chains = append(chains, "arbitrum")
	}
	if c.Chains.Base.Enabled {
		chains = append(chains, "base")
	}
	if c.Chains.Avalanche.Enabled {
		chains = append(chains, "avalanche")
	}
	if c.Chains.Solana.Enabled {
		chains = append(chains, "solana")
	}
	for name, cfg := range c.Chains.EVM {
		if cfg.Enabled {
			chains = append(chains, name)
		}
	}
	return chains
}

// GetEnabledEVMChains returns list of enabled EVM chain names (BSC, Arbitrum + dynamic).
func (c *Config) GetEnabledEVMChains() []string {
	var chains []string
	for name := range c.Chains.GetAllEVMChains() {
		chains = append(chains, name)
	}
	return chains
}

// GetRedisPassword returns Redis password from environment
func (c *Config) GetRedisPassword() string {
	if c.Storage.Redis.PasswordEnv == "" {
		return ""
	}
	return os.Getenv(c.Storage.Redis.PasswordEnv)
}

// GetClickHousePassword returns ClickHouse password from environment
func (c *Config) GetClickHousePassword() string {
	if c.Storage.ClickHouse.PasswordEnv == "" {
		return ""
	}
	return os.Getenv(c.Storage.ClickHouse.PasswordEnv)
}

// GetAPIKeys returns API keys for authentication
func (c *Config) GetAPIKeys() []string {
	return c.API.APIKeys
}

// GetTelegramBotToken returns Telegram bot token from environment
func (c *Config) GetTelegramBotToken() string {
	if c.Telegram.TokenEnv == "" {
		return ""
	}
	return os.Getenv(c.Telegram.TokenEnv)
}

// GetGoPlusAPIKey returns GoPlus API key from environment
func (c *Config) GetGoPlusAPIKey() string {
	if c.Security.GoPlusAPIKeyEnv == "" {
		return ""
	}
	return os.Getenv(c.Security.GoPlusAPIKeyEnv)
}

// GetEncryptionKey returns encryption key from environment
func (c *Config) GetEncryptionKey() string {
	if c.Encryption.KeyEnv == "" {
		return ""
	}
	return os.Getenv(c.Encryption.KeyEnv)
}

// GetKeystorePath returns the keystore path
func (c *Config) GetKeystorePath() string {
	if c.Wallet.KeystorePath == "" {
		return "./data/keystore"
	}
	return c.Wallet.KeystorePath
}

// GetMaxGasPriceGwei returns the maximum gas price in Gwei as float64
// Deprecated: Use GetMaxGasPriceGweiDecimal for precision-sensitive code
func (c *Config) GetMaxGasPriceGwei() float64 {
	if c.Trading.MaxGasPriceGwei <= 0 {
		return c.Risk.MaxGasPriceGwei
	}
	return c.Trading.MaxGasPriceGwei
}

// GetMaxGasPriceGweiDecimal returns the maximum gas price in Gwei as decimal.Decimal
// Avoid float64 precision loss for gas price comparisons
func (c *Config) GetMaxGasPriceGweiDecimal() decimal.Decimal {
	if c.Trading.MaxGasPriceGwei <= 0 {
		return decimal.NewFromFloat(c.Risk.MaxGasPriceGwei)
	}
	return decimal.NewFromFloat(c.Trading.MaxGasPriceGwei)
}

// jwtFallbackSecret is generated once at startup if no env var is configured.
// This avoids using a hardcoded secret that attackers could find in source code.
var (
	jwtFallbackSecret     string
	jwtFallbackSecretOnce sync.Once
)

// generateRandomSecret generates a cryptographically secure random hex string.
func generateRandomSecret(length int) string {
	b := make([]byte, length)
	if _, err := rand.Read(b); err != nil {
		// If crypto/rand fails, the system is in a bad state; still better than hardcoded
		return fmt.Sprintf("emergency-fallback-%d", b[0])
	}
	return hex.EncodeToString(b)
}

// GetJWTSecret returns JWT secret from environment
// Generate crypto/rand secret instead of hardcoded fallback
func (c *Config) GetJWTSecret() string {
	if c.API.JWTSecretEnv != "" {
		secret := os.Getenv(c.API.JWTSecretEnv)
		if secret != "" {
			return secret
		}
	}

	// Log warning in production when using fallback secret
	if c.App.Environment == EnvProduction {
		logger.Warn("JWT secret not configured via environment variable! Set API.jwt_secret_env and the corresponding env var for production use.")
	}

	// Generate a random secret once per process lifetime
	jwtFallbackSecretOnce.Do(func() {
		jwtFallbackSecret = generateRandomSecret(32) // 256-bit secret
		logger.Warn("Generated random JWT secret (sessions will not persist across restarts)")
	})

	return jwtFallbackSecret
}
