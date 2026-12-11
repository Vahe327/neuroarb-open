package executor

import (
	"bytes"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
)

//  SONIC GRAPH -- Token graph and route finding for on-chain arbitrage
//  on Sonic (chain ID 146, ~0.5s blocks, EIP-1559).
//
//  Builds a graph from registered pools (OnchainPoolInfo) where nodes are
//  token addresses and edges are pools connecting them. Precomputes all
//  2-hop, 3-hop, and 4-hop arbitrage cycles through base tokens (wS, USDC,
//  WETH, stS). Evaluates precomputed routes against live reserves to find
//  profitable opportunities.
//
//  KEY DIFFERENCES FROM AVALANCHE GRAPH:
//  - Only 3 pool types: V2 (0), V3 (1), Solidly (2) — no LB, Algebra, Balancer, Fluid
//  - 5 DEXes (SpookySwap V2/V3, SushiSwap, Shadow, Equalizer) vs 15+ on Avalanche
//  - Uses wS (Sonic) price for gas cost calculations (NOT AVAX/BNB!)
//  - Block time: 0.5s → scan deadline 400ms (vs 1800ms on Avalanche)
//  - Gas multiplier = 1.0x (Sonic is L1)
//  - Simpler token set (~8 base tokens vs 47 on Avalanche)
//  - Flash loan: BEETS Vault (0%), SpookySwap V3 (0%), Aave V3 (5 bps)
//
//  This file defines SonicGraph, SonicOpportunity types, well-known Sonic
//  token addresses, and all graph algorithm methods. sonic_onchain.go uses
//  these types for the executor block loop.

// Well-known Sonic chain token addresses — verified on-chain (chain ID 146).
// Addresses sourced from Sonic Labs official docs, SonicScan, and DEX routers.
var (
	// Core native
	sonicWS  = common.HexToAddress("0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38") // wS (Wrapped Sonic)
	sonicStS = common.HexToAddress("0xE5DA20F15420aD15DE0fa650600aFc998bbE3955") // stS (Beets Staked Sonic LST)
	sonicWOS = common.HexToAddress("0x9F0dF7799F6FdAd409300080cfF680f5A23Df4b1") // wOS (Wrapped Origin Sonic LST)

	// Stablecoins
	sonicUSDC    = common.HexToAddress("0x29219dd400f2Bf60E5a23d13Be72B486D4038894") // USDC (Circle native)
	sonicUSDT    = common.HexToAddress("0x6047828dc181963ba44974801FF68e538dA5eaF9") // USDT (Sonic Labs official)
	sonicScUSD   = common.HexToAddress("0xd3DCe716f3eF535C5Ff8d041c1A41C3bd89b97aE") // scUSD (Rings Protocol)
	sonicAxlUSDC = common.HexToAddress("0xd8Abc2B16bCA24A498EF6E3bB54C60a40e0aa1fA") // axlUSDC (Axelar bridged)
	sonicFrxUSD  = common.HexToAddress("0x80Eede496655FB9047DD39d9f418d5483ED600df") // frxUSD (Frax)
	sonicEURC    = common.HexToAddress("0xe715cba7b5ccb33790cebff1436809d36cb17e57") // EURC.e (Circle EUR)

	// Blue-chip
	sonicWETH  = common.HexToAddress("0x50c42dEAcD8Fc9773493ED674b675bE577f2634b") // WETH (Sonic Labs official)
	sonicWBTC  = common.HexToAddress("0x0555E30da8f98308EdB960aa94C0Db47230d2B9c") // WBTC
	sonicScETH = common.HexToAddress("0x3bcE5CB273F0F148010BbEa2470e7b5df84C7812") // scETH (Rings ETH)

	// BTC derivatives
	sonicSolvBTC = common.HexToAddress("0x12e66C8F215DddC4d64355256E3C7c40e79B1fC3") // SolvBTC
	sonicLBTC    = common.HexToAddress("0x541FD749B7b4dF6e9B891b1eA9F40C0dB24a5b49") // LBTC (Lombard)

	// DeFi protocol tokens (deep liquidity)
	sonicSTG    = common.HexToAddress("0x2F6F07CDcf3588944Bf4C42aC74ff24bF56e7590") // STG (Stargate)
	sonicBEETS  = common.HexToAddress("0x2D0E0814E62D80056181F5cd932274405966e4f0") // BEETS (Beethoven X)
	sonicSHADOW = common.HexToAddress("0x3333b97138D4b086720b5aE8A7844b1345a33333") // SHADOW (Shadow DEX)
	sonicEQUAL  = common.HexToAddress("0xddF26B42C1d903De8962d3F79a74a501420d5f19") // EQUAL (Equalizer)
	sonicSWPx   = common.HexToAddress("0xA04BC7140c26fc9Bb1f36b1a604C7a5a88fb0e70") // SWPx (SwapX)
	sonicSILO   = common.HexToAddress("0xc3eC80343bFFC57E01BdBe2db926b56982814A29") // SILO (Silo Finance)
	sonicBOO    = common.HexToAddress("0x5cc61a78f164885776AA610fb0FE1257df78E59B") // BOO (SpookySwap)
)

// Package-level big.Int constants — avoid repeated allocation in hot paths.
// Shared with avalanche_graph.go: bigQ96, big10000 already defined.
// safetyDivisorV2, safetyDivisorV3, safetyDivisorSolidly already defined.

// sonicIsStablecoin returns true if the address is a known stablecoin on Sonic.
func sonicIsStablecoin(addr common.Address) bool {
	switch addr {
	case sonicUSDC, sonicUSDT, sonicScUSD, sonicAxlUSDC, sonicFrxUSD, sonicEURC:
		return true
	}
	return false
}

// sonicPriceSane returns true if the derived price is within expected bounds for known token categories.
// Prevents BFS from assigning $84K to stS or $700K to SHADOW.
func sonicPriceSane(token common.Address, price decimal.Decimal) bool {
	switch token {
	// LSTs (stS, wOS) — should track wS price (roughly $0.01-$100)
	case sonicStS, sonicWOS:
		return price.GreaterThan(decimal.RequireFromString("0.01")) && price.LessThan(decimal.NewFromInt(100))
	// ETH-like (WETH, scETH) — $100-$100,000
	case sonicWETH, sonicScETH:
		return price.GreaterThan(decimal.NewFromInt(100)) && price.LessThan(decimal.NewFromInt(100_000))
	// BTC-like (WBTC, SolvBTC, LBTC) — $10,000-$500,000
	case sonicWBTC, sonicSolvBTC, sonicLBTC:
		return price.GreaterThan(decimal.NewFromInt(10_000)) && price.LessThan(decimal.NewFromInt(500_000))
	// EURC — should be ~$1.00-1.50
	case sonicEURC:
		return price.GreaterThan(decimal.RequireFromString("0.50")) && price.LessThan(decimal.NewFromInt(3))
	}
	// Unknown tokens: allow $0.0000001 to $100K (already capped above)
	return price.GreaterThan(decimal.RequireFromString("0.0000001"))
}

// sonicCachedRouteResult stores the last evaluation result for a precomputed route.
type sonicCachedRouteResult struct {
	Profitable bool
	Opp        *SonicOpportunity
}

// sonicIndexedRoute carries a route pointer plus its index for cache write-back.
type sonicIndexedRoute struct {
	Idx   int
	Route *PrecomputedRoute
}

// SonicGraph represents a token graph built from registered pools on Sonic.
// Nodes are token addresses, edges are pools connecting them.
type SonicGraph struct {
	// adjacency: token → list of edges to other tokens via pools
	adjacency map[common.Address][]GraphEdge
	mu        sync.RWMutex

	// Base tokens for flash loans — dynamically expanded from flash loan providers
	baseTokens   []common.Address
	baseTokenSet map[common.Address]struct{} // fast isBaseToken lookup

	// Flash loan liquidity per token: max available amount and source
	flashLoanInfo   map[common.Address]FlashLoanInfo
	flashLoanInfoMu sync.RWMutex

	// Token info cache
	tokenDecimals map[common.Address]uint8
	tokenSymbols  map[common.Address]string

	// Pre-computed routes (rebuilt when pools change)
	// Stored in order: [2-hop ... | 3-hop ... | 4-hop ...]
	routes      []PrecomputedRoute
	routesMu    sync.RWMutex
	twoHopEnd   int // routes[0:twoHopEnd] are 2-hop
	threeHopEnd int // routes[twoHopEnd:threeHopEnd] are 3-hop
	// routes[threeHopEnd:] are 4-hop

	// Max hops for route precomputation (2, 3, or 4). Default 3.
	maxHops int

	// Reverse index: poolIndex → route indices in routes[]
	poolToRoutes   map[uint64][]int
	poolToRoutesMu sync.RWMutex

	// Set of pool indices used by precomputed routes (for reserve scanning)
	routePoolSet   map[uint64]struct{}
	routePoolSetMu sync.RWMutex

	// Low-TVL pools to skip during route precomputation
	skipPools   map[uint64]struct{}
	skipPoolsMu sync.RWMutex

	// State manager for dynamic price lookups (optional)
	stateManager *state.StateManager

	// Temporary references for price oracle liquidity validation.
	// Set at the start of FindAllProfitableOpportunities, cleared at the end.
	// Protected by evalMu because parallel goroutines read/write these.
	evalMu       sync.RWMutex
	evalReserves map[uint64]*OnchainReserveData
	evalPools    map[uint64]*OnchainPoolInfo
	evalUsers    int32 // number of active goroutines using evalReserves/evalPools

	// Per-cycle token price cache: computed once per scan cycle from on-chain reserves.
	// Avoids repeated O(N) pool scans for the same token price lookups.
	priceCacheMu sync.RWMutex
	priceCache   map[common.Address]decimal.Decimal

	// Route result cache
	routeCache            []sonicCachedRouteResult
	routeCacheMu          sync.RWMutex
	cachedProfitableCount atomic.Int64 // number of Profitable=true entries in routeCache

	// big.Int pool to reduce GC pressure in hot simulation path
	bigIntPool sync.Pool

	// Diagnostic counters (reset per scan cycle)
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
	diagDustLiq      atomic.Int64
	diagPassed       atomic.Int64
	diagMinProfit    atomic.Int64
	diagTernaryZero  atomic.Int64
	diagMetadataBad  atomic.Int64
	diagDupPool      atomic.Int64
	diagBadPoolCache atomic.Int64

	lastDiagMu sync.RWMutex
	lastDiag   map[string]int64

	// Near-miss tracking: best route that was rejected by gas cost
	nearMissMu         sync.Mutex
	nearMissRoute      string
	nearMissProfitUSD  decimal.Decimal
	nearMissGasCostUSD decimal.Decimal
	nearMissNetUSD     decimal.Decimal

	// Bad-metadata cache: V3 pools with extreme price deviation (periodically cleared)
	metadataBadPools      sync.Map // pool_index(uint64) → struct{}
	v3StaleCount          sync.Map // pool_index(uint64) → *atomic.Int32 (unused, kept for compat)
	metadataBadClearCount atomic.Int64
	flashZeroLogged       sync.Map // base_token(Address) → struct{} — one-time debug log

	// FeeM gas discount (0.0-1.0): fraction of gas refunded by Sonic FeeM program.
	// gasCost *= (1.0 - feeMGasDiscount). Default 0 (no discount).
	feeMGasDiscount decimal.Decimal
}

// SonicOpportunity represents a profitable arbitrage opportunity on Sonic.
type SonicOpportunity struct {
	FlashToken     common.Address
	FlashAmount    *big.Int
	Steps          []SwapStepParam
	ExpectedProfit *big.Int // in flash token units
	ProfitUSD      decimal.Decimal
	Route          string // human readable: "wS->USDC->wS"
	GasEstimate    uint64
}

// NewSonicGraph creates a new graph initialized with Sonic base tokens.
func NewSonicGraph(maxHops int) *SonicGraph {
	if maxHops < 2 {
		maxHops = 3
	}
	return &SonicGraph{
		adjacency:     make(map[common.Address][]GraphEdge),
		baseTokens:    sonicGraphBaseTokens(),
		baseTokenSet:  sonicGraphBaseTokenSet(),
		flashLoanInfo: make(map[common.Address]FlashLoanInfo),
		tokenDecimals: sonicGraphTokenDecimals(),
		tokenSymbols:  sonicGraphTokenSymbols(),
		routes:        make([]PrecomputedRoute, 0),
		maxHops:       maxHops,
		bigIntPool:    sync.Pool{New: func() interface{} { return new(big.Int) }},
	}
}

// NewSonicGraphFull creates a SonicGraph with stateManager support for price lookups.
func NewSonicGraphFull(sm *state.StateManager, maxHops int) *SonicGraph {
	if maxHops < 2 {
		maxHops = 3
	}
	g := &SonicGraph{
		adjacency:     make(map[common.Address][]GraphEdge),
		baseTokens:    sonicGraphBaseTokens(),
		baseTokenSet:  sonicGraphBaseTokenSet(),
		flashLoanInfo: make(map[common.Address]FlashLoanInfo),
		tokenDecimals: sonicGraphTokenDecimals(),
		tokenSymbols:  sonicGraphTokenSymbols(),
		routes:        make([]PrecomputedRoute, 0),
		maxHops:       maxHops,
		stateManager:  sm,
		bigIntPool: sync.Pool{
			New: func() interface{} { return new(big.Int) },
		},
	}
	return g
}

// sonicGraphBaseTokens returns base tokens for route precomputation on Sonic.
// Includes all tokens with deep liquidity across Sonic DEXs.
func sonicGraphBaseTokens() []common.Address {
	return []common.Address{
		// Core native + LSTs (high activity)
		sonicWS, sonicStS, sonicWOS,
		// Stablecoins (only liquid ones)
		sonicUSDC, sonicUSDT, sonicScUSD,
		// Blue-chip
		sonicWETH, sonicWBTC, sonicScETH,
		// DeFi tokens with actual arb activity
		sonicBEETS, sonicSHADOW,
		// NOTE: removed low-activity base tokens to cut route count ~2x:
		// sonicAxlUSDC, sonicFrxUSD, sonicEURC — stablecoin duplicates, no arb opps seen
		// sonicSolvBTC, sonicLBTC — BTC derivatives, no arb opps seen
		// sonicSTG, sonicEQUAL, sonicSWPx, sonicSILO, sonicBOO — DeFi, no arb opps seen
	}
}

// sonicGraphBaseTokenSet returns a set for O(1) base token lookup.
func sonicGraphBaseTokenSet() map[common.Address]struct{} {
	tokens := sonicGraphBaseTokens()
	set := make(map[common.Address]struct{}, len(tokens))
	for _, t := range tokens {
		set[t] = struct{}{}
	}
	return set
}

// sonicGraphTokenDecimals returns known token decimals for Sonic.
func sonicGraphTokenDecimals() map[common.Address]uint8 {
	return map[common.Address]uint8{
		// Core native + LSTs
		sonicWS:  18,
		sonicStS: 18,
		sonicWOS: 18,
		// Stablecoins
		sonicUSDC:    6,
		sonicUSDT:    6,
		sonicScUSD:   18,
		sonicAxlUSDC: 6,
		sonicFrxUSD:  18,
		sonicEURC:    6,
		// Blue-chip
		sonicWETH:  18,
		sonicWBTC:  8,
		sonicScETH: 18,
		// BTC derivatives
		sonicSolvBTC: 18,
		sonicLBTC:    8,
		// DeFi tokens
		sonicSTG:    18,
		sonicBEETS:  18,
		sonicSHADOW: 18,
		sonicEQUAL:  18,
		sonicSWPx:   18,
		sonicSILO:   18,
		sonicBOO:    18,
	}
}

// sonicGraphTokenSymbols returns known token symbols for Sonic.
func sonicGraphTokenSymbols() map[common.Address]string {
	return map[common.Address]string{
		// Core native + LSTs
		sonicWS:  "wS",
		sonicStS: "stS",
		sonicWOS: "wOS",
		// Stablecoins
		sonicUSDC:    "USDC",
		sonicUSDT:    "USDT",
		sonicScUSD:   "scUSD",
		sonicAxlUSDC: "axlUSDC",
		sonicFrxUSD:  "frxUSD",
		sonicEURC:    "EURC",
		// Blue-chip
		sonicWETH:  "WETH",
		sonicWBTC:  "WBTC",
		sonicScETH: "scETH",
		// BTC derivatives
		sonicSolvBTC: "SolvBTC",
		sonicLBTC:    "LBTC",
		// DeFi tokens
		sonicSTG:    "STG",
		sonicBEETS:  "BEETS",
		sonicSHADOW: "SHADOW",
		sonicEQUAL:  "EQUAL",
		sonicSWPx:   "SWPx",
		sonicSILO:   "SILO",
		sonicBOO:    "BOO",
	}
}

// getBigInt gets a *big.Int from the pool and sets it to val.
func (g *SonicGraph) getBigInt(val int64) *big.Int {
	b := g.bigIntPool.Get().(*big.Int)
	b.SetInt64(val)
	return b
}

// putBigInt returns a *big.Int to the pool.
func (g *SonicGraph) putBigInt(b *big.Int) {
	if b != nil {
		g.bigIntPool.Put(b)
	}
}

//  GRAPH CONSTRUCTION

// BuildFromPools builds the token graph from pools and precomputes routes.
func (g *SonicGraph) BuildFromPools(pools []OnchainPoolInfo) {
	g.BuildFromPoolsEnhanced(pools)
}

// BuildFromPoolsEnhanced builds the adjacency graph from pool list.
// Filters out inactive pools, unsupported types, and bad metadata.
func (g *SonicGraph) BuildFromPoolsEnhanced(pools []OnchainPoolInfo, blacklist ...map[common.Address]struct{}) {
	var bl map[common.Address]struct{}
	if len(blacklist) > 0 {
		bl = blacklist[0]
	}

	// Clear stale metadata bans and counters on graph rebuild (TTL = 1 rebuild cycle)
	g.metadataBadPools = sync.Map{}
	g.v3StaleCount = sync.Map{}

	g.mu.Lock()
	g.adjacency = make(map[common.Address][]GraphEdge, len(pools)*2)
	skippedInactive, skippedBlacklist, skippedBadMeta, skippedUnsupported, total := 0, 0, 0, 0, 0
	v2Count, v3Count, solidlyCount, algebraCount := 0, 0, 0, 0

	for i := range pools {
		pool := &pools[i]
		total++

		if !pool.Active {
			skippedInactive++
			continue
		}

		// Sonic supports V2 (0), V3 (1), Solidly (2), Algebra (3)
		if pool.PoolType != 0 && pool.PoolType != 1 && pool.PoolType != 2 && pool.PoolType != 3 {
			skippedUnsupported++
			continue
		}

		// Blacklist check
		if bl != nil {
			if _, ok := bl[pool.Token0]; ok {
				skippedBlacklist++
				continue
			}
			if _, ok := bl[pool.Token1]; ok {
				skippedBlacklist++
				continue
			}
		}

		// V3/Algebra metadata validation (both use concentrated liquidity)
		if pool.PoolType == 1 || pool.PoolType == 3 {
			if pool.Decimals0 == 0 && pool.Decimals1 == 0 {
				skippedBadMeta++
				continue
			}
			// CL canonical order: token0 < token1 (byte-level comparison, not EIP-55 checksum)
			if bytes.Compare(pool.Token0.Bytes(), pool.Token1.Bytes()) > 0 {
				skippedBadMeta++
				continue
			}
		}

		// Count by pool type
		switch pool.PoolType {
		case 0:
			v2Count++
		case 1:
			v3Count++
		case 2:
			solidlyCount++
		case 3:
			algebraCount++
		}

		// Add bidirectional edges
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

		// Update token decimals from pool metadata
		if pool.Decimals0 > 0 {
			g.tokenDecimals[pool.Token0] = pool.Decimals0
		}
		if pool.Decimals1 > 0 {
			g.tokenDecimals[pool.Token1] = pool.Decimals1
		}
	}
	g.mu.Unlock()

	accepted := v2Count + v3Count + solidlyCount + algebraCount

	// Diagnostic: count how many pools touch at least one base token
	baseSet := sonicGraphBaseTokenSet()
	poolsTouchingBase := 0
	tokensReachable := make(map[common.Address]struct{})
	for token, edges := range g.adjacency {
		if _, isBase := baseSet[token]; isBase {
			for _, e := range edges {
				poolsTouchingBase++
				tokensReachable[e.OtherToken] = struct{}{}
			}
		}
	}
	// Pools reachable in 2 hops (base→X→Y)
	poolsReachable2Hop := 0
	for token := range tokensReachable {
		for range g.adjacency[token] {
			poolsReachable2Hop++
		}
	}

	logger.Info("[SONIC][GRAPH-PREFILTER]",
		logger.Int("total_pools", total),
		logger.Int("accepted", accepted),
		logger.Int("tokens", len(g.adjacency)),
		logger.Int("v2_pools", v2Count),
		logger.Int("v3_pools", v3Count),
		logger.Int("solidly_pools", solidlyCount),
		logger.Int("algebra_pools", algebraCount),
		logger.Int("skipped_inactive", skippedInactive),
		logger.Int("skipped_blacklist", skippedBlacklist),
		logger.Int("skipped_bad_meta", skippedBadMeta),
		logger.Int("skipped_unsupported", skippedUnsupported),
		logger.Int("pools_touching_base", poolsTouchingBase),
		logger.Int("tokens_1hop_from_base", len(tokensReachable)),
		logger.Int("pool_edges_2hop", poolsReachable2Hop),
		logger.Int("base_tokens", len(baseSet)),
	)

	// Deep diagnostic: count pools by connectivity pattern
	// A pool can be: base/base, base/non-base, non-base/non-base
	baseBase, baseNon, nonNon := 0, 0, 0
	// Count tokens that have pools on 2+ DEXes (needed for 2-hop arb)
	tokenDEXCount := make(map[common.Address]map[common.Address]struct{}) // token → set of pool addresses
	for i := range pools {
		p := &pools[i]
		if !p.Active {
			continue
		}
		_, t0base := baseSet[p.Token0]
		_, t1base := baseSet[p.Token1]
		if t0base && t1base {
			baseBase++
		} else if t0base || t1base {
			baseNon++
		} else {
			nonNon++
		}
		// Track which non-base tokens appear in multiple pools (with same base)
		for _, tok := range []common.Address{p.Token0, p.Token1} {
			if _, isBase := baseSet[tok]; isBase {
				continue
			}
			if tokenDEXCount[tok] == nil {
				tokenDEXCount[tok] = make(map[common.Address]struct{})
			}
			tokenDEXCount[tok][p.Pool] = struct{}{}
		}
	}
	// Tokens on 2+ pools = can form 2-hop routes
	multiPool := 0
	singlePool := 0
	for _, pools := range tokenDEXCount {
		if len(pools) >= 2 {
			multiPool++
		} else {
			singlePool++
		}
	}
	logger.Info("[SONIC][GRAPH-CONNECTIVITY]",
		logger.Int("base_base_pools", baseBase),
		logger.Int("base_nonbase_pools", baseNon),
		logger.Int("nonbase_nonbase_pools", nonNon),
		logger.Int("tokens_multi_pool", multiPool),
		logger.Int("tokens_single_pool", singlePool),
	)

	g.precomputeRoutesEnhanced()
}

//  ROUTE PRECOMPUTATION

// precomputeRoutesEnhanced builds all 2-hop, 3-hop, and 4-hop circular routes.
func (g *SonicGraph) precomputeRoutesEnhanced() {
	g.mu.RLock()
	adj := g.adjacency
	g.mu.RUnlock()

	g.skipPoolsMu.RLock()
	skipPools := g.skipPools
	g.skipPoolsMu.RUnlock()

	const maxRoutes = 500_000
	const maxFourHopRoutes = 200_000

	seen := make(map[string]struct{}, 100_000)
	routes := make([]PrecomputedRoute, 0, 50_000)
	twoHop, threeHop, fourHop := 0, 0, 0

	baseTokens := sonicGraphBaseTokens()

	isSkipped := func(idx uint64) bool {
		if skipPools == nil {
			return false
		}
		_, ok := skipPools[idx]
		return ok
	}

	// 2-hop: B → X → B
	for _, base := range baseTokens {
		edges := adj[base]
		if len(edges) == 0 {
			continue
		}

		// Group outgoing edges by target token
		for _, edgeBX := range edges {
			if isSkipped(edgeBX.PoolIndex) {
				continue
			}
			tokenX := edgeBX.OtherToken
			if tokenX == base {
				continue
			}

			// Find return edges from X back to base
			for _, edgeXB := range adj[tokenX] {
				if edgeXB.OtherToken != base {
					continue
				}
				if isSkipped(edgeXB.PoolIndex) {
					continue
				}
				if edgeBX.Pool == edgeXB.Pool {
					continue // same pool
				}

				key := canonicalRouteKey(edgeBX.PoolIndex, edgeXB.PoolIndex)
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}

				routes = append(routes, PrecomputedRoute{
					BaseToken: base,
					Steps: []RouteStep{
						{PoolIndex: edgeBX.PoolIndex, ZeroForOne: edgeBX.ZeroForOne},
						{PoolIndex: edgeXB.PoolIndex, ZeroForOne: edgeXB.ZeroForOne},
					},
					Tokens: []common.Address{base, tokenX, base},
				})
				twoHop++
				if len(routes) >= maxRoutes {
					goto done
				}
			}
		}
	}

	// 3-hop: B → X → Y → B
	for _, base := range baseTokens {
		for _, edgeBX := range adj[base] {
			if isSkipped(edgeBX.PoolIndex) {
				continue
			}
			tokenX := edgeBX.OtherToken
			if tokenX == base {
				continue
			}

			for _, edgeXY := range adj[tokenX] {
				if isSkipped(edgeXY.PoolIndex) {
					continue
				}
				tokenY := edgeXY.OtherToken
				if tokenY == base || tokenY == tokenX {
					continue
				}
				if edgeXY.Pool == edgeBX.Pool {
					continue
				}

				for _, edgeYB := range adj[tokenY] {
					if edgeYB.OtherToken != base {
						continue
					}
					if isSkipped(edgeYB.PoolIndex) {
						continue
					}
					if edgeYB.Pool == edgeBX.Pool || edgeYB.Pool == edgeXY.Pool {
						continue
					}

					key := canonicalRouteKey(edgeBX.PoolIndex, edgeXY.PoolIndex, edgeYB.PoolIndex)
					if _, dup := seen[key]; dup {
						continue
					}
					seen[key] = struct{}{}

					routes = append(routes, PrecomputedRoute{
						BaseToken: base,
						Steps: []RouteStep{
							{PoolIndex: edgeBX.PoolIndex, ZeroForOne: edgeBX.ZeroForOne},
							{PoolIndex: edgeXY.PoolIndex, ZeroForOne: edgeXY.ZeroForOne},
							{PoolIndex: edgeYB.PoolIndex, ZeroForOne: edgeYB.ZeroForOne},
						},
						Tokens: []common.Address{base, tokenX, tokenY, base},
					})
					threeHop++
					if len(routes) >= maxRoutes {
						goto done
					}
				}
			}
		}
	}

	// 4-hop: B → X → Y → Z → B (only if maxHops >= 4)
	if g.maxHops >= 4 {
		for _, base := range baseTokens {
			for _, edgeBX := range adj[base] {
				if isSkipped(edgeBX.PoolIndex) {
					continue
				}
				tokenX := edgeBX.OtherToken
				if tokenX == base {
					continue
				}

				for _, edgeXY := range adj[tokenX] {
					if isSkipped(edgeXY.PoolIndex) {
						continue
					}
					tokenY := edgeXY.OtherToken
					if tokenY == base || tokenY == tokenX {
						continue
					}
					if edgeXY.Pool == edgeBX.Pool {
						continue
					}

					for _, edgeYZ := range adj[tokenY] {
						if isSkipped(edgeYZ.PoolIndex) {
							continue
						}
						tokenZ := edgeYZ.OtherToken
						if tokenZ == base || tokenZ == tokenX || tokenZ == tokenY {
							continue
						}
						if edgeYZ.Pool == edgeBX.Pool || edgeYZ.Pool == edgeXY.Pool {
							continue
						}

						for _, edgeZB := range adj[tokenZ] {
							if edgeZB.OtherToken != base {
								continue
							}
							if isSkipped(edgeZB.PoolIndex) {
								continue
							}
							if edgeZB.Pool == edgeBX.Pool || edgeZB.Pool == edgeXY.Pool || edgeZB.Pool == edgeYZ.Pool {
								continue
							}

							key := canonicalRouteKey(edgeBX.PoolIndex, edgeXY.PoolIndex, edgeYZ.PoolIndex, edgeZB.PoolIndex)
							if _, dup := seen[key]; dup {
								continue
							}
							seen[key] = struct{}{}

							routes = append(routes, PrecomputedRoute{
								BaseToken: base,
								Steps: []RouteStep{
									{PoolIndex: edgeBX.PoolIndex, ZeroForOne: edgeBX.ZeroForOne},
									{PoolIndex: edgeXY.PoolIndex, ZeroForOne: edgeXY.ZeroForOne},
									{PoolIndex: edgeYZ.PoolIndex, ZeroForOne: edgeYZ.ZeroForOne},
									{PoolIndex: edgeZB.PoolIndex, ZeroForOne: edgeZB.ZeroForOne},
								},
								Tokens: []common.Address{base, tokenX, tokenY, tokenZ, base},
							})
							fourHop++
							if fourHop >= maxFourHopRoutes || len(routes) >= maxRoutes {
								goto done
							}
						}
					}
				}
			}
		}
	} // end if g.maxHops >= 4

done:
	// Build poolToRoutes reverse index
	poolToRoutes := make(map[uint64][]int, len(routes)/2)
	routePoolSet := make(map[uint64]struct{}, len(routes)*3)
	for i, route := range routes {
		for _, step := range route.Steps {
			poolToRoutes[step.PoolIndex] = append(poolToRoutes[step.PoolIndex], i)
			routePoolSet[step.PoolIndex] = struct{}{}
		}
	}

	g.routesMu.Lock()
	g.routes = routes
	g.twoHopEnd = twoHop
	g.threeHopEnd = twoHop + threeHop
	g.routesMu.Unlock()

	g.poolToRoutesMu.Lock()
	g.poolToRoutes = poolToRoutes
	g.poolToRoutesMu.Unlock()

	g.routePoolSetMu.Lock()
	g.routePoolSet = routePoolSet
	g.routePoolSetMu.Unlock()

	g.ResetRouteCache()
	g.ClearPriceCache() // force price rebuild on new graph

	logger.Info("[SONIC] Routes precomputed",
		logger.Int("total", len(routes)),
		logger.Int("two_hop", twoHop),
		logger.Int("three_hop", threeHop),
		logger.Int("four_hop", fourHop),
		logger.Int("base_tokens", len(baseTokens)),
		logger.Int("pool_to_routes_keys", len(poolToRoutes)),
	)
}

//  ACCESSORS AND CACHE MANAGEMENT

// GetRouteCount returns the number of precomputed routes.
func (g *SonicGraph) GetRouteCount() int {
	g.routesMu.RLock()
	n := len(g.routes)
	g.routesMu.RUnlock()
	return n
}

// GetRoutePoolIndices returns all unique pool indices in precomputed routes.
func (g *SonicGraph) GetRoutePoolIndices() map[uint64]struct{} {
	g.routePoolSetMu.RLock()
	defer g.routePoolSetMu.RUnlock()
	result := make(map[uint64]struct{}, len(g.routePoolSet))
	for k := range g.routePoolSet {
		result[k] = struct{}{}
	}
	return result
}

// GetUniquePairCount returns the number of unique token pairs across all routes.
func (g *SonicGraph) GetUniquePairCount() int {
	g.routesMu.RLock()
	defer g.routesMu.RUnlock()

	type pairKey struct{ a, b common.Address }
	seen := make(map[pairKey]struct{}, 1024)
	for i := range g.routes {
		tokens := g.routes[i].Tokens
		for j := 0; j+1 < len(tokens); j++ {
			a, b := tokens[j], tokens[j+1]
			if bytes.Compare(a.Bytes(), b.Bytes()) > 0 {
				a, b = b, a
			}
			seen[pairKey{a, b}] = struct{}{}
		}
	}
	return len(seen)
}

// InvalidateRouteCacheForPools marks routes through the given pools as dirty.
func (g *SonicGraph) InvalidateRouteCacheForPools(changedPools []uint64) map[int]struct{} {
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

// ResetRouteCache allocates/resets the route cache to match current route count.
func (g *SonicGraph) ResetRouteCache() {
	g.routesMu.RLock()
	n := len(g.routes)
	g.routesMu.RUnlock()

	g.routeCacheMu.Lock()
	g.routeCache = make([]sonicCachedRouteResult, n)
	g.routeCacheMu.Unlock()
	g.cachedProfitableCount.Store(0)
}

// SetSkipPools sets pool indices to exclude from route precomputation.
func (g *SonicGraph) SetSkipPools(pools map[uint64]struct{}) {
	g.skipPoolsMu.Lock()
	g.skipPools = pools
	g.skipPoolsMu.Unlock()
}

// GetPoolToRoutes returns deduplicated route indices for given pool indices.
func (g *SonicGraph) GetPoolToRoutes(changedPools []uint64) []int {
	g.poolToRoutesMu.RLock()
	defer g.poolToRoutesMu.RUnlock()

	if len(g.poolToRoutes) == 0 {
		return nil
	}

	seen := make(map[int]struct{}, len(changedPools)*10)
	for _, poolIdx := range changedPools {
		for _, routeIdx := range g.poolToRoutes[poolIdx] {
			seen[routeIdx] = struct{}{}
		}
	}
	result := make([]int, 0, len(seen))
	for idx := range seen {
		result = append(result, idx)
	}
	return result
}

// GetPoolToRoutesSnapshot returns a copy of the poolToRoutes reverse index.
func (g *SonicGraph) GetPoolToRoutesSnapshot() map[uint64][]int {
	g.poolToRoutesMu.RLock()
	defer g.poolToRoutesMu.RUnlock()

	snapshot := make(map[uint64][]int, len(g.poolToRoutes))
	for k, v := range g.poolToRoutes {
		routesCopy := make([]int, len(v))
		copy(routesCopy, v)
		snapshot[k] = routesCopy
	}
	return snapshot
}

// RecomputeRoutes rebuilds all precomputed routes.
func (g *SonicGraph) RecomputeRoutes() {
	g.precomputeRoutesEnhanced()
}

// PruneRoutesWithMissingPools removes routes referencing pools not in validIndices.
func (g *SonicGraph) PruneRoutesWithMissingPools(validIndices map[uint64]struct{}) int {
	g.routesMu.Lock()
	defer g.routesMu.Unlock()

	n := 0
	for i := range g.routes {
		valid := true
		for _, step := range g.routes[i].Steps {
			if _, ok := validIndices[step.PoolIndex]; !ok {
				valid = false
				break
			}
		}
		if valid {
			g.routes[n] = g.routes[i]
			n++
		}
	}
	pruned := len(g.routes) - n
	g.routes = g.routes[:n]

	// Rebuild poolToRoutes
	poolToRoutes := make(map[uint64][]int, n/2)
	routePoolSet := make(map[uint64]struct{}, n*3)
	for i, route := range g.routes {
		for _, step := range route.Steps {
			poolToRoutes[step.PoolIndex] = append(poolToRoutes[step.PoolIndex], i)
			routePoolSet[step.PoolIndex] = struct{}{}
		}
	}

	g.poolToRoutesMu.Lock()
	g.poolToRoutes = poolToRoutes
	g.poolToRoutesMu.Unlock()

	g.routePoolSetMu.Lock()
	g.routePoolSet = routePoolSet
	g.routePoolSetMu.Unlock()

	// Recompute twoHopEnd / threeHopEnd after pruning.
	// Routes are stored in order [2-hop | 3-hop | 4-hop], but pruning may
	// remove routes from any segment, shifting the boundaries.
	twoHop := 0
	threeHopEnd := 0
	for i, route := range g.routes {
		switch len(route.Steps) {
		case 2:
			twoHop++
		case 3:
			threeHopEnd = i + 1
		}
	}
	// 2-hop routes are always first, so twoHopEnd == count of 2-hop routes.
	g.twoHopEnd = twoHop
	// threeHopEnd marks the end of 3-hop routes. If there are no 3-hop routes,
	// it equals twoHopEnd (4-hop starts right after 2-hop).
	if threeHopEnd == 0 {
		g.threeHopEnd = twoHop
	} else {
		g.threeHopEnd = threeHopEnd
	}

	return pruned
}

//  DIAGNOSTICS

// ResetDiagnostics resets all diagnostic counters to zero.
func (g *SonicGraph) ResetDiagnostics() {
	g.diagMissingPool.Store(0)
	g.diagInactive.Store(0)
	g.diagDeadReserves.Store(0)
	g.diagV3Stale.Store(0)
	g.diagNoTokenPrice.Store(0)
	g.diagFlashZero.Store(0)
	g.diagQuickCheck.Store(0)
	g.diagTernary.Store(0)
	g.diagFlashFee.Store(0)
	g.diagDustLiq.Store(0)
	g.diagGasCost.Store(0)
	g.diagPassed.Store(0)
	g.diagMinProfit.Store(0)
	g.diagTernaryZero.Store(0)
	g.diagMetadataBad.Store(0)
	g.diagDupPool.Store(0)
	g.diagBadPoolCache.Store(0)

	// Reset near-miss tracking
	g.nearMissMu.Lock()
	g.nearMissRoute = ""
	g.nearMissProfitUSD = decimal.Zero
	g.nearMissGasCostUSD = decimal.Zero
	g.nearMissNetUSD = decimal.Zero
	g.nearMissMu.Unlock()

	// Every 10 cycles, clear metadataBadPools so extreme-deviation pools get re-evaluated.
	// Only extreme deviation (>1000%) adds to metadataBadPools now.
	cnt := g.metadataBadClearCount.Add(1)
	if cnt%10 == 0 {
		g.metadataBadPools.Range(func(key, _ any) bool {
			g.metadataBadPools.Delete(key)
			return true
		})
	}
}

// SnapshotDiagnostics saves current counter values.
func (g *SonicGraph) SnapshotDiagnostics() {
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
		"dust_liq":       g.diagDustLiq.Load(),
		"passed":         g.diagPassed.Load(),
		"min_profit":     g.diagMinProfit.Load(),
		"ternary_zero":   g.diagTernaryZero.Load(),
		"metadata_bad":   g.diagMetadataBad.Load(),
		"dup_pool":       g.diagDupPool.Load(),
		"bad_pool_cache": g.diagBadPoolCache.Load(),
	}
	g.lastDiagMu.Unlock()
}

// GetDiagnostics returns diagnostic counters from last completed evaluation.
func (g *SonicGraph) GetDiagnostics() map[string]int64 {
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

//  FLASH LOAN INFO

// UpdateFlashLoanInfo updates flash loan availability for a token.
func (g *SonicGraph) UpdateFlashLoanInfo(token common.Address, info FlashLoanInfo) {
	g.flashLoanInfoMu.Lock()
	g.flashLoanInfo[token] = info
	g.flashLoanInfoMu.Unlock()
}

// GetFlashLoanMax returns max flash loan amount for a token, or nil.
func (g *SonicGraph) GetFlashLoanMax(token common.Address) *big.Int {
	g.flashLoanInfoMu.RLock()
	info, ok := g.flashLoanInfo[token]
	g.flashLoanInfoMu.RUnlock()
	if !ok || info.MaxAmount == nil {
		return nil
	}
	return new(big.Int).Set(info.MaxAmount)
}

// GetBaseTokens returns a copy of the base token addresses.
func (g *SonicGraph) GetBaseTokens() []common.Address {
	tokens := make([]common.Address, len(g.baseTokens))
	copy(tokens, g.baseTokens)
	return tokens
}

// SetBaseTokensFromFlashLoans replaces base tokens with flash loan providers.
func (g *SonicGraph) SetBaseTokensFromFlashLoans(tokens []common.Address) {
	g.mu.Lock()
	g.baseTokens = tokens
	g.baseTokenSet = make(map[common.Address]struct{}, len(tokens))
	for _, t := range tokens {
		g.baseTokenSet[t] = struct{}{}
	}
	g.mu.Unlock()
}

//  ROUTE FINDING -- Simulation-based evaluation

// FindBestOpportunitySimulated evaluates all routes and returns the single best.
func (g *SonicGraph) FindBestOpportunitySimulated(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	sonicPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
) *SonicOpportunity {
	g.routesMu.RLock()
	routes := g.routes
	g.routesMu.RUnlock()

	if len(routes) == 0 {
		return nil
	}

	var bestOpp *SonicOpportunity
	bestProfitUSD := minProfitUSD
	var bestMu sync.Mutex

	const maxWorkers = 64
	routeCh := make(chan *PrecomputedRoute, maxWorkers*4)

	var wg sync.WaitGroup
	for w := 0; w < maxWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("[SONIC] route evaluation panic in FindBestOpportunitySimulated",
						logger.Any("recover", r),
					)
				}
			}()
			for route := range routeCh {
				opp := g.evaluateRouteSimulated(route, reserves, pools, maxFlashUSD, sonicPriceUSD, baseFeeWei)
				if opp == nil {
					continue
				}
				if len(skipRoutes) > 0 {
					sig := routeSignature(opp.Steps)
					if _, skip := skipRoutes[sig]; skip {
						continue
					}
				}
				bestMu.Lock()
				if opp.ProfitUSD.GreaterThan(bestProfitUSD) {
					bestProfitUSD = opp.ProfitUSD
					bestOpp = opp
				}
				bestMu.Unlock()
			}
		}()
	}

	hasBlacklist := len(blacklist) > 0
	for i := range routes {
		if hasBlacklist {
			blocked := false
			for _, token := range routes[i].Tokens {
				if _, ok := blacklist[token]; ok {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
		}
		routeCh <- &routes[i]
	}
	close(routeCh)
	wg.Wait()

	return bestOpp
}

// FindAllProfitableOpportunities returns ALL opportunities above minProfitUSD.
// dirtyRoutes: if non-nil, only re-evaluate these route indices; use cached results for the rest.
func (g *SonicGraph) FindAllProfitableOpportunities(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	sonicPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
	v3DeadDirs map[uint64]struct{},
	dirtyRoutes map[int]struct{},
) []*SonicOpportunity {
	// Build per-cycle price cache if not already built by caller
	g.priceCacheMu.RLock()
	needCache := g.priceCache == nil || len(g.priceCache) == 0
	g.priceCacheMu.RUnlock()
	if needCache {
		g.BuildPriceCache(sonicPriceUSD, reserves, pools)
		// No ClearPriceCache — cache persists across blocks for reuse
	}

	// Store reserves/pools reference for price oracle liquidity validation.
	// Multiple parallel goroutines may call this concurrently with the same maps.
	// Use evalUsers counter to only nil-out when last user finishes.
	g.evalMu.Lock()
	g.evalReserves = reserves
	g.evalPools = pools
	g.evalUsers++
	g.evalMu.Unlock()
	defer func() {
		g.evalMu.Lock()
		g.evalUsers--
		if g.evalUsers <= 0 {
			g.evalReserves = nil
			g.evalPools = nil
			g.evalUsers = 0
		}
		g.evalMu.Unlock()
	}()

	g.ResetDiagnostics()
	result := g.findProfitableInRange(reserves, pools, minProfitUSD, sonicPriceUSD, maxFlashUSD, baseFeeWei, blacklist, skipRoutes, v3DeadDirs, -1, -1, dirtyRoutes)
	g.SnapshotDiagnostics()

	return result
}

// FindOpportunitiesForChangedPools evaluates ONLY routes through changed pools.
func (g *SonicGraph) FindOpportunitiesForChangedPools(
	changedPools []uint64,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	sonicPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
) []*SonicOpportunity {
	routeIndices := g.GetPoolToRoutes(changedPools)
	if len(routeIndices) == 0 {
		return nil
	}

	// Build per-cycle price cache from on-chain reserves (if not already present)
	g.priceCacheMu.RLock()
	hasCache := g.priceCache != nil && len(g.priceCache) > 0
	g.priceCacheMu.RUnlock()
	if !hasCache {
		g.BuildPriceCache(sonicPriceUSD, reserves, pools)
	}

	g.routesMu.RLock()
	allRoutes := g.routes
	g.routesMu.RUnlock()

	if len(allRoutes) == 0 {
		return nil
	}

	targetRoutes := make([]*PrecomputedRoute, 0, len(routeIndices))
	hasBlacklist := len(blacklist) > 0
	for _, idx := range routeIndices {
		if idx < 0 || idx >= len(allRoutes) {
			continue
		}
		route := &allRoutes[idx]
		if hasBlacklist {
			blocked := false
			for _, token := range route.Tokens {
				if _, ok := blacklist[token]; ok {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
		}
		targetRoutes = append(targetRoutes, route)
	}

	if len(targetRoutes) == 0 {
		return nil
	}

	var allOpps []*SonicOpportunity
	var mu sync.Mutex

	numWorkers := 128
	if len(targetRoutes) < 128 {
		numWorkers = len(targetRoutes)
	}
	if numWorkers < 1 {
		numWorkers = 1
	}

	routeCh := make(chan *PrecomputedRoute, numWorkers*4)

	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("[SONIC] route evaluation panic in FindOpportunitiesForChangedPools",
						logger.Any("recover", r),
					)
				}
			}()
			for route := range routeCh {
				opp := g.evaluateRouteSimulated(route, reserves, pools, maxFlashUSD, sonicPriceUSD, baseFeeWei)
				if opp == nil {
					continue
				}
				if opp.ProfitUSD.LessThan(minProfitUSD) {
					continue
				}
				if len(skipRoutes) > 0 {
					sig := routeSignature(opp.Steps)
					if _, skip := skipRoutes[sig]; skip {
						continue
					}
				}
				mu.Lock()
				allOpps = append(allOpps, opp)
				mu.Unlock()
			}
		}()
	}

	for _, route := range targetRoutes {
		routeCh <- route
	}
	close(routeCh)
	wg.Wait()

	return allOpps
}

// findProfitableInRange is the core route evaluation engine.
func (g *SonicGraph) findProfitableInRange(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	sonicPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
	v3DeadDirs map[uint64]struct{},
	startIdx, endIdx int,
	dirtyRoutes map[int]struct{},
) []*SonicOpportunity {
	// evalReserves / evalPools are set ONCE by the caller (sonic_onchain evaluate block)
	// or by BuildPriceCache BEFORE the parallel hop goroutines are spawned.
	// Do NOT assign them here: multiple goroutines call findProfitableInRange concurrently
	// and writing these shared fields from each goroutine is a data race.

	g.routesMu.RLock()
	routes := g.routes
	g.routesMu.RUnlock()

	if len(routes) == 0 {
		return nil
	}

	rangeStart := 0
	rangeEnd := len(routes)
	if startIdx >= 0 && startIdx < len(routes) {
		rangeStart = startIdx
	}
	if endIdx >= 0 && endIdx <= len(routes) {
		rangeEnd = endIdx
	}
	if rangeStart >= rangeEnd {
		return nil
	}

	// Time-boxed deadline: after graph rebuild, cache is invalid and ALL routes
	// would be evaluated (SLOW PATH). With 1.5M+ routes this takes 8+ seconds,
	// causing Sonic to miss blocks. A 200ms deadline caps worst-case latency.
	// When cache IS valid (normal blocks), dirty routes are O(8-20K) and finish
	// well within 200ms, so the deadline rarely fires.
	const evalDeadline = 750 * time.Millisecond
	stopped := make(chan struct{})
	var deadlineHit int32
	deadlineTimer := time.AfterFunc(evalDeadline, func() {
		atomic.StoreInt32(&deadlineHit, 1)
		close(stopped)
	})
	defer deadlineTimer.Stop()
	stoppedTimerStart := time.Now()

	var allOpps []*SonicOpportunity
	var mu sync.Mutex

	const maxWorkers = 16
	routeCh := make(chan sonicIndexedRoute, maxWorkers*8)

	// Snapshot routeCache for write-back from workers
	g.routeCacheMu.RLock()
	workerCache := g.routeCache
	workerCacheValid := len(workerCache) == len(routes)
	g.routeCacheMu.RUnlock()

	var wg sync.WaitGroup
	for w := 0; w < maxWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("[SONIC] route evaluation panic",
						logger.Any("recover", r),
					)
				}
			}()
			for ir := range routeCh {
				if atomic.LoadInt32(&deadlineHit) != 0 {
					continue // drain without evaluating
				}
				opp := g.evaluateRouteSimulated(ir.Route, reserves, pools, maxFlashUSD, sonicPriceUSD, baseFeeWei)

				// Write result to cache
				if workerCacheValid {
					wasProfitable := workerCache[ir.Idx].Profitable
					if opp != nil && opp.ProfitUSD.GreaterThanOrEqual(minProfitUSD) {
						workerCache[ir.Idx] = sonicCachedRouteResult{Profitable: true, Opp: opp}
						if !wasProfitable {
							g.cachedProfitableCount.Add(1)
						}
					} else {
						workerCache[ir.Idx] = sonicCachedRouteResult{Profitable: false, Opp: nil}
						if wasProfitable {
							g.cachedProfitableCount.Add(-1)
						}
					}
				}

				if opp == nil {
					continue
				}
				if opp.ProfitUSD.LessThan(minProfitUSD) {
					g.diagMinProfit.Add(1)
					continue
				}
				if len(skipRoutes) > 0 {
					sig := routeSignature(opp.Steps)
					if _, skip := skipRoutes[sig]; skip {
						continue
					}
				}
				mu.Lock()
				allOpps = append(allOpps, opp)
				mu.Unlock()
			}
		}()
	}

	// Route cache: if dirtyRoutes is non-nil, only evaluate dirty routes.
	// dirtyRoutes == nil → no info, evaluate all (first block or fallback).
	// dirtyRoutes != nil && len==0 → nothing changed, use cache for everything.
	hasDirtySet := dirtyRoutes != nil
	g.routeCacheMu.RLock()
	routeCache := g.routeCache
	cacheValid := len(routeCache) == len(routes)
	g.routeCacheMu.RUnlock()
	cacheHits := 0

	hasBlacklist := len(blacklist) > 0
	hasV3Dead := len(v3DeadDirs) > 0
	sent := 0
	skippedNoReserves := 0
	ratioFiltered := 0

	// FAST PATH: when dirty set is available and cache is valid, iterate ONLY dirty routes
	// instead of all 831K routes. Reduces loop from O(all_routes) to O(dirty_routes).
	// Cached profitable opps are collected in a separate pass over the cache slice.
	useFastPath := hasDirtySet && cacheValid && len(dirtyRoutes) > 0

	if useFastPath {
		// Phase 1: Collect cached profitable opps from non-dirty routes.
		// OPTIMIZATION: skip O(rangeSize) scan if no cached routes are profitable.
		// cachedProfitableCount is maintained atomically by workers.
		if g.cachedProfitableCount.Load() > 0 {
			for i := rangeStart; i < rangeEnd; i++ {
				if _, dirty := dirtyRoutes[i]; dirty {
					continue
				}
				if routeCache[i].Profitable && routeCache[i].Opp != nil {
					opp := routeCache[i].Opp
					if opp.ProfitUSD.GreaterThanOrEqual(minProfitUSD) {
						// Re-validate V3 pool liquidity for cached opps.
						if !g.cachedOppV3LiquidityOK(opp, reserves, pools) {
							routeCache[i].Profitable = false
							routeCache[i].Opp = nil
							g.cachedProfitableCount.Add(-1)
							cacheHits++
							continue
						}
						if len(skipRoutes) > 0 {
							sig := routeSignature(opp.Steps)
							if _, skip := skipRoutes[sig]; skip {
								cacheHits++
								continue
							}
						}
						g.diagPassed.Add(1)
						mu.Lock()
						allOpps = append(allOpps, opp)
						mu.Unlock()
					}
				}
				cacheHits++
			}
		} else {
			// Count only dirty routes within THIS range, not the entire dirtyRoutes map.
			dirtyInRange := 0
			for idx := range dirtyRoutes {
				if idx >= rangeStart && idx < rangeEnd {
					dirtyInRange++
				}
			}
			cacheHits += rangeEnd - rangeStart - dirtyInRange
		}

		// Phase 2: Evaluate ONLY dirty routes
		for idx := range dirtyRoutes {
			if idx < rangeStart || idx >= rangeEnd {
				continue
			}
			i := idx
			select {
			case <-stopped:
				goto closeCh
			default:
			}

			// Pre-filter: dead reserves
			skipRoute := false
			for _, step := range routes[i].Steps {
				res, ok := reserves[step.PoolIndex]
				if !ok || res == nil || !res.Success {
					skipRoute = true
					break
				}
				pool := pools[step.PoolIndex]
				if pool == nil {
					skipRoute = true
					break
				}
				switch pool.PoolType {
				case 0, 2:
					if (res.Reserve0 == nil || res.Reserve0.Sign() <= 0) ||
						(res.Reserve1 == nil || res.Reserve1.Sign() <= 0) {
						skipRoute = true
					}
				case 1, 3:
					if (res.Liquidity == nil || res.Liquidity.Sign() <= 0) ||
						(res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0) {
						skipRoute = true
					}
				}
				if skipRoute {
					break
				}
			}
			if skipRoute {
				skippedNoReserves++
				continue
			}

			if hasBlacklist {
				blocked := false
				for _, token := range routes[i].Tokens {
					if _, ok := blacklist[token]; ok {
						blocked = true
						break
					}
				}
				if blocked {
					continue
				}
			}

			if hasV3Dead {
				dead := false
				for _, step := range routes[i].Steps {
					pool := pools[step.PoolIndex]
					if pool != nil && (pool.PoolType == 1 || pool.PoolType == 3) {
						var dirBit uint64
						if step.ZeroForOne {
							dirBit = 1
						}
						key := step.PoolIndex<<1 | dirBit
						if _, ok := v3DeadDirs[key]; ok {
							dead = true
							break
						}
					}
				}
				if dead {
					continue
				}
			}

			// Quick ratio pre-filter for V2/Solidly-volatile-only routes
			// (Solidly stable pools use a different AMM formula, V2 ratio check is invalid)
			{
				allV2 := true
				for _, step := range routes[i].Steps {
					pool := pools[step.PoolIndex]
					if pool == nil || pool.PoolType == 1 || pool.PoolType == 3 {
						allV2 = false
						break
					}
					// Exclude Solidly stable pools from V2 ratio check
					if pool.PoolType == 2 {
						res := reserves[step.PoolIndex]
						if res != nil && res.IsStable {
							allV2 = false
							break
						}
					}
				}
				if allV2 {
					prodNum := big.NewInt(1)
					prodDen := big.NewInt(1)
					canCheck := true
					for _, step := range routes[i].Steps {
						res := reserves[step.PoolIndex]
						pool := pools[step.PoolIndex]
						var resIn, resOut *big.Int
						if step.ZeroForOne {
							resIn = res.Reserve0
							resOut = res.Reserve1
						} else {
							resIn = res.Reserve1
							resOut = res.Reserve0
						}
						if resIn == nil || resOut == nil || resIn.Sign() <= 0 || resOut.Sign() <= 0 {
							canCheck = false
							break
						}
						fee := int64(pool.Fee)
						if fee == 0 {
							fee = 30
						}
						gamma := big.NewInt(10000 - fee)
						prodNum.Mul(prodNum, new(big.Int).Mul(resOut, gamma))
						prodDen.Mul(prodDen, new(big.Int).Mul(resIn, big10000))
					}
					if canCheck && prodNum.Cmp(prodDen) <= 0 {
						ratioFiltered++
						continue
					}
				}
			}

			select {
			case routeCh <- sonicIndexedRoute{Idx: i, Route: &routes[i]}:
				sent++
			case <-stopped:
				goto closeCh
			}
		}
	} else {
		// SLOW PATH: no dirty set or cache not valid — iterate all routes.
		// OPTIMIZATION: when we have dirty routes but cache is invalid (e.g. after
		// graph rebuild), evaluate dirty routes FIRST — they are the most likely
		// to be profitable. The 200ms deadline will cut off the rest.
		if hasDirtySet && !cacheValid && len(dirtyRoutes) > 0 {
			// Phase 1: dirty routes first (highest priority)
			for idx := range dirtyRoutes {
				if idx < rangeStart || idx >= rangeEnd {
					continue
				}
				select {
				case <-stopped:
					goto closeCh
				default:
				}
				// Quick pre-filter: dead reserves
				skipRoute := false
				for _, step := range routes[idx].Steps {
					res, ok := reserves[step.PoolIndex]
					if !ok || res == nil || !res.Success {
						skipRoute = true
						break
					}
					pool := pools[step.PoolIndex]
					if pool == nil {
						skipRoute = true
						break
					}
					switch pool.PoolType {
					case 0, 2:
						if (res.Reserve0 == nil || res.Reserve0.Sign() <= 0) ||
							(res.Reserve1 == nil || res.Reserve1.Sign() <= 0) {
							skipRoute = true
						}
					case 1, 3:
						if (res.Liquidity == nil || res.Liquidity.Sign() <= 0) ||
							(res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0) {
							skipRoute = true
						}
					}
					if skipRoute {
						break
					}
				}
				if skipRoute {
					skippedNoReserves++
					continue
				}
				if hasBlacklist {
					blocked := false
					for _, token := range routes[idx].Tokens {
						if _, ok := blacklist[token]; ok {
							blocked = true
							break
						}
					}
					if blocked {
						continue
					}
				}
				select {
				case routeCh <- sonicIndexedRoute{Idx: idx, Route: &routes[idx]}:
					sent++
				case <-stopped:
					goto closeCh
				}
			}
		}
		// Phase 2: remaining routes (will be cut by deadline if Phase 1 was slow)
		for i := rangeStart; i < rangeEnd; i++ {
			select {
			case <-stopped:
				goto closeCh
			default:
			}

			// Skip dirty routes already evaluated in Phase 1
			if hasDirtySet && !cacheValid && len(dirtyRoutes) > 0 {
				if _, dirty := dirtyRoutes[i]; dirty {
					continue
				}
			}

			// Cache check (dirtyRoutes==nil → evaluate all)
			if hasDirtySet && cacheValid {
				if _, dirty := dirtyRoutes[i]; !dirty {
					if routeCache[i].Profitable && routeCache[i].Opp != nil {
						opp := routeCache[i].Opp
						if opp.ProfitUSD.GreaterThanOrEqual(minProfitUSD) {
							// Re-validate V3 pool liquidity for cached opps.
							if !g.cachedOppV3LiquidityOK(opp, reserves, pools) {
								routeCache[i].Profitable = false
								routeCache[i].Opp = nil
								g.cachedProfitableCount.Add(-1)
								cacheHits++
								continue
							}
							if len(skipRoutes) > 0 {
								sig := routeSignature(opp.Steps)
								if _, skip := skipRoutes[sig]; skip {
									cacheHits++
									continue
								}
							}
							g.diagPassed.Add(1)
							mu.Lock()
							allOpps = append(allOpps, opp)
							mu.Unlock()
						}
					}
					cacheHits++
					continue
				}
			}

			// Pre-filter: dead reserves
			{
				skipRoute := false
				for _, step := range routes[i].Steps {
					res, ok := reserves[step.PoolIndex]
					if !ok || res == nil || !res.Success {
						skipRoute = true
						break
					}
					pool := pools[step.PoolIndex]
					if pool == nil {
						skipRoute = true
						break
					}
					switch pool.PoolType {
					case 0, 2:
						if (res.Reserve0 == nil || res.Reserve0.Sign() <= 0) ||
							(res.Reserve1 == nil || res.Reserve1.Sign() <= 0) {
							skipRoute = true
						}
					case 1, 3:
						if (res.Liquidity == nil || res.Liquidity.Sign() <= 0) ||
							(res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0) {
							skipRoute = true
						}
					}
					if skipRoute {
						break
					}
				}
				if skipRoute {
					skippedNoReserves++
					continue
				}
			}

			if hasBlacklist {
				blocked := false
				for _, token := range routes[i].Tokens {
					if _, ok := blacklist[token]; ok {
						blocked = true
						break
					}
				}
				if blocked {
					continue
				}
			}

			if hasV3Dead {
				dead := false
				for _, step := range routes[i].Steps {
					pool := pools[step.PoolIndex]
					if pool != nil && (pool.PoolType == 1 || pool.PoolType == 3) {
						var dirBit uint64
						if step.ZeroForOne {
							dirBit = 1
						}
						key := step.PoolIndex<<1 | dirBit
						if _, ok := v3DeadDirs[key]; ok {
							dead = true
							break
						}
					}
				}
				if dead {
					continue
				}
			}

			// Quick ratio pre-filter for V2/Solidly-volatile-only routes
			// (Solidly stable pools use a different AMM formula, V2 ratio check is invalid)
			{
				allV2 := true
				for _, step := range routes[i].Steps {
					pool := pools[step.PoolIndex]
					if pool == nil || pool.PoolType == 1 || pool.PoolType == 3 {
						allV2 = false
						break
					}
					// Exclude Solidly stable pools from V2 ratio check
					if pool.PoolType == 2 {
						res := reserves[step.PoolIndex]
						if res != nil && res.IsStable {
							allV2 = false
							break
						}
					}
				}
				if allV2 {
					prodNum := big.NewInt(1)
					prodDen := big.NewInt(1)
					canCheck := true
					for _, step := range routes[i].Steps {
						res := reserves[step.PoolIndex]
						pool := pools[step.PoolIndex]
						var resIn, resOut *big.Int
						if step.ZeroForOne {
							resIn = res.Reserve0
							resOut = res.Reserve1
						} else {
							resIn = res.Reserve1
							resOut = res.Reserve0
						}
						if resIn == nil || resOut == nil || resIn.Sign() <= 0 || resOut.Sign() <= 0 {
							canCheck = false
							break
						}
						fee := int64(pool.Fee)
						if fee == 0 {
							fee = 30
						}
						gamma := big.NewInt(10000 - fee)
						prodNum.Mul(prodNum, new(big.Int).Mul(resOut, gamma))
						prodDen.Mul(prodDen, new(big.Int).Mul(resIn, big10000))
					}
					if canCheck && prodNum.Cmp(prodDen) <= 0 {
						ratioFiltered++
						continue
					}
				}
			}

			select {
			case routeCh <- sonicIndexedRoute{Idx: i, Route: &routes[i]}:
				sent++
			case <-stopped:
				goto closeCh
			}
		}
	}

closeCh:
	loopEndTime := time.Now()
	close(routeCh)
	wg.Wait()
	waitEndTime := time.Now()
	loopMs := float64(loopEndTime.Sub(stoppedTimerStart).Microseconds()) / 1000.0
	waitMs := float64(waitEndTime.Sub(loopEndTime).Microseconds()) / 1000.0

	rangeLabel := "all"
	if startIdx >= 0 || endIdx >= 0 {
		rangeLabel = fmt.Sprintf("%d-%d", rangeStart, rangeEnd)
	}
	logger.Info("[SONIC] FindAllProfitableOpportunities diagnostics",
		logger.String("range", rangeLabel),
		logger.Int("routes_in_range", rangeEnd-rangeStart),
		logger.Int("reserves_map_size", len(reserves)),
		logger.Int("dirty_routes", len(dirtyRoutes)),
		logger.Int("sent_to_workers", sent),
		logger.Int("cache_hits", cacheHits),
		logger.Int("ratio_filtered", ratioFiltered),
		logger.Int("pre_skip_no_reserves", skippedNoReserves),
		logger.Int("deadline_hit", int(atomic.LoadInt32(&deadlineHit))),
		logger.String("loop_ms", fmt.Sprintf("%.1f", loopMs)),
		logger.String("wg_wait_ms", fmt.Sprintf("%.1f", waitMs)),
		logger.Int64("rej_missing_pool", g.diagMissingPool.Load()),
		logger.Int64("rej_inactive", g.diagInactive.Load()),
		logger.Int64("rej_dead_reserves", g.diagDeadReserves.Load()),
		logger.Int64("rej_v3_stale", g.diagV3Stale.Load()),
		logger.Int64("rej_metadata_bad", g.diagMetadataBad.Load()),
		logger.Int64("rej_no_token_price", g.diagNoTokenPrice.Load()),
		logger.Int64("rej_flash_zero", g.diagFlashZero.Load()),
		logger.Int64("rej_quick_check", g.diagQuickCheck.Load()),
		logger.Int64("rej_ternary_zero", g.diagTernaryZero.Load()),
		logger.Int64("rej_flash_fee", g.diagFlashFee.Load()),
		logger.Int64("rej_gas_cost", g.diagGasCost.Load()),
		logger.Int64("rej_dust_liq", g.diagDustLiq.Load()),
		logger.Int64("rej_min_profit", g.diagMinProfit.Load()),
		logger.Int64("rej_dup_pool", g.diagDupPool.Load()),
		logger.Int64("rej_bad_pool_cache", g.diagBadPoolCache.Load()),
		logger.Int64("passed", g.diagPassed.Load()),
		logger.Int("opps_found", len(allOpps)),
		logger.Int("price_cache_size", func() int {
			g.priceCacheMu.RLock()
			defer g.priceCacheMu.RUnlock()
			return len(g.priceCache)
		}()),
	)

	// Log best near-miss (route closest to profitability)
	g.nearMissMu.Lock()
	if g.nearMissRoute != "" {
		logger.Info("[SONIC] BEST near-miss (rejected by gas)",
			logger.String("route", g.nearMissRoute),
			logger.String("profit_usd", g.nearMissProfitUSD.StringFixed(4)),
			logger.String("gas_cost_usd", g.nearMissGasCostUSD.StringFixed(4)),
			logger.String("net_usd", g.nearMissNetUSD.StringFixed(4)),
		)
	}
	g.nearMissMu.Unlock()

	return allOpps
}

//  ROUTE EVALUATION -- evaluateRouteSimulated

// evaluateRouteSimulated evaluates a single precomputed route using direct
// AMM simulation and ternary search for optimal flash amount.
func (g *SonicGraph) evaluateRouteSimulated(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	maxFlashUSD decimal.Decimal,
	sonicPrice decimal.Decimal,
	baseFeeWei *big.Int,
) *SonicOpportunity {
	// 0a. Duplicate pool check
	{
		seen := make(map[uint64]bool, len(route.Steps))
		for _, step := range route.Steps {
			if seen[step.PoolIndex] {
				g.diagDupPool.Add(1)
				return nil
			}
			seen[step.PoolIndex] = true
		}
	}

	// 0b. Pool + Active filter
	for _, step := range route.Steps {
		pool, ok := pools[step.PoolIndex]
		if !ok || pool == nil {
			g.diagMissingPool.Add(1)
			return nil
		}
		if !pool.Active {
			g.diagInactive.Add(1)
			return nil
		}
		if _, bad := g.metadataBadPools.Load(step.PoolIndex); bad {
			cnt := g.diagBadPoolCache.Add(1)
			if cnt <= 5 {
				logger.Warn("[SONIC] bad_pool_cache: metadata bad (V3 deviation >1000%)",
					logger.Uint64("pool_index", step.PoolIndex),
				)
			}
			return nil
		}
		// Sonic supports V2 (0), V3 (1), Solidly (2), Algebra (3)
		if pool.PoolType > 3 {
			cnt := g.diagBadPoolCache.Add(1)
			if cnt <= 5 {
				logger.Warn("[SONIC] bad_pool_cache: unsupported pool type",
					logger.Uint64("pool_index", step.PoolIndex),
					logger.Int("pool_type", int(pool.PoolType)),
				)
			}
			return nil
		}
		// Fee sanity: >10% = likely broken data (V3 fee in hundredths of bps: 10000=1%)
		if pool.Fee > 100000 {
			cnt := g.diagBadPoolCache.Add(1)
			if cnt <= 5 {
				logger.Warn("[SONIC] bad_pool_cache: fee too high",
					logger.Uint64("pool_index", step.PoolIndex),
					logger.Uint32("fee", pool.Fee),
				)
			}
			return nil
		}
	}

	// 1. Reserve validity
	for _, step := range route.Steps {
		res, ok := reserves[step.PoolIndex]
		if !ok || res == nil || !res.Success {
			g.diagDeadReserves.Add(1)
			return nil
		}
		pool := pools[step.PoolIndex]
		if pool == nil {
			g.diagDeadReserves.Add(1)
			return nil
		}

		switch pool.PoolType {
		case 0, 2: // V2, Solidly
			if (res.Reserve0 == nil || res.Reserve0.Sign() <= 0) ||
				(res.Reserve1 == nil || res.Reserve1.Sign() <= 0) {
				g.diagDeadReserves.Add(1)
				return nil
			}
		case 1, 3: // V3, Algebra (both CL)
			if res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
				g.diagDeadReserves.Add(1)
				return nil
			}
			if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
				g.diagDeadReserves.Add(1)
				return nil
			}
		}
	}

	// 1b. Minimum USD liquidity filter for V2/Solidly pools ($10 — Sonic has micro-liquidity pools)
	const minReserveLiqUSD = 10.0
	minLiqDec := decimal.NewFromFloat(minReserveLiqUSD)
	for _, step := range route.Steps {
		pool := pools[step.PoolIndex]
		res := reserves[step.PoolIndex]
		if pool == nil || res == nil || (pool.PoolType != 0 && pool.PoolType != 2) {
			continue
		}
		t0USD := g.getTokenPriceUSD(pool.Token0, sonicPrice)
		t1USD := g.getTokenPriceUSD(pool.Token1, sonicPrice)
		if t0USD.IsZero() || t1USD.IsZero() {
			continue
		}
		r0Dec := decimal.NewFromBigInt(res.Reserve0, 0)
		r1Dec := decimal.NewFromBigInt(res.Reserve1, 0)
		scale0 := decimal.New(1, int32(pool.Decimals0))
		scale1 := decimal.New(1, int32(pool.Decimals1))
		r0USD := r0Dec.Div(scale0).Mul(t0USD)
		r1USD := r1Dec.Div(scale1).Mul(t1USD)
		if r0USD.Add(r1USD).LessThan(minLiqDec) {
			g.diagDustLiq.Add(1)
			return nil
		}
	}

	// 1b2. V3 minimum USD liquidity check ($25 — lowered for Sonic micro-liquidity).
	// Without tick bitmap, V3 sim can't predict output for low-liquidity pools.
	// Pools like 4904 ($0.28 TVL) produce phantom $12M profits.
	{
		const minV3LiqUSD = 25.0
		minV3Dec := decimal.NewFromFloat(minV3LiqUSD)
		for _, step := range route.Steps {
			pool := pools[step.PoolIndex]
			res := reserves[step.PoolIndex]
			if pool == nil || res == nil || (pool.PoolType != 1 && pool.PoolType != 3) {
				continue
			}
			if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 ||
				res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
				g.diagDustLiq.Add(1)
				return nil
			}

			// Quick actual-balance check: if output token has tiny balance, skip.
			var outBal *big.Int
			if step.ZeroForOne {
				outBal = res.ActualBalance1
			} else {
				outBal = res.ActualBalance0
			}
			if outBal != nil && outBal.Cmp(big.NewInt(1000)) < 0 {
				g.diagDustLiq.Add(1)
				return nil
			}

			q96 := new(big.Int).Lsh(big.NewInt(1), 96)
			vr0 := new(big.Int).Mul(res.Liquidity, q96)
			vr0.Div(vr0, res.SqrtPriceX96)
			vr1 := new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
			vr1.Div(vr1, q96)

			t0USD := g.getTokenPriceUSD(pool.Token0, sonicPrice)
			t1USD := g.getTokenPriceUSD(pool.Token1, sonicPrice)
			if t0USD.IsZero() && t1USD.IsZero() {
				continue
			}
			var liqUSD decimal.Decimal
			if t0USD.IsPositive() && vr0.Sign() > 0 {
				scale := decimal.New(1, int32(pool.Decimals0))
				liqUSD = liqUSD.Add(decimal.NewFromBigInt(vr0, 0).Div(scale).Mul(t0USD))
			}
			if t1USD.IsPositive() && vr1.Sign() > 0 {
				scale := decimal.New(1, int32(pool.Decimals1))
				liqUSD = liqUSD.Add(decimal.NewFromBigInt(vr1, 0).Div(scale).Mul(t1USD))
			}
			if liqUSD.IsPositive() && liqUSD.LessThan(minV3Dec) {
				g.diagDustLiq.Add(1)
				return nil
			}
		}
	}

	// 1c. V3/Algebra stale price check
	for _, step := range route.Steps {
		pool := pools[step.PoolIndex]
		res := reserves[step.PoolIndex]
		if pool == nil || res == nil || (pool.PoolType != 1 && pool.PoolType != 3) {
			continue
		}
		if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
			return nil
		}
		t0USD := g.getTokenPriceUSD(pool.Token0, sonicPrice)
		t1USD := g.getTokenPriceUSD(pool.Token1, sonicPrice)
		if t0USD.IsZero() || t1USD.IsZero() {
			continue
		}
		expectedRate := t0USD.Div(t1USD)
		if expectedRate.IsZero() {
			continue
		}

		sqrtPDec := decimal.NewFromBigInt(res.SqrtPriceX96, 0)
		q96Dec := decimal.NewFromBigInt(bigQ96, 0)
		if q96Dec.IsZero() {
			continue
		}
		sqrtPNorm := sqrtPDec.Div(q96Dec)
		priceRaw := sqrtPNorm.Mul(sqrtPNorm)
		decDiff := int32(pool.Decimals0) - int32(pool.Decimals1)
		priceAdjusted := priceRaw.Mul(decimal.New(1, decDiff))

		if priceAdjusted.IsZero() {
			g.metadataBadPools.Store(step.PoolIndex, struct{}{})
			g.diagMetadataBad.Add(1)
			return nil
		}

		deviation := priceAdjusted.Sub(expectedRate).Abs().Div(expectedRate)

		// Extreme deviation (>1000%) = broken metadata
		if deviation.GreaterThan(decimal.NewFromInt(10)) {
			g.metadataBadPools.Store(step.PoolIndex, struct{}{})
			g.diagMetadataBad.Add(1)
			return nil
		}

		isStablePair := sonicIsStablecoin(pool.Token0) || sonicIsStablecoin(pool.Token1)
		maxStaleDeviation := decimal.NewFromFloat(0.50)
		if isStablePair {
			maxStaleDeviation = decimal.NewFromFloat(0.30)
		}
		if deviation.GreaterThan(maxStaleDeviation) {
			g.diagV3Stale.Add(1)
			// Don't block the route — let it through with an extra safety margin.
			// The ternary search + sim will reject phantom profits.
			// Only truly broken pools (>1000% deviation) are permanently blacklisted above.
		}
	}

	// 2. Token price in USD
	tokenPriceUSD := g.getTokenPriceUSD(route.BaseToken, sonicPrice)
	if tokenPriceUSD.IsZero() {
		cnt := g.diagNoTokenPrice.Add(1)
		// Log first 5 occurrences to identify which tokens lack price
		if cnt <= 5 {
			logger.Warn("[SONIC] no_token_price: base token has no USD price",
				logger.String("base_token", route.BaseToken.Hex()),
			)
		}
		return nil
	}

	// 3. Max flash amount in token units
	var baseDecimals uint8 = 18
	g.mu.RLock()
	if d, ok := g.tokenDecimals[route.BaseToken]; ok && d > 0 {
		baseDecimals = d
	}
	g.mu.RUnlock()

	decimalScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(baseDecimals)), nil)
	maxFlashTokensDec := maxFlashUSD.Div(tokenPriceUSD)
	maxFlashWeiDec := maxFlashTokensDec.Mul(decimal.NewFromBigInt(decimalScale, 0))
	// Truncate safely via decimal.BigInt() — no float64 fallback needed
	maxFlashTokensWei := maxFlashWeiDec.BigInt()
	if maxFlashTokensWei == nil || maxFlashTokensWei.Sign() <= 0 {
		g.diagFlashZero.Add(1)
		// Log first occurrence per base token for debugging
		if _, logged := g.flashZeroLogged.LoadOrStore(route.BaseToken, struct{}{}); !logged {
			logger.Warn("[SONIC] flash_zero: base token price too high or amount too small",
				logger.String("base_token", route.BaseToken.Hex()),
				logger.String("token_price_usd", tokenPriceUSD.String()),
				logger.Int("decimals", int(baseDecimals)),
				logger.String("max_flash_wei_dec", maxFlashWeiDec.StringFixed(2)),
			)
		}
		return nil
	}

	// 3b. Cap by flash loan provider liquidity (use full available amount)
	g.flashLoanInfoMu.RLock()
	flashInfo, hasFlashInfo := g.flashLoanInfo[route.BaseToken]
	g.flashLoanInfoMu.RUnlock()
	if hasFlashInfo && flashInfo.MaxAmount != nil && flashInfo.MaxAmount.Sign() > 0 {
		if maxFlashTokensWei.Cmp(flashInfo.MaxAmount) > 0 {
			maxFlashTokensWei = new(big.Int).Set(flashInfo.MaxAmount)
		}
	}

	// 3c. Dynamic flash amount upper bound
	const maxPriceImpactBps int64 = 100 // 1%
	var analyticalOptimal *big.Int
	{
		step := route.Steps[0]
		res, resOk := reserves[step.PoolIndex]
		pool, poolOk := pools[step.PoolIndex]
		if resOk && res != nil && poolOk && pool != nil {
			var poolReserveIn *big.Int
			var poolReserveOut *big.Int
			switch pool.PoolType {
			case 0, 2: // V2, Solidly
				if step.ZeroForOne {
					poolReserveIn = res.Reserve0
					poolReserveOut = res.Reserve1
				} else {
					poolReserveIn = res.Reserve1
					poolReserveOut = res.Reserve0
				}
			case 1, 3: // V3, Algebra (both CL)
				if res.SqrtPriceX96 != nil && res.Liquidity != nil && res.Liquidity.Sign() > 0 {
					if step.ZeroForOne {
						// reserveIn = L * Q96 / sqrtP, reserveOut = L * sqrtP / Q96
						poolReserveIn = new(big.Int).Mul(res.Liquidity, bigQ96)
						poolReserveIn.Div(poolReserveIn, res.SqrtPriceX96)
						poolReserveOut = new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
						poolReserveOut.Div(poolReserveOut, bigQ96)
					} else {
						poolReserveIn = new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
						poolReserveIn.Div(poolReserveIn, bigQ96)
						poolReserveOut = new(big.Int).Mul(res.Liquidity, bigQ96)
						poolReserveOut.Div(poolReserveOut, res.SqrtPriceX96)
					}
				} else if step.ZeroForOne && res.Reserve0 != nil {
					poolReserveIn = res.Reserve0
				} else if !step.ZeroForOne && res.Reserve1 != nil {
					poolReserveIn = res.Reserve1
				}
			}

			if poolReserveIn != nil && poolReserveIn.Sign() > 0 {
				impactLimit := computeMaxInputForPriceImpact(poolReserveIn, maxPriceImpactBps)
				if impactLimit != nil && impactLimit.Sign() > 0 {
					if maxFlashTokensWei.Cmp(impactLimit) > 0 {
						maxFlashTokensWei = new(big.Int).Set(impactLimit)
					}
				}
				if maxFlashTokensWei.Cmp(poolReserveIn) > 0 {
					maxFlashTokensWei = new(big.Int).Set(poolReserveIn)
				}
			}

			// Analytical optimal for 2-hop V2/Solidly routes
			if len(route.Steps) == 2 && (pool.PoolType == 0 || pool.PoolType == 2) {
				step2 := route.Steps[1]
				res2, res2Ok := reserves[step2.PoolIndex]
				pool2, pool2Ok := pools[step2.PoolIndex]
				if res2Ok && res2 != nil && pool2Ok && pool2 != nil && (pool2.PoolType == 0 || pool2.PoolType == 2) {
					var r2In, r2Out *big.Int
					if step2.ZeroForOne {
						r2In = res2.Reserve0
						r2Out = res2.Reserve1
					} else {
						r2In = res2.Reserve1
						r2Out = res2.Reserve0
					}
					if poolReserveIn != nil && poolReserveOut != nil && r2In != nil && r2Out != nil {
						fee1 := pool.Fee
						if fee1 == 0 {
							fee1 = 30
						}
						fee2 := pool2.Fee
						if fee2 == 0 {
							fee2 = 30
						}
						analyticalOptimal = computeOptimalAmountV2TwoPool(
							poolReserveIn, poolReserveOut, r2In, r2Out, fee1, fee2,
						)
					}
				}
			}

			// Simplified optimal for multi-hop or non-V2 routes
			if analyticalOptimal == nil && poolReserveIn != nil && poolReserveOut != nil {
				fee := pool.Fee
				if fee == 0 {
					fee = 30
				}
				analyticalOptimal = computeOptimalAmountSimple(poolReserveIn, poolReserveOut, fee)
			}

			// Widen search range: up to 5× analytical optimal
			if analyticalOptimal != nil && analyticalOptimal.Sign() > 0 {
				wideRange := new(big.Int).Mul(analyticalOptimal, big.NewInt(5))
				if maxFlashTokensWei.Cmp(wideRange) > 0 {
					maxFlashTokensWei = new(big.Int).Set(wideRange)
				}
				if poolReserveIn != nil && poolReserveIn.Sign() > 0 {
					if maxFlashTokensWei.Cmp(poolReserveIn) > 0 {
						maxFlashTokensWei = new(big.Int).Set(poolReserveIn)
					}
				}
			}
		}
	}

	// 4. Ternary search for optimal flash amount
	optimalAmount, profitWei := g.ternarySearchOptimal(route, reserves, pools, maxFlashTokensWei)
	if optimalAmount == nil || profitWei == nil || profitWei.Sign() <= 0 {
		g.diagTernaryZero.Add(1)
		return nil
	}

	// 5. Deduct flash loan fee (BEETS = 0%, Aave V3 = 5 bps)
	g.flashLoanInfoMu.RLock()
	flashInfo, hasFlash := g.flashLoanInfo[route.BaseToken]
	g.flashLoanInfoMu.RUnlock()
	if hasFlash && flashInfo.Fee > 0 {
		flashFeeWei := new(big.Int).Mul(optimalAmount, big.NewInt(int64(flashInfo.Fee)))
		flashFeeWei.Div(flashFeeWei, big10000)
		profitWei = new(big.Int).Sub(profitWei, flashFeeWei)
		if profitWei.Sign() <= 0 {
			g.diagFlashFee.Add(1)
			return nil
		}
	}

	// 5b. Profit in USD
	profitTokens := decimal.NewFromBigInt(profitWei, 0).Div(decimal.NewFromBigInt(decimalScale, 0))
	profitUSD := profitTokens.Mul(tokenPriceUSD)

	// 6. Gas cost (Sonic L1 — no L2 data fee)
	gasEstimate := g.estimateGasForRoute(route.Steps, pools)
	gasCostUSD := g.estimateGasCostSonic(gasEstimate, sonicPrice, baseFeeWei)
	netProfitUSD := profitUSD.Sub(gasCostUSD)

	// 7. Must be profitable after gas
	if netProfitUSD.Sign() <= 0 {
		g.diagGasCost.Add(1)
		// Track best near-miss (highest profitUSD before gas)
		g.nearMissMu.Lock()
		if profitUSD.GreaterThan(g.nearMissProfitUSD) {
			g.nearMissRoute = g.routeLabel(route)
			g.nearMissProfitUSD = profitUSD
			g.nearMissGasCostUSD = gasCostUSD
			g.nearMissNetUSD = netProfitUSD
		}
		g.nearMissMu.Unlock()
		return nil
	}

	g.diagPassed.Add(1)

	// Debug: log conversion details for passed opportunities
	if g.diagPassed.Load()%10 == 1 {
		logger.Info("[SONIC] evaluateRouteSimulated PASSED",
			logger.String("route", g.routeLabel(route)),
			logger.String("profit_wei", profitWei.String()),
			logger.String("profit_tokens", profitTokens.String()),
			logger.String("token_price_usd", tokenPriceUSD.String()),
			logger.String("profit_usd", profitUSD.String()),
			logger.String("gas_cost_usd", gasCostUSD.String()),
			logger.String("net_profit_usd", netProfitUSD.String()),
			logger.Int("base_decimals", int(baseDecimals)),
			logger.String("decimal_scale", decimalScale.String()),
		)
	}

	// 8. Build opportunity struct
	steps := make([]SwapStepParam, len(route.Steps))
	for j, step := range route.Steps {
		steps[j] = SwapStepParam{
			PoolIndex:    new(big.Int).SetUint64(step.PoolIndex),
			ZeroForOne:   step.ZeroForOne,
			AmountOutMin: big.NewInt(0),
		}
	}

	return &SonicOpportunity{
		FlashToken:     route.BaseToken,
		FlashAmount:    new(big.Int).Set(optimalAmount),
		Steps:          steps,
		ExpectedProfit: new(big.Int).Set(profitWei),
		ProfitUSD:      netProfitUSD,
		Route:          g.routeLabel(route),
		GasEstimate:    gasEstimate,
	}
}

//  AMM SIMULATION -- V2, V3, Solidly

// simulateRouteProfit simulates a multi-hop swap and returns net profit.
func (g *SonicGraph) simulateRouteProfit(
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

		amountOut := g.simulatePoolSwap(pool, res, step.ZeroForOne, currentAmount)
		if amountOut == nil || amountOut.Sign() <= 0 {
			return nil
		}

		// Per-hop safety margin — higher for LST/staked and Solidly stable pools
		divisor := getSonicSafetyDivisorWithRes(pool, res)
		margin := g.getBigInt(0)
		margin.Div(amountOut, divisor)
		amountOut.Sub(amountOut, margin)
		g.putBigInt(margin)

		currentAmount = amountOut
	}

	profit := new(big.Int).Sub(currentAmount, amountIn)
	return profit
}

// sonicLSTSafetyDivisor = 200 → 0.5% per hop for LST pools (stS, wOS).
// LST exchange rates are stable within a block, big margins kill routes.
var sonicLSTSafetyDivisor = big.NewInt(200)

// sonicSolidlyVolatileSafetyDivisor = 200 → 0.5% per hop for Solidly volatile.
var sonicSolidlyVolatileSafetyDivisor = big.NewInt(200)

// Adaptive V3/Algebra safety divisors by fee tier.
// Higher fee → wider tick spacing → more tick-crossing error → bigger margin.
var (
	sonicV3Divisor100   = big.NewInt(1000) // fee≤100 (0.01%): 0.1% margin
	sonicV3Divisor500   = big.NewInt(400)  // fee≤500 (0.05%): 0.25% margin
	sonicV3Divisor3000  = big.NewInt(200)  // fee≤3000 (0.3%): 0.5% margin
	sonicV3Divisor10000 = big.NewInt(50)   // fee≤10000 (1%): 2% margin
	sonicV3DivisorHigh  = big.NewInt(20)   // fee>10000 (>1%): 5% margin
)

// getSonicV3SafetyDivisor returns adaptive safety margin for V3/Algebra pools
// based on fee tier. Higher fee tiers have wider tick spacing, making single-tick
// math less accurate and requiring larger safety margins.
func getSonicV3SafetyDivisor(fee uint32) *big.Int {
	switch {
	case fee <= 100:
		return sonicV3Divisor100
	case fee <= 500:
		return sonicV3Divisor500
	case fee <= 3000:
		return sonicV3Divisor3000
	case fee <= 10000:
		return sonicV3Divisor10000
	default:
		return sonicV3DivisorHigh
	}
}

// getSonicSafetyDivisorWithRes returns the safety margin divisor for a Sonic pool,
// using reserve data to distinguish stable vs volatile Solidly pools.
//   - LST/staked tokens (stS, wOS): 0.5% per hop (divisor 200)
//   - Solidly stable pools: 0.2% per hop (divisor 500)
//   - Solidly volatile pools: 0.5% per hop (divisor 200)
//   - V3/Algebra: adaptive by fee tier (0.1% to 5%)
//   - V2: 0.01% per hop
func getSonicSafetyDivisorWithRes(pool *OnchainPoolInfo, res *OnchainReserveData) *big.Int {
	// LST tokens — internal exchange rate drift
	if sonicStakedTokens[pool.Token0] || sonicStakedTokens[pool.Token1] {
		return sonicLSTSafetyDivisor // 0.5% per hop (divisor 200)
	}
	if pool.PoolType == 2 {
		if res != nil && res.IsStable {
			return sonicSolidlyStableSafetyDivisor // 0.2% per hop (divisor 500)
		}
		return sonicSolidlyVolatileSafetyDivisor // 0.5% per hop (divisor 200)
	}
	// V3 and Algebra: adaptive margin based on fee tier
	if pool.PoolType == 1 || pool.PoolType == 3 {
		fee := pool.Fee
		if pool.PoolType == 3 && res != nil && res.DynamicFee > 0 {
			fee = uint32(res.DynamicFee)
		}
		return getSonicV3SafetyDivisor(fee)
	}
	return getSafetyDivisor(pool.PoolType)
}

// simulatePoolSwap simulates a single pool swap. Supports V2 (0), V3 (1), Solidly (2).
func (g *SonicGraph) simulatePoolSwap(
	pool *OnchainPoolInfo,
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
) *big.Int {
	var out *big.Int
	switch pool.PoolType {
	case 0: // V2 (SpookySwap, SushiSwap)
		return g.simV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 1: // V3 (SpookySwap V3, Shadow CL)
		out = g.simV3Swap(res, zeroForOne, amountIn, pool.Fee)
	case 2: // Solidly (Shadow AMM, Equalizer)
		if res.IsStable {
			return g.simSolidlyStableSwap(pool, res, zeroForOne, amountIn, pool.Fee)
		}
		return g.simV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 3: // Algebra V4 (SwapX) — same CL math as V3 with dynamic fee
		fee := pool.Fee
		if res.DynamicFee > 0 {
			fee = uint32(res.DynamicFee)
		}
		if fee == 0 {
			fee = 3000 // default 0.3%
		}
		out = g.simV3Swap(res, zeroForOne, amountIn, fee)
	default:
		return nil
	}

	// Cap V3/Algebra output by actual token balance in the pool.
	// Virtual reserves from sqrtPriceX96 * liquidity can vastly overestimate
	// available tokens when liquidity is concentrated in a narrow tick range.
	if out != nil && out.Sign() > 0 {
		var actualBal, virtualRes *big.Int
		if zeroForOne {
			actualBal = res.ActualBalance1 // output is token1
			virtualRes = res.Reserve1
		} else {
			actualBal = res.ActualBalance0 // output is token0
			virtualRes = res.Reserve0
		}
		if actualBal != nil && actualBal.Sign() > 0 {
			// If virtual reserves > 10x actual balance, the liquidity is ultra-concentrated
			// and single-tick V3 math is wildly inaccurate. Skip such pools entirely —
			// the V2 approximation breaks down when most virtual liquidity extends
			// far beyond the actual token positions.
			if virtualRes != nil && virtualRes.Sign() > 0 {
				tenXBal := new(big.Int).Mul(actualBal, big.NewInt(10))
				if virtualRes.Cmp(tenXBal) > 0 {
					return nil // virtual reserves >> actual balance → unreliable simulation
				}
			}

			// Cap at 80% of actual balance: extracting near-100% of a CL pool's
			// tokens is practically impossible (requires infinite price movement).
			maxExtractable := new(big.Int).Mul(actualBal, big.NewInt(80))
			maxExtractable.Div(maxExtractable, big.NewInt(100))
			if out.Cmp(maxExtractable) > 0 {
				out = maxExtractable
			}
		}

		// Conservative safety margin for V3/Algebra: reduce output by 5%.
		// Without tick bitmap, single-tick sim assumes uniform liquidity within
		// the current tick — real swaps crossing tick boundaries get less.
		// Better to underestimate (miss marginal opps) than overestimate (phantom reverts).
		out.Mul(out, big.NewInt(95))
		out.Div(out, big.NewInt(100))
	}
	return out
}

// simV2Swap simulates a Uniswap V2 style swap (constant product).
func (g *SonicGraph) simV2Swap(
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
) *big.Int {
	reserveIn, reserveOut := g.directionalReserves(res, zeroForOne)
	if reserveIn == nil || reserveOut == nil || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	feeBps := int64(20) // default 0.2% (Sonic V2/Solidly standard fee)
	if fee > 0 {
		feeBps = int64(fee)
	}
	feeFactor := g.getBigInt(10000 - feeBps)
	amountInFee := g.getBigInt(0)
	amountInFee.Mul(amountIn, feeFactor)
	g.putBigInt(feeFactor)

	numerator := new(big.Int).Mul(amountInFee, reserveOut)

	denominator := g.getBigInt(0)
	denominator.Mul(reserveIn, big10000)
	denominator.Add(denominator, amountInFee)
	g.putBigInt(amountInFee)

	if denominator.Sign() <= 0 {
		g.putBigInt(denominator)
		return nil
	}

	numerator.Div(numerator, denominator)
	g.putBigInt(denominator)

	if numerator.Cmp(reserveOut) >= 0 {
		return nil // Would drain the pool
	}

	return numerator
}

// simV3Swap estimates output for V3 concentrated liquidity pools.
func (g *SonicGraph) simV3Swap(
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

	feeDenom := big.NewInt(1_000_000)
	feeNumer := new(big.Int).Sub(feeDenom, big.NewInt(int64(fee)))
	amountInAfterFee := new(big.Int).Mul(amountIn, feeNumer)
	amountInAfterFee.Div(amountInAfterFee, feeDenom)

	if amountInAfterFee.Sign() <= 0 {
		return nil
	}

	sqrtP := new(big.Int).Set(res.SqrtPriceX96)
	L := new(big.Int).Set(res.Liquidity)

	// Check if we need multi-tick simulation (>2% of tick capacity)
	// Without tick bitmap, multi-tick sim is unreliable — if amountIn uses >20%
	// of single-tick capacity, the swap will cross into unknown liquidity territory.
	useMultiTick := false
	if zeroForOne {
		capacity := new(big.Int).Mul(L, bigQ96)
		capacity.Div(capacity, sqrtP)
		threshold := new(big.Int).Div(capacity, big.NewInt(50)) // 2%
		if threshold.Sign() > 0 && amountInAfterFee.Cmp(threshold) > 0 {
			useMultiTick = true
		}
		// If input > 20% of tick capacity, skip — too much price impact without tick bitmap.
		// Without knowing next ticks' liquidity, we'd be guessing and often overestimate.
		capLimit := new(big.Int).Div(capacity, big.NewInt(5)) // 20%
		if capLimit.Sign() > 0 && amountInAfterFee.Cmp(capLimit) > 0 {
			return nil
		}
	} else {
		capacity := new(big.Int).Mul(L, sqrtP)
		capacity.Div(capacity, bigQ96)
		threshold := new(big.Int).Div(capacity, big.NewInt(50)) // 2%
		if threshold.Sign() > 0 && amountInAfterFee.Cmp(threshold) > 0 {
			useMultiTick = true
		}
		capLimit := new(big.Int).Div(capacity, big.NewInt(5)) // 20%
		if capLimit.Sign() > 0 && amountInAfterFee.Cmp(capLimit) > 0 {
			return nil
		}
	}

	if useMultiTick {
		return g.simV3SwapMultiTick(sqrtP, L, amountInAfterFee, fee, zeroForOne, bigQ96)
	}

	// Single-tick fast path
	if zeroForOne {
		amountSqrtP := new(big.Int).Mul(amountInAfterFee, sqrtP)
		amountSqrtP.Div(amountSqrtP, bigQ96)
		denom := new(big.Int).Add(L, amountSqrtP)
		if denom.Sign() <= 0 {
			return nil
		}
		// Ceiling division for newSqrtP
		numerSqrtP := new(big.Int).Mul(L, sqrtP)
		newSqrtP := new(big.Int).Add(numerSqrtP, new(big.Int).Sub(denom, big.NewInt(1)))
		newSqrtP.Div(newSqrtP, denom)

		deltaSqrtP := new(big.Int).Sub(sqrtP, newSqrtP)
		if deltaSqrtP.Sign() <= 0 {
			return nil
		}
		amountOut := new(big.Int).Mul(L, deltaSqrtP)
		amountOut.Div(amountOut, bigQ96)
		if amountOut.Sign() <= 0 {
			return nil
		}
		return amountOut
	}

	// oneForZero
	deltaSqrtP := new(big.Int).Mul(amountInAfterFee, bigQ96)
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
	numerator.Mul(numerator, bigQ96)
	amountOut := new(big.Int).Div(numerator, productSqrtP)
	if amountOut.Sign() <= 0 {
		return nil
	}
	return amountOut
}

// simV3SwapMultiTick simulates a V3 swap crossing multiple tick boundaries.
// Conservative: 35% liquidity reduction per tick crossing (no tick bitmap).
func (g *SonicGraph) simV3SwapMultiTick(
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

		// Reduce liquidity by 35% per crossing
		curSqrtP.Set(nextBoundarySqrtP)
		reduction := new(big.Int).Mul(curL, big.NewInt(35))
		reduction.Div(reduction, big.NewInt(100))
		curL.Sub(curL, reduction)
	}

	// If remaining is >20% of original input after max crossings, the pool
	// lacks enough liquidity to fill this swap reliably. Without a tick bitmap,
	// we can't know the true liquidity distribution, so return nil to avoid
	// wildly optimistic estimates (real output could be near zero).
	if remaining.Sign() > 0 {
		twentyPct := new(big.Int).Div(amountInAfterFee, big.NewInt(5))
		if remaining.Cmp(twentyPct) > 0 {
			return nil
		}
		// Small remainder: process with current (reduced) liquidity
		if curL.Sign() > 0 {
			out := v3ComputeSwapOutput(curSqrtP, curL, remaining, zeroForOne, q96)
			if out != nil && out.Sign() > 0 {
				totalOut.Add(totalOut, out)
			}
		}
	}

	if totalOut.Sign() <= 0 {
		return nil
	}
	return totalOut
}

// minSolidlyStableReserveWei is the minimum reserve for Solidly stable pools.
// Stable formula x³y+y³x=k has extreme rounding errors with tiny reserves,
// causing Go sim to diverge from on-chain K-check → 100% sim_revert.
// 1e18 = 1.0 token — below this, skip the pool.
// 0.136 token reserves still cause K-check failures due to cube root precision.
var minSolidlyStableReserveWei = new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18))

// sonicSolidlyStableSafetyDivisor = 500 → 0.2% safety margin per hop for stable pools.
// Stable arb margins are tiny (0.01-0.5%); pre-flight multicall3 re-verifies.
var sonicSolidlyStableSafetyDivisor = big.NewInt(500)

// simSolidlyStableSwap simulates a Solidly stable pool swap.
// Delegates to CalcSolidlyStableAmountOut from arbitrum_math.go.
func (g *SonicGraph) simSolidlyStableSwap(
	pool *OnchainPoolInfo,
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
) *big.Int {
	if res.Reserve0 == nil || res.Reserve1 == nil || res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
		return nil
	}

	// Skip stable pools with tiny reserves — K-check rounding errors dominate
	if res.Reserve0.Cmp(minSolidlyStableReserveWei) < 0 || res.Reserve1.Cmp(minSolidlyStableReserveWei) < 0 {
		return nil
	}

	feeBps := uint64(20) // Sonic Solidly stable default 20 bps
	if fee > 0 {
		feeBps = uint64(fee)
	}

	var decimalsIn, decimalsOut uint8
	if zeroForOne {
		decimalsIn = pool.Decimals0
		decimalsOut = pool.Decimals1
	} else {
		decimalsIn = pool.Decimals1
		decimalsOut = pool.Decimals0
	}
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
	if result.Cmp(reserveOut) >= 0 {
		return nil
	}

	return result
}

//  TERNARY SEARCH OPTIMIZATION

// ternarySearchOptimal performs multi-start ternary search over input amount.
func (g *SonicGraph) ternarySearchOptimal(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	maxAmount *big.Int,
) (*big.Int, *big.Int) {
	if maxAmount == nil || maxAmount.Sign() <= 0 {
		return nil, nil
	}

	minAmount := new(big.Int).Div(maxAmount, big.NewInt(1000))
	if minAmount.Sign() <= 0 {
		minAmount = big.NewInt(1)
	}

	// Quick check: is there any profit anywhere in the range?
	foundAnyProfit := false
	for _, frac := range []int64{10000, 1000, 100, 10, 2} {
		sample := new(big.Int).Div(maxAmount, big.NewInt(frac))
		if sample.Sign() <= 0 {
			continue
		}
		p := g.simulateRouteProfit(route, reserves, pools, sample)
		if p != nil && p.Sign() > 0 {
			foundAnyProfit = true
			break
		}
	}
	// Try absolute amounts (0.1, 1, 10 units of base token)
	if !foundAnyProfit {
		g.mu.RLock()
		dec := uint8(18)
		if d, ok := g.tokenDecimals[route.BaseToken]; ok && d > 0 {
			dec = d
		}
		g.mu.RUnlock()
		decScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(dec)), nil)
		for _, mult := range []int64{1, 10, 100} {
			sample := new(big.Int).Mul(big.NewInt(mult), new(big.Int).Div(decScale, big.NewInt(10)))
			if sample.Sign() <= 0 || sample.Cmp(maxAmount) > 0 {
				continue
			}
			p := g.simulateRouteProfit(route, reserves, pools, sample)
			if p != nil && p.Sign() > 0 {
				foundAnyProfit = true
				break
			}
		}
	}
	if !foundAnyProfit {
		g.diagQuickCheck.Add(1)
		return nil, nil
	}

	// Multi-start: 2 regions × 10 iterations
	var globalBestAmount *big.Int
	var globalBestProfit *big.Int

	const numRegions = 2
	rangeSize := new(big.Int).Sub(maxAmount, minAmount)
	regionSize := new(big.Int).Div(rangeSize, big.NewInt(numRegions))

	if regionSize.Cmp(big.NewInt(4)) < 0 {
		return g.ternarySearchRegion(route, reserves, pools, minAmount, maxAmount)
	}

	for region := 0; region < numRegions; region++ {
		regionLow := new(big.Int).Add(minAmount, new(big.Int).Mul(regionSize, big.NewInt(int64(region))))
		regionHigh := new(big.Int).Add(regionLow, regionSize)
		if region == numRegions-1 {
			regionHigh = new(big.Int).Set(maxAmount)
		}

		amt, prof := g.ternarySearchRegion(route, reserves, pools, regionLow, regionHigh)
		if amt == nil || prof == nil || prof.Sign() <= 0 {
			continue
		}
		if globalBestProfit == nil || prof.Cmp(globalBestProfit) > 0 {
			globalBestAmount = amt
			globalBestProfit = prof
		}
	}

	if globalBestProfit == nil || globalBestProfit.Sign() <= 0 {
		return nil, nil
	}
	return globalBestAmount, globalBestProfit
}

// ternarySearchRegion performs ternary search within a single [low, high] region.
func (g *SonicGraph) ternarySearchRegion(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	low *big.Int,
	high *big.Int,
) (*big.Int, *big.Int) {
	const iterations = 10

	bestAmount := new(big.Int).Set(low)
	bestProfit := g.simulateRouteProfit(route, reserves, pools, low)
	if bestProfit == nil {
		bestProfit = new(big.Int)
	}

	profitHigh := g.simulateRouteProfit(route, reserves, pools, high)
	if profitHigh != nil && profitHigh.Cmp(bestProfit) > 0 {
		bestAmount = new(big.Int).Set(high)
		bestProfit = new(big.Int).Set(profitHigh)
	}

	lo := new(big.Int).Set(low)
	hi := new(big.Int).Set(high)

	for i := 0; i < iterations; i++ {
		diff := new(big.Int).Sub(hi, lo)
		if diff.Cmp(big.NewInt(3)) < 0 {
			break
		}

		third := new(big.Int).Div(diff, big.NewInt(3))
		mid1 := new(big.Int).Add(lo, third)
		mid2 := new(big.Int).Sub(hi, third)

		profit1 := g.simulateRouteProfit(route, reserves, pools, mid1)
		profit2 := g.simulateRouteProfit(route, reserves, pools, mid2)

		p1Sign := 0
		p2Sign := 0
		if profit1 != nil {
			p1Sign = profit1.Sign()
		}
		if profit2 != nil {
			p2Sign = profit2.Sign()
		}

		if p1Sign <= 0 && p2Sign <= 0 {
			// Both unprofitable — only shrink hi to avoid skipping the optimum.
			// Shrinking both lo and hi simultaneously can jump over the profitable region.
			hi = mid2
			continue
		}

		if p1Sign > 0 && profit1.Cmp(bestProfit) > 0 {
			bestAmount = new(big.Int).Set(mid1)
			bestProfit = new(big.Int).Set(profit1)
		}
		if p2Sign > 0 && profit2.Cmp(bestProfit) > 0 {
			bestAmount = new(big.Int).Set(mid2)
			bestProfit = new(big.Int).Set(profit2)
		}

		if p1Sign <= 0 {
			lo = mid1
		} else if p2Sign <= 0 {
			hi = mid2
		} else if profit1.Cmp(profit2) < 0 {
			lo = mid1
		} else {
			hi = mid2
		}
	}

	if bestProfit.Sign() <= 0 {
		return nil, nil
	}
	return bestAmount, bestProfit
}

//  TOKEN PRICE LOOKUP

// getTokenPriceUSD returns the approximate USD price of a token on Sonic.
// All prices are derived from on-chain reserves — no hardcodes.
// Uses a per-cycle cache to avoid repeated O(N) pool scans.
func (g *SonicGraph) getTokenPriceUSD(token common.Address, sonicPriceUSD decimal.Decimal) decimal.Decimal {
	// Check per-cycle cache first
	g.priceCacheMu.RLock()
	if cached, ok := g.priceCache[token]; ok {
		g.priceCacheMu.RUnlock()
		return cached
	}
	g.priceCacheMu.RUnlock()

	price := g.computeTokenPriceUSD(token, sonicPriceUSD)

	// Hard cap: anything > $100K is garbage BFS derivation
	if price.GreaterThan(decimal.NewFromInt(100_000)) {
		price = decimal.Zero
	}
	// Per-category sanity for known tokens
	if price.IsPositive() && !sonicPriceSane(token, price) {
		price = decimal.Zero
	}

	// Store in cache
	g.priceCacheMu.Lock()
	if g.priceCache != nil {
		g.priceCache[token] = price
	}
	g.priceCacheMu.Unlock()

	return price
}

// computeTokenPriceUSD derives USD price from on-chain reserves.
// wS price comes from the sonicPriceUSD parameter (external oracle).
// All other tokens derive price from pools paired with known-price tokens.
func (g *SonicGraph) computeTokenPriceUSD(token common.Address, sonicPriceUSD decimal.Decimal) decimal.Decimal {
	// wS — seed price from external oracle (passed as parameter)
	if token == sonicWS {
		if sonicPriceUSD.IsPositive() {
			return sonicPriceUSD
		}
		return decimal.Zero
	}

	// All other tokens: derive from on-chain reserves
	if price := g.deriveTokenPriceFromReserves(token, sonicPriceUSD); price.IsPositive() {
		return price
	}

	return decimal.Zero
}

// getKnownTokenPriceUSD returns USD price for anchor tokens used in deriveTokenPriceFromReserves.
// Only wS uses the external oracle price directly. All others (USDC, WETH, etc.)
// derive their price from reserves against wS or other anchors.
// This prevents infinite recursion: deriveTokenPriceFromReserves calls getKnownTokenPriceUSD,
// which only returns the wS seed price.
func (g *SonicGraph) getKnownTokenPriceUSD(token common.Address, sonicPriceUSD decimal.Decimal) decimal.Decimal {
	if token == sonicWS && sonicPriceUSD.IsPositive() {
		return sonicPriceUSD
	}
	// Check per-cycle cache for previously derived prices
	g.priceCacheMu.RLock()
	if cached, ok := g.priceCache[token]; ok {
		g.priceCacheMu.RUnlock()
		return cached
	}
	g.priceCacheMu.RUnlock()
	return decimal.Zero
}

// BuildPriceCache pre-computes USD prices for all tokens from on-chain reserves.
// Must be called once per scan cycle BEFORE parallel route evaluation.
// Uses a two-pass approach:
//
//	Pass 1: Seed wS price, then derive prices for tokens paired with wS.
//	Pass 2: Derive prices for tokens paired with any already-priced token.
func (g *SonicGraph) BuildPriceCache(
	sonicPriceUSD decimal.Decimal,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) {
	cache := make(map[common.Address]decimal.Decimal, 256)

	// Seed: wS price from external oracle
	if sonicPriceUSD.IsPositive() {
		cache[sonicWS] = sonicPriceUSD
	}

	// Seed: stablecoins at $1.00 — these are anchors, never overwrite
	stableOne := decimal.NewFromInt(1)
	cache[sonicUSDC] = stableOne
	cache[sonicUSDT] = stableOne
	cache[sonicScUSD] = stableOne
	cache[sonicAxlUSDC] = stableOne
	cache[sonicFrxUSD] = stableOne

	// Store refs for deriveTokenPriceFromReserves
	g.evalMu.Lock()
	g.evalReserves = reserves
	g.evalPools = pools
	g.evalMu.Unlock()

	// Two-pass derivation:
	// Pass 1: derive from anchors (wS + stables) with $50 min liquidity
	// Pass 2: derive from pass-1 tokens with $50 min liquidity (catches tokens paired with WETH, SHADOW etc.)
	g.derivePricesFromPools(cache, reserves, pools)
	g.derivePricesFromPools(cache, reserves, pools) // second pass uses pass-1 results as known prices

	// Sanity sweep: remove any prices that look insane
	maxSane := decimal.NewFromInt(100_000)
	insane := 0
	for tok, p := range cache {
		if p.GreaterThan(maxSane) {
			delete(cache, tok)
			insane++
		}
	}
	if insane > 0 {
		logger.Warn("[SONIC] BuildPriceCache: removed insane prices",
			logger.Int("removed", insane),
			logger.Int("remaining", len(cache)),
		)
	}

	// Log key token prices every build (helps verify sanity)
	if g.diagPassed.Load()%20 == 0 {
		keyTokens := []struct {
			name string
			addr common.Address
		}{
			{"wS", sonicWS}, {"stS", sonicStS}, {"USDC", sonicUSDC},
			{"WETH", sonicWETH}, {"SHADOW", sonicSHADOW}, {"EQUAL", sonicEQUAL},
		}
		for _, kt := range keyTokens {
			if p, ok := cache[kt.addr]; ok {
				logger.Info("[SONIC] PriceCache",
					logger.String("token", kt.name),
					logger.String("price_usd", p.StringFixed(6)),
				)
			}
		}
		logger.Info("[SONIC] PriceCache total", logger.Int("tokens", len(cache)))
	}

	g.priceCacheMu.Lock()
	g.priceCache = cache
	g.priceCacheMu.Unlock()
}

// derivePricesFromPools scans pools WITH reserves and derives prices for tokens
// that are paired with tokens already in the cache.
// Uses highest-liquidity pool for each token to get the most reliable price.
// PERF: iterates reserves (typically ~800) not all pools (~12K), uses float64
// for intermediate math (this is price estimation for filtering, not trade execution).
func (g *SonicGraph) derivePricesFromPools(
	cache map[common.Address]decimal.Decimal,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) {
	// Track best liquidity per unknown token so we pick the deepest pool
	type bestEntry struct {
		price  float64
		liqUSD float64
	}
	best := make(map[common.Address]bestEntry, 128)

	// Pre-convert cache to float64 for fast lookup
	cacheF := make(map[common.Address]float64, len(cache))
	for addr, p := range cache {
		cacheF[addr] = p.InexactFloat64()
	}

	// Precompute float64 Q96 squared
	const fQ96 = 79228162514264337593543950336.0 // 2^96

	// Iterate reserves (small set ~800) instead of pools (large set ~12K)
	for idx, res := range reserves {
		if res == nil || !res.Success {
			continue
		}
		pool, ok := pools[idx]
		if !ok || pool == nil || !pool.Active {
			continue
		}

		// Try both directions
		for pass := 0; pass < 2; pass++ {
			var known, unknown common.Address
			var knownIs0 bool
			if pass == 0 {
				known, unknown, knownIs0 = pool.Token0, pool.Token1, true
			} else {
				known, unknown, knownIs0 = pool.Token1, pool.Token0, false
			}

			knownPriceF, hasKnown := cacheF[known]
			if !hasKnown || knownPriceF <= 0 {
				continue
			}

			// NEVER overwrite anchor tokens
			if unknown == sonicWS || sonicIsStablecoin(unknown) {
				continue
			}

			var tokenPriceF float64
			var liqF float64

			switch pool.PoolType {
			case 0, 2: // V2, Solidly
				if res.Reserve0 == nil || res.Reserve1 == nil ||
					res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
					continue
				}
				// float64 is fine for price estimation — 15 significant digits
				r0f := bigIntToFloat(res.Reserve0, pool.Decimals0)
				r1f := bigIntToFloat(res.Reserve1, pool.Decimals1)
				if r0f <= 0 || r1f <= 0 {
					continue
				}
				if knownIs0 {
					tokenPriceF = (r0f / r1f) * knownPriceF
					liqF = r0f * knownPriceF * 2
				} else {
					tokenPriceF = (r1f / r0f) * knownPriceF
					liqF = r1f * knownPriceF * 2
				}

			case 1, 3: // V3, Algebra
				if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 ||
					res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
					continue
				}
				sqrtPF := new(big.Float).SetInt(res.SqrtPriceX96)
				sqrtPNorm, _ := new(big.Float).Quo(sqrtPF, new(big.Float).SetFloat64(fQ96)).Float64()
				priceRaw := sqrtPNorm * sqrtPNorm // token1/token0
				decDiff := int(pool.Decimals0) - int(pool.Decimals1)
				priceAdj := priceRaw * math.Pow10(decDiff)
				if priceAdj <= 0 {
					continue
				}
				if knownIs0 {
					tokenPriceF = knownPriceF / priceAdj
				} else {
					tokenPriceF = priceAdj * knownPriceF
				}
				liqF = bigIntToFloat(res.Liquidity, 18) * knownPriceF

			default:
				continue
			}

			if tokenPriceF <= 0 || tokenPriceF > 100_000 {
				continue
			}
			if liqF < 50 {
				continue
			}
			if !sonicPriceSane(unknown, decimal.NewFromFloat(tokenPriceF)) {
				continue
			}
			if prev, exists := best[unknown]; !exists || liqF > prev.liqUSD {
				best[unknown] = bestEntry{price: tokenPriceF, liqUSD: liqF}
				// Also update float cache so pass-2 can use this price
				cacheF[unknown] = tokenPriceF
			}
		}
	}

	// Write results back to decimal cache
	for addr, entry := range best {
		cache[addr] = decimal.NewFromFloat(entry.price)
	}
}

// bigIntToFloat converts a big.Int to float64 with decimal shift.
// Used only for price estimation, not for trade execution.
func bigIntToFloat(v *big.Int, decimals uint8) float64 {
	f := new(big.Float).SetInt(v)
	shift := new(big.Float).SetFloat64(math.Pow10(int(decimals)))
	result, _ := new(big.Float).Quo(f, shift).Float64()
	return result
}

// ClearPriceCache resets the per-cycle price cache.
func (g *SonicGraph) ClearPriceCache() {
	g.priceCacheMu.Lock()
	g.priceCache = nil
	g.priceCacheMu.Unlock()
}

// deriveTokenPriceFromReserves computes approximate USD price by scanning evalReserves.
func (g *SonicGraph) deriveTokenPriceFromReserves(token common.Address, sonicPriceUSD decimal.Decimal) decimal.Decimal {
	g.evalMu.RLock()
	reserves := g.evalReserves
	pools := g.evalPools
	g.evalMu.RUnlock()
	if reserves == nil || pools == nil {
		return decimal.Zero
	}

	var bestPrice decimal.Decimal
	var bestLiqUSD decimal.Decimal

	for idx, pool := range pools {
		if pool == nil {
			continue
		}
		res, ok := reserves[idx]
		if !ok || res == nil {
			continue
		}

		var knownToken common.Address
		var unknownIsToken0 bool
		if pool.Token0 == token {
			knownToken = pool.Token1
			unknownIsToken0 = true
		} else if pool.Token1 == token {
			knownToken = pool.Token0
			unknownIsToken0 = false
		} else {
			continue
		}

		knownPriceUSD := g.getKnownTokenPriceUSD(knownToken, sonicPriceUSD)
		if knownPriceUSD.IsZero() {
			continue
		}

		var tokenPriceUSD decimal.Decimal
		var liqUSD decimal.Decimal

		switch pool.PoolType {
		case 0, 2: // V2, Solidly — price from reserves ratio
			if res.Reserve0 == nil || res.Reserve1 == nil || res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
				continue
			}
			r0 := decimal.NewFromBigInt(res.Reserve0, -int32(pool.Decimals0))
			r1 := decimal.NewFromBigInt(res.Reserve1, -int32(pool.Decimals1))
			if r0.IsZero() || r1.IsZero() {
				continue
			}
			if unknownIsToken0 {
				tokenPriceUSD = r1.Div(r0).Mul(knownPriceUSD)
				liqUSD = r1.Mul(knownPriceUSD).Mul(decimal.NewFromInt(2))
			} else {
				tokenPriceUSD = r0.Div(r1).Mul(knownPriceUSD)
				liqUSD = r0.Mul(knownPriceUSD).Mul(decimal.NewFromInt(2))
			}

		case 1, 3: // V3, Algebra — price from sqrtPriceX96
			if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
				continue
			}
			if res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
				continue
			}
			sqrtP := decimal.NewFromBigInt(res.SqrtPriceX96, 0)
			q96 := decimal.NewFromBigInt(bigQ96, 0)
			sqrtPNorm := sqrtP.Div(q96)
			priceRaw := sqrtPNorm.Mul(sqrtPNorm) // token1/token0
			decDiff := int32(pool.Decimals0) - int32(pool.Decimals1)
			priceAdj := priceRaw.Mul(decimal.New(1, decDiff))
			if priceAdj.IsZero() {
				continue
			}
			// priceAdj = token1 per token0
			if unknownIsToken0 {
				tokenPriceUSD = priceAdj.Mul(knownPriceUSD) // unknown=token0, price in token1
			} else {
				tokenPriceUSD = knownPriceUSD.Div(priceAdj) // unknown=token1
			}
			// Rough liq estimate: use liquidity * sqrtP as proxy
			liqUSD = decimal.NewFromBigInt(res.Liquidity, -18).Mul(knownPriceUSD)

		default:
			continue
		}

		if tokenPriceUSD.Sign() <= 0 {
			continue
		}
		// Global cap: $100K — anything higher is garbage
		if tokenPriceUSD.GreaterThan(decimal.NewFromInt(100_000)) {
			continue
		}
		// Minimum $5,000 liquidity
		if liqUSD.LessThan(decimal.NewFromInt(5_000)) {
			continue
		}
		// Per-category sanity
		if !sonicPriceSane(token, tokenPriceUSD) {
			continue
		}
		if liqUSD.GreaterThan(bestLiqUSD) {
			bestPrice = tokenPriceUSD
			bestLiqUSD = liqUSD
		}
	}

	return bestPrice
}

//  GAS ESTIMATION (L1 — no L2 data fee)

// estimateGasCostSonic estimates gas cost in USD on Sonic.
// Sonic is an L1 with EIP-1559. Gas multiplier = 1.0x.
func (g *SonicGraph) estimateGasCostSonic(gasEstimate uint64, sonicPrice decimal.Decimal, baseFeeWei *big.Int) decimal.Decimal {
	var gasPriceWei decimal.Decimal
	if baseFeeWei != nil && baseFeeWei.Sign() > 0 {
		gasPriceWei = decimal.NewFromBigInt(baseFeeWei, 0)
	} else {
		// Sonic default gas price: ~1 gwei (very cheap chain)
		gasPriceWei = decimal.New(1, 9) // 1 gwei in wei
	}
	gasUsedDec := decimal.NewFromInt(int64(gasEstimate))
	weiPerSonic := decimal.New(1, 18)

	gasCostSonic := gasUsedDec.Mul(gasPriceWei).Div(weiPerSonic)
	gasCostUSD := gasCostSonic.Mul(sonicPrice)
	// Apply FeeM gas discount if configured (e.g., 0.90 = 90% refund → pay only 10%)
	if g.feeMGasDiscount.IsPositive() {
		gasCostUSD = gasCostUSD.Mul(decimal.NewFromInt(1).Sub(g.feeMGasDiscount))
	}
	return gasCostUSD
}

// SetFeeMGasDiscount sets the fraction of gas refunded by Sonic FeeM program.
// e.g., 0.90 means 90% refund → effective gas cost is 10% of nominal.
// Clamped to [0, 0.99] to prevent negative gas cost (which would make every route profitable).
func (g *SonicGraph) SetFeeMGasDiscount(d decimal.Decimal) {
	maxDiscount := decimal.RequireFromString("0.99")
	if d.IsNegative() {
		d = decimal.Zero
	} else if d.GreaterThan(maxDiscount) {
		d = maxDiscount
	}
	g.feeMGasDiscount = d
}

// estimateGasForRoute estimates raw gas usage based on pool types.
// Calibrated for Sonic chain (March 2026).
func (g *SonicGraph) estimateGasForRoute(steps []RouteStep, pools map[uint64]*OnchainPoolInfo) uint64 {
	var gas uint64 = 80_000 // Base: flash loan overhead + checks

	for _, step := range steps {
		pool, ok := pools[step.PoolIndex]
		if !ok {
			gas += 85_000 // fallback
			continue
		}

		switch pool.PoolType {
		case 0: // V2 (SpookySwap, SushiSwap)
			gas += 65_000
		case 1: // V3 (SpookySwap V3, Shadow CL)
			gas += 100_000
		case 2: // Solidly (Shadow AMM, Equalizer)
			gas += 70_000
		case 3: // Algebra V4 (SwapX)
			gas += 110_000
		default:
			gas += 85_000
		}
	}

	return gas
}

//  HELPERS

// directionalReserves returns (reserveIn, reserveOut) based on swap direction.
func (g *SonicGraph) directionalReserves(res *OnchainReserveData, zeroForOne bool) (*big.Int, *big.Int) {
	if res.Reserve0 == nil || res.Reserve1 == nil {
		return nil, nil
	}
	if zeroForOne {
		return res.Reserve0, res.Reserve1
	}
	return res.Reserve1, res.Reserve0
}

// cachedOppV3LiquidityOK checks that all V3/Algebra pools in a cached opportunity
// still have sufficient liquidity. Without this check, cached profitable routes
// through micro-liquidity pools (e.g. $0.28 TVL) keep returning phantom opportunities.
func (g *SonicGraph) cachedOppV3LiquidityOK(
	opp *SonicOpportunity,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) bool {
	for _, step := range opp.Steps {
		idx := step.PoolIndex.Uint64()
		pool := pools[idx]
		if pool == nil || (pool.PoolType != 1 && pool.PoolType != 3) {
			continue
		}
		res := reserves[idx]
		if res == nil || res.Liquidity == nil || res.Liquidity.Sign() <= 0 ||
			res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
			return false
		}
		// Quick actual balance check: if output token balance is tiny, skip.
		// For zeroForOne: output is token1 (ActualBalance1).
		// For !zeroForOne: output is token0 (ActualBalance0).
		var outBal *big.Int
		if step.ZeroForOne {
			outBal = res.ActualBalance1
		} else {
			outBal = res.ActualBalance0
		}
		// Skip pools where the output token has < 1000 wei of actual balance.
		// This catches pools like 4904 with $0.28 TVL.
		if outBal == nil || outBal.Cmp(big.NewInt(1000)) < 0 {
			return false
		}
	}
	return true
}

// routeLabel generates a human-readable label for a route.
func (g *SonicGraph) routeLabel(route *PrecomputedRoute) string {
	if len(route.Tokens) == 0 {
		return "<empty>"
	}
	if route.Label != "" {
		return route.Label
	}
	var b strings.Builder
	g.mu.RLock()
	b.WriteString(g.tokenSymbolSafe(route.Tokens[0]))
	for i, step := range route.Steps {
		b.WriteString("->")
		if i+1 < len(route.Tokens) {
			b.WriteString(g.tokenSymbolSafe(route.Tokens[i+1]))
		}
		b.WriteByte('(')
		fmt.Fprintf(&b, "%d", step.PoolIndex)
		b.WriteByte(')')
	}
	g.mu.RUnlock()
	return b.String()
}

// tokenSymbolSafe returns symbol for a token (caller must hold g.mu.RLock).
func (g *SonicGraph) tokenSymbolSafe(addr common.Address) string {
	if sym, ok := g.tokenSymbols[addr]; ok {
		return sym
	}
	return addr.Hex()[:10]
}

// GetRoutePoolSet returns a copy of the route pool set.
func (g *SonicGraph) GetRoutePoolSet() map[uint64]struct{} {
	return g.GetRoutePoolIndices()
}

// FindProfitableByHops evaluates routes of a specific hop range.
// Used for parallel hop-level evaluation: 2-hop, 3-hop, 4-hop concurrently.
func (g *SonicGraph) FindProfitableByHops(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	sonicPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
	v3DeadDirs map[uint64]struct{},
	startIdx, endIdx int,
	dirtyRoutes map[int]struct{},
) []*SonicOpportunity {
	return g.findProfitableInRange(
		reserves, pools, minProfitUSD, sonicPriceUSD, maxFlashUSD,
		baseFeeWei, blacklist, skipRoutes, v3DeadDirs,
		startIdx, endIdx, dirtyRoutes,
	)
}

// GetTwoHopEnd returns the index where 2-hop routes end.
func (g *SonicGraph) GetTwoHopEnd() int {
	g.routesMu.RLock()
	defer g.routesMu.RUnlock()
	return g.twoHopEnd
}

// GetThreeHopEnd returns the index where 3-hop routes end.
func (g *SonicGraph) GetThreeHopEnd() int {
	g.routesMu.RLock()
	defer g.routesMu.RUnlock()
	return g.threeHopEnd
}

// SetPools helps sync route pruning with executor's pool list.
func (g *SonicGraph) SetPools(pools []OnchainPoolInfo) {
	validIndices := make(map[uint64]struct{}, len(pools))
	for _, pool := range pools {
		validIndices[pool.Index] = struct{}{}
	}
	pruned := g.PruneRoutesWithMissingPools(validIndices)
	if pruned > 0 {
		logger.Info("[SONIC] Pruned routes with missing pools",
			logger.Int("pruned", pruned),
			logger.Int("remaining", g.GetRouteCount()),
		)
	}
}

//  V3 TICK HELPERS (reuse package-level functions from avalanche_graph.go)
//
//  v3TickSpacingFromFee, v3NextTickBoundarySqrtPrice, v3ComputeStepAmounts,
//  v3ComputeSwapOutput are all package-level functions defined in
//  avalanche_graph.go and shared across all chain graphs.
//
//  computeOptimalAmountV2TwoPool, computeOptimalAmountSimple,
//  computeMaxInputForPriceImpact — also package-level in avalanche_graph.go.
//
//  CalcSolidlyStableAmountOut — package-level in arbitrum_math.go.
//
//  getSafetyDivisor — package-level in avalanche_graph.go.
//
//  routeSignature — package-level in avalanche_onchain.go.
//
//  canonicalRouteKey — package-level in arbitrum_graph.go.
