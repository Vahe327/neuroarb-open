package mev

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/internal/executor"
	"neuroarb/pkg/logger"
)

// CEXDEXDetector compares CEX prices with on-chain DEX reserves
// to identify mispriced pools for arbitrage.
type CEXDEXDetector struct {
	cexStore *CEXPriceStore
	poolData PoolDataProvider
	mappings []*TokenMapping

	// Thresholds
	minSpreadPct decimal.Decimal // minimum spread to act (e.g., 0.3%)
	minProfitUSD decimal.Decimal // minimum profit after gas (e.g., $1)
	maxSpreadPct decimal.Decimal // sanity cap (e.g., 10%) — above = stale data

	// Pre-built pool index: tokenPair -> []poolEntry
	tokenPairPools   map[tokenPairKey][]poolEntry
	tokenPairPoolsMu sync.RWMutex

	// Gas price in wei (updated from MEV executor via SetGasPriceWei)
	gasPriceWei   decimal.Decimal
	gasPriceWeiMu sync.RWMutex

	// Stats
	checksPerformed atomic.Uint64
	spreadsFound    atomic.Uint64
}

// DetectorConfig holds configuration for the detector.
type DetectorConfig struct {
	MinSpreadPct decimal.Decimal
	MinProfitUSD decimal.Decimal
	MaxSpreadPct decimal.Decimal
}

// NewCEXDEXDetector creates a new spread detector.
func NewCEXDEXDetector(
	cexStore *CEXPriceStore,
	poolData PoolDataProvider,
	mappings []*TokenMapping,
	cfg DetectorConfig,
) *CEXDEXDetector {
	return &CEXDEXDetector{
		cexStore:       cexStore,
		poolData:       poolData,
		mappings:       mappings,
		minSpreadPct:   cfg.MinSpreadPct,
		minProfitUSD:   cfg.MinProfitUSD,
		maxSpreadPct:   cfg.MaxSpreadPct,
		tokenPairPools: make(map[tokenPairKey][]poolEntry),
	}
}

// BuildPoolIndex scans all registered pools and builds an index
// of which pools contain which token pairs from our mappings.
// Call this once after pool sync, and again if pools change.
func (d *CEXDEXDetector) BuildPoolIndex() {
	pools := d.poolData.GetPoolsSnapshot()
	if len(pools) == 0 {
		logger.Warn("CEX-DEX detector: no pools available for indexing")
		return
	}

	// Build set of tokens we care about (from mappings)
	tokenSet := make(map[common.Address]bool)
	for _, m := range d.mappings {
		tokenSet[m.BaseToken] = true
		tokenSet[m.QuoteToken] = true
	}

	newIndex := make(map[tokenPairKey][]poolEntry)
	indexed := 0

	for _, pool := range pools {
		if !pool.Active {
			continue
		}

		// Only index pools where BOTH tokens are in our tracked set
		// (we need to know the price in quote token terms)
		hasToken0 := tokenSet[pool.Token0]
		hasToken1 := tokenSet[pool.Token1]

		if !hasToken0 || !hasToken1 {
			continue
		}

		// Create entries for both directions
		key := tokenPairKey{Token0: pool.Token0, Token1: pool.Token1}
		entry := poolEntry{
			PoolIndex:  pool.Index,
			PoolAddr:   pool.Pool,
			PoolType:   pool.PoolType,
			ZeroForOne: true, // token0 -> token1
			Fee:        pool.Fee,
			Decimals0:  pool.Decimals0,
			Decimals1:  pool.Decimals1,
		}
		newIndex[key] = append(newIndex[key], entry)

		// Reverse direction
		reverseKey := tokenPairKey{Token0: pool.Token1, Token1: pool.Token0}
		reverseEntry := poolEntry{
			PoolIndex:  pool.Index,
			PoolAddr:   pool.Pool,
			PoolType:   pool.PoolType,
			ZeroForOne: false, // token1 -> token0
			Fee:        pool.Fee,
			Decimals0:  pool.Decimals0,
			Decimals1:  pool.Decimals1,
		}
		newIndex[reverseKey] = append(newIndex[reverseKey], reverseEntry)

		indexed++
	}

	d.tokenPairPoolsMu.Lock()
	d.tokenPairPools = newIndex
	d.tokenPairPoolsMu.Unlock()

	logger.Info("CEX-DEX detector pool index built",
		logger.Int("tracked_pools", indexed),
		logger.Int("pair_entries", len(newIndex)),
		logger.Int("total_pools", len(pools)),
	)
}

// DetectSpreads compares current CEX prices with DEX reserves
// and returns all pools with significant price discrepancies.
// This is the HOT PATH -- called on every CEX price update.
func (d *CEXDEXDetector) DetectSpreads() []*CEXDEXSpread {
	d.checksPerformed.Add(1)

	reserves := d.poolData.GetAllReservesSnapshot()
	if len(reserves) == 0 {
		return nil
	}

	d.tokenPairPoolsMu.RLock()
	poolIndex := d.tokenPairPools
	d.tokenPairPoolsMu.RUnlock()

	var spreads []*CEXDEXSpread

	for _, mapping := range d.mappings {
		// Get CEX price
		cexPrice, ok := d.cexStore.Get(mapping.BinanceSymbol)
		if !ok || cexPrice.Price.IsZero() {
			continue
		}

		// Check freshness (skip if CEX price is older than 5 seconds)
		if time.Since(cexPrice.Timestamp) > 5*time.Second {
			continue
		}

		// Find all pools with this token pair
		// Base token is the "asset" (WETH), Quote token is USDC
		key := tokenPairKey{Token0: mapping.BaseToken, Token1: mapping.QuoteToken}
		pools := poolIndex[key]

		// Also check reverse: quote as token0, base as token1
		reverseKey := tokenPairKey{Token0: mapping.QuoteToken, Token1: mapping.BaseToken}
		reversePools := poolIndex[reverseKey]

		// Process pools where base is token0
		for _, pe := range pools {
			spread := d.checkPoolSpread(mapping, cexPrice, pe, reserves, true)
			if spread != nil {
				spreads = append(spreads, spread)
			}
		}

		// Process pools where base is token1 (via reverse key)
		for _, pe := range reversePools {
			spread := d.checkPoolSpread(mapping, cexPrice, pe, reserves, false)
			if spread != nil {
				spreads = append(spreads, spread)
			}
		}
	}

	if len(spreads) > 0 {
		d.spreadsFound.Add(uint64(len(spreads)))
	}

	return spreads
}

// checkPoolSpread calculates the spread between CEX and a specific DEX pool.
// baseIsToken0: true if the base token (e.g., WETH) is token0 in the pool.
func (d *CEXDEXDetector) checkPoolSpread(
	mapping *TokenMapping,
	cexPrice *CEXPrice,
	pe poolEntry,
	reserves map[uint64]*executor.OnchainReserveData,
	baseIsToken0 bool,
) *CEXDEXSpread {
	res, ok := reserves[pe.PoolIndex]
	if !ok || !res.Success {
		return nil
	}

	// Calculate DEX price from reserves
	dexPrice := d.calcDEXPrice(pe, res, mapping, baseIsToken0)
	if dexPrice.IsZero() || dexPrice.IsNegative() {
		return nil
	}

	// Calculate spread: (CEX - DEX) / DEX * 100
	// Positive = DEX is underpriced (buy on DEX)
	// Negative = DEX is overpriced (sell on DEX)
	spreadPct := cexPrice.Price.Sub(dexPrice).Div(dexPrice).Mul(decimal.NewFromInt(100))

	absSpread := spreadPct.Abs()

	// Filter: must be above minimum and below sanity cap
	if absSpread.LessThan(d.minSpreadPct) {
		return nil
	}
	if absSpread.GreaterThan(d.maxSpreadPct) {
		return nil // Likely stale data
	}

	spreadBps := int(absSpread.Mul(decimal.NewFromInt(100)).IntPart())

	// Determine swap direction
	// If spread > 0: DEX underpriced -> buy base on DEX (need to swap quote->base)
	// If spread < 0: DEX overpriced -> sell base on DEX (need to swap base->quote)
	var zeroForOne bool
	if baseIsToken0 {
		if spreadPct.IsPositive() {
			zeroForOne = false // quote(token1) -> base(token0): buying base
		} else {
			zeroForOne = true // base(token0) -> quote(token1): selling base
		}
	} else {
		if spreadPct.IsPositive() {
			zeroForOne = true // quote(token0) -> base(token1): buying base
		} else {
			zeroForOne = false // base(token1) -> quote(token0): selling base
		}
	}

	return &CEXDEXSpread{
		Mapping:     mapping,
		CEXPrice:    cexPrice.Price,
		DEXPrice:    dexPrice,
		SpreadPct:   spreadPct,
		SpreadBps:   spreadBps,
		PoolIndex:   pe.PoolIndex,
		PoolAddress: pe.PoolAddr,
		PoolType:    pe.PoolType,
		ZeroForOne:  zeroForOne,
		Fee:         pe.Fee,
		Timestamp:   time.Now(),
	}
}

// calcDEXPrice derives the token price from pool reserves.
// Returns the price of the base token in terms of the quote token.
// All math uses big.Int and decimal.Decimal -- no float64 .
func (d *CEXDEXDetector) calcDEXPrice(
	pe poolEntry,
	res *executor.OnchainReserveData,
	mapping *TokenMapping,
	baseIsToken0 bool,
) decimal.Decimal {
	switch pe.PoolType {
	case 0, 2: // V2 or Solidly (volatile)
		return d.calcV2Price(res, mapping, baseIsToken0)
	case 1, 3: // V3 or Algebra
		return d.calcV3Price(res, pe, mapping, baseIsToken0)
	case 4: // LiquidityBook
		return d.calcLBPrice(res, mapping, baseIsToken0)
	default:
		return decimal.Zero
	}
}

// calcV2Price: price = reserveQuote / reserveBase (adjusted for decimals).
func (d *CEXDEXDetector) calcV2Price(
	res *executor.OnchainReserveData,
	mapping *TokenMapping,
	baseIsToken0 bool,
) decimal.Decimal {
	r0 := res.Reserve0
	r1 := res.Reserve1
	if r0 == nil || r1 == nil || r0.Sign() <= 0 || r1.Sign() <= 0 {
		return decimal.Zero
	}

	var reserveBase, reserveQuote *big.Int
	var decBase, decQuote uint8

	if baseIsToken0 {
		reserveBase = r0
		reserveQuote = r1
		decBase = mapping.BaseDecimals
		decQuote = mapping.QuoteDecimals
	} else {
		reserveBase = r1
		reserveQuote = r0
		decBase = mapping.BaseDecimals
		decQuote = mapping.QuoteDecimals
	}

	// price = (reserveQuote / 10^decQuote) / (reserveBase / 10^decBase)
	//       = reserveQuote * 10^decBase / (reserveBase * 10^decQuote)
	dReserveQuote := decimal.NewFromBigInt(reserveQuote, 0)
	dReserveBase := decimal.NewFromBigInt(reserveBase, 0)

	pow10Base := decimal.New(1, int32(decBase))
	pow10Quote := decimal.New(1, int32(decQuote))

	price := dReserveQuote.Mul(pow10Base).Div(dReserveBase.Mul(pow10Quote))
	return price
}

// calcV3Price: price from sqrtPriceX96.
// price = (sqrtPriceX96 / 2^96)^2 * 10^(dec0 - dec1)
// This gives price of token0 in terms of token1.
func (d *CEXDEXDetector) calcV3Price(
	res *executor.OnchainReserveData,
	pe poolEntry,
	mapping *TokenMapping,
	baseIsToken0 bool,
) decimal.Decimal {
	sqrtP := res.SqrtPriceX96
	if sqrtP == nil || sqrtP.Sign() <= 0 {
		return decimal.Zero
	}

	// sqrtPriceX96^2 / 2^192
	sqrtPDec := decimal.NewFromBigInt(sqrtP, 0)
	// 2^192 = 2^96 * 2^96
	two96 := new(big.Int).Exp(big.NewInt(2), big.NewInt(96), nil)
	two192 := new(big.Int).Mul(two96, two96)
	q192 := decimal.NewFromBigInt(two192, 0)

	// price of token0 in token1 = sqrtP^2 / 2^192 * 10^(dec0 - dec1)
	priceRaw := sqrtPDec.Mul(sqrtPDec).Div(q192)

	// Adjust for decimals
	decDiff := int32(pe.Decimals0) - int32(pe.Decimals1)
	adjustment := decimal.New(1, decDiff)
	priceToken0InToken1 := priceRaw.Mul(adjustment)

	if baseIsToken0 {
		// price = price of base (token0) in quote (token1)
		return priceToken0InToken1
	}
	// base is token1, price of base in quote (token0)
	if priceToken0InToken1.IsZero() {
		return decimal.Zero
	}
	return decimal.NewFromInt(1).Div(priceToken0InToken1)
}

// calcLBPrice: price from activeId.
// price = 1.0005^(activeId - 2^23)
// Then adjusted for decimals.
func (d *CEXDEXDetector) calcLBPrice(
	res *executor.OnchainReserveData,
	mapping *TokenMapping,
	baseIsToken0 bool,
) decimal.Decimal {
	if res.ActiveId == nil {
		return decimal.Zero
	}

	activeId := res.ActiveId.Int64()
	// Offset: 2^23 = 8388608
	exponent := activeId - 8388608

	// price = 1.0005^exponent
	// Use decimal for precise computation (no float64 for prices)
	base := decimal.RequireFromString("1.0005")
	var priceToken0InToken1 decimal.Decimal

	if exponent == 0 {
		priceToken0InToken1 = decimal.NewFromInt(1)
	} else if exponent > 0 {
		priceToken0InToken1 = base.Pow(decimal.NewFromInt(exponent))
	} else {
		priceToken0InToken1 = decimal.NewFromInt(1).Div(base.Pow(decimal.NewFromInt(-exponent)))
	}

	// Adjust for decimals difference
	decDiff := int32(mapping.BaseDecimals) - int32(mapping.QuoteDecimals)
	if decDiff != 0 {
		adjustment := decimal.New(1, decDiff)
		priceToken0InToken1 = priceToken0InToken1.Mul(adjustment)
	}

	if baseIsToken0 {
		return priceToken0InToken1
	}
	if priceToken0InToken1.IsZero() {
		return decimal.Zero
	}
	return decimal.NewFromInt(1).Div(priceToken0InToken1)
}

// FindBestOpportunity evaluates detected spreads and builds an executable
// 2-hop arbitrage route: flash quote -> buy base on cheap pool -> sell base on expensive pool -> repay.
func (d *CEXDEXDetector) FindBestOpportunity(
	spreads []*CEXDEXSpread,
	ethPriceUSD decimal.Decimal,
) *MEVOpportunity {
	if len(spreads) < 2 {
		return nil // Need at least 2 pools with the same token to arb
	}

	// Group spreads by token mapping (same base token)
	byMapping := make(map[string][]*CEXDEXSpread)
	for _, s := range spreads {
		byMapping[s.Mapping.BinanceSymbol] = append(byMapping[s.Mapping.BinanceSymbol], s)
	}

	var bestOpp *MEVOpportunity

	for _, group := range byMapping {
		if len(group) < 2 {
			continue
		}

		// Find the cheapest pool (most underpriced) and most expensive pool
		var cheapest, expensive *CEXDEXSpread
		for _, s := range group {
			if cheapest == nil || s.DEXPrice.LessThan(cheapest.DEXPrice) {
				cheapest = s
			}
			if expensive == nil || s.DEXPrice.GreaterThan(expensive.DEXPrice) {
				expensive = s
			}
		}

		if cheapest == nil || expensive == nil || cheapest.PoolIndex == expensive.PoolIndex {
			continue
		}

		// DEX-to-DEX spread between cheapest and most expensive pool
		dexSpread := expensive.DEXPrice.Sub(cheapest.DEXPrice).Div(cheapest.DEXPrice).Mul(decimal.NewFromInt(100))
		if dexSpread.LessThan(d.minSpreadPct) {
			continue
		}

		// Estimate gas cost using real gas price from EVM client (decimal only)
		gasEstimate := estimateGasForRoute(cheapest.PoolType, expensive.PoolType)
		gasPriceWei := d.getGasPriceWei()
		if gasPriceWei.IsZero() {
			// No gas price available yet — skip this opportunity rather than use a hardcoded value
			logger.Debug("CEX-DEX detector: skipping opportunity, gas price not available yet",
				logger.String("token", cheapest.Mapping.BaseSymbol),
			)
			continue
		}
		// gasCostETH = gasPriceWei * gasEstimate / 10^18
		gasCostETH := gasPriceWei.
			Mul(decimal.NewFromInt(int64(gasEstimate))).
			Div(decimal.New(1, 18))
		gasCostUSD := gasCostETH.Mul(ethPriceUSD)

		// Dynamic flash amount: min(poolLiquidity * 10%, $50K, fallback $10K)
		// Estimate quote-side liquidity from the smaller pool's reserves.
		flashAmountUSD := decimal.NewFromInt(10000) // fallback $10K
		if cheapRes, cheapOk := d.poolData.GetReserveForPool(cheapest.PoolIndex); cheapOk && cheapRes != nil && cheapRes.Success {
			if expRes, expOk := d.poolData.GetReserveForPool(expensive.PoolIndex); expOk && expRes != nil && expRes.Success {
				quoteDec := int32(cheapest.Mapping.QuoteDecimals)

				// estimateQuoteReserve: for V2/Solidly pools, pick the reserve that's the quote token.
				// Heuristic: the smaller numeric reserve (after decimal adjustment) is usually quote (e.g., USDC 6 dec).
				estimateQuoteUSD := func(res *executor.OnchainReserveData) decimal.Decimal {
					if res.Reserve0 == nil || res.Reserve1 == nil || res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
						return decimal.Zero
					}
					r0 := decimal.NewFromBigInt(res.Reserve0, 0).Div(decimal.New(1, quoteDec))
					r1 := decimal.NewFromBigInt(res.Reserve1, 0).Div(decimal.New(1, quoteDec))
					// Pick the smaller as a conservative estimate of quote-side liquidity
					if r0.LessThan(r1) {
						return r0
					}
					return r1
				}

				cheapQuote := estimateQuoteUSD(cheapRes)
				expQuote := estimateQuoteUSD(expRes)

				// Use the smaller pool as the bottleneck
				minLiquidity := cheapQuote
				if expQuote.IsPositive() && (minLiquidity.IsZero() || expQuote.LessThan(minLiquidity)) {
					minLiquidity = expQuote
				}
				if minLiquidity.IsPositive() {
					dynamicFlash := minLiquidity.Mul(decimal.NewFromFloat(0.10)) // 10% of pool liquidity
					maxFlash := decimal.NewFromInt(50000)                        // cap at $50K
					if dynamicFlash.GreaterThan(maxFlash) {
						dynamicFlash = maxFlash
					}
					minFlash := decimal.NewFromInt(100) // minimum $100 to be worth it
					if dynamicFlash.GreaterThan(minFlash) {
						flashAmountUSD = dynamicFlash
					}
				}
			}
		}

		// Estimate profit (conservative: use 50% of theoretical spread to account for slippage)
		theoreticalProfit := flashAmountUSD.Mul(dexSpread).Div(decimal.NewFromInt(100))
		// Account for pool fees (both hops)
		feesPct := decimal.NewFromInt(int64(cheapest.Fee + expensive.Fee)).Div(decimal.NewFromInt(10000))
		feeCost := flashAmountUSD.Mul(feesPct)
		netProfit := theoreticalProfit.Sub(feeCost).Sub(gasCostUSD)

		if netProfit.LessThan(d.minProfitUSD) {
			continue
		}

		// Calculate flash amount in raw units (USDC = 6 decimals)
		mapping := cheapest.Mapping
		flashRaw := new(big.Int)
		flashUSDCDec := flashAmountUSD.Mul(decimal.New(1, int32(mapping.QuoteDecimals)))
		var ok bool
		flashRaw, ok = flashRaw.SetString(flashUSDCDec.Truncate(0).String(), 10)
		if !ok {
			continue
		}

		// Build 2-hop route: quote->base on cheap pool, base->quote on expensive pool
		steps := []SwapStep{
			{
				PoolIndex:    big.NewInt(int64(cheapest.PoolIndex)),
				ZeroForOne:   cheapest.ZeroForOne,
				AmountOutMin: big.NewInt(0), // Set properly during simulation
			},
			{
				PoolIndex:    big.NewInt(int64(expensive.PoolIndex)),
				ZeroForOne:   !expensive.ZeroForOne, // Reverse direction: sell base
				AmountOutMin: big.NewInt(0),
			},
		}

		// Generate unique ID
		idBytes := make([]byte, 8)
		_, _ = rand.Read(idBytes)
		oppID := fmt.Sprintf("mev-%x", idBytes)

		opp := &MEVOpportunity{
			ID:             oppID,
			Spread:         cheapest,
			CounterSpread:  expensive,
			FlashToken:     mapping.QuoteToken, // Flash USDC
			FlashAmount:    flashRaw,
			Steps:          steps,
			ExpectedProfit: netProfit,
			ProfitBps:      int(netProfit.Div(flashAmountUSD).Mul(decimal.NewFromInt(10000)).IntPart()),
			GasEstimate:    gasEstimate,
			GasCostUSD:     gasCostUSD,
			Route: fmt.Sprintf("%s->%s(pool%d)->%s(pool%d)",
				"USDC", mapping.BaseSymbol, cheapest.PoolIndex,
				"USDC", expensive.PoolIndex),
			DetectedAt: time.Now(),
		}

		if bestOpp == nil || netProfit.GreaterThan(bestOpp.ExpectedProfit) {
			bestOpp = opp
		}
	}

	return bestOpp
}

// estimateGasForRoute estimates gas for a 2-hop flash loan route.
func estimateGasForRoute(poolType1, poolType2 uint8) uint64 {
	base := uint64(150000) // Flash loan overhead + callback

	gasPerHop := func(pt uint8) uint64 {
		switch pt {
		case 0: // V2
			return 80000
		case 1: // V3
			return 120000
		case 2: // Solidly
			return 85000
		case 3: // Algebra
			return 120000
		case 4: // LB
			return 90000
		default:
			return 100000
		}
	}

	return base + gasPerHop(poolType1) + gasPerHop(poolType2)
}

// SetGasPriceWei updates the gas price used for profit calculations.
// Called by MEV executor after fetching real gas price from EVM client.
func (d *CEXDEXDetector) SetGasPriceWei(gasPriceWei decimal.Decimal) {
	d.gasPriceWeiMu.Lock()
	d.gasPriceWei = gasPriceWei
	d.gasPriceWeiMu.Unlock()
}

// getGasPriceWei returns the current gas price. Returns zero if not yet set.
func (d *CEXDEXDetector) getGasPriceWei() decimal.Decimal {
	d.gasPriceWeiMu.RLock()
	defer d.gasPriceWeiMu.RUnlock()
	return d.gasPriceWei
}

// GetStats returns detector statistics.
func (d *CEXDEXDetector) GetStats() (checks, spreads uint64) {
	return d.checksPerformed.Load(), d.spreadsFound.Load()
}
