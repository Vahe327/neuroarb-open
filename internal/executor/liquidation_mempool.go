package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

// liqPrivateHTTPClient is a dedicated HTTP client for private relay endpoints (48.club, MEV Zone).
// Uses tight timeouts to avoid blocking on slow relays.
var liqPrivateHTTPClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: txgate.Transport(&http.Transport{
		DialContext:         (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
		TLSHandshakeTimeout: 2 * time.Second,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
	}),
}

// LIQUIDATION MODULE — Mempool Watcher
//
// Watches pending transactions for events that may trigger liquidations:
// 1. Chainlink Oracle updates (transmit() = 0xc9807539) → emergency rescan
// 2. Competitor liquidations (liquidateBorrow/liquidationCall) → backrun
// 3. Large swaps (>$10K on lending pool tokens) → emergency rescan
//
// Supports BSC (public mempool), Avalanche (limited mempool via MEV Zone),
// and Sonic (public mempool, direct TX only — no private relay).

// LiquidationMempoolWatcher monitors pending transactions for liquidation triggers.
type LiquidationMempoolWatcher struct {
	monitor     *LiquidationMonitor
	bscClient   *evm.EVMClient
	avaxClient  *evm.EVMClient
	sonicClient *evm.EVMClient

	// Known Chainlink aggregator addresses (populated from lending markets)
	chainlinkAggregators   map[common.Address]string // address → token symbol
	chainlinkAggregatorsMu sync.RWMutex

	// Known lending pool tokens (for large swap detection)
	lendingTokens   map[common.Address]bool
	lendingTokensMu sync.RWMutex

	// Rate limiting: don't rescan more than once per N milliseconds
	lastEmergencyScan   map[string]time.Time // chain → last scan time
	lastEmergencyScanMu sync.Mutex
	lastTargetedScan    map[string]time.Time // chain → last targeted scan time
	lastTargetedScanMu  sync.Mutex

	// Stats
	totalPending       atomic.Uint64
	totalOracleUpdates atomic.Uint64
	totalBackruns      atomic.Uint64
	totalLargeSwaps    atomic.Uint64
	totalRescans       atomic.Uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Known function selectors for mempool filtering.
var (
	// Chainlink OCR: transmit(bytes,bytes32[],bytes32[],bytes32)
	liqMempoolSelectorTransmit = [4]byte{0xc9, 0x80, 0x75, 0x39}

	// Venus/Benqi: liquidateBorrow(address,uint256,address)
	liqMempoolSelectorLiquidateBorrow = [4]byte{0xf5, 0xe3, 0xc4, 0x62}

	// Aave V3: liquidationCall(address,address,address,uint256,bool)
	liqMempoolSelectorLiquidationCall = [4]byte{0x00, 0xa7, 0x18, 0xa9}

	// Common V2 swap selectors for large swap detection
	liqMempoolSelectorSwapExact = [4]byte{0x38, 0xed, 0x17, 0x39} // swapExactTokensForTokens
	liqMempoolSelectorSwapETH   = [4]byte{0x7f, 0xf3, 0x6a, 0xb5} // swapExactETHForTokens

	// V3 swap selectors for large swap detection (were missing)
	liqMempoolSelectorExactInputSingle = [4]byte{0x41, 0x4b, 0xf3, 0x89} // exactInputSingle
	liqMempoolSelectorExactInput       = [4]byte{0xc0, 0x4b, 0x8d, 0x59} // exactInput
	liqMempoolSelectorMulticall        = [4]byte{0xac, 0x96, 0x50, 0xd8} // multicall(uint256,bytes[])
	liqMempoolSelectorMulticall02      = [4]byte{0x5a, 0xe4, 0x01, 0xdc} // multicall(uint256,bytes[]) — SwapRouter02

	// Chainlink AnswerUpdated(int256 current, uint256 roundId, uint256 updatedAt)
	liqTopicAnswerUpdated = crypto.Keccak256Hash([]byte("AnswerUpdated(int256,uint256,uint256)"))
)

// NewLiquidationMempoolWatcher creates a new mempool watcher for the liquidation module.
func NewLiquidationMempoolWatcher(
	monitor *LiquidationMonitor,
	bscClient *evm.EVMClient,
	avaxClient *evm.EVMClient,
	sonicClient *evm.EVMClient,
) *LiquidationMempoolWatcher {
	ctx, cancel := context.WithCancel(monitor.ctx)
	return &LiquidationMempoolWatcher{
		monitor:              monitor,
		bscClient:            bscClient,
		avaxClient:           avaxClient,
		sonicClient:          sonicClient,
		chainlinkAggregators: make(map[common.Address]string),
		lendingTokens:        make(map[common.Address]bool),
		lastEmergencyScan:    make(map[string]time.Time),
		lastTargetedScan:     make(map[string]time.Time),
		ctx:                  ctx,
		cancel:               cancel,
	}
}

// Start launches mempool watching goroutines.
func (w *LiquidationMempoolWatcher) Start() {
	// Populate known lending tokens from loaded markets
	w.populateLendingTokens()

	if w.bscClient != nil {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.watchChainMempool("bsc", w.bscClient)
		}()
	}

	// Avalanche: block-based scan ONLY.
	// Avalanche nodes do NOT expose pending TX mempool — the subscription
	// just spams "no pending TX for 30s" errors and triggers useless emergency rescans.
	// Oracle price changes are caught via subscribeOracleEvents (AnswerUpdated).
	if w.avaxClient != nil {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.watchChainBlocks("avalanche", w.avaxClient)
		}()
	}

	// Sonic: mempool only (no block-scan fallback).
	// Block-scan is redundant for Sonic: subscribeOracleEvents, subscribeDEXPriceEvents,
	// and subscribeAavePoolEvents already catch all triggers via WS events.
	// Removing watchChainBlocks eliminates polling BlockByNumber every 500ms,
	// reducing RPC load on sonicd and preventing WS disconnects.
	if w.sonicClient != nil {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.watchChainMempool("sonic", w.sonicClient)
		}()
	}

	// Oracle event subscriptions (WebSocket-based, much faster than block scanning)
	// BSC: already covered by mempool pending TX detection (transmit() selector)
	// Avalanche: subscribe to AnswerUpdated events on oracle contracts
	// Sonic: subscribe to AnswerUpdated events on oracle contracts
	if w.avaxClient != nil {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.subscribeOracleEvents("avalanche", w.avaxClient)
		}()
	}
	if w.bscClient != nil {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.subscribeOracleEvents("bsc", w.bscClient)
		}()
	}
	if w.sonicClient != nil {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.subscribeOracleEvents("sonic", w.sonicClient)
		}()
	}

	// ENHANCED TRIGGERS — all chains, all parallel
	//
	// BSC:       Aave Events + 30s rescan (DEX skipped — mempool already catches swaps)
	// Avalanche: Aave Events + DEX Monitor + 30s rescan
	// Sonic:     Aave Events + DEX Monitor + 30s rescan

	// BSC: Aave Events + 30s rescan
	if w.bscClient != nil {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.subscribeAavePoolEvents("bsc", w.bscClient)
		}()
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.periodicFullRescan("bsc")
		}()
	}

	// Avalanche: Aave Events + DEX Monitor + 30s rescan
	if w.avaxClient != nil {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.subscribeAavePoolEvents("avalanche", w.avaxClient)
		}()
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.subscribeDEXPriceEvents("avalanche", w.avaxClient)
		}()
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.periodicFullRescan("avalanche")
		}()
	}

	// Sonic: Aave Events + DEX Monitor + 30s rescan
	if w.sonicClient != nil {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.subscribeAavePoolEvents("sonic", w.sonicClient)
		}()
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.subscribeDEXPriceEvents("sonic", w.sonicClient)
		}()
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			w.periodicFullRescan("sonic")
		}()
	}

	// Stats logger
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.statsLoop()
	}()

	logger.Info("[LIQUIDATION-MP] Mempool watcher started",
		logger.Bool("bsc", w.bscClient != nil),
		logger.Bool("avalanche", w.avaxClient != nil),
		logger.Bool("sonic", w.sonicClient != nil),
	)
}

// Stop gracefully shuts down the mempool watcher.
func (w *LiquidationMempoolWatcher) Stop() {
	w.cancel()
	w.wg.Wait()
	logger.Info("[LIQUIDATION-MP] Mempool watcher stopped")
}

// Mempool subscription

// watchChainMempool subscribes to pending transactions with auto-reconnect.
func (w *LiquidationMempoolWatcher) watchChainMempool(chain string, client *evm.EVMClient) {
	logger.Info("[LIQUIDATION-MP] Starting mempool watch",
		logger.String("chain", chain))

	retryDelay := 2 * time.Second
	maxRetryDelay := 60 * time.Second

	for {
		select {
		case <-w.ctx.Done():
			return
		default:
		}

		startTime := time.Now()
		err := w.subscribePending(chain, client)
		elapsed := time.Since(startTime)

		if err != nil {
			// Check if this chain doesn't support pending TX subscription at all
			errStr := err.Error()
			if strings.Contains(errStr, "not supported") || strings.Contains(errStr, "not available") {
				logger.Info("[LIQUIDATION-MP] Pending TX subscription not supported, disabling mempool watch",
					logger.String("chain", chain))
				return // Stop trying — chain doesn't support mempool subscription
			}

			logger.Warn("[LIQUIDATION-MP] Subscription error, reconnecting",
				logger.String("chain", chain),
				logger.String("retry_delay", retryDelay.String()),
				logger.Err(err))
		}

		// Reset backoff if subscription ran for > 30s
		if elapsed > 30*time.Second {
			retryDelay = 2 * time.Second
		}

		select {
		case <-time.After(retryDelay):
		case <-w.ctx.Done():
			return
		}

		// Exponential backoff capped at maxRetryDelay
		retryDelay = retryDelay * 2
		if retryDelay > maxRetryDelay {
			retryDelay = maxRetryDelay
		}
	}
}

// watchChainBlocks scans confirmed blocks for oracle updates and competitor liquidations.
// Used as a fallback when mempool subscription is not available (e.g. Avalanche).
// Not a backrun (TXs are already confirmed), but detects competitor partial liquidations
// to capture the remaining 50% in the next block.
func (w *LiquidationMempoolWatcher) watchChainBlocks(chain string, client *evm.EVMClient) {
	logger.Info("[LIQUIDATION-MP] Starting block-scan watch",
		logger.String("chain", chain))

	var lastBlock uint64
	tickInterval := 2 * time.Second
	if chain == "sonic" {
		tickInterval = 500 * time.Millisecond // Sonic 0.5s blocks
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			ethClient, err := client.GetClient()
			if err != nil {
				continue
			}
			currentBlock, err := ethClient.BlockNumber(w.ctx)
			if err != nil || currentBlock <= lastBlock {
				continue
			}

			// Process new blocks since last check
			startBlock := lastBlock + 1
			if lastBlock == 0 {
				startBlock = currentBlock // Only process current block on first run
			}

			for blk := startBlock; blk <= currentBlock; blk++ {
				w.scanBlockForTriggers(chain, client, blk)
			}
			lastBlock = currentBlock
		}
	}
}

// scanBlockForTriggers checks all transactions in a confirmed block for liquidation triggers.
func (w *LiquidationMempoolWatcher) scanBlockForTriggers(chain string, client *evm.EVMClient, blockNum uint64) {
	ethClient, err := client.GetClient()
	if err != nil {
		return
	}

	block, err := ethClient.BlockByNumber(w.ctx, new(big.Int).SetUint64(blockNum))
	if err != nil {
		return
	}

	for _, tx := range block.Transactions() {
		to := tx.To()
		if to == nil {
			continue
		}
		data := tx.Data()
		if len(data) < 4 {
			continue
		}

		var sel [4]byte
		copy(sel[:], data[:4])

		switch sel {
		case liqMempoolSelectorTransmit:
			// Only count as oracle update if target is a known Chainlink aggregator.
			// Use handleOracleUpdate for targeted rescan (OPT-5) instead of emergency full-scan.
			w.chainlinkAggregatorsMu.RLock()
			_, isKnown := w.chainlinkAggregators[*to]
			w.chainlinkAggregatorsMu.RUnlock()
			if isKnown {
				w.handleOracleUpdate(chain, tx, *to)
			}
			// Do NOT return — continue processing other TXs in this block

		case liqMempoolSelectorLiquidateBorrow:
			w.handleCompetitorLiquidation(chain, tx, *to, data, false)

		case liqMempoolSelectorLiquidationCall:
			w.handleCompetitorLiquidation(chain, tx, *to, data, true)

		case liqMempoolSelectorSwapExact, liqMempoolSelectorSwapETH,
			liqMempoolSelectorExactInputSingle, liqMempoolSelectorExactInput,
			liqMempoolSelectorMulticall, liqMempoolSelectorMulticall02:
			w.handleLargeSwap(chain, tx, data)
		}
	}
}

// subscribePending subscribes to pending transaction hashes and fetches interesting ones.
func (w *LiquidationMempoolWatcher) subscribePending(chain string, client *evm.EVMClient) error {
	pool := client.GetPool()
	if pool == nil {
		return fmt.Errorf("no RPC pool for %s", chain)
	}

	// Use WebSocket client explicitly — EthSubscribe requires WS/IPC, not HTTP
	rpcClient, err := pool.GetWebSocketRPCClient()
	if err != nil {
		return fmt.Errorf("get websocket rpc client for %s: %w", chain, err)
	}

	txHashCh := make(chan common.Hash, 500)
	sub, err := rpcClient.EthSubscribe(w.ctx, txHashCh, "newPendingTransactions")
	if err != nil {
		return fmt.Errorf("subscribe pending: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("[LIQUIDATION-MP] Pending TX subscription active",
		logger.String("chain", chain))

	// Increased semaphore from 5 to 50 for mempool TX fetches
	sem := make(chan struct{}, 50)

	for {
		select {
		case <-w.ctx.Done():
			return nil

		case err := <-sub.Err():
			return fmt.Errorf("subscription error: %w", err)

		case txHash := <-txHashCh:
			w.totalPending.Add(1)

			select {
			case sem <- struct{}{}:
				go func(hash common.Hash) {
					defer func() { <-sem }()
					w.processPendingTx(chain, client, hash)
				}(txHash)
			default:
				// Skip if too many in flight
			}

		case <-time.After(30 * time.Second):
			return fmt.Errorf("no pending TX for 30s on %s", chain)
		}
	}
}

// processPendingTx fetches and analyzes a pending transaction.
func (w *LiquidationMempoolWatcher) processPendingTx(chain string, client *evm.EVMClient, txHash common.Hash) {
	ethClient, err := client.GetClient()
	if err != nil {
		return
	}

	tx, _, err := ethClient.TransactionByHash(w.ctx, txHash)
	if err != nil || tx == nil {
		return
	}

	to := tx.To()
	if to == nil {
		return // Contract creation
	}

	data := tx.Data()
	if len(data) < 4 {
		return
	}

	var sel [4]byte
	copy(sel[:], data[:4])

	switch sel {
	case liqMempoolSelectorTransmit:
		// Only handle transmit() from known Chainlink aggregators
		w.chainlinkAggregatorsMu.RLock()
		_, isKnown := w.chainlinkAggregators[*to]
		w.chainlinkAggregatorsMu.RUnlock()
		if isKnown {
			w.handleOracleUpdate(chain, tx, *to)
		}

	case liqMempoolSelectorLiquidateBorrow:
		w.handleCompetitorLiquidation(chain, tx, *to, data, false)

	case liqMempoolSelectorLiquidationCall:
		w.handleCompetitorLiquidation(chain, tx, *to, data, true)

	case liqMempoolSelectorSwapExact, liqMempoolSelectorSwapETH,
		liqMempoolSelectorExactInputSingle, liqMempoolSelectorExactInput,
		liqMempoolSelectorMulticall, liqMempoolSelectorMulticall02:
		w.handleLargeSwap(chain, tx, data)
	}
}

// Trigger handlers

// handleOracleUpdate processes a Chainlink transmit() call.
// OPT-2: On BSC (mempool available), parse OCR report to extract new median price,
// then preemptively evaluate HOT-cached borrowers BEFORE the oracle TX confirms.
// This gives ~450ms head start over competitors who wait for confirmation.
// Falls back to emergency rescan if OCR parsing fails or no HOT positions affected.
func (w *LiquidationMempoolWatcher) handleOracleUpdate(chain string, tx *types.Transaction, target common.Address) {
	w.totalOracleUpdates.Add(1)

	// Clear all cooldowns BEFORE evaluation — oracle update means prices changed.
	// Without this, backrunBorrower → evaluateAndQueue may be blocked by stale not-profitable cooldowns.
	w.monitor.clearNotProfitCooldown(chain)

	// Get affected borrowers once (reuse for both preemptive and targeted paths)
	affectedBorrowers := w.monitor.oracleIndex.GetAffectedBorrowers(target)
	preemptiveSet := make(map[common.Address]struct{}) // track already-evaluated borrowers

	// INSTANT-FIRE: On ANY chain, when oracle updates, immediately push pre-built TX
	// for HOT-cached borrowers with SkipSim=true — no evaluate, no simulate, no RPC calls.
	// For Avalanche (no mempool): oracle is detected from confirmed block, so we're 1 block behind.
	// Instant fire still saves ~200-500ms vs evaluate+simulate path.
	// For BSC/Sonic (mempool): oracle from pending TX gives ~450ms head start.
	{
		for _, borrower := range affectedBorrowers {
			entry := w.getHotEntryForChain(chain, borrower)
			if entry == nil || entry.FlashSource == nil {
				continue
			}
			// Require fresh prebuilt calldata (<30s) — still valid since oracle just updated
			if entry.PrebuiltCalldata == nil || time.Since(entry.PrebuiltAt) > 30*time.Second {
				// No prebuilt calldata — fall back to backrunBorrower (evaluate+simulate)
				preemptiveSet[borrower] = struct{}{}
				w.backrunBorrower(chain, borrower)
				continue
			}

			preemptiveSet[borrower] = struct{}{}

			// Build opportunity directly from HOT cache — zero RPC calls
			opp := &LiquidationOpportunity{
				ID:               fmt.Sprintf("%x", time.Now().UnixNano())[:8],
				Borrower:         borrower,
				Protocol:         entry.Protocol,
				Chain:            chain,
				DebtToken:        entry.DebtToken,
				DebtSymbol:       entry.DebtSymbol,
				DebtDecimals:     entry.DebtDecimals,
				CollToken:        entry.CollToken,
				CollSymbol:       entry.CollSymbol,
				CollDecimals:     entry.CollDecimals,
				RepayAmount:      new(big.Int).Set(entry.PrebuiltRepayAmt),
				RepayAmountUSD:   entry.RepayAmountUSD,
				NetProfitUSD:     entry.NetProfitUSD,
				FlashSource:      entry.FlashSource.SourceID,
				FlashPool:        entry.FlashSource.Pool,
				FlashFeeUSD:      entry.FlashFeeUSD,
				GasCostUSD:       entry.GasCostUSD,
				CollAmount:       entry.CollAmount,
				CollAmountUSD:    entry.CollAmountUSD,
				SameToken:        entry.SameToken,
				LiquidationBonus: entry.LiquidationBonus,
				Speculative:      true, // Oracle just updated — HF may have just crossed 1.0
				SkipSim:          true,
				PrebuiltCalldata: entry.PrebuiltCalldata,
				PrebuiltGasLimit: entry.PrebuiltGasLimit,
				DetectedAt:       time.Now(),
				BlockNumber:      w.monitor.getCurrentBlock(chain),
				HealthFactor:     entry.HealthFactor,
			}

			// Push directly to execution channel — bypass evaluate entirely
			opp.QueuedAt = time.Now()
			w.monitor.passToExec.Add(1)
			select {
			case w.monitor.oppChan <- opp:
				logger.Info("[LIQUIDATION-MP] INSTANT-FIRE oracle → skip-sim TX queued",
					logger.String("chain", chain),
					logger.String("borrower", borrower.Hex()[:10]),
					logger.String("protocol", entry.Protocol.String()),
					logger.String("profit", entry.NetProfitUSD.StringFixed(2)),
					logger.String("hf", entry.HealthFactor.StringFixed(4)),
					logger.String("aggregator", target.Hex()[:14]),
				)
			default:
				logger.Warn("[LIQUIDATION-MP] INSTANT-FIRE channel full, dropping",
					logger.String("borrower", borrower.Hex()[:10]))
			}
		}

		if len(preemptiveSet) > 0 {
			logger.Info("[LIQUIDATION-MP] Oracle update — instant-fire positions queued",
				logger.String("chain", chain),
				logger.String("aggregator", target.Hex()[:14]),
				logger.String("tx", tx.Hash().Hex()[:14]),
				logger.Int("instant_fire", len(preemptiveSet)),
			)
		}
	}

	// Targeted rescan: only for borrowers NOT already handled by preemptive path
	remainingBorrowers := make([]common.Address, 0, len(affectedBorrowers))
	for _, b := range affectedBorrowers {
		if _, done := preemptiveSet[b]; !done {
			remainingBorrowers = append(remainingBorrowers, b)
		}
	}
	if len(remainingBorrowers) > 0 {
		logger.Debug("[LIQUIDATION-MP] Oracle update — targeted rescan (non-preemptive)",
			logger.String("chain", chain),
			logger.String("aggregator", target.Hex()[:14]),
			logger.Int("affected", len(remainingBorrowers)),
		)
		w.triggerTargetedRescan(chain, remainingBorrowers)
	} else if affectedBorrowers == nil {
		// Unknown aggregator — no index mapping exists
		w.triggerEmergencyScan(chain)
	}
}

// getHotEntryForChain returns the best HotCacheEntry for a borrower on a specific chain.
// Iterates all protocol variants for the chain since a borrower may exist in multiple protocols.
// Returns the entry with the freshest prebuilt calldata, or nil if none found.
func (w *LiquidationMempoolWatcher) getHotEntryForChain(chain string, borrower common.Address) *HotCacheEntry {
	// Try all protocols for this chain
	var protocols []LendingProtocol
	switch chain {
	case "bsc":
		protocols = []LendingProtocol{ProtocolVenus, ProtocolAaveV3OfficialBSC, ProtocolAaveV3BSC}
	case "avalanche":
		protocols = []LendingProtocol{ProtocolAaveV3, ProtocolBenqi, ProtocolBankerJoe}
	case "sonic":
		protocols = []LendingProtocol{ProtocolAaveV3Sonic, ProtocolSiloV2Sonic}
	default:
		return nil
	}

	var best *HotCacheEntry
	for _, proto := range protocols {
		entry := w.monitor.hotCache.Get(borrower, proto)
		if entry == nil {
			continue
		}
		// Prefer entry with prebuilt calldata; among those, prefer freshest
		if best == nil {
			best = entry
		} else if entry.PrebuiltCalldata != nil && (best.PrebuiltCalldata == nil || entry.PrebuiltAt.After(best.PrebuiltAt)) {
			best = entry
		}
	}
	return best
}

// chainlinkOCRMedian extracts the median observation from a Chainlink OCR transmit() call.
// transmit(bytes report, bytes32[] rs, bytes32[] ss, bytes32 rawVs)
// Report structure (OCR2): [32B configDigest][8B epoch][1B round][1B nObservations]
// then nObservations × 24-byte int192 observations (big-endian, signed).
// The median is observation[nObs/2].
func (w *LiquidationMempoolWatcher) chainlinkOCRMedian(data []byte) *big.Int {
	// Minimum: 4 (selector) + 128 (4 ABI params offset/length) + 42 (report header + 1 obs)
	if len(data) < 170 {
		return nil
	}

	// ABI decode: first param is bytes (dynamic). Offset at data[4..36], length at offset, data follows.
	if len(data) < 36 {
		return nil
	}
	offsetRaw := new(big.Int).SetBytes(data[4:36])
	if !offsetRaw.IsUint64() {
		return nil
	}
	offset := offsetRaw.Uint64() + 4 // relative to after selector

	if uint64(len(data)) < offset+32 {
		return nil
	}
	reportLen := new(big.Int).SetBytes(data[offset : offset+32])
	if !reportLen.IsUint64() || reportLen.Uint64() > 10000 {
		return nil
	}

	reportStart := offset + 32
	rLen := reportLen.Uint64()
	if uint64(len(data)) < reportStart+rLen {
		return nil
	}

	report := data[reportStart : reportStart+rLen]

	// OCR2 report: [32B configDigest][8B epoch][1B round][1B nObservations][nObs × 24B int192]
	// Minimum report size: 32 + 8 + 1 + 1 + 24 = 66 bytes
	if len(report) < 66 {
		return nil
	}

	nObs := int(report[41]) // byte 41 = nObservations
	if nObs <= 0 || nObs > 31 {
		return nil
	}

	obsStart := 42 // observations start at byte 42
	obsSize := 24  // each observation is int192 = 24 bytes

	if len(report) < obsStart+nObs*obsSize {
		return nil
	}

	// Median is the middle observation (already sorted by OCR protocol)
	medianIdx := nObs / 2
	medStart := obsStart + medianIdx*obsSize
	medBytes := report[medStart : medStart+obsSize]

	// int192: signed big-endian. Check sign bit.
	median := new(big.Int).SetBytes(medBytes)
	// Check if negative (sign bit of 192-bit number)
	if medBytes[0]&0x80 != 0 {
		// Two's complement for 192-bit
		mask := new(big.Int).Lsh(big.NewInt(1), 192)
		median.Sub(median, mask)
	}

	return median
}

// handleCompetitorLiquidation processes a competitor's liquidation TX.
// After their liquidation, the borrower may still have remaining debt (close factor = 50%).
// We backrun by immediately evaluating the same borrower.
func (w *LiquidationMempoolWatcher) handleCompetitorLiquidation(
	chain string, tx *types.Transaction, target common.Address, data []byte, isAave bool,
) {
	w.totalBackruns.Add(1)

	var borrower common.Address
	if isAave {
		// liquidationCall(address collateralAsset, address debtAsset, address user, uint256 debtToCover, bool receiveAToken)
		// user is the 3rd param (offset 4+32+32 = 68..100)
		if len(data) < 100 {
			return
		}
		borrower = common.BytesToAddress(data[68:100])
	} else {
		// liquidateBorrow(address borrower, uint256 repayAmount, address cTokenCollateral)
		// borrower is the 1st param (offset 4..36)
		if len(data) < 36 {
			return
		}
		borrower = common.BytesToAddress(data[4:36])
	}

	logger.Info("[LIQUIDATION-MP] Competitor liquidation in mempool — backrun opportunity",
		logger.String("chain", chain),
		logger.String("borrower", borrower.Hex()[:14]),
		logger.String("competitor_tx", tx.Hash().Hex()[:14]),
		logger.Bool("is_aave", isAave),
	)

	// Immediately evaluate this borrower for remaining debt
	w.backrunBorrower(chain, borrower)
}

// handleLargeSwap checks if a large swap involves lending pool tokens.
// Large swaps can move prices enough to trigger liquidations.
// NOTE: Currently only decodes V2-style path (address[]). V3 exactInput uses packed
// (address+fee+address) encoding; multicall wraps inner calls. These are detected
// by value heuristic only — path token matching is V2-only for now.
func (w *LiquidationMempoolWatcher) handleLargeSwap(chain string, tx *types.Transaction, data []byte) {
	// Estimate swap value from tx.Value (for ETH swaps) or gas price heuristic
	// For token swaps, check if the path contains lending pool tokens
	if len(data) < 132 {
		return // Need at least selector + amountIn + amountOutMin + path_offset + deadline + path
	}

	// Decode amountIn from first param
	amountIn := new(big.Int).SetBytes(data[4:36])

	// Quick heuristic: if the value of the swap is very small, skip
	// For ETH swaps, check tx.Value
	var valueWei *big.Int
	if tx.Value() != nil && tx.Value().Sign() > 0 {
		valueWei = tx.Value()
	} else {
		// NOTE: For 6-decimal tokens (USDC/USDT), amountIn is NOT in wei scale,
		// so the minWei threshold will always pass. This is acceptable since
		// the triggerEmergencyScan is a safe operation (just a rescan).
		valueWei = amountIn
	}

	// Rough USD estimate: if < 18 decimals worth of ~$10K, skip
	// 10K USD ≈ 16.6 BNB ≈ 16.6e18 wei or 400 AVAX ≈ 400e18 wei or 15000 S ≈ 15000e18 wei
	minWei := new(big.Int)
	switch chain {
	case "bsc":
		minWei.SetString("15000000000000000000", 10) // ~15 BNB ≈ $9K
	case "sonic":
		minWei.SetString("15000000000000000000000", 10) // ~15000 S ≈ $9K (S ≈ $0.60)
	default:
		minWei.SetString("350000000000000000000", 10) // ~350 AVAX ≈ $8.75K
	}

	// For token-to-token swaps (no ETH value), skip value heuristic and check
	// path tokens directly — 6-decimal token amountIn (USDC/USDT) is too small
	// to pass the minWei threshold even for large USD amounts.
	skipValueCheck := tx.Value() == nil || tx.Value().Sign() == 0

	if !skipValueCheck && valueWei.Cmp(minWei) < 0 {
		return // Too small by ETH value
	}

	// Try to extract path tokens and check if any are lending tokens
	// swapExactTokensForTokens: path is at dynamic offset
	// Path structure: length at offset, then addresses
	pathOffset := 128 // typical offset for path in swapExactTokensForTokens
	if len(data) < pathOffset+64 {
		return
	}

	// Read path offset from calldata
	offsetVal := new(big.Int).SetBytes(data[4+64 : 4+96]).Int64()
	if offsetVal < 0 || int(offsetVal)+36 > len(data) {
		return
	}
	pathStart := int(offsetVal) + 4 // relative to selector
	if pathStart+32 > len(data) {
		return
	}

	pathLen := new(big.Int).SetBytes(data[pathStart : pathStart+32]).Int64()
	if pathLen <= 0 || pathLen > 10 {
		return
	}

	hasLendingToken := false
	w.lendingTokensMu.RLock()
	for i := int64(0); i < pathLen; i++ {
		addrStart := pathStart + 32 + int(i)*32
		if addrStart+32 > len(data) {
			break
		}
		tokenAddr := common.BytesToAddress(data[addrStart : addrStart+32])
		if w.lendingTokens[tokenAddr] {
			hasLendingToken = true
			break
		}
	}
	w.lendingTokensMu.RUnlock()

	if !hasLendingToken {
		return
	}

	w.totalLargeSwaps.Add(1)

	logger.Debug("[LIQUIDATION-MP] Large swap on lending token",
		logger.String("chain", chain),
		logger.String("tx", tx.Hash().Hex()[:14]),
	)

	w.triggerEmergencyScan(chain)
}

// Actions

// collectOracleAddresses gathers oracle contract addresses for a chain.
// These are the Aave V3 oracle and Compound-fork oracles that emit price update events.
func (w *LiquidationMempoolWatcher) collectOracleAddresses(chain string) []common.Address {
	var addrs []common.Address
	seen := make(map[common.Address]bool)

	addOracle := func(addr common.Address) {
		if addr != (common.Address{}) && !seen[addr] {
			seen[addr] = true
			addrs = append(addrs, addr)
		}
	}

	if chain == "bsc" {
		if w.monitor.venusMonitor != nil {
			addOracle(w.monitor.venusMonitor.OracleAddress())
		}
		if w.monitor.bscAaveOfficialMonitor != nil {
			addOracle(w.monitor.bscAaveOfficialMonitor.OracleAddress())
		}
		if w.monitor.bscAaveMonitor != nil {
			addOracle(w.monitor.bscAaveMonitor.OracleAddress())
		}
	} else if chain == "avalanche" {
		if w.monitor.aaveMonitor != nil {
			addOracle(w.monitor.aaveMonitor.OracleAddress())
		}
		if w.monitor.benqiMonitor != nil {
			addOracle(w.monitor.benqiMonitor.OracleAddress())
		}
		if w.monitor.bankerJoeMonitor != nil {
			addOracle(w.monitor.bankerJoeMonitor.OracleAddress())
		}
	} else if chain == "sonic" {
		if w.monitor.sonicAaveMonitor != nil {
			addOracle(w.monitor.sonicAaveMonitor.OracleAddress())
		}
	}

	return addrs
}

// subscribeOracleEvents subscribes to on-chain oracle price update events via WebSocket.
// This catches AnswerUpdated events from Chainlink aggregators and triggers emergency rescan.
// Much faster than polling each block's transactions — events arrive as soon as the block is produced.
func (w *LiquidationMempoolWatcher) subscribeOracleEvents(chain string, client *evm.EVMClient) {
	retryDelay := 3 * time.Second
	maxRetry := 60 * time.Second

	for {
		select {
		case <-w.ctx.Done():
			return
		default:
		}

		err := w.doSubscribeOracleEvents(chain, client)
		if err != nil {
			logger.Warn("[LIQUIDATION-MP] Oracle event subscription error, reconnecting",
				logger.String("chain", chain),
				logger.String("retry", retryDelay.String()),
				logger.Err(err))
		}

		select {
		case <-time.After(retryDelay):
		case <-w.ctx.Done():
			return
		}
		retryDelay = retryDelay * 2
		if retryDelay > maxRetry {
			retryDelay = maxRetry
		}
	}
}

func (w *LiquidationMempoolWatcher) doSubscribeOracleEvents(chain string, client *evm.EVMClient) error {
	oracleAddrs := w.collectOracleAddresses(chain)
	if len(oracleAddrs) == 0 {
		return fmt.Errorf("no oracle addresses for %s", chain)
	}

	// Subscribe to ALL AnswerUpdated events on the chain (no address filter).
	// Chainlink AnswerUpdated is emitted by underlying aggregator contracts,
	// NOT by Aave/Venus oracle proxies that collectOracleAddresses() returns.
	// Topic filter alone is sufficient — AnswerUpdated is specific to Chainlink.
	query := ethereum.FilterQuery{
		Topics: [][]common.Hash{{liqTopicAnswerUpdated}},
	}

	logsCh := make(chan types.Log, 100)

	pool := client.GetPool()
	if pool == nil {
		return fmt.Errorf("no RPC pool for %s", chain)
	}
	wsClient, err := pool.GetWebSocketClient()
	if err != nil {
		return fmt.Errorf("get ws client: %w", err)
	}

	sub, err := wsClient.SubscribeFilterLogs(w.ctx, query, logsCh)
	if err != nil {
		return fmt.Errorf("subscribe oracle events: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("[LIQUIDATION-MP] Oracle event subscription active",
		logger.String("chain", chain),
		logger.Int("oracle_addrs", len(oracleAddrs)),
		logger.String("topic", "AnswerUpdated"),
	)

	for {
		select {
		case <-w.ctx.Done():
			return nil

		case err := <-sub.Err():
			return fmt.Errorf("oracle sub error: %w", err)

		case logEntry := <-logsCh:
			w.totalOracleUpdates.Add(1)

			// OPT-5: Targeted rescan for affected borrowers only (fast, low RPC).
			// Emergency full-scan fires as safety net only when no targeted mapping exists.
			affectedBorrowers := w.monitor.oracleIndex.GetAffectedBorrowers(logEntry.Address)
			if len(affectedBorrowers) > 0 {
				w.triggerTargetedRescan(chain, affectedBorrowers)
			} else {
				// Unknown aggregator — fall back to emergency scan (rate-limited 5s/10s)
				w.triggerEmergencyScan(chain)
			}

		case <-time.After(liqOracleSubTimeout(chain)):
			// No oracle events — likely stale subscription. Sonic oracles fire rarely (1800s timeout).
			return fmt.Errorf("no oracle events for %v on %s", liqOracleSubTimeout(chain), chain)
		}
	}
}

// triggerEmergencyScan rescans ALL borrowers on a chain (including COLD).
// When an oracle price changes, even COLD borrowers (HF > 1.20) can suddenly become
// liquidatable if the price drops enough. Rate-limited to at most once per 2 seconds per chain.
func (w *LiquidationMempoolWatcher) triggerEmergencyScan(chain string) {
	w.lastEmergencyScanMu.Lock()
	lastScan, ok := w.lastEmergencyScan[chain]
	// Rate limit: emergency scan is a SAFETY NET. Targeted rescan (OPT-5) already handles
	// known oracle→borrower mapping at 50ms cadence. Emergency only catches unknown aggregators
	// and large swaps, so it can afford a longer interval to avoid RPC spam.
	rateLimit := 5 * time.Second
	if chain == "avalanche" {
		rateLimit = 10 * time.Second
	} else if chain == "sonic" {
		rateLimit = 2 * time.Second
	}
	if ok && time.Since(lastScan) < rateLimit {
		w.lastEmergencyScanMu.Unlock()
		return // Rate limited
	}
	w.lastEmergencyScan[chain] = time.Now()
	w.lastEmergencyScanMu.Unlock()

	w.totalRescans.Add(1)

	var borrowers *BorrowerMap
	switch chain {
	case "bsc":
		borrowers = w.monitor.bscBorrowers
	case "sonic":
		borrowers = w.monitor.sonicBorrowers
	default:
		borrowers = w.monitor.avaxBorrowers
	}

	// NOTE: Do NOT clear notProfitCooldown here. Emergency rescans fire every 2-3s on oracle
	// events. Clearing cooldowns that often would cause dust positions ($0.001) to spam
	// evaluations. Cooldown expires naturally after 5 min — acceptable delay for non-dust
	// positions that may flip profitable on price change.

	// Scan ALL borrowers — COLD included. Oracle update can shift anyone's HF below 1.0.
	allAddrs := borrowers.GetAll()
	if len(allAddrs) == 0 {
		return
	}

	logger.Debug("[LIQUIDATION-MP] Emergency rescan triggered",
		logger.String("chain", chain),
		logger.Int("borrowers", len(allAddrs)),
	)

	currentBlock := w.monitor.getCurrentBlock(chain)
	if currentBlock == 0 {
		return
	}

	// Scan in a separate goroutine to not block mempool processing.
	// scanAtBlock handles ALL protocol monitors for the chain internally.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("[LIQUIDATION-MP] Panic in emergency scanAtBlock",
					logger.String("chain", chain),
					logger.String("panic", fmt.Sprintf("%v", r)))
			}
		}()
		w.monitor.scanAtBlock(chain, borrowers, currentBlock)
	}()
}

// triggerTargetedRescan rescans ONLY the specific borrowers affected by an oracle update.
// OPT-5: ~10-50 borrowers instead of 1000+.
// Uses SEPARATE rate limit from triggerEmergencyScan — both can fire independently.
// Targeted rate limit is shorter (50ms BSC, 200ms Avalanche) since work is smaller.
func (w *LiquidationMempoolWatcher) triggerTargetedRescan(chain string, affectedBorrowers []common.Address) {
	w.lastTargetedScanMu.Lock()
	lastScan, ok := w.lastTargetedScan[chain]
	// Sonic 50ms (fast ~0.5s blocks like BSC), Avalanche 200ms
	rateLimit := 50 * time.Millisecond
	if chain == "avalanche" {
		rateLimit = 200 * time.Millisecond
	}
	if ok && time.Since(lastScan) < rateLimit {
		w.lastTargetedScanMu.Unlock()
		return
	}
	w.lastTargetedScan[chain] = time.Now()
	w.lastTargetedScanMu.Unlock()

	var borrowers *BorrowerMap
	switch chain {
	case "bsc":
		borrowers = w.monitor.bscBorrowers
	case "sonic":
		borrowers = w.monitor.sonicBorrowers
	default:
		borrowers = w.monitor.avaxBorrowers
	}

	currentBlock := w.monitor.getCurrentBlock(chain)
	if currentBlock == 0 {
		return
	}

	// Filter to only borrowers that exist in our tracking map
	var toScan []*BorrowerPosition
	for _, addr := range affectedBorrowers {
		pos := borrowers.Get(addr)
		if pos != nil {
			toScan = append(toScan, pos)
		}
	}

	if len(toScan) == 0 {
		return
	}

	// Clear not-profitable cooldowns for affected borrowers — price just changed.
	w.monitor.clearNotProfitCooldown(chain)

	// Evaluate each affected borrower directly (skip scanAtBlock tier logic).
	// Semaphore limits concurrency to prevent goroutine explosion.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("[LIQUIDATION-MP] Panic in targeted rescan",
					logger.String("chain", chain),
					logger.String("panic", fmt.Sprintf("%v", r)))
			}
		}()

		sem := make(chan struct{}, 10)
		for _, pos := range toScan {
			p := pos
			sem <- struct{}{}
			go func() {
				defer func() { <-sem }()
				defer func() {
					if r := recover(); r != nil {
						logger.Error("[LIQUIDATION-MP] Panic in targeted eval",
							logger.String("borrower", p.Address.Hex()[:14]),
							logger.String("panic", fmt.Sprintf("%v", r)))
					}
				}()
				w.monitor.evaluateAndQueue(p, currentBlock)
			}()
		}
		// Wait for all evaluations to finish
		for i := 0; i < cap(sem); i++ {
			sem <- struct{}{}
		}
	}()
}

// backrunBorrower immediately evaluates a specific borrower for liquidation.
func (w *LiquidationMempoolWatcher) backrunBorrower(chain string, borrower common.Address) {
	var borrowers *BorrowerMap
	switch chain {
	case "bsc":
		borrowers = w.monitor.bscBorrowers
	case "sonic":
		borrowers = w.monitor.sonicBorrowers
	default:
		borrowers = w.monitor.avaxBorrowers
	}

	pos := borrowers.Get(borrower)
	if pos == nil {
		// Unknown borrower — add and scan immediately
		pos = &BorrowerPosition{
			Address:      borrower,
			Chain:        chain,
			Tier:         BorrowerTierHot,
			HealthFactor: decimal.NewFromInt(999), // Unknown — awaiting first scan
		}

		// Determine protocol based on chain
		if chain == "sonic" {
			pos.Protocol = ProtocolAaveV3Sonic
		} else if chain == "avalanche" {
			pos.Protocol = ProtocolAaveV3
		} else {
			pos.Protocol = ProtocolVenus // Default BSC, will try others below
		}

		borrowers.Set(borrower, pos)
	}

	currentBlock := w.monitor.getCurrentBlock(chain)
	if currentBlock == 0 {
		return
	}

	// Evaluate immediately. For BSC unknown borrowers, try all protocols.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("[LIQUIDATION-MP] Panic in backrun evaluateAndQueue",
					logger.String("borrower", pos.Address.Hex()[:14]),
					logger.String("panic", fmt.Sprintf("%v", r)))
			}
		}()
		w.monitor.evaluateAndQueue(pos, currentBlock)
		// If BSC, try alternate protocol too — borrower may exist in both Venus and Aave
		if chain == "bsc" {
			posCopy := *pos
			if pos.Protocol == ProtocolVenus {
				posCopy.Protocol = ProtocolAaveV3OfficialBSC
			} else if pos.Protocol == ProtocolAaveV3OfficialBSC {
				posCopy.Protocol = ProtocolVenus
			}
			if posCopy.Protocol != pos.Protocol {
				w.monitor.evaluateAndQueue(&posCopy, currentBlock)
			}
		}
	}()
}

// populateLendingTokens builds the set of tokens used in lending markets.
func (w *LiquidationMempoolWatcher) populateLendingTokens() {
	w.lendingTokensMu.Lock()
	defer w.lendingTokensMu.Unlock()

	// Venus markets
	if w.monitor.venusMonitor != nil {
		for _, market := range w.monitor.venusMonitor.GetMarkets() {
			w.lendingTokens[market.Underlying] = true
		}
	}

	// BSC Aave-fork reserves
	if w.monitor.bscAaveMonitor != nil {
		for _, reserve := range w.monitor.bscAaveMonitor.GetReserves() {
			w.lendingTokens[reserve.Asset] = true
		}
	}

	// BSC Aave V3 Official reserves
	if w.monitor.bscAaveOfficialMonitor != nil {
		for _, reserve := range w.monitor.bscAaveOfficialMonitor.GetReserves() {
			w.lendingTokens[reserve.Asset] = true
		}
	}

	// Aave V3 reserves (Avalanche)
	if w.monitor.aaveMonitor != nil {
		for _, reserve := range w.monitor.aaveMonitor.GetReserves() {
			w.lendingTokens[reserve.Asset] = true
		}
	}

	// Benqi markets
	if w.monitor.benqiMonitor != nil {
		for _, market := range w.monitor.benqiMonitor.GetMarkets() {
			w.lendingTokens[market.Underlying] = true
		}
	}

	// Sonic Aave V3 reserves
	if w.monitor.sonicAaveMonitor != nil {
		for _, reserve := range w.monitor.sonicAaveMonitor.GetReserves() {
			w.lendingTokens[reserve.Asset] = true
		}
	}

	// Also add wrapped native tokens for each chain
	w.lendingTokens[liqWBNB] = true
	w.lendingTokens[liqWAVAX] = true
	w.lendingTokens[liqWS] = true // Wrapped Sonic

	logger.Info("[LIQUIDATION-MP] Lending tokens populated",
		logger.Int("count", len(w.lendingTokens)))
}

// statsLoop logs mempool watcher statistics periodically.
func (w *LiquidationMempoolWatcher) statsLoop() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			logger.Info("[LIQUIDATION-MP-STATS]",
				logger.Uint64("pending_seen", w.totalPending.Load()),
				logger.Uint64("oracle_updates", w.totalOracleUpdates.Load()),
				logger.Uint64("backruns", w.totalBackruns.Load()),
				logger.Uint64("large_swaps", w.totalLargeSwaps.Load()),
				logger.Uint64("rescans", w.totalRescans.Load()),
			)
		}
	}
}

// PRIVATE TX SENDING — 48.club (BSC) + MEV Zone (Avalanche)
//
// Dual-submit pattern: send via private relay (async) AND direct (primary).
// Private relay protects from frontrunning; direct ensures inclusion.

// sendLiquidationTx sends a liquidation TX using dual-submit strategy.
// Returns the TX hash from the primary (direct) submission.
func (lm *LiquidationMonitor) sendLiquidationTx(
	ctx context.Context,
	chain string,
	signedTx *types.Transaction,
) error {
	client, ok := lm.getChainClient(chain)
	if !ok {
		return fmt.Errorf("no EVM client for %s", chain)
	}

	if err := txgate.Check(); err != nil {
		return err
	}

	// Async private relay submission (fire-and-forget)
	// Sonic: NO private relay — direct submission only (no 48.club, no MEV Zone)
	switch chain {
	case "bsc":
		go lm.sendVia48Club(context.Background(), signedTx)
	case "avalanche":
		go lm.sendViaMevZone(context.Background(), signedTx)
	case "sonic":
		// Direct submit only — Sonic has no private relay infrastructure
	}

	// Primary: direct submission
	return client.SendTransactionDirect(ctx, signedTx)
}

// sendVia48Club sends a signed TX through BSC's 48.club private relay as a bundle.
// eth_sendBundle instead of eth_sendRawTransaction — gives block priority + frontrun protection.
func (lm *LiquidationMonitor) sendVia48Club(ctx context.Context, signedTx *types.Transaction) {
	privateURL, err := GetPrivateRPCEndpoint("bsc")
	if err != nil || privateURL == "" {
		return
	}

	txData, err := signedTx.MarshalBinary()
	if err != nil {
		logger.Warn("[LIQUIDATION-48CLUB] Marshal TX failed", logger.Err(err))
		return
	}

	rawTxHex := fmt.Sprintf("0x%x", txData)

	// Bundle submission — target current block + 1
	currentBlock := lm.getCurrentBlock("bsc")
	targetBlock := currentBlock + 1

	bundleParams := struct {
		Txs            []string `json:"txs"`
		MaxBlockNumber string   `json:"maxBlockNumber"`
	}{
		Txs:            []string{rawTxHex},
		MaxBlockNumber: fmt.Sprintf("0x%x", targetBlock),
	}

	rpcReq := struct {
		JSONRPC string      `json:"jsonrpc"`
		ID      int         `json:"id"`
		Method  string      `json:"method"`
		Params  interface{} `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "eth_sendBundle",
		Params:  []interface{}{bundleParams},
	}

	reqBody, err := json.Marshal(rpcReq)
	if err != nil {
		logger.Warn("[LIQUIDATION-48CLUB] Marshal request failed", logger.Err(err))
		return
	}

	httpCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(httpCtx, "POST", privateURL, bytes.NewReader(reqBody))
	if err != nil {
		logger.Warn("[LIQUIDATION-48CLUB] Create request failed", logger.Err(err))
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := liqPrivateHTTPClient.Do(req)
	if err != nil {
		logger.Warn("[LIQUIDATION-48CLUB] Send failed", logger.Err(err))
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode != http.StatusOK {
		logger.Warn("[LIQUIDATION-48CLUB] Non-200 response",
			logger.Int("status", resp.StatusCode),
			logger.String("body", string(body)))
		return
	}

	var rpcResp struct {
		Result string `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return
	}
	if rpcResp.Error != nil {
		logger.Warn("[LIQUIDATION-48CLUB] Rejected",
			logger.Int("code", rpcResp.Error.Code),
			logger.String("msg", rpcResp.Error.Message))
		return
	}

	logger.Info("[LIQUIDATION-48CLUB] Bundle accepted",
		logger.String("tx_hash", signedTx.Hash().Hex()[:14]),
		logger.Uint64("target_block", targetBlock))
}

// sendViaMevZone sends a signed TX through Avalanche's MEV Zone builder as a bundle.
func (lm *LiquidationMonitor) sendViaMevZone(ctx context.Context, signedTx *types.Transaction) {
	mevZoneURL, err := GetPrivateRPCEndpoint("avalanche")
	if err != nil || mevZoneURL == "" {
		return
	}

	txData, err := signedTx.MarshalBinary()
	if err != nil {
		logger.Warn("[LIQUIDATION-MEVZONE] Marshal TX failed", logger.Err(err))
		return
	}

	rawTxHex := fmt.Sprintf("0x%x", txData)

	// Get target block (current + 1)
	currentBlock := lm.getCurrentBlock("avalanche")
	targetBlock := currentBlock + 1

	bundleParams := struct {
		Txs            []string `json:"txs"`
		MaxBlockNumber string   `json:"maxBlockNumber"`
	}{
		Txs:            []string{rawTxHex},
		MaxBlockNumber: fmt.Sprintf("0x%x", targetBlock),
	}

	rpcReq := struct {
		JSONRPC string      `json:"jsonrpc"`
		ID      int         `json:"id"`
		Method  string      `json:"method"`
		Params  interface{} `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "eth_sendBundle",
		Params:  []interface{}{bundleParams},
	}

	reqBody, err := json.Marshal(rpcReq)
	if err != nil {
		logger.Warn("[LIQUIDATION-MEVZONE] Marshal request failed", logger.Err(err))
		return
	}

	httpCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(httpCtx, "POST", mevZoneURL, bytes.NewReader(reqBody))
	if err != nil {
		logger.Warn("[LIQUIDATION-MEVZONE] Create request failed", logger.Err(err))
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := liqPrivateHTTPClient.Do(req)
	if err != nil {
		logger.Warn("[LIQUIDATION-MEVZONE] Send failed", logger.Err(err))
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode != http.StatusOK {
		logger.Warn("[LIQUIDATION-MEVZONE] Non-200 response",
			logger.Int("status", resp.StatusCode),
			logger.String("body", string(body)))
		return
	}

	logger.Info("[LIQUIDATION-MEVZONE] Bundle accepted",
		logger.String("tx_hash", signedTx.Hash().Hex()[:14]),
		logger.Uint64("target_block", targetBlock))
}

// liqOracleSubTimeout returns the oracle subscription idle timeout per chain.
// Sonic oracles fire rarely (only when price changes) — 30 min timeout.
// BSC/Avalanche: 5 min.
func liqOracleSubTimeout(chain string) time.Duration {
	if chain == "sonic" {
		return 1800 * time.Second
	}
	return 300 * time.Second
}

// SONIC ENHANCED TRIGGERS

// Aave V3 Pool event topics (used by Trigger 1)
// NOTE: liqTopicAaveBorrow and liqTopicAaveRepay are defined in liquidation_contracts.go.
var (
	// Withdraw(address indexed reserve, address indexed user, address indexed to, uint256 amount)
	liqTopicAaveWithdraw = crypto.Keccak256Hash([]byte("Withdraw(address,address,address,uint256)"))
	// Supply(address indexed reserve, address user, address indexed onBehalfOf, uint256 amount, uint16 indexed referralCode)
	liqTopicAaveSupply = crypto.Keccak256Hash([]byte("Supply(address,address,address,uint256,uint16)"))

	// V2 Swap(address,uint256,uint256,uint256,uint256,address) — for DEX price monitoring
	liqTopicSwapV2 = crypto.Keccak256Hash([]byte("Swap(address,uint256,uint256,uint256,uint256,address)"))
	// V3 Swap(address,address,int256,int256,uint160,uint128,int24)
	liqTopicSwapV3 = crypto.Keccak256Hash([]byte("Swap(address,address,int256,int256,uint160,uint128,int24)"))
)

// Aave V3 Pool addresses per chain for event subscription.
// BSC has 2 pools (Official active + Fork dormant), Avalanche 1, Sonic 1.
var liqAavePoolAddresses = map[string][]common.Address{
	"bsc": {
		common.HexToAddress("0x6807dc923806fE8Fd134338EABCA509979a7e0cB"), // Aave V3 Official (active)
		common.HexToAddress("0xcB0620b181140e57D1C0D8b724cde623cA963c8C"), // Aave V3 Fork (dormant)
	},
	"avalanche": {
		common.HexToAddress("0x794a61358D6845594F94dc1DB02A252b5b4814aD"), // Aave V3
	},
	"sonic": {
		common.HexToAddress("0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3"), // Aave V3
	},
}

// Trigger 1: Aave Pool Events (Borrow/Withdraw/Supply/Repay)
//
// HF changes not only from oracle prices, but also when users:
//   - Borrow more → HF drops
//   - Withdraw collateral → HF drops
//   - Supply collateral → HF rises
//   - Repay debt → HF rises
//
// On any event → immediately check getUserAccountData() for the affected user.
// This is the FASTEST trigger — no block/oracle wait, instant reaction.

func (w *LiquidationMempoolWatcher) subscribeAavePoolEvents(chain string, client *evm.EVMClient) {
	retryDelay := 3 * time.Second
	maxRetry := 60 * time.Second

	for {
		select {
		case <-w.ctx.Done():
			return
		default:
		}

		err := w.doSubscribeAavePoolEvents(chain, client)
		if err != nil {
			logger.Warn("[LIQUIDATION-AAVE-EVT] Aave pool event subscription error, reconnecting",
				logger.String("chain", chain),
				logger.String("retry", retryDelay.String()),
				logger.Err(err))
		}

		select {
		case <-time.After(retryDelay):
		case <-w.ctx.Done():
			return
		}
		retryDelay = retryDelay * 2
		if retryDelay > maxRetry {
			retryDelay = maxRetry
		}
	}
}

func (w *LiquidationMempoolWatcher) doSubscribeAavePoolEvents(chain string, client *evm.EVMClient) error {
	pools := liqAavePoolAddresses[chain]
	if len(pools) == 0 {
		return fmt.Errorf("no Aave pool addresses for %s", chain)
	}

	// Subscribe to Borrow, Withdraw, Supply, Repay on ALL Aave V3 Pools for this chain.
	// Address-filtered to pool contracts — very low noise.
	query := ethereum.FilterQuery{
		Addresses: pools,
		Topics: [][]common.Hash{{
			liqTopicAaveBorrow,
			liqTopicAaveWithdraw,
			liqTopicAaveSupply,
			liqTopicAaveRepay,
		}},
	}

	logsCh := make(chan types.Log, 100)

	pool := client.GetPool()
	if pool == nil {
		return fmt.Errorf("no RPC pool for %s", chain)
	}
	wsClient, err := pool.GetWebSocketClient()
	if err != nil {
		return fmt.Errorf("get ws client: %w", err)
	}

	sub, err := wsClient.SubscribeFilterLogs(w.ctx, query, logsCh)
	if err != nil {
		return fmt.Errorf("subscribe aave pool events: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("[LIQUIDATION-AAVE-EVT] Aave pool event subscription active",
		logger.String("chain", chain),
		logger.Int("pools", len(pools)),
		logger.String("events", "Borrow,Withdraw,Supply,Repay"),
	)

	// BSC Aave has frequent events → shorter timeout. Sonic/Avalanche less active → 30min.
	timeout := 1800 * time.Second
	if chain == "bsc" {
		timeout = 600 * time.Second
	}

	for {
		select {
		case <-w.ctx.Done():
			return nil

		case err := <-sub.Err():
			return fmt.Errorf("aave pool event sub error: %w", err)

		case logEntry := <-logsCh:
			w.handleAavePoolEvent(chain, logEntry)

		case <-time.After(timeout):
			return fmt.Errorf("no aave pool events for %v on %s", timeout, chain)
		}
	}
}

// handleAavePoolEvent extracts the affected user from Aave Borrow/Withdraw/Supply/Repay events
// and triggers immediate rescan for that specific borrower.
func (w *LiquidationMempoolWatcher) handleAavePoolEvent(chain string, logEntry types.Log) {
	if len(logEntry.Topics) < 2 {
		return
	}

	// Extract affected user address from indexed topics.
	// Event layouts (user extraction):
	//   Borrow:   topics[2] = onBehalfOf (the actual borrower)
	//   Withdraw: topics[2] = user
	//   Supply:   topics[2] = onBehalfOf
	//   Repay:    topics[2] = user
	// All 4 events have the relevant user address in topics[2].
	var userAddr common.Address
	if len(logEntry.Topics) >= 3 {
		userAddr = common.BytesToAddress(logEntry.Topics[2].Bytes())
	} else {
		userAddr = common.BytesToAddress(logEntry.Topics[1].Bytes())
	}
	if userAddr == (common.Address{}) {
		return
	}

	eventName := "unknown"
	switch logEntry.Topics[0] {
	case liqTopicAaveBorrow:
		eventName = "Borrow"
	case liqTopicAaveWithdraw:
		eventName = "Withdraw"
	case liqTopicAaveSupply:
		eventName = "Supply"
	case liqTopicAaveRepay:
		eventName = "Repay"
	}

	logger.Debug("[LIQUIDATION-AAVE-EVT] Pool event detected",
		logger.String("chain", chain),
		logger.String("event", eventName),
		logger.String("user", userAddr.Hex()[:14]),
		logger.Uint64("block", logEntry.BlockNumber),
	)

	// Trigger targeted rescan for this specific borrower.
	// This is instant — no need to wait for oracle or next block.
	w.triggerTargetedRescan(chain, []common.Address{userAddr})
}

// Trigger 2: DEX Price Monitor (Swap events)
//
// DEX prices move BEFORE Chainlink oracle updates. Large swaps in wS/USDC,
// WETH/USDC, stS/wS pools signal price movement that will eventually hit the
// oracle. Subscribe to V2/V3 Swap events and check if any lending-relevant
// token was involved. If price moved > threshold → emergency rescan.

func (w *LiquidationMempoolWatcher) subscribeDEXPriceEvents(chain string, client *evm.EVMClient) {
	retryDelay := 3 * time.Second
	maxRetry := 60 * time.Second

	for {
		select {
		case <-w.ctx.Done():
			return
		default:
		}

		err := w.doSubscribeDEXPriceEvents(chain, client)
		if err != nil {
			logger.Warn("[LIQUIDATION-DEX] DEX price event subscription error, reconnecting",
				logger.String("chain", chain),
				logger.String("retry", retryDelay.String()),
				logger.Err(err))
		}

		select {
		case <-time.After(retryDelay):
		case <-w.ctx.Done():
			return
		}
		retryDelay = retryDelay * 2
		if retryDelay > maxRetry {
			retryDelay = maxRetry
		}
	}
}

func (w *LiquidationMempoolWatcher) doSubscribeDEXPriceEvents(chain string, client *evm.EVMClient) error {
	// Subscribe to V2 and V3 Swap events chain-wide (no address filter).
	// The Swap topic is specific enough that false positives are manageable.
	query := ethereum.FilterQuery{
		Topics: [][]common.Hash{{
			liqTopicSwapV2,
			liqTopicSwapV3,
		}},
	}

	logsCh := make(chan types.Log, 200)

	pool := client.GetPool()
	if pool == nil {
		return fmt.Errorf("no RPC pool for %s", chain)
	}
	wsClient, err := pool.GetWebSocketClient()
	if err != nil {
		return fmt.Errorf("get ws client: %w", err)
	}

	sub, err := wsClient.SubscribeFilterLogs(w.ctx, query, logsCh)
	if err != nil {
		return fmt.Errorf("subscribe dex swap events: %w", err)
	}
	defer sub.Unsubscribe()

	logger.Info("[LIQUIDATION-DEX] DEX swap event subscription active",
		logger.String("chain", chain),
		logger.String("events", "Swap(V2+V3)"),
	)

	// Track swap count per block to detect significant price movement.
	// If multiple swaps happen in the same block involving lending tokens,
	// it likely indicates significant volume → trigger rescan.
	var lastRescanBlock uint64
	swapCountInBlock := 0
	var currentBlockNum uint64

	// Rate limit: at most 1 DEX-triggered rescan per 2 seconds
	var lastDEXRescan time.Time

	for {
		select {
		case <-w.ctx.Done():
			return nil

		case err := <-sub.Err():
			return fmt.Errorf("dex swap event sub error: %w", err)

		case logEntry := <-logsCh:
			// Reset counter on new block
			if logEntry.BlockNumber != currentBlockNum {
				currentBlockNum = logEntry.BlockNumber
				swapCountInBlock = 0
			}

			// Check if this swap involves lending-relevant tokens.
			// V2 Swap: topics[1]=sender(indexed), topics[2]=to(indexed) — not useful for token detection.
			// V3 Swap: topics[1]=sender(indexed), topics[2]=recipient(indexed) — same.
			// The pool ADDRESS is what tells us which tokens are involved — we check against
			// known pools via state manager. But simpler: just count swap frequency.
			//
			// Heuristic: if >= 3 swaps in same block, it's likely significant activity.
			// Combined with rate limiting (2s), this catches price movements without RPC overhead.
			swapCountInBlock++

			// Fire emergency rescan when we see significant swap activity
			if swapCountInBlock >= 3 && logEntry.BlockNumber != lastRescanBlock {
				if time.Since(lastDEXRescan) > 2*time.Second {
					lastRescanBlock = logEntry.BlockNumber
					lastDEXRescan = time.Now()
					logger.Debug("[LIQUIDATION-DEX] Significant swap activity, triggering rescan",
						logger.String("chain", chain),
						logger.Uint64("block", logEntry.BlockNumber),
						logger.Int("swaps", swapCountInBlock),
					)
					w.triggerEmergencyScan(chain)
				}
			}

		case <-time.After(300 * time.Second):
			// 5 min with no swap events — reconnect (Sonic is active, swaps should be frequent)
			return fmt.Errorf("no dex swap events for 300s on %s", chain)
		}
	}
}

// Trigger 3: Periodic full rescan (safety net)
//
// Independent of all other triggers — forces a complete rescan of ALL tracked
// borrowers every 30 seconds. Catches any HF changes missed by oracle, Aave
// events, or DEX price triggers. Low overhead since scanAtBlock is batched via
// Multicall3.

func (w *LiquidationMempoolWatcher) periodicFullRescan(chain string) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	logger.Info("[LIQUIDATION-RESCAN] Periodic full rescan active",
		logger.String("chain", chain),
		logger.String("interval", "30s"),
	)

	for {
		select {
		case <-w.ctx.Done():
			return

		case <-ticker.C:
			var borrowers *BorrowerMap
			switch chain {
			case "bsc":
				borrowers = w.monitor.bscBorrowers
			case "sonic":
				borrowers = w.monitor.sonicBorrowers
			default:
				borrowers = w.monitor.avaxBorrowers
			}

			allAddrs := borrowers.GetAll()
			if len(allAddrs) == 0 {
				continue
			}

			currentBlock := w.monitor.getCurrentBlock(chain)
			if currentBlock == 0 {
				continue
			}

			logger.Debug("[LIQUIDATION-RESCAN] Periodic full rescan",
				logger.String("chain", chain),
				logger.Uint64("block", currentBlock),
				logger.Int("borrowers", len(allAddrs)),
			)

			// Clear not-profit cooldowns — prices may have changed since last evaluation
			w.monitor.clearNotProfitCooldown(chain)

			// Scan ALL borrowers (including COLD tier)
			func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Error("[LIQUIDATION-RESCAN] Panic in periodic rescan",
							logger.String("chain", chain),
							logger.String("panic", fmt.Sprintf("%v", r)))
					}
				}()
				w.monitor.scanAtBlock(chain, borrowers, currentBlock)
			}()
		}
	}
}

// Ensure unused imports are consumed.
var (
	_ = decimal.Zero
)
