package executor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/gorilla/websocket"
	"neuroarb/pkg/logger"
)

//  AVALANCHE MEMPOOL SCANNER — POOL-ADDRESS TRIGGER APPROACH
//
//  Instead of decoding calldata (fragile, aggregator-dependent), we:
//    1. Subscribe to newPendingTransactions via WebSocket
//    2. Fetch full tx
//    3. Scan tx.To and calldata for addresses of known pools (poolAddrToIndex)
//    4. If any pool address found → fetch FRESH reserves for those pools
//    5. Run FindAllProfitableOpportunities on fresh reserves
//    6. Fire-and-forget: send arb tx with competitive gas
//
//  This catches swaps through ANY aggregator, router, or direct pool call.

// AvalancheMempoolScanner watches pending txs for pool interactions and triggers arb search.
type AvalancheMempoolScanner struct {
	executor *AvalancheOnchainExecutor

	// Snowsight mempool stream URL (if configured, preferred over local WS)
	snowsightWS string

	// Deduplication: recently seen tx hashes
	seenTxs   map[common.Hash]time.Time
	seenTxsMu sync.Mutex

	// Rate limiter: don't trigger arb search more than once per 200ms
	lastTrigger   time.Time
	lastTriggerMu sync.Mutex

	// Semaphore to limit concurrent mempool processing goroutines.
	// Without this, a burst of pending txs can spawn thousands of goroutines,
	// exhausting memory and overwhelming the RPC node with parallel requests.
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

	// Snowsight-specific stats
	snowsightAuthed atomic.Bool   // whether we authenticated with Snowsight
	snowsightTxs    atomic.Uint64 // txs received from Snowsight

	// txpool support detection
	txpoolAvailable   atomic.Bool // whether node supports txpool_content
	zeroPendingWarned atomic.Bool // already warned about zero pending TXs
}

// NewAvalancheMempoolScanner creates a mempool scanner attached to an executor.
func NewAvalancheMempoolScanner(executor *AvalancheOnchainExecutor) (*AvalancheMempoolScanner, error) {
	return &AvalancheMempoolScanner{
		executor:   executor,
		seenTxs:    make(map[common.Hash]time.Time),
		mempoolSem: make(chan struct{}, 50), // max 50 concurrent mempool goroutines
	}, nil
}

// SetSnowsightWS sets the Snowsight mempool stream URL.
func (m *AvalancheMempoolScanner) SetSnowsightWS(url string) {
	m.snowsightWS = url
}

// Start begins the mempool scanning loop.
func (m *AvalancheMempoolScanner) Start() {
	m.ctx, m.cancel = context.WithCancel(m.executor.ctx)

	// Probe txpool API support at startup
	txpoolOK := m.checkTxpoolSupport()
	m.txpoolAvailable.Store(txpoolOK)

	m.wg.Add(2)
	go m.mempoolLoop()
	go m.cleanupLoop()

	// If txpool is available, also start polling as a parallel data source
	if txpoolOK {
		m.wg.Add(1)
		go m.runTxpoolPolling()
	}

	source := "local_ws"
	if m.snowsightWS != "" {
		source = "snowsight"
	}
	logger.Info("Avalanche mempool scanner started",
		logger.String("source", source),
		logger.String("mode", "pool-address trigger"),
		logger.Bool("txpool_polling", txpoolOK),
	)
}

// Stop gracefully shuts down the mempool scanner.
func (m *AvalancheMempoolScanner) Stop() {
	m.cancel()
	m.wg.Wait()

	logger.Info("Avalanche mempool scanner stopped",
		logger.Uint64("total_pending", m.totalPending.Load()),
		logger.Uint64("total_matched", m.totalMatched.Load()),
		logger.Uint64("total_scanned", m.totalScanned.Load()),
		logger.Uint64("total_arbs", m.totalArbs.Load()),
		logger.Uint64("total_sent", m.totalSent.Load()),
		logger.Uint64("total_dropped", m.totalDropped.Load()),
	)
}

// BuildTokenPairIndex is a no-op in the new approach (kept for interface compatibility).
func (m *AvalancheMempoolScanner) BuildTokenPairIndex() {}

//  MAIN LOOP

// mempoolLoop reconnects to the WS subscription with exponential backoff.
// Prefers Snowsight when configured; falls back to local newPendingTransactions.
func (m *AvalancheMempoolScanner) mempoolLoop() {
	defer m.wg.Done()

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		select {
		case <-m.ctx.Done():
			return
		default:
		}

		var err error
		if m.snowsightWS != "" {
			err = m.runSnowsightSubscription()
		} else {
			err = m.runSubscription()
		}
		if err == nil {
			return
		}

		select {
		case <-m.ctx.Done():
			return
		default:
		}

		source := "local WS"
		if m.snowsightWS != "" {
			source = "Snowsight"
		}
		logger.Warn("Avalanche mempool subscription error, reconnecting",
			logger.String("source", source),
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

// runSubscription creates a newPendingTransactions subscription and processes hashes.
func (m *AvalancheMempoolScanner) runSubscription() error {
	pool := m.executor.evmClient.GetPool()
	if pool == nil {
		return fmt.Errorf("EVM client pool is nil")
	}

	rpcClient, err := pool.GetWebSocketRPCClient()
	if err != nil {
		return fmt.Errorf("get WebSocket RPC client for mempool subscription: %w", err)
	}

	// Subscribe to newPendingTransactions — returns tx hashes
	txHashCh := make(chan common.Hash, 256)
	sub, err := rpcClient.EthSubscribe(m.ctx, txHashCh, "newPendingTransactions")
	if err != nil {
		return fmt.Errorf("eth_subscribe newPendingTransactions: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("Avalanche mempool: newPendingTransactions subscription active")

	for {
		select {
		case <-m.ctx.Done():
			return nil

		case err := <-sub.Err():
			if err != nil {
				return fmt.Errorf("mempool subscription error: %w", err)
			}
			return fmt.Errorf("mempool subscription closed")

		case txHash := <-txHashCh:
			m.totalPending.Add(1)

			// Dedup check
			if m.isDuplicate(txHash) {
				continue
			}

			// Use semaphore to limit concurrent mempool goroutines.
			// If the semaphore is full, skip this tx to avoid unbounded goroutine growth.
			select {
			case m.mempoolSem <- struct{}{}:
				go func(hash common.Hash) {
					defer func() { <-m.mempoolSem }()
					defer func() {
						if r := recover(); r != nil {
							logger.Error("[MEMPOOL] processPendingTx panic",
								logger.String("tx", hash.Hex()),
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

//  SNOWSIGHT MEMPOOL STREAM — PRE-DECODED TRANSACTIONS

// snowsightAuthMsg is the fixed message Snowsight requires for EIP-191 auth.
const snowsightAuthMsg = "Sign this message to authenticate your wallet with Snowsight."

// snowsightTx represents a pre-decoded pending transaction from Snowsight stream.
type snowsightTx struct {
	Hash                 string `json:"hash"`
	From                 string `json:"from"`
	To                   string `json:"to"`
	Input                string `json:"input"` // hex-encoded calldata
	Value                string `json:"value"`
	Gas                  string `json:"gas"`
	GasPrice             string `json:"gasPrice"`
	MaxFeePerGas         string `json:"maxFeePerGas"`
	MaxPriorityFeePerGas string `json:"maxPriorityFeePerGas"`
	Nonce                string `json:"nonce"`
	TxType               string `json:"txType"`
}

// snowsightAuthResp represents the authentication response from Snowsight.
type snowsightAuthResp struct {
	Status               string `json:"status"`
	EndBlock             int64  `json:"endBlock"`
	TimeLeftEstimateDays string `json:"timeLeftEstimateDays"`
}

// runSnowsightSubscription connects to the Snowsight mempool stream,
// authenticates with EIP-191 signed wallet, and processes pre-decoded transactions.
// Snowsight sends full tx data (to, input, gas, etc.) — no need for GetTransactionByHash.
func (m *AvalancheMempoolScanner) runSnowsightSubscription() error {
	wallet := m.executor.evmClient.GetWallet()
	if wallet == nil {
		return fmt.Errorf("wallet required for Snowsight authentication")
	}

	// Sign auth message with EIP-191 (personal_sign)
	signature, err := wallet.SignPersonalMessage([]byte(snowsightAuthMsg))
	if err != nil {
		return fmt.Errorf("sign Snowsight auth message: %w", err)
	}
	sigHex := "0x" + hex.EncodeToString(signature)

	// Connect via gorilla/websocket (Snowsight uses plain WS, not JSON-RPC)
	u, err := url.Parse(m.snowsightWS)
	if err != nil {
		return fmt.Errorf("parse Snowsight URL: %w", err)
	}

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}
	conn, _, err := dialer.DialContext(m.ctx, u.String(), nil)
	if err != nil {
		return fmt.Errorf("connect to Snowsight %s: %w", u.Host, err)
	}
	defer conn.Close()

	// Send authentication payload
	authPayload := map[string]interface{}{
		"signed_key":        sigHex,
		"include_finalized": true,
	}
	if err := conn.WriteJSON(authPayload); err != nil {
		return fmt.Errorf("send Snowsight auth: %w", err)
	}

	// Read auth response
	_, authMsg, err := conn.ReadMessage()
	if err != nil {
		return fmt.Errorf("read Snowsight auth response: %w", err)
	}

	var authResp snowsightAuthResp
	if err := json.Unmarshal(authMsg, &authResp); err != nil {
		return fmt.Errorf("parse Snowsight auth response: %w (raw: %s)", err, string(authMsg[:min(200, len(authMsg))]))
	}

	if authResp.Status != "authenticated" {
		return fmt.Errorf("Snowsight auth failed: status=%s (raw: %s)", authResp.Status, string(authMsg[:min(200, len(authMsg))]))
	}

	m.snowsightAuthed.Store(true)
	logger.Info("[SNOWSIGHT] authenticated — mempool stream active",
		logger.String("wallet", wallet.Address().Hex()),
		logger.Int64("end_block", authResp.EndBlock),
		logger.String("time_left_days", authResp.TimeLeftEstimateDays),
	)

	// Set read deadline: Snowsight should send txs constantly,
	// if no message in 60s something is wrong.
	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	// Main receive loop
	for {
		select {
		case <-m.ctx.Done():
			return nil
		default:
		}

		_, msg, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				return fmt.Errorf("Snowsight connection closed normally")
			}
			return fmt.Errorf("Snowsight read error: %w", err)
		}

		// Reset read deadline on every message
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))

		m.totalPending.Add(1)
		m.snowsightTxs.Add(1)

		// Parse pre-decoded transaction
		var stx snowsightTx
		if err := json.Unmarshal(msg, &stx); err != nil {
			continue // skip malformed
		}

		if stx.Hash == "" || stx.To == "" {
			continue // skip contract creation or empty
		}

		txHash := common.HexToHash(stx.Hash)

		// Dedup check
		if m.isDuplicate(txHash) {
			continue
		}

		// Use semaphore to limit concurrent processing
		select {
		case m.mempoolSem <- struct{}{}:
			go func(tx snowsightTx, hash common.Hash) {
				defer func() { <-m.mempoolSem }()
				defer func() {
					if r := recover(); r != nil {
						logger.Error("[SNOWSIGHT] processSnowsightTx panic",
							logger.String("tx", hash.Hex()[:14]),
							logger.Any("recover", r),
						)
					}
				}()
				m.processSnowsightTx(tx, hash)
			}(stx, txHash)
		default:
			m.totalDropped.Add(1)
		}
	}
}

// processSnowsightTx processes a pre-decoded transaction from Snowsight.
// No RPC call needed — Snowsight already provides to, input, gas params.
func (m *AvalancheMempoolScanner) processSnowsightTx(stx snowsightTx, txHash common.Hash) {
	pipelineStart := time.Now()

	// Scan tx.To and calldata for known pool addresses
	toAddr := common.HexToAddress(stx.To)
	matchedPools := m.scanSnowsightForPools(toAddr, stx.Input)

	if len(matchedPools) == 0 {
		return
	}

	m.totalMatched.Add(1)

	matchMs := float64(time.Since(pipelineStart).Microseconds()) / 1000.0
	logger.Info("[SNOWSIGHT-ARB] step=pool_match",
		logger.String("tx", txHash.Hex()[:14]),
		logger.Int("pools_matched", len(matchedPools)),
		logger.String("match_ms", fmt.Sprintf("%.2f", matchMs)),
	)

	// Rate limit: don't trigger more than once per 20ms
	m.lastTriggerMu.Lock()
	if time.Since(m.lastTrigger) < 20*time.Millisecond {
		m.lastTriggerMu.Unlock()
		return
	}
	m.lastTrigger = time.Now()
	m.lastTriggerMu.Unlock()

	// Build PendingSwapInfo from Snowsight gas params
	swap := &PendingSwapInfo{TxHash: txHash}
	if stx.MaxFeePerGas != "" {
		swap.GasFeeCap = hexToBigInt(stx.MaxFeePerGas)
	}
	if stx.MaxPriorityFeePerGas != "" {
		swap.GasTipCap = hexToBigInt(stx.MaxPriorityFeePerGas)
	}
	if stx.GasPrice != "" && swap.GasFeeCap == nil {
		swap.GasPrice = hexToBigInt(stx.GasPrice)
	}

	// Trigger arb scan with fresh reserves (reuse existing logic)
	// Build a minimal types.Transaction for fireAndForgetArb compatibility
	m.triggerArbScanFromSnowsight(txHash, matchedPools, swap, pipelineStart)
}

// scanSnowsightForPools scans tx.To and hex-encoded calldata for known pool addresses.
func (m *AvalancheMempoolScanner) scanSnowsightForPools(to common.Address, inputHex string) []uint64 {
	m.executor.poolAddrIndexMu.RLock()
	defer m.executor.poolAddrIndexMu.RUnlock()

	if len(m.executor.poolAddrToIndex) == 0 {
		return nil
	}

	matched := make(map[uint64]struct{})

	// Check tx.To
	if poolIdx, ok := m.executor.poolAddrToIndex[to]; ok {
		matched[poolIdx] = struct{}{}
	}

	// Parse calldata from hex and scan for addresses in ABI-encoded 32-byte words
	inputHex = strings.TrimPrefix(inputHex, "0x")
	if len(inputHex) > 8 { // skip 4-byte selector (8 hex chars)
		data, err := hex.DecodeString(inputHex[8:])
		if err == nil {
			for offset := 0; offset+32 <= len(data); offset += 32 {
				word := data[offset : offset+32]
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

// triggerArbScanFromSnowsight is like triggerArbScan but without needing types.Transaction.
func (m *AvalancheMempoolScanner) triggerArbScanFromSnowsight(
	txHash common.Hash,
	matchedPools []uint64,
	swap *PendingSwapInfo,
	pipelineStart time.Time,
) {
	m.totalScanned.Add(1)

	graph := m.executor.graph.Load()
	if graph == nil {
		return
	}

	avaxPriceUSD := m.executor.GetNativePriceUSD()
	if avaxPriceUSD.IsZero() {
		return
	}

	m.executor.lastBaseFeeMu.RLock()
	baseFee := m.executor.lastBaseFee
	m.executor.lastBaseFeeMu.RUnlock()
	if baseFee == nil || baseFee.Sign() <= 0 {
		return
	}

	// Use cached reserves, overlay fresh data for matched pools
	reserveStart := time.Now()

	m.executor.reservesMu.RLock()
	reservesMap := make(map[uint64]*OnchainReserveData, len(m.executor.reserves))
	for i := range m.executor.reserves {
		res := m.executor.reserves[i]
		reservesMap[res.PoolIndex] = &res
	}
	m.executor.reservesMu.RUnlock()

	if len(reservesMap) == 0 {
		return
	}

	// Fetch FRESH reserves for matched pools
	freshCtx, freshCancel := context.WithTimeout(m.ctx, 50*time.Millisecond)
	freshData, freshErr := m.executor.callScanReserves(freshCtx, matchedPools)
	freshCancel()

	if freshErr == nil && len(freshData) > 0 {
		for i := range freshData {
			r := freshData[i]
			reservesMap[r.PoolIndex] = &r
		}
	}

	reserveMs := float64(time.Since(reserveStart).Microseconds()) / 1000.0

	// Build pools map
	m.executor.poolsMu.RLock()
	poolsMap := make(map[uint64]*OnchainPoolInfo, len(m.executor.pools))
	for i := range m.executor.pools {
		p := m.executor.pools[i]
		poolsMap[p.Index] = &p
	}
	m.executor.poolsMu.RUnlock()

	// Apply low-liquidity filter
	m.executor.lowLiqPoolsMu.RLock()
	for poolIdx := range m.executor.lowLiqPools {
		delete(reservesMap, poolIdx)
	}
	m.executor.lowLiqPoolsMu.RUnlock()

	blacklist := m.executor.getBlacklistSnapshot()
	// Use real skipRoutes and v3DeadDirs from executor.
	blockNum := m.executor.lastBlock.Load()
	skipRoutes := m.executor.getSkipRoutesSnapshot(blockNum)
	v3Dead := m.executor.getV3DeadDirsSnapshot()

	// Run arb search
	arbStart := time.Now()
	opps := graph.FindAllProfitableOpportunities(
		reservesMap, poolsMap,
		m.executor.minProfitAfterGas,
		avaxPriceUSD,
		m.executor.maxFlashAmountUSD,
		baseFee,
		blacklist,
		skipRoutes,
		v3Dead,
		nil,
	)
	arbMs := float64(time.Since(arbStart).Microseconds()) / 1000.0
	totalMs := float64(time.Since(pipelineStart).Microseconds()) / 1000.0

	if len(opps) == 0 {
		logger.Debug("[SNOWSIGHT-ARB] no_opps",
			logger.String("tx", txHash.Hex()[:14]),
			logger.String("reserve_ms", fmt.Sprintf("%.2f", reserveMs)),
			logger.String("arb_ms", fmt.Sprintf("%.2f", arbMs)),
			logger.String("total_ms", fmt.Sprintf("%.2f", totalMs)),
		)
		return
	}

	var best *AvalancheOpportunity
	for _, opp := range opps {
		if best == nil || opp.ProfitUSD.GreaterThan(best.ProfitUSD) {
			best = opp
		}
	}

	m.totalArbs.Add(uint64(len(opps)))

	logger.Info("[SNOWSIGHT-ARB] step=arb_found",
		logger.String("tx", txHash.Hex()[:14]),
		logger.String("route", best.Route),
		logger.String("profit_usd", best.ProfitUSD.StringFixed(4)),
		logger.Int("opps", len(opps)),
		logger.String("reserve_ms", fmt.Sprintf("%.2f", reserveMs)),
		logger.String("arb_ms", fmt.Sprintf("%.2f", arbMs)),
		logger.String("total_ms", fmt.Sprintf("%.2f", totalMs)),
	)

	m.fireAndForgetArb(best, swap, pipelineStart)
}

// hexToBigInt parses a hex string (with or without "0x" prefix) to *big.Int.
func hexToBigInt(s string) *big.Int {
	s = strings.TrimPrefix(s, "0x")
	if s == "" {
		return nil
	}
	val := new(big.Int)
	val.SetString(s, 16)
	return val
}

//  TX PROCESSING — POOL ADDRESS SCAN (LOCAL WS)

// processPendingTx fetches a pending tx and scans for known pool addresses.
func (m *AvalancheMempoolScanner) processPendingTx(txHash common.Hash) {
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

	if len(matchedPools) == 0 {
		return
	}

	m.totalMatched.Add(1)

	logger.Info("[MEMPOOL-ARB] step=pool_match",
		logger.String("tx", txHash.Hex()[:14]),
		logger.Int("pools_matched", len(matchedPools)),
		logger.String("fetch_ms", fmt.Sprintf("%.2f", fetchMs)),
		logger.String("match_ms", fmt.Sprintf("%.2f", matchMs)),
	)

	// Rate limit: don't trigger more than once per 20ms (Avalanche 2s blocks need fast response)
	m.lastTriggerMu.Lock()
	if time.Since(m.lastTrigger) < 20*time.Millisecond {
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
func (m *AvalancheMempoolScanner) scanForPoolAddresses(tx *types.Transaction) []uint64 {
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

// triggerArbScan fetches fresh reserves and runs arb search.
func (m *AvalancheMempoolScanner) triggerArbScan(
	txHash common.Hash,
	tx *types.Transaction,
	matchedPools []uint64,
	pipelineStart time.Time,
) {
	m.totalScanned.Add(1)

	graph := m.executor.graph.Load()
	if graph == nil {
		return
	}

	avaxPriceUSD := m.executor.GetNativePriceUSD()
	if avaxPriceUSD.IsZero() {
		return
	}

	m.executor.lastBaseFeeMu.RLock()
	baseFee := m.executor.lastBaseFee
	m.executor.lastBaseFeeMu.RUnlock()
	if baseFee == nil || baseFee.Sign() <= 0 {
		return
	}

	// Use cached reserves as base, then overlay with fresh data for matched pools
	reserveStart := time.Now()

	m.executor.reservesMu.RLock()
	reservesMap := make(map[uint64]*OnchainReserveData, len(m.executor.reserves))
	for i := range m.executor.reserves {
		res := m.executor.reserves[i]
		reservesMap[res.PoolIndex] = &res
	}
	m.executor.reservesMu.RUnlock()

	if len(reservesMap) == 0 {
		return
	}

	// Fetch FRESH reserves for matched pools (single eth_call, <5ms on local node)
	freshCtx, freshCancel := context.WithTimeout(m.ctx, 50*time.Millisecond)
	freshData, freshErr := m.executor.callScanReserves(freshCtx, matchedPools)
	freshCancel()

	if freshErr == nil && len(freshData) > 0 {
		// Overlay fresh data onto cached reserves
		for i := range freshData {
			r := freshData[i]
			reservesMap[r.PoolIndex] = &r
		}
	}

	reserveMs := float64(time.Since(reserveStart).Microseconds()) / 1000.0

	// Build pools map
	m.executor.poolsMu.RLock()
	poolsMap := make(map[uint64]*OnchainPoolInfo, len(m.executor.pools))
	for i := range m.executor.pools {
		p := m.executor.pools[i]
		poolsMap[p.Index] = &p
	}
	m.executor.poolsMu.RUnlock()

	// Apply low-liquidity filter
	m.executor.lowLiqPoolsMu.RLock()
	for poolIdx := range m.executor.lowLiqPools {
		delete(reservesMap, poolIdx)
	}
	m.executor.lowLiqPoolsMu.RUnlock()

	blacklist := m.executor.getBlacklistSnapshot()
	// Use real skipRoutes and v3DeadDirs from executor.
	blockNum := m.executor.lastBlock.Load()
	skipRoutes := m.executor.getSkipRoutesSnapshot(blockNum)
	v3Dead := m.executor.getV3DeadDirsSnapshot()

	// Run arb search
	arbStart := time.Now()
	opps := graph.FindAllProfitableOpportunities(
		reservesMap, poolsMap,
		m.executor.minProfitAfterGas,
		avaxPriceUSD,
		m.executor.maxFlashAmountUSD,
		baseFee,
		blacklist,
		skipRoutes,
		v3Dead,
		nil, // dirtyRoutes=nil → full re-evaluation from mempool
	)
	arbMs := float64(time.Since(arbStart).Microseconds()) / 1000.0
	totalMs := float64(time.Since(pipelineStart).Microseconds()) / 1000.0

	if len(opps) == 0 {
		logger.Debug("[MEMPOOL-ARB] no_opps",
			logger.String("tx", txHash.Hex()[:14]),
			logger.String("reserve_ms", fmt.Sprintf("%.2f", reserveMs)),
			logger.String("arb_ms", fmt.Sprintf("%.2f", arbMs)),
			logger.String("total_ms", fmt.Sprintf("%.2f", totalMs)),
		)
		return
	}

	// Pick best opportunity
	var best *AvalancheOpportunity
	for _, opp := range opps {
		if best == nil || opp.ProfitUSD.GreaterThan(best.ProfitUSD) {
			best = opp
		}
	}

	m.totalArbs.Add(uint64(len(opps)))

	logger.Info("[MEMPOOL-ARB] step=arb_found",
		logger.String("tx", txHash.Hex()[:14]),
		logger.String("route", best.Route),
		logger.String("profit_usd", best.ProfitUSD.StringFixed(4)),
		logger.Int("opps", len(opps)),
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
	m.fireAndForgetArb(best, swap, pipelineStart)
}

//  FIRE-AND-FORGET EXECUTION

// PendingSwapInfo holds gas pricing info from the pending tx.
type PendingSwapInfo struct {
	TxHash    common.Hash
	GasPrice  *big.Int
	GasTipCap *big.Int
	GasFeeCap *big.Int
}

// fireAndForgetArb builds and sends an arb tx with competitive gas pricing.
func (m *AvalancheMempoolScanner) fireAndForgetArb(opp *AvalancheOpportunity, swap *PendingSwapInfo, pipelineStart time.Time) {
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()

	calldataStart := time.Now()

	flashSource := m.executor.determineFlashSource(ctx, opp.FlashToken, opp.FlashAmount)

	// Use adaptive competition discount instead of hardcoded 80%.
	// competitionMinProfitPct() returns 60-90 based on recent win rate.
	adaptivePct := m.executor.competitionMinProfitPct()
	minProfit := new(big.Int).Div(
		new(big.Int).Mul(opp.ExpectedProfit, big.NewInt(adaptivePct)),
		big.NewInt(100),
	)
	if flashSource == 1 {
		aaveFee := new(big.Int).Mul(opp.FlashAmount, big.NewInt(5))
		aaveFee.Div(aaveFee, big.NewInt(10000))
		minProfit.Sub(minProfit, aaveFee)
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
		FlashSource: flashSource,
	}

	// simulateRoute eth_call (FREE, 1-3ms) — prevents wasted gas on reverts
	// Skip for routes with LB pools (contract's _simulateLBSwap uses getReservesAndId
	// which doesn't exist on LB v2.1/v2.2). EstimateGas with executeWithoutCheck still validates.
	{
		// ArbitrumFlashBot supports LB pools (pool type 4), so LB routes are simulated.
		{
			simCtx, simCancel := context.WithTimeout(ctx, 2*time.Second)
			simOutput, simErr := m.executor.callSimulateRoute(simCtx, opp.Steps, opp.FlashAmount)
			simCancel()
			if simErr != nil {
				logger.Info("[MEMPOOL-ARB] ABORT: simulateRoute failed",
					logger.String("route", opp.Route),
					logger.String("error", simErr.Error()),
				)
				return
			}
			simProfit := new(big.Int).Sub(simOutput, opp.FlashAmount)
			if simProfit.Sign() <= 0 {
				logger.Info("[MEMPOOL-ARB] ABORT: simulateRoute shows no profit",
					logger.String("route", opp.Route),
					logger.String("sim_profit", simProfit.String()),
				)
				return
			}
		}
	}

	gasTipCap, gasFeeCap := m.buildCompetitiveGas(swap)

	wallet := m.executor.evmClient.GetWallet()
	if wallet == nil {
		logger.Error("[MEMPOOL-ARB] ABORT: wallet not configured")
		return
	}

	nonceCtx, nonceCancel := context.WithTimeout(ctx, 1*time.Second)
	nonce, err := m.executor.evmClient.GetPendingNonce(nonceCtx, wallet.Address())
	nonceCancel()
	if err != nil {
		logger.Error("[MEMPOOL-ARB] ABORT: nonce failed", logger.Err(err))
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

	callData, err := m.executor.contractABI.Pack("executeWithoutCheck", abiP)
	if err != nil {
		logger.Error("[MEMPOOL-ARB] ABORT: pack failed", logger.Err(err))
		return
	}

	const gasLimit = uint64(600_000)

	// Pre-flight eth_call before sending real TX.
	// Without this, mempool arb TXs were sent blind — reverts waste gas.
	{
		simCtx, simCancel := context.WithTimeout(ctx, 1*time.Second)
		simMsg := ethereum.CallMsg{
			From: wallet.Address(),
			To:   &m.executor.contractAddr,
			Gas:  gasLimit,
			Data: callData,
		}
		_, simErr := m.executor.evmClient.CallContract(simCtx, simMsg)
		simCancel()
		if simErr != nil {
			logger.Info("[MEMPOOL-ARB] ABORT: pre-flight sim failed",
				logger.String("route", opp.Route),
				logger.String("error", simErr.Error()),
			)
			return
		}
	}

	if m.executor.maxGasPrice.Sign() > 0 && gasFeeCap.Cmp(m.executor.maxGasPrice) > 0 {
		gasFeeCap = new(big.Int).Set(m.executor.maxGasPrice)
		if gasFeeCap.Cmp(gasTipCap) < 0 {
			return
		}
	}

	balCtx, balCancel := context.WithTimeout(ctx, 1*time.Second)
	balance, balErr := m.executor.evmClient.GetBalance(balCtx, wallet.Address())
	balCancel()
	if balErr != nil {
		return
	}
	gasCost := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), gasFeeCap)
	if balance.Cmp(gasCost) < 0 {
		logger.Warn("[MEMPOOL-ARB] ABORT: insufficient AVAX for gas")
		return
	}

	calldataMs := float64(time.Since(calldataStart).Microseconds()) / 1000.0

	// Sign transaction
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
		logger.Error("[MEMPOOL-ARB] ABORT: sign failed", logger.Err(err))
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
		logger.Error("[MEMPOOL-ARB] step=send FAILED",
			logger.Err(sendErr),
			logger.String("route", opp.Route),
			logger.String("trigger_tx", swap.TxHash.Hex()[:14]),
			logger.String("total_ms", fmt.Sprintf("%.2f", totalMs)),
		)
		return
	}

	// MEV Zone dual-submit: also send as a bundle for priority block inclusion
	if m.executor.mevZoneClient != nil {
		rawTxBytes, marshalErr := signedTx.MarshalBinary()
		if marshalErr == nil {
			rawTxHex := "0x" + hex.EncodeToString(rawTxBytes)
			targetBlock := m.executor.lastBlock.Load() + 1
			go m.executor.mevZoneClient.SendBundle(context.Background(), rawTxHex, targetBlock)
		}
	}

	m.totalSent.Add(1)
	m.executor.totalExecuted.Add(1)

	logger.Info("[MEMPOOL-ARB] === SENT ===",
		logger.String("trigger_tx", swap.TxHash.Hex()[:14]),
		logger.String("arb_tx", arbTxHash.Hex()),
		logger.String("route", opp.Route),
		logger.String("profit_usd", opp.ProfitUSD.StringFixed(4)),
		logger.Int("flash_source", int(flashSource)),
		logger.String("calldata_ms", fmt.Sprintf("%.2f", calldataMs)),
		logger.String("sign_ms", fmt.Sprintf("%.2f", signMs)),
		logger.String("send_ms", fmt.Sprintf("%.2f", sendMs)),
		logger.String("total_ms", fmt.Sprintf("%.2f", totalMs)),
	)

	m.executor.writeDebug(DebugLogEntry{
		Block:       m.executor.lastBlock.Load(),
		Event:       "mempool_arb_sent",
		Route:       opp.Route,
		ProfitUSD:   opp.ProfitUSD.StringFixed(6),
		TxHash:      arbTxHash.Hex(),
		FlashSource: flashSource,
		Success:     true,
		Duration:    fmt.Sprintf("%.2fms", totalMs),
	})
}

// buildCompetitiveGas computes gas params that compete with the trigger tx.
func (m *AvalancheMempoolScanner) buildCompetitiveGas(swap *PendingSwapInfo) (*big.Int, *big.Int) {
	m.executor.lastBaseFeeMu.RLock()
	baseFee := m.executor.lastBaseFee
	m.executor.lastBaseFeeMu.RUnlock()

	defaultTip := big.NewInt(3_000_000_000)     // 3 gwei
	defaultFeeCap := big.NewInt(50_000_000_000) // 50 gwei

	if baseFee == nil {
		return defaultTip, defaultFeeCap
	}

	var victimTip, victimFeeCap *big.Int

	if swap.GasFeeCap != nil && swap.GasFeeCap.Sign() > 0 {
		victimFeeCap = swap.GasFeeCap
		if swap.GasTipCap != nil && swap.GasTipCap.Sign() > 0 {
			victimTip = swap.GasTipCap
		} else {
			victimTip = big.NewInt(2_000_000_000)
		}
	} else if swap.GasPrice != nil && swap.GasPrice.Sign() > 0 {
		victimFeeCap = swap.GasPrice
		victimTip = new(big.Int).Sub(swap.GasPrice, baseFee)
		if victimTip.Sign() <= 0 {
			victimTip = big.NewInt(2_000_000_000)
		}
	} else {
		return defaultTip, defaultFeeCap
	}

	// Our tip = victim's tip * 110%
	ourTip := new(big.Int).Mul(victimTip, big.NewInt(110))
	ourTip.Div(ourTip, big.NewInt(100))

	minTip := big.NewInt(2_000_000_000) // 2 gwei floor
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
func (m *AvalancheMempoolScanner) isDuplicate(hash common.Hash) bool {
	m.seenTxsMu.Lock()
	defer m.seenTxsMu.Unlock()

	if _, seen := m.seenTxs[hash]; seen {
		return true
	}
	m.seenTxs[hash] = time.Now()
	return false
}

// cleanupLoop periodically removes stale entries from the dedup cache and logs stats.
func (m *AvalancheMempoolScanner) cleanupLoop() {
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
			source := "local_ws"
			if m.snowsightAuthed.Load() {
				source = "snowsight"
			}
			pending := m.totalPending.Load()
			logger.Info("[MEMPOOL-STATS] periodic",
				logger.String("source", source),
				logger.Uint64("pending_received", pending),
				logger.Uint64("pool_matched", m.totalMatched.Load()),
				logger.Uint64("arb_scans", m.totalScanned.Load()),
				logger.Uint64("arbs_found", m.totalArbs.Load()),
				logger.Uint64("txs_sent", m.totalSent.Load()),
				logger.Uint64("dropped", m.totalDropped.Load()),
				logger.Bool("txpool_available", m.txpoolAvailable.Load()),
			)
			// Warn if subscription is active but receiving zero pending TXs
			if pending == 0 && !m.zeroPendingWarned.Load() {
				m.zeroPendingWarned.Store(true)
				logger.Warn("[MEMPOOL] Avalanche mempool receiving 0 pending TXs — node may not have txpool API enabled",
					logger.String("action", "Add txpool to eth-apis in C-chain config: ~/.avalanchego/configs/chains/C/config.json"),
					logger.String("example_config", `{"eth-apis":["eth","eth-filter","net","web3","internal-eth","internal-blockchain","internal-transaction","internal-tx-pool","internal-account","txpool"]}`),
				)
			}
		}
	}
}

// cleanupSeenTxs removes tx hashes older than 60 seconds from the dedup cache.
func (m *AvalancheMempoolScanner) cleanupSeenTxs() {
	m.seenTxsMu.Lock()
	defer m.seenTxsMu.Unlock()

	cutoff := time.Now().Add(-60 * time.Second)
	for hash, ts := range m.seenTxs {
		if ts.Before(cutoff) {
			delete(m.seenTxs, hash)
		}
	}
}

// fmtMs formats a duration as milliseconds with 1 decimal place.
func fmtMs(d time.Duration) string {
	return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000.0)
}

// GetStats returns mempool scanner statistics.
func (m *AvalancheMempoolScanner) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"total_pending":    m.totalPending.Load(),
		"total_matched":    m.totalMatched.Load(),
		"total_scanned":    m.totalScanned.Load(),
		"total_arbs":       m.totalArbs.Load(),
		"total_sent":       m.totalSent.Load(),
		"txpool_available": m.txpoolAvailable.Load(),
	}
}

//  TXPOOL SUPPORT DETECTION + POLLING FALLBACK

// checkTxpoolSupport probes the node for txpool API availability.
// Returns true if txpool_status succeeds, false otherwise.
func (m *AvalancheMempoolScanner) checkTxpoolSupport() bool {
	client, err := m.executor.evmClient.GetClient()
	if err != nil {
		return false
	}

	ctx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
	defer cancel()

	var status map[string]string
	err = client.Client().CallContext(ctx, &status, "txpool_status")
	if err != nil {
		logger.Warn("[MEMPOOL] txpool API not available on Avalanche node",
			logger.Err(err),
			logger.String("fix", "Enable txpool in avalanchego C-chain config: ~/.avalanchego/configs/chains/C/config.json"),
			logger.String("example_config", `{"eth-apis":["eth","eth-filter","net","web3","internal-eth","internal-blockchain","internal-transaction","internal-tx-pool","internal-account","txpool"]}`),
		)
		return false
	}

	logger.Info("[MEMPOOL] txpool API available on Avalanche node — enabling polling fallback",
		logger.String("pending", status["pending"]),
		logger.String("queued", status["queued"]),
	)
	return true
}

// runTxpoolPolling polls txpool_content every 200ms as a backup data source.
// This catches pending TXs even if the WS newPendingTransactions subscription
// doesn't work (common on Avalanche nodes without full txpool WS support).
func (m *AvalancheMempoolScanner) runTxpoolPolling() {
	defer m.wg.Done()

	const pollInterval = 200 * time.Millisecond
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	logger.Info("[MEMPOOL] txpool_content polling started", logger.String("interval", "200ms"))

	consecutiveErrors := 0
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			if err := m.pollTxpoolContent(); err != nil {
				consecutiveErrors++
				if consecutiveErrors == 5 {
					logger.Warn("[MEMPOOL] txpool_content polling failing repeatedly, stopping",
						logger.Err(err),
						logger.Int("consecutive_errors", consecutiveErrors),
					)
					m.txpoolAvailable.Store(false)
					return
				}
			} else {
				consecutiveErrors = 0
			}
		}
	}
}

// pollTxpoolContent fetches txpool_content and feeds pending TX hashes into processPendingTx.
func (m *AvalancheMempoolScanner) pollTxpoolContent() error {
	client, err := m.executor.evmClient.GetClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
	defer cancel()

	// Raw JSON deserialization to handle unsupported tx types (EIP-7702 etc.)
	var rawResult map[string]map[string]map[string]json.RawMessage
	err = client.Client().CallContext(ctx, &rawResult, "txpool_content")
	if err != nil {
		return fmt.Errorf("txpool_content: %w", err)
	}

	rawPending, ok := rawResult["pending"]
	if !ok {
		return nil
	}

	// Extract TX hashes from pending pool and process via standard pipeline
	for _, nonceTxs := range rawPending {
		for _, rawTx := range nonceTxs {
			// Minimal JSON parse to extract hash
			var txStub struct {
				Hash string `json:"hash"`
			}
			if err := json.Unmarshal(rawTx, &txStub); err != nil || txStub.Hash == "" {
				continue
			}
			txHash := common.HexToHash(txStub.Hash)
			m.totalPending.Add(1)

			if m.isDuplicate(txHash) {
				continue
			}

			// Use semaphore to limit concurrent processing
			select {
			case m.mempoolSem <- struct{}{}:
				go func(hash common.Hash) {
					defer func() { <-m.mempoolSem }()
					defer func() {
						if r := recover(); r != nil {
							logger.Error("[MEMPOOL] processPendingTx panic (txpool)",
								logger.String("tx", hash.Hex()),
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
	return nil
}
