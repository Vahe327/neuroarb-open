package executor

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"neuroarb/internal/benchmark"
	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/config"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

//  BASE ON-CHAIN EXECUTOR
//
//  Same architecture as ArbitrumOnchainExecutor but for Base chain (OP Stack L2).
//  Base: 2sec blocks, Flashblocks 200ms, FCFS ordering, no mempool.
//  Reuses ArbitrumFlashBotABI (generic EVM contract).

// BaseOnchainExecutor handles on-chain arbitrage on Base.
type BaseOnchainExecutor struct {
	executor  *Executor
	evmClient *evm.EVMClient

	contractAddr  common.Address
	balancerVault common.Address

	contractABI abi.ABI

	pools   []OnchainPoolInfo
	poolsMu sync.RWMutex

	reserves   []OnchainReserveData
	reservesMu sync.RWMutex
	lastBlock  atomic.Uint64

	// atomic.Pointer for concurrent access from SetGraph/blockLoop/scanAndExecute
	graph           atomic.Pointer[BaseGraph]
	benchTracker    atomic.Pointer[benchmark.Tracker]
	liquidityFilter atomic.Pointer[LiquidityFilter]

	scanPoolsMax      int
	minProfitAfterGas decimal.Decimal
	maxFlashAmountUSD decimal.Decimal
	optimalIterations int
	maxGasPrice       *big.Int

	// OPT-2: Event-based reserve cache
	eventCache      map[uint64]*CachedReserve
	eventCacheMu    sync.RWMutex
	poolAddrToIndex map[common.Address]uint64
	poolAddrIndexMu sync.RWMutex

	// Flashblocks client (200ms sub-block streaming for Base L2)
	flashblocksClient *FlashblocksClient
	flashblocksWS     string // WebSocket URL for raw flashblocks stream

	// Gas limit cache: keyed by route signature (pool indexes + directions),
	// avoids repeated estimateGas RPC calls for the same route type.
	gasCache   map[string]gasLimitCacheEntry
	gasCacheMu sync.RWMutex

	// Atomic flag to prevent overlapping scan cycles.
	// If a scan takes longer than the block interval, the next block's scan is skipped.
	scanInProgress atomic.Int32

	totalScans    atomic.Uint64
	totalOpps     atomic.Uint64
	totalExecuted atomic.Uint64
	totalProfit   *big.Int // *big.Int avoids int64 overflow at ~9.2 ETH
	totalProfitMu sync.Mutex
	lastScanTime  atomic.Int64

	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool
}

// NewBaseOnchainExecutor creates a new on-chain executor for Base.
func NewBaseOnchainExecutor(
	executor *Executor,
	contractAddr string,
	cfg *config.Config,
) (*BaseOnchainExecutor, error) {
	if contractAddr == "" {
		return nil, fmt.Errorf("base flash bot contract address is empty")
	}

	if !common.IsHexAddress(contractAddr) {
		return nil, fmt.Errorf("invalid base flash bot contract address: %s", contractAddr)
	}

	evmClient, ok := executor.evmClients["base"]
	if !ok || evmClient == nil {
		return nil, fmt.Errorf("base EVM client not available in executor")
	}

	parsedABI, err := abi.JSON(strings.NewReader(ArbitrumFlashBotABI))
	if err != nil {
		return nil, fmt.Errorf("parse FlashBot ABI for Base: %w", err)
	}

	scanPoolsMax := 400
	minProfitAfterGas := decimal.NewFromFloat(0.50)
	maxFlashAmountUSD := decimal.NewFromInt(1000000)
	optimalIterations := 20
	// Use per-chain maxGasPrice. Base L2 has ~0.001-0.01 gwei gas,
	// global 100 Gwei would accept absurdly expensive transactions.
	maxGasPrice := new(big.Int).SetUint64(cfg.Executor.GetMaxGasPriceForChain("base"))

	// Read Flashblocks WS URL from Base chain config
	var flashblocksWS string
	if baseCfg, ok := cfg.Chains.GetEVMChainConfig("base"); ok {
		flashblocksWS = baseCfg.RPC.FlashblocksWS
	}

	a := &BaseOnchainExecutor{
		executor:          executor,
		evmClient:         evmClient,
		contractAddr:      common.HexToAddress(contractAddr),
		balancerVault:     common.HexToAddress("0xBA12222222228d8Ba445958a75a0704d566BF2C8"),
		contractABI:       parsedABI,
		pools:             make([]OnchainPoolInfo, 0),
		reserves:          make([]OnchainReserveData, 0),
		eventCache:        make(map[uint64]*CachedReserve, 4096),
		poolAddrToIndex:   make(map[common.Address]uint64),
		gasCache:          make(map[string]gasLimitCacheEntry, 256),
		totalProfit:       new(big.Int), // init to 0
		flashblocksWS:     flashblocksWS,
		scanPoolsMax:      scanPoolsMax,
		minProfitAfterGas: minProfitAfterGas,
		maxFlashAmountUSD: maxFlashAmountUSD,
		optimalIterations: optimalIterations,
		maxGasPrice:       maxGasPrice,
	}

	logger.Info("BaseOnchainExecutor created",
		logger.String("contract", contractAddr),
		logger.String("balancer_vault", a.balancerVault.Hex()),
		logger.Int("scan_pools_max", scanPoolsMax),
		logger.String("min_profit_after_gas", minProfitAfterGas.String()),
		logger.String("flashblocks_ws", flashblocksWS),
	)

	return a, nil
}

func (a *BaseOnchainExecutor) Start() error {
	// Use CompareAndSwap to atomically check-and-set, eliminating the
	// TOCTOU race where two goroutines both see running==false, both proceed to
	// create contexts and start goroutines, causing double-start.
	if !a.running.CompareAndSwap(false, true) {
		return fmt.Errorf("base on-chain executor already running")
	}

	a.ctx, a.cancel = context.WithCancel(context.Background())

	if a.flashblocksWS != "" {
		// Flashblocks mode: 200ms sub-block streaming
		a.flashblocksClient = NewFlashblocksClient(a.flashblocksWS)

		// Wire callbacks: reserve updates from Flashblock logs → eventCache
		a.flashblocksClient.SetReserveUpdateCallback(func(poolAddr common.Address, reserve0, reserve1 *big.Int, blockNumber uint64) {
			a.poolAddrIndexMu.RLock()
			poolIndex, ok := a.poolAddrToIndex[poolAddr]
			a.poolAddrIndexMu.RUnlock()
			if !ok {
				return
			}
			// MERGE with existing entry to preserve SqrtPriceX96/Liquidity/Tick from V3 Swap events
			a.eventCacheMu.Lock()
			if existing, ok := a.eventCache[poolIndex]; ok {
				existing.Data.Reserve0 = reserve0
				existing.Data.Reserve1 = reserve1
				existing.Data.Success = true
				existing.BlockNumber = blockNumber
				existing.UpdatedAt = time.Now()
			} else {
				a.eventCache[poolIndex] = &CachedReserve{
					Data: OnchainReserveData{
						PoolIndex: poolIndex,
						Success:   true,
						Reserve0:  reserve0,
						Reserve1:  reserve1,
					},
					BlockNumber: blockNumber,
					UpdatedAt:   time.Now(),
				}
			}
			a.eventCacheMu.Unlock()
		})

		a.flashblocksClient.SetV3SwapUpdateCallback(func(poolAddr common.Address, sqrtPriceX96, liquidity *big.Int, tick int32, blockNumber uint64) {
			a.poolAddrIndexMu.RLock()
			poolIndex, ok := a.poolAddrToIndex[poolAddr]
			a.poolAddrIndexMu.RUnlock()
			if !ok {
				return
			}
			// MERGE with existing entry to preserve Reserve0/Reserve1 from Sync events
			a.eventCacheMu.Lock()
			if existing, ok := a.eventCache[poolIndex]; ok {
				existing.Data.SqrtPriceX96 = sqrtPriceX96
				existing.Data.Liquidity = liquidity
				existing.Data.Tick = tick
				existing.Data.Success = true
				existing.BlockNumber = blockNumber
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
					BlockNumber: blockNumber,
					UpdatedAt:   time.Now(),
				}
			}
			a.eventCacheMu.Unlock()
		})

		// Wire flashblock callback → trigger scan every 200ms
		a.flashblocksClient.SetFlashblockCallback(func(blockNumber uint64, flashIndex int) {
			// Top-level recover prevents a panic anywhere in the callback
			// from killing the entire flashblocks WebSocket connection permanently.
			defer func() {
				if r := recover(); r != nil {
					logger.Error("flashblocks callback panic",
						logger.Any("recover", r),
						logger.Uint64("block", blockNumber),
						logger.Int("flash_index", flashIndex),
						logger.String("stack", fmt.Sprintf("%v", r)),
					)
				}
			}()

			// Strictly older block: skip entirely (prevents processing old blocks with newer flashIndex)
			if blockNumber < a.lastBlock.Load() {
				return
			}
			// Same block: skip if already processed this or later flash index
			if blockNumber == a.lastBlock.Load() && flashIndex <= int(a.lastFlashIndex()) {
				return
			}

			// Store lastBlock BEFORE scanAndExecute to prevent duplicate execution on panic
			a.lastBlock.Store(blockNumber)

			scanStart := time.Now()
			func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Error("panic in Base flashblock scanAndExecute",
							logger.Uint64("block", blockNumber),
							logger.Int("flash_index", flashIndex),
							logger.Any("recover", r),
						)
					}
				}()
				if scanErr := a.scanAndExecute(a.ctx, blockNumber); scanErr != nil {
					logger.Debug("Base flashblock scan error",
						logger.Uint64("block", blockNumber),
						logger.Int("flash_index", flashIndex),
						logger.Err(scanErr),
					)
				}
			}()
			scanDuration := time.Since(scanStart)

			a.lastScanTime.Store(time.Now().UnixNano())
			a.totalScans.Add(1)

			metrics.Get().ScanLatency.WithLabelValues("base_flashblocks").Observe(scanDuration.Seconds())
		})

		a.flashblocksClient.Start()

		logger.Info("Base on-chain executor started (FLASHBLOCKS MODE — 200ms scans)",
			logger.String("contract", a.contractAddr.Hex()),
			logger.String("flashblocks_ws", a.flashblocksWS),
		)
	} else {
		// Standard mode: newHeads subscription (2s blocks)
		a.wg.Add(2)
		go a.blockLoop()
		go a.startReserveEventSubscription()

		logger.Info("Base on-chain executor started (standard block mode — 2s)",
			logger.String("contract", a.contractAddr.Hex()),
		)
	}

	// Start liquidity filter if configured
	if lf := a.liquidityFilter.Load(); lf != nil {
		lf.Start()
	}

	return nil
}

// lastFlashIndex returns the last processed flash index from the Flashblocks client.
func (a *BaseOnchainExecutor) lastFlashIndex() int64 {
	if a.flashblocksClient != nil {
		return a.flashblocksClient.lastFlashIndex.Load()
	}
	return -1
}

func (a *BaseOnchainExecutor) Stop() {
	if !a.running.Load() {
		return
	}

	logger.Info("Stopping Base on-chain executor")

	// Correct shutdown order to prevent panics:
	// 1. Signal no new work accepted
	a.running.Store(false)

	// 2. Stop liquidity filter (no new queries)
	if lf := a.liquidityFilter.Load(); lf != nil {
		lf.Stop()
	}

	// 3. Stop Flashblocks client FIRST — this stops the callback from being called,
	//    preventing new scanAndExecute invocations. The callback uses a.ctx internally,
	//    so the context must still be valid when Stop() drains in-flight callbacks.
	if a.flashblocksClient != nil {
		a.flashblocksClient.Stop()
	}

	// 4. Cancel context AFTER flashblocks is fully stopped — goroutines using a.ctx
	//    (blockLoop, startReserveEventSubscription) will exit cleanly.
	a.cancel()

	// 5. Wait for all goroutines to finish
	a.wg.Wait()

	logger.Info("Base on-chain executor stopped",
		logger.Uint64("total_scans", a.totalScans.Load()),
		logger.Uint64("total_opportunities", a.totalOpps.Load()),
		logger.Uint64("total_executed", a.totalExecuted.Load()),
	)
}

func (a *BaseOnchainExecutor) GetContractABI() (abi.ABI, error) {
	return a.contractABI, nil
}

func (a *BaseOnchainExecutor) GetStats() map[string]interface{} {
	// Use defer Unlock for panic safety.
	a.totalProfitMu.Lock()
	defer a.totalProfitMu.Unlock()
	profitStr := a.totalProfit.String()

	stats := map[string]interface{}{
		"running":          a.running.Load(),
		"last_block":       a.lastBlock.Load(),
		"total_scans":      a.totalScans.Load(),
		"total_opps":       a.totalOpps.Load(),
		"total_executed":   a.totalExecuted.Load(),
		"total_profit":     profitStr,
		"last_scan_time":   time.Unix(0, a.lastScanTime.Load()).Format(time.RFC3339),
		"pools_registered": a.poolCount(),
		"flashblocks_mode": a.flashblocksClient != nil,
	}
	if a.flashblocksClient != nil {
		for k, v := range a.flashblocksClient.GetStats() {
			stats["fb_"+k] = v
		}
	}
	return stats
}

func (a *BaseOnchainExecutor) poolCount() int {
	a.poolsMu.RLock()
	defer a.poolsMu.RUnlock()
	return len(a.pools)
}

func (a *BaseOnchainExecutor) SetPools(pools []OnchainPoolInfo) {
	a.poolsMu.Lock()
	a.pools = pools
	a.poolsMu.Unlock()

	a.buildPoolAddressIndex()

	logger.Info("Base on-chain pool registry updated",
		logger.Int("pool_count", len(pools)),
	)
}

func (a *BaseOnchainExecutor) buildPoolAddressIndex() {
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

	logger.Info("Base: built pool address index for event cache",
		logger.Int("indexed_pools", len(index)),
	)
}

// Use atomic.Pointer.Store for thread-safe writes.
func (a *BaseOnchainExecutor) SetGraph(graph *BaseGraph) {
	a.graph.Store(graph)
}

func (a *BaseOnchainExecutor) SetBenchmarkTracker(t *benchmark.Tracker) {
	a.benchTracker.Store(t)
}

func (a *BaseOnchainExecutor) SetLiquidityFilter(f *LiquidityFilter) {
	a.liquidityFilter.Store(f)
}

// SetPoolActive sets the Active flag for a pool by index (thread-safe).
// Used by LiquidityFilter to deactivate/reactivate pools.
func (a *BaseOnchainExecutor) SetPoolActive(index uint64, active bool) {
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
func (a *BaseOnchainExecutor) CallScanReserves(ctx context.Context, indices []uint64) ([]OnchainReserveData, error) {
	return a.callScanReserves(ctx, indices)
}

// GetNativePriceUSD returns ETH price in USD from state manager.
func (a *BaseOnchainExecutor) GetNativePriceUSD() decimal.Decimal {
	if a.executor != nil && a.executor.state != nil {
		if price, ok := a.executor.state.GetNativeTokenPrice("base"); ok && !price.IsZero() {
			return price
		}
	}
	return decimal.Zero // caller must handle: zero means price unavailable
}

// blockLoop subscribes to new block headers on Base.
func (a *BaseOnchainExecutor) blockLoop() {
	defer a.wg.Done()
	// Recover from panics to prevent goroutine leak / silent crash
	defer func() {
		if r := recover(); r != nil {
			logger.Error("panic in Base blockLoop goroutine", logger.Any("recover", r))
		}
	}()

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for a.running.Load() {
		err := a.runBlockSubscription()
		if err == nil {
			return
		}
		if !a.running.Load() {
			return
		}

		logger.Warn("Base block subscription error, reconnecting",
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

func (a *BaseOnchainExecutor) runBlockSubscription() error {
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

	logger.Info("Base newHeads subscription active")

	for {
		select {
		case <-a.ctx.Done():
			return nil
		case err := <-sub.Err():
			if err != nil {
				return fmt.Errorf("subscription error: %w", err)
			}
			return fmt.Errorf("subscription closed unexpectedly")
		case header := <-headerCh:
			if header == nil {
				continue
			}

			blockNum := header.Number.Uint64()
			if blockNum <= a.lastBlock.Load() {
				continue
			}

			if header.BaseFee != nil && a.maxGasPrice.Sign() > 0 {
				if header.BaseFee.Cmp(a.maxGasPrice) > 0 {
					a.lastBlock.Store(blockNum)
					continue
				}
			}

			// Store lastBlock BEFORE scanAndExecute to prevent
			// duplicate execution if scanAndExecute panics and block is re-processed.
			a.lastBlock.Store(blockNum)

			scanStart := time.Now()
			func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Error("panic in Base scanAndExecute",
							logger.Uint64("block", blockNum),
							logger.Any("recover", r),
						)
					}
				}()
				if scanErr := a.scanAndExecute(a.ctx, blockNum); scanErr != nil {
					logger.Debug("Base scan+execute error",
						logger.Uint64("block", blockNum),
						logger.Err(scanErr),
					)
				}
			}()
			scanDuration := time.Since(scanStart)

			a.lastScanTime.Store(time.Now().UnixNano())
			a.totalScans.Add(1)

			metrics.Get().ScanLatency.WithLabelValues("base").Observe(scanDuration.Seconds())

			logger.Debug("Base block processed",
				logger.Uint64("block", blockNum),
				logger.String("scan_time", scanDuration.String()),
			)
		}
	}
}

// scanAndExecute reads reserves, finds opportunities, and executes on Base.
func (a *BaseOnchainExecutor) scanAndExecute(ctx context.Context, blockNum uint64) error {
	// Prevent overlapping scan cycles. If a previous scan is still running
	// (e.g., RPC took longer than 2s block interval), skip this block's scan.
	if !a.scanInProgress.CompareAndSwap(0, 1) {
		logger.Debug("Base scan cycle skipped: previous scan still in progress",
			logger.Uint64("block", blockNum),
		)
		return nil
	}
	defer a.scanInProgress.Store(0)

	var bm benchmark.CycleMeasurement
	bm.Source = "dex_dex_base"
	bm.BlockNumber = blockNum
	bm.BlockReceived = time.Now()
	defer func() {
		if bt := a.benchTracker.Load(); bt != nil {
			bt.Record(bm)
		}
	}()

	a.poolsMu.RLock()
	activeIndices := make([]uint64, 0, len(a.pools))
	for _, p := range a.pools {
		if p.Active {
			activeIndices = append(activeIndices, p.Index)
		}
	}
	a.poolsMu.RUnlock()

	if len(activeIndices) == 0 {
		return fmt.Errorf("no active pools registered for Base block %d", blockNum)
	}

	bm.ScanStart = time.Now()

	// Hybrid: event cache + stale scan
	a.eventCacheMu.RLock()
	cachedReserves := make(map[uint64]OnchainReserveData, len(a.eventCache))
	staleIndices := make([]uint64, 0, len(activeIndices))
	for _, idx := range activeIndices {
		cached, ok := a.eventCache[idx]
		if ok && cached.BlockNumber+1 >= blockNum {
			cachedReserves[idx] = cached.Data
		} else {
			staleIndices = append(staleIndices, idx)
		}
	}
	a.eventCacheMu.RUnlock()

	var scannedReserves []OnchainReserveData
	if len(staleIndices) > 0 {
		numChunks := (len(staleIndices) + a.scanPoolsMax - 1) / a.scanPoolsMax
		results := make([][]OnchainReserveData, numChunks)

		// Use a single 500ms timeout for the entire stale reserve scan.
		scanCtx, scanCancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer scanCancel()
		g, gCtx := errgroup.WithContext(scanCtx)
		g.SetLimit(8)

		for i := 0; i < numChunks; i++ {
			chunkIdx := i
			start := chunkIdx * a.scanPoolsMax
			end := start + a.scanPoolsMax
			if end > len(staleIndices) {
				end = len(staleIndices)
			}
			chunk := staleIndices[start:end]

			g.Go(func() error {
				// Use gCtx directly (inherits 500ms timeout), no nested timeout
				reserves, err := a.callScanReserves(gCtx, chunk)
				if err != nil {
					return fmt.Errorf("scan reserves chunk %d: %w", chunkIdx, err)
				}
				results[chunkIdx] = reserves
				return nil
			})
		}

		if err := g.Wait(); err != nil {
			if len(cachedReserves) > 0 {
				logger.Warn("Base stale reserve scan failed, using cache only",
					logger.Uint64("block", blockNum),
					logger.Err(err),
				)
			} else {
				return fmt.Errorf("scan reserves Base block %d: %w", blockNum, err)
			}
		} else {
			for _, r := range results {
				scannedReserves = append(scannedReserves, r...)
			}
		}
	}

	allReserves := make([]OnchainReserveData, 0, len(cachedReserves)+len(scannedReserves))
	for _, idx := range activeIndices {
		if data, ok := cachedReserves[idx]; ok {
			allReserves = append(allReserves, data)
		}
	}
	allReserves = append(allReserves, scannedReserves...)

	bm.ScanEnd = time.Now()
	bm.ScanPools = len(allReserves)
	bm.CacheHits = len(cachedReserves)
	bm.RPCScanned = len(scannedReserves)

	// Evict stale event cache entries (older than 5 blocks) to prevent unbounded growth
	if blockNum > 5 {
		a.eventCacheMu.Lock()
		threshold := blockNum - 5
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

	a.reservesMu.Lock()
	a.reserves = allReserves
	a.reservesMu.Unlock()

	// Load graph via atomic pointer
	currentGraph := a.graph.Load()
	if currentGraph == nil {
		return fmt.Errorf("base graph not initialized for block %d", blockNum)
	}

	a.reservesMu.RLock()
	reservesMap := make(map[uint64]*OnchainReserveData, len(a.reserves))
	for i := range a.reserves {
		res := a.reserves[i]
		reservesMap[res.PoolIndex] = &res
	}
	a.reservesMu.RUnlock()

	a.poolsMu.RLock()
	poolsMap := make(map[uint64]*OnchainPoolInfo, len(a.pools))
	for i := range a.pools {
		p := a.pools[i]
		poolsMap[p.Index] = &p
	}
	a.poolsMu.RUnlock()

	bm.RouteStart = time.Now()

	ethPriceUSD := decimal.Zero
	if a.executor != nil && a.executor.state != nil {
		if price, ok := a.executor.state.GetNativeTokenPrice("base"); ok && !price.IsZero() {
			ethPriceUSD = price
		}
	}
	if ethPriceUSD.IsZero() {
		logger.Warn("Base: ETH price unavailable from all sources, skipping scan cycle",
			logger.Uint64("block", blockNum),
		)
		return nil
	}

	// Get real base fee from latest block for accurate gas estimation.
	// Try from prefetch if available; otherwise query the node.
	baseFeeWei := decimal.Zero
	baseFeeCtx, baseFeeCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	if bf, bfErr := a.evmClient.GetBaseFee(baseFeeCtx); bfErr == nil && bf != nil {
		baseFeeWei = decimal.NewFromBigInt(bf, 0)
	}
	baseFeeCancel()

	opp := currentGraph.FindBestOpportunity(
		reservesMap,
		poolsMap,
		a.minProfitAfterGas,
		ethPriceUSD,
		a.maxFlashAmountUSD,
		a.optimalIterations,
		baseFeeWei,
	)

	bm.RouteEnd = time.Now()
	bm.RoutesChecked = currentGraph.GetRouteCount()
	if opp != nil {
		bm.ProfitableFound = 1
	}

	if opp == nil {
		return nil
	}

	a.totalOpps.Add(1)

	if opp.ProfitUSD.LessThan(a.minProfitAfterGas) {
		return nil
	}

	// Build ArbParams early — needed for parallel estimateGas.
	// FlashSource = UniswapV2 (BaseSwap V2) for Base — Balancer V2 is NOT deployed on Base.
	params := ArbParamsInput{
		FlashToken:  opp.FlashToken,
		FlashAmount: opp.FlashAmount,
		Steps:       opp.Steps,
		MinProfit: new(big.Int).Div(
			new(big.Int).Mul(opp.ExpectedProfit, big.NewInt(80)),
			big.NewInt(100),
		),
		Deadline:    big.NewInt(time.Now().Add(30 * time.Second).Unix()),
		FlashSource: 2, // FlashSourceUniswapV2 = BaseSwap V2 (Balancer V2 NOT on Base)
	}

	// Check gas cache for this route — if hit, skip parallel estimateGas.
	routeKey := routeSignature(opp.Steps)
	gasCacheHit := false
	if routeKey != "" {
		a.gasCacheMu.RLock()
		if entry, ok := a.gasCache[routeKey]; ok && time.Since(entry.updatedAt) < gasLimitCacheTTL {
			gasCacheHit = true
			_ = entry // value used via cache lookup in sendExecuteWithPrefetch
		}
		a.gasCacheMu.RUnlock()
	}

	// Run prefetch + estimateGas IN PARALLEL (no on-chain simulation — skipped for speed).
	// executeWithoutCheck relies on per-step amountOutMin + minProfit in flash callback.
	bm.SimStart = time.Now()
	bm.SimEnd = time.Now()
	bm.SimOK = true // simulation skipped — trust off-chain ternary search
	bm.PrefetchStart = time.Now()

	var prep *executionPrep
	var parallelGasLimit uint64
	var parallelGasErr error

	parallelTasks := 1 // prefetch
	if !gasCacheHit {
		parallelTasks = 2 // + estimateGas
	}
	var prefetchWg sync.WaitGroup
	prefetchWg.Add(parallelTasks)

	// 1. Prefetch nonce, gas price, base fee
	go func() {
		defer prefetchWg.Done()
		prep = a.prefetchExecutionData(ctx)
	}()

	// 2. Parallel estimateGas (only on cache miss)
	if !gasCacheHit {
		go func() {
			defer prefetchWg.Done()
			gasLimit, gasErr := a.estimateGasForParams(ctx, params)
			parallelGasLimit = gasLimit
			parallelGasErr = gasErr
		}()
	}

	prefetchWg.Wait()
	bm.PrefetchEnd = time.Now()

	logger.Info("Base opportunity found, executing (no sim)",
		logger.Uint64("block", blockNum),
		logger.String("route", opp.Route),
		logger.String("profit_usd", opp.ProfitUSD.String()),
		logger.String("expected_profit_wei", opp.ExpectedProfit.String()),
		logger.Int("steps", len(opp.Steps)),
		logger.Bool("gas_cache_hit", gasCacheHit),
	)

	// Store parallel estimate in cache for sendExecuteWithPrefetch
	if !gasCacheHit && parallelGasErr == nil && parallelGasLimit > 0 {
		a.gasCacheMu.Lock()
		a.gasCache[routeKey] = gasLimitCacheEntry{
			gasLimit:  parallelGasLimit,
			updatedAt: time.Now(),
		}
		a.gasCacheMu.Unlock()
	}

	bm.TxBuildStart = time.Now()
	bm.TxBuildEnd = time.Now()

	bm.TxSendStart = time.Now()
	execCtx, execCancel := context.WithTimeout(ctx, 30*time.Second)
	txHash, profit, execErr := a.sendExecuteWithPrefetch(execCtx, params, prep)
	execCancel()
	bm.TxSendEnd = time.Now()

	if execErr != nil {
		logger.Error("Base execution failed",
			logger.Uint64("block", blockNum),
			logger.String("route", opp.Route),
			logger.Err(execErr),
		)
		metrics.Get().ExecutionsFailed.WithLabelValues("base", "onchain_revert").Inc()
		return nil
	}

	bm.TxHash = txHash.Hex()
	bm.TxSuccess = true
	bm.TxConfirmed = time.Now()

	a.totalExecuted.Add(1)
	// Use *big.Int.Add instead of atomic.Int64 to avoid overflow at ~9.2 ETH
	if profit != nil {
		a.totalProfitMu.Lock()
		a.totalProfit.Add(a.totalProfit, profit)
		a.totalProfitMu.Unlock()
	}

	logger.Info("Base execution SUCCESS",
		logger.Uint64("block", blockNum),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("profit_wei", bigIntToString(profit)),
		logger.String("profit_usd", opp.ProfitUSD.String()),
		logger.String("route", opp.Route),
	)

	metrics.Get().ExecutionsSuccessful.WithLabelValues("base").Inc()

	a.notifyBrainOfTrade(opp, txHash, profit, blockNum)

	// Publish ExecutionResult to the executor's resultChan so the WS server
	// broadcasts it as a "trade_update" to the frontend.
	a.publishExecutionResult(opp, txHash, profit, blockNum)

	return nil
}

// callContractLocal routes eth_call to the local node with pending state (Flashblocks)
// or falls back to standard CallContract for non-Flashblocks mode.
func (a *BaseOnchainExecutor) callContractLocal(ctx context.Context, msg ethereum.CallMsg) ([]byte, error) {
	if a.flashblocksClient != nil {
		return a.evmClient.CallContractPending(ctx, msg)
	}
	return a.evmClient.CallContract(ctx, msg)
}

// callScanReserves performs a free eth_call to scanReserves on Base.
func (a *BaseOnchainExecutor) callScanReserves(ctx context.Context, indices []uint64) ([]OnchainReserveData, error) {
	if len(indices) == 0 {
		return nil, nil
	}

	// Cap batch size to prevent oversized RPC calls that hit gas/data limits.
	// If caller passes more than maxBatchSize indices, split into sub-batches.
	const maxBatchSize = 50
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

	result, err := a.callContractLocal(ctx, ethereum.CallMsg{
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

// callSimulateRoute performs a free eth_call to simulateRoute on Base.
func (a *BaseOnchainExecutor) callSimulateRoute(ctx context.Context, steps []SwapStepParam, startAmount *big.Int) (*big.Int, error) {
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

	result, err := a.callContractLocal(ctx, ethereum.CallMsg{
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

// prefetchExecutionData fetches nonce, gas price, base fee in parallel on Base.
func (a *BaseOnchainExecutor) prefetchExecutionData(ctx context.Context) *executionPrep {
	prep := &executionPrep{}
	var mu sync.Mutex
	var wg sync.WaitGroup

	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		prep.err = fmt.Errorf("wallet not configured")
		return prep
	}

	wg.Add(3)

	go func() {
		defer wg.Done()
		nonceCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
		defer cancel()
		nonce, err := a.evmClient.GetPendingNonce(nonceCtx, wallet.Address())
		mu.Lock()
		if err != nil && prep.err == nil {
			prep.err = fmt.Errorf("prefetch nonce: %w", err)
		} else if err == nil {
			prep.nonce = nonce
		}
		mu.Unlock()
	}()

	go func() {
		defer wg.Done()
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

	go func() {
		defer wg.Done()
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
			if tipErr != nil || tipCap == nil {
				prep.gasTipCap = big.NewInt(100_000_000) // 0.1 gwei
			} else {
				prep.gasTipCap = tipCap
			}
			mu.Unlock()
		}
	}()

	wg.Wait()
	return prep
}

// sendExecuteWithPrefetch builds and sends a transaction on Base using pre-fetched data.
func (a *BaseOnchainExecutor) sendExecuteWithPrefetch(ctx context.Context, params ArbParamsInput, prep *executionPrep) (common.Hash, *big.Int, error) {
	if prep.err != nil {
		return common.Hash{}, nil, fmt.Errorf("execution prep failed: %w", prep.err)
	}

	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return common.Hash{}, nil, fmt.Errorf("base wallet not configured")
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
		return common.Hash{}, nil, fmt.Errorf("pack executeWithoutCheck: %w", err)
	}

	callMsg := ethereum.CallMsg{
		From: wallet.Address(),
		To:   &a.contractAddr,
		Data: callData,
	}

	// Gas limit: check cache first, then estimateGas as fallback.
	var gasLimit uint64
	routeKey := routeSignature(params.Steps)
	cacheHit := false

	if routeKey != "" {
		a.gasCacheMu.RLock()
		if entry, ok := a.gasCache[routeKey]; ok && time.Since(entry.updatedAt) < gasLimitCacheTTL {
			gasLimit = entry.gasLimit
			cacheHit = true
		}
		a.gasCacheMu.RUnlock()
	}

	if cacheHit {
		logger.Debug("Gas limit cache hit (Base)",
			logger.String("route_key", routeKey),
			logger.Uint64("gas_limit", gasLimit),
		)
	} else {
		for attempt := 0; attempt < 3; attempt++ {
			estimateCtx, estimateCancel := context.WithTimeout(ctx, 2*time.Second)
			if a.flashblocksClient != nil {
				gasLimit, err = a.evmClient.EstimateGasPending(estimateCtx, callMsg)
			} else {
				gasLimit, err = a.evmClient.EstimateGas(estimateCtx, callMsg)
			}
			estimateCancel()
			if err == nil {
				break
			}
			if !strings.Contains(err.Error(), "429") || attempt == 2 {
				return common.Hash{}, nil, fmt.Errorf("estimateGas failed: %w", err)
			}
			timer := time.NewTimer(50 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return common.Hash{}, nil, ctx.Err()
			case <-timer.C:
			}
		}

		gasLimit = gasLimit + gasLimit*30/100
		const minFlashGas = uint64(500_000)
		if gasLimit < minFlashGas {
			gasLimit = minFlashGas
		}
		const maxGasLimitCap = uint64(10_000_000)
		if gasLimit > maxGasLimitCap {
			gasLimit = maxGasLimitCap
		}

		// Store in cache
		if routeKey != "" {
			a.gasCacheMu.Lock()
			a.gasCache[routeKey] = gasLimitCacheEntry{
				gasLimit:  gasLimit,
				updatedAt: time.Now(),
			}
			a.gasCacheMu.Unlock()
		}
	}

	if prep.gasPrice != nil && a.maxGasPrice.Sign() > 0 && prep.gasPrice.Cmp(a.maxGasPrice) > 0 {
		return common.Hash{}, nil, fmt.Errorf("gas price %s exceeds max %s",
			prep.gasPrice.String(), a.maxGasPrice.String())
	}

	// Check wallet ETH balance before sending transaction .
	// If wallet has insufficient ETH for gas, the tx will fail and stuck the nonce.
	balanceCtx, balanceCancel := context.WithTimeout(ctx, 2*time.Second)
	walletBalance, balanceErr := a.evmClient.GetBalance(balanceCtx, wallet.Address())
	balanceCancel()
	if balanceErr != nil {
		return common.Hash{}, nil, fmt.Errorf("check ETH balance before tx: %w", balanceErr)
	}

	var signedTx *types.Transaction

	if prep.baseFee != nil {
		gasTipCap := prep.gasTipCap
		if gasTipCap == nil {
			gasTipCap = big.NewInt(100_000_000)
		}
		gasFeeCap := new(big.Int).Mul(prep.baseFee, big.NewInt(2))
		gasFeeCap.Add(gasFeeCap, gasTipCap)

		// Cap gasFeeCap at maxGasPrice to prevent overspending on gas
		if a.maxGasPrice.Sign() > 0 && gasFeeCap.Cmp(a.maxGasPrice) > 0 {
			gasFeeCap = new(big.Int).Set(a.maxGasPrice)
			// Ensure gasFeeCap >= gasTipCap (EIP-1559 requirement)
			if gasFeeCap.Cmp(gasTipCap) < 0 {
				return common.Hash{}, nil, fmt.Errorf("maxGasPrice %s too low for tip %s",
					a.maxGasPrice.String(), gasTipCap.String())
			}
		}

		// continued: verify balance covers gas cost for EIP-1559 tx
		requiredBalance := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), gasFeeCap)
		if walletBalance.Cmp(requiredBalance) < 0 {
			return common.Hash{}, nil, fmt.Errorf("insufficient ETH for gas: have %s, need %s (gasLimit=%d, gasFeeCap=%s)",
				walletBalance.String(), requiredBalance.String(), gasLimit, gasFeeCap.String())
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
			return common.Hash{}, nil, fmt.Errorf("sign EIP-1559 tx: %w", err)
		}
	} else {
		gp := prep.gasPrice
		if gp == nil {
			gp = big.NewInt(100_000_000)
		}
		adjustedGas := new(big.Int).Mul(gp, big.NewInt(110))
		adjustedGas.Div(adjustedGas, big.NewInt(100))

		// Cap legacy gas price at maxGasPrice after 10% bump.
		// Without this check, a gas price just below maxGasPrice gets bumped above it.
		if a.maxGasPrice.Sign() > 0 && adjustedGas.Cmp(a.maxGasPrice) > 0 {
			adjustedGas = new(big.Int).Set(a.maxGasPrice)
		}

		// verify balance covers gas cost for legacy tx
		requiredBalance := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), adjustedGas)
		if walletBalance.Cmp(requiredBalance) < 0 {
			return common.Hash{}, nil, fmt.Errorf("insufficient ETH for gas: have %s, need %s (gasLimit=%d, gasPrice=%s)",
				walletBalance.String(), requiredBalance.String(), gasLimit, adjustedGas.String())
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
			return common.Hash{}, nil, fmt.Errorf("sign legacy tx: %w", err)
		}
	}

	// Use Flashblocks-aware SendTransactionSync when available (instant ~200ms confirmation)
	if a.flashblocksClient != nil {
		txHash, receipt, err := a.evmClient.SendTransactionSync(ctx, signedTx)
		if err != nil {
			return common.Hash{}, nil, fmt.Errorf("send executeWithoutCheck tx (sync): %w", err)
		}

		logger.Info("Base executeWithoutCheck tx preconfirmed via Flashblocks",
			logger.String("tx_hash", txHash.Hex()),
			logger.Uint64("nonce", prep.nonce),
			logger.Uint64("gas_limit", gasLimit),
		)

		if receipt == nil {
			// Preconfirmed but receipt not parsed — poll for it
			receipt, err = a.waitForReceipt(ctx, txHash)
			if err != nil {
				return txHash, nil, fmt.Errorf("tx preconfirmed but receipt not found: %w", err)
			}
		}

		if receipt.Status == 0 {
			return txHash, nil, fmt.Errorf("tx reverted (block %d, gas used %d)",
				receipt.BlockNumber.Uint64(), receipt.GasUsed)
		}

		profit, parseErr := a.parseTradeExecutedEvent(receipt)
		if parseErr != nil {
			return txHash, big.NewInt(0), nil
		}
		return txHash, profit, nil
	}

	// Try Flashbots Protect RPC for MEV protection (send privately, avoid sandwich attacks).
	// If Flashbots fails, fall through to standard RPC — never fail just because private RPC is down.
	var txHash common.Hash
	flashbotsEndpoint, fbErr := GetPrivateRPCEndpoint("base")
	if fbErr == nil && flashbotsEndpoint != "" {
		fbHash, fbSendErr := a.evmClient.SendTransactionViaEndpoint(ctx, signedTx, flashbotsEndpoint)
		if fbSendErr != nil {
			logger.Warn("Flashbots Protect send failed, falling back to standard RPC",
				logger.Err(fbSendErr),
				logger.Uint64("nonce", prep.nonce),
			)
			// Fall through to standard send below
		} else {
			txHash = fbHash
			logger.Info("Base executeWithoutCheck tx sent via Flashbots Protect",
				logger.String("tx_hash", txHash.Hex()),
				logger.Uint64("nonce", prep.nonce),
				logger.Uint64("gas_limit", gasLimit),
			)
		}
	}

	// Standard RPC send (primary path or fallback if Flashbots failed)
	if txHash == (common.Hash{}) {
		var sendErr error
		txHash, sendErr = a.evmClient.SendTransaction(ctx, signedTx)
		if sendErr != nil {
			return common.Hash{}, nil, fmt.Errorf("send executeWithoutCheck tx: %w", sendErr)
		}

		logger.Info("Base executeWithoutCheck tx submitted via standard RPC",
			logger.String("tx_hash", txHash.Hex()),
			logger.Uint64("nonce", prep.nonce),
			logger.Uint64("gas_limit", gasLimit),
		)
	}

	receipt, err := a.waitForReceipt(ctx, txHash)
	if err != nil {
		return txHash, nil, fmt.Errorf("tx not confirmed: %w", err)
	}

	if receipt.Status == 0 {
		return txHash, nil, fmt.Errorf("tx reverted (block %d, gas used %d)",
			receipt.BlockNumber.Uint64(), receipt.GasUsed)
	}

	profit, parseErr := a.parseTradeExecutedEvent(receipt)
	if parseErr != nil {
		return txHash, big.NewInt(0), nil
	}

	return txHash, profit, nil
}

// estimateGasForParams builds callData and runs estimateGas for the given params.
// Used for parallel gas estimation — runs alongside simulation to save time.
func (a *BaseOnchainExecutor) estimateGasForParams(ctx context.Context, params ArbParamsInput) (uint64, error) {
	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return 0, fmt.Errorf("wallet not configured")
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
		return 0, fmt.Errorf("pack executeWithoutCheck for gas estimate: %w", err)
	}

	callMsg := ethereum.CallMsg{
		From: wallet.Address(),
		To:   &a.contractAddr,
		Data: callData,
	}

	var gasLimit uint64
	for attempt := 0; attempt < 3; attempt++ {
		estimateCtx, estimateCancel := context.WithTimeout(ctx, 2*time.Second)
		if a.flashblocksClient != nil {
			gasLimit, err = a.evmClient.EstimateGasPending(estimateCtx, callMsg)
		} else {
			gasLimit, err = a.evmClient.EstimateGas(estimateCtx, callMsg)
		}
		estimateCancel()
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "429") || attempt == 2 {
			return 0, fmt.Errorf("estimateGas failed: %w", err)
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}

	// Add 30% buffer + enforce min/max
	gasLimit = gasLimit + gasLimit*30/100
	const minFlashGas = uint64(500_000)
	if gasLimit < minFlashGas {
		gasLimit = minFlashGas
	}
	const maxGasLimitCap = uint64(10_000_000)
	if gasLimit > maxGasLimitCap {
		gasLimit = maxGasLimitCap
	}

	return gasLimit, nil
}

// startReserveEventSubscription subscribes to reserve events on Base.
func (a *BaseOnchainExecutor) startReserveEventSubscription() {
	defer a.wg.Done()
	// Recover from panics to prevent goroutine leak / silent crash
	defer func() {
		if r := recover(); r != nil {
			logger.Error("panic in Base startReserveEventSubscription goroutine", logger.Any("recover", r))
		}
	}()

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for a.running.Load() {
		err := a.runReserveEventLoop()
		if err == nil || !a.running.Load() {
			return
		}

		logger.Warn("Base reserve event subscription error, reconnecting",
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

func (a *BaseOnchainExecutor) runReserveEventLoop() error {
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
		Topics: [][]common.Hash{{syncEventSigOnchain, swapV3EventSigOnchain}},
	}

	sub, err := a.evmClient.SubscribeToLogs(a.ctx, query, logsCh)
	if err != nil {
		return fmt.Errorf("subscribe to pool events: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("Base reserve event subscription active (topic-only, filtering in-code)",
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

func (a *BaseOnchainExecutor) handleReserveEvent(log types.Log) {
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
			// Negative value: two's complement — subtract 2^256
			max256 := new(big.Int).Lsh(big.NewInt(1), 256)
			tickBig.Sub(tickBig, max256)
		}
		tick := int32(tickBig.Int64())

		// MERGE with existing entry to preserve Reserve0/Reserve1 from Sync events
		a.eventCacheMu.Lock()
		if existing, ok := a.eventCache[poolIndex]; ok {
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
	}
}

func (a *BaseOnchainExecutor) waitForReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error) {
	const pollInterval = 100 * time.Millisecond // L2 blocks are 2s but flashblocks are 200ms
	const maxWait = 30 * time.Second

	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	// Track consecutive non-"not found" errors to detect persistent RPC failures
	consecutiveErrors := 0
	const maxConsecutiveErrors = 5

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("receipt timeout for Base tx %s", txHash.Hex())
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
				if consecutiveErrors >= maxConsecutiveErrors {
					return nil, fmt.Errorf("receipt poll failed %d times for Base tx %s: %w",
						consecutiveErrors, txHash.Hex(), err)
				}
				continue
			}
			if receipt == nil {
				continue
			}
			return receipt, nil
		}
	}
}

func (a *BaseOnchainExecutor) parseTradeExecutedEvent(receipt *types.Receipt) (*big.Int, error) {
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

func (a *BaseOnchainExecutor) notifyBrainOfTrade(opp *BaseOpportunity, txHash common.Hash, profit *big.Int, blockNum uint64) {
	callback := a.executor.GetTradeCallback()
	if callback == nil {
		return
	}

	// Determine decimals from the flash token (use actual token decimals, not hardcoded 18)
	flashDecimals := int32(18) // default for WETH
	if g := a.graph.Load(); g != nil {
		g.mu.RLock()
		if d, ok := g.tokenDecimals[opp.FlashToken]; ok && d > 0 {
			flashDecimals = int32(d)
		}
		g.mu.RUnlock()
	}

	profitDec := decimal.Zero
	if profit != nil {
		profitDec = decimal.NewFromBigInt(profit, -flashDecimals)
	}

	tradeResult := &TradeResult{
		ID:             txHash.Hex(),
		PathID:         opp.Route,
		Chain:          "base",
		TxHash:         txHash.Hex(),
		ActualProfit:   profitDec,
		ExpectedProfit: opp.ProfitUSD,
		Success:        true,
		Timestamp:      time.Now(),
	}

	tokenPath := make([]string, 0, len(opp.Steps)+1)
	pools := make([]string, 0, len(opp.Steps))
	dexes := make([]string, 0, len(opp.Steps))

	// Build poolIndex → pool lookup (pool indices from contract are not contiguous with slice indices)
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

	go callback(tradeResult)
}

// publishExecutionResult converts an on-chain trade result to ExecutionResult
// and pushes it to the executor's resultChan for WS broadcast to the frontend.
func (a *BaseOnchainExecutor) publishExecutionResult(opp *BaseOpportunity, txHash common.Hash, profit *big.Int, blockNum uint64) {
	if a.executor == nil {
		return
	}

	// Determine flash token decimals
	flashDecimals := int32(18) // default for WETH
	if g := a.graph.Load(); g != nil {
		g.mu.RLock()
		if d, ok := g.tokenDecimals[opp.FlashToken]; ok && d > 0 {
			flashDecimals = int32(d)
		}
		g.mu.RUnlock()
	}

	profitUSD := opp.ProfitUSD
	if profitUSD.IsZero() && profit != nil {
		profitUSD = decimal.NewFromBigInt(profit, -flashDecimals)
	}

	// Determine flash loan source from real config
	flashLoanSource := "own_funds"
	emptyAddr := common.Address{}
	if a.balancerVault != emptyAddr {
		flashLoanSource = "balancer"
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
		// Execution tracking fields from real data
		Chain:           "base",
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

	// Populate per-leg details from the opportunity's steps using real pool data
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
				legResult.AmountOut = new(big.Int).Set(step.AmountOutMin) // min out from step
			}
			result.Legs = append(result.Legs, legResult)
		}
	}

	a.executor.PublishResult(result)
}

// Read-only accessors for MEV module

func (a *BaseOnchainExecutor) GetPoolsSnapshot() []OnchainPoolInfo {
	a.poolsMu.RLock()
	defer a.poolsMu.RUnlock()
	cpy := make([]OnchainPoolInfo, len(a.pools))
	copy(cpy, a.pools)
	return cpy
}

func (a *BaseOnchainExecutor) GetReserveForPool(poolIndex uint64) (*OnchainReserveData, bool) {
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

func (a *BaseOnchainExecutor) GetAllReservesSnapshot() map[uint64]*OnchainReserveData {
	result := make(map[uint64]*OnchainReserveData, 2048)
	a.reservesMu.RLock()
	for i := range a.reserves {
		data := a.reserves[i]
		result[data.PoolIndex] = &data
	}
	a.reservesMu.RUnlock()
	a.eventCacheMu.RLock()
	for idx, cached := range a.eventCache {
		data := cached.Data
		result[idx] = &data
	}
	a.eventCacheMu.RUnlock()
	return result
}
