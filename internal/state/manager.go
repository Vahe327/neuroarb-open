package state

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/common"
	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
)

// Helper functions for type conversion

// decimalFromFloat converts float64 to decimal.Decimal
func decimalFromFloat(f float64) decimal.Decimal {
	return decimal.NewFromFloat(f)
}

// toBigInt converts various types to *big.Int
func toBigInt(v interface{}) *big.Int {
	switch val := v.(type) {
	case *big.Int:
		return val
	case int64:
		return big.NewInt(val)
	case uint64:
		return new(big.Int).SetUint64(val)
	case int:
		return big.NewInt(int64(val))
	case string:
		bi := new(big.Int)
		bi.SetString(val, 10)
		return bi
	default:
		return big.NewInt(0)
	}
}

// StateManager is the central in-memory state store
type StateManager struct {
	prices   *PriceState
	reserves *ReservesState
	balances *BalancesState
	gas      *GasState

	redis       *redis.Client
	subscribers []chan StateUpdate
	subMu       sync.RWMutex

	// Price update throttle: only forward price updates every N ms per chain
	priceThrottleLast map[string]time.Time // chain → last forwarded time
	priceThrottleMu   sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // Track background goroutines

	// Chain connection state
	chainConnected map[string]bool
	chainConnMu    sync.RWMutex

	// Block tracking
	lastBlocks map[string]uint64
	blocksMu   sync.RWMutex

	// Wallet addresses
	walletAddresses map[string]string
	walletMu        sync.RWMutex

	// Trading state
	lastTradeTime time.Time
	tradeMu       sync.RWMutex
	emergencyMode bool
	emergencyMu   sync.RWMutex

	// Balance refresh channels
	balanceRefreshCh map[string]chan struct{}
	refreshMu        sync.RWMutex

	// Price change callback for brain learning
	onPriceChange   func(chain, dex, pair string, oldPrice, newPrice, changePercent decimal.Decimal)
	priceCallbackMu sync.RWMutex

	// Pool address index: maps "chain:dex:token0:token1" -> poolAddr
	poolAddressIndex map[string]string
	poolAddrMu       sync.RWMutex

	// Native token prices from CoinGecko (chain → price USD)
	// Written by scanner, read by execution loop for flash amount calculation.
	nativeTokenPrices sync.Map // string → decimal.Decimal

	// Token decimals cache: populated by SetReservesByTokens, read by detector.
	tokenDecimals sync.Map // key: "chain:tokenAddr" → value: uint8

	// Redis write-coalescing buffer: batches rapid updates into pipeline writes.
	// Same key overwrites → only latest value is flushed. Flushed every 500ms.
	redisBuf   map[string]redisBufEntry
	redisBufMu sync.Mutex
}

type redisBufEntry struct {
	Data []byte
	TTL  time.Duration
}

// StateUpdate represents a state update event
type StateUpdate struct {
	Type      UpdateType  `json:"type"`
	Chain     string      `json:"chain"`
	Key       string      `json:"key"`
	Data      interface{} `json:"data"`
	Timestamp time.Time   `json:"timestamp"`
}

// UpdateType represents the type of state update
type UpdateType string

const (
	UpdateTypePrice    UpdateType = "price"
	UpdateTypeReserves UpdateType = "reserves"
	UpdateTypeBalance  UpdateType = "balance"
	UpdateTypeGas      UpdateType = "gas"
	UpdateTypeHoneypot UpdateType = "honeypot"
)

// NewStateManager creates a new state manager
func NewStateManager(redisClient *redis.Client) *StateManager {
	ctx, cancel := context.WithCancel(context.Background())

	sm := &StateManager{
		prices:            NewPriceState(),
		reserves:          NewReservesState(),
		balances:          NewBalancesState(),
		gas:               NewGasState(),
		redis:             redisClient,
		subscribers:       make([]chan StateUpdate, 0),
		priceThrottleLast: make(map[string]time.Time),
		ctx:               ctx,
		cancel:            cancel,
		chainConnected:    make(map[string]bool),
		lastBlocks:        make(map[string]uint64),
		walletAddresses:   make(map[string]string),
		balanceRefreshCh:  make(map[string]chan struct{}),
		poolAddressIndex:  make(map[string]string, 50000),
		redisBuf:          make(map[string]redisBufEntry, 1024),
	}

	// Sync from Redis on startup (SYNCHRONOUSLY - must complete before returning)
	if redisClient != nil {
		sm.syncFromRedis() // No goroutine - wait for completion!
	}

	// Track cleanup goroutine in WaitGroup to prevent leak
	sm.wg.Add(1)
	go func() {
		defer sm.wg.Done()
		sm.cleanupLoop()
	}()

	// Redis write-coalescing flush loop (batches rapid updates into pipeline writes)
	if redisClient != nil {
		sm.wg.Add(1)
		go func() {
			defer sm.wg.Done()
			sm.redisFlushLoop()
		}()
	}

	logger.Info("State manager initialized")

	return sm
}

// SetPriceChangeCallback sets callback for price changes (for brain learning)
func (sm *StateManager) SetPriceChangeCallback(cb func(chain, dex, pair string, oldPrice, newPrice, changePercent decimal.Decimal)) {
	sm.priceCallbackMu.Lock()
	defer sm.priceCallbackMu.Unlock()
	sm.onPriceChange = cb
}

// cleanupLoop periodically cleans old data to prevent memory leaks
func (sm *StateManager) cleanupLoop() {
	// Cleanup interval from limits - TON generates 80K+ prices, must clean frequently
	ticker := time.NewTicker(limits.Get().Storage.Redis.CleanupInterval)
	defer ticker.Stop()

	// Max age for data - from limits for consistency
	// Stale prices = money loss in arbitrage!
	maxAge := limits.Get().State.MaxPriceAge

	for {
		select {
		case <-sm.ctx.Done():
			logger.Info("State manager cleanup loop stopped")
			return
		case <-ticker.C:
			// Clean old prices from memory
			pricesRemoved := sm.prices.CleanOld(maxAge)

			// Clean old reserves from memory
			reservesRemoved := sm.reserves.CleanOld(maxAge)

			// Redis cleanup not needed: TTL=10s auto-expires stale keys

			if pricesRemoved > 0 || reservesRemoved > 0 {
				// NOTE: Do NOT call runtime.GC() here. Forced GC causes CPU spikes
				// across ALL cores (Go GC is parallel, ignores GOMAXPROCS).
				// With GOMEMLIMIT=4GB, Go auto-increases GC near the limit.

				logger.Debug("State cleanup completed",
					logger.Int("prices_removed", pricesRemoved),
					logger.Int("reserves_removed", reservesRemoved),
					logger.Int("prices_active", sm.prices.Count()),
					logger.Int("reserves_active", sm.reserves.Count()),
				)
			}
		}
	}
}

// cleanStaleRedisData removes stale prices and reserves from Redis
func (sm *StateManager) cleanStaleRedisData(maxAge time.Duration) {
	if sm.redis == nil {
		return
	}

	ctx, cancel := context.WithTimeout(sm.ctx, 5*time.Second)
	defer cancel()

	// Clean stale prices (use SCAN instead of KEYS to avoid blocking Redis)
	var priceKeys []string
	iter := sm.redis.Scan(ctx, 0, "neuroarb:price:*", 100).Iterator()
	for iter.Next(ctx) {
		priceKeys = append(priceKeys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		return
	}

	var deleted int
	for _, key := range priceKeys {
		data, err := sm.redis.Get(ctx, key).Bytes()
		if err != nil {
			continue
		}

		var price Price
		if err := json.Unmarshal(data, &price); err != nil {
			// Invalid data, delete it
			sm.redis.Del(ctx, key)
			deleted++
			continue
		}

		if time.Since(price.Timestamp) > maxAge {
			sm.redis.Del(ctx, key)
			deleted++
		}
	}

	if deleted > 0 {
		logger.Debug("Cleaned stale Redis prices", logger.Int("deleted", deleted))
	}
}

// UpdatePrice updates a price in the state
func (sm *StateManager) UpdatePrice(chain, pair, dex string, price *Price) {
	// Get old price for change calculation (for brain learning)
	var oldPrice decimal.Decimal
	if oldPriceData, ok := sm.prices.Get(chain, pair, dex); ok && oldPriceData != nil {
		oldPrice = oldPriceData.Value
	}

	sm.prices.Set(chain, pair, dex, price)

	update := StateUpdate{
		Type:      UpdateTypePrice,
		Chain:     chain,
		Key:       pair + "_" + dex,
		Data:      price,
		Timestamp: time.Now(),
	}

	sm.notifySubscribers(update)
	sm.persistToRedis(update)

	// Notify price change callback for brain learning
	// Only if old price exists and is non-zero
	if !oldPrice.IsZero() && price != nil && !price.Value.IsZero() {
		// Calculate percentage change
		changePercent := price.Value.Sub(oldPrice).Div(oldPrice).Mul(decimal.NewFromInt(100))

		sm.priceCallbackMu.RLock()
		cb := sm.onPriceChange
		sm.priceCallbackMu.RUnlock()

		if cb != nil {
			// Don't block on callback - run async
			go func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Error("panic in onPriceChange callback",
							logger.Any("recover", r),
							logger.String("chain", chain),
							logger.String("pair", pair),
						)
					}
				}()
				cb(chain, dex, pair, oldPrice, price.Value, changePercent)
			}()
		}
	}
}

// UpdatePriceByTokens updates a price using token addresses to build pair key
func (sm *StateManager) UpdatePriceByTokens(chain, dex, token0, token1 string, price *Price) {
	pair := buildPairKey(token0, token1)
	sm.UpdatePrice(chain, pair, dex, price)
}

// GetPrice returns a price from the state
func (sm *StateManager) GetPrice(chain, pair, dex string) (*Price, bool) {
	return sm.prices.Get(chain, pair, dex)
}

// GetAllPricesForPair returns all prices for a pair from all DEXes
func (sm *StateManager) GetAllPricesForPair(chain, pair string) map[string]*Price {
	return sm.prices.GetAllForPair(chain, pair)
}

// MaxPriceAge returns the maximum age of a price before it's considered stale.
// Sourced from limits.Get().State.MaxPriceAge (default 1s).
// For arbitrage, stale prices = money loss!
func MaxPriceAge() time.Duration {
	return limits.Get().State.MaxPriceAge
}

// GetPriceFloat returns a price as float64 for detector compatibility.
// Deprecated: Use GetPrice() with decimal.Decimal for precision-sensitive code .
// It builds the pair key from token0 and token1 addresses.
// IMPORTANT: Rejects prices older than MaxPriceAge to prevent stale data usage.
func (sm *StateManager) GetPriceFloat(chain, dex, token0, token1 string) (float64, bool) {
	pair := buildPairKey(token0, token1)
	price, ok := sm.prices.Get(chain, pair, dex)
	if !ok || price == nil {
		return 0, false
	}

	// CRITICAL: Check price freshness - stale prices cause money loss!
	priceAge := time.Since(price.Timestamp)
	if priceAge > MaxPriceAge() {
		logger.Debug("Rejecting stale price",
			logger.String("chain", chain),
			logger.String("pair", pair),
			logger.String("dex", dex),
			logger.Duration("age", priceAge),
		)
		return 0, false
	}

	// Use InexactFloat64() to avoid precision warnings — callers accept float64 approximation.
	// For precision-sensitive code, use GetPriceDecimal() instead.
	return price.Value.InexactFloat64(), true
}

// GetPriceDecimal returns a price as decimal.Decimal for precision-sensitive code.
// It builds the pair key from token0 and token1 addresses.
// IMPORTANT: Rejects prices older than MaxPriceAge to prevent stale data usage.
func (sm *StateManager) GetPriceDecimal(chain, dex, token0, token1 string) (decimal.Decimal, bool) {
	pair := buildPairKey(token0, token1)
	price, ok := sm.prices.Get(chain, pair, dex)
	if !ok || price == nil {
		return decimal.Zero, false
	}

	// CRITICAL: Check price freshness - stale prices cause money loss!
	priceAge := time.Since(price.Timestamp)
	if priceAge > MaxPriceAge() {
		logger.Debug("Rejecting stale price",
			logger.String("chain", chain),
			logger.String("pair", pair),
			logger.String("dex", dex),
			logger.Duration("age", priceAge),
		)
		return decimal.Zero, false
	}

	return price.Value, true
}

// isEVMAddress returns true if the address looks like an EVM hex address (0x...)
// Only EVM addresses are case-insensitive and safe to lowercase.
// TON (Base64) and Solana (Base58) addresses are case-sensitive and must be preserved.
func isEVMAddress(addr string) bool {
	return strings.HasPrefix(addr, "0x") || strings.HasPrefix(addr, "0X")
}

// buildPairKey creates a consistent pair key from two token addresses.
// Always orders addresses alphabetically for consistency.
// EVM addresses (0x...): lowercased (case-insensitive hex)
// TON addresses (EQ.../UQ...): preserved (case-sensitive Base64)
// Solana addresses (Base58): preserved (case-sensitive Base58)
func buildPairKey(token0, token1 string) string {
	var t0, t1 string
	if isEVMAddress(token0) || isEVMAddress(token1) {
		// EVM addresses are case-insensitive, normalize to lowercase
		t0 = strings.ToLower(token0)
		t1 = strings.ToLower(token1)
	} else {
		// TON (Base64) and Solana (Base58) are case-sensitive — preserve original
		t0 = token0
		t1 = token1
	}

	if t0 < t1 {
		return t0 + "_" + t1
	}
	return t1 + "_" + t0
}

// UpdateReserves updates reserves in the state
func (sm *StateManager) UpdateReserves(chain, pool string, reserves *common.Reserves) {
	sm.reserves.Set(chain, pool, reserves)

	update := StateUpdate{
		Type:      UpdateTypeReserves,
		Chain:     chain,
		Key:       pool,
		Data:      reserves,
		Timestamp: time.Now(),
	}

	sm.notifySubscribers(update)
	sm.persistToRedis(update)
}

// UpdateReservesByTokens updates reserves using dex and token addresses to build pool key
func (sm *StateManager) UpdateReservesByTokens(chain, dex, token0, token1 string, reserves *common.Reserves) {
	pool := buildPoolKey(dex, token0, token1)
	sm.UpdateReserves(chain, pool, reserves)
}

// GetReserves returns reserves from the state
func (sm *StateManager) GetReserves(chain, pool string) (*common.Reserves, bool) {
	return sm.reserves.Get(chain, pool)
}

// GetReservesByTokens returns reserves for a specific DEX and token pair
// It builds the pool key from dex, token0 and token1
func (sm *StateManager) GetReservesByTokens(chain, dex, token0, token1 string) *common.Reserves {
	poolKey := buildPoolKey(dex, token0, token1)
	reserves, ok := sm.reserves.Get(chain, poolKey)
	if !ok {
		return nil
	}
	return reserves
}

// GetPoolAddress returns the pool/pair contract address for a given (chain, dex, token0, token1) combination.
// Returns empty string if pool address is not known.
func (sm *StateManager) GetPoolAddress(chain, dex, token0, token1 string) string {
	indexKey := buildPoolKey(dex, token0, token1)
	sm.poolAddrMu.RLock()
	addr := sm.poolAddressIndex[chain+"\x00"+indexKey]
	sm.poolAddrMu.RUnlock()
	if addr != "" {
		return addr
	}

	// Fallback: check if reserves have pool address
	reserves := sm.GetReservesByTokens(chain, dex, token0, token1)
	if reserves != nil && reserves.PoolAddress != "" {
		return reserves.PoolAddress
	}
	return ""
}

// buildPoolKey creates a consistent pool key from dex and token addresses.
// EVM: lowercase tokens; TON/Solana: preserve case; DEX name always lowercase.
func buildPoolKey(dex, token0, token1 string) string {
	dexKey := strings.ToLower(dex)

	var t0, t1 string
	if isEVMAddress(token0) || isEVMAddress(token1) {
		t0 = strings.ToLower(token0)
		t1 = strings.ToLower(token1)
	} else {
		// TON (Base64) and Solana (Base58) are case-sensitive
		t0 = token0
		t1 = token1
	}

	// Order tokens alphabetically for consistency
	if t0 < t1 {
		return dexKey + "_" + t0 + "_" + t1
	}
	return dexKey + "_" + t1 + "_" + t0
}

// UpdateBalance updates a balance in the state
func (sm *StateManager) UpdateBalance(chain, token string, balance *common.Balance) {
	sm.balances.Set(chain, token, balance)

	update := StateUpdate{
		Type:      UpdateTypeBalance,
		Chain:     chain,
		Key:       token,
		Data:      balance,
		Timestamp: time.Now(),
	}

	sm.notifySubscribers(update)
}

// GetBalance returns a balance from the state
func (sm *StateManager) GetBalance(chain, token string) (*common.Balance, bool) {
	return sm.balances.Get(chain, token)
}

// GetAllBalances returns all balances for a chain
func (sm *StateManager) GetAllBalances(chain string) map[string]*common.Balance {
	return sm.balances.GetAll(chain)
}

// UpdateGasPrice updates gas price in the state
func (sm *StateManager) UpdateGasPrice(chain string, gasPrice *common.GasPrice) {
	sm.gas.Set(chain, gasPrice)

	update := StateUpdate{
		Type:      UpdateTypeGas,
		Chain:     chain,
		Key:       "gas",
		Data:      gasPrice,
		Timestamp: time.Now(),
	}

	sm.notifySubscribers(update)
}

// GetGasPrice returns gas price from the state
func (sm *StateManager) GetGasPrice(chain string) (*common.GasPrice, bool) {
	return sm.gas.Get(chain)
}

// SetPrice is a convenience method for scanner to set price by DEX and token pair.
// Deprecated: Use SetPriceDecimal to avoid float64 precision loss .
// It creates a Price struct from the float value and updates the state.
func (sm *StateManager) SetPrice(chain, dex, token0, token1 string, priceValue float64) {
	price := &Price{
		Value:     decimalFromFloat(priceValue),
		Timestamp: time.Now(),
		Source:    "scanner",
		DEX:       dex,
	}
	sm.UpdatePriceByTokens(chain, dex, token0, token1, price)
}

// SetPriceDecimal sets price using decimal.Decimal directly (no float64 precision loss).
func (sm *StateManager) SetPriceDecimal(chain, dex, token0, token1 string, priceValue decimal.Decimal) {
	price := &Price{
		Value:     priceValue,
		Timestamp: time.Now(),
		Source:    "scanner",
		DEX:       dex,
	}
	sm.UpdatePriceByTokens(chain, dex, token0, token1, price)
}

// SetReserves is a convenience method for scanner to set reserves with raw values
// It creates a Reserves struct and updates the state
func (sm *StateManager) SetReserves(chain, dex, poolAddr string, reserve0, reserve1 interface{}, dec0, dec1 uint8) {
	_ = dec0 // Decimals stored separately if needed
	_ = dec1

	reserves := &common.Reserves{
		Reserve0:    toBigInt(reserve0),
		Reserve1:    toBigInt(reserve1),
		PoolAddress: poolAddr,
		Timestamp:   time.Now(),
	}
	// Use pool address directly as key for direct access
	sm.reserves.Set(chain, poolAddr, reserves)
	// Also store by DEX+pool for compatibility
	pool := dex + "_" + poolAddr
	sm.UpdateReserves(chain, pool, reserves)
}

// SetReservesByTokens is a convenience method for scanner to set reserves with token addresses
// This enables lookup by token addresses in the detector
// OPTIMIZED: Only stores by tokenKey (used by detector), not by poolAddr to save memory
func (sm *StateManager) SetReservesByTokens(chain, dex, poolAddr, token0, token1 string, reserve0, reserve1 interface{}, dec0, dec1 uint8) {
	reserves := &common.Reserves{
		Reserve0:    toBigInt(reserve0),
		Reserve1:    toBigInt(reserve1),
		PoolAddress: poolAddr,
		Timestamp:   time.Now(),
	}

	// Preserve existing per-pool fee if this update doesn't carry one.
	// This prevents discovery/stream paths from wiping fee set by BatchGetReserves.
	tokenKey := buildPoolKey(dex, token0, token1)
	if existing, ok := sm.reserves.Get(chain, tokenKey); ok && existing != nil && existing.Fee > 0 {
		reserves.Fee = existing.Fee
	}

	// Store only by token key - this is what detector uses
	sm.reserves.Set(chain, tokenKey, reserves)

	// Index pool address by token pair for detector lookup
	if poolAddr != "" {
		indexKey := buildPoolKey(dex, token0, token1)
		sm.poolAddrMu.Lock()
		sm.poolAddressIndex[chain+"\x00"+indexKey] = poolAddr
		sm.poolAddrMu.Unlock()
	}

	// Cache token decimals for detector lookups
	if dec0 > 0 {
		sm.SetTokenDecimals(chain, token0, dec0)
	}
	if dec1 > 0 {
		sm.SetTokenDecimals(chain, token1, dec1)
	}
}

// SetReservesByTokensWithFee is like SetReservesByTokens but also stores the pool fee.
// Used for V3/Algebra/LB pools where each pool has a different fee.
func (sm *StateManager) SetReservesByTokensWithFee(chain, dex, poolAddr, token0, token1 string, reserve0, reserve1 interface{}, dec0, dec1 uint8, feeBps int) {
	reserves := &common.Reserves{
		Reserve0:    toBigInt(reserve0),
		Reserve1:    toBigInt(reserve1),
		PoolAddress: poolAddr,
		Fee:         feeBps,
		Timestamp:   time.Now(),
	}

	tokenKey := buildPoolKey(dex, token0, token1)
	sm.reserves.Set(chain, tokenKey, reserves)

	if poolAddr != "" {
		indexKey := buildPoolKey(dex, token0, token1)
		sm.poolAddrMu.Lock()
		sm.poolAddressIndex[chain+"\x00"+indexKey] = poolAddr
		sm.poolAddrMu.Unlock()
	}

	if dec0 > 0 {
		sm.SetTokenDecimals(chain, token0, dec0)
	}
	if dec1 > 0 {
		sm.SetTokenDecimals(chain, token1, dec1)
	}
}

// SetReservesDirect stores a pre-built Reserves struct directly (no decomposition).
// Used when the caller already has a complete common.Reserves (e.g. with LB ActiveBinReserve0/1).
func (sm *StateManager) SetReservesDirect(chain, dex, poolAddr, token0, token1 string, reserves *common.Reserves, dec0, dec1 uint8) {
	if reserves == nil {
		return
	}
	tokenKey := buildPoolKey(dex, token0, token1)
	sm.reserves.Set(chain, tokenKey, reserves)

	if poolAddr != "" {
		sm.poolAddrMu.Lock()
		sm.poolAddressIndex[chain+"\x00"+tokenKey] = poolAddr
		sm.poolAddrMu.Unlock()
	}

	if dec0 > 0 {
		sm.SetTokenDecimals(chain, token0, dec0)
	}
	if dec1 > 0 {
		sm.SetTokenDecimals(chain, token1, dec1)
	}
}

// SetTokenDecimals stores the decimals value for a token in the in-memory cache.
func (sm *StateManager) SetTokenDecimals(chain, token string, decimals uint8) {
	if decimals > 0 {
		key := chain + ":" + strings.ToLower(token)
		sm.tokenDecimals.Store(key, decimals)
	}
}

// GetTokenDecimals retrieves the cached decimals value for a token.
func (sm *StateManager) GetTokenDecimals(chain, token string) (uint8, bool) {
	key := chain + ":" + strings.ToLower(token)
	if v, ok := sm.tokenDecimals.Load(key); ok {
		return v.(uint8), true
	}
	return 0, false
}

// GetPoolsForToken returns all known pool addresses on a chain that contain the given token.
// Used by the execution loop to find flash loan pools outside the trade path.
// Returns at most 50 results to bound scan time on large indices.
func (sm *StateManager) GetPoolsForToken(chain, token string) []string {
	prefix := chain + "\x00"
	tokenLower := strings.ToLower(token)

	sm.poolAddrMu.RLock()
	defer sm.poolAddrMu.RUnlock()

	var result []string
	for key, poolAddr := range sm.poolAddressIndex {
		if len(result) >= 50 {
			break
		}
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		// key format: chain\x00dex_tokenA_tokenB — check if token appears in the suffix
		suffix := key[len(prefix):]
		if strings.Contains(suffix, tokenLower) {
			result = append(result, poolAddr)
		}
	}
	return result
}

// SetGasPrice is an alias for UpdateGasPrice for scanner compatibility
func (sm *StateManager) SetGasPrice(chain string, gasPrice *common.GasPrice) {
	sm.UpdateGasPrice(chain, gasPrice)
}

// GetAllPricesForChain returns all FRESH prices for a chain (all pairs, all DEXes)
// CRITICAL: Filters out stale prices to prevent fake arbitrage opportunities!
func (sm *StateManager) GetAllPricesForChain(chain string) map[string]map[string]*Price {
	result := make(map[string]map[string]*Price)
	now := time.Now()
	staleCount := 0
	freshCount := 0

	pairs := sm.prices.GetAllPairs(chain)
	for _, pair := range pairs {
		pricesForPair := sm.prices.GetAllForPair(chain, pair)
		freshPrices := make(map[string]*Price)

		for dex, price := range pricesForPair {
			if price == nil {
				continue
			}
			// CRITICAL: Filter out stale prices!
			priceAge := now.Sub(price.Timestamp)
			if priceAge > MaxPriceAge() {
				staleCount++
				continue
			}
			freshPrices[dex] = price
			freshCount++
		}

		if len(freshPrices) > 0 {
			result[pair] = freshPrices
		}
	}

	// Log stale price filtering for monitoring
	if staleCount > 0 {
		logger.Debug("Filtered stale prices",
			logger.String("chain", chain),
			logger.Int("fresh", freshCount),
			logger.Int("stale", staleCount),
		)
	}

	return result
}

// GetAllPrices returns all prices across all chains
// Returns: chain -> pair -> dex -> Price
func (sm *StateManager) GetAllPrices() map[string]map[string]map[string]*Price {
	result := make(map[string]map[string]map[string]*Price)
	chains := sm.prices.GetAllChains()
	for _, chain := range chains {
		chainPrices := sm.GetAllPricesForChain(chain)
		if len(chainPrices) > 0 {
			result[chain] = chainPrices
		}
	}
	return result
}

// GetPricesForPair returns fresh prices for a specific token pair across all DEXes
// OPTIMIZED: O(1) lookup instead of O(n) iteration over all pairs
// This is the preferred method for single-pair price checks
func (sm *StateManager) GetPricesForPair(chain, token0, token1 string) map[string]*Price {
	result := make(map[string]*Price)
	now := time.Now()

	// Try both token orderings
	pairKey := token0 + "_" + token1
	reversePairKey := token1 + "_" + token0

	// Get prices for forward pair
	forwardPrices := sm.prices.GetAllForPair(chain, pairKey)
	for dex, price := range forwardPrices {
		if price == nil {
			continue
		}
		// Filter stale prices
		if now.Sub(price.Timestamp) > MaxPriceAge() {
			continue
		}
		result[dex] = price
	}

	// Get prices for reverse pair (with inverted values)
	reversePrices := sm.prices.GetAllForPair(chain, reversePairKey)
	for dex, price := range reversePrices {
		if price == nil {
			continue
		}
		// Filter stale prices
		if now.Sub(price.Timestamp) > MaxPriceAge() {
			continue
		}
		// Only add if not already present from forward pair
		if _, exists := result[dex]; !exists {
			// Create inverted price
			if !price.Value.IsZero() {
				invertedPrice := &Price{
					Value:     decimal.NewFromInt(1).Div(price.Value),
					Timestamp: price.Timestamp,
					Source:    price.Source,
					DEX:       price.DEX,
				}
				result[dex+"_inv"] = invertedPrice
			}
		}
	}

	return result
}

// GetAllBalancesAllChains returns all balances across all chains
// Returns: chain -> token -> Balance
func (sm *StateManager) GetAllBalancesAllChains() map[string]map[string]*common.Balance {
	result := make(map[string]map[string]*common.Balance)
	chains := sm.balances.GetAllChains()
	for _, chain := range chains {
		chainBalances := sm.balances.GetAll(chain)
		if len(chainBalances) > 0 {
			result[chain] = chainBalances
		}
	}
	return result
}

// Subscribe subscribes to state updates
// Increased buffer to 100000 to prevent message loss with high update volume
func (sm *StateManager) Subscribe() <-chan StateUpdate {
	ch := make(chan StateUpdate, 100000) // 100K buffer to prevent drops on BSC/Sonic fast blocks

	sm.subMu.Lock()
	sm.subscribers = append(sm.subscribers, ch)
	sm.subMu.Unlock()

	return ch
}

// Unsubscribe removes a subscriber
// Close channel AFTER removing from subscribers slice to prevent
// notifySubscribers from sending on a closed channel
func (sm *StateManager) Unsubscribe(ch <-chan StateUpdate) {
	sm.subMu.Lock()
	var toClose chan StateUpdate
	for i, sub := range sm.subscribers {
		if sub == ch {
			sm.subscribers = append(sm.subscribers[:i], sm.subscribers[i+1:]...)
			toClose = sub
			break
		}
	}
	sm.subMu.Unlock()

	// Close outside the lock to avoid holding the lock during potential blocking
	if toClose != nil {
		close(toClose)
	}
}

// notifySubscribers notifies all subscribers of an update
// Rate limited to prevent channel overflow.
// Only price and balance updates are forwarded to WebSocket subscribers
// Reserves updates are internal only and not needed by clients
func (sm *StateManager) notifySubscribers(update StateUpdate) {
	// Skip reserves updates for WebSocket - they're internal only
	// This reduces update volume by ~40%
	if update.Type == UpdateTypeReserves {
		return
	}

	// Throttle price updates: max 1 batch per 500ms per chain.
	// BSC generates ~150K price updates/sec (74K pools × 2/sec), which
	// overflows the 100K subscriber channel buffer in <1 second.
	// Detector/adapters don't need every price — they read latest from state.
	if update.Type == UpdateTypePrice {
		sm.priceThrottleMu.Lock()
		last := sm.priceThrottleLast[update.Chain]
		if time.Since(last) < 500*time.Millisecond {
			sm.priceThrottleMu.Unlock()
			return
		}
		sm.priceThrottleLast[update.Chain] = time.Now()
		sm.priceThrottleMu.Unlock()
	}

	sm.subMu.RLock()
	defer sm.subMu.RUnlock()

	for i, sub := range sm.subscribers {
		select {
		case sub <- update:
		default:
			// Channel full - subscriber can't keep up
			// Don't log every drop to avoid log spam
			if i == 0 {
				logger.Debug("State update channel full, dropping update",
					logger.String("type", string(update.Type)),
					logger.String("chain", update.Chain),
				)
			}
		}
	}
}

// persistToRedis persists an update to Redis
func (sm *StateManager) persistToRedis(update StateUpdate) {
	if sm.redis == nil {
		return
	}

	key := getRedisKey(update.Type, update.Chain, update.Key)
	data, err := json.Marshal(update.Data)
	if err != nil {
		logger.Warn("Failed to marshal state update", logger.Err(err))
		return
	}

	ttl := limits.Get().Storage.Redis.TTL

	// Write to coalescing buffer — same key overwrites, only latest value flushed.
	sm.redisBufMu.Lock()
	sm.redisBuf[key] = redisBufEntry{Data: data, TTL: ttl}
	sm.redisBufMu.Unlock()
}

// redisFlushLoop flushes the write-coalescing buffer to Redis every 500ms using Pipeline.
func (sm *StateManager) redisFlushLoop() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-sm.ctx.Done():
			sm.flushRedisBuf() // final flush on shutdown
			return
		case <-ticker.C:
			sm.flushRedisBuf()
		}
	}
}

// flushRedisBuf swaps the buffer and writes all entries to Redis via Pipeline.
func (sm *StateManager) flushRedisBuf() {
	sm.redisBufMu.Lock()
	if len(sm.redisBuf) == 0 {
		sm.redisBufMu.Unlock()
		return
	}
	buf := sm.redisBuf
	sm.redisBuf = make(map[string]redisBufEntry, len(buf))
	sm.redisBufMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pipe := sm.redis.Pipeline()
	for key, entry := range buf {
		pipe.Set(ctx, key, entry.Data, entry.TTL)
	}
	_, err := pipe.Exec(ctx)
	if err != nil {
		logger.Warn("Redis batch flush failed",
			logger.Int("keys", len(buf)),
			logger.Err(err),
		)
	}
}

// syncFromRedis syncs state from Redis on startup
func (sm *StateManager) syncFromRedis() {
	if sm.redis == nil {
		return
	}

	ctx, cancel := context.WithTimeout(sm.ctx, 30*time.Second)
	defer cancel()

	var loadedPrices int

	// Sync prices (use SCAN instead of KEYS to avoid blocking Redis)
	var priceKeys []string
	scanIter := sm.redis.Scan(ctx, 0, "neuroarb:price:*", 100).Iterator()
	for scanIter.Next(ctx) {
		priceKeys = append(priceKeys, scanIter.Val())
	}
	if err := scanIter.Err(); err != nil {
		logger.Warn("Failed to scan price keys from Redis", logger.Err(err))
	} else {
		for _, key := range priceKeys {
			data, err := sm.redis.Get(ctx, key).Bytes()
			if err != nil {
				continue
			}

			var price Price
			if err := json.Unmarshal(data, &price); err != nil {
				logger.Debug("Failed to unmarshal price from Redis",
					logger.String("key", key),
					logger.Err(err),
				)
				continue
			}

			// Parse key: neuroarb:price:chain:token0_token1_dex
			// Format: neuroarb:price:{chain}:{token0}_{token1}_{dex}
			parts := strings.Split(key, ":")
			if len(parts) < 4 {
				logger.Debug("Invalid Redis price key format", logger.String("key", key))
				continue
			}

			chain := parts[2]
			pairDex := parts[3]

			// Split pairDex by underscore to get token0, token1, dex
			// Last part is dex, first two are tokens
			pairParts := strings.Split(pairDex, "_")
			if len(pairParts) < 3 {
				logger.Debug("Invalid Redis pair_dex format", logger.String("pairDex", pairDex))
				continue
			}

			dex := pairParts[len(pairParts)-1]
			token0 := pairParts[0]
			token1 := strings.Join(pairParts[1:len(pairParts)-1], "_")

			// Create pair key
			pair := token0 + "_" + token1

			// Check if price is still fresh (not older than 1 minute for real-time)
			// Delete stale prices from Redis to keep data clean
			if time.Since(price.Timestamp) > 1*time.Minute {
				logger.Debug("Deleting stale price from Redis",
					logger.String("chain", chain),
					logger.String("pair", pair),
					logger.Duration("age", time.Since(price.Timestamp)),
				)
				// Delete stale price from Redis
				if err := sm.redis.Del(ctx, key).Err(); err != nil {
					logger.Debug("Failed to delete stale price", logger.Err(err))
				}
				continue
			}

			// Load price into state
			sm.prices.Set(chain, pair, dex, &price)
			loadedPrices++

			logger.Debug("Loaded price from Redis",
				logger.String("chain", chain),
				logger.String("pair", pair),
				logger.String("dex", dex),
			)
		}
	}

	logger.Info("State synced from Redis",
		logger.Int("price_keys_found", len(priceKeys)),
		logger.Int("prices_loaded", loadedPrices),
	)
}

// getRedisKey generates a Redis key for a state update
func getRedisKey(updateType UpdateType, chain, key string) string {
	return "neuroarb:" + string(updateType) + ":" + chain + ":" + key
}

// GetStats returns state statistics
// Read subscribers under lock to prevent race condition
func (sm *StateManager) GetStats() *StateStats {
	sm.subMu.RLock()
	subCount := len(sm.subscribers)
	sm.subMu.RUnlock()

	return &StateStats{
		PriceCount:    sm.prices.Count(),
		ReservesCount: sm.reserves.Count(),
		BalanceCount:  sm.balances.Count(),
		GasCount:      sm.gas.Count(),
		Subscribers:   subCount,
	}
}

// StateStats represents state statistics
type StateStats struct {
	PriceCount    int `json:"price_count"`
	ReservesCount int `json:"reserves_count"`
	BalanceCount  int `json:"balance_count"`
	GasCount      int `json:"gas_count"`
	Subscribers   int `json:"subscribers"`
}

// RequestBalanceRefresh requests a balance refresh for a chain
func (sm *StateManager) RequestBalanceRefresh(chain string) {
	sm.refreshMu.RLock()
	ch, exists := sm.balanceRefreshCh[chain]
	sm.refreshMu.RUnlock()

	if exists {
		select {
		case ch <- struct{}{}:
		default:
			// Channel full, refresh already pending
		}
	}
}

// RegisterBalanceRefreshChannel registers a channel for balance refresh notifications
func (sm *StateManager) RegisterBalanceRefreshChannel(chain string, ch chan struct{}) {
	sm.refreshMu.Lock()
	sm.balanceRefreshCh[chain] = ch
	sm.refreshMu.Unlock()
}

// GetBalanceRefreshChannel returns the balance refresh channel for a chain
func (sm *StateManager) GetBalanceRefreshChannel(chain string) <-chan struct{} {
	sm.refreshMu.RLock()
	defer sm.refreshMu.RUnlock()
	return sm.balanceRefreshCh[chain]
}

// GetLastTradeTime returns the time of the last trade
func (sm *StateManager) GetLastTradeTime() time.Time {
	sm.tradeMu.RLock()
	defer sm.tradeMu.RUnlock()
	return sm.lastTradeTime
}

// SetLastTradeTime sets the time of the last trade
func (sm *StateManager) SetLastTradeTime(t time.Time) {
	sm.tradeMu.Lock()
	sm.lastTradeTime = t
	sm.tradeMu.Unlock()
}

// IsChainConnected returns whether a chain is connected
func (sm *StateManager) IsChainConnected(chain string) bool {
	sm.chainConnMu.RLock()
	defer sm.chainConnMu.RUnlock()
	return sm.chainConnected[chain]
}

// SetChainConnected sets the connection status for a chain
func (sm *StateManager) SetChainConnected(chain string, connected bool) {
	sm.chainConnMu.Lock()
	sm.chainConnected[chain] = connected
	sm.chainConnMu.Unlock()
}

// GetLastBlock returns the last block number for a chain
func (sm *StateManager) GetLastBlock(chain string) uint64 {
	sm.blocksMu.RLock()
	defer sm.blocksMu.RUnlock()
	return sm.lastBlocks[chain]
}

// SetLastBlock sets the last block number for a chain
func (sm *StateManager) SetLastBlock(chain string, block uint64) {
	sm.blocksMu.Lock()
	sm.lastBlocks[chain] = block
	sm.blocksMu.Unlock()
}

// GetWalletAddress returns the wallet address for a chain
func (sm *StateManager) GetWalletAddress(chain string) string {
	sm.walletMu.RLock()
	defer sm.walletMu.RUnlock()
	return sm.walletAddresses[chain]
}

// SetWalletAddress sets the wallet address for a chain
func (sm *StateManager) SetWalletAddress(chain string, address string) {
	sm.walletMu.Lock()
	sm.walletAddresses[chain] = address
	sm.walletMu.Unlock()
}

// GetAllWalletAddresses returns all configured wallet addresses (chain → address)
func (sm *StateManager) GetAllWalletAddresses() map[string]string {
	sm.walletMu.RLock()
	defer sm.walletMu.RUnlock()
	result := make(map[string]string, len(sm.walletAddresses))
	for k, v := range sm.walletAddresses {
		if v != "" {
			result[k] = v
		}
	}
	return result
}

// SetEmergencyMode sets the emergency mode state
func (sm *StateManager) SetEmergencyMode(enabled bool) {
	sm.emergencyMu.Lock()
	sm.emergencyMode = enabled
	sm.emergencyMu.Unlock()

	if enabled {
		logger.Warn("Emergency mode enabled")
	} else {
		logger.Info("Emergency mode disabled")
	}
}

// IsEmergencyMode returns whether emergency mode is enabled
func (sm *StateManager) IsEmergencyMode() bool {
	sm.emergencyMu.RLock()
	defer sm.emergencyMu.RUnlock()
	return sm.emergencyMode
}

// ResetConnections resets all chain connections
func (sm *StateManager) ResetConnections() {
	sm.chainConnMu.Lock()
	for chain := range sm.chainConnected {
		sm.chainConnected[chain] = false
	}
	sm.chainConnMu.Unlock()

	logger.Info("All chain connections reset")
}

// UpdateReservesFromStream updates reserves from a streaming event (QuickNode Streams).
// Uses pool address as key since streams provide raw contract addresses.
func (sm *StateManager) UpdateReservesFromStream(chain, dex, poolAddr string, reserve0, reserve1 *big.Int, blockNum uint64) {
	reserves := &common.Reserves{
		Reserve0:    reserve0,
		Reserve1:    reserve1,
		PoolAddress: poolAddr,
		Timestamp:   time.Now(),
	}
	sm.UpdateReserves(chain, poolAddr, reserves)
}

// Close closes the state manager
// Prevent double-close by nil-checking and clearing before close
func (sm *StateManager) Close() {
	sm.cancel()

	// Wait for cleanupLoop goroutine to finish
	sm.wg.Wait()

	sm.subMu.Lock()
	subs := sm.subscribers
	sm.subscribers = nil
	sm.subMu.Unlock()
	// Close channels outside lock to prevent sending on closed channel
	for _, sub := range subs {
		close(sub)
	}

	sm.refreshMu.Lock()
	refreshChs := sm.balanceRefreshCh
	sm.balanceRefreshCh = nil
	sm.refreshMu.Unlock()
	for _, ch := range refreshChs {
		close(ch)
	}

	logger.Info("State manager closed")
}

// GetPriceCountTotal returns total number of stored prices
func (sm *StateManager) GetPriceCountTotal() int {
	return sm.prices.Count()
}

// SetNativeTokenPrice stores CoinGecko-sourced native token price for a chain.
// Called by scanner on each CoinGecko fetch. Thread-safe via sync.Map.
func (sm *StateManager) SetNativeTokenPrice(chain string, price decimal.Decimal) {
	sm.nativeTokenPrices.Store(chain, price)
}

// GetNativeTokenPrice returns the CoinGecko-sourced native token price for a chain.
// Returns (price, true) if available, (zero, false) if not yet fetched.
func (sm *StateManager) GetNativeTokenPrice(chain string) (decimal.Decimal, bool) {
	v, ok := sm.nativeTokenPrices.Load(chain)
	if !ok {
		return decimal.Zero, false
	}
	price, ok := v.(decimal.Decimal)
	return price, ok
}

// GetReservesCountTotal returns total number of stored reserves
func (sm *StateManager) GetReservesCountTotal() int {
	return sm.reserves.Count()
}
