package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

//  BSC ON-CHAIN EXECUTOR — Block-by-block arbitrage on BSC (BNB Smart Chain)
//
//  Architecture follows AvalancheOnchainExecutor pattern:
//    1. Subscribe to newHeads (3s blocks)
//    2. Scan reserves via contract eth_call (scanReserves)
//    3. Find profitable routes via BSCGraph
//    4. Execute via BSCFlashArb contract
//
//  BSC-specific differences from Avalanche:
//    - Block time: 3s (not 2s)
//    - Gas: 1-5 gwei typical, max 10 gwei
//    - Native token: BNB (WBNB for gas cost calc)
//    - Flash providers: 6 (PCS V3, DODO, BiSwap, PCS V2, Thena, AAVE)
//    - Full mempool scanner integration (BSC has public mempool)
//    - No MEV Zone (BSC has bloXroute instead)
//    - ArbParams includes flashPool address (unlike Avalanche)
//
//  All log messages prefixed with [BSC] for easy filtering.

// routeFailState tracks per-route failure history with exponential backoff .
// Persisted to data/bsc_route_fails.json across restarts.
type routeFailState struct {
	TotalFails  int       // total failures across all cooldown cycles
	LastFailAt  time.Time // when the last failure occurred
	CooldownEnd uint64    // block number when cooldown expires
	Blacklisted bool      // true = tokens permanently blacklisted (5+ fails)
}

// routeFailStateJSON is the JSON-serializable version of routeFailState.
type routeFailStateJSON struct {
	TotalFails  int    `json:"total_fails"`
	LastFailAt  string `json:"last_fail_at"`           // RFC3339
	CooldownEnd uint64 `json:"cooldown_end,omitempty"` // block
	Blacklisted bool   `json:"blacklisted,omitempty"`
}

// routeFailCooldownBlocks returns exponential cooldown in blocks based on fail count.
// BSC block time ~0.45s. NO permanent blacklist — market conditions change,
// and eth_call is free, so routes should always get retried after cooldown.
// Progression: 10 → 50 → 200 → 500 → 1000 (cap ~7.5 min).
func routeFailCooldownBlocks(totalFails int) uint64 {
	switch {
	case totalFails <= 1:
		return 10 // ~4.5s
	case totalFails == 2:
		return 50 // ~22s
	case totalFails == 3:
		return 200 // ~1.5 min
	case totalFails <= 6:
		return 500 // ~3.75 min
	default:
		return 1000 // ~7.5 min cap
	}
}

// isBaseTokenOnlyRoute returns true if all tokens in the route are named base tokens
// (no hex addresses like "0x1bdd3Cf7"). Base-token routes should not get aggressive
// cooldowns because their failures are due to normal market efficiency, not honeypots.
func isBaseTokenOnlyRoute(route string) bool {
	segments := strings.Split(route, "->")
	if len(segments) < 2 {
		return false
	}
	for _, seg := range segments {
		if strings.HasPrefix(seg, "0x") {
			return false
		}
	}
	return true
}

const bscRouteFailsPath = "data/bsc_route_fails.json"

// BSCOnchainExecutor handles block-by-block on-chain arbitrage on BSC.
type BSCOnchainExecutor struct {
	executor  *Executor
	evmClient *evm.EVMClient

	contractAddr common.Address
	contractABI  abi.ABI

	pools         []OnchainPoolInfo
	poolsMu       sync.RWMutex
	poolAddrToIdx map[common.Address]int // O(1) lookup for handleSyncEvent

	reserves         []OnchainReserveData
	reserveAddrToIdx map[common.Address]int // pool addr → index in reserves[] (for handleSyncEvent)
	reservesMu       sync.RWMutex
	lastBlock        atomic.Uint64

	// Graph stored via atomic.Pointer for concurrent-safe reads
	graph atomic.Pointer[BSCGraph]

	// mempoolGraph: full (unfiltered) graph for mempool backruns.
	// The main graph is filtered by liquidity ($100+ USD) → only 755 route pools.
	// The mempool graph keeps ALL pools → 9000+ route pools.
	// This enables backruns through pools that are too small for per-block scanning
	// but are still viable when a victim's swap creates a price discrepancy.
	mempoolGraph atomic.Pointer[BSCGraph]

	// Pool syncer
	poolSyncer *BSCPoolSyncer

	// Flash loan manager
	flashManager *BSCFlashLoanManager

	// Price oracle
	priceOracle *BSCPriceOracle

	// Mempool scanner (optional, set after creation)
	mempoolScanner interface {
		Start(ctx context.Context)
		GetStats() map[string]uint64
		RebuildPairIndex()
	}

	// Wallet for signing transactions
	wallet  *evm.Wallet
	chainID *big.Int

	// Config
	config        *config.Config
	minProfitUSD  decimal.Decimal
	maxGasPrice   *big.Int
	simulateFirst bool
	flashloanOnly bool

	// Cached last-known BNB price to avoid hardcoded $600 fallback
	lastKnownBNBPrice atomic.Value // decimal.Decimal

	// Honeypot blacklist (TTL-based)
	blacklist   map[common.Address]time.Time
	blacklistMu sync.RWMutex

	// Permanent blacklist
	permBlacklist   map[common.Address]struct{}
	permBlacklistMu sync.RWMutex

	// Pending token tax buffer: stores tax data that arrived before graph was built.
	// Applied to graph once it's created, then cleared.
	pendingTaxes   map[common.Address]*BSCTokenTaxInfo
	pendingTaxesMu sync.Mutex

	// Temp blacklist (loaded from file)
	tempBlacklist   map[common.Address]time.Time
	tempBlacklistMu sync.RWMutex

	// Known-good tokens: NEVER blacklistable (base + tier1 + tier2 from JSON config).
	// Initialized once in NewBSCOnchainExecutor, read-only after that (no mutex needed).
	knownGoodTokens map[common.Address]struct{}

	// Pool deactivations
	poolDeactivations   map[common.Address]time.Time
	poolDeactivationsMu sync.RWMutex

	// Incremental reserves map: reuse across blocks, update only changed pools.
	// Eliminates 44K make+copy+map-insert per block.
	cachedReservesMap   map[uint64]*OnchainReserveData
	cachedReservesMapMu sync.RWMutex

	// Dead pool tracking: consecutive zero-reserve blocks
	deadPoolConsecutive   map[uint64]int
	deadPoolConsecutiveMu sync.RWMutex
	deadPoolSkipUntil     map[uint64]time.Time
	deadPoolSkipUntilMu   sync.RWMutex

	// Pool exec failure tracking: pool index → failure count
	poolExecFails   map[uint64]*poolFailState
	poolExecFailsMu sync.RWMutex

	// Adaptive route failure tracking with exponential backoff.
	// Replaces old failedRoutes map[string]uint64 and execCheckFails map[string]int.
	// Tracks total failures across cooldown resets, enables progressive blacklisting.
	routeFails         map[string]*routeFailState
	routeFailsMu       sync.RWMutex
	lastRouteFailsSave atomic.Int64 // unix nanos of last disk save (P2-23 debounce)

	// De-duplicate rapid eth_call attempts for the same route (prevents 5 failures in 2s)
	lastExecAttempt      sync.Map // route string → time.Time
	lastExecAttemptCount atomic.Int64

	// Gas limit cache: route signature → gas limit
	gasLimitCache   map[string]gasLimitCacheEntry
	gasLimitCacheMu sync.RWMutex

	// Local nonce tracking (initialized from RPC on first use)
	localNonceMu       sync.Mutex
	localNonceValue    uint64
	localNonceValid    bool
	localNonceLastSync time.Time // throttle resync to max once per 6s

	// Execution mutex — serializes nonce→sign→send→increment
	// across blockScan, eventScan, mempool, and detector goroutines.
	executeMu sync.Mutex

	// Cached gas price from last block (for event-scan).
	// Using maxGasPrice here would filter out real opportunities.
	lastGasPrice atomic.Value // *big.Int

	// Pending TX guard (ported from Avalanche).
	// Prevents sending multiple TXs simultaneously.
	pendingTxMu     sync.Mutex
	pendingTxActive bool
	pendingTxHash   common.Hash
	pendingTxNonce  uint64
	pendingTxBlock  uint64
	pendingTxTime   time.Time

	// (failedRouteCooldownBlocks and failedRouteSimRevertCooldown replaced
	// by adaptive exponential backoff in routeFails map)

	// Previous reserves for delta-based route invalidation
	prevReserves   map[uint64]reserveFingerprint
	prevReservesMu sync.Mutex

	// Cached poolMap: avoids rebuilding 47K-entry map every block (~2ms → 0ms).
	// Rebuilt only when pools slice changes (SetPools / loadPoolsFromFiltered).
	cachedPoolMap   map[uint64]*OnchainPoolInfo
	cachedPoolMapMu sync.RWMutex
	poolsVersion    atomic.Uint64 // bumped when boe.pools changes
	poolMapVersion  uint64        // version when cachedPoolMap was last built

	// DexScreener fallback prices for tokens without on-chain derived prices
	dexScreenerPrices   map[common.Address]decimal.Decimal
	dexScreenerPricesMu sync.RWMutex

	// Token safety checker — returns (isUnsafe, reason)
	tokenSafetyChecker func(chain, token string) (bool, string)

	// Callback: forward found opportunities to detector pipeline for frontend visibility.
	onOppsFound   func(opps []*BSCOpportunity, pools map[uint64]*OnchainPoolInfo, blockNum uint64)
	onOppsFoundMu sync.RWMutex

	// Callback: forward reserves+pools to state manager for frontend pool/price data.
	onReservesScanned   func(reserves []OnchainReserveData, pools map[uint64]*OnchainPoolInfo)
	onReservesScannedMu sync.RWMutex
	lastReservesPush    atomic.Value // time.Time — throttle reserves push to max once per 10s
	lastOppsPush        atomic.Value // time.Time — throttle opps push to max once per 3s

	// If true, Start() skips internal SyncPools (pools already synced externally by app.go)
	externalSyncDone atomic.Bool

	// When true, reserves are read via Multicall3 directly (no contract scanReserves).
	// Set when loadPoolsFromContract returns 0 pools and we fall back to filteredPools.
	useDirectRPC bool

	// Fast-track pool counter: triggers async graph rebuild every N new pools
	fastTrackCount atomic.Uint64

	// EVENT-SCAN: dirty pools from Sync events for between-block evaluation
	dirtyPools   map[uint64]struct{}
	dirtyPoolsMu sync.Mutex

	// Forced rescan: every N blocks, inject all WBNB-containing pools as dirty
	// to guarantee base-token routes are re-evaluated even when no Sync events arrive.
	lastForcedRescanBlock atomic.Uint64

	// Debug log file
	debugFile *os.File

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Circuit breaker for BSC executor.
	// Pauses execution after N consecutive on-chain reverts to prevent gas drain.
	cbMu               sync.Mutex
	cbConsecutiveFails int
	cbPauseUntil       time.Time

	// Stats
	totalScans           atomic.Uint64
	totalOpps            atomic.Uint64
	totalExecs           atomic.Uint64
	totalReverts         atomic.Uint64
	totalPreflightReject atomic.Uint64
	totalPreflightPass   atomic.Uint64
	totalProfit          atomic.Int64 // USD cents

	// Detector pipeline stats
	totalDetectorReceived atomic.Uint64
	totalDetectorSimFail  atomic.Uint64
	totalDetectorExecuted atomic.Uint64

	// Event-scan stats
	eventScanCount      atomic.Int64
	eventScanTotalDirty atomic.Int64

	// Monitor: event ring buffer + cycle timing
	monitorEvents      monitorEventBuffer
	lastCycleTiming    atomic.Pointer[MonitorCycleTiming]
	lastScanDurationMs atomic.Int64

	// On-chain evaluation broadcast channel (for WS "onchain_eval" events)
	onchainEvalCh chan OnchainEvalEvent
}

// NewBSCOnchainExecutor creates and initializes the BSC on-chain executor.
func NewBSCOnchainExecutor(
	exec *Executor,
	contractAddrHex string,
	cfg *config.Config,
) (*BSCOnchainExecutor, error) {
	if contractAddrHex == "" {
		return nil, fmt.Errorf("BSC contract address is empty")
	}

	// Get BSC EVM client
	evmClient, ok := exec.evmClients["bsc"]
	if !ok {
		return nil, fmt.Errorf("BSC EVM client not found")
	}

	contractAddr := common.HexToAddress(contractAddrHex)

	// Parse BSCFlashArbDirect ABI (no pool registry — addresses in calldata)
	contractABI, err := abi.JSON(strings.NewReader(BSCFlashArbDirectABI))
	if err != nil {
		return nil, fmt.Errorf("parse BSCFlashArbDirect ABI: %w", err)
	}

	// Get wallet
	wallet := evmClient.GetWallet()
	chainID := big.NewInt(cfg.Chains.BSC.ChainID)

	// BSC executor config
	bscExec := cfg.Chains.BSC.Executor
	minProfitUSD := decimal.NewFromFloat(bscExec.MinProfitUSD)
	if minProfitUSD.GreaterThan(decimal.NewFromFloat(0.05)) || minProfitUSD.IsZero() {
		minProfitUSD = decimal.NewFromFloat(0.05) // BSC gas ~$0.03, allow small profits
	}
	maxGasGwei := bscExec.MaxGasGwei
	if maxGasGwei == 0 {
		maxGasGwei = 5.0 // BSC Fermi: base ~0.05 gwei, 5 gwei cap
	}
	maxGasPrice := new(big.Int).SetUint64(uint64(maxGasGwei * 1e9))

	ctx, cancel := context.WithCancel(context.Background())

	// Create components
	priceOracle := NewBSCPriceOracle()
	flashManager := NewBSCFlashLoanManager()

	boe := &BSCOnchainExecutor{
		executor:     exec,
		evmClient:    evmClient,
		contractAddr: contractAddr,
		contractABI:  contractABI,
		wallet:       wallet,
		chainID:      chainID,
		config:       cfg,

		priceOracle:  priceOracle,
		flashManager: flashManager,

		minProfitUSD:  minProfitUSD,
		maxGasPrice:   maxGasPrice,
		simulateFirst: bscExec.SimulationBeforeSend,
		flashloanOnly: bscExec.FlashloanOnly,

		blacklist:     make(map[common.Address]time.Time),
		permBlacklist: make(map[common.Address]struct{}),
		tempBlacklist: make(map[common.Address]time.Time),

		poolDeactivations:   make(map[common.Address]time.Time),
		deadPoolConsecutive: make(map[uint64]int),
		deadPoolSkipUntil:   make(map[uint64]time.Time),
		poolExecFails:       make(map[uint64]*poolFailState),
		routeFails:          make(map[string]*routeFailState),
		gasLimitCache:       make(map[string]gasLimitCacheEntry),
		dirtyPools:          make(map[uint64]struct{}),
		onchainEvalCh:       make(chan OnchainEvalEvent, 100),

		ctx:    ctx,
		cancel: cancel,
	}
	boe.lastReservesPush.Store(time.Time{}) // zero time — first push fires immediately
	boe.lastOppsPush.Store(time.Time{})

	// Build knownGoodTokens: base tokens + tier1 + tier2 from JSON config.
	// These tokens are NEVER blacklistable (prevents false positive blacklisting of AAVE, FLOKI, etc.).
	knownGood := make(map[common.Address]struct{}, 64)
	for _, bt := range bscBaseTokens() {
		knownGood[bt] = struct{}{}
	}
	if loaded := loadBSCV3Tokens("configs/bsc_v3_tokens.json"); loaded != nil {
		for _, t := range loaded.tier1 {
			knownGood[t] = struct{}{}
		}
		for _, t := range loaded.tier2 {
			knownGood[t] = struct{}{}
		}
	}
	boe.knownGoodTokens = knownGood
	logger.Info("[BSC] Initialized known-good token whitelist",
		logger.Int("count", len(knownGood)),
	)

	// Bootstrap BNB price from state manager (CoinGecko cache)
	// before any pools are discovered, so gas cost calculations are non-zero.
	if exec != nil && exec.state != nil {
		if bnbPrice, ok := exec.state.GetNativeTokenPrice("bsc"); ok && bnbPrice.IsPositive() {
			priceOracle.SetBootstrapBNBPrice(bnbPrice)
			logger.Info("[BSC] Bootstrap BNB price from state manager",
				logger.String("price_usd", bnbPrice.StringFixed(2)),
			)
		}
	}

	// Initialize pool syncer
	poolSyncer, err := NewBSCPoolSyncer(evmClient, contractAddr, contractABI, wallet, chainID)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("create BSC pool syncer: %w", err)
	}
	boe.poolSyncer = poolSyncer

	// Set fast-track callback: new pools from PairCreated events are immediately
	// added to pools[] and reserves[] for mempool scanning (no batch wait).
	poolSyncer.SetFastTrackCallback(func(pool DiscoveredPool) {
		boe.FastTrackNewPool(pool)
	})

	// Initialize graph with maxHops from config (default 3)
	maxHops := bscExec.MaxHops
	if maxHops <= 0 {
		if cfg.Executor.MaxHopsBSC > 0 {
			maxHops = cfg.Executor.MaxHopsBSC
		} else {
			maxHops = 3
		}
	}
	graph := NewBSCGraph(priceOracle, flashManager, maxHops)
	boe.graph.Store(graph)

	logger.Info("[BSC] On-chain executor initialized",
		logger.String("contract", contractAddr.Hex()),
		logger.String("min_profit_usd", minProfitUSD.String()),
		logger.String("max_gas_gwei", fmt.Sprintf("%.1f", maxGasGwei)),
		logger.Bool("simulate_first", bscExec.SimulationBeforeSend),
		logger.Bool("flashloan_only", bscExec.FlashloanOnly),
		logger.String("route_cooldown", "adaptive_exponential_backoff"),
	)

	return boe, nil
}

// Start begins the BSC on-chain executor lifecycle.
func (boe *BSCOnchainExecutor) Start() error {
	logger.Info("[BSC] Starting on-chain executor")

	// Open debug log file
	debugFile, err := os.OpenFile("logs/bsc_debug.jsonl", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		logger.Warn("[BSC] Failed to open debug log file", logger.Err(err))
	} else {
		boe.debugFile = debugFile
	}

	// Load persistent blacklists and route fail state
	boe.loadBlacklists()
	boe.cleanKnownGoodTokensFromBlacklist()
	boe.loadRouteFails()

	// Sync local nonce from chain on startup to avoid conflicts
	if boe.wallet != nil {
		nonceCtx, nonceCancel := context.WithTimeout(boe.ctx, 5*time.Second)
		nonce, nonceErr := boe.evmClient.GetPendingNonce(nonceCtx, boe.wallet.Address())
		nonceCancel()
		if nonceErr == nil {
			boe.localNonceMu.Lock()
			boe.localNonceValue = nonce
			boe.localNonceValid = true
			boe.localNonceMu.Unlock()
			logger.Info("[BSC] Recovered nonce from chain on startup", logger.Uint64("nonce", nonce))
		}

		// recover pending TX from previous run
		boe.recoverPendingTx()

		// Ensure all V3/V2 factories are approved on the contract.
		// Without this, V3 swap hops revert in _verifyV3Callback and
		// V2 flash loans revert in _verifyV2Callback.
		boe.ensureFactoriesApproved()
	}

	// Sync pools, load into boe.pools, rebuild graph
	boe.wg.Add(1)
	go func() {
		defer boe.wg.Done()
		// If app.go already synced pools externally (DB-first strategy), skip internal factory scan
		if !boe.externalSyncDone.Load() {
			if err := boe.poolSyncer.SyncPools(boe.ctx); err != nil {
				logger.Error("[BSC] Initial pool sync failed, retrying", logger.Err(err))
				for retries := 0; retries < 5; retries++ {
					retryTimer := time.NewTimer(30 * time.Second)
					select {
					case <-boe.ctx.Done():
						retryTimer.Stop()
						return
					case <-retryTimer.C:
					}
					if err := boe.poolSyncer.SyncPools(boe.ctx); err == nil {
						break
					}
					logger.Warn("[BSC] Pool sync retry failed", logger.Int("attempt", retries+2), logger.Err(err))
				}
			}
		} else {
			logger.Info("[BSC] Skipping internal pool sync — external sync already done")
		}
		// BSCFlashArbDirect has no pool registry — always load from filteredPools
		// and use direct RPC (Multicall3) for reserve scanning.
		boe.loadPoolsFromFiltered()

		boe.rebuildGraph()

		// Start event-based pool discovery after initial sync.
		// Listens for PairCreated/PoolCreated events from all BSC DEX factories.
		go boe.poolSyncer.SubscribeNewPools(boe.ctx)
	}()

	// Start block loop
	boe.wg.Add(1)
	go boe.blockLoop()

	// Start event-driven reserve updates
	boe.wg.Add(1)
	go boe.eventDrivenScan()

	// Start EVENT-SCAN loop: evaluates dirty routes between blocks
	boe.wg.Add(1)
	go boe.eventScanLoop()

	// Start pool reactivation loop
	boe.wg.Add(1)
	go boe.poolReactivationLoop()

	// Start periodic full pool re-scan (async — doesn't block block loop)
	boe.wg.Add(1)
	go boe.periodicFullRescanLoop()

	// Start DexScreener price fetcher (fallback for tokens without on-chain prices)
	go boe.dexScreenerPriceFetcher(boe.ctx)

	// Start mempool scanner if configured
	if boe.mempoolScanner != nil {
		go boe.mempoolScanner.Start(boe.ctx)
		logger.Info("[BSC] Mempool scanner started")
	}

	logger.Info("[BSC] On-chain executor started")
	return nil
}

// SetMempoolScanner sets the mempool scanner for real-time pending tx monitoring.
func (boe *BSCOnchainExecutor) SetMempoolScanner(ms interface {
	Start(ctx context.Context)
	GetStats() map[string]uint64
	RebuildPairIndex()
}) {
	boe.mempoolScanner = ms
}

// Stop gracefully shuts down the BSC on-chain executor.
func (boe *BSCOnchainExecutor) Stop() {
	logger.Info("[BSC] Stopping on-chain executor")
	boe.cancel()
	boe.wg.Wait()

	// Save persistent blacklists and route fail state
	boe.saveBlacklists()
	boe.saveRouteFails()

	// Close debug log
	if boe.debugFile != nil {
		boe.debugFile.Close()
	}

	logger.Info("[BSC] On-chain executor stopped",
		logger.Uint64("total_scans", boe.totalScans.Load()),
		logger.Uint64("total_opps", boe.totalOpps.Load()),
		logger.Uint64("total_execs", boe.totalExecs.Load()),
		logger.Uint64("total_reverts", boe.totalReverts.Load()),
		logger.Uint64("preflight_pass", boe.totalPreflightPass.Load()),
		logger.Uint64("preflight_reject", boe.totalPreflightReject.Load()),
	)
}

// SetTokenSafetyChecker sets the comprehensive token safety callback.
// Returns (isUnsafe, reason) — blocks honeypots, high-tax tokens, can't buy/sell.
func (boe *BSCOnchainExecutor) SetTokenSafetyChecker(checker func(chain, token string) (bool, string)) {
	boe.tokenSafetyChecker = checker
	if boe.poolSyncer != nil {
		boe.poolSyncer.SetTokenSafetyChecker(checker)
	}
}

// SetOnOpportunitiesFound registers a callback that fires when profitable opportunities are found.
// Used to bridge BSC on-chain graph findings into the detector pipeline for frontend visibility.
func (boe *BSCOnchainExecutor) SetOnOpportunitiesFound(cb func([]*BSCOpportunity, map[uint64]*OnchainPoolInfo, uint64)) {
	boe.onOppsFoundMu.Lock()
	boe.onOppsFound = cb
	boe.onOppsFoundMu.Unlock()
}

// SetOnReservesScanned registers a callback invoked after each reserve scan.
// Used to push BSC pool/reserve data to the state manager for frontend visibility.
func (boe *BSCOnchainExecutor) SetOnReservesScanned(cb func([]OnchainReserveData, map[uint64]*OnchainPoolInfo)) {
	boe.onReservesScannedMu.Lock()
	boe.onReservesScanned = cb
	boe.onReservesScannedMu.Unlock()
}

// GetPoolStats returns total pools, active pools, and honeypot token count for BSC.
func (boe *BSCOnchainExecutor) GetPoolStats() (totalPools, activePools, honeypotTokens int) {
	boe.poolsMu.RLock()
	totalPools = len(boe.pools)
	activeCount := 0
	for _, p := range boe.pools {
		if p.Active {
			activeCount++
		}
	}
	boe.poolsMu.RUnlock()
	activePools = activeCount

	boe.permBlacklistMu.RLock()
	honeypotTokens = len(boe.permBlacklist)
	boe.permBlacklistMu.RUnlock()
	return
}

// GetRouteCount returns the total number of precomputed arbitrage routes in the graph.
func (boe *BSCOnchainExecutor) GetRouteCount() int {
	if g := boe.graph.Load(); g != nil {
		return g.GetRouteCount()
	}
	return 0
}

// GetUniquePairCount returns the number of unique token pairs covered by precomputed routes.
func (boe *BSCOnchainExecutor) GetUniquePairCount() int {
	if g := boe.graph.Load(); g != nil {
		return g.GetUniquePairCount()
	}
	return 0
}

// SetTokenTax stores transfer tax data for a token in the current graph.
// called from honeypot scanner callback when a token is scanned.
// The tax will be applied per-hop in simRouteForward() for accurate profit estimation.
// If graph is not yet built, data is buffered and applied when graph becomes available.
func (boe *BSCOnchainExecutor) SetTokenTax(tokenHex string, buyTaxBps, sellTaxBps uint16) {
	token := common.HexToAddress(tokenHex)
	g := boe.graph.Load()
	if g != nil {
		g.SetTokenTax(token, buyTaxBps, sellTaxBps)
	} else {
		// Graph not ready yet — buffer for later application.
		boe.pendingTaxesMu.Lock()
		if boe.pendingTaxes == nil {
			boe.pendingTaxes = make(map[common.Address]*BSCTokenTaxInfo)
		}
		boe.pendingTaxes[token] = &BSCTokenTaxInfo{BuyTaxBps: buyTaxBps, SellTaxBps: sellTaxBps}
		boe.pendingTaxesMu.Unlock()
	}
}

// SetExternalSyncDone signals that pools were synced externally (e.g. from DB in app.go).
// When set, Start() skips the internal factory-based SyncPools.
func (boe *BSCOnchainExecutor) SetExternalSyncDone() {
	boe.externalSyncDone.Store(true)
}

// GetPoolSyncer returns the pool syncer (for external DB-first sync in app.go).
func (boe *BSCOnchainExecutor) GetPoolSyncer() *BSCPoolSyncer {
	return boe.poolSyncer
}

// GetPoolDEXName returns the DEX factory name for a pool address (e.g. "pancakeswap_v2").
func (boe *BSCOnchainExecutor) GetPoolDEXName(pool common.Address) string {
	if boe.poolSyncer != nil {
		return boe.poolSyncer.GetPoolDEXName(pool)
	}
	return ""
}

// GetBNBPriceUSD returns the current BNB price in USD from the price oracle.
func (boe *BSCOnchainExecutor) GetBNBPriceUSD() decimal.Decimal {
	if boe.priceOracle != nil {
		return boe.priceOracle.GetBNBPrice()
	}
	return decimal.Zero
}

// getBNBPriceOrCached returns live BNB price, falling back to last-known cached price.
// Eliminates hardcoded $600 fallback — uses real price history instead.
func (boe *BSCOnchainExecutor) getBNBPriceOrCached() decimal.Decimal {
	if boe.priceOracle != nil {
		bp := boe.priceOracle.GetBNBPrice()
		if !bp.IsZero() {
			boe.lastKnownBNBPrice.Store(bp)
			return bp
		}
	}
	// Try cached
	if v := boe.lastKnownBNBPrice.Load(); v != nil {
		if cached, ok := v.(decimal.Decimal); ok && !cached.IsZero() {
			return cached
		}
	}
	// conservative fallback using last known market price.
	// $600 hardcode removed — use $550 as absolute floor (below any BNB price since 2024).
	// This overestimates gas cost (conservative) but prevents division-by-zero downstream.
	return decimal.NewFromInt(550)
}

// BlacklistTokenExternal permanently blacklists a token from an external source
// (e.g. security checker detected honeypot/high tax at runtime).
// Only the honeypot scanner should call this — revert-based paths use addToTempBlacklist.
func (boe *BSCOnchainExecutor) BlacklistTokenExternal(tokenHex string) {
	token := common.HexToAddress(tokenHex)

	// Never blacklist known-good tokens (base + tier1 + tier2)
	if _, isKnown := boe.knownGoodTokens[token]; isKnown {
		return
	}

	// Never blacklist well-known base tokens
	g := boe.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if token == base {
				return
			}
		}
	}

	boe.permBlacklistMu.Lock()
	if _, exists := boe.permBlacklist[token]; exists {
		boe.permBlacklistMu.Unlock()
		return
	}
	boe.permBlacklist[token] = struct{}{}
	newCount := len(boe.permBlacklist)
	boe.permBlacklistMu.Unlock()

	// Debounce saves: only persist every 100 new tokens to avoid I/O storm
	// during batch honeypot checks (94k+ tokens at startup)
	if newCount%100 == 0 {
		boe.saveBlacklists()
		logger.Info("[BSC] Blacklist batch save",
			logger.Int("total_blacklisted", newCount),
		)
	}
}

// addToTempBlacklist adds a token to the temporary blacklist with a TTL.
// Unlike BlacklistTokenExternal, this is reversible — tokens are automatically
// unblocked after the TTL expires. Known-good tokens (base + tier1 + tier2)
// are never blacklisted. Used for transient failures (stale reserves, sim reverts)
// that don't necessarily indicate a honeypot.
func (boe *BSCOnchainExecutor) addToTempBlacklist(token common.Address, ttl time.Duration, reason string) {
	// Never blacklist known-good tokens
	if _, isKnown := boe.knownGoodTokens[token]; isKnown {
		return
	}

	// Also check graph base tokens (belt + suspenders)
	g := boe.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if token == base {
				return
			}
		}
	}

	expiry := time.Now().Add(ttl)

	boe.tempBlacklistMu.Lock()
	// Only extend TTL, never shorten
	if existing, ok := boe.tempBlacklist[token]; ok && existing.After(expiry) {
		boe.tempBlacklistMu.Unlock()
		return
	}
	boe.tempBlacklist[token] = expiry
	newCount := len(boe.tempBlacklist)
	boe.tempBlacklistMu.Unlock()

	logger.Debug("[BSC] Temp-blacklisted token",
		logger.String("token", token.Hex()),
		logger.String("reason", reason),
		logger.String("ttl", ttl.String()),
		logger.String("expires", expiry.Format(time.RFC3339)),
	)

	// Debounce saves: persist every 50 additions
	if newCount%50 == 0 {
		boe.saveBlacklists()
	}
}

// blockLoop subscribes to new block headers and triggers reserve scanning.
func (boe *BSCOnchainExecutor) blockLoop() {
	defer boe.wg.Done()

	logger.Info("[BSC] Block loop started")

	for {
		select {
		case <-boe.ctx.Done():
			logger.Info("[BSC] Block loop stopped")
			return
		default:
		}

		// Try subscription first, fall back to polling if it fails or stalls.
		err := boe.subscribeAndProcess()
		if err != nil {
			logger.Warn("[BSC] Block subscription failed, falling back to polling",
				logger.Err(err),
			)
			// Polling fallback: 3s blocks on BSC → poll every 1.5s
			boe.blockPollingLoop()
		}
	}
}

// subscribeAndProcess subscribes to new block headers and processes each block.
// Returns after 15 seconds of no blocks (stalled subscription).
func (boe *BSCOnchainExecutor) subscribeAndProcess() error {
	headers := make(chan *types.Header, 10)
	pool := boe.evmClient.GetPool()
	if pool == nil {
		return fmt.Errorf("EVM client pool is nil")
	}
	wsClient, err := pool.GetWebSocketClient()
	if err != nil {
		return fmt.Errorf("get websocket client: %w", err)
	}
	sub, err := wsClient.SubscribeNewHead(boe.ctx, headers)
	if err != nil {
		return fmt.Errorf("subscribe new heads: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("[BSC] newHeads subscription active")

	// Use NewTimer instead of time.After in loop to avoid timer goroutine leaks.
	// time.After creates a new timer per iteration; with ~2 blocks/sec this leaks ~10 timers.
	staleTimer := time.NewTimer(5 * time.Second)
	defer staleTimer.Stop()

	for {
		select {
		case <-boe.ctx.Done():
			return nil
		case err := <-sub.Err():
			return fmt.Errorf("header subscription error: %w", err)
		case header := <-headers:
			if header == nil {
				continue
			}

			// Reset stale timer on every block received
			if !staleTimer.Stop() {
				select {
				case <-staleTimer.C:
				default:
				}
			}
			staleTimer.Reset(5 * time.Second)

			blockNum := header.Number.Uint64()
			boe.lastBlock.Store(blockNum)
			boe.totalScans.Add(1)

			startTime := time.Now()
			boe.scanAndExecute(blockNum, header.BaseFee)
			elapsed := time.Since(startTime)

			if elapsed > 2*time.Second {
				logger.Warn("[BSC] Slow block scan",
					logger.Uint64("block", blockNum),
					logger.String("elapsed", elapsed.String()),
				)
			}
		case <-staleTimer.C:
			// No block for 5s → subscription stalled, switch to polling
			// BSC Fermi hard fork (Jan 2026): 0.45s blocks — 5s = ~11 blocks
			return fmt.Errorf("no blocks received for 5s, subscription stalled")
		}
	}
}

// blockPollingLoop polls eth_blockNumber every 350ms as fallback when subscription fails.
// BSC Fermi (Jan 2026): 0.45s blocks — polling every 350ms gives sub-block latency.
func (boe *BSCOnchainExecutor) blockPollingLoop() {
	logger.Info("[BSC] Block polling fallback started (350ms interval)")

	ticker := time.NewTicker(350 * time.Millisecond)
	defer ticker.Stop()

	var lastBlock uint64
	for {
		select {
		case <-boe.ctx.Done():
			return
		case <-ticker.C:
			pool := boe.evmClient.GetPool()
			if pool == nil {
				continue
			}
			client, err := pool.GetClient()
			if err != nil {
				continue
			}
			blockNum, err := client.BlockNumber(boe.ctx)
			if err != nil {
				continue
			}
			if blockNum <= lastBlock {
				continue // same block
			}
			lastBlock = blockNum
			boe.lastBlock.Store(blockNum)
			boe.totalScans.Add(1)

			// Get header for baseFee
			header, err := client.HeaderByNumber(boe.ctx, new(big.Int).SetUint64(blockNum))
			var baseFee *big.Int
			if err == nil && header != nil {
				baseFee = header.BaseFee
			}

			startTime := time.Now()
			boe.scanAndExecute(blockNum, baseFee)
			elapsed := time.Since(startTime)

			if elapsed > 2*time.Second {
				logger.Warn("[BSC] Slow block scan (polling)",
					logger.Uint64("block", blockNum),
					logger.String("elapsed", elapsed.String()),
				)
			}
		}
	}
}

// scanAndExecute performs the main scan-evaluate-execute cycle for a block.
func (boe *BSCOnchainExecutor) scanAndExecute(blockNum uint64, baseFee *big.Int) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("[BSC] PANIC in scanAndExecute (recovered)",
				logger.Uint64("block", blockNum),
				logger.String("panic", fmt.Sprintf("%v", r)),
			)
		}
	}()

	// Load current graph
	graph := boe.graph.Load()
	graphEmpty := graph == nil || graph.GetRouteCount() == 0

	// Timing instrumentation for monitor
	cycleStart := time.Now()

	// Fast path: use cached reserves (updated by Sync events) for most blocks.
	// Full RPC scan every 10 blocks (~4.5s at 0.45s/block) to refresh V3/DODO pools.
	// V2/Solidly reserves updated in real-time by Sync event subscription.
	// With 500K routes, event-driven scan handles 95% of evaluation work;
	// full scan serves as periodic backup for V3/DODO state not in Sync events.
	fullScan := (blockNum%10 == 0)

	boe.reservesMu.RLock()
	hasCachedReserves := len(boe.reserves) > 0
	boe.reservesMu.RUnlock()

	// Force full scan on first block when reserves are empty (cold start bootstrap).
	if !hasCachedReserves {
		fullScan = true
	}

	if !hasCachedReserves || fullScan {
		var err error
		if !hasCachedReserves {
			// Cold start: use scanAll=true to REPLACE boe.reserves with a fresh full array.
			_, err = boe.scanReservesDirectRPCAll()
		} else {
			// Subsequent full scans: merge into existing array (preserves non-route pools)
			_, err = boe.scanReservesDirectRPC()
		}
		if err != nil {
			logger.Warn("[BSC] Reserve scan failed",
				logger.Uint64("block", blockNum),
				logger.Err(err),
			)
			return
		}
	}
	// Fast path (no fullScan): skip full copy — cachedReservesMap is updated
	// incrementally by handleSyncEvent/handleV3SwapEvent on each Sync/Swap event.

	// Build pool map (cached — only rebuilt when pools change, saves ~47K map ops/block).
	poolMap := boe.getOrBuildPoolMap()

	// Incremental reserveMap: reuse cached pointer map across blocks.
	// Full rebuild on cold start and fullScan (every 10 blocks).
	// Event-scan blocks: handleSyncEvent already updated boe.reserves in-place,
	// so we update only the dirty pool entries in the cached map.
	// Write path: rebuild map on fullScan or cold start
	if fullScan || func() bool {
		boe.cachedReservesMapMu.RLock()
		empty := boe.cachedReservesMap == nil
		boe.cachedReservesMapMu.RUnlock()
		return empty
	}() {
		boe.cachedReservesMapMu.Lock()
		boe.reservesMu.RLock()
		boe.cachedReservesMap = make(map[uint64]*OnchainReserveData, len(boe.reserves))
		for i := range boe.reserves {
			r := boe.reserves[i]
			boe.cachedReservesMap[r.PoolIndex] = &r
		}
		boe.reservesMu.RUnlock()
		boe.cachedReservesMapMu.Unlock()
	}
	// else: incremental — handleSyncEvent already updates cachedReservesMap under Lock()

	// Shallow-copy the cached map under RLock (copies pointers only, ~1ms for 44K entries).
	// This avoids holding the lock during evaluation (200-500ms) which would block event handlers.
	boe.cachedReservesMapMu.RLock()
	reserveMap := make(map[uint64]*OnchainReserveData, len(boe.cachedReservesMap))
	for k, v := range boe.cachedReservesMap {
		reserveMap[k] = v
	}
	boe.cachedReservesMapMu.RUnlock()

	// Lightweight updates every block (cheap: 2-3 map lookups)
	boe.updatePriceOracle(reserveMap, poolMap)
	boe.updateFlashLiquidity(reserveMap, poolMap)

	// Heavy filters only on full scan (every 10 blocks = ~4.5s):
	// trackDeadPools, filterStaleReserves, filterLowLiquidityPools
	if fullScan {
		boe.trackDeadPools(reserveMap, poolMap)

		var routePoolSet map[uint64]struct{}
		if g := boe.graph.Load(); g != nil {
			routePoolSet = g.GetRoutePoolSet()
		}
		boe.filterStaleReserves(reserveMap, poolMap, routePoolSet)
		boe.filterLowLiquidityPools(reserveMap, poolMap)
	}

	// Fire reserves-scanned callback ASYNC: push reserve/pool data to state manager for frontend.
	// Throttled: max once per 10s to avoid blocking the hot scan path (75K pools = slow).
	{
		boe.onReservesScannedMu.RLock()
		rsCb := boe.onReservesScanned
		boe.onReservesScannedMu.RUnlock()
		if rsCb != nil && time.Since(boe.lastReservesPush.Load().(time.Time)) > 10*time.Second {
			boe.lastReservesPush.Store(time.Now())
			boe.reservesMu.RLock()
			resCopy := make([]OnchainReserveData, len(boe.reserves))
			copy(resCopy, boe.reserves)
			boe.reservesMu.RUnlock()
			// Copy poolMap for goroutine safety
			pmCopy := make(map[uint64]*OnchainPoolInfo, len(poolMap))
			for k, v := range poolMap {
				pmCopy[k] = v
			}
			go func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Error("[BSC] onReservesScanned panic", logger.Any("recover", r))
					}
				}()
				rsCb(resCopy, pmCopy)
			}()
		}
	}

	// Cold start: after first reserve scan, rebuild graph WITH liquidity prefilter.
	// This transitions from "all 75K pools" cold-start graph to "10K quality pools" graph.
	if graphEmpty && len(reserveMap) > 0 {
		logger.Info("[BSC] Cold start: reserves loaded, rebuilding graph with liquidity filter",
			logger.Uint64("block", blockNum),
			logger.Int("reserves", len(reserveMap)),
		)
		boe.rebuildGraph()
		// Reload the freshly built graph
		graph = boe.graph.Load()
		if graph == nil || graph.GetRouteCount() == 0 {
			logger.Warn("[BSC] Graph still empty after rebuild with reserves")
			return
		}
	}
	if graphEmpty {
		return // still no graph
	}

	// Determine gas price for route evaluation (not TX submission).
	// CRITICAL: maxGasPrice is the CONFIG LIMIT (1 gwei = 20x real price on BSC Fermi).
	// Using it for gas cost estimation rejects 99%+ of opportunities.
	// Fallback chain: baseFee+tip → lastGasPrice → conservative 0.15 gwei.
	var gasPrice *big.Int
	if baseFee != nil && baseFee.Sign() > 0 {
		tip := new(big.Int).SetUint64(uint64(boe.config.Chains.BSC.Executor.GasTipGwei * 1e9))
		gasPrice = new(big.Int).Add(baseFee, tip)
		if gasPrice.Cmp(boe.maxGasPrice) > 0 {
			gasPrice = boe.maxGasPrice
		}
	} else if cached, ok := boe.lastGasPrice.Load().(*big.Int); ok && cached != nil && cached.Sign() > 0 {
		gasPrice = new(big.Int).Set(cached)
	} else {
		// BSC Fermi default: baseFee ~0.05 gwei + tip ~0.1 gwei = ~0.15 gwei
		gasPrice = big.NewInt(150_000_000) // 0.15 gwei
	}
	// Cache gas price for event-scan (event-scan runs between blocks, no header).
	boe.lastGasPrice.Store(new(big.Int).Set(gasPrice))

	scanEnd := time.Now()

	// One-time detailed route diagnostic (first block only)
	graph.DiagLogSampleRoutes(reserveMap, poolMap, 5)

	// Delta-based arb detection: find changed pools, invalidate routes, evaluate
	changedPools := boe.findChangedPools(reserveMap)

	// If no pools changed (cached reserves, no Sync events), skip evaluation entirely.
	// This saves ~2s of route evaluation on idle blocks.
	if len(changedPools) == 0 {
		boe.lastCycleTiming.Store(&MonitorCycleTiming{
			ScanMs:  scanEnd.Sub(cycleStart).Milliseconds(),
			TotalMs: time.Since(cycleStart).Milliseconds(),
		})
		return
	}

	var dirtyRoutes map[int]struct{}
	if graph != nil {
		dirtyRoutes = graph.InvalidateRouteCacheForPools(changedPools)
	}

	// Skip evaluation if no routes are affected by changed pools.
	// This prevents evaluating all 627K routes when only non-route pools changed.
	if dirtyRoutes != nil && len(dirtyRoutes) == 0 {
		boe.lastCycleTiming.Store(&MonitorCycleTiming{
			ScanMs:  scanEnd.Sub(cycleStart).Milliseconds(),
			TotalMs: time.Since(cycleStart).Milliseconds(),
		})
		return
	}

	// Parallel hop evaluation: 2-hop, 3-hop, 4-hop run concurrently.
	// 2-hop results come first → fastest path to execution.
	graph.ResetDiagnostics()
	twoEnd, threeEnd, total := graph.GetHopBounds()
	var (
		opps2, opps3, opps4 []BSCOpportunity
		wgHops              sync.WaitGroup
	)
	if twoEnd > 0 {
		wgHops.Add(1)
		go func() {
			defer wgHops.Done()
			opps2 = graph.FindProfitableByHops(reserveMap, poolMap, boe.minProfitUSD, gasPrice, 0, twoEnd, dirtyRoutes)
		}()
	}
	if threeEnd > twoEnd {
		wgHops.Add(1)
		go func() {
			defer wgHops.Done()
			opps3 = graph.FindProfitableByHops(reserveMap, poolMap, boe.minProfitUSD, gasPrice, twoEnd, threeEnd, dirtyRoutes)
		}()
	}
	if total > threeEnd {
		wgHops.Add(1)
		go func() {
			defer wgHops.Done()
			opps4 = graph.FindProfitableByHops(reserveMap, poolMap, boe.minProfitUSD, gasPrice, threeEnd, total, dirtyRoutes)
		}()
	}
	wgHops.Wait()
	graph.SnapshotDiagnostics()

	opps := make([]BSCOpportunity, 0, len(opps2)+len(opps3)+len(opps4))
	opps = append(opps, opps2...)
	opps = append(opps, opps3...)
	opps = append(opps, opps4...)

	// Sort by profit descending + cap
	sort.Slice(opps, func(i, j int) bool {
		return opps[i].ProfitUSD.GreaterThan(opps[j].ProfitUSD)
	})
	if len(opps) > bscMaxEthCallsPerBlock {
		opps = opps[:bscMaxEthCallsPerBlock]
	}

	routeEnd := time.Now()

	// Per-block diagnostic logging for BSC graph evaluation pipeline.
	// Critical for understanding why routes pass/fail with current safety margins.
	diag := graph.GetDiagnostics()
	if diag != nil {
		logger.Info("[BSC] eval diagnostics",
			logger.Int("block", int(blockNum)),
			logger.Bool("full_scan", fullScan),
			logger.Int("dirty_routes", len(dirtyRoutes)),
			logger.Int("opps", len(opps)),
			logger.Int64("inactive", diag["inactive"]),
			logger.Int64("quick_check", diag["quick_check"]),
			logger.Int64("ternary_zero", diag["ternary_zero"]),
			logger.Int64("ternary", diag["ternary"]),
			logger.Int64("no_price", diag["no_token_price"]),
			logger.Int64("flash_fee", diag["flash_fee"]),
			logger.Int64("gas_cost", diag["gas_cost"]),
			logger.Int64("phantom", diag["phantom"]),
			logger.Int64("min_profit", diag["min_profit"]),
			logger.Int64("passed", diag["passed"]),
			logger.Int64("unverified", diag["unverified"]),
			logger.Int64("near_miss", diag["near_miss"]),
			logger.Int64("best_ratio", diag["best_ratio"]),
			logger.Int64("scan_ms", scanEnd.Sub(cycleStart).Milliseconds()),
			logger.Int64("route_ms", routeEnd.Sub(scanEnd).Milliseconds()),
			logger.Int64("total_ms", routeEnd.Sub(cycleStart).Milliseconds()),
		)
	}

	// Store cycle timing for monitor
	boe.lastCycleTiming.Store(&MonitorCycleTiming{
		BlockToScanMs: scanEnd.Sub(cycleStart).Milliseconds(),
		ScanMs:        scanEnd.Sub(cycleStart).Milliseconds(),
		RouteMs:       routeEnd.Sub(scanEnd).Milliseconds(),
		TotalMs:       routeEnd.Sub(cycleStart).Milliseconds(),
	})
	boe.lastScanDurationMs.Store(routeEnd.Sub(cycleStart).Milliseconds())

	// Forward found opportunities to detector pipeline ASYNC for frontend visibility.
	// Throttled: max once per 500ms (~1 BSC block @ 0.45s Fermi) to avoid flooding detector.
	if len(opps) > 0 {
		boe.onOppsFoundMu.RLock()
		cb := boe.onOppsFound
		boe.onOppsFoundMu.RUnlock()
		if cb != nil && time.Since(boe.lastOppsPush.Load().(time.Time)) > 500*time.Millisecond {
			boe.lastOppsPush.Store(time.Now())
			// Cap to top 50 opportunities (sorted by profit desc)
			maxOpps := len(opps)
			if maxOpps > 50 {
				maxOpps = 50
			}
			oppPtrs := make([]*BSCOpportunity, maxOpps)
			for i := 0; i < maxOpps; i++ {
				cpy := opps[i]
				oppPtrs[i] = &cpy
			}
			pmCopy := make(map[uint64]*OnchainPoolInfo, len(poolMap))
			for k, v := range poolMap {
				pmCopy[k] = v
			}
			bn := blockNum
			go cb(oppPtrs, pmCopy, bn)
		}
	}

	if len(opps) == 0 {
		return
	}

	// Find first opportunity not in cooldown (sorted by profit desc)
	var best BSCOpportunity
	bestFound := false
	activeCount := 0
	for _, opp := range opps {
		if boe.isRouteCoolingDown(opp.Route, blockNum) {
			continue // in cooldown or permanently blacklisted
		}
		activeCount++
		if !bestFound {
			best = opp
			bestFound = true
		}
	}

	if !bestFound || activeCount == 0 {
		return // all opps in cooldown
	}

	boe.totalOpps.Add(uint64(activeCount))

	// Monitor event: opportunities found (only non-cooldown)
	boe.monitorEvents.Add(MonitorEvent{
		Time:      time.Now().UTC().Format(time.RFC3339Nano),
		Type:      "opp_found",
		Chain:     "bsc",
		Route:     best.Route,
		ProfitUSD: best.ProfitUSD.StringFixed(2),
		BlockNum:  blockNum,
		OppCount:  activeCount,
		Hops:      len(best.Steps),
		Pipeline:  "block_scan",
	})

	logger.Info("[BSC] Opportunity found",
		logger.Uint64("block", blockNum),
		logger.String("route", best.Route),
		logger.String("profit_usd", best.ProfitUSD.String()),
		logger.String("flash_amount", best.FlashAmount.String()),
		logger.String("flash_token", best.FlashToken.Hex()),
		logger.String("flash_pool", best.FlashPool.Hex()),
		logger.Uint64("gas_estimate", best.GasEstimate),
		logger.Int("opps_total", len(opps)),
	)

	// Phantom profit detection: unrealistically high profits indicate honeypot/manipulated pools.
	// Auto-blacklist non-base tokens using full addresses from Tokens field.
	phantomThreshold := decimal.NewFromFloat(5000) // default $5000
	if boe.config.Chains.BSC.Executor.PhantomProfitThreshold > 0 {
		phantomThreshold = decimal.NewFromFloat(boe.config.Chains.BSC.Executor.PhantomProfitThreshold)
	}
	if best.ProfitUSD.GreaterThan(phantomThreshold) {
		logger.Warn("[BSC] Phantom profit detected — temp-blacklisting non-base tokens",
			logger.String("route", best.Route),
			logger.String("profit_usd", best.ProfitUSD.String()),
			logger.Int("tokens_count", len(best.Tokens)),
		)
		blacklistedTokens := make([]common.Address, 0, len(best.Tokens))
		if len(best.Tokens) > 0 {
			for _, token := range best.Tokens {
				boe.addToTempBlacklist(token, 48*time.Hour, "phantom_profit")
				blacklistedTokens = append(blacklistedTokens, token)
			}
		}

		// Monitor event: blacklisted
		boe.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "blacklisted",
			Chain:     "bsc",
			Route:     best.Route,
			ProfitUSD: best.ProfitUSD.StringFixed(2),
			Reason:    "phantom_profit",
			BlockNum:  blockNum,
			Hops:      len(best.Steps),
			Pipeline:  "block_scan",
		})

		// adaptive backoff for phantom profit routes
		boe.addRouteFailFast(best.Route, blockNum, "phantom_profit")

		emitEval(boe.onchainEvalCh, OnchainEvalEvent{
			Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "bsc",
			Route: best.Route, Status: "phantom", BlockNum: blockNum,
			Reason: "phantom_profit", GraphProfitUSD: best.ProfitUSD.StringFixed(2),
			Pipeline: "block_scan",
		})

		// Immediate graph rebuild to remove routes containing blacklisted tokens.
		// Without this, the phantom route keeps appearing until next periodic rebuild (~60s).
		if len(blacklistedTokens) > 0 {
			go func() {
				logger.Info("[BSC] Rebuilding graph after phantom blacklist",
					logger.Int("blacklisted_tokens", len(blacklistedTokens)),
				)
				boe.rebuildGraph()
			}()
		}
		return
	}

	boe.debugLog(blockNum, &best)
	boe.executeOpportunity(&best, blockNum, gasPrice)
}

// scanReserves calls the contract to read current reserves for all pools.
// Batches into sub-calls of maxScanBatchSize to avoid eth_call gas limit.
func (boe *BSCOnchainExecutor) scanReserves() ([]OnchainReserveData, error) {
	boe.poolsMu.RLock()
	poolCount := len(boe.pools)
	if poolCount == 0 {
		boe.poolsMu.RUnlock()
		return nil, nil
	}

	// use actual contract pool indices (not sequential 0..N-1)
	// When blacklist filters pools, boe.pools[i].Index != i
	indices := make([]*big.Int, poolCount)
	for i, p := range boe.pools {
		indices[i] = big.NewInt(int64(p.Index))
	}
	boe.poolsMu.RUnlock()

	// Batch into sub-calls — 1000 pools per eth_call to avoid gas limit
	const maxScanBatchSize = 1000
	if poolCount <= maxScanBatchSize {
		return boe.callScanReservesBatch(indices)
	}

	var allReserves []OnchainReserveData
	for start := 0; start < len(indices); start += maxScanBatchSize {
		end := start + maxScanBatchSize
		if end > len(indices) {
			end = len(indices)
		}
		batch, err := boe.callScanReservesBatch(indices[start:end])
		if err != nil {
			return allReserves, fmt.Errorf("scanReserves sub-batch %d: %w", start/maxScanBatchSize, err)
		}
		allReserves = append(allReserves, batch...)
	}
	return allReserves, nil
}

// callScanReservesBatch performs a single eth_call for a batch of pool indices.
func (boe *BSCOnchainExecutor) callScanReservesBatch(indices []*big.Int) ([]OnchainReserveData, error) {
	data, err := boe.contractABI.Pack("scanReserves", indices)
	if err != nil {
		return nil, fmt.Errorf("pack scanReserves: %w", err)
	}

	result, err := boe.evmClient.CallContract(boe.ctx, ethereum.CallMsg{
		To:   &boe.contractAddr,
		Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("call scanReserves: %w", err)
	}

	outputs, err := boe.contractABI.Unpack("scanReserves", result)
	if err != nil {
		return nil, fmt.Errorf("unpack scanReserves: %w", err)
	}

	if len(outputs) == 0 {
		return nil, fmt.Errorf("scanReserves returned no outputs")
	}

	// Parse reserve data — BSC ReserveData struct:
	// poolIndex, success, reserve0, reserve1, blockTimestampLast, sqrtPriceX96, tick, liq, dynamicFee, baseReserve, quoteReserve
	rawResults, ok := outputs[0].([]struct {
		PoolIndex          *big.Int `json:"poolIndex"`
		Success            bool     `json:"success"`
		Reserve0           *big.Int `json:"reserve0"`
		Reserve1           *big.Int `json:"reserve1"`
		BlockTimestampLast uint32   `json:"blockTimestampLast"`
		SqrtPriceX96       *big.Int `json:"sqrtPriceX96"`
		Tick               *big.Int `json:"tick"`
		Liq                *big.Int `json:"liq"`
		DynamicFee         uint16   `json:"dynamicFee"`
		BaseReserve        *big.Int `json:"baseReserve"`
		QuoteReserve       *big.Int `json:"quoteReserve"`
	})
	if !ok {
		return nil, fmt.Errorf("scanReserves output type assertion failed: got %T", outputs[0])
	}

	reserves := make([]OnchainReserveData, len(rawResults))
	for i, raw := range rawResults {
		var tick int32
		if raw.Tick != nil {
			tick = int32(raw.Tick.Int64())
		}
		reserves[i] = OnchainReserveData{
			PoolIndex:          raw.PoolIndex.Uint64(),
			Success:            raw.Success,
			Reserve0:           safeBigInt(raw.Reserve0),
			Reserve1:           safeBigInt(raw.Reserve1),
			BlockTimestampLast: raw.BlockTimestampLast,
			SqrtPriceX96:       safeBigInt(raw.SqrtPriceX96),
			Tick:               tick,
			Liquidity:          safeBigInt(raw.Liq),
			DynamicFee:         raw.DynamicFee,
			// Map DODO fields to ReserveX/ReserveY for compatibility with OnchainReserveData
			ReserveX: safeBigInt(raw.BaseReserve),
			ReserveY: safeBigInt(raw.QuoteReserve),
			// Solidly: dynamicFee==1 means stable pool
			IsStable: raw.DynamicFee == 1,
		}
	}

	// boe.reserves must be a SEPARATE copy from the returned slice.
	// scanAndExecute reads the returned slice via reserveMap pointers while
	// handleSyncEvent concurrently writes to boe.reserves[ri]. Sharing the
	// same backing array is a data race.
	reservesCopy := make([]OnchainReserveData, len(reserves))
	copy(reservesCopy, reserves)
	// Build addr→sliceIdx map so handleSyncEvent can find correct reserve entry
	boe.poolsMu.RLock()
	addrToIdx := make(map[common.Address]int, len(boe.pools))
	for i, p := range boe.pools {
		addrToIdx[p.Pool] = i
	}
	boe.poolsMu.RUnlock()
	boe.reservesMu.Lock()
	boe.reserves = reservesCopy
	boe.reserveAddrToIdx = addrToIdx
	boe.reservesMu.Unlock()

	return reserves, nil
}

// filterStaleReserves marks V2/Solidly pools as failed if blockTimestampLast is older than 1 hour.
// Stale reserves indicate a dead or inactive pool — not safe to trade.
func (boe *BSCOnchainExecutor) filterStaleReserves(
	reserveMap map[uint64]*OnchainReserveData,
	poolMap map[uint64]*OnchainPoolInfo,
	routePoolSet map[uint64]struct{},
) {
	const maxStaleSeconds uint32 = 7200 // 2 hours

	now := uint32(time.Now().Unix())
	staleCount := 0
	freshCount := 0
	skippedNonRoute := 0

	for idx, res := range reserveMap {
		if !res.Success {
			continue
		}
		pool, ok := poolMap[idx]
		if !ok {
			continue
		}
		// Only V2 (type 0) and Solidly (type 2) have blockTimestampLast
		if pool.PoolType != 0 && pool.PoolType != 2 {
			freshCount++
			continue
		}
		// Skip non-route pools — they never get RPC timestamp updates,
		// so filtering them would kill 98%+ of pools unnecessarily.
		if routePoolSet != nil {
			if _, inRoute := routePoolSet[idx]; !inRoute {
				skippedNonRoute++
				freshCount++
				continue
			}
		}
		if res.BlockTimestampLast == 0 {
			// Route pool with no timestamp but valid reserves — keep it
			if res.Reserve0 != nil && res.Reserve0.Sign() > 0 &&
				res.Reserve1 != nil && res.Reserve1.Sign() > 0 {
				freshCount++
				continue
			}
			res.Success = false
			staleCount++
			continue
		}
		elapsed := now - res.BlockTimestampLast
		if elapsed > maxStaleSeconds {
			res.Success = false
			staleCount++
		} else {
			freshCount++
		}
	}

	if staleCount > 0 || skippedNonRoute > 1000 {
		logger.Debug("[BSC] Filtered stale reserves",
			logger.Int("stale_pools", staleCount),
			logger.Int("fresh_pools", freshCount),
			logger.Int("skipped_non_route", skippedNonRoute),
		)
	}
}

// filterLowLiquidityPools marks pools with insufficient USD liquidity as failed.
// Prevents trading on pools where reserves are too thin for profitable execution.
func (boe *BSCOnchainExecutor) filterLowLiquidityPools(
	reserveMap map[uint64]*OnchainReserveData,
	poolMap map[uint64]*OnchainPoolInfo,
) {
	oracle := boe.priceOracle
	if oracle == nil {
		return
	}

	minLiquidityUSD := decimal.NewFromInt(100) // $100 minimum pool liquidity
	lowLiqCount := 0

	for idx, res := range reserveMap {
		if !res.Success {
			continue
		}
		pool, ok := poolMap[idx]
		if !ok {
			continue
		}

		var liquidityUSD decimal.Decimal
		canEstimate := false // track whether we could estimate USD liquidity

		switch pool.PoolType {
		case 0, 2: // V2, Solidly
			if res.Reserve0 == nil || res.Reserve1 == nil {
				continue
			}
			if res.Reserve0.Sign() <= 0 && res.Reserve1.Sign() <= 0 {
				res.Success = false
				lowLiqCount++
				continue
			}
			// Estimate USD: price(token0) * reserve0 + price(token1) * reserve1
			price0 := oracle.GetPrice(pool.Token0)
			price1 := oracle.GetPrice(pool.Token1)
			// if BOTH token prices are unknown, we can't estimate liquidity.
			// Don't filter these pools — they might be reachable via 2-hop pricing
			// (e.g., CAKE/XVS where CAKE price comes from CAKE/WBNB pool).
			if price0.IsZero() && price1.IsZero() {
				continue // keep pool — unknown liquidity is better than falsely filtering
			}
			canEstimate = true
			scale0 := decimalScale(pool.Decimals0)
			scale1 := decimalScale(pool.Decimals1)
			val0 := decimal.NewFromBigInt(res.Reserve0, 0).Div(scale0).Mul(price0)
			val1 := decimal.NewFromBigInt(res.Reserve1, 0).Div(scale1).Mul(price1)
			liquidityUSD = val0.Add(val1)

		case 1: // V3 — check liquidity is non-zero
			if res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
				res.Success = false
				lowLiqCount++
				continue
			}
			continue // V3 liquidity depth is harder to estimate in USD, skip for now

		case 3: // DODO
			if res.ReserveX == nil || res.ReserveY == nil {
				continue
			}
			if res.ReserveX.Sign() <= 0 && res.ReserveY.Sign() <= 0 {
				res.Success = false
				lowLiqCount++
				continue
			}
			price0 := oracle.GetPrice(pool.Token0)
			price1 := oracle.GetPrice(pool.Token1)
			// same unknown-price protection for DODO
			if price0.IsZero() && price1.IsZero() {
				continue // keep pool
			}
			canEstimate = true
			scale0 := decimalScale(pool.Decimals0)
			scale1 := decimalScale(pool.Decimals1)
			val0 := decimal.NewFromBigInt(res.ReserveX, 0).Div(scale0).Mul(price0)
			val1 := decimal.NewFromBigInt(res.ReserveY, 0).Div(scale1).Mul(price1)
			liquidityUSD = val0.Add(val1)

		default:
			continue
		}

		// only filter if we could actually estimate the USD value.
		// Pools with unknown token prices are kept to avoid over-aggressive filtering.
		if canEstimate && liquidityUSD.LessThan(minLiquidityUSD) {
			res.Success = false
			lowLiqCount++
		}
	}

	if lowLiqCount > 0 {
		logger.Debug("[BSC] Filtered low-liquidity pools",
			logger.Int("low_liq_pools", lowLiqCount),
		)
	}
}

// simulateBackrunWithOverrides uses simulateRoute (view function) with state overrides
// on victim pools (V2/V3/Solidly) to verify backrun profitability before sending real TX.
// V2/Solidly: override slot 8 (reserves). V3: override slot 0 (sqrtPriceX96+tick) + slot 4 (liquidity).
// Returns: (profitable, finalAmount, error).
// If no VictimOverrides → returns (false, nil, nil) to reject blind execution.
func (boe *BSCOnchainExecutor) simulateBackrunWithOverrides(opp *BSCOpportunity, execSteps []DirectSwapStepParam) (bool, *big.Int, error) {
	if len(opp.VictimOverrides) == 0 {
		return false, nil, nil // no overrides → can't verify, reject to avoid blind execution
	}

	// Pack simulateRoute calldata
	simData, err := boe.contractABI.Pack("simulateRoute", execSteps, opp.FlashAmount)
	if err != nil {
		return false, nil, fmt.Errorf("pack simulateRoute: %w", err)
	}

	// Build state overrides per pool type
	type overrideAccount struct {
		StateDiff map[common.Hash]common.Hash `json:"stateDiff"`
	}
	overrides := make(map[common.Address]overrideAccount)
	for _, vo := range opp.VictimOverrides {
		switch vo.PoolType {
		case 0, 2: // V2 / Solidly — override slot 8 (reserves)
			if vo.Reserve0 != nil && vo.Reserve1 != nil {
				overrides[vo.Pool] = overrideAccount{
					StateDiff: map[common.Hash]common.Hash{
						common.BigToHash(big.NewInt(8)): packV2ReserveSlot(vo.Reserve0, vo.Reserve1),
					},
				}
			}
		case 1: // V3 — override slot 0 (sqrtPriceX96+tick) + slot 4 (liquidity)
			if vo.SqrtPriceX96 != nil && vo.Liquidity != nil {
				overrides[vo.Pool] = overrideAccount{
					StateDiff: map[common.Hash]common.Hash{
						common.BigToHash(big.NewInt(0)): packV3Slot0(vo.SqrtPriceX96, vo.Tick),
						common.BigToHash(big.NewInt(4)): packV3Slot4(vo.Liquidity),
					},
				}
			}
		}
	}

	// Get IPC RPC client for fast call (~3ms)
	pool := boe.evmClient.GetPool()
	if pool == nil {
		return false, nil, fmt.Errorf("no RPC pool")
	}
	rpcClient, err := pool.GetRPCClient()
	if err != nil {
		return false, nil, fmt.Errorf("get RPC client: %w", err)
	}

	// eth_call with state overrides (3rd parameter)
	callArgs := map[string]interface{}{
		"to":   boe.contractAddr,
		"data": hexutil.Bytes(simData),
	}

	var result hexutil.Bytes
	ctx, cancel := context.WithTimeout(boe.ctx, 3*time.Second)
	defer cancel()

	err = rpcClient.CallContext(ctx, &result, "eth_call", callArgs, "latest", overrides)
	if err != nil {
		return false, nil, err
	}

	// Decode ABI-encoded uint256 (simulateRoute returns single uint256)
	if len(result) < 32 {
		return false, nil, fmt.Errorf("short result: %d bytes", len(result))
	}
	finalAmount := new(big.Int).SetBytes(result[:32])

	// Profitable if finalAmount > flashAmount
	return finalAmount.Cmp(opp.FlashAmount) > 0, finalAmount, nil
}

// packV2ReserveSlot packs reserve0, reserve1 and current timestamp into UniswapV2 slot 8 format.
// Storage layout: blockTimestampLast(32 bits) | reserve1(112 bits) | reserve0(112 bits)
func packV2ReserveSlot(reserve0, reserve1 *big.Int) common.Hash {
	packed := new(big.Int)
	packed.Or(packed, reserve0)
	packed.Or(packed, new(big.Int).Lsh(reserve1, 112))
	ts := uint64(time.Now().Unix()) % (1 << 32)
	packed.Or(packed, new(big.Int).Lsh(new(big.Int).SetUint64(ts), 224))
	return common.BigToHash(packed)
}

// packV3Slot0 packs sqrtPriceX96 and tick into UniswapV3/PancakeSwapV3 slot 0 format.
// Slot 0 layout (LSB to MSB):
//
//	bits 0-159:   sqrtPriceX96 (uint160)
//	bits 160-183: tick (int24, two's complement)
//	bits 184-199: observationIndex (uint16) — set to 0
//	bits 200-215: observationCardinality (uint16) — set to 1
//	bits 216-231: observationCardinalityNext (uint16) — set to 1
//	bits 232-239: feeProtocol (uint8) — set to 0
//	bit  240:     unlocked (bool) — set to 1 (true)
func packV3Slot0(sqrtPriceX96 *big.Int, tick int32) common.Hash {
	packed := new(big.Int).Set(sqrtPriceX96)
	// Mask to 160 bits
	mask160 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 160), big.NewInt(1))
	packed.And(packed, mask160)

	// Pack tick as int24 (two's complement) at bits 160-183
	var tickBits uint64
	if tick >= 0 {
		tickBits = uint64(tick) & 0xFFFFFF
	} else {
		// Two's complement: 0x1000000 + tick
		tickBits = uint64(0x1000000+int64(tick)) & 0xFFFFFF
	}
	packed.Or(packed, new(big.Int).Lsh(new(big.Int).SetUint64(tickBits), 160))

	// observationCardinality = 1 at bits 200-215
	packed.Or(packed, new(big.Int).Lsh(big.NewInt(1), 200))
	// observationCardinalityNext = 1 at bits 216-231
	packed.Or(packed, new(big.Int).Lsh(big.NewInt(1), 216))
	// unlocked = 1 at bit 240
	packed.Or(packed, new(big.Int).Lsh(big.NewInt(1), 240))

	return common.BigToHash(packed)
}

// packV3Slot4 packs liquidity into UniswapV3/PancakeSwapV3 slot 4 format.
// Slot 4 is simply liquidity (uint128) in the lower 128 bits.
func packV3Slot4(liquidity *big.Int) common.Hash {
	if liquidity == nil || liquidity.Sign() <= 0 {
		return common.Hash{}
	}
	// Mask to 128 bits
	mask128 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
	capped := new(big.Int).And(liquidity, mask128)
	return common.BigToHash(capped)
}

// preFlightHopReserve holds fresh on-chain reserves for a single hop in a route.
type preFlightHopReserve struct {
	reserve0, reserve1  *big.Int // V2/Solidly
	sqrtPriceX96        *big.Int // V3
	tick                int32    // V3
	liquidity           *big.Int // V3
	dodoBase, dodoQuote *big.Int // DODO reserves
	ok                  bool
}

// preFlightCheck re-reads reserves for route pools via Multicall3 and re-validates profit.
// Between scanReserves() and here, ~500ms may have passed (new BSC block at 0.45s Fermi).
// The contract's executeWithCheck reads FRESH reserves — if they differ, it reverts.
// This pre-flight catches stale-reserve false positives BEFORE the expensive eth_call.
//
// REOPTIMIZATION: If the original flash amount yields zero profit with fresh reserves,
// the function probes smaller amounts (ternary search) to find a profitable trade.
// This handles the common case where reserves shifted slightly: the direction is still
// profitable but the optimal amount changed.
func (boe *BSCOnchainExecutor) preFlightCheck(opp *BSCOpportunity, gasPrice *big.Int) (bool, decimal.Decimal) {
	graph := boe.graph.Load()
	if graph == nil {
		return false, decimal.Zero
	}

	// Don't skip preflight for mixed routes with DODO hops.
	// DODO hops are simply excluded from the Multicall3 batch (case 3 in switch below),
	// but V2/V3/Solidly hops in the same route still get fresh reserve checks.
	// Pure-DODO routes fall through to len(calls)==0 → return true.

	// Build Multicall3 calls to read fresh reserves for each hop pool.
	// V2/Solidly: getReserves() — 1 call per hop
	// V3: slot0() + liquidity() — 2 calls per hop
	sGetReserves := []byte{0x09, 0x02, 0xf1, 0xac}  // getReserves()
	sSlot0 := []byte{0x38, 0x50, 0xc7, 0xbd}        // slot0()
	sLiquidity := []byte{0x1a, 0x68, 0x65, 0x02}    // liquidity()
	sBaseReserve := []byte{0x7d, 0x72, 0x15, 0x04}  // _BASE_RESERVE_()
	sQuoteReserve := []byte{0xbb, 0xf5, 0xce, 0x78} // _QUOTE_RESERVE_()

	type callMeta struct {
		hopIdx   int
		callType string // "v2", "v3_slot0", "v3_liq", "dodo_base", "dodo_quote"
	}

	calls := make([]evm.Multicall3Call, 0, len(opp.Steps)*2)
	metas := make([]callMeta, 0, len(opp.Steps)*2)

	for i, step := range opp.Steps {
		switch step.PoolType {
		case 0, 2: // V2 / Solidly
			calls = append(calls, evm.Multicall3Call{
				Target: step.Pool, AllowFailure: true, CallData: sGetReserves,
			})
			metas = append(metas, callMeta{i, "v2"})
		case 1: // V3
			calls = append(calls,
				evm.Multicall3Call{Target: step.Pool, AllowFailure: true, CallData: sSlot0},
				evm.Multicall3Call{Target: step.Pool, AllowFailure: true, CallData: sLiquidity},
			)
			metas = append(metas, callMeta{i, "v3_slot0"}, callMeta{i, "v3_liq"})
		case 3: // DODO — read _BASE_RESERVE_() + _QUOTE_RESERVE_()
			calls = append(calls,
				evm.Multicall3Call{Target: step.Pool, AllowFailure: true, CallData: sBaseReserve},
				evm.Multicall3Call{Target: step.Pool, AllowFailure: true, CallData: sQuoteReserve},
			)
			metas = append(metas, callMeta{i, "dodo_base"}, callMeta{i, "dodo_quote"})
		}
	}

	if len(calls) == 0 {
		return true, opp.ProfitUSD
	}

	ctx, cancel := context.WithTimeout(boe.ctx, 2*time.Second)
	defer cancel()

	results, err := evm.Multicall3Aggregate(ctx, boe.evmClient, calls, 200)
	if err != nil {
		logger.Debug("[BSC] preflight: Multicall3 failed", logger.Err(err))
		return false, decimal.Zero
	}

	// Parse fresh reserves per hop
	hops := make([]preFlightHopReserve, len(opp.Steps))

	type v3Partial struct {
		sqrtPrice *big.Int
		tick      int32
	}
	v3Parts := make(map[int]v3Partial)

	for ci, meta := range metas {
		if ci >= len(results) || !results[ci].Success || len(results[ci].ReturnData) == 0 {
			continue
		}
		data := results[ci].ReturnData

		switch meta.callType {
		case "v2":
			if len(data) >= 64 {
				r0 := new(big.Int).SetBytes(data[0:32])
				r1 := new(big.Int).SetBytes(data[32:64])
				if r0.Sign() > 0 && r1.Sign() > 0 {
					hops[meta.hopIdx].reserve0 = r0
					hops[meta.hopIdx].reserve1 = r1
					hops[meta.hopIdx].ok = true
				}
			}
		case "v3_slot0":
			if len(data) >= 64 {
				sqrtPrice := new(big.Int).SetBytes(data[0:32])
				tickBig := new(big.Int).SetBytes(data[32:64])
				// Tick is signed — handle two's complement
				if len(data) >= 33 && data[32]&0x80 != 0 {
					max256 := new(big.Int).Lsh(big.NewInt(1), 256)
					tickBig.Sub(tickBig, max256)
				}
				tick := int32(tickBig.Int64())
				if sqrtPrice.Sign() > 0 {
					v3Parts[meta.hopIdx] = v3Partial{sqrtPrice, tick}
				}
			}
		case "v3_liq":
			if len(data) >= 32 {
				liq := new(big.Int).SetBytes(data[0:32])
				if p, found := v3Parts[meta.hopIdx]; found {
					hops[meta.hopIdx].sqrtPriceX96 = p.sqrtPrice
					hops[meta.hopIdx].tick = p.tick
					hops[meta.hopIdx].liquidity = liq
					hops[meta.hopIdx].ok = true
				}
			}
		case "dodo_base": // P2-22
			if len(data) >= 32 {
				hops[meta.hopIdx].dodoBase = new(big.Int).SetBytes(data[0:32])
			}
		case "dodo_quote": // P2-22
			if len(data) >= 32 {
				hops[meta.hopIdx].dodoQuote = new(big.Int).SetBytes(data[0:32])
				// Mark ok when we have both base and quote
				if hops[meta.hopIdx].dodoBase != nil && hops[meta.hopIdx].dodoBase.Sign() > 0 &&
					hops[meta.hopIdx].dodoQuote.Sign() > 0 {
					hops[meta.hopIdx].ok = true
				}
			}
		}
	}

	// Verify all hops have fresh reserves
	for i := range opp.Steps {
		if !hops[i].ok {
			logger.Debug("[BSC] preflight: fresh reserve read failed",
				logger.Int("hop", i),
				logger.String("pool", opp.Steps[i].Pool.Hex()[:18]),
				logger.Int("type", int(opp.Steps[i].PoolType)),
			)
			return false, decimal.Zero
		}
	}

	gasCostBNB := new(big.Int).Mul(big.NewInt(int64(opp.GasEstimate)), gasPrice)
	gasCostUSD := graph.weiToUSD(gasCostBNB, bscWBNB)

	// Try the original flash amount first
	netProfitUSD := boe.simulateRouteWithReserves(graph, opp, hops, opp.FlashAmount, gasCostUSD)
	if netProfitUSD.GreaterThan(boe.minProfitUSD) {
		return true, netProfitUSD
	}

	// REOPTIMIZATION: Original amount failed with fresh reserves. The route direction
	// may still be profitable but at a different amount. Probe smaller amounts using
	// binary search to find the sweet spot. This handles the common case where reserves
	// shifted slightly between scanReserves and now (BSC Fermi 0.45s blocks).
	origAmount := opp.FlashAmount
	// Probe: 50%, 25%, 75% of original amount
	probeFactors := []int64{50, 25, 75}
	bestProfit := netProfitUSD
	bestAmount := origAmount

	for _, pct := range probeFactors {
		probeAmount := new(big.Int).Mul(origAmount, big.NewInt(pct))
		probeAmount.Div(probeAmount, big.NewInt(100))
		if probeAmount.Sign() <= 0 {
			continue
		}
		pf := boe.simulateRouteWithReserves(graph, opp, hops, probeAmount, gasCostUSD)
		if pf.GreaterThan(bestProfit) {
			bestProfit = pf
			bestAmount = new(big.Int).Set(probeAmount)
		}
	}

	// If any probed amount is profitable, refine with ternary search
	if bestProfit.GreaterThan(boe.minProfitUSD) && bestAmount.Cmp(origAmount) != 0 {
		// Ternary search around best found amount (±30%)
		lo := new(big.Int).Mul(bestAmount, big.NewInt(70))
		lo.Div(lo, big.NewInt(100))
		hi := new(big.Int).Mul(bestAmount, big.NewInt(130))
		hi.Div(hi, big.NewInt(100))
		// Cap hi to original amount
		if hi.Cmp(origAmount) > 0 {
			hi.Set(origAmount)
		}

		for iter := 0; iter < 8; iter++ {
			diff := new(big.Int).Sub(hi, lo)
			if diff.Cmp(big.NewInt(1000)) < 0 { // convergence threshold
				break
			}
			third := new(big.Int).Div(diff, big.NewInt(3))
			m1 := new(big.Int).Add(lo, third)
			m2 := new(big.Int).Sub(hi, third)

			p1 := boe.simulateRouteWithReserves(graph, opp, hops, m1, gasCostUSD)
			p2 := boe.simulateRouteWithReserves(graph, opp, hops, m2, gasCostUSD)

			if p1.LessThan(p2) {
				lo.Set(m1)
				if p2.GreaterThan(bestProfit) {
					bestProfit = p2
					bestAmount = new(big.Int).Set(m2)
				}
			} else {
				hi.Set(m2)
				if p1.GreaterThan(bestProfit) {
					bestProfit = p1
					bestAmount = new(big.Int).Set(m1)
				}
			}
		}
	}

	if bestProfit.GreaterThan(boe.minProfitUSD) {
		// Update opp with reoptimized flash amount
		opp.FlashAmount = bestAmount
		// Recalculate flash fee proportionally
		if opp.FlashFee != nil && opp.FlashFee.Sign() > 0 && origAmount.Sign() > 0 {
			opp.FlashFee = new(big.Int).Mul(opp.FlashFee, bestAmount)
			opp.FlashFee.Div(opp.FlashFee, origAmount)
		}
		logger.Info("[BSC] preflight REOPTIMIZED — found profit at adjusted amount",
			logger.String("route", opp.Route),
			logger.String("orig_amount", origAmount.String()),
			logger.String("new_amount", bestAmount.String()),
			logger.String("profit_usd", bestProfit.StringFixed(2)),
		)
		return true, bestProfit
	}

	return false, bestProfit
}

// simulateRouteWithReserves simulates a route hop-by-hop using pre-fetched fresh reserves.
// Returns net profit in USD after gas costs, or zero/negative if unprofitable.
func (boe *BSCOnchainExecutor) simulateRouteWithReserves(
	graph *BSCGraph,
	opp *BSCOpportunity,
	hops []preFlightHopReserve,
	flashAmount *big.Int,
	gasCostUSD decimal.Decimal,
) decimal.Decimal {
	currentAmount := new(big.Int).Set(flashAmount)

	for i, step := range opp.Steps {
		hr := hops[i]
		var out *big.Int

		switch step.PoolType {
		case 0, 2: // V2 / Solidly
			var reserveIn, reserveOut *big.Int
			if step.ZeroForOne {
				reserveIn = hr.reserve0
				reserveOut = hr.reserve1
			} else {
				reserveIn = hr.reserve1
				reserveOut = hr.reserve0
			}
			if reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
				return decimal.Zero
			}
			feeBps := step.Fee.Int64()
			feeFactor := int64(10000) - feeBps
			amountInWithFee := new(big.Int).Mul(currentAmount, big.NewInt(feeFactor))
			numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
			denominator := new(big.Int).Add(
				new(big.Int).Mul(reserveIn, big.NewInt(10000)),
				amountInWithFee,
			)
			if denominator.Sign() <= 0 {
				return decimal.Zero
			}
			out = new(big.Int).Div(numerator, denominator)

		case 1: // V3
			tempRes := &OnchainReserveData{
				SqrtPriceX96: hr.sqrtPriceX96,
				Tick:         hr.tick,
				Liquidity:    hr.liquidity,
			}
			tempPool := &OnchainPoolInfo{
				PoolType: 1,
				Fee:      uint32(step.Fee.Uint64()),
			}
			out = graph.simulateV3Swap(currentAmount, tempRes, tempPool, step.ZeroForOne)

		case 3: // DODO — use fresh base/quote reserves
			if hr.dodoBase == nil || hr.dodoQuote == nil ||
				hr.dodoBase.Sign() <= 0 || hr.dodoQuote.Sign() <= 0 {
				return decimal.Zero
			}
			tempRes := &OnchainReserveData{
				ReserveX: hr.dodoBase,
				ReserveY: hr.dodoQuote,
			}
			// Copy DODOi and DODOk from cached reserves (preflight only refreshes base/quote)
			boe.reservesMu.RLock()
			if ridx, found := boe.reserveAddrToIdx[step.Pool]; found && int(ridx) < len(boe.reserves) {
				tempRes.DODOi = boe.reserves[ridx].DODOi
				tempRes.DODOk = boe.reserves[ridx].DODOk
			}
			boe.reservesMu.RUnlock()
			tempPool := &OnchainPoolInfo{
				PoolType: 3,
				Fee:      uint32(step.Fee.Uint64()),
			}
			out = graph.simulateDODOSwap(currentAmount, tempRes, tempPool, step.ZeroForOne)
		}

		if out == nil || out.Sign() <= 0 {
			return decimal.Zero
		}
		currentAmount = out
	}

	if currentAmount.Cmp(flashAmount) <= 0 {
		return decimal.Zero
	}
	rawProfit := new(big.Int).Sub(currentAmount, flashAmount)

	// Proportional flash fee
	if opp.FlashFee != nil && opp.FlashFee.Sign() > 0 && opp.FlashAmount.Sign() > 0 {
		fee := new(big.Int).Mul(opp.FlashFee, flashAmount)
		fee.Div(fee, opp.FlashAmount)
		rawProfit.Sub(rawProfit, fee)
	}
	if rawProfit.Sign() <= 0 {
		return decimal.Zero
	}

	profitUSD := graph.tokenAmountToUSD(opp.FlashToken, rawProfit)
	return profitUSD.Sub(gasCostUSD)
}

// executeOpportunity sends the arbitrage transaction.
func (boe *BSCOnchainExecutor) executeOpportunity(opp *BSCOpportunity, blockNum uint64, gasPrice *big.Int) {
	// De-duplicate rapid eth_call attempts: skip if same route attempted within 3 seconds.
	// Prevents 5 failures in 2s that escalate cooldown from 20 → 2000 blocks.
	if lastAttempt, ok := boe.lastExecAttempt.Load(opp.Route); ok {
		if time.Since(lastAttempt.(time.Time)) < 3*time.Second {
			return
		}
	}
	boe.lastExecAttempt.Store(opp.Route, time.Now())
	// Periodic cleanup of stale entries (every 1000 stores)
	if boe.lastExecAttemptCount.Add(1)%1000 == 0 {
		cutoff := time.Now().Add(-60 * time.Second)
		boe.lastExecAttempt.Range(func(key, value any) bool {
			if value.(time.Time).Before(cutoff) {
				boe.lastExecAttempt.Delete(key)
			}
			return true
		})
	}

	boe.totalExecs.Add(1)

	if boe.wallet == nil {
		logger.Warn("[BSC] No wallet configured, skipping execution")
		return
	}

	// Quick blacklist check: reject routes containing temp/perm blacklisted tokens
	// before expensive eth_call. Graph rebuild is async — this catches the gap.
	{
		bl := boe.getBlacklistSnapshot()
		if len(bl) > 0 {
			segments := strings.Split(opp.Route, "->")
			for _, seg := range segments {
				if common.IsHexAddress(seg) || strings.HasPrefix(seg, "0x") {
					if _, banned := bl[common.HexToAddress(seg)]; banned {
						return
					}
				}
			}
		}
	}

	// Circuit breaker — skip execution if too many consecutive on-chain reverts
	if boe.cbIsOpen() {
		logger.Warn("[BSC] Circuit breaker OPEN — skipping execution",
			logger.String("route", opp.Route),
			logger.String("profit_usd", opp.ProfitUSD.String()),
		)
		return
	}

	// Pending TX guard — skip if another TX is in flight
	if boe.isPendingTxActive(blockNum) {
		logger.Debug("[BSC] Skipping execution — pending TX active",
			logger.String("route", opp.Route),
		)
		return
	}

	// Skip micro-profits: graph_profit < $0.10 never survives reserve drift on BSC Fermi.
	if opp.ProfitUSD.LessThan(decimal.NewFromFloat(0.10)) {
		return
	}

	// BLOCK-SCAN PATH: Skip preflight, go directly to eth_call (executeWithCheck).
	// Reason: preflight adds ~300ms Multicall3 round-trip. On BSC Fermi (0.45s blocks),
	// this delay guarantees V3 reserves change, causing 99.7% false rejections.
	// eth_call reads on-chain reserves ATOMICALLY in the current block — it IS the
	// ground truth. For block-scan path, graph reserves are only ~100ms old.
	// Preflight is kept for the detector path (ExecuteDetectorOpportunity) where
	// opportunities are 500ms+ old and stale-check has value.
	logger.Info("[BSC] block-scan: skipping preflight, direct eth_call",
		logger.String("route", opp.Route),
		logger.String("graph_profit_usd", opp.ProfitUSD.StringFixed(2)),
		logger.Uint64("block", blockNum),
	)

	// Single-phase execution: executeWithCheck simulation (eth_call)
	// Skips separate simulateRoute (view-only, misses fee-on-transfer tokens).
	// executeWithCheck does REAL token transfers in simulation, catching all edge cases.
	execSteps := make([]DirectSwapStepParam, len(opp.Steps))
	for i, s := range opp.Steps {
		execSteps[i] = DirectSwapStepParam{
			Pool:         s.Pool,
			PoolType:     s.PoolType,
			ZeroForOne:   s.ZeroForOne,
			Fee:          new(big.Int).Set(s.Fee),
			AmountOutMin: big.NewInt(0),
		}
	}

	// Diagnostic: log pool details for every eth_call simulation
	if len(opp.Steps) > 0 {
		var stepInfo []string
		for i, s := range opp.Steps {
			stepInfo = append(stepInfo, fmt.Sprintf("hop%d:pool=%s,type=%d,z4o=%v,fee=%s",
				i, s.Pool.Hex(), s.PoolType, s.ZeroForOne, s.Fee.String()))
		}
		logger.Info("[BSC] eth_call sim steps",
			logger.String("route", opp.Route),
			logger.String("steps", strings.Join(stepInfo, " | ")),
			logger.String("flash", opp.FlashAmount.String()),
			logger.String("strategy", opp.StrategyType),
		)
	}

	// Mempool backrun: simulate with state overrides FIRST.
	// The arb is profitable only AFTER victim's swap (still pending).
	// Standard eth_call simulates current state (no victim) → always reverts.
	// Solution: override victim V2 pool's slot 8 with post-victim reserves,
	// then call simulateRoute (view). This verifies route math without sending TX.
	// IPC eth_call takes ~3ms — negligible vs 3s block time.
	if opp.StrategyType == "backrun" || opp.StrategyType == "crossdex_backrun" {
		// Check if victim TX is still pending. If already confirmed, reserves have changed — skip.
		if opp.VictimTxHash != (common.Hash{}) {
			pool := boe.evmClient.GetPool()
			if pool != nil {
				rpcClient, rpcErr := pool.GetRPCClient()
				if rpcErr == nil {
					var receipt json.RawMessage
					ctx2, cancel2 := context.WithTimeout(boe.ctx, 1*time.Second)
					err2 := rpcClient.CallContext(ctx2, &receipt, "eth_getTransactionReceipt", opp.VictimTxHash)
					cancel2()
					if err2 == nil && receipt != nil && string(receipt) != "null" {
						logger.Info("[BSC] Victim TX already confirmed, skipping backrun",
							logger.String("route", opp.Route),
							logger.String("victim_tx", opp.VictimTxHash.Hex()),
						)
						return
					}
				}
			}
		}

		// State-override simulation: verifies the route is profitable at post-victim state
		simOK, simFinalAmt, simErr := boe.simulateBackrunWithOverrides(opp, execSteps)
		var simProfit *big.Int
		if simErr != nil {
			errStr := simErr.Error()
			if strings.Contains(errStr, "execution reverted") || strings.Contains(errStr, "revert") {
				// Contract reverted → route is definitely bad → don't send
				logger.Info("[BSC] Backrun sim REVERTED, skipping TX",
					logger.String("route", opp.Route),
					logger.String("expected_profit_usd", opp.ProfitUSD.String()),
					logger.String("error", errStr),
				)
				return
			}
			// Other error (timeout, network) → skip TX (don't waste gas on uncertain outcome)
			logger.Warn("[BSC] Backrun sim error, skipping TX",
				logger.String("route", opp.Route),
				logger.Err(simErr),
			)
			return
		} else if !simOK {
			// Simulation completed but no profit → don't waste gas
			simFinalStr := "0"
			if simFinalAmt != nil {
				simFinalStr = simFinalAmt.String()
			}
			logger.Info("[BSC] Backrun sim shows no profit, skipping TX",
				logger.String("route", opp.Route),
				logger.String("flash_amount", opp.FlashAmount.String()),
				logger.String("sim_final", simFinalStr),
				logger.String("expected_profit_usd", opp.ProfitUSD.String()),
			)
			return
		} else if simFinalAmt != nil {
			simProfit = new(big.Int).Sub(simFinalAmt, opp.FlashAmount)
		}

		// Gas profitability check: ensure sim profit covers TX gas cost
		txGasPrice := gasPrice
		if txGasPrice == nil || txGasPrice.Sign() <= 0 {
			txGasPrice = boe.maxGasPrice
		}
		if txGasPrice.Cmp(boe.maxGasPrice) > 0 {
			txGasPrice = boe.maxGasPrice
		}

		gasLimit := opp.GasEstimate * 6 / 5
		if gasLimit < opp.GasEstimate+100_000 {
			gasLimit = opp.GasEstimate + 100_000
		}

		// Convert sim profit to USD
		var simProfitUSD decimal.Decimal
		if simProfit != nil && simProfit.Sign() > 0 {
			if g := boe.graph.Load(); g != nil {
				simProfitUSD = g.tokenAmountToUSD(opp.FlashToken, simProfit)
			}
		}

		// Compute gas cost in USD
		gasCostWei := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), txGasPrice)
		bnbPrice := boe.getBNBPriceOrCached()
		gasCostUSD := decimal.NewFromBigInt(gasCostWei, -18).Mul(bnbPrice)

		netProfitUSD := simProfitUSD.Sub(gasCostUSD)
		if netProfitUSD.LessThan(boe.minProfitUSD) {
			logger.Info("[BSC] Backrun sim PASSED but profit < gas, skipping TX",
				logger.String("route", opp.Route),
				logger.String("sim_profit_usd", simProfitUSD.StringFixed(4)),
				logger.String("gas_cost_usd", gasCostUSD.StringFixed(4)),
				logger.String("net_profit_usd", netProfitUSD.StringFixed(4)),
				logger.String("min_profit_usd", boe.minProfitUSD.String()),
			)
			return
		}

		logger.Info("[BSC] Backrun override-sim PASSED, profitable",
			logger.String("route", opp.Route),
			logger.String("sim_profit_usd", simProfitUSD.StringFixed(4)),
			logger.String("gas_cost_usd", gasCostUSD.StringFixed(4)),
			logger.String("net_profit_usd", netProfitUSD.StringFixed(4)),
			logger.Int("overrides", len(opp.VictimOverrides)),
		)

		// Use simulated profit for minProfit (50% buffer for MEV protection)
		// Falls back to ExpectedProfit if sim didn't return amount
		profitForMin := opp.ExpectedProfit
		if simProfit != nil && simProfit.Sign() > 0 {
			profitForMin = simProfit
		}
		minProfit := new(big.Int).Div(profitForMin, big.NewInt(2)) // 50% of profit
		if minProfit.Cmp(bscContractMinProfitWei) < 0 {
			minProfit = new(big.Int).Set(bscContractMinProfitWei)
		}

		data, err := boe.contractABI.Pack("executeWithCheck",
			BSCDirectArbParamsInput{
				FlashToken:  opp.FlashToken,
				FlashAmount: opp.FlashAmount,
				Steps:       execSteps,
				MinProfit:   minProfit,
				Deadline:    big.NewInt(int64(time.Now().Add(15 * time.Second).Unix())),
				FlashSource: uint8(opp.FlashSource),
				FlashPool:   opp.FlashPool,
			},
		)
		if err != nil {
			logger.Warn("[BSC] Failed to pack backrun TX", logger.Err(err))
			return
		}

		// CRITICAL: Real-state verification before sending.
		// The override-sim proved the arb exists IF victim's swap happened.
		// Now check if the arb exists in REAL on-chain state (no overrides).
		// If yes → victim already confirmed, send immediately.
		// If no → victim still pending, ordering not guaranteed on BSC → skip.
		// Without this check, we "blindly" send hoping victim lands first — causing reverts.
		{
			contractAddr := boe.contractAddr
			realMsg := ethereum.CallMsg{
				From: boe.wallet.Address(),
				To:   &contractAddr,
				Data: data,
			}
			realCtx, realCancel := context.WithTimeout(boe.ctx, 2*time.Second)
			_, realErr := boe.evmClient.CallContract(realCtx, realMsg)
			realCancel()
			if realErr != nil {
				logger.Info("[BSC] Backrun real-state eth_call FAILED — victim not yet on-chain, skipping TX",
					logger.String("route", opp.Route),
					logger.String("override_profit_usd", netProfitUSD.StringFixed(4)),
					logger.String("error", realErr.Error()),
				)
				boe.monitorEvents.Add(MonitorEvent{
					Time:         time.Now().UTC().Format(time.RFC3339Nano),
					Type:         "sim_fail",
					Chain:        "bsc",
					Route:        opp.Route,
					ProfitUSD:    netProfitUSD.StringFixed(2),
					Reason:       "backrun_victim_not_confirmed",
					BlockNum:     blockNum,
					Hops:         len(opp.Steps),
					Pipeline:     "mempool",
					SimProfitUSD: simProfitUSD.StringFixed(4),
				})
				return
			}
			logger.Info("[BSC] Backrun real-state eth_call PASSED — victim confirmed, sending TX",
				logger.String("route", opp.Route),
				logger.String("net_profit_usd", netProfitUSD.StringFixed(4)),
			)
		}

		// Lock executeMu for entire nonce→sign→send→increment sequence
		boe.executeMu.Lock()
		nonce, err := boe.getLocalNonce(boe.ctx)
		if err != nil {
			boe.executeMu.Unlock()
			logger.Warn("[BSC] Failed to get nonce for backrun", logger.Err(err))
			return
		}

		tx := types.NewTx(&types.LegacyTx{
			Nonce:    nonce,
			GasPrice: txGasPrice,
			Gas:      gasLimit,
			To:       &boe.contractAddr,
			Value:    big.NewInt(0),
			Data:     data,
		})
		signedTx, err := boe.wallet.SignTransaction(tx)
		if err != nil {
			boe.executeMu.Unlock()
			logger.Warn("[BSC] Failed to sign backrun TX", logger.Err(err))
			return
		}

		logger.Info("[BSC] Sending BACKRUN TX (real-state verified)",
			logger.String("route", opp.Route),
			logger.String("net_profit_usd", netProfitUSD.StringFixed(4)),
			logger.String("strategy", opp.StrategyType),
			logger.String("tx_hash", signedTx.Hash().Hex()),
			logger.Uint64("gas_limit", gasLimit),
			logger.String("gas_price", txGasPrice.String()),
		)

		if _, err := boe.evmClient.SendTransaction(boe.ctx, signedTx); err != nil {
			logger.Warn("[BSC] Failed to send backrun TX", logger.Err(err), logger.String("route", opp.Route))
			go boe.resyncLocalNonce(boe.ctx)
			boe.executeMu.Unlock()
			return
		}
		boe.incrementLocalNonce()
		boe.setPendingTx(signedTx.Hash(), nonce, blockNum)
		boe.executeMu.Unlock()

		// removed duplicate totalExecs.Add(1) — already counted at entry
		boe.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "tx_sent",
			Chain:     "bsc",
			Route:     opp.Route,
			ProfitUSD: netProfitUSD.StringFixed(2),
			Reason:    "backrun_sim_verified",
			BlockNum:  blockNum,
			TxHash:    signedTx.Hash().Hex(),
			Hops:      len(opp.Steps),
			Pipeline:  "mempool",
		})

		// Log to debug JSONL
		boe.debugLog(blockNum, opp)
		return
	}

	deadline := big.NewInt(int64(time.Now().Add(15 * time.Second).Unix()))

	// minProfit for simulation — must be >= contract's minProfitWei (1e15 on BSC).
	// We'll check real profit ourselves after decoding simulation result.
	data, err := boe.contractABI.Pack("executeWithCheck",
		BSCDirectArbParamsInput{
			FlashToken:  opp.FlashToken,
			FlashAmount: opp.FlashAmount,
			Steps:       execSteps,
			MinProfit:   bscContractMinProfitWei,
			Deadline:    deadline,
			FlashSource: uint8(opp.FlashSource),
			FlashPool:   opp.FlashPool,
		},
	)
	if err != nil {
		logger.Warn("[BSC] Failed to pack executeWithCheck", logger.Err(err))
		return
	}

	// Simulate full flash loan + swaps via eth_call (free, catches fee-on-transfer)
	// Use a 50% multiplicative gas margin.
	// Complex multi-hop routes can use significantly more gas than estimate.
	simGas := opp.GasEstimate * 3 / 2 // 50% margin
	if simGas < opp.GasEstimate+100_000 {
		simGas = opp.GasEstimate + 100_000 // minimum +100K floor
	}
	simResult, simErr := boe.evmClient.CallContract(boe.ctx, ethereum.CallMsg{
		From: boe.wallet.Address(),
		To:   &boe.contractAddr,
		Data: data,
		Gas:  simGas,
	})

	if simErr != nil {
		errStr := strings.ToLower(simErr.Error())

		// Node infrastructure errors (pruned state) are NOT token problems — skip blacklisting
		if strings.Contains(errStr, "missing trie node") || strings.Contains(errStr, "trie node") {
			return
		}

		// Fast honeypot detection from error patterns.
		// TRANSFER_FAILED, TransferHelper, zero output = confirmed fee-on-transfer.
		// Blacklist immediately instead of waiting for 3 consecutive failures.
		//
		// 0x4e88422a = InsufficientOutput(uint256 actual, uint256 required)
		// When actual=0 (first 32 bytes after selector are all zero), it means
		// the swap returned nothing — fee-on-transfer token ate 100%.
		// TARGET_IS_ZERO = contract require(amountOut > 0) failed — same root cause.
		// Bare revert "execution reverted: 0x" or "execution reverted" (no data) is a
		// strong honeypot signal — inner token transfer reverts without reason.
		isBareRevert := errStr == "execution reverted" ||
			strings.HasSuffix(errStr, "reverted: 0x") ||
			(strings.Contains(errStr, "execution reverted") && !strings.Contains(errStr, "reverted: 0x0") && len(errStr) < 40)

		isFastHoneypot := isBareRevert ||
			strings.Contains(errStr, "transfer_failed") ||
			strings.Contains(errStr, "transferhelper") ||
			strings.Contains(errStr, "pancake: k") ||
			strings.Contains(errStr, "insufficient_output_amount") ||
			strings.Contains(errStr, "zero input") ||
			strings.Contains(errStr, "zero amount") ||
			strings.Contains(errStr, "target_is_zero") ||
			isZeroOutputRevert(simErr)

		// Adaptive route failure with exponential backoff.
		var cooldown uint64
		doBlacklist := false

		if isFastHoneypot {
			// Confirmed honeypot pattern — immediate permanent blacklist.
			boe.addRouteFailFast(opp.Route, blockNum, "honeypot:"+errStr[:min(len(errStr), 60)])
			doBlacklist = true
			cooldown = 0 // permanent
		} else {
			// Generic failure — exponential backoff: 200 → 2000 → permanent
			cooldown, doBlacklist = boe.addRouteFail(opp.Route, blockNum, "exec_revert")
		}

		if doBlacklist {
			// Temp-blacklist non-base tokens in the route (24h TTL).
			// addToTempBlacklist already protects known-good tokens.
			blacklistedAny := false
			segments := strings.Split(opp.Route, "->")
			for _, seg := range segments {
				if common.IsHexAddress(seg) || strings.HasPrefix(seg, "0x") {
					addr := common.HexToAddress(seg)
					boe.addToTempBlacklist(addr, 24*time.Hour, "exec_revert")
					blacklistedAny = true
				}
			}
			// Immediate graph rebuild to remove blacklisted tokens.
			if blacklistedAny {
				go boe.rebuildGraph()
			}
		}
		// Always persist route fail state — survive restarts
		boe.saveRouteFails()

		// Get current fail count for logging
		boe.routeFailsMu.RLock()
		failCount := 0
		if rs, ok := boe.routeFails[opp.Route]; ok {
			failCount = rs.TotalFails
		}
		boe.routeFailsMu.RUnlock()

		// Decode InsufficientOutput(actual, required) for diagnostics
		shortfallPct := ""
		if errStr := simErr.Error(); strings.Contains(errStr, "4e88422a") {
			if idx := strings.Index(errStr, "4e88422a"); idx >= 0 && len(errStr) >= idx+8+128 {
				hexData := errStr[idx+8 : idx+8+128]
				actual := new(big.Int)
				required := new(big.Int)
				actual.SetString(hexData[:64], 16)
				required.SetString(hexData[64:128], 16)
				if required.Sign() > 0 {
					diff := new(big.Int).Sub(required, actual)
					diffPct := new(big.Int).Mul(diff, big.NewInt(10000))
					diffPct.Div(diffPct, required)
					shortfallPct = fmt.Sprintf("%.1f%%", float64(diffPct.Int64())/100.0)
				}
			}
		}

		logger.Warn("[BSC] executeWithCheck simulation failed",
			logger.String("route", opp.Route),
			logger.Err(simErr),
			logger.Uint64("cooldown_blocks", cooldown),
			logger.Int("total_fails", failCount),
			logger.Bool("fast_honeypot", isFastHoneypot),
			logger.String("shortfall", shortfallPct),
			logger.String("graph_profit", opp.ProfitUSD.StringFixed(2)),
		)

		// Do NOT feed sim failures (free eth_call) into circuit breaker.
		// On BSC Fermi (0.45s blocks), reserve staleness causes natural sim reverts —
		// counting them trips the breaker every few minutes, blocking legitimate opportunities.
		// Only real TX reverts (that cost gas) should trip the circuit breaker.

		// Monitor event: exec_revert
		boe.totalReverts.Add(1)
		boe.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "exec_revert",
			Chain:     "bsc",
			Route:     opp.Route,
			ProfitUSD: opp.ProfitUSD.StringFixed(2),
			Reason:    fmt.Sprintf("exec_revert fails=%d fast_hp=%v", failCount, isFastHoneypot),
			BlockNum:  blockNum,
			Hops:      len(opp.Steps),
			Pipeline:  "block_scan",
		})
		emitEval(boe.onchainEvalCh, OnchainEvalEvent{
			Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "bsc",
			Route: opp.Route, Status: "sim_fail", BlockNum: blockNum,
			Reason:         fmt.Sprintf("exec_revert: %s shortfall=%s", simErr.Error()[:min(len(simErr.Error()), 80)], shortfallPct),
			GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
			Pipeline:       "block_scan",
		})
		return
	}

	// Decode executeWithCheck result: returns uint256 profit (in flash token units)
	var realProfit *big.Int
	results, decErr := boe.contractABI.Unpack("executeWithCheck", simResult)
	if decErr == nil && len(results) > 0 {
		if p, ok := results[0].(*big.Int); ok && p != nil {
			realProfit = p
		}
	}
	if realProfit == nil || realProfit.Sign() <= 0 {
		logger.Info("[BSC] executeWithCheck simulation: no profit returned",
			logger.String("route", opp.Route),
		)
		boe.addRouteFail(opp.Route, blockNum, "no_profit_from_executeWithCheck")
		boe.saveRouteFails()

		boe.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "sim_fail",
			Chain:     "bsc",
			Route:     opp.Route,
			ProfitUSD: opp.ProfitUSD.StringFixed(2),
			Reason:    "no_profit_from_executeWithCheck",
			BlockNum:  blockNum,
			Hops:      len(opp.Steps),
			Pipeline:  "block_scan",
		})
		emitEval(boe.onchainEvalCh, OnchainEvalEvent{
			Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "bsc",
			Route: opp.Route, Status: "sim_fail", BlockNum: blockNum,
			Reason: "no_profit_from_executeWithCheck", GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
			Pipeline: "block_scan",
		})
		return
	}

	// Check real profit in USD
	g := boe.graph.Load()
	if g == nil {
		return
	}
	realProfitUSD := g.tokenAmountToUSD(opp.FlashToken, realProfit)
	// use simGas (which includes safety margin) for gas cost estimation
	// instead of the raw GasEstimate. This gives a more conservative (higher) gas cost,
	// preventing execution of trades where gas cost eats into profit.
	// Note: eth_call doesn't return actual gas consumed, so simGas is the best upper bound.
	gasCostBNB := new(big.Int).Mul(big.NewInt(int64(simGas)), gasPrice)
	gasCostUSD := g.weiToUSD(gasCostBNB, bscWBNB)
	realProfitAfterGas := realProfitUSD.Sub(gasCostUSD)
	halfDollar := decimal.RequireFromString("0.5")
	if gasCostUSD.GreaterThan(halfDollar) {
		logger.Debug("[BSC] Gas cost estimate for profit check",
			logger.String("route", opp.Route),
			logger.String("gas_cost_usd", gasCostUSD.String()),
			logger.Uint64("sim_gas", simGas),
			logger.Uint64("raw_estimate", opp.GasEstimate),
		)
	}

	if realProfitAfterGas.LessThan(boe.minProfitUSD) {
		boe.addRouteFail(opp.Route, blockNum, "below_min_profit")
		boe.saveRouteFails()

		logger.Info("[BSC] executeWithCheck sim: profit below min after gas",
			logger.String("route", opp.Route),
			logger.String("profit_usd", realProfitAfterGas.String()),
			logger.String("min_profit_usd", boe.minProfitUSD.String()),
		)

		boe.monitorEvents.Add(MonitorEvent{
			Time:         time.Now().UTC().Format(time.RFC3339Nano),
			Type:         "sim_fail",
			Chain:        "bsc",
			Route:        opp.Route,
			ProfitUSD:    opp.ProfitUSD.StringFixed(2),
			Reason:       fmt.Sprintf("below_min_profit: net=$%s < min=$%s", realProfitAfterGas.StringFixed(2), boe.minProfitUSD.String()),
			BlockNum:     blockNum,
			Hops:         len(opp.Steps),
			Pipeline:     "block_scan",
			SimProfitUSD: realProfitUSD.StringFixed(2),
			GasCostUSD:   gasCostUSD.StringFixed(2),
			NetProfitUSD: realProfitAfterGas.StringFixed(2),
		})
		emitEval(boe.onchainEvalCh, OnchainEvalEvent{
			Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "bsc",
			Route: opp.Route, Status: "sim_fail", BlockNum: blockNum,
			Reason: "below_min_profit", GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
			SimProfitUSD: realProfitUSD.StringFixed(2), GasCostUSD: gasCostUSD.StringFixed(2),
			NetProfitUSD: realProfitAfterGas.StringFixed(2), MinProfitUSD: boe.minProfitUSD.StringFixed(2),
			Pipeline: "block_scan",
		})
		return
	}

	// Reset route fail state on successful simulation
	boe.routeFailsMu.Lock()
	delete(boe.routeFails, opp.Route)
	boe.routeFailsMu.Unlock()

	logger.Info("[BSC] executeWithCheck sim PASSED — REAL profit confirmed (with transfers)",
		logger.String("route", opp.Route),
		logger.String("profit_usd", realProfitAfterGas.String()),
		logger.String("real_profit_wei", realProfit.String()),
		logger.String("flash_amount", opp.FlashAmount.String()),
	)

	// Monitor event: sim_pass
	boe.monitorEvents.Add(MonitorEvent{
		Time:         time.Now().UTC().Format(time.RFC3339Nano),
		Type:         "sim_pass",
		Chain:        "bsc",
		Route:        opp.Route,
		ProfitUSD:    opp.ProfitUSD.StringFixed(2),
		BlockNum:     blockNum,
		Hops:         len(opp.Steps),
		Pipeline:     "block_scan",
		SimProfitUSD: realProfitUSD.StringFixed(2),
		GasCostUSD:   gasCostUSD.StringFixed(2),
		NetProfitUSD: realProfitAfterGas.StringFixed(2),
	})
	emitEval(boe.onchainEvalCh, OnchainEvalEvent{
		Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "bsc",
		Route: opp.Route, Status: "sim_pass", BlockNum: blockNum,
		GraphProfitUSD: opp.ProfitUSD.StringFixed(2), SimProfitUSD: realProfitUSD.StringFixed(2),
		GasCostUSD: gasCostUSD.StringFixed(2), NetProfitUSD: realProfitAfterGas.StringFixed(2),
		MinProfitUSD: boe.minProfitUSD.StringFixed(2),
		Pipeline:     "block_scan",
	})

	// Now rebuild executeWithCheck with real minProfit for the actual TX
	// minProfit = 50% of confirmed profit (allows for 1-block price movement)
	minProfit := new(big.Int).Div(realProfit, big.NewInt(2))
	if minProfit.Cmp(bscContractMinProfitWei) < 0 {
		minProfit = new(big.Int).Set(bscContractMinProfitWei)
	}

	data, err = boe.contractABI.Pack("executeWithCheck",
		BSCDirectArbParamsInput{
			FlashToken:  opp.FlashToken,
			FlashAmount: opp.FlashAmount,
			Steps:       execSteps,
			MinProfit:   minProfit,
			Deadline:    big.NewInt(int64(time.Now().Add(15 * time.Second).Unix())),
			FlashSource: uint8(opp.FlashSource),
			FlashPool:   opp.FlashPool,
		},
	)
	if err != nil {
		logger.Warn("[BSC] Failed to re-pack executeWithCheck for TX", logger.Err(err))
		return
	}

	// Lock executeMu for entire nonce→sign→send→increment sequence
	boe.executeMu.Lock()
	nonce, err := boe.getLocalNonce(boe.ctx)
	if err != nil {
		boe.executeMu.Unlock()
		logger.Warn("[BSC] Failed to get nonce", logger.Err(err))
		return
	}

	// 20% multiplicative margin.
	// Multi-hop routes through complex pools (V3, Solidly) can exceed +50K easily.
	gasLimit := opp.GasEstimate * 6 / 5 // 20% margin
	if gasLimit < opp.GasEstimate+100_000 {
		gasLimit = opp.GasEstimate + 100_000 // minimum +100K floor
	}
	var tx *types.Transaction

	// BSC uses legacy transactions by default.
	// While BSC technically supports EIP-1559 (BEP-95), most validators
	// and infrastructure still prefer legacy tx format. Using legacy
	// avoids compatibility issues with BSC-specific validators/nodes.
	// GasPrice = min(gasPrice from block, maxGasPrice from config).
	txGasPrice := boe.maxGasPrice
	if gasPrice != nil && gasPrice.Sign() > 0 && gasPrice.Cmp(boe.maxGasPrice) < 0 {
		txGasPrice = gasPrice
	}
	// Adaptive gas tip — boost gas price for high-profit trades
	// to ensure priority inclusion during congestion.
	// $5+: +10%, $20+: +20%, $50+: +30%
	if opp.ProfitUSD.GreaterThanOrEqual(decimal.NewFromInt(50)) {
		txGasPrice = new(big.Int).Mul(txGasPrice, big.NewInt(130))
		txGasPrice.Div(txGasPrice, big.NewInt(100))
	} else if opp.ProfitUSD.GreaterThanOrEqual(decimal.NewFromInt(20)) {
		txGasPrice = new(big.Int).Mul(txGasPrice, big.NewInt(120))
		txGasPrice.Div(txGasPrice, big.NewInt(100))
	} else if opp.ProfitUSD.GreaterThanOrEqual(decimal.NewFromInt(5)) {
		txGasPrice = new(big.Int).Mul(txGasPrice, big.NewInt(110))
		txGasPrice.Div(txGasPrice, big.NewInt(100))
	}
	// Cap at maxGasPrice
	if txGasPrice.Cmp(boe.maxGasPrice) > 0 {
		txGasPrice = new(big.Int).Set(boe.maxGasPrice)
	}
	tx = types.NewTx(&types.LegacyTx{
		Nonce:    nonce,
		GasPrice: txGasPrice,
		Gas:      gasLimit,
		To:       &boe.contractAddr,
		Value:    big.NewInt(0),
		Data:     data,
	})

	signedTx, err := boe.wallet.SignTransaction(tx)
	if err != nil {
		boe.executeMu.Unlock()
		logger.Warn("[BSC] Failed to sign tx",
			logger.Err(err),
			logger.String("route", opp.Route),
		)
		return
	}

	// Anti-MEV strategy selection before TX submission.
	// For large trades or high MEV risk, route through private RPC (48.club).
	// Use graph.tokenAmountToUSD for correct flash→USD conversion.
	// Was: always dividing by 10^18 and multiplying by BNB price (wrong for USDC/BTCB/etc).
	var flashAmountUSD decimal.Decimal
	if g := boe.graph.Load(); g != nil {
		flashAmountUSD = g.tokenAmountToUSD(opp.FlashToken, opp.FlashAmount)
	}
	if flashAmountUSD.IsZero() {
		// Fallback: use BNB price (most BSC flash loans are WBNB)
		bnbPrice := boe.getBNBPriceOrCached()
		flashAmountUSD = decimal.NewFromBigInt(opp.FlashAmount, -18).Mul(bnbPrice)
	}
	tradeAmountUSD := opp.ProfitUSD.Add(flashAmountUSD)
	strategy := SelectAntiMevStrategy(decimal.Zero, tradeAmountUSD, "bsc")

	var txHash common.Hash
	switch strategy {
	case StrategyPrivateRPC, StrategyCommitReveal:
		// Route through BSC private RPC (48.club)
		txHash, err = boe.sendViaPrivateRelay(boe.ctx, signedTx)
		if err != nil {
			logger.Warn("[BSC] Private relay failed, falling back to direct",
				logger.Err(err),
				logger.String("route", opp.Route),
			)
			// Fallback to direct for small trades only
			if opp.ProfitUSD.LessThan(decimal.NewFromInt(100)) {
				txHash, err = boe.evmClient.SendTransaction(boe.ctx, signedTx)
			}
		}
	default:
		// Direct submission via IPC/RPC
		txHash, err = boe.evmClient.SendTransaction(boe.ctx, signedTx)
	}
	if err != nil {
		logger.Warn("[BSC] Failed to send tx",
			logger.Err(err),
			logger.String("route", opp.Route),
			logger.String("strategy", strategy.String()),
		)
		// immediately invalidate nonce to prevent race condition
		// before async resync, so no other goroutine uses the stale value.
		boe.localNonceMu.Lock()
		boe.localNonceValid = false
		boe.localNonceMu.Unlock()
		// On send failure: resync nonce from RPC
		boe.resyncLocalNonce(boe.ctx)
		boe.executeMu.Unlock()
		return
	}

	// Increment local nonce on success
	boe.incrementLocalNonce()
	boe.setPendingTx(txHash, nonce, blockNum)
	boe.executeMu.Unlock()

	logger.Info("[BSC] TX sent",
		logger.String("tx_hash", txHash.Hex()),
		logger.String("route", opp.Route),
		logger.String("profit_usd", opp.ProfitUSD.String()),
		logger.Uint64("block", blockNum),
		logger.Uint64("nonce", nonce),
	)

	// Monitor event: tx_sent
	boe.monitorEvents.Add(MonitorEvent{
		Time:      time.Now().UTC().Format(time.RFC3339Nano),
		Type:      "tx_sent",
		Chain:     "bsc",
		Route:     opp.Route,
		ProfitUSD: opp.ProfitUSD.StringFixed(2),
		BlockNum:  blockNum,
		TxHash:    txHash.Hex(),
		Hops:      len(opp.Steps),
		Pipeline:  "block_scan",
	})
	emitEval(boe.onchainEvalCh, OnchainEvalEvent{
		Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "bsc",
		Route: opp.Route, Status: "tx_sent", BlockNum: blockNum,
		Reason: txHash.Hex(), GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
		Pipeline: "block_scan",
	})

	// Save pending TX to file for recovery on restart
	boe.savePendingTx(txHash)

	// Track receipt in background
	go boe.trackReceipt(txHash, opp, blockNum)
}

// trackReceipt monitors a pending transaction and logs the result.
func (boe *BSCOnchainExecutor) trackReceipt(txHash common.Hash, opp *BSCOpportunity, blockNum uint64) {
	defer boe.clearPendingTx() // clear pending TX when receipt tracking completes

	// 90s timeout — BSC can have delayed inclusion during congestion
	ctx, cancel := context.WithTimeout(boe.ctx, 90*time.Second)
	defer cancel()

	receipt, err := boe.evmClient.WaitForReceipt(ctx, txHash, 90*time.Second)
	if err != nil {
		logger.Warn("[BSC] Failed to get receipt",
			logger.String("tx_hash", txHash.Hex()),
			logger.Err(err),
		)
		// Resync nonce after receipt timeout
		boe.resyncLocalNonce(boe.ctx)
		return
	}

	// Remove from pending TX file after receipt confirmed
	boe.removePendingTx(txHash)

	if receipt.Status == types.ReceiptStatusSuccessful {
		// post-execution profit validation.
		// Calculate actual gas cost from receipt and compare expected vs actual.
		var actualGasCostUSD, actualProfitAfterGas decimal.Decimal
		effectiveGasPrice := receipt.EffectiveGasPrice
		if effectiveGasPrice == nil || effectiveGasPrice.Sign() == 0 {
			effectiveGasPrice = boe.maxGasPrice
		}
		if effectiveGasPrice != nil && effectiveGasPrice.Sign() > 0 {
			actualGasCostBNB := new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), effectiveGasPrice)
			if g := boe.graph.Load(); g != nil {
				actualGasCostUSD = g.weiToUSD(actualGasCostBNB, bscWBNB)
				actualProfitAfterGas = opp.ProfitUSD.Sub(actualGasCostUSD)
			}
		}

		// Parse TradeExecuted event for REAL on-chain profit (not graph estimate).
		// event TradeExecuted(uint256 indexed tradeId, address flashToken, uint256 flashAmount, uint256 profit, uint8 hops, uint256 gasUsed)
		tradeExecTopic := common.HexToHash("0xf64c5d356a58a7154ae8d2b66a86879131ba6bb4166144ae1fb764bdd28bc630")
		var realProfitWei *big.Int
		var realProfitUSD decimal.Decimal
		for _, log := range receipt.Logs {
			if log.Address == boe.contractAddr && len(log.Topics) >= 2 && log.Topics[0] == tradeExecTopic {
				// Non-indexed params: flashToken(address), flashAmount(uint256), profit(uint256), hops(uint8), gasUsed(uint256)
				if len(log.Data) >= 128 { // at least 4 words
					realProfitWei = new(big.Int).SetBytes(log.Data[64:96]) // 3rd word = profit
					if g := boe.graph.Load(); g != nil {
						flashToken := common.BytesToAddress(log.Data[0:32])
						realProfitUSD = g.tokenAmountToUSD(flashToken, realProfitWei)
					}
				}
				break
			}
		}

		realProfitStr := "N/A"
		realProfitUSDStr := "N/A"
		if realProfitWei != nil {
			realProfitStr = realProfitWei.String()
			realProfitUSDStr = realProfitUSD.StringFixed(4)
		}

		logger.Info("[BSC] TX SUCCESS — EXECUTION RESULT",
			logger.String("tx_hash", txHash.Hex()),
			logger.String("route", opp.Route),
			logger.String("expected_profit_usd", opp.ProfitUSD.String()),
			logger.String("real_profit_wei", realProfitStr),
			logger.String("real_profit_usd", realProfitUSDStr),
			logger.String("actual_gas_cost_usd", actualGasCostUSD.String()),
			logger.String("profit_after_actual_gas", actualProfitAfterGas.String()),
			logger.Uint64("gas_used", receipt.GasUsed),
			logger.Uint64("gas_estimated", opp.GasEstimate),
			logger.Uint64("block", receipt.BlockNumber.Uint64()),
		)

		// Warn if actual gas significantly differs from estimate
		if opp.GasEstimate > 0 && receipt.GasUsed > opp.GasEstimate*3/2 {
			logger.Warn("[BSC] Actual gas used significantly exceeds estimate",
				logger.String("tx_hash", txHash.Hex()),
				logger.Uint64("gas_used", receipt.GasUsed),
				logger.Uint64("gas_estimated", opp.GasEstimate),
				logger.String("route", opp.Route),
			)
		}

		// Update gas limit cache
		boe.gasLimitCacheMu.Lock()
		boe.gasLimitCache[opp.Route] = gasLimitCacheEntry{
			gasLimit:  receipt.GasUsed + receipt.GasUsed/10, // +10% safety
			updatedAt: time.Now(),
		}
		boe.gasLimitCacheMu.Unlock()

		// Circuit breaker — reset consecutive fails on success
		boe.cbRecordSuccess()

		// Publish result to frontend via WS
		boe.publishExecutionResult(opp, txHash, opp.ExpectedProfit, receipt.BlockNumber.Uint64(), uint8(opp.FlashSource))
	} else {
		logger.Warn("[BSC] TX REVERTED",
			logger.String("tx_hash", txHash.Hex()),
			logger.String("route", opp.Route),
			logger.Uint64("gas_used", receipt.GasUsed),
		)
		boe.totalReverts.Add(1)

		// Circuit breaker — record failure
		boe.cbRecordFail()

		// adaptive route fail for tx revert
		boe.addRouteFail(opp.Route, blockNum, "tx_revert")

		// Publish reverted result to frontend
		boe.publishRevertedResult(opp, txHash, receipt.BlockNumber.Uint64(), receipt.GasUsed)
	}
}

//  MONITOR STATS (real-time execution monitor)

// GetMonitorStats returns current monitor stats for WS broadcast.
// OnchainEvalChan returns the channel for receiving on-chain evaluation events.
func (boe *BSCOnchainExecutor) OnchainEvalChan() <-chan OnchainEvalEvent {
	return boe.onchainEvalCh
}

func (boe *BSCOnchainExecutor) GetMonitorStats() *ChainMonitorStats {
	stats := &ChainMonitorStats{
		Chain:     "bsc",
		Enabled:   true,
		BlockNum:  boe.lastBlock.Load(),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),

		TotalScans:     boe.totalScans.Load(),
		ScanDurationMs: boe.lastScanDurationMs.Load(),

		TotalOppsFound: boe.totalOpps.Load(),
		TotalExecuted:  boe.totalExecs.Load(),
		TotalReverts:   boe.totalReverts.Load(),
		TotalProfit:    fmt.Sprintf("%d", boe.totalProfit.Load()), // cents

		DetectorReceived:        boe.totalDetectorReceived.Load(),
		DetectorPreflightReject: boe.totalPreflightReject.Load(),
		DetectorSimFail:         boe.totalDetectorSimFail.Load(),
		DetectorExecuted:        boe.totalDetectorExecuted.Load(),

		RecentEvents: boe.monitorEvents.GetAll(),
	}

	// Graph stats
	if g := boe.graph.Load(); g != nil {
		stats.RoutesTotal = g.GetRouteCount()
		stats.Rejections = g.GetDiagnostics()
	}

	// Pool counts
	boe.poolsMu.RLock()
	stats.PoolsTotal = len(boe.pools)
	activeCount := 0
	for _, p := range boe.pools {
		if p.Active {
			activeCount++
		}
	}
	stats.PoolsActive = activeCount
	boe.poolsMu.RUnlock()

	// Timing
	if ct := boe.lastCycleTiming.Load(); ct != nil {
		stats.Timing = ct
	}

	// Mempool
	if boe.mempoolScanner != nil {
		ms := boe.mempoolScanner.GetStats()
		stats.Mempool = &MonitorMempoolStats{
			TotalPending: ms["total_pending"],
			TotalMatched: ms["total_matched"],
			TotalScanned: ms["total_scanned"],
		}
	}

	// Blacklist stats
	boe.tempBlacklistMu.RLock()
	stats.Blacklist.TempCount = len(boe.tempBlacklist)
	boe.tempBlacklistMu.RUnlock()

	boe.permBlacklistMu.RLock()
	stats.Blacklist.PermCount = len(boe.permBlacklist)
	boe.permBlacklistMu.RUnlock()

	boe.poolDeactivationsMu.RLock()
	stats.Blacklist.DeactivatedPools = len(boe.poolDeactivations)
	boe.poolDeactivationsMu.RUnlock()

	return stats
}

//  RESULT PUBLISHING (frontend WS broadcast)

// publishExecutionResult converts a successful BSC trade result to ExecutionResult
// and pushes it to the executor's resultChan for WS broadcast to the frontend.
func (boe *BSCOnchainExecutor) publishExecutionResult(opp *BSCOpportunity, txHash common.Hash, profit *big.Int, blockNum uint64, flashSource uint8) {
	if boe.executor == nil {
		return
	}

	// Determine flash token decimals from graph
	flashDecimals := int32(18)
	if g := boe.graph.Load(); g != nil {
		g.mu.RLock()
		if d, ok := g.tokenDecimals[opp.FlashToken]; ok && d > 0 {
			flashDecimals = int32(d)
		}
		g.mu.RUnlock()
	}
	// Fallback for well-known stablecoins on BSC (6 decimals)
	if flashDecimals == 18 {
		tokenLower := strings.ToLower(opp.FlashToken.Hex())
		switch tokenLower {
		case "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d", // USDC
			"0x55d398326f99059ff775485246999027b3197955", // USDT
			"0xe9e7cea3dedca5984780bafc599bd69add087d56": // BUSD
			flashDecimals = 18 // BSC stables are 18 decimals (unlike ERC-20 on Ethereum)
		}
	}

	profitUSD := opp.ProfitUSD
	if profitUSD.IsZero() && profit != nil {
		// Convert profit from token units to USD using graph's price oracle
		if g := boe.graph.Load(); g != nil {
			profitUSD = g.tokenAmountToUSD(opp.FlashToken, profit)
		}
		// Fallback: raw decimal if no price oracle (assumes stablecoin)
		if profitUSD.IsZero() {
			profitUSD = decimal.NewFromBigInt(profit, -flashDecimals)
		}
	}

	// Map flash source enum to human-readable string
	flashLoanSource := "own_funds"
	switch BSCFlashSourceType(flashSource) {
	case BSCFlashPCSV3:
		flashLoanSource = "pancakeswap_v3"
	case BSCFlashPCSV2:
		flashLoanSource = "pancakeswap_v2"
	case BSCFlashDODO:
		flashLoanSource = "dodo_v2"
	case BSCFlashBiSwap:
		flashLoanSource = "biswap"
	case BSCFlashThena:
		flashLoanSource = "thena"
	case BSCFlashAAVE:
		flashLoanSource = "aave_v3"
	default:
		flashLoanSource = fmt.Sprintf("source_%d", flashSource)
	}

	strategyType := opp.StrategyType
	if strategyType == "" {
		strategyType = "arbitrage"
	}

	result := &ExecutionResult{
		ID:              txHash.Hex(),
		OpportunityID:   opp.Route,
		Status:          ExecutionStatusConfirmed,
		TxHash:          txHash.Hex(),
		BlockNumber:     blockNum,
		ActualProfitUSD: profitUSD,
		SubmittedAt:     time.Now(),
		ConfirmedAt:     time.Now(),
		Chain:           "bsc",
		ExecutionMode:   "onchain",
		ContractAddress: boe.contractAddr.Hex(),
		FlashLoanSource: flashLoanSource,
		StrategyType:    strategyType,
	}

	if opp.FlashAmount != nil {
		result.AmountIn = new(big.Int).Set(opp.FlashAmount)
	}
	if profit != nil && opp.FlashAmount != nil {
		result.AmountOut = new(big.Int).Add(new(big.Int).Set(opp.FlashAmount), new(big.Int).Set(profit))
	}

	// Populate per-leg details from the opportunity's steps (DirectSwapStepParam has pool address)
	if len(opp.Steps) > 0 {
		// Build address→pool map for token resolution
		boe.poolsMu.RLock()
		poolByAddr := make(map[common.Address]OnchainPoolInfo, len(boe.pools))
		for _, p := range boe.pools {
			poolByAddr[p.Pool] = p
		}
		boe.poolsMu.RUnlock()

		result.Legs = make([]*LegResult, 0, len(opp.Steps))
		for i, step := range opp.Steps {
			pool, ok := poolByAddr[step.Pool]
			var tokenIn, tokenOut string
			if ok {
				if step.ZeroForOne {
					tokenIn = pool.Token0.Hex()
					tokenOut = pool.Token1.Hex()
				} else {
					tokenIn = pool.Token1.Hex()
					tokenOut = pool.Token0.Hex()
				}
			}
			legResult := &LegResult{
				Index:    i,
				DEX:      poolTypeName(step.PoolType),
				Pool:     step.Pool.Hex(),
				TokenIn:  tokenIn,
				TokenOut: tokenOut,
				TxHash:   txHash.Hex(),
				Status:   ExecutionStatusConfirmed,
			}
			if step.AmountOutMin != nil {
				legResult.AmountOut = new(big.Int).Set(step.AmountOutMin)
			}
			result.Legs = append(result.Legs, legResult)
		}
	}

	boe.executor.PublishResult(result)
}

// publishRevertedResult publishes a failed/reverted trade result to the frontend.
func (boe *BSCOnchainExecutor) publishRevertedResult(opp *BSCOpportunity, txHash common.Hash, blockNum uint64, gasUsed uint64) {
	if boe.executor == nil {
		return
	}

	result := &ExecutionResult{
		ID:              txHash.Hex(),
		OpportunityID:   opp.Route,
		Status:          ExecutionStatusFailed,
		TxHash:          txHash.Hex(),
		BlockNumber:     blockNum,
		ActualProfitUSD: decimal.Zero,
		SubmittedAt:     time.Now(),
		ConfirmedAt:     time.Now(),
		Chain:           "bsc",
		ExecutionMode:   "onchain",
		ContractAddress: boe.contractAddr.Hex(),
	}

	boe.executor.PublishResult(result)
}

//  NONCE MANAGEMENT ()

// getLocalNonce returns the locally tracked nonce, initializing from RPC if needed.
func (boe *BSCOnchainExecutor) getLocalNonce(ctx context.Context) (uint64, error) {
	boe.localNonceMu.Lock()
	defer boe.localNonceMu.Unlock()

	if boe.localNonceValid {
		return boe.localNonceValue, nil
	}

	// First call: initialize from RPC
	wallet := boe.evmClient.GetWallet()
	if wallet == nil {
		return 0, fmt.Errorf("wallet not configured")
	}

	nonceCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	nonce, err := boe.evmClient.GetPendingNonce(nonceCtx, wallet.Address())
	if err != nil {
		return 0, fmt.Errorf("init local nonce from RPC: %w", err)
	}

	boe.localNonceValue = nonce
	boe.localNonceValid = true
	logger.Info("[BSC] Local nonce initialized from RPC",
		logger.Uint64("nonce", nonce),
	)
	return nonce, nil
}

// incrementLocalNonce bumps the local nonce after a successful send.
func (boe *BSCOnchainExecutor) incrementLocalNonce() {
	boe.localNonceMu.Lock()
	boe.localNonceValue++
	boe.localNonceMu.Unlock()
}

// resyncLocalNonce forces re-fetch of nonce from RPC (e.g. after error).
// uses localNonceMu to prevent concurrent resync calls from
// multiple goroutines (executeOpportunity + trackReceipt) hitting RPC simultaneously.
func (boe *BSCOnchainExecutor) resyncLocalNonce(ctx context.Context) {
	// Hold the mutex for the entire resync operation to prevent concurrent
	// RPC calls from trackReceipt and executeOpportunity goroutines.
	boe.localNonceMu.Lock()
	defer boe.localNonceMu.Unlock()

	// Throttle nonce resync to max once per 6s (2 BSC blocks).
	// Prevents RPC spam when multiple goroutines trigger resync simultaneously.
	if time.Since(boe.localNonceLastSync) < 6*time.Second {
		logger.Debug("[BSC] Nonce resync throttled (last sync <6s ago)")
		return
	}

	wallet := boe.evmClient.GetWallet()
	if wallet == nil {
		return
	}

	nonceCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	nonce, err := boe.evmClient.GetPendingNonce(nonceCtx, wallet.Address())
	if err != nil {
		logger.Warn("[BSC] Nonce resync failed, invalidating",
			logger.Err(err),
		)
		boe.localNonceValid = false
		return
	}

	old := boe.localNonceValue
	boe.localNonceValue = nonce
	boe.localNonceValid = true
	boe.localNonceLastSync = time.Now() // update throttle timestamp

	logger.Info("[BSC] Nonce resynced from RPC",
		logger.Uint64("old", old),
		logger.Uint64("new", nonce),
	)
}

//  PENDING TX GUARD (ported from Avalanche)

// isPendingTxActive checks if there's an in-flight TX on BSC.
// Auto-clears stuck TXs after 15 blocks (~7s on BSC Fermi) or 90s timeout.
func (boe *BSCOnchainExecutor) isPendingTxActive(currentBlock uint64) bool {
	boe.pendingTxMu.Lock()
	defer boe.pendingTxMu.Unlock()

	if !boe.pendingTxActive {
		return false
	}

	// Stuck detection: if pending for > 15 blocks, auto-clear and resync nonce.
	// BSC Fermi 0.45s blocks → 15 blocks ≈ 6.75s.
	if currentBlock > 0 && boe.pendingTxBlock > 0 && currentBlock-boe.pendingTxBlock > 15 {
		logger.Warn("[BSC] Pending TX stuck — auto-clearing after 15 blocks",
			logger.String("tx_hash", boe.pendingTxHash.Hex()),
			logger.Uint64("pending_block", boe.pendingTxBlock),
			logger.Uint64("current_block", currentBlock),
			logger.Uint64("nonce", boe.pendingTxNonce),
		)
		boe.pendingTxActive = false
		go boe.resyncLocalNonce(boe.ctx)
		return false
	}

	// Also clear if pending for > 90s (timeout fallback).
	if !boe.pendingTxTime.IsZero() && time.Since(boe.pendingTxTime) > 90*time.Second {
		logger.Warn("[BSC] Pending TX stuck — auto-clearing after 90s timeout",
			logger.String("tx_hash", boe.pendingTxHash.Hex()),
			logger.Uint64("nonce", boe.pendingTxNonce),
		)
		boe.pendingTxActive = false
		go boe.resyncLocalNonce(boe.ctx)
		return false
	}

	return true
}

// setPendingTx marks a TX as in-flight.
func (boe *BSCOnchainExecutor) setPendingTx(txHash common.Hash, nonce, blockNum uint64) {
	boe.pendingTxMu.Lock()
	boe.pendingTxActive = true
	boe.pendingTxHash = txHash
	boe.pendingTxNonce = nonce
	boe.pendingTxBlock = blockNum
	boe.pendingTxTime = time.Now()
	boe.pendingTxMu.Unlock()
}

// clearPendingTx marks the in-flight TX as complete.
func (boe *BSCOnchainExecutor) clearPendingTx() {
	boe.pendingTxMu.Lock()
	boe.pendingTxActive = false
	boe.pendingTxMu.Unlock()
}

//  FACTORY APPROVAL — ensure all V3/V2 factories are approved on contract

// bscRequiredV3Factories lists all V3 factories whose pools may appear as swap hops.
// Every V3 swap() triggers pancakeV3SwapCallback → _verifyV3Callback → approvedV3Factories.
// If factory not approved → revert.
var bscRequiredV3Factories = []struct {
	Name    string
	Address common.Address
}{
	{"PancakeSwap V3", common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865")},
	{"BiSwap V3", common.HexToAddress("0x7C3e86D0326FEa1b4C0306e22EC1C3874ef71a9D")},
	{"Uniswap V3", common.HexToAddress("0xdB1d10011AD0Ff90774D0C6Bb92e5C5c8b4461F7")},
	{"Thena Fusion", common.HexToAddress("0x306F06C147f064A010530292A1EB6737c3e378e4")},
}

// NOTE: V2 factory approval is NOT needed on the currently deployed contract.
// The deployed bytecode does not include _verifyV2Callback or approvedV2Factories.
// V2 flash callbacks (pancakeCall, BiswapCall) only check msg.sender == _flashLoanPool.

// ensureFactoriesApproved checks and adds all required V3/V2 factories to the contract.
// Called at startup to prevent reverts from _verifyV3Callback / _verifyV2Callback.
func (boe *BSCOnchainExecutor) ensureFactoriesApproved() {
	ctx, cancel := context.WithTimeout(boe.ctx, 30*time.Second)
	defer cancel()

	// Check and add V3 factories
	for _, f := range bscRequiredV3Factories {
		approved, err := boe.isFactoryApproved(ctx, "approvedV3Factories", f.Address)
		if err != nil {
			logger.Warn("[BSC] Failed to check V3 factory approval",
				logger.String("factory", f.Name),
				logger.Err(err),
			)
			continue
		}
		if approved {
			logger.Debug("[BSC] V3 factory already approved",
				logger.String("factory", f.Name),
				logger.String("address", f.Address.Hex()),
			)
			continue
		}
		logger.Info("[BSC] Adding V3 factory to contract",
			logger.String("factory", f.Name),
			logger.String("address", f.Address.Hex()),
		)
		if err := boe.sendFactoryApproval(ctx, "addV3Factory", f.Address); err != nil {
			logger.Error("[BSC] Failed to add V3 factory",
				logger.String("factory", f.Name),
				logger.Err(err),
			)
		} else {
			logger.Info("[BSC] V3 factory added successfully",
				logger.String("factory", f.Name),
			)
		}
	}

	// NOTE: V2 factory approval skipped — deployed contract does not have
	// approvedV2Factories/addV2Factory (verified via bytecode analysis).
	// V2 flash callbacks only check msg.sender == _flashLoanPool.
}

// isFactoryApproved checks if a factory is already approved on the contract.
func (boe *BSCOnchainExecutor) isFactoryApproved(ctx context.Context, method string, factory common.Address) (bool, error) {
	data, err := boe.contractABI.Pack(method, factory)
	if err != nil {
		return false, fmt.Errorf("pack %s: %w", method, err)
	}

	result, err := boe.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &boe.contractAddr,
		Data: data,
	})
	if err != nil {
		return false, fmt.Errorf("call %s: %w", method, err)
	}

	outputs, err := boe.contractABI.Unpack(method, result)
	if err != nil {
		return false, fmt.Errorf("unpack %s: %w", method, err)
	}

	if len(outputs) == 0 {
		return false, fmt.Errorf("%s returned no outputs", method)
	}

	approved, ok := outputs[0].(bool)
	if !ok {
		return false, fmt.Errorf("%s output type assertion failed: got %T", method, outputs[0])
	}

	return approved, nil
}

// sendFactoryApproval sends an addV3Factory or addV2Factory transaction.
func (boe *BSCOnchainExecutor) sendFactoryApproval(ctx context.Context, method string, factory common.Address) error {
	data, err := boe.contractABI.Pack(method, factory)
	if err != nil {
		return fmt.Errorf("pack %s: %w", method, err)
	}

	// Lock executeMu for entire nonce→sign→send→increment sequence
	boe.executeMu.Lock()
	nonce, err := boe.getLocalNonce(ctx)
	if err != nil {
		boe.executeMu.Unlock()
		return fmt.Errorf("get nonce: %w", err)
	}

	tx := types.NewTx(&types.LegacyTx{
		Nonce:    nonce,
		GasPrice: big.NewInt(1_000_000_000), // 1 gwei — admin tx, no rush
		Gas:      100_000,                   // simple storage write
		To:       &boe.contractAddr,
		Value:    big.NewInt(0),
		Data:     data,
	})

	signedTx, err := boe.wallet.SignTransaction(tx)
	if err != nil {
		boe.executeMu.Unlock()
		return fmt.Errorf("sign tx: %w", err)
	}

	txHash, err := boe.evmClient.SendTransaction(ctx, signedTx)
	if err != nil {
		boe.executeMu.Unlock()
		return fmt.Errorf("send tx: %w", err)
	}

	boe.incrementLocalNonce()
	boe.setPendingTx(txHash, nonce, boe.lastBlock.Load())
	boe.executeMu.Unlock()

	logger.Info("[BSC] Factory approval TX sent",
		logger.String("method", method),
		logger.String("factory", factory.Hex()),
		logger.String("tx_hash", txHash.Hex()),
	)

	// Wait for receipt
	receipt, err := boe.evmClient.WaitForReceipt(ctx, txHash, 15*time.Second)
	boe.clearPendingTx() // clear pending TX after receipt (success or failure)
	if err != nil {
		return fmt.Errorf("wait for receipt: %w", err)
	}

	if receipt.Status == 0 {
		return fmt.Errorf("tx reverted (status=0), tx_hash=%s", txHash.Hex())
	}

	return nil
}

//  CIRCUIT BREAKER

// cbRecordFail records an on-chain TX revert. If consecutive failures reach the
// configured max (default 5), the circuit breaker opens for 5 minutes.
func (boe *BSCOnchainExecutor) cbRecordFail() {
	boe.cbMu.Lock()
	defer boe.cbMu.Unlock()
	boe.cbConsecutiveFails++

	cbMax := 20 // default
	cbPause := 5 * time.Minute
	if boe.config != nil && boe.config.ExecutionLoop.CircuitBreakerMax > 0 {
		cbMax = boe.config.ExecutionLoop.CircuitBreakerMax
	}
	if boe.config != nil && boe.config.ExecutionLoop.CircuitBreakerPause > 0 {
		cbPause = boe.config.ExecutionLoop.CircuitBreakerPause
	}

	if boe.cbConsecutiveFails >= cbMax {
		boe.cbPauseUntil = time.Now().Add(cbPause)
		logger.Warn("[BSC] Circuit breaker TRIPPED — pausing execution",
			logger.Int("consecutive_fails", boe.cbConsecutiveFails),
			logger.String("pause_until", boe.cbPauseUntil.Format(time.RFC3339)),
			logger.String("pause_duration", cbPause.String()),
		)
		boe.cbConsecutiveFails = 0 // reset — next fails accumulate from zero after pause
	}
}

// cbRecordSuccess resets the consecutive failure counter on a successful on-chain TX.
func (boe *BSCOnchainExecutor) cbRecordSuccess() {
	boe.cbMu.Lock()
	defer boe.cbMu.Unlock()
	boe.cbConsecutiveFails = 0
}

// cbIsOpen returns true if the circuit breaker is currently open (paused).
func (boe *BSCOnchainExecutor) cbIsOpen() bool {
	boe.cbMu.Lock()
	defer boe.cbMu.Unlock()
	if time.Now().Before(boe.cbPauseUntil) {
		return true
	}
	// If pause expired, reset failure counter to allow fresh attempts
	if boe.cbConsecutiveFails > 0 && !boe.cbPauseUntil.IsZero() && time.Now().After(boe.cbPauseUntil) {
		boe.cbConsecutiveFails = 0
		boe.cbPauseUntil = time.Time{}
	}
	return false
}

//  PRIVATE RELAY (ANTI-MEV)

var bscRelayHTTPClient = &http.Client{Transport: txgate.Transport(nil)}

// sendViaPrivateRelay sends a signed TX through the BSC private RPC endpoint
// (48.club) to avoid public mempool visibility and MEV extraction.
func (boe *BSCOnchainExecutor) sendViaPrivateRelay(ctx context.Context, signedTx *types.Transaction) (common.Hash, error) {
	privateRPCURL, err := GetPrivateRPCEndpoint("bsc")
	if err != nil || privateRPCURL == "" {
		return common.Hash{}, fmt.Errorf("BSC private RPC not configured")
	}

	// Use raw RPC call to send the signed TX through private endpoint
	txData, err := signedTx.MarshalBinary()
	if err != nil {
		return common.Hash{}, fmt.Errorf("marshal tx for private relay: %w", err)
	}

	// Send via HTTP POST to 48.club
	reqBody := fmt.Sprintf(`{"jsonrpc":"2.0","method":"eth_sendRawTransaction","params":["0x%x"],"id":1}`, txData)
	httpCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(httpCtx, "POST", privateRPCURL, strings.NewReader(reqBody))
	if err != nil {
		return common.Hash{}, fmt.Errorf("create private relay request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := bscRelayHTTPClient.Do(req)
	if err != nil {
		return common.Hash{}, fmt.Errorf("send to private relay: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return common.Hash{}, fmt.Errorf("private relay HTTP %d", resp.StatusCode)
	}

	// Parse JSON-RPC response
	var rpcResp struct {
		Result string `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		return common.Hash{}, fmt.Errorf("decode private relay response: %w", err)
	}
	if rpcResp.Error != nil {
		return common.Hash{}, fmt.Errorf("private relay error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}

	txHash := common.HexToHash(rpcResp.Result)
	logger.Info("[BSC] TX sent via private relay (48.club)",
		logger.String("tx_hash", txHash.Hex()),
	)
	return txHash, nil
}

//  EVENT-DRIVEN RESERVE UPDATES

// eventDrivenScan subscribes to Sync/Swap events for real-time reserve updates.
func (boe *BSCOnchainExecutor) eventDrivenScan() {
	defer boe.wg.Done()

	logger.Info("[BSC] Event-driven scan started")

	for {
		select {
		case <-boe.ctx.Done():
			logger.Info("[BSC] Event-driven scan stopped")
			return
		default:
		}

		err := boe.subscribeEvents()
		if err != nil {
			logger.Warn("[BSC] Event subscription error, reconnecting in 5s",
				logger.Err(err),
			)
			reconnTimer := time.NewTimer(5 * time.Second)
			select {
			case <-reconnTimer.C:
			case <-boe.ctx.Done():
				reconnTimer.Stop()
				return
			}
		}
	}
}

// subscribeEvents subscribes to Sync + V3 Swap events from ALL pools via topic-only filter.
// Uses same pattern as Avalanche/Arbitrum: no address filter (avoids "exceed max addresses"
// from BSC nodes), filter events in-code via poolAddrToIdx O(1) map lookup.
func (boe *BSCOnchainExecutor) subscribeEvents() error {
	// Event topic signatures
	syncTopic := common.HexToHash("0x1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1")
	v3SwapTopic := common.HexToHash("0xc42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67")

	boe.poolsMu.RLock()
	poolCount := len(boe.pools)
	boe.poolsMu.RUnlock()

	if poolCount == 0 {
		waitTimer := time.NewTimer(10 * time.Second)
		select {
		case <-waitTimer.C:
			return nil
		case <-boe.ctx.Done():
			waitTimer.Stop()
			return nil
		}
	}

	// Topic-only subscription (no address filter) to avoid "exceed max addresses"
	// on BSC nodes that limit subscription address count. We filter events in-code
	// via reserveAddrToIdx map lookup — O(1) per event.
	// Subscribe to both V2 Sync AND V3 Swap for real-time reserve updates.
	logsCh := make(chan types.Log, 8000)
	query := ethereum.FilterQuery{
		Topics: [][]common.Hash{{syncTopic, v3SwapTopic}},
	}

	logger.Info("[BSC] Event subscription: topic-only Sync+V3Swap events (no address filter)",
		logger.Int("registered_pools", poolCount),
	)

	sub, err := boe.evmClient.SubscribeToLogs(boe.ctx, query, logsCh)
	if err != nil {
		return fmt.Errorf("subscribe to Sync/V3Swap events: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("[BSC] Event subscription active (Sync + V3 Swap)")

	for {
		select {
		case <-boe.ctx.Done():
			return nil
		case err := <-sub.Err():
			return fmt.Errorf("log subscription error: %w", err)
		case log := <-logsCh:
			if len(log.Topics) == 0 {
				continue
			}
			switch log.Topics[0] {
			case syncTopic:
				boe.handleSyncEvent(log)
			case v3SwapTopic:
				boe.handleV3SwapEvent(log)
			}
		}
	}
}

// handleSyncEvent updates reserves from a Sync event and marks pool as dirty for EVENT-SCAN.
func (boe *BSCOnchainExecutor) handleSyncEvent(log types.Log) {
	if len(log.Data) < 64 {
		return
	}

	// Decode reserves from Sync(uint112 reserve0, uint112 reserve1)
	reserve0 := new(big.Int).SetBytes(log.Data[:32])
	reserve1 := new(big.Int).SetBytes(log.Data[32:64])

	// O(1) pool lookup via address map
	boe.poolsMu.RLock()
	poolsIdx, found := boe.poolAddrToIdx[log.Address]
	var poolIdx uint64
	if found {
		poolIdx = boe.pools[poolsIdx].Index
	}
	boe.poolsMu.RUnlock()

	if !found {
		return
	}

	// Use reserveAddrToIdx for correct reserve slice index
	// (reserves are filtered to route pools, so poolAddrToIdx doesn't match)
	nowTS := uint32(time.Now().Unix())
	boe.reservesMu.Lock()
	if ri, ok := boe.reserveAddrToIdx[log.Address]; ok && ri < len(boe.reserves) {
		boe.reserves[ri].Reserve0 = reserve0
		boe.reserves[ri].Reserve1 = reserve1
		// Set BlockTimestampLast so filterStaleReserves() doesn't kill event-updated pools.
		// Sync event doesn't carry timestamp, so use current time as approximation.
		boe.reserves[ri].BlockTimestampLast = nowTS
	}
	boe.reservesMu.Unlock()

	// Update cachedReservesMap incrementally (avoids 44K full rebuild per block)
	boe.cachedReservesMapMu.Lock()
	if boe.cachedReservesMap != nil {
		boe.cachedReservesMap[poolIdx] = &OnchainReserveData{
			PoolIndex:          poolIdx,
			Reserve0:           new(big.Int).Set(reserve0),
			Reserve1:           new(big.Int).Set(reserve1),
			BlockTimestampLast: nowTS,
			Success:            true,
		}
	}
	boe.cachedReservesMapMu.Unlock()

	// Track dirty pool for EVENT-SCAN evaluation
	boe.dirtyPoolsMu.Lock()
	boe.dirtyPools[poolIdx] = struct{}{}
	boe.dirtyPoolsMu.Unlock()
}

// handleV3SwapEvent updates V3 pool reserves from a Swap event and marks pool as dirty.
// V3 Swap event data layout: amount0(int256) | amount1(int256) | sqrtPriceX96(uint160) | liquidity(uint128) | tick(int24)
// Each field is padded to 32 bytes → total 160 bytes minimum.
func (boe *BSCOnchainExecutor) handleV3SwapEvent(log types.Log) {
	if len(log.Data) < 160 {
		return
	}

	// Extract V3 state from event data
	sqrtPriceX96 := new(big.Int).SetBytes(log.Data[64:96])
	liquidity := new(big.Int).SetBytes(log.Data[96:128])
	// Tick is signed int24 in ABI — SetBytes treats as unsigned.
	// Two's complement: if high bit set, subtract 2^256 to get negative value.
	tickRaw := new(big.Int).SetBytes(log.Data[128:160])
	if len(log.Data[128:160]) > 0 && log.Data[128]&0x80 != 0 {
		// Negative tick: subtract 2^256
		max256 := new(big.Int).Lsh(big.NewInt(1), 256)
		tickRaw.Sub(tickRaw, max256)
	}
	tick := int32(tickRaw.Int64())

	// Pool lookup via address map
	boe.poolsMu.RLock()
	poolsIdx, found := boe.poolAddrToIdx[log.Address]
	var poolIdx uint64
	if found {
		poolIdx = boe.pools[poolsIdx].Index
	}
	boe.poolsMu.RUnlock()

	if !found {
		return
	}

	// Compute virtual reserves for price evaluation (same pattern as Avalanche)
	vr0, vr1 := v3VirtualReservesOnchain(sqrtPriceX96, liquidity)

	// Update reserves
	v3ts := uint32(time.Now().Unix())
	boe.reservesMu.Lock()
	if ri, ok := boe.reserveAddrToIdx[log.Address]; ok && ri < len(boe.reserves) {
		boe.reserves[ri].SqrtPriceX96 = sqrtPriceX96
		boe.reserves[ri].Liquidity = liquidity
		boe.reserves[ri].Tick = tick
		// Also update virtual reserves so V2-style price checks see correct values
		boe.reserves[ri].Reserve0 = vr0
		boe.reserves[ri].Reserve1 = vr1
		// set BlockTimestampLast so filterStaleReserves() doesn't kill V3 event-updated pools
		boe.reserves[ri].BlockTimestampLast = v3ts
	}
	boe.reservesMu.Unlock()

	// Update cachedReservesMap incrementally (avoids 44K full rebuild per block)
	boe.cachedReservesMapMu.Lock()
	if boe.cachedReservesMap != nil {
		boe.cachedReservesMap[poolIdx] = &OnchainReserveData{
			PoolIndex:          poolIdx,
			Reserve0:           new(big.Int).Set(vr0),
			Reserve1:           new(big.Int).Set(vr1),
			SqrtPriceX96:       new(big.Int).Set(sqrtPriceX96),
			Liquidity:          new(big.Int).Set(liquidity),
			Tick:               tick,
			BlockTimestampLast: v3ts,
			Success:            true,
		}
	}
	boe.cachedReservesMapMu.Unlock()

	// Track dirty pool for EVENT-SCAN evaluation
	boe.dirtyPoolsMu.Lock()
	boe.dirtyPools[poolIdx] = struct{}{}
	boe.dirtyPoolsMu.Unlock()
}

// eventScanLoop evaluates dirty routes between blocks based on Sync/V3Swap events.
// This is the BSC equivalent of Avalanche's EVENT-SCAN architecture:
// Events arrive → reserves updated → dirty pools tracked → routes evaluated → execute.
// Runs every 100ms — matches BSC Fermi 0.45s blocks for sub-block latency.
func (boe *BSCOnchainExecutor) eventScanLoop() {
	defer boe.wg.Done()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	// Periodic stats logging every 60s
	statsTicker := time.NewTicker(60 * time.Second)
	defer statsTicker.Stop()

	graph := boe.graph.Load()
	routeCount := 0
	if graph != nil {
		routeCount = graph.GetRouteCount()
	}
	logger.Info("[BSC] EVENT-SCAN loop started",
		logger.Int("interval_ms", 100),
		logger.Int("total_routes", routeCount),
	)

	for {
		select {
		case <-boe.ctx.Done():
			logger.Info("[BSC] EVENT-SCAN loop stopped")
			return
		case <-statsTicker.C:
			scans := boe.eventScanCount.Swap(0)
			dirtyTotal := boe.eventScanTotalDirty.Swap(0)
			avgDirty := int64(0)
			if scans > 0 {
				avgDirty = dirtyTotal / scans
			}
			g := boe.graph.Load()
			rc := 0
			rpc := 0
			if g != nil {
				rc = g.GetRouteCount()
				rpc = g.GetRoutePoolCount()
			}
			logger.Info("[BSC] EVENT-SCAN stats (60s)",
				logger.Int64("scans", scans),
				logger.Int64("total_dirty_routes", dirtyTotal),
				logger.Int64("avg_dirty_per_scan", avgDirty),
				logger.Int("total_routes", rc),
				logger.Int("route_pools", rpc),
			)
		case <-ticker.C:
			boe.processEventScan()
		}
	}
}

// processEventScan flushes dirty pools and evaluates routes through changed pools.
// Optimized: snapshots only route-pool reserves (~700 pools), not all 65K.
func (boe *BSCOnchainExecutor) processEventScan() {
	scanStart := time.Now()

	// Flush dirty pools
	boe.dirtyPoolsMu.Lock()
	hasDirty := len(boe.dirtyPools) > 0
	dirtyPoolIndices := make([]uint64, 0, len(boe.dirtyPools))
	for poolIdx := range boe.dirtyPools {
		dirtyPoolIndices = append(dirtyPoolIndices, poolIdx)
	}
	// Reuse map instead of reallocating
	for k := range boe.dirtyPools {
		delete(boe.dirtyPools, k)
	}
	boe.dirtyPoolsMu.Unlock()

	// Forced rescan: every 30 blocks (~13.5s on BSC Fermi), inject all WBNB-containing
	// pools as dirty. This guarantees WBNB routes are re-evaluated even when no Sync
	// events arrive (prevents stablecoin-only scanning dead-ends).
	blockNum := boe.lastBlock.Load()
	const forcedRescanInterval uint64 = 30
	lastForced := boe.lastForcedRescanBlock.Load()
	if blockNum > 0 && blockNum-lastForced >= forcedRescanInterval {
		boe.lastForcedRescanBlock.Store(blockNum)
		boe.poolsMu.RLock()
		for i := range boe.pools {
			p := &boe.pools[i]
			if p.Token0 == bscWBNB || p.Token1 == bscWBNB ||
				p.Token0 == bscBTCB || p.Token1 == bscBTCB {
				dirtyPoolIndices = append(dirtyPoolIndices, p.Index)
			}
		}
		boe.poolsMu.RUnlock()
		hasDirty = len(dirtyPoolIndices) > 0
		if hasDirty {
			logger.Info("[BSC] forced base-token rescan",
				logger.Uint64("block", blockNum),
				logger.Int("injected_pools", len(dirtyPoolIndices)),
			)
		}
	}

	if !hasDirty {
		return
	}

	graph := boe.graph.Load()
	if graph == nil || graph.GetRouteCount() == 0 {
		return
	}

	// Get dirty routes from changed pools
	dirtyRoutes := graph.InvalidateRouteCacheForPools(dirtyPoolIndices)
	if len(dirtyRoutes) == 0 {
		return
	}

	lookupTime := time.Since(scanStart)

	// Snapshot only route-pool reserves (~700 pools, not all 65K).
	// evaluateRoute only needs pools that appear in routes — the rest is dead weight.
	routePoolSet := graph.GetRoutePoolSet()

	boe.reservesMu.RLock()
	reserveMap := make(map[uint64]*OnchainReserveData, len(routePoolSet))
	for idx := range boe.reserves {
		pi := boe.reserves[idx].PoolIndex
		if _, inRoute := routePoolSet[pi]; inRoute {
			resCopy := boe.reserves[idx]
			reserveMap[pi] = &resCopy
		}
	}
	boe.reservesMu.RUnlock()

	// Use cached poolMap (rebuilt only when pools change).
	fullPoolMap := boe.getOrBuildPoolMap()
	// Filter to route pools only for event-scan (smaller map = faster iteration).
	poolMap := make(map[uint64]*OnchainPoolInfo, len(routePoolSet))
	for pi := range routePoolSet {
		if p, ok := fullPoolMap[pi]; ok {
			poolMap[pi] = p
		}
	}

	snapshotTime := time.Since(scanStart) - lookupTime
	blockNum = boe.lastBlock.Load()

	// Refresh price oracle from reserves (matches full-scan pipeline)
	boe.updatePriceOracle(reserveMap, poolMap)

	// Use cached gas price from last block for route evaluation.
	// NEVER use maxGasPrice (1 gwei = 20x real) — it kills all opportunities.
	evalGasPrice := big.NewInt(150_000_000) // 0.15 gwei default for BSC Fermi
	if cached, ok := boe.lastGasPrice.Load().(*big.Int); ok && cached != nil && cached.Sign() > 0 {
		evalGasPrice = cached
	}

	// Parallel hop evaluation for event-scan: 2-hop, 3-hop, 4-hop concurrently
	graph.ResetDiagnostics()
	twoEnd, threeEnd, total := graph.GetHopBounds()
	var (
		opps2, opps3, opps4 []BSCOpportunity
		wgHops              sync.WaitGroup
	)
	if twoEnd > 0 {
		wgHops.Add(1)
		go func() {
			defer wgHops.Done()
			opps2 = graph.FindProfitableByHops(reserveMap, poolMap, boe.minProfitUSD, evalGasPrice, 0, twoEnd, dirtyRoutes)
		}()
	}
	if threeEnd > twoEnd {
		wgHops.Add(1)
		go func() {
			defer wgHops.Done()
			opps3 = graph.FindProfitableByHops(reserveMap, poolMap, boe.minProfitUSD, evalGasPrice, twoEnd, threeEnd, dirtyRoutes)
		}()
	}
	if total > threeEnd {
		wgHops.Add(1)
		go func() {
			defer wgHops.Done()
			opps4 = graph.FindProfitableByHops(reserveMap, poolMap, boe.minProfitUSD, evalGasPrice, threeEnd, total, dirtyRoutes)
		}()
	}
	wgHops.Wait()
	graph.SnapshotDiagnostics()

	opps := make([]BSCOpportunity, 0, len(opps2)+len(opps3)+len(opps4))
	opps = append(opps, opps2...)
	opps = append(opps, opps3...)
	opps = append(opps, opps4...)

	// Sort + cap
	sort.Slice(opps, func(i, j int) bool {
		return opps[i].ProfitUSD.GreaterThan(opps[j].ProfitUSD)
	})
	if len(opps) > bscMaxEthCallsPerBlock {
		opps = opps[:bscMaxEthCallsPerBlock]
	}

	evalTime := time.Since(scanStart) - lookupTime - snapshotTime
	totalTime := time.Since(scanStart)

	// Event-scan diagnostics (throttled: log every 5th scan or when opportunities found)
	boe.eventScanCount.Add(1)
	boe.eventScanTotalDirty.Add(int64(len(dirtyRoutes)))
	scanCount := boe.eventScanCount.Load()

	diag := graph.GetDiagnostics()
	if diag != nil && (len(opps) > 0 || scanCount%5 == 0) {
		logger.Info("[BSC] event-scan eval",
			logger.Int("block", int(blockNum)),
			logger.Int("dirty_pools", len(dirtyPoolIndices)),
			logger.Int("dirty_routes", len(dirtyRoutes)),
			logger.Int("opps", len(opps)),
			logger.Int64("lookup_us", lookupTime.Microseconds()),
			logger.Int64("snapshot_us", snapshotTime.Microseconds()),
			logger.Int64("eval_us", evalTime.Microseconds()),
			logger.Int64("total_us", totalTime.Microseconds()),
			logger.Int64("quick_check", diag["quick_check"]),
			logger.Int64("near_miss", diag["near_miss"]),
			logger.Int64("best_ratio", diag["best_ratio"]),
			logger.Int64("passed", diag["passed"]),
		)
	}

	// Forward found opportunities to detector pipeline ASYNC (throttled).
	if len(opps) > 0 {
		boe.onOppsFoundMu.RLock()
		cb := boe.onOppsFound
		boe.onOppsFoundMu.RUnlock()
		if cb != nil && time.Since(boe.lastOppsPush.Load().(time.Time)) > 500*time.Millisecond {
			boe.lastOppsPush.Store(time.Now())
			maxOpps := len(opps)
			if maxOpps > 50 {
				maxOpps = 50
			}
			oppPtrs := make([]*BSCOpportunity, maxOpps)
			for i := 0; i < maxOpps; i++ {
				cpy := opps[i]
				oppPtrs[i] = &cpy
			}
			pmCopy := make(map[uint64]*OnchainPoolInfo, len(poolMap))
			for k, v := range poolMap {
				pmCopy[k] = v
			}
			bn := blockNum
			go cb(oppPtrs, pmCopy, bn)
		}
	}

	if len(opps) == 0 {
		return
	}

	// Use cached gas price from last block (not maxGasPrice).
	// maxGasPrice is CONFIG LIMIT (1 gwei = 20x real BSC Fermi price) — kills all opps.
	gasPrice := big.NewInt(150_000_000) // 0.15 gwei default for BSC Fermi
	if cached, ok := boe.lastGasPrice.Load().(*big.Int); ok && cached != nil && cached.Sign() > 0 {
		gasPrice = new(big.Int).Set(cached)
	}

	// Phantom profit threshold
	phantomThreshold := decimal.NewFromFloat(5000)
	if boe.config.Chains.BSC.Executor.PhantomProfitThreshold > 0 {
		phantomThreshold = decimal.NewFromFloat(boe.config.Chains.BSC.Executor.PhantomProfitThreshold)
	}

	// Find first opportunity not in cooldown and not phantom (sorted by profit desc)
	var best BSCOpportunity
	bestFound := false
	for _, opp := range opps {
		if opp.ProfitUSD.GreaterThan(phantomThreshold) {
			continue // phantom profit
		}
		if boe.isRouteCoolingDown(opp.Route, blockNum) {
			continue // in cooldown or permanently blacklisted
		}
		best = opp
		bestFound = true
		break
	}
	if !bestFound {
		return
	}

	logger.Info("[BSC] EVENT-SCAN opportunity found",
		logger.Uint64("block", blockNum),
		logger.String("route", best.Route),
		logger.String("profit_usd", best.ProfitUSD.StringFixed(2)),
		logger.Int("dirty_pools", len(dirtyPoolIndices)),
		logger.Int("dirty_routes", len(dirtyRoutes)),
	)

	boe.debugLog(blockNum, &best)
	boe.executeOpportunity(&best, blockNum, gasPrice)
}

//  POOL MANAGEMENT

// poolReactivationLoop periodically reactivates dead/deactivated pools.
func (boe *BSCOnchainExecutor) poolReactivationLoop() {
	defer boe.wg.Done()

	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-boe.ctx.Done():
			return
		case <-ticker.C:
			boe.reactivatePools()
		}
	}
}

// reactivatePools checks and reactivates pools that have been deactivated.
func (boe *BSCOnchainExecutor) reactivatePools() {
	now := time.Now()

	// Reactivate dead pools past their skip time
	boe.deadPoolSkipUntilMu.Lock()
	for poolIdx, skipUntil := range boe.deadPoolSkipUntil {
		if now.After(skipUntil) {
			delete(boe.deadPoolSkipUntil, poolIdx)
		}
	}
	boe.deadPoolSkipUntilMu.Unlock()

	// Clean up old temp blacklist entries
	boe.tempBlacklistMu.Lock()
	for addr, expiry := range boe.tempBlacklist {
		if now.After(expiry) {
			delete(boe.tempBlacklist, addr)
		}
	}
	boe.tempBlacklistMu.Unlock()

	// Clean up expired route fail entries (exponential backoff)
	boe.cleanupRouteFails()
}

// periodicFullRescanLoop runs every 10 minutes in a separate goroutine.
// It reloads pools from the syncer, scans ALL pool reserves via Multicall3,
// and rebuilds the graph if new active pools are found.
// This is fully async — doesn't block the main block processing loop.
func (boe *BSCOnchainExecutor) periodicFullRescanLoop() {
	defer boe.wg.Done()

	// Wait for initial setup to complete (cold start)
	time.Sleep(60 * time.Second)

	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-boe.ctx.Done():
			return
		case <-ticker.C:
			boe.runPeriodicFullRescan()
		}
	}
}

// runPeriodicFullRescan executes a full pool re-scan asynchronously.
func (boe *BSCOnchainExecutor) runPeriodicFullRescan() {
	scanStart := time.Now()

	// Step 1: Reload pools from syncer (picks up newly-discovered pools)
	boe.poolsMu.RLock()
	prevPoolCount := len(boe.pools)
	boe.poolsMu.RUnlock()

	boe.loadPoolsFromFiltered()

	boe.poolsMu.RLock()
	newPoolCount := len(boe.pools)
	boe.poolsMu.RUnlock()

	// Step 2: Full reserve scan of ALL pools (result stored in boe.reserves by scanReservesDirectRPCAll)
	reserves, err := boe.scanReservesDirectRPCAll()
	if err != nil {
		logger.Warn("[BSC] Periodic full re-scan failed", logger.Err(err))
		return
	}

	// Count how many pools have real reserves
	aliveCount := 0
	for i := range reserves {
		r := &reserves[i]
		switch {
		case r.Reserve0 != nil && r.Reserve0.Sign() > 0 && r.Reserve1 != nil && r.Reserve1.Sign() > 0:
			aliveCount++
		case r.SqrtPriceX96 != nil && r.SqrtPriceX96.Sign() > 0 && r.Liquidity != nil && r.Liquidity.Sign() > 0:
			aliveCount++ // V3
		case r.ReserveX != nil && r.ReserveX.Sign() > 0:
			aliveCount++ // DODO
		}
	}

	prevRouteCount := 0
	if g := boe.graph.Load(); g != nil {
		prevRouteCount = len(g.GetRoutePoolSet())
	}

	logger.Info("[BSC] Periodic full re-scan complete",
		logger.Int("prev_pool_count", prevPoolCount),
		logger.Int("new_pool_count", newPoolCount),
		logger.Int("total_pools_scanned", len(reserves)),
		logger.Int("alive_pools", aliveCount),
		logger.Int("prev_route_pools", prevRouteCount),
		logger.String("scan_ms", fmt.Sprintf("%.1f", float64(time.Since(scanStart).Microseconds())/1000)),
	)

	// Rebuild graph only if the pool universe actually changed
	// (new pools discovered or pools dropped). Don't compare aliveCount vs routeCount
	// because they measure different things (alive = has reserves, routes = cyclic paths).
	if newPoolCount != prevPoolCount {
		logger.Info("[BSC] Pool landscape changed — rebuilding graph",
			logger.Int("alive", aliveCount),
			logger.Int("prev_route", prevRouteCount),
			logger.Int("pool_delta", newPoolCount-prevPoolCount),
		)
		boe.rebuildGraph()
		// Also rebuild mempool pair index
		if boe.mempoolScanner != nil {
			boe.mempoolScanner.RebuildPairIndex()
		}
	}
}

// getOrBuildPoolMap returns a cached map[uint64]*OnchainPoolInfo.
// Rebuilds only when boe.pools changes (tracked via poolsVersion).
// Eliminates ~47K map inserts per block on BSC (saves ~2-3ms per block).
func (boe *BSCOnchainExecutor) getOrBuildPoolMap() map[uint64]*OnchainPoolInfo {
	currentVer := boe.poolsVersion.Load()

	boe.cachedPoolMapMu.RLock()
	if boe.cachedPoolMap != nil && boe.poolMapVersion == currentVer {
		pm := boe.cachedPoolMap
		boe.cachedPoolMapMu.RUnlock()
		return pm
	}
	boe.cachedPoolMapMu.RUnlock()

	// Rebuild under write lock
	boe.cachedPoolMapMu.Lock()
	defer boe.cachedPoolMapMu.Unlock()

	// Double-check after acquiring write lock
	if boe.cachedPoolMap != nil && boe.poolMapVersion == currentVer {
		return boe.cachedPoolMap
	}

	boe.poolsMu.RLock()
	pm := make(map[uint64]*OnchainPoolInfo, len(boe.pools))
	for i := range boe.pools {
		poolCopy := boe.pools[i]
		pm[poolCopy.Index] = &poolCopy
	}
	boe.poolsMu.RUnlock()

	boe.cachedPoolMap = pm
	boe.poolMapVersion = currentVer
	return pm
}

// trackDeadPools increments consecutive zero-reserve counters ().
func (boe *BSCOnchainExecutor) trackDeadPools(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) {
	boe.deadPoolConsecutiveMu.Lock()
	defer boe.deadPoolConsecutiveMu.Unlock()

	for idx, pool := range pools {
		if !pool.Active {
			continue
		}
		res, ok := reserves[idx]
		if !ok {
			continue
		}

		isDead := false
		switch pool.PoolType {
		case 0, 2: // V2, Solidly
			isDead = res.Reserve0 == nil || res.Reserve1 == nil ||
				res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0
		case 1: // V3
			isDead = res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 ||
				res.Liquidity == nil || res.Liquidity.Sign() <= 0
		case 3: // DODO dead pool tracking
			isDead = res.ReserveX == nil || res.ReserveY == nil ||
				res.ReserveX.Sign() <= 0 || res.ReserveY.Sign() <= 0
		}

		if isDead {
			boe.deadPoolConsecutive[idx]++
			// After 10 consecutive dead blocks, skip for 5 minutes
			if boe.deadPoolConsecutive[idx] >= 10 {
				boe.deadPoolSkipUntilMu.Lock()
				boe.deadPoolSkipUntil[idx] = time.Now().Add(1 * time.Minute)
				boe.deadPoolSkipUntilMu.Unlock()
				delete(boe.deadPoolConsecutive, idx) // reset
			}
		} else {
			delete(boe.deadPoolConsecutive, idx)
		}
	}
}

// loadPoolsFromContract loads all registered pools from the BSCFlashArb contract
// into boe.pools. This is the critical link between pool syncer and the executor.
// without this, boe.pools would always be empty and no arb would ever happen.
func (boe *BSCOnchainExecutor) loadPoolsFromContract() error {
	// Get pool count
	data, err := boe.contractABI.Pack("getPoolCount")
	if err != nil {
		return fmt.Errorf("pack getPoolCount: %w", err)
	}
	result, err := boe.evmClient.CallContract(boe.ctx, ethereum.CallMsg{
		To:   &boe.contractAddr,
		Data: data,
	})
	if err != nil {
		return fmt.Errorf("call getPoolCount: %w", err)
	}
	outputs, err := boe.contractABI.Unpack("getPoolCount", result)
	if err != nil {
		return fmt.Errorf("unpack getPoolCount: %w", err)
	}
	if len(outputs) == 0 {
		return fmt.Errorf("getPoolCount returned empty")
	}
	count := outputs[0].(*big.Int).Int64()
	if count == 0 {
		logger.Warn("[BSC] Contract has 0 registered pools")
		return nil
	}

	// Load pools via getPoolBatch (500 per batch)
	var pools []OnchainPoolInfo
	batchSize := int64(500)

	for i := int64(0); i < count; i += batchSize {
		end := i + batchSize
		if end > count {
			end = count
		}

		indices := make([]*big.Int, 0, end-i)
		for j := i; j < end; j++ {
			indices = append(indices, big.NewInt(j))
		}

		batchData, batchErr := boe.contractABI.Pack("getPoolBatch", indices)
		if batchErr != nil {
			return fmt.Errorf("pack getPoolBatch: %w", batchErr)
		}

		batchResult, callErr := boe.evmClient.CallContract(boe.ctx, ethereum.CallMsg{
			To:   &boe.contractAddr,
			Data: batchData,
		})
		if callErr != nil {
			return fmt.Errorf("call getPoolBatch: %w", callErr)
		}

		batchOutputs, unpackErr := boe.contractABI.Unpack("getPoolBatch", batchResult)
		if unpackErr != nil || len(batchOutputs) == 0 {
			return fmt.Errorf("unpack getPoolBatch: %w", unpackErr)
		}

		infos, ok := batchOutputs[0].([]struct {
			Pool      common.Address `json:"pool"`
			PoolType  uint8          `json:"poolType"`
			Token0    common.Address `json:"token0"`
			Token1    common.Address `json:"token1"`
			Decimals0 uint8          `json:"decimals0"`
			Decimals1 uint8          `json:"decimals1"`
			Fee       *big.Int       `json:"fee"`
			Active    bool           `json:"active"`
		})
		if !ok {
			return fmt.Errorf("getPoolBatch type assertion failed: got %T", batchOutputs[0])
		}

		for idx, info := range infos {
			if info.Pool == (common.Address{}) {
				continue
			}
			var fee uint32
			if info.Fee != nil {
				fee = uint32(info.Fee.Uint64())
			}
			pools = append(pools, OnchainPoolInfo{
				Index:     uint64(i) + uint64(idx),
				Pool:      info.Pool,
				PoolType:  info.PoolType,
				Token0:    info.Token0,
				Token1:    info.Token1,
				Decimals0: info.Decimals0,
				Decimals1: info.Decimals1,
				Fee:       fee,
				Active:    info.Active,
			})
		}
	}

	// Dedup: skip duplicate pool addresses (same contract registered at multiple indices).
	// Keep first occurrence (lowest index). Duplicates cause fake cross-DEX routes
	// where both hops go through the same pool → guaranteed fee loss.
	seenAddr := make(map[common.Address]bool, len(pools))
	dedupPools := make([]OnchainPoolInfo, 0, len(pools))
	dupCount := 0
	for _, p := range pools {
		if seenAddr[p.Pool] {
			dupCount++
			continue
		}
		seenAddr[p.Pool] = true
		dedupPools = append(dedupPools, p)
	}
	if dupCount > 0 {
		logger.Warn("[BSC] Skipped duplicate pool addresses from contract",
			logger.Int("duplicates", dupCount),
			logger.Int("unique", len(dedupPools)),
			logger.Int("total_in_contract", len(pools)),
		)
	}
	pools = dedupPools

	// filter out blacklisted tokens using unified snapshot (perm + temp + dynamic)
	bl := boe.getBlacklistSnapshot()
	if len(bl) > 0 {
		filtered := make([]OnchainPoolInfo, 0, len(pools))
		for _, p := range pools {
			if _, blocked := bl[p.Token0]; blocked {
				continue
			}
			if _, blocked := bl[p.Token1]; blocked {
				continue
			}
			filtered = append(filtered, p)
		}
		pools = filtered
	}

	// build O(1) address→index map
	addrMap := make(map[common.Address]int, len(pools))
	for i, p := range pools {
		addrMap[p.Pool] = i
	}

	boe.poolsMu.Lock()
	boe.pools = pools
	boe.poolAddrToIdx = addrMap
	boe.poolsMu.Unlock()
	boe.poolsVersion.Add(1)

	logger.Info("[BSC] Loaded pools from contract into executor",
		logger.Int("total", len(pools)),
		logger.Int64("contract_count", count),
		logger.Int("duplicates_skipped", dupCount),
	)

	return nil
}

// getBlacklistSnapshot builds a unified blacklist from permBlacklist + tempBlacklist + blacklist.
// tempBlacklist was loaded/saved but never enforced. Now included in snapshot.
func (boe *BSCOnchainExecutor) getBlacklistSnapshot() map[common.Address]struct{} {
	now := time.Now()

	// Start with permanent blacklist
	boe.permBlacklistMu.RLock()
	snapshot := make(map[common.Address]struct{}, len(boe.permBlacklist))
	for token := range boe.permBlacklist {
		snapshot[token] = struct{}{}
	}
	boe.permBlacklistMu.RUnlock()

	// Add TTL-based temp blacklist
	boe.tempBlacklistMu.RLock()
	for token, expiry := range boe.tempBlacklist {
		if now.Before(expiry) {
			snapshot[token] = struct{}{}
		}
	}
	boe.tempBlacklistMu.RUnlock()

	// Add TTL-based dynamic blacklist (honeypot detections)
	boe.blacklistMu.RLock()
	for token, expiry := range boe.blacklist {
		if now.Before(expiry) {
			snapshot[token] = struct{}{}
		}
	}
	boe.blacklistMu.RUnlock()

	return snapshot
}

// getDeactivatedPools returns pool addresses that are deactivated ().
func (boe *BSCOnchainExecutor) getDeactivatedPools() map[common.Address]struct{} {
	boe.poolDeactivationsMu.RLock()
	defer boe.poolDeactivationsMu.RUnlock()

	result := make(map[common.Address]struct{}, len(boe.poolDeactivations))
	for addr := range boe.poolDeactivations {
		result[addr] = struct{}{}
	}
	return result
}

// reserveFingerprint stores a compact fingerprint for reserve delta detection.
// Uses both Uint64 (low 64 bits) and BitLen to catch changes in large reserves (>2^64).
type reserveFingerprint struct {
	R0Low    uint64
	R1Low    uint64
	R0BitLen int
	R1BitLen int
}

func makeFingerprint(res *OnchainReserveData) reserveFingerprint {
	var f reserveFingerprint
	if res.Reserve0 != nil {
		f.R0Low = res.Reserve0.Uint64()
		f.R0BitLen = res.Reserve0.BitLen()
	}
	if res.Reserve1 != nil {
		f.R1Low = res.Reserve1.Uint64()
		f.R1BitLen = res.Reserve1.BitLen()
	}
	return f
}

// findChangedPools compares current reserves with previous block's reserves.
// Returns indices of pools whose reserves changed.
func (boe *BSCOnchainExecutor) findChangedPools(reserveMap map[uint64]*OnchainReserveData) []uint64 {
	boe.prevReservesMu.Lock()
	defer boe.prevReservesMu.Unlock()

	if boe.prevReserves == nil {
		// First block — mark all as changed, store fingerprints
		boe.prevReserves = make(map[uint64]reserveFingerprint, len(reserveMap))
		changed := make([]uint64, 0, len(reserveMap))
		for idx, res := range reserveMap {
			boe.prevReserves[idx] = makeFingerprint(res)
			changed = append(changed, idx)
		}
		return changed
	}

	var changed []uint64
	for idx, res := range reserveMap {
		fp := makeFingerprint(res)
		prev, exists := boe.prevReserves[idx]
		if !exists || fp != prev {
			changed = append(changed, idx)
		}
		boe.prevReserves[idx] = fp
	}
	return changed
}

// rebuildGraph rebuilds the BSCGraph from currently registered pools.
// Pre-filters pools: blacklist, zero reserves, and USD liquidity < $500.
func (boe *BSCOnchainExecutor) rebuildGraph() {
	boe.poolsMu.RLock()
	pools := make([]OnchainPoolInfo, len(boe.pools))
	copy(pools, boe.pools)
	boe.poolsMu.RUnlock()

	if len(pools) == 0 {
		logger.Warn("[BSC] No pools to build graph from")
		return
	}

	// use unified blacklist snapshot (perm + temp + dynamic)
	bl := boe.getBlacklistSnapshot()

	// mark deactivated pools as inactive before graph build
	deactivated := boe.getDeactivatedPools()
	if len(deactivated) > 0 {
		for i := range pools {
			if _, skip := deactivated[pools[i].Pool]; skip {
				pools[i].Active = false
			}
		}
	}

	// Pre-filter pools by reserves and USD liquidity.
	// Without this, 75K+ pools (most with zero reserves or dust) flood the graph
	// and route builder, producing 500K+ garbage routes that waste CPU on sim.
	// IMPORTANT: Skip prefilter when reserves aren't loaded yet (cold start).
	// On cold start, pass all pools through — the graph builder handles zero-reserve
	// pools gracefully (they produce no profitable routes). Once reserves load on
	// first block scan, rebuildGraph() will filter properly.
	boe.reservesMu.RLock()
	resSnap := make(map[uint64]*OnchainReserveData, len(boe.reserves))
	for idx := range boe.reserves {
		resCopy := boe.reserves[idx]
		resSnap[resCopy.PoolIndex] = &resCopy
	}
	haveReserves := len(resSnap) > 0
	boe.reservesMu.RUnlock()

	var filtered []OnchainPoolInfo
	skippedBlacklist := 0
	skippedNoRes := 0
	skippedLowLiq := 0

	if !haveReserves {
		// If we already have a warm graph (with reserve filtering), don't overwrite it
		// with a cold start graph. Cold start graphs have 69K+ pools with mostly dead reserves
		// vs warm graphs with 2-3K pools all with real liquidity.
		existingGraph := boe.graph.Load()
		if existingGraph != nil && existingGraph.GetRouteCount() > 0 {
			logger.Info("[BSC] Skipping cold-start graph rebuild — warm graph already active",
				logger.Int("existing_routes", existingGraph.GetRouteCount()),
				logger.Int("new_pools_would_be", len(pools)),
			)
			return
		}
		// Cold start: no reserves yet.
		// on cold start, only include pools where at least one token
		// is a base token (WBNB, USDT, USDC, BUSD, etc.). This prevents 75K
		// unfiltered pools from flooding the graph with garbage routes.
		// Also skip inactive pools. The first block scan will load reserves,
		// and subsequent rebuildGraph() calls will use the full liquidity filter.
		baseTokenList := bscBaseTokens()
		baseTokens := make(map[common.Address]struct{}, len(baseTokenList))
		for _, bt := range baseTokenList {
			baseTokens[bt] = struct{}{}
		}
		skippedColdFilter := 0
		filtered = make([]OnchainPoolInfo, 0, len(pools)/2)
		for _, p := range pools {
			if !p.Active {
				skippedColdFilter++
				continue
			}
			if _, ok := bl[p.Token0]; ok {
				skippedBlacklist++
				continue
			}
			if _, ok := bl[p.Token1]; ok {
				skippedBlacklist++
				continue
			}
			// On cold start, require at least one base token per pool
			_, t0Base := baseTokens[p.Token0]
			_, t1Base := baseTokens[p.Token1]
			if !t0Base && !t1Base {
				skippedColdFilter++
				continue
			}
			filtered = append(filtered, p)
		}
		logger.Info("[BSC][GRAPH-PREFILTER] Cold start — base-token filter applied (no reserves yet)",
			logger.Int("before", len(pools)),
			logger.Int("after", len(filtered)),
			logger.Int("skipped_blacklist", skippedBlacklist),
			logger.Int("skipped_cold_filter", skippedColdFilter),
		)
	} else {
		oracle := boe.priceOracle
		minLiqUSD := decimal.NewFromInt(100) // Lower threshold: $100 keeps more cross-DEX pairs for arb
		filtered = make([]OnchainPoolInfo, 0, len(pools)/4)

		for _, p := range pools {
			// Early blacklist skip
			if _, ok := bl[p.Token0]; ok {
				skippedBlacklist++
				continue
			}
			if _, ok := bl[p.Token1]; ok {
				skippedBlacklist++
				continue
			}

			res, ok := resSnap[p.Index]
			if !ok || !res.Success {
				skippedNoRes++
				continue
			}

			// Check non-zero reserves by pool type
			hasLiq := false
			switch p.PoolType {
			case 0, 2: // V2 / Solidly
				hasLiq = res.Reserve0 != nil && res.Reserve1 != nil &&
					res.Reserve0.Sign() > 0 && res.Reserve1.Sign() > 0
			case 1: // V3
				hasLiq = res.Liquidity != nil && res.Liquidity.Sign() > 0
			case 3: // DODO
				hasLiq = (res.ReserveX != nil && res.ReserveX.Sign() > 0) ||
					(res.ReserveY != nil && res.ReserveY.Sign() > 0)
			}
			if !hasLiq {
				skippedNoRes++
				continue
			}

			// Estimate USD liquidity — skip dust pools < $500
			if oracle != nil {
				poolUSD := boe.estimatePoolUSD(&p, res, oracle)
				if poolUSD.IsPositive() && poolUSD.LessThan(minLiqUSD) {
					skippedLowLiq++
					continue
				}
			}

			filtered = append(filtered, p)
		}

		// Count pool types in filtered set
		var v2Count, v3Count, solidlyCount, dodoCount int
		for _, p := range filtered {
			switch p.PoolType {
			case 0:
				v2Count++
			case 1:
				v3Count++
			case 2:
				solidlyCount++
			case 3:
				dodoCount++
			}
		}
		logger.Info("[BSC][GRAPH-PREFILTER]",
			logger.Int("before", len(pools)),
			logger.Int("after", len(filtered)),
			logger.Int("skipped_blacklist", skippedBlacklist),
			logger.Int("skipped_no_reserves", skippedNoRes),
			logger.Int("skipped_low_liq", skippedLowLiq),
			logger.Int("v2_pools", v2Count),
			logger.Int("v3_pools", v3Count),
			logger.Int("solidly_pools", solidlyCount),
			logger.Int("dodo_pools", dodoCount),
		)
	}

	maxHops := boe.config.Chains.BSC.Executor.MaxHops
	if maxHops <= 0 {
		if boe.config.Executor.MaxHopsBSC > 0 {
			maxHops = boe.config.Executor.MaxHopsBSC
		} else {
			maxHops = 3
		}
	}
	graph := NewBSCGraph(boe.priceOracle, boe.flashManager, maxHops)

	// Preserve token tax data from previous graph across rebuilds.
	// Tax data comes from the honeypot batch scanner and must survive graph rebuilds,
	// otherwise fee-on-transfer tokens would be simulated without tax deduction.
	if prevGraph := boe.graph.Load(); prevGraph != nil {
		prevGraph.tokenTaxesMu.RLock()
		if len(prevGraph.tokenTaxes) > 0 {
			taxes := make(map[common.Address]*BSCTokenTaxInfo, len(prevGraph.tokenTaxes))
			for addr, info := range prevGraph.tokenTaxes {
				taxes[addr] = info
			}
			graph.SetTokenTaxBatch(taxes)
		}
		prevGraph.tokenTaxesMu.RUnlock()
	}

	// Apply any buffered tax data that arrived before graph existed (e.g. from DB warmup).
	boe.pendingTaxesMu.Lock()
	if len(boe.pendingTaxes) > 0 {
		graph.SetTokenTaxBatch(boe.pendingTaxes)
		logger.Info("[BSC] Applied pending token tax data to graph",
			logger.Int("tokens", len(boe.pendingTaxes)),
		)
		boe.pendingTaxes = nil
	}
	boe.pendingTaxesMu.Unlock()

	graph.BuildFromPoolsEnhanced(filtered, bl)
	boe.graph.Store(graph)

	// Save as mempoolGraph if it has more route pools than the current one.
	// The unfiltered cold-start graph has ~9000 route pools, while the liquidity-
	// filtered graph has only ~755. The mempool backrun needs the larger set
	// to match victim swaps to arbitrage routes.
	newRPCount := graph.GetRoutePoolCount()
	if mpg := boe.mempoolGraph.Load(); mpg == nil || newRPCount > mpg.GetRoutePoolCount() {
		boe.mempoolGraph.Store(graph)
		logger.Info("[BSC] mempoolGraph updated (more route pools)",
			logger.Int("route_pools", newRPCount),
			logger.Int("routes", graph.GetRouteCount()),
		)
	}

	// Propagate token tax data to mempoolGraph (it may be a separate object).
	// The main graph gets fresh taxes each rebuild, but mempoolGraph is only
	// stored once (cold start) and won't be replaced by subsequent rebuilds.
	if mpg := boe.mempoolGraph.Load(); mpg != nil && mpg != graph {
		graph.tokenTaxesMu.RLock()
		if len(graph.tokenTaxes) > 0 {
			taxes := make(map[common.Address]*BSCTokenTaxInfo, len(graph.tokenTaxes))
			for addr, info := range graph.tokenTaxes {
				taxes[addr] = info
			}
			mpg.SetTokenTaxBatch(taxes)
		}
		graph.tokenTaxesMu.RUnlock()
	}

	graph.tokenTaxesMu.RLock()
	taxCount := len(graph.tokenTaxes)
	graph.tokenTaxesMu.RUnlock()
	logger.Info("[BSC] Graph rebuilt",
		logger.Int("pools", len(filtered)),
		logger.Int("routes", graph.GetRouteCount()),
		logger.Int("route_pools", newRPCount),
		logger.Int("token_taxes", taxCount),
	)

	// Rebuild mempool pair index (if mempool scanner active)
	if ms := boe.mempoolScanner; ms != nil {
		ms.RebuildPairIndex()
	}
}

// estimatePoolUSD estimates the USD value of a pool using price oracle.
// Returns -1 if neither token can be priced (keep the pool, don't reject unknown).
func (boe *BSCOnchainExecutor) estimatePoolUSD(p *OnchainPoolInfo, res *OnchainReserveData, oracle *BSCPriceOracle) decimal.Decimal {
	price0 := oracle.GetPrice(p.Token0)
	price1 := oracle.GetPrice(p.Token1)

	if price0.IsZero() && price1.IsZero() {
		return decimal.NewFromInt(-1) // unknown — keep
	}

	dec0 := bscTokenDecimalsFor(p.Token0)
	dec1 := bscTokenDecimalsFor(p.Token1)

	switch p.PoolType {
	case 0, 2: // V2 / Solidly
		if res.Reserve0 == nil || res.Reserve1 == nil {
			return decimal.Zero
		}
		if price0.IsPositive() {
			amt := decimal.NewFromBigInt(res.Reserve0, -int32(dec0))
			return amt.Mul(price0).Mul(decimal.NewFromInt(2))
		}
		if price1.IsPositive() {
			amt := decimal.NewFromBigInt(res.Reserve1, -int32(dec1))
			return amt.Mul(price1).Mul(decimal.NewFromInt(2))
		}
	case 1: // V3 — use liquidity as proxy; exact USD is complex
		// For V3, if we can't easily compute, keep the pool if it has liquidity > 0
		// (already filtered above). Return -1 to keep.
		return decimal.NewFromInt(-1)
	case 3: // DODO
		if res.ReserveX != nil && price0.IsPositive() {
			amt := decimal.NewFromBigInt(res.ReserveX, -int32(dec0))
			return amt.Mul(price0).Mul(decimal.NewFromInt(2))
		}
		if res.ReserveY != nil && price1.IsPositive() {
			amt := decimal.NewFromBigInt(res.ReserveY, -int32(dec1))
			return amt.Mul(price1).Mul(decimal.NewFromInt(2))
		}
	}
	return decimal.NewFromInt(-1) // unknown — keep
}

// TriggerGraphRebuild reloads pools from the contract and rebuilds the routing graph.
// Called by background registration goroutine when new pools are registered.
func (boe *BSCOnchainExecutor) TriggerGraphRebuild() {
	boe.loadPoolsFromFiltered()
	boe.rebuildGraph()
}

//  PRICE ORACLE & FLASH LIQUIDITY (H2 + )

// updatePriceOracle derives USD prices for ALL tokens via 2-pass reserve propagation.
// Replaces old 3-pair-only approach — now prices all 20 base tokens + any token
// that appears in a V2 pool with a known-price token.
func (boe *BSCOnchainExecutor) updatePriceOracle(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) {
	boe.priceOracle.DeriveAllPrices(reserves, pools)

	// Merge DexScreener prices as fallback (don't overwrite on-chain derived)
	boe.dexScreenerPricesMu.RLock()
	if len(boe.dexScreenerPrices) > 0 {
		for addr, price := range boe.dexScreenerPrices {
			existing := boe.priceOracle.GetPrice(addr)
			if existing.IsZero() {
				boe.priceOracle.SetPrice(addr, price)
			}
		}
	}
	boe.dexScreenerPricesMu.RUnlock()
}

// updateFlashLiquidity scans pool reserves to populate flash loan liquidity.
// PCS V3 flash uses real V3 pool addresses.
// Thena flash liquidity tracked.
// DODO flash liquidity tracked.
func (boe *BSCOnchainExecutor) updateFlashLiquidity(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) {
	type poolLiq struct {
		amount   *big.Int
		poolAddr common.Address
	}

	// Separate liquidity maps per flash source
	pcsV2Liq := make(map[common.Address]poolLiq)  // PCS V2 flash
	pcsV3Liq := make(map[common.Address]poolLiq)  // PCS V3 flash — REAL V3 pools
	biswapLiq := make(map[common.Address]poolLiq) // BiSwap flash
	thenaLiq := make(map[common.Address]poolLiq)  // Thena flash
	dodoLiq := make(map[common.Address]poolLiq)   // DODO flash

	boe.poolsMu.RLock()
	for idx, pool := range pools {
		if pool == nil || !pool.Active {
			continue
		}
		res, ok := reserves[idx]
		if !ok || res == nil {
			continue
		}

		factoryName := ""
		if boe.poolSyncer != nil {
			factoryName = boe.poolSyncer.GetPoolDEXName(pool.Pool)
		}

		switch pool.PoolType {
		case 0: // V2 pools
			if res.Reserve0 == nil || res.Reserve1 == nil ||
				res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
				continue
			}

			var liqMap map[common.Address]poolLiq
			if strings.Contains(factoryName, "biswap") {
				liqMap = biswapLiq
			} else {
				liqMap = pcsV2Liq
			}

			if cur, ok := liqMap[pool.Token0]; !ok || res.Reserve0.Cmp(cur.amount) > 0 {
				liqMap[pool.Token0] = poolLiq{amount: new(big.Int).Set(res.Reserve0), poolAddr: pool.Pool}
			}
			if cur, ok := liqMap[pool.Token1]; !ok || res.Reserve1.Cmp(cur.amount) > 0 {
				liqMap[pool.Token1] = poolLiq{amount: new(big.Int).Set(res.Reserve1), poolAddr: pool.Pool}
			}

		case 1: // V3 pools — track V3 pools for PCS V3 flash
			if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 ||
				res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
				continue
			}
			// Only PancakeSwap V3 pools can be used for PCS V3 flash
			if strings.Contains(factoryName, "pancakeswap_v3") {
				// Estimate token liquidity from V3 tick liquidity (rough proxy)
				// Use liquidity * sqrtPrice / Q96 for token0, liquidity * Q96 / sqrtPrice for token1
				q96 := new(big.Int).Lsh(big.NewInt(1), 96)
				// token0 liquidity ≈ L * Q96 / sqrtPrice
				t0Liq := new(big.Int).Mul(res.Liquidity, q96)
				t0Liq.Div(t0Liq, res.SqrtPriceX96)
				// token1 liquidity ≈ L * sqrtPrice / Q96
				t1Liq := new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
				t1Liq.Div(t1Liq, q96)

				if cur, ok := pcsV3Liq[pool.Token0]; !ok || t0Liq.Cmp(cur.amount) > 0 {
					pcsV3Liq[pool.Token0] = poolLiq{amount: t0Liq, poolAddr: pool.Pool}
				}
				if cur, ok := pcsV3Liq[pool.Token1]; !ok || t1Liq.Cmp(cur.amount) > 0 {
					pcsV3Liq[pool.Token1] = poolLiq{amount: t1Liq, poolAddr: pool.Pool}
				}
			}

		case 2: // Solidly (Thena) —
			if res.Reserve0 == nil || res.Reserve1 == nil ||
				res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
				continue
			}
			if strings.Contains(factoryName, "thena") {
				if cur, ok := thenaLiq[pool.Token0]; !ok || res.Reserve0.Cmp(cur.amount) > 0 {
					thenaLiq[pool.Token0] = poolLiq{amount: new(big.Int).Set(res.Reserve0), poolAddr: pool.Pool}
				}
				if cur, ok := thenaLiq[pool.Token1]; !ok || res.Reserve1.Cmp(cur.amount) > 0 {
					thenaLiq[pool.Token1] = poolLiq{amount: new(big.Int).Set(res.Reserve1), poolAddr: pool.Pool}
				}
			}

		case 3: // DODO —
			if res.ReserveX != nil && res.ReserveX.Sign() > 0 {
				if cur, ok := dodoLiq[pool.Token0]; !ok || res.ReserveX.Cmp(cur.amount) > 0 {
					dodoLiq[pool.Token0] = poolLiq{amount: new(big.Int).Set(res.ReserveX), poolAddr: pool.Pool}
				}
			}
			if res.ReserveY != nil && res.ReserveY.Sign() > 0 {
				if cur, ok := dodoLiq[pool.Token1]; !ok || res.ReserveY.Cmp(cur.amount) > 0 {
					dodoLiq[pool.Token1] = poolLiq{amount: new(big.Int).Set(res.ReserveY), poolAddr: pool.Pool}
				}
			}
		}
	}
	boe.poolsMu.RUnlock()

	// PCS V2 flash (Source=1)
	for token, liq := range pcsV2Liq {
		boe.flashManager.UpdateLiquidityWithPool(BSCFlashPCSV2, token, liq.amount, liq.poolAddr)
	}

	// PCS V3 flash (Source=0) — uses REAL V3 pool addresses
	for token, liq := range pcsV3Liq {
		boe.flashManager.UpdateLiquidityWithPool(BSCFlashPCSV3, token, liq.amount, liq.poolAddr)
	}

	// BiSwap flash (Source=3)
	for token, liq := range biswapLiq {
		boe.flashManager.UpdateLiquidityWithPool(BSCFlashBiSwap, token, liq.amount, liq.poolAddr)
	}

	// Thena flash (Source=4)
	for token, liq := range thenaLiq {
		boe.flashManager.UpdateLiquidityWithPool(BSCFlashThena, token, liq.amount, liq.poolAddr)
	}

	// DODO flash (Source=2)
	for token, liq := range dodoLiq {
		boe.flashManager.UpdateLiquidityWithPool(BSCFlashDODO, token, liq.amount, liq.poolAddr)
	}

	// AAVE V3: pool address is static (the AAVE V3 Pool contract)
	// use reasonable liquidity cap (1M tokens @ 18 decimals) instead of 10^24.
	// Actual flash loan capacity is limited by pool deposits. 1M is conservative upper bound.
	aavePool := common.HexToAddress(bscAAVEPool)
	aaveMaxLiq := new(big.Int).Exp(big.NewInt(10), big.NewInt(24), nil) // 1M tokens
	for _, baseToken := range bscBaseTokens() {
		boe.flashManager.UpdateLiquidityWithPool(BSCFlashAAVE, baseToken, aaveMaxLiq, aavePool)
	}
}

//  DEBUG & PERSISTENCE

// debugLog writes a JSON line to the debug log file.
func (boe *BSCOnchainExecutor) debugLog(blockNum uint64, opp *BSCOpportunity) {
	if boe.debugFile == nil {
		return
	}

	entry := map[string]interface{}{
		"ts":           time.Now().UTC().Format(time.RFC3339Nano),
		"block":        blockNum,
		"route":        opp.Route,
		"profit_usd":   opp.ProfitUSD.String(),
		"flash_token":  opp.FlashToken.Hex(),
		"flash_amount": opp.FlashAmount.String(),
		"flash_pool":   opp.FlashPool.Hex(),
		"gas_estimate": opp.GasEstimate,
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	data = append(data, '\n')
	boe.debugFile.Write(data)
}

// addRouteFail records a route failure with exponential backoff .
// Returns (cooldownBlocks, doBlacklist) — if doBlacklist=true, caller should
// permanently blacklist non-base tokens in the route and rebuild the graph.
func (boe *BSCOnchainExecutor) addRouteFail(route string, blockNum uint64, reason string) (uint64, bool) {
	boe.routeFailsMu.Lock()
	defer boe.routeFailsMu.Unlock()

	state, exists := boe.routeFails[route]
	if !exists {
		state = &routeFailState{}
		boe.routeFails[route] = state
	}

	// If previously blacklisted but cooldown expired, this is a retry — reset
	if state.Blacklisted {
		return 0, false
	}

	state.TotalFails++
	state.LastFailAt = time.Now()

	cooldown := routeFailCooldownBlocks(state.TotalFails)
	doBlacklist := false

	// Base-token-only routes (WBNB->USDT->WBNB) fail due to normal market efficiency
	// (tiny margins evaporate before eth_call), NOT honeypots. Use progressive cooldown
	// but never blacklist — these are our MOST IMPORTANT routes.
	if isBaseTokenOnlyRoute(route) {
		// Progressive: 5→20→100→500 blocks (15s → 1min → 5min → 25min)
		switch {
		case state.TotalFails <= 1:
			cooldown = 5
		case state.TotalFails <= 3:
			cooldown = 20
		case state.TotalFails <= 10:
			cooldown = 100
		default:
			cooldown = 500
		}
		state.CooldownEnd = blockNum + cooldown
		return cooldown, false // never blacklist base-token routes
	}

	if state.TotalFails >= 100 {
		// 100+ total failures → blacklist non-base tokens in route
		// (tokens, not the route itself — route can still be retried after cooldown)
		doBlacklist = true
		state.CooldownEnd = blockNum + cooldown // 5000 blocks, NOT permanent

		logger.Warn("[BSC] Route tokens blacklisted (100+ failures), cooldown applied",
			logger.String("route", route),
			logger.Int("total_fails", state.TotalFails),
			logger.String("reason", reason),
		)
	} else {
		state.CooldownEnd = blockNum + cooldown

		logger.Info("[BSC] Route cooldown (exponential backoff)",
			logger.String("route", route),
			logger.Int("total_fails", state.TotalFails),
			logger.Uint64("cooldown_blocks", cooldown),
			logger.Uint64("until_block", state.CooldownEnd),
			logger.String("reason", reason),
		)
	}

	return cooldown, doBlacklist
}

// isZeroOutputRevert detects error selector 0x4e88422a with actual=0 (first 32 bytes zero).
// This custom error (InsufficientOutput(uint256 actual, uint256 required)) fires when a swap
// returns 0 tokens — a hallmark of fee-on-transfer tokens that steal 100% on transfer.
func isZeroOutputRevert(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	// Look for the specific selector followed by 64 zero hex chars (uint256 = 0)
	idx := strings.Index(s, "4e88422a")
	if idx < 0 {
		return false
	}
	// After selector: 64 hex chars = 32 bytes of uint256.
	// If all zeros → actual output amount was 0.
	afterSel := s[idx+8:]
	if len(afterSel) < 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		if afterSel[i] != '0' {
			return false
		}
	}
	return true
}

// addRouteFailFast records a failure with immediate blacklisting (honeypot patterns).
// Used when error signature confirms fee-on-transfer or manipulated pool.
func (boe *BSCOnchainExecutor) addRouteFailFast(route string, blockNum uint64, reason string) {
	boe.routeFailsMu.Lock()
	defer boe.routeFailsMu.Unlock()

	state, exists := boe.routeFails[route]
	if !exists {
		state = &routeFailState{}
		boe.routeFails[route] = state
	}

	state.TotalFails += 3 // fast-track to high fail count
	state.LastFailAt = time.Now()
	state.Blacklisted = true
	state.CooldownEnd = 0

	logger.Warn("[BSC] Route fast-blacklisted (honeypot pattern)",
		logger.String("route", route),
		logger.Int("total_fails", state.TotalFails),
		logger.String("reason", reason),
	)
}

// IsRouteCoolingDown is the exported wrapper for pre-filtering in execution loop.
func (boe *BSCOnchainExecutor) IsRouteCoolingDown(route string, blockNum uint64) bool {
	return boe.isRouteCoolingDown(route, blockNum)
}

// LastBlock returns the last processed block number.
func (boe *BSCOnchainExecutor) LastBlock() uint64 {
	return boe.lastBlock.Load()
}

// isRouteCoolingDown checks if a route is in cooldown or permanently blacklisted.
func (boe *BSCOnchainExecutor) isRouteCoolingDown(route string, blockNum uint64) bool {
	boe.routeFailsMu.Lock()
	defer boe.routeFailsMu.Unlock()

	state, exists := boe.routeFails[route]
	if !exists {
		return false
	}
	if state.Blacklisted {
		return true
	}
	if state.CooldownEnd > 0 && blockNum >= state.CooldownEnd {
		// Cooldown expired → allow retry but DON'T reset fail counter.
		// TotalFails is only reset on success (cbRecordSuccess / recordRouteSuccess).
		// This prevents infinite loops: fail→5-block-cooldown→expire→reset→fail→5-block...
		state.CooldownEnd = 0
		return false
	}
	return blockNum < state.CooldownEnd
}

// recordRouteSuccess resets the fail counter for a route after a successful eth_call sim.
// This is the ONLY place where TotalFails is reset — never on cooldown expiry.
func (boe *BSCOnchainExecutor) recordRouteSuccess(route string) {
	boe.routeFailsMu.Lock()
	defer boe.routeFailsMu.Unlock()
	if state, exists := boe.routeFails[route]; exists && state.TotalFails > 0 {
		state.TotalFails = 0
		state.CooldownEnd = 0
	}
}

// saveRouteFails persists route failure state to disk.
// Debounced — saves at most once per 10 seconds to prevent I/O storms on rapid reverts.
func (boe *BSCOnchainExecutor) saveRouteFails() {
	now := time.Now().UnixNano()
	last := boe.lastRouteFailsSave.Load()
	if now-last < 10_000_000_000 { // 10 seconds in nanoseconds
		return
	}
	if !boe.lastRouteFailsSave.CompareAndSwap(last, now) {
		return // another goroutine won the race
	}
	boe.routeFailsMu.RLock()
	stateMap := make(map[string]routeFailStateJSON, len(boe.routeFails))
	for route, s := range boe.routeFails {
		stateMap[route] = routeFailStateJSON{
			TotalFails:  s.TotalFails,
			LastFailAt:  s.LastFailAt.Format(time.RFC3339),
			CooldownEnd: s.CooldownEnd,
			Blacklisted: s.Blacklisted,
		}
	}
	boe.routeFailsMu.RUnlock()

	data, err := json.MarshalIndent(stateMap, "", "  ")
	if err != nil {
		logger.Warn("[BSC] Failed to marshal route fails", logger.Err(err))
		return
	}
	if writeErr := os.WriteFile(bscRouteFailsPath, data, 0644); writeErr != nil {
		logger.Warn("[BSC] Failed to save route fails", logger.Err(writeErr))
	}
}

// loadRouteFails loads route failure state from disk.
func (boe *BSCOnchainExecutor) loadRouteFails() {
	data, err := os.ReadFile(bscRouteFailsPath)
	if err != nil {
		return // no file yet
	}

	var stateMap map[string]routeFailStateJSON
	if err := json.Unmarshal(data, &stateMap); err != nil {
		logger.Warn("[BSC] Failed to parse route fails", logger.Err(err))
		return
	}

	// AUTO-RESET: if routeFails file is older than 24 hours, reset everything.
	// After fixing safety margins and Thena fee, old cooldowns are invalid.
	if info, statErr := os.Stat(bscRouteFailsPath); statErr == nil {
		if time.Since(info.ModTime()) > 24*time.Hour {
			logger.Info("[BSC] routeFails file older than 24h, resetting all cooldowns",
				logger.String("file", bscRouteFailsPath),
				logger.String("age", time.Since(info.ModTime()).Truncate(time.Minute).String()),
			)
			_ = os.Remove(bscRouteFailsPath)
			return
		}
	}

	boe.routeFailsMu.Lock()
	loaded := 0
	skippedBase := 0
	skippedOld := 0
	for route, sj := range stateMap {
		t, _ := time.Parse(time.RFC3339, sj.LastFailAt)
		// Skip ALL entries older than 24 hours (including blacklisted — market conditions change)
		if time.Since(t) > 24*time.Hour {
			skippedOld++
			continue
		}
		// Don't persist cooldowns for base-token routes — they should retry immediately
		// on restart. These fail due to market efficiency, not honeypots.
		if isBaseTokenOnlyRoute(route) && !sj.Blacklisted {
			skippedBase++
			continue
		}
		boe.routeFails[route] = &routeFailState{
			TotalFails:  sj.TotalFails,
			LastFailAt:  t,
			CooldownEnd: sj.CooldownEnd,
			Blacklisted: sj.Blacklisted,
		}
		loaded++
	}
	// count blocked routes under the same lock, not after Unlock
	blockedCount := 0
	for _, state := range boe.routeFails {
		if state.TotalFails >= 3 {
			blockedCount++
		}
	}
	boe.routeFailsMu.Unlock()

	logger.Info("[BSC] Loaded route fail states",
		logger.Int("loaded", loaded),
		logger.Int("total_in_file", len(stateMap)),
		logger.Int("skipped_base_token", skippedBase),
		logger.Int("skipped_old_24h", skippedOld),
		logger.Int("in_cooldown_3plus_fails", blockedCount),
	)
}

// cleanupRouteFails removes expired non-blacklisted entries older than 1 hour.
func (boe *BSCOnchainExecutor) cleanupRouteFails() {
	boe.routeFailsMu.Lock()
	currentBlock := boe.lastBlock.Load()
	removed := 0
	for route, s := range boe.routeFails {
		if s.Blacklisted {
			continue // keep permanent blacklist entries
		}
		// Remove if cooldown expired AND entry is older than 1 hour
		if currentBlock > s.CooldownEnd && time.Since(s.LastFailAt) > time.Hour {
			delete(boe.routeFails, route)
			removed++
		}
	}
	boe.routeFailsMu.Unlock()

	if removed > 0 {
		logger.Debug("[BSC] Cleaned up expired route fail entries",
			logger.Int("removed", removed),
		)
	}
}

// loadBlacklists loads persistent blacklist files from disk.
func (boe *BSCOnchainExecutor) loadBlacklists() {
	// Load permanent blacklist
	if data, err := os.ReadFile("data/bsc_blacklist.json"); err == nil {
		var addrs []string
		if json.Unmarshal(data, &addrs) == nil {
			boe.permBlacklistMu.Lock()
			for _, a := range addrs {
				boe.permBlacklist[common.HexToAddress(a)] = struct{}{}
			}
			boe.permBlacklistMu.Unlock()
			logger.Info("[BSC] Loaded permanent blacklist",
				logger.Int("count", len(addrs)),
			)
			if len(addrs) > 50000 {
				logger.Warn("[BSC] Permanent blacklist is suspiciously large — likely contains false positives",
					logger.Int("count", len(addrs)),
				)
			}
		}
	}

	// Load pool deactivations
	if data, err := os.ReadFile("data/bsc_pool_deactivations.json"); err == nil {
		var deactivations map[string]string
		if json.Unmarshal(data, &deactivations) == nil {
			boe.poolDeactivationsMu.Lock()
			for addr, ts := range deactivations {
				t, _ := time.Parse(time.RFC3339, ts)
				boe.poolDeactivations[common.HexToAddress(addr)] = t
			}
			boe.poolDeactivationsMu.Unlock()
			logger.Info("[BSC] Loaded pool deactivations",
				logger.Int("count", len(deactivations)),
			)
		}
	}

	// Load temp blacklist
	if data, err := os.ReadFile("data/bsc_temp_blacklist.json"); err == nil {
		var temp map[string]string
		if json.Unmarshal(data, &temp) == nil {
			boe.tempBlacklistMu.Lock()
			for addr, ts := range temp {
				t, _ := time.Parse(time.RFC3339, ts)
				if time.Now().Before(t) {
					boe.tempBlacklist[common.HexToAddress(addr)] = t
				}
			}
			boe.tempBlacklistMu.Unlock()
			logger.Info("[BSC] Loaded temp blacklist",
				logger.Int("count", len(temp)),
			)
		}
	}
}

// saveBlacklists persists blacklists to disk.
func (boe *BSCOnchainExecutor) saveBlacklists() {
	// Save permanent blacklist
	boe.permBlacklistMu.RLock()
	addrs := make([]string, 0, len(boe.permBlacklist))
	for addr := range boe.permBlacklist {
		addrs = append(addrs, addr.Hex())
	}
	boe.permBlacklistMu.RUnlock()

	if data, err := json.MarshalIndent(addrs, "", "  "); err == nil {
		os.WriteFile("data/bsc_blacklist.json", data, 0644)
	}

	// Save pool deactivations
	boe.poolDeactivationsMu.RLock()
	deactivations := make(map[string]string, len(boe.poolDeactivations))
	for addr, t := range boe.poolDeactivations {
		deactivations[addr.Hex()] = t.Format(time.RFC3339)
	}
	boe.poolDeactivationsMu.RUnlock()

	if data, err := json.MarshalIndent(deactivations, "", "  "); err == nil {
		os.WriteFile("data/bsc_pool_deactivations.json", data, 0644)
	}

	// Save temp blacklist
	boe.tempBlacklistMu.RLock()
	temp := make(map[string]string, len(boe.tempBlacklist))
	for addr, t := range boe.tempBlacklist {
		temp[addr.Hex()] = t.Format(time.RFC3339)
	}
	boe.tempBlacklistMu.RUnlock()

	if data, err := json.MarshalIndent(temp, "", "  "); err == nil {
		os.WriteFile("data/bsc_temp_blacklist.json", data, 0644)
	}
}

// cleanKnownGoodTokensFromBlacklist removes known-good tokens from all blacklists.
// Called at startup after loadBlacklists().
func (boe *BSCOnchainExecutor) cleanKnownGoodTokensFromBlacklist() {
	removedPerm := 0
	boe.permBlacklistMu.Lock()
	for addr := range boe.permBlacklist {
		if _, isKnown := boe.knownGoodTokens[addr]; isKnown {
			delete(boe.permBlacklist, addr)
			removedPerm++
		}
	}
	boe.permBlacklistMu.Unlock()

	removedTemp := 0
	boe.tempBlacklistMu.Lock()
	for addr := range boe.tempBlacklist {
		if _, isKnown := boe.knownGoodTokens[addr]; isKnown {
			delete(boe.tempBlacklist, addr)
			removedTemp++
		}
	}
	boe.tempBlacklistMu.Unlock()

	removedDyn := 0
	boe.blacklistMu.Lock()
	for addr := range boe.blacklist {
		if _, isKnown := boe.knownGoodTokens[addr]; isKnown {
			delete(boe.blacklist, addr)
			removedDyn++
		}
	}
	boe.blacklistMu.Unlock()

	total := removedPerm + removedTemp + removedDyn
	if total > 0 {
		boe.saveBlacklists()
		logger.Info("[BSC] Cleaned known-good tokens from blacklists",
			logger.Int("removed_perm", removedPerm),
			logger.Int("removed_temp", removedTemp),
			logger.Int("removed_dyn", removedDyn),
		)
	}
}

//  STATS

// GetStats returns executor statistics.
func (boe *BSCOnchainExecutor) GetStats() map[string]uint64 {
	return map[string]uint64{
		"total_scans":   boe.totalScans.Load(),
		"total_opps":    boe.totalOpps.Load(),
		"total_execs":   boe.totalExecs.Load(),
		"total_reverts": boe.totalReverts.Load(),
		"last_block":    boe.lastBlock.Load(),
	}
}

// GetGraph returns the current BSC graph (for mempool scanner access).
func (boe *BSCOnchainExecutor) GetGraph() *BSCGraph {
	return boe.graph.Load()
}

// GetPriceOracle returns the BSC price oracle.
func (boe *BSCOnchainExecutor) GetPriceOracle() *BSCPriceOracle {
	return boe.priceOracle
}

//  DIRECT RPC RESERVE SCANNING (bypass contract registration)

// loadPoolsFromFiltered converts the pool syncer's filteredPools into boe.pools
// directly, bypassing contract registration. Used when the wallet has insufficient
// BNB for pool registration but filtered pools are available from DB/factory discovery.
func (boe *BSCOnchainExecutor) loadPoolsFromFiltered() {
	if boe.poolSyncer == nil {
		logger.Warn("[BSC] loadPoolsFromFiltered: pool syncer is nil")
		return
	}

	filtered := boe.poolSyncer.GetFilteredPools()
	if len(filtered) == 0 {
		logger.Warn("[BSC] loadPoolsFromFiltered: no filtered pools available")
		return
	}

	pools := make([]OnchainPoolInfo, 0, len(filtered))
	addrToIdx := make(map[common.Address]int, len(filtered))
	seen := make(map[common.Address]bool, len(filtered))

	for _, d := range filtered {
		if seen[d.Pool] {
			continue // dedup
		}
		seen[d.Pool] = true

		idx := uint64(len(pools))
		pools = append(pools, OnchainPoolInfo{
			Index:     idx,
			Pool:      d.Pool,
			PoolType:  d.PoolType,
			Token0:    d.Token0,
			Token1:    d.Token1,
			Decimals0: d.Decimals0,
			Decimals1: d.Decimals1,
			Fee:       d.Fee,
			Active:    true,
			Stable:    d.Stable,
		})
		addrToIdx[d.Pool] = int(idx)
	}

	boe.poolsMu.Lock()
	boe.pools = pools
	boe.poolAddrToIdx = addrToIdx
	boe.poolsMu.Unlock()
	boe.poolsVersion.Add(1)

	boe.useDirectRPC = true

	logger.Info("[BSC] Loaded pools from filteredPools (direct RPC mode)",
		logger.Int("pools", len(pools)),
		logger.Int("filtered_total", len(filtered)),
	)

	// Verify and correct Stable flag for all type=2 (Solidly) pools via multicall.
	// The Stable flag determines whether Go uses the stable formula (x³y+xy³=k) or V2 (xy=k).
	// If wrong, Go massively overestimates output for stable pools → phantom profits → reverts.
	boe.verifySolidlyStableFlags()
}

// verifySolidlyStableFlags batch-queries stable() on all type=2 pools via multicall
// and corrects pool.Stable if it doesn't match the on-chain value.
// This prevents phantom profits from applying the V2 formula to stable pools.
func (boe *BSCOnchainExecutor) verifySolidlyStableFlags() {
	boe.poolsMu.RLock()
	var solidlyIdxs []int
	for i, p := range boe.pools {
		if p.PoolType == 2 {
			solidlyIdxs = append(solidlyIdxs, i)
		}
	}
	boe.poolsMu.RUnlock()

	if len(solidlyIdxs) == 0 {
		return
	}

	// Build multicall: stable() for each Solidly pool
	stableSelector := common.Hex2Bytes("22be3de1") // stable() — correct selector
	calls := make([]evm.Multicall3Call, len(solidlyIdxs))
	for i, idx := range solidlyIdxs {
		callData := make([]byte, 4)
		copy(callData, stableSelector)
		boe.poolsMu.RLock()
		calls[i] = evm.Multicall3Call{
			Target:       boe.pools[idx].Pool,
			AllowFailure: true,
			CallData:     callData,
		}
		boe.poolsMu.RUnlock()
	}

	results, err := boe.evmClient.BatchCallContract(boe.ctx, calls, 200)
	if err != nil {
		logger.Warn("[BSC] verifySolidlyStableFlags multicall failed", logger.Err(err))
		return
	}

	corrected := 0
	stableCount := 0
	boe.poolsMu.Lock()
	for i, idx := range solidlyIdxs {
		if i >= len(results) {
			break
		}
		onChainStable := false
		if results[i].Success && len(results[i].ReturnData) >= 32 {
			if new(big.Int).SetBytes(results[i].ReturnData).Sign() != 0 {
				onChainStable = true
			}
		}
		if onChainStable {
			stableCount++
		}
		if boe.pools[idx].Stable != onChainStable {
			boe.pools[idx].Stable = onChainStable
			corrected++
		}
	}
	boe.poolsMu.Unlock()

	logger.Info("[BSC] Solidly stable flag verification complete",
		logger.Int("total_solidly", len(solidlyIdxs)),
		logger.Int("stable", stableCount),
		logger.Int("volatile", len(solidlyIdxs)-stableCount),
		logger.Int("corrected", corrected),
	)
}

// FastTrackNewPool immediately adds a newly discovered pool to pools[] and reserves[],
// fetches its reserves via eth_call, and rebuilds the mempool scanner's pair index.
// This allows the mempool scanner to detect backrun opportunities on brand-new pools
// within seconds of PairCreated, without waiting for batch registration.
func (boe *BSCOnchainExecutor) FastTrackNewPool(pool DiscoveredPool) {
	// Check if already in pools
	boe.poolsMu.RLock()
	if _, exists := boe.poolAddrToIdx[pool.Pool]; exists {
		boe.poolsMu.RUnlock()
		return // already tracked
	}
	boe.poolsMu.RUnlock()

	// Assign next index
	boe.poolsMu.Lock()
	// Re-check under write lock
	if _, exists := boe.poolAddrToIdx[pool.Pool]; exists {
		boe.poolsMu.Unlock()
		return
	}
	newIdx := uint64(len(boe.pools))
	newPool := OnchainPoolInfo{
		Index:     newIdx,
		Pool:      pool.Pool,
		PoolType:  pool.PoolType,
		Token0:    pool.Token0,
		Token1:    pool.Token1,
		Decimals0: pool.Decimals0,
		Decimals1: pool.Decimals1,
		Fee:       pool.Fee,
		Active:    true,
		Stable:    pool.Stable,
	}
	boe.pools = append(boe.pools, newPool)
	boe.poolAddrToIdx[pool.Pool] = int(newIdx)
	boe.poolsMu.Unlock()
	boe.poolsVersion.Add(1)

	// Fetch reserves via eth_call (V2: getReserves)
	var resData OnchainReserveData
	resData.PoolIndex = newIdx
	resData.Success = false

	if pool.PoolType == 0 || pool.PoolType == 2 {
		// V2/Solidly: getReserves() → (uint112, uint112, uint32)
		getReservesData := []byte{0x09, 0x02, 0xf1, 0xac} // getReserves() selector
		result, err := boe.evmClient.CallContract(boe.ctx, ethereum.CallMsg{
			To:   &pool.Pool,
			Data: getReservesData,
		})
		if err == nil && len(result) >= 64 {
			r0 := new(big.Int).SetBytes(result[0:32])
			r1 := new(big.Int).SetBytes(result[32:64])
			resData.Reserve0 = r0
			resData.Reserve1 = r1
			resData.Success = true
		}
	}

	if resData.Success {
		boe.reservesMu.Lock()
		reserveIdx := len(boe.reserves)
		boe.reserves = append(boe.reserves, resData)
		// Update reserveAddrToIdx so handleSyncEvent can find this pool.
		// Without this, Sync events for fast-tracked pools are silently dropped.
		if boe.reserveAddrToIdx != nil {
			boe.reserveAddrToIdx[pool.Pool] = reserveIdx
		}
		boe.reservesMu.Unlock()
	}

	// Rebuild mempool scanner's pair index to include the new pool
	if boe.mempoolScanner != nil {
		boe.mempoolScanner.RebuildPairIndex()
	}

	count := boe.fastTrackCount.Add(1)
	logger.Info("[BSC] Fast-tracked new pool",
		logger.String("pool", pool.Pool.Hex()[:18]),
		logger.String("token0", pool.Token0.Hex()[:10]),
		logger.String("token1", pool.Token1.Hex()[:10]),
		logger.Uint64("index", newIdx),
		logger.Bool("has_reserves", resData.Success),
		logger.String("factory", pool.Factory),
		logger.Uint64("fast_track_total", count),
	)

	// Trigger async graph rebuild every 10 fast-tracked pools
	// so that new pools participate in regular block-scan arbitrage routes.
	if count%10 == 0 {
		go func() {
			logger.Info("[BSC] Rebuilding graph after fast-tracking pools",
				logger.Uint64("fast_track_total", count),
			)
			boe.rebuildGraph()
		}()
	}
}

// scanReservesDirectRPC reads reserves only for route-participating pools via Multicall3.
// After graph build, routePoolSet contains ~5-15k pools (out of 79k total) that
// actually participate in at least one arbitrage route. Scanning only those
// reduces Multicall calls 5-10x, saving CPU/RAM and bringing scan time under 500ms.
//
// V2/Solidly: getReserves() → (uint112, uint112, uint32)
// V3: slot0() → (uint160 sqrtPriceX96, int24 tick, ...) + liquidity() → uint128
// DODO: _BASE_RESERVE_() + _QUOTE_RESERVE_()
func (boe *BSCOnchainExecutor) scanReservesDirectRPC() ([]OnchainReserveData, error) {
	return boe.scanReservesDirectRPCInternal(false)
}

// scanReservesDirectRPCAll scans ALL pools (not just route pools).
// Used for periodic full re-scan to discover newly-active pools.
func (boe *BSCOnchainExecutor) scanReservesDirectRPCAll() ([]OnchainReserveData, error) {
	return boe.scanReservesDirectRPCInternal(true)
}

func (boe *BSCOnchainExecutor) scanReservesDirectRPCInternal(scanAll bool) ([]OnchainReserveData, error) {
	boe.poolsMu.RLock()
	poolCount := len(boe.pools)
	if poolCount == 0 {
		boe.poolsMu.RUnlock()
		return nil, nil
	}
	allPools := make([]OnchainPoolInfo, poolCount)
	copy(allPools, boe.pools)
	boe.poolsMu.RUnlock()

	// Filter to only route-participating pools (fast path),
	// unless scanAll is requested (periodic full re-scan).
	var pools []OnchainPoolInfo
	if !scanAll {
		graph := boe.graph.Load()
		if graph != nil {
			rpSet := graph.GetRoutePoolSet()
			if rpSet != nil && len(rpSet) > 0 {
				pools = make([]OnchainPoolInfo, 0, len(rpSet))
				for _, p := range allPools {
					if _, inRoute := rpSet[p.Index]; inRoute {
						pools = append(pools, p)
					}
				}
			}
		}
	}
	if len(pools) == 0 {
		// Fallback: no route pool set yet (first scan before graph), or scanAll — scan all
		pools = allPools
	}

	// Function selectors (4 bytes each)
	sGetReserves := common.Hex2Bytes("0902f1ac")  // getReserves()
	sSlot0 := common.Hex2Bytes("3850c7bd")        // slot0()
	sLiquidity := common.Hex2Bytes("1a686502")    // liquidity()
	sBaseReserve := common.Hex2Bytes("7d721504")  // _BASE_RESERVE_()
	sQuoteReserve := common.Hex2Bytes("bbf5ce78") // _QUOTE_RESERVE_()
	sDODOi := common.Hex2Bytes("f811d692")        // _I_() — DODO oracle price
	sDODOk := common.Hex2Bytes("ec2fd46d")        // _K_() — DODO slippage coefficient
	sBaseTarget := common.Hex2Bytes("e539ef49")   // _BASE_TARGET_() — target base reserve
	sQuoteTarget := common.Hex2Bytes("77f58657")  // _QUOTE_TARGET_() — target quote reserve

	// Build calls grouped by type
	type callInfo struct {
		poolLocalIdx int    // index in pools[]
		callType     string // "v2", "v3_slot0", "v3_liq", "dodo_base", "dodo_quote"
	}

	scanCount := len(pools)
	calls := make([]evm.Multicall3Call, 0, scanCount*2)
	callInfos := make([]callInfo, 0, scanCount*2)

	for i, p := range pools {
		switch p.PoolType {
		case 0, 2: // V2, Solidly — single getReserves() call
			calls = append(calls, evm.Multicall3Call{
				Target: p.Pool, AllowFailure: true, CallData: sGetReserves,
			})
			callInfos = append(callInfos, callInfo{i, "v2"})

		case 1: // V3 — slot0() + liquidity()
			calls = append(calls,
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sSlot0},
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sLiquidity},
			)
			callInfos = append(callInfos, callInfo{i, "v3_slot0"}, callInfo{i, "v3_liq"})

		case 3: // DODO — reserves + PMM params + target reserves (for DODOMath zero check)
			calls = append(calls,
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sBaseReserve},
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sQuoteReserve},
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sDODOi},
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sDODOk},
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sBaseTarget},
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sQuoteTarget},
			)
			callInfos = append(callInfos, callInfo{i, "dodo_base"}, callInfo{i, "dodo_quote"},
				callInfo{i, "dodo_i"}, callInfo{i, "dodo_k"},
				callInfo{i, "dodo_base_target"}, callInfo{i, "dodo_quote_target"})
		}
	}

	if len(calls) == 0 {
		return nil, nil
	}

	// wrap Multicall3 with context timeout to prevent hanging
	// if RPC becomes unresponsive. Without this, an entire block cycle is blocked.
	callCtx, callCancel := context.WithTimeout(boe.ctx, 5*time.Second)
	defer callCancel()

	// Execute via Multicall3 with batching (2000 calls per batch — reduces round-trips.
	// With route-pool filtering (~10k pools), this means ~5-6 batches instead of ~20).
	results, err := evm.Multicall3Aggregate(callCtx, boe.evmClient, calls, 2000)
	if err != nil {
		return nil, fmt.Errorf("multicall3 direct reserve scan: %w", err)
	}

	// Parse results into OnchainReserveData
	reserves := make([]OnchainReserveData, scanCount)
	for i := range reserves {
		reserves[i].PoolIndex = pools[i].Index
	}

	// Temporary storage for V3 slot0 data (need to combine with liquidity)
	type v3Partial struct {
		sqrtPrice *big.Int
		tick      int32
	}
	v3Slots := make(map[int]v3Partial)

	// Temporary storage for DODO base reserves
	dodoBase := make(map[int]*big.Int)

	for ci, ci2 := range callInfos {
		if ci >= len(results) || !results[ci].Success || len(results[ci].ReturnData) == 0 {
			continue
		}
		data := results[ci].ReturnData
		idx := ci2.poolLocalIdx

		switch ci2.callType {
		case "v2":
			// getReserves() returns: uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast
			if len(data) >= 96 {
				r0 := new(big.Int).SetBytes(data[0:32])
				r1 := new(big.Int).SetBytes(data[32:64])
				ts := new(big.Int).SetBytes(data[64:96])
				reserves[idx].Success = true
				reserves[idx].Reserve0 = r0
				reserves[idx].Reserve1 = r1
				reserves[idx].BlockTimestampLast = uint32(ts.Uint64())
				// Propagate stable flag from pool discovery (Solidly pools)
				reserves[idx].IsStable = pools[idx].Stable
			}

		case "v3_slot0":
			// slot0() returns: uint160 sqrtPriceX96, int24 tick, ...
			if len(data) >= 64 {
				sqrtPrice := new(big.Int).SetBytes(data[0:32])
				tickBig := new(big.Int).SetBytes(data[32:64])
				// Tick is signed int24 — handle two's complement
				if len(data) >= 33 && data[32]&0x80 != 0 {
					max256 := new(big.Int).Lsh(big.NewInt(1), 256)
					tickBig.Sub(tickBig, max256)
				}
				tick := int32(tickBig.Int64())
				if sqrtPrice.Sign() > 0 {
					v3Slots[idx] = v3Partial{sqrtPrice: sqrtPrice, tick: tick}
				}
			}

		case "v3_liq":
			// liquidity() returns: uint128
			if len(data) >= 32 {
				liq := new(big.Int).SetBytes(data[0:32])
				if s, ok := v3Slots[idx]; ok {
					reserves[idx].Success = true
					reserves[idx].SqrtPriceX96 = s.sqrtPrice
					reserves[idx].Tick = s.tick
					reserves[idx].Liquidity = liq
				}
			}

		case "dodo_base":
			// _BASE_RESERVE_() returns: uint256
			if len(data) >= 32 {
				dodoBase[idx] = new(big.Int).SetBytes(data[0:32])
			}

		case "dodo_quote":
			// _QUOTE_RESERVE_() returns: uint256
			// DODO reserves map to ReserveX/ReserveY (not Reserve0/Reserve1!)
			// — matches contract scanReserves which stores them as BaseReserve/QuoteReserve
			if len(data) >= 32 {
				quoteRes := new(big.Int).SetBytes(data[0:32])
				if baseRes, ok := dodoBase[idx]; ok {
					reserves[idx].Success = true
					reserves[idx].ReserveX = baseRes
					reserves[idx].ReserveY = quoteRes
				}
			}

		case "dodo_i":
			// _I_() returns oracle price (uint256, 18 decimals for same-decimal pairs)
			if len(data) >= 32 {
				reserves[idx].DODOi = new(big.Int).SetBytes(data[0:32])
			}

		case "dodo_k":
			// _K_() returns slippage coefficient (uint256, 0 = flat, 1e18 = constant-product)
			if len(data) >= 32 {
				reserves[idx].DODOk = new(big.Int).SetBytes(data[0:32])
			}

		case "dodo_base_target":
			// _BASE_TARGET_(): target base reserve. If 0, DODO PMM reverts with "DODOMath: should not be zero".
			if len(data) >= 32 {
				reserves[idx].DODOBaseT = new(big.Int).SetBytes(data[0:32])
			}

		case "dodo_quote_target":
			// _QUOTE_TARGET_(): target quote reserve. If 0, same DODOMath revert.
			if len(data) >= 32 {
				reserves[idx].DODOQuoteT = new(big.Int).SetBytes(data[0:32])
			}
		}
	}

	// Count successful reserves for logging
	var successCount int
	for _, r := range reserves {
		if r.Success {
			successCount++
		}
	}

	// boe.reserves must be a SEPARATE copy from the returned slice.
	// scanAndExecute reads the returned slice via reserveMap pointers while
	// handleSyncEvent concurrently writes to boe.reserves[ri].
	if scanAll {
		// Full scan: replace entire reserves array + rebuild addr→idx map
		reservesCopy := make([]OnchainReserveData, len(reserves))
		copy(reservesCopy, reserves)
		addrToIdx := make(map[common.Address]int, len(pools))
		for i, p := range pools {
			addrToIdx[p.Pool] = i
		}
		boe.reservesMu.Lock()
		boe.reserves = reservesCopy
		boe.reserveAddrToIdx = addrToIdx
		boe.reservesMu.Unlock()
	} else {
		// Route-only scan: MERGE fresh reserves into existing full array.
		// This prevents the feedback loop where route-only scan replaces the full
		// reserves array, causing non-route pools to lose reserves on graph rebuild,
		// which shrinks the graph, which shrinks the next scan, cascading to ~500 pools.
		boe.reservesMu.Lock()
		for i, p := range pools {
			if idx, ok := boe.reserveAddrToIdx[p.Pool]; ok && idx < len(boe.reserves) {
				boe.reserves[idx] = reserves[i]
			}
		}
		boe.reservesMu.Unlock()
	}

	if boe.totalScans.Load()%100 == 1 {
		logger.Info("[BSC] Direct RPC reserve scan complete",
			logger.Int("total_pools", poolCount),
			logger.Int("route_pools_scanned", scanCount),
			logger.Int("multicall_calls", len(calls)),
			logger.Int("success", successCount),
		)
	}

	return reserves, nil
}

// abs64 returns the absolute value of an int64.
func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

//  PENDING TX RECOVERY
//
//  Saves pending TX hashes to a file (data/bsc_pending_tx.json) before sending.
//  On restart, checks receipts for any pending TX to update PnL and detect
//  nonce issues. Prevents "orphaned" TX from being lost on restart.

const bscPendingTxFile = "data/bsc_pending_tx.json"

// savePendingTx appends a TX hash to the pending TX file.
func (boe *BSCOnchainExecutor) savePendingTx(txHash common.Hash) {
	hashes := boe.loadPendingTxHashes()
	hashes = append(hashes, txHash.Hex())

	data, err := json.Marshal(hashes)
	if err != nil {
		logger.Warn("[BSC] Failed to marshal pending TX", logger.Err(err))
		return
	}
	if err := os.WriteFile(bscPendingTxFile, data, 0644); err != nil {
		logger.Warn("[BSC] Failed to save pending TX file", logger.Err(err))
	}
}

// removePendingTx removes a TX hash from the pending TX file.
func (boe *BSCOnchainExecutor) removePendingTx(txHash common.Hash) {
	hashes := boe.loadPendingTxHashes()
	filtered := make([]string, 0, len(hashes))
	target := txHash.Hex()
	for _, h := range hashes {
		if h != target {
			filtered = append(filtered, h)
		}
	}
	data, err := json.Marshal(filtered)
	if err != nil {
		return
	}
	_ = os.WriteFile(bscPendingTxFile, data, 0644)
}

// loadPendingTxHashes reads the pending TX file.
func (boe *BSCOnchainExecutor) loadPendingTxHashes() []string {
	data, err := os.ReadFile(bscPendingTxFile)
	if err != nil {
		return nil
	}
	var hashes []string
	if err := json.Unmarshal(data, &hashes); err != nil {
		return nil
	}
	return hashes
}

// recoverPendingTx checks receipts for TX from previous run.
// Called once at startup to detect orphaned/stuck transactions.
func (boe *BSCOnchainExecutor) recoverPendingTx() {
	hashes := boe.loadPendingTxHashes()
	if len(hashes) == 0 {
		return
	}

	logger.Info("[BSC] FIND-021: Recovering pending TX from previous run",
		logger.Int("count", len(hashes)),
	)

	recovered := 0
	var remaining []string
	for _, hexHash := range hashes {
		txHash := common.HexToHash(hexHash)

		ctx, cancel := context.WithTimeout(boe.ctx, 5*time.Second)
		receipt, err := boe.evmClient.WaitForReceipt(ctx, txHash, 5*time.Second)
		cancel()

		if err != nil {
			// TX still pending or lost — keep in file for next restart
			remaining = append(remaining, hexHash)
			logger.Warn("[BSC] Pending TX not yet confirmed",
				logger.String("tx_hash", hexHash),
			)
			continue
		}

		recovered++
		if receipt.Status == types.ReceiptStatusSuccessful {
			logger.Info("[BSC] Recovered TX: SUCCESS",
				logger.String("tx_hash", hexHash),
				logger.Uint64("gas_used", receipt.GasUsed),
				logger.Uint64("block", receipt.BlockNumber.Uint64()),
			)
		} else {
			logger.Warn("[BSC] Recovered TX: REVERTED",
				logger.String("tx_hash", hexHash),
				logger.Uint64("gas_used", receipt.GasUsed),
				logger.Uint64("block", receipt.BlockNumber.Uint64()),
			)
		}
	}

	// Update file with only truly pending TX
	data, _ := json.Marshal(remaining)
	_ = os.WriteFile(bscPendingTxFile, data, 0644)

	logger.Info("[BSC] FIND-021: Pending TX recovery complete",
		logger.Int("recovered", recovered),
		logger.Int("still_pending", len(remaining)),
	)
}

//  DETECTOR OPPORTUNITY EXECUTION
//
//  Converts detector.Opportunity (from global detector pipeline) into BSC
//  on-chain execution. Analogous to AvalancheOnchainExecutor.ExecuteDetectorOpportunity.
//
//  Key differences from BSC's own scanAndExecute pipeline:
//    - Input is *detector.Opportunity (generic, cross-chain), not *BSCOpportunity
//    - Pool metadata (PoolType, Fee, ZeroForOne) looked up from boe.pools[]
//    - Flash token/amount computed from USD estimate + price oracle
//    - Reuses existing executeWithCheck simulation + TX sending logic

// normalizeTriangleKey returns a canonical key for a cyclic route (any rotation → same key).
// E.g. A→B→C→A, B→C→A→B, C→A→B→C all return the same key (sorted by smallest address first).
func normalizeTriangleKey(path []*detector.TradeLeg) string {
	tokens := make([]string, len(path))
	for i, leg := range path {
		tokens[i] = strings.ToLower(leg.TokenIn)
	}
	// Find the rotation starting with the lexicographically smallest token
	minIdx := 0
	for i := 1; i < len(tokens); i++ {
		if tokens[i] < tokens[minIdx] {
			minIdx = i
		}
	}
	// Build canonical key from that rotation
	var b strings.Builder
	for i := 0; i < len(tokens); i++ {
		if i > 0 {
			b.WriteByte('>')
		}
		b.WriteString(tokens[(minIdx+i)%len(tokens)])
	}
	return b.String()
}

// ExecuteDetectorOpportunity handles a detector-pipeline opportunity on BSC.
// Converts detector.Opportunity → BSCOpportunity and runs the same
// executeWithCheck simulation + TX flow as the native block scanner.
func (boe *BSCOnchainExecutor) ExecuteDetectorOpportunity(ctx context.Context, opp *detector.Opportunity, result *ExecutionResult) error {
	if opp == nil || len(opp.Path) == 0 {
		return fmt.Errorf("empty opportunity path")
	}

	boe.totalDetectorReceived.Add(1)
	logger.Info("[BSC-EXECUTOR] received opportunity from dispatch",
		logger.String("opp_id", opp.ID),
		logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
		logger.String("chain", opp.Chain),
		logger.String("min_profit", boe.minProfitUSD.String()),
		logger.Int("path_len", len(opp.Path)),
	)

	// Dedup: all rotations of the same triangle share a cooldown.
	// If ANY rotation already failed → skip all others.
	triangleKey := normalizeTriangleKey(opp.Path)
	blockNum := boe.lastBlock.Load()
	if boe.isRouteCoolingDown(triangleKey, blockNum) {
		result.Status = ExecutionStatusCancelled
		result.Error = "triangle rotation already cooling down"
		return nil
	}

	result.ExecutionMode = "onchain_forwarded"
	result.Chain = "bsc"

	// Step 0: Blacklist check
	blacklist := boe.getBlacklistSnapshot()
	for _, leg := range opp.Path {
		for _, addr := range []string{leg.TokenIn, leg.TokenOut} {
			if addr == "" {
				continue
			}
			tokenAddr := common.HexToAddress(addr)
			if _, banned := blacklist[tokenAddr]; banned {
				logger.Info("[BSC-DETECTOR] DROPPED: token is blacklisted",
					logger.String("opp_id", opp.ID),
					logger.String("token", addr),
				)
				result.Status = ExecutionStatusCancelled
				result.Error = fmt.Sprintf("dropped: token %s is blacklisted", addr)
				return nil
			}
		}
	}

	// Step 1: Map detector legs to DirectSwapStepParam
	// Build O(1) pool lookup from boe.pools
	boe.poolsMu.RLock()
	poolByAddr := make(map[common.Address]*OnchainPoolInfo, len(boe.pools))
	for i := range boe.pools {
		poolCopy := boe.pools[i]
		if poolCopy.Active {
			poolByAddr[poolCopy.Pool] = &poolCopy
		}
	}
	boe.poolsMu.RUnlock()

	if len(poolByAddr) == 0 {
		return fmt.Errorf("BSC pool list not built yet (executor still starting)")
	}

	steps := make([]DirectSwapStepParam, 0, len(opp.Path))
	var routeTokens []common.Address
	var routeParts []string

	for i, leg := range opp.Path {
		if leg.Pool == "" {
			return fmt.Errorf("leg %d has no pool address", i)
		}
		poolAddr := common.HexToAddress(leg.Pool)
		pool, ok := poolByAddr[poolAddr]
		if !ok {
			// Pool not in our registry — cannot execute
			logger.Info("[BSC-DETECTOR] pool not in registry, skipping",
				logger.String("opp_id", opp.ID),
				logger.String("pool", leg.Pool),
			)
			result.Status = ExecutionStatusCancelled
			result.Error = fmt.Sprintf("pool %s not registered on BSC executor", leg.Pool)
			return nil
		}

		// Determine swap direction
		tokenIn := common.HexToAddress(leg.TokenIn)
		zeroForOne := (tokenIn == pool.Token0)

		steps = append(steps, DirectSwapStepParam{
			Pool:         pool.Pool,
			PoolType:     pool.PoolType,
			ZeroForOne:   zeroForOne,
			Fee:          big.NewInt(int64(pool.Fee)),
			AmountOutMin: big.NewInt(0), // checked via minProfit in contract
		})

		// Collect tokens for blacklisting on failure
		if i == 0 {
			routeTokens = append(routeTokens, tokenIn)
			routeParts = append(routeParts, tokenIn.Hex()[:10])
		}
		tokenOut := common.HexToAddress(leg.TokenOut)
		routeTokens = append(routeTokens, tokenOut)
		routeParts = append(routeParts, tokenOut.Hex()[:10])
	}

	routeKey := strings.Join(routeParts, "->")

	// Duplicate pool check
	{
		seen := make(map[common.Address]bool, len(steps))
		for _, step := range steps {
			if seen[step.Pool] {
				logger.Info("[BSC-DETECTOR] DROPPED: duplicate pool in route",
					logger.String("opp_id", opp.ID),
					logger.String("dup_pool", step.Pool.Hex()),
				)
				result.Status = ExecutionStatusCancelled
				result.Error = fmt.Sprintf("dropped: duplicate pool %s", step.Pool.Hex())
				return nil
			}
			seen[step.Pool] = true
		}
	}

	// Step 2: Determine flash token
	// BSC base tokens are flash-loanable
	baseTokenSet := make(map[common.Address]bool)
	for _, bt := range bscBaseTokens() {
		baseTokenSet[bt] = true
	}

	flashToken := common.HexToAddress(opp.Path[0].TokenIn)
	if !baseTokenSet[flashToken] {
		// Try to find a base token in the path and rotate
		rotated := false
		for rotIdx := 1; rotIdx < len(opp.Path); rotIdx++ {
			candidate := common.HexToAddress(opp.Path[rotIdx].TokenIn)
			if baseTokenSet[candidate] {
				// Rotate path
				rotatedPath := make([]*detector.TradeLeg, 0, len(opp.Path))
				rotatedPath = append(rotatedPath, opp.Path[rotIdx:]...)
				rotatedPath = append(rotatedPath, opp.Path[:rotIdx]...)
				opp.Path = rotatedPath

				// Rebuild steps with rotated path
				steps = steps[:0]
				routeTokens = routeTokens[:0]
				routeParts = routeParts[:0]
				for i, leg := range opp.Path {
					poolAddr := common.HexToAddress(leg.Pool)
					pool, ok := poolByAddr[poolAddr]
					if !ok {
						result.Status = ExecutionStatusCancelled
						result.Error = fmt.Sprintf("pool %s not registered after rotation", leg.Pool)
						return nil
					}
					tokenIn := common.HexToAddress(leg.TokenIn)
					zeroForOne := (tokenIn == pool.Token0)
					steps = append(steps, DirectSwapStepParam{
						Pool:         pool.Pool,
						PoolType:     pool.PoolType,
						ZeroForOne:   zeroForOne,
						Fee:          big.NewInt(int64(pool.Fee)),
						AmountOutMin: big.NewInt(0),
					})
					if i == 0 {
						routeTokens = append(routeTokens, tokenIn)
						routeParts = append(routeParts, tokenIn.Hex()[:10])
					}
					tokenOut := common.HexToAddress(leg.TokenOut)
					routeTokens = append(routeTokens, tokenOut)
					routeParts = append(routeParts, tokenOut.Hex()[:10])
				}
				routeKey = strings.Join(routeParts, "->")

				flashToken = candidate
				opp.OptimalAmountIn = nil // force recalculation
				rotated = true

				logger.Info("[BSC-DETECTOR] Rotated path to use base token as flash",
					logger.String("opp_id", opp.ID),
					logger.String("flash_token", flashToken.Hex()),
					logger.Int("rotation_offset", rotIdx),
				)
				break
			}
		}
		if !rotated {
			result.Status = ExecutionStatusCancelled
			result.Error = "no flash-loanable base token in path"
			return nil
		}
	}

	// Step 3: Route cooldown check
	if boe.isRouteCoolingDown(routeKey, blockNum) {
		result.Status = ExecutionStatusCancelled
		result.Error = "route in cooldown"
		return nil
	}

	// Step 4: Calculate flash amount
	flashAmount := opp.OptimalAmountIn
	if flashAmount == nil || flashAmount.Sign() <= 0 {
		// Compute from USD estimate
		tokenDecimals := opp.Path[0].TokenInDec
		if tokenDecimals == 0 {
			tokenDecimals = 18 // BSC tokens are mostly 18 decimals
		}

		targetUSD := opp.OptimalAmountInUSD
		if targetUSD.IsZero() && opp.SpreadPct.IsPositive() {
			targetUSD = opp.EstimatedProfitUSD.Div(opp.SpreadPct).Mul(decimal.NewFromInt(100))
		}
		if targetUSD.IsZero() || targetUSD.LessThan(decimal.NewFromInt(10)) {
			targetUSD = decimal.NewFromInt(1000)
		}

		// Get flash token price in USD
		tokenPriceUSD := boe.getBNBPriceOrCached() // default for WBNB
		switch flashToken {
		case bscUSDT, bscUSDC, bscBUSD, bscDAI, bscTUSD, bscFRAX, bscUSDDe, bscFDUSD:
			tokenPriceUSD = decimal.NewFromInt(1)
		case bscWETH:
			if g := boe.graph.Load(); g != nil {
				if ep := g.tokenAmountToUSD(bscWETH, new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)); ep.IsPositive() {
					tokenPriceUSD = ep
				}
			}
		case bscBTCB:
			if g := boe.graph.Load(); g != nil {
				if bp := g.tokenAmountToUSD(bscBTCB, new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)); bp.IsPositive() {
					tokenPriceUSD = bp
				}
			}
		}

		if tokenPriceUSD.IsZero() || tokenPriceUSD.LessThan(decimal.NewFromFloat(0.01)) {
			tokenPriceUSD = boe.getBNBPriceOrCached() // use cached price, not hardcoded $600
		}

		tokenAmount := targetUSD.Div(tokenPriceUSD)
		scaleFactor := decimal.New(1, int32(tokenDecimals))
		rawDecimal := tokenAmount.Mul(scaleFactor)
		flashAmount = rawDecimal.BigInt()

		if flashAmount.Sign() <= 0 {
			flashAmount = new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(tokenDecimals)), nil)
		}

		// Dust check
		if tokenAmount.LessThan(decimal.NewFromFloat(0.001)) {
			result.Status = ExecutionStatusCancelled
			result.Error = fmt.Sprintf("flash amount is dust (%s tokens)", tokenAmount.StringFixed(6))
			return nil
		}

		logger.Info("[BSC-DETECTOR] Flash amount computed from USD",
			logger.String("opp_id", opp.ID),
			logger.String("target_usd", targetUSD.String()),
			logger.String("token_price", tokenPriceUSD.String()),
			logger.String("flash_amount", flashAmount.String()),
			logger.Int("decimals", int(tokenDecimals)),
		)
	}

	// Step 5: Select flash loan provider
	flashSel := boe.flashManager.SelectBestFlash(flashToken, flashAmount)
	if flashSel.Provider == nil {
		result.Status = ExecutionStatusCancelled
		result.Error = "no flash loan provider available"
		return nil
	}

	// Step 6: Circuit breaker check
	if boe.cbIsOpen() {
		result.Status = ExecutionStatusCancelled
		result.Error = "circuit breaker open"
		return nil
	}

	// Pending TX guard — skip if another TX is in flight
	if boe.isPendingTxActive(blockNum) {
		result.Status = ExecutionStatusCancelled
		result.Error = "pending TX active"
		return nil
	}

	// Step 6b: Pre-flight reserve refresh
	// Reuse main pipeline's preflight to catch stale reserves before expensive eth_call.
	{
		flashFee := CalculateBSCFlashFee(flashSel.Provider, flashAmount)

		// Inline gas estimate for detector path (no RouteStep/poolMap available)
		var gasEst uint64 = 60_000 // base TX overhead
		switch flashSel.Provider.Source {
		case BSCFlashPCSV3:
			gasEst += 80_000
		case BSCFlashDODO:
			gasEst += 60_000
		case BSCFlashBiSwap:
			gasEst += 50_000
		case BSCFlashPCSV2:
			gasEst += 50_000
		case BSCFlashThena:
			gasEst += 70_000
		case BSCFlashAAVE:
			gasEst += 100_000
		default:
			gasEst += 70_000
		}
		for _, s := range steps {
			switch s.PoolType {
			case 0:
				gasEst += 85_000
			case 1:
				gasEst += 180_000
			case 2:
				gasEst += 130_000
			case 3:
				gasEst += 110_000
			}
		}
		gasEst = gasEst * 115 / 100 // 15% buffer

		tempOpp := &BSCOpportunity{
			FlashToken:  flashToken,
			FlashAmount: flashAmount,
			FlashFee:    flashFee,
			Steps:       steps,
			Route:       routeKey,
			GasEstimate: gasEst,
			ProfitUSD:   opp.EstimatedProfitUSD,
		}
		pfPassed, pfProfitUSD := boe.preFlightCheck(tempOpp, boe.maxGasPrice)
		if !pfPassed {
			boe.totalPreflightReject.Add(1)
			boe.monitorEvents.Add(MonitorEvent{
				Time:         time.Now().UTC().Format(time.RFC3339Nano),
				Type:         "sim_fail",
				Chain:        "bsc",
				Route:        routeKey,
				ProfitUSD:    opp.EstimatedProfitUSD.StringFixed(2),
				Reason:       fmt.Sprintf("preflight: fresh_profit=$%s (phantom)", pfProfitUSD.StringFixed(2)),
				BlockNum:     blockNum,
				Pipeline:     "detector",
				NetProfitUSD: pfProfitUSD.StringFixed(2),
			})
			logger.Info("[BSC-DETECTOR] preflight REJECTED — stale reserves",
				logger.String("opp_id", opp.ID),
				logger.String("route", routeKey),
				logger.String("fresh_profit_usd", pfProfitUSD.StringFixed(2)),
			)
			result.Status = ExecutionStatusCancelled
			result.Error = "preflight rejected: no real profit with fresh reserves"
			return nil
		}
		boe.totalPreflightPass.Add(1)
	}

	// Step 7: Simulate via executeWithCheck (eth_call)
	deadline := big.NewInt(int64(time.Now().Add(15 * time.Second).Unix()))

	data, err := boe.contractABI.Pack("executeWithCheck",
		BSCDirectArbParamsInput{
			FlashToken:  flashToken,
			FlashAmount: flashAmount,
			Steps:       steps,
			MinProfit:   bscContractMinProfitWei, // must be >= contract's minProfitWei
			Deadline:    deadline,
			FlashSource: uint8(flashSel.Provider.Source),
			FlashPool:   flashSel.PoolAddr,
		},
	)
	if err != nil {
		return fmt.Errorf("pack executeWithCheck: %w", err)
	}

	// Gas estimate: base 80K + 85K per step
	gasEstimate := uint64(80_000 + len(steps)*85_000)
	simGas := gasEstimate * 3 / 2
	if simGas < gasEstimate+100_000 {
		simGas = gasEstimate + 100_000
	}

	simCtx, simCancel := context.WithTimeout(ctx, 3*time.Second)
	simResult, simErr := boe.evmClient.CallContract(simCtx, ethereum.CallMsg{
		From: boe.wallet.Address(),
		To:   &boe.contractAddr,
		Data: data,
		Gas:  simGas,
	})
	simCancel()

	if simErr != nil {
		errStr := strings.ToLower(simErr.Error())

		// Node infrastructure errors (pruned state) — NOT token problems, skip blacklisting
		if strings.Contains(errStr, "missing trie node") || strings.Contains(errStr, "trie node") {
			return fmt.Errorf("sim: node trie error (not token fault): %w", simErr)
		}

		// Fast honeypot detection
		// Bare revert "execution reverted: 0x" or "execution reverted" (no data) is a
		// strong honeypot signal — inner token transfer reverts without reason.
		isBareRevert := errStr == "execution reverted" ||
			strings.HasSuffix(errStr, "reverted: 0x") ||
			(strings.Contains(errStr, "execution reverted") && !strings.Contains(errStr, "reverted: 0x0") && len(errStr) < 40)

		isFastHoneypot := isBareRevert ||
			strings.Contains(errStr, "transfer_failed") ||
			strings.Contains(errStr, "transferhelper") ||
			strings.Contains(errStr, "pancake: k") ||
			strings.Contains(errStr, "insufficient_output_amount") ||
			strings.Contains(errStr, "zero input") ||
			strings.Contains(errStr, "zero amount") ||
			strings.Contains(errStr, "target_is_zero") ||
			isZeroOutputRevert(simErr)

		var cooldown uint64
		doBlacklist := false

		if isFastHoneypot {
			boe.addRouteFailFast(routeKey, blockNum, "honeypot:"+errStr[:min(len(errStr), 60)])
			doBlacklist = true
		} else {
			cooldown, doBlacklist = boe.addRouteFail(routeKey, blockNum, "exec_revert")
		}
		// Also cooldown the normalized triangle key — blocks all rotations
		boe.addRouteFail(triangleKey, blockNum, "exec_revert")

		if doBlacklist {
			// Temp-blacklist non-base tokens (24h TTL).
			// addToTempBlacklist already protects known-good tokens.
			blacklistedAny := false
			for _, t := range routeTokens {
				boe.addToTempBlacklist(t, 24*time.Hour, "detector_revert")
				blacklistedAny = true
			}
			if blacklistedAny {
				go boe.rebuildGraph()
			}
			boe.saveRouteFails()
		}

		// Get current fail count for logging
		boe.routeFailsMu.RLock()
		detFailCount := 0
		if rs, ok := boe.routeFails[routeKey]; ok {
			detFailCount = rs.TotalFails
		}
		boe.routeFailsMu.RUnlock()

		boe.totalReverts.Add(1)
		boe.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "exec_revert",
			Chain:     "bsc",
			Route:     routeKey,
			ProfitUSD: opp.EstimatedProfitUSD.StringFixed(2),
			Reason:    fmt.Sprintf("exec_revert fails=%d fast_hp=%v: %s", detFailCount, isFastHoneypot, simErr.Error()[:min(len(simErr.Error()), 80)]),
			BlockNum:  blockNum,
			Pipeline:  "detector",
		})

		_ = cooldown
		logger.Info("[BSC-DETECTOR] executeWithCheck simulation FAILED",
			logger.String("opp_id", opp.ID),
			logger.String("route", routeKey),
			logger.String("error", simErr.Error()),
			logger.Int("total_fails", detFailCount),
			logger.Bool("fast_honeypot", isFastHoneypot),
		)

		result.Status = ExecutionStatusFailed
		result.Error = fmt.Sprintf("sim failed: %s", simErr.Error())
		// Return error so Executor.Execute() sees execErr != nil and treats
		// this as a sim-only failure (Cancelled, not Failed) — prevents Risk Manager
		// from counting free eth_call reverts as real trade losses → emergency_stop.
		return fmt.Errorf("detector: sim failed: %w", simErr)
	}

	// Step 8: Decode simulation profit
	var realProfit *big.Int
	results, decErr := boe.contractABI.Unpack("executeWithCheck", simResult)
	if decErr == nil && len(results) > 0 {
		if p, ok := results[0].(*big.Int); ok && p != nil {
			realProfit = p
		}
	}
	if realProfit == nil || realProfit.Sign() <= 0 {
		boe.addRouteFail(routeKey, blockNum, "no_profit")
		boe.saveRouteFails()
		boe.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "sim_fail",
			Chain:     "bsc",
			Route:     routeKey,
			ProfitUSD: opp.EstimatedProfitUSD.StringFixed(2),
			Reason:    "no_profit_from_sim",
			BlockNum:  blockNum,
			Pipeline:  "detector",
		})
		result.Status = ExecutionStatusCancelled
		result.Error = "no profit from simulation"
		return nil
	}

	// Step 9: Check profit vs gas cost
	g := boe.graph.Load()
	if g == nil {
		return fmt.Errorf("BSC graph not loaded")
	}
	realProfitUSD := g.tokenAmountToUSD(flashToken, realProfit)

	// H2+use lastGasPrice (real market price) not maxGasPrice (config limit ~5x),
	// and gasEstimate (expected gas) not simGas (padded for eth_call).
	var gasPrice *big.Int
	if cached, ok := boe.lastGasPrice.Load().(*big.Int); ok && cached != nil && cached.Sign() > 0 {
		gasPrice = new(big.Int).Set(cached)
	} else if boe.maxGasPrice != nil {
		gasPrice = new(big.Int).Set(boe.maxGasPrice)
	} else {
		gasPrice = big.NewInt(5_000_000_000) // 5 gwei default
	}
	gasCostBNB := new(big.Int).Mul(big.NewInt(int64(gasEstimate)), gasPrice)
	gasCostUSD := g.weiToUSD(gasCostBNB, bscWBNB)
	realProfitAfterGas := realProfitUSD.Sub(gasCostUSD)

	if realProfitAfterGas.LessThan(boe.minProfitUSD) {
		boe.addRouteFail(routeKey, blockNum, "below_min_profit")
		boe.monitorEvents.Add(MonitorEvent{
			Time:         time.Now().UTC().Format(time.RFC3339Nano),
			Type:         "sim_fail",
			Chain:        "bsc",
			Route:        routeKey,
			ProfitUSD:    opp.EstimatedProfitUSD.StringFixed(2),
			Reason:       fmt.Sprintf("below_min_profit: net=$%s < min=$%s", realProfitAfterGas.StringFixed(2), boe.minProfitUSD.String()),
			BlockNum:     blockNum,
			Pipeline:     "detector",
			SimProfitUSD: realProfitUSD.StringFixed(2),
			GasCostUSD:   gasCostUSD.StringFixed(2),
			NetProfitUSD: realProfitAfterGas.StringFixed(2),
		})
		logger.Info("[BSC-DETECTOR] profit below min after gas",
			logger.String("opp_id", opp.ID),
			logger.String("profit_usd", realProfitAfterGas.String()),
			logger.String("min_profit", boe.minProfitUSD.String()),
		)
		result.Status = ExecutionStatusCancelled
		result.Error = fmt.Sprintf("profit $%s < min $%s", realProfitAfterGas.StringFixed(2), boe.minProfitUSD.String())
		return nil
	}

	// Reset route fail state on successful simulation
	boe.routeFailsMu.Lock()
	delete(boe.routeFails, routeKey)
	boe.routeFailsMu.Unlock()

	logger.Info("[BSC-DETECTOR] executeWithCheck sim PASSED",
		logger.String("opp_id", opp.ID),
		logger.String("route", routeKey),
		logger.String("profit_usd", realProfitAfterGas.String()),
		logger.String("real_profit_wei", realProfit.String()),
		logger.String("flash_amount", flashAmount.String()),
	)

	// Monitor event: sim_pass
	boe.monitorEvents.Add(MonitorEvent{
		Time:         time.Now().UTC().Format(time.RFC3339Nano),
		Type:         "sim_pass",
		Chain:        "bsc",
		Route:        routeKey,
		ProfitUSD:    opp.EstimatedProfitUSD.StringFixed(2),
		BlockNum:     blockNum,
		Pipeline:     "detector",
		SimProfitUSD: realProfitUSD.StringFixed(2),
		GasCostUSD:   gasCostUSD.StringFixed(2),
		NetProfitUSD: realProfitAfterGas.StringFixed(2),
	})

	// Step 10: Build and send real TX
	minProfit := new(big.Int).Div(realProfit, big.NewInt(2)) // 50% MEV protection
	if minProfit.Cmp(bscContractMinProfitWei) < 0 {
		minProfit = new(big.Int).Set(bscContractMinProfitWei)
	}

	data, err = boe.contractABI.Pack("executeWithCheck",
		BSCDirectArbParamsInput{
			FlashToken:  flashToken,
			FlashAmount: flashAmount,
			Steps:       steps,
			MinProfit:   minProfit,
			Deadline:    big.NewInt(int64(time.Now().Add(15 * time.Second).Unix())),
			FlashSource: uint8(flashSel.Provider.Source),
			FlashPool:   flashSel.PoolAddr,
		},
	)
	if err != nil {
		return fmt.Errorf("re-pack executeWithCheck for TX: %w", err)
	}

	// Lock executeMu for entire nonce→sign→send→increment sequence
	boe.executeMu.Lock()
	nonce, err := boe.getLocalNonce(ctx)
	if err != nil {
		boe.executeMu.Unlock()
		return fmt.Errorf("get nonce: %w", err)
	}

	gasLimit := gasEstimate * 6 / 5 // 20% margin
	if gasLimit < gasEstimate+100_000 {
		gasLimit = gasEstimate + 100_000
	}

	// Gas price with adaptive tip
	txGasPrice := new(big.Int).Set(boe.maxGasPrice)
	if gasPrice.Cmp(boe.maxGasPrice) < 0 {
		txGasPrice = new(big.Int).Set(gasPrice)
	}
	if realProfitAfterGas.GreaterThanOrEqual(decimal.NewFromInt(50)) {
		txGasPrice = new(big.Int).Mul(txGasPrice, big.NewInt(130))
		txGasPrice.Div(txGasPrice, big.NewInt(100))
	} else if realProfitAfterGas.GreaterThanOrEqual(decimal.NewFromInt(20)) {
		txGasPrice = new(big.Int).Mul(txGasPrice, big.NewInt(120))
		txGasPrice.Div(txGasPrice, big.NewInt(100))
	} else if realProfitAfterGas.GreaterThanOrEqual(decimal.NewFromInt(5)) {
		txGasPrice = new(big.Int).Mul(txGasPrice, big.NewInt(110))
		txGasPrice.Div(txGasPrice, big.NewInt(100))
	}
	if txGasPrice.Cmp(boe.maxGasPrice) > 0 {
		txGasPrice = new(big.Int).Set(boe.maxGasPrice)
	}

	tx := types.NewTx(&types.LegacyTx{
		Nonce:    nonce,
		GasPrice: txGasPrice,
		Gas:      gasLimit,
		To:       &boe.contractAddr,
		Value:    big.NewInt(0),
		Data:     data,
	})

	signedTx, err := boe.wallet.SignTransaction(tx)
	if err != nil {
		boe.executeMu.Unlock()
		return fmt.Errorf("sign tx: %w", err)
	}

	// Anti-MEV strategy
	// Use graph.tokenAmountToUSD for correct flash→USD conversion.
	var detFlashUSD decimal.Decimal
	if g := boe.graph.Load(); g != nil {
		detFlashUSD = g.tokenAmountToUSD(flashToken, flashAmount)
	}
	if detFlashUSD.IsZero() {
		detBnbPrice := boe.GetBNBPriceUSD()
		if detBnbPrice.IsZero() {
			// skip anti-MEV USD calculation if BNB price unknown.
			// tradeAmountUSD will be just realProfitAfterGas (conservative).
		}
		detFlashUSD = decimal.NewFromBigInt(flashAmount, -18).Mul(detBnbPrice)
	}
	tradeAmountUSD := realProfitAfterGas.Add(detFlashUSD)
	strategy := SelectAntiMevStrategy(decimal.Zero, tradeAmountUSD, "bsc")

	var txHash common.Hash
	switch strategy {
	case StrategyPrivateRPC, StrategyCommitReveal:
		txHash, err = boe.sendViaPrivateRelay(ctx, signedTx)
		if err != nil {
			logger.Warn("[BSC-DETECTOR] Private relay failed, falling back to direct",
				logger.Err(err),
				logger.String("opp_id", opp.ID),
			)
			if realProfitAfterGas.LessThan(decimal.NewFromInt(100)) {
				txHash, err = boe.evmClient.SendTransaction(ctx, signedTx)
			}
		}
	default:
		txHash, err = boe.evmClient.SendTransaction(ctx, signedTx)
	}

	if err != nil {
		// Resync nonce on failure
		boe.localNonceMu.Lock()
		boe.localNonceValid = false
		boe.localNonceMu.Unlock()
		boe.resyncLocalNonce(ctx)
		boe.executeMu.Unlock()

		// TX send failure is a NETWORK error (RPC timeout, nonce, gas),
		// NOT an on-chain revert. Don't blacklist tokens for network issues.
		// Token blacklisting only happens on on-chain revert (honeypot detection above).

		result.Status = ExecutionStatusFailed
		result.Error = fmt.Sprintf("tx send failed: %s", err.Error())

		boe.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "exec_revert",
			Chain:     "bsc",
			Route:     routeKey,
			ProfitUSD: realProfitAfterGas.StringFixed(2),
			Reason:    fmt.Sprintf("tx_send_failed: %s", err.Error()[:min(len(err.Error()), 80)]),
			BlockNum:  blockNum,
			Pipeline:  "detector",
		})
		return fmt.Errorf("tx send failed: %w", err)
	}

	// SUCCESS
	boe.incrementLocalNonce()
	boe.setPendingTx(txHash, nonce, blockNum)
	boe.executeMu.Unlock()
	boe.totalExecs.Add(1)

	logger.Info("[BSC-DETECTOR] TX SENT",
		logger.String("opp_id", opp.ID),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("route", routeKey),
		logger.String("profit_usd", realProfitAfterGas.String()),
		logger.Uint64("block", blockNum),
		logger.Uint64("nonce", nonce),
	)

	boe.monitorEvents.Add(MonitorEvent{
		Time:         time.Now().UTC().Format(time.RFC3339Nano),
		Type:         "tx_sent",
		Chain:        "bsc",
		Route:        routeKey,
		ProfitUSD:    realProfitAfterGas.StringFixed(2),
		BlockNum:     blockNum,
		TxHash:       txHash.Hex(),
		Pipeline:     "detector",
		NetProfitUSD: realProfitAfterGas.StringFixed(2),
	})

	// Save pending TX for recovery
	boe.savePendingTx(txHash)

	result.Status = ExecutionStatusConfirmed
	result.TxHash = txHash.Hex()
	result.ContractAddress = boe.contractAddr.Hex()
	result.ActualProfitUSD = realProfitAfterGas
	result.GasCostUSD = gasCostUSD

	// Track receipt in background (using BSCOpportunity for compatibility)
	bscOpp := &BSCOpportunity{
		FlashToken:     flashToken,
		FlashAmount:    flashAmount,
		FlashSource:    flashSel.Provider.Source,
		FlashPool:      flashSel.PoolAddr,
		Steps:          steps,
		Tokens:         routeTokens,
		ExpectedProfit: realProfit,
		ProfitUSD:      realProfitAfterGas,
		Route:          routeKey,
		GasEstimate:    gasEstimate,
	}
	go boe.trackReceipt(txHash, bscOpp, blockNum)

	return nil
}

//  DEXSCREENER PRICE FETCHER (BSC)

// dexScreenerPriceFetcher runs in background, fetches prices from DexScreener API
// for tokens that don't have on-chain derived prices. Runs every 30s.
func (boe *BSCOnchainExecutor) dexScreenerPriceFetcher(ctx context.Context) {
	// Wait for graph to be built
	time.Sleep(60 * time.Second)

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	httpClient := &http.Client{Timeout: 10 * time.Second}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			boe.fetchDexScreenerPrices(httpClient)
		}
	}
}

func (boe *BSCOnchainExecutor) fetchDexScreenerPrices(httpClient *http.Client) {
	g := boe.graph.Load()
	if g == nil {
		return
	}

	// Find tokens in route pools without price in oracle
	routePoolSet := g.GetRoutePoolSet()

	boe.poolsMu.RLock()
	missingTokens := make([]common.Address, 0, 64)
	seen := make(map[common.Address]struct{})
	for _, pool := range boe.pools {
		if _, inRoute := routePoolSet[pool.Index]; !inRoute {
			continue
		}
		for _, tok := range []common.Address{pool.Token0, pool.Token1} {
			price := boe.priceOracle.GetPrice(tok)
			if price.IsPositive() {
				continue
			}
			if _, dup := seen[tok]; dup {
				continue
			}
			seen[tok] = struct{}{}
			missingTokens = append(missingTokens, tok)
		}
	}
	boe.poolsMu.RUnlock()

	if len(missingTokens) == 0 {
		return
	}

	// DexScreener batch: up to 30 tokens per request
	const batchSize = 30
	newPrices := make(map[common.Address]decimal.Decimal)

	for start := 0; start < len(missingTokens) && start < 150; start += batchSize {
		end := start + batchSize
		if end > len(missingTokens) {
			end = len(missingTokens)
		}
		batch := missingTokens[start:end]

		// Build comma-separated address list
		addrs := make([]string, len(batch))
		for i, addr := range batch {
			addrs[i] = strings.ToLower(addr.Hex())
		}
		url := "https://api.dexscreener.com/tokens/v1/bsc/" + strings.Join(addrs, ",")

		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			logger.Debug("[BSC] DexScreener fetch failed", logger.Err(err))
			continue
		}

		if resp.StatusCode != 200 {
			resp.Body.Close()
			continue
		}

		var result []struct {
			BaseToken struct {
				Address string `json:"address"`
			} `json:"baseToken"`
			PriceUsd string `json:"priceUsd"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			resp.Body.Close()
			continue
		}
		resp.Body.Close()

		for _, pair := range result {
			if pair.PriceUsd == "" {
				continue
			}
			price, err := decimal.NewFromString(pair.PriceUsd)
			if err != nil || !price.IsPositive() {
				continue
			}
			addr := common.HexToAddress(pair.BaseToken.Address)
			if _, exists := newPrices[addr]; !exists {
				newPrices[addr] = price
			}
		}

		// Rate limit: 300 req/min = 5/sec, be conservative
		time.Sleep(250 * time.Millisecond)
	}

	if len(newPrices) == 0 {
		return
	}

	// Store in dexScreener cache
	boe.dexScreenerPricesMu.Lock()
	if boe.dexScreenerPrices == nil {
		boe.dexScreenerPrices = make(map[common.Address]decimal.Decimal, 128)
	}
	for addr, price := range newPrices {
		boe.dexScreenerPrices[addr] = price
	}
	boe.dexScreenerPricesMu.Unlock()

	logger.Info("[BSC] DexScreener prices fetched",
		logger.Int("new_prices", len(newPrices)),
		logger.Int("total_cached", len(boe.dexScreenerPrices)),
		logger.Int("missing_tokens", len(missingTokens)),
	)
}
