package executor

import (
	"fmt"
	"math/big"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

//  ARBITRUM GRAPH — Token graph and route finding for on-chain arbitrage
//
//  Builds a graph from registered pools (OnchainPoolInfo) where nodes are
//  token addresses and edges are pools connecting them. Precomputes all
//  2-hop and 3-hop arbitrage cycles through base tokens (WETH, USDC, etc).
//  Evaluates precomputed routes against live reserves to find profitable
//  opportunities.

// Well-known Arbitrum token addresses
var (
	arbWETH  = common.HexToAddress("0x82aF49447D8a07e3bd95BD0d56f35241523fBab1")
	arbUSDC  = common.HexToAddress("0xaf88d065e77c8cC2239327C5EDb3A432268e5831")
	arbUSDCe = common.HexToAddress("0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8")
	arbUSDT  = common.HexToAddress("0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9")
	arbWBTC  = common.HexToAddress("0x2f2a2543B76A4166549F7AaB2e75Bef0aefC5B0f")
	arbARB   = common.HexToAddress("0x912CE59144191C1204E64559FE8253a0e49E6548")
)

// ArbitrumGraph represents a token graph built from registered pools.
// Nodes are token addresses, edges are pools connecting them.
type ArbitrumGraph struct {
	// adjacency: token -> list of edges to other tokens via pools
	adjacency map[common.Address][]GraphEdge
	mu        sync.RWMutex

	// Base tokens for flash loans (WETH, USDC, USDT, USDC.e)
	baseTokens []common.Address

	// Token info cache
	tokenDecimals map[common.Address]uint8
	tokenSymbols  map[common.Address]string

	// Pre-computed routes (rebuilt when pools change)
	routes   []PrecomputedRoute
	routesMu sync.RWMutex
}

// GraphEdge represents a connection between two tokens via a pool
type GraphEdge struct {
	PoolIndex  uint64
	Pool       common.Address
	PoolType   uint8
	OtherToken common.Address
	ZeroForOne bool // true if this token is token0 of the pool
	Fee        uint32
	Decimals0  uint8
	Decimals1  uint8
}

// NOTE: RouteStep is defined in arbitrum_math.go

// PrecomputedRoute is a pre-built route that can be evaluated against reserves
type PrecomputedRoute struct {
	BaseToken common.Address   // flash loan token (start and end)
	Steps     []RouteStep      // pool indices and directions
	Tokens    []common.Address // token at each step (length = steps+1)
	Label     string           // human-readable: "WETH->USDC(pool1)->WETH(pool2)"
}

// maxPrecomputedRoutes limits combinatorial explosion
const maxPrecomputedRoutes = 500_000

// NewArbitrumGraph creates a new graph initialized with Arbitrum base tokens.
func NewArbitrumGraph() *ArbitrumGraph {
	return &ArbitrumGraph{
		adjacency: make(map[common.Address][]GraphEdge),
		baseTokens: []common.Address{
			arbWETH, arbUSDC, arbUSDCe, arbUSDT, arbWBTC, arbARB,
		},
		tokenDecimals: make(map[common.Address]uint8),
		tokenSymbols: map[common.Address]string{
			arbWETH:  "WETH",
			arbUSDC:  "USDC",
			arbUSDCe: "USDC.e",
			arbUSDT:  "USDT",
			arbWBTC:  "WBTC",
			arbARB:   "ARB",
		},
		routes: make([]PrecomputedRoute, 0),
	}
}

// BuildFromPools builds the token graph from a list of on-chain pool info.
// After building adjacency lists, it precomputes arbitrage routes.
func (g *ArbitrumGraph) BuildFromPools(pools []OnchainPoolInfo) {
	g.mu.Lock()

	// Clear existing adjacency
	g.adjacency = make(map[common.Address][]GraphEdge)

	for i := range pools {
		pool := &pools[i]
		if !pool.Active {
			continue
		}

		// Edge from token0 -> token1
		g.adjacency[pool.Token0] = append(g.adjacency[pool.Token0], GraphEdge{
			PoolIndex:  pool.Index,
			Pool:       pool.Pool,
			PoolType:   pool.PoolType,
			OtherToken: pool.Token1,
			ZeroForOne: true,
			Fee:        pool.Fee,
			Decimals0:  pool.Decimals0,
			Decimals1:  pool.Decimals1,
		})

		// Edge from token1 -> token0
		g.adjacency[pool.Token1] = append(g.adjacency[pool.Token1], GraphEdge{
			PoolIndex:  pool.Index,
			Pool:       pool.Pool,
			PoolType:   pool.PoolType,
			OtherToken: pool.Token0,
			ZeroForOne: false,
			Fee:        pool.Fee,
			Decimals0:  pool.Decimals0,
			Decimals1:  pool.Decimals1,
		})

		// Store decimals
		g.tokenDecimals[pool.Token0] = pool.Decimals0
		g.tokenDecimals[pool.Token1] = pool.Decimals1
	}

	g.mu.Unlock()

	// Precompute routes after building adjacency
	g.precomputeRoutes()
}

// precomputeRoutes finds all 2-hop and 3-hop cycles through base tokens.
// Called once when pools change, NOT every block.
func (g *ArbitrumGraph) precomputeRoutes() {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var routes []PrecomputedRoute
	seen := make(map[string]struct{}) // deduplicate by sorted pool indices
	twoHop := 0
	threeHop := 0

	for _, baseToken := range g.baseTokens {
		neighbors := g.adjacency[baseToken]
		if len(neighbors) == 0 {
			continue
		}

		// 2-hop routes: B -> X -> B (via two different pools)
		// Group edges by the intermediate token X
		edgesByTarget := make(map[common.Address][]GraphEdge)
		for _, edge := range neighbors {
			edgesByTarget[edge.OtherToken] = append(edgesByTarget[edge.OtherToken], edge)
		}

		for intermediateToken, outEdges := range edgesByTarget {
			// Find edges from X back to B
			returnEdges := g.adjacency[intermediateToken]
			for _, returnEdge := range returnEdges {
				if returnEdge.OtherToken != baseToken {
					continue
				}
				// For each pair of (outEdge B->X, returnEdge X->B) with different pools
				for _, outEdge := range outEdges {
					if outEdge.Pool == returnEdge.Pool {
						continue // Can't arb same pool against itself
					}

					// Deduplicate: sort pool indices for canonical key
					routeKey := canonicalRouteKey(outEdge.PoolIndex, returnEdge.PoolIndex)
					if _, exists := seen[routeKey]; exists {
						continue
					}
					seen[routeKey] = struct{}{}

					label := fmt.Sprintf("%s->%s(%d)->%s(%d)",
						g.getTokenSymbol(baseToken),
						g.getTokenSymbol(intermediateToken), outEdge.PoolIndex,
						g.getTokenSymbol(baseToken), returnEdge.PoolIndex,
					)

					routes = append(routes, PrecomputedRoute{
						BaseToken: baseToken,
						Steps: []RouteStep{
							{PoolIndex: outEdge.PoolIndex, ZeroForOne: outEdge.ZeroForOne},
							{PoolIndex: returnEdge.PoolIndex, ZeroForOne: returnEdge.ZeroForOne},
						},
						Tokens: []common.Address{baseToken, intermediateToken, baseToken},
						Label:  label,
					})
					twoHop++

					if len(routes) >= maxPrecomputedRoutes {
						goto done
					}
				}
			}
		}

		// 3-hop routes: B -> X -> Y -> B
		for _, edgeBX := range neighbors {
			tokenX := edgeBX.OtherToken
			if tokenX == baseToken {
				continue
			}

			neighborsX := g.adjacency[tokenX]
			for _, edgeXY := range neighborsX {
				tokenY := edgeXY.OtherToken
				if tokenY == baseToken || tokenY == tokenX {
					continue
				}

				// Check if Y has an edge back to B
				neighborsY := g.adjacency[tokenY]
				for _, edgeYB := range neighborsY {
					if edgeYB.OtherToken != baseToken {
						continue
					}

					// All three pools must be distinct
					if edgeBX.Pool == edgeXY.Pool || edgeBX.Pool == edgeYB.Pool || edgeXY.Pool == edgeYB.Pool {
						continue
					}

					routeKey := canonicalRouteKey(edgeBX.PoolIndex, edgeXY.PoolIndex, edgeYB.PoolIndex)
					if _, exists := seen[routeKey]; exists {
						continue
					}
					seen[routeKey] = struct{}{}

					label := fmt.Sprintf("%s->%s(%d)->%s(%d)->%s(%d)",
						g.getTokenSymbol(baseToken),
						g.getTokenSymbol(tokenX), edgeBX.PoolIndex,
						g.getTokenSymbol(tokenY), edgeXY.PoolIndex,
						g.getTokenSymbol(baseToken), edgeYB.PoolIndex,
					)

					routes = append(routes, PrecomputedRoute{
						BaseToken: baseToken,
						Steps: []RouteStep{
							{PoolIndex: edgeBX.PoolIndex, ZeroForOne: edgeBX.ZeroForOne},
							{PoolIndex: edgeXY.PoolIndex, ZeroForOne: edgeXY.ZeroForOne},
							{PoolIndex: edgeYB.PoolIndex, ZeroForOne: edgeYB.ZeroForOne},
						},
						Tokens: []common.Address{baseToken, tokenX, tokenY, baseToken},
						Label:  label,
					})
					threeHop++

					if len(routes) >= maxPrecomputedRoutes {
						goto done
					}
				}
			}
		}
	}

done:
	g.routesMu.Lock()
	g.routes = routes
	g.routesMu.Unlock()

	logger.Info("Precomputed routes for Arbitrum",
		logger.Int("total", len(routes)),
		logger.Int("two_hop", twoHop),
		logger.Int("three_hop", threeHop),
		logger.Int("base_tokens", len(g.baseTokens)),
	)
}

// canonicalRouteKey produces a deduplicated key from pool indices.
// For 2-hop routes, sorting is correct (both directions = same arb cycle).
// For 3+ hop routes, preserve order to keep direction (A→B→C != A→C→B).
func canonicalRouteKey(indices ...uint64) string {
	if len(indices) <= 2 {
		// 2-hop: sort for canonical dedup (both directions are equivalent)
		sorted := make([]uint64, len(indices))
		copy(sorted, indices)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		key := ""
		for i, idx := range sorted {
			if i > 0 {
				key += ","
			}
			key += fmt.Sprintf("%d", idx)
		}
		return key
	}
	// 3+ hop: preserve order (direction matters)
	key := ""
	for i, idx := range indices {
		if i > 0 {
			key += ","
		}
		key += fmt.Sprintf("%d", idx)
	}
	return key
}

// FindBestOpportunity evaluates all precomputed routes against current reserves
// and returns the best profitable opportunity, or nil if nothing is profitable.
func (g *ArbitrumGraph) FindBestOpportunity(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	ethPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	iterations int,
	l2GasPriceWei *big.Int,
	l1BaseFeeWei *big.Int,
) *ArbitrumOpportunity {
	g.routesMu.RLock()
	routesCopy := make([]PrecomputedRoute, len(g.routes))
	copy(routesCopy, g.routes)
	g.routesMu.RUnlock()

	if len(routesCopy) == 0 {
		return nil
	}

	var bestOpp *ArbitrumOpportunity
	bestProfitUSD := decimal.Zero

	for i := range routesCopy {
		route := &routesCopy[i]

		// 1. Check all pools have valid reserves
		allValid := true
		for _, step := range route.Steps {
			res, ok := reserves[step.PoolIndex]
			if !ok || res == nil || !res.Success {
				allValid = false
				break
			}
		}
		if !allValid {
			continue
		}

		// 2. Determine optimal flash amount and expected profit
		tokenPriceUSD := g.getTokenPriceUSD(route.BaseToken, ethPriceUSD)
		if tokenPriceUSD.IsZero() {
			continue
		}

		// Calculate max flash amount in token units from maxFlashUSD
		// maxFlashTokens = maxFlashUSD / tokenPriceUSD
		// Then scale to token raw units (18 decimals for most tokens)
		var baseDecimals uint8 = 18
		g.mu.RLock()
		if d, ok := g.tokenDecimals[route.BaseToken]; ok && d > 0 {
			baseDecimals = d
		}
		g.mu.RUnlock()

		decimalScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(baseDecimals)), nil)
		maxFlashTokensDec := maxFlashUSD.Div(tokenPriceUSD)
		maxFlashTokensWei := maxFlashTokensDec.Mul(decimal.NewFromBigInt(decimalScale, 0)).BigInt()

		// Quick check: is this a 2-hop V2-V2 route? Use analytical solution
		var optimalAmount *big.Int
		var profitWei *big.Int

		if len(route.Steps) == 2 && g.isBothV2(route.Steps, pools) {
			optimalAmount, profitWei = g.calcOptimalV2V2(route, reserves, pools, maxFlashTokensWei)
		} else {
			optimalAmount, profitWei = g.findOptimalAmount(route, reserves, pools, maxFlashTokensWei, iterations)
		}

		if optimalAmount == nil || profitWei == nil || profitWei.Sign() <= 0 {
			continue
		}

		// 3. Calculate profit in USD
		profitTokens := decimal.NewFromBigInt(profitWei, 0).Div(decimal.NewFromBigInt(decimalScale, 0))
		profitUSD := profitTokens.Mul(tokenPriceUSD)

		// 4. Deduct estimated gas cost (L2 execution + L1 data posting)
		gasEstimate := g.estimateGas(route.Steps, pools)
		gasCostUSD := g.estimateGasCostUSD(gasEstimate, ethPriceUSD, l2GasPriceWei, l1BaseFeeWei)
		netProfitUSD := profitUSD.Sub(gasCostUSD)

		// 5. Check minimum profit threshold
		if netProfitUSD.LessThanOrEqual(minProfitUSD) {
			continue
		}

		// 6. Track best opportunity
		if netProfitUSD.GreaterThan(bestProfitUSD) {
			bestProfitUSD = netProfitUSD

			steps := make([]SwapStepParam, len(route.Steps))
			for j, step := range route.Steps {
				// Calculate amountOutMin per step with 1% slippage
				steps[j] = SwapStepParam{
					PoolIndex:    new(big.Int).SetUint64(step.PoolIndex),
					ZeroForOne:   step.ZeroForOne,
					AmountOutMin: big.NewInt(0), // Will be set by contract simulation
				}
			}

			bestOpp = &ArbitrumOpportunity{
				FlashToken:     route.BaseToken,
				FlashAmount:    new(big.Int).Set(optimalAmount),
				Steps:          steps,
				ExpectedProfit: new(big.Int).Set(profitWei),
				ProfitUSD:      netProfitUSD,
				Route:          route.Label,
				GasEstimate:    gasEstimate,
			}
		}
	}

	return bestOpp
}

// isBothV2 checks if both steps in a route use V2-type pools (type 0 or 2)
func (g *ArbitrumGraph) isBothV2(steps []RouteStep, pools map[uint64]*OnchainPoolInfo) bool {
	for _, step := range steps {
		pool, ok := pools[step.PoolIndex]
		if !ok {
			return false
		}
		// V2 (0) and Solidly (2) both use constant product formula
		if pool.PoolType != 0 && pool.PoolType != 2 {
			return false
		}
	}
	return true
}

// calcOptimalV2V2 calculates the analytically optimal input for a 2-hop V2-V2 route.
// Uses the formula for optimal arbitrage amount between two constant-product pools.
//
// For pools A (reserveA0, reserveA1) and B (reserveB0, reserveB1) with fee factor f (e.g., 997/1000):
//
//	optimal = sqrt(f^2 * rA_in * rA_out * rB_in * rB_out) / (f * rA_out * rB_out + rA_in * rB_in)
//	simplified: we use binary search as fallback if analytical solution is tricky
//
// Returns (optimalAmount, profit) in raw token units, or (nil, nil) if unprofitable.
func (g *ArbitrumGraph) calcOptimalV2V2(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	maxAmount *big.Int,
) (*big.Int, *big.Int) {
	if len(route.Steps) != 2 {
		return nil, nil
	}

	// Get reserves for each pool
	res0 := reserves[route.Steps[0].PoolIndex]
	res1 := reserves[route.Steps[1].PoolIndex]
	pool0 := pools[route.Steps[0].PoolIndex]
	pool1 := pools[route.Steps[1].PoolIndex]
	if res0 == nil || res1 == nil || pool0 == nil || pool1 == nil {
		return nil, nil
	}

	// Determine reserves in the direction of the swap
	rA_in, rA_out := g.getDirectionalReserves(res0, route.Steps[0].ZeroForOne)
	rB_in, rB_out := g.getDirectionalReserves(res1, route.Steps[1].ZeroForOne)

	if rA_in == nil || rA_out == nil || rB_in == nil || rB_out == nil {
		return nil, nil
	}
	if rA_in.Sign() <= 0 || rA_out.Sign() <= 0 || rB_in.Sign() <= 0 || rB_out.Sign() <= 0 {
		return nil, nil
	}

	// Analytical optimal for 2-pool arb:
	// Let f1 = feeA/1000, f2 = feeB/1000
	// amountOut_A(x) = f1 * x * rA_out / (rA_in + f1 * x)
	// amountOut_B(y) = f2 * y * rB_out / (rB_in + f2 * y)
	// profit(x) = amountOut_B(amountOut_A(x)) - x
	//
	// Optimal x = (sqrt(f1*f2*rA_in*rA_out*rB_in*rB_out) - rA_in*rB_in) / (f1*rB_in + f1*f2*rA_out)
	// (simplified to avoid overflow, we use big.Int)

	// Compute: numerator = sqrt(f1*f2*rA_in*rA_out*rB_in*rB_out) - rA_in * rB_in * 1000000 / (feeA*feeB)
	// This gets complex, so we use a simpler binary search approach even for V2-V2
	// to avoid big.Int sqrt overflow issues. The binary search is fast (20 iterations).

	return g.binarySearchOptimal(route, reserves, pools, maxAmount, 20)
}

// findOptimalAmount uses binary search to find the optimal flash loan amount.
func (g *ArbitrumGraph) findOptimalAmount(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	maxAmount *big.Int,
	iterations int,
) (*big.Int, *big.Int) {
	return g.binarySearchOptimal(route, reserves, pools, maxAmount, iterations)
}

// binarySearchOptimal performs binary search over input amount to maximize profit.
func (g *ArbitrumGraph) binarySearchOptimal(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	maxAmount *big.Int,
	iterations int,
) (*big.Int, *big.Int) {
	if maxAmount == nil || maxAmount.Sign() <= 0 {
		return nil, nil
	}

	// Clamp iterations to prevent excessive computation
	if iterations <= 0 {
		iterations = 15
	}
	if iterations > 50 {
		iterations = 50
	}

	// First check if any profit exists at all with a small amount
	// Use 0.1% of maxAmount as lower bound
	low := new(big.Int).Div(maxAmount, big.NewInt(1000))
	if low.Sign() <= 0 {
		low = big.NewInt(1)
	}
	high := new(big.Int).Set(maxAmount)

	// Quick check: is there ANY profit at low bound?
	profitAtLow := g.simulateRoute(route, reserves, pools, low)
	if profitAtLow == nil || profitAtLow.Sign() <= 0 {
		// Try smaller amount
		tiny := new(big.Int).Div(maxAmount, big.NewInt(100000))
		if tiny.Sign() <= 0 {
			tiny = big.NewInt(1)
		}
		profitTiny := g.simulateRoute(route, reserves, pools, tiny)
		if profitTiny == nil || profitTiny.Sign() <= 0 {
			return nil, nil
		}
		low = tiny
	}

	bestAmount := new(big.Int).Set(low)
	bestProfit := g.simulateRoute(route, reserves, pools, low)
	if bestProfit == nil {
		return nil, nil
	}

	// Ternary search for maximum profit
	for i := 0; i < iterations; i++ {
		diff := new(big.Int).Sub(high, low)
		if diff.Cmp(big.NewInt(3)) < 0 {
			break
		}

		third := new(big.Int).Div(diff, big.NewInt(3))
		mid1 := new(big.Int).Add(low, third)
		mid2 := new(big.Int).Sub(high, third)

		profit1 := g.simulateRoute(route, reserves, pools, mid1)
		profit2 := g.simulateRoute(route, reserves, pools, mid2)

		// Handle nil profits (amount too large, pool exhausted)
		p1Sign := 0
		p2Sign := 0
		if profit1 != nil {
			p1Sign = profit1.Sign()
		}
		if profit2 != nil {
			p2Sign = profit2.Sign()
		}

		if p1Sign <= 0 && p2Sign <= 0 {
			// Both midpoints unprofitable: shrink from both sides, because the profitable
			// zone may lie between low and mid1.
			high = mid2
			low = mid1
			continue
		}

		if p1Sign > 0 && (profit1.Cmp(bestProfit) > 0) {
			bestAmount = new(big.Int).Set(mid1)
			bestProfit = new(big.Int).Set(profit1)
		}
		if p2Sign > 0 && (profit2.Cmp(bestProfit) > 0) {
			bestAmount = new(big.Int).Set(mid2)
			bestProfit = new(big.Int).Set(profit2)
		}

		if p1Sign <= 0 {
			// mid1 unprofitable, mid2 profitable — optimum is in [mid1, high]
			low = mid1
		} else if p2Sign <= 0 {
			// mid2 unprofitable, mid1 profitable — optimum is in [low, mid2]
			high = mid2
		} else if profit1.Cmp(profit2) < 0 {
			low = mid1
		} else {
			high = mid2
		}
	}

	if bestProfit.Sign() <= 0 {
		return nil, nil
	}

	return bestAmount, bestProfit
}

// Arbitrum safety divisors per pool type — applied per hop in simulateRoute.
// out = out - out/divisor. Lower divisor = larger margin.
var (
	arbSafetyDivisorV2      = big.NewInt(60) // ~1.67% per hop
	arbSafetyDivisorV3      = big.NewInt(40) // ~2.5% per hop
	arbSafetyDivisorSolidly = big.NewInt(40) // ~2.5% per hop
	arbSafetyDivisorAlgebra = big.NewInt(40) // ~2.5% per hop
	arbSafetyDivisorLB      = big.NewInt(40) // ~2.5% per hop
	arbSafetyDivisorDefault = big.NewInt(50) // ~2.0% per hop
)

// getArbSafetyDivisor returns the safety divisor for an Arbitrum pool type.
func getArbSafetyDivisor(poolType uint8) *big.Int {
	switch poolType {
	case 0: // V2
		return arbSafetyDivisorV2
	case 1: // V3
		return arbSafetyDivisorV3
	case 2: // Solidly
		return arbSafetyDivisorSolidly
	case 3: // Algebra
		return arbSafetyDivisorAlgebra
	case 4: // LB
		return arbSafetyDivisorLB
	default:
		return arbSafetyDivisorDefault
	}
}

// simulateRoute simulates a multi-hop swap and returns net profit (output - input).
// Returns nil if any step fails (division by zero, insufficient liquidity).
// Applies per-hop safety margins to prevent phantom profits .
func (g *ArbitrumGraph) simulateRoute(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	amountIn *big.Int,
) *big.Int {
	if amountIn == nil || amountIn.Sign() <= 0 {
		return nil
	}

	currentAmount := new(big.Int).Set(amountIn)

	for _, step := range route.Steps {
		res := reserves[step.PoolIndex]
		pool := pools[step.PoolIndex]
		if res == nil || pool == nil {
			return nil
		}

		amountOut := g.simulateSwap(pool, res, step.ZeroForOne, currentAmount)
		if amountOut == nil || amountOut.Sign() <= 0 {
			return nil
		}

		// Apply per-hop safety margin to prevent phantom profits.
		// Deducts amountOut/divisor from the output — larger divisor = smaller deduction.
		divisor := getArbSafetyDivisor(pool.PoolType)
		margin := new(big.Int).Div(amountOut, divisor)
		amountOut.Sub(amountOut, margin)

		if amountOut.Sign() <= 0 {
			return nil
		}

		currentAmount = amountOut
	}

	// Profit = output - input
	profit := new(big.Int).Sub(currentAmount, amountIn)
	return profit
}

// simulateSwap simulates a single pool swap and returns amountOut.
// Supports V2 (constant product), V3 (concentrated liquidity), Solidly, Algebra, and LB.
func (g *ArbitrumGraph) simulateSwap(
	pool *OnchainPoolInfo,
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
) *big.Int {
	switch pool.PoolType {
	case 0: // V2 — constant product AMM
		return g.simulateV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 1: // V3 — concentrated liquidity (simplified estimate)
		return g.simulateV3Swap(res, zeroForOne, amountIn, pool.Fee)
	case 2: // Solidly — constant product (volatile pairs)
		return g.simulateV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 3: // Algebra — similar to V3
		return g.simulateV3Swap(res, zeroForOne, amountIn, pool.Fee)
	case 4: // Liquidity Book (TraderJoe)
		return g.simulateLBSwap(res, zeroForOne, amountIn, pool.Fee)
	default:
		return nil
	}
}

// simulateV2Swap simulates a Uniswap V2 style swap (constant product).
// amountOut = (amountIn * feeFactor * reserveOut) / (reserveIn * 10000 + amountIn * feeFactor)
// where feeFactor = 10000 - feeBps (e.g., 9970 for 0.3% fee)
func (g *ArbitrumGraph) simulateV2Swap(
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
) *big.Int {
	reserveIn, reserveOut := g.getDirectionalReserves(res, zeroForOne)
	if reserveIn == nil || reserveOut == nil || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	// Calculate fee factor in basis points (10000 = 100%)
	// Default V2 fee is 0.3% = 30 bps
	feeBps := int64(30) // default
	if fee > 0 {
		feeBps = int64(fee)
	}
	feeFactor := big.NewInt(10000 - feeBps)

	// amountOut = (amountIn * feeFactor * reserveOut) / (reserveIn * 10000 + amountIn * feeFactor)
	numerator := new(big.Int).Mul(amountIn, feeFactor)
	numerator.Mul(numerator, reserveOut)

	denominator := new(big.Int).Mul(reserveIn, big.NewInt(10000))
	addend := new(big.Int).Mul(amountIn, feeFactor)
	denominator.Add(denominator, addend)

	if denominator.Sign() <= 0 {
		return nil
	}

	amountOut := new(big.Int).Div(numerator, denominator)

	// Sanity: output must be less than reserve
	if amountOut.Cmp(reserveOut) >= 0 {
		return nil // Would drain the pool
	}

	return amountOut
}

// simulateV3Swap estimates output for V3/Algebra concentrated liquidity pools.
// Uses sqrtPriceX96 and liquidity. For large swaps that would move the price
// significantly (>5% of tick liquidity), uses multi-tick simulation with
// conservative liquidity reduction per tick crossing to avoid overestimation
// that causes on-chain reverts.
func (g *ArbitrumGraph) simulateV3Swap(
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
) *big.Int {
	if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
		return nil
	}
	if res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
		return nil
	}

	// Apply fee: V3 fees are in hundredths of a bps (e.g., 3000 = 0.3%)
	// feeFactor = (1_000_000 - fee) / 1_000_000
	feeDenom := big.NewInt(1_000_000)
	feeNumer := new(big.Int).Sub(feeDenom, big.NewInt(int64(fee)))
	amountInAfterFee := new(big.Int).Mul(amountIn, feeNumer)
	amountInAfterFee.Div(amountInAfterFee, feeDenom)

	if amountInAfterFee.Sign() <= 0 {
		return nil
	}

	sqrtP := new(big.Int).Set(res.SqrtPriceX96) // Q96 format
	L := new(big.Int).Set(res.Liquidity)
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)

	// Determine if we need multi-tick simulation by checking how much of the
	// current tick's liquidity we consume.
	useMultiTick := false
	if zeroForOne {
		capacity := new(big.Int).Mul(L, q96)
		capacity.Div(capacity, sqrtP)
		threshold := new(big.Int).Div(capacity, big.NewInt(20)) // 5%
		if threshold.Sign() > 0 && amountInAfterFee.Cmp(threshold) > 0 {
			useMultiTick = true
		}
	} else {
		capacity := new(big.Int).Mul(L, sqrtP)
		capacity.Div(capacity, q96)
		threshold := new(big.Int).Div(capacity, big.NewInt(20)) // 5%
		if threshold.Sign() > 0 && amountInAfterFee.Cmp(threshold) > 0 {
			useMultiTick = true
		}
	}

	if useMultiTick {
		return g.simulateV3SwapMultiTick(sqrtP, L, amountInAfterFee, fee, zeroForOne, q96)
	}

	// Single-tick fast path (original logic)
	if zeroForOne {
		amountSqrtP := new(big.Int).Mul(amountInAfterFee, sqrtP)
		amountSqrtP.Div(amountSqrtP, q96)
		denom := new(big.Int).Add(L, amountSqrtP)
		if denom.Sign() <= 0 {
			return nil
		}

		newSqrtP := new(big.Int).Mul(L, sqrtP)
		newSqrtP.Div(newSqrtP, denom)

		deltaSqrtP := new(big.Int).Sub(sqrtP, newSqrtP)
		if deltaSqrtP.Sign() <= 0 {
			return nil
		}
		amountOut := new(big.Int).Mul(L, deltaSqrtP)
		amountOut.Div(amountOut, q96)
		if amountOut.Sign() <= 0 {
			return nil
		}
		return amountOut
	}

	// oneForZero: selling token1 for token0
	deltaSqrtP := new(big.Int).Mul(amountInAfterFee, q96)
	deltaSqrtP.Div(deltaSqrtP, L)
	newSqrtP := new(big.Int).Add(sqrtP, deltaSqrtP)
	if newSqrtP.Sign() <= 0 {
		return nil
	}

	diff := new(big.Int).Sub(newSqrtP, sqrtP)
	if diff.Sign() <= 0 {
		return nil
	}
	productSqrtP := new(big.Int).Mul(sqrtP, newSqrtP)
	if productSqrtP.Sign() <= 0 {
		return nil
	}
	// Compute numerator fully BEFORE dividing to avoid precision loss.
	numerator := new(big.Int).Mul(L, diff)
	numerator.Mul(numerator, q96)
	amountOut := new(big.Int).Div(numerator, productSqrtP)

	if amountOut.Sign() <= 0 {
		return nil
	}
	return amountOut
}

// simulateV3SwapMultiTick simulates a V3 swap that may cross multiple tick boundaries.
// Since we don't have the on-chain tick bitmap, we use a conservative approximation:
// after each tick crossing, reduce liquidity by 20% to avoid overestimating output.
func (g *ArbitrumGraph) simulateV3SwapMultiTick(
	sqrtPriceX96 *big.Int,
	liquidity *big.Int,
	amountInAfterFee *big.Int,
	fee uint32,
	zeroForOne bool,
	q96 *big.Int,
) *big.Int {
	remaining := new(big.Int).Set(amountInAfterFee)
	totalOut := new(big.Int)
	curSqrtP := new(big.Int).Set(sqrtPriceX96)
	curL := new(big.Int).Set(liquidity)

	tickSpacing := v3TickSpacingFromFee(fee)

	const maxCrossings = 5

	for i := 0; i < maxCrossings && remaining.Sign() > 0; i++ {
		if curL.Sign() <= 0 {
			break
		}

		nextBoundarySqrtP := v3NextTickBoundarySqrtPrice(curSqrtP, tickSpacing, zeroForOne, q96)
		if nextBoundarySqrtP == nil || nextBoundarySqrtP.Sign() <= 0 {
			break
		}

		amountToEdge, outToEdge := v3ComputeStepAmounts(curSqrtP, nextBoundarySqrtP, curL, zeroForOne, q96)
		if amountToEdge == nil || amountToEdge.Sign() <= 0 {
			break
		}

		if remaining.Cmp(amountToEdge) <= 0 {
			out := v3ComputeSwapOutput(curSqrtP, curL, remaining, zeroForOne, q96)
			if out != nil && out.Sign() > 0 {
				totalOut.Add(totalOut, out)
			}
			remaining.SetInt64(0)
			break
		}

		if outToEdge != nil && outToEdge.Sign() > 0 {
			totalOut.Add(totalOut, outToEdge)
		}
		remaining.Sub(remaining, amountToEdge)

		curSqrtP.Set(nextBoundarySqrtP)
		reduction := new(big.Int).Div(curL, big.NewInt(5))
		curL.Sub(curL, reduction)
	}

	if remaining.Sign() > 0 && curL.Sign() > 0 {
		out := v3ComputeSwapOutput(curSqrtP, curL, remaining, zeroForOne, q96)
		if out != nil && out.Sign() > 0 {
			totalOut.Add(totalOut, out)
		}
	}

	if totalOut.Sign() <= 0 {
		return nil
	}
	return totalOut
}

// simulateLBSwap estimates output for TraderJoe Liquidity Book pools.
// Uses active bin reserves and bin step for price calculation.
func (g *ArbitrumGraph) simulateLBSwap(
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
) *big.Int {
	// LB pools store reserves in ReserveX and ReserveY fields
	if res.ReserveX == nil || res.ReserveY == nil {
		// Fall back to Reserve0/Reserve1 if available
		if res.Reserve0 != nil && res.Reserve1 != nil {
			return g.simulateV2Swap(res, zeroForOne, amountIn, fee)
		}
		return nil
	}

	// Apply fee based on bin step
	// Total fee = baseFee + variableFee, approximated as binStep * baseFactor / 10000
	// For simplicity, use the pool fee directly
	feeBps := int64(30) // default 0.3%
	if fee > 0 {
		feeBps = int64(fee)
	}
	feeFactor := big.NewInt(10000 - feeBps)

	// Treat as constant product within the active bin
	var reserveIn, reserveOut *big.Int
	if zeroForOne {
		reserveIn = new(big.Int).Set(res.ReserveX)
		reserveOut = new(big.Int).Set(res.ReserveY)
	} else {
		reserveIn = new(big.Int).Set(res.ReserveY)
		reserveOut = new(big.Int).Set(res.ReserveX)
	}

	if reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	numerator := new(big.Int).Mul(amountIn, feeFactor)
	numerator.Mul(numerator, reserveOut)

	denominator := new(big.Int).Mul(reserveIn, big.NewInt(10000))
	addend := new(big.Int).Mul(amountIn, feeFactor)
	denominator.Add(denominator, addend)

	if denominator.Sign() <= 0 {
		return nil
	}

	amountOut := new(big.Int).Div(numerator, denominator)
	if amountOut.Cmp(reserveOut) >= 0 {
		return nil
	}

	return amountOut
}

// getDirectionalReserves returns (reserveIn, reserveOut) based on swap direction.
func (g *ArbitrumGraph) getDirectionalReserves(res *OnchainReserveData, zeroForOne bool) (*big.Int, *big.Int) {
	if res.Reserve0 == nil || res.Reserve1 == nil {
		return nil, nil
	}
	if zeroForOne {
		return new(big.Int).Set(res.Reserve0), new(big.Int).Set(res.Reserve1)
	}
	return new(big.Int).Set(res.Reserve1), new(big.Int).Set(res.Reserve0)
}

// getFeeFactor returns the fee factor (10000 - feeBps) for a V2-type pool.
func (g *ArbitrumGraph) getFeeFactor(pool *OnchainPoolInfo) *big.Int {
	feeBps := int64(30) // default 0.3%
	if pool.Fee > 0 {
		feeBps = int64(pool.Fee)
	}
	return big.NewInt(10000 - feeBps)
}

// estimateGas estimates gas usage for a route based on pool types.
func (g *ArbitrumGraph) estimateGas(steps []RouteStep, pools map[uint64]*OnchainPoolInfo) uint64 {
	var gas uint64 = 100000 // Base gas: flash loan overhead + checks

	for _, step := range steps {
		pool, ok := pools[step.PoolIndex]
		if !ok {
			gas += 100000 // fallback estimate
			continue
		}

		switch pool.PoolType {
		case 0: // V2
			gas += 80000
		case 1: // V3
			gas += 120000
		case 2: // Solidly
			gas += 85000
		case 3: // Algebra
			gas += 120000
		case 4: // LB
			gas += 90000
		default:
			gas += 100000
		}
	}

	return gas
}

// estimateGasCostUSD estimates the total gas cost in USD, including L1 data fee.
// Arbitrum is an L2: total cost = L2 execution cost + L1 data posting cost.
//
// L1 data fee formula for Arbitrum:
//
//	L1_cost = l1_base_fee * (calldata_bytes + 140) * 16
//	Total gas cost = (L2_gas * L2_gas_price) + L1_cost
//
// l2GasPriceWei should be the real L2 gas price from the RPC. If zero, defaults
// to 0.1 Gwei (conservative).
// l1BaseFeeWei should be the current L1 base fee from the ArbGasInfo precompile.
// If zero, a conservative fallback of 30 Gwei is used.
func (g *ArbitrumGraph) estimateGasCostUSD(gasEstimate uint64, ethPriceUSD decimal.Decimal, l2GasPriceWei *big.Int, l1BaseFeeWei *big.Int) decimal.Decimal {
	weiPerEth := decimal.New(1, 18) // 10^18

	// L2 execution cost
	l2GasPrice := decimal.NewFromInt(100_000_000) // 0.1 Gwei default
	if l2GasPriceWei != nil && l2GasPriceWei.Sign() > 0 {
		l2GasPrice = decimal.NewFromBigInt(l2GasPriceWei, 0)
	}
	gasUsedDec := decimal.NewFromInt(int64(gasEstimate))
	l2CostETH := gasUsedDec.Mul(l2GasPrice).Div(weiPerEth)

	// L1 data posting cost
	// Typical flash arb tx calldata is ~500 bytes.
	// Arbitrum L1 cost formula: l1BaseFee * (calldataBytes + 140) * 16
	// (140 is the fixed overhead for tx metadata on Arbitrum)
	const calldataBytes = 500
	const fixedOverhead = 140
	l1DataUnits := int64((calldataBytes + fixedOverhead) * 16) // = 10240

	var l1CostETH decimal.Decimal
	if l1BaseFeeWei != nil && l1BaseFeeWei.Sign() > 0 {
		l1Fee := decimal.NewFromBigInt(l1BaseFeeWei, 0).Mul(decimal.NewFromInt(l1DataUnits))
		l1CostETH = l1Fee.Div(weiPerEth)
	} else {
		// Fallback: assume 30 Gwei L1 base fee (conservative but realistic)
		l1BaseFeeDefault := decimal.NewFromInt(30_000_000_000) // 30 Gwei
		l1Fee := l1BaseFeeDefault.Mul(decimal.NewFromInt(l1DataUnits))
		l1CostETH = l1Fee.Div(weiPerEth)
	}

	totalCostETH := l2CostETH.Add(l1CostETH)
	return totalCostETH.Mul(ethPriceUSD)
}

// getTokenPriceUSD returns the approximate USD price of a token.
// Used for profit estimation and filtering -- not for precise execution.
func (g *ArbitrumGraph) getTokenPriceUSD(token common.Address, ethPriceUSD decimal.Decimal) decimal.Decimal {
	switch token {
	case arbWETH:
		return ethPriceUSD
	case arbUSDC, arbUSDCe, arbUSDT:
		return decimal.NewFromInt(1)
	case arbWBTC:
		// Rough estimate: BTC ~ 20x ETH
		return ethPriceUSD.Mul(decimal.NewFromInt(20))
	case arbARB:
		// Rough estimate: ARB ~ ETH/2000
		return ethPriceUSD.Div(decimal.NewFromInt(2000))
	default:
		return decimal.Zero
	}
}

// GetRouteCount returns the number of precomputed routes.
func (g *ArbitrumGraph) GetRouteCount() int {
	g.routesMu.RLock()
	defer g.routesMu.RUnlock()
	return len(g.routes)
}

// getTokenSymbol returns a human-readable symbol for a token address.
// Returns abbreviated address if symbol is unknown.
func (g *ArbitrumGraph) getTokenSymbol(addr common.Address) string {
	g.mu.RLock()
	sym, ok := g.tokenSymbols[addr]
	g.mu.RUnlock()
	if ok {
		return sym
	}

	hex := addr.Hex()
	if len(hex) >= 10 {
		return hex[:6] + "..." + hex[len(hex)-4:]
	}
	return hex
}
