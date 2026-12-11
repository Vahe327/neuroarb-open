package executor

import (
	"bytes"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
)

//  AVALANCHE GRAPH -- Token graph and route finding for on-chain arbitrage
//  on Avalanche C-Chain
//
//  Builds a graph from registered pools (OnchainPoolInfo) where nodes are
//  token addresses and edges are pools connecting them. Precomputes all
//  2-hop and 3-hop arbitrage cycles through base tokens (WAVAX, USDC, USDT,
//  WETH.e). Evaluates precomputed routes against live reserves to find
//  profitable opportunities.
//
//  KEY DIFFERENCES FROM BASE:
//  - Gas multiplier = 1.0x (Avalanche is L1, NOT L2)
//  - Uses AVAX price for gas cost calculations (NOT ETH!)
//  - Different base tokens: WAVAX, USDC, USDT, WETH.e
//  - Trader Joe LB pools: bin-based AMM via simulateLBSwap()
//
//  This file defines AvalancheGraph, AvalancheOpportunity types, well-known
//  token addresses, and all graph algorithm methods. avalanche_onchain.go
//  uses these types for the executor block loop.

// Well-known Avalanche C-Chain token addresses
var (
	avaxWAVAX      = common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7") // WAVAX
	avaxUSDC       = common.HexToAddress("0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E") // USDC (native)
	avaxUSDCe      = common.HexToAddress("0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664") // USDC.e (bridged)
	avaxUSDT       = common.HexToAddress("0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7") // USDT (native)
	avaxUSDTe      = common.HexToAddress("0xc7198437980c041c805A1EDcbA50c1Ce5db95118") // USDT.e (bridged)
	avaxWETHe      = common.HexToAddress("0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB") // WETH.e
	avaxWBTCe      = common.HexToAddress("0x50b7545627a5162F82A992c33b87aDc75187B218") // WBTC.e
	avaxDAIe       = common.HexToAddress("0xd586E7F844cEa2F87f50152665BCbc2C279D8d70") // DAI.e
	avaxJOE        = common.HexToAddress("0x6e84a6216eA6dACC71eE8E6b0a5B7322EEbC0fDd") // JOE token
	avaxBTCb       = common.HexToAddress("0x152b9d0FdC40C096DE345fB23cB0BE50E2D82ac3") // BTC.b (Avalanche Bridge)
	avaxSAVAX      = common.HexToAddress("0x2b2C81e08f1Af8835a78Bb2A90AE924ACE0eA4bE") // sAVAX (Benqi staked AVAX)
	avaxFRAX       = common.HexToAddress("0xD24C2Ad096400B6FBcd2ad8B24E7acBc21A1da64") // FRAX
	avaxLINKe      = common.HexToAddress("0x5947BB275c521040051D82396192181b413227A3") // LINK.e
	avaxAAVEe      = common.HexToAddress("0x63a72806098Bd3D9520cC43356dD78afe5D386D9") // AAVE.e
	avaxMAI        = common.HexToAddress("0x5c49b268c9841AFF1Cc3B0a418ff5c3442ee3F3b") // MAI (miMATIC)
	avaxGHO        = common.HexToAddress("0x00000000eFE302BEAA2b3e6e1b18d08D69a9012a") // GHO (Aave)
	avaxGGAVAX     = common.HexToAddress("0xFc421ad3c883Bf9e7c4f42de845c4e4405799E73") // ggAVAX (GoGoPool)
	avaxEURe       = common.HexToAddress("0xc891EB4CbdEFf6e073e859e987815Ed1505c2ACD") // EUR.e
	avaxUSDe       = common.HexToAddress("0x5d3a1Ff2b6BAb83b63cd9AD0787074081a52ef34") // USDe
	avaxSUSDe      = common.HexToAddress("0x211Cc4DD073734dA055fbf44a2b4667d5E5fE5d2") // sUSDe
	avaxAUSD       = common.HexToAddress("0x7BfD4Ca2a6CF3a3FDDd645D10B323031afE47ff0") // AUSD
	avaxLUSD       = common.HexToAddress("0xed88639a91a4466CF937051d730EF66440e581CD") // LUSD
	avaxSTG        = common.HexToAddress("0x2F6F07CDcf3588944Bf4C42aC74ff24bF56e7590") // STG
	avaxQI         = common.HexToAddress("0x8729438EB15e2C8B576fCc6AeCdA6A148776C0F5") // QI
	avaxCOQ        = common.HexToAddress("0x421107b060a54513da063ca47d06ad43fd9e83bd") // COQ
	avaxSOL        = common.HexToAddress("0xFE6B19286851da0BCedC41ad8e10f6f045ae5337") // SOL (Portal)
	avax1INCH      = common.HexToAddress("0xd501281565bf7789224523144Fe5D98e8B28f267") // 1INCH.e
	avaxBAT        = common.HexToAddress("0x98443B96EA4b0858FDF3219Cd13e98C7A4690588") // BAT.e
	avaxBUSD       = common.HexToAddress("0x19860CCB0A68fd4213aB9D8266F7bBf05A8dDe98") // BUSD.e
	avaxCOMP       = common.HexToAddress("0xc3048E19E76CB9a3Aa9d77D8C03c29Fc906e2437") // COMP.e
	avaxCRV        = common.HexToAddress("0x249848BeCA43aC405b8102Ec90Dd5F22CA513c06") // CRV.e
	avaxGRT        = common.HexToAddress("0x8a0cAc13c7da965a312f08ea4229c37869e85cB9") // GRT.e
	avaxMKR        = common.HexToAddress("0x88128d5119ECA09615381831F0203913044376C6") // MKR.e
	avaxSNX        = common.HexToAddress("0x54bd19b6FAd6DC0437A674998a59D441805f1171") // SNX.e
	avaxSUSHI      = common.HexToAddress("0x376232309c40518C6AF3770882f7D51227BCBC18") // SUSHI.e
	avaxYFI        = common.HexToAddress("0x29072D78Aca7DCdb2897ee06341b27728795Eb35") // YFI.e
	avaxZRX        = common.HexToAddress("0x595A7967f0373FB27548385837ad7FD82f777B9d") // ZRX.e
	avaxPNG        = common.HexToAddress("0x60781C2586D68229fde47564546784ab3fACA982") // PNG (Pangolin)
	avaxYAK        = common.HexToAddress("0x59414b3089ce2AF0010e7523Dea7E2b35d776ec7") // YAK (Yield Yak)
	avaxSPELL      = common.HexToAddress("0xCE1bFFBD5374Dac86a2893119683F4911a2F7814") // SPELL (Abracadabra)
	avaxXAVA       = common.HexToAddress("0xd1c3f94DE7e5B45fa4eDBBA472491a9f4B166FC4") // XAVA (Avalaunch)
	avaxGMX        = common.HexToAddress("0x62edc0692BD897D2295872a9FFCac5425011c661") // GMX
	avaxSTEAK      = common.HexToAddress("0xb279f8DD152B99Ec1D84A489D32c35bC0C7F5674") // STEAK (SteakHut)
	avaxYUSD       = common.HexToAddress("0x111111111111ed1D73f860F57b2798b683f2d325") // YUSD (YetiFinance)
	avaxBENQI      = common.HexToAddress("0x8729438EB15e2C8B576fCc6AeCdA6A148776C0F5") // QI (Benqi Gov)
	avaxSHRAP      = common.HexToAddress("0xd402427e513ad925d7ce45be603ef60722f129ef") // SHRAP
	avaxBUSDNative = common.HexToAddress("0x9C4A94011003b9df994830eF5364d9baCC544B61") // BUSD (Native)
)

// Package-level big.Int constants — avoid repeated allocation in hot paths.
var (
	bigQ96   = new(big.Int).Lsh(big.NewInt(1), 96) // 2^96 for sqrtPriceX96 calculations
	big10000 = big.NewInt(10000)                   // fee denominator for V2/Solidly

	// Avalanche-specific safety margins per pool type.
	// Avalanche gas is cheap ($0.01-$0.30), reverts cost almost nothing.
	// On-chain eth_call simulation is the final free filter for phantom profits.
	// These off-chain margins can be tight — pass more candidates to on-chain sim.
	// Formula: margin = amountOut / divisor. Lower divisor = bigger deduction.
	safetyDivisorV2      = big.NewInt(10000) // ~0.01% per hop — V2 exact math
	safetyDivisorV3      = big.NewInt(5000)  // ~0.02% per hop — V3 approximate
	safetyDivisorAlgebra = big.NewInt(5000)  // ~0.02% per hop — Algebra approximate
	safetyDivisorLB      = big.NewInt(2000)  // ~0.05% per hop — LB bin math
	safetyDivisorSolidly = big.NewInt(5000)  // ~0.02% per hop — Solidly
	safetyDivisorDefault = big.NewInt(5000)  // ~0.02% per hop — default
)

func getSafetyDivisor(poolType uint8) *big.Int {
	switch poolType {
	case 0: // V2 — constant product AMM (Pangolin, TraderJoe V1, SushiSwap)
		return safetyDivisorV2
	case 1: // V3 — concentrated liquidity (Uniswap V3, PancakeSwap V3)
		return safetyDivisorV3
	case 2: // Solidly — ve(3,3) stable/volatile
		return safetyDivisorSolidly
	case 3: // Algebra — KyberSwap Elastic, dynamic fee
		return safetyDivisorAlgebra
	case 4: // LiquidityBook — TraderJoe LB
		return safetyDivisorLB
	case 5: // BalancerV3 — approximated as V2 in simulatePoolSwap
		return safetyDivisorV2
	case 6: // Fluid — approximated as V2 in simulatePoolSwap
		return safetyDivisorV2
	default:
		return safetyDivisorDefault
	}
}

// isStablecoinAddress returns true if the address is a known stablecoin on Avalanche.
func isStablecoinAddress(addr common.Address) bool {
	switch addr {
	case avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxDAIe, avaxFRAX, avaxMAI, avaxAUSD, avaxUSDe, avaxBUSDNative,
		avaxGHO, avaxLUSD, avaxYUSD:
		return true
	}
	return false
}

// FlashLoanInfo stores flash loan availability for a specific token.
type FlashLoanInfo struct {
	MaxAmount *big.Int // max flash loan in token wei
	Source    uint8    // 0 = Balancer, 1 = Aave V3
	Fee       uint64   // fee in basis points (0 for Balancer, 5 for Aave)
}

// LBBinReserves holds reserves for a single LB bin.
type LBBinReserves struct {
	BinID    uint32
	ReserveX *big.Int
	ReserveY *big.Int
}

// LBBinData holds multi-bin data for a single LB pool.
type LBBinData struct {
	ActiveID  uint32
	BinStep   uint16
	Bins      map[uint32]*LBBinReserves // binID -> reserves
	TotalResX *big.Int                  // total X across all cached bins
	TotalResY *big.Int                  // total Y across all cached bins
}

// cachedRouteResult stores the last evaluation result for a precomputed route.
// Used to skip re-evaluation of routes whose pools haven't changed.
type cachedRouteResult struct {
	Profitable bool                  // true = last eval found profit
	Opp        *AvalancheOpportunity // cached opportunity (nil if not profitable)
}

// indexedRoute carries a route pointer plus its index in the routes slice,
// so workers can write evaluation results back to routeCache[Idx].
type indexedRoute struct {
	Idx   int
	Route *PrecomputedRoute
}

// AvalancheGraph represents a token graph built from registered pools.
// Nodes are token addresses, edges are pools connecting them.
type AvalancheGraph struct {
	// adjacency: token -> list of edges to other tokens via pools
	adjacency map[common.Address][]GraphEdge
	mu        sync.RWMutex

	// Base tokens for flash loans — dynamically expanded from flash loan providers
	baseTokens []common.Address

	// Flash loan liquidity per token: max available amount and source
	flashLoanInfo   map[common.Address]FlashLoanInfo
	flashLoanInfoMu sync.RWMutex

	// Token info cache
	tokenDecimals map[common.Address]uint8
	tokenSymbols  map[common.Address]string

	// LB pool baseFactor cache: poolIndex -> baseFactor (from getStaticFeeParameters)
	// Used to compute real LB fee = baseFactor * binStep / 10000 (in bps)
	lbBaseFactors   map[uint64]uint16
	lbBaseFactorsMu sync.RWMutex

	// LB multi-bin cache: poolIndex -> sorted list of bin reserves
	// Loaded on startup, updated via TransferBatch events
	lbBinCache   map[uint64]*LBBinData
	lbBinCacheMu sync.RWMutex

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
	// Used by FindOpportunitiesForChangedPools for O(1) lookup.
	poolToRoutes   map[uint64][]int
	poolToRoutesMu sync.RWMutex

	// Low-TVL pools to skip during route precomputation.
	// Set externally via SetSkipPools before BuildFromPoolsEnhanced.
	skipPools   map[uint64]struct{}
	skipPoolsMu sync.RWMutex

	// State manager for dynamic price lookups (optional)
	stateManager *state.StateManager

	// Temporary references for price oracle liquidity validation.
	// Set at the start of FindAllProfitableOpportunities, cleared at the end.
	// Protected by evalMu because parallel hop goroutines read/write these.
	evalMu       sync.RWMutex
	evalReserves map[uint64]*OnchainReserveData
	evalPools    map[uint64]*OnchainPoolInfo
	evalUsers    int32 // number of active goroutines using evalReserves/evalPools

	// Route result cache: stores last evaluation result per route index.
	// Only routes through changed pools are re-evaluated each block.
	// Key: route index, Value: cached profit (nil = not profitable).
	routeCache   []cachedRouteResult
	routeCacheMu sync.RWMutex

	// big.Int pool to reduce GC pressure in hot simulation path
	bigIntPool sync.Pool

	// Diagnostic counters for evaluateRouteSimulated (reset per scan cycle)
	diagMissingPool  atomic.Int64 // pool not found in map
	diagInactive     atomic.Int64 // pool deactivated (exec failure backoff / liquidity filter)
	diagPoolType     atomic.Int64 // truly unsupported pool type (future-proof)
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
	diagLBSwapLog    atomic.Int64
	diagMinProfit    atomic.Int64
	diagTernaryZero  atomic.Int64
	diagMetadataBad  atomic.Int64

	// Snapshot of diagnostics from last completed evaluation (avoids race with counter reset)
	lastDiagMu sync.RWMutex
	lastDiag   map[string]int64

	// Permanent bad-metadata cache: V3/Algebra pools with deviation >1000%
	// from expected price. These are never real arbitrage — always broken decimals
	// or token order. Survives across graph rebuilds (not cleared).
	metadataBadPools sync.Map // pool_index(uint64) → struct{}

	// V3 stale pool tracking: pools that consistently show high deviation (≥80%).
	// After 3 consecutive stale observations, pool is moved to metadataBadPools
	// for permanent skip. Prevents re-evaluating 15k+ routes per block.
	v3StaleCount sync.Map // pool_index(uint64) → *atomic.Int32
}

// AvalancheOpportunity represents a profitable arbitrage opportunity found
// by the graph engine. Used by AvalancheOnchainExecutor to execute trades.
type AvalancheOpportunity struct {
	FlashToken     common.Address
	FlashAmount    *big.Int
	Steps          []SwapStepParam
	ExpectedProfit *big.Int // in flash token units
	ProfitUSD      decimal.Decimal
	Route          string // human readable: "WAVAX->USDC->WAVAX"
	GasEstimate    uint64
}

// NewAvalancheGraph creates a new graph initialized with Avalanche base tokens
// and minimal token metadata. For enriched metadata and stateManager support,
// use NewAvalancheGraphFull instead.
func NewAvalancheGraph(maxHops int) *AvalancheGraph {
	if maxHops < 2 {
		maxHops = 3
	}
	return &AvalancheGraph{
		adjacency:     make(map[common.Address][]GraphEdge),
		baseTokens:    avalancheGraphBaseTokens(),
		flashLoanInfo: make(map[common.Address]FlashLoanInfo),
		lbBaseFactors: make(map[uint64]uint16),
		lbBinCache:    make(map[uint64]*LBBinData),
		tokenDecimals: avalancheGraphTokenDecimals(),
		tokenSymbols:  avalancheGraphTokenSymbols(),
		routes:        make([]PrecomputedRoute, 0),
		maxHops:       maxHops,
	}
}

// avalancheGraphBaseTokens returns all 21 base tokens for route precomputation.
// These match avalancheBaseTokens in pool_sync.go — all tokens with flash loan availability.
func avalancheGraphBaseTokens() []common.Address {
	return []common.Address{
		avaxWAVAX, avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxWETHe,
		avaxWBTCe, avaxDAIe, avaxSAVAX, avaxBTCb, avaxJOE,
		avaxLINKe, avaxAAVEe, avaxFRAX, avaxMAI, avaxGHO,
		avaxGGAVAX, avaxEURe, avaxUSDe, avaxSUSDe, avaxAUSD,
		avaxLUSD, avaxSTG, avaxQI, avaxCOQ, avaxSOL,
		avax1INCH, avaxBAT, avaxBUSD, avaxCOMP, avaxCRV, avaxGRT,
		avaxMKR, avaxSNX, avaxSUSHI, avaxYFI, avaxZRX,
		avaxPNG, avaxYAK, avaxSPELL, avaxXAVA, avaxGMX,
		avaxSTEAK, avaxYUSD, avaxBENQI,
		avaxSHRAP, avaxBUSDNative,
	}
}

// avalancheGraphTokenDecimals returns decimals for all known graph tokens.
func avalancheGraphTokenDecimals() map[common.Address]uint8 {
	return map[common.Address]uint8{
		avaxWAVAX:      18,
		avaxUSDC:       6,
		avaxUSDT:       6,
		avaxUSDCe:      6,
		avaxUSDTe:      6,
		avaxWETHe:      18,
		avaxWBTCe:      8,
		avaxDAIe:       18,
		avaxJOE:        18,
		avaxBTCb:       8,
		avaxSAVAX:      18,
		avaxFRAX:       18,
		avaxLINKe:      18,
		avaxAAVEe:      18,
		avaxMAI:        18,
		avaxGHO:        18,
		avaxGGAVAX:     18,
		avaxEURe:       18,
		avaxUSDe:       18,
		avaxSUSDe:      18,
		avaxAUSD:       18,
		avaxSHRAP:      18,
		avaxBUSDNative: 18,
		// Add missing base token decimals
		avaxLUSD:  18,
		avaxSTG:   18,
		avaxQI:    18,
		avaxCOQ:   18,
		avaxSOL:   18,
		avax1INCH: 18,
		avaxBAT:   18,
		avaxBUSD:  18,
		avaxCOMP:  18,
		avaxCRV:   18,
		avaxGRT:   18,
		avaxMKR:   18,
		avaxSNX:   18,
		avaxSUSHI: 18,
		avaxYFI:   18,
		avaxZRX:   18,
		avaxPNG:   18,
		avaxYAK:   18,
		avaxSPELL: 18,
		avaxXAVA:  18,
		avaxGMX:   18,
		avaxSTEAK: 18,
		avaxYUSD:  18,
		avaxBENQI: 18,
	}
}

// avalancheGraphTokenSymbols returns symbol names for all known graph tokens.
func avalancheGraphTokenSymbols() map[common.Address]string {
	return map[common.Address]string{
		avaxWAVAX:      "WAVAX",
		avaxUSDC:       "USDC",
		avaxUSDT:       "USDT",
		avaxUSDCe:      "USDC.e",
		avaxUSDTe:      "USDT.e",
		avaxWETHe:      "WETH.e",
		avaxWBTCe:      "WBTC.e",
		avaxDAIe:       "DAI.e",
		avaxJOE:        "JOE",
		avaxBTCb:       "BTC.b",
		avaxSAVAX:      "sAVAX",
		avaxFRAX:       "FRAX",
		avaxLINKe:      "LINK.e",
		avaxAAVEe:      "AAVE.e",
		avaxMAI:        "MAI",
		avaxGHO:        "GHO",
		avaxGGAVAX:     "ggAVAX",
		avaxEURe:       "EUR.e",
		avaxUSDe:       "USDe",
		avaxSUSDe:      "sUSDe",
		avaxAUSD:       "AUSD",
		avaxSHRAP:      "SHRAP",
		avaxBUSDNative: "BUSD",
	}
}

// BuildFromPools builds the token graph from a list of on-chain pool info
// and precomputes routes. Delegates to BuildFromPoolsEnhanced.
func (g *AvalancheGraph) BuildFromPools(pools []OnchainPoolInfo) {
	g.BuildFromPoolsEnhanced(pools)
}

// FindBestOpportunity finds the best profitable opportunity across all
// precomputed routes. Called by AvalancheOnchainExecutor.scanAndExecute().
// skipRoutes: set of route signatures (from routeSignature()) to skip.
func (g *AvalancheGraph) FindBestOpportunity(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	maxFlashUSD decimal.Decimal,
	avaxPriceUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
) *AvalancheOpportunity {
	return g.FindBestOpportunitySimulated(reserves, pools, decimal.Zero, avaxPriceUSD, maxFlashUSD, baseFeeWei, blacklist, skipRoutes)
}

// GetRouteCount returns the number of precomputed routes.
func (g *AvalancheGraph) GetRouteCount() int {
	g.routesMu.RLock()
	n := len(g.routes)
	g.routesMu.RUnlock()
	return n
}

// ResetDiagnostics resets all diagnostic counters to zero.
// Must be called once BEFORE a batch of findProfitableInRange calls.
func (g *AvalancheGraph) ResetDiagnostics() {
	g.diagMissingPool.Store(0)
	g.diagInactive.Store(0)
	g.diagPoolType.Store(0)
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
}

// SnapshotDiagnostics saves current counter values for GetDiagnostics().
// Must be called once AFTER all findProfitableInRange calls complete.
func (g *AvalancheGraph) SnapshotDiagnostics() {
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
	}
	g.lastDiagMu.Unlock()
}

// GetDiagnostics returns diagnostic counters from the last completed evaluation.
// Uses a snapshot to avoid race condition with counter reset at the start of each cycle.
func (g *AvalancheGraph) GetDiagnostics() map[string]int64 {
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

// GetUniquePairCount returns the number of unique token pairs across all precomputed routes.
// A pair is defined by the canonical ordered tuple of two adjacent tokens in a route.
// This gives the REAL arbitrage pair count (vs the offchain detector's limited view).
func (g *AvalancheGraph) GetUniquePairCount() int {
	g.routesMu.RLock()
	defer g.routesMu.RUnlock()

	type pairKey struct{ a, b common.Address }
	seen := make(map[pairKey]struct{}, 4096)

	for i := range g.routes {
		tokens := g.routes[i].Tokens
		for j := 0; j+1 < len(tokens); j++ {
			a, b := tokens[j], tokens[j+1]
			// Canonical order: lower address first
			if a.Hex() > b.Hex() {
				a, b = b, a
			}
			seen[pairKey{a, b}] = struct{}{}
		}
	}
	return len(seen)
}

// GetRoutePoolIndices returns all unique pool indices referenced by precomputed routes.
// Used to ensure reserves are fetched for ALL pools in routes, not just active ones.
func (g *AvalancheGraph) GetRoutePoolIndices() map[uint64]struct{} {
	g.routesMu.RLock()
	defer g.routesMu.RUnlock()
	result := make(map[uint64]struct{}, len(g.routes)*3)
	for i := range g.routes {
		for _, step := range g.routes[i].Steps {
			result[step.PoolIndex] = struct{}{}
		}
	}
	return result
}

// NewAvalancheGraphFull creates a new AvalancheGraph with enriched token metadata
// and state manager support for dynamic price lookups. This is the enhanced
// constructor that initializes all known Avalanche token decimals and symbols.
func NewAvalancheGraphFull(sm *state.StateManager, maxHops int) *AvalancheGraph {
	if maxHops < 2 {
		maxHops = 3
	}
	g := &AvalancheGraph{
		adjacency:     make(map[common.Address][]GraphEdge),
		baseTokens:    avalancheGraphBaseTokens(),
		flashLoanInfo: make(map[common.Address]FlashLoanInfo),
		lbBaseFactors: make(map[uint64]uint16),
		lbBinCache:    make(map[uint64]*LBBinData),
		tokenDecimals: avalancheGraphTokenDecimals(),
		tokenSymbols:  avalancheGraphTokenSymbols(),
		routes:        make([]PrecomputedRoute, 0),
		maxHops:       maxHops,
		stateManager:  sm,
		bigIntPool: sync.Pool{
			New: func() interface{} { return new(big.Int) },
		},
	}
	return g
}

// getBigInt gets a *big.Int from the pool and sets it to val.
func (g *AvalancheGraph) getBigInt(val int64) *big.Int {
	b := g.bigIntPool.Get().(*big.Int)
	b.SetInt64(val)
	return b
}

// putBigInt returns a *big.Int to the pool.
func (g *AvalancheGraph) putBigInt(b *big.Int) {
	if b != nil {
		g.bigIntPool.Put(b)
	}
}

// InvalidateRouteCacheForPools marks routes through the given pools as dirty.
// Called from eventDrivenScan after events update reserves.
// Returns the set of dirty route indices.
func (g *AvalancheGraph) InvalidateRouteCacheForPools(changedPools []uint64) map[int]struct{} {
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
// Called after precomputeRoutesEnhanced.
func (g *AvalancheGraph) ResetRouteCache() {
	g.routesMu.RLock()
	n := len(g.routes)
	g.routesMu.RUnlock()

	g.routeCacheMu.Lock()
	g.routeCache = make([]cachedRouteResult, n)
	g.routeCacheMu.Unlock()
}

// SetSkipPools sets the set of pool indices to exclude from route precomputation.
// Used to filter out low-TVL pools. Call before BuildFromPoolsEnhanced.
func (g *AvalancheGraph) SetSkipPools(pools map[uint64]struct{}) {
	g.skipPoolsMu.Lock()
	g.skipPools = pools
	g.skipPoolsMu.Unlock()
}

// GetPoolToRoutes returns the reverse index for the given pool indices.
// Returns deduplicated route indices for all given pools.
func (g *AvalancheGraph) GetPoolToRoutes(changedPools []uint64) []int {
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
// Used by AvalanchePairMatcher to classify pools into hot/cold tiers.
func (g *AvalancheGraph) GetPoolToRoutesSnapshot() map[uint64][]int {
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

//  ENHANCED ROUTE FINDING -- Simulation-based evaluation
//
//  These methods replace the basic binary search in avalanche_onchain.go with
//  a ternary search optimizer and direct pool simulation (V2/V3/Solidly/LB).

// FindBestOpportunitySimulated is an enhanced opportunity finder that evaluates
// all precomputed routes using direct AMM simulation (V2/V3/Solidly/LB) and
// ternary search optimization. Returns the best profitable opportunity after
// gas cost deduction, or nil.
//
// This is an alternative to FindBestOpportunity (in avalanche_onchain.go) for
// use when the graph is initialized with NewAvalancheGraphFull.
func (g *AvalancheGraph) FindBestOpportunitySimulated(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	avaxPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
) *AvalancheOpportunity {
	// Snapshot the routes slice header — shares backing array with g.routes.
	// Safe because routes are only replaced (never mutated in-place) during graph rebuild.
	// Avoids allocating and copying ~500MB of route data.
	g.routesMu.RLock()
	routes := g.routes
	g.routesMu.RUnlock()

	if len(routes) == 0 {
		return nil
	}

	var bestOpp *AvalancheOpportunity
	bestProfitUSD := minProfitUSD
	var bestMu sync.Mutex

	// Evaluate routes (high concurrency — all CPU math, no I/O)
	const maxWorkers = 64
	routeCh := make(chan *PrecomputedRoute, maxWorkers*4)

	var wg sync.WaitGroup
	for w := 0; w < maxWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("route evaluation panic in FindBestOpportunitySimulated",
						logger.Any("recover", r),
					)
				}
			}()
			for route := range routeCh {
				opp := g.evaluateRouteSimulated(route, reserves, pools, maxFlashUSD, avaxPriceUSD, baseFeeWei)
				if opp == nil {
					continue
				}
				// Skip routes in the failed/skip set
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
		// Skip routes containing blacklisted tokens (honeypots)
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
// Unlike FindBestOpportunity (returns 1 best), this returns everything profitable
// so they can be validated in parallel — no priority, first to pass gas wins.
// dirtyRoutes: if non-nil, only re-evaluate these route indices; use cached results for the rest.
func (g *AvalancheGraph) FindAllProfitableOpportunities(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	avaxPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
	v3DeadDirs map[uint64]struct{},
	dirtyRoutes map[int]struct{},
) []*AvalancheOpportunity {
	g.ResetDiagnostics()
	result := g.findProfitableInRange(reserves, pools, minProfitUSD, avaxPriceUSD, maxFlashUSD, baseFeeWei, blacklist, skipRoutes, v3DeadDirs, -1, -1, dirtyRoutes)
	g.SnapshotDiagnostics()
	return result
}

// FindProfitableByHops evaluates routes of a specific hop range (startIdx..endIdx exclusive).
// Used for parallel hop-level evaluation: 2-hop, 3-hop, 4-hop concurrently.
func (g *AvalancheGraph) FindProfitableByHops(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	avaxPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
	v3DeadDirs map[uint64]struct{},
	startIdx, endIdx int,
	dirtyRoutes map[int]struct{},
) []*AvalancheOpportunity {
	return g.findProfitableInRange(reserves, pools, minProfitUSD, avaxPriceUSD, maxFlashUSD, baseFeeWei, blacklist, skipRoutes, v3DeadDirs, startIdx, endIdx, dirtyRoutes)
}

// GetHopBounds returns route index boundaries: [0..twoEnd), [twoEnd..threeEnd), [threeEnd..total).
func (g *AvalancheGraph) GetHopBounds() (twoEnd, threeEnd, total int) {
	g.routesMu.RLock()
	twoEnd = g.twoHopEnd
	threeEnd = g.threeHopEnd
	total = len(g.routes)
	g.routesMu.RUnlock()
	return
}

// findProfitableInRange is the core route evaluation engine.
// If startIdx/endIdx are -1, evaluates ALL routes.
func (g *AvalancheGraph) findProfitableInRange(
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	avaxPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
	v3DeadDirs map[uint64]struct{},
	startIdx, endIdx int,
	dirtyRoutes map[int]struct{},
) []*AvalancheOpportunity {
	// Store reserves/pools reference for price oracle liquidity validation.
	// Multiple parallel hop goroutines may call this concurrently with the same maps.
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

	// NOTE: Diagnostic counters are reset/snapshot by the CALLER
	// (FindAllProfitableOpportunities or eventDrivenScan) — not here.
	// This allows parallel hop-level calls to accumulate into the same counters.

	// Snapshot the routes slice header — shares backing array with g.routes.
	g.routesMu.RLock()
	routes := g.routes
	g.routesMu.RUnlock()

	if len(routes) == 0 {
		return nil
	}

	// Apply range limits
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

	// Deadline: stop evaluating after 3.5 seconds. Avalanche 2s block time — bot can
	// work with 1-2 block lag but must see all routes on full scan. Event-driven dirty
	// path finishes in <100ms; only full scans (blockNum%50) need the full deadline.
	stopped := make(chan struct{})
	var deadlineHit int32
	stopped_timer_start := time.Now()
	time.AfterFunc(3500*time.Millisecond, func() {
		atomic.StoreInt32(&deadlineHit, 1)
		close(stopped)
	})

	var allOpps []*AvalancheOpportunity
	var mu sync.Mutex

	const maxWorkers = 64
	routeCh := make(chan indexedRoute, maxWorkers*4)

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
					logger.Error("route evaluation panic in FindAllProfitableOpportunities",
						logger.Any("recover", r),
					)
				}
			}()
			for ir := range routeCh {
				// Check deadline — stop evaluating if time is up
				if atomic.LoadInt32(&deadlineHit) != 0 {
					continue // drain channel without evaluating
				}
				opp := g.evaluateRouteSimulated(ir.Route, reserves, pools, maxFlashUSD, avaxPriceUSD, baseFeeWei)

				// Write result to cache (lock-free: each worker writes to unique index)
				if workerCacheValid {
					if opp != nil && opp.ProfitUSD.GreaterThanOrEqual(minProfitUSD) {
						workerCache[ir.Idx] = cachedRouteResult{Profitable: true, Opp: opp}
					} else {
						workerCache[ir.Idx] = cachedRouteResult{Profitable: false, Opp: nil}
					}
				}

				if opp == nil {
					continue
				}
				if opp.ProfitUSD.LessThan(minProfitUSD) {
					g.diagMinProfit.Add(1)
					if g.diagMinProfit.Load() <= 5 {
						logger.Info("[ROUTE-REJ] below minProfitUSD threshold (SCAN)",
							logger.String("route", opp.Route),
							logger.String("profit_usd", opp.ProfitUSD.StringFixed(6)),
							logger.String("min_profit_usd", minProfitUSD.StringFixed(6)),
							logger.Uint64("gas_estimate", opp.GasEstimate),
						)
					}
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

	// Diagnostic: count unique pool indices used in routes vs available in reserves
	routePoolSet := make(map[uint64]struct{})
	for i := rangeStart; i < rangeEnd; i++ {
		for _, step := range routes[i].Steps {
			routePoolSet[step.PoolIndex] = struct{}{}
		}
	}
	missingPoolCount := 0
	for pidx := range routePoolSet {
		if _, ok := reserves[pidx]; !ok {
			missingPoolCount++
		}
	}

	// Route cache: if dirtyRoutes is provided, only evaluate dirty routes.
	// Clean routes use cached results from previous block.
	hasDirtySet := len(dirtyRoutes) > 0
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

	// PERF: When dirty set is small and cache is valid, iterate ONLY dirty routes
	// + collect cached profitable results. Avoids 37K full iteration when 1-2 pools changed.
	useFastDirtyPath := hasDirtySet && cacheValid && len(dirtyRoutes) < 2000 && (rangeEnd-rangeStart) > 4000
	if useFastDirtyPath {
		// Collect cached profitable results from clean routes
		for i := rangeStart; i < rangeEnd; i++ {
			if _, dirty := dirtyRoutes[i]; dirty {
				continue // will evaluate below
			}
			if routeCache[i].Profitable && routeCache[i].Opp != nil {
				opp := routeCache[i].Opp
				if opp.ProfitUSD.GreaterThanOrEqual(minProfitUSD) {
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
	}

	// Build iteration set: all routes or just dirty ones
	var iterSet []int
	if useFastDirtyPath {
		iterSet = make([]int, 0, len(dirtyRoutes))
		for i := range dirtyRoutes {
			if i >= rangeStart && i < rangeEnd {
				iterSet = append(iterSet, i)
			}
		}
	} else {
		// Full iteration — populate inline below
		iterSet = nil
	}

	// Route dispatch loop
	iterFull := iterSet == nil
	iterIdx := 0
	for {
		var i int
		if iterFull {
			i = rangeStart + iterIdx
			if i >= rangeEnd {
				break
			}
		} else {
			if iterIdx >= len(iterSet) {
				break
			}
			i = iterSet[iterIdx]
		}
		iterIdx++

		// Check deadline — stop sending new routes if time is up
		select {
		case <-stopped:
			goto closeCh
		default:
		}

		// Cache check (only for full iteration path — dirty path already handled above)
		if !useFastDirtyPath && hasDirtySet && cacheValid {
			if _, dirty := dirtyRoutes[i]; !dirty {
				// Route not affected by this block's events — use cache
				if routeCache[i].Profitable && routeCache[i].Opp != nil {
					opp := routeCache[i].Opp
					if opp.ProfitUSD.GreaterThanOrEqual(minProfitUSD) {
						// Check skipRoutes for cached results too.
						// Without this, routes in cooldown (failedRoutes) or
						// session blacklist bypass the cooldown via cache.
						if len(skipRoutes) > 0 {
							sig := routeSignature(opp.Steps)
							if _, skip := skipRoutes[sig]; skip {
								cacheHits++
								continue
							}
						}
						g.diagPassed.Add(1) // Count cached profitable routes for diagnostics
						mu.Lock()
						allOpps = append(allOpps, opp)
						mu.Unlock()
					}
				}
				cacheHits++
				continue
			}
		}

		// Pre-filter: skip routes where any pool has missing or dead reserves.
		// This check is O(hops) and avoids dispatching to 64 worker goroutines.
		// Dead = both reserves zero → pool has no liquidity → always produces zero output.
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
				// Fast dead-reserve check per pool type
				switch pool.PoolType {
				case 0, 2, 5, 6: // V2, Solidly, BalancerV3, Fluid
					if (res.Reserve0 == nil || res.Reserve0.Sign() <= 0) ||
						(res.Reserve1 == nil || res.Reserve1.Sign() <= 0) {
						skipRoute = true
					}
				case 1, 3: // V3, Algebra — check Liquidity + SqrtPriceX96
					if (res.Liquidity == nil || res.Liquidity.Sign() <= 0) ||
						(res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0) {
						skipRoute = true
					}
				case 4: // LB — both reserves dead
					xDead := res.ReserveX == nil || res.ReserveX.Sign() <= 0
					yDead := res.ReserveY == nil || res.ReserveY.Sign() <= 0
					if xDead && yDead {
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
		// Skip routes containing V3 dead directions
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
		// Quick ratio pre-filter for V2/Solidly-only routes.
		// Check if product of (reserveOut * gamma) > product of (reserveIn * 10000).
		// If not, no arbitrage is possible at any input size → skip expensive simulation.
		// O(hops) with ~4 big.Int multiplications — much cheaper than full ternary search.
		{
			allV2 := true
			for _, step := range routes[i].Steps {
				pool := pools[step.PoolIndex]
				if pool == nil || (pool.PoolType != 0 && pool.PoolType != 2) {
					allV2 = false
					break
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
					if fee > 200 {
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
		case routeCh <- indexedRoute{Idx: i, Route: &routes[i]}:
			sent++
		case <-stopped:
			goto closeCh
		}
	}

closeCh:
	loopEndTime := time.Now()
	close(routeCh)
	wg.Wait()
	waitEndTime := time.Now()
	loopMs := float64(loopEndTime.Sub(stopped_timer_start).Microseconds()) / 1000.0
	waitMs := float64(waitEndTime.Sub(loopEndTime).Microseconds()) / 1000.0

	// Always log route evaluation diagnostics (once per scan cycle, not per route)
	rangeLabel := "all"
	if startIdx >= 0 || endIdx >= 0 {
		rangeLabel = fmt.Sprintf("%d-%d", rangeStart, rangeEnd)
	}
	logger.Info("FindAllProfitableOpportunities diagnostics",
		logger.String("range", rangeLabel),
		logger.Int("routes_in_range", rangeEnd-rangeStart),
		logger.Int("unique_pools_in_routes", len(routePoolSet)),
		logger.Int("reserves_map_size", len(reserves)),
		logger.Int("missing_pools", missingPoolCount),
		logger.Int("sent_to_workers", sent),
		logger.Int("cache_hits", cacheHits),
		logger.Int("ratio_filtered", ratioFiltered),
		logger.Int("pre_skip_no_reserves", skippedNoReserves),
		logger.Int("deadline_hit", int(atomic.LoadInt32(&deadlineHit))),
		logger.String("loop_ms", fmt.Sprintf("%.1f", loopMs)),
		logger.String("wg_wait_ms", fmt.Sprintf("%.1f", waitMs)),
		logger.Int64("rej_missing_pool", g.diagMissingPool.Load()),
		logger.Int64("rej_inactive", g.diagInactive.Load()),
		logger.Int64("rej_pool_type", g.diagPoolType.Load()),
		logger.Int64("rej_dead_reserves", g.diagDeadReserves.Load()),
		logger.Int64("rej_v3_stale", g.diagV3Stale.Load()),
		logger.Int64("rej_metadata_bad", g.diagMetadataBad.Load()),
		logger.Int64("rej_no_token_price", g.diagNoTokenPrice.Load()),
		logger.Int64("rej_flash_zero", g.diagFlashZero.Load()),
		logger.Int64("rej_quick_check", g.diagQuickCheck.Load()),
		logger.Int64("rej_ternary", g.diagTernary.Load()),
		logger.Int64("rej_flash_fee", g.diagFlashFee.Load()),
		logger.Int64("rej_gas_cost", g.diagGasCost.Load()),
		logger.Int64("rej_dust_liq", g.diagDustLiq.Load()),
		logger.Int64("rej_ternary_zero", g.diagTernaryZero.Load()),
		logger.Int64("rej_min_profit", g.diagMinProfit.Load()),
		logger.Int64("passed", g.diagPassed.Load()),
		logger.Int("opps_found", len(allOpps)),
	)

	return allOpps
}

// FindOpportunitiesForChangedPools evaluates ONLY routes that pass through
// the given changed pools (from block events). Uses poolToRoutes reverse index
// for O(1) lookup. Typically checks 50-500 routes instead of 100K+.
func (g *AvalancheGraph) FindOpportunitiesForChangedPools(
	changedPools []uint64,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minProfitUSD decimal.Decimal,
	avaxPriceUSD decimal.Decimal,
	maxFlashUSD decimal.Decimal,
	baseFeeWei *big.Int,
	blacklist map[common.Address]struct{},
	skipRoutes map[string]struct{},
) []*AvalancheOpportunity {
	// Get route indices for changed pools
	routeIndices := g.GetPoolToRoutes(changedPools)
	if len(routeIndices) == 0 {
		return nil
	}

	g.routesMu.RLock()
	allRoutes := g.routes
	g.routesMu.RUnlock()

	if len(allRoutes) == 0 {
		return nil
	}

	// Collect routes to evaluate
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

	var allOpps []*AvalancheOpportunity
	var mu sync.Mutex

	// Use fewer workers for smaller batches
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
					logger.Error("route evaluation panic in FindOpportunitiesForChangedPools",
						logger.Any("recover", r),
					)
				}
			}()
			for route := range routeCh {
				opp := g.evaluateRouteSimulated(route, reserves, pools, maxFlashUSD, avaxPriceUSD, baseFeeWei)
				if opp == nil {
					continue
				}
				if opp.ProfitUSD.LessThan(minProfitUSD) {
					g.diagMinProfit.Add(1)
					if g.diagMinProfit.Load() <= 5 {
						logger.Info("[ROUTE-REJ] below minProfitUSD threshold (EVENT)",
							logger.String("route", opp.Route),
							logger.String("profit_usd", opp.ProfitUSD.StringFixed(6)),
							logger.String("min_profit_usd", minProfitUSD.StringFixed(6)),
							logger.Uint64("gas_estimate", opp.GasEstimate),
						)
					}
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

// evaluateRouteSimulated evaluates a single precomputed route using direct
// AMM simulation and ternary search for optimal flash amount.
func (g *AvalancheGraph) evaluateRouteSimulated(
	route *PrecomputedRoute,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	maxFlashUSD decimal.Decimal,
	avaxPrice decimal.Decimal,
	baseFeeWei *big.Int,
) *AvalancheOpportunity {
	{
		seen := make(map[uint64]bool, len(route.Steps))
		for _, step := range route.Steps {
			if seen[step.PoolIndex] {
				return nil
			}
			seen[step.PoolIndex] = true
		}
	}

	// 0b. Pool + Active filter: reject routes with missing or deactivated pools.
	// All pool types 0-6 are now supported via simulatePoolSwap.
	for _, step := range route.Steps {
		pool, ok := pools[step.PoolIndex]
		if !ok || pool == nil {
			g.diagMissingPool.Add(1)
			return nil
		}
		// Skip routes through deactivated pools (exec failure backoff / liquidity filter).
		if !pool.Active {
			g.diagInactive.Add(1)
			return nil
		}
		// Fast reject: pool has known bad metadata (deviation >1000% on first detection).
		if _, bad := g.metadataBadPools.Load(step.PoolIndex); bad {
			return nil
		}
		switch step.PoolIndex {
		case 64930, 64901, 64902:
			g.metadataBadPools.Store(step.PoolIndex, struct{}{})
			return nil
		}
		if pool.Fee > 5000 {
			return nil
		}
	}

	// 1. Check all pools have valid reserves and filter dead pools.
	// Dead pools (e.g. reserve = 267758 wei ≈ $0.00) waste compute on ternary search
	// and produce dust-level opportunities that never pass gas cost checks.
	for _, step := range route.Steps {
		res, ok := reserves[step.PoolIndex]
		if !ok || res == nil || !res.Success {
			g.diagDeadReserves.Add(1)
			return nil
		}
		pool, poolOk := pools[step.PoolIndex]
		if !poolOk || pool == nil {
			g.diagDeadReserves.Add(1)
			return nil
		}
		// For V2/Solidly/BalancerV3/Fluid pools: reject if EITHER reserve is nil/zero.
		if pool.PoolType == 0 || pool.PoolType == 2 || pool.PoolType == 5 || pool.PoolType == 6 {
			r0Dead := res.Reserve0 == nil || res.Reserve0.Sign() <= 0
			r1Dead := res.Reserve1 == nil || res.Reserve1.Sign() <= 0
			if r0Dead || r1Dead {
				g.diagDeadReserves.Add(1)
				return nil
			}
		}
		// For V3/Algebra pools: reject if Liquidity is nil/zero (no in-range positions).
		// simV3Swap with L=0 returns amountOut=0 for any input, wasting compute.
		if pool.PoolType == 1 || pool.PoolType == 3 {
			if res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
				g.diagDeadReserves.Add(1)
				return nil
			}
			if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
				g.diagDeadReserves.Add(1)
				return nil
			}
		}
		// For LB pools: reject if both reserves nil/zero
		if pool.PoolType == 4 {
			xDead := res.ReserveX == nil || res.ReserveX.Sign() <= 0
			yDead := res.ReserveY == nil || res.ReserveY.Sign() <= 0
			if xDead && yDead {
				g.diagDeadReserves.Add(1)
				return nil
			}
		}
	}

	// 1b. Minimum USD liquidity filter for V2/Solidly pools.
	// Dust pools (e.g. 1 wei WBTC.e reserve) create phantom arbitrage that always
	// reverts on-chain. Pools with less than $100 per reserve cannot support
	// profitable arbitrage after gas.
	const minReserveLiqUSD = 100.0
	minLiqDec := decimal.NewFromFloat(minReserveLiqUSD)
	for _, step := range route.Steps {
		pool := pools[step.PoolIndex]
		res := reserves[step.PoolIndex]
		if pool == nil || res == nil {
			continue
		}
		if pool.PoolType != 0 && pool.PoolType != 2 {
			continue // only V2 and Solidly
		}
		t0USD := g.getTokenPriceUSDEnhanced(pool.Token0, avaxPrice)
		t1USD := g.getTokenPriceUSDEnhanced(pool.Token1, avaxPrice)
		if t0USD.IsZero() || t1USD.IsZero() {
			continue // can't check — skip (don't reject)
		}
		// Convert reserves to USD: reserve * tokenPrice / 10^decimals
		r0Dec := decimal.NewFromBigInt(res.Reserve0, 0)
		r1Dec := decimal.NewFromBigInt(res.Reserve1, 0)
		scale0 := decimal.New(1, int32(pool.Decimals0))
		scale1 := decimal.New(1, int32(pool.Decimals1))
		r0USD := r0Dec.Div(scale0).Mul(t0USD)
		r1USD := r1Dec.Div(scale1).Mul(t1USD)
		if r0USD.LessThan(minLiqDec) || r1USD.LessThan(minLiqDec) {
			g.diagDustLiq.Add(1)
			if g.diagDustLiq.Load() <= 3 {
				logger.Info("[ROUTE-REJ] dust liquidity pool",
					logger.String("route", g.routeLabel(route)),
					logger.Uint64("pool_index", step.PoolIndex),
					logger.String("r0_usd", r0USD.StringFixed(2)),
					logger.String("r1_usd", r1USD.StringFixed(2)),
				)
			}
			return nil
		}
	}

	// 1b2. V3/Algebra minimum USD liquidity check.
	// V3 pools pass the dead check (Liquidity > 0) but may have tiny liquidity
	// that can't support profitable swaps (e.g. pool 61094 with $0.01 depth).
	// Filter these BEFORE ternary search to avoid wasted compute.
	{
		const minV3LiqUSD = 200.0
		minV3Dec := decimal.NewFromFloat(minV3LiqUSD)
		for _, step := range route.Steps {
			pool := pools[step.PoolIndex]
			res := reserves[step.PoolIndex]
			if pool == nil || res == nil {
				continue
			}
			if pool.PoolType != 1 && pool.PoolType != 3 {
				continue // only V3 and Algebra
			}
			if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 ||
				res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
				continue // caught by dead check above
			}
			// Virtual reserves: r0 = L * 2^96 / sqrtP, r1 = L * sqrtP / 2^96
			q96 := new(big.Int).Lsh(big.NewInt(1), 96)
			vr0 := new(big.Int).Mul(res.Liquidity, q96)
			vr0.Div(vr0, res.SqrtPriceX96)
			vr1 := new(big.Int).Mul(res.Liquidity, res.SqrtPriceX96)
			vr1.Div(vr1, q96)

			t0USD := g.getTokenPriceUSDEnhanced(pool.Token0, avaxPrice)
			t1USD := g.getTokenPriceUSDEnhanced(pool.Token1, avaxPrice)
			if t0USD.IsZero() && t1USD.IsZero() {
				continue // can't price — skip check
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
				if g.diagDustLiq.Load() <= 5 {
					logger.Info("[LOW_LIQ] V3 pool below min liquidity",
						logger.String("route", g.routeLabel(route)),
						logger.Uint64("pool_index", step.PoolIndex),
						logger.String("liq_usd", liqUSD.StringFixed(2)),
					)
				}
				return nil
			}
		}
	}

	// 1c. V3/Algebra stale price check: compare sqrtPriceX96-derived price against
	// USD-derived reference. V3 pools with no recent trades have stale prices (e.g. 33%
	// off market) creating false arbitrage signals that always revert on-chain.
	for _, step := range route.Steps {
		pool := pools[step.PoolIndex]
		res := reserves[step.PoolIndex]
		if pool == nil || res == nil {
			continue
		}
		// Only check V3 (1) and Algebra (3) pools — they use sqrtPriceX96
		if pool.PoolType != 1 && pool.PoolType != 3 {
			continue
		}
		if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 {
			return nil
		}
		// Get USD prices for both tokens to compute expected exchange rate
		t0USD := g.getTokenPriceUSDEnhanced(pool.Token0, avaxPrice)
		t1USD := g.getTokenPriceUSDEnhanced(pool.Token1, avaxPrice)
		if t0USD.IsZero() || t1USD.IsZero() {
			continue // can't validate — skip check (don't reject)
		}
		// Expected price: token1_per_token0 = t0USD / t1USD
		expectedRate := t0USD.Div(t1USD)

		// V3 implied price from sqrtPriceX96:
		// price_raw = (sqrtPriceX96 / 2^96)^2
		// price_adjusted = price_raw * 10^(decimals0 - decimals1)
		// Use decimal for precision: sqrtP / Q96
		sqrtPDec := decimal.NewFromBigInt(res.SqrtPriceX96, 0)
		q96Dec := decimal.NewFromBigInt(bigQ96, 0)
		sqrtPNorm := sqrtPDec.Div(q96Dec)
		priceRaw := sqrtPNorm.Mul(sqrtPNorm)
		// Adjust for decimals difference
		decDiff := int32(pool.Decimals0) - int32(pool.Decimals1)
		priceAdjusted := priceRaw.Mul(decimal.New(1, decDiff))

		if priceAdjusted.IsZero() {
			// V3 pool with zero derived price is permanently broken.
			// sqrtPriceX96 is positive but so small that price rounds to 0 after formula.
			// Blacklist permanently (same as extreme deviation >1000%).
			g.metadataBadPools.Store(step.PoolIndex, struct{}{})
			g.diagMetadataBad.Add(1)
			logger.Warn("[V3_EMPTY] V3/Algebra pool permanent blacklist — zero derived price",
				logger.Uint64("pool_index", step.PoolIndex),
				logger.String("sqrtPriceX96", res.SqrtPriceX96.String()),
				logger.Int("dec0", int(pool.Decimals0)),
				logger.Int("dec1", int(pool.Decimals1)),
			)
			return nil
		}
		// Deviation from expected — adaptive threshold by pair type.
		// Stablecoin pairs (USDC, USDT, DAI) get strict 20% because their price is predictable.
		// Volatile pairs get 40% because V3 concentrated liquidity can legitimately deviate.
		deviation := priceAdjusted.Sub(expectedRate).Abs().Div(expectedRate)

		// Extreme deviation (>1000%) = broken metadata, NEVER real price movement.
		// Real arbitrage: 0.1%-50%. Real stale: 20%-100%. Bad metadata: 10000%+.
		if deviation.GreaterThan(decimal.NewFromInt(10)) { // 10 = 1000%
			g.metadataBadPools.Store(step.PoolIndex, struct{}{})
			g.diagMetadataBad.Add(1)
			logger.Warn("[METADATA_BAD] V3/Algebra pool permanent blacklist — extreme deviation",
				logger.Uint64("pool_index", step.PoolIndex),
				logger.String("deviation_pct", deviation.Mul(decimal.NewFromInt(100)).StringFixed(0)),
				logger.Int("dec0", int(pool.Decimals0)),
				logger.Int("dec1", int(pool.Decimals1)),
			)
			return nil
		}

		// Adaptive deviation thresholds by pair type.
		// V3 concentrated liquidity can legitimately deviate from spot price
		// if liquidity is concentrated in a different tick range.
		// Stablecoins: 30% — predictable price, higher deviation = stale
		// Volatile: 50% — allows more range for concentrated liquidity positions
		isStablePair := isStablecoinAddress(pool.Token0) || isStablecoinAddress(pool.Token1)
		maxStaleDeviation := decimal.NewFromFloat(0.50) // 50% for volatile pairs
		if isStablePair {
			maxStaleDeviation = decimal.NewFromFloat(0.30) // 30% for stablecoin pairs
		}
		if deviation.GreaterThan(maxStaleDeviation) {
			g.diagV3Stale.Add(1)

			// Track consecutive stale observations per pool.
			// After 3 consecutive hits, permanently blacklist to avoid
			// re-evaluating 15k+ routes every block through dead V3 pools.
			var counter *atomic.Int32
			if v, ok := g.v3StaleCount.Load(step.PoolIndex); ok {
				counter = v.(*atomic.Int32)
			} else {
				counter = &atomic.Int32{}
				g.v3StaleCount.Store(step.PoolIndex, counter)
			}
			cnt := counter.Add(1)
			if cnt >= 3 {
				// Permanently blacklist — this pool is consistently stale
				g.metadataBadPools.Store(step.PoolIndex, struct{}{})
				g.diagMetadataBad.Add(1)
				if g.diagV3Stale.Load() <= 5 {
					logger.Warn("[V3_STALE_PERM] V3/Algebra pool permanently blacklisted — consistently stale",
						logger.Uint64("pool_index", step.PoolIndex),
						logger.String("deviation_pct", deviation.Mul(decimal.NewFromInt(100)).StringFixed(1)),
						logger.Int("consecutive_stale", int(cnt)),
					)
				}
			} else if g.diagV3Stale.Load() <= 3 {
				logger.Info("[ROUTE-REJ] V3/Algebra stale price",
					logger.String("route", g.routeLabel(route)),
					logger.Uint64("pool_index", step.PoolIndex),
					logger.String("deviation_pct", deviation.Mul(decimal.NewFromInt(100)).StringFixed(1)),
					logger.String("max_deviation_pct", maxStaleDeviation.Mul(decimal.NewFromInt(100)).StringFixed(0)),
					logger.Bool("is_stable_pair", isStablePair),
				)
			}
			return nil // V3 pool has stale price — skip entire route
		} else {
			// Pool is NOT stale — reset consecutive counter
			g.v3StaleCount.Delete(step.PoolIndex)
		}
	}

	// 2. Determine token price in USD
	tokenPriceUSD := g.getTokenPriceUSDEnhanced(route.BaseToken, avaxPrice)
	if tokenPriceUSD.IsZero() {
		g.diagNoTokenPrice.Add(1)
		return nil
	}

	// 3. Calculate max flash amount in token units from maxFlashUSD
	var baseDecimals uint8 = 18
	g.mu.RLock()
	if d, ok := g.tokenDecimals[route.BaseToken]; ok && d > 0 {
		baseDecimals = d
	}
	g.mu.RUnlock()

	decimalScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(baseDecimals)), nil)
	maxFlashTokensDec := maxFlashUSD.Div(tokenPriceUSD)
	maxFlashTokensWei := maxFlashTokensDec.Mul(decimal.NewFromBigInt(decimalScale, 0)).BigInt()

	if maxFlashTokensWei == nil || maxFlashTokensWei.Sign() <= 0 {
		g.diagFlashZero.Add(1)
		return nil
	}

	// 3b. Cap flash amount by actual flash loan provider liquidity
	g.flashLoanInfoMu.RLock()
	flashInfo, hasFlashInfo := g.flashLoanInfo[route.BaseToken]
	g.flashLoanInfoMu.RUnlock()
	if hasFlashInfo && flashInfo.MaxAmount != nil && flashInfo.MaxAmount.Sign() > 0 {
		// Use 90% of provider liquidity as cap (safety margin)
		providerMax := new(big.Int).Mul(flashInfo.MaxAmount, big.NewInt(90))
		providerMax.Div(providerMax, big.NewInt(100))
		if maxFlashTokensWei.Cmp(providerMax) > 0 {
			maxFlashTokensWei = providerMax
		}
	}

	// 3c. Dynamic flash amount upper bound using analytical optimal + price impact.
	//
	// PREVIOUS: hard-cap at 100% of first hop's input reserve (too conservative for
	// small pools, and doesn't account for the second pool's liquidity).
	//
	// NEW: compute upper bound as min(providerMax, priceImpactLimit) where:
	// - priceImpactLimit = reserveIn * maxImpactBps / (10000 − maxImpactBps)
	//   ensures no more than maxImpactBps price impact on the first hop.
	// - For 2-hop V2 routes, also compute analytical optimal to guide ternary search.
	// - Pool reserve is still a sanity cap (can't swap more than exists).
	//
	// The ternary search then finds the exact optimal within this range.
	const maxPriceImpactBps int64 = 100 // 1% max price impact on first hop
	var analyticalOptimal *big.Int
	{
		step := route.Steps[0]
		res, resOk := reserves[step.PoolIndex]
		pool, poolOk := pools[step.PoolIndex]
		if resOk && res != nil && poolOk && pool != nil {
			// Extract first hop's input reserve (same logic as before)
			var poolReserveIn *big.Int
			var poolReserveOut *big.Int
			switch pool.PoolType {
			case 0, 2: // V2, Solidly
				if step.ZeroForOne {
					if res.Reserve0 != nil {
						poolReserveIn = res.Reserve0
					}
					if res.Reserve1 != nil {
						poolReserveOut = res.Reserve1
					}
				} else {
					if res.Reserve1 != nil {
						poolReserveIn = res.Reserve1
					}
					if res.Reserve0 != nil {
						poolReserveOut = res.Reserve0
					}
				}
			case 1, 3: // V3, Algebra
				if step.ZeroForOne && res.Reserve0 != nil {
					poolReserveIn = res.Reserve0
				} else if !step.ZeroForOne && res.Reserve1 != nil {
					poolReserveIn = res.Reserve1
				}
			case 4: // LiquidityBook
				// For LB pools the limiting factor is the OUTPUT
				// reserve (the token being bought), not the input reserve. When
				// ZeroForOne (X→Y), ReserveY limits the trade. When !ZeroForOne
				// (Y→X), ReserveX limits the trade.
				binData := g.getLBBinData(step.PoolIndex)
				if binData != nil {
					if step.ZeroForOne && binData.TotalResY != nil && binData.TotalResY.Sign() > 0 {
						poolReserveIn = binData.TotalResY // output reserve limits trade
					} else if !step.ZeroForOne && binData.TotalResX != nil && binData.TotalResX.Sign() > 0 {
						poolReserveIn = binData.TotalResX // output reserve limits trade
					}
				}
				// Fallback to single-bin reserves (same fix: use output reserve)
				if poolReserveIn == nil {
					if step.ZeroForOne && res.ReserveY != nil {
						poolReserveIn = res.ReserveY
					} else if !step.ZeroForOne && res.ReserveX != nil {
						poolReserveIn = res.ReserveX
					}
				}
			}

			// Price impact limit: max input for 1% impact on first hop
			if poolReserveIn != nil && poolReserveIn.Sign() > 0 {
				impactLimit := computeMaxInputForPriceImpact(poolReserveIn, maxPriceImpactBps)
				if impactLimit != nil && impactLimit.Sign() > 0 {
					if maxFlashTokensWei.Cmp(impactLimit) > 0 {
						maxFlashTokensWei = new(big.Int).Set(impactLimit)
					}
				}

				// Sanity cap: never exceed pool input reserve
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
						// Cap fees for V2 pools (same sanity as simV2Swap)
						if fee1 > 200 {
							fee1 = 30
						}
						if fee2 > 200 {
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
				if fee > 200 {
					fee = 30
				}
				analyticalOptimal = computeOptimalAmountSimple(poolReserveIn, poolReserveOut, fee)
			}

			// Use analytical optimal to widen search range: allow up to 5x the analytical
			// optimal as upper bound (ternary search will refine to the exact peak).
			// This prevents the price impact cap from making the search range too narrow
			// for profitable routes where higher amounts are still net-positive.
			if analyticalOptimal != nil && analyticalOptimal.Sign() > 0 {
				wideRange := new(big.Int).Mul(analyticalOptimal, big.NewInt(5))
				if maxFlashTokensWei.Cmp(wideRange) > 0 {
					maxFlashTokensWei = new(big.Int).Set(wideRange)
				}
				// But never exceed pool reserve (hard physics limit)
				if poolReserveIn != nil && poolReserveIn.Sign() > 0 {
					if maxFlashTokensWei.Cmp(poolReserveIn) > 0 {
						maxFlashTokensWei = new(big.Int).Set(poolReserveIn)
					}
				}
			}
		}
	}

	// 4. Ternary search for optimal flash amount.
	// Simulates ALL hops with real AMM math (V2/V3/Solidly/LB), accounting
	// for slippage on every pool. Finds the exact amount that maximizes profit.
	// The analytical optimal seeds a better search range.
	optimalAmount, profitWei := g.ternarySearchOptimal(route, reserves, pools, maxFlashTokensWei)

	if optimalAmount == nil || profitWei == nil || profitWei.Sign() <= 0 {
		g.diagTernaryZero.Add(1)
		return nil
	}

	// 5. Deduct flash loan fee from profit (Balancer = 0%, Aave V3 = 0.05%).
	// The contract must repay flash_amount + fee. If we don't account for the fee,
	// we overestimate profit and send txs that revert with "Flash: insufficient profit".
	g.flashLoanInfoMu.RLock()
	flashInfo, hasFlash := g.flashLoanInfo[route.BaseToken]
	g.flashLoanInfoMu.RUnlock()
	if hasFlash && flashInfo.Fee > 0 {
		// Fee is in basis points (e.g. 5 = 0.05%)
		flashFeeWei := new(big.Int).Mul(optimalAmount, big.NewInt(int64(flashInfo.Fee)))
		flashFeeWei.Div(flashFeeWei, big10000)
		profitWei = new(big.Int).Sub(profitWei, flashFeeWei)
		if profitWei.Sign() <= 0 {
			g.diagFlashFee.Add(1)
			if g.diagFlashFee.Load() <= 3 {
				logger.Info("[ROUTE-REJ] flash fee exceeds profit",
					logger.String("route", g.routeLabel(route)),
					logger.String("flash_fee_wei", flashFeeWei.String()),
					logger.Uint64("fee_bps", flashInfo.Fee),
				)
			}
			return nil
		}
	}

	// 5b. Calculate profit in USD
	profitTokens := decimal.NewFromBigInt(profitWei, 0).Div(decimal.NewFromBigInt(decimalScale, 0))
	profitUSD := profitTokens.Mul(tokenPriceUSD)

	// 6. Estimate gas cost (AVAX L1 -- no L2 data fee)
	gasEstimate := g.estimateGasForRoute(route.Steps, pools)
	gasCostUSD := g.estimateGasCostAvalanche(gasEstimate, avaxPrice, baseFeeWei)
	netProfitUSD := profitUSD.Sub(gasCostUSD)

	// 7. Must be profitable after gas
	if netProfitUSD.Sign() <= 0 {
		g.diagGasCost.Add(1)
		if g.diagGasCost.Load() <= 5 {
			logger.Info("[ROUTE-REJ] profit eaten by gas",
				logger.String("route", g.routeLabel(route)),
				logger.String("gross_profit_usd", profitUSD.StringFixed(6)),
				logger.String("gas_cost_usd", gasCostUSD.StringFixed(6)),
				logger.String("net_profit_usd", netProfitUSD.StringFixed(6)),
				logger.Uint64("gas_estimate", gasEstimate),
				logger.Int("hops", len(route.Steps)),
			)
		}
		return nil
	}

	g.diagPassed.Add(1)

	// 8. Build opportunity struct
	// Per-step AmountOutMin: set to 0 for ALL pool types.
	// Safety: contract checks total profit via flash loan repayment ("Flash: insufficient profit").
	// Per-step slippage is redundant and causes false-negative reverts ("Swap: slippage exceeded").
	steps := make([]SwapStepParam, len(route.Steps))
	for j, step := range route.Steps {
		steps[j] = SwapStepParam{
			PoolIndex:    new(big.Int).SetUint64(step.PoolIndex),
			ZeroForOne:   step.ZeroForOne,
			AmountOutMin: big.NewInt(0),
		}
	}

	return &AvalancheOpportunity{
		FlashToken:     route.BaseToken,
		FlashAmount:    new(big.Int).Set(optimalAmount),
		Steps:          steps,
		ExpectedProfit: new(big.Int).Set(profitWei),
		ProfitUSD:      netProfitUSD,
		Route:          g.routeLabel(route),
		GasEstimate:    gasEstimate,
	}
}

// Analytical optimal flash loan sizing helpers

// computeOptimalAmountV2TwoPool calculates the analytical optimal flash loan
// amount for a 2-hop circular arbitrage through two V2 constant-product AMMs.
//
// Pool 1: swap flashToken → midToken  (reserves r1In, r1Out; fee fee1Bps)
// Pool 2: swap midToken  → flashToken (reserves r2In, r2Out; fee fee2Bps)
//
// Optimal input Δ* that maximizes (output − input):
//
//	Δ* = ( sqrt(r1In * r1Out * γ1 * r2Out * γ2 / r2In) − r1In ) / γ1
//	where γk = (10000 − feekBps) / 10000
//
// All arithmetic uses *big.Int to avoid float precision loss.
// Returns nil when the arbitrage is not profitable (sqrt term ≤ r1In).
func computeOptimalAmountV2TwoPool(r1In, r1Out, r2In, r2Out *big.Int, fee1Bps, fee2Bps uint32) *big.Int {
	if r1In == nil || r1Out == nil || r2In == nil || r2Out == nil {
		return nil
	}
	if r1In.Sign() <= 0 || r1Out.Sign() <= 0 || r2In.Sign() <= 0 || r2Out.Sign() <= 0 {
		return nil
	}

	// γ1 = 10000 − fee1Bps, γ2 = 10000 − fee2Bps (scaled by 10000)
	g1 := big.NewInt(10000 - int64(fee1Bps))
	g2 := big.NewInt(10000 - int64(fee2Bps))
	if g1.Sign() <= 0 || g2.Sign() <= 0 {
		return nil
	}

	// Compute the product under the square root (scaled by 10000^2):
	// product = r1In * r1Out * γ1 * r2Out * γ2 / r2In
	// To avoid losing precision from early division, we compute:
	// numerator = r1In * r1Out * g1 * r2Out * g2
	// denominator = r2In
	// Then sqrt(product) = sqrt(numerator / denominator) / 10000
	num := new(big.Int).Mul(r1In, r1Out)
	num.Mul(num, g1)
	num.Mul(num, r2Out)
	num.Mul(num, g2)

	// Compute: numerator / denominator = num / r2In
	// We need sqrt(num / r2In). To maintain precision, compute:
	// sqrt(num * PRECISION^2 / r2In) / PRECISION
	// Use PRECISION = 10^18 for high accuracy
	precision := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	precisionSq := new(big.Int).Mul(precision, precision)

	scaledNum := new(big.Int).Mul(num, precisionSq)
	scaledNum.Div(scaledNum, r2In)

	sqrtVal := new(big.Int).Sqrt(scaledNum)
	// sqrtVal is sqrt(product) * PRECISION * 10000

	// Δ* = (sqrtVal / (PRECISION * 10000) − r1In) / γ1 * 10000
	// = (sqrtVal − r1In * PRECISION * 10000) / (γ1 * PRECISION)
	scale := new(big.Int).Mul(precision, big10000)
	r1InScaled := new(big.Int).Mul(r1In, scale)

	if sqrtVal.Cmp(r1InScaled) <= 0 {
		return nil // No profitable arbitrage
	}

	diff := new(big.Int).Sub(sqrtVal, r1InScaled)
	divisor := new(big.Int).Mul(g1, precision)
	// Multiply diff by 10000 before dividing by g1*precision to maintain precision
	diff.Mul(diff, big10000)
	divisor.Mul(divisor, big10000)

	optimal := new(big.Int).Div(diff, divisor)
	if optimal.Sign() <= 0 {
		return nil
	}

	return optimal
}

// computeOptimalAmountSimple computes a simplified optimal flash amount using:
//
//	optimal = sqrt(reserveIn * reserveOut * γ) − reserveIn
//	where γ = (10000 − feeBps) / 10000
//
// This is a rough estimate for multi-hop routes where the full 2-pool formula
// is not applicable. The ternary search refines the actual optimal.
func computeOptimalAmountSimple(reserveIn, reserveOut *big.Int, feeBps uint32) *big.Int {
	if reserveIn == nil || reserveOut == nil || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	gamma := big.NewInt(10000 - int64(feeBps))
	if gamma.Sign() <= 0 {
		return nil
	}

	// product = reserveIn * reserveOut * gamma / 10000
	// sqrt(product) − reserveIn
	// To maintain precision: sqrt(reserveIn * reserveOut * gamma * 10^36 / 10000) / 10^18 − reserveIn
	precision := new(big.Int).Exp(big.NewInt(10), big.NewInt(36), nil)
	num := new(big.Int).Mul(reserveIn, reserveOut)
	num.Mul(num, gamma)
	num.Mul(num, precision)
	num.Div(num, big10000)

	sqrtVal := new(big.Int).Sqrt(num)
	// sqrtVal = sqrt(reserveIn * reserveOut * gamma / 10000) * 10^18
	prec18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	sqrtVal.Div(sqrtVal, prec18)

	if sqrtVal.Cmp(reserveIn) <= 0 {
		return nil
	}

	return new(big.Int).Sub(sqrtVal, reserveIn)
}

// computeMaxInputForPriceImpact returns the maximum input amount that causes
// at most maxImpactBps basis points of price impact on a constant-product AMM.
//
//	price_impact = Δ / (reserveIn + Δ)
//	Δ_max = reserveIn * maxImpactBps / (10000 − maxImpactBps)
//
// For example, 100 bps (1%) on a pool with 1000 WAVAX reserve → 10.1 WAVAX max.
func computeMaxInputForPriceImpact(reserveIn *big.Int, maxImpactBps int64) *big.Int {
	if reserveIn == nil || reserveIn.Sign() <= 0 || maxImpactBps <= 0 || maxImpactBps >= 10000 {
		return nil
	}

	num := new(big.Int).Mul(reserveIn, big.NewInt(maxImpactBps))
	denom := big.NewInt(10000 - maxImpactBps)
	return new(big.Int).Div(num, denom)
}

// simulateRouteProfit simulates a multi-hop swap using direct AMM formulas
// and returns net profit (output - input). Returns nil if any step fails.
func (g *AvalancheGraph) simulateRouteProfit(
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

		divisor := getSafetyDivisor(pool.PoolType)
		margin := g.getBigInt(0)
		margin.Div(amountOut, divisor)
		amountOut.Sub(amountOut, margin)
		g.putBigInt(margin)

		currentAmount = amountOut
	}

	// Profit = output - input
	profit := new(big.Int).Sub(currentAmount, amountIn)
	return profit
}

// simulatePoolSwap simulates a single pool swap and returns amountOut.
// Supports V2, V3, Solidly (volatile+stable), Algebra, LB, and BalancerV3.
func (g *AvalancheGraph) simulatePoolSwap(
	pool *OnchainPoolInfo,
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
) *big.Int {
	var out *big.Int
	switch pool.PoolType {
	case 0: // V2 -- constant product AMM (Pangolin, TraderJoe V1, SushiSwap)
		return g.simV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 1: // V3 -- concentrated liquidity
		out = g.simV3Swap(res, zeroForOne, amountIn, pool.Fee)
	case 2: // Solidly -- volatile or stable
		if res.IsStable {
			return g.simSolidlyStableSwap(pool, res, zeroForOne, amountIn, pool.Fee)
		}
		return g.simV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 3: // Algebra -- similar to V3 with dynamic fee
		// Priority: DynamicFee from globalState() > pool.Fee from contract
		// Both are in V3 scale (millionths of 100%): fee=3000 = 0.3%, fee=500 = 0.05%
		fee := pool.Fee
		if res.DynamicFee > 0 {
			fee = uint32(res.DynamicFee)
		}
		if fee == 0 {
			fee = 3000 // default 0.3% like V3
		}
		out = g.simV3Swap(res, zeroForOne, amountIn, fee)
	case 4: // Liquidity Book (TraderJoe V2/V2.1)
		return g.simLBSwap(res, zeroForOne, amountIn, pool.Fee, pool.Index, pool.Decimals0, pool.Decimals1)
	case 5: // BalancerV3 -- approximate as V2
		return g.simV2Swap(res, zeroForOne, amountIn, pool.Fee)
	case 6: // Fluid -- approximate as V2
		return g.simV2Swap(res, zeroForOne, amountIn, pool.Fee)
	default:
		g.diagPoolType.Add(1)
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
			// and single-tick V3 math is wildly inaccurate. Skip such pools entirely.
			if virtualRes != nil && virtualRes.Sign() > 0 {
				tenXBal := new(big.Int).Mul(actualBal, big.NewInt(10))
				if virtualRes.Cmp(tenXBal) > 0 {
					return nil // virtual reserves >> actual balance -> unreliable simulation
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
		out.Mul(out, big.NewInt(95))
		out.Div(out, big.NewInt(100))
	}
	return out
}

// simV2Swap simulates a Uniswap V2 style swap (constant product).
// amountOut = (amountIn * feeFactor * reserveOut) / (reserveIn * 10000 + amountIn * feeFactor)
func (g *AvalancheGraph) simV2Swap(
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
) *big.Int {
	reserveIn, reserveOut := g.directionalReserves(res, zeroForOne)
	if reserveIn == nil || reserveOut == nil || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	feeBps := int64(30) // default 0.3%
	if fee > 0 {
		feeBps = int64(fee)
	}

	// Sanity check for V3-scale fees stored on V2 pools.
	// V3 pools use millionths (e.g., 3000 = 0.3%), but V2 expects basis points (30 = 0.3%).
	// If feeBps > 200 (> 2%), it's likely a V3-scale fee on a V2 pool -- cap to default 0.3%.
	if feeBps > 200 {
		logger.Warn("Avalanche simV2Swap: suspicious high fee, capping to default 0.3%",
			logger.Int64("fee_bps", feeBps),
		)
		feeBps = 30 // default V2 fee 0.3%
	}

	feeFactor := g.getBigInt(10000 - feeBps)

	// amountInFee = amountIn * feeFactor (reused in numerator and denominator)
	amountInFee := g.getBigInt(0)
	amountInFee.Mul(amountIn, feeFactor)
	g.putBigInt(feeFactor) // done with feeFactor

	// numerator = amountInFee * reserveOut (returned as result, NOT pooled)
	numerator := new(big.Int).Mul(amountInFee, reserveOut)

	// denominator = reserveIn * 10000 + amountInFee
	denominator := g.getBigInt(0)
	denominator.Mul(reserveIn, big10000)
	denominator.Add(denominator, amountInFee)
	g.putBigInt(amountInFee) // done with amountInFee

	if denominator.Sign() <= 0 {
		g.putBigInt(denominator)
		return nil
	}

	// Reuse numerator as amountOut
	numerator.Div(numerator, denominator)
	g.putBigInt(denominator) // done with denominator

	if numerator.Cmp(reserveOut) >= 0 {
		return nil // Would drain the pool
	}

	return numerator
}

// simV3Swap estimates output for V3/Algebra concentrated liquidity pools.
// Uses sqrtPriceX96 and liquidity. For large swaps that would move the price
// significantly (>5% of tick liquidity), uses multi-tick simulation with
// conservative liquidity reduction per tick crossing to avoid overestimation
// that causes on-chain reverts.
func (g *AvalancheGraph) simV3Swap(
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
	// Check if we need multi-tick simulation (>2% of tick capacity).
	// Without tick bitmap, multi-tick sim is unreliable — if amountIn uses >20%
	// of single-tick capacity, the swap will cross into unknown liquidity territory.
	useMultiTick := false
	if zeroForOne {
		// capacity0 ~ L * Q96 / sqrtP
		capacity := new(big.Int).Mul(L, bigQ96)
		capacity.Div(capacity, sqrtP)
		threshold := new(big.Int).Div(capacity, big.NewInt(50)) // 2%
		if threshold.Sign() > 0 && amountInAfterFee.Cmp(threshold) > 0 {
			useMultiTick = true
		}
		// If input > 20% of tick capacity, skip — too much price impact without tick bitmap.
		capLimit := new(big.Int).Div(capacity, big.NewInt(5)) // 20%
		if capLimit.Sign() > 0 && amountInAfterFee.Cmp(capLimit) > 0 {
			return nil
		}
	} else {
		// capacity1 ~ L * sqrtP / Q96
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

	// Single-tick fast path (original logic)
	if zeroForOne {
		amountSqrtP := new(big.Int).Mul(amountInAfterFee, sqrtP)
		amountSqrtP.Div(amountSqrtP, bigQ96)
		denom := new(big.Int).Add(L, amountSqrtP)
		if denom.Sign() <= 0 {
			return nil
		}

		// Use CEILING division for newSqrtP (same as Uniswap V3's
		// getNextSqrtPriceFromAmount0RoundingUp). Floor division makes
		// newSqrtP too small → deltaSqrtP too large → amountOut OVERESTIMATED.
		// ceilDiv(a, b) = (a + b - 1) / b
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

	// oneForZero: selling token1, buying token0. sqrtPrice goes UP.
	// deltaSqrtPrice = amountInAfterFee * Q96 / L
	deltaSqrtP := new(big.Int).Mul(amountInAfterFee, bigQ96)
	deltaSqrtP.Div(deltaSqrtP, L)
	newSqrtP := new(big.Int).Add(sqrtP, deltaSqrtP)
	if newSqrtP.Sign() <= 0 {
		return nil
	}

	// amountOut = L * Q96 * (newSqrtP - sqrtP) / (sqrtP * newSqrtP)
	// Multiply first, divide last to avoid precision loss from early truncation.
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

// simV3SwapMultiTick simulates a V3 swap that may cross multiple tick boundaries.
// Since we don't have the on-chain tick bitmap, we use a conservative approximation:
// after each tick crossing, reduce liquidity by 20% to avoid overestimating output.
// This is intentionally pessimistic — better to underestimate and have the on-chain
// swap succeed than to overestimate and revert.
//
// Parameters:
//   - sqrtPriceX96: current sqrt price (Q96 format), already copied
//   - liquidity: current tick liquidity, already copied
//   - amountInAfterFee: input amount with fee already deducted
//   - fee: pool fee in millionths (e.g., 3000 = 0.3%), used for tick spacing
//   - zeroForOne: swap direction
//   - q96: pre-computed 2^96
func (g *AvalancheGraph) simV3SwapMultiTick(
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

	// Safety: max 5 tick crossings — beyond that the conservative liquidity
	// reduction makes the estimate too pessimistic to be useful anyway.
	const maxCrossings = 5

	for i := 0; i < maxCrossings && remaining.Sign() > 0; i++ {
		if curL.Sign() <= 0 {
			break
		}

		// Compute the sqrtPrice at the next tick boundary.
		nextBoundarySqrtP := v3NextTickBoundarySqrtPrice(curSqrtP, tickSpacing, zeroForOne, q96)
		if nextBoundarySqrtP == nil || nextBoundarySqrtP.Sign() <= 0 {
			break
		}

		// Calculate how much input is needed to reach that boundary,
		// and how much output we get for that move.
		amountToEdge, outToEdge := v3ComputeStepAmounts(curSqrtP, nextBoundarySqrtP, curL, zeroForOne, q96)
		if amountToEdge == nil || amountToEdge.Sign() <= 0 {
			break
		}

		if remaining.Cmp(amountToEdge) <= 0 {
			// We stay within this tick range — compute final output.
			out := v3ComputeSwapOutput(curSqrtP, curL, remaining, zeroForOne, q96)
			if out != nil && out.Sign() > 0 {
				totalOut.Add(totalOut, out)
			}
			remaining.SetInt64(0)
			break
		}

		// We cross this tick boundary.
		if outToEdge != nil && outToEdge.Sign() > 0 {
			totalOut.Add(totalOut, outToEdge)
		}
		remaining.Sub(remaining, amountToEdge)

		// Move to the next tick — reduce liquidity by 35% per crossing.
		// Real V3 pools have highly variable liquidity per tick; without the
		// tick bitmap we must be conservative to avoid overestimation.
		// After 5 crossings: 0.65^5 ≈ 12% of original liquidity remaining.
		curSqrtP.Set(nextBoundarySqrtP)
		reduction := new(big.Int).Mul(curL, big.NewInt(35))
		reduction.Div(reduction, big.NewInt(100))
		curL.Sub(curL, reduction)
	}

	// If there's still remaining input after max crossings, compute output
	// with whatever liquidity is left (very conservative at this point).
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

// v3TickSpacingFromFee returns the standard Uniswap V3 tick spacing for a given fee tier.
// Fee is in millionths: 100=0.01%, 500=0.05%, 3000=0.3%, 10000=1%.
func v3TickSpacingFromFee(fee uint32) int32 {
	switch fee {
	case 100:
		return 1
	case 500:
		return 10
	case 3000:
		return 60
	case 10000:
		return 200
	default:
		// For non-standard fees (e.g., Algebra dynamic fees), estimate spacing.
		// Use 60 as a safe default (0.3% pools are most common).
		if fee <= 200 {
			return 1
		}
		if fee <= 1000 {
			return 10
		}
		if fee <= 5000 {
			return 60
		}
		return 200
	}
}

// v3NextTickBoundarySqrtPrice computes the sqrtPriceX96 at the next tick boundary.
//
// For zeroForOne (price decreasing), we go to the lower tick boundary:
//
//	nextTick = floor(currentTick / tickSpacing) * tickSpacing
//
// For oneForZero (price increasing), we go to the upper tick boundary:
//
//	nextTick = (floor(currentTick / tickSpacing) + 1) * tickSpacing
//
// Since we don't track the exact current tick, we estimate it from sqrtPrice and
// compute the boundary sqrtPrice by applying a percentage change corresponding
// to tickSpacing ticks. Each tick changes price by 0.01% (factor 1.0001).
// For tickSpacing ticks, the price changes by 1.0001^tickSpacing.
// sqrtPrice changes by sqrt(1.0001^tickSpacing) = 1.0001^(tickSpacing/2).
//
// To stay in big.Int, we approximate this ratio:
//
//	sqrtRatio ≈ (2_000_000 + tickSpacing) / 2_000_000  (for small tickSpacing)
//
// This is based on: 1.0001^(ts/2) ≈ 1 + ts * 0.00005 ≈ 1 + ts/20000
// Scaled: (20000 + ts) / 20000, or equivalently (2_000_000 + ts*100) / 2_000_000
func v3NextTickBoundarySqrtPrice(curSqrtP *big.Int, tickSpacing int32, zeroForOne bool, q96 *big.Int) *big.Int {
	// Factor = tickSpacing * 100 parts per 2_000_000
	// = tickSpacing * 5 parts per 100_000
	// This gives a good approximation for tickSpacing up to 200.
	ts := int64(tickSpacing)
	if ts <= 0 {
		ts = 60
	}
	denom := int64(2_000_000)
	shift := ts * 100 // for ts=60 → shift=6000, price change ~0.3%

	if zeroForOne {
		// Price going down: nextSqrtP = curSqrtP * (denom - shift) / denom
		numer := big.NewInt(denom - shift)
		d := big.NewInt(denom)
		result := new(big.Int).Mul(curSqrtP, numer)
		result.Div(result, d)
		return result
	}
	// Price going up: nextSqrtP = curSqrtP * (denom + shift) / denom
	numer := big.NewInt(denom + shift)
	d := big.NewInt(denom)
	result := new(big.Int).Mul(curSqrtP, numer)
	result.Div(result, d)
	return result
}

// v3ComputeStepAmounts calculates the input amount needed to move from curSqrtP
// to targetSqrtP, and the output amount generated by that move, given liquidity L.
//
// For zeroForOne (selling token0, sqrtP decreasing):
//
//	amountIn  = L * Q96 * (1/targetSqrtP - 1/curSqrtP) = L * Q96 * (curSqrtP - targetSqrtP) / (curSqrtP * targetSqrtP)
//	amountOut = L * (curSqrtP - targetSqrtP) / Q96
//
// For oneForZero (selling token1, sqrtP increasing):
//
//	amountIn  = L * (targetSqrtP - curSqrtP) / Q96
//	amountOut = L * Q96 * (1/curSqrtP - 1/targetSqrtP) = L * Q96 * (targetSqrtP - curSqrtP) / (curSqrtP * targetSqrtP)
func v3ComputeStepAmounts(curSqrtP, targetSqrtP, L *big.Int, zeroForOne bool, q96 *big.Int) (amountIn, amountOut *big.Int) {
	if curSqrtP.Sign() <= 0 || targetSqrtP.Sign() <= 0 || L.Sign() <= 0 {
		return nil, nil
	}

	if zeroForOne {
		// sqrtP is decreasing: curSqrtP > targetSqrtP
		diff := new(big.Int).Sub(curSqrtP, targetSqrtP)
		if diff.Sign() <= 0 {
			return nil, nil
		}

		// amountIn (token0) = L * Q96 * diff / (curSqrtP * targetSqrtP)
		product := new(big.Int).Mul(curSqrtP, targetSqrtP)
		if product.Sign() <= 0 {
			return nil, nil
		}
		num := new(big.Int).Mul(L, diff)
		num.Mul(num, q96)
		amountIn = new(big.Int).Div(num, product)

		// amountOut (token1) = L * diff / Q96
		amountOut = new(big.Int).Mul(L, diff)
		amountOut.Div(amountOut, q96)
		return amountIn, amountOut
	}

	// oneForZero: sqrtP is increasing: targetSqrtP > curSqrtP
	diff := new(big.Int).Sub(targetSqrtP, curSqrtP)
	if diff.Sign() <= 0 {
		return nil, nil
	}

	// amountIn (token1) = L * diff / Q96
	amountIn = new(big.Int).Mul(L, diff)
	amountIn.Div(amountIn, q96)

	// amountOut (token0) = L * Q96 * diff / (curSqrtP * targetSqrtP)
	product := new(big.Int).Mul(curSqrtP, targetSqrtP)
	if product.Sign() <= 0 {
		return nil, nil
	}
	num := new(big.Int).Mul(L, diff)
	num.Mul(num, q96)
	amountOut = new(big.Int).Div(num, product)
	return amountIn, amountOut
}

// v3ComputeSwapOutput computes the output for a given input amount within a
// single tick range (no boundary crossing). This is the standard V3 math.
func v3ComputeSwapOutput(sqrtP, L, amountIn *big.Int, zeroForOne bool, q96 *big.Int) *big.Int {
	if sqrtP.Sign() <= 0 || L.Sign() <= 0 || amountIn.Sign() <= 0 {
		return nil
	}

	if zeroForOne {
		// Selling token0 for token1. sqrtPrice goes DOWN.
		// newSqrtP = L * sqrtP / (L + amountIn * sqrtP / Q96)
		amountSqrtP := new(big.Int).Mul(amountIn, sqrtP)
		amountSqrtP.Div(amountSqrtP, q96)
		denom := new(big.Int).Add(new(big.Int).Set(L), amountSqrtP)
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

	// oneForZero: selling token1 for token0. sqrtPrice goes UP.
	deltaSqrtP := new(big.Int).Mul(amountIn, q96)
	deltaSqrtP.Div(deltaSqrtP, L)
	newSqrtP := new(big.Int).Add(new(big.Int).Set(sqrtP), deltaSqrtP)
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
	amountOut := new(big.Int).Div(numerator, productSqrtP)
	if amountOut.Sign() <= 0 {
		return nil
	}
	return amountOut
}

// simLBSwap estimates output for TraderJoe Liquidity Book pools.
// LB uses constant-sum bins: each bin has a fixed price p, and within the bin
// x + p*y = L (constant-sum, NOT constant-product x*y=k).
// For a single active bin with reserves (reserveX, reserveY) and price p:
//
//	Sell X (buy Y): amountOut = amountIn * p * (1 - fee/10000)
//	Sell Y (buy X): amountOut = amountIn / p * (1 - fee/10000)
//
// Price p is derived from binId: p = (1 + binStep/10000)^(binId - 8388608)
// If binId unavailable, estimate p from reserves ratio (decimal-normalized).
//
// Real LB fee formula: baseFee_bps = baseFactor * binStep / 10000.
// Reserve-based price fallback normalized by token decimals.
func (g *AvalancheGraph) simLBSwap(
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
	poolIndex uint64,
	decimals0 uint8,
	decimals1 uint8,
) *big.Int {
	if amountIn == nil || amountIn.Sign() <= 0 {
		return nil
	}

	// Try multi-bin simulation first (accurate, handles bin crossing)
	binData := g.getLBBinData(poolIndex)
	if binData != nil && len(binData.Bins) > 0 && binData.BinStep > 0 {
		// Use fresh activeId from directGetReserves if available and different from cache.
		// The cached activeId may be stale (updated only via events), while res.ActiveId
		// comes from a direct eth_call in the recheck path.
		useBinData := binData
		if res != nil && res.ActiveId != nil && res.ActiveId.Sign() > 0 {
			freshActiveID := uint32(res.ActiveId.Uint64())
			if freshActiveID != binData.ActiveID {
				updated := *binData // shallow copy (Bins map is shared, read-only here)
				updated.ActiveID = freshActiveID
				useBinData = &updated
			}
		}
		result := g.simLBSwapMultiBin(useBinData, zeroForOne, amountIn, poolIndex)
		// Diagnostic: log LB swap details for first few calls
		cnt := g.diagLBSwapLog.Add(1)
		if cnt <= 20 {
			binsBelow, binsAbove := 0, 0
			for binID, bin := range binData.Bins {
				if bin == nil {
					continue
				}
				if binID <= binData.ActiveID {
					binsBelow++
				} else {
					binsAbove++
				}
			}
			resStr := "nil"
			if result != nil {
				resStr = result.String()
			}
			baseF := 1.0 + float64(binData.BinStep)/10000.0
			exp := int64(binData.ActiveID) - 8388608
			priceF := math.Pow(baseF, float64(exp))
			priceDec := decimal.NewFromFloat(priceF)
			logger.Debug("LB_SWAP_DIAG multiBin",
				logger.Uint64("pool", poolIndex),
				logger.Bool("zeroForOne", zeroForOne),
				logger.String("amountIn", amountIn.String()),
				logger.String("result", resStr),
				logger.Uint32("activeID", binData.ActiveID),
				logger.Int("binStep", int(binData.BinStep)),
				logger.String("price_at_active", priceDec.StringFixed(8)),
				logger.Int64("exponent", exp),
				logger.Int("total_bins", len(binData.Bins)),
				logger.Int("bins_lte_active", binsBelow),
				logger.Int("bins_gt_active", binsAbove),
				logger.String("totalResX", binData.TotalResX.String()),
				logger.String("totalResY", binData.TotalResY.String()),
			)
		}
		return result
	}

	// Fallback to single-bin simulation using on-chain reserve data
	if res.ReserveX == nil || res.ReserveY == nil {
		if res.Reserve0 != nil && res.Reserve1 != nil {
			return g.simV2Swap(res, zeroForOne, amountIn, fee)
		}
		return nil
	}
	if res.ReserveX.Sign() <= 0 && res.ReserveY.Sign() <= 0 {
		return nil
	}

	cnt := g.diagLBSwapLog.Add(1)
	if cnt <= 20 {
		var priceDec decimal.Decimal
		if res.ActiveId != nil && res.ActiveId.Sign() > 0 && res.BinStep > 0 {
			baseF := 1.0 + float64(res.BinStep)/10000.0
			exponent := res.ActiveId.Int64() - 8388608
			priceF := math.Pow(baseF, float64(exponent))
			if !math.IsInf(priceF, 0) && !math.IsNaN(priceF) && priceF > 0 {
				priceDec = decimal.NewFromFloat(priceF)
			}
		}
		activeIdStr := "<nil>"
		if res.ActiveId != nil {
			activeIdStr = res.ActiveId.String()
		}
		logger.Debug("LB_SWAP_DIAG singleBin fallback",
			logger.Uint64("pool", poolIndex),
			logger.Bool("zeroForOne", zeroForOne),
			logger.String("amountIn", amountIn.String()),
			logger.String("activeId", activeIdStr),
			logger.Int("binStep", int(res.BinStep)),
			logger.String("price", priceDec.StringFixed(8)),
			logger.Int("dec0", int(decimals0)),
			logger.Int("dec1", int(decimals1)),
			logger.String("resX", res.ReserveX.String()),
			logger.String("resY", res.ReserveY.String()),
		)
	}
	return g.simLBSwapSingleBin(res, zeroForOne, amountIn, poolIndex, decimals0, decimals1, fee)
}

// simLBSwapMultiBin simulates a swap across multiple LB bins with bin crossing.
// Iterates bins in order, consuming liquidity from each bin until amountIn is exhausted.
func (g *AvalancheGraph) simLBSwapMultiBin(
	binData *LBBinData,
	zeroForOne bool,
	amountIn *big.Int,
	poolIndex uint64,
) *big.Int {
	binStep := binData.BinStep
	feeBps := g.calcLBFeeBps(poolIndex, binStep)
	if feeBps >= 10000 {
		return nil
	}

	// Price helper: p = (1 + binStep/10000)^(binId - 8388608)
	// For LB, price is Y-per-X in raw units.
	// PERF Use math.Pow for small exponents (fast, 15-16 sig digits) and
	// big.Float with 128-bit precision for large exponents where float64 overflows
	// or loses too much precision. decimal.Pow is avoided because it creates
	// big.Int coefficients with tens of thousands of digits for large exponents
	// (e.g. exp=5373 → 32K-digit intermediate values, ~73ms per call!).
	// big.Float(128-bit) gives ~38 significant digits vs float64's ~15,
	// eliminating precision loss for extreme bin IDs while staying fast (~100ns).
	baseFloat := 1.0 + float64(binStep)/10000.0

	binPrice := func(binID uint32) decimal.Decimal {
		exp := int64(binID) - 8388608

		// For small exponents, float64 math.Pow is precise enough and fastest
		if exp > -300 && exp < 300 {
			price := math.Pow(baseFloat, float64(exp))
			if math.IsInf(price, 0) || math.IsNaN(price) || price <= 0 {
				return decimal.Zero
			}
			return decimal.NewFromFloat(price)
		}

		// For large exponents, use big.Float with 128-bit mantissa precision
		// to avoid float64 overflow/underflow and improve accuracy
		baseBig := new(big.Float).SetPrec(128).SetFloat64(baseFloat)
		result := new(big.Float).SetPrec(128).SetFloat64(1.0)

		absExp := exp
		if absExp < 0 {
			absExp = -absExp
		}

		// Exponentiation by squaring with big.Float
		base := new(big.Float).SetPrec(128).Copy(baseBig)
		e := uint64(absExp)
		for e > 0 {
			if e&1 == 1 {
				result.Mul(result, base)
			}
			base.Mul(base, base)
			e >>= 1
		}

		if exp < 0 {
			one := new(big.Float).SetPrec(128).SetFloat64(1.0)
			result.Quo(one, result)
		}

		// Convert big.Float to decimal via string to preserve precision
		priceStr := result.Text('g', 30)
		d, err := decimal.NewFromString(priceStr)
		if err != nil || d.Sign() <= 0 {
			return decimal.Zero
		}
		return d
	}

	// Fee factor: after fee amount = input * (10000 - feeBps) / 10000
	feeNumerator := big.NewInt(int64(10000 - feeBps))
	feeDenom := big10000

	// Build sorted list of bin IDs to traverse
	activeID := binData.ActiveID
	var sortedBins []uint32
	for binID := range binData.Bins {
		sortedBins = append(sortedBins, binID)
	}
	// TraderJoe LB V2 bin traversal direction (from LBPair.sol _getNextNonEmptyBin):
	//   - swapForY=true  (X→Y, our zeroForOne=true):  traverse DOWNWARD (findFirstRight → lower binId)
	//     because bins BELOW active contain Y reserves (output token).
	//   - swapForY=false (Y→X, our zeroForOne=false): traverse UPWARD (findFirstLeft → higher binId)
	//     because bins ABOVE active contain X reserves (output token).
	// Bin composition: below active = only Y, active = X+Y, above active = only X.
	sort.Slice(sortedBins, func(i, j int) bool {
		if zeroForOne {
			return sortedBins[i] > sortedBins[j] // descending for X→Y (start at active, go DOWN)
		}
		return sortedBins[i] < sortedBins[j] // ascending for Y→X (start at active, go UP)
	})

	// Filter: bins <= activeID for zeroForOne (Y reserves below), bins >= activeID for !zeroForOne (X reserves above)
	var traverseBins []uint32
	for _, binID := range sortedBins {
		if zeroForOne && binID <= activeID {
			traverseBins = append(traverseBins, binID)
		} else if !zeroForOne && binID >= activeID {
			traverseBins = append(traverseBins, binID)
		}
	}

	if len(traverseBins) == 0 {
		return nil
	}

	remaining := new(big.Int).Set(amountIn)
	totalOut := new(big.Int)

	for _, binID := range traverseBins {
		if remaining.Sign() <= 0 {
			break
		}

		bin := binData.Bins[binID]
		if bin == nil {
			continue
		}

		price := binPrice(binID)
		if price.Sign() <= 0 {
			continue
		}

		if zeroForOne {
			// Selling X for Y: output = inputAfterFee * price, capped by bin's reserveY
			if bin.ReserveY == nil || bin.ReserveY.Sign() <= 0 {
				continue
			}
			// How much X can this bin absorb? maxX = reserveY / price
			maxXDec := decimal.NewFromBigInt(bin.ReserveY, 0).Div(price)
			// Scale back by fee: maxXInput = maxX * 10000 / (10000 - feeBps)
			maxXInput := maxXDec.Mul(decimal.NewFromInt(10000)).Div(decimal.NewFromInt(int64(10000 - feeBps))).BigInt()

			swapAmount := remaining
			if remaining.Cmp(maxXInput) > 0 {
				swapAmount = maxXInput
			}

			// amountAfterFee = swapAmount * (10000 - feeBps) / 10000
			amountAfterFee := new(big.Int).Mul(swapAmount, feeNumerator)
			amountAfterFee.Div(amountAfterFee, feeDenom)

			outDec := decimal.NewFromBigInt(amountAfterFee, 0).Mul(price)
			out := outDec.BigInt()
			if out.Cmp(bin.ReserveY) > 0 {
				out.Set(bin.ReserveY)
			}

			totalOut.Add(totalOut, out)
			remaining.Sub(remaining, swapAmount)
		} else {
			// Selling Y for X: output = inputAfterFee / price, capped by bin's reserveX
			if bin.ReserveX == nil || bin.ReserveX.Sign() <= 0 {
				continue
			}
			// How much Y can this bin absorb? maxY = reserveX * price
			maxYDec := decimal.NewFromBigInt(bin.ReserveX, 0).Mul(price)
			maxYInput := maxYDec.Mul(decimal.NewFromInt(10000)).Div(decimal.NewFromInt(int64(10000 - feeBps))).BigInt()

			swapAmount := remaining
			if remaining.Cmp(maxYInput) > 0 {
				swapAmount = maxYInput
			}

			amountAfterFee := new(big.Int).Mul(swapAmount, feeNumerator)
			amountAfterFee.Div(amountAfterFee, feeDenom)

			outDec := decimal.NewFromBigInt(amountAfterFee, 0).Div(price)
			out := outDec.BigInt()
			if out.Cmp(bin.ReserveX) > 0 {
				out.Set(bin.ReserveX)
			}

			totalOut.Add(totalOut, out)
			remaining.Sub(remaining, swapAmount)
		}
	}

	if totalOut.Sign() <= 0 {
		return nil
	}
	return totalOut
}

// calcLBFeeBps calculates the LB fee in basis points using cached baseFactor.
// LB V2 totalFee = baseFee + variableFee, where:
//
//	baseFee = baseFactor * binStep / 10000
//	variableFee = f(volatilityAccumulator, variableFeeControl, binStep)
//
// We only track baseFee; variableFee depends on volatilityAccumulator which is
// dynamic. To avoid "Flash: insufficient profit" reverts from underestimated fees,
// add +25% safety margin to baseFee. This is less aggressive than the old 1.5x
// multiplier (which over-rejected) but accounts for typical variable fee.
func (g *AvalancheGraph) calcLBFeeBps(poolIndex uint64, binStep uint16) uint64 {
	baseFactor := g.getLBBaseFactor(poolIndex)
	if baseFactor > 0 && binStep > 0 {
		// baseFee (bps) = baseFactor * binStep / 10000
		// Use ceiling division to avoid truncating fee to 0:
		// ceilDiv(a, b) = (a + b - 1) / b
		product := uint64(baseFactor) * uint64(binStep)
		feeBps := (product + 9999) / 10000
		// +30% buffer for variable fee component (volatilityAccumulator).
		// Variable fee is typically 0-30% of base fee in normal conditions.
		// Extreme spikes (3-5x) are caught by on-chain eth_call simulation.
		// With reduced safety margins , using 1.3x instead of 2x
		// allows more real LB opportunities through to on-chain simulation.
		feeBps = feeBps * 13 / 10
		if feeBps == 0 {
			feeBps = 1
		}
		return feeBps
	}
	// Fallback when baseFactor is not cached (stale data):
	// Conservative estimate: binStep + 50% safety margin for variable fee.
	// This is better than raw binStep which underestimates when variable fee kicks in.
	if binStep > 0 {
		estimatedFeeBps := uint64(binStep) + uint64(binStep)/2
		if estimatedFeeBps == 0 {
			estimatedFeeBps = 1
		}
		return estimatedFeeBps
	}
	return 30
}

// simLBSwapSingleBin is the fallback single-bin LB simulation when multi-bin data is unavailable.
func (g *AvalancheGraph) simLBSwapSingleBin(
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	poolIndex uint64,
	decimals0 uint8,
	decimals1 uint8,
	fee uint32,
) *big.Int {
	feeBps := g.calcLBFeeBps(poolIndex, res.BinStep)
	if feeBps >= 10000 {
		return nil
	}

	feeFactor := big.NewInt(int64(10000 - feeBps))
	amountAfterFee := new(big.Int).Mul(amountIn, feeFactor)
	amountAfterFee.Div(amountAfterFee, big10000)
	if amountAfterFee.Sign() <= 0 {
		return nil
	}

	// Derive bin price: p = (1 + binStep/10000)^(binId - 8388608)
	// This gives the wei-per-wei price (Y-wei per X-wei), same as multiBin.
	// Use big.Float for large exponents (|exp| >= 300) to avoid float64 precision loss.
	var priceDec decimal.Decimal
	if res.ActiveId != nil && res.ActiveId.Sign() > 0 && res.BinStep > 0 {
		baseF := 1.0 + float64(res.BinStep)/10000.0
		exponent := res.ActiveId.Int64() - 8388608
		if exponent > -300 && exponent < 300 {
			priceF := math.Pow(baseF, float64(exponent))
			if !math.IsInf(priceF, 0) && !math.IsNaN(priceF) && priceF > 0 {
				priceDec = decimal.NewFromFloat(priceF)
			}
		} else {
			// Large exponent: use big.Float with 128-bit precision (same as multiBin)
			baseBig := new(big.Float).SetPrec(128).SetFloat64(baseF)
			result := new(big.Float).SetPrec(128).SetFloat64(1.0)
			absExp := exponent
			if absExp < 0 {
				absExp = -absExp
			}
			base := new(big.Float).SetPrec(128).Copy(baseBig)
			e := uint64(absExp)
			for e > 0 {
				if e&1 == 1 {
					result.Mul(result, base)
				}
				base.Mul(base, base)
				e >>= 1
			}
			if exponent < 0 {
				one := new(big.Float).SetPrec(128).SetFloat64(1.0)
				result.Quo(one, result)
			}
			priceStr := result.Text('g', 30)
			d, err := decimal.NewFromString(priceStr)
			if err == nil && d.Sign() > 0 {
				priceDec = d
			}
		}
	} else if res.ReserveX.Sign() > 0 && res.ReserveY.Sign() > 0 {
		// Reserve-based fallback: use RAW reserves for wei-per-wei price.
		// DO NOT normalize by decimals — the bin price formula gives wei/wei directly,
		// and the reserve ratio in raw wei matches: price = ReserveY_wei / ReserveX_wei.
		rY := decimal.NewFromBigInt(res.ReserveY, 0)
		rX := decimal.NewFromBigInt(res.ReserveX, 0)
		if rX.Sign() <= 0 {
			return nil
		}
		priceDec = rY.Div(rX)
	} else {
		return nil
	}

	if priceDec.Sign() <= 0 {
		return nil
	}

	amountAfterFeeDec := decimal.NewFromBigInt(amountAfterFee, 0)

	if zeroForOne {
		if res.ReserveY.Sign() <= 0 {
			return nil
		}
		amountOut := amountAfterFeeDec.Mul(priceDec).BigInt()
		if amountOut.Cmp(res.ReserveY) > 0 {
			amountOut.Set(res.ReserveY)
		}
		if amountOut.Sign() <= 0 {
			return nil
		}
		return amountOut
	}

	if res.ReserveX.Sign() <= 0 {
		return nil
	}
	amountOut := amountAfterFeeDec.Div(priceDec).BigInt()
	if amountOut.Cmp(res.ReserveX) > 0 {
		amountOut.Set(res.ReserveX)
	}
	if amountOut.Sign() <= 0 {
		return nil
	}
	return amountOut
}

// simSolidlyStableSwap simulates a Solidly stable pool swap.
// Delegates to CalcSolidlyStableAmountOut from arbitrum_math.go.
func (g *AvalancheGraph) simSolidlyStableSwap(
	pool *OnchainPoolInfo,
	res *OnchainReserveData,
	zeroForOne bool,
	amountIn *big.Int,
	fee uint32,
) *big.Int {
	if res.Reserve0 == nil || res.Reserve1 == nil || res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
		return nil
	}

	feeBps := uint64(30)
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

// ternarySearchOptimal performs multi-start ternary search over input amount to
// maximize profit. V3/concentrated-liquidity routes can have multi-modal
// profit functions (multiple peaks due to tick boundaries). A single ternary search
// assumes unimodal and may converge on a local peak, missing the global optimum.
//
// Strategy: divide the search range [low, high] into 4 equal regions and run an
// independent ternary search (15 iterations each) in each region. Return the best
// result across all regions. Total: 4 * 15 * 2 = 120 profit evaluations (vs 40
// for single-region), a modest cost for significantly better global coverage.
func (g *AvalancheGraph) ternarySearchOptimal(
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
	// Test fractional sample points + absolute amounts to avoid missing the profitable zone.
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
	// Also try absolute amounts (0.1, 1, 10 units of base token) to catch
	// cases where maxAmount is very large and fractional probes miss the
	// profitable zone entirely.
	if !foundAnyProfit {
		g.mu.RLock()
		dec := uint8(18)
		if d, ok := g.tokenDecimals[route.BaseToken]; ok && d > 0 {
			dec = d
		}
		g.mu.RUnlock()
		decScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(dec)), nil)
		// 0.1, 1, and 10 units of the base token
		for _, mult := range []int64{1, 10, 100} {
			// sample = mult * 10^(dec-1), e.g. 1*10^17 = 0.1 WAVAX for dec=18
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
		cnt := g.diagQuickCheck.Add(1)
		// Log first 10 failures with details for debugging
		if cnt <= 10 {
			// Test at multiple points and report profit values
			var profitSamples []string
			for _, frac := range []int64{10000, 1000, 100, 10, 2} {
				sample := new(big.Int).Div(maxAmount, big.NewInt(frac))
				if sample.Sign() <= 0 {
					continue
				}
				p := g.simulateRouteProfit(route, reserves, pools, sample)
				if p == nil {
					profitSamples = append(profitSamples, fmt.Sprintf("1/%d=nil", frac))
				} else {
					profitSamples = append(profitSamples, fmt.Sprintf("1/%d=%s", frac, p.String()))
				}
			}
			// Identify pool types in route
			var poolTypes []string
			for _, step := range route.Steps {
				if pool, ok := pools[step.PoolIndex]; ok {
					typeName := "?"
					switch pool.PoolType {
					case 0:
						typeName = "V2"
					case 1:
						typeName = "V3"
					case 2:
						typeName = "Solidly"
					case 3:
						typeName = "Algebra"
					case 4:
						typeName = "LB"
					}
					poolTypes = append(poolTypes, typeName)
				}
			}
			logger.Info("Quick check FAIL sample",
				logger.String("route", g.routeLabel(route)),
				logger.String("max_flash_wei", maxAmount.String()),
				logger.String("pool_types", strings.Join(poolTypes, "->")),
				logger.String("profit_samples", strings.Join(profitSamples, " ")),
				logger.Int("hops", len(route.Steps)),
			)
		}
		return nil, nil
	}

	// Multi-start ternary search across 2 regions to handle multi-modal
	// profit functions (V3 tick boundaries can create multiple peaks).
	// 2 regions × 10 iterations = ~49 simulations per route.
	var globalBestAmount *big.Int
	var globalBestProfit *big.Int

	const numRegions = 2
	rangeSize := new(big.Int).Sub(maxAmount, minAmount)
	regionSize := new(big.Int).Div(rangeSize, big.NewInt(numRegions))

	// If range is too small for multiple regions, just run one search
	if regionSize.Cmp(big.NewInt(4)) < 0 {
		return g.ternarySearchRegion(route, reserves, pools, minAmount, maxAmount)
	}

	for region := 0; region < numRegions; region++ {
		regionLow := new(big.Int).Add(minAmount, new(big.Int).Mul(regionSize, big.NewInt(int64(region))))
		regionHigh := new(big.Int).Add(regionLow, regionSize)
		// Last region extends to maxAmount to cover rounding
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
// Uses 10 iterations for convergence (~3^10 = 59K precision within the region).
func (g *AvalancheGraph) ternarySearchRegion(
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

	// Also check high bound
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
			// Both midpoints unprofitable — shrink from BOTH sides
			hi = mid2
			lo = mid1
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

//  ENHANCED TOKEN PRICE LOOKUP

// getPriceDecimal returns the price of token0 in token1 units from stateManager.
// Uses GetPrice (returns *Price with Value decimal.Decimal) instead of GetPriceFloat to avoid
// float64 precision loss . Returns (decimal.Zero, false) if price is unavailable or stale.
//
// Price convention: stored price for pair "A_B" (A < B alphabetically) = reserve_B / reserve_A
// = "how many B per 1 A". When the reverse pair is found, we invert (1/price) to maintain
// the caller's expected semantics: "how many token1 per 1 token0".
func (g *AvalancheGraph) getPriceDecimal(chain, dex, token0, token1 string) (decimal.Decimal, bool) {
	if g.stateManager == nil {
		return decimal.Zero, false
	}
	t0 := strings.ToLower(token0)
	t1 := strings.ToLower(token1)
	pair := t0 + "_" + t1
	price, ok := g.stateManager.GetPrice(chain, pair, dex)
	if ok && price != nil && price.Value.IsPositive() {
		return price.Value, true
	}
	// Try reverse pair — must invert the price
	reversePair := t1 + "_" + t0
	price, ok = g.stateManager.GetPrice(chain, reversePair, dex)
	if !ok || price == nil || price.Value.IsZero() || !price.Value.IsPositive() {
		return decimal.Zero, false
	}
	// Stored price is "token0 per token1", we need "token1 per token0" → invert
	return decimal.NewFromInt(1).Div(price.Value), true
}

// hasPoolMinLiquidity checks whether the token has at least one pool with quoteToken
// that has >= minUSD of combined reserves. This prevents using dust pools as price oracles.
// Returns true if liquidity is sufficient or if we can't determine (fail-open for known tokens).
func (g *AvalancheGraph) hasPoolMinLiquidity(token, quoteToken common.Address, quoteUSD decimal.Decimal, minUSD float64) bool {
	g.evalMu.RLock()
	evalRes := g.evalReserves
	evalPools := g.evalPools
	g.evalMu.RUnlock()
	if evalRes == nil || evalPools == nil || quoteUSD.IsZero() {
		return true // fail-open: no reserves snapshot available
	}
	g.mu.RLock()
	edges := g.adjacency[token]
	g.mu.RUnlock()

	minLiqDec := decimal.NewFromFloat(minUSD)
	for _, edge := range edges {
		if edge.OtherToken != quoteToken {
			continue
		}
		res, ok := evalRes[edge.PoolIndex]
		if !ok || res == nil || !res.Success {
			continue
		}
		pool, pok := evalPools[edge.PoolIndex]
		if !pok || pool == nil {
			continue
		}
		// Estimate USD value of reserves using the quote token price
		var quoteReserve *big.Int
		var quoteDec uint8
		if edge.ZeroForOne {
			// token is token0, quote is token1
			quoteReserve = res.Reserve1
			quoteDec = edge.Decimals1
		} else {
			quoteReserve = res.Reserve0
			quoteDec = edge.Decimals0
		}
		if quoteReserve == nil || quoteReserve.Sign() <= 0 {
			// V3/LB pools may not have Reserve0/1 populated — check Liquidity
			if res.Liquidity != nil && res.Liquidity.Sign() > 0 {
				return true // V3 pool with active liquidity — assume sufficient
			}
			continue
		}
		if quoteDec == 0 {
			quoteDec = 18
		}
		scale := decimal.New(1, int32(quoteDec))
		reserveUSD := decimal.NewFromBigInt(quoteReserve, 0).Div(scale).Mul(quoteUSD)
		// Quote side represents ~half of pool TVL, so double it for total
		if reserveUSD.Mul(decimal.NewFromInt(2)).GreaterThanOrEqual(minLiqDec) {
			return true
		}
	}
	return false
}

// getTokenPriceUSDEnhanced returns the approximate USD price of a token on Avalanche.
// Uses stateManager for dynamic lookups across multiple DEXes with fallbacks.
func (g *AvalancheGraph) getTokenPriceUSDEnhanced(token common.Address, avaxPriceUSD decimal.Decimal) decimal.Decimal {
	switch token {
	case avaxWAVAX:
		if avaxPriceUSD.IsPositive() {
			return avaxPriceUSD
		}
		wavaxStr := strings.ToLower(avaxWAVAX.Hex())
		usdcStr := strings.ToLower(avaxUSDC.Hex())
		for _, dex := range []string{"traderjoe", "pangolin", "trader_joe_lb", "sushiswap"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, wavaxStr, usdcStr); ok {
				return p
			}
		}
		// No hardcoded fallback -- caller handles zero price by skipping the scan
		return decimal.Zero

	case avaxUSDC, avaxUSDCe:
		return decimal.NewFromInt(1)

	case avaxUSDT, avaxUSDTe:
		return decimal.NewFromInt(1)

	case avaxDAIe, avaxFRAX:
		return decimal.NewFromInt(1)

	case avaxWETHe:
		tokenStr := strings.ToLower(avaxWETHe.Hex())
		usdcStr := strings.ToLower(avaxUSDC.Hex())
		for _, dex := range []string{"traderjoe", "pangolin", "trader_joe_lb", "sushiswap"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, usdcStr); ok {
				return p
			}
		}
		// Try WAVAX pair
		wavaxStr := strings.ToLower(avaxWAVAX.Hex())
		for _, dex := range []string{"traderjoe", "pangolin"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, wavaxStr); ok {
				avaxUSD := g.getTokenPriceUSDEnhanced(avaxWAVAX, avaxPriceUSD)
				return p.Mul(avaxUSD)
			}
		}
		// No hardcoded fallback -- caller handles zero price by skipping the scan
		return decimal.Zero

	case avaxWBTCe, avaxBTCb:
		tokenStr := strings.ToLower(token.Hex())
		usdcStr := strings.ToLower(avaxUSDC.Hex())
		for _, dex := range []string{"traderjoe", "pangolin", "trader_joe_lb"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, usdcStr); ok {
				return p
			}
		}
		wavaxStr := strings.ToLower(avaxWAVAX.Hex())
		for _, dex := range []string{"traderjoe", "pangolin"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, wavaxStr); ok {
				avaxUSD := g.getTokenPriceUSDEnhanced(avaxWAVAX, avaxPriceUSD)
				return p.Mul(avaxUSD)
			}
		}
		// No hardcoded fallback -- caller handles zero price by skipping the scan
		return decimal.Zero

	case avaxJOE:
		tokenStr := strings.ToLower(avaxJOE.Hex())
		wavaxStr := strings.ToLower(avaxWAVAX.Hex())
		for _, dex := range []string{"traderjoe", "trader_joe_lb"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, wavaxStr); ok {
				avaxUSD := g.getTokenPriceUSDEnhanced(avaxWAVAX, avaxPriceUSD)
				return p.Mul(avaxUSD)
			}
		}
		return decimal.Zero // No fallback for JOE -- skip route

	case avaxSAVAX:
		tokenStr := strings.ToLower(avaxSAVAX.Hex())
		wavaxStr := strings.ToLower(avaxWAVAX.Hex())
		for _, dex := range []string{"traderjoe", "pangolin", "trader_joe_lb"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, wavaxStr); ok {
				avaxUSD := g.getTokenPriceUSDEnhanced(avaxWAVAX, avaxPriceUSD)
				return p.Mul(avaxUSD)
			}
		}
		// sAVAX ~ AVAX * 1.05 (staking premium)
		avaxUSD := g.getTokenPriceUSDEnhanced(avaxWAVAX, avaxPriceUSD)
		if avaxUSD.IsPositive() {
			savaxPremium := decimal.RequireFromString("1.05")
			return avaxUSD.Mul(savaxPremium)
		}
		return decimal.Zero

	default:
		// Dynamic lookup via stateManager
		tokenStr := strings.ToLower(token.Hex())
		// Try WAVAX pair (most liquid on Avalanche)
		wavaxStr := strings.ToLower(avaxWAVAX.Hex())
		for _, dex := range []string{"traderjoe", "pangolin", "trader_joe_lb", "sushiswap"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, wavaxStr); ok {
				// Liquidity gate: ignore dust pools (< $1000 TVL) as price source
				avaxUSD := g.getTokenPriceUSDEnhanced(avaxWAVAX, avaxPriceUSD)
				if !g.hasPoolMinLiquidity(token, avaxWAVAX, avaxUSD, 1000) {
					continue // try next DEX
				}
				return p.Mul(avaxUSD)
			}
		}
		// Try USDC pair
		usdcStr := strings.ToLower(avaxUSDC.Hex())
		usdcPriceUSD := decimal.NewFromInt(1)
		for _, dex := range []string{"traderjoe", "pangolin", "sushiswap"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, usdcStr); ok {
				if !g.hasPoolMinLiquidity(token, avaxUSDC, usdcPriceUSD, 1000) {
					continue
				}
				return p
			}
		}
		// Fallback: derive price from on-chain reserves (evalReserves/evalPools).
		// Scan all pools containing this token, find one paired with a known-price token,
		// and compute price from reserve ratio. This covers tokens not in stateManager.
		if price := g.deriveTokenPriceFromReserves(token, avaxPriceUSD); price.IsPositive() {
			return price
		}
		return decimal.Zero
	}
}

// deriveTokenPriceFromReserves computes approximate USD price for a token
// by scanning evalReserves/evalPools for V2 pools containing this token paired
// with a known-price token. Selects the highest-liquidity pool as price source.
// This is a fallback when stateManager has no price data for the token.
func (g *AvalancheGraph) deriveTokenPriceFromReserves(token common.Address, avaxPriceUSD decimal.Decimal) decimal.Decimal {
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
		if pool == nil || pool.PoolType != 0 { // V2 pools only — most reliable reserve ratio
			continue
		}
		res, ok := reserves[idx]
		if !ok || res == nil {
			continue
		}
		if res.Reserve0 == nil || res.Reserve1 == nil || res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
			continue
		}

		// Determine which side is our unknown token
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

		// Get known token's USD price (avoid recursion for the unknown token)
		knownPriceUSD := g.getKnownTokenPriceUSD(knownToken, avaxPriceUSD)
		if knownPriceUSD.IsZero() {
			continue
		}

		// Calculate price from reserve ratio:
		// price_token0_in_token1 = reserve1 / reserve0 (adjusted for decimals)
		r0 := decimal.NewFromBigInt(res.Reserve0, -int32(pool.Decimals0))
		r1 := decimal.NewFromBigInt(res.Reserve1, -int32(pool.Decimals1))
		if r0.IsZero() || r1.IsZero() {
			continue
		}

		var tokenPriceUSD decimal.Decimal
		var liqUSD decimal.Decimal
		if unknownIsToken0 {
			// token is token0: price = (r1/r0) * knownPriceUSD
			tokenPriceUSD = r1.Div(r0).Mul(knownPriceUSD)
			liqUSD = r1.Mul(knownPriceUSD).Mul(decimal.NewFromInt(2))
		} else {
			// token is token1: price = (r0/r1) * knownPriceUSD
			tokenPriceUSD = r0.Div(r1).Mul(knownPriceUSD)
			liqUSD = r0.Mul(knownPriceUSD).Mul(decimal.NewFromInt(2))
		}

		if tokenPriceUSD.Sign() <= 0 {
			continue
		}

		// Minimum $500 liquidity to trust price source
		minLiqUSD := decimal.NewFromInt(500)
		if liqUSD.LessThan(minLiqUSD) {
			continue
		}

		// Keep highest-liquidity price source
		if liqUSD.GreaterThan(bestLiqUSD) {
			bestPrice = tokenPriceUSD
			bestLiqUSD = liqUSD
		}
	}

	return bestPrice
}

// getKnownTokenPriceUSD returns USD price only for well-known tokens (no recursion).
// Used by deriveTokenPriceFromReserves to avoid infinite recursion for unknown tokens.
func (g *AvalancheGraph) getKnownTokenPriceUSD(token common.Address, avaxPriceUSD decimal.Decimal) decimal.Decimal {
	switch token {
	case avaxWAVAX:
		return avaxPriceUSD
	case avaxUSDC, avaxUSDCe, avaxUSDT, avaxUSDTe, avaxDAIe, avaxFRAX:
		return decimal.NewFromInt(1)
	case avaxWETHe:
		// Try stateManager first
		tokenStr := strings.ToLower(avaxWETHe.Hex())
		usdcStr := strings.ToLower(avaxUSDC.Hex())
		for _, dex := range []string{"traderjoe", "pangolin"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, usdcStr); ok {
				return p
			}
		}
		return decimal.Zero
	case avaxWBTCe, avaxBTCb:
		tokenStr := strings.ToLower(token.Hex())
		usdcStr := strings.ToLower(avaxUSDC.Hex())
		for _, dex := range []string{"traderjoe", "pangolin"} {
			if p, ok := g.getPriceDecimal("avalanche", dex, tokenStr, usdcStr); ok {
				return p
			}
		}
		return decimal.Zero
	default:
		return decimal.Zero
	}
}

//  GAS ESTIMATION (L1 -- NO L1 data fee multiplier!)

// estimateGasCostAvalanche estimates the total gas cost in USD for a route
// on Avalanche C-Chain (L1). Gas multiplier = 1.0x (direct gas cost only).
// baseFeeWei: real base fee from block header; if nil or zero, defaults to 50 gwei.
func (g *AvalancheGraph) estimateGasCostAvalanche(gasEstimate uint64, avaxPrice decimal.Decimal, baseFeeWei *big.Int) decimal.Decimal {
	var gasPriceWei decimal.Decimal
	if baseFeeWei != nil && baseFeeWei.Sign() > 0 {
		gasPriceWei = decimal.NewFromBigInt(baseFeeWei, 0)
	} else {
		// Fallback of 30 gwei (Avalanche C-Chain is typically 25-35 gwei).
		gasPriceWei = decimal.NewFromInt(30).Mul(decimal.New(1, 9)) // 30 gwei in wei
	}
	gasUsedDec := decimal.NewFromInt(int64(gasEstimate))
	weiPerAVAX := decimal.New(1, 18)

	// L1: multiplier = 1.0x (NO L1 data fee unlike Base L2!)
	gasCostAVAX := gasUsedDec.Mul(gasPriceWei).Div(weiPerAVAX)
	return gasCostAVAX.Mul(avaxPrice)
}

// estimateGasForRoute estimates raw gas usage for a route based on pool types.
// Values calibrated from actual Avalanche C-Chain transactions (Feb 2026).
func (g *AvalancheGraph) estimateGasForRoute(steps []RouteStep, pools map[uint64]*OnchainPoolInfo) uint64 {
	var gas uint64 = 80_000 // Base gas: flash loan overhead + checks

	for _, step := range steps {
		pool, ok := pools[step.PoolIndex]
		if !ok {
			gas += 85_000 // fallback
			continue
		}

		switch pool.PoolType {
		case 0: // V2
			gas += 65_000
		case 1: // V3
			gas += 100_000
		case 2: // Solidly
			gas += 70_000
		case 3: // Algebra
			gas += 95_000
		case 4: // LB
			gas += 85_000
		case 5: // BalancerV3
			gas += 110_000
		default:
			gas += 85_000
		}
	}

	return gas
}

//  HELPERS

// directionalReserves returns (reserveIn, reserveOut) based on swap direction.
func (g *AvalancheGraph) directionalReserves(res *OnchainReserveData, zeroForOne bool) (*big.Int, *big.Int) {
	if res.Reserve0 == nil || res.Reserve1 == nil {
		return nil, nil
	}
	if zeroForOne {
		return res.Reserve0, res.Reserve1
	}
	return res.Reserve1, res.Reserve0
}

// routeLabel generates a human-readable label for a route on-the-fly.
// Avoids storing ~100MB of label strings in PrecomputedRoute (2M routes * ~50 bytes).
func (g *AvalancheGraph) routeLabel(route *PrecomputedRoute) string {
	if len(route.Tokens) == 0 {
		return "<empty>"
	}
	// If Label was pre-filled (e.g. Arbitrum), return it
	if route.Label != "" {
		return route.Label
	}
	var b strings.Builder
	b.WriteString(g.tokenSymbolLocked(route.Tokens[0]))
	for i, step := range route.Steps {
		b.WriteString("->")
		if i+1 < len(route.Tokens) {
			b.WriteString(g.tokenSymbolLocked(route.Tokens[i+1]))
		}
		b.WriteByte('(')
		fmt.Fprintf(&b, "%d", step.PoolIndex)
		b.WriteByte(')')
	}
	return b.String()
}

// GetBaseTokens returns a copy of the base token addresses used for flash loans.
func (g *AvalancheGraph) GetBaseTokens() []common.Address {
	tokens := make([]common.Address, len(g.baseTokens))
	copy(tokens, g.baseTokens)
	return tokens
}

// UpdateFlashLoanInfo updates the flash loan availability for a token.
// If the token has significant liquidity and is not already a base token, adds it.
func (g *AvalancheGraph) UpdateFlashLoanInfo(token common.Address, info FlashLoanInfo) {
	g.flashLoanInfoMu.Lock()
	g.flashLoanInfo[token] = info
	g.flashLoanInfoMu.Unlock()
}

// SetLBBaseFactor stores the baseFactor for an LB pool (from getStaticFeeParameters).
// Used to compute real LB fee: feeBps = baseFactor * binStep / 10000.
func (g *AvalancheGraph) SetLBBaseFactor(poolIndex uint64, baseFactor uint16) {
	g.lbBaseFactorsMu.Lock()
	g.lbBaseFactors[poolIndex] = baseFactor
	g.lbBaseFactorsMu.Unlock()
}

// SetLBBaseFactorBatch stores baseFactor for multiple LB pools atomically.
func (g *AvalancheGraph) SetLBBaseFactorBatch(factors map[uint64]uint16) {
	g.lbBaseFactorsMu.Lock()
	for idx, bf := range factors {
		g.lbBaseFactors[idx] = bf
	}
	g.lbBaseFactorsMu.Unlock()
}

// getLBBaseFactor returns the cached baseFactor for an LB pool, or 0 if not cached.
func (g *AvalancheGraph) getLBBaseFactor(poolIndex uint64) uint16 {
	g.lbBaseFactorsMu.RLock()
	bf := g.lbBaseFactors[poolIndex]
	g.lbBaseFactorsMu.RUnlock()
	return bf
}

// SetLBBinData stores multi-bin data for an LB pool.
func (g *AvalancheGraph) SetLBBinData(poolIndex uint64, data *LBBinData) {
	g.lbBinCacheMu.Lock()
	g.lbBinCache[poolIndex] = data
	g.lbBinCacheMu.Unlock()
}

// getLBBinData returns the cached multi-bin data for an LB pool.
func (g *AvalancheGraph) getLBBinData(poolIndex uint64) *LBBinData {
	g.lbBinCacheMu.RLock()
	data := g.lbBinCache[poolIndex]
	g.lbBinCacheMu.RUnlock()
	return data
}

// UpdateLBBin updates a single bin in the cache (e.g., from an event).
func (g *AvalancheGraph) UpdateLBBin(poolIndex uint64, binID uint32, reserveX, reserveY *big.Int) {
	g.lbBinCacheMu.Lock()
	defer g.lbBinCacheMu.Unlock()

	data, ok := g.lbBinCache[poolIndex]
	if !ok {
		return // pool not cached yet
	}
	oldBin := data.Bins[binID]
	// Update totals: subtract old, add new
	if oldBin != nil {
		data.TotalResX.Sub(data.TotalResX, oldBin.ReserveX)
		data.TotalResY.Sub(data.TotalResY, oldBin.ReserveY)
	}
	data.Bins[binID] = &LBBinReserves{
		BinID:    binID,
		ReserveX: new(big.Int).Set(reserveX),
		ReserveY: new(big.Int).Set(reserveY),
	}
	data.TotalResX.Add(data.TotalResX, reserveX)
	data.TotalResY.Add(data.TotalResY, reserveY)
}

// UpdateLBActiveID updates the active bin ID for an LB pool.
func (g *AvalancheGraph) UpdateLBActiveID(poolIndex uint64, activeID uint32) {
	g.lbBinCacheMu.Lock()
	defer g.lbBinCacheMu.Unlock()

	if data, ok := g.lbBinCache[poolIndex]; ok {
		data.ActiveID = activeID
	}
}

// SetBaseTokensFromFlashLoans replaces base tokens with tokens that have flash loan liquidity.
// Keeps original base tokens + adds new ones with significant flash loan amounts.
// minAmountUSD is the minimum flash loan value in USD to qualify as a base token.
func (g *AvalancheGraph) SetBaseTokensFromFlashLoans(tokens []common.Address) {
	g.mu.Lock()
	g.baseTokens = tokens
	g.mu.Unlock()
}

// RecomputeRoutes rebuilds precomputed routes using the current base tokens.
// Must be called after SetBaseTokensFromFlashLoans to include new flash loan tokens.
func (g *AvalancheGraph) RecomputeRoutes() {
	g.precomputeRoutesEnhanced()
}

// GetFlashLoanMax returns the maximum flash loan amount for a token, or nil if not available.
func (g *AvalancheGraph) GetFlashLoanMax(token common.Address) *big.Int {
	g.flashLoanInfoMu.RLock()
	info, ok := g.flashLoanInfo[token]
	g.flashLoanInfoMu.RUnlock()
	if !ok || info.MaxAmount == nil {
		return nil
	}
	return new(big.Int).Set(info.MaxAmount)
}

// GetFlashLoanSource returns the best flash loan source for a token (0=Balancer, 1=Aave).
func (g *AvalancheGraph) GetFlashLoanSource(token common.Address) uint8 {
	g.flashLoanInfoMu.RLock()
	info, ok := g.flashLoanInfo[token]
	g.flashLoanInfoMu.RUnlock()
	if !ok {
		return 0 // default to Balancer
	}
	return info.Source
}

// getTokenSymbolSafe returns a human-readable symbol for a token address.
// Thread-safe (acquires read lock). Use within precomputeRoutes ONLY if
// the lock is NOT already held; otherwise use the lockless version in
// avalanche_onchain.go.
func (g *AvalancheGraph) getTokenSymbolSafe(addr common.Address) string {
	g.mu.RLock()
	sym, ok := g.tokenSymbols[addr]
	g.mu.RUnlock()
	if ok {
		return sym
	}

	return addr.Hex()
}

// precomputeRoutesEnhanced finds all 2-hop and 3-hop cycles through base tokens.
// Uses the enriched token symbol map for human-readable labels.
// NOTE: This is an alternative to precomputeRoutes in avalanche_onchain.go.
// It calls getTokenSymbol which does NOT acquire g.mu because we already
// hold g.mu.RLock inside this method (same lock).
func (g *AvalancheGraph) precomputeRoutesEnhanced() {
	g.mu.RLock()
	defer g.mu.RUnlock()

	// Read skipPools for TVL filtering
	g.skipPoolsMu.RLock()
	skipPools := g.skipPools
	g.skipPoolsMu.RUnlock()
	hasSkip := len(skipPools) > 0
	skippedCount := 0

	// Helper to check if a pool edge should be skipped (low TVL)
	isSkipped := func(poolIndex uint64) bool {
		if !hasSkip {
			return false
		}
		_, skip := skipPools[poolIndex]
		return skip
	}

	var routes []PrecomputedRoute
	seen := make(map[string]struct{})
	twoHop := 0
	threeHop := 0
	fourHop := 0
	const maxPrecomputedRoutes = 2_000_000
	const maxFourHopRoutes = 1_000_000

	for _, baseToken := range g.baseTokens {
		neighbors := g.adjacency[baseToken]
		if len(neighbors) == 0 {
			continue
		}

		// 2-hop: B -> X -> B
		edgesByTarget := make(map[common.Address][]GraphEdge)
		for _, edge := range neighbors {
			if isSkipped(edge.PoolIndex) {
				continue
			}
			edgesByTarget[edge.OtherToken] = append(edgesByTarget[edge.OtherToken], edge)
		}

		for intermediateToken, outEdges := range edgesByTarget {
			returnEdges := g.adjacency[intermediateToken]
			for _, returnEdge := range returnEdges {
				if returnEdge.OtherToken != baseToken {
					continue
				}
				if isSkipped(returnEdge.PoolIndex) {
					continue
				}
				for _, outEdge := range outEdges {
					if outEdge.Pool == returnEdge.Pool {
						continue
					}

					routeKey := canonicalRouteKey(outEdge.PoolIndex, returnEdge.PoolIndex)
					if _, exists := seen[routeKey]; exists {
						continue
					}
					seen[routeKey] = struct{}{}

					routes = append(routes, PrecomputedRoute{
						BaseToken: baseToken,
						Steps: []RouteStep{
							{PoolIndex: outEdge.PoolIndex, ZeroForOne: outEdge.ZeroForOne},
							{PoolIndex: returnEdge.PoolIndex, ZeroForOne: returnEdge.ZeroForOne},
						},
						Tokens: []common.Address{baseToken, intermediateToken, baseToken},
					})
					twoHop++

					if len(routes) >= maxPrecomputedRoutes {
						goto done
					}
				}
			}
		}

		// 3-hop: B -> X -> Y -> B
		for _, edgeBX := range neighbors {
			if isSkipped(edgeBX.PoolIndex) {
				continue
			}
			tokenX := edgeBX.OtherToken
			if tokenX == baseToken {
				continue
			}

			neighborsX := g.adjacency[tokenX]
			for _, edgeXY := range neighborsX {
				if isSkipped(edgeXY.PoolIndex) {
					continue
				}
				tokenY := edgeXY.OtherToken
				if tokenY == baseToken || tokenY == tokenX {
					continue
				}

				neighborsY := g.adjacency[tokenY]
				for _, edgeYB := range neighborsY {
					if edgeYB.OtherToken != baseToken {
						continue
					}
					if isSkipped(edgeYB.PoolIndex) {
						continue
					}
					if edgeBX.Pool == edgeXY.Pool || edgeBX.Pool == edgeYB.Pool || edgeXY.Pool == edgeYB.Pool {
						continue
					}

					routeKey := canonicalRouteKey(edgeBX.PoolIndex, edgeXY.PoolIndex, edgeYB.PoolIndex)
					if _, exists := seen[routeKey]; exists {
						continue
					}
					seen[routeKey] = struct{}{}

					routes = append(routes, PrecomputedRoute{
						BaseToken: baseToken,
						Steps: []RouteStep{
							{PoolIndex: edgeBX.PoolIndex, ZeroForOne: edgeBX.ZeroForOne},
							{PoolIndex: edgeXY.PoolIndex, ZeroForOne: edgeXY.ZeroForOne},
							{PoolIndex: edgeYB.PoolIndex, ZeroForOne: edgeYB.ZeroForOne},
						},
						Tokens: []common.Address{baseToken, tokenX, tokenY, baseToken},
					})
					threeHop++

					if len(routes) >= maxPrecomputedRoutes {
						goto done
					}
				}
			}
		}

		// 4-hop: B -> X -> Y -> Z -> B (only if maxHops >= 4)
		if g.maxHops >= 4 && fourHop < maxFourHopRoutes {
			for _, edgeBX := range neighbors {
				if isSkipped(edgeBX.PoolIndex) {
					continue
				}
				tokenX := edgeBX.OtherToken
				if tokenX == baseToken {
					continue
				}

				neighborsX := g.adjacency[tokenX]
				for _, edgeXY := range neighborsX {
					if isSkipped(edgeXY.PoolIndex) {
						continue
					}
					tokenY := edgeXY.OtherToken
					if tokenY == baseToken || tokenY == tokenX {
						continue
					}
					if edgeBX.Pool == edgeXY.Pool {
						continue
					}

					neighborsY := g.adjacency[tokenY]
					for _, edgeYZ := range neighborsY {
						if isSkipped(edgeYZ.PoolIndex) {
							continue
						}
						tokenZ := edgeYZ.OtherToken
						if tokenZ == baseToken || tokenZ == tokenX || tokenZ == tokenY {
							continue
						}
						if edgeBX.Pool == edgeYZ.Pool || edgeXY.Pool == edgeYZ.Pool {
							continue
						}

						neighborsZ := g.adjacency[tokenZ]
						for _, edgeZB := range neighborsZ {
							if edgeZB.OtherToken != baseToken {
								continue
							}
							if isSkipped(edgeZB.PoolIndex) {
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

							routes = append(routes, PrecomputedRoute{
								BaseToken: baseToken,
								Steps: []RouteStep{
									{PoolIndex: edgeBX.PoolIndex, ZeroForOne: edgeBX.ZeroForOne},
									{PoolIndex: edgeXY.PoolIndex, ZeroForOne: edgeXY.ZeroForOne},
									{PoolIndex: edgeYZ.PoolIndex, ZeroForOne: edgeYZ.ZeroForOne},
									{PoolIndex: edgeZB.PoolIndex, ZeroForOne: edgeZB.ZeroForOne},
								},
								Tokens: []common.Address{baseToken, tokenX, tokenY, tokenZ, baseToken},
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
	// Build poolToRoutes reverse index
	poolToRoutes := make(map[uint64][]int, len(routes)/2)
	for i, route := range routes {
		for _, step := range route.Steps {
			poolToRoutes[step.PoolIndex] = append(poolToRoutes[step.PoolIndex], i)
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

	if hasSkip {
		skippedCount = len(skipPools)
	}

	// Reset route cache after route rebuild — all routes are "dirty" on first scan
	g.ResetRouteCache()

	logger.Info("Precomputed routes for Avalanche (enhanced)",
		logger.Int("total", len(routes)),
		logger.Int("two_hop", twoHop),
		logger.Int("three_hop", threeHop),
		logger.Int("four_hop", fourHop),
		logger.Int("base_tokens", len(g.baseTokens)),
		logger.Int("skip_pools_tvl", skippedCount),
		logger.Int("pool_to_routes_keys", len(poolToRoutes)),
	)
}

// tokenSymbolLocked returns a human-readable symbol for a token address.
// Caller MUST already hold g.mu.RLock (or g.mu.Lock).
func (g *AvalancheGraph) tokenSymbolLocked(addr common.Address) string {
	if sym, ok := g.tokenSymbols[addr]; ok {
		return sym
	}

	return addr.Hex()
}

// BuildFromPoolsEnhanced builds the token graph from a list of on-chain pool info
// and precomputes routes using the enhanced route builder with enriched symbols.
// Optional blacklist: pools containing blacklisted tokens are excluded from the graph
// to avoid wasting CPU evaluating routes through known honeypot/tax tokens.
func (g *AvalancheGraph) BuildFromPoolsEnhanced(pools []OnchainPoolInfo, blacklist ...map[common.Address]struct{}) {
	var bl map[common.Address]struct{}
	if len(blacklist) > 0 {
		bl = blacklist[0]
	}

	g.mu.Lock()

	g.adjacency = make(map[common.Address][]GraphEdge)

	skippedNonV2 := 0
	skippedBlacklist := 0
	skippedBadMeta := 0
	for i := range pools {
		pool := &pools[i]
		if !pool.Active {
			continue
		}

		// Pool type filter: skip BalancerV3, Fluid (not yet supported).
		// Allow V2 (type 0), V3 (type 1), Solidly (type 2), Algebra (type 3), LiquidityBook (type 4).
		if pool.PoolType == 5 || pool.PoolType == 6 {
			skippedNonV2++
			continue
		}

		// Skip pools containing blacklisted (honeypot/tax) tokens
		if bl != nil {
			if _, banned := bl[pool.Token0]; banned {
				skippedBlacklist++
				continue
			}
			if _, banned := bl[pool.Token1]; banned {
				skippedBlacklist++
				continue
			}
		}

		// Validate V3/Algebra metadata: both decimals zero = metadata never loaded
		// (contract stored zeros for tokens that don't implement decimals()).
		// Without correct decimals, sqrtPriceX96→price conversion is wrong by 10^N.
		if (pool.PoolType == 1 || pool.PoolType == 3) && pool.Decimals0 == 0 && pool.Decimals1 == 0 {
			skippedBadMeta++
			continue
		}

		// V3 (Uniswap V3): factory enforces canonical order token0 < token1.
		// Pools violating this have corrupted metadata from the on-chain registry.
		if pool.PoolType == 1 && bytes.Compare(pool.Token0.Bytes(), pool.Token1.Bytes()) > 0 {
			skippedBadMeta++
			continue
		}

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

		if pool.Decimals0 > 0 {
			g.tokenDecimals[pool.Token0] = pool.Decimals0
		}
		if pool.Decimals1 > 0 {
			g.tokenDecimals[pool.Token1] = pool.Decimals1
		}
	}

	if skippedNonV2 > 0 || skippedBlacklist > 0 || skippedBadMeta > 0 {
		logger.Info("BuildFromPoolsEnhanced: pool filtering",
			logger.Int("skipped_non_v2", skippedNonV2),
			logger.Int("skipped_blacklist", skippedBlacklist),
			logger.Int("skipped_bad_meta", skippedBadMeta),
			logger.Int("pools_added", len(pools)-skippedNonV2-skippedBlacklist-skippedBadMeta),
		)
	}

	g.mu.Unlock()

	g.precomputeRoutesEnhanced()
}

// PruneRoutesWithMissingPools removes precomputed routes that reference pool indices
// not present in the given valid set. Call after SetPools to sync routes with executor pools.
func (g *AvalancheGraph) PruneRoutesWithMissingPools(validIndices map[uint64]struct{}) int {
	g.routesMu.Lock()
	defer g.routesMu.Unlock()

	kept := 0
	for i := range g.routes {
		valid := true
		for _, step := range g.routes[i].Steps {
			if _, ok := validIndices[step.PoolIndex]; !ok {
				valid = false
				break
			}
		}
		if valid {
			g.routes[kept] = g.routes[i]
			kept++
		}
	}
	pruned := len(g.routes) - kept
	g.routes = g.routes[:kept]

	// Rebuild poolToRoutes index
	g.poolToRoutesMu.Lock()
	g.poolToRoutes = make(map[uint64][]int, len(g.routes))
	for i, route := range g.routes {
		for _, step := range route.Steps {
			g.poolToRoutes[step.PoolIndex] = append(g.poolToRoutes[step.PoolIndex], i)
		}
	}
	g.poolToRoutesMu.Unlock()

	return pruned
}
