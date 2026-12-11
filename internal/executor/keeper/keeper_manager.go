package keeper

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/pkg/logger"
)

// KeeperStats holds aggregated stats for the API / dashboard.
type KeeperStats struct {
	TotalCalls   uint64      `json:"total_calls"`
	TotalFailed  uint64      `json:"total_failed"`
	TotalProfitD float64     `json:"total_profit_usd"`
	BeefyBSC     ModuleStats `json:"beefy_bsc,omitempty"`
	BeefyAvax    ModuleStats `json:"beefy_avax,omitempty"`
	YieldYak     ModuleStats `json:"yield_yak,omitempty"`
}

type ModuleStats struct {
	Calls  uint64  `json:"calls"`
	Failed uint64  `json:"failed"`
	Profit float64 `json:"profit_usd"`
}

// KeeperConfig is the top-level keeper configuration (maps to config.yaml).
type KeeperConfig struct {
	Enabled            bool    `yaml:"enabled"`
	MinProfitUSD       float64 `yaml:"min_profit_usd"`
	ScanIntervalSec    int     `yaml:"scan_interval_seconds"`
	MaxConcurrentCalls int     `yaml:"max_concurrent_calls"`

	Beefy struct {
		BSC struct {
			Enabled   bool    `yaml:"enabled"`
			MinTVLUSD float64 `yaml:"min_tvl_usd"`
		} `yaml:"bsc"`
		Avalanche struct {
			Enabled   bool    `yaml:"enabled"`
			MinTVLUSD float64 `yaml:"min_tvl_usd"`
		} `yaml:"avalanche"`
	} `yaml:"beefy"`

	YieldYak struct {
		Avalanche struct {
			Enabled      bool    `yaml:"enabled"`
			MinRewardUSD float64 `yaml:"min_reward_usd"`
		} `yaml:"avalanche"`
	} `yaml:"yield_yak"`
}

// KeeperManager orchestrates all keeper modules.
type KeeperManager struct {
	config    KeeperConfig
	priceFeed *PriceFeed

	beefyBSC  *BeefyKeeper
	beefyAvax *BeefyKeeper
	yieldYak  *YieldYakKeeper

	totalProfit atomic.Int64
	totalCalls  atomic.Uint64
}

// NewKeeperManager creates a new keeper manager.
// Pass nil for clients not available.
func NewKeeperManager(
	cfg KeeperConfig,
	bscClient *evm.EVMClient,
	avaxClient *evm.EVMClient,
) *KeeperManager {
	pf := NewPriceFeed()
	km := &KeeperManager{
		config:    cfg,
		priceFeed: pf,
	}

	maxW := cfg.MaxConcurrentCalls
	if maxW <= 0 {
		maxW = 20
	}
	minProfit := decimal.NewFromFloat(cfg.MinProfitUSD)
	if minProfit.IsZero() {
		minProfit = decimal.NewFromFloat(0.10)
	}

	// Beefy BSC
	if cfg.Beefy.BSC.Enabled && bscClient != nil {
		km.beefyBSC = NewBeefyKeeper(BeefyKeeperConfig{
			Chain:       "bsc",
			BeefyChain:  "bsc",
			NativeToken: "BNB",
			Client:      bscClient,
			PriceFeed:   pf,
			MinProfitD:  minProfit,
			MinTVL:      decimal.NewFromFloat(cfg.Beefy.BSC.MinTVLUSD),
			MaxWorkers:  maxW,
		})
	}

	// Beefy Avalanche
	if cfg.Beefy.Avalanche.Enabled && avaxClient != nil {
		km.beefyAvax = NewBeefyKeeper(BeefyKeeperConfig{
			Chain:       "avalanche",
			BeefyChain:  "avax",
			NativeToken: "AVAX",
			Client:      avaxClient,
			PriceFeed:   pf,
			MinProfitD:  minProfit,
			MinTVL:      decimal.NewFromFloat(cfg.Beefy.Avalanche.MinTVLUSD),
			MaxWorkers:  maxW,
		})
	}

	// Yield Yak Avalanche
	if cfg.YieldYak.Avalanche.Enabled && avaxClient != nil {
		yakMinProfit := decimal.NewFromFloat(cfg.YieldYak.Avalanche.MinRewardUSD)
		if yakMinProfit.IsZero() {
			yakMinProfit = decimal.NewFromFloat(0.05)
		}
		km.yieldYak = NewYieldYakKeeper(YieldYakKeeperConfig{
			Client:     avaxClient,
			PriceFeed:  pf,
			MinProfitD: yakMinProfit,
			MaxWorkers: maxW,
		})
	}

	return km
}

// Start launches all keeper loops. Blocks until ctx is cancelled.
func (km *KeeperManager) Start(ctx context.Context) {
	if !km.config.Enabled {
		logger.Info("[KEEPER] disabled in config, not starting")
		return
	}

	logger.Info("[KEEPER] starting keeper manager",
		logger.Bool("beefy_bsc", km.beefyBSC != nil),
		logger.Bool("beefy_avax", km.beefyAvax != nil),
		logger.Bool("yield_yak", km.yieldYak != nil),
	)

	// Start price feed in background
	go km.priceFeed.StartLoop(ctx, 60*time.Second)

	// Wait for first price fetch
	time.Sleep(2 * time.Second)

	// Load vault/strategy lists
	if km.beefyBSC != nil {
		if err := km.beefyBSC.RefreshVaults(ctx); err != nil {
			logger.Error("[KEEPER] beefy BSC vault load failed", logger.Err(err))
		}
	}
	if km.beefyAvax != nil {
		if err := km.beefyAvax.RefreshVaults(ctx); err != nil {
			logger.Error("[KEEPER] beefy AVAX vault load failed", logger.Err(err))
		}
	}
	if km.yieldYak != nil {
		if err := km.yieldYak.RefreshStrategies(ctx); err != nil {
			logger.Error("[KEEPER] yield yak strategy load failed", logger.Err(err))
		}
	}

	scanInterval := time.Duration(km.config.ScanIntervalSec) * time.Second
	if scanInterval <= 0 {
		scanInterval = 15 * time.Minute
	}
	refreshInterval := 6 * time.Hour

	scanTicker := time.NewTicker(scanInterval)
	refreshTicker := time.NewTicker(refreshInterval)
	defer scanTicker.Stop()
	defer refreshTicker.Stop()

	// First scan immediately
	km.runScanCycle(ctx)

	for {
		select {
		case <-ctx.Done():
			logger.Info("[KEEPER] shutting down")
			return

		case <-scanTicker.C:
			km.runScanCycle(ctx)

		case <-refreshTicker.C:
			km.runRefresh(ctx)
		}
	}
}

func (km *KeeperManager) runScanCycle(ctx context.Context) {
	start := time.Now()
	logger.Info("[KEEPER] scan cycle starting")

	if km.beefyBSC != nil {
		km.beefyBSC.ScanAndHarvest(ctx)
	}
	if km.beefyAvax != nil {
		km.beefyAvax.ScanAndHarvest(ctx)
	}
	if km.yieldYak != nil {
		km.yieldYak.ScanAndReinvest(ctx)
	}

	logger.Info("[KEEPER] scan cycle complete",
		logger.Int64("elapsed_ms", time.Since(start).Milliseconds()),
	)
}

func (km *KeeperManager) runRefresh(ctx context.Context) {
	logger.Info("[KEEPER] refreshing vault/strategy lists")
	if km.beefyBSC != nil {
		if err := km.beefyBSC.RefreshVaults(ctx); err != nil {
			logger.Warn("[KEEPER] beefy BSC refresh failed", logger.Err(err))
		}
	}
	if km.beefyAvax != nil {
		if err := km.beefyAvax.RefreshVaults(ctx); err != nil {
			logger.Warn("[KEEPER] beefy AVAX refresh failed", logger.Err(err))
		}
	}
	if km.yieldYak != nil {
		if err := km.yieldYak.RefreshStrategies(ctx); err != nil {
			logger.Warn("[KEEPER] yield yak refresh failed", logger.Err(err))
		}
	}
}

// Stats returns aggregated keeper stats.
func (km *KeeperManager) Stats() KeeperStats {
	s := KeeperStats{}

	if km.beefyBSC != nil {
		c, f, p := km.beefyBSC.Stats()
		s.BeefyBSC = ModuleStats{Calls: c, Failed: f, Profit: float64(p) / 1_000_000}
		s.TotalCalls += c
		s.TotalFailed += f
		s.TotalProfitD += s.BeefyBSC.Profit
	}
	if km.beefyAvax != nil {
		c, f, p := km.beefyAvax.Stats()
		s.BeefyAvax = ModuleStats{Calls: c, Failed: f, Profit: float64(p) / 1_000_000}
		s.TotalCalls += c
		s.TotalFailed += f
		s.TotalProfitD += s.BeefyAvax.Profit
	}
	if km.yieldYak != nil {
		c, f, p := km.yieldYak.Stats()
		s.YieldYak = ModuleStats{Calls: c, Failed: f, Profit: float64(p) / 1_000_000}
		s.TotalCalls += c
		s.TotalFailed += f
		s.TotalProfitD += s.YieldYak.Profit
	}

	return s
}
