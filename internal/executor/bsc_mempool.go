package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

//  BSC MEMPOOL SCANNER — Full mempool scanning for BSC with swap decode + backrun
//
//  BSC has a PUBLIC mempool (unlike Avalanche's MEV Zone). This scanner uses:
//    1. eth_subscribe("pendingTransactions") → get tx hash → fetch full tx → process
//    2. txpool_content polling every 100ms → decode all pending swaps
//
//  When a large swap is detected, the scanner:
//    - Decodes the swap path and amounts
//    - Simulates the reserve change
//    - Checks if an arb opportunity exists
//    - Builds and submits a backrun transaction
//
//  All log messages prefixed with [BSC-MP] for easy filtering.

// pairKey is a canonical key for a token pair (lower address first).
type pairKey [2]common.Address

func makePairKey(a, b common.Address) pairKey {
	if a.Hex() < b.Hex() {
		return pairKey{a, b}
	}
	return pairKey{b, a}
}

// crossDexFeeMultiplier normalizes V2 bps and V3 millionths to a common base (10000).
// V2: fee=25 → multiplier=9975 (out of 10000)
// V3: fee=3000 (0.3%) → convert to bps: 3000/100=30 → multiplier=9970
// V3: fee=500 (0.05%) → convert to bps: 500/100=5 → multiplier=9995
func crossDexFeeMultiplier(pool *OnchainPoolInfo) int64 {
	fee := int64(pool.Fee)
	if fee == 0 {
		fee = 25 // PCS V2 default
	}
	if pool.PoolType == 1 { // V3 — fee is in millionths, convert to bps
		fee = fee / 100
	}
	return 10000 - fee
}

// approxTickFromSqrtPrice approximates the V3 tick from sqrtPriceX96.
// tick = floor(log(sqrtPriceX96^2 / 2^192) / log(1.0001))
// Uses math.Log for approximation — exact tick not critical for state override.
func approxTickFromSqrtPrice(sqrtPriceX96 *big.Int) int32 {
	if sqrtPriceX96 == nil || sqrtPriceX96.Sign() <= 0 {
		return 0
	}
	// price = (sqrtPriceX96 / 2^96)^2
	// log(price) / log(1.0001) = tick
	sqrtPF, _ := new(big.Float).SetInt(sqrtPriceX96).Float64()
	q96F := float64(uint64(1)<<63) * float64(uint64(1)<<33) // 2^96
	if q96F == 0 {
		return 0
	}
	priceF := (sqrtPF / q96F) * (sqrtPF / q96F)
	if priceF <= 0 {
		return 0
	}
	tick := math.Log(priceF) / math.Log(1.0001)
	return int32(tick)
}

// crossDexSimSwap simulates a swap on any pool type.
// For V2: constant-product formula.
// For V3 (type=1): single-tick concentrated liquidity math (sqrtPrice + liquidity).
// For Solidly (type=2): uses min(V2, stable) to match contract behavior and prevent phantom profits.
// Returns the output amount, or nil if the swap can't be simulated.
func crossDexSimSwap(amountIn *big.Int, pool *OnchainPoolInfo, res *OnchainReserveData, zeroForOne bool) *big.Int {
	if amountIn == nil || amountIn.Sign() <= 0 {
		return nil
	}

	// V3 pools — use sqrtPrice+liquidity math instead of constant-product
	if pool.PoolType == 1 {
		v3Out := crossDexSimV3Swap(amountIn, pool, res, zeroForOne)
		if v3Out != nil {
			return v3Out
		}
		// fallback to V2 approximation if V3 data missing
	}

	var resIn, resOut *big.Int
	if zeroForOne {
		resIn = res.Reserve0
		resOut = res.Reserve1
	} else {
		resIn = res.Reserve1
		resOut = res.Reserve0
	}
	if resIn == nil || resOut == nil || resIn.Sign() <= 0 || resOut.Sign() <= 0 {
		return nil
	}
	feeMul := crossDexFeeMultiplier(pool)
	amtWithFee := new(big.Int).Mul(amountIn, big.NewInt(feeMul))
	num := new(big.Int).Mul(amtWithFee, resOut)
	den := new(big.Int).Add(
		new(big.Int).Mul(resIn, big.NewInt(10000)),
		amtWithFee,
	)
	if den.Sign() <= 0 {
		return nil
	}
	v2Out := new(big.Int).Div(num, den)

	// For Solidly (type=2): also compute stable formula, take min
	// Contract uses stable formula for ALL type=2 pools (even volatile).
	// Volatile pools: V2 ≈ stable, but stable can be lower for small amounts.
	// Stable pools: stable << V2, so V2 overestimates massively.
	if pool.PoolType == 2 {
		stableOut := crossDexSolidlyStableSwap(amountIn, pool, res, zeroForOne)
		if stableOut != nil && stableOut.Sign() > 0 {
			if stableOut.Cmp(v2Out) < 0 {
				return stableOut
			}
		}
	}

	return v2Out
}

// crossDexSimV3Swap simulates a V3 swap using single-tick concentrated liquidity math.
// Uses sqrtPriceX96 and liquidity from slot0/liquidity queries. This is much more accurate
// than constant-product for V3 pools (especially narrow tick ranges) but only covers the
// current tick — multi-tick swaps will underestimate output. eth_call catches divergence.
//
// Math (zeroForOne=true, selling token0 for token1):
//
//	amountInAfterFee = amountIn * (1_000_000 - feePips) / 1_000_000
//	newSqrtP = L * sqrtP / (L + amountInAfterFee * sqrtP)    [using Q96 math]
//	amountOut = L * (sqrtP - newSqrtP) / Q96
//
// Math (zeroForOne=false, selling token1 for token0):
//
//	amountInAfterFee = amountIn * (1_000_000 - feePips) / 1_000_000
//	newSqrtP = sqrtP + amountInAfterFee * Q96 / L
//	amountOut = L * Q96 * (1/sqrtP - 1/newSqrtP)  = L * Q96 * (newSqrtP - sqrtP) / (sqrtP * newSqrtP)
func crossDexSimV3Swap(amountIn *big.Int, pool *OnchainPoolInfo, res *OnchainReserveData, zeroForOne bool) *big.Int {
	if res.SqrtPriceX96 == nil || res.SqrtPriceX96.Sign() <= 0 ||
		res.Liquidity == nil || res.Liquidity.Sign() <= 0 {
		return nil
	}

	sqrtP := new(big.Int).Set(res.SqrtPriceX96)
	L := new(big.Int).Set(res.Liquidity)
	q96 := new(big.Int).Lsh(big.NewInt(1), 96) // 2^96

	// V3 fee is in millionths (e.g. 3000 = 0.3%)
	feePips := int64(pool.Fee)
	if feePips == 0 {
		feePips = 3000
	}
	amtAfterFee := new(big.Int).Mul(amountIn, big.NewInt(1_000_000-feePips))
	amtAfterFee.Div(amtAfterFee, big.NewInt(1_000_000))

	if zeroForOne {
		// newSqrtP = L * sqrtP / (L + amtAfterFee * sqrtP / Q96)
		// To avoid precision loss: numerator = L * sqrtP, denominator = L + amtAfterFee * sqrtP / Q96
		amtTimesSqrtP := new(big.Int).Mul(amtAfterFee, sqrtP)
		amtTimesSqrtPDivQ96 := new(big.Int).Div(amtTimesSqrtP, q96)
		denom := new(big.Int).Add(L, amtTimesSqrtPDivQ96)
		if denom.Sign() <= 0 {
			return nil
		}
		numerator := new(big.Int).Mul(L, sqrtP)
		newSqrtP := new(big.Int).Div(numerator, denom)
		if newSqrtP.Sign() <= 0 {
			return nil
		}

		// amountOut = L * (sqrtP - newSqrtP) / Q96
		deltaSqrtP := new(big.Int).Sub(sqrtP, newSqrtP)
		if deltaSqrtP.Sign() <= 0 {
			return nil
		}
		amountOut := new(big.Int).Mul(L, deltaSqrtP)
		amountOut.Div(amountOut, q96)
		return amountOut
	}

	// zeroForOne=false: selling token1 for token0
	// newSqrtP = sqrtP + amtAfterFee * Q96 / L
	amtTimesQ96 := new(big.Int).Mul(amtAfterFee, q96)
	deltaSqrtP := new(big.Int).Div(amtTimesQ96, L)
	newSqrtP := new(big.Int).Add(sqrtP, deltaSqrtP)

	// amountOut = L * Q96 * (newSqrtP - sqrtP) / (sqrtP * newSqrtP)
	//           = L * Q96 * deltaSqrtP / (sqrtP * newSqrtP)
	num := new(big.Int).Mul(L, q96)
	num.Mul(num, deltaSqrtP)
	den := new(big.Int).Mul(sqrtP, newSqrtP)
	if den.Sign() <= 0 {
		return nil
	}
	amountOut := new(big.Int).Div(num, den)
	return amountOut
}

// crossDexSolidlyStableSwap computes Solidly stable swap output: x³y + xy³ = k.
// Standalone version (no BSCGraph dependency) for cross-DEX evaluator.
func crossDexSolidlyStableSwap(amountIn *big.Int, pool *OnchainPoolInfo, res *OnchainReserveData, zeroForOne bool) *big.Int {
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
	// Default decimals to 18 if not set
	if decIn == 0 {
		decIn = 18
	}
	if decOut == 0 {
		decOut = 18
	}

	// Apply fee
	feeBps := int64(pool.Fee)
	if feeBps == 0 {
		feeBps = 30
	}
	amountInAfterFee := new(big.Int).Mul(amountIn, big.NewInt(10000-feeBps))
	amountInAfterFee.Div(amountInAfterFee, big.NewInt(10000))

	// Normalize to 1e18 precision
	e18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	precIn := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decIn)), nil)
	precOut := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decOut)), nil)

	x := new(big.Int).Mul(reserveIn, e18)
	x.Div(x, precIn)
	y := new(big.Int).Mul(reserveOut, e18)
	y.Div(y, precOut)
	dx := new(big.Int).Mul(amountInAfterFee, e18)
	dx.Div(dx, precIn)

	// Use BSC-specific _k() matching BSCFlashArb.sol contract
	k := bscSolidlyK(x, y)
	x1 := new(big.Int).Add(x, dx)
	y1 := bscSolidlyGetY(x1, k, y)

	if y.Cmp(y1) <= 0 {
		return big.NewInt(0)
	}

	kNew := bscSolidlyK(x1, y1)
	if kNew.Cmp(k) < 0 {
		return nil // solver diverged
	}

	amountOut := new(big.Int).Sub(y, y1)
	amountOut.Mul(amountOut, precOut)
	amountOut.Div(amountOut, e18)
	return amountOut
}

// BSCMempoolScanner scans BSC's public mempool for swap transactions.
// Only processes transactions targeting our known DEX routers or our route pool addresses.
type BSCMempoolScanner struct {
	executor *BSCOnchainExecutor

	// Known DEX routers on BSC (address → name)
	knownRouters map[common.Address]string

	// Known swap method selectors (4-byte selector → method name)
	swapSelectors map[[4]byte]string

	// Deduplication: recently seen tx hashes with timestamp
	seenTxs sync.Map // txHash → int64 (unix nano timestamp)

	// Pool index: pair → []poolIdx for fast O(1) pool lookup
	pairIndex   map[pairKey][]uint64
	pairIndexMu sync.RWMutex

	// Route pool addresses: only listen for txs targeting these pools or routers.
	// Built from graph routes — only pools that participate in arb routes.
	routePoolAddrs   map[common.Address]uint64 // pool address → pool index
	routePoolAddrsMu sync.RWMutex

	// Semaphore for concurrent processing
	semaphore chan struct{}

	// Router→Factory mapping for on-demand pool discovery from no_pool swaps.
	routerToFactory map[common.Address]routerFactoryEntry

	// Async pool discovery: when a swap targets a token not in our graph,
	// we query factory.getPair() in background and fast-track the pool if safe.
	discoveryAttempted sync.Map // pairKey → time.Time (last attempt, TTL 5 min)
	discoveryCh        chan discoveryRequest

	// Stats
	totalPending        atomic.Uint64
	totalMatched        atomic.Uint64
	totalScanned        atomic.Uint64
	totalArbs           atomic.Uint64
	totalSent           atomic.Uint64
	totalSkipped        atomic.Uint64 // txs skipped (not targeting our routers/pools)
	totalDirectPool     atomic.Uint64 // txs directly calling our pool contracts
	totalNoPool         atomic.Uint64 // swaps where victim's pool not found
	totalLowValue       atomic.Uint64 // swaps below min value
	totalDecodeNil      atomic.Uint64 // swap decoded as nil (V3/multicall)
	totalNoGraph        atomic.Uint64 // findBackrun: graph nil or no routes
	totalNoReserves     atomic.Uint64 // findBackrun: reserves empty
	totalNoRoutes       atomic.Uint64 // swaps where no routes pass through affected pools
	totalEvaluated      atomic.Uint64 // total routes evaluated for backrun
	totalCrossDeX       atomic.Uint64 // direct cross-DEX pairwise checks performed
	totalCrossDeXArbs   atomic.Uint64 // cross-DEX arbs found
	totalCrossDeXNoPair atomic.Uint64 // no second pool for cross-DEX check
	totalDiscovered     atomic.Uint64 // pools discovered from no_pool swaps
	totalDiscoveryTried atomic.Uint64 // total getPair calls attempted by discovery workers

	// Cached pool/reserve maps to avoid O(N) rebuild on each swap
	cachedReserveMap map[uint64]*OnchainReserveData
	cachedPoolMap    map[uint64]*OnchainPoolInfo
	cachedMapsMu     sync.RWMutex
	cachedMapsTime   atomic.Int64 // unix nanos of last rebuild
}

type routerFactoryEntry struct {
	Factory  common.Address
	Name     string
	PoolType uint8
	Fee      uint32
}

type discoveryRequest struct {
	TokenA   common.Address
	TokenB   common.Address
	Factory  common.Address
	Name     string
	PoolType uint8
	Fee      uint32
}

// discoveryDedup is the key for deduplicating discovery attempts.
// Includes factory so the same pair is checked on ALL factories.
type discoveryDedup struct {
	Pair    pairKey
	Factory common.Address
}

// allBSCV2Factories lists ALL V2-compatible factories on BSC for mempool pool discovery.
// When a token is seen in the mempool but not in our graph, we query getPair() on
// every factory to find where the pool exists.
var allBSCV2Factories = []routerFactoryEntry{
	{Factory: common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73"), Name: "pancakeswap_v2", PoolType: 0, Fee: 25},
	{Factory: common.HexToAddress("0x858E3312ed3A876947EA49d572A7C42DE08af7EE"), Name: "biswap_v2", PoolType: 0, Fee: 2},
	{Factory: common.HexToAddress("0x0841BD0B734E4F5853f0dD8d7Ea989fAf63089c4"), Name: "apeswap", PoolType: 0, Fee: 20},
	{Factory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), Name: "sushiswap_bsc", PoolType: 0, Fee: 30},
	{Factory: common.HexToAddress("0x86407bEa2078ea5f5EB5A52B2caA963bC1F889Da"), Name: "babyswap", PoolType: 0, Fee: 30},
	{Factory: common.HexToAddress("0x3CD1C46068dAEa5Ebb0d3f55F6915B10648062B8"), Name: "mdex_bsc", PoolType: 0, Fee: 30},
	// DISABLED: NomiSwap — non-standard ABI causes errors.
	// {Factory: common.HexToAddress("0xd6715A8be3944ec72738F0BFDC739d48C3c29349"), Name: "nomiswap", PoolType: 0, Fee: 1},
	{Factory: common.HexToAddress("0x01bF7C66c6BD861915CdaaE475042d3c4BaE16A7"), Name: "bakeryswap", PoolType: 0, Fee: 30},
}

// getCachedMaps returns cached pool/reserve maps, rebuilding at most once per 2 seconds.
// This avoids O(N) copy+rebuild of reserves/pools on every pending swap.
func (ms *BSCMempoolScanner) getCachedMaps() (map[uint64]*OnchainReserveData, map[uint64]*OnchainPoolInfo) {
	const refreshIntervalNs = int64(2 * time.Second)

	now := time.Now().UnixNano()
	lastBuild := ms.cachedMapsTime.Load()

	// Fast path: cache still fresh
	if now-lastBuild < refreshIntervalNs {
		ms.cachedMapsMu.RLock()
		rm, pm := ms.cachedReserveMap, ms.cachedPoolMap
		ms.cachedMapsMu.RUnlock()
		if rm != nil {
			return rm, pm
		}
	}

	// Slow path: rebuild under write lock
	ms.cachedMapsMu.Lock()
	defer ms.cachedMapsMu.Unlock()

	// Double-check: another goroutine may have rebuilt while we waited
	if ms.cachedMapsTime.Load() > lastBuild && ms.cachedReserveMap != nil {
		return ms.cachedReserveMap, ms.cachedPoolMap
	}

	ms.executor.reservesMu.RLock()
	reserves := ms.executor.reserves
	ms.executor.reservesMu.RUnlock()
	ms.executor.poolsMu.RLock()
	pools := ms.executor.pools
	ms.executor.poolsMu.RUnlock()

	reserveMap := make(map[uint64]*OnchainReserveData, len(reserves))
	for i := range reserves {
		reserveMap[reserves[i].PoolIndex] = &reserves[i]
	}
	poolMap := make(map[uint64]*OnchainPoolInfo, len(pools))
	for i := range pools {
		poolMap[pools[i].Index] = &pools[i]
	}

	ms.cachedReserveMap = reserveMap
	ms.cachedPoolMap = poolMap
	ms.cachedMapsTime.Store(now)

	return reserveMap, poolMap
}

// PendingSwap represents a decoded pending swap transaction from the mempool.
type PendingSwap struct {
	TxHash   common.Hash
	Router   common.Address
	Method   string
	AmountIn *big.Int
	Path     []common.Address // V2 token path (e.g. WBNB → USDT → TOKEN)
	GasPrice *big.Int
	Sender   common.Address
}

// SandwichOpportunity represents a sandwich attack opportunity using flash loans.
// Both frontrun and backrun are separate flash-loan round-trip arbitrage transactions.
type SandwichOpportunity struct {
	Victim            *PendingSwap
	VictimPoolIdx     uint64         // pool the victim will trade on (Pool X)
	VictimPoolAddr    common.Address // pool contract address (for DirectSwapStep)
	VictimPoolType    uint8          // pool type (0=V2, 1=V3, 2=Solidly, 3=DODO)
	SecondPoolIdx     uint64         // second pool for the same pair (Pool Y — arb destination)
	SecondPoolAddr    common.Address // pool contract address (for DirectSwapStep)
	SecondPoolType    uint8          // pool type
	FrontrunAmount    *big.Int       // flash loan amount for frontrun
	ExpectedProfit    *big.Int       // estimated total profit (in tokenIn units)
	ProfitUSD         decimal.Decimal
	VictimZeroForOne  bool           // direction on victim's pool for tokenIn→tokenOut
	SecondPoolSellZ4O bool           // direction on second pool for tokenOut→tokenIn (selling step)
	SecondPoolBuyZ4O  bool           // direction on second pool for tokenIn→tokenOut (buying step)
	TokenIn           common.Address // victim's input token
	TokenOut          common.Address // victim's output token
	FlashToken        common.Address // token to flash loan (= tokenIn)
	FlashPool         common.Address // flash loan provider pool address
	FlashSource       uint8          // flash loan source type
	VictimPoolFee     uint64         // fee of victim's pool (bps)
	SecondPoolFee     uint64         // fee of second pool (bps)
}

// bscWBNB is defined in bsc_tokens.go — used here for ETH swap method decoding

// NewBSCMempoolScanner creates a new mempool scanner.
func NewBSCMempoolScanner(executor *BSCOnchainExecutor) *BSCMempoolScanner {
	ms := &BSCMempoolScanner{
		executor:  executor,
		semaphore: make(chan struct{}, 200), // max 200 concurrent — local IPC node
	}

	// Known BSC routers — comprehensive list covering all major DEXes
	ms.discoveryCh = make(chan discoveryRequest, 1000)

	// Router→Factory mapping: when a swap on router X targets unknown tokens,
	// we query factory.getPair(tokenA,tokenB) to discover the pool.
	ms.routerToFactory = map[common.Address]routerFactoryEntry{
		common.HexToAddress("0x10ED43C718714eb63d5aA57B78B54704E256024E"): {Factory: common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73"), Name: "pancakeswap_v2", PoolType: 0, Fee: 25},
		common.HexToAddress("0x13f4EA83D0bd40E75C8222255bc855a974568Dd4"): {Factory: common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73"), Name: "pancakeswap_v2", PoolType: 0, Fee: 25}, // SmartRouter → V2 factory
		common.HexToAddress("0x1b81D678ffb9C0263b24A97847620C99d213eB14"): {Factory: common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73"), Name: "pancakeswap_v2", PoolType: 0, Fee: 25}, // V3 Router → try V2 factory
		common.HexToAddress("0x3a6d8cA21D1CF76F653A67577FA0D27453350dD8"): {Factory: common.HexToAddress("0x858E3312ed3A876947EA49d572A7C42DE08af7EE"), Name: "biswap_v2", PoolType: 0, Fee: 2},
		common.HexToAddress("0xcF0feBd3f17CEf5b47b0cD257aCf6025c5BFf3b7"): {Factory: common.HexToAddress("0x0841BD0B734E4F5853f0dD8d7Ea989fAf63089c4"), Name: "apeswap", PoolType: 0, Fee: 20},
		common.HexToAddress("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506"): {Factory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), Name: "sushiswap_bsc", PoolType: 0, Fee: 30},
		common.HexToAddress("0x325E343f1dE602396E256B67eFd1F61C3A6B38Bd"): {Factory: common.HexToAddress("0x86407bEa2078ea5f5EB5A52B2caA963bC1F889Da"), Name: "babyswap", PoolType: 0, Fee: 30},
		common.HexToAddress("0x7DAe51BD3E3376B8c7c4900E9107f12Be3AF536c"): {Factory: common.HexToAddress("0x3CD1C46068dAEa5Ebb0d3f55F6915B10648062B8"), Name: "mdex_bsc", PoolType: 0, Fee: 30},
		common.HexToAddress("0xd4ae6eCA985340Dd434D38F470aCCce4DC78D109"): {Factory: common.HexToAddress("0xAFD89d21BdB66d00817d4153E055830B1c2B3970"), Name: "thena_v1", PoolType: 2, Fee: 30},
	}

	ms.knownRouters = map[common.Address]string{
		// PancakeSwap
		common.HexToAddress("0x10ED43C718714eb63d5aA57B78B54704E256024E"): "PancakeSwap V2",
		common.HexToAddress("0x13f4EA83D0bd40E75C8222255bc855a974568Dd4"): "PancakeSwap SmartRouter",
		common.HexToAddress("0x1b81D678ffb9C0263b24A97847620C99d213eB14"): "PancakeSwap V3 Router",
		common.HexToAddress("0x556B9306565093C855AEA9AE92A594704c2Cd59e"): "PancakeSwap V3 SwapRouter",
		// Thena
		common.HexToAddress("0xd4ae6eCA985340Dd434D38F470aCCce4DC78D109"): "Thena V1",
		common.HexToAddress("0x327Dd3208f0bCF590A66110aCB6e5e6941A4EfA0"): "Thena Fusion Router",
		common.HexToAddress("0x8f8221aFbB33998d8584A2B05749bA73c37a938a"): "Thena V3 Router",
		// BiSwap
		common.HexToAddress("0x3a6d8cA21D1CF76F653A67577FA0D27453350dD8"): "BiSwap",
		// ApeSwap / now ApeBond
		common.HexToAddress("0xcF0feBd3f17CEf5b47b0cD257aCf6025c5BFf3b7"): "ApeSwap",
		// MDEX
		common.HexToAddress("0x7DAe51BD3E3376B8c7c4900E9107f12Be3AF536c"): "MDEX Router",
		// BabySwap
		common.HexToAddress("0x325E343f1dE602396E256B67eFd1F61C3A6B38Bd"): "BabySwap",
		// DODO
		common.HexToAddress("0x8F8Dd7DB1bDA5eD3da8C9daf3bfa471c12d58486"): "DODO V2 Proxy",
		common.HexToAddress("0x6B3D817814eABc984d51896b1015C0b89E9737Ca"): "DODO V1 Router",
		// SushiSwap
		common.HexToAddress("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506"): "SushiSwap",
		// Wombat
		common.HexToAddress("0x19609B03C976CCA288fbDae5c21d4290e9a4aDD7"): "Wombat Router",
		// KyberSwap
		common.HexToAddress("0x6131B5fae19EA4f9D964eAc0408E4408b66337b5"): "KyberSwap Aggregator",
		// 1inch
		common.HexToAddress("0x1111111254EEB25477B68fb85Ed929f73A960582"): "1inch V5",
		common.HexToAddress("0x111111125421cA6dc452d289314280a0f8842A65"): "1inch V6",
		// Uniswap V3 (deployed on BSC)
		common.HexToAddress("0xB971eF87ede563556b2ED4b1C0b0019111Dd85d2"): "Uniswap V3 BSC",
		// Aggregators
		common.HexToAddress("0xDEF171Fe48CF0115B1d80b88dc8eAB59176FEe57"): "ParaSwap V5",
		common.HexToAddress("0x6352a56caadC4F1E25CD6c75970Fa768A3304e64"): "OpenOcean",
		common.HexToAddress("0xDef1C0ded9bec7F1a1670819833240f027b25EfF"): "0x Exchange Proxy",
		common.HexToAddress("0x4f4Fd4290c9bB49764701803af6445c5b03E8f06"): "WOOFi",
		common.HexToAddress("0x89b8AA89FDd0507a99d334CBe3C808fAFC7d850E"): "Odos Router",
		common.HexToAddress("0xfEE7ADA0805420A24b7969Aee73FFE11C1FfBf42"): "Hashflow",
		common.HexToAddress("0x1A0A18AC4BECDDbd6389559687d1A73d8927E416"): "KyberSwap MetaAggregator",
		common.HexToAddress("0xe4c577Bdbf8F96C172ba3a0572bb09FecA386fc7"): "Odos V2",
		common.HexToAddress("0x1231DEB6f5749EF6cE6943a275A1D3E7486F4EaE"): "LI.FI Diamond",
		common.HexToAddress("0xCa423977156BB05b13A2BA3b76Bc5419E2fE9680"): "Symbiosis",
	}

	// Known swap method selectors
	ms.swapSelectors = map[[4]byte]string{
		// V2 swaps
		hexToSelector("0x38ed1739"): "swapExactTokensForTokens",
		hexToSelector("0x8803dbee"): "swapTokensForExactTokens",
		hexToSelector("0x7ff36ab5"): "swapExactETHForTokens",
		hexToSelector("0x18cbafe5"): "swapExactTokensForETH",
		hexToSelector("0xfb3bdb41"): "swapETHForExactTokens",
		hexToSelector("0x4a25d94a"): "swapTokensForExactETH",
		// V2 with supporting fee
		hexToSelector("0x5c11d795"): "swapExactTokensForTokensSupportingFeeOnTransferTokens",
		hexToSelector("0xb6f9de95"): "swapExactETHForTokensSupportingFeeOnTransferTokens",
		hexToSelector("0x791ac947"): "swapExactTokensForETHSupportingFeeOnTransferTokens",
		// V3 swaps
		hexToSelector("0x414bf389"): "exactInputSingle",
		hexToSelector("0xc04b8d59"): "exactInput",
		hexToSelector("0xdb3e2198"): "exactOutputSingle",
		hexToSelector("0xf28c0498"): "exactOutput",
		// Multicall
		hexToSelector("0xac9650d8"): "multicall",
		hexToSelector("0x5ae401dc"): "multicall(uint256,bytes[])",
		// 1inch aggregator
		hexToSelector("0x12aa3caf"): "swap_1inch",      // swap(IAggregationExecutor,(address,address,address,address,uint256,uint256,uint256),bytes,bytes)
		hexToSelector("0x0502b1c5"): "unoswap_1inch",   // unoswap(IERC20,uint256,uint256,uint256[])
		hexToSelector("0x2e95b6c8"): "unoswapV2_1inch", // unoswap(IERC20,uint256,uint256,uint256[])
		hexToSelector("0xe449022e"): "uniswapV3_1inch", // uniswapV3Swap(uint256,uint256,uint256[])
		// ParaSwap
		hexToSelector("0xa94e78ef"): "multiSwap_paraswap",  // multiSwap(Utils.SellData)
		hexToSelector("0x46c67b6d"): "megaSwap_paraswap",   // megaSwap(Utils.MegaSwapSellData)
		hexToSelector("0x54e3f31b"): "simpleSwap_paraswap", // simpleSwap(Utils.SimpleData)
		// OpenOcean
		hexToSelector("0x90411a32"): "swap_openocean", // swap(IOpenOceanCaller,(address,address,address,address,uint256,uint256,uint256,address,bytes),bytes)
	}

	return ms
}

// RebuildPairIndex rebuilds the pair→[]poolIdx index and route pool address set.
// Call this after pool sync completes and whenever pools/graph change.
func (ms *BSCMempoolScanner) RebuildPairIndex() {
	ms.executor.poolsMu.RLock()
	pools := ms.executor.pools
	ms.executor.poolsMu.RUnlock()

	idx := make(map[pairKey][]uint64, len(pools)/2)
	for i := range pools {
		p := &pools[i]
		if !p.Active {
			continue
		}
		key := makePairKey(p.Token0, p.Token1)
		idx[key] = append(idx[key], p.Index)
	}

	ms.pairIndexMu.Lock()
	ms.pairIndex = idx
	ms.pairIndexMu.Unlock()

	// Build route pool address set from graph's routePoolSet (pool indices → addresses).
	// Prefer mempoolGraph (has ~9000 route pools) over main graph (~755 route pools).
	mpGraph := ms.executor.mempoolGraph.Load()
	mainGraph := ms.executor.graph.Load()
	routeAddrs := make(map[common.Address]uint64)
	// First, add from mempoolGraph (larger set)
	if mpGraph != nil {
		rpSet := mpGraph.GetRoutePoolSet()
		if rpSet != nil {
			for i := range pools {
				if _, inRoutes := rpSet[pools[i].Index]; inRoutes {
					routeAddrs[pools[i].Pool] = pools[i].Index
				}
			}
		}
	}
	// Also add from main graph (in case it has pools not in mempoolGraph)
	if mainGraph != nil && mainGraph != mpGraph {
		rpSet := mainGraph.GetRoutePoolSet()
		if rpSet != nil {
			for i := range pools {
				if _, inRoutes := rpSet[pools[i].Index]; inRoutes {
					if _, already := routeAddrs[pools[i].Pool]; !already {
						routeAddrs[pools[i].Pool] = pools[i].Index
					}
				}
			}
		}
	}

	ms.routePoolAddrsMu.Lock()
	ms.routePoolAddrs = routeAddrs
	ms.routePoolAddrsMu.Unlock()

	logger.Info("[BSC-MP] Index rebuilt",
		logger.Int("pairs", len(idx)),
		logger.Int("route_pool_addrs", len(routeAddrs)),
		logger.Int("total_pools", len(pools)),
	)
}

// hexToSelector converts a hex string to a 4-byte selector.
func hexToSelector(hex string) [4]byte {
	hex = strings.TrimPrefix(hex, "0x")
	var sel [4]byte
	for i := 0; i < 4 && i*2 < len(hex); i++ {
		b := hexCharToByte(hex[i*2])<<4 | hexCharToByte(hex[i*2+1])
		sel[i] = b
	}
	return sel
}

func hexCharToByte(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10
	}
	return 0
}

// Start begins the mempool scanner.
func (ms *BSCMempoolScanner) Start(ctx context.Context) {
	logger.Info("[BSC-MP] Mempool scanner starting — waiting for pools...")

	// Wait until pools are loaded (pool sync completion)
	waitStart := time.Now()
	poolWaitTicker := time.NewTicker(500 * time.Millisecond)
	defer poolWaitTicker.Stop()
	for {
		ms.executor.poolsMu.RLock()
		n := len(ms.executor.pools)
		ms.executor.poolsMu.RUnlock()
		if n > 0 {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-poolWaitTicker.C:
		}
	}
	poolWaitTicker.Stop() // stop early, no longer needed

	// Build pair index for fast O(1) pool lookup
	ms.RebuildPairIndex()

	logger.Info("[BSC-MP] Mempool scanner ready",
		logger.String("waited", time.Since(waitStart).String()),
	)

	var wg sync.WaitGroup

	// Path 1: eth_subscribe("pendingTransactions")
	if ms.executor.config.Chains.BSC.Mempool.SubscribePending {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ms.subscriptionLoop(ctx)
		}()
	}

	// Path 2: txpool_content polling
	if ms.executor.config.Chains.BSC.Mempool.TxpoolPolling {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ms.txpoolPollingLoop(ctx)
		}()
	}

	// Pool discovery workers (3x): discover pools from no_pool swaps in background.
	// Multiple workers to handle burst of requests when many unknown tokens appear.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ms.poolDiscoveryWorker(ctx)
		}()
	}

	// Stats reporting
	wg.Add(1)
	go func() {
		defer wg.Done()
		ms.statsLoop(ctx)
	}()

	wg.Wait()
	logger.Info("[BSC-MP] Mempool scanner stopped")
}

// subscriptionLoop subscribes to pending transactions via eth_subscribe.
func (ms *BSCMempoolScanner) subscriptionLoop(ctx context.Context) {
	logger.Info("[BSC-MP] Subscription loop started")

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		err := ms.subscribePending(ctx)
		if err != nil {
			logger.Warn("[BSC-MP] Pending subscription error, reconnecting in 1s",
				logger.Err(err),
			)
			reconnTimer := time.NewTimer(1 * time.Second)
			select {
			case <-reconnTimer.C:
			case <-ctx.Done():
				reconnTimer.Stop()
				return
			}
		}
	}
}

// subscribePending subscribes to pending transaction hashes for real-time dedup.
// BSC geth only returns hashes (not full txs), so we just record them in seenTxs.
// The actual processing happens in txpool_content polling which has full tx objects
// and filters by router/pool address with zero extra RPC calls.
func (ms *BSCMempoolScanner) subscribePending(ctx context.Context) error {
	pool := ms.executor.evmClient.GetPool()
	if pool == nil {
		return nil
	}
	ethClient, err := pool.GetClient()
	if err != nil {
		return err
	}
	rpcClient := ethClient.Client()

	txHashCh := make(chan common.Hash, 1000)
	sub, err := rpcClient.EthSubscribe(ctx, txHashCh, "newPendingTransactions")
	if err != nil {
		return err
	}
	defer sub.Unsubscribe()

	logger.Info("[BSC-MP] Pending hash subscription active — dedup only, processing via txpool_content")

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-sub.Err():
			return err
		case <-txHashCh:
			ms.totalPending.Add(1)
			// Count only — txpool_content polling handles processing and dedup
		}
	}
}

// processDirectPoolTx processes a pending transaction calling one of our route pool contracts directly.
// Direct pool calls use swap(uint256,uint256,address,bytes) selector = 0x022c0d9f (UniswapV2 Pair).
func (ms *BSCMempoolScanner) processDirectPoolTx(ctx context.Context, tx *types.Transaction) {
	data := tx.Data()
	if len(data) < 4 {
		return
	}

	// UniswapV2 Pair.swap selector: 0x022c0d9f
	var sel [4]byte
	copy(sel[:], data[:4])
	swapSel := hexToSelector("0x022c0d9f")
	if sel != swapSel {
		return // not a swap call
	}

	ms.totalDirectPool.Add(1)
	to := tx.To()
	if to == nil {
		return
	}

	// Get pool info from our index
	ms.routePoolAddrsMu.RLock()
	poolIdx, ok := ms.routePoolAddrs[*to]
	ms.routePoolAddrsMu.RUnlock()
	if !ok {
		return
	}

	// Decode swap(uint256 amount0Out, uint256 amount1Out, address to, bytes data)
	calldata := data[4:]
	if len(calldata) < 128 { // 4 * 32 bytes
		return
	}

	amount0Out := new(big.Int).SetBytes(calldata[0:32])
	amount1Out := new(big.Int).SetBytes(calldata[32:64])

	// Get pool details to determine token pair
	ms.executor.poolsMu.RLock()
	var pool *OnchainPoolInfo
	for i := range ms.executor.pools {
		if ms.executor.pools[i].Index == poolIdx {
			p := ms.executor.pools[i]
			pool = &p
			break
		}
	}
	ms.executor.poolsMu.RUnlock()

	if pool == nil {
		return
	}

	// Determine swap direction and build PendingSwap
	var path []common.Address
	var amountIn *big.Int

	if amount0Out.Sign() > 0 {
		// Selling token1 → getting token0: path is [token1, token0]
		path = []common.Address{pool.Token1, pool.Token0}
		// estimate amountIn from reserves instead of using amountOut.
		// amountOut is the OUTPUT, not input. Use getAmountIn formula.
		amountIn = estimateAmountIn(amount0Out, pool, false) // selling token1
	} else if amount1Out.Sign() > 0 {
		// Selling token0 → getting token1: path is [token0, token1]
		path = []common.Address{pool.Token0, pool.Token1}
		amountIn = estimateAmountIn(amount1Out, pool, true) // selling token0
	} else {
		return
	}

	gasPrice := tx.GasPrice()
	if gasPrice == nil || gasPrice.Sign() == 0 {
		gasPrice = tx.GasFeeCap()
	}
	if gasPrice == nil {
		gasPrice = big.NewInt(3_000_000_000)
	}

	swap := &PendingSwap{
		TxHash:   tx.Hash(),
		Router:   *to,
		Method:   "direct_pool_swap",
		AmountIn: amountIn,
		Path:     path,
		GasPrice: gasPrice,
	}

	signer := types.LatestSignerForChainID(tx.ChainId())
	sender, err := types.Sender(signer, tx)
	if err == nil {
		swap.Sender = sender
	}

	txHash := tx.Hash()
	logger.Info("[BSC-MP] Direct pool swap detected",
		logger.String("tx", txHash.Hex()[:18]),
		logger.String("pool", to.Hex()[:10]),
		logger.Uint64("pool_idx", poolIdx),
		logger.String("amount_in", amountIn.String()),
		logger.Int("path_len", len(path)),
	)

	ms.evaluateSwapOpportunity(ctx, swap)
}

// estimateAmountIn estimates the input amount from a V2 swap output using the getAmountIn formula.
// zeroForOne=true means token0→token1 (so reserveIn=reserve0, reserveOut=reserve1).
func estimateAmountIn(amountOut *big.Int, pool *OnchainPoolInfo, zeroForOne bool) *big.Int {
	if pool == nil || amountOut == nil || amountOut.Sign() <= 0 {
		return amountOut // fallback
	}
	// We need reserves — but pool only has static info, not reserves.
	// Without reserves we can't compute exact amountIn.
	// Best approximation: amountIn ≈ amountOut * 10000 / (10000 - fee) — assumes small swap.
	fee := int64(pool.Fee)
	if fee == 0 {
		fee = 25
	}
	// amountIn = amountOut * 10000 / (10000 - fee) + 1
	num := new(big.Int).Mul(amountOut, big.NewInt(10000))
	den := big.NewInt(10000 - fee)
	result := new(big.Int).Div(num, den)
	result.Add(result, big.NewInt(1))
	return result
}

// evaluateSwapOpportunity runs backrun and sandwich evaluation on a decoded swap.
func (ms *BSCMempoolScanner) evaluateSwapOpportunity(ctx context.Context, swap *PendingSwap) {
	txHash := swap.TxHash

	// Honeypot filter: skip if any non-base token in the path is blacklisted
	if ms.isSwapPathBlacklisted(swap) {
		return
	}

	// Strategy 1: Backrun — find arb after victim's swap changes reserves (graph routes)
	backrunOpp := ms.findBackrunOpportunity(swap)
	if backrunOpp != nil {
		ms.totalArbs.Add(1)
		logger.Info("[BSC-MP] Backrun opportunity found",
			logger.String("victim_tx", txHash.Hex()),
			logger.String("route", backrunOpp.Route),
			logger.String("profit_usd", backrunOpp.ProfitUSD.String()),
		)
		ms.executeBackrun(backrunOpp, swap.GasPrice)
		return // don't also sandwich
	}

	// Strategy 1b: Direct cross-DEX backrun — simple 2-pool arb for each hop
	crossDeXOpp := ms.findDirectCrossDeXBackrun(swap)
	if crossDeXOpp != nil {
		ms.totalArbs.Add(1)
		logger.Info("[BSC-MP] Cross-DEX backrun found",
			logger.String("victim_tx", txHash.Hex()),
			logger.String("route", crossDeXOpp.Route),
			logger.String("profit_usd", crossDeXOpp.ProfitUSD.String()),
		)
		ms.executeBackrun(crossDeXOpp, swap.GasPrice)
		return
	}

	// Strategy 2: Sandwich — frontrun + backrun victim's swap
	sandwichOpp := ms.findSandwichOpportunity(swap)
	if sandwichOpp != nil {
		ms.totalArbs.Add(1)
		logger.Info("[BSC-MP] Sandwich opportunity found",
			logger.String("victim_tx", txHash.Hex()),
			logger.String("profit_usd", sandwichOpp.ProfitUSD.String()),
			logger.String("frontrun_amount", sandwichOpp.FrontrunAmount.String()),
		)
		ms.executeSandwich(ctx, sandwichOpp, swap.GasPrice)
	}
}

//  SWAP CALLDATA DECODING

// decodeSwapCalldata extracts amountIn and path from V2 router swap calldata.
func (ms *BSCMempoolScanner) decodeSwapCalldata(tx *types.Transaction, method string) *PendingSwap {
	data := tx.Data()
	if len(data) < 4 {
		return nil
	}

	// Use effective gas price: GasFeeCap for EIP-1559 txs, GasPrice for legacy
	gasPrice := tx.GasPrice()
	if gasPrice == nil || gasPrice.Sign() == 0 {
		gasPrice = tx.GasFeeCap()
	}
	if gasPrice == nil {
		gasPrice = big.NewInt(3_000_000_000) // 3 gwei fallback
	}

	swap := &PendingSwap{
		TxHash:   tx.Hash(),
		Method:   method,
		GasPrice: gasPrice,
	}

	// Parse sender from tx (V value for chain ID)
	signer := types.LatestSignerForChainID(tx.ChainId())
	sender, err := types.Sender(signer, tx)
	if err == nil {
		swap.Sender = sender
	}

	calldata := data[4:] // skip selector

	switch method {
	case "swapExactTokensForTokens",
		"swapExactTokensForETH",
		"swapExactTokensForTokensSupportingFeeOnTransferTokens",
		"swapExactTokensForETHSupportingFeeOnTransferTokens":
		// Layout: amountIn(32) | amountOutMin(32) | pathOffset(32) | to(32) | deadline(32) | pathLen(32) | path...
		if len(calldata) < 160 { // 5*32 minimum
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[:32])
		// pathOffset is at calldata[64:96], typically = 160 (0xa0)
		pathOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	case "swapExactETHForTokens",
		"swapExactETHForTokensSupportingFeeOnTransferTokens":
		// Layout: amountOutMin(32) | pathOffset(32) | to(32) | deadline(32) | pathLen(32) | path...
		// amountIn = msg.value
		if len(calldata) < 128 { // 4*32 minimum
			return nil
		}
		swap.AmountIn = tx.Value()
		pathOffset := int(new(big.Int).SetBytes(calldata[32:64]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	case "swapTokensForExactTokens",
		"swapTokensForExactETH":
		// Layout: amountOut(32) | amountInMax(32) | pathOffset(32) | to(32) | deadline(32) | pathLen(32) | path...
		if len(calldata) < 160 {
			return nil
		}
		// For exact-output swaps, use amountInMax as upper bound
		swap.AmountIn = new(big.Int).SetBytes(calldata[32:64])
		pathOffset := int(new(big.Int).SetBytes(calldata[64:96]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	case "swapETHForExactTokens":
		// Layout: amountOut(32) | pathOffset(32) | to(32) | deadline(32) | pathLen(32) | path...
		if len(calldata) < 128 {
			return nil
		}
		swap.AmountIn = tx.Value()
		pathOffset := int(new(big.Int).SetBytes(calldata[32:64]).Int64())
		swap.Path = decodeV2Path(calldata, pathOffset)

	case "exactInputSingle":
		// V3 ExactInputSingleParams: tokenIn(32) | tokenOut(32) | fee(32) | recipient(32) | deadline(32) | amountIn(32) | amountOutMin(32) | sqrtPriceLimitX96(32)
		if len(calldata) < 256 { // 8*32
			return nil
		}
		tokenIn := common.BytesToAddress(calldata[0:32])
		tokenOut := common.BytesToAddress(calldata[32:64])
		swap.AmountIn = new(big.Int).SetBytes(calldata[160:192])
		swap.Path = []common.Address{tokenIn, tokenOut}

	case "exactOutputSingle":
		// V3 ExactOutputSingleParams: tokenIn(32) | tokenOut(32) | fee(32) | recipient(32) | deadline(32) | amountOut(32) | amountInMaximum(32) | sqrtPriceLimitX96(32)
		if len(calldata) < 256 {
			return nil
		}
		tokenIn := common.BytesToAddress(calldata[0:32])
		tokenOut := common.BytesToAddress(calldata[32:64])
		swap.AmountIn = new(big.Int).SetBytes(calldata[192:224]) // amountInMaximum
		swap.Path = []common.Address{tokenIn, tokenOut}

	case "exactInput":
		// V3 ExactInputParams: path(dynamic) | recipient(32) | deadline(32) | amountIn(32) | amountOutMin(32)
		// path is packed: token0(20) | fee(3) | token1(20) | fee(3) | token2(20) ...
		if len(calldata) < 160 {
			return nil
		}
		// pathOffset at calldata[0:32]
		pathOffset := int(new(big.Int).SetBytes(calldata[0:32]).Int64())
		swap.AmountIn = new(big.Int).SetBytes(calldata[96:128])
		swap.Path = decodeV3PackedPath(calldata, pathOffset)

	case "exactOutput":
		// V3 ExactOutputParams: path(dynamic) | recipient(32) | deadline(32) | amountOut(32) | amountInMaximum(32)
		if len(calldata) < 160 {
			return nil
		}
		pathOffset := int(new(big.Int).SetBytes(calldata[0:32]).Int64())
		swap.AmountIn = new(big.Int).SetBytes(calldata[128:160]) // amountInMaximum
		// V3 exactOutput path is REVERSED (tokenOut first)
		reversedPath := decodeV3PackedPath(calldata, pathOffset)
		if len(reversedPath) > 0 {
			// Reverse the path
			for i, j := 0, len(reversedPath)-1; i < j; i, j = i+1, j-1 {
				reversedPath[i], reversedPath[j] = reversedPath[j], reversedPath[i]
			}
		}
		swap.Path = reversedPath

	case "multicall", "multicall(uint256,bytes[])":
		// Multicall: unpack inner calls and find the first V2/V3 swap
		decoded := ms.decodeMulticall(tx)
		if decoded != nil {
			return decoded
		}
		return nil

	case "swap_1inch":
		// 1inch V5/V6 swap(IAggregationExecutor executor, SwapDescription desc, bytes permit, bytes data)
		// SwapDescription layout at offset 32: srcToken(32) | dstToken(32) | srcReceiver(32) | dstReceiver(32) | amount(32) | ...
		if len(calldata) < 320 { // executor(32) + desc offset(32) + desc fields
			return nil
		}
		descOffset := int(new(big.Int).SetBytes(calldata[32:64]).Int64())
		if descOffset < 0 || descOffset+160 > len(calldata) {
			return nil
		}
		srcToken := common.BytesToAddress(calldata[descOffset : descOffset+32])
		dstToken := common.BytesToAddress(calldata[descOffset+32 : descOffset+64])
		amount := new(big.Int).SetBytes(calldata[descOffset+128 : descOffset+160])
		swap.Path = []common.Address{srcToken, dstToken}
		swap.AmountIn = amount
		// Replace zero-address with WBNB (1inch uses address(0) for native BNB)
		if swap.Path[0] == (common.Address{}) {
			swap.Path[0] = bscWBNB
			swap.AmountIn = tx.Value()
		}
		if swap.Path[len(swap.Path)-1] == (common.Address{}) {
			swap.Path[len(swap.Path)-1] = bscWBNB
		}

	case "unoswap_1inch", "unoswapV2_1inch":
		// 1inch unoswap(IERC20 srcToken, uint256 amount, uint256 minReturn, uint256[] pools)
		if len(calldata) < 128 {
			return nil
		}
		srcToken := common.BytesToAddress(calldata[0:32])
		swap.AmountIn = new(big.Int).SetBytes(calldata[32:64])
		// Can't reliably determine dstToken from pools array — use heuristic
		swap.Path = ms.extractAggregatorPath(calldata, srcToken, tx.Value())

	case "uniswapV3_1inch":
		// 1inch uniswapV3Swap(uint256 amount, uint256 minReturn, uint256[] pools)
		if len(calldata) < 96 {
			return nil
		}
		swap.AmountIn = new(big.Int).SetBytes(calldata[0:32])
		// Heuristic path extraction
		swap.Path = ms.extractAggregatorPath(calldata, common.Address{}, tx.Value())

	case "simpleSwap_paraswap":
		// ParaSwap simpleSwap(SimpleData): fromToken(32) | toToken(32) | fromAmount(32) | toAmount(32) | ...
		if len(calldata) < 160 {
			return nil
		}
		// SimpleData is ABI-encoded at an offset
		dataOffset := int(new(big.Int).SetBytes(calldata[0:32]).Int64())
		if dataOffset < 0 || dataOffset+128 > len(calldata) {
			return nil
		}
		srcToken := common.BytesToAddress(calldata[dataOffset : dataOffset+32])
		dstToken := common.BytesToAddress(calldata[dataOffset+32 : dataOffset+64])
		amount := new(big.Int).SetBytes(calldata[dataOffset+64 : dataOffset+96])
		swap.Path = []common.Address{srcToken, dstToken}
		swap.AmountIn = amount
		// ParaSwap uses 0xEeeee... for native BNB
		paraswapNative := common.HexToAddress("0xEeeeeEeeeEeEeeEeEeEeeEEEeeeeEeeeeeeeEEeE")
		if swap.Path[0] == paraswapNative || swap.Path[0] == (common.Address{}) {
			swap.Path[0] = bscWBNB
			swap.AmountIn = tx.Value()
		}
		if swap.Path[len(swap.Path)-1] == paraswapNative || swap.Path[len(swap.Path)-1] == (common.Address{}) {
			swap.Path[len(swap.Path)-1] = bscWBNB
		}

	case "multiSwap_paraswap", "megaSwap_paraswap":
		// ParaSwap multiSwap/megaSwap: complex nested struct. Extract srcToken + dstToken from first fields.
		if len(calldata) < 128 {
			return nil
		}
		// SellData at offset: fromToken(32) | fromAmount(32) | toAmount(32) | ... | path(dynamic)
		dataOffset := int(new(big.Int).SetBytes(calldata[0:32]).Int64())
		if dataOffset < 0 || dataOffset+96 > len(calldata) {
			return nil
		}
		srcToken := common.BytesToAddress(calldata[dataOffset : dataOffset+32])
		amount := new(big.Int).SetBytes(calldata[dataOffset+32 : dataOffset+64])
		// dstToken is deeper in struct — use heuristic
		swap.AmountIn = amount
		swap.Path = ms.extractAggregatorPath(calldata, srcToken, tx.Value())

	case "swap_openocean":
		// OpenOcean swap(IOpenOceanCaller caller, SwapDescription desc, bytes data)
		// SwapDescription: srcToken(32) | dstToken(32) | srcReceiver(32) | dstReceiver(32) | amount(32) | ...
		if len(calldata) < 256 {
			return nil
		}
		descOffset := int(new(big.Int).SetBytes(calldata[32:64]).Int64())
		if descOffset < 0 || descOffset+160 > len(calldata) {
			return nil
		}
		srcToken := common.BytesToAddress(calldata[descOffset : descOffset+32])
		dstToken := common.BytesToAddress(calldata[descOffset+32 : descOffset+64])
		amount := new(big.Int).SetBytes(calldata[descOffset+128 : descOffset+160])
		swap.Path = []common.Address{srcToken, dstToken}
		swap.AmountIn = amount
		// OpenOcean native: 0xEeee...
		openoceanNative := common.HexToAddress("0xEeeeeEeeeEeEeeEeEeEeeEEEeeeeEeeeeeeeEEeE")
		if swap.Path[0] == openoceanNative || swap.Path[0] == (common.Address{}) {
			swap.Path[0] = bscWBNB
			swap.AmountIn = tx.Value()
		}
		if swap.Path[len(swap.Path)-1] == openoceanNative || swap.Path[len(swap.Path)-1] == (common.Address{}) {
			swap.Path[len(swap.Path)-1] = bscWBNB
		}

	default:
		return nil
	}

	if swap.AmountIn == nil || swap.AmountIn.Sign() <= 0 || len(swap.Path) < 2 {
		return nil
	}

	return swap
}

// decodeV2Path extracts the address[] path from V2 swap calldata at the given offset.
func decodeV2Path(calldata []byte, pathOffset int) []common.Address {
	if pathOffset < 0 || pathOffset+32 > len(calldata) {
		return nil
	}

	pathLen := int(new(big.Int).SetBytes(calldata[pathOffset : pathOffset+32]).Int64())
	if pathLen < 2 || pathLen > 10 {
		return nil // sanity check
	}

	pathStart := pathOffset + 32
	if pathStart+pathLen*32 > len(calldata) {
		return nil
	}

	path := make([]common.Address, pathLen)
	for i := 0; i < pathLen; i++ {
		offset := pathStart + i*32
		path[i] = common.BytesToAddress(calldata[offset : offset+32])
	}
	return path
}

// decodeV3PackedPath decodes a V3 packed path (token0(20)|fee(3)|token1(20)|fee(3)|...).
func decodeV3PackedPath(calldata []byte, pathOffset int) []common.Address {
	if pathOffset < 0 || pathOffset+32 > len(calldata) {
		return nil
	}

	// First word at offset = path length in bytes
	pathLen := int(new(big.Int).SetBytes(calldata[pathOffset : pathOffset+32]).Int64())
	pathStart := pathOffset + 32
	if pathStart+pathLen > len(calldata) {
		return nil
	}
	pathData := calldata[pathStart : pathStart+pathLen]

	// Packed format: address(20) | fee(3) | address(20) | fee(3) | ...
	// Each segment = 23 bytes. Minimum path = 43 bytes (2 tokens + 1 fee).
	if len(pathData) < 43 {
		return nil
	}

	var addresses []common.Address
	pos := 0
	for pos+20 <= len(pathData) {
		addr := common.BytesToAddress(pathData[pos : pos+20])
		addresses = append(addresses, addr)
		pos += 20
		if pos+3 <= len(pathData) {
			pos += 3 // skip fee
		} else {
			break
		}
	}

	if len(addresses) < 2 {
		return nil
	}
	return addresses
}

// extractAggregatorPath attempts to extract a 2-token swap path from aggregator calldata
// by scanning for known base token addresses. This is a heuristic fallback for complex
// aggregator encodings (1inch unoswap, ParaSwap multiSwap) where we can't fully decode.
// srcToken may be zero-address if unknown. Returns path or nil.
func (ms *BSCMempoolScanner) extractAggregatorPath(calldata []byte, srcToken common.Address, value *big.Int) []common.Address {
	// Known BSC base tokens to scan for in calldata (left-padded to 32 bytes)
	baseTokens := []common.Address{
		bscWBNB,
		common.HexToAddress("0x55d398326f99059fF775485246999027B3197955"), // USDT
		common.HexToAddress("0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d"), // USDC
		common.HexToAddress("0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56"), // BUSD
		common.HexToAddress("0x0E09FaBB73Bd3Ade0a17ECC321fD13a19e81cE82"), // CAKE
		common.HexToAddress("0x2170Ed0880ac9A755fd29B2688956BD959F933F8"), // ETH
		common.HexToAddress("0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c"), // BTCB
	}

	var found []common.Address
	seen := make(map[common.Address]bool)

	// If srcToken is known and non-zero, start with it
	if srcToken != (common.Address{}) {
		found = append(found, srcToken)
		seen[srcToken] = true
	} else if value != nil && value.Sign() > 0 {
		// Native BNB swap → srcToken = WBNB
		found = append(found, bscWBNB)
		seen[bscWBNB] = true
	}

	// Scan calldata for 32-byte left-padded addresses of known tokens
	for offset := 0; offset+32 <= len(calldata); offset += 32 {
		addr := common.BytesToAddress(calldata[offset : offset+32])
		if addr == (common.Address{}) || seen[addr] {
			continue
		}
		for _, base := range baseTokens {
			if addr == base {
				found = append(found, addr)
				seen[addr] = true
				break
			}
		}
		if len(found) >= 2 {
			break
		}
	}

	if len(found) < 2 {
		return nil
	}
	return found[:2]
}

// decodeMulticall unpacks a multicall and finds the first decodable V2/V3 swap inside.
func (ms *BSCMempoolScanner) decodeMulticall(tx *types.Transaction) *PendingSwap {
	data := tx.Data()
	if len(data) < 4 {
		return nil
	}
	calldata := data[4:]

	// multicall(uint256,bytes[]) — deadline(32) | offset(32) | length(32) | calls...
	// multicall(bytes[]) — offset(32) | length(32) | calls...
	var bytesArrayOffset int

	if len(calldata) >= 64 {
		// Determine if first arg is deadline (uint256) or offset
		firstWord := new(big.Int).SetBytes(calldata[0:32])
		if firstWord.Cmp(big.NewInt(1_000_000_000)) > 0 {
			// Likely a deadline (> 1e9), so multicall(uint256,bytes[])
			bytesArrayOffset = int(new(big.Int).SetBytes(calldata[32:64]).Int64())
		} else {
			// multicall(bytes[]) — first word is offset to bytes[]
			bytesArrayOffset = int(firstWord.Int64())
		}
	} else {
		return nil
	}

	if bytesArrayOffset < 0 || bytesArrayOffset+32 > len(calldata) {
		return nil
	}

	numCalls := int(new(big.Int).SetBytes(calldata[bytesArrayOffset : bytesArrayOffset+32]).Int64())
	if numCalls < 1 || numCalls > 20 {
		return nil
	}

	// Parse each inner call
	offsetsStart := bytesArrayOffset + 32
	for i := 0; i < numCalls; i++ {
		offsetPos := offsetsStart + i*32
		if offsetPos+32 > len(calldata) {
			break
		}
		innerOffset := bytesArrayOffset + 32 + int(new(big.Int).SetBytes(calldata[offsetPos:offsetPos+32]).Int64())
		if innerOffset+32 > len(calldata) {
			break
		}
		innerLen := int(new(big.Int).SetBytes(calldata[innerOffset : innerOffset+32]).Int64())
		innerData := calldata[innerOffset+32:]
		if innerLen < 4 || innerLen > len(innerData) {
			continue
		}
		innerData = innerData[:innerLen]

		// Check selector
		var sel [4]byte
		copy(sel[:], innerData[:4])
		methodName, isSwap := ms.swapSelectors[sel]
		if !isSwap {
			continue
		}

		// Build a synthetic tx with the inner calldata for decoding
		// We reuse decodeSwapCalldata by creating a temp transaction with inner data
		// But simpler: just decode the inner calldata directly
		innerCalldata := innerData[4:]
		gasPrice := tx.GasPrice()
		if gasPrice == nil || gasPrice.Sign() == 0 {
			gasPrice = tx.GasFeeCap()
		}
		if gasPrice == nil {
			gasPrice = big.NewInt(3_000_000_000)
		}

		swap := &PendingSwap{
			TxHash:   tx.Hash(),
			Method:   methodName,
			GasPrice: gasPrice,
		}
		signer := types.LatestSignerForChainID(tx.ChainId())
		sender, err := types.Sender(signer, tx)
		if err == nil {
			swap.Sender = sender
		}

		switch methodName {
		case "swapExactTokensForTokens",
			"swapExactTokensForETH",
			"swapExactTokensForTokensSupportingFeeOnTransferTokens",
			"swapExactTokensForETHSupportingFeeOnTransferTokens":
			if len(innerCalldata) < 160 {
				continue
			}
			swap.AmountIn = new(big.Int).SetBytes(innerCalldata[:32])
			pathOffset := int(new(big.Int).SetBytes(innerCalldata[64:96]).Int64())
			swap.Path = decodeV2Path(innerCalldata, pathOffset)

		case "swapExactETHForTokens",
			"swapExactETHForTokensSupportingFeeOnTransferTokens":
			if len(innerCalldata) < 128 {
				continue
			}
			swap.AmountIn = tx.Value()
			pathOffset := int(new(big.Int).SetBytes(innerCalldata[32:64]).Int64())
			swap.Path = decodeV2Path(innerCalldata, pathOffset)

		case "exactInputSingle":
			if len(innerCalldata) < 256 {
				continue
			}
			tokenIn := common.BytesToAddress(innerCalldata[0:32])
			tokenOut := common.BytesToAddress(innerCalldata[32:64])
			swap.AmountIn = new(big.Int).SetBytes(innerCalldata[160:192])
			swap.Path = []common.Address{tokenIn, tokenOut}

		case "exactInput":
			if len(innerCalldata) < 160 {
				continue
			}
			pathOffset := int(new(big.Int).SetBytes(innerCalldata[0:32]).Int64())
			swap.AmountIn = new(big.Int).SetBytes(innerCalldata[96:128])
			swap.Path = decodeV3PackedPath(innerCalldata, pathOffset)

		default:
			continue
		}

		if swap.AmountIn != nil && swap.AmountIn.Sign() > 0 && len(swap.Path) >= 2 {
			return swap
		}
	}

	return nil
}

// isSwapPathBlacklisted checks if any non-base token in the swap path is blacklisted (honeypot).
// Uses the unified blacklist snapshot (permanent + temp + dynamic) from the executor.
func (ms *BSCMempoolScanner) isSwapPathBlacklisted(swap *PendingSwap) bool {
	if len(swap.Path) == 0 {
		return false
	}

	// Get blacklist snapshot
	bl := ms.executor.getBlacklistSnapshot()
	if len(bl) == 0 {
		return false
	}

	// Get base tokens to skip them (base tokens should never be considered honeypots)
	graph := ms.executor.graph.Load()
	baseTokens := make(map[common.Address]struct{})
	if graph != nil {
		for _, base := range graph.baseTokens {
			baseTokens[base] = struct{}{}
		}
	}

	for _, token := range swap.Path {
		if _, isBase := baseTokens[token]; isBase {
			continue
		}
		if _, blocked := bl[token]; blocked {
			return true
		}
	}
	return false
}

// estimateSwapValueUSD estimates the USD value of a pending swap, accounting for
// approximate price impact on the first hop. For large swaps relative to pool reserves,
// the spot price overestimates the effective value — we apply a slippage haircut.
func (ms *BSCMempoolScanner) estimateSwapValueUSD(swap *PendingSwap) decimal.Decimal {
	if swap.AmountIn == nil || len(swap.Path) == 0 {
		return decimal.Zero
	}

	oracle := ms.executor.priceOracle
	if oracle == nil {
		return decimal.Zero
	}

	tokenIn := swap.Path[0]
	priceUSD := oracle.GetPrice(tokenIn)
	if priceUSD.IsZero() {
		return decimal.Zero
	}

	// Use real decimals from graph (e.g. DOGE=8, not all are 18)
	graph := ms.executor.graph.Load()
	dec := uint8(18)
	if graph != nil {
		dec = graph.GetTokenDecimals(tokenIn)
	}
	amountDec := decimal.NewFromBigInt(swap.AmountIn, 0)
	spotValueUSD := amountDec.Div(decimalScale(dec)).Mul(priceUSD)

	// Apply approximate slippage haircut based on first hop pool reserves.
	// Price impact ≈ amountIn / reserveIn for constant-product AMM.
	// Effective value ≈ spotValue * (1 - amountIn / reserveIn)
	if len(swap.Path) >= 2 {
		// Use cached maps instead of O(N) rebuild per swap
		reserveMap, poolMap := ms.getCachedMaps()

		_, pool, res := ms.findBestPoolForPair(swap.Path[0], swap.Path[1], poolMap, reserveMap)
		if pool != nil && res != nil {
			zeroForOne := pool.Token0 == swap.Path[0]
			var reserveIn *big.Int
			if zeroForOne {
				reserveIn = res.Reserve0
			} else {
				reserveIn = res.Reserve1
			}
			if reserveIn != nil && reserveIn.Sign() > 0 {
				// impact = amountIn / reserveIn (capped at 0.50 to avoid negative values)
				impactDec := decimal.NewFromBigInt(swap.AmountIn, 0).Div(decimal.NewFromBigInt(reserveIn, 0))
				if impactDec.GreaterThan(decimal.NewFromFloat(0.50)) {
					impactDec = decimal.NewFromFloat(0.50)
				}
				// Effective value = spotValue * (1 - impact)
				spotValueUSD = spotValueUSD.Mul(decimal.NewFromInt(1).Sub(impactDec))
			}
		}
	}

	return spotValueUSD
}

//  BACKRUN — Flash loan arb after victim's swap changes reserves

// findBackrunOpportunity simulates the victim's swap impact on reserves,
// then runs the graph evaluator to find arbitrage opportunities in the post-swap state.
func (ms *BSCMempoolScanner) findBackrunOpportunity(swap *PendingSwap) *BSCOpportunity {
	// Use mempoolGraph (unfiltered, ~9000 route pools) for route matching.
	// The main graph is liquidity-filtered to ~755 route pools — too few for mempool.
	// Fall back to main graph if mempoolGraph not available.
	graph := ms.executor.mempoolGraph.Load()
	if graph == nil || graph.GetRouteCount() == 0 {
		graph = ms.executor.graph.Load()
	}
	if graph == nil || graph.GetRouteCount() == 0 {
		ms.totalNoGraph.Add(1)
		return nil
	}

	// Use cached maps (refreshed every 2s) instead of O(N) copy+rebuild per swap
	reserveMap, poolMap := ms.getCachedMaps()
	if len(reserveMap) == 0 || len(poolMap) == 0 {
		ms.totalNoReserves.Add(1)
		return nil
	}

	// Simulate victim's swap on affected reserves + collect affected pool indices
	modifiedReserveMap, affectedPools := ms.applySwapImpactWithPools(swap, reserveMap, poolMap)
	if modifiedReserveMap == nil {
		ms.totalNoPool.Add(1)

		// Trigger async pool discovery for unknown token pairs
		ms.triggerPoolDiscovery(swap)

		// Diagnostic: why can't we find the pool?
		if ms.totalNoPool.Load()%5 == 1 { // Log every 5th
			graph := ms.executor.graph.Load()
			for i := 0; i < len(swap.Path)-1; i++ {
				tokenA, tokenB := swap.Path[i], swap.Path[i+1]
				key := makePairKey(tokenA, tokenB)
				ms.pairIndexMu.RLock()
				candidates := ms.pairIndex[key]
				ms.pairIndexMu.RUnlock()

				hasReserves := 0
				for _, idx := range candidates {
					if r, ok := reserveMap[idx]; ok && r.Reserve0 != nil && r.Reserve1 != nil {
						hasReserves++
					}
				}
				symA, symB := tokenShortLabel(tokenA, graph), tokenShortLabel(tokenB, graph)
				logger.Info("[BSC-MP] no_pool diagnostic",
					logger.String("tokenA", symA),
					logger.String("tokenB", symB),
					logger.String("addrA", tokenA.Hex()[:10]),
					logger.String("addrB", tokenB.Hex()[:10]),
					logger.Int("pair_index_candidates", len(candidates)),
					logger.Int("with_reserves", hasReserves),
					logger.Int("total_reserves", len(reserveMap)),
					logger.Int("total_pools", len(poolMap)),
					logger.String("method", swap.Method),
					logger.String("amount_in", swap.AmountIn.String()),
				)
			}
		}
		return nil // couldn't simulate — pool not found
	}

	// Find which routes pass through affected pools (read-only, no cache invalidation)
	routeIndices := graph.GetRoutesForPools(affectedPools)

	if len(routeIndices) == 0 {
		ms.totalNoRoutes.Add(1)
		return nil
	}

	ms.totalEvaluated.Add(uint64(len(routeIndices)))

	// Evaluate only affected routes on modified reserves (thread-safe, no cache interference)
	opps := graph.EvaluateRoutesForMempool(
		modifiedReserveMap,
		poolMap,
		ms.executor.minProfitUSD,
		ms.executor.maxGasPrice,
		routeIndices,
	)

	if len(opps) == 0 {
		return nil
	}

	best := &opps[0]
	best.StrategyType = "backrun"
	best.VictimTxHash = swap.TxHash

	// Collect post-victim reserve overrides for V2/V3/Solidly pools (for eth_call simulation).
	for _, pidx := range affectedPools {
		pool := poolMap[pidx]
		if pool == nil || pool.PoolType > 2 { // skip DODO (3) and unknown
			continue
		}
		modRes, ok := modifiedReserveMap[pidx]
		if !ok {
			continue
		}
		switch pool.PoolType {
		case 0, 2: // V2 / Solidly — slot 8 override (R0/R1)
			if modRes.Reserve0 != nil && modRes.Reserve1 != nil {
				best.VictimOverrides = append(best.VictimOverrides, VictimPoolOverride{
					Pool:     pool.Pool,
					PoolType: pool.PoolType,
					Reserve0: new(big.Int).Set(modRes.Reserve0),
					Reserve1: new(big.Int).Set(modRes.Reserve1),
				})
			}
		case 1: // V3 — slot 0 (sqrtPriceX96+tick) + slot 4 (liquidity)
			if modRes.SqrtPriceX96 != nil && modRes.Liquidity != nil {
				best.VictimOverrides = append(best.VictimOverrides, VictimPoolOverride{
					Pool:         pool.Pool,
					PoolType:     1,
					SqrtPriceX96: new(big.Int).Set(modRes.SqrtPriceX96),
					Tick:         modRes.Tick,
					Liquidity:    new(big.Int).Set(modRes.Liquidity),
				})
			}
		}
	}

	return best
}

//  DIRECT CROSS-DEX BACKRUN — Simple pairwise arb between two pools of the same pair
//
//  When victim swaps tokenA→tokenB on pool X:
//    1. Pool X price moves: tokenB becomes more expensive (less tokenB per tokenA)
//    2. Other pool Y for same pair: price unchanged (tokenB still cheap)
//    3. Arb: flash tokenA → buy tokenB on Y (cheap) → sell tokenB on X (expensive) → profit
//
//  This is the core mempool-based backrun strategy described by the user.

// findDirectCrossDeXBackrun performs a direct pairwise cross-DEX backrun check.
// For each hop in the victim's path, finds all pools for that pair and checks
// if a simple 2-pool arb exists after the victim's swap moves the price on one pool.
func (ms *BSCMempoolScanner) findDirectCrossDeXBackrun(swap *PendingSwap) *BSCOpportunity {
	if len(swap.Path) < 2 {
		return nil
	}

	ms.totalCrossDeX.Add(1)

	// Use cached maps instead of O(N) copy+rebuild per swap
	reserveMap, poolMap := ms.getCachedMaps()
	if len(reserveMap) == 0 || len(poolMap) == 0 {
		return nil
	}

	var bestOpp *BSCOpportunity

	// Check each hop in the victim's swap path
	for hopIdx := 0; hopIdx < len(swap.Path)-1; hopIdx++ {
		tokenIn := swap.Path[hopIdx]
		tokenOut := swap.Path[hopIdx+1]

		// Find all pools for this pair
		key := makePairKey(tokenIn, tokenOut)
		ms.pairIndexMu.RLock()
		candidates := ms.pairIndex[key]
		ms.pairIndexMu.RUnlock()

		if len(candidates) < 2 {
			ms.totalCrossDeXNoPair.Add(1)
			continue // need 2+ pools for cross-DEX arb
		}

		// Collect valid pools with reserves (V2, V3, Solidly), sorted by liquidity desc.
		// V3 pools use virtual reserves (computed from sqrtPriceX96/liquidity in event handler).
		type poolEntry struct {
			idx  uint64
			pool *OnchainPoolInfo
			res  *OnchainReserveData
			liq  *big.Int
		}
		var validPools []poolEntry

		for _, idx := range candidates {
			pool, ok := poolMap[idx]
			if !ok || !pool.Active {
				continue
			}
			// Only V2 (0), V3 (1), Solidly (2) — skip DODO (3) and unknown types
			if pool.PoolType > 2 {
				continue
			}
			res, ok := reserveMap[idx]
			if !ok || res.Reserve0 == nil || res.Reserve1 == nil {
				continue
			}
			if res.Reserve0.Sign() <= 0 || res.Reserve1.Sign() <= 0 {
				continue
			}
			liq := new(big.Int).Add(res.Reserve0, res.Reserve1)
			validPools = append(validPools, poolEntry{idx, pool, res, liq})
		}

		if len(validPools) < 2 {
			ms.totalCrossDeXNoPair.Add(1)
			continue
		}

		// Sort by liquidity desc — victim likely trades on highest-liquidity pool
		sort.Slice(validPools, func(i, j int) bool {
			return validPools[i].liq.Cmp(validPools[j].liq) > 0
		})

		// Assume victim trades on the highest-liquidity pool
		victimEntry := validPools[0]
		victimPool := victimEntry.pool
		victimRes := victimEntry.res

		// Determine direction on victim's pool
		zeroForOne := victimPool.Token0 == tokenIn

		var vResIn, vResOut *big.Int
		if zeroForOne {
			vResIn = new(big.Int).Set(victimRes.Reserve0)
			vResOut = new(big.Int).Set(victimRes.Reserve1)
		} else {
			vResIn = new(big.Int).Set(victimRes.Reserve1)
			vResOut = new(big.Int).Set(victimRes.Reserve0)
		}
		if vResIn.Sign() <= 0 || vResOut.Sign() <= 0 {
			continue
		}

		// Calculate amountIn for this hop
		hopAmountIn := swap.AmountIn
		if hopIdx > 0 {
			// For multi-hop swaps, approximate: each hop's output is the next hop's input
			// Use V2 formula to compute output of previous hops
			hopAmountIn = ms.computeHopOutput(swap.Path, swap.AmountIn, hopIdx, poolMap, reserveMap)
			if hopAmountIn == nil || hopAmountIn.Sign() <= 0 {
				continue
			}
		}

		// Simulate victim's swap on victim pool using V2 constant-product formula
		// (works for V2/Solidly with real reserves and V3 with virtual reserves)
		victimAmtOut := crossDexSimSwap(hopAmountIn, victimPool, victimRes, zeroForOne)
		if victimAmtOut == nil || victimAmtOut.Sign() <= 0 {
			continue
		}
		// Post-victim reserves on victim pool
		postVResIn := new(big.Int).Add(vResIn, hopAmountIn)
		postVResOut := new(big.Int).Sub(vResOut, victimAmtOut)
		if postVResOut.Sign() <= 0 {
			continue
		}

		// Try each other pool as the "cheap" pool for cross-DEX arb
		for j := 1; j < len(validPools); j++ {
			otherEntry := validPools[j]
			otherPool := otherEntry.pool
			otherRes := otherEntry.res

			// Same pool address = same DEX = no arb
			if otherPool.Pool == victimPool.Pool {
				continue
			}

			// Determine direction on other pool for the arb:
			// Step 1: Buy tokenOut on other pool (tokenIn → tokenOut)
			// Step 2: Sell tokenOut on victim pool (tokenOut → tokenIn)
			otherZ4O := otherPool.Token0 == tokenIn
			var oResIn, oResOut *big.Int
			if otherZ4O {
				oResIn = new(big.Int).Set(otherRes.Reserve0)
				oResOut = new(big.Int).Set(otherRes.Reserve1)
			} else {
				oResIn = new(big.Int).Set(otherRes.Reserve1)
				oResOut = new(big.Int).Set(otherRes.Reserve0)
			}
			if oResIn.Sign() <= 0 || oResOut.Sign() <= 0 {
				continue
			}

			// Binary search for optimal arb amount
			// Arb: flash tokenIn → buy tokenOut on otherPool → sell tokenOut on victimPool (post-victim) → profit
			bestProfit := big.NewInt(0)
			bestArbAmt := big.NewInt(0)

			// Build post-victim OnchainReserveData for crossDexSimSwap on victim pool
			var postVictimRes OnchainReserveData
			victimReverseZ4O := !zeroForOne // arb sells tokenOut on victim → reverse direction
			if zeroForOne {
				postVictimRes = OnchainReserveData{Reserve0: postVResIn, Reserve1: postVResOut}
			} else {
				postVictimRes = OnchainReserveData{Reserve0: postVResOut, Reserve1: postVResIn}
			}
			// For V3 victim pools, do NOT copy pre-victim sqrtPriceX96/Liquidity.
			// crossDexSimSwap uses V2 formula (Reserve0/Reserve1), which are already updated
			// to post-victim state above. Copying stale sqrtPriceX96 was misleading and could
			// cause overestimated profit if a future V3-aware sim reads these fields.
			// Note: true V3 concentrated liquidity sim would need sqrtPrice recomputation.

			// Search range: $1 worth to 30% of smaller reserve
			lo := big.NewInt(1)
			hi := new(big.Int).Div(oResIn, big.NewInt(3))         // 33% of other pool's reserve
			hiCap := new(big.Int).Div(postVResOut, big.NewInt(3)) // 33% of victim pool's post-swap output reserve
			if hi.Cmp(hiCap) > 0 {
				hi.Set(hiCap)
			}
			if hi.Cmp(lo) <= 0 {
				continue
			}

			for iter := 0; iter < 30; iter++ {
				if lo.Cmp(hi) >= 0 {
					break
				}
				mid := new(big.Int).Add(lo, hi)
				mid.Div(mid, big.NewInt(2))

				// Step 1: Buy tokenOut on other pool (tokenIn → tokenOut)
				// crossDexSimSwap handles V2/V3/Solidly uniformly
				tokenOutBought := crossDexSimSwap(mid, otherPool, otherRes, otherZ4O)
				if tokenOutBought == nil || tokenOutBought.Sign() <= 0 {
					hi = new(big.Int).Sub(mid, big.NewInt(1))
					continue
				}

				// Step 2: Sell tokenOut on victim pool (post-victim reserves)
				tokenInReceived := crossDexSimSwap(tokenOutBought, victimPool, &postVictimRes, victimReverseZ4O)
				if tokenInReceived == nil || tokenInReceived.Sign() <= 0 {
					hi = new(big.Int).Sub(mid, big.NewInt(1))
					continue
				}

				profit := new(big.Int).Sub(tokenInReceived, mid)
				if profit.Cmp(bestProfit) > 0 {
					bestProfit = new(big.Int).Set(profit)
					bestArbAmt = new(big.Int).Set(mid)
					lo = new(big.Int).Add(mid, big.NewInt(1))
				} else {
					hi = new(big.Int).Sub(mid, big.NewInt(1))
				}
			}

			if bestProfit.Sign() <= 0 || bestArbAmt.Sign() <= 0 {
				continue
			}

			// Convert profit to USD
			oracle := ms.executor.priceOracle
			if oracle == nil {
				continue
			}
			priceUSD := oracle.GetPrice(tokenIn)
			if priceUSD.IsZero() {
				continue
			}

			graph := ms.executor.graph.Load()
			dec := uint8(18)
			if graph != nil {
				dec = graph.GetTokenDecimals(tokenIn)
			}
			profitUSD := decimal.NewFromBigInt(bestProfit, 0).Div(decimalScale(dec)).Mul(priceUSD)

			// Subtract gas cost
			gasEstimate := uint64(300_000) // 2-hop flash arb ~300K gas
			gasPrice := swap.GasPrice
			if gasPrice == nil || gasPrice.Sign() <= 0 {
				gasPrice = big.NewInt(3_000_000_000)
			}
			gasCostWei := new(big.Int).Mul(new(big.Int).SetUint64(gasEstimate), gasPrice)
			bnbPrice := ms.executor.getBNBPriceOrCached()
			gasCostUSD := decimal.NewFromBigInt(gasCostWei, -18).Mul(bnbPrice)
			profitUSD = profitUSD.Sub(gasCostUSD)

			if profitUSD.LessThan(ms.executor.minProfitUSD) {
				continue
			}

			// Apply safety margin (2.5% per hop, 2 hops = 5%)
			safeProfit := profitUSD.Mul(decimal.NewFromFloat(0.95))
			if safeProfit.LessThan(ms.executor.minProfitUSD) {
				continue
			}

			// Select flash loan provider
			flashMgr := ms.executor.flashManager
			if flashMgr == nil {
				continue
			}
			flashSel := flashMgr.SelectBestFlash(tokenIn, bestArbAmt)
			if flashSel.Provider == nil {
				continue
			}

			// Build route label
			routeLabel := fmt.Sprintf("%s->%s->%s", tokenShortLabel(tokenIn, graph), tokenShortLabel(tokenOut, graph), tokenShortLabel(tokenIn, graph))

			// Build swap steps
			// Step 1: tokenIn → tokenOut on otherPool
			step1Z4O := otherZ4O
			// Step 2: tokenOut → tokenIn on victimPool (reverse direction)
			step2Z4O := !zeroForOne // reverse: if victim was token0→token1, we go token1→token0

			steps := []DirectSwapStepParam{
				{
					Pool:         otherPool.Pool,
					PoolType:     otherPool.PoolType,
					ZeroForOne:   step1Z4O,
					Fee:          big.NewInt(int64(otherPool.Fee)),
					AmountOutMin: big.NewInt(0),
				},
				{
					Pool:         victimPool.Pool,
					PoolType:     victimPool.PoolType,
					ZeroForOne:   step2Z4O,
					Fee:          big.NewInt(int64(victimPool.Fee)),
					AmountOutMin: big.NewInt(0),
				},
			}

			// Post-victim reserves mapped back to Reserve0/Reserve1
			var postR0, postR1 *big.Int
			if zeroForOne {
				postR0 = new(big.Int).Set(postVResIn)
				postR1 = new(big.Int).Set(postVResOut)
			} else {
				postR0 = new(big.Int).Set(postVResOut)
				postR1 = new(big.Int).Set(postVResIn)
			}

			var victimOverrides []VictimPoolOverride
			switch victimPool.PoolType {
			case 0, 2: // V2 / Solidly — slot 8 override
				victimOverrides = []VictimPoolOverride{{
					Pool:     victimPool.Pool,
					PoolType: victimPool.PoolType,
					Reserve0: postR0,
					Reserve1: postR1,
				}}
			case 1: // V3 — slot 0 + slot 4 override
				// For cross-DEX backrun, victim pool's dirty state comes from V2-approx
				// reserves (postR0/R1). Compute approximate sqrtPriceX96 from virtual reserves.
				// sqrtPriceX96 = sqrt(R1/R0) * 2^96
				if postR0.Sign() > 0 && postR1.Sign() > 0 {
					// Use big.Int: sqrtPriceX96 ≈ sqrt(R1 * 2^192 / R0)
					q192 := new(big.Int).Lsh(big.NewInt(1), 192)
					ratio := new(big.Int).Mul(postR1, q192)
					ratio.Div(ratio, postR0)
					sqrtPrice := new(big.Int).Sqrt(ratio)
					// Get current tick from reserves (rough approximation)
					victimRes := reserveMap[victimEntry.idx]
					var tick int32
					if victimRes != nil {
						tick = victimRes.Tick
					}
					victimOverrides = []VictimPoolOverride{{
						Pool:         victimPool.Pool,
						PoolType:     1,
						SqrtPriceX96: sqrtPrice,
						Tick:         tick,
						Liquidity:    victimRes.Liquidity,
					}}
				}
			}

			opp := &BSCOpportunity{
				FlashToken:      tokenIn,
				FlashAmount:     bestArbAmt,
				FlashSource:     BSCFlashSourceType(flashSel.Provider.Source),
				FlashFee:        nil,
				FlashPool:       flashSel.PoolAddr,
				Steps:           steps,
				Tokens:          []common.Address{tokenIn, tokenOut, tokenIn},
				ExpectedProfit:  bestProfit,
				ProfitUSD:       safeProfit,
				Route:           routeLabel,
				GasEstimate:     gasEstimate,
				StrategyType:    "crossdex_backrun",
				VictimOverrides: victimOverrides,
				VictimTxHash:    swap.TxHash,
			}

			if bestOpp == nil || safeProfit.GreaterThan(bestOpp.ProfitUSD) {
				bestOpp = opp
			}
		}
	}

	if bestOpp != nil {
		ms.totalCrossDeXArbs.Add(1)
	}

	return bestOpp
}

// tokenShortLabel returns token symbol or abbreviated address.
func tokenShortLabel(token common.Address, graph *BSCGraph) string {
	if graph != nil {
		if sym, ok := graph.tokenSymbols[token]; ok {
			return sym
		}
	}
	return token.Hex()[:10]
}

// computeHopOutput computes the output amount after processing hops 0..hopIdx-1 using V2 formula.
func (ms *BSCMempoolScanner) computeHopOutput(
	path []common.Address,
	amountIn *big.Int,
	targetHop int,
	pools map[uint64]*OnchainPoolInfo,
	reserves map[uint64]*OnchainReserveData,
) *big.Int {
	current := new(big.Int).Set(amountIn)
	for i := 0; i < targetHop && i < len(path)-1; i++ {
		_, pool, res := ms.findBestPoolForPair(path[i], path[i+1], pools, reserves)
		if pool == nil || res == nil {
			return nil
		}
		z4o := pool.Token0 == path[i]
		var rIn, rOut *big.Int
		if z4o {
			rIn = res.Reserve0
			rOut = res.Reserve1
		} else {
			rIn = res.Reserve1
			rOut = res.Reserve0
		}
		if rIn == nil || rOut == nil || rIn.Sign() <= 0 || rOut.Sign() <= 0 {
			return nil
		}
		fee := uint64(pool.Fee)
		if fee == 0 {
			fee = 25
		}
		// V3 pools store fee in ppm (e.g. 3000 = 0.3%), not bps.
		// Convert to bps for the V2 formula: ppm/100 = bps.
		feeBps := fee
		if pool.PoolType == 1 && fee >= 100 {
			feeBps = fee / 100 // 3000 ppm → 30 bps
		}
		inFee := new(big.Int).Mul(current, big.NewInt(int64(10000-feeBps)))
		num := new(big.Int).Mul(inFee, rOut)
		den := new(big.Int).Add(new(big.Int).Mul(rIn, big.NewInt(10000)), inFee)
		if den.Sign() <= 0 {
			return nil
		}
		current = new(big.Int).Div(num, den)
		if current.Sign() <= 0 {
			return nil
		}
	}
	return current
}

// applySwapImpactWithPools simulates the victim's swap and returns modified reserves + affected pool indices.
func (ms *BSCMempoolScanner) applySwapImpactWithPools(
	swap *PendingSwap,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) (map[uint64]*OnchainReserveData, []uint64) {
	result, affectedPools := ms.applySwapImpactInternal(swap, reserves, pools)
	return result, affectedPools
}

// applySwapImpact simulates the victim's swap path on reserve data.
// Returns a modified copy of the reserve map with post-swap reserves.
func (ms *BSCMempoolScanner) applySwapImpact(
	swap *PendingSwap,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) map[uint64]*OnchainReserveData {
	result, _ := ms.applySwapImpactInternal(swap, reserves, pools)
	return result
}

// applySwapImpactInternal is the core swap simulation, returning affected pool indices.
func (ms *BSCMempoolScanner) applySwapImpactInternal(
	swap *PendingSwap,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
) (map[uint64]*OnchainReserveData, []uint64) {
	if len(swap.Path) < 2 {
		return nil, nil
	}

	// Deep copy reserve map (don't modify original). Copy V3 fields too for dirty state.
	modifiedMap := make(map[uint64]*OnchainReserveData, len(reserves))
	for k, v := range reserves {
		copied := *v
		if v.Reserve0 != nil {
			copied.Reserve0 = new(big.Int).Set(v.Reserve0)
		}
		if v.Reserve1 != nil {
			copied.Reserve1 = new(big.Int).Set(v.Reserve1)
		}
		if v.SqrtPriceX96 != nil {
			copied.SqrtPriceX96 = new(big.Int).Set(v.SqrtPriceX96)
		}
		if v.Liquidity != nil {
			copied.Liquidity = new(big.Int).Set(v.Liquidity)
		}
		modifiedMap[k] = &copied
	}

	currentAmount := new(big.Int).Set(swap.AmountIn)
	var affectedPools []uint64

	// Walk each hop in victim's path
	for i := 0; i < len(swap.Path)-1; i++ {
		tokenIn := swap.Path[i]
		tokenOut := swap.Path[i+1]

		// Find the best pool (V2/V3/Solidly) for this pair
		poolIdx, pool, res := ms.findBestPoolForPair(tokenIn, tokenOut, pools, modifiedMap)
		if pool == nil || res == nil {
			return nil, nil // can't simulate — unknown pool
		}

		affectedPools = append(affectedPools, poolIdx)
		zeroForOne := pool.Token0 == tokenIn
		modRes := modifiedMap[poolIdx]

		var amountOut *big.Int

		switch pool.PoolType {
		case 0: // V2 — constant product formula
			var reserveIn, reserveOut *big.Int
			if zeroForOne {
				reserveIn = res.Reserve0
				reserveOut = res.Reserve1
			} else {
				reserveIn = res.Reserve1
				reserveOut = res.Reserve0
			}
			if reserveIn == nil || reserveOut == nil || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
				return nil, nil
			}
			fee := uint64(pool.Fee)
			if fee == 0 {
				fee = 25
			}
			amountInWithFee := new(big.Int).Mul(currentAmount, big.NewInt(int64(10000-fee)))
			numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
			denominator := new(big.Int).Add(
				new(big.Int).Mul(reserveIn, big.NewInt(10000)),
				amountInWithFee,
			)
			if denominator.Sign() <= 0 {
				return nil, nil
			}
			amountOut = new(big.Int).Div(numerator, denominator)
			// Update V2 reserves: reserveIn += amountIn, reserveOut -= amountOut
			if zeroForOne {
				modRes.Reserve0 = new(big.Int).Add(reserveIn, currentAmount)
				modRes.Reserve1 = new(big.Int).Sub(reserveOut, amountOut)
			} else {
				modRes.Reserve1 = new(big.Int).Add(reserveIn, currentAmount)
				modRes.Reserve0 = new(big.Int).Sub(reserveOut, amountOut)
			}

		case 1: // V3 — use sqrtPriceX96/liquidity math
			if res.SqrtPriceX96 == nil || res.Liquidity == nil ||
				res.SqrtPriceX96.Sign() <= 0 || res.Liquidity.Sign() <= 0 {
				return nil, nil
			}
			// Apply fee (V3 fees in millionths: 500=0.05%, 2500=0.25%, 10000=1%)
			feeDenom := big.NewInt(1_000_000)
			feeNumer := new(big.Int).Sub(feeDenom, big.NewInt(int64(pool.Fee)))
			amountAfterFee := new(big.Int).Mul(currentAmount, feeNumer)
			amountAfterFee.Div(amountAfterFee, feeDenom)
			if amountAfterFee.Sign() <= 0 {
				return nil, nil
			}
			sqrtP := new(big.Int).Set(res.SqrtPriceX96)
			L := new(big.Int).Set(res.Liquidity)
			q96 := new(big.Int).Lsh(big.NewInt(1), 96)
			var newSqrtP *big.Int
			if zeroForOne {
				// token0 → token1
				amountSqrtP := new(big.Int).Mul(amountAfterFee, sqrtP)
				amountSqrtP.Div(amountSqrtP, q96)
				denom := new(big.Int).Add(L, amountSqrtP)
				if denom.Sign() <= 0 {
					return nil, nil
				}
				numerSqrtP := new(big.Int).Mul(L, sqrtP)
				newSqrtP = new(big.Int).Add(numerSqrtP, new(big.Int).Sub(denom, big.NewInt(1)))
				newSqrtP.Div(newSqrtP, denom)
				deltaSqrtP := new(big.Int).Sub(sqrtP, newSqrtP)
				if deltaSqrtP.Sign() <= 0 {
					return nil, nil
				}
				amountOut = new(big.Int).Mul(L, deltaSqrtP)
				amountOut.Div(amountOut, q96)
			} else {
				// token1 → token0
				deltaSqrtP := new(big.Int).Mul(amountAfterFee, q96)
				deltaSqrtP.Div(deltaSqrtP, L)
				newSqrtP = new(big.Int).Add(sqrtP, deltaSqrtP)
				if newSqrtP.Sign() <= 0 {
					return nil, nil
				}
				diff := new(big.Int).Sub(newSqrtP, sqrtP)
				if diff.Sign() <= 0 {
					return nil, nil
				}
				productSqrtP := new(big.Int).Mul(sqrtP, newSqrtP)
				if productSqrtP.Sign() <= 0 {
					return nil, nil
				}
				numerator := new(big.Int).Mul(L, diff)
				numerator.Mul(numerator, q96)
				amountOut = new(big.Int).Div(numerator, productSqrtP)
			}
			// Update V3 dirty state: new sqrtPriceX96, tick, and virtual reserves
			modRes.SqrtPriceX96 = newSqrtP
			// Approximate tick from new sqrtPriceX96 (tick ≈ log1.0001(price))
			// For state override, exact tick is less critical — approximate from sqrtP ratio
			modRes.Tick = approxTickFromSqrtPrice(newSqrtP)
			// Liquidity unchanged for single-tick swap
			// Also update virtual reserves for V2-based evaluators
			if res.Reserve0 != nil && res.Reserve1 != nil {
				if zeroForOne {
					modRes.Reserve0 = new(big.Int).Add(res.Reserve0, currentAmount)
					modRes.Reserve1 = new(big.Int).Sub(res.Reserve1, amountOut)
				} else {
					modRes.Reserve1 = new(big.Int).Add(res.Reserve1, currentAmount)
					modRes.Reserve0 = new(big.Int).Sub(res.Reserve0, amountOut)
				}
			}

		case 2: // Solidly — use crossDexSimSwap (handles min(V2, stable))
			amountOut = crossDexSimSwap(currentAmount, pool, res, zeroForOne)
			if amountOut == nil || amountOut.Sign() <= 0 {
				return nil, nil
			}
			// Update Solidly reserves (same slot 8 layout as V2)
			if zeroForOne {
				modRes.Reserve0 = new(big.Int).Add(res.Reserve0, currentAmount)
				modRes.Reserve1 = new(big.Int).Sub(res.Reserve1, amountOut)
			} else {
				modRes.Reserve1 = new(big.Int).Add(res.Reserve1, currentAmount)
				modRes.Reserve0 = new(big.Int).Sub(res.Reserve0, amountOut)
			}

		default: // DODO (3) or unknown — can't simulate
			return nil, nil
		}

		if amountOut == nil || amountOut.Sign() <= 0 {
			return nil, nil
		}
		currentAmount = amountOut
	}

	return modifiedMap, affectedPools
}

// findBestPoolForPair finds the best pool (V2/V3/Solidly) in our registry for a token pair.
// Returns the highest-liquidity pool. Uses the pre-built pair index for O(1) lookup.
func (ms *BSCMempoolScanner) findBestPoolForPair(
	tokenA, tokenB common.Address,
	pools map[uint64]*OnchainPoolInfo,
	reserves map[uint64]*OnchainReserveData,
) (uint64, *OnchainPoolInfo, *OnchainReserveData) {
	// Fast path: use pair index
	key := makePairKey(tokenA, tokenB)
	ms.pairIndexMu.RLock()
	candidates := ms.pairIndex[key]
	ms.pairIndexMu.RUnlock()

	var bestIdx uint64
	var bestPool *OnchainPoolInfo
	var bestRes *OnchainReserveData
	var bestLiq *big.Int

	for _, idx := range candidates {
		pool, ok := pools[idx]
		if !ok || !pool.Active {
			continue
		}

		res, ok := reserves[idx]
		if !ok || res.Reserve0 == nil || res.Reserve1 == nil {
			continue
		}

		liq := new(big.Int).Add(res.Reserve0, res.Reserve1)
		if bestLiq == nil || liq.Cmp(bestLiq) > 0 {
			bestIdx = idx
			bestPool = pool
			bestRes = res
			bestLiq = liq
		}
	}

	return bestIdx, bestPool, bestRes
}

// findBestPoolsForPair returns the top-2 pools by liquidity for a given token pair.
// Returns (pool1Idx, pool1, res1, pool2Idx, pool2, res2). pool2 may be nil if only one pool exists.
func (ms *BSCMempoolScanner) findBestPoolsForPair(
	tokenA, tokenB common.Address,
	pools map[uint64]*OnchainPoolInfo,
	reserves map[uint64]*OnchainReserveData,
) (uint64, *OnchainPoolInfo, *OnchainReserveData, uint64, *OnchainPoolInfo, *OnchainReserveData) {
	// Fast path: use pair index
	key := makePairKey(tokenA, tokenB)
	ms.pairIndexMu.RLock()
	candidates := ms.pairIndex[key]
	ms.pairIndexMu.RUnlock()

	type poolEntry struct {
		idx  uint64
		pool *OnchainPoolInfo
		res  *OnchainReserveData
		liq  *big.Int
	}
	var best1, best2 *poolEntry

	for _, idx := range candidates {
		pool, ok := pools[idx]
		if !ok || !pool.Active {
			continue
		}
		res, ok := reserves[idx]
		if !ok || res.Reserve0 == nil || res.Reserve1 == nil {
			continue
		}
		liq := new(big.Int).Add(res.Reserve0, res.Reserve1)
		entry := &poolEntry{idx: idx, pool: pool, res: res, liq: liq}

		if best1 == nil || liq.Cmp(best1.liq) > 0 {
			best2 = best1
			best1 = entry
		} else if best2 == nil || liq.Cmp(best2.liq) > 0 {
			best2 = entry
		}
	}

	if best1 == nil {
		return 0, nil, nil, 0, nil, nil
	}
	if best2 == nil {
		return best1.idx, best1.pool, best1.res, 0, nil, nil
	}
	return best1.idx, best1.pool, best1.res, best2.idx, best2.pool, best2.res
}

// executeBackrun sends a backrun arbitrage transaction with gas price below victim's.
// Backrun must land AFTER victim's swap to capture the arb from the reserve change.
// On BSC, validators order by gas price, so slightly lower gas = later in block.
func (ms *BSCMempoolScanner) executeBackrun(opp *BSCOpportunity, victimGasPrice *big.Int) {
	// Profit-tiered gas pricing for BSC Fermi (0.45s blocks):
	//   < $5 profit:  victim - 1 gwei (economical, land after victim)
	//   $5-$20:       same gas as victim (faster inclusion)
	//   > $20:        victim + 1 gwei (aggressive, ensure same-block inclusion)
	var backrunGasPrice *big.Int
	if opp.ProfitUSD.GreaterThan(decimal.NewFromInt(20)) {
		backrunGasPrice = new(big.Int).Add(victimGasPrice, big.NewInt(1_000_000_000))
	} else if opp.ProfitUSD.GreaterThan(decimal.NewFromInt(5)) {
		backrunGasPrice = new(big.Int).Set(victimGasPrice)
	} else {
		backrunGasPrice = new(big.Int).Sub(victimGasPrice, big.NewInt(1_000_000_000))
		if backrunGasPrice.Sign() <= 0 {
			backrunGasPrice = new(big.Int).Set(victimGasPrice)
		}
	}

	blockNum := ms.executor.lastBlock.Load()
	ms.executor.executeOpportunity(opp, blockNum, backrunGasPrice)
	ms.totalSent.Add(1)

	logger.Info("[BSC-MP] backrun sent",
		logger.String("victim_tx", opp.VictimTxHash.Hex()[:14]),
		logger.String("profit_usd", opp.ProfitUSD.StringFixed(2)),
		logger.String("strategy", opp.StrategyType),
		logger.String("victim_gas", victimGasPrice.String()),
		logger.String("our_gas", backrunGasPrice.String()),
	)
}

//  SANDWICH — Frontrun + backrun via flash loans (two separate flash loan arb txs)
//
//  Each tx is a complete flash-loan round-trip between two pools:
//    Frontrun: flashLoan → swap on Pool X → swap back on Pool Y → repay (lands BEFORE victim)
//    Backrun:  flashLoan → swap on Pool Y → swap back on Pool X → repay (lands AFTER victim)
//  Pool X = victim's pool, Pool Y = second pool with same pair on different DEX.

// findSandwichOpportunity checks if sandwiching a victim's swap is profitable via flash loans.
// Requires TWO V2 pools for the same pair (different DEXes) — one is the victim's pool,
// the other is used for the reverse leg of the flash loan round-trip.
// Returns nil if not profitable, if the victim's swap is too small, or if only one pool exists.
func (ms *BSCMempoolScanner) findSandwichOpportunity(swap *PendingSwap) *SandwichOpportunity {
	if len(swap.Path) != 2 {
		return nil // only sandwich simple 2-token swaps
	}

	tokenIn := swap.Path[0] // victim buys tokenOut by selling tokenIn
	tokenOut := swap.Path[1]

	// Use cached maps instead of O(N) copy+rebuild per swap
	reserveMap, poolMap := ms.getCachedMaps()
	if len(reserveMap) == 0 || len(poolMap) == 0 {
		return nil
	}

	// Need TWO V2 pools for the same pair (flash loan sandwich requires round-trip via different pool)
	pool1Idx, pool1, res1, pool2Idx, pool2, res2 := ms.findBestPoolsForPair(tokenIn, tokenOut, poolMap, reserveMap)
	if pool1 == nil || pool2 == nil {
		return nil // need at least 2 pools for flash loan sandwich
	}

	// Determine which pool the victim will trade on.
	// The victim is using a known router — we match by the pool with higher liquidity (pool1).
	victimPoolIdx := pool1Idx
	victimPool := pool1
	victimRes := res1
	secondPoolIdx := pool2Idx
	secondPool := pool2
	secondRes := res2

	// Direction on victim's pool: same as victim (tokenIn → tokenOut)
	zeroForOne := victimPool.Token0 == tokenIn

	var victimResIn, victimResOut *big.Int
	if zeroForOne {
		victimResIn = new(big.Int).Set(victimRes.Reserve0)
		victimResOut = new(big.Int).Set(victimRes.Reserve1)
	} else {
		victimResIn = new(big.Int).Set(victimRes.Reserve1)
		victimResOut = new(big.Int).Set(victimRes.Reserve0)
	}
	if victimResIn.Sign() <= 0 || victimResOut.Sign() <= 0 {
		return nil
	}

	// Second pool directions (depends on its own Token0/Token1 ordering):
	// - Sell direction (tokenOut→tokenIn): used in frontrun step 2
	secondSellZ4O := secondPool.Token0 == tokenOut // selling tokenOut = token0→token1 if Token0==tokenOut
	// - Buy direction (tokenIn→tokenOut): used in backrun step 1
	secondBuyZ4O := secondPool.Token0 == tokenIn // buying tokenOut = token0→token1 if Token0==tokenIn

	// For simulation: second pool reserves in tokenOut/tokenIn direction (sell path)
	var secondResIn, secondResOut *big.Int // "In" = tokenOut, "Out" = tokenIn (for the sell step)
	if secondSellZ4O {
		secondResIn = new(big.Int).Set(secondRes.Reserve0)  // tokenOut
		secondResOut = new(big.Int).Set(secondRes.Reserve1) // tokenIn
	} else {
		secondResIn = new(big.Int).Set(secondRes.Reserve1)  // tokenOut
		secondResOut = new(big.Int).Set(secondRes.Reserve0) // tokenIn
	}
	if secondResIn.Sign() <= 0 || secondResOut.Sign() <= 0 {
		return nil
	}

	victimFee := uint64(victimPool.Fee)
	if victimFee == 0 {
		victimFee = 25
	}
	secondFee := uint64(secondPool.Fee)
	if secondFee == 0 {
		secondFee = 25
	}

	// Binary search for optimal frontrun flash loan amount.
	// Frontrun: flashLoan tokenIn → buy tokenOut on Pool X → sell tokenOut on Pool Y → repay
	// Then victim swaps on Pool X at worse price.
	// Backrun: flashLoan tokenIn → buy tokenOut on Pool Y → sell tokenOut on Pool X → repay
	bestProfit := big.NewInt(0)
	bestFrontrunAmount := big.NewInt(0)

	// Search range: 0.1% of victim amount to min(victim amount, 20% of pool reserve)
	// Upper bound is capped by pool liquidity to avoid unrealistic frontrun sizes.
	lo := new(big.Int).Div(swap.AmountIn, big.NewInt(1000)) // 0.1%
	// Upper bound: 100% of victim amount
	hi := new(big.Int).Set(swap.AmountIn)
	// But cap at 20% of victim pool's input reserve to avoid excessive price impact
	reserveCap := new(big.Int).Div(victimResIn, big.NewInt(5)) // 20% of reserve
	if hi.Cmp(reserveCap) > 0 {
		hi.Set(reserveCap)
	}
	if lo.Sign() <= 0 {
		lo = big.NewInt(1)
	}
	if hi.Cmp(lo) <= 0 {
		hi = new(big.Int).Add(lo, big.NewInt(1))
	}

	// 20 iterations of binary search
	for iter := 0; iter < 20; iter++ {
		if lo.Cmp(hi) >= 0 {
			break
		}
		mid := new(big.Int).Add(lo, hi)
		mid.Div(mid, big.NewInt(2))

		profit := ms.simulateFlashSandwichProfit(
			mid, swap.AmountIn,
			victimResIn, victimResOut, victimFee,
			secondResIn, secondResOut, secondFee,
		)

		if profit != nil && profit.Cmp(bestProfit) > 0 {
			bestProfit = new(big.Int).Set(profit)
			bestFrontrunAmount = new(big.Int).Set(mid)
			lo = new(big.Int).Add(mid, big.NewInt(1))
		} else {
			hi = new(big.Int).Sub(mid, big.NewInt(1))
		}
	}

	if bestProfit.Sign() <= 0 {
		return nil
	}

	// Calculate profit in USD
	oracle := ms.executor.priceOracle
	if oracle == nil {
		return nil
	}
	priceUSD := oracle.GetPrice(tokenIn)

	profitDec := decimal.NewFromBigInt(bestProfit, 0)
	graph := ms.executor.graph.Load()
	dec := uint8(18)
	if graph != nil {
		dec = graph.GetTokenDecimals(tokenIn)
	}
	profitUSD := profitDec.Div(decimalScale(dec)).Mul(priceUSD)

	// Calculate real gas cost from BNB price + gas estimate + gas price
	// Sandwich requires 2 flash loan txs: ~300K gas each
	gasEstimate := uint64(600_000) // 300K × 2 txs
	gasPrice := swap.GasPrice      // use victim's gas price as reference
	if gasPrice == nil || gasPrice.Sign() <= 0 {
		gasPrice = big.NewInt(3_000_000_000) // 3 gwei fallback
	}
	gasCostWei := new(big.Int).Mul(new(big.Int).SetUint64(gasEstimate), gasPrice)
	bnbPrice := ms.executor.getBNBPriceOrCached()
	gasCostUSD := decimal.NewFromBigInt(gasCostWei, -18).Mul(bnbPrice)
	profitUSD = profitUSD.Sub(gasCostUSD)

	if profitUSD.LessThan(ms.executor.minProfitUSD) {
		return nil
	}

	// Select flash loan provider for tokenIn
	flashMgr := ms.executor.flashManager
	if flashMgr == nil {
		return nil
	}
	flashSel := flashMgr.SelectBestFlash(tokenIn, bestFrontrunAmount)
	if flashSel.Provider == nil {
		return nil
	}

	return &SandwichOpportunity{
		Victim:            swap,
		VictimPoolIdx:     victimPoolIdx,
		VictimPoolAddr:    victimPool.Pool,
		VictimPoolType:    victimPool.PoolType,
		SecondPoolIdx:     secondPoolIdx,
		SecondPoolAddr:    secondPool.Pool,
		SecondPoolType:    secondPool.PoolType,
		FrontrunAmount:    bestFrontrunAmount,
		ExpectedProfit:    bestProfit,
		ProfitUSD:         profitUSD,
		VictimZeroForOne:  zeroForOne,
		SecondPoolSellZ4O: secondSellZ4O,
		SecondPoolBuyZ4O:  secondBuyZ4O,
		TokenIn:           tokenIn,
		TokenOut:          tokenOut,
		FlashToken:        tokenIn,
		FlashPool:         flashSel.PoolAddr,
		FlashSource:       uint8(flashSel.Provider.Source),
		VictimPoolFee:     victimFee,
		SecondPoolFee:     secondFee,
	}
}

// simulateFlashSandwichProfit computes TOTAL profit for a flash-loan sandwich.
// Both frontrun and backrun are flash-loan round-trips through TWO pools.
//
// Frontrun (tx1): flashLoan(tokenIn) → swap tokenIn→tokenOut on Pool X → swap tokenOut→tokenIn on Pool Y → repay
// Victim:         swap tokenIn→tokenOut on Pool X (at worse price)
// Backrun  (tx2): flashLoan(tokenIn) → swap tokenIn→tokenOut on Pool Y → swap tokenOut→tokenIn on Pool X → repay
//
// Returns total profit in tokenIn units (frontrun profit + backrun profit).
func (ms *BSCMempoolScanner) simulateFlashSandwichProfit(
	frontrunAmount, victimAmount *big.Int,
	xResIn, xResOut *big.Int, xFee uint64, // Pool X (victim's pool) reserves in tokenIn/tokenOut direction
	yResIn, yResOut *big.Int, yFee uint64, // Pool Y (second pool) reserves in tokenOut/tokenIn direction
) *big.Int {
	xFeeMul := int64(10000 - xFee)
	yFeeMul := int64(10000 - yFee)

	// FRONTRUN TX (flash loan round-trip)
	// Step 1a: Buy tokenOut on Pool X (same direction as victim)
	frInWithFee := new(big.Int).Mul(frontrunAmount, big.NewInt(xFeeMul))
	num1 := new(big.Int).Mul(frInWithFee, xResOut)
	den1 := new(big.Int).Add(new(big.Int).Mul(xResIn, big.NewInt(10000)), frInWithFee)
	if den1.Sign() <= 0 {
		return nil
	}
	tokenOutBought := new(big.Int).Div(num1, den1)
	if tokenOutBought.Sign() <= 0 {
		return nil
	}

	// Step 1b: Sell tokenOut on Pool Y → get tokenIn back
	sellWithFee := new(big.Int).Mul(tokenOutBought, big.NewInt(yFeeMul))
	num1b := new(big.Int).Mul(sellWithFee, yResOut)
	den1b := new(big.Int).Add(new(big.Int).Mul(yResIn, big.NewInt(10000)), sellWithFee)
	if den1b.Sign() <= 0 {
		return nil
	}
	tokenInBack := new(big.Int).Div(num1b, den1b)

	frontrunProfit := new(big.Int).Sub(tokenInBack, frontrunAmount)
	// Frontrun may be slightly negative (cost of moving the price) — that's OK if backrun compensates

	// Update Pool X reserves after frontrun
	xResIn1 := new(big.Int).Add(xResIn, frontrunAmount)
	xResOut1 := new(big.Int).Sub(xResOut, tokenOutBought)
	if xResOut1.Sign() <= 0 {
		return nil
	}

	// Update Pool Y reserves after frontrun (sold tokenOut, got tokenIn)
	yResIn1 := new(big.Int).Add(yResIn, tokenOutBought)
	yResOut1 := new(big.Int).Sub(yResOut, tokenInBack)
	if yResOut1.Sign() <= 0 {
		return nil
	}

	// VICTIM TX
	// Victim buys tokenOut on Pool X (same direction, at worse price now)
	vInWithFee := new(big.Int).Mul(victimAmount, big.NewInt(xFeeMul))
	num2 := new(big.Int).Mul(vInWithFee, xResOut1)
	den2 := new(big.Int).Add(new(big.Int).Mul(xResIn1, big.NewInt(10000)), vInWithFee)
	if den2.Sign() <= 0 {
		return nil
	}
	victimOut := new(big.Int).Div(num2, den2)

	// Update Pool X reserves after victim
	xResIn2 := new(big.Int).Add(xResIn1, victimAmount)
	xResOut2 := new(big.Int).Sub(xResOut1, victimOut)
	if xResOut2.Sign() <= 0 {
		return nil
	}

	// BACKRUN TX (flash loan round-trip)
	// Now Pool X has tokenIn heavily accumulated, tokenOut depleted.
	// Pool Y is relatively unchanged. The price discrepancy = profit.
	//
	// Backrun: flashLoan tokenIn → buy tokenOut on Pool Y (cheaper) → sell tokenOut on Pool X (expensive) → repay
	// Use same flash amount as frontrun for simplicity (could optimize separately)
	backrunAmount := new(big.Int).Set(frontrunAmount)

	// Step 3a: Buy tokenOut on Pool Y by selling tokenIn (opposite direction to frontrun's sell step)
	// Pool Y reserves: yResIn1 = tokenOut reserve, yResOut1 = tokenIn reserve
	// For tokenIn→tokenOut: reserveIn=yResOut1(tokenIn), reserveOut=yResIn1(tokenOut)
	brInWithFee := new(big.Int).Mul(backrunAmount, big.NewInt(yFeeMul))
	num3 := new(big.Int).Mul(brInWithFee, yResIn1)                                       // reserveOut = tokenOut = yResIn1
	den3 := new(big.Int).Add(new(big.Int).Mul(yResOut1, big.NewInt(10000)), brInWithFee) // reserveIn = tokenIn = yResOut1
	if den3.Sign() <= 0 {
		return nil
	}
	brTokenOutBought := new(big.Int).Div(num3, den3)
	if brTokenOutBought.Sign() <= 0 {
		return nil
	}

	// Step 3b: Sell tokenOut on Pool X (expensive — lots of tokenIn, little tokenOut)
	// Pool X reserves: xResIn2 = tokenIn reserve (abundant), xResOut2 = tokenOut reserve (depleted)
	// For tokenOut→tokenIn: reserveIn=xResOut2(tokenOut), reserveOut=xResIn2(tokenIn)
	brSellWithFee := new(big.Int).Mul(brTokenOutBought, big.NewInt(xFeeMul))
	num3b := new(big.Int).Mul(brSellWithFee, xResIn2)                                       // reserveOut = tokenIn = xResIn2
	den3b := new(big.Int).Add(new(big.Int).Mul(xResOut2, big.NewInt(10000)), brSellWithFee) // reserveIn = tokenOut = xResOut2
	if den3b.Sign() <= 0 {
		return nil
	}
	brTokenInBack := new(big.Int).Div(num3b, den3b)

	backrunProfit := new(big.Int).Sub(brTokenInBack, backrunAmount)

	// Total profit = frontrun profit + backrun profit
	totalProfit := new(big.Int).Add(frontrunProfit, backrunProfit)

	// Deduct flash loan fees (2 loans: frontrun + backrun).
	// PCS V3 flash fee = 1 bps (0.01%) per loan. Standard formula: fee = amount * 1 / 10000.
	// Both frontrun and backrun use flash loans → deduct fee for each.
	flashFeeFrontrun := new(big.Int).Div(frontrunAmount, big.NewInt(10000)) // 1 bps
	flashFeeBackrun := new(big.Int).Div(backrunAmount, big.NewInt(10000))   // 1 bps
	totalProfit.Sub(totalProfit, flashFeeFrontrun)
	totalProfit.Sub(totalProfit, flashFeeBackrun)

	if totalProfit.Sign() <= 0 {
		return nil
	}

	return totalProfit
}

// executeSandwich sends frontrun + backrun flash-loan transactions for a sandwich opportunity.
// Both txs use executeWithCheck — each is a complete flash-loan round-trip.
//
// Frontrun (nonce N):   flashLoan tokenIn → buy tokenOut on Pool X → sell tokenOut on Pool Y → repay
// Backrun  (nonce N+1): flashLoan tokenIn → buy tokenOut on Pool Y → sell tokenOut on Pool X → repay
func (ms *BSCMempoolScanner) executeSandwich(ctx context.Context, opp *SandwichOpportunity, victimGasPrice *big.Int) {
	boe := ms.executor

	if boe.wallet == nil {
		logger.Warn("[BSC-MP] No wallet configured, skipping sandwich")
		return
	}

	deadline := big.NewInt(time.Now().Add(30 * time.Second).Unix())

	// minProfit = 30% of expected for safety margin (consistent with executeOpportunity)
	minProfit := new(big.Int).Mul(opp.ExpectedProfit, big.NewInt(30))
	minProfit.Div(minProfit, big.NewInt(100))
	// Split min profit: frontrun can be break-even (minProfit=0), backrun must capture profit
	frontrunMinProfit := big.NewInt(0) // frontrun's purpose is to move price, not profit
	backrunMinProfit := minProfit

	// Frontrun gas = victim's gas + 2 gwei (land before victim in same block)
	frontrunGasPrice := new(big.Int).Add(victimGasPrice, big.NewInt(2_000_000_000))
	// Backrun gas = victim's gas - 1 gwei (land right after victim in same block)
	// Using 1 gwei delta (not 1 wei) for reliable ordering by BSC validators
	backrunGasPrice := new(big.Int).Sub(victimGasPrice, big.NewInt(1_000_000_000))
	if backrunGasPrice.Sign() <= 0 {
		backrunGasPrice = new(big.Int).Set(victimGasPrice)
	}

	// Build frontrun: flashLoan tokenIn → swap on Pool X (tokenIn→tokenOut) → swap on Pool Y (tokenOut→tokenIn)
	frontrunData, err := boe.contractABI.Pack("executeWithCheck",
		BSCDirectArbParamsInput{
			FlashToken:  opp.FlashToken,
			FlashAmount: opp.FrontrunAmount,
			Steps: []DirectSwapStepParam{
				{
					Pool:         opp.VictimPoolAddr,
					PoolType:     opp.VictimPoolType,
					ZeroForOne:   opp.VictimZeroForOne, // tokenIn → tokenOut on victim's pool
					Fee:          big.NewInt(int64(opp.VictimPoolFee)),
					AmountOutMin: big.NewInt(1), // accept any (speed over safety for frontrun)
				},
				{
					Pool:         opp.SecondPoolAddr,
					PoolType:     opp.SecondPoolType,
					ZeroForOne:   opp.SecondPoolSellZ4O, // tokenOut → tokenIn on second pool
					Fee:          big.NewInt(int64(opp.SecondPoolFee)),
					AmountOutMin: big.NewInt(1),
				},
			},
			MinProfit:   frontrunMinProfit,
			Deadline:    deadline,
			FlashSource: opp.FlashSource,
			FlashPool:   opp.FlashPool,
		},
	)
	if err != nil {
		logger.Warn("[BSC-MP] Failed to pack frontrun", logger.Err(err))
		return
	}

	// Simulate frontrun
	_, simErr := boe.evmClient.CallContract(ctx, ethereum.CallMsg{
		From: boe.wallet.Address(),
		To:   &boe.contractAddr,
		Data: frontrunData,
		Gas:  300000,
	})
	if simErr != nil {
		logger.Debug("[BSC-MP] Frontrun simulation failed",
			logger.Err(simErr),
			logger.String("victim_tx", opp.Victim.TxHash.Hex()),
		)
		return
	}

	// Build backrun: flashLoan tokenIn → swap on Pool Y (tokenIn→tokenOut) → swap on Pool X (tokenOut→tokenIn)
	// Pool X now has accumulated tokenIn and depleted tokenOut (from frontrun + victim),
	// so selling tokenOut there gets more tokenIn back.
	backrunData, err := boe.contractABI.Pack("executeWithCheck",
		BSCDirectArbParamsInput{
			FlashToken:  opp.FlashToken,
			FlashAmount: opp.FrontrunAmount, // same flash amount
			Steps: []DirectSwapStepParam{
				{
					Pool:         opp.SecondPoolAddr,
					PoolType:     opp.SecondPoolType,
					ZeroForOne:   opp.SecondPoolBuyZ4O, // tokenIn → tokenOut on Pool Y
					Fee:          big.NewInt(int64(opp.SecondPoolFee)),
					AmountOutMin: big.NewInt(1),
				},
				{
					Pool:         opp.VictimPoolAddr,
					PoolType:     opp.VictimPoolType,
					ZeroForOne:   !opp.VictimZeroForOne, // tokenOut → tokenIn on Pool X (expensive)
					Fee:          big.NewInt(int64(opp.VictimPoolFee)),
					AmountOutMin: big.NewInt(1),
				},
			},
			MinProfit:   backrunMinProfit,
			Deadline:    deadline,
			FlashSource: opp.FlashSource,
			FlashPool:   opp.FlashPool,
		},
	)
	if err != nil {
		logger.Warn("[BSC-MP] Failed to pack backrun", logger.Err(err))
		return
	}

	// simulate backrun before sending real TX
	_, backrunSimErr := boe.evmClient.CallContract(ctx, ethereum.CallMsg{
		From: boe.wallet.Address(),
		To:   &boe.contractAddr,
		Data: backrunData,
		Gas:  300000,
	})
	if backrunSimErr != nil {
		logger.Debug("[BSC-MP] Backrun simulation failed",
			logger.Err(backrunSimErr),
			logger.String("victim_tx", opp.Victim.TxHash.Hex()),
		)
		return
	}

	// acquire executeMu to prevent nonce race with other pipelines
	boe.executeMu.Lock()

	// Get nonces for both transactions
	nonce, err := boe.getLocalNonce(ctx)
	if err != nil {
		boe.executeMu.Unlock()
		logger.Warn("[BSC-MP] Failed to get nonce", logger.Err(err))
		return
	}

	// Sign frontrun tx (nonce N)
	tip := new(big.Int).SetUint64(uint64(boe.config.Chains.BSC.Executor.GasTipGwei * 1e9))
	if tip.Sign() == 0 {
		tip = new(big.Int).SetUint64(100_000_000) // 0.1 gwei
	}

	frontrunTx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   boe.chainID,
		Nonce:     nonce,
		GasFeeCap: frontrunGasPrice,
		GasTipCap: new(big.Int).Add(tip, big.NewInt(1_000_000_000)), // +1 gwei tip
		Gas:       300000,
		To:        &boe.contractAddr,
		Value:     big.NewInt(0),
		Data:      frontrunData,
	})

	signedFrontrun, err := boe.wallet.SignTransaction(frontrunTx)
	if err != nil {
		boe.executeMu.Unlock()
		logger.Warn("[BSC-MP] Failed to sign frontrun", logger.Err(err))
		return
	}

	// Sign backrun tx (nonce N+1)
	backrunTx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   boe.chainID,
		Nonce:     nonce + 1,
		GasFeeCap: backrunGasPrice,
		GasTipCap: tip,
		Gas:       300000,
		To:        &boe.contractAddr,
		Value:     big.NewInt(0),
		Data:      backrunData,
	})

	signedBackrun, err := boe.wallet.SignTransaction(backrunTx)
	if err != nil {
		boe.executeMu.Unlock()
		logger.Warn("[BSC-MP] Failed to sign backrun", logger.Err(err))
		return
	}

	// Send both transactions
	frontrunHash, err := boe.evmClient.SendTransaction(ctx, signedFrontrun)
	if err != nil {
		boe.executeMu.Unlock()
		logger.Warn("[BSC-MP] Failed to send frontrun tx", logger.Err(err))
		boe.resyncLocalNonce(ctx)
		return
	}

	backrunHash, err := boe.evmClient.SendTransaction(ctx, signedBackrun)
	if err != nil {
		boe.executeMu.Unlock()
		logger.Warn("[BSC-MP] Failed to send backrun tx",
			logger.Err(err),
			logger.String("frontrun_tx", frontrunHash.Hex()),
		)
		// Frontrun already sent as a flash-loan arb — it's self-contained,
		// will either profit or revert. No stuck tokens.
		boe.resyncLocalNonce(ctx)
		return
	}

	// Advance nonce by 2 (both txs sent)
	boe.incrementLocalNonce()
	boe.incrementLocalNonce()
	boe.executeMu.Unlock()

	ms.totalSent.Add(2)

	logger.Info("[BSC-MP] Sandwich submitted (flash loan)",
		logger.String("victim_tx", opp.Victim.TxHash.Hex()),
		logger.String("frontrun_tx", frontrunHash.Hex()),
		logger.String("backrun_tx", backrunHash.Hex()),
		logger.String("profit_usd", opp.ProfitUSD.String()),
		logger.String("frontrun_amount", opp.FrontrunAmount.String()),
		logger.Uint64("victim_pool", opp.VictimPoolIdx),
		logger.Uint64("second_pool", opp.SecondPoolIdx),
	)

	// Track sandwich receipts and publish results to frontend
	go ms.trackSandwichReceipts(frontrunHash, backrunHash, opp)
}

// trackSandwichReceipts monitors sandwich frontrun + backrun transactions and publishes
// results to the frontend via WebSocket.
func (ms *BSCMempoolScanner) trackSandwichReceipts(frontrunHash, backrunHash common.Hash, opp *SandwichOpportunity) {
	boe := ms.executor

	ctx, cancel := context.WithTimeout(boe.ctx, 30*time.Second)
	defer cancel()

	// Track frontrun receipt
	frontrunReceipt, err := boe.evmClient.WaitForReceipt(ctx, frontrunHash, 30*time.Second)
	if err != nil {
		logger.Warn("[BSC-MP] Sandwich frontrun receipt failed",
			logger.String("tx", frontrunHash.Hex()),
			logger.Err(err),
		)
	}

	// Track backrun receipt
	backrunReceipt, err := boe.evmClient.WaitForReceipt(ctx, backrunHash, 30*time.Second)
	if err != nil {
		logger.Warn("[BSC-MP] Sandwich backrun receipt failed",
			logger.String("tx", backrunHash.Hex()),
			logger.Err(err),
		)
	}

	if boe.executor == nil {
		return
	}

	// Determine flash source name
	flashLoanSource := "own_funds"
	switch BSCFlashSourceType(opp.FlashSource) {
	case BSCFlashPCSV3:
		flashLoanSource = "pancakeswap_v3"
	case BSCFlashPCSV2:
		flashLoanSource = "pancakeswap_v2"
	case BSCFlashDODO:
		flashLoanSource = "dodo_v2"
	case BSCFlashBiSwap:
		flashLoanSource = "biswap"
	case BSCFlashThena:
		flashLoanSource = "thena"
	case BSCFlashAAVE:
		flashLoanSource = "aave_v3"
	}

	// Publish combined sandwich result (both TXs as one trade)
	status := ExecutionStatusConfirmed
	var blockNum uint64
	var gasUsed uint64

	frontrunOK := frontrunReceipt != nil && frontrunReceipt.Status == types.ReceiptStatusSuccessful
	backrunOK := backrunReceipt != nil && backrunReceipt.Status == types.ReceiptStatusSuccessful

	if !frontrunOK && !backrunOK {
		status = ExecutionStatusFailed
	} else if !frontrunOK || !backrunOK {
		// Partial success — at least one leg worked (each is self-contained flash loan arb)
		status = ExecutionStatusConfirmed
	}

	if backrunReceipt != nil && backrunReceipt.BlockNumber != nil {
		blockNum = backrunReceipt.BlockNumber.Uint64()
		gasUsed += backrunReceipt.GasUsed
	}
	if frontrunReceipt != nil {
		gasUsed += frontrunReceipt.GasUsed
		if blockNum == 0 && frontrunReceipt.BlockNumber != nil {
			blockNum = frontrunReceipt.BlockNumber.Uint64()
		}
	}

	profitUSD := opp.ProfitUSD
	if status == ExecutionStatusFailed {
		profitUSD = decimal.Zero
	}

	route := fmt.Sprintf("sandwich:%s->%s", opp.TokenIn.Hex()[:8], opp.TokenOut.Hex()[:8])

	result := &ExecutionResult{
		ID:              backrunHash.Hex(),
		OpportunityID:   route,
		Status:          status,
		TxHash:          backrunHash.Hex(),
		TxHashes:        []string{frontrunHash.Hex(), backrunHash.Hex()},
		BlockNumber:     blockNum,
		GasUsed:         gasUsed,
		ActualProfitUSD: profitUSD,
		SubmittedAt:     time.Now(),
		ConfirmedAt:     time.Now(),
		Chain:           "bsc",
		ExecutionMode:   "onchain",
		ContractAddress: boe.contractAddr.Hex(),
		FlashLoanSource: flashLoanSource,
		StrategyType:    "sandwich",
	}

	if opp.FrontrunAmount != nil {
		result.AmountIn = new(big.Int).Set(opp.FrontrunAmount)
	}

	if frontrunOK || backrunOK {
		logger.Info("[BSC-MP] Sandwich SUCCESS",
			logger.String("frontrun_tx", frontrunHash.Hex()),
			logger.String("backrun_tx", backrunHash.Hex()),
			logger.String("profit_usd", profitUSD.String()),
			logger.Uint64("gas_used", gasUsed),
			logger.Bool("frontrun_ok", frontrunOK),
			logger.Bool("backrun_ok", backrunOK),
		)
	} else {
		logger.Warn("[BSC-MP] Sandwich FAILED",
			logger.String("frontrun_tx", frontrunHash.Hex()),
			logger.String("backrun_tx", backrunHash.Hex()),
		)
		boe.totalReverts.Add(1)
	}

	boe.executor.PublishResult(result)
}

// txpoolPollingLoop polls txpool_content at regular intervals.
func (ms *BSCMempoolScanner) txpoolPollingLoop(ctx context.Context) {
	interval := time.Duration(ms.executor.config.Chains.BSC.Mempool.TxpoolPollIntervalMs) * time.Millisecond
	if interval == 0 {
		interval = 100 * time.Millisecond
	}

	logger.Info("[BSC-MP] txpool polling started",
		logger.String("interval", interval.String()),
	)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ms.pollTxpool(ctx)
		}
	}
}

// pollTxpool fetches txpool_content and processes pending transactions.
// Uses raw JSON deserialization to handle unsupported tx types (e.g. EIP-7702 type 0x04)
// that would crash go-ethereum's types.Transaction unmarshaler.
func (ms *BSCMempoolScanner) pollTxpool(ctx context.Context) {
	// txpool_content returns all pending and queued transactions
	// This is a heavy RPC call — only use with local node (IPC)
	pool := ms.executor.evmClient.GetPool()
	if pool == nil {
		return
	}

	// Use raw RPC call for txpool_content
	client, err := pool.GetClient()
	if err != nil {
		return
	}

	// Deserialize as raw JSON first to avoid crash on unsupported tx types (EIP-7702 type 0x04).
	// go-ethereum v1.14.x only supports types 0x00-0x03. One bad tx kills the entire response
	// when using *types.Transaction directly.
	var rawResult map[string]map[string]map[string]json.RawMessage
	err = client.Client().CallContext(ctx, &rawResult, "txpool_content")
	if err != nil {
		return
	}

	// Process pending transactions
	rawPending, ok := rawResult["pending"]
	if !ok {
		return
	}

	var parseErrors int64
	for _, txsByNonce := range rawPending {
		for _, rawTx := range txsByNonce {
			// Parse each tx individually — skip unsupported types instead of crashing
			var tx types.Transaction
			if err := tx.UnmarshalJSON(rawTx); err != nil {
				parseErrors++
				continue
			}
			ms.totalScanned.Add(1)

			to := tx.To()
			if to == nil {
				continue
			}

			// Skip our own transactions to avoid self-sandwiching
			if ms.executor.wallet != nil {
				signer := types.LatestSignerForChainID(tx.ChainId())
				if sender, err := types.Sender(signer, &tx); err == nil {
					if sender == ms.executor.wallet.Address() {
						continue
					}
				}
			}

			// Filter: only process txs targeting our routers or route pool addresses
			_, isRouter := ms.knownRouters[*to]
			ms.routePoolAddrsMu.RLock()
			_, isRoutePool := ms.routePoolAddrs[*to]
			ms.routePoolAddrsMu.RUnlock()

			if !isRouter && !isRoutePool {
				ms.totalSkipped.Add(1)
				continue
			}

			// Dedup (store with timestamp for time-based cleanup)
			txHash := tx.Hash()
			if _, loaded := ms.seenTxs.LoadOrStore(txHash, time.Now().UnixNano()); loaded {
				continue
			}

			// Direct pool interaction (swap on our pool contract)
			if isRoutePool && !isRouter {
				ms.processDirectPoolTx(ctx, &tx)
				continue
			}

			// Router-mediated swap: check selector
			data := tx.Data()
			if len(data) < 4 {
				continue
			}

			var sel [4]byte
			copy(sel[:], data[:4])
			_, isSwap := ms.swapSelectors[sel]
			if !isSwap {
				continue
			}

			ms.totalMatched.Add(1)

			// Decode and process the swap
			swap := ms.decodeSwapCalldata(&tx, ms.swapSelectors[sel])
			if swap == nil {
				ms.totalDecodeNil.Add(1)
				continue
			}
			swap.Router = *to

			// Check minimum value (skip if price oracle returns 0 for tokenIn)
			minValueUSD := ms.executor.config.Chains.BSC.Mempool.MinValueUSD
			if minValueUSD > 0 {
				swapValueUSD := ms.estimateSwapValueUSD(swap)
				if swapValueUSD.IsZero() {
					// Price not found for tokenIn — don't filter, just skip value check
					// This token might still be part of a valid arb route
				} else if swapValueUSD.LessThan(decimal.NewFromFloat(minValueUSD)) {
					ms.totalLowValue.Add(1)
					continue
				}
			}

			// Evaluate backrun + sandwich
			ms.evaluateSwapOpportunity(ctx, swap)
		}
	}
}

// statsLoop periodically logs mempool scanner statistics.
func (ms *BSCMempoolScanner) statsLoop(ctx context.Context) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Compute breakdown
			matched := ms.totalMatched.Load()
			decNil := ms.totalDecodeNil.Load()
			lowVal := ms.totalLowValue.Load()
			noGraph := ms.totalNoGraph.Load()
			noRes := ms.totalNoReserves.Load()
			noPool := ms.totalNoPool.Load()
			noRoutes := ms.totalNoRoutes.Load()
			evaluated := ms.totalEvaluated.Load()
			arbs := ms.totalArbs.Load()
			// Swaps that reached findBackrun = matched - decNil - lowVal
			reached := int64(0)
			if matched > decNil+lowVal {
				reached = int64(matched - decNil - lowVal)
			}

			logger.Info("[BSC-MP] Stats",
				logger.Uint64("pending", ms.totalPending.Load()),
				logger.Uint64("skipped", ms.totalSkipped.Load()),
				logger.Uint64("scanned", ms.totalScanned.Load()),
				logger.Uint64("direct_pool", ms.totalDirectPool.Load()),
				logger.Uint64("matched", matched),
				logger.Uint64("decode_nil", decNil),
				logger.Uint64("low_value", lowVal),
				logger.Int64("reached_backrun", reached),
				logger.Uint64("no_graph", noGraph),
				logger.Uint64("no_reserves", noRes),
				logger.Uint64("no_pool", noPool),
				logger.Uint64("no_routes", noRoutes),
				logger.Uint64("routes_evaluated", evaluated),
				logger.Uint64("arbs", arbs),
				logger.Uint64("sent", ms.totalSent.Load()),
				logger.Uint64("crossdex_checks", ms.totalCrossDeX.Load()),
				logger.Uint64("crossdex_no_pair", ms.totalCrossDeXNoPair.Load()),
				logger.Uint64("crossdex_arbs", ms.totalCrossDeXArbs.Load()),
				logger.Uint64("discovery_tried", ms.totalDiscoveryTried.Load()),
				logger.Uint64("discovery_found", ms.totalDiscovered.Load()),
			)

			// Time-based cleanup of seenTxs (delete entries older than 5 minutes)
			cutoff := time.Now().Add(-5 * time.Minute).UnixNano()
			ms.seenTxs.Range(func(key, value interface{}) bool {
				if ts, ok := value.(int64); ok && ts < cutoff {
					ms.seenTxs.Delete(key)
				}
				return true
			})
		}
	}
}

// GetStats returns mempool scanner statistics.
func (ms *BSCMempoolScanner) GetStats() map[string]uint64 {
	return map[string]uint64{
		"total_pending":          ms.totalPending.Load(),
		"total_scanned":          ms.totalScanned.Load(),
		"total_matched":          ms.totalMatched.Load(),
		"total_low_value":        ms.totalLowValue.Load(),
		"total_no_pool":          ms.totalNoPool.Load(),
		"total_no_routes":        ms.totalNoRoutes.Load(),
		"total_routes_evaluated": ms.totalEvaluated.Load(),
		"total_arbs":             ms.totalArbs.Load(),
		"total_discovered":       ms.totalDiscovered.Load(),
		"total_sent":             ms.totalSent.Load(),
	}
}

// triggerPoolDiscovery sends async discovery requests for token pairs not in the graph.
// Tries ALL V2 factories for every hop — not just the router's mapped factory.
// Non-blocking: if channel is full, requests are dropped. Dedup via 5-minute TTL cache per (pair, factory).
func (ms *BSCMempoolScanner) triggerPoolDiscovery(swap *PendingSwap) {
	zeroAddr := common.Address{}
	for i := 0; i < len(swap.Path)-1; i++ {
		tokenA, tokenB := swap.Path[i], swap.Path[i+1]

		// Skip garbage addresses from V3 packed path decoding
		if tokenA == zeroAddr || tokenB == zeroAddr || tokenA == tokenB {
			continue
		}

		// Record tokens as trending for expanded V3 discovery
		if ms.executor.poolSyncer != nil {
			ms.executor.poolSyncer.AddTrendingToken(tokenA)
			ms.executor.poolSyncer.AddTrendingToken(tokenB)
		}

		pk := makePairKey(tokenA, tokenB)

		// Try ALL V2 factories — the token could be on any DEX
		for _, entry := range allBSCV2Factories {
			dedupKey := discoveryDedup{Pair: pk, Factory: entry.Factory}

			// Dedup: skip if attempted in last 5 minutes
			if last, loaded := ms.discoveryAttempted.Load(dedupKey); loaded {
				if time.Since(last.(time.Time)) < 5*time.Minute {
					continue
				}
			}
			ms.discoveryAttempted.Store(dedupKey, time.Now())

			// Non-blocking send — drop if channel full
			select {
			case ms.discoveryCh <- discoveryRequest{
				TokenA:   tokenA,
				TokenB:   tokenB,
				Factory:  entry.Factory,
				Name:     entry.Name,
				PoolType: entry.PoolType,
				Fee:      entry.Fee,
			}:
			default:
			}
		}
	}
}

// poolDiscoveryWorker processes pool discovery requests in background.
// Rate limited to 50/sec via ticker. Queries factory.getPair(), checks honeypot, fast-tracks.
func (ms *BSCMempoolScanner) poolDiscoveryWorker(ctx context.Context) {
	logger.Info("[BSC-MP] Pool discovery worker started")

	// Rate limit: process one request every 20ms (50/sec per worker)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	// Cleanup stale discoveryAttempted entries every 10 minutes
	cleanupTicker := time.NewTicker(10 * time.Minute)
	defer cleanupTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-cleanupTicker.C:
			ms.discoveryAttempted.Range(func(k, v interface{}) bool {
				if time.Since(v.(time.Time)) > 10*time.Minute {
					ms.discoveryAttempted.Delete(k)
				}
				return true
			})
		case req := <-ms.discoveryCh:
			// Wait for rate limit tick
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			ms.tryDiscoverPool(ctx, req)
		}
	}
}

// tryDiscoverPool queries factory.getPair(tokenA,tokenB) and fast-tracks the pool if found and safe.
func (ms *BSCMempoolScanner) tryDiscoverPool(ctx context.Context, req discoveryRequest) {
	ms.totalDiscoveryTried.Add(1)

	tA := req.TokenA.Hex()
	tB := req.TokenB.Hex()
	if len(tA) > 10 {
		tA = tA[:10]
	}
	if len(tB) > 10 {
		tB = tB[:10]
	}

	// getPair(address,address) selector = 0xe6a43905
	calldata := make([]byte, 68)
	calldata[0] = 0xe6
	calldata[1] = 0xa4
	calldata[2] = 0x39
	calldata[3] = 0x05
	copy(calldata[4+12:36], req.TokenA.Bytes())
	copy(calldata[36+12:68], req.TokenB.Bytes())

	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	result, err := ms.executor.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &req.Factory,
		Data: calldata,
	})
	if err != nil || len(result) < 32 {
		return // getPair call failed — factory unreachable or wrong ABI
	}

	poolAddr := common.BytesToAddress(result[12:32])
	if poolAddr == (common.Address{}) {
		return // no pool on this factory for this pair
	}

	// Check if already tracked
	ms.executor.poolsMu.RLock()
	_, exists := ms.executor.poolAddrToIdx[poolAddr]
	ms.executor.poolsMu.RUnlock()
	if exists {
		return // pool already in graph
	}

	// Derive token0/token1 from canonical ordering (lower address = token0).
	// This is how all Uniswap V2 forks assign token0/token1 — no need for eth_calls.
	token0, token1 := req.TokenA, req.TokenB
	if bytes.Compare(token0.Bytes(), token1.Bytes()) > 0 {
		token0, token1 = token1, token0
	}

	// At least one token must be a base token
	isBase0 := isBSCBaseToken(token0)
	isBase1 := isBSCBaseToken(token1)
	if !isBase0 && !isBase1 {
		return // neither token is a base token — can't build arb route
	}

	// Honeypot check for non-base tokens
	if ms.executor.poolSyncer != nil && ms.executor.poolSyncer.tokenSafetyChecker != nil {
		checker := ms.executor.poolSyncer.tokenSafetyChecker
		if !isBase0 {
			if unsafe, _ := checker("bsc", token0.Hex()); unsafe {
				return // token0 is honeypot/high-tax
			}
		}
		if !isBase1 {
			if unsafe, _ := checker("bsc", token1.Hex()); unsafe {
				return // token1 is honeypot/high-tax
			}
		}
	}

	pool := DiscoveredPool{
		Pool:      poolAddr,
		PoolType:  req.PoolType,
		Token0:    token0,
		Token1:    token1,
		Decimals0: 18, // default, will be corrected if known
		Decimals1: 18,
		Fee:       req.Fee,
		Factory:   req.Name,
	}

	// Try to resolve decimals from known cache
	if dec, ok := knownBSCDecimals[token0]; ok {
		pool.Decimals0 = dec
	}
	if dec, ok := knownBSCDecimals[token1]; ok {
		pool.Decimals1 = dec
	}

	ms.executor.FastTrackNewPool(pool)
	ms.totalDiscovered.Add(1)

	logger.Info("[BSC-MP] Discovered pool from mempool no_pool",
		logger.String("pool", poolAddr.Hex()[:18]),
		logger.String("token0", token0.Hex()[:10]),
		logger.String("token1", token1.Hex()[:10]),
		logger.String("factory", req.Name),
		logger.Uint64("total_discovered", ms.totalDiscovered.Load()),
	)
}

// isBSCBaseToken checks if an address is in the BSC base tokens list.
func isBSCBaseToken(addr common.Address) bool {
	for _, bt := range bscPoolBaseTokens {
		if bt == addr {
			return true
		}
	}
	return false
}
