package executor

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"neuroarb/internal/benchmark"
	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/config"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

//  ARBITRUM ON-CHAIN EXECUTOR
//
//  Dedicated executor for Arbitrum on-chain arbitrage via the ArbitrumFlashBot
//  smart contract. Architecture:
//
//    1. Subscribe to newHeads (new blocks) via WebSocket
//    2. On each block: eth_call scanReserves() to read all pool reserves (FREE)
//    3. Decode reserves → update in-memory graph
//    4. Find best arbitrage opportunity via ArbitrumGraph
//    5. eth_call simulateRoute() to verify expected output (FREE)
//    6. If profitable after gas: send real tx via executeWithoutCheck()
//
//  All dollar amounts use decimal.Decimal. All on-chain amounts use *big.Int.
//  No float64 for money calculations .

// ArbitrumOpportunity represents a found on-chain arbitrage opportunity.
type ArbitrumOpportunity struct {
	FlashToken     common.Address
	FlashAmount    *big.Int
	Steps          []SwapStepParam
	ExpectedProfit *big.Int // in flash token units
	ProfitUSD      decimal.Decimal
	Route          string // human readable: "WETH->USDC->USDT->WETH"
	GasEstimate    uint64
}

// SwapStepParam mirrors the Solidity SwapStep struct for ABI encoding.
type SwapStepParam struct {
	PoolIndex    *big.Int
	ZeroForOne   bool
	AmountOutMin *big.Int
}

// ArbParamsInput mirrors the Solidity ArbParams struct for ABI encoding.
type ArbParamsInput struct {
	FlashToken  common.Address
	FlashAmount *big.Int
	Steps       []SwapStepParam
	MinProfit   *big.Int
	Deadline    *big.Int
	FlashSource uint8 // 0 = Balancer V2 (0% fee), 1 = Aave V3 (0.05% fee), 2 = V3 flash (0%), 3 = DEX V2 flash swap
	// SonicFlashBot extensions (nil/zero for ArbitrumFlashBot):
	FlashPool   *common.Address // pool address for V3 flash / DEX V2 flash swap
	FlashFeeBps *big.Int        // fee in bps for DEX V2 flash swap (e.g. 25=PCS, 30=Sushi)
}

// OnchainPoolInfo mirrors the contract's PoolInfo struct.
type OnchainPoolInfo struct {
	Index     uint64
	Pool      common.Address
	PoolType  uint8 // 0=V2, 1=V3, 2=Solidly, 3=Algebra, 4=LB, 5=BalancerV3
	Token0    common.Address
	Token1    common.Address
	Decimals0 uint8
	Decimals1 uint8
	Fee       uint32 // uint24 in Solidity
	Active    bool
	Stable    bool // Solidly: true = stable swap (x³y+y³x=k), false = volatile (xy=k)
}

// OnchainReserveData mirrors the contract's ReserveData struct.
type OnchainReserveData struct {
	PoolIndex uint64
	Success   bool
	// V2/Solidly
	Reserve0           *big.Int
	Reserve1           *big.Int
	BlockTimestampLast uint32 // from V2/Solidly getReserves() — reserve freshness check
	// V3/Algebra
	SqrtPriceX96 *big.Int
	Tick         int32
	Liquidity    *big.Int
	DynamicFee   uint16
	// LB
	ReserveX   *big.Int
	ReserveY   *big.Int
	ActiveId   *big.Int
	BinStep    uint16
	BaseFactor uint16 // LB v2.1/v2.2 static fee parameter (from getStaticFeeParameters)
	// V3/Algebra actual token balances (balanceOf) — caps simulated output
	ActualBalance0 *big.Int // balanceOf(token0) in the pool contract
	ActualBalance1 *big.Int // balanceOf(token1) in the pool contract
	// Solidly specific
	IsStable bool // from dynamicFee field (1=stable, 0=volatile)
	// DODO PMM parameters
	DODOi      *big.Int // _I_(): oracle price (base price in quote, 18 decimals)
	DODOk      *big.Int // _K_(): slippage coefficient (0 = flat, 1e18 = constant-product)
	DODOBaseT  *big.Int // _BASE_TARGET_(): target base reserve (0 = depleted, causes DODOMath revert)
	DODOQuoteT *big.Int // _QUOTE_TARGET_(): target quote reserve (0 = depleted, causes DODOMath revert)
}

// CachedReserve stores a reserve snapshot from a Sync/Swap event with block metadata.
type CachedReserve struct {
	Data        OnchainReserveData
	BlockNumber uint64
	UpdatedAt   time.Time
}

// executionPrep holds pre-fetched data needed for transaction construction.
// All fields are populated in parallel while simulation runs (OPT-3).
type executionPrep struct {
	nonce     uint64
	gasPrice  *big.Int
	baseFee   *big.Int
	gasTipCap *big.Int
	err       error
}

// Event signatures for reserve updates (OPT-2).
var (
	syncEventSigOnchain   = crypto.Keccak256Hash([]byte("Sync(uint112,uint112)"))
	swapV3EventSigOnchain = crypto.Keccak256Hash([]byte("Swap(address,address,int256,int256,uint160,uint128,int24)"))
	// TraderJoe LB v2.1/v2.2 Swap event signature.
	// Swap(address indexed sender, address indexed to, uint24 id, bytes32 amountsIn, bytes32 amountsOut)
	lbSwapEventSigOnchain = crypto.Keccak256Hash([]byte("Swap(address,address,uint24,bytes32,bytes32)"))
)

// ArbitrumOnchainExecutor handles on-chain arbitrage on Arbitrum.
// It subscribes to new blocks, reads reserves via a single eth_call,
// finds opportunities in Go, and executes via the ArbitrumFlashBot contract.
type ArbitrumOnchainExecutor struct {
	executor  *Executor
	evmClient *evm.EVMClient

	// Contract addresses
	contractAddr  common.Address // ArbitrumFlashBot contract
	balancerVault common.Address // Balancer V2 Vault (0% flash loans)

	// ABI
	contractABI abi.ABI

	// Pool registry (mirrors contract state)
	pools   []OnchainPoolInfo
	poolsMu sync.RWMutex

	// Reserve snapshot (updated each block)
	reserves   []OnchainReserveData
	reservesMu sync.RWMutex
	lastBlock  uint64

	// Route graph (will be in arbitrum_graph.go)
	graph *ArbitrumGraph

	// Configuration
	scanPoolsMax      int             // max pools per scanReserves call
	minProfitAfterGas decimal.Decimal // USD
	maxFlashAmountUSD decimal.Decimal
	optimalIterations int // binary search iterations
	maxGasPrice       *big.Int

	// OPT-2: Event-based reserve cache
	eventCache      map[uint64]*CachedReserve // poolIndex -> cached reserve from events
	eventCacheMu    sync.RWMutex
	poolAddrToIndex map[common.Address]uint64 // pool address -> pool index (reverse lookup)
	poolAddrIndexMu sync.RWMutex

	// Liquidity filter (periodic cleanup of low-liquidity pools)
	liquidityFilter *LiquidityFilter

	// Cached L1 fee data from ArbGasInfo precompile (0x000000000000000000000000000000000000006C)
	l1BaseFee   *big.Int // Current L1 base fee in wei
	l1FeeMu     sync.RWMutex
	l1FeeUpdate time.Time // When the L1 fee data was last fetched

	// Benchmark
	benchTracker *benchmark.Tracker

	// Stats
	totalScans    atomic.Uint64
	totalOpps     atomic.Uint64
	totalExecuted atomic.Uint64
	totalProfit   *big.Int // *big.Int avoids int64 overflow at ~9.2 ETH
	totalProfitMu sync.Mutex
	lastScanTime  atomic.Int64 // unix nano

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool
}

// NewArbitrumOnchainExecutor creates a new on-chain executor for Arbitrum.
func NewArbitrumOnchainExecutor(
	executor *Executor,
	contractAddr string,
	cfg *config.Config,
) (*ArbitrumOnchainExecutor, error) {
	if contractAddr == "" {
		return nil, fmt.Errorf("arbitrum flash bot contract address is empty")
	}

	if !common.IsHexAddress(contractAddr) {
		return nil, fmt.Errorf("invalid arbitrum flash bot contract address: %s", contractAddr)
	}

	evmClient, ok := executor.evmClients["arbitrum"]
	if !ok || evmClient == nil {
		return nil, fmt.Errorf("arbitrum EVM client not available in executor")
	}

	parsedABI, err := abi.JSON(strings.NewReader(ArbitrumFlashBotABI))
	if err != nil {
		return nil, fmt.Errorf("parse ArbitrumFlashBot ABI: %w", err)
	}

	// Configuration defaults — overridden from config if available
	scanPoolsMax := 400
	minProfitAfterGas := decimal.NewFromFloat(0.50)
	maxFlashAmountUSD := decimal.NewFromInt(1000000)
	optimalIterations := 20
	// Use per-chain maxGasPrice instead of global override.
	// Arbitrum L2 typical 0.01-0.1 gwei, default max 1 gwei.
	maxGasPrice := new(big.Int).SetUint64(cfg.Executor.GetMaxGasPriceForChain("arbitrum"))

	a := &ArbitrumOnchainExecutor{
		executor:          executor,
		evmClient:         evmClient,
		contractAddr:      common.HexToAddress(contractAddr),
		balancerVault:     common.HexToAddress("0xBA12222222228d8Ba445958a75a0704d566BF2C8"),
		contractABI:       parsedABI,
		pools:             make([]OnchainPoolInfo, 0),
		reserves:          make([]OnchainReserveData, 0),
		eventCache:        make(map[uint64]*CachedReserve, 4096),
		poolAddrToIndex:   make(map[common.Address]uint64),
		totalProfit:       new(big.Int), // init to 0
		scanPoolsMax:      scanPoolsMax,
		minProfitAfterGas: minProfitAfterGas,
		maxFlashAmountUSD: maxFlashAmountUSD,
		optimalIterations: optimalIterations,
		maxGasPrice:       maxGasPrice,
	}

	logger.Info("ArbitrumOnchainExecutor created",
		logger.String("contract", contractAddr),
		logger.String("balancer_vault", a.balancerVault.Hex()),
		logger.Int("scan_pools_max", scanPoolsMax),
		logger.String("min_profit_after_gas", minProfitAfterGas.String()),
		logger.String("max_gas_price_wei", maxGasPrice.String()),
	)

	return a, nil
}

// Start begins the on-chain executor block loop.
func (a *ArbitrumOnchainExecutor) Start() error {
	if a.running.Load() {
		return fmt.Errorf("arbitrum on-chain executor already running")
	}

	a.ctx, a.cancel = context.WithCancel(context.Background())
	a.running.Store(true)

	a.wg.Add(2) // blockLoop + reserveEventSubscription
	go a.blockLoop()
	go a.startReserveEventSubscription()

	// Start liquidity filter if configured
	if a.liquidityFilter != nil {
		a.liquidityFilter.Start()
	}

	logger.Info("Arbitrum on-chain executor started",
		logger.String("contract", a.contractAddr.Hex()),
	)

	return nil
}

// Stop gracefully shuts down the executor and logs accumulated stats.
func (a *ArbitrumOnchainExecutor) Stop() {
	if !a.running.Load() {
		return
	}

	logger.Info("Stopping Arbitrum on-chain executor")

	// Stop liquidity filter first
	if a.liquidityFilter != nil {
		a.liquidityFilter.Stop()
	}

	a.running.Store(false)
	a.cancel()
	a.wg.Wait()

	a.totalProfitMu.Lock()
	profitStr := a.totalProfit.String()
	a.totalProfitMu.Unlock()

	logger.Info("Arbitrum on-chain executor stopped",
		logger.Uint64("total_scans", a.totalScans.Load()),
		logger.Uint64("total_opportunities", a.totalOpps.Load()),
		logger.Uint64("total_executed", a.totalExecuted.Load()),
		logger.String("total_profit_wei", profitStr),
	)
}

// GetContractABI returns the parsed contract ABI (used by PoolSyncer).
func (a *ArbitrumOnchainExecutor) GetContractABI() (abi.ABI, error) {
	return a.contractABI, nil
}

// GetStats returns current executor statistics as a map.
func (a *ArbitrumOnchainExecutor) GetStats() map[string]interface{} {
	a.totalProfitMu.Lock()
	profitStr := a.totalProfit.String()
	a.totalProfitMu.Unlock()

	return map[string]interface{}{
		"running":          a.running.Load(),
		"last_block":       a.lastBlock,
		"total_scans":      a.totalScans.Load(),
		"total_opps":       a.totalOpps.Load(),
		"total_executed":   a.totalExecuted.Load(),
		"total_profit":     profitStr,
		"last_scan_time":   time.Unix(0, a.lastScanTime.Load()).Format(time.RFC3339),
		"pools_registered": a.poolCount(),
	}
}

// poolCount returns the number of registered pools (thread-safe).
func (a *ArbitrumOnchainExecutor) poolCount() int {
	a.poolsMu.RLock()
	defer a.poolsMu.RUnlock()
	return len(a.pools)
}

// SetPools replaces the pool registry (called after reading pools from contract).
func (a *ArbitrumOnchainExecutor) SetPools(pools []OnchainPoolInfo) {
	a.poolsMu.Lock()
	a.pools = pools
	a.poolsMu.Unlock()

	// OPT-2: Build reverse index for event-based cache
	a.buildPoolAddressIndex()

	logger.Info("Arbitrum on-chain pool registry updated",
		logger.Int("pool_count", len(pools)),
	)
}

// buildPoolAddressIndex builds pool address -> pool index reverse lookup for event cache.
func (a *ArbitrumOnchainExecutor) buildPoolAddressIndex() {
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

	logger.Info("Built pool address index for event cache",
		logger.Int("indexed_pools", len(index)),
	)
}

// SetGraph sets the arbitrage route graph.
func (a *ArbitrumOnchainExecutor) SetGraph(graph *ArbitrumGraph) {
	a.graph = graph
}

// SetBenchmarkTracker sets the benchmark tracker for latency measurements.
func (a *ArbitrumOnchainExecutor) SetBenchmarkTracker(t *benchmark.Tracker) {
	a.benchTracker = t
}

// SetLiquidityFilter attaches a liquidity filter to this executor.
// The filter is started/stopped with the executor lifecycle.
func (a *ArbitrumOnchainExecutor) SetLiquidityFilter(f *LiquidityFilter) {
	a.liquidityFilter = f
}

// SetPoolActive sets the Active flag for a pool by index (thread-safe).
// Used by LiquidityFilter to deactivate/reactivate pools.
func (a *ArbitrumOnchainExecutor) SetPoolActive(index uint64, active bool) {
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
func (a *ArbitrumOnchainExecutor) CallScanReserves(ctx context.Context, indices []uint64) ([]OnchainReserveData, error) {
	return a.callScanReserves(ctx, indices)
}

// GetNativePriceUSD returns ETH price in USD from state manager.
func (a *ArbitrumOnchainExecutor) GetNativePriceUSD() decimal.Decimal {
	if a.executor != nil && a.executor.state != nil {
		if price, ok := a.executor.state.GetNativeTokenPrice("arbitrum"); ok && !price.IsZero() {
			return price
		}
	}
	return decimal.NewFromInt(2000) // fallback
}

//  BLOCK LOOP — main goroutine

// blockLoop subscribes to new block headers and triggers scan+execute on each.
func (a *ArbitrumOnchainExecutor) blockLoop() {
	defer a.wg.Done()

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for a.running.Load() {
		err := a.runBlockSubscription()
		if err == nil {
			// Subscription ended cleanly (context cancelled)
			return
		}

		if !a.running.Load() {
			return
		}

		logger.Warn("Arbitrum block subscription error, reconnecting",
			logger.Err(err),
			logger.String("backoff", backoff.String()),
		)

		select {
		case <-a.ctx.Done():
			return
		case <-time.After(backoff):
		}

		// Exponential backoff: 1s, 2s, 4s, 8s, 16s, 30s (capped)
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// runBlockSubscription creates a newHeads subscription and processes blocks.
// Returns nil on clean shutdown (ctx cancelled), or error on subscription failure.
func (a *ArbitrumOnchainExecutor) runBlockSubscription() error {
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

	logger.Info("Arbitrum newHeads subscription active")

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

			// Skip if we already processed this block (dedup)
			if blockNum <= a.lastBlock {
				continue
			}

			// Check gas price from header (BaseFee for EIP-1559)
			if header.BaseFee != nil && a.maxGasPrice.Sign() > 0 {
				if header.BaseFee.Cmp(a.maxGasPrice) > 0 {
					logger.Debug("Arbitrum block gas too high, skipping",
						logger.Uint64("block", blockNum),
						logger.String("base_fee", header.BaseFee.String()),
						logger.String("max_gas", a.maxGasPrice.String()),
					)
					a.lastBlock = blockNum
					continue
				}
			}

			// Process block
			scanStart := time.Now()
			if scanErr := a.scanAndExecute(a.ctx, blockNum); scanErr != nil {
				logger.Debug("Arbitrum scan+execute error",
					logger.Uint64("block", blockNum),
					logger.Err(scanErr),
				)
			}
			scanDuration := time.Since(scanStart)

			a.lastBlock = blockNum
			a.lastScanTime.Store(time.Now().UnixNano())
			a.totalScans.Add(1)

			metrics.Get().ScanLatency.WithLabelValues("arbitrum").Observe(scanDuration.Seconds())

			logger.Debug("Arbitrum block processed",
				logger.Uint64("block", blockNum),
				logger.String("scan_time", scanDuration.String()),
			)
		}
	}
}

//  SCAN AND EXECUTE — called each block

// scanAndExecute reads reserves from the contract, finds opportunities, and executes.
func (a *ArbitrumOnchainExecutor) scanAndExecute(ctx context.Context, blockNum uint64) error {
	// Benchmark measurement
	var bm benchmark.CycleMeasurement
	bm.Source = "dex_dex"
	bm.BlockNumber = blockNum
	bm.BlockReceived = time.Now()
	defer func() {
		if a.benchTracker != nil {
			a.benchTracker.Record(bm)
		}
	}()

	// Overall deadline: entire cycle must complete within 200ms to keep up with blocks
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()

	// Build indices of all active pools
	a.poolsMu.RLock()
	activeIndices := make([]uint64, 0, len(a.pools))
	for _, p := range a.pools {
		if p.Active {
			activeIndices = append(activeIndices, p.Index)
		}
	}
	a.poolsMu.RUnlock()

	if len(activeIndices) == 0 {
		return fmt.Errorf("no active pools registered for block %d", blockNum)
	}

	// OPT-2: Hybrid reserve fetching (event cache + parallel stale scan)
	bm.ScanStart = time.Now()

	// Step 1: Collect fresh reserves from event cache
	a.eventCacheMu.RLock()
	cachedReserves := make(map[uint64]OnchainReserveData, len(a.eventCache))
	staleIndices := make([]uint64, 0, len(activeIndices))

	for _, idx := range activeIndices {
		cached, ok := a.eventCache[idx]
		if ok && cached.BlockNumber+1 >= blockNum {
			// Fresh: updated in this block or previous block
			cachedReserves[idx] = cached.Data
		} else {
			staleIndices = append(staleIndices, idx)
		}
	}
	a.eventCacheMu.RUnlock()

	// Step 2: Scan only stale pools via eth_call (OPT-1: parallel chunks)
	var scannedReserves []OnchainReserveData
	if len(staleIndices) > 0 {
		numChunks := (len(staleIndices) + a.scanPoolsMax - 1) / a.scanPoolsMax
		results := make([][]OnchainReserveData, numChunks)

		g, gCtx := errgroup.WithContext(ctx)
		g.SetLimit(8) // max 8 parallel RPC calls

		for i := 0; i < numChunks; i++ {
			chunkIdx := i
			start := chunkIdx * a.scanPoolsMax
			end := start + a.scanPoolsMax
			if end > len(staleIndices) {
				end = len(staleIndices)
			}
			chunk := staleIndices[start:end]

			g.Go(func() error {
				scanCtx, scanCancel := context.WithTimeout(gCtx, 2*time.Second)
				defer scanCancel()
				reserves, err := a.callScanReserves(scanCtx, chunk)
				if err != nil {
					return fmt.Errorf("scan reserves chunk %d: %w", chunkIdx, err)
				}
				results[chunkIdx] = reserves
				return nil
			})
		}

		if err := g.Wait(); err != nil {
			// Fallback: if stale scan fails but we have cache data, use cache only
			if len(cachedReserves) > 0 {
				logger.Warn("Stale reserve scan failed, using cache only",
					logger.Uint64("block", blockNum),
					logger.Int("stale_count", len(staleIndices)),
					logger.Int("cached_count", len(cachedReserves)),
					logger.Err(err),
				)
			} else {
				return fmt.Errorf("scan reserves block %d: %w", blockNum, err)
			}
		} else {
			for _, r := range results {
				scannedReserves = append(scannedReserves, r...)
			}
		}
	}

	// Step 3: Merge cache + scanned into allReserves
	allReserves := make([]OnchainReserveData, 0, len(cachedReserves)+len(scannedReserves))
	for _, idx := range activeIndices {
		if data, ok := cachedReserves[idx]; ok {
			allReserves = append(allReserves, data)
		}
	}
	allReserves = append(allReserves, scannedReserves...)

	if len(cachedReserves) > 0 || len(staleIndices) > 0 {
		logger.Debug("Arbitrum reserves: cache vs RPC",
			logger.Uint64("block", blockNum),
			logger.Int("from_cache", len(cachedReserves)),
			logger.Int("stale_scanned", len(scannedReserves)),
			logger.Int("total", len(allReserves)),
		)
	}

	bm.ScanEnd = time.Now()
	bm.ScanPools = len(allReserves)
	bm.CacheHits = len(cachedReserves)
	bm.RPCScanned = len(scannedReserves)

	// Update in-memory reserve snapshot
	a.reservesMu.Lock()
	a.reserves = allReserves
	a.reservesMu.Unlock()

	// Find best opportunity via the graph
	if a.graph == nil {
		return fmt.Errorf("arbitrum graph not initialized for block %d", blockNum)
	}

	// Build maps for graph evaluation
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

	// Get ETH price from state manager (used for USD calculations)
	ethPriceUSD := decimal.NewFromInt(2000) // fallback
	if a.executor != nil && a.executor.state != nil {
		if price, ok := a.executor.state.GetNativeTokenPrice("arbitrum"); ok && !price.IsZero() {
			ethPriceUSD = price
		}
	}

	// Fetch L2 gas price and L1 base fee for accurate gas cost estimation
	var l2GasPriceWei *big.Int
	gasPriceCtx, gasPriceCancel := context.WithTimeout(ctx, 1*time.Second)
	if gasPrice, err := a.evmClient.GetGasPrice(gasPriceCtx); err == nil && gasPrice != nil {
		l2GasPriceWei = gasPrice
	}
	gasPriceCancel()

	// Refresh L1 base fee from ArbGasInfo precompile (cached for 12s)
	a.refreshArbitrumL1Fee()
	l1BaseFeeWei := a.getL1BaseFee()

	opp := a.graph.FindBestOpportunity(
		reservesMap,
		poolsMap,
		a.minProfitAfterGas,
		ethPriceUSD,
		a.maxFlashAmountUSD,
		a.optimalIterations,
		l2GasPriceWei,
		l1BaseFeeWei,
	)

	bm.RouteEnd = time.Now()
	bm.RoutesChecked = a.graph.GetRouteCount()
	if opp != nil {
		bm.ProfitableFound = 1
	}

	if opp == nil {
		return nil
	}

	a.totalOpps.Add(1)

	// Determine flash loan source: 0 = Balancer V2 (0% fee), 1 = Aave V3 (0.05% fee)
	// Default to Balancer V2 (free flash loans).
	var flashSource uint8 = 0 // Balancer V2

	// If flash source is Aave V3, deduct 0.05% fee from profit.
	// Aave V3 charges 0.05% (5 bps) on the flash loan amount.
	if flashSource == 1 { // Aave V3
		flashAmountDec := decimal.NewFromBigInt(opp.FlashAmount, 0)
		flashTokenPrice := a.graph.getTokenPriceUSD(opp.FlashToken, ethPriceUSD)
		if flashTokenPrice.IsPositive() {
			var baseDecimals uint8 = 18
			a.graph.mu.RLock()
			if d, ok := a.graph.tokenDecimals[opp.FlashToken]; ok && d > 0 {
				baseDecimals = d
			}
			a.graph.mu.RUnlock()
			decimalScale := decimal.New(1, int32(baseDecimals))
			flashAmountTokens := flashAmountDec.Div(decimalScale)
			flashAmountUSD := flashAmountTokens.Mul(flashTokenPrice)
			aaveFeeUSD := flashAmountUSD.Mul(decimal.NewFromFloat(0.0005)) // 0.05%
			opp.ProfitUSD = opp.ProfitUSD.Sub(aaveFeeUSD)

			// Also deduct from ExpectedProfit (in wei) for MinProfit calculation
			aaveFeeWei := new(big.Int).Mul(opp.FlashAmount, big.NewInt(5))
			aaveFeeWei.Div(aaveFeeWei, big.NewInt(10000)) // 0.05% = 5/10000
			opp.ExpectedProfit = new(big.Int).Sub(opp.ExpectedProfit, aaveFeeWei)
			if opp.ExpectedProfit.Sign() <= 0 {
				logger.Debug("Arbitrum opportunity unprofitable after Aave V3 fee",
					logger.Uint64("block", blockNum),
					logger.String("route", opp.Route),
					logger.String("aave_fee_usd", aaveFeeUSD.String()),
				)
				return nil
			}
		}
	}

	// Check profit threshold
	if opp.ProfitUSD.LessThan(a.minProfitAfterGas) {
		logger.Debug("Arbitrum opportunity below min profit threshold",
			logger.Uint64("block", blockNum),
			logger.String("profit_usd", opp.ProfitUSD.String()),
			logger.String("min_profit", a.minProfitAfterGas.String()),
			logger.String("route", opp.Route),
		)
		return nil
	}

	// OPT-3: Prefetch execution data (nonce/gas/fee) in background
	bm.SimStart = time.Now()
	bm.PrefetchStart = bm.SimStart

	// Prefetch nonce/gasPrice/baseFee in parallel (used after estimateGas validates TX)
	prep := a.prefetchExecutionData(ctx)
	bm.PrefetchEnd = time.Now()

	// Use graph's ExpectedProfit for minProfit (skip separate simulateRoute call — estimateGas validates TX)
	bm.SimEnd = time.Now()
	bm.SimOK = true

	logger.Info("Arbitrum opportunity found, validating via estimateGas",
		logger.Uint64("block", blockNum),
		logger.String("route", opp.Route),
		logger.String("profit_usd", opp.ProfitUSD.String()),
		logger.String("expected_profit_wei", opp.ExpectedProfit.String()),
		logger.String("flash_amount", opp.FlashAmount.String()),
		logger.Int("steps", len(opp.Steps)),
		logger.Int("flash_source", int(flashSource)),
	)

	// Build ArbParams and execute with pre-fetched data
	bm.TxBuildStart = time.Now()
	params := ArbParamsInput{
		FlashToken:  opp.FlashToken,
		FlashAmount: opp.FlashAmount,
		Steps:       opp.Steps,
		MinProfit:   new(big.Int).Div(opp.ExpectedProfit, big.NewInt(2)), // 50% of graph estimate
		Deadline:    big.NewInt(time.Now().Add(30 * time.Second).Unix()),
		FlashSource: flashSource,
	}
	bm.TxBuildEnd = time.Now()

	bm.TxSendStart = time.Now()
	execCtx, execCancel := context.WithTimeout(a.ctx, 30*time.Second)
	txHash, profit, execErr := a.sendExecuteWithPrefetch(execCtx, params, prep)
	execCancel()
	bm.TxSendEnd = time.Now()

	if execErr != nil {
		logger.Error("Arbitrum execution failed",
			logger.Uint64("block", blockNum),
			logger.String("route", opp.Route),
			logger.Err(execErr),
		)
		metrics.Get().ExecutionsFailed.WithLabelValues("arbitrum", "onchain_revert").Inc()
		return nil // Don't propagate — execution failure is handled
	}

	bm.TxHash = txHash.Hex()
	bm.TxSuccess = true
	bm.TxConfirmed = time.Now()

	a.totalExecuted.Add(1)
	if profit != nil {
		a.totalProfitMu.Lock()
		a.totalProfit.Add(a.totalProfit, profit)
		a.totalProfitMu.Unlock()
	}

	logger.Info("Arbitrum execution SUCCESS",
		logger.Uint64("block", blockNum),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("profit_wei", bigIntToString(profit)),
		logger.String("profit_usd", opp.ProfitUSD.String()),
		logger.String("route", opp.Route),
		logger.Int("steps", len(opp.Steps)),
	)

	metrics.Get().ExecutionsSuccessful.WithLabelValues("arbitrum").Inc()

	// Notify brain ML of the trade result
	a.notifyBrainOfTrade(opp, txHash, profit, blockNum)

	// Publish ExecutionResult to the executor's resultChan so the WS server
	// broadcasts it as a "trade_update" to the frontend.
	a.publishExecutionResult(opp, txHash, profit, blockNum)

	return nil
}

//  CONTRACT CALLS — eth_call (free) and real transactions

// callScanReserves performs a free eth_call to the contract's scanReserves function.
func (a *ArbitrumOnchainExecutor) callScanReserves(ctx context.Context, indices []uint64) ([]OnchainReserveData, error) {
	if len(indices) == 0 {
		return nil, nil
	}

	// Convert uint64 indices to []*big.Int for ABI encoding
	bigIndices := make([]*big.Int, len(indices))
	for i, idx := range indices {
		bigIndices[i] = new(big.Int).SetUint64(idx)
	}

	data, err := a.contractABI.Pack("scanReserves", bigIndices)
	if err != nil {
		return nil, fmt.Errorf("pack scanReserves: %w", err)
	}

	callMsg := ethereum.CallMsg{
		To:   &a.contractAddr,
		Data: data,
	}

	result, err := a.evmClient.CallContract(ctx, callMsg)
	if err != nil {
		return nil, fmt.Errorf("call scanReserves: %w", err)
	}

	// Decode the result
	outputs, err := a.contractABI.Methods["scanReserves"].Outputs.Unpack(result)
	if err != nil {
		return nil, fmt.Errorf("unpack scanReserves: %w", err)
	}

	if len(outputs) == 0 {
		return nil, fmt.Errorf("scanReserves returned no outputs")
	}

	// The output is an array of tuples. go-ethereum ABI unpacks it as []struct.
	// We need to type-assert carefully.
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
			IsStable:     raw.DynamicFee == 1, // In Solidly context: 1 = stable
		}
	}

	return reserves, nil
}

// callSimulateRoute performs a free eth_call to the contract's simulateRoute function.
func (a *ArbitrumOnchainExecutor) callSimulateRoute(ctx context.Context, steps []SwapStepParam, startAmount *big.Int) (*big.Int, error) {
	if len(steps) == 0 {
		return nil, fmt.Errorf("no steps provided for simulation")
	}
	if startAmount == nil || startAmount.Sign() <= 0 {
		return nil, fmt.Errorf("invalid start amount for simulation")
	}

	// Convert SwapStepParam to ABI-compatible tuples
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

	callMsg := ethereum.CallMsg{
		To:   &a.contractAddr,
		Data: data,
		Gas:  5_000_000, // simulation may need substantial gas for multi-hop
	}

	result, err := a.evmClient.CallContract(ctx, callMsg)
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

// sendExecuteWithCheck builds, signs, and sends a real transaction calling executeWithoutCheck.
// Returns the tx hash, profit from the TradeExecuted event, and any error.
func (a *ArbitrumOnchainExecutor) sendExecuteWithCheck(ctx context.Context, params ArbParamsInput) (common.Hash, *big.Int, error) {
	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return common.Hash{}, nil, fmt.Errorf("arbitrum wallet not configured")
	}

	// Build the ABI-encoded call to executeWithoutCheck(ArbParams)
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

	abiParams := abiArbParams{
		FlashToken:  params.FlashToken,
		FlashAmount: safeBigInt(params.FlashAmount),
		Steps:       abiSteps,
		MinProfit:   safeBigInt(params.MinProfit),
		Deadline:    safeBigInt(params.Deadline),
		FlashSource: params.FlashSource,
	}

	callData, err := a.contractABI.Pack("executeWithoutCheck", abiParams)
	if err != nil {
		return common.Hash{}, nil, fmt.Errorf("pack executeWithoutCheck: %w", err)
	}

	// Estimate gas (retry on rate limit)
	callMsg := ethereum.CallMsg{
		From: wallet.Address(),
		To:   &a.contractAddr,
		Data: callData,
	}

	var gasLimit uint64
	for attempt := 0; attempt < 3; attempt++ {
		estimateCtx, estimateCancel := context.WithTimeout(ctx, 2*time.Second)
		gasLimit, err = a.evmClient.EstimateGas(estimateCtx, callMsg)
		estimateCancel()

		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "429") || attempt == 2 {
			return common.Hash{}, nil, fmt.Errorf("estimateGas executeWithoutCheck failed (tx would revert): %w", err)
		}

		logger.Warn("Arbitrum estimateGas rate limited, retrying",
			logger.Int("attempt", attempt+1),
		)
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return common.Hash{}, nil, ctx.Err()
		case <-timer.C:
		}
	}

	// Add 30% gas buffer for flash loan calls
	gasLimit = gasLimit + gasLimit*30/100

	// Minimum gas for flash loan txs on Arbitrum
	const minFlashGas = uint64(500_000)
	if gasLimit < minFlashGas {
		gasLimit = minFlashGas
	}
	// Cap gas
	const maxGasLimit = uint64(10_000_000)
	if gasLimit > maxGasLimit {
		gasLimit = maxGasLimit
	}

	// Get gas price
	gasPriceCtx, gasPriceCancel := context.WithTimeout(ctx, 10*time.Second)
	gasPrice, err := a.evmClient.GetGasPrice(gasPriceCtx)
	gasPriceCancel()
	if err != nil {
		return common.Hash{}, nil, fmt.Errorf("get gas price for executeWithoutCheck: %w", err)
	}

	// Check gas price against maximum
	if a.maxGasPrice.Sign() > 0 && gasPrice.Cmp(a.maxGasPrice) > 0 {
		return common.Hash{}, nil, fmt.Errorf("gas price %s exceeds max %s", gasPrice.String(), a.maxGasPrice.String())
	}

	// Get nonce
	nonceCtx, nonceCancel := context.WithTimeout(ctx, 10*time.Second)
	nonce, err := a.evmClient.GetPendingNonce(nonceCtx, wallet.Address())
	nonceCancel()
	if err != nil {
		return common.Hash{}, nil, fmt.Errorf("get nonce for executeWithoutCheck: %w", err)
	}

	// Build EIP-1559 transaction if possible, otherwise legacy
	var signedTx *types.Transaction
	baseFeeCtx, baseFeeCancel := context.WithTimeout(ctx, 5*time.Second)
	baseFee, baseFeeErr := a.evmClient.GetBaseFee(baseFeeCtx)
	baseFeeCancel()

	if baseFeeErr == nil && baseFee != nil {
		// EIP-1559 transaction (preferred for Arbitrum)
		tipCapCtx, tipCapCancel := context.WithTimeout(ctx, 5*time.Second)
		gasTipCap, tipErr := a.evmClient.GetGasTipCap(tipCapCtx)
		tipCapCancel()
		if tipErr != nil || gasTipCap == nil {
			gasTipCap = big.NewInt(100_000_000) // 0.1 gwei default tip
		}

		// gasFeeCap = 2 * baseFee + gasTipCap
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

		signedTx, err = wallet.SignTransaction(tx)
		if err != nil {
			return common.Hash{}, nil, fmt.Errorf("sign EIP-1559 tx: %w", err)
		}
	} else {
		// Legacy transaction fallback
		// Bump gas price by 10% for priority
		adjustedGas := new(big.Int).Mul(gasPrice, big.NewInt(110))
		adjustedGas.Div(adjustedGas, big.NewInt(100))

		tx := types.NewTx(&types.LegacyTx{
			Nonce:    nonce,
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

	// Send transaction
	txHash, err := a.evmClient.SendTransaction(ctx, signedTx)
	if err != nil {
		return common.Hash{}, nil, fmt.Errorf("send executeWithoutCheck tx: %w", err)
	}

	logger.Info("Arbitrum executeWithoutCheck tx submitted",
		logger.String("tx_hash", txHash.Hex()),
		logger.Uint64("nonce", nonce),
		logger.Uint64("gas_limit", gasLimit),
	)

	// Wait for confirmation
	receipt, err := a.waitForReceipt(ctx, txHash)
	if err != nil {
		return txHash, nil, fmt.Errorf("executeWithoutCheck tx not confirmed: %w", err)
	}

	if receipt.Status == 0 {
		return txHash, nil, fmt.Errorf("executeWithoutCheck tx reverted (block %d, gas used %d)",
			receipt.BlockNumber.Uint64(), receipt.GasUsed)
	}

	// Parse TradeExecuted event from receipt logs
	profit, parseErr := a.parseTradeExecutedEvent(receipt)
	if parseErr != nil {
		logger.Warn("Could not parse TradeExecuted event, tx succeeded but profit unknown",
			logger.String("tx_hash", txHash.Hex()),
			logger.Err(parseErr),
		)
		// Transaction succeeded but we can't parse profit — return zero profit, no error
		return txHash, big.NewInt(0), nil
	}

	return txHash, profit, nil
}

//  OPT-3: PARALLEL PREFETCH + EXECUTE

// prefetchExecutionData fetches nonce, gas price, base fee, and tip cap in parallel.
// Returns results that can be used immediately once simulation confirms profitability.
func (a *ArbitrumOnchainExecutor) prefetchExecutionData(ctx context.Context) *executionPrep {
	prep := &executionPrep{}
	var mu sync.Mutex
	var wg sync.WaitGroup

	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		prep.err = fmt.Errorf("wallet not configured")
		return prep
	}

	wg.Add(3)

	// 1. Nonce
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

	// 2. Gas price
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

	// 3. BaseFee + TipCap (EIP-1559)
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
				prep.gasTipCap = big.NewInt(100_000_000) // 0.1 gwei default
			} else {
				prep.gasTipCap = tipCap
			}
			mu.Unlock()
		}
		// Non-EIP-1559: baseFee stays nil, will use legacy path
	}()

	wg.Wait()
	return prep
}

// sendExecuteWithPrefetch builds and sends a transaction using pre-fetched gas/nonce data.
// Skips redundant sequential RPC calls. Only estimateGas is still sequential.
func (a *ArbitrumOnchainExecutor) sendExecuteWithPrefetch(ctx context.Context, params ArbParamsInput, prep *executionPrep) (common.Hash, *big.Int, error) {
	if prep.err != nil {
		return common.Hash{}, nil, fmt.Errorf("execution prep failed: %w", prep.err)
	}

	wallet := a.evmClient.GetWallet()
	if wallet == nil {
		return common.Hash{}, nil, fmt.Errorf("arbitrum wallet not configured")
	}

	// Build the ABI-encoded call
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

	// EstimateGas — the ONE sequential RPC call (validates tx won't revert)
	callMsg := ethereum.CallMsg{
		From: wallet.Address(),
		To:   &a.contractAddr,
		Data: callData,
	}

	var gasLimit uint64
	for attempt := 0; attempt < 3; attempt++ {
		estimateCtx, estimateCancel := context.WithTimeout(ctx, 2*time.Second)
		gasLimit, err = a.evmClient.EstimateGas(estimateCtx, callMsg)
		estimateCancel()

		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "429") || attempt == 2 {
			return common.Hash{}, nil, fmt.Errorf("estimateGas executeWithoutCheck failed (tx would revert): %w", err)
		}

		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return common.Hash{}, nil, ctx.Err()
		case <-timer.C:
		}
	}

	// Gas buffers (same as original)
	gasLimit = gasLimit + gasLimit*30/100
	const minFlashGas = uint64(500_000)
	if gasLimit < minFlashGas {
		gasLimit = minFlashGas
	}
	const maxGasLimitCap = uint64(10_000_000)
	if gasLimit > maxGasLimitCap {
		gasLimit = maxGasLimitCap
	}

	// Check gas price against maximum (using pre-fetched data)
	if prep.gasPrice != nil && a.maxGasPrice.Sign() > 0 && prep.gasPrice.Cmp(a.maxGasPrice) > 0 {
		return common.Hash{}, nil, fmt.Errorf("gas price %s exceeds max %s",
			prep.gasPrice.String(), a.maxGasPrice.String())
	}

	// Build transaction using pre-fetched nonce, baseFee, gasTipCap
	var signedTx *types.Transaction

	if prep.baseFee != nil {
		// EIP-1559 (preferred for Arbitrum)
		gasTipCap := prep.gasTipCap
		if gasTipCap == nil {
			gasTipCap = big.NewInt(100_000_000) // 0.1 gwei
		}
		gasFeeCap := new(big.Int).Mul(prep.baseFee, big.NewInt(2))
		gasFeeCap.Add(gasFeeCap, gasTipCap)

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
		// Legacy fallback
		gp := prep.gasPrice
		if gp == nil {
			gp = big.NewInt(100_000_000) // 0.1 gwei fallback
		}
		adjustedGas := new(big.Int).Mul(gp, big.NewInt(110))
		adjustedGas.Div(adjustedGas, big.NewInt(100))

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

	// Send transaction
	txHash, err := a.evmClient.SendTransaction(ctx, signedTx)
	if err != nil {
		return common.Hash{}, nil, fmt.Errorf("send executeWithoutCheck tx: %w", err)
	}

	logger.Info("Arbitrum executeWithoutCheck tx submitted",
		logger.String("tx_hash", txHash.Hex()),
		logger.Uint64("nonce", prep.nonce),
		logger.Uint64("gas_limit", gasLimit),
	)

	// Wait for confirmation
	receipt, err := a.waitForReceipt(ctx, txHash)
	if err != nil {
		return txHash, nil, fmt.Errorf("executeWithoutCheck tx not confirmed: %w", err)
	}

	if receipt.Status == 0 {
		return txHash, nil, fmt.Errorf("executeWithoutCheck tx reverted (block %d, gas used %d)",
			receipt.BlockNumber.Uint64(), receipt.GasUsed)
	}

	profit, parseErr := a.parseTradeExecutedEvent(receipt)
	if parseErr != nil {
		logger.Warn("Could not parse TradeExecuted event, tx succeeded but profit unknown",
			logger.String("tx_hash", txHash.Hex()),
			logger.Err(parseErr),
		)
		return txHash, big.NewInt(0), nil
	}

	return txHash, profit, nil
}

//  OPT-2: EVENT-BASED RESERVE CACHE (WebSocket subscription)

// startReserveEventSubscription subscribes to Sync and V3 Swap events for all
// registered pool addresses. Updates eventCache in real-time.
// Gracefully degrades: if WS log subscription is not supported (public RPC),
// stops retrying after 3 failures. OPT-1 (parallel scan) still provides speedup.
func (a *ArbitrumOnchainExecutor) startReserveEventSubscription() {
	defer a.wg.Done()

	backoff := time.Second
	const maxBackoff = 30 * time.Second
	const maxRetries = 3
	failures := 0

	for a.running.Load() {
		err := a.runReserveEventLoop()
		if err == nil || !a.running.Load() {
			return
		}

		failures++
		if failures >= maxRetries {
			logger.Warn("Reserve event subscription not supported by RPC, disabling (OPT-1 parallel scan still active)",
				logger.Err(err),
				logger.Int("failures", failures),
			)
			return // Graceful degradation — OPT-1 + OPT-3 still work
		}

		logger.Warn("Reserve event subscription error, reconnecting",
			logger.Err(err),
			logger.String("backoff", backoff.String()),
			logger.Int("attempt", failures),
		)

		select {
		case <-a.ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// runReserveEventLoop creates a log subscription for Sync/Swap events.
// Subscribes to event topics only (no address filter) because public RPC providers
// reject subscriptions with hundreds of addresses. Filtering by pool address is done
// client-side in handleReserveEvent via poolAddrToIndex lookup.
func (a *ArbitrumOnchainExecutor) runReserveEventLoop() error {
	a.poolAddrIndexMu.RLock()
	poolCount := len(a.poolAddrToIndex)
	a.poolAddrIndexMu.RUnlock()

	if poolCount == 0 {
		// No pools registered yet, wait and retry
		select {
		case <-a.ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
			return fmt.Errorf("no pools registered for event subscription")
		}
	}

	// Subscribe to Sync + V3 Swap events globally (filter by topic only).
	// Client-side filtering in handleReserveEvent checks if address is a registered pool.
	logsCh := make(chan types.Log, 4096)
	query := ethereum.FilterQuery{
		Topics: [][]common.Hash{{syncEventSigOnchain, swapV3EventSigOnchain}},
	}

	sub, err := a.evmClient.SubscribeToLogs(a.ctx, query, logsCh)
	if err != nil {
		return fmt.Errorf("subscribe to pool events: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("Reserve event subscription active (global Sync/Swap filter)",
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

// handleReserveEvent processes a Sync or V3 Swap event and updates the event cache.
func (a *ArbitrumOnchainExecutor) handleReserveEvent(log types.Log) {
	if len(log.Topics) == 0 {
		return
	}

	// Look up pool index from address
	a.poolAddrIndexMu.RLock()
	poolIndex, ok := a.poolAddrToIndex[log.Address]
	a.poolAddrIndexMu.RUnlock()
	if !ok {
		return
	}

	switch log.Topics[0] {
	case syncEventSigOnchain:
		// V2/Solidly Sync: data = reserve0(uint112) + reserve1(uint112)
		if len(log.Data) < 64 {
			return
		}
		reserve0 := new(big.Int).SetBytes(log.Data[:32])
		reserve1 := new(big.Int).SetBytes(log.Data[32:64])

		cached := &CachedReserve{
			Data: OnchainReserveData{
				PoolIndex: poolIndex,
				Success:   true,
				Reserve0:  reserve0,
				Reserve1:  reserve1,
			},
			BlockNumber: log.BlockNumber,
			UpdatedAt:   time.Now(),
		}

		a.eventCacheMu.Lock()
		// never overwrite newer data with older block's event
		if existing, ok := a.eventCache[poolIndex]; ok && log.BlockNumber < existing.BlockNumber {
			a.eventCacheMu.Unlock()
			return
		}
		a.eventCache[poolIndex] = cached
		a.eventCacheMu.Unlock()

	case swapV3EventSigOnchain:
		// V3 Swap: data = amount0(int256) + amount1(int256) + sqrtPriceX96(uint160) + liquidity(uint128) + tick(int24)
		if len(log.Data) < 160 {
			return
		}
		sqrtPriceX96 := new(big.Int).SetBytes(log.Data[64:96])
		liquidity := new(big.Int).SetBytes(log.Data[96:128])
		tickRaw := new(big.Int).SetBytes(log.Data[128:160])
		tick := int32(tickRaw.Int64())

		cached := &CachedReserve{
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

		a.eventCacheMu.Lock()
		// never overwrite newer data with older block's event
		if existing, ok := a.eventCache[poolIndex]; ok && log.BlockNumber < existing.BlockNumber {
			a.eventCacheMu.Unlock()
			return
		}
		a.eventCache[poolIndex] = cached
		a.eventCacheMu.Unlock()
	}
}

//  HELPERS

// waitForReceipt waits for a transaction receipt with polling.
func (a *ArbitrumOnchainExecutor) waitForReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error) {
	const pollInterval = 100 * time.Millisecond // L2 blocks are 250ms, poll fast
	const maxWait = 30 * time.Second

	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("receipt timeout after %s for tx %s", maxWait, txHash.Hex())
		case <-ticker.C:
			receiptCtx, receiptCancel := context.WithTimeout(ctx, 5*time.Second)
			receipt, err := a.evmClient.GetTransactionReceipt(receiptCtx, txHash.Hex())
			receiptCancel()

			if err != nil {
				// "not found" is expected while tx is pending
				if strings.Contains(err.Error(), "not found") {
					continue
				}
				// Other errors — keep trying
				logger.Debug("Arbitrum receipt poll error",
					logger.String("tx_hash", txHash.Hex()),
					logger.Err(err),
				)
				continue
			}
			if receipt == nil {
				continue
			}
			return receipt, nil
		}
	}
}

// parseTradeExecutedEvent extracts profit from the TradeExecuted event in receipt logs.
// Event signature: TradeExecuted(uint256 indexed tradeId, address flashToken, uint256 flashAmount, uint256 profit, uint8 hops, uint256 gasUsed)
func (a *ArbitrumOnchainExecutor) parseTradeExecutedEvent(receipt *types.Receipt) (*big.Int, error) {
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

		// Decode non-indexed fields from Data:
		// flashToken(address), flashAmount(uint256), profit(uint256), hops(uint8), gasUsed(uint256)
		values, err := tradeExecutedEvent.Inputs.NonIndexed().Unpack(vLog.Data)
		if err != nil {
			return nil, fmt.Errorf("unpack TradeExecuted event: %w", err)
		}

		// Non-indexed fields order: flashToken, flashAmount, profit, hops, gasUsed
		// profit is index 2 in non-indexed (flashToken=0, flashAmount=1, profit=2)
		if len(values) < 3 {
			return nil, fmt.Errorf("TradeExecuted event has %d non-indexed values, expected at least 3", len(values))
		}

		profit, ok := values[2].(*big.Int)
		if !ok {
			return nil, fmt.Errorf("TradeExecuted profit field is not *big.Int, got %T", values[2])
		}

		logger.Debug("Arbitrum TradeExecuted event parsed",
			logger.String("profit_wei", profit.String()),
			logger.String("tx_hash", receipt.TxHash.Hex()),
		)

		return profit, nil
	}

	return nil, fmt.Errorf("TradeExecuted event not found in receipt logs (tx %s)", receipt.TxHash.Hex())
}

// notifyBrainOfTrade sends the trade result to the brain ML system for learning.
func (a *ArbitrumOnchainExecutor) notifyBrainOfTrade(opp *ArbitrumOpportunity, txHash common.Hash, profit *big.Int, blockNum uint64) {
	callback := a.executor.GetTradeCallback()
	if callback == nil {
		return
	}

	profitDec := decimal.Zero
	if profit != nil {
		profitDec = decimal.NewFromBigInt(profit, -18) // Assuming 18 decimals for flash token
	}

	tradeResult := &TradeResult{
		ID:             txHash.Hex(),
		PathID:         opp.Route,
		Chain:          "arbitrum",
		TxHash:         txHash.Hex(),
		ActualProfit:   profitDec,
		ExpectedProfit: opp.ProfitUSD,
		Success:        true,
		Timestamp:      time.Now(),
	}

	// Build token path and pools from steps
	tokenPath := make([]string, 0, len(opp.Steps)+1)
	pools := make([]string, 0, len(opp.Steps))
	dexes := make([]string, 0, len(opp.Steps))

	a.poolsMu.RLock()
	for _, step := range opp.Steps {
		if step.PoolIndex != nil {
			idx := step.PoolIndex.Uint64()
			if int(idx) < len(a.pools) {
				pool := a.pools[idx]
				pools = append(pools, pool.Pool.Hex())
				dexes = append(dexes, poolTypeName(pool.PoolType))

				if step.ZeroForOne {
					tokenPath = append(tokenPath, pool.Token0.Hex())
				} else {
					tokenPath = append(tokenPath, pool.Token1.Hex())
				}
			}
		}
	}
	a.poolsMu.RUnlock()

	// Add final token
	if len(opp.Steps) > 0 && opp.Steps[len(opp.Steps)-1].PoolIndex != nil {
		a.poolsMu.RLock()
		lastIdx := opp.Steps[len(opp.Steps)-1].PoolIndex.Uint64()
		if int(lastIdx) < len(a.pools) {
			lastPool := a.pools[lastIdx]
			if opp.Steps[len(opp.Steps)-1].ZeroForOne {
				tokenPath = append(tokenPath, lastPool.Token1.Hex())
			} else {
				tokenPath = append(tokenPath, lastPool.Token0.Hex())
			}
		}
		a.poolsMu.RUnlock()
	}

	tradeResult.Pools = pools
	tradeResult.DEXes = dexes
	tradeResult.TokenPath = tokenPath

	if opp.FlashAmount != nil {
		tradeResult.AmountIn = decimal.NewFromBigInt(opp.FlashAmount, -18)
	}
	if profit != nil && opp.FlashAmount != nil {
		tradeResult.AmountOut = decimal.NewFromBigInt(new(big.Int).Add(opp.FlashAmount, profit), -18)
	}

	// Calculate profit percentage
	if !tradeResult.AmountIn.IsZero() {
		tradeResult.ProfitPct = tradeResult.ActualProfit.Div(tradeResult.AmountIn).Mul(decimal.NewFromInt(100))
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("panic in brain callback",
					logger.Any("recover", r),
				)
			}
		}()
		callback(tradeResult)
	}()
}

// arbGasInfoPrecompile is the Arbitrum ArbGasInfo precompile address.
// Used to query getL1BaseFeeEstimate() for accurate L1 data fee calculations.
var arbGasInfoPrecompile = common.HexToAddress("0x000000000000000000000000000000000000006C")

// refreshArbitrumL1Fee fetches the L1 base fee from the ArbGasInfo precompile.
// Results are cached for 12 seconds (~4 Arbitrum L2 blocks) to avoid excessive RPC calls.
// Safe for concurrent use.
func (a *ArbitrumOnchainExecutor) refreshArbitrumL1Fee() {
	a.l1FeeMu.RLock()
	lastUpdate := a.l1FeeUpdate
	a.l1FeeMu.RUnlock()

	// Cache for 12 seconds
	if time.Since(lastUpdate) < 12*time.Second {
		return
	}

	if a.evmClient == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// getL1BaseFeeEstimate() selector = 0xf5d6ded7
	selector := common.Hex2Bytes("f5d6ded7")

	result, err := a.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &arbGasInfoPrecompile,
		Data: selector,
	})
	if err != nil {
		logger.Debug("Failed to fetch L1 base fee from ArbGasInfo precompile",
			logger.Err(err),
		)
		return
	}
	if len(result) < 32 {
		return
	}

	l1BaseFee := new(big.Int).SetBytes(result[:32])

	a.l1FeeMu.Lock()
	a.l1BaseFee = l1BaseFee
	a.l1FeeUpdate = time.Now()
	a.l1FeeMu.Unlock()

	logger.Debug("Refreshed Arbitrum L1 base fee from ArbGasInfo",
		logger.String("l1_base_fee_wei", l1BaseFee.String()),
	)
}

// getL1BaseFee returns the cached L1 base fee, or nil if not yet fetched.
func (a *ArbitrumOnchainExecutor) getL1BaseFee() *big.Int {
	a.l1FeeMu.RLock()
	defer a.l1FeeMu.RUnlock()
	if a.l1BaseFee != nil {
		return new(big.Int).Set(a.l1BaseFee)
	}
	return nil
}

// publishExecutionResult converts an on-chain trade result to ExecutionResult
// and pushes it to the executor's resultChan for WS broadcast to the frontend.
func (a *ArbitrumOnchainExecutor) publishExecutionResult(opp *ArbitrumOpportunity, txHash common.Hash, profit *big.Int, blockNum uint64) {
	if a.executor == nil {
		return
	}

	// Determine flash token decimals
	flashDecimals := int32(18) // default for WETH
	if g := a.graph; g != nil {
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
		Chain:           "arbitrum",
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

// safeBigInt returns a non-nil *big.Int (returns zero if input is nil).
func safeBigInt(v *big.Int) *big.Int {
	if v == nil {
		return big.NewInt(0)
	}
	return new(big.Int).Set(v)
}

// bigIntToString safely converts a *big.Int to string (returns "0" if nil).
func bigIntToString(v *big.Int) string {
	if v == nil {
		return "0"
	}
	return v.String()
}

// poolTypeName returns a human-readable name for a pool type.
func poolTypeName(pt uint8) string {
	switch pt {
	case 0:
		return "UniswapV2"
	case 1:
		return "UniswapV3"
	case 2:
		return "Solidly"
	case 3:
		return "Algebra"
	case 4:
		return "LiquidityBook"
	case 5:
		return "BalancerV3"
	case 6:
		return "Fluid"
	default:
		return "Unknown"
	}
}

// Read-only accessors for MEV module

// GetPoolsSnapshot returns a copy of all registered pools (thread-safe).
func (a *ArbitrumOnchainExecutor) GetPoolsSnapshot() []OnchainPoolInfo {
	a.poolsMu.RLock()
	defer a.poolsMu.RUnlock()
	cpy := make([]OnchainPoolInfo, len(a.pools))
	copy(cpy, a.pools)
	return cpy
}

// GetReserveForPool returns the freshest reserve data for a pool index.
// Checks event cache first (real-time), falls back to scan-based reserves.
func (a *ArbitrumOnchainExecutor) GetReserveForPool(poolIndex uint64) (*OnchainReserveData, bool) {
	// Event cache is fresher
	a.eventCacheMu.RLock()
	cached, ok := a.eventCache[poolIndex]
	a.eventCacheMu.RUnlock()
	if ok {
		data := cached.Data
		return &data, true
	}
	// Fallback to scan-based reserves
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

// GetAllReservesSnapshot returns a merged map of all reserves.
// Event cache takes priority over scan-based reserves (it's fresher).
func (a *ArbitrumOnchainExecutor) GetAllReservesSnapshot() map[uint64]*OnchainReserveData {
	result := make(map[uint64]*OnchainReserveData, 2048)
	// First: scan-based reserves (base layer)
	a.reservesMu.RLock()
	for i := range a.reserves {
		data := a.reserves[i]
		result[data.PoolIndex] = &data
	}
	a.reservesMu.RUnlock()
	// Second: event cache (overrides, fresher)
	a.eventCacheMu.RLock()
	for idx, cached := range a.eventCache {
		data := cached.Data
		result[idx] = &data
	}
	a.eventCacheMu.RUnlock()
	return result
}
