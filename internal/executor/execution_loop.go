package executor

import (
	"context"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/internal/brain"
	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/internal/limits"
	"neuroarb/internal/state"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

//  EXECUTION LOOP — Core automated arbitrage engine
//
//  Reads opportunities from oppChan, validates them, selects flash loan source,
//  converts USD amounts to raw token units, and dispatches to the Executor.
//  Everything is designed for millisecond-level latency.
//
//  Architecture:
//    Detector → oppChan → ExecutionLoop.run() → processOpportunity() → Executor.Execute()
//                                                                        ↓
//                                                           Brain ML (async training)

// Flash loan provider configuration per chain

// flashProvider describes a single flash loan source available on a chain.
type flashProvider struct {
	source FlashSource
	name   string
	vault  string // hex address of vault/pool (Balancer vault, etc.)
}

// chainFlashProviders maps chain name to ordered list of flash loan sources.
// Order matters: first available source is selected (cheapest first).
// CRITICAL: BSC has NO Balancer — PancakeSwap V2 flash swap is the primary source.
var chainFlashProviders = map[string][]flashProvider{
	"bsc": {
		// M19: BSC flash providers. Note: BSCOnchainExecutor uses BSCFlashLoanManager
		// with its own BSCFlashSource enum (6 providers). This legacy list uses the
		// generic FlashSource enum which only has V2/V3/Balancer/None.
		// DODO/BiSwap/Thena/AAVE are handled by BSCFlashLoanManager directly.
		{source: FlashSourceUniswapV3, name: "PancakeSwap V3"}, // 0% fee
		{source: FlashSourceUniswapV2, name: "PancakeSwap V2"}, // 0.25% fee
		{source: FlashSourceNone, name: "Own funds"},
	},
	"arbitrum": {
		// ALWAYS Balancer — 0% fee, separate vault, huge liquidity.
		// Never fall back to UniswapV2 flash swap (borrows from trade pool = INSUFFICIENT_LIQUIDITY).
		{source: FlashSourceBalancer, name: "Balancer", vault: "0xBA12222222228d8Ba445958a75a0704d566BF2C8"},
		{source: FlashSourceNone, name: "Own funds"},
	},
	"polygon": {
		{source: FlashSourceBalancer, name: "Balancer", vault: "0xBA12222222228d8Ba445958a75a0704d566BF2C8"},
		{source: FlashSourceUniswapV2, name: "QuickSwap V2"},
		{source: FlashSourceNone, name: "Own funds"},
	},
	"base": {
		// NOTE: Balancer V2 is NOT deployed on Base (chainID 8453) — do NOT add it here.
		// Flash loan sources: BaseSwap V2 pools or own funds.
		{source: FlashSourceUniswapV2, name: "BaseSwap V2"},
		{source: FlashSourceNone, name: "Own funds"},
	},
	"avalanche": {
		{source: FlashSourceUniswapV2, name: "TraderJoe V2"},
		{source: FlashSourceNone, name: "Own funds"},
	},
	"optimism": {
		{source: FlashSourceUniswapV2, name: "Velodrome V2"},
		{source: FlashSourceNone, name: "Own funds"},
	},
}

// Known stablecoins — used for fast price resolution without RPC calls.
// Key: lowercased hex address prefix (first 10 chars) for O(1) lookup.
// Value: USD price (always $1) and decimals.

type stablecoinInfo struct {
	decimals uint8
	symbol   string
}

// knownStablecoins maps lowercased token address to stablecoin info.
// Common stablecoin addresses across major EVM chains.
var knownStablecoins = map[string]stablecoinInfo{
	// BSC
	"0x55d398326f99059ff775485246999027b3197955": {decimals: 18, symbol: "USDT"}, // BSC USDT
	"0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d": {decimals: 18, symbol: "USDC"}, // BSC USDC
	"0x1af3f329e8be154074d8769d1ffa4ee058b1dbc3": {decimals: 18, symbol: "DAI"},  // BSC DAI
	"0xe9e7cea3dedca5984780bafc599bd69add087d56": {decimals: 18, symbol: "BUSD"}, // BSC BUSD
	// Ethereum / Arbitrum / Optimism / Base / Polygon — share many addresses
	"0xdac17f958d2ee523a2206206994597c13d831ec7": {decimals: 6, symbol: "USDT"},  // ETH USDT
	"0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48": {decimals: 6, symbol: "USDC"},  // ETH USDC
	"0x6b175474e89094c44da98b954eedeac495271d0f": {decimals: 18, symbol: "DAI"},  // ETH DAI
	"0x853d955acef822db058eb8505911ed77f175b99e": {decimals: 18, symbol: "FRAX"}, // ETH FRAX
	"0x0000000000085d4780b73119b644ae5ecd22b376": {decimals: 18, symbol: "TUSD"}, // ETH TUSD
	// Arbitrum native
	"0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9": {decimals: 6, symbol: "USDT"},   // Arb USDT
	"0xaf88d065e77c8cc2239327c5edb3a432268e5831": {decimals: 6, symbol: "USDC"},   // Arb native USDC
	"0xff970a61a04b1ca14834a43f5de4533ebddb5cc8": {decimals: 6, symbol: "USDC.e"}, // Arb bridged USDC
	"0xda10009cbd5d07dd0cecc66161fc93d7c9000da1": {decimals: 18, symbol: "DAI"},   // Arb DAI
	"0x17fc002b466eec40dae837fc4be5c67993ddbd6f": {decimals: 18, symbol: "FRAX"},  // Arb FRAX
	"0xcb8fa9a76b8e203d8c3797bf438d8fb81ea3326a": {decimals: 18, symbol: "alUSD"}, // Arb alUSD (Alchemix)
	"0x894134a25a5fac1c2c26f1d8fbf05111a3cb9487": {decimals: 18, symbol: "GRAI"},  // Arb GRAI (Gravita)
	"0x7dff72693f6a4149b17e7c6314655f6a9f7c8b33": {decimals: 18, symbol: "GHO"},   // Arb GHO (Aave)
	"0x4e352cf164e64adcbad318c3a1e222e9eba4ce42": {decimals: 18, symbol: "MIM"},   // Arb MIM (Abracadabra)
	"0x93b346b6bc2548da6a1e7d98e9a421b42541425b": {decimals: 18, symbol: "LUSD"},  // Arb LUSD (Liquity)
	// Polygon
	"0xc2132d05d31c914a87c6611c10748aeb04b58e8f": {decimals: 6, symbol: "USDT"},   // Polygon USDT
	"0x2791bca1f2de4661ed88a30c99a7a9449aa84174": {decimals: 6, symbol: "USDC.e"}, // Polygon bridged USDC
	"0x3c499c542cef5e3811e1192ce70d8cc03d5c3359": {decimals: 6, symbol: "USDC"},   // Polygon native USDC
	"0x8f3cf7ad23cd3cadbd9735aff958023239c6a063": {decimals: 18, symbol: "DAI"},   // Polygon DAI
	// Base
	"0x833589fcd6edb6e08f4c7c32d4f71b54bda02913": {decimals: 6, symbol: "USDC"},  // Base USDC
	"0x50c5725949a6f0c72e6c4a641f24049a917db0cb": {decimals: 18, symbol: "DAI"},  // Base DAI
	"0xd9aaec86b65d86f6a7b5b1b0c42ffa531710b6ca": {decimals: 6, symbol: "USDbC"}, // Base USDbC (bridged)
	// Avalanche (native)
	"0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7": {decimals: 6, symbol: "USDT"}, // Avax USDT
	"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e": {decimals: 6, symbol: "USDC"}, // Avax USDC
	// Avalanche (bridged .e tokens)
	"0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664": {decimals: 6, symbol: "USDC.e"}, // Avalanche USDC.e (bridged)
	"0xc7198437980c041c805a1edcba50c1ce5db95118": {decimals: 6, symbol: "USDT.e"}, // Avalanche USDT.e (bridged)
	"0xd586e7f844cea2f87f50152665bcbc2c279d8d70": {decimals: 18, symbol: "DAI.e"}, // Avalanche DAI.e (bridged)
}

// knownTokenDecimals maps non-18-decimal tokens (beyond stablecoins) for correct flash amount calculation.
// Tokens with 18 decimals (WETH, DAI, etc.) don't need to be here — 18 is the default.
var knownTokenDecimals = map[string]uint8{
	// WBTC (8 decimals) — across all EVM chains
	"0x2f2a2543b76a4166549f7aab2e75bef0aefc5b0f": 8,  // Arb WBTC
	"0x2260fac5e5542a773aa44fbcfedf7c193bc2c599": 8,  // ETH WBTC
	"0x7130d2a12b9bcbfae4f2634d864a1ee1ce3ead9c": 18, // BSC BTCB (18 decimals on BSC)
	"0x1bfd67037b42cf73acf2047067bd4f2c47d9bfd6": 8,  // Polygon WBTC
	"0x68f180fcce6836688e9084f035309e29bf0a2095": 8,  // Optimism WBTC
	"0xcbb7c0000ab88b473b1f5afd9ef808440eed33bf": 8,  // Base cbBTC (Coinbase wrapped BTC)
	// Avalanche
	"0x50b7545627a5162f82a992c33b87adc75187b218": 8, // Avalanche WBTC.e
	"0x152b9d0fdc40c096de345fb23cb0be50e2d82ac3": 8, // Avalanche BTC.b
}

// Circuit breaker — per-chain failure tracking

// chainBreaker tracks consecutive failures per chain and pauses execution
// when the failure threshold is exceeded.
type chainBreaker struct {
	mu         sync.Mutex
	failures   int
	pauseUntil time.Time
}

// ExecutionLoopStats — public stats struct returned by GetStats()

// ExecutionLoopStats holds execution loop statistics for API/WS display.
type ExecutionLoopStats struct {
	TotalProcessed int64           `json:"total_processed"`
	TotalExecuted  int64           `json:"total_executed"`
	TotalSkipped   int64           `json:"total_skipped"`
	TotalSuccess   int64           `json:"total_success"`
	TotalReverts   int64           `json:"total_reverts"`
	TotalProfitUSD decimal.Decimal `json:"total_profit_usd"`
	DailyGasSpent  decimal.Decimal `json:"daily_gas_spent_usd"`
	QueueLength    int             `json:"queue_length"`
	TradingMode    string          `json:"trading_mode"`
}

// ExecutionLoop — the core execution engine

// ExecutionLoop reads opportunities from a channel, validates them, selects
// flash loan parameters, and dispatches to the Executor for on-chain execution.
// It is the missing link between the Detector and the Executor.
type ExecutionLoop struct {
	executor *Executor
	state    *state.StateManager
	mlClient *brain.MLClient // can be nil — graceful degradation

	balancerTokenCache BalancerTokenCache // optional cache for Balancer flash tokens

	// Per-chain contract addresses (from config / .env).
	// Chains without a contract address run in dry-run mode (log only, no execution).
	contractAddrs map[string]string // chain -> hex address

	// configMu protects all configuration threshold fields from concurrent
	// read/write between dispatch() goroutines and SetConfig()/SetMinProfitUSD() calls.
	configMu sync.RWMutex

	// Configuration thresholds (all in USD using decimal.Decimal)
	// MUST hold configMu for read or write
	minProfitUSD        decimal.Decimal // minimum profit to attempt execution
	maxDailyGasLossUSD  decimal.Decimal // daily gas budget — stop trading when exceeded
	circuitBreakerMax   int             // consecutive failures before pausing chain
	circuitBreakerPause time.Duration   // how long to pause after circuit break
	maxFlashAmountUSD   decimal.Decimal // maximum flash loan amount
	minFlashAmountUSD   decimal.Decimal // minimum flash loan amount

	// Circuit breakers per chain — concurrent-safe via sync.Map
	breakers sync.Map // chain (string) -> *chainBreaker

	// Daily gas budget tracking — protected by mutex
	dailyGasSpent decimal.Decimal
	dailyGasMu    sync.Mutex
	dailyGasDate  string // "2006-01-02" format — reset at midnight

	// Atomic stats for lock-free reads from API handlers
	totalProcessed atomic.Int64
	totalExecuted  atomic.Int64
	totalSkipped   atomic.Int64
	totalCancelled atomic.Int64
	totalSuccess   atomic.Int64
	totalReverts   atomic.Int64

	// Profit tracking requires mutex because decimal.Decimal is not atomic
	totalProfitUSD decimal.Decimal
	profitMu       sync.Mutex

	// Trading mode — atomic for lock-free reads from dispatch()
	tradingMode atomic.Value // stores string: "dry_run"|"auto"|"alert"

	// Input channel — buffered for non-blocking Submit()
	oppChan chan *detector.Opportunity

	// Per-chain channels — each chain has its own goroutine + channel
	// This ensures one active TX per chain (natural nonce ordering).
	chainChans map[string]chan *detector.Opportunity

	// Dedup: track recently-executed opportunity keys (prevents double execution)
	recentOpps sync.Map // key (string) -> time.Time

	// Warmup: skip execution for first N seconds after startup to allow price data to load
	startedAt time.Time

	// Lifecycle management
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// BalancerTokenCache provides fast checks for Balancer flash-loan token availability.
type BalancerTokenCache interface {
	HasToken(chain, tokenAddr string) bool
}

// NewExecutionLoop creates a new execution loop with sensible defaults.
// mlClient may be nil (brain ML is optional — graceful degradation).
// contractAddrs maps chain name to SafeFlashArbitrage contract hex address;
// chains without an address operate in dry-run mode.
func NewExecutionLoop(
	exec *Executor,
	stateManager *state.StateManager,
	mlClient *brain.MLClient,
	contractAddrs map[string]string,
) *ExecutionLoop {
	addrs := make(map[string]string, len(contractAddrs))
	for k, v := range contractAddrs {
		if v != "" { // Skip chains with empty contract addresses
			addrs[k] = v
		}
	}

	return &ExecutionLoop{
		executor:      exec,
		state:         stateManager,
		mlClient:      mlClient,
		contractAddrs: addrs,

		// Default thresholds — can be overridden via SetConfig()
		minProfitUSD:        decimal.NewFromFloat(0.01),
		maxDailyGasLossUSD:  decimal.NewFromInt(999_999_999),
		circuitBreakerMax:   9999,
		circuitBreakerPause: 1 * time.Second,
		maxFlashAmountUSD:   decimal.NewFromInt(500000),
		minFlashAmountUSD:   decimal.NewFromInt(100),

		dailyGasSpent:  decimal.Zero,
		totalProfitUSD: decimal.Zero,

		startedAt: time.Now(),
		oppChan:   make(chan *detector.Opportunity, 500),
	}
}

// SetBalancerTokenCache sets the cache used to validate Balancer flash-loan tokens.
func (el *ExecutionLoop) SetBalancerTokenCache(cache BalancerTokenCache) {
	el.balancerTokenCache = cache
}

// Trading mode control — atomic, safe for concurrent access

// SetTradingMode atomically updates the trading mode.
// Called from settings handler when user toggles mode via frontend.
func (el *ExecutionLoop) SetTradingMode(mode string) {
	old := el.GetTradingMode()
	el.tradingMode.Store(mode)
	if old != mode {
		logger.Info("Trading mode changed",
			logger.String("old_mode", old),
			logger.String("new_mode", mode),
		)
	}
}

// GetTradingMode returns the current trading mode (lock-free).
func (el *ExecutionLoop) GetTradingMode() string {
	if v := el.tradingMode.Load(); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return "dry_run" // safe default
}

// Configuration setters — call BEFORE Start()

// SetMinProfitUSD overrides the minimum profit threshold.
// Use defer Unlock for panic safety in all setter methods.
func (el *ExecutionLoop) SetMinProfitUSD(v decimal.Decimal) {
	el.configMu.Lock()
	defer el.configMu.Unlock()
	el.minProfitUSD = v
}

// SetMaxDailyGasLossUSD overrides the daily gas budget.
func (el *ExecutionLoop) SetMaxDailyGasLossUSD(v decimal.Decimal) {
	el.configMu.Lock()
	defer el.configMu.Unlock()
	el.maxDailyGasLossUSD = v
}

// SetCircuitBreaker overrides circuit breaker parameters.
func (el *ExecutionLoop) SetCircuitBreaker(maxFailures int, pause time.Duration) {
	el.configMu.Lock()
	defer el.configMu.Unlock()
	el.circuitBreakerMax = maxFailures
	el.circuitBreakerPause = pause
}

// SetFlashAmountLimits overrides flash loan amount bounds (USD).
func (el *ExecutionLoop) SetFlashAmountLimits(min, max decimal.Decimal) {
	el.configMu.Lock()
	defer el.configMu.Unlock()
	el.minFlashAmountUSD = min
	el.maxFlashAmountUSD = max
}

// SetConfig applies all configuration at once (thread-safe).
func (el *ExecutionLoop) SetConfig(minProfit, maxDailyGas decimal.Decimal, cbMax int, cbPause time.Duration, maxFlash, minFlash decimal.Decimal) {
	el.configMu.Lock()
	defer el.configMu.Unlock()
	el.minProfitUSD = minProfit
	el.maxDailyGasLossUSD = maxDailyGas
	el.circuitBreakerMax = cbMax
	el.circuitBreakerPause = cbPause
	el.maxFlashAmountUSD = maxFlash
	el.minFlashAmountUSD = minFlash
}

// Lifecycle: Start / Stop

// Start launches per-chain worker goroutines + a dispatcher goroutine.
// Each chain with a contract address gets its own goroutine for sequential
// nonce ordering. Chains without contracts are dry-run (log only).
func (el *ExecutionLoop) Start() {
	el.ctx, el.cancel = context.WithCancel(context.Background())

	// Create per-chain channels and workers
	el.chainChans = make(map[string]chan *detector.Opportunity, len(el.contractAddrs))
	for chain := range el.contractAddrs {
		ch := make(chan *detector.Opportunity, 100)
		el.chainChans[chain] = ch
		el.wg.Add(1)
		go func(chainName string, chainCh chan *detector.Opportunity) {
			defer el.wg.Done()
			el.runChainWorker(chainName, chainCh)
		}(chain, ch)
	}

	// Dispatcher: reads from oppChan and routes to per-chain channels
	el.wg.Add(1)
	go func() {
		defer el.wg.Done()
		el.runDispatcher()
	}()

	// Dedup cleanup: evict old entries every 30s
	el.wg.Add(1)
	go func() {
		defer el.wg.Done()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-el.ctx.Done():
				return
			case <-ticker.C:
				cutoff := time.Now().Add(-30 * time.Second)
				el.recentOpps.Range(func(key, value any) bool {
					if ts, ok := value.(time.Time); ok && ts.Before(cutoff) {
						el.recentOpps.Delete(key)
					}
					return true
				})
			}
		}
	}()

	logger.Info("Execution loop started",
		logger.String("min_profit_usd", el.minProfitUSD.String()),
		logger.String("max_daily_gas_usd", el.maxDailyGasLossUSD.String()),
		logger.Int("circuit_breaker_max", el.circuitBreakerMax),
		logger.Int("chain_workers", len(el.chainChans)),
	)
}

// Stop cancels the context and waits for all goroutines to exit.
func (el *ExecutionLoop) Stop() {
	if el.cancel != nil {
		el.cancel()
	}
	el.wg.Wait()
	logger.Info("Execution loop stopped",
		logger.Int64("total_processed", el.totalProcessed.Load()),
		logger.Int64("total_executed", el.totalExecuted.Load()),
		logger.Int64("total_success", el.totalSuccess.Load()),
		logger.Int64("total_cancelled", el.totalCancelled.Load()),
	)
}

// Submit — called from detector callback, MUST be non-blocking

// Submit enqueues an opportunity for execution. Non-blocking: if the channel
// is full the opportunity is silently dropped (it will be re-detected if still valid).
func (el *ExecutionLoop) Submit(opp *detector.Opportunity) {
	if opp == nil {
		return
	}
	select {
	case el.oppChan <- opp:
	default:
		// Channel full — opportunity is dropped.
		// This is intentional: back-pressure means we are already processing
		// as fast as possible. Stale opportunities would revert anyway.
		logger.Debug("Execution loop channel full, dropping opportunity",
			logger.String("opp_id", opp.ID),
			logger.String("chain", opp.Chain),
		)
		el.totalSkipped.Add(1)
	}
}

// OppChan returns the opportunity channel for external wiring
// (e.g., detector callback can send directly).
func (el *ExecutionLoop) OppChan() chan<- *detector.Opportunity {
	return el.oppChan
}

// runDispatcher — routes opportunities from oppChan to per-chain channels

func (el *ExecutionLoop) runDispatcher() {
	for {
		select {
		case <-el.ctx.Done():
			return
		case opp, ok := <-el.oppChan:
			if !ok {
				return
			}
			el.totalProcessed.Add(1)

			chainCh, hasWorker := el.chainChans[opp.Chain]
			if !hasWorker {
				// No contract for this chain — dry-run: log + report to brain as skip
				logger.Info("DISPATCHER: No chain worker for chain, skipping",
					logger.String("opp_id", opp.ID),
					logger.String("chain", opp.Chain),
					logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
				)
				el.totalSkipped.Add(1)
				el.reportSkipToBrain(opp, "no_contract_for_chain")
				continue
			}

			// Route to chain-specific worker (non-blocking)
			select {
			case chainCh <- opp:
			default:
				logger.Debug("Chain channel full, dropping opportunity",
					logger.String("opp_id", opp.ID),
					logger.String("chain", opp.Chain),
				)
				el.totalSkipped.Add(1)
			}
		}
	}
}

// runChainWorker — per-chain goroutine, sequential processing (nonce ordering)

func (el *ExecutionLoop) runChainWorker(chain string, ch chan *detector.Opportunity) {
	logger.Info("Chain worker started",
		logger.String("chain", chain),
	)
	for {
		select {
		case <-el.ctx.Done():
			return
		case opp, ok := <-ch:
			if !ok {
				return
			}
			el.dispatch(opp)
		}
	}
}

// dispatch performs quick validation gates before calling processOpportunity.
func (el *ExecutionLoop) dispatch(opp *detector.Opportunity) {
	chain := opp.Chain

	logger.Info("DISPATCH: opportunity received",
		logger.String("opp_id", opp.ID),
		logger.String("chain", chain),
		logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
		logger.String("spread_pct", opp.SpreadPct.String()),
		logger.String("age", time.Since(opp.DetectedAt).String()),
	)

	// Gate -1: Warmup period — skip execution for first 30s after startup.
	// Prices and pools need time to load; executing on stale data wastes gas.
	const warmupDuration = 5 * time.Second
	if time.Since(el.startedAt) < warmupDuration {
		logger.Info("DISPATCH GATE -1: warmup period, skipping", logger.String("opp_id", opp.ID))
		el.totalSkipped.Add(1)
		return
	}

	// Gate 0: Trading mode — only "auto" mode executes real trades
	mode := el.GetTradingMode()
	if mode != "auto" {
		logger.Info("DISPATCH GATE 0: not auto mode, skipping", logger.String("opp_id", opp.ID), logger.String("mode", mode))
		el.totalSkipped.Add(1)
		return
	}

	if err := txgate.Check(); err != nil {
		logger.Debug("DISPATCH GATE 0: skipping", logger.String("opp_id", opp.ID), logger.Err(err))
		el.totalSkipped.Add(1)
		return
	}

	// Snapshot config values under RLock to prevent races with SetConfig().
	el.configMu.RLock()
	cfgMinProfit := el.minProfitUSD
	cfgMinFlash := el.minFlashAmountUSD
	cfgMaxFlash := el.maxFlashAmountUSD
	el.configMu.RUnlock()

	// Per-chain Gate1 override: onchain pipelines already deduct gas in graph evaluation.
	// Gate1 is a redundant filter — lower it per chain so real opportunities pass through.
	switch chain {
	case "sonic":
		// Sonic gas ~$0.002 per TX. Only pass opportunities with real profit.
		cfgMinProfit = decimal.NewFromFloat(0.01)
	case "bsc":
		// BSC gas ~$0.03 per TX. Lower gate to pass sub-$1 opportunities through.
		cfgMinProfit = decimal.NewFromFloat(0.05)
	}

	// Opportunity staleness check — if the opportunity was detected more than
	// 5 seconds ago, the prices may have moved. Skip to avoid executing on stale data.
	const maxOppAge = 5 * time.Second
	oppAge := time.Since(opp.DetectedAt)
	if oppAge > maxOppAge {
		logger.Info("DISPATCH GATE STALE: opportunity too old, skipping",
			logger.String("opp_id", opp.ID),
			logger.String("chain", chain),
			logger.String("age", oppAge.String()),
		)
		el.totalSkipped.Add(1)
		return
	}

	// Gate 1: Minimum profit threshold
	// The detector estimates profit at maxTradeUSD (~$500), but we use flash loans
	// ($1K-$500K). Recalculate at flash-loan scale using 50% of pool liquidity
	// (capped between minFlash and maxFlash) as the estimated trade amount.
	effectiveProfitUSD := opp.EstimatedProfitUSD
	if !opp.SpreadPct.IsZero() && cfgMinFlash.Sign() > 0 {
		flashBase := cfgMinFlash
		if !opp.AvailableLiquidityUSD.IsZero() {
			poolFraction := opp.AvailableLiquidityUSD.Div(decimal.NewFromInt(2))
			if poolFraction.GreaterThan(flashBase) {
				flashBase = poolFraction
			}
			if flashBase.GreaterThan(cfgMaxFlash) {
				flashBase = cfgMaxFlash
			}
		}
		flashProfitEstimate := flashBase.Mul(opp.SpreadPct).Div(decimal.NewFromInt(100))
		if flashProfitEstimate.GreaterThan(effectiveProfitUSD) {
			effectiveProfitUSD = flashProfitEstimate
		}
	}
	if effectiveProfitUSD.LessThan(cfgMinProfit) {
		logger.Info("Gate1: Opportunity below min profit threshold",
			logger.String("opp_id", opp.ID),
			logger.String("chain", chain),
			logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
			logger.String("flash_profit_usd", effectiveProfitUSD.String()),
			logger.String("min_profit_usd", cfgMinProfit.String()),
		)
		el.totalSkipped.Add(1)
		return
	}

	// Gate 1.5: Flash-loanable token check (onchain mode only).
	// If no token in the path can be borrowed via flash loan, the opportunity
	// will always fail with "no flash-loanable token". Filter it here as a
	// silent skip instead of logging it as a Trade Failed error.
	// NOTE: Only applies to Avalanche — BSC handles flash loan checks in its own pipeline.
	if chain == "avalanche" &&
		el.executor.config.Executor.Mode == config.ExecutorModeOnchain &&
		el.executor.avalancheOnchain != nil &&
		el.executor.avalancheOnchain.IsReady() &&
		len(opp.Path) > 0 {
		if !el.executor.avalancheOnchain.HasFlashLoanableToken(opp.Path) {
			logger.Info("DISPATCH GATE 1.5: no flash-loanable token in path, skipping",
				logger.String("opp_id", opp.ID),
				logger.String("chain", chain),
				logger.String("token_in", opp.Path[0].TokenIn),
				logger.String("token_out", opp.Path[len(opp.Path)-1].TokenOut),
			)
			el.totalSkipped.Add(1)
			return
		}
	}

	// Gate 1.5b: BSC flash-loanable token check.
	// BSC ExecuteDetectorOpportunity can rotate paths, but if no base token
	// is in the path at all, it will fail. Pre-filter here.
	if chain == "bsc" &&
		el.executor.config.Executor.Mode == config.ExecutorModeOnchain &&
		el.executor.bscOnchain != nil &&
		len(opp.Path) > 0 {
		hasBase := false
		baseSet := make(map[common.Address]bool)
		for _, bt := range bscBaseTokens() {
			baseSet[bt] = true
		}
		for _, leg := range opp.Path {
			if baseSet[common.HexToAddress(leg.TokenIn)] || baseSet[common.HexToAddress(leg.TokenOut)] {
				hasBase = true
				break
			}
		}
		if !hasBase {
			logger.Info("DISPATCH GATE 1.5b: no BSC base token in path, skipping",
				logger.String("opp_id", opp.ID),
				logger.String("chain", chain),
			)
			el.totalSkipped.Add(1)
			return
		}
	}

	// Gate 1.5c: BSC route cooldown pre-check.
	// BSC block scanner already executes the best opportunity directly.
	// Opportunities injected via the detector pipeline are duplicates.
	// Pre-check route cooldown to avoid wasting eth_call RPC on routes that
	// already failed (phantom profits from graph formulas).
	if chain == "bsc" &&
		el.executor.bscOnchain != nil &&
		len(opp.Path) > 0 {
		// Build route key in the same format as ExecuteDetectorOpportunity:
		// truncated hex addresses joined by "->"
		var routeParts []string
		for i, leg := range opp.Path {
			if i == 0 {
				routeParts = append(routeParts, common.HexToAddress(leg.TokenIn).Hex()[:10])
			}
			routeParts = append(routeParts, common.HexToAddress(leg.TokenOut).Hex()[:10])
		}
		routeKey := strings.Join(routeParts, "->")
		blockNum := el.executor.bscOnchain.LastBlock()
		if el.executor.bscOnchain.IsRouteCoolingDown(routeKey, blockNum) {
			el.totalSkipped.Add(1)
			return
		}
	}

	// Gate 1.5d: Avalanche route cooldown pre-check.
	// Same as BSC Gate 1.5c but for Avalanche. Prevents wasting eth_call RPC
	// on routes that already failed and are in cooldown or session-blacklisted.
	if chain == "avalanche" &&
		el.executor.avalancheOnchain != nil &&
		el.executor.avalancheOnchain.IsReady() &&
		len(opp.Path) > 0 {
		if el.executor.avalancheOnchain.IsDetectorOppCoolingDown(opp) {
			el.totalSkipped.Add(1)
			return
		}
	}

	// Gate 2: Contract address available? If not — dry-run (log only).
	if addr, hasContract := el.contractAddrs[chain]; !hasContract || addr == "" {
		logger.Info("DISPATCH GATE 2: No contract for chain, skipping",
			logger.String("opp_id", opp.ID),
			logger.String("chain", chain),
			logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
		)
		el.totalSkipped.Add(1)
		return
	}

	// Gate 3: Circuit breaker open for this chain?
	if el.isCircuitOpen(chain) {
		logger.Debug("Circuit breaker open for chain, skipping",
			logger.String("opp_id", opp.ID),
			logger.String("chain", chain),
		)
		el.totalSkipped.Add(1)
		el.reportSkipToBrain(opp, "circuit_breaker_open")
		return
	}

	// Gate 4: Daily gas budget exceeded?
	el.configMu.RLock()
	cfgMaxDailyGas := el.maxDailyGasLossUSD
	el.configMu.RUnlock()
	if el.isDailyGasBudgetExceeded() {
		logger.Warn("Daily gas budget exceeded, stopping all executions",
			logger.String("opp_id", opp.ID),
			logger.String("daily_gas_spent", el.getDailyGasSpent().String()),
			logger.String("max_daily_gas", cfgMaxDailyGas.String()),
		)
		el.totalSkipped.Add(1)
		el.reportSkipToBrain(opp, "daily_gas_budget_exceeded")
		return
	}

	// Gate 4b: Minimum liquidity for execution — pools with low liquidity
	// are too thin for flash loans and always fail with "Zero output".
	// Note: detector uses fallback value of maxTradeUSD*2 (~$2K) when real liquidity
	// is unknown, so the threshold (default $5K) filters those out while allowing real pools through.
	minExecLiquidity := decimal.NewFromFloat(limits.Get().Executor.MinExecutionLiquidityUSD)
	if !opp.AvailableLiquidityUSD.IsZero() && opp.AvailableLiquidityUSD.LessThan(minExecLiquidity) {
		logger.Info("Opportunity liquidity too low for execution",
			logger.String("opp_id", opp.ID),
			logger.String("chain", chain),
			logger.String("liquidity_usd", opp.AvailableLiquidityUSD.String()),
			logger.String("min_liquidity", minExecLiquidity.String()),
		)
		el.totalSkipped.Add(1)
		return
	}

	// Gate 5: Opportunity not expired?
	if !opp.ExpiresAt.IsZero() && time.Now().After(opp.ExpiresAt) {
		logger.Debug("Opportunity expired before execution",
			logger.String("opp_id", opp.ID),
			logger.String("chain", chain),
		)
		el.totalSkipped.Add(1)
		return
	}

	// Gate 6: Path must have at least one leg
	if len(opp.Path) == 0 {
		logger.Debug("Opportunity has empty path, skipping",
			logger.String("opp_id", opp.ID),
			logger.String("chain", chain),
		)
		el.totalSkipped.Add(1)
		return
	}

	if el.mlClient != nil && el.mlClient.IsConnected() {
		evalCtx, evalCancel := context.WithTimeout(el.ctx, 2*time.Second)
		mlData := &brain.OpportunityMLData{
			Key:                opp.Key,
			Chain:              opp.Chain,
			Type:               string(opp.Type),
			Tokens:             opp.TokenPath(),
			DEXes:              opp.DEXes(),
			SpreadPct:          opp.SpreadPct,
			EstimatedProfitUSD: opp.EstimatedProfitUSD,
			LiquidityUSD:       opp.AvailableLiquidityUSD,
			TimestampMs:        time.Now().UnixMilli(),
		}

		var shouldExecute bool = true
		var vetoReason string
		var confidence decimal.Decimal

		evalV2, evalV2Err := el.mlClient.EvaluateOpportunityV2(evalCtx, mlData)
		if evalV2Err == nil && evalV2 != nil {
			shouldExecute = evalV2.ShouldExecute
			vetoReason = evalV2.Reason
			confidence = evalV2.Confidence
			// Propagate V2 risk score for anti-MEV strategy selection
			opp.MevRisk = evalV2.RiskScore
		} else {
			// V2 unavailable → fallback to V1
			evalV1, evalV1Err := el.mlClient.EvaluateOpportunity(evalCtx, mlData)
			if evalV1Err == nil && evalV1 != nil {
				shouldExecute = evalV1.ShouldExecute
				vetoReason = evalV1.Reason
				confidence = evalV1.Confidence
			}
			// Both failed → graceful degradation: brain down → still trade
		}
		evalCancel()

		if !shouldExecute {
			// Brain ML is in observe-only mode — log veto but don't skip.
			// Brain still learns from outcomes but doesn't block execution.
			logger.Info("Brain ML would veto (observe-only, proceeding)",
				logger.String("opp_id", opp.ID),
				logger.String("chain", chain),
				logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
				logger.String("confidence", confidence.String()),
				logger.String("reason", vetoReason),
			)
		}
		// Brain says execute or is unavailable → proceed
	}

	// Gate 8: Opportunity dedup — don't execute same opportunity twice within 30s.
	// Include pool addresses from the route in the dedup key.
	// opp.Key is token-pair-based (e.g., "WETH/USDC"), so two different routes
	// for the same pair (pool A vs pool B) would collide. By appending pool addresses,
	// we allow different routes for the same token pair to execute independently.
	dedupKey := opp.Key
	if dedupKey == "" {
		dedupKey = opp.ID
	}
	if len(opp.Path) > 0 {
		var routeSuffix strings.Builder
		for _, leg := range opp.Path {
			if leg != nil && leg.Pool != "" {
				routeSuffix.WriteString("|")
				routeSuffix.WriteString(leg.Pool)
			}
		}
		if routeSuffix.Len() > 0 {
			dedupKey += routeSuffix.String()
		}
	}
	if _, alreadyProcessed := el.recentOpps.LoadOrStore(dedupKey, time.Now()); alreadyProcessed {
		logger.Debug("Opportunity already processed recently, skipping",
			logger.String("opp_id", opp.ID),
			logger.String("key", dedupKey),
		)
		el.totalSkipped.Add(1)
		return
	}

	// All gates passed — execute
	logger.Info("DISPATCH: ALL GATES PASSED — executing opportunity",
		logger.String("opp_id", opp.ID),
		logger.String("chain", chain),
		logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
		logger.String("spread_pct", opp.SpreadPct.String()),
	)

	// Run processOpportunity in a goroutine so the chain worker isn't blocked.
	// A slow Execute() call must not stall queued opportunities.
	// In onchain mode the executor handles its own nonce ordering, so sequential
	// processing in the chain worker is unnecessary.
	go el.processOpportunity(opp)
}

// processOpportunity — the hot path, must be FAST

func (el *ExecutionLoop) processOpportunity(opp *detector.Opportunity) {
	startTime := time.Now()
	chain := opp.Chain

	// ONCHAIN MODE: skip raw unit conversion and flash calculation — the
	// AvalancheOnchainExecutor handles its own amount/flash/step mapping
	// using the on-chain contract directly. convertToRawUnits requires token
	// USD price which is unavailable for many tokens; onchain executor uses
	// opp.OptimalAmountIn directly instead.
	if el.executor.config.Executor.Mode == config.ExecutorModeOnchain {
		// Per-chain ready check — don't block BSC when Avalanche is not ready
		switch chain {
		case "avalanche":
			if el.executor.avalancheOnchain == nil || !el.executor.avalancheOnchain.IsReady() {
				logger.Warn("DISPATCH: avalanche onchain executor NOT READY — opportunity skipped",
					logger.String("opp_id", opp.ID),
					logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
				)
				el.totalSkipped.Add(1)
				return
			}
		case "bsc":
			if el.executor.bscOnchain == nil {
				logger.Warn("DISPATCH: bsc onchain executor NOT READY — opportunity skipped",
					logger.String("opp_id", opp.ID),
					logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
				)
				el.totalSkipped.Add(1)
				return
			}
		case "sonic":
			if el.executor.sonicOnchain == nil || !el.executor.sonicOnchain.IsReady() {
				logger.Warn("DISPATCH: sonic onchain executor NOT READY — opportunity skipped",
					logger.String("opp_id", opp.ID),
					logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
				)
				el.totalSkipped.Add(1)
				return
			}
		default:
			logger.Warn("DISPATCH: unknown chain for onchain mode — opportunity skipped",
				logger.String("opp_id", opp.ID),
				logger.String("chain", chain),
			)
			el.totalSkipped.Add(1)
			return
		}
		req := &ExecutionRequest{
			Opportunity: opp,
			Deadline:    time.Now().Add(5 * time.Second),
		}
		el.totalExecuted.Add(1)
		// 3s timeout instead of 15s — arbitrage is time-sensitive,
		// stale execution wastes gas and blocks the pipeline.
		execCtx, execCancel := context.WithTimeout(el.ctx, 3*time.Second)
		defer execCancel()
		result, execErr := el.executor.Execute(execCtx, req)
		elapsed := time.Since(startTime)
		if execErr != nil || result == nil || result.Status == ExecutionStatusFailed || result.Status == ExecutionStatusReverted {
			el.handleFailure(chain, opp, result, execErr, elapsed)
		} else if result.Status == ExecutionStatusCancelled {
			el.totalCancelled.Add(1)
			logger.Warn("EXECUTION CANCELLED — opportunity dropped before TX send",
				logger.String("opp_id", opp.ID),
				logger.String("chain", chain),
				logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
				logger.String("reason", result.Error),
				logger.String("elapsed", elapsed.String()),
			)
		} else {
			el.handleSuccess(chain, opp, result, elapsed)
		}
		return
	}

	// 1. Convert USD amount to RAW token units (~0ms, all local math)
	rawAmountIn, tokenDecimals, tokenPriceUSD, err := el.convertToRawUnits(opp)
	if err != nil {
		logger.Warn("Failed to convert opportunity amount to raw units",
			logger.String("opp_id", opp.ID),
			logger.String("chain", chain),
			logger.Err(err),
		)
		el.totalSkipped.Add(1)
		return
	}

	// 2. Calculate optimal flash amount from pool liquidity (~0ms)
	flashAmountRaw := el.calculateFlashAmount(opp, tokenPriceUSD, tokenDecimals)
	// Use the larger of optimal raw amount and flash amount
	if flashAmountRaw != nil && flashAmountRaw.Sign() > 0 && flashAmountRaw.Cmp(rawAmountIn) > 0 {
		rawAmountIn = flashAmountRaw
	}

	// Log flash token details for debugging
	if len(opp.Path) > 0 && opp.Path[0] != nil {
		logger.Info("Flash amount calculated",
			logger.String("opp_id", opp.ID),
			logger.String("flash_token", opp.Path[0].TokenIn),
			logger.Int("decimals", int(tokenDecimals)),
			logger.String("raw_amount", rawAmountIn.String()),
			logger.String("token_price_usd", tokenPriceUSD.String()),
		)
	}

	// 3. Select flash source for this chain (~0ms, pre-computed table lookup)
	flashSource, flashPool := el.selectFlashSource(chain, opp)

	// 4. Build ExecutionRequest with chain-aware flash loan source
	req := &ExecutionRequest{
		Opportunity:         opp,
		AmountIn:            rawAmountIn,
		UseFlashLoan:        flashSource != FlashSourceNone,
		Deadline:            time.Now().Add(30 * time.Second),
		FlashSourceOverride: flashSource,
		FlashPoolOverride:   flashPool.Hex(),
		TokenPriceUSD:       tokenPriceUSD,
	}

	el.totalExecuted.Add(1)

	// 5. Execute via contract executor (~200-500ms, RPC calls)
	// estimateGas IS the simulation: if it does not revert, profit is guaranteed by contract.
	// 3s timeout: arbitrage is time-sensitive.
	execCtx, execCancel := context.WithTimeout(el.ctx, 3*time.Second)
	defer execCancel()

	result, execErr := el.executor.Execute(execCtx, req)

	elapsed := time.Since(startTime)

	// 6. Handle result
	if execErr != nil || result == nil || result.Status == ExecutionStatusFailed || result.Status == ExecutionStatusReverted {
		el.handleFailure(chain, opp, result, execErr, elapsed)
	} else if result.Status == ExecutionStatusCancelled {
		// Silently dropped (e.g. blacklisted token) — not a failure, not a success
	} else {
		el.handleSuccess(chain, opp, result, elapsed)
	}

	// 7. Report estimateGas result as simulation data for V2 ML models.
	// In contract mode, estimateGas IS the simulation: revert = unprofitable, success = would profit.
	if el.mlClient != nil && el.mlClient.IsConnected() {
		el.wg.Add(1)
		go func() {
			defer el.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("Panic in reportSimulationToBrain",
						logger.String("opp_id", opp.ID),
						logger.Any("panic", r),
					)
				}
			}()
			wouldSucceed := execErr == nil && result != nil && result.Status == ExecutionStatusConfirmed
			var errMsg string
			if execErr != nil {
				errMsg = execErr.Error()
			} else if result != nil && result.Error != "" {
				errMsg = result.Error
			}
			var simGas decimal.Decimal
			if result != nil && result.GasUsed > 0 {
				simGas = decimal.NewFromInt(int64(result.GasUsed))
			}
			simCtx, simCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer simCancel()
			_ = el.mlClient.TrainOnSimulation(simCtx, &brain.SimulationMLData{
				OpportunityKey:     opp.Key,
				Chain:              opp.Chain,
				Tokens:             opp.TokenPath(),
				DEXes:              opp.DEXes(),
				WouldSucceed:       wouldSucceed,
				SimulatedProfitUSD: opp.EstimatedProfitUSD,
				SimulatedGas:       simGas,
				ErrorMessage:       errMsg,
				TimestampMs:        time.Now().UnixMilli(),
			})
		}()
	}

	// 8. Report to brain ML (async, non-blocking, fire-and-forget with recover)
	el.wg.Add(1)
	go func() {
		defer el.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				logger.Error("Panic in reportToBrain",
					logger.String("opp_id", opp.ID),
					logger.Any("panic", r),
				)
			}
		}()
		el.reportToBrain(opp, result, execErr)
	}()
}

// convertToRawUnits — USD amount to on-chain raw token units

// convertToRawUnits converts the opportunity's OptimalAmountInUSD to raw token
// units (big.Int) for on-chain execution.
// Returns: rawAmount, tokenDecimals, tokenPriceUSD, error.
func (el *ExecutionLoop) convertToRawUnits(opp *detector.Opportunity) (*big.Int, uint8, decimal.Decimal, error) {
	if len(opp.Path) == 0 || opp.Path[0] == nil {
		return nil, 0, decimal.Zero, errNoPath
	}

	firstLeg := opp.Path[0]
	tokenIn := firstLeg.TokenIn

	// Determine token decimals — CRITICAL: wrong decimals = wrong flash amount!
	tokenDecimals := firstLeg.TokenInDec
	if tokenDecimals == 0 {
		tokenLower := strings.ToLower(tokenIn)
		// Check known stablecoins first (USDC/USDT = 6 decimals, not 18!)
		if info, ok := knownStablecoins[tokenLower]; ok {
			tokenDecimals = info.decimals
		} else if dec, ok := knownTokenDecimals[tokenLower]; ok {
			// Check other known non-18-decimal tokens (WBTC = 8 decimals)
			tokenDecimals = dec
		} else {
			tokenDecimals = 18 // default for most EVM tokens (WETH, DAI, etc.)
		}
	}

	// Determine USD amount to convert
	amountUSD := opp.OptimalAmountInUSD
	if amountUSD.IsZero() {
		amountUSD = opp.EstimatedProfitUSD.Mul(decimal.NewFromInt(10)) // rough heuristic
	}
	if amountUSD.IsZero() {
		return nil, 0, decimal.Zero, errZeroAmount
	}

	// If OptimalAmountIn is already set (pre-computed by detector), use it directly
	if opp.OptimalAmountIn != nil && opp.OptimalAmountIn.Sign() > 0 {
		// Still need to determine token price for flash amount calculation
		tokenPriceUSD := el.resolveTokenPriceUSD(opp.Chain, tokenIn, tokenDecimals, firstLeg)
		return new(big.Int).Set(opp.OptimalAmountIn), tokenDecimals, tokenPriceUSD, nil
	}

	// Resolve token price in USD
	tokenPriceUSD := el.resolveTokenPriceUSD(opp.Chain, tokenIn, tokenDecimals, firstLeg)
	if tokenPriceUSD.IsZero() {
		return nil, 0, decimal.Zero, errNoPriceData
	}

	// Convert: rawAmount = (amountUSD / tokenPriceUSD) * 10^decimals
	// All decimal math — no float64
	tokenAmount := amountUSD.Div(tokenPriceUSD) // amount in whole tokens
	scaleFactor := decimal.New(1, int32(tokenDecimals))
	rawDecimal := tokenAmount.Mul(scaleFactor)

	// Convert decimal to big.Int (truncate fractional part)
	rawAmountIn := rawDecimal.BigInt()
	if rawAmountIn.Sign() <= 0 {
		return nil, 0, decimal.Zero, errZeroAmount
	}

	return rawAmountIn, tokenDecimals, tokenPriceUSD, nil
}

// resolveTokenPriceUSD attempts multiple strategies to get a token's USD price.
// Returns decimal.Zero if all strategies fail.
func (el *ExecutionLoop) resolveTokenPriceUSD(chain, tokenAddr string, decimals uint8, leg *detector.TradeLeg) decimal.Decimal {
	tokenLower := strings.ToLower(tokenAddr)

	// Chain-specific configurations
	type chainPriceConfig struct {
		wrappedNative string
		stablecoins   []string // ordered by liquidity (most liquid first)
		dexes         []string // ordered by liquidity
	}

	chainConfigs := map[string]chainPriceConfig{
		"avalanche": {
			wrappedNative: "0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7", // WAVAX
			stablecoins: []string{
				"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e", // USDC (native)
				"0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7", // USDT (native)
				"0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664", // USDC.e (bridged)
				"0xc7198437980c041c805a1edcba50c1ce5db95118", // USDT.e (bridged)
				"0xd586e7f844cea2f87f50152665bcbc2c279d8d70", // DAI.e (bridged)
			},
			dexes: []string{"pangolin", "traderjoe_v2", "traderjoe_lb", "sushiswap", "uniswap_v3", "uniswap_v2", "pancakeswap_v3", "sushiswap_v3"},
		},
		"base": {
			wrappedNative: "0x4200000000000000000000000000000000000006", // WETH
			stablecoins: []string{
				"0x833589fcd6edb6e08f4c7c32d4f71b54bda02913", // USDC (native)
				"0xd9aaec86b65d86f6a7b5b1b0c42ffa531710b6ca", // USDbC (bridged)
				"0x50c5725949a6f0c72e6c4a641f24049a917db0cb", // DAI
			},
			dexes: []string{"aerodrome", "uniswap_v3", "baseswap", "sushiswap", "uniswap_v2", "swapbased", "pancakeswap_v3"},
		},
		"arbitrum": {
			wrappedNative: "0x82af49447d8a07e3bd95bd0d56f35241523fbab1", // WETH
			stablecoins: []string{
				"0xaf88d065e77c8cc2239327c5edb3a432268e5831", // USDC (native)
				"0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9", // USDT
				"0xff970a61a04b1ca14834a43f5de4533ebddb5cc8", // USDC.e (bridged)
				"0xda10009cbd5d07dd0cecc66161fc93d7c9000da1", // DAI
			},
			dexes: []string{"uniswap_v3", "sushiswap", "camelot", "uniswap_v2", "pancakeswap_v3", "camelot_v3", "ramses_v2"},
		},
		"bsc": {
			wrappedNative: "0xbb4cdb9cbd36b01bd1cbaebf2de08d9173bc095c", // WBNB
			stablecoins: []string{
				"0x55d398326f99059ff775485246999027b3197955", // USDT
				"0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d", // USDC
				"0xe9e7cea3dedca5984780bafc599bd69add087d56", // BUSD
			},
			dexes: []string{"pancakeswap_v2", "pancakeswap_v3", "biswap"},
		},
		"polygon": {
			wrappedNative: "0x0d500b1d8e8ef31e21c99d1db9a6444d3adf1270", // WMATIC
			stablecoins: []string{
				"0x3c499c542cef5e3811e1192ce70d8cc03d5c3359", // USDC (native)
				"0xc2132d05d31c914a87c6611c10748aeb04b58e8f", // USDT
				"0x2791bca1f2de4661ed88a30c99a7a9449aa84174", // USDC.e (bridged)
			},
			dexes: []string{"uniswap_v3", "uniswap_v2", "sushiswap", "quickswap"},
		},
	}

	cfg, hasConfig := chainConfigs[chain]

	// Strategy 1: Known stablecoin → $1
	if _, ok := knownStablecoins[tokenLower]; ok {
		return decimal.NewFromInt(1)
	}

	// Strategy 2: StateManager "token/USD" price feed
	for _, key := range []string{tokenAddr + "/USD", tokenLower + "/USD"} {
		if price, ok := el.state.GetPrice(chain, key, ""); ok && price != nil && !price.Value.IsZero() {
			return price.Value
		}
	}

	if !hasConfig {
		// No chain config — skip DEX-based strategies
		return decimal.Zero
	}

	// Strategy 3: Direct pair token/stablecoin on any DEX
	// Real-time price from DEX reserves — works for ANY token with a stablecoin pair.
	for _, stable := range cfg.stablecoins {
		for _, dex := range cfg.dexes {
			if price, ok := el.state.GetPriceFloat(chain, dex, tokenLower, stable); ok && price > 0 {
				return decimal.NewFromFloat(price)
			}
		}
	}

	// Strategy 4: Two-hop via wrapped native
	// token/WAVAX price × WAVAX/USD price = token/USD price
	// This resolves ALL tokens that have a pair with the chain's native token.
	if !strings.EqualFold(tokenAddr, cfg.wrappedNative) {
		// Step A: Get token/wrappedNative price from any DEX
		var tokenPerNative float64
		for _, dex := range cfg.dexes {
			if price, ok := el.state.GetPriceFloat(chain, dex, tokenLower, cfg.wrappedNative); ok && price > 0 {
				tokenPerNative = price
				break
			}
		}
		if tokenPerNative > 0 {
			// Step B: Get wrappedNative/USD price from any DEX+stablecoin pair
			var nativeUSD float64
			for _, stable := range cfg.stablecoins {
				for _, dex := range cfg.dexes {
					if price, ok := el.state.GetPriceFloat(chain, dex, cfg.wrappedNative, stable); ok && price > 0 {
						nativeUSD = price
						break
					}
				}
				if nativeUSD > 0 {
					break
				}
			}
			// Step C: Fallback to CoinGecko for native price
			if nativeUSD == 0 {
				if cgPrice, ok := el.state.GetNativeTokenPrice(chain); ok && cgPrice.IsPositive() {
					nativeUSD, _ = cgPrice.Float64()
				}
			}
			if nativeUSD > 0 {
				return decimal.NewFromFloat(tokenPerNative * nativeUSD)
			}
		}
	}

	// Strategy 5: Wrapped native token direct price
	// If the token IS the wrapped native, get its USD price.
	if strings.EqualFold(tokenAddr, cfg.wrappedNative) {
		for _, stable := range cfg.stablecoins {
			for _, dex := range cfg.dexes {
				if price, ok := el.state.GetPriceFloat(chain, dex, cfg.wrappedNative, stable); ok && price > 0 {
					return decimal.NewFromFloat(price)
				}
			}
		}
		// Fallback: CoinGecko cached price
		if price, ok := el.state.GetNativeTokenPrice(chain); ok && price.IsPositive() {
			return price
		}
	}

	// Strategy 6: Derive from leg reserves
	// If the leg has reserves and the other token's price is known (stablecoin or native),
	// compute from reserve ratio.
	if leg != nil && leg.Reserves != nil &&
		leg.Reserves.Reserve0 != nil && leg.Reserves.Reserve0.Sign() > 0 &&
		leg.Reserves.Reserve1 != nil && leg.Reserves.Reserve1.Sign() > 0 {

		otherToken := leg.TokenOut
		otherDecimals := leg.TokenOutDec
		if otherDecimals == 0 {
			otherDecimals = 18
		}

		// Get the other token's USD price (recursive but bounded: stablecoins return immediately)
		var otherPriceUSD decimal.Decimal
		if _, isStable := knownStablecoins[strings.ToLower(otherToken)]; isStable {
			otherPriceUSD = decimal.NewFromInt(1)
		} else if strings.EqualFold(otherToken, cfg.wrappedNative) {
			// Try to get native price without recursion
			for _, stable := range cfg.stablecoins {
				for _, dex := range cfg.dexes {
					if price, ok := el.state.GetPriceFloat(chain, dex, cfg.wrappedNative, stable); ok && price > 0 {
						otherPriceUSD = decimal.NewFromFloat(price)
						break
					}
				}
				if otherPriceUSD.IsPositive() {
					break
				}
			}
			if otherPriceUSD.IsZero() {
				if cgPrice, ok := el.state.GetNativeTokenPrice(chain); ok && cgPrice.IsPositive() {
					otherPriceUSD = cgPrice
				}
			}
		}

		if otherPriceUSD.IsPositive() {
			r0Dec := decimal.NewFromBigInt(leg.Reserves.Reserve0, 0)
			r1Dec := decimal.NewFromBigInt(leg.Reserves.Reserve1, 0)
			scale0 := decimal.New(1, int32(decimals))
			scale1 := decimal.New(1, int32(otherDecimals))

			if !r0Dec.IsZero() && !scale0.IsZero() && !scale1.IsZero() {
				r0Human := r0Dec.Div(scale0)
				r1Human := r1Dec.Div(scale1)

				// UniV2 reserve ordering: token0 < token1 by address
				if tokenLower < strings.ToLower(otherToken) {
					// tokenAddr IS token0, otherToken IS token1
					if !r0Human.IsZero() {
						return r1Human.Div(r0Human).Mul(otherPriceUSD)
					}
				} else {
					// tokenAddr IS token1, otherToken IS token0
					if !r1Human.IsZero() {
						return r0Human.Div(r1Human).Mul(otherPriceUSD)
					}
				}
			}
		}
	}

	// All strategies failed
	return decimal.Zero
}

// calculateFlashAmount — determine optimal borrow amount from liquidity

// calculateFlashAmount determines the optimal flash loan amount based on
// spread magnitude and available pool liquidity.
// If brain ML is connected, it asks the brain for a recommendation first.
// Falls back to a heuristic if brain is unavailable or returns an error.
// Returns nil if flash loan is not recommended.
func (el *ExecutionLoop) calculateFlashAmount(opp *detector.Opportunity, tokenPriceUSD decimal.Decimal, decimals uint8) *big.Int {
	if tokenPriceUSD.IsZero() {
		return nil
	}

	// Snapshot config values to avoid holding lock during brain ML call
	el.configMu.RLock()
	maxFlash := el.maxFlashAmountUSD
	minFlash := el.minFlashAmountUSD
	el.configMu.RUnlock()

	// Compute pool liquidity USD (needed by both brain and heuristic)

	liquidityUSD := opp.AvailableLiquidityUSD
	if liquidityUSD.IsZero() {
		// Fallback: estimate from first leg reserves
		if len(opp.Path) > 0 && opp.Path[0] != nil && opp.Path[0].Reserves != nil {
			r := opp.Path[0].Reserves
			if r.Reserve0 != nil && r.Reserve0.Sign() > 0 {
				// Rough estimate: reserve0 tokens * price * 2 (both sides)
				r0Dec := decimal.NewFromBigInt(r.Reserve0, 0)
				scale := decimal.New(1, int32(decimals))
				if !scale.IsZero() {
					r0Human := r0Dec.Div(scale)
					liquidityUSD = r0Human.Mul(tokenPriceUSD).Mul(decimal.NewFromInt(2))
				}
			}
		}
	}

	if liquidityUSD.IsZero() || liquidityUSD.IsNegative() {
		return nil
	}

	// Estimate pool reserves USD

	poolReserveUSD := liquidityUSD // best available approximation

	// Convert gas price: opp.GasPrice is in wei, brain expects Gwei

	gasPriceGwei := decimal.Zero
	if opp.GasPrice > 0 {
		gasPriceGwei = decimal.NewFromInt(int64(opp.GasPrice)).Div(decimal.NewFromInt(1_000_000_000))
	}

	// Try Brain ML first (graceful degradation)

	if el.mlClient != nil && el.mlClient.IsConnected() {
		brainCtx, brainCancel := context.WithTimeout(el.ctx, 2*time.Second)
		brainResult, brainErr := el.mlClient.CalculateFlashAmount(
			brainCtx,
			opp.Chain,
			string(opp.Type),
			opp.SpreadPct,
			liquidityUSD,
			opp.EstimatedProfitUSD,
			gasPriceGwei,
			poolReserveUSD,
			maxFlash,
			minFlash,
			opp.TokenPath(),
			opp.DEXes(),
		)
		brainCancel()

		if brainErr == nil && brainResult != nil {
			logger.Info("Brain ML flash amount recommendation",
				logger.String("opp_id", opp.ID),
				logger.String("chain", opp.Chain),
				logger.String("recommended_usd", brainResult.RecommendedFlashUSD.String()),
				logger.String("confidence", brainResult.Confidence.String()),
				logger.String("fraction_pct", brainResult.FractionPct.String()),
				logger.String("risk_score", brainResult.RiskScore.String()),
				logger.Bool("use_flash_loan", brainResult.UseFlashLoan),
				logger.String("reasoning", brainResult.Reasoning),
			)

			if brainResult.UseFlashLoan && brainResult.RecommendedFlashUSD.IsPositive() {
				flashUSD := brainResult.RecommendedFlashUSD

				// Hard cap: never borrow more than 30% of pool liquidity
				brainMaxLiq := liquidityUSD.Mul(decimal.NewFromInt(30)).Div(decimal.NewFromInt(100))
				if flashUSD.GreaterThan(brainMaxLiq) {
					flashUSD = brainMaxLiq
				}
				// Safety clamp: never exceed configured bounds even if brain says so
				if flashUSD.GreaterThan(maxFlash) {
					flashUSD = maxFlash
				}
				if flashUSD.LessThan(minFlash) {
					if brainMaxLiq.GreaterThanOrEqual(minFlash) {
						flashUSD = minFlash
					}
					// else: pool is small, use brain's recommendation capped by liquidity
				}

				// Convert USD to raw token units
				tokenAmount := flashUSD.Div(tokenPriceUSD)
				scaleFactor := decimal.New(1, int32(decimals))
				rawDecimal := tokenAmount.Mul(scaleFactor)

				rawAmount := rawDecimal.BigInt()
				if rawAmount.Sign() > 0 {
					return rawAmount
				}
			}

			// Brain said don't use flash loan — return nil (use own funds)
			if !brainResult.UseFlashLoan {
				return nil
			}
		} else if brainErr != nil {
			logger.Debug("Brain ML flash amount unavailable, falling back to heuristic",
				logger.String("opp_id", opp.ID),
				logger.Err(brainErr),
			)
		}
	}

	// Heuristic fallback (brain unavailable or returned error)
	//
	// Uses AMM optimal formula + price impact limit instead of fixed fractions.
	// 1. Try analytical optimal: sqrt(reserveIn * reserveOut * fee) − reserveIn
	// 2. Apply 1% price impact cap: max = reserveIn * 100 / (10000 − 100)
	// 3. Fall back to spread-based fraction if no reserves available.

	var flashUSD decimal.Decimal
	usedFormula := false

	// Try formula-based calculation if reserves available
	if len(opp.Path) >= 2 && opp.Path[0] != nil && opp.Path[0].Reserves != nil {
		r := opp.Path[0].Reserves
		if r.Reserve0 != nil && r.Reserve0.Sign() > 0 && r.Reserve1 != nil && r.Reserve1.Sign() > 0 {
			fee1 := opp.Path[0].PoolFee
			if fee1 == 0 {
				fee1 = 30 // default V2 0.3%
			}
			if fee1 > 200 {
				fee1 = 30 // sanity cap
			}

			// For 2-leg routes with reserves on both pools, use full 2-pool formula
			var analyticalOpt *big.Int
			if opp.Path[1] != nil && opp.Path[1].Reserves != nil {
				r2 := opp.Path[1].Reserves
				if r2.Reserve0 != nil && r2.Reserve0.Sign() > 0 && r2.Reserve1 != nil && r2.Reserve1.Sign() > 0 {
					fee2 := opp.Path[1].PoolFee
					if fee2 == 0 {
						fee2 = 30
					}
					if fee2 > 200 {
						fee2 = 30
					}
					analyticalOpt = computeOptimalAmountV2TwoPool(
						r.Reserve0, r.Reserve1, r2.Reserve0, r2.Reserve1, fee1, fee2,
					)
				}
			}

			// Fall back to simplified formula if 2-pool didn't work
			if analyticalOpt == nil {
				analyticalOpt = computeOptimalAmountSimple(r.Reserve0, r.Reserve1, fee1)
			}

			if analyticalOpt != nil && analyticalOpt.Sign() > 0 {
				// Apply 1% price impact limit on first pool's input reserve
				var reserveIn *big.Int
				if r.Reserve0 != nil && r.Reserve0.Sign() > 0 {
					reserveIn = r.Reserve0
				}
				if reserveIn != nil {
					impactLimit := computeMaxInputForPriceImpact(reserveIn, 100) // 100 bps = 1%
					if impactLimit != nil && analyticalOpt.Cmp(impactLimit) > 0 {
						analyticalOpt = impactLimit
					}
				}

				// Convert token amount to USD
				optTokens := decimal.NewFromBigInt(analyticalOpt, 0)
				scale := decimal.New(1, int32(decimals))
				if !scale.IsZero() {
					optHuman := optTokens.Div(scale)
					flashUSD = optHuman.Mul(tokenPriceUSD)
					usedFormula = true

					logger.Debug("Flash amount: AMM formula used",
						logger.String("opp_id", opp.ID),
						logger.String("flash_usd", flashUSD.StringFixed(2)),
						logger.String("optimal_tokens", optHuman.StringFixed(6)),
						logger.String("method", "analytical"),
					)
				}
			}
		}
	}

	// Fall back to spread-based fraction if formula unavailable
	if !usedFormula {
		spread := opp.SpreadPct
		var fractionPct decimal.Decimal
		switch {
		case spread.GreaterThanOrEqual(decimal.NewFromInt(5)):
			fractionPct = decimal.NewFromInt(5) // 5% of liquidity
		case spread.GreaterThanOrEqual(decimal.NewFromInt(2)):
			fractionPct = decimal.NewFromInt(3) // 3% of liquidity
		case spread.GreaterThanOrEqual(decimal.NewFromInt(1)):
			fractionPct = decimal.NewFromInt(2) // 2% of liquidity
		default:
			fractionPct = decimal.NewFromInt(1) // 1% of liquidity
		}
		flashUSD = liquidityUSD.Mul(fractionPct).Div(decimal.NewFromInt(100))
	}

	// Hard cap: never borrow more than 80% of pool liquidity
	maxLiquidityFraction := liquidityUSD.Mul(decimal.NewFromInt(80)).Div(decimal.NewFromInt(100))
	if flashUSD.GreaterThan(maxLiquidityFraction) {
		flashUSD = maxLiquidityFraction
	}

	// Clamp to configured bounds — but ONLY if it doesn't violate liquidity cap
	if flashUSD.GreaterThan(maxFlash) {
		flashUSD = maxFlash
	}
	// Min flash: only apply if pool has enough liquidity to support it
	if flashUSD.LessThan(minFlash) {
		if maxLiquidityFraction.GreaterThanOrEqual(minFlash) {
			// Pool is big enough — use minimum
			flashUSD = minFlash
		}
		// else: pool is small, use whatever fraction we calculated (may be < minFlash)
		// simulate() will validate if it's still profitable
	}

	// Convert USD to raw token units: rawAmount = (flashUSD / tokenPriceUSD) * 10^decimals
	tokenAmount := flashUSD.Div(tokenPriceUSD)
	scaleFactor := decimal.New(1, int32(decimals))
	rawDecimal := tokenAmount.Mul(scaleFactor)

	rawAmount := rawDecimal.BigInt()
	if rawAmount.Sign() <= 0 {
		return nil
	}

	return rawAmount
}

// selectFlashSource — pick the best flash loan provider for a chain

// selectFlashSource returns the flash loan source and pool address for a chain.
// Returns (FlashSourceNone, zeroAddress) if no flash loan is available.
func (el *ExecutionLoop) selectFlashSource(chain string, opp *detector.Opportunity) (FlashSource, common.Address) {
	providers, ok := chainFlashProviders[chain]
	if !ok {
		// Unknown chain — default to own funds
		return FlashSourceNone, common.Address{}
	}

	// Build set of pools in the trade path to avoid borrowing from a pool we trade against.
	// Borrowing from the same pool causes INSUFFICIENT_LIQUIDITY revert.
	tradePoolSet := make(map[string]bool, len(opp.Path))
	for _, leg := range opp.Path {
		if leg != nil && leg.Pool != "" {
			tradePoolSet[strings.ToLower(leg.Pool)] = true
		}
	}

	for _, p := range providers {
		switch p.source {
		case FlashSourceBalancer:
			// Balancer vault — ALWAYS use if configured.
			// 0% fee, separate from trade pools, huge liquidity for major tokens.
			// If the token isn't available in Balancer, estimateGas will catch the revert.
			if p.vault == "" {
				continue
			}
			return p.source, common.HexToAddress(p.vault)
		case FlashSourceUniswapV2, FlashSourceUniswapV3:
			// CRITICAL: Never borrow from a pool that is part of the trade path.
			// Doing so causes INSUFFICIENT_LIQUIDITY revert because the flash callback
			// tries to swap in a pool that already has outstanding borrowed reserves.
			//
			// Strategy: find a pool from the path that is NOT being traded in.
			// For multi-leg arb (A→B→C→A), we can borrow from pool C/A if trading A/B and B/C.
			// If no safe pool exists, fall through to own funds.
			flashPool := el.findFlashPoolOutsidePath(opp, tradePoolSet)
			if flashPool != "" {
				return p.source, common.HexToAddress(flashPool)
			}
			// No separate flash pool available — try next provider
			logger.Debug("No flash pool outside trade path, skipping",
				logger.String("chain", chain),
				logger.String("source", p.name),
				logger.String("opportunity_id", opp.ID),
			)
			continue
		case FlashSourceNone:
			return FlashSourceNone, common.Address{}
		}
	}

	return FlashSourceNone, common.Address{}
}

// findFlashPoolOutsidePath looks for a V2-compatible pool containing the input token
// that is NOT part of the trade path. Returns empty string if none found.
func (el *ExecutionLoop) findFlashPoolOutsidePath(opp *detector.Opportunity, tradePoolSet map[string]bool) string {
	if len(opp.Path) == 0 || opp.Path[0] == nil {
		return ""
	}

	inputToken := strings.ToLower(opp.Path[0].TokenIn)
	if inputToken == "" {
		return ""
	}

	// Ask the state manager for all known pools containing the input token on this chain.
	// Look for one that is NOT in the trade path.
	chain := opp.Chain
	pools := el.state.GetPoolsForToken(chain, inputToken)
	for _, pool := range pools {
		poolLower := strings.ToLower(pool)
		if !tradePoolSet[poolLower] {
			return pool
		}
	}

	return ""
}

// Circuit breaker — per-chain

// getBreaker returns or creates the circuit breaker for a chain.
func (el *ExecutionLoop) getBreaker(chain string) *chainBreaker {
	val, _ := el.breakers.LoadOrStore(chain, &chainBreaker{})
	cb, ok := val.(*chainBreaker)
	if !ok {
		cb = &chainBreaker{}
		el.breakers.Store(chain, cb)
	}
	return cb
}

// isCircuitOpen returns true if the chain's circuit breaker is tripped.
func (el *ExecutionLoop) isCircuitOpen(chain string) bool {
	cb := el.getBreaker(chain)
	cb.mu.Lock()
	defer cb.mu.Unlock()

	el.configMu.RLock()
	cbMax := el.circuitBreakerMax
	el.configMu.RUnlock()

	if cb.failures < cbMax {
		return false
	}

	// Check if pause period has elapsed
	if time.Now().After(cb.pauseUntil) {
		// Reset — give the chain another chance
		cb.failures = 0
		return false
	}

	return true
}

// recordChainSuccess resets the failure counter for a chain.
// Use defer Unlock for panic safety.
func (el *ExecutionLoop) recordChainSuccess(chain string) {
	cb := el.getBreaker(chain)
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures = 0
}

// recordChainRevert increments the failure counter and potentially trips the breaker.
func (el *ExecutionLoop) recordChainRevert(chain string) {
	el.configMu.RLock()
	cbMax := el.circuitBreakerMax
	cbPause := el.circuitBreakerPause
	el.configMu.RUnlock()

	cb := el.getBreaker(chain)
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures++
	if cb.failures >= cbMax {
		cb.pauseUntil = time.Now().Add(cbPause)
		logger.Warn("Circuit breaker TRIPPED for chain",
			logger.String("chain", chain),
			logger.Int("failures", cb.failures),
			logger.String("pause_until", cb.pauseUntil.Format(time.RFC3339)),
		)
	}
}

// Gas budget — daily tracking with midnight reset

// isDailyGasBudgetExceeded returns true if today's gas spending exceeds the limit.
func (el *ExecutionLoop) isDailyGasBudgetExceeded() bool {
	el.configMu.RLock()
	maxGas := el.maxDailyGasLossUSD
	el.configMu.RUnlock()

	el.dailyGasMu.Lock()
	defer el.dailyGasMu.Unlock()
	el.maybeResetDailyGas()
	return el.dailyGasSpent.GreaterThanOrEqual(maxGas)
}

// recordGasSpent adds gas cost to today's running total.
func (el *ExecutionLoop) recordGasSpent(gasCostUSD decimal.Decimal) {
	el.dailyGasMu.Lock()
	defer el.dailyGasMu.Unlock()
	el.maybeResetDailyGas()
	el.dailyGasSpent = el.dailyGasSpent.Add(gasCostUSD)
}

// getDailyGasSpent returns today's total gas spending.
func (el *ExecutionLoop) getDailyGasSpent() decimal.Decimal {
	el.dailyGasMu.Lock()
	defer el.dailyGasMu.Unlock()
	el.maybeResetDailyGas()
	return el.dailyGasSpent
}

// maybeResetDailyGas resets the counter if the date has changed.
// Caller MUST hold dailyGasMu.
func (el *ExecutionLoop) maybeResetDailyGas() {
	today := time.Now().UTC().Format("2006-01-02")
	if el.dailyGasDate != today {
		if !el.dailyGasSpent.IsZero() {
			logger.Info("Daily gas budget reset (new day)",
				logger.String("previous_date", el.dailyGasDate),
				logger.String("previous_spent", el.dailyGasSpent.String()),
			)
		}
		el.dailyGasDate = today
		el.dailyGasSpent = decimal.Zero
	}
}

// Result handlers — success / failure

// handleSuccess processes a successful execution.
func (el *ExecutionLoop) handleSuccess(chain string, opp *detector.Opportunity, result *ExecutionResult, elapsed time.Duration) {
	el.totalSuccess.Add(1)
	el.recordChainSuccess(chain)

	profit := decimal.Zero
	gasCost := decimal.Zero
	txHash := ""
	if result != nil {
		profit = result.ActualProfitUSD
		gasCost = result.GasCostUSD
		txHash = result.TxHash
	}

	// Track gas spending
	el.recordGasSpent(gasCost)

	// Track profit
	el.profitMu.Lock()
	el.totalProfitUSD = el.totalProfitUSD.Add(profit)
	el.profitMu.Unlock()

	logger.Info("Execution SUCCESS",
		logger.String("opp_id", opp.ID),
		logger.String("chain", chain),
		logger.String("profit_usd", profit.String()),
		logger.String("gas_cost_usd", gasCost.String()),
		logger.String("tx_hash", txHash),
		logger.Int64("elapsed_ms", elapsed.Milliseconds()),
		logger.String("spread_pct", opp.SpreadPct.String()),
		logger.Int("path_len", len(opp.Path)),
	)
}

// handleFailure processes a failed execution.
func (el *ExecutionLoop) handleFailure(chain string, opp *detector.Opportunity, result *ExecutionResult, execErr error, elapsed time.Duration) {
	el.totalReverts.Add(1)
	el.recordChainRevert(chain)

	gasCost := decimal.Zero
	txHash := ""
	errMsg := ""
	if result != nil {
		gasCost = result.GasCostUSD
		txHash = result.TxHash
		errMsg = result.Error
	}
	if execErr != nil && errMsg == "" {
		errMsg = execErr.Error()
	}

	// Track gas spending even on failure (gas is still consumed)
	el.recordGasSpent(gasCost)

	logger.Warn("Execution FAILED",
		logger.String("opp_id", opp.ID),
		logger.String("chain", chain),
		logger.String("error", errMsg),
		logger.String("gas_cost_usd", gasCost.String()),
		logger.String("tx_hash", txHash),
		logger.Int64("elapsed_ms", elapsed.Milliseconds()),
		logger.String("expected_profit_usd", opp.EstimatedProfitUSD.String()),
		logger.String("spread_pct", opp.SpreadPct.String()),
	)
}

// reportToBrain — async ML training callback

// reportToBrain sends the trade result to the Brain ML for training.
// Runs in a separate goroutine. Failures are logged but never block execution.
func (el *ExecutionLoop) reportToBrain(opp *detector.Opportunity, result *ExecutionResult, execErr error) {
	if el.mlClient == nil || !el.mlClient.IsConnected() {
		return
	}

	wasSuccess := false
	var actualProfitUSD, actualSlippage, gasUsed, gasPriceGwei decimal.Decimal
	var executionTimeMs int64
	var failureReason, txHash string

	if result != nil {
		wasSuccess = result.Status == ExecutionStatusConfirmed
		actualProfitUSD = result.ActualProfitUSD
		actualSlippage = result.ActualSlippage
		gasUsed = decimal.NewFromInt(int64(result.GasUsed))
		if result.GasPrice > 0 {
			gasPriceGwei = decimal.NewFromInt(int64(result.GasPrice)).Div(decimal.NewFromInt(1000000000))
		}
		executionTimeMs = result.ExecutionTime.Milliseconds()
		txHash = result.TxHash
		failureReason = result.Error
	}
	if execErr != nil && failureReason == "" {
		failureReason = execErr.Error()
	}

	// Classify honeypot result for ML training:
	// - If failure_reason contains "honeypot" → scam token (true negative)
	// - If trade succeeded → token passed honeypot + trade profitable (full positive)
	// - Otherwise → token passed honeypot but trade reverted/failed (partial positive)
	var honeypotResult brain.HoneypotResult
	if strings.Contains(strings.ToLower(failureReason), "honeypot") {
		honeypotResult = brain.HoneypotFailed
	} else if wasSuccess {
		honeypotResult = brain.HoneypotPassedAndExecuted
	} else {
		// Trade reached executor (passed honeypot check in app.go) but failed for other reasons
		honeypotResult = brain.HoneypotPassedButRevert
	}

	tradeData := &brain.TradeMLData{
		OpportunityKey:    opp.Key,
		Chain:             opp.Chain,
		Type:              string(opp.Type),
		Tokens:            opp.TokenPath(),
		DEXes:             opp.DEXes(),
		Success:           wasSuccess,
		ExpectedProfitUSD: opp.EstimatedProfitUSD,
		ActualProfitUSD:   actualProfitUSD,
		ActualSlippage:    actualSlippage,
		GasUsed:           gasUsed,
		GasPriceGwei:      gasPriceGwei,
		ExecutionTimeMs:   executionTimeMs,
		FailureReason:     failureReason,
		TimestampMs:       time.Now().UnixMilli(),
		SpreadPct:         opp.SpreadPct,
		LiquidityUSD:      opp.AvailableLiquidityUSD,
		PoolReserveUSD:    opp.AvailableLiquidityUSD, // Use liquidity as pool reserve estimate
		HoneypotResult:    honeypotResult,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := el.mlClient.TrainOnTradeResult(ctx, tradeData); err != nil {
		logger.Debug("Failed to report trade to brain ML",
			logger.String("opp_id", opp.ID),
			logger.Err(err),
		)
	}

	_ = txHash // included in result for reference but not sent to ML currently
}

// reportSkipToBrain sends a skipped opportunity to Brain ML for what-if analysis.
// Brain can later check if the opportunity would have been profitable (learning from skips).
// Non-blocking, fire-and-forget with recover.
func (el *ExecutionLoop) reportSkipToBrain(opp *detector.Opportunity, reason string) {
	if el.mlClient == nil || !el.mlClient.IsConnected() {
		return
	}

	el.wg.Add(1)
	go func() {
		defer el.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				logger.Error("Panic in reportSkipToBrain",
					logger.String("opp_id", opp.ID),
					logger.Any("panic", r),
				)
			}
		}()

		tradeData := &brain.TradeMLData{
			OpportunityKey:    opp.Key,
			Chain:             opp.Chain,
			Type:              string(opp.Type),
			Tokens:            opp.TokenPath(),
			DEXes:             opp.DEXes(),
			Success:           false,
			ExpectedProfitUSD: opp.EstimatedProfitUSD,
			ActualProfitUSD:   decimal.Zero,
			FailureReason:     "skipped: " + reason,
			TimestampMs:       time.Now().UnixMilli(),
			SpreadPct:         opp.SpreadPct,
			LiquidityUSD:      opp.AvailableLiquidityUSD,
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		if err := el.mlClient.TrainOnTradeResult(ctx, tradeData); err != nil {
			logger.Debug("Failed to report skip to brain ML",
				logger.String("opp_id", opp.ID),
				logger.Err(err),
			)
		}
	}()
}

// GetStats — public stats for API/WS

// GetStats returns a snapshot of execution loop statistics.
// All reads are lock-free (atomic) or use short-held locks.
func (el *ExecutionLoop) GetStats() ExecutionLoopStats {
	el.profitMu.Lock()
	profit := el.totalProfitUSD
	el.profitMu.Unlock()

	return ExecutionLoopStats{
		TotalProcessed: el.totalProcessed.Load(),
		TotalExecuted:  el.totalExecuted.Load(),
		TotalSkipped:   el.totalSkipped.Load(),
		TotalSuccess:   el.totalSuccess.Load(),
		TotalReverts:   el.totalReverts.Load(),
		TotalProfitUSD: profit,
		DailyGasSpent:  el.getDailyGasSpent(),
		QueueLength:    len(el.oppChan),
		TradingMode:    el.GetTradingMode(),
	}
}

// GetStatsAny returns stats as interface{} to satisfy api.ExecutionLoopStatsProvider
// without creating an import cycle.
func (el *ExecutionLoop) GetStatsAny() interface{} {
	return el.GetStats()
}

// Sentinel errors — avoid allocating new error strings in the hot path

type sentinelError string

func (e sentinelError) Error() string { return string(e) }

const (
	errNoPath      sentinelError = "opportunity has no path legs"
	errZeroAmount  sentinelError = "computed raw amount is zero"
	errNoPriceData sentinelError = "could not resolve token USD price"
)
