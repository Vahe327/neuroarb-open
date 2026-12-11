package ton

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/ton"

	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// Watcher settings
const (
	WatcherPollInterval = 50 * time.Millisecond // Fast polling for low latency
	WatcherBatchSize    = 10                    // Transactions per batch
	WatcherUpdateBuffer = 10000                 // Update channel buffer
	WatcherMaxRetries   = 3                     // Max retries for failed requests
)

// PoolTransaction represents a transaction detected on a pool
type PoolTransaction struct {
	Pool      *address.Address `json:"pool"`
	TxLT      uint64           `json:"tx_lt"`
	TxHash    []byte           `json:"tx_hash"`
	Reserves  *PoolReserves    `json:"reserves,omitempty"`
	OpCode    uint32           `json:"op_code"`
	Timestamp time.Time        `json:"timestamp"`
}

// TransactionWatcher watches for transactions on pool addresses
type TransactionWatcher struct {
	api           ton.APIClientWrapped
	poolAddresses []*address.Address
	poolAddrMu    sync.RWMutex // protects poolAddresses
	lastLTs       map[string]uint64
	lastLTsMu     sync.RWMutex
	updates       chan *PoolTransaction
	ctx           context.Context
	cancel        context.CancelFunc
	running       atomic.Bool
	wg            sync.WaitGroup
}

// NewTransactionWatcher creates a new watcher for pool transactions
func NewTransactionWatcher(api ton.APIClientWrapped, pools []*address.Address) *TransactionWatcher {
	ctx, cancel := context.WithCancel(context.Background())

	return &TransactionWatcher{
		api:           api,
		poolAddresses: pools,
		lastLTs:       make(map[string]uint64),
		updates:       make(chan *PoolTransaction, WatcherUpdateBuffer),
		ctx:           ctx,
		cancel:        cancel,
	}
}

// Start begins watching for pool transactions
func (w *TransactionWatcher) Start(ctx context.Context) error {
	if w.running.Load() {
		return nil
	}

	w.running.Store(true)
	w.ctx, w.cancel = context.WithCancel(ctx)

	// Initialize last LTs for each pool
	if err := w.initializeLastLTs(); err != nil {
		w.running.Store(false)
		return fmt.Errorf("initialize last LTs: %w", err)
	}

	// Start watching each pool in a separate goroutine
	for _, pool := range w.poolAddresses {
		w.wg.Add(1)
		go w.watchPool(pool)
	}

	logger.Info("TON transaction watcher started",
		logger.Int("pools", len(w.poolAddresses)),
	)

	return nil
}

// initializeLastLTs initializes the last LT for each pool
func (w *TransactionWatcher) initializeLastLTs() error {
	master, err := w.api.GetMasterchainInfo(w.ctx)
	if err != nil {
		return fmt.Errorf("get masterchain info: %w", err)
	}

	for _, pool := range w.poolAddresses {
		account, err := w.api.GetAccount(w.ctx, master, pool)
		if err != nil {
			logger.Warn("Failed to get pool account, will start from 0",
				logger.String("pool", pool.String()),
				logger.Err(err),
			)
			w.lastLTs[pool.String()] = 0
			continue
		}

		if account.IsActive {
			w.lastLTsMu.Lock()
			w.lastLTs[pool.String()] = account.LastTxLT
			w.lastLTsMu.Unlock()

			logger.Debug("Initialized pool last LT",
				logger.String("pool", pool.String()),
				logger.Uint64("last_lt", account.LastTxLT),
			)
		} else {
			w.lastLTs[pool.String()] = 0
		}
	}

	return nil
}

// watchPool watches a single pool for new transactions
func (w *TransactionWatcher) watchPool(pool *address.Address) {
	defer w.wg.Done()

	poolStr := pool.String()
	consecutiveErrors := 0

	logger.Info("Started watching pool",
		logger.String("pool", poolStr),
	)

	for {
		select {
		case <-w.ctx.Done():
			logger.Debug("Pool watcher stopped",
				logger.String("pool", poolStr),
			)
			return
		default:
		}

		// Get current last LT
		w.lastLTsMu.RLock()
		lastLT := w.lastLTs[poolStr]
		w.lastLTsMu.RUnlock()

		// Get masterchain info
		master, err := w.api.GetMasterchainInfo(w.ctx)
		if err != nil {
			consecutiveErrors++
			if consecutiveErrors > WatcherMaxRetries {
				logger.Error("Too many consecutive errors getting masterchain info",
					logger.String("pool", poolStr),
					logger.Err(err),
				)
				time.Sleep(time.Second)
				consecutiveErrors = 0
			}
			time.Sleep(WatcherPollInterval)
			continue
		}

		// List recent transactions
		txs, err := w.api.ListTransactions(w.ctx, pool, WatcherBatchSize, lastLT, nil)
		if err != nil {
			consecutiveErrors++
			if consecutiveErrors > WatcherMaxRetries {
				logger.Error("Too many consecutive errors listing transactions",
					logger.String("pool", poolStr),
					logger.Err(err),
				)
				time.Sleep(time.Second)
				consecutiveErrors = 0
			}
			time.Sleep(WatcherPollInterval)
			continue
		}

		_ = master
		consecutiveErrors = 0

		// Process new transactions (they come in reverse order, newest first)
		for i := len(txs) - 1; i >= 0; i-- {
			tx := txs[i]

			if tx.LT <= lastLT {
				continue
			}

			// Check if this is a swap transaction
			opCode := w.extractOpCode(tx)
			if !w.isSwapTransaction(opCode) {
				// Update last LT but don't emit update
				w.lastLTsMu.Lock()
				w.lastLTs[poolStr] = tx.LT
				w.lastLTsMu.Unlock()
				continue
			}

			// Swap detected - get updated reserves
			reserves, err := w.getPoolReserves(pool)
			if err != nil {
				logger.Warn("Failed to get reserves after swap",
					logger.String("pool", poolStr),
					logger.Err(err),
				)
			}

			update := &PoolTransaction{
				Pool:      pool,
				TxLT:      tx.LT,
				TxHash:    tx.Hash,
				Reserves:  reserves,
				OpCode:    opCode,
				Timestamp: time.Now(),
			}

			// Send update (non-blocking)
			select {
			case w.updates <- update:
				metrics.Get().IncrementCounter("ton_pool_updates", map[string]string{
					"pool": poolStr[:8],
				})
				logger.Debug("Pool update emitted",
					logger.String("pool", poolStr),
					logger.Uint64("lt", tx.LT),
					logger.Uint32("opcode", opCode),
				)
			default:
				// Channel full, try to drain old and send new
				select {
				case <-w.updates:
					select {
					case w.updates <- update:
					default:
					}
				default:
				}
				logger.Warn("TON updates channel full",
					logger.String("pool", poolStr),
				)
			}

			// Update last LT
			w.lastLTsMu.Lock()
			w.lastLTs[poolStr] = tx.LT
			w.lastLTsMu.Unlock()
		}

		// Small delay to avoid hammering liteserver
		time.Sleep(WatcherPollInterval)
	}
}

// extractOpCode extracts the operation code from a transaction
func (w *TransactionWatcher) extractOpCode(tx *tlb.Transaction) uint32 {
	if tx.IO.In == nil {
		return 0
	}

	if tx.IO.In.MsgType != tlb.MsgTypeInternal {
		return 0
	}

	intMsg := tx.IO.In.AsInternal()
	if intMsg == nil || intMsg.Body == nil {
		return 0
	}

	// Read first 32 bits as opcode
	loader := intMsg.Body.BeginParse()
	op, err := loader.LoadUInt(32)
	if err != nil {
		return 0
	}

	return uint32(op)
}

// isSwapTransaction checks if the opcode indicates a swap transaction
func (w *TransactionWatcher) isSwapTransaction(opCode uint32) bool {
	switch opCode {
	case OpStonfiSwap, OpDedustSwap:
		return true
	default:
		return false
	}
}

// getPoolReserves fetches current pool reserves
func (w *TransactionWatcher) getPoolReserves(pool *address.Address) (*PoolReserves, error) {
	master, err := w.api.GetMasterchainInfo(w.ctx)
	if err != nil {
		return nil, fmt.Errorf("get masterchain info: %w", err)
	}

	// Call get_pool_data method
	result, err := w.api.RunGetMethod(w.ctx, master, pool, "get_pool_data")
	if err != nil {
		return nil, fmt.Errorf("run get_pool_data: %w", err)
	}

	// recover from Must* panics on unexpected pool data
	var reserves *PoolReserves
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("failed to parse pool data: %v", r)
			}
		}()
		reserves = &PoolReserves{
			Reserve0:  result.MustInt(0),
			Reserve1:  result.MustInt(1),
			UpdatedAt: time.Now(),
		}

		// Try to get token addresses if available
		tuple := result.AsTuple()
		if len(tuple) > 2 {
			reserves.Token0 = result.MustSlice(2).MustLoadAddr()
		}
		if len(tuple) > 3 {
			reserves.Token1 = result.MustSlice(3).MustLoadAddr()
		}
	}()
	if err != nil {
		return nil, err
	}

	return reserves, nil
}

// GetUpdates returns the channel for pool transaction updates
func (w *TransactionWatcher) GetUpdates() <-chan *PoolTransaction {
	return w.updates
}

// AddPool adds a pool to watch
func (w *TransactionWatcher) AddPool(pool *address.Address) error {
	poolStr := pool.String()

	// Check if already watching
	w.lastLTsMu.RLock()
	if _, exists := w.lastLTs[poolStr]; exists {
		w.lastLTsMu.RUnlock()
		return nil
	}
	w.lastLTsMu.RUnlock()

	// Get initial LT
	master, err := w.api.GetMasterchainInfo(w.ctx)
	if err != nil {
		return fmt.Errorf("get masterchain info: %w", err)
	}

	account, err := w.api.GetAccount(w.ctx, master, pool)
	if err != nil {
		return fmt.Errorf("get account: %w", err)
	}

	lastLT := uint64(0)
	if account.IsActive {
		lastLT = account.LastTxLT
	}

	w.lastLTsMu.Lock()
	w.lastLTs[poolStr] = lastLT
	w.lastLTsMu.Unlock()

	// protect poolAddresses with mutex
	w.poolAddrMu.Lock()
	w.poolAddresses = append(w.poolAddresses, pool)
	w.poolAddrMu.Unlock()

	if w.running.Load() {
		w.wg.Add(1)
		go w.watchPool(pool)
	}

	logger.Info("Added pool to watcher",
		logger.String("pool", poolStr),
	)

	return nil
}

// RemovePool removes a pool from watching
// Note: The goroutine will stop on next iteration when it doesn't find the pool in lastLTs
func (w *TransactionWatcher) RemovePool(pool *address.Address) {
	poolStr := pool.String()

	w.lastLTsMu.Lock()
	delete(w.lastLTs, poolStr)
	w.lastLTsMu.Unlock()

	// protect poolAddresses with mutex
	w.poolAddrMu.Lock()
	newPools := make([]*address.Address, 0, len(w.poolAddresses)-1)
	for _, p := range w.poolAddresses {
		if p.String() != poolStr {
			newPools = append(newPools, p)
		}
	}
	w.poolAddresses = newPools
	w.poolAddrMu.Unlock()

	logger.Info("Removed pool from watcher",
		logger.String("pool", poolStr),
	)
}

// Stop stops the transaction watcher
func (w *TransactionWatcher) Stop() {
	if !w.running.CompareAndSwap(true, false) {
		return
	}

	w.cancel()
	w.wg.Wait()
	close(w.updates)

	logger.Info("TON transaction watcher stopped")
}

// IsRunning returns true if the watcher is running
func (w *TransactionWatcher) IsRunning() bool {
	return w.running.Load()
}

// GetStats returns watcher statistics
func (w *TransactionWatcher) GetStats() map[string]interface{} {
	w.lastLTsMu.RLock()
	defer w.lastLTsMu.RUnlock()

	// protect poolAddresses read
	w.poolAddrMu.RLock()
	poolCount := len(w.poolAddresses)
	w.poolAddrMu.RUnlock()

	stats := map[string]interface{}{
		"running":      w.running.Load(),
		"pools":        poolCount,
		"update_queue": len(w.updates),
	}

	poolStats := make(map[string]uint64)
	for addr, lt := range w.lastLTs {
		poolStats[addr[:16]+"..."] = lt
	}
	stats["last_lts"] = poolStats

	return stats
}

// PoolReservesUpdate represents a pool reserves update with full context
type PoolReservesUpdate struct {
	Pool      *address.Address `json:"pool"`
	DEX       string           `json:"dex"` // "stonfi" or "dedust"
	Token0    *address.Address `json:"token0"`
	Token1    *address.Address `json:"token1"`
	Reserve0  *big.Int         `json:"reserve0"`
	Reserve1  *big.Int         `json:"reserve1"`
	TxLT      uint64           `json:"tx_lt"`
	Timestamp time.Time        `json:"timestamp"`
}

// ConvertToReservesUpdate converts a PoolTransaction to PoolReservesUpdate
func (pt *PoolTransaction) ToReservesUpdate(dex string) *PoolReservesUpdate {
	if pt.Reserves == nil {
		return nil
	}

	return &PoolReservesUpdate{
		Pool:      pt.Pool,
		DEX:       dex,
		Token0:    pt.Reserves.Token0,
		Token1:    pt.Reserves.Token1,
		Reserve0:  pt.Reserves.Reserve0,
		Reserve1:  pt.Reserves.Reserve1,
		TxLT:      pt.TxLT,
		Timestamp: pt.Timestamp,
	}
}
