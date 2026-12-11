package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/config"
	"neuroarb/pkg/logger"
)

// LIQUIDATION MODULE — Main Orchestrator
//
// LiquidationMonitor coordinates:
// - Protocol monitors (Venus/BSC, Aave V3/Avalanche, Benqi/Avalanche)
// - Tier-based borrower scanning (COLD/WARM/HOT)
// - Opportunity evaluation and execution pipeline
// - Circuit breaker and statistics
//
// Runs PARALLEL to arbitrage — does not interfere with existing executors.

// liqOppKey is a deduplication key for borrower+protocol pairs.
type liqOppKey struct {
	borrower common.Address
	protocol LendingProtocol
}

// LiquidationMonitor is the main orchestrator for lending protocol liquidations.
type LiquidationMonitor struct {
	executor *Executor
	config   *config.Config
	liqCfg   config.LiquidationConfig

	// Dedicated RPC clients for liquidation (avoids IPC contention with arb Multicall3)
	bscLiqClient   *evm.EVMClient // nil = use exec.evmClients["bsc"]
	avaxLiqClient  *evm.EVMClient // nil = use exec.evmClients["avalanche"]
	sonicLiqClient *evm.EVMClient // nil = use exec.evmClients["sonic"]

	// Protocol monitors
	venusMonitor           *CompoundForkMonitor // BSC — Venus
	bscAaveMonitor         *AaveV3Monitor       // BSC — Aave V3 fork (0xcB0620b) — dormant
	bscAaveOfficialMonitor *AaveV3Monitor       // BSC — Aave V3 Official (0x6807dc9) — active
	aaveMonitor            *AaveV3Monitor       // Avalanche — Aave V3
	benqiMonitor           *CompoundForkMonitor // Avalanche — Benqi
	bankerJoeMonitor       *CompoundForkMonitor // Avalanche — Banker Joe (winding down)
	sonicAaveMonitor       *AaveV3Monitor       // Sonic — Aave V3
	// TODO: siloV2Monitor — implement SiloV2Monitor type when Silo V2 integration is ready.
	// For now, ProtocolSiloV2Sonic is defined but no monitor is instantiated.

	// Pyth Hermes client for off-chain early price detection (Sonic)
	pythClient *PythHermesClient

	// Borrower tracking (per-protocol)
	bscBorrowers   *BorrowerMap
	avaxBorrowers  *BorrowerMap
	sonicBorrowers *BorrowerMap

	// Opportunity channel (evaluation → execution)
	oppChan chan *LiquidationOpportunity

	// Contract ABIs
	liquidationBotABI abi.ABI

	// BSC contract + wallet
	bscContractAddr   common.Address
	avaxContractAddr  common.Address
	sonicContractAddr common.Address

	// Per-chain circuit breaker (separate from arb)
	cbMu       sync.Mutex
	cbPerChain map[string]*chainCircuitBreaker

	// Mempool watcher
	mempoolWatcher *LiquidationMempoolWatcher

	// Deduplication: prevent re-evaluating same borrower+protocol within short window
	recentOpps   map[liqOppKey]time.Time
	recentOppsMu sync.Mutex

	// Not-profitable cooldown: borrowers evaluated as unprofitable get 5-min cooldown.
	// Cleared on emergency rescan (oracle price change may flip profitability).
	notProfitCooldown   map[liqOppKey]time.Time
	notProfitCooldownMu sync.Mutex

	// Dust cooldown: debt < $1 positions get 30-min cooldown (exchange-rate artefacts).
	dustCooldown   map[liqOppKey]time.Time
	dustCooldownMu sync.Mutex

	// Speculative preflight reject cooldown: positions where shortfall=0 / HF>=1.0
	// repeatedly fail preflight. Base 60s cooldown with escalation for repeat offenders;
	// cleared by oracle events.
	specPreflightCooldown   map[liqOppKey]time.Time
	specPreflightDropCount  map[liqOppKey]int // escalation counter for zombie borrowers
	specPreflightCooldownMu sync.Mutex

	// Flash loan source cache: tokens confirmed unavailable from any flash source
	// key: common.Address, value: time.Time (when last checked)
	noFlashTokens sync.Map

	// Price tracking (for emergency rescan)
	lastPrices   map[common.Address]decimal.Decimal
	lastPricesMu sync.RWMutex

	// OPT-6: Per-block gas price cache (avoids SuggestGasPrice RPC per TX)
	gasCache gasPriceCache

	// Pre-screening params (shared with protocol monitors, updated from gasCache)
	bscPreScreen   *PreScreenParams
	avaxPreScreen  *PreScreenParams
	sonicPreScreen *PreScreenParams

	// OPT-8: Route cache for known token pairs (avoids route discovery RPC)
	routeCache *RouteCache

	// OPT-1: Hot borrower cache (precomputed flash+route+calldata for near-liquidation positions)
	hotCache *HotBorrowerCache

	// OPT-5: Oracle-affected index (aggregator → tokens → borrowers)
	oracleIndex *OracleAffectedIndex

	// Signal: closed when loadHistoricalBorrowers() completes
	historicalLoadDone chan struct{}

	// Alert callback (Telegram)
	alertCallback func(severity, message string)
	alertMu       sync.RWMutex

	// WS broadcast callback (dashboard events: opportunities + results)
	wsBroadcast   func(msgType string, data interface{})
	wsBroadcastMu sync.RWMutex

	// Execution history (ring buffer for dashboard)
	execHistory   []*LiquidationResult
	execHistoryMu sync.Mutex

	// Stats
	totalScans          atomic.Uint64
	totalDetected       atomic.Uint64
	totalExecuted       atomic.Uint64
	totalReverts        atomic.Uint64
	totalSkipSimReverts atomic.Uint64 // Skip-sim reverts (not penalized in circuit breaker)
	optimisticSent      atomic.Uint64 // Optimistic parallel pipeline attempts
	optimisticReverted  atomic.Uint64 // Optimistic attempts rejected by preflight
	optimisticSuccess   atomic.Uint64 // Optimistic attempts that passed preflight+sim
	totalProfitCents    atomic.Int64  // USD cents for atomic ops

	// Pipeline latency aggregator (E2E measurement per chain)
	latencyAgg *latencyAggregator

	// Per-chain execution semaphores (shared across all execution workers)
	bscExecSem   chan struct{}
	avaxExecSem  chan struct{}
	sonicExecSem chan struct{}

	// Per-chain cold scan dedup flag (prevents goroutine stacking)
	coldScanRunning sync.Map // chain string → *atomic.Bool

	// Pipeline drop counters (diagnostic)
	dropDedup      atomic.Uint64
	dropEvalFail   atomic.Uint64
	dropNotProfit  atomic.Uint64
	dropNoFlash    atomic.Uint64
	dropFlashCache atomic.Uint64
	dropMinProfit  atomic.Uint64
	dropCollNil    atomic.Uint64
	dropNoRoute    atomic.Uint64
	dropSizing     atomic.Uint64
	passToExec     atomic.Uint64

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewLiquidationMonitor creates and initializes the liquidation monitor.
func NewLiquidationMonitor(exec *Executor, cfg *config.Config) (*LiquidationMonitor, error) {
	// Parse LiquidationBot ABI
	botABI, err := abi.JSON(strings.NewReader(LiquidationBotABI))
	if err != nil {
		return nil, fmt.Errorf("parse LiquidationBot ABI: %w", err)
	}

	// Ensure decimal conversions
	cfg.Liquidation.ToDecimal()

	ctx, cancel := context.WithCancel(context.Background())

	lm := &LiquidationMonitor{
		executor:               exec,
		config:                 cfg,
		liqCfg:                 cfg.Liquidation,
		bscBorrowers:           NewBorrowerMap(),
		avaxBorrowers:          NewBorrowerMap(),
		sonicBorrowers:         NewBorrowerMap(),
		oppChan:                make(chan *LiquidationOpportunity, 200), // increased from 100
		liquidationBotABI:      botABI,
		recentOpps:             make(map[liqOppKey]time.Time),
		notProfitCooldown:      make(map[liqOppKey]time.Time),
		dustCooldown:           make(map[liqOppKey]time.Time),
		specPreflightCooldown:  make(map[liqOppKey]time.Time),
		specPreflightDropCount: make(map[liqOppKey]int),
		lastPrices:             make(map[common.Address]decimal.Decimal),
		cbPerChain:             make(map[string]*chainCircuitBreaker),
		routeCache:             NewRouteCache(),
		hotCache:               NewHotBorrowerCache(),
		latencyAgg:             newLatencyAggregator(100),
		oracleIndex:            NewOracleAffectedIndex(),
		historicalLoadDone:     make(chan struct{}),
		ctx:                    ctx,
		cancel:                 cancel,
	}

	// Initialize BSC monitors
	if cfg.Liquidation.BSCEnabled {
		bscClient, ok := exec.evmClients["bsc"]
		if !ok {
			logger.Warn("[LIQUIDATION] BSC enabled but no BSC EVM client available")
		}

		// Dedicated client for liquidation: avoids IPC contention with arb Multicall3 scans.
		// Uses WS/HTTP instead of shared IPC socket.
		if ok && cfg.Liquidation.BSCDedicatedRPC != "" {
			liqBSCCfg := cfg.Chains.BSC.EVMChainConfig
			liqBSCCfg.RPC.IPC = "" // No IPC — use HTTP+WS only
			liqBSCCfg.RPC.WSPrimary = cfg.Liquidation.BSCDedicatedRPC
			dedicatedClient, dErr := evm.NewEVMClient(&liqBSCCfg, "bsc_liq")
			if dErr != nil {
				logger.Warn("[LIQUIDATION] Failed to create dedicated BSC client, using shared",
					logger.String("rpc", cfg.Liquidation.BSCDedicatedRPC),
					logger.Err(dErr))
			} else {
				// Copy wallet from shared client so dedicated client can sign TX
				if sharedClient := lm.executor.evmClients["bsc"]; sharedClient != nil && sharedClient.GetWallet() != nil {
					dedicatedClient.SetWallet(sharedClient.GetWallet())
				}
				bscClient = dedicatedClient
				lm.bscLiqClient = dedicatedClient
				logger.Info("[LIQUIDATION] Using dedicated BSC client (no IPC contention)",
					logger.String("rpc", cfg.Liquidation.BSCDedicatedRPC))
			}
		}

		if ok {
			comptrollerAddr := common.HexToAddress(cfg.Liquidation.VenusComptroller)
			oracleAddr := common.HexToAddress(cfg.Liquidation.VenusOracle)

			venus, err := NewCompoundForkMonitor(
				ProtocolVenus, "bsc", bscClient,
				comptrollerAddr, oracleAddr, liqVBNBAddress,
			)
			if err != nil {
				logger.Warn("[LIQUIDATION] Failed to create Venus monitor", logger.Err(err))
			} else {
				lm.venusMonitor = venus
			}

			// BSC Aave V3 Official (0x6807dc9) — active, 390 borrows/500K blocks
			bscAaveOfficial, err := NewAaveV3Monitor(bscClient, liqAaveV3OfficialPoolBSC, liqAaveV3OfficialDataProviderBSC, ProtocolAaveV3OfficialBSC, "bsc")
			if err != nil {
				logger.Warn("[LIQUIDATION] Failed to create BSC Aave V3 Official monitor", logger.Err(err))
			} else {
				lm.bscAaveOfficialMonitor = bscAaveOfficial
			}

			// BSC Aave V3 fork (0xcB0620b) — dormant, 9 borrows/500K blocks
			bscAave, err := NewAaveV3Monitor(bscClient, liqAaveV3ForkPoolBSC, liqAaveV3ForkDataProviderBSC, ProtocolAaveV3BSC, "bsc")
			if err != nil {
				logger.Warn("[LIQUIDATION] Failed to create BSC Aave-fork monitor", logger.Err(err))
			} else {
				lm.bscAaveMonitor = bscAave
			}

			if cfg.Liquidation.BSCContractAddress != "" {
				lm.bscContractAddr = common.HexToAddress(cfg.Liquidation.BSCContractAddress)
			}
		}
	}

	// Initialize Avalanche monitors
	if cfg.Liquidation.AvalancheEnabled {
		avaxClient, ok := exec.evmClients["avalanche"]
		if !ok {
			logger.Warn("[LIQUIDATION] Avalanche enabled but no Avalanche EVM client available")
		} else {
			// Dedicated WS client for liquidation: avoids contention with arb Multicall3 scans
			if cfg.Liquidation.AvalancheDedicatedRPC != "" {
				liqAvaxCfg := cfg.Chains.Avalanche
				liqAvaxCfg.RPC.IPC = ""
				liqAvaxCfg.RPC.WSPrimary = cfg.Liquidation.AvalancheDedicatedRPC
				dedicatedClient, dErr := evm.NewEVMClient(&liqAvaxCfg, "avalanche_liq")
				if dErr != nil {
					logger.Warn("[LIQUIDATION] Failed to create dedicated Avalanche client, using shared",
						logger.String("rpc", cfg.Liquidation.AvalancheDedicatedRPC),
						logger.Err(dErr))
				} else {
					// Copy wallet from shared client so dedicated client can sign TX
					if sharedClient := lm.executor.evmClients["avalanche"]; sharedClient != nil && sharedClient.GetWallet() != nil {
						dedicatedClient.SetWallet(sharedClient.GetWallet())
					}
					avaxClient = dedicatedClient
					lm.avaxLiqClient = dedicatedClient
					logger.Info("[LIQUIDATION] Using dedicated Avalanche client",
						logger.String("rpc", cfg.Liquidation.AvalancheDedicatedRPC))
				}
			}

			// Aave V3
			poolAddr := common.HexToAddress(cfg.Liquidation.AaveV3Pool)
			aave, err := NewAaveV3Monitor(avaxClient, poolAddr, liqAaveV3DataProviderAvax, ProtocolAaveV3, "avalanche")
			if err != nil {
				logger.Warn("[LIQUIDATION] Failed to create Aave V3 monitor", logger.Err(err))
			} else {
				lm.aaveMonitor = aave
			}

			// Benqi (Compound fork on Avalanche)
			benqiComptroller := common.HexToAddress(cfg.Liquidation.BenqiComptroller)
			benqiOracle := common.HexToAddress(cfg.Liquidation.BenqiOracle)
			// Benqi's native market is qiAVAX = 0x5C0401e81Bc07Ca70fAD469b451682c0d747Ef1c
			benqi, err := NewCompoundForkMonitor(
				ProtocolBenqi, "avalanche", avaxClient,
				benqiComptroller, benqiOracle, liqQiAVAXAddress,
			)
			if err != nil {
				logger.Warn("[LIQUIDATION] Failed to create Benqi monitor", logger.Err(err))
			} else {
				lm.benqiMonitor = benqi
			}

			// Banker Joe (Compound fork, winding down — 2 liquidations/500K blocks)
			bankerJoe, err := NewCompoundForkMonitor(
				ProtocolBankerJoe, "avalanche", avaxClient,
				liqBankerJoeComptrollerAvax, liqBankerJoeOracleAvax, liqJAVAXAddress,
			)
			if err != nil {
				logger.Warn("[LIQUIDATION] Failed to create Banker Joe monitor", logger.Err(err))
			} else {
				lm.bankerJoeMonitor = bankerJoe
			}

			if cfg.Liquidation.AvalancheContractAddress != "" {
				lm.avaxContractAddr = common.HexToAddress(cfg.Liquidation.AvalancheContractAddress)
			}
		}
	}

	// Initialize Sonic monitors
	if cfg.Liquidation.SonicEnabled {
		sonicClient, ok := exec.evmClients["sonic"]
		if !ok {
			logger.Warn("[LIQUIDATION] Sonic enabled but no Sonic EVM client available")
		} else {
			// Dedicated client for liquidation
			if cfg.Liquidation.SonicDedicatedRPC != "" {
				sonicCfg := cfg.Chains.Sonic
				sonicCfg.RPC.IPC = ""
				sonicCfg.RPC.WSPrimary = cfg.Liquidation.SonicDedicatedRPC
				dedicatedClient, dErr := evm.NewEVMClient(&sonicCfg, "sonic_liq")
				if dErr != nil {
					logger.Warn("[LIQUIDATION] Failed to create dedicated Sonic client, using shared",
						logger.String("rpc", cfg.Liquidation.SonicDedicatedRPC),
						logger.Err(dErr))
				} else {
					// Copy wallet from shared client so dedicated client can sign TX
					if sharedClient := exec.evmClients["sonic"]; sharedClient != nil && sharedClient.GetWallet() != nil {
						dedicatedClient.SetWallet(sharedClient.GetWallet())
					}
					sonicClient = dedicatedClient
					lm.sonicLiqClient = dedicatedClient
					logger.Info("[LIQUIDATION] Using dedicated Sonic client",
						logger.String("rpc", cfg.Liquidation.SonicDedicatedRPC))
				}
			}

			// Aave V3 on Sonic
			poolAddr := common.HexToAddress(cfg.Liquidation.SonicAaveV3Pool)
			sonicAave, err := NewAaveV3Monitor(sonicClient, poolAddr, liqAaveV3DataProviderSonic, ProtocolAaveV3Sonic, "sonic")
			if err != nil {
				logger.Warn("[LIQUIDATION] Failed to create Sonic Aave V3 monitor", logger.Err(err))
			} else {
				lm.sonicAaveMonitor = sonicAave
			}

			if cfg.Liquidation.SonicContractAddress != "" {
				lm.sonicContractAddr = common.HexToAddress(cfg.Liquidation.SonicContractAddress)
			}

			// Initialize Pyth Hermes client for off-chain early detection
			if cfg.Liquidation.SonicPythEnabled {
				hermesURL := cfg.Liquidation.SonicPythHermesURL
				if hermesURL == "" {
					hermesURL = "https://hermes.pyth.network"
				}
				lm.pythClient = NewPythHermesClient(hermesURL, SonicPythFeeds())
				lm.pythClient.SetOnUpdate(func(token common.Address, price PythPrice) {
					logger.Debug("[PYTH] Price update",
						logger.String("token", token.Hex()[:10]),
						logger.String("price", price.Price.String()),
						logger.String("age", time.Since(price.Timestamp).String()))
				})
				logger.Info("[PYTH] Hermes client initialized",
					logger.String("url", hermesURL),
					logger.Int("feeds", len(SonicPythFeeds())))
			}
		}
	}

	// Attach shared PreScreenParams to all monitors (per-chain).
	// Updated in refreshGasPriceLoop with real gasPrice * gasLimit * nativePrice.
	bscPreScreen := &PreScreenParams{}
	bscPreScreen.Set(decimal.NewFromFloat(0.50), lm.liqCfg.BSCMinProfitDec) // fallback until first gas cache update
	avaxPreScreen := &PreScreenParams{}
	avaxPreScreen.Set(decimal.NewFromFloat(2.0), lm.liqCfg.AvalancheMinProfitDec)

	if lm.venusMonitor != nil {
		lm.venusMonitor.preScreen = bscPreScreen
	}
	if lm.bscAaveOfficialMonitor != nil {
		lm.bscAaveOfficialMonitor.preScreen = bscPreScreen
	}
	if lm.bscAaveMonitor != nil {
		lm.bscAaveMonitor.preScreen = bscPreScreen
	}
	if lm.aaveMonitor != nil {
		lm.aaveMonitor.preScreen = avaxPreScreen
	}
	if lm.benqiMonitor != nil {
		lm.benqiMonitor.preScreen = avaxPreScreen
	}
	if lm.bankerJoeMonitor != nil {
		lm.bankerJoeMonitor.preScreen = avaxPreScreen
	}

	sonicPreScreen := &PreScreenParams{}
	sonicPreScreen.Set(decimal.NewFromFloat(1.0), lm.liqCfg.SonicMinProfitDec) // fallback: ~$1 gas on Sonic
	if lm.sonicAaveMonitor != nil {
		lm.sonicAaveMonitor.preScreen = sonicPreScreen
	}

	lm.bscPreScreen = bscPreScreen
	lm.avaxPreScreen = avaxPreScreen
	lm.sonicPreScreen = sonicPreScreen

	// Set speculative HF threshold on all Aave monitors.
	// Allows liquidation attempts when 1.0 <= HF < threshold (oracle latency compensation).
	specHF := lm.liqCfg.SpeculativeHFDec
	for _, m := range []*AaveV3Monitor{lm.bscAaveOfficialMonitor, lm.bscAaveMonitor, lm.aaveMonitor, lm.sonicAaveMonitor} {
		if m != nil {
			m.speculativeHF = specHF
		}
	}

	// Compound forks: speculative liquidity threshold.
	// HF 1.003 ≈ excess liquidity ~0.3% of position. For a $10K position that's ~$30.
	// Use $50 as conservative speculative liquidity threshold.
	specLiq := decimal.NewFromInt(50)
	if specHF.GreaterThan(decimal.NewFromInt(1)) {
		// Scale: (threshold - 1.0) * 20000 → e.g. 1.003 → 0.003 * 20000 = $60
		specLiq = specHF.Sub(decimal.NewFromInt(1)).Mul(decimal.NewFromInt(20000))
		if specLiq.LessThan(decimal.NewFromInt(10)) {
			specLiq = decimal.NewFromInt(10)
		}
	}
	for _, m := range []*CompoundForkMonitor{lm.venusMonitor, lm.benqiMonitor, lm.bankerJoeMonitor} {
		if m != nil {
			m.speculativeLiquidityUSD = specLiq
		}
	}

	return lm, nil
}

// SetAlertCallback sets the Telegram alert callback.
func (lm *LiquidationMonitor) SetAlertCallback(cb func(severity, message string)) {
	lm.alertMu.Lock()
	defer lm.alertMu.Unlock()
	lm.alertCallback = cb
}

// SetWSBroadcast sets a callback for broadcasting liquidation events to WebSocket clients.
// msgType is "liquidation_opportunity", "liquidation_result", or "liquidation_stats".
func (lm *LiquidationMonitor) SetWSBroadcast(cb func(msgType string, data interface{})) {
	lm.wsBroadcastMu.Lock()
	defer lm.wsBroadcastMu.Unlock()
	lm.wsBroadcast = cb
}

func (lm *LiquidationMonitor) broadcastWS(msgType string, data interface{}) {
	lm.wsBroadcastMu.RLock()
	cb := lm.wsBroadcast
	lm.wsBroadcastMu.RUnlock()
	if cb != nil {
		cb(msgType, data)
	}
}

// getBSCClient returns the dedicated BSC liquidation client if configured,
// otherwise falls back to the shared executor client.
func (lm *LiquidationMonitor) getBSCClient() *evm.EVMClient {
	if lm.bscLiqClient != nil {
		return lm.bscLiqClient
	}
	return lm.executor.evmClients["bsc"]
}

// getAvalancheClient returns the dedicated Avalanche liquidation client if configured,
// otherwise falls back to the shared executor client.
func (lm *LiquidationMonitor) getAvalancheClient() *evm.EVMClient {
	if lm.avaxLiqClient != nil {
		return lm.avaxLiqClient
	}
	return lm.executor.evmClients["avalanche"]
}

// getSonicClient returns the dedicated Sonic liquidation client if configured,
// otherwise falls back to the shared executor client.
func (lm *LiquidationMonitor) getSonicClient() *evm.EVMClient {
	if lm.sonicLiqClient != nil {
		return lm.sonicLiqClient
	}
	return lm.executor.evmClients["sonic"]
}

// getChainClient returns the dedicated liquidation client for a chain if configured,
// otherwise falls back to the shared executor client.
func (lm *LiquidationMonitor) getChainClient(chain string) (*evm.EVMClient, bool) {
	switch chain {
	case "bsc":
		c := lm.getBSCClient()
		return c, c != nil
	case "avalanche":
		c := lm.getAvalancheClient()
		return c, c != nil
	case "sonic":
		c := lm.getSonicClient()
		return c, c != nil
	default:
		c, ok := lm.executor.evmClients[chain]
		return c, ok
	}
}

// broadcastDetected sends a lightweight detection event for every evaluated position.
// Skips positions with unknown HF (0 or 999) — no value showing these on frontend.
func (lm *LiquidationMonitor) broadcastDetected(pos *BorrowerPosition, status string) {
	if pos.HealthFactor.IsZero() || pos.HealthFactor.Equal(decimal.NewFromInt(999)) {
		return
	}
	chain := "bsc"
	if pos.Protocol == ProtocolAaveV3 || pos.Protocol == ProtocolBenqi || pos.Protocol == ProtocolBankerJoe {
		chain = "avalanche"
	} else if pos.Protocol == ProtocolAaveV3Sonic {
		chain = "sonic"
	}
	dto := &LiquidationDetectedDTO{
		Chain:        chain,
		Protocol:     pos.Protocol.String(),
		Borrower:     pos.Address.Hex(),
		HealthFactor: pos.HealthFactor.StringFixed(4),
		Status:       status,
		DetectedAt:   time.Now().Format("2006-01-02T15:04:05Z"),
	}
	if !pos.TotalDebtUSD.IsZero() {
		dto.TotalDebtUSD = pos.TotalDebtUSD.StringFixed(2)
	}
	if !pos.TotalCollUSD.IsZero() {
		dto.TotalCollUSD = pos.TotalCollUSD.StringFixed(2)
	}
	// Human-readable reason
	switch status {
	case "not_profitable":
		dto.Reason = "Profit below the minimum threshold after gas and flash fee"
	case "eval_error":
		dto.Reason = "Position valuation error (RPC/oracle)"
	case "no_flash":
		dto.Reason = "No flash loan source available for this token"
	case "no_collateral":
		dto.Reason = "Collateral amount <= 0"
	case "no_route":
		dto.Reason = "No DEX route to swap collateral into the debt token"
	case "sizing_fail":
		dto.Reason = "DEX pool liquidity is too low for the liquidation size"
	case "queued":
		dto.Reason = "Sent to the execution queue"
	}
	lm.broadcastWS("liquidation_detected", dto)
}

// addExecHistory appends a result to the ring buffer (max 200).
func (lm *LiquidationMonitor) addExecHistory(r *LiquidationResult) {
	lm.execHistoryMu.Lock()
	defer lm.execHistoryMu.Unlock()
	lm.execHistory = append(lm.execHistory, r)
	if len(lm.execHistory) > 200 {
		lm.execHistory = lm.execHistory[len(lm.execHistory)-200:]
	}
}

// LiquidationStatsSnapshot is the JSON-friendly stats payload for WS broadcast.
type LiquidationStatsSnapshot struct {
	TotalScans          uint64                   `json:"total_scans"`
	TotalDetected       uint64                   `json:"total_detected"`
	TotalExecuted       uint64                   `json:"total_executed"`
	TotalReverts        uint64                   `json:"total_reverts"`
	TotalSkipSimReverts uint64                   `json:"total_skip_sim_reverts"`
	OptimisticSent      uint64                   `json:"optimistic_sent"`
	OptimisticReverted  uint64                   `json:"optimistic_reverted"`
	OptimisticSuccess   uint64                   `json:"optimistic_success"`
	TotalProfitUSD      string                   `json:"total_profit_usd"`
	BSCBorrowers        int                      `json:"bsc_borrowers"`
	AVAXBorrowers       int                      `json:"avax_borrowers"`
	SonicBorrowers      int                      `json:"sonic_borrowers"`
	CircuitBreakerOpen  bool                     `json:"circuit_breaker_open"`
	QueueDepth          int                      `json:"queue_depth"`
	LatencyStats        map[string]*LatencyStats `json:"latency_stats,omitempty"`
}

// GetLiquidationStatsAny returns the current stats as an interface{} for WS broadcast.
func (lm *LiquidationMonitor) GetLiquidationStatsAny() interface{} {
	profitCents := lm.totalProfitCents.Load()
	profitUSD := decimal.NewFromInt(profitCents).Div(decimal.NewFromInt(100))
	return &LiquidationStatsSnapshot{
		TotalScans:          lm.totalScans.Load(),
		TotalDetected:       lm.totalDetected.Load(),
		TotalExecuted:       lm.totalExecuted.Load(),
		TotalReverts:        lm.totalReverts.Load(),
		TotalSkipSimReverts: lm.totalSkipSimReverts.Load(),
		OptimisticSent:      lm.optimisticSent.Load(),
		OptimisticReverted:  lm.optimisticReverted.Load(),
		OptimisticSuccess:   lm.optimisticSuccess.Load(),
		TotalProfitUSD:      profitUSD.StringFixed(2),
		BSCBorrowers:        lm.bscBorrowers.Len(),
		AVAXBorrowers:       lm.avaxBorrowers.Len(),
		SonicBorrowers:      lm.sonicBorrowers.Len(),
		CircuitBreakerOpen:  lm.cbIsOpen("bsc") || lm.cbIsOpen("avalanche") || lm.cbIsOpen("sonic"),
		QueueDepth:          len(lm.oppChan),
		LatencyStats:        lm.latencyAgg.Stats(),
	}
}

// GetBorrowerSnapshotAny returns borrower positions as interface{} for WS broadcast.
func (lm *LiquidationMonitor) GetBorrowerSnapshotAny() interface{} {
	return lm.GetBorrowerSnapshot()
}

// GetBorrowerSnapshot returns ALL borrowers per chain sorted by TotalDebtUSD desc.
// HF=0 (awaiting first scan) shown as "pending", HF=999 (dust/empty) included with status.
func (lm *LiquidationMonitor) GetBorrowerSnapshot() *BorrowerSnapshotDTO {
	snap := func(bm *BorrowerMap, chain string) []BorrowerPositionDTO {
		// Use ForEach method instead of direct bm.mu access
		positions := make([]BorrowerPositionDTO, 0, bm.Len())
		bm.ForEach(func(pos *BorrowerPosition) {
			debtUSD := pos.TotalDebtUSD
			collUSD := pos.TotalCollUSD
			if debtUSD.IsZero() && collUSD.IsZero() {
				if pos.Shortfall != nil && pos.Shortfall.Sign() > 0 {
					debtUSD = decimal.NewFromBigInt(pos.Shortfall, -18)
				}
				if pos.Liquidity != nil && pos.Liquidity.Sign() > 0 {
					collUSD = decimal.NewFromBigInt(pos.Liquidity, -18)
				}
			}

			hfStr := pos.HealthFactor.StringFixed(4)
			if pos.HealthFactor.IsZero() {
				hfStr = "pending"
			}

			dto := BorrowerPositionDTO{
				Address:      pos.Address.Hex(),
				Protocol:     pos.Protocol.String(),
				Chain:        chain,
				HealthFactor: hfStr,
				TotalDebtUSD: debtUSD.StringFixed(2),
				TotalCollUSD: collUSD.StringFixed(2),
				Tier:         pos.Tier.String(),
				LastScanned:  pos.LastScannedAt.Format(time.RFC3339),
			}
			if pos.Shortfall != nil && pos.Shortfall.Sign() > 0 {
				dto.Shortfall = decimal.NewFromBigInt(pos.Shortfall, -18).StringFixed(2)
			}
			if pos.Liquidity != nil && pos.Liquidity.Sign() > 0 {
				dto.Liquidity = decimal.NewFromBigInt(pos.Liquidity, -18).StringFixed(2)
			}
			positions = append(positions, dto)
		})

		// Sort outside the lock — no contention with hot path writers
		sort.Slice(positions, func(i, j int) bool {
			di, _ := decimal.NewFromString(positions[i].TotalDebtUSD)
			dj, _ := decimal.NewFromString(positions[j].TotalDebtUSD)
			return di.GreaterThan(dj)
		})
		return positions
	}

	return &BorrowerSnapshotDTO{
		BSC:            snap(lm.bscBorrowers, "bsc"),
		Avalanche:      snap(lm.avaxBorrowers, "avalanche"),
		Sonic:          snap(lm.sonicBorrowers, "sonic"),
		BSCTotal:       lm.bscBorrowers.Len(),
		AvalancheTotal: lm.avaxBorrowers.Len(),
		SonicTotal:     lm.sonicBorrowers.Len(),
	}
}

// enrichCompoundBorrowersLoop runs every 30s and fills TotalDebtUSD/TotalCollUSD
// for Compound-fork borrowers (Venus, Benqi, BankerJoe) by calling GetBorrowerDetails + GetPrices.
// This data is NOT available from getAccountLiquidity (only returns shortfall/liquidity).
// The enrichment is essential for:
//   - Dashboard display (so users see real debt/collateral values)
//   - Dust filtering (TotalDebtUSD < $1 check in evaluateAndQueue)
//   - Better HF estimation before evaluation
//
// Runs on a separate goroutine, does NOT block the main scan/eval pipeline.
func (lm *LiquidationMonitor) enrichCompoundBorrowersLoop() {
	// Wait for historical borrower loading + market data
	select {
	case <-lm.historicalLoadDone:
	case <-lm.ctx.Done():
		return
	}
	// Extra 5s for markets to load
	select {
	case <-time.After(5 * time.Second):
	case <-lm.ctx.Done():
		return
	}

	// Run immediately on first tick, then every 10s
	lm.enrichCompoundBorrowers()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			lm.enrichCompoundBorrowers()
		case <-lm.ctx.Done():
			return
		}
	}
}

// enrichCompoundBorrowers fetches real debt/collateral for Compound borrowers with missing data.
func (lm *LiquidationMonitor) enrichCompoundBorrowers() {
	type enrichTarget struct {
		addr     common.Address
		protocol LendingProtocol
		chain    string
		monitor  *CompoundForkMonitor
		bm       *BorrowerMap
	}

	var targets []enrichTarget
	const maxPerCycle = 100 // limit RPC budget per cycle

	// Collect Compound borrowers with TotalDebtUSD == 0.
	// Includes HF=0 (not yet scanned by blockScanLoop) — enrichment fills debt/coll from GetBorrowerDetails.
	// Excludes HF=999 (confirmed empty/dust by ScanBorrowerHealth).
	hf999 := decimal.NewFromInt(999)
	collectFrom := func(bm *BorrowerMap, chain string) {
		bm.mu.RLock()
		defer bm.mu.RUnlock()
		for addr, pos := range bm.data {
			if len(targets) >= maxPerCycle {
				return
			}
			if pos.HealthFactor.Equal(hf999) {
				continue // confirmed empty/dust
			}
			if !pos.TotalDebtUSD.IsZero() {
				continue // already enriched
			}
			// Only Compound-fork protocols need enrichment
			var mon *CompoundForkMonitor
			switch pos.Protocol {
			case ProtocolVenus:
				mon = lm.venusMonitor
			case ProtocolBenqi:
				mon = lm.benqiMonitor
			case ProtocolBankerJoe:
				mon = lm.bankerJoeMonitor
			default:
				continue // Aave already has real data
			}
			if mon == nil {
				continue
			}
			targets = append(targets, enrichTarget{
				addr:     addr,
				protocol: pos.Protocol,
				chain:    chain,
				monitor:  mon,
				bm:       bm,
			})
		}
	}

	collectFrom(lm.bscBorrowers, "bsc")
	collectFrom(lm.avaxBorrowers, "avalanche")
	collectFrom(lm.sonicBorrowers, "sonic")

	if len(targets) == 0 {
		return
	}

	// Parallel enrichment: 10 concurrent RPCs per cycle
	var enrichedCount atomic.Int64
	sem := make(chan struct{}, 10)
	var wg sync.WaitGroup

	for _, t := range targets {
		if lm.ctx.Err() != nil {
			break
		}
		sem <- struct{}{} // acquire
		wg.Add(1)
		go func(t enrichTarget) {
			defer wg.Done()
			defer func() { <-sem }() // release

			ctx, cancel := context.WithTimeout(lm.ctx, 5*time.Second)
			debts, collaterals, err := t.monitor.GetBorrowerDetails(ctx, t.addr)
			cancel()
			if err != nil {
				return
			}

			allMarkets := make([]common.Address, 0, len(debts)+len(collaterals))
			for _, d := range debts {
				allMarkets = append(allMarkets, d.Market)
			}
			for _, c := range collaterals {
				allMarkets = append(allMarkets, c.Market)
			}
			if len(allMarkets) == 0 {
				return
			}

			ctx2, cancel2 := context.WithTimeout(lm.ctx, 5*time.Second)
			prices, err := t.monitor.GetPrices(ctx2, allMarkets)
			cancel2()
			if err != nil {
				return
			}

			totalDebt := decimal.Zero
			for _, d := range debts {
				if price, ok := prices[d.Market]; ok && price.Sign() > 0 {
					totalDebt = totalDebt.Add(t.monitor.calcValueUSD(d.BalanceUnderlying, price, d.Decimals))
				}
			}
			totalColl := decimal.Zero
			for _, c := range collaterals {
				if price, ok := prices[c.Market]; ok && price.Sign() > 0 {
					totalColl = totalColl.Add(t.monitor.calcValueUSD(c.BalanceUnderlying, price, c.Decimals))
				}
			}

			t.bm.Update(t.addr, func(pos *BorrowerPosition) {
				pos.TotalDebtUSD = totalDebt
				pos.TotalCollUSD = totalColl
			})
			enrichedCount.Add(1)
		}(t)
	}
	wg.Wait()
	enriched := int(enrichedCount.Load())

	if enriched > 0 {
		logger.Info("[LIQUIDATION] enriched compound borrowers",
			logger.Int("enriched", enriched),
			logger.Int("targets", len(targets)),
		)
	}
}

// GetExecHistory returns a copy of recent execution results for the dashboard.
func (lm *LiquidationMonitor) GetExecHistory() []*LiquidationResult {
	lm.execHistoryMu.Lock()
	defer lm.execHistoryMu.Unlock()
	cp := make([]*LiquidationResult, len(lm.execHistory))
	copy(cp, lm.execHistory)
	return cp
}

// LiquidationOpportunityDTO is a JSON-friendly version of LiquidationOpportunity for WS broadcast.
type LiquidationOpportunityDTO struct {
	ID           string `json:"id"`
	Borrower     string `json:"borrower"`
	Protocol     string `json:"protocol"`
	Chain        string `json:"chain"`
	DebtSymbol   string `json:"debt_symbol"`
	CollSymbol   string `json:"coll_symbol"`
	RepayUSD     string `json:"repay_usd"`
	CollUSD      string `json:"coll_usd"`
	FlashFeeUSD  string `json:"flash_fee_usd"`
	GasCostUSD   string `json:"gas_cost_usd"`
	NetProfitUSD string `json:"net_profit_usd"`
	HealthFactor string `json:"health_factor"`
	FlashSource  string `json:"flash_source"`
	BlockNumber  uint64 `json:"block_number"`
	DetectedAt   string `json:"detected_at"`
}

func oppToDTO(opp *LiquidationOpportunity) *LiquidationOpportunityDTO {
	flashLabel := "aave_v3"
	switch opp.FlashSource {
	case LiqFlashAAVEV2:
		flashLabel = "aave_v2"
	case LiqFlashDEXV2:
		flashLabel = "dex_v2"
	case LiqFlashPCSV3:
		flashLabel = "pcs_v3"
	case LiqFlashBalancer:
		flashLabel = "balancer"
	}
	return &LiquidationOpportunityDTO{
		ID:           opp.ID,
		Borrower:     opp.Borrower.Hex(),
		Protocol:     opp.Protocol.String(),
		Chain:        opp.Chain,
		DebtSymbol:   opp.DebtSymbol,
		CollSymbol:   opp.CollSymbol,
		RepayUSD:     opp.RepayAmountUSD.StringFixed(2),
		CollUSD:      opp.CollAmountUSD.StringFixed(2),
		FlashFeeUSD:  opp.FlashFeeUSD.StringFixed(2),
		GasCostUSD:   opp.GasCostUSD.StringFixed(2),
		NetProfitUSD: opp.NetProfitUSD.StringFixed(2),
		HealthFactor: opp.HealthFactor.StringFixed(4),
		FlashSource:  flashLabel,
		BlockNumber:  opp.BlockNumber,
		DetectedAt:   opp.DetectedAt.Format("2006-01-02T15:04:05Z"),
	}
}

// LiquidationDetectedDTO is a lightweight event for the Live Feed.
// Broadcast for ALL evaluated positions (not just profitable ones).
type LiquidationDetectedDTO struct {
	Chain        string `json:"chain"`
	Protocol     string `json:"protocol"`
	Borrower     string `json:"borrower"`
	HealthFactor string `json:"health_factor"`
	TotalDebtUSD string `json:"total_debt_usd,omitempty"`
	TotalCollUSD string `json:"total_coll_usd,omitempty"`
	Status       string `json:"status"` // "not_profitable", "eval_error", "no_flash", "queued"
	Reason       string `json:"reason,omitempty"`
	DetectedAt   string `json:"detected_at"`
}

// LiquidationResultDTO is a JSON-friendly version for WS broadcast.
type LiquidationResultDTO struct {
	OpportunityID  string           `json:"opportunity_id"`
	Borrower       string           `json:"borrower"`
	Protocol       string           `json:"protocol"`
	Chain          string           `json:"chain"`
	TxHash         string           `json:"tx_hash"`
	BlockNumber    uint64           `json:"block_number"`
	GasUsed        uint64           `json:"gas_used"`
	Success        bool             `json:"success"`
	ProfitActual   string           `json:"profit_actual"`
	ProfitExpected string           `json:"profit_expected"`
	Error          string           `json:"error,omitempty"`
	ExecutedAt     string           `json:"executed_at"`
	Latency        *PipelineLatency `json:"latency,omitempty"`
}

func resultToDTO(r *LiquidationResult) *LiquidationResultDTO {
	return &LiquidationResultDTO{
		OpportunityID:  r.OpportunityID,
		Borrower:       r.Borrower.Hex(),
		Protocol:       r.Protocol.String(),
		Chain:          r.Chain,
		TxHash:         r.TxHash.Hex(),
		BlockNumber:    r.BlockNumber,
		GasUsed:        r.GasUsed,
		Success:        r.Success,
		ProfitActual:   r.ProfitActual.StringFixed(2),
		ProfitExpected: r.ProfitExpected.StringFixed(2),
		Error:          r.Error,
		ExecutedAt:     r.ExecutedAt.Format("2006-01-02T15:04:05Z"),
		Latency:        r.Latency,
	}
}

// Start launches all monitoring goroutines.
func (lm *LiquidationMonitor) Start() error {
	logger.Info("[LIQUIDATION] Starting liquidation monitor",
		logger.Bool("bsc_venus", lm.venusMonitor != nil),
		logger.Bool("bsc_aave_official", lm.bscAaveOfficialMonitor != nil),
		logger.Bool("bsc_aave_fork", lm.bscAaveMonitor != nil),
		logger.Bool("avax_aave", lm.aaveMonitor != nil),
		logger.Bool("avax_benqi", lm.benqiMonitor != nil),
		logger.Bool("avax_banker_joe", lm.bankerJoeMonitor != nil),
		logger.Bool("sonic_aave", lm.sonicAaveMonitor != nil),
	)

	// Phase 1: Load markets for ALL protocols in PARALLEL (each protocol on its own chain)
	var phase1Eg errgroup.Group
	if lm.venusMonitor != nil {
		phase1Eg.Go(func() error {
			if err := lm.venusMonitor.LoadMarkets(lm.ctx); err != nil {
				logger.Error("[LIQUIDATION] Venus LoadMarkets failed", logger.Err(err))
			}
			return nil
		})
	}
	if lm.bscAaveOfficialMonitor != nil {
		phase1Eg.Go(func() error {
			if err := lm.bscAaveOfficialMonitor.LoadReserves(lm.ctx); err != nil {
				logger.Error("[LIQUIDATION] BSC Aave V3 Official LoadReserves failed", logger.Err(err))
			}
			return nil
		})
	}
	if lm.bscAaveMonitor != nil {
		phase1Eg.Go(func() error {
			if err := lm.bscAaveMonitor.LoadReserves(lm.ctx); err != nil {
				logger.Error("[LIQUIDATION] BSC Aave-fork LoadReserves failed", logger.Err(err))
			}
			return nil
		})
	}
	if lm.aaveMonitor != nil {
		phase1Eg.Go(func() error {
			if err := lm.aaveMonitor.LoadReserves(lm.ctx); err != nil {
				logger.Error("[LIQUIDATION] Aave V3 LoadReserves failed", logger.Err(err))
			}
			return nil
		})
	}
	if lm.benqiMonitor != nil {
		phase1Eg.Go(func() error {
			if err := lm.benqiMonitor.LoadMarkets(lm.ctx); err != nil {
				logger.Error("[LIQUIDATION] Benqi LoadMarkets failed", logger.Err(err))
			}
			return nil
		})
	}
	if lm.bankerJoeMonitor != nil {
		phase1Eg.Go(func() error {
			if err := lm.bankerJoeMonitor.LoadMarkets(lm.ctx); err != nil {
				logger.Error("[LIQUIDATION] Banker Joe LoadMarkets failed", logger.Err(err))
			}
			return nil
		})
	}
	if lm.sonicAaveMonitor != nil {
		phase1Eg.Go(func() error {
			if err := lm.sonicAaveMonitor.LoadReserves(lm.ctx); err != nil {
				logger.Warn("[LIQUIDATION] Sonic Aave V3 LoadReserves failed", logger.Err(err))
			}
			return nil
		})
	}
	_ = phase1Eg.Wait()

	// Phase 2: Discover historical borrowers (background)
	lm.wg.Add(1)
	go func() {
		defer lm.wg.Done()
		lm.loadHistoricalBorrowers()
	}()

	// Phase 3: Start event-driven borrower discovery (separate channels per chain)
	bscBorrowerCh := make(chan DiscoveredBorrower, 5000)
	avaxBorrowerCh := make(chan DiscoveredBorrower, 5000)
	sonicBorrowerCh := make(chan DiscoveredBorrower, 5000)

	// BSC protocol discovery → bscBorrowerCh
	if lm.venusMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.venusMonitor.DiscoverBorrowers(lm.ctx, bscBorrowerCh)
		}()
	}
	if lm.bscAaveOfficialMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.bscAaveOfficialMonitor.DiscoverBorrowers(lm.ctx, bscBorrowerCh)
		}()
	}
	if lm.bscAaveMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.bscAaveMonitor.DiscoverBorrowers(lm.ctx, bscBorrowerCh)
		}()
	}

	// Avalanche protocol discovery → avaxBorrowerCh
	if lm.aaveMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.aaveMonitor.DiscoverBorrowers(lm.ctx, avaxBorrowerCh)
		}()
	}
	if lm.benqiMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.benqiMonitor.DiscoverBorrowers(lm.ctx, avaxBorrowerCh)
		}()
	}
	if lm.bankerJoeMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.bankerJoeMonitor.DiscoverBorrowers(lm.ctx, avaxBorrowerCh)
		}()
	}

	// Sonic protocol discovery → sonicBorrowerCh
	if lm.sonicAaveMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.sonicAaveMonitor.DiscoverBorrowers(lm.ctx, sonicBorrowerCh)
		}()
	}

	// BSC borrower ingestion goroutine
	if lm.venusMonitor != nil || lm.bscAaveMonitor != nil || lm.bscAaveOfficialMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.chainBorrowerIngestionLoop("bsc", bscBorrowerCh, lm.bscBorrowers)
		}()
	}
	// Avalanche borrower ingestion goroutine
	if lm.aaveMonitor != nil || lm.benqiMonitor != nil || lm.bankerJoeMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.chainBorrowerIngestionLoop("avalanche", avaxBorrowerCh, lm.avaxBorrowers)
		}()
	}
	// Sonic borrower ingestion goroutine
	if lm.sonicAaveMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.chainBorrowerIngestionLoop("sonic", sonicBorrowerCh, lm.sonicBorrowers)
		}()
	}

	// Phase 4: Block-based health scanning
	if lm.venusMonitor != nil || lm.bscAaveMonitor != nil || lm.bscAaveOfficialMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.blockScanLoop("bsc", lm.bscBorrowers)
		}()
	}
	if lm.aaveMonitor != nil || lm.benqiMonitor != nil || lm.bankerJoeMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.blockScanLoop("avalanche", lm.avaxBorrowers)
		}()
	}
	if lm.sonicAaveMonitor != nil {
		lm.wg.Add(1)
		go func() {
			defer lm.wg.Done()
			lm.blockScanLoop("sonic", lm.sonicBorrowers)
		}()
	}

	// Phase 5: Execution loop
	// Initialize shared per-chain semaphores (3 concurrent TX per chain across all workers)
	lm.bscExecSem = make(chan struct{}, 3)
	lm.avaxExecSem = make(chan struct{}, 3)
	lm.sonicExecSem = make(chan struct{}, 3)
	// 2 execution consumers for faster opportunity processing
	for i := 0; i < 2; i++ {
		lm.wg.Add(1)
		go func(workerID int) {
			defer lm.wg.Done()
			lm.executionLoop()
		}(i)
	}

	// Phase 5b: OPT-6 — Gas price cache refresh (per-block, avoids SuggestGasPrice per TX)
	for _, chainName := range []string{"bsc", "avalanche", "sonic"} {
		if _, ok := lm.getChainClient(chainName); ok {
			chain := chainName
			lm.wg.Add(1)
			go func() {
				defer lm.wg.Done()
				lm.refreshGasPriceLoop(chain)
			}()
		}
	}

	// 13c: Cooldown map cleanup goroutine — prune expired entries every 5min
	lm.wg.Add(1)
	go func() {
		defer lm.wg.Done()
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-lm.ctx.Done():
				return
			case <-ticker.C:
				now := time.Now()
				// Clean recentOpps (per-chain dedup window)
				lm.recentOppsMu.Lock()
				for k, t := range lm.recentOpps {
					w := liqDedupWindowForChain(k.protocol.Chain())
					if now.Sub(t) > w {
						delete(lm.recentOpps, k)
					}
				}
				lm.recentOppsMu.Unlock()

				// Clean dustCooldown (30min window)
				lm.dustCooldownMu.Lock()
				for k, t := range lm.dustCooldown {
					if now.Sub(t) > 35*time.Minute {
						delete(lm.dustCooldown, k)
					}
				}
				lm.dustCooldownMu.Unlock()

				// Clean notProfitCooldown (30s cooldown + 5s buffer)
				lm.notProfitCooldownMu.Lock()
				for k, t := range lm.notProfitCooldown {
					if now.Sub(t) > 35*time.Second {
						delete(lm.notProfitCooldown, k)
					}
				}
				lm.notProfitCooldownMu.Unlock()

				// Clean specPreflightCooldown (max 5min cooldown + 10s buffer)
				lm.specPreflightCooldownMu.Lock()
				for k, t := range lm.specPreflightCooldown {
					if now.Sub(t) > 5*time.Minute+10*time.Second {
						delete(lm.specPreflightCooldown, k)
						delete(lm.specPreflightDropCount, k)
					}
				}
				lm.specPreflightCooldownMu.Unlock()
			}
		}
	}()

	// Phase 5c: OPT-5 — Build oracle index in two stages:
	// 1. Aggregator→tokens mapping at 30s (needs markets loaded, NOT borrowers)
	// 2. Token→borrowers mapping AFTER historical borrower loading completes
	// 3. Periodic refresh every 5min for new borrowers from events
	lm.wg.Add(1)
	go func() {
		defer lm.wg.Done()

		// Stage 1: Wait 30s for market data to load, then build aggregator→tokens
		select {
		case <-time.After(30 * time.Second):
		case <-lm.ctx.Done():
			return
		}
		for _, chain := range []string{"bsc", "avalanche", "sonic"} {
			lm.buildOracleIndex(chain)
		}

		// Stage 2: Wait for historical borrower loading to complete, then populate token→borrowers.
		// This ensures ALL 1000+ borrowers are in the map before we batch-query getUserConfiguration.
		select {
		case <-lm.historicalLoadDone:
			logger.Info("[LIQUIDATION] Historical load done — populating token→borrowers",
				logger.Int("bsc_borrowers", lm.bscBorrowers.Len()),
				logger.Int("avax_borrowers", lm.avaxBorrowers.Len()),
				logger.Int("sonic_borrowers", lm.sonicBorrowers.Len()),
			)
			for _, chainName := range []string{"bsc", "avalanche", "sonic"} {
				client, ok := lm.getChainClient(chainName)
				if !ok {
					continue
				}
				lm.populateTokenToBorrowers(chainName, client)
			}
		case <-lm.ctx.Done():
			return
		}

		// Stage 3: Periodic refresh every 5 minutes to pick up new borrowers from events.
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				for _, chainName := range []string{"bsc", "avalanche", "sonic"} {
					client, ok := lm.getChainClient(chainName)
					if !ok {
						continue
					}
					lm.populateTokenToBorrowers(chainName, client)
				}
			case <-lm.ctx.Done():
				return
			}
		}
	}()

	// Phase 5d: OPT-1 — Hot-list precomputation (flash+route for near-liquidation borrowers)
	for _, chainName := range []string{"bsc", "avalanche", "sonic"} {
		if _, ok := lm.getChainClient(chainName); ok {
			chain := chainName
			lm.wg.Add(1)
			go func() {
				defer lm.wg.Done()
				lm.refreshHotCacheLoop(chain)
			}()
		}
	}

	// Phase 5e: OPT-8 — Warm route cache refresh (per-chain background Multicall3 reserves)
	for _, chainName := range []string{"bsc", "avalanche", "sonic"} {
		if _, ok := lm.getChainClient(chainName); ok {
			chain := chainName
			lm.wg.Add(1)
			go func() {
				defer lm.wg.Done()
				lm.warmRouteCacheLoop(chain)
			}()
		}
	}

	// Phase 6: Mempool watcher (use dedicated clients if available)
	mpBscClient := lm.getBSCClient()
	mpAvaxClient := lm.getAvalancheClient()
	mpSonicClient := lm.getSonicClient()
	if mpBscClient != nil || mpAvaxClient != nil || mpSonicClient != nil {
		lm.mempoolWatcher = NewLiquidationMempoolWatcher(lm, mpBscClient, mpAvaxClient, mpSonicClient)
		lm.mempoolWatcher.Start()
	}

	// Phase 6b: Compound borrower enrichment — background goroutine that fetches
	// real TotalDebtUSD/TotalCollUSD for Compound-fork borrowers (Venus, Benqi, BankerJoe).
	// getAccountLiquidity only returns shortfall/liquidity, not real debt/coll.
	// This goroutine calls GetBorrowerDetails + GetPrices to fill the missing data.
	lm.wg.Add(1)
	go func() {
		defer lm.wg.Done()
		lm.enrichCompoundBorrowersLoop()
	}()

	// Phase 7: Stats logger
	lm.wg.Add(1)
	go func() {
		defer lm.wg.Done()
		lm.statsLoop()
	}()

	// Start Pyth Hermes SSE client (Sonic off-chain price feed)
	if lm.pythClient != nil {
		lm.pythClient.Start(lm.ctx)
		logger.Info("[PYTH] Hermes SSE subscription started")
	}

	logger.Info("[LIQUIDATION] Liquidation monitor started")
	return nil
}

// Stop gracefully shuts down the liquidation monitor.
func (lm *LiquidationMonitor) Stop() {
	logger.Info("[LIQUIDATION] Stopping liquidation monitor")
	if lm.mempoolWatcher != nil {
		lm.mempoolWatcher.Stop()
	}
	if lm.pythClient != nil {
		lm.pythClient.Stop()
	}
	lm.cancel()
	lm.wg.Wait()
	logger.Info("[LIQUIDATION] Liquidation monitor stopped")
}

// Goroutines

// chainBorrowerIngestionLoop reads discovered borrowers for a specific chain and adds them to tracking.
// Each chain has its own channel and borrower map, preventing cross-chain contamination.
// Uses DiscoveredBorrower to carry the correct protocol from the monitor that found the borrower.
func (lm *LiquidationMonitor) chainBorrowerIngestionLoop(chain string, ch <-chan DiscoveredBorrower, borrowers *BorrowerMap) {
	maxBorrowers := lm.liqCfg.MaxTrackedBorrowers
	if maxBorrowers == 0 {
		maxBorrowers = 10000
	}

	for {
		select {
		case <-lm.ctx.Done():
			return
		case db := <-ch:
			if borrowers.Len() >= maxBorrowers {
				continue
			}
			if borrowers.Get(db.Address) == nil {
				borrowers.Set(db.Address, &BorrowerPosition{
					Address:      db.Address,
					Protocol:     db.Protocol,
					Chain:        chain,
					Tier:         BorrowerTierCold,
					HealthFactor: decimal.NewFromInt(999), // Unknown — awaiting first scan
				})
			}
		}
	}
}

// blockScanLoop subscribes to new blocks and performs tier-based health scans.
func (lm *LiquidationMonitor) blockScanLoop(chain string, borrowers *BorrowerMap) {
	client, ok := lm.getChainClient(chain)
	if !ok {
		logger.Error("[LIQUIDATION] No EVM client for chain", logger.String("chain", chain))
		return
	}

	// Try WebSocket subscription first
	for {
		select {
		case <-lm.ctx.Done():
			return
		default:
		}

		err := lm.subscribeAndScan(client, chain, borrowers)
		if err != nil {
			logger.Warn("[LIQUIDATION] Block subscription error, falling back to polling",
				logger.String("chain", chain),
				logger.Err(err))
		}

		// Polling fallback
		lm.pollAndScan(client, chain, borrowers)
	}
}

// subscribeAndScan uses WebSocket newHeads for scanning.
func (lm *LiquidationMonitor) subscribeAndScan(
	client *evm.EVMClient,
	chain string,
	borrowers *BorrowerMap,
) error {
	headers := make(chan *types.Header, 10)

	pool := client.GetPool()
	wsClient, err := pool.GetWebSocketClient()
	if err != nil {
		return fmt.Errorf("get ws client: %w", err)
	}

	sub, err := wsClient.SubscribeNewHead(lm.ctx, headers)
	if err != nil {
		return fmt.Errorf("subscribe new head: %w", err)
	}
	defer sub.Unsubscribe()

	var lastScanBlock uint64

	for {
		select {
		case <-lm.ctx.Done():
			return nil

		case err := <-sub.Err():
			return fmt.Errorf("header subscription error: %w", err)

		case header := <-headers:
			blockNum := header.Number.Uint64()
			if blockNum <= lastScanBlock {
				continue
			}
			lastScanBlock = blockNum

			// MEV-OPT: Cache block number from header immediately (0 RPC for getCurrentBlock).
			lm.gasCache.setBlock(chain, blockNum)

			lm.scanAtBlock(chain, borrowers, blockNum)

		case <-time.After(10 * time.Second):
			return fmt.Errorf("no blocks for 10s, subscription stalled")
		}
	}
}

// pollAndScan uses polling for scanning (fallback).
func (lm *LiquidationMonitor) pollAndScan(
	client *evm.EVMClient,
	chain string,
	borrowers *BorrowerMap,
) {
	interval := 500 * time.Millisecond
	if chain == "avalanche" {
		interval = 2 * time.Second
	} else if chain == "sonic" {
		interval = 500 * time.Millisecond // Sonic ~0.5s blocks
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastBlock uint64

	for {
		select {
		case <-lm.ctx.Done():
			return
		case <-ticker.C:
			ethClient, err := client.GetClient()
			if err != nil {
				continue
			}
			blockNum, err := ethClient.BlockNumber(lm.ctx)
			if err != nil || blockNum <= lastBlock {
				continue
			}
			lastBlock = blockNum

			lm.scanAtBlock(chain, borrowers, blockNum)
		}
	}
}

// scanAtBlock performs tier-based health scanning at a specific block.
// HOT+WARM run inline (latency-critical). COLD runs in a separate goroutine
// to avoid blocking HOT detection when there are 1000+ COLD borrowers.
func (lm *LiquidationMonitor) scanAtBlock(chain string, borrowers *BorrowerMap, blockNum uint64) {
	scanStart := time.Now()
	lm.totalScans.Add(1)

	// Determine which borrowers to scan based on tier + block number
	var toScan []common.Address

	// HOT: every block
	toScan = append(toScan, borrowers.GetByTier(BorrowerTierHot)...)

	// WARM: every 10 blocks
	if blockNum%10 == 0 {
		toScan = append(toScan, borrowers.GetByTier(BorrowerTierWarm)...)
	}

	// COLD: every 20 blocks — run in SEPARATE goroutine to not block HOT/WARM.
	// BSC: 20*0.45s=9s, Sonic: 20*0.4s=8s, Avalanche: 20*2s=40s.
	// Skip if previous cold scan still running (prevents goroutine stacking).
	if blockNum%20 == 0 {
		coldAddrs := borrowers.GetByTier(BorrowerTierCold)
		if len(coldAddrs) > 0 {
			flagVal, _ := lm.coldScanRunning.LoadOrStore(chain, &atomic.Bool{})
			coldFlag := flagVal.(*atomic.Bool)
			if coldFlag.CompareAndSwap(false, true) {
				lm.wg.Add(1)
				go func() {
					defer lm.wg.Done()
					defer coldFlag.Store(false)
					lm.scanColdBorrowers(chain, borrowers, coldAddrs, blockNum)
				}()
			}
		}
	}

	if len(toScan) == 0 {
		return
	}

	// MEV-OPT: Scan ALL protocols in PARALLEL via errgroup.
	// Was sequential (Venus → AaveOfficial → AaveFork): sum of latencies.
	// Now parallel: max of latencies. Saves ~100-200ms per block.
	type scanResult struct {
		liquidatable []*BorrowerPosition
		atRisk       []*BorrowerPosition
	}

	type scanJob struct {
		monitor interface {
			ScanBorrowerHealth(context.Context, []common.Address, uint64) ([]*BorrowerPosition, []*BorrowerPosition, error)
		}
		label string
	}

	var jobs []scanJob
	if chain == "bsc" {
		if lm.venusMonitor != nil {
			jobs = append(jobs, scanJob{lm.venusMonitor, "Venus"})
		}
		if lm.bscAaveOfficialMonitor != nil {
			jobs = append(jobs, scanJob{lm.bscAaveOfficialMonitor, "BSC Aave V3 Official"})
		}
		if lm.bscAaveMonitor != nil {
			jobs = append(jobs, scanJob{lm.bscAaveMonitor, "BSC Aave-fork"})
		}
	} else if chain == "avalanche" {
		if lm.aaveMonitor != nil {
			jobs = append(jobs, scanJob{lm.aaveMonitor, "Aave V3"})
		}
		if lm.benqiMonitor != nil {
			jobs = append(jobs, scanJob{lm.benqiMonitor, "Benqi"})
		}
		if lm.bankerJoeMonitor != nil {
			jobs = append(jobs, scanJob{lm.bankerJoeMonitor, "Banker Joe"})
		}
	} else if chain == "sonic" {
		if lm.sonicAaveMonitor != nil {
			jobs = append(jobs, scanJob{lm.sonicAaveMonitor, "Sonic Aave V3"})
		}
	}

	results := make([]scanResult, len(jobs))
	var scanEg errgroup.Group
	for i, job := range jobs {
		i, job := i, job
		scanEg.Go(func() error {
			l, a, scanErr := job.monitor.ScanBorrowerHealth(lm.ctx, toScan, blockNum)
			if scanErr != nil {
				logger.Debug("[LIQUIDATION] "+job.label+" scan error",
					logger.Uint64("block", blockNum),
					logger.Err(scanErr))
				return nil // Don't fail other protocols
			}
			results[i] = scanResult{liquidatable: l, atRisk: a}
			return nil
		})
	}
	_ = scanEg.Wait()

	var liquidatable, atRisk []*BorrowerPosition
	for _, r := range results {
		liquidatable = append(liquidatable, r.liquidatable...)
		atRisk = append(atRisk, r.atRisk...)
	}

	// Update tiers for at-risk borrowers
	// Use Update() to mutate fields under write lock (prevents race condition)
	// Also update Protocol from scan result (scanner knows correct protocol)
	// Don't overwrite real data with dust (HF=999/$0) from a different protocol.
	// Multiple monitors scan the same addresses; last-write-wins caused AaveFork (empty)
	// to overwrite AaveOfficial (real data). Now: skip if new is dust but existing has real data.
	hf999 := decimal.NewFromInt(999)
	for _, pos := range atRisk {
		p := pos // capture loop variable
		borrowers.Update(p.Address, func(existing *BorrowerPosition) {
			// Skip if new result is dust but existing already has real data
			if p.HealthFactor.Equal(hf999) && !existing.TotalDebtUSD.IsZero() {
				return
			}
			// If both have real data, keep the one with higher debt (more relevant)
			if !p.HealthFactor.Equal(hf999) && !existing.HealthFactor.IsZero() && !existing.HealthFactor.Equal(hf999) {
				if p.TotalDebtUSD.LessThan(existing.TotalDebtUSD) {
					return
				}
			}
			existing.Protocol = p.Protocol
			existing.Tier = p.Tier
			existing.HealthFactor = p.HealthFactor
			existing.TotalDebtUSD = p.TotalDebtUSD
			existing.TotalCollUSD = p.TotalCollUSD
			existing.Shortfall = p.Shortfall
			existing.Liquidity = p.Liquidity
			existing.LastScannedAt = p.LastScannedAt
			existing.LastScannedBlock = p.LastScannedBlock
		})
	}

	// Process liquidatable borrowers
	// Semaphore limits concurrent evaluations to 20 (prevents goroutine explosion)
	sem := make(chan struct{}, 20)
	for _, pos := range liquidatable {
		lm.totalDetected.Add(1)

		// Update tracking under write lock (prevents race condition)
		// Also update Protocol from scan result (scanner knows correct protocol)
		p := pos // capture loop variable
		borrowers.Update(p.Address, func(existing *BorrowerPosition) {
			existing.Protocol = p.Protocol
			existing.Tier = BorrowerTierHot
			existing.HealthFactor = p.HealthFactor
			existing.TotalDebtUSD = p.TotalDebtUSD
			existing.TotalCollUSD = p.TotalCollUSD
			existing.Shortfall = p.Shortfall
			existing.Liquidity = p.Liquidity
			existing.LastScannedAt = p.LastScannedAt
			existing.LastScannedBlock = p.LastScannedBlock
		})

		// Evaluate and queue opportunity — panic recovery on every goroutine
		sem <- struct{}{} // wait for slot
		go func(p *BorrowerPosition, ss time.Time) {
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("[LIQUIDATION] Panic in evaluateAndQueue",
						logger.String("borrower", p.Address.Hex()[:14]),
						logger.String("panic", fmt.Sprintf("%v", r)),
					)
				}
			}()
			lm.evaluateAndQueue(p, blockNum, ss)
		}(pos, scanStart)
	}
}

// scanColdBorrowers runs COLD tier health scans in a separate goroutine.
// This prevents 1000+ COLD borrowers from blocking HOT/WARM detection in scanAtBlock.
// Uses the same parallel protocol scan logic as the main path.
func (lm *LiquidationMonitor) scanColdBorrowers(chain string, borrowers *BorrowerMap, coldAddrs []common.Address, blockNum uint64) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("[LIQUIDATION] Panic in scanColdBorrowers",
				logger.String("chain", chain),
				logger.Any("panic", r),
			)
		}
	}()

	scanStart := time.Now()

	type scanResult struct {
		liquidatable []*BorrowerPosition
		atRisk       []*BorrowerPosition
	}

	type scanJob struct {
		monitor interface {
			ScanBorrowerHealth(context.Context, []common.Address, uint64) ([]*BorrowerPosition, []*BorrowerPosition, error)
		}
		label string
	}

	var jobs []scanJob
	if chain == "bsc" {
		if lm.venusMonitor != nil {
			jobs = append(jobs, scanJob{lm.venusMonitor, "Venus"})
		}
		if lm.bscAaveOfficialMonitor != nil {
			jobs = append(jobs, scanJob{lm.bscAaveOfficialMonitor, "BSC Aave V3 Official"})
		}
		if lm.bscAaveMonitor != nil {
			jobs = append(jobs, scanJob{lm.bscAaveMonitor, "BSC Aave-fork"})
		}
	} else if chain == "avalanche" {
		if lm.aaveMonitor != nil {
			jobs = append(jobs, scanJob{lm.aaveMonitor, "Aave V3"})
		}
		if lm.benqiMonitor != nil {
			jobs = append(jobs, scanJob{lm.benqiMonitor, "Benqi"})
		}
		if lm.bankerJoeMonitor != nil {
			jobs = append(jobs, scanJob{lm.bankerJoeMonitor, "Banker Joe"})
		}
	} else if chain == "sonic" {
		if lm.sonicAaveMonitor != nil {
			jobs = append(jobs, scanJob{lm.sonicAaveMonitor, "Sonic Aave V3"})
		}
	}

	if len(jobs) == 0 {
		return
	}

	results := make([]scanResult, len(jobs))
	var scanEg errgroup.Group
	for i, job := range jobs {
		i, job := i, job
		scanEg.Go(func() error {
			l, a, scanErr := job.monitor.ScanBorrowerHealth(lm.ctx, coldAddrs, blockNum)
			if scanErr != nil {
				logger.Debug("[LIQUIDATION] COLD "+job.label+" scan error",
					logger.Uint64("block", blockNum),
					logger.Err(scanErr))
				return nil
			}
			results[i] = scanResult{liquidatable: l, atRisk: a}
			return nil
		})
	}
	_ = scanEg.Wait()

	var liquidatable, atRisk []*BorrowerPosition
	for _, r := range results {
		liquidatable = append(liquidatable, r.liquidatable...)
		atRisk = append(atRisk, r.atRisk...)
	}

	// Update tiers (same logic as scanAtBlock)
	hf999 := decimal.NewFromInt(999)
	for _, pos := range atRisk {
		p := pos
		borrowers.Update(p.Address, func(existing *BorrowerPosition) {
			if p.HealthFactor.Equal(hf999) && !existing.TotalDebtUSD.IsZero() {
				return
			}
			if !p.HealthFactor.Equal(hf999) && !existing.HealthFactor.IsZero() && !existing.HealthFactor.Equal(hf999) {
				if p.TotalDebtUSD.LessThan(existing.TotalDebtUSD) {
					return
				}
			}
			existing.Protocol = p.Protocol
			existing.Tier = p.Tier
			existing.HealthFactor = p.HealthFactor
			existing.TotalDebtUSD = p.TotalDebtUSD
			existing.TotalCollUSD = p.TotalCollUSD
			existing.Shortfall = p.Shortfall
			existing.Liquidity = p.Liquidity
			existing.LastScannedAt = p.LastScannedAt
			existing.LastScannedBlock = p.LastScannedBlock
		})
	}

	// Process liquidatable — same as scanAtBlock
	sem := make(chan struct{}, 20)
	for _, pos := range liquidatable {
		lm.totalDetected.Add(1)
		p := pos
		borrowers.Update(p.Address, func(existing *BorrowerPosition) {
			existing.Protocol = p.Protocol
			existing.Tier = BorrowerTierHot
			existing.HealthFactor = p.HealthFactor
			existing.TotalDebtUSD = p.TotalDebtUSD
			existing.TotalCollUSD = p.TotalCollUSD
			existing.Shortfall = p.Shortfall
			existing.Liquidity = p.Liquidity
			existing.LastScannedAt = p.LastScannedAt
			existing.LastScannedBlock = p.LastScannedBlock
		})

		sem <- struct{}{}
		go func(p *BorrowerPosition, ss time.Time) {
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("[LIQUIDATION] Panic in evaluateAndQueue (cold)",
						logger.String("borrower", p.Address.Hex()[:14]),
						logger.String("panic", fmt.Sprintf("%v", r)),
					)
				}
			}()
			lm.evaluateAndQueue(p, blockNum, ss)
		}(pos, scanStart)
	}

	logger.Info("[LIQUIDATION] COLD scan complete (async)",
		logger.String("chain", chain),
		logger.Int("borrowers", len(coldAddrs)),
		logger.Int("liquidatable", len(liquidatable)),
		logger.Int("at_risk", len(atRisk)),
		logger.String("elapsed", time.Since(scanStart).String()),
	)
}

// clearNotProfitCooldown removes all not-profitable cooldowns for a chain.
// Called on emergency rescan when oracle price changes — positions may become profitable.
func (lm *LiquidationMonitor) clearNotProfitCooldown(chain string) {
	lm.notProfitCooldownMu.Lock()
	defer lm.notProfitCooldownMu.Unlock()

	for k := range lm.notProfitCooldown {
		protoChain := k.protocol.Chain()
		if protoChain == chain {
			delete(lm.notProfitCooldown, k)
		}
	}

	// Also clear speculative preflight cooldowns + drop counters — oracle update may push shortfall > 0
	lm.specPreflightCooldownMu.Lock()
	for k := range lm.specPreflightCooldown {
		if k.protocol.Chain() == chain {
			delete(lm.specPreflightCooldown, k)
			delete(lm.specPreflightDropCount, k)
		}
	}
	lm.specPreflightCooldownMu.Unlock()
}

// evaluateAndQueue evaluates a liquidatable position and queues profitable opportunities.
// scanStart is when the scan began (for E2E latency tracking). Zero value means unknown (e.g. mempool path).
func (lm *LiquidationMonitor) evaluateAndQueue(pos *BorrowerPosition, blockNum uint64, scanStart ...time.Time) {
	evalStart := time.Now()
	var scanStartAt time.Time
	if len(scanStart) > 0 {
		scanStartAt = scanStart[0]
	}
	// Per-chain dedup window. BSC 0.45s blocks → 500ms dedup (max 1 block skip).
	// Avalanche/Sonic: 2s dedup (longer block times).
	dedupKey := liqOppKey{borrower: pos.Address, protocol: pos.Protocol}
	dedupWindow := 2 * time.Second
	if pos.Chain == "bsc" {
		dedupWindow = 500 * time.Millisecond
	}
	lm.recentOppsMu.Lock()
	if lastSeen, exists := lm.recentOpps[dedupKey]; exists && time.Since(lastSeen) < dedupWindow {
		lm.recentOppsMu.Unlock()
		lm.dropDedup.Add(1)
		return
	}
	lm.recentOpps[dedupKey] = time.Now()
	// Cleanup stale entries periodically (threshold raised to reduce lock contention in hot path)
	if len(lm.recentOpps) > 1000 {
		now := time.Now()
		for k, t := range lm.recentOpps {
			w := liqDedupWindowForChain(k.protocol.Chain())
			if now.Sub(t) > w {
				delete(lm.recentOpps, k)
			}
		}
	}
	lm.recentOppsMu.Unlock()

	// Dust cooldown (30 min): debt < $1 positions are exchange-rate artefacts, skip aggressively.
	lm.dustCooldownMu.Lock()
	if dustTime, dustExists := lm.dustCooldown[dedupKey]; dustExists && time.Since(dustTime) < 30*time.Minute {
		lm.dustCooldownMu.Unlock()
		lm.dropNotProfit.Add(1) // Correctly counted as not-profit (dust), not dedup
		return
	}
	lm.dustCooldownMu.Unlock()

	// Speculative preflight cooldown: positions that repeatedly fail preflight (shortfall=0 / HF>=1.0).
	// Base 60s cooldown with escalation: each consecutive drop/revert doubles it (max 5min).
	// Cleared by oracle events via clearNotProfitCooldown().
	lm.specPreflightCooldownMu.Lock()
	if specTime, specExists := lm.specPreflightCooldown[dedupKey]; specExists {
		dropCount := lm.specPreflightDropCount[dedupKey]
		// Escalating cooldown: 60s * 2^(drops-1), capped at 5 min
		specCooldown := 60 * time.Second
		for i := 1; i < dropCount && specCooldown < 5*time.Minute; i++ {
			specCooldown *= 2
		}
		if specCooldown > 5*time.Minute {
			specCooldown = 5 * time.Minute
		}
		if time.Since(specTime) < specCooldown {
			lm.specPreflightCooldownMu.Unlock()
			return
		}
	}
	lm.specPreflightCooldownMu.Unlock()

	// Early reject: HF >= 10 means the position was already liquidated or has trivially safe health.
	// No point spending RPC calls on FindLiquidationOpportunity or preflight for these.
	if pos.HealthFactor.GreaterThanOrEqual(decimal.NewFromInt(10)) {
		lm.dropNotProfit.Add(1)
		logger.Debug("[LIQUIDATION] skipped: hf indicates already liquidated",
			logger.String("borrower", pos.Address.Hex()[:14]),
			logger.String("protocol", pos.Protocol.String()),
			logger.String("chain", pos.Chain),
			logger.String("hf", pos.HealthFactor.StringFixed(4)),
		)
		return
	}

	// Early reject: HF > 1.05 is too safe for speculative liquidation.
	// Oracle latency can account for ~0.3-0.5% HF drift, not 5%+.
	// Positions with HF 1.114 or 1.543 will never be liquidatable by the time TX lands.
	if pos.HealthFactor.GreaterThan(decimal.NewFromFloat(1.05)) && !pos.HealthFactor.Equal(decimal.NewFromInt(999)) {
		lm.dropNotProfit.Add(1)
		return
	}

	// MEV-OPT: Not-profitable cooldown — stores expiry timestamp directly.
	// HF-based variable duration: 5s (HF 1.00-1.01), 15s (1.01-1.03), 60s (1.03-1.05).
	// Emergency rescan (oracle event) clears this cooldown entirely via clearNotProfitCooldown().
	lm.notProfitCooldownMu.Lock()
	if expiry, exists := lm.notProfitCooldown[dedupKey]; exists && time.Now().Before(expiry) {
		lm.notProfitCooldownMu.Unlock()
		lm.dropNotProfit.Add(1) // Correctly counted as not-profit cooldown, not dedup
		return
	}
	lm.notProfitCooldownMu.Unlock()

	var opp *LiquidationOpportunity
	var err error

	// Use pre-computed decimal values (no float64 in hot path)
	bscMaxRepay := lm.liqCfg.BSCMaxRepayDec
	avaxMaxRepay := lm.liqCfg.AvalancheMaxRepayDec
	sonicMaxRepay := lm.liqCfg.SonicMaxRepayDec

	switch pos.Protocol {
	case ProtocolVenus:
		if lm.venusMonitor != nil {
			opp, err = lm.venusMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, bscMaxRepay)
		}
	case ProtocolAaveV3OfficialBSC:
		if lm.bscAaveOfficialMonitor != nil {
			opp, err = lm.bscAaveOfficialMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, bscMaxRepay)
		}
	case ProtocolAaveV3BSC:
		if lm.bscAaveMonitor != nil {
			opp, err = lm.bscAaveMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, bscMaxRepay)
		}
	case ProtocolAaveV3:
		if lm.aaveMonitor != nil {
			opp, err = lm.aaveMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, avaxMaxRepay)
		}
	case ProtocolBenqi:
		if lm.benqiMonitor != nil {
			opp, err = lm.benqiMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, avaxMaxRepay)
		}
	case ProtocolBankerJoe:
		if lm.bankerJoeMonitor != nil {
			opp, err = lm.bankerJoeMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, avaxMaxRepay)
		}
	case ProtocolAaveV3Sonic:
		if lm.sonicAaveMonitor != nil {
			opp, err = lm.sonicAaveMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, sonicMaxRepay)
		}
	case ProtocolSiloV2Sonic:
		// Log that SiloV2 borrowers are skipped (no silent drop).
		// SiloV2Monitor not yet implemented — falls through to cross-protocol fallback (Aave V3 Sonic).
		logger.Debug("[LIQUIDATION] SiloV2 borrower skipped (no monitor yet), trying cross-protocol fallback",
			logger.String("borrower", pos.Address.Hex()[:14]))
	}

	// Cross-protocol fallback — if primary protocol returned nil, try other protocols on same chain
	if err == nil && opp == nil {
		if pos.Chain == "bsc" {
			if pos.Protocol != ProtocolVenus && lm.venusMonitor != nil {
				opp, err = lm.venusMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, bscMaxRepay)
			}
			if opp == nil && err == nil && pos.Protocol != ProtocolAaveV3OfficialBSC && lm.bscAaveOfficialMonitor != nil {
				opp, err = lm.bscAaveOfficialMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, bscMaxRepay)
			}
		} else if pos.Chain == "avalanche" {
			if pos.Protocol != ProtocolAaveV3 && lm.aaveMonitor != nil {
				opp, err = lm.aaveMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, avaxMaxRepay)
			}
			if opp == nil && err == nil && pos.Protocol != ProtocolBenqi && lm.benqiMonitor != nil {
				opp, err = lm.benqiMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, avaxMaxRepay)
			}
			if opp == nil && err == nil && pos.Protocol != ProtocolBankerJoe && lm.bankerJoeMonitor != nil {
				opp, err = lm.bankerJoeMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, avaxMaxRepay)
			}
		} else if pos.Chain == "sonic" {
			// Sonic fallback: try Aave V3 if primary protocol was different
			if pos.Protocol != ProtocolAaveV3Sonic && lm.sonicAaveMonitor != nil {
				opp, err = lm.sonicAaveMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, sonicMaxRepay)
			}
			// TODO: add SiloV2Monitor fallback when implemented
		}
	}

	if err != nil {
		lm.dropEvalFail.Add(1)
		logger.Warn("[LIQUIDATION] eval_fail",
			logger.String("borrower", pos.Address.Hex()[:14]),
			logger.String("protocol", pos.Protocol.String()),
			logger.String("chain", pos.Chain),
			logger.String("hf", pos.HealthFactor.StringFixed(4)),
			logger.String("error", err.Error()),
		)
		lm.broadcastDetected(pos, "eval_error")
		return
	}

	if opp == nil {
		lm.dropNotProfit.Add(1)

		// Dust positions (debt < $1): demote to COLD tier + 30 min cooldown.
		// These are exchange-rate artefacts that will never be profitable.
		// Non-dust positions get standard 5 min cooldown.
		dustThreshold := decimal.NewFromInt(1)
		isDust := pos.TotalDebtUSD.LessThan(dustThreshold)

		var cd time.Duration
		if isDust {
			// Escalate: if already in dust cooldown, extend to 2h
			lm.dustCooldownMu.Lock()
			_, alreadyDust := lm.dustCooldown[dedupKey]
			lm.dustCooldownMu.Unlock()
			if alreadyDust {
				cd = 2 * time.Hour
			} else {
				cd = 30 * time.Minute
			}
			// Demote to COLD so block scanner doesn't re-scan every block
			var borrowers *BorrowerMap
			if pos.Chain == "bsc" {
				borrowers = lm.bscBorrowers
			} else if pos.Chain == "sonic" {
				borrowers = lm.sonicBorrowers
			} else {
				borrowers = lm.avaxBorrowers
			}
			borrowers.Update(pos.Address, func(existing *BorrowerPosition) {
				existing.Tier = BorrowerTierCold
			})
		} else {
			// Scale cooldown with HF distance from 1.0:
			// HF 1.00-1.01: 5s (very close, could flip any moment)
			// HF 1.01-1.03: 15s (close, moderate rescan)
			// HF 1.03-1.05: 60s (needs significant move)
			hfDist := pos.HealthFactor.Sub(decimal.NewFromInt(1))
			if hfDist.LessThanOrEqual(decimal.NewFromFloat(0.01)) {
				cd = 5 * time.Second
			} else if hfDist.LessThanOrEqual(decimal.NewFromFloat(0.03)) {
				cd = 15 * time.Second
			} else {
				cd = 60 * time.Second
			}
		}

		// Diagnostic: determine WHY this position is not profitable
		reason := "unknown"
		one := decimal.NewFromInt(1)
		if pos.HealthFactor.GreaterThanOrEqual(one) && !pos.HealthFactor.Equal(decimal.NewFromInt(999)) {
			reason = "hf_safe"
		} else if pos.TotalDebtUSD.IsZero() {
			reason = "no_debt_usd"
		} else if isDust {
			reason = "dust"
		} else if pos.HealthFactor.LessThan(one) {
			// HF < 1.0 but FindLiquidationOpportunity returned nil —
			// likely no balances found, prices missing, or all pairs below min profit.
			reason = "eval_nil_hf_underwater"
		}

		if isDust {
			logger.Debug("[LIQUIDATION] not_profitable (dust)",
				logger.String("borrower", pos.Address.Hex()[:14]),
				logger.String("protocol", pos.Protocol.String()),
				logger.String("chain", pos.Chain),
				logger.String("reason", reason),
			)
		} else {
			logger.Info("[LIQUIDATION] not_profitable",
				logger.String("borrower", pos.Address.Hex()[:14]),
				logger.String("protocol", pos.Protocol.String()),
				logger.String("chain", pos.Chain),
				logger.String("hf", pos.HealthFactor.StringFixed(4)),
				logger.String("debt_usd", pos.TotalDebtUSD.StringFixed(2)),
				logger.String("cooldown", cd.String()),
				logger.String("reason", reason),
			)
		}

		// Store expiry timestamp directly — check above compares time.Now().Before(expiry).
		lm.notProfitCooldownMu.Lock()
		lm.notProfitCooldown[dedupKey] = time.Now().Add(cd)
		lm.notProfitCooldownMu.Unlock()

		// For dust: also store in a separate long-cooldown set
		if isDust {
			lm.dustCooldownMu.Lock()
			lm.dustCooldown[dedupKey] = time.Now()
			lm.dustCooldownMu.Unlock()
		}

		lm.broadcastDetected(pos, "not_profitable")
		return
	}

	// Pipeline latency: record eval timing on opportunity
	opp.ScanStartedAt = scanStartAt
	opp.EvalStartedAt = evalStart

	// OPT-5: Incrementally populate oracle index — record borrower's tokens for targeted rescan
	if opp.DebtToken != (common.Address{}) || opp.CollToken != (common.Address{}) {
		var tokens []common.Address
		if opp.DebtToken != (common.Address{}) {
			tokens = append(tokens, opp.DebtToken)
		}
		if opp.CollToken != (common.Address{}) && opp.CollToken != opp.DebtToken {
			tokens = append(tokens, opp.CollToken)
		}
		lm.oracleIndex.AddBorrowerTokens(opp.Borrower, tokens)
	}

	// OPT-1: Hot cache lookup — if this borrower was precomputed, skip flash+route discovery.
	// This saves ~200-500ms for near-liquidation positions.
	hotEntry := lm.hotCache.Get(opp.Borrower, opp.Protocol)
	if hotEntry != nil && hotEntry.FlashSource != nil &&
		hotEntry.DebtToken == opp.DebtToken && hotEntry.CollToken == opp.CollToken {
		// Cache hit — apply precomputed flash + route
		opp.FlashSource = hotEntry.FlashSource.SourceID
		opp.FlashPool = hotEntry.FlashSource.Pool

		actualFlashFee := opp.RepayAmountUSD.Mul(hotEntry.FlashSource.Fee)
		profitDelta := actualFlashFee.Sub(opp.FlashFeeUSD)
		opp.FlashFeeUSD = actualFlashFee
		opp.NetProfitUSD = opp.NetProfitUSD.Sub(profitDelta)

		var minProfit decimal.Decimal
		if opp.Chain == "bsc" {
			minProfit = lm.liqCfg.BSCMinProfitDec
		} else if opp.Chain == "sonic" {
			minProfit = lm.liqCfg.SonicMinProfitDec
		} else {
			minProfit = lm.liqCfg.AvalancheMinProfitDec
		}
		if opp.NetProfitUSD.LessThan(minProfit) {
			lm.dropMinProfit.Add(1)
			lm.broadcastDetected(pos, "not_profitable")
			return
		}

		opp.ID = uuid.New().String()
		opp.BlockNumber = blockNum
		opp.HealthFactor = pos.HealthFactor

		if opp.SameToken {
			opp.DexFeeBps = 0
			opp.ExpectedOutput = new(big.Int).Set(opp.CollAmount)
		} else if hotEntry.SwapRoute != nil {
			opp.SwapRoute = hotEntry.SwapRoute
			opp.DexPool = hotEntry.SwapRoute.Hops[0].Pool
			opp.ZeroForOne = hotEntry.SwapRoute.Hops[0].ZeroForOne
			opp.DexFeeBps = hotEntry.SwapRoute.Hops[0].FeeBps
			adjusted := lm.adjustRepayForLiquidity(opp, hotEntry.SwapRoute)
			if adjusted == nil {
				lm.dropSizing.Add(1)
				lm.broadcastDetected(pos, "sizing_fail")
				return
			}
			opp = adjusted
		}

		// OPT-SKIP-SIM: If prebuilt calldata is fresh (<3s) and HF < 1.05, mark SkipSim
		if hotEntry.PrebuiltCalldata != nil &&
			time.Since(hotEntry.PrebuiltAt) < 3*time.Second &&
			pos.HealthFactor.LessThan(decimal.NewFromFloat(1.05)) {
			opp.SkipSim = true
			opp.PrebuiltCalldata = hotEntry.PrebuiltCalldata
			opp.PrebuiltGasLimit = hotEntry.PrebuiltGasLimit
			logger.Info("[LIQUIDATION] HOT-CACHE HIT + SKIP-SIM — instant execution path",
				logger.String("borrower", opp.Borrower.Hex()[:10]),
				logger.String("protocol", opp.Protocol.String()),
				logger.String("net_profit", opp.NetProfitUSD.StringFixed(2)),
				logger.String("hf", pos.HealthFactor.StringFixed(4)),
			)
		} else {
			logger.Info("[LIQUIDATION] HOT-CACHE HIT — skipped flash+route discovery",
				logger.String("borrower", opp.Borrower.Hex()[:10]),
				logger.String("protocol", opp.Protocol.String()),
				logger.String("net_profit", opp.NetProfitUSD.StringFixed(2)),
			)
		}

		lm.queueOpportunity(pos, opp)
		return
	}

	// Pre-execution flash loan validation:
	// Check if this debt token was recently confirmed unavailable from any flash source
	if lastCheck, ok := lm.noFlashTokens.Load(opp.DebtToken); ok {
		if time.Since(lastCheck.(time.Time)) < 1*time.Hour {
			lm.dropFlashCache.Add(1)
			lm.broadcastDetected(pos, "no_flash")
			return
		}
		lm.noFlashTokens.Delete(opp.DebtToken) // Cache expired, retry
	}

	// Collateral validation (before parallel fetch)
	if !opp.SameToken && (opp.CollAmount == nil || opp.CollAmount.Sign() <= 0) {
		lm.dropCollNil.Add(1)
		lm.broadcastDetected(pos, "no_collateral")
		return
	}

	// Assign ID early — adjustRepayForLiquidity uses opp.ID[:8] for logging
	opp.ID = uuid.New().String()
	opp.BlockNumber = blockNum
	opp.HealthFactor = pos.HealthFactor

	// OPT-3: Parallel pipeline — run findFlashLoanSource and
	// findBestSwapRouteBatched concurrently via errgroup.
	// Both depend only on FindLiquidationOpportunity output (debt/coll tokens).
	// Saves max(flash, route) instead of flash+route = ~100-500ms.

	// Pipeline latency: flash+route start
	opp.FlashRouteAt = time.Now()

	var flashSource *FlashLoanSource
	var swapRoute *SwapRoute

	eg, egCtx := errgroup.WithContext(lm.ctx)

	// Goroutine 1: Flash loan source lookup
	eg.Go(func() error {
		src, err := lm.findFlashLoanSource(egCtx, opp.DebtToken, opp.Chain, opp.RepayAmount)
		if err != nil {
			return fmt.Errorf("flash: %w", err)
		}
		flashSource = src
		return nil
	})

	// Goroutine 2: Swap route discovery (skip for same-token liquidations)
	// OPT-8: uses warm route cache — 0 RPC on cache hit, fallback to batched Multicall3
	if !opp.SameToken {
		routeBlock := blockNum
		eg.Go(func() error {
			client, hasClient := lm.getChainClient(opp.Chain)
			if !hasClient {
				return nil // No client → swapRoute stays nil, handled below
			}
			route, err := lm.findBestSwapRouteWithCache(egCtx, client, opp.Chain, opp.CollToken, opp.DebtToken, opp.CollAmount, routeBlock)
			if err != nil {
				return fmt.Errorf("route: %w", err)
			}
			swapRoute = route
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		// Distinguish flash vs route failures for accurate counter tracking
		errMsg := err.Error()
		if strings.HasPrefix(errMsg, "flash:") {
			lm.dropNoFlash.Add(1)
			lm.noFlashTokens.Store(opp.DebtToken, time.Now())
			lm.broadcastDetected(pos, "no_flash")
		} else {
			lm.dropNoRoute.Add(1)
			lm.broadcastDetected(pos, "no_route")
		}
		return
	}

	// Apply flash source results
	opp.FlashSource = flashSource.SourceID
	opp.FlashPool = flashSource.Pool

	// Recalculate net profit with actual flash fee (may differ from estimate)
	actualFlashFee := opp.RepayAmountUSD.Mul(flashSource.Fee)
	profitDelta := actualFlashFee.Sub(opp.FlashFeeUSD)
	opp.FlashFeeUSD = actualFlashFee
	opp.NetProfitUSD = opp.NetProfitUSD.Sub(profitDelta)

	// Check min profit threshold
	var minProfit decimal.Decimal
	if opp.Chain == "bsc" {
		minProfit = lm.liqCfg.BSCMinProfitDec
	} else if opp.Chain == "sonic" {
		minProfit = lm.liqCfg.SonicMinProfitDec
	} else {
		minProfit = lm.liqCfg.AvalancheMinProfitDec
	}

	if opp.NetProfitUSD.LessThan(minProfit) {
		lm.dropMinProfit.Add(1)
		lm.broadcastDetected(pos, "not_profitable")
		return
	}

	// Apply swap route results
	if opp.SameToken {
		// DexPool stays zero address — contract detects collateral==debt and skips swap
		opp.DexFeeBps = 0
		opp.ExpectedOutput = new(big.Int).Set(opp.CollAmount) // collateral IS debt token
	} else if swapRoute != nil {
		opp.SwapRoute = swapRoute
		opp.DexPool = swapRoute.Hops[0].Pool
		opp.ZeroForOne = swapRoute.Hops[0].ZeroForOne
		opp.DexFeeBps = swapRoute.Hops[0].FeeBps

		// Smart repay sizing — reduce repay if collateral exceeds pool liquidity
		adjusted := lm.adjustRepayForLiquidity(opp, swapRoute)
		if adjusted == nil {
			lm.dropSizing.Add(1)
			lm.broadcastDetected(pos, "sizing_fail")
			return
		}
		opp = adjusted
	}

	lm.queueOpportunity(pos, opp)
}

// queueOpportunity logs and sends the opportunity to the execution channel.
// Extracted as a method so both the hot-cache path and the regular path can use it.
func (lm *LiquidationMonitor) queueOpportunity(pos *BorrowerPosition, opp *LiquidationOpportunity) {
	flashLabel := "aave_v3"
	switch opp.FlashSource {
	case LiqFlashAAVEV2:
		flashLabel = "aave_v2"
	case LiqFlashDEXV2:
		flashLabel = "dex_v2"
	case LiqFlashPCSV3:
		flashLabel = "pcs_v3"
	case LiqFlashBalancer:
		flashLabel = "balancer"
	}

	logger.Info("[LIQUIDATION] OPPORTUNITY DETECTED",
		logger.String("id", opp.ID[:8]),
		logger.String("borrower", opp.Borrower.Hex()[:10]),
		logger.String("protocol", opp.Protocol.String()),
		logger.String("chain", opp.Chain),
		logger.String("debt", opp.DebtSymbol),
		logger.String("collateral", opp.CollSymbol),
		logger.String("repay_usd", opp.RepayAmountUSD.StringFixed(2)),
		logger.String("net_profit", opp.NetProfitUSD.StringFixed(2)),
		logger.String("flash_source", flashLabel),
		logger.String("flash_fee_usd", opp.FlashFeeUSD.StringFixed(4)),
		logger.String("hf", opp.HealthFactor.StringFixed(4)),
	)

	// Attach Pyth VAA data for Sonic opportunities (atomic oracle update bundling)
	if opp.Chain == "sonic" && lm.pythClient != nil {
		if vaa := lm.pythClient.GetLatestUpdateData(); len(vaa) > 0 {
			opp.PythUpdateData = [][]byte{vaa}
		}
	}

	opp.QueuedAt = time.Now()
	lm.passToExec.Add(1)
	lm.broadcastDetected(pos, "queued")
	select {
	case lm.oppChan <- opp:
		// Broadcast opportunity to dashboard
		lm.broadcastWS("liquidation_opportunity", oppToDTO(opp))
	default:
		logger.Warn("[LIQUIDATION] Opportunity channel full, dropping")
	}
}

// executionLoop processes opportunities from the channel.
// MEV-OPT: Non-blocking — each execution runs in a goroutine with per-chain semaphore.
// Old design: executionLoop blocked on waitForReceipt (up to 60s), missing new opportunities.
// New design: dispatch immediately, limit 3 concurrent TX per chain to avoid nonce collisions.
func (lm *LiquidationMonitor) executionLoop() {
	for {
		select {
		case <-lm.ctx.Done():
			return
		case opp := <-lm.oppChan:
			opp.ExecPickedAt = time.Now()
			// Per-chain circuit breaker check
			if lm.cbIsOpen(opp.Chain) {
				logger.Info("[LIQUIDATION] Circuit breaker open, dropping",
					logger.String("chain", opp.Chain),
					logger.String("id", opp.ID[:8]),
					logger.String("borrower", opp.Borrower.Hex()[:10]),
					logger.String("net_profit", opp.NetProfitUSD.StringFixed(2)))
				// Apply speculative cooldown so this borrower doesn't spam the queue
				if opp.Speculative {
					lm.applyCooldownOnDrop(opp)
				}
				continue
			}

			// Stale check (3 blocks on BSC/Sonic = ~1.35s, 6 blocks on Avalanche = ~12s)
			maxAge := uint64(3)
			if opp.Chain == "avalanche" {
				maxAge = 6
			} else if opp.Chain == "sonic" {
				maxAge = 3 // Sonic ~0.5s blocks, 3 blocks = ~1.5s
			}
			currentBlock := lm.getCurrentBlock(opp.Chain)
			// Guard against uint64 underflow (opp.BlockNumber > currentBlock wraps to huge number)
			if currentBlock > 0 && opp.BlockNumber <= currentBlock && currentBlock-opp.BlockNumber > maxAge {
				logger.Info("[LIQUIDATION] Stale opportunity, dropping",
					logger.String("id", opp.ID[:8]),
					logger.String("borrower", opp.Borrower.Hex()[:10]),
					logger.String("chain", opp.Chain),
					logger.String("net_profit", opp.NetProfitUSD.StringFixed(2)),
					logger.Uint64("detected_block", opp.BlockNumber),
					logger.Uint64("current_block", currentBlock),
					logger.Uint64("age_blocks", currentBlock-opp.BlockNumber))
				// Apply cooldown so stale zombie borrowers don't re-enter queue every scan cycle
				lm.applyCooldownOnDrop(opp)
				continue
			}

			// Pick shared per-chain semaphore (initialized once in Start)
			sem := lm.bscExecSem
			if opp.Chain == "avalanche" {
				sem = lm.avaxExecSem
			} else if opp.Chain == "sonic" {
				sem = lm.sonicExecSem
			}

			// Non-blocking dispatch: try to acquire semaphore, skip if full
			select {
			case sem <- struct{}{}:
				go func(o *LiquidationOpportunity) {
					defer func() { <-sem }()
					defer func() {
						if r := recover(); r != nil {
							logger.Error("[LIQUIDATION] Panic in executionLoop goroutine",
								logger.String("id", o.ID[:8]),
								logger.String("panic", fmt.Sprintf("%v", r)))
						}
					}()
					lm.executeAndProcess(o)
				}(opp)
			default:
				logger.Info("[LIQUIDATION] Execution semaphore full, dropping",
					logger.String("id", opp.ID[:8]),
					logger.String("borrower", opp.Borrower.Hex()[:10]),
					logger.String("chain", opp.Chain),
					logger.String("net_profit", opp.NetProfitUSD.StringFixed(2)))
				// Apply cooldown so this borrower doesn't clog the queue while semaphore is busy
				lm.applyCooldownOnDrop(opp)
			}
		}
	}
}

// applyCooldownOnDrop applies speculative preflight cooldown when an opportunity
// is dropped (stale, semaphore full, circuit breaker). This prevents zombie borrowers
// — positions that repeatedly generate opportunities but are never actually liquidatable —
// from clogging the queue every scan cycle.
// Uses escalation: each consecutive drop doubles the cooldown (60s → 120s → 240s, max 5min).
// Oracle events clear both the cooldown and the counter via clearNotProfitCooldown().
func (lm *LiquidationMonitor) applyCooldownOnDrop(opp *LiquidationOpportunity) {
	dedupKey := liqOppKey{borrower: opp.Borrower, protocol: opp.Protocol}
	lm.specPreflightCooldownMu.Lock()
	lm.specPreflightDropCount[dedupKey]++
	lm.specPreflightCooldown[dedupKey] = time.Now()
	lm.specPreflightCooldownMu.Unlock()
}

// executeAndProcess runs executeLiquidation and processes the result.
// Separated from executionLoop to run in a goroutine (non-blocking).
func (lm *LiquidationMonitor) executeAndProcess(opp *LiquidationOpportunity) {
	result, err := lm.executeLiquidation(lm.ctx, opp)
	if err != nil {
		// Speculative: HF was between 1.0 and threshold — revert is expected.
		// Don't penalize circuit breaker, use short cooldown (2s), keep retrying.
		if opp.Speculative {
			logger.Info("[LIQUIDATION] Speculative attempt reverted (expected)",
				logger.String("id", opp.ID[:8]),
				logger.String("borrower", opp.Borrower.Hex()[:10]),
				logger.String("chain", opp.Chain),
				logger.String("hf", opp.HealthFactor.StringFixed(4)),
				logger.Int64("detect_to_preflight_ms", time.Since(opp.QueuedAt).Milliseconds()),
				logger.Err(err))
			dedupKey := liqOppKey{borrower: opp.Borrower, protocol: opp.Protocol}
			// HF < 1.0 means the borrower WAS underwater at scan time but shortfall
			// flipped to 0 at evaluate/simulate. Use short fixed cooldown (5s) —
			// the position is genuinely near liquidation and may become executable
			// on the next oracle update. Don't escalate like true speculative (HF > 1.0).
			if opp.HealthFactor.LessThan(decimal.NewFromInt(1)) {
				lm.notProfitCooldownMu.Lock()
				lm.notProfitCooldown[dedupKey] = time.Now().Add(5 * time.Second)
				lm.notProfitCooldownMu.Unlock()
			} else {
				// True speculative (HF > 1.0): escalating cooldown to prevent spam
				lm.specPreflightCooldownMu.Lock()
				lm.specPreflightDropCount[dedupKey]++
				lm.specPreflightCooldown[dedupKey] = time.Now()
				lm.specPreflightCooldownMu.Unlock()
			}
			// No cbRecordFail, no totalReverts — this is normal for speculative
			return
		}
		// OPT-SKIP-SIM: Don't penalize circuit breaker for skip-sim errors
		if opp.SkipSim {
			logger.Warn("[LIQUIDATION] Skip-sim execution error (not penalized)",
				logger.String("id", opp.ID[:8]),
				logger.String("borrower", opp.Borrower.Hex()[:10]),
				logger.String("chain", opp.Chain),
				logger.Err(err))
			lm.totalSkipSimReverts.Add(1)
		} else {
			logger.Error("[LIQUIDATION] Execution failed",
				logger.String("id", opp.ID[:8]),
				logger.String("borrower", opp.Borrower.Hex()[:10]),
				logger.String("protocol", opp.Protocol.String()),
				logger.String("chain", opp.Chain),
				logger.String("expected_profit", opp.NetProfitUSD.StringFixed(2)),
				logger.Err(err))
			lm.cbRecordFail(opp.Chain)
			lm.totalReverts.Add(1)
		}
		return
	}

	// Store result in history + broadcast to dashboard
	lm.addExecHistory(result)
	lm.broadcastWS("liquidation_result", resultToDTO(result))

	if result.Success {
		lm.cbRecordSuccess(opp.Chain)
		lm.totalExecuted.Add(1)
		profitCents := result.ProfitActual.Mul(decimal.NewFromInt(100)).IntPart()
		lm.totalProfitCents.Add(profitCents)
		lm.sendAlert("info", fmt.Sprintf("[LIQUIDATION] SUCCESS %s borrower=%s profit=$%s tx=%s",
			opp.Protocol, opp.Borrower.Hex()[:10], result.ProfitActual.StringFixed(2), result.TxHash.Hex()[:14]))

		// Auto-withdraw profit from contract to EOA
		go func(o *LiquidationOpportunity, r *LiquidationResult) {
			defer func() {
				if rv := recover(); rv != nil {
					logger.Error("[LIQUIDATION] Panic in autoWithdraw",
						logger.String("id", o.ID[:8]),
						logger.String("panic", fmt.Sprintf("%v", rv)))
				}
			}()
			lm.autoWithdrawAfterLiquidation(lm.ctx, o, r)
		}(opp, result)
	} else {
		// OPT-SKIP-SIM: Don't penalize circuit breaker for skip-sim TX reverts
		if opp.SkipSim {
			lm.totalSkipSimReverts.Add(1)
			logger.Warn("[LIQUIDATION] Skip-sim TX reverted (not penalized)",
				logger.String("id", opp.ID[:8]),
				logger.String("tx_hash", result.TxHash.Hex()),
				logger.String("borrower", opp.Borrower.Hex()[:10]),
				logger.Uint64("gas_used", result.GasUsed))
		} else {
			lm.cbRecordFail(opp.Chain)
			lm.totalReverts.Add(1)
			logger.Warn("[LIQUIDATION] TX reverted",
				logger.String("id", opp.ID[:8]),
				logger.String("tx_hash", result.TxHash.Hex()),
				logger.String("protocol", opp.Protocol.String()),
				logger.String("borrower", opp.Borrower.Hex()[:10]),
				logger.String("error", result.Error),
				logger.Uint64("gas_used", result.GasUsed))
		}
	}
}

// loadBootstrapBorrowers loads pre-scanned borrower addresses from JSON files.
// These files contain ALL historical Aave V3 borrowers discovered via archive RPC.
// This fixes the coverage gap on pruned nodes (BSC) where event lookback is limited.
// Lightweight: just reads a JSON array of addresses — no RPC calls.
func (lm *LiquidationMonitor) loadBootstrapBorrowers() {
	type bootstrapFile struct {
		path     string
		protocol LendingProtocol
		chain    string
		store    *BorrowerMap
	}

	files := []bootstrapFile{
		{"data/bsc_aave_borrowers.json", ProtocolAaveV3OfficialBSC, "bsc", lm.bscBorrowers},
		{"data/avalanche_aave_borrowers.json", ProtocolAaveV3, "avalanche", lm.avaxBorrowers},
	}

	type bootstrapData struct {
		Borrowers []string `json:"borrowers"`
		Count     int      `json:"count"`
	}

	for _, f := range files {
		raw, err := os.ReadFile(f.path)
		if err != nil {
			// File doesn't exist yet — skip silently
			continue
		}
		var data bootstrapData
		if err := json.Unmarshal(raw, &data); err != nil {
			logger.Warn("[LIQUIDATION] Bootstrap file parse error",
				logger.String("file", f.path), logger.String("error", err.Error()))
			continue
		}
		loaded := 0
		for _, addrStr := range data.Borrowers {
			addr := common.HexToAddress(addrStr)
			f.store.Set(addr, &BorrowerPosition{
				Address:  addr,
				Protocol: f.protocol,
				Chain:    f.chain,
				Tier:     BorrowerTierCold,
			})
			loaded++
		}
		logger.Info("[LIQUIDATION] Bootstrap borrowers loaded",
			logger.String("chain", f.chain),
			logger.Int("loaded", loaded),
			logger.String("file", f.path))
	}
}

// loadHistoricalBorrowers seeds borrower lists from past events.
// ALL protocols load in PARALLEL — each chain independently.
func (lm *LiquidationMonitor) loadHistoricalBorrowers() {
	// Step 0: Load bootstrap files first (instant, no RPC).
	// These cover ALL historical borrowers from archive RPC scans.
	lm.loadBootstrapBorrowers()
	bscLookback := lm.liqCfg.BSCHistoricalLookbackBlocks
	if bscLookback == 0 {
		bscLookback = 10_000_000
	}
	avaxLookback := lm.liqCfg.AvalancheHistoricalLookbackBlocks
	if avaxLookback == 0 {
		avaxLookback = 5_000_000
	}
	sonicLookback := lm.liqCfg.SonicHistoricalLookbackBlocks
	if sonicLookback == 0 {
		sonicLookback = 10_000_000
	}

	// Helper: get (startBlock, currentBlock) for a chain
	getBlockRange := func(chain string, lookback uint64) (uint64, uint64, bool) {
		client, ok := lm.getChainClient(chain)
		if !ok || client == nil {
			return 0, 0, false
		}
		ethClient, err := client.GetClient()
		if err != nil {
			return 0, 0, false
		}
		current, err := ethClient.BlockNumber(lm.ctx)
		if err != nil {
			return 0, 0, false
		}
		start := current - lookback
		if current < lookback {
			start = 0
		}
		return start, current, true
	}

	type loadJob struct {
		name   string
		loader func()
	}

	var jobs []loadJob

	// BSC jobs
	if lm.venusMonitor != nil {
		jobs = append(jobs, loadJob{"venus", func() {
			start, end, ok := getBlockRange("bsc", bscLookback)
			if !ok {
				return
			}
			addrs, err := lm.venusMonitor.LoadHistoricalBorrowers(lm.ctx, start, end, lm.liqCfg.MaxTrackedBorrowers/2)
			if err != nil {
				return
			}
			for _, addr := range addrs {
				lm.bscBorrowers.Set(addr, &BorrowerPosition{Address: addr, Protocol: ProtocolVenus, Chain: "bsc", Tier: BorrowerTierCold})
			}
		}})
	}
	if lm.bscAaveOfficialMonitor != nil {
		jobs = append(jobs, loadJob{"bsc_aave_official", func() {
			start, end, ok := getBlockRange("bsc", bscLookback)
			if !ok {
				return
			}
			addrs, err := lm.bscAaveOfficialMonitor.LoadHistoricalBorrowers(lm.ctx, start, end, lm.liqCfg.MaxTrackedBorrowers/4)
			if err != nil {
				return
			}
			for _, addr := range addrs {
				if lm.bscBorrowers.Get(addr) == nil {
					lm.bscBorrowers.Set(addr, &BorrowerPosition{Address: addr, Protocol: ProtocolAaveV3OfficialBSC, Chain: "bsc", Tier: BorrowerTierCold})
				}
			}
		}})
	}
	if lm.bscAaveMonitor != nil {
		jobs = append(jobs, loadJob{"bsc_aave_fork", func() {
			start, end, ok := getBlockRange("bsc", bscLookback)
			if !ok {
				return
			}
			addrs, err := lm.bscAaveMonitor.LoadHistoricalBorrowers(lm.ctx, start, end, lm.liqCfg.MaxTrackedBorrowers/4)
			if err != nil {
				return
			}
			for _, addr := range addrs {
				if lm.bscBorrowers.Get(addr) == nil {
					lm.bscBorrowers.Set(addr, &BorrowerPosition{Address: addr, Protocol: ProtocolAaveV3BSC, Chain: "bsc", Tier: BorrowerTierCold})
				}
			}
		}})
	}

	// Avalanche jobs
	if lm.aaveMonitor != nil {
		jobs = append(jobs, loadJob{"avax_aave", func() {
			start, end, ok := getBlockRange("avalanche", avaxLookback)
			if !ok {
				return
			}
			addrs, err := lm.aaveMonitor.LoadHistoricalBorrowers(lm.ctx, start, end, lm.liqCfg.MaxTrackedBorrowers/2)
			if err != nil {
				return
			}
			for _, addr := range addrs {
				lm.avaxBorrowers.Set(addr, &BorrowerPosition{Address: addr, Protocol: ProtocolAaveV3, Chain: "avalanche", Tier: BorrowerTierCold})
			}
		}})
	}
	if lm.benqiMonitor != nil {
		jobs = append(jobs, loadJob{"benqi", func() {
			start, end, ok := getBlockRange("avalanche", avaxLookback)
			if !ok {
				return
			}
			addrs, err := lm.benqiMonitor.LoadHistoricalBorrowers(lm.ctx, start, end, lm.liqCfg.MaxTrackedBorrowers/4)
			if err != nil {
				return
			}
			for _, addr := range addrs {
				if lm.avaxBorrowers.Get(addr) == nil {
					lm.avaxBorrowers.Set(addr, &BorrowerPosition{Address: addr, Protocol: ProtocolBenqi, Chain: "avalanche", Tier: BorrowerTierCold})
				}
			}
		}})
	}
	if lm.bankerJoeMonitor != nil {
		jobs = append(jobs, loadJob{"banker_joe", func() {
			start, end, ok := getBlockRange("avalanche", avaxLookback)
			if !ok {
				return
			}
			addrs, err := lm.bankerJoeMonitor.LoadHistoricalBorrowers(lm.ctx, start, end, lm.liqCfg.MaxTrackedBorrowers/8)
			if err != nil {
				return
			}
			for _, addr := range addrs {
				if lm.avaxBorrowers.Get(addr) == nil {
					lm.avaxBorrowers.Set(addr, &BorrowerPosition{Address: addr, Protocol: ProtocolBankerJoe, Chain: "avalanche", Tier: BorrowerTierCold})
				}
			}
		}})
	}

	// Sonic jobs
	if lm.sonicAaveMonitor != nil {
		jobs = append(jobs, loadJob{"sonic_aave", func() {
			start, end, ok := getBlockRange("sonic", sonicLookback)
			if !ok {
				return
			}
			addrs, err := lm.sonicAaveMonitor.LoadHistoricalBorrowers(lm.ctx, start, end, lm.liqCfg.MaxTrackedBorrowers/2)
			if err != nil {
				return
			}
			for _, addr := range addrs {
				lm.sonicBorrowers.Set(addr, &BorrowerPosition{Address: addr, Protocol: ProtocolAaveV3Sonic, Chain: "sonic", Tier: BorrowerTierCold})
			}
		}})
	}

	// Run ALL jobs in parallel
	loadStart := time.Now()
	var eg errgroup.Group
	for _, j := range jobs {
		j := j
		eg.Go(func() error {
			jobStart := time.Now()
			j.loader()
			logger.Info("[LIQUIDATION] Historical load complete",
				logger.String("protocol", j.name),
				logger.String("elapsed", time.Since(jobStart).String()),
			)
			return nil
		})
	}
	_ = eg.Wait()

	logger.Info("[LIQUIDATION] All historical borrowers loaded (parallel)",
		logger.String("total_elapsed", time.Since(loadStart).String()),
		logger.Int("bsc", lm.bscBorrowers.Len()),
		logger.Int("avax", lm.avaxBorrowers.Len()),
		logger.Int("sonic", lm.sonicBorrowers.Len()),
	)

	close(lm.historicalLoadDone)
}

// refreshGasPriceLoop caches SuggestGasPrice/SuggestGasTipCap per block.
// OPT-6: Eliminates 10-50ms RPC call per liquidation TX.
// OPT-1: Hot-List Precomputation

// refreshHotCacheLoop periodically precomputes flash+route for near-liquidation borrowers.
// For borrowers with HF < 1.10, we cache:
// - Flash loan source (pool + fee)
// - Best swap route (pools + reserves)
// When an oracle update triggers a rescan, evaluateAndQueue can skip flash+route
// discovery and use cached data (0 RPC for those steps).
func (lm *LiquidationMonitor) refreshHotCacheLoop(chain string) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("[LIQUIDATION] refreshHotCacheLoop panic",
				logger.String("chain", chain),
				logger.Any("panic", r),
			)
		}
	}()

	// Block interval for hot cache refresh
	var refreshInterval uint64
	if chain == "bsc" {
		refreshInterval = 5 // ~2.5s
	} else if chain == "sonic" {
		refreshInterval = 2 // ~1s (Sonic fast blocks)
	} else {
		refreshInterval = 1 // Avalanche: every block (~2s) for faster HOT reaction
	}

	var lastRefreshedBlock uint64
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	hotThreshold := decimal.NewFromFloat(1.10)

	for {
		select {
		case <-lm.ctx.Done():
			return
		case <-ticker.C:
		}

		currentBlock := lm.gasCache.getBlock(chain)
		if currentBlock == 0 || currentBlock-lastRefreshedBlock < refreshInterval {
			continue
		}

		var borrowers *BorrowerMap
		if chain == "bsc" {
			borrowers = lm.bscBorrowers
		} else if chain == "sonic" {
			borrowers = lm.sonicBorrowers
		} else {
			borrowers = lm.avaxBorrowers
		}

		// Get HOT tier borrowers (HF < 1.10)
		hotAddrs := borrowers.GetByTier(BorrowerTierHot)
		refreshed := 0

		for _, addr := range hotAddrs {
			pos := borrowers.Get(addr)
			if pos == nil || pos.HealthFactor.GreaterThan(hotThreshold) {
				continue
			}

			if lm.precomputeHotEntry(pos, chain, currentBlock) {
				refreshed++
			}
		}

		// Also refresh existing cached entries (they may have been promoted from WARM)
		// Filter by chain to avoid deleting entries belonging to other chains.
		hfColdThreshold := lm.liqCfg.HFColdDec
		if hfColdThreshold.IsZero() {
			hfColdThreshold = decimal.RequireFromString("1.20") // safe fallback
		}
		for _, key := range lm.hotCache.AllKeys() {
			if key.protocol.Chain() != chain {
				continue // Skip entries belonging to other chains
			}
			pos := borrowers.Get(key.borrower)
			if pos == nil {
				// Borrower removed, clean cache
				lm.hotCache.Delete(key.borrower, key.protocol)
				continue
			}
			// If HF went above 1.20, remove from hot cache
			if pos.HealthFactor.GreaterThan(hfColdThreshold) {
				lm.hotCache.Delete(key.borrower, key.protocol)
			}
		}

		lastRefreshedBlock = currentBlock
		if refreshed > 0 {
			logger.Debug("[LIQUIDATION] Hot cache refreshed",
				logger.String("chain", chain),
				logger.Int("refreshed", refreshed),
				logger.Int("cached_total", lm.hotCache.Len()),
				logger.Uint64("block", currentBlock),
			)
		}
	}
}

// precomputeHotEntry pre-evaluates a near-liquidation borrower's flash source and swap route.
func (lm *LiquidationMonitor) precomputeHotEntry(pos *BorrowerPosition, chain string, blockNum uint64) bool {
	// Try to find liquidation opportunity (determines best debt/coll pair)
	var opp *LiquidationOpportunity
	var err error

	var maxRepay decimal.Decimal
	if chain == "bsc" {
		maxRepay = lm.liqCfg.BSCMaxRepayDec
	} else if chain == "sonic" {
		maxRepay = lm.liqCfg.SonicMaxRepayDec
	} else {
		maxRepay = lm.liqCfg.AvalancheMaxRepayDec
	}

	switch pos.Protocol {
	case ProtocolVenus:
		if lm.venusMonitor != nil {
			opp, err = lm.venusMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, maxRepay)
		}
	case ProtocolAaveV3OfficialBSC:
		if lm.bscAaveOfficialMonitor != nil {
			opp, err = lm.bscAaveOfficialMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, maxRepay)
		}
	case ProtocolAaveV3BSC:
		if lm.bscAaveMonitor != nil {
			opp, err = lm.bscAaveMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, maxRepay)
		}
	case ProtocolAaveV3:
		if lm.aaveMonitor != nil {
			opp, err = lm.aaveMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, maxRepay)
		}
	case ProtocolBenqi:
		if lm.benqiMonitor != nil {
			opp, err = lm.benqiMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, maxRepay)
		}
	case ProtocolBankerJoe:
		if lm.bankerJoeMonitor != nil {
			opp, err = lm.bankerJoeMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, maxRepay)
		}
	case ProtocolAaveV3Sonic:
		if lm.sonicAaveMonitor != nil {
			opp, err = lm.sonicAaveMonitor.FindLiquidationOpportunity(lm.ctx, pos.Address, maxRepay)
		}
	case ProtocolSiloV2Sonic:
		// TODO: implement SiloV2Monitor
	}

	if err != nil || opp == nil {
		return false
	}

	entry := &HotCacheEntry{
		DebtToken:          opp.DebtToken,
		CollToken:          opp.CollToken,
		DebtMarket:         opp.DebtMarket,
		CollMarket:         opp.CollMarket,
		DebtSymbol:         opp.DebtSymbol,
		CollSymbol:         opp.CollSymbol,
		DebtDecimals:       opp.DebtDecimals,
		CollDecimals:       opp.CollDecimals,
		SameToken:          opp.SameToken,
		Protocol:           pos.Protocol,
		RepayAmountUSD:     opp.RepayAmountUSD,
		NetProfitUSD:       opp.NetProfitUSD,
		FlashFeeUSD:        opp.FlashFeeUSD,
		GasCostUSD:         opp.GasCostUSD,
		CollAmountUSD:      opp.CollAmountUSD,
		HealthFactor:       pos.HealthFactor,
		LiquidationBonus:   opp.LiquidationBonus,
		LastRefreshedBlock: blockNum,
		LastRefreshedAt:    time.Now(),
	}
	if opp.CollAmount != nil {
		entry.CollAmount = new(big.Int).Set(opp.CollAmount)
	}

	// Precompute flash loan source
	if lastCheck, ok := lm.noFlashTokens.Load(opp.DebtToken); ok {
		if time.Since(lastCheck.(time.Time)) < 1*time.Hour {
			return false // No flash source available
		}
	}
	flashSource, flashErr := lm.findFlashLoanSource(lm.ctx, opp.DebtToken, chain, opp.RepayAmount)
	if flashErr != nil {
		return false
	}
	entry.FlashSource = flashSource

	// Precompute swap route (skip for same-token)
	if !opp.SameToken && opp.CollAmount != nil && opp.CollAmount.Sign() > 0 {
		client, hasClient := lm.getChainClient(chain)
		if hasClient {
			route, routeErr := lm.findBestSwapRouteWithCache(lm.ctx, client, chain, opp.CollToken, opp.DebtToken, opp.CollAmount, blockNum)
			if routeErr == nil {
				entry.SwapRoute = route
			}
		}
	}

	// OPT-SKIP-SIM: Build prebuilt calldata for HOT positions (HF < 1.05)
	if pos.HealthFactor.LessThan(decimal.NewFromFloat(1.05)) {
		calldata, gasLimit, methodName := lm.buildPrebuiltCalldata(opp, entry)
		if calldata != nil {
			entry.PrebuiltCalldata = calldata
			entry.PrebuiltGasLimit = gasLimit
			entry.PrebuiltMethodName = methodName
			entry.PrebuiltAt = time.Now()
			entry.PrebuiltRepayAmt = new(big.Int).Set(opp.RepayAmount)
			logger.Debug("[LIQUIDATION] Prebuilt calldata for HOT position",
				logger.String("borrower", pos.Address.Hex()[:10]),
				logger.String("chain", chain),
				logger.String("method", methodName),
			)
		}
	}

	lm.hotCache.Set(pos.Address, pos.Protocol, entry)
	return true
}

// buildPrebuiltCalldata builds ABI-packed calldata for a liquidation opportunity.
// Used by precomputeHotEntry for HOT positions (HF < 1.05) to enable skip-sim execution.
// Returns (calldata, gasLimit, methodName) or (nil, 0, "") on error.
func (lm *LiquidationMonitor) buildPrebuiltCalldata(opp *LiquidationOpportunity, entry *HotCacheEntry) ([]byte, uint64, string) {
	if entry.FlashSource == nil {
		return nil, 0, ""
	}

	protocolID := liqProtocolID(opp.Protocol)
	minProfit := new(big.Int).Div(opp.RepayAmount, big.NewInt(1000)) // 0.1% of repay
	// Use far-future deadline — freshness is enforced by PrebuiltAt check (3s) in evaluateAndQueue.
	// This prevents reverts from expired deadline when calldata is used shortly after build.
	deadline := big.NewInt(time.Now().Add(30 * time.Minute).Unix())

	// Determine single-hop V3
	singleHopV3 := entry.SwapRoute != nil && !entry.SwapRoute.IsMultiHop &&
		len(entry.SwapRoute.Hops) == 1 && entry.SwapRoute.Hops[0].IsV3

	dexFeeBps := new(big.Int).SetUint64(opp.DexFeeBps)
	dexPool := opp.DexPool
	zeroForOne := opp.ZeroForOne

	if entry.SwapRoute != nil && len(entry.SwapRoute.Hops) > 0 {
		dexPool = entry.SwapRoute.Hops[0].Pool
		zeroForOne = entry.SwapRoute.Hops[0].ZeroForOne
		dexFeeBps = new(big.Int).SetUint64(entry.SwapRoute.Hops[0].FeeBps)
	}

	if singleHopV3 {
		dexFeeBps = new(big.Int).SetUint64(1_000_000 + uint64(entry.SwapRoute.Hops[0].V3Fee))
	}

	params := LiquidationParamsInput{
		Protocol:             protocolID,
		Borrower:             opp.Borrower,
		DebtToken:            opp.DebtToken,
		DebtMarket:           opp.DebtMarket,
		RepayAmount:          opp.RepayAmount,
		CollateralMarket:     opp.CollMarket,
		CollateralToken:      opp.CollToken,
		DexPool:              dexPool,
		CollateralZeroForOne: zeroForOne,
		DexFeeBps:            dexFeeBps,
		MinProfit:            minProfit,
		Deadline:             deadline,
		FlashSource:          entry.FlashSource.SourceID,
		FlashPool:            entry.FlashSource.Pool,
	}

	var calldata []byte
	var err error
	methodName := "executeLiquidation"

	if entry.SwapRoute != nil && entry.SwapRoute.IsMultiHop {
		methodName = "executeLiquidationMultiHop"
		swapPath := make([]common.Address, 0, len(entry.SwapRoute.Hops)+1)
		swapPools := make([]common.Address, 0, len(entry.SwapRoute.Hops))
		swapFees := make([]*big.Int, 0, len(entry.SwapRoute.Hops))
		swapIsV3 := make([]bool, 0, len(entry.SwapRoute.Hops))

		for i, hop := range entry.SwapRoute.Hops {
			if i == 0 {
				swapPath = append(swapPath, hop.TokenIn)
			}
			swapPath = append(swapPath, hop.TokenOut)
			swapPools = append(swapPools, hop.Pool)
			swapFees = append(swapFees, new(big.Int).SetUint64(hop.FeeBps))
			swapIsV3 = append(swapIsV3, hop.IsV3)
		}

		calldata, err = lm.liquidationBotABI.Pack("executeLiquidationMultiHop",
			params, swapPath, swapPools, swapFees, swapIsV3)
	} else if opp.SameToken {
		calldata, err = lm.liquidationBotABI.Pack("executeLiquidation", params)
	} else {
		calldata, err = lm.liquidationBotABI.Pack("executeLiquidation", params)
	}

	if err != nil {
		return nil, 0, ""
	}

	return calldata, 3_000_000, methodName
}

// buildOracleIndex queries Aave V3 Oracle.getSourceOfAsset(token) for each reserve token,
// building the aggregator → tokens mapping for targeted rescan (OPT-5).
// Also registers all known borrowers' tokens in the tokenToBorrowers map.
// Runs once at startup (after markets are loaded) per chain.
func (lm *LiquidationMonitor) buildOracleIndex(chain string) {
	client, ok := lm.getChainClient(chain)
	if !ok {
		return
	}

	// Collect ALL unique tokens from ALL protocols and query Aave V3 Oracle.getSourceOfAsset
	// for each. This covers Aave tokens + Venus/Benqi tokens that share the same Chainlink feeds.
	type tokenOracle struct {
		token  common.Address
		oracle common.Address
	}

	// Gather all Aave V3 oracle addresses on this chain
	var aaveOracles []common.Address
	if chain == "bsc" {
		if lm.bscAaveOfficialMonitor != nil {
			oracle := lm.bscAaveOfficialMonitor.OracleAddress()
			if oracle != (common.Address{}) {
				aaveOracles = append(aaveOracles, oracle)
			}
		}
		if lm.bscAaveMonitor != nil {
			oracle := lm.bscAaveMonitor.OracleAddress()
			if oracle != (common.Address{}) {
				aaveOracles = append(aaveOracles, oracle)
			}
		}
	} else if chain == "avalanche" {
		if lm.aaveMonitor != nil {
			oracle := lm.aaveMonitor.OracleAddress()
			if oracle != (common.Address{}) {
				aaveOracles = append(aaveOracles, oracle)
			}
		}
	} else if chain == "sonic" {
		if lm.sonicAaveMonitor != nil {
			oracle := lm.sonicAaveMonitor.OracleAddress()
			if oracle != (common.Address{}) {
				aaveOracles = append(aaveOracles, oracle)
			}
		}
	}

	if len(aaveOracles) == 0 {
		logger.Debug("[LIQUIDATION] No Aave V3 oracles for oracle index",
			logger.String("chain", chain))
		return
	}

	// Collect ALL unique token addresses from ALL protocols on this chain
	seenTokens := make(map[common.Address]bool)
	var allTokens []common.Address

	addToken := func(addr common.Address) {
		if addr == (common.Address{}) || seenTokens[addr] {
			return
		}
		seenTokens[addr] = true
		allTokens = append(allTokens, addr)
	}

	// Aave V3 reserves
	if chain == "bsc" {
		if lm.bscAaveOfficialMonitor != nil {
			for _, res := range lm.bscAaveOfficialMonitor.GetReserves() {
				addToken(res.Asset)
			}
		}
		if lm.bscAaveMonitor != nil {
			for _, res := range lm.bscAaveMonitor.GetReserves() {
				addToken(res.Asset)
			}
		}
		// Venus markets → underlying tokens
		if lm.venusMonitor != nil {
			for _, m := range lm.venusMonitor.GetMarkets() {
				addToken(m.Underlying)
			}
		}
	} else if chain == "avalanche" {
		if lm.aaveMonitor != nil {
			for _, res := range lm.aaveMonitor.GetReserves() {
				addToken(res.Asset)
			}
		}
		if lm.benqiMonitor != nil {
			for _, m := range lm.benqiMonitor.GetMarkets() {
				addToken(m.Underlying)
			}
		}
		if lm.bankerJoeMonitor != nil {
			for _, m := range lm.bankerJoeMonitor.GetMarkets() {
				addToken(m.Underlying)
			}
		}
	} else if chain == "sonic" {
		if lm.sonicAaveMonitor != nil {
			for _, res := range lm.sonicAaveMonitor.GetReserves() {
				addToken(res.Asset)
			}
		}
	}

	if len(allTokens) == 0 {
		logger.Warn("[LIQUIDATION] No tokens found for oracle index",
			logger.String("chain", chain))
		return
	}

	// Query getSourceOfAsset for each token on each Aave oracle (AllowFailure=true)
	// Venus-only tokens may fail on Aave oracle — that's expected, they'll be skipped.
	var tokensToQuery []tokenOracle
	for _, token := range allTokens {
		for _, oracle := range aaveOracles {
			tokensToQuery = append(tokensToQuery, tokenOracle{token: token, oracle: oracle})
		}
	}

	if len(tokensToQuery) == 0 {
		logger.Debug("[LIQUIDATION] No Aave reserves to build oracle index",
			logger.String("chain", chain))
		return
	}

	// Batch getSourceOfAsset(token) via Multicall3
	calls := make([]evm.Multicall3Call, len(tokensToQuery))
	for i, tq := range tokensToQuery {
		callData := make([]byte, 4+32)
		copy(callData, liqSelectorGetSourceOfAsset)
		copy(callData[4:], common.LeftPadBytes(tq.token.Bytes(), 32))
		calls[i] = evm.Multicall3Call{
			Target:       tq.oracle,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	ctx, cancel := context.WithTimeout(lm.ctx, 10*time.Second)
	results, err := evm.Multicall3Aggregate(ctx, client, calls, 200)
	cancel()

	if err != nil {
		logger.Warn("[LIQUIDATION] Failed to build oracle index via Multicall3",
			logger.String("chain", chain),
			logger.String("error", err.Error()))
		return
	}

	// Step 1: Parse proxy addresses from getSourceOfAsset results
	type proxyToken struct {
		proxy common.Address
		token common.Address
	}
	var proxies []proxyToken

	for i, res := range results {
		if !res.Success || len(res.ReturnData) < 32 {
			continue
		}
		proxyAddr := common.BytesToAddress(res.ReturnData[12:32])
		if proxyAddr == (common.Address{}) {
			continue
		}
		proxies = append(proxies, proxyToken{proxy: proxyAddr, token: tokensToQuery[i].token})
	}

	if len(proxies) == 0 {
		logger.Warn("[LIQUIDATION] No oracle proxies found",
			logger.String("chain", chain))
		return
	}

	// Step 2: Resolve proxy → underlying aggregator via proxy.aggregator()
	// AnswerUpdated events are emitted by the underlying aggregator, NOT the proxy.
	aggCalls := make([]evm.Multicall3Call, len(proxies))
	for i, pt := range proxies {
		callData := make([]byte, 4)
		copy(callData, liqSelectorAggregator)
		aggCalls[i] = evm.Multicall3Call{
			Target:       pt.proxy,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	ctx2, cancel2 := context.WithTimeout(lm.ctx, 10*time.Second)
	aggResults, err2 := evm.Multicall3Aggregate(ctx2, client, aggCalls, 200)
	cancel2()

	mapped := 0
	if err2 != nil {
		// Fallback: use proxy addresses directly (some may match)
		logger.Warn("[LIQUIDATION] Failed to resolve proxy→aggregator, using proxy addrs",
			logger.String("chain", chain),
			logger.String("error", err2.Error()))
		for _, pt := range proxies {
			lm.oracleIndex.SetAggregatorTokens(pt.proxy, []common.Address{pt.token})
			mapped++
		}
	} else {
		for i, res := range aggResults {
			// Map BOTH proxy and underlying aggregator to the token for maximum coverage
			lm.oracleIndex.SetAggregatorTokens(proxies[i].proxy, []common.Address{proxies[i].token})
			mapped++

			if res.Success && len(res.ReturnData) >= 32 {
				underlying := common.BytesToAddress(res.ReturnData[12:32])
				if underlying != (common.Address{}) && underlying != proxies[i].proxy {
					lm.oracleIndex.SetAggregatorTokens(underlying, []common.Address{proxies[i].token})
					mapped++
				}
			}
		}
	}

	// Sonic hardcoded aggregator fallback: USDC/USD Chainlink feed emits AnswerUpdated
	// from the underlying aggregator, which may not be discovered by getSourceOfAsset
	// if the oracle returns a different proxy. Ensure the known addresses are always mapped.
	if chain == "sonic" {
		sonicUSDCToken := common.HexToAddress("0x29219dd400f2Bf60E5a23d13Be72B486D4038894")
		sonicUSDCAggregator := common.HexToAddress("0x8A296B21c1950312BAC99728D110D721E73a8f34")
		sonicUSDCProxy := common.HexToAddress("0x55bCa887199d5520B3Ce285D41e6dC10C08716C9")
		lm.oracleIndex.SetAggregatorTokens(sonicUSDCAggregator, []common.Address{sonicUSDCToken})
		lm.oracleIndex.SetAggregatorTokens(sonicUSDCProxy, []common.Address{sonicUSDCToken})
		mapped += 2
		logger.Info("[LIQUIDATION] Sonic USDC aggregator hardcoded in oracle index",
			logger.String("aggregator", sonicUSDCAggregator.Hex()[:14]),
			logger.String("proxy", sonicUSDCProxy.Hex()[:14]),
		)
	}

	// Pre-populate tokenToBorrowers via getUserConfiguration batch query.
	// This gives precise per-borrower token mapping for targeted rescan.
	lm.populateTokenToBorrowers(chain, client)

	logger.Info("[LIQUIDATION] Oracle index built",
		logger.String("chain", chain),
		logger.Int("aggregators_mapped", mapped),
		logger.Int("proxies_resolved", len(proxies)),
		logger.Int("tokens_queried", len(tokensToQuery)),
	)
}

// populateTokenToBorrowers maps ALL borrowers across ALL protocols to their specific tokens
// for targeted oracle rescan. Two methods:
//   - Aave V3: getUserConfiguration(address) → bitmap → reserve tokens
//   - Venus/Benqi/BankerJoe (Compound forks): getAssetsIn(address) → vTokens → underlying tokens
func (lm *LiquidationMonitor) populateTokenToBorrowers(chain string, client *evm.EVMClient) {
	var allBorrowers []common.Address
	if chain == "bsc" {
		allBorrowers = lm.bscBorrowers.GetAll()
	} else if chain == "avalanche" {
		allBorrowers = lm.avaxBorrowers.GetAll()
	} else if chain == "sonic" {
		allBorrowers = lm.sonicBorrowers.GetAll()
	}
	if len(allBorrowers) == 0 {
		return
	}

	totalMapped := 0

	// Aave V3 pools: getUserConfiguration bitmap
	type aavePool struct {
		monitor *AaveV3Monitor
		label   string
	}
	var aavePools []aavePool
	if chain == "bsc" {
		if lm.bscAaveOfficialMonitor != nil && len(lm.bscAaveOfficialMonitor.GetReserves()) > 0 {
			aavePools = append(aavePools, aavePool{lm.bscAaveOfficialMonitor, "aave-official"})
		}
		if lm.bscAaveMonitor != nil && len(lm.bscAaveMonitor.GetReserves()) > 0 {
			aavePools = append(aavePools, aavePool{lm.bscAaveMonitor, "aave-fork"})
		}
	} else if chain == "avalanche" {
		if lm.aaveMonitor != nil && len(lm.aaveMonitor.GetReserves()) > 0 {
			aavePools = append(aavePools, aavePool{lm.aaveMonitor, "aave-v3"})
		}
	} else if chain == "sonic" {
		if lm.sonicAaveMonitor != nil && len(lm.sonicAaveMonitor.GetReserves()) > 0 {
			aavePools = append(aavePools, aavePool{lm.sonicAaveMonitor, "aave-v3-sonic"})
		}
	}

	for _, ap := range aavePools {
		n := lm.populateAaveTokenBorrowers(chain, client, ap.monitor, allBorrowers)
		totalMapped += n
	}

	// Compound forks: getAssetsIn → vToken → underlying
	type compoundPool struct {
		monitor *CompoundForkMonitor
		label   string
	}
	var compoundPools []compoundPool
	if chain == "bsc" {
		if lm.venusMonitor != nil && len(lm.venusMonitor.GetMarkets()) > 0 {
			compoundPools = append(compoundPools, compoundPool{lm.venusMonitor, "venus"})
		}
	} else if chain == "avalanche" {
		if lm.benqiMonitor != nil && len(lm.benqiMonitor.GetMarkets()) > 0 {
			compoundPools = append(compoundPools, compoundPool{lm.benqiMonitor, "benqi"})
		}
		if lm.bankerJoeMonitor != nil && len(lm.bankerJoeMonitor.GetMarkets()) > 0 {
			compoundPools = append(compoundPools, compoundPool{lm.bankerJoeMonitor, "banker-joe"})
		}
	}

	for _, cp := range compoundPools {
		n := lm.populateCompoundTokenBorrowers(chain, client, cp.monitor, allBorrowers, cp.label)
		totalMapped += n
	}

	logger.Info("[LIQUIDATION] TokenToBorrowers pre-populated",
		logger.String("chain", chain),
		logger.Int("total_borrowers", len(allBorrowers)),
		logger.Int("borrowers_with_positions", totalMapped),
	)
}

// populateAaveTokenBorrowers batch queries getUserConfiguration for all borrowers on an Aave V3 pool,
// parses the reserve bitmap, and maps borrower → specific reserve tokens.
func (lm *LiquidationMonitor) populateAaveTokenBorrowers(
	chain string, client *evm.EVMClient, monitor *AaveV3Monitor, allBorrowers []common.Address,
) int {
	reserves := monitor.GetReserves()
	poolAddr := monitor.PoolAddress()

	calls := make([]evm.Multicall3Call, len(allBorrowers))
	for i, borrower := range allBorrowers {
		callData := make([]byte, 4+32)
		copy(callData, liqSelectorGetUserConfiguration)
		copy(callData[4:], common.LeftPadBytes(borrower.Bytes(), 32))
		calls[i] = evm.Multicall3Call{
			Target:       poolAddr,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	ctx, cancel := context.WithTimeout(lm.ctx, 20*time.Second)
	results, err := evm.Multicall3Aggregate(ctx, client, calls, 50)
	cancel()

	if err != nil {
		logger.Warn("[LIQUIDATION] Failed to batch getUserConfiguration",
			logger.String("chain", chain),
			logger.String("pool", poolAddr.Hex()[:14]),
			logger.String("error", err.Error()))
		return 0
	}

	mapped := 0
	for i, res := range results {
		if !res.Success || len(res.ReturnData) < 32 {
			continue
		}

		bitmap := new(big.Int).SetBytes(res.ReturnData[:32])
		if bitmap.Sign() == 0 {
			continue
		}

		var tokens []common.Address
		for ri, reserve := range reserves {
			// Aave V3 bitmap: bit 2*i = isUsingAsCollateral, bit 2*i+1 = isBorrowing
			collBit := uint(2 * ri)
			borrowBit := uint(2*ri + 1)
			if bitmap.Bit(int(collBit)) == 1 || bitmap.Bit(int(borrowBit)) == 1 {
				tokens = append(tokens, reserve.Asset)
			}
		}

		if len(tokens) > 0 {
			lm.oracleIndex.AddBorrowerTokens(allBorrowers[i], tokens)
			mapped++
		}
	}

	logger.Info("[LIQUIDATION] Aave token→borrower mapping populated",
		logger.String("chain", chain),
		logger.String("pool", poolAddr.Hex()[:14]),
		logger.Int("borrowers_queried", len(allBorrowers)),
		logger.Int("with_positions", mapped),
		logger.Int("reserves", len(reserves)),
	)
	return mapped
}

// populateCompoundTokenBorrowers batch queries getAssetsIn(address) for all borrowers on a
// Compound fork (Venus/Benqi/BankerJoe), resolves vToken → underlying, and maps borrower → tokens.
func (lm *LiquidationMonitor) populateCompoundTokenBorrowers(
	chain string, client *evm.EVMClient, monitor *CompoundForkMonitor,
	allBorrowers []common.Address, label string,
) int {
	comptroller := monitor.ComptrollerAddress()

	calls := make([]evm.Multicall3Call, len(allBorrowers))
	for i, borrower := range allBorrowers {
		callData := make([]byte, 4+32)
		copy(callData, liqSelectorGetAssetsIn)
		copy(callData[4:], common.LeftPadBytes(borrower.Bytes(), 32))
		calls[i] = evm.Multicall3Call{
			Target:       comptroller,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	ctx, cancel := context.WithTimeout(lm.ctx, 30*time.Second)
	results, err := evm.Multicall3Aggregate(ctx, client, calls, 50)
	cancel()

	if err != nil {
		logger.Warn("[LIQUIDATION] Failed to batch getAssetsIn",
			logger.String("chain", chain),
			logger.String("protocol", label),
			logger.String("error", err.Error()))
		return 0
	}

	mapped := 0
	for i, res := range results {
		if !res.Success || len(res.ReturnData) < 64 {
			continue
		}

		// ABI decode: address[] — offset(32) + length(32) + N×32 addresses
		// ReturnData layout: [32B offset][32B length][N × 32B address]
		if len(res.ReturnData) < 64 {
			continue
		}
		arrLen := new(big.Int).SetBytes(res.ReturnData[32:64])
		numMarkets := int(arrLen.Int64())
		if numMarkets == 0 {
			continue
		}
		expectedLen := 64 + numMarkets*32
		if len(res.ReturnData) < expectedLen {
			continue
		}

		var tokens []common.Address
		for j := 0; j < numMarkets; j++ {
			offset := 64 + j*32
			vTokenAddr := common.BytesToAddress(res.ReturnData[offset+12 : offset+32])
			// Resolve vToken → underlying ERC20 token
			underlying := monitor.UnderlyingForMarket(vTokenAddr)
			if underlying != (common.Address{}) {
				tokens = append(tokens, underlying)
			}
		}

		if len(tokens) > 0 {
			lm.oracleIndex.AddBorrowerTokens(allBorrowers[i], tokens)
			mapped++
		}
	}

	logger.Info("[LIQUIDATION] Compound token→borrower mapping populated",
		logger.String("chain", chain),
		logger.String("protocol", label),
		logger.String("comptroller", comptroller.Hex()[:14]),
		logger.Int("borrowers_queried", len(allBorrowers)),
		logger.Int("with_positions", mapped),
	)
	return mapped
}

func (lm *LiquidationMonitor) refreshGasPriceLoop(chain string) {
	client, ok := lm.getChainClient(chain)
	if !ok {
		return
	}

	// Poll every 300ms (BSC block ~450ms, Avalanche ~2s)
	// MEV-OPT: Reduced from 400ms for tighter gas price freshness.
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()

	var lastBlock uint64

	for {
		select {
		case <-lm.ctx.Done():
			return
		case <-ticker.C:
			// MEV-OPT: Use cached block from subscribeAndScan (0 RPC).
			// Falls back to RPC only if cache empty (startup race).
			blockNum := lm.gasCache.getBlock(chain)
			if blockNum == 0 {
				// Startup: cache not yet populated by subscribeAndScan
				blockNum = lm.getCurrentBlock(chain)
			}
			if blockNum == 0 || blockNum == lastBlock {
				continue
			}
			lastBlock = blockNum

			ethClient, err := client.GetClient()
			if err != nil {
				continue
			}

			gasPrice, err := ethClient.SuggestGasPrice(lm.ctx)
			if err != nil {
				continue
			}

			var gasTip *big.Int
			if chain == "bsc" {
				gasTip, err = ethClient.SuggestGasTipCap(lm.ctx)
				if err != nil {
					gasTip = big.NewInt(1_000_000_000) // fallback 1 gwei for BSC EIP-1559
				}
			} else if chain == "avalanche" {
				gasTip, err = ethClient.SuggestGasTipCap(lm.ctx)
				if err != nil {
					gasTip = big.NewInt(1_500_000_000) // fallback 1.5 gwei
				}
			} else if chain == "sonic" {
				gasTip, err = ethClient.SuggestGasTipCap(lm.ctx)
				if err != nil {
					gasTip = big.NewInt(1_000_000_000) // fallback 1 gwei
				}
			}

			lm.gasCache.set(chain, gasPrice, gasTip, blockNum)

			// Update PreScreenParams with real gas cost estimate.
			// Liquidation TX uses ~600K gas. estGasUSD = 600000 * gasPrice / 1e18 * nativeTokenPrice.
			lm.updatePreScreenGas(chain, gasPrice)
		}
	}
}

// updatePreScreenGas recalculates pre-screening gas estimate from real gasPrice + native token price.
// Called from refreshGasPriceLoop on each gas price update (no extra RPC — pure math).
func (lm *LiquidationMonitor) updatePreScreenGas(chain string, gasPrice *big.Int) {
	const estGasLimit = 600_000 // Typical liquidation TX gas

	gasCostWei := new(big.Int).Mul(big.NewInt(estGasLimit), gasPrice)
	gasCostUSD, err := lm.weiToUSD(gasCostWei, chain)
	if err != nil {
		return // Native price not available yet — keep fallback
	}

	var ps *PreScreenParams
	var minProfit decimal.Decimal
	if chain == "bsc" {
		ps = lm.bscPreScreen
		minProfit = lm.liqCfg.BSCMinProfitDec
	} else if chain == "sonic" {
		ps = lm.sonicPreScreen
		minProfit = lm.liqCfg.SonicMinProfitDec
	} else {
		ps = lm.avaxPreScreen
		minProfit = lm.liqCfg.AvalancheMinProfitDec
	}

	if ps != nil {
		ps.Set(gasCostUSD, minProfit)
	}
}

// statsLoop periodically logs liquidation module statistics.
func (lm *LiquidationMonitor) statsLoop() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-lm.ctx.Done():
			return
		case <-ticker.C:
			profitUSD := decimal.NewFromInt(lm.totalProfitCents.Load()).Div(decimal.NewFromInt(100))

			logger.Info("[LIQUIDATION-STATS]",
				logger.Uint64("total_scans", lm.totalScans.Load()),
				logger.Uint64("detected", lm.totalDetected.Load()),
				logger.Uint64("executed", lm.totalExecuted.Load()),
				logger.Uint64("reverts", lm.totalReverts.Load()),
				logger.String("total_profit_usd", profitUSD.StringFixed(2)),
				logger.Int("bsc_borrowers", lm.bscBorrowers.Len()),
				logger.Int("avax_borrowers", lm.avaxBorrowers.Len()),
				logger.Int("sonic_borrowers", lm.sonicBorrowers.Len()),
				logger.Bool("cb_bsc", lm.cbIsOpen("bsc")),
				logger.Bool("cb_avax", lm.cbIsOpen("avalanche")),
				logger.Bool("cb_sonic", lm.cbIsOpen("sonic")),
				// Pipeline drop counters
				logger.Uint64("drop_dedup", lm.dropDedup.Load()),
				logger.Uint64("drop_eval_fail", lm.dropEvalFail.Load()),
				logger.Uint64("drop_not_profit", lm.dropNotProfit.Load()),
				logger.Uint64("drop_no_flash", lm.dropNoFlash.Load()),
				logger.Uint64("drop_flash_cache", lm.dropFlashCache.Load()),
				logger.Uint64("drop_min_profit", lm.dropMinProfit.Load()),
				logger.Uint64("drop_coll_nil", lm.dropCollNil.Load()),
				logger.Uint64("drop_no_route", lm.dropNoRoute.Load()),
				logger.Uint64("drop_sizing", lm.dropSizing.Load()),
				logger.Uint64("pass_to_exec", lm.passToExec.Load()),
				// Optimistic pipeline counters
				logger.Uint64("optimistic_sent", lm.optimisticSent.Load()),
				logger.Uint64("optimistic_reverted", lm.optimisticReverted.Load()),
				logger.Uint64("optimistic_success", lm.optimisticSuccess.Load()),
			)

			// Pipeline latency stats per chain
			latStats := lm.latencyAgg.Stats()
			for chain, st := range latStats {
				logger.Info("[LIQUIDATION-LATENCY]",
					logger.String("chain", chain),
					logger.Int("samples", st.Count),
					logger.Int64("avg_total_ms", st.AvgTotalMs),
					logger.Int64("avg_scan_ms", st.AvgScanMs),
					logger.Int64("avg_eval_ms", st.AvgEvalMs),
					logger.Int64("avg_flash_route_ms", st.AvgFlashRouteMs),
					logger.Int64("avg_queue_ms", st.AvgQueueMs),
					logger.Int64("avg_preflight_ms", st.AvgPreflightMs),
					logger.Int64("avg_sim_ms", st.AvgSimMs),
					logger.Int64("avg_send_ms", st.AvgSendMs),
					logger.Int64("max_total_ms", st.MaxTotalMs),
				)
			}
			// Broadcast latency stats to frontend
			if len(latStats) > 0 {
				lm.broadcastWS("liquidation_latency_stats", latStats)
			}
		}
	}
}

// Per-chain circuit breaker

// chainCircuitBreaker tracks consecutive failures per chain.
type chainCircuitBreaker struct {
	consecutiveFails int
	pauseUntil       time.Time
}

// cbGetChainLocked returns the circuit breaker for the given chain, creating one if needed.
// REQUIRES: caller must hold lm.cbMu.
func (lm *LiquidationMonitor) cbGetChainLocked(chain string) *chainCircuitBreaker {
	cb, ok := lm.cbPerChain[chain]
	if !ok {
		cb = &chainCircuitBreaker{}
		lm.cbPerChain[chain] = cb
	}
	return cb
}

func (lm *LiquidationMonitor) cbIsOpen(chain string) bool {
	lm.cbMu.Lock()
	defer lm.cbMu.Unlock()
	return time.Now().Before(lm.cbGetChainLocked(chain).pauseUntil)
}

func (lm *LiquidationMonitor) cbRecordFail(chain string) {
	lm.cbMu.Lock()
	defer lm.cbMu.Unlock()
	cb := lm.cbGetChainLocked(chain)

	// Reset counter if pause has expired — allow fresh accumulation
	maxFails := lm.liqCfg.CircuitBreakerMax
	if maxFails == 0 {
		maxFails = 5
	}
	if cb.consecutiveFails >= maxFails && time.Now().After(cb.pauseUntil) {
		cb.consecutiveFails = 0
	}

	cb.consecutiveFails++
	if cb.consecutiveFails >= maxFails {
		pauseSec := lm.liqCfg.CircuitBreakerPauseSec
		if pauseSec == 0 {
			pauseSec = 300
		}
		cb.pauseUntil = time.Now().Add(time.Duration(pauseSec) * time.Second)
		logger.Warn("[LIQUIDATION] Circuit breaker OPEN",
			logger.String("chain", chain),
			logger.Int("consecutive_fails", cb.consecutiveFails),
			logger.Int("pause_sec", pauseSec))
		lm.sendAlert("warning", fmt.Sprintf(
			"[LIQUIDATION] Circuit breaker OPEN on %s after %d consecutive failures. Pausing for %ds.",
			chain, cb.consecutiveFails, pauseSec))
		cb.consecutiveFails = 0 // reset — next fails accumulate from zero after pause
	}
}

func (lm *LiquidationMonitor) cbRecordSuccess(chain string) {
	lm.cbMu.Lock()
	defer lm.cbMu.Unlock()
	lm.cbGetChainLocked(chain).consecutiveFails = 0
}

// Helpers

// liqDedupWindowForChain returns the dedup window for a specific chain.
// BSC: 500ms (fast 0.45s blocks), Avalanche/Sonic/default: 2s.
func liqDedupWindowForChain(chain string) time.Duration {
	if chain == "bsc" {
		return 500 * time.Millisecond
	}
	return 2 * time.Second
}

func (lm *LiquidationMonitor) getCurrentBlock(chain string) uint64 {
	// MEV-OPT: Use cached block number from gasCache (0 RPC).
	// gasCache is updated every block by refreshGasPriceLoop + subscribeAndScan.
	if b := lm.gasCache.getBlock(chain); b > 0 {
		return b
	}
	// Fallback: RPC (only during startup before gasCache is populated)
	client, ok := lm.getChainClient(chain)
	if !ok {
		return 0
	}
	ethClient, err := client.GetClient()
	if err != nil {
		return 0
	}
	blockNum, err := ethClient.BlockNumber(lm.ctx)
	if err != nil {
		return 0
	}
	return blockNum
}

func (lm *LiquidationMonitor) sendAlert(severity, message string) {
	lm.alertMu.RLock()
	cb := lm.alertCallback
	lm.alertMu.RUnlock()
	if cb != nil {
		cb(severity, message)
	}
}
