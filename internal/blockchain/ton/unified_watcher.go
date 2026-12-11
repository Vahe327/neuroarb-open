package ton

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/ton"

	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// UnifiedWatcher combines multiple data sources for maximum speed and coverage:
// 1. TonAPI SSE - Real-time transaction streaming (push, not poll)
// 2. Omniston - Aggregated quotes from ALL DEXes (v1, v2, v3+, DeDust, Tonco, etc.)
// 3. LiteClient - Direct reserve fetching as backup
//
// Supports ALL pool versions: STON.fi v1, v2, DeDust, and any future versions
// through Omniston aggregation
type UnifiedWatcher struct {
	// Data sources
	tonAPI   *TonAPIStreamClient
	omniston *OmnistonClient
	liteAPI  ton.APIClientWrapped

	// Adaptive pool selector - prioritizes pools with arbitrage history
	poolSelector *AdaptivePoolSelector

	// Pool registry
	pools   map[string]*UnifiedPool
	poolsMu sync.RWMutex

	// Token pair registry for Omniston quotes
	pairs   map[string]*TokenPair // "token0_token1" -> pair info
	pairsMu sync.RWMutex

	// Output channels
	updates    chan *UnifiedUpdate
	gasUpdates chan *GasUpdate

	// Stats
	txEvents       atomic.Uint64
	priceUpdates   atomic.Uint64
	gasEstimates   atomic.Uint64
	liteRequests   atomic.Uint64
	omnistonQuotes atomic.Uint64
	errors         atomic.Uint64
	lastUpdate     atomic.Value

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// UnifiedPool extends WatchedPool with version info
type UnifiedPool struct {
	Address    *address.Address
	Token0     *address.Address
	Token1     *address.Address
	DEX        string // "stonfi_v1", "stonfi_v2", "dedust", "tonco", etc.
	Version    int    // 1, 2, 3, etc.
	Reserve0   *big.Int
	Reserve1   *big.Int
	LastPrice  decimal.Decimal
	LastGas    decimal.Decimal
	LastUpdate time.Time
}

// TokenPair represents a token pair for Omniston quotes
type TokenPair struct {
	Token0     *address.Address
	Token1     *address.Address
	Symbol0    string
	Symbol1    string
	Decimals0  uint8
	Decimals1  uint8
	LastPrice  decimal.Decimal
	LastGas    decimal.Decimal
	BestDEX    string
	LastUpdate time.Time
}

// UnifiedUpdate represents a unified price/reserve update
type UnifiedUpdate struct {
	Pool      *address.Address
	Token0    *address.Address
	Token1    *address.Address
	Reserve0  *big.Int
	Reserve1  *big.Int
	Price     decimal.Decimal
	DEX       string
	Version   int
	GasBudget decimal.Decimal
	Source    string // "tonapi", "omniston", "liteclient"
	TxHash    string
	TxLT      uint64
	Timestamp time.Time
}

// GasUpdate represents a gas price update
type GasUpdate struct {
	Token0       string
	Token1       string
	EstimatedGas decimal.Decimal
	GasBudget    decimal.Decimal
	ResolverName string
	Timestamp    time.Time
}

// UnifiedWatcherConfig holds configuration
type UnifiedWatcherConfig struct {
	TonAPIKey            string
	EnableTonAPI         bool
	EnableOmniston       bool
	EnableLiteClient     bool
	OmnistonQuoteAmount  *big.Int // Default amount for quotes
	QuoteRefreshInterval time.Duration
	MaxSSEPools          int // Max pools for TonAPI SSE (TonAPI limit is ~100)
}

// DefaultUnifiedConfig returns default configuration
func DefaultUnifiedConfig() *UnifiedWatcherConfig {
	amount, _ := new(big.Int).SetString("1000000000", 10) // 1 TON
	return &UnifiedWatcherConfig{
		EnableTonAPI:         true,
		EnableOmniston:       true,
		EnableLiteClient:     true,
		OmnistonQuoteAmount:  amount,
		QuoteRefreshInterval: 5 * time.Second,
		MaxSSEPools:          100, // TonAPI limit
	}
}

// NewUnifiedWatcher creates a new unified watcher
func NewUnifiedWatcher(liteAPI ton.APIClientWrapped, config *UnifiedWatcherConfig) *UnifiedWatcher {
	if config == nil {
		config = DefaultUnifiedConfig()
	}

	w := &UnifiedWatcher{
		liteAPI:      liteAPI,
		pools:        make(map[string]*UnifiedPool, 10000), // Pre-allocate for ~10K pools
		pairs:        make(map[string]*TokenPair, 5000),    // Pre-allocate for ~5K pairs
		updates:      make(chan *UnifiedUpdate, 5000),      // Reduced from 100000
		gasUpdates:   make(chan *GasUpdate, 1000),          // Reduced from 10000
		poolSelector: NewAdaptivePoolSelector(config.MaxSSEPools),
	}

	if config.EnableTonAPI {
		w.tonAPI = NewTonAPIStreamClient(config.TonAPIKey)

		// Set up callback: when priority pools change, update TonAPI SSE subscriptions
		w.poolSelector.SetPoolsChangedCallback(func(pools []*address.Address) {
			if w.tonAPI != nil {
				w.tonAPI.UpdatePriorityPools(pools)
			}
		})
	}

	if config.EnableOmniston {
		w.omniston = NewOmnistonClient()
	}

	return w
}

// RegisterPool registers a pool for monitoring
func (w *UnifiedWatcher) RegisterPool(pool *UnifiedPool) {
	w.poolsMu.Lock()
	defer w.poolsMu.Unlock()

	key := normalizeAddressForTonAPI(pool.Address)
	w.pools[key] = pool

	// Also register with TonAPI if enabled
	if w.tonAPI != nil {
		w.tonAPI.RegisterPools([]*WatchedPool{{
			Address: pool.Address,
			Token0:  pool.Token0,
			Token1:  pool.Token1,
			DEX:     pool.DEX,
		}})
	}
}

// RegisterPools registers multiple pools
func (w *UnifiedWatcher) RegisterPools(pools []*UnifiedPool) {
	w.poolsMu.Lock()
	defer w.poolsMu.Unlock()

	watchedPools := make([]*WatchedPool, 0, len(pools))

	for _, pool := range pools {
		key := normalizeAddressForTonAPI(pool.Address)
		w.pools[key] = pool

		watchedPools = append(watchedPools, &WatchedPool{
			Address: pool.Address,
			Token0:  pool.Token0,
			Token1:  pool.Token1,
			DEX:     pool.DEX,
		})

		// Register token pair for Omniston quotes
		if pool.Token0 != nil && pool.Token1 != nil {
			pairKey := fmt.Sprintf("%s_%s", pool.Token0.String(), pool.Token1.String())
			w.pairsMu.Lock()
			if _, exists := w.pairs[pairKey]; !exists {
				w.pairs[pairKey] = &TokenPair{
					Token0:    pool.Token0,
					Token1:    pool.Token1,
					Decimals0: 9,
					Decimals1: 9,
				}
			}
			w.pairsMu.Unlock()
		}
	}

	if w.tonAPI != nil {
		w.tonAPI.RegisterPools(watchedPools)

		// TON-15 Trigger SSE reconnection with new pool list
		// RegisterPools adds to filter map but doesn't update SSE subscription.
		// UpdatePriorityPools forces reconnect with top pools as SSE accounts.
		if w.poolSelector != nil {
			topPoolScores := w.poolSelector.GetTopPools(100) // TonAPI SSE limit
			if len(topPoolScores) > 0 {
				topAddrs := make([]*address.Address, 0, len(topPoolScores))
				for _, ps := range topPoolScores {
					if ps.Address != nil {
						topAddrs = append(topAddrs, ps.Address)
					}
				}
				w.tonAPI.UpdatePriorityPools(topAddrs)
			}
		} else if len(watchedPools) > 0 {
			// No adaptive selector, use all pool addresses directly
			addrs := make([]*address.Address, 0, len(watchedPools))
			for _, wp := range watchedPools {
				if wp.Address != nil {
					addrs = append(addrs, wp.Address)
				}
			}
			if len(addrs) > 100 {
				addrs = addrs[:100]
			}
			w.tonAPI.UpdatePriorityPools(addrs)
		}
	}

	// Add pools to adaptive selector for priority-based SSE monitoring
	if w.poolSelector != nil {
		w.poolSelector.AddInitialPools(watchedPools)
	}

	logger.Info("UnifiedWatcher: Pools registered",
		logger.Int("count", len(pools)),
		logger.Int("total", len(w.pools)),
	)
}

// RegisterPoolsFromWatched converts WatchedPool to UnifiedPool and registers
func (w *UnifiedWatcher) RegisterPoolsFromWatched(pools []*WatchedPool) {
	unified := make([]*UnifiedPool, len(pools))
	for i, p := range pools {
		version := 1
		dex := p.DEX

		// Detect version from DEX name
		if len(dex) > 2 && dex[len(dex)-2:] == "v2" {
			version = 2
			dex = dex[:len(dex)-2]
		} else if len(dex) > 2 && dex[len(dex)-2:] == "v3" {
			version = 3
			dex = dex[:len(dex)-2]
		}

		unified[i] = &UnifiedPool{
			Address: p.Address,
			Token0:  p.Token0,
			Token1:  p.Token1,
			DEX:     p.DEX,
			Version: version,
		}
	}
	w.RegisterPools(unified)
}

// Start begins all watchers
func (w *UnifiedWatcher) Start(ctx context.Context) error {
	w.ctx, w.cancel = context.WithCancel(ctx)

	// Start TonAPI SSE streaming
	if w.tonAPI != nil {
		if err := w.tonAPI.Start(w.ctx); err != nil {
			logger.Warn("TonAPI SSE start failed, continuing without it", logger.Err(err))
		} else {
			w.wg.Add(1)
			go w.processTonAPIEvents()
		}
	}

	// Start Omniston client
	if w.omniston != nil {
		if err := w.omniston.Start(w.ctx); err != nil {
			logger.Warn("Omniston start failed, continuing without it", logger.Err(err))
		} else {
			w.wg.Add(1)
			go w.processOmnistonQuotes()

			w.wg.Add(1)
			go w.refreshOmnistonQuotes()
		}
	}

	// Start stats reporter
	w.wg.Add(1)
	go w.statsReporter()

	logger.Info("UnifiedWatcher started",
		logger.Bool("tonapi", w.tonAPI != nil),
		logger.Bool("omniston", w.omniston != nil),
		logger.Bool("liteclient", w.liteAPI != nil),
	)

	return nil
}

// processTonAPIEvents handles events from TonAPI SSE
func (w *UnifiedWatcher) processTonAPIEvents() {
	defer w.wg.Done()

	traces := w.tonAPI.GetTraces()

	for {
		select {
		case <-w.ctx.Done():
			return
		case trace, ok := <-traces:
			if !ok {
				return
			}
			w.handlePoolTrace(trace)
		}
	}
}

// handlePoolTrace processes a pool transaction trace
func (w *UnifiedWatcher) handlePoolTrace(trace *PoolTraceEvent) {
	w.txEvents.Add(1)

	// Get pool info
	w.poolsMu.RLock()
	key := normalizeAddressForTonAPI(trace.Pool)
	pool, exists := w.pools[key]
	w.poolsMu.RUnlock()

	if !exists {
		return
	}

	// Fetch reserves via LiteClient
	if w.liteAPI != nil {
		reserves, err := w.fetchReservesLite(pool)
		if err != nil {
			w.errors.Add(1)
			logger.Debug("Failed to fetch reserves via LiteClient",
				logger.String("pool", pool.Address.String()),
				logger.Err(err),
			)
		} else {
			w.liteRequests.Add(1)

			// Calculate price
			var price decimal.Decimal
			if reserves.Reserve0 != nil && reserves.Reserve0.Sign() > 0 {
				r0 := decimal.NewFromBigInt(reserves.Reserve0, 0)
				r1 := decimal.NewFromBigInt(reserves.Reserve1, 0)
				price = r1.Div(r0)
			}

			update := &UnifiedUpdate{
				Pool:      pool.Address,
				Token0:    pool.Token0,
				Token1:    pool.Token1,
				Reserve0:  reserves.Reserve0,
				Reserve1:  reserves.Reserve1,
				Price:     price,
				DEX:       pool.DEX,
				Version:   pool.Version,
				Source:    "tonapi+liteclient",
				TxHash:    trace.TxHash,
				TxLT:      trace.Lt,
				Timestamp: time.Now(),
			}

			w.sendUpdate(update)
		}
	}
}

// fetchReservesLite fetches reserves using LiteClient
func (w *UnifiedWatcher) fetchReservesLite(pool *UnifiedPool) (*PoolReserves, error) {
	master, err := w.liteAPI.GetMasterchainInfo(w.ctx)
	if err != nil {
		return nil, err
	}

	// Different methods for different DEXes/versions
	methodName := "get_pool_data"
	if pool.DEX == "dedust" {
		methodName = "get_reserves"
	}

	result, err := w.liteAPI.RunGetMethod(w.ctx, master, pool.Address, methodName)
	if err != nil {
		return nil, err
	}

	tuple := result.AsTuple()
	if len(tuple) < 2 {
		return nil, fmt.Errorf("insufficient result values")
	}

	reserves := &PoolReserves{
		UpdatedAt: time.Now(),
	}

	// Try multiple extraction strategies based on version
	var r0, r1 *big.Int

	switch pool.Version {
	case 1:
		// v1: (reserve0, reserve1, ...)
		r0, _ = result.Int(0)
		r1, _ = result.Int(1)
	case 2:
		// v2 might have different format
		// Try (lp_supply?, reserve0, reserve1, ...) first
		r0, err = result.Int(0)
		if err == nil {
			r1, err = result.Int(1)
		}
		if err != nil {
			// Try indexes 1,2
			r0, _ = result.Int(1)
			r1, _ = result.Int(2)
		}
	default:
		// Generic: find first two Ints
		for i := uint(0); i < uint(len(tuple)) && (r0 == nil || r1 == nil); i++ {
			if v, e := result.Int(i); e == nil && v != nil {
				if r0 == nil {
					r0 = v
				} else {
					r1 = v
				}
			}
		}
	}

	if r0 == nil || r1 == nil {
		return nil, fmt.Errorf("failed to extract reserves")
	}

	reserves.Reserve0 = r0
	reserves.Reserve1 = r1

	return reserves, nil
}

// processOmnistonQuotes handles quotes from Omniston
func (w *UnifiedWatcher) processOmnistonQuotes() {
	defer w.wg.Done()

	quotes := w.omniston.GetQuotes()

	for {
		select {
		case <-w.ctx.Done():
			return
		case quote, ok := <-quotes:
			if !ok {
				return
			}
			w.handleOmnistonQuote(quote)
		}
	}
}

// handleOmnistonQuote processes an Omniston quote
func (w *UnifiedWatcher) handleOmnistonQuote(quote *QuoteUpdate) {
	w.omnistonQuotes.Add(1)
	w.priceUpdates.Add(1)
	w.lastUpdate.Store(time.Now())

	// Find matching pool
	w.pairsMu.Lock()
	pairKey := fmt.Sprintf("%s_%s", quote.BidAsset, quote.AskAsset)
	if pair, exists := w.pairs[pairKey]; exists {
		pair.LastPrice = quote.Price
		pair.LastGas = quote.EstimatedGas
		pair.BestDEX = quote.ResolverName
		pair.LastUpdate = time.Now()
	}
	w.pairsMu.Unlock()

	// Convert to unified update
	bidAddr, _ := address.ParseAddr(quote.BidAsset)
	askAddr, _ := address.ParseAddr(quote.AskAsset)

	update := &UnifiedUpdate{
		Token0:    bidAddr,
		Token1:    askAddr,
		Price:     quote.Price,
		DEX:       quote.ResolverName,
		GasBudget: quote.GasBudget,
		Source:    "omniston",
		Timestamp: quote.Timestamp,
	}

	w.sendUpdate(update)

	// Send gas update
	gasUpdate := &GasUpdate{
		Token0:       quote.BidAsset,
		Token1:       quote.AskAsset,
		EstimatedGas: quote.EstimatedGas,
		GasBudget:    quote.GasBudget,
		ResolverName: quote.ResolverName,
		Timestamp:    time.Now(),
	}

	select {
	case w.gasUpdates <- gasUpdate:
		w.gasEstimates.Add(1)
	default:
	}

	logger.Debug("Omniston quote processed",
		logger.String("dex", quote.ResolverName),
		logger.String("price", quote.Price.String()),
		logger.String("gas", quote.EstimatedGas.String()),
	)
}

// refreshOmnistonQuotes periodically refreshes quotes for registered pairs
func (w *UnifiedWatcher) refreshOmnistonQuotes() {
	defer w.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			logger.Error("Omniston quotes refresh panic recovered", logger.Any("panic", r))
		}
	}()

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			w.requestQuotesForPairs()
		}
	}
}

// requestQuotesForPairs requests quotes for all registered pairs
func (w *UnifiedWatcher) requestQuotesForPairs() {
	if w.omniston == nil {
		return
	}

	w.pairsMu.RLock()
	pairs := make([]*TokenPair, 0, len(w.pairs))
	for _, p := range w.pairs {
		pairs = append(pairs, p)
	}
	w.pairsMu.RUnlock()

	// Request quotes for top pairs (limit to avoid overload)
	maxPairs := 100
	if len(pairs) > maxPairs {
		pairs = pairs[:maxPairs]
	}

	amount := big.NewInt(1000000000) // 1 TON

	// Rate limit: process max 10 pairs per cycle to reduce CPU load
	processed := 0
	for _, pair := range pairs {
		if processed >= 10 {
			break
		}

		select {
		case <-w.ctx.Done():
			return
		default:
		}

		ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
		_, err := w.omniston.RequestQuote(ctx, pair.Token0.String(), pair.Token1.String(), amount)
		cancel()

		if err != nil {
			// Silently ignore errors - Omniston may not have all pairs
			continue
		}

		processed++
	}
}

// sendUpdate sends update to output channel
func (w *UnifiedWatcher) sendUpdate(update *UnifiedUpdate) {
	w.priceUpdates.Add(1)
	w.lastUpdate.Store(time.Now())

	select {
	case w.updates <- update:
		metrics.Get().IncrementCounter("ton_unified_updates", map[string]string{
			"source": update.Source,
			"dex":    update.DEX,
		})
	default:
		// Drop oldest if full
		select {
		case <-w.updates:
			select {
			case w.updates <- update:
			default:
			}
		default:
		}
	}
}

// statsReporter logs stats periodically
func (w *UnifiedWatcher) statsReporter() {
	defer w.wg.Done()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			w.poolsMu.RLock()
			poolCount := len(w.pools)
			w.poolsMu.RUnlock()

			w.pairsMu.RLock()
			pairCount := len(w.pairs)
			w.pairsMu.RUnlock()

			logger.Info("UnifiedWatcher stats",
				logger.Int("pools", poolCount),
				logger.Int("pairs", pairCount),
				logger.Uint64("tx_events", w.txEvents.Load()),
				logger.Uint64("price_updates", w.priceUpdates.Load()),
				logger.Uint64("gas_estimates", w.gasEstimates.Load()),
				logger.Uint64("lite_requests", w.liteRequests.Load()),
				logger.Uint64("omniston_quotes", w.omnistonQuotes.Load()),
				logger.Uint64("errors", w.errors.Load()),
			)
		}
	}
}

// GetUpdates returns channel for unified updates
func (w *UnifiedWatcher) GetUpdates() <-chan *UnifiedUpdate {
	return w.updates
}

// GetGasUpdates returns channel for gas updates
func (w *UnifiedWatcher) GetGasUpdates() <-chan *GasUpdate {
	return w.gasUpdates
}

// GetStats returns watcher statistics
func (w *UnifiedWatcher) GetStats() map[string]interface{} {
	lastUpdate, _ := w.lastUpdate.Load().(time.Time)

	w.poolsMu.RLock()
	poolCount := len(w.pools)
	w.poolsMu.RUnlock()

	w.pairsMu.RLock()
	pairCount := len(w.pairs)
	w.pairsMu.RUnlock()

	stats := map[string]interface{}{
		"pools_registered": poolCount,
		"pairs_tracked":    pairCount,
		"tx_events":        w.txEvents.Load(),
		"price_updates":    w.priceUpdates.Load(),
		"gas_estimates":    w.gasEstimates.Load(),
		"lite_requests":    w.liteRequests.Load(),
		"omniston_quotes":  w.omnistonQuotes.Load(),
		"errors":           w.errors.Load(),
		"last_update":      lastUpdate,
		"update_queue":     len(w.updates),
		"gas_queue":        len(w.gasUpdates),
	}

	if w.tonAPI != nil {
		stats["tonapi"] = w.tonAPI.GetStats()
	}

	if w.omniston != nil {
		stats["omniston"] = w.omniston.GetStats()
	}

	if w.poolSelector != nil {
		stats["pool_selector"] = w.poolSelector.GetStats()
	}

	return stats
}

// RecordArbitrageOpportunity records that an arbitrage opportunity was found for a pool
// This boosts the pool's priority score for SSE monitoring
// Call this from the arbitrage detector when an opportunity is found
func (w *UnifiedWatcher) RecordArbitrageOpportunity(
	poolAddr *address.Address,
	token0, token1 *address.Address,
	dex string,
	profitPercent float64,
) {
	if w.poolSelector != nil {
		w.poolSelector.RecordArbitrageOpportunity(poolAddr, token0, token1, dex, profitPercent)
	}
}

// RecordPriceUpdate records a price update for a pool (small score boost)
func (w *UnifiedWatcher) RecordPriceUpdate(poolAddr *address.Address, dex string) {
	if w.poolSelector != nil {
		w.poolSelector.RecordPriceUpdate(poolAddr, dex)
	}
}

// GetPoolSelectorStats returns adaptive pool selector statistics
func (w *UnifiedWatcher) GetPoolSelectorStats() map[string]interface{} {
	if w.poolSelector != nil {
		return w.poolSelector.GetStats()
	}
	return nil
}

// GetTopArbitragePools returns pools with highest arbitrage activity
func (w *UnifiedWatcher) GetTopArbitragePools(n int) []*PoolScore {
	if w.poolSelector != nil {
		return w.poolSelector.GetTopPools(n)
	}
	return nil
}

// Stop stops all watchers
func (w *UnifiedWatcher) Stop() {
	if w.cancel != nil {
		w.cancel()
	}

	if w.tonAPI != nil {
		w.tonAPI.Stop()
	}

	if w.omniston != nil {
		w.omniston.Stop()
	}

	w.wg.Wait()
	close(w.updates)
	close(w.gasUpdates)

	logger.Info("UnifiedWatcher stopped",
		logger.Uint64("price_updates", w.priceUpdates.Load()),
		logger.Uint64("tx_events", w.txEvents.Load()),
	)
}

// GetPoolCount returns number of registered pools
func (w *UnifiedWatcher) GetPoolCount() int {
	w.poolsMu.RLock()
	defer w.poolsMu.RUnlock()
	return len(w.pools)
}

// GetPairCount returns number of tracked pairs
func (w *UnifiedWatcher) GetPairCount() int {
	w.pairsMu.RLock()
	defer w.pairsMu.RUnlock()
	return len(w.pairs)
}

// GetBestQuote returns best quote for a token pair from Omniston
func (w *UnifiedWatcher) GetBestQuote(ctx context.Context, token0, token1 string, amount *big.Int) (*QuoteUpdate, error) {
	if w.omniston == nil {
		return nil, fmt.Errorf("omniston not enabled")
	}
	return w.omniston.RequestQuote(ctx, token0, token1, amount)
}

// GetGasEstimate returns gas estimate from Omniston
func (w *UnifiedWatcher) GetGasEstimate(ctx context.Context, token0, token1 string, amount *big.Int) (decimal.Decimal, error) {
	if w.omniston == nil {
		return decimal.Zero, fmt.Errorf("omniston not enabled")
	}
	return w.omniston.GetGasEstimate(ctx, token0, token1, amount)
}
