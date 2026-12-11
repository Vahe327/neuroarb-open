package memory

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"neuroarb/pkg/logger"
)

// ShortTermMemory provides fast in-memory storage with TTL
// Uses sync.Map for lock-free concurrent access
// Default TTL: 30 minutes
type ShortTermMemory struct {
	// Storage maps
	prices      sync.Map // key -> *PriceMemory
	trades      sync.Map // key -> *TradeMemory
	arbitrages  sync.Map // key -> *ArbitrageMemory
	nodes       sync.Map // nodeID -> *NodeMemory
	connections sync.Map // connID -> *ConnectionMemory

	// TTL tracking
	priceTTL sync.Map // key -> expireTime
	tradeTTL sync.Map // key -> expireTime
	arbTTL   sync.Map // key -> expireTime
	nodeTTL  sync.Map // key -> expireTime
	connTTL  sync.Map // key -> expireTime

	// Default TTL
	defaultTTL time.Duration

	// Config (for limit enforcement)
	config *ShortTermConfig

	// Statistics
	priceCount atomic.Int64
	tradeCount atomic.Int64
	arbCount   atomic.Int64
	nodeCount  atomic.Int64
	connCount  atomic.Int64
	evictions  atomic.Int64

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// ShortTermConfig holds short-term memory configuration
type ShortTermConfig struct {
	DefaultTTL      time.Duration `json:"default_ttl"`
	CleanupInterval time.Duration `json:"cleanup_interval"`
	MaxPrices       int64         `json:"max_prices"`
	MaxTrades       int64         `json:"max_trades"`
	MaxArbitrages   int64         `json:"max_arbitrages"`
}

// DefaultShortTermConfig returns default configuration
// OPTIMIZED: Reduced limits to minimize RAM usage while keeping enough for arbitrage
func DefaultShortTermConfig() *ShortTermConfig {
	return &ShortTermConfig{
		DefaultTTL:      15 * time.Minute, // Reduced from 30min - stale data not useful
		CleanupInterval: 30 * time.Second, // More frequent cleanup
		MaxPrices:       50000,            // Reduced from 1M - only need recent prices
		MaxTrades:       10000,            // Reduced from 100K
		MaxArbitrages:   5000,             // Reduced from 50K
	}
}

// NewShortTermMemory creates a new short-term memory store
func NewShortTermMemory(config *ShortTermConfig) *ShortTermMemory {
	if config == nil {
		config = DefaultShortTermConfig()
	}

	stm := &ShortTermMemory{
		defaultTTL: config.DefaultTTL,
		config:     config,
	}

	return stm
}

// Start begins background cleanup
func (stm *ShortTermMemory) Start(ctx context.Context) {
	stm.ctx, stm.cancel = context.WithCancel(ctx)

	stm.wg.Add(1)
	go stm.cleanupLoop()

	logger.Info("Short-term memory started",
		logger.String("ttl", stm.defaultTTL.String()),
	)
}

// Stop stops background cleanup
func (stm *ShortTermMemory) Stop() {
	if stm.cancel != nil {
		stm.cancel()
	}
	stm.wg.Wait()

	logger.Info("Short-term memory stopped",
		logger.Int64("prices", stm.priceCount.Load()),
		logger.Int64("trades", stm.tradeCount.Load()),
		logger.Int64("evictions", stm.evictions.Load()),
	)
}

// cleanupLoop removes expired entries
func (stm *ShortTermMemory) cleanupLoop() {
	defer stm.wg.Done()

	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-stm.ctx.Done():
			return
		case <-ticker.C:
			stm.cleanup()
		}
	}
}

// cleanup removes all expired entries
func (stm *ShortTermMemory) cleanup() {
	now := time.Now()
	evicted := int64(0)

	// Cleanup prices
	stm.priceTTL.Range(func(key, value interface{}) bool {
		expireTime, ok := value.(time.Time)
		if !ok {
			stm.priceTTL.Delete(key)
			return true
		}
		if now.After(expireTime) {
			stm.prices.Delete(key)
			stm.priceTTL.Delete(key)
			stm.priceCount.Add(-1)
			evicted++
		}
		return true
	})

	// Cleanup trades
	stm.tradeTTL.Range(func(key, value interface{}) bool {
		expireTime, ok := value.(time.Time)
		if !ok {
			stm.tradeTTL.Delete(key)
			return true
		}
		if now.After(expireTime) {
			stm.trades.Delete(key)
			stm.tradeTTL.Delete(key)
			stm.tradeCount.Add(-1)
			evicted++
		}
		return true
	})

	// Cleanup arbitrages
	stm.arbTTL.Range(func(key, value interface{}) bool {
		expireTime, ok := value.(time.Time)
		if !ok {
			stm.arbTTL.Delete(key)
			return true
		}
		if now.After(expireTime) {
			stm.arbitrages.Delete(key)
			stm.arbTTL.Delete(key)
			stm.arbCount.Add(-1)
			evicted++
		}
		return true
	})

	// Cleanup nodes
	stm.nodeTTL.Range(func(key, value interface{}) bool {
		expireTime, ok := value.(time.Time)
		if !ok {
			stm.nodeTTL.Delete(key)
			return true
		}
		if now.After(expireTime) {
			stm.nodes.Delete(key)
			stm.nodeTTL.Delete(key)
			stm.nodeCount.Add(-1)
			evicted++
		}
		return true
	})

	// Cleanup connections
	stm.connTTL.Range(func(key, value interface{}) bool {
		expireTime, ok := value.(time.Time)
		if !ok {
			stm.connTTL.Delete(key)
			return true
		}
		if now.After(expireTime) {
			stm.connections.Delete(key)
			stm.connTTL.Delete(key)
			stm.connCount.Add(-1)
			evicted++
		}
		return true
	})

	if evicted > 0 {
		stm.evictions.Add(evicted)
		logger.Debug("Short-term memory cleanup",
			logger.Int64("evicted", evicted),
		)
	}
}

// Price Memory

// StorePrice stores a price with TTL
func (stm *ShortTermMemory) StorePrice(key string, price *PriceMemory) {
	stm.StorePriceWithTTL(key, price, stm.defaultTTL)
}

// StorePriceWithTTL stores a price with custom TTL
// only increment counter for genuinely new keys to prevent drift
// enforce MaxPrices limit
func (stm *ShortTermMemory) StorePriceWithTTL(key string, price *PriceMemory, ttl time.Duration) {
	_, existed := stm.prices.LoadOrStore(key, price)
	if existed {
		stm.prices.Store(key, price) // overwrite with new value
	} else {
		// reject if at capacity (only for new keys)
		if stm.config != nil && stm.config.MaxPrices > 0 && stm.priceCount.Load() >= stm.config.MaxPrices {
			stm.prices.Delete(key) // undo the LoadOrStore
			stm.evictions.Add(1)
			return
		}
		stm.priceCount.Add(1)
	}
	stm.priceTTL.Store(key, time.Now().Add(ttl))
}

// GetPrice retrieves a price
func (stm *ShortTermMemory) GetPrice(key string) *PriceMemory {
	if value, ok := stm.prices.Load(key); ok {
		if pm, ok := value.(*PriceMemory); ok {
			return pm
		}
	}
	return nil
}

// GetAllPrices returns all prices (for consolidation)
func (stm *ShortTermMemory) GetAllPrices() []*PriceMemory {
	var prices []*PriceMemory
	stm.prices.Range(func(key, value interface{}) bool {
		if pm, ok := value.(*PriceMemory); ok {
			prices = append(prices, pm)
		}
		return true
	})
	return prices
}

// Trade Memory

// StoreTrade stores a trade with TTL
func (stm *ShortTermMemory) StoreTrade(key string, trade *TradeMemory) {
	stm.StoreTradeWithTTL(key, trade, stm.defaultTTL)
}

// StoreTradeWithTTL stores a trade with custom TTL
// only increment counter for genuinely new keys to prevent drift
// enforce MaxTrades limit
func (stm *ShortTermMemory) StoreTradeWithTTL(key string, trade *TradeMemory, ttl time.Duration) {
	_, existed := stm.trades.LoadOrStore(key, trade)
	if existed {
		stm.trades.Store(key, trade)
	} else {
		if stm.config != nil && stm.config.MaxTrades > 0 && stm.tradeCount.Load() >= stm.config.MaxTrades {
			stm.trades.Delete(key)
			stm.evictions.Add(1)
			return
		}
		stm.tradeCount.Add(1)
	}
	stm.tradeTTL.Store(key, time.Now().Add(ttl))
}

// GetTrade retrieves a trade
func (stm *ShortTermMemory) GetTrade(key string) *TradeMemory {
	if value, ok := stm.trades.Load(key); ok {
		if tm, ok := value.(*TradeMemory); ok {
			return tm
		}
	}
	return nil
}

// GetRecentTrades returns trades from the last N minutes
func (stm *ShortTermMemory) GetRecentTrades(minutes int) []*TradeMemory {
	cutoff := time.Now().Add(-time.Duration(minutes) * time.Minute)
	var trades []*TradeMemory

	stm.trades.Range(func(key, value interface{}) bool {
		trade, ok := value.(*TradeMemory)
		if !ok {
			return true
		}
		if trade.Timestamp.After(cutoff) {
			trades = append(trades, trade)
		}
		return true
	})

	return trades
}

// Arbitrage Memory

// StoreArbitrage stores an arbitrage opportunity with TTL
func (stm *ShortTermMemory) StoreArbitrage(key string, arb *ArbitrageMemory) {
	stm.StoreArbitrageWithTTL(key, arb, stm.defaultTTL)
}

// StoreArbitrageWithTTL stores an arbitrage with custom TTL
// only increment counter for genuinely new keys to prevent drift
// enforce MaxArbitrages limit
func (stm *ShortTermMemory) StoreArbitrageWithTTL(key string, arb *ArbitrageMemory, ttl time.Duration) {
	_, existed := stm.arbitrages.LoadOrStore(key, arb)
	if existed {
		stm.arbitrages.Store(key, arb)
	} else {
		if stm.config != nil && stm.config.MaxArbitrages > 0 && stm.arbCount.Load() >= stm.config.MaxArbitrages {
			stm.arbitrages.Delete(key)
			stm.evictions.Add(1)
			return
		}
		stm.arbCount.Add(1)
	}
	stm.arbTTL.Store(key, time.Now().Add(ttl))
}

// GetArbitrage retrieves an arbitrage
func (stm *ShortTermMemory) GetArbitrage(key string) *ArbitrageMemory {
	if value, ok := stm.arbitrages.Load(key); ok {
		if am, ok := value.(*ArbitrageMemory); ok {
			return am
		}
	}
	return nil
}

// GetAllArbitrages returns all arbitrages (for consolidation)
func (stm *ShortTermMemory) GetAllArbitrages() []*ArbitrageMemory {
	var arbs []*ArbitrageMemory
	stm.arbitrages.Range(func(key, value interface{}) bool {
		if am, ok := value.(*ArbitrageMemory); ok {
			arbs = append(arbs, am)
		}
		return true
	})
	return arbs
}

// Node Memory

// StoreNode stores node state with TTL
func (stm *ShortTermMemory) StoreNode(nodeID string, node *NodeMemory) {
	stm.StoreNodeWithTTL(nodeID, node, stm.defaultTTL)
}

// StoreNodeWithTTL stores node state with custom TTL
// only increment counter for genuinely new keys to prevent drift
func (stm *ShortTermMemory) StoreNodeWithTTL(nodeID string, node *NodeMemory, ttl time.Duration) {
	_, existed := stm.nodes.LoadOrStore(nodeID, node)
	if existed {
		stm.nodes.Store(nodeID, node)
	} else {
		stm.nodeCount.Add(1)
	}
	stm.nodeTTL.Store(nodeID, time.Now().Add(ttl))
}

// GetNode retrieves node state
func (stm *ShortTermMemory) GetNode(nodeID string) *NodeMemory {
	if value, ok := stm.nodes.Load(nodeID); ok {
		if nm, ok := value.(*NodeMemory); ok {
			return nm
		}
	}
	return nil
}

// Connection Memory

// StoreConnection stores connection state with TTL
func (stm *ShortTermMemory) StoreConnection(connID string, conn *ConnectionMemory) {
	stm.StoreConnectionWithTTL(connID, conn, stm.defaultTTL)
}

// StoreConnectionWithTTL stores connection state with custom TTL
// only increment counter for genuinely new keys to prevent drift
func (stm *ShortTermMemory) StoreConnectionWithTTL(connID string, conn *ConnectionMemory, ttl time.Duration) {
	_, existed := stm.connections.LoadOrStore(connID, conn)
	if existed {
		stm.connections.Store(connID, conn)
	} else {
		stm.connCount.Add(1)
	}
	stm.connTTL.Store(connID, time.Now().Add(ttl))
}

// GetConnection retrieves connection state
func (stm *ShortTermMemory) GetConnection(connID string) *ConnectionMemory {
	if value, ok := stm.connections.Load(connID); ok {
		if cm, ok := value.(*ConnectionMemory); ok {
			return cm
		}
	}
	return nil
}

// Generic Operations

// StoreWithTTL stores any value with TTL (type-safe wrappers preferred)
func (stm *ShortTermMemory) StoreWithTTL(key string, value interface{}, ttl time.Duration) {
	switch v := value.(type) {
	case *PriceMemory:
		stm.StorePriceWithTTL(key, v, ttl)
	case *TradeMemory:
		stm.StoreTradeWithTTL(key, v, ttl)
	case *ArbitrageMemory:
		stm.StoreArbitrageWithTTL(key, v, ttl)
	case *NodeMemory:
		stm.StoreNodeWithTTL(key, v, ttl)
	case *ConnectionMemory:
		stm.StoreConnectionWithTTL(key, v, ttl)
	}
}

// Delete removes an entry
func (stm *ShortTermMemory) Delete(key string) {
	stm.prices.Delete(key)
	stm.priceTTL.Delete(key)
	stm.trades.Delete(key)
	stm.tradeTTL.Delete(key)
	stm.arbitrages.Delete(key)
	stm.arbTTL.Delete(key)
	stm.nodes.Delete(key)
	stm.nodeTTL.Delete(key)
	stm.connections.Delete(key)
	stm.connTTL.Delete(key)
}

// Clear removes all entries
func (stm *ShortTermMemory) Clear() {
	// Clear all maps
	stm.prices = sync.Map{}
	stm.priceTTL = sync.Map{}
	stm.trades = sync.Map{}
	stm.tradeTTL = sync.Map{}
	stm.arbitrages = sync.Map{}
	stm.arbTTL = sync.Map{}
	stm.nodes = sync.Map{}
	stm.nodeTTL = sync.Map{}
	stm.connections = sync.Map{}
	stm.connTTL = sync.Map{}

	// Reset counters
	stm.priceCount.Store(0)
	stm.tradeCount.Store(0)
	stm.arbCount.Store(0)
	stm.nodeCount.Store(0)
	stm.connCount.Store(0)

	logger.Info("Short-term memory cleared")
}

// GetStats returns memory statistics
func (stm *ShortTermMemory) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"prices":      stm.priceCount.Load(),
		"trades":      stm.tradeCount.Load(),
		"arbitrages":  stm.arbCount.Load(),
		"nodes":       stm.nodeCount.Load(),
		"connections": stm.connCount.Load(),
		"evictions":   stm.evictions.Load(),
		"ttl":         stm.defaultTTL.String(),
	}
}

// GetExpiredPrices returns prices older than specified duration
func (stm *ShortTermMemory) GetExpiredPrices(olderThan time.Duration) []*PriceMemory {
	cutoff := time.Now().Add(-olderThan)
	var expired []*PriceMemory

	stm.prices.Range(func(key, value interface{}) bool {
		price, ok := value.(*PriceMemory)
		if !ok {
			return true
		}
		if price.Timestamp.Before(cutoff) {
			expired = append(expired, price)
		}
		return true
	})

	return expired
}

// GetExpiredTrades returns trades older than specified duration
func (stm *ShortTermMemory) GetExpiredTrades(olderThan time.Duration) []*TradeMemory {
	cutoff := time.Now().Add(-olderThan)
	var expired []*TradeMemory

	stm.trades.Range(func(key, value interface{}) bool {
		trade, ok := value.(*TradeMemory)
		if !ok {
			return true
		}
		if trade.Timestamp.Before(cutoff) {
			expired = append(expired, trade)
		}
		return true
	})

	return expired
}

// GetExpiredArbitrages returns arbitrages older than specified duration
func (stm *ShortTermMemory) GetExpiredArbitrages(olderThan time.Duration) []*ArbitrageMemory {
	cutoff := time.Now().Add(-olderThan)
	var expired []*ArbitrageMemory

	stm.arbitrages.Range(func(key, value interface{}) bool {
		arb, ok := value.(*ArbitrageMemory)
		if !ok {
			return true
		}
		if arb.Timestamp.Before(cutoff) {
			expired = append(expired, arb)
		}
		return true
	})

	return expired
}
