package scanner

import (
	"context"
	"math/big"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"

	"neuroarb/internal/blockchain/ton"
	tondex "neuroarb/internal/blockchain/ton/dex"
	"neuroarb/internal/config"
	"neuroarb/pkg/logger"
)

// TONScanner handles real-time price updates from TON DEXes
// Uses UnifiedWatcher which combines:
// - TonAPI SSE for real-time transaction streaming (push, not poll)
// - Omniston for aggregated quotes from ALL DEXes (v1, v2, v3+)
// - LiteClient for direct reserve fetching
type TONScanner struct {
	client *ton.TONClient
	stonfi *tondex.STONfiClient
	dedust *tondex.DedustClient
	config *config.TONConfig

	// UnifiedWatcher for scalable pool monitoring (replaces BlockWatcher)
	unifiedWatcher *ton.UnifiedWatcher

	// Legacy BlockWatcher (kept for fallback)
	blockWatcher *ton.BlockWatcher

	// Output channel for unified price updates
	updates chan *PriceUpdate

	// Gas updates channel
	gasUpdates chan *TONGasUpdate

	// Pool registry with token info
	poolRegistry   map[string]*PoolRegistryEntry
	poolRegistryMu sync.RWMutex

	// Stats
	updateCount    atomic.Uint64
	gasUpdateCount atomic.Uint64
	errorCount     atomic.Uint64
	lastUpdate     atomic.Value // time.Time

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool

	// Mode
	useUnifiedWatcher bool
}

// PoolRegistryEntry holds full pool information
type PoolRegistryEntry struct {
	Address   *address.Address
	Token0    *address.Address
	Token1    *address.Address
	Reserve0  decimal.Decimal
	Reserve1  decimal.Decimal
	Price     decimal.Decimal
	DEX       string
	Version   int
	LastLT    uint64
	LastGas   decimal.Decimal
	UpdatedAt time.Time
}

// NewTONScanner creates a new TON scanner with UnifiedWatcher
func NewTONScanner(client *ton.TONClient, stonfi *tondex.STONfiClient, dedust *tondex.DedustClient, cfg *config.TONConfig) *TONScanner {
	ctx, cancel := context.WithCancel(context.Background())

	scanner := &TONScanner{
		client:            client,
		stonfi:            stonfi,
		dedust:            dedust,
		config:            cfg,
		updates:           make(chan *PriceUpdate, 5000),              // Optimized buffer size
		gasUpdates:        make(chan *TONGasUpdate, 1000),             // Optimized buffer size
		poolRegistry:      make(map[string]*PoolRegistryEntry, 10000), // Pre-allocate for ~10K pools
		ctx:               ctx,
		cancel:            cancel,
		useUnifiedWatcher: true, // Use new unified watcher by default
	}

	logger.Info("TON scanner initialized (UnifiedWatcher mode - TonAPI SSE + Omniston + LiteClient)")
	return scanner
}

// Start starts the scanner with UnifiedWatcher for real-time updates
func (s *TONScanner) Start(ctx context.Context) error {
	if s.running.Load() {
		return nil
	}
	s.running.Store(true)
	s.ctx, s.cancel = context.WithCancel(ctx)

	// Get API for watchers
	api, err := s.client.GetAPI()
	if err != nil {
		s.running.Store(false)
		return err
	}

	if s.useUnifiedWatcher {
		// Create UnifiedWatcher config
		watcherConfig := &ton.UnifiedWatcherConfig{
			TonAPIKey:            os.Getenv("TONAPI_KEY"), // Optional
			EnableTonAPI:         true,
			EnableOmniston:       true,
			EnableLiteClient:     true,
			OmnistonQuoteAmount:  big.NewInt(1000000000), // 1 TON
			QuoteRefreshInterval: 5 * time.Second,
		}

		// Create UnifiedWatcher
		s.unifiedWatcher = ton.NewUnifiedWatcher(api, watcherConfig)

		// Start UnifiedWatcher
		if err := s.unifiedWatcher.Start(s.ctx); err != nil {
			logger.Warn("UnifiedWatcher start failed, falling back to BlockWatcher", logger.Err(err))
			s.useUnifiedWatcher = false
		} else {
			// Process UnifiedWatcher updates
			s.wg.Add(1)
			go s.processUnifiedUpdates()

			// Process gas updates
			s.wg.Add(1)
			go s.processGasUpdates()

			logger.Info("TON scanner started (UnifiedWatcher mode - TonAPI SSE + Omniston + LiteClient)")
			return nil
		}
	}

	// Fallback to BlockWatcher
	s.blockWatcher = ton.NewBlockWatcher(api)

	if err := s.blockWatcher.Start(s.ctx); err != nil {
		s.running.Store(false)
		return err
	}

	s.wg.Add(1)
	go s.processBlockWatcherUpdates()

	logger.Info("TON scanner started (BlockWatcher fallback mode)")

	return nil
}

// processUnifiedUpdates processes updates from UnifiedWatcher
func (s *TONScanner) processUnifiedUpdates() {
	defer s.wg.Done()

	updatesChan := s.unifiedWatcher.GetUpdates()

	for {
		select {
		case <-s.ctx.Done():
			return
		case update, ok := <-updatesChan:
			if !ok {
				logger.Warn("UnifiedWatcher updates channel closed")
				return
			}
			s.handleUnifiedUpdate(update)
		}
	}
}

// handleUnifiedUpdate converts UnifiedWatcher update to PriceUpdate
func (s *TONScanner) handleUnifiedUpdate(update *ton.UnifiedUpdate) {
	if update == nil {
		return
	}

	// Calculate reserves if available
	var reserve0, reserve1 decimal.Decimal
	if update.Reserve0 != nil {
		reserve0 = decimal.NewFromBigInt(update.Reserve0, 0)
	}
	if update.Reserve1 != nil {
		reserve1 = decimal.NewFromBigInt(update.Reserve1, 0)
	}

	// Use price from update or calculate from reserves
	price := update.Price
	if price.IsZero() && !reserve0.IsZero() {
		price = reserve1.Div(reserve0)
	}

	if price.IsZero() {
		return
	}

	// Build pool key
	var poolKey string
	if update.Pool != nil {
		poolKey = update.Pool.String()
	} else if update.Token0 != nil && update.Token1 != nil {
		poolKey = update.Token0.String() + "_" + update.Token1.String()
	}

	// Update registry
	s.poolRegistryMu.Lock()
	entry := s.poolRegistry[poolKey]
	if entry == nil {
		entry = &PoolRegistryEntry{
			Address: update.Pool,
			Token0:  update.Token0,
			Token1:  update.Token1,
			DEX:     update.DEX,
			Version: update.Version,
		}
		s.poolRegistry[poolKey] = entry
	}
	entry.Reserve0 = reserve0
	entry.Reserve1 = reserve1
	entry.Price = price
	entry.LastLT = update.TxLT
	if !update.GasBudget.IsZero() {
		entry.LastGas = update.GasBudget
	}
	entry.UpdatedAt = update.Timestamp
	s.poolRegistryMu.Unlock()

	// Convert to PriceUpdate with normalized TON addresses
	token0Str := ""
	token1Str := ""
	if update.Token0 != nil {
		token0Str = normalizeTONNativeAddr(update.Token0.String())
	}
	if update.Token1 != nil {
		token1Str = normalizeTONNativeAddr(update.Token1.String())
	}

	poolAddr := ""
	if update.Pool != nil {
		poolAddr = update.Pool.String()
	}

	// Use pool to reduce GC pressure
	priceUpdate := priceUpdatePool.Get().(*PriceUpdate)
	priceUpdate.Chain = "ton"
	priceUpdate.DEX = update.DEX
	priceUpdate.Pool = poolAddr
	priceUpdate.Token0 = token0Str
	priceUpdate.Token1 = token1Str
	priceUpdate.Price = price
	priceUpdate.Timestamp = update.Timestamp
	priceUpdate.BlockNum = update.TxLT

	// Send update (non-blocking)
	select {
	case s.updates <- priceUpdate:
		s.updateCount.Add(1)
		s.lastUpdate.Store(time.Now())
	default:
		// Channel full - return to pool, try to drain oldest
		priceUpdatePool.Put(priceUpdate)
		select {
		case old := <-s.updates:
			priceUpdatePool.Put(old)
		default:
		}
	}

	logger.Debug("TON real-time price update processed",
		logger.String("dex", update.DEX),
		logger.String("source", update.Source),
		logger.String("token0", token0Str[:min(20, len(token0Str))]+"..."),
		logger.String("token1", token1Str[:min(20, len(token1Str))]+"..."),
		logger.String("price", price.String()),
		logger.Uint64("block", update.TxLT),
	)
}

// processGasUpdates processes gas updates from UnifiedWatcher
func (s *TONScanner) processGasUpdates() {
	defer s.wg.Done()

	if s.unifiedWatcher == nil {
		return
	}

	gasChan := s.unifiedWatcher.GetGasUpdates()

	for {
		select {
		case <-s.ctx.Done():
			return
		case gasUpdate, ok := <-gasChan:
			if !ok {
				return
			}
			s.handleGasUpdate(gasUpdate)
		}
	}
}

// handleGasUpdate processes gas update
func (s *TONScanner) handleGasUpdate(update *ton.GasUpdate) {
	if update == nil {
		return
	}

	gasUpdate := &TONGasUpdate{
		Token0:       update.Token0,
		Token1:       update.Token1,
		EstimatedGas: update.EstimatedGas.String(),
		GasBudget:    update.GasBudget.String(),
		ResolverName: update.ResolverName,
		Timestamp:    update.Timestamp,
	}

	select {
	case s.gasUpdates <- gasUpdate:
		s.gasUpdateCount.Add(1)
	default:
	}

	logger.Debug("TON gas update processed",
		logger.String("resolver", update.ResolverName),
		logger.String("gas", update.EstimatedGas.String()),
	)
}

// processBlockWatcherUpdates processes updates from BlockWatcher (fallback)
func (s *TONScanner) processBlockWatcherUpdates() {
	defer s.wg.Done()

	updatesChan := s.blockWatcher.GetUpdates()

	for {
		select {
		case <-s.ctx.Done():
			return
		case update, ok := <-updatesChan:
			if !ok {
				logger.Warn("BlockWatcher updates channel closed")
				return
			}
			s.handleBlockUpdate(update)
		}
	}
}

// handleBlockUpdate converts BlockWatcher update to unified PriceUpdate
func (s *TONScanner) handleBlockUpdate(update *ton.PoolUpdate) {
	if update == nil || update.Reserve0 == nil || update.Reserve1 == nil {
		return
	}

	// Use real LiteClient reserves only - no fallback
	reserve0 := decimal.NewFromBigInt(update.Reserve0, 0)
	reserve1 := decimal.NewFromBigInt(update.Reserve1, 0)

	if reserve0.IsZero() {
		return
	}

	price := reserve1.Div(reserve0)
	poolKey := update.Pool.String()

	// Update registry
	s.poolRegistryMu.Lock()
	s.poolRegistry[poolKey] = &PoolRegistryEntry{
		Address:   update.Pool,
		Token0:    update.Token0,
		Token1:    update.Token1,
		Reserve0:  reserve0,
		Reserve1:  reserve1,
		Price:     price,
		DEX:       update.DEX,
		LastLT:    update.TxLT,
		UpdatedAt: update.Timestamp,
	}
	s.poolRegistryMu.Unlock()

	// Convert to unified PriceUpdate with normalized TON addresses
	token0Str := ""
	token1Str := ""
	if update.Token0 != nil {
		token0Str = normalizeTONNativeAddr(update.Token0.String())
	}
	if update.Token1 != nil {
		token1Str = normalizeTONNativeAddr(update.Token1.String())
	}

	// Use pool to reduce GC pressure
	priceUpdate := priceUpdatePool.Get().(*PriceUpdate)
	priceUpdate.Chain = "ton"
	priceUpdate.DEX = update.DEX
	priceUpdate.Pool = update.Pool.String()
	priceUpdate.Token0 = token0Str
	priceUpdate.Token1 = token1Str
	priceUpdate.Price = price
	priceUpdate.Timestamp = update.Timestamp
	priceUpdate.BlockNum = update.TxLT

	// Send update (non-blocking)
	select {
	case s.updates <- priceUpdate:
		s.updateCount.Add(1)
		s.lastUpdate.Store(time.Now())
	default:
		// Channel full - return to pool, try drain oldest
		priceUpdatePool.Put(priceUpdate)
		select {
		case old := <-s.updates:
			priceUpdatePool.Put(old)
		default:
		}
	}
}

// RegisterPool registers a single pool for monitoring
func (s *TONScanner) RegisterPool(poolAddr string, token0, token1 string, dex string) error {
	pool, err := address.ParseAddr(poolAddr)
	if err != nil {
		return err
	}

	var t0, t1 *address.Address
	if token0 != "" {
		parsed, parseErr := address.ParseAddr(token0)
		if parseErr != nil {
			logger.Warn("Failed to parse token0 address in RegisterPool",
				logger.String("token0", token0),
				logger.Err(parseErr),
			)
		} else {
			t0 = parsed
		}
	}
	if token1 != "" {
		parsed, parseErr := address.ParseAddr(token1)
		if parseErr != nil {
			logger.Warn("Failed to parse token1 address in RegisterPool",
				logger.String("token1", token1),
				logger.Err(parseErr),
			)
		} else {
			t1 = parsed
		}
	}

	if s.unifiedWatcher != nil {
		s.unifiedWatcher.RegisterPools([]*ton.UnifiedPool{{
			Address: pool,
			Token0:  t0,
			Token1:  t1,
			DEX:     dex,
			Version: detectPoolVersion(dex),
		}})
	} else if s.blockWatcher != nil {
		s.blockWatcher.RegisterPool(pool, t0, t1, dex)
	}

	return nil
}

// detectPoolVersion detects pool version from DEX name
func detectPoolVersion(dex string) int {
	if len(dex) >= 2 {
		suffix := dex[len(dex)-2:]
		switch suffix {
		case "v2", "V2":
			return 2
		case "v3", "V3":
			return 3
		case "v4", "V4":
			return 4
		}
	}
	return 1
}

// RegisterPoolsFromAPI registers all pools from DeDust/STON.fi API data
func (s *TONScanner) RegisterPoolsFromAPI(pools []PoolAPIData) {
	var watchedPools []*ton.WatchedPool
	var unifiedPools []*ton.UnifiedPool

	for _, p := range pools {
		pool, err := address.ParseAddr(p.Address)
		if err != nil {
			logger.Debug("Failed to parse pool address in RegisterPoolsFromAPI",
				logger.String("address", p.Address),
				logger.Err(err),
			)
			continue
		}

		var t0, t1 *address.Address
		if p.Token0 != "" {
			parsed, parseErr := address.ParseAddr(p.Token0)
			if parseErr != nil {
				logger.Debug("Failed to parse token0 address in RegisterPoolsFromAPI",
					logger.String("token0", p.Token0),
					logger.Err(parseErr),
				)
			} else {
				t0 = parsed
			}
		}
		if p.Token1 != "" {
			parsed, parseErr := address.ParseAddr(p.Token1)
			if parseErr != nil {
				logger.Debug("Failed to parse token1 address in RegisterPoolsFromAPI",
					logger.String("token1", p.Token1),
					logger.Err(parseErr),
				)
			} else {
				t1 = parsed
			}
		}

		watchedPools = append(watchedPools, &ton.WatchedPool{
			Address: pool,
			Token0:  t0,
			Token1:  t1,
			DEX:     p.DEX,
		})

		unifiedPools = append(unifiedPools, &ton.UnifiedPool{
			Address: pool,
			Token0:  t0,
			Token1:  t1,
			DEX:     p.DEX,
			Version: detectPoolVersion(p.DEX),
		})
	}

	if s.unifiedWatcher != nil {
		s.unifiedWatcher.RegisterPools(unifiedPools)
	} else if s.blockWatcher != nil {
		s.blockWatcher.RegisterPools(watchedPools)
	}

	logger.Info("Pools registered from API",
		logger.Int("count", len(watchedPools)),
	)
}

// PoolAPIData represents pool data from API
type PoolAPIData struct {
	Address string
	Token0  string
	Token1  string
	DEX     string
}

// SetDedustPoolsFromAPI sets DeDust pools from API response
func (s *TONScanner) SetDedustPoolsFromAPI(pools []DedustPoolData) {
	var poolInfos []*ton.WatchedPool
	var unifiedPools []*ton.UnifiedPool

	for _, p := range pools {
		pool, err := address.ParseAddr(p.Address)
		if err != nil {
			logger.Debug("Failed to parse dedust pool address",
				logger.String("address", p.Address),
				logger.Err(err),
			)
			continue
		}

		var t0, t1 *address.Address
		if p.Token0Address != "" {
			parsed, parseErr := address.ParseAddr(p.Token0Address)
			if parseErr != nil {
				logger.Debug("Failed to parse dedust token0 address",
					logger.String("token0", p.Token0Address),
					logger.Err(parseErr),
				)
			} else {
				t0 = parsed
			}
		}
		if p.Token1Address != "" {
			parsed, parseErr := address.ParseAddr(p.Token1Address)
			if parseErr != nil {
				logger.Debug("Failed to parse dedust token1 address",
					logger.String("token1", p.Token1Address),
					logger.Err(parseErr),
				)
			} else {
				t1 = parsed
			}
		}

		poolInfos = append(poolInfos, &ton.WatchedPool{
			Address: pool,
			Token0:  t0,
			Token1:  t1,
			DEX:     "dedust",
		})

		unifiedPools = append(unifiedPools, &ton.UnifiedPool{
			Address: pool,
			Token0:  t0,
			Token1:  t1,
			DEX:     "dedust",
			Version: 1,
		})

		// Also store initial data in registry
		s.poolRegistryMu.Lock()
		s.poolRegistry[p.Address] = &PoolRegistryEntry{
			Address:   pool,
			Token0:    t0,
			Token1:    t1,
			Reserve0:  p.Reserve0,
			Reserve1:  p.Reserve1,
			Price:     p.Price,
			DEX:       "dedust",
			UpdatedAt: time.Now(),
		}
		s.poolRegistryMu.Unlock()
	}

	if s.unifiedWatcher != nil {
		s.unifiedWatcher.RegisterPools(unifiedPools)
	} else if s.blockWatcher != nil {
		s.blockWatcher.RegisterPools(poolInfos)
	}

	logger.Info("DeDust pools registered for real-time monitoring",
		logger.Int("count", len(poolInfos)),
	)
}

// DedustPoolData represents DeDust pool data
type DedustPoolData struct {
	Address       string
	Token0Address string
	Token1Address string
	Reserve0      decimal.Decimal
	Reserve1      decimal.Decimal
	Price         decimal.Decimal
}

// SetSTONfiPoolsFromAPI sets STON.fi pools from API response
func (s *TONScanner) SetSTONfiPoolsFromAPI(pools []STONfiPoolData) {
	var poolInfos []*ton.WatchedPool
	var unifiedPools []*ton.UnifiedPool

	for _, p := range pools {
		pool, err := address.ParseAddr(p.Address)
		if err != nil {
			logger.Debug("Failed to parse stonfi pool address",
				logger.String("address", p.Address),
				logger.Err(err),
			)
			continue
		}

		var t0, t1 *address.Address
		if p.Token0Address != "" {
			parsed, parseErr := address.ParseAddr(p.Token0Address)
			if parseErr != nil {
				logger.Debug("Failed to parse stonfi token0 address",
					logger.String("token0", p.Token0Address),
					logger.Err(parseErr),
				)
			} else {
				t0 = parsed
			}
		}
		if p.Token1Address != "" {
			parsed, parseErr := address.ParseAddr(p.Token1Address)
			if parseErr != nil {
				logger.Debug("Failed to parse stonfi token1 address",
					logger.String("token1", p.Token1Address),
					logger.Err(parseErr),
				)
			} else {
				t1 = parsed
			}
		}

		// Detect version from pool data or default to v1
		version := 1
		if p.Version > 0 {
			version = p.Version
		}

		dexName := "stonfi"
		if version == 2 {
			dexName = "stonfi_v2"
		}

		poolInfos = append(poolInfos, &ton.WatchedPool{
			Address: pool,
			Token0:  t0,
			Token1:  t1,
			DEX:     dexName,
		})

		unifiedPools = append(unifiedPools, &ton.UnifiedPool{
			Address: pool,
			Token0:  t0,
			Token1:  t1,
			DEX:     dexName,
			Version: version,
		})

		// Also store initial data in registry
		s.poolRegistryMu.Lock()
		s.poolRegistry[p.Address] = &PoolRegistryEntry{
			Address:   pool,
			Token0:    t0,
			Token1:    t1,
			Reserve0:  p.Reserve0,
			Reserve1:  p.Reserve1,
			Price:     p.Price,
			DEX:       dexName,
			Version:   version,
			UpdatedAt: time.Now(),
		}
		s.poolRegistryMu.Unlock()
	}

	if s.unifiedWatcher != nil {
		s.unifiedWatcher.RegisterPools(unifiedPools)
	} else if s.blockWatcher != nil {
		s.blockWatcher.RegisterPools(poolInfos)
	}

	logger.Info("STON.fi pools registered for real-time monitoring",
		logger.Int("count", len(poolInfos)),
	)
}

// STONfiPoolData represents STON.fi pool data
type STONfiPoolData struct {
	Address       string
	Token0Address string
	Token1Address string
	Reserve0      decimal.Decimal
	Reserve1      decimal.Decimal
	Price         decimal.Decimal
	Version       int // 1 or 2
}

// Stop stops the scanner
func (s *TONScanner) Stop() {
	if !s.running.CompareAndSwap(true, false) {
		return
	}

	s.cancel()

	// Stop UnifiedWatcher
	if s.unifiedWatcher != nil {
		s.unifiedWatcher.Stop()
	}

	// Stop BlockWatcher
	if s.blockWatcher != nil {
		s.blockWatcher.Stop()
	}

	s.wg.Wait()
	close(s.updates)
	close(s.gasUpdates)

	logger.Info("TON scanner stopped")
}

// GetUpdates returns the channel for price updates
func (s *TONScanner) GetUpdates() <-chan *PriceUpdate {
	return s.updates
}

// GetGasUpdates returns the channel for gas updates
func (s *TONScanner) GetGasUpdates() <-chan *TONGasUpdate {
	return s.gasUpdates
}

// GetStats returns scanner statistics
func (s *TONScanner) GetStats() map[string]interface{} {
	lastUpdate, _ := s.lastUpdate.Load().(time.Time)

	stats := map[string]interface{}{
		"running":          s.running.Load(),
		"update_count":     s.updateCount.Load(),
		"gas_update_count": s.gasUpdateCount.Load(),
		"error_count":      s.errorCount.Load(),
		"last_update":      lastUpdate,
	}

	s.poolRegistryMu.RLock()
	stats["pools_registered"] = len(s.poolRegistry)
	s.poolRegistryMu.RUnlock()

	if s.unifiedWatcher != nil {
		stats["unified_watcher"] = s.unifiedWatcher.GetStats()
	}

	if s.blockWatcher != nil {
		stats["block_watcher"] = s.blockWatcher.GetStats()
	}

	return stats
}

// GetPoolPrice returns the cached price for a pool
func (s *TONScanner) GetPoolPrice(pool *address.Address) decimal.Decimal {
	s.poolRegistryMu.RLock()
	defer s.poolRegistryMu.RUnlock()

	entry, ok := s.poolRegistry[pool.String()]
	if !ok {
		return decimal.Zero
	}
	return entry.Price
}

// GetPoolReserves returns the cached reserves for a pool
func (s *TONScanner) GetPoolReserves(pool *address.Address) (decimal.Decimal, decimal.Decimal) {
	s.poolRegistryMu.RLock()
	defer s.poolRegistryMu.RUnlock()

	entry, ok := s.poolRegistry[pool.String()]
	if !ok {
		return decimal.Zero, decimal.Zero
	}
	return entry.Reserve0, entry.Reserve1
}

// GetRegisteredPoolCount returns number of registered pools
func (s *TONScanner) GetRegisteredPoolCount() int {
	if s.unifiedWatcher != nil {
		return s.unifiedWatcher.GetPoolCount()
	}
	if s.blockWatcher != nil {
		return s.blockWatcher.GetPoolCount()
	}
	return 0
}

// GetBestQuote returns best quote from Omniston aggregator
func (s *TONScanner) GetBestQuote(ctx context.Context, token0, token1 string, amount *big.Int) (*ton.QuoteUpdate, error) {
	if s.unifiedWatcher != nil {
		return s.unifiedWatcher.GetBestQuote(ctx, token0, token1, amount)
	}
	return nil, nil
}

// GetGasEstimate returns gas estimate from Omniston
func (s *TONScanner) GetGasEstimate(ctx context.Context, token0, token1 string, amount *big.Int) (decimal.Decimal, error) {
	if s.unifiedWatcher != nil {
		return s.unifiedWatcher.GetGasEstimate(ctx, token0, token1, amount)
	}
	return decimal.Zero, nil
}

// Legacy methods for compatibility

// SetSTONfiPools sets STON.fi pools (legacy - converts to new format)
func (s *TONScanner) SetSTONfiPools(pools []*address.Address) {
	var poolInfos []*ton.WatchedPool
	var unifiedPools []*ton.UnifiedPool

	for _, pool := range pools {
		poolInfos = append(poolInfos, &ton.WatchedPool{
			Address: pool,
			DEX:     "stonfi",
		})
		unifiedPools = append(unifiedPools, &ton.UnifiedPool{
			Address: pool,
			DEX:     "stonfi",
			Version: 1,
		})
	}

	if s.unifiedWatcher != nil {
		s.unifiedWatcher.RegisterPools(unifiedPools)
	} else if s.blockWatcher != nil {
		s.blockWatcher.RegisterPools(poolInfos)
	}
	logger.Info("TONScanner: STON.fi pools set", logger.Int("count", len(pools)))
}

// SetDedustPools sets DeDust pools (legacy - converts to new format)
func (s *TONScanner) SetDedustPools(pools []*address.Address) {
	var poolInfos []*ton.WatchedPool
	var unifiedPools []*ton.UnifiedPool

	for _, pool := range pools {
		poolInfos = append(poolInfos, &ton.WatchedPool{
			Address: pool,
			DEX:     "dedust",
		})
		unifiedPools = append(unifiedPools, &ton.UnifiedPool{
			Address: pool,
			DEX:     "dedust",
			Version: 1,
		})
	}

	if s.unifiedWatcher != nil {
		s.unifiedWatcher.RegisterPools(unifiedPools)
	} else if s.blockWatcher != nil {
		s.blockWatcher.RegisterPools(poolInfos)
	}
	logger.Info("TONScanner: DeDust pools set", logger.Int("count", len(pools)))
}

// AddPoolsFromAddresses adds pools from string addresses (legacy)
func (s *TONScanner) AddPoolsFromAddresses(stonfiAddrs, dedustAddrs []string) {
	var poolInfos []*ton.WatchedPool
	var unifiedPools []*ton.UnifiedPool

	for _, addrStr := range stonfiAddrs {
		pool, err := address.ParseAddr(addrStr)
		if err != nil {
			continue
		}
		poolInfos = append(poolInfos, &ton.WatchedPool{
			Address: pool,
			DEX:     "stonfi",
		})
		unifiedPools = append(unifiedPools, &ton.UnifiedPool{
			Address: pool,
			DEX:     "stonfi",
			Version: 1,
		})
	}

	for _, addrStr := range dedustAddrs {
		pool, err := address.ParseAddr(addrStr)
		if err != nil {
			continue
		}
		poolInfos = append(poolInfos, &ton.WatchedPool{
			Address: pool,
			DEX:     "dedust",
		})
		unifiedPools = append(unifiedPools, &ton.UnifiedPool{
			Address: pool,
			DEX:     "dedust",
			Version: 1,
		})
	}

	if s.unifiedWatcher != nil {
		s.unifiedWatcher.RegisterPools(unifiedPools)
	} else if s.blockWatcher != nil {
		s.blockWatcher.RegisterPools(poolInfos)
	}

	logger.Info("TONScanner: pools added",
		logger.Int("stonfi", len(stonfiAddrs)),
		logger.Int("dedust", len(dedustAddrs)),
	)
}

// GetBlockWatcherStats returns BlockWatcher statistics (legacy)
func (s *TONScanner) GetBlockWatcherStats() map[string]interface{} {
	if s.unifiedWatcher != nil {
		return s.unifiedWatcher.GetStats()
	}
	if s.blockWatcher == nil {
		return nil
	}
	return s.blockWatcher.GetStats()
}

// Helper to convert big.Int reserves to decimal for external callers
func ReservesToDecimal(r0, r1 *big.Int) (decimal.Decimal, decimal.Decimal) {
	return decimal.NewFromBigInt(r0, 0), decimal.NewFromBigInt(r1, 0)
}

// min returns minimum of two ints
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// RecordArbitrageOpportunity records that an arbitrage opportunity was found for a pool
// This boosts the pool's priority score for SSE monitoring via AdaptivePoolSelector
func (s *TONScanner) RecordArbitrageOpportunity(
	poolAddr *address.Address,
	token0, token1 *address.Address,
	dex string,
	profitPercent float64,
) {
	if s.unifiedWatcher != nil {
		s.unifiedWatcher.RecordArbitrageOpportunity(poolAddr, token0, token1, dex, profitPercent)
	}
}

// GetTopArbitragePools returns pools with highest arbitrage activity
func (s *TONScanner) GetTopArbitragePools(n int) []*ton.PoolScore {
	if s.unifiedWatcher != nil {
		return s.unifiedWatcher.GetTopArbitragePools(n)
	}
	return nil
}

// GetPoolSelectorStats returns adaptive pool selector statistics
func (s *TONScanner) GetPoolSelectorStats() map[string]interface{} {
	if s.unifiedWatcher != nil {
		return s.unifiedWatcher.GetPoolSelectorStats()
	}
	return nil
}
