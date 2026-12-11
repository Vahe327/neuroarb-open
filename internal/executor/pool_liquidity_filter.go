package executor

import (
	"context"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

//  POOL LIQUIDITY FILTER
//
//  Periodically (every 10 min) scans all registered pool reserves,
//  calculates USD liquidity, and deactivates pools below threshold.
//  All pool states (active + inactive) are saved to PostgreSQL for batching.
//
//  Flow:
//    1. Get snapshot of all registered pools
//    2. Scan reserves via contract eth_call (FREE)
//    3. Calculate liquidity USD for each pool
//    4. Deactivate pools below minLiquidityUSD
//    5. Reactivate pools that gained liquidity above threshold
//    6. Save ALL pool states to DB (active + inactive)
//
//  Liquidity calculation:
//    - Stablecoin paired: reserve_stable × 2
//    - WETH paired: reserve_eth × ethPrice × 2
//    - WBTC paired: reserve_btc × btcPrice × 2
//    - Unknown pair: keep active (don't filter what we can't price)
//
//  All dollar amounts use decimal.Decimal .
//  No mocks — real reserves from real contracts .

// PoolLiquidityState holds the computed state of a pool after filtering.
type PoolLiquidityState struct {
	PoolIndex    uint64
	PoolAddress  common.Address
	PoolType     uint8
	Token0       common.Address
	Token1       common.Address
	Decimals0    uint8
	Decimals1    uint8
	Fee          uint32
	Reserve0     *big.Int
	Reserve1     *big.Int
	LiquidityUSD decimal.Decimal
	IsActive     bool
}

// SavePoolStatesFn is a callback to persist pool states to PostgreSQL.
// app.go provides the implementation that converts to postgres.Pool.
type SavePoolStatesFn func(ctx context.Context, chain string, states []PoolLiquidityState) error

// LiquidityFilterConfig configures the pool liquidity filter.
type LiquidityFilterConfig struct {
	ChainName       string
	MinLiquidityUSD decimal.Decimal // Pools below this → deactivated
	Interval        time.Duration   // Scan interval (default 10 min)
	ScanBatchSize   int             // Pools per scanReserves call

	// Known token addresses for pricing
	NativeTokenAddr common.Address           // WETH
	Stablecoins     map[common.Address]uint8 // address → decimals (USDC=6, etc.)
	WBTCAddr        common.Address           // Optional, zero if not applicable
}

// poolFilterResult caches the last filter decision for a pool, with TTL.
type poolFilterResult struct {
	isActive  bool
	liquidity decimal.Decimal
	checkedAt time.Time
}

// LiquidityFilter periodically checks pool reserves and deactivates
// pools with liquidity below the configured threshold.
type LiquidityFilter struct {
	cfg LiquidityFilterConfig

	// Callbacks to executor (set at creation, avoids circular deps)
	getPoolsSnapshot func() []OnchainPoolInfo
	scanReserves     func(ctx context.Context, indices []uint64) ([]OnchainReserveData, error)
	setPoolActive    func(index uint64, active bool)
	getNativePrice   func() decimal.Decimal

	// DB persistence
	saveStates SavePoolStatesFn

	// Per-pool filter result cache with TTL.
	// Cached results skip re-evaluation of pools checked within the TTL window.
	filterCache    map[uint64]*poolFilterResult // poolIndex -> last result
	filterCacheMu  sync.RWMutex
	filterCacheTTL time.Duration // how long a cached result is valid (default = cfg.Interval)

	// Stats
	TotalChecked     atomic.Uint64
	TotalDeactivated atomic.Uint64
	TotalReactivated atomic.Uint64
	TotalSaved       atomic.Uint64
	LastFilterTime   atomic.Int64 // unix nano

	// Callback invoked after each filter run (e.g. to rebuild graph without inactive pools)
	onFilterComplete   func()
	onFilterCompleteMu sync.RWMutex

	// Lifecycle (mu protects ctx/cancel against concurrent Start/Stop)
	mu      sync.RWMutex
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool
}

// SetOnFilterComplete registers a callback invoked after each liquidity filter run.
// Used to trigger graph rebuild so routes don't reference deactivated pools.
func (f *LiquidityFilter) SetOnFilterComplete(fn func()) {
	f.onFilterCompleteMu.Lock()
	f.onFilterComplete = fn
	f.onFilterCompleteMu.Unlock()
}

// NewLiquidityFilter creates a new pool liquidity filter.
func NewLiquidityFilter(
	cfg LiquidityFilterConfig,
	getPoolsSnapshot func() []OnchainPoolInfo,
	scanReserves func(ctx context.Context, indices []uint64) ([]OnchainReserveData, error),
	setPoolActive func(index uint64, active bool),
	getNativePrice func() decimal.Decimal,
	saveStates SavePoolStatesFn,
) *LiquidityFilter {
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Minute
	}
	if cfg.ScanBatchSize <= 0 {
		cfg.ScanBatchSize = 400
	}
	if cfg.MinLiquidityUSD.IsZero() {
		cfg.MinLiquidityUSD = decimal.NewFromInt(100) // $100 default
	}

	return &LiquidityFilter{
		cfg:              cfg,
		getPoolsSnapshot: getPoolsSnapshot,
		scanReserves:     scanReserves,
		setPoolActive:    setPoolActive,
		getNativePrice:   getNativePrice,
		saveStates:       saveStates,
		filterCache:      make(map[uint64]*poolFilterResult),
		filterCacheTTL:   cfg.Interval, // cache results for one filter interval
	}
}

// Start begins the periodic liquidity filter loop.
// Thread-safe: guards ctx/cancel with mu, prevents double-start via running flag.
func (f *LiquidityFilter) Start() {
	if f.running.Swap(true) {
		// Already running — no-op
		return
	}

	f.mu.Lock()
	f.ctx, f.cancel = context.WithCancel(context.Background())
	f.mu.Unlock()

	f.wg.Add(1)
	go f.filterLoop()

	logger.Info("Liquidity filter started",
		logger.String("chain", f.cfg.ChainName),
		logger.String("min_liquidity_usd", f.cfg.MinLiquidityUSD.String()),
		logger.String("interval", f.cfg.Interval.String()),
	)
}

// Stop halts the filter loop and waits for completion.
// Thread-safe: guards cancel with mu, prevents double-stop via running flag.
func (f *LiquidityFilter) Stop() {
	if !f.running.Swap(false) {
		// Not running — no-op
		return
	}

	f.mu.RLock()
	cancel := f.cancel
	f.mu.RUnlock()

	if cancel != nil {
		cancel()
	}
	f.wg.Wait()

	logger.Info("Liquidity filter stopped",
		logger.String("chain", f.cfg.ChainName),
		logger.Uint64("total_checked", f.TotalChecked.Load()),
		logger.Uint64("total_deactivated", f.TotalDeactivated.Load()),
		logger.Uint64("total_reactivated", f.TotalReactivated.Load()),
		logger.Uint64("total_saved_to_db", f.TotalSaved.Load()),
	)
}

// filterLoop runs the filter on a timer.
func (f *LiquidityFilter) filterLoop() {
	defer f.wg.Done()

	// Take a local snapshot of ctx under the lock to avoid racing with Stop()
	f.mu.RLock()
	ctx := f.ctx
	f.mu.RUnlock()

	// Run immediately on start, then every interval
	f.runFilter()

	ticker := time.NewTicker(f.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f.runFilter()
		}
	}
}

// runFilter executes one round of liquidity filtering.
func (f *LiquidityFilter) runFilter() {
	filterCtx, cancel := context.WithTimeout(f.ctx, 2*time.Minute)
	defer cancel()

	start := time.Now()

	// Step 1: Get all pools
	pools := f.getPoolsSnapshot()
	if len(pools) == 0 {
		return
	}

	// Build index: poolIndex → position in pools slice.
	// Skip pools whose filter cache entry is still valid (hasn't expired).
	poolByIndex := make(map[uint64]*OnchainPoolInfo, len(pools))
	allIndices := make([]uint64, 0, len(pools))
	now := time.Now()
	f.filterCacheMu.RLock()
	for i := range pools {
		poolByIndex[pools[i].Index] = &pools[i]
		// Check if we have a valid cached result for this pool
		if cached, ok := f.filterCache[pools[i].Index]; ok && now.Sub(cached.checkedAt) < f.filterCacheTTL {
			continue // Skip — cached result is still fresh
		}
		allIndices = append(allIndices, pools[i].Index)
	}
	f.filterCacheMu.RUnlock()

	if len(allIndices) == 0 {
		logger.Debug("Liquidity filter: all pools have fresh cache, skipping scan",
			logger.String("chain", f.cfg.ChainName),
			logger.Int("total_pools", len(pools)),
		)
		return
	}

	// Step 2: Scan reserves in batches
	reservesByIndex := make(map[uint64]*OnchainReserveData, len(allIndices))

	for batchStart := 0; batchStart < len(allIndices); batchStart += f.cfg.ScanBatchSize {
		batchEnd := batchStart + f.cfg.ScanBatchSize
		if batchEnd > len(allIndices) {
			batchEnd = len(allIndices)
		}
		batch := allIndices[batchStart:batchEnd]

		scanCtx, scanCancel := context.WithTimeout(filterCtx, 10*time.Second)
		reserves, err := f.scanReserves(scanCtx, batch)
		scanCancel()

		if err != nil {
			logger.Warn("Liquidity filter: scan batch failed, skipping batch",
				logger.String("chain", f.cfg.ChainName),
				logger.Int("batch_start", batchStart),
				logger.Int("batch_size", len(batch)),
				logger.Err(err),
			)
			continue
		}

		for i := range reserves {
			r := reserves[i]
			reservesByIndex[r.PoolIndex] = &r
		}
	}

	if len(reservesByIndex) == 0 {
		logger.Warn("Liquidity filter: no reserves fetched",
			logger.String("chain", f.cfg.ChainName),
		)
		return
	}

	// Step 3: Calculate liquidity and filter
	nativePrice := f.getNativePrice()
	if nativePrice.IsZero() {
		// Use chain-specific fallback native token prices instead of
		// hardcoded $2000. For AVAX (~$25) vs ETH (~$2000), hardcoded ETH price
		// overestimates AVAX liquidity by 80x, letting illiquid pools pass the filter.
		nativePrice = getDefaultNativePrice(f.cfg.ChainName)
		logger.Warn("Liquidity filter: using fallback native price",
			logger.String("chain", f.cfg.ChainName),
			logger.String("fallback_price", nativePrice.String()),
		)
	}

	var deactivated, reactivated int
	states := make([]PoolLiquidityState, 0, len(pools))

	for _, pool := range pools {
		reserve, hasReserve := reservesByIndex[pool.Index]

		state := PoolLiquidityState{
			PoolIndex:   pool.Index,
			PoolAddress: pool.Pool,
			PoolType:    pool.PoolType,
			Token0:      pool.Token0,
			Token1:      pool.Token1,
			Decimals0:   pool.Decimals0,
			Decimals1:   pool.Decimals1,
			Fee:         pool.Fee,
			IsActive:    pool.Active,
		}

		if !hasReserve || !reserve.Success {
			// No reserve data — keep current active state, set zero liquidity
			state.LiquidityUSD = decimal.Zero
			state.Reserve0 = big.NewInt(0)
			state.Reserve1 = big.NewInt(0)
			states = append(states, state)
			continue
		}

		// Get reserves based on pool type
		r0, r1 := f.getPoolReserves(pool.PoolType, reserve)
		state.Reserve0 = r0
		state.Reserve1 = r1

		// Calculate liquidity USD
		liqUSD := f.calculateLiquidityUSD(
			pool.Token0, pool.Token1,
			pool.Decimals0, pool.Decimals1,
			r0, r1,
			nativePrice,
		)
		state.LiquidityUSD = liqUSD

		// Apply filter: deactivate if below threshold, reactivate if above
		if liqUSD.GreaterThanOrEqual(decimal.Zero) { // -1 means unknown, keep as-is
			if liqUSD.LessThan(f.cfg.MinLiquidityUSD) && pool.Active {
				// Deactivate: liquidity too low
				state.IsActive = false
				f.setPoolActive(pool.Index, false)
				deactivated++
			} else if liqUSD.GreaterThanOrEqual(f.cfg.MinLiquidityUSD) && !pool.Active {
				// Reactivate: liquidity recovered
				state.IsActive = true
				f.setPoolActive(pool.Index, true)
				reactivated++
			}
		}

		// Update filter cache with this pool's result
		f.filterCacheMu.Lock()
		f.filterCache[pool.Index] = &poolFilterResult{
			isActive:  state.IsActive,
			liquidity: liqUSD,
			checkedAt: time.Now(),
		}
		f.filterCacheMu.Unlock()

		states = append(states, state)
	}

	f.TotalChecked.Add(uint64(len(pools)))
	f.TotalDeactivated.Add(uint64(deactivated))
	f.TotalReactivated.Add(uint64(reactivated))
	f.LastFilterTime.Store(time.Now().UnixNano())

	// Step 4: Save ALL pool states to PostgreSQL
	// Use defer for context cancel to ensure cleanup even on panic.
	if f.saveStates != nil && len(states) > 0 {
		saveCtx, saveCancel := context.WithTimeout(f.ctx, 30*time.Second)
		defer saveCancel()
		if err := f.saveStates(saveCtx, f.cfg.ChainName, states); err != nil {
			logger.Error("Liquidity filter: failed to save pool states to DB",
				logger.String("chain", f.cfg.ChainName),
				logger.Int("pools", len(states)),
				logger.Err(err),
			)
		} else {
			f.TotalSaved.Add(uint64(len(states)))
		}
	}

	// Count active/inactive
	activeCount := 0
	for _, s := range states {
		if s.IsActive {
			activeCount++
		}
	}

	// Evict stale filter cache entries for pools no longer in the snapshot.
	// Prevents unbounded growth of filterCache over time.
	f.filterCacheMu.Lock()
	poolIndexSet := make(map[uint64]struct{}, len(pools))
	for _, p := range pools {
		poolIndexSet[p.Index] = struct{}{}
	}
	for idx := range f.filterCache {
		if _, exists := poolIndexSet[idx]; !exists {
			delete(f.filterCache, idx)
		}
	}
	f.filterCacheMu.Unlock()

	elapsed := time.Since(start)
	logger.Info("Liquidity filter completed",
		logger.String("chain", f.cfg.ChainName),
		logger.Int("total_pools", len(pools)),
		logger.Int("reserves_fetched", len(reservesByIndex)),
		logger.Int("active", activeCount),
		logger.Int("inactive", len(states)-activeCount),
		logger.Int("deactivated_now", deactivated),
		logger.Int("reactivated_now", reactivated),
		logger.String("min_liquidity", f.cfg.MinLiquidityUSD.String()),
		logger.String("elapsed", elapsed.String()),
	)

	// Always trigger graph rebuild after filter completes.
	// On first run after startup, the graph was built before the filter ran,
	// so routes reference pools that are now inactive → rej_inactive rejects 50%+ of routes.
	// Subsequent runs may deactivate/reactivate pools that also need graph updates.
	f.onFilterCompleteMu.RLock()
	cb := f.onFilterComplete
	f.onFilterCompleteMu.RUnlock()
	if cb != nil {
		logger.Info("Liquidity filter: triggering graph rebuild",
			logger.Int("deactivated", deactivated),
			logger.Int("reactivated", reactivated),
		)
		go cb()
	}
}

// getPoolReserves extracts reserve0/reserve1 from OnchainReserveData based on pool type.
func (f *LiquidityFilter) getPoolReserves(poolType uint8, r *OnchainReserveData) (*big.Int, *big.Int) {
	switch poolType {
	case 0, 2: // V2, Solidly
		return safeBigInt(r.Reserve0), safeBigInt(r.Reserve1)
	case 1, 3: // V3, Algebra — use sqrtPriceX96 + liquidity to estimate virtual reserves
		return f.estimateV3Reserves(r)
	case 4: // LiquidityBook
		return safeBigInt(r.ReserveX), safeBigInt(r.ReserveY)
	default:
		return safeBigInt(r.Reserve0), safeBigInt(r.Reserve1)
	}
}

// estimateV3Reserves converts V3 concentrated liquidity to approximate virtual reserves.
// Virtual reserve0 ≈ L / sqrtP, Virtual reserve1 ≈ L * sqrtP (in Q96 format)
func (f *LiquidityFilter) estimateV3Reserves(r *OnchainReserveData) (*big.Int, *big.Int) {
	liq := safeBigInt(r.Liquidity)
	sqrtP := safeBigInt(r.SqrtPriceX96)

	if liq.Sign() <= 0 || sqrtP.Sign() <= 0 {
		return big.NewInt(0), big.NewInt(0)
	}

	q96 := new(big.Int).Lsh(big.NewInt(1), 96) // 2^96

	// reserve0 ≈ L * 2^96 / sqrtP
	r0 := new(big.Int).Mul(liq, q96)
	r0.Div(r0, sqrtP)

	// reserve1 ≈ L * sqrtP / 2^96
	r1 := new(big.Int).Mul(liq, sqrtP)
	r1.Div(r1, q96)

	return r0, r1
}

// calculateLiquidityUSD estimates the total liquidity in USD for a pool.
// Returns -1 if the pair can't be priced (unknown tokens — keep active).
func (f *LiquidityFilter) calculateLiquidityUSD(
	token0, token1 common.Address,
	decimals0, decimals1 uint8,
	reserve0, reserve1 *big.Int,
	nativePrice decimal.Decimal,
) decimal.Decimal {
	if reserve0 == nil || reserve1 == nil {
		return decimal.Zero
	}

	two := decimal.NewFromInt(2)

	// Strategy 1: Token0 is a stablecoin
	if dec0, ok := f.cfg.Stablecoins[token0]; ok {
		if reserve0.Sign() <= 0 {
			return decimal.Zero
		}
		r0 := decimal.NewFromBigInt(reserve0, -int32(dec0))
		return r0.Mul(two)
	}

	// Strategy 2: Token1 is a stablecoin
	if dec1, ok := f.cfg.Stablecoins[token1]; ok {
		if reserve1.Sign() <= 0 {
			return decimal.Zero
		}
		r1 := decimal.NewFromBigInt(reserve1, -int32(dec1))
		return r1.Mul(two)
	}

	// Strategy 3: Token0 is wrapped native (WETH)
	if token0 == f.cfg.NativeTokenAddr && nativePrice.IsPositive() {
		if reserve0.Sign() <= 0 {
			return decimal.Zero
		}
		r0 := decimal.NewFromBigInt(reserve0, -int32(decimals0))
		return r0.Mul(nativePrice).Mul(two)
	}

	// Strategy 4: Token1 is wrapped native (WETH)
	if token1 == f.cfg.NativeTokenAddr && nativePrice.IsPositive() {
		if reserve1.Sign() <= 0 {
			return decimal.Zero
		}
		r1 := decimal.NewFromBigInt(reserve1, -int32(decimals1))
		return r1.Mul(nativePrice).Mul(two)
	}

	// Strategy 5: Token0 is WBTC (hardcoded ~$100K price estimate)
	if f.cfg.WBTCAddr != (common.Address{}) && token0 == f.cfg.WBTCAddr {
		if reserve0.Sign() <= 0 {
			return decimal.Zero
		}
		btcPrice := decimal.NewFromInt(100000) // conservative estimate
		r0 := decimal.NewFromBigInt(reserve0, -int32(decimals0))
		return r0.Mul(btcPrice).Mul(two)
	}

	// Strategy 6: Token1 is WBTC
	if f.cfg.WBTCAddr != (common.Address{}) && token1 == f.cfg.WBTCAddr {
		if reserve1.Sign() <= 0 {
			return decimal.Zero
		}
		btcPrice := decimal.NewFromInt(100000)
		r1 := decimal.NewFromBigInt(reserve1, -int32(decimals1))
		return r1.Mul(btcPrice).Mul(two)
	}

	// Can't price this pair — return -1 to signal "keep active, don't filter"
	return decimal.NewFromInt(-1)
}

//  CHAIN-SPECIFIC CONFIGURATIONS

// ArbitrumFilterConfig returns LiquidityFilterConfig for Arbitrum.
func ArbitrumFilterConfig(minLiqUSD decimal.Decimal) LiquidityFilterConfig {
	stables := map[common.Address]uint8{
		common.HexToAddress("0xaf88d065e77c8cC2239327C5EDb3A432268e5831"): 6,  // USDC
		common.HexToAddress("0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8"): 6,  // USDC.e
		common.HexToAddress("0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9"): 6,  // USDT
		common.HexToAddress("0xDA10009cBd5D07dd0CeCc66161FC93D7c9000da1"): 18, // DAI
	}

	return LiquidityFilterConfig{
		ChainName:       "arbitrum",
		MinLiquidityUSD: minLiqUSD,
		Interval:        10 * time.Minute,
		ScanBatchSize:   400,
		NativeTokenAddr: common.HexToAddress("0x82aF49447D8a07e3bd95BD0d56f35241523fBab1"), // WETH
		Stablecoins:     stables,
		WBTCAddr:        common.HexToAddress("0x2f2a2543B76A4166549F7AaB2e75Bef0aefC5B0f"), // WBTC
	}
}

// BaseFilterConfig returns LiquidityFilterConfig for Base.
func BaseFilterConfig(minLiqUSD decimal.Decimal) LiquidityFilterConfig {
	// Include all major stablecoins on Base for accurate USD liquidity estimation.
	// Missing USDT/DAI caused pools paired with these tokens to be undervalued or skipped.
	stables := map[common.Address]uint8{
		common.HexToAddress("0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"): 6,  // USDC (native)
		common.HexToAddress("0xd9aAEc86B65D86f6A7B5B1b0c42FFA531710b6CA"): 6,  // USDbC (bridged)
		common.HexToAddress("0x50c5725949A6F0c72E6C4a641F24049A917DB0Cb"): 18, // DAI
		common.HexToAddress("0xfde4C96c8593536E31F229EA8f37b2ADa2699bb2"): 6,  // USDT (Base)
	}

	return LiquidityFilterConfig{
		ChainName:       "base",
		MinLiquidityUSD: minLiqUSD,
		Interval:        10 * time.Minute,
		ScanBatchSize:   400,
		NativeTokenAddr: common.HexToAddress("0x4200000000000000000000000000000000000006"), // WETH
		Stablecoins:     stables,
		WBTCAddr:        common.HexToAddress("0xcbB7C0000aB88B473b1f5aFd9ef808440eed33Bf"), // cbBTC on Base
	}
}

// AvalancheFilterConfig returns LiquidityFilterConfig for Avalanche C-Chain.
func AvalancheFilterConfig(minLiqUSD decimal.Decimal) LiquidityFilterConfig {
	stables := map[common.Address]uint8{
		common.HexToAddress("0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E"): 6,  // USDC (native)
		common.HexToAddress("0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7"): 6,  // USDT (native)
		common.HexToAddress("0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664"): 6,  // USDC.e (bridged)
		common.HexToAddress("0xc7198437980c041c805A1EDcbA50c1Ce5db95118"): 6,  // USDT.e (bridged)
		common.HexToAddress("0xd586E7F844cEa2F87f50152665BCbc2C279D8d70"): 18, // DAI.e
	}

	return LiquidityFilterConfig{
		ChainName:       "avalanche",
		MinLiquidityUSD: minLiqUSD,
		Interval:        10 * time.Minute,
		ScanBatchSize:   400,
		NativeTokenAddr: common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7"), // WAVAX
		Stablecoins:     stables,
		WBTCAddr:        common.HexToAddress("0x50b7545627a5162F82A992c33b87aDc75187B218"), // WBTC.e
	}
}

// PoolTypeToString converts pool type to DEX name string for DB storage.
func PoolTypeToString(poolType uint8) string {
	switch poolType {
	case 0:
		return "uniswap_v2"
	case 1:
		return "uniswap_v3"
	case 2:
		return "solidly"
	case 3:
		return "algebra"
	case 4:
		return "traderjoe_lb"
	case 5:
		return "balancer_v3"
	default:
		return "unknown"
	}
}

// getDefaultNativePrice returns a chain-specific fallback native token price in USD.
// Used when the real-time price from StateManager is unavailable.
// These are conservative estimates to prevent illiquid pools from passing the filter.
func getDefaultNativePrice(chainName string) decimal.Decimal {
	switch chainName {
	case "base", "arbitrum", "optimism", "linea", "scroll", "zksync", "blast", "mode", "fraxtal":
		return decimal.NewFromInt(2000) // ETH chains
	case "avalanche":
		return decimal.NewFromInt(25) // AVAX
	case "bsc":
		return decimal.NewFromInt(300) // BNB
	case "polygon":
		return decimal.NewFromInt(1) // MATIC/POL
	case "fantom":
		return decimal.NewFromInt(1) // FTM
	case "sonic":
		return decimal.RequireFromString("0.50") // S token
	case "gnosis":
		return decimal.NewFromInt(1) // xDAI
	case "celo":
		return decimal.NewFromInt(1) // CELO
	case "flare":
		return decimal.NewFromInt(1) // FLR
	default:
		return decimal.NewFromInt(100) // conservative fallback
	}
}
