package executor

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
)

//  BASE GRAPH -- Token graph and route finding for on-chain arbitrage on Base
//
//  Builds a graph from registered pools (OnchainPoolInfo) where nodes are
//  token addresses and edges are pools connecting them. Precomputes all
//  2-hop, 3-hop, and 4-hop arbitrage cycles through base tokens (WETH, USDC, etc).
//  Evaluates precomputed routes against live reserves to find profitable
//  opportunities.

// Well-known Base chain token addresses
var (
	baseWETH  = common.HexToAddress("0x4200000000000000000000000000000000000006") // WETH (Base native)
	baseUSDC  = common.HexToAddress("0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913") // USDC (native)
	baseUSDbC = common.HexToAddress("0xd9aAEc86B65D86f6A7B5B1b0c42FFA531710b6CA") // USDbC (bridged)
)

// BaseOpportunity represents a found on-chain arbitrage opportunity on Base.
type BaseOpportunity struct {
	FlashToken     common.Address
	FlashAmount    *big.Int
	Steps          []SwapStepParam
	ExpectedProfit *big.Int // in flash token units
	ProfitUSD      decimal.Decimal
	Route          string // human readable: "WETH->USDC->USDbC->WETH"
	GasEstimate    uint64
}

// BaseGraph represents a token graph built from registered pools on Base.
// Nodes are token addresses, edges are pools connecting them.
type BaseGraph struct {
	// adjacency: token -> list of edges to other tokens via pools
	adjacency map[common.Address][]GraphEdge
	mu        sync.RWMutex

	// Base tokens for flash loans (WETH, USDC, USDbC)
	baseTokens []common.Address

	// Token info cache
	tokenDecimals map[common.Address]uint8
	tokenSymbols  map[common.Address]string

	// Pre-computed routes (rebuilt when pools change)
	routes   []PrecomputedRoute
	routesMu sync.RWMutex

	// State manager for dynamic token price lookups
	stateManager *state.StateManager

	// EVM client for Base GasPriceOracle L1 fee queries
	evmClient *evm.EVMClient

	// Cached L1 fee data from GasPriceOracle at 0x420000000000000000000000000000000000000F
	l1BaseFee   *big.Int // Current L1 base fee in wei
	l1Overhead  *big.Int // Fixed overhead (number of gas units)
	l1Scalar    *big.Int // Fee scalar (scaled by 1e6)
	l1FeeMu     sync.RWMutex
	l1FeeUpdate time.Time // When the L1 fee data was last fetched
}

// NewBaseGraph creates a new graph initialized with Base chain base tokens.
// stateManager may be nil (prices for non-base tokens will be unavailable).
func NewBaseGraph(sm ...*state.StateManager) *BaseGraph {
	var stm *state.StateManager
	if len(sm) > 0 {
		stm = sm[0]
	}
	return &BaseGraph{
		adjacency: make(map[common.Address][]GraphEdge),
		baseTokens: []common.Address{
			baseWETH, baseUSDC, baseUSDbC,
			common.HexToAddress("0x2Ae3F1Ec7F1F5012CFEab0185bfc7aa3cf0DEc22"), // cbETH
			common.HexToAddress("0x940181a94A35A4569E4529A3CDfB74e38FD98631"), // AERO
			common.HexToAddress("0xcbB7C0000aB88B473b1f5aFd9ef808440eed33Bf"), // cbBTC
		},
		tokenDecimals: make(map[common.Address]uint8),
		tokenSymbols: map[common.Address]string{
			baseWETH:  "WETH",
			baseUSDC:  "USDC",
			baseUSDbC: "USDbC",
			common.HexToAddress("0x2Ae3F1Ec7F1F5012CFEab0185bfc7aa3cf0DEc22"): "cbETH",
			common.HexToAddress("0x940181a94A35A4569E4529A3CDfB74e38FD98631"): "AERO",
			common.HexToAddress("0xcbB7C0000aB88B473b1f5aFd9ef808440eed33Bf"): "cbBTC",
		},
		routes:       make([]PrecomputedRoute, 0),
		stateManager: stm,
	}
}

// SetEVMClient sets the EVM client for Base GasPriceOracle L1 fee queries.
// Must be called before FindBestOpportunity for accurate L1 fee estimation.
func (g *BaseGraph) SetEVMClient(client *evm.EVMClient) {
	g.evmClient = client
}

// basGasPriceOracle is the Base GasPriceOracle predeploy address (OP Stack).
var baseGasPriceOracle = common.HexToAddress("0x420000000000000000000000000000000000000F")

// refreshL1FeeParams fetches l1BaseFee, overhead, and scalar from the GasPriceOracle.
// Results are cached for 12 seconds (6 Base blocks) to avoid excessive RPC calls.
// Safe for concurrent use.
func (g *BaseGraph) refreshL1FeeParams() {
	g.l1FeeMu.RLock()
	lastUpdate := g.l1FeeUpdate
	g.l1FeeMu.RUnlock()

	// Cache for 12 seconds (6 Base L2 blocks)
	if time.Since(lastUpdate) < 12*time.Second {
		return
	}

	if g.evmClient == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Function selectors:
	// l1BaseFee()  → 0x519b4bd3
	// overhead()   → 0x0c18c162
	// scalar()     → 0xf45e65d8
	l1BaseFeeSel := common.Hex2Bytes("519b4bd3")
	overheadSel := common.Hex2Bytes("0c18c162")
	scalarSel := common.Hex2Bytes("f45e65d8")

	var l1BaseFee, overhead, scalar *big.Int

	// Fetch l1BaseFee
	result, err := g.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &baseGasPriceOracle,
		Data: l1BaseFeeSel,
	})
	if err != nil {
		logger.Debug("Failed to fetch l1BaseFee from GasPriceOracle",
			logger.Err(err),
		)
		return
	}
	if len(result) >= 32 {
		l1BaseFee = new(big.Int).SetBytes(result[:32])
	}

	// Fetch overhead
	result, err = g.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &baseGasPriceOracle,
		Data: overheadSel,
	})
	if err != nil {
		logger.Debug("Failed to fetch overhead from GasPriceOracle",
			logger.Err(err),
		)
		return
	}
	if len(result) >= 32 {
		overhead = new(big.Int).SetBytes(result[:32])
	}

	// Fetch scalar
	result, err = g.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &baseGasPriceOracle,
		Data: scalarSel,
	})
	if err != nil {
		logger.Debug("Failed to fetch scalar from GasPriceOracle",
			logger.Err(err),
		)
		return
	}
	if len(result) >= 32 {
		scalar = new(big.Int).SetBytes(result[:32])
	}

	if l1BaseFee == nil || overhead == nil || scalar == nil {
		logger.Debug("GasPriceOracle returned nil values, keeping previous cache")
		return
	}

	g.l1FeeMu.Lock()
	g.l1BaseFee = l1BaseFee
	g.l1Overhead = overhead
	g.l1Scalar = scalar
	g.l1FeeUpdate = time.Now()
	g.l1FeeMu.Unlock()

	logger.Debug("Refreshed Base L1 fee params from GasPriceOracle",
		logger.String("l1_base_fee", l1BaseFee.String()),
		logger.String("overhead", overhead.String()),
		logger.String("scalar", scalar.String()),
	)
}

// estimateL1DataFeeETH estimates the L1 data posting fee in ETH for a typical arb tx.
// Uses the formula: l1Fee = l1BaseFee * (txDataGas + overhead) * scalar / 1e6
// txDataGas ≈ calldataBytes * 16 (non-zero byte cost for EIP-4844/Ecotone).
// A typical flash loan arb tx has ~600 bytes calldata → ~9600 gas.
func (g *BaseGraph) estimateL1DataFeeETH() decimal.Decimal {
	g.l1FeeMu.RLock()
	l1BaseFee := g.l1BaseFee
	overhead := g.l1Overhead
	scalar := g.l1Scalar
	g.l1FeeMu.RUnlock()

	if l1BaseFee == nil || l1BaseFee.Sign() == 0 {
		// No oracle data available, return zero (caller will use fallback)
		return decimal.Zero
	}

	// Estimated calldata gas for ~600 bytes calldata (16 gas per non-zero byte)
	txDataGas := big.NewInt(9600) // 600 bytes * 16

	// totalGas = txDataGas + overhead
	totalGas := new(big.Int).Add(txDataGas, overhead)

	// l1Fee = l1BaseFee * totalGas * scalar / 1e6
	l1FeeWei := new(big.Int).Mul(l1BaseFee, totalGas)
	l1FeeWei.Mul(l1FeeWei, scalar)
	l1FeeWei.Div(l1FeeWei, big.NewInt(1_000_000))

	// Convert wei to ETH
	weiPerEth := decimal.New(1, 18)
	return decimal.NewFromBigInt(l1FeeWei, 0).Div(weiPerEth)
}

// BuildFromPools builds the token graph from a list of on-chain pool info.
// After building adjacency lists, it precomputes arbitrage routes.
func (g *BaseGraph) BuildFromPools(pools []OnchainPoolInfo) {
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

// precomputeRoutes finds all 2-hop, 3-hop and 4-hop cycles through base tokens.
// Called once when pools change, NOT every block.
// Releases mu.RLock BEFORE acquiring routesMu.Lock to prevent deadlock
// (reversed lock ordering vs FindBestOpportunity which acquires routesMu then mu).
func (g *BaseGraph) precomputeRoutes() {
	g.mu.RLock()

	// Copy all data needed from adjacency under mu.RLock
	adjacencyCopy := make(map[common.Address][]GraphEdge, len(g.adjacency))
	for k, v := range g.adjacency {
		edgesCopy := make([]GraphEdge, len(v))
		copy(edgesCopy, v)
		adjacencyCopy[k] = edgesCopy
	}
	baseTokensCopy := make([]common.Address, len(g.baseTokens))
	copy(baseTokensCopy, g.baseTokens)

	g.mu.RUnlock()
	// mu is now released — safe to acquire routesMu below

	var routes []PrecomputedRoute
	seen := make(map[string]struct{}) // deduplicate by sorted pool indices
	twoHop := 0
	threeHop := 0
	fourHop := 0
	const maxFourHopRoutes = 100_000

	for _, baseToken := range baseTokensCopy {
		neighbors := adjacencyCopy[baseToken]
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
			returnEdges := adjacencyCopy[intermediateToken]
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

			neighborsX := adjacencyCopy[tokenX]
			for _, edgeXY := range neighborsX {
				tokenY := edgeXY.OtherToken
				if tokenY == baseToken || tokenY == tokenX {
					continue
				}

				// Check if Y has an edge back to B
				neighborsY := adjacencyCopy[tokenY]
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

		// 4-hop routes: B -> X -> Y -> Z -> B
		if fourHop < maxFourHopRoutes {
			for _, edgeBX := range neighbors {
				tokenX := edgeBX.OtherToken
				if tokenX == baseToken {
					continue
				}

				neighborsX := adjacencyCopy[tokenX]
				for _, edgeXY := range neighborsX {
					tokenY := edgeXY.OtherToken
					if tokenY == baseToken || tokenY == tokenX {
						continue
					}
					if edgeBX.Pool == edgeXY.Pool {
						continue
					}

					neighborsY := adjacencyCopy[tokenY]
					for _, edgeYZ := range neighborsY {
						tokenZ := edgeYZ.OtherToken
						if tokenZ == baseToken || tokenZ == tokenX || tokenZ == tokenY {
							continue
						}
						if edgeBX.Pool == edgeYZ.Pool || edgeXY.Pool == edgeYZ.Pool {
							continue
						}

						neighborsZ := adjacencyCopy[tokenZ]
						for _, edgeZB := range neighborsZ {
							if edgeZB.OtherToken != baseToken {
								continue
							}
							if edgeBX.Pool == edgeZB.Pool || edgeXY.Pool == edgeZB.Pool || edgeYZ.Pool == edgeZB.Pool {
								continue
							}

							routeKey := canonicalRouteKey(edgeBX.PoolIndex, edgeXY.PoolIndex, edgeYZ.PoolIndex, edgeZB.PoolIndex)
							if _, exists := seen[routeKey]; exists {
								continue
							}
							seen[routeKey] = struct{}{}

							label := fmt.Sprintf("%s->%s(%d)->%s(%d)->%s(%d)->%s(%d)",
								g.getTokenSymbol(baseToken),
								g.getTokenSymbol(tokenX), edgeBX.PoolIndex,
								g.getTokenSymbol(tokenY), edgeXY.PoolIndex,
								g.getTokenSymbol(tokenZ), edgeYZ.PoolIndex,
								g.getTokenSymbol(baseToken), edgeZB.PoolIndex,
							)

							routes = append(routes, PrecomputedRoute{
								BaseToken: baseToken,
								Steps: []RouteStep{
									{PoolIndex: edgeBX.PoolIndex, ZeroForOne: edgeBX.ZeroForOne},
									{PoolIndex: edgeXY.PoolIndex, ZeroForOne: edgeXY.ZeroForOne},
									{PoolIndex: edgeYZ.PoolIndex, ZeroForOne: edgeYZ.ZeroForOne},
									{PoolIndex: edgeZB.PoolIndex, ZeroForOne: edgeZB.ZeroForOne},
								},
								Tokens: []common.Address{baseToken, tokenX, tokenY, tokenZ, baseToken},
								Label:  label,
							})
							fourHop++

							if fourHop >= maxFourHopRoutes || len(routes) >= maxPrecomputedRoutes+maxFourHopRoutes {
								goto done
							}
						}
					}
				}
			}
		}
	}

done:
	g.routesMu.Lock()
	g.routes = routes
	g.routesMu.Unlock()

	logger.Info("Precomputed routes for Base",
		logger.Int("total", len(routes)),
		logger.Int("two_hop", twoHop),
		logger.Int("three_hop", threeHop),
		logger.Int("four_hop", fourHop),
		logger.Int("base_tokens", len(baseTokensCopy)),
	)
}

// FindBestOpportunity evaluates all precomputed routes against current reserves
// and returns the best profitable opportunity, or nil if nothing is profitable.
// baseFeeWei is the real L2 base fee (in wei) for accurate gas cost estimation.
// Pass decimal.Zero if unavailable (will use conservative default).
func (g *BaseGraph) FindBestOpportunity(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	ethPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	iterations int,
	baseFeeWei decimal.Decimal,
) *BaseOpportunity {
	g.routesMu.RLock()
	routesCopy := make([]PrecomputedRoute, len(g.routes))
	copy(routesCopy, g.routes)
	g.routesMu.RUnlock()

	if len(routesCopy) == 0 {
		return nil
	}

	var bestOpp *BaseOpportunity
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

		// 4. Deduct estimated gas cost (uses real base fee)
		gasEstimate := g.estimateGas(route.Steps, pools)
		gasCostUSD := g.estimateGasCostUSD(gasEstimate, ethPriceUSD, baseFeeWei)
		netProfitUSD := profitUSD.Sub(gasCostUSD)

		// 5. Check minimum profit threshold
		if netProfitUSD.LessThanOrEqual(minProfitUSD) {
			continue
		}

		// 6. Track best opportunity
		if netProfitUSD.GreaterThan(bestProfitUSD) {
			bestProfitUSD = netProfitUSD

			// Calculate per-step AmountOutMin with 1% slippage tolerance.
			// AmountOutMin=1 allowed MEV bots to sandwich with up to 99.99% slippage.
			// Now each step enforces expectedOutput * (1 - slippage%) as minimum.
			steps := make([]SwapStepParam, len(route.Steps))
			stepAmount := new(big.Int).Set(optimalAmount) // starts with flash amount
			const slippageBps = int64(100)                // 1% slippage tolerance per step
			for j, step := range route.Steps {
				pool := pools[step.PoolIndex]
				res := reserves[step.PoolIndex]

				var expectedOut *big.Int
				if pool != nil && res != nil {
					expectedOut = g.simulateSwap(pool, res, step.ZeroForOne, stepAmount)
				}

				var amountOutMin *big.Int
				if expectedOut != nil && expectedOut.Sign() > 0 {
					// amountOutMin = expectedOut * (10000 - slippageBps) / 10000
					amountOutMin = new(big.Int).Mul(expectedOut, big.NewInt(10000-slippageBps))
					amountOutMin.Div(amountOutMin, big.NewInt(10000))
					stepAmount = new(big.Int).Set(expectedOut) // next step input
				} else {
					amountOutMin = big.NewInt(1) // fallback: at least prevent zero-output
				}

				steps[j] = SwapStepParam{
					PoolIndex:    new(big.Int).SetUint64(step.PoolIndex),
					ZeroForOne:   step.ZeroForOne,
					AmountOutMin: amountOutMin,
				}
			}

			bestOpp = &BaseOpportunity{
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

// isBothV2 checks if both steps in a route use V2-type pools (constant product formula).
// Includes V2 (0), Solidly volatile (2), BalancerV3 (5), and Fluid (6) — all use V2 math.
func (g *BaseGraph) isBothV2(steps []RouteStep, pools map[uint64]*OnchainPoolInfo) bool {
	for _, step := range steps {
		pool, ok := pools[step.PoolIndex]
		if !ok {
			return false
		}
		switch pool.PoolType {
		case 0, 2, 5, 6:
			// constant product — OK
		default:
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
func (g *BaseGraph) calcOptimalV2V2(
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
func (g *BaseGraph) findOptimalAmount(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	maxAmount *big.Int,
	iterations int,
) (*big.Int, *big.Int) {
	return g.binarySearchOptimal(route, reserves, pools, maxAmount, iterations)
}

// binarySearchOptimal performs binary search over input amount to maximize profit.
func (g *BaseGraph) binarySearchOptimal(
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

// Base safety divisors per pool type — applied per hop in simulateRoute.
// out = out - out/divisor. Lower divisor = larger margin.
var (
	baseSafetyDivisorV2      = big.NewInt(60) // ~1.67% per hop
	baseSafetyDivisorV3      = big.NewInt(40) // ~2.5% per hop
	baseSafetyDivisorSolidly = big.NewInt(40) // ~2.5% per hop (Aerodrome)
	baseSafetyDivisorAlgebra = big.NewInt(40) // ~2.5% per hop
	baseSafetyDivisorLB      = big.NewInt(40) // ~2.5% per hop
	baseSafetyDivisorDefault = big.NewInt(50) // ~2.0% per hop
)

// getBaseSafetyDivisor returns the safety divisor for a Base pool type.
func getBaseSafetyDivisor(poolType uint8) *big.Int {
	switch poolType {
	case 0: // V2
		return baseSafetyDivisorV2
	case 1: // V3
		return baseSafetyDivisorV3
	case 2: // Solidly (Aerodrome)
		return baseSafetyDivisorSolidly
	case 3: // Algebra
		return baseSafetyDivisorAlgebra
	case 4: // LB
		return baseSafetyDivisorLB
	case 5: // BalancerV3
		return baseSafetyDivisorV2
	case 6: // Fluid
		return baseSafetyDivisorV2
	default:
		return baseSafetyDivisorDefault
	}
}

// simulateRoute simulates a multi-hop swap and returns net profit (output - input).
// Returns nil if any step fails (division by zero, insufficient liquidity).
// Applies per-hop safety margins to prevent phantom profits .
func (g *BaseGraph) simulateRoute(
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
		divisor := getBaseSafetyDivisor(pool.PoolType)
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
func (g *BaseGraph) simulateSwap(
	pool *OnchainPoolInfo,
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
) *big.Int {
	switch pool.PoolType {
	case 0: // V2 -- constant product AMM
		return g.simulateV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 1: // V3 -- concentrated liquidity (simplified estimate)
		return g.simulateV3Swap(res, zeroForOne, amountIn, pool.Fee)
	case 2: // Solidly (Aerodrome)
		if res.IsStable {
			return g.simulateSolidlyStableSwap(pool, res, zeroForOne, amountIn, pool.Fee)
		}
		return g.simulateV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 3: // Algebra -- similar to V3 with dynamic fee
		// Algebra pools have dynamic fees. pool.Fee may be 0 in stored data,
		// but the real fee is in res.DynamicFee. Without this, swaps simulate as free (0% fee).
		fee := pool.Fee
		if fee == 0 && res.DynamicFee > 0 {
			fee = uint32(res.DynamicFee)
			// Algebra dynamicFee is in hundredths of basis point (1e-6 scale like V3)
			// But if it looks like bps (<=100), scale it up to millionths.
			if fee <= 100 {
				fee = fee * 100
			}
		}
		if fee == 0 {
			fee = 3000 // default 0.3% like V3 — never simulate as free
		}
		return g.simulateV3Swap(res, zeroForOne, amountIn, fee)
	case 4: // Liquidity Book (TraderJoe)
		return g.simulateLBSwap(res, zeroForOne, amountIn, pool.Fee)
	case 5: // BalancerV3 -- approximate as V2
		return g.simulateV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 6: // Fluid -- approximate as V2
		return g.simulateV2Swap(res, zeroForOne, amountIn, pool.Fee)
	default:
		return nil
	}
}

// simulateV2Swap simulates a Uniswap V2 style swap (constant product).
// amountOut = (amountIn * feeFactor * reserveOut) / (reserveIn * 10000 + amountIn * feeFactor)
// where feeFactor = 10000 - feeBps (e.g., 9970 for 0.3% fee)
func (g *BaseGraph) simulateV2Swap(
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

	// Sanity check for V3-scale fees stored on V2 pools.
	// V3 pools use millionths (e.g., 3000 = 0.3%), but V2 expects basis points (30 = 0.3%).
	// If feeBps > 200 (> 2%), it's likely a V3-scale fee on a V2 pool -- cap to default 0.3%.
	if feeBps > 200 {
		logger.Warn("Base simulateV2Swap: suspicious high fee, capping to default 0.3%",
			logger.Int64("fee_bps", feeBps),
		)
		feeBps = 30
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
func (g *BaseGraph) simulateV3Swap(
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
	// current tick's liquidity we consume. For zeroForOne, the "capacity" of
	// the current tick in token0 terms is approximately L * Q96 / sqrtP.
	// For oneForZero, it is approximately L * sqrtP / Q96.
	// If amountInAfterFee > 5% of that capacity, use multi-tick.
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
		// Selling token0 for token1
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
func (g *BaseGraph) simulateV3SwapMultiTick(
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
// LB uses constant-sum bins: each bin has a fixed price p, and within the bin
// x + p*y = L (constant-sum, NOT constant-product x*y=k).
// For a single active bin with reserves (reserveX, reserveY) and price p:
//
//	Sell X (buy Y): amountOut = amountIn * p * (1 - fee/10000)
//	Sell Y (buy X): amountOut = amountIn / p * (1 - fee/10000)
//
// Price p is derived from binId: p = (1 + binStep/10000)^(binId - 8388608)
// If binId unavailable, estimate p from reserves ratio: p = reserveY / reserveX
func (g *BaseGraph) simulateLBSwap(
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
) *big.Int {
	if amountIn == nil || amountIn.Sign() <= 0 {
		return nil
	}

	// LB pools store reserves in ReserveX and ReserveY fields
	if res.ReserveX == nil || res.ReserveY == nil {
		// Fall back to Reserve0/Reserve1 if available
		if res.Reserve0 != nil && res.Reserve1 != nil {
			return g.simulateV2Swap(res, zeroForOne, amountIn, fee)
		}
		return nil
	}

	reserveX := res.ReserveX
	reserveY := res.ReserveY

	if reserveX.Sign() <= 0 && reserveY.Sign() <= 0 {
		return nil
	}

	// Fee: derive from binStep to match the Solidity contract's getLBAmountOut().
	// Contract uses: feeBps = binStep directly (e.g., binStep=20 → 20 bps = 0.2%).
	var feeBps int64
	if fee > 0 {
		feeBps = int64(fee)
	} else if res.BinStep > 0 {
		feeBps = int64(res.BinStep) // match contract: feeBps = binStep
		if feeBps == 0 {
			feeBps = 1 // minimum 1 bps
		}
	} else {
		feeBps = 30 // conservative default when no binStep data
	}
	if feeBps >= 10000 {
		return nil
	}

	// Cap suspicious high fees (V3-scale 3000 = 0.3% misread as 30%)
	if feeBps > 200 {
		logger.Warn("Base simulateLBSwap: suspicious high fee, capping to default 0.3%",
			logger.Int64("fee_bps", feeBps),
		)
		feeBps = 30
	}

	// Amount after fee
	feeFactor := big.NewInt(10000 - feeBps)
	amountAfterFee := new(big.Int).Mul(amountIn, feeFactor)
	amountAfterFee.Div(amountAfterFee, big.NewInt(10000))

	if amountAfterFee.Sign() <= 0 {
		return nil
	}

	// Derive bin price using decimal for precision.
	var priceDec decimal.Decimal
	if res.ActiveId != nil && res.ActiveId.Sign() > 0 && res.BinStep > 0 {
		// Use exact bin pricing: p = (1 + binStep/10000)^(binId - 8388608)
		base := decimal.NewFromInt(1).Add(decimal.NewFromInt(int64(res.BinStep)).Div(decimal.NewFromInt(10000)))
		exponent := res.ActiveId.Int64() - 8388608
		if exponent >= 0 {
			priceDec = base.Pow(decimal.NewFromInt(exponent))
		} else {
			priceDec = decimal.NewFromInt(1).Div(base.Pow(decimal.NewFromInt(-exponent)))
		}
	} else if reserveX.Sign() > 0 && reserveY.Sign() > 0 {
		// Estimate price from reserves ratio: p = reserveY / reserveX
		priceDec = decimal.NewFromBigInt(reserveY, 0).Div(decimal.NewFromBigInt(reserveX, 0))
	} else {
		return nil
	}

	if priceDec.Sign() <= 0 {
		return nil
	}

	// Constant-sum bin math
	amountAfterFeeDec := decimal.NewFromBigInt(amountAfterFee, 0)

	if zeroForOne {
		// Swapping token0 (X) for token1 (Y): amountOut = amountAfterFee * price
		if reserveY.Sign() <= 0 {
			return nil
		}
		amountOutDec := amountAfterFeeDec.Mul(priceDec)
		amountOut := amountOutDec.BigInt()
		if amountOut.Cmp(reserveY) > 0 {
			amountOut.Set(reserveY)
		}
		if amountOut.Sign() <= 0 {
			return nil
		}
		return amountOut
	}

	// Swapping token1 (Y) for token0 (X): amountOut = amountAfterFee / price
	if reserveX.Sign() <= 0 {
		return nil
	}
	amountOutDec := amountAfterFeeDec.Div(priceDec)
	amountOut := amountOutDec.BigInt()
	if amountOut.Cmp(reserveX) > 0 {
		amountOut.Set(reserveX)
	}
	if amountOut.Sign() <= 0 {
		return nil
	}
	return amountOut
}

// simulateSolidlyStableSwap simulates a Solidly/Aerodrome stable pool swap.
// Stable pools use invariant x*y*(x^2+y^2) = k where x,y are normalized to 1e18.
// Delegates to CalcSolidlyStableAmountOut from arbitrum_math.go.
func (g *BaseGraph) simulateSolidlyStableSwap(
	pool *OnchainPoolInfo,
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
) *big.Int {
	if res.Reserve0 == nil || res.Reserve1 == nil || res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
		return nil
	}

	feeBps := uint64(30) // default 0.3%
	if fee > 0 {
		feeBps = uint64(fee)
	}

	// Cap suspicious high fees (V3-scale 3000 = 0.3% misread as 30%)
	if feeBps > 200 {
		logger.Warn("Base simulateSolidlyStableSwap: suspicious high fee, capping to default 0.3%",
			logger.Uint64("fee_bps", feeBps),
		)
		feeBps = 30
	}

	// Get token decimals from pool info (critical for stable pairs like USDC/USDbC with 6 decimals)
	var decimalsIn, decimalsOut uint8
	if zeroForOne {
		decimalsIn = pool.Decimals0
		decimalsOut = pool.Decimals1
	} else {
		decimalsIn = pool.Decimals1
		decimalsOut = pool.Decimals0
	}
	// Default to 18 if not set
	if decimalsIn == 0 {
		decimalsIn = 18
	}
	if decimalsOut == 0 {
		decimalsOut = 18
	}

	var reserveIn, reserveOut *big.Int
	if zeroForOne {
		reserveIn = new(big.Int).Set(res.Reserve0)
		reserveOut = new(big.Int).Set(res.Reserve1)
	} else {
		reserveIn = new(big.Int).Set(res.Reserve1)
		reserveOut = new(big.Int).Set(res.Reserve0)
	}

	result := CalcSolidlyStableAmountOut(amountIn, reserveIn, reserveOut, decimalsIn, decimalsOut, feeBps)
	if result == nil || result.Sign() <= 0 {
		return nil
	}

	// Sanity check: output must not exceed reserve
	if result.Cmp(reserveOut) >= 0 {
		return nil
	}

	return result
}

// getDirectionalReserves returns (reserveIn, reserveOut) based on swap direction.
func (g *BaseGraph) getDirectionalReserves(res *OnchainReserveData, zeroForOne bool) (*big.Int, *big.Int) {
	if res.Reserve0 == nil || res.Reserve1 == nil {
		return nil, nil
	}
	if zeroForOne {
		return new(big.Int).Set(res.Reserve0), new(big.Int).Set(res.Reserve1)
	}
	return new(big.Int).Set(res.Reserve1), new(big.Int).Set(res.Reserve0)
}

// getFeeFactor returns the fee factor (10000 - feeBps) for a V2-type pool.
func (g *BaseGraph) getFeeFactor(pool *OnchainPoolInfo) *big.Int {
	feeBps := int64(30) // default 0.3%
	if pool.Fee > 0 {
		feeBps = int64(pool.Fee)
	}
	return big.NewInt(10000 - feeBps)
}

// estimateGas estimates gas usage for a route based on pool types.
func (g *BaseGraph) estimateGas(steps []RouteStep, pools map[uint64]*OnchainPoolInfo) uint64 {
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
// Base is an OP Stack L2: total cost = L2 execution cost + L1 data posting cost.
//
// baseFeeWei is the real L2 base fee in wei from the latest block header.
// If zero/nil, defaults to 0.05 Gwei (50_000_000 wei) — a conservative estimate.
//
// L1 data fee is now estimated from the GasPriceOracle on-chain contract
// at 0x420000000000000000000000000000000000000F using l1BaseFee, overhead, and scalar.
// Falls back to a conservative 3x multiplier if oracle data is unavailable.
func (g *BaseGraph) estimateGasCostUSD(gasEstimate uint64, ethPriceUSD decimal.Decimal, baseFeeWei decimal.Decimal) decimal.Decimal {
	// Use real base fee if provided, otherwise default to 0.05 Gwei
	gasPriceWei := baseFeeWei
	if gasPriceWei.IsZero() || gasPriceWei.Sign() <= 0 {
		gasPriceWei = decimal.NewFromInt(50_000_000) // 0.05 Gwei in wei (conservative default)
	}
	gasUsedDec := decimal.NewFromInt(int64(gasEstimate))
	weiPerEth := decimal.New(1, 18) // 10^18

	// L2 execution cost
	l2GasCostETH := gasUsedDec.Mul(gasPriceWei).Div(weiPerEth)

	// L1 data fee: try oracle-based estimate first
	g.refreshL1FeeParams()
	l1FeeETH := g.estimateL1DataFeeETH()

	var totalGasCostETH decimal.Decimal
	if l1FeeETH.IsPositive() {
		// Oracle data available: total = L2 exec + L1 data fee
		totalGasCostETH = l2GasCostETH.Add(l1FeeETH)
	} else {
		// Fallback: conservative 3x multiplier on L2 cost (real ratio is 1.5-3x)
		totalGasCostETH = l2GasCostETH.Mul(decimal.NewFromInt(3))
	}
	return totalGasCostETH.Mul(ethPriceUSD)
}

// getTokenPriceUSD returns the approximate USD price of a token.
// Used for profit estimation and filtering -- not for precise execution.
// For cbETH, AERO, and other tokens, dynamically fetches price from state manager
// via real DEX pair lookups. Returns decimal.Zero if price is unavailable
// (caller MUST skip the route -- no hardcoded fallbacks).
func (g *BaseGraph) getTokenPriceUSD(token common.Address, ethPriceUSD decimal.Decimal) decimal.Decimal {
	switch token {
	case baseWETH:
		return ethPriceUSD
	case baseUSDC, baseUSDbC:
		return decimal.NewFromInt(1)
	default:
		// Dynamic price lookup via state manager for cbETH, AERO, and others.
		// StateManager only exposes GetPriceFloat (no GetPriceDecimal).
		// The float64 → decimal conversion here is an acceptable precision boundary:
		// these prices are used for route pre-filtering (profit estimation), not for
		// actual trade execution amounts. A sub-cent rounding error in the filter
		// stage does not affect on-chain execution correctness.
		if g.stateManager != nil {
			tokenStr := strings.ToLower(token.Hex())
			wethStr := strings.ToLower(baseWETH.Hex())

			// Try WETH pair first (most liquid for Base tokens)
			for _, dex := range []string{"aerodrome", "uniswap_v3", "baseswap", "sushiswap", "uniswap_v2", "aerodrome_slipstream"} {
				if price, ok := g.stateManager.GetPriceFloat("base", dex, tokenStr, wethStr); ok && price > 0 {
					return decimal.NewFromFloat(price).Mul(ethPriceUSD) // float64 boundary: pre-filter only
				}
			}

			// Try USDC pair
			usdcStr := strings.ToLower(baseUSDC.Hex())
			for _, dex := range []string{"aerodrome", "uniswap_v3", "baseswap", "sushiswap"} {
				if price, ok := g.stateManager.GetPriceFloat("base", dex, tokenStr, usdcStr); ok && price > 0 {
					return decimal.NewFromFloat(price) // float64 boundary: pre-filter only
				}
			}
		}
		return decimal.Zero
	}
}

// GetRouteCount returns the number of precomputed routes.
func (g *BaseGraph) GetRouteCount() int {
	g.routesMu.RLock()
	defer g.routesMu.RUnlock()
	return len(g.routes)
}

// getTokenSymbol returns a human-readable symbol for a token address.
// Returns abbreviated address if symbol is unknown.
func (g *BaseGraph) getTokenSymbol(addr common.Address) string {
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
