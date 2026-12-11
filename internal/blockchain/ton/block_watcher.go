package ton

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/ton"

	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// BlockWatcher settings
const (
	BlockPollInterval  = 500 * time.Millisecond // Check for new blocks every 500ms (reduced from 100ms to lower CPU)
	BlockUpdateBuffer  = 10000                  // Reduced buffer
	MaxShardWorkers    = 4                      // Reduced workers to lower CPU
	ReservesRetryCount = 2                      // Retries for reserves fetch
)

// PoolUpdate represents a pool update detected from blockchain
type PoolUpdate struct {
	Pool      *address.Address
	Token0    *address.Address
	Token1    *address.Address
	Reserve0  *big.Int
	Reserve1  *big.Int
	TxLT      uint64
	TxHash    []byte
	DEX       string // "stonfi" or "dedust"
	Timestamp time.Time
}

// BlockWatcher watches TON blocks and detects pool updates
// Single watcher handles ALL pools efficiently by monitoring blocks
type BlockWatcher struct {
	api ton.APIClientWrapped

	// Pool registry - O(1) lookup
	pools   map[string]*WatchedPool // address string -> pool info
	poolsMu sync.RWMutex

	// Output channel
	updates chan *PoolUpdate

	// Block tracking
	lastSeqno     uint32
	lastShardSeqs map[string]uint32 // workchain:shard -> seqno
	shardMu       sync.RWMutex

	// Stats
	blocksProcessed atomic.Uint64
	txsProcessed    atomic.Uint64
	poolUpdates     atomic.Uint64
	failedUpdates   atomic.Uint64
	lastBlockTime   atomic.Value // time.Time

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	running atomic.Bool
	wg      sync.WaitGroup
}

// WatchedPool stores pool metadata for quick lookup
type WatchedPool struct {
	Address  *address.Address
	Token0   *address.Address
	Token1   *address.Address
	DEX      string // "stonfi" or "dedust"
	Decimals [2]uint8
}

// NewBlockWatcher creates a new block watcher
func NewBlockWatcher(api ton.APIClientWrapped) *BlockWatcher {
	ctx, cancel := context.WithCancel(context.Background())

	return &BlockWatcher{
		api:           api,
		pools:         make(map[string]*WatchedPool),
		updates:       make(chan *PoolUpdate, BlockUpdateBuffer),
		lastShardSeqs: make(map[string]uint32),
		ctx:           ctx,
		cancel:        cancel,
	}
}

// RegisterPool registers a pool for monitoring
func (w *BlockWatcher) RegisterPool(pool *address.Address, token0, token1 *address.Address, dex string) {
	w.poolsMu.Lock()
	defer w.poolsMu.Unlock()

	key := normalizeAddress(pool)
	w.pools[key] = &WatchedPool{
		Address:  pool,
		Token0:   token0,
		Token1:   token1,
		DEX:      dex,
		Decimals: [2]uint8{9, 9}, // Default TON decimals
	}
}

// normalizeAddress returns a consistent address format for map keys
func normalizeAddress(addr *address.Address) string {
	if addr == nil {
		return ""
	}
	// Use raw format (workchain:hex) for consistent matching
	return fmt.Sprintf("%d:%x", addr.Workchain(), addr.Data())
}

// RegisterPools registers multiple pools at once
func (w *BlockWatcher) RegisterPools(pools []*WatchedPool) {
	w.poolsMu.Lock()
	defer w.poolsMu.Unlock()

	// Log sample key format for first few pools
	for i, pool := range pools {
		key := normalizeAddress(pool.Address)
		w.pools[key] = pool

		// Log first 3 pool keys to verify format
		if i < 3 {
			logger.Debug("BlockWatcher: Registering pool",
				logger.Int("index", i),
				logger.String("original_addr", pool.Address.String()),
				logger.String("normalized_key", key),
				logger.String("dex", pool.DEX),
			)
		}
	}

	// Count pools with token info
	withTokens := 0
	for _, p := range pools {
		if p.Token0 != nil && p.Token1 != nil {
			withTokens++
		}
	}

	logger.Info("Pools registered for block watching",
		logger.Int("count", len(pools)),
		logger.Int("total", len(w.pools)),
		logger.Int("with_tokens", withTokens),
	)
}

// Start begins watching blocks
func (w *BlockWatcher) Start(ctx context.Context) error {
	if w.running.Load() {
		return nil
	}

	w.running.Store(true)
	w.ctx, w.cancel = context.WithCancel(ctx)

	// Get initial masterchain seqno
	master, err := w.api.GetMasterchainInfo(w.ctx)
	if err != nil {
		w.running.Store(false)
		return fmt.Errorf("get initial masterchain info: %w", err)
	}
	w.lastSeqno = master.SeqNo

	// Start block watcher
	w.wg.Add(1)
	go w.watchBlocks()

	logger.Info("TON BlockWatcher started",
		logger.Int("pools", len(w.pools)),
		logger.Uint32("start_seqno", w.lastSeqno),
	)

	return nil
}

// watchBlocks is the main loop watching for new blocks
func (w *BlockWatcher) watchBlocks() {
	defer w.wg.Done()

	ticker := time.NewTicker(BlockPollInterval)
	defer ticker.Stop()

	// Log start with pool count
	w.poolsMu.RLock()
	poolCount := len(w.pools)
	w.poolsMu.RUnlock()
	logger.Info("BlockWatcher watchBlocks loop started",
		logger.Int("pools_registered", poolCount),
	)

	iterCount := uint64(0)
	for {
		select {
		case <-w.ctx.Done():
			logger.Info("BlockWatcher watchBlocks loop stopping (context done)")
			return
		case <-ticker.C:
			iterCount++
			// Log every 100 iterations to confirm loop is running
			if iterCount%100 == 0 {
				w.poolsMu.RLock()
				currentPools := len(w.pools)
				w.poolsMu.RUnlock()
				logger.Info("BlockWatcher heartbeat",
					logger.Uint64("iterations", iterCount),
					logger.Uint64("blocks_processed", w.blocksProcessed.Load()),
					logger.Uint64("txs_processed", w.txsProcessed.Load()),
					logger.Uint64("pool_updates", w.poolUpdates.Load()),
					logger.Uint64("failed_updates", w.failedUpdates.Load()),
					logger.Int("pools_registered", currentPools),
					logger.Uint32("last_seqno", w.lastSeqno),
				)
			}
			w.processNewBlocks()
		}
	}
}

// processNewBlocks checks for and processes new blocks
func (w *BlockWatcher) processNewBlocks() {
	// Get current masterchain info
	master, err := w.api.GetMasterchainInfo(w.ctx)
	if err != nil {
		logger.Warn("BlockWatcher: Failed to get masterchain info", logger.Err(err))
		return
	}

	// No new blocks
	if master.SeqNo <= w.lastSeqno {
		return
	}

	newBlocks := master.SeqNo - w.lastSeqno
	// Log when new blocks found
	if newBlocks > 0 {
		logger.Debug("BlockWatcher: New blocks detected",
			logger.Uint32("current_seqno", master.SeqNo),
			logger.Uint32("last_seqno", w.lastSeqno),
			logger.Uint32("new_blocks", newBlocks),
		)
	}

	// Process all new blocks
	for seqno := w.lastSeqno + 1; seqno <= master.SeqNo; seqno++ {
		select {
		case <-w.ctx.Done():
			return
		default:
		}

		w.processBlock(seqno)
	}

	w.lastSeqno = master.SeqNo
}

// processBlock processes a single masterchain block and its shards
func (w *BlockWatcher) processBlock(seqno uint32) {
	start := time.Now()

	// Get masterchain block info for this seqno
	// Use -1 for masterchain workchain, 0 for shard (masterchain has only one shard)
	block, err := w.api.LookupBlock(w.ctx, -1, 0, seqno)
	if err != nil {
		logger.Warn("BlockWatcher: Failed to lookup master block",
			logger.Uint32("seqno", seqno),
			logger.Err(err),
		)
		return
	}

	// Get all shard blocks
	shards, err := w.api.GetBlockShardsInfo(w.ctx, block)
	if err != nil {
		logger.Warn("BlockWatcher: Failed to get shard info",
			logger.Uint32("seqno", seqno),
			logger.Err(err),
		)
		return
	}

	// Log shard info periodically
	blocksProcessed := w.blocksProcessed.Load()
	if blocksProcessed%50 == 0 {
		logger.Debug("BlockWatcher: Processing block shards",
			logger.Uint32("seqno", seqno),
			logger.Int("shard_count", len(shards)),
		)
	}

	// Process shards in parallel
	var wg sync.WaitGroup
	sem := make(chan struct{}, MaxShardWorkers)

	for _, shard := range shards {
		sem <- struct{}{}
		wg.Add(1)
		go func(shard *ton.BlockIDExt) {
			defer func() {
				if r := recover(); r != nil {
					logger.Warn("Panic recovered in shard processing",
						logger.String("shard", fmt.Sprintf("%d:%d", shard.Workchain, shard.Shard)),
						logger.String("error", fmt.Sprintf("%v", r)),
					)
				}
				<-sem
				wg.Done()
			}()
			w.processShard(shard)
		}(shard)
	}

	wg.Wait()

	w.blocksProcessed.Add(1)
	w.lastBlockTime.Store(time.Now())

	// Log periodically (every 100 blocks)
	if w.blocksProcessed.Load()%100 == 0 {
		logger.Info("BlockWatcher: Block processing stats",
			logger.Uint64("blocks", w.blocksProcessed.Load()),
			logger.Uint64("txs", w.txsProcessed.Load()),
			logger.Uint64("pool_updates", w.poolUpdates.Load()),
			logger.String("latency", time.Since(start).String()),
		)
	}
}

// processShard processes transactions in a shard block
func (w *BlockWatcher) processShard(shard *ton.BlockIDExt) {
	// Check if we already processed this shard
	shardKey := fmt.Sprintf("%d:%d", shard.Workchain, shard.Shard)
	w.shardMu.RLock()
	lastSeq := w.lastShardSeqs[shardKey]
	w.shardMu.RUnlock()

	if shard.SeqNo <= lastSeq {
		return
	}

	// Check pools count first
	w.poolsMu.RLock()
	poolCount := len(w.pools)
	w.poolsMu.RUnlock()

	if poolCount == 0 {
		logger.Warn("BlockWatcher: processShard called with 0 pools registered")
		return
	}

	// Get shard block transactions using GetBlockTransactionsV2
	var after *ton.TransactionID3
	txBatchCount := 0
	for {
		txInfos, more, err := w.api.GetBlockTransactionsV2(w.ctx, shard, 100, after)
		if err != nil {
			logger.Warn("BlockWatcher: Failed to get shard transactions",
				logger.String("shard", shardKey),
				logger.Uint32("seqno", shard.SeqNo),
				logger.Err(err),
			)
			break
		}

		txBatchCount++
		// Log first batch of transactions to verify we're getting data
		if txBatchCount == 1 && len(txInfos) > 0 {
			// Log sample address format for debugging
			sampleAddr := fmt.Sprintf("%d:%x", shard.Workchain, txInfos[0].Account)

			// Check if this sample exists in our pool map (for debugging format mismatch)
			w.poolsMu.RLock()
			_, sampleExists := w.pools[sampleAddr]
			// Get a sample key from our registered pools for comparison
			var samplePoolKey string
			for k := range w.pools {
				samplePoolKey = k
				break
			}
			w.poolsMu.RUnlock()

			logger.Debug("BlockWatcher: Processing shard transactions",
				logger.String("shard", shardKey),
				logger.Uint32("seqno", shard.SeqNo),
				logger.Int("tx_count", len(txInfos)),
				logger.String("sample_tx_addr", sampleAddr),
				logger.Bool("sample_in_pools", sampleExists),
				logger.String("sample_pool_key", samplePoolKey),
			)
		}

		// Process each transaction
		for _, txInfo := range txInfos {
			w.txsProcessed.Add(1)

			// Build address from account bytes and normalize for lookup
			addr := address.NewAddress(0, byte(shard.Workchain), txInfo.Account)
			addrKey := fmt.Sprintf("%d:%x", shard.Workchain, txInfo.Account)

			// Check if this is a pool we're monitoring
			w.poolsMu.RLock()
			poolInfo, exists := w.pools[addrKey]
			w.poolsMu.RUnlock()

			if !exists {
				continue
			}

			// Log pool transaction detected
			logger.Info("BlockWatcher: Pool transaction detected!",
				logger.String("pool", addr.String()),
				logger.String("addrKey", addrKey),
				logger.String("dex", poolInfo.DEX),
				logger.Uint64("lt", txInfo.LT),
			)

			// Pool transaction detected - get updated reserves via LiteClient
			reserves, err := w.getPoolReserves(poolInfo.Address, poolInfo.DEX)
			if err != nil {
				// Skip pools where we can't get real reserves
				w.failedUpdates.Add(1)
				continue
			}

			update := &PoolUpdate{
				Pool:      poolInfo.Address,
				Token0:    poolInfo.Token0,
				Token1:    poolInfo.Token1,
				Reserve0:  reserves.Reserve0,
				Reserve1:  reserves.Reserve1,
				TxLT:      txInfo.LT,
				TxHash:    txInfo.Hash,
				DEX:       poolInfo.DEX,
				Timestamp: time.Now(),
			}

			// Send update (non-blocking)
			select {
			case w.updates <- update:
				w.poolUpdates.Add(1)
				metrics.Get().IncrementCounter("ton_block_pool_updates", map[string]string{
					"dex": poolInfo.DEX,
				})
			default:
				logger.Warn("BlockWatcher updates channel full")
			}
		}

		// Check if there are more transactions
		if !more || len(txInfos) == 0 {
			break
		}

		// Set after for pagination
		lastTx := txInfos[len(txInfos)-1]
		after = lastTx.ID3()
	}

	// Update last processed seqno
	w.shardMu.Lock()
	w.lastShardSeqs[shardKey] = shard.SeqNo
	w.shardMu.Unlock()
}

// getPoolReserves fetches current reserves for a pool (safe version - no panics)
func (w *BlockWatcher) getPoolReserves(pool *address.Address, dex string) (*PoolReserves, error) {
	var lastErr error

	for i := 0; i < ReservesRetryCount; i++ {
		master, err := w.api.GetMasterchainInfo(w.ctx)
		if err != nil {
			lastErr = err
			continue
		}

		// Different method names for different DEXes
		methodName := "get_pool_data"
		if dex == "dedust" {
			methodName = "get_reserves"
		}

		result, err := w.api.RunGetMethod(w.ctx, master, pool, methodName)
		if err != nil {
			lastErr = err
			continue
		}

		reserves := &PoolReserves{
			UpdatedAt: time.Now(),
		}

		// Parse based on DEX - use safe extraction with panic recovery
		tuple := result.AsTuple()
		if len(tuple) < 2 {
			lastErr = fmt.Errorf("insufficient result values: got %d, need at least 2", len(tuple))
			continue
		}

		// Log tuple types for debugging on first attempt
		if i == 0 {
			typeInfo := make([]string, len(tuple))
			for idx, v := range tuple {
				typeInfo[idx] = fmt.Sprintf("[%d]=%T", idx, v)
			}
			logger.Debug("BlockWatcher: Tuple types for pool",
				logger.String("pool", pool.String()),
				logger.String("dex", dex),
				logger.Int("tuple_len", len(tuple)),
				logger.String("types", fmt.Sprintf("%v", typeInfo)),
			)
		}

		// Try to extract reserves - handle different TVM types and STON.fi versions
		var r0, r1 *big.Int

		if dex == "stonfi" {
			// STON.fi pools have multiple versions:
			// v1: (reserve0, reserve1, token0, token1, ...)
			// v2: might have different structure
			// Try multiple extraction strategies

			// Strategy 1: Direct Int at 0 and 1 (v1 format)
			r0, err = result.Int(0)
			if err == nil {
				r1, err = result.Int(1)
				if err != nil {
					// Strategy 2: Try indexes 1 and 2 (some v2 pools)
					r0Tmp, err0 := result.Int(1)
					r1Tmp, err1 := result.Int(2)
					if err0 == nil && err1 == nil {
						r0, r1 = r0Tmp, r1Tmp
						err = nil
						if i == 0 {
							logger.Debug("STON.fi: Using indexes 1,2 for reserves",
								logger.String("pool", pool.String()),
							)
						}
					}
				}
			}

			// If still failed, try extracting from all Int fields
			if r0 == nil || r1 == nil || err != nil {
				// Find first two Int values in tuple
				var ints []*big.Int
				for idx := uint(0); idx < uint(len(tuple)) && len(ints) < 2; idx++ {
					if v, e := result.Int(idx); e == nil && v != nil {
						ints = append(ints, v)
					}
				}
				if len(ints) >= 2 {
					r0, r1 = ints[0], ints[1]
					err = nil
					if i == 0 {
						logger.Debug("STON.fi: Extracted first 2 Ints from tuple",
							logger.String("pool", pool.String()),
							logger.Int("total_ints_found", len(ints)),
						)
					}
				}
			}
		} else {
			// DeDust: straightforward reserve0, reserve1
			r0, err = result.Int(0)
			if err == nil {
				r1, err = result.Int(1)
			}
		}

		if err != nil || r0 == nil || r1 == nil {
			if i == 0 {
				logger.Debug("Failed to extract reserves",
					logger.String("pool", pool.String()),
					logger.String("dex", dex),
					logger.Int("tuple_len", len(tuple)),
					logger.Bool("r0_nil", r0 == nil),
					logger.Bool("r1_nil", r1 == nil),
				)
			}
			if err != nil {
				lastErr = fmt.Errorf("reserve extraction failed: %w", err)
			} else {
				lastErr = fmt.Errorf("failed to parse reserves (nil values)")
			}
			continue
		}

		reserves.Reserve0 = r0
		reserves.Reserve1 = r1

		// For STON.fi, try to extract token addresses (optional)
		// Token addresses might be at different indexes depending on pool version
		if dex != "dedust" && len(tuple) > 2 {
			// Token addresses are optional - don't fail if we can't get them
			func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Warn("recovered panic while parsing STON.fi token addresses",
							logger.String("panic", fmt.Sprintf("%v", r)),
						)
					}
				}()
				// Try to find Slice types (addresses) in the tuple
				for idx := uint(2); idx < uint(len(tuple)) && idx < 6; idx++ {
					s, err := result.Slice(idx)
					if err != nil {
						continue
					}
					addr, err := s.LoadAddr()
					if err != nil {
						continue
					}
					if reserves.Token0 == nil {
						reserves.Token0 = addr
					} else if reserves.Token1 == nil {
						reserves.Token1 = addr
						break // Found both
					}
				}
			}()
		}

		return reserves, nil
	}

	return nil, fmt.Errorf("failed after %d retries: %w", ReservesRetryCount, lastErr)
}

// GetUpdates returns the channel for pool updates
func (w *BlockWatcher) GetUpdates() <-chan *PoolUpdate {
	return w.updates
}

// GetStats returns watcher statistics
func (w *BlockWatcher) GetStats() map[string]interface{} {
	lastBlock, _ := w.lastBlockTime.Load().(time.Time)

	w.poolsMu.RLock()
	poolCount := len(w.pools)
	w.poolsMu.RUnlock()

	return map[string]interface{}{
		"running":          w.running.Load(),
		"pools_monitored":  poolCount,
		"blocks_processed": w.blocksProcessed.Load(),
		"txs_processed":    w.txsProcessed.Load(),
		"pool_updates":     w.poolUpdates.Load(),
		"last_seqno":       w.lastSeqno,
		"last_block_time":  lastBlock,
		"update_queue":     len(w.updates),
	}
}

// Stop stops the block watcher
func (w *BlockWatcher) Stop() {
	if !w.running.CompareAndSwap(true, false) {
		return
	}

	w.cancel()
	w.wg.Wait()
	close(w.updates)

	logger.Info("TON BlockWatcher stopped",
		logger.Uint64("blocks_processed", w.blocksProcessed.Load()),
		logger.Uint64("pool_updates", w.poolUpdates.Load()),
	)
}

// ClearPools removes all registered pools
func (w *BlockWatcher) ClearPools() {
	w.poolsMu.Lock()
	defer w.poolsMu.Unlock()
	w.pools = make(map[string]*WatchedPool)
}

// GetPoolCount returns the number of registered pools
func (w *BlockWatcher) GetPoolCount() int {
	w.poolsMu.RLock()
	defer w.poolsMu.RUnlock()
	return len(w.pools)
}
