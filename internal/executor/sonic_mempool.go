package executor

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"neuroarb/pkg/logger"
)

//  SONIC MEMPOOL SCANNER — POOL-ADDRESS TRIGGER APPROACH
//
//  Same approach as Avalanche mempool scanner but tuned for Sonic:
//    - 0.5s block time (fastest chain) → 30ms rate limit between arb triggers
//    - No Snowsight, no MEV Zone — pure local WS newPendingTransactions
//    - Pool-address trigger: scan tx.To + calldata for known pool addresses
//    - On match: overlay FRESH reserves → full arb search → sim → fire-and-forget
//
//  Pipeline: hash → fetch TX → scan pools → rate limit → fresh reserves →
//            FindProfitableByHops → sim → pre-flight → sign → send

// SonicMempoolScanner watches pending txs for pool interactions and triggers arb search.
type SonicMempoolScanner struct {
	executor *SonicOnchainExecutor

	// Deduplication: recently seen tx hashes
	seenTxs   map[common.Hash]time.Time
	seenTxsMu sync.Mutex

	// Rate limiter: don't trigger arb search more often than 30ms (Sonic 0.5s blocks)
	lastTrigger   time.Time
	lastTriggerMu sync.Mutex

	// Semaphore to limit concurrent mempool processing goroutines.
	// Prevents burst of pending txs from spawning thousands of goroutines.
	mempoolSem chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Stats (atomic counters)
	totalPending atomic.Uint64 // total pending tx hashes received
	totalMatched atomic.Uint64 // txs matching a known pool address
	totalScanned atomic.Uint64 // arb searches triggered
	totalArbs    atomic.Uint64 // arb opportunities found
	totalSent    atomic.Uint64 // arb txs sent
	totalDropped atomic.Uint64 // dropped due to goroutine limit
	totalDecoded atomic.Uint64 // pending swaps successfully decoded (backrun path)
	totalBackrun atomic.Uint64 // times backrun path was used (postSwapReserves != nil)

	// Pair index: pairKey → []poolIndex for O(1) pool lookup by token pair
	pairIndex   map[[40]byte][]uint64
	pairIndexMu sync.RWMutex

	// Known DEX router addresses — tx.To matching triggers decode path
	knownRouters map[common.Address]string

	// Pool discovery from mempool: discover pools for unknown token pairs
	discoveryQueue     chan [2]common.Address
	discoveryAttempted sync.Map // [2]common.Address → time.Time (dedup TTL 5 min)

	// Pool discovery stats (atomic)
	totalDiscoveryTried atomic.Uint64
	totalDiscovered     atomic.Uint64

	// Zero pending TX warning (Sonic node may not support txpool)
	zeroPendingWarned atomic.Bool
}

// sonicKnownRouters returns a map of known DEX router addresses on Sonic.
// Sources: official docs of each DEX, verified on SonicScan.
func sonicKnownRouters() map[common.Address]string {
	return map[common.Address]string{
		// Shadow (Solidly fork — primary DEX on Sonic)
		common.HexToAddress("0x1D368773735ee1E678950B7A97bcA2CafB330CDc"): "Shadow Router",
		common.HexToAddress("0x5543c6176FEb9B4b179078205d7C29EEa2e2d695"): "Shadow Swap Router",
		// Equalizer (Solidly fork)
		common.HexToAddress("0xcC6169aA1E879d3a4227536671F85afdb2d23fAD"): "Equalizer Router V3",
		common.HexToAddress("0x7635cD591CFE965bE8beC60Da6eA69b6dcD27e4b"): "Equalizer Router V2",
		// SpookySwap V2 (UniV2 fork)
		common.HexToAddress("0xa6AD18C2aC47803E193F75c3677b14BF19B94883"): "SpookySwap V2 Router",
		// SpookySwap V3
		common.HexToAddress("0x0C2BC01d435CfEb2DC6Ad7cEC0E473e2DBaBdd87"): "SpookySwap V3 Router",
		// SwapX (Algebra V4 fork)
		common.HexToAddress("0x0FeEE982e3C820E428C94966e4bADA94Fb95c5d7"): "SwapX Router",
		// Shadow CL (Ramses CL — concentrated liquidity)
		common.HexToAddress("0x3D4a5908C66e51D40A38b64c26528e73755Ed95e"): "Shadow CL Router",

		// DEX Aggregators (high volume, decode via pool scan fallback)
		// Odos V3 Router
		common.HexToAddress("0xaC041Df48dF9791B0654f1Dbbf2CC8450C5f2e9D"): "Odos V3 Router",
		// KyberSwap Meta Aggregation Router V2
		common.HexToAddress("0x6131B5fae19EA4f9D964eAc0408E4408b66337b5"): "KyberSwap Aggregator",
		// Banana Gun Router
		common.HexToAddress("0xDC13700Db7F7CdA382e10DbA643574abDeD4FD5b"): "Banana Gun Router",
		// 1inch Aggregation Router V6 (same address across all EVM chains)
		common.HexToAddress("0x111111125421cA6dc452d289314280a0f8842A65"): "1inch V6 Router",
	}
}

// NewSonicMempoolScanner creates a mempool scanner for the Sonic chain.
func NewSonicMempoolScanner(executor *SonicOnchainExecutor) (*SonicMempoolScanner, error) {
	ms := &SonicMempoolScanner{
		executor:       executor,
		seenTxs:        make(map[common.Hash]time.Time),
		mempoolSem:     make(chan struct{}, 50), // max 50 concurrent mempool goroutines
		pairIndex:      make(map[[40]byte][]uint64),
		discoveryQueue: make(chan [2]common.Address, 500),
		knownRouters:   sonicKnownRouters(),
	}
	ms.RebuildPairIndex()
	return ms, nil
}

// Start begins the mempool scanning loop.
func (m *SonicMempoolScanner) Start() {
	m.ctx, m.cancel = context.WithCancel(m.executor.ctx)

	m.wg.Add(3)
	go m.mempoolLoop()
	go m.cleanupLoop()
	go m.poolDiscoveryWorker()

	logger.Info("[SONIC-MEMPOOL] scanner started",
		logger.String("mode", "pool-address trigger"),
		logger.String("rate_limit", "30ms"),
		logger.Int("semaphore", 50),
	)
}

// Stop gracefully shuts down the mempool scanner.
func (m *SonicMempoolScanner) Stop() {
	m.cancel()
	m.wg.Wait()

	logger.Info("[SONIC-MEMPOOL] scanner stopped",
		logger.Uint64("total_pending", m.totalPending.Load()),
		logger.Uint64("total_matched", m.totalMatched.Load()),
		logger.Uint64("total_scanned", m.totalScanned.Load()),
		logger.Uint64("total_arbs", m.totalArbs.Load()),
		logger.Uint64("total_sent", m.totalSent.Load()),
		logger.Uint64("total_dropped", m.totalDropped.Load()),
	)
}

//  MAIN LOOP

// mempoolLoop reconnects to the WS subscription with exponential backoff.
func (m *SonicMempoolScanner) mempoolLoop() {
	defer m.wg.Done()

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		select {
		case <-m.ctx.Done():
			return
		default:
		}

		startTime := time.Now()
		err := m.runSubscription()
		if err == nil {
			return
		}
		// If subscription ran for >5s before failing, it was working — reset backoff
		if time.Since(startTime) > 5*time.Second {
			backoff = time.Second
		}

		select {
		case <-m.ctx.Done():
			return
		default:
		}

		logger.Warn("[SONIC-MEMPOOL] subscription error, reconnecting",
			logger.Err(err),
			logger.String("backoff", backoff.String()),
		)

		timer := time.NewTimer(backoff)
		select {
		case <-m.ctx.Done():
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

// runSubscription creates a newPendingTransactions WS subscription and processes hashes.
func (m *SonicMempoolScanner) runSubscription() error {
	pool := m.executor.evmClient.GetPool()
	if pool == nil {
		return fmt.Errorf("EVM client pool is nil")
	}

	rpcClient, err := pool.GetWebSocketRPCClient()
	if err != nil {
		return fmt.Errorf("get WebSocket RPC client for Sonic mempool: %w", err)
	}

	// Subscribe to newPendingTransactions — returns tx hashes
	txHashCh := make(chan common.Hash, 256)
	sub, err := rpcClient.EthSubscribe(m.ctx, txHashCh, "newPendingTransactions")
	if err != nil {
		return fmt.Errorf("eth_subscribe newPendingTransactions (Sonic): %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("[SONIC-MEMPOOL] newPendingTransactions subscription active")

	for {
		select {
		case <-m.ctx.Done():
			return nil

		case err := <-sub.Err():
			if err != nil {
				return fmt.Errorf("Sonic mempool subscription error: %w", err)
			}
			return fmt.Errorf("Sonic mempool subscription closed")

		case txHash := <-txHashCh:
			m.totalPending.Add(1)

			// Dedup check
			if m.isDuplicate(txHash) {
				continue
			}

			// Use semaphore to limit concurrent goroutines.
			// If full, skip this tx to avoid unbounded goroutine growth.
			select {
			case m.mempoolSem <- struct{}{}:
				go func(hash common.Hash) {
					defer func() { <-m.mempoolSem }()
					defer func() {
						if r := recover(); r != nil {
							logger.Error("[SONIC-MEMPOOL] processPendingTx panic",
								logger.String("tx", hash.Hex()[:14]),
								logger.Any("recover", r),
							)
						}
					}()
					m.processPendingTx(hash)
				}(txHash)
			default:
				m.totalDropped.Add(1)
			}
		}
	}
}

//  TX PROCESSING — POOL ADDRESS SCAN

// processPendingTx fetches a pending tx and scans for known pool addresses.
func (m *SonicMempoolScanner) processPendingTx(txHash common.Hash) {
	pipelineStart := time.Now()

	// Fetch full tx from local node
	fetchCtx, fetchCancel := context.WithTimeout(m.ctx, 500*time.Millisecond)
	tx, isPending, err := m.executor.evmClient.GetTransactionByHash(fetchCtx, txHash)
	fetchCancel()

	if err != nil || tx == nil || !isPending {
		return
	}

	fetchMs := float64(time.Since(pipelineStart).Microseconds()) / 1000.0

	// Scan tx.To and calldata for known pool addresses
	matchStart := time.Now()
	matchedPools := m.scanForPoolAddresses(tx)
	matchMs := float64(time.Since(matchStart).Microseconds()) / 1000.0

	// Also check if tx targets a known DEX router (for Solidly-style swaps that
	// don't contain pool addresses in calldata — they pass token addresses instead)
	isRouterTx := false
	routerName := ""
	if to := tx.To(); to != nil {
		if name, ok := m.knownRouters[*to]; ok {
			isRouterTx = true
			routerName = name
		}
	}

	if len(matchedPools) == 0 && !isRouterTx {
		return
	}

	m.totalMatched.Add(1)

	// Log selector for decode debugging
	selHex := "none"
	if data := tx.Data(); len(data) >= 4 {
		selHex = fmt.Sprintf("0x%x", data[:4])
	}
	toAddr := "nil"
	if to := tx.To(); to != nil {
		toAddr = to.Hex()[:10]
	}
	logger.Debug("[SONIC-MEMPOOL] step=pool_match",
		logger.String("tx", txHash.Hex()[:14]),
		logger.Int("pools_matched", len(matchedPools)),
		logger.Bool("is_router", isRouterTx),
		logger.String("router", routerName),
		logger.String("selector", selHex),
		logger.String("to", toAddr),
		logger.String("fetch_ms", fmt.Sprintf("%.2f", fetchMs)),
		logger.String("match_ms", fmt.Sprintf("%.2f", matchMs)),
	)

	// Rate limit: don't trigger more than once per 30ms (Sonic has 0.5s blocks)
	m.lastTriggerMu.Lock()
	if time.Since(m.lastTrigger) < 30*time.Millisecond {
		m.lastTriggerMu.Unlock()
		return
	}
	m.lastTrigger = time.Now()
	m.lastTriggerMu.Unlock()

	// Trigger arb search with fresh reserves
	m.triggerArbScan(txHash, tx, matchedPools, pipelineStart)
}

// scanForPoolAddresses scans tx.To and calldata for addresses of known pools.
// Returns matched pool indices. Uses executor.poolAddrToIndex for O(1) lookup.
func (m *SonicMempoolScanner) scanForPoolAddresses(tx *types.Transaction) []uint64 {
	m.executor.poolAddrIndexMu.RLock()
	defer m.executor.poolAddrIndexMu.RUnlock()

	if len(m.executor.poolAddrToIndex) == 0 {
		return nil
	}

	matched := make(map[uint64]struct{})

	// Check tx.To
	if to := tx.To(); to != nil {
		if poolIdx, ok := m.executor.poolAddrToIndex[*to]; ok {
			matched[poolIdx] = struct{}{}
		}
	}

	// Scan calldata for 20-byte addresses in ABI-encoded 32-byte words.
	// ABI encoding places addresses in bytes [12:32] of each 32-byte word.
	data := tx.Data()
	if len(data) > 4 { // skip 4-byte method selector
		payload := data[4:]
		for offset := 0; offset+32 <= len(payload); offset += 32 {
			word := payload[offset : offset+32]
			// ABI-encoded address: first 12 bytes are zero, last 20 are the address
			isAddr := true
			for i := 0; i < 12; i++ {
				if word[i] != 0 {
					isAddr = false
					break
				}
			}
			if !isAddr {
				continue
			}
			addr := common.BytesToAddress(word[12:32])
			if addr == (common.Address{}) {
				continue
			}
			if poolIdx, ok := m.executor.poolAddrToIndex[addr]; ok {
				matched[poolIdx] = struct{}{}
			}
		}
	}

	if len(matched) == 0 {
		return nil
	}

	result := make([]uint64, 0, len(matched))
	for idx := range matched {
		result = append(result, idx)
	}
	return result
}

//  ARB SEARCH WITH FRESH RESERVES

// triggerArbScan decodes the pending swap, simulates post-swap reserves,
// and searches for backrun arbitrage on the modified state.
func (m *SonicMempoolScanner) triggerArbScan(
	txHash common.Hash,
	tx *types.Transaction,
	matchedPools []uint64,
	pipelineStart time.Time,
) {
	m.totalScanned.Add(1)

	g := m.executor.graph.Load()
	if g == nil {
		return
	}

	m.executor.lastBaseFeeMu.RLock()
	baseFee := m.executor.lastBaseFee
	m.executor.lastBaseFeeMu.RUnlock()
	if baseFee == nil || baseFee.Sign() <= 0 {
		return
	}

	// Build reserves + pools snapshots from persistent state
	reserveStart := time.Now()

	m.executor.persistentReservesMu.RLock()
	reservesMap := make(map[uint64]*OnchainReserveData, len(m.executor.persistentReserves))
	for pidx, data := range m.executor.persistentReserves {
		d := data
		reservesMap[pidx] = &d
	}
	m.executor.persistentReservesMu.RUnlock()

	if len(reservesMap) == 0 {
		return
	}

	m.executor.poolsMu.RLock()
	poolsMap := make(map[uint64]*OnchainPoolInfo, len(m.executor.pools))
	for i := range m.executor.pools {
		p := m.executor.pools[i]
		poolsMap[p.Index] = &p
	}
	m.executor.poolsMu.RUnlock()

	// Get Sonic price USD
	sonicPriceUSD := m.executor.getSonicPriceUSD(g, reservesMap, poolsMap)
	if sonicPriceUSD.IsZero() {
		return
	}

	// Try to decode pending swap and simulate post-swap reserves (BACKRUN path)
	pendingSwap := m.decodePendingSwap(tx)
	var postSwapReserves map[uint64]*OnchainReserveData
	var affectedPools []uint64

	if pendingSwap != nil && len(pendingSwap.Path) >= 2 && pendingSwap.AmountIn != nil && pendingSwap.AmountIn.Sign() > 0 {
		m.totalDecoded.Add(1)
		postSwapReserves, affectedPools = m.applySwapImpact(pendingSwap, reservesMap, poolsMap)
		if postSwapReserves != nil {
			m.totalBackrun.Add(1)
		}
	} else if pendingSwap == nil {
		// Log unknown selector for matched TX to help add missing decoders
		if data := tx.Data(); len(data) >= 4 {
			selHex := fmt.Sprintf("0x%x", data[:4])
			toHex := "nil"
			if to := tx.To(); to != nil {
				toHex = to.Hex()[:10]
			}
			logger.Info("[SONIC-MEMPOOL] undecoded selector",
				logger.String("selector", selHex),
				logger.String("to", toHex),
				logger.Int("data_len", len(data)),
			)
		}
	}

	reserveMs := float64(time.Since(reserveStart).Microseconds()) / 1000.0

	// Build blacklist/skip snapshots
	blockNum := m.executor.lastBlock.Load()

	blacklist := make(map[common.Address]struct{})
	m.executor.blacklistedTokensMu.RLock()
	for addr, expiry := range m.executor.blacklistedTokens {
		if time.Now().Before(expiry) {
			blacklist[addr] = struct{}{}
		}
	}
	m.executor.blacklistedTokensMu.RUnlock()
	m.executor.permanentBlacklistMu.RLock()
	for addr := range m.executor.permanentBlacklist {
		blacklist[addr] = struct{}{}
	}
	m.executor.permanentBlacklistMu.RUnlock()

	skipRoutes := make(map[string]struct{})
	m.executor.sessionBlacklistRoutesMu.RLock()
	for rk := range m.executor.sessionBlacklistRoutes {
		skipRoutes[rk] = struct{}{}
	}
	m.executor.sessionBlacklistRoutesMu.RUnlock()
	m.executor.failedRoutesMu.RLock()
	for rk, entry := range m.executor.failedRoutes {
		cooldown := getRouteCooldownFromConfig(&m.executor.config.Executor, entry.Reason, entry.Count)
		if blockNum < entry.Block+cooldown {
			skipRoutes[rk] = struct{}{}
		}
	}
	m.executor.failedRoutesMu.RUnlock()

	var allOpps []*SonicOpportunity

	if postSwapReserves != nil && len(affectedPools) > 0 {
		// BACKRUN PATH: evaluate only routes through affected pools on post-swap reserves
		g.BuildPriceCache(sonicPriceUSD, postSwapReserves, poolsMap)
		// Supplement with DexScreener prices
		m.executor.dexScreenerPricesMu.RLock()
		if len(m.executor.dexScreenerPrices) > 0 {
			g.priceCacheMu.Lock()
			if g.priceCache != nil {
				for addr, price := range m.executor.dexScreenerPrices {
					if _, exists := g.priceCache[addr]; !exists {
						g.priceCache[addr] = price
					}
				}
			}
			g.priceCacheMu.Unlock()
		}
		m.executor.dexScreenerPricesMu.RUnlock()

		allOpps = g.FindOpportunitiesForChangedPools(
			affectedPools,
			postSwapReserves, poolsMap,
			m.executor.minProfitAfterGas, sonicPriceUSD,
			m.executor.maxFlashAmountUSD, baseFee,
			blacklist, skipRoutes,
		)
		g.ClearPriceCache()

		if len(allOpps) > 0 {
			logger.Info("[SONIC-MEMPOOL] backrun_opps",
				logger.String("tx", txHash.Hex()[:14]),
				logger.Int("opps", len(allOpps)),
				logger.Int("affected_pools", len(affectedPools)),
				logger.String("method", pendingSwap.Method),
				logger.String("amount_in", pendingSwap.AmountIn.String()),
			)
		}
	} else {
		// FALLBACK: evaluate only routes through matched pools on current reserves
		g.BuildPriceCache(sonicPriceUSD, reservesMap, poolsMap)
		m.executor.dexScreenerPricesMu.RLock()
		if len(m.executor.dexScreenerPrices) > 0 {
			g.priceCacheMu.Lock()
			if g.priceCache != nil {
				for addr, price := range m.executor.dexScreenerPrices {
					if _, exists := g.priceCache[addr]; !exists {
						g.priceCache[addr] = price
					}
				}
			}
			g.priceCacheMu.Unlock()
		}
		m.executor.dexScreenerPricesMu.RUnlock()

		// Convert matchedPools uint64 slice for changed pools lookup
		allOpps = g.FindOpportunitiesForChangedPools(
			matchedPools,
			reservesMap, poolsMap,
			m.executor.minProfitAfterGas, sonicPriceUSD,
			m.executor.maxFlashAmountUSD, baseFee,
			blacklist, skipRoutes,
		)
		g.ClearPriceCache()
	}

	arbMs := float64(time.Since(reserveStart).Microseconds()) / 1000.0
	totalMs := float64(time.Since(pipelineStart).Microseconds()) / 1000.0

	if len(allOpps) == 0 {
		logger.Debug("[SONIC-MEMPOOL] no_opps",
			logger.String("tx", txHash.Hex()[:14]),
			logger.Bool("backrun", postSwapReserves != nil),
			logger.Int("matched_pools", len(matchedPools)),
			logger.Int("affected_pools", len(affectedPools)),
			logger.String("reserve_ms", fmt.Sprintf("%.2f", reserveMs)),
			logger.String("arb_ms", fmt.Sprintf("%.2f", arbMs)),
			logger.String("total_ms", fmt.Sprintf("%.2f", totalMs)),
		)
		return
	}

	// Pick best opportunity
	var best *SonicOpportunity
	for _, opp := range allOpps {
		if best == nil || opp.ProfitUSD.GreaterThan(best.ProfitUSD) {
			best = opp
		}
	}

	m.totalArbs.Add(uint64(len(allOpps)))

	logger.Info("[SONIC-MEMPOOL] step=arb_found",
		logger.String("tx", txHash.Hex()[:14]),
		logger.String("route", best.Route),
		logger.String("profit_usd", best.ProfitUSD.StringFixed(4)),
		logger.Int("opps", len(allOpps)),
		logger.Bool("backrun", postSwapReserves != nil),
		logger.String("reserve_ms", fmt.Sprintf("%.2f", reserveMs)),
		logger.String("arb_ms", fmt.Sprintf("%.2f", arbMs)),
		logger.String("total_ms", fmt.Sprintf("%.2f", totalMs)),
	)

	// Build PendingSwapInfo for gas pricing (use pending tx's gas params)
	swap := &PendingSwapInfo{
		TxHash:    txHash,
		GasPrice:  tx.GasPrice(),
		GasTipCap: tx.GasTipCap(),
		GasFeeCap: tx.GasFeeCap(),
	}
	m.fireAndForgetArb(best, swap, g, pipelineStart)
}

//  BACKRUN: DECODE PENDING SWAP + SIMULATE POST-SWAP RESERVES

// decodePendingSwap extracts swap parameters from a pending transaction.
// Supports standard V2 router methods (swapExactTokensForTokens, etc.)
// and V3 router methods (exactInputSingle, exactInput).
func (m *SonicMempoolScanner) decodePendingSwap(tx *types.Transaction) *PendingSwap {
	data := tx.Data()
	if len(data) < 4 {
		return nil
	}

	selector := data[:4]
	calldata := data[4:]

	gasPrice := tx.GasPrice()
	if gasPrice == nil || gasPrice.Sign() == 0 {
		gasPrice = tx.GasFeeCap()
	}
	if gasPrice == nil {
		m.executor.lastBaseFeeMu.RLock()
		bf := m.executor.lastBaseFee
		m.executor.lastBaseFeeMu.RUnlock()
		if bf != nil && bf.Sign() > 0 {
			gasPrice = new(big.Int).Set(bf)
		} else {
			gasPrice = big.NewInt(1_000_000_000) // 1 gwei fallback (Sonic typical) // 50 gwei fallback only if no data
		}
	}

	swap := &PendingSwap{
		TxHash:   tx.Hash(),
		GasPrice: gasPrice,
	}
	if to := tx.To(); to != nil {
		swap.Router = *to
	}

	// V2 selectors (standard across all UniswapV2-fork routers)
	switch {
	case matchSelector(selector, 0x38, 0xed, 0x17, 0x39): // swapExactTokensForTokens
		swap.Method = "swapExactTokensForTokens"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		pathOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	case matchSelector(selector, 0x5c, 0x11, 0xd7, 0x95): // swapExactTokensForTokensSupportingFeeOnTransferTokens
		swap.Method = "swapExactTokensForTokensSupportingFeeOnTransferTokens"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		pathOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	case matchSelector(selector, 0x7f, 0xf3, 0x6a, 0xb5): // swapExactETHForTokens
		swap.Method = "swapExactETHForTokens"
		if len(calldata) < 128 {
			return nil
		}
		swap.AmountIn = tx.Value()
		pathOffset := int(new(big.Int).SetBytes(calldata[32:64]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	case matchSelector(selector, 0xb6, 0xf9, 0xde, 0x95): // swapExactETHForTokensSupportingFeeOnTransferTokens
		swap.Method = "swapExactETHForTokensSupportingFeeOnTransferTokens"
		if len(calldata) < 128 {
			return nil
		}
		swap.AmountIn = tx.Value()
		pathOffset := int(new(big.Int).SetBytes(calldata[32:64]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	case matchSelector(selector, 0x18, 0xcb, 0xaf, 0xe5): // swapExactTokensForETH
		swap.Method = "swapExactTokensForETH"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		pathOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	case matchSelector(selector, 0x79, 0x1a, 0xc9, 0x47): // swapExactTokensForETHSupportingFeeOnTransferTokens
		swap.Method = "swapExactTokensForETHSupportingFeeOnTransferTokens"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		pathOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	// swapTokensForExactTokens(uint256 amountOut, uint256 amountInMax, address[] path, address to, uint256 deadline)
	case matchSelector(selector, 0x88, 0x03, 0xdb, 0xee): // 0x8803dbee
		swap.Method = "swapTokensForExactTokens"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[32:64]) // amountInMax (conservative upper bound)
		pathOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	// swapTokensForExactETH(uint256 amountOut, uint256 amountInMax, address[] path, address to, uint256 deadline)
	case matchSelector(selector, 0x4a, 0x25, 0xd9, 0x4a): // 0x4a25d94a
		swap.Method = "swapTokensForExactETH"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[32:64]) // amountInMax
		pathOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	// V3 selectors
	case matchSelector(selector, 0x41, 0x4b, 0xf3, 0x89): // exactInputSingle
		swap.Method = "exactInputSingle"
		if len(calldata) < 256 {
			return nil
		}
		tokenIn := common.BytesToAddress(calldata[0:32])
		tokenOut := common.BytesToAddress(calldata[32:64])
		swap.AmountIn = new(big.Int).SetBytes(calldata[160:192])
		swap.Path = []common.Address{tokenIn, tokenOut}

	case matchSelector(selector, 0xc0, 0x4b, 0x8d, 0x59): // exactInput
		swap.Method = "exactInput"
		if len(calldata) < 160 {
			return nil
		}
		pathOffset := int(new(big.Int).SetBytes(calldata[0:32]).Int64())
		swap.AmountIn = new(big.Int).SetBytes(calldata[96:128])
		swap.Path = decodeV3PackedPath(calldata, pathOffset)

	// multicall(uint256 deadline, bytes[] data) — Uniswap V3 router
	case matchSelector(selector, 0x5a, 0xe4, 0x01, 0xdc): // 0x5ae401dc
		return m.decodeMulticall(tx, calldata)

	// multicall(bytes[] data) — alternative
	case matchSelector(selector, 0xac, 0x96, 0x50, 0xd8): // 0xac9650d8
		return m.decodeMulticall(tx, calldata)

	// Solidly-style selectors (Shadow, Equalizer, SpookySwap V2 on Sonic)
	// Route struct: (address from, address to, bool stable) — 3 words per hop

	case matchSelector(selector, 0xf4, 0x17, 0x66, 0xd8): // swapExactTokensForTokens(uint256,uint256,(address,address,bool)[],address,uint256)
		swap.Method = "solidly_swapExactTokensForTokens"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		routeOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeSolidlyRoute(calldata, routeOffset)

	case matchSelector(selector, 0xca, 0xc8, 0x8e, 0xa9): // swapExactTokensForTokens(uint256,uint256,(address,address,bool,address)[],address,uint256) — with factory
		swap.Method = "solidly_swapExactTokensForTokens_factory"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		routeOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeSolidlyRouteWithFactory(calldata, routeOffset)

	case matchSelector(selector, 0x67, 0xff, 0xb6, 0x6a): // swapExactETHForTokens(uint256,(address,address,bool)[],address,uint256)
		swap.Method = "solidly_swapExactETHForTokens"
		if len(calldata) < 128 {
			return nil
		}
		swap.AmountIn = tx.Value()
		routeOffset := int(new(big.Int).SetBytes(calldata[32:64]).Int64())
		swap.Path = decodeSolidlyRoute(calldata, routeOffset)

	case matchSelector(selector, 0x18, 0xa1, 0x30, 0x86): // swapExactTokensForETH(uint256,uint256,(address,address,bool)[],address,uint256)
		swap.Method = "solidly_swapExactTokensForETH"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		routeOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeSolidlyRoute(calldata, routeOffset)

	// FeeOnTransfer variants (Solidly 3-tuple route)
	case matchSelector(selector, 0x6c, 0xc1, 0xae, 0x13): // 0x6cc1ae13 swapExactTokensForTokensSupportingFeeOnTransferTokens
		swap.Method = "solidly_swapExactTokensForTokensFOT"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		routeOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeSolidlyRoute(calldata, routeOffset)

	case matchSelector(selector, 0x76, 0xc7, 0x27, 0x51): // 0x76c72751 swapExactETHForTokensSupportingFeeOnTransferTokens
		swap.Method = "solidly_swapExactETHForTokensFOT"
		if len(calldata) < 128 {
			return nil
		}
		swap.AmountIn = tx.Value()
		routeOffset := int(new(big.Int).SetBytes(calldata[32:64]).Int64())
		swap.Path = decodeSolidlyRoute(calldata, routeOffset)

	case matchSelector(selector, 0x7a, 0xf7, 0x28, 0xc8): // 0x7af728c8 swapExactTokensForETHSupportingFeeOnTransferTokens
		swap.Method = "solidly_swapExactTokensForETHFOT"
		if len(calldata) < 160 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		routeOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeSolidlyRoute(calldata, routeOffset)

	default:
		return nil
	}

	if swap.AmountIn == nil || swap.AmountIn.Sign() <= 0 || len(swap.Path) < 2 {
		return nil
	}
	return swap
}

// matchSelector compares a 4-byte selector against expected bytes.
func matchSelector(sel []byte, a, b, c, d byte) bool {
	return len(sel) >= 4 && sel[0] == a && sel[1] == b && sel[2] == c && sel[3] == d
}

// decodeMulticall decodes a V3 router multicall and returns the first decodable inner swap.
// Supports multicall(uint256 deadline, bytes[] data) and multicall(bytes[] data).
func (m *SonicMempoolScanner) decodeMulticall(tx *types.Transaction, payload []byte) *PendingSwap {
	if len(payload) < 64 {
		return nil
	}

	var arrayStart int
	// Try parsing as (uint256 deadline, bytes[] data) first
	offset := new(big.Int).SetBytes(payload[32:64])
	if offset.Uint64() == 64 { // standard offset for second param
		arrayStart = 64
	} else {
		// Try (bytes[] data) — offset is first word
		offset = new(big.Int).SetBytes(payload[0:32])
		if offset.Uint64() == 32 {
			arrayStart = 32
		} else {
			return nil
		}
	}

	if arrayStart+32 > len(payload) {
		return nil
	}

	numCalls := new(big.Int).SetBytes(payload[arrayStart : arrayStart+32])
	if numCalls.Uint64() == 0 || numCalls.Uint64() > 20 {
		return nil
	}

	headerStart := arrayStart + 32
	n := int(numCalls.Uint64())

	// Parse each inner call and return the first decodable swap
	for i := 0; i < n; i++ {
		offsetPos := headerStart + i*32
		if offsetPos+32 > len(payload) {
			break
		}
		callOffset := int(new(big.Int).SetBytes(payload[offsetPos : offsetPos+32]).Uint64())
		absOffset := arrayStart + 32 + callOffset
		if absOffset+32 > len(payload) {
			continue
		}
		callLen := int(new(big.Int).SetBytes(payload[absOffset : absOffset+32]).Uint64())
		callData := payload[absOffset+32:]
		if len(callData) < callLen || callLen < 4 {
			continue
		}
		callData = callData[:callLen]

		// Try to decode this inner call as a swap
		result := m.decodeInnerSwap(tx, callData)
		if result != nil {
			return result
		}
	}
	return nil
}

// decodeInnerSwap decodes a single inner call from a multicall as a V3 swap.
func (m *SonicMempoolScanner) decodeInnerSwap(tx *types.Transaction, callData []byte) *PendingSwap {
	if len(callData) < 4 {
		return nil
	}

	gasPrice := tx.GasPrice()
	if gasPrice == nil || gasPrice.Sign() == 0 {
		gasPrice = tx.GasFeeCap()
	}
	if gasPrice == nil {
		m.executor.lastBaseFeeMu.RLock()
		bf := m.executor.lastBaseFee
		m.executor.lastBaseFeeMu.RUnlock()
		if bf != nil && bf.Sign() > 0 {
			gasPrice = new(big.Int).Set(bf)
		} else {
			gasPrice = big.NewInt(1_000_000_000) // 1 gwei fallback (Sonic typical)
		}
	}

	swap := &PendingSwap{
		TxHash:   tx.Hash(),
		GasPrice: gasPrice,
	}
	if to := tx.To(); to != nil {
		swap.Router = *to
	}

	// exactInputSingle((address tokenIn, address tokenOut, uint24 fee, address recipient, uint256 deadline, uint256 amountIn, uint256 amountOutMin, uint160 sqrtPriceLimitX96))
	// selector: 0x414bf389
	if matchSelector(callData, 0x41, 0x4b, 0xf3, 0x89) && len(callData) >= 228 {
		swap.Method = "exactInputSingle"
		inner := callData[4:]
		tokenIn := common.BytesToAddress(inner[0:32])
		tokenOut := common.BytesToAddress(inner[32:64])
		swap.AmountIn = new(big.Int).SetBytes(inner[160:192])
		swap.Path = []common.Address{tokenIn, tokenOut}
		if swap.AmountIn != nil && swap.AmountIn.Sign() > 0 && len(swap.Path) >= 2 {
			return swap
		}
		return nil
	}

	// exactInput((bytes path, address recipient, uint256 deadline, uint256 amountIn, uint256 amountOutMin))
	// selector: 0xc04b8d59
	if matchSelector(callData, 0xc0, 0x4b, 0x8d, 0x59) && len(callData) >= 164 {
		swap.Method = "exactInput"
		inner := callData[4:]
		pathOffset := int(new(big.Int).SetBytes(inner[0:32]).Int64())
		swap.AmountIn = new(big.Int).SetBytes(inner[96:128])
		swap.Path = decodeV3PackedPath(inner, pathOffset)
		if swap.AmountIn != nil && swap.AmountIn.Sign() > 0 && len(swap.Path) >= 2 {
			return swap
		}
		return nil
	}

	return nil
}

// decodeSolidlyRoute decodes a Solidly-style Route[] where each element is (address from, address to, bool stable).
// Each Route element is 3 ABI words (96 bytes). Returns the token path [from0, to0, to1, ...].
func decodeSolidlyRoute(calldata []byte, routeOffset int) []common.Address {
	if routeOffset < 0 || routeOffset+32 > len(calldata) {
		return nil
	}
	routeLen := int(new(big.Int).SetBytes(calldata[routeOffset : routeOffset+32]).Int64())
	if routeLen < 1 || routeLen > 10 {
		return nil
	}
	routeStart := routeOffset + 32
	// Each Route is 3 words: from(32) + to(32) + stable(32)
	if routeStart+routeLen*96 > len(calldata) {
		return nil
	}
	path := make([]common.Address, 0, routeLen+1)
	for i := 0; i < routeLen; i++ {
		off := routeStart + i*96
		from := common.BytesToAddress(calldata[off : off+32])
		to := common.BytesToAddress(calldata[off+32 : off+64])
		if i == 0 {
			path = append(path, from)
		}
		path = append(path, to)
	}
	return path
}

// decodeSolidlyRouteWithFactory decodes Route[] where each element is (address from, address to, bool stable, address factory).
// Each Route element is 4 ABI words (128 bytes). Returns the token path.
func decodeSolidlyRouteWithFactory(calldata []byte, routeOffset int) []common.Address {
	if routeOffset < 0 || routeOffset+32 > len(calldata) {
		return nil
	}
	routeLen := int(new(big.Int).SetBytes(calldata[routeOffset : routeOffset+32]).Int64())
	if routeLen < 1 || routeLen > 10 {
		return nil
	}
	routeStart := routeOffset + 32
	// Each Route is 4 words: from(32) + to(32) + stable(32) + factory(32)
	if routeStart+routeLen*128 > len(calldata) {
		return nil
	}
	path := make([]common.Address, 0, routeLen+1)
	for i := 0; i < routeLen; i++ {
		off := routeStart + i*128
		from := common.BytesToAddress(calldata[off : off+32])
		to := common.BytesToAddress(calldata[off+32 : off+64])
		if i == 0 {
			path = append(path, from)
		}
		path = append(path, to)
	}
	return path
}

// applySwapImpact simulates the pending swap on reserves and returns modified reserves + affected pool indices.
func (m *SonicMempoolScanner) applySwapImpact(
	swap *PendingSwap,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) (map[uint64]*OnchainReserveData, []uint64) {
	if len(swap.Path) < 2 {
		return nil, nil
	}

	// Deep copy reserve map
	modifiedMap := make(map[uint64]*OnchainReserveData, len(reserves))
	for k, v := range reserves {
		copied := *v
		if v.Reserve0 != nil {
			copied.Reserve0 = new(big.Int).Set(v.Reserve0)
		}
		if v.Reserve1 != nil {
			copied.Reserve1 = new(big.Int).Set(v.Reserve1)
		}
		if v.SqrtPriceX96 != nil {
			copied.SqrtPriceX96 = new(big.Int).Set(v.SqrtPriceX96)
		}
		if v.Liquidity != nil {
			copied.Liquidity = new(big.Int).Set(v.Liquidity)
		}
		modifiedMap[k] = &copied
	}

	currentAmount := new(big.Int).Set(swap.AmountIn)
	var affectedPools []uint64

	for i := 0; i < len(swap.Path)-1; i++ {
		tokenIn := swap.Path[i]
		tokenOut := swap.Path[i+1]

		poolIdx, pool, res := m.findBestPoolForPair(tokenIn, tokenOut, pools, modifiedMap)
		if pool == nil || res == nil {
			// Pool not in graph — trigger async discovery for this pair
			m.triggerPoolDiscovery(tokenIn, tokenOut)
			return nil, nil
		}

		affectedPools = append(affectedPools, poolIdx)
		zeroForOne := pool.Token0 == tokenIn
		modRes := modifiedMap[poolIdx]

		var amountOut *big.Int

		switch pool.PoolType {
		case 0, 2: // V2, Solidly — constant product
			// NOTE: For Solidly stable pools (IsStable=true), the actual formula is x^3*y + x*y^3 = k
			// which gives HIGHER output than constant-product. Using constant-product here is a
			// conservative underestimate — safer for impact simulation (we undercount the pending swap's
			// output, which means we slightly overestimate remaining liquidity → fewer false positives).
			var reserveIn, reserveOut *big.Int
			if zeroForOne {
				reserveIn = res.Reserve0
				reserveOut = res.Reserve1
			} else {
				reserveIn = res.Reserve1
				reserveOut = res.Reserve0
			}
			if reserveIn == nil || reserveOut == nil || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
				return nil, nil
			}
			fee := uint64(pool.Fee)
			if fee == 0 {
				fee = 20 // default 20 bps for Sonic V2/Solidly pools
				logger.Debug("[SONIC-MEMPOOL] pool fee=0, using default 30 bps",
					logger.Uint64("pool_index", poolIdx),
					logger.String("token0", pool.Token0.Hex()[:10]),
					logger.String("token1", pool.Token1.Hex()[:10]),
				)
			}
			amountInWithFee := new(big.Int).Mul(currentAmount, big.NewInt(int64(10000-fee)))
			numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
			denominator := new(big.Int).Add(
				new(big.Int).Mul(reserveIn, big.NewInt(10000)),
				amountInWithFee,
			)
			if denominator.Sign() <= 0 {
				return nil, nil
			}
			amountOut = new(big.Int).Div(numerator, denominator)
			if zeroForOne {
				modRes.Reserve0 = new(big.Int).Add(reserveIn, currentAmount)
				modRes.Reserve1 = new(big.Int).Sub(reserveOut, amountOut)
			} else {
				modRes.Reserve1 = new(big.Int).Add(reserveIn, currentAmount)
				modRes.Reserve0 = new(big.Int).Sub(reserveOut, amountOut)
			}

		case 1, 3: // V3, Algebra (CL)
			if res.SqrtPriceX96 == nil || res.Liquidity == nil ||
				res.SqrtPriceX96.Sign() <= 0 || res.Liquidity.Sign() <= 0 {
				return nil, nil
			}
			feeDenom := big.NewInt(1_000_000)
			feeNumer := new(big.Int).Sub(feeDenom, big.NewInt(int64(pool.Fee)))
			amountAfterFee := new(big.Int).Mul(currentAmount, feeNumer)
			amountAfterFee.Div(amountAfterFee, feeDenom)
			if amountAfterFee.Sign() <= 0 {
				return nil, nil
			}
			sqrtP := new(big.Int).Set(res.SqrtPriceX96)
			L := new(big.Int).Set(res.Liquidity)
			q96 := new(big.Int).Lsh(big.NewInt(1), 96)
			var newSqrtP *big.Int
			if zeroForOne {
				amountSqrtP := new(big.Int).Mul(amountAfterFee, sqrtP)
				amountSqrtP.Div(amountSqrtP, q96)
				denom := new(big.Int).Add(L, amountSqrtP)
				if denom.Sign() <= 0 {
					return nil, nil
				}
				numerSqrtP := new(big.Int).Mul(L, sqrtP)
				newSqrtP = new(big.Int).Add(numerSqrtP, new(big.Int).Sub(denom, big.NewInt(1)))
				newSqrtP.Div(newSqrtP, denom)
				deltaSqrtP := new(big.Int).Sub(sqrtP, newSqrtP)
				if deltaSqrtP.Sign() <= 0 {
					return nil, nil
				}
				amountOut = new(big.Int).Mul(L, deltaSqrtP)
				amountOut.Div(amountOut, q96)
			} else {
				deltaSqrtP := new(big.Int).Mul(amountAfterFee, q96)
				deltaSqrtP.Div(deltaSqrtP, L)
				newSqrtP = new(big.Int).Add(sqrtP, deltaSqrtP)
				if newSqrtP.Sign() <= 0 {
					return nil, nil
				}
				diff := new(big.Int).Sub(newSqrtP, sqrtP)
				if diff.Sign() <= 0 {
					return nil, nil
				}
				productSqrtP := new(big.Int).Mul(sqrtP, newSqrtP)
				if productSqrtP.Sign() <= 0 {
					return nil, nil
				}
				num := new(big.Int).Mul(L, diff)
				num.Mul(num, q96)
				amountOut = new(big.Int).Div(num, productSqrtP)
			}
			modRes.SqrtPriceX96 = newSqrtP
			modRes.Tick = approxTickFromSqrtPrice(newSqrtP)
			if res.Reserve0 != nil && res.Reserve1 != nil {
				if zeroForOne {
					modRes.Reserve0 = new(big.Int).Add(res.Reserve0, currentAmount)
					modRes.Reserve1 = new(big.Int).Sub(res.Reserve1, amountOut)
				} else {
					modRes.Reserve1 = new(big.Int).Add(res.Reserve1, currentAmount)
					modRes.Reserve0 = new(big.Int).Sub(res.Reserve0, amountOut)
				}
			}

		default:
			return nil, nil
		}

		if amountOut == nil || amountOut.Sign() <= 0 {
			return nil, nil
		}
		currentAmount = amountOut
	}

	return modifiedMap, affectedPools
}

// RebuildPairIndex creates a token-pair → pool indices mapping for O(1) pair lookup.
func (m *SonicMempoolScanner) RebuildPairIndex() {
	m.executor.poolsMu.RLock()
	defer m.executor.poolsMu.RUnlock()

	idx := make(map[[40]byte][]uint64, len(m.executor.pools))
	for i := range m.executor.pools {
		p := &m.executor.pools[i]
		key := sonicMakePairKey(p.Token0, p.Token1)
		idx[key] = append(idx[key], p.Index)
	}

	m.pairIndexMu.Lock()
	m.pairIndex = idx
	m.pairIndexMu.Unlock()

	logger.Info("[SONIC-MEMPOOL] pair index built",
		logger.Int("pairs", len(idx)),
		logger.Int("pools", len(m.executor.pools)),
	)
}

// sonicMakePairKey creates a canonical key for a token pair (lower address first).
func sonicMakePairKey(a, b common.Address) [40]byte {
	var key [40]byte
	if bytes.Compare(a[:], b[:]) < 0 {
		copy(key[:20], a[:])
		copy(key[20:], b[:])
	} else {
		copy(key[:20], b[:])
		copy(key[20:], a[:])
	}
	return key
}

// findBestPoolForPair finds the highest-liquidity pool for a token pair using pair index.
func (m *SonicMempoolScanner) findBestPoolForPair(
	tokenA, tokenB common.Address,
	pools map[uint64]*OnchainPoolInfo,
	reserves map[uint64]*OnchainReserveData,
) (uint64, *OnchainPoolInfo, *OnchainReserveData) {
	key := sonicMakePairKey(tokenA, tokenB)
	m.pairIndexMu.RLock()
	candidates := m.pairIndex[key]
	m.pairIndexMu.RUnlock()

	var bestIdx uint64
	var bestPool *OnchainPoolInfo
	var bestRes *OnchainReserveData
	var bestLiq *big.Int

	for _, idx := range candidates {
		pool, ok := pools[idx]
		if !ok || pool == nil {
			continue
		}
		res, ok := reserves[idx]
		if !ok || res == nil {
			continue
		}
		var liq *big.Int
		if res.Reserve0 != nil && res.Reserve1 != nil {
			liq = new(big.Int).Add(res.Reserve0, res.Reserve1)
		} else if res.Liquidity != nil {
			liq = res.Liquidity
		}
		if liq == nil {
			continue
		}
		if bestLiq == nil || liq.Cmp(bestLiq) > 0 {
			bestIdx = idx
			bestPool = pool
			bestRes = res
			bestLiq = liq
		}
	}
	return bestIdx, bestPool, bestRes
}

//  FIRE-AND-FORGET EXECUTION

// fireAndForgetArb builds and sends an arb tx with competitive gas pricing.
func (m *SonicMempoolScanner) fireAndForgetArb(
	opp *SonicOpportunity,
	swap *PendingSwapInfo,
	g *SonicGraph,
	pipelineStart time.Time,
) {
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()

	calldataStart := time.Now()

	// Collect route pool addresses to exclude from flash pool selection (reentrancy)
	mempoolRouteAddrs := make(map[common.Address]bool, len(opp.Steps))
	m.executor.poolsMu.RLock()
	for _, step := range opp.Steps {
		pidx := step.PoolIndex.Uint64()
		for i := range m.executor.pools {
			if m.executor.pools[i].Index == pidx {
				mempoolRouteAddrs[m.executor.pools[i].Pool] = true
				break
			}
		}
	}
	m.executor.poolsMu.RUnlock()

	flashSrc := m.executor.determineFlashSource(ctx, opp.FlashToken, opp.FlashAmount, mempoolRouteAddrs)

	// Use 70% of expected profit as minProfit (competitive discount)
	minProfit := new(big.Int).Div(
		new(big.Int).Mul(opp.ExpectedProfit, big.NewInt(70)),
		big.NewInt(100),
	)
	// Deduct flash fee
	if flashSrc.Source == 1 {
		aaveFee := new(big.Int).Mul(opp.FlashAmount, big.NewInt(5))
		aaveFee.Div(aaveFee, big.NewInt(10000))
		minProfit.Sub(minProfit, aaveFee)
		if minProfit.Sign() < 0 {
			minProfit = big.NewInt(0)
		}
	} else if flashSrc.Source == 3 && flashSrc.FlashFeeBps != nil {
		v2Fee := new(big.Int).Mul(opp.FlashAmount, flashSrc.FlashFeeBps)
		v2Fee.Div(v2Fee, big.NewInt(10000))
		minProfit.Sub(minProfit, v2Fee)
		if minProfit.Sign() < 0 {
			minProfit = big.NewInt(0)
		}
	}

	params := ArbParamsInput{
		FlashToken:  opp.FlashToken,
		FlashAmount: opp.FlashAmount,
		Steps:       opp.Steps,
		MinProfit:   minProfit,
		Deadline:    big.NewInt(time.Now().Add(30 * time.Second).Unix()),
		FlashSource: flashSrc.Source,
		FlashPool:   flashSrc.FlashPool,
		FlashFeeBps: flashSrc.FlashFeeBps,
	}

	// simulateRoute eth_call (FREE, 1-3ms) — prevents wasted gas on reverts
	// Use latest block (no explicit blockNum) to avoid stale lastBlock divergence
	{
		simCtx, simCancel := context.WithTimeout(ctx, 2*time.Second)
		simOutput, simErr := m.executor.callExecuteSimulation(simCtx, params)
		simCancel()
		if simErr != nil {
			logger.Info("[SONIC-MEMPOOL] ABORT: simulation failed",
				logger.String("route", opp.Route),
				logger.String("error", simErr.Error()),
			)
			return
		}
		simProfit := new(big.Int).Sub(simOutput, opp.FlashAmount)
		// Deduct flash loan fee from simulated profit — must match what the
		// contract actually repays. Source 0 (Beets) = 0, Source 1 (Aave V3)
		// = 5 bps, Source 2 (V3 pool flash) = pool fee bps, Source 3 (V2
		// flash swap) = ~30 bps. FlashFeeBps is already populated by
		// determineFlashSource for sources 2 and 3.
		{
			var flashFee *big.Int
			switch flashSrc.Source {
			case 0:
				// Beets: zero fee
			case 1:
				// Aave V3: 5 bps (0.05%)
				flashFee = new(big.Int).Mul(opp.FlashAmount, big.NewInt(5))
				flashFee.Div(flashFee, big.NewInt(10000))
			case 2:
				// V3 pool flash: fee = FlashFeeBps (pool fee tier)
				if flashSrc.FlashFeeBps != nil {
					flashFee = new(big.Int).Mul(opp.FlashAmount, flashSrc.FlashFeeBps)
					flashFee.Div(flashFee, big.NewInt(10000))
				} else {
					// Conservative fallback: 30 bps
					flashFee = new(big.Int).Mul(opp.FlashAmount, big.NewInt(30))
					flashFee.Div(flashFee, big.NewInt(10000))
				}
			case 3:
				// V2 flash swap: ~30 bps default, or FlashFeeBps if set
				if flashSrc.FlashFeeBps != nil {
					flashFee = new(big.Int).Mul(opp.FlashAmount, flashSrc.FlashFeeBps)
					flashFee.Div(flashFee, big.NewInt(10000))
				} else {
					flashFee = new(big.Int).Mul(opp.FlashAmount, big.NewInt(30))
					flashFee.Div(flashFee, big.NewInt(10000))
				}
			default:
				// Unknown source: conservative 30 bps
				flashFee = new(big.Int).Mul(opp.FlashAmount, big.NewInt(30))
				flashFee.Div(flashFee, big.NewInt(10000))
			}
			if flashFee != nil {
				simProfit.Sub(simProfit, flashFee)
			}
		}
		if simProfit.Sign() <= 0 {
			logger.Info("[SONIC-MEMPOOL] ABORT: simulation shows no profit after flash fee",
				logger.String("route", opp.Route),
				logger.String("sim_profit", simProfit.String()),
			)
			return
		}
	}

	gasTipCap, gasFeeCap := m.buildCompetitiveGas(swap)

	wallet := m.executor.evmClient.GetWallet()
	if wallet == nil {
		logger.Error("[SONIC-MEMPOOL] ABORT: wallet not configured")
		return
	}

	nonceCtx, nonceCancel := context.WithTimeout(ctx, 1*time.Second)
	nonce, err := m.executor.evmClient.GetPendingNonce(nonceCtx, wallet.Address())
	nonceCancel()
	if err != nil {
		logger.Error("[SONIC-MEMPOOL] ABORT: nonce failed", logger.Err(err))
		return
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
		FlashPool   common.Address `abi:"flashPool"`
		FlashFeeBps *big.Int       `abi:"flashFeeBps"`
	}

	abiSteps := make([]abiSwapStep, len(params.Steps))
	for i, s := range params.Steps {
		abiSteps[i] = abiSwapStep{
			PoolIndex:    safeBigInt(s.PoolIndex),
			ZeroForOne:   s.ZeroForOne,
			AmountOutMin: safeBigInt(s.AmountOutMin),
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
		FlashAmount: safeBigInt(params.FlashAmount),
		Steps:       abiSteps,
		MinProfit:   safeBigInt(params.MinProfit),
		Deadline:    safeBigInt(params.Deadline),
		FlashSource: params.FlashSource,
		FlashPool:   flashPool,
		FlashFeeBps: flashFeeBps,
	}

	callData, err := m.executor.contractABI.Pack("executeWithoutCheck", abiP)
	if err != nil {
		logger.Error("[SONIC-MEMPOOL] ABORT: pack failed", logger.Err(err))
		return
	}

	gasLimit := sonicGasLimitForHops(len(opp.Steps))

	// NOTE: Redundant pre-flight removed — callExecuteSimulation above already validates.

	// Cap gas price
	if m.executor.maxGasPrice.Sign() > 0 && gasFeeCap.Cmp(m.executor.maxGasPrice) > 0 {
		gasFeeCap = new(big.Int).Set(m.executor.maxGasPrice)
		if gasFeeCap.Cmp(gasTipCap) < 0 {
			return
		}
	}

	// Hard cap: never exceed 500 gwei regardless of config (Sonic chain safety)
	sonicMaxGas := new(big.Int).Mul(big.NewInt(500), big.NewInt(1_000_000_000))
	if gasFeeCap.Cmp(sonicMaxGas) > 0 {
		gasFeeCap = sonicMaxGas
	}
	if gasTipCap.Cmp(gasFeeCap) > 0 {
		gasTipCap.Set(gasFeeCap)
	}

	// Balance check
	balCtx, balCancel := context.WithTimeout(ctx, 1*time.Second)
	balance, balErr := m.executor.evmClient.GetBalance(balCtx, wallet.Address())
	balCancel()
	if balErr != nil {
		return
	}
	gasCost := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), gasFeeCap)
	if balance.Cmp(gasCost) < 0 {
		logger.Warn("[SONIC-MEMPOOL] ABORT: insufficient S for gas")
		return
	}

	calldataMs := float64(time.Since(calldataStart).Microseconds()) / 1000.0

	// Sign transaction (EIP-1559 DynamicFeeTx)
	signStart := time.Now()
	txObj := types.NewTx(&types.DynamicFeeTx{
		ChainID:   m.executor.evmClient.GetChainID(),
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        &m.executor.contractAddr,
		Value:     big.NewInt(0),
		Data:      callData,
	})

	signedTx, err := wallet.SignTransaction(txObj)
	if err != nil {
		logger.Error("[SONIC-MEMPOOL] ABORT: sign failed", logger.Err(err))
		return
	}
	signMs := float64(time.Since(signStart).Microseconds()) / 1000.0

	// Send transaction (fire-and-forget)
	sendStart := time.Now()
	sendCtx, sendCancel := context.WithTimeout(ctx, 2*time.Second)
	arbTxHash, sendErr := m.executor.evmClient.SendTransaction(sendCtx, signedTx)
	sendCancel()
	sendMs := float64(time.Since(sendStart).Microseconds()) / 1000.0
	totalMs := float64(time.Since(pipelineStart).Microseconds()) / 1000.0

	if sendErr != nil {
		logger.Error("[SONIC-MEMPOOL] step=send FAILED",
			logger.Err(sendErr),
			logger.String("route", opp.Route),
			logger.String("trigger_tx", swap.TxHash.Hex()[:14]),
			logger.String("total_ms", fmt.Sprintf("%.2f", totalMs)),
		)
		return
	}

	m.totalSent.Add(1)
	m.executor.totalExecuted.Add(1)

	logger.Info("[SONIC-MEMPOOL] === SENT ===",
		logger.String("trigger_tx", swap.TxHash.Hex()[:14]),
		logger.String("arb_tx", arbTxHash.Hex()),
		logger.String("route", opp.Route),
		logger.String("profit_usd", opp.ProfitUSD.StringFixed(4)),
		logger.Int("flash_source", int(flashSrc.Source)),
		logger.String("calldata_ms", fmt.Sprintf("%.2f", calldataMs)),
		logger.String("sign_ms", fmt.Sprintf("%.2f", signMs)),
		logger.String("send_ms", fmt.Sprintf("%.2f", sendMs)),
		logger.String("total_ms", fmt.Sprintf("%.2f", totalMs)),
	)

	m.executor.writeDebugLog(map[string]interface{}{
		"block":        m.executor.lastBlock.Load(),
		"event":        "mempool_arb_sent",
		"route":        opp.Route,
		"profit_usd":   opp.ProfitUSD.StringFixed(6),
		"tx_hash":      arbTxHash.Hex(),
		"flash_source": flashSrc.Source,
		"trigger_tx":   swap.TxHash.Hex(),
		"total_ms":     totalMs,
	})

	// Track pending TX receipt in background
	go m.executor.trackPendingTxReceipt(arbTxHash, nonce, m.executor.lastBlock.Load(), opp, flashSrc.Source, g)
}

// buildCompetitiveGas computes gas params that compete with the trigger tx.
// For Sonic (EIP-1559): gasTipCap = victim's tip * 110%, gasFeeCap = max(victim's feeCap * 110%, baseFee*2 + tip).
func (m *SonicMempoolScanner) buildCompetitiveGas(swap *PendingSwapInfo) (*big.Int, *big.Int) {
	m.executor.lastBaseFeeMu.RLock()
	baseFee := m.executor.lastBaseFee
	m.executor.lastBaseFeeMu.RUnlock()

	// Sonic defaults: 2 gwei tip, 100 gwei feeCap
	defaultTip := big.NewInt(2_000_000_000)
	defaultFeeCap := big.NewInt(100_000_000_000)

	if baseFee == nil {
		return defaultTip, defaultFeeCap
	}

	var victimTip, victimFeeCap *big.Int

	if swap.GasFeeCap != nil && swap.GasFeeCap.Sign() > 0 {
		victimFeeCap = swap.GasFeeCap
		if swap.GasTipCap != nil && swap.GasTipCap.Sign() > 0 {
			victimTip = swap.GasTipCap
		} else {
			victimTip = big.NewInt(1_000_000_000) // 1 gwei fallback
		}
	} else if swap.GasPrice != nil && swap.GasPrice.Sign() > 0 {
		victimFeeCap = swap.GasPrice
		victimTip = new(big.Int).Sub(swap.GasPrice, baseFee)
		if victimTip.Sign() <= 0 {
			victimTip = big.NewInt(1_000_000_000)
		}
	} else {
		return defaultTip, defaultFeeCap
	}

	// Our tip = victim's tip * 110%
	ourTip := new(big.Int).Mul(victimTip, big.NewInt(110))
	ourTip.Div(ourTip, big.NewInt(100))

	minTip := big.NewInt(1_000_000_000) // 1 gwei floor
	if ourTip.Cmp(minTip) < 0 {
		ourTip = minTip
	}

	// Our feeCap = max(victim's feeCap * 110%, baseFee * 2 + ourTip)
	ourFeeCap := new(big.Int).Mul(victimFeeCap, big.NewInt(110))
	ourFeeCap.Div(ourFeeCap, big.NewInt(100))

	baseFeeFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	baseFeeFeeCap.Add(baseFeeFeeCap, ourTip)

	if baseFeeFeeCap.Cmp(ourFeeCap) > 0 {
		ourFeeCap = baseFeeFeeCap
	}

	return ourTip, ourFeeCap
}

//  UTILITY FUNCTIONS

// isDuplicate checks if a tx hash was recently seen.
func (m *SonicMempoolScanner) isDuplicate(hash common.Hash) bool {
	m.seenTxsMu.Lock()
	defer m.seenTxsMu.Unlock()

	if _, seen := m.seenTxs[hash]; seen {
		return true
	}
	m.seenTxs[hash] = time.Now()
	return false
}

// cleanupLoop periodically removes stale entries from dedup cache and logs stats.
func (m *SonicMempoolScanner) cleanupLoop() {
	defer m.wg.Done()

	cleanupTicker := time.NewTicker(30 * time.Second)
	statsTicker := time.NewTicker(60 * time.Second)
	defer cleanupTicker.Stop()
	defer statsTicker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-cleanupTicker.C:
			m.cleanupSeenTxs()
		case <-statsTicker.C:
			pending := m.totalPending.Load()
			logger.Info("[SONIC-MEMPOOL-STATS] periodic",
				logger.Uint64("pending_received", pending),
				logger.Uint64("pool_matched", m.totalMatched.Load()),
				logger.Uint64("arb_scans", m.totalScanned.Load()),
				logger.Uint64("decoded", m.totalDecoded.Load()),
				logger.Uint64("backrun", m.totalBackrun.Load()),
				logger.Uint64("arbs_found", m.totalArbs.Load()),
				logger.Uint64("txs_sent", m.totalSent.Load()),
				logger.Uint64("dropped", m.totalDropped.Load()),
				logger.Uint64("discovery_tried", m.totalDiscoveryTried.Load()),
				logger.Uint64("discovery_found", m.totalDiscovered.Load()),
			)
			if pending == 0 && !m.zeroPendingWarned.Load() {
				m.zeroPendingWarned.Store(true)
				logger.Warn("[SONIC-MEMPOOL] receiving 0 pending TXs — Sonic node may not support txpool",
					logger.String("action", "Check Sonic node supports newPendingTransactions WS subscription"),
				)
			}
		}
	}
}

// cleanupSeenTxs removes tx hashes older than 60 seconds from the dedup cache.
func (m *SonicMempoolScanner) cleanupSeenTxs() {
	m.seenTxsMu.Lock()
	defer m.seenTxsMu.Unlock()

	cutoff := time.Now().Add(-60 * time.Second)
	for hash, ts := range m.seenTxs {
		if ts.Before(cutoff) {
			delete(m.seenTxs, hash)
		}
	}
}

// GetStats returns mempool scanner statistics.
//  POOL DISCOVERY FROM MEMPOOL — discover pools for unknown token pairs

// allSonicV2Factories lists V2-compatible and Solidly factories on Sonic for mempool pool discovery.
// When a token pair is seen in a pending swap but not in our graph, we query getPair() on
// every factory to find where the pool exists.
// Note: CL/Algebra pool discovery not implemented in mempool path.
// These pools are discovered by sonic_pool_sync.go during initial sync.
var allSonicV2Factories = []struct {
	Factory  common.Address
	Name     string
	PoolType uint8
	Fee      uint32
}{
	// V2
	{Factory: common.HexToAddress("0xEE4bC42157cf65291Ba2FE839AE127e3Cc76f741"), Name: "spookyswap_v2_sonic", PoolType: 0, Fee: 20},
	// Solidly
	{Factory: common.HexToAddress("0x2dA25E7446A70D7be65fd4c053948BEcAA6374c8"), Name: "shadow_sonic", PoolType: 2, Fee: 20},
	{Factory: common.HexToAddress("0xDDD9845Ba0D8f38d3045f804f67A1a8B9A528FcC"), Name: "equalizer_sonic", PoolType: 2, Fee: 20},
}

// triggerPoolDiscovery sends an async discovery request for a token pair not in the graph.
// Non-blocking: if the channel is full, the request is dropped silently.
func (m *SonicMempoolScanner) triggerPoolDiscovery(tokenA, tokenB common.Address) {
	if tokenA == (common.Address{}) || tokenB == (common.Address{}) || tokenA == tokenB {
		return
	}
	select {
	case m.discoveryQueue <- [2]common.Address{tokenA, tokenB}:
	default:
		// queue full, skip
	}
}

// poolDiscoveryWorker processes pool discovery requests in background.
// Rate limited to 50/sec via ticker. Queries factory.getPair() for V2/Solidly factories.
func (m *SonicMempoolScanner) poolDiscoveryWorker() {
	defer m.wg.Done()

	logger.Info("[SONIC-MP] Pool discovery worker started")

	// Rate limit: process one request every 20ms (50/sec)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	// Cleanup stale discoveryAttempted entries every 10 minutes
	cleanupTicker := time.NewTicker(10 * time.Minute)
	defer cleanupTicker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-cleanupTicker.C:
			m.discoveryAttempted.Range(func(k, v interface{}) bool {
				if time.Since(v.(time.Time)) > 10*time.Minute {
					m.discoveryAttempted.Delete(k)
				}
				return true
			})
		case pair := <-m.discoveryQueue:
			// Wait for rate limit tick
			select {
			case <-m.ctx.Done():
				return
			case <-ticker.C:
			}
			m.tryDiscoverPoolPair(pair[0], pair[1])
		}
	}
}

// tryDiscoverPoolPair queries all V2/Solidly factories for a token pair and fast-tracks if found.
func (m *SonicMempoolScanner) tryDiscoverPoolPair(tokenA, tokenB common.Address) {
	pk := sonicMakePairKey(tokenA, tokenB)

	for _, entry := range allSonicV2Factories {
		// Dedup key: pair + factory
		type dedupKey struct {
			Pair    [40]byte
			Factory common.Address
		}
		dk := dedupKey{Pair: pk, Factory: entry.Factory}

		// Skip if attempted in last 5 minutes
		if last, loaded := m.discoveryAttempted.Load(dk); loaded {
			if time.Since(last.(time.Time)) < 5*time.Minute {
				continue
			}
		}
		m.discoveryAttempted.Store(dk, time.Now())
		m.totalDiscoveryTried.Add(1)

		// getPair(address,address) selector = 0xe6a43905
		calldata := make([]byte, 68)
		calldata[0] = 0xe6
		calldata[1] = 0xa4
		calldata[2] = 0x39
		calldata[3] = 0x05
		copy(calldata[4+12:36], tokenA.Bytes())
		copy(calldata[36+12:68], tokenB.Bytes())

		callCtx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
		result, err := m.executor.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &entry.Factory,
			Data: calldata,
		})
		cancel()
		if err != nil || len(result) < 32 {
			continue
		}

		poolAddr := common.BytesToAddress(result[12:32])
		if poolAddr == (common.Address{}) {
			continue
		}

		// Check if already tracked
		m.executor.poolAddrIndexMu.RLock()
		_, exists := m.executor.poolAddrToIndex[poolAddr]
		m.executor.poolAddrIndexMu.RUnlock()
		if exists {
			continue
		}

		// Derive token0/token1 from canonical ordering
		token0, token1 := tokenA, tokenB
		if bytes.Compare(token0.Bytes(), token1.Bytes()) > 0 {
			token0, token1 = token1, token0
		}

		// At least one token must be a base token
		isBase0 := isSonicMempoolBaseToken(token0)
		isBase1 := isSonicMempoolBaseToken(token1)
		if !isBase0 && !isBase1 {
			continue
		}

		// Honeypot check for non-base tokens
		if m.executor.poolSyncer != nil {
			m.executor.poolSyncer.honeypotCheckerMu.RLock()
			checker := m.executor.poolSyncer.honeypotChecker
			m.executor.poolSyncer.honeypotCheckerMu.RUnlock()
			if checker != nil {
				if !isBase0 {
					if checker("sonic", token0.Hex()) {
						continue
					}
				}
				if !isBase1 {
					if checker("sonic", token1.Hex()) {
						continue
					}
				}
			}
		}

		pool := DiscoveredPool{
			Pool:      poolAddr,
			PoolType:  entry.PoolType,
			Token0:    token0,
			Token1:    token1,
			Decimals0: 18,
			Decimals1: 18,
			Fee:       entry.Fee,
			Factory:   entry.Name,
		}

		// Resolve decimals: knownSonicDecimals → decimalsCache → default 18
		if dec, ok := knownSonicDecimals[token0]; ok {
			pool.Decimals0 = dec
		} else if m.executor.poolSyncer != nil {
			m.executor.poolSyncer.decimalsCacheMu.RLock()
			if cached, ok2 := m.executor.poolSyncer.decimalsCache[token0]; ok2 {
				pool.Decimals0 = cached
			}
			m.executor.poolSyncer.decimalsCacheMu.RUnlock()
		}
		if dec, ok := knownSonicDecimals[token1]; ok {
			pool.Decimals1 = dec
		} else if m.executor.poolSyncer != nil {
			m.executor.poolSyncer.decimalsCacheMu.RLock()
			if cached, ok2 := m.executor.poolSyncer.decimalsCache[token1]; ok2 {
				pool.Decimals1 = cached
			}
			m.executor.poolSyncer.decimalsCacheMu.RUnlock()
		}

		m.executor.FastTrackNewPool(pool)
		m.totalDiscovered.Add(1)

		logger.Info("[SONIC-MP] Discovered pool from mempool",
			logger.String("pool", poolAddr.Hex()[:18]),
			logger.String("token0", token0.Hex()[:10]),
			logger.String("token1", token1.Hex()[:10]),
			logger.String("factory", entry.Name),
			logger.Uint64("total_discovered", m.totalDiscovered.Load()),
		)
	}

	// V3 factory: SpookySwap V3 — getPool(address,address,uint24) selector = 0x1698ee82
	spookyV3Factory := common.HexToAddress("0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad")
	for _, feeTier := range []uint32{100, 500, 3000, 10000} {
		calldata := make([]byte, 100)
		calldata[0], calldata[1], calldata[2], calldata[3] = 0x16, 0x98, 0xee, 0x82
		copy(calldata[4+12:36], tokenA.Bytes())
		copy(calldata[36+12:68], tokenB.Bytes())
		calldata[99] = byte(feeTier)
		calldata[98] = byte(feeTier >> 8)
		calldata[97] = byte(feeTier >> 16)

		callCtx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
		result, err := m.executor.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &spookyV3Factory,
			Data: calldata,
		})
		cancel()
		if err != nil || len(result) < 32 {
			continue
		}
		poolAddr := common.BytesToAddress(result[12:32])
		if poolAddr == (common.Address{}) {
			continue
		}
		m.executor.poolAddrIndexMu.RLock()
		_, exists := m.executor.poolAddrToIndex[poolAddr]
		m.executor.poolAddrIndexMu.RUnlock()
		if exists {
			continue
		}
		token0, token1 := tokenA, tokenB
		if bytes.Compare(token0.Bytes(), token1.Bytes()) > 0 {
			token0, token1 = token1, token0
		}
		isBase0 := isSonicMempoolBaseToken(token0)
		isBase1 := isSonicMempoolBaseToken(token1)
		if !isBase0 && !isBase1 {
			continue
		}
		pool := DiscoveredPool{
			Pool: poolAddr, PoolType: 1, Token0: token0, Token1: token1,
			Decimals0: 18, Decimals1: 18, Fee: feeTier, Factory: "spookyswap_v3_sonic",
		}
		if dec, ok := knownSonicDecimals[token0]; ok {
			pool.Decimals0 = dec
		} else if m.executor.poolSyncer != nil {
			m.executor.poolSyncer.decimalsCacheMu.RLock()
			if cached, ok2 := m.executor.poolSyncer.decimalsCache[token0]; ok2 {
				pool.Decimals0 = cached
			}
			m.executor.poolSyncer.decimalsCacheMu.RUnlock()
		}
		if dec, ok := knownSonicDecimals[token1]; ok {
			pool.Decimals1 = dec
		} else if m.executor.poolSyncer != nil {
			m.executor.poolSyncer.decimalsCacheMu.RLock()
			if cached, ok2 := m.executor.poolSyncer.decimalsCache[token1]; ok2 {
				pool.Decimals1 = cached
			}
			m.executor.poolSyncer.decimalsCacheMu.RUnlock()
		}
		m.executor.FastTrackNewPool(pool)
		m.totalDiscovered.Add(1)
		logger.Info("[SONIC-MP] Discovered V3 pool from mempool",
			logger.String("pool", poolAddr.Hex()[:18]),
			logger.String("factory", "spookyswap_v3"),
			logger.Uint32("fee", feeTier),
		)
	}

	// Algebra factory: SwapX — poolByPair(address,address) selector = 0xd9a641e1
	swapXFactory := common.HexToAddress("0x8121a3F8c4176E9765deEa0B95FA2BDfD3016794")
	{
		calldata := make([]byte, 68)
		calldata[0], calldata[1], calldata[2], calldata[3] = 0xd9, 0xa6, 0x41, 0xe1
		copy(calldata[4+12:36], tokenA.Bytes())
		copy(calldata[36+12:68], tokenB.Bytes())

		callCtx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
		result, err := m.executor.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &swapXFactory,
			Data: calldata,
		})
		cancel()
		if err == nil && len(result) >= 32 {
			poolAddr := common.BytesToAddress(result[12:32])
			if poolAddr != (common.Address{}) {
				m.executor.poolAddrIndexMu.RLock()
				_, exists := m.executor.poolAddrToIndex[poolAddr]
				m.executor.poolAddrIndexMu.RUnlock()
				if !exists {
					token0, token1 := tokenA, tokenB
					if bytes.Compare(token0.Bytes(), token1.Bytes()) > 0 {
						token0, token1 = token1, token0
					}
					isBase0 := isSonicMempoolBaseToken(token0)
					isBase1 := isSonicMempoolBaseToken(token1)
					if isBase0 || isBase1 {
						pool := DiscoveredPool{
							Pool: poolAddr, PoolType: 3, Token0: token0, Token1: token1,
							Decimals0: 18, Decimals1: 18, Fee: 0, Factory: "swapx_sonic",
						}
						if dec, ok := knownSonicDecimals[token0]; ok {
							pool.Decimals0 = dec
						} else if m.executor.poolSyncer != nil {
							m.executor.poolSyncer.decimalsCacheMu.RLock()
							if cached, ok2 := m.executor.poolSyncer.decimalsCache[token0]; ok2 {
								pool.Decimals0 = cached
							}
							m.executor.poolSyncer.decimalsCacheMu.RUnlock()
						}
						if dec, ok := knownSonicDecimals[token1]; ok {
							pool.Decimals1 = dec
						} else if m.executor.poolSyncer != nil {
							m.executor.poolSyncer.decimalsCacheMu.RLock()
							if cached, ok2 := m.executor.poolSyncer.decimalsCache[token1]; ok2 {
								pool.Decimals1 = cached
							}
							m.executor.poolSyncer.decimalsCacheMu.RUnlock()
						}
						m.executor.FastTrackNewPool(pool)
						m.totalDiscovered.Add(1)
						logger.Info("[SONIC-MP] Discovered Algebra pool from mempool",
							logger.String("pool", poolAddr.Hex()[:18]),
							logger.String("factory", "swapx"),
						)
					}
				}
			}
		}
	}
}

// isSonicMempoolBaseToken checks if an address is one of the Sonic base tokens.
// Used by mempool pool discovery to filter out pairs without a base token.
func isSonicMempoolBaseToken(addr common.Address) bool {
	for _, bt := range sonicBaseTokens {
		if bt == addr {
			return true
		}
	}
	return false
}

// GetStats returns mempool scanner statistics.
func (m *SonicMempoolScanner) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"total_pending":         m.totalPending.Load(),
		"total_matched":         m.totalMatched.Load(),
		"total_scanned":         m.totalScanned.Load(),
		"total_decoded":         m.totalDecoded.Load(),
		"total_backrun":         m.totalBackrun.Load(),
		"total_arbs":            m.totalArbs.Load(),
		"total_sent":            m.totalSent.Load(),
		"total_dropped":         m.totalDropped.Load(),
		"total_discovery_tried": m.totalDiscoveryTried.Load(),
		"total_discovered":      m.totalDiscovered.Load(),
	}
}
