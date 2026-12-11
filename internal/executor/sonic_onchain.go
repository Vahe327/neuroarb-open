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
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/pkg/logger"
)

//  SONIC ON-CHAIN EXECUTOR
//
//  Dedicated executor for Sonic (chain ID 146, ~0.5s blocks, EIP-1559) on-chain
//  arbitrage via the ArbitrumFlashBot smart contract.
//
//  Architecture (same as Avalanche, adapted for Sonic):
//    1. Subscribe to newHeads via WebSocket (~0.5s blocks)
//    2. On each block: eth_getLogs for Sync/Swap events → update reserves
//    3. Evaluate precomputed routes via SonicGraph
//    4. eth_call executeWithoutCheck to simulate (FREE)
//    5. If profitable after gas: send real tx via DynamicFeeTx (EIP-1559)
//
//  Key differences from Avalanche:
//    - Only 3 pool types: V2 (0), V3 (1), Solidly (2) — no LB, Algebra, BalancerV3
//    - 5 DEXes vs 15+ on Avalanche
//    - Block time 0.5s (fastest) → stale timeout 15s, bg refresh every 200 blocks
//    - Gas: wS (Wrapped Sonic), typical 50-200 gwei
//    - Flash: BEETS Vault (0% fee), Aave V3 (5 bps backup)
//
//  All dollar amounts use decimal.Decimal. All on-chain amounts use *big.Int.
//  No float64 for money calculations .

// Sonic-specific file paths for persistent state.
const (
	sonicBlacklistPath     = "data/sonic_blacklist.json"
	sonicPoolFailsPath     = "data/sonic_pool_deactivations.json"
	sonicTempBlacklistPath = "data/sonic_temp_blacklist.json"
	sonicDebugLogPath      = "logs/sonic_debug.jsonl"
)

// sonicSafeTokens are well-known Sonic tokens that must NEVER be blacklisted.
// Note: sonicSafeTokens (in sonic_pool_sync.go) is the broader set for V3 pool discovery.
var sonicSafeTokens = []common.Address{
	// Core native + LSTs
	sonicWS,  // Wrapped Sonic (native)
	sonicStS, // stS (staked Sonic)
	sonicWOS, // wOS (Wrapped Origin Sonic)
	// Stablecoins
	sonicUSDC,    // USDC
	sonicUSDT,    // USDT
	sonicScUSD,   // scUSD (Rings)
	sonicAxlUSDC, // axlUSDC (Axelar)
	sonicFrxUSD,  // frxUSD (Frax)
	sonicEURC,    // EURC.e (Circle EUR)
	// Blue-chip
	sonicWETH,  // WETH
	sonicWBTC,  // WBTC
	sonicScETH, // scETH (Rings ETH)
	// BTC derivatives
	sonicSolvBTC, // SolvBTC
	sonicLBTC,    // LBTC (Lombard)
	// DeFi tokens
	sonicSTG,    // STG (Stargate)
	sonicBEETS,  // BEETS (Beethoven X)
	sonicSHADOW, // SHADOW (Shadow DEX)
	sonicEQUAL,  // EQUAL (Equalizer)
	sonicSWPx,   // SWPx (SwapX)
	sonicSILO,   // SILO (Silo Finance)
	sonicBOO,    // BOO (SpookySwap)
}

// sonicSafeTokenSet is a map version of sonicSafeTokens for O(1) lookup.
// Used to prevent safe/base tokens from being added to scan blacklist.
var sonicSafeTokenSet = func() map[common.Address]bool {
	m := make(map[common.Address]bool, len(sonicSafeTokens))
	for _, addr := range sonicSafeTokens {
		m[addr] = true
	}
	return m
}()

// Sonic event topic hashes for reserve updates.
// Only V2/Solidly Sync and V3 Swap — no LB on Sonic.
var (
	sonicSyncTopicV2 = crypto.Keccak256Hash([]byte("Sync(uint112,uint112)"))
	sonicSwapTopicV3 = crypto.Keccak256Hash([]byte("Swap(address,address,int256,int256,uint160,uint128,int24)"))
)

// sonicGasLimitForHops returns gas limit for Sonic simulations and TXs.
// Sonic has tokens with expensive transfer hooks (1M+ gas per call), so we
// need much higher limits than Avalanche/BSC (which cap at 1.5M).
//
// Base: 500K (flash loan overhead + setup)
// Per hop: 800K (worst case: hook token transfer + Solidly K-check + swap)
// Cap: 8M (Sonic block gas limit is ~30M, keep well under)
func sonicGasLimitForHops(numHops int) uint64 {
	if numHops < 2 {
		numHops = 2
	}
	limit := uint64(500_000) + uint64(numHops)*800_000
	if limit > 8_000_000 {
		limit = 8_000_000
	}
	return limit
	// 2 hops: 2.1M
	// 3 hops: 2.9M
	// 4 hops: 3.7M
}

// Known Sonic contract custom error selectors for revert reason parsing.
var sonicContractErrors = map[string]string{
	"82b42900": "Unauthorized",
	"ab35696f": "ContractPaused",
	"37ed32e8": "ReentrantCall",
	"9a36fd9c": "InvalidPhase",
	"1ab7da6b": "DeadlineExpired",
	"c5fb504c": "GasPriceTooHigh",
	"4e88422a": "InsufficientProfit",
	"2083cd40": "InvalidPool",
	"7862e959": "InvalidBatchSize",
	"71815202": "PoolNotActive",
	"e6c4247b": "InvalidAddress",
	"90b8ec18": "TransferFailed",
	"81ceff30": "SwapFailed",
	"ced0f98c": "InvalidCallbackCaller",
	"25f20c6d": "NoStepsProvided",
	"e61debdd": "InvalidStepIndex",
	"a932492f": "Solidly_K_invariant",
	"4e487b71": "Panic",
}

// parseSonicRevertReason decodes revert data from eth_call error into human-readable string.
// Handles Error(string), Panic(uint256), custom errors, and raw "K" Solidly reverts.
func parseSonicRevertReason(errStr string) string {
	// Common patterns in go-ethereum error messages
	errLower := strings.ToLower(errStr)

	// Check for "execution reverted: <reason>" pattern
	if idx := strings.Index(errLower, "execution reverted: "); idx >= 0 {
		reason := errStr[idx+len("execution reverted: "):]
		if reason != "" {
			return reason
		}
	}

	// Check for known custom error selectors in hex data
	// Pattern: "data":"0x<8-char selector>"
	for selector, name := range sonicContractErrors {
		if strings.Contains(errStr, selector) {
			return name
		}
	}

	// Check for Solidly K invariant
	if strings.Contains(errStr, ": K") || strings.HasSuffix(errStr, "K") {
		return "Solidly_K_invariant"
	}

	// Check for out of gas
	if strings.Contains(errLower, "out of gas") || strings.Contains(errLower, "gas required exceeds") {
		return "OutOfGas"
	}

	// Check for known string errors from require()
	for _, known := range []string{
		"Flash: insufficient profit",
		"V2: zero output",
		"Solidly: zero output",
		"Swap: slippage exceeded",
	} {
		if strings.Contains(errStr, known) {
			return strings.ReplaceAll(known, " ", "_")
		}
	}

	return "unknown"
}

// isNormalSimRevert returns true if the revert reason indicates a normal arbitrage
// failure (price moved, insufficient profit, amount too large) — NOT a broken pool.
// These should NOT trigger pool deactivation.
func isNormalSimRevert(reason, rawErr string) bool {
	switch reason {
	case "Flash:_insufficient_profit",
		"Flash: insufficient profit",
		"V3Flash:_insufficient_profit",
		"TransferFailed",
		"V2:_zero_output",
		"Solidly:_zero_output",
		"Solidly_K_invariant",
		"Swap:_slippage_exceeded",
		"InsufficientProfit",
		"DeadlineExpired",
		"Panic":
		return true
	}
	// Algebra "AS" = AmountSpecified too large for liquidity
	if strings.Contains(rawErr, ": AS") || strings.HasSuffix(rawErr, "AS") {
		return true
	}
	// Arithmetic overflow/underflow = amount calculation issue, not broken pool
	if strings.Contains(rawErr, "arithmetic underflow") || strings.Contains(rawErr, "arithmetic overflow") {
		return true
	}
	return false
}

// sonicStakedTokens maps LST/staked token addresses that produce phantom profits.
// These tokens have internal exchange rates (stS/wS, etc.) that cause Go sim
// to miscalculate vs on-chain Solidly K invariant.
var sonicStakedTokens = map[common.Address]bool{
	sonicStS: true, // staked Sonic — internal wS/stS exchange rate
	sonicWOS: true, // Wrapped Origin Sonic — internal exchange rate
}

// phantomRouteEntry tracks a route that may be producing phantom profits.
type phantomRouteEntry struct {
	ProfitBucket string // rounded profit (e.g. "359.59") — same bucket = likely phantom
	FirstBlock   uint64
	LastBlock    uint64
	Count        int // consecutive blocks with same profit bucket
}

// flashSourceResult holds the full flash source determination including pool/fee for V3/V2 flash.
type flashSourceResult struct {
	Source      uint8
	FlashPool   *common.Address // non-nil for source 2 (V3 flash) and 3 (DEX V2 flash swap)
	FlashFeeBps *big.Int        // non-nil for source 3 (DEX V2 flash swap fee in bps)
	Err         error           // non-nil when no flash source has sufficient liquidity
}

// flashSourceCacheEntry caches flash source determination per token.
type flashSourceCacheEntry struct {
	Result flashSourceResult
	Block  uint64
}

// SonicOnchainExecutor handles on-chain arbitrage on Sonic.
type SonicOnchainExecutor struct {
	executor  *Executor
	evmClient *evm.EVMClient

	contractAddr common.Address // ArbitrumFlashBot contract on Sonic
	beetsVault   common.Address // BEETS Vault (Balancer V2 fork, 0% flash)
	aavePool     common.Address // Aave V3 Pool on Sonic (5 bps flash)

	contractABI abi.ABI // SonicFlashBotABI (with V3 flash + DEX V2 flash swap support)

	// Pool registry (mirrors contract state)
	pools            []OnchainPoolInfo
	poolsMu          sync.RWMutex
	maxContractIndex atomic.Uint64 // highest known contract pool index (for FastTrackNewPool)

	// Reserve snapshot
	reserves   []OnchainReserveData
	reservesMu sync.RWMutex
	lastBlock  atomic.Uint64

	// Graph: atomic.Pointer for lock-free reads from blockLoop
	graph atomic.Pointer[SonicGraph]

	// Event cache (WS subscription for Sync/Swap events)
	eventCache      map[uint64]*CachedReserve
	eventCacheMu    sync.RWMutex
	poolAddrToIndex map[common.Address]uint64
	poolAddrIndexMu sync.RWMutex

	// Persistent reserves: NEVER cleared, only updated/merged.
	persistentReserves   map[uint64]OnchainReserveData
	persistentReservesMu sync.RWMutex

	// Indices that cause scanReserves to revert (e.g. ABI decode mismatch in Solidity try/catch)
	badScanIndices      map[uint64]bool
	badScanIndicesMu    sync.RWMutex
	badScanProbeRunning atomic.Int32 // 1 = background probe in progress
	badScanProbed       atomic.Int32 // 1 = probe completed at least once

	// Pool syncer for live discovery
	poolSyncer *SonicPoolSyncer

	// Cached wS price (from RPC fallback, refreshed every 30s)
	wsPriceCacheMu sync.RWMutex
	wsPriceCache   decimal.Decimal
	wsPriceCacheAt time.Time

	// Previous block reserves snapshot — for detecting actually-changed pools
	prevReserves   map[uint64]*OnchainReserveData
	prevReservesMu sync.RWMutex

	// DexScreener price cache — background fetcher for tokens without on-chain price
	dexScreenerPrices   map[common.Address]decimal.Decimal
	dexScreenerPricesMu sync.RWMutex

	// Configuration
	scanPoolsMax      int
	minProfitAfterGas decimal.Decimal
	maxFlashAmountUSD decimal.Decimal
	maxGasPrice       *big.Int
	maxHops           int // max hop count for route precomputation (default 3)

	// Failed route cache with reason-based cooldown
	failedRoutes   map[string]*failedRouteEntry
	failedRoutesMu sync.RWMutex

	// Session-level route blacklist (reset on restart)
	sessionBlacklistRoutes   map[string]string
	sessionBlacklistRoutesMu sync.RWMutex

	// Phantom route detector: tracks routes showing same profit across blocks.
	// Key = route signature, value = {profit bucket, consecutive blocks seen}.
	// If same profit appears 20+ consecutive blocks → phantom, session-blacklist.
	phantomTracker   map[string]*phantomRouteEntry
	phantomTrackerMu sync.Mutex

	// Scan blacklist: tokens that failed simulation (TTL blocks)
	scanBlacklist   map[common.Address]uint64
	scanBlacklistMu sync.RWMutex

	// Honeypot blacklist: tokens confirmed as honeypots (TTL-based)
	blacklistedTokens   map[common.Address]time.Time
	blacklistedTokensMu sync.RWMutex

	// Failure counter per token
	tokenFailures   map[common.Address]int
	tokenFailuresMu sync.RWMutex

	// Persistent blacklist: tokens confirmed as honeypots (survives restarts)
	permanentBlacklist   map[common.Address]permBlacklistEntry
	permanentBlacklistMu sync.RWMutex

	// Gas failure counter per token
	gasFailCount   map[common.Address]int
	gasFailCountMu sync.Mutex

	// Per-token insufficient profit failure counter (fee-on-transfer detection)
	insufProfitTokenCount   map[common.Address]int
	insufProfitTokenCountMu sync.Mutex

	// Dead pool tracking
	deadPoolConsecutive map[uint64]uint32
	deadPoolSkipUntil   map[uint64]uint64
	deadPoolMu          sync.Mutex

	// Pool-level exec failure tracking with exponential backoff
	poolExecFails   map[uint64]*poolFailState
	poolExecFailsMu sync.Mutex

	// Scan concurrency guard
	scanInProgress  atomic.Int32
	bgRefreshActive atomic.Int32 // 1 = background scanReserves multicall in progress

	// Latest block base fee
	lastBaseFee   *big.Int
	lastBaseFeeMu sync.RWMutex

	// Price cache rebuild throttle — prices change <0.1% per block,
	// no need to iterate 12K+ pools with decimal math every block.
	// Only accessed from blockLoop goroutine (single writer) — no mutex needed.
	lastPriceBuildBlock uint64

	// Circuit breaker — pauses execution after consecutive on-chain reverts
	cbMu               sync.Mutex
	cbConsecutiveFails int
	cbPauseUntil       time.Time

	// Fire-and-forget pending TX tracking (one TX at a time)
	pendingTxMu        sync.Mutex
	pendingTxActive    bool
	pendingTxHash      common.Hash
	pendingTxNonce     uint64
	pendingTxBlock     uint64
	pendingTxSentAt    time.Time
	pendingTxRoute     string
	pendingTxProfitUSD string

	// Local nonce tracking (avoid RPC per TX)
	localNonceMu    sync.Mutex
	localNonceValue uint64
	localNonceValid bool

	// Pre-built TX template (background refresh)
	txTemplateMu    sync.RWMutex
	txTemplateReady bool
	txTemplateData  struct {
		gasFeeCap    *big.Int
		gasTipCap    *big.Int
		chainID      *big.Int
		contractAddr common.Address
		walletAddr   common.Address
	}

	// Callbacks
	onReservesScanned   func([]OnchainReserveData, map[uint64]*OnchainPoolInfo)
	onReservesScannedMu sync.RWMutex
	onOppsFound         func([]*SonicOpportunity, map[uint64]*OnchainPoolInfo, uint64)
	onOppsFoundMu       sync.RWMutex
	onHoneypotDetected  func(chain string, tokenAddrs []string)

	// Stats
	totalScans    atomic.Uint64
	totalOpps     atomic.Uint64
	totalExecuted atomic.Uint64
	totalReverts  atomic.Uint64
	totalProfit   *big.Int
	totalProfitMu sync.Mutex
	lastScanTime  atomic.Int64

	// Pre-flight reserve refresh counters
	totalPreflightPass   atomic.Uint64
	totalPreflightReject atomic.Uint64

	// Competition adaptive discount
	competitionWins    atomic.Uint64
	competitionTotal   atomic.Uint64
	competitionResetAt atomic.Int64

	// Hourly unique route stats
	hourlyRoutes   map[string]struct{}
	hourlyRoutesMu sync.Mutex
	hourlyReset    time.Time

	// Detector pipeline stats
	totalDetectorReceived atomic.Uint64
	totalDetectorSimFail  atomic.Uint64
	totalDetectorExecuted atomic.Uint64

	// Monitor: event ring buffer + cycle timing
	monitorEvents      monitorEventBuffer
	onchainEvalCh      chan OnchainEvalEvent
	lastCycleTiming    atomic.Pointer[MonitorCycleTiming]
	lastScanDurationMs atomic.Int64

	// Debug file logger
	debugLog   *os.File
	debugLogMu sync.Mutex

	// Flash source cache: avoids RPC per-opportunity (BEETS balance rarely changes)
	flashSourceCache   map[common.Address]flashSourceCacheEntry
	flashSourceCacheMu sync.RWMutex

	// Wallet balance cache: avoids GetBalance RPC per TX send
	walletBalanceCache   *big.Int
	walletBalanceCacheMu sync.RWMutex

	// Mempool scanner (defined in sonic_mempool.go)
	mempoolScanner *SonicMempoolScanner

	// Background refresh cancellation (one goroutine, killed on reconnect)
	bgRefreshCancel context.CancelFunc

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool

	config *config.Config
}

// NewSonicOnchainExecutor creates a new on-chain executor for Sonic.
func NewSonicOnchainExecutor(
	exec *Executor,
	contractAddr string,
	cfg *config.Config,
) (*SonicOnchainExecutor, error) {
	if contractAddr == "" {
		return nil, fmt.Errorf("sonic flash bot contract address is empty")
	}
	if !common.IsHexAddress(contractAddr) {
		return nil, fmt.Errorf("invalid sonic flash bot contract address: %s", contractAddr)
	}

	evmClient, ok := exec.evmClients["sonic"]
	if !ok || evmClient == nil {
		return nil, fmt.Errorf("sonic EVM client not available in executor")
	}

	parsedABI, err := abi.JSON(strings.NewReader(SonicFlashBotABI))
	if err != nil {
		return nil, fmt.Errorf("parse SonicFlashBot ABI: %w", err)
	}

	// Configuration defaults for Sonic
	scanPoolsMax := 5000
	minProfitAfterGas := decimal.RequireFromString("0.0001") // Min $0.0001 profit after gas (Sonic: ultra-cheap gas + 90% FeeM refund)
	if cfg.Executor.MinProfitAfterGasSonicUSD > 0 {
		minProfitAfterGas = decimal.NewFromFloat(cfg.Executor.MinProfitAfterGasSonicUSD)
	} else if cfg.Executor.MinProfitAfterGasUSD > 0 {
		minProfitAfterGas = decimal.NewFromFloat(cfg.Executor.MinProfitAfterGasUSD)
	}
	maxFlashAmountUSD := decimal.NewFromInt(500000)
	maxGasPriceVal := cfg.Executor.MaxGasPriceSonic
	if maxGasPriceVal == 0 {
		maxGasPriceVal = 200_000_000_000 // 200 gwei default for Sonic
	}
	maxGasPrice := new(big.Int).SetUint64(maxGasPriceVal)

	s := &SonicOnchainExecutor{
		executor:     exec,
		evmClient:    evmClient,
		contractAddr: common.HexToAddress(contractAddr),
		beetsVault:   common.HexToAddress("0xBA12222222228d8Ba445958a75a0704d566BF2C8"),
		aavePool:     common.HexToAddress("0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3"),
		contractABI:  parsedABI,

		pools:    make([]OnchainPoolInfo, 0),
		reserves: make([]OnchainReserveData, 0),

		eventCache:      make(map[uint64]*CachedReserve, 2048),
		poolAddrToIndex: make(map[common.Address]uint64),

		persistentReserves: make(map[uint64]OnchainReserveData, 16384),
		badScanIndices: func() map[uint64]bool {
			// Known bad indices: Algebra pools with non-standard globalState() signature
			// that cause Solidity ABI decode panic inside try/catch.
			// Discovered via binary search over allPools[0..12255].
			bad := map[uint64]bool{}
			for _, idx := range []uint64{
				541, 897, 3663, 4398, 4521, 4566, 4601, 5197, 5686, 6573,
				6795, 7059, 7335, 7674, 8089, 8913, 9063, 9528, 9921,
				10800, 10831, 10890, 11219, 11327, 11351, 11780, 11999, 12147,
			} {
				bad[idx] = true
			}
			return bad
		}(),

		failedRoutes: make(map[string]*failedRouteEntry, 128),

		sessionBlacklistRoutes: make(map[string]string, 64),
		phantomTracker:         make(map[string]*phantomRouteEntry, 64),
		scanBlacklist:          make(map[common.Address]uint64, 128),

		blacklistedTokens:     make(map[common.Address]time.Time, 128),
		tokenFailures:         make(map[common.Address]int, 128),
		permanentBlacklist:    make(map[common.Address]permBlacklistEntry, 128),
		gasFailCount:          make(map[common.Address]int, 128),
		insufProfitTokenCount: make(map[common.Address]int, 128),

		deadPoolConsecutive: make(map[uint64]uint32, 1024),
		deadPoolSkipUntil:   make(map[uint64]uint64, 1024),
		poolExecFails:       make(map[uint64]*poolFailState, 64),
		flashSourceCache:    make(map[common.Address]flashSourceCacheEntry, 16),

		hourlyRoutes:  make(map[string]struct{}, 128),
		hourlyReset:   time.Now().Add(time.Hour),
		totalProfit:   new(big.Int),
		onchainEvalCh: make(chan OnchainEvalEvent, 100),

		scanPoolsMax:      scanPoolsMax,
		minProfitAfterGas: minProfitAfterGas,
		maxFlashAmountUSD: maxFlashAmountUSD,
		maxGasPrice:       maxGasPrice,
		maxHops: func() int {
			mh := cfg.Executor.MaxHopsSonic
			if mh <= 0 {
				return 3
			}
			return mh
		}(),

		config: cfg,
	}

	logger.Info("[SONIC] OnchainExecutor created",
		logger.String("contract", contractAddr),
		logger.String("beets_vault", s.beetsVault.Hex()),
		logger.String("aave_pool", s.aavePool.Hex()),
		logger.Int("scan_pools_max", scanPoolsMax),
		logger.String("min_profit_after_gas", minProfitAfterGas.String()),
		logger.String("max_gas_price", maxGasPrice.String()),
	)

	return s, nil
}

//  LIFECYCLE: Start / Stop

// Start begins the Sonic on-chain executor.
func (s *SonicOnchainExecutor) Start() error {
	if !s.running.CompareAndSwap(false, true) {
		return fmt.Errorf("sonic on-chain executor already running")
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())

	// Open debug log
	s.openDebugLog()

	// Load persistent state from disk
	s.loadPersistentBlacklist()
	s.loadPoolFailState()
	s.loadTempBlacklist()
	s.cleanBaseTokensFromBlacklists()

	// Periodic cleanup goroutine (30 min cycle for blacklists, 2 min for route maps)
	go func() {
		cleanTicker := time.NewTicker(30 * time.Minute)
		decayTicker := time.NewTicker(5 * time.Minute)
		routeCleanTicker := time.NewTicker(2 * time.Minute)
		defer cleanTicker.Stop()
		defer decayTicker.Stop()
		defer routeCleanTicker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-cleanTicker.C:
				s.cleanExpiredBlacklist()
				go s.saveTempBlacklist()
				// Evict stale flash source cache entries (>10 blocks old)
				currentBlock := s.lastBlock.Load()
				s.flashSourceCacheMu.Lock()
				for token, entry := range s.flashSourceCache {
					if currentBlock > entry.Block+10 {
						delete(s.flashSourceCache, token)
					}
				}
				s.flashSourceCacheMu.Unlock()
			case <-routeCleanTicker.C:
				// Clean expired route maps to prevent "stuck" executor.
				// Sonic 0.5s blocks → 50000 blocks ≈ 7h; we use 10000 (~83 min) for faster recovery.
				s.cleanRouteAndPoolMaps()
			case <-decayTicker.C:
				// Decay token failure counters
				s.tokenFailuresMu.Lock()
				for k, v := range s.tokenFailures {
					if v <= 1 {
						delete(s.tokenFailures, k)
					} else {
						s.tokenFailures[k] = v - 1
					}
				}
				s.tokenFailuresMu.Unlock()
			}
		}
	}()

	// Discover flash loan liquidity (BEETS + Aave V3)
	s.queryFlashLoanLiquidity(s.ctx)

	// Ensure all V3/Algebra factories are approved on the contract
	s.ensureSonicFactoriesApproved()

	// Set minProfitWei=0 on contract
	s.setContractMinProfitZero(s.ctx)

	// Core goroutines
	s.wg.Add(2)
	go s.blockLoop()
	go s.poolReactivationLoop()

	// Background TX template refresh (every 500ms — Sonic 0.5s blocks)
	go s.refreshTxTemplate(s.ctx)

	// Background DexScreener price fetcher (every 30s for tokens without on-chain price)
	go s.dexScreenerPriceFetcher(s.ctx)

	// Start mempool scanner
	mempoolScanner, mempoolErr := NewSonicMempoolScanner(s)
	if mempoolErr != nil {
		logger.Warn("[SONIC] Failed to create mempool scanner", logger.Err(mempoolErr))
	} else {
		s.mempoolScanner = mempoolScanner
		s.mempoolScanner.Start()
	}

	logger.Info("[SONIC] OnchainExecutor started")
	return nil
}

// Stop gracefully shuts down the Sonic on-chain executor.
func (s *SonicOnchainExecutor) Stop() {
	if !s.running.CompareAndSwap(true, false) {
		return
	}
	logger.Info("[SONIC] Stopping on-chain executor...")

	// Stop mempool scanner first
	if s.mempoolScanner != nil {
		s.mempoolScanner.Stop()
	}

	s.cancel()
	s.wg.Wait()

	// Save state to disk
	s.savePersistentBlacklist()
	s.savePoolFailState()
	s.saveTempBlacklist()

	// Close debug log
	s.debugLogMu.Lock()
	if s.debugLog != nil {
		s.debugLog.Close()
		s.debugLog = nil
	}
	s.debugLogMu.Unlock()

	logger.Info("[SONIC] OnchainExecutor stopped")
}

//  CALLBACKS

// SetOnReservesScanned registers a callback invoked after each reserve scan.
func (s *SonicOnchainExecutor) SetOnReservesScanned(cb func([]OnchainReserveData, map[uint64]*OnchainPoolInfo)) {
	s.onReservesScannedMu.Lock()
	s.onReservesScanned = cb
	s.onReservesScannedMu.Unlock()
}

// SetOnOpportunitiesFound registers a callback invoked when profitable opps are found.
func (s *SonicOnchainExecutor) SetOnOpportunitiesFound(cb func([]*SonicOpportunity, map[uint64]*OnchainPoolInfo, uint64)) {
	s.onOppsFoundMu.Lock()
	s.onOppsFound = cb
	s.onOppsFoundMu.Unlock()
}

//  POOL MANAGEMENT

// SetPools updates the pool registry and rebuilds indices.
// SetPoolSyncer sets the pool syncer for live pool discovery.
func (s *SonicOnchainExecutor) SetPoolSyncer(syncer *SonicPoolSyncer) {
	s.poolSyncer = syncer
}

// StartPoolDiscovery starts periodic registration of discovered pools.
// Event-based discovery (SubscribeNewPools) is started separately in app.go.
// Must be called AFTER Start() so that s.ctx is initialized.
func (s *SonicOnchainExecutor) StartPoolDiscovery() {
	if s.poolSyncer == nil {
		logger.Warn("[SONIC] No pool syncer set, skipping pool discovery")
		return
	}
	if s.ctx == nil {
		logger.Warn("[SONIC] Cannot start pool discovery — executor not started yet, deferring")
		// Defer until ctx is ready
		go func() {
			for i := 0; i < 120; i++ {
				time.Sleep(1 * time.Second)
				if s.ctx != nil {
					break
				}
			}
			if s.ctx == nil {
				logger.Error("[SONIC] Pool discovery: executor context never initialized")
				return
			}
			go s.poolDiscoveryRegistrationLoop()
			logger.Info("[SONIC] Pool discovery registration loop started (deferred)")
		}()
		return
	}

	go s.poolDiscoveryRegistrationLoop()
	logger.Info("[SONIC] Pool discovery registration loop started")
}

// poolDiscoveryRegistrationLoop periodically registers newly discovered pools
// and rebuilds the graph when new pools are added.
func (s *SonicOnchainExecutor) poolDiscoveryRegistrationLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.poolSyncer.discoveredMu.Lock()
			pendingCount := len(s.poolSyncer.discovered)
			if pendingCount == 0 {
				s.poolSyncer.discoveredMu.Unlock()
				continue
			}
			// Drain discovered map
			toRegister := make([]DiscoveredPool, 0, pendingCount)
			for addr, pool := range s.poolSyncer.discovered {
				toRegister = append(toRegister, pool)
				delete(s.poolSyncer.discovered, addr)
			}
			s.poolSyncer.discoveredMu.Unlock()

			logger.Info("[SONIC] Registering newly discovered pools",
				logger.Int("count", len(toRegister)),
			)

			registered := s.poolSyncer.registerPoolsWithFallback(s.ctx, toRegister)
			if registered > 0 {
				// Reload pools from contract and rebuild graph
				loadCtx, loadCancel := context.WithTimeout(s.ctx, 30*time.Second)
				pools, err := s.poolSyncer.GetAllPools(loadCtx)
				loadCancel()
				if err != nil {
					logger.Warn("[SONIC] Failed to reload pools after discovery",
						logger.Err(err),
					)
					continue
				}
				s.SetPools(pools)
				s.RebuildGraph()
				logger.Info("[SONIC] Graph rebuilt after pool discovery",
					logger.Int("registered", registered),
					logger.Int("total_pools", len(pools)),
				)
			}
		}
	}
}

func (s *SonicOnchainExecutor) SetPools(pools []OnchainPoolInfo) {
	s.poolsMu.Lock()
	s.pools = pools
	s.poolsMu.Unlock()

	// Rebuild address → index lookup and track max contract index.
	// Skip junk placeholder pools (zero address) from the address map.
	zeroAddr := common.Address{}
	addrMap := make(map[common.Address]uint64, len(pools))
	var maxIdx uint64
	for _, p := range pools {
		if p.Pool != zeroAddr {
			addrMap[p.Pool] = p.Index
		}
		if p.Index > maxIdx {
			maxIdx = p.Index
		}
	}
	s.maxContractIndex.Store(maxIdx)
	s.poolAddrIndexMu.Lock()
	s.poolAddrToIndex = addrMap
	s.poolAddrIndexMu.Unlock()

	// Update graph
	g := s.graph.Load()
	if g != nil {
		g.SetPools(pools)
	}

	logger.Info("[SONIC] Pools updated",
		logger.Int("total", len(pools)),
		logger.Int("addr_mapped", len(addrMap)),
		logger.Uint64("max_contract_index", maxIdx),
	)
}

// FastTrackNewPool adds a newly discovered pool to the in-memory pool list, fetches
// its reserves, and triggers a graph + pair index rebuild. Called from mempool pool
// discovery worker when a pool is found on a factory but not yet in our graph.
func (s *SonicOnchainExecutor) FastTrackNewPool(pool DiscoveredPool) {
	// Check if already tracked
	s.poolAddrIndexMu.RLock()
	_, exists := s.poolAddrToIndex[pool.Pool]
	s.poolAddrIndexMu.RUnlock()
	if exists {
		return
	}

	// Add under write lock (double-check)
	s.poolsMu.Lock()
	s.poolAddrIndexMu.Lock()
	if _, exists := s.poolAddrToIndex[pool.Pool]; exists {
		s.poolAddrIndexMu.Unlock()
		s.poolsMu.Unlock()
		return
	}
	// Use maxContractIndex+1 to avoid colliding with real contract pool indices.
	// len(s.pools) can be < contract pool count due to junk-pool filtering or failed batches.
	newIdx := s.maxContractIndex.Load() + 1
	s.maxContractIndex.Store(newIdx)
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
	s.pools = append(s.pools, newPool)
	s.poolAddrToIndex[pool.Pool] = newIdx
	s.poolAddrIndexMu.Unlock()
	s.poolsMu.Unlock()

	// Fetch reserves via eth_call
	var resData OnchainReserveData
	resData.PoolIndex = newIdx
	resData.Success = false

	if pool.PoolType == 0 || pool.PoolType == 2 {
		// V2/Solidly: getReserves() → (uint112, uint112, uint32)
		getReservesData := []byte{0x09, 0x02, 0xf1, 0xac}
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
		result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
			To:   &pool.Pool,
			Data: getReservesData,
		})
		cancel()
		if err == nil && len(result) >= 64 {
			resData.Reserve0 = new(big.Int).SetBytes(result[0:32])
			resData.Reserve1 = new(big.Int).SetBytes(result[32:64])
			resData.Success = true
		}
	}

	if resData.Success {
		s.persistentReservesMu.Lock()
		s.persistentReserves[newIdx] = resData
		s.persistentReservesMu.Unlock()
	}

	// Rebuild mempool pair index
	if s.mempoolScanner != nil {
		s.mempoolScanner.RebuildPairIndex()
	}

	logger.Info("[SONIC] Fast-tracked pool from mempool discovery",
		logger.String("pool", pool.Pool.Hex()[:18]),
		logger.String("token0", pool.Token0.Hex()[:10]),
		logger.String("token1", pool.Token1.Hex()[:10]),
		logger.String("factory", pool.Factory),
		logger.Uint64("index", newIdx),
		logger.Bool("has_reserves", resData.Success),
	)
}

// SetPoolActive activates or deactivates a pool by index.
func (s *SonicOnchainExecutor) SetPoolActive(index uint64, active bool) {
	s.poolsMu.Lock()
	for i := range s.pools {
		if s.pools[i].Index == index {
			s.pools[i].Active = active
			break
		}
	}
	s.poolsMu.Unlock()
}

// SetGraph sets a new pre-built graph.
func (s *SonicOnchainExecutor) SetGraph(g *SonicGraph) {
	s.graph.Store(g)
}

// GetRouteCount returns the total number of precomputed arbitrage routes in the graph.
func (s *SonicOnchainExecutor) GetRouteCount() int {
	if g := s.graph.Load(); g != nil {
		return g.GetRouteCount()
	}
	return 0
}

// GetUniquePairCount returns the number of unique token pairs covered by precomputed routes.
func (s *SonicOnchainExecutor) GetUniquePairCount() int {
	if g := s.graph.Load(); g != nil {
		return g.GetUniquePairCount()
	}
	return 0
}

// RebuildGraph constructs a new SonicGraph from current pools, applying blacklists.
func (s *SonicOnchainExecutor) RebuildGraph() {
	s.poolsMu.RLock()
	poolsCopy := make([]OnchainPoolInfo, len(s.pools))
	copy(poolsCopy, s.pools)
	s.poolsMu.RUnlock()

	if len(poolsCopy) == 0 {
		return
	}

	// Build combined blacklist
	blacklist := make(map[common.Address]struct{}, 128)
	s.blacklistedTokensMu.RLock()
	for addr := range s.blacklistedTokens {
		blacklist[addr] = struct{}{}
	}
	s.blacklistedTokensMu.RUnlock()
	s.permanentBlacklistMu.RLock()
	for addr := range s.permanentBlacklist {
		blacklist[addr] = struct{}{}
	}
	s.permanentBlacklistMu.RUnlock()

	var sm = s.executor.state
	g := NewSonicGraphFull(sm, s.maxHops)
	g.SetFeeMGasDiscount(decimal.NewFromFloat(s.config.Executor.SonicFeeMGasDiscount))
	g.BuildFromPoolsEnhanced(poolsCopy, blacklist)

	// Transfer flash loan info from old graph and refresh base tokens
	old := s.graph.Load()
	if old != nil {
		old.flashLoanInfoMu.RLock()
		flashTokens := make(map[common.Address]FlashLoanInfo, len(old.flashLoanInfo))
		for token, info := range old.flashLoanInfo {
			g.UpdateFlashLoanInfo(token, info)
			flashTokens[token] = info
		}
		old.flashLoanInfoMu.RUnlock()

		// Rebuild base tokens set: core tokens + flash loan tokens
		newBaseTokens := make([]common.Address, 0, len(sonicGraphBaseTokens())+len(flashTokens))
		for _, core := range sonicGraphBaseTokens() {
			newBaseTokens = append(newBaseTokens, core)
		}
		coreSet := make(map[common.Address]struct{}, len(newBaseTokens))
		for _, bt := range newBaseTokens {
			coreSet[bt] = struct{}{}
		}
		for token := range flashTokens {
			if _, exists := coreSet[token]; !exists {
				newBaseTokens = append(newBaseTokens, token)
			}
		}
		g.SetBaseTokensFromFlashLoans(newBaseTokens)
	}

	s.graph.Store(g)

	// Rebuild mempool pair index after graph change so scanner sees new pools
	if s.mempoolScanner != nil {
		s.mempoolScanner.RebuildPairIndex()
	}

	logger.Info("[SONIC] Graph rebuilt",
		logger.Int("pools", len(poolsCopy)),
		logger.Int("routes", g.GetRouteCount()),
		logger.Int("blacklisted_tokens", len(blacklist)),
	)
}

//  DEBUG LOG

func (s *SonicOnchainExecutor) openDebugLog() error {
	f, err := os.OpenFile(sonicDebugLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		logger.Warn("[SONIC] Failed to open debug log", logger.Err(err))
		return err
	}
	s.debugLogMu.Lock()
	s.debugLog = f
	s.debugLogMu.Unlock()
	return nil
}

func (s *SonicOnchainExecutor) writeDebugLog(entry map[string]interface{}) {
	s.debugLogMu.Lock()
	defer s.debugLogMu.Unlock()
	if s.debugLog == nil {
		return
	}
	entry["ts"] = time.Now().UTC().Format(time.RFC3339Nano)
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	data = append(data, '\n')
	_, _ = s.debugLog.Write(data)
}

//  PERSISTENT BLACKLIST (honeypot tokens, survives restarts)

const sonicPermanentBlacklistThreshold = 5
const sonicPermanentBlacklistTTL = 30 * 24 * time.Hour

func (s *SonicOnchainExecutor) loadPersistentBlacklist() {
	data, err := os.ReadFile(sonicBlacklistPath)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("[SONIC] Failed to read persistent blacklist", logger.Err(err))
		}
		return
	}

	var entries map[string]permBlacklistEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		// Try old format: map[string]string
		var old map[string]string
		if err2 := json.Unmarshal(data, &old); err2 != nil {
			logger.Warn("[SONIC] Failed to parse persistent blacklist", logger.Err(err))
			return
		}
		entries = make(map[string]permBlacklistEntry, len(old))
		for addr, reason := range old {
			entries[addr] = permBlacklistEntry{Reason: reason, AddedAt: time.Now()}
		}
	}

	now := time.Now()
	loaded := 0
	s.permanentBlacklistMu.Lock()
	for addrHex, entry := range entries {
		if !common.IsHexAddress(addrHex) {
			continue
		}
		if now.Sub(entry.AddedAt) > sonicPermanentBlacklistTTL {
			continue // expired
		}
		s.permanentBlacklist[common.HexToAddress(addrHex)] = entry
		loaded++
	}
	s.permanentBlacklistMu.Unlock()

	logger.Info("[SONIC] Loaded persistent blacklist",
		logger.Int("loaded", loaded),
		logger.Int("total_on_disk", len(entries)),
	)
}

func (s *SonicOnchainExecutor) savePersistentBlacklist() {
	s.permanentBlacklistMu.RLock()
	save := make(map[string]permBlacklistEntry, len(s.permanentBlacklist))
	now := time.Now()
	for addr, entry := range s.permanentBlacklist {
		if now.Sub(entry.AddedAt) < sonicPermanentBlacklistTTL {
			save[addr.Hex()] = entry
		}
	}
	s.permanentBlacklistMu.RUnlock()

	data, err := json.MarshalIndent(save, "", "  ")
	if err != nil {
		logger.Warn("[SONIC] Failed to marshal persistent blacklist", logger.Err(err))
		return
	}
	if err := os.WriteFile(sonicBlacklistPath, data, 0644); err != nil {
		logger.Warn("[SONIC] Failed to write persistent blacklist", logger.Err(err))
	}
}

func (s *SonicOnchainExecutor) getPermanentBlacklistCount() int {
	s.permanentBlacklistMu.RLock()
	defer s.permanentBlacklistMu.RUnlock()
	return len(s.permanentBlacklist)
}

//  POOL FAIL STATE (persistent deactivations)

func (s *SonicOnchainExecutor) savePoolFailState() {
	s.poolExecFailsMu.Lock()
	save := make(map[string]poolFailStateJSON, len(s.poolExecFails))
	for pidx, st := range s.poolExecFails {
		deactStr := ""
		if !st.DeactivatedAt.IsZero() {
			deactStr = st.DeactivatedAt.Format(time.RFC3339)
		}
		save[fmt.Sprintf("%d", pidx)] = poolFailStateJSON{
			ConsecFails:   st.ConsecFails,
			TotalRounds:   st.TotalRounds,
			DeactivatedAt: deactStr,
			BackoffSec:    int(st.BackoffDur.Seconds()),
		}
	}
	s.poolExecFailsMu.Unlock()

	data, err := json.MarshalIndent(save, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(sonicPoolFailsPath, data, 0644)
}

func (s *SonicOnchainExecutor) loadPoolFailState() {
	data, err := os.ReadFile(sonicPoolFailsPath)
	if err != nil {
		return
	}

	var entries map[string]poolFailStateJSON
	if err := json.Unmarshal(data, &entries); err != nil {
		return
	}

	loaded := 0
	deactivated := 0
	expired := 0
	highBackoff := 0
	now := time.Now()
	s.poolExecFailsMu.Lock()
	for key, e := range entries {
		var pidx uint64
		if _, err := fmt.Sscanf(key, "%d", &pidx); err != nil {
			continue
		}
		t, _ := time.Parse(time.RFC3339, e.DeactivatedAt)
		backoff := time.Duration(e.BackoffSec) * time.Second
		s.poolExecFails[pidx] = &poolFailState{
			ConsecFails:   e.ConsecFails,
			TotalRounds:   e.TotalRounds,
			DeactivatedAt: t,
			BackoffDur:    backoff,
		}
		if e.TotalRounds > 0 {
			if t.IsZero() {
				// DeactivatedAt is zero → backoff already expired in a previous session.
				// Pool should remain active; just keep the fail history.
				expired++
			} else if backoff > 0 && now.Sub(t) >= backoff {
				// Backoff expired — clear deactivation, pool returns to rotation
				s.poolExecFails[pidx].DeactivatedAt = time.Time{}
				s.poolExecFails[pidx].ConsecFails = 0
				expired++
			} else {
				// Backoff still active — keep pool deactivated
				s.SetPoolActive(pidx, false)
				deactivated++
			}
		}
		if e.BackoffSec >= 3600 {
			highBackoff++
		}
		loaded++
	}
	s.poolExecFailsMu.Unlock()

	logger.Info("[SONIC] Loaded pool deactivation state",
		logger.Int("loaded", loaded),
		logger.Int("still_deactivated", deactivated),
		logger.Int("expired_reactivated", expired),
		logger.Int("high_backoff_ge_1h", highBackoff),
	)
}

//  TEMP BLACKLIST (time-based, survives restarts)

const sonicHoneypotBlacklistTTL = 4 * time.Hour

func (s *SonicOnchainExecutor) saveTempBlacklist() {
	s.blacklistedTokensMu.RLock()
	save := make(map[string]string, len(s.blacklistedTokens))
	now := time.Now()
	for addr, expiry := range s.blacklistedTokens {
		if expiry.After(now) {
			save[addr.Hex()] = expiry.Format(time.RFC3339)
		}
	}
	s.blacklistedTokensMu.RUnlock()

	data, err := json.MarshalIndent(save, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(sonicTempBlacklistPath, data, 0644)
}

func (s *SonicOnchainExecutor) loadTempBlacklist() {
	data, err := os.ReadFile(sonicTempBlacklistPath)
	if err != nil {
		return
	}

	var entries map[string]string
	if err := json.Unmarshal(data, &entries); err != nil {
		return
	}

	now := time.Now()
	loaded := 0
	s.blacklistedTokensMu.Lock()
	for addrHex, expiryStr := range entries {
		if !common.IsHexAddress(addrHex) {
			continue
		}
		expiry, err := time.Parse(time.RFC3339, expiryStr)
		if err != nil || expiry.Before(now) {
			continue
		}
		s.blacklistedTokens[common.HexToAddress(addrHex)] = expiry
		loaded++
	}
	s.blacklistedTokensMu.Unlock()

	logger.Info("[SONIC] Loaded temp blacklist",
		logger.Int("active_entries", loaded),
	)
}

//  BLACKLIST HELPERS

func (s *SonicOnchainExecutor) cleanExpiredBlacklist() {
	now := time.Now()
	s.blacklistedTokensMu.Lock()
	for addr, expiry := range s.blacklistedTokens {
		if expiry.Before(now) {
			delete(s.blacklistedTokens, addr)
		}
	}
	s.blacklistedTokensMu.Unlock()
}

// cleanRouteAndPoolMaps evicts stale entries from route/pool tracking maps.
// Without this cleanup, failedRoutes/phantomTracker/scanBlacklist/deadPool maps
// grow unbounded and eventually filter out ALL routes, making the executor appear stuck.
// Called every 2 minutes from the cleanup goroutine.
func (s *SonicOnchainExecutor) cleanRouteAndPoolMaps() {
	blockNum := s.lastBlock.Load()
	if blockNum == 0 {
		return
	}

	// 1. failedRoutes: evict entries older than 10000 blocks (~83 min on Sonic).
	// Keep count for session blacklist purposes, but old entries no longer block routes.
	var failedCleaned int
	s.failedRoutesMu.Lock()
	for rk, entry := range s.failedRoutes {
		if blockNum-entry.Block > 10000 {
			delete(s.failedRoutes, rk)
			failedCleaned++
		}
	}
	s.failedRoutesMu.Unlock()

	// 2. sessionBlacklistRoutes: evict entries older than 30 min (3600 blocks on Sonic).
	// Routes may become profitable again after market conditions change.
	var sessionCleaned int
	s.sessionBlacklistRoutesMu.Lock()
	for rk := range s.sessionBlacklistRoutes {
		// Check if the route also has a failedRoutes entry to determine age.
		// If no entry exists (already cleaned), the blacklist is stale — remove it.
		s.failedRoutesMu.RLock()
		entry, exists := s.failedRoutes[rk]
		s.failedRoutesMu.RUnlock()
		if !exists || blockNum-entry.Block > 3600 {
			delete(s.sessionBlacklistRoutes, rk)
			sessionCleaned++
		}
	}
	s.sessionBlacklistRoutesMu.Unlock()

	// 3. phantomTracker: evict entries older than 2000 blocks (~17 min).
	var phantomCleaned int
	s.phantomTrackerMu.Lock()
	for rk, entry := range s.phantomTracker {
		if blockNum-entry.LastBlock > 2000 {
			delete(s.phantomTracker, rk)
			phantomCleaned++
		}
	}
	s.phantomTrackerMu.Unlock()

	// 4. scanBlacklist: evict expired entries.
	var scanBLCleaned int
	s.scanBlacklistMu.Lock()
	for addr, expBlock := range s.scanBlacklist {
		if blockNum > expBlock {
			// Don't remove safe tokens from scan blacklist — they shouldn't be there anyway.
			if !sonicSafeTokenSet[addr] {
				delete(s.scanBlacklist, addr)
				scanBLCleaned++
			}
		}
	}
	s.scanBlacklistMu.Unlock()

	// 5. deadPoolConsecutive / deadPoolSkipUntil: evict expired skip entries.
	var deadCleaned int
	s.deadPoolMu.Lock()
	for pidx, skipUntil := range s.deadPoolSkipUntil {
		if blockNum > skipUntil {
			delete(s.deadPoolSkipUntil, pidx)
			delete(s.deadPoolConsecutive, pidx)
			deadCleaned++
		}
	}
	s.deadPoolMu.Unlock()

	totalCleaned := failedCleaned + sessionCleaned + phantomCleaned + scanBLCleaned + deadCleaned
	if totalCleaned > 0 {
		logger.Info("[SONIC] Route/pool map cleanup",
			logger.Uint64("block", blockNum),
			logger.Int("failed_routes", failedCleaned),
			logger.Int("session_blacklist", sessionCleaned),
			logger.Int("phantom_tracker", phantomCleaned),
			logger.Int("scan_blacklist", scanBLCleaned),
			logger.Int("dead_pools", deadCleaned),
		)
	}
}

func (s *SonicOnchainExecutor) cleanBaseTokensFromBlacklists() {
	safeSet := make(map[common.Address]struct{}, len(sonicSafeTokens)+20)
	for _, safe := range sonicSafeTokens {
		safeSet[safe] = struct{}{}
	}
	g := s.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			safeSet[base] = struct{}{}
		}
	}

	s.blacklistedTokensMu.Lock()
	for addr := range s.blacklistedTokens {
		if _, ok := safeSet[addr]; ok {
			delete(s.blacklistedTokens, addr)
		}
	}
	s.blacklistedTokensMu.Unlock()

	s.permanentBlacklistMu.Lock()
	for addr := range s.permanentBlacklist {
		if _, ok := safeSet[addr]; ok {
			delete(s.permanentBlacklist, addr)
		}
	}
	s.permanentBlacklistMu.Unlock()
}

func (s *SonicOnchainExecutor) blacklistToken(token common.Address) {
	for _, safe := range sonicSafeTokens {
		if token == safe {
			return
		}
	}
	g := s.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if token == base {
				return
			}
		}
	}

	s.blacklistedTokensMu.Lock()
	s.blacklistedTokens[token] = time.Now().Add(sonicHoneypotBlacklistTTL)
	s.blacklistedTokensMu.Unlock()

	go s.saveTempBlacklist()
}

func (s *SonicOnchainExecutor) isTokenBlacklisted(token common.Address) bool {
	s.blacklistedTokensMu.RLock()
	expiry, ok := s.blacklistedTokens[token]
	s.blacklistedTokensMu.RUnlock()
	if ok && expiry.After(time.Now()) {
		return true
	}

	s.permanentBlacklistMu.RLock()
	_, perm := s.permanentBlacklist[token]
	s.permanentBlacklistMu.RUnlock()
	return perm
}

func (s *SonicOnchainExecutor) addToPermanentBlacklist(token common.Address, reason string) {
	for _, safe := range sonicSafeTokens {
		if token == safe {
			return
		}
	}
	g := s.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if token == base {
				return
			}
		}
	}

	s.permanentBlacklistMu.Lock()
	s.permanentBlacklist[token] = permBlacklistEntry{
		Reason:  reason,
		AddedAt: time.Now(),
	}
	s.permanentBlacklistMu.Unlock()

	go s.savePersistentBlacklist()
}

//  ROUTE TOKEN EXTRACTION + BLACKLIST

func (s *SonicOnchainExecutor) getRouteTokens(opp *SonicOpportunity) []common.Address {
	safeSet := make(map[common.Address]struct{}, 20)
	g := s.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			safeSet[base] = struct{}{}
		}
	}
	for _, safe := range sonicSafeTokens {
		safeSet[safe] = struct{}{}
	}

	s.poolsMu.RLock()
	defer s.poolsMu.RUnlock()

	var result []common.Address
	seen := make(map[common.Address]bool)
	for _, step := range opp.Steps {
		idx := step.PoolIndex.Uint64()
		for _, p := range s.pools {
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

func (s *SonicOnchainExecutor) blacklistRouteTokens(opp *SonicOpportunity, g *SonicGraph, errMsgs ...string) {
	errMsg := ""
	if len(errMsgs) > 0 {
		errMsg = errMsgs[0]
	}
	lower := strings.ToLower(errMsg)

	routeTokens := s.getRouteTokens(opp)
	if len(routeTokens) == 0 {
		return
	}

	// Path 1: TRANSFER_FAILED → immediate blacklist all non-safe tokens
	if strings.Contains(lower, "transfer_failed") || strings.Contains(lower, "transferfrom failed") {
		for _, tok := range routeTokens {
			s.blacklistToken(tok)
			s.addToPermanentBlacklist(tok, "transfer_failed")
			logger.Warn("[SONIC] Token blacklisted (TRANSFER_FAILED)",
				logger.String("token", tok.Hex()),
			)
		}
		go s.RebuildGraph()
		return
	}

	// Path 2: Fee-on-transfer patterns
	if strings.Contains(lower, "zero input") || strings.Contains(lower, "zero amount") || strings.Contains(lower, ": k") {
		if len(routeTokens) == 1 {
			tok := routeTokens[0]
			s.tokenFailuresMu.Lock()
			s.tokenFailures[tok]++
			count := s.tokenFailures[tok]
			s.tokenFailuresMu.Unlock()
			if count >= 3 {
				s.blacklistToken(tok)
				s.addToPermanentBlacklist(tok, "fee_on_transfer")
				logger.Warn("[SONIC] Token blacklisted (fee-on-transfer)",
					logger.String("token", tok.Hex()),
					logger.Int("failures", count),
				)
			}
		}
		return
	}

	// Path 3: Generic honeypot errors
	if isHoneypotError(errMsg) {
		threshold := 5
		if len(opp.Steps) > 2 {
			threshold = 10
		}
		for _, tok := range routeTokens {
			s.tokenFailuresMu.Lock()
			s.tokenFailures[tok]++
			count := s.tokenFailures[tok]
			s.tokenFailuresMu.Unlock()
			if count >= threshold {
				s.blacklistToken(tok)
				s.addToPermanentBlacklist(tok, "honeypot_repeated")
			}
		}
	}
}

//  POOL EXEC FAILURE TRACKING

func (s *SonicOnchainExecutor) isPoolHub(token0, token1 common.Address) bool {
	g := s.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if token0 == base || token1 == base {
				return true
			}
		}
	}
	for _, safe := range sonicSafeTokens {
		if token0 == safe || token1 == safe {
			return true
		}
	}
	return false
}

func (s *SonicOnchainExecutor) trackPoolExecFailure(opp *SonicOpportunity, blockNum uint64) {
	s.poolsMu.RLock()
	poolMap := make(map[uint64]*OnchainPoolInfo, len(s.pools))
	for i := range s.pools {
		poolMap[s.pools[i].Index] = &s.pools[i]
	}
	s.poolsMu.RUnlock()

	s.poolExecFailsMu.Lock()
	defer s.poolExecFailsMu.Unlock()

	for _, step := range opp.Steps {
		pidx := step.PoolIndex.Uint64()
		st, ok := s.poolExecFails[pidx]
		if !ok {
			st = &poolFailState{}
			s.poolExecFails[pidx] = st
		}
		st.ConsecFails++

		if st.ConsecFails >= poolExecFailThreshold {
			pool := poolMap[pidx]
			hub := false
			if pool != nil {
				hub = s.isPoolHub(pool.Token0, pool.Token1)
			}
			st.BackoffDur = poolBackoffDuration(st.TotalRounds, hub)
			st.DeactivatedAt = time.Now()
			st.TotalRounds++
			st.ConsecFails = 0
			s.SetPoolActive(pidx, false)

			logger.Warn("[SONIC] Pool deactivated (exec failures)",
				logger.Uint64("pool_index", pidx),
				logger.Int("round", st.TotalRounds),
				logger.String("backoff", st.BackoffDur.String()),
			)

			// Escalate to token blacklist after 5 rounds
			if st.TotalRounds >= 5 && pool != nil {
				s.escalatePoolToTokenBlacklist(pool)
			}
		}
	}

	go s.savePoolFailState()
}

func (s *SonicOnchainExecutor) escalatePoolToTokenBlacklist(pool *OnchainPoolInfo) {
	for _, safe := range sonicSafeTokens {
		if pool.Token0 == safe || pool.Token1 == safe {
			return
		}
	}
	g := s.graph.Load()
	if g != nil {
		for _, base := range g.baseTokens {
			if pool.Token0 == base || pool.Token1 == base {
				// Only blacklist the non-base token
				if pool.Token0 == base {
					s.blacklistToken(pool.Token1)
					s.addToPermanentBlacklist(pool.Token1, "pool_exec_fail_escalation")
				} else {
					s.blacklistToken(pool.Token0)
					s.addToPermanentBlacklist(pool.Token0, "pool_exec_fail_escalation")
				}
				return
			}
		}
	}
	// Neither token is a base token — blacklist both
	s.blacklistToken(pool.Token0)
	s.blacklistToken(pool.Token1)
	s.addToPermanentBlacklist(pool.Token0, "pool_exec_fail_escalation")
	s.addToPermanentBlacklist(pool.Token1, "pool_exec_fail_escalation")
}

// poolReactivationLoop periodically re-enables deactivated pools after their backoff expires.
func (s *SonicOnchainExecutor) poolReactivationLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			reactivated := 0

			s.poolExecFailsMu.Lock()
			for pidx, st := range s.poolExecFails {
				if st.DeactivatedAt.IsZero() || st.BackoffDur == 0 {
					continue
				}
				if now.Sub(st.DeactivatedAt) >= st.BackoffDur {
					st.ConsecFails = 0
					st.DeactivatedAt = time.Time{}
					s.SetPoolActive(pidx, true)
					reactivated++
				}
			}
			s.poolExecFailsMu.Unlock()

			if reactivated > 0 {
				logger.Info("[SONIC] Reactivated pools after backoff",
					logger.Int("count", reactivated),
				)
				go s.savePoolFailState()
			}
		}
	}
}

//  CIRCUIT BREAKER

func (s *SonicOnchainExecutor) cbRecordFail() {
	s.cbMu.Lock()
	defer s.cbMu.Unlock()
	s.cbConsecutiveFails++
	if s.cbConsecutiveFails >= 5 {
		pauseDur := time.Duration(s.cbConsecutiveFails) * 30 * time.Second
		if pauseDur > 5*time.Minute {
			pauseDur = 5 * time.Minute
		}
		s.cbPauseUntil = time.Now().Add(pauseDur)
		logger.Warn("[SONIC] Circuit breaker OPEN",
			logger.Int("consecutive_fails", s.cbConsecutiveFails),
			logger.String("pause_until", s.cbPauseUntil.Format(time.RFC3339)),
		)
		s.cbConsecutiveFails = 0 // reset — next fails accumulate from zero after pause
	}
}

func (s *SonicOnchainExecutor) cbRecordSuccess() {
	s.cbMu.Lock()
	s.cbConsecutiveFails = 0
	s.cbPauseUntil = time.Time{}
	s.cbMu.Unlock()
}

func (s *SonicOnchainExecutor) cbIsOpen() bool {
	s.cbMu.Lock()
	defer s.cbMu.Unlock()
	return s.cbPauseUntil.After(time.Now())
}

//  LOCAL NONCE MANAGEMENT

func (s *SonicOnchainExecutor) getLocalNonce(ctx context.Context) (uint64, error) {
	s.localNonceMu.Lock()
	defer s.localNonceMu.Unlock()

	if s.localNonceValid {
		return s.localNonceValue, nil
	}

	// First call: fetch from RPC
	wallet := s.evmClient.GetWallet()
	if wallet == nil {
		return 0, fmt.Errorf("sonic wallet not available")
	}
	nonce, err := s.executor.getNonce(ctx, "sonic", s.evmClient, wallet.Address())
	if err != nil {
		return 0, fmt.Errorf("get sonic nonce: %w", err)
	}
	s.localNonceValue = nonce
	s.localNonceValid = true
	return nonce, nil
}

func (s *SonicOnchainExecutor) incrementLocalNonce() {
	s.localNonceMu.Lock()
	if s.localNonceValid {
		s.localNonceValue++
	}
	s.localNonceMu.Unlock()
}

func (s *SonicOnchainExecutor) resyncLocalNonce(ctx context.Context) {
	wallet := s.evmClient.GetWallet()
	if wallet == nil {
		return
	}

	syncCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	nonce, err := s.executor.getNonce(syncCtx, "sonic", s.evmClient, wallet.Address())
	if err != nil {
		logger.Warn("[SONIC] Failed to resync nonce", logger.Err(err))
		return
	}

	s.localNonceMu.Lock()
	s.localNonceValue = nonce
	s.localNonceValid = true
	s.localNonceMu.Unlock()
}

//  PENDING TX TRACKING

func (s *SonicOnchainExecutor) isPendingTxActive(currentBlock uint64) bool {
	s.pendingTxMu.Lock()
	defer s.pendingTxMu.Unlock()
	if !s.pendingTxActive {
		return false
	}
	// Auto-clear if stuck for 60+ blocks (~30s on Sonic 0.5s blocks)
	if currentBlock > s.pendingTxBlock+60 {
		logger.Warn("[SONIC] Auto-clearing stuck pending TX",
			logger.String("tx_hash", s.pendingTxHash.Hex()),
			logger.Uint64("sent_block", s.pendingTxBlock),
			logger.Uint64("current_block", currentBlock),
		)
		s.pendingTxActive = false
		go s.resyncLocalNonce(s.ctx)
		return false
	}
	return true
}

//  TX TEMPLATE REFRESH (background goroutine, caches gas prices)

func (s *SonicOnchainExecutor) refreshTxTemplate(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond) // Sonic 0.5s blocks
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fetchCtx, cancel := context.WithTimeout(ctx, 1*time.Second)

			baseFee, bErr := s.evmClient.GetBaseFee(fetchCtx)
			gasTipCap, tErr := s.evmClient.GetGasTipCap(fetchCtx)
			cancel()

			if bErr != nil || baseFee == nil {
				continue
			}
			if tErr != nil || gasTipCap == nil {
				gasTipCap = big.NewInt(1_000_000_000) // 1 gwei fallback
			}

			// Enforce min 1 gwei tip for Sonic
			minTip := big.NewInt(1_000_000_000)
			if gasTipCap.Cmp(minTip) < 0 {
				gasTipCap = new(big.Int).Set(minTip)
			}

			gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
			gasFeeCap.Add(gasFeeCap, gasTipCap)

			chainID := s.evmClient.GetChainID()
			wallet := s.evmClient.GetWallet()
			walletAddr := common.Address{}
			if wallet != nil {
				walletAddr = wallet.Address()
			}

			s.txTemplateMu.Lock()
			s.txTemplateData.gasFeeCap = gasFeeCap
			s.txTemplateData.gasTipCap = gasTipCap
			s.txTemplateData.chainID = chainID
			s.txTemplateData.contractAddr = s.contractAddr
			s.txTemplateData.walletAddr = walletAddr
			s.txTemplateReady = true
			s.txTemplateMu.Unlock()
		}
	}
}

// prefetchExecutionData returns cached gas data for fast TX construction.
func (s *SonicOnchainExecutor) prefetchExecutionData(ctx context.Context) *executionPrep {
	prep := &executionPrep{}

	nonce, err := s.getLocalNonce(ctx)
	if err != nil {
		prep.err = err
		return prep
	}
	prep.nonce = nonce

	s.txTemplateMu.RLock()
	if s.txTemplateReady {
		prep.gasTipCap = new(big.Int).Set(s.txTemplateData.gasTipCap)
		prep.gasPrice = new(big.Int).Set(s.txTemplateData.gasFeeCap) // legacy fallback
		if s.txTemplateData.gasFeeCap != nil && s.txTemplateData.gasTipCap != nil {
			// Reverse: baseFee = (gasFeeCap - gasTipCap) / 2
			prep.baseFee = new(big.Int).Sub(s.txTemplateData.gasFeeCap, s.txTemplateData.gasTipCap)
			prep.baseFee.Div(prep.baseFee, big.NewInt(2))
		}
		s.txTemplateMu.RUnlock()
		return prep
	}
	s.txTemplateMu.RUnlock()

	// Fallback: parallel RPC
	var wg sync.WaitGroup
	var baseFee, gasPrice, gasTipCap *big.Int
	wg.Add(2)
	go func() {
		defer wg.Done()
		rCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		gasPrice, _ = s.evmClient.GetGasPrice(rCtx)
	}()
	go func() {
		defer wg.Done()
		rCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		baseFee, _ = s.evmClient.GetBaseFee(rCtx)
		gasTipCap, _ = s.evmClient.GetGasTipCap(rCtx)
	}()
	wg.Wait()

	prep.baseFee = baseFee
	prep.gasPrice = gasPrice
	prep.gasTipCap = gasTipCap
	return prep
}

//  FLASH LOAN LIQUIDITY DISCOVERY

func (s *SonicOnchainExecutor) queryFlashLoanLiquidity(ctx context.Context) {
	queryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	g := s.graph.Load()
	if g == nil {
		return
	}

	flashMap := make(map[common.Address]FlashLoanInfo)

	// Step 1: Query Aave V3 reserves
	getReservesList := []byte{0xd1, 0x94, 0x6d, 0xbc} // getReservesList()
	result, err := s.evmClient.CallContract(queryCtx, ethereum.CallMsg{
		To:   &s.aavePool,
		Data: getReservesList,
	})

	if err == nil && len(result) > 64 {
		// Decode ABI-encoded address[] — offset at [0:32], length at [32:64], then 32-byte entries
		parsed, err := abi.Arguments{{Type: mustABIType("address[]")}}.Unpack(result)
		if err == nil && len(parsed) > 0 {
			if tokens, ok := parsed[0].([]common.Address); ok {
				for _, token := range tokens {
					// getReserveData(address) → extract aToken (offset 256 = byte 256)
					getReserveData := make([]byte, 36)
					copy(getReserveData, []byte{0x35, 0xea, 0x6a, 0x75})
					copy(getReserveData[4+12:], token.Bytes())

					rCtx, rCancel := context.WithTimeout(queryCtx, 2*time.Second)
					resData, rErr := s.evmClient.CallContract(rCtx, ethereum.CallMsg{
						To:   &s.aavePool,
						Data: getReserveData,
					})
					rCancel()

					if rErr != nil || len(resData) < 288 {
						continue
					}

					// aToken address at byte offset 256 (8th word = index 8 * 32 = 256)
					aToken := common.BytesToAddress(resData[256+12 : 288])
					if aToken == (common.Address{}) {
						continue
					}

					// balanceOf(aToken) on underlying token
					balCall := make([]byte, 36)
					copy(balCall, []byte{0x70, 0xa0, 0x82, 0x31})
					copy(balCall[4+12:], aToken.Bytes())

					bCtx, bCancel := context.WithTimeout(queryCtx, 1*time.Second)
					balResult, bErr := s.evmClient.CallContract(bCtx, ethereum.CallMsg{
						To:   &token,
						Data: balCall,
					})
					bCancel()

					if bErr != nil || len(balResult) < 32 {
						continue
					}

					balance := new(big.Int).SetBytes(balResult[:32])
					if balance.Sign() > 0 {
						flashMap[token] = FlashLoanInfo{
							MaxAmount: balance,
							Source:    1, // Aave V3
							Fee:       5, // 5 bps
						}
					}
				}
			}
		}
	}

	// Step 2: Check BEETS Vault balances for core tokens
	coreTokens := []common.Address{
		sonicWS, sonicUSDC, sonicUSDT, sonicWETH, sonicStS, sonicWOS,
		sonicWBTC, sonicAxlUSDC, sonicScUSD, sonicFrxUSD,
		sonicScETH, sonicSolvBTC, sonicLBTC,
	}

	for _, token := range coreTokens {
		balCall := make([]byte, 36)
		copy(balCall, []byte{0x70, 0xa0, 0x82, 0x31})
		copy(balCall[4+12:], s.beetsVault.Bytes())

		bCtx, bCancel := context.WithTimeout(queryCtx, 1*time.Second)
		balResult, bErr := s.evmClient.CallContract(bCtx, ethereum.CallMsg{
			To:   &token,
			Data: balCall,
		})
		bCancel()

		if bErr != nil || len(balResult) < 32 {
			continue
		}

		beetsBalance := new(big.Int).SetBytes(balResult[:32])
		if beetsBalance.Sign() <= 0 {
			continue
		}

		existing, hasExisting := flashMap[token]
		if !hasExisting || beetsBalance.Cmp(existing.MaxAmount) >= 0 {
			flashMap[token] = FlashLoanInfo{
				MaxAmount: beetsBalance,
				Source:    0, // Balancer/BEETS (0% fee)
				Fee:       0,
			}
		}
	}

	// Step 3: Update graph
	newBaseTokens := make([]common.Address, 0, len(flashMap)+6)
	// Always include core base tokens
	for _, core := range sonicGraphBaseTokens() {
		newBaseTokens = append(newBaseTokens, core)
	}
	for token, info := range flashMap {
		g.UpdateFlashLoanInfo(token, info)
		// Add as base token if not already
		found := false
		for _, bt := range newBaseTokens {
			if bt == token {
				found = true
				break
			}
		}
		if !found {
			newBaseTokens = append(newBaseTokens, token)
		}
	}
	g.SetBaseTokensFromFlashLoans(newBaseTokens)

	logger.Info("[SONIC] Flash loan liquidity discovered",
		logger.Int("tokens_with_flash", len(flashMap)),
		logger.Int("base_tokens", len(newBaseTokens)),
	)
}

// mustABIType is a helper that panics on invalid ABI type strings.
// Used only at init-time for constant type definitions.
func mustABIType(t string) abi.Type {
	typ, err := abi.NewType(t, "", nil)
	if err != nil {
		panic(fmt.Sprintf("invalid ABI type %q: %v", t, err))
	}
	return typ
}

// determineFlashSource checks Balancer/BEETS vault balance first (0% fee),
// then falls back to V3 flash, Aave V3, DEX V2 flash swap.
// routePoolAddrs contains pool addresses used in the route — these MUST be excluded
// from V3/V2 flash candidates because the flash loan locks the pool (reentrancy).
func (s *SonicOnchainExecutor) determineFlashSource(
	ctx context.Context, flashToken common.Address, flashAmount *big.Int,
	routePoolAddrs map[common.Address]bool,
) flashSourceResult {
	// No cache when routePoolAddrs differ per call — always compute.
	return s.determineFlashSourceRPC(ctx, flashToken, flashAmount, routePoolAddrs)
}

// determineFlashSourceRPC performs the actual RPC call to check flash loan sources.
// Priority: BEETS (0%) > V3 flash (0%) > Aave V3 (5bps) > DEX V2 flash swap (variable)
// routePoolAddrs: pools used in route steps, excluded from V3/V2 flash to avoid reentrancy lock.
func (s *SonicOnchainExecutor) determineFlashSourceRPC(
	ctx context.Context, flashToken common.Address, flashAmount *big.Int,
	routePoolAddrs map[common.Address]bool,
) flashSourceResult {
	needed := new(big.Int).Mul(flashAmount, big.NewInt(110))
	needed.Div(needed, big.NewInt(100)) // 10% buffer

	// 1. Check BEETS Vault balance (0% fee — always preferred)
	balCall := make([]byte, 36)
	copy(balCall, []byte{0x70, 0xa0, 0x82, 0x31})
	copy(balCall[4+12:], s.beetsVault.Bytes())

	checkCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	balResult, err := s.evmClient.CallContract(checkCtx, ethereum.CallMsg{
		To:   &flashToken,
		Data: balCall,
	})
	cancel()

	if err == nil && len(balResult) >= 32 {
		vaultBalance := new(big.Int).SetBytes(balResult[:32])
		if vaultBalance.Cmp(needed) >= 0 {
			return flashSourceResult{Source: 0} // Balancer/BEETS (0% fee)
		}
	}

	// 2. Check V3 pools for flash (0% fee) — exclude route pools to avoid reentrancy lock
	if pool := s.findV3FlashPool(ctx, flashToken, needed, routePoolAddrs); pool != nil {
		return flashSourceResult{Source: 2, FlashPool: pool}
	}

	// 3. Fallback: Aave V3 (5 bps)
	g := s.graph.Load()
	if g != nil {
		aaveMax := g.GetFlashLoanMax(flashToken)
		if aaveMax != nil && aaveMax.Cmp(needed) >= 0 {
			return flashSourceResult{Source: 1} // Aave V3
		}
	}

	// 4. Last resort: DEX V2 flash swap (variable fee) — also exclude route pools
	if pool, feeBps := s.findV2FlashSwapPool(flashToken, needed, routePoolAddrs); pool != nil {
		return flashSourceResult{Source: 3, FlashPool: pool, FlashFeeBps: big.NewInt(int64(feeBps))}
	}

	return flashSourceResult{Source: 255, Err: fmt.Errorf("no flash source with sufficient liquidity for %s (needed %s)", flashToken.Hex(), needed.String())}
}

// findV3FlashPool finds a V3 pool with enough liquidity to flash the token (0% fee).
// excludePools: pool addresses used in route steps — must not be used as flash pool
// because flash() locks the pool and swap in the same pool would revert with LOK().
func (s *SonicOnchainExecutor) findV3FlashPool(
	ctx context.Context, token common.Address, needed *big.Int,
	excludePools map[common.Address]bool,
) *common.Address {
	s.poolsMu.RLock()
	pools := s.pools
	s.poolsMu.RUnlock()

	for _, p := range pools {
		if p.PoolType != 1 { // V3 only
			continue
		}
		if !p.Active {
			continue
		}
		if p.Token0 != token && p.Token1 != token {
			continue
		}
		if excludePools[p.Pool] {
			continue
		}

		// Check balance of token in the V3 pool
		balCall := make([]byte, 36)
		copy(balCall, []byte{0x70, 0xa0, 0x82, 0x31}) // balanceOf(address)
		copy(balCall[4+12:], p.Pool.Bytes())

		checkCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		result, err := s.evmClient.CallContract(checkCtx, ethereum.CallMsg{
			To:   &token,
			Data: balCall,
		})
		cancel()

		if err == nil && len(result) >= 32 {
			poolBal := new(big.Int).SetBytes(result[:32])
			if poolBal.Cmp(needed) >= 0 {
				poolAddr := p.Pool
				return &poolAddr
			}
		}
	}
	return nil
}

// findV2FlashSwapPool finds a V2 pair with enough reserves for flash swap.
// excludePools: pool addresses used in route steps — excluded to avoid reentrancy.
func (s *SonicOnchainExecutor) findV2FlashSwapPool(
	token common.Address, needed *big.Int,
	excludePools map[common.Address]bool,
) (*common.Address, uint32) {
	s.poolsMu.RLock()
	pools := s.pools
	s.poolsMu.RUnlock()

	s.persistentReservesMu.RLock()
	defer s.persistentReservesMu.RUnlock()

	for _, p := range pools {
		if p.PoolType != 0 && p.PoolType != 2 { // V2 or Solidly only
			continue
		}
		if !p.Active {
			continue
		}
		if p.Token0 != token && p.Token1 != token {
			continue
		}
		if excludePools[p.Pool] {
			continue
		}
		r, ok := s.persistentReserves[p.Index]
		if !ok || !r.Success {
			continue
		}

		// Check if pool has enough reserves
		var reserve *big.Int
		if p.Token0 == token {
			reserve = r.Reserve0
		} else {
			reserve = r.Reserve1
		}
		if reserve == nil {
			continue
		}

		if reserve.Cmp(needed) >= 0 {
			poolAddr := p.Pool
			feeBps := p.Fee
			if feeBps == 0 {
				feeBps = 30 // default 0.3%
			}
			return &poolAddr, feeBps
		}
	}
	return nil, 0
}

// tryInvertTwoLegFlash inverts a 2-leg route when the original flash token has no flash source.
// For route A→pool0→B→pool1→A (flash A), inverted is B→pool1(flip)→A→pool0(flip)→B (flash B).
// Returns ok=true if an alternative flash source was found, along with updated params.
func (s *SonicOnchainExecutor) tryInvertTwoLegFlash(
	ctx context.Context,
	origFlashToken common.Address,
	origFlashAmount *big.Int,
	origSteps []SwapStepParam,
	poolsMap map[uint64]*OnchainPoolInfo,
	routePoolAddrs map[common.Address]bool,
) (invFlashToken common.Address, invFlashAmount *big.Int, invSteps []SwapStepParam, invFlashSource flashSourceResult, ok bool) {
	if len(origSteps) != 2 {
		return
	}

	// Find intermediate token from first step's output
	pool0, has0 := poolsMap[origSteps[0].PoolIndex.Uint64()]
	if !has0 {
		return
	}
	var intermToken common.Address
	if origSteps[0].ZeroForOne {
		intermToken = pool0.Token1 // input was Token0, output is Token1
	} else {
		intermToken = pool0.Token0 // input was Token1, output is Token0
	}

	// Build inverted steps: reverse order, flip direction
	invSteps = []SwapStepParam{
		{
			PoolIndex:    new(big.Int).Set(origSteps[1].PoolIndex),
			ZeroForOne:   !origSteps[1].ZeroForOne,
			AmountOutMin: big.NewInt(0),
		},
		{
			PoolIndex:    new(big.Int).Set(origSteps[0].PoolIndex),
			ZeroForOne:   !origSteps[0].ZeroForOne,
			AmountOutMin: big.NewInt(0),
		},
	}

	// Estimate inverted flash amount via price/decimal conversion
	g := s.graph.Load()
	if g == nil {
		return
	}

	origDecimals := uint8(18)
	if d, found := g.tokenDecimals[origFlashToken]; found && d > 0 {
		origDecimals = d
	}
	intermDecimals := uint8(18)
	if d, found := g.tokenDecimals[intermToken]; found && d > 0 {
		intermDecimals = d
	}

	sonicPrice := s.getWSPriceFromRPC()
	if !sonicPrice.IsPositive() {
		sonicPrice = decimal.RequireFromString("0.50")
	}
	origPrice := g.getTokenPriceUSD(origFlashToken, sonicPrice)
	intermPrice := g.getTokenPriceUSD(intermToken, sonicPrice)

	if !origPrice.IsPositive() || !intermPrice.IsPositive() {
		return
	}

	// Convert: invertedAmountUSD = origAmount / 10^origDec * origPrice
	// invertedAmountWei = invertedAmountUSD / intermPrice * 10^intermDec
	origScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(origDecimals)), nil)
	intermScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(intermDecimals)), nil)

	amountUSD := decimal.NewFromBigInt(origFlashAmount, 0).
		Div(decimal.NewFromBigInt(origScale, 0)).
		Mul(origPrice)
	invAmountDec := amountUSD.Div(intermPrice).
		Mul(decimal.NewFromBigInt(intermScale, 0))

	invFlashAmount = invAmountDec.BigInt()
	if invFlashAmount == nil || invFlashAmount.Sign() <= 0 {
		return
	}

	invFlashToken = intermToken

	// Check flash source for the inverted token
	invFlashSource = s.determineFlashSource(ctx, invFlashToken, invFlashAmount, routePoolAddrs)
	if invFlashSource.Source == 255 || invFlashSource.Err != nil {
		return
	}

	logger.Info("[SONIC] 2-leg flash inversion succeeded",
		logger.String("orig_flash", origFlashToken.Hex()),
		logger.String("inv_flash", invFlashToken.Hex()),
		logger.String("inv_amount", invFlashAmount.String()),
		logger.Uint64("inv_source", uint64(invFlashSource.Source)),
	)
	ok = true
	return
}

// setContractMinProfitZero sets minProfitWei=0 on the contract to allow all profitable trades.
func (s *SonicOnchainExecutor) setContractMinProfitZero(ctx context.Context) {
	setCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Read current minProfitWei
	readData, err := s.contractABI.Pack("minProfitWei")
	if err != nil {
		return
	}
	result, err := s.evmClient.CallContract(setCtx, ethereum.CallMsg{
		To:   &s.contractAddr,
		Data: readData,
	})
	if err == nil && len(result) >= 32 {
		current := new(big.Int).SetBytes(result[:32])
		if current.Sign() == 0 {
			logger.Info("[SONIC] minProfitWei already zero, skipping setter TX")
			return
		}
	}

	// Pack setMinProfitWei(0)
	setData, err := s.contractABI.Pack("setMinProfitWei", big.NewInt(0))
	if err != nil {
		logger.Warn("[SONIC] Failed to pack setMinProfitWei", logger.Err(err))
		return
	}

	wallet := s.evmClient.GetWallet()
	if wallet == nil {
		return
	}

	nonce, err := s.executor.getNonce(setCtx, "sonic", s.evmClient, wallet.Address())
	if err != nil {
		logger.Warn("[SONIC] Failed to get nonce for setter TX", logger.Err(err))
		return
	}

	baseFee, _ := s.evmClient.GetBaseFee(setCtx)
	gasTipCap, _ := s.evmClient.GetGasTipCap(setCtx)
	if baseFee == nil {
		baseFee = big.NewInt(1_000_000_000) // 1 gwei fallback (Sonic typical gas price)
	}
	if gasTipCap == nil {
		gasTipCap = big.NewInt(1_000_000_000) // 1 gwei fallback
	}

	gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	gasFeeCap.Add(gasFeeCap, gasTipCap)

	chainID := s.evmClient.GetChainID()
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       100_000,
		To:        &s.contractAddr,
		Value:     big.NewInt(0),
		Data:      setData,
	})

	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		logger.Warn("[SONIC] Failed to sign setter TX", logger.Err(err))
		return
	}

	txCtx, txCancel := context.WithTimeout(setCtx, 5*time.Second)
	defer txCancel()
	txHash, err := s.evmClient.SendTransaction(txCtx, signedTx)
	if err != nil {
		logger.Warn("[SONIC] Failed to send setter TX", logger.Err(err))
		return
	}

	logger.Info("[SONIC] setMinProfitWei(0) TX sent",
		logger.String("tx_hash", txHash.Hex()),
	)
}

//  BLOCK LOOP — WS subscription with exponential backoff reconnect

func (s *SonicOnchainExecutor) blockLoop() {
	defer s.wg.Done()

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for s.running.Load() {
		subStart := time.Now()
		err := s.runBlockSubscription()
		if err == nil {
			return
		}
		if !s.running.Load() {
			return
		}

		if time.Since(subStart) > time.Minute {
			backoff = time.Second
		}

		logger.Warn("[SONIC] Block subscription error, reconnecting",
			logger.Err(err),
			logger.String("backoff", backoff.String()),
		)

		timer := time.NewTimer(backoff)
		select {
		case <-s.ctx.Done():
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

func (s *SonicOnchainExecutor) runBlockSubscription() error {
	pool := s.evmClient.GetPool()
	if pool == nil {
		return fmt.Errorf("EVM client pool is nil")
	}

	wsClient, err := pool.GetWebSocketClient()
	if err != nil {
		return fmt.Errorf("get websocket client: %w", err)
	}

	headerCh := make(chan *types.Header, 16)
	sub, err := wsClient.SubscribeNewHead(s.ctx, headerCh)
	if err != nil {
		return fmt.Errorf("subscribe new head: %w", err)
	}
	defer sub.Unsubscribe()

	// Warm up persistent reserves
	if err := s.warmupPersistentReserves(s.ctx); err != nil {
		logger.Warn("[SONIC] Warmup failed, will populate from first full scan", logger.Err(err))
	} else {
		s.persistentReservesMu.RLock()
		pSize := len(s.persistentReserves)
		s.persistentReservesMu.RUnlock()
		if pSize > 0 {
			logger.Info("[SONIC] Triggering graph rebuild after warmup", logger.Int("persistent_size", pSize))
			s.RebuildGraph()
		}
	}

	logger.Info("[SONIC] newHeads subscription active (event-driven mode)")

	// Cancel previous background refresh goroutine (prevents accumulation on reconnect).
	// Protected by pendingTxMu to avoid race with Stop() calling bgRefreshCancel concurrently.
	s.pendingTxMu.Lock()
	if s.bgRefreshCancel != nil {
		s.bgRefreshCancel()
	}
	bgCtx, bgCancel := context.WithCancel(s.ctx)
	s.bgRefreshCancel = bgCancel
	s.pendingTxMu.Unlock()

	// Background full reserve refresh:
	// Route pools are now scanned EVERY BLOCK via contract scanReserves() in eventDrivenScan.
	// This background goroutine only does periodic ALL-pool scans (every 600 blocks / ~5min)
	// to discover newly-active pools and keep non-route pool reserves fresh for price derivation.
	const bgFullRefreshInterval uint64 = 150 // Sonic: ~75s at 0.5s blocks. Full scan costs ~130ms with batchSize=1000.
	go func() {
		var lastRefreshBlock uint64
		for s.running.Load() {
			select {
			case <-bgCtx.Done():
				return
			default:
			}
			currentBlock := s.lastBlock.Load()
			if currentBlock > 0 && currentBlock != lastRefreshBlock && currentBlock%bgFullRefreshInterval == 0 {
				lastRefreshBlock = currentBlock
				s.bgRefreshActive.Store(1)
				reserves, scanErr := s.scanReservesDirectRPC(true)
				s.bgRefreshActive.Store(0)
				if scanErr != nil {
					logger.Warn("[SONIC] Background full refresh failed",
						logger.Uint64("block", currentBlock),
						logger.Err(scanErr),
					)
				} else if len(reserves) > 0 {
					updated := 0
					s.persistentReservesMu.Lock()
					for _, r := range reserves {
						if r.Success {
							s.persistentReserves[r.PoolIndex] = r
							updated++
						}
					}
					s.persistentReservesMu.Unlock()
					logger.Info("[SONIC] Background full refresh OK",
						logger.Uint64("block", currentBlock),
						logger.Int("updated", updated),
					)
				}
			}
			time.Sleep(2 * time.Second)
		}
	}()

	// Stale subscription detector: Sonic blocks every ~0.5s → 15s = dead
	const staleTimeout = 15 * time.Second
	staleTimer := time.NewTimer(staleTimeout)
	defer staleTimer.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return nil
		case err := <-sub.Err():
			if err != nil {
				return fmt.Errorf("subscription error: %w", err)
			}
			return fmt.Errorf("subscription closed unexpectedly")
		case <-staleTimer.C:
			return fmt.Errorf("stale subscription: no block for %s", staleTimeout)
		case header := <-headerCh:
			if header == nil {
				continue
			}

			if !staleTimer.Stop() {
				select {
				case <-staleTimer.C:
				default:
				}
			}
			staleTimer.Reset(staleTimeout)

			blockNum := header.Number.Uint64()
			if blockNum <= s.lastBlock.Load() {
				continue
			}

			if header.BaseFee != nil {
				s.lastBaseFeeMu.Lock()
				s.lastBaseFee = new(big.Int).Set(header.BaseFee)
				s.lastBaseFeeMu.Unlock()
			}

			s.lastBlock.Store(blockNum)

			scanStart := time.Now()

			func() {
				scanCtx, scanCancel := context.WithTimeout(s.ctx, 5*time.Second)
				defer scanCancel()

				defer func() {
					if r := recover(); r != nil {
						logger.Error("[SONIC] Panic in block processing",
							logger.Uint64("block", blockNum),
							logger.Any("recover", r),
						)
					}
				}()

				if scanErr := s.eventDrivenScan(scanCtx, blockNum, header); scanErr != nil {
					logger.Debug("[SONIC] Event scan error",
						logger.Uint64("block", blockNum),
						logger.Err(scanErr),
					)
				}
			}()

			scanDuration := time.Since(scanStart)
			s.lastScanTime.Store(time.Now().UnixNano())
			s.lastScanDurationMs.Store(scanDuration.Milliseconds())
			s.totalScans.Add(1)

			if scanDuration > 100*time.Millisecond {
				logger.Warn("[SONIC] Block scan slow",
					logger.Uint64("block", blockNum),
					logger.String("scan_time", scanDuration.String()),
				)
			}
		}
	}
}

//  EVENT-DRIVEN SCAN — main hot path, runs every block

func (s *SonicOnchainExecutor) eventDrivenScan(ctx context.Context, blockNum uint64, header *types.Header) error {
	cycleStart := time.Now()

	g := s.graph.Load()
	if g == nil {
		return nil
	}

	// Step 1: eth_getLogs for Sync + SwapV3 events in this block.
	// Independent timeout — does NOT inherit parent scanCtx deadline.
	// Base 800ms; extend to 1500ms when background scanReserves multicall is running
	// (it saturates the node's HTTP connection pool, causing getLogs to queue).
	getLogsTimeout := 2000 * time.Millisecond
	if s.bgRefreshActive.Load() == 1 {
		getLogsTimeout = 4000 * time.Millisecond
	}
	t1 := time.Now()
	logCtx, logCancel := context.WithTimeout(s.ctx, getLogsTimeout)
	blockBig := new(big.Int).SetUint64(blockNum)
	logs, err := s.evmClient.GetLogs(logCtx, ethereum.FilterQuery{
		FromBlock: blockBig,
		ToBlock:   blockBig,
		Topics:    [][]common.Hash{{sonicSyncTopicV2, sonicSwapTopicV3}},
	})
	logCancel()
	if err != nil {
		logger.Warn("[SONIC] getLogs timeout/error, continuing with cached reserves",
			logger.Uint64("block", blockNum),
			logger.String("elapsed", time.Since(t1).String()),
			logger.Err(err),
		)
		// Don't return error — continue scan with cached reserves (no changed pools)
		logs = nil
	}
	t2 := time.Now()

	// Step 2: Parse events, update eventCache
	// Hold RLock for entire event parsing loop to prevent concurrent map write race
	// from addLivePool. The lock is lightweight (RLock) and the loop is fast.
	s.poolAddrIndexMu.RLock()
	changedPools := make(map[uint64]struct{}, 64)

	for _, log := range logs {
		pidx, ok := s.poolAddrToIndex[log.Address]
		if !ok {
			continue
		}
		changedPools[pidx] = struct{}{}

		switch log.Topics[0] {
		case sonicSyncTopicV2:
			// Sync(uint112 reserve0, uint112 reserve1)
			if len(log.Data) < 64 {
				continue
			}
			r0 := new(big.Int).SetBytes(log.Data[0:32])
			r1 := new(big.Int).SetBytes(log.Data[32:64])

			s.eventCacheMu.Lock()
			s.eventCache[pidx] = &CachedReserve{
				Data: OnchainReserveData{
					PoolIndex: pidx,
					Success:   true,
					Reserve0:  r0,
					Reserve1:  r1,
				},
				BlockNumber: blockNum,
				UpdatedAt:   time.Now(),
			}
			s.eventCacheMu.Unlock()

		case sonicSwapTopicV3:
			// Swap(address,address,int256,int256,uint160,uint128,int24)
			if len(log.Data) < 160 {
				continue
			}
			// sqrtPriceX96 at offset 64, liquidity at 96, tick at 128
			sqrtPriceX96 := new(big.Int).SetBytes(log.Data[64:96])
			liquidity := new(big.Int).SetBytes(log.Data[96:128])
			tickRaw := new(big.Int).SetBytes(log.Data[128:160])

			// Sign-extend tick from 24 bits
			tick := int32(tickRaw.Int64())
			if tickRaw.Bit(255) == 1 {
				tick = int32(new(big.Int).Sub(tickRaw, new(big.Int).Lsh(big.NewInt(1), 256)).Int64())
			}

			// Compute virtual reserves
			vr0, vr1 := v3VirtualReservesOnchain(sqrtPriceX96, liquidity)

			s.eventCacheMu.Lock()
			s.eventCache[pidx] = &CachedReserve{
				Data: OnchainReserveData{
					PoolIndex:    pidx,
					Success:      true,
					Reserve0:     vr0,
					Reserve1:     vr1,
					SqrtPriceX96: sqrtPriceX96,
					Tick:         tick,
					Liquidity:    liquidity,
				},
				BlockNumber: blockNum,
				UpdatedAt:   time.Now(),
			}
			s.eventCacheMu.Unlock()
		}
	}
	s.poolAddrIndexMu.RUnlock()

	// Step 3: Build pools map (needed before contract scan for pool metadata)
	s.poolsMu.RLock()
	poolsMap := make(map[uint64]*OnchainPoolInfo, len(s.pools))
	for i := range s.pools {
		poolsMap[s.pools[i].Index] = &s.pools[i]
	}
	s.poolsMu.RUnlock()
	t3 := time.Now()

	// Step 4: FRESH RESERVES via contract scanReserves() — one eth_call per block.
	// This reads ALL route pool reserves atomically at the current block state,
	// eliminating the 5-20s staleness that caused 4000x graph-vs-reality divergence.
	// Fallback: if contract scan fails, use event cache + persistent reserves.
	var reservesMap map[uint64]*OnchainReserveData
	var contractScanOK bool

	routePoolIndices := g.GetRoutePoolIndices()

	// OPTIMIZATION: Only call contract scanReserves for CHANGED pools.
	// If no events detected this block → skip expensive eth_call entirely,
	// use persistent reserves (already fresh from previous blocks).
	if len(changedPools) > 0 {
		// Push event cache → persistentReserves (events are already parsed above)
		s.eventCacheMu.RLock()
		s.persistentReservesMu.Lock()
		for pidx := range changedPools {
			if cached, ok := s.eventCache[pidx]; ok {
				r := cached.Data
				if p, ok2 := poolsMap[r.PoolIndex]; ok2 && p.PoolType == 2 {
					r.IsStable = p.Stable
				}
				if r.SqrtPriceX96 != nil && r.SqrtPriceX96.Sign() > 0 && r.Liquidity != nil {
					vr0, vr1 := v3VirtualReservesOnchain(r.SqrtPriceX96, r.Liquidity)
					r.Reserve0 = vr0
					r.Reserve1 = vr1
				}
				// Preserve ActualBalance from previous scan — events don't carry balanceOf data
				if prev, exists := s.persistentReserves[r.PoolIndex]; exists {
					if r.ActualBalance0 == nil {
						r.ActualBalance0 = prev.ActualBalance0
					}
					if r.ActualBalance1 == nil {
						r.ActualBalance1 = prev.ActualBalance1
					}
				}
				s.persistentReserves[r.PoolIndex] = r
			}
		}
		s.persistentReservesMu.Unlock()
		s.eventCacheMu.RUnlock()
	}

	// Full contract scan every 100 blocks (~40s on Sonic) to catch non-event changes.
	// Runs in background goroutine to not block hot path.
	doFullScan := blockNum%100 == 0
	if doFullScan {
		indices := make([]uint64, 0, len(routePoolIndices))
		for idx := range routePoolIndices {
			indices = append(indices, idx)
		}
		if len(indices) > 0 {
			go func(bn uint64, idxs []uint64) {
				contractScanStart := time.Now()
				freshReserves, scanErr := s.scanReservesViaContract(idxs)
				if scanErr == nil && len(freshReserves) > 0 {
					s.persistentReservesMu.Lock()
					for i := range freshReserves {
						r := &freshReserves[i]
						if r.Success {
							if p, ok := poolsMap[r.PoolIndex]; ok && p.PoolType == 2 {
								r.IsStable = r.DynamicFee == 1 || p.Stable
							}
							if r.SqrtPriceX96 != nil && r.SqrtPriceX96.Sign() > 0 && r.Liquidity != nil {
								vr0, vr1 := v3VirtualReservesOnchain(r.SqrtPriceX96, r.Liquidity)
								r.Reserve0 = vr0
								r.Reserve1 = vr1
							}
							// Preserve ActualBalance from multicall3 scan
							if prev, exists := s.persistentReserves[r.PoolIndex]; exists {
								if r.ActualBalance0 == nil {
									r.ActualBalance0 = prev.ActualBalance0
								}
								if r.ActualBalance1 == nil {
									r.ActualBalance1 = prev.ActualBalance1
								}
							}
							s.persistentReserves[r.PoolIndex] = *r
						}
					}
					s.persistentReservesMu.Unlock()

					logger.Info("[SONIC] Contract scanReserves OK (background)",
						logger.Uint64("block", bn),
						logger.Int("scanned_pools", len(idxs)),
						logger.Int64("scan_ms", time.Since(contractScanStart).Milliseconds()),
					)
				} else if scanErr != nil {
					logger.Warn("[SONIC] Contract scanReserves failed",
						logger.Uint64("block", bn),
						logger.Err(scanErr),
					)
				}
			}(blockNum, indices)
		}
	}

	// Build reservesMap from persistent reserves (always has latest data).
	// This is O(route_pools) — much cheaper than eth_call.
	s.persistentReservesMu.RLock()
	reservesMap = make(map[uint64]*OnchainReserveData, len(routePoolIndices))
	for pidx := range routePoolIndices {
		if data, ok := s.persistentReserves[pidx]; ok {
			d := data
			reservesMap[pidx] = &d
		}
	}
	s.persistentReservesMu.RUnlock()
	// Mark contractScanOK if we have reserves (from this or previous blocks)
	if len(reservesMap) > 0 {
		contractScanOK = true
	}

	// Fallback: event cache + persistent reserves (old path)
	if !contractScanOK {
		if len(changedPools) == 0 {
			return nil // no DEX activity this block and no contract scan
		}

		// Push event cache → persistentReserves
		s.eventCacheMu.RLock()
		updates := make(map[uint64]OnchainReserveData, len(changedPools))
		for pidx := range changedPools {
			if cached, ok := s.eventCache[pidx]; ok {
				updates[pidx] = cached.Data
			}
		}
		s.eventCacheMu.RUnlock()

		s.persistentReservesMu.Lock()
		for pidx, data := range updates {
			// Preserve ActualBalance from multicall3 scan
			if prev, exists := s.persistentReserves[pidx]; exists {
				if data.ActualBalance0 == nil {
					data.ActualBalance0 = prev.ActualBalance0
				}
				if data.ActualBalance1 == nil {
					data.ActualBalance1 = prev.ActualBalance1
				}
			}
			s.persistentReserves[pidx] = data
		}
		s.persistentReservesMu.Unlock()

		// Build reservesMap from persistentReserves + fresh events overlay
		s.persistentReservesMu.RLock()
		reservesMap = make(map[uint64]*OnchainReserveData, len(s.persistentReserves))
		for pidx, data := range s.persistentReserves {
			d := data
			reservesMap[pidx] = &d
		}
		s.persistentReservesMu.RUnlock()

		s.eventCacheMu.RLock()
		for pidx, cached := range s.eventCache {
			if cached.BlockNumber+300 >= blockNum {
				d := cached.Data
				// Preserve ActualBalance from persistentReserves — event-based updates
				// (Sync/Swap logs) don't include token balances, but the multicall3
				// scan reads them. Without this, the V3/Algebra balance cap is lost.
				if prev, ok := reservesMap[pidx]; ok {
					if d.ActualBalance0 == nil && prev.ActualBalance0 != nil {
						d.ActualBalance0 = prev.ActualBalance0
					}
					if d.ActualBalance1 == nil && prev.ActualBalance1 != nil {
						d.ActualBalance1 = prev.ActualBalance1
					}
				}
				reservesMap[pidx] = &d
			}
		}
		s.eventCacheMu.RUnlock()
	}

	// Evict stale event cache periodically
	s.eventCacheMu.Lock()
	if len(s.eventCache) > 50000 {
		for pidx, cached := range s.eventCache {
			if cached.BlockNumber+300 < blockNum {
				delete(s.eventCache, pidx)
			}
		}
	}
	s.eventCacheMu.Unlock()

	t4 := time.Now()
	// Step 7: Invalidate route cache — ONLY for pools with ACTUALLY changed reserves.
	// Even when contract scan succeeds, most pools don't change every block.
	// Comparing fresh vs previous reserves avoids re-evaluating 530K routes needlessly.
	var dirtyRoutes map[int]struct{}
	if contractScanOK {
		// Determine which pools actually changed by comparing fresh vs previous reserves
		actualChanged := make([]uint64, 0, len(changedPools)+32)

		// Include event-detected changes (Sync/Swap logs this block)
		for pidx := range changedPools {
			actualChanged = append(actualChanged, pidx)
		}

		// Also compare fresh contract scan vs previous persistent reserves for route pools
		// (catches changes not seen via events, e.g. internal swaps)
		s.prevReservesMu.RLock()
		for pidx, fresh := range reservesMap {
			if _, already := changedPools[pidx]; already {
				continue // already in dirty set from events
			}
			prev, exists := s.prevReserves[pidx]
			if !exists {
				actualChanged = append(actualChanged, pidx) // new pool
				continue
			}
			// Compare reserves — only dirty if changed >0.1%
			if reservesChanged(prev, fresh) {
				actualChanged = append(actualChanged, pidx)
			}
		}
		s.prevReservesMu.RUnlock()

		// Update prevReserves snapshot — only for actually changed pools (not all 705)
		s.prevReservesMu.Lock()
		if s.prevReserves == nil {
			s.prevReserves = make(map[uint64]*OnchainReserveData, len(reservesMap))
			for pidx, data := range reservesMap {
				d := *data
				s.prevReserves[pidx] = &d
			}
		} else {
			for _, pidx := range actualChanged {
				if data, ok := reservesMap[pidx]; ok {
					d := *data
					s.prevReserves[pidx] = &d
				}
			}
		}
		s.prevReservesMu.Unlock()

		dirtyRoutes = g.InvalidateRouteCacheForPools(actualChanged)
	} else {
		changedSlice := make([]uint64, 0, len(changedPools))
		for pidx := range changedPools {
			changedSlice = append(changedSlice, pidx)
		}
		dirtyRoutes = g.InvalidateRouteCacheForPools(changedSlice)
	}

	t5 := time.Now()
	// Early return: nothing changed, cache is valid → skip all heavy work
	if dirtyRoutes != nil && len(dirtyRoutes) == 0 {
		return nil
	}

	// Step 8: Get Sonic native price for profit calculation
	sonicPriceUSD := s.getSonicPriceUSD(g, reservesMap, poolsMap)
	if sonicPriceUSD.IsZero() {
		sonicPriceUSD = decimal.RequireFromString("0.50") // fallback
	}
	// Diagnostic: log sonicPriceUSD every 20 blocks
	if blockNum%20 == 0 {
		s.writeDebugLog(map[string]interface{}{
			"event":           "sonic_price",
			"block":           blockNum,
			"sonic_price_usd": sonicPriceUSD.StringFixed(8),
		})
	}

	// Step 9: Build blacklist + skip routes
	s.blacklistedTokensMu.RLock()
	blacklist := make(map[common.Address]struct{}, len(s.blacklistedTokens))
	now := time.Now()
	for addr, expiry := range s.blacklistedTokens {
		if expiry.After(now) {
			blacklist[addr] = struct{}{}
		}
	}
	s.blacklistedTokensMu.RUnlock()
	s.permanentBlacklistMu.RLock()
	for addr := range s.permanentBlacklist {
		blacklist[addr] = struct{}{}
	}
	s.permanentBlacklistMu.RUnlock()

	skipRoutes := make(map[string]struct{})
	s.sessionBlacklistRoutesMu.RLock()
	for rk := range s.sessionBlacklistRoutes {
		skipRoutes[rk] = struct{}{}
	}
	s.sessionBlacklistRoutesMu.RUnlock()
	s.failedRoutesMu.Lock()
	for rk, entry := range s.failedRoutes {
		cooldown := getRouteCooldownFromConfig(&s.config.Executor, entry.Reason, entry.Count)
		if blockNum < entry.Block+cooldown {
			skipRoutes[rk] = struct{}{}
		}
		// Clean up old entries (>10000 blocks ~83 min on Sonic) to prevent memory leak.
		// Same pattern as Avalanche but with shorter TTL for Sonic's 0.5s blocks.
		if blockNum-entry.Block > 10000 {
			delete(s.failedRoutes, rk)
		}
	}
	s.failedRoutesMu.Unlock()

	// Step 10: Get base fee
	s.lastBaseFeeMu.RLock()
	baseFee := s.lastBaseFee
	s.lastBaseFeeMu.RUnlock()
	if baseFee == nil {
		baseFee = big.NewInt(1_000_000_000) // 1 gwei fallback (Sonic typical gas price)
	}

	// Build per-cycle price cache using ALL persistent reserves (12K+ pools).
	// OPTIMIZATION: prices change <0.1% per block — rebuild only every 5 blocks.
	// Between rebuilds, reuse the cached priceCache (already on SonicGraph).
	const priceCacheRebuildInterval uint64 = 20 // ~10s at 0.5s blocks; prices change <0.1%
	var priceBuildMs int64
	needPriceRebuild := blockNum >= s.lastPriceBuildBlock+priceCacheRebuildInterval || s.lastPriceBuildBlock == 0
	g.priceCacheMu.RLock()
	hasPriceCache := g.priceCache != nil && len(g.priceCache) > 0
	g.priceCacheMu.RUnlock()
	if !hasPriceCache {
		needPriceRebuild = true
	}

	if needPriceRebuild {
		priceBuildStart := time.Now()
		// PERF: pass pointers directly — BuildPriceCache is read-only on reserves.
		// Snapshot under RLock is safe because blockLoop is single-goroutine.
		s.persistentReservesMu.RLock()
		priceReserves := make(map[uint64]*OnchainReserveData, len(s.persistentReserves))
		for pidx := range s.persistentReserves {
			d := s.persistentReserves[pidx]
			priceReserves[pidx] = &d
		}
		s.persistentReservesMu.RUnlock()
		g.BuildPriceCache(sonicPriceUSD, priceReserves, poolsMap)
		// Supplement with DexScreener prices for tokens not found on-chain
		s.dexScreenerPricesMu.RLock()
		if len(s.dexScreenerPrices) > 0 {
			g.priceCacheMu.Lock()
			if g.priceCache != nil {
				for addr, price := range s.dexScreenerPrices {
					if _, exists := g.priceCache[addr]; !exists {
						g.priceCache[addr] = price
					}
				}
			}
			g.priceCacheMu.Unlock()
		}
		s.dexScreenerPricesMu.RUnlock()
		s.lastPriceBuildBlock = blockNum
		priceBuildMs = time.Since(priceBuildStart).Milliseconds()
	}
	// NOTE: no ClearPriceCache — price cache persists across blocks until next rebuild

	// Step 11: Parallel hop evaluation — scanEnd after price cache build
	scanEnd := time.Now()
	// Diagnostic: granular breakdown for every slow scan (>30ms) — TEMP for tuning
	if scanEnd.Sub(cycleStart).Milliseconds() > 30 {
		logger.Info("[SONIC] scan phase breakdown",
			logger.Uint64("block", blockNum),
			logger.Int64("getLogs_ms", t2.Sub(t1).Milliseconds()),
			logger.Int64("parse+poolsMap_ms", t3.Sub(t2).Milliseconds()),
			logger.Int64("contractScan+reserves_ms", t4.Sub(t3).Milliseconds()),
			logger.Int64("dirty+blacklist_ms", t5.Sub(t4).Milliseconds()),
			logger.Int64("price_build_ms", priceBuildMs),
			logger.Bool("price_rebuilt", needPriceRebuild),
			logger.Int64("total_scan_ms", scanEnd.Sub(cycleStart).Milliseconds()),
			logger.Int("changed_pools", len(changedPools)),
			logger.Int("dirty_routes", len(dirtyRoutes)),
		)
	}

	twoEnd := g.GetTwoHopEnd()
	threeEnd := g.GetThreeHopEnd()
	total := g.GetRouteCount()

	// Set evalReserves/evalPools ONCE before spawning goroutines.
	// Protected by evalMu to prevent race with concurrent reads.
	g.evalMu.Lock()
	g.evalReserves = reservesMap
	g.evalPools = poolsMap
	g.evalMu.Unlock()

	var allOpps []*SonicOpportunity
	var oppsMu sync.Mutex

	// Reset diagnostic counters before each scan cycle so they reflect THIS block only
	g.ResetDiagnostics()

	var wgHops sync.WaitGroup
	evaluate := func(start, end int) {
		defer wgHops.Done()
		opps := g.FindProfitableByHops(
			reservesMap, poolsMap, s.minProfitAfterGas, sonicPriceUSD,
			s.maxFlashAmountUSD, baseFee, blacklist, skipRoutes, nil,
			start, end, dirtyRoutes,
		)
		if len(opps) > 0 {
			oppsMu.Lock()
			allOpps = append(allOpps, opps...)
			oppsMu.Unlock()
		}
	}

	// All hops run in parallel: 2-hop, 3-hop, and 4-hop (if enabled).
	// 4-hop uses the same WaitGroup — we wait for all to finish.
	// findProfitableInRange has its own 80ms internal deadline, so 4-hop
	// cannot block forever.
	has4Hop := threeEnd < total
	if has4Hop {
		wgHops.Add(3)
	} else {
		wgHops.Add(2)
	}
	go evaluate(0, twoEnd)
	go evaluate(twoEnd, threeEnd)
	if has4Hop {
		go evaluate(threeEnd, total)
	}
	wgHops.Wait()
	g.SnapshotDiagnostics()

	// Clear eval references after all goroutines finish — prevent stale data
	// from leaking into later cycles.
	g.evalMu.Lock()
	g.evalReserves = nil
	g.evalPools = nil
	g.evalMu.Unlock()

	routeEnd := time.Now()

	if len(allOpps) == 0 {
		// Store timing even when no opps found
		s.lastCycleTiming.Store(&MonitorCycleTiming{
			BlockToScanMs: scanEnd.Sub(cycleStart).Milliseconds(),
			ScanMs:        scanEnd.Sub(cycleStart).Milliseconds(),
			RouteMs:       routeEnd.Sub(scanEnd).Milliseconds(),
			TotalMs:       routeEnd.Sub(cycleStart).Milliseconds(),
		})
		// Debug log every 10 blocks to confirm scanner is alive
		if blockNum%10 == 0 {
			s.writeDebugLog(map[string]interface{}{
				"event":         "scan_cycle",
				"block":         blockNum,
				"reserves":      len(reservesMap),
				"routes":        total,
				"dirty_routes":  len(dirtyRoutes),
				"opps":          0,
				"contract_scan": contractScanOK,
				"scan_ms":       scanEnd.Sub(cycleStart).Milliseconds(),
				"route_ms":      routeEnd.Sub(scanEnd).Milliseconds(),
				"total_ms":      routeEnd.Sub(cycleStart).Milliseconds(),
			})
		}
		return nil
	}

	s.totalOpps.Add(uint64(len(allOpps)))

	// Monitor event: opportunities found
	bestProfit := ""
	bestRoute := ""
	if len(allOpps) > 0 {
		bestRoute = allOpps[0].Route
		bestProfit = allOpps[0].ProfitUSD.StringFixed(2)
	}
	s.monitorEvents.Add(MonitorEvent{
		Time:      time.Now().UTC().Format(time.RFC3339Nano),
		Type:      "opp_found",
		Chain:     "sonic",
		Route:     fmt.Sprintf("%d opportunities, best: %s", len(allOpps), bestRoute),
		ProfitUSD: bestProfit,
		BlockNum:  blockNum,
	})

	// Debug log: opportunities found
	s.writeDebugLog(map[string]interface{}{
		"event":       "opp_found",
		"block":       blockNum,
		"opps":        len(allOpps),
		"best_route":  bestRoute,
		"best_profit": bestProfit,
		"reserves":    len(reservesMap),
		"routes":      total,
		"scan_ms":     scanEnd.Sub(cycleStart).Milliseconds(),
		"route_ms":    routeEnd.Sub(scanEnd).Milliseconds(),
	})

	// Notify callback
	s.onOppsFoundMu.RLock()
	cb := s.onOppsFound
	s.onOppsFoundMu.RUnlock()
	if cb != nil {
		go cb(allOpps, poolsMap, blockNum)
	}

	// Step 12: Simulate and execute best opportunity
	s.executeTopOpportunities(ctx, blockNum, allOpps, poolsMap, g, baseFee, sonicPriceUSD, reservesMap)

	execEnd := time.Now()

	// Store full cycle timing
	s.lastCycleTiming.Store(&MonitorCycleTiming{
		BlockToScanMs: scanEnd.Sub(cycleStart).Milliseconds(),
		ScanMs:        scanEnd.Sub(cycleStart).Milliseconds(),
		RouteMs:       routeEnd.Sub(scanEnd).Milliseconds(),
		SimMs:         execEnd.Sub(routeEnd).Milliseconds(),
		ExecMs:        execEnd.Sub(routeEnd).Milliseconds(),
		TotalMs:       execEnd.Sub(cycleStart).Milliseconds(),
	})

	return nil
}

//  PRE-FLIGHT RESERVE REFRESH — Multicall3 fresh reserves before eth_call

// sonicPreFlightCheck reads fresh reserves for route pools via Multicall3,
// re-simulates the route, and checks if it's still profitable.
// Catches stale-reserve false positives BEFORE the expensive eth_call.
// If the original flash amount is no longer profitable, probes smaller amounts.
func (s *SonicOnchainExecutor) sonicPreFlightCheck(
	opp *SonicOpportunity,
	poolsMap map[uint64]*OnchainPoolInfo,
	g *SonicGraph,
	baseFee *big.Int,
	sonicPriceUSD decimal.Decimal,
) (bool, decimal.Decimal) {
	if g == nil || len(opp.Steps) == 0 {
		return false, decimal.Zero
	}

	// Use contract scanReserves() for preflight — single eth_call for all hops,
	// same data source the execution contract sees. This eliminates preflight-vs-execution divergence.
	indices := make([]uint64, len(opp.Steps))
	for i, step := range opp.Steps {
		indices[i] = step.PoolIndex.Uint64()
	}

	freshReserves, err := s.scanReservesViaContract(indices)
	if err != nil {
		logger.Warn("[SONIC] preflight: contract scanReserves failed, falling back to direct RPC",
			logger.Err(err),
			logger.String("route", opp.Route),
		)
		// Fallback: read reserves directly for each pool via individual RPC calls
		freshReserves = make([]OnchainReserveData, 0, len(indices))
		for _, pidx := range indices {
			p, pOK := poolsMap[pidx]
			if !pOK {
				continue
			}
			fallbackCtx, fallbackCancel := context.WithTimeout(s.ctx, 2*time.Second)
			fr, frErr := s.directGetReserves(fallbackCtx, p)
			fallbackCancel()
			if frErr == nil && fr != nil {
				freshReserves = append(freshReserves, *fr)
			}
		}
		if len(freshReserves) == 0 {
			return false, decimal.Zero
		}
	}

	// Build per-hop freshRes array
	freshRes := make([]OnchainReserveData, len(opp.Steps))
	freshByIdx := make(map[uint64]*OnchainReserveData, len(freshReserves))
	for i := range freshReserves {
		freshByIdx[freshReserves[i].PoolIndex] = &freshReserves[i]
	}

	for i, step := range opp.Steps {
		pidx := step.PoolIndex.Uint64()
		r, ok := freshByIdx[pidx]
		if !ok || !r.Success {
			// Contract scanReserves fails for Algebra (type=3) pools due to
			// non-standard globalState() return signature. Fall back to direct
			// RPC via directGetReserves (globalState + liquidity calls).
			p, pOK := poolsMap[pidx]
			if pOK && (p.PoolType == 3 || p.PoolType == 1) {
				fallbackCtx, fallbackCancel := context.WithTimeout(s.ctx, 2*time.Second)
				fr, frErr := s.directGetReserves(fallbackCtx, p)
				fallbackCancel()
				if frErr == nil && fr != nil {
					freshByIdx[pidx] = fr
					r = fr
					ok = true
				}
			}
		}
		if !ok || !r.Success {
			poolType := uint8(255)
			if p, ok2 := poolsMap[pidx]; ok2 {
				poolType = p.PoolType
			}
			logger.Warn("[SONIC] preflight: fresh reserve read failed",
				logger.Int("hop", i),
				logger.Int("total_hops", len(opp.Steps)),
				logger.Uint64("pool_index", pidx),
				logger.Int("pool_type", int(poolType)),
				logger.String("route", opp.Route),
				logger.String("graph_profit", opp.ProfitUSD.StringFixed(4)),
			)
			return false, decimal.Zero
		}

		freshRes[i] = *r
		// Propagate stable flag from pool metadata / contract dynamicFee
		if p, ok2 := poolsMap[pidx]; ok2 && p.PoolType == 2 {
			freshRes[i].IsStable = r.DynamicFee == 1 || p.Stable
		}
		// Compute virtual reserves for V3/Algebra
		if r.SqrtPriceX96 != nil && r.SqrtPriceX96.Sign() > 0 && r.Liquidity != nil {
			vr0, vr1 := v3VirtualReservesOnchain(r.SqrtPriceX96, r.Liquidity)
			freshRes[i].Reserve0 = vr0
			freshRes[i].Reserve1 = vr1
		}

		// Propagate ActualBalance from cached reserves (read via multicall3 balanceOf).
		// The contract scanReserves doesn't return actual balances, so we carry them
		// forward from the last multicall3 scan to cap V3/Algebra swap output.
		if freshRes[i].ActualBalance0 == nil || freshRes[i].ActualBalance1 == nil {
			s.persistentReservesMu.RLock()
			if cached, ok2 := s.persistentReserves[pidx]; ok2 {
				if cached.ActualBalance0 != nil {
					freshRes[i].ActualBalance0 = cached.ActualBalance0
				}
				if cached.ActualBalance1 != nil {
					freshRes[i].ActualBalance1 = cached.ActualBalance1
				}
			}
			s.persistentReservesMu.RUnlock()
		}
	}

	// Estimate gas cost in USD — use realistic gas estimate (matching graph),
	// not the worst-case sonicGasLimitForHops which is 10x higher (for eth_call gas limit).
	var gasLimit uint64 = 80_000 // base: flash loan overhead
	for _, step := range opp.Steps {
		pidx := step.PoolIndex.Uint64()
		if p, ok := poolsMap[pidx]; ok {
			switch p.PoolType {
			case 0:
				gasLimit += 65_000
			case 1:
				gasLimit += 100_000
			case 2:
				gasLimit += 70_000
			case 3:
				gasLimit += 110_000
			default:
				gasLimit += 85_000
			}
		} else {
			gasLimit += 85_000
		}
	}
	gasPrice := baseFee
	if gasPrice == nil || gasPrice.Sign() <= 0 {
		gasPrice = big.NewInt(1_000_000_000) // 1 gwei fallback — Sonic gas is very cheap
	}
	gasCostWei := new(big.Int).Mul(big.NewInt(int64(gasLimit)), gasPrice)
	sonicPrice := g.getTokenPriceUSD(sonicWS, sonicPriceUSD)
	gasCostUSD := sonicPrice.Mul(decimal.NewFromBigInt(gasCostWei, -18))
	// Sonic FeeM: gas refund — effective cost is reduced by discount percentage
	feeMDiscount := s.config.Executor.SonicFeeMGasDiscount
	if feeMDiscount > 0 {
		gasCostUSD = gasCostUSD.Mul(decimal.NewFromFloat(1.0 - feeMDiscount))
	} else {
		gasCostUSD = gasCostUSD.Mul(decimal.RequireFromString("0.10")) // default 90% refund
	}

	// Resolve flash token decimals
	var flashDecimals uint8 = 18
	g.mu.RLock()
	if d, ok := g.tokenDecimals[opp.FlashToken]; ok && d > 0 {
		flashDecimals = d
	}
	g.mu.RUnlock()

	// Try original flash amount
	profitUSD := s.sonicSimulateRouteWithFreshReserves(g, opp, freshRes, poolsMap, opp.FlashAmount, gasCostUSD, sonicPriceUSD, flashDecimals)
	if profitUSD.IsPositive() {
		return true, profitUSD
	}

	// Reoptimize: probe 50%, 25%, 75% of original amount
	origAmount := opp.FlashAmount
	probeFactors := []int64{50, 25, 75}
	bestProfit := profitUSD
	bestAmount := origAmount

	for _, pct := range probeFactors {
		probeAmount := new(big.Int).Mul(origAmount, big.NewInt(pct))
		probeAmount.Div(probeAmount, big.NewInt(100))
		if probeAmount.Sign() <= 0 {
			continue
		}
		pf := s.sonicSimulateRouteWithFreshReserves(g, opp, freshRes, poolsMap, probeAmount, gasCostUSD, sonicPriceUSD, flashDecimals)
		if pf.GreaterThan(bestProfit) {
			bestProfit = pf
			bestAmount = new(big.Int).Set(probeAmount)
		}
	}

	// Ternary search around best found amount
	if bestProfit.IsPositive() && bestAmount.Cmp(origAmount) != 0 {
		lo := new(big.Int).Mul(bestAmount, big.NewInt(70))
		lo.Div(lo, big.NewInt(100))
		hi := new(big.Int).Mul(bestAmount, big.NewInt(130))
		hi.Div(hi, big.NewInt(100))
		if hi.Cmp(origAmount) > 0 {
			hi.Set(origAmount)
		}

		for iter := 0; iter < 8; iter++ {
			diff := new(big.Int).Sub(hi, lo)
			if diff.Cmp(big.NewInt(1000)) < 0 {
				break
			}
			third := new(big.Int).Div(diff, big.NewInt(3))
			m1 := new(big.Int).Add(lo, third)
			m2 := new(big.Int).Sub(hi, third)

			p1 := s.sonicSimulateRouteWithFreshReserves(g, opp, freshRes, poolsMap, m1, gasCostUSD, sonicPriceUSD, flashDecimals)
			p2 := s.sonicSimulateRouteWithFreshReserves(g, opp, freshRes, poolsMap, m2, gasCostUSD, sonicPriceUSD, flashDecimals)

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

	if bestProfit.IsPositive() {
		oldProfitUSD := opp.ProfitUSD
		opp.FlashAmount = bestAmount
		opp.ProfitUSD = bestProfit
		logger.Info("[SONIC] preflight REOPTIMIZED",
			logger.String("route", opp.Route),
			logger.String("old_profit_usd", oldProfitUSD.StringFixed(2)),
			logger.String("new_profit_usd", bestProfit.StringFixed(2)),
		)
		return true, bestProfit
	}

	return false, bestProfit
}

// sonicSimulateRouteWithFreshReserves simulates a route using pre-fetched fresh reserves.
func (s *SonicOnchainExecutor) sonicSimulateRouteWithFreshReserves(
	g *SonicGraph,
	opp *SonicOpportunity,
	freshRes []OnchainReserveData,
	poolsMap map[uint64]*OnchainPoolInfo,
	flashAmount *big.Int,
	gasCostUSD decimal.Decimal,
	sonicPriceUSD decimal.Decimal,
	flashDecimals uint8,
) decimal.Decimal {
	currentAmount := new(big.Int).Set(flashAmount)

	for i, step := range opp.Steps {
		pidx := step.PoolIndex.Uint64()
		pool, ok := poolsMap[pidx]
		if !ok {
			return decimal.Zero
		}

		res := &freshRes[i]
		amountIn := new(big.Int).Set(currentAmount)
		amountOut := g.simulatePoolSwap(pool, res, step.ZeroForOne, currentAmount)
		if amountOut == nil || amountOut.Sign() <= 0 {
			return decimal.Zero
		}

		// Reduced safety margin for preflight: reserves are FRESH (scanReserves),
		// so only account for 1-block drift. Use 2x smaller margin than graph scan.
		divisor := getSonicSafetyDivisorWithRes(pool, res)
		reducedDivisor := new(big.Int).Mul(divisor, big.NewInt(2))
		margin := new(big.Int).Div(amountOut, reducedDivisor)
		amountOut.Sub(amountOut, margin)

		// Per-hop diagnostics for first call only (flash amount == opp.FlashAmount)
		if flashAmount.Cmp(opp.FlashAmount) == 0 {
			s.writeDebugLog(map[string]interface{}{
				"event":      "preflight_hop",
				"route":      opp.Route,
				"hop":        i,
				"pool_index": pidx,
				"pool_type":  pool.PoolType,
				"fee":        pool.Fee,
				"z41":        step.ZeroForOne,
				"amount_in":  amountIn.String(),
				"amount_out": amountOut.String(),
				"r0":         res.Reserve0.String(),
				"r1":         res.Reserve1.String(),
				"sqrt_p": func() string {
					if res.SqrtPriceX96 != nil {
						return res.SqrtPriceX96.String()
					}
					return "nil"
				}(),
				"liq": func() string {
					if res.Liquidity != nil {
						return res.Liquidity.String()
					}
					return "nil"
				}(),
				"dyn_fee":   res.DynamicFee,
				"is_stable": res.IsStable,
			})
		}

		currentAmount = amountOut
	}

	if currentAmount.Cmp(flashAmount) <= 0 {
		return decimal.Zero
	}
	rawProfit := new(big.Int).Sub(currentAmount, flashAmount)

	// Flash fee: BEETS vault = 0%, Aave V3 = 5bps.
	// Must deduct here to match graph calculation and contract behavior.
	g.flashLoanInfoMu.RLock()
	flashInfo, hasFlash := g.flashLoanInfo[opp.FlashToken]
	g.flashLoanInfoMu.RUnlock()
	if hasFlash && flashInfo.Fee > 0 {
		flashFeeWei := new(big.Int).Mul(flashAmount, big.NewInt(int64(flashInfo.Fee)))
		flashFeeWei.Div(flashFeeWei, big10000)
		rawProfit.Sub(rawProfit, flashFeeWei)
	}
	if rawProfit.Sign() <= 0 {
		return decimal.Zero
	}

	// Convert profit from token wei to USD using correct decimals
	tokenPrice := g.getTokenPriceUSD(opp.FlashToken, sonicPriceUSD)
	profitUSD := tokenPrice.Mul(decimal.NewFromBigInt(rawProfit, -int32(flashDecimals)))
	return profitUSD.Sub(gasCostUSD)
}

//  EXECUTE TOP OPPORTUNITIES — simulate via eth_call then send TX

func (s *SonicOnchainExecutor) executeTopOpportunities(
	ctx context.Context,
	blockNum uint64,
	opps []*SonicOpportunity,
	poolsMap map[uint64]*OnchainPoolInfo,
	g *SonicGraph,
	baseFee *big.Int,
	sonicPriceUSD decimal.Decimal,
	graphReserves map[uint64]*OnchainReserveData,
) {
	// Circuit breaker check
	if s.cbIsOpen() {
		return
	}

	// Pending TX check
	if s.isPendingTxActive(blockNum) {
		return
	}

	// Sort by profit descending, take top candidates only.
	// With 478+ phantom opps each getting eth_call preflight, unlimited loop = 8s+ per block.
	sort.Slice(opps, func(i, j int) bool {
		return opps[i].ProfitUSD.GreaterThan(opps[j].ProfitUSD)
	})
	const maxOppCandidates = 20
	if len(opps) > maxOppCandidates {
		opps = opps[:maxOppCandidates]
	}

	type candidate struct {
		opp              *SonicOpportunity
		flashSource      flashSourceResult
		simProfit        *big.Int
		activeFlashToken common.Address  // may differ from opp.FlashToken after 2-leg inversion
		activeFlashAmt   *big.Int        // may differ from opp.FlashAmount after 2-leg inversion
		activeSteps      []SwapStepParam // may differ from opp.Steps after 2-leg inversion
	}

	var best *candidate

	for _, opp := range opps {
		// Scan blacklist check
		routeBlocked := false
		for _, step := range opp.Steps {
			pidx := step.PoolIndex.Uint64()
			pool, ok := poolsMap[pidx]
			if !ok {
				routeBlocked = true
				break
			}
			s.scanBlacklistMu.RLock()
			exp0, bl0 := s.scanBlacklist[pool.Token0]
			exp1, bl1 := s.scanBlacklist[pool.Token1]
			s.scanBlacklistMu.RUnlock()
			if (bl0 && exp0 > blockNum) || (bl1 && exp1 > blockNum) {
				routeBlocked = true
				break
			}
		}
		if routeBlocked {
			continue
		}

		// Phantom route guard: skip routes showing same profit across 20+ consecutive blocks
		rk := routeSignature(opp.Steps)
		if s.isPhantomRoute(rk, opp.ProfitUSD.StringFixed(2), blockNum) {
			continue
		}

		// LST profit cap: stS routes showing >$50 are almost certainly phantom
		if opp.ProfitUSD.GreaterThan(decimal.NewFromInt(50)) && s.routeContainsLST(opp, poolsMap) {
			s.phantomTrackerMu.Lock()
			s.phantomTracker[rk] = &phantomRouteEntry{
				ProfitBucket: opp.ProfitUSD.StringFixed(2),
				FirstBlock:   blockNum,
				LastBlock:    blockNum,
				Count:        5, // immediate trigger
			}
			s.phantomTrackerMu.Unlock()
			s.sessionBlacklistRoutesMu.Lock()
			s.sessionBlacklistRoutes[rk] = fmt.Sprintf("lst_phantom_$%s", opp.ProfitUSD.StringFixed(0))
			s.sessionBlacklistRoutesMu.Unlock()
			logger.Warn("[SONIC] LST phantom route blacklisted",
				logger.String("route", opp.Route),
				logger.String("profit", opp.ProfitUSD.StringFixed(2)),
			)
			continue
		}

		// Graph-side per-hop diagnostic: re-simulate with graph reserves to log per-hop data
		{
			currentAmt := new(big.Int).Set(opp.FlashAmount)
			for hi, step := range opp.Steps {
				pidx := step.PoolIndex.Uint64()
				pool := poolsMap[pidx]
				res := graphReserves[pidx]
				if pool == nil || res == nil {
					break
				}
				hopIn := new(big.Int).Set(currentAmt)
				hopOut := g.simulatePoolSwap(pool, res, step.ZeroForOne, currentAmt)
				if hopOut == nil {
					break
				}
				s.writeDebugLog(map[string]interface{}{
					"event":      "graph_hop",
					"route":      opp.Route,
					"hop":        hi,
					"pool_index": pidx,
					"pool_type":  pool.PoolType,
					"fee":        pool.Fee,
					"z41":        step.ZeroForOne,
					"amount_in":  hopIn.String(),
					"amount_out": hopOut.String(),
					"r0":         res.Reserve0.String(),
					"r1":         res.Reserve1.String(),
					"sqrt_p": func() string {
						if res.SqrtPriceX96 != nil {
							return res.SqrtPriceX96.String()
						}
						return "nil"
					}(),
					"liq": func() string {
						if res.Liquidity != nil {
							return res.Liquidity.String()
						}
						return "nil"
					}(),
					"dyn_fee":   res.DynamicFee,
					"is_stable": res.IsStable,
				})
				// Apply safety margin like graph does
				divisor := getSonicSafetyDivisorWithRes(pool, res)
				margin := new(big.Int).Div(hopOut, divisor)
				hopOut.Sub(hopOut, margin)
				currentAmt = hopOut
			}
		}

		// Pre-flight: read fresh reserves via scanReserves and re-simulate
		pfPass, pfProfit := s.sonicPreFlightCheck(opp, poolsMap, g, baseFee, sonicPriceUSD)
		if !pfPass {
			s.totalPreflightReject.Add(1)
			// Recalculate graph profit with current graphReserves for comparison
			graphRecalcProfit := g.simulateRouteProfit(
				&PrecomputedRoute{
					BaseToken: opp.FlashToken,
					Steps: func() []RouteStep {
						rs := make([]RouteStep, len(opp.Steps))
						for i, s := range opp.Steps {
							rs[i] = RouteStep{PoolIndex: s.PoolIndex.Uint64(), ZeroForOne: s.ZeroForOne}
						}
						return rs
					}(),
				},
				graphReserves, poolsMap, opp.FlashAmount,
			)
			s.writeDebugLog(map[string]interface{}{
				"event":             "sim_preflight_reject",
				"block":             blockNum,
				"route":             opp.Route,
				"flash_amount":      opp.FlashAmount.String(),
				"stored_profit_wei": opp.ExpectedProfit.String(),
				"graph_profit_usd":  opp.ProfitUSD.StringFixed(4),
				"graph_recalc_wei": func() string {
					if graphRecalcProfit != nil {
						return graphRecalcProfit.String()
					}
					return "nil"
				}(),
				"preflight_profit": pfProfit.StringFixed(4),
				"sonic_price":      sonicPriceUSD.StringFixed(4),
			})
			continue
		}
		s.totalPreflightPass.Add(1)

		// Collect pool addresses used in route — flash pool must not overlap (reentrancy lock)
		routePoolAddrs := make(map[common.Address]bool, len(opp.Steps))
		for _, step := range opp.Steps {
			pidx := step.PoolIndex.Uint64()
			if p, ok := poolsMap[pidx]; ok {
				routePoolAddrs[p.Pool] = true
			}
		}

		// Determine flash loan source
		activeFlashToken := opp.FlashToken
		activeFlashAmount := opp.FlashAmount
		activeSteps := opp.Steps
		flashSource := s.determineFlashSource(ctx, activeFlashToken, activeFlashAmount, routePoolAddrs)
		if flashSource.Source == 255 || flashSource.Err != nil {
			// Fallback: for 2-leg routes, try inverting to use the other token as flash
			invToken, invAmount, invSteps, invSource, invOK := s.tryInvertTwoLegFlash(
				ctx, opp.FlashToken, opp.FlashAmount, opp.Steps, poolsMap, routePoolAddrs,
			)
			if !invOK {
				logger.Debug("[SONIC] No flash source for opportunity (inversion also failed)",
					logger.String("route", opp.Route),
					logger.String("flash_token", opp.FlashToken.Hex()),
					logger.Err(flashSource.Err),
				)
				continue
			}
			activeFlashToken = invToken
			activeFlashAmount = invAmount
			activeSteps = invSteps
			flashSource = invSource
		}

		// Build params
		params := ArbParamsInput{
			FlashToken:  activeFlashToken,
			FlashAmount: activeFlashAmount,
			Steps:       activeSteps,
			MinProfit:   big.NewInt(0), // sim with 0 to get actual profit
			Deadline:    big.NewInt(time.Now().Add(60 * time.Second).Unix()),
			FlashSource: flashSource.Source,
			FlashPool:   flashSource.FlashPool,
			FlashFeeBps: flashSource.FlashFeeBps,
		}

		// eth_call simulation
		simCtx, simCancel := context.WithTimeout(ctx, 2*time.Second)
		simProfit, simErr := s.callExecuteSimulation(simCtx, params, new(big.Int).SetUint64(blockNum))
		simCancel()

		if simErr != nil {
			rk := routeSignature(activeSteps)
			revertReason := parseSonicRevertReason(simErr.Error())
			s.markRouteFailedWithBlacklist(rk, blockNum, "sim_revert")

			// Do NOT deactivate pools on simulation reverts — reverts are normal
			// in arbitrage (price moved, timing, flash loan issues). Only honeypot/tax
			// token detection triggers pool-level action.

			// Auto-blacklist tokens on OutOfGas (likely tax/hook token with expensive transfers).
			// NOTE: TransferFailed is NOT a honeypot indicator — it means the route was
			// unprofitable and the flash loan repayment failed (insufficient balance).
			if revertReason == "OutOfGas" {
				s.handleTaxTokenSuspect(ctx, opp, poolsMap, blockNum, revertReason)
			}

			// Auto-detect fee-on-transfer tokens: if a non-safe token causes
			// "insufficient profit" or "TransferFailed" across 8+ simulations,
			// it's almost certainly a tax token (invisible to getAmountOut but
			// reduces actual balance on every transfer).
			if revertReason == "Flash: insufficient profit" || revertReason == "Flash:_insufficient_profit" || revertReason == "TransferFailed" {
				s.trackInsufProfitPerToken(opp, poolsMap)
			}

			// Solidly K-invariant reverts are normal for small amounts or price edge cases.
			// Do NOT deactivate — reserve changes will resolve naturally.

			stepDetails := make([]map[string]interface{}, len(activeSteps))
			for si, st := range activeSteps {
				stepDetails[si] = map[string]interface{}{
					"pool_index":     st.PoolIndex.Uint64(),
					"zero_for_one":   st.ZeroForOne,
					"amount_out_min": st.AmountOutMin.String(),
				}
			}
			flashPoolStr := ""
			if flashSource.FlashPool != nil {
				flashPoolStr = flashSource.FlashPool.Hex()
			}
			s.writeDebugLog(map[string]interface{}{
				"event":         "sim_fail",
				"block":         blockNum,
				"route":         opp.Route,
				"reason":        "sim_revert",
				"revert_reason": revertReason,
				"graph_profit":  opp.ProfitUSD.StringFixed(4),
				"error":         simErr.Error(),
				"flash_source":  flashSource.Source,
				"flash_pool":    flashPoolStr,
				"flash_token":   activeFlashToken.Hex(),
				"flash_amount":  activeFlashAmount.String(),
				"steps":         stepDetails,
			})

			// "insufficient profit" / "TransferFailed" means Go graph overestimates vs on-chain.
			// These are NORMAL arbitrage failures — do NOT blacklist tokens.
			isNormalRevert := isNormalSimRevert(revertReason, simErr.Error())

			if revertReason == "Flash: insufficient profit" || revertReason == "Flash:_insufficient_profit" || revertReason == "TransferFailed" {
				s.phantomTrackerMu.Lock()
				entry, exists := s.phantomTracker[rk]
				if !exists {
					s.phantomTracker[rk] = &phantomRouteEntry{
						ProfitBucket: "insuf_profit",
						FirstBlock:   blockNum,
						LastBlock:    blockNum,
						Count:        3,
					}
				} else {
					entry.Count += 3
					entry.LastBlock = blockNum
					if entry.Count >= 12 {
						s.sessionBlacklistRoutesMu.Lock()
						s.sessionBlacklistRoutes[rk] = fmt.Sprintf("phantom_insuf_profit_x%d", entry.Count)
						s.sessionBlacklistRoutesMu.Unlock()
						logger.Warn("[SONIC] Route blacklisted (repeated insufficient profit)",
							logger.String("route", opp.Route),
							logger.String("profit", opp.ProfitUSD.StringFixed(2)),
						)
					}
				}
				s.phantomTrackerMu.Unlock()
			}

			s.monitorEvents.Add(MonitorEvent{
				Time:     time.Now().UTC().Format(time.RFC3339Nano),
				Type:     "sim_fail",
				Chain:    "sonic",
				Route:    opp.Route,
				Reason:   "sim_revert",
				BlockNum: blockNum,
			})
			emitEval(s.onchainEvalCh, OnchainEvalEvent{
				Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "sonic",
				Route: opp.Route, Status: "sim_fail", BlockNum: blockNum,
				Reason:         "sim_revert",
				GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
				Pipeline:       "block_scan",
			})

			// Only blacklist tokens for suspicious reverts (OutOfGas, unknown).
			// Normal reverts (TransferFailed, insufficient profit, K invariant, zero output)
			// are just unprofitable routes — blacklisting tokens blocks ALL routes through them.
			if !isNormalRevert {
				for _, step := range activeSteps {
					pidx := step.PoolIndex.Uint64()
					if pool, ok := poolsMap[pidx]; ok {
						if sonicSafeTokenSet[pool.Token0] || sonicSafeTokenSet[pool.Token1] {
							continue
						}
						s.scanBlacklistMu.Lock()
						s.scanBlacklist[pool.Token0] = blockNum + 50
						s.scanBlacklist[pool.Token1] = blockNum + 50
						s.scanBlacklistMu.Unlock()
					}
				}
				s.blacklistRouteTokens(opp, g, simErr.Error())
			}
			continue
		}

		if simProfit == nil || simProfit.Sign() <= 0 {
			rk := routeSignature(activeSteps)
			markRouteFailedEntry(s.failedRoutes, &s.failedRoutesMu, rk, blockNum, "no_profit")

			s.monitorEvents.Add(MonitorEvent{
				Time:     time.Now().UTC().Format(time.RFC3339Nano),
				Type:     "sim_fail",
				Chain:    "sonic",
				Route:    opp.Route,
				Reason:   "no_profit",
				BlockNum: blockNum,
			})
			emitEval(s.onchainEvalCh, OnchainEvalEvent{
				Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "sonic",
				Route: opp.Route, Status: "sim_fail", BlockNum: blockNum,
				Reason:         "no_profit",
				GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
				Pipeline:       "block_scan",
			})
			continue
		}

		if best == nil || simProfit.Cmp(best.simProfit) > 0 {
			best = &candidate{
				opp:              opp,
				flashSource:      flashSource,
				simProfit:        simProfit,
				activeFlashToken: activeFlashToken,
				activeFlashAmt:   activeFlashAmount,
				activeSteps:      activeSteps,
			}
		}
	}

	if best == nil {
		return
	}

	// Monitor event: sim passed
	s.writeDebugLog(map[string]interface{}{
		"event":        "sim_pass",
		"block":        blockNum,
		"route":        best.opp.Route,
		"graph_profit": best.opp.ProfitUSD.StringFixed(4),
		"sim_profit":   best.simProfit.String(),
		"flash_source": best.flashSource.Source,
	})
	s.monitorEvents.Add(MonitorEvent{
		Time:      time.Now().UTC().Format(time.RFC3339Nano),
		Type:      "sim_pass",
		Chain:     "sonic",
		Route:     best.opp.Route,
		ProfitUSD: best.opp.ProfitUSD.StringFixed(2),
		BlockNum:  blockNum,
	})
	emitEval(s.onchainEvalCh, OnchainEvalEvent{
		Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "sonic",
		Route: best.opp.Route, Status: "sim_pass", BlockNum: blockNum,
		GraphProfitUSD: best.opp.ProfitUSD.StringFixed(2),
		Pipeline:       "block_scan",
	})

	// freshRecheck removed: sonicPreFlightCheck (step 12b) already reads fresh
	// reserves via Multicall3 and re-simulates. Duplicate RPC saved ~50ms.

	// Phantom profit guard: flash loan arb profits above $10K on Sonic are almost certainly phantom
	if best.opp.ProfitUSD.GreaterThan(decimal.NewFromInt(10_000)) {
		logger.Warn("[SONIC] Phantom profit detected, skipping",
			logger.String("route", best.opp.Route),
			logger.String("profit_usd", best.opp.ProfitUSD.StringFixed(2)),
		)
		s.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "blacklisted",
			Chain:     "sonic",
			Route:     best.opp.Route,
			ProfitUSD: best.opp.ProfitUSD.StringFixed(2),
			Reason:    "phantom_profit",
			BlockNum:  blockNum,
		})
		emitEval(s.onchainEvalCh, OnchainEvalEvent{
			Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "sonic",
			Route: best.opp.Route, Status: "phantom", BlockNum: blockNum,
			Reason:         "phantom_profit",
			GraphProfitUSD: best.opp.ProfitUSD.StringFixed(2),
			Pipeline:       "block_scan",
		})
		return
	}

	// Set MinProfit = simProfit / 2 (MEV protection)
	minProfit := new(big.Int).Div(best.simProfit, big.NewInt(2))

	params := ArbParamsInput{
		FlashToken:  best.activeFlashToken,
		FlashAmount: best.activeFlashAmt,
		Steps:       best.activeSteps,
		MinProfit:   minProfit,
		Deadline:    big.NewInt(time.Now().Add(60 * time.Second).Unix()),
		FlashSource: best.flashSource.Source,
		FlashPool:   best.flashSource.FlashPool,
		FlashFeeBps: best.flashSource.FlashFeeBps,
	}

	// Fire-and-forget send
	txHash, err := s.sendTxFireAndForget(ctx, params, blockNum, best.opp, best.flashSource.Source, g)
	if err != nil {
		logger.Warn("[SONIC] TX send failed",
			logger.Uint64("block", blockNum),
			logger.String("route", best.opp.Route),
			logger.Err(err),
		)
		s.cbRecordFail()
		return
	}

	s.totalExecuted.Add(1)
	s.monitorEvents.Add(MonitorEvent{
		Time:      time.Now().UTC().Format(time.RFC3339Nano),
		Type:      "tx_sent",
		Chain:     "sonic",
		Route:     best.opp.Route,
		ProfitUSD: best.opp.ProfitUSD.StringFixed(4),
		BlockNum:  blockNum,
	})
	emitEval(s.onchainEvalCh, OnchainEvalEvent{
		Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "sonic",
		Route: best.opp.Route, Status: "tx_sent", BlockNum: blockNum,
		Reason:         txHash.Hex(),
		GraphProfitUSD: best.opp.ProfitUSD.StringFixed(2),
		Pipeline:       "block_scan",
	})

	logger.Info("[SONIC] TX sent (fire-and-forget)",
		logger.Uint64("block", blockNum),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("route", best.opp.Route),
		logger.String("profit_usd", best.opp.ProfitUSD.StringFixed(4)),
		logger.String("sim_profit_wei", best.simProfit.String()),
		logger.Uint64("flash_source", uint64(best.flashSource.Source)),
	)
}

// isPhantomRoute checks if a route is producing phantom profits — same profit bucket across
// 20+ consecutive blocks. This catches routes where Go reserves diverge from on-chain state
// in a persistent way (e.g., stS/wS exchange rate, rebasing tokens).
// Threshold raised from 3→20 for Sonic (low volume = reserves don't change often).
func (s *SonicOnchainExecutor) isPhantomRoute(routeKey, profitBucket string, blockNum uint64) bool {
	s.phantomTrackerMu.Lock()
	defer s.phantomTrackerMu.Unlock()

	entry, exists := s.phantomTracker[routeKey]
	if !exists {
		s.phantomTracker[routeKey] = &phantomRouteEntry{
			ProfitBucket: profitBucket,
			FirstBlock:   blockNum,
			LastBlock:    blockNum,
			Count:        1,
		}
		return false
	}

	// If profit bucket changed or gap is >50 blocks (~25s on Sonic), reset.
	// Sonic scans can be 10-30 blocks apart during heavy load.
	if entry.ProfitBucket != profitBucket || blockNum > entry.LastBlock+50 {
		entry.ProfitBucket = profitBucket
		entry.FirstBlock = blockNum
		entry.LastBlock = blockNum
		entry.Count = 1
		return false
	}

	// Same profit, consecutive block
	if blockNum > entry.LastBlock {
		entry.LastBlock = blockNum
		entry.Count++
	}

	if entry.Count >= 20 {
		// Auto session-blacklist
		s.sessionBlacklistRoutesMu.Lock()
		if _, exists := s.sessionBlacklistRoutes[routeKey]; !exists {
			s.sessionBlacklistRoutes[routeKey] = fmt.Sprintf("phantom_$%s_x%d", profitBucket, entry.Count)
			logger.Warn("[SONIC] Phantom route detected and blacklisted",
				logger.String("route_key", routeKey),
				logger.String("profit", profitBucket),
				logger.Int("consecutive_blocks", entry.Count),
			)
		}
		s.sessionBlacklistRoutesMu.Unlock()
		return true
	}

	return false
}

// routeContainsLST checks if any pool in the route involves an LST/staked token.
func (s *SonicOnchainExecutor) routeContainsLST(opp *SonicOpportunity, poolsMap map[uint64]*OnchainPoolInfo) bool {
	for _, step := range opp.Steps {
		pool, ok := poolsMap[step.PoolIndex.Uint64()]
		if !ok {
			continue
		}
		if sonicStakedTokens[pool.Token0] || sonicStakedTokens[pool.Token1] {
			return true
		}
	}
	return false
}

// markRouteFailedWithBlacklist records a failed route and session-blacklists after 5+ sim_reverts.
func (s *SonicOnchainExecutor) markRouteFailedWithBlacklist(routeKey string, block uint64, reason string) {
	markRouteFailedEntry(s.failedRoutes, &s.failedRoutesMu, routeKey, block, reason)

	if reason == "sim_revert" {
		s.failedRoutesMu.RLock()
		entry := s.failedRoutes[routeKey]
		count := 0
		if entry != nil {
			count = entry.Count
		}
		s.failedRoutesMu.RUnlock()

		if count >= 5 {
			s.sessionBlacklistRoutesMu.Lock()
			if _, exists := s.sessionBlacklistRoutes[routeKey]; !exists {
				s.sessionBlacklistRoutes[routeKey] = fmt.Sprintf("sim_revert x%d", count)
				logger.Warn("[SONIC] Route session-blacklisted",
					logger.String("route_key", routeKey),
					logger.Int("fail_count", count),
				)
			}
			s.sessionBlacklistRoutesMu.Unlock()
		}
	}
}

// handleTaxTokenSuspect identifies which token in the route caused TransferFailed/OutOfGas
// and probes its transfer gas cost. If transfer costs >150K gas (normal ERC20 ~50K),
// the token is permanently blacklisted as a tax/hook token.
func (s *SonicOnchainExecutor) handleTaxTokenSuspect(
	ctx context.Context,
	opp *SonicOpportunity,
	poolsMap map[uint64]*OnchainPoolInfo,
	blockNum uint64,
	revertReason string,
) {
	// Collect non-safe tokens from this route
	suspects := make(map[common.Address]struct{})
	for _, step := range opp.Steps {
		pool, ok := poolsMap[step.PoolIndex.Uint64()]
		if !ok {
			continue
		}
		if !s.isSonicSafeToken(pool.Token0) {
			suspects[pool.Token0] = struct{}{}
		}
		if !s.isSonicSafeToken(pool.Token1) {
			suspects[pool.Token1] = struct{}{}
		}
	}

	for token := range suspects {
		// Check if already blacklisted
		s.permanentBlacklistMu.RLock()
		_, alreadyBL := s.permanentBlacklist[token]
		s.permanentBlacklistMu.RUnlock()
		if alreadyBL {
			continue
		}

		// Increment failure counter
		s.tokenFailuresMu.Lock()
		s.tokenFailures[token]++
		failCount := s.tokenFailures[token]
		s.tokenFailuresMu.Unlock()

		// After 3 failures with TransferFailed/OutOfGas, probe the token
		if failCount >= 3 {
			go s.probeSonicTokenAndBlacklist(token, revertReason)
		}
	}
}

// trackInsufProfitPerToken tracks per-token "insufficient profit" failures.
// Fee-on-transfer tokens (like CRONJe with 5% tax) are invisible to getAmountOut
// but reduce actual balance on every transfer. This causes ALL routes through
// the token to revert with "insufficient profit". After 8 failures across any
// routes, the token gets permanently blacklisted.
func (s *SonicOnchainExecutor) trackInsufProfitPerToken(
	opp *SonicOpportunity,
	poolsMap map[uint64]*OnchainPoolInfo,
) {
	for _, step := range opp.Steps {
		pool, ok := poolsMap[step.PoolIndex.Uint64()]
		if !ok {
			continue
		}
		for _, tok := range []common.Address{pool.Token0, pool.Token1} {
			if s.isSonicSafeToken(tok) {
				continue
			}
			s.permanentBlacklistMu.RLock()
			_, alreadyBL := s.permanentBlacklist[tok]
			s.permanentBlacklistMu.RUnlock()
			if alreadyBL {
				continue
			}

			s.insufProfitTokenCountMu.Lock()
			s.insufProfitTokenCount[tok]++
			cnt := s.insufProfitTokenCount[tok]
			s.insufProfitTokenCountMu.Unlock()

			if cnt == 8 {
				s.addToPermanentBlacklist(tok, "fee_on_transfer_auto_detected")
				logger.Warn("[SONIC] Token auto-blacklisted (repeated insufficient profit — likely fee-on-transfer)",
					logger.String("token", tok.Hex()),
					logger.Int("fail_count", cnt),
				)
			}
		}
	}
}

// isSonicSafeToken checks if token is in the safe list (wS, USDC, USDT, etc.)
func (s *SonicOnchainExecutor) isSonicSafeToken(token common.Address) bool {
	for _, safe := range sonicSafeTokens {
		if token == safe {
			return true
		}
	}
	return false
}

// probeSonicTokenAndBlacklist probes a suspect token's transfer gas cost.
// If the token has expensive hooks (>150K gas for a transfer) or fee-on-transfer,
// it gets permanently blacklisted and all its pools deactivated.
func (s *SonicOnchainExecutor) probeSonicTokenAndBlacklist(token common.Address, triggerReason string) {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()

	// Step 1: Estimate gas for a transfer of 1 wei from our contract to itself
	// Build: token.transfer(address(this), 1)
	transferSig := []byte{0xa9, 0x05, 0x9c, 0xbb} // transfer(address,uint256)
	callData := make([]byte, 4+32+32)
	copy(callData, transferSig)
	copy(callData[4+12:4+32], s.contractAddr.Bytes()) // to = contract
	callData[4+32+31] = 1                             // amount = 1

	wallet := s.evmClient.GetWallet()
	from := common.Address{}
	if wallet != nil {
		from = wallet.Address()
	}

	// Use estimateGas to see how expensive a single transfer is
	gasEstimate, err := s.evmClient.EstimateGas(ctx, ethereum.CallMsg{
		From: from,
		To:   &token,
		Data: callData,
		Gas:  2_000_000, // 2M cap for estimation
	})

	isTaxToken := false
	reason := triggerReason

	if err != nil {
		// If estimateGas reverts, it's likely a token that blocks transfers (honeypot)
		errStr := err.Error()
		if strings.Contains(errStr, "out of gas") || strings.Contains(errStr, "gas required exceeds") {
			isTaxToken = true
			reason = "transfer_exceeds_2M_gas"
		} else if strings.Contains(errStr, "execution reverted") {
			// Reverted transfer = possibly honeypot or requires approval
			// Mark as tax token after repeated failures
			isTaxToken = true
			reason = fmt.Sprintf("transfer_reverts: %s", parseSonicRevertReason(errStr))
		}
	} else if gasEstimate > 150_000 {
		// Normal ERC20 transfer ~21-50K gas. >150K = hooks/rebasing/tax
		isTaxToken = true
		reason = fmt.Sprintf("transfer_hook_%dK_gas", gasEstimate/1000)
	}

	if !isTaxToken {
		// Step 2: Check fee-on-transfer by simulating a transfer and checking balance diff
		// (Skip if estimateGas was reasonable — check only if we're still suspicious)
		return
	}

	// Permanently blacklist this token
	s.permanentBlacklistMu.Lock()
	if _, exists := s.permanentBlacklist[token]; !exists {
		s.permanentBlacklist[token] = permBlacklistEntry{
			Reason:  reason,
			AddedAt: time.Now(),
		}
		logger.Warn("[SONIC] Tax/hook token PERMANENTLY BLACKLISTED",
			logger.String("token", token.Hex()),
			logger.String("reason", reason),
		)
	}
	s.permanentBlacklistMu.Unlock()

	// Also add to session scan blacklist (immediate effect, 100K blocks = ~14 hours)
	s.scanBlacklistMu.Lock()
	s.scanBlacklist[token] = s.lastBlock.Load() + 100_000
	s.scanBlacklistMu.Unlock()

	// Save updated blacklist to disk
	go s.savePersistentBlacklist()

	// Deactivate all pools containing this token
	s.poolsMu.Lock()
	deactivated := 0
	for i := range s.pools {
		if s.pools[i].Token0 == token || s.pools[i].Token1 == token {
			s.pools[i].Active = false
			deactivated++
		}
	}
	s.poolsMu.Unlock()
	if deactivated > 0 {
		logger.Warn("[SONIC] Deactivated pools with tax token",
			logger.String("token", token.Hex()),
			logger.Int("count", deactivated),
			logger.String("reason", reason),
		)
	}
}

//  CALL EXECUTE SIMULATION — eth_call executeWithoutCheck (FREE)

func (s *SonicOnchainExecutor) callExecuteSimulation(
	ctx context.Context,
	params ArbParamsInput,
	atBlock ...*big.Int,
) (*big.Int, error) {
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
		FlashPool   common.Address `abi:"flashPool"`
		FlashFeeBps *big.Int       `abi:"flashFeeBps"`
	}

	abiSteps := make([]abiSwapStep, len(params.Steps))
	for i, step := range params.Steps {
		abiSteps[i] = abiSwapStep{
			PoolIndex:    step.PoolIndex,
			ZeroForOne:   step.ZeroForOne,
			AmountOutMin: step.AmountOutMin,
		}
	}

	flashPool := common.Address{}
	if params.FlashPool != nil {
		flashPool = *params.FlashPool
	}
	flashFeeBps := big.NewInt(0)
	if params.FlashFeeBps != nil {
		flashFeeBps = params.FlashFeeBps
	}

	abiP := abiArbParams{
		FlashToken:  params.FlashToken,
		FlashAmount: params.FlashAmount,
		Steps:       abiSteps,
		MinProfit:   params.MinProfit,
		Deadline:    params.Deadline,
		FlashSource: params.FlashSource,
		FlashPool:   flashPool,
		FlashFeeBps: flashFeeBps,
	}

	callData, err := s.contractABI.Pack("executeWithoutCheck", abiP)
	if err != nil {
		return nil, fmt.Errorf("pack executeWithoutCheck: %w", err)
	}

	simGas := sonicGasLimitForHops(len(params.Steps))
	wallet := s.evmClient.GetWallet()
	from := common.Address{}
	if wallet != nil {
		from = wallet.Address()
	}

	msg := ethereum.CallMsg{
		From: from,
		To:   &s.contractAddr,
		Data: callData,
		Gas:  simGas,
	}

	var result []byte
	if len(atBlock) > 0 && atBlock[0] != nil {
		result, err = s.evmClient.CallContractAtBlock(ctx, msg, atBlock[0])
	} else {
		// Use pending block state to see mempool TXs (same as BSC speed audit step 2)
		result, err = s.evmClient.CallContractPending(ctx, msg)
	}
	if err != nil {
		// Enrich error with revert data (go-ethereum returns it via rpc.DataError interface).
		// Without this, parseSonicRevertReason sees only "execution reverted" and returns "unknown",
		// causing normal reverts (TransferFailed = unprofitable) to be treated as suspicious.
		if de, ok := err.(rpc.DataError); ok {
			if errData := de.ErrorData(); errData != nil {
				return nil, fmt.Errorf("%w, data: %v", err, errData)
			}
		}
		return nil, err
	}

	if len(result) >= 32 {
		return new(big.Int).SetBytes(result[:32]), nil
	}
	return big.NewInt(0), nil
}

//  SEND TX FIRE-AND-FORGET — build EIP-1559 TX, send, track receipt async

func (s *SonicOnchainExecutor) sendTxFireAndForget(
	ctx context.Context,
	params ArbParamsInput,
	blockNum uint64,
	opp *SonicOpportunity,
	flashSource uint8,
	graph *SonicGraph,
) (common.Hash, error) {
	wallet := s.evmClient.GetWallet()
	if wallet == nil {
		return common.Hash{}, fmt.Errorf("sonic wallet not available")
	}

	// 1. Local nonce
	nonce, err := s.getLocalNonce(ctx)
	if err != nil {
		return common.Hash{}, fmt.Errorf("get nonce: %w", err)
	}

	// 2. Fetch gas params from template cache
	prep := s.prefetchExecutionData(ctx)
	if prep.err != nil {
		return common.Hash{}, fmt.Errorf("prefetch: %w", prep.err)
	}

	baseFee := prep.baseFee
	gasTipCap := prep.gasTipCap

	if baseFee == nil {
		baseFee = big.NewInt(1_000_000_000) // 1 gwei fallback (Sonic typical gas price)
	}
	if gasTipCap == nil {
		gasTipCap = big.NewInt(1_000_000_000) // 1 gwei fallback
	}

	// Enforce min 1 gwei tip
	minTip := big.NewInt(1_000_000_000)
	if gasTipCap.Cmp(minTip) < 0 {
		gasTipCap = new(big.Int).Set(minTip)
	}

	// 3. Pack calldata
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
		FlashPool   common.Address `abi:"flashPool"`
		FlashFeeBps *big.Int       `abi:"flashFeeBps"`
	}

	abiSteps := make([]abiSwapStep, len(params.Steps))
	for i, step := range params.Steps {
		abiSteps[i] = abiSwapStep{
			PoolIndex:    step.PoolIndex,
			ZeroForOne:   step.ZeroForOne,
			AmountOutMin: step.AmountOutMin,
		}
	}

	flashPool := common.Address{}
	if params.FlashPool != nil {
		flashPool = *params.FlashPool
	}
	flashFeeBps := big.NewInt(0)
	if params.FlashFeeBps != nil {
		flashFeeBps = params.FlashFeeBps
	}

	callData, err := s.contractABI.Pack("executeWithoutCheck", abiArbParams{
		FlashToken:  params.FlashToken,
		FlashAmount: params.FlashAmount,
		Steps:       abiSteps,
		MinProfit:   params.MinProfit,
		Deadline:    params.Deadline,
		FlashSource: params.FlashSource,
		FlashPool:   flashPool,
		FlashFeeBps: flashFeeBps,
	})
	if err != nil {
		return common.Hash{}, fmt.Errorf("pack calldata: %w", err)
	}

	gasLimit := sonicGasLimitForHops(len(params.Steps))

	// eth_call preflight removed: callExecuteSimulation already validated the route.
	// Duplicate eth_call saved ~200ms.

	// 4. Gas price sanity check
	gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	gasFeeCap.Add(gasFeeCap, gasTipCap)
	if gasFeeCap.Cmp(s.maxGasPrice) > 0 {
		gasFeeCap = new(big.Int).Set(s.maxGasPrice)
	}

	// 5. Balance check (cached — refreshed after TX confirm or on cache miss)
	s.walletBalanceCacheMu.RLock()
	balance := s.walletBalanceCache
	s.walletBalanceCacheMu.RUnlock()
	if balance == nil {
		// Cache miss — fetch once and cache
		balCtx, balCancel := context.WithTimeout(ctx, 1*time.Second)
		freshBal, balErr := s.evmClient.GetBalance(balCtx, wallet.Address())
		balCancel()
		if balErr == nil && freshBal != nil {
			balance = freshBal
			s.walletBalanceCacheMu.Lock()
			s.walletBalanceCache = new(big.Int).Set(freshBal)
			s.walletBalanceCacheMu.Unlock()
		}
	}
	if balance != nil {
		gasCost := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), gasFeeCap)
		if balance.Cmp(gasCost) < 0 {
			return common.Hash{}, fmt.Errorf("insufficient balance: have %s, need %s", balance.String(), gasCost.String())
		}
	}

	// 6. Build and sign EIP-1559 TX
	chainID := s.evmClient.GetChainID()
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        &s.contractAddr,
		Value:     big.NewInt(0),
		Data:      callData,
	})

	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		return common.Hash{}, fmt.Errorf("sign tx: %w", err)
	}

	// 7. SEND
	sendCtx, sendCancel := context.WithTimeout(ctx, 3*time.Second)
	txHash, sendErr := s.evmClient.SendTransaction(sendCtx, signedTx)
	sendCancel()
	if sendErr != nil {
		errMsg := sendErr.Error()
		if strings.Contains(errMsg, "nonce") || strings.Contains(errMsg, "replacement") {
			go s.resyncLocalNonce(s.ctx)
		} else {
			// Only track gas failures for execution-related errors (revert, out of gas),
			// NOT for nonce/replacement errors which are infrastructure issues unrelated to tokens
			s.trackGasFailure(opp, errMsg)
		}
		return common.Hash{}, fmt.Errorf("send tx: %w", sendErr)
	}

	// 8. Increment local nonce
	s.incrementLocalNonce()

	// 9. Mark pending TX
	s.pendingTxMu.Lock()
	s.pendingTxActive = true
	s.pendingTxHash = txHash
	s.pendingTxNonce = nonce
	s.pendingTxBlock = blockNum
	s.pendingTxSentAt = time.Now()
	s.pendingTxRoute = opp.Route
	s.pendingTxProfitUSD = opp.ProfitUSD.StringFixed(4)
	s.pendingTxMu.Unlock()

	// 10. Background receipt tracker
	go s.trackPendingTxReceipt(txHash, nonce, blockNum, opp, flashSource, graph)

	return txHash, nil
}

//  RECEIPT TRACKER — background goroutine for fire-and-forget TX

func (s *SonicOnchainExecutor) trackPendingTxReceipt(
	txHash common.Hash, nonce uint64, sentBlock uint64,
	opp *SonicOpportunity, flashSource uint8, graph *SonicGraph,
) {
	const pollInterval = 500 * time.Millisecond
	const maxWait = 30 * time.Second

	ctx, cancel := context.WithTimeout(s.ctx, maxWait)
	defer cancel()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	consecutiveErrors := 0

	for {
		select {
		case <-ctx.Done():
			// Timeout — invalidate balance cache (TX may have been mined)
			s.pendingTxMu.Lock()
			if s.pendingTxHash == txHash {
				s.pendingTxActive = false
			}
			s.pendingTxMu.Unlock()
			s.walletBalanceCacheMu.Lock()
			s.walletBalanceCache = nil
			s.walletBalanceCacheMu.Unlock()
			go s.resyncLocalNonce(s.ctx)
			logger.Warn("[SONIC] TX receipt timeout",
				logger.String("tx_hash", txHash.Hex()),
			)
			return

		case <-ticker.C:
			receiptCtx, receiptCancel := context.WithTimeout(s.ctx, 2*time.Second)
			receipt, rErr := s.evmClient.GetTransactionReceipt(receiptCtx, txHash.Hex())
			receiptCancel()

			if rErr != nil {
				if strings.Contains(rErr.Error(), "not found") {
					continue // still pending
				}
				consecutiveErrors++
				if consecutiveErrors >= 5 {
					s.pendingTxMu.Lock()
					if s.pendingTxHash == txHash {
						s.pendingTxActive = false
					}
					s.pendingTxMu.Unlock()
					return
				}
				continue
			}
			if receipt == nil {
				continue
			}

			// Confirmed!
			s.pendingTxMu.Lock()
			if s.pendingTxHash == txHash {
				s.pendingTxActive = false
			}
			s.pendingTxMu.Unlock()

			// Invalidate wallet balance cache — gas was spent (and possibly profit received)
			s.walletBalanceCacheMu.Lock()
			s.walletBalanceCache = nil
			s.walletBalanceCacheMu.Unlock()

			if receipt.Status == 0 {
				// REVERTED — do NOT deactivate pools; on-chain reverts can happen due to
				// timing (price moved between sim and execution). Only log and record.
				s.cbRecordFail()
				s.totalReverts.Add(1)
				rk := routeSignature(opp.Steps)
				markRouteFailedEntry(s.failedRoutes, &s.failedRoutesMu, rk, sentBlock, "tx_fail")

				gasUsed := receipt.GasUsed
				gasCostWei := new(big.Int).Mul(new(big.Int).SetUint64(gasUsed), receipt.EffectiveGasPrice)
				gasCostETH := decimal.NewFromBigInt(gasCostWei, -18)

				logger.Error("[SONIC] TX REVERTED on-chain",
					logger.String("tx_hash", txHash.Hex()),
					logger.Uint64("block", receipt.BlockNumber.Uint64()),
					logger.String("route", opp.Route),
					logger.String("gas_cost_S", gasCostETH.StringFixed(6)),
					logger.Uint64("gas_used", gasUsed),
				)

				s.monitorEvents.Add(MonitorEvent{
					Time:      time.Now().UTC().Format(time.RFC3339Nano),
					Type:      "tx_reverted",
					Chain:     "sonic",
					Route:     opp.Route,
					ProfitUSD: "-" + gasCostETH.StringFixed(4),
					BlockNum:  receipt.BlockNumber.Uint64(),
				})
				emitEval(s.onchainEvalCh, OnchainEvalEvent{
					Time: time.Now().UTC().Format(time.RFC3339Nano), Chain: "sonic",
					Route: opp.Route, Status: "sim_fail", BlockNum: receipt.BlockNumber.Uint64(),
					Reason:         "exec_revert",
					GasCostUSD:     gasCostETH.StringFixed(4),
					GraphProfitUSD: opp.ProfitUSD.StringFixed(2),
					Pipeline:       "block_scan",
				})
				return
			}

			// SUCCESS
			s.cbRecordSuccess()

			// Parse profit from TradeExecuted event
			profit := big.NewInt(0)
			for _, log := range receipt.Logs {
				if len(log.Topics) > 0 && log.Topics[0].Hex() == s.contractABI.Events["TradeExecuted"].ID.Hex() {
					if len(log.Data) >= 64 {
						profit = new(big.Int).SetBytes(log.Data[32:64])
					}
				}
			}

			s.totalProfitMu.Lock()
			s.totalProfit.Add(s.totalProfit, profit)
			s.totalProfitMu.Unlock()

			// Notify brain
			s.notifyBrainOfTrade(opp, txHash, profit, receipt.BlockNumber.Uint64())
			s.publishExecutionResult(opp, txHash, profit, receipt.BlockNumber.Uint64(), flashSource)

			flashDec := int32(18)
			if graph != nil {
				graph.mu.RLock()
				if d, ok := graph.tokenDecimals[opp.FlashToken]; ok {
					flashDec = int32(d)
				}
				graph.mu.RUnlock()
			}
			profitTokens := decimal.NewFromBigInt(profit, -flashDec)

			// Convert profit from token units to USD
			tokenPrice := decimal.Zero
			if graph != nil {
				graph.priceCacheMu.RLock()
				if p, ok := graph.priceCache[opp.FlashToken]; ok && p.IsPositive() {
					tokenPrice = p
				}
				graph.priceCacheMu.RUnlock()
			}
			// Fallback: derive token price for common tokens
			if tokenPrice.IsZero() {
				switch opp.FlashToken {
				case sonicWS, sonicStS, sonicWOS:
					if sm := s.executor.state; sm != nil {
						if sp, ok := sm.GetNativeTokenPrice("sonic"); ok && sp.IsPositive() {
							tokenPrice = sp
						}
					}
				case sonicWETH, sonicScETH:
					sonicP := decimal.RequireFromString("0.50")
					if sm := s.executor.state; sm != nil {
						if sp, ok := sm.GetNativeTokenPrice("sonic"); ok && sp.IsPositive() {
							sonicP = sp
						}
					}
					if graph != nil {
						if p := graph.getTokenPriceUSD(sonicWETH, sonicP); p.IsPositive() {
							tokenPrice = p
						}
					}
					if tokenPrice.IsZero() {
						tokenPrice = decimal.RequireFromString("2500") // fallback
					}
				case sonicWBTC, sonicSolvBTC, sonicLBTC:
					sonicP := decimal.RequireFromString("0.50")
					if sm := s.executor.state; sm != nil {
						if sp, ok := sm.GetNativeTokenPrice("sonic"); ok && sp.IsPositive() {
							sonicP = sp
						}
					}
					if graph != nil {
						if p := graph.getTokenPriceUSD(sonicWBTC, sonicP); p.IsPositive() {
							tokenPrice = p
						}
					}
					if tokenPrice.IsZero() {
						tokenPrice = decimal.RequireFromString("90000") // BTC fallback
					}
				}
			}
			// For stablecoins (USDC, USDT, etc.): if no price found, assume $1.0
			if tokenPrice.IsZero() {
				tokenPrice = decimal.NewFromInt(1)
			}
			profitUSD := profitTokens.Mul(tokenPrice)

			logger.Info("[SONIC] TX CONFIRMED",
				logger.String("tx_hash", txHash.Hex()),
				logger.Uint64("block", receipt.BlockNumber.Uint64()),
				logger.String("route", opp.Route),
				logger.String("profit_tokens", profitTokens.StringFixed(8)),
				logger.String("profit_usd", profitUSD.StringFixed(6)),
				logger.String("token_price", tokenPrice.StringFixed(4)),
				logger.Uint64("gas_used", receipt.GasUsed),
			)

			s.monitorEvents.Add(MonitorEvent{
				Time:      time.Now().UTC().Format(time.RFC3339Nano),
				Type:      "tx_confirmed",
				Chain:     "sonic",
				Route:     opp.Route,
				ProfitUSD: profitUSD.StringFixed(4),
				BlockNum:  receipt.BlockNumber.Uint64(),
			})
			// Note: tx_confirmed is a receipt event, not an eval event — no emitEval needed
			return
		}
	}
}

//  DIRECT GET RESERVES — per-pool eth_call for fresh data

func (s *SonicOnchainExecutor) directGetReserves(
	ctx context.Context, pool *OnchainPoolInfo,
) (*OnchainReserveData, error) {
	res := &OnchainReserveData{
		PoolIndex: pool.Index,
		Success:   true,
	}

	switch pool.PoolType {
	case 0, 2: // V2 / Solidly
		// getReserves() selector: 0x0902f1ac
		getReservesCall := []byte{0x09, 0x02, 0xf1, 0xac}
		poolAddr := pool.Pool
		result, err := s.evmClient.CallContractPending(ctx, ethereum.CallMsg{
			To:   &poolAddr,
			Data: getReservesCall,
		})
		if err != nil {
			return nil, err
		}
		if len(result) < 64 {
			return nil, fmt.Errorf("getReserves short response: %d bytes", len(result))
		}
		res.Reserve0 = new(big.Int).SetBytes(result[0:32])
		res.Reserve1 = new(big.Int).SetBytes(result[32:64])

		// For Solidly: check stable() flag
		if pool.PoolType == 2 {
			stableCall := []byte{0x22, 0xbe, 0x3d, 0xe1} // stable()
			poolAddr2 := pool.Pool
			stableResult, stableErr := s.evmClient.CallContractPending(ctx, ethereum.CallMsg{
				To:   &poolAddr2,
				Data: stableCall,
			})
			if stableErr == nil && len(stableResult) >= 32 {
				res.IsStable = new(big.Int).SetBytes(stableResult[:32]).Sign() != 0
			}
		}

	case 1: // V3
		// slot0() selector: 0x3850c7bd
		slot0Call := []byte{0x38, 0x50, 0xc7, 0xbd}
		poolAddr := pool.Pool
		slot0Result, err := s.evmClient.CallContractPending(ctx, ethereum.CallMsg{
			To:   &poolAddr,
			Data: slot0Call,
		})
		if err != nil {
			return nil, err
		}
		if len(slot0Result) < 64 {
			return nil, fmt.Errorf("slot0 short response: %d bytes", len(slot0Result))
		}

		sqrtPriceX96 := new(big.Int).SetBytes(slot0Result[0:32])
		tickRaw := new(big.Int).SetBytes(slot0Result[32:64])
		// Sign-extend tick
		tick := int32(tickRaw.Int64())
		if tickRaw.BitLen() > 0 && slot0Result[32]&0x80 != 0 {
			tick = int32(new(big.Int).Sub(tickRaw, new(big.Int).Lsh(big.NewInt(1), 256)).Int64())
		}

		// liquidity() selector: 0x1a686502
		liqCall := []byte{0x1a, 0x68, 0x65, 0x02}
		liqResult, liqErr := s.evmClient.CallContractPending(ctx, ethereum.CallMsg{
			To:   &poolAddr,
			Data: liqCall,
		})
		if liqErr != nil {
			return nil, liqErr
		}
		if len(liqResult) < 32 {
			return nil, fmt.Errorf("liquidity short response")
		}

		liquidity := new(big.Int).SetBytes(liqResult[:32])
		vr0, vr1 := v3VirtualReservesOnchain(sqrtPriceX96, liquidity)

		res.SqrtPriceX96 = sqrtPriceX96
		res.Tick = tick
		res.Liquidity = liquidity
		res.Reserve0 = vr0
		res.Reserve1 = vr1

		// Read actual token balances to cap V3 simulated output
		res.ActualBalance0, res.ActualBalance1 = s.readPoolTokenBalances(ctx, pool)

	case 3: // Algebra
		// globalState() selector: 0xe76c01e4
		gsSel := []byte{0xe7, 0x6c, 0x01, 0xe4}
		poolAddr := pool.Pool
		gsResult, err := s.evmClient.CallContractPending(ctx, ethereum.CallMsg{
			To: &poolAddr, Data: gsSel, Gas: 100_000,
		})
		if err != nil {
			return nil, fmt.Errorf("algebra globalState failed for %s: %w", pool.Pool.Hex(), err)
		}
		if len(gsResult) < 96 {
			return nil, fmt.Errorf("algebra globalState short response for %s: %d bytes", pool.Pool.Hex(), len(gsResult))
		}
		sqrtPrice := new(big.Int).SetBytes(gsResult[0:32])
		tickBig := new(big.Int).SetBytes(gsResult[32:64])
		if len(gsResult) >= 33 && gsResult[32]&0x80 != 0 {
			max256 := new(big.Int).Lsh(big.NewInt(1), 256)
			tickBig.Sub(tickBig, max256)
		}
		feeBig := new(big.Int).SetBytes(gsResult[64:96])

		// liquidity() selector: 0x1a686502
		liqSel := []byte{0x1a, 0x68, 0x65, 0x02}
		liqResult, err := s.evmClient.CallContractPending(ctx, ethereum.CallMsg{
			To: &poolAddr, Data: liqSel, Gas: 100_000,
		})
		if err != nil {
			return nil, fmt.Errorf("algebra liquidity failed for %s: %w", pool.Pool.Hex(), err)
		}
		if len(liqResult) < 32 {
			return nil, fmt.Errorf("algebra liquidity short response for %s", pool.Pool.Hex())
		}
		liq := new(big.Int).SetBytes(liqResult[0:32])

		vr0, vr1 := v3VirtualReservesOnchain(sqrtPrice, liq)
		res.SqrtPriceX96 = sqrtPrice
		res.Tick = int32(tickBig.Int64())
		res.Liquidity = liq
		res.Reserve0 = vr0
		res.Reserve1 = vr1
		res.DynamicFee = uint16(feeBig.Uint64())

		// Read actual token balances to cap Algebra simulated output
		res.ActualBalance0, res.ActualBalance1 = s.readPoolTokenBalances(ctx, pool)

	default:
		return nil, fmt.Errorf("unsupported pool type %d", pool.PoolType)
	}

	return res, nil
}

// readPoolTokenBalances reads balanceOf(pool) for both tokens of a CL pool.
// Used to cap V3/Algebra swap simulation output by actual available tokens.
func (s *SonicOnchainExecutor) readPoolTokenBalances(ctx context.Context, pool *OnchainPoolInfo) (bal0, bal1 *big.Int) {
	// balanceOf(address) selector: 0x70a08231
	balData := make([]byte, 36)
	copy(balData[0:4], []byte{0x70, 0xa0, 0x82, 0x31})
	copy(balData[4+12:36], pool.Pool.Bytes())

	token0Addr := pool.Token0
	r0, err0 := s.evmClient.CallContractPending(ctx, ethereum.CallMsg{
		To: &token0Addr, Data: balData,
	})
	if err0 == nil && len(r0) >= 32 {
		bal0 = new(big.Int).SetBytes(r0[0:32])
	}

	token1Addr := pool.Token1
	r1, err1 := s.evmClient.CallContractPending(ctx, ethereum.CallMsg{
		To: &token1Addr, Data: balData,
	})
	if err1 == nil && len(r1) >= 32 {
		bal1 = new(big.Int).SetBytes(r1[0:32])
	}

	return bal0, bal1
}

//  WARMUP PERSISTENT RESERVES — scan all pools via contract on startup

func (s *SonicOnchainExecutor) warmupPersistentReserves(ctx context.Context) error {
	s.poolsMu.RLock()
	poolCount := len(s.pools)
	s.poolsMu.RUnlock()

	if poolCount == 0 {
		return nil
	}

	// Use Multicall3 direct RPC scan (fast, reliable, no contract dependency).
	// scanAll=true to load ALL pools on startup.
	reserves, err := s.scanReservesDirectRPC(true)
	if err != nil {
		// Fallback: try contract-based scan if Multicall3 fails
		logger.Warn("[SONIC] Multicall3 warmup failed, trying contract scan", logger.Err(err))
		return s.warmupViaContract(ctx)
	}

	totalScanned := 0
	s.persistentReservesMu.Lock()
	for _, r := range reserves {
		if r.Success {
			s.persistentReserves[r.PoolIndex] = r
			totalScanned++
		}
	}
	s.persistentReservesMu.Unlock()

	logger.Info("[SONIC] Warmup complete (Multicall3)",
		logger.Int("total_pools", poolCount),
		logger.Int("reserves_loaded", totalScanned),
	)
	return nil
}

// warmupViaContract is a fallback for warmupPersistentReserves when Multicall3 fails.
// Uses the on-chain contract's scanReserves() function.
func (s *SonicOnchainExecutor) warmupViaContract(ctx context.Context) error {
	s.poolsMu.RLock()
	poolCount := len(s.pools)
	s.poolsMu.RUnlock()

	warmupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	batchSize := s.scanPoolsMax
	if batchSize > poolCount {
		batchSize = poolCount
	}

	totalScanned := 0
	for offset := 0; offset < poolCount; offset += batchSize {
		end := offset + batchSize
		if end > poolCount {
			end = poolCount
		}

		// Build index array for scanReserves(uint256[])
		indices := make([]*big.Int, end-offset)
		for j := offset; j < end; j++ {
			indices[j-offset] = big.NewInt(int64(j))
		}
		callData, err := s.contractABI.Pack("scanReserves", indices)
		if err != nil {
			logger.Warn("[SONIC] Warmup contract batch pack failed",
				logger.Int("offset", offset),
				logger.Err(err),
			)
			continue
		}

		batchCtx, batchCancel := context.WithTimeout(warmupCtx, 10*time.Second)
		result, err := s.evmClient.CallContract(batchCtx, ethereum.CallMsg{
			To:   &s.contractAddr,
			Data: callData,
			Gas:  50_000_000,
		})
		batchCancel()

		if err != nil {
			logger.Warn("[SONIC] Warmup contract batch failed",
				logger.Int("offset", offset),
				logger.Int("count", end-offset),
				logger.Err(err),
			)
			continue
		}

		reserves, decErr := s.decodeReserveDataArray(result)
		if decErr != nil {
			continue
		}

		s.persistentReservesMu.Lock()
		for _, r := range reserves {
			if r.Success {
				s.persistentReserves[r.PoolIndex] = r
				totalScanned++
			}
		}
		s.persistentReservesMu.Unlock()
	}

	logger.Info("[SONIC] Warmup complete (contract fallback)",
		logger.Int("total_pools", poolCount),
		logger.Int("reserves_loaded", totalScanned),
	)
	return nil
}

// decodeReserveDataArray decodes the ABI-encoded return from scanReserves().
func (s *SonicOnchainExecutor) decodeReserveDataArray(data []byte) ([]OnchainReserveData, error) {
	if len(data) < 64 {
		return nil, fmt.Errorf("data too short: %d bytes", len(data))
	}

	type reserveTuple struct {
		PoolIndex    *big.Int `abi:"poolIndex"`
		Success      bool     `abi:"success"`
		Reserve0     *big.Int `abi:"reserve0"`
		Reserve1     *big.Int `abi:"reserve1"`
		SqrtPriceX96 *big.Int `abi:"sqrtPriceX96"`
		Tick         *big.Int `abi:"tick"`
		Liq          *big.Int `abi:"liq"`
		DynamicFee   uint16   `abi:"dynamicFee"`
		ReserveX     *big.Int `abi:"reserveX"`
		ReserveY     *big.Int `abi:"reserveY"`
		ActiveId     *big.Int `abi:"activeId"`
		BinStep      uint16   `abi:"binStep"`
	}

	// Decode using contractABI which has the correct ReserveData struct definition
	decoded, err := s.contractABI.Unpack("scanReserves", data)
	if err != nil {
		return nil, fmt.Errorf("unpack scanReserves: %w", err)
	}

	if len(decoded) == 0 {
		return nil, nil
	}

	// The first return value is the array of reserve structs
	// Convert via JSON roundtrip for safety
	jsonBytes, err := json.Marshal(decoded[0])
	if err != nil {
		return nil, fmt.Errorf("marshal decoded: %w", err)
	}

	var tuples []reserveTuple
	if err := json.Unmarshal(jsonBytes, &tuples); err != nil {
		return nil, fmt.Errorf("unmarshal tuples: %w", err)
	}

	var results []OnchainReserveData
	for _, t := range tuples {
		r := OnchainReserveData{
			PoolIndex:    t.PoolIndex.Uint64(),
			Success:      t.Success,
			Reserve0:     t.Reserve0,
			Reserve1:     t.Reserve1,
			SqrtPriceX96: t.SqrtPriceX96,
			Liquidity:    t.Liq,
			DynamicFee:   t.DynamicFee,
			ReserveX:     t.ReserveX,
			ReserveY:     t.ReserveY,
			BinStep:      t.BinStep,
		}
		if t.Tick != nil {
			r.Tick = int32(t.Tick.Int64())
		}
		if t.ActiveId != nil {
			r.ActiveId = t.ActiveId
		}
		results = append(results, r)
	}

	return results, nil
}

// scanReservesViaContract calls the on-chain contract's scanReserves(uint256[])
// view function via a single eth_call. Returns fresh reserves for the given pool
// indices. This is cheaper than Multicall3 (1 RPC vs N/500 RPCs) and reads
// reserves atomically at the same block state the contract would see during execution.
//
// Some pool indices cause the contract to revert (e.g. Algebra pools with
// mismatched globalState() return signature → Solidity ABI decode panic inside
// try block). These are detected once in a background probe and cached.
func (s *SonicOnchainExecutor) scanReservesViaContract(indices []uint64) ([]OnchainReserveData, error) {
	if len(indices) == 0 {
		return nil, nil
	}

	// Filter out known bad indices
	s.badScanIndicesMu.RLock()
	filtered := make([]uint64, 0, len(indices))
	for _, idx := range indices {
		if !s.badScanIndices[idx] {
			filtered = append(filtered, idx)
		}
	}
	s.badScanIndicesMu.RUnlock()

	if len(filtered) == 0 {
		return nil, nil
	}

	const batchSize = 300

	// Split into chunks
	var chunks [][]uint64
	for start := 0; start < len(filtered); start += batchSize {
		end := start + batchSize
		if end > len(filtered) {
			end = len(filtered)
		}
		chunks = append(chunks, filtered[start:end])
	}

	// Run all batches in PARALLEL for maximum speed on IPC
	type batchResult struct {
		idx      int
		reserves []OnchainReserveData
		err      error
	}
	results := make([]batchResult, len(chunks))
	var wg sync.WaitGroup
	for i, chunk := range chunks {
		wg.Add(1)
		go func(idx int, c []uint64) {
			defer wg.Done()
			res, err := s.callScanReservesBatch(c)
			results[idx] = batchResult{idx: idx, reserves: res, err: err}
		}(i, chunk)
	}
	wg.Wait()

	// Collect results in order
	var allReserves []OnchainReserveData
	for _, r := range results {
		if r.err != nil {
			if s.badScanProbeRunning.CompareAndSwap(0, 1) {
				allIndices := make([]uint64, len(filtered))
				copy(allIndices, filtered)
				go s.probeBadScanIndices(allIndices)
			}
			return nil, fmt.Errorf("scanReserves batch %d: %w", r.idx, r.err)
		}
		allReserves = append(allReserves, r.reserves...)
	}

	return allReserves, nil
}

// reservesChanged returns true if reserves differ significantly (>0.1%) between prev and fresh.
func reservesChanged(prev, fresh *OnchainReserveData) bool {
	if prev == nil || fresh == nil {
		return true
	}
	// V3/Algebra: compare sqrtPriceX96
	if fresh.SqrtPriceX96 != nil && prev.SqrtPriceX96 != nil {
		return fresh.SqrtPriceX96.Cmp(prev.SqrtPriceX96) != 0
	}
	// V2/Solidly: compare reserves
	if prev.Reserve0 == nil || prev.Reserve1 == nil || fresh.Reserve0 == nil || fresh.Reserve1 == nil {
		return true
	}
	return prev.Reserve0.Cmp(fresh.Reserve0) != 0 || prev.Reserve1.Cmp(fresh.Reserve1) != 0
}

// callScanReservesBatch calls scanReserves for a single batch of indices.
func (s *SonicOnchainExecutor) callScanReservesBatch(chunk []uint64) ([]OnchainReserveData, error) {
	bigIndices := make([]*big.Int, len(chunk))
	for i, idx := range chunk {
		bigIndices[i] = new(big.Int).SetUint64(idx)
	}

	data, err := s.contractABI.Pack("scanReserves", bigIndices)
	if err != nil {
		return nil, fmt.Errorf("pack: %w", err)
	}

	callCtx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	result, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &s.contractAddr,
		Data: data,
		Gas:  50_000_000,
	})
	cancel()

	if err != nil {
		return nil, err
	}

	return s.decodeReserveDataArray(result)
}

// probeBadScanIndices runs in the background to find NEW indices that cause
// scanReserves to revert (beyond the hardcoded known-bad set).
// Uses binary search with rate limiting to avoid overwhelming the RPC.
func (s *SonicOnchainExecutor) probeBadScanIndices(indices []uint64) {
	defer s.badScanProbeRunning.Store(0)

	// First, filter out already known bad
	s.badScanIndicesMu.RLock()
	unknown := make([]uint64, 0, len(indices))
	for _, idx := range indices {
		if !s.badScanIndices[idx] {
			unknown = append(unknown, idx)
		}
	}
	s.badScanIndicesMu.RUnlock()

	if len(unknown) == 0 {
		s.badScanProbed.Store(1)
		return
	}

	logger.Info("[SONIC] Probing for new bad scanReserves indices",
		logger.Int("unknown_indices", len(unknown)),
	)

	// Sort indices so batches are contiguous (better for contract access patterns)
	sort.Slice(unknown, func(i, j int) bool { return unknown[i] < unknown[j] })

	const probeBatchSize = 50
	var badBatches [][]uint64

	for start := 0; start < len(unknown); start += probeBatchSize {
		end := start + probeBatchSize
		if end > len(unknown) {
			end = len(unknown)
		}
		chunk := unknown[start:end]
		_, err := s.callScanReservesBatch(chunk)
		if err != nil {
			badBatches = append(badBatches, chunk)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if len(badBatches) == 0 {
		logger.Info("[SONIC] No new bad scanReserves indices found")
		s.badScanProbed.Store(1)
		return
	}

	// Binary search within bad batches
	var allBad []uint64
	for _, batch := range badBatches {
		bad := s.findBadScanIndicesSlow(batch)
		allBad = append(allBad, bad...)
	}

	if len(allBad) > 0 {
		s.badScanIndicesMu.Lock()
		for _, b := range allBad {
			s.badScanIndices[b] = true
		}
		s.badScanIndicesMu.Unlock()

		logger.Warn("[SONIC] New bad scanReserves indices found and cached",
			logger.Int("new_bad_count", len(allBad)),
			logger.String("new_bad", fmt.Sprintf("%v", allBad)),
		)
	}

	s.badScanProbed.Store(1)
}

// findBadScanIndicesSlow uses binary search with rate limiting to find bad indices.
func (s *SonicOnchainExecutor) findBadScanIndicesSlow(indices []uint64) []uint64 {
	if len(indices) == 0 {
		return nil
	}
	if len(indices) == 1 {
		time.Sleep(10 * time.Millisecond)
		_, err := s.callScanReservesBatch(indices)
		if err != nil {
			return indices
		}
		return nil
	}

	time.Sleep(10 * time.Millisecond)
	_, err := s.callScanReservesBatch(indices)
	if err == nil {
		return nil
	}

	mid := len(indices) / 2
	var bad []uint64
	bad = append(bad, s.findBadScanIndicesSlow(indices[:mid])...)
	bad = append(bad, s.findBadScanIndicesSlow(indices[mid:])...)
	return bad
}

// scanReservesDirectRPC reads reserves for Sonic pools via Multicall3.
// If scanAll=false, only route-participating pools are scanned (fast path).
// If scanAll=true, ALL pools are scanned (periodic full refresh).
// Supports V2/Solidly (getReserves), V3 (slot0+liquidity), Algebra (globalState+liquidity).
func (s *SonicOnchainExecutor) scanReservesDirectRPC(scanAll bool) ([]OnchainReserveData, error) {
	s.poolsMu.RLock()
	poolCount := len(s.pools)
	if poolCount == 0 {
		s.poolsMu.RUnlock()
		return nil, nil
	}
	allPools := make([]OnchainPoolInfo, poolCount)
	copy(allPools, s.pools)
	s.poolsMu.RUnlock()

	// Filter to only route-participating pools (fast path),
	// unless scanAll is requested (periodic full re-scan).
	var pools []OnchainPoolInfo
	if !scanAll {
		graph := s.graph.Load()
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
		pools = allPools
	}

	// Function selectors (4 bytes each)
	sGetReserves := common.Hex2Bytes("0902f1ac") // getReserves()
	sSlot0 := common.Hex2Bytes("3850c7bd")       // slot0()
	sLiquidity := common.Hex2Bytes("1a686502")   // liquidity()
	sGlobalState := common.Hex2Bytes("e76c01e4") // globalState() — Algebra V4

	// Build calls grouped by type
	type callInfo struct {
		poolLocalIdx int
		callType     string // "v2", "v3_slot0", "v3_liq", "alg_state", "alg_liq", "bal0", "bal1"
	}

	// balanceOf(address) selector: 0x70a08231
	buildBalanceOfCall := func(poolAddr common.Address) []byte {
		data := make([]byte, 36)
		copy(data[0:4], []byte{0x70, 0xa0, 0x82, 0x31})
		copy(data[4+12:36], poolAddr.Bytes()) // address left-padded to 32 bytes
		return data
	}

	scanCount := len(pools)
	calls := make([]evm.Multicall3Call, 0, scanCount*3)
	callInfos := make([]callInfo, 0, scanCount*3)

	for i, p := range pools {
		switch p.PoolType {
		case 0, 2: // V2, Solidly — single getReserves() call
			calls = append(calls, evm.Multicall3Call{
				Target: p.Pool, AllowFailure: true, CallData: sGetReserves,
			})
			callInfos = append(callInfos, callInfo{i, "v2"})

		case 1: // V3 — slot0() + liquidity() + balanceOf(token0) + balanceOf(token1)
			balCall0 := buildBalanceOfCall(p.Pool)
			balCall1 := buildBalanceOfCall(p.Pool)
			calls = append(calls,
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sSlot0},
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sLiquidity},
				evm.Multicall3Call{Target: p.Token0, AllowFailure: true, CallData: balCall0},
				evm.Multicall3Call{Target: p.Token1, AllowFailure: true, CallData: balCall1},
			)
			callInfos = append(callInfos,
				callInfo{i, "v3_slot0"}, callInfo{i, "v3_liq"},
				callInfo{i, "bal0"}, callInfo{i, "bal1"},
			)

		case 3: // Algebra — globalState() + liquidity() + balanceOf(token0) + balanceOf(token1)
			balCall0 := buildBalanceOfCall(p.Pool)
			balCall1 := buildBalanceOfCall(p.Pool)
			calls = append(calls,
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sGlobalState},
				evm.Multicall3Call{Target: p.Pool, AllowFailure: true, CallData: sLiquidity},
				evm.Multicall3Call{Target: p.Token0, AllowFailure: true, CallData: balCall0},
				evm.Multicall3Call{Target: p.Token1, AllowFailure: true, CallData: balCall1},
			)
			callInfos = append(callInfos,
				callInfo{i, "alg_state"}, callInfo{i, "alg_liq"},
				callInfo{i, "bal0"}, callInfo{i, "bal1"},
			)
		}
	}

	if len(calls) == 0 {
		return nil, nil
	}

	// Multicall3 parallel batching for ALL scans (including full 12K+ pool scans).
	// Multicall3Aggregate already handles parallel execution (up to 20 concurrent workers)
	// and splits by batchSize internally. No need for sequential throttling.
	mcBatchSize := 1000 // 1000 calls per batch — 13 batches fit in 1 round of 20 parallel workers
	var results []evm.Multicall3Result
	timeout := 10 * time.Second
	if scanAll && len(calls) > 2000 {
		timeout = 20 * time.Second // larger timeout for full scans
	}
	callCtx, callCancel := context.WithTimeout(s.ctx, timeout)
	defer callCancel()
	var err error
	results, err = evm.Multicall3Aggregate(callCtx, s.evmClient, calls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall3 sonic reserve scan: %w", err)
	}

	// Parse results into OnchainReserveData
	reserves := make([]OnchainReserveData, scanCount)
	for i := range reserves {
		reserves[i].PoolIndex = pools[i].Index
	}

	// Temporary storage for V3/Algebra slot0/globalState data (need to combine with liquidity)
	type v3Partial struct {
		sqrtPrice *big.Int
		tick      int32
		fee       uint16 // Algebra dynamic fee (0 for V3 — fee stored in pool metadata)
	}
	v3Slots := make(map[int]v3Partial)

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
				reserves[idx].IsStable = pools[idx].Stable
			}

		case "v3_slot0":
			// slot0() returns: uint160 sqrtPriceX96, int24 tick, ...
			if len(data) >= 64 {
				sqrtPrice := new(big.Int).SetBytes(data[0:32])
				tickBig := new(big.Int).SetBytes(data[32:64])
				if len(data) >= 33 && data[32]&0x80 != 0 {
					max256 := new(big.Int).Lsh(big.NewInt(1), 256)
					tickBig.Sub(tickBig, max256)
				}
				tick := int32(tickBig.Int64())
				if sqrtPrice.Sign() > 0 {
					v3Slots[idx] = v3Partial{sqrtPrice: sqrtPrice, tick: tick}
				}
			}

		case "v3_liq", "alg_liq":
			// liquidity() returns: uint128
			if len(data) >= 32 {
				liq := new(big.Int).SetBytes(data[0:32])
				if s, ok := v3Slots[idx]; ok {
					reserves[idx].Success = true
					reserves[idx].SqrtPriceX96 = s.sqrtPrice
					reserves[idx].Tick = s.tick
					reserves[idx].Liquidity = liq
					// Virtual reserves for graph evaluation
					vr0, vr1 := v3VirtualReservesOnchain(s.sqrtPrice, liq)
					reserves[idx].Reserve0 = vr0
					reserves[idx].Reserve1 = vr1
					// Algebra dynamic fee from globalState() — V3 uses pool metadata fee
					if s.fee > 0 {
						reserves[idx].DynamicFee = s.fee
					}
				}
			}

		case "alg_state":
			// globalState() returns: (uint160 price, int24 tick, uint16 fee, ...)
			if len(data) >= 96 {
				sqrtPrice := new(big.Int).SetBytes(data[0:32])
				tickBig := new(big.Int).SetBytes(data[32:64])
				if len(data) >= 33 && data[32]&0x80 != 0 {
					max256 := new(big.Int).Lsh(big.NewInt(1), 256)
					tickBig.Sub(tickBig, max256)
				}
				tick := int32(tickBig.Int64())
				feeBig := new(big.Int).SetBytes(data[64:96])
				fee := uint16(feeBig.Uint64())
				if sqrtPrice.Sign() > 0 {
					v3Slots[idx] = v3Partial{sqrtPrice: sqrtPrice, tick: tick, fee: fee}
				}
			}

		case "bal0":
			// balanceOf(pool) for token0 — actual token balance in the CL pool
			if len(data) >= 32 {
				reserves[idx].ActualBalance0 = new(big.Int).SetBytes(data[0:32])
			}

		case "bal1":
			// balanceOf(pool) for token1 — actual token balance in the CL pool
			if len(data) >= 32 {
				reserves[idx].ActualBalance1 = new(big.Int).SetBytes(data[0:32])
			}
		}
	}

	// Count successful reserves for logging
	var successCount, v2Count, v3Count, algCount int
	for i, r := range reserves {
		if r.Success {
			successCount++
			switch pools[i].PoolType {
			case 0, 2:
				v2Count++
			case 1:
				v3Count++
			case 3:
				algCount++
			}
		}
	}

	logger.Info("[SONIC] Multicall3 reserve scan complete",
		logger.Int("pools_scanned", scanCount),
		logger.Int("calls", len(calls)),
		logger.Int("success", successCount),
		logger.Int("v2_solidly", v2Count),
		logger.Int("v3", v3Count),
		logger.Int("algebra", algCount),
		logger.Bool("scan_all", scanAll),
	)

	return reserves, nil
}

func (s *SonicOnchainExecutor) scanAllReserves(ctx context.Context) ([]OnchainReserveData, error) {
	s.poolsMu.RLock()
	poolCount := len(s.pools)
	s.poolsMu.RUnlock()

	if poolCount == 0 {
		return nil, nil
	}

	batchSize := s.scanPoolsMax
	if batchSize > poolCount {
		batchSize = poolCount
	}

	var allReserves []OnchainReserveData
	for offset := 0; offset < poolCount; offset += batchSize {
		end := offset + batchSize
		if end > poolCount {
			end = poolCount
		}

		// Build index array for scanReserves(uint256[])
		indices := make([]*big.Int, end-offset)
		for j := offset; j < end; j++ {
			indices[j-offset] = big.NewInt(int64(j))
		}
		callData, err := s.contractABI.Pack("scanReserves", indices)
		if err != nil {
			continue
		}

		batchCtx, batchCancel := context.WithTimeout(ctx, 10*time.Second)
		result, err := s.evmClient.CallContract(batchCtx, ethereum.CallMsg{
			To:   &s.contractAddr,
			Data: callData,
			Gas:  50_000_000,
		})
		batchCancel()

		if err != nil {
			continue
		}

		reserves, decErr := s.decodeReserveDataArray(result)
		if decErr != nil {
			continue
		}
		allReserves = append(allReserves, reserves...)
	}

	return allReserves, nil
}

//  GET SONIC PRICE USD

func (s *SonicOnchainExecutor) getSonicPriceUSD(
	g *SonicGraph,
	reservesMap map[uint64]*OnchainReserveData,
	poolsMap map[uint64]*OnchainPoolInfo,
) decimal.Decimal {
	// Try state manager first — search ALL DEXes for wS/USDC pair.
	// buildPairKey sorts addresses alphabetically and lowercases EVM addrs,
	// so we replicate that logic here.
	if s.executor.state != nil {
		t0 := strings.ToLower(sonicWS.Hex())
		t1 := strings.ToLower(sonicUSDC.Hex())
		var pair string
		if t0 < t1 {
			pair = t0 + "_" + t1
		} else {
			pair = t1 + "_" + t0
		}
		allPrices := s.executor.state.GetAllPricesForPair("sonic", pair)
		var bestPrice decimal.Decimal
		for _, p := range allPrices {
			if p != nil && p.Value.IsPositive() && time.Since(p.Timestamp) < 60*time.Second {
				// wS/USDC price: if wS < USDC alphabetically, price = USDC/wS (what we want).
				// Otherwise price = wS/USDC (inverted). buildPairKey stores d1.Div(d0) where
				// d0 is the first token alphabetically. We need USD per wS.
				val := p.Value
				if t0 == strings.ToLower(sonicWS.Hex()) {
					// pair = wS_USDC, price = USDC/wS = USD per wS (correct)
					bestPrice = val
				} else {
					// pair = USDC_wS, price = wS/USDC → invert
					if val.IsPositive() {
						bestPrice = decimal.NewFromInt(1).Div(val)
					}
				}
				break // any fresh DEX price is fine
			}
		}
		if bestPrice.IsPositive() && bestPrice.GreaterThan(decimal.RequireFromString("0.01")) && bestPrice.LessThan(decimal.NewFromInt(100)) {
			return bestPrice
		}
	}

	// Fallback: derive wS price from deepest wS/stablecoin pool reserves.
	// Use persistent reserves (all pools) since reservesMap may only have route pools.
	priceReserves := reservesMap
	s.persistentReservesMu.RLock()
	if len(s.persistentReserves) > len(priceReserves) {
		priceReserves = make(map[uint64]*OnchainReserveData, len(s.persistentReserves))
		for pidx, data := range s.persistentReserves {
			d := data
			priceReserves[pidx] = &d
		}
	}
	s.persistentReservesMu.RUnlock()
	if priceReserves != nil && poolsMap != nil {
		stables := map[common.Address]uint8{
			sonicUSDC:    6,
			sonicUSDT:    6,
			sonicScUSD:   18,
			sonicAxlUSDC: 6,
		}
		var bestPrice decimal.Decimal
		var bestLiq decimal.Decimal
		wsPoolCount := 0
		wsStablePoolCount := 0
		for idx, pool := range poolsMap {
			if pool == nil || !pool.Active {
				continue
			}
			if pool.Token0 == sonicWS || pool.Token1 == sonicWS {
				wsPoolCount++
			}
			res, ok := priceReserves[idx]
			if !ok || res == nil || !res.Success {
				continue
			}
			if res.Reserve0 == nil || res.Reserve1 == nil ||
				res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
				continue
			}

			var stableDec uint8
			var wsIs0 bool
			if pool.Token0 == sonicWS {
				if sd, ok := stables[pool.Token1]; ok {
					stableDec = sd
					wsIs0 = true
				}
			} else if pool.Token1 == sonicWS {
				if sd, ok := stables[pool.Token0]; ok {
					stableDec = sd
					wsIs0 = false
				}
			}
			if stableDec == 0 {
				continue
			}
			wsStablePoolCount++

			// Compute wS price = stableAmount / wsAmount
			var price decimal.Decimal
			var liqEstimate decimal.Decimal

			if (pool.PoolType == 1 || pool.PoolType == 3) &&
				res.SqrtPriceX96 != nil && res.SqrtPriceX96.Sign() > 0 {
				// V3/Algebra: derive price from sqrtPriceX96
				sqrtP := decimal.NewFromBigInt(res.SqrtPriceX96, 0)
				q96 := decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(1), 96), 0)
				sqrtPNorm := sqrtP.Div(q96)
				priceRaw := sqrtPNorm.Mul(sqrtPNorm) // token1/token0 in raw units
				decDiff := int32(pool.Decimals0) - int32(pool.Decimals1)
				priceAdj := priceRaw.Mul(decimal.New(1, decDiff)) // token1/token0 in human units

				if wsIs0 {
					// price = token1 per token0 = stablecoins per wS → wS price directly
					price = priceAdj
				} else {
					// price = token1 per token0 = wS per stablecoin → invert
					if priceAdj.IsPositive() {
						price = decimal.NewFromInt(1).Div(priceAdj)
					}
				}
				// Estimate liquidity from L
				if res.Liquidity != nil && res.Liquidity.Sign() > 0 {
					liqEstimate = decimal.NewFromBigInt(res.Liquidity, -15).Mul(price) // rough estimate
				}
			} else {
				// V2/Solidly: use reserves
				var wsReserve, stableReserve *big.Int
				var wsDec uint8 = 18
				if wsIs0 {
					wsReserve = res.Reserve0
					stableReserve = res.Reserve1
				} else {
					wsReserve = res.Reserve1
					stableReserve = res.Reserve0
				}
				wsHuman := decimal.NewFromBigInt(wsReserve, -int32(wsDec))
				stableHuman := decimal.NewFromBigInt(stableReserve, -int32(stableDec))
				if wsHuman.IsZero() {
					continue
				}
				price = stableHuman.Div(wsHuman)
				liqEstimate = stableHuman.Mul(decimal.NewFromInt(2))
			}
			// Sanity: wS should be $0.01-$100
			if price.LessThan(decimal.RequireFromString("0.01")) || price.GreaterThan(decimal.NewFromInt(100)) {
				continue
			}
			// Require minimum $1000 liquidity for reliable price
			if liqEstimate.LessThan(decimal.NewFromInt(1000)) {
				continue
			}
			if liqEstimate.GreaterThan(bestLiq) {
				bestPrice = price
				bestLiq = liqEstimate
			}
		}
		if bestPrice.IsPositive() {
			logger.Info("[SONIC] wS price derived from reserves",
				logger.String("price", bestPrice.StringFixed(6)),
				logger.String("liq_usd", bestLiq.StringFixed(2)),
			)
			return bestPrice
		}
	}

	// Direct RPC fallback: query Equalizer wS/USDC volatile pair on-chain.
	// This costs one RPC call but gives accurate price.
	rpcPrice := s.getWSPriceFromRPC()
	if rpcPrice.IsPositive() {
		return rpcPrice
	}

	logger.Warn("[SONIC] Using fallback Sonic price — all methods failed")
	return decimal.RequireFromString("0.50") // last resort: approximate wS price
}

// dexScreenerPriceFetcher runs in background, fetches prices from DexScreener API
// for tokens that don't have on-chain derived prices. Runs every 30s.
func (s *SonicOnchainExecutor) dexScreenerPriceFetcher(ctx context.Context) {
	// Wait for graph to be built
	time.Sleep(30 * time.Second)

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	httpClient := &http.Client{Timeout: 10 * time.Second}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.fetchDexScreenerPrices(httpClient)
		}
	}
}

func (s *SonicOnchainExecutor) fetchDexScreenerPrices(httpClient *http.Client) {
	g := s.graph.Load()
	if g == nil {
		return
	}

	// Find tokens without price in cache
	g.priceCacheMu.RLock()
	cachedTokens := make(map[common.Address]struct{}, len(g.priceCache))
	for addr := range g.priceCache {
		cachedTokens[addr] = struct{}{}
	}
	g.priceCacheMu.RUnlock()

	// Collect unique tokens from route pools that don't have prices
	s.poolsMu.RLock()
	missingTokens := make([]common.Address, 0, 64)
	seen := make(map[common.Address]struct{})
	routePoolIndices := g.GetRoutePoolIndices()
	for _, pool := range s.pools {
		if _, isRoute := routePoolIndices[pool.Index]; !isRoute {
			continue
		}
		for _, tok := range []common.Address{pool.Token0, pool.Token1} {
			if _, has := cachedTokens[tok]; has {
				continue
			}
			if _, dup := seen[tok]; dup {
				continue
			}
			seen[tok] = struct{}{}
			missingTokens = append(missingTokens, tok)
		}
	}
	s.poolsMu.RUnlock()

	if len(missingTokens) == 0 {
		return
	}

	// DexScreener batch: up to 30 tokens per request
	const batchSize = 30
	newPrices := make(map[common.Address]decimal.Decimal)

	for start := 0; start < len(missingTokens) && start < 300; start += batchSize {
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
		url := "https://api.dexscreener.com/tokens/v1/sonic/" + strings.Join(addrs, ",")

		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			logger.Debug("[SONIC] DexScreener fetch failed", logger.Err(err))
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
			// Keep highest-liquidity price per token (first match from DexScreener is usually best)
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
	s.dexScreenerPricesMu.Lock()
	if s.dexScreenerPrices == nil {
		s.dexScreenerPrices = make(map[common.Address]decimal.Decimal, 128)
	}
	for addr, price := range newPrices {
		s.dexScreenerPrices[addr] = price
	}
	s.dexScreenerPricesMu.Unlock()

	logger.Info("[SONIC] DexScreener prices fetched",
		logger.Int("new_prices", len(newPrices)),
		logger.Int("total_cached", len(s.dexScreenerPrices)),
		logger.Int("missing_tokens", len(missingTokens)),
	)
}

// GetDexScreenerPrices returns the cached DexScreener prices for use in BuildPriceCache.
func (s *SonicOnchainExecutor) GetDexScreenerPrices() map[common.Address]decimal.Decimal {
	s.dexScreenerPricesMu.RLock()
	defer s.dexScreenerPricesMu.RUnlock()
	if len(s.dexScreenerPrices) == 0 {
		return nil
	}
	cp := make(map[common.Address]decimal.Decimal, len(s.dexScreenerPrices))
	for k, v := range s.dexScreenerPrices {
		cp[k] = v
	}
	return cp
}

// getWSPriceFromRPC queries getReserves() on a known wS/USDC V2 pool directly via RPC.
// Uses Equalizer wS/USDC volatile pair: 0xdc85f86d5e3189e0d4a776e6ae3b3911ec7b0133
// token0 = wS (18 dec), token1 = USDC (6 dec)
func (s *SonicOnchainExecutor) getWSPriceFromRPC() decimal.Decimal {
	if s.evmClient == nil {
		return decimal.Zero
	}
	// Return cached price if fresh (< 30s)
	s.wsPriceCacheMu.RLock()
	cached := s.wsPriceCache
	cachedAt := s.wsPriceCacheAt
	s.wsPriceCacheMu.RUnlock()
	if cached.IsPositive() && time.Since(cachedAt) < 30*time.Second {
		return cached
	}
	pairAddr := common.HexToAddress("0xdc85f86d5e3189e0d4a776e6ae3b3911ec7b0133")
	// getReserves() selector = 0x0902f1ac
	data := common.Hex2Bytes("0902f1ac")
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
	defer cancel()
	result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pairAddr,
		Data: data,
	})
	if err != nil || len(result) < 64 {
		return decimal.Zero
	}
	// Parse: uint112 reserve0, uint112 reserve1, uint32 blockTimestamp
	reserve0 := new(big.Int).SetBytes(result[0:32])
	reserve1 := new(big.Int).SetBytes(result[32:64])
	if reserve0.Sign() <= 0 || reserve1.Sign() <= 0 {
		return decimal.Zero
	}
	// token0 = wS (18 dec), token1 = USDC (6 dec)
	wsHuman := decimal.NewFromBigInt(reserve0, -18)
	usdcHuman := decimal.NewFromBigInt(reserve1, -6)
	if wsHuman.IsZero() {
		return decimal.Zero
	}
	price := usdcHuman.Div(wsHuman)
	// Sanity check
	if price.LessThan(decimal.RequireFromString("0.001")) || price.GreaterThan(decimal.NewFromInt(10)) {
		return decimal.Zero
	}
	logger.Info("[SONIC] wS price from direct RPC (Equalizer V2)",
		logger.String("price", price.StringFixed(6)),
		logger.String("liq_usdc", usdcHuman.StringFixed(2)),
	)
	s.wsPriceCacheMu.Lock()
	s.wsPriceCache = price
	s.wsPriceCacheAt = time.Now()
	s.wsPriceCacheMu.Unlock()
	return price
}

// getTokenPriceForDetector returns the USD price for a token address (hex string).
// Used as fallback when detector opportunity has OptimalAmountInUSD but not OptimalAmountIn.
// Tries: 1) graph price cache, 2) DexScreener cache, 3) zero.
func (s *SonicOnchainExecutor) getTokenPriceForDetector(tokenHex string) decimal.Decimal {
	addr := common.HexToAddress(tokenHex)

	// Try graph price cache (built every block from on-chain reserves)
	if g := s.graph.Load(); g != nil {
		sonicPrice := s.getWSPriceFromRPC()
		if !sonicPrice.IsPositive() {
			sonicPrice = decimal.RequireFromString("0.50") // fallback
		}
		price := g.getTokenPriceUSD(addr, sonicPrice)
		if price.IsPositive() {
			return price
		}
	}

	// Try DexScreener cache
	s.dexScreenerPricesMu.RLock()
	if price, ok := s.dexScreenerPrices[addr]; ok && price.IsPositive() {
		s.dexScreenerPricesMu.RUnlock()
		return price
	}
	s.dexScreenerPricesMu.RUnlock()

	return decimal.Zero
}

// getTokenDecimalsForDetector returns the number of decimals for a token.
// Used as fallback when converting OptimalAmountInUSD to OptimalAmountIn (wei).
// Tries graph's tokenDecimals map, defaults to 18 for unknown tokens.
func (s *SonicOnchainExecutor) getTokenDecimalsForDetector(tokenHex string) int {
	addr := common.HexToAddress(tokenHex)

	if g := s.graph.Load(); g != nil {
		if d, ok := g.tokenDecimals[addr]; ok && d > 0 {
			return int(d)
		}
	}

	return 18 // EVM default
}

//  NOTIFY BRAIN OF TRADE

func (s *SonicOnchainExecutor) notifyBrainOfTrade(
	opp *SonicOpportunity, txHash common.Hash, profit *big.Int, blockNum uint64,
) {
	callback := s.executor.GetTradeCallback()
	if callback == nil {
		return
	}

	g := s.graph.Load()
	flashDec := int32(18)
	if g != nil {
		g.mu.RLock()
		if d, ok := g.tokenDecimals[opp.FlashToken]; ok {
			flashDec = int32(d)
		}
		g.mu.RUnlock()
	}
	// Known decimals fallback
	switch opp.FlashToken {
	case sonicUSDC, sonicUSDT, sonicAxlUSDC:
		flashDec = 6
	case sonicWBTC:
		flashDec = 8
	}

	// Build pool/DEX/token lists
	s.poolsMu.RLock()
	poolMap := make(map[uint64]*OnchainPoolInfo, len(s.pools))
	for i := range s.pools {
		poolMap[s.pools[i].Index] = &s.pools[i]
	}
	s.poolsMu.RUnlock()

	var pools, dexes, tokenPath []string
	for _, step := range opp.Steps {
		p := poolMap[step.PoolIndex.Uint64()]
		if p != nil {
			pools = append(pools, p.Pool.Hex())
			dexes = append(dexes, poolTypeName(p.PoolType))
			if len(tokenPath) == 0 {
				if step.ZeroForOne {
					tokenPath = append(tokenPath, p.Token0.Hex())
				} else {
					tokenPath = append(tokenPath, p.Token1.Hex())
				}
			}
			if step.ZeroForOne {
				tokenPath = append(tokenPath, p.Token1.Hex())
			} else {
				tokenPath = append(tokenPath, p.Token0.Hex())
			}
		}
	}

	totalOut := new(big.Int).Add(opp.FlashAmount, profit)

	tradeResult := &TradeResult{
		ID:             txHash.Hex(),
		PathID:         opp.Route,
		Chain:          "sonic",
		TxHash:         txHash.Hex(),
		ActualProfit:   decimal.NewFromBigInt(profit, -flashDec),
		ExpectedProfit: opp.ProfitUSD,
		Success:        true,
		Timestamp:      time.Now(),
		Pools:          pools,
		DEXes:          dexes,
		TokenPath:      tokenPath,
		AmountIn:       decimal.NewFromBigInt(opp.FlashAmount, -flashDec),
		AmountOut:      decimal.NewFromBigInt(totalOut, -flashDec),
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Warn("[SONIC] Panic in trade callback", logger.Any("recover", r))
			}
		}()
		callback(tradeResult)
	}()
}

//  PUBLISH EXECUTION RESULT

func (s *SonicOnchainExecutor) publishExecutionResult(
	opp *SonicOpportunity, txHash common.Hash, profit *big.Int, blockNum uint64, flashSource uint8,
) {
	g := s.graph.Load()
	flashDec := int32(18)
	if g != nil {
		g.mu.RLock()
		if d, ok := g.tokenDecimals[opp.FlashToken]; ok {
			flashDec = int32(d)
		}
		g.mu.RUnlock()
	}
	switch opp.FlashToken {
	case sonicUSDC, sonicUSDT, sonicAxlUSDC:
		flashDec = 6
	case sonicWBTC:
		flashDec = 8
	}

	flashLoanSource := "beets"
	switch flashSource {
	case 1:
		flashLoanSource = "aave_v3"
	case 2:
		flashLoanSource = "v3_flash"
	case 3:
		flashLoanSource = "v2_flash_swap"
	}

	profitTokens := decimal.NewFromBigInt(profit, -flashDec)

	// Convert profit from token units to USD using token price
	tokenPrice := decimal.Zero
	if g != nil {
		g.priceCacheMu.RLock()
		if p, ok := g.priceCache[opp.FlashToken]; ok && p.IsPositive() {
			tokenPrice = p
		}
		g.priceCacheMu.RUnlock()
		// If price cache is empty (cleared after scan cycle), derive from state manager
		if tokenPrice.IsZero() {
			switch opp.FlashToken {
			case sonicWS, sonicStS, sonicWOS:
				// Use last known sonic price from state manager
				if sm := s.executor.state; sm != nil {
					if sp, ok := sm.GetNativeTokenPrice("sonic"); ok && sp.IsPositive() {
						tokenPrice = sp
					}
				}
			case sonicWETH, sonicScETH:
				sonicP := decimal.RequireFromString("0.50")
				if sm := s.executor.state; sm != nil {
					if sp, ok := sm.GetNativeTokenPrice("sonic"); ok && sp.IsPositive() {
						sonicP = sp
					}
				}
				if p := g.getTokenPriceUSD(sonicWETH, sonicP); p.IsPositive() {
					tokenPrice = p
				}
				if tokenPrice.IsZero() {
					tokenPrice = decimal.RequireFromString("2500") // ETH fallback
				}
			case sonicWBTC, sonicSolvBTC, sonicLBTC:
				sonicP := decimal.RequireFromString("0.50")
				if sm := s.executor.state; sm != nil {
					if sp, ok := sm.GetNativeTokenPrice("sonic"); ok && sp.IsPositive() {
						sonicP = sp
					}
				}
				if p := g.getTokenPriceUSD(sonicWBTC, sonicP); p.IsPositive() {
					tokenPrice = p
				}
				if tokenPrice.IsZero() {
					tokenPrice = decimal.RequireFromString("90000") // BTC fallback
				}
			}
		}
	}
	// For stablecoins (USDC, USDT, etc.): if no price found, assume $1.0
	if tokenPrice.IsZero() {
		tokenPrice = decimal.NewFromInt(1)
	}
	profitUSD := profitTokens.Mul(tokenPrice)
	totalOut := new(big.Int).Add(opp.FlashAmount, profit)

	result := &ExecutionResult{
		ID:              txHash.Hex(),
		OpportunityID:   opp.Route,
		Status:          ExecutionStatusConfirmed,
		TxHash:          txHash.Hex(),
		BlockNumber:     blockNum,
		ActualProfitUSD: profitUSD,
		SubmittedAt:     time.Now(),
		ConfirmedAt:     time.Now(),
		Chain:           "sonic",
		ExecutionMode:   "onchain",
		ContractAddress: s.contractAddr.Hex(),
		FlashLoanSource: flashLoanSource,
		AmountIn:        opp.FlashAmount,
		AmountOut:       totalOut,
	}

	s.executor.PublishResult(result)
}

// ExecuteDetectorOpportunity handles opportunities from the detector pipeline.
// Maps detector leg format (pool addresses) to contract step format (pool indices),
// then runs the same eth_call simulation + TX send pipeline as block scanner.
func (s *SonicOnchainExecutor) ExecuteDetectorOpportunity(ctx context.Context, opp *detector.Opportunity, result *ExecutionResult) error {
	if opp == nil || len(opp.Path) == 0 {
		return fmt.Errorf("empty opportunity path")
	}

	s.totalDetectorReceived.Add(1)
	result.ExecutionMode = "onchain_forwarded"
	result.Chain = "sonic"

	blockNum := s.lastBlock.Load()
	if s.isPendingTxActive(blockNum) {
		result.Status = ExecutionStatusCancelled
		result.Error = "pending TX active"
		return nil
	}
	if s.cbIsOpen() {
		result.Status = ExecutionStatusCancelled
		result.Error = "circuit breaker open"
		return nil
	}

	// Map pool addresses → contract pool indices
	s.poolAddrIndexMu.RLock()
	addrIndex := make(map[common.Address]uint64, len(s.poolAddrToIndex))
	for k, v := range s.poolAddrToIndex {
		addrIndex[k] = v
	}
	s.poolAddrIndexMu.RUnlock()

	if len(addrIndex) == 0 {
		return fmt.Errorf("pool address index not built yet")
	}

	s.poolsMu.RLock()
	poolsMap := make(map[uint64]*OnchainPoolInfo, len(s.pools))
	for i := range s.pools {
		poolsMap[s.pools[i].Index] = &s.pools[i]
	}
	s.poolsMu.RUnlock()

	steps := make([]SwapStepParam, 0, len(opp.Path))
	var flashToken common.Address
	for i, leg := range opp.Path {
		if leg.Pool == "" {
			return fmt.Errorf("leg %d has no pool address", i)
		}
		poolAddr := common.HexToAddress(leg.Pool)
		poolIdx, ok := addrIndex[poolAddr]
		if !ok {
			result.Status = ExecutionStatusCancelled
			result.Error = fmt.Sprintf("pool %s not registered on contract", leg.Pool)
			return nil
		}

		pool, pOK := poolsMap[poolIdx]
		if !pOK {
			return fmt.Errorf("pool index %d not in pool list", poolIdx)
		}

		tokenIn := common.HexToAddress(leg.TokenIn)
		zeroForOne := (tokenIn == pool.Token0)

		if i == 0 {
			flashToken = tokenIn
		}

		steps = append(steps, SwapStepParam{
			PoolIndex:    new(big.Int).SetUint64(poolIdx),
			ZeroForOne:   zeroForOne,
			AmountOutMin: big.NewInt(0),
		})
	}

	// Duplicate pool check
	{
		seen := make(map[uint64]bool, len(steps))
		for _, step := range steps {
			pidx := step.PoolIndex.Uint64()
			if seen[pidx] {
				result.Status = ExecutionStatusCancelled
				result.Error = "duplicate pool in route"
				return nil
			}
			seen[pidx] = true
		}
	}

	// Determine flash amount from optimal amount in
	flashAmount := opp.OptimalAmountIn
	if flashAmount == nil || flashAmount.Sign() <= 0 {
		// Fallback: derive from OptimalAmountInUSD if available
		if opp.OptimalAmountInUSD.IsPositive() && len(opp.Path) > 0 && opp.Path[0] != nil {
			// Use OptimalAmountInUSD with token price to compute wei amount
			tokenIn := opp.Path[0].TokenIn
			tokenPrice := s.getTokenPriceForDetector(tokenIn)
			if tokenPrice.IsPositive() {
				tokenDec := s.getTokenDecimalsForDetector(tokenIn)
				amountToken := opp.OptimalAmountInUSD.Div(tokenPrice)
				// Convert to wei: amountToken * 10^decimals
				scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(tokenDec)), nil)
				amountWei := amountToken.Mul(decimal.NewFromBigInt(scale, 0))
				flashAmount = amountWei.BigInt()
				logger.Info("ExecuteDetectorOpportunity: derived OptimalAmountIn from USD",
					logger.String("opp_id", opp.ID),
					logger.String("amount_usd", opp.OptimalAmountInUSD.String()),
					logger.String("token_price", tokenPrice.String()),
					logger.String("flash_amount", flashAmount.String()),
				)
			}
		}
		if flashAmount == nil || flashAmount.Sign() <= 0 {
			result.Status = ExecutionStatusCancelled
			result.Error = "no OptimalAmountIn in detector opportunity"
			logger.Warn("ExecuteDetectorOpportunity: no OptimalAmountIn and cannot derive",
				logger.String("opp_id", opp.ID),
				logger.String("optimal_usd", opp.OptimalAmountInUSD.String()),
				logger.String("type", string(opp.Type)),
				logger.Int("path_len", len(opp.Path)),
			)
			return nil
		}
	}

	// Collect pool addresses used in route — flash pool must not overlap
	detectorRoutePoolAddrs := make(map[common.Address]bool, len(steps))
	for _, step := range steps {
		pidx := step.PoolIndex.Uint64()
		if p, ok := poolsMap[pidx]; ok {
			detectorRoutePoolAddrs[p.Pool] = true
		}
	}

	// Determine flash loan source
	flashSource := s.determineFlashSource(ctx, flashToken, flashAmount, detectorRoutePoolAddrs)
	if flashSource.Source == 255 || flashSource.Err != nil {
		// Fallback: for 2-leg routes, try inverting to use the other token as flash
		invToken, invAmount, invSteps, invSource, invOK := s.tryInvertTwoLegFlash(
			ctx, flashToken, flashAmount, steps, poolsMap, detectorRoutePoolAddrs,
		)
		if !invOK {
			result.Status = ExecutionStatusCancelled
			result.Error = fmt.Sprintf("no flash source for %s (inversion also failed): %v", flashToken.Hex(), flashSource.Err)
			return nil
		}
		flashToken = invToken
		flashAmount = invAmount
		steps = invSteps
		flashSource = invSource
	}

	// Preflight: fresh reserves recheck
	// Read fresh on-chain reserves via directGetReserves and simulate profit
	// using AMM math BEFORE expensive eth_call. Catches phantom opportunities
	// where cached prices have drifted.
	if g := s.graph.Load(); g != nil {
		pfStart := time.Now()
		freshReserves := make(map[uint64]*OnchainReserveData, len(steps))
		pfAllOk := true
		for _, step := range steps {
			pidx := step.PoolIndex.Uint64()
			pool, pOK := poolsMap[pidx]
			if !pOK {
				pfAllOk = false
				break
			}
			pfCtx, pfCancel := context.WithTimeout(ctx, 1*time.Second)
			res, err := s.directGetReserves(pfCtx, pool)
			pfCancel()
			if err != nil || res == nil {
				pfAllOk = false
				break
			}
			freshReserves[pidx] = res
		}

		if pfAllOk && len(freshReserves) == len(steps) {
			// Build temporary route for simulation
			pfRoute := &PrecomputedRoute{
				Steps: make([]RouteStep, len(steps)),
			}
			for i, step := range steps {
				pfRoute.Steps[i] = RouteStep{
					PoolIndex:  step.PoolIndex.Uint64(),
					ZeroForOne: step.ZeroForOne,
				}
			}

			pfProfit := g.simulateRouteProfit(pfRoute, freshReserves, poolsMap, flashAmount)

			// Convert profit to USD
			sonicPrice := s.getWSPriceFromRPC()
			if !sonicPrice.IsPositive() {
				sonicPrice = decimal.RequireFromString("0.50")
			}
			ftPriceUSD := g.getTokenPriceUSD(flashToken, sonicPrice)
			if !ftPriceUSD.IsPositive() {
				ftPriceUSD = sonicPrice
			}

			var pfProfitUSD decimal.Decimal
			if pfProfit != nil {
				ftDecimals := int32(18)
				if p, ok := poolsMap[steps[0].PoolIndex.Uint64()]; ok {
					if steps[0].ZeroForOne {
						ftDecimals = int32(p.Decimals0)
					} else {
						ftDecimals = int32(p.Decimals1)
					}
				}
				pfProfitUSD = decimal.NewFromBigInt(pfProfit, -ftDecimals).Mul(ftPriceUSD)
			}

			pfDuration := time.Since(pfStart)

			// Flash loan fee deduction
			flashFeeCost := decimal.Zero
			if flashSource.FlashFeeBps != nil && flashSource.FlashFeeBps.Sign() > 0 {
				flashAmountDec := decimal.NewFromBigInt(flashAmount, -18)
				flashFeeCost = flashAmountDec.Mul(ftPriceUSD).Mul(decimal.NewFromBigInt(flashSource.FlashFeeBps, 0)).Div(decimal.NewFromInt(10000))
			}
			pfNetProfit := pfProfitUSD.Sub(flashFeeCost)

			if pfProfit == nil || pfProfit.Sign() <= 0 || pfNetProfit.LessThan(decimal.NewFromFloat(0.01)) {
				s.totalDetectorSimFail.Add(1)
				s.totalPreflightReject.Add(1)
				s.monitorEvents.Add(MonitorEvent{
					Time:         time.Now().UTC().Format(time.RFC3339Nano),
					Type:         "sim_fail",
					Chain:        "sonic",
					Route:        opp.Key,
					ProfitUSD:    opp.EstimatedProfitUSD.StringFixed(2),
					Reason:       fmt.Sprintf("preflight: fresh_profit=$%s (phantom)", pfNetProfit.StringFixed(4)),
					BlockNum:     blockNum,
					Pipeline:     "detector",
					NetProfitUSD: pfNetProfit.StringFixed(4),
				})
				emitEval(s.onchainEvalCh, OnchainEvalEvent{
					Time:           time.Now().UTC().Format(time.RFC3339Nano),
					Chain:          "sonic",
					Route:          opp.Key,
					Status:         "sim_fail",
					Reason:         fmt.Sprintf("preflight: fresh reserves show $%s (phantom)", pfNetProfit.StringFixed(4)),
					BlockNum:       blockNum,
					GraphProfitUSD: opp.EstimatedProfitUSD.StringFixed(4),
					SimProfitUSD:   pfNetProfit.StringFixed(4),
					Pipeline:       "detector",
					SimDurationMs:  pfDuration.Milliseconds(),
				})
				logger.Info("[SONIC-DETECTOR] preflight REJECTED — phantom opportunity",
					logger.String("opp_id", opp.ID),
					logger.String("route", opp.Key),
					logger.String("detector_profit_usd", opp.EstimatedProfitUSD.StringFixed(4)),
					logger.String("fresh_profit_usd", pfNetProfit.StringFixed(4)),
					logger.Int64("preflight_ms", pfDuration.Milliseconds()),
				)
				result.Status = ExecutionStatusCancelled
				result.Error = fmt.Sprintf("preflight rejected: fresh reserves show $%s profit (phantom)", pfNetProfit.StringFixed(4))
				return nil
			}
			logger.Info("[SONIC-DETECTOR] preflight PASSED",
				logger.String("opp_id", opp.ID),
				logger.String("fresh_profit_usd", pfNetProfit.StringFixed(4)),
				logger.Int64("preflight_ms", pfDuration.Milliseconds()),
			)
		}
	}

	params := ArbParamsInput{
		FlashToken:  flashToken,
		FlashAmount: flashAmount,
		Steps:       steps,
		MinProfit:   big.NewInt(0), // sim first
		Deadline:    big.NewInt(time.Now().Add(60 * time.Second).Unix()),
		FlashSource: flashSource.Source,
		FlashPool:   flashSource.FlashPool,
		FlashFeeBps: flashSource.FlashFeeBps,
	}

	// Debug: log exact parameters sent to contract
	{
		stepDetails := make([]string, len(steps))
		for i, step := range steps {
			pidx := step.PoolIndex.Uint64()
			z41 := "1→0"
			if step.ZeroForOne {
				z41 = "0→1"
			}
			pInfo := "?"
			if p, ok := poolsMap[pidx]; ok {
				pInfo = fmt.Sprintf("t0=%s t1=%s type=%d active=%v",
					p.Token0.Hex()[:10], p.Token1.Hex()[:10], p.PoolType, p.Active)
			}
			stepDetails[i] = fmt.Sprintf("step%d: pool=%d %s [%s]", i, pidx, z41, pInfo)
		}
		if len(opp.Path) > 1 {
			logger.Info("[SONIC] Detector opp sim params",
				logger.String("opp_id", opp.ID),
				logger.String("flash_token", params.FlashToken.Hex()),
				logger.String("flash_amount", params.FlashAmount.String()),
				logger.Uint64("flash_source", uint64(params.FlashSource)),
				logger.String("flash_pool", fmt.Sprintf("%v", flashSource.FlashPool)),
				logger.Uint64("block", blockNum),
				logger.String("steps", strings.Join(stepDetails, " | ")),
				logger.String("leg0_pool_addr", opp.Path[0].Pool),
				logger.String("leg0_tokenIn", opp.Path[0].TokenIn),
				logger.String("leg0_tokenOut", opp.Path[0].TokenOut),
				logger.String("leg1_pool_addr", opp.Path[1].Pool),
				logger.String("leg1_tokenIn", opp.Path[1].TokenIn),
				logger.String("leg1_tokenOut", opp.Path[1].TokenOut),
			)
		} else {
			logger.Info("[SONIC] Detector opp sim params",
				logger.String("opp_id", opp.ID),
				logger.String("flash_token", params.FlashToken.Hex()),
				logger.String("flash_amount", params.FlashAmount.String()),
				logger.Uint64("flash_source", uint64(params.FlashSource)),
				logger.String("flash_pool", fmt.Sprintf("%v", flashSource.FlashPool)),
				logger.Uint64("block", blockNum),
				logger.String("steps", strings.Join(stepDetails, " | ")),
				logger.String("leg0_pool_addr", opp.Path[0].Pool),
				logger.String("leg0_tokenIn", opp.Path[0].TokenIn),
				logger.String("leg0_tokenOut", opp.Path[0].TokenOut),
			)
		}
	}

	// eth_call simulation
	simCtx, simCancel := context.WithTimeout(ctx, 2*time.Second)
	simProfit, simErr := s.callExecuteSimulation(simCtx, params, new(big.Int).SetUint64(blockNum))
	simCancel()

	if simErr != nil {
		result.Status = ExecutionStatusReverted
		result.Error = fmt.Sprintf("sim revert: %s", simErr.Error())
		s.totalDetectorSimFail.Add(1)
		s.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "sim_fail",
			Chain:     "sonic",
			Route:     opp.Key,
			ProfitUSD: opp.EstimatedProfitUSD.StringFixed(2),
			Reason:    fmt.Sprintf("detector sim revert: %s", simErr.Error()),
			BlockNum:  blockNum,
			Pipeline:  "detector",
		})
		emitEval(s.onchainEvalCh, OnchainEvalEvent{
			Time:           time.Now().UTC().Format(time.RFC3339Nano),
			Chain:          "sonic",
			Route:          opp.Key,
			Status:         "sim_fail",
			Reason:         simErr.Error(),
			BlockNum:       blockNum,
			GraphProfitUSD: opp.EstimatedProfitUSD.StringFixed(4),
			Pipeline:       "detector",
		})
		logger.Info("[SONIC] Detector opp sim REVERTED",
			logger.String("opp_id", opp.ID),
			logger.String("route", opp.Key),
			logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
			logger.String("error_full", simErr.Error()),
			logger.String("flash_amount", params.FlashAmount.String()),
			logger.Uint64("flash_source", uint64(params.FlashSource)),
		)
		return nil
	}

	if simProfit == nil || simProfit.Sign() <= 0 {
		result.Status = ExecutionStatusCancelled
		result.Error = "sim returned zero profit"
		s.totalDetectorSimFail.Add(1)
		s.monitorEvents.Add(MonitorEvent{
			Time:     time.Now().UTC().Format(time.RFC3339Nano),
			Type:     "sim_fail",
			Chain:    "sonic",
			Route:    opp.Key,
			Reason:   "sim returned zero profit",
			BlockNum: blockNum,
			Pipeline: "detector",
		})
		return nil
	}

	// Set MinProfit = simProfit / 2 (MEV protection)
	minProfit := new(big.Int).Div(simProfit, big.NewInt(2))
	params.MinProfit = minProfit

	g := s.graph.Load()
	sonicOpp := &SonicOpportunity{
		Route:       opp.Key,
		FlashToken:  flashToken,
		FlashAmount: flashAmount,
		Steps:       steps,
		ProfitUSD:   opp.EstimatedProfitUSD,
	}

	txHash, err := s.sendTxFireAndForget(ctx, params, blockNum, sonicOpp, flashSource.Source, g)
	if err != nil {
		result.Status = ExecutionStatusFailed
		result.Error = fmt.Sprintf("TX send failed: %s", err.Error())
		s.monitorEvents.Add(MonitorEvent{
			Time:      time.Now().UTC().Format(time.RFC3339Nano),
			Type:      "exec_revert",
			Chain:     "sonic",
			Route:     opp.Key,
			ProfitUSD: opp.EstimatedProfitUSD.StringFixed(2),
			Reason:    fmt.Sprintf("tx send failed: %s", err.Error()),
			BlockNum:  blockNum,
			Pipeline:  "detector",
		})
		return nil
	}

	s.totalExecuted.Add(1)
	s.totalDetectorExecuted.Add(1)
	result.Status = ExecutionStatusSubmitted
	result.TxHash = txHash.Hex()

	s.monitorEvents.Add(MonitorEvent{
		Time:      time.Now().UTC().Format(time.RFC3339Nano),
		Type:      "tx_sent",
		Chain:     "sonic",
		Route:     opp.Key,
		ProfitUSD: opp.EstimatedProfitUSD.StringFixed(2),
		BlockNum:  blockNum,
		Pipeline:  "detector",
	})
	emitEval(s.onchainEvalCh, OnchainEvalEvent{
		Time:           time.Now().UTC().Format(time.RFC3339Nano),
		Chain:          "sonic",
		Route:          opp.Key,
		Status:         "tx_sent",
		BlockNum:       blockNum,
		GraphProfitUSD: opp.EstimatedProfitUSD.StringFixed(4),
		Pipeline:       "detector",
	})

	logger.Info("[SONIC] Detector opp TX SENT",
		logger.String("opp_id", opp.ID),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("route", opp.Key),
		logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
		logger.String("sim_profit_wei", simProfit.String()),
	)
	return nil
}

// OnchainEvalChan returns the read-only channel of on-chain evaluation events.
func (s *SonicOnchainExecutor) OnchainEvalChan() <-chan OnchainEvalEvent {
	return s.onchainEvalCh
}

//  MONITOR STATS

// GetMonitorStats returns current chain monitoring statistics for the API/WS.
func (s *SonicOnchainExecutor) GetMonitorStats() *ChainMonitorStats {
	g := s.graph.Load()
	routeCount := 0
	var diag map[string]int64
	if g != nil {
		routeCount = g.GetRouteCount()
		diag = g.GetDiagnostics()
	}

	s.poolsMu.RLock()
	totalPools := len(s.pools)
	activePools := 0
	for _, p := range s.pools {
		if p.Active {
			activePools++
		}
	}
	s.poolsMu.RUnlock()

	s.totalProfitMu.Lock()
	profitStr := s.totalProfit.String()
	s.totalProfitMu.Unlock()

	s.blacklistedTokensMu.RLock()
	tempBlCount := len(s.blacklistedTokens)
	s.blacklistedTokensMu.RUnlock()
	permBlCount := s.getPermanentBlacklistCount()

	deactivated := 0
	s.poolExecFailsMu.Lock()
	for _, st := range s.poolExecFails {
		if !st.DeactivatedAt.IsZero() {
			deactivated++
		}
	}
	s.poolExecFailsMu.Unlock()

	timing := s.lastCycleTiming.Load()

	stats := &ChainMonitorStats{
		Chain:          "sonic",
		Enabled:        true,
		BlockNum:       s.lastBlock.Load(),
		Timestamp:      time.Now().UTC().Format(time.RFC3339Nano),
		TotalScans:     s.totalScans.Load(),
		ScanDurationMs: s.lastScanDurationMs.Load(),
		RoutesTotal:    routeCount,
		PoolsActive:    activePools,
		PoolsTotal:     totalPools,
		Rejections:     diag,
		TotalOppsFound: s.totalOpps.Load(),
		TotalExecuted:  s.totalExecuted.Load(),
		TotalReverts:   s.totalReverts.Load(),
		TotalProfit:    profitStr,

		DetectorReceived:        s.totalDetectorReceived.Load(),
		DetectorPreflightReject: s.totalPreflightReject.Load(),
		DetectorSimFail:         s.totalDetectorSimFail.Load(),
		DetectorExecuted:        s.totalDetectorExecuted.Load(),

		RecentEvents: s.monitorEvents.GetAll(),
		Timing:       timing,
		Blacklist: struct {
			TempCount        int `json:"temp_count"`
			PermCount        int `json:"perm_count"`
			DeactivatedPools int `json:"deactivated_pools"`
		}{
			TempCount:        tempBlCount,
			PermCount:        permBlCount,
			DeactivatedPools: deactivated,
		},
	}

	// Mempool stats
	if s.mempoolScanner != nil {
		ms := s.mempoolScanner.GetStats()
		pending, _ := ms["total_pending"].(uint64)
		matched, _ := ms["total_matched"].(uint64)
		scanned, _ := ms["total_scanned"].(uint64)
		stats.Mempool = &MonitorMempoolStats{
			TotalPending: pending,
			TotalMatched: matched,
			TotalScanned: scanned,
		}
	}

	return stats
}

// logPeriodicStats logs a periodic summary (every 200 blocks).
func (s *SonicOnchainExecutor) logPeriodicStats(blockNum uint64) {
	g := s.graph.Load()
	routeCount := 0
	if g != nil {
		routeCount = g.GetRouteCount()
	}

	s.poolsMu.RLock()
	totalPools := len(s.pools)
	activePools := 0
	for _, p := range s.pools {
		if p.Active {
			activePools++
		}
	}
	s.poolsMu.RUnlock()

	s.blacklistedTokensMu.RLock()
	tempBl := len(s.blacklistedTokens)
	s.blacklistedTokensMu.RUnlock()
	permBl := s.getPermanentBlacklistCount()

	s.hourlyRoutesMu.Lock()
	hourlyUnique := len(s.hourlyRoutes)
	if time.Now().After(s.hourlyReset) {
		s.hourlyRoutes = make(map[string]struct{}, 128)
		s.hourlyReset = time.Now().Add(time.Hour)
	}
	s.hourlyRoutesMu.Unlock()

	s.persistentReservesMu.RLock()
	persistentSize := len(s.persistentReserves)
	s.persistentReservesMu.RUnlock()

	logger.Info("[SONIC] [STATS] periodic summary",
		logger.Uint64("block", blockNum),
		logger.Int("total_pools", totalPools),
		logger.Int("active_pools", activePools),
		logger.Int("graph_routes", routeCount),
		logger.Int("persistent_reserves", persistentSize),
		logger.Int("temp_blacklist", tempBl),
		logger.Int("perm_blacklist", permBl),
		logger.Int("hourly_unique_routes", hourlyUnique),
		logger.Uint64("total_scans", s.totalScans.Load()),
		logger.Uint64("total_opps", s.totalOpps.Load()),
		logger.Uint64("total_executed", s.totalExecuted.Load()),
		logger.Uint64("total_reverts", s.totalReverts.Load()),
		logger.Uint64("preflight_pass", s.totalPreflightPass.Load()),
		logger.Uint64("preflight_reject", s.totalPreflightReject.Load()),
	)
}

//  TRACK GAS FAILURE — escalate to permanent blacklist after threshold

func (s *SonicOnchainExecutor) trackGasFailure(opp *SonicOpportunity, errMsg string) {
	// Node infrastructure errors (pruned state, RPC issues) are NOT token problems
	lower := strings.ToLower(errMsg)
	if strings.Contains(lower, "missing trie node") || strings.Contains(lower, "trie node") {
		return
	}
	routeTokens := s.getRouteTokens(opp)
	for _, tok := range routeTokens {
		s.gasFailCountMu.Lock()
		s.gasFailCount[tok]++
		count := s.gasFailCount[tok]
		s.gasFailCountMu.Unlock()

		if count >= sonicPermanentBlacklistThreshold {
			s.addToPermanentBlacklist(tok, fmt.Sprintf("gas_fail x%d: %s", count, errMsg))
			s.blacklistToken(tok)
			logger.Warn("[SONIC] Token permanently blacklisted (gas failures)",
				logger.String("token", tok.Hex()),
				logger.Int("failures", count),
			)
		}
	}
}

//  GETTERS (used by app.go wiring)

// GetStats returns executor statistics as a map.
func (s *SonicOnchainExecutor) GetStats() map[string]interface{} {
	s.totalProfitMu.Lock()
	profitStr := s.totalProfit.String()
	s.totalProfitMu.Unlock()

	g := s.graph.Load()
	routeCount := 0
	if g != nil {
		routeCount = g.GetRouteCount()
	}

	return map[string]interface{}{
		"chain":          "sonic",
		"running":        s.running.Load(),
		"last_block":     s.lastBlock.Load(),
		"total_scans":    s.totalScans.Load(),
		"total_opps":     s.totalOpps.Load(),
		"total_executed": s.totalExecuted.Load(),
		"total_reverts":  s.totalReverts.Load(),
		"total_profit":   profitStr,
		"routes":         routeCount,
	}
}

// GetPools returns a copy of the current pool list.
func (s *SonicOnchainExecutor) GetPools() []OnchainPoolInfo {
	s.poolsMu.RLock()
	defer s.poolsMu.RUnlock()
	result := make([]OnchainPoolInfo, len(s.pools))
	copy(result, s.pools)
	return result
}

//  FACTORY APPROVAL — register V3/Algebra factories on contract at startup

// sonicRequiredV3Factories lists all V3/Algebra factories whose pools may appear as swap hops.
// Every V3 swap() triggers uniswapV3SwapCallback → _verifyV3Callback → approvedV3Factories.
// Every Algebra swap() triggers algebraSwapCallback → _verifyV3Callback → approvedV3Factories.
// If factory not approved → revert InvalidCallbackCaller().
var sonicRequiredV3Factories = []struct {
	Name    string
	Address common.Address
}{
	{"SpookySwap V3", common.HexToAddress("0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad")},
	{"Shadow CL", common.HexToAddress("0xcD2d0637c94fe77C2896BbCBB174cefFb08DE6d7")},
	{"SwapX (Algebra)", common.HexToAddress("0x8121a3F8c4176E9765deEa0B95FA2BDfD3016794")},
}

// ensureSonicFactoriesApproved checks and adds all required V3/Algebra factories to the contract.
// Called at startup to prevent reverts from _verifyV3Callback.
func (s *SonicOnchainExecutor) ensureSonicFactoriesApproved() {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()

	for _, f := range sonicRequiredV3Factories {
		// Check if already approved
		approved, err := s.isFactoryApproved(ctx, f.Address)
		if err != nil {
			logger.Warn("[SONIC] Failed to check V3 factory approval",
				logger.String("factory", f.Name),
				logger.Err(err),
			)
			continue
		}
		if approved {
			logger.Debug("[SONIC] V3 factory already approved",
				logger.String("factory", f.Name),
				logger.String("address", f.Address.Hex()),
			)
			continue
		}
		logger.Info("[SONIC] Adding V3 factory to contract",
			logger.String("factory", f.Name),
			logger.String("address", f.Address.Hex()),
		)
		if err := s.sendFactoryApproval(ctx, f.Address); err != nil {
			logger.Error("[SONIC] Failed to add V3 factory",
				logger.String("factory", f.Name),
				logger.Err(err),
			)
		} else {
			logger.Info("[SONIC] V3 factory added successfully",
				logger.String("factory", f.Name),
			)
		}
	}
}

// isFactoryApproved checks if a factory is already approved on the Sonic contract.
func (s *SonicOnchainExecutor) isFactoryApproved(ctx context.Context, factory common.Address) (bool, error) {
	data, err := s.contractABI.Pack("approvedV3Factories", factory)
	if err != nil {
		return false, fmt.Errorf("pack approvedV3Factories: %w", err)
	}

	result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &s.contractAddr,
		Data: data,
	})
	if err != nil {
		return false, fmt.Errorf("call approvedV3Factories: %w", err)
	}

	outputs, err := s.contractABI.Unpack("approvedV3Factories", result)
	if err != nil {
		return false, fmt.Errorf("unpack approvedV3Factories: %w", err)
	}

	if len(outputs) == 0 {
		return false, fmt.Errorf("approvedV3Factories returned no outputs")
	}

	approved, ok := outputs[0].(bool)
	if !ok {
		return false, fmt.Errorf("approvedV3Factories type assertion failed: got %T", outputs[0])
	}

	return approved, nil
}

// sendFactoryApproval sends an addV3Factory transaction on Sonic.
func (s *SonicOnchainExecutor) sendFactoryApproval(ctx context.Context, factory common.Address) error {
	data, err := s.contractABI.Pack("addV3Factory", factory)
	if err != nil {
		return fmt.Errorf("pack addV3Factory: %w", err)
	}

	wallet := s.evmClient.GetWallet()
	if wallet == nil {
		return fmt.Errorf("sonic wallet not available")
	}

	nonce, err := s.getLocalNonce(ctx)
	if err != nil {
		return fmt.Errorf("get nonce: %w", err)
	}

	// Use EIP-1559 on Sonic
	baseFee := big.NewInt(1_000_000_000)   // 1 gwei fallback (Sonic typical gas price)
	gasTipCap := big.NewInt(1_000_000_000) // 1 gwei — admin tx
	gasFeeCap := new(big.Int).Add(new(big.Int).Mul(baseFee, big.NewInt(2)), gasTipCap)

	chainID := s.evmClient.GetChainID()

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       100_000, // simple storage write
		To:        &s.contractAddr,
		Value:     big.NewInt(0),
		Data:      data,
	})

	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		return fmt.Errorf("sign tx: %w", err)
	}

	txHash, err := s.evmClient.SendTransaction(ctx, signedTx)
	if err != nil {
		return fmt.Errorf("send tx: %w", err)
	}

	s.incrementLocalNonce()

	logger.Info("[SONIC] Factory approval TX sent",
		logger.String("factory", factory.Hex()),
		logger.String("tx_hash", txHash.Hex()),
	)

	// Wait for receipt
	receipt, err := s.evmClient.WaitForReceipt(ctx, txHash, 15*time.Second)
	if err != nil {
		return fmt.Errorf("wait for receipt: %w", err)
	}

	if receipt.Status == 0 {
		return fmt.Errorf("tx reverted (status=0), tx_hash=%s", txHash.Hex())
	}

	return nil
}

// IsReady returns true when the executor has pools loaded and can process opportunities.
func (s *SonicOnchainExecutor) IsReady() bool {
	s.poolsMu.RLock()
	n := len(s.pools)
	s.poolsMu.RUnlock()
	return n > 0
}
