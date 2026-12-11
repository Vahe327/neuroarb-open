package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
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
	"github.com/ethereum/go-ethereum/crypto"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"neuroarb/internal/benchmark"
	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

//  AVALANCHE C-CHAIN ON-CHAIN EXECUTOR
//
//  Dedicated executor for Avalanche C-Chain (L1) on-chain arbitrage via the
//  FlashBot smart contract. Architecture:
//
//    1. Subscribe to newHeads (new blocks ~2s) via WebSocket
//    2. On each block: eth_call scanReserves() to read all pool reserves (FREE)
//    3. Decode reserves -> update in-memory graph
//    4. Find best arbitrage opportunity via AvalancheGraph
//    5. eth_call simulateRoute() to verify expected output (FREE)
//    6. If profitable after gas: send real tx via executeWithoutCheck()
//
//  Key differences from Base (L2):
//    - NO Flashblocks (L1 with ~2s block time, standard newHeads)
//    - NO SendTransactionSync (standard eth_sendRawTransaction)
//    - Gas: AVAX native token, NOT ETH. No L1 data fee multiplier (this IS L1)
//    - Typical gas: 25-50 gwei, max 100 gwei
//    - EIP-1559 supported
//
//  All dollar amounts use decimal.Decimal. All on-chain amounts use *big.Int.
//  No float64 for money calculations .

// gasLimitCacheEntry stores a cached gas limit for a specific route signature.
type gasLimitCacheEntry struct {
	gasLimit  uint64
	updatedAt time.Time
}

// failedRouteEntry stores failure info for a route to support reason-based cooldown.
type failedRouteEntry struct {
	Block  uint64
	Count  int
	Reason string // "no_profit", "sim_revert", "stale", "tx_fail"
}

const gasLimitCacheTTL = 5 * time.Minute // cache entry expires after 5 min

func gasLimitForHops(numHops int) uint64 {
	if numHops < 2 {
		numHops = 2
	}
	limit := uint64(200_000) + uint64(numHops)*150_000 + 50_000
	if limit > 1_500_000 {
		limit = 1_500_000
	}
	return limit
}

// routeSignature builds a cache key from pool indexes and swap directions.
// Same pool sequence + directions always uses roughly the same gas.
func routeSignature(steps []SwapStepParam) string {
	if len(steps) == 0 {
		return ""
	}
	// Pre-allocate: each step ~"123:T," = ~6 chars avg
	var b strings.Builder
	b.Grow(len(steps) * 8)
	for i, s := range steps {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%s:", s.PoolIndex.String())
		if s.ZeroForOne {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
	}
	return b.String()
}

// getRouteCooldown returns the cooldown in blocks based on failure reason and count.
// "no_profit" uses fast retry (config or default 10 blocks).
// "sim_revert"/"tx_fail"/"stale" uses slower retry (config or default 50 blocks).
// Doubles each consecutive failure, max 9000 blocks.
func getRouteCooldownFromConfig(cfg *config.ExecutorConfig, reason string, failCount int) uint64 {
	var base int
	switch reason {
	case "no_profit":
		base = cfg.FailedRouteCooldownBlocks
		if base == 0 {
			base = 10
		}
	case "sim_revert", "tx_fail", "stale":
		base = cfg.FailedRouteSimRevertCooldown
		if base == 0 {
			base = 50
		}
	default:
		base = 10
	}
	ttl := uint64(base)
	for i := 1; i < failCount; i++ {
		ttl *= 2
		if ttl > 9000 {
			break
		}
	}
	if ttl > 9000 {
		ttl = 9000
	}
	return ttl
}

// markRouteFailedEntry records a failed route with reason for cooldown.
func markRouteFailedEntry(routes map[string]*failedRouteEntry, mu *sync.RWMutex, routeKey string, block uint64, reason string) {
	mu.Lock()
	if entry, ok := routes[routeKey]; ok {
		entry.Block = block
		entry.Count++
		entry.Reason = reason
	} else {
		routes[routeKey] = &failedRouteEntry{
			Block:  block,
			Count:  1,
			Reason: reason,
		}
	}
	mu.Unlock()
}

// markRouteFailedWithBlacklist records a failed route and session-blacklists after 5+ consecutive sim_reverts.
func (a *AvalancheOnchainExecutor) markRouteFailedWithBlacklist(routeKey string, block uint64, reason string) {
	markRouteFailedEntry(a.failedRoutes, &a.failedRoutesMu, routeKey, block, reason)

	if reason == "sim_revert" {
		a.failedRoutesMu.RLock()
		entry := a.failedRoutes[routeKey]
		count := 0
		if entry != nil {
			count = entry.Count
		}
		a.failedRoutesMu.RUnlock()

		if count >= 5 {
			a.sessionBlacklistRoutesMu.Lock()
			if _, exists := a.sessionBlacklistRoutes[routeKey]; !exists {
				a.sessionBlacklistRoutes[routeKey] = fmt.Sprintf("sim_revert x%d", count)
				logger.Warn("[AVAX] Route session-blacklisted (5+ sim_reverts)",
					logger.String("route_key", routeKey),
					logger.Int("fail_count", count),
				)
			}
			a.sessionBlacklistRoutesMu.Unlock()
		}
	}
}

// AvalancheOnchainExecutor handles on-chain arbitrage on Avalanche C-Chain.
type AvalancheOnchainExecutor struct {
	executor  *Executor
	evmClient *evm.EVMClient

	contractAddr  common.Address
	balancerVault common.Address // 0xBA12222222228d8Ba445958a75a0704d566BF2C8
	aavePool      common.Address // 0x794a61358D6845594F94dc1DB02A252b5b4814aD (Aave V3)
	v3Quoter      common.Address // 0xbe0F5544EC67e9B3b2D979aaA43f18Fd87E6257F (Uniswap V3 QuoterV2)

	contractABI abi.ABI // Reuse ArbitrumFlashBotABI

	pools   []OnchainPoolInfo
	poolsMu sync.RWMutex

	reserves   []OnchainReserveData
	reservesMu sync.RWMutex
	lastBlock  atomic.Uint64

	// atomic.Pointer for concurrent-safe reads from blockLoop/notifyBrain/publishResult
	// without requiring poolsMu. Matches Base's pattern (atomic.Pointer[BaseGraph]).
	graph atomic.Pointer[AvalancheGraph]

	// graphEvalMu serializes graph evaluation calls (FindAllProfitableOpportunities /
	// FindProfitableByHops). Without this, the background scanAndExecute goroutine and
	// the main eventDrivenScan goroutine can race on graph.evalReserves/evalPools,
	// causing "concurrent map read and map write" fatal errors.
	graphEvalMu sync.Mutex

	// Event cache (WS subscription for Sync/Swap events)
	eventCache      map[uint64]*CachedReserve
	eventCacheMu    sync.RWMutex
	poolAddrToIndex map[common.Address]uint64
	poolAddrIndexMu sync.RWMutex

	liquidityFilter *LiquidityFilter

	benchTracker atomic.Pointer[benchmark.Tracker]

	scanPoolsMax      int             // 400
	minProfitAfterGas decimal.Decimal // $0.50
	maxFlashAmountUSD decimal.Decimal // $500K
	optimalIterations int             // 20
	maxGasPrice       *big.Int        // 100 gwei (Avalanche L1 typical 25-50)
	maxHops           int             // max hop count for route precomputation (default 3)

	// Gas limit cache: keyed by route signature (pool indexes + directions),
	// avoids repeated estimateGas RPC calls for the same route type.
	gasCache   map[string]gasLimitCacheEntry
	gasCacheMu sync.RWMutex

	// Failed route cache: routes that reverted are skipped for a configurable cooldown.
	// Cooldown varies by failure reason: "no_profit" = fast retry, "sim_revert" = slower.
	failedRoutes   map[string]*failedRouteEntry
	failedRoutesMu sync.RWMutex

	// Atomic flag to prevent overlapping scan cycles.
	scanInProgress atomic.Int32

	// Honeypot blacklist: tokens confirmed as honeypots (TRANSFER_FAILED etc.)
	blacklistedTokens   map[common.Address]time.Time
	blacklistedTokensMu sync.RWMutex

	// Failure counter per token: only blacklist after multiple failures across different routes
	tokenFailures   map[common.Address]int
	tokenFailuresMu sync.RWMutex

	// Persistent blacklist: tokens confirmed as honeypots after repeated gas failures.
	// Survives restarts via JSON file. Entries expire after permanentBlacklistTTL (30 days).
	permanentBlacklist   map[common.Address]permBlacklistEntry
	permanentBlacklistMu sync.RWMutex

	// Gas failure counter per token: tracks ANY gas_fail (not just honeypot patterns).
	// When a token hits permanentBlacklistThreshold → added to permanentBlacklist.
	gasFailCount   map[common.Address]int
	gasFailCountMu sync.Mutex

	// V3 quoter mapping: factory address → quoter address.
	// Supports multiple V3 DEXes — each DEX has its own QuoterV2 contract.
	// Built once at init from known Avalanche V3 DEX deployments.
	v3FactoryToQuoter map[common.Address]common.Address

	// Pool-level quoter cache: pool index → quoter address.
	// Resolved after pools are loaded by calling factory() on each V3 pool.
	poolQuoterCache   map[uint64]common.Address
	poolQuoterCacheMu sync.RWMutex

	// V3 dead directions: pool+direction where quoter returned 0 (no effective liquidity)
	// key: poolIndex<<1 | zeroForOne(0/1), value: block when detected
	v3DeadDirs   map[uint64]uint64
	v3DeadDirsMu sync.RWMutex

	// Adaptive graph rebuild: track "normal" route count after first successful filtered rebuild.
	// Cold-start graph is unfiltered (1M+ routes); subsequent rebuilds with liquidity filter
	// produce ~50K-100K routes. Compare against this baseline, not the inflated cold-start count.
	lastSuccessfulRebuildRoutes atomic.Int64

	totalScans    atomic.Uint64
	totalOpps     atomic.Uint64
	totalExecuted atomic.Uint64
	totalReverts  atomic.Uint64
	totalProfit   *big.Int // *big.Int avoids int64 overflow at ~9.2 ETH
	totalProfitMu sync.Mutex
	lastScanTime  atomic.Int64

	// Adaptive competition discount for minProfit calculation.
	// Instead of hardcoded 80% (20% discount), the discount adjusts based on
	// recent execution success rate. High win rate → reduce discount (keep more profit).
	// Low win rate → increase discount (accept lower minProfit to win more).
	// Tracked via a rolling window of recent execution outcomes.
	competitionWins    atomic.Uint64 // successful executions in current window
	competitionTotal   atomic.Uint64 // total execution attempts in current window
	competitionResetAt atomic.Int64  // unix timestamp for next window reset

	// Latest block base fee for gas cost estimation (updated per block)
	lastBaseFee   *big.Int
	lastBaseFeeMu sync.RWMutex

	// Callback: push reserves to off-chain state manager after each scan cycle
	onReservesScanned   func(reserves []OnchainReserveData, pools map[uint64]*OnchainPoolInfo)
	onReservesScannedMu sync.RWMutex

	// Callback: forward found opportunities to offchain detector pipeline.
	// Bridges onchain graph-found opps into detector for unified visibility + ML training.
	onOppsFound   func(opps []*AvalancheOpportunity, pools map[uint64]*OnchainPoolInfo, blockNum uint64)
	onOppsFoundMu sync.RWMutex

	// Circuit breaker — pauses execution after consecutive on-chain reverts.
	// Prevents gas drain when market conditions or contract state cause persistent failures.
	cbMu               sync.Mutex
	cbConsecutiveFails int
	cbPauseUntil       time.Time

	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool

	// Mempool scanner: watches pending txs for DEX swaps
	mempoolScanner *AvalancheMempoolScanner
	snowsightWS    string // Snowsight mempool stream URL (from config)

	// MEV Zone: Flashbots-style bundle builder for priority block inclusion
	mevZoneClient *MevZoneClient

	// Persistent reserves store — NEVER cleared, only updated/merged.
	// eventDrivenScan updates individual entries; scanAndExecute bulk-merges.
	// Ensures the bot always has ~65K pool reserves even when RPC times out.
	persistentReserves   map[uint64]OnchainReserveData
	persistentReservesMu sync.RWMutex

	// Cached pointer map for event-driven scan — avoids 65K copy per block.
	// Built once from persistentReserves, then updated incrementally.
	cachedReservesMap   map[uint64]*OnchainReserveData
	cachedReservesMapMu sync.RWMutex

	// Low-liquidity pool filter cache: pool indices with < $3000 reserves.
	// Recomputed every lowLiqRefreshBlocks blocks to avoid 100ms+ overhead per block.
	lowLiqPools      map[uint64]struct{}
	lowLiqPoolsMu    sync.RWMutex
	lowLiqLastUpdate atomic.Uint64

	// Dead pool cache: pools that returned zero/nil reserves N consecutive times.
	// Excluded from RPC scanReserves calls to save bandwidth and latency.
	// Normal dead: 3+ zero scans → skip 15000 blocks (~8 hours).
	// Chronically dead: 10+ zero scans → skip 100000 blocks (~55 hours).
	deadPoolConsecutive map[uint64]uint32 // poolIndex → consecutive zero-reserve count
	deadPoolSkipUntil   map[uint64]uint64 // poolIndex → block number to re-check
	deadPoolMu          sync.Mutex

	// Pool-level exec failure tracking with exponential backoff reactivation.
	// After poolExecFailThreshold exec_fail → deactivate for 30min.
	// After reactivation + another 3 fail → deactivate for 2h. Then 6h. Etc.
	poolExecFails   map[uint64]*poolFailState
	poolExecFailsMu sync.Mutex

	// Fire-and-forget execution: send TX immediately, track receipt in background.
	// Only ONE pending TX at a time — new opps are skipped while TX is pending.
	pendingTxMu        sync.Mutex
	pendingTxActive    bool
	pendingTxHash      common.Hash
	pendingTxNonce     uint64
	pendingTxBlock     uint64
	pendingTxSentAt    time.Time
	pendingTxRoute     string
	pendingTxProfitUSD string

	// Local nonce tracking: avoid RPC PendingNonceAt() call on every TX.
	// Initialized from RPC once, then incremented locally after each send.
	localNonceMu    sync.Mutex
	localNonceValue uint64
	localNonceValid bool

	// Hourly stats: unique arb routes found
	hourlyRoutes   map[string]struct{} // route signature -> exists
	hourlyRoutesMu sync.Mutex
	hourlyReset    time.Time // next reset time

	// Detector stats (hourly, reset together with hourlyRoutes)
	detectorFound       atomic.Uint64 // opportunities received from detector
	detectorPassRecheck atomic.Uint64 // passed fresh recheck
	detectorExecuted    atomic.Uint64 // successfully executed
	detectorDropped     atomic.Uint64 // dropped by fresh recheck (profit gone)

	// Monitor: event ring buffer + cycle timing
	monitorEvents      monitorEventBuffer
	lastCycleTiming    atomic.Pointer[MonitorCycleTiming]
	lastScanDurationMs atomic.Int64

	// Debug file logger for swap analysis
	debugLog   *os.File
	debugLogMu sync.Mutex

	// Callback for propagating honeypot detections to detector/scanner.
	// Called when a token is identified as honeypot during execution.
	onHoneypotDetected func(chain string, tokenAddrs []string)

	// Session-level route blacklist: routes permanently banned until restart
	// after 5+ consecutive sim_revert failures. Prevents phantom routes from
	// consuming RPC resources indefinitely.
	sessionBlacklistRoutes   map[string]string // routeKey → reason
	sessionBlacklistRoutesMu sync.RWMutex

	// Persistent cross-block scan blacklist: tokens that failed simulation.
	// NOT reset every block — entries expire after TTL blocks.
	// Prevents re-simulating the same honeypot tokens block after block.
	scanBlacklist   map[common.Address]uint64 // token address -> expires at block number
	scanBlacklistMu sync.RWMutex

	// Tiered scanning: hot/cold pool classification via PairMatcher.
	// Hot pools (in precomputed routes) are scanned every block.
	// Cold pools (not in any route) are scanned every coldScanInterval blocks.
	pairMatcher       *AvalanchePairMatcher
	pairMatcherMu     sync.RWMutex
	coldScanInterval  uint64 // default: 30 blocks (~60s on Avalanche)
	coldScanLastBlock atomic.Uint64

	// Pre-built transaction template for fast execution.
	// Background goroutine refreshes gas prices every 2 seconds (1 Avalanche block)
	// so prefetchExecutionData can use cached values instead of RPC calls.
	txTemplateMu    sync.RWMutex
	txTemplateReady bool
	txTemplateData  struct {
		gasFeeCap    *big.Int
		gasTipCap    *big.Int
		chainID      *big.Int
		contractAddr common.Address
		walletAddr   common.Address
	}

	// On-chain evaluation broadcast channel (for WS "onchain_eval" events)
	onchainEvalCh chan OnchainEvalEvent
}

// NewAvalancheOnchainExecutor creates a new on-chain executor for Avalanche C-Chain.
func NewAvalancheOnchainExecutor(
	executor *Executor,
	contractAddr string,
	cfg *config.Config,
) (*AvalancheOnchainExecutor, error) {
	if contractAddr == "" {
		return nil, fmt.Errorf("avalanche flash bot contract address is empty")
	}

	if !common.IsHexAddress(contractAddr) {
		return nil, fmt.Errorf("invalid avalanche flash bot contract address: %s", contractAddr)
	}

	evmClient, ok := executor.evmClients["avalanche"]
	if !ok || evmClient == nil {
		return nil, fmt.Errorf("avalanche EVM client not available in executor")
	}

	parsedABI, err := abi.JSON(strings.NewReader(ArbitrumFlashBotABI))
	if err != nil {
		return nil, fmt.Errorf("parse FlashBot ABI for Avalanche: %w", err)
	}

	// Configuration defaults for Avalanche L1
	scanPoolsMax := 5000 // large chunks — local node has no rate limit
	// Read min profit from config instead of hardcoding $0.01.
	// Falls back to $0.50 if not set in config (sensible default for Avalanche L1 gas costs).
	minProfitAfterGas := decimal.NewFromFloat(0.01) // default $0.01
	if cfg.Executor.MinProfitAfterGasUSD > 0 {
		minProfitAfterGas = decimal.NewFromFloat(cfg.Executor.MinProfitAfterGasUSD)
	}
	maxFlashAmountUSD := decimal.NewFromInt(500000)
	optimalIterations := 20
	maxGasPriceVal := cfg.Executor.MaxGasPriceAvalanche
	if maxGasPriceVal == 0 {
		maxGasPriceVal = 50_000_000_000 // 50 gwei default
	}
	maxGasPrice := new(big.Int).SetUint64(maxGasPriceVal)

	// V3 factory → quoter mapping for all known Avalanche V3 DEXes.
	// When new V3 DEXes are added, just extend this map — no hardcoding elsewhere.
	v3FactoryToQuoter := map[common.Address]common.Address{
		// Uniswap V3 on Avalanche C-Chain
		common.HexToAddress("0x740b1c1de25031C31FF4fC9A62f554A55cdC1baD"): common.HexToAddress("0xbe0F5544EC67e9B3b2D979aaA43f18Fd87E6257F"),
		// PancakeSwap V3 on Avalanche (cross-chain CREATE2 deployment)
		common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"): common.HexToAddress("0xB048Bbc1Ee6b733FFfCFb9e9CeF7375518e25997"),
		// SushiSwap V3 on Avalanche
		common.HexToAddress("0x3e603C14aF37EBdaD31709C4f848Fc6aD5BEc715"): common.HexToAddress("0x0524E833cCD057e4d7A296e3aaAb9f7675964Ce1"),
	}

	a := &AvalancheOnchainExecutor{
		executor:               executor,
		evmClient:              evmClient,
		contractAddr:           common.HexToAddress(contractAddr),
		balancerVault:          common.HexToAddress("0xBA12222222228d8Ba445958a75a0704d566BF2C8"),
		v3Quoter:               common.HexToAddress("0xbe0F5544EC67e9B3b2D979aaA43f18Fd87E6257F"), // default fallback
		aavePool:               common.HexToAddress("0x794a61358D6845594F94dc1DB02A252b5b4814aD"),
		contractABI:            parsedABI,
		pools:                  make([]OnchainPoolInfo, 0),
		reserves:               make([]OnchainReserveData, 0),
		eventCache:             make(map[uint64]*CachedReserve, 4096),
		poolAddrToIndex:        make(map[common.Address]uint64),
		gasCache:               make(map[string]gasLimitCacheEntry, 256),
		failedRoutes:           make(map[string]*failedRouteEntry, 256),
		blacklistedTokens:      make(map[common.Address]time.Time, 256),
		tokenFailures:          make(map[common.Address]int, 256),
		permanentBlacklist:     make(map[common.Address]permBlacklistEntry, 256),
		gasFailCount:           make(map[common.Address]int, 256),
		v3FactoryToQuoter:      v3FactoryToQuoter,
		poolQuoterCache:        make(map[uint64]common.Address, 64),
		v3DeadDirs:             make(map[uint64]uint64, 64),
		persistentReserves:     make(map[uint64]OnchainReserveData, 65536),
		cachedReservesMap:      make(map[uint64]*OnchainReserveData, 65536),
		lowLiqPools:            make(map[uint64]struct{}, 1024),
		deadPoolConsecutive:    make(map[uint64]uint32, 4096),
		deadPoolSkipUntil:      make(map[uint64]uint64, 4096),
		poolExecFails:          make(map[uint64]*poolFailState, 64),
		scanBlacklist:          make(map[common.Address]uint64, 256),
		sessionBlacklistRoutes: make(map[string]string, 64),
		hourlyRoutes:           make(map[string]struct{}, 256),
		hourlyReset:            time.Now().Add(time.Hour),
		totalProfit:            new(big.Int), // init to 0
		scanPoolsMax:           scanPoolsMax,
		minProfitAfterGas:      minProfitAfterGas,
		maxFlashAmountUSD:      maxFlashAmountUSD,
		optimalIterations:      optimalIterations,
		maxGasPrice:            maxGasPrice,
		maxHops: func() int {
			mh := cfg.Executor.MaxHopsAvalanche
			if mh <= 0 {
				return 3
			}
			return mh
		}(),
		coldScanInterval: 30, // scan cold pools every 30 blocks (~60s)
		snowsightWS:      cfg.Chains.Avalanche.RPC.SnowsightWS,
		onchainEvalCh:    make(chan OnchainEvalEvent, 100),
	}

	// Initialize MEV Zone client if configured
	if cfg.Chains.Avalanche.RPC.MevZoneRPC != "" {
		a.mevZoneClient = NewMevZoneClient(
			cfg.Chains.Avalanche.RPC.MevZoneRPC,
			cfg.Chains.Avalanche.RPC.MevZoneTip,
		)
		logger.Info("MEV Zone client initialized",
			logger.String("rpc", cfg.Chains.Avalanche.RPC.MevZoneRPC),
			logger.String("tip_addr", cfg.Chains.Avalanche.RPC.MevZoneTip),
		)
	}

	logger.Info("AvalancheOnchainExecutor created",
		logger.String("contract", contractAddr),
		logger.String("balancer_vault", a.balancerVault.Hex()),
		logger.String("aave_pool", a.aavePool.Hex()),
		logger.Int("scan_pools_max", scanPoolsMax),
		logger.String("min_profit_after_gas", minProfitAfterGas.String()),
		logger.String("max_gas_price_wei", maxGasPrice.String()),
	)

	return a, nil
}

// competitionMinProfitPct returns the adaptive min profit percentage (0-100)
// based on recent execution success rate. Replaces the hardcoded 80% (i.e. 20% discount).
//
// Win rate >= 80% → keep 90% (10% discount, bot is winning most competitions)
// Win rate 60-80% → keep 80% (20% discount, balanced)
// Win rate 40-60% → keep 70% (30% discount, losing often — be more aggressive)
// Win rate < 40%  → keep 60% (40% discount, losing badly — accept much lower minProfit)
//
// The window resets every 10 minutes to adapt to changing competition conditions.
func (a *AvalancheOnchainExecutor) competitionMinProfitPct() int64 {
	const windowDuration = 10 * 60 // 10 minutes in seconds

	now := time.Now().Unix()
	resetAt := a.competitionResetAt.Load()

	// Reset window if expired
	if now >= resetAt {
		a.competitionWins.Store(0)
		a.competitionTotal.Store(0)
		a.competitionResetAt.Store(now + windowDuration)
	}

	total := a.competitionTotal.Load()
	if total < 5 {
		// Not enough data yet — use default 80%
		return 80
	}

	wins := a.competitionWins.Load()
	winRate := float64(wins) / float64(total) // safe: total >= 5

	switch {
	case winRate >= 0.80:
		return 90 // Winning 80%+ → be less aggressive, keep more profit
	case winRate >= 0.60:
		return 80 // Winning 60-80% → balanced (same as old default)
	case winRate >= 0.40:
		return 70 // Winning 40-60% → be more aggressive
	default:
		return 60 // Winning <40% → very aggressive, accept lower minProfit
	}
}

// recordCompetitionOutcome records a win or loss for the adaptive competition discount.
func (a *AvalancheOnchainExecutor) recordCompetitionOutcome(won bool) {
	a.competitionTotal.Add(1)
	if won {
		a.competitionWins.Add(1)
	}
}

// SetPairMatcher sets the pair matcher for tiered scanning.
func (a *AvalancheOnchainExecutor) SetPairMatcher(pm *AvalanchePairMatcher) {
	a.pairMatcherMu.Lock()
	a.pairMatcher = pm
	a.pairMatcherMu.Unlock()
	logger.Info("AvalancheOnchainExecutor: PairMatcher set",
		logger.Int("hot_pools", pm.GetHotPoolCount()),
		logger.Int("cold_pools", pm.GetColdPoolCount()),
		logger.Int("cross_dex_pairs", pm.GetCrossDEXPairCount()),
	)
}

// SetOnReservesScanned sets a callback invoked after each scan cycle with fresh reserves.
// Used to push on-chain reserve data to the off-chain state manager for the detector.
func (a *AvalancheOnchainExecutor) SetOnReservesScanned(cb func([]OnchainReserveData, map[uint64]*OnchainPoolInfo)) {
	a.onReservesScannedMu.Lock()
	a.onReservesScanned = cb
	a.onReservesScannedMu.Unlock()
}

// SetOnOpportunitiesFound registers a callback invoked when graph engine finds profitable opportunities.
// Used to bridge onchain findings into the offchain detector pipeline for unified visibility.
func (a *AvalancheOnchainExecutor) SetOnOpportunitiesFound(cb func([]*AvalancheOpportunity, map[uint64]*OnchainPoolInfo, uint64)) {
	a.onOppsFoundMu.Lock()
	a.onOppsFound = cb
	a.onOppsFoundMu.Unlock()
}

// GetPairMatcher returns the current pair matcher (may be nil during startup).
func (a *AvalancheOnchainExecutor) GetPairMatcher() *AvalanchePairMatcher {
	a.pairMatcherMu.RLock()
	defer a.pairMatcherMu.RUnlock()
	return a.pairMatcher
}

//  DEBUG FILE LOGGER

// DebugLogEntry is a single debug log line for swap analysis.
type DebugLogEntry struct {
	TS          string `json:"ts"`
	Block       uint64 `json:"block"`
	Event       string `json:"event"`
	Route       string `json:"route,omitempty"`
	ProfitUSD   string `json:"profit_usd,omitempty"`
	FlashAmount string `json:"flash_amount,omitempty"`
	FlashToken  string `json:"flash_token,omitempty"`
	FlashSource uint8  `json:"flash_source,omitempty"`
	SimOutput   string `json:"sim_output,omitempty"`
	GasLimit    uint64 `json:"gas_limit,omitempty"`
	TxHash      string `json:"tx_hash,omitempty"`
	ProfitWei   string `json:"profit_wei,omitempty"`
	Success     bool   `json:"success"`
	Error       string `json:"error,omitempty"`
	Steps       string `json:"steps,omitempty"`
	Tokens      string `json:"tokens,omitempty"`
	Duration    string `json:"duration,omitempty"`
}

func (a *AvalancheOnchainExecutor) openDebugLog() error {
	f, err := os.OpenFile("logs/avalanche_debug.jsonl",
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("open debug log: %w", err)
	}
	a.debugLog = f
	logger.Info("Avalanche debug log opened: logs/avalanche_debug.jsonl")
	return nil
}

func (a *AvalancheOnchainExecutor) closeDebugLog() {
	if a.debugLog != nil {
		a.debugLog.Close()
		a.debugLog = nil
	}
}

func (a *AvalancheOnchainExecutor) writeDebug(entry DebugLogEntry) {
	if a.debugLog == nil {
		return
	}
	if entry.TS == "" {
		entry.TS = time.Now().UTC().Format(time.RFC3339Nano)
	}
	a.debugLogMu.Lock()
	defer a.debugLogMu.Unlock()
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	data = append(data, '\n')
	a.debugLog.Write(data)
}

// stepsToString formats swap steps for logging.
func stepsToString(steps []SwapStepParam) string {
	var b strings.Builder
	for i, s := range steps {
		if i > 0 {
			b.WriteByte(',')
		}
		dir := "0>1"
		if !s.ZeroForOne {
			dir = "1>0"
		}
		fmt.Fprintf(&b, "pool%s(%s)min=%s", s.PoolIndex.String(), dir, s.AmountOutMin.String())
	}
	return b.String()
}

// routeTokensString returns all non-base token addresses in the route.
func (a *AvalancheOnchainExecutor) routeTokensString(opp *AvalancheOpportunity) string {
	a.poolsMu.RLock()
	defer a.poolsMu.RUnlock()
	var tokens []string
	seen := make(map[common.Address]bool)
	for _, step := range opp.Steps {
		idx := step.PoolIndex.Uint64()
		for _, p := range a.pools {
			if p.Index == idx {
				if !seen[p.Token0] {
					seen[p.Token0] = true
					tokens = append(tokens, p.Token0.Hex())
				}
				if !seen[p.Token1] {
					seen[p.Token1] = true
					tokens = append(tokens, p.Token1.Hex())
				}
				break
			}
		}
	}
	return strings.Join(tokens, ",")
}

func boolToUint64(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

func isHoneypotError(errMsg string) bool {
	lower := strings.ToLower(errMsg)

	nonHoneypotPatterns := []string{
		// AMM invariant violations (stale reserves)
		"joe: k",      // TraderJoe constant product check
		"pangolin: k", // Pangolin constant product check
		"uniswap: k",  // Uniswap constant product check
		": k",         // Any AMM constant product check
		// Pool transfer failures (LB callback, stale reserves, liquidity shift)
		"transfer_failed", // Joe LB: pool callback issue, NOT token honeypot
		"transferfailed",
		"transfer failed",
		"stf",
		// AMM output/amount errors
		"insufficientamountout", // LBPair: slippage or liquidity shift
		"zero input",            // V2: rounding to zero at small amounts
		"zero amount",           // Zero output — tiny liquidity or rounding
		"v2: zero",              // UniswapV2 zero amounts
		// Flash loan / profit checks
		"insufficient profit", // Flash loan profit check — timing issue
		"insufficient output", // Slippage — timing issue
		"insufficient",        // Generic insufficient (balance, liquidity, etc.)
		// Timing / market conditions
		"expired",             // Deadline expired
		"too little received", // Slippage
		"too much requested",  // Slippage
		"slippage",            // Generic slippage
		"price impact",        // Price impact too high
		"stale",               // Stale price data
		"liquidity",           // Insufficient liquidity — temporary condition
		"locked",              // Reentrancy lock — pool temporarily busy
		"paused",              // Pool paused — temporary condition, NOT honeypot
		// Math / EVM errors
		"ds-math-sub-underflow", // SafeMath underflow (stale reserves)
		"overflow",              // Math overflow
		"out of gas",            // Gas estimation failure
		"intrinsic gas",         // Gas too low
		"sload",                 // EVM internal
		"internal error",        // EVM internal
		// Network / context errors
		"context canceled", // Timeout
		"context deadline", // Timeout
	}
	for _, p := range nonHoneypotPatterns {
		if strings.Contains(lower, p) {
			return false
		}
	}

	honeypotPatterns := []string{
		"trading not active",
		"trading is not active",
		"trading not enabled",
		"not allowed",
		"forbidden",
		"honeypot",
		"anti bot",
		"antibot",
		"not whitelisted",
		"blacklisted",
		"erc20: transfer amount exceeds", // max transfer limit
		"max wallet",
		"max transaction",
		"buy limit",
		"sell limit",
		"tx limit",
		"approve failed",      // Approve disabled = true honeypot
		"transferfrom failed", // transferFrom specifically blocked
	}
	for _, p := range honeypotPatterns {
		if strings.Contains(lower, p) {
			return true
		}
	}

	return false
}

// getRouteTokens returns non-safe tokens involved in the opportunity's route.
// Safe tokens = baseTokens + avalancheCommonTokens (never blacklisted).
func (a *AvalancheOnchainExecutor) getRouteTokens(opp *AvalancheOpportunity) []common.Address {
	safeSet := make(map[common.Address]struct{}, 20)
	g := a.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			safeSet[base] = struct{}{}
		}
	}
	for _, safe := range avalancheCommonTokens {
		safeSet[safe] = struct{}{}
	}

	a.poolsMu.RLock()
	defer a.poolsMu.RUnlock()

	var result []common.Address
	seen := make(map[common.Address]bool)
	for _, step := range opp.Steps {
		idx := step.PoolIndex.Uint64()
		for _, p := range a.pools {
			if p.Index == idx {
				for _, tok := range []common.Address{p.Token0, p.Token1} {
					if _, isSafe := safeSet[tok]; !isSafe && !seen[tok] {
						seen[tok] = true
						result = append(result, tok)
					}
				}
				break
			}
		}
	}
	return result
}

//  HONEYPOT TOKEN BLACKLIST

const honeypotBlacklistTTL = 1 * time.Hour

// blacklistToken adds a token to the honeypot blacklist with an expiry.
// Known tokens (avalancheCommonTokens + baseTokens) are never blacklisted.
func (a *AvalancheOnchainExecutor) blacklistToken(token common.Address) {
	// Never blacklist well-known tokens (WAVAX, USDC, JOE, LINK, MIM, etc.)
	for _, safe := range avalancheCommonTokens {
		if token == safe {
			return
		}
	}
	g := a.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if token == base {
				return
			}
		}
	}

	a.blacklistedTokensMu.Lock()
	a.blacklistedTokens[token] = time.Now().Add(honeypotBlacklistTTL)
	a.blacklistedTokensMu.Unlock()

	// Persist temp blacklist to disk so it survives restarts
	go a.saveTempBlacklist()

	symbol := token.Hex()[:10] + "..."
	if g != nil {
		g.mu.RLock()
		if s, ok := g.tokenSymbols[token]; ok {
			symbol = s
		}
		g.mu.RUnlock()
	}
	logger.Warn("Avalanche: token blacklisted as honeypot",
		logger.String("token", token.Hex()),
		logger.String("symbol", symbol),
		logger.String("ttl", honeypotBlacklistTTL.String()),
	)
}

// BlacklistTokenExternal adds a token to the blacklist from an external source
// (e.g. security checker detected transfer tax). Uses permanent blacklist.
func (a *AvalancheOnchainExecutor) BlacklistTokenExternal(tokenHex string) {
	token := common.HexToAddress(tokenHex)
	// Never blacklist well-known tokens
	for _, safe := range avalancheCommonTokens {
		if token == safe {
			return
		}
	}
	g := a.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if token == base {
				return
			}
		}
	}

	a.permanentBlacklistMu.Lock()
	if _, exists := a.permanentBlacklist[token]; exists {
		a.permanentBlacklistMu.Unlock()
		return
	}
	a.permanentBlacklist[token] = permBlacklistEntry{Reason: "external: tax/honeypot from security checker", AddedAt: time.Now()}
	a.permanentBlacklistMu.Unlock()
	a.savePersistentBlacklist()

	logger.Warn("Avalanche: token externally blacklisted (tax/honeypot)",
		logger.String("token", token.Hex()),
	)
}

// getBlacklistSnapshot returns a set of currently blacklisted tokens (non-expired + permanent).
func (a *AvalancheOnchainExecutor) getBlacklistSnapshot() map[common.Address]struct{} {
	now := time.Now()

	// Start with permanent blacklist (skip expired entries)
	a.permanentBlacklistMu.RLock()
	snapshot := make(map[common.Address]struct{}, len(a.permanentBlacklist)+len(a.blacklistedTokens))
	for token, entry := range a.permanentBlacklist {
		if !entry.AddedAt.IsZero() && now.Sub(entry.AddedAt) > permanentBlacklistTTL {
			continue // expired
		}
		snapshot[token] = struct{}{}
	}
	a.permanentBlacklistMu.RUnlock()

	// Add TTL-based blacklist
	a.blacklistedTokensMu.RLock()
	defer a.blacklistedTokensMu.RUnlock()
	for token, expiry := range a.blacklistedTokens {
		if now.Before(expiry) {
			snapshot[token] = struct{}{}
		}
	}
	return snapshot
}

// cleanExpiredBlacklist removes expired entries from the blacklist.
func (a *AvalancheOnchainExecutor) cleanExpiredBlacklist() {
	now := time.Now()
	a.blacklistedTokensMu.Lock()
	defer a.blacklistedTokensMu.Unlock()
	for token, expiry := range a.blacklistedTokens {
		if now.After(expiry) {
			delete(a.blacklistedTokens, token)
		}
	}
}

func (a *AvalancheOnchainExecutor) cleanBaseTokensFromBlacklists() {
	safeSet := make(map[common.Address]struct{}, len(avalancheCommonTokens)+50)
	for _, safe := range avalancheCommonTokens {
		safeSet[safe] = struct{}{}
	}
	if g := a.graph.Load(); g != nil {
		for _, base := range g.baseTokens {
			safeSet[base] = struct{}{}
		}
	}

	cleaned := 0

	// 1. Temp blacklist (blacklistedTokens)
	a.blacklistedTokensMu.Lock()
	for token := range a.blacklistedTokens {
		if _, ok := safeSet[token]; ok {
			delete(a.blacklistedTokens, token)
			cleaned++
			logger.Warn("[BASE_PROTECTED] removed base token from TEMP blacklist",
				logger.String("token", token.Hex()),
			)
		}
	}
	a.blacklistedTokensMu.Unlock()

	// 2. Permanent blacklist
	a.permanentBlacklistMu.Lock()
	for token := range a.permanentBlacklist {
		if _, ok := safeSet[token]; ok {
			delete(a.permanentBlacklist, token)
			cleaned++
			logger.Warn("[BASE_PROTECTED] removed base token from PERMANENT blacklist",
				logger.String("token", token.Hex()),
			)
		}
	}
	a.permanentBlacklistMu.Unlock()

	// 3. Scan blacklist
	a.scanBlacklistMu.Lock()
	for token := range a.scanBlacklist {
		if _, ok := safeSet[token]; ok {
			delete(a.scanBlacklist, token)
			cleaned++
			logger.Warn("[BASE_PROTECTED] removed base token from SCAN blacklist",
				logger.String("token", token.Hex()),
			)
		}
	}
	a.scanBlacklistMu.Unlock()

	// 4. Gas failure counters
	a.gasFailCountMu.Lock()
	for token := range a.gasFailCount {
		if _, ok := safeSet[token]; ok {
			delete(a.gasFailCount, token)
			cleaned++
		}
	}
	a.gasFailCountMu.Unlock()

	// 5. Token failure counters
	a.tokenFailuresMu.Lock()
	for token := range a.tokenFailures {
		if _, ok := safeSet[token]; ok {
			delete(a.tokenFailures, token)
			cleaned++
		}
	}
	a.tokenFailuresMu.Unlock()

	if cleaned > 0 {
		logger.Info("[BASE_PROTECTED] startup blacklist cleanup complete",
			logger.Int("cleaned_entries", cleaned),
		)
		// Persist cleaned blacklists
		go a.saveTempBlacklist()
		go a.savePersistentBlacklist()
	}
}

// v3VirtualReservesOnchain computes virtual reserves from sqrtPriceX96 and liquidity.
// Formula: reserve0 = L * 2^96 / sqrtPriceX96, reserve1 = L * sqrtPriceX96 / 2^96.
//
// IMPORTANT: This formula is valid ONLY within the current tick range. It assumes
// uniform liquidity at the current price. For large swaps that cross tick boundaries,
// the actual available reserves may differ significantly. Use simV3Swap for accurate
// multi-tick simulation.
//
// Returns (zero, zero) if inputs are nil, non-positive, or would produce overflow.
func v3VirtualReservesOnchain(sqrtPriceX96, liquidity *big.Int) (reserve0, reserve1 *big.Int) {
	if sqrtPriceX96 == nil || sqrtPriceX96.Sign() <= 0 || liquidity == nil || liquidity.Sign() <= 0 {
		return new(big.Int), new(big.Int)
	}
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)

	// Guard: sqrtPriceX96 must not be zero (already checked above) to avoid division by zero.
	// Also cap reserves to prevent unreasonable values from corrupted on-chain data.
	reserve0 = new(big.Int).Mul(liquidity, q96)
	reserve0.Div(reserve0, sqrtPriceX96)
	reserve1 = new(big.Int).Mul(liquidity, sqrtPriceX96)
	reserve1.Div(reserve1, q96)

	// Sanity cap: if either reserve exceeds 2^192 (unreasonable for any token),
	// treat as corrupted data and return zeros.
	maxSane := new(big.Int).Lsh(big.NewInt(1), 192)
	if reserve0.Cmp(maxSane) > 0 || reserve1.Cmp(maxSane) > 0 {
		return new(big.Int), new(big.Int)
	}

	return reserve0, reserve1
}

//  POOL-LEVEL EXEC FAILURE TRACKING
//  Deactivates pools that repeatedly revert on-chain despite passing off-chain sim.
//  Exponential backoff reactivation: 30min → 2h → 6h → 24h (max).

const poolExecFailThreshold = 10 // consecutive exec_fail before deactivation
const persistentPoolFailsPath = "data/avalanche_pool_deactivations.json"
const persistentTempBlacklistPath = "data/avalanche_temp_blacklist.json"

// poolFailState tracks per-pool failure history with exponential backoff.
type poolFailState struct {
	ConsecFails   int           // consecutive failures in current activation window
	TotalRounds   int           // how many times this pool has been deactivated
	DeactivatedAt time.Time     // when it was last deactivated
	BackoffDur    time.Duration // current backoff duration
}

// poolFailStateJSON is the JSON-serializable version of poolFailState.
type poolFailStateJSON struct {
	ConsecFails   int    `json:"consec_fails"`
	TotalRounds   int    `json:"total_rounds"`
	DeactivatedAt string `json:"deactivated_at,omitempty"` // RFC3339
	BackoffSec    int    `json:"backoff_sec"`
}

// savePoolFailState persists pool deactivation state to disk.
func (a *AvalancheOnchainExecutor) savePoolFailState() {
	a.poolExecFailsMu.Lock()
	raw := make(map[string]poolFailStateJSON, len(a.poolExecFails))
	for pidx, state := range a.poolExecFails {
		entry := poolFailStateJSON{
			ConsecFails: state.ConsecFails,
			TotalRounds: state.TotalRounds,
			BackoffSec:  int(state.BackoffDur.Seconds()),
		}
		if !state.DeactivatedAt.IsZero() {
			entry.DeactivatedAt = state.DeactivatedAt.Format(time.RFC3339)
		}
		raw[fmt.Sprintf("%d", pidx)] = entry
	}
	a.poolExecFailsMu.Unlock()

	data, err := json.Marshal(raw)
	if err != nil {
		logger.Warn("Avalanche: could not marshal pool fail state", logger.Err(err))
		return
	}
	if err := os.WriteFile(persistentPoolFailsPath, data, 0644); err != nil {
		logger.Warn("Avalanche: could not save pool fail state", logger.Err(err))
	}
}

// loadPoolFailState restores pool deactivation state from disk.
func (a *AvalancheOnchainExecutor) loadPoolFailState() {
	data, err := os.ReadFile(persistentPoolFailsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("Avalanche: could not read pool fail state", logger.Err(err))
		}
		return
	}

	raw := make(map[string]poolFailStateJSON)
	if err := json.Unmarshal(data, &raw); err != nil {
		logger.Warn("Avalanche: could not parse pool fail state", logger.Err(err))
		return
	}

	a.poolExecFailsMu.Lock()
	loaded, stillActive := 0, 0
	for pidxStr, entry := range raw {
		var pidx uint64
		if _, err := fmt.Sscanf(pidxStr, "%d", &pidx); err != nil {
			continue
		}

		state := &poolFailState{
			ConsecFails: entry.ConsecFails,
			TotalRounds: entry.TotalRounds,
			BackoffDur:  time.Duration(entry.BackoffSec) * time.Second,
		}
		if entry.DeactivatedAt != "" {
			if t, err := time.Parse(time.RFC3339, entry.DeactivatedAt); err == nil {
				state.DeactivatedAt = t
			}
		}

		a.poolExecFails[pidx] = state
		loaded++

		// Always re-deactivate pools that have deactivation history.
		// The reactivateExpiredPools() goroutine will handle re-testing
		// after the backoff timer expires. This prevents the first-scan
		// failure burst where pools with expired backoff get hit again.
		if state.TotalRounds > 0 {
			a.SetPoolActive(pidx, false)
			stillActive++
		}
	}
	a.poolExecFailsMu.Unlock()

	logger.Info("Avalanche: loaded pool deactivation state",
		logger.Int("total_loaded", loaded),
		logger.Int("still_deactivated", stillActive),
	)
}

// saveTempBlacklist persists the temporary token blacklist to disk.
func (a *AvalancheOnchainExecutor) saveTempBlacklist() {
	a.blacklistedTokensMu.RLock()
	raw := make(map[string]string, len(a.blacklistedTokens))
	now := time.Now()
	for addr, expiry := range a.blacklistedTokens {
		if expiry.After(now) { // only save non-expired entries
			raw[addr.Hex()] = expiry.Format(time.RFC3339)
		}
	}
	a.blacklistedTokensMu.RUnlock()

	data, err := json.Marshal(raw)
	if err != nil {
		logger.Warn("Avalanche: could not marshal temp blacklist", logger.Err(err))
		return
	}
	if err := os.WriteFile(persistentTempBlacklistPath, data, 0644); err != nil {
		logger.Warn("Avalanche: could not save temp blacklist", logger.Err(err))
	}
}

// loadTempBlacklist restores the temporary token blacklist from disk.
func (a *AvalancheOnchainExecutor) loadTempBlacklist() {
	data, err := os.ReadFile(persistentTempBlacklistPath)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("Avalanche: could not read temp blacklist", logger.Err(err))
		}
		return
	}

	raw := make(map[string]string)
	if err := json.Unmarshal(data, &raw); err != nil {
		logger.Warn("Avalanche: could not parse temp blacklist", logger.Err(err))
		return
	}

	now := time.Now()
	a.blacklistedTokensMu.Lock()
	loaded := 0
	for addrHex, expiryStr := range raw {
		expiry, err := time.Parse(time.RFC3339, expiryStr)
		if err != nil || expiry.Before(now) {
			continue // skip expired or invalid entries
		}
		if common.IsHexAddress(addrHex) {
			a.blacklistedTokens[common.HexToAddress(addrHex)] = expiry
			loaded++
		}
	}
	a.blacklistedTokensMu.Unlock()

	logger.Info("Avalanche: loaded temp blacklist from disk",
		logger.Int("active_entries", loaded),
	)
}

// poolBackoffDuration returns the backoff duration for a given deactivation round.
// Round 0: 15min, Round 1: 1h, Round 2: 3h, Round 3+: 6h (max).
// For hub pools (containing base tokens), backoff is capped at 30 minutes
// because deactivating them kills too many routes.
func poolBackoffDuration(round int, isHubPool bool) time.Duration {
	if isHubPool {
		// Hub pools are critical for route formation — escalating backoff.
		// Chronically broken hub pools (like V3 pools with wrong sqrtPriceX96)
		// need longer backoff to avoid wasting eth_call budget.
		switch {
		case round <= 0:
			return 10 * time.Minute
		case round == 1:
			return 30 * time.Minute
		case round == 2:
			return 1 * time.Hour
		default:
			return 2 * time.Hour // cap at 2h for hub pools
		}
	}
	switch {
	case round <= 0:
		return 15 * time.Minute
	case round == 1:
		return 1 * time.Hour
	case round == 2:
		return 3 * time.Hour
	default:
		return 6 * time.Hour
	}
}

// isPoolHub returns true if at least one of the pool's tokens is a base/common token.
// Hub pools are critical for route formation and should have shorter backoff.
func (a *AvalancheOnchainExecutor) isPoolHub(token0, token1 common.Address) bool {
	g := a.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if token0 == base || token1 == base {
				return true
			}
		}
	}
	for _, safe := range avalancheCommonTokens {
		if token0 == safe || token1 == safe {
			return true
		}
	}
	return false
}

// trackPoolExecFailure increments exec failure counters for all pools in a route.
// After poolExecFailThreshold consecutive failures, the pool is deactivated.
func (a *AvalancheOnchainExecutor) trackPoolExecFailure(opp *AvalancheOpportunity, blockNum uint64) {
	a.poolExecFailsMu.Lock()
	defer a.poolExecFailsMu.Unlock()

	for _, step := range opp.Steps {
		pidx := step.PoolIndex.Uint64()

		state, exists := a.poolExecFails[pidx]
		if !exists {
			state = &poolFailState{}
			a.poolExecFails[pidx] = state
		}
		state.ConsecFails++

		if state.ConsecFails >= poolExecFailThreshold {
			// Get pool info first (needed for hub detection and logging)
			a.poolsMu.RLock()
			var poolAddr common.Address
			var token0, token1 common.Address
			var poolType uint8
			for _, p := range a.pools {
				if p.Index == pidx {
					poolAddr = p.Pool
					token0 = p.Token0
					token1 = p.Token1
					poolType = p.PoolType
					break
				}
			}
			a.poolsMu.RUnlock()

			// Check if this is a hub pool (contains a base token)
			hub := a.isPoolHub(token0, token1)
			backoff := poolBackoffDuration(state.TotalRounds, hub)
			state.DeactivatedAt = time.Now()
			state.BackoffDur = backoff
			state.TotalRounds++
			state.ConsecFails = 0 // reset for next activation window

			logger.Warn("[POOL-DEACTIVATE] pool exceeded exec failure threshold",
				logger.Uint64("block", blockNum),
				logger.Uint64("pool_idx", pidx),
				logger.String("pool_addr", poolAddr.Hex()),
				logger.String("token0", token0.Hex()),
				logger.String("token1", token1.Hex()),
				logger.Int("pool_type", int(poolType)),
				logger.Int("deactivation_round", state.TotalRounds),
				logger.Bool("hub_pool", hub),
				logger.String("backoff", backoff.String()),
				logger.String("route", opp.Route),
			)

			a.SetPoolActive(pidx, false)

			// Escalation: if a pool has been deactivated 5+ times, permanently
			// blacklist its non-base tokens. This catches tokens that cause
			// generic "execution reverted" (not just TRANSFER_FAILED).
			if state.TotalRounds >= 5 {
				a.escalatePoolToTokenBlacklist(pidx, token0, token1, state.TotalRounds)
			}
		}
	}

	// Persist deactivation state after any changes
	go a.savePoolFailState()
}

// escalatePoolToTokenBlacklist permanently bans non-base tokens from a pool
// that has been deactivated too many times. Prevents routes from being selected
// after pool reactivation since the token itself is banned.
func (a *AvalancheOnchainExecutor) escalatePoolToTokenBlacklist(
	poolIdx uint64, token0, token1 common.Address, rounds int,
) {
	// Check each token: if it's not a base/common token, blacklist it
	safeSet := make(map[common.Address]struct{}, 20)
	for _, safe := range avalancheCommonTokens {
		safeSet[safe] = struct{}{}
	}
	g := a.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			safeSet[base] = struct{}{}
		}
	}

	reason := fmt.Sprintf("pool %d deactivated %d rounds — persistent exec failure", poolIdx, rounds)
	if _, ok := safeSet[token0]; !ok {
		a.addToPermanentBlacklist(token0, reason)
	}
	if _, ok := safeSet[token1]; !ok {
		a.addToPermanentBlacklist(token1, reason)
	}
}

// resetPoolExecFailure resets failure counters for pools in a successful route.
// Called on exec_ok — proof that the pool works fine, clear all failure state.
func (a *AvalancheOnchainExecutor) resetPoolExecFailure(opp *AvalancheOpportunity) {
	a.poolExecFailsMu.Lock()
	defer a.poolExecFailsMu.Unlock()

	for _, step := range opp.Steps {
		pidx := step.PoolIndex.Uint64()
		delete(a.poolExecFails, pidx)
	}
}

// poolReactivationLoop periodically checks if deactivated pools should be reactivated.
// Runs in background goroutine, checks every 5 minutes.
func (a *AvalancheOnchainExecutor) poolReactivationLoop() {
	defer a.wg.Done()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			a.reactivateExpiredPools()
		}
	}
}

// reactivateExpiredPools checks all deactivated pools and reactivates those
// whose backoff period has expired.
func (a *AvalancheOnchainExecutor) reactivateExpiredPools() {
	now := time.Now()
	a.poolExecFailsMu.Lock()
	defer a.poolExecFailsMu.Unlock()

	for pidx, state := range a.poolExecFails {
		if state.DeactivatedAt.IsZero() || state.BackoffDur == 0 {
			continue
		}
		if now.Sub(state.DeactivatedAt) >= state.BackoffDur {
			// Backoff expired — reactivate pool for another try
			state.ConsecFails = 0
			state.DeactivatedAt = time.Time{}
			state.BackoffDur = 0

			a.SetPoolActive(pidx, true)

			// Get pool info for logging and hub detection
			a.poolsMu.RLock()
			var poolAddr, token0, token1 common.Address
			for _, p := range a.pools {
				if p.Index == pidx {
					poolAddr = p.Pool
					token0 = p.Token0
					token1 = p.Token1
					break
				}
			}
			a.poolsMu.RUnlock()

			hub := a.isPoolHub(token0, token1)
			nextBackoff := poolBackoffDuration(state.TotalRounds, hub)
			logger.Info("[POOL-REACTIVATE] pool backoff expired, reactivating",
				logger.Uint64("pool_idx", pidx),
				logger.String("pool_addr", poolAddr.Hex()),
				logger.Int("deactivation_round", state.TotalRounds),
				logger.Bool("hub_pool", hub),
				logger.String("next_backoff_if_fail", nextBackoff.String()),
			)
		}
	}
}

// reapplyPoolDeactivations restores Active=false for pools still in backoff.
// Called after SetPools() which overwrites the pool array with fresh on-chain data.
func (a *AvalancheOnchainExecutor) reapplyPoolDeactivations() {
	now := time.Now()
	a.poolExecFailsMu.Lock()
	defer a.poolExecFailsMu.Unlock()

	reapplied := 0
	for pidx, state := range a.poolExecFails {
		if state.DeactivatedAt.IsZero() || state.BackoffDur == 0 {
			continue
		}
		// Still within backoff window — re-deactivate
		if now.Sub(state.DeactivatedAt) < state.BackoffDur {
			a.SetPoolActive(pidx, false)
			reapplied++
		}
	}
	if reapplied > 0 {
		logger.Info("Re-applied pool deactivations after SetPools",
			logger.Int("pools_deactivated", reapplied),
		)
	}
}

// logPeriodicStats logs summary statistics every 100 blocks.
func (a *AvalancheOnchainExecutor) logPeriodicStats(blockNum uint64, activePools int) {
	// Count pools with liquidity > $1000
	a.lowLiqPoolsMu.RLock()
	lowLiqCount := len(a.lowLiqPools)
	a.lowLiqPoolsMu.RUnlock()
	highLiqPools := activePools - lowLiqCount
	if highLiqPools < 0 {
		highLiqPools = 0
	}

	// Deactivated pools count
	a.poolExecFailsMu.Lock()
	deactivatedCount := 0
	for _, state := range a.poolExecFails {
		if !state.DeactivatedAt.IsZero() {
			deactivatedCount++
		}
	}
	a.poolExecFailsMu.Unlock()

	// Blacklist counts
	a.blacklistedTokensMu.RLock()
	tempBlacklistCount := len(a.blacklistedTokens)
	a.blacklistedTokensMu.RUnlock()
	permBlacklistCount := a.getPermanentBlacklistCount()

	// Routes this hour
	a.hourlyRoutesMu.Lock()
	hourlyRouteCount := len(a.hourlyRoutes)
	if time.Now().After(a.hourlyReset) {
		hourlyRouteCount = len(a.hourlyRoutes)
		a.hourlyRoutes = make(map[string]struct{}, 256)
		a.hourlyReset = time.Now().Add(time.Hour)
	}
	a.hourlyRoutesMu.Unlock()

	// Route count from graph
	routeCount := 0
	if g := a.graph.Load(); g != nil {
		routeCount = g.GetRouteCount()
	}

	totalPools := 0
	trulyActivePools := 0
	a.poolsMu.RLock()
	totalPools = len(a.pools)
	for _, p := range a.pools {
		if p.Active {
			trulyActivePools++
		}
	}
	a.poolsMu.RUnlock()

	// Detector stats (reset hourly for rate visibility)
	detFound := a.detectorFound.Load()
	detPass := a.detectorPassRecheck.Load()
	detExec := a.detectorExecuted.Load()
	detDrop := a.detectorDropped.Load()

	logger.Info("[STATS] periodic summary",
		logger.Uint64("block", blockNum),
		logger.Int("total_pools", totalPools),
		logger.Int("active_pools", trulyActivePools),
		logger.Int("scan_eligible", activePools),
		logger.Int("high_liq_pools_gt1k", highLiqPools),
		logger.Int("low_liq_filtered", lowLiqCount),
		logger.Int("deactivated_exec_fail", deactivatedCount),
		logger.Int("deactivated_liq_filter", totalPools-trulyActivePools),
		logger.Int("temp_blacklist_tokens", tempBlacklistCount),
		logger.Int("perm_blacklist_tokens", permBlacklistCount),
		logger.Int("graph_routes", routeCount),
		logger.Int("hourly_unique_arb_routes", hourlyRouteCount),
		logger.Uint64("total_scans", a.totalScans.Load()),
		logger.Uint64("total_opps_found", a.totalOpps.Load()),
		logger.Uint64("total_executed", a.totalExecuted.Load()),
		logger.Uint64("detector_found", detFound),
		logger.Uint64("detector_pass_recheck", detPass),
		logger.Uint64("detector_executed", detExec),
		logger.Uint64("detector_dropped", detDrop),
	)
}

// refreshLBBaseFactors queries getStaticFeeParameters() for all active LB pools
// refreshV3PoolPrices batch-reads slot0() + liquidity() for all V3/Algebra pools
// that appear in the current route graph via Multicall3. Updates the persistent
// reserve cache so FindAllProfitableOpportunities uses fresh sqrtPriceX96 values.
// Without this, V3 pools that haven't had Swap events remain stale → phantom profits.
func (a *AvalancheOnchainExecutor) refreshV3PoolPrices(ctx context.Context, blockNum uint64) {
	g := a.graph.Load()
	if g == nil {
		return
	}

	// Collect unique V3/Algebra pool indices from graph edges
	a.poolsMu.RLock()
	poolsCopy := a.pools
	a.poolsMu.RUnlock()

	type v3Pool struct {
		index uint64
		addr  common.Address
		ptype uint8
	}
	var v3Pools []v3Pool
	seen := make(map[uint64]bool)
	for _, p := range poolsCopy {
		if (p.PoolType == 1 || p.PoolType == 3) && !seen[p.Index] {
			seen[p.Index] = true
			v3Pools = append(v3Pools, v3Pool{index: p.Index, addr: p.Pool, ptype: p.PoolType})
		}
	}

	if len(v3Pools) == 0 {
		return
	}

	// Build Multicall3 calls: slot0() + liquidity() per pool (2 calls each)
	sSlot0 := []byte{0x38, 0x50, 0xc7, 0xbd}       // slot0()
	sLiquidity := []byte{0x1a, 0x68, 0x65, 0x02}   // liquidity()
	sGlobalState := []byte{0xe7, 0x6c, 0x01, 0xe4} // globalState() for Algebra

	type callMeta struct {
		poolIdx  int // index in v3Pools slice
		callType string
	}

	calls := make([]evm.Multicall3Call, 0, len(v3Pools)*2)
	metas := make([]callMeta, 0, len(v3Pools)*2)

	for i, p := range v3Pools {
		if p.ptype == 3 { // Algebra: globalState() instead of slot0()
			calls = append(calls, evm.Multicall3Call{Target: p.addr, AllowFailure: true, CallData: sGlobalState})
			metas = append(metas, callMeta{i, "algebra_gs"})
		} else { // V3: slot0()
			calls = append(calls, evm.Multicall3Call{Target: p.addr, AllowFailure: true, CallData: sSlot0})
			metas = append(metas, callMeta{i, "v3_slot0"})
		}
		calls = append(calls, evm.Multicall3Call{Target: p.addr, AllowFailure: true, CallData: sLiquidity})
		metas = append(metas, callMeta{i, "liq"})
	}

	// Execute in chunks (Multicall3 has practical limits ~500 calls per batch)
	const chunkSize = 400
	updated := 0

	for start := 0; start < len(calls); start += chunkSize {
		end := start + chunkSize
		if end > len(calls) {
			end = len(calls)
		}
		chunk := calls[start:end]
		chunkMetas := metas[start:end]

		results, err := evm.Multicall3Aggregate(ctx, a.evmClient, chunk, 600)
		if err != nil {
			logger.Warn("[V3-REFRESH] Multicall3 failed", logger.Err(err), logger.Int("chunk_start", start))
			continue
		}

		// Parse results and update persistent reserves
		type parsedV3 struct {
			sqrtPriceX96 *big.Int
			tick         int32
			liquidity    *big.Int
			dynamicFee   uint16
			hasPrice     bool
			hasLiq       bool
		}
		parsed := make(map[int]*parsedV3) // keyed by v3Pools index

		for ci, meta := range chunkMetas {
			if ci >= len(results) || !results[ci].Success || len(results[ci].ReturnData) == 0 {
				continue
			}
			data := results[ci].ReturnData

			p, ok := parsed[meta.poolIdx]
			if !ok {
				p = &parsedV3{}
				parsed[meta.poolIdx] = p
			}

			switch meta.callType {
			case "v3_slot0":
				if len(data) >= 64 {
					sqrtPrice := new(big.Int).SetBytes(data[0:32])
					if sqrtPrice.Sign() > 0 {
						p.sqrtPriceX96 = sqrtPrice
						tickBig := new(big.Int).SetBytes(data[32:64])
						if tickBig.Bit(255) == 1 {
							tickBig.Sub(tickBig, new(big.Int).Lsh(big.NewInt(1), 256))
						}
						p.tick = int32(tickBig.Int64())
						p.hasPrice = true
					}
				}
			case "algebra_gs":
				if len(data) >= 96 {
					sqrtPrice := new(big.Int).SetBytes(data[0:32])
					if sqrtPrice.Sign() > 0 {
						p.sqrtPriceX96 = sqrtPrice
						tickBig := new(big.Int).SetBytes(data[32:64])
						if tickBig.Bit(255) == 1 {
							tickBig.Sub(tickBig, new(big.Int).Lsh(big.NewInt(1), 256))
						}
						p.tick = int32(tickBig.Int64())
						feeBig := new(big.Int).SetBytes(data[64:96])
						p.dynamicFee = uint16(feeBig.Uint64())
						p.hasPrice = true
					}
				}
			case "liq":
				if len(data) >= 32 {
					p.liquidity = new(big.Int).SetBytes(data[0:32])
					p.hasLiq = true
				}
			}
		}

		// Apply updates to persistent reserves
		a.persistentReservesMu.Lock()
		for poolSliceIdx, pv := range parsed {
			if !pv.hasPrice {
				continue
			}
			poolInfo := v3Pools[poolSliceIdx]
			existing, exists := a.persistentReserves[poolInfo.index]
			if !exists {
				existing = OnchainReserveData{PoolIndex: poolInfo.index, Success: true}
			}
			existing.SqrtPriceX96 = pv.sqrtPriceX96
			existing.Tick = pv.tick
			if pv.hasLiq && pv.liquidity != nil {
				existing.Liquidity = pv.liquidity
			}
			if pv.dynamicFee > 0 {
				existing.DynamicFee = pv.dynamicFee
			}
			a.persistentReserves[poolInfo.index] = existing
			updated++
		}
		a.persistentReservesMu.Unlock()

		// Sync cached pointer map
		a.cachedReservesMapMu.Lock()
		for poolSliceIdx, pv := range parsed {
			if !pv.hasPrice {
				continue
			}
			poolInfo := v3Pools[poolSliceIdx]
			if r, ok := a.cachedReservesMap[poolInfo.index]; ok {
				r.SqrtPriceX96 = pv.sqrtPriceX96
				r.Tick = pv.tick
				if pv.hasLiq && pv.liquidity != nil {
					r.Liquidity = pv.liquidity
				}
				if pv.dynamicFee > 0 {
					r.DynamicFee = pv.dynamicFee
				}
			}
		}
		a.cachedReservesMapMu.Unlock()
	}

	// Also update event cache so the next scan cycle sees fresh values
	// Read persistent first (no nested locks), then write to eventCache
	cacheUpdates := make(map[uint64]*CachedReserve, len(v3Pools))
	a.persistentReservesMu.RLock()
	for poolSliceIdx := range v3Pools {
		poolInfo := v3Pools[poolSliceIdx]
		res, ok := a.persistentReserves[poolInfo.index]
		if ok && res.SqrtPriceX96 != nil && res.SqrtPriceX96.Sign() > 0 {
			cacheUpdates[poolInfo.index] = &CachedReserve{
				Data:        res,
				BlockNumber: blockNum,
			}
		}
	}
	a.persistentReservesMu.RUnlock()
	a.eventCacheMu.Lock()
	for idx, cached := range cacheUpdates {
		a.eventCache[idx] = cached
	}
	a.eventCacheMu.Unlock()

	if updated > 0 {
		logger.Info("[V3-REFRESH] batch price refresh completed",
			logger.Uint64("block", blockNum),
			logger.Int("v3_pools_total", len(v3Pools)),
			logger.Int("updated", updated),
		)
	}
}

// via Multicall3 and updates the graph's LB base factor cache. This ensures the
// fee calculation in calcLBFeeBps uses up-to-date baseFactor values, not stale
// startup data. Called periodically from scanAndExecute (every 3600 blocks).
func (a *AvalancheOnchainExecutor) refreshLBBaseFactors(ctx context.Context) {
	g := a.graph.Load()
	if g == nil {
		return
	}

	// Collect active LB pools
	a.poolsMu.RLock()
	type lbPool struct {
		Addr  common.Address
		Index uint64
	}
	lbPools := make([]lbPool, 0, 256)
	for _, pool := range a.pools {
		if pool.PoolType == 4 && pool.Active {
			lbPools = append(lbPools, lbPool{Addr: pool.Pool, Index: pool.Index})
		}
	}
	a.poolsMu.RUnlock()

	if len(lbPools) == 0 {
		return
	}

	// getStaticFeeParameters() selector: first 4 bytes of keccak256
	feeParamsSelector := crypto.Keccak256([]byte("getStaticFeeParameters()"))[:4]

	// Multicall3 ABI (aggregate3)
	multicall3ABI, err := abi.JSON(strings.NewReader(`[{"inputs":[{"components":[{"name":"target","type":"address"},{"name":"allowFailure","type":"bool"},{"name":"callData","type":"bytes"}],"name":"calls","type":"tuple[]"}],"name":"aggregate3","outputs":[{"components":[{"name":"success","type":"bool"},{"name":"returnData","type":"bytes"}],"name":"returnData","type":"tuple[]"}],"stateMutability":"payable","type":"function"}]`))
	if err != nil {
		logger.Error("Avalanche: failed to parse multicall3 ABI for LB refresh", logger.Err(err))
		return
	}
	multicall3Addr := common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")

	const batchSize = 300
	result := make(map[uint64]uint16, len(lbPools))

	for batchStart := 0; batchStart < len(lbPools); batchStart += batchSize {
		batchEnd := batchStart + batchSize
		if batchEnd > len(lbPools) {
			batchEnd = len(lbPools)
		}
		batch := lbPools[batchStart:batchEnd]

		type call struct {
			Target       common.Address
			AllowFailure bool
			CallData     []byte
		}
		calls := make([]call, 0, len(batch))
		for _, p := range batch {
			calls = append(calls, call{Target: p.Addr, AllowFailure: true, CallData: feeParamsSelector})
		}

		mcData, packErr := multicall3ABI.Pack("aggregate3", calls)
		if packErr != nil {
			continue
		}

		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		mcOut, callErr := a.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &multicall3Addr,
			Data: mcData,
		})
		cancel()
		if callErr != nil {
			logger.Warn("Avalanche: multicall error refreshing LB base factors", logger.Err(callErr))
			continue
		}

		mcResults, unpackErr := multicall3ABI.Methods["aggregate3"].Outputs.Unpack(mcOut)
		if unpackErr != nil || len(mcResults) == 0 {
			continue
		}

		resultsSlice, ok := mcResults[0].([]struct {
			Success    bool   `json:"success"`
			ReturnData []byte `json:"returnData"`
		})
		if !ok {
			continue
		}

		for i, p := range batch {
			if i >= len(resultsSlice) {
				break
			}
			res := resultsSlice[i]
			if !res.Success || len(res.ReturnData) < 32 {
				continue
			}
			bfBig := new(big.Int).SetBytes(res.ReturnData[:32])
			bf := uint16(bfBig.Uint64())
			if bf > 0 {
				result[p.Index] = bf
			}
		}
	}

	if len(result) > 0 {
		g.SetLBBaseFactorBatch(result)
		logger.Info("Avalanche: LB base factors updated",
			logger.Int("pools_updated", len(result)),
			logger.Int("total_lb_pools", len(lbPools)),
		)
	}
}

//  PERSISTENT BLACKLIST (survives restarts)

const persistentBlacklistPath = "data/avalanche_blacklist.json"
const permanentBlacklistThreshold = 5            // gas failures before permanent ban
const permanentBlacklistTTL = 1 * 24 * time.Hour // 1 day — tokens get a second chance

// permBlacklistEntry stores reason and timestamp for TTL-based permanent blacklist.
type permBlacklistEntry struct {
	Reason  string    `json:"reason"`
	AddedAt time.Time `json:"added_at"`
}

// loadPersistentBlacklist reads the permanent blacklist from a JSON file.
// Supports both old format {"addr": "reason"} and new format {"addr": {"reason":"...","added_at":"..."}}.
// Entries older than permanentBlacklistTTL (30 days) are expired and not loaded.
func (a *AvalancheOnchainExecutor) loadPersistentBlacklist() {
	data, err := os.ReadFile(persistentBlacklistPath)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("Avalanche: could not read persistent blacklist", logger.Err(err))
		}
		return
	}

	// Try new format first: {"addr": {"reason":"...", "added_at":"..."}}
	rawNew := make(map[string]permBlacklistEntry)
	if err := json.Unmarshal(data, &rawNew); err != nil {
		// Fallback to old format: {"addr": "reason"}
		rawOld := make(map[string]string)
		if err2 := json.Unmarshal(data, &rawOld); err2 != nil {
			logger.Warn("Avalanche: could not parse persistent blacklist", logger.Err(err2))
			return
		}
		// Convert old format — assign current time so they expire in 30 days from now
		for addrHex, reason := range rawOld {
			rawNew[addrHex] = permBlacklistEntry{Reason: reason, AddedAt: time.Now()}
		}
	}

	now := time.Now()
	a.permanentBlacklistMu.Lock()
	loaded, expired := 0, 0
	for addrHex, entry := range rawNew {
		if !common.IsHexAddress(addrHex) {
			continue
		}
		// Skip entries older than TTL
		if !entry.AddedAt.IsZero() && now.Sub(entry.AddedAt) > permanentBlacklistTTL {
			expired++
			continue
		}
		// If AddedAt is zero (old format migrated), set to now
		if entry.AddedAt.IsZero() {
			entry.AddedAt = now
		}
		a.permanentBlacklist[common.HexToAddress(addrHex)] = entry
		loaded++
	}
	a.permanentBlacklistMu.Unlock()

	logger.Info("Avalanche: loaded persistent blacklist",
		logger.Int("loaded", loaded),
		logger.Int("expired_ttl", expired),
	)

	// Re-save to update format and remove expired entries
	if expired > 0 {
		go a.savePersistentBlacklist()
	}
}

// savePersistentBlacklist writes the permanent blacklist to a JSON file.
// Only saves non-expired entries.
func (a *AvalancheOnchainExecutor) savePersistentBlacklist() {
	now := time.Now()
	a.permanentBlacklistMu.RLock()
	raw := make(map[string]permBlacklistEntry, len(a.permanentBlacklist))
	for addr, entry := range a.permanentBlacklist {
		if !entry.AddedAt.IsZero() && now.Sub(entry.AddedAt) > permanentBlacklistTTL {
			continue // skip expired
		}
		raw[addr.Hex()] = entry
	}
	a.permanentBlacklistMu.RUnlock()

	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		logger.Warn("Avalanche: could not marshal persistent blacklist", logger.Err(err))
		return
	}

	if err := os.WriteFile(persistentBlacklistPath, data, 0644); err != nil {
		logger.Warn("Avalanche: could not save persistent blacklist", logger.Err(err))
	}
}

// IsTokenPermanentlyBlacklisted checks if a token (lowercase hex) is in the permanent blacklist.
// Used by the offchain scanner honeypot checker to filter the same tokens as onchain.
func (a *AvalancheOnchainExecutor) IsTokenPermanentlyBlacklisted(tokenHex string) bool {
	addr := common.HexToAddress(tokenHex)
	a.permanentBlacklistMu.RLock()
	entry, exists := a.permanentBlacklist[addr]
	a.permanentBlacklistMu.RUnlock()
	if !exists {
		return false
	}
	// Check TTL
	if !entry.AddedAt.IsZero() && time.Since(entry.AddedAt) > permanentBlacklistTTL {
		return false
	}
	return true
}

// IsTokenBlacklisted checks if a token is in ANY blacklist (permanent OR temporary TTL-based).
// Used by detector's isTokenSafeForTrading to match the same filtering as executor's pre-exec check.
func (a *AvalancheOnchainExecutor) IsTokenBlacklisted(tokenHex string) bool {
	addr := common.HexToAddress(tokenHex)

	a.permanentBlacklistMu.RLock()
	entry, permBanned := a.permanentBlacklist[addr]
	a.permanentBlacklistMu.RUnlock()
	if permBanned {
		// Check TTL — expired entries are not considered banned
		if entry.AddedAt.IsZero() || time.Since(entry.AddedAt) <= permanentBlacklistTTL {
			return true
		}
	}

	a.blacklistedTokensMu.RLock()
	expiry, tempBanned := a.blacklistedTokens[addr]
	a.blacklistedTokensMu.RUnlock()
	if tempBanned && time.Now().Before(expiry) {
		return true
	}

	return false
}

// addToPermanentBlacklist permanently bans a token and persists to disk.
func (a *AvalancheOnchainExecutor) addToPermanentBlacklist(token common.Address, reason string) {
	// Never blacklist well-known tokens
	for _, safe := range avalancheCommonTokens {
		if token == safe {
			return
		}
	}
	g := a.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if token == base {
				return
			}
		}
	}

	a.permanentBlacklistMu.Lock()
	if existing, exists := a.permanentBlacklist[token]; exists {
		// Already present and not expired — skip
		if existing.AddedAt.IsZero() || time.Since(existing.AddedAt) <= permanentBlacklistTTL {
			a.permanentBlacklistMu.Unlock()
			return
		}
		// Expired — re-add with fresh timestamp
	}
	a.permanentBlacklist[token] = permBlacklistEntry{Reason: reason, AddedAt: time.Now()}
	a.permanentBlacklistMu.Unlock()

	symbol := token.Hex()[:10] + "..."
	if g != nil {
		g.mu.RLock()
		if s, ok := g.tokenSymbols[token]; ok {
			symbol = s
		}
		g.mu.RUnlock()
	}
	logger.Warn("Avalanche: token PERMANENTLY blacklisted",
		logger.String("token", token.Hex()),
		logger.String("symbol", symbol),
		logger.String("reason", reason),
	)

	// Save to disk
	a.savePersistentBlacklist()
}

// isAMMTimingError returns true if the error is a normal AMM/timing error
// (stale reserves, front-running, slippage) that should NOT count towards
// permanent blacklisting. Works for all DEXes (Joe, Pangolin, Sushi, Uniswap, etc.)
func isAMMTimingError(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	ammPatterns := []string{
		// NOTE: ": k" (constant product invariant) is intentionally NOT excluded.
		// K errors that repeat indicate fee-on-transfer tokens, not timing issues.
		// These tokens should be blacklisted via trackGasFailure after threshold.
		"insufficient profit", // flash loan profit check
		"insufficient output", // slippage
		"too little received", // slippage
		"too much requested",  // slippage
		"expired",             // deadline
		"stale",               // stale price
		"price moved",         // price movement
		"old",                 // outdated state
		"liquidity",           // insufficient liquidity (temporary)
		"missing trie node",   // pruned node state — not a token problem
		"trie node",           // any trie-related RPC error
	}
	for _, p := range ammPatterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// trackGasFailure increments the gas failure counter for non-safe tokens in a route.
// After permanentBlacklistThreshold failures → token is permanently blacklisted.
// NOTE: context canceled, RPC errors, and AMM timing errors are excluded.
func (a *AvalancheOnchainExecutor) trackGasFailure(opp *AvalancheOpportunity, errMsg string) {
	// Skip AMM timing errors — these are NOT token problems
	if isAMMTimingError(errMsg) {
		return
	}

	nonBase := a.getRouteTokens(opp)
	if len(nonBase) == 0 {
		return
	}

	a.gasFailCountMu.Lock()
	for _, token := range nonBase {
		a.gasFailCount[token]++
		count := a.gasFailCount[token]
		if count >= permanentBlacklistThreshold {
			a.gasFailCountMu.Unlock()
			// addToPermanentBlacklist safely skips avalancheCommonTokens + baseTokens
			a.addToPermanentBlacklist(token, fmt.Sprintf("gas_fail x%d: %s", count, truncateErr(errMsg)))
			a.gasFailCountMu.Lock()
		}
	}
	a.gasFailCountMu.Unlock()
}

// resetGasFailCount resets gas failure counter for tokens in a successful route.
// Called on gas_ok/exec_ok so legitimate tokens that sometimes fail due to timing
// don't get permanently blacklisted.
func (a *AvalancheOnchainExecutor) resetGasFailCount(opp *AvalancheOpportunity) {
	nonBase := a.getRouteTokens(opp)
	if len(nonBase) == 0 {
		return
	}

	a.gasFailCountMu.Lock()
	defer a.gasFailCountMu.Unlock()

	for _, token := range nonBase {
		delete(a.gasFailCount, token)
	}
}

// resetTokenFailures resets the temp blacklist failure counter for tokens in a successful route.
// Without this, tokenFailures accumulates forever and eventually blacklists legit tokens.
func (a *AvalancheOnchainExecutor) resetTokenFailures(opp *AvalancheOpportunity) {
	nonBase := a.getRouteTokens(opp)
	if len(nonBase) == 0 {
		return
	}
	a.tokenFailuresMu.Lock()
	for _, token := range nonBase {
		delete(a.tokenFailures, token)
	}
	a.tokenFailuresMu.Unlock()
}

// getPermanentBlacklistCount returns the number of permanently blacklisted tokens.
func (a *AvalancheOnchainExecutor) getPermanentBlacklistCount() int {
	a.permanentBlacklistMu.RLock()
	defer a.permanentBlacklistMu.RUnlock()
	return len(a.permanentBlacklist)
}

// truncateErr returns first 80 chars of error message for storage.
func truncateErr(s string) string {
	if len(s) > 80 {
		return s[:80]
	}
	return s
}

// scanBlacklistAdd adds a token to the persistent cross-block scan blacklist.
// The token will be skipped in opportunity validation until currentBlock + ttlBlocks.
func (a *AvalancheOnchainExecutor) scanBlacklistAdd(token common.Address, currentBlock uint64, ttlBlocks uint64) {
	for _, safe := range avalancheCommonTokens {
		if token == safe {
			return
		}
	}
	if g := a.graph.Load(); g != nil {
		for _, base := range g.baseTokens {
			if token == base {
				return
			}
		}
	}

	expiresAt := currentBlock + ttlBlocks
	a.scanBlacklistMu.Lock()
	// Only extend TTL, never shorten
	if existing, ok := a.scanBlacklist[token]; !ok || expiresAt > existing {
		a.scanBlacklist[token] = expiresAt
	}
	a.scanBlacklistMu.Unlock()
}

// scanBlacklistCheck returns true if the token is blacklisted at the given block.
func (a *AvalancheOnchainExecutor) scanBlacklistCheck(token common.Address, currentBlock uint64) bool {
	a.scanBlacklistMu.RLock()
	expiresAt, exists := a.scanBlacklist[token]
	a.scanBlacklistMu.RUnlock()
	return exists && currentBlock < expiresAt
}

// scanBlacklistPrune removes expired entries from the persistent scan blacklist.
// Called once per block to keep the map from growing unbounded.
func (a *AvalancheOnchainExecutor) scanBlacklistPrune(currentBlock uint64) {
	a.scanBlacklistMu.Lock()
	for tok, exp := range a.scanBlacklist {
		if currentBlock >= exp {
			delete(a.scanBlacklist, tok)
		}
	}
	a.scanBlacklistMu.Unlock()
}

// scanBlacklistLen returns the current size of the persistent scan blacklist.
func (a *AvalancheOnchainExecutor) scanBlacklistLen() int {
	a.scanBlacklistMu.RLock()
	defer a.scanBlacklistMu.RUnlock()
	return len(a.scanBlacklist)
}

// blacklistRouteTokens smartly identifies honeypot tokens from a failed route.
// For 2-hop routes (A→B→A): B is the only non-base token → blacklist after 5+ failures.
// For 3-hop routes (A→B→C→A): increment failure counter for non-base tokens.
// Only blacklist after high threshold to avoid banning legit tokens due to stale reserves.
// NOTE: Cross-goroutine propagation is handled by persistent scanBlacklist (map+mutex) on the executor.
// This function only manages the TTL-based blacklist (a.blacklistedTokens).
func (a *AvalancheOnchainExecutor) blacklistRouteTokens(
	opp *AvalancheOpportunity,
	g *AvalancheGraph,
	_ map[common.Address]struct{}, // unused, kept for signature compatibility
	errMsgs ...string, // optional error message — only blacklist on honeypot-specific errors
) {
	errMsg := ""
	if len(errMsgs) > 0 {
		errMsg = errMsgs[0]
	}

	lower := strings.ToLower(errMsg)

	// FAST PATH: TRANSFER_FAILED = confirmed fee-on-transfer or honeypot token.
	// These tokens fundamentally cannot be swapped through our contract.
	// Don't wait for 5 failures — blacklist immediately on first occurrence.
	if strings.Contains(lower, "transfer_failed") || strings.Contains(lower, "transfer failed") ||
		strings.Contains(lower, "transferfailed") {
		nonBase := a.getRouteTokens(opp)
		for _, token := range nonBase {
			a.blacklistToken(token) // temp blacklist with TTL
			// Also add to permanent blacklist so it persists across restarts
			reason := fmt.Sprintf("immediate: TRANSFER_FAILED in route %s", opp.Route)
			a.permanentBlacklistMu.Lock()
			if _, exists := a.permanentBlacklist[token]; !exists {
				a.permanentBlacklist[token] = permBlacklistEntry{Reason: reason, AddedAt: time.Now()}
			}
			a.permanentBlacklistMu.Unlock()
			logger.Warn("Immediate blacklist: TRANSFER_FAILED token",
				logger.String("token", token.Hex()),
				logger.String("route", opp.Route),
			)
		}
		go a.savePersistentBlacklist()
		// Immediate graph rebuild to purge routes containing blacklisted tokens.
		// Without this, phantom routes keep appearing until next periodic rebuild (~60s).
		go func() {
			logger.Info("[AVAX] Rebuilding graph after TRANSFER_FAILED blacklist",
				logger.Int("blacklisted_tokens", len(nonBase)),
			)
			a.RebuildGraph()
		}()
		return
	}

	// FAST PATH 2: "V2: zero input" / "Joe: K" in 2-hop route = confirmed fee-on-transfer.
	// In a 2-hop route (1 non-base token), the single intermediate token is DEFINITELY
	// the culprit — its transfer tax eats the output → next pool receives 0 input.
	// Blacklist immediately after 3 occurrences (not 1, to avoid false positives from dust).
	isFeeOnTransferSignature := strings.Contains(lower, "zero input") || strings.Contains(lower, "zero amount") ||
		(strings.Contains(lower, ": k") && !strings.Contains(lower, "ok"))
	if isFeeOnTransferSignature {
		nonBase := a.getRouteTokens(opp)
		if len(nonBase) == 1 {
			a.tokenFailuresMu.Lock()
			a.tokenFailures[nonBase[0]]++
			count := a.tokenFailures[nonBase[0]]
			a.tokenFailuresMu.Unlock()
			if count >= 3 {
				reason := fmt.Sprintf("fee-on-transfer (zero input x%d) in route %s", count, opp.Route)
				a.permanentBlacklistMu.Lock()
				if _, exists := a.permanentBlacklist[nonBase[0]]; !exists {
					a.permanentBlacklist[nonBase[0]] = permBlacklistEntry{Reason: reason, AddedAt: time.Now()}
					logger.Warn("Permanent blacklist: fee-on-transfer token (zero input)",
						logger.String("token", nonBase[0].Hex()),
						logger.String("route", opp.Route),
						logger.Int("fail_count", count),
					)
				}
				a.permanentBlacklistMu.Unlock()
				a.blacklistToken(nonBase[0])
				go a.savePersistentBlacklist()
			}
			return
		}
		// For 3+ hop routes with zero input, fall through to trackGasFailure (via caller)
		return
	}

	// Classify error type
	isHoneypot := isHoneypotError(errMsg)

	// Skip errors that are NOT honeypot indicators:
	// - Pool/AMM errors (insufficient profit) — blacklist POOL, not token
	// - context canceled = timeout
	// - RPC connectivity = network error
	if !isHoneypot {
		return
	}
	if strings.Contains(lower, "context canceled") || strings.Contains(lower, "post \"") {
		return
	}

	// Use getRouteTokens to extract non-base tokens
	nonBase := a.getRouteTokens(opp)
	if len(nonBase) == 0 {
		return
	}

	if len(nonBase) == 1 {
		a.tokenFailuresMu.Lock()
		a.tokenFailures[nonBase[0]]++
		if a.tokenFailures[nonBase[0]] >= 5 {
			a.tokenFailuresMu.Unlock()
			a.blacklistToken(nonBase[0])
		} else {
			a.tokenFailuresMu.Unlock()
		}
		return
	}

	threshold := 10

	a.tokenFailuresMu.Lock()
	for _, token := range nonBase {
		a.tokenFailures[token]++
		if a.tokenFailures[token] >= threshold {
			a.tokenFailuresMu.Unlock()
			a.blacklistToken(token)
			a.tokenFailuresMu.Lock()
		}
	}
	a.tokenFailuresMu.Unlock()
}

// SetHoneypotDetectedHandler sets a callback invoked when execution identifies a honeypot token.
// The callback receives the chain name and list of token addresses (lowercase hex) to remove.
func (a *AvalancheOnchainExecutor) SetHoneypotDetectedHandler(fn func(chain string, tokenAddrs []string)) {
	a.onHoneypotDetected = fn
}

// Start begins the on-chain executor block loop and event subscription.
func (a *AvalancheOnchainExecutor) Start() error {
	// Use CompareAndSwap to atomically check-and-set, eliminating the
	// TOCTOU race where two goroutines both see running==false, both proceed to
	// create contexts and start goroutines, causing double-start.
	if !a.running.CompareAndSwap(false, true) {
		return fmt.Errorf("avalanche on-chain executor already running")
	}

	a.ctx, a.cancel = context.WithCancel(context.Background())

	// Open debug log file for swap analysis
	if err := a.openDebugLog(); err != nil {
		logger.Warn("Avalanche: could not open debug log", logger.Err(err))
	}

	// Load persistent blacklist from disk (honeypots confirmed in previous sessions)
	a.loadPersistentBlacklist()

	// Sync config.yaml blacklist_tokens into executor's permanent blacklist.
	// Config blacklist is also used by security.Checker, but the onchain executor
	// uses its own permanentBlacklist for route filtering — keep them in sync.
	if cfgBL := a.executor.config.Security.BlacklistTokens; len(cfgBL) > 0 {
		a.permanentBlacklistMu.Lock()
		synced := 0
		for _, addrHex := range cfgBL {
			if common.IsHexAddress(addrHex) {
				addr := common.HexToAddress(addrHex)
				if _, exists := a.permanentBlacklist[addr]; !exists {
					a.permanentBlacklist[addr] = permBlacklistEntry{Reason: "config: blacklist_tokens", AddedAt: time.Now()}
					synced++
				}
			}
		}
		a.permanentBlacklistMu.Unlock()
		if synced > 0 {
			logger.Info("Avalanche: synced config blacklist_tokens to permanent blacklist",
				logger.Int("synced", synced),
				logger.Int("config_total", len(cfgBL)),
			)
		}
	}

	// Load pool deactivation state from disk (avoid re-learning on restart)
	a.loadPoolFailState()

	// Load temporary blacklist from disk (honeypots with TTL)
	a.loadTempBlacklist()

	a.cleanBaseTokensFromBlacklists()

	// Periodic blacklist cleanup — remove expired entries every 30 minutes
	// Also decay tokenFailures counters to prevent accumulation of stale failures
	go func() {
		ticker := time.NewTicker(30 * time.Minute)
		decayTicker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		defer decayTicker.Stop()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
				a.blacklistedTokensMu.RLock()
				before := len(a.blacklistedTokens)
				a.blacklistedTokensMu.RUnlock()
				a.cleanExpiredBlacklist()
				a.blacklistedTokensMu.RLock()
				after := len(a.blacklistedTokens)
				a.blacklistedTokensMu.RUnlock()
				if before != after {
					logger.Info("Blacklist cleanup: removed expired entries",
						logger.Int("before", before),
						logger.Int("after", after),
						logger.Int("removed", before-after),
					)
					// Persist updated blacklist
					a.saveTempBlacklist()
				}
			case <-decayTicker.C:
				// Decay tokenFailures: halve counters every 5 min.
				// This prevents stale failures from accumulating and
				// blacklisting legitimate tokens that had temporary issues.
				a.tokenFailuresMu.Lock()
				for token, count := range a.tokenFailures {
					if count <= 1 {
						delete(a.tokenFailures, token)
					} else {
						a.tokenFailures[token] = count / 2
					}
				}
				a.tokenFailuresMu.Unlock()
			}
		}
	}()

	// Query flash loan liquidity from Balancer V2 and Aave V3
	// This discovers ALL available tokens and their max amounts, then expands base tokens.
	a.queryFlashLoanLiquidity(a.ctx)

	// Set minProfitWei=0 on contract so ANY positive profit passes the on-chain check.
	// This is a one-time tx at startup — contract currently has 0.01 AVAX minimum.
	a.setContractMinProfitZero(a.ctx)

	// fixV2PoolFees is now called from SetPools() after pools are loaded from contract.

	// Eagerly populate LB base factor cache at startup so calcLBFeeBps doesn't
	// fall back to the conservative binStep estimate for the first ~3600 blocks.
	{
		refreshCtx, refreshCancel := context.WithTimeout(a.ctx, 60*time.Second)
		a.refreshLBBaseFactors(refreshCtx)
		refreshCancel()
	}

	// Standard L1 mode: newHeads subscription (~2s blocks) + reserve event subscription
	a.wg.Add(3)
	go a.blockLoop()
	go a.startReserveEventSubscription()
	go a.poolReactivationLoop()

	// Background TX template refresh: pre-cache gas prices every 2s (1 block)
	// so execution path can skip RPC calls for baseFee/gasTipCap.
	go a.refreshTxTemplate(a.ctx)

	// Start liquidity filter if configured
	if a.liquidityFilter != nil {
		a.liquidityFilter.Start()
	}

	// Start mempool scanner for pending DEX swap detection
	mempoolScanner, mempoolErr := NewAvalancheMempoolScanner(a)
	if mempoolErr != nil {
		logger.Error("Failed to create mempool scanner", logger.Err(mempoolErr))
	} else {
		// Configure Snowsight mempool stream if available
		if a.snowsightWS != "" {
			mempoolScanner.SetSnowsightWS(a.snowsightWS)
			logger.Info("Snowsight mempool stream configured",
				logger.String("url", a.snowsightWS),
			)
		}
		a.mempoolScanner = mempoolScanner
		a.mempoolScanner.Start()
	}

	logger.Info("Avalanche on-chain executor started (L1 standard block mode ~2s + mempool)",
		logger.String("contract", a.contractAddr.Hex()),
	)

	return nil
}

// setContractMinProfitZero sends a tx to set minProfitWei=0 on the deployed contract.
// This lets ANY positive profit pass the on-chain require() check in flash loan callbacks.
// Uses eth_call to check first — skips if already 0 (avoids wasting nonce on every restart).
func (a *AvalancheOnchainExecutor) setContractMinProfitZero(ctx context.Context) {
	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		logger.Warn("Cannot set minProfitWei: wallet not configured")
		return
	}

	// First, check current value via eth_call (free, no nonce needed)
	readData, err := a.contractABI.Pack("minProfitWei")
	if err == nil {
		contractAddr := a.contractAddr
		checkCtx, checkCancel := context.WithTimeout(ctx, 3*time.Second)
		result, callErr := a.evmClient.CallContract(checkCtx, ethereum.CallMsg{
			To:   &contractAddr,
			Data: readData,
		})
		checkCancel()
		if callErr == nil && len(result) >= 32 {
			currentMin := new(big.Int).SetBytes(result[:32])
			if currentMin.Sign() == 0 {
				logger.Info("minProfitWei already 0 — no tx needed")
				return
			}
			logger.Info("minProfitWei is non-zero, sending setter tx",
				logger.String("current_value", currentMin.String()),
			)
		}
	}

	callData, err := a.contractABI.Pack("setMinProfitWei", big.NewInt(0))
	if err != nil {
		logger.Warn("Cannot pack setMinProfitWei", logger.Err(err))
		return
	}

	txCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Use the executor's managed nonce to avoid conflicts with trade nonces
	var nonce uint64
	if a.executor != nil {
		nonce, err = a.executor.getNonce(txCtx, "avalanche", a.evmClient, wallet.Address())
	} else {
		nonce, err = a.evmClient.GetPendingNonce(txCtx, wallet.Address())
	}
	if err != nil {
		logger.Warn("Cannot get nonce for setMinProfitWei", logger.Err(err))
		return
	}

	baseFee, err := a.evmClient.GetBaseFee(txCtx)
	if err != nil {
		logger.Warn("Cannot get baseFee for setMinProfitWei", logger.Err(err))
		return
	}

	gasTipCap, err := a.evmClient.GetGasTipCap(txCtx)
	if err != nil {
		// Fallback tip: 1.5 nAVAX
		gasTipCap = big.NewInt(1_500_000_000)
	}

	gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	gasFeeCap.Add(gasFeeCap, gasTipCap)

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   a.evmClient.GetChainID(),
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       uint64(100_000), // simple setter, 100k gas is plenty
		To:        &a.contractAddr,
		Value:     big.NewInt(0),
		Data:      callData,
	})

	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		logger.Warn("Cannot sign setMinProfitWei tx", logger.Err(err))
		return
	}

	txHash, err := a.evmClient.SendTransaction(txCtx, signedTx)
	if err != nil {
		logger.Warn("Failed to send setMinProfitWei tx", logger.Err(err))
		return
	}

	logger.Info("setMinProfitWei(0) tx sent — any profit now passes on-chain check",
		logger.String("tx_hash", txHash.Hex()),
		logger.Uint64("nonce", nonce),
	)
}

// fixV2PoolFees is a one-time migration that corrects V2 pool fees on the contract.
// V2 pools were registered with fee=3000 (interpreted as 30% by getV2AmountOut) instead
// of fee=30 (0.3%). This causes the contract to calculate much less output than the real
// DEX swap gives, making all routes fail with "execution reverted" or "insufficient profit".
func (a *AvalancheOnchainExecutor) fixV2PoolFees(ctx context.Context) {
	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return
	}

	a.poolsMu.RLock()
	type feeUpdate struct {
		index uint64
		old   uint32
	}
	var updates []feeUpdate
	for i := range a.pools {
		// V2 pools (type 0) with fee > 200 are likely mis-registered with V3-scale fees
		if a.pools[i].PoolType == 0 && a.pools[i].Fee > 200 {
			updates = append(updates, feeUpdate{a.pools[i].Index, a.pools[i].Fee})
		}
	}
	a.poolsMu.RUnlock()

	if len(updates) == 0 {
		logger.Info("fixV2PoolFees: no V2 pools need fee correction")
		return
	}

	logger.Info("fixV2PoolFees: correcting V2 pool fees on contract",
		logger.Int("pools_to_fix", len(updates)),
	)

	// Send updatePoolFee transactions in sequence (each needs confirmed nonce)
	fixed := 0
	for _, u := range updates {
		callData, err := a.contractABI.Pack("updatePoolFee",
			new(big.Int).SetUint64(u.index), // uint256 index
			big.NewInt(30),                  // uint24 newFee = 30 bps
		)
		if err != nil {
			logger.Warn("fixV2PoolFees: pack error", logger.Err(err))
			continue
		}

		txCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		var nonce uint64
		if a.executor != nil {
			nonce, err = a.executor.getNonce(txCtx, "avalanche", a.evmClient, wallet.Address())
		} else {
			nonce, err = a.evmClient.GetPendingNonce(txCtx, wallet.Address())
		}
		if err != nil {
			cancel()
			logger.Warn("fixV2PoolFees: nonce error", logger.Err(err))
			break
		}

		baseFee, err := a.evmClient.GetBaseFee(txCtx)
		if err != nil {
			cancel()
			logger.Warn("fixV2PoolFees: baseFee error", logger.Err(err))
			break
		}

		gasTipCap, _ := a.evmClient.GetGasTipCap(txCtx)
		if gasTipCap == nil {
			gasTipCap = big.NewInt(1_500_000_000)
		}
		gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
		gasFeeCap.Add(gasFeeCap, gasTipCap)

		tx := types.NewTx(&types.DynamicFeeTx{
			ChainID:   a.evmClient.GetChainID(),
			Nonce:     nonce,
			GasTipCap: gasTipCap,
			GasFeeCap: gasFeeCap,
			Gas:       uint64(80_000),
			To:        &a.contractAddr,
			Value:     big.NewInt(0),
			Data:      callData,
		})

		signedTx, err := wallet.SignTransaction(tx)
		if err != nil {
			cancel()
			logger.Warn("fixV2PoolFees: sign error", logger.Err(err))
			break
		}

		_, err = a.evmClient.SendTransaction(txCtx, signedTx)
		cancel()
		if err != nil {
			logger.Warn("fixV2PoolFees: send error",
				logger.Uint64("pool_index", u.index),
				logger.Err(err),
			)
			break
		}

		fixed++

		// Also update local Go pool array (lookup by Index, not slice position)
		a.poolsMu.Lock()
		for pi := range a.pools {
			if a.pools[pi].Index == u.index {
				a.pools[pi].Fee = 30
				break
			}
		}
		a.poolsMu.Unlock()

		// Brief pause between txs to avoid nonce issues
		time.Sleep(100 * time.Millisecond)
	}

	logger.Info("fixV2PoolFees: migration complete",
		logger.Int("fixed", fixed),
		logger.Int("total_needed", len(updates)),
	)
}

// Stop gracefully shuts down the executor and logs accumulated stats.
func (a *AvalancheOnchainExecutor) Stop() {
	if !a.running.Load() {
		return
	}

	logger.Info("Stopping Avalanche on-chain executor")

	// Stop mempool scanner first
	if a.mempoolScanner != nil {
		a.mempoolScanner.Stop()
	}

	// Stop liquidity filter
	if a.liquidityFilter != nil {
		a.liquidityFilter.Stop()
	}

	a.running.Store(false)
	a.cancel()
	a.wg.Wait()

	// Close debug log file
	a.closeDebugLog()

	// Persist pool deactivation state and temp blacklist to disk
	a.savePoolFailState()
	a.saveTempBlacklist()

	a.totalProfitMu.Lock()
	profitStr := a.totalProfit.String()
	a.totalProfitMu.Unlock()

	logger.Info("Avalanche on-chain executor stopped",
		logger.Uint64("total_scans", a.totalScans.Load()),
		logger.Uint64("total_opportunities", a.totalOpps.Load()),
		logger.Uint64("total_executed", a.totalExecuted.Load()),
		logger.String("total_profit_wei", profitStr),
	)
}

// GetContractABI returns the parsed contract ABI (used by PoolSyncer).
func (a *AvalancheOnchainExecutor) GetContractABI() (abi.ABI, error) {
	return a.contractABI, nil
}

// GetStats returns current executor statistics.
func (a *AvalancheOnchainExecutor) GetStats() map[string]interface{} {
	// Use defer Unlock for panic safety.
	a.totalProfitMu.Lock()
	defer a.totalProfitMu.Unlock()
	profitStr := a.totalProfit.String()

	return map[string]interface{}{
		"running":          a.running.Load(),
		"last_block":       a.lastBlock.Load(),
		"total_scans":      a.totalScans.Load(),
		"total_opps":       a.totalOpps.Load(),
		"total_executed":   a.totalExecuted.Load(),
		"total_profit":     profitStr,
		"last_scan_time":   time.Unix(0, a.lastScanTime.Load()).Format(time.RFC3339),
		"pools_registered": a.poolCount(),
	}
}

// poolCount returns the number of registered pools (thread-safe).
func (a *AvalancheOnchainExecutor) poolCount() int {
	a.poolsMu.RLock()
	defer a.poolsMu.RUnlock()
	return len(a.pools)
}

// OnchainEvalChan returns the read-only channel for on-chain evaluation events.
func (a *AvalancheOnchainExecutor) OnchainEvalChan() <-chan OnchainEvalEvent {
	return a.onchainEvalCh
}

// GetMonitorStats returns current monitor stats for WS broadcast.
func (a *AvalancheOnchainExecutor) GetMonitorStats() *ChainMonitorStats {
	a.totalProfitMu.Lock()
	profitStr := a.totalProfit.String()
	a.totalProfitMu.Unlock()

	block := a.lastBlock.Load()
	scans := a.totalScans.Load()
	opps := a.totalOpps.Load()

	stats := &ChainMonitorStats{
		Chain:     "avalanche",
		Enabled:   true,
		BlockNum:  block,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),

		TotalScans:     scans,
		ScanDurationMs: a.lastScanDurationMs.Load(),

		TotalOppsFound: opps,
		TotalExecuted:  a.totalExecuted.Load(),
		TotalReverts:   a.totalReverts.Load(),
		TotalProfit:    profitStr,

		DetectorReceived:        a.detectorFound.Load(),
		DetectorPreflightReject: a.detectorDropped.Load(),
		DetectorSimFail:         0,
		DetectorExecuted:        a.detectorExecuted.Load(),

		RecentEvents: a.monitorEvents.GetAll(),
	}

	// Graph stats
	if g := a.graph.Load(); g != nil {
		stats.RoutesTotal = g.GetRouteCount()
		stats.Rejections = g.GetDiagnostics()
	}

	// Pool counts
	a.poolsMu.RLock()
	stats.PoolsTotal = len(a.pools)
	activeCount := 0
	for _, p := range a.pools {
		if p.Active {
			activeCount++
		}
	}
	stats.PoolsActive = activeCount
	a.poolsMu.RUnlock()

	// Timing
	if ct := a.lastCycleTiming.Load(); ct != nil {
		stats.Timing = ct
	}

	// Mempool
	if a.mempoolScanner != nil {
		ms := a.mempoolScanner.GetStats()
		var pending, matched, scanned uint64
		if v, ok := ms["total_pending"]; ok {
			pending, _ = v.(uint64)
		}
		if v, ok := ms["total_matched"]; ok {
			matched, _ = v.(uint64)
		}
		if v, ok := ms["total_scanned"]; ok {
			scanned, _ = v.(uint64)
		}
		stats.Mempool = &MonitorMempoolStats{
			TotalPending: pending,
			TotalMatched: matched,
			TotalScanned: scanned,
		}
	}

	// Blacklist stats
	a.blacklistedTokensMu.RLock()
	stats.Blacklist.TempCount = len(a.blacklistedTokens)
	a.blacklistedTokensMu.RUnlock()

	a.permanentBlacklistMu.RLock()
	stats.Blacklist.PermCount = len(a.permanentBlacklist)
	a.permanentBlacklistMu.RUnlock()

	a.poolExecFailsMu.Lock()
	deactivated := 0
	now := time.Now()
	for _, fs := range a.poolExecFails {
		if !fs.DeactivatedAt.IsZero() && now.Before(fs.DeactivatedAt.Add(fs.BackoffDur)) {
			deactivated++
		}
	}
	a.poolExecFailsMu.Unlock()
	stats.Blacklist.DeactivatedPools = deactivated

	return stats
}

// SetPools replaces the pool registry (called after reading pools from contract).
func (a *AvalancheOnchainExecutor) SetPools(pools []OnchainPoolInfo) {
	// Build a set of all pool addresses, then filter out pools where
	// token0 or token1 is actually another pool's address (scam/junk pools).
	poolAddrSet := make(map[common.Address]bool, len(pools))
	for i := range pools {
		poolAddrSet[pools[i].Pool] = true
	}

	filtered := make([]OnchainPoolInfo, 0, len(pools))
	junkCount := 0
	for i := range pools {
		t0 := pools[i].Token0
		t1 := pools[i].Token1
		// Skip if token is actually a pool address (not a real ERC20)
		if poolAddrSet[t0] || poolAddrSet[t1] {
			junkCount++
			continue
		}
		filtered = append(filtered, pools[i])
	}
	if junkCount > 0 {
		logger.Warn("Avalanche: filtered junk pools (token is a pool address)",
			logger.Int("junk_removed", junkCount),
			logger.Int("clean_pools", len(filtered)),
		)
	}
	pools = filtered

	// V3/Algebra pools are now active — detector uses proper V3 concentrated liquidity math
	// (getAmountOutV3) and executor has simV3Swap for accurate recheck.
	v3Count := 0
	for i := range pools {
		if pools[i].PoolType == 1 || pools[i].PoolType == 3 { // V3, Algebra
			v3Count++
		}
	}
	if v3Count > 0 {
		logger.Info("Avalanche: V3/Algebra tick-based pools active",
			logger.Int("count", v3Count),
		)
	}

	// Preserve Active=false state from LiquidityFilter across SetPools reloads.
	// Without this, SetPools resets all pools to Active=true, and 57K dead pools
	// enter the graph until LiquidityFilter runs again (10 min delay).
	a.poolsMu.Lock()
	if len(a.pools) > 0 {
		oldActive := make(map[uint64]bool, len(a.pools))
		for _, old := range a.pools {
			if !old.Active {
				oldActive[old.Index] = false
			}
		}
		for i := range pools {
			if active, exists := oldActive[pools[i].Index]; exists && !active {
				pools[i].Active = false
			}
		}
	}
	a.pools = pools
	a.poolsMu.Unlock()

	// Re-apply deactivation state from poolExecFails.
	// SetPools replaces the pool array with fresh on-chain data where Active=true,
	// overwriting any local deactivation. We must restore deactivation for pools
	// that are still within their backoff window.
	a.reapplyPoolDeactivations()

	a.buildPoolAddressIndex()

	// Resolve V3 quoters in background — calls factory() on each V3 pool
	// to determine correct quoter per DEX. Does NOT block pool loading.
	go a.resolvePoolQuoters()

	// Rebuild mempool scanner's token pair index
	if a.mempoolScanner != nil {
		a.mempoolScanner.BuildTokenPairIndex()
	}

	active := 0
	for _, p := range pools {
		if p.Active {
			active++
		}
	}
	logger.Info("Avalanche on-chain pool registry updated",
		logger.Int("pool_count", len(pools)),
		logger.Int("active", active),
		logger.Int("v3_algebra", v3Count),
	)

	// fix V2 pool fees after pools are loaded (runs in background)
	go a.fixV2PoolFees(a.ctx)
}

// resolvePoolQuoters determines the correct QuoterV2 address for each V3/Algebra pool.
// It calls factory() on each V3 pool contract, maps the factory to the known quoter,
// and caches the result in poolQuoterCache. This runs once after pools are loaded.
func (a *AvalancheOnchainExecutor) resolvePoolQuoters() {
	a.poolsMu.RLock()
	pools := make([]OnchainPoolInfo, len(a.pools))
	copy(pools, a.pools)
	a.poolsMu.RUnlock()

	resolved := make(map[uint64]common.Address)
	var mu sync.Mutex
	eg, egCtx := errgroup.WithContext(context.Background())
	eg.SetLimit(64)
	factorySel := common.Hex2Bytes("c45a0155")

	for i := range pools {
		p := &pools[i]
		if p.PoolType != 1 && p.PoolType != 3 {
			continue
		}

		pool := p
		eg.Go(func() error {
			cCtx, cancel := context.WithTimeout(egCtx, 3*time.Second)
			defer cancel()
			res, err := a.evmClient.CallContract(cCtx, ethereum.CallMsg{To: &pool.Pool, Data: factorySel})
			mu.Lock()
			defer mu.Unlock()
			if err != nil || len(res) < 32 {
				resolved[pool.Index] = a.v3Quoter
				return nil
			}
			fAddr := common.BytesToAddress(res[12:32])
			if q, ok := a.v3FactoryToQuoter[fAddr]; ok {
				resolved[pool.Index] = q
			} else {
				resolved[pool.Index] = a.v3Quoter
			}
			return nil
		})
	}
	eg.Wait()

	a.poolQuoterCacheMu.Lock()
	a.poolQuoterCache = resolved
	a.poolQuoterCacheMu.Unlock()

	logger.Info("V3 pool quoter resolution complete (Parallel)", logger.Int("total", len(resolved)))
}

// getQuoterForPool returns the correct QuoterV2 address for a given pool index.
// Falls back to the default v3Quoter if pool is not in cache.
func (a *AvalancheOnchainExecutor) getQuoterForPool(poolIdx uint64) common.Address {
	a.poolQuoterCacheMu.RLock()
	quoter, ok := a.poolQuoterCache[poolIdx]
	a.poolQuoterCacheMu.RUnlock()
	if ok {
		return quoter
	}
	return a.v3Quoter
}

// getV3DeadDirsSnapshot returns a copy of v3DeadDirs for graph-level pre-filtering.
// Only includes entries younger than 100 blocks (~3.3 min at 2s/block).
// This is a coarser filter than the 1-block TTL in quoter validation (line 7208) —
// the graph filter prevents wasting quoter RPC calls on known-dead directions.
func (a *AvalancheOnchainExecutor) getV3DeadDirsSnapshot() map[uint64]struct{} {
	a.v3DeadDirsMu.RLock()
	defer a.v3DeadDirsMu.RUnlock()
	currentBlock := a.lastBlock.Load()
	result := make(map[uint64]struct{}, len(a.v3DeadDirs))
	for key, detectedBlock := range a.v3DeadDirs {
		if currentBlock-detectedBlock < 100 {
			result[key] = struct{}{}
		}
	}
	return result
}

// getSkipRoutesSnapshot returns a set of route keys currently in cooldown.
// Exported for mempool scanner.
func (a *AvalancheOnchainExecutor) getSkipRoutesSnapshot(blockNum uint64) map[string]struct{} {
	skipRoutes := make(map[string]struct{})

	a.failedRoutesMu.RLock()
	for key, entry := range a.failedRoutes {
		ttl := getRouteCooldownFromConfig(&a.executor.config.Executor, entry.Reason, entry.Count)
		if blockNum-entry.Block < ttl {
			skipRoutes[key] = struct{}{}
		}
	}
	a.failedRoutesMu.RUnlock()

	a.sessionBlacklistRoutesMu.RLock()
	for key := range a.sessionBlacklistRoutes {
		skipRoutes[key] = struct{}{}
	}
	a.sessionBlacklistRoutesMu.RUnlock()

	return skipRoutes
}

// purgeStaleV3DeadDirs removes entries older than 200 blocks (~6.7 min).
// Called periodically from the scan loop to prevent unbounded growth.
func (a *AvalancheOnchainExecutor) purgeStaleV3DeadDirs() {
	a.v3DeadDirsMu.Lock()
	defer a.v3DeadDirsMu.Unlock()
	currentBlock := a.lastBlock.Load()
	for key, detectedBlock := range a.v3DeadDirs {
		if currentBlock-detectedBlock > 200 {
			delete(a.v3DeadDirs, key)
		}
	}
}

// buildPoolAddressIndex builds pool address -> pool index reverse lookup for event cache.
func (a *AvalancheOnchainExecutor) buildPoolAddressIndex() {
	a.poolsMu.RLock()
	index := make(map[common.Address]uint64, len(a.pools))
	for _, pool := range a.pools {
		if pool.Active {
			index[pool.Pool] = pool.Index
		}
	}
	a.poolsMu.RUnlock()

	a.poolAddrIndexMu.Lock()
	a.poolAddrToIndex = index
	a.poolAddrIndexMu.Unlock()

	logger.Info("Avalanche: built pool address index for event cache",
		logger.Int("indexed_pools", len(index)),
	)
}

// IsReady returns true when the pool address index has been built and
// the executor is ready to accept forwarded detector opportunities.
func (a *AvalancheOnchainExecutor) IsReady() bool {
	a.poolAddrIndexMu.RLock()
	n := len(a.poolAddrToIndex)
	a.poolAddrIndexMu.RUnlock()
	return n > 0
}

// HasFlashLoanableToken returns true if at least one token in the opportunity path
// is flash-loanable (can be borrowed via Aave V3, Balancer, or is a known base token).
// Used by dispatch() to filter out opportunities that can never execute.
func (a *AvalancheOnchainExecutor) HasFlashLoanableToken(path []*detector.TradeLeg) bool {
	flashLoanable := make(map[common.Address]bool)
	if g := a.graph.Load(); g != nil {
		for _, bt := range g.GetBaseTokens() {
			flashLoanable[bt] = true
		}
	}
	for _, core := range []common.Address{
		avaxWAVAX, avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxWETHe,
		avaxWBTCe, avaxDAIe, avaxFRAX, avaxBTCb, avaxSAVAX, avaxJOE,
	} {
		flashLoanable[core] = true
	}
	for _, leg := range path {
		if flashLoanable[common.HexToAddress(leg.TokenIn)] {
			return true
		}
	}
	return false
}

// registerPoolOnDemand registers a single pool in the FlashBot contract that the
// detector discovered but the pool syncer hasn't registered yet.
// Returns the assigned pool index on success.
func (a *AvalancheOnchainExecutor) registerPoolOnDemand(ctx context.Context, leg *detector.TradeLeg) (uint64, error) {
	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return 0, fmt.Errorf("wallet not configured")
	}

	poolAddr := common.HexToAddress(leg.Pool)
	tokenIn := common.HexToAddress(leg.TokenIn)
	tokenOut := common.HexToAddress(leg.TokenOut)

	// Sort tokens: lower address = token0 (standard EVM convention)
	var token0, token1 common.Address
	var dec0, dec1 uint8
	if bytes.Compare(tokenIn.Bytes(), tokenOut.Bytes()) < 0 {
		token0, token1 = tokenIn, tokenOut
		dec0, dec1 = leg.TokenInDec, leg.TokenOutDec
	} else {
		token0, token1 = tokenOut, tokenIn
		dec0, dec1 = leg.TokenOutDec, leg.TokenInDec
	}
	if dec0 == 0 {
		dec0 = 18
	}
	if dec1 == 0 {
		dec1 = 18
	}

	// Derive pool type from DEX name
	poolType, ok := avalancheDexNameToPoolType(leg.DEX)
	if !ok {
		poolType = 0 // default V2
	}

	// Default fee based on pool type.
	// V2: fee in basis points (30 = 0.3%). Contract uses getV2AmountOut(amountIn, rIn, rOut, feeBps).
	// V3: fee in millionths (3000 = 0.3%). Corrected later by resolveV3Quoters reading on-chain fee().
	// LB: binStep in basis points (50 = 0.5%).
	var fee int64 = 30 // 30 bps = 0.3% default
	switch poolType {
	case 0: // V2 — basis points
		fee = 30
	case 1: // V3 — millionths (placeholder, real fee read from chain)
		fee = 3000
	case 4: // LB — binStep
		fee = 50
	}

	type ContractPoolInfo struct {
		Pool      common.Address
		PoolType  uint8
		Token0    common.Address
		Token1    common.Address
		Decimals0 uint8
		Decimals1 uint8
		Fee       *big.Int
		Active    bool
	}

	info := ContractPoolInfo{
		Pool:      poolAddr,
		PoolType:  poolType,
		Token0:    token0,
		Token1:    token1,
		Decimals0: dec0,
		Decimals1: dec1,
		Fee:       big.NewInt(fee),
		Active:    true,
	}

	callData, err := a.contractABI.Pack("registerPool", info)
	if err != nil {
		return 0, fmt.Errorf("pack registerPool: %w", err)
	}

	txCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	from := wallet.Address()
	gasEstimate, err := a.evmClient.EstimateGas(txCtx, ethereum.CallMsg{
		From: from,
		To:   &a.contractAddr,
		Data: callData,
	})
	if err != nil {
		return 0, fmt.Errorf("estimateGas registerPool: %w", err)
	}

	gasLimit := gasEstimate * 2
	if gasLimit > 500_000 {
		gasLimit = 500_000
	}

	nonce, err := a.evmClient.GetPendingNonce(txCtx, from)
	if err != nil {
		return 0, fmt.Errorf("get nonce: %w", err)
	}

	baseFee, err := a.evmClient.GetBaseFee(txCtx)
	if err != nil {
		return 0, fmt.Errorf("get base fee: %w", err)
	}

	gasTipCap, err := a.evmClient.GetGasTipCap(txCtx)
	if err != nil {
		// Fallback tip: 1.5 nAVAX
		gasTipCap = big.NewInt(1_500_000_000)
	}

	gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	gasFeeCap.Add(gasFeeCap, gasTipCap)

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   a.evmClient.GetChainID(),
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        &a.contractAddr,
		Value:     big.NewInt(0),
		Data:      callData,
	})
	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		return 0, fmt.Errorf("sign tx: %w", err)
	}

	txHash, err := a.evmClient.SendTransaction(txCtx, signedTx)
	if err != nil {
		return 0, fmt.Errorf("send tx: %w", err)
	}

	// Wait for receipt
	receipt, err := a.evmClient.WaitForReceipt(txCtx, txHash, 10*time.Second)
	if err != nil {
		return 0, fmt.Errorf("wait receipt: %w", err)
	}
	if receipt.Status == 0 {
		return 0, fmt.Errorf("registerPool tx reverted: %s", txHash.Hex())
	}

	// Read new pool count to determine index
	countData, _ := a.contractABI.Pack("getPoolCount")
	countOut, err := a.evmClient.CallContract(txCtx, ethereum.CallMsg{
		To:   &a.contractAddr,
		Data: countData,
	})
	if err != nil {
		return 0, fmt.Errorf("getPoolCount after register: %w", err)
	}
	countResults, err := a.contractABI.Methods["getPoolCount"].Outputs.Unpack(countOut)
	if err != nil || len(countResults) == 0 {
		return 0, fmt.Errorf("unpack getPoolCount: %w", err)
	}
	newCount := countResults[0].(*big.Int).Uint64()
	newIndex := newCount - 1 // last registered pool

	// Update internal state
	newPool := OnchainPoolInfo{
		Index:     newIndex,
		Pool:      poolAddr,
		PoolType:  poolType,
		Token0:    token0,
		Token1:    token1,
		Decimals0: dec0,
		Decimals1: dec1,
		Fee:       uint32(fee),
		Active:    true,
	}

	a.poolsMu.Lock()
	a.pools = append(a.pools, newPool)
	a.poolsMu.Unlock()

	a.poolAddrIndexMu.Lock()
	a.poolAddrToIndex[poolAddr] = newIndex
	a.poolAddrIndexMu.Unlock()

	logger.Info("Auto-registered missing pool in FlashBot contract",
		logger.String("pool", poolAddr.Hex()),
		logger.String("dex", leg.DEX),
		logger.Int("pool_type", int(poolType)),
		logger.String("token0", token0.Hex()),
		logger.String("token1", token1.Hex()),
		logger.Uint64("index", newIndex),
		logger.String("tx_hash", txHash.Hex()),
	)

	return newIndex, nil
}

// SetGraph sets the arbitrage route graph (thread-safe via poolsMu).
// Also prunes routes referencing pool indices not registered in the executor.
func (a *AvalancheOnchainExecutor) SetGraph(graph *AvalancheGraph) {
	// Prune routes that reference pools not in executor's pool list.
	// Graph may be built from a broader pool set (state manager) than what's
	// registered in the contract. Routes with missing pools waste scan time.
	a.poolsMu.RLock()
	validIndices := make(map[uint64]struct{}, len(a.pools))
	for _, p := range a.pools {
		validIndices[p.Index] = struct{}{}
	}
	a.poolsMu.RUnlock()

	if len(validIndices) > 0 {
		pruned := graph.PruneRoutesWithMissingPools(validIndices)
		if pruned > 0 {
			logger.Info("SetGraph: pruned routes with missing pool indices",
				logger.Int("pruned", pruned),
				logger.Int("remaining", graph.GetRouteCount()),
				logger.Int("executor_pools", len(validIndices)),
			)
		}
	}

	a.graph.Store(graph)
}

// GetRouteCount returns the total number of precomputed arbitrage routes in the graph.
func (a *AvalancheOnchainExecutor) GetRouteCount() int {
	if g := a.graph.Load(); g != nil {
		return g.GetRouteCount()
	}
	return 0
}

// GetUniquePairCount returns the number of unique token pairs covered by precomputed routes.
func (a *AvalancheOnchainExecutor) GetUniquePairCount() int {
	if g := a.graph.Load(); g != nil {
		return g.GetUniquePairCount()
	}
	return 0
}

// GetPoolStats returns total, active, and honeypot token counts for the scanner status.
func (a *AvalancheOnchainExecutor) GetPoolStats() (totalPools, activePools, honeypotTokens int) {
	a.poolsMu.RLock()
	totalPools = len(a.pools)
	activeCount := 0
	for _, p := range a.pools {
		if p.Active {
			activeCount++
		}
	}
	a.poolsMu.RUnlock()
	activePools = activeCount
	honeypotTokens = a.getPermanentBlacklistCount()
	return
}

// SetBenchmarkTracker sets the benchmark tracker for latency measurements.
func (a *AvalancheOnchainExecutor) SetBenchmarkTracker(t *benchmark.Tracker) {
	a.benchTracker.Store(t)
}

// SetLiquidityFilter attaches a liquidity filter to this executor.
func (a *AvalancheOnchainExecutor) SetLiquidityFilter(f *LiquidityFilter) {
	a.liquidityFilter = f
}

// SetPoolActive sets the Active flag for a pool by index (thread-safe).
// Used by LiquidityFilter to deactivate/reactivate pools.
func (a *AvalancheOnchainExecutor) SetPoolActive(index uint64, active bool) {
	a.poolsMu.Lock()
	for i := range a.pools {
		if a.pools[i].Index == index {
			a.pools[i].Active = active
			break
		}
	}
	a.poolsMu.Unlock()
}

// CallScanReserves is an exported wrapper for callScanReserves (used by LiquidityFilter).
func (a *AvalancheOnchainExecutor) CallScanReserves(ctx context.Context, indices []uint64) ([]OnchainReserveData, error) {
	return a.callScanReserves(ctx, indices)
}

// GetNativePriceUSD returns AVAX price in USD.
// Uses tiered lookup: state cache → DEX pairs (WAVAX/USDC, WAVAX/USDT) → zero.
// Never returns a hardcoded fallback — callers must handle zero gracefully.
func (a *AvalancheOnchainExecutor) GetNativePriceUSD() decimal.Decimal {
	if a.executor == nil || a.executor.state == nil {
		return decimal.Zero
	}
	sm := a.executor.state

	// Tier 1: Cached native token price (set by scanner from CoinGecko or DEX)
	if price, ok := sm.GetNativeTokenPrice("avalanche"); ok && !price.IsZero() {
		return price
	}

	// Tier 2: Live DEX pair lookup — WAVAX/USDC across multiple DEXes
	wavax := strings.ToLower(avaxWAVAX.Hex())
	usdc := strings.ToLower(avaxUSDC.Hex())
	usdce := strings.ToLower(avaxUSDCe.Hex())
	usdt := strings.ToLower(avaxUSDT.Hex())

	stables := []string{usdc, usdce, usdt}
	dexes := []string{"traderjoe_v2", "pangolin", "sushiswap", "uniswap_v2", "traderjoe_lb", "uniswap_v3"}

	// Decimal thresholds for sanity checks (no float for money)
	decThreshold001 := decimal.NewFromFloat(0.01)
	decThreshold100k := decimal.NewFromInt(100000)
	decThresholdOne := decimal.NewFromInt(1)
	decThresholdFive := decimal.NewFromInt(5)
	decThreshold500 := decimal.NewFromInt(500)

	for _, stable := range stables {
		for _, dex := range dexes {
			price, ok := sm.GetPriceDecimal("avalanche", dex, wavax, stable)
			if ok && price.GreaterThan(decThreshold001) && price.LessThan(decThreshold100k) {
				// Sanity check: AVAX should be ~$15-100. If price < $1,
				// it's likely inverted (USDC/WAVAX instead of WAVAX/USDC).
				if price.LessThan(decThresholdOne) {
					logger.Warn("[AVAX-PRICE] suspiciously low, trying invert",
						logger.String("dex", dex),
						logger.String("stable", stable),
						logger.String("raw_price", price.String()),
					)
					// Try reverse lookup
					priceRev, okRev := sm.GetPriceDecimal("avalanche", dex, stable, wavax)
					if okRev && priceRev.IsPositive() {
						inverted := decimal.NewFromInt(1).Div(priceRev)
						if inverted.GreaterThan(decThresholdFive) && inverted.LessThan(decThreshold500) {
							sm.SetNativeTokenPrice("avalanche", inverted)
							return inverted
						}
					}
					continue // skip this bad price
				}
				// Cache for subsequent calls within the same scan cycle
				sm.SetNativeTokenPrice("avalanche", price)
				return price
			}
		}
	}

	return decimal.Zero
}

//  BLOCK LOOP -- main goroutine

// blockLoop subscribes to new block headers on Avalanche C-Chain.
func (a *AvalancheOnchainExecutor) blockLoop() {
	defer a.wg.Done()

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for a.running.Load() {
		subStart := time.Now()
		err := a.runBlockSubscription()
		if err == nil {
			return
		}
		if !a.running.Load() {
			return
		}

		// If subscription was alive for >1 minute, reset backoff — this was a
		// healthy connection that dropped, not a repeated failure.
		if time.Since(subStart) > time.Minute {
			backoff = time.Second
		}

		logger.Warn("Avalanche block subscription error, reconnecting",
			logger.Err(err),
			logger.String("backoff", backoff.String()),
			logger.String("was_alive", time.Since(subStart).String()),
		)

		timer := time.NewTimer(backoff)
		select {
		case <-a.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

//  EVENT-DRIVEN BLOCK SCANNER — Target: <50ms from block to tx send
//
//  Instead of scanning ALL pool reserves every block (50-500ms),
//  this reads eth_getLogs for the block, updates ONLY changed pools,
//  and evaluates ONLY routes through those pools.
//
//  Flow:
//    newHead → eth_getLogs(Sync/SwapV3/LBSwap) → update changed pools →
//    FindOpportunitiesForChangedPools → fresh recheck → send tx

// Well-known event topics for DEX pool updates
var (
	// V2/Solidly Sync(uint112 reserve0, uint112 reserve1)
	syncTopicV2 = common.HexToHash("0x1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1")
	// V3/Algebra Swap(address sender, address recipient, int256 amount0, int256 amount1, uint160 sqrtPriceX96, uint128 liquidity, int24 tick)
	swapTopicV3 = common.HexToHash("0xc42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67")
	// LB V2.1 Swap(address indexed sender, address indexed to, uint24 id, bytes32 amountsIn, bytes32 amountsOut)
	lbSwapTopic = common.HexToHash("0xa29d964d39dd0a5d784296b10352b2018d3971b95230de57fde77621208ea713")
)

// eventDrivenScan processes a single block using event-driven scanning.
// Reads eth_getLogs for Sync/Swap events, updates only changed pools,
// finds opportunities only on routes through changed pools.
func (a *AvalancheOnchainExecutor) eventDrivenScan(ctx context.Context, blockNum uint64, header *types.Header) error {
	totalStart := time.Now()

	// 1. eth_getLogs for this block
	logsStart := time.Now()
	blockBig := new(big.Int).SetUint64(blockNum)

	a.poolAddrIndexMu.RLock()
	poolAddrIndex := a.poolAddrToIndex
	a.poolAddrIndexMu.RUnlock()

	if len(poolAddrIndex) == 0 {
		return nil
	}

	logsCtx, logsCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	filterQuery := ethereum.FilterQuery{
		FromBlock: blockBig,
		ToBlock:   blockBig,
		Topics:    [][]common.Hash{{syncTopicV2, swapTopicV3, lbSwapTopic}},
	}
	logs, err := a.evmClient.GetLogs(logsCtx, filterQuery)
	logsCancel()
	getLogsMs := float64(time.Since(logsStart).Microseconds()) / 1000.0

	if err != nil {
		return fmt.Errorf("eth_getLogs block %d: %w", blockNum, err)
	}

	// 2. Parse events, update cache, collect changed pool indices
	parseStart := time.Now()
	changedPoolsSet := make(map[uint64]struct{}, len(logs))

	for _, log := range logs {
		poolIndex, ok := poolAddrIndex[log.Address]
		if !ok {
			continue // Not a registered pool
		}

		changedPoolsSet[poolIndex] = struct{}{}

		// Update eventCache based on event type
		switch log.Topics[0] {
		case syncTopicV2:
			// Sync(uint112 reserve0, uint112 reserve1)
			if len(log.Data) < 64 {
				continue
			}
			reserve0 := new(big.Int).SetBytes(log.Data[:32])
			reserve1 := new(big.Int).SetBytes(log.Data[32:64])

			a.eventCacheMu.Lock()
			if existing, ok := a.eventCache[poolIndex]; ok {
				existing.Data.Reserve0 = reserve0
				existing.Data.Reserve1 = reserve1
				existing.Data.Success = true
				existing.BlockNumber = blockNum
				existing.UpdatedAt = time.Now()
			} else {
				a.eventCache[poolIndex] = &CachedReserve{
					Data: OnchainReserveData{
						PoolIndex: poolIndex,
						Success:   true,
						Reserve0:  reserve0,
						Reserve1:  reserve1,
					},
					BlockNumber: blockNum,
					UpdatedAt:   time.Now(),
				}
			}
			a.eventCacheMu.Unlock()

		case swapTopicV3:
			// V3 Swap: data has amount0, amount1, sqrtPriceX96, liquidity, tick
			if len(log.Data) < 160 {
				continue
			}
			sqrtPriceX96 := new(big.Int).SetBytes(log.Data[64:96])
			liquidity := new(big.Int).SetBytes(log.Data[96:128])
			// tick is int24, sign-extend from last 3 bytes of 32-byte word
			tickBytes := log.Data[128:160]
			tick := int32(new(big.Int).SetBytes(tickBytes).Int64())
			// Sign extend from 24 bits
			if tick >= 1<<23 {
				tick -= 1 << 24
			}

			// Compute virtual reserves so price evaluation sees non-zero values
			vr0, vr1 := v3VirtualReservesOnchain(sqrtPriceX96, liquidity)

			a.eventCacheMu.Lock()
			if existing, ok := a.eventCache[poolIndex]; ok {
				existing.Data.SqrtPriceX96 = sqrtPriceX96
				existing.Data.Liquidity = liquidity
				existing.Data.Tick = tick
				existing.Data.Reserve0 = vr0
				existing.Data.Reserve1 = vr1
				existing.Data.Success = true
				existing.BlockNumber = blockNum
				existing.UpdatedAt = time.Now()
			} else {
				a.eventCache[poolIndex] = &CachedReserve{
					Data: OnchainReserveData{
						PoolIndex:    poolIndex,
						Success:      true,
						SqrtPriceX96: sqrtPriceX96,
						Liquidity:    liquidity,
						Tick:         tick,
						Reserve0:     vr0,
						Reserve1:     vr1,
					},
					BlockNumber: blockNum,
					UpdatedAt:   time.Now(),
				}
			}
			a.eventCacheMu.Unlock()

		case lbSwapTopic:
			// LB V2.1 Swap: data = [id (uint24), amountsIn (bytes32), amountsOut (bytes32)]
			// amountsIn/amountsOut packing: upper 128 bits = amountY, lower 128 bits = amountX.
			// If swapForY (X→Y): amountsIn.X > 0, amountsOut.Y > 0 → ReserveX↑ ReserveY↓
			// If swapForX (Y→X): amountsIn.Y > 0, amountsOut.X > 0 → ReserveY↑ ReserveX↓
			if len(log.Data) >= 96 {
				activeId := new(big.Int).SetBytes(log.Data[:32])

				// Decode amountsIn (bytes32): upper 128 = amountInY, lower 128 = amountInX
				mask128 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
				amountsInRaw := new(big.Int).SetBytes(log.Data[32:64])
				amountInX := new(big.Int).And(amountsInRaw, mask128)
				amountInY := new(big.Int).Rsh(amountsInRaw, 128)

				// Decode amountsOut (bytes32): upper 128 = amountOutY, lower 128 = amountOutX
				amountsOutRaw := new(big.Int).SetBytes(log.Data[64:96])
				amountOutX := new(big.Int).And(amountsOutRaw, mask128)
				amountOutY := new(big.Int).Rsh(amountsOutRaw, 128)

				// Look up binStep from pool info for cache enrichment (by Index, not slice position)
				var binStep uint16
				a.poolsMu.RLock()
				for pi := range a.pools {
					if a.pools[pi].Index == poolIndex {
						binStep = uint16(a.pools[pi].Fee)
						break
					}
				}
				a.poolsMu.RUnlock()

				a.eventCacheMu.Lock()
				existing, ok := a.eventCache[poolIndex]
				if !ok {
					existing = &CachedReserve{
						Data: OnchainReserveData{
							PoolIndex: poolIndex,
							Success:   true,
							BinStep:   binStep,
						},
					}
					a.eventCache[poolIndex] = existing
				}

				existing.Data.ActiveId = activeId
				if existing.Data.BinStep == 0 && binStep > 0 {
					existing.Data.BinStep = binStep
				}
				existing.Data.Success = true
				existing.BlockNumber = blockNum
				existing.UpdatedAt = time.Now()

				// Update reserves based on swap direction.
				// Initialize reserves from existing cache if available.
				resX := existing.Data.ReserveX
				resY := existing.Data.ReserveY
				if resX == nil {
					resX = new(big.Int)
				}
				if resY == nil {
					resY = new(big.Int)
				}

				// Apply swap deltas: inputs increase reserve, outputs decrease reserve.
				if amountInX.Sign() > 0 {
					resX = new(big.Int).Add(resX, amountInX)
				}
				if amountInY.Sign() > 0 {
					resY = new(big.Int).Add(resY, amountInY)
				}
				if amountOutX.Sign() > 0 {
					resX = new(big.Int).Sub(resX, amountOutX)
					if resX.Sign() < 0 {
						resX = new(big.Int) // floor at 0
					}
				}
				if amountOutY.Sign() > 0 {
					resY = new(big.Int).Sub(resY, amountOutY)
					if resY.Sign() < 0 {
						resY = new(big.Int) // floor at 0
					}
				}

				existing.Data.ReserveX = resX
				existing.Data.ReserveY = resY
				a.eventCacheMu.Unlock()

				// Update graph's LBBinData activeID for fast multi-bin simulation
				if g := a.graph.Load(); g != nil && activeId.Sign() > 0 {
					g.UpdateLBActiveID(poolIndex, uint32(activeId.Uint64()))
				}
			}
		}
	}
	parseMs := float64(time.Since(parseStart).Microseconds()) / 1000.0

	// 3. If no changed pools → skip (no DEX activity in this block)
	if len(changedPoolsSet) == 0 {
		return nil
	}

	changedPools := make([]uint64, 0, len(changedPoolsSet))
	for idx := range changedPoolsSet {
		changedPools = append(changedPools, idx)
	}

	// 3b. Push changed pool reserves to off-chain state manager (real-time)
	a.onReservesScannedMu.RLock()
	cb := a.onReservesScanned
	a.onReservesScannedMu.RUnlock()
	if cb != nil {
		// Build minimal reserves slice for changed pools only
		a.poolsMu.RLock()
		changedPoolsMap := make(map[uint64]*OnchainPoolInfo, len(changedPools))
		for i := range a.pools {
			if _, changed := changedPoolsSet[a.pools[i].Index]; changed {
				p := a.pools[i]
				changedPoolsMap[p.Index] = &p
			}
		}
		a.poolsMu.RUnlock()

		changedReserves := make([]OnchainReserveData, 0, len(changedPools))
		a.eventCacheMu.RLock()
		for _, idx := range changedPools {
			if cached, ok := a.eventCache[idx]; ok && cached.Data.Success {
				changedReserves = append(changedReserves, cached.Data)
			}
		}
		a.eventCacheMu.RUnlock()

		if len(changedReserves) > 0 {
			go cb(changedReserves, changedPoolsMap)
		}
	}

	// 4. Update persistent reserves from events (hot path — only changed pools)
	// Read eventCache first (no nested locks), then write to persistent
	eventUpdates := make(map[uint64]OnchainReserveData, len(changedPoolsSet))
	a.eventCacheMu.RLock()
	for idx := range changedPoolsSet {
		if cached, ok := a.eventCache[idx]; ok && cached.Data.Success {
			eventUpdates[idx] = cached.Data
		}
	}
	a.eventCacheMu.RUnlock()
	a.persistentReservesMu.Lock()
	for idx, data := range eventUpdates {
		a.persistentReserves[idx] = data
	}
	a.persistentReservesMu.Unlock()

	// 4b. Incremental reservesMap: reuse cached pointer map, update only changed pools.
	// First call builds full map from persistentReserves; subsequent calls patch incrementally.
	reserveBuildStart := time.Now()
	a.cachedReservesMapMu.Lock()
	if len(a.cachedReservesMap) == 0 {
		// First block after startup — build full map once
		a.persistentReservesMu.RLock()
		for idx := range a.persistentReserves {
			res := a.persistentReserves[idx]
			if res.Success {
				r := res // copy value, take pointer
				a.cachedReservesMap[idx] = &r
			}
		}
		a.persistentReservesMu.RUnlock()
	} else {
		// Incremental: only update changed pools + overlay from eventCache
		a.persistentReservesMu.RLock()
		for idx := range changedPoolsSet {
			if res, ok := a.persistentReserves[idx]; ok && res.Success {
				r := res
				a.cachedReservesMap[idx] = &r
			}
		}
		a.persistentReservesMu.RUnlock()
	}
	// Overlay fresh event cache data (only recent entries)
	a.eventCacheMu.RLock()
	for idx, cached := range a.eventCache {
		if cached.BlockNumber+300 >= blockNum && cached.Data.Success {
			data := cached.Data
			a.cachedReservesMap[idx] = &data
		}
	}
	a.eventCacheMu.RUnlock()
	// Deep-copy the map for read-only use by parallel workers.
	// We MUST NOT share the same map object because the NEXT block's eventDrivenScan
	// will Lock cachedReservesMapMu and WRITE to a.cachedReservesMap while our
	// parallel hop goroutines are still iterating. This caused repeated
	// "fatal error: concurrent map read and map write" crashes.
	reservesMap := make(map[uint64]*OnchainReserveData, len(a.cachedReservesMap))
	for k, v := range a.cachedReservesMap {
		reservesMap[k] = v
	}
	a.cachedReservesMapMu.Unlock()

	// Evict stale eventCache entries if beyond 150k to prevent memory bloat
	a.eventCacheMu.RLock()
	cacheLen := len(a.eventCache)
	a.eventCacheMu.RUnlock()
	const maxEventCacheSize = 150_000
	if cacheLen > maxEventCacheSize {
		a.eventCacheMu.Lock()
		evicted := 0
		for idx, cached := range a.eventCache {
			if cached.BlockNumber+300 < blockNum {
				delete(a.eventCache, idx)
				evicted++
			}
		}
		a.eventCacheMu.Unlock()
		if evicted > 0 {
			logger.Info("eventCache evicted stale entries",
				logger.Int("evicted", evicted),
				logger.Int("remaining", cacheLen-evicted),
			)
		}
	}

	// 5. Find opportunities across ALL routes (not just changed pools)
	reserveBuildMs := float64(time.Since(reserveBuildStart).Microseconds()) / 1000.0
	searchStart := time.Now()

	graph := a.graph.Load()
	if graph == nil {
		return nil
	}

	a.poolsMu.RLock()
	poolsMap := make(map[uint64]*OnchainPoolInfo, len(a.pools)/4) // Only active pools
	for i := range a.pools {
		if !a.pools[i].Active {
			continue
		}
		p := a.pools[i]
		poolsMap[p.Index] = &p
	}
	a.poolsMu.RUnlock()

	avaxPriceUSD := a.GetNativePriceUSD()
	if avaxPriceUSD.IsZero() {
		return nil
	}

	a.lastBaseFeeMu.RLock()
	baseFee := a.lastBaseFee
	a.lastBaseFeeMu.RUnlock()
	if baseFee == nil || baseFee.Sign() <= 0 {
		return nil
	}

	blacklist := a.getBlacklistSnapshot()
	skipRoutes := map[string]struct{}{}
	a.failedRoutesMu.Lock()
	for key, entry := range a.failedRoutes {
		ttl := getRouteCooldownFromConfig(&a.executor.config.Executor, entry.Reason, entry.Count)
		if blockNum-entry.Block < ttl {
			skipRoutes[key] = struct{}{}
		}
		// Don't delete entries when cooldown expires — let count accumulate
		// so session blacklist (5+ failures) actually triggers.
		// Only clean up very old entries (>50000 blocks ~28h) to prevent memory leaks.
		if blockNum-entry.Block > 50000 {
			delete(a.failedRoutes, key)
		}
	}
	a.failedRoutesMu.Unlock()

	// Session-blacklisted routes: permanently skipped until restart (5+ sim_reverts).
	a.sessionBlacklistRoutesMu.RLock()
	for key := range a.sessionBlacklistRoutes {
		skipRoutes[key] = struct{}{}
	}
	a.sessionBlacklistRoutesMu.RUnlock()

	// V3 dead directions: pre-filter routes with known-dead V3 pool directions.
	// Routes whose pool direction returned 0 from the quoter are skipped (TTL 500 blocks).
	v3Dead := a.getV3DeadDirsSnapshot()

	// Invalidate route cache for pools that changed in this block.
	// Returns set of dirty route indices that must be re-evaluated.
	dirtyRoutes := graph.InvalidateRouteCacheForPools(changedPools)

	// PERF: if no routes are affected by changed pools, skip expensive evaluation.
	// Changed pools exist but none participate in any precomputed route.
	if len(dirtyRoutes) == 0 {
		return nil
	}

	// Reset diagnostics once BEFORE parallel hop evaluation
	graph.ResetDiagnostics()

	// Serialize graph evaluation: eventDrivenScan and background scanAndExecute must not
	// run FindProfitableByHops concurrently because they share g.evalReserves/evalPools.
	a.graphEvalMu.Lock()
	defer a.graphEvalMu.Unlock()

	// Parallel hop evaluation: 2-hop, 3-hop, 4-hop run concurrently.
	// 2-hop results come first → fastest path to execution.
	twoEnd, threeEnd, total := graph.GetHopBounds()
	var (
		opps2, opps3, opps4 []*AvalancheOpportunity
		wgHops              sync.WaitGroup
	)
	if twoEnd > 0 {
		wgHops.Add(1)
		go func() {
			defer wgHops.Done()
			opps2 = graph.FindProfitableByHops(
				reservesMap, poolsMap, a.minProfitAfterGas, avaxPriceUSD,
				a.maxFlashAmountUSD, baseFee, blacklist, skipRoutes, v3Dead,
				0, twoEnd, dirtyRoutes,
			)
		}()
	}
	if threeEnd > twoEnd {
		wgHops.Add(1)
		go func() {
			defer wgHops.Done()
			opps3 = graph.FindProfitableByHops(
				reservesMap, poolsMap, a.minProfitAfterGas, avaxPriceUSD,
				a.maxFlashAmountUSD, baseFee, blacklist, skipRoutes, v3Dead,
				twoEnd, threeEnd, dirtyRoutes,
			)
		}()
	}
	if total > threeEnd {
		wgHops.Add(1)
		go func() {
			defer wgHops.Done()
			opps4 = graph.FindProfitableByHops(
				reservesMap, poolsMap, a.minProfitAfterGas, avaxPriceUSD,
				a.maxFlashAmountUSD, baseFee, blacklist, skipRoutes, v3Dead,
				threeEnd, total, dirtyRoutes,
			)
		}()
	}
	wgHops.Wait()

	// Snapshot diagnostics once AFTER all parallel hops complete
	graph.SnapshotDiagnostics()

	allOpps := make([]*AvalancheOpportunity, 0, len(opps2)+len(opps3)+len(opps4))
	allOpps = append(allOpps, opps2...)
	allOpps = append(allOpps, opps3...)
	allOpps = append(allOpps, opps4...)
	searchMs := float64(time.Since(searchStart).Microseconds()) / 1000.0

	routesChecked := total

	// Store cycle timing for monitor (event-driven scan)
	scanPhaseMs := int64(getLogsMs + parseMs)
	routePhaseMs := int64(searchMs)
	totalPhaseMs := time.Since(totalStart).Milliseconds()
	a.lastCycleTiming.Store(&MonitorCycleTiming{
		BlockToScanMs: 0, // event scan starts immediately
		ScanMs:        scanPhaseMs,
		RouteMs:       routePhaseMs,
		TotalMs:       totalPhaseMs,
	})
	a.lastScanDurationMs.Store(totalPhaseMs)

	if len(allOpps) == 0 {
		totalMs := float64(time.Since(totalStart).Microseconds()) / 1000.0
		// Log scan breakdown to diagnose slow scans
		if totalMs > 500 || blockNum%10 == 0 {
			logger.Info("[AVALANCHE] scan phase breakdown",
				logger.Uint64("block", blockNum),
				logger.Float64("getLogs_ms", getLogsMs),
				logger.Float64("parse_ms", parseMs),
				logger.Float64("reserveBuild_ms", reserveBuildMs),
				logger.Float64("search_ms", searchMs),
				logger.Float64("total_ms", totalMs),
				logger.Int("events", len(logs)),
				logger.Int("changed_pools", len(changedPools)),
				logger.Int("dirty_routes", len(dirtyRoutes)),
				logger.Int("reserves_map", len(reservesMap)),
				logger.Int("routes_checked", routesChecked),
			)
		}
		return nil
	}

	a.totalOpps.Add(uint64(len(allOpps)))

	// Bridge event-driven opps to offchain detector (same as full scan path)
	a.onOppsFoundMu.RLock()
	oppsCallback := a.onOppsFound
	a.onOppsFoundMu.RUnlock()
	if oppsCallback != nil {
		oppsCallback(allOpps, poolsMap, blockNum)
	}

	// Track unique routes for hourly stats
	a.hourlyRoutesMu.Lock()
	for _, opp := range allOpps {
		a.hourlyRoutes[opp.Route] = struct{}{}
	}
	a.hourlyRoutesMu.Unlock()

	// 6. Execute each profitable opportunity
	type validatedOpp struct {
		opp         *AvalancheOpportunity
		params      ArbParamsInput
		gasLimit    uint64
		flashSource uint8
		realProfit  *big.Int // actual profit from callExecuteSimulation (the source of truth)
	}

	execCtx, execCancel := context.WithTimeout(ctx, 3*time.Second) // 3s to fit callExecuteSimulation per worker
	defer execCancel()

	resultCh := make(chan *validatedOpp, len(allOpps))
	sem := make(chan struct{}, 50)
	// Seed persistent scanBlacklist with current blacklist entries
	for addr := range blacklist {
		a.scanBlacklistAdd(addr, blockNum, 50)
	}
	// Prune expired entries once per block
	a.scanBlacklistPrune(blockNum)

	var validationWg sync.WaitGroup
	for _, opp := range allOpps {
		validationWg.Add(1)
		go func(opp *AvalancheOpportunity) {
			defer validationWg.Done()

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-execCtx.Done():
				return
			}

			select {
			case <-execCtx.Done():
				return
			default:
			}

			routeTokens := a.getRouteTokens(opp)
			for _, tok := range routeTokens {
				if a.scanBlacklistCheck(tok, blockNum) {
					a.monitorEvents.Add(MonitorEvent{
						Time:     time.Now().UTC().Format(time.RFC3339Nano),
						Type:     "blacklisted",
						Chain:    "avalanche",
						Route:    opp.Route,
						Reason:   "scan_blacklist",
						BlockNum: blockNum,
						Hops:     len(opp.Steps),
						Pipeline: "block_scan",
					})
					emitEval(a.onchainEvalCh, OnchainEvalEvent{
						Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
						Route: opp.Route, Status: "phantom", BlockNum: blockNum,
						Reason: "scan_blacklist", GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
						Pipeline: "event_scan",
					})
					return
				}
			}

			a.writeDebug(DebugLogEntry{
				Block: blockNum, Event: "opportunity", Route: opp.Route,
				ProfitUSD: opp.ProfitUSD.StringFixed(6), FlashAmount: opp.FlashAmount.String(),
				FlashToken: opp.FlashToken.Hex(), Steps: stepsToString(opp.Steps),
				Tokens: a.routeTokensString(opp), Success: true,
			})

			// VALIDATE via callExecuteSimulation — the ONLY reliable check.
			// This does actual token transfers via eth_call, catching:
			// - Fee-on-transfer tokens (simulateRoute can't detect these)
			// - LB K-invariant violations
			// - Stale reserves
			// - Flash loan repayment failures
			routeKey := routeSignature(opp.Steps)

			// Determine flash source (Aave first)
			flashSource := a.determineFlashSource(execCtx, opp.FlashToken, opp.FlashAmount)

			params := ArbParamsInput{
				FlashToken:  opp.FlashToken,
				FlashAmount: opp.FlashAmount,
				Steps:       opp.Steps,
				MinProfit:   big.NewInt(0),
				Deadline:    big.NewInt(time.Now().Add(60 * time.Second).Unix()),
				FlashSource: flashSource,
			}

			simCtx, simCancel := context.WithTimeout(execCtx, 2*time.Second)
			simStart := time.Now()
			// Pin exec_sim to the SAME block as the reserves used by graph.
			// This prevents phantom opportunities from stale reserve data.
			simBlock := new(big.Int).SetUint64(blockNum)
			realProfit, simErr := a.callExecuteSimulation(simCtx, params, simBlock)
			simDuration := time.Since(simStart)
			simCancel()

			if simErr != nil {
				errStr := simErr.Error()
				a.writeDebug(DebugLogEntry{
					Block: blockNum, Event: "exec_sim_fail", Route: opp.Route,
					ProfitUSD: opp.ProfitUSD.StringFixed(6),
					Success:   false, Error: errStr, Duration: simDuration.String(),
				})
				a.markRouteFailedWithBlacklist(routeKey, blockNum, "sim_revert")
				a.totalReverts.Add(1)
				// Track pool-level exec failures so broken pools get deactivated.
				a.trackPoolExecFailure(opp, blockNum)
				a.monitorEvents.Add(MonitorEvent{
					Time:      time.Now().UTC().Format(time.RFC3339Nano),
					Type:      "exec_revert",
					Chain:     "avalanche",
					Route:     opp.Route,
					ProfitUSD: opp.ProfitUSD.StringFixed(2),
					Reason:    errStr[:min(len(errStr), 120)],
					BlockNum:  blockNum,
					Hops:      len(opp.Steps),
					Pipeline:  "event_scan",
				})
				emitEval(a.onchainEvalCh, OnchainEvalEvent{
					Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
					Route: opp.Route, Status: "sim_fail", BlockNum: blockNum,
					Reason:         errStr[:min(len(errStr), 120)],
					GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
					SimDurationMs:  simDuration.Milliseconds(),
					Pipeline:       "event_scan",
				})

				for _, tok := range routeTokens {
					a.scanBlacklistAdd(tok, blockNum, 50) // TTL=50 blocks (~1.6 min)
				}
				a.blacklistRouteTokens(opp, graph, blacklist, errStr)
				// Track gas failures for the permanent blacklist.
				// Without this, fee-on-transfer tokens (V2: zero input, Joe: K) never accumulate
				// enough failures to get permanently blacklisted via trackGasFailure threshold.
				if !strings.Contains(errStr, "context canceled") && !strings.Contains(errStr, "Post \"") {
					a.trackGasFailure(opp, errStr)
				}
				return
			}

			a.writeDebug(DebugLogEntry{
				Block: blockNum, Event: "exec_sim_ok", Route: opp.Route,
				ProfitUSD: opp.ProfitUSD.StringFixed(6),
				SimOutput: realProfit.String(), Success: true, Duration: simDuration.String(),
			})

			a.monitorEvents.Add(MonitorEvent{
				Time:      time.Now().UTC().Format(time.RFC3339Nano),
				Type:      "sim_pass",
				Chain:     "avalanche",
				Route:     opp.Route,
				ProfitUSD: opp.ProfitUSD.StringFixed(2),
				BlockNum:  blockNum,
				Hops:      len(opp.Steps),
				Pipeline:  "event_scan",
			})
			emitEval(a.onchainEvalCh, OnchainEvalEvent{
				Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
				Route: opp.Route, Status: "sim_pass", BlockNum: blockNum,
				GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
				SimDurationMs:  simDuration.Milliseconds(),
				Pipeline:       "event_scan",
			})

			// Fixed gas estimate based on hop count
			var gasLimit uint64
			a.gasCacheMu.RLock()
			if cached, ok := a.gasCache[routeKey]; ok && time.Since(cached.updatedAt) < gasLimitCacheTTL {
				gasLimit = cached.gasLimit
			}
			a.gasCacheMu.RUnlock()
			if gasLimit == 0 {
				gasLimit = gasLimitForHops(len(opp.Steps))
			}

			select {
			case resultCh <- &validatedOpp{opp: opp, params: params, gasLimit: gasLimit, flashSource: flashSource, realProfit: realProfit}:
			case <-execCtx.Done():
			}
		}(opp)
	}

	// Wait for all workers (within execCtx timeout), collect ALL candidates
	done := make(chan struct{})
	go func() {
		validationWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-execCtx.Done():
	}
	execCancel()
	close(resultCh)

	var candidates []*validatedOpp
	for v := range resultCh {
		candidates = append(candidates, v)
	}

	if len(candidates) == 0 {
		totalMs := float64(time.Since(totalStart).Microseconds()) / 1000.0
		a.writeDebug(DebugLogEntry{
			Block: blockNum, Event: "EVENT-SCAN", Success: true,
			Route: fmt.Sprintf("events=%d changed=%d routes=%d opps=%d (all_failed) getLogs=%.1fms search=%.1fms total=%.1fms", len(logs), len(changedPools), routesChecked, len(allOpps), getLogsMs, searchMs, totalMs),
		})
		return nil
	}

	// Sort by REAL on-chain profit (from callExecuteSimulation) — most reliable metric
	sort.Slice(candidates, func(i, j int) bool {
		pi, pj := candidates[i].realProfit, candidates[j].realProfit
		if pi == nil {
			return false
		}
		if pj == nil {
			return true
		}
		return pi.Cmp(pj) > 0
	})

	// Workers already validated via callExecuteSimulation — pick best directly
	winner := candidates[0]

	// 7. Fresh recheck via directGetReserves
	recheckStart := time.Now()
	freshReservesMap := make(map[uint64]*OnchainReserveData, len(winner.opp.Steps))
	var recheckErr error
	for _, step := range winner.opp.Steps {
		pidx := step.PoolIndex.Uint64()
		pool, pOk := poolsMap[pidx]
		if !pOk || pool == nil {
			recheckErr = fmt.Errorf("pool %d not in poolsMap", pidx)
			break
		}
		callCtx, callCancel := context.WithTimeout(ctx, 25*time.Millisecond)
		res, fetchErr := a.directGetReserves(callCtx, pool)
		callCancel()
		if fetchErr != nil {
			recheckErr = fmt.Errorf("pool %d getReserves: %w", pidx, fetchErr)
			break
		}
		freshReservesMap[pidx] = res
	}
	recheckMs := float64(time.Since(recheckStart).Microseconds()) / 1000.0

	if recheckErr != nil {
		logger.Warn("[EVENT-SCAN] fresh recheck failed, skipping",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
			logger.Err(recheckErr),
		)
		return nil
	}

	// Recalculate profit with fresh reserves
	currentAmount := new(big.Int).Set(winner.opp.FlashAmount)
	allPoolsOK := true
	for _, step := range winner.opp.Steps {
		pidx := step.PoolIndex.Uint64()
		freshRes := freshReservesMap[pidx]
		pool := poolsMap[pidx]
		if freshRes == nil || !freshRes.Success || pool == nil {
			allPoolsOK = false
			break
		}
		amountOut := graph.simulatePoolSwap(pool, freshRes, step.ZeroForOne, currentAmount)
		if amountOut == nil || amountOut.Sign() <= 0 {
			allPoolsOK = false
			break
		}
		currentAmount = amountOut
	}

	if !allPoolsOK {
		logger.Warn("[EVENT-SCAN] fresh recheck: bad reserves",
			logger.Uint64("block", blockNum), logger.String("route", winner.opp.Route),
		)
		return nil
	}

	// Deduct flash loan fee from profit.
	aaveFee := new(big.Int).Mul(winner.opp.FlashAmount, big.NewInt(5))
	aaveFee.Div(aaveFee, big.NewInt(10000))
	freshProfit := new(big.Int).Sub(currentAmount, winner.opp.FlashAmount)
	freshProfit.Sub(freshProfit, aaveFee)
	if freshProfit.Sign() <= 0 {
		logger.Warn("[EVENT-SCAN] fresh recheck: profit gone (after flash fee)",
			logger.Uint64("block", blockNum), logger.String("route", winner.opp.Route),
			logger.String("original_usd", winner.opp.ProfitUSD.StringFixed(4)),
		)
		return nil
	}

	originalProfit := winner.opp.ExpectedProfit
	profitDropPct := decimal.Zero
	if originalProfit != nil && originalProfit.Sign() > 0 {
		profitDropPct = decimal.NewFromInt(100).Sub(
			decimal.NewFromBigInt(freshProfit, 0).Div(decimal.NewFromBigInt(originalProfit, 0)).Mul(decimal.NewFromInt(100)),
		)
	}

	if profitDropPct.GreaterThan(decimal.NewFromInt(70)) {
		logger.Warn("[EVENT-SCAN] profit dropped >70%, aborting",
			logger.Uint64("block", blockNum), logger.String("route", winner.opp.Route),
			logger.String("drop_pct", profitDropPct.StringFixed(1)),
		)
		return nil
	}

	totalMs := float64(time.Since(totalStart).Microseconds()) / 1000.0

	a.writeDebug(DebugLogEntry{
		Block:   blockNum,
		Event:   "EVENT-SCAN",
		Success: true,
		Route: fmt.Sprintf("events=%d changed=%d routes=%d opps=%d EXEC getLogs=%.1fms search=%.1fms recheck=%.1fms total=%.1fms",
			len(logs), len(changedPools), routesChecked, len(allOpps), getLogsMs, searchMs, recheckMs, totalMs),
		ProfitUSD: winner.opp.ProfitUSD.StringFixed(6),
	})

	// 8. Execute! Fire-and-forget — send TX immediately, track receipt in background.
	if a.cbIsOpen() {
		logger.Warn("[EVENT-SCAN] circuit breaker OPEN — skipping execution",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
		)
		return nil
	}
	if a.isPendingTxActive(blockNum) {
		logger.Info("[EVENT-SCAN] skipping execution — pending TX active",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
		)
		return nil
	}

	logger.Info("[EVENT-SCAN] FIRE-AND-FORGET executing",
		logger.Uint64("block", blockNum),
		logger.String("route", winner.opp.Route),
		logger.String("profit_usd", winner.opp.ProfitUSD.StringFixed(4)),
		logger.String("total_ms", fmt.Sprintf("%.1f", totalMs)),
	)

	// Set MinProfit to 50% of confirmed sim profit.
	// If price moves against us between sim and TX, contract rejects below this floor.
	if winner.realProfit != nil && winner.realProfit.Sign() > 0 {
		winner.params.MinProfit = new(big.Int).Div(winner.realProfit, big.NewInt(2))
	}

	// Winner already passed callExecuteSimulation in the candidate selection loop above.
	txHash, sendErr := a.sendTxFireAndForget(ctx, winner.params, blockNum, winner.opp, winner.flashSource, graph)
	if sendErr != nil {
		logger.Error("[EVENT-SCAN] send failed",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
			logger.Err(sendErr),
		)
		return nil
	}

	logger.Info("[EVENT-SCAN] TX sent fire-and-forget",
		logger.String("tx_hash", txHash.Hex()),
		logger.Uint64("block", blockNum),
	)

	return nil
}

// runBlockSubscription creates a newHeads subscription and processes blocks.
// Uses event-driven scanning as primary path, falls back to full scanAndExecute
// every 50 blocks for reserve sync.
func (a *AvalancheOnchainExecutor) runBlockSubscription() error {
	pool := a.evmClient.GetPool()
	if pool == nil {
		return fmt.Errorf("EVM client pool is nil")
	}

	wsClient, err := pool.GetWebSocketClient()
	if err != nil {
		return fmt.Errorf("get websocket client: %w", err)
	}

	headerCh := make(chan *types.Header, 16)
	sub, err := wsClient.SubscribeNewHead(a.ctx, headerCh)
	if err != nil {
		return fmt.Errorf("subscribe new head: %w", err)
	}
	defer sub.Unsubscribe()

	// Warm up persistent reserves on startup — scan ALL active pools once
	if err := a.warmupPersistentReserves(a.ctx); err != nil {
		logger.Warn("[WARMUP] failed, will populate from first full scan", logger.Err(err))
	} else {
		// Warmup succeeded — rebuild graph so it sees all 65K pools from persistentReserves.
		// GetAllReservesSnapshot() now uses persistentReserves as the base layer.
		a.persistentReservesMu.RLock()
		pSize := len(a.persistentReserves)
		a.persistentReservesMu.RUnlock()
		if pSize > 0 {
			logger.Info("[WARMUP] triggering graph rebuild with persistent reserves", logger.Int("persistent_size", pSize))
			// Use RebuildGraph() instead of raw rebuildGraphAndReclassify()
			// so exec-failure deactivations are re-applied first.
			a.RebuildGraph()
		}
	}

	logger.Info("Avalanche newHeads subscription active (event-driven mode)")

	// Background RPC reserve refresh: periodically re-scan ALL pools via RPC
	// to correct any drift. Runs in a separate goroutine so it NEVER blocks
	// the block processing loop. Every block uses fast eventDrivenScan.
	const bgRefreshInterval uint64 = 100 // every ~200s (~3.3 min)
	go func() {
		for a.running.Load() {
			currentBlock := a.lastBlock.Load()
			if currentBlock > 0 && currentBlock%bgRefreshInterval == 0 {
				refreshCtx, refreshCancel := context.WithTimeout(context.Background(), 20*time.Second)
				if scanErr := a.scanAndExecute(refreshCtx, currentBlock); scanErr != nil {
					logger.Warn("Background reserve refresh failed",
						logger.Uint64("block", currentBlock),
						logger.Err(scanErr),
					)
				}
				refreshCancel()
			}
			time.Sleep(2 * time.Second)
		}
	}()

	// Stale subscription detector: Avalanche blocks arrive every ~2s.
	// If no block arrives for 30s, the WebSocket is dead — force reconnect.
	const staleTimeout = 30 * time.Second
	staleTimer := time.NewTimer(staleTimeout)
	defer staleTimer.Stop()

	for {
		select {
		case <-a.ctx.Done():
			return nil
		case err := <-sub.Err():
			if err != nil {
				return fmt.Errorf("subscription error: %w", err)
			}
			return fmt.Errorf("subscription closed unexpectedly")
		case <-staleTimer.C:
			return fmt.Errorf("stale subscription: no block received for %s, reconnecting", staleTimeout)
		case header := <-headerCh:
			if header == nil {
				continue
			}

			// Reset stale timer — we got a block, connection is alive
			if !staleTimer.Stop() {
				select {
				case <-staleTimer.C:
				default:
				}
			}
			staleTimer.Reset(staleTimeout)

			blockNum := header.Number.Uint64()
			if blockNum <= a.lastBlock.Load() {
				continue
			}

			// Log gas price from header but don't skip blocks — dynamic profit check
			// in recheck handles whether the trade is profitable at this gas level.
			if header.BaseFee != nil {
				logger.Debug("Avalanche block gas",
					logger.Uint64("block", blockNum),
					logger.String("base_fee", header.BaseFee.String()),
				)
			}

			// Store block baseFee for gas cost estimation in graph
			if header.BaseFee != nil {
				a.lastBaseFeeMu.Lock()
				a.lastBaseFee = new(big.Int).Set(header.BaseFee)
				a.lastBaseFeeMu.Unlock()
			}

			a.lastBlock.Store(blockNum)

			// Purge stale v3DeadDirs every 100 blocks (~200s) to prevent unbounded growth
			if blockNum%100 == 0 {
				a.purgeStaleV3DeadDirs()
			}

			scanStart := time.Now()

			// EVERY block: event-driven scan with FindAll on persistent reserves.
			// No RPC calls in hot path — pure in-memory math. RPC refresh runs in background.
			func() {
				scanCtx, scanCancel := context.WithTimeout(a.ctx, 10*time.Second)
				defer scanCancel()

				defer func() {
					if r := recover(); r != nil {
						logger.Error("panic in Avalanche block processing",
							logger.Uint64("block", blockNum),
							logger.Any("recover", r),
						)
					}
				}()

				if scanErr := a.eventDrivenScan(scanCtx, blockNum, header); scanErr != nil {
					logger.Debug("Avalanche event scan error",
						logger.Uint64("block", blockNum),
						logger.Err(scanErr),
					)
				}
			}()
			scanDuration := time.Since(scanStart)

			a.lastScanTime.Store(time.Now().UnixNano())
			a.totalScans.Add(1)

			metrics.Get().ScanLatency.WithLabelValues("avalanche").Observe(scanDuration.Seconds())

			if scanDuration > 500*time.Millisecond {
				logger.Warn("Avalanche block scan slow",
					logger.Uint64("block", blockNum),
					logger.String("scan_time", scanDuration.String()),
				)
			}
		}
	}
}

// executeValidatedOpp handles the actual transaction execution for a validated opportunity.
// Shared between scanAndExecute (full scan) and eventDrivenScan (fast path).
func (a *AvalancheOnchainExecutor) executeValidatedOpp(
	ctx context.Context,
	blockNum uint64,
	opp *AvalancheOpportunity,
	params ArbParamsInput,
	gasLimit uint64,
	flashSource uint8,
	graph *AvalancheGraph,
) {
	rk := routeSignature(opp.Steps)

	// Pre-flight: eth_call executeWithoutCheck with MinProfit=0.
	// This is FREE and prevents wasting gas on guaranteed-to-fail TXs.
	var preflightProfit *big.Int // capture sim profit for MinProfit on real TX
	{
		simParams := ArbParamsInput{
			FlashToken:  params.FlashToken,
			FlashAmount: params.FlashAmount,
			Steps:       params.Steps,
			MinProfit:   big.NewInt(0),
			Deadline:    big.NewInt(time.Now().Add(60 * time.Second).Unix()),
			FlashSource: params.FlashSource,
		}
		simCtx, simCancel := context.WithTimeout(ctx, 3*time.Second)
		onchainProfit, simErr := a.callExecuteSimulation(simCtx, simParams)
		simCancel()
		if simErr != nil {
			a.writeDebug(DebugLogEntry{
				Block: blockNum, Event: "preflight_fail", Route: opp.Route,
				Success: false, Error: simErr.Error(),
			})
			logger.Warn("[EXEC] eth_call preflight FAILED — skipping TX",
				logger.Uint64("block", blockNum),
				logger.String("route", opp.Route),
				logger.String("profit_usd", opp.ProfitUSD.StringFixed(4)),
				logger.String("flash_amount", params.FlashAmount.String()),
				logger.Uint64("flash_source", uint64(params.FlashSource)),
				logger.Int("steps", len(params.Steps)),
				logger.String("error", simErr.Error()),
			)
			a.markRouteFailedWithBlacklist(rk, blockNum, "sim_revert")
			a.totalReverts.Add(1)
			a.monitorEvents.Add(MonitorEvent{
				Time:      time.Now().UTC().Format(time.RFC3339Nano),
				Type:      "exec_revert",
				Chain:     "avalanche",
				Route:     opp.Route,
				ProfitUSD: opp.ProfitUSD.StringFixed(2),
				Reason:    simErr.Error()[:min(len(simErr.Error()), 120)],
				BlockNum:  blockNum,
				Hops:      len(opp.Steps),
				Pipeline:  "block_scan",
			})
			emitEval(a.onchainEvalCh, OnchainEvalEvent{
				Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
				Route: opp.Route, Status: "sim_fail", BlockNum: blockNum,
				Reason:         simErr.Error()[:min(len(simErr.Error()), 120)],
				GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
				Pipeline:       "block_scan",
			})
			blacklist := a.getBlacklistSnapshot()
			a.blacklistRouteTokens(opp, graph, blacklist, simErr.Error())
			a.trackPoolExecFailure(opp, blockNum)
			metrics.Get().ExecutionsFailed.WithLabelValues("avalanche", "preflight_revert").Inc()
			return
		}

		preflightProfit = onchainProfit // capture for MinProfit

		// Log offchain vs onchain profit comparison (always for LB routes, >10% diff otherwise)
		if opp.ExpectedProfit != nil && onchainProfit != nil && opp.ExpectedProfit.Sign() > 0 {
			offchainWei := opp.ExpectedProfit
			diff := new(big.Int).Sub(offchainWei, onchainProfit)
			// diffPct = (offchain - onchain) * 100 / offchain
			diffPct := new(big.Int).Div(
				new(big.Int).Mul(diff, big.NewInt(100)),
				offchainWei,
			).Int64()

			// Detect if any step uses an LB pool (PoolType=4)
			hasLB := false
			a.poolsMu.RLock()
			poolTypeByIdx := make(map[uint64]uint8, len(a.pools))
			for _, p := range a.pools {
				poolTypeByIdx[p.Index] = p.PoolType
			}
			a.poolsMu.RUnlock()
			for _, s := range opp.Steps {
				if s.PoolIndex != nil {
					if pt, ok := poolTypeByIdx[s.PoolIndex.Uint64()]; ok && pt == 4 {
						hasLB = true
						break
					}
				}
			}

			// Always log for LB routes, or if discrepancy > 10%
			if hasLB || diffPct > 10 || diffPct < -10 {
				routeType := "v2"
				if hasLB {
					routeType = "lb"
				}
				logger.Info("[EXEC] preflight profit comparison",
					logger.Uint64("block", blockNum),
					logger.String("route", opp.Route),
					logger.String("type", routeType),
					logger.String("offchain_profit_wei", offchainWei.String()),
					logger.String("onchain_profit_wei", onchainProfit.String()),
					logger.String("diff_wei", diff.String()),
					logger.Int64("diff_pct", diffPct),
					logger.String("flash_amount", params.FlashAmount.String()),
				)
			}

			// Major divergence alert: offchain overestimates by >50%
			if diffPct > 50 {
				logger.Warn("[PROFIT-DIVERGENCE] offchain overestimates by >50% — possible simulation bug",
					logger.Uint64("block", blockNum),
					logger.String("route", opp.Route),
					logger.String("offchain_profit_wei", offchainWei.String()),
					logger.String("onchain_profit_wei", onchainProfit.String()),
					logger.Int64("divergence_pct", diffPct),
					logger.String("flash_amount", params.FlashAmount.String()),
				)
			}
		}
	}

	prep := a.prefetchExecutionData(ctx)

	if rk != "" && gasLimit > 0 {
		a.gasCacheMu.Lock()
		a.gasCache[rk] = gasLimitCacheEntry{gasLimit: gasLimit, updatedAt: time.Now()}
		a.gasCacheMu.Unlock()
	}

	// Set MinProfit to 50% of preflight sim profit.
	if preflightProfit != nil && preflightProfit.Sign() > 0 {
		params.MinProfit = new(big.Int).Div(preflightProfit, big.NewInt(2))
	}

	execStart := time.Now()
	execCtx, execCancel := context.WithTimeout(ctx, 30*time.Second)
	txHash, profit, gasUsed, execErr := a.sendExecuteWithPrefetch(execCtx, params, prep)
	execCancel()
	execDuration := time.Since(execStart)
	_ = gasUsed // used by publishExecutionResult below

	if execErr != nil {
		// Resync local nonce on failure (TX may or may not have been sent)
		go a.resyncLocalNonce(ctx)

		a.writeDebug(DebugLogEntry{
			Block: blockNum, Event: "exec_fail", Route: opp.Route,
			FlashSource: flashSource, ProfitUSD: opp.ProfitUSD.StringFixed(6),
			Success: false, Error: execErr.Error(), Duration: execDuration.String(),
		})
		logger.Error("Avalanche execution failed",
			logger.Uint64("block", blockNum),
			logger.String("route", opp.Route),
			logger.Err(execErr),
		)
		metrics.Get().ExecutionsFailed.WithLabelValues("avalanche", "onchain_revert").Inc()
		a.recordCompetitionOutcome(false) // track loss
		blacklist := a.getBlacklistSnapshot()
		a.blacklistRouteTokens(opp, graph, blacklist, execErr.Error())
		a.trackGasFailure(opp, execErr.Error())
		a.trackPoolExecFailure(opp, blockNum)
		return
	}

	// SUCCESS — increment local nonce (TX was sent and confirmed)
	a.incrementLocalNonce()
	a.resetPoolExecFailure(opp)
	a.resetGasFailCount(opp)
	a.resetTokenFailures(opp)
	a.recordCompetitionOutcome(true) // track win
	a.writeDebug(DebugLogEntry{
		Block: blockNum, Event: "exec_ok", Route: opp.Route,
		FlashSource: flashSource, ProfitUSD: opp.ProfitUSD.StringFixed(6),
		TxHash: txHash.Hex(), ProfitWei: bigIntToString(profit),
		Success: true, Duration: execDuration.String(),
	})

	a.totalExecuted.Add(1)
	if profit != nil {
		a.totalProfitMu.Lock()
		a.totalProfit.Add(a.totalProfit, profit)
		a.totalProfitMu.Unlock()
	}

	logger.Info("Avalanche execution SUCCESS",
		logger.Uint64("block", blockNum),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("profit_wei", bigIntToString(profit)),
		logger.String("profit_usd", opp.ProfitUSD.String()),
		logger.String("route", opp.Route),
	)

	metrics.Get().ExecutionsSuccessful.WithLabelValues("avalanche").Inc()
	a.notifyBrainOfTrade(opp, txHash, profit, blockNum)
	a.publishExecutionResult(opp, txHash, profit, blockNum, flashSource)
}

//  FLASH LOAN LIQUIDITY DISCOVERY

// queryFlashLoanLiquidity queries Balancer Vault and Aave V3 for all available
// flash loan tokens and their max amounts. Updates the graph's flash loan info
// and base tokens list. Called at startup and periodically.
func (a *AvalancheOnchainExecutor) queryFlashLoanLiquidity(ctx context.Context) {
	g := a.graph.Load()
	if g == nil {
		return
	}

	// ERC20 balanceOf(address) selector
	balanceOfSel := common.Hex2Bytes("70a08231")

	// Aave V3 getReservesList() selector — returns address[]
	getReservesListSel := common.Hex2Bytes("d1946dbc")

	// Step 1: Query Aave V3 reserves list
	aaveTokens := make([]common.Address, 0)
	{
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		aaveAddr := a.aavePool
		result, err := a.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &aaveAddr,
			Data: getReservesListSel,
		})
		cancel()

		if err == nil && len(result) >= 64 {
			// ABI decode: offset(32) + length(32) + addresses(32 each)
			offset := new(big.Int).SetBytes(result[:32]).Uint64()
			if offset+32 <= uint64(len(result)) {
				count := new(big.Int).SetBytes(result[offset : offset+32]).Uint64()
				for i := uint64(0); i < count && offset+32+32*(i+1) <= uint64(len(result)); i++ {
					start := offset + 32 + 32*i
					addr := common.BytesToAddress(result[start+12 : start+32])
					aaveTokens = append(aaveTokens, addr)
				}
			}
		}
		if len(aaveTokens) > 0 {
			logger.Info("Aave V3 reserves discovered", logger.Int("count", len(aaveTokens)))
		}
	}

	// Step 2: For each Aave token, get aToken balance (= available flash loan liquidity)
	flashMap := make(map[common.Address]FlashLoanInfo)

	// Aave V3 getReserveData(address) — returns complex struct, first element aToken at offset
	// Simpler: we already know aToken addresses or just check balance via totalSupply
	// Actually easiest: call balanceOf(aToken) for the underlying token
	// But we need aToken addresses — we got them in the analysis.
	// Better approach: iterate and call balanceOf on each token at the Pool address
	// Aave V3 Pool doesn't hold tokens directly — aTokens do
	// Let's use a different approach: for each known token, check the max flash loan

	for _, token := range aaveTokens {
		// Check token balance at Aave Pool (Pool delegates to aToken internally)
		// For flash loans, the max is the total aToken supply - total debt
		// Simplest accurate check: try flashLoanSimple with a large amount and see if it reverts
		// But that's expensive. Instead, use the balanceOf approach we confirmed works.

		// Get aToken address from getReserveData
		// getReserveData selector = 0x35ea6a75
		getReserveDataSel := common.Hex2Bytes("35ea6a75")
		paddedToken := common.LeftPadBytes(token.Bytes(), 32)
		callData := append(getReserveDataSel, paddedToken...)

		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		result, err := a.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &a.aavePool,
			Data: callData,
		})
		cancel()

		if err != nil || len(result) < 320 {
			continue
		}

		// aToken address is at offset 256 (index 8 * 32 = 256) in the returned struct
		// Aave V3 ReserveData: (config, liquidityIndex, currentLiquidityRate,
		//   variableBorrowRate, stableBorrowRate, currentLiquidityRate,
		//   lastUpdateTimestamp, id, aTokenAddress, ...)
		// Actually the position varies. Let's extract first address-like field after position 256
		aTokenAddr := common.BytesToAddress(result[256+12 : 256+32])
		if aTokenAddr == (common.Address{}) {
			continue
		}

		// Get balance of underlying token at aToken contract
		balCallData := append(balanceOfSel, common.LeftPadBytes(aTokenAddr.Bytes(), 32)...)
		callCtx2, cancel2 := context.WithTimeout(ctx, 2*time.Second)
		balResult, err := a.evmClient.CallContract(callCtx2, ethereum.CallMsg{
			To:   &token,
			Data: balCallData,
		})
		cancel2()

		if err != nil || len(balResult) < 32 {
			continue
		}

		balance := new(big.Int).SetBytes(balResult[:32])
		if balance.Sign() > 0 {
			flashMap[token] = FlashLoanInfo{
				MaxAmount: balance,
				Source:    1, // Aave V3
				Fee:       5, // 5 bps = 0.05%
			}
		}
	}

	// Step 3: Check Balancer Vault balances for base tokens
	// Balancer flash loan is free (0%) — prefer over Aave when available
	coreTokens := []common.Address{
		avaxWAVAX, avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxWETHe,
		avaxWBTCe, avaxDAIe, avaxSAVAX, avaxBTCb, avaxJOE,
	}
	for _, token := range coreTokens {
		paddedVault := common.LeftPadBytes(a.balancerVault.Bytes(), 32)
		balCallData := append(balanceOfSel, paddedVault...)

		callCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		balResult, err := a.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &token,
			Data: balCallData,
		})
		cancel()

		if err != nil || len(balResult) < 32 {
			continue
		}

		balance := new(big.Int).SetBytes(balResult[:32])
		if balance.Sign() > 0 {
			// If Balancer has more than Aave for this token, use Balancer (0% fee)
			if existing, ok := flashMap[token]; ok {
				if balance.Cmp(existing.MaxAmount) >= 0 {
					flashMap[token] = FlashLoanInfo{
						MaxAmount: balance,
						Source:    0, // Balancer
						Fee:       0,
					}
				}
				// If Aave has more, keep Aave but store combined max
			} else {
				flashMap[token] = FlashLoanInfo{
					MaxAmount: balance,
					Source:    0,
					Fee:       0,
				}
			}
		}
	}

	// Step 4: Update graph with flash loan info
	baseTokenSet := make(map[common.Address]struct{})

	// Always include core base tokens
	for _, t := range []common.Address{avaxWAVAX, avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxWETHe} {
		baseTokenSet[t] = struct{}{}
	}

	// Add tokens with significant flash loan liquidity as base tokens
	for token, info := range flashMap {
		g.UpdateFlashLoanInfo(token, info)

		// Add as base token if flash loan available (any amount > 0)
		// The evaluateRoute already caps by provider liquidity
		baseTokenSet[token] = struct{}{}
	}

	newBaseTokens := make([]common.Address, 0, len(baseTokenSet))
	for t := range baseTokenSet {
		newBaseTokens = append(newBaseTokens, t)
	}
	g.SetBaseTokensFromFlashLoans(newBaseTokens)

	// CRITICAL: recompute routes with the expanded base tokens.
	// Without this, routes stay at 6 hardcoded base tokens, missing all
	// cycles through Aave/Balancer flash loan tokens (21 tokens total).
	g.RecomputeRoutes()

	logger.Info("Flash loan liquidity updated",
		logger.Int("aave_tokens", len(aaveTokens)),
		logger.Int("total_flash_tokens", len(flashMap)),
		logger.Int("base_tokens", len(newBaseTokens)),
	)
}

//  FLASH LOAN SOURCE DETECTION

func (a *AvalancheOnchainExecutor) determineFlashSource(ctx context.Context, flashToken common.Address, flashAmount *big.Int) uint8 {
	needed := new(big.Int).Mul(flashAmount, big.NewInt(110))
	needed.Div(needed, big.NewInt(100)) // 10% buffer

	erc20BalanceOf := "70a08231" // balanceOf(address) selector
	paddedVault := common.LeftPadBytes(a.balancerVault.Bytes(), 32)
	callData := append(common.Hex2Bytes(erc20BalanceOf), paddedVault...)

	callCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	result, err := a.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &flashToken,
		Data: callData,
	})
	cancel()

	if err == nil && len(result) >= 32 {
		vaultBalance := new(big.Int).SetBytes(result[:32])
		if vaultBalance.Cmp(needed) >= 0 {
			return 0 // Balancer — 0% fee
		}
	}

	// Step 2: Fallback to Aave V3 (0.05% fee) if Balancer doesn't have enough
	g := a.graph.Load()
	if g != nil {
		aaveMax := g.GetFlashLoanMax(flashToken)
		if aaveMax != nil && aaveMax.Cmp(needed) >= 0 {
			return 1 // Aave V3
		}
	}

	// Default to Balancer (0% fee preferred even if balance check failed)
	return 0
}

//  SCAN AND EXECUTE -- called each block

// scanAndExecute reads reserves from the contract, finds opportunities, and executes.
func (a *AvalancheOnchainExecutor) scanAndExecute(ctx context.Context, blockNum uint64) error {
	// Prevent overlapping scan cycles. If a previous scan is still running
	// (e.g., RPC took longer than the ~2s block interval), skip this block's scan.
	if !a.scanInProgress.CompareAndSwap(0, 1) {
		logger.Debug("Avalanche scan cycle skipped: previous scan still in progress",
			logger.Uint64("block", blockNum),
		)
		return nil
	}
	defer a.scanInProgress.Store(0)

	// Check baseFee availability before processing.
	// On the very first block after startup, baseFee hasn't been fetched yet (nil).
	// Gas cost = 0 with nil baseFee → false-profitable trades get executed.
	a.lastBaseFeeMu.RLock()
	baseFeeAvailable := a.lastBaseFee != nil && a.lastBaseFee.Sign() > 0
	a.lastBaseFeeMu.RUnlock()
	if !baseFeeAvailable {
		logger.Warn("Avalanche baseFee not yet available, skipping scan cycle",
			logger.Uint64("block", blockNum),
		)
		return nil
	}

	var bm benchmark.CycleMeasurement
	bm.Source = "dex_dex_avalanche"
	bm.BlockNumber = blockNum
	bm.BlockReceived = time.Now()
	defer func() {
		if bt := a.benchTracker.Load(); bt != nil {
			bt.Record(bm)
		}
	}()

	// FULL SCAN: scan ALL active non-honeypot pools every cycle.
	// Maximum speed — parallel RPC calls via errgroup.
	// PairMatcher is used only for analytics (cross-DEX pair tracking in DB).
	a.pairMatcherMu.RLock()
	pm := a.pairMatcher
	a.pairMatcherMu.RUnlock()

	// Scan ALL pools (not just Active) so routes referencing deactivated pools
	// still have reserves. Dead pools (zero reserves 3+ consecutive scans) are
	// skipped from RPC calls and re-checked every 15000 blocks (~8 hours).
	const deadPoolThreshold uint32 = 3         // consecutive zero-reserve scans to declare dead
	const deadPoolRecheckBlocks uint64 = 2000  // re-scan dead pools every ~1 hour
	const chronicallyDeadThreshold uint32 = 10 // 10+ consecutive zero → chronically dead
	const chronicallyDeadSkip uint64 = 10000   // chronically dead: skip for ~5.5 hours

	// Avoid nested lock (poolsMu -> deadPoolMu). Copy pool indices first,
	// then check dead pool cache separately. Prevents ABBA deadlock with line ~3339
	// where deadPoolMu is acquired before poolsMu.
	a.poolsMu.RLock()
	allPoolCount := len(a.pools)
	poolIndices := make([]uint64, 0, allPoolCount)
	for _, p := range a.pools {
		poolIndices = append(poolIndices, p.Index)
	}
	a.poolsMu.RUnlock()

	a.deadPoolMu.Lock()
	activeIndices := make([]uint64, 0, allPoolCount)
	deadSkipped := 0
	for _, idx := range poolIndices {
		if skipUntil, ok := a.deadPoolSkipUntil[idx]; ok && blockNum < skipUntil {
			deadSkipped++
			continue
		}
		activeIndices = append(activeIndices, idx)
	}
	a.deadPoolMu.Unlock()

	if len(activeIndices) == 0 {
		return fmt.Errorf("no pools registered for Avalanche block %d", blockNum)
	}

	// Periodic LB base factor refresh every 150 blocks (~5 minutes on Avalanche).
	// Frequent refresh keeps calcLBFeeBps accurate during volatile periods.
	if blockNum%150 == 0 {
		go func() {
			refreshCtx, refreshCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer refreshCancel()
			a.refreshLBBaseFactors(refreshCtx)
		}()
	}

	// Periodic V3/Algebra sqrtPriceX96 refresh every 50 blocks (~100s).
	// V3 prices only update via Swap events; if no swaps occur, the cached sqrtPriceX96
	// grows stale → phantom profits. Batch Multicall3 slot0+liquidity for all V3 pools
	// in active routes to keep prices current.
	if blockNum%50 == 0 {
		go func() {
			refreshCtx, refreshCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer refreshCancel()
			a.refreshV3PoolPrices(refreshCtx, blockNum)
		}()
	}

	// Periodic stats every 100 blocks (~3.3 min)
	if blockNum%100 == 0 {
		a.logPeriodicStats(blockNum, len(activeIndices))
		logger.Info("[SCAN-STATS] dead pool cache",
			logger.Uint64("block", blockNum),
			logger.Int("total_pools", allPoolCount),
			logger.Int("scanning", len(activeIndices)),
			logger.Int("dead_skipped", deadSkipped),
		)
		if pm != nil {
			logger.Info("[SCAN-STATS] pair matcher analytics",
				logger.Uint64("block", blockNum),
				logger.Int("hot_pools", pm.GetHotPoolCount()),
				logger.Int("cold_pools", pm.GetColdPoolCount()),
				logger.Int("cross_dex_pairs", pm.GetCrossDEXPairCount()),
				logger.Int("total_scanned", len(activeIndices)),
			)
		}
	}

	bm.ScanStart = time.Now()

	// Hybrid: event cache + stale scan
	a.eventCacheMu.RLock()
	cachedReserves := make(map[uint64]OnchainReserveData, len(a.eventCache))
	staleIndices := make([]uint64, 0, len(activeIndices))
	for _, idx := range activeIndices {
		cached, ok := a.eventCache[idx]
		if ok && cached.BlockNumber+2 >= blockNum {
			// Fresh: updated within last 2 blocks (~4s on Avalanche)
			cachedReserves[idx] = cached.Data
		} else {
			staleIndices = append(staleIndices, idx)
		}
	}
	a.eventCacheMu.RUnlock()

	var scannedReserves []OnchainReserveData
	if len(staleIndices) > 0 {
		// Batch RPC: all scanReserves calls packed into JSON-RPC batches.
		// 1 HTTP round-trip per ~50 sub-chunks (50K pools), vs N individual calls.
		var err error
		scannedReserves, err = a.batchCallScanReserves(ctx, staleIndices)
		if err != nil {
			logger.Warn("Avalanche batch scanReserves failed, using cache only",
				logger.Uint64("block", blockNum),
				logger.Int("stale_pools", len(staleIndices)),
				logger.Err(err),
			)
			// scannedReserves may be nil — that's OK, cachedReserves will cover
		}
	}

	// Add dead pool placeholders: pools skipped from RPC still need entries in
	// reservesMap so evaluateRouteSimulated can reject routes via rej_dead_reserves
	// instead of missing_pools. Dead pools get Success=true but zero reserves.
	a.deadPoolMu.Lock()
	deadPlaceholders := make([]OnchainReserveData, 0, deadSkipped)
	for idx, skipUntil := range a.deadPoolSkipUntil {
		if blockNum < skipUntil {
			deadPlaceholders = append(deadPlaceholders, OnchainReserveData{
				PoolIndex: idx,
				Success:   true,
				// All reserve fields left as nil/zero — evaluateRouteSimulated handles this
			})
		}
	}
	a.deadPoolMu.Unlock()

	allReserves := make([]OnchainReserveData, 0, len(cachedReserves)+len(scannedReserves)+len(deadPlaceholders))
	for _, idx := range activeIndices {
		if data, ok := cachedReserves[idx]; ok {
			allReserves = append(allReserves, data)
		}
	}
	allReserves = append(allReserves, scannedReserves...)
	allReserves = append(allReserves, deadPlaceholders...)

	// LB Fallback: contract scanReserves() doesn't support LB v2.1/v2.2
	// The deployed contract calls getReservesAndId() which doesn't exist on V2.1/V2.2 LB pairs.
	// Fallback: read LB reserves via Multicall3 using getReserves()+getActiveId()+getBinStep().
	lbFallbackStart := time.Now()
	var lbFailedIndices []uint64
	failedSet := make(map[uint64]struct{})
	for _, res := range allReserves {
		if !res.Success {
			failedSet[res.PoolIndex] = struct{}{}
		}
	}
	// Build temporary pool lookup for LB fallback
	a.poolsMu.RLock()
	lbPoolsMap := make(map[uint64]*OnchainPoolInfo)
	for i := range a.pools {
		p := a.pools[i]
		if _, failed := failedSet[p.Index]; failed && p.PoolType == 4 && p.Active {
			lbFailedIndices = append(lbFailedIndices, p.Index)
			pCopy := p
			lbPoolsMap[p.Index] = &pCopy
		}
	}
	a.poolsMu.RUnlock()

	if len(lbFailedIndices) > 0 {
		logger.Info("[LB-FALLBACK] starting LB reserve recovery via Multicall3",
			logger.Uint64("block", blockNum),
			logger.Int("lb_pools_to_fix", len(lbFailedIndices)),
			logger.Int("total_calls", len(lbFailedIndices)*3),
		)

		lbCtx, lbCancel := context.WithTimeout(ctx, 5*time.Second)
		defer lbCancel()

		// Batch LB reads via Multicall3 for speed (local node)
		lbFixed := a.batchDirectGetReservesLB(lbCtx, lbFailedIndices, lbPoolsMap)

		if len(lbFixed) > 0 {
			// Replace failed entries with direct reads
			for i := range allReserves {
				if fix, ok := lbFixed[allReserves[i].PoolIndex]; ok {
					allReserves[i] = fix
				}
			}
		}
		logger.Info("[LB-FALLBACK] completed",
			logger.Uint64("block", blockNum),
			logger.Int("lb_failed", len(lbFailedIndices)),
			logger.Int("lb_recovered", len(lbFixed)),
			logger.String("duration_ms", fmt.Sprintf("%.1f", float64(time.Since(lbFallbackStart).Microseconds())/1000.0)),
		)
	}

	bm.ScanEnd = time.Now()
	bm.ScanPools = len(allReserves)
	bm.CacheHits = len(cachedReserves)
	bm.RPCScanned = len(scannedReserves)

	// Evict stale event cache entries (older than 10 blocks on L1)
	if blockNum > 10 {
		a.eventCacheMu.Lock()
		threshold := blockNum - 10
		for idx, cached := range a.eventCache {
			if cached.BlockNumber < threshold {
				delete(a.eventCache, idx)
			}
		}

		// Hard cap: remove oldest block entries if cache exceeds max size
		const maxEventCacheSize = 8192
		if len(a.eventCache) > maxEventCacheSize {
			oldestBlock := uint64(math.MaxUint64)
			var oldestKeys []uint64
			for idx, entry := range a.eventCache {
				if entry.BlockNumber < oldestBlock {
					oldestBlock = entry.BlockNumber
					oldestKeys = oldestKeys[:0]
				}
				if entry.BlockNumber == oldestBlock {
					oldestKeys = append(oldestKeys, idx)
				}
			}
			for _, key := range oldestKeys {
				delete(a.eventCache, key)
			}
		}

		a.eventCacheMu.Unlock()
	}

	// Merge into persistent reserves (NEVER lose old data — even if RPC timed out)
	a.persistentReservesMu.Lock()
	for _, res := range allReserves {
		if res.Success {
			a.persistentReserves[res.PoolIndex] = res
		}
	}
	a.persistentReservesMu.Unlock()

	// Sync cached pointer map for event-driven scan
	a.cachedReservesMapMu.Lock()
	for _, res := range allReserves {
		if res.Success {
			r := res
			a.cachedReservesMap[res.PoolIndex] = &r
		}
	}
	a.cachedReservesMapMu.Unlock()

	// Also update a.reserves for backward compatibility
	a.reservesMu.Lock()
	a.reserves = allReserves
	a.reservesMu.Unlock()

	// Update dead pool cache: track consecutive ZERO-reserve scans only.
	// Only truly dead pools (zero/nil reserves) get skipped from scanning.
	// Low-liquidity pools (< $1000) are NOT dead — they have real reserves
	// that routes need for evaluation. They are scanned normally.
	// Copy pool types under poolsMu BEFORE acquiring deadPoolMu.
	// Lock order: poolsMu first, deadPoolMu second.
	a.poolsMu.RLock()
	poolTypeMap := make(map[uint64]uint8, len(a.pools))
	for _, p := range a.pools {
		poolTypeMap[p.Index] = p.PoolType
	}
	a.poolsMu.RUnlock()
	a.deadPoolMu.Lock()
	for _, res := range allReserves {
		isDead := false
		if !res.Success {
			isDead = true
		} else {
			pt := poolTypeMap[res.PoolIndex]
			switch pt {
			case 0, 2: // V2, Solidly
				isDead = res.Reserve0 == nil || res.Reserve0.Sign() <= 0 ||
					res.Reserve1 == nil || res.Reserve1.Sign() <= 0
			case 1, 3: // V3, Algebra
				isDead = res.Liquidity == nil || res.Liquidity.Sign() <= 0
			case 4: // LB
				xDead := res.ReserveX == nil || res.ReserveX.Sign() <= 0
				yDead := res.ReserveY == nil || res.ReserveY.Sign() <= 0
				isDead = xDead && yDead
			}
		}
		if isDead {
			a.deadPoolConsecutive[res.PoolIndex]++
			consec := a.deadPoolConsecutive[res.PoolIndex]
			if consec >= chronicallyDeadThreshold {
				// Chronically dead: 10+ consecutive zero scans → skip for ~55 hours
				a.deadPoolSkipUntil[res.PoolIndex] = blockNum + chronicallyDeadSkip
			} else if consec >= deadPoolThreshold {
				a.deadPoolSkipUntil[res.PoolIndex] = blockNum + deadPoolRecheckBlocks
			}
		} else {
			// Pool came alive — remove from dead cache
			delete(a.deadPoolConsecutive, res.PoolIndex)
			delete(a.deadPoolSkipUntil, res.PoolIndex)
		}
	}
	a.deadPoolMu.Unlock()

	graph := a.graph.Load()
	a.poolsMu.RLock()
	poolsMap := make(map[uint64]*OnchainPoolInfo, len(a.pools))
	for i := range a.pools {
		p := a.pools[i]
		poolsMap[p.Index] = &p
	}
	a.poolsMu.RUnlock()

	// Push reserves to off-chain state manager (non-blocking, async)
	a.onReservesScannedMu.RLock()
	cb := a.onReservesScanned
	a.onReservesScannedMu.RUnlock()
	if cb != nil {
		go cb(allReserves, poolsMap)
	}

	if graph == nil {
		return fmt.Errorf("avalanche graph not initialized for block %d", blockNum)
	}

	a.reservesMu.RLock()
	reservesMap := make(map[uint64]*OnchainReserveData, len(a.reserves))
	for i := range a.reserves {
		res := a.reserves[i]
		reservesMap[res.PoolIndex] = &res
	}
	a.reservesMu.RUnlock()

	bm.RouteStart = time.Now()

	avaxPriceUSD := a.GetNativePriceUSD()
	if avaxPriceUSD.IsZero() {
		logger.Warn("Avalanche: AVAX price unavailable from all sources, skipping scan cycle",
			logger.Uint64("block", blockNum),
		)
		return nil
	}

	// Read latest baseFee for accurate gas cost estimation
	a.lastBaseFeeMu.RLock()
	baseFee := a.lastBaseFee
	a.lastBaseFeeMu.RUnlock()

	// Pre-populate blacklist from persistent honeypot blacklist (1h TTL)
	blacklist := a.getBlacklistSnapshot()
	skipRoutes := map[string]struct{}{} // routes rejected by V3 quoter or gas_fail

	// Pre-populate skipRoutes from failed route cache (reason-based cooldown).
	a.failedRoutesMu.Lock()
	for key, entry := range a.failedRoutes {
		ttl := getRouteCooldownFromConfig(&a.executor.config.Executor, entry.Reason, entry.Count)
		if blockNum-entry.Block < ttl {
			skipRoutes[key] = struct{}{}
		}
		// Don't delete entries when cooldown expires — let count accumulate
		// so session blacklist (5+ failures) actually triggers.
		// Only clean up very old entries (>50000 blocks ~28h) to prevent memory leaks.
		if blockNum-entry.Block > 50000 {
			delete(a.failedRoutes, key)
		}
	}
	a.failedRoutesMu.Unlock()

	// Session-blacklisted routes: permanently skipped until restart (5+ sim_reverts).
	a.sessionBlacklistRoutesMu.RLock()
	for key := range a.sessionBlacklistRoutes {
		skipRoutes[key] = struct{}{}
	}
	a.sessionBlacklistRoutesMu.RUnlock()

	// V3 dead directions: pre-filter routes with known-dead V3 pool directions.
	// Graph skips routes where the quoter returned 0 (TTL 500 blocks).
	v3Dead := a.getV3DeadDirsSnapshot()

	// MIN LIQUIDITY FILTER: skip pools with < $1000 in either reserve.
	// Cached set, recomputed every 50 blocks (~100s) to avoid 100ms+ overhead.
	// Between updates, uses O(1) map lookup per pool.
	const lowLiqRefreshBlocks = 50
	liqFilterStart := time.Now()
	lastLiqUpdate := a.lowLiqLastUpdate.Load()
	if lastLiqUpdate == 0 || blockNum-lastLiqUpdate >= lowLiqRefreshBlocks {
		// Recompute low-liquidity pool set
		minLiqUSD := decimal.NewFromInt(1000)
		newLowLiq := make(map[uint64]struct{})
		for poolIdx, res := range reservesMap {
			pool, ok := poolsMap[poolIdx]
			if !ok || !res.Success {
				continue
			}
			var reserve0USD, reserve1USD decimal.Decimal
			switch pool.PoolType {
			case 0, 2: // V2, Solidly
				if res.Reserve0 == nil || res.Reserve1 == nil {
					newLowLiq[poolIdx] = struct{}{}
					continue
				}
				scale0 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals0)), nil)
				scale1 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals1)), nil)
				price0 := graph.getTokenPriceUSDEnhanced(pool.Token0, avaxPriceUSD)
				price1 := graph.getTokenPriceUSDEnhanced(pool.Token1, avaxPriceUSD)
				if price0.IsPositive() {
					reserve0USD = decimal.NewFromBigInt(res.Reserve0, 0).Div(decimal.NewFromBigInt(scale0, 0)).Mul(price0)
				}
				if price1.IsPositive() {
					reserve1USD = decimal.NewFromBigInt(res.Reserve1, 0).Div(decimal.NewFromBigInt(scale1, 0)).Mul(price1)
				}
			case 4: // LiquidityBook — use total bin liquidity if available
				scale0 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals0)), nil)
				scale1 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals1)), nil)
				price0 := graph.getTokenPriceUSDEnhanced(pool.Token0, avaxPriceUSD)
				price1 := graph.getTokenPriceUSDEnhanced(pool.Token1, avaxPriceUSD)
				// Prefer total bin cache liquidity over single-bin reserves
				binData := graph.getLBBinData(poolIdx)
				if binData != nil && binData.TotalResX != nil && binData.TotalResY != nil {
					if price0.IsPositive() {
						reserve0USD = decimal.NewFromBigInt(binData.TotalResX, 0).Div(decimal.NewFromBigInt(scale0, 0)).Mul(price0)
					}
					if price1.IsPositive() {
						reserve1USD = decimal.NewFromBigInt(binData.TotalResY, 0).Div(decimal.NewFromBigInt(scale1, 0)).Mul(price1)
					}
				} else if res.ReserveX != nil && res.ReserveY != nil {
					if price0.IsPositive() {
						reserve0USD = decimal.NewFromBigInt(res.ReserveX, 0).Div(decimal.NewFromBigInt(scale0, 0)).Mul(price0)
					}
					if price1.IsPositive() {
						reserve1USD = decimal.NewFromBigInt(res.ReserveY, 0).Div(decimal.NewFromBigInt(scale1, 0)).Mul(price1)
					}
				} else {
					newLowLiq[poolIdx] = struct{}{}
					continue
				}
			case 1, 3: // V3, Algebra — concentrated liquidity
				if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 ||
					res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
					newLowLiq[poolIdx] = struct{}{}
					continue
				}
				// Estimate virtual reserves from sqrtPriceX96 and liquidity
				q96 := new(big.Int).Lsh(big.NewInt(1), 96)
				// r0 = L * Q96 / sqrtP, r1 = L * sqrtP / Q96
				vr0 := new(big.Int).Mul(res.Liquidity, q96)
				vr0.Div(vr0, res.SqrtPriceX96)
				vr1 := new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
				vr1.Div(vr1, q96)
				scale0 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals0)), nil)
				scale1 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals1)), nil)
				price0 := graph.getTokenPriceUSDEnhanced(pool.Token0, avaxPriceUSD)
				price1 := graph.getTokenPriceUSDEnhanced(pool.Token1, avaxPriceUSD)
				if price0.IsPositive() {
					reserve0USD = decimal.NewFromBigInt(vr0, 0).Div(decimal.NewFromBigInt(scale0, 0)).Mul(price0)
				}
				if price1.IsPositive() {
					reserve1USD = decimal.NewFromBigInt(vr1, 0).Div(decimal.NewFromBigInt(scale1, 0)).Mul(price1)
				}
			default:
				continue
			}
			if (reserve0USD.IsPositive() && reserve0USD.LessThan(minLiqUSD)) ||
				(reserve1USD.IsPositive() && reserve1USD.LessThan(minLiqUSD)) {
				newLowLiq[poolIdx] = struct{}{}
			}
		}
		a.lowLiqPoolsMu.Lock()
		a.lowLiqPools = newLowLiq
		a.lowLiqPoolsMu.Unlock()
		a.lowLiqLastUpdate.Store(blockNum)
		liqFilterMs := float64(time.Since(liqFilterStart).Microseconds()) / 1000.0
		logger.Info("[BLOCK-SCAN] liquidity filter recomputed",
			logger.Uint64("block", blockNum),
			logger.Int("low_liq_pools", len(newLowLiq)),
			logger.Int("total_pools", len(reservesMap)),
			logger.String("elapsed_ms", fmt.Sprintf("%.2f", liqFilterMs)),
		)
		// Graph rebuild after the liquidity filter is disabled: TVL-based skipping drops too many routes.
	}

	// Low-liq pools are NOT deleted from reservesMap (that would break multi-hop routes).
	// Instead, they are used by SetSkipPools during graph rebuild to exclude from
	// route precomputation entirely. Routes never pass through dust pools.
	a.lowLiqPoolsMu.RLock()
	liqFilteredOut := len(a.lowLiqPools)
	a.lowLiqPoolsMu.RUnlock()
	liqApplyMs := float64(time.Since(liqFilterStart).Microseconds()) / 1000.0
	if blockNum%50 == 0 {
		logger.Info("[BLOCK-SCAN] liquidity filter (diagnostic only, no deletion)",
			logger.Uint64("block", blockNum),
			logger.Int("low_liq_pools", liqFilteredOut),
			logger.Int("total_pools", len(reservesMap)),
			logger.String("elapsed_ms", fmt.Sprintf("%.2f", liqApplyMs)),
		)
	}

	// PARALLEL EXECUTION: try ALL profitable routes simultaneously
	// First one to pass gas limit check wins and gets executed.

	// Serialize with eventDrivenScan to prevent concurrent evalReserves/evalPools access.
	a.graphEvalMu.Lock()
	allOpps := graph.FindAllProfitableOpportunities(
		reservesMap, poolsMap, a.minProfitAfterGas, avaxPriceUSD,
		a.maxFlashAmountUSD, baseFee, blacklist, skipRoutes, v3Dead,
		nil, // dirtyRoutes=nil → full re-evaluation, no cache
	)
	a.graphEvalMu.Unlock()

	bm.RouteEnd = time.Now()
	bm.RoutesChecked = graph.GetRouteCount()
	bm.ProfitableFound = len(allOpps)

	// Store cycle timing for monitor
	a.lastCycleTiming.Store(&MonitorCycleTiming{
		BlockToScanMs: bm.ScanStart.Sub(bm.BlockReceived).Milliseconds(),
		ScanMs:        bm.ScanEnd.Sub(bm.ScanStart).Milliseconds(),
		RouteMs:       bm.RouteEnd.Sub(bm.RouteStart).Milliseconds(),
		TotalMs:       bm.RouteEnd.Sub(bm.BlockReceived).Milliseconds(),
	})
	a.lastScanDurationMs.Store(bm.RouteEnd.Sub(bm.BlockReceived).Milliseconds())

	// PER-CYCLE DIAGNOSTICS: detailed logging on full scans (every 50 blocks).
	// Shows pool counts by DEX type, unique tokens, reserves quality, timing.
	if blockNum%50 == 0 {
		var v2Pools, lbPools, solidlyPools, v3Pools, otherPools int
		uniqueTokens := make(map[common.Address]struct{})
		reserveOK, reserveFail := 0, 0
		for _, p := range poolsMap {
			if !p.Active {
				continue
			}
			switch p.PoolType {
			case 0:
				v2Pools++
			case 4:
				lbPools++
			case 2:
				solidlyPools++
			case 1, 3:
				v3Pools++
			default:
				otherPools++
			}
			uniqueTokens[p.Token0] = struct{}{}
			uniqueTokens[p.Token1] = struct{}{}
		}
		for _, res := range reservesMap {
			if res.Success {
				reserveOK++
			} else {
				reserveFail++
			}
		}

		scanMs := float64(bm.ScanEnd.Sub(bm.ScanStart).Microseconds()) / 1000.0
		routeMs := float64(bm.RouteEnd.Sub(bm.RouteStart).Microseconds()) / 1000.0
		totalMs := float64(time.Since(bm.BlockReceived).Microseconds()) / 1000.0

		logger.Info("[SCAN-CYCLE] full scan diagnostics",
			logger.Uint64("block", blockNum),
			logger.Int("v2_pools", v2Pools),
			logger.Int("lb_pools", lbPools),
			logger.Int("solidly_pools", solidlyPools),
			logger.Int("v3_pools", v3Pools),
			logger.Int("unique_tokens", len(uniqueTokens)),
			logger.Int("reserves_ok", reserveOK),
			logger.Int("reserves_fail", reserveFail),
			logger.Int("cache_hits", bm.CacheHits),
			logger.Int("rpc_scanned", bm.RPCScanned),
			logger.Int("low_liq_filtered", liqFilteredOut),
			logger.Int("routes_total", graph.GetRouteCount()),
			logger.Int("skip_routes", len(skipRoutes)),
			logger.Int("blacklisted", len(blacklist)),
			logger.Int("opportunities", len(allOpps)),
			logger.String("scan_ms", fmt.Sprintf("%.1f", scanMs)),
			logger.String("route_ms", fmt.Sprintf("%.1f", routeMs)),
			logger.String("total_ms", fmt.Sprintf("%.1f", totalMs)),
		)
	}

	if len(allOpps) == 0 {
		// Log "no opportunities" once per 50 blocks to confirm scanner is alive
		if blockNum%50 == 0 {
			a.writeDebug(DebugLogEntry{
				Block:   blockNum,
				Event:   "no_opps",
				Success: true,
				Route:   fmt.Sprintf("scanned %d routes, blacklist=%d (perm=%d), skipRoutes=%d", graph.GetRouteCount(), len(blacklist), a.getPermanentBlacklistCount(), len(skipRoutes)),
			})
		}
		return nil
	}

	a.writeDebug(DebugLogEntry{
		Block:   blockNum,
		Event:   "parallel_scan",
		Success: true,
		Route:   fmt.Sprintf("found %d profitable opportunities", len(allOpps)),
	})

	a.totalOpps.Add(uint64(len(allOpps)))

	// Monitor event: opportunities found (best route details)
	a.monitorEvents.Add(MonitorEvent{
		Time:      time.Now().UTC().Format(time.RFC3339Nano),
		Type:      "opp_found",
		Chain:     "avalanche",
		Route:     allOpps[0].Route,
		ProfitUSD: allOpps[0].ProfitUSD.StringFixed(2),
		BlockNum:  blockNum,
		OppCount:  len(allOpps),
		Hops:      len(allOpps[0].Steps),
		Pipeline:  "block_scan",
	})

	// Bridge onchain-found opportunities to offchain detector pipeline.
	// This makes both systems see identical opportunities — unified architecture.
	a.onOppsFoundMu.RLock()
	oppsCallback := a.onOppsFound
	a.onOppsFoundMu.RUnlock()
	if oppsCallback != nil {
		oppsCallback(allOpps, poolsMap, blockNum)
	} else if len(allOpps) > 0 && blockNum%100 == 0 {
		logger.Warn("[BRIDGE] onOppsFound callback not set, cannot bridge to detector",
			logger.Uint64("block", blockNum),
			logger.Int("opps", len(allOpps)),
		)
	}

	// Track unique routes for hourly stats
	a.hourlyRoutesMu.Lock()
	for _, opp := range allOpps {
		a.hourlyRoutes[opp.Route] = struct{}{}
	}
	a.hourlyRoutesMu.Unlock()

	// Validated opportunity ready for execution
	type validatedOpp struct {
		opp         *AvalancheOpportunity
		params      ArbParamsInput
		gasLimit    uint64
		flashSource uint8
		realProfit  *big.Int // actual profit from callExecuteSimulation
	}

	parallelCtx, parallelCancel := context.WithTimeout(ctx, 5*time.Second)
	defer parallelCancel()

	resultCh := make(chan *validatedOpp, len(allOpps)) // collect ALL validated opps
	sem := make(chan struct{}, 50)                     // max 50 concurrent estimateGas

	// Seed persistent scanBlacklist with current blacklist entries
	for addr := range blacklist {
		a.scanBlacklistAdd(addr, blockNum, 50)
	}
	a.scanBlacklistPrune(blockNum)

	var validationWg sync.WaitGroup
	for _, opp := range allOpps {
		validationWg.Add(1)
		go func(opp *AvalancheOpportunity) {
			defer validationWg.Done()

			// Acquire semaphore (or bail if cancelled)
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-parallelCtx.Done():
				return
			}

			// Check if already cancelled (another route won)
			select {
			case <-parallelCtx.Done():
				return
			default:
			}

			// Check persistent cross-block scan blacklist
			routeTokens := a.getRouteTokens(opp)
			for _, tok := range routeTokens {
				if a.scanBlacklistCheck(tok, blockNum) {
					a.monitorEvents.Add(MonitorEvent{
						Time:     time.Now().UTC().Format(time.RFC3339Nano),
						Type:     "blacklisted",
						Chain:    "avalanche",
						Route:    opp.Route,
						Reason:   "scan_blacklist",
						BlockNum: blockNum,
						Hops:     len(opp.Steps),
						Pipeline: "block_scan",
					})
					emitEval(a.onchainEvalCh, OnchainEvalEvent{
						Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
						Route: opp.Route, Status: "phantom", BlockNum: blockNum,
						Reason: "scan_blacklist", GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
						Pipeline: "block_scan",
					})
					return
				}
			}

			routeKey := routeSignature(opp.Steps)

			// a) Debug log opportunity
			a.writeDebug(DebugLogEntry{
				Block:       blockNum,
				Event:       "opportunity",
				Route:       opp.Route,
				ProfitUSD:   opp.ProfitUSD.StringFixed(6),
				FlashAmount: opp.FlashAmount.String(),
				FlashToken:  opp.FlashToken.Hex(),
				Steps:       stepsToString(opp.Steps),
				Tokens:      a.routeTokensString(opp),
				Success:     true,
			})

			// b) VALIDATE via callExecuteSimulation — the ONLY reliable check.
			// Replaces simulateRoute + estimateGas with a single callExecuteSimulation.
			// This catches fee-on-transfer tokens, LB K-invariant issues, stale reserves.
			flashSource := a.determineFlashSource(parallelCtx, opp.FlashToken, opp.FlashAmount)

			params := ArbParamsInput{
				FlashToken:  opp.FlashToken,
				FlashAmount: opp.FlashAmount,
				Steps:       opp.Steps,
				MinProfit:   big.NewInt(0),
				Deadline:    big.NewInt(time.Now().Add(60 * time.Second).Unix()),
				FlashSource: flashSource,
			}

			simCtx, simCancel := context.WithTimeout(parallelCtx, 2*time.Second)
			simStart := time.Now()
			// Pin exec_sim to the same block as reserve data
			simBlock := new(big.Int).SetUint64(blockNum)
			realProfit, simErr := a.callExecuteSimulation(simCtx, params, simBlock)
			simDuration := time.Since(simStart)
			simCancel()

			if simErr != nil {
				a.writeDebug(DebugLogEntry{
					Block: blockNum, Event: "exec_sim_fail", Route: opp.Route,
					FlashSource: flashSource, ProfitUSD: opp.ProfitUSD.StringFixed(6),
					Success: false, Error: simErr.Error(), Duration: simDuration.String(),
				})
				errStr := simErr.Error()
				a.markRouteFailedWithBlacklist(routeKey, blockNum, "sim_revert")
				a.totalReverts.Add(1)
				// Track pool-level exec failures so broken pools get deactivated.
				a.trackPoolExecFailure(opp, blockNum)
				a.monitorEvents.Add(MonitorEvent{
					Time:      time.Now().UTC().Format(time.RFC3339Nano),
					Type:      "exec_revert",
					Chain:     "avalanche",
					Route:     opp.Route,
					ProfitUSD: opp.ProfitUSD.StringFixed(2),
					Reason:    simErr.Error()[:min(len(simErr.Error()), 120)],
					BlockNum:  blockNum,
					Hops:      len(opp.Steps),
					Pipeline:  "block_scan",
				})
				emitEval(a.onchainEvalCh, OnchainEvalEvent{
					Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
					Route: opp.Route, Status: "sim_fail", BlockNum: blockNum,
					Reason:         errStr[:min(len(errStr), 120)],
					GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
					SimDurationMs:  simDuration.Milliseconds(),
					Pipeline:       "block_scan",
				})

				for _, tok := range routeTokens {
					a.scanBlacklistAdd(tok, blockNum, 50)
				}
				a.blacklistRouteTokens(opp, graph, blacklist, errStr)
				if !strings.Contains(errStr, "context canceled") && !strings.Contains(errStr, "Post \"") {
					a.trackGasFailure(opp, errStr)
				}
				return
			}

			// VALIDATED! Reset failure counters — this route is legit
			a.writeDebug(DebugLogEntry{
				Block: blockNum, Event: "exec_sim_ok", Route: opp.Route,
				FlashSource: flashSource, ProfitUSD: opp.ProfitUSD.StringFixed(6),
				SimOutput: realProfit.String(), Success: true, Duration: simDuration.String(),
			})

			a.monitorEvents.Add(MonitorEvent{
				Time:        time.Now().UTC().Format(time.RFC3339Nano),
				Type:        "sim_pass",
				Chain:       "avalanche",
				Route:       opp.Route,
				ProfitUSD:   opp.ProfitUSD.StringFixed(2),
				BlockNum:    blockNum,
				Hops:        len(opp.Steps),
				Pipeline:    "block_scan",
				FlashSource: fmt.Sprintf("%d", flashSource),
			})
			emitEval(a.onchainEvalCh, OnchainEvalEvent{
				Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
				Route: opp.Route, Status: "sim_pass", BlockNum: blockNum,
				GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
				SimDurationMs:  simDuration.Milliseconds(),
				Pipeline:       "block_scan",
			})
			a.resetGasFailCount(opp)
			a.resetTokenFailures(opp)

			// Use fixed gas estimate (callExecuteSimulation already proved it works)
			gasLimit := gasLimitForHops(len(opp.Steps))

			select {
			case resultCh <- &validatedOpp{opp: opp, params: params, gasLimit: gasLimit, flashSource: flashSource, realProfit: realProfit}:
			case <-parallelCtx.Done():
			}
		}(opp)
	}

	// Wait for ALL workers to complete, then collect results
	validationWg.Wait()
	close(resultCh)
	parallelCancel()

	var candidates []*validatedOpp
	for v := range resultCh {
		candidates = append(candidates, v)
	}

	if len(candidates) == 0 {
		return nil
	}

	// Sort by REAL on-chain profit (from callExecuteSimulation) — most reliable metric
	sort.Slice(candidates, func(i, j int) bool {
		pi, pj := candidates[i].realProfit, candidates[j].realProfit
		if pi == nil {
			return false
		}
		if pj == nil {
			return true
		}
		return pi.Cmp(pj) > 0
	})

	// Workers already validated via callExecuteSimulation — pick best directly
	winner := candidates[0]

	// Early exit: don't waste RPC calls on fresh recheck if we can't execute
	if a.cbIsOpen() {
		logger.Warn("[BLOCK-SCAN] circuit breaker OPEN — skipping execution",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
		)
		return nil
	}
	if a.isPendingTxActive(blockNum) {
		logger.Debug("[BLOCK-SCAN] winner found but pending TX active, skipping recheck+exec",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
		)
		return nil
	}

	// FRESH RESERVES RECHECK — direct getReserves/slot0 eth_call to
	// each pool individually (bypasses contract scanReserves cache).
	// Uses "pending" block tag for mempool-inclusive state. Target: 1-5ms.
	recheckStart := time.Now()

	freshReservesMap := make(map[uint64]*OnchainReserveData, len(winner.opp.Steps))
	var recheckErr error
	for _, step := range winner.opp.Steps {
		pidx := step.PoolIndex.Uint64()
		pool, ok := poolsMap[pidx]
		if !ok || pool == nil {
			recheckErr = fmt.Errorf("pool %d not in poolsMap", pidx)
			break
		}
		callCtx, callCancel := context.WithTimeout(ctx, 25*time.Millisecond)
		res, err := a.directGetReserves(callCtx, pool)
		callCancel()
		if err != nil {
			recheckErr = fmt.Errorf("pool %d getReserves: %w", pidx, err)
			break
		}
		freshReservesMap[pidx] = res
	}
	recheckFetchMs := float64(time.Since(recheckStart).Microseconds()) / 1000.0

	if recheckErr != nil {
		logger.Warn("[BLOCK-SCAN] fresh reserves fetch failed, proceeding with stale",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
			logger.Err(recheckErr),
			logger.String("fetch_ms", fmt.Sprintf("%.2f", recheckFetchMs)),
		)
	} else {
		// Recalculate profit using graph's simulatePoolSwap
		simStart := time.Now()
		currentAmount := new(big.Int).Set(winner.opp.FlashAmount)
		allPoolsOK := true
		var fakePoolIdx uint64
		var fakePoolAddr common.Address

		for _, step := range winner.opp.Steps {
			pidx := step.PoolIndex.Uint64()
			freshRes := freshReservesMap[pidx]
			pool := poolsMap[pidx]
			if freshRes == nil || !freshRes.Success || pool == nil {
				allPoolsOK = false
				fakePoolIdx = pidx
				if pool != nil {
					fakePoolAddr = pool.Pool
				}
				break
			}

			amountOut := graph.simulatePoolSwap(pool, freshRes, step.ZeroForOne, currentAmount)
			if amountOut == nil || amountOut.Sign() <= 0 {
				allPoolsOK = false
				fakePoolIdx = pidx
				fakePoolAddr = pool.Pool
				break
			}
			currentAmount = amountOut
		}

		recheckSimMs := float64(time.Since(simStart).Microseconds()) / 1000.0
		recheckTotalMs := float64(time.Since(recheckStart).Microseconds()) / 1000.0

		if !allPoolsOK {
			logger.Warn("[BLOCK-SCAN] fresh recheck: pool returned bad reserves, deactivating",
				logger.Uint64("block", blockNum),
				logger.String("route", winner.opp.Route),
				logger.Uint64("fake_pool_idx", fakePoolIdx),
				logger.String("fake_pool_addr", fakePoolAddr.Hex()),
				logger.String("fetch_ms", fmt.Sprintf("%.2f", recheckFetchMs)),
				logger.String("sim_ms", fmt.Sprintf("%.2f", recheckSimMs)),
				logger.String("total_ms", fmt.Sprintf("%.2f", recheckTotalMs)),
			)
			a.SetPoolActive(fakePoolIdx, false)
			a.writeDebug(DebugLogEntry{
				Block: blockNum, Event: "recheck_deactivate",
				Route: winner.opp.Route, Success: false,
				Error: fmt.Sprintf("pool %d (%s) returned bad reserves on fresh fetch", fakePoolIdx, fakePoolAddr.Hex()),
			})
			return nil
		}

		// Deduct flash loan fee (Aave V3 = 5 bps).
		bsFlashFee := new(big.Int).Mul(winner.opp.FlashAmount, big.NewInt(5))
		bsFlashFee.Div(bsFlashFee, big.NewInt(10000))
		freshProfit := new(big.Int).Sub(currentAmount, winner.opp.FlashAmount)
		freshProfit.Sub(freshProfit, bsFlashFee)
		if freshProfit.Sign() <= 0 {
			logger.Warn("[BLOCK-SCAN] fresh recheck: profit gone (after flash fee), aborting",
				logger.Uint64("block", blockNum),
				logger.String("route", winner.opp.Route),
				logger.String("original_profit_usd", winner.opp.ProfitUSD.StringFixed(4)),
				logger.String("fresh_profit_wei", freshProfit.String()),
				logger.String("fetch_ms", fmt.Sprintf("%.2f", recheckFetchMs)),
				logger.String("sim_ms", fmt.Sprintf("%.2f", recheckSimMs)),
				logger.String("total_ms", fmt.Sprintf("%.2f", recheckTotalMs)),
			)
			for _, step := range winner.opp.Steps {
				pidx := step.PoolIndex.Uint64()
				if pool, ok := poolsMap[pidx]; ok {
					logger.Warn("[BLOCK-SCAN] phantom route pool",
						logger.Uint64("block", blockNum),
						logger.Uint64("pool_idx", pidx),
						logger.String("pool_addr", pool.Pool.Hex()),
						logger.String("token0", pool.Token0.Hex()),
						logger.String("token1", pool.Token1.Hex()),
						logger.Int("pool_type", int(pool.PoolType)),
					)
				}
			}
			a.writeDebug(DebugLogEntry{
				Block: blockNum, Event: "recheck_phantom",
				Route: winner.opp.Route, Success: false,
				Error: fmt.Sprintf("profit vanished: was %s USD, fresh_profit_wei=%s", winner.opp.ProfitUSD.StringFixed(4), freshProfit.String()),
			})
			return nil
		}

		originalProfit := winner.opp.ExpectedProfit
		profitDropPct := decimal.Zero
		if originalProfit != nil && originalProfit.Sign() > 0 {
			profitDropPct = decimal.NewFromInt(100).Sub(
				decimal.NewFromBigInt(freshProfit, 0).Div(decimal.NewFromBigInt(originalProfit, 0)).Mul(decimal.NewFromInt(100)),
			)
		}

		// STALE-RECHECK-DATA detection: if profit_drop_pct is exactly 0.0
		// and the profit is significant (> $1), it likely means directGetReserves
		// returned the same cached data instead of fresh on-chain state.
		// In this case, retry after a short delay or skip to avoid phantom profits.
		if profitDropPct.IsZero() && winner.opp.ProfitUSD.GreaterThan(decimal.NewFromInt(1)) {
			// Check if fresh reserves actually differ from cached reserves
			allIdentical := true
			for _, step := range winner.opp.Steps {
				pidx := step.PoolIndex.Uint64()
				fresh := freshReservesMap[pidx]
				cached, hasCached := reservesMap[pidx]
				if fresh == nil || cached == nil || !hasCached {
					allIdentical = false
					break
				}
				// Compare key reserve fields
				if fresh.Reserve0 != nil && cached.Reserve0 != nil && fresh.Reserve0.Cmp(cached.Reserve0) != 0 {
					allIdentical = false
					break
				}
				if fresh.Reserve1 != nil && cached.Reserve1 != nil && fresh.Reserve1.Cmp(cached.Reserve1) != 0 {
					allIdentical = false
					break
				}
				if fresh.SqrtPriceX96 != nil && cached.SqrtPriceX96 != nil && fresh.SqrtPriceX96.Cmp(cached.SqrtPriceX96) != 0 {
					allIdentical = false
					break
				}
			}
			if allIdentical {
				logger.Warn("[STALE-RECHECK-DATA] fresh reserves identical to cache for high-profit route, retrying",
					logger.Uint64("block", blockNum),
					logger.String("route", winner.opp.Route),
					logger.String("profit_usd", winner.opp.ProfitUSD.StringFixed(4)),
					logger.String("fetch_ms", fmt.Sprintf("%.2f", recheckFetchMs)),
				)
				// Retry after 50ms delay to get truly fresh data
				time.Sleep(50 * time.Millisecond)
				retryOK := true
				for _, step := range winner.opp.Steps {
					pidx := step.PoolIndex.Uint64()
					pool := poolsMap[pidx]
					if pool == nil {
						retryOK = false
						break
					}
					retryCtx, retryCancel := context.WithTimeout(ctx, 25*time.Millisecond)
					res, err := a.directGetReserves(retryCtx, pool)
					retryCancel()
					if err != nil {
						retryOK = false
						break
					}
					freshReservesMap[pidx] = res
				}
				if retryOK {
					// Recalculate with truly fresh data
					retryAmount := new(big.Int).Set(winner.opp.FlashAmount)
					for _, step := range winner.opp.Steps {
						pidx := step.PoolIndex.Uint64()
						pool := poolsMap[pidx]
						amountOut := graph.simulatePoolSwap(pool, freshReservesMap[pidx], step.ZeroForOne, retryAmount)
						if amountOut == nil || amountOut.Sign() <= 0 {
							logger.Warn("[STALE-RECHECK-DATA] retry: pool sim failed, aborting",
								logger.Uint64("block", blockNum),
								logger.String("route", winner.opp.Route),
							)
							return nil
						}
						retryAmount = amountOut
					}
					retryProfit := new(big.Int).Sub(retryAmount, winner.opp.FlashAmount)
					if retryProfit.Sign() <= 0 {
						logger.Warn("[STALE-RECHECK-DATA] retry: profit gone after fresh fetch",
							logger.Uint64("block", blockNum),
							logger.String("route", winner.opp.Route),
						)
						return nil
					}
					freshProfit = retryProfit
					// Recalculate drop
					profitDropPct = decimal.NewFromInt(100).Sub(
						decimal.NewFromBigInt(freshProfit, 0).Div(decimal.NewFromBigInt(originalProfit, 0)).Mul(decimal.NewFromInt(100)),
					)
				}
			}
		}

		if profitDropPct.GreaterThan(decimal.NewFromInt(70)) {
			logger.Warn("[BLOCK-SCAN] fresh recheck: profit dropped >70%, aborting",
				logger.Uint64("block", blockNum),
				logger.String("route", winner.opp.Route),
				logger.String("original_profit_usd", winner.opp.ProfitUSD.StringFixed(4)),
				logger.String("fresh_profit_wei", freshProfit.String()),
				logger.String("profit_drop_pct", profitDropPct.StringFixed(1)),
				logger.String("total_ms", fmt.Sprintf("%.2f", recheckTotalMs)),
			)
			return nil
		}

		logger.Info("[BLOCK-SCAN] fresh recheck: profit confirmed",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
			logger.String("original_profit_wei", originalProfit.String()),
			logger.String("fresh_profit_wei", freshProfit.String()),
			logger.String("profit_drop_pct", profitDropPct.StringFixed(1)),
			logger.String("fetch_ms", fmt.Sprintf("%.2f", recheckFetchMs)),
			logger.String("sim_ms", fmt.Sprintf("%.2f", recheckSimMs)),
			logger.String("total_ms", fmt.Sprintf("%.2f", recheckTotalMs)),
		)
	}

	// EXECUTE THE WINNER (FIRE-AND-FORGET)
	// Non-blocking: TX is sent immediately, receipt tracked in background.
	// This allows the scan loop to continue processing the next block.

	// Circuit breaker check — stop executing if too many consecutive reverts
	if a.cbIsOpen() {
		logger.Warn("[BLOCK-SCAN] circuit breaker OPEN — skipping execution",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
			logger.String("profit_usd", winner.opp.ProfitUSD.StringFixed(4)),
		)
		return nil
	}

	// Check if there's already a pending TX — only one at a time
	if a.isPendingTxActive(blockNum) {
		logger.Info("[BLOCK-SCAN] skipping execution — pending TX active",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
			logger.String("profit_usd", winner.opp.ProfitUSD.StringFixed(4)),
		)
		a.writeDebug(DebugLogEntry{
			Block: blockNum, Event: "skip_pending_tx", Route: winner.opp.Route,
			Success: false, Error: "pending TX active",
		})
		return nil
	}

	logger.Info("Avalanche opportunity verified, FIRE-AND-FORGET executing",
		logger.Uint64("block", blockNum),
		logger.String("route", winner.opp.Route),
		logger.String("profit_usd", winner.opp.ProfitUSD.String()),
		logger.Int("steps", len(winner.opp.Steps)),
	)

	// Winner already passed callExecuteSimulation preflight in the selection loop above.

	rk := routeSignature(winner.opp.Steps)
	if rk != "" && winner.gasLimit > 0 {
		a.gasCacheMu.Lock()
		a.gasCache[rk] = gasLimitCacheEntry{gasLimit: winner.gasLimit, updatedAt: time.Now()}
		a.gasCacheMu.Unlock()
	}

	bm.SimStart = time.Now()
	bm.SimEnd = time.Now()
	bm.SimOK = true
	bm.PrefetchStart = time.Now()
	bm.PrefetchEnd = time.Now()
	bm.TxBuildStart = time.Now()
	bm.TxBuildEnd = time.Now()
	bm.TxSendStart = time.Now()

	// Set MinProfit to 50% of sim profit.
	if winner.realProfit != nil && winner.realProfit.Sign() > 0 {
		winner.params.MinProfit = new(big.Int).Div(winner.realProfit, big.NewInt(2))
	}

	txHash, sendErr := a.sendTxFireAndForget(ctx, winner.params, blockNum, winner.opp, winner.flashSource, graph)
	bm.TxSendEnd = time.Now()

	if sendErr != nil {
		a.writeDebug(DebugLogEntry{
			Block: blockNum, Event: "send_fail", Route: winner.opp.Route,
			FlashSource: winner.flashSource, ProfitUSD: winner.opp.ProfitUSD.StringFixed(6),
			Success: false, Error: sendErr.Error(),
		})
		logger.Error("[FIRE-AND-FORGET] send failed",
			logger.Uint64("block", blockNum),
			logger.String("route", winner.opp.Route),
			logger.Err(sendErr),
		)
		metrics.Get().ExecutionsFailed.WithLabelValues("avalanche", "send_fail").Inc()
		// Track pool exec failure on preflight revert so pools get deactivated.
		// Without this, dust pools revert every block forever.
		a.trackPoolExecFailure(winner.opp, blockNum)
		// Blacklist honeypot tokens on ANY revert in fire-and-forget path.
		// For 2-hop routes: single non-base token is immediately blacklisted.
		// For 3-hop routes: internal threshold (3 failures) protects legit tokens.
		// Generic reverts also indicate honeypots (custom reverts without messages).
		{
			bl := a.getBlacklistSnapshot()
			a.blacklistRouteTokens(winner.opp, graph, bl, sendErr.Error())
		}
		return nil
	}

	bm.TxHash = txHash.Hex()
	// Note: TxSuccess and TxConfirmed will be set by background goroutine, not here.
	// The scan loop returns immediately to process the next block.

	return nil
}

// checkColdPoolPromotion checks if any cold pools now have meaningful liquidity
// that could create new graph edges. If enough new edges found, triggers a
// background graph rebuild and reclassification.
func (a *AvalancheOnchainExecutor) checkColdPoolPromotion(
	ctx context.Context,
	blockNum uint64,
	reservesMap map[uint64]*OnchainReserveData,
	poolsMap map[uint64]*OnchainPoolInfo,
) {
	a.pairMatcherMu.RLock()
	pm := a.pairMatcher
	a.pairMatcherMu.RUnlock()
	if pm == nil {
		return
	}

	graph := a.graph.Load()
	if graph == nil {
		return
	}

	// Count cold pools that have meaningful reserves but aren't in any route
	coldIndices := pm.GetColdPoolIndices()
	newEdgePools := 0
	for _, idx := range coldIndices {
		res, ok := reservesMap[idx]
		if !ok || !res.Success {
			continue
		}
		pool, ok := poolsMap[idx]
		if !ok || !pool.Active {
			continue
		}

		hasLiquidity := false
		switch pool.PoolType {
		case 0, 2: // V2, Solidly
			if res.Reserve0 != nil && res.Reserve0.Sign() > 0 &&
				res.Reserve1 != nil && res.Reserve1.Sign() > 0 {
				hasLiquidity = true
			}
		case 4: // LB
			if res.ReserveX != nil && res.ReserveX.Sign() > 0 &&
				res.ReserveY != nil && res.ReserveY.Sign() > 0 {
				hasLiquidity = true
			}
		}

		if hasLiquidity {
			newEdgePools++
		}
	}

	if newEdgePools > 100 {
		logger.Info("[COLD-PROMOTION] detected cold pools with liquidity, triggering graph rebuild",
			logger.Uint64("block", blockNum),
			logger.Int("cold_with_liquidity", newEdgePools),
		)
		go a.RebuildGraph()
	}
}

// RebuildGraph rebuilds the token graph from current pools (excluding inactive/blacklisted)
// and reclassifies hot/cold tiers. Safe to call from external goroutines.
// Re-applies pool exec-failure deactivations first so liquidity filter doesn't
// accidentally reactivate pools that are still in backoff.
func (a *AvalancheOnchainExecutor) RebuildGraph() {
	a.reapplyPoolDeactivations()
	a.rebuildGraphAndReclassify()
}

// rebuildGraphAndReclassify rebuilds the graph from current pools
// and reclassifies hot/cold tiers via PairMatcher.
// Pre-filters pools: blacklist, zero reserves, and USD liquidity < $500.
func (a *AvalancheOnchainExecutor) rebuildGraphAndReclassify() {
	a.poolsMu.RLock()
	poolsCopy := make([]OnchainPoolInfo, len(a.pools))
	copy(poolsCopy, a.pools)
	a.poolsMu.RUnlock()
	if len(poolsCopy) == 0 {
		return
	}

	resMap := a.GetAllReservesSnapshot()
	bl := a.getBlacklistSnapshot()

	// Use old graph for token pricing (if available) and AVAX price for USD estimation.
	oldGraph := a.graph.Load()
	avaxPriceUSD := a.GetNativePriceUSD()
	minLiqUSD := decimal.NewFromInt(500)

	filtered := make([]OnchainPoolInfo, 0, 5000)
	skippedInactive := 0
	skippedBlacklist := 0
	skippedNoRes := 0
	skippedLowLiq := 0
	for _, p := range poolsCopy {
		// Stage 0: Skip pools deactivated by LiquidityFilter or exec-failure backoff.
		// Without this, routes are built through inactive pools and rejected at eval time
		// (diagInactive counter), wasting ~12K evaluations per cycle.
		if !p.Active {
			skippedInactive++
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
		res, ok := resMap[p.Index]
		if !ok || !res.Success {
			skippedNoRes++
			continue
		}

		// 1. Check non-zero reserves by pool type
		hasLiq := false
		if p.PoolType == 4 {
			hasLiq = (res.ReserveX != nil && res.ReserveX.Sign() > 0) || (res.ReserveY != nil && res.ReserveY.Sign() > 0)
		} else if p.PoolType == 1 || p.PoolType == 3 {
			hasLiq = (res.Liquidity != nil && res.Liquidity.Sign() > 0)
		} else {
			hasLiq = (res.Reserve0 != nil && res.Reserve0.Sign() > 0) && (res.Reserve1 != nil && res.Reserve1.Sign() > 0)
		}
		if !hasLiq {
			skippedNoRes++
			continue
		}

		// 2. Estimate USD liquidity — skip dust pools < $500
		if avaxPriceUSD.IsPositive() {
			poolUSD := estimatePoolUSDForGraphFilter(&p, res, oldGraph, avaxPriceUSD)
			// poolUSD < 0 means unknown pricing — keep the pool (don't reject what we can't price)
			if poolUSD.IsPositive() && poolUSD.LessThan(minLiqUSD) {
				skippedLowLiq++
				continue
			}
		}

		filtered = append(filtered, p)
	}

	logger.Info("[GRAPH-PREFILTER]",
		logger.Int("before", len(poolsCopy)),
		logger.Int("after", len(filtered)),
		logger.Int("skipped_inactive", skippedInactive),
		logger.Int("skipped_blacklist", skippedBlacklist),
		logger.Int("skipped_no_reserves", skippedNoRes),
		logger.Int("skipped_low_liq", skippedLowLiq),
	)
	newGraph := NewAvalancheGraphFull(nil, a.maxHops)
	newGraph.BuildFromPoolsEnhanced(filtered, bl)

	// Carry over LB bin data and baseFactor cache from old graph.
	// Without this, every graph rebuild loses LB multi-bin simulation data,
	// causing all LB routes to return nil until QueryLBBinData runs again.
	if oldGraph != nil {
		oldGraph.lbBinCacheMu.RLock()
		for poolIdx, data := range oldGraph.lbBinCache {
			newGraph.SetLBBinData(poolIdx, data)
		}
		oldGraph.lbBinCacheMu.RUnlock()

		oldGraph.lbBaseFactorsMu.RLock()
		for poolIdx, bf := range oldGraph.lbBaseFactors {
			newGraph.SetLBBaseFactor(poolIdx, bf)
		}
		oldGraph.lbBaseFactorsMu.RUnlock()

		// Carry over metadataBadPools (permanent V3 stale blacklist)
		oldGraph.metadataBadPools.Range(func(key, value any) bool {
			newGraph.metadataBadPools.Store(key, value)
			return true
		})

		// Carry over v3StaleCount (consecutive stale tracking)
		oldGraph.v3StaleCount.Range(func(key, value any) bool {
			newGraph.v3StaleCount.Store(key, value)
			return true
		})
	}

	// Adaptive route count regression check.
	// Cold-start graph is unfiltered (1M+ routes). First rebuild with liquidity filter
	// naturally produces far fewer routes (~50K-100K). Compare against lastSuccessfulRebuildRoutes
	// (baseline from prior filtered rebuilds), NOT the inflated cold-start count.
	newRouteCount := newGraph.GetRouteCount()
	const minAbsoluteRoutes = 20_000 // absolute floor: reject graphs below this
	if newRouteCount < minAbsoluteRoutes {
		logger.Warn("[GRAPH-REBUILD] Skipping — new graph below absolute minimum",
			logger.Int("new_routes", newRouteCount),
			logger.Int("min_routes", minAbsoluteRoutes),
			logger.Int("filtered_pools", len(filtered)),
		)
		return
	}
	baseline := a.lastSuccessfulRebuildRoutes.Load()
	if baseline > 0 {
		// Subsequent rebuild: compare against last successful filtered rebuild (50% threshold)
		if int64(newRouteCount) < baseline/2 {
			logger.Warn("[GRAPH-REBUILD] Skipping — new graph has <50% routes of last successful rebuild",
				logger.Int64("baseline_routes", baseline),
				logger.Int("new_routes", newRouteCount),
				logger.Int("filtered_pools", len(filtered)),
			)
			return
		}
	} else if oldGraph != nil {
		// First rebuild after cold start: old graph is unfiltered (1M+).
		// Accept any graph >= minAbsoluteRoutes (already checked above).
		oldRouteCount := oldGraph.GetRouteCount()
		logger.Info("[GRAPH-REBUILD] First filtered rebuild — accepting (cold-start graph was unfiltered)",
			logger.Int("old_routes", oldRouteCount),
			logger.Int("new_routes", newRouteCount),
			logger.Int("filtered_pools", len(filtered)),
		)
	}

	a.lastSuccessfulRebuildRoutes.Store(int64(newRouteCount))
	a.graph.Store(newGraph)

	a.pairMatcherMu.RLock()
	pm := a.pairMatcher
	a.pairMatcherMu.RUnlock()
	if pm != nil {
		p2r := newGraph.GetPoolToRoutesSnapshot()
		hot, _ := pm.ClassifyPools(filtered, p2r)
		logger.Info("[COLD-PROMOTION] graph rebuilt", logger.Int("hot", hot), logger.Int("routes", newRouteCount))
	}
}

// estimatePoolUSDForGraphFilter estimates the total USD liquidity of a pool
// for pre-graph filtering. Returns negative value if pricing is unknown (keep pool).
// Uses the same estimation pattern as the block-scan liquidity filter.
func estimatePoolUSDForGraphFilter(
	pool *OnchainPoolInfo,
	res *OnchainReserveData,
	oldGraph *AvalancheGraph,
	avaxPriceUSD decimal.Decimal,
) decimal.Decimal {
	unknown := decimal.NewFromInt(-1) // negative = unknown, caller keeps pool

	var r0, r1 *big.Int
	switch pool.PoolType {
	case 0, 2: // V2, Solidly
		if res.Reserve0 == nil || res.Reserve1 == nil {
			return unknown
		}
		r0, r1 = res.Reserve0, res.Reserve1
	case 4: // LiquidityBook
		if res.ReserveX == nil || res.ReserveY == nil {
			return unknown
		}
		r0, r1 = res.ReserveX, res.ReserveY
	case 1, 3: // V3, Algebra — convert concentrated liquidity to virtual reserves
		if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 ||
			res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
			return unknown
		}
		q96 := new(big.Int).Lsh(big.NewInt(1), 96)
		r0 = new(big.Int).Mul(res.Liquidity, q96)
		r0.Div(r0, res.SqrtPriceX96)
		r1 = new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
		r1.Div(r1, q96)
	default:
		return unknown
	}

	if r0 == nil || r1 == nil || r0.Sign() <= 0 || r1.Sign() <= 0 {
		return unknown
	}

	// Get token prices — prefer oldGraph.getTokenPriceUSDEnhanced if available
	var price0, price1 decimal.Decimal
	if oldGraph != nil {
		price0 = oldGraph.getTokenPriceUSDEnhanced(pool.Token0, avaxPriceUSD)
		price1 = oldGraph.getTokenPriceUSDEnhanced(pool.Token1, avaxPriceUSD)
	} else {
		// Fallback: simple stablecoin/WAVAX detection for first startup
		price0 = simpleTokenPriceUSD(pool.Token0, avaxPriceUSD)
		price1 = simpleTokenPriceUSD(pool.Token1, avaxPriceUSD)
	}

	// If we can't price either token, return unknown (keep pool)
	if price0.IsZero() && price1.IsZero() {
		return unknown
	}

	// Calculate total USD: sum of both sides
	var totalUSD decimal.Decimal
	scale0 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals0)), nil)
	scale1 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(pool.Decimals1)), nil)
	if price0.IsPositive() {
		totalUSD = totalUSD.Add(decimal.NewFromBigInt(r0, 0).Div(decimal.NewFromBigInt(scale0, 0)).Mul(price0))
	}
	if price1.IsPositive() {
		totalUSD = totalUSD.Add(decimal.NewFromBigInt(r1, 0).Div(decimal.NewFromBigInt(scale1, 0)).Mul(price1))
	}

	return totalUSD
}

// simpleTokenPriceUSD returns a rough USD price for well-known tokens without needing a graph.
// Used as fallback during first startup when no old graph exists.
func simpleTokenPriceUSD(token common.Address, avaxPriceUSD decimal.Decimal) decimal.Decimal {
	switch token {
	case avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxDAIe, avaxFRAX, avaxMAI, avaxAUSD, avaxUSDe, avaxBUSDNative:
		return decimal.NewFromInt(1)
	case avaxWAVAX:
		return avaxPriceUSD
	case avaxWETHe:
		return decimal.NewFromInt(2500) // conservative ETH estimate
	case avaxWBTCe, avaxBTCb:
		return decimal.NewFromInt(60000) // conservative BTC estimate
	case avaxSAVAX, avaxGGAVAX:
		return avaxPriceUSD.Mul(decimal.RequireFromString("1.05")) // ~AVAX + staking premium
	}
	return decimal.Zero
}

//  CONTRACT CALLS -- eth_call (free) and real transactions

// directGetReserves calls getReserves/slot0+liquidity directly on a pool contract
// via eth_call with "pending" block tag. Bypasses the arb contract's scanReserves
// to guarantee fresh on-chain state (including mempool-applied transactions).
// Selectors: V2 getReserves()=0x0902f1ac, V3 slot0()=0x3850c7bd, liquidity()=0x1a686502,
// LB getReservesAndId()=0x1dbdd6f0.
func (a *AvalancheOnchainExecutor) directGetReserves(ctx context.Context, pool *OnchainPoolInfo) (*OnchainReserveData, error) {
	res := &OnchainReserveData{PoolIndex: pool.Index, Success: true}
	poolAddr := pool.Pool

	switch pool.PoolType {
	case 0, 2, 5: // V2, Solidly, BalancerV3 — getReserves() returns (uint112, uint112, uint32)
		data := common.Hex2Bytes("0902f1ac")
		result, err := a.evmClient.CallContractPending(ctx, ethereum.CallMsg{To: &poolAddr, Data: data})
		if err != nil {
			return nil, fmt.Errorf("getReserves: %w", err)
		}
		if len(result) < 64 {
			return nil, fmt.Errorf("getReserves: short response %d bytes", len(result))
		}
		res.Reserve0 = new(big.Int).SetBytes(result[0:32])
		res.Reserve1 = new(big.Int).SetBytes(result[32:64])
		// Solidly stable detection: check if pool has stable() method
		if pool.PoolType == 2 {
			stableData := common.Hex2Bytes("22be3de1") // stable() selector
			stableResult, stableErr := a.evmClient.CallContractPending(ctx, ethereum.CallMsg{To: &poolAddr, Data: stableData})
			if stableErr == nil && len(stableResult) >= 32 {
				res.IsStable = new(big.Int).SetBytes(stableResult[0:32]).Sign() > 0
			}
		}

	case 1, 3: // V3, Algebra — slot0() + liquidity()
		// For Algebra (PoolType 3): try globalState() FIRST as primary source.
		// Algebra V1 pools may not implement slot0() or return zeros for it.
		// globalState() returns (uint160 sqrtPriceX96, int24 tick, uint16 fee, ...)
		algebraResolved := false
		if pool.PoolType == 3 {
			gsData := common.Hex2Bytes("e76c01e4") // globalState()
			gsResult, gsErr := a.evmClient.CallContractPending(ctx, ethereum.CallMsg{To: &poolAddr, Data: gsData})
			if gsErr == nil && len(gsResult) >= 96 {
				gsSqrt := new(big.Int).SetBytes(gsResult[0:32])
				if gsSqrt.Sign() > 0 {
					res.SqrtPriceX96 = gsSqrt
					gsTickBig := new(big.Int).SetBytes(gsResult[32:64])
					if gsTickBig.Bit(255) == 1 {
						gsTickBig.Sub(gsTickBig, new(big.Int).Lsh(big.NewInt(1), 256))
					}
					res.Tick = int32(gsTickBig.Int64())
					feeBig := new(big.Int).SetBytes(gsResult[64:96])
					res.DynamicFee = uint16(feeBig.Uint64())
					algebraResolved = true
				}
			}
		}

		// Standard V3 path (or Algebra fallback if globalState failed/returned 0)
		if !algebraResolved {
			slot0Data := common.Hex2Bytes("3850c7bd") // slot0()
			slot0Result, err := a.evmClient.CallContractPending(ctx, ethereum.CallMsg{To: &poolAddr, Data: slot0Data})
			if err != nil {
				return nil, fmt.Errorf("slot0: %w", err)
			}
			if len(slot0Result) < 64 {
				return nil, fmt.Errorf("slot0: short response %d bytes", len(slot0Result))
			}
			res.SqrtPriceX96 = new(big.Int).SetBytes(slot0Result[0:32])
			tickBig := new(big.Int).SetBytes(slot0Result[32:64])
			if tickBig.Bit(255) == 1 { // negative (two's complement)
				tickBig.Sub(tickBig, new(big.Int).Lsh(big.NewInt(1), 256))
			}
			res.Tick = int32(tickBig.Int64())
		}

		// Diagnostic: log when sqrtPriceX96 is still zero after read
		if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
			logger.Warn("V3/Algebra pool has zero sqrtPriceX96 after direct read",
				logger.String("pool", poolAddr.Hex()),
				logger.Uint64("index", pool.Index),
				logger.Int("type", int(pool.PoolType)),
			)
		}

		// liquidity()
		liqData := common.Hex2Bytes("1a686502")
		liqResult, err := a.evmClient.CallContractPending(ctx, ethereum.CallMsg{To: &poolAddr, Data: liqData})
		if err != nil {
			return nil, fmt.Errorf("liquidity: %w", err)
		}
		if len(liqResult) < 32 {
			return nil, fmt.Errorf("liquidity: short response %d bytes", len(liqResult))
		}
		res.Liquidity = new(big.Int).SetBytes(liqResult[0:32])

		// Compute virtual reserves for V3/Algebra so price evaluation works
		res.Reserve0, res.Reserve1 = v3VirtualReservesOnchain(res.SqrtPriceX96, res.Liquidity)

	case 4: // LB v2.1/v2.2 — separate getReserves() + getActiveId() + getBinStep()
		// getReserves() selector = 0x0902f1ac (returns uint128, uint128)
		reservesData := common.Hex2Bytes("0902f1ac")
		reservesResult, err := a.evmClient.CallContractPending(ctx, ethereum.CallMsg{To: &poolAddr, Data: reservesData})
		if err != nil {
			return nil, fmt.Errorf("LB getReserves: %w", err)
		}
		if len(reservesResult) < 64 {
			return nil, fmt.Errorf("LB getReserves: short response %d bytes", len(reservesResult))
		}
		res.ReserveX = new(big.Int).SetBytes(reservesResult[0:32])
		res.ReserveY = new(big.Int).SetBytes(reservesResult[32:64])

		// getActiveId() selector = 0xdbe65edc (returns uint24)
		activeIdData := common.Hex2Bytes("dbe65edc")
		activeIdResult, err := a.evmClient.CallContractPending(ctx, ethereum.CallMsg{To: &poolAddr, Data: activeIdData})
		if err != nil {
			return nil, fmt.Errorf("LB getActiveId: %w", err)
		}
		if len(activeIdResult) < 32 {
			return nil, fmt.Errorf("LB getActiveId: short response %d bytes", len(activeIdResult))
		}
		res.ActiveId = new(big.Int).SetBytes(activeIdResult[0:32])

		// getBinStep() selector = 0x17f11ecc (returns uint16)
		binStepData := common.Hex2Bytes("17f11ecc")
		binStepResult, bsErr := a.evmClient.CallContractPending(ctx, ethereum.CallMsg{To: &poolAddr, Data: binStepData})
		if bsErr == nil && len(binStepResult) >= 32 {
			res.BinStep = uint16(new(big.Int).SetBytes(binStepResult[0:32]).Uint64())
		} else {
			res.BinStep = uint16(pool.Fee) // fallback to pool info
		}

	default:
		return nil, fmt.Errorf("unsupported pool type %d", pool.PoolType)
	}

	return res, nil
}

// lbGetSwapOut calls the LB V2.1 getSwapOut(uint128,bool) view function on-chain.
// Returns the exact swap output including real fees, bin crossing, and rounding.
// This is more accurate than our offchain simLBSwap because it uses the actual
// contract logic with current volatilityAccumulator and bin state.
// Selector: keccak256("getSwapOut(uint128,bool)") = 0xe77366f8
// Returns: (uint128 amountInLeft, uint128 amountOut, uint128 fee)
func (a *AvalancheOnchainExecutor) lbGetSwapOut(ctx context.Context, poolAddr common.Address, amountIn *big.Int, swapForY bool) (*big.Int, error) {
	// Encode: selector(4) + uint128 amountIn(32) + bool swapForY(32)
	callData := make([]byte, 68)
	copy(callData[0:4], []byte{0xe7, 0x73, 0x66, 0xf8})
	amountBytes := amountIn.Bytes()
	if len(amountBytes) > 16 { // uint128 max = 16 bytes
		return nil, fmt.Errorf("amountIn exceeds uint128")
	}
	copy(callData[4+32-len(amountBytes):36], amountBytes)
	if swapForY {
		callData[67] = 1
	}

	result, err := a.evmClient.CallContractPending(ctx, ethereum.CallMsg{To: &poolAddr, Data: callData})
	if err != nil {
		return nil, fmt.Errorf("getSwapOut: %w", err)
	}
	if len(result) < 96 {
		return nil, fmt.Errorf("getSwapOut: short response %d bytes", len(result))
	}
	// amountInLeft = result[0:32], amountOut = result[32:64], fee = result[64:96]
	amountOut := new(big.Int).SetBytes(result[32:64])
	return amountOut, nil
}

// batchDirectGetReservesLB reads LB reserves via Multicall3 (bypasses the deployed contract).
// For each LB pool: getReserves() + getActiveId() + getBinStep() = 3 calls batched via Multicall3.
// Returns map[poolIndex]OnchainReserveData for successfully read pools.
func (a *AvalancheOnchainExecutor) batchDirectGetReservesLB(ctx context.Context, indices []uint64, poolsMap map[uint64]*OnchainPoolInfo) map[uint64]OnchainReserveData {
	if len(indices) == 0 {
		return nil
	}

	// Selectors: getReserves()=0x0902f1ac, getActiveId()=0xdbe65edc, getBinStep()=0x17f11ecc
	sGetReserves := common.Hex2Bytes("0902f1ac")
	sGetActiveId := common.Hex2Bytes("dbe65edc")
	sGetBinStep := common.Hex2Bytes("17f11ecc")

	// Build 3 calls per pool: [getReserves_0, getActiveId_0, getBinStep_0, ...]
	calls := make([]evm.Multicall3Call, 0, len(indices)*3)
	for _, idx := range indices {
		pool := poolsMap[idx]
		calls = append(calls,
			evm.Multicall3Call{Target: pool.Pool, AllowFailure: true, CallData: sGetReserves},
			evm.Multicall3Call{Target: pool.Pool, AllowFailure: true, CallData: sGetActiveId},
			evm.Multicall3Call{Target: pool.Pool, AllowFailure: true, CallData: sGetBinStep},
		)
	}

	mcResults, err := evm.Multicall3Aggregate(ctx, a.evmClient, calls, 600)
	if err != nil {
		logger.Warn("[LB-FALLBACK] multicall3 failed", logger.Err(err))
		return nil
	}

	result := make(map[uint64]OnchainReserveData)
	for i, idx := range indices {
		resIdx := i * 3
		aidIdx := i*3 + 1
		bsIdx := i*3 + 2

		if resIdx >= len(mcResults) || aidIdx >= len(mcResults) || bsIdx >= len(mcResults) {
			continue
		}

		rRes := mcResults[resIdx]
		rAid := mcResults[aidIdx]

		// getReserves must succeed (64 bytes: uint128 + uint128)
		if !rRes.Success || len(rRes.ReturnData) < 64 {
			continue
		}
		// getActiveId must succeed (32 bytes: uint24)
		if !rAid.Success || len(rAid.ReturnData) < 32 {
			continue
		}

		reserveX := new(big.Int).SetBytes(rRes.ReturnData[0:32])
		reserveY := new(big.Int).SetBytes(rRes.ReturnData[32:64])
		activeId := new(big.Int).SetBytes(rAid.ReturnData[0:32])

		pool := poolsMap[idx]
		binStep := uint16(pool.Fee) // default from pool info
		rBs := mcResults[bsIdx]
		if rBs.Success && len(rBs.ReturnData) >= 32 {
			binStep = uint16(new(big.Int).SetBytes(rBs.ReturnData[0:32]).Uint64())
		}

		result[idx] = OnchainReserveData{
			PoolIndex: idx,
			Success:   true,
			ReserveX:  reserveX,
			ReserveY:  reserveY,
			ActiveId:  activeId,
			BinStep:   binStep,
		}
	}

	return result
}

// warmupPersistentReserves loads ALL active pool reserves into persistentReserves at startup.
// Uses retry with increasing timeouts (15s, 20s, 25s) to handle slow RPC nodes.
// This ensures the bot is never blind — persistentReserves always has ~65K pools.
func (a *AvalancheOnchainExecutor) warmupPersistentReserves(ctx context.Context) error {
	a.poolsMu.RLock()
	indices := make([]uint64, 0, len(a.pools))
	for _, p := range a.pools {
		if p.Active {
			indices = append(indices, p.Index)
		}
	}
	a.poolsMu.RUnlock()

	if len(indices) == 0 {
		return nil
	}

	logger.Info("[WARMUP] starting persistent reserves load",
		logger.Int("active_pools", len(indices)),
	)

	for attempt := 1; attempt <= 3; attempt++ {
		timeout := time.Duration(10+attempt*5) * time.Second // 15s, 20s, 25s
		warmCtx, cancel := context.WithTimeout(ctx, timeout)
		reserves, err := a.callScanReserves(warmCtx, indices)
		cancel()

		if err != nil {
			logger.Warn("[WARMUP] attempt failed",
				logger.Int("attempt", attempt),
				logger.Err(err),
			)
			continue
		}

		loaded := 0
		a.persistentReservesMu.Lock()
		for _, res := range reserves {
			if res.Success {
				a.persistentReserves[res.PoolIndex] = res
				loaded++
			}
		}
		a.persistentReservesMu.Unlock()

		// Sync cached pointer map for event-driven scan
		a.cachedReservesMapMu.Lock()
		for _, res := range reserves {
			if res.Success {
				r := res
				a.cachedReservesMap[res.PoolIndex] = &r
			}
		}
		a.cachedReservesMapMu.Unlock()

		logger.Info("[WARMUP] persistent reserves loaded",
			logger.Int("total_scanned", len(reserves)),
			logger.Int("success", loaded),
			logger.Int("attempt", attempt),
		)
		return nil
	}
	return fmt.Errorf("warmup failed after 3 attempts")
}

// callScanReserves performs a free eth_call to the contract's scanReserves function.
func (a *AvalancheOnchainExecutor) callScanReserves(ctx context.Context, indices []uint64) ([]OnchainReserveData, error) {
	if len(indices) == 0 {
		return nil, nil
	}

	// Large batches for local node — one eth_call reads 1000 pools in ~50ms.
	const maxBatchSize = 1000
	if len(indices) > maxBatchSize {
		var allReserves []OnchainReserveData
		for batchStart := 0; batchStart < len(indices); batchStart += maxBatchSize {
			batchEnd := batchStart + maxBatchSize
			if batchEnd > len(indices) {
				batchEnd = len(indices)
			}
			batch, err := a.callScanReserves(ctx, indices[batchStart:batchEnd])
			if err != nil {
				return allReserves, fmt.Errorf("scanReserves sub-batch %d: %w", batchStart/maxBatchSize, err)
			}
			allReserves = append(allReserves, batch...)
		}
		return allReserves, nil
	}

	bigIndices := make([]*big.Int, len(indices))
	for i, idx := range indices {
		bigIndices[i] = new(big.Int).SetUint64(idx)
	}

	data, err := a.contractABI.Pack("scanReserves", bigIndices)
	if err != nil {
		return nil, fmt.Errorf("pack scanReserves: %w", err)
	}

	result, err := a.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &a.contractAddr,
		Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("call scanReserves: %w", err)
	}

	outputs, err := a.contractABI.Methods["scanReserves"].Outputs.Unpack(result)
	if err != nil {
		return nil, fmt.Errorf("unpack scanReserves: %w", err)
	}
	if len(outputs) == 0 {
		return nil, fmt.Errorf("scanReserves returned no outputs")
	}

	rawResults, ok := outputs[0].([]struct {
		PoolIndex    *big.Int `json:"poolIndex"`
		Success      bool     `json:"success"`
		Reserve0     *big.Int `json:"reserve0"`
		Reserve1     *big.Int `json:"reserve1"`
		SqrtPriceX96 *big.Int `json:"sqrtPriceX96"`
		Tick         *big.Int `json:"tick"`
		Liq          *big.Int `json:"liq"`
		DynamicFee   uint16   `json:"dynamicFee"`
		ReserveX     *big.Int `json:"reserveX"`
		ReserveY     *big.Int `json:"reserveY"`
		ActiveId     *big.Int `json:"activeId"`
		BinStep      uint16   `json:"binStep"`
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
			PoolIndex:    raw.PoolIndex.Uint64(),
			Success:      raw.Success,
			Reserve0:     safeBigInt(raw.Reserve0),
			Reserve1:     safeBigInt(raw.Reserve1),
			SqrtPriceX96: safeBigInt(raw.SqrtPriceX96),
			Tick:         tick,
			Liquidity:    safeBigInt(raw.Liq),
			DynamicFee:   raw.DynamicFee,
			ReserveX:     safeBigInt(raw.ReserveX),
			ReserveY:     safeBigInt(raw.ReserveY),
			ActiveId:     safeBigInt(raw.ActiveId),
			BinStep:      raw.BinStep,
			IsStable:     raw.DynamicFee == 1,
		}
	}
	return reserves, nil
}

// batchCallScanReserves sends multiple scanReserves eth_call requests in a single
// JSON-RPC batch via rpc.BatchCallContext(). This replaces N sequential HTTP
// round-trips with 1 batch request, dramatically reducing latency.
//
// indices are split into sub-chunks of 1000 (contract limit per call), then all
// sub-chunks are packed into one batch of up to batchSize elements. If there are
// more sub-chunks than batchSize, they're sent as parallel batches (3-4 max).
func (a *AvalancheOnchainExecutor) batchCallScanReserves(ctx context.Context, indices []uint64) ([]OnchainReserveData, error) {
	if len(indices) == 0 {
		return nil, nil
	}

	const contractBatchSize = 1000 // max pools per single scanReserves eth_call
	const rpcBatchSize = 50        // max eth_call elements per JSON-RPC batch

	// 1. Build sub-chunks of 1000 indices each, pack ABI call data for each
	type subChunk struct {
		indices []uint64
		data    []byte // ABI-encoded scanReserves(bigIndices) calldata
	}

	var chunks []subChunk
	for start := 0; start < len(indices); start += contractBatchSize {
		end := start + contractBatchSize
		if end > len(indices) {
			end = len(indices)
		}
		sub := indices[start:end]

		bigIndices := make([]*big.Int, len(sub))
		for i, idx := range sub {
			bigIndices[i] = new(big.Int).SetUint64(idx)
		}
		data, err := a.contractABI.Pack("scanReserves", bigIndices)
		if err != nil {
			return nil, fmt.Errorf("pack scanReserves chunk %d: %w", start/contractBatchSize, err)
		}
		chunks = append(chunks, subChunk{indices: sub, data: data})
	}

	// 2. Get raw RPC client for batch calls (prefers HTTP, protects WS subscriptions)
	rpcClient, err := a.evmClient.GetPool().GetRPCClient()
	if err != nil {
		// Fallback to single-call path if no raw RPC client available
		return a.callScanReserves(ctx, indices)
	}

	// 3. Split sub-chunks into RPC batches of rpcBatchSize elements each.
	//    Send batches in parallel (max 4 concurrent).
	type batchGroup struct {
		startIdx int
		elems    []ethrpc.BatchElem
		results  []hexutil.Bytes
	}

	var groups []batchGroup
	for i := 0; i < len(chunks); i += rpcBatchSize {
		end := i + rpcBatchSize
		if end > len(chunks) {
			end = len(chunks)
		}
		grpChunks := chunks[i:end]

		elems := make([]ethrpc.BatchElem, len(grpChunks))
		resultBufs := make([]hexutil.Bytes, len(grpChunks))

		contractAddr := a.contractAddr
		for j, ch := range grpChunks {
			resultBufs[j] = hexutil.Bytes{}
			elems[j] = ethrpc.BatchElem{
				Method: "eth_call",
				Args: []interface{}{
					map[string]interface{}{
						"to":   contractAddr.Hex(),
						"data": hexutil.Encode(ch.data),
					},
					"latest",
				},
				Result: &resultBufs[j],
			}
		}

		groups = append(groups, batchGroup{
			startIdx: i,
			elems:    elems,
			results:  resultBufs,
		})
	}

	// 4. Send batch groups in parallel (max 4 concurrent)
	g, _ := errgroup.WithContext(ctx)
	g.SetLimit(4)

	batchErrors := make([]error, len(groups))

	for gi := range groups {
		groupIdx := gi
		grp := &groups[groupIdx]

		g.Go(func() error {
			batchCtx, batchCancel := context.WithTimeout(ctx, 5*time.Second)
			defer batchCancel()

			if err := rpcClient.BatchCallContext(batchCtx, grp.elems); err != nil {
				batchErrors[groupIdx] = err
				logger.Debug("batch scanReserves RPC failed",
					logger.Int("group", groupIdx),
					logger.Int("elems", len(grp.elems)),
					logger.Err(err),
				)
			}
			return nil // never fail errgroup — partial results OK
		})
	}
	_ = g.Wait()

	// 5. Decode results from all batch groups
	var allReserves []OnchainReserveData
	var decodedOK, decodedFail int

	for gi, grp := range groups {
		if batchErrors[gi] != nil {
			decodedFail += len(grp.elems)
			continue // entire batch failed, skip
		}

		for j, elem := range grp.elems {
			if elem.Error != nil {
				decodedFail++
				continue // individual call failed
			}

			raw := grp.results[j]
			if len(raw) == 0 {
				decodedFail++
				continue
			}

			outputs, err := a.contractABI.Methods["scanReserves"].Outputs.Unpack([]byte(raw))
			if err != nil {
				decodedFail++
				continue
			}
			if len(outputs) == 0 {
				decodedFail++
				continue
			}

			rawResults, ok := outputs[0].([]struct {
				PoolIndex    *big.Int `json:"poolIndex"`
				Success      bool     `json:"success"`
				Reserve0     *big.Int `json:"reserve0"`
				Reserve1     *big.Int `json:"reserve1"`
				SqrtPriceX96 *big.Int `json:"sqrtPriceX96"`
				Tick         *big.Int `json:"tick"`
				Liq          *big.Int `json:"liq"`
				DynamicFee   uint16   `json:"dynamicFee"`
				ReserveX     *big.Int `json:"reserveX"`
				ReserveY     *big.Int `json:"reserveY"`
				ActiveId     *big.Int `json:"activeId"`
				BinStep      uint16   `json:"binStep"`
			})
			if !ok {
				decodedFail++
				continue
			}

			for _, r := range rawResults {
				var tick int32
				if r.Tick != nil {
					tick = int32(r.Tick.Int64())
				}
				allReserves = append(allReserves, OnchainReserveData{
					PoolIndex:    r.PoolIndex.Uint64(),
					Success:      r.Success,
					Reserve0:     safeBigInt(r.Reserve0),
					Reserve1:     safeBigInt(r.Reserve1),
					SqrtPriceX96: safeBigInt(r.SqrtPriceX96),
					Tick:         tick,
					Liquidity:    safeBigInt(r.Liq),
					DynamicFee:   r.DynamicFee,
					ReserveX:     safeBigInt(r.ReserveX),
					ReserveY:     safeBigInt(r.ReserveY),
					ActiveId:     safeBigInt(r.ActiveId),
					BinStep:      r.BinStep,
					IsStable:     r.DynamicFee == 1,
				})
			}
			decodedOK++
		}
	}

	if decodedFail > 0 {
		logger.Debug("batch scanReserves partial results",
			logger.Int("ok", decodedOK),
			logger.Int("failed", decodedFail),
			logger.Int("total_pools", len(indices)),
			logger.Int("reserves_returned", len(allReserves)),
		)
	}

	return allReserves, nil
}

// callExecuteSimulation performs a FREE eth_call to executeWithoutCheck on Avalanche.
// Unlike simulateRoute (which reads reserves without transfers), this performs
// the FULL execution path including flash loan, real token transfers, and swap calls.
// This catches fee-on-transfer tokens, paused contracts, blacklists, and any
// other on-chain state that simulateRoute would miss.
// Returns: (profit in flash token wei, error)
// callExecuteSimulation performs an eth_call executeWithoutCheck at the given block.
// If atBlock is nil, uses "latest". For consistency with graph reserves, pass the
// same block number that the reserves were read from (prevents phantom opportunities).
func (a *AvalancheOnchainExecutor) callExecuteSimulation(ctx context.Context, params ArbParamsInput, atBlock ...*big.Int) (*big.Int, error) {
	if len(params.Steps) == 0 {
		return nil, fmt.Errorf("no steps for simulation")
	}
	if params.FlashAmount == nil || params.FlashAmount.Sign() <= 0 {
		return nil, fmt.Errorf("invalid flash amount")
	}

	type abiSwapStep struct {
		PoolIndex    *big.Int `abi:"poolIndex"`
		ZeroForOne   bool     `abi:"zeroForOne"`
		AmountOutMin *big.Int `abi:"amountOutMin"`
	}
	type abiArbParams struct {
		FlashToken  common.Address `abi:"flashToken"`
		FlashAmount *big.Int       `abi:"flashAmount"`
		Steps       []abiSwapStep  `abi:"steps"`
		MinProfit   *big.Int       `abi:"minProfit"`
		Deadline    *big.Int       `abi:"deadline"`
		FlashSource uint8          `abi:"flashSource"`
	}

	abiSteps := make([]abiSwapStep, len(params.Steps))
	for i, s := range params.Steps {
		abiSteps[i] = abiSwapStep{
			PoolIndex:    safeBigInt(s.PoolIndex),
			ZeroForOne:   s.ZeroForOne,
			AmountOutMin: safeBigInt(s.AmountOutMin),
		}
	}

	abiP := abiArbParams{
		FlashToken:  params.FlashToken,
		FlashAmount: safeBigInt(params.FlashAmount),
		Steps:       abiSteps,
		MinProfit:   safeBigInt(params.MinProfit),
		Deadline:    safeBigInt(params.Deadline),
		FlashSource: params.FlashSource,
	}

	callData, err := a.contractABI.Pack("executeWithoutCheck", abiP)
	if err != nil {
		return nil, fmt.Errorf("pack executeWithoutCheck sim: %w", err)
	}

	// eth_call from wallet address (needed for Aave flash loan callback validation)
	wallet := a.evmClient.GetWallet()
	var from common.Address
	if wallet != nil {
		from = wallet.Address()
	}

	// Pin eth_call to a specific block for consistency with graph reserves.
	var blockNum *big.Int
	if len(atBlock) > 0 && atBlock[0] != nil {
		blockNum = atBlock[0]
	}
	simGas := gasLimitForHops(len(params.Steps))
	result, err := a.evmClient.CallContractAtBlock(ctx, ethereum.CallMsg{
		From: from,
		To:   &a.contractAddr,
		Data: callData,
		Gas:  simGas,
	}, blockNum)
	if err != nil {
		// Detailed diagnostics for revert root cause analysis
		poolIndices := make([]string, len(params.Steps))
		dirs := make([]string, len(params.Steps))
		for i, s := range params.Steps {
			if s.PoolIndex != nil {
				poolIndices[i] = s.PoolIndex.String()
			}
			if s.ZeroForOne {
				dirs[i] = "0→1"
			} else {
				dirs[i] = "1→0"
			}
		}
		logger.Warn("[SIM] eth_call executeWithoutCheck REVERTED",
			logger.String("flash_token", params.FlashToken.Hex()),
			logger.String("flash_amount", params.FlashAmount.String()),
			logger.Uint64("flash_source", uint64(params.FlashSource)),
			logger.Int("steps", len(params.Steps)),
			logger.String("pool_indices", strings.Join(poolIndices, ",")),
			logger.String("directions", strings.Join(dirs, ",")),
			logger.Err(err),
		)
		// Enrich error with revert data for proper reason parsing
		enriched := err
		if de, ok := err.(ethrpc.DataError); ok {
			if errData := de.ErrorData(); errData != nil {
				enriched = fmt.Errorf("%w, data: %v", err, errData)
			}
		}
		return nil, fmt.Errorf("eth_call executeWithoutCheck: %w", enriched)
	}

	// Parse actual profit from return data (contract returns uint256 profit)
	if len(result) >= 32 {
		profit := new(big.Int).SetBytes(result[:32])
		return profit, nil
	}
	return big.NewInt(0), nil
}

// callSimulateRoute performs a free eth_call to simulateRoute on Avalanche.
// DEPRECATED: Use callExecuteSimulation instead — it catches tax tokens.
// Kept for ternary search where we need amountOut for different flash amounts.
func (a *AvalancheOnchainExecutor) callSimulateRoute(ctx context.Context, steps []SwapStepParam, startAmount *big.Int) (*big.Int, error) {
	if len(steps) == 0 {
		return nil, fmt.Errorf("no steps for simulation")
	}
	if startAmount == nil || startAmount.Sign() <= 0 {
		return nil, fmt.Errorf("invalid start amount")
	}

	type abiSwapStep struct {
		PoolIndex    *big.Int `abi:"poolIndex"`
		ZeroForOne   bool     `abi:"zeroForOne"`
		AmountOutMin *big.Int `abi:"amountOutMin"`
	}

	abiSteps := make([]abiSwapStep, len(steps))
	for i, s := range steps {
		abiSteps[i] = abiSwapStep{
			PoolIndex:    safeBigInt(s.PoolIndex),
			ZeroForOne:   s.ZeroForOne,
			AmountOutMin: safeBigInt(s.AmountOutMin),
		}
	}

	data, err := a.contractABI.Pack("simulateRoute", abiSteps, startAmount)
	if err != nil {
		return nil, fmt.Errorf("pack simulateRoute: %w", err)
	}

	result, err := a.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &a.contractAddr,
		Data: data,
		Gas:  5_000_000,
	})
	if err != nil {
		return nil, fmt.Errorf("call simulateRoute: %w", err)
	}

	outputs, err := a.contractABI.Methods["simulateRoute"].Outputs.Unpack(result)
	if err != nil {
		return nil, fmt.Errorf("unpack simulateRoute: %w", err)
	}
	if len(outputs) == 0 {
		return nil, fmt.Errorf("simulateRoute returned no outputs")
	}

	expectedOutput, ok := outputs[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("simulateRoute output type assertion failed: got %T", outputs[0])
	}
	return expectedOutput, nil
}

//  TX TEMPLATE (background gas price refresh)

// refreshTxTemplate runs in a background goroutine and refreshes gas prices
// every 2 seconds (1 Avalanche block). This allows prefetchExecutionData to
// use cached gas values instead of making RPC calls on the hot path.
func (a *AvalancheOnchainExecutor) refreshTxTemplate(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			gasCtx, gasCancel := context.WithTimeout(ctx, 1*time.Second)
			baseFee, err := a.evmClient.GetBaseFee(gasCtx)
			gasCancel()
			if err != nil {
				continue
			}

			tipCtx, tipCancel := context.WithTimeout(ctx, 1*time.Second)
			gasTipCap, tipErr := a.evmClient.GetGasTipCap(tipCtx)
			tipCancel()
			if tipErr != nil {
				gasTipCap = big.NewInt(1_500_000_000) // 1.5 nAVAX fallback
			}

			// Enforce minimum 2 gwei tip (same as prefetchExecutionData)
			minTip := big.NewInt(2_000_000_000)
			if gasTipCap.Cmp(minTip) < 0 {
				gasTipCap = minTip
			}

			gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
			gasFeeCap.Add(gasFeeCap, gasTipCap)

			a.txTemplateMu.Lock()
			a.txTemplateData.gasFeeCap = gasFeeCap
			a.txTemplateData.gasTipCap = gasTipCap
			a.txTemplateData.chainID = a.evmClient.GetChainID()
			a.txTemplateData.contractAddr = a.contractAddr
			wallet := a.evmClient.GetWallet()
			if wallet != nil {
				a.txTemplateData.walletAddr = wallet.Address()
			}
			a.txTemplateReady = true
			a.txTemplateMu.Unlock()
		}
	}
}

//  PREFETCH + EXECUTE

// prefetchExecutionData fetches nonce, gas price, base fee, and tip cap.
// Uses cached TX template gas data when available (refreshed every 2s by
// refreshTxTemplate goroutine), eliminating 2 RPC calls on the hot path.
// Only the nonce comes from the local cache (already fast, no RPC after init).
func (a *AvalancheOnchainExecutor) prefetchExecutionData(ctx context.Context) *executionPrep {
	prep := &executionPrep{}

	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		prep.err = fmt.Errorf("wallet not configured")
		return prep
	}

	// 1. Nonce — use local cache (no RPC call unless first time or after resync)
	nonce, nonceErr := a.getLocalNonce(ctx)
	if nonceErr != nil {
		prep.err = fmt.Errorf("prefetch nonce (local): %w", nonceErr)
		return prep
	}
	prep.nonce = nonce

	// 2. Gas data — try TX template cache first (updated every 2s, zero RPC cost)
	a.txTemplateMu.RLock()
	templateReady := a.txTemplateReady
	if templateReady {
		// Use cached gas values — these are at most 2 seconds old
		prep.baseFee = new(big.Int).Div(
			new(big.Int).Sub(a.txTemplateData.gasFeeCap, a.txTemplateData.gasTipCap),
			big.NewInt(2),
		) // Reverse: baseFee = (gasFeeCap - gasTipCap) / 2
		prep.gasTipCap = new(big.Int).Set(a.txTemplateData.gasTipCap)
		prep.gasPrice = new(big.Int).Set(a.txTemplateData.gasFeeCap) // Use gasFeeCap as gasPrice fallback
	}
	a.txTemplateMu.RUnlock()

	if templateReady {
		return prep
	}

	// Template not ready yet (first few seconds after startup) — fall back to RPC
	var mu sync.Mutex
	var wg sync.WaitGroup

	wg.Add(2)

	// 2a. Gas price (fallback)
	go func() {
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				mu.Lock()
				if prep.err == nil {
					prep.err = fmt.Errorf("panic in gas price prefetch: %v", r)
				}
				mu.Unlock()
				logger.Error("prefetch gas price panic", logger.Any("recover", r))
			}
		}()
		gasPriceCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		defer cancel()
		gasPrice, err := a.evmClient.GetGasPrice(gasPriceCtx)
		mu.Lock()
		if err != nil && prep.err == nil {
			prep.err = fmt.Errorf("prefetch gas price: %w", err)
		} else if err == nil {
			prep.gasPrice = gasPrice
		}
		mu.Unlock()
	}()

	// 2b. BaseFee + TipCap (fallback)
	go func() {
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				mu.Lock()
				if prep.err == nil {
					prep.err = fmt.Errorf("panic in base fee prefetch: %v", r)
				}
				mu.Unlock()
				logger.Error("prefetch base fee panic", logger.Any("recover", r))
			}
		}()
		baseFeeCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		defer cancel()
		baseFee, err := a.evmClient.GetBaseFee(baseFeeCtx)
		if err == nil && baseFee != nil {
			mu.Lock()
			prep.baseFee = baseFee
			mu.Unlock()

			tipCapCtx, tipCancel := context.WithTimeout(ctx, 1*time.Second)
			defer tipCancel()
			tipCap, tipErr := a.evmClient.GetGasTipCap(tipCapCtx)
			mu.Lock()
			// Avalanche node returns 1000 wei (0.000001 gwei) as suggested tip —
			// this is the base minimum, zero priority. For MEV/arb we need higher tip
			// to beat other bots into the block. Enforce minimum 2 gwei.
			minTip := big.NewInt(2_000_000_000) // 2 gwei floor
			if tipErr != nil || tipCap == nil || tipCap.Cmp(minTip) < 0 {
				prep.gasTipCap = minTip
			} else {
				prep.gasTipCap = tipCap
			}
			mu.Unlock()
		}
	}()

	wg.Wait()
	return prep
}

// sendExecuteWithPrefetch builds and sends a transaction on Avalanche using pre-fetched data.
// Standard eth_sendRawTransaction (L1, no sequencer preconfirmation).
func (a *AvalancheOnchainExecutor) sendExecuteWithPrefetch(ctx context.Context, params ArbParamsInput, prep *executionPrep) (common.Hash, *big.Int, uint64, error) {
	if prep.err != nil {
		return common.Hash{}, nil, 0, fmt.Errorf("execution prep failed: %w", prep.err)
	}

	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return common.Hash{}, nil, 0, fmt.Errorf("avalanche wallet not configured")
	}

	type abiSwapStep struct {
		PoolIndex    *big.Int `abi:"poolIndex"`
		ZeroForOne   bool     `abi:"zeroForOne"`
		AmountOutMin *big.Int `abi:"amountOutMin"`
	}
	type abiArbParams struct {
		FlashToken  common.Address `abi:"flashToken"`
		FlashAmount *big.Int       `abi:"flashAmount"`
		Steps       []abiSwapStep  `abi:"steps"`
		MinProfit   *big.Int       `abi:"minProfit"`
		Deadline    *big.Int       `abi:"deadline"`
		FlashSource uint8          `abi:"flashSource"`
	}

	abiSteps := make([]abiSwapStep, len(params.Steps))
	for i, s := range params.Steps {
		abiSteps[i] = abiSwapStep{
			PoolIndex:    safeBigInt(s.PoolIndex),
			ZeroForOne:   s.ZeroForOne,
			AmountOutMin: safeBigInt(s.AmountOutMin),
		}
	}

	abiP := abiArbParams{
		FlashToken:  params.FlashToken,
		FlashAmount: safeBigInt(params.FlashAmount),
		Steps:       abiSteps,
		MinProfit:   safeBigInt(params.MinProfit),
		Deadline:    safeBigInt(params.Deadline),
		FlashSource: params.FlashSource,
	}

	callData, err := a.contractABI.Pack("executeWithoutCheck", abiP)
	if err != nil {
		return common.Hash{}, nil, 0, fmt.Errorf("pack executeWithoutCheck: %w", err)
	}

	gasLimit := gasLimitForHops(len(params.Steps))

	// Dynamic gas price check: instead of a hard limit, allow sending if
	// expected_profit > gas_cost * 2. This adapts to network conditions.
	// Only reject if gas is truly unreasonable (>1000 gwei = emergency/spam).
	if prep.gasPrice != nil && a.maxGasPrice.Sign() > 0 && prep.gasPrice.Cmp(a.maxGasPrice) > 0 {
		return common.Hash{}, nil, 0, fmt.Errorf("gas price %s exceeds absolute max %s",
			prep.gasPrice.String(), a.maxGasPrice.String())
	}

	// (hardened): Check wallet balance covers gas cost (verify balance before tx).
	// If balance check fails, abort -- sending tx without balance verification risks stuck nonce.
	balanceCtx, balanceCancel := context.WithTimeout(ctx, 2*time.Second)
	balance, balanceErr := a.evmClient.GetBalance(balanceCtx, wallet.Address())
	balanceCancel()
	if balanceErr != nil {
		return common.Hash{}, nil, 0, fmt.Errorf("check AVAX balance before tx: %w", balanceErr)
	}
	{
		// Determine effective gas price for cost calculation
		effectiveGasPrice := prep.gasPrice
		if prep.baseFee != nil {
			// EIP-1559: gasFeeCap = 2 * baseFee + tip
			gasTipCap := prep.gasTipCap
			if gasTipCap == nil {
				gasTipCap = big.NewInt(30_000_000_000)
			}
			effectiveGasPrice = new(big.Int).Mul(prep.baseFee, big.NewInt(2))
			effectiveGasPrice.Add(effectiveGasPrice, gasTipCap)
		}
		if effectiveGasPrice != nil {
			gasLimitBig := new(big.Int).SetUint64(gasLimit)
			gasCost := new(big.Int).Mul(gasLimitBig, effectiveGasPrice)
			if balance.Cmp(gasCost) < 0 {
				return common.Hash{}, nil, 0, fmt.Errorf("insufficient AVAX for gas: have %s, need %s",
					balance.String(), gasCost.String())
			}
		}
	}

	var signedTx *types.Transaction

	if prep.baseFee != nil {
		// EIP-1559 transaction (preferred on Avalanche)
		gasTipCap := prep.gasTipCap
		if gasTipCap == nil {
			gasTipCap = big.NewInt(30_000_000_000) // 30 gwei — competitive tip for fast inclusion
		}
		// gasFeeCap = 2 * baseFee + gasTipCap
		gasFeeCap := new(big.Int).Mul(prep.baseFee, big.NewInt(2))
		gasFeeCap.Add(gasFeeCap, gasTipCap)

		// Cap gasFeeCap at maxGasPrice to prevent overspending on gas
		if a.maxGasPrice.Sign() > 0 && gasFeeCap.Cmp(a.maxGasPrice) > 0 {
			gasFeeCap = new(big.Int).Set(a.maxGasPrice)
			// Ensure gasFeeCap >= gasTipCap (EIP-1559 requirement)
			if gasFeeCap.Cmp(gasTipCap) < 0 {
				return common.Hash{}, nil, 0, fmt.Errorf("maxGasPrice %s too low for tip %s",
					a.maxGasPrice.String(), gasTipCap.String())
			}
		}

		tx := types.NewTx(&types.DynamicFeeTx{
			ChainID:   a.evmClient.GetChainID(),
			Nonce:     prep.nonce,
			GasTipCap: gasTipCap,
			GasFeeCap: gasFeeCap,
			Gas:       gasLimit,
			To:        &a.contractAddr,
			Value:     big.NewInt(0),
			Data:      callData,
		})

		signedTx, err = wallet.SignTransaction(tx)
		if err != nil {
			return common.Hash{}, nil, 0, fmt.Errorf("sign EIP-1559 tx: %w", err)
		}
	} else {
		// Legacy transaction fallback
		gp := prep.gasPrice
		if gp == nil {
			gp = big.NewInt(25_000_000_000) // 25 gwei Avalanche default
		}
		adjustedGas := new(big.Int).Mul(gp, big.NewInt(110))
		adjustedGas.Div(adjustedGas, big.NewInt(100))

		// Cap legacy gas price at maxGasPrice after 10% bump.
		// Without this check, a gas price just below maxGasPrice gets bumped above it.
		if a.maxGasPrice.Sign() > 0 && adjustedGas.Cmp(a.maxGasPrice) > 0 {
			adjustedGas = new(big.Int).Set(a.maxGasPrice)
		}

		tx := types.NewTx(&types.LegacyTx{
			Nonce:    prep.nonce,
			GasPrice: adjustedGas,
			Gas:      gasLimit,
			To:       &a.contractAddr,
			Value:    big.NewInt(0),
			Data:     callData,
		})

		signedTx, err = wallet.SignTransaction(tx)
		if err != nil {
			return common.Hash{}, nil, 0, fmt.Errorf("sign legacy tx: %w", err)
		}
	}

	// Standard eth_sendRawTransaction (L1, no sequencer preconfirmation)
	txHash, err := a.evmClient.SendTransaction(ctx, signedTx)
	if err != nil {
		return common.Hash{}, nil, 0, fmt.Errorf("send executeWithoutCheck tx: %w", err)
	}

	logger.Info("Avalanche executeWithoutCheck tx submitted",
		logger.String("tx_hash", txHash.Hex()),
		logger.Uint64("nonce", prep.nonce),
		logger.Uint64("gas_limit", gasLimit),
	)

	// MEV Zone dual-submit: also send as a bundle for priority block inclusion.
	// Fire-and-forget — MEV Zone is a bonus, not a replacement for the primary TX path.
	if a.mevZoneClient != nil {
		rawTxBytes, marshalErr := signedTx.MarshalBinary()
		if marshalErr == nil {
			rawTxHex := hexutil.Encode(rawTxBytes)
			targetBlock := a.lastBlock.Load() + 1
			// Use timeout context to prevent goroutine leak on network hang
			go func() {
				mevCtx, mevCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer mevCancel()
				a.mevZoneClient.SendBundle(mevCtx, rawTxHex, targetBlock)
			}()
		}
	}

	// Wait for confirmation (L1 ~2s blocks)
	receipt, err := a.waitForReceipt(ctx, txHash)
	if err != nil {
		return txHash, nil, 0, fmt.Errorf("tx not confirmed: %w", err)
	}

	if receipt.Status == 0 {
		return txHash, nil, receipt.GasUsed, fmt.Errorf("tx reverted (block %d, gas used %d)",
			receipt.BlockNumber.Uint64(), receipt.GasUsed)
	}

	profit, parseErr := a.parseTradeExecutedEvent(receipt)
	if parseErr != nil {
		logger.Warn("Could not parse TradeExecuted event, tx succeeded but profit unknown",
			logger.String("tx_hash", txHash.Hex()),
			logger.Err(parseErr),
		)
		return txHash, big.NewInt(0), receipt.GasUsed, nil
	}

	return txHash, profit, receipt.GasUsed, nil
}

//  FIRE-AND-FORGET EXECUTION (non-blocking TX send + background receipt tracking)

// getLocalNonce returns the locally tracked nonce, initializing from RPC if needed.
// This avoids the ~50-100ms PendingNonceAt() RPC call on every TX.
func (a *AvalancheOnchainExecutor) getLocalNonce(ctx context.Context) (uint64, error) {
	a.localNonceMu.Lock()
	defer a.localNonceMu.Unlock()

	if a.localNonceValid {
		return a.localNonceValue, nil
	}

	// First call: initialize from RPC
	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return 0, fmt.Errorf("wallet not configured")
	}

	nonceCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	nonce, err := a.evmClient.GetPendingNonce(nonceCtx, wallet.Address())
	if err != nil {
		return 0, fmt.Errorf("init local nonce from RPC: %w", err)
	}

	a.localNonceValue = nonce
	a.localNonceValid = true
	logger.Info("[NONCE] local nonce initialized from RPC",
		logger.Uint64("nonce", nonce),
	)
	return nonce, nil
}

// incrementLocalNonce bumps the local nonce after a successful send.
func (a *AvalancheOnchainExecutor) incrementLocalNonce() {
	a.localNonceMu.Lock()
	a.localNonceValue++
	a.localNonceMu.Unlock()
}

// resyncLocalNonce forces re-fetch of nonce from RPC (e.g. after error).
func (a *AvalancheOnchainExecutor) resyncLocalNonce(ctx context.Context) {
	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return
	}

	nonceCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	nonce, err := a.evmClient.GetPendingNonce(nonceCtx, wallet.Address())
	if err != nil {
		logger.Warn("[NONCE] resync failed, invalidating local nonce", logger.Err(err))
		a.localNonceMu.Lock()
		a.localNonceValid = false
		a.localNonceMu.Unlock()
		return
	}

	a.localNonceMu.Lock()
	old := a.localNonceValue
	a.localNonceValue = nonce
	a.localNonceValid = true
	a.localNonceMu.Unlock()

	logger.Info("[NONCE] resynced from RPC",
		logger.Uint64("old", old),
		logger.Uint64("new", nonce),
	)
}

// isPendingTxActive checks if there is a pending TX that hasn't been confirmed yet.
// Returns true if we should skip sending a new TX.
func (a *AvalancheOnchainExecutor) isPendingTxActive(currentBlock uint64) bool {
	a.pendingTxMu.Lock()
	defer a.pendingTxMu.Unlock()

	if !a.pendingTxActive {
		return false
	}

	// If pending TX is older than 15 blocks (~30s), consider it stuck and allow new TX.
	// The old TX will either confirm or be replaced by the new one (higher nonce).
	if currentBlock > a.pendingTxBlock+15 {
		logger.Warn("[PENDING-TX] stuck for 15+ blocks, clearing",
			logger.String("tx_hash", a.pendingTxHash.Hex()),
			logger.Uint64("sent_block", a.pendingTxBlock),
			logger.Uint64("current_block", currentBlock),
			logger.String("route", a.pendingTxRoute),
		)
		a.pendingTxActive = false
		// Resync nonce since the stuck TX may or may not have been mined
		go a.resyncLocalNonce(a.ctx)
		return false
	}

	return true
}

// sendTxFireAndForget builds, signs, and sends the TX immediately without waiting for receipt.
// Returns the TX hash and error. Receipt is tracked by a background goroutine.
func (a *AvalancheOnchainExecutor) sendTxFireAndForget(
	ctx context.Context,
	params ArbParamsInput,
	blockNum uint64,
	opp *AvalancheOpportunity,
	flashSource uint8,
	graph *AvalancheGraph,
) (common.Hash, error) {
	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return common.Hash{}, fmt.Errorf("wallet not configured")
	}

	// Get local nonce (no RPC call if already initialized)
	nonce, err := a.getLocalNonce(ctx)
	if err != nil {
		return common.Hash{}, fmt.Errorf("get nonce: %w", err)
	}

	// Fetch gas params in parallel (baseFee + tipCap + gasPrice)
	var baseFee, gasPrice, gasTipCap *big.Int
	{
		var mu sync.Mutex
		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			gpCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			gp, err := a.evmClient.GetGasPrice(gpCtx)
			mu.Lock()
			if err == nil {
				gasPrice = gp
			}
			mu.Unlock()
		}()

		go func() {
			defer wg.Done()
			bfCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			bf, err := a.evmClient.GetBaseFee(bfCtx)
			if err == nil && bf != nil {
				mu.Lock()
				baseFee = bf
				mu.Unlock()

				tipCtx, tipCancel := context.WithTimeout(ctx, 500*time.Millisecond)
				defer tipCancel()
				tip, tipErr := a.evmClient.GetGasTipCap(tipCtx)
				minTip := big.NewInt(2_000_000_000) // 2 gwei floor
				mu.Lock()
				if tipErr != nil || tip == nil || tip.Cmp(minTip) < 0 {
					gasTipCap = minTip
				} else {
					gasTipCap = tip
				}
				mu.Unlock()
			}
		}()

		wg.Wait()
	}

	// Build TX calldata
	type abiSwapStep struct {
		PoolIndex    *big.Int `abi:"poolIndex"`
		ZeroForOne   bool     `abi:"zeroForOne"`
		AmountOutMin *big.Int `abi:"amountOutMin"`
	}
	type abiArbParams struct {
		FlashToken  common.Address `abi:"flashToken"`
		FlashAmount *big.Int       `abi:"flashAmount"`
		Steps       []abiSwapStep  `abi:"steps"`
		MinProfit   *big.Int       `abi:"minProfit"`
		Deadline    *big.Int       `abi:"deadline"`
		FlashSource uint8          `abi:"flashSource"`
	}

	abiSteps := make([]abiSwapStep, len(params.Steps))
	for i, s := range params.Steps {
		abiSteps[i] = abiSwapStep{
			PoolIndex:    safeBigInt(s.PoolIndex),
			ZeroForOne:   s.ZeroForOne,
			AmountOutMin: safeBigInt(s.AmountOutMin),
		}
	}

	abiP := abiArbParams{
		FlashToken:  params.FlashToken,
		FlashAmount: safeBigInt(params.FlashAmount),
		Steps:       abiSteps,
		MinProfit:   safeBigInt(params.MinProfit),
		Deadline:    safeBigInt(params.Deadline),
		FlashSource: params.FlashSource,
	}

	callData, err := a.contractABI.Pack("executeWithoutCheck", abiP)
	if err != nil {
		return common.Hash{}, fmt.Errorf("pack executeWithoutCheck: %w", err)
	}

	gasLimit := gasLimitForHops(len(params.Steps))

	// Profit sanity check: reject phantom opportunities with unrealistic profits.
	// Real Avalanche arb profits are $0.01-$100. Anything above $10K is a simulation bug.
	maxRealisticProfitUSD := decimal.NewFromInt(10_000)
	if opp.ProfitUSD.GreaterThan(maxRealisticProfitUSD) {
		logger.Warn("[FIRE-AND-FORGET] PHANTOM: profit too high, aborting",
			logger.String("route", opp.Route),
			logger.String("profit_usd", opp.ProfitUSD.StringFixed(4)),
			logger.String("max_realistic", maxRealisticProfitUSD.String()),
		)
		a.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "blacklisted",
			Chain:     "avalanche",
			Route:     opp.Route,
			ProfitUSD: opp.ProfitUSD.StringFixed(2),
			Reason:    "phantom_profit",
			BlockNum:  blockNum,
			Pipeline:  "block_scan",
		})
		emitEval(a.onchainEvalCh, OnchainEvalEvent{
			Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
			Route: opp.Route, Status: "phantom", BlockNum: blockNum,
			Reason: "phantom_profit", GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
			Pipeline: "block_scan",
		})
		return common.Hash{}, fmt.Errorf("phantom profit $%s > $%s", opp.ProfitUSD.StringFixed(2), maxRealisticProfitUSD.String())
	}

	// eth_call PREFLIGHT: simulate the TX on-chain to verify it won't revert.
	// This costs 0 gas and prevents wasting real gas on phantom opportunities.
	{
		preflightCtx, preflightCancel := context.WithTimeout(ctx, 2*time.Second)
		defer preflightCancel()
		msg := ethereum.CallMsg{
			From: wallet.Address(),
			To:   &a.contractAddr,
			Gas:  gasLimit,
			Data: callData,
		}
		_, preflightErr := a.evmClient.CallContract(preflightCtx, msg)
		if preflightErr != nil {
			// Build pool indices and directions for diagnostics
			poolIndices := make([]string, len(params.Steps))
			directions := make([]string, len(params.Steps))
			for i, s := range params.Steps {
				if s.PoolIndex != nil {
					poolIndices[i] = s.PoolIndex.String()
				} else {
					poolIndices[i] = "nil"
				}
				if s.ZeroForOne {
					directions[i] = "0→1"
				} else {
					directions[i] = "1→0"
				}
			}
			logger.Warn("[FIRE-AND-FORGET] eth_call preflight REVERTED, aborting TX",
				logger.String("route", opp.Route),
				logger.String("profit_usd", opp.ProfitUSD.StringFixed(4)),
				logger.String("flash_token", params.FlashToken.Hex()),
				logger.String("flash_amount", params.FlashAmount.String()),
				logger.Uint64("flash_source", uint64(params.FlashSource)),
				logger.Int("steps", len(params.Steps)),
				logger.String("pool_indices", strings.Join(poolIndices, ",")),
				logger.String("directions", strings.Join(directions, ",")),
				logger.Uint64("gas_limit", gasLimit),
				logger.Err(preflightErr),
			)
			return common.Hash{}, fmt.Errorf("eth_call preflight reverted: %w", preflightErr)
		}
		logger.Info("[FIRE-AND-FORGET] eth_call preflight OK",
			logger.String("route", opp.Route),
			logger.String("profit_usd", opp.ProfitUSD.StringFixed(4)),
			logger.String("flash_amount", params.FlashAmount.String()),
			logger.Uint64("flash_source", uint64(params.FlashSource)),
		)
	}

	// Gas price sanity check
	if gasPrice != nil && a.maxGasPrice.Sign() > 0 && gasPrice.Cmp(a.maxGasPrice) > 0 {
		return common.Hash{}, fmt.Errorf("gas price %s exceeds max %s", gasPrice.String(), a.maxGasPrice.String())
	}

	// Balance check
	balCtx, balCancel := context.WithTimeout(ctx, 1*time.Second)
	balance, balErr := a.evmClient.GetBalance(balCtx, wallet.Address())
	balCancel()
	if balErr != nil {
		return common.Hash{}, fmt.Errorf("check AVAX balance: %w", balErr)
	}
	{
		effectiveGP := gasPrice
		if baseFee != nil {
			tc := gasTipCap
			if tc == nil {
				tc = big.NewInt(2_000_000_000)
			}
			effectiveGP = new(big.Int).Mul(baseFee, big.NewInt(2))
			effectiveGP.Add(effectiveGP, tc)
		}
		if effectiveGP != nil {
			gasCost := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), effectiveGP)
			if balance.Cmp(gasCost) < 0 {
				return common.Hash{}, fmt.Errorf("insufficient AVAX: have %s, need %s", balance.String(), gasCost.String())
			}
		}
	}

	// Sign TX
	var signedTx *types.Transaction
	if baseFee != nil {
		tc := gasTipCap
		if tc == nil {
			tc = big.NewInt(2_000_000_000)
		}
		gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
		gasFeeCap.Add(gasFeeCap, tc)
		if a.maxGasPrice.Sign() > 0 && gasFeeCap.Cmp(a.maxGasPrice) > 0 {
			gasFeeCap = new(big.Int).Set(a.maxGasPrice)
			if gasFeeCap.Cmp(tc) < 0 {
				return common.Hash{}, fmt.Errorf("maxGasPrice %s < tipCap %s", a.maxGasPrice.String(), tc.String())
			}
		}

		tx := types.NewTx(&types.DynamicFeeTx{
			ChainID:   a.evmClient.GetChainID(),
			Nonce:     nonce,
			GasTipCap: tc,
			GasFeeCap: gasFeeCap,
			Gas:       gasLimit,
			To:        &a.contractAddr,
			Value:     big.NewInt(0),
			Data:      callData,
		})
		signedTx, err = wallet.SignTransaction(tx)
	} else {
		gp := gasPrice
		if gp == nil {
			gp = big.NewInt(25_000_000_000)
		}
		adjustedGas := new(big.Int).Mul(gp, big.NewInt(110))
		adjustedGas.Div(adjustedGas, big.NewInt(100))
		if a.maxGasPrice.Sign() > 0 && adjustedGas.Cmp(a.maxGasPrice) > 0 {
			adjustedGas = new(big.Int).Set(a.maxGasPrice)
		}

		tx := types.NewTx(&types.LegacyTx{
			Nonce:    nonce,
			GasPrice: adjustedGas,
			Gas:      gasLimit,
			To:       &a.contractAddr,
			Value:    big.NewInt(0),
			Data:     callData,
		})
		signedTx, err = wallet.SignTransaction(tx)
	}
	if err != nil {
		return common.Hash{}, fmt.Errorf("sign tx: %w", err)
	}

	// SEND! (no waiting for receipt)
	sendCtx, sendCancel := context.WithTimeout(ctx, 3*time.Second)
	txHash, sendErr := a.evmClient.SendTransaction(sendCtx, signedTx)
	sendCancel()
	if sendErr != nil {
		// Nonce conflict or other send error — resync nonce
		if strings.Contains(sendErr.Error(), "nonce") || strings.Contains(sendErr.Error(), "already known") || strings.Contains(sendErr.Error(), "replacement") {
			go a.resyncLocalNonce(a.ctx)
		}
		return common.Hash{}, fmt.Errorf("send tx: %w", sendErr)
	}

	// TX sent! Increment local nonce for next TX
	a.incrementLocalNonce()

	// Mark pending TX
	a.pendingTxMu.Lock()
	a.pendingTxActive = true
	a.pendingTxHash = txHash
	a.pendingTxNonce = nonce
	a.pendingTxBlock = blockNum
	a.pendingTxSentAt = time.Now()
	a.pendingTxRoute = opp.Route
	a.pendingTxProfitUSD = opp.ProfitUSD.StringFixed(4)
	a.pendingTxMu.Unlock()

	logger.Info("[FIRE-AND-FORGET] TX sent, not waiting for receipt",
		logger.String("tx_hash", txHash.Hex()),
		logger.Uint64("nonce", nonce),
		logger.Uint64("block", blockNum),
		logger.String("route", opp.Route),
		logger.String("profit_usd", opp.ProfitUSD.StringFixed(4)),
	)

	// Monitor event: tx_sent
	a.monitorEvents.Add(MonitorEvent{
		Time:      time.Now().UTC().Format(time.RFC3339Nano),
		Type:      "tx_sent",
		Chain:     "avalanche",
		Route:     opp.Route,
		ProfitUSD: opp.ProfitUSD.StringFixed(2),
		BlockNum:  blockNum,
		TxHash:    txHash.Hex(),
		Hops:      len(opp.Steps),
		Pipeline:  "block_scan",
	})
	emitEval(a.onchainEvalCh, OnchainEvalEvent{
		Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
		Route: opp.Route, Status: "tx_sent", BlockNum: blockNum,
		Reason: txHash.Hex(), GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
		Pipeline: "block_scan",
	})

	// Start background receipt tracker
	go a.trackPendingTxReceipt(txHash, nonce, blockNum, opp, flashSource, graph)

	return txHash, nil
}

// trackPendingTxReceipt monitors a sent TX in the background.
// Updates stats on success/failure, clears the pending TX flag.
func (a *AvalancheOnchainExecutor) trackPendingTxReceipt(
	txHash common.Hash,
	nonce uint64,
	sentBlock uint64,
	opp *AvalancheOpportunity,
	flashSource uint8,
	graph *AvalancheGraph,
) {
	const pollInterval = 500 * time.Millisecond
	const maxWait = 30 * time.Second

	ctx, cancel := context.WithTimeout(a.ctx, maxWait)
	defer cancel()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	startTime := time.Now()
	var consecutiveErrors int

	for {
		select {
		case <-ctx.Done():
			// Timeout — TX is stuck or very slow
			a.pendingTxMu.Lock()
			if a.pendingTxHash == txHash {
				a.pendingTxActive = false
			}
			a.pendingTxMu.Unlock()

			logger.Warn("[PENDING-TX] receipt timeout, clearing pending",
				logger.String("tx_hash", txHash.Hex()),
				logger.Uint64("nonce", nonce),
				logger.Uint64("sent_block", sentBlock),
				logger.String("waited", time.Since(startTime).String()),
			)
			// Resync nonce since we don't know if TX was mined
			a.resyncLocalNonce(a.ctx)
			return

		case <-ticker.C:
			receiptCtx, receiptCancel := context.WithTimeout(a.ctx, 3*time.Second)
			receipt, err := a.evmClient.GetTransactionReceipt(receiptCtx, txHash.Hex())
			receiptCancel()

			if err != nil {
				if strings.Contains(err.Error(), "not found") {
					consecutiveErrors = 0
					continue // TX pending, keep waiting
				}
				consecutiveErrors++
				if consecutiveErrors >= 5 {
					a.pendingTxMu.Lock()
					if a.pendingTxHash == txHash {
						a.pendingTxActive = false
					}
					a.pendingTxMu.Unlock()
					logger.Warn("[PENDING-TX] too many receipt errors, clearing",
						logger.String("tx_hash", txHash.Hex()),
						logger.Err(err),
					)
					a.resyncLocalNonce(a.ctx)
					return
				}
				continue
			}

			if receipt == nil {
				continue
			}

			// TX confirmed!
			execDuration := time.Since(startTime)
			confirmBlock := uint64(0)
			if receipt.BlockNumber != nil {
				confirmBlock = receipt.BlockNumber.Uint64()
			}

			// Clear pending flag
			a.pendingTxMu.Lock()
			if a.pendingTxHash == txHash {
				a.pendingTxActive = false
			}
			a.pendingTxMu.Unlock()

			if receipt.Status == 0 {
				// TX reverted
				a.writeDebug(DebugLogEntry{
					Block: sentBlock, Event: "exec_fail_bg", Route: opp.Route,
					FlashSource: flashSource, ProfitUSD: opp.ProfitUSD.StringFixed(6),
					TxHash:  txHash.Hex(),
					Success: false, Error: fmt.Sprintf("reverted at block %d (gas %d, +%d blocks, %s)",
						confirmBlock, receipt.GasUsed, confirmBlock-sentBlock, execDuration.String()),
					Duration: execDuration.String(),
				})
				logger.Warn("[PENDING-TX] REVERTED",
					logger.String("tx_hash", txHash.Hex()),
					logger.Uint64("sent_block", sentBlock),
					logger.Uint64("confirm_block", confirmBlock),
					logger.Uint64("blocks_delay", confirmBlock-sentBlock),
					logger.Uint64("gas_used", receipt.GasUsed),
					logger.String("route", opp.Route),
					logger.String("duration", execDuration.String()),
				)
				metrics.Get().ExecutionsFailed.WithLabelValues("avalanche", "onchain_revert").Inc()
				a.cbRecordFail()                  // circuit breaker on revert
				a.recordCompetitionOutcome(false) // track loss (bg)
				rk := routeSignature(opp.Steps)
				markRouteFailedEntry(a.failedRoutes, &a.failedRoutesMu, rk, sentBlock, "tx_fail")
				a.trackGasFailure(opp, "reverted")
				a.trackPoolExecFailure(opp, sentBlock)
				return
			}

			// TX succeeded!
			profit, parseErr := a.parseTradeExecutedEvent(receipt)
			if parseErr != nil {
				logger.Warn("[PENDING-TX] SUCCESS but profit parse failed",
					logger.String("tx_hash", txHash.Hex()),
					logger.Err(parseErr),
				)
				profit = big.NewInt(0)
			}

			a.cbRecordSuccess()              // circuit breaker reset on success
			a.recordCompetitionOutcome(true) // track win (bg)
			a.resetPoolExecFailure(opp)
			a.writeDebug(DebugLogEntry{
				Block: sentBlock, Event: "exec_ok_bg", Route: opp.Route,
				FlashSource: flashSource, ProfitUSD: opp.ProfitUSD.StringFixed(6),
				TxHash: txHash.Hex(), ProfitWei: bigIntToString(profit),
				Success: true, Duration: execDuration.String(),
			})

			a.totalExecuted.Add(1)
			if profit != nil {
				a.totalProfitMu.Lock()
				a.totalProfit.Add(a.totalProfit, profit)
				a.totalProfitMu.Unlock()
			}

			logger.Info("[PENDING-TX] SUCCESS",
				logger.String("tx_hash", txHash.Hex()),
				logger.Uint64("sent_block", sentBlock),
				logger.Uint64("confirm_block", confirmBlock),
				logger.Uint64("blocks_delay", confirmBlock-sentBlock),
				logger.String("profit_wei", bigIntToString(profit)),
				logger.String("profit_usd", opp.ProfitUSD.String()),
				logger.String("route", opp.Route),
				logger.String("duration", execDuration.String()),
			)

			metrics.Get().ExecutionsSuccessful.WithLabelValues("avalanche").Inc()
			a.notifyBrainOfTrade(opp, txHash, profit, sentBlock)
			a.publishExecutionResult(opp, txHash, profit, sentBlock, flashSource)
			return
		}
	}
}

//  AVAX-001 CIRCUIT BREAKER

// cbRecordFail records an on-chain TX revert. If consecutive failures reach the
// configured max (default 5), the circuit breaker opens for 5 minutes.
func (a *AvalancheOnchainExecutor) cbRecordFail() {
	a.cbMu.Lock()
	defer a.cbMu.Unlock()
	a.cbConsecutiveFails++

	cbMax := 5 // default
	cbPause := 5 * time.Minute
	if a.executor != nil && a.executor.config != nil && a.executor.config.ExecutionLoop.CircuitBreakerMax > 0 {
		cbMax = a.executor.config.ExecutionLoop.CircuitBreakerMax
	}
	if a.executor != nil && a.executor.config != nil && a.executor.config.ExecutionLoop.CircuitBreakerPause > 0 {
		cbPause = a.executor.config.ExecutionLoop.CircuitBreakerPause
	}

	if a.cbConsecutiveFails >= cbMax {
		a.cbPauseUntil = time.Now().Add(cbPause)
		logger.Warn("[AVAX] Circuit breaker TRIPPED — pausing execution",
			logger.Int("consecutive_fails", a.cbConsecutiveFails),
			logger.String("pause_until", a.cbPauseUntil.Format(time.RFC3339)),
			logger.String("pause_duration", cbPause.String()),
		)
		a.cbConsecutiveFails = 0 // reset — next fails accumulate from zero after pause
	}
}

// cbRecordSuccess resets the consecutive failure counter on a successful on-chain TX.
func (a *AvalancheOnchainExecutor) cbRecordSuccess() {
	a.cbMu.Lock()
	defer a.cbMu.Unlock()
	a.cbConsecutiveFails = 0
}

// cbIsOpen returns true if the circuit breaker is currently open (paused).
func (a *AvalancheOnchainExecutor) cbIsOpen() bool {
	a.cbMu.Lock()
	defer a.cbMu.Unlock()
	if time.Now().Before(a.cbPauseUntil) {
		return true
	}
	// If pause expired, reset failure counter to allow fresh attempts
	if a.cbConsecutiveFails > 0 && !a.cbPauseUntil.IsZero() && time.Now().After(a.cbPauseUntil) {
		a.cbConsecutiveFails = 0
		a.cbPauseUntil = time.Time{}
	}
	return false
}

// validateV3Steps checks V3/Algebra steps using the on-chain QuoterV2 for accurate output.
// Returns (adjustedSteps, nil) if all V3 steps are valid, or (nil, err) if any step gives 0.
// V2/LB steps are left unchanged. This catches the single-tick overestimation bug.
func (a *AvalancheOnchainExecutor) validateV3Steps(ctx context.Context, steps []SwapStepParam, flashAmount *big.Int) ([]SwapStepParam, error) {
	// Build map by PoolIndex (same pattern as scanAndExecute lines 1614-1632)
	// to avoid broken slice-index lookup when pool indices have gaps.
	a.poolsMu.RLock()
	poolsMap := make(map[uint64]*OnchainPoolInfo, len(a.pools))
	for i := range a.pools {
		p := a.pools[i]
		poolsMap[p.Index] = &p
	}
	a.poolsMu.RUnlock()

	a.reservesMu.RLock()
	reservesMap := make(map[uint64]*OnchainReserveData, len(a.reserves))
	for i := range a.reserves {
		r := a.reserves[i]
		reservesMap[r.PoolIndex] = &r
	}
	a.reservesMu.RUnlock()

	// QuoterV2.quoteExactInputSingle selector: 0xc6a5026a
	quoterSel := common.Hex2Bytes("c6a5026a")

	currentAmount := new(big.Int).Set(flashAmount)
	adjusted := make([]SwapStepParam, len(steps))
	copy(adjusted, steps)

	for i, step := range steps {
		poolIdx := step.PoolIndex.Uint64()
		poolPtr, poolOk := poolsMap[poolIdx]
		if !poolOk || poolPtr == nil {
			return nil, fmt.Errorf("pool index %d not found in pools map", poolIdx)
		}
		pool := *poolPtr

		// Only validate V3 (type=1) and Algebra (type=3) pools
		if pool.PoolType != 1 && pool.PoolType != 3 {
			// For V2/LB: use Go simulation to estimate output for next step
			res := reservesMap[poolIdx]
			if res != nil {
				out := SimulateRouteProfit(
					[]RouteStep{{PoolIndex: poolIdx, ZeroForOne: step.ZeroForOne}},
					map[uint64]*OnchainReserveData{poolIdx: res},
					map[uint64]*OnchainPoolInfo{poolIdx: &pool},
					currentAmount,
				)
				// nil check — SimulateRouteProfit can return nil on edge cases
				if out == nil {
					return nil, fmt.Errorf("V2/LB simulation failed for step %d (pool %d): nil profit result", i, poolIdx)
				}
				// SimulateRouteProfit returns profit = output - input.
				// For intermediate steps, output is currentAmount + profit.
				currentAmount = new(big.Int).Add(currentAmount, out)
				// if resulting amount is zero or negative, the route is broken — abort
				if currentAmount.Sign() <= 0 {
					return nil, fmt.Errorf("V2/LB simulation: step %d (pool %d) output <= 0 (%s), route broken", i, poolIdx, currentAmount.String())
				}
			}
			continue
		}

		// Check V3 dead direction cache (short TTL = 1 block ~2s)
		// No optimistic lock — let the quoter call decide, don't preemptively block
		dirKey := poolIdx<<1 | boolToUint64(step.ZeroForOne)
		a.v3DeadDirsMu.RLock()
		if deadBlock, exists := a.v3DeadDirs[dirKey]; exists {
			if a.lastBlock.Load()-deadBlock < 1 {
				a.v3DeadDirsMu.RUnlock()
				return nil, fmt.Errorf("V3 pool %d direction dead (cached, TTL 1 block)", poolIdx)
			}
		}
		a.v3DeadDirsMu.RUnlock()

		// V3/Algebra: call QuoterV2.quoteExactInputSingle on-chain
		var tokenIn, tokenOut common.Address
		if step.ZeroForOne {
			tokenIn = pool.Token0
			tokenOut = pool.Token1
		} else {
			tokenIn = pool.Token1
			tokenOut = pool.Token0
		}

		// ABI encode: (address tokenIn, address tokenOut, uint256 amountIn, uint24 fee, uint160 sqrtPriceLimitX96)
		// as tuple: (tokenIn, tokenOut, amountIn, fee, 0)
		args := make([]byte, 0, 160)
		args = append(args, common.LeftPadBytes(tokenIn.Bytes(), 32)...)
		args = append(args, common.LeftPadBytes(tokenOut.Bytes(), 32)...)
		args = append(args, common.LeftPadBytes(currentAmount.Bytes(), 32)...)
		feePadded := make([]byte, 32)
		feePadded[29] = byte(pool.Fee >> 16)
		feePadded[30] = byte(pool.Fee >> 8)
		feePadded[31] = byte(pool.Fee)
		args = append(args, feePadded...)
		args = append(args, make([]byte, 32)...) // sqrtPriceLimitX96 = 0

		callData := append(quoterSel, args...)

		// Use correct quoter for this specific pool (resolved from factory)
		quoter := a.getQuoterForPool(poolIdx)

		callCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		result, err := a.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &quoter,
			Data: callData,
			Gas:  30_000_000, // local node — eth_call is free, use block gas limit
		})
		cancel()

		if err != nil || len(result) < 32 {
			// If quoter returned empty result (0 bytes, no error), the quoter contract
			// might not support quoteExactInputSingle (e.g. SushiSwap V3 quoter).
			// Skip V3 validation and let estimateGas decide.
			if err == nil && len(result) == 0 {
				continue
			}
			// Real error — mark direction as dead (short TTL = 1 block)
			a.v3DeadDirsMu.Lock()
			a.v3DeadDirs[dirKey] = a.lastBlock.Load()
			a.v3DeadDirsMu.Unlock()
			return nil, fmt.Errorf("V3 quoter failed for step %d (pool %d): %v", i, poolIdx, err)
		}

		quotedOutput := new(big.Int).SetBytes(result[:32])
		if quotedOutput.Sign() <= 0 {
			// Mark direction as dead (short TTL = 1 block)
			a.v3DeadDirsMu.Lock()
			a.v3DeadDirs[dirKey] = a.lastBlock.Load()
			a.v3DeadDirsMu.Unlock()
			return nil, fmt.Errorf("V3 quoter: step %d (pool %d) output=0, pool has no effective liquidity", i, poolIdx)
		}

		// Update AmountOutMin for this V3 step with 2% slippage from real quoter output
		minOut := new(big.Int).Mul(quotedOutput, big.NewInt(98))
		minOut.Div(minOut, big.NewInt(100))
		adjusted[i].AmountOutMin = minOut

		currentAmount = quotedOutput
	}

	return adjusted, nil
}

// estimateGasForParams attempts a real EstimateGas RPC call first.
// If it fails (e.g. "insufficient profit" revert during simulation),
// falls back to reasonable hardcoded values based on the number of swap steps.
// On Avalanche gas is cheap, so overshooting slightly is acceptable.
func (a *AvalancheOnchainExecutor) estimateGasForParams(ctx context.Context, params ArbParamsInput) (uint64, error) {
	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return 0, fmt.Errorf("wallet not configured")
	}

	// Try real EstimateGas RPC call first
	callData, err := a.contractABI.Pack("execute", struct {
		FlashToken  common.Address
		FlashAmount *big.Int
		Steps       []SwapStepParam
		MinProfit   *big.Int
		Deadline    *big.Int
		FlashSource uint8
	}{
		FlashToken:  params.FlashToken,
		FlashAmount: params.FlashAmount,
		Steps:       params.Steps,
		MinProfit:   params.MinProfit,
		Deadline:    params.Deadline,
		FlashSource: params.FlashSource,
	})
	if err == nil {
		estimateCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()

		msg := ethereum.CallMsg{
			From: wallet.Address(),
			To:   &a.contractAddr,
			Data: callData,
		}
		estimated, estErr := a.evmClient.EstimateGas(estimateCtx, msg)
		if estErr == nil && estimated > 0 {
			// EVMClient.EstimateGas already adds 20% buffer
			logger.Debug("estimateGas RPC succeeded",
				logger.Uint64("estimated", estimated),
				logger.Int("steps", len(params.Steps)),
			)
			return estimated, nil
		}
		logger.Debug("estimateGas RPC failed, using step-based fallback",
			logger.Err(estErr),
			logger.Int("steps", len(params.Steps)),
		)
	}

	return gasLimitForHops(len(params.Steps)), nil
}

//  EVENT SUBSCRIPTION (WebSocket Sync/Swap events)

// startReserveEventSubscription subscribes to Sync and V3 Swap events for all
// registered pool addresses. Updates eventCache in real-time.
func (a *AvalancheOnchainExecutor) startReserveEventSubscription() {
	defer a.wg.Done()

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for a.running.Load() {
		err := a.runReserveEventLoop()
		if err == nil || !a.running.Load() {
			return
		}

		logger.Warn("Avalanche reserve event subscription error, reconnecting",
			logger.Err(err),
			logger.String("backoff", backoff.String()),
		)

		timer := time.NewTimer(backoff)
		select {
		case <-a.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (a *AvalancheOnchainExecutor) runReserveEventLoop() error {
	a.poolAddrIndexMu.RLock()
	poolCount := len(a.poolAddrToIndex)
	a.poolAddrIndexMu.RUnlock()

	if poolCount == 0 {
		waitTimer := time.NewTimer(5 * time.Second)
		select {
		case <-a.ctx.Done():
			waitTimer.Stop()
			return nil
		case <-waitTimer.C:
			return fmt.Errorf("no pools registered for event subscription")
		}
	}

	logsCh := make(chan types.Log, 4096)

	// Topic-only subscription (no address filter) to avoid "exceed max addresses"
	// on nodes that limit subscription address count. We filter events in-code
	// via poolAddrToIndex map lookup in handleReserveEvent — O(1) per event.
	query := ethereum.FilterQuery{
		Topics: [][]common.Hash{{syncEventSigOnchain, swapV3EventSigOnchain, lbSwapEventSigOnchain}},
	}

	sub, err := a.evmClient.SubscribeToLogs(a.ctx, query, logsCh)
	if err != nil {
		return fmt.Errorf("subscribe to pool events: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("Avalanche reserve event subscription active (topic-only, filtering in-code)",
		logger.Int("tracked_pools", poolCount),
	)

	for {
		select {
		case <-a.ctx.Done():
			return nil
		case err := <-sub.Err():
			if err != nil {
				return fmt.Errorf("event subscription error: %w", err)
			}
			return fmt.Errorf("event subscription closed")
		case log := <-logsCh:
			a.handleReserveEvent(log)
		}
	}
}

func (a *AvalancheOnchainExecutor) handleReserveEvent(log types.Log) {
	if len(log.Topics) == 0 {
		return
	}

	a.poolAddrIndexMu.RLock()
	poolIndex, ok := a.poolAddrToIndex[log.Address]
	a.poolAddrIndexMu.RUnlock()
	if !ok {
		return
	}

	switch log.Topics[0] {
	case syncEventSigOnchain:
		if len(log.Data) < 64 {
			return
		}
		reserve0 := new(big.Int).SetBytes(log.Data[:32])
		reserve1 := new(big.Int).SetBytes(log.Data[32:64])

		// MERGE with existing entry to preserve SqrtPriceX96/Liquidity/Tick from V3 Swap events
		a.eventCacheMu.Lock()
		if existing, ok := a.eventCache[poolIndex]; ok {
			// never overwrite newer data with older block's event
			if log.BlockNumber < existing.BlockNumber {
				a.eventCacheMu.Unlock()
				return
			}
			existing.Data.Reserve0 = reserve0
			existing.Data.Reserve1 = reserve1
			existing.Data.Success = true
			existing.BlockNumber = log.BlockNumber
			existing.UpdatedAt = time.Now()
		} else {
			a.eventCache[poolIndex] = &CachedReserve{
				Data: OnchainReserveData{
					PoolIndex: poolIndex,
					Success:   true,
					Reserve0:  reserve0,
					Reserve1:  reserve1,
				},
				BlockNumber: log.BlockNumber,
				UpdatedAt:   time.Now(),
			}
		}
		a.eventCacheMu.Unlock()

		// Invalidate V3 dead direction cache — pool got new reserves, may have liquidity now
		a.v3DeadDirsMu.Lock()
		delete(a.v3DeadDirs, poolIndex<<1|0)
		delete(a.v3DeadDirs, poolIndex<<1|1)
		a.v3DeadDirsMu.Unlock()

	case swapV3EventSigOnchain:
		if len(log.Data) < 160 {
			return
		}
		sqrtPriceX96 := new(big.Int).SetBytes(log.Data[64:96])
		liquidity := new(big.Int).SetBytes(log.Data[96:128])
		// tick is int24 (stored as int256 in ABI, two's complement for negatives)
		tickBytes := log.Data[128:160]
		tickBig := new(big.Int).SetBytes(tickBytes)
		if tickBytes[0]&0x80 != 0 {
			max256 := new(big.Int).Lsh(big.NewInt(1), 256)
			tickBig.Sub(tickBig, max256)
		}
		tick := int32(tickBig.Int64())

		// MERGE with existing entry to preserve Reserve0/Reserve1 from Sync events
		a.eventCacheMu.Lock()
		if existing, ok := a.eventCache[poolIndex]; ok {
			// never overwrite newer data with older block's event
			if log.BlockNumber < existing.BlockNumber {
				a.eventCacheMu.Unlock()
				return
			}
			existing.Data.SqrtPriceX96 = sqrtPriceX96
			existing.Data.Liquidity = liquidity
			existing.Data.Tick = tick
			existing.Data.Success = true
			existing.BlockNumber = log.BlockNumber
			existing.UpdatedAt = time.Now()
		} else {
			a.eventCache[poolIndex] = &CachedReserve{
				Data: OnchainReserveData{
					PoolIndex:    poolIndex,
					Success:      true,
					SqrtPriceX96: sqrtPriceX96,
					Liquidity:    liquidity,
					Tick:         tick,
				},
				BlockNumber: log.BlockNumber,
				UpdatedAt:   time.Now(),
			}
		}
		a.eventCacheMu.Unlock()

		// Invalidate V3 dead direction cache — V3 swap means ticks shifted, may have liquidity now
		a.v3DeadDirsMu.Lock()
		delete(a.v3DeadDirs, poolIndex<<1|0)
		delete(a.v3DeadDirs, poolIndex<<1|1)
		a.v3DeadDirsMu.Unlock()

	case lbSwapEventSigOnchain:
		// TraderJoe LB v2.1/v2.2 Swap event handler.
		// ABI: Swap(address indexed sender, address indexed to, uint24 id, bytes32 amountsIn, bytes32 amountsOut)
		// Data layout (non-indexed): [0:32] = uint24 id (active bin after swap),
		//   [32:64] = bytes32 amountsIn (upper 128 bits = amountXIn, lower 128 bits = amountYIn),
		//   [64:96] = bytes32 amountsOut (upper 128 bits = amountXOut, lower 128 bits = amountYOut)
		if len(log.Data) < 96 {
			return
		}

		// Extract active bin ID (uint24 stored in 32-byte slot)
		activeIdBig := new(big.Int).SetBytes(log.Data[:32])

		// LB V2.1 bytes32 packing: upper 128 bits = Y, lower 128 bits = X.
		// Was reversed: upper was assigned to X, lower to Y.
		// Confirmed correct packing from eventDrivenScan (line 3685).
		amountsInBytes := log.Data[32:64]
		amountYIn := new(big.Int).SetBytes(amountsInBytes[:16])   // HIGH = Y
		amountXIn := new(big.Int).SetBytes(amountsInBytes[16:32]) // LOW = X

		// Decode amountsOut: upper 128 bits = amountYOut, lower 128 bits = amountXOut
		amountsOutBytes := log.Data[64:96]
		amountYOut := new(big.Int).SetBytes(amountsOutBytes[:16])   // HIGH = Y
		amountXOut := new(big.Int).SetBytes(amountsOutBytes[16:32]) // LOW = X

		// Update reserve cache: adjust ReserveX/ReserveY with net flow (in - out)
		// and always update the ActiveId since it changes with bin crossings.
		a.eventCacheMu.Lock()
		if existing, ok := a.eventCache[poolIndex]; ok {
			// never overwrite newer data with older block's event
			if log.BlockNumber < existing.BlockNumber {
				a.eventCacheMu.Unlock()
				return
			}
			existing.Data.ActiveId = activeIdBig
			existing.Data.Success = true
			existing.BlockNumber = log.BlockNumber
			existing.UpdatedAt = time.Now()
			// Update reserves by applying net flow: reserve += amountIn - amountOut
			if existing.Data.ReserveX != nil {
				netX := new(big.Int).Sub(amountXIn, amountXOut)
				existing.Data.ReserveX = new(big.Int).Add(existing.Data.ReserveX, netX)
				if existing.Data.ReserveX.Sign() < 0 {
					existing.Data.ReserveX = new(big.Int) // floor at zero
				}
			}
			if existing.Data.ReserveY != nil {
				netY := new(big.Int).Sub(amountYIn, amountYOut)
				existing.Data.ReserveY = new(big.Int).Add(existing.Data.ReserveY, netY)
				if existing.Data.ReserveY.Sign() < 0 {
					existing.Data.ReserveY = new(big.Int) // floor at zero
				}
			}
		} else {
			// No existing cache entry — create one with just the ActiveId.
			// ReserveX/ReserveY will be populated on next scanReserves RPC call.
			a.eventCache[poolIndex] = &CachedReserve{
				Data: OnchainReserveData{
					PoolIndex: poolIndex,
					Success:   true,
					ActiveId:  activeIdBig,
				},
				BlockNumber: log.BlockNumber,
				UpdatedAt:   time.Now(),
			}
		}
		a.eventCacheMu.Unlock()

		// Update active bin ID in graph's LB bin cache
		if g := a.graph.Load(); g != nil && activeIdBig != nil {
			g.UpdateLBActiveID(poolIndex, uint32(activeIdBig.Uint64()))
		}
	}
}

//  HELPERS

// waitForReceipt waits for a transaction receipt with polling.
// Avalanche L1: ~2s blocks, poll every 500ms.
func (a *AvalancheOnchainExecutor) waitForReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error) {
	const pollInterval = 500 * time.Millisecond // L1 ~2s blocks
	const maxWait = 30 * time.Second
	const maxConsecutiveErrors = 5

	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var consecutiveErrors int
	var lastErr error

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("receipt timeout for Avalanche tx %s", txHash.Hex())
		case <-ticker.C:
			receiptCtx, receiptCancel := context.WithTimeout(ctx, 5*time.Second)
			receipt, err := a.evmClient.GetTransactionReceipt(receiptCtx, txHash.Hex())
			receiptCancel()
			if err != nil {
				if strings.Contains(err.Error(), "not found") {
					consecutiveErrors = 0 // "not found" is expected, reset counter
					continue
				}
				consecutiveErrors++
				lastErr = err
				if consecutiveErrors >= maxConsecutiveErrors {
					return nil, fmt.Errorf("receipt polling failed after %d consecutive errors for tx %s: %w",
						consecutiveErrors, txHash.Hex(), lastErr)
				}
				continue
			}
			consecutiveErrors = 0
			if receipt == nil {
				continue
			}
			return receipt, nil
		}
	}
}

// parseTradeExecutedEvent extracts profit from the TradeExecuted event in receipt logs.
func (a *AvalancheOnchainExecutor) parseTradeExecutedEvent(receipt *types.Receipt) (*big.Int, error) {
	tradeExecutedEvent, ok := a.contractABI.Events["TradeExecuted"]
	if !ok {
		return nil, fmt.Errorf("TradeExecuted event not found in ABI")
	}

	for _, vLog := range receipt.Logs {
		if len(vLog.Topics) == 0 {
			continue
		}
		if vLog.Topics[0] != tradeExecutedEvent.ID {
			continue
		}
		values, err := tradeExecutedEvent.Inputs.NonIndexed().Unpack(vLog.Data)
		if err != nil {
			return nil, fmt.Errorf("unpack TradeExecuted event: %w", err)
		}
		if len(values) < 3 {
			return nil, fmt.Errorf("TradeExecuted event has %d values, expected >=3", len(values))
		}
		profit, ok := values[2].(*big.Int)
		if !ok {
			return nil, fmt.Errorf("profit field is not *big.Int, got %T", values[2])
		}
		return profit, nil
	}
	return nil, fmt.Errorf("TradeExecuted event not found in receipt logs")
}

// notifyBrainOfTrade sends the trade result to the brain ML system for learning.
func (a *AvalancheOnchainExecutor) notifyBrainOfTrade(opp *AvalancheOpportunity, txHash common.Hash, profit *big.Int, blockNum uint64) {
	callback := a.executor.GetTradeCallback()
	if callback == nil {
		return
	}

	// Determine decimals from the flash token (use atomic.Pointer.Load())
	flashDecimals := int32(18) // default for WAVAX
	if g := a.graph.Load(); g != nil {
		g.mu.RLock()
		if d, ok := g.tokenDecimals[opp.FlashToken]; ok && d > 0 {
			flashDecimals = int32(d)
		}
		g.mu.RUnlock()
	}
	// fallback decimals by well-known token address
	if flashDecimals == 18 {
		switch opp.FlashToken {
		case avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe:
			flashDecimals = 6
		case avaxWBTCe, avaxBTCb:
			flashDecimals = 8
		}
	}

	profitDec := decimal.Zero
	if profit != nil {
		profitDec = decimal.NewFromBigInt(profit, -flashDecimals)
	}

	tradeResult := &TradeResult{
		ID:             txHash.Hex(),
		PathID:         opp.Route,
		Chain:          "avalanche",
		TxHash:         txHash.Hex(),
		ActualProfit:   profitDec,
		ExpectedProfit: opp.ProfitUSD,
		Success:        true,
		Timestamp:      time.Now(),
	}

	tokenPath := make([]string, 0, len(opp.Steps)+1)
	pools := make([]string, 0, len(opp.Steps))
	dexes := make([]string, 0, len(opp.Steps))

	// Build poolIndex -> pool lookup
	a.poolsMu.RLock()
	poolByIndex := make(map[uint64]OnchainPoolInfo, len(a.pools))
	for _, p := range a.pools {
		poolByIndex[p.Index] = p
	}
	a.poolsMu.RUnlock()

	for _, step := range opp.Steps {
		if step.PoolIndex != nil {
			idx := step.PoolIndex.Uint64()
			if p, ok := poolByIndex[idx]; ok {
				pools = append(pools, p.Pool.Hex())
				dexes = append(dexes, poolTypeName(p.PoolType))
				if step.ZeroForOne {
					tokenPath = append(tokenPath, p.Token0.Hex())
				} else {
					tokenPath = append(tokenPath, p.Token1.Hex())
				}
			}
		}
	}

	if len(opp.Steps) > 0 && opp.Steps[len(opp.Steps)-1].PoolIndex != nil {
		lastIdx := opp.Steps[len(opp.Steps)-1].PoolIndex.Uint64()
		if lastPool, ok := poolByIndex[lastIdx]; ok {
			if opp.Steps[len(opp.Steps)-1].ZeroForOne {
				tokenPath = append(tokenPath, lastPool.Token1.Hex())
			} else {
				tokenPath = append(tokenPath, lastPool.Token0.Hex())
			}
		}
	}

	tradeResult.Pools = pools
	tradeResult.DEXes = dexes
	tradeResult.TokenPath = tokenPath

	if opp.FlashAmount != nil {
		tradeResult.AmountIn = decimal.NewFromBigInt(opp.FlashAmount, -flashDecimals)
	}
	if profit != nil && opp.FlashAmount != nil {
		tradeResult.AmountOut = decimal.NewFromBigInt(new(big.Int).Add(opp.FlashAmount, profit), -flashDecimals)
	}
	if !tradeResult.AmountIn.IsZero() {
		tradeResult.ProfitPct = tradeResult.ActualProfit.Div(tradeResult.AmountIn).Mul(decimal.NewFromInt(100))
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("brain callback panic", logger.Any("recover", r))
			}
		}()
		callback(tradeResult)
	}()
}

// publishExecutionResult converts an on-chain trade result to ExecutionResult
// and pushes it to the executor's resultChan for WS broadcast to the frontend.
func (a *AvalancheOnchainExecutor) publishExecutionResult(opp *AvalancheOpportunity, txHash common.Hash, profit *big.Int, blockNum uint64, flashSource uint8) {
	if a.executor == nil {
		return
	}

	// Determine flash token decimals (use atomic.Pointer.Load())
	flashDecimals := int32(18)
	if g := a.graph.Load(); g != nil {
		g.mu.RLock()
		if d, ok := g.tokenDecimals[opp.FlashToken]; ok && d > 0 {
			flashDecimals = int32(d)
		}
		g.mu.RUnlock()
	}
	// fallback decimals by well-known token address
	if flashDecimals == 18 {
		switch opp.FlashToken {
		case avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe:
			flashDecimals = 6
		case avaxWBTCe, avaxBTCb:
			flashDecimals = 8
		}
	}

	profitUSD := opp.ProfitUSD
	if profitUSD.IsZero() && profit != nil {
		// Convert profit from token units to USD using graph's price oracle
		profitTokens := decimal.NewFromBigInt(profit, -flashDecimals)
		if g := a.graph.Load(); g != nil {
			// Get native token price for AVAX conversion
			avaxPrice := decimal.Zero
			if sm := a.executor.state; sm != nil {
				if p, ok := sm.GetNativeTokenPrice("avalanche"); ok && p.IsPositive() {
					avaxPrice = p
				}
			}
			tokenPrice := g.getTokenPriceUSDEnhanced(opp.FlashToken, avaxPrice)
			if tokenPrice.IsPositive() {
				profitUSD = profitTokens.Mul(tokenPrice)
			}
		}
		// Fallback: raw decimal if no price (assumes stablecoin)
		if profitUSD.IsZero() {
			profitUSD = profitTokens
		}
	}

	// Use the actual flash source from the winning opportunity,
	// not a hardcoded check against balancerVault address.
	flashLoanSource := "own_funds"
	switch flashSource {
	case 0:
		flashLoanSource = "balancer"
	case 1:
		flashLoanSource = "aave_v3"
	default:
		flashLoanSource = fmt.Sprintf("source_%d", flashSource)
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
		Chain:           "avalanche",
		ExecutionMode:   "onchain",
		ContractAddress: a.contractAddr.Hex(),
		FlashLoanSource: flashLoanSource,
	}

	if opp.FlashAmount != nil {
		result.AmountIn = new(big.Int).Set(opp.FlashAmount)
	}
	if profit != nil && opp.FlashAmount != nil {
		result.AmountOut = new(big.Int).Add(new(big.Int).Set(opp.FlashAmount), new(big.Int).Set(profit))
	}

	// Populate per-leg details from the opportunity's steps
	if len(opp.Steps) > 0 {
		a.poolsMu.RLock()
		poolByIndex := make(map[uint64]OnchainPoolInfo, len(a.pools))
		for _, p := range a.pools {
			poolByIndex[p.Index] = p
		}
		a.poolsMu.RUnlock()

		result.Legs = make([]*LegResult, 0, len(opp.Steps))
		for i, step := range opp.Steps {
			if step.PoolIndex == nil {
				continue
			}
			idx := step.PoolIndex.Uint64()
			pool, ok := poolByIndex[idx]
			if !ok {
				continue
			}
			var tokenIn, tokenOut string
			if step.ZeroForOne {
				tokenIn = pool.Token0.Hex()
				tokenOut = pool.Token1.Hex()
			} else {
				tokenIn = pool.Token1.Hex()
				tokenOut = pool.Token0.Hex()
			}
			legResult := &LegResult{
				Index:    i,
				DEX:      poolTypeName(pool.PoolType),
				Pool:     pool.Pool.Hex(),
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

	a.executor.PublishResult(result)
}

// Read-only accessors for external modules

// GetPoolsSnapshot returns a thread-safe copy of the pools slice.
func (a *AvalancheOnchainExecutor) GetPoolsSnapshot() []OnchainPoolInfo {
	a.poolsMu.RLock()
	defer a.poolsMu.RUnlock()
	cpy := make([]OnchainPoolInfo, len(a.pools))
	copy(cpy, a.pools)
	return cpy
}

// GetReserveForPool returns the latest reserve data for a pool by index.
func (a *AvalancheOnchainExecutor) GetReserveForPool(poolIndex uint64) (*OnchainReserveData, bool) {
	a.eventCacheMu.RLock()
	cached, ok := a.eventCache[poolIndex]
	a.eventCacheMu.RUnlock()
	if ok {
		data := cached.Data
		return &data, true
	}
	a.reservesMu.RLock()
	defer a.reservesMu.RUnlock()
	for i := range a.reserves {
		if a.reserves[i].PoolIndex == poolIndex {
			data := a.reserves[i]
			return &data, true
		}
	}
	return nil, false
}

// IsDetectorOppCoolingDown checks if a detector opportunity's route is in cooldown
// or session-blacklisted. Maps pool addresses → pool indices, builds routeSignature,
// and checks failedRoutes + sessionBlacklistRoutes.
// Used by the dispatch pipeline to pre-filter stale opportunities.
func (a *AvalancheOnchainExecutor) IsDetectorOppCoolingDown(opp *detector.Opportunity) bool {
	if opp == nil || len(opp.Path) == 0 {
		return false
	}

	a.poolAddrIndexMu.RLock()
	addrIndex := a.poolAddrToIndex
	a.poolAddrIndexMu.RUnlock()

	if len(addrIndex) == 0 {
		return false // pool index not built yet
	}

	// Build SwapStepParam-equivalent for routeSignature
	steps := make([]SwapStepParam, 0, len(opp.Path))
	for _, leg := range opp.Path {
		if leg.Pool == "" {
			return false // can't determine route key
		}
		poolAddr := common.HexToAddress(leg.Pool)
		poolIdx, ok := addrIndex[poolAddr]
		if !ok {
			return false // unknown pool, can't check
		}
		tokenIn := common.HexToAddress(leg.TokenIn)
		var zeroForOne bool
		a.poolsMu.RLock()
		for pi := range a.pools {
			if a.pools[pi].Index == poolIdx {
				zeroForOne = (tokenIn == a.pools[pi].Token0)
				break
			}
		}
		a.poolsMu.RUnlock()
		steps = append(steps, SwapStepParam{
			PoolIndex:  new(big.Int).SetUint64(poolIdx),
			ZeroForOne: zeroForOne,
		})
	}

	routeKey := routeSignature(steps)
	if routeKey == "" {
		return false
	}

	// Check session blacklist first
	a.sessionBlacklistRoutesMu.RLock()
	_, banned := a.sessionBlacklistRoutes[routeKey]
	a.sessionBlacklistRoutesMu.RUnlock()
	if banned {
		return true
	}

	// Check failedRoutes cooldown
	blockNum := a.lastBlock.Load()
	a.failedRoutesMu.RLock()
	entry, found := a.failedRoutes[routeKey]
	a.failedRoutesMu.RUnlock()
	if found && entry != nil {
		ttl := getRouteCooldownFromConfig(&a.executor.config.Executor, entry.Reason, entry.Count)
		if blockNum-entry.Block < ttl {
			return true
		}
	}

	return false
}

// ExecuteDetectorOpportunity converts a regular detector Opportunity into
// ArbitrumFlashBot ArbParams and executes it via the on-chain contract.
// This bridges the regular detector's two-leg/multi-leg opportunities to
// the FlashBot contract without needing SafeFlashArbitrageABI.
func (a *AvalancheOnchainExecutor) ExecuteDetectorOpportunity(ctx context.Context, opp *detector.Opportunity, result *ExecutionResult) error {
	if opp == nil || len(opp.Path) == 0 {
		return fmt.Errorf("empty opportunity path")
	}

	a.detectorFound.Add(1)

	result.ExecutionMode = "onchain_forwarded"
	result.Chain = opp.Chain

	// Pending TX guard — skip if another TX is in flight.
	// Avoids a nonce collision between the scan paths.
	blockNum := a.lastBlock.Load()
	if a.isPendingTxActive(blockNum) {
		result.Status = ExecutionStatusCancelled
		result.Error = "pending TX active"
		return nil
	}

	// Step 0: Check if any token in the route is blacklisted
	blacklist := a.getBlacklistSnapshot()
	for _, leg := range opp.Path {
		for _, addr := range []string{leg.TokenIn, leg.TokenOut} {
			if addr == "" {
				continue
			}
			tokenAddr := common.HexToAddress(addr)
			if _, banned := blacklist[tokenAddr]; banned {
				a.detectorDropped.Add(1)
				logger.Info("[DETECTOR-EXEC] DROPPED: token is blacklisted",
					logger.String("opp_id", opp.ID),
					logger.String("token", addr),
				)
				result.Status = ExecutionStatusCancelled
				result.Error = fmt.Sprintf("dropped: token %s is blacklisted", addr)
				return nil // Not an error — just a silent drop, don't count as failure
			}
		}
	}

	// Step 1: Map pool addresses to contract pool indices
	// Copy the map to avoid writing to shared a.poolAddrToIndex without lock.
	a.poolAddrIndexMu.RLock()
	addrIndex := make(map[common.Address]uint64, len(a.poolAddrToIndex))
	for k, v := range a.poolAddrToIndex {
		addrIndex[k] = v
	}
	a.poolAddrIndexMu.RUnlock()

	if len(addrIndex) == 0 {
		return fmt.Errorf("pool address index not built yet (executor still starting)")
	}

	steps := make([]SwapStepParam, 0, len(opp.Path))
	for i, leg := range opp.Path {
		if leg.Pool == "" {
			return fmt.Errorf("leg %d has no pool address", i)
		}
		poolAddr := common.HexToAddress(leg.Pool)
		poolIdx, ok := addrIndex[poolAddr]
		if !ok {
			// Auto-register missing pool on demand
			newIdx, regErr := a.registerPoolOnDemand(ctx, leg)
			if regErr != nil {
				return fmt.Errorf("pool %s not registered, auto-register failed: %w", leg.Pool, regErr)
			}
			poolIdx = newIdx
			// Update local snapshot (safe: writing to our local copy)
			addrIndex[poolAddr] = newIdx
		}

		// Determine swap direction (zeroForOne) and check pool type
		a.poolsMu.RLock()
		var zeroForOne bool
		var found bool
		var poolType uint8
		for _, p := range a.pools {
			if p.Index == poolIdx {
				tokenIn := common.HexToAddress(leg.TokenIn)
				zeroForOne = (tokenIn == p.Token0)
				poolType = p.PoolType
				found = true
				break
			}
		}
		a.poolsMu.RUnlock()

		if !found {
			return fmt.Errorf("pool index %d not found in pool list", poolIdx)
		}

		// Pool type filter: reject only unsupported pool types
		// V3 (1) and Algebra (3) are fully supported via simV3Swap + contract.
		if poolType == 5 || poolType == 6 {
			a.detectorDropped.Add(1)
			logger.Info("[DETECTOR-EXEC] skipped unsupported pool type",
				logger.String("opp_id", opp.ID),
				logger.String("pool", leg.Pool),
				logger.Uint64("pool_index", poolIdx),
				logger.String("pool_type", poolTypeName(poolType)),
			)
			return fmt.Errorf("detector: pool %s is %s (not supported)", leg.Pool, poolTypeName(poolType))
		}

		steps = append(steps, SwapStepParam{
			PoolIndex:    new(big.Int).SetUint64(poolIdx),
			ZeroForOne:   zeroForOne,
			AmountOutMin: big.NewInt(0), // Will rely on minProfit check
		})
	}

	// Reject routes with duplicate pool indices.
	// Different DEX names (e.g. pangolin, traderjoe) can resolve to the same on-chain pool.
	// Swapping back-and-forth through one pool is a guaranteed loss (fee × 2).
	{
		seen := make(map[uint64]bool, len(steps))
		for _, step := range steps {
			pidx := step.PoolIndex.Uint64()
			if seen[pidx] {
				a.detectorDropped.Add(1)
				logger.Warn("[ROUTE_DUP] DROPPED: duplicate pool in detector route",
					logger.String("opp_id", opp.ID),
					logger.Uint64("dup_pool_idx", pidx),
					logger.Int("total_steps", len(steps)),
				)
				result.Status = ExecutionStatusCancelled
				result.Error = fmt.Sprintf("dropped: duplicate pool index %d", pidx)
				return nil
			}
			seen[pidx] = true
		}
	}

	// Step 2: Determine flash token — must be a flash-loanable base token.
	// If the path starts with a random token, rotate path to start/end with a known base token.
	// Build flash-loanable set dynamically from graph (includes Aave V3 + Balancer discovered tokens).
	flashLoanableTokens := make(map[common.Address]bool)
	if gFlash := a.graph.Load(); gFlash != nil {
		for _, bt := range gFlash.GetBaseTokens() {
			flashLoanableTokens[bt] = true
		}
	}
	// Fallback: always include core tokens even if graph not loaded yet
	for _, core := range []common.Address{
		avaxWAVAX, avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxWETHe,
		avaxWBTCe, avaxDAIe, avaxFRAX, avaxBTCb, avaxSAVAX, avaxJOE,
	} {
		flashLoanableTokens[core] = true
	}

	flashToken := common.HexToAddress(opp.Path[0].TokenIn)
	if !flashLoanableTokens[flashToken] {
		// Try to find a flash-loanable token in the path and rotate
		rotated := false
		for rotIdx := 1; rotIdx < len(opp.Path); rotIdx++ {
			candidate := common.HexToAddress(opp.Path[rotIdx].TokenIn)
			if flashLoanableTokens[candidate] {
				// Rotate path: move legs [rotIdx:] to front, [0:rotIdx] to back
				rotatedPath := make([]*detector.TradeLeg, 0, len(opp.Path))
				rotatedPath = append(rotatedPath, opp.Path[rotIdx:]...)
				rotatedPath = append(rotatedPath, opp.Path[:rotIdx]...)
				opp.Path = rotatedPath

				// Rebuild steps with rotated path
				steps = steps[:0]
				for i, leg := range opp.Path {
					poolAddr := common.HexToAddress(leg.Pool)
					poolIdx, ok := addrIndex[poolAddr]
					if !ok {
						newIdx, regErr := a.registerPoolOnDemand(ctx, leg)
						if regErr != nil {
							return fmt.Errorf("pool %s not registered after rotation (leg %d), auto-register failed: %w", leg.Pool, i, regErr)
						}
						poolIdx = newIdx
						addrIndex[poolAddr] = newIdx
					}
					a.poolsMu.RLock()
					var zeroForOne bool
					for _, p := range a.pools {
						if p.Index == poolIdx {
							tokenIn := common.HexToAddress(leg.TokenIn)
							zeroForOne = (tokenIn == p.Token0)
							break
						}
					}
					a.poolsMu.RUnlock()
					steps = append(steps, SwapStepParam{
						PoolIndex:    new(big.Int).SetUint64(poolIdx),
						ZeroForOne:   zeroForOne,
						AmountOutMin: big.NewInt(0),
					})
				}

				flashToken = candidate
				rotated = true
				// CRITICAL: After rotation, OptimalAmountIn is denominated in the
				// OLD start token (e.g. SPELL), not the new flash token (WAVAX).
				// Using it directly would borrow absurd WAVAX amounts.
				// Force recalculation via USD-based path below.
				opp.OptimalAmountIn = nil

				// Update TokenInDec on the new first leg to match the flash token's
				// actual decimals. The detector may not populate TokenInDec for triangular
				// opportunities, and after rotation the old value is for the wrong token.
				// Wrong decimals → wrong scaleFactor → dust or absurd flash amounts.
				a.poolsMu.RLock()
				for _, p := range a.pools {
					if p.Token0 == flashToken && p.Decimals0 > 0 {
						opp.Path[0].TokenInDec = p.Decimals0
						break
					}
					if p.Token1 == flashToken && p.Decimals1 > 0 {
						opp.Path[0].TokenInDec = p.Decimals1
						break
					}
				}
				a.poolsMu.RUnlock()

				logger.Info("Rotated detector path to use flash-loanable base token",
					logger.String("opp_id", opp.ID),
					logger.String("flash_token", flashToken.Hex()),
					logger.Int("rotation_offset", rotIdx),
					logger.Int("flash_token_decimals", int(opp.Path[0].TokenInDec)),
				)
				break
			}
		}
		if !rotated {
			return fmt.Errorf("no flash-loanable token found in path (tokens: %s -> %s)",
				opp.Path[0].TokenIn, opp.Path[len(opp.Path)-1].TokenOut)
		}
	}

	// Step 3: Calculate flash amount
	flashAmount := opp.OptimalAmountIn
	if flashAmount == nil || flashAmount.Sign() <= 0 {
		// Compute from OptimalAmountInUSD or EstimatedProfitUSD using pool reserves.
		// The detector broadcasts "trade_usd" (typically $1000), so we use that scale.
		tokenDecimals := opp.Path[0].TokenInDec
		if tokenDecimals == 0 {
			tokenDecimals = 18 // default for most EVM tokens
		}

		// Try to derive flash amount from the pool's reserves and spread.
		// Use 10% of available liquidity as trade size (safe default).
		targetUSD := opp.OptimalAmountInUSD
		if targetUSD.IsZero() {
			// Rough heuristic: profit / spread_pct * 100 = trade size
			if opp.SpreadPct.IsPositive() {
				targetUSD = opp.EstimatedProfitUSD.Div(opp.SpreadPct).Mul(decimal.NewFromInt(100))
			}
		}
		if targetUSD.IsZero() || targetUSD.LessThan(decimal.NewFromInt(10)) {
			targetUSD = decimal.NewFromInt(1000) // default $1000 trade
		}
		// Cap at 10% of available liquidity
		if opp.AvailableLiquidityUSD.IsPositive() {
			maxTrade := opp.AvailableLiquidityUSD.Div(decimal.NewFromInt(10))
			if targetUSD.GreaterThan(maxTrade) {
				targetUSD = maxTrade
			}
		}

		// Convert USD to raw token amount using REAL USD price of flash token.
		// opp.Path[0].Price is the EXCHANGE RATE (e.g. 1 WAVAX = 354868 SPELL),
		// NOT the USD price of the token! Using it as USD price produces absurdly small flash amounts.
		// Use GetNativePriceUSD for WAVAX, or getTokenPriceUSD from detector for other tokens.
		tokenPriceUSD := a.GetNativePriceUSD() // Works for WAVAX (most common flash token)
		if tokenPriceUSD.IsZero() || flashToken != common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7") {
			// Non-WAVAX flash token or price unavailable: try state manager
			if a.executor != nil && a.executor.state != nil {
				if statePrice, ok := a.executor.state.GetNativeTokenPrice("avalanche"); ok && statePrice.IsPositive() {
					tokenPriceUSD = statePrice
				}
			}
		}
		if tokenPriceUSD.IsZero() || tokenPriceUSD.LessThan(decimal.NewFromFloat(0.01)) || tokenPriceUSD.GreaterThan(decimal.NewFromFloat(100000)) {
			// Use live AVAX price from oracle instead of stale $9.0 hardcode.
			// GetNativePriceUSD derives from WAVAX/USDT, WAVAX/USDC reserve ratios.
			avaxFallback := a.GetNativePriceUSD()
			if avaxFallback.IsZero() {
				avaxFallback = decimal.NewFromInt(20) // last-resort fallback
			}
			tokenPriceUSD = avaxFallback
		}
		tokenAmount := targetUSD.Div(tokenPriceUSD)
		scaleFactor := decimal.New(1, int32(tokenDecimals))
		rawDecimal := tokenAmount.Mul(scaleFactor)
		flashAmount = rawDecimal.BigInt()

		if flashAmount.Sign() <= 0 {
			flashAmount = new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(tokenDecimals)), nil) // 1 token
		}

		// Sanity: verify flash amount represents at least $10 worth of tokens.
		// If tokenAmount < 0.001 tokens (dust), something went wrong with price data.
		if tokenAmount.LessThan(decimal.NewFromFloat(0.001)) {
			a.detectorDropped.Add(1)
			logger.Info("[DETECTOR-EXEC] DROPPED: computed flash amount is dust",
				logger.String("opp_id", opp.ID),
				logger.String("target_usd", targetUSD.String()),
				logger.String("token_price", tokenPriceUSD.String()),
				logger.String("token_amount", tokenAmount.String()),
			)
			return fmt.Errorf("detector: flash amount is dust (%s tokens at $%s/token)", tokenAmount.StringFixed(6), tokenPriceUSD.StringFixed(2))
		}

		logger.Info("Flash amount computed from USD estimate",
			logger.String("opp_id", opp.ID),
			logger.String("target_usd", targetUSD.String()),
			logger.String("token_price", tokenPriceUSD.String()),
			logger.String("flash_amount", flashAmount.String()),
			logger.Int("decimals", int(tokenDecimals)),
		)
	}

	// Step 4: Determine flash loan source
	flashSource := a.determineFlashSource(ctx, flashToken, flashAmount)

	// Step 5: Calculate min profit.
	// Initial value = 0 for simulation; updated after eth_call simulation with real profit.
	// After simulation, params.MinProfit is set to 50% of on-chain profit
	// to prevent sandwich attacks.
	minProfit := big.NewInt(0)
	adaptivePct := a.competitionMinProfitPct()
	logger.Debug("[DETECTOR-EXEC] adaptive competition pct",
		logger.String("opp_id", opp.ID),
		logger.Int64("pct", adaptivePct),
	)

	params := ArbParamsInput{
		FlashToken:  flashToken,
		FlashAmount: flashAmount,
		Steps:       steps,
		MinProfit:   minProfit,
		Deadline:    big.NewInt(time.Now().Add(30 * time.Second).Unix()),
		FlashSource: flashSource,
	}

	// Step 5.4: Check failedRoutes — skip if this route recently reverted (escalating cooldown)
	routeKey := routeSignature(steps)

	// Check session blacklist first (permanent ban after 5+ sim_reverts)
	a.sessionBlacklistRoutesMu.RLock()
	_, isSessionBanned := a.sessionBlacklistRoutes[routeKey]
	a.sessionBlacklistRoutesMu.RUnlock()
	if isSessionBanned {
		a.detectorDropped.Add(1)
		return fmt.Errorf("detector: route %s is session-blacklisted", routeKey)
	}

	{
		blockNum := a.lastBlock.Load()
		a.failedRoutesMu.RLock()
		entry, isFailed := a.failedRoutes[routeKey]
		a.failedRoutesMu.RUnlock()
		if isFailed && entry != nil {
			ttl := getRouteCooldownFromConfig(&a.executor.config.Executor, entry.Reason, entry.Count)
			if blockNum-entry.Block < ttl {
				a.detectorDropped.Add(1)
				logger.Info("[DETECTOR-RECHECK] DROPPED: route in failedRoutes cooldown",
					logger.String("opp_id", opp.ID),
					logger.String("route_key", routeKey),
					logger.String("reason", entry.Reason),
					logger.Uint64("failed_block", entry.Block),
					logger.Uint64("current_block", blockNum),
					logger.Int("fail_count", entry.Count),
					logger.Uint64("cooldown_blocks", ttl),
				)
				return fmt.Errorf("detector: route %s failed %d blocks ago (%s, %dx fail, %d block cooldown)", routeKey, blockNum-entry.Block, entry.Reason, entry.Count, ttl)
			}
		}
	}

	// Helper: mark route as failed with reason so it's skipped for the next N blocks.
	// Cooldown depends on reason: "no_profit" = fast retry, "sim_revert" = slower.
	// Uses session blacklist wrapper for sim_revert escalation.
	markRouteFailed := func(reason string) {
		a.markRouteFailedWithBlacklist(routeKey, a.lastBlock.Load(), reason)
	}

	// Step 5.5: Fresh recheck — directGetReserves + re-simulate profit
	recheckStart := time.Now()
	{
		// Build pool map and fresh reserves for this route
		a.poolsMu.RLock()
		poolMap := make(map[uint64]*OnchainPoolInfo, len(steps))
		for _, step := range steps {
			pidx := step.PoolIndex.Uint64()
			for pi := range a.pools {
				if a.pools[pi].Index == pidx {
					p := a.pools[pi]
					poolMap[pidx] = &p
					break
				}
			}
		}
		a.poolsMu.RUnlock()

		freshReserves := make(map[uint64]*OnchainReserveData, len(steps))
		for pidx, pool := range poolMap {
			res, err := a.directGetReserves(ctx, pool)
			if err != nil {
				a.detectorDropped.Add(1)
				markRouteFailed("sim_revert")
				a.totalReverts.Add(1)
				a.monitorEvents.Add(MonitorEvent{
					Time:      time.Now().UTC().Format(time.RFC3339Nano),
					Type:      "exec_revert",
					Chain:     "avalanche",
					Route:     routeKey,
					ProfitUSD: opp.EstimatedProfitUSD.StringFixed(2),
					BlockNum:  a.lastBlock.Load(),
					Pipeline:  "detector",
				})
				emitEval(a.onchainEvalCh, OnchainEvalEvent{
					Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
					Route: routeKey, Status: "sim_fail", BlockNum: a.lastBlock.Load(),
					Reason:         fmt.Sprintf("directGetReserves pool %d: %v", pidx, err),
					GraphProfitUSD: opp.EstimatedProfitUSD.StringFixed(2),
					Pipeline:       "detector",
				})
				return fmt.Errorf("detector recheck: directGetReserves pool %d: %w", pidx, err)
			}
			freshReserves[pidx] = res
			// For LB pools: update cached activeId with fresh on-chain value.
			// The bin cache's activeId may be stale (updated only via events),
			// causing simLBSwapMultiBin to traverse wrong bins.
			if pool.PoolType == 4 && res.ActiveId != nil && res.ActiveId.Sign() > 0 {
				if gUpd := a.graph.Load(); gUpd != nil {
					gUpd.UpdateLBActiveID(pidx, uint32(res.ActiveId.Uint64()))
				}
			}
		}

		// V3/Algebra stale price check: reject routes through V3 pools whose sqrtPriceX96
		// implies a price > 20% off from USD-derived reference. Such pools have stale prices
		// (no recent trades) and always revert on eth_call despite appearing profitable.
		avaxP := a.GetNativePriceUSD()
		if gCheck := a.graph.Load(); gCheck != nil && avaxP.IsPositive() {
			for pidx, pool := range poolMap {
				if pool.PoolType != 1 && pool.PoolType != 3 {
					continue
				}
				res := freshReserves[pidx]
				if res == nil {
					continue // no reserves fetched for this pool
				}
				// V3 pool with nil/zero sqrtPriceX96 is dead — reject route.
				if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
					a.detectorDropped.Add(1)
					markRouteFailed("stale")
					logger.Info("[V3_EMPTY] detector recheck: nil/zero sqrtPriceX96",
						logger.String("opp_id", opp.ID),
						logger.Uint64("pool_idx", pidx),
					)
					return fmt.Errorf("detector recheck: V3 pool %d has nil/zero sqrtPriceX96", pidx)
				}
				t0USD := gCheck.getTokenPriceUSDEnhanced(pool.Token0, avaxP)
				t1USD := gCheck.getTokenPriceUSDEnhanced(pool.Token1, avaxP)
				if t0USD.IsZero() || t1USD.IsZero() {
					continue
				}
				expectedRate := t0USD.Div(t1USD)
				q96 := new(big.Int).Lsh(big.NewInt(1), 96)
				sqrtPDec := decimal.NewFromBigInt(res.SqrtPriceX96, 0)
				q96Dec := decimal.NewFromBigInt(q96, 0)
				sqrtPNorm := sqrtPDec.Div(q96Dec)
				priceRaw := sqrtPNorm.Mul(sqrtPNorm)
				decDiff := int32(pool.Decimals0) - int32(pool.Decimals1)
				priceAdj := priceRaw.Mul(decimal.New(1, decDiff))
				// V3 pool with zero derived price — permanently broken.
				if priceAdj.IsZero() {
					a.detectorDropped.Add(1)
					markRouteFailed("stale")
					gCheck.metadataBadPools.Store(pidx, struct{}{})
					logger.Warn("[V3_EMPTY] detector recheck: V3 pool zero derived price — blacklisted",
						logger.String("opp_id", opp.ID),
						logger.Uint64("pool_idx", pidx),
						logger.String("sqrtPriceX96", res.SqrtPriceX96.String()),
					)
					return fmt.Errorf("detector recheck: V3 pool %d has zero derived price", pidx)
				}
				deviation := priceAdj.Sub(expectedRate).Abs().Div(expectedRate)
				// Adaptive threshold matching graph logic (graph.go:1328-1332):
				// 40% for volatile pairs, 20% for stablecoin pairs.
				isStable := isStablecoinAddress(pool.Token0) || isStablecoinAddress(pool.Token1)
				maxStaleDeviation := decimal.NewFromFloat(0.40)
				if isStable {
					maxStaleDeviation = decimal.NewFromFloat(0.20)
				}
				if deviation.GreaterThan(maxStaleDeviation) {
					a.detectorDropped.Add(1)
					markRouteFailed("stale")
					logger.Info("[DETECTOR-RECHECK] DROPPED: V3 pool has stale price",
						logger.String("opp_id", opp.ID),
						logger.Uint64("pool_idx", pidx),
						logger.String("v3_price", priceAdj.StringFixed(8)),
						logger.String("expected_price", expectedRate.StringFixed(8)),
						logger.String("deviation_pct", deviation.Mul(decimal.NewFromInt(100)).StringFixed(1)),
						logger.String("max_deviation_pct", maxStaleDeviation.Mul(decimal.NewFromInt(100)).StringFixed(0)),
						logger.Bool("is_stable_pair", isStable),
					)
					return fmt.Errorf("detector recheck: V3 pool %d has stale price (%.1f%% off, max %.0f%%)", pidx, deviation.Mul(decimal.NewFromInt(100)).InexactFloat64(), maxStaleDeviation.Mul(decimal.NewFromInt(100)).InexactFloat64())
				}
			}
		}

		// Smart liquidity gate + optimal flash amount search.
		// Instead of a crude 10% cap on flash-token reserves (which misses intermediate
		// bottlenecks like tiny MIM pools), use multi-point probing + ternary search
		// to find the optimal flash amount that maximizes profit across ALL pools.
		g := a.graph.Load()
		if g == nil {
			a.detectorDropped.Add(1)
			markRouteFailed("no_profit")
			return fmt.Errorf("detector recheck: graph not loaded")
		}

		// Closure: simulate entire route on fresh reserves, return profit (or nil).
		// debugMode logs per-step details for the smallest amount to diagnose failures.
		var debugOnce bool
		simulateProfit := func(amount *big.Int, debug bool) *big.Int {
			if amount == nil || amount.Sign() <= 0 {
				return nil
			}
			current := new(big.Int).Set(amount)
			for si, step := range steps {
				pidx := step.PoolIndex.Uint64()
				pool := poolMap[pidx]
				res := freshReserves[pidx]
				if pool == nil {
					if debug {
						logger.Info("[RECHECK-DIAG] step failed: pool nil",
							logger.String("opp_id", opp.ID),
							logger.Int("step", si),
							logger.Uint64("pool_idx", pidx),
						)
					}
					return nil
				}
				if res == nil {
					if debug {
						logger.Info("[RECHECK-DIAG] step failed: reserves nil",
							logger.String("opp_id", opp.ID),
							logger.Int("step", si),
							logger.Uint64("pool_idx", pidx),
							logger.Int("pool_type", int(pool.PoolType)),
						)
					}
					return nil
				}
				// For LB pools (type 4): use on-chain getSwapOut for exact quote
				// including real variable fees, bin crossing, and rounding.
				// Our offchain LB sim underestimates fees (baseFee only, no variableFee),
				// causing "Flash: insufficient profit" reverts on-chain.
				var out *big.Int
				usedOnchain := false
				if pool.PoolType == 4 {
					lbOut, lbErr := a.lbGetSwapOut(ctx, pool.Pool, current, step.ZeroForOne)
					if lbErr == nil && lbOut != nil && lbOut.Sign() > 0 {
						out = lbOut
						usedOnchain = true
					} else {
						out = g.simulatePoolSwap(pool, res, step.ZeroForOne, current)
					}
				} else {
					out = g.simulatePoolSwap(pool, res, step.ZeroForOne, current)
				}
				if debug {
					outStr := "nil"
					if out != nil {
						outStr = out.String()
					}
					r0Str, r1Str := "nil", "nil"
					if res.Reserve0 != nil {
						r0Str = res.Reserve0.String()
					}
					if res.Reserve1 != nil {
						r1Str = res.Reserve1.String()
					}
					logger.Info("[RECHECK-DIAG] step simulation",
						logger.String("opp_id", opp.ID),
						logger.Int("step", si),
						logger.Uint64("pool_idx", pidx),
						logger.Int("pool_type", int(pool.PoolType)),
						logger.Bool("zero_for_one", step.ZeroForOne),
						logger.String("amount_in", current.String()),
						logger.String("amount_out", outStr),
						logger.String("reserve0", r0Str),
						logger.String("reserve1", r1Str),
						logger.Uint32("fee", pool.Fee),
						logger.Bool("lb_onchain", usedOnchain),
					)
					// Extra LB diagnostics: show bin-level data for type 4 pools
					if pool.PoolType == 4 {
						rxStr, ryStr, aidStr := "nil", "nil", "nil"
						if res.ReserveX != nil {
							rxStr = res.ReserveX.String()
						}
						if res.ReserveY != nil {
							ryStr = res.ReserveY.String()
						}
						if res.ActiveId != nil {
							aidStr = res.ActiveId.String()
						}
						logger.Info("[RECHECK-DIAG] LB pool details",
							logger.String("opp_id", opp.ID),
							logger.Int("step", si),
							logger.Uint64("pool_idx", pidx),
							logger.String("reserveX", rxStr),
							logger.String("reserveY", ryStr),
							logger.String("activeId", aidStr),
							logger.Int("binStep", int(res.BinStep)),
							logger.Int("dec0", int(pool.Decimals0)),
							logger.Int("dec1", int(pool.Decimals1)),
						)
					}
				}
				if out == nil || out.Sign() <= 0 {
					return nil
				}
				current = out
			}
			profit := new(big.Int).Sub(current, amount)
			// Deduct Aave V3 flash loan fee (5 bps = 0.05%).
			// Contract must repay amount + fee; profit is what remains after repayment.
			aaveFee := new(big.Int).Mul(amount, big.NewInt(5))
			aaveFee.Div(aaveFee, big.NewInt(10000))
			profit.Sub(profit, aaveFee)
			return profit
		}

		// Phase 1: Geometric probing — try flash/10000 .. flash to find profitable points.
		// This naturally handles ALL bottlenecks (not just flash-token reserves)
		// because the simulation covers every pool in the route.
		bestAmount := (*big.Int)(nil)
		bestProfit := (*big.Int)(nil)
		for _, divisor := range []int64{10000, 1000, 100, 10, 3, 1} {
			testAmount := new(big.Int).Div(flashAmount, big.NewInt(divisor))
			if testAmount.Sign() <= 0 {
				continue
			}
			// Debug log for the smallest amount (flash/10000) to see why simulation fails
			debug := !debugOnce
			profit := simulateProfit(testAmount, debug)
			if debug {
				debugOnce = true
			}
			if profit != nil && profit.Sign() > 0 {
				if bestProfit == nil || profit.Cmp(bestProfit) > 0 {
					bestAmount = new(big.Int).Set(testAmount)
					bestProfit = new(big.Int).Set(profit)
				}
			}
		}

		if bestAmount == nil {
			a.detectorDropped.Add(1)
			markRouteFailed("no_profit")
			recheckMs := float64(time.Since(recheckStart).Microseconds()) / 1000.0
			logger.Info("[DETECTOR-RECHECK] DROPPED: no profitable flash amount found",
				logger.String("opp_id", opp.ID),
				logger.String("max_flash_tried", flashAmount.String()),
				logger.String("original_profit_usd", opp.EstimatedProfitUSD.String()),
				logger.Float64("recheck_ms", recheckMs),
			)
			return fmt.Errorf("detector recheck: no profitable flash amount in range")
		}

		// Phase 2: Ternary search around the best point to refine.
		searchLow := new(big.Int).Div(bestAmount, big.NewInt(4))
		if searchLow.Sign() <= 0 {
			searchLow = big.NewInt(1)
		}
		searchHigh := new(big.Int).Mul(bestAmount, big.NewInt(4))
		if searchHigh.Cmp(flashAmount) > 0 {
			searchHigh = new(big.Int).Set(flashAmount)
		}
		lo := new(big.Int).Set(searchLow)
		hi := new(big.Int).Set(searchHigh)
		for iter := 0; iter < 12; iter++ {
			diff := new(big.Int).Sub(hi, lo)
			if diff.Cmp(big.NewInt(3)) < 0 {
				break
			}
			third := new(big.Int).Div(diff, big.NewInt(3))
			mid1 := new(big.Int).Add(lo, third)
			mid2 := new(big.Int).Sub(hi, third)

			p1 := simulateProfit(mid1, false)
			p2 := simulateProfit(mid2, false)

			if p1 != nil && p1.Cmp(bestProfit) > 0 {
				bestAmount = new(big.Int).Set(mid1)
				bestProfit = new(big.Int).Set(p1)
			}
			if p2 != nil && p2.Cmp(bestProfit) > 0 {
				bestAmount = new(big.Int).Set(mid2)
				bestProfit = new(big.Int).Set(p2)
			}

			p1Val := new(big.Int)
			p2Val := new(big.Int)
			if p1 != nil {
				p1Val = p1
			}
			if p2 != nil {
				p2Val = p2
			}
			if p1Val.Cmp(p2Val) >= 0 {
				hi = mid2
			} else {
				lo = mid1
			}
		}

		// Update flash amount to the optimal value found by search
		flashAmount = bestAmount
		freshProfit := bestProfit
		params.FlashAmount = flashAmount
		recheckMs := float64(time.Since(recheckStart).Microseconds()) / 1000.0

		logger.Info("[DETECTOR-RECHECK] optimal flash amount found",
			logger.String("opp_id", opp.ID),
			logger.String("optimal_flash", flashAmount.String()),
			logger.String("optimal_profit_wei", freshProfit.String()),
			logger.Float64("recheck_ms", recheckMs),
		)

		// Convert fresh profit to USD and check against gas cost only.
		avaxPriceUSD := a.GetNativePriceUSD()
		flashDecimals := int32(18) // default for WAVAX
		if len(opp.Path) > 0 && opp.Path[0].TokenInDec > 0 {
			flashDecimals = int32(opp.Path[0].TokenInDec)
		} else if len(steps) > 0 {
			// Fallback: get decimals from pool info (bridged opps may have TokenInDec=0)
			pidx := steps[0].PoolIndex.Uint64()
			if p, ok := poolMap[pidx]; ok {
				if steps[0].ZeroForOne {
					flashDecimals = int32(p.Decimals0)
				} else {
					flashDecimals = int32(p.Decimals1)
				}
			}
		}
		// fallback decimals by well-known token address
		if flashDecimals == 18 {
			switch flashToken {
			case avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe:
				flashDecimals = 6
			case avaxWBTCe, avaxBTCb:
				flashDecimals = 8
			}
		}
		hasLBPool := false
		for _, step := range steps {
			pidx := step.PoolIndex.Uint64()
			if p, ok := poolMap[pidx]; ok && p.PoolType == 4 {
				hasLBPool = true
				break
			}
		}

		// Use the correct USD price for the flash token, not always AVAX price.
		// If flash token is USDC/USDT (stablecoins), profit is already in USD terms.
		// If flash token is WETH.e/WBTC.e, we need their specific USD price.
		flashTokenPriceUSD := avaxPriceUSD // default for WAVAX
		switch flashToken {
		case avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxDAIe:
			flashTokenPriceUSD = decimal.NewFromInt(1) // stablecoins = $1
		case avaxWETHe:
			if g != nil {
				ethPrice := g.getTokenPriceUSDEnhanced(avaxWETHe, avaxPriceUSD)
				if ethPrice.IsPositive() {
					flashTokenPriceUSD = ethPrice
				}
			}
		case avaxWBTCe, avaxBTCb:
			if g != nil {
				btcPrice := g.getTokenPriceUSDEnhanced(flashToken, avaxPriceUSD)
				if btcPrice.IsPositive() {
					flashTokenPriceUSD = btcPrice
				}
			}
		}

		if flashTokenPriceUSD.IsPositive() {
			freshProfitUSD := decimal.NewFromBigInt(freshProfit, -flashDecimals).Mul(flashTokenPriceUSD)
			// Dynamic gas estimate based on hop count (calibrated Feb 2026)
			// Base 80K + per-step ~85K avg
			detectorGasEstimate := int64(80_000 + len(steps)*85_000)
			a.lastBaseFeeMu.RLock()
			realBaseFee := a.lastBaseFee
			a.lastBaseFeeMu.RUnlock()
			var estimatedGasAVAX decimal.Decimal
			if realBaseFee != nil && realBaseFee.Sign() > 0 {
				estimatedGasAVAX = decimal.NewFromBigInt(realBaseFee, -18).Mul(decimal.NewFromInt(detectorGasEstimate))
			} else {
				// Use decimal arithmetic instead of float64 .
				// Fallback: assume 0.3 gwei (0.3e-9 AVAX) per gas unit.
				estimatedGasAVAX = decimal.NewFromInt(detectorGasEstimate).Mul(decimal.RequireFromString("0.0000000003"))
			}
			estimatedGasUSD := estimatedGasAVAX.Mul(avaxPriceUSD)

			if freshProfitUSD.LessThan(estimatedGasUSD) {
				a.detectorDropped.Add(1)
				markRouteFailed("no_profit")
				logger.Info("[DETECTOR-RECHECK] DROPPED: profit below gas cost",
					logger.String("opp_id", opp.ID),
					logger.String("flash_amount", flashAmount.String()),
					logger.String("fresh_profit_usd", freshProfitUSD.StringFixed(6)),
					logger.String("gas_cost_usd", estimatedGasUSD.StringFixed(6)),
					logger.Float64("recheck_ms", recheckMs),
				)
				return fmt.Errorf("detector recheck: profit $%s < gas $%s",
					freshProfitUSD.StringFixed(4), estimatedGasUSD.StringFixed(4))
			}

			logger.Info("[DETECTOR-RECHECK] PROFITABLE ROUTE",
				logger.String("opp_id", opp.ID),
				logger.String("flash_amount", flashAmount.String()),
				logger.String("fresh_profit_usd", freshProfitUSD.StringFixed(6)),
				logger.String("fresh_profit_wei", freshProfit.String()),
				logger.String("gas_cost_usd", estimatedGasUSD.StringFixed(6)),
				logger.String("spread_pct", opp.SpreadPct.StringFixed(4)),
				logger.Bool("has_lb", hasLBPool),
				logger.Float64("recheck_ms", recheckMs),
				logger.Int("steps", len(steps)),
			)
		}

		a.detectorPassRecheck.Add(1)
		logger.Info("[DETECTOR-RECHECK] PASSED: fresh reserves confirm profit",
			logger.String("opp_id", opp.ID),
			logger.String("flash_amount", flashAmount.String()),
			logger.String("fresh_profit", freshProfit.String()),
			logger.String("original_profit_usd", opp.EstimatedProfitUSD.String()),
			logger.Float64("recheck_ms", recheckMs),
			logger.Int("steps", len(steps)),
			logger.Bool("has_lb", hasLBPool),
		)
	}

	// Step 6: Full on-chain simulation via eth_call on executeWithoutCheck (FREE).
	// Unlike simulateRoute (reads reserves only), this performs the FULL execution:
	// flash loan → real token transfers → swap calls → profit check.
	// Catches fee-on-transfer tokens, paused contracts, blacklists, reentrancy guards.
	{
		simParams := ArbParamsInput{
			FlashToken:  params.FlashToken,
			FlashAmount: flashAmount,
			Steps:       steps,
			MinProfit:   big.NewInt(0), // just require no revert
			Deadline:    big.NewInt(time.Now().Add(60 * time.Second).Unix()),
			FlashSource: params.FlashSource,
		}
		simCtx, simCancel := context.WithTimeout(ctx, 3*time.Second)
		onchainProfit, simErr := a.callExecuteSimulation(simCtx, simParams)
		simCancel()
		if simErr != nil {
			markRouteFailed("sim_revert")
			a.totalReverts.Add(1)
			a.monitorEvents.Add(MonitorEvent{
				Time:      time.Now().UTC().Format(time.RFC3339Nano),
				Type:      "exec_revert",
				Chain:     "avalanche",
				Route:     routeKey,
				ProfitUSD: opp.EstimatedProfitUSD.StringFixed(2),
				BlockNum:  a.lastBlock.Load(),
				Pipeline:  "detector",
			})
			emitEval(a.onchainEvalCh, OnchainEvalEvent{
				Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "avalanche",
				Route: routeKey, Status: "sim_fail", BlockNum: a.lastBlock.Load(),
				Reason:         simErr.Error()[:min(len(simErr.Error()), 120)],
				GraphProfitUSD: opp.EstimatedProfitUSD.StringFixed(2),
				Pipeline:       "detector",
			})
			logger.Info("[DETECTOR-EXEC] eth_call executeWithoutCheck FAILED — not sending tx",
				logger.String("opp_id", opp.ID),
				logger.String("route_key", routeKey),
				logger.String("error", simErr.Error()),
			)
			// Always blacklist non-base tokens on revert (threshold in blacklistToken protects legit ones)
			{
				seen := make(map[common.Address]bool)
				for _, leg := range opp.Path {
					for _, addr := range []string{leg.TokenIn, leg.TokenOut} {
						tokenAddr := common.HexToAddress(addr)
						if !seen[tokenAddr] {
							seen[tokenAddr] = true
							a.blacklistToken(tokenAddr)
						}
					}
				}
			}
			// Track pool failures so repeatedly-reverting pools get deactivated
			a.trackPoolExecFailure(&AvalancheOpportunity{Steps: steps}, a.lastBlock.Load())
			return fmt.Errorf("detector: eth_call execute sim failed: %w", simErr)
		}
		// Log profit comparison for diagnostics (especially LB routes)
		if onchainProfit != nil && onchainProfit.Sign() > 0 {
			hasLBInRoute := false
			a.poolsMu.RLock()
			ptByIdx := make(map[uint64]uint8, len(a.pools))
			for _, p := range a.pools {
				ptByIdx[p.Index] = p.PoolType
			}
			a.poolsMu.RUnlock()
			for _, step := range steps {
				if step.PoolIndex != nil {
					if pt, ok := ptByIdx[step.PoolIndex.Uint64()]; ok && pt == 4 {
						hasLBInRoute = true
						break
					}
				}
			}

			routeType := "v2"
			if hasLBInRoute {
				routeType = "lb"
			}
			logger.Info("[DETECTOR-EXEC] eth_call profit",
				logger.String("opp_id", opp.ID),
				logger.String("type", routeType),
				logger.String("onchain_profit_wei", onchainProfit.String()),
				logger.String("offchain_profit_usd", opp.EstimatedProfitUSD.String()),
				logger.String("flash_amount", flashAmount.String()),
			)
		} else {
			logger.Info("[DETECTOR-EXEC] eth_call executeWithoutCheck OK — sending tx",
				logger.String("opp_id", opp.ID),
				logger.String("flash_amount", flashAmount.String()),
			)
		}

		// Set MinProfit to adaptive % of on-chain simulated profit.
		// This prevents sandwich attacks by requiring the contract to return meaningful profit.
		// Simulation used MinProfit=0 to check feasibility; real TX needs MEV protection.
		if onchainProfit != nil && onchainProfit.Sign() > 0 {
			// Use adaptive competition pct (60-90%) of simulated profit
			adjustedMinProfit := new(big.Int).Mul(onchainProfit, big.NewInt(adaptivePct))
			adjustedMinProfit.Div(adjustedMinProfit, big.NewInt(100))
			params.MinProfit = adjustedMinProfit
			logger.Info("[DETECTOR-EXEC] MinProfit set from simulation",
				logger.String("opp_id", opp.ID),
				logger.String("onchain_profit", onchainProfit.String()),
				logger.String("min_profit", adjustedMinProfit.String()),
				logger.Int64("adaptive_pct", adaptivePct),
			)
		} else {
			// Fallback: 50% of flashAmount * 0.1% (conservative floor)
			fallbackMin := new(big.Int).Div(flashAmount, big.NewInt(2000))
			params.MinProfit = fallbackMin
			logger.Warn("[DETECTOR-EXEC] MinProfit fallback (no sim profit)",
				logger.String("opp_id", opp.ID),
				logger.String("min_profit", fallbackMin.String()),
			)
		}
	}

	// Step 7: Estimate gas limit via RPC.
	gasLimit, gasErr := a.estimateGasForParams(ctx, params)
	if gasErr != nil {
		logger.Warn("[DETECTOR-EXEC] estimateGas failed, using step-based fallback",
			logger.String("opp_id", opp.ID),
			logger.Err(gasErr),
		)
		gasLimit = gasLimitForHops(len(steps))
	}

	logger.Info("Detector opportunity sending after simulation + recheck",
		logger.String("opp_id", opp.ID),
		logger.Uint64("gas_limit", gasLimit),
		logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
		logger.Int("steps", len(steps)),
	)

	// Step 8: Execute the trade
	result.ContractAddress = a.contractAddr.Hex()
	result.FlashLoanSource = "balancer"
	if flashSource == 1 {
		result.FlashLoanSource = "aave_v3"
	}

	prep := a.prefetchExecutionData(ctx)
	if prep.err != nil {
		return fmt.Errorf("failed to prepare execution: %w", prep.err)
	}

	txHash, profit, txGasUsed, execErr := a.sendExecuteWithPrefetch(ctx, params, prep)
	if execErr != nil {
		// Resync local nonce on failure
		go a.resyncLocalNonce(ctx)

		result.Status = ExecutionStatusFailed
		result.Error = execErr.Error()
		result.GasUsed = txGasUsed
		// Record route failure so it's skipped for the next N blocks
		markRouteFailedEntry(a.failedRoutes, &a.failedRoutesMu, routeKey, a.lastBlock.Load(), "tx_fail")
		logger.Warn("[DETECTOR-EXEC] TX FAILED — route added to failedRoutes",
			logger.String("opp_id", opp.ID),
			logger.String("route_key", routeKey),
			logger.String("error", execErr.Error()),
		)

		// Blacklist non-base tokens on ANY revert (honeypot or otherwise).
		// blacklistToken() internally skips well-known tokens (WAVAX, USDC, etc.)
		{
			var honeypotTokens []string
			for _, leg := range opp.Path {
				for _, addr := range []string{leg.TokenIn, leg.TokenOut} {
					if addr == "" {
						continue
					}
					tokenAddr := common.HexToAddress(addr)
					a.blacklistToken(tokenAddr)
					honeypotTokens = append(honeypotTokens, strings.ToLower(addr))
				}
			}
			logger.Warn("[DETECTOR-EXEC] revert detected — tokens blacklisted",
				logger.String("opp_id", opp.ID),
				logger.Int("tokens_blacklisted", len(honeypotTokens)),
			)
			if a.onHoneypotDetected != nil && len(honeypotTokens) > 0 {
				a.onHoneypotDetected(opp.Chain, honeypotTokens)
			}
		}

		return fmt.Errorf("execution failed: %w", execErr)
	}

	// SUCCESS — increment local nonce
	a.incrementLocalNonce()

	result.Status = ExecutionStatusConfirmed
	result.TxHash = txHash.Hex()
	if profit != nil {
		// Convert raw profit to USD using flash token decimals and price
		profitDecimals := int32(18)
		if len(opp.Path) > 0 && opp.Path[0].TokenInDec > 0 {
			profitDecimals = int32(opp.Path[0].TokenInDec)
		} else {
			// Fallback: look up decimals from pool info
			a.poolsMu.RLock()
			if len(steps) > 0 {
				pidx := steps[0].PoolIndex.Uint64()
				for pi := range a.pools {
					if a.pools[pi].Index == pidx {
						if steps[0].ZeroForOne {
							profitDecimals = int32(a.pools[pi].Decimals0)
						} else {
							profitDecimals = int32(a.pools[pi].Decimals1)
						}
						break
					}
				}
			}
			a.poolsMu.RUnlock()
		}
		profitTokenAmount := decimal.NewFromBigInt(profit, -profitDecimals)
		// Determine flash token USD price for profit conversion
		avaxP := a.GetNativePriceUSD()
		ftPriceUSD := avaxP
		switch flashToken {
		case avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxDAIe:
			ftPriceUSD = decimal.NewFromInt(1)
		case avaxWETHe:
			if gp := a.graph.Load(); gp != nil {
				if ep := gp.getTokenPriceUSDEnhanced(avaxWETHe, avaxP); ep.IsPositive() {
					ftPriceUSD = ep
				}
			}
		case avaxWBTCe, avaxBTCb:
			if gp := a.graph.Load(); gp != nil {
				if bp := gp.getTokenPriceUSDEnhanced(flashToken, avaxP); bp.IsPositive() {
					ftPriceUSD = bp
				}
			}
		}
		result.ActualProfitUSD = profitTokenAmount.Mul(ftPriceUSD)
	}

	// Calculate gas cost in USD from actual gasUsed
	result.GasUsed = txGasUsed
	if txGasUsed > 0 {
		avaxPrice := a.GetNativePriceUSD()
		a.lastBaseFeeMu.RLock()
		realBaseFee := a.lastBaseFee
		a.lastBaseFeeMu.RUnlock()
		if realBaseFee != nil && realBaseFee.Sign() > 0 && avaxPrice.IsPositive() {
			gasAVAX := decimal.NewFromBigInt(realBaseFee, -18).Mul(decimal.NewFromInt(int64(txGasUsed)))
			result.GasCostUSD = gasAVAX.Mul(avaxPrice)
			result.ActualProfitUSD = result.ActualProfitUSD.Sub(result.GasCostUSD)
		}
	}

	a.detectorExecuted.Add(1)

	a.monitorEvents.Add(MonitorEvent{
		Time:         time.Now().UTC().Format(time.RFC3339Nano),
		Type:         "tx_sent",
		Chain:        "avalanche",
		Route:        routeKey,
		ProfitUSD:    result.ActualProfitUSD.StringFixed(2),
		BlockNum:     a.lastBlock.Load(),
		Pipeline:     "detector",
		NetProfitUSD: result.ActualProfitUSD.StringFixed(4),
	})
	emitEval(a.onchainEvalCh, OnchainEvalEvent{
		Time:           time.Now().UTC().Format(time.RFC3339Nano),
		Chain:          "avalanche",
		Route:          routeKey,
		Status:         "tx_sent",
		BlockNum:       a.lastBlock.Load(),
		GraphProfitUSD: opp.EstimatedProfitUSD.StringFixed(4),
		NetProfitUSD:   result.ActualProfitUSD.StringFixed(4),
		Pipeline:       "detector",
	})

	logger.Info("Detector opportunity EXECUTED via FlashBot!",
		logger.String("opp_id", opp.ID),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("profit_wei", profit.String()),
		logger.String("profit_usd", result.ActualProfitUSD.String()),
		logger.String("gas_cost_usd", result.GasCostUSD.String()),
		logger.Uint64("gas_used", txGasUsed),
	)

	return nil
}

// GetAllReservesSnapshot returns all known reserves.
// Layer order (later wins): persistentReserves → a.reserves → eventCache.
// persistentReserves is the primary source (~65K pools, never cleared).
func (a *AvalancheOnchainExecutor) GetAllReservesSnapshot() map[uint64]*OnchainReserveData {
	// Start from persistent reserves (always has full data after warmup)
	a.persistentReservesMu.RLock()
	result := make(map[uint64]*OnchainReserveData, len(a.persistentReserves)+256)
	for idx := range a.persistentReserves {
		data := a.persistentReserves[idx]
		if data.Success {
			result[idx] = &data
		}
	}
	a.persistentReservesMu.RUnlock()

	// Overlay RPC scan reserves (may be fresher for some pools)
	a.reservesMu.RLock()
	for i := range a.reserves {
		data := a.reserves[i]
		if data.Success {
			result[data.PoolIndex] = &data
		}
	}
	a.reservesMu.RUnlock()

	// Overlay event cache (freshest data from events)
	a.eventCacheMu.RLock()
	for idx, cached := range a.eventCache {
		data := cached.Data
		result[idx] = &data
	}
	a.eventCacheMu.RUnlock()
	return result
}
