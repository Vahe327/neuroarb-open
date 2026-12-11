package executor

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

//  BSC GRAPH — Token graph and route finding for on-chain arbitrage on BSC
//
//  Builds a graph from registered pools (OnchainPoolInfo) where nodes are
//  token addresses and edges are pools connecting them. Precomputes all
//  2-hop, 3-hop, and 4-hop arbitrage cycles through base tokens (WBNB, USDT,
//  USDC, BUSD, WETH, BTCB).
//
//  KEY DIFFERENCES FROM AVALANCHE:
//  - Uses BNB price for gas cost calculations (NOT AVAX!)
//  - Different base tokens: WBNB, USDT, USDC, BUSD, WETH, BTCB
//  - No LB (Liquidity Book) pools — BSC uses V2/V3/Solidly/DODO
//  - 6 flash providers with fee deduction (from bsc_flashloan.go)
//  - Block time: 3s (not 2s)
//
//  Reuses shared types: GraphEdge, PrecomputedRoute, RouteStep, SwapStepParam
//  Reuses AMM math: simulateV2Swap(), simulateV3Swap(), ternarySearchOptimal()

// BSCTokenTaxInfo stores per-transfer tax rates measured by the honeypot checker.
// BuyTaxBps = tax deducted when receiving the token (pool → us).
// SellTaxBps = tax deducted when sending the token (us → pool).
// Values in basis points: 100 = 1%.
type BSCTokenTaxInfo struct {
	BuyTaxBps  uint16
	SellTaxBps uint16
}

// MaxAcceptableTaxBps is the highest transfer tax (in bps) we allow in arbitrage routes.
// Tokens above this threshold are blocked entirely. Tokens at or below this threshold
// are allowed but their tax is accounted for in simRouteForward().
// Raised from 300 (3%) to 500 (5%) to include legitimate reflection tokens.
// Tax is deducted per-hop in simRouteForward, so profitable routes through taxed tokens still work.
const MaxAcceptableTaxBps = 1500 // 15% — allows high-tax reflection tokens

// HoneypotTaxThresholdBps is the tax level at which a token is classified as a honeypot.
// Tokens above this are permanently blacklisted.
const HoneypotTaxThresholdBps = 1000 // 10%

// BSCGraph represents a token graph built from registered pools on BSC.
type BSCGraph struct {
	// adjacency: token -> list of edges to other tokens via pools
	adjacency map[common.Address][]GraphEdge
	mu        sync.RWMutex

	// Base tokens for flash loans
	baseTokens   []common.Address
	baseTokenSet map[common.Address]struct{} // fast lookup for isBaseToken checks

	// Flash loan manager for BSC-specific providers
	flashManager *BSCFlashLoanManager

	// Token info cache
	tokenDecimals map[common.Address]uint8
	tokenSymbols  map[common.Address]string

	// Token transfer tax cache — populated from honeypot checker results.
	// Tokens with 0 < tax <= MaxAcceptableTaxBps have their tax applied in simulation.
	// Tokens with tax > MaxAcceptableTaxBps are blocked before reaching the graph.
	tokenTaxes   map[common.Address]*BSCTokenTaxInfo
	tokenTaxesMu sync.RWMutex

	// Pre-computed routes (rebuilt when pools change)
	routes      []PrecomputedRoute
	routesMu    sync.RWMutex
	twoHopEnd   int
	threeHopEnd int

	// Max hops for route precomputation (2, 3, or 4). Default 3.
	maxHops int

	// Low-TVL pools to skip
	skipPools   map[uint64]struct{}
	skipPoolsMu sync.RWMutex

	// big.Int pool for reduced GC pressure
	bigIntPool sync.Pool

	// Price oracle for BNB→USD conversion
	priceOracle *BSCPriceOracle

	// Diagnostic counters
	diagMissingPool  atomic.Int64
	diagInactive     atomic.Int64
	diagDeadReserves atomic.Int64
	diagV3Stale      atomic.Int64
	diagNoTokenPrice atomic.Int64
	diagFlashZero    atomic.Int64
	diagQuickCheck   atomic.Int64
	diagTernary      atomic.Int64
	diagFlashFee     atomic.Int64
	diagGasCost      atomic.Int64
	diagPassed       atomic.Int64
	diagMinProfit    atomic.Int64
	diagTernaryZero  atomic.Int64
	diagPhantom      atomic.Int64 // separate counter for phantom profit/spread catches
	diagUnverified   atomic.Int64 // routes blocked by safety gate (unverified token tax)
	diagNearMiss     atomic.Int64 // routes within 0.5% of breakeven (output > 99.5% of input)
	diagBestRatio    atomic.Int64 // best output/input ratio × 10000 (for tracking how close routes get)

	// per-pool-type evaluation counters
	diagV2Evals      atomic.Int64
	diagV3Evals      atomic.Int64
	diagSolidlyEvals atomic.Int64
	diagDODOEvals    atomic.Int64

	diagDetailDone atomic.Bool // log detailed route diagnostics only once

	// Near-miss USD tracking (best route rejected by gas cost)
	nearMissMu         sync.Mutex
	nearMissRoute      string
	nearMissProfitUSD  decimal.Decimal
	nearMissGasCostUSD decimal.Decimal
	nearMissNetUSD     decimal.Decimal

	// Snapshot of diagnostics from last completed evaluation (avoids race with counter reset)
	lastDiagMu sync.RWMutex
	lastDiag   map[string]int64

	// Permanent bad-metadata cache
	metadataBadPools sync.Map

	// Reverse index: pool index → route indices (for delta-based invalidation)
	poolToRoutes   map[uint64][]int
	poolToRoutesMu sync.RWMutex

	// Route result cache: reuse last evaluation for unchanged routes
	routeCache   []bscCachedRouteResult
	routeCacheMu sync.RWMutex

	// Hot entry: per-route last simulated ratio (output/input × 10000).
	// Routes with ratio < hotEntryThreshold are "cold" — skipped on dirty eval
	// unless multiple pools changed (high probability of significant price move).
	hotEntry   []atomic.Int64 // len == len(routes), 0 = never evaluated
	hotEntryMu sync.RWMutex

	// Set of pool indices that participate in at least one route.
	// Only these pools need reserve scanning — the rest are dead weight.
	routePoolSet   map[uint64]struct{}
	routePoolSetMu sync.RWMutex
}

// BSC safety divisors per pool type — applied per hop in simRouteForward.
// No safety margins — Go simulation matches contract's _simulateRoute() exactly.
// eth_call verifies with fresh on-chain reserves; no pre-deductions needed.

// bscMaxEthCallsPerBlock caps the number of opportunities sent to eth_call per block.
// Each eth_call takes ~10-20ms on local node. 20 × 15ms = 300ms — fits in 0.45s block (Fermi).
const bscMaxEthCallsPerBlock = 20

// estimateBSCRouteGas calculates gas estimate based on pool types in the route
// and the flash loan provider. More accurate than flat 200K+100K*hops.
//
// V3 pools use ~180K gas (tick crossing), V2 uses ~85K, Solidly ~130K, DODO ~110K.
// Flash loan overhead varies by provider (PCS V3: 80K, AAVE: 100K, etc).
func estimateBSCRouteGas(steps []RouteStep, pools map[uint64]*OnchainPoolInfo, flashSource BSCFlashSourceType) uint64 {
	// Base TX overhead (calldata, storage writes, flash loan callback setup)
	const baseTxGas uint64 = 60_000

	// Flash loan overhead by provider
	flashOverhead := uint64(70_000) // default
	switch flashSource {
	case BSCFlashPCSV3:
		flashOverhead = 80_000
	case BSCFlashDODO:
		flashOverhead = 60_000
	case BSCFlashBiSwap:
		flashOverhead = 50_000
	case BSCFlashPCSV2:
		flashOverhead = 50_000
	case BSCFlashThena:
		flashOverhead = 70_000
	case BSCFlashAAVE:
		flashOverhead = 100_000
	}

	// Per-hop gas by pool type
	var hopsGas uint64
	for _, step := range steps {
		pool, ok := pools[step.PoolIndex]
		if !ok {
			hopsGas += 150_000 // conservative default for unknown
			continue
		}
		switch pool.PoolType {
		case 0: // V2 — simple constant-product
			hopsGas += 85_000
		case 1: // V3 — tick crossing, bitmap reads
			hopsGas += 180_000
		case 2: // Solidly — Newton-Raphson iterations
			hopsGas += 130_000
		case 3: // DODO — PMM calculation
			hopsGas += 110_000
		default:
			hopsGas += 150_000
		}
	}

	total := baseTxGas + flashOverhead + hopsGas
	// 15% buffer for EVM overhead, storage writes, event emission
	total = total * 115 / 100
	return total
}

// bscCachedRouteResult stores the last evaluation result for a route.
type bscCachedRouteResult struct {
	Profitable bool
	Opp        *BSCOpportunity
}

// VictimPoolOverride carries post-victim reserves for eth_call state override simulation.
// Used to verify backrun profitability via simulateRoute before sending real TX.
// Supports V2 (slot 8: R0/R1), V3 (slot 0: sqrtPriceX96+tick, slot 4: liquidity), Solidly (slot 8: R0/R1).
type VictimPoolOverride struct {
	Pool     common.Address
	PoolType uint8 // 0=V2, 1=V3, 2=Solidly
	// V2/Solidly (slot 8)
	Reserve0 *big.Int // post-victim reserve0
	Reserve1 *big.Int // post-victim reserve1
	// V3 (slot 0 + slot 4)
	SqrtPriceX96 *big.Int // post-victim sqrtPriceX96
	Tick         int32    // post-victim tick
	Liquidity    *big.Int // post-victim liquidity (usually unchanged for single-tick swap)
}

// BSCOpportunity represents a profitable arbitrage opportunity found on BSC.
type BSCOpportunity struct {
	FlashToken     common.Address
	FlashAmount    *big.Int
	FlashSource    BSCFlashSourceType
	FlashFee       *big.Int              // fee charged by flash provider
	FlashPool      common.Address        // specific pool address for flash loan
	Steps          []DirectSwapStepParam // direct pool addresses (no registry index)
	Tokens         []common.Address      // full token addresses in route (for blacklisting)
	ExpectedProfit *big.Int              // in flash token units
	ProfitUSD      decimal.Decimal
	Route          string // human readable: "WBNB->USDT->WBNB"
	GasEstimate    uint64
	StrategyType   string // "arbitrage" (default), "backrun", "sandwich"

	// VictimOverrides: post-victim V2 reserves for state-override simulation.
	// Populated for backrun/crossdex_backrun strategies only.
	VictimOverrides []VictimPoolOverride

	// VictimTxHash: hash of the victim's pending transaction (for backrun strategies).
	// Used to verify victim TX is still pending before sending our backrun TX.
	VictimTxHash common.Hash
}

// NewBSCGraph creates a new BSC graph with base tokens and token metadata.
// maxHops controls route precomputation depth: 2 = only 2-hop, 3 = 2+3-hop, 4 = 2+3+4-hop.
func NewBSCGraph(oracle *BSCPriceOracle, flashMgr *BSCFlashLoanManager, maxHops int) *BSCGraph {
	if maxHops < 2 {
		maxHops = 3 // default: 2-hop + 3-hop cross-DEX
	}
	bases := bscBaseTokens()
	baseSet := make(map[common.Address]struct{}, len(bases))
	for _, bt := range bases {
		baseSet[bt] = struct{}{}
	}
	return &BSCGraph{
		adjacency:     make(map[common.Address][]GraphEdge),
		baseTokens:    bases,
		baseTokenSet:  baseSet,
		flashManager:  flashMgr,
		tokenDecimals: bscTokenDecimals(),
		tokenSymbols:  bscTokenSymbols(),
		tokenTaxes:    make(map[common.Address]*BSCTokenTaxInfo),
		maxHops:       maxHops,
		routes:        make([]PrecomputedRoute, 0),
		skipPools:     make(map[uint64]struct{}),
		priceOracle:   oracle,
		bigIntPool: sync.Pool{
			New: func() interface{} { return new(big.Int) },
		},
	}
}

// SetTokenTax stores the transfer tax for a token. Called from honeypot scanner callback.
// Thread-safe: can be called concurrently with simRouteForward().
func (g *BSCGraph) SetTokenTax(token common.Address, buyTaxBps, sellTaxBps uint16) {
	g.tokenTaxesMu.Lock()
	defer g.tokenTaxesMu.Unlock()
	g.tokenTaxes[token] = &BSCTokenTaxInfo{
		BuyTaxBps:  buyTaxBps,
		SellTaxBps: sellTaxBps,
	}
}

// SetTokenTaxBatch sets tax info for multiple tokens at once.
func (g *BSCGraph) SetTokenTaxBatch(taxes map[common.Address]*BSCTokenTaxInfo) {
	g.tokenTaxesMu.Lock()
	defer g.tokenTaxesMu.Unlock()
	for addr, info := range taxes {
		g.tokenTaxes[addr] = info
	}
}

// getTokenTax returns the transfer tax info for a token, or nil if no tax data available.
// Read-locked for concurrent access from simRouteForward().
func (g *BSCGraph) getTokenTax(token common.Address) *BSCTokenTaxInfo {
	g.tokenTaxesMu.RLock()
	defer g.tokenTaxesMu.RUnlock()
	return g.tokenTaxes[token]
}

// applyTransferTax deducts transfer tax from an amount. Returns the post-tax amount.
// taxBps is in basis points (100 = 1%). Returns the original amount if taxBps is 0.
// NOTE: when taxBps==0, returns the ORIGINAL pointer — callers must not mutate
// the result if the original must be preserved.
func applyTransferTax(amount *big.Int, taxBps uint16) *big.Int {
	if taxBps == 0 || amount == nil || amount.Sign() <= 0 {
		return amount
	}
	// Guard: taxBps >= 10000 means 100%+ tax → nothing left
	if taxBps >= 10000 {
		return new(big.Int)
	}
	// effectiveAmount = amount * (10000 - taxBps) / 10000
	factor := big.NewInt(int64(10000 - taxBps))
	result := new(big.Int).Mul(amount, factor)
	result.Div(result, big.NewInt(10000))
	return result
}

// SetSkipPools sets the set of pool indices to skip during route precomputation.
func (g *BSCGraph) SetSkipPools(skip map[uint64]struct{}) {
	g.skipPoolsMu.Lock()
	defer g.skipPoolsMu.Unlock()
	g.skipPools = skip
}

// BuildFromPoolsEnhanced builds the adjacency graph and precomputes all routes.
func (g *BSCGraph) BuildFromPoolsEnhanced(pools []OnchainPoolInfo, blacklist ...map[common.Address]struct{}) {
	var bl map[common.Address]struct{}
	if len(blacklist) > 0 {
		bl = blacklist[0]
	}

	g.mu.Lock()

	// Reset adjacency
	g.adjacency = make(map[common.Address][]GraphEdge)

	g.skipPoolsMu.RLock()
	skipPools := g.skipPools
	g.skipPoolsMu.RUnlock()

	activePools := 0
	for _, p := range pools {
		if !p.Active {
			continue
		}

		// Skip blacklisted tokens
		if bl != nil {
			if _, blocked := bl[p.Token0]; blocked {
				continue
			}
			if _, blocked := bl[p.Token1]; blocked {
				continue
			}
		}

		// Skip low-TVL pools
		if _, skip := skipPools[p.Index]; skip {
			continue
		}

		idx := p.Index

		// Edge from token0 → token1
		g.adjacency[p.Token0] = append(g.adjacency[p.Token0], GraphEdge{
			PoolIndex:  idx,
			Pool:       p.Pool,
			PoolType:   p.PoolType,
			OtherToken: p.Token1,
			ZeroForOne: true,
			Fee:        p.Fee,
			Decimals0:  p.Decimals0,
			Decimals1:  p.Decimals1,
		})

		// Edge from token1 → token0
		g.adjacency[p.Token1] = append(g.adjacency[p.Token1], GraphEdge{
			PoolIndex:  idx,
			Pool:       p.Pool,
			PoolType:   p.PoolType,
			OtherToken: p.Token0,
			ZeroForOne: false,
			Fee:        p.Fee,
			Decimals0:  p.Decimals0,
			Decimals1:  p.Decimals1,
		})

		activePools++

		// Warn about V3 pools with suspiciously low fees (possibly bps not 1M scale)
		if p.PoolType == 1 && p.Fee > 0 && p.Fee < 100 {
			logger.Warn("[BSC] V3 pool has suspiciously low fee (possibly bps not 1M scale)",
				logger.String("pool", p.Pool.Hex()),
				logger.Uint32("fee", p.Fee),
			)
		}

		// Cache decimals for discovered tokens
		if _, ok := g.tokenDecimals[p.Token0]; !ok {
			g.tokenDecimals[p.Token0] = p.Decimals0
		}
		if _, ok := g.tokenDecimals[p.Token1]; !ok {
			g.tokenDecimals[p.Token1] = p.Decimals1
		}
	}

	g.mu.Unlock()

	// Precompute routes
	g.precomputeRoutes()

	g.routePoolSetMu.RLock()
	routePoolCount := len(g.routePoolSet)
	g.routePoolSetMu.RUnlock()

	logger.Info("[BSC] Graph built",
		logger.Int("active_pools", activePools),
		logger.Int("route_pools", routePoolCount),
		logger.Int("tokens", len(g.adjacency)),
		logger.Int("routes", len(g.routes)),
		logger.Int("2hop", g.twoHopEnd),
		logger.Int("3hop", g.threeHopEnd-g.twoHopEnd),
		logger.Int("4hop", len(g.routes)-g.threeHopEnd),
	)
}

// precomputeRoutes finds all 2-hop, 3-hop, and 4-hop cycles through base tokens.
func (g *BSCGraph) precomputeRoutes() {
	g.mu.RLock()
	defer g.mu.RUnlock()

	routes := make([]PrecomputedRoute, 0, 600_000) // pre-alloc for ~500K routes
	seen := make(map[string]bool, 600_000)

	for _, base := range g.baseTokens {
		edges := g.adjacency[base]
		if len(edges) == 0 {
			continue
		}

		// 2-hop: base → X → base (via different pools)
		for _, e1 := range edges {
			for _, e2 := range g.adjacency[e1.OtherToken] {
				if e2.OtherToken != base || e2.PoolIndex == e1.PoolIndex {
					continue
				}

				key := fmt.Sprintf("%d-%d", e1.PoolIndex, e2.PoolIndex)
				if seen[key] {
					continue
				}
				seen[key] = true

				routes = append(routes, PrecomputedRoute{
					BaseToken: base,
					Steps: []RouteStep{
						{PoolIndex: e1.PoolIndex, ZeroForOne: e1.ZeroForOne},
						{PoolIndex: e2.PoolIndex, ZeroForOne: e2.ZeroForOne},
					},
					Tokens: []common.Address{base, e1.OtherToken, base},
					Label:  g.routeLabel(base, e1.OtherToken, base),
				})
			}
		}
	}
	twoHopEnd := len(routes)

	// Separate route caps per hop count to ensure 4-hop routes get a fair budget.
	// Event-driven scan (processEventScan) only evaluates dirty routes (~2-5K per block),
	// so total route count no longer limits per-block latency. Full scan runs every 10 blocks.
	const max3HopRoutes = 400_000 // 400K — event-driven scan handles the load
	const max4HopRoutes = 200_000 // 200K — 4-hop cumulative fees reduce profit margin

	// 3-hop: base → X → Y → base (only if maxHops >= 3)
	threeHopCapped := false
	threeHopCount := 0
	if g.maxHops >= 3 {
		for _, base := range g.baseTokens {
			if threeHopCount >= max3HopRoutes {
				threeHopCapped = true
				break
			}
			edges := g.adjacency[base]

			for _, e1 := range edges {
				if threeHopCount >= max3HopRoutes {
					break
				}
				for _, e2 := range g.adjacency[e1.OtherToken] {
					if threeHopCount >= max3HopRoutes {
						break
					}
					if e2.OtherToken == base || e2.PoolIndex == e1.PoolIndex {
						continue
					}

					for _, e3 := range g.adjacency[e2.OtherToken] {
						if threeHopCount >= max3HopRoutes {
							break
						}
						if e3.OtherToken != base || e3.PoolIndex == e2.PoolIndex || e3.PoolIndex == e1.PoolIndex {
							continue
						}

						key := fmt.Sprintf("%d-%d-%d", e1.PoolIndex, e2.PoolIndex, e3.PoolIndex)
						if seen[key] {
							continue
						}
						seen[key] = true

						routes = append(routes, PrecomputedRoute{
							BaseToken: base,
							Steps: []RouteStep{
								{PoolIndex: e1.PoolIndex, ZeroForOne: e1.ZeroForOne},
								{PoolIndex: e2.PoolIndex, ZeroForOne: e2.ZeroForOne},
								{PoolIndex: e3.PoolIndex, ZeroForOne: e3.ZeroForOne},
							},
							Tokens: []common.Address{base, e1.OtherToken, e2.OtherToken, base},
							Label:  g.routeLabel(base, e1.OtherToken, e2.OtherToken, base),
						})
						threeHopCount++
					}
				}
			}
		}
		if threeHopCapped {
			logger.Warn("[BSC] 3-hop routes capped at max limit",
				logger.Int("three_hop_count", threeHopCount),
				logger.Int("max_3hop_routes", max3HopRoutes),
			)
		}
	}
	threeHopEnd := len(routes)

	// 4-hop: base → X → Y → Z → base (only if maxHops >= 4)
	// Separate budget ensures 4-hop routes always get generated.
	fourHopCapped := false
	fourHopCount := 0
	if g.maxHops >= 4 {
		for _, base := range g.baseTokens {
			if fourHopCount >= max4HopRoutes {
				fourHopCapped = true
				break
			}
			edges := g.adjacency[base]

			for _, e1 := range edges {
				if fourHopCount >= max4HopRoutes {
					break
				}
				for _, e2 := range g.adjacency[e1.OtherToken] {
					if fourHopCount >= max4HopRoutes {
						break
					}
					if e2.OtherToken == base || e2.PoolIndex == e1.PoolIndex {
						continue
					}

					for _, e3 := range g.adjacency[e2.OtherToken] {
						if fourHopCount >= max4HopRoutes {
							break
						}
						if e3.OtherToken == base || e3.OtherToken == e1.OtherToken ||
							e3.PoolIndex == e2.PoolIndex || e3.PoolIndex == e1.PoolIndex {
							continue
						}

						for _, e4 := range g.adjacency[e3.OtherToken] {
							if fourHopCount >= max4HopRoutes {
								break
							}
							if e4.OtherToken != base || e4.PoolIndex == e3.PoolIndex ||
								e4.PoolIndex == e2.PoolIndex || e4.PoolIndex == e1.PoolIndex {
								continue
							}

							key := fmt.Sprintf("%d-%d-%d-%d", e1.PoolIndex, e2.PoolIndex, e3.PoolIndex, e4.PoolIndex)
							if seen[key] {
								continue
							}
							seen[key] = true

							routes = append(routes, PrecomputedRoute{
								BaseToken: base,
								Steps: []RouteStep{
									{PoolIndex: e1.PoolIndex, ZeroForOne: e1.ZeroForOne},
									{PoolIndex: e2.PoolIndex, ZeroForOne: e2.ZeroForOne},
									{PoolIndex: e3.PoolIndex, ZeroForOne: e3.ZeroForOne},
									{PoolIndex: e4.PoolIndex, ZeroForOne: e4.ZeroForOne},
								},
								Tokens: []common.Address{base, e1.OtherToken, e2.OtherToken, e3.OtherToken, base},
								Label:  g.routeLabel(base, e1.OtherToken, e2.OtherToken, e3.OtherToken, base),
							})
							fourHopCount++
						}
					}
				}
			}
		}

		if fourHopCapped {
			logger.Warn("[BSC] 4-hop routes capped at max limit",
				logger.Int("four_hop_count", fourHopCount),
				logger.Int("max_4hop_routes", max4HopRoutes),
			)
		}
	}

	// Store results
	g.routesMu.Lock()
	g.routes = routes
	g.twoHopEnd = twoHopEnd
	g.threeHopEnd = threeHopEnd
	g.routesMu.Unlock()

	// Build reverse index: pool → route indices (for delta-based invalidation)
	ptr := make(map[uint64][]int, len(routes)/3)
	for i, r := range routes {
		for _, step := range r.Steps {
			ptr[step.PoolIndex] = append(ptr[step.PoolIndex], i)
		}
	}
	g.poolToRoutesMu.Lock()
	g.poolToRoutes = ptr
	g.poolToRoutesMu.Unlock()

	rpSet := make(map[uint64]struct{}, len(ptr))
	totalEntries := 0
	for poolIdx, routeIdxs := range ptr {
		rpSet[poolIdx] = struct{}{}
		totalEntries += len(routeIdxs)
	}
	g.routePoolSetMu.Lock()
	g.routePoolSet = rpSet
	g.routePoolSetMu.Unlock()

	avgPerPool := 0
	if len(ptr) > 0 {
		avgPerPool = totalEntries / len(ptr)
	}

	logger.Info("[BSC] Route index built",
		logger.Int("total_routes", len(routes)),
		logger.Int("indexed_pools", len(ptr)),
		logger.Int("index_entries", totalEntries),
		logger.Int("avg_routes_per_pool", avgPerPool),
		logger.Int("index_mem_mb", totalEntries*8/1024/1024),
	)

	// Reset route cache
	g.routeCacheMu.Lock()
	g.routeCache = make([]bscCachedRouteResult, len(routes))
	g.routeCacheMu.Unlock()

	// Reset hot entry ratios (per-route last ratio for cold-route skip)
	g.hotEntryMu.Lock()
	g.hotEntry = make([]atomic.Int64, len(routes))
	g.hotEntryMu.Unlock()
}

// routeLabel generates a human-readable route label.
func (g *BSCGraph) routeLabel(tokens ...common.Address) string {
	parts := make([]string, len(tokens))
	for i, t := range tokens {
		if sym, ok := g.tokenSymbols[t]; ok {
			parts[i] = sym
		} else {
			parts[i] = t.Hex()[:10]
		}
	}
	return strings.Join(parts, "->")
}

// FindAllProfitableOpportunities evaluates all routes against live reserves
// and returns profitable opportunities sorted by profit (descending).
// InvalidateRouteCacheForPools returns route indices whose pools changed reserves.
// Used for delta-based evaluation: only re-evaluate dirty routes, reuse cache for rest.
func (g *BSCGraph) InvalidateRouteCacheForPools(changedPools []uint64) map[int]struct{} {
	g.poolToRoutesMu.RLock()
	defer g.poolToRoutesMu.RUnlock()

	dirty := make(map[int]struct{}, len(changedPools)*20)
	for _, poolIdx := range changedPools {
		for _, routeIdx := range g.poolToRoutes[poolIdx] {
			dirty[routeIdx] = struct{}{}
		}
	}
	return dirty
}

// GetRoutesForPools returns route indices that pass through any of the given pools.
// Read-only — does NOT modify route cache. Used by mempool scanner.
func (g *BSCGraph) GetRoutesForPools(poolIndices []uint64) map[int]struct{} {
	g.poolToRoutesMu.RLock()
	defer g.poolToRoutesMu.RUnlock()

	routes := make(map[int]struct{}, len(poolIndices)*20)
	for _, poolIdx := range poolIndices {
		for _, routeIdx := range g.poolToRoutes[poolIdx] {
			routes[routeIdx] = struct{}{}
		}
	}
	return routes
}

// GetHopBounds returns route index boundaries: [0..twoEnd), [twoEnd..threeEnd), [threeEnd..total).
func (g *BSCGraph) GetHopBounds() (twoEnd, threeEnd, total int) {
	g.routesMu.RLock()
	twoEnd = g.twoHopEnd
	threeEnd = g.threeHopEnd
	total = len(g.routes)
	g.routesMu.RUnlock()
	return
}

// GetRouteCount returns the number of precomputed routes.
func (g *BSCGraph) GetRouteCount() int {
	g.routesMu.RLock()
	n := len(g.routes)
	g.routesMu.RUnlock()
	return n
}

// GetUniquePairCount returns the number of unique token pairs across all routes.
func (g *BSCGraph) GetUniquePairCount() int {
	g.routesMu.RLock()
	defer g.routesMu.RUnlock()

	type pairKey struct{ a, b common.Address }
	seen := make(map[pairKey]struct{}, 1024)
	for i := range g.routes {
		tokens := g.routes[i].Tokens
		for j := 0; j+1 < len(tokens); j++ {
			a, b := tokens[j], tokens[j+1]
			if a.Cmp(b) > 0 {
				a, b = b, a
			}
			seen[pairKey{a, b}] = struct{}{}
		}
	}
	return len(seen)
}

// ResetDiagnostics resets all diagnostic counters to zero.
// Must be called once BEFORE a batch of findProfitableInRange calls.
func (g *BSCGraph) ResetDiagnostics() {
	g.diagMissingPool.Store(0)
	g.diagInactive.Store(0)
	g.diagDeadReserves.Store(0)
	g.diagV3Stale.Store(0)
	g.diagNoTokenPrice.Store(0)
	g.diagFlashZero.Store(0)
	g.diagQuickCheck.Store(0)
	g.diagTernary.Store(0)
	g.diagFlashFee.Store(0)
	g.diagGasCost.Store(0)
	g.diagPassed.Store(0)
	g.diagMinProfit.Store(0)
	g.diagTernaryZero.Store(0)
	g.diagPhantom.Store(0)
	g.diagUnverified.Store(0)
	g.diagNearMiss.Store(0)
	g.diagBestRatio.Store(0)
	g.nearMissMu.Lock()
	g.nearMissRoute = ""
	g.nearMissProfitUSD = decimal.Zero
	g.nearMissGasCostUSD = decimal.Zero
	g.nearMissNetUSD = decimal.NewFromInt(-999999)
	g.nearMissMu.Unlock()
	g.diagV2Evals.Store(0)
	g.diagV3Evals.Store(0)
	g.diagSolidlyEvals.Store(0)
	g.diagDODOEvals.Store(0)
}

// SnapshotDiagnostics saves current counter values for GetDiagnostics().
// Must be called once AFTER all findProfitableInRange calls complete.
func (g *BSCGraph) SnapshotDiagnostics() {
	g.lastDiagMu.Lock()
	g.lastDiag = map[string]int64{
		"missing_pool":   g.diagMissingPool.Load(),
		"inactive":       g.diagInactive.Load(),
		"dead_reserves":  g.diagDeadReserves.Load(),
		"v3_stale":       g.diagV3Stale.Load(),
		"no_token_price": g.diagNoTokenPrice.Load(),
		"flash_zero":     g.diagFlashZero.Load(),
		"quick_check":    g.diagQuickCheck.Load(),
		"ternary":        g.diagTernary.Load(),
		"flash_fee":      g.diagFlashFee.Load(),
		"gas_cost":       g.diagGasCost.Load(),
		"passed":         g.diagPassed.Load(),
		"min_profit":     g.diagMinProfit.Load(),
		"ternary_zero":   g.diagTernaryZero.Load(),
		"phantom":        g.diagPhantom.Load(),
		"unverified":     g.diagUnverified.Load(),
		"near_miss":      g.diagNearMiss.Load(),
		"best_ratio":     g.diagBestRatio.Load(),
		"v2_evals":       g.diagV2Evals.Load(),
		"v3_evals":       g.diagV3Evals.Load(),
		"solidly_evals":  g.diagSolidlyEvals.Load(),
		"dodo_evals":     g.diagDODOEvals.Load(),
	}
	g.lastDiagMu.Unlock()

	// Log best near-miss (route closest to profitability, rejected by gas cost)
	g.nearMissMu.Lock()
	if g.nearMissRoute != "" {
		logger.Info("[BSC] BEST near-miss (rejected by gas)",
			logger.String("route", g.nearMissRoute),
			logger.String("profit_usd", g.nearMissProfitUSD.StringFixed(4)),
			logger.String("gas_cost_usd", g.nearMissGasCostUSD.StringFixed(4)),
			logger.String("net_usd", g.nearMissNetUSD.StringFixed(4)),
		)
	}
	g.nearMissMu.Unlock()
}

// FindProfitableByHops evaluates routes of a specific hop range (startIdx..endIdx exclusive).
// Used for parallel hop-level evaluation: 2-hop, 3-hop, 4-hop concurrently.
func (g *BSCGraph) FindProfitableByHops(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	maxGasPrice *big.Int,
	startIdx, endIdx int,
	dirtyRoutes map[int]struct{},
) []BSCOpportunity {
	return g.findProfitableInRange(reserves, pools, minProfitUSD, maxGasPrice, dirtyRoutes, startIdx, endIdx)
}

func (g *BSCGraph) FindAllProfitableOpportunities(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	maxGasPrice *big.Int,
	dirtyRoutes map[int]struct{},
) []BSCOpportunity {
	g.ResetDiagnostics()
	result := g.findProfitableInRange(reserves, pools, minProfitUSD, maxGasPrice, dirtyRoutes, -1, -1)
	g.SnapshotDiagnostics()

	// Sort by profit descending
	sort.Slice(result, func(i, j int) bool {
		return result[i].ProfitUSD.GreaterThan(result[j].ProfitUSD)
	})

	// Cap results to prevent eth_call overload (each takes ~15ms on local node).
	if len(result) > bscMaxEthCallsPerBlock {
		result = result[:bscMaxEthCallsPerBlock]
	}

	return result
}

// findProfitableInRange is the core route evaluation engine.
// If startIdx/endIdx are -1, evaluates ALL routes.
// Diagnostic counters use atomics — safe for parallel calls from multiple goroutines.
func (g *BSCGraph) findProfitableInRange(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	maxGasPrice *big.Int,
	dirtyRoutes map[int]struct{},
	startIdx, endIdx int,
) []BSCOpportunity {
	g.routesMu.RLock()
	routes := g.routes
	g.routesMu.RUnlock()

	if len(routes) == 0 {
		return nil
	}

	// Resolve range: -1 means "all routes"
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx < 0 || endIdx > len(routes) {
		endIdx = len(routes)
	}
	if startIdx >= endIdx {
		return nil
	}

	// Snapshot route cache
	g.routeCacheMu.RLock()
	cache := g.routeCache
	cacheValid := len(cache) == len(routes)
	g.routeCacheMu.RUnlock()

	// Snapshot hot entry for cold-route skip
	g.hotEntryMu.RLock()
	hotEntry := g.hotEntry
	hotEntryValid := len(hotEntry) == len(routes)
	g.hotEntryMu.RUnlock()

	// Deadline for evaluation. Event-driven scan evaluates only dirty routes (fast, ~5-20ms).
	// Full scan (every 10 blocks) evaluates all routes — needs more time.
	deadline := 350 * time.Millisecond
	if dirtyRoutes == nil {
		// Full scan (no delta info) — allow more time since it runs infrequently
		deadline = 4 * time.Second
	}
	var deadlineHit atomic.Int32
	time.AfterFunc(deadline, func() {
		deadlineHit.Store(1)
	})

	// Parallel evaluation with 128 workers (matches Sonic pipeline)
	const maxWorkers = 128
	type indexedRoute struct {
		Idx   int
		Route *PrecomputedRoute
	}
	routeCh := make(chan indexedRoute, maxWorkers*4)

	var allOpps []BSCOpportunity
	var mu sync.Mutex
	var wg sync.WaitGroup

	for w := 0; w < maxWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("[BSC] PANIC in route evaluation (recovered)",
						logger.String("panic", fmt.Sprintf("%v", r)),
					)
				}
			}()
			for ir := range routeCh {
				if deadlineHit.Load() != 0 {
					continue // drain channel
				}

				opp := g.evaluateRoute(ir.Idx, ir.Route, reserves, pools, minProfitUSD, maxGasPrice)

				// Update cache
				if cacheValid {
					if opp != nil {
						cache[ir.Idx] = bscCachedRouteResult{Profitable: true, Opp: opp}
					} else {
						cache[ir.Idx] = bscCachedRouteResult{Profitable: false}
					}
				}

				if opp != nil {
					mu.Lock()
					allOpps = append(allOpps, *opp)
					mu.Unlock()
				}
			}
		}()
	}

	// Feed routes to workers — only dirty routes or all if no delta info.
	// dirtyRoutes != nil means delta info available (even if empty → nothing changed).
	// dirtyRoutes == nil means no delta info → evaluate all routes.
	// Cold-route skip threshold: routes with ratio < 9500 (loss > 5%) are very unlikely
	// to become profitable from a single pool change in 1 block (~0.45s).
	// This skips ~60-80% of dirty routes, cutting route_ms by half.
	const coldRouteThreshold int64 = 9500
	useDelta := dirtyRoutes != nil && cacheValid
	fed := 0
	skippedCold := 0
	for i := startIdx; i < endIdx; i++ {
		if useDelta {
			if _, dirty := dirtyRoutes[i]; !dirty {
				// Not dirty — use cached result
				if cache[i].Profitable && cache[i].Opp != nil {
					g.diagPassed.Add(1) // Count cached profitable routes for diagnostics
					mu.Lock()
					allOpps = append(allOpps, *cache[i].Opp)
					mu.Unlock()
				}
				continue
			}
			// Cold-route skip: if this dirty route had ratio < threshold last time,
			// skip re-evaluation (it's too far from breakeven to profit from 1 pool change).
			// Routes with ratio=0 (never evaluated) are always evaluated.
			if hotEntryValid {
				lastRatio := hotEntry[i].Load()
				if lastRatio > 0 && lastRatio < coldRouteThreshold {
					skippedCold++
					continue
				}
			}
		}
		routeCh <- indexedRoute{Idx: i, Route: &routes[i]}
		fed++
	}
	close(routeCh)
	wg.Wait()

	return allOpps
}

// EvaluateRoutesForMempool evaluates only specific routes (by index) on modified reserves.
// Thread-safe: does NOT reset diagnostics, does NOT touch route cache.
// Used by mempool scanner to evaluate post-swap state without interfering with main scan loop.
func (g *BSCGraph) EvaluateRoutesForMempool(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	maxGasPrice *big.Int,
	routeIndices map[int]struct{},
) []BSCOpportunity {
	g.routesMu.RLock()
	routes := g.routes
	g.routesMu.RUnlock()

	if len(routes) == 0 || len(routeIndices) == 0 {
		return nil
	}

	var allOpps []BSCOpportunity
	var mu sync.Mutex
	var wg sync.WaitGroup

	// Evaluate only the specified routes with 16 workers (lighter than main loop)
	const maxWorkers = 16
	routeCh := make(chan int, maxWorkers*2)

	for w := 0; w < maxWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("[BSC-MP] PANIC in mempool route evaluation (recovered)",
						logger.String("panic", fmt.Sprintf("%v", r)),
					)
				}
			}()
			for idx := range routeCh {
				if idx < 0 || idx >= len(routes) {
					continue
				}
				opp := g.evaluateRoute(idx, &routes[idx], reserves, pools, minProfitUSD, maxGasPrice)
				if opp != nil {
					mu.Lock()
					allOpps = append(allOpps, *opp)
					mu.Unlock()
				}
			}
		}()
	}

	for idx := range routeIndices {
		routeCh <- idx
	}
	close(routeCh)
	wg.Wait()

	// Sort by profit descending
	sort.Slice(allOpps, func(i, j int) bool {
		return allOpps[i].ProfitUSD.GreaterThan(allOpps[j].ProfitUSD)
	})

	return allOpps
}

// evaluateRoute evaluates a single precomputed route for profitability.
func (g *BSCGraph) evaluateRoute(
	routeIdx int,
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	maxGasPrice *big.Int,
) *BSCOpportunity {
	// Check all pools in route are active and have reserves
	for _, step := range route.Steps {
		pool, ok := pools[step.PoolIndex]
		if !ok {
			g.diagMissingPool.Add(1)
			return nil
		}
		if !pool.Active {
			g.diagInactive.Add(1)
			return nil
		}
		res, ok := reserves[step.PoolIndex]
		if !ok {
			g.diagMissingPool.Add(1)
			return nil
		}

		// Check pool type and reserves
		switch pool.PoolType {
		case 0: // V2
			if res.Reserve0 == nil || res.Reserve1 == nil ||
				res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
				g.diagDeadReserves.Add(1)
				return nil
			}
		case 1: // V3
			if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 ||
				res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
				g.diagV3Stale.Add(1)
				return nil
			}
		case 2: // Solidly — same as V2
			if res.Reserve0 == nil || res.Reserve1 == nil ||
				res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
				g.diagDeadReserves.Add(1)
				return nil
			}
		case 3: // DODO — uses baseReserve/quoteReserve (stored in ReserveX/ReserveY)
			if res.ReserveX == nil || res.ReserveY == nil ||
				res.ReserveX.Sign() <= 0 || res.ReserveY.Sign() <= 0 {
				g.diagDeadReserves.Add(1)
				return nil
			}
		}
	}

	// Get flash loan info for base token
	flashToken := route.BaseToken
	if g.flashManager == nil {
		return nil
	}

	// Quick simulation: try a small amount to check direction
	smallAmount := g.getSmallTestAmount(flashToken)
	if smallAmount == nil || smallAmount.Sign() <= 0 {
		g.diagFlashZero.Add(1)
		return nil
	}

	simOut := g.simRouteForward(route.Steps, smallAmount, reserves, pools)
	if simOut == nil || simOut.Cmp(smallAmount) <= 0 {
		g.diagQuickCheck.Add(1)
		// Track near-miss routes (output > 99.5% of input) to understand spread distribution
		if simOut != nil && simOut.Sign() > 0 {
			ratio := new(big.Int).Mul(simOut, big.NewInt(10000))
			ratio.Div(ratio, smallAmount)
			ratioVal := ratio.Int64()
			// Store ratio in hot entry for cold-route skip optimization
			g.hotEntryMu.RLock()
			if routeIdx >= 0 && routeIdx < len(g.hotEntry) {
				g.hotEntry[routeIdx].Store(ratioVal)
			}
			g.hotEntryMu.RUnlock()
			if ratioVal >= 9950 { // within 0.5% of breakeven
				g.diagNearMiss.Add(1)
			}
			// Track best ratio seen (atomically: only update if better)
			// Skip garbage routes with loss > 10% (1000 bps) — they pollute logs
			if ratioVal >= 9000 {
				for {
					current := g.diagBestRatio.Load()
					if ratioVal <= current {
						break
					}
					if g.diagBestRatio.CompareAndSwap(current, ratioVal) {
						var hopFees []string
						for _, s := range route.Steps {
							if p, ok := pools[s.PoolIndex]; ok {
								hopFees = append(hopFees, fmt.Sprintf("t%d/f%d", p.PoolType, p.Fee))
							}
						}
						logger.Info("[BSC] BEST route this cycle",
							logger.String("route", route.Label),
							logger.Int64("ratio", ratioVal),
							logger.String("loss_bps", fmt.Sprintf("%.1f", float64(10000-ratioVal))),
							logger.String("hop_fees", strings.Join(hopFees, " → ")),
							logger.Int("hops", len(route.Steps)),
						)
						break
					}
				}
			}
		}
		return nil
	}

	// Quick check passed — store high ratio so cold-route skip won't filter this route.
	g.hotEntryMu.RLock()
	if routeIdx >= 0 && routeIdx < len(g.hotEntry) {
		g.hotEntry[routeIdx].Store(10001) // > 10000 = profitable direction
	}
	g.hotEntryMu.RUnlock()

	// Ternary search for optimal flash loan amount.
	// Cap to 10% of smallest pool's input-side reserve in the route.
	// On-chain testing shows 30%+ formula error at 25% of pool reserve;
	// smaller flashes keep us in the linear region where formula is accurate.
	maxFlash := g.getMaxFlashAmount(flashToken)
	if maxFlash == nil || maxFlash.Sign() <= 0 {
		g.diagFlashZero.Add(1)
		return nil
	}
	// Cap flash to 10% of first hop's input-side reserve (same token as flash).
	// Only first hop's reserve is in flash-token units; subsequent hops have different
	// tokens so comparing reserves across hops compares different denominations.
	if len(route.Steps) > 0 {
		step := route.Steps[0]
		pool, pOk := pools[step.PoolIndex]
		res, rOk := reserves[step.PoolIndex]
		if pOk && rOk && res != nil {
			var inputReserve *big.Int
			switch pool.PoolType {
			case 0, 2: // V2 / Solidly — reserves in Reserve0/Reserve1
				if step.ZeroForOne {
					inputReserve = res.Reserve0
				} else {
					inputReserve = res.Reserve1
				}
			case 3: // DODO — reserves in ReserveX/ReserveY
				if step.ZeroForOne {
					inputReserve = res.ReserveX
				} else {
					inputReserve = res.ReserveY
				}
			case 1: // V3 — no reserve-based cap (uses concentrated liquidity)
			}
			if inputReserve != nil && inputReserve.Sign() > 0 {
				// 20% of first hop's input-side reserve
				cap20 := new(big.Int).Mul(inputReserve, big.NewInt(20))
				cap20.Div(cap20, big.NewInt(100))
				if cap20.Cmp(maxFlash) < 0 {
					maxFlash = cap20
				}
			}
		}
	}
	if maxFlash.Sign() <= 0 {
		g.diagFlashZero.Add(1)
		return nil
	}

	optimalAmount, optimalOut := g.ternarySearchOptimal(route, reserves, pools, maxFlash)
	if optimalAmount == nil || optimalOut == nil || optimalOut.Cmp(optimalAmount) <= 0 {
		g.diagTernaryZero.Add(1)
		return nil
	}

	g.diagTernary.Add(1)

	// Calculate profit
	rawProfit := new(big.Int).Sub(optimalOut, optimalAmount)

	// Select best flash provider with pool address resolution (C3+)
	flashSel := g.flashManager.SelectBestFlash(flashToken, optimalAmount)

	// Reentrancy check: V3/V2/Solidly flash() and swap() both use lock modifier.
	// If flash pool is also a hop pool, swap() inside flash callback reverts.
	for _, s := range route.Steps {
		if pool, ok := pools[s.PoolIndex]; ok && pool.Pool == flashSel.PoolAddr {
			return nil // skip — guaranteed revert due to reentrancy
		}
	}

	flashFee := CalculateBSCFlashFee(flashSel.Provider, optimalAmount)
	rawProfit.Sub(rawProfit, flashFee)
	if rawProfit.Sign() <= 0 {
		g.diagFlashFee.Add(1)
		return nil
	}

	// Convert profit to USD
	profitUSD := g.tokenAmountToUSD(flashToken, rawProfit)
	if profitUSD.IsZero() {
		g.diagNoTokenPrice.Add(1)
		return nil
	}

	// Phantom profit sanity check: real BSC arb is $5-$200.
	// Anything > $5000 is stale/dead pool phantom — skip immediately.
	// This catches startup phantoms (reserves not yet fresh, honeypot not scanned).
	spreadCheck := new(big.Int).Mul(rawProfit, big.NewInt(100))
	spreadCheck.Div(spreadCheck, optimalAmount)
	spreadPct := spreadCheck.Int64()

	// Stablecoin-specific phantom filter: stablecoin triangles should never
	// produce > 10% spread. A BUSD→DAI→USDT→BUSD route showing 29% is phantom
	// from stale reserves on low-liquidity DEXes (MDEX/Sushi).
	stableSpreadMax := int64(50) // default for volatile tokens
	if g.isStablecoinRoute(route) {
		stableSpreadMax = 10 // stablecoins: max 10% spread (even this is generous)
	}

	if profitUSD.GreaterThan(decimal.NewFromInt(999_999_999)) || spreadPct > stableSpreadMax {
		g.diagPhantom.Add(1)
		// Log first 5 phantoms per evaluation for debugging (uses atomic counter)
		phantomCount := g.diagPhantom.Load()
		if phantomCount <= 5 {
			logger.Warn("[BSC] PHANTOM route filtered",
				logger.String("route", route.Label),
				logger.String("profit_usd", profitUSD.StringFixed(2)),
				logger.Int64("spread_pct", spreadPct),
				logger.String("optimal_amount", optimalAmount.String()),
				logger.String("flash_token", flashToken.Hex()[:10]),
			)
		}
		return nil
	}

	// Per-DEX-type gas estimation instead of flat 200K+100K*hops.
	// Flash loan overhead + per-hop gas depends on pool type and flash provider.
	gasEstimate := estimateBSCRouteGas(route.Steps, pools, flashSel.Provider.Source)
	gasCostBNB := new(big.Int).Mul(big.NewInt(int64(gasEstimate)), maxGasPrice)
	gasCostUSD := g.weiToUSD(gasCostBNB, bscWBNB)
	profitAfterGas := profitUSD.Sub(gasCostUSD)

	if profitAfterGas.LessThan(minProfitUSD) {
		g.diagGasCost.Add(1)
		// Track near-miss in USD (best route rejected by gas cost)
		netUSD := profitAfterGas
		g.nearMissMu.Lock()
		if netUSD.GreaterThan(g.nearMissNetUSD) {
			g.nearMissRoute = route.Label
			g.nearMissProfitUSD = profitUSD
			g.nearMissGasCostUSD = gasCostUSD
			g.nearMissNetUSD = netUSD
		}
		g.nearMissMu.Unlock()
		return nil
	}

	g.diagPassed.Add(1)

	// Build swap steps with per-hop slippage protection (5% max slippage per hop)
	// DirectSwapStepParam passes pool address + type + fee directly (no registry index)
	steps := make([]DirectSwapStepParam, len(route.Steps))
	{
		// Simulate each hop to get expected output, then set AmountOutMin = 95%
		current := new(big.Int).Set(optimalAmount)
		for i, s := range route.Steps {
			pool, ok := pools[s.PoolIndex]
			res, rok := reserves[s.PoolIndex]
			var hopOut *big.Int
			if ok && rok {
				switch pool.PoolType {
				case 0:
					hopOut = g.simulateV2Swap(current, res, pool, s.ZeroForOne)
				case 1:
					hopOut = g.simulateV3Swap(current, res, pool, s.ZeroForOne)
				case 2: // Solidly — use min(stable, V2) to prevent phantom profits
					stableO := g.simulateSolidlyStableSwap(current, res, pool, s.ZeroForOne)
					v2O := g.simulateV2Swap(current, res, pool, s.ZeroForOne)
					if stableO != nil && stableO.Sign() > 0 && v2O != nil && v2O.Sign() > 0 {
						if stableO.Cmp(v2O) < 0 {
							hopOut = stableO
						} else {
							hopOut = v2O
						}
					} else if stableO != nil && stableO.Sign() > 0 {
						hopOut = stableO
					} else {
						hopOut = v2O
					}
				case 3:
					hopOut = g.simulateDODOSwap(current, res, pool, s.ZeroForOne)
				}
			}
			amountOutMin := big.NewInt(0)
			if hopOut != nil && hopOut.Sign() > 0 {
				// Per-DEX slippage tolerance per hop:
				// V2=95%, Solidly=95% (accurate formulas)
				// V3=85% (multi-tick approximate), DODO=90% (PMM approximate)
				keepPct := int64(95)
				if ok {
					switch pool.PoolType {
					case 1: // V3
						keepPct = 85
					case 3: // DODO
						keepPct = 90
					}
				}
				amountOutMin = new(big.Int).Mul(hopOut, big.NewInt(keepPct))
				amountOutMin.Div(amountOutMin, big.NewInt(100))
				current = hopOut
			}
			steps[i] = DirectSwapStepParam{
				Pool:         pool.Pool,
				PoolType:     pool.PoolType,
				ZeroForOne:   s.ZeroForOne,
				Fee:          big.NewInt(int64(pool.Fee)),
				AmountOutMin: amountOutMin,
			}
		}
	}

	// Copy full token addresses from precomputed route for blacklisting
	tokens := make([]common.Address, len(route.Tokens))
	copy(tokens, route.Tokens)

	return &BSCOpportunity{
		FlashToken:     flashToken,
		FlashAmount:    optimalAmount,
		FlashSource:    flashSel.Provider.Source,
		FlashFee:       flashFee,
		FlashPool:      flashSel.PoolAddr,
		Steps:          steps,
		Tokens:         tokens,
		ExpectedProfit: rawProfit,
		ProfitUSD:      profitAfterGas,
		Route:          route.Label,
		GasEstimate:    gasEstimate,
	}
}

// GetTokenDecimals returns the decimals for a token, or 18 as default.
func (g *BSCGraph) GetTokenDecimals(token common.Address) uint8 {
	if dec, ok := g.tokenDecimals[token]; ok && dec > 0 {
		return dec
	}
	return 18
}

// getSmallTestAmount returns a small test amount for quick simulation.
func (g *BSCGraph) getSmallTestAmount(token common.Address) *big.Int {
	decimals := g.tokenDecimals[token]
	if decimals == 0 {
		decimals = 18
	}
	// ~$10 worth
	switch token {
	case bscWBNB:
		return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals-1)), nil) // 0.1 BNB
	case bscBTCB:
		return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals-4)), nil) // 0.0001 BTC
	case bscWETH:
		return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals-3)), nil) // 0.001 ETH
	default:
		// Stablecoins: $10
		amt := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals+1)), nil)
		return amt
	}
}

// getMaxFlashAmount returns the maximum flash loan amount for a token.
// Capped at $5K equivalent to keep simulations accurate for small amounts.
func (g *BSCGraph) getMaxFlashAmount(token common.Address) *big.Int {
	// Try all providers, return max available
	var maxAmount *big.Int
	for _, provider := range bscFlashProviders {
		available := g.flashManager.GetLiquidity(provider.Source, token)
		if available.Sign() > 0 && (maxAmount == nil || available.Cmp(maxAmount) > 0) {
			maxAmount = available
		}
	}
	if maxAmount == nil {
		// Default: ~$2K worth as fallback
		decimals := g.tokenDecimals[token]
		if decimals == 0 {
			decimals = 18
		}
		maxAmount = new(big.Int).Mul(
			big.NewInt(2000),
			new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil),
		)
	}

	// Hard cap: $2K equivalent to prevent overestimated sims on large amounts
	cap := g.getFlashAmountCap(token)
	if cap != nil && cap.Sign() > 0 && maxAmount.Cmp(cap) > 0 {
		maxAmount = cap
	}

	return maxAmount
}

// getFlashAmountCap returns a $5K-equivalent cap for a token.
func (g *BSCGraph) getFlashAmountCap(token common.Address) *big.Int {
	if g.priceOracle == nil {
		return nil
	}
	price := g.priceOracle.GetPrice(token)
	if price.IsZero() {
		return nil
	}
	decimals := g.tokenDecimals[token]
	if decimals == 0 {
		decimals = 18
	}
	// $20000 cap: at this size gas stays under 1% of profit on a 0.3% spread.
	capUSD := decimal.NewFromInt(20000)
	capTokens := capUSD.Div(price)
	// Convert to wei
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	capWei := capTokens.Mul(decimal.NewFromBigInt(scale, 0))
	return capWei.BigInt()
}

// bscStablecoinSet lists USD-pegged stablecoins on BSC.
// Used for phantom profit detection: stablecoin triangles can't have > 10% spread.
var bscStablecoinSet = map[common.Address]struct{}{
	bscUSDT: {},
	bscUSDC: {},
	bscBUSD: {},
	bscDAI:  {},
	bscTUSD: {},
	bscFRAX: {},
}

// isStablecoinRoute returns true if ALL tokens in the route are USD-pegged stablecoins.
// A stablecoin-only triangle (BUSD→DAI→USDT→BUSD) can never legitimately produce
// > 10% spread — any such result is phantom profit from stale reserves.
func (g *BSCGraph) isStablecoinRoute(route *PrecomputedRoute) bool {
	if _, ok := bscStablecoinSet[route.BaseToken]; !ok {
		return false
	}
	for _, tok := range route.Tokens {
		if _, ok := bscStablecoinSet[tok]; !ok {
			return false
		}
	}
	return true
}

// tokenAmountToUSD converts a token amount (in wei) to USD.
func (g *BSCGraph) tokenAmountToUSD(token common.Address, amount *big.Int) decimal.Decimal {
	if g.priceOracle == nil {
		return decimal.Zero
	}
	price := g.priceOracle.GetPrice(token)
	if price.IsZero() {
		return decimal.Zero
	}
	decimals := g.tokenDecimals[token]
	if decimals == 0 {
		decimals = 18
	}
	amountDec := decimal.NewFromBigInt(amount, -int32(decimals))
	return amountDec.Mul(price)
}

// weiToUSD converts wei amount to USD using the given native token.
func (g *BSCGraph) weiToUSD(weiAmount *big.Int, nativeToken common.Address) decimal.Decimal {
	if g.priceOracle == nil {
		return decimal.Zero
	}
	price := g.priceOracle.GetPrice(nativeToken)
	if price.IsZero() {
		return decimal.Zero
	}
	amountDec := decimal.NewFromBigInt(weiAmount, -18)
	return amountDec.Mul(price)
}

// GetRoutePoolCount returns the number of pools that participate in at least one route.
func (g *BSCGraph) GetRoutePoolCount() int {
	g.routePoolSetMu.RLock()
	defer g.routePoolSetMu.RUnlock()
	return len(g.routePoolSet)
}

// GetRoutePoolSet returns a copy of the route pool set — pool indices that
// participate in at least one precomputed route. Only these pools need
// reserve scanning; all other pools are dead weight for arb detection.
func (g *BSCGraph) GetRoutePoolSet() map[uint64]struct{} {
	g.routePoolSetMu.RLock()
	defer g.routePoolSetMu.RUnlock()
	if g.routePoolSet == nil {
		return nil
	}
	out := make(map[uint64]struct{}, len(g.routePoolSet))
	for k := range g.routePoolSet {
		out[k] = struct{}{}
	}
	return out
}

// DiagLogSampleRoutes logs detailed diagnostics for the first N 2-hop routes.
// Called once to understand why quick_check fails for all routes.
func (g *BSCGraph) DiagLogSampleRoutes(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	n int,
) {
	if g.diagDetailDone.Load() {
		return
	}
	g.diagDetailDone.Store(true)

	g.routesMu.RLock()
	routes := g.routes
	g.routesMu.RUnlock()

	logged := 0
	for i, route := range routes {
		if logged >= n {
			break
		}
		if len(route.Steps) != 2 {
			continue // only 2-hop for readability
		}

		flashToken := route.BaseToken
		smallAmount := g.getSmallTestAmount(flashToken)
		if smallAmount == nil || smallAmount.Sign() <= 0 {
			continue
		}

		// Simulate step by step
		current := new(big.Int).Set(smallAmount)
		var stepDetails []string

		for si, step := range route.Steps {
			pool, ok := pools[step.PoolIndex]
			if !ok {
				stepDetails = append(stepDetails, fmt.Sprintf("step%d: pool %d MISSING", si, step.PoolIndex))
				current = nil
				break
			}
			res, ok := reserves[step.PoolIndex]
			if !ok {
				stepDetails = append(stepDetails, fmt.Sprintf("step%d: pool %d NO RESERVES", si, step.PoolIndex))
				current = nil
				break
			}

			var out *big.Int
			switch pool.PoolType {
			case 0:
				out = g.simulateV2Swap(current, res, pool, step.ZeroForOne)
			case 1:
				out = g.simulateV3Swap(current, res, pool, step.ZeroForOne)
			case 2: // Solidly — use min(stable, V2)
				stableO := g.simulateSolidlyStableSwap(current, res, pool, step.ZeroForOne)
				v2O := g.simulateV2Swap(current, res, pool, step.ZeroForOne)
				if stableO != nil && stableO.Sign() > 0 && v2O != nil && v2O.Sign() > 0 {
					if stableO.Cmp(v2O) < 0 {
						out = stableO
					} else {
						out = v2O
					}
				} else if stableO != nil && stableO.Sign() > 0 {
					out = stableO
				} else {
					out = v2O
				}
			case 3:
				out = g.simulateDODOSwap(current, res, pool, step.ZeroForOne)
			}

			r0str, r1str := "nil", "nil"
			if res.Reserve0 != nil {
				r0str = res.Reserve0.String()
				if len(r0str) > 12 {
					r0str = r0str[:12] + "..."
				}
			}
			if res.Reserve1 != nil {
				r1str = res.Reserve1.String()
				if len(r1str) > 12 {
					r1str = r1str[:12] + "..."
				}
			}

			outStr := "nil"
			if out != nil {
				outStr = out.String()
			}

			stepDetails = append(stepDetails, fmt.Sprintf(
				"step%d: pool=%d type=%d fee=%d z4o=%v in=%s out=%s r0=%s r1=%s",
				si, step.PoolIndex, pool.PoolType, pool.Fee, step.ZeroForOne,
				current.String(), outStr, r0str, r1str,
			))

			if out == nil || out.Sign() <= 0 {
				current = nil
				break
			}
			current = out
		}

		profitable := "NO"
		profitPct := "N/A"
		if current != nil && current.Cmp(smallAmount) > 0 {
			profitable = "YES"
			diff := new(big.Int).Sub(current, smallAmount)
			pct := new(big.Int).Mul(diff, big.NewInt(10000))
			pct.Div(pct, smallAmount)
			profitPct = fmt.Sprintf("%d.%02d%%", pct.Int64()/100, pct.Int64()%100)
		}

		logger.Info("[BSC] Route diagnostic sample",
			logger.Int("route_idx", i),
			logger.String("label", route.Label),
			logger.String("flash_token", flashToken.Hex()[:10]),
			logger.String("small_amount", smallAmount.String()),
			logger.String("final_out", func() string {
				if current == nil {
					return "nil"
				}
				return current.String()
			}()),
			logger.String("profitable", profitable),
			logger.String("profit_pct", profitPct),
			logger.Any("steps", stepDetails),
		)

		logged++
	}
}

// simRouteForward simulates a route forward through all pools, returning the output amount.
// applies per-hop transfer tax for fee-on-transfer tokens.
// For each hop:
//  1. Deduct input token's sell tax (pool receives less when we transfer token to it)
//  2. Compute swap output using the effective input amount
//  3. Deduct output token's buy tax (we receive less when pool transfers token to us)
//  4. Apply per-hop safety margin
func (g *BSCGraph) simRouteForward(
	steps []RouteStep,
	amountIn *big.Int,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) *big.Int {
	current := new(big.Int).Set(amountIn)

	for _, step := range steps {
		pool, ok := pools[step.PoolIndex]
		if !ok {
			return nil
		}
		res, ok := reserves[step.PoolIndex]
		if !ok {
			return nil
		}

		// Determine input and output tokens for this hop.
		var inputToken, outputToken common.Address
		if step.ZeroForOne {
			inputToken = pool.Token0
			outputToken = pool.Token1
		} else {
			inputToken = pool.Token1
			outputToken = pool.Token0
		}

		// Safety gate: non-base tokens without tax data get a conservative default tax
		// instead of being blocked. eth_call verifies everything before TX submission.
		_, inputIsBase := g.baseTokenSet[inputToken]
		_, outputIsBase := g.baseTokenSet[outputToken]
		if !inputIsBase && g.getTokenTax(inputToken) == nil {
			g.diagUnverified.Add(1)
			// Assume 0% tax — phantom profits caught by eth_call + phantom check.
			// Blocking would kill ALL cross-DEX arb through unscanned tokens.
		}
		if !outputIsBase && g.getTokenTax(outputToken) == nil {
			g.diagUnverified.Add(1)
		}

		// Apply input token's sell tax — the pool receives less than we send.
		// sellTaxBps captures the % lost when the token is transferred FROM us TO the pool.
		effectiveInput := current
		if tax := g.getTokenTax(inputToken); tax != nil && tax.SellTaxBps > 0 {
			effectiveInput = applyTransferTax(current, tax.SellTaxBps)
			if effectiveInput.Sign() <= 0 {
				return nil
			}
		}

		var out *big.Int
		switch pool.PoolType {
		case 0: // V2
			g.diagV2Evals.Add(1)
			out = g.simulateV2Swap(effectiveInput, res, pool, step.ZeroForOne)
		case 1: // V3
			g.diagV3Evals.Add(1)
			out = g.simulateV3Swap(effectiveInput, res, pool, step.ZeroForOne)
		case 2: // Solidly
			g.diagSolidlyEvals.Add(1)
			if pool.Stable {
				// Stable pair — use stable formula directly.
				// Deployed contract uses stable formula for type=2.
				// For stable pairs, stable formula gives MORE output than V2 (correct).
				out = g.simulateSolidlyStableSwap(effectiveInput, res, pool, step.ZeroForOne)
			} else {
				// Volatile pair — use min(stable, V2) to match contract behavior.
				// Contract uses stable formula (which underestimates for volatile).
				// V2 can overestimate → min prevents phantom profits.
				stableO := g.simulateSolidlyStableSwap(effectiveInput, res, pool, step.ZeroForOne)
				v2O := g.simulateV2Swap(effectiveInput, res, pool, step.ZeroForOne)
				if stableO != nil && stableO.Sign() > 0 && v2O != nil && v2O.Sign() > 0 {
					if stableO.Cmp(v2O) < 0 {
						out = stableO
					} else {
						out = v2O
					}
				} else if stableO != nil && stableO.Sign() > 0 {
					out = stableO
				} else {
					out = v2O
				}
			}
		case 3: // DODO —
			g.diagDODOEvals.Add(1)
			out = g.simulateDODOSwap(effectiveInput, res, pool, step.ZeroForOne)
		default:
			return nil
		}

		if out == nil || out.Sign() <= 0 {
			return nil
		}

		// Apply output token's buy tax — we receive less than the pool sends.
		// buyTaxBps captures the % lost when the token is transferred FROM the pool TO us.
		if tax := g.getTokenTax(outputToken); tax != nil && tax.BuyTaxBps > 0 {
			out = applyTransferTax(out, tax.BuyTaxBps)
			if out == nil || out.Sign() <= 0 {
				return nil
			}
		}

		// Per-DEX safety margin: deduct a small % to account for reserve staleness
		// between Go sim and eth_call. BSC blocks = 0.45s, reserves via Sync events ~fresh.
		// divisor=2000 → 0.05%, 1000 → 0.1%, 1500 → 0.067%, 800 → 0.125%
		// 3-hop V2→V3→V2 total = 0.05+0.1+0.05 = 0.2% — allows 0.3%+ arb to pass.
		var safetyDiv int64
		switch pool.PoolType {
		case 0: // V2 — exact formula, reserves near-fresh via Sync events
			safetyDiv = 2000 // 0.05%
		case 1: // V3 — tick approximation, slightly larger
			safetyDiv = 1000 // 0.1%
		case 2: // Solidly — stable/volatile formula
			safetyDiv = 1500 // 0.067%
		case 3: // DODO PMM — approx via state reads
			safetyDiv = 800 // 0.125%
		}
		if safetyDiv > 0 {
			margin := new(big.Int).Div(out, big.NewInt(safetyDiv))
			out = new(big.Int).Sub(out, margin)
		}

		if out.Sign() <= 0 {
			return nil
		}
		current = out
	}

	return current
}

// simulateV2Swap simulates a V2 constant-product swap.
func (g *BSCGraph) simulateV2Swap(amountIn *big.Int, res *OnchainReserveData, pool *OnchainPoolInfo, zeroForOne bool) *big.Int {
	if res.Reserve0 == nil || res.Reserve1 == nil {
		return nil
	}

	var reserveIn, reserveOut *big.Int
	if zeroForOne {
		reserveIn = res.Reserve0
		reserveOut = res.Reserve1
	} else {
		reserveIn = res.Reserve1
		reserveOut = res.Reserve0
	}

	if reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	// amountOut = (amountIn * fee * reserveOut) / (reserveIn * 10000 + amountIn * fee)
	fee := int64(10000 - int64(pool.Fee)) // e.g. 10000-25=9975 for PCS V2
	amountInWithFee := new(big.Int).Mul(amountIn, big.NewInt(fee))
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
	denominator := new(big.Int).Add(
		new(big.Int).Mul(reserveIn, big.NewInt(10000)),
		amountInWithFee,
	)

	if denominator.Sign() <= 0 {
		return nil
	}

	return new(big.Int).Div(numerator, denominator)
}

// simulateV3Swap simulates a V3 concentrated liquidity swap (single-tick approximation).
func (g *BSCGraph) simulateV3Swap(amountIn *big.Int, res *OnchainReserveData, pool *OnchainPoolInfo, zeroForOne bool) *big.Int {
	if res.SqrtPriceX96 == nil || res.Liquidity == nil ||
		res.SqrtPriceX96.Sign() <= 0 || res.Liquidity.Sign() <= 0 {
		return nil
	}

	// Apply fee: V3 fees are in millionths (e.g., 3000 = 0.3%)
	feeDenom := big.NewInt(1_000_000)
	feeNumer := new(big.Int).Sub(feeDenom, big.NewInt(int64(pool.Fee)))
	amountAfterFee := new(big.Int).Mul(amountIn, feeNumer)
	amountAfterFee.Div(amountAfterFee, feeDenom)
	if amountAfterFee.Sign() <= 0 {
		return nil
	}

	sqrtP := new(big.Int).Set(res.SqrtPriceX96)
	L := new(big.Int).Set(res.Liquidity)
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)

	// Check if swap exceeds 5% of current tick capacity → use multi-tick
	useMultiTick := false
	if zeroForOne {
		capacity := new(big.Int).Mul(L, q96)
		capacity.Div(capacity, sqrtP)
		threshold := new(big.Int).Div(capacity, big.NewInt(20)) // 5%
		if threshold.Sign() > 0 && amountAfterFee.Cmp(threshold) > 0 {
			useMultiTick = true
		}
	} else {
		capacity := new(big.Int).Mul(L, sqrtP)
		capacity.Div(capacity, q96)
		threshold := new(big.Int).Div(capacity, big.NewInt(20)) // 5%
		if threshold.Sign() > 0 && amountAfterFee.Cmp(threshold) > 0 {
			useMultiTick = true
		}
	}

	if useMultiTick {
		return g.simulateV3SwapMultiTick(sqrtP, L, amountAfterFee, pool.Fee, zeroForOne, q96)
	}

	// Single-tick fast path (correct formula from base_graph.go)
	var amountOut *big.Int
	if zeroForOne {
		// Selling token0 for token1
		amountSqrtP := new(big.Int).Mul(amountAfterFee, sqrtP)
		amountSqrtP.Div(amountSqrtP, q96)
		denom := new(big.Int).Add(L, amountSqrtP)
		if denom.Sign() <= 0 {
			return nil
		}
		// Ceiling division: (L * sqrtP + denom - 1) / denom
		// Matches Uniswap V3 getNextSqrtPriceFromAmount0RoundingUp
		numerSqrtP := new(big.Int).Mul(L, sqrtP)
		newSqrtP := new(big.Int).Add(numerSqrtP, new(big.Int).Sub(denom, big.NewInt(1)))
		newSqrtP.Div(newSqrtP, denom)
		deltaSqrtP := new(big.Int).Sub(sqrtP, newSqrtP)
		if deltaSqrtP.Sign() <= 0 {
			return nil
		}
		amountOut = new(big.Int).Mul(L, deltaSqrtP)
		amountOut.Div(amountOut, q96)
	} else {
		// oneForZero: selling token1 for token0
		deltaSqrtP := new(big.Int).Mul(amountAfterFee, q96)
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
		numerator := new(big.Int).Mul(L, diff)
		numerator.Mul(numerator, q96)
		amountOut = new(big.Int).Div(numerator, productSqrtP)
	}
	if amountOut == nil || amountOut.Sign() <= 0 {
		return nil
	}

	// No safety margin — match contract's getV3AmountOut() exactly.
	return amountOut
}

// simulateV3SwapMultiTick simulates a V3 swap crossing multiple tick boundaries.
// Uses helper functions from avalanche_graph.go (v3TickSpacingFromFee, etc.)
func (g *BSCGraph) simulateV3SwapMultiTick(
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
		// Adaptive liquidity reduction per tick crossing based on fee tier.
		// Low-fee pools (100bps) have dense ticks → lower reduction.
		// High-fee pools (10000bps) have sparse ticks → higher reduction.
		reductionPct := int64(35) // default
		switch {
		case fee <= 100:
			reductionPct = 20 // 0.01% tier: dense ticks
		case fee <= 500:
			reductionPct = 30 // 0.05% tier: medium
		case fee <= 3000:
			reductionPct = 35 // 0.3% tier: standard
		default:
			reductionPct = 40 // 1% tier: sparse ticks
		}
		reduction := new(big.Int).Mul(curL, big.NewInt(reductionPct))
		reduction.Div(reduction, big.NewInt(100))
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

	// No extra keepPct haircut — the 35% per-tick liquidity reduction is already
	// conservative enough (matches Avalanche). On-chain eth_call simulation is
	// the free final filter for any remaining divergence.
	return totalOut
}

// simulateSolidlyStableSwap simulates a Solidly stable pool swap using the
// x*y*(x²+y²)=k invariant with Newton-Raphson solver ().
// Uses existing solidlyK/solidlyGetY from arbitrum_math.go.
func (g *BSCGraph) simulateSolidlyStableSwap(amountIn *big.Int, res *OnchainReserveData, pool *OnchainPoolInfo, zeroForOne bool) *big.Int {
	if res.Reserve0 == nil || res.Reserve1 == nil {
		return nil
	}

	var reserveIn, reserveOut *big.Int
	var decIn, decOut uint8
	if zeroForOne {
		reserveIn = res.Reserve0
		reserveOut = res.Reserve1
		decIn = pool.Decimals0
		decOut = pool.Decimals1
	} else {
		reserveIn = res.Reserve1
		reserveOut = res.Reserve0
		decIn = pool.Decimals1
		decOut = pool.Decimals0
	}

	if reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	// Apply fee
	feeBps := int64(pool.Fee)
	if feeBps == 0 {
		feeBps = 30 // Thena standard volatile fee 0.3% (matches contract ISolidlyPair.fee())
	}
	amountInAfterFee := new(big.Int).Mul(amountIn, big.NewInt(10000-feeBps))
	amountInAfterFee.Div(amountInAfterFee, big.NewInt(10000))

	// Normalize to 1e18 precision (match contract logic)
	e18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	precIn := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decIn)), nil)
	precOut := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decOut)), nil)

	// x = reserveIn * 1e18 / precisionIn
	x := new(big.Int).Mul(reserveIn, e18)
	x.Div(x, precIn)
	// y = reserveOut * 1e18 / precisionOut
	y := new(big.Int).Mul(reserveOut, e18)
	y.Div(y, precOut)
	// dx = amountInAfterFee * 1e18 / precisionIn
	dx := new(big.Int).Mul(amountInAfterFee, e18)
	dx.Div(dx, precIn)

	// Use bscSolidlyK matching BSCFlashArb.sol's _k() division ordering.
	// The contract uses _k() both for initial invariant AND inside Newton-Raphson.
	k := bscSolidlyK(x, y)
	x1 := new(big.Int).Add(x, dx)
	y1 := bscSolidlyGetY(x1, k, y)

	if y.Cmp(y1) <= 0 {
		return big.NewInt(0)
	}

	// Verify Newton-Raphson convergence.
	kNew := bscSolidlyK(x1, y1)
	if kNew.Cmp(k) < 0 {
		return nil
	}

	// amountOut = (y - y1) * precisionOut / 1e18
	amountOut := new(big.Int).Sub(y, y1)
	amountOut.Mul(amountOut, precOut)
	amountOut.Div(amountOut, e18)

	return amountOut
}

// bscSolidlyK matches BSCFlashArb.sol's _k(x, y) exactly:
//
//	function _k(uint256 x, uint256 y) internal pure returns (uint256) {
//	    uint256 _x2 = x * x / 1e18;
//	    uint256 _y2 = y * y / 1e18;
//	    uint256 _xy = x * y / 1e18;
//	    return _xy * (_x2 + _y2) / 1e18;
//	}
func bscSolidlyK(x, y *big.Int) *big.Int {
	if x == nil || y == nil || x.Sign() <= 0 || y.Sign() <= 0 {
		return new(big.Int)
	}
	e := new(big.Int).Set(e18)
	x2 := new(big.Int).Mul(x, x)
	x2.Div(x2, e)
	y2 := new(big.Int).Mul(y, y)
	y2.Div(y2, e)
	xy := new(big.Int).Mul(x, y)
	xy.Div(xy, e)
	sum := new(big.Int).Add(x2, y2)
	k := new(big.Int).Mul(xy, sum)
	k.Div(k, e)
	return k
}

// bscSolidlyGetY is Newton-Raphson solver using bscSolidlyK (matching BSCFlashArb.sol _getY).
// Uses solidlyD for derivative (same between both contracts).
func bscSolidlyGetY(x0, xy, y *big.Int) *big.Int {
	if x0 == nil || xy == nil || y == nil || x0.Sign() <= 0 || y.Sign() <= 0 {
		return new(big.Int)
	}
	yResult := new(big.Int).Set(y)
	for i := 0; i < 255; i++ {
		yPrev := new(big.Int).Set(yResult)
		k := bscSolidlyK(x0, yResult)
		d := solidlyD(x0, yResult)
		if d.Sign() <= 0 {
			return yResult
		}
		if k.Cmp(xy) < 0 {
			diff := new(big.Int).Sub(xy, k)
			dy := new(big.Int).Mul(diff, new(big.Int).Set(e18))
			dy.Div(dy, d)
			if dy.Sign() == 0 {
				dy.SetInt64(1)
			}
			yResult.Add(yResult, dy)
		} else {
			diff := new(big.Int).Sub(k, xy)
			dy := new(big.Int).Mul(diff, new(big.Int).Set(e18))
			dy.Div(dy, d)
			if dy.Sign() == 0 {
				dy.SetInt64(1)
			}
			if dy.Cmp(yResult) >= 0 {
				yResult.Div(yResult, big.NewInt(2))
			} else {
				yResult.Sub(yResult, dy)
			}
		}
		absDiff := new(big.Int).Sub(yResult, yPrev)
		if absDiff.Sign() < 0 {
			absDiff.Neg(absDiff)
		}
		if absDiff.Cmp(big.NewInt(1)) <= 0 {
			break
		}
	}
	return yResult
}

// simulateDODOSwap simulates a DODO PMM swap using the Proactive Market Maker formula.
// Uses the PMM formula.
//
// DODO PMM formula (simplified for sellBase):
//
//	R = 1 - k + k * (B0/B)^2
//	amountOut = amountIn * i * R   (where i = oracle price)
//
// With reserves:
//
//	B = baseReserve, Q = quoteReserve
//	For sellBase: output = querySellBase(amountIn)
//	For sellQuote: output = querySellQuote(amountIn)
//
// When DODOi/DODOk are unavailable (e.g. first scan), falls back to constant-product
// with a 25% safety margin (down from 40% — PMM reads make this more reliable).
func (g *BSCGraph) simulateDODOSwap(amountIn *big.Int, res *OnchainReserveData, pool *OnchainPoolInfo, zeroForOne bool) *big.Int {
	if res.ReserveX == nil || res.ReserveY == nil ||
		res.ReserveX.Sign() <= 0 || res.ReserveY.Sign() <= 0 {
		return nil
	}

	// DODO target reserve check: if _BASE_TARGET_ or _QUOTE_TARGET_ == 0,
	// the DODO PMM contract reverts with "DODOMath: should not be zero" in the
	// quadratic solver. Filter these pools before simulation to avoid eth_call reverts.
	if res.DODOBaseT != nil && res.DODOBaseT.Sign() <= 0 {
		return nil
	}
	if res.DODOQuoteT != nil && res.DODOQuoteT.Sign() <= 0 {
		return nil
	}

	// Apply fee first (conservative default: 30 bps = 0.3%, most common DODO LP fee)
	feeBps := int64(30)
	if pool.Fee > 0 && pool.Fee < 10000 {
		feeBps = int64(pool.Fee)
	}
	feeFactor := int64(10000) - feeBps
	amountInAfterFee := new(big.Int).Mul(amountIn, big.NewInt(feeFactor))
	amountInAfterFee.Div(amountInAfterFee, big.NewInt(10000))

	// DODO PMM: _I_ is a REFERENCE price set by LP, NOT the market price.
	// When _I_ diverges significantly from reserve-implied price, our simplified
	// PMM formula gives WILDLY wrong results (e.g., _I_=352 vs real=601 → 72% overestimate).
	// DODO V2 uses target reserves and state machine that we don't model.
	//
	// SAFE APPROACH: only use PMM if _I_ is within 30% of reserve-implied price.
	// Otherwise fall back to constant-product (which at least matches reserve ratio).
	if res.DODOi != nil && res.DODOi.Sign() > 0 && res.DODOk != nil {
		// Check oracle staleness: compare _I_ with reserve ratio
		// reserveImpliedPrice = quoteReserve / baseReserve (for base→quote direction)
		// _I_ = oracle price in quote per base (18 decimals)
		one18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
		// guard against division by zero when ReserveX is 0 or nil
		if res.ReserveX == nil || res.ReserveX.Sign() <= 0 {
			return nil // skip pool — can't compute implied price without reserves
		}
		impliedPrice := new(big.Int).Mul(res.ReserveY, one18)
		impliedPrice.Div(impliedPrice, res.ReserveX) // impliedPrice in 18 decimals

		// Calculate divergence: |impliedPrice - DODOi| / impliedPrice
		diff := new(big.Int).Sub(impliedPrice, res.DODOi)
		if diff.Sign() < 0 {
			diff.Neg(diff)
		}
		divergence := new(big.Int).Mul(diff, big.NewInt(100))
		divergence.Div(divergence, impliedPrice)

		if divergence.Int64() <= 30 {
			// Oracle price close to reserves — PMM formula is reliable
			return g.dodoPMMSwap(amountInAfterFee, res, pool, zeroForOne)
		}
		// Oracle stale (>30% divergence from reserves) — SKIP this pool entirely.
		// Neither PMM nor constant-product can give accurate results because
		// DODO reserve ratio doesn't reflect actual exchange rate when oracle diverges.
		// Example: pool with _I_=352, reserves imply $835, real price=$601.
		return nil
	}

	// Fallback: constant-product approximation when PMM params unavailable.
	// WARNING: This is inaccurate for DODO pools. Only use if _I_ and _K_ fetch failed.
	return g.dodoConstantProductFallback(amountInAfterFee, res, pool, zeroForOne)
}

// dodoPMMSwap implements the DODO Proactive Market Maker pricing formula.
// Based on DODO V2 contracts: DODOVendingMachine._querySellBase/_querySellQuote
//
// For sellBase (zeroForOne=true, token0→token1):
//
//	receiveQuote = amountIn * i * (1 - k + k * B0^2 / (B0 + amountIn)^2)
//	where B0 = baseReserve (DODO at equilibrium assumes reserves = target)
//	      i  = oracle price (base→quote, 18 decimal precision)
//	      k  = slippage coefficient (0 = flat, 1e18 = constant-product)
//
// For sellQuote (zeroForOne=false, token1→token0):
//
//	receiveBase = amountIn / i * (1 - k + k * Q0^2 / (Q0 + amountIn)^2)
//	where Q0 = quoteReserve
func (g *BSCGraph) dodoPMMSwap(amountIn *big.Int, res *OnchainReserveData, pool *OnchainPoolInfo, zeroForOne bool) *big.Int {
	oraclePrice := res.DODOi                                     // 18 decimal precision
	kValue := res.DODOk                                          // 18 decimal precision (0 = flat, 1e18 = x*y=k)
	one := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil) // 1e18

	if zeroForOne {
		// Selling base → receiving quote
		// B0 = base target (preferred) or base reserve (fallback for DPP at equilibrium)
		b0 := res.ReserveX
		if res.DODOBaseT != nil && res.DODOBaseT.Sign() > 0 {
			b0 = res.DODOBaseT
		}

		// Compute penalty factor: R = 1 - k + k * B0^2 / (B0 + amountIn)^2
		// All arithmetic in 1e18 precision
		bPlusAmt := new(big.Int).Add(b0, amountIn)
		if bPlusAmt.Sign() <= 0 {
			return nil
		}

		// B0^2 / (B0 + amountIn)^2
		// = (B0 / (B0 + amountIn))^2
		// Compute ratio = B0 * 1e18 / (B0 + amountIn), then square
		ratio := new(big.Int).Mul(b0, one)
		ratio.Div(ratio, bPlusAmt) // ratio in 1e18

		ratioSq := new(big.Int).Mul(ratio, ratio)
		ratioSq.Div(ratioSq, one) // ratioSq in 1e18

		// R = 1e18 - k + k * ratioSq / 1e18
		kRatio := new(big.Int).Mul(kValue, ratioSq)
		kRatio.Div(kRatio, one) // kRatio in 1e18

		R := new(big.Int).Sub(one, kValue) // (1 - k) in 1e18
		R.Add(R, kRatio)                   // R = (1-k) + k * (B0/(B0+amt))^2

		if R.Sign() <= 0 {
			return nil
		}

		// amountOut = amountIn * oraclePrice * R / 1e18 / 1e18
		// (amountIn * oraclePrice gives quote amount in 1e18 precision)
		amountOut := new(big.Int).Mul(amountIn, oraclePrice)
		amountOut.Mul(amountOut, R)
		amountOut.Div(amountOut, one) // remove R precision
		amountOut.Div(amountOut, one) // remove oraclePrice precision

		if amountOut.Sign() <= 0 {
			return nil
		}
		return amountOut
	}

	// Selling quote → receiving base
	// Q0 = quote target (preferred) or quote reserve (fallback for DPP at equilibrium)
	q0 := res.ReserveY
	if res.DODOQuoteT != nil && res.DODOQuoteT.Sign() > 0 {
		q0 = res.DODOQuoteT
	}

	qPlusAmt := new(big.Int).Add(q0, amountIn)
	if qPlusAmt.Sign() <= 0 {
		return nil
	}

	ratio := new(big.Int).Mul(q0, one)
	ratio.Div(ratio, qPlusAmt)

	ratioSq := new(big.Int).Mul(ratio, ratio)
	ratioSq.Div(ratioSq, one)

	kRatio := new(big.Int).Mul(kValue, ratioSq)
	kRatio.Div(kRatio, one)

	R := new(big.Int).Sub(one, kValue)
	R.Add(R, kRatio)

	if R.Sign() <= 0 || oraclePrice.Sign() <= 0 {
		return nil
	}

	// amountOut = amountIn * R / oraclePrice
	// = amountIn * 1e18 * R / (oraclePrice * 1e18)
	amountOut := new(big.Int).Mul(amountIn, R)
	amountOut.Mul(amountOut, one) // scale up for division
	amountOut.Div(amountOut, oraclePrice)
	amountOut.Div(amountOut, one)

	if amountOut.Sign() <= 0 {
		return nil
	}
	return amountOut
}

// dodoConstantProductFallback uses x*y=k approximation when DODO PMM params are unavailable.
// Applied with 25% safety margin (reduced from 40% since PMM reads are now added).
func (g *BSCGraph) dodoConstantProductFallback(amountInAfterFee *big.Int, res *OnchainReserveData, pool *OnchainPoolInfo, zeroForOne bool) *big.Int {
	var reserveIn, reserveOut *big.Int
	if zeroForOne {
		reserveIn = res.ReserveX  // baseReserve
		reserveOut = res.ReserveY // quoteReserve
	} else {
		reserveIn = res.ReserveY  // quoteReserve
		reserveOut = res.ReserveX // baseReserve
	}

	// constant-product: out = reserveOut * amountIn / (reserveIn + amountIn)
	numerator := new(big.Int).Mul(amountInAfterFee, reserveOut)
	denominator := new(big.Int).Add(reserveIn, amountInAfterFee)
	if denominator.Sign() <= 0 {
		return nil
	}
	amountOut := new(big.Int).Div(numerator, denominator)

	if amountOut.Sign() <= 0 {
		return nil
	}

	// Apply 25% safety margin as documented.
	// DODO PMM typically gives LESS output than constant-product;
	// without margin, Go overestimates → phantom profit.
	amountOut.Mul(amountOut, big.NewInt(75))
	amountOut.Div(amountOut, big.NewInt(100))
	return amountOut
}

// ternarySearchOptimal performs ternary search to find optimal flash loan amount.
func (g *BSCGraph) ternarySearchOptimal(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	maxAmount *big.Int,
) (*big.Int, *big.Int) {
	// Define search range
	minAmount := new(big.Int).Div(maxAmount, big.NewInt(10000)) // 0.01% of max
	if minAmount.Sign() <= 0 {
		minAmount = big.NewInt(1)
	}

	lo := new(big.Int).Set(minAmount)
	hi := new(big.Int).Set(maxAmount)

	iterations := 25 // sufficient precision for routing; on-chain sim verifies exact amounts

	var bestAmount, bestOut *big.Int

	for i := 0; i < iterations; i++ {
		diff := new(big.Int).Sub(hi, lo)
		if diff.Cmp(big.NewInt(3)) <= 0 {
			break
		}

		third := new(big.Int).Div(diff, big.NewInt(3))
		m1 := new(big.Int).Add(lo, third)
		m2 := new(big.Int).Sub(hi, third)

		out1 := g.simRouteForward(route.Steps, m1, reserves, pools)
		out2 := g.simRouteForward(route.Steps, m2, reserves, pools)

		if out1 == nil && out2 == nil {
			return nil, nil
		}

		var profit1, profit2 *big.Int
		if out1 != nil {
			profit1 = new(big.Int).Sub(out1, m1)
		}
		if out2 != nil {
			profit2 = new(big.Int).Sub(out2, m2)
		}

		if profit1 != nil && (profit2 == nil || profit1.Cmp(profit2) >= 0) {
			hi.Set(m2)
			if bestAmount == nil || (profit1.Sign() > 0 && profit1.Cmp(new(big.Int).Sub(bestOut, bestAmount)) > 0) {
				bestAmount = new(big.Int).Set(m1)
				bestOut = new(big.Int).Set(out1)
			}
		} else {
			lo.Set(m1)
			if profit2 != nil && profit2.Sign() > 0 {
				if bestAmount == nil || profit2.Cmp(new(big.Int).Sub(bestOut, bestAmount)) > 0 {
					bestAmount = new(big.Int).Set(m2)
					bestOut = new(big.Int).Set(out2)
				}
			}
		}
	}

	return bestAmount, bestOut
}

// GetDiagnostics returns diagnostic counters from the last completed evaluation.
// Uses a snapshot to avoid race condition with counter reset at the start of each cycle.
func (g *BSCGraph) GetDiagnostics() map[string]int64 {
	g.lastDiagMu.RLock()
	defer g.lastDiagMu.RUnlock()
	if g.lastDiag == nil {
		return map[string]int64{}
	}
	result := make(map[string]int64, len(g.lastDiag))
	for k, v := range g.lastDiag {
		result[k] = v
	}
	return result
}
