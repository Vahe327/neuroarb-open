package executor

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/time/rate"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

//  POOL SYNCER — Discover on-chain pools and register them in ArbitrumFlashBot
//
//  Flow:
//  1. Load already-registered pools from contract (getPoolCount + getPoolBatch)
//  2. Discover pools from 17 Arbitrum DEX factories
//  3. Filter: keep only pools with at least one base token (WETH, USDC, etc.)
//  4. Register unregistered pools in batches via registerPoolBatch()
//
//  Supports: V2, V3, Solidly, Algebra, LiquidityBook factories

// PoolSyncer handles discovering and registering pools in the ArbitrumFlashBot contract.
type PoolSyncer struct {
	evmClient    *evm.EVMClient
	contractAddr common.Address
	contractABI  abi.ABI

	// Known DEX factories on Arbitrum
	factories []DEXFactory

	// Discovered pools (not yet registered)
	discovered   map[common.Address]DiscoveredPool
	discoveredMu sync.Mutex

	// Already registered pools (in contract)
	registered   map[common.Address]bool
	registeredMu sync.RWMutex

	// Rate limiting for factory queries
	limiter *rate.Limiter

	// Config
	maxPoolsToRegister int // max pools per sync cycle
	batchSize          int // batch size for registerPoolBatch (max 200)

	// Wallet for signing txs
	wallet  *evm.Wallet
	chainID *big.Int

	// Decimals cache to avoid repeated queries
	decimalsCache   map[common.Address]uint8
	decimalsCacheMu sync.RWMutex

	// Factory ABI cache (parsed once)
	v2FactoryABI abi.ABI
	v3FactoryABI abi.ABI
	algebraABI   abi.ABI
	lbFactoryABI abi.ABI
	v2PairABI    abi.ABI
	lbPairABI    abi.ABI
	erc20ABI     abi.ABI
}

// DEXFactory represents a DEX factory for pool discovery.
type DEXFactory struct {
	Name          string
	Address       common.Address
	PoolType      uint8    // matches PoolType enum in contract
	Fee           uint32   // default fee in bps (V2) or fee tier (V3)
	IsV3          bool     // true for V3/Algebra (use different discovery)
	FeeTiers      []uint32 // V3: [100, 500, 3000, 10000]
	HasPerPairFee bool     // true for BiSwap/NomiSwap: query per-pair swapFee()
	IsRamsesCL    bool     // true for Ramses/Shadow CL: getPool(t0,t1,int24 tickSpacing) instead of uint24 fee
	TickSpacings  []int32  // Ramses CL tick spacing values for discovery
	IsAlgebra     bool     // true for Algebra V4: poolByPair(t0,t1) + globalState()
}

// DiscoveredPool represents a pool found on-chain but not yet registered.
type DiscoveredPool struct {
	Pool      common.Address
	PoolType  uint8
	Token0    common.Address
	Token1    common.Address
	Decimals0 uint8
	Decimals1 uint8
	Fee       uint32
	Factory   string
	Stable    bool // Solidly: true = stable swap (x³y+y³x=k), false = volatile (xy=k)
}

// NOTE: OnchainPoolInfo is defined in arbitrum_onchain.go

// Arbitrum base tokens used for pool filtering.
// Only pools containing at least one of these are worth registering.
var arbitrumBaseTokens = []common.Address{
	common.HexToAddress("0x82aF49447D8a07e3bd95BD0d56f35241523fBab1"), // WETH
	common.HexToAddress("0xaf88d065e77c8cC2239327C5EDb3A432268e5831"), // USDC
	common.HexToAddress("0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8"), // USDC.e
	common.HexToAddress("0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9"), // USDT
	common.HexToAddress("0x2f2a2543B76A4166549F7AaB2e75Bef0aefC5B0f"), // WBTC
	common.HexToAddress("0x912CE59144191C1204E64559FE8253a0e49E6548"), // ARB
}

// Additional common tokens for V3 pair enumeration (used with base tokens).
var arbitrumCommonTokens = []common.Address{
	common.HexToAddress("0x82aF49447D8a07e3bd95BD0d56f35241523fBab1"), // WETH
	common.HexToAddress("0xaf88d065e77c8cC2239327C5EDb3A432268e5831"), // USDC
	common.HexToAddress("0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8"), // USDC.e
	common.HexToAddress("0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9"), // USDT
	common.HexToAddress("0x2f2a2543B76A4166549F7AaB2e75Bef0aefC5B0f"), // WBTC
	common.HexToAddress("0x912CE59144191C1204E64559FE8253a0e49E6548"), // ARB
	common.HexToAddress("0xfc5A1A6EB076a2C7aD06eD22C90d7E710E35ad0a"), // GMX
	common.HexToAddress("0xf97f4df75117a78c1A5a0DBb814Af92458539FB4"), // LINK
	common.HexToAddress("0xFa7F8980b0f1E64A2062791cc3b0871572f1F7f0"), // UNI
	common.HexToAddress("0x3d9907F9a368ad0a51Be60f7Da3b97cf940982D8"), // GRAIL
	common.HexToAddress("0x11cDb42B0EB46D95f990BeDD4695A6e3fA034978"), // CRV
	common.HexToAddress("0xDA10009cBd5D07dd0CeCc66161FC93D7c9000da1"), // DAI
}

// maxTotalRegistered is the absolute cap on pools in the contract.
const maxTotalRegistered = 5000

// ABI JSON fragments for factory/pair/token queries.
const v2FactoryABIJSON = `[
	{"inputs":[],"name":"allPairsLength","outputs":[{"type":"uint256"}],"stateMutability":"view","type":"function"},
	{"inputs":[{"name":"","type":"uint256"}],"name":"allPairs","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"}
]`

const v3FactoryABIJSON = `[
	{"inputs":[{"name":"tokenA","type":"address"},{"name":"tokenB","type":"address"},{"name":"fee","type":"uint24"}],"name":"getPool","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"}
]`

const algebraFactoryABIJSON = `[
	{"inputs":[{"name":"tokenA","type":"address"},{"name":"tokenB","type":"address"}],"name":"poolByPair","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"}
]`

// solidlyFactoryABIJSON is for Solidly/Aerodrome factories that use allPoolsLength/allPools
// instead of the V2 convention allPairsLength/allPairs.
const solidlyFactoryABIJSON = `[
	{"inputs":[],"name":"allPoolsLength","outputs":[{"type":"uint256"}],"stateMutability":"view","type":"function"},
	{"inputs":[{"name":"","type":"uint256"}],"name":"allPools","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"}
]`

const lbFactoryABIJSON = `[
	{"inputs":[],"name":"getNumberOfLBPairs","outputs":[{"type":"uint256"}],"stateMutability":"view","type":"function"},
	{"inputs":[{"name":"index","type":"uint256"}],"name":"getLBPairAtIndex","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"}
]`

const v2PairABIJSON = `[
	{"inputs":[],"name":"token0","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"token1","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"}
]`

const lbPairABIJSON = `[
	{"inputs":[],"name":"getTokenX","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"getTokenY","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"getStaticFeeParameters","outputs":[{"name":"baseFactor","type":"uint16"},{"name":"filterPeriod","type":"uint16"},{"name":"decayPeriod","type":"uint16"},{"name":"reductionFactor","type":"uint16"},{"name":"variableFeeControl","type":"uint24"},{"name":"protocolShare","type":"uint16"},{"name":"maxVolatilityAccumulator","type":"uint24"}],"stateMutability":"view","type":"function"},
	{"inputs":[{"name":"id","type":"uint24"}],"name":"getBin","outputs":[{"name":"binReserveX","type":"uint128"},{"name":"binReserveY","type":"uint128"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"getActiveId","outputs":[{"name":"activeId","type":"uint24"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"getBinStep","outputs":[{"name":"binStep","type":"uint16"}],"stateMutability":"view","type":"function"}
]`

const erc20ABIJSON = `[
	{"inputs":[],"name":"decimals","outputs":[{"type":"uint8"}],"stateMutability":"view","type":"function"}
]`

// aerodromePoolFeeABIJSON is for querying the actual fee from Aerodrome/Solidly pools.
// Aerodrome V2 pools expose fee() returning uint256 (fee in bps).
const aerodromePoolFeeABIJSON = `[
	{"inputs":[],"name":"fee","outputs":[{"type":"uint256"}],"stateMutability":"view","type":"function"}
]`

// NewPoolSyncer creates a new PoolSyncer with all 17 Arbitrum DEX factories.
func NewPoolSyncer(
	evmClient *evm.EVMClient,
	contractAddr common.Address,
	contractABI abi.ABI,
	wallet *evm.Wallet,
	chainID *big.Int,
) *PoolSyncer {
	// Parse factory ABIs (these are small and static, parse once)
	v2Fabi, err := abi.JSON(strings.NewReader(v2FactoryABIJSON))
	if err != nil {
		logger.Error("Failed to parse V2 factory ABI", logger.Err(err))
	}
	v3Fabi, err := abi.JSON(strings.NewReader(v3FactoryABIJSON))
	if err != nil {
		logger.Error("Failed to parse V3 factory ABI", logger.Err(err))
	}
	algAbi, err := abi.JSON(strings.NewReader(algebraFactoryABIJSON))
	if err != nil {
		logger.Error("Failed to parse Algebra factory ABI", logger.Err(err))
	}
	lbFabi, err := abi.JSON(strings.NewReader(lbFactoryABIJSON))
	if err != nil {
		logger.Error("Failed to parse LB factory ABI", logger.Err(err))
	}
	v2Pabi, err := abi.JSON(strings.NewReader(v2PairABIJSON))
	if err != nil {
		logger.Error("Failed to parse V2 pair ABI", logger.Err(err))
	}
	lbPabi, err := abi.JSON(strings.NewReader(lbPairABIJSON))
	if err != nil {
		logger.Error("Failed to parse LB pair ABI", logger.Err(err))
	}
	erc20Abi, err := abi.JSON(strings.NewReader(erc20ABIJSON))
	if err != nil {
		logger.Error("Failed to parse ERC20 ABI", logger.Err(err))
	}

	s := &PoolSyncer{
		evmClient:    evmClient,
		contractAddr: contractAddr,
		contractABI:  contractABI,
		wallet:       wallet,
		chainID:      chainID,

		discovered:    make(map[common.Address]DiscoveredPool),
		registered:    make(map[common.Address]bool),
		decimalsCache: make(map[common.Address]uint8),

		limiter:            rate.NewLimiter(rate.Limit(15), 3), // 15 req/sec, burst 3
		maxPoolsToRegister: 2000,
		batchSize:          5, // very small: 1 invalid pool reverts entire batch

		v2FactoryABI: v2Fabi,
		v3FactoryABI: v3Fabi,
		algebraABI:   algAbi,
		lbFactoryABI: lbFabi,
		v2PairABI:    v2Pabi,
		lbPairABI:    lbPabi,
		erc20ABI:     erc20Abi,
	}

	// Initialize all 17 Arbitrum DEX factories
	s.factories = []DEXFactory{
		// V2 factories (PoolType=0)
		{Name: "uniswap_v2", Address: common.HexToAddress("0xf1D7CC64Fb4452F05c498126312eBE29f30Fbcf9"), PoolType: 0, Fee: 30},
		{Name: "sushiswap", Address: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), PoolType: 0, Fee: 30},
		{Name: "camelot_v2", Address: common.HexToAddress("0x6EcCab422D763aC031210895C81787E87B43A652"), PoolType: 0, Fee: 30},
		{Name: "traderjoe_v2", Address: common.HexToAddress("0x8e42f2F4101563bF679975178e880FD87d3eFd4e"), PoolType: 0, Fee: 30},
		{Name: "zyberswap", Address: common.HexToAddress("0xAC2ee06A14c52570Ef3B9812Ed240BCe359772e7"), PoolType: 0, Fee: 30},

		// V3 factories (PoolType=1, IsV3=true)
		{Name: "uniswap_v3", Address: common.HexToAddress("0x1F98431c8aD98523631AE4a59f267346ea31F984"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},
		{Name: "pancakeswap_v3", Address: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 2500, 10000}},
		{Name: "sushiswap_v3", Address: common.HexToAddress("0x1af415a1EbA07a4986a52B6f2e7dE7003D82231e"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},
		{Name: "kyberswap", Address: common.HexToAddress("0xC7a590291e07B9fe9E64b86c58fD8fC764308C4A"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000}},

		// Solidly factories (PoolType=2)
		{Name: "ramses", Address: common.HexToAddress("0xAAA20D08e59F6561f242b08513D36266C5A29415"), PoolType: 2, Fee: 30},
		{Name: "chronos", Address: common.HexToAddress("0xCe9240869391928253Ed9cc9Bcb8cb98CB5B0722"), PoolType: 2, Fee: 30},

		// Algebra factories (PoolType=3, IsV3=true, no FeeTiers)
		{Name: "camelot_v3", Address: common.HexToAddress("0x1a3c9B1d2F0529D97f2afC5136Cc23e58f1FD35B"), PoolType: 3, IsV3: true},
		{Name: "camelot_v4", Address: common.HexToAddress("0xBefC4b405041c5833f53412fF997ed2f697a2f37"), PoolType: 3, IsV3: true},

		// LiquidityBook factory (PoolType=4)
		{Name: "traderjoe_lb", Address: common.HexToAddress("0xb43120c4745967fa9b93E79C149E66B0f2D6Fe0c"), PoolType: 4, Fee: 0},
	}

	return s
}

// SyncPools is the main synchronization function.
// It loads existing registrations, discovers new pools, filters, and registers them.
func (s *PoolSyncer) SyncPools(ctx context.Context) error {
	logger.Info("Pool sync started",
		logger.String("contract", s.contractAddr.Hex()),
		logger.Int("factories", len(s.factories)),
	)

	// Step 1: Load already-registered pools from contract
	existingPools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		logger.Warn("Failed to load registered pools from contract, starting fresh",
			logger.Err(err),
		)
	} else {
		s.registeredMu.Lock()
		for _, p := range existingPools {
			s.registered[p.Pool] = true
		}
		s.registeredMu.Unlock()

		logger.Info("Loaded registered pools from contract",
			logger.Int("count", len(existingPools)),
		)
	}

	// Check if we already hit the cap
	s.registeredMu.RLock()
	currentRegistered := len(s.registered)
	s.registeredMu.RUnlock()

	if currentRegistered >= maxTotalRegistered {
		logger.Warn("Maximum registered pools reached, skipping discovery",
			logger.Int("registered", currentRegistered),
			logger.Int("max", maxTotalRegistered),
		)
		return nil
	}

	// Step 2: Discover pools from all factories
	totalDiscovered := 0
	for _, factory := range s.factories {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		var pools []DiscoveredPool
		var discErr error

		switch {
		case factory.PoolType == 4:
			// LiquidityBook
			pools, discErr = s.discoverLBPools(ctx, factory)
		case factory.PoolType == 3:
			// Algebra (single pool per pair, no fee tiers)
			pools, discErr = s.discoverAlgebraPools(ctx, factory, arbitrumCommonTokens)
		case factory.IsV3:
			// V3 (multiple fee tiers)
			pools, discErr = s.discoverV3Pools(ctx, factory, arbitrumCommonTokens)
		case factory.PoolType == 0 || factory.PoolType == 2:
			// V2 and Solidly (iterable factory)
			pools, discErr = s.discoverV2Pools(ctx, factory)
		default:
			logger.Warn("Unknown factory type, skipping",
				logger.String("factory", factory.Name),
				logger.Int("pool_type", int(factory.PoolType)),
			)
			continue
		}

		if discErr != nil {
			logger.Warn("Factory discovery failed, continuing with others",
				logger.String("factory", factory.Name),
				logger.Err(discErr),
			)
			continue
		}

		// Add discovered pools (deduplicate by pool address)
		added := 0
		s.discoveredMu.Lock()
		s.registeredMu.RLock()
		for _, p := range pools {
			if s.registered[p.Pool] {
				continue
			}
			if _, exists := s.discovered[p.Pool]; exists {
				continue
			}
			s.discovered[p.Pool] = p
			added++
		}
		s.registeredMu.RUnlock()
		s.discoveredMu.Unlock()

		totalDiscovered += added
		logger.Info("Discovered pools from factory",
			logger.String("factory", factory.Name),
			logger.Int("found", len(pools)),
			logger.Int("new", added),
		)
	}

	logger.Info("Pool discovery complete",
		logger.Int("total_discovered", totalDiscovered),
	)

	// Step 3: Filter and register
	s.discoveredMu.Lock()
	toRegister := make([]DiscoveredPool, 0, len(s.discovered))
	for _, p := range s.discovered {
		if len(toRegister) >= s.maxPoolsToRegister {
			break
		}
		toRegister = append(toRegister, p)
	}
	s.discoveredMu.Unlock()

	if len(toRegister) == 0 {
		logger.Info("No new pools to register")
		return nil
	}

	// Cap at remaining capacity
	remaining := maxTotalRegistered - currentRegistered
	if len(toRegister) > remaining {
		toRegister = toRegister[:remaining]
	}

	logger.Info("Registering new pools in contract",
		logger.Int("count", len(toRegister)),
	)

	registered := s.registerPoolsWithFallback(ctx, toRegister)

	// Remove successfully registered pools from discovered
	s.discoveredMu.Lock()
	s.registeredMu.RLock()
	for addr := range s.discovered {
		if s.registered[addr] {
			delete(s.discovered, addr)
		}
	}
	s.registeredMu.RUnlock()
	s.discoveredMu.Unlock()

	s.registeredMu.RLock()
	finalCount := len(s.registered)
	s.registeredMu.RUnlock()

	logger.Info("Pool sync complete",
		logger.Int("total_registered", finalCount),
		logger.Int("newly_registered", registered),
	)

	return nil
}

// GetAllPools returns all registered pools from the contract.
// Call after SyncPools to get the complete pool set.
func (s *PoolSyncer) GetAllPools(ctx context.Context) ([]OnchainPoolInfo, error) {
	return s.loadRegisteredPools(ctx)
}

// DBPool is a minimal interface for a pool from the database.
// Matches the fields from postgres.Pool needed for contract registration.
type DBPool struct {
	PoolAddress    string
	DEX            string
	Token0Address  string
	Token1Address  string
	Token0Decimals int
	Token1Decimals int
	FeeBps         int
}

// dexNameToPoolType maps config DEX names to contract PoolType enum.
//
//	0=V2, 1=V3, 2=Solidly, 3=Algebra, 4=LB
func dexNameToPoolType(dex string) (uint8, bool) {
	dex = strings.ToLower(dex)
	switch {
	// V2-style AMMs
	case dex == "uniswap_v2" || dex == "sushiswap" || dex == "camelot" ||
		dex == "traderjoe" || dex == "zyber" || dex == "zyberswap" ||
		dex == "baseswap" || dex == "swapbased" || dex == "alienbase_v2" ||
		dex == "uniswap_v2_base" || dex == "sushiswap_base":
		return 0, true
	// V3-style concentrated liquidity
	case dex == "uniswap_v3" || dex == "pancakeswap_v3" || dex == "sushiswap_v3" ||
		dex == "kyberswap_elastic" || dex == "kyberswap" ||
		dex == "uniswap_v3_base" || dex == "pancakeswap_v3_base" || dex == "sushiswap_v3_base" ||
		dex == "aerodrome_slipstream":
		return 1, true
	// Solidly (ve(3,3))
	case dex == "ramses" || dex == "ramses_v2" || dex == "chronos" || dex == "aerodrome" ||
		dex == "pharaoh" || dex == "pharaoh_avax" || dex == "velodrome" || dex == "velodrome_v2":
		return 2, true
	// Algebra (dynamic fee, single pool per pair)
	case dex == "camelot_v3" || dex == "camelot_v4":
		return 3, true
	// LiquidityBook
	case dex == "traderjoe_lb":
		return 4, true
	default:
		return 0, false
	}
}

// SyncFromDBPools takes pools already discovered by the scanner (from Postgres)
// and registers them in the ArbitrumFlashBot contract. This is much faster than
// re-discovering pools from factories via RPC.
//
// Strategy: try batch of 5 → if fail, try each pool individually.
// This handles invalid pools without wasting gas.
func (s *PoolSyncer) SyncFromDBPools(ctx context.Context, dbPools []DBPool) error {
	if len(dbPools) == 0 {
		return fmt.Errorf("no DB pools provided")
	}

	logger.Info("Pool sync from DB started",
		logger.String("contract", s.contractAddr.Hex()),
		logger.Int("db_pools", len(dbPools)),
	)

	// Step 1: Load already-registered pools from contract
	existingPools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		logger.Warn("Failed to load registered pools, starting fresh", logger.Err(err))
	} else {
		s.registeredMu.Lock()
		for _, p := range existingPools {
			s.registered[p.Pool] = true
		}
		s.registeredMu.Unlock()
		logger.Info("Loaded existing registered pools", logger.Int("count", len(existingPools)))
	}

	// Step 2: Convert DB pools to DiscoveredPool, filter valid ones
	baseSet := make(map[common.Address]bool, len(arbitrumBaseTokens))
	for _, t := range arbitrumBaseTokens {
		baseSet[t] = true
	}

	zeroAddr := common.Address{}
	var toRegister []DiscoveredPool
	skippedZero := 0
	skippedSame := 0
	skippedDex := 0
	skippedBase := 0

	s.registeredMu.RLock()
	for _, dp := range dbPools {
		if !common.IsHexAddress(dp.PoolAddress) || !common.IsHexAddress(dp.Token0Address) || !common.IsHexAddress(dp.Token1Address) {
			continue
		}

		poolAddr := common.HexToAddress(dp.PoolAddress)
		if s.registered[poolAddr] {
			continue
		}

		token0 := common.HexToAddress(dp.Token0Address)
		token1 := common.HexToAddress(dp.Token1Address)

		// Contract validation: reject zero addresses
		if poolAddr == zeroAddr || token0 == zeroAddr || token1 == zeroAddr {
			skippedZero++
			continue
		}

		// Contract validation: reject token0 == token1
		if token0 == token1 {
			skippedSame++
			continue
		}

		poolType, known := dexNameToPoolType(dp.DEX)
		if !known {
			skippedDex++
			continue
		}

		// Only pools with at least one base token (WETH, USDC, USDT, WBTC, ARB)
		if !baseSet[token0] && !baseSet[token1] {
			skippedBase++
			continue
		}

		dec0 := uint8(dp.Token0Decimals)
		dec1 := uint8(dp.Token1Decimals)
		if dec0 == 0 {
			dec0 = 18
		}
		if dec1 == 0 {
			dec1 = 18
		}

		fee := uint32(dp.FeeBps)
		if fee == 0 {
			fee = 30 // default 0.3%
		}

		// DB stores fees in bps (30 = 0.3%), but V3/Algebra graph simulation
		// expects hundredths of bps (3000 = 0.3%). Convert for V3 (type=1) and Algebra (type=3).
		// V2 (type=0), Solidly (type=2), and LB (type=4) use bps natively.
		if poolType == 1 || poolType == 3 {
			fee = fee * 100 // bps → hundredths of bps (e.g., 30 → 3000)
		}

		toRegister = append(toRegister, DiscoveredPool{
			Pool:      poolAddr,
			PoolType:  poolType,
			Token0:    token0,
			Token1:    token1,
			Decimals0: dec0,
			Decimals1: dec1,
			Fee:       fee,
			Factory:   dp.DEX,
		})

		if len(toRegister) >= maxTotalRegistered {
			break
		}
	}
	s.registeredMu.RUnlock()

	logger.Info("Filtered DB pools for registration",
		logger.Int("total_db", len(dbPools)),
		logger.Int("to_register", len(toRegister)),
		logger.Int("skipped_zero_addr", skippedZero),
		logger.Int("skipped_same_tokens", skippedSame),
		logger.Int("skipped_unknown_dex", skippedDex),
		logger.Int("skipped_no_base_token", skippedBase),
	)

	if len(toRegister) == 0 {
		logger.Info("No new pools to register from DB")
		return nil
	}

	// Step 3: Register with retry-per-pool strategy
	registered := s.registerPoolsWithFallback(ctx, toRegister)

	s.registeredMu.RLock()
	finalCount := len(s.registered)
	s.registeredMu.RUnlock()

	logger.Info("Pool sync from DB complete",
		logger.Int("total_in_contract", finalCount),
		logger.Int("newly_registered", registered),
		logger.Int("attempted", len(toRegister)),
	)

	return nil
}

// loadRegisteredPools queries the contract for all existing pools.
func (s *PoolSyncer) loadRegisteredPools(ctx context.Context) ([]OnchainPoolInfo, error) {
	// Step 1: Get pool count
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit wait: %w", err)
	}

	countData, err := s.contractABI.Pack("getPoolCount")
	if err != nil {
		return nil, fmt.Errorf("pack getPoolCount: %w", err)
	}

	countOut, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &s.contractAddr,
		Data: countData,
	})
	if err != nil {
		return nil, fmt.Errorf("call getPoolCount: %w", err)
	}

	countResults, err := s.contractABI.Methods["getPoolCount"].Outputs.Unpack(countOut)
	if err != nil {
		return nil, fmt.Errorf("unpack getPoolCount: %w", err)
	}
	if len(countResults) == 0 {
		return nil, fmt.Errorf("getPoolCount returned empty result")
	}

	poolCountBig, ok := countResults[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("getPoolCount result is not *big.Int")
	}

	poolCount := poolCountBig.Uint64()
	if poolCount == 0 {
		return nil, nil
	}

	logger.Info("Contract has registered pools",
		logger.Uint64("count", poolCount),
	)

	// Step 2: Fetch pools in batches of 200
	var allPools []OnchainPoolInfo
	batchSize := uint64(200)

	for offset := uint64(0); offset < poolCount; offset += batchSize {
		if ctx.Err() != nil {
			return allPools, ctx.Err()
		}

		end := offset + batchSize
		if end > poolCount {
			end = poolCount
		}

		// Build indices array
		indices := make([]*big.Int, 0, end-offset)
		for i := offset; i < end; i++ {
			indices = append(indices, new(big.Int).SetUint64(i))
		}

		batchCtx, batchCancel := context.WithTimeout(ctx, 10*time.Second)

		if err := s.limiter.Wait(batchCtx); err != nil {
			batchCancel()
			return allPools, fmt.Errorf("rate limit wait for batch at offset %d: %w", offset, err)
		}

		batchData, err := s.contractABI.Pack("getPoolBatch", indices)
		if err != nil {
			batchCancel()
			return allPools, fmt.Errorf("pack getPoolBatch at offset %d: %w", offset, err)
		}

		batchOut, err := s.evmClient.CallContract(batchCtx, ethereum.CallMsg{
			To:   &s.contractAddr,
			Data: batchData,
		})
		batchCancel()
		if err != nil {
			return allPools, fmt.Errorf("call getPoolBatch at offset %d: %w", offset, err)
		}

		batchResults, err := s.contractABI.Methods["getPoolBatch"].Outputs.Unpack(batchOut)
		if err != nil {
			return allPools, fmt.Errorf("unpack getPoolBatch at offset %d: %w", offset, err)
		}

		if len(batchResults) == 0 {
			continue
		}

		// batchResults[0] is []struct{...} — ABI tuple array
		poolInfos, err := s.decodePoolInfoArray(batchResults[0], offset)
		if err != nil {
			logger.Warn("Failed to decode pool batch, skipping",
				logger.Uint64("offset", offset),
				logger.Err(err),
			)
			continue
		}

		allPools = append(allPools, poolInfos...)
	}

	return allPools, nil
}

// decodePoolInfoArray decodes the ABI-returned pool info structs.
func (s *PoolSyncer) decodePoolInfoArray(raw interface{}, startIndex uint64) ([]OnchainPoolInfo, error) {
	// The ABI returns a slice of anonymous structs; we iterate them via reflection
	// go-ethereum ABI unpacks tuples into anonymous Go structs
	type abiPoolInfo struct {
		Pool      common.Address `abi:"pool"`
		PoolType  uint8          `abi:"poolType"`
		Token0    common.Address `abi:"token0"`
		Token1    common.Address `abi:"token1"`
		Decimals0 uint8          `abi:"decimals0"`
		Decimals1 uint8          `abi:"decimals1"`
		Fee       *big.Int       `abi:"fee"`
		Active    bool           `abi:"active"`
	}

	// go-ethereum ABI returns []struct for tuple arrays
	infos, ok := raw.([]struct {
		Pool      common.Address `json:"pool"`
		PoolType  uint8          `json:"poolType"`
		Token0    common.Address `json:"token0"`
		Token1    common.Address `json:"token1"`
		Decimals0 uint8          `json:"decimals0"`
		Decimals1 uint8          `json:"decimals1"`
		Fee       *big.Int       `json:"fee"`
		Active    bool           `json:"active"`
	})
	if !ok {
		return nil, fmt.Errorf("unexpected type for pool info array: %T", raw)
	}

	result := make([]OnchainPoolInfo, 0, len(infos))
	for i, info := range infos {
		fee := uint32(0)
		if info.Fee != nil {
			fee = uint32(info.Fee.Uint64())
		}
		result = append(result, OnchainPoolInfo{
			Index:     startIndex + uint64(i),
			Pool:      info.Pool,
			PoolType:  info.PoolType,
			Token0:    info.Token0,
			Token1:    info.Token1,
			Decimals0: info.Decimals0,
			Decimals1: info.Decimals1,
			Fee:       fee,
			Active:    info.Active,
		})
	}

	return result, nil
}

// discoverV2Pools discovers pools from a V2/Solidly factory by iterating allPairs.
func (s *PoolSyncer) discoverV2Pools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	// Get allPairsLength
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for %s allPairsLength: %w", factory.Name, err)
	}

	lengthData, err := s.v2FactoryABI.Pack("allPairsLength")
	if err != nil {
		return nil, fmt.Errorf("pack allPairsLength for %s: %w", factory.Name, err)
	}

	factoryAddr := factory.Address
	lengthOut, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: lengthData,
	})
	if err != nil {
		return nil, fmt.Errorf("call allPairsLength on %s: %w", factory.Name, err)
	}

	lengthResults, err := s.v2FactoryABI.Methods["allPairsLength"].Outputs.Unpack(lengthOut)
	if err != nil {
		return nil, fmt.Errorf("unpack allPairsLength for %s: %w", factory.Name, err)
	}
	if len(lengthResults) == 0 {
		return nil, nil
	}

	totalPairsBig, ok := lengthResults[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("allPairsLength result is not *big.Int for %s", factory.Name)
	}

	totalPairs := totalPairsBig.Uint64()
	if totalPairs == 0 {
		return nil, nil
	}

	// Cap at 1000 to avoid timeout
	maxPairs := uint64(1000)
	if totalPairs > maxPairs {
		logger.Info("Factory has more pairs than scan limit, scanning first batch",
			logger.String("factory", factory.Name),
			logger.Uint64("total", totalPairs),
			logger.Uint64("scanning", maxPairs),
		)
		totalPairs = maxPairs
	}

	logger.Info("Scanning V2/Solidly factory",
		logger.String("factory", factory.Name),
		logger.Uint64("pairs_to_scan", totalPairs),
	)

	baseTokenSet := makeBaseTokenSet()
	var pools []DiscoveredPool
	errCount := 0
	const maxConsecutiveErrors = 10

	for i := uint64(0); i < totalPairs; i++ {
		if ctx.Err() != nil {
			return pools, ctx.Err()
		}

		pool, token0, token1, err := s.getV2PairInfo(ctx, factory, i)
		if err != nil {
			errCount++
			if errCount >= maxConsecutiveErrors {
				logger.Warn("Too many consecutive errors scanning factory, stopping",
					logger.String("factory", factory.Name),
					logger.Uint64("stopped_at", i),
					logger.Err(err),
				)
				break
			}
			continue
		}
		errCount = 0

		// Filter: at least one base token
		if !isBaseToken(token0, baseTokenSet) && !isBaseToken(token1, baseTokenSet) {
			continue
		}

		// Skip zero address pools
		if pool == (common.Address{}) {
			continue
		}

		// Get decimals for both tokens
		dec0, err := s.getTokenDecimals(ctx, token0)
		if err != nil {
			logger.Debug("Failed to get decimals for token0, defaulting to 18",
				logger.String("token", token0.Hex()),
				logger.Err(err),
			)
			dec0 = 18
		}

		dec1, err := s.getTokenDecimals(ctx, token1)
		if err != nil {
			logger.Debug("Failed to get decimals for token1, defaulting to 18",
				logger.String("token", token1.Hex()),
				logger.Err(err),
			)
			dec1 = 18
		}

		pools = append(pools, DiscoveredPool{
			Pool:      pool,
			PoolType:  factory.PoolType,
			Token0:    token0,
			Token1:    token1,
			Decimals0: dec0,
			Decimals1: dec1,
			Fee:       factory.Fee,
			Factory:   factory.Name,
		})
	}

	return pools, nil
}

// getV2PairInfo gets the pair address and tokens for a V2 factory pair at index.
func (s *PoolSyncer) getV2PairInfo(ctx context.Context, factory DEXFactory, index uint64) (common.Address, common.Address, common.Address, error) {
	// Get pair address
	pairCtx, pairCancel := context.WithTimeout(ctx, 10*time.Second)
	defer pairCancel()

	if err := s.limiter.Wait(pairCtx); err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("rate limit: %w", err)
	}

	pairData, err := s.v2FactoryABI.Pack("allPairs", new(big.Int).SetUint64(index))
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("pack allPairs: %w", err)
	}

	factoryAddr := factory.Address
	pairOut, err := s.evmClient.CallContract(pairCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: pairData,
	})
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("call allPairs(%d): %w", index, err)
	}

	pairResults, err := s.v2FactoryABI.Methods["allPairs"].Outputs.Unpack(pairOut)
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("unpack allPairs: %w", err)
	}
	if len(pairResults) == 0 {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("allPairs returned empty")
	}

	pairAddr, ok := pairResults[0].(common.Address)
	if !ok {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("allPairs result is not address")
	}

	if pairAddr == (common.Address{}) {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("pair at index %d is zero address", index)
	}

	// Get token0
	token0, err := s.callAddressGetter(ctx, pairAddr, s.v2PairABI, "token0")
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("get token0 for pair %s: %w", pairAddr.Hex(), err)
	}

	// Get token1
	token1, err := s.callAddressGetter(ctx, pairAddr, s.v2PairABI, "token1")
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("get token1 for pair %s: %w", pairAddr.Hex(), err)
	}

	return pairAddr, token0, token1, nil
}

// discoverV3Pools discovers pools from a V3 factory by querying known token pairs at each fee tier.
func (s *PoolSyncer) discoverV3Pools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	if len(factory.FeeTiers) == 0 {
		return nil, nil
	}

	logger.Info("Scanning V3 factory",
		logger.String("factory", factory.Name),
		logger.Int("token_count", len(tokens)),
		logger.Int("fee_tiers", len(factory.FeeTiers)),
	)

	baseTokenSet := makeBaseTokenSet()
	var pools []DiscoveredPool

	// For each unique pair of tokens
	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			if ctx.Err() != nil {
				return pools, ctx.Err()
			}

			tokenA := tokens[i]
			tokenB := tokens[j]

			// At least one must be a base token
			if !isBaseToken(tokenA, baseTokenSet) && !isBaseToken(tokenB, baseTokenSet) {
				continue
			}

			// Try each fee tier
			for _, fee := range factory.FeeTiers {
				pool, err := s.getV3Pool(ctx, factory, tokenA, tokenB, fee)
				if err != nil {
					// Non-fatal: pool might not exist for this fee tier
					continue
				}

				if pool == (common.Address{}) {
					continue
				}

				// Get decimals
				dec0, err := s.getTokenDecimals(ctx, tokenA)
				if err != nil {
					dec0 = 18
				}
				dec1, err := s.getTokenDecimals(ctx, tokenB)
				if err != nil {
					dec1 = 18
				}

				// V3 pools have canonical token ordering; we use the order as given
				// since the factory sorts them internally
				t0, t1, d0, d1 := tokenA, tokenB, dec0, dec1
				if bytes.Compare(tokenA.Bytes(), tokenB.Bytes()) > 0 {
					t0, t1, d0, d1 = tokenB, tokenA, dec1, dec0
				}

				pools = append(pools, DiscoveredPool{
					Pool:      pool,
					PoolType:  factory.PoolType,
					Token0:    t0,
					Token1:    t1,
					Decimals0: d0,
					Decimals1: d1,
					Fee:       fee,
					Factory:   factory.Name,
				})
			}
		}
	}

	return pools, nil
}

// getV3Pool queries a V3 factory for a pool at a specific fee tier.
func (s *PoolSyncer) getV3Pool(ctx context.Context, factory DEXFactory, tokenA, tokenB common.Address, fee uint32) (common.Address, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return common.Address{}, fmt.Errorf("rate limit: %w", err)
	}

	data, err := s.v3FactoryABI.Pack("getPool", tokenA, tokenB, big.NewInt(int64(fee)))
	if err != nil {
		return common.Address{}, fmt.Errorf("pack getPool: %w", err)
	}

	factoryAddr := factory.Address
	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: data,
	})
	if err != nil {
		return common.Address{}, fmt.Errorf("call getPool: %w", err)
	}

	results, err := s.v3FactoryABI.Methods["getPool"].Outputs.Unpack(out)
	if err != nil {
		return common.Address{}, fmt.Errorf("unpack getPool: %w", err)
	}
	if len(results) == 0 {
		return common.Address{}, nil
	}

	addr, ok := results[0].(common.Address)
	if !ok {
		return common.Address{}, fmt.Errorf("getPool result is not address")
	}

	return addr, nil
}

// discoverAlgebraPools discovers pools from an Algebra factory (single pool per pair, no fee tiers).
func (s *PoolSyncer) discoverAlgebraPools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	logger.Info("Scanning Algebra factory",
		logger.String("factory", factory.Name),
		logger.Int("token_count", len(tokens)),
	)

	baseTokenSet := makeBaseTokenSet()
	var pools []DiscoveredPool

	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			if ctx.Err() != nil {
				return pools, ctx.Err()
			}

			tokenA := tokens[i]
			tokenB := tokens[j]

			if !isBaseToken(tokenA, baseTokenSet) && !isBaseToken(tokenB, baseTokenSet) {
				continue
			}

			pool, err := s.getAlgebraPool(ctx, factory, tokenA, tokenB)
			if err != nil {
				continue
			}

			if pool == (common.Address{}) {
				continue
			}

			dec0, err := s.getTokenDecimals(ctx, tokenA)
			if err != nil {
				dec0 = 18
			}
			dec1, err := s.getTokenDecimals(ctx, tokenB)
			if err != nil {
				dec1 = 18
			}

			// Canonical ordering
			t0, t1, d0, d1 := tokenA, tokenB, dec0, dec1
			if bytes.Compare(tokenA.Bytes(), tokenB.Bytes()) > 0 {
				t0, t1, d0, d1 = tokenB, tokenA, dec1, dec0
			}

			pools = append(pools, DiscoveredPool{
				Pool:      pool,
				PoolType:  factory.PoolType,
				Token0:    t0,
				Token1:    t1,
				Decimals0: d0,
				Decimals1: d1,
				Fee:       0, // Algebra: dynamic fee, set to 0
				Factory:   factory.Name,
			})
		}
	}

	return pools, nil
}

// getAlgebraPool queries an Algebra factory for a pool by token pair.
func (s *PoolSyncer) getAlgebraPool(ctx context.Context, factory DEXFactory, tokenA, tokenB common.Address) (common.Address, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return common.Address{}, fmt.Errorf("rate limit: %w", err)
	}

	data, err := s.algebraABI.Pack("poolByPair", tokenA, tokenB)
	if err != nil {
		return common.Address{}, fmt.Errorf("pack poolByPair: %w", err)
	}

	factoryAddr := factory.Address
	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: data,
	})
	if err != nil {
		return common.Address{}, fmt.Errorf("call poolByPair: %w", err)
	}

	results, err := s.algebraABI.Methods["poolByPair"].Outputs.Unpack(out)
	if err != nil {
		return common.Address{}, fmt.Errorf("unpack poolByPair: %w", err)
	}
	if len(results) == 0 {
		return common.Address{}, nil
	}

	addr, ok := results[0].(common.Address)
	if !ok {
		return common.Address{}, fmt.Errorf("poolByPair result is not address")
	}

	return addr, nil
}

// discoverLBPools discovers pools from a TraderJoe LiquidityBook factory.
func (s *PoolSyncer) discoverLBPools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	// Get number of LB pairs
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for %s getNumberOfLBPairs: %w", factory.Name, err)
	}

	lengthData, err := s.lbFactoryABI.Pack("getNumberOfLBPairs")
	if err != nil {
		return nil, fmt.Errorf("pack getNumberOfLBPairs for %s: %w", factory.Name, err)
	}

	factoryAddr := factory.Address
	lengthOut, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: lengthData,
	})
	if err != nil {
		return nil, fmt.Errorf("call getNumberOfLBPairs on %s: %w", factory.Name, err)
	}

	lengthResults, err := s.lbFactoryABI.Methods["getNumberOfLBPairs"].Outputs.Unpack(lengthOut)
	if err != nil {
		return nil, fmt.Errorf("unpack getNumberOfLBPairs for %s: %w", factory.Name, err)
	}
	if len(lengthResults) == 0 {
		return nil, nil
	}

	totalPairsBig, ok := lengthResults[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("getNumberOfLBPairs result is not *big.Int for %s", factory.Name)
	}

	totalPairs := totalPairsBig.Uint64()
	if totalPairs == 0 {
		return nil, nil
	}

	// Cap at 500
	maxPairs := uint64(500)
	if totalPairs > maxPairs {
		logger.Info("LB factory has more pairs than scan limit",
			logger.String("factory", factory.Name),
			logger.Uint64("total", totalPairs),
			logger.Uint64("scanning", maxPairs),
		)
		totalPairs = maxPairs
	}

	logger.Info("Scanning LB factory",
		logger.String("factory", factory.Name),
		logger.Uint64("pairs_to_scan", totalPairs),
	)

	baseTokenSet := makeBaseTokenSet()
	var pools []DiscoveredPool
	errCount := 0
	const maxConsecutiveErrors = 10

	for i := uint64(0); i < totalPairs; i++ {
		if ctx.Err() != nil {
			return pools, ctx.Err()
		}

		pool, tokenX, tokenY, err := s.getLBPairInfo(ctx, factory, i)
		if err != nil {
			errCount++
			if errCount >= maxConsecutiveErrors {
				logger.Warn("Too many consecutive errors scanning LB factory, stopping",
					logger.String("factory", factory.Name),
					logger.Uint64("stopped_at", i),
					logger.Err(err),
				)
				break
			}
			continue
		}
		errCount = 0

		// Filter by base tokens
		if !isBaseToken(tokenX, baseTokenSet) && !isBaseToken(tokenY, baseTokenSet) {
			continue
		}

		if pool == (common.Address{}) {
			continue
		}

		decX, err := s.getTokenDecimals(ctx, tokenX)
		if err != nil {
			decX = 18
		}
		decY, err := s.getTokenDecimals(ctx, tokenY)
		if err != nil {
			decY = 18
		}

		pools = append(pools, DiscoveredPool{
			Pool:      pool,
			PoolType:  factory.PoolType,
			Token0:    tokenX,
			Token1:    tokenY,
			Decimals0: decX,
			Decimals1: decY,
			Fee:       0, // LB: fee depends on bin, set to 0
			Factory:   factory.Name,
		})
	}

	return pools, nil
}

// getLBPairInfo gets the pair address and tokens for an LB factory pair at index.
func (s *PoolSyncer) getLBPairInfo(ctx context.Context, factory DEXFactory, index uint64) (common.Address, common.Address, common.Address, error) {
	pairCtx, pairCancel := context.WithTimeout(ctx, 10*time.Second)
	defer pairCancel()

	if err := s.limiter.Wait(pairCtx); err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("rate limit: %w", err)
	}

	pairData, err := s.lbFactoryABI.Pack("getLBPairAtIndex", new(big.Int).SetUint64(index))
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("pack getLBPairAtIndex: %w", err)
	}

	factoryAddr := factory.Address
	pairOut, err := s.evmClient.CallContract(pairCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: pairData,
	})
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("call getLBPairAtIndex(%d): %w", index, err)
	}

	pairResults, err := s.lbFactoryABI.Methods["getLBPairAtIndex"].Outputs.Unpack(pairOut)
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("unpack getLBPairAtIndex: %w", err)
	}
	if len(pairResults) == 0 {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("getLBPairAtIndex returned empty")
	}

	pairAddr, ok := pairResults[0].(common.Address)
	if !ok {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("getLBPairAtIndex result is not address")
	}

	if pairAddr == (common.Address{}) {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("LB pair at index %d is zero address", index)
	}

	// Get tokenX
	tokenX, err := s.callAddressGetter(ctx, pairAddr, s.lbPairABI, "getTokenX")
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("get tokenX for LB pair %s: %w", pairAddr.Hex(), err)
	}

	// Get tokenY
	tokenY, err := s.callAddressGetter(ctx, pairAddr, s.lbPairABI, "getTokenY")
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("get tokenY for LB pair %s: %w", pairAddr.Hex(), err)
	}

	return pairAddr, tokenX, tokenY, nil
}

// registerPoolsWithFallback registers pools in batches with fallback to individual registration.
// Strategy: try batch of batchSize → if fail → try each pool in that batch individually.
// Returns the total number of successfully registered pools.
func (s *PoolSyncer) registerPoolsWithFallback(ctx context.Context, pools []DiscoveredPool) int {
	if err := txgate.Check(); err != nil {
		logger.Info("Pool registration skipped", logger.Int("pools", len(pools)), logger.Err(err))
		return 0
	}
	if len(pools) == 0 {
		return 0
	}

	// Filter out already registered
	s.registeredMu.RLock()
	var unregistered []DiscoveredPool
	for _, p := range pools {
		if !s.registered[p.Pool] {
			unregistered = append(unregistered, p)
		}
	}
	s.registeredMu.RUnlock()

	if len(unregistered) == 0 {
		logger.Info("All pools already registered")
		return 0
	}

	// Track total gas to avoid draining wallet.
	// On Arbitrum L2: ~150K gas per pool registration, gas price ~0.01 gwei
	// 50M gas budget ≈ 0.0005 ETH ≈ ~$1 at $2000/ETH
	const maxTotalGasBudget = uint64(50_000_000)
	var totalGasUsed uint64
	totalRegistered := 0
	batchSuccess := 0
	batchFail := 0
	singleSuccess := 0
	singleFail := 0

	for batchStart := 0; batchStart < len(unregistered); batchStart += s.batchSize {
		if ctx.Err() != nil {
			break
		}

		// Stop if gas budget exhausted
		if totalGasUsed >= maxTotalGasBudget {
			logger.Warn("Gas budget exhausted for pool registration",
				logger.Uint64("total_gas_used", totalGasUsed),
				logger.Int("registered_so_far", totalRegistered),
				logger.Int("remaining", len(unregistered)-batchStart),
			)
			break
		}

		batchEnd := batchStart + s.batchSize
		if batchEnd > len(unregistered) {
			batchEnd = len(unregistered)
		}
		batch := unregistered[batchStart:batchEnd]

		// Try batch registration first
		gasUsed, err := s.registerBatchSafe(ctx, batch)
		if err == nil {
			// Batch succeeded
			batchSuccess++
			totalGasUsed += gasUsed
			totalRegistered += len(batch)

			s.registeredMu.Lock()
			for _, p := range batch {
				s.registered[p.Pool] = true
			}
			s.registeredMu.Unlock()

			// Progress logging
			if batchSuccess%20 == 0 || batchStart+s.batchSize >= len(unregistered) {
				logger.Info("Pool registration progress",
					logger.Int("registered", totalRegistered),
					logger.Int("remaining", len(unregistered)-batchEnd),
					logger.Int("batch_ok", batchSuccess),
					logger.Int("batch_fail", batchFail),
				)
			}
			continue
		}

		// Batch failed → try each pool individually
		batchFail++
		logger.Info("Batch failed, trying individual registration",
			logger.Int("batch_start", batchStart),
			logger.Int("batch_size", len(batch)),
			logger.Err(err),
		)

		for _, pool := range batch {
			if ctx.Err() != nil {
				break
			}
			if totalGasUsed >= maxTotalGasBudget {
				break
			}

			gasUsed, regErr := s.registerBatchSafe(ctx, []DiscoveredPool{pool})
			if regErr != nil {
				singleFail++
				logger.Debug("Invalid pool skipped",
					logger.String("pool", pool.Pool.Hex()),
					logger.String("factory", pool.Factory),
					logger.Err(regErr),
				)
				continue
			}

			singleSuccess++
			totalGasUsed += gasUsed
			totalRegistered++

			s.registeredMu.Lock()
			s.registered[pool.Pool] = true
			s.registeredMu.Unlock()
		}
	}

	logger.Info("Pool registration finished",
		logger.Int("total_registered", totalRegistered),
		logger.Int("batch_ok", batchSuccess),
		logger.Int("batch_fail", batchFail),
		logger.Int("single_ok", singleSuccess),
		logger.Int("single_fail", singleFail),
		logger.Uint64("total_gas", totalGasUsed),
	)

	return totalRegistered
}

// registerBatchSafe sends a registerPoolBatch (or single registerPool) transaction.
// Returns (gasUsed, error). Uses 2x gas buffer to prevent OutOfGas on Arbitrum L2.
func (s *PoolSyncer) registerBatchSafe(ctx context.Context, batch []DiscoveredPool) (uint64, error) {
	if s.wallet == nil {
		return 0, fmt.Errorf("wallet not configured for pool registration")
	}

	// Build the PoolInfo[] array for the ABI call.
	type ContractPoolInfo struct {
		Pool      common.Address
		PoolType  uint8
		Token0    common.Address
		Token1    common.Address
		Decimals0 uint8
		Decimals1 uint8
		Fee       *big.Int
		Active    bool
	}

	infos := make([]ContractPoolInfo, len(batch))
	for i, p := range batch {
		infos[i] = ContractPoolInfo{
			Pool:      p.Pool,
			PoolType:  p.PoolType,
			Token0:    p.Token0,
			Token1:    p.Token1,
			Decimals0: p.Decimals0,
			Decimals1: p.Decimals1,
			Fee:       big.NewInt(int64(p.Fee)),
			Active:    true,
		}
	}

	// Use registerPoolBatch for batches, registerPool for singles
	var callData []byte
	var packErr error
	if len(batch) == 1 {
		callData, packErr = s.contractABI.Pack("registerPool", infos[0])
	} else {
		callData, packErr = s.contractABI.Pack("registerPoolBatch", infos)
	}
	if packErr != nil {
		return 0, fmt.Errorf("pack register call: %w", packErr)
	}

	// Estimate gas first (FREE simulation via eth_call)
	txCtx, txCancel := context.WithTimeout(ctx, 15*time.Second)
	defer txCancel()

	if err := s.limiter.Wait(txCtx); err != nil {
		return 0, fmt.Errorf("rate limit: %w", err)
	}

	from := s.wallet.Address()
	callMsg := ethereum.CallMsg{
		From: from,
		To:   &s.contractAddr,
		Data: callData,
	}

	gasEstimate, err := s.evmClient.EstimateGas(txCtx, callMsg)
	if err != nil {
		return 0, fmt.Errorf("estimateGas (%d pools): %w", len(batch), err)
	}

	// 2x gas buffer: Arbitrum L2 estimateGas can underestimate due to L1 calldata
	gasLimit := gasEstimate * 2
	// Cap at 30M to prevent excessive spending
	if gasLimit > 30_000_000 {
		gasLimit = 30_000_000
	}

	// Sanity check: if estimated gas per pool > 500K, something is wrong
	gasPerPool := gasEstimate / uint64(len(batch))
	if gasPerPool > 500_000 {
		return 0, fmt.Errorf("gas per pool too high: %d (estimate %d for %d pools)", gasPerPool, gasEstimate, len(batch))
	}

	// Build + sign + send transaction
	tx := &evm.Transaction{
		To:       s.contractAddr,
		Value:    big.NewInt(0),
		Data:     callData,
		GasLimit: gasLimit,
	}

	nonce, err := s.evmClient.GetPendingNonce(txCtx, from)
	if err != nil {
		return 0, fmt.Errorf("get nonce: %w", err)
	}
	tx.Nonce = nonce

	built, err := s.evmClient.BuildTransaction(txCtx, tx)
	if err != nil {
		return 0, fmt.Errorf("build transaction: %w", err)
	}

	signed, err := s.wallet.SignTransaction(built)
	if err != nil {
		return 0, fmt.Errorf("sign transaction: %w", err)
	}

	txHash, err := s.evmClient.SendTransaction(txCtx, signed)
	if err != nil {
		return 0, fmt.Errorf("send tx: %w", err)
	}

	logger.Info("Pool registration tx sent",
		logger.String("tx", txHash.Hex()),
		logger.Int("pools", len(batch)),
		logger.Uint64("gas_limit", gasLimit),
		logger.Uint64("gas_estimate", gasEstimate),
	)

	// Wait for confirmation
	confirmCtx, confirmCancel := context.WithTimeout(ctx, 60*time.Second)
	defer confirmCancel()

	receipt, err := s.evmClient.WaitForReceipt(confirmCtx, txHash, 60*time.Second)
	if err != nil {
		return 0, fmt.Errorf("tx not confirmed: %w", err)
	}

	if receipt.Status == 0 {
		return 0, fmt.Errorf("tx reverted: %s (gas_used=%d, gas_limit=%d)", txHash.Hex(), receipt.GasUsed, gasLimit)
	}

	return receipt.GasUsed, nil
}

// getTokenDecimals queries the ERC20 decimals() function with caching.
func (s *PoolSyncer) getTokenDecimals(ctx context.Context, token common.Address) (uint8, error) {
	// Check cache first
	s.decimalsCacheMu.RLock()
	if dec, ok := s.decimalsCache[token]; ok {
		s.decimalsCacheMu.RUnlock()
		return dec, nil
	}
	s.decimalsCacheMu.RUnlock()

	// Check well-known decimals
	if dec, ok := knownArbitrumDecimals[token]; ok {
		s.decimalsCacheMu.Lock()
		s.decimalsCache[token] = dec
		s.decimalsCacheMu.Unlock()
		return dec, nil
	}

	// Query on-chain
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return 0, fmt.Errorf("rate limit for decimals: %w", err)
	}

	data, err := s.erc20ABI.Pack("decimals")
	if err != nil {
		return 0, fmt.Errorf("pack decimals: %w", err)
	}

	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &token,
		Data: data,
	})
	if err != nil {
		return 0, fmt.Errorf("call decimals on %s: %w", token.Hex(), err)
	}

	results, err := s.erc20ABI.Methods["decimals"].Outputs.Unpack(out)
	if err != nil {
		return 0, fmt.Errorf("unpack decimals for %s: %w", token.Hex(), err)
	}
	if len(results) == 0 {
		return 18, nil // default
	}

	dec, ok := results[0].(uint8)
	if !ok {
		return 18, nil // default
	}

	// Cache it (evict if too many)
	s.decimalsCacheMu.Lock()
	if len(s.decimalsCache) < 10000 {
		s.decimalsCache[token] = dec
	}
	s.decimalsCacheMu.Unlock()

	return dec, nil
}

// callAddressGetter is a helper that calls a no-arg function returning address on a contract.
func (s *PoolSyncer) callAddressGetter(ctx context.Context, target common.Address, parsedABI abi.ABI, methodName string) (common.Address, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return common.Address{}, fmt.Errorf("rate limit for %s: %w", methodName, err)
	}

	data, err := parsedABI.Pack(methodName)
	if err != nil {
		return common.Address{}, fmt.Errorf("pack %s: %w", methodName, err)
	}

	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &target,
		Data: data,
	})
	if err != nil {
		return common.Address{}, fmt.Errorf("call %s on %s: %w", methodName, target.Hex(), err)
	}

	results, err := parsedABI.Methods[methodName].Outputs.Unpack(out)
	if err != nil {
		return common.Address{}, fmt.Errorf("unpack %s: %w", methodName, err)
	}
	if len(results) == 0 {
		return common.Address{}, fmt.Errorf("%s returned empty", methodName)
	}

	addr, ok := results[0].(common.Address)
	if !ok {
		return common.Address{}, fmt.Errorf("%s result is not address", methodName)
	}

	return addr, nil
}

// Helper functions

// makeBaseTokenSet creates a set from arbitrumBaseTokens for O(1) lookup.
func makeBaseTokenSet() map[common.Address]struct{} {
	set := make(map[common.Address]struct{}, len(arbitrumBaseTokens))
	for _, t := range arbitrumBaseTokens {
		set[t] = struct{}{}
	}
	return set
}

// isBaseToken checks if a token is in the base token set.
func isBaseToken(token common.Address, baseSet map[common.Address]struct{}) bool {
	_, ok := baseSet[token]
	return ok
}

// knownArbitrumDecimals maps well-known Arbitrum token addresses to their decimals.
// Avoids unnecessary RPC calls for the most common tokens.
var knownArbitrumDecimals = map[common.Address]uint8{
	common.HexToAddress("0x82aF49447D8a07e3bd95BD0d56f35241523fBab1"): 18, // WETH
	common.HexToAddress("0xaf88d065e77c8cC2239327C5EDb3A432268e5831"): 6,  // USDC
	common.HexToAddress("0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8"): 6,  // USDC.e
	common.HexToAddress("0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9"): 6,  // USDT
	common.HexToAddress("0x2f2a2543B76A4166549F7AaB2e75Bef0aefC5B0f"): 8,  // WBTC
	common.HexToAddress("0x912CE59144191C1204E64559FE8253a0e49E6548"): 18, // ARB
	common.HexToAddress("0xfc5A1A6EB076a2C7aD06eD22C90d7E710E35ad0a"): 18, // GMX
	common.HexToAddress("0xf97f4df75117a78c1A5a0DBb814Af92458539FB4"): 18, // LINK
	common.HexToAddress("0xFa7F8980b0f1E64A2062791cc3b0871572f1F7f0"): 18, // UNI
	common.HexToAddress("0x3d9907F9a368ad0a51Be60f7Da3b97cf940982D8"): 18, // GRAIL
	common.HexToAddress("0x11cDb42B0EB46D95f990BeDD4695A6e3fA034978"): 18, // CRV
	common.HexToAddress("0xDA10009cBd5D07dd0CeCc66161FC93D7c9000da1"): 18, // DAI
}
