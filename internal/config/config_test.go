package config

import (
	"os"
	"sync"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GetEnvOrDefault / GetEnvRequired

func TestGetEnvOrDefault(t *testing.T) {
	t.Run("returns_default_when_env_not_set", func(t *testing.T) {
		result := GetEnvOrDefault("__NEUROARB_TEST_NONEXISTENT__", "fallback")
		assert.Equal(t, "fallback", result)
	})

	t.Run("returns_env_value_when_set", func(t *testing.T) {
		key := "__NEUROARB_TEST_ENV_OR_DEFAULT__"
		t.Setenv(key, "real_value")
		result := GetEnvOrDefault(key, "fallback")
		assert.Equal(t, "real_value", result)
	})

	t.Run("returns_default_for_empty_env", func(t *testing.T) {
		key := "__NEUROARB_TEST_EMPTY_ENV__"
		t.Setenv(key, "")
		result := GetEnvOrDefault(key, "fallback")
		assert.Equal(t, "fallback", result)
	})
}

func TestGetEnvRequired(t *testing.T) {
	t.Run("returns_error_when_not_set", func(t *testing.T) {
		_, err := GetEnvRequired("__NEUROARB_TEST_REQUIRED_MISSING__")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrMissingRequiredField)
	})

	t.Run("returns_value_when_set", func(t *testing.T) {
		key := "__NEUROARB_TEST_REQUIRED__"
		t.Setenv(key, "secret123")
		val, err := GetEnvRequired(key)
		require.NoError(t, err)
		assert.Equal(t, "secret123", val)
	})

	t.Run("returns_error_for_empty_env", func(t *testing.T) {
		key := "__NEUROARB_TEST_REQUIRED_EMPTY__"
		t.Setenv(key, "")
		_, err := GetEnvRequired(key)
		require.Error(t, err)
	})
}

// Config methods (IsProduction, IsDryRun, etc.)

func TestConfigEnvironmentMethods(t *testing.T) {
	t.Run("production", func(t *testing.T) {
		cfg := &Config{App: AppConfig{Environment: EnvProduction}}
		assert.True(t, cfg.IsProduction())
		assert.False(t, cfg.IsDevelopment())
	})

	t.Run("development", func(t *testing.T) {
		cfg := &Config{App: AppConfig{Environment: EnvDevelopment}}
		assert.False(t, cfg.IsProduction())
		assert.True(t, cfg.IsDevelopment())
	})
}

func TestConfigTradingModeMethods(t *testing.T) {
	t.Run("dry_run", func(t *testing.T) {
		cfg := &Config{Trading: TradingConfig{Mode: TradingModeDryRun}}
		assert.True(t, cfg.IsDryRun())
		assert.False(t, cfg.IsAlertMode())
		assert.False(t, cfg.IsAutoMode())
	})

	t.Run("alert", func(t *testing.T) {
		cfg := &Config{Trading: TradingConfig{Mode: TradingModeAlert}}
		assert.False(t, cfg.IsDryRun())
		assert.True(t, cfg.IsAlertMode())
		assert.False(t, cfg.IsAutoMode())
	})

	t.Run("auto", func(t *testing.T) {
		cfg := &Config{Trading: TradingConfig{Mode: TradingModeAuto}}
		assert.False(t, cfg.IsDryRun())
		assert.False(t, cfg.IsAlertMode())
		assert.True(t, cfg.IsAutoMode())
	})
}

// GetEnabledChains / GetEnabledEVMChains

func TestGetEnabledChains(t *testing.T) {
	cfg := &Config{
		Chains: ChainsConfig{
			TON:       TONConfig{Enabled: true},
			BSC:       BSCConfig{EVMChainConfig: EVMChainConfig{Enabled: true}},
			Arbitrum:  EVMChainConfig{Enabled: false},
			Base:      EVMChainConfig{Enabled: false},
			Avalanche: EVMChainConfig{Enabled: true},
		},
	}

	chains := cfg.GetEnabledChains()
	assert.Contains(t, chains, "ton")
	assert.Contains(t, chains, "bsc")
	assert.Contains(t, chains, "avalanche")
	assert.NotContains(t, chains, "arbitrum")
	assert.NotContains(t, chains, "base")
}

func TestGetEnabledEVMChains(t *testing.T) {
	cfg := &Config{
		Chains: ChainsConfig{
			BSC:       BSCConfig{EVMChainConfig: EVMChainConfig{Enabled: true}},
			Arbitrum:  EVMChainConfig{Enabled: true},
			Base:      EVMChainConfig{Enabled: false},
			Avalanche: EVMChainConfig{Enabled: true},
		},
	}

	evmChains := cfg.GetEnabledEVMChains()
	assert.Contains(t, evmChains, "bsc")
	assert.Contains(t, evmChains, "arbitrum")
	assert.Contains(t, evmChains, "avalanche")
	assert.NotContains(t, evmChains, "base")
}

// ChainsConfig methods

func TestChainsConfigGetAllEVMChains(t *testing.T) {
	chains := ChainsConfig{
		BSC:      BSCConfig{EVMChainConfig: EVMChainConfig{Enabled: true, ChainID: 56}},
		Sonic:    EVMChainConfig{Enabled: true, ChainID: 146},
		Arbitrum: EVMChainConfig{Enabled: false},
		EVM: map[string]EVMChainConfig{
			"polygon": {Enabled: true, ChainID: 137},
			"fantom":  {Enabled: false},
		},
	}

	all := chains.GetAllEVMChains()
	assert.Contains(t, all, "bsc")
	assert.Contains(t, all, "sonic")
	assert.Contains(t, all, "polygon")
	assert.NotContains(t, all, "arbitrum")
	assert.NotContains(t, all, "fantom")

	assert.Equal(t, int64(56), all["bsc"].ChainID)
	assert.Equal(t, int64(146), all["sonic"].ChainID)
	assert.Equal(t, int64(137), all["polygon"].ChainID)
}

func TestChainsConfigGetEVMChainConfig(t *testing.T) {
	chains := ChainsConfig{
		BSC:      BSCConfig{EVMChainConfig: EVMChainConfig{Enabled: true, ChainID: 56}},
		Arbitrum: EVMChainConfig{Enabled: true, ChainID: 42161},
		Base:     EVMChainConfig{Enabled: false},
		EVM: map[string]EVMChainConfig{
			"polygon": {Enabled: true, ChainID: 137},
		},
	}

	t.Run("bsc_found", func(t *testing.T) {
		cfg, ok := chains.GetEVMChainConfig("bsc")
		assert.True(t, ok)
		assert.Equal(t, int64(56), cfg.ChainID)
	})

	t.Run("arbitrum_found", func(t *testing.T) {
		cfg, ok := chains.GetEVMChainConfig("arbitrum")
		assert.True(t, ok)
		assert.Equal(t, int64(42161), cfg.ChainID)
	})

	t.Run("base_disabled", func(t *testing.T) {
		_, ok := chains.GetEVMChainConfig("base")
		assert.False(t, ok)
	})

	t.Run("polygon_from_dynamic_map", func(t *testing.T) {
		cfg, ok := chains.GetEVMChainConfig("polygon")
		assert.True(t, ok)
		assert.Equal(t, int64(137), cfg.ChainID)
	})

	t.Run("unknown_chain", func(t *testing.T) {
		_, ok := chains.GetEVMChainConfig("unknown")
		assert.False(t, ok)
	})
}

func TestIsEVMChainEnabled(t *testing.T) {
	chains := ChainsConfig{
		BSC:  BSCConfig{EVMChainConfig: EVMChainConfig{Enabled: true}},
		Base: EVMChainConfig{Enabled: false},
	}
	assert.True(t, chains.IsEVMChainEnabled("bsc"))
	assert.False(t, chains.IsEVMChainEnabled("base"))
	assert.False(t, chains.IsEVMChainEnabled("zksync"))
}

// TradingConfig.ToDecimal() and decimal accessors

func TestTradingConfigToDecimal(t *testing.T) {
	tc := TradingConfig{
		MinSpreadPct:      1.5,
		MinLiquidityUSD:   50000,
		MaxSlippagePct:    2.0,
		MinProfitUSD:      5.0,
		MaxGasCostUSD:     3.0,
		MaxPriceImpactPct: 1.0,
		MaxPositionUSD:    500,
		MaxGasPriceGwei:   100,
	}

	tc.ToDecimal()

	assert.True(t, tc.MinSpreadPctDec.Equal(decimal.NewFromFloat(1.5)))
	assert.True(t, tc.MinLiquidityDec.Equal(decimal.NewFromFloat(50000)))
	assert.True(t, tc.MaxSlippageDec.Equal(decimal.NewFromFloat(2.0)))
	assert.True(t, tc.MinProfitDec.Equal(decimal.NewFromFloat(5.0)))
	assert.True(t, tc.MaxGasCostDec.Equal(decimal.NewFromFloat(3.0)))
	assert.True(t, tc.MaxPriceImpactDec.Equal(decimal.NewFromFloat(1.0)))
	assert.True(t, tc.MaxPositionDec.Equal(decimal.NewFromFloat(500)))
	assert.True(t, tc.MaxGasPriceGweiDec.Equal(decimal.NewFromFloat(100)))
}

func TestTradingConfigDecimalAccessors(t *testing.T) {
	tc := TradingConfig{
		MinSpreadPct:      1.5,
		MinLiquidityUSD:   50000,
		MinProfitUSD:      5.0,
		MaxGasCostUSD:     3.0,
		MaxPositionUSD:    500,
		MaxSlippagePct:    2.0,
		MaxPriceImpactPct: 1.0,
		MaxGasPriceGwei:   100,
	}

	assert.True(t, tc.MinSpreadPctDecimal().Equal(decimal.NewFromFloat(1.5)))
	assert.True(t, tc.MinLiquidityUSDDecimal().Equal(decimal.NewFromFloat(50000)))
	assert.True(t, tc.MinProfitUSDDecimal().Equal(decimal.NewFromFloat(5.0)))
	assert.True(t, tc.MaxGasCostUSDDecimal().Equal(decimal.NewFromFloat(3.0)))
	assert.True(t, tc.MaxPositionUSDDecimal().Equal(decimal.NewFromFloat(500)))
	assert.True(t, tc.MaxSlippagePctDecimal().Equal(decimal.NewFromFloat(2.0)))
	assert.True(t, tc.MaxPriceImpactPctDecimal().Equal(decimal.NewFromFloat(1.0)))
	assert.True(t, tc.MaxGasPriceGweiDecimal().Equal(decimal.NewFromFloat(100)))
}

// RiskConfig.ToDecimal()

func TestRiskConfigToDecimal(t *testing.T) {
	rc := RiskConfig{
		MaxPositionPct:    10,
		MaxDailyVolumeUSD: 10000,
		MaxDailyLossUSD:   100,
		MaxDailyLossPct:   5,
		MaxTotalLossUSD:   500,
		MaxGasPriceGwei:   100,
		MinLiquidityRatio: 0.01,
	}

	rc.ToDecimal()

	assert.True(t, rc.MaxPositionPctDec.Equal(decimal.NewFromFloat(10)))
	assert.True(t, rc.MaxDailyVolumeUSDDec.Equal(decimal.NewFromFloat(10000)))
	assert.True(t, rc.MaxDailyLossUSDDec.Equal(decimal.NewFromFloat(100)))
	assert.True(t, rc.MaxDailyLossPctDec.Equal(decimal.NewFromFloat(5)))
	assert.True(t, rc.MaxTotalLossUSDDec.Equal(decimal.NewFromFloat(500)))
	assert.True(t, rc.MaxGasPriceGweiDec.Equal(decimal.NewFromFloat(100)))
	assert.True(t, rc.MinLiquidityRatioDec.Equal(decimal.NewFromFloat(0.01)))
}

// ExecutorConfig.ToDecimal() and GetMaxGasPriceForChain

func TestExecutorConfigToDecimal(t *testing.T) {
	ec := ExecutorConfig{
		GasPriceMultiplier:        1.1,
		MaxSlippage:               2.0,
		MinProfitAfterGasUSD:      0.01,
		MinProfitAfterGasSonicUSD: 0.001,
		MaxFlashAmountUSD:         500000,
		MinPoolLiquidityUSD:       10000,
	}

	ec.ToDecimal()

	assert.True(t, ec.GasPriceMultiplierDec.Equal(decimal.NewFromFloat(1.1)))
	assert.True(t, ec.MaxSlippageDec.Equal(decimal.NewFromFloat(2.0)))
	assert.True(t, ec.MinProfitAfterGasDec.Equal(decimal.NewFromFloat(0.01)))
	assert.True(t, ec.MinProfitAfterGasSonicDec.Equal(decimal.NewFromFloat(0.001)))
	assert.True(t, ec.MaxFlashAmountDec.Equal(decimal.NewFromFloat(500000)))
	assert.True(t, ec.MinPoolLiquidityDec.Equal(decimal.NewFromFloat(10000)))
}

func TestGetMaxGasPriceForChain(t *testing.T) {
	ec := ExecutorConfig{
		MaxGasPrice:          100_000_000_000, // 100 gwei global
		MaxGasPriceArbitrum:  500_000_000,     // 0.5 gwei
		MaxGasPriceBSC:       3_000_000_000,   // 3 gwei
		MaxGasPriceSonic:     150_000_000_000, // 150 gwei
		MaxGasPriceBase:      50_000_000,      // 0.05 gwei
		MaxGasPriceAvalanche: 30_000_000_000,  // 30 gwei
	}

	t.Run("arbitrum_uses_specific", func(t *testing.T) {
		assert.Equal(t, uint64(500_000_000), ec.GetMaxGasPriceForChain("arbitrum"))
	})

	t.Run("bsc_uses_specific", func(t *testing.T) {
		assert.Equal(t, uint64(3_000_000_000), ec.GetMaxGasPriceForChain("bsc"))
	})

	t.Run("sonic_uses_specific", func(t *testing.T) {
		assert.Equal(t, uint64(150_000_000_000), ec.GetMaxGasPriceForChain("sonic"))
	})

	t.Run("base_uses_specific", func(t *testing.T) {
		assert.Equal(t, uint64(50_000_000), ec.GetMaxGasPriceForChain("base"))
	})

	t.Run("avalanche_uses_specific", func(t *testing.T) {
		assert.Equal(t, uint64(30_000_000_000), ec.GetMaxGasPriceForChain("avalanche"))
	})

	t.Run("unknown_uses_global", func(t *testing.T) {
		assert.Equal(t, uint64(100_000_000_000), ec.GetMaxGasPriceForChain("polygon"))
	})

	// Test defaults when specific values are zero
	ecDefaults := ExecutorConfig{}

	t.Run("arbitrum_default_1gwei", func(t *testing.T) {
		assert.Equal(t, uint64(1_000_000_000), ecDefaults.GetMaxGasPriceForChain("arbitrum"))
	})

	t.Run("base_default_0.1gwei", func(t *testing.T) {
		// Base does NOT fall back to global, uses its own default
		assert.Equal(t, uint64(100_000_000), ecDefaults.GetMaxGasPriceForChain("base"))
	})

	t.Run("avalanche_default_50gwei", func(t *testing.T) {
		assert.Equal(t, uint64(50_000_000_000), ecDefaults.GetMaxGasPriceForChain("avalanche"))
	})

	t.Run("bsc_default_5gwei", func(t *testing.T) {
		assert.Equal(t, uint64(5_000_000_000), ecDefaults.GetMaxGasPriceForChain("bsc"))
	})

	t.Run("sonic_default_200gwei", func(t *testing.T) {
		assert.Equal(t, uint64(200_000_000_000), ecDefaults.GetMaxGasPriceForChain("sonic"))
	})

	t.Run("unknown_default_100gwei", func(t *testing.T) {
		assert.Equal(t, uint64(100_000_000_000), ecDefaults.GetMaxGasPriceForChain("linea"))
	})
}

// ExecutionLoopConfig.ToDecimal()

func TestExecutionLoopConfigToDecimal(t *testing.T) {
	el := ExecutionLoopConfig{
		MinProfitUSD:       2.0,
		MaxDailyGasLossUSD: 50.0,
		MaxFlashAmountUSD:  500000,
		MinFlashAmountUSD:  1000,
	}

	el.ToDecimal()

	assert.True(t, el.MinProfitDec.Equal(decimal.NewFromFloat(2.0)))
	assert.True(t, el.MaxDailyGasLossDec.Equal(decimal.NewFromFloat(50.0)))
	assert.True(t, el.MaxFlashAmountDec.Equal(decimal.NewFromFloat(500000)))
	assert.True(t, el.MinFlashAmountDec.Equal(decimal.NewFromFloat(1000)))
}

// LiquidationConfig.ToDecimal()

func TestLiquidationConfigToDecimal(t *testing.T) {
	lc := LiquidationConfig{
		BSCMinProfitUSD:       1.0,
		AvalancheMinProfitUSD: 2.0,
		SonicMinProfitUSD:     0.5,
		BSCMaxRepayUSD:        10000,
		AvalancheMaxRepayUSD:  5000,
		SonicMaxRepayUSD:      3000,
		BSCMaxGasGwei:         5,
		AvalancheMaxGasGwei:   50,
		SonicMaxGasGwei:       200,
		HFColdThreshold:       1.20,
		HFWarmThreshold:       1.05,
		GasSafetyMultiplier:   2.0,
	}

	lc.ToDecimal()

	assert.True(t, lc.BSCMinProfitDec.Equal(decimal.NewFromFloat(1.0)))
	assert.True(t, lc.AvalancheMinProfitDec.Equal(decimal.NewFromFloat(2.0)))
	assert.True(t, lc.SonicMinProfitDec.Equal(decimal.NewFromFloat(0.5)))
	assert.True(t, lc.BSCMaxRepayDec.Equal(decimal.NewFromFloat(10000)))
	assert.True(t, lc.HFColdDec.Equal(decimal.NewFromFloat(1.20)))
	assert.True(t, lc.HFWarmDec.Equal(decimal.NewFromFloat(1.05)))
	assert.True(t, lc.GasSafetyDec.Equal(decimal.NewFromFloat(2.0)))
	// SpeculativeHFThreshold defaults to 1.003 when not set
	assert.True(t, lc.SpeculativeHFDec.Equal(decimal.NewFromFloat(1.003)))
}

func TestLiquidationConfigSpeculativeDefault(t *testing.T) {
	lc := LiquidationConfig{SpeculativeHFThreshold: 1.01}
	lc.ToDecimal()
	assert.True(t, lc.SpeculativeHFDec.Equal(decimal.NewFromFloat(1.01)))
}

// Config env-based getters

func TestConfigGetRedisPassword(t *testing.T) {
	t.Run("empty_env_key_returns_empty", func(t *testing.T) {
		cfg := &Config{}
		assert.Equal(t, "", cfg.GetRedisPassword())
	})

	t.Run("reads_from_env", func(t *testing.T) {
		t.Setenv("REDIS_PASS_TEST", "s3cret")
		cfg := &Config{Storage: StorageConfig{Redis: RedisConfig{PasswordEnv: "REDIS_PASS_TEST"}}}
		assert.Equal(t, "s3cret", cfg.GetRedisPassword())
	})
}

func TestConfigGetClickHousePassword(t *testing.T) {
	cfg := &Config{}
	assert.Equal(t, "", cfg.GetClickHousePassword())

	t.Setenv("CH_PASS_TEST", "clickpass")
	cfg2 := &Config{Storage: StorageConfig{ClickHouse: ClickHouseConfig{PasswordEnv: "CH_PASS_TEST"}}}
	assert.Equal(t, "clickpass", cfg2.GetClickHousePassword())
}

func TestConfigGetTelegramBotToken(t *testing.T) {
	cfg := &Config{}
	assert.Equal(t, "", cfg.GetTelegramBotToken())

	t.Setenv("TG_TOKEN_TEST", "bot123:abc")
	cfg2 := &Config{Telegram: TelegramConfig{TokenEnv: "TG_TOKEN_TEST"}}
	assert.Equal(t, "bot123:abc", cfg2.GetTelegramBotToken())
}

func TestConfigGetGoPlusAPIKey(t *testing.T) {
	cfg := &Config{}
	assert.Equal(t, "", cfg.GetGoPlusAPIKey())
}

func TestConfigGetEncryptionKey(t *testing.T) {
	cfg := &Config{}
	assert.Equal(t, "", cfg.GetEncryptionKey())
}

func TestConfigGetKeystorePath(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		cfg := &Config{}
		assert.Equal(t, "./data/keystore", cfg.GetKeystorePath())
	})

	t.Run("custom", func(t *testing.T) {
		cfg := &Config{Wallet: WalletManagerConfig{KeystorePath: "/opt/keys"}}
		assert.Equal(t, "/opt/keys", cfg.GetKeystorePath())
	})
}

func TestConfigGetMaxGasPriceGwei(t *testing.T) {
	t.Run("from_trading_config", func(t *testing.T) {
		cfg := &Config{Trading: TradingConfig{MaxGasPriceGwei: 200}}
		assert.Equal(t, 200.0, cfg.GetMaxGasPriceGwei())
	})

	t.Run("falls_back_to_risk_config", func(t *testing.T) {
		cfg := &Config{Risk: RiskConfig{MaxGasPriceGwei: 100}}
		assert.Equal(t, 100.0, cfg.GetMaxGasPriceGwei())
	})
}

func TestConfigGetMaxGasPriceGweiDecimal(t *testing.T) {
	cfg := &Config{Trading: TradingConfig{MaxGasPriceGwei: 300}}
	result := cfg.GetMaxGasPriceGweiDecimal()
	assert.True(t, result.Equal(decimal.NewFromFloat(300)))
}

func TestConfigGetAPIKeys(t *testing.T) {
	keys := []string{"key1", "key2"}
	cfg := &Config{API: APIConfig{APIKeys: keys}}
	assert.Equal(t, keys, cfg.GetAPIKeys())
}

// Get / MustGet / GetOrError (global config)

func TestGetReturnsNilWhenNotLoaded(t *testing.T) {
	// Save and restore global state
	configMu.Lock()
	saved := globalConfig
	globalConfig = nil
	configMu.Unlock()
	defer func() {
		configMu.Lock()
		globalConfig = saved
		configMu.Unlock()
	}()

	assert.Nil(t, Get())
}

func TestGetOrErrorReturnsError(t *testing.T) {
	configMu.Lock()
	saved := globalConfig
	globalConfig = nil
	configMu.Unlock()
	defer func() {
		configMu.Lock()
		globalConfig = saved
		configMu.Unlock()
	}()

	_, err := GetOrError()
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrConfigNotLoaded)
}

func TestMustGetPanicsWhenNil(t *testing.T) {
	configMu.Lock()
	saved := globalConfig
	globalConfig = nil
	configMu.Unlock()
	defer func() {
		configMu.Lock()
		globalConfig = saved
		configMu.Unlock()
	}()

	assert.Panics(t, func() { MustGet() })
}

// generateRandomSecret

func TestGenerateRandomSecret(t *testing.T) {
	secret1 := generateRandomSecret(32)
	secret2 := generateRandomSecret(32)

	assert.Len(t, secret1, 64) // hex encoding doubles length
	assert.Len(t, secret2, 64)
	assert.NotEqual(t, secret1, secret2) // cryptographically random
}

// resolveEnvVars

func TestResolveEnvVars(t *testing.T) {
	t.Setenv("FLASH_ARB_CONTRACT_BSC", "0xBSC123")
	t.Setenv("FLASH_ARB_CONTRACT_SONIC", "0xSONIC456")
	t.Setenv("SONIC_FLASH_BOT_ADDRESS", "0xSONICBOT")
	t.Setenv("TONAPI_KEY", "tonkey123")

	cfg := &Config{}
	resolveEnvVars(cfg)

	assert.Equal(t, "0xBSC123", cfg.Executor.ContractAddresses["bsc"])
	assert.Equal(t, "0xSONIC456", cfg.Executor.ContractAddresses["sonic"])
	assert.Equal(t, "0xSONICBOT", cfg.Executor.SonicFlashBotAddress)
	assert.Equal(t, "tonkey123", cfg.Chains.TON.TonAPIKey)
}

func TestResolveEnvVarsSonicFallback(t *testing.T) {
	// When FLASH_ARB_CONTRACT_SONIC is not set but SonicFlashBotAddress is,
	// sonic should be registered in ContractAddresses
	cfg := &Config{
		Executor: ExecutorConfig{
			SonicFlashBotAddress: "0xAlreadySet",
		},
	}
	resolveEnvVars(cfg)
	assert.Equal(t, "0xAlreadySet", cfg.Executor.ContractAddresses["sonic"])
}

// Constants

func TestConstants(t *testing.T) {
	assert.Equal(t, "auto", TradingModeAuto)
	assert.Equal(t, "alert", TradingModeAlert)
	assert.Equal(t, "dry_run", TradingModeDryRun)
	assert.Equal(t, "production", EnvProduction)
	assert.Equal(t, "development", EnvDevelopment)
	assert.Equal(t, "direct", ExecutorModeDirect)
	assert.Equal(t, "contract", ExecutorModeContract)
	assert.Equal(t, "onchain", ExecutorModeOnchain)
}

// Load with temp config file

func TestLoadWithMinimalConfig(t *testing.T) {
	// Write a minimal valid config file
	tmpDir := t.TempDir()
	configFile := tmpDir + "/config.yaml"

	content := `
app:
  name: neuroarb
  environment: development
trading:
  mode: dry_run
  min_spread_pct: 1.0
  min_liquidity_usd: 50000
  max_slippage_pct: 2.0
  min_profit_usd: 5.0
  max_gas_cost_usd: 5.0
  max_position_usd: 500
  max_price_impact_pct: 2.0
  max_gas_price_gwei: 100
risk:
  max_position_pct: 10
  max_daily_loss_usd: 100
  max_gas_price_gwei: 100
  min_liquidity_ratio: 0.01
security:
  min_safety_score: 50
  max_tax_threshold: 10.0
api:
  port: 8080
metrics:
  enabled: true
  port: 9090
`
	require.NoError(t, os.WriteFile(configFile, []byte(content), 0644))

	cfg, err := Load(configFile)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "neuroarb", cfg.App.Name)
	assert.Equal(t, "development", cfg.App.Environment)
	assert.Equal(t, "dry_run", cfg.Trading.Mode)
	assert.Equal(t, 500.0, cfg.Trading.MaxPositionUSD)

	// Verify ToDecimal was called
	assert.True(t, cfg.Trading.MaxPositionDec.Equal(decimal.NewFromFloat(500)))
}

func TestLoadInvalidConfigFile(t *testing.T) {
	tmpDir := t.TempDir()
	configFile := tmpDir + "/bad_config.yaml"

	// Write invalid YAML
	require.NoError(t, os.WriteFile(configFile, []byte("{{{{invalid"), 0644))

	_, err := Load(configFile)
	require.Error(t, err)
}

// Validate (via Load)

func TestValidateSlippageCap(t *testing.T) {
	// Slippage > 10% should be capped to 5%
	tmpDir := t.TempDir()
	configFile := tmpDir + "/config.yaml"

	content := `
app:
  name: neuroarb
  environment: development
trading:
  mode: dry_run
  max_slippage_pct: 15.0
  max_position_usd: 500
  max_gas_price_gwei: 100
risk:
  max_position_pct: 10
  max_daily_loss_usd: 100
  max_gas_price_gwei: 100
  min_liquidity_ratio: 0.01
security:
  min_safety_score: 50
api:
  port: 8080
`
	require.NoError(t, os.WriteFile(configFile, []byte(content), 0644))

	cfg, err := Load(configFile)
	require.NoError(t, err)
	// Slippage should have been capped to 5%
	assert.Equal(t, 5.0, cfg.Trading.MaxSlippagePct)
}

func TestValidateInvalidTradingMode(t *testing.T) {
	tmpDir := t.TempDir()
	configFile := tmpDir + "/config.yaml"

	content := `
app:
  name: neuroarb
  environment: development
trading:
  mode: invalid_mode
  max_position_usd: 500
  max_gas_price_gwei: 100
risk:
  max_position_pct: 10
  max_daily_loss_usd: 100
  max_gas_price_gwei: 100
  min_liquidity_ratio: 0.01
security:
  min_safety_score: 50
api:
  port: 8080
`
	require.NoError(t, os.WriteFile(configFile, []byte(content), 0644))

	_, err := Load(configFile)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trading.mode")
}

// Concurrent access

func TestConcurrentConfigAccess(t *testing.T) {
	// Save and restore global state
	configMu.Lock()
	saved := globalConfig
	configMu.Unlock()
	defer func() {
		configMu.Lock()
		globalConfig = saved
		configMu.Unlock()
	}()

	cfg := &Config{App: AppConfig{Name: "test", Environment: "development"}}
	configMu.Lock()
	globalConfig = cfg
	configMu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := Get()
			assert.NotNil(t, got)
			assert.Equal(t, "test", got.App.Name)
		}()
	}
	wg.Wait()
}

// Benchmarks

func BenchmarkTradingConfigToDecimal(b *testing.B) {
	tc := TradingConfig{
		MinSpreadPct:      1.5,
		MinLiquidityUSD:   50000,
		MaxSlippagePct:    2.0,
		MinProfitUSD:      5.0,
		MaxGasCostUSD:     3.0,
		MaxPriceImpactPct: 1.0,
		MaxPositionUSD:    500,
		MaxGasPriceGwei:   100,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tc.ToDecimal()
	}
}

func BenchmarkGetMaxGasPriceForChain(b *testing.B) {
	ec := ExecutorConfig{
		MaxGasPrice:      100_000_000_000,
		MaxGasPriceBSC:   5_000_000_000,
		MaxGasPriceSonic: 200_000_000_000,
	}

	chains := []string{"bsc", "sonic", "arbitrum", "base", "avalanche", "polygon"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ec.GetMaxGasPriceForChain(chains[i%len(chains)])
	}
}

func BenchmarkGetEnabledChains(b *testing.B) {
	cfg := &Config{
		Chains: ChainsConfig{
			TON:       TONConfig{Enabled: true},
			BSC:       BSCConfig{EVMChainConfig: EVMChainConfig{Enabled: true}},
			Arbitrum:  EVMChainConfig{Enabled: true},
			Avalanche: EVMChainConfig{Enabled: true},
			Sonic:     EVMChainConfig{Enabled: true},
		},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cfg.GetEnabledChains()
	}
}

func BenchmarkConcurrentGet(b *testing.B) {
	configMu.Lock()
	saved := globalConfig
	globalConfig = &Config{App: AppConfig{Name: "bench"}}
	configMu.Unlock()
	defer func() {
		configMu.Lock()
		globalConfig = saved
		configMu.Unlock()
	}()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = Get()
		}
	})
}
