package detector

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	bcommon "neuroarb/internal/blockchain/common"
	"neuroarb/internal/config"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/limits"
	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
	"neuroarb/pkg/utils"
)

// avalancheFlashLoanable contains tokens that can be borrowed via flash loan on Avalanche.
// Detector skips pairs where neither token is in this set (can't execute via flash loan).
// Must match the tokens from avalanche_graph.go + HasFlashLoanableToken().
var avalancheFlashLoanable = map[string]bool{
	"0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7": true, // WAVAX
	"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e": true, // USDC
	"0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664": true, // USDC.e
	"0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7": true, // USDT
	"0xc7198437980c041c805a1edcba50c1ce5db95118": true, // USDT.e
	"0x49d5c2bdffac6ce2bfdb6640f4f80f226bc10bab": true, // WETH.e
	"0x50b7545627a5162f82a992c33b87adc75187b218": true, // WBTC.e
	"0xd586e7f844cea2f87f50152665bcbc2c279d8d70": true, // DAI.e
	"0x6e84a6216ea6dacc71ee8e6b0a5b7322eebc0fdd": true, // JOE
	"0x152b9d0fdc40c096de345fb23cb0be50e2d82ac3": true, // BTC.b
	"0x2b2c81e08f1af8835a78bb2a90ae924ace0ea4be": true, // sAVAX
	"0xd24c2ad096400b6fbcd2ad8b24e7acbc21a1da64": true, // FRAX
	"0x5947bb275c521040051d82396192181b413227a3": true, // LINK.e
	"0x63a72806098bd3d9520cc43356dd78afe5d386d9": true, // AAVE.e
	"0x5c49b268c9841aff1cc3b0a418ff5c3442ee3f3b": true, // MAI
	"0x00000000efe302beaa2b3e6e1b18d08d69a9012a": true, // GHO
	"0xfc421ad3c883bf9e7c4f42de845c4e4405799e73": true, // ggAVAX
	"0xc891eb4cbdeff6e073e859e987815ed1505c2acd": true, // EUR.e
	"0x5d3a1ff2b6bab83b63cd9ad0787074081a52ef34": true, // USDe
	"0x211cc4dd073734da055fbf44a2b4667d5e5fe5d2": true, // sUSDe
	"0x7bfd4ca2a6cf3a3fddd645d10b323031afe47ff0": true, // AUSD
	"0xed88639a91a4466cf937051d730ef66440e581cd": true, // LUSD
	"0x2f6f07cdcf3588944bf4c42ac74ff24bf56e7590": true, // STG
	"0x8729438eb15e2c8b576fcc6aecda6a148776c0f5": true, // QI
	"0x421107b060a54513da063ca47d06ad43fd9e83bd": true, // COQ
	"0xfe6b19286851da0bcedc41ad8e10f6f045ae5337": true, // SOL
	"0xd501281565bf7789224523144fe5d98e8b28f267": true, // 1INCH.e
	"0x98443b96ea4b0858fdf3219cd13e98c7a4690588": true, // BAT.e
	"0x19860ccb0a68fd4213ab9d8266f7bbf05a8dde98": true, // BUSD.e
	"0xc3048e19e76cb9a3aa9d77d8c03c29fc906e2437": true, // COMP.e
	"0x249848beca43ac405b8102ec90dd5f22ca513c06": true, // CRV.e
	"0x8a0cac13c7da965a312f08ea4229c37869e85cb9": true, // GRT.e
	"0x88128d5119eca09615381831f0203913044376c6": true, // MKR.e
	"0x54bd19b6fad6dc0437a674998a59d441805f1171": true, // SNX.e
	"0x376232309c40518c6af3770882f7d51227bcbc18": true, // SUSHI.e
	"0x29072d78aca7dcdb2897ee06341b27728795eb35": true, // YFI.e
	"0x595a7967f0373fb27548385837ad7fd82f777b9d": true, // ZRX.e
	"0x60781c2586d68229fde47564546784ab3faca982": true, // PNG
	"0x59414b3089ce2af0010e7523dea7e2b35d776ec7": true, // YAK
	"0xce1bffbd5374dac86a2893119683f4911a2f7814": true, // SPELL
	"0xd1c3f94de7e5b45fa4edbba472491a9f4b166fc4": true, // XAVA
	"0x62edc0692bd897d2295872a9ffcac5425011c661": true, // GMX
	"0xb279f8dd152b99ec1d84a489d32c35bc0c7f5674": true, // STEAK
	"0x111111111111ed1d73f860f57b2798b683f2d325": true, // YUSD
	"0xd402427e513ad925d7ce45be603ef60722f129ef": true, // SHRAP
	"0x9c4a94011003b9df994830ef5364d9bacc544b61": true, // BUSD (native)
}

func isAvalancheFlashLoanable(token string) bool {
	return avalancheFlashLoanable[strings.ToLower(token)]
}

// truncAddr safely truncates a token address for logging.
// Prevents index-out-of-bounds panic on short addresses.
func truncAddr(addr string, maxLen int) string {
	if len(addr) <= maxLen {
		return addr
	}
	return addr[:maxLen] + "..."
}

// OpportunityStorage interface for storing/retrieving opportunities
type OpportunityStorage interface {
	SaveOpportunity(ctx context.Context, opp *Opportunity) error
	GetOpportunityHistory(ctx context.Context, chain, oppType string, minProfit decimal.Decimal, offset, limit int) ([]*interfaces.Opportunity, int64, error)
}

// Detector finds arbitrage opportunities
type Detector struct {
	config   *config.Config
	state    *state.StateManager
	storage  OpportunityStorage
	security interfaces.SecurityChecker // honeypot detection

	// Configuration
	minSpreadBps      int
	minProfitUSD      decimal.Decimal
	maxSlippagePct    decimal.Decimal
	maxGasCostUSD     decimal.Decimal
	minLiquidityUSD   decimal.Decimal
	maxPriceImpactPct decimal.Decimal
	maxTradeUSD       decimal.Decimal // Max trade amount from risk settings

	// Token pairs to monitor
	pairs   map[string][]*TokenPair // chain -> pairs
	pairsMu sync.RWMutex

	// Detected opportunities
	opportunities   map[string]*Opportunity
	opportunitiesMu sync.RWMutex

	// Output channel
	opportunityChan chan *Opportunity

	// Event-driven detection (reacts to price updates instantly)
	stateUpdates <-chan state.StateUpdate

	// Brain evaluator callback (returns shouldExecute, reason)
	brainEvaluator func(opp *Opportunity) (bool, string)
	brainEvalMu    sync.RWMutex

	// Expiry callback (called when opportunity expires, for ML training)
	expiryCallback func(opp *Opportunity)
	expiryCbMu     sync.RWMutex

	// Execution callback (called for every opportunity that passes brain evaluation)
	executionCallback func(opp *Opportunity)
	executionCbMu     sync.RWMutex

	// Extra token blacklist checker (e.g. onchain permanent blacklist)
	tokenBlacklistFn   func(chain, token string) bool
	tokenBlacklistFnMu sync.RWMutex

	// OPTIMIZED: Cached base tokens per chain (refreshed periodically)
	baseTokensCache   map[string][]string
	baseTokensCacheMu sync.RWMutex
	// Per-chain timestamps instead of single shared timestamp
	baseTokensLastUpdate map[string]time.Time

	// OPTIMIZED: Cached price graph for triangular arbitrage (refreshed periodically)
	priceGraphCache   map[string]map[string]map[string]map[string]decimal.Decimal // chain -> tokenA -> tokenB -> dex -> price
	priceGraphCacheMu sync.RWMutex
	// Per-chain timestamps instead of single shared timestamp
	priceGraphLastUpdate map[string]time.Time

	// Triangular arbitrage diagnostics
	triDiagMu       sync.Mutex
	triDiagLastLog  time.Time
	triDiagLastScan time.Time
	triDiagPaths    int
	triDiagDetected int

	// Log rate limiting (avoid 2.5GB log spam)
	slippageRejectCount  atomic.Int64
	priceNotFoundLastLog sync.Map // chain:dex → time.Time

	// Diagnostic rate limiters
	diagFeesExceedLog atomic.Int64

	// Stats
	stats   DetectorStats
	statsMu sync.RWMutex

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool
}

// NewDetector creates a new detector
func NewDetector(cfg *config.Config, stateManager *state.StateManager) *Detector {
	ctx, cancel := context.WithCancel(context.Background())

	return &Detector{
		config:               cfg,
		state:                stateManager,
		minSpreadBps:         cfg.Trading.MinSpreadBps,
		minProfitUSD:         decimal.NewFromFloat(cfg.Trading.MinProfitUSD),
		maxSlippagePct:       decimal.NewFromFloat(cfg.Trading.MaxSlippagePct),
		maxGasCostUSD:        decimal.NewFromFloat(cfg.Trading.MaxGasCostUSD),
		minLiquidityUSD:      decimal.NewFromFloat(cfg.Trading.MinLiquidityUSD),
		maxPriceImpactPct:    decimal.NewFromFloat(cfg.Trading.MaxPriceImpactPct),
		maxTradeUSD:          decimal.NewFromFloat(cfg.Trading.MaxPositionUSD),
		pairs:                make(map[string][]*TokenPair),
		opportunities:        make(map[string]*Opportunity),
		opportunityChan:      make(chan *Opportunity, limits.Get().Detector.OpportunityBuffer),
		baseTokensCache:      make(map[string][]string),
		baseTokensLastUpdate: make(map[string]time.Time),
		priceGraphCache:      make(map[string]map[string]map[string]map[string]decimal.Decimal),
		priceGraphLastUpdate: make(map[string]time.Time),
		ctx:                  ctx,
		cancel:               cancel,
	}
}

// isUnsupportedOnchainDEX returns true if the DEX is not supported by the on-chain
// executor. Contract supports V2+V3+LB+Algebra — nothing is filtered.
func isUnsupportedOnchainDEX(_, _ string) bool {
	return false
}

// isV3DEX returns true if the DEX name corresponds to a V3 or Algebra pool.
// Used to filter V3 from triangular price graph (virtual reserves + price multiplication = wrong).
func isV3DEX(dex string) bool {
	return strings.Contains(dex, "_v3") || strings.Contains(dex, "algebra")
}

// isTokenSafeForTrading checks if a token is safe for trading via LOCAL checks only.
// Uses permanent blacklist (from onchain executor, 8900+ tokens) and CheckTokenFast
// (in-memory honeypot cache) — both 0ms, no network calls.
// Unknown tokens (not in any cache or blacklist) are ALLOWED through to preserve
// discovery of new tokens. The execution layer remains the final safety gate.
func (d *Detector) isTokenSafeForTrading(chain, token string) bool {
	// Check 1: Permanent blacklist from onchain executor.
	// Catches TRANSFER_FAILED tokens, repeated gas failures (5+ fails), etc.
	d.tokenBlacklistFnMu.RLock()
	blFn := d.tokenBlacklistFn
	d.tokenBlacklistFnMu.RUnlock()
	if blFn != nil && blFn(chain, token) {
		return false
	}

	// Check 2: Security checker cache (honeypot / tax token detection).
	// CheckTokenFast returns (result, found). If not found, token is unknown — allow it.
	if d.security != nil {
		result, found := d.security.CheckTokenFast(chain, token)
		if found && result != nil {
			if result.IsHoneypot || !result.CanBuy || !result.CanSell {
				return false
			}
		}
		// Not found in cache → unknown token → allow through
	}

	return true
}

// getEnabledChains returns list of enabled chains from config dynamically
func (d *Detector) getEnabledChains() []string {
	var chains []string

	if d.config.Chains.TON.Enabled {
		chains = append(chains, "ton")
	}
	if d.config.Chains.BSC.Enabled {
		chains = append(chains, "bsc")
	}
	if d.config.Chains.Arbitrum.Enabled {
		chains = append(chains, "arbitrum")
	}
	if d.config.Chains.Avalanche.Enabled {
		chains = append(chains, "avalanche")
	}
	if d.config.Chains.Base.Enabled {
		chains = append(chains, "base")
	}
	if d.config.Chains.Solana.Enabled {
		chains = append(chains, "solana")
	}
	if d.config.Chains.Sonic.Enabled {
		chains = append(chains, "sonic")
	}

	logger.Debug("Enabled chains for detection",
		logger.Bool("ton", d.config.Chains.TON.Enabled),
		logger.Bool("bsc", d.config.Chains.BSC.Enabled),
		logger.Bool("arbitrum", d.config.Chains.Arbitrum.Enabled),
		logger.Bool("avalanche", d.config.Chains.Avalanche.Enabled),
		logger.Bool("base", d.config.Chains.Base.Enabled),
		logger.Bool("solana", d.config.Chains.Solana.Enabled),
		logger.Bool("sonic", d.config.Chains.Sonic.Enabled),
	)

	return chains
}

// Start starts the detector
func (d *Detector) Start() error {
	if d.running.Load() {
		return fmt.Errorf("detector already running")
	}

	logger.Info("Starting opportunity detector",
		logger.Int("min_spread_bps", d.minSpreadBps),
		logger.String("min_profit_usd", d.minProfitUSD.String()),
	)

	d.running.Store(true)

	// Subscribe to state updates for EVENT-DRIVEN detection
	// This is the PRIMARY detection mechanism - reacts to price changes instantly
	d.stateUpdates = d.state.Subscribe()
	d.wg.Add(1)
	go d.processStateUpdates()
	logger.Info("Detector subscribed to state updates (event-driven mode)")

	// Start detection loops for each enabled chain (FALLBACK - runs less frequently)
	// Dynamically get enabled chains from config
	logger.Info("Chain config status",
		logger.Bool("ton_enabled", d.config.Chains.TON.Enabled),
		logger.Bool("bsc_enabled", d.config.Chains.BSC.Enabled),
		logger.Bool("arbitrum_enabled", d.config.Chains.Arbitrum.Enabled),
		logger.Bool("base_enabled", d.config.Chains.Base.Enabled),
		logger.Bool("solana_enabled", d.config.Chains.Solana.Enabled),
	)
	chains := d.getEnabledChains()

	for _, chain := range chains {
		// BSC uses dedicated onchain executor + mempool scanner for arb detection.
		// Skip general detector to avoid duplicate/stale opportunity reports.
		if chain == "bsc" {
			logger.Info("Skipping general detector for BSC — handled by onchain executor + mempool")
			continue
		}
		d.wg.Add(1)
		go d.detectLoop(chain)
	}

	// Start opportunity cleaner
	d.wg.Add(1)
	go d.cleanupLoop()

	// Start diagnostic logging
	d.wg.Add(1)
	go d.diagnosticLoop()

	logger.Info("Opportunity detector started (event-driven + fallback polling)")
	return nil
}

// Stop stops the detector
func (d *Detector) Stop() error {
	if !d.running.Load() {
		return nil
	}

	logger.Info("Stopping opportunity detector")

	d.running.Store(false)
	d.cancel()

	// Wait for goroutines to stop BEFORE closing channel
	// to prevent panic from send-on-closed-channel
	d.wg.Wait()

	close(d.opportunityChan)

	logger.Info("Opportunity detector stopped")
	return nil
}

// detectLoop runs detection for a specific chain
// OPTIMIZED: Uses full scan interval instead of half to reduce CPU
func (d *Detector) detectLoop(chain string) {
	defer d.wg.Done()

	// Use full scan interval (not half) to reduce CPU load
	interval := d.config.Trading.ScanInterval
	if interval < limits.Get().Detector.MinDetectionInterval {
		interval = limits.Get().Detector.MinDetectionInterval // Minimum detection interval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	logger.Info("Starting detection loop", logger.String("chain", chain), logger.String("interval", interval.String()))

	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			d.detectOpportunities(chain)
		}
	}
}

// detectOpportunities detects opportunities on a chain
func (d *Detector) detectOpportunities(chain string) {
	startTime := time.Now()

	d.pairsMu.RLock()
	pairs := d.pairs[chain]
	d.pairsMu.RUnlock()

	var detected int

	// 1. Direct arbitrage (same pair, different DEXes)
	if len(pairs) > 0 {
		detected += d.detectDirectArbitrage(chain, pairs)
	}

	// 2. Triangular arbitrage (A -> B -> C -> A on same or different DEXes)
	detected += d.detectTriangularArbitrage(chain)

	latency := time.Since(startTime)

	d.statsMu.Lock()
	d.stats.TotalDetected += uint64(detected)
	d.stats.LastDetectionTime = time.Now()
	d.stats.AverageLatency = (d.stats.AverageLatency + latency) / 2
	d.statsMu.Unlock()

	if detected > 0 {
		logger.Debug("Detected opportunities",
			logger.String("chain", chain),
			logger.Int("count", detected),
			logger.Any("latency", latency),
		)
	}
}

// detectDirectArbitrage detects direct arbitrage (same pair on different DEXes)
func (d *Detector) detectDirectArbitrage(chain string, pairs []*TokenPair) int {
	var detected int
	var diagTotal, diagBelowSpread, diagUnrealistic, diagValidateFail, diagBrainReject int
	createReasons := make(map[string]int) // per-reason nil counts from createOpportunity

	for _, pair := range pairs {
		if !d.running.Load() {
			return detected
		}

		// Get prices from all DEXes
		priceDiffs := d.comparePrices(chain, pair)

		for _, diff := range priceDiffs {
			diagTotal++

			// Check minimum spread
			if diff.DiffBps < d.minSpreadBps {
				diagBelowSpread++
				continue
			}

			// Check maximum spread — unrealistic spreads indicate bad price data
			const maxRealisticSpreadBps = 10000 // 100% — real arb is 0.1-5%, anything above is likely stale data
			if diff.DiffBps > maxRealisticSpreadBps {
				diagUnrealistic++
				continue
			}

			// Create opportunity
			opp, rejectReason := d.createOpportunity(chain, pair, diff)
			if opp == nil {
				createReasons[rejectReason]++
				continue
			}

			// Validate opportunity
			if !d.validateOpportunity(opp) {
				diagValidateFail++
				continue
			}

			// Evaluate with Brain (trains ML + decides execute/skip)
			shouldExecute, brainReason := d.EvaluateWithBrain(opp)
			if !shouldExecute {
				diagBrainReject++
				logger.Info("Brain rejected opportunity",
					logger.String("chain", chain),
					logger.String("opp_id", opp.ID),
					logger.String("reason", brainReason),
					logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
					logger.String("spread_pct", opp.SpreadPct.String()),
				)
				continue
			}

			// Store by Key for deduplication and emit
			d.opportunitiesMu.Lock()
			_, wasExisting := d.opportunities[opp.Key]
			d.opportunities[opp.Key] = opp
			d.opportunitiesMu.Unlock()

			// Only count as new detection if it wasn't an update
			if !wasExisting {
				detected++
			}

			// Forward to execution loop (non-blocking callback)
			d.executionCbMu.RLock()
			execCb := d.executionCallback
			d.executionCbMu.RUnlock()
			if execCb != nil {
				execCb(opp)
			}

			// Send to channel only if running
			if d.running.Load() {
				select {
				case d.opportunityChan <- opp:
				default:
					logger.Warn("Opportunity channel full, dropping opportunity")
				}
			}

			metrics.Get().OpportunitiesDetected.WithLabelValues(chain, string(opp.Type)).Inc()
		}
	}

	if diagTotal > 0 {
		totalCreateNil := 0
		for _, v := range createReasons {
			totalCreateNil += v
		}
		logger.Info("Detector direct arb diagnostics",
			logger.String("chain", chain),
			logger.Int("pairs_checked", len(pairs)),
			logger.Int("price_diffs", diagTotal),
			logger.Int("below_spread", diagBelowSpread),
			logger.Int("unrealistic", diagUnrealistic),
			logger.Int("create_nil", totalCreateNil),
			logger.Int("validate_fail", diagValidateFail),
			logger.Int("brain_reject", diagBrainReject),
			logger.Int("detected", detected),
			// Per-reason breakdown
			logger.Int("rej_token_unsafe", createReasons["token0_unsafe"]+createReasons["token1_unsafe"]),
			logger.Int("rej_gas_high", createReasons["gas_high"]),
			logger.Int("rej_fees_exceed", createReasons["fees_exceed_spread"]),
			logger.Int("rej_low_liq", createReasons["low_liquidity"]),
			logger.Int("rej_no_reserves", createReasons["missing_reserves"]),
			logger.Int("rej_zero_reserves", createReasons["zero_reserves"]),
			logger.Int("rej_garbage_res", createReasons["garbage_reserves"]),
			logger.Int("rej_lb_pool", createReasons["lb_pool"]),
			logger.Int("rej_amm_unprof", createReasons["amm_unprofitable"]),
			logger.Int("rej_no_price", createReasons["unknown_price"]),
			logger.Int("rej_min_profit", createReasons["below_min_profit"]),
			logger.Int("rej_gas_floor", createReasons["below_gas_floor"]),
		)
	}

	return detected
}

// detectTriangularArbitrage detects triangular arbitrage paths (A -> B -> C -> A)
// OPTIMIZED: Uses cached price graph that updates max once per second
func (d *Detector) detectTriangularArbitrage(chain string) int {
	var detected int

	// Use cached graph (updated max once per second to reduce CPU)
	graph := d.getCachedPriceGraph(chain)
	if len(graph) == 0 {
		return 0
	}

	// Get base tokens for this chain (tokens we want to start and end with)
	baseTokens := d.getBaseTokens(chain)

	// Diagnostic: log graph size and base tokens periodically
	d.triDiagMu.Lock()
	if time.Since(d.triDiagLastLog) > 60*time.Second {
		d.triDiagLastLog = time.Now()
		totalEdges := 0
		for _, neighbors := range graph {
			for _, dexPrices := range neighbors {
				totalEdges += len(dexPrices)
			}
		}
		logger.Info("DIAG: Triangular arbitrage graph",
			logger.String("chain", chain),
			logger.Int("graph_tokens", len(graph)),
			logger.Int("graph_edges", totalEdges),
			logger.Int("base_tokens", len(baseTokens)),
		)
	}
	d.triDiagMu.Unlock()

	pathsExplored := 0
	var bestPathProfit decimal.Decimal

	// Find triangular paths starting from base tokens
	for _, startToken := range baseTokens {
		if graph[startToken] == nil {
			continue
		}

		// Find paths: startToken -> B -> C -> startToken
		for tokenB, pricesAB := range graph[startToken] {
			if tokenB == startToken {
				continue
			}
			if graph[tokenB] == nil {
				continue
			}

			for tokenC, pricesBC := range graph[tokenB] {
				if tokenC == startToken || tokenC == tokenB {
					continue
				}

				// Check if we can go back to startToken
				pricesCA, ok := graph[tokenC][startToken]
				if !ok || len(pricesCA) == 0 {
					continue
				}

				pathsExplored++

				// Quick estimate: best single-DEX profit for this path
				// (before full calculation with honeypot checks)
				for _, pAB := range pricesAB {
					for _, pBC := range pricesBC {
						for _, pCA := range pricesCA {
							est := pAB.Mul(pBC).Mul(pCA).Mul(decimal.NewFromFloat(0.991)).Sub(decimal.NewFromInt(1)).Mul(decimal.NewFromInt(100))
							if est.GreaterThan(bestPathProfit) {
								bestPathProfit = est
							}
							break
						}
						break
					}
					break
				}

				// Calculate best triangular path
				opp := d.calculateTriangularProfit(chain, startToken, tokenB, tokenC, pricesAB, pricesBC, pricesCA)
				if opp != nil {
					// Evaluate with Brain (trains ML + decides execute/skip)
					shouldExec, _ := d.EvaluateWithBrain(opp)
					if !shouldExec {
						continue // skip honeypots and brain-rejected triangular opps
					}

					d.opportunitiesMu.Lock()
					_, wasExisting := d.opportunities[opp.Key]
					d.opportunities[opp.Key] = opp
					d.opportunitiesMu.Unlock()

					if !wasExisting {
						detected++
						metrics.Get().OpportunitiesDetected.WithLabelValues(chain, string(OpportunityTypeTriangular)).Inc()
					}

					// Forward to execution loop (non-blocking callback)
					d.executionCbMu.RLock()
					execCb := d.executionCallback
					d.executionCbMu.RUnlock()
					if execCb != nil {
						execCb(opp)
					}

					// Send to channel only if running
					if d.running.Load() {
						select {
						case d.opportunityChan <- opp:
						default:
							logger.Warn("Opportunity channel full, dropping triangular opportunity")
						}
					}
				}
			}
		}
	}

	// Log triangular scan results periodically
	d.triDiagMu.Lock()
	d.triDiagPaths += pathsExplored
	d.triDiagDetected += detected
	if time.Since(d.triDiagLastScan) > 60*time.Second {
		logger.Info("DIAG: Triangular scan summary",
			logger.String("chain", chain),
			logger.Int("paths_explored_last_min", d.triDiagPaths),
			logger.Int("detected_last_min", d.triDiagDetected),
			logger.String("best_profit_pct", bestPathProfit.StringFixed(4)),
		)
		d.triDiagPaths = 0
		d.triDiagDetected = 0
		d.triDiagLastScan = time.Now()
	}
	d.triDiagMu.Unlock()

	return detected
}

// getCachedPriceGraph returns cached price graph for a chain
// OPTIMIZED: Graph is rebuilt max once per second to reduce CPU and memory allocation
func (d *Detector) getCachedPriceGraph(chain string) map[string]map[string]map[string]decimal.Decimal {
	// Check cache first
	d.priceGraphCacheMu.RLock()
	if cached, ok := d.priceGraphCache[chain]; ok && time.Since(d.priceGraphLastUpdate[chain]) < limits.Get().Detector.PriceGraphCacheTTL {
		d.priceGraphCacheMu.RUnlock()
		return cached
	}
	d.priceGraphCacheMu.RUnlock()

	// Cache miss - rebuild graph
	graph := make(map[string]map[string]map[string]decimal.Decimal)

	allPrices := d.state.GetAllPricesForChain(chain)
	if len(allPrices) == 0 {
		return graph
	}

	// Build the graph
	for pairKey, dexPrices := range allPrices {
		tokens := strings.Split(pairKey, "_")
		if len(tokens) != 2 {
			continue
		}
		token0, token1 := tokens[0], tokens[1]

		for dex, priceData := range dexPrices {
			// Skip DEXes not supported by onchain executor
			if isUnsupportedOnchainDEX(chain, dex) {
				continue
			}
			// V3/Algebra pools are now included in triangular detection.
			// Per-pool fees from getDEXFeeBps() are applied instead of hardcoded 0.3%.

			price := priceData.Value
			if price.IsZero() {
				continue
			}

			// Add forward edge: token0 -> token1
			if graph[token0] == nil {
				graph[token0] = make(map[string]map[string]decimal.Decimal)
			}
			if graph[token0][token1] == nil {
				graph[token0][token1] = make(map[string]decimal.Decimal)
			}
			graph[token0][token1][dex] = price

			// Add reverse edge: token1 -> token0 with inverse price
			inversePrice := decimal.NewFromInt(1).Div(price)
			if graph[token1] == nil {
				graph[token1] = make(map[string]map[string]decimal.Decimal)
			}
			if graph[token1][token0] == nil {
				graph[token1][token0] = make(map[string]decimal.Decimal)
			}
			graph[token1][token0][dex] = inversePrice
		}
	}

	// Update cache
	d.priceGraphCacheMu.Lock()
	d.priceGraphCache[chain] = graph
	d.priceGraphLastUpdate[chain] = time.Now()
	d.priceGraphCacheMu.Unlock()

	return graph
}

// getBaseTokens returns base tokens for a chain dynamically
// Base tokens are determined by frequency - tokens that appear in most pools
// OPTIMIZED: Caches results for 30 seconds to reduce CPU load
func (d *Detector) getBaseTokens(chain string) []string {
	// Check cache first
	d.baseTokensCacheMu.RLock()
	if cached, ok := d.baseTokensCache[chain]; ok && time.Since(d.baseTokensLastUpdate[chain]) < limits.Get().Detector.BaseTokensCacheTTL {
		d.baseTokensCacheMu.RUnlock()
		return cached
	}
	d.baseTokensCacheMu.RUnlock()

	// Cache miss - recalculate (this is the expensive operation)
	allPrices := d.state.GetAllPricesForChain(chain)
	if len(allPrices) == 0 {
		return []string{}
	}

	// Count how many times each token appears in pairs
	tokenCount := make(map[string]int)
	for pairKey := range allPrices {
		tokens := strings.Split(pairKey, "_")
		if len(tokens) != 2 {
			continue
		}
		tokenCount[tokens[0]]++
		tokenCount[tokens[1]]++
	}

	// Sort tokens by frequency (most common = base tokens)
	type tokenFreq struct {
		token string
		count int
	}
	var sorted []tokenFreq
	for token, count := range tokenCount {
		sorted = append(sorted, tokenFreq{token, count})
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].count > sorted[j].count
	})

	// Return top tokens (tokens appearing in 3+ pools, max 10 base tokens)
	var baseTokens []string
	for _, tf := range sorted {
		if tf.count >= 3 && len(baseTokens) < 10 {
			baseTokens = append(baseTokens, tf.token)
		}
	}

	// If not enough frequent tokens, take top 5 by frequency
	if len(baseTokens) < 3 && len(sorted) > 0 {
		baseTokens = nil
		limit := 5
		if len(sorted) < limit {
			limit = len(sorted)
		}
		for i := 0; i < limit; i++ {
			baseTokens = append(baseTokens, sorted[i].token)
		}
	}

	// Update cache
	d.baseTokensCacheMu.Lock()
	d.baseTokensCache[chain] = baseTokens
	d.baseTokensLastUpdate[chain] = time.Now()
	d.baseTokensCacheMu.Unlock()

	return baseTokens
}

// calculateTriangularProfit calculates profit for a triangular path
// OPTIMIZED: Limit DEX combinations to avoid O(n³) explosion
func (d *Detector) calculateTriangularProfit(
	chain string,
	tokenA, tokenB, tokenC string,
	pricesAB, pricesBC, pricesCA map[string]decimal.Decimal,
) *Opportunity {
	// SECURITY: Check ALL 3 tokens for tax/honeypot BEFORE calculating profit.
	// Uses real eth_call/API check (not just cache) — synchronized with onchain executor.
	if !d.isTokenSafeForTrading(chain, tokenA) {
		return nil
	}
	if !d.isTokenSafeForTrading(chain, tokenB) {
		return nil
	}
	if !d.isTokenSafeForTrading(chain, tokenC) {
		return nil
	}

	// Find best DEX for each leg
	// We want: start with tokenA, swap to tokenB, then to tokenC, then back to tokenA
	// If we start with 1 tokenA, we should end with more than 1 tokenA

	var bestProfitPct decimal.Decimal
	var bestDexAB, bestDexBC, bestDexCA string
	var bestPriceAB, bestPriceBC, bestPriceCA decimal.Decimal

	// Price sanity bounds - prices outside this range are likely errors.
	// Real token prices (decimal-normalized) rarely exceed 100K (BTC/stablecoin) or go below 1e-6.
	minSanePrice := decimal.NewFromFloat(0.000001) // 1e-6
	maxSanePrice := decimal.NewFromFloat(100000)   // 1e5

	// OPTIMIZATION: Limit DEX count to prevent CPU explosion (O(n³) -> O(125) max)
	const maxDEXsPerLeg = 5
	countAB, countBC, countCA := 0, 0, 0

	// Try limited DEX combinations
	for dexAB, priceAB := range pricesAB {
		countAB++
		if countAB > maxDEXsPerLeg {
			break
		}
		// Skip invalid prices
		if priceAB.LessThan(minSanePrice) || priceAB.GreaterThan(maxSanePrice) {
			continue
		}
		countBC = 0
		for dexBC, priceBC := range pricesBC {
			countBC++
			if countBC > maxDEXsPerLeg {
				break
			}
			// Skip invalid prices
			if priceBC.LessThan(minSanePrice) || priceBC.GreaterThan(maxSanePrice) {
				continue
			}
			// Early exit: if 2-leg product already > 100 (10000% profit), skip 3rd leg
			twoLegProduct := priceAB.Mul(priceBC)
			if twoLegProduct.GreaterThan(decimal.NewFromInt(100)) {
				continue
			}
			countCA = 0
			for dexCA, priceCA := range pricesCA {
				countCA++
				if countCA > maxDEXsPerLeg {
					break
				}
				// Skip invalid prices
				if priceCA.LessThan(minSanePrice) || priceCA.GreaterThan(maxSanePrice) {
					continue
				}
				// Calculate final amount if we start with 1 unit
				// A -> B: we get priceAB units of B
				// B -> C: we get priceAB * priceBC units of C
				// C -> A: we get priceAB * priceBC * priceCA units of A
				finalAmount := priceAB.Mul(priceBC).Mul(priceCA)

				// Apply real per-DEX fees from getDEXFeeBps()
				feeAB := decimal.NewFromInt(int64(10000 - getDEXFeeBps(dexAB))).Div(decimal.NewFromInt(10000))
				feeBC := decimal.NewFromInt(int64(10000 - getDEXFeeBps(dexBC))).Div(decimal.NewFromInt(10000))
				feeCA := decimal.NewFromInt(int64(10000 - getDEXFeeBps(dexCA))).Div(decimal.NewFromInt(10000))
				finalAmount = finalAmount.Mul(feeAB).Mul(feeBC).Mul(feeCA)

				// Calculate profit percentage
				profitPct := finalAmount.Sub(decimal.NewFromInt(1)).Mul(decimal.NewFromInt(100))

				if profitPct.GreaterThan(bestProfitPct) {
					bestProfitPct = profitPct
					bestDexAB = dexAB
					bestDexBC = dexBC
					bestDexCA = dexCA
					bestPriceAB = priceAB
					bestPriceBC = priceBC
					bestPriceCA = priceCA
				}
			}
		}
	}

	// Check if profitable enough
	minProfitPct := decimal.NewFromFloat(float64(d.minSpreadBps) / 100.0) // Convert bps to percent
	if bestProfitPct.LessThan(minProfitPct) {
		return nil
	}

	// SANITY CHECK: Profit > 50% is unrealistic and likely a price data error
	// Real arbitrage opportunities are typically 0.1% - 5%
	maxRealisticProfitPct := decimal.NewFromInt(50)
	if bestProfitPct.GreaterThan(maxRealisticProfitPct) {
		logger.Debug("Ignoring unrealistic triangular profit",
			logger.String("chain", chain),
			logger.String("profit_pct", bestProfitPct.String()),
			logger.String("path", fmt.Sprintf("%s->%s->%s", truncAddr(tokenA, 10), truncAddr(tokenB, 10), truncAddr(tokenC, 10))),
			logger.String("priceAB", bestPriceAB.StringFixed(8)),
			logger.String("priceBC", bestPriceBC.StringFixed(8)),
			logger.String("priceCA", bestPriceCA.StringFixed(8)),
			logger.String("dexAB", bestDexAB),
			logger.String("dexBC", bestDexBC),
			logger.String("dexCA", bestDexCA),
		)
		return nil
	}

	// EFFECTIVE LIQUIDITY CHECK (per-leg)
	// Get effective liquidity for each leg BEFORE calculating profit.
	// This prevents phantom opportunities through pools with extreme reserve imbalance.
	effLiqAB := d.getLiquidityForPair(chain, bestDexAB, tokenA, tokenB)
	effLiqBC := d.getLiquidityForPair(chain, bestDexBC, tokenB, tokenC)
	effLiqCA := d.getLiquidityForPair(chain, bestDexCA, tokenC, tokenA)

	// REJECT if ANY leg has zero/unknown liquidity — no fallback, no guessing.
	if effLiqAB.IsZero() || effLiqBC.IsZero() || effLiqCA.IsZero() {
		return nil
	}

	// The bottleneck leg limits the entire trade
	bottleneckLiq := effLiqAB
	if effLiqBC.LessThan(bottleneckLiq) {
		bottleneckLiq = effLiqBC
	}
	if effLiqCA.LessThan(bottleneckLiq) {
		bottleneckLiq = effLiqCA
	}

	// Minimum $1000 effective liquidity on bottleneck leg.
	// A pool with <$1000 cannot support profitable 3-swap arbitrage after gas+slippage.
	// Previous $50 threshold let through phantom pools like KITTY ($0.02 real liquidity
	// but $92K reported by stale reserves).
	minEffectiveLiq := decimal.NewFromInt(1000)
	if bottleneckLiq.LessThan(minEffectiveLiq) {
		return nil
	}

	// Cap trade amount at bottleneck / 5 (max 20% of pool liquidity).
	// For 3-swap triangular routes, each swap impacts price — 20% is already aggressive.
	maxAmountUSD := d.maxTradeUSD
	liqCap := bottleneckLiq.Div(decimal.NewFromInt(5))
	if liqCap.LessThan(maxAmountUSD) {
		maxAmountUSD = liqCap
	}

	// Calculate estimated profit in USD using CAPPED amount (not full maxTradeUSD!)
	grossProfitUSD := maxAmountUSD.Mul(bestProfitPct).Div(decimal.NewFromInt(100))

	// Estimate gas cost (3 swaps)
	var estimatedGasUSD decimal.Decimal
	var estimatedGas uint64
	if chain == "ton" {
		// TON: dynamic gas based on DEX types
		estimatedGasUSD = d.estimateTONGasUSD([]string{bestDexAB, bestDexBC, bestDexCA})
		estimatedGas = d.estimateGas(chain, OpportunityTypeTriangular) // nanoTON for struct field
	} else {
		gasPrice, ok := d.state.GetGasPrice(chain)
		var gasPriceUSD decimal.Decimal
		if ok && gasPrice != nil {
			gasPriceUSD = gasPrice.StandardUSD
		}
		estimatedGas = d.estimateGas(chain, OpportunityTypeTriangular)
		estimatedGasUSD = decimal.NewFromInt(int64(estimatedGas)).Mul(gasPriceUSD)
	}

	// REALISTIC PROFIT CALCULATION
	// 1. Estimate slippage/price impact for each leg based on liquidity
	// Formula: slippage = tradeAmount / (2 * liquidity) * 100%
	// For triangular: 3 swaps, so multiply by 3
	liqABCheck := d.getLiquidityForPair(chain, bestDexAB, tokenA, tokenB)
	liqBCCheck := d.getLiquidityForPair(chain, bestDexBC, tokenB, tokenC)
	liqCACheck := d.getLiquidityForPair(chain, bestDexCA, tokenC, tokenA)

	// Minimum liquidity threshold - below this, liquidity is considered insufficient
	// This prevents division by tiny numbers causing billions % slippage
	minLiqThreshold := decimal.NewFromInt(100) // $100 minimum liquidity per leg

	// Helper to check if liquidity is sufficient
	hasSufficientLiq := func(liq decimal.Decimal) bool {
		return !liq.IsZero() && liq.GreaterThanOrEqual(minLiqThreshold)
	}

	// Calculate slippage for each leg (using constant product formula approximation)
	var totalSlippagePct decimal.Decimal
	if hasSufficientLiq(liqABCheck) {
		slippageAB := maxAmountUSD.Div(liqABCheck.Mul(decimal.NewFromInt(2))).Mul(decimal.NewFromInt(100))
		totalSlippagePct = totalSlippagePct.Add(slippageAB)
	}
	if hasSufficientLiq(liqBCCheck) {
		slippageBC := maxAmountUSD.Div(liqBCCheck.Mul(decimal.NewFromInt(2))).Mul(decimal.NewFromInt(100))
		totalSlippagePct = totalSlippagePct.Add(slippageBC)
	}
	if hasSufficientLiq(liqCACheck) {
		slippageCA := maxAmountUSD.Div(liqCACheck.Mul(decimal.NewFromInt(2))).Mul(decimal.NewFromInt(100))
		totalSlippagePct = totalSlippagePct.Add(slippageCA)
	}

	// If liquidity unknown or insufficient for ANY leg, assume HIGH slippage (risky)
	// Unknown/low liquidity = likely scam pool or illiquid
	unknownLiquidityLegs := 0
	if !hasSufficientLiq(liqABCheck) {
		unknownLiquidityLegs++
	}
	if !hasSufficientLiq(liqBCCheck) {
		unknownLiquidityLegs++
	}
	if !hasSufficientLiq(liqCACheck) {
		unknownLiquidityLegs++
	}

	if unknownLiquidityLegs > 0 {
		// REJECT triangular opportunities with unknown liquidity on ANY leg.
		// Unknown liquidity almost always means a dead, scam or empty pool.
		return nil
	}

	// Minimum slippage = 1% per leg = 3% for triangular.
	// Previous 0.9% (0.3% per leg) only covered DEX fees but ignored:
	// - Price impact (constant product formula)
	// - MEV/front-running
	// - Reserve staleness between detection and execution
	minSlippagePct := decimal.NewFromFloat(3.0)
	if totalSlippagePct.LessThan(minSlippagePct) {
		totalSlippagePct = minSlippagePct
	}

	// REJECT if slippage > maxSlippagePct (don't cap, reject!)
	if totalSlippagePct.GreaterThan(d.maxSlippagePct) {
		// Rate-limit: log every 500th rejection to avoid 2.5GB log spam
		cnt := d.slippageRejectCount.Add(1)
		if cnt%500 == 1 {
			logger.Debug("Opportunity rejected: slippage too high",
				logger.String("chain", chain),
				logger.String("slippage_pct", totalSlippagePct.String()),
				logger.String("max_slippage_pct", d.maxSlippagePct.String()),
				logger.Int64("total_rejected", cnt),
			)
		}
		return nil
	}

	slippageCostUSD := maxAmountUSD.Mul(totalSlippagePct).Div(decimal.NewFromInt(100))

	// 2. Competition discount: other bots see same opportunity
	// Assume 20% of opportunities get front-run or have worse execution
	competitionDiscountPct := decimal.NewFromFloat(0.0)
	competitionCostUSD := grossProfitUSD.Mul(competitionDiscountPct)

	// DEX fees were double-counted:
	// 1) Already applied via feeMultiplier (0.997^3) in finalAmount calculation above
	// 2) And again subtracted here as dexFeesUSD
	// Remove the duplicate — fees are already in grossProfitUSD via the feeMultiplier.

	// FINAL NET PROFIT = Gross - Gas - Slippage - Competition
	netProfitUSD := grossProfitUSD.Sub(estimatedGasUSD).Sub(slippageCostUSD).Sub(competitionCostUSD)

	// Log realistic breakdown for debugging
	if netProfitUSD.GreaterThan(decimal.NewFromFloat(1.0)) {
		logger.Info("REALISTIC profit breakdown",
			logger.String("chain", chain),
			logger.String("gross_profit", grossProfitUSD.String()),
			logger.String("gas_cost", estimatedGasUSD.String()),
			logger.String("slippage_cost", slippageCostUSD.String()),
			logger.String("slippage_pct", totalSlippagePct.String()),
			logger.String("competition_cost", competitionCostUSD.String()),
			logger.String("net_profit", netProfitUSD.String()),
		)
	}

	// Check minimum profit
	if netProfitUSD.LessThan(d.minProfitUSD) {
		return nil
	}

	// Generate unique key for deduplication
	oppKey := generateOpportunityKey(chain, []string{tokenA, tokenB, tokenC}, []string{bestDexAB, bestDexBC, bestDexCA}, OpportunityTypeTriangular)

	// Check if opportunity already exists - update it instead of creating duplicate
	d.opportunitiesMu.RLock()
	existingOpp, exists := d.opportunities[oppKey]
	d.opportunitiesMu.RUnlock()

	var oppID string
	if exists {
		// Reuse existing ID
		oppID = existingOpp.ID
	} else {
		oppID = uuid.New().String()
	}
	// Use current time for DetectedAt so the staleness check in the execution loop
	// does not reject re-detected opportunities as too old.
	detectedAt := time.Now()

	// Get actual liquidity from all 3 legs and use the minimum
	// This is the real bottleneck for triangular arbitrage
	var availableLiquidityUSD decimal.Decimal

	// Get liquidity for each leg
	liqAB := d.getLiquidityForPair(chain, bestDexAB, tokenA, tokenB)
	liqBC := d.getLiquidityForPair(chain, bestDexBC, tokenB, tokenC)
	liqCA := d.getLiquidityForPair(chain, bestDexCA, tokenC, tokenA)

	// Use the minimum liquidity across all legs (bottleneck)
	if !liqAB.IsZero() && !liqBC.IsZero() && !liqCA.IsZero() {
		availableLiquidityUSD = liqAB
		if liqBC.LessThan(availableLiquidityUSD) {
			availableLiquidityUSD = liqBC
		}
		if liqCA.LessThan(availableLiquidityUSD) {
			availableLiquidityUSD = liqCA
		}
	} else {
		// REJECT: if ANY leg has unknown liquidity, we already filtered above (unknownLiquidityLegs).
		// This path should not be reached anymore, but just in case — use bottleneck from earlier.
		availableLiquidityUSD = bottleneckLiq
	}

	// Derive OptimalAmountIn (wei) from OptimalAmountInUSD for the start token.
	// Without this, onchain executors reject the opportunity ("no OptimalAmountIn").
	var optimalAmountInWei *big.Int
	tokenAPrice := d.getTokenPriceUSD(chain, tokenA)
	if tokenAPrice.IsPositive() && maxAmountUSD.IsPositive() {
		tokenADec := d.getTokenDecimalsCached(chain, tokenA)
		if tokenADec <= 0 {
			tokenADec = 18
		}
		amountInTokens := maxAmountUSD.Div(tokenAPrice)
		scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(tokenADec)), nil)
		optimalAmountInWei = amountInTokens.Mul(decimal.NewFromBigInt(scale, 0)).BigInt()
		if optimalAmountInWei.Sign() <= 0 {
			optimalAmountInWei = nil
		}
	}

	// Create opportunity
	opp := &Opportunity{
		ID:                    oppID,
		Key:                   oppKey,
		Type:                  OpportunityTypeTriangular,
		Status:                StatusDetected,
		Chain:                 chain,
		Tokens:                []string{tokenA, tokenB, tokenC},
		BaseToken:             tokenA,
		SpreadPct:             bestProfitPct,
		SpreadBps:             int(bestProfitPct.Mul(decimal.NewFromInt(100)).IntPart()),
		EstimatedProfitUSD:    netProfitUSD,
		EstimatedProfitPct:    bestProfitPct,
		OptimalAmountIn:       optimalAmountInWei,
		OptimalAmountInUSD:    maxAmountUSD,
		AvailableLiquidityUSD: availableLiquidityUSD,
		EstimatedGasUSD:       estimatedGasUSD,
		EstimatedGas:          estimatedGas,
		DetectedAt:            detectedAt,
		LastSeenAt:            time.Now(),
		ExpiresAt:             time.Now().Add(d.config.Trading.OpportunityTTL),
		ValidityWindow:        d.config.Trading.OpportunityTTL,
		Path:                  make([]*TradeLeg, 3),
	}

	// Build trade path
	opp.Path[0] = &TradeLeg{
		Index:    0,
		DEX:      bestDexAB,
		Pool:     d.resolvePoolAddress(chain, bestDexAB, tokenA, tokenB, nil),
		TokenIn:  tokenA,
		TokenOut: tokenB,
		Price:    bestPriceAB,
	}
	opp.Path[1] = &TradeLeg{
		Index:    1,
		DEX:      bestDexBC,
		Pool:     d.resolvePoolAddress(chain, bestDexBC, tokenB, tokenC, nil),
		TokenIn:  tokenB,
		TokenOut: tokenC,
		Price:    bestPriceBC,
	}
	opp.Path[2] = &TradeLeg{
		Index:    2,
		DEX:      bestDexCA,
		Pool:     d.resolvePoolAddress(chain, bestDexCA, tokenC, tokenA, nil),
		TokenIn:  tokenC,
		TokenOut: tokenA,
		Price:    bestPriceCA,
	}

	logger.Info("Triangular arbitrage detected",
		logger.String("chain", chain),
		logger.String("path", fmt.Sprintf("%s->%s->%s->%s", truncAddr(tokenA, 10), truncAddr(tokenB, 10), truncAddr(tokenC, 10), truncAddr(tokenA, 10))),
		logger.String("gross_pct", bestProfitPct.String()),
		logger.String("net_profit_usd", netProfitUSD.String()),
		logger.String("gas", estimatedGasUSD.String()),
		logger.String("slippage", slippageCostUSD.String()),
		logger.String("competition", competitionCostUSD.String()),
	)

	return opp
}

// comparePrices compares prices across DEXes for a pair
func (d *Detector) comparePrices(chain string, pair *TokenPair) []*PriceDiff {
	var diffs []*PriceDiff

	prices := make(map[string]decimal.Decimal)
	liquidity := make(map[string]decimal.Decimal)

	// Get prices from all DEXes
	for _, dex := range pair.DEXes {
		// Skip DEXes not supported by onchain executor
		if isUnsupportedOnchainDEX(chain, dex) {
			continue
		}

		priceFloat, ok := d.state.GetPriceFloat(chain, dex, pair.Token0, pair.Token1)
		if !ok || priceFloat == 0 {
			// Rate-limit: log at most once per 60s per chain:dex
			logKey := chain + ":" + dex
			if lastLog, exists := d.priceNotFoundLastLog.Load(logKey); !exists || time.Since(lastLog.(time.Time)) > 60*time.Second {
				logger.Debug("Price not found for pair",
					logger.String("chain", chain),
					logger.String("dex", dex),
					logger.String("token0", truncAddr(pair.Token0, 10)),
					logger.String("token1", truncAddr(pair.Token1, 10)),
				)
				d.priceNotFoundLastLog.Store(logKey, time.Now())
			}
			continue
		}
		prices[dex] = decimal.NewFromFloat(priceFloat)

		// Get liquidity
		// Use getLiquidityForPair which calculates MIN(side0, side1) × 2
		// for accurate effective liquidity (not the broken calculateLiquidityUSD)
		liq := d.getLiquidityForPair(chain, dex, pair.Token0, pair.Token1)
		if liq.IsPositive() {
			liquidity[dex] = liq
			logger.Debug("Found reserves for pair",
				logger.String("chain", chain),
				logger.String("dex", dex),
				logger.String("liquidity_usd", liq.String()),
			)
		} else {
			logger.Debug("No reserves found for pair",
				logger.String("chain", chain),
				logger.String("dex", dex),
				logger.String("token0", truncAddr(pair.Token0, 16)),
				logger.String("token1", truncAddr(pair.Token1, 16)),
			)
		}
	}

	// Cross-validate DEX prices against USD-derived reference.
	// V3 pools with stale prices (no recent trades) report prices 20-50% off market,
	// creating false arbitrage signals. Filter them out using independent USD pricing.
	// IMPORTANT: GetPriceFloat returns rate for SORTED pair key. The direction depends on
	// the pool's internal token0/token1, which may differ from pair.Token0/Token1 ordering.
	// We must check against BOTH expectedRate and 1/expectedRate (inverse direction).
	if len(prices) >= 2 {
		token0USD := d.getTokenPriceUSD(chain, pair.Token0)
		token1USD := d.getTokenPriceUSD(chain, pair.Token1)
		if token0USD.IsPositive() && token1USD.IsPositive() {
			// Expected exchange rate: token0/token1 = token0_USD / token1_USD
			expectedRate := token0USD.Div(token1USD)
			invertedRate := token1USD.Div(token0USD) // inverse direction
			// Per-DEX-type deviation thresholds:
			// V2/Solidly pools: 20% (constant-product, should track oracle closely)
			// V3/Algebra pools: 30% (concentrated liquidity can have wider ticks)
			// LB pools: 50% (bin-based, activeId can drift significantly from oracle)
			defaultMaxDev := decimal.NewFromFloat(0.20)
			v3MaxDev := decimal.NewFromFloat(0.30)
			lbMaxDev := decimal.NewFromFloat(0.50)
			for dex, price := range prices {
				if price.IsZero() || expectedRate.IsZero() {
					continue
				}
				// Select max deviation based on DEX type
				maxDeviation := defaultMaxDev
				dexLower := strings.ToLower(dex)
				if strings.Contains(dexLower, "v3") || strings.Contains(dexLower, "algebra") || strings.Contains(dexLower, "kyber") {
					maxDeviation = v3MaxDev
				} else if strings.Contains(dexLower, "lb") || strings.Contains(dexLower, "liquidity book") || strings.Contains(dexLower, "traderjoe v2") {
					maxDeviation = lbMaxDev
				}
				// Check deviation against both directions, use the smaller one
				devForward := price.Sub(expectedRate).Abs().Div(expectedRate)
				devInverse := price.Sub(invertedRate).Abs().Div(invertedRate)
				deviation := devForward
				usedExpected := expectedRate
				if devInverse.LessThan(devForward) {
					deviation = devInverse
					usedExpected = invertedRate
				}
				if deviation.GreaterThan(maxDeviation) {
					logger.Info("Stale DEX price filtered (exceeded max deviation from USD reference)",
						logger.String("chain", chain),
						logger.String("dex", dex),
						logger.String("token0", truncAddr(pair.Token0, 10)),
						logger.String("token1", truncAddr(pair.Token1, 10)),
						logger.String("dex_price", price.StringFixed(8)),
						logger.String("expected_price", usedExpected.StringFixed(8)),
						logger.String("deviation_pct", deviation.Mul(decimal.NewFromInt(100)).StringFixed(1)),
					)
					delete(prices, dex)
					delete(liquidity, dex)
				}
			}
		}
	}

	// Compare all pairs of DEXes
	dexList := make([]string, 0, len(prices))
	for dex := range prices {
		dexList = append(dexList, dex)
	}

	// Log if we have prices from multiple DEXes
	if len(prices) >= 2 {
		logger.Info("Found prices from multiple DEXes for pair",
			logger.String("chain", chain),
			logger.String("token0", truncAddr(pair.Token0, 16)),
			logger.String("token1", truncAddr(pair.Token1, 16)),
			logger.Int("dex_count", len(prices)),
		)
	}

	for i := 0; i < len(dexList); i++ {
		for j := i + 1; j < len(dexList); j++ {
			dex1, dex2 := dexList[i], dexList[j]
			price1, price2 := prices[dex1], prices[dex2]

			// Calculate difference
			var diffPct decimal.Decimal
			if price1.GreaterThan(price2) {
				diffPct = price1.Sub(price2).Div(price2).Mul(decimal.NewFromInt(100))
			} else {
				diffPct = price2.Sub(price1).Div(price1).Mul(decimal.NewFromInt(100))
				dex1, dex2 = dex2, dex1
				price1, price2 = price2, price1
			}

			diffBps := int(diffPct.Mul(decimal.NewFromInt(100)).IntPart())

			// Sanity check: skip unrealistic spreads (> 100% = 10000 bps)
			// These indicate stale or corrupted price data on one DEX
			if diffBps > 10000 {
				logger.Debug("Skipping unrealistic spread (likely stale price)",
					logger.String("chain", chain),
					logger.String("dex1", dex1),
					logger.String("dex2", dex2),
					logger.Int("diff_bps", diffBps),
					logger.String("price1", price1.String()),
					logger.String("price2", price2.String()),
				)
				continue
			}

			diffs = append(diffs, &PriceDiff{
				Chain:      chain,
				Token0:     pair.Token0,
				Token1:     pair.Token1,
				DEX1:       dex1, // Higher price (sell here)
				DEX2:       dex2, // Lower price (buy here)
				Price1:     price1,
				Price2:     price2,
				DiffPct:    diffPct,
				DiffBps:    diffBps,
				Liquidity1: liquidity[dex1],
				Liquidity2: liquidity[dex2],
				Timestamp:  time.Now(),
			})
		}
	}

	// Sort by spread descending
	sort.Slice(diffs, func(i, j int) bool {
		return diffs[i].DiffBps > diffs[j].DiffBps
	})

	return diffs
}

// generateOpportunityKey generates a unique key for deduplication based on opportunity characteristics
func generateOpportunityKey(chain string, tokens []string, dexes []string, oppType OpportunityType) string {
	// Sort tokens and DEXes for consistent key regardless of order
	sortedTokens := make([]string, len(tokens))
	copy(sortedTokens, tokens)
	sort.Strings(sortedTokens)

	sortedDexes := make([]string, len(dexes))
	copy(sortedDexes, dexes)
	sort.Strings(sortedDexes)

	return fmt.Sprintf("%s:%s:%s:%s", chain, strings.Join(sortedTokens, "-"), strings.Join(sortedDexes, "-"), oppType)
}

// findOpportunityByKey finds an existing opportunity by its Key field.
// Must be called with d.opportunitiesMu held.
func (d *Detector) findOpportunityByKey(key string) *Opportunity {
	for _, opp := range d.opportunities {
		if opp.Key == key {
			return opp
		}
	}
	return nil
}

// AMM math helpers — accurate profit calculation with fees

// getAmountOutV2 computes the output amount for a constant-product AMM (Uniswap V2).
// feeBps is the pool fee in basis points (e.g., 30 = 0.3%).
// Formula: amountOut = (amountIn * (10000-fee) * reserveOut) / (reserveIn * 10000 + amountIn * (10000-fee))
func getAmountOutV2(amountIn, reserveIn, reserveOut *big.Int, feeBps int) *big.Int {
	if amountIn == nil || amountIn.Sign() <= 0 ||
		reserveIn == nil || reserveIn.Sign() <= 0 ||
		reserveOut == nil || reserveOut.Sign() <= 0 {
		return new(big.Int)
	}
	feeMultiplier := big.NewInt(int64(10000 - feeBps))
	amountInWithFee := new(big.Int).Mul(amountIn, feeMultiplier)
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
	denominator := new(big.Int).Add(
		new(big.Int).Mul(reserveIn, big.NewInt(10000)),
		amountInWithFee,
	)
	if denominator.Sign() <= 0 {
		return new(big.Int)
	}
	return new(big.Int).Div(numerator, denominator)
}

// getAmountOutV3 computes the output amount for a concentrated liquidity AMM (Uniswap V3 / Algebra).
// Uses sqrtPriceX96 (in canonical on-chain order) and tick liquidity for single-tick approximation.
// feeBps is the pool fee in basis points (e.g., 30 = 0.3%).
// zeroForOne: true = selling canonical token0 for token1 (sqrtPrice goes DOWN),
//
//	false = selling canonical token1 for token0 (sqrtPrice goes UP).
//
// Mirrors executor's simV3Swap (avalanche_graph.go:918).
func getAmountOutV3(amountIn, sqrtPriceX96, liquidity *big.Int, feeBps int, zeroForOne bool) *big.Int {
	if amountIn == nil || amountIn.Sign() <= 0 ||
		sqrtPriceX96 == nil || sqrtPriceX96.Sign() <= 0 ||
		liquidity == nil || liquidity.Sign() <= 0 {
		return new(big.Int)
	}

	// Apply fee in basis points (10000 base)
	feeDenom := big.NewInt(10000)
	feeNumer := new(big.Int).Sub(feeDenom, big.NewInt(int64(feeBps)))
	amountInAfterFee := new(big.Int).Mul(amountIn, feeNumer)
	amountInAfterFee.Div(amountInAfterFee, feeDenom)
	if amountInAfterFee.Sign() <= 0 {
		return new(big.Int)
	}

	sqrtP := new(big.Int).Set(sqrtPriceX96)
	L := new(big.Int).Set(liquidity)
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)

	if zeroForOne {
		// Selling canonical token0, buying canonical token1. sqrtPrice goes DOWN.
		// newSqrtP = L * sqrtP / (L + amountIn * sqrtP / Q96)
		amountSqrtP := new(big.Int).Mul(amountInAfterFee, sqrtP)
		amountSqrtP.Div(amountSqrtP, q96)
		denom := new(big.Int).Add(L, amountSqrtP)
		if denom.Sign() <= 0 {
			return new(big.Int)
		}
		newSqrtP := new(big.Int).Mul(L, sqrtP)
		newSqrtP.Div(newSqrtP, denom)

		deltaSqrtP := new(big.Int).Sub(sqrtP, newSqrtP)
		if deltaSqrtP.Sign() <= 0 {
			return new(big.Int)
		}
		amountOut := new(big.Int).Mul(L, deltaSqrtP)
		amountOut.Div(amountOut, q96)
		if amountOut.Sign() <= 0 {
			return new(big.Int)
		}
		return amountOut
	}

	// oneForZero: selling canonical token1, buying canonical token0. sqrtPrice goes UP.
	// deltaSqrtP = amountInAfterFee * Q96 / L
	deltaSqrtP := new(big.Int).Mul(amountInAfterFee, q96)
	deltaSqrtP.Div(deltaSqrtP, L)
	newSqrtP := new(big.Int).Add(sqrtP, deltaSqrtP)
	if newSqrtP.Sign() <= 0 {
		return new(big.Int)
	}

	// amountOut = L * Q96 * (newSqrtP - sqrtP) / (sqrtP * newSqrtP)
	diff := new(big.Int).Sub(newSqrtP, sqrtP)
	if diff.Sign() <= 0 {
		return new(big.Int)
	}
	productSqrtP := new(big.Int).Mul(sqrtP, newSqrtP)
	if productSqrtP.Sign() <= 0 {
		return new(big.Int)
	}
	numerator := new(big.Int).Mul(L, diff)
	numerator.Mul(numerator, q96)
	amountOut := new(big.Int).Div(numerator, productSqrtP)
	if amountOut.Sign() <= 0 {
		return new(big.Int)
	}
	return amountOut
}

// isV3Pool returns true if the reserves contain V3 concentrated liquidity data.
func isV3Pool(r *bcommon.Reserves) bool {
	return r != nil && r.SqrtPriceX96 != nil && r.SqrtPriceX96.Sign() > 0 &&
		r.TickLiquidity != nil && r.TickLiquidity.Sign() > 0
}

// simulateTwoLegArb simulates a two-leg arbitrage and returns the final token1 output.
//
//	Flow: token1 → token0 on DEX2 (buy cheap), token0 → token1 on DEX1 (sell expensive).
//	reserves1 = DEX1 (sell, higher price), reserves2 = DEX2 (buy, lower price).
//	Profit = returned value − amountIn.
//
// Supports mixed V2/V3 legs: each leg independently uses V2 or V3 math based on available data.
func simulateTwoLegArb(amountIn *big.Int, reserves1, reserves2 *bcommon.Reserves, fee1Bps, fee2Bps int) *big.Int {
	if reserves1 == nil || reserves2 == nil {
		return new(big.Int)
	}

	// Leg 1: Buy token0 on DEX2 (cheaper): token1 → token0
	var token0Bought *big.Int
	if isV3Pool(reserves2) {
		// V3: selling token1, buying token0.
		// In canonical terms: if tokens not reversed, this is oneForZero (zeroForOne=false).
		// If tokens reversed, this is zeroForOne (zeroForOne=true).
		zeroForOne := reserves2.TokensReversed
		token0Bought = getAmountOutV3(amountIn, reserves2.SqrtPriceX96, reserves2.TickLiquidity, fee2Bps, zeroForOne)
	} else if reserves2.Reserve0 != nil && reserves2.Reserve1 != nil {
		// V2: constant-product math
		token0Bought = getAmountOutV2(amountIn, reserves2.Reserve1, reserves2.Reserve0, fee2Bps)
	} else {
		return new(big.Int)
	}

	if token0Bought.Sign() <= 0 {
		return new(big.Int)
	}

	// Leg 2: Sell token0 on DEX1 (higher price): token0 → token1
	if isV3Pool(reserves1) {
		// V3: selling token0, buying token1.
		// In canonical terms: if tokens not reversed, this is zeroForOne (zeroForOne=true).
		// If tokens reversed, this is oneForZero (zeroForOne=false).
		zeroForOne := !reserves1.TokensReversed
		out := getAmountOutV3(token0Bought, reserves1.SqrtPriceX96, reserves1.TickLiquidity, fee1Bps, zeroForOne)
		if out.Sign() <= 0 {
			return new(big.Int)
		}
		return out
	} else if reserves1.Reserve0 != nil && reserves1.Reserve1 != nil {
		return getAmountOutV2(token0Bought, reserves1.Reserve0, reserves1.Reserve1, fee1Bps)
	}
	return new(big.Int)
}

// getDEXFeeBps returns the trading fee in basis points for a given DEX.
// V2 DEXes have fixed fees (typically 30 bps = 0.3%).
// V3/LB fees vary per pool; conservative defaults are used when per-pool fee is unavailable.
func getDEXFeeBps(dexName string) int {
	switch dexName {
	// BSC V2
	case "pancakeswap_v2":
		return 25
	case "wigoswap":
		return 19
	case "swapr":
		return 25
	// Avalanche LB — conservative default: actual varies by binStep (1-100+ bps).
	// Use 50 bps to avoid overestimating profit on most LB pools.
	case "traderjoe_lb", "traderjoe_lb_avax":
		return 50
	// Avalanche/Arbitrum V3 — most common tier is 30 bps, but 500/3000 exist.
	// Use 30 bps (matches most common tier); high-fee pools will fail recheck anyway.
	case "uniswap_v3", "uniswap_v3_avax", "uniswap_v3_base",
		"pancakeswap_v3", "pancakeswap_v3_base",
		"sushiswap_v3", "sushiswap_v3_base":
		return 30
	// Algebra (dynamic fees, typically 20-100 bps, use conservative 50)
	case "camelot_v3", "camelot_v4":
		return 50
	// Solidly (ve(3,3)) — typical 30 bps for volatile, 1-5 bps for stable
	case "aerodrome", "aerodrome_slipstream", "ramses", "ramses_v2", "chronos":
		return 30
	default:
		// Most V2 DEXes (pangolin, traderjoe_v2, sushiswap, uniswap_v2, etc.) = 30 bps
		return 30
	}
}

// normalizeFeeToBps converts a raw on-chain pool fee to basis points.
// V3/Algebra pools store fee in 1/1_000_000 scale (e.g. 3000 = 0.3%, 500 = 0.05%).
// V2 pools store fee in basis points already (e.g. 30 = 0.3%).
// isConcentrated should be true for V3/Algebra/CL pools (detected via isV3Pool).
func normalizeFeeToBps(rawFee int, isConcentrated bool) int {
	if rawFee <= 0 {
		return 0
	}
	if !isConcentrated {
		return rawFee // V2: already in bps
	}
	// V3/Algebra: fee units are 1/1_000_000. Divide by 100 to get bps (1/10_000).
	// E.g.: 100 → 1 bps (0.01%), 500 → 5 bps (0.05%), 3000 → 30 bps (0.3%)
	bps := rawFee / 100
	if bps <= 0 {
		bps = 1 // minimum 1 bps (rounding for very small V3 fees like fee=50)
	}
	return bps
}

// getTokenPriceUSD returns the USD price of 1 unit of the given token.
// Uses REAL prices from state — checks pairs with stablecoins (USDT/USDC) first,
// then via wrapped native token (WAVAX/WETH). Never assumes $1 for unknown tokens.
// Returns decimal.Zero if the price cannot be determined.
func (d *Detector) getTokenPriceUSD(chain, tokenAddr string) decimal.Decimal {
	addr := strings.ToLower(tokenAddr)

	// TON native tokens
	if chain == "ton" {
		if addr == "eqaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaam9c" ||
			addr == "native" || addr == "ton" ||
			addr == "eqcm3b12qk1e4yzsf8gtbrt0almnyesbc_dhvfrrtoeffle" {
			return d.getNativeTokenPrice("ton")
		}
		// TON stablecoins
		if addr == "eqcxe6mutqjkfngfarotkot1lzbdiix1kcixrv7nw2id_sds" { // USDT
			return decimal.NewFromInt(1)
		}
		return decimal.Zero
	}

	// Known stablecoins (value = $1)
	if isKnownStablecoin(addr) {
		return decimal.NewFromInt(1)
	}

	// Wrapped native tokens → use native price
	wrappedNative := map[string]string{
		"0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7": "avalanche", // WAVAX
		"0x82af49447d8a07e3bd95bd0d56f35241523fbab1": "arbitrum",  // WETH
		"0xbb4cdb9cbd36b01bd1cbaebf2de08d9173bc095c": "bsc",       // WBNB
		"0x4200000000000000000000000000000000000006": "base",      // WETH on Base
		"0x0d500b1d8e8ef31e21c99d1db9a6444d3adf1270": "polygon",   // WMATIC
		"0x039e2fb66102314ce7b64ce5ce3e5183bc94ad38": "sonic",     // wS (Sonic)
	}
	if nativeChain, ok := wrappedNative[addr]; ok && nativeChain == chain {
		return d.getNativeTokenPrice(chain)
	}

	if d.state == nil {
		return decimal.Zero
	}

	// Major bridged tokens on Avalanche — use GetPriceFloat (reliable, sorted key)
	// same pattern as getNativeTokenPrice to avoid GetPricesForPair direction bugs
	if chain == "avalanche" {
		if price := d.getAvalancheMajorTokenPrice(addr); price.IsPositive() {
			return price
		}
	}

	// Generic fallback: try GetPriceFloat with stablecoins on known DEXes.
	// IMPORTANT: GetPriceFloat returns rate for SORTED pair (lower_addr_higher_addr).
	// The rate = "token1 per token0" where token0 < token1 alphabetically.
	// If addr < stable → rate = "stablecoins per addr" = USD price (correct).
	// If addr > stable → rate = "addr per stablecoin" → need 1/rate for USD price.
	stables := getChainStablecoins(chain)
	dexes := getChainDexes(chain)
	for _, stable := range stables {
		if addr == stable {
			continue
		}
		for _, dex := range dexes {
			rate, ok := d.state.GetPriceFloat(chain, dex, addr, stable)
			if !ok || rate <= 0 {
				continue
			}
			var tokenPrice float64
			if addr < stable {
				// Sorted: addr_stable → rate = stable_per_addr = USD price
				tokenPrice = rate
			} else {
				// Sorted: stable_addr → rate = addr_per_stable → USD = 1/rate
				tokenPrice = 1.0 / rate
			}
			if tokenPrice > 0.0001 && tokenPrice < 1e9 {
				return decimal.NewFromFloat(tokenPrice)
			}
		}
	}

	// Step 2: Via wrapped native token (token→WAVAX→USD)
	// Same direction-awareness: sorted pair rate may need inversion.
	nativeAddr := getChainWrappedNative(chain)
	if nativeAddr != "" && addr != nativeAddr {
		nativePrice := d.getNativeTokenPrice(chain)
		if nativePrice.IsPositive() {
			for _, dex := range dexes {
				rate, ok := d.state.GetPriceFloat(chain, dex, addr, nativeAddr)
				if !ok || rate <= 0 {
					continue
				}
				var nativePerToken float64
				if addr < nativeAddr {
					// Sorted: addr_native → rate = native_per_addr
					nativePerToken = rate
				} else {
					// Sorted: native_addr → rate = addr_per_native → invert
					nativePerToken = 1.0 / rate
				}
				tokenUSD := decimal.NewFromFloat(nativePerToken).Mul(nativePrice)
				if tokenUSD.GreaterThan(decimal.NewFromFloat(0.0001)) && tokenUSD.LessThan(decimal.NewFromInt(1000000)) {
					return tokenUSD
				}
			}
		}
	}

	// Step 3: Via bridge tokens (token→JOE→USD, token→LINK→USD, etc.)
	// For small tokens that only have pairs with mid-cap tokens, not with WAVAX/stables directly.
	// Bridge token prices are computed via WAVAX only (no recursion).
	if chain == "avalanche" && nativeAddr != "" {
		nativePrice := d.getNativeTokenPrice(chain)
		if nativePrice.IsPositive() {
			nativeF, _ := nativePrice.Float64()
			// Use all known flash-loanable tokens as bridges (they all have WAVAX pairs)
			bridgeTokens := make([]string, 0, len(avalancheFlashLoanable))
			for token := range avalancheFlashLoanable {
				if token != nativeAddr && !isKnownStablecoin(token) {
					bridgeTokens = append(bridgeTokens, token)
				}
			}
			for _, bridge := range bridgeTokens {
				if addr == bridge {
					continue
				}
				// Get bridge token price via WAVAX (no recursion)
				var bridgeUSD float64
				for _, dex := range dexes {
					bRate, ok := d.state.GetPriceFloat(chain, dex, bridge, nativeAddr)
					if !ok || bRate <= 0 {
						continue
					}
					var nativePerBridge float64
					if bridge < nativeAddr {
						nativePerBridge = bRate
					} else {
						nativePerBridge = 1.0 / bRate
					}
					bridgeUSD = nativePerBridge * nativeF
					if bridgeUSD > 0.0001 && bridgeUSD < 1e9 {
						break
					}
					bridgeUSD = 0
				}
				if bridgeUSD <= 0 {
					continue
				}
				// Now find token→bridge rate
				for _, dex := range dexes {
					rate, ok := d.state.GetPriceFloat(chain, dex, addr, bridge)
					if !ok || rate <= 0 {
						continue
					}
					var bridgePerToken float64
					if addr < bridge {
						bridgePerToken = rate
					} else {
						bridgePerToken = 1.0 / rate
					}
					tokenUSD := bridgePerToken * bridgeUSD
					if tokenUSD > 0.0001 && tokenUSD < 1e9 {
						return decimal.NewFromFloat(tokenUSD)
					}
				}
			}
		}
	}

	return decimal.Zero
}

// getAvalancheMajorTokenPrice returns USD price for major bridged tokens on Avalanche.
// Collects prices from all DEXes and returns MEDIAN for robustness against stale pools.
func (d *Detector) getAvalancheMajorTokenPrice(addr string) decimal.Decimal {
	type majorToken struct {
		stables  []string
		minPrice float64
		maxPrice float64
	}

	majorTokens := map[string]majorToken{
		"0x49d5c2bdffac6ce2bfdb6640f4f80f226bc10bab": { // WETH.e
			stables:  []string{"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e", "0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664", "0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7"},
			minPrice: 500, maxPrice: 50000,
		},
		"0x50b7545627a5162f82a992c33b87adc75187b218": { // WBTC.e
			stables:  []string{"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e", "0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664", "0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7"},
			minPrice: 10000, maxPrice: 500000,
		},
		"0x152b9d0fdc40c096de345fb23cb0be50e2d82ac3": { // BTC.b
			stables:  []string{"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e", "0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664"},
			minPrice: 10000, maxPrice: 500000,
		},
		"0x2b2c81e08f1af8835a78bb2a90ae924ace0ea4be": { // sAVAX
			stables:  []string{"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e"},
			minPrice: 5, maxPrice: 500,
		},
	}

	mt, ok := majorTokens[addr]
	if !ok {
		return decimal.Zero
	}

	avaxDexes := []string{"traderjoe_v2", "pangolin", "sushiswap", "uniswap_v2", "uniswap_v3", "traderjoe_lb"}

	// Collect ALL valid prices from stablecoin pairs
	var validPrices []float64
	for _, stable := range mt.stables {
		for _, dex := range avaxDexes {
			price, ok := d.state.GetPriceFloat("avalanche", dex, addr, stable)
			if ok && price >= mt.minPrice && price <= mt.maxPrice {
				validPrices = append(validPrices, price)
			}
		}
	}

	// Fallback: via WAVAX
	if len(validPrices) == 0 {
		wavax := "0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7"
		avaxPrice := d.getNativeTokenPrice("avalanche")
		if avaxPrice.IsPositive() {
			avaxF, _ := avaxPrice.Float64()
			for _, dex := range avaxDexes {
				rate, ok := d.state.GetPriceFloat("avalanche", dex, addr, wavax)
				if ok && rate > 0 {
					tokenUSD := rate * avaxF
					if tokenUSD >= mt.minPrice && tokenUSD <= mt.maxPrice {
						validPrices = append(validPrices, tokenUSD)
					}
				}
			}
		}
	}

	if len(validPrices) == 0 {
		return decimal.Zero
	}

	// Return MEDIAN — robust against individual stale DEX prices
	sort.Float64s(validPrices)
	mid := len(validPrices) / 2
	var median float64
	if len(validPrices)%2 == 0 {
		median = (validPrices[mid-1] + validPrices[mid]) / 2
	} else {
		median = validPrices[mid]
	}
	return decimal.NewFromFloat(median)
}

// getChainDexes returns common DEX names for a given chain.
func getChainDexes(chain string) []string {
	switch chain {
	case "avalanche":
		return []string{"traderjoe_v2", "pangolin", "sushiswap", "uniswap_v2", "uniswap_v3", "traderjoe_lb"}
	case "arbitrum":
		return []string{"uniswap_v3", "sushiswap", "camelot", "uniswap_v2"}
	case "bsc":
		return []string{"pancakeswap", "biswap", "apeswap"}
	case "base":
		return []string{"aerodrome", "uniswap_v3", "uniswap_v2", "sushiswap"}
	case "sonic":
		return []string{"spookyswap_v2", "spookyswap_v3", "shadow_cl", "swapx", "shadow", "equalizer"}
	default:
		return nil
	}
}

// isKnownStablecoin returns true if the address is a known stablecoin (USDC/USDT/DAI).
func isKnownStablecoin(addr string) bool {
	stablecoins := map[string]bool{
		// Avalanche
		"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e": true, // USDC
		"0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7": true, // USDT
		"0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664": true, // USDC.e
		"0xc7198437980c041c805a1edcba50c1ce5db95118": true, // USDT.e
		"0xd586e7f844cea2f87f50152665bcbc2c279d8d70": true, // DAI.e
		// Arbitrum
		"0xaf88d065e77c8cc2239327c5edb3a432268e5831": true, // USDC
		"0xff970a61a04b1ca14834a43f5de4533ebddb5cc8": true, // USDC.e
		"0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9": true, // USDT
		"0xda10009cbd5d07dd0cecc66161fc93d7c9000da1": true, // DAI
		// BSC
		"0x55d398326f99059ff775485246999027b3197955": true, // USDT
		"0xe9e7cea3dedca5984780bafc599bd69add087d56": true, // BUSD
		"0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d": true, // USDC
		"0x1af3f329e8be154074d8769d1ffa4ee058b1dbc3": true, // DAI
		// Base
		"0x833589fcd6edb6e08f4c7c32d4f71b54bda02913": true, // USDC
		"0xd9aaec86b65d86f6a7b5b1b0c42ffa531710b6ca": true, // USDbC
		"0x50c5725949a6f0c72e6c4a641f24049a917db0cb": true, // DAI
		// Polygon
		"0x2791bca1f2de4661ed88a30c99a7a9449aa84174": true, // USDC.e
		"0x3c499c542cef5e3811e1192ce70d8cc03d5c3359": true, // USDC
		"0xc2132d05d31c914a87c6611c10748aeb04b58e8f": true, // USDT
		"0x8f3cf7ad23cd3cadbd9735aff958023239c6a063": true, // DAI
		// Sonic
		"0x29219dd400f2bf60e5a23d13be72b486d4038894": true, // USDC
		"0x9fdbc3f8abc05fa8f3ad3c17d2f806c1230c4564": true, // USDT
	}
	return stablecoins[addr]
}

// getChainStablecoins returns stablecoin addresses for a given chain.
func getChainStablecoins(chain string) []string {
	switch chain {
	case "avalanche":
		return []string{
			"0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e", // USDC
			"0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7", // USDT
			"0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664", // USDC.e
			"0xc7198437980c041c805a1edcba50c1ce5db95118", // USDT.e
			"0xd586e7f844cea2f87f50152665bcbc2c279d8d70", // DAI.e
		}
	case "arbitrum":
		return []string{
			"0xaf88d065e77c8cc2239327c5edb3a432268e5831", // USDC
			"0xfd086bc7cd5c481dcc9c85ebe478a1c0b69fcbb9", // USDT
			"0xff970a61a04b1ca14834a43f5de4533ebddb5cc8", // USDC.e
			"0xda10009cbd5d07dd0cecc66161fc93d7c9000da1", // DAI
		}
	case "base":
		return []string{
			"0x833589fcd6edb6e08f4c7c32d4f71b54bda02913", // USDC
			"0xd9aaec86b65d86f6a7b5b1b0c42ffa531710b6ca", // USDbC
			"0x50c5725949a6f0c72e6c4a641f24049a917db0cb", // DAI
		}
	case "bsc":
		return []string{
			"0x55d398326f99059ff775485246999027b3197955", // USDT
			"0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d", // USDC
			"0xe9e7cea3dedca5984780bafc599bd69add087d56", // BUSD
		}
	case "polygon":
		return []string{
			"0xc2132d05d31c914a87c6611c10748aeb04b58e8f", // USDT
			"0x3c499c542cef5e3811e1192ce70d8cc03d5c3359", // USDC
			"0x2791bca1f2de4661ed88a30c99a7a9449aa84174", // USDC.e
		}
	case "sonic":
		return []string{
			"0x29219dd400f2Bf60E5a23d13Be72B486D4038894", // USDC
			"0x9fDbC3f8Abc05Fa8f3Ad3C17D2F806C1230c4564", // USDT
		}
	default:
		return nil
	}
}

// getChainWrappedNative returns the wrapped native token address for a chain.
func getChainWrappedNative(chain string) string {
	switch chain {
	case "avalanche":
		return "0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7" // WAVAX
	case "arbitrum":
		return "0x82af49447d8a07e3bd95bd0d56f35241523fbab1" // WETH
	case "base":
		return "0x4200000000000000000000000000000000000006" // WETH (Base)
	case "bsc":
		return "0xbb4cdb9cbd36b01bd1cbaebf2de08d9173bc095c" // WBNB
	case "polygon":
		return "0x0d500b1d8e8ef31e21c99d1db9a6444d3adf1270" // WMATIC
	case "sonic":
		return "0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38" // wS
	default:
		return ""
	}
}

// createOpportunity creates an opportunity from a price difference.
// Returns (nil, reason) if the opportunity is filtered out.
func (d *Detector) createOpportunity(chain string, pair *TokenPair, diff *PriceDiff) (*Opportunity, string) {
	// SECURITY: Real token safety check (cache + API/eth_call fallback).
	// Synchronized with onchain executor — catches tax tokens, honeypots, blacklists.
	if !d.isTokenSafeForTrading(chain, pair.Token0) {
		return nil, "token0_unsafe"
	}
	if !d.isTokenSafeForTrading(chain, pair.Token1) {
		return nil, "token1_unsafe"
	}

	// Get gas price
	gasPrice, ok := d.state.GetGasPrice(chain)
	var gasPriceWei uint64
	var gasPriceUSD decimal.Decimal
	if ok && gasPrice != nil {
		gasPriceWei = gasPrice.Standard
		gasPriceUSD = gasPrice.StandardUSD
		logger.Debug("Gas price found",
			logger.String("chain", chain),
			logger.Any("standard_wei", gasPriceWei),
			logger.String("standard_usd", gasPriceUSD.String()),
		)
	} else {
		logger.Debug("No gas price found",
			logger.String("chain", chain),
		)
	}

	// Estimate gas cost — dynamic for TON (per-DEX), standard for EVM
	var estimatedGasUSD decimal.Decimal
	var estimatedGas uint64
	if chain == "ton" {
		estimatedGasUSD = d.estimateTONGasUSD([]string{diff.DEX1, diff.DEX2})
		estimatedGas = d.estimateGas(chain, OpportunityTypeTwoLeg)
	} else {
		estimatedGas = d.estimateGas(chain, OpportunityTypeTwoLeg)
		estimatedGasUSD = decimal.NewFromInt(int64(estimatedGas)).Mul(gasPriceUSD)
	}

	// Check if gas cost is acceptable
	if estimatedGasUSD.GreaterThan(d.maxGasCostUSD) {
		logger.Info("Opportunity creation failed: gas too high",
			logger.String("chain", chain),
			logger.String("gas_usd", estimatedGasUSD.String()),
			logger.String("max_gas_usd", d.maxGasCostUSD.String()),
			logger.Uint64("estimated_gas", estimatedGas),
			logger.String("gas_price_usd", gasPriceUSD.String()),
			logger.Uint64("gas_price_wei", gasPriceWei),
		)
		return nil, "gas_high"
	}

	// ACCURATE PROFIT CALCULATION using real AMM math with DEX fees

	calcStart := time.Now() // Measure AMM calculation time

	// Liquidity info (used for position sizing, not filtering).
	minLiquidity := diff.Liquidity1
	if diff.Liquidity2.LessThan(minLiquidity) {
		minLiquidity = diff.Liquidity2
	}

	// Get reserves for both pools FIRST — needed for actual fee lookup and AMM simulation.
	// GetReservesByTokens is a map lookup (O(1)), safe to call before filtering.
	reserves1 := d.state.GetReservesByTokens(chain, diff.DEX1, pair.Token0, pair.Token1)
	reserves2 := d.state.GetReservesByTokens(chain, diff.DEX2, pair.Token0, pair.Token1)

	// Get DEX fees: use actual pool fee from reserves (V3/Algebra/LB have per-pool fees),
	// fall back to hardcoded default for V2 pools.
	// FEE normalize V3 fees ONCE here — V3 stores fee in 1/1M scale (3000=0.3%),
	// must convert to bps (30=0.3%) BEFORE the fees_exceed_spread filter.
	fee1Bps := getDEXFeeBps(diff.DEX1)
	fee2Bps := getDEXFeeBps(diff.DEX2)
	if reserves1 != nil && reserves1.Fee > 0 {
		fee1Bps = normalizeFeeToBps(reserves1.Fee, isV3Pool(reserves1))
	}
	if reserves2 != nil && reserves2.Fee > 0 {
		fee2Bps = normalizeFeeToBps(reserves2.Fee, isV3Pool(reserves2))
	}
	totalFeePct := decimal.NewFromInt(int64(fee1Bps + fee2Bps)).Div(decimal.NewFromInt(100))

	// Quick filter: if mid-price spread can't cover total DEX fees, skip immediately
	grossProfitPct := diff.DiffPct
	if grossProfitPct.LessThanOrEqual(totalFeePct) {
		if d.diagFeesExceedLog.Add(1) <= 10 {
			logger.Debug("fees_exceed_spread detail",
				logger.String("chain", chain),
				logger.String("dex1", diff.DEX1),
				logger.String("dex2", diff.DEX2),
				logger.Int("fee1_bps", fee1Bps),
				logger.Int("fee2_bps", fee2Bps),
				logger.Int("raw_fee1", func() int {
					if reserves1 != nil {
						return reserves1.Fee
					}
					return 0
				}()),
				logger.Int("raw_fee2", func() int {
					if reserves2 != nil {
						return reserves2.Fee
					}
					return 0
				}()),
				logger.Bool("v3_1", reserves1 != nil && isV3Pool(reserves1)),
				logger.Bool("v3_2", reserves2 != nil && isV3Pool(reserves2)),
				logger.String("spread_pct", grossProfitPct.StringFixed(4)),
				logger.String("total_fee_pct", totalFeePct.StringFixed(4)),
			)
		}
		return nil, "fees_exceed_spread"
	}

	if reserves1 == nil || reserves2 == nil ||
		reserves1.Reserve0 == nil || reserves1.Reserve1 == nil ||
		reserves2.Reserve0 == nil || reserves2.Reserve1 == nil {
		logger.Debug("Skipping opportunity: missing reserves for AMM simulation",
			logger.String("chain", chain),
			logger.String("dex1", diff.DEX1),
			logger.String("dex2", diff.DEX2),
		)
		return nil, "missing_reserves"
	}

	// Validate reserves are non-zero (empty pools can't be traded)
	if reserves1.Reserve0.Sign() <= 0 || reserves1.Reserve1.Sign() <= 0 ||
		reserves2.Reserve0.Sign() <= 0 || reserves2.Reserve1.Sign() <= 0 {
		return nil, "zero_reserves"
	}

	// Sanity check: detect garbage reserves caused by decimal/order bugs.
	// Real reserve value divided by 10^decimals should give a human amount.
	// If one side has effectively zero tokens while the other is huge, it's garbage.
	// Check ratio: if reserve0/reserve1 or reserve1/reserve0 > 10^15, skip.
	for _, res := range []*bcommon.Reserves{reserves1, reserves2} {
		ratio := new(big.Int).Div(res.Reserve0, new(big.Int).Add(res.Reserve1, big.NewInt(1)))
		if ratio.BitLen() > 50 { // ratio > ~10^15
			return nil, "garbage_reserves"
		}
		ratio = new(big.Int).Div(res.Reserve1, new(big.Int).Add(res.Reserve0, big.NewInt(1)))
		if ratio.BitLen() > 50 {
			return nil, "garbage_reserves"
		}
	}

	// LB pools (Liquidity Book) use constant-sum bin math, NOT constant-product.
	// V2 AMM math gives wildly wrong profit estimates for LB pools (phantom $2000+ profits
	// that always fail recheck). The graph scanner's simLBSwap handles them correctly,
	// so detector skips LB and lets the graph scanner find real LB opportunities.
	if strings.Contains(diff.DEX1, "lb") || strings.Contains(diff.DEX2, "lb") {
		return nil, "lb_pool"
	}

	// FEE fee1Bps/fee2Bps already normalized above via normalizeFeeToBps().
	// No second override needed — single source of truth.

	// Find optimal input amount and actual profit using ternary search + AMM math
	optimalAmountIn, profitRaw := d.calculateOptimalAmount(
		reserves1, reserves2, pair.Token0Dec, pair.Token1Dec, fee1Bps, fee2Bps,
	)

	if profitRaw.Sign() <= 0 {
		logger.Debug("FILTER: not profitable after AMM math",
			logger.String("chain", chain),
			logger.String("dex1", diff.DEX1),
			logger.String("dex2", diff.DEX2),
			logger.String("gross_spread_pct", grossProfitPct.String()),
			logger.Int("fee1_bps", fee1Bps),
			logger.Int("fee2_bps", fee2Bps),
		)
		return nil, "amm_unprofitable"
	}

	// Convert profit and optimal amount to USD
	token1PriceUSD := d.getTokenPriceUSD(chain, pair.Token1)
	if token1PriceUSD.IsZero() {
		// Fallback: estimate from liquidity data
		r1Decimal := utils.BigIntToDecimal(reserves2.Reserve1, int(pair.Token1Dec))
		if r1Decimal.IsPositive() && diff.Liquidity2.IsPositive() {
			token1PriceUSD = diff.Liquidity2.Div(r1Decimal.Mul(decimal.NewFromInt(2)))
		}
		if token1PriceUSD.IsZero() {
			// Cannot determine token price — skip to avoid fake profit calculations.
			// A default price would create phantom opportunities for de-pegged and unknown tokens.
			logger.Info("Skipping opportunity: unknown token1 price, cannot calculate USD profit",
				logger.String("chain", chain),
				logger.String("token1", truncAddr(pair.Token1, 10)),
				logger.String("dex1", diff.DEX1),
				logger.String("dex2", diff.DEX2),
				logger.String("spread_pct", diff.DiffPct.StringFixed(2)),
			)
			return nil, "unknown_price"
		}
	}

	profitDecimal := utils.BigIntToDecimal(profitRaw, int(pair.Token1Dec))
	optimalAmountDecimal := utils.BigIntToDecimal(optimalAmountIn, int(pair.Token1Dec))
	profitUSD := profitDecimal.Mul(token1PriceUSD)
	optimalAmountUSD := optimalAmountDecimal.Mul(token1PriceUSD)

	// Cap optimal amount at max trade size and price impact limit
	maxAmountUSD := d.maxTradeUSD
	impactLimit := minLiquidity.Mul(d.maxPriceImpactPct).Div(decimal.NewFromInt(100))
	if impactLimit.LessThan(maxAmountUSD) && !impactLimit.IsZero() {
		maxAmountUSD = impactLimit
	}

	// If optimal amount exceeds max, recalculate profit at max amount
	if optimalAmountUSD.GreaterThan(maxAmountUSD) && maxAmountUSD.IsPositive() && token1PriceUSD.IsPositive() {
		// Scale optimal amount down to max
		cappedToken1Amount := maxAmountUSD.Div(token1PriceUSD)
		// Convert to big.Int
		cappedRaw := utils.DecimalToBigInt(cappedToken1Amount, int(pair.Token1Dec))
		if cappedRaw != nil && cappedRaw.Sign() > 0 {
			out := simulateTwoLegArb(cappedRaw, reserves1, reserves2, fee1Bps, fee2Bps)
			newProfit := new(big.Int).Sub(out, cappedRaw)
			if newProfit.Sign() > 0 {
				optimalAmountIn = cappedRaw
				profitRaw = newProfit
				profitDecimal = utils.BigIntToDecimal(profitRaw, int(pair.Token1Dec))
				profitUSD = profitDecimal.Mul(token1PriceUSD)
				optimalAmountDecimal = cappedToken1Amount
				optimalAmountUSD = maxAmountUSD
			}
		}
	}

	// Calculate net profit after gas
	netProfitUSD := profitUSD.Sub(estimatedGasUSD)

	// Calculate actual profit percentage
	var actualProfitPct decimal.Decimal
	if optimalAmountDecimal.IsPositive() {
		actualProfitPct = profitDecimal.Div(optimalAmountDecimal).Mul(decimal.NewFromInt(100))
	}

	calcDuration := time.Since(calcStart)

	logger.Info("AMM calculator: opportunity evaluated",
		logger.String("chain", chain),
		logger.String("dex1", diff.DEX1),
		logger.String("dex2", diff.DEX2),
		logger.String("gross_spread_pct", grossProfitPct.StringFixed(4)),
		logger.String("net_profit_pct", actualProfitPct.StringFixed(4)),
		logger.String("total_fee_pct", totalFeePct.StringFixed(2)),
		logger.Int("fee1_bps", fee1Bps),
		logger.Int("fee2_bps", fee2Bps),
		logger.String("net_profit_usd", netProfitUSD.StringFixed(4)),
		logger.String("gas_usd", estimatedGasUSD.StringFixed(6)),
		logger.String("optimal_amount_usd", optimalAmountUSD.StringFixed(2)),
		logger.String("liquidity_usd", minLiquidity.StringFixed(2)),
		logger.String("calc_time", calcDuration.String()),
	)

	// DIAGNOSTIC: log ALL opportunities with positive net profit for analysis.
	// This captures opportunities that pass AMM calc but get rejected by min_profit or gas_floor.
	if netProfitUSD.IsPositive() {
		spreadBps := grossProfitPct.Mul(decimal.NewFromInt(100)) // pct → bps
		logger.Warn("[LOW_PROFIT] opportunity passed AMM calc",
			logger.String("chain", chain),
			logger.String("token0", pair.Token0),
			logger.String("token1", pair.Token1),
			logger.String("dex1", diff.DEX1),
			logger.String("dex2", diff.DEX2),
			logger.String("net_profit_usd", netProfitUSD.StringFixed(6)),
			logger.String("gross_profit_usd", profitUSD.StringFixed(6)),
			logger.String("optimal_amount_usd", optimalAmountUSD.StringFixed(2)),
			logger.String("spread_bps", spreadBps.StringFixed(1)),
			logger.String("gas_usd", estimatedGasUSD.StringFixed(6)),
			logger.Int("fee1_bps", fee1Bps),
			logger.Int("fee2_bps", fee2Bps),
			logger.String("liquidity_usd", minLiquidity.StringFixed(2)),
		)
	}

	if netProfitUSD.LessThan(d.minProfitUSD) {
		return nil, "below_min_profit"
	}

	// Profit must cover gas with margin. Use configured min_profit, no hardcoded floor.
	// Avalanche gas is ~$0.002/tx, so even small profits are viable.
	gasFloor := estimatedGasUSD.Mul(decimal.NewFromInt(3))
	effectiveMinProfit := d.minProfitUSD
	if gasFloor.GreaterThan(effectiveMinProfit) {
		effectiveMinProfit = gasFloor
	}
	if netProfitUSD.LessThan(effectiveMinProfit) {
		return nil, "below_gas_floor"
	}

	// Calculate liquidity impact
	liquidityImpact := decimal.Zero
	if minLiquidity.IsPositive() {
		liquidityImpact = optimalAmountUSD.Div(minLiquidity).Mul(decimal.NewFromInt(100))
	}

	// Generate unique key for deduplication
	oppKey := generateOpportunityKey(chain, []string{pair.Token0, pair.Token1}, []string{diff.DEX1, diff.DEX2}, OpportunityTypeTwoLeg)

	// Check if opportunity already exists - update it instead of creating duplicate
	d.opportunitiesMu.RLock()
	existingOpp, exists := d.opportunities[oppKey]
	d.opportunitiesMu.RUnlock()

	var oppID string
	if exists {
		oppID = existingOpp.ID
	} else {
		oppID = uuid.New().String()
	}
	// Always use current time, as in triangular detection.
	detectedAt := time.Now()

	opp := &Opportunity{
		ID:                    oppID,
		Key:                   oppKey,
		Type:                  OpportunityTypeTwoLeg,
		Status:                StatusDetected,
		Chain:                 chain,
		Tokens:                []string{pair.Token0, pair.Token1},
		BaseToken:             pair.Token1,
		SpreadPct:             diff.DiffPct,
		SpreadBps:             diff.DiffBps,
		EstimatedProfitUSD:    netProfitUSD,
		EstimatedProfitPct:    actualProfitPct,
		OptimalAmountIn:       optimalAmountIn,
		OptimalAmountInUSD:    optimalAmountUSD,
		EstimatedGasUSD:       estimatedGasUSD,
		EstimatedGas:          estimatedGas,
		AvailableLiquidityUSD: minLiquidity,
		LiquidityImpact:       liquidityImpact,
		DetectedAt:            detectedAt,
		LastSeenAt:            time.Now(),
		ExpiresAt:             time.Now().Add(d.config.Trading.OpportunityTTL),
		ValidityWindow:        d.config.Trading.OpportunityTTL,
		GasPrice:              gasPriceWei,
		Path:                  make([]*TradeLeg, 2),
	}

	// Resolve pool addresses for both legs
	pool2 := d.resolvePoolAddress(chain, diff.DEX2, pair.Token0, pair.Token1, reserves2)
	pool1 := d.resolvePoolAddress(chain, diff.DEX1, pair.Token0, pair.Token1, reserves1)

	// Build trade path
	// Leg 1: Buy on DEX2 (lower price)
	opp.Path[0] = &TradeLeg{
		Index:       0,
		DEX:         diff.DEX2,
		Pool:        pool2,
		TokenIn:     pair.Token1,
		TokenOut:    pair.Token0,
		TokenInDec:  pair.Token1Dec,
		TokenOutDec: pair.Token0Dec,
		Price:       diff.Price2,
		Reserves:    reserves2,
		PoolFee:     uint32(fee2Bps),
	}

	// Leg 2: Sell on DEX1 (higher price)
	opp.Path[1] = &TradeLeg{
		Index:       1,
		DEX:         diff.DEX1,
		Pool:        pool1,
		TokenIn:     pair.Token0,
		TokenOut:    pair.Token1,
		TokenInDec:  pair.Token0Dec,
		TokenOutDec: pair.Token1Dec,
		Price:       diff.Price1,
		Reserves:    reserves1,
		PoolFee:     uint32(fee1Bps),
	}

	return opp, ""
}

// validateOpportunity validates an opportunity
func (d *Detector) validateOpportunity(opp *Opportunity) bool {
	// Log all validation checks for debugging
	logger.Debug("Validating opportunity",
		logger.String("id", opp.ID),
		logger.String("chain", opp.Chain),
		logger.String("spread_pct", opp.SpreadPct.String()),
		logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
		logger.String("liquidity_usd", opp.AvailableLiquidityUSD.String()),
		logger.String("gas_usd", opp.EstimatedGasUSD.String()),
	)

	// Check minimum profit
	if opp.EstimatedProfitUSD.LessThan(d.minProfitUSD) {
		logger.Info("Opportunity REJECTED: profit too low",
			logger.String("chain", opp.Chain),
			logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
			logger.String("min_profit_usd", d.minProfitUSD.String()),
		)
		return false
	}

	// Sanity cap: reject absurdly high profit estimates (e.g. $3.3B).
	maxReasonableProfit := decimal.NewFromInt(999_999_999)
	if opp.EstimatedProfitUSD.GreaterThan(maxReasonableProfit) {
		logger.Warn("Opportunity REJECTED: profit estimate unrealistically high (likely dead pool)",
			logger.String("chain", opp.Chain),
			logger.String("id", opp.ID),
			logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
			logger.String("max_reasonable", maxReasonableProfit.String()),
		)
		return false
	}

	// Check liquidity against configured minimum
	if opp.AvailableLiquidityUSD.LessThan(d.minLiquidityUSD) {
		logger.Info("Opportunity REJECTED: liquidity too low",
			logger.String("chain", opp.Chain),
			logger.String("liquidity_usd", opp.AvailableLiquidityUSD.String()),
			logger.String("min_liquidity_usd", d.minLiquidityUSD.String()),
		)
		return false
	}

	// Sanity: reject spread > 50%
	maxReasonableSpread := decimal.NewFromInt(999)
	if opp.SpreadPct.GreaterThan(maxReasonableSpread) {
		return false
	}

	// Check price impact
	if opp.LiquidityImpact.GreaterThan(d.maxPriceImpactPct) {
		return false
	}

	// Check gas cost
	if opp.EstimatedGasUSD.GreaterThan(d.maxGasCostUSD) {
		return false
	}

	// Check if expired
	if time.Now().After(opp.ExpiresAt) {
		return false
	}

	return true
}

// calculateOptimalAmount finds the input amount (in token1 units) that maximizes
// two-leg arbitrage profit using ternary search on the AMM profit function.
// Returns (optimalAmountIn, profitInToken1Raw). Both are zero if no profitable arb.
// reserves1 = DEX1 (sell, higher price), reserves2 = DEX2 (buy, lower price).
func (d *Detector) calculateOptimalAmount(reserves1, reserves2 *bcommon.Reserves, dec0, dec1 uint8, fee1Bps, fee2Bps int) (*big.Int, *big.Int) {
	if reserves1 == nil || reserves2 == nil {
		return big.NewInt(0), big.NewInt(0)
	}
	// V3 pools need SqrtPriceX96+TickLiquidity OR Reserve0/Reserve1 (virtual reserves)
	// V2 pools need Reserve0/Reserve1
	r1HasReserves := reserves1.Reserve0 != nil && reserves1.Reserve1 != nil
	r2HasReserves := reserves2.Reserve0 != nil && reserves2.Reserve1 != nil
	if !r1HasReserves && !isV3Pool(reserves1) {
		return big.NewInt(0), big.NewInt(0)
	}
	if !r2HasReserves && !isV3Pool(reserves2) {
		return big.NewInt(0), big.NewInt(0)
	}

	// For LB pools: use ActiveBinReserve (sum of bins near active price) instead
	// of total reserves. Total reserves overstate liquidity because most bins are empty.
	// V3 pools: pass through as-is (V3 data is used by simulateTwoLegArb directly).
	effRes1 := reserves1
	effRes2 := reserves2
	if !isV3Pool(reserves1) && reserves1.ActiveBinReserve0 != nil && reserves1.ActiveBinReserve1 != nil {
		effRes1 = &bcommon.Reserves{
			Reserve0: reserves1.ActiveBinReserve0,
			Reserve1: reserves1.ActiveBinReserve1,
			Fee:      reserves1.Fee,
		}
	}
	if !isV3Pool(reserves2) && reserves2.ActiveBinReserve0 != nil && reserves2.ActiveBinReserve1 != nil {
		effRes2 = &bcommon.Reserves{
			Reserve0: reserves2.ActiveBinReserve0,
			Reserve1: reserves2.ActiveBinReserve1,
			Fee:      reserves2.Fee,
		}
	}

	// Search range: [1, min(reserve1_DEX1, reserve1_DEX2) / 5]
	// Cap at 20% of smaller token1 reserve to limit price impact.
	// For V3 pools, Reserve1 contains virtual reserves (L * sqrtP / Q96) which is correct.
	if effRes1.Reserve1 == nil || effRes2.Reserve1 == nil ||
		effRes1.Reserve1.Sign() <= 0 || effRes2.Reserve1.Sign() <= 0 {
		return big.NewInt(0), big.NewInt(0)
	}
	maxInput := new(big.Int).Set(effRes2.Reserve1)
	if effRes1.Reserve1.Cmp(maxInput) < 0 {
		maxInput = new(big.Int).Set(effRes1.Reserve1)
	}
	maxInput.Div(maxInput, big.NewInt(5))

	if maxInput.Sign() <= 0 {
		return big.NewInt(0), big.NewInt(0)
	}

	lo := big.NewInt(1)
	hi := new(big.Int).Set(maxInput)

	// Ternary search for maximum profit (profit function is concave for AMMs).
	// 64 iterations gives precision of maxInput / 3^64 ≈ 0 — more than enough.
	// All operations are big.Int arithmetic only — no RPC, no I/O, ~10µs total.
	for i := 0; i < 64; i++ {
		diff := new(big.Int).Sub(hi, lo)
		if diff.Cmp(big.NewInt(3)) <= 0 {
			break
		}
		third := new(big.Int).Div(diff, big.NewInt(3))
		m1 := new(big.Int).Add(lo, third)
		m2 := new(big.Int).Sub(hi, third)

		out1 := simulateTwoLegArb(m1, effRes1, effRes2, fee1Bps, fee2Bps)
		profit1 := new(big.Int).Sub(out1, m1)

		out2 := simulateTwoLegArb(m2, effRes1, effRes2, fee1Bps, fee2Bps)
		profit2 := new(big.Int).Sub(out2, m2)

		if profit1.Cmp(profit2) < 0 {
			lo = m1
		} else {
			hi = m2
		}
	}

	optimal := new(big.Int).Add(lo, hi)
	optimal.Div(optimal, big.NewInt(2))

	out := simulateTwoLegArb(optimal, effRes1, effRes2, fee1Bps, fee2Bps)
	profit := new(big.Int).Sub(out, optimal)

	if profit.Sign() <= 0 {
		return big.NewInt(0), big.NewInt(0)
	}

	return optimal, profit
}

// calculateLiquidityUSD calculates liquidity in USD
func (d *Detector) calculateLiquidityUSD(reserves *bcommon.Reserves, dec0, dec1 uint8, chain string) decimal.Decimal {
	if reserves == nil || reserves.Reserve0 == nil || reserves.Reserve1 == nil {
		return decimal.Zero
	}

	// Get native token price for rough USD estimation
	nativePrice := d.getNativeTokenPrice(chain)
	if nativePrice.IsZero() {
		return decimal.Zero
	}

	// Convert reserves to decimal
	r0 := utils.BigIntToDecimal(reserves.Reserve0, int(dec0))
	r1 := utils.BigIntToDecimal(reserves.Reserve1, int(dec1))

	// Estimate USD value per side using native price as proxy.
	// NOTE: This is a rough estimate. For accurate values, use getLiquidityForPair()
	// which uses actual per-token USD prices.
	usd0 := r0.Mul(nativePrice)
	usd1 := r1.Mul(nativePrice)

	// Use MIN(side0, side1) × 2 — effective liquidity limited by smaller side
	minSide := usd0
	if usd1.LessThan(minSide) {
		minSide = usd1
	}
	return minSide.Mul(decimal.NewFromInt(2))
}

// estimateGas estimates gas for opportunity type (in native token units: nanoTON for TON, gas units for EVM)
// TON-10 Realistic gas costs per DEX and opportunity type
func (d *Detector) estimateGas(chain string, oppType OpportunityType) uint64 {
	switch chain {
	case "ton":
		// TON gas in nanoTON — dynamic per hop count
		hops := tonHopsForOppType(oppType)
		return uint64(hops) * 300000000 // 0.3 TON avg per hop
	case "bsc":
		switch oppType {
		case OpportunityTypeTwoLeg:
			return 300000
		case OpportunityTypeTriangular:
			return 500000
		default:
			return 400000
		}
	case "arbitrum":
		switch oppType {
		case OpportunityTypeTwoLeg:
			return 500000
		case OpportunityTypeTriangular:
			return 800000
		default:
			return 600000
		}
	case "avalanche":
		// Avalanche C-Chain gas estimates.
		// Two-leg swaps on TraderJoe/Pangolin typically use ~250-350K gas.
		// Triangular arb (3 swaps via V2/LB) typically uses ~400-500K gas.
		switch oppType {
		case OpportunityTypeTwoLeg:
			return 350000
		case OpportunityTypeTriangular:
			return 500000
		default:
			return 400000
		}
	case "sonic":
		// Sonic gas estimates — higher gas limits due to CL pools.
		switch oppType {
		case OpportunityTypeTwoLeg:
			return 2_100_000
		case OpportunityTypeTriangular:
			return 4_000_000
		default:
			return 8_000_000
		}
	default:
		return 500000
	}
}

// tonHopsForOppType returns estimated hop count for opportunity type
func tonHopsForOppType(oppType OpportunityType) int {
	switch oppType {
	case OpportunityTypeTwoLeg:
		return 2
	case OpportunityTypeTriangular:
		return 3
	default:
		return 1
	}
}

// tonGasPerLeg returns gas in nanoTON for a specific DEX
func tonGasPerLeg(dexName string) int64 {
	switch strings.ToLower(dexName) {
	case "dedust":
		return 200000000 // 0.2 TON
	case "stonfi", "stonfi_v2":
		return 400000000 // 0.4 TON
	default:
		return 300000000 // 0.3 TON conservative
	}
}

// estimateTONGasUSD calculates dynamic TON gas cost in USD given specific legs
// This is the preferred method when leg details are available
func (d *Detector) estimateTONGasUSD(legs []string) decimal.Decimal {
	var totalNanoTON int64
	for _, dexName := range legs {
		totalNanoTON += tonGasPerLeg(dexName)
	}
	gasTON := decimal.NewFromInt(totalNanoTON).Div(decimal.NewFromInt(1_000_000_000))
	tonPrice := d.getNativeTokenPrice("ton")
	if tonPrice.IsZero() {
		// Conservative fallback when no price
		return gasTON.Mul(decimal.NewFromFloat(5.0))
	}
	return gasTON.Mul(tonPrice)
}

// estimateGasCostForTON calculates gas in USD for a TON opportunity by type (when legs unknown)
func (d *Detector) estimateGasCostForTON(oppType OpportunityType) decimal.Decimal {
	hops := tonHopsForOppType(oppType)
	totalNanoTON := int64(hops) * 300000000 // 0.3 TON avg per hop
	gasTON := decimal.NewFromInt(totalNanoTON).Div(decimal.NewFromInt(1_000_000_000))
	tonPrice := d.getNativeTokenPrice("ton")
	if tonPrice.IsZero() {
		return gasTON.Mul(decimal.NewFromFloat(5.0))
	}
	return gasTON.Mul(tonPrice)
}

// getNativeTokenPrice returns native token price in USD.
// Try to get real price from state first, fallback to conservative estimates.
// The hardcoded prices were contradictory (BNB $300 here vs $600 in getTokenPriceUSD).
func (d *Detector) getNativeTokenPrice(chain string) decimal.Decimal {
	// Try to get real price from state
	switch chain {
	case "ton":
		// TON-08/09 Try multiple DEXes for TON/USDT price, not just DeDust
		tonNative := "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"
		tonUSDT := "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs"
		// Try DeDust first (most liquid)
		tonPrice, ok := d.state.GetPriceFloat(chain, "dedust", tonNative, tonUSDT)
		if ok && tonPrice > 0 {
			return decimal.NewFromFloat(tonPrice)
		}
		// Try STON.fi (use pTON address for STON.fi)
		stonfiPTON := "EQCM3B12QK1e4yZSf8GtBRT0aLMNyEsBc_DhVfRRtOEffLez"
		tonPrice, ok = d.state.GetPriceFloat(chain, "stonfi", stonfiPTON, tonUSDT)
		if ok && tonPrice > 0 {
			return decimal.NewFromFloat(tonPrice)
		}
		// Also try with native address on STON.fi (in case state uses normalized addr)
		tonPrice, ok = d.state.GetPriceFloat(chain, "stonfi", tonNative, tonUSDT)
		if ok && tonPrice > 0 {
			return decimal.NewFromFloat(tonPrice)
		}
		// TON-08 Return zero to signal "no price available" — caller should skip opportunity
		// rather than trading with wrong price. Log warning for visibility.
		logger.Warn("TON native price unavailable from any DEX — opportunities may be skipped")
		return decimal.Zero
	case "bsc":
		bnbPrice, ok := d.state.GetPriceFloat(chain, "pancakeswap",
			"0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c",
			"0x55d398326f99059fF775485246999027B3197955")
		if ok && bnbPrice > 0 {
			return decimal.NewFromFloat(bnbPrice)
		}
		return decimal.NewFromFloat(600.0) // Conservative BNB estimate
	case "arbitrum":
		// Try multiple DEXes for WETH/USDC price
		arbDexes := []string{"uniswap_v3", "sushiswap", "camelot", "uniswap_v2"}
		for _, dex := range arbDexes {
			ethPrice, ok := d.state.GetPriceFloat(chain, dex,
				"0x82aF49447D8a07e3bd95BD0d56f35241523fBab1", // WETH
				"0xaf88d065e77c8cC2239327C5EDb3A432268e5831") // USDC
			if ok && ethPrice > 0 {
				return decimal.NewFromFloat(ethPrice)
			}
		}
		// Backup: try WETH/USDT pairs
		for _, dex := range arbDexes {
			ethPrice, ok := d.state.GetPriceFloat(chain, dex,
				"0x82aF49447D8a07e3bd95BD0d56f35241523fBab1", // WETH
				"0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9") // USDT
			if ok && ethPrice > 0 {
				return decimal.NewFromFloat(ethPrice)
			}
		}
		return decimal.NewFromFloat(2500.0) // Conservative ETH estimate (last resort)
	case "avalanche":
		// Try WAVAX/stablecoin on multiple DEXes
		wavax := "0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7"
		avaxStables := []string{
			"0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E", // USDC (native)
			"0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664", // USDC.e (bridged)
			"0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7", // USDT (native)
		}
		avaxDexes := []string{"traderjoe_v2", "pangolin", "sushiswap", "uniswap_v2", "traderjoe_lb", "uniswap_v3"}
		for _, stable := range avaxStables {
			for _, dex := range avaxDexes {
				avaxPrice, ok := d.state.GetPriceFloat(chain, dex, wavax, stable)
				if ok && avaxPrice > 0.01 && avaxPrice < 100000 {
					return decimal.NewFromFloat(avaxPrice)
				}
			}
		}
		return decimal.NewFromFloat(25.0) // Conservative AVAX estimate (last resort)
	case "base":
		weth := "0x4200000000000000000000000000000000000006"
		usdcBase := "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"
		baseDexes := []string{"aerodrome", "uniswap_v3", "uniswap_v2", "sushiswap"}
		for _, dex := range baseDexes {
			ethPrice, ok := d.state.GetPriceFloat(chain, dex, weth, usdcBase)
			if ok && ethPrice > 0 {
				return decimal.NewFromFloat(ethPrice)
			}
		}
		return decimal.NewFromFloat(2500.0) // Conservative ETH estimate
	case "solana":
		return decimal.NewFromFloat(150.0)
	case "sonic":
		// Try wS/USDC on Sonic DEXes
		wS := "0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38"
		sonicUSDC := "0x29219dd400f2Bf60E5a23d13Be72B486D4038894"
		sonicDexes := []string{"spookyswap_v2", "shadow_cl", "swapx", "shadow", "equalizer", "spookyswap_v3"}
		for _, dex := range sonicDexes {
			sPrice, ok := d.state.GetPriceFloat(chain, dex, wS, sonicUSDC)
			if ok && sPrice > 0.01 && sPrice < 10000 {
				return decimal.NewFromFloat(sPrice)
			}
		}
		return decimal.RequireFromString("0.50") // Conservative wS estimate (last resort)
	default:
		return decimal.NewFromInt(1)
	}
}

// processStateUpdates processes state updates in EVENT-DRIVEN mode
// OPTIMIZED: Uses batching to reduce CPU load - processes up to 10 updates per 100ms
func (d *Detector) processStateUpdates() {
	defer d.wg.Done()

	logger.Info("Starting event-driven opportunity detection (batched)")

	// Rate limiting: process batches every 100ms instead of every update
	batchTicker := time.NewTicker(limits.Get().Detector.BatchInterval)
	defer batchTicker.Stop()

	var pendingUpdates []state.StateUpdate
	const maxBatchSize = 50 // process more updates per tick to keep up with 7500+ pools

	for {
		select {
		case <-d.ctx.Done():
			logger.Info("Stopping event-driven detection")
			return

		case update, ok := <-d.stateUpdates:
			if !ok {
				logger.Warn("State updates channel closed")
				return
			}

			// Only collect price updates
			if update.Type != state.UpdateTypePrice {
				continue
			}

			// BSC uses dedicated onchain executor — skip in general detector
			if update.Chain == "bsc" {
				continue
			}

			// Add to pending batch (limit size to prevent memory growth)
			if len(pendingUpdates) < maxBatchSize*20 {
				pendingUpdates = append(pendingUpdates, update)
			}

		case <-batchTicker.C:
			// Process batch of updates
			if len(pendingUpdates) == 0 {
				continue
			}

			// Take up to maxBatchSize updates
			batch := pendingUpdates
			if len(batch) > maxBatchSize {
				batch = pendingUpdates[:maxBatchSize]
				pendingUpdates = pendingUpdates[maxBatchSize:]
			} else {
				pendingUpdates = nil
			}

			// Process each update in batch
			for _, update := range batch {
				d.processOneUpdate(update)
			}
		}
	}
}

// processOneUpdate handles a single state update
func (d *Detector) processOneUpdate(update state.StateUpdate) {
	// Parse the key to get pair and dex info
	// Key format: "token0_token1_dex"
	chain := update.Chain
	key := update.Key

	// Extract tokens from key (format: token0_token1_dex)
	parts := strings.Split(key, "_")
	if len(parts) < 3 {
		return // Invalid key format
	}

	// Reconstruct token addresses (they may contain underscores, dex is last part)
	dex := parts[len(parts)-1]
	pairKey := strings.Join(parts[:len(parts)-1], "_")
	tokenParts := strings.SplitN(pairKey, "_", 2)
	if len(tokenParts) != 2 {
		return
	}
	token0 := tokenParts[0]
	token1 := tokenParts[1]

	// Detect arbitrage for this specific pair
	detected := d.detectForPair(chain, token0, token1, dex)

	if detected > 0 {
		logger.Debug("Event-driven detection found opportunity",
			logger.String("chain", chain),
			logger.String("token0", token0[:min(16, len(token0))]+"..."),
			logger.String("token1", token1[:min(16, len(token1))]+"..."),
			logger.String("dex", dex),
			logger.Int("detected", detected),
		)
	}
}

// detectForPair detects arbitrage opportunities for a specific token pair
// Called by event-driven processor when a price update is received
// Returns the number of opportunities detected
// OPTIMIZED: Uses GetPricesForPair instead of GetAllPricesForChain for O(1) lookup
func (d *Detector) detectForPair(chain, token0, token1, updatedDEX string) int {
	var detected int

	// OPTIMIZED: Get prices only for this specific pair (O(1) instead of O(n))
	pairPrices := d.state.GetPricesForPair(chain, token0, token1)
	if len(pairPrices) < 2 {
		return 0 // Need at least 2 DEXes to find arbitrage
	}

	// Collect prices from all DEXes using decimal.Decimal for precision
	type dexPrice struct {
		dex   string
		price decimal.Decimal
	}
	var prices []dexPrice

	for dex, priceData := range pairPrices {
		if priceData != nil && !priceData.Value.IsZero() && priceData.Value.IsPositive() {
			// Remove _inv suffix for display if present
			cleanDex := strings.TrimSuffix(dex, "_inv")
			prices = append(prices, dexPrice{dex: cleanDex, price: priceData.Value})
		}
	}

	// Need at least 2 DEXes to find arbitrage
	if len(prices) < 2 {
		return 0
	}

	hundred := decimal.NewFromInt(100)

	// Compare prices between DEXes using decimal arithmetic
	for i := 0; i < len(prices); i++ {
		for j := i + 1; j < len(prices); j++ {
			p1 := prices[i]
			p2 := prices[j]

			// Calculate spread using decimal arithmetic
			var spread decimal.Decimal
			var buyDEX, sellDEX string
			var buyPrice, sellPrice decimal.Decimal

			if p1.price.GreaterThan(p2.price) {
				spread = p1.price.Sub(p2.price).Div(p2.price).Mul(hundred)
				buyDEX = p2.dex
				sellDEX = p1.dex
				buyPrice = p2.price
				sellPrice = p1.price
			} else {
				spread = p2.price.Sub(p1.price).Div(p1.price).Mul(hundred)
				buyDEX = p1.dex
				sellDEX = p2.dex
				buyPrice = p1.price
				sellPrice = p2.price
			}

			// Check minimum spread
			spreadBps := int(spread.Mul(hundred).IntPart())
			if spreadBps < d.minSpreadBps {
				continue
			}

			// Create opportunity
			opp := d.createOpportunityFromPricesDecimal(chain, token0, token1, buyDEX, sellDEX, buyPrice, sellPrice, spread)
			if opp == nil {
				continue
			}

			// Evaluate with Brain (trains ML + decides execute/skip)
			shouldExecute, reason := d.EvaluateWithBrain(opp)
			if !shouldExecute {
				logger.Debug("Brain rejected event-driven opportunity",
					logger.String("id", opp.ID),
					logger.String("chain", chain),
					logger.String("reason", reason),
				)
				continue // actually skip rejected opportunities (honeypots, etc.)
			}

			// Store by Key for deduplication (consistent with other detection paths)
			d.opportunitiesMu.Lock()
			if existing, ok := d.opportunities[opp.Key]; ok {
				// Update expiry, prices AND DetectedAt on re-detection
				existing.ExpiresAt = opp.ExpiresAt
				existing.LastSeenAt = time.Now()
				existing.DetectedAt = time.Now() // fresh timestamp for staleness check
				existing.SpreadPct = opp.SpreadPct
				existing.SpreadBps = opp.SpreadBps
				existing.EstimatedProfitUSD = opp.EstimatedProfitUSD
				existing.EstimatedProfitPct = opp.EstimatedProfitPct
				existing.Path = opp.Path
				d.opportunitiesMu.Unlock()
				continue
			}
			d.opportunities[opp.Key] = opp
			d.opportunitiesMu.Unlock()

			// Forward to execution loop (non-blocking callback)
			d.executionCbMu.RLock()
			execCb := d.executionCallback
			d.executionCbMu.RUnlock()
			if execCb != nil {
				execCb(opp)
			}

			// Send to output channel
			select {
			case d.opportunityChan <- opp:
				detected++
				metrics.Get().IncrementCounter("detector_opportunities_detected", map[string]string{
					"chain": chain,
					"type":  string(opp.Type),
				})
			default:
				logger.Warn("Opportunity channel full, dropping opportunity",
					logger.String("id", opp.ID),
				)
			}
		}
	}

	return detected
}

// createOpportunityFromPricesDecimal creates an opportunity from decimal price comparison .
// Uses real AMM math with reserves when available for accurate profit calculation.
//
// IMPORTANT: Path direction must match createOpportunity():
//
//	Leg 0: Buy token0 on buyDEX (lower price): token1 → token0
//	Leg 1: Sell token0 on sellDEX (higher price): token0 → token1
//	Flow: token1 → token0 → token1 (start and end with token1)
func (d *Detector) createOpportunityFromPricesDecimal(chain, token0, token1, buyDEX, sellDEX string, buyPrice, sellPrice, spreadPct decimal.Decimal) *Opportunity {
	// Sanity check: reject unrealistic spreads (> 100% = stale/wrong prices)
	maxRealisticSpread := decimal.NewFromInt(100) // 100%
	if spreadPct.Abs().GreaterThan(maxRealisticSpread) {
		return nil
	}

	// Skip pairs where NEITHER token has a known USD price.
	// Without at least one token with known price, profit calculation is unreliable.
	price0 := d.getTokenPriceUSD(chain, token0)
	price1 := d.getTokenPriceUSD(chain, token1)
	if price0.IsZero() && price1.IsZero() {
		return nil
	}

	// Skip pairs where neither token is flash-loanable (onchain mode needs flash loans).
	// Without a flash-loanable token, the execution loop will always reject at Gate 1.5.
	if chain == "avalanche" && !isAvalancheFlashLoanable(token0) && !isAvalancheFlashLoanable(token1) {
		return nil
	}

	// Generate unique key for deduplication
	key := generateOpportunityKey(chain, []string{token0, token1}, []string{buyDEX, sellDEX}, OpportunityTypeTwoLeg)

	// Get reserves for both pools — needed for AMM simulation
	reservesBuy := d.state.GetReservesByTokens(chain, buyDEX, token0, token1)
	reservesSell := d.state.GetReservesByTokens(chain, sellDEX, token0, token1)

	// LB pools: V2 math gives phantom profits for LB (constant-sum bins).
	// Graph scanner handles LB via simLBSwap correctly.
	if strings.Contains(buyDEX, "lb") || strings.Contains(sellDEX, "lb") {
		return nil
	}

	// Get DEX fees: use actual pool fee from reserves (V3/Algebra/LB), fall back to default.
	fee1Bps := getDEXFeeBps(sellDEX)
	fee2Bps := getDEXFeeBps(buyDEX)
	if reservesSell != nil && reservesSell.Fee > 0 {
		fee1Bps = reservesSell.Fee
	}
	if reservesBuy != nil && reservesBuy.Fee > 0 {
		fee2Bps = reservesBuy.Fee
	}

	// Get token decimals
	token0Dec := uint8(d.getTokenDecimalsCached(chain, token0))
	token1Dec := uint8(d.getTokenDecimalsCached(chain, token1))

	// Estimate gas
	gasUSD := d.estimateGasCostUSD(chain)

	// Get liquidity (use minimum of both pools)
	liquidityBuy := d.getLiquidityForPair(chain, buyDEX, token0, token1)
	liquiditySell := d.getLiquidityForPair(chain, sellDEX, token0, token1)
	liquidity := liquidityBuy
	if liquiditySell.LessThan(liquidity) && liquiditySell.IsPositive() {
		liquidity = liquiditySell
	}
	if liquidity.LessThan(d.minLiquidityUSD) {
		return nil
	}

	var netProfitUSD decimal.Decimal
	var optimalAmountIn *big.Int
	var optimalAmountUSD decimal.Decimal
	var actualProfitPct decimal.Decimal

	// Use real AMM math if reserves are available (accurate path, like createOpportunity)
	if reservesBuy != nil && reservesSell != nil &&
		reservesBuy.Reserve0 != nil && reservesBuy.Reserve1 != nil &&
		reservesSell.Reserve0 != nil && reservesSell.Reserve1 != nil {

		// Validate reserves are non-zero (same check as createOpportunity)
		if reservesBuy.Reserve0.Sign() <= 0 || reservesBuy.Reserve1.Sign() <= 0 ||
			reservesSell.Reserve0.Sign() <= 0 || reservesSell.Reserve1.Sign() <= 0 {
			return nil
		}

		// Sanity check: detect garbage reserves (same check as createOpportunity)
		for _, res := range []*bcommon.Reserves{reservesBuy, reservesSell} {
			ratio := new(big.Int).Div(res.Reserve0, new(big.Int).Add(res.Reserve1, big.NewInt(1)))
			if ratio.BitLen() > 50 {
				return nil
			}
			ratio = new(big.Int).Div(res.Reserve1, new(big.Int).Add(res.Reserve0, big.NewInt(1)))
			if ratio.BitLen() > 50 {
				return nil
			}
		}

		// Override fees with actual per-pool values when available (V3/Algebra/LB)
		if reservesSell.Fee > 0 {
			fee1Bps = reservesSell.Fee
		}
		if reservesBuy.Fee > 0 {
			fee2Bps = reservesBuy.Fee
		}

		// reservesSell = DEX1 (sell, higher price), reservesBuy = DEX2 (buy, lower price)
		optimalAmountIn, profitRaw := d.calculateOptimalAmount(
			reservesSell, reservesBuy, token0Dec, token1Dec, fee1Bps, fee2Bps,
		)
		if profitRaw.Sign() <= 0 {
			return nil // Not profitable after real AMM math + fees
		}

		// Convert profit and optimal amount to USD using token1 price
		token1PriceUSD := price1
		if token1PriceUSD.IsZero() {
			// Fallback: estimate from reserves + liquidity
			r1Decimal := utils.BigIntToDecimal(reservesBuy.Reserve1, int(token1Dec))
			if r1Decimal.IsPositive() && liquidityBuy.IsPositive() {
				token1PriceUSD = liquidityBuy.Div(r1Decimal.Mul(decimal.NewFromInt(2)))
			}
			if token1PriceUSD.IsZero() {
				return nil // Cannot determine token price
			}
		}

		profitDecimal := utils.BigIntToDecimal(profitRaw, int(token1Dec))
		optimalAmountDecimal := utils.BigIntToDecimal(optimalAmountIn, int(token1Dec))
		profitUSD := profitDecimal.Mul(token1PriceUSD)
		optimalAmountUSD = optimalAmountDecimal.Mul(token1PriceUSD)

		// Cap optimal amount at max trade size and price impact limit
		maxAmountUSD := d.maxTradeUSD
		impactLimit := liquidity.Mul(d.maxPriceImpactPct).Div(decimal.NewFromInt(100))
		if impactLimit.LessThan(maxAmountUSD) && !impactLimit.IsZero() {
			maxAmountUSD = impactLimit
		}

		// If optimal amount exceeds max, recalculate profit at max amount
		if optimalAmountUSD.GreaterThan(maxAmountUSD) && maxAmountUSD.IsPositive() && token1PriceUSD.IsPositive() {
			cappedToken1Amount := maxAmountUSD.Div(token1PriceUSD)
			cappedRaw := utils.DecimalToBigInt(cappedToken1Amount, int(token1Dec))
			if cappedRaw != nil && cappedRaw.Sign() > 0 {
				out := simulateTwoLegArb(cappedRaw, reservesSell, reservesBuy, fee1Bps, fee2Bps)
				newProfit := new(big.Int).Sub(out, cappedRaw)
				if newProfit.Sign() > 0 {
					optimalAmountIn = cappedRaw
					profitDecimal = utils.BigIntToDecimal(newProfit, int(token1Dec))
					profitUSD = profitDecimal.Mul(token1PriceUSD)
					optimalAmountUSD = maxAmountUSD
				}
			}
		}

		netProfitUSD = profitUSD.Sub(gasUSD)
		if optimalAmountDecimal.IsPositive() {
			actualProfitPct = profitDecimal.Div(optimalAmountDecimal).Mul(decimal.NewFromInt(100))
		}
	} else {
		// Fallback: spread-based estimation (no reserves available).
		// Cap trade amount at liquidity / 2 to avoid overestimation.
		totalSwapFeePct := decimal.NewFromFloat(0.6) // 0.3% × 2 hops
		netSpreadPct := spreadPct.Sub(totalSwapFeePct)
		if netSpreadPct.LessThanOrEqual(decimal.Zero) {
			return nil
		}
		estimatedAmountUSD := d.maxTradeUSD
		if estimatedAmountUSD.IsZero() || estimatedAmountUSD.LessThan(decimal.NewFromFloat(100)) {
			estimatedAmountUSD = decimal.NewFromFloat(100)
		}
		// Cap at 50% of available liquidity (trading more = massive slippage)
		liqHalf := liquidity.Div(decimal.NewFromInt(2))
		if liqHalf.IsPositive() && liqHalf.LessThan(estimatedAmountUSD) {
			estimatedAmountUSD = liqHalf
		}
		// Approximate slippage: tradeAmount / liquidity
		slippagePct := decimal.Zero
		if liquidity.IsPositive() {
			slippagePct = estimatedAmountUSD.Div(liquidity).Mul(decimal.NewFromInt(100))
		}
		netSpreadPct = netSpreadPct.Sub(slippagePct)
		if netSpreadPct.LessThanOrEqual(decimal.Zero) {
			return nil
		}
		netProfitUSD = estimatedAmountUSD.Mul(netSpreadPct).Div(decimal.NewFromInt(100)).Sub(gasUSD)
		optimalAmountUSD = estimatedAmountUSD
		actualProfitPct = netSpreadPct
	}

	// Check minimum profit
	if netProfitUSD.LessThan(d.minProfitUSD) {
		return nil
	}

	// Resolve pool addresses
	poolBuy := d.resolvePoolAddress(chain, buyDEX, token0, token1, reservesBuy)
	poolSell := d.resolvePoolAddress(chain, sellDEX, token0, token1, reservesSell)

	opp := &Opportunity{
		ID:                    uuid.New().String(),
		Key:                   key,
		Type:                  OpportunityTypeTwoLeg,
		Status:                StatusDetected,
		Chain:                 chain,
		Tokens:                []string{token0, token1},
		BaseToken:             token1, // We start and end with token1 (like createOpportunity)
		SpreadPct:             spreadPct,
		SpreadBps:             int(spreadPct.Mul(decimal.NewFromInt(100)).IntPart()),
		EstimatedProfitUSD:    netProfitUSD,
		EstimatedProfitPct:    actualProfitPct,
		OptimalAmountIn:       optimalAmountIn,
		OptimalAmountInUSD:    optimalAmountUSD,
		EstimatedGasUSD:       gasUSD,
		AvailableLiquidityUSD: liquidity,
		RiskScore:             d.calculateRiskScore(chain, spreadPct, netProfitUSD),
		Confidence:            d.calculateConfidence(spreadPct, netProfitUSD, liquidity),
		DetectedAt:            time.Now(),
		LastSeenAt:            time.Now(),
		ExpiresAt:             time.Now().Add(limits.Get().Detector.OpportunityTTL),
		ValidityWindow:        limits.Get().Detector.OpportunityTTL,
		// Path direction: token1 → token0 → token1 (matches createOpportunity and simulateTwoLegArb)
		Path: []*TradeLeg{
			{
				// Leg 0: Buy token0 on buyDEX (lower price): token1 → token0
				// Price = tokenOut/tokenIn for THIS direction = 1/buyPrice
				// (buyPrice is "token1 per token0" from pair key, we need "token0 per token1")
				Index:       0,
				DEX:         buyDEX,
				Pool:        poolBuy,
				TokenIn:     token1,
				TokenOut:    token0,
				TokenInDec:  token1Dec,
				TokenOutDec: token0Dec,
				Price:       decimal.NewFromInt(1).Div(buyPrice),
				Reserves:    reservesBuy,
				PoolFee:     uint32(fee2Bps),
			},
			{
				// Leg 1: Sell token0 on sellDEX (higher price): token0 → token1
				// Price = tokenOut/tokenIn = sellPrice (already correct: "token1 per token0")
				Index:       1,
				DEX:         sellDEX,
				Pool:        poolSell,
				TokenIn:     token0,
				TokenOut:    token1,
				TokenInDec:  token0Dec,
				TokenOutDec: token1Dec,
				Price:       sellPrice,
				Reserves:    reservesSell,
				PoolFee:     uint32(fee1Bps),
			},
		},
	}

	logger.Info("Event-driven opportunity detected",
		logger.String("chain", chain),
		logger.String("buy_dex", buyDEX),
		logger.String("sell_dex", sellDEX),
		logger.String("token0", token0),
		logger.String("token1", token1),
		logger.String("spread_pct", spreadPct.StringFixed(4)),
		logger.String("profit_usd", netProfitUSD.String()),
		logger.Bool("amm_verified", reservesBuy != nil && reservesSell != nil),
	)

	return opp
}

// resolvePoolAddress returns the pool/pair contract address for a (chain, dex, token0, token1) combination.
// If reserves are provided and contain a PoolAddress, that is returned directly.
// Otherwise falls back to the state manager's pool address index.
func (d *Detector) resolvePoolAddress(chain, dex, token0, token1 string, reserves *bcommon.Reserves) string {
	if reserves != nil && reserves.PoolAddress != "" {
		return reserves.PoolAddress
	}
	return d.state.GetPoolAddress(chain, dex, token0, token1)
}

// estimateGasCostUSD estimates gas cost in USD for a chain (used when leg details unknown)
// TON-10 Dynamic gas cost using real TON price and per-hop estimation
func (d *Detector) estimateGasCostUSD(chain string) decimal.Decimal {
	switch chain {
	case "ton":
		return d.estimateGasCostForTON(OpportunityTypeTwoLeg) // 2-hop default
	case "bsc":
		return decimal.NewFromFloat(0.5) // BSC is cheap
	case "arbitrum":
		return decimal.NewFromFloat(1.0) // Arbitrum L2
	case "avalanche":
		// Dynamic gas cost: use live gas price from state if available.
		// Fallback to $0.30 if gas price not yet populated.
		if gp, ok := d.state.GetGasPrice("avalanche"); ok && gp != nil && gp.StandardUSD.IsPositive() {
			gasUnits := d.estimateGas("avalanche", OpportunityTypeTwoLeg)
			return decimal.NewFromInt(int64(gasUnits)).Mul(gp.StandardUSD)
		}
		return decimal.RequireFromString("0.30")
	case "base":
		return decimal.NewFromFloat(0.02) // Base L2: very cheap gas + L1 data fee
	case "solana":
		return decimal.NewFromFloat(0.01) // Solana is very cheap
	case "sonic":
		// Sonic FeeM: 90% gas refund. Effective gas cost ~$0.002-0.005
		return decimal.RequireFromString("0.003")
	default:
		return decimal.NewFromFloat(1.0)
	}
}

// calculateRiskScore calculates risk score for an opportunity
// Use decimal.Decimal instead of float64 for spread parameter
func (d *Detector) calculateRiskScore(chain string, spreadPct decimal.Decimal, profitUSD decimal.Decimal) int {
	score := 50 // Base score

	// Higher spread = lower risk
	one := decimal.NewFromInt(1)
	two := decimal.NewFromInt(2)
	if spreadPct.GreaterThan(one) {
		score -= 10
	}
	if spreadPct.GreaterThan(two) {
		score -= 10
	}

	// Higher profit = lower risk
	if profitUSD.GreaterThan(decimal.NewFromInt(10)) {
		score -= 10
	}

	// Chain-specific risk
	switch chain {
	case "ton":
		score += 5 // TON is newer, slightly higher risk
	case "bsc":
		score += 0 // BSC is established
	case "arbitrum":
		score -= 5 // Arbitrum L2 is relatively safe
	}

	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}

	return score
}

// calculateConfidence calculates confidence score for an opportunity
// Use decimal.Decimal instead of float64 for spread parameter
func (d *Detector) calculateConfidence(spreadPct decimal.Decimal, profitUSD, liquidity decimal.Decimal) int {
	confidence := 70 // Base confidence

	// Higher spread = higher confidence
	halfPct := decimal.NewFromFloat(0.5)
	onePct := decimal.NewFromInt(1)
	if spreadPct.GreaterThan(halfPct) {
		confidence += 10
	}
	if spreadPct.GreaterThan(onePct) {
		confidence += 10
	}

	// Higher liquidity = higher confidence
	if liquidity.GreaterThan(decimal.NewFromInt(10000)) {
		confidence += 5
	}
	if liquidity.GreaterThan(decimal.NewFromInt(100000)) {
		confidence += 5
	}

	if confidence > 100 {
		confidence = 100
	}

	return confidence
}

//

// cleanupLoop removes expired opportunities
// A 10s interval keeps CPU usage low; opportunities have a 60s TTL.
func (d *Detector) cleanupLoop() {
	defer d.wg.Done()

	ticker := time.NewTicker(limits.Get().Detector.MainLoopInterval)
	defer ticker.Stop()

	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			d.cleanupExpired()
		}
	}
}

// cleanupExpired removes expired opportunities and logs their duration
func (d *Detector) cleanupExpired() {
	now := time.Now()
	var removed int
	var expiredOpps []*Opportunity // Collect for callback outside lock

	d.opportunitiesMu.Lock()
	for id, opp := range d.opportunities {
		if now.After(opp.ExpiresAt) || opp.Status == StatusCompleted || opp.Status == StatusFailed {
			// Calculate opportunity duration: how long it was alive (detected → expired).
			// If LastSeenAt ≈ DetectedAt (seen only once), Sub() returns ~30ns which is
			// meaningless. Use now.Sub(DetectedAt) as the true lifetime in that case.
			duration := opp.LastSeenAt.Sub(opp.DetectedAt)
			if opp.LastSeenAt.IsZero() || duration < 0 || duration < time.Millisecond {
				duration = now.Sub(opp.DetectedAt)
			}
			opp.Duration = duration
			opp.ClosedAt = now

			logger.Info("Opportunity expired",
				logger.String("id", opp.ID),
				logger.String("chain", opp.Chain),
				logger.String("type", string(opp.Type)),
				logger.String("gross_spread_pct", opp.SpreadPct.StringFixed(4)),
				logger.String("net_profit_pct", opp.EstimatedProfitPct.StringFixed(4)),
				logger.String("net_profit_usd", opp.EstimatedProfitUSD.StringFixed(4)),
				logger.String("duration", duration.String()),
				logger.Float64("duration_sec", duration.Seconds()),
				logger.String("status", string(opp.Status)),
			)

			// Collect expired opps for callback (fired outside lock to avoid deadlock)
			expiredOpps = append(expiredOpps, opp)

			delete(d.opportunities, id)
			removed++
		}
	}
	d.opportunitiesMu.Unlock()

	// Fire expiry callback outside the lock
	d.expiryCbMu.RLock()
	cb := d.expiryCallback
	d.expiryCbMu.RUnlock()

	if cb != nil {
		for _, opp := range expiredOpps {
			cb(opp)
		}
	}

	if removed > 0 {
		logger.Debug("Cleaned up expired opportunities",
			logger.Int("removed", removed),
		)
	}
}

// diagnosticLoop logs comprehensive detector diagnostics every 60 seconds
func (d *Detector) diagnosticLoop() {
	defer d.wg.Done()

	// Wait 45s for startup
	select {
	case <-d.ctx.Done():
		return
	case <-time.After(45 * time.Second):
	}

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		d.logDetectorDiagnostics()

		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// logDetectorDiagnostics logs detector state
func (d *Detector) logDetectorDiagnostics() {
	// Pairs per chain
	d.pairsMu.RLock()
	pairsPerChain := make(map[string]int)
	for chain, pairs := range d.pairs {
		pairsPerChain[chain] = len(pairs)
	}
	d.pairsMu.RUnlock()

	// Opportunities snapshot
	d.opportunitiesMu.RLock()
	totalOpps := len(d.opportunities)
	now := time.Now()
	activeOpps := 0
	expiredOpps := 0
	oppsByChain := make(map[string]int)
	oppsByType := make(map[string]int)
	for _, opp := range d.opportunities {
		if now.After(opp.ExpiresAt) {
			expiredOpps++
			continue
		}
		if opp.Status != StatusCompleted && opp.Status != StatusFailed {
			activeOpps++
			oppsByChain[opp.Chain]++
			oppsByType[string(opp.Type)]++
		}
	}
	d.opportunitiesMu.RUnlock()

	// Stats
	d.statsMu.RLock()
	stats := d.stats
	d.statsMu.RUnlock()

	// Channel buffer usage
	chanLen := len(d.opportunityChan)
	chanCap := cap(d.opportunityChan)

	logger.Info("DIAG: Detector pairs",
		logger.Any("pairs_per_chain", pairsPerChain),
	)

	logger.Info("DIAG: Detector opportunities",
		logger.Int("stored_total", totalOpps),
		logger.Int("active", activeOpps),
		logger.Int("expired_pending_cleanup", expiredOpps),
		logger.Any("active_by_chain", oppsByChain),
		logger.Any("active_by_type", oppsByType),
		logger.Int("channel_buffered", chanLen),
		logger.Int("channel_capacity", chanCap),
	)

	logger.Info("DIAG: Detector stats",
		logger.Uint64("total_detected", stats.TotalDetected),
		logger.Uint64("total_analyzed", stats.TotalAnalyzed),
		logger.Uint64("total_approved", stats.TotalApproved),
		logger.Uint64("total_rejected", stats.TotalRejected),
		logger.Int("min_spread_bps", d.minSpreadBps),
		logger.String("min_profit_usd", d.minProfitUSD.String()),
	)
}

// AddPair adds a token pair to monitor
func (d *Detector) AddPair(chain string, pair *TokenPair) {
	d.pairsMu.Lock()
	defer d.pairsMu.Unlock()

	d.pairs[chain] = append(d.pairs[chain], pair)

	logger.Debug("Added token pair",
		logger.String("chain", chain),
		logger.String("token0", pair.Token0),
		logger.String("token1", pair.Token1),
	)
}

// ReplacePairs replaces ALL pairs for a chain with the given list (deduplicated).
// Used to feed complete cross-DEX pairs from PairMatcher, replacing partial scanner data.
func (d *Detector) ReplacePairs(chain string, pairs []*TokenPair) int {
	d.pairsMu.Lock()
	defer d.pairsMu.Unlock()

	// Deduplicate by canonical pair key (lower_token + "_" + higher_token)
	seen := make(map[string]struct{}, len(pairs))
	var unique []*TokenPair
	for _, p := range pairs {
		t0, t1 := strings.ToLower(p.Token0), strings.ToLower(p.Token1)
		if t0 > t1 {
			t0, t1 = t1, t0
		}
		key := t0 + "_" + t1
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, p)
	}

	d.pairs[chain] = unique
	logger.Info("Detector pairs replaced",
		logger.String("chain", chain),
		logger.Int("total_pairs", len(unique)),
		logger.Int("deduplicated", len(pairs)-len(unique)),
	)
	return len(unique)
}

// RemovePair removes a token pair
func (d *Detector) RemovePair(chain, token0, token1 string) {
	d.pairsMu.Lock()
	defer d.pairsMu.Unlock()

	pairs := d.pairs[chain]
	for i, p := range pairs {
		if p.Token0 == token0 && p.Token1 == token1 {
			d.pairs[chain] = append(pairs[:i], pairs[i+1:]...)
			break
		}
	}
}

// RemovePairsByToken removes all pairs containing the given token address.
// Called when a token is identified as a honeypot.
func (d *Detector) RemovePairsByToken(chain, token string) int {
	d.pairsMu.Lock()
	defer d.pairsMu.Unlock()

	tokenLower := strings.ToLower(token)
	pairs := d.pairs[chain]
	var kept []*TokenPair
	var removed int

	for _, p := range pairs {
		if strings.EqualFold(p.Token0, tokenLower) || strings.EqualFold(p.Token1, tokenLower) {
			removed++
		} else {
			kept = append(kept, p)
		}
	}

	if removed > 0 {
		d.pairs[chain] = kept
	}
	return removed
}

// getTokenDecimalsCached tries the state cache first, then falls back to the hardcoded list.
func (d *Detector) getTokenDecimalsCached(chain, token string) int32 {
	if dec, ok := d.state.GetTokenDecimals(chain, token); ok {
		return int32(dec)
	}
	return getTokenDecimals(chain, token)
}

// getTokenDecimals returns the number of decimals for a token based on chain and known addresses.
// For TON and Solana tokens default is 9, for EVM tokens it checks known stablecoin/WBTC addresses
// and defaults to 18 for other EVM tokens.
func getTokenDecimals(chain, token string) int32 {
	if chain == "ton" {
		return 9
	}
	if chain == "solana" {
		return 9
	}

	// Known EVM token addresses with non-18 decimals (6 decimals: USDC, USDT; 8 decimals: WBTC)
	// Addresses are checked case-insensitively to handle mixed-case checksummed addresses
	sixDecimalAddresses := []string{
		// Arbitrum
		"0xaf88d065e77c8cC2239327C5EDb3A432268e5831", // USDC (native)
		"0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8", // USDC.e (bridged)
		"0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9", // USDT
		// Ethereum
		"0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48", // USDC
		"0xdAC17F958D2ee523a2206206994597C13D831ec7", // USDT
		// BSC
		"0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d", // USDC
		"0x55d398326f99059fF775485246999027B3197955", // USDT
		// Polygon
		"0x3c499c542cEF5E3811e1192ce70d8cC03d5c3359", // USDC (native)
		"0x2791Bca1f2de4661ED88A30C99A7a9449Aa84174", // USDC.e (bridged)
		"0xc2132D05D31c914a87C6611C10748AEb04B58e8F", // USDT
		// Avalanche
		"0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E", // USDC
		"0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7", // USDT
		// Base
		"0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913", // USDC
		// Optimism
		"0x0b2C639c533813f4Aa9D7837CAf62653d097Ff85", // USDC (native)
		"0x7F5c764cBc14f9669B88837ca1490cCa17c31607", // USDC.e (bridged)
		"0x94b008aA00579c1307B0EF2c499aD98a8ce58e58", // USDT
	}

	eightDecimalAddresses := []string{
		"0x2f2a2543B76A4166549F7aaB2e75Bef0aeFc5B0f", // WBTC Arbitrum
		"0x1BFD67037B42Cf73acF2047067bd4F2C47D9BfD6", // WBTC Polygon
		"0x2260FAC5E5542a773Aa44fBCfeDf7C193bc2C599", // WBTC Ethereum
		"0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c", // BTCB BSC
		"0x68f180fcCe6836688e9084f035309E29Bf0A2095", // WBTC Optimism
	}

	for _, addr := range sixDecimalAddresses {
		if strings.EqualFold(token, addr) {
			return 6
		}
	}

	for _, addr := range eightDecimalAddresses {
		if strings.EqualFold(token, addr) {
			return 8
		}
	}

	// Default for EVM tokens
	return 18
}

// getLiquidityForPair gets EFFECTIVE liquidity in USD for a token pair from state.
// Returns MIN(side0USD, side1USD) × 2 — the bottleneck side determines real trading capacity.
// For balanced pools ($500K/$500K) this equals the sum ($1M).
// For imbalanced pools ($1974/$5) this returns $10, NOT $1979 — reflecting reality.
func (d *Detector) getLiquidityForPair(chain, dex, token0, token1 string) decimal.Decimal {
	// Try to get reserves from state
	reserves := d.state.GetReservesByTokens(chain, dex, token0, token1)
	if reserves == nil {
		return decimal.Zero
	}

	// Get USD prices for each token separately
	price0 := d.getTokenPriceUSD(chain, token0)
	price1 := d.getTokenPriceUSD(chain, token1)

	// Fallback: for TON chain, assume native TON = $5 if no price available
	if chain == "ton" {
		if price0.IsZero() && price1.IsZero() {
			price0 = decimal.NewFromFloat(5.0)
		}
	}

	// If neither token has a price, we cannot calculate liquidity
	if price0.IsZero() && price1.IsZero() {
		return decimal.Zero
	}

	// Use actual token decimals from state cache first, then fallback to hardcoded
	decimals0 := d.getTokenDecimalsCached(chain, token0)
	decimals1 := d.getTokenDecimalsCached(chain, token1)

	// For LB pools: use ActiveBinReserve (sum of ±5 bins around active) instead of
	// total reserves. Total reserves include all bins (most distant/empty), which
	// drastically overstates tradeable liquidity.
	r0 := reserves.Reserve0
	r1 := reserves.Reserve1
	if reserves.ActiveBinReserve0 != nil && reserves.ActiveBinReserve1 != nil {
		r0 = reserves.ActiveBinReserve0
		r1 = reserves.ActiveBinReserve1
	}

	reserve0Dec := decimal.NewFromBigInt(r0, -decimals0)
	reserve1Dec := decimal.NewFromBigInt(r1, -decimals1)

	// Calculate USD values for each side independently
	var result decimal.Decimal
	if !price0.IsZero() && !price1.IsZero() {
		// Both prices available — use MIN(side0, side1) × 2
		// This reflects EFFECTIVE liquidity (bottleneck = smaller side)
		reserve0USD := reserve0Dec.Mul(price0)
		reserve1USD := reserve1Dec.Mul(price1)

		minSide := reserve0USD
		if reserve1USD.LessThan(minSide) {
			minSide = reserve1USD
		}
		result = minSide.Mul(decimal.NewFromInt(2))
	} else if !price0.IsZero() {
		// Only one price available — return just that side (no doubling).
		result = reserve0Dec.Mul(price0)
	} else {
		result = reserve1Dec.Mul(price1)
	}

	// Diagnostic logging for suspiciously low liquidity (only > $1 to avoid spam from empty pools)
	if result.IsPositive() && result.GreaterThan(decimal.NewFromInt(1)) && result.LessThan(decimal.NewFromInt(10)) {
		isLB := reserves.ActiveBinReserve0 != nil
		logger.Debug("LOW_LIQUIDITY_DEBUG",
			logger.String("chain", chain),
			logger.String("dex", dex),
			logger.String("token0", token0),
			logger.String("token1", token1),
			logger.String("effective_r0", reserve0Dec.String()),
			logger.String("effective_r1", reserve1Dec.String()),
			logger.String("liquidity_usd", result.String()),
			logger.Bool("is_lb_bins", isLB),
		)
	}

	return result
}

// getTokenPriceUSD is now defined near createOpportunity (line ~1167).
// Old duplicate removed.

// GetOpportunity returns an opportunity by ID (searches through all opportunities)
func (d *Detector) GetOpportunity(id string) (*Opportunity, bool) {
	d.opportunitiesMu.RLock()
	defer d.opportunitiesMu.RUnlock()

	// First try direct key lookup (if id is actually a key)
	if opp, ok := d.opportunities[id]; ok {
		return opp, ok
	}

	// Otherwise search by ID
	for _, opp := range d.opportunities {
		if opp.ID == id {
			return opp, true
		}
	}
	return nil, false
}

// GetOpportunities returns all ACTIVE opportunities (not expired, not completed/failed)
func (d *Detector) GetOpportunities() []*Opportunity {
	d.opportunitiesMu.RLock()
	defer d.opportunitiesMu.RUnlock()

	now := time.Now()
	result := make([]*Opportunity, 0, len(d.opportunities))

	// Debug counters
	totalCount := len(d.opportunities)
	expiredCount := 0
	completedCount := 0
	byChain := make(map[string]int)
	byType := make(map[string]int)

	for _, opp := range d.opportunities {
		// CRITICAL: Filter out expired opportunities - showing stale opps = money loss!
		if now.After(opp.ExpiresAt) {
			expiredCount++
			continue
		}
		// Filter out completed/failed opportunities
		if opp.Status == StatusCompleted || opp.Status == StatusFailed {
			completedCount++
			continue
		}
		// Update live duration for active opportunities
		opp.Duration = opp.LastSeenAt.Sub(opp.DetectedAt)
		result = append(result, opp)
		byChain[opp.Chain]++
		byType[string(opp.Type)]++
	}

	// Log debug info for API calls
	if totalCount > 0 {
		logger.Debug("GetOpportunities called",
			logger.Int("total_stored", totalCount),
			logger.Int("expired", expiredCount),
			logger.Int("completed", completedCount),
			logger.Int("returned", len(result)),
			logger.Any("by_chain", byChain),
			logger.Any("by_type", byType),
		)
	}

	// Sort by profit descending
	sort.Slice(result, func(i, j int) bool {
		return result[i].EstimatedProfitUSD.GreaterThan(result[j].EstimatedProfitUSD)
	})

	return result
}

// UpdateOpportunityStatus updates opportunity status
func (d *Detector) UpdateOpportunityStatus(id string, status OpportunityStatus) {
	d.opportunitiesMu.Lock()
	defer d.opportunitiesMu.Unlock()

	// First try direct key lookup
	if opp, ok := d.opportunities[id]; ok {
		opp.Status = status
		return
	}

	// Otherwise search by ID
	for _, opp := range d.opportunities {
		if opp.ID == id {
			opp.Status = status
			return
		}
	}
}

// OpportunityChan returns the opportunity channel
func (d *Detector) OpportunityChan() <-chan *Opportunity {
	return d.opportunityChan
}

// GetStats returns detector statistics
func (d *Detector) GetStats() DetectorStats {
	d.statsMu.RLock()
	defer d.statsMu.RUnlock()
	return d.stats
}

// SetStorage sets the opportunity storage
func (d *Detector) SetStorage(storage OpportunityStorage) {
	d.storage = storage
}

// SetSecurityChecker sets the security checker for honeypot detection
// This enables filtering of honeypot tokens in opportunities
func (d *Detector) SetSecurityChecker(security interfaces.SecurityChecker) {
	d.security = security
	logger.Info("Security checker set for detector - honeypot filtering enabled")
}

// SetBrainEvaluator sets the brain evaluator callback for opportunity validation
// The callback receives an opportunity and returns (shouldExecute, reason)
func (d *Detector) SetBrainEvaluator(evaluator func(opp *Opportunity) (bool, string)) {
	d.brainEvalMu.Lock()
	defer d.brainEvalMu.Unlock()
	d.brainEvaluator = evaluator
	logger.Info("Brain evaluator connected to detector")
}

// InjectOnchainOpportunity receives an opportunity found by the onchain graph engine
// and processes it through the detector pipeline (store, emit, ML training).
// This bridges onchain and offchain into a unified system.
func (d *Detector) InjectOnchainOpportunity(opp *Opportunity) {
	if opp == nil {
		return
	}

	// Safety check: reject opportunities with honeypot/blacklisted tokens.
	// Graph scanner has its own blacklist filter, but tokens can be added to the
	// blacklist between graph build and opportunity injection.
	for _, leg := range opp.Path {
		if leg.TokenIn != "" && !d.isTokenSafeForTrading(opp.Chain, leg.TokenIn) {
			return
		}
		if leg.TokenOut != "" && !d.isTokenSafeForTrading(opp.Chain, leg.TokenOut) {
			return
		}
	}

	// Store by Key for deduplication
	d.opportunitiesMu.Lock()
	_, wasExisting := d.opportunities[opp.Key]
	d.opportunities[opp.Key] = opp
	d.opportunitiesMu.Unlock()

	if !wasExisting {
		metrics.Get().OpportunitiesDetected.WithLabelValues(opp.Chain, string(opp.Type)).Inc()
	}

	// Forward to execution callback (brain eval, ML training, execution loop)
	d.executionCbMu.RLock()
	execCb := d.executionCallback
	d.executionCbMu.RUnlock()
	if execCb != nil {
		execCb(opp)
	}

	// Send to channel for WebSocket/UI subscribers
	if d.running.Load() {
		select {
		case d.opportunityChan <- opp:
		default:
		}
	}
}

// SetExpiryCallback sets a callback that fires when an opportunity expires or is cleaned up.
// Used by the ML system to learn from expired opportunities.
func (d *Detector) SetExpiryCallback(cb func(opp *Opportunity)) {
	d.expiryCbMu.Lock()
	defer d.expiryCbMu.Unlock()
	d.expiryCallback = cb
	logger.Info("Expiry callback connected to detector")
}

// SetExecutionCallback registers a callback that receives every opportunity
// that passes brain evaluation. Called synchronously -- callback MUST be fast (non-blocking).
func (d *Detector) SetExecutionCallback(cb func(opp *Opportunity)) {
	d.executionCbMu.Lock()
	defer d.executionCbMu.Unlock()
	d.executionCallback = cb
	logger.Info("Execution callback connected to detector")
}

// SetTokenBlacklistChecker sets an additional blacklist callback (e.g. onchain permanent blacklist).
// Returns true if token should be BLOCKED.
func (d *Detector) SetTokenBlacklistChecker(fn func(chain, token string) bool) {
	d.tokenBlacklistFnMu.Lock()
	d.tokenBlacklistFn = fn
	d.tokenBlacklistFnMu.Unlock()
	logger.Info("Token blacklist checker connected to detector")
}

// EvaluateWithBrain evaluates an opportunity using the connected brain
func (d *Detector) EvaluateWithBrain(opp *Opportunity) (bool, string) {
	// Brain disabled: let all opportunities pass through directly.
	// Onchain executor has its own profitability checks (quick check, eth_call preflight).
	return true, "brain disabled, passing through"
}

// UpdateSettings updates detector settings from user/client configuration.
// Zero-value guard — if a value is zero, keep the existing (config default).
func (d *Detector) UpdateSettings(minSpreadPct, minProfitUSD, maxSlippagePct, minLiquidityUSD decimal.Decimal) {
	d.pairsMu.Lock()
	defer d.pairsMu.Unlock()

	// Guard: do not overwrite with zero values.
	if maxSlippagePct.IsZero() {
		maxSlippagePct = d.maxSlippagePct
	}
	if minProfitUSD.IsZero() {
		minProfitUSD = d.minProfitUSD
	}
	if minLiquidityUSD.IsZero() {
		minLiquidityUSD = d.minLiquidityUSD
	}

	// Convert minSpreadPct (%) to basis points (bps)
	if !minSpreadPct.IsZero() {
		d.minSpreadBps = int(minSpreadPct.Mul(decimal.NewFromInt(100)).IntPart())
	}
	d.minProfitUSD = minProfitUSD
	d.maxSlippagePct = maxSlippagePct
	d.minLiquidityUSD = minLiquidityUSD

	logger.Info("Detector settings updated from client",
		logger.Int("min_spread_bps", d.minSpreadBps),
		logger.String("min_profit_usd", d.minProfitUSD.String()),
		logger.String("max_slippage_pct", d.maxSlippagePct.String()),
		logger.String("min_liquidity_usd", d.minLiquidityUSD.String()),
	)
}

// UpdateRiskSettings updates risk-related settings (max trade amount)
func (d *Detector) UpdateRiskSettings(maxTradeUSD decimal.Decimal) {
	d.pairsMu.Lock()
	defer d.pairsMu.Unlock()

	if maxTradeUSD.GreaterThan(decimal.Zero) {
		d.maxTradeUSD = maxTradeUSD
		logger.Info("Detector risk settings updated",
			logger.String("max_trade_usd", d.maxTradeUSD.String()),
		)
	}
}

// SetMinSpreadBps sets minimum spread in basis points directly (avoids float truncation)
func (d *Detector) SetMinSpreadBps(bps int) {
	d.pairsMu.Lock()
	defer d.pairsMu.Unlock()
	d.minSpreadBps = bps
	logger.Info("Detector minSpreadBps set directly", logger.Int("min_spread_bps", bps))
}

// GetSettings returns current detector settings
func (d *Detector) GetSettings() (minSpreadBps int, minProfitUSD, maxSlippagePct, minLiquidityUSD decimal.Decimal) {
	d.pairsMu.RLock()
	defer d.pairsMu.RUnlock()
	return d.minSpreadBps, d.minProfitUSD, d.maxSlippagePct, d.minLiquidityUSD
}

// GetPairsCount returns total number of registered pairs across all chains.
func (d *Detector) GetPairsCount() int {
	d.pairsMu.RLock()
	defer d.pairsMu.RUnlock()
	total := 0
	for _, pairs := range d.pairs {
		total += len(pairs)
	}
	return total
}

// GetPairsCountByChain returns registered pair count for a specific chain.
func (d *Detector) GetPairsCountByChain(chain string) int {
	d.pairsMu.RLock()
	defer d.pairsMu.RUnlock()
	return len(d.pairs[chain])
}

// GetOpportunityHistory returns historical opportunities from storage
func (d *Detector) GetOpportunityHistory(ctx context.Context, chain, oppType string, minProfit decimal.Decimal, offset, limit int) ([]*interfaces.Opportunity, int64, error) {
	if d.storage == nil {
		return nil, 0, fmt.Errorf("storage not configured")
	}

	return d.storage.GetOpportunityHistory(ctx, chain, oppType, minProfit, offset, limit)
}

// GetInterfaceOpportunities returns opportunities as interface types for API
func (d *Detector) GetInterfaceOpportunities() []*interfaces.Opportunity {
	opps := d.GetOpportunities()
	result := make([]*interfaces.Opportunity, len(opps))
	for i, opp := range opps {
		result[i] = d.convertToInterface(opp)
	}
	return result
}

// GetInterfaceOpportunity returns a single opportunity as interface type
func (d *Detector) GetInterfaceOpportunity(id string) (*interfaces.Opportunity, bool) {
	opp, ok := d.GetOpportunity(id)
	if !ok {
		return nil, false
	}
	return d.convertToInterface(opp), true
}

// convertToInterface converts detector Opportunity to interfaces.Opportunity
func (d *Detector) convertToInterface(opp *Opportunity) *interfaces.Opportunity {
	if opp == nil {
		return nil
	}

	iOpp := &interfaces.Opportunity{
		ID:                    opp.ID,
		Type:                  string(opp.Type),
		Status:                string(opp.Status),
		Chain:                 opp.Chain,
		Tokens:                opp.Tokens,
		BaseToken:             opp.BaseToken,
		SpreadPct:             opp.SpreadPct,
		SpreadBps:             opp.SpreadBps,
		EstimatedProfitUSD:    opp.EstimatedProfitUSD,
		EstimatedProfitPct:    opp.EstimatedProfitPct,
		OptimalAmountIn:       opp.OptimalAmountIn,
		OptimalAmountInUSD:    opp.OptimalAmountInUSD,
		EstimatedGasUSD:       opp.EstimatedGasUSD,
		EstimatedGas:          opp.EstimatedGas,
		AvailableLiquidityUSD: opp.AvailableLiquidityUSD,
		LiquidityImpact:       opp.LiquidityImpact,
		DetectedAt:            opp.DetectedAt,
		LastSeenAt:            opp.LastSeenAt,
		ExpiresAt:             opp.ExpiresAt,
		ValidityWindow:        opp.ValidityWindow,
		Duration:              opp.Duration,
		DurationSec:           opp.Duration.Seconds(),
		GasPrice:              opp.GasPrice,
	}

	// Convert trade legs
	if len(opp.Path) > 0 {
		iOpp.Path = make([]*interfaces.TradeLeg, len(opp.Path))
		for i, leg := range opp.Path {
			if leg != nil {
				iOpp.Path[i] = &interfaces.TradeLeg{
					Index:       leg.Index,
					DEX:         leg.DEX,
					Pool:        leg.Pool,
					TokenIn:     leg.TokenIn,
					TokenOut:    leg.TokenOut,
					TokenInDec:  leg.TokenInDec,
					TokenOutDec: leg.TokenOutDec,
					Price:       leg.Price,
					PoolFee:     leg.PoolFee,
				}
			}
		}
	}

	return iOpp
}
