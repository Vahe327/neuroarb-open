package executor

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/time/rate"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

//  SONIC POOL SYNCER — Discover on-chain pools and register them in FlashBot
//
//  Same architecture as Avalanche PoolSyncer but for Sonic chain (chain ID 146).
//  Reuses the same ABI JSON constants from arbitrum_pool_sync.go.
//
//  Supported DEXes:
//    V2:     SpookySwap V2, SushiSwap V2
//    V3:     SpookySwap V3
//    Solidly: Shadow AMM, Equalizer
//
//  Flash loan sources (used by SonicOnchainExecutor, not by this file):
//    BEETS Vault (Balancer V2 fork, 0% fee)
//    SpookySwap V3 (0% flash fee)
//    Aave V3 (5 bps backup)

// SonicPoolSyncer handles discovering and registering pools in the FlashBot
// contract on Sonic chain.
type SonicPoolSyncer struct {
	evmClient    *evm.EVMClient
	contractAddr common.Address
	contractABI  abi.ABI

	// Known DEX factories on Sonic
	factories []DEXFactory

	// Discovered pools (not yet registered)
	discovered   map[common.Address]DiscoveredPool
	discoveredMu sync.RWMutex

	// Already registered pools (in contract)
	registered   map[common.Address]bool
	registeredMu sync.RWMutex

	// Rate limiting for RPC calls
	limiter *rate.Limiter

	// Config
	maxPoolsToRegister int
	batchSize          int

	// Wallet for signing txs
	wallet  *evm.Wallet
	chainID *big.Int

	// Decimals cache
	decimalsCache   map[common.Address]uint8
	decimalsCacheMu sync.RWMutex

	// Pool → factory name mapping (ALL pools, including already-registered).
	// Used by GetPoolDEXName() to resolve specific DEX names for cross-DEX pair detection.
	poolToFactory   map[common.Address]string
	poolToFactoryMu sync.RWMutex

	// Honeypot check callback — returns true if token is honeypot (should be skipped).
	honeypotChecker   func(chain, token string) bool
	honeypotCheckerMu sync.RWMutex

	// Last sync duration tracking (atomic for concurrent read/write safety)
	lastSyncDuration atomic.Int64 // stores time.Duration as int64 nanoseconds

	// After initial registration completes, no new pools are written to the contract.
	// This prevents TX nonce conflicts and gas spending that would interfere with trading.
	initialSyncDone atomic.Bool

	// Factory ABI cache (parsed once)
	v2FactoryABI       abi.ABI
	v3FactoryABI       abi.ABI
	solidlyFactoryABI  abi.ABI
	ramsesCLFactoryABI abi.ABI // getPool(address,address,int24) for Ramses/Shadow CL
	algebraFactoryABI  abi.ABI // poolByPair(address,address) for Algebra V4
	v2PairABI          abi.ABI
	erc20ABI           abi.ABI
	getReservesABI     abi.ABI

	// Solidly pool fee() ABI for querying actual fee from pools
	solidlyPoolFeeABI abi.ABI
}

// Sonic base tokens used for pool filtering.
// Only pools containing at least one of these are worth registering.
// These are the tokens we can flash loan and/or use as intermediary hops.
var sonicBaseTokens = []common.Address{
	// Core
	common.HexToAddress("0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38"), // wS (Wrapped Sonic)
	common.HexToAddress("0x29219dd400f2Bf60E5a23d13Be72B486D4038894"), // USDC
	common.HexToAddress("0x50c42dEAcD8Fc9773493ED674b675bE577f2634b"), // WETH
	common.HexToAddress("0xE5DA20F15420aD15DE0fa650600aFc998bbE3955"), // stS (staked Sonic)
	// Stablecoins
	common.HexToAddress("0xd3DCe716f3eF535C5Ff8d041c1A41C3bd89b97aE"), // scUSD (Rings Protocol)
	common.HexToAddress("0x2D0E0814E62D80056181F5cd932274405966e4f0"), // BEETS
	// Bridge assets
	common.HexToAddress("0x2F6F07CDcf3588944Bf4C42aC74ff24bF56e7590"), // STG
	common.HexToAddress("0xd8Abc2B16bCA24A498EF6E3bB54C60a40e0aa1fA"), // axlUSDC
	// Additional high-liquidity tokens
	common.HexToAddress("0x9fDbC3f8Abc05Fa8f3Ad3C17D2F806C1230c4564"), // USDT
	common.HexToAddress("0x0555E30da8f98308EdB960aa94C0Db47230d2B9c"), // WBTC
}

// sonicCommonTokens is the extended token list for V3/CL/Algebra pair enumeration.
// Includes base tokens plus DeFi governance and ecosystem tokens for broader discovery.
var sonicCommonTokens = []common.Address{
	// Core stablecoins & native
	common.HexToAddress("0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38"), // wS (Wrapped Sonic)
	common.HexToAddress("0x29219dd400f2Bf60E5a23d13Be72B486D4038894"), // USDC
	common.HexToAddress("0x50c42dEAcD8Fc9773493ED674b675bE577f2634b"), // WETH
	common.HexToAddress("0xE5DA20F15420aD15DE0fa650600aFc998bbE3955"), // stS (Beets Staked Sonic)
	common.HexToAddress("0xd3DCe716f3eF535C5Ff8d041c1A41C3bd89b97aE"), // scUSD (Rings Protocol)
	common.HexToAddress("0x2D0E0814E62D80056181F5cd932274405966e4f0"), // BEETS
	// Bridge assets
	common.HexToAddress("0x2F6F07CDcf3588944Bf4C42aC74ff24bF56e7590"), // STG
	common.HexToAddress("0xd8Abc2B16bCA24A498EF6E3bB54C60a40e0aa1fA"), // axlUSDC
	// DeFi ecosystem tokens
	common.HexToAddress("0x5cc61a78f164885776AA610fb0FE1257df78E59B"), // BOO (SpookySwap)
	common.HexToAddress("0x3333b97138D4b086720b5aE8A7844b1345a33333"), // SHADOW (Shadow DEX)
	common.HexToAddress("0xddF26B42C1d903De8962d3F79a74a501420d5f19"), // EQUAL (Equalizer)
	common.HexToAddress("0x0555E30da8f98308EdB960aa94C0Db47230d2B9c"), // WBTC
	common.HexToAddress("0xA04BC7140c26fc9Bb1f36b1a604C7a5a88fb0e70"), // SWPx (SwapX)
	common.HexToAddress("0x3bcE5CB273F0F148010BbEa2470e7b5df84C7812"), // scETH (Rings ETH)
	// Additional DeFi tokens for broader V3/CL discovery
	common.HexToAddress("0xb1e25689D55734FD3ffFc939c4C3Eb52DFf8A794"), // OS (Odos)
	common.HexToAddress("0xc3eC80343bFFC57E01BdBe2db926b56982814A29"), // SILO (Silo Finance)
	common.HexToAddress("0x9fDbC3f8Abc05Fa8f3Ad3C17D2F806C1230c4564"), // USDT
	common.HexToAddress("0x12e66C8F215DddC4d64355256E3C7c40e79B1fC3"), // SolvBTC
	common.HexToAddress("0x541FD749B7b4dF6e9B891b1eA9F40C0dB24a5b49"), // LBTC
	common.HexToAddress("0x2bcF0e15B05E220f0C55b4A81D7e3FBD0DB1cc19"), // aSonWETH (Aave Sonic WETH)
	common.HexToAddress("0x7C06d671E5eCBbC1D18E6dfbcce6F23c3Bf01F17"), // aSonUSDC (Aave Sonic USDC)
	common.HexToAddress("0x922E8f14Ee5e36e26d1A2ef12d576e40C7b9A0E8"), // BRUSH (PaintSwap)
	common.HexToAddress("0xfA4100f19c14e3FF54EB3eD95dBaC9Da48a2f8f9"), // GOGLZ
	common.HexToAddress("0x79bbF4508B1391af3A0F4B30bb5FC4aa9ab0E07C"), // FTMx (Stader staked FTM)
	common.HexToAddress("0xAec9e50e3397F9dDC635C6c429C8C7eca418a143"), // FISH (SwapFish)
	common.HexToAddress("0xB1e4a5bE0372B525A7d5e9E5aB3E0A48a1Fe8BfA"), // DAI
	common.HexToAddress("0x4A03ea61E543eC7141a3f90128B0c0c9514F8737"), // MIM
}

// maxSonicTotalRegistered — limit on pools in the contract.
// Sonic is a newer chain with fewer pools (~2-5K expected vs 57K on Avalanche).
const maxSonicTotalRegistered = 100_000

// knownSonicDecimals maps well-known Sonic token addresses to their decimals.
// Avoids on-chain decimals() calls for commonly used tokens.
var knownSonicDecimals = map[common.Address]uint8{
	common.HexToAddress("0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38"): 18, // wS
	common.HexToAddress("0x29219dd400f2Bf60E5a23d13Be72B486D4038894"): 6,  // USDC
	common.HexToAddress("0x50c42dEAcD8Fc9773493ED674b675bE577f2634b"): 18, // WETH
	common.HexToAddress("0xE5DA20F15420aD15DE0fa650600aFc998bbE3955"): 18, // stS
	common.HexToAddress("0xd3DCe716f3eF535C5Ff8d041c1A41C3bd89b97aE"): 18, // scUSD (Rings)
	common.HexToAddress("0x2D0E0814E62D80056181F5cd932274405966e4f0"): 18, // BEETS
	common.HexToAddress("0x2F6F07CDcf3588944Bf4C42aC74ff24bF56e7590"): 18, // STG
	common.HexToAddress("0xd8Abc2B16bCA24A498EF6E3bB54C60a40e0aa1fA"): 6,  // axlUSDC
	common.HexToAddress("0x0555E30da8f98308EdB960aa94C0Db47230d2B9c"): 8,  // WBTC
	common.HexToAddress("0x3333b97138D4b086720b5aE8A7844b1345a33333"): 18, // SHADOW
	common.HexToAddress("0xddF26B42C1d903De8962d3F79a74a501420d5f19"): 18, // EQUAL
	common.HexToAddress("0x3bcE5CB273F0F148010BbEa2470e7b5df84C7812"): 18, // scETH
	common.HexToAddress("0x6047828dc181963ba44974801FF68e538dA5eaF9"): 6,  // USDT
}

// SonicPoolSyncStats holds statistics for pool synchronization.
type SonicPoolSyncStats struct {
	TotalDiscovered int
	TotalRegistered int
	ByFactory       map[string]int
	LastSyncTime    time.Time
	SyncDuration    time.Duration
}

// NewSonicPoolSyncer creates a new SonicPoolSyncer with Sonic DEX factories.
func NewSonicPoolSyncer(
	evmClient *evm.EVMClient,
	contractAddr common.Address,
	wallet *evm.Wallet,
	chainID *big.Int,
) (*SonicPoolSyncer, error) {
	// Parse the FlashBot contract ABI
	contractABI, err := abi.JSON(strings.NewReader(SonicFlashBotABI))
	if err != nil {
		return nil, fmt.Errorf("parse SonicFlashBot contract ABI: %w", err)
	}

	// Parse factory ABIs (reuse JSON constants from arbitrum_pool_sync.go)
	v2Fabi, err := abi.JSON(strings.NewReader(v2FactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V2 factory ABI for Sonic: %w", err)
	}
	v3Fabi, err := abi.JSON(strings.NewReader(v3FactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V3 factory ABI for Sonic: %w", err)
	}
	solidlyFabi, err := abi.JSON(strings.NewReader(solidlyFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse Solidly factory ABI for Sonic: %w", err)
	}
	v2Pabi, err := abi.JSON(strings.NewReader(v2PairABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V2 pair ABI for Sonic: %w", err)
	}
	erc20Abi, err := abi.JSON(strings.NewReader(erc20ABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse ERC20 ABI for Sonic: %w", err)
	}

	// ABI for querying V2/Solidly pair reserves during liquidity-based discovery
	const getReservesABIJSON = `[{"inputs":[],"name":"getReserves","outputs":[{"type":"uint112"},{"type":"uint112"},{"type":"uint32"}],"stateMutability":"view","type":"function"}]`
	reservesAbi, err := abi.JSON(strings.NewReader(getReservesABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse getReserves ABI for Sonic: %w", err)
	}

	// ABI for querying Solidly pool fee
	solidlyPoolFeeAbi, err := abi.JSON(strings.NewReader(aerodromePoolFeeABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse Solidly pool fee ABI for Sonic: %w", err)
	}

	// Ramses CL factory ABI: getPool(address,address,int24) — different from UniV3's uint24 fee
	const ramsesCLFactoryABIJSON = `[{"inputs":[{"name":"tokenA","type":"address"},{"name":"tokenB","type":"address"},{"name":"tickSpacing","type":"int24"}],"name":"getPool","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"}]`
	ramsesCLFabi, err := abi.JSON(strings.NewReader(ramsesCLFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse RamsesCL factory ABI for Sonic: %w", err)
	}

	// Algebra factory ABI: poolByPair(address,address) — no fee parameter (dynamic fee)
	algebraFabi, err := abi.JSON(strings.NewReader(algebraFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse Algebra factory ABI for Sonic: %w", err)
	}

	s := &SonicPoolSyncer{
		evmClient:    evmClient,
		contractAddr: contractAddr,
		contractABI:  contractABI,
		wallet:       wallet,
		chainID:      chainID,

		discovered:    make(map[common.Address]DiscoveredPool),
		registered:    make(map[common.Address]bool),
		poolToFactory: make(map[common.Address]string, 8192),
		decimalsCache: make(map[common.Address]uint8),

		limiter:            rate.NewLimiter(rate.Limit(20), 3), // 20 req/sec, burst 3
		maxPoolsToRegister: maxSonicTotalRegistered,
		batchSize:          50,

		v2FactoryABI:       v2Fabi,
		v3FactoryABI:       v3Fabi,
		solidlyFactoryABI:  solidlyFabi,
		ramsesCLFactoryABI: ramsesCLFabi,
		algebraFactoryABI:  algebraFabi,
		v2PairABI:          v2Pabi,
		erc20ABI:           erc20Abi,
		getReservesABI:     reservesAbi,
		solidlyPoolFeeABI:  solidlyPoolFeeAbi,
	}

	// Sonic DEX factories (verified addresses from on-chain probing)
	s.factories = []DEXFactory{
		// V2-compatible DEXes (PoolType=0)
		{Name: "spookyswap_v2_sonic", Address: common.HexToAddress("0xEE4bC42157cf65291Ba2FE839AE127e3Cc76f741"), PoolType: 0, Fee: 20},
		// NOTE: SushiSwap V2 (0xc35DADB6) has NO code on Sonic — it's only on Fantom Opera (250)

		// V3-compatible DEXes (PoolType=1, IsV3=true)
		{Name: "spookyswap_v3_sonic", Address: common.HexToAddress("0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},
		// Shadow V3 (Ramses CL) — #1 DEX by volume on Sonic.
		// Uses getPool(address,address,int24 tickSpacing) instead of standard UniV3 uint24 fee.
		// Pools themselves use standard V3 interface (slot0/liquidity/swap).
		{Name: "shadow_cl_sonic", Address: common.HexToAddress("0xcD2d0637c94fe77C2896BbCBB174cefFb08DE6d7"), PoolType: 1, IsV3: true, IsRamsesCL: true, TickSpacings: []int32{1, 10, 50, 100, 200}},

		// Algebra V4 DEXes (PoolType=3)
		// SwapX — uses poolByPair(address,address) for discovery, globalState() for reserves.
		// On-chain swap uses algebraSwapCallback (PoolType.Algebra=3 in ArbitrumFlashBot.sol).
		{Name: "swapx_sonic", Address: common.HexToAddress("0x8121a3F8c4176E9765deEa0B95FA2BDfD3016794"), PoolType: 3, IsAlgebra: true},

		// Solidly forks (PoolType=2) — uses allPairsLength/allPairs (NOT allPoolsLength/allPools)
		{Name: "shadow_sonic", Address: common.HexToAddress("0x2dA25E7446A70D7be65fd4c053948BEcAA6374c8"), PoolType: 2, Fee: 20},
		{Name: "equalizer_sonic", Address: common.HexToAddress("0xDDD9845Ba0D8f38d3045f804f67A1a8B9A528FcC"), PoolType: 2, Fee: 20},
	}

	// Seed decimals cache from known values
	for addr, dec := range knownSonicDecimals {
		s.decimalsCache[addr] = dec
	}

	return s, nil
}

// SyncPools is the main synchronization function for Sonic pools.
// It loads existing registrations, discovers new pools, filters, and registers them.
// Factories are discovered in parallel using goroutines; individual discovery methods
// use Multicall3 batching to minimize RPC round-trips.
func (s *SonicPoolSyncer) SyncPools(ctx context.Context) error {
	startTime := time.Now()

	// Upgrade rate limiter for local/IPC nodes (no external rate limit needed).
	if s.evmClient.HasLocalNode() {
		s.limiter = rate.NewLimiter(rate.Inf, 0)
		logger.Info("[Sonic] local node detected, rate limiter disabled")
	}

	logger.Info("[Sonic] pool sync started",
		logger.String("contract", s.contractAddr.Hex()),
		logger.Int("factories", len(s.factories)),
	)

	// Step 1: Load already-registered pools from contract
	existingPools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		logger.Warn("[Sonic] Failed to load registered pools, starting fresh",
			logger.Err(err),
		)
	} else {
		zeroAddr := common.Address{}
		s.registeredMu.Lock()
		for _, p := range existingPools {
			if p.Pool != zeroAddr {
				s.registered[p.Pool] = true
			}
		}
		s.registeredMu.Unlock()

		// Populate poolToFactory for registered pools loaded from contract.
		s.poolToFactoryMu.Lock()
		populatedCount := 0
		for _, p := range existingPools {
			if p.Pool == zeroAddr {
				continue
			}
			if _, exists := s.poolToFactory[p.Pool]; !exists {
				s.poolToFactory[p.Pool] = poolTypeToGenericName(p.PoolType)
				populatedCount++
			}
		}
		s.poolToFactoryMu.Unlock()

		logger.Info("[Sonic] Loaded registered pools from contract",
			logger.Int("count", len(existingPools)),
			logger.Int("factory_mapped", populatedCount),
		)
	}

	s.registeredMu.RLock()
	currentRegistered := len(s.registered)
	s.registeredMu.RUnlock()

	if currentRegistered >= maxSonicTotalRegistered {
		logger.Warn("[Sonic] maximum registered pools reached, skipping discovery",
			logger.Int("registered", currentRegistered),
			logger.Int("max", maxSonicTotalRegistered),
		)
		return nil
	}

	// Step 2: Discover pools from all factories in parallel
	type factoryResult struct {
		pools []DiscoveredPool
		name  string
		err   error
	}

	results := make(chan factoryResult, len(s.factories))
	var wg sync.WaitGroup

	for _, factory := range s.factories {
		wg.Add(1)
		go func(f DEXFactory) {
			defer wg.Done()
			var pools []DiscoveredPool
			var discErr error

			switch {
			case f.IsRamsesCL:
				pools, discErr = s.discoverRamsesCLPools(ctx, f, sonicCommonTokens)
			case f.IsAlgebra:
				pools, discErr = s.discoverAlgebraPools(ctx, f, sonicCommonTokens)
			case f.IsV3:
				pools, discErr = s.discoverV3Pools(ctx, f, sonicCommonTokens)
			case f.PoolType == 0:
				pools, discErr = s.discoverV2Pools(ctx, f)
			case f.PoolType == 2:
				pools, discErr = s.discoverSolidlyPools(ctx, f)
			default:
				logger.Warn("[Sonic] unknown factory type, skipping",
					logger.String("factory", f.Name),
					logger.Int("pool_type", int(f.PoolType)),
				)
				return
			}
			results <- factoryResult{pools: pools, name: f.Name, err: discErr}
		}(factory)
	}

	go func() { wg.Wait(); close(results) }()

	// Collect results from all factories
	totalDiscovered := 0
	for res := range results {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if res.err != nil {
			logger.Warn("[Sonic] factory discovery failed, continuing with others",
				logger.String("factory", res.name),
				logger.Err(res.err),
			)
			continue
		}

		// Record factory name for ALL pools
		s.poolToFactoryMu.Lock()
		for _, p := range res.pools {
			s.poolToFactory[p.Pool] = p.Factory
		}
		s.poolToFactoryMu.Unlock()

		// Add discovered pools to registration queue (deduplicate, skip registered)
		added := 0
		s.discoveredMu.Lock()
		s.registeredMu.RLock()
		for _, p := range res.pools {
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
		logger.Info("[Sonic] discovered pools from factory",
			logger.String("factory", res.name),
			logger.Int("found", len(res.pools)),
			logger.Int("new", added),
		)
	}

	s.poolToFactoryMu.RLock()
	factoryMapped := len(s.poolToFactory)
	s.poolToFactoryMu.RUnlock()

	logger.Info("[Sonic] pool discovery complete",
		logger.Int("total_discovered", totalDiscovered),
		logger.Int("factory_mapped_pools", factoryMapped),
		logger.String("duration", time.Since(startTime).String()),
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
		logger.Info("[Sonic] no new pools to register")
		s.lastSyncDuration.Store(int64(time.Since(startTime)))
		return nil
	}

	// Atomically check capacity under read lock (don't pre-reserve — that
	// would make registerPoolsWithFallback think they're already registered).
	s.registeredMu.RLock()
	freshRegistered := len(s.registered)
	s.registeredMu.RUnlock()

	remaining := maxSonicTotalRegistered - freshRegistered
	if remaining <= 0 {
		logger.Warn("[Sonic] no remaining capacity after re-check",
			logger.Int("registered", freshRegistered),
			logger.Int("max", maxSonicTotalRegistered),
		)
		return nil
	}
	if len(toRegister) > remaining {
		toRegister = toRegister[:remaining]
	}

	logger.Info("[Sonic] registering new pools in contract (background)",
		logger.Int("count", len(toRegister)),
	)

	// Run pool registration in background so Start() is not blocked.
	// The executor can begin scanning with Multicall3 reserves immediately;
	// contract-based scanReserves will cover pools as they get registered.
	go func() {
		registered := s.registerPoolsWithFallback(ctx, toRegister)

		// Verify registration by re-loading pools from the contract
		if registered > 0 {
			verifyCtx, verifyCancel := context.WithTimeout(ctx, 15*time.Second)
			verifiedPools, verifyErr := s.loadRegisteredPools(verifyCtx)
			verifyCancel()
			if verifyErr != nil {
				logger.Warn("[Sonic] failed to verify pool registration",
					logger.Err(verifyErr),
				)
			} else {
				verifiedSet := make(map[common.Address]bool, len(verifiedPools))
				for _, p := range verifiedPools {
					verifiedSet[p.Pool] = true
				}
				// Remove from registered map any pools not confirmed on-chain
				s.registeredMu.Lock()
				removed := 0
				for _, p := range toRegister {
					if !verifiedSet[p.Pool] {
						delete(s.registered, p.Pool)
						removed++
					}
				}
				s.registeredMu.Unlock()
				if removed > 0 {
					logger.Warn("[Sonic] removed unverified pools from registered map",
						logger.Int("removed", removed),
					)
				}
			}
		}

		s.registeredMu.RLock()
		finalRegistered := len(s.registered)
		s.registeredMu.RUnlock()

		logger.Info("[Sonic] pool registration complete (background)",
			logger.Int("total_registered", finalRegistered),
			logger.Int("newly_registered", registered),
		)
	}()

	s.lastSyncDuration.Store(int64(time.Since(startTime)))
	s.initialSyncDone.Store(true)

	logger.Info("[Sonic] pool sync complete (registration in background)",
		logger.Int("pools_queued_for_registration", len(toRegister)),
		logger.String("discovery_duration", time.Since(startTime).String()),
	)

	return nil
}

// GetAllPools returns all registered pools from the Sonic contract.
func (s *SonicPoolSyncer) GetAllPools(ctx context.Context) ([]OnchainPoolInfo, error) {
	return s.loadRegisteredPools(ctx)
}

// GetPoolDEXName returns the DEX factory name for a given pool address.
func (s *SonicPoolSyncer) GetPoolDEXName(poolAddr common.Address) string {
	s.poolToFactoryMu.RLock()
	if name, ok := s.poolToFactory[poolAddr]; ok {
		s.poolToFactoryMu.RUnlock()
		return name
	}
	s.poolToFactoryMu.RUnlock()

	s.discoveredMu.RLock()
	defer s.discoveredMu.RUnlock()
	if dp, ok := s.discovered[poolAddr]; ok {
		return dp.Factory
	}
	return ""
}

// GetStats returns pool sync statistics.
func (s *SonicPoolSyncer) GetStats() SonicPoolSyncStats {
	s.registeredMu.RLock()
	regCount := len(s.registered)
	s.registeredMu.RUnlock()

	s.discoveredMu.RLock()
	discCount := len(s.discovered)

	byFactory := make(map[string]int)
	for _, p := range s.discovered {
		byFactory[p.Factory]++
	}
	s.discoveredMu.RUnlock()

	return SonicPoolSyncStats{
		TotalDiscovered: discCount,
		TotalRegistered: regCount,
		ByFactory:       byFactory,
		LastSyncTime:    time.Now(),
		SyncDuration:    time.Duration(s.lastSyncDuration.Load()),
	}
}

// SetHoneypotChecker sets a callback that returns true if a token is a known honeypot.
func (s *SonicPoolSyncer) SetHoneypotChecker(fn func(chain, token string) bool) {
	s.honeypotCheckerMu.Lock()
	s.honeypotChecker = fn
	s.honeypotCheckerMu.Unlock()
}

// isHoneypotToken checks if a token is a known honeypot using the checker callback.
func (s *SonicPoolSyncer) isHoneypotToken(token common.Address) bool {
	s.honeypotCheckerMu.RLock()
	fn := s.honeypotChecker
	s.honeypotCheckerMu.RUnlock()
	if fn == nil {
		return false
	}
	return fn("sonic", strings.ToLower(token.Hex()))
}

//  POOL LOADING FROM CONTRACT

// loadRegisteredPools queries the Sonic contract for all existing pools.
func (s *SonicPoolSyncer) loadRegisteredPools(ctx context.Context) ([]OnchainPoolInfo, error) {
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

	logger.Info("[Sonic] contract has registered pools",
		logger.Uint64("count", poolCount),
	)

	var allPools []OnchainPoolInfo
	batchSize := uint64(200)
	failedBatches := 0

	for offset := uint64(0); offset < poolCount; offset += batchSize {
		if ctx.Err() != nil {
			break
		}

		end := offset + batchSize
		if end > poolCount {
			end = poolCount
		}

		indices := make([]*big.Int, 0, end-offset)
		for i := offset; i < end; i++ {
			indices = append(indices, new(big.Int).SetUint64(i))
		}

		batchData, err := s.contractABI.Pack("getPoolBatch", indices)
		if err != nil {
			logger.Warn("[Sonic] failed to pack getPoolBatch, skipping batch",
				logger.Uint64("offset", offset),
				logger.Err(err),
			)
			failedBatches++
			continue
		}

		// Retry up to 3 times with exponential backoff
		var batchOut []byte
		var callErr error
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				backoff := time.Duration(attempt*attempt) * 500 * time.Millisecond
				time.Sleep(backoff)
			}

			batchCtx, batchCancel := context.WithTimeout(ctx, 15*time.Second)
			if waitErr := s.limiter.Wait(batchCtx); waitErr != nil {
				batchCancel()
				callErr = waitErr
				continue
			}

			batchOut, callErr = s.evmClient.CallContract(batchCtx, ethereum.CallMsg{
				To:   &s.contractAddr,
				Data: batchData,
			})
			batchCancel()
			if callErr == nil {
				break
			}
		}
		if callErr != nil {
			logger.Warn("[Sonic] getPoolBatch failed after retries, skipping batch",
				logger.Uint64("offset", offset),
				logger.Err(callErr),
			)
			failedBatches++
			continue
		}

		batchResults, err := s.contractABI.Methods["getPoolBatch"].Outputs.Unpack(batchOut)
		if err != nil {
			logger.Warn("[Sonic] failed to unpack getPoolBatch, skipping batch",
				logger.Uint64("offset", offset),
				logger.Err(err),
			)
			failedBatches++
			continue
		}

		if len(batchResults) == 0 {
			continue
		}

		poolInfos, err := s.decodePoolInfoArray(batchResults[0], offset)
		if err != nil {
			logger.Warn("[Sonic] failed to decode pool batch, skipping",
				logger.Uint64("offset", offset),
				logger.Err(err),
			)
			failedBatches++
			continue
		}

		allPools = append(allPools, poolInfos...)

		// Progress logging every 50 batches
		if (offset/batchSize)%50 == 0 && offset > 0 {
			logger.Info("[Sonic] loading registered pools progress",
				logger.Uint64("offset", offset),
				logger.Uint64("total", poolCount),
				logger.Int("loaded", len(allPools)),
				logger.Int("failed_batches", failedBatches),
			)
		}
	}

	if failedBatches > 0 {
		logger.Warn("[Sonic] some batches failed during pool load (partial load)",
			logger.Int("loaded", len(allPools)),
			logger.Uint64("total", poolCount),
			logger.Int("failed_batches", failedBatches),
		)
	}

	// Batch-query stable() for all Solidly pools (type=2)
	// Contract PoolInfo doesn't store Stable flag, so we must query each pool.
	stableSel := common.Hex2Bytes("22be3de1") // stable()
	var solidlyIdxs []int
	var stableCalls []evm.Multicall3Call
	for i, p := range allPools {
		if p.PoolType == 2 {
			solidlyIdxs = append(solidlyIdxs, i)
			stableCalls = append(stableCalls, evm.Multicall3Call{
				Target: p.Pool, AllowFailure: true, CallData: stableSel,
			})
		}
	}
	if len(stableCalls) > 0 {
		stableCtx, stableCancel := context.WithTimeout(ctx, 30*time.Second)
		stableResults, stableErr := evm.Multicall3Aggregate(stableCtx, s.evmClient, stableCalls, 500)
		stableCancel()
		stableSet := 0
		if stableErr == nil {
			for ri, si := range solidlyIdxs {
				if ri < len(stableResults) && stableResults[ri].Success && len(stableResults[ri].ReturnData) >= 32 {
					isStable := new(big.Int).SetBytes(stableResults[ri].ReturnData[:32]).Sign() != 0
					allPools[si].Stable = isStable
					if isStable {
						stableSet++
					}
				}
			}
		} else {
			logger.Warn("[Sonic] batch stable() query failed", logger.Err(stableErr))
		}
		logger.Info("[Sonic] Solidly stable() batch query complete",
			logger.Int("solidly_pools", len(solidlyIdxs)),
			logger.Int("stable_true", stableSet),
		)
	}

	return allPools, nil
}

// decodePoolInfoArray decodes the ABI-returned pool info structs for Sonic.
func (s *SonicPoolSyncer) decodePoolInfoArray(raw interface{}, startIndex uint64) ([]OnchainPoolInfo, error) {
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

	// IMPORTANT: Do NOT skip/filter junk pools — keep them with Active=false.
	// Skipping would shift len(result) < contract pool count, causing index
	// collisions in FastTrackNewPool and poolsMap overwrites.
	result := make([]OnchainPoolInfo, 0, len(infos))
	junkCount := 0
	for i, info := range infos {
		zeroAddr := common.Address{}
		isJunk := info.Pool == zeroAddr ||
			info.Token0 == zeroAddr || info.Token1 == zeroAddr ||
			info.Token0 == info.Pool || info.Token1 == info.Pool ||
			info.Token0 == info.Token1

		if isJunk {
			junkCount++
			// Preserve the slot with Active=false so indices stay aligned with contract
			result = append(result, OnchainPoolInfo{
				Index:  startIndex + uint64(i),
				Pool:   info.Pool,
				Active: false,
			})
			continue
		}

		fee := uint32(0)
		if info.Fee != nil {
			fee = uint32(info.Fee.Uint64())
		}

		// Undo double conversion of V3/Algebra pool fees stored in the contract.
		if (info.PoolType == 1 || info.PoolType == 3) && fee > 10000 {
			fee = fee / 100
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

	if junkCount > 0 {
		logger.Debug("[Sonic] junk pools kept as inactive (index-preserving)",
			logger.Int("junk", junkCount),
			logger.Uint64("batch_start", startIndex),
		)
	}

	return result, nil
}

//  V2 POOL DISCOVERY (Multicall3 batched)

// discoverV2Pools discovers pools from a V2 factory on Sonic using Multicall3 batching.
// Phase 1: batch allPairs(i) to get pair addresses.
// Phase 2: batch token0() + token1() for all pair addresses.
// Phase 3: batch getReserves() for liquidity check on non-base-token pools.
// Phase 4: getTokenDecimals with cache.
func (s *SonicPoolSyncer) discoverV2Pools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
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

	// Cap to reasonable limit
	maxPairs := uint64(50_000)
	if totalPairs > maxPairs {
		logger.Info("[Sonic] factory has more pairs than scan limit",
			logger.String("factory", factory.Name),
			logger.Uint64("total", totalPairs),
			logger.Uint64("scanning", maxPairs),
		)
		totalPairs = maxPairs
	}

	logger.Info("[Sonic] scanning V2 factory (multicall)",
		logger.String("factory", factory.Name),
		logger.Uint64("pairs_to_scan", totalPairs),
	)

	const mcBatchSize = 80

	// Phase 1: Batch allPairs(i) to get pair addresses
	allPairsCalls := make([]evm.Multicall3Call, 0, totalPairs)
	for i := uint64(0); i < totalPairs; i++ {
		data, packErr := s.v2FactoryABI.Pack("allPairs", new(big.Int).SetUint64(i))
		if packErr != nil {
			continue
		}
		allPairsCalls = append(allPairsCalls, evm.Multicall3Call{
			Target:       factory.Address,
			AllowFailure: true,
			CallData:     data,
		})
	}

	allPairsResults, err := evm.Multicall3Aggregate(ctx, s.evmClient, allPairsCalls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall allPairs for %s: %w", factory.Name, err)
	}

	// Parse pair addresses from results
	var pairAddrs []common.Address
	for _, r := range allPairsResults {
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}
		results, unpackErr := s.v2FactoryABI.Methods["allPairs"].Outputs.Unpack(r.ReturnData)
		if unpackErr != nil || len(results) == 0 {
			continue
		}
		addr, addrOk := results[0].(common.Address)
		if !addrOk || addr == (common.Address{}) {
			continue
		}
		// Skip already registered pools early
		s.registeredMu.RLock()
		alreadyRegistered := s.registered[addr]
		s.registeredMu.RUnlock()
		if alreadyRegistered {
			continue
		}
		pairAddrs = append(pairAddrs, addr)
	}

	if len(pairAddrs) == 0 {
		return nil, nil
	}

	logger.Debug("[Sonic] V2: fetched pair addresses",
		logger.String("factory", factory.Name),
		logger.Int("pairs", len(pairAddrs)),
	)

	// Phase 2: Batch token0() + token1() for all pair addresses
	tokenCalls := make([]evm.Multicall3Call, 0, len(pairAddrs)*2)
	token0Data, err := s.v2PairABI.Pack("token0")
	if err != nil {
		return nil, fmt.Errorf("pack token0: %w", err)
	}
	token1Data, err := s.v2PairABI.Pack("token1")
	if err != nil {
		return nil, fmt.Errorf("pack token1: %w", err)
	}

	for _, pairAddr := range pairAddrs {
		tokenCalls = append(tokenCalls,
			evm.Multicall3Call{Target: pairAddr, AllowFailure: true, CallData: token0Data},
			evm.Multicall3Call{Target: pairAddr, AllowFailure: true, CallData: token1Data},
		)
	}

	tokenResults, err := evm.Multicall3Aggregate(ctx, s.evmClient, tokenCalls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall token0/token1 for %s: %w", factory.Name, err)
	}

	// Parse token pairs
	type v2PairData struct {
		pool   common.Address
		token0 common.Address
		token1 common.Address
	}
	var validPairs []v2PairData

	for idx, pairAddr := range pairAddrs {
		if idx*2+1 >= len(tokenResults) {
			break
		}
		r0 := tokenResults[idx*2]
		r1 := tokenResults[idx*2+1]
		if !r0.Success || !r1.Success || len(r0.ReturnData) < 32 || len(r1.ReturnData) < 32 {
			continue
		}
		t0Results, t0Err := s.v2PairABI.Methods["token0"].Outputs.Unpack(r0.ReturnData)
		t1Results, t1Err := s.v2PairABI.Methods["token1"].Outputs.Unpack(r1.ReturnData)
		if t0Err != nil || t1Err != nil || len(t0Results) == 0 || len(t1Results) == 0 {
			continue
		}
		t0, t0ok := t0Results[0].(common.Address)
		t1, t1ok := t1Results[0].(common.Address)
		if !t0ok || !t1ok || t0 == (common.Address{}) || t1 == (common.Address{}) {
			continue
		}
		validPairs = append(validPairs, v2PairData{pool: pairAddr, token0: t0, token1: t1})
	}

	if len(validPairs) == 0 {
		return nil, nil
	}

	// Phase 3: Batch getReserves() for non-base-token pools
	baseTokenSet := makeSonicBaseTokenSet()
	reservesData, err := s.getReservesABI.Pack("getReserves")
	if err != nil {
		return nil, fmt.Errorf("pack getReserves: %w", err)
	}

	type reserveCheck struct {
		pairIdx int
		callIdx int
	}
	var reserveCalls []evm.Multicall3Call
	var reserveChecks []reserveCheck

	for idx, pd := range validPairs {
		hasBase := isSonicBaseToken(pd.token0, baseTokenSet) || isSonicBaseToken(pd.token1, baseTokenSet)
		if !hasBase {
			reserveChecks = append(reserveChecks, reserveCheck{pairIdx: idx, callIdx: len(reserveCalls)})
			reserveCalls = append(reserveCalls, evm.Multicall3Call{
				Target:       pd.pool,
				AllowFailure: true,
				CallData:     reservesData,
			})
		}
	}

	// Execute reserves multicall if needed
	skipPool := make(map[int]bool)
	if len(reserveCalls) > 0 {
		reserveResults, reserveErr := evm.Multicall3Aggregate(ctx, s.evmClient, reserveCalls, mcBatchSize)
		if reserveErr != nil {
			logger.Warn("[Sonic] V2: reserves multicall failed, skipping non-base pools",
				logger.String("factory", factory.Name),
				logger.Err(reserveErr),
			)
			for _, rc := range reserveChecks {
				skipPool[rc.pairIdx] = true
			}
		} else {
			for _, rc := range reserveChecks {
				r := reserveResults[rc.callIdx]
				if !r.Success || len(r.ReturnData) < 64 {
					skipPool[rc.pairIdx] = true
					continue
				}
				outputs, unpackErr := s.getReservesABI.Methods["getReserves"].Outputs.Unpack(r.ReturnData)
				if unpackErr != nil || len(outputs) < 2 {
					skipPool[rc.pairIdx] = true
					continue
				}
				r0, ok0 := outputs[0].(*big.Int)
				r1, ok1 := outputs[1].(*big.Int)
				if !ok0 || !ok1 {
					skipPool[rc.pairIdx] = true
					continue
				}
				pd := validPairs[rc.pairIdx]
				dec0, _ := s.getTokenDecimals(ctx, pd.token0)
				if dec0 == 0 {
					dec0 = 18
				}
				dec1, _ := s.getTokenDecimals(ctx, pd.token1)
				if dec1 == 0 {
					dec1 = 18
				}
				reserves := &PoolReserves{Reserve0: r0, Reserve1: r1}
				if !hasMinimumLiquidity(reserves, dec0, dec1) {
					skipPool[rc.pairIdx] = true
				}
			}
		}
	}

	// Phase 4: Build final pool list with decimals
	var pools []DiscoveredPool
	for idx, pd := range validPairs {
		if skipPool[idx] {
			continue
		}

		dec0, err := s.getTokenDecimals(ctx, pd.token0)
		if err != nil {
			dec0 = 18
		}
		dec1, err := s.getTokenDecimals(ctx, pd.token1)
		if err != nil {
			dec1 = 18
		}

		pools = append(pools, DiscoveredPool{
			Pool:      pd.pool,
			PoolType:  factory.PoolType,
			Token0:    pd.token0,
			Token1:    pd.token1,
			Decimals0: dec0,
			Decimals1: dec1,
			Fee:       factory.Fee,
			Factory:   factory.Name,
		})
	}

	logger.Info("[Sonic] V2: multicall discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("valid_pairs", len(validPairs)),
		logger.Int("pools_accepted", len(pools)),
	)

	return pools, nil
}

//  SOLIDLY POOL DISCOVERY (Multicall3 batched)

// discoverSolidlyPools discovers pools from a Solidly factory (Shadow, Equalizer) on Sonic.
// Uses Multicall3 batching for efficiency.
// Phase 1: batch allPools(i) to get pool addresses.
// Phase 2: batch token0() + token1() for all pool addresses.
// Phase 3: filter by base tokens and resolve decimals.
func (s *SonicPoolSyncer) discoverSolidlyPools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for %s allPairsLength: %w", factory.Name, err)
	}

	// Shadow and Equalizer on Sonic use UniV2-style allPairsLength/allPairs
	// (NOT allPoolsLength/allPools like Aerodrome on Base).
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

	totalPoolsBig, ok := lengthResults[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("allPairsLength result is not *big.Int for %s", factory.Name)
	}

	totalPools := totalPoolsBig.Uint64()
	if totalPools == 0 {
		return nil, nil
	}

	maxPools := uint64(30_000)
	if totalPools > maxPools {
		logger.Info("[Sonic] Solidly factory has more pools than scan limit",
			logger.String("factory", factory.Name),
			logger.Uint64("total", totalPools),
			logger.Uint64("scanning", maxPools),
		)
		totalPools = maxPools
	}

	logger.Info("[Sonic] scanning Solidly factory (multicall)",
		logger.String("factory", factory.Name),
		logger.Uint64("pools_to_scan", totalPools),
	)

	const mcBatchSize = 80

	// Phase 1: Batch allPairs(i) to get pool addresses
	allPoolsCalls := make([]evm.Multicall3Call, 0, totalPools)
	for i := uint64(0); i < totalPools; i++ {
		data, packErr := s.v2FactoryABI.Pack("allPairs", new(big.Int).SetUint64(i))
		if packErr != nil {
			continue
		}
		allPoolsCalls = append(allPoolsCalls, evm.Multicall3Call{
			Target:       factory.Address,
			AllowFailure: true,
			CallData:     data,
		})
	}

	allPoolsResults, err := evm.Multicall3Aggregate(ctx, s.evmClient, allPoolsCalls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall allPairs for %s: %w", factory.Name, err)
	}

	// Parse pool addresses
	var poolAddrs []common.Address
	for _, r := range allPoolsResults {
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}
		results, unpackErr := s.v2FactoryABI.Methods["allPairs"].Outputs.Unpack(r.ReturnData)
		if unpackErr != nil || len(results) == 0 {
			continue
		}
		addr, addrOk := results[0].(common.Address)
		if !addrOk || addr == (common.Address{}) {
			continue
		}
		// Skip already registered
		s.registeredMu.RLock()
		alreadyRegistered := s.registered[addr]
		s.registeredMu.RUnlock()
		if alreadyRegistered {
			continue
		}
		poolAddrs = append(poolAddrs, addr)
	}

	if len(poolAddrs) == 0 {
		return nil, nil
	}

	logger.Debug("[Sonic] Solidly: fetched pool addresses",
		logger.String("factory", factory.Name),
		logger.Int("pools", len(poolAddrs)),
	)

	// Phase 2: Batch token0() + token1() + stable() for all pool addresses
	// 2 calls per pool: token0() and token1()
	// (stable() is queried separately below for those that pass base token filter)
	tokenCalls := make([]evm.Multicall3Call, 0, len(poolAddrs)*2)
	token0Data, err := s.v2PairABI.Pack("token0")
	if err != nil {
		return nil, fmt.Errorf("pack token0: %w", err)
	}
	token1Data, err := s.v2PairABI.Pack("token1")
	if err != nil {
		return nil, fmt.Errorf("pack token1: %w", err)
	}

	for _, poolAddr := range poolAddrs {
		tokenCalls = append(tokenCalls,
			evm.Multicall3Call{Target: poolAddr, AllowFailure: true, CallData: token0Data},
			evm.Multicall3Call{Target: poolAddr, AllowFailure: true, CallData: token1Data},
		)
	}

	tokenResults, err := evm.Multicall3Aggregate(ctx, s.evmClient, tokenCalls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall token0/token1 for %s: %w", factory.Name, err)
	}

	// Parse token pairs and filter by base tokens
	baseTokenSet := makeSonicBaseTokenSet()
	type solidlyPairData struct {
		pool   common.Address
		token0 common.Address
		token1 common.Address
	}
	var validPairs []solidlyPairData

	for idx, poolAddr := range poolAddrs {
		if idx*2+1 >= len(tokenResults) {
			break
		}
		r0 := tokenResults[idx*2]
		r1 := tokenResults[idx*2+1]
		if !r0.Success || !r1.Success || len(r0.ReturnData) < 32 || len(r1.ReturnData) < 32 {
			continue
		}
		t0Results, t0Err := s.v2PairABI.Methods["token0"].Outputs.Unpack(r0.ReturnData)
		t1Results, t1Err := s.v2PairABI.Methods["token1"].Outputs.Unpack(r1.ReturnData)
		if t0Err != nil || t1Err != nil || len(t0Results) == 0 || len(t1Results) == 0 {
			continue
		}
		t0, t0ok := t0Results[0].(common.Address)
		t1, t1ok := t1Results[0].(common.Address)
		if !t0ok || !t1ok || t0 == (common.Address{}) || t1 == (common.Address{}) {
			continue
		}

		// Filter: require at least one base token
		if !isSonicBaseToken(t0, baseTokenSet) && !isSonicBaseToken(t1, baseTokenSet) {
			continue
		}

		validPairs = append(validPairs, solidlyPairData{pool: poolAddr, token0: t0, token1: t1})
	}

	if len(validPairs) == 0 {
		return nil, nil
	}

	// Phase 3: Batch stable() query for all valid pairs
	// stable() returns bool — true for stable (x^3*y+y^3*x=k), false for volatile (xy=k)
	const stableABIJSON = `[{"inputs":[],"name":"stable","outputs":[{"type":"bool"}],"stateMutability":"view","type":"function"}]`
	stableABI, err := abi.JSON(strings.NewReader(stableABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse stable ABI: %w", err)
	}
	stableData, err := stableABI.Pack("stable")
	if err != nil {
		return nil, fmt.Errorf("pack stable: %w", err)
	}

	stableCalls := make([]evm.Multicall3Call, 0, len(validPairs))
	for _, pd := range validPairs {
		stableCalls = append(stableCalls, evm.Multicall3Call{
			Target:       pd.pool,
			AllowFailure: true,
			CallData:     stableData,
		})
	}

	stableResults, err := evm.Multicall3Aggregate(ctx, s.evmClient, stableCalls, mcBatchSize)
	if err != nil {
		logger.Warn("[Sonic] Solidly: stable() multicall failed, defaulting to volatile",
			logger.String("factory", factory.Name),
			logger.Err(err),
		)
		stableResults = nil
	}

	// Phase 4: Batch fee() queries via multicall
	feeData, feePackErr := s.solidlyPoolFeeABI.Pack("fee")
	var feeResults []evm.Multicall3Result
	if feePackErr == nil {
		feeCalls := make([]evm.Multicall3Call, 0, len(validPairs))
		for _, pd := range validPairs {
			feeCalls = append(feeCalls, evm.Multicall3Call{
				Target:       pd.pool,
				AllowFailure: true,
				CallData:     feeData,
			})
		}
		feeResults, _ = evm.Multicall3Aggregate(ctx, s.evmClient, feeCalls, mcBatchSize)
	}

	// Phase 5: Build final pool list with decimals
	var pools []DiscoveredPool
	for idx, pd := range validPairs {
		dec0, err := s.getTokenDecimals(ctx, pd.token0)
		if err != nil {
			dec0 = 18
		}
		dec1, err := s.getTokenDecimals(ctx, pd.token1)
		if err != nil {
			dec1 = 18
		}

		// Determine stable flag
		isStable := false
		if stableResults != nil && idx < len(stableResults) {
			r := stableResults[idx]
			if r.Success && len(r.ReturnData) >= 32 {
				unpacked, unpackErr := stableABI.Methods["stable"].Outputs.Unpack(r.ReturnData)
				if unpackErr == nil && len(unpacked) > 0 {
					if stableVal, valOk := unpacked[0].(bool); valOk {
						isStable = stableVal
					}
				}
			}
		}

		// Get fee from batched multicall results, convert to BPS
		poolFee := factory.Fee
		if feeResults != nil && idx < len(feeResults) {
			fr := feeResults[idx]
			if fr.Success && len(fr.ReturnData) >= 32 {
				feeUnpacked, feeUnpackErr := s.solidlyPoolFeeABI.Methods["fee"].Outputs.Unpack(fr.ReturnData)
				if feeUnpackErr == nil && len(feeUnpacked) > 0 {
					if feeBig, feeBigOk := feeUnpacked[0].(*big.Int); feeBigOk && feeBig.Sign() > 0 {
						rawFee := feeBig.Uint64()
						logger.Debug("[SONIC] pool fee raw",
							logger.String("factory", factory.Name),
							logger.String("pool", pd.pool.Hex()),
							logger.Uint64("raw_fee", rawFee),
							logger.Uint64("converted_bps", rawFee/100),
						)
						// Shadow/Equalizer Solidly: fee() may return raw bps (e.g., 20 for 0.20%)
						// or scaled (e.g., 2000 for 0.20% in 1e6 scale).
						// If rawFee <= 500 -> raw bps, use directly.
						// If rawFee > 500 && rawFee <= 500000 -> scaled, divide by 100.
						if rawFee > 0 && rawFee <= 500 {
							poolFee = uint32(rawFee) // already in bps
						} else if rawFee > 500 && rawFee <= 500000 {
							poolFee = uint32(rawFee / 100) // convert from 1e4/1e6 to bps
						}
						if poolFee == 0 {
							poolFee = factory.Fee // use factory default, not 0 bps
						}
						if poolFee > 1000 { // sanity: >10% impossible
							poolFee = factory.Fee
						}
						// Shadow Solidly: volatile default = 100 bps (1%), stable default = 5 bps
						if factory.Name == "shadow_sonic" && poolFee == 0 {
							if isStable {
								poolFee = 5
							} else {
								poolFee = 100
							}
						}
					}
				}
			}
		}

		// Equalizer pools: fee() reverts, use factory defaults based on stable flag
		// Equalizer: stable=2 bps (0.02%), volatile=100 bps (1.00%)
		if factory.Name == "equalizer_sonic" && poolFee == factory.Fee {
			if isStable {
				poolFee = 2 // 0.02%
			} else {
				poolFee = 100 // 1.00% — real Equalizer volatile fee
			}
		}

		pools = append(pools, DiscoveredPool{
			Pool:      pd.pool,
			PoolType:  factory.PoolType,
			Token0:    pd.token0,
			Token1:    pd.token1,
			Decimals0: dec0,
			Decimals1: dec1,
			Fee:       poolFee,
			Factory:   factory.Name,
			Stable:    isStable,
		})
	}

	logger.Info("[Sonic] Solidly: multicall discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("valid_pairs", len(validPairs)),
		logger.Int("pools_accepted", len(pools)),
	)

	return pools, nil
}

//  V3 POOL DISCOVERY (Multicall3 batched)

// discoverV3Pools discovers pools from a V3 factory on Sonic using Multicall3 batching.
// All (tokenA, tokenB, fee) combinations are collected into a single multicall batch.
func (s *SonicPoolSyncer) discoverV3Pools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	if len(factory.FeeTiers) == 0 {
		return nil, nil
	}

	logger.Info("[Sonic] scanning V3 factory (multicall)",
		logger.String("factory", factory.Name),
		logger.Int("token_count", len(tokens)),
		logger.Int("fee_tiers", len(factory.FeeTiers)),
	)

	const mcBatchSize = 80

	// Build all getPool queries upfront
	type v3Query struct {
		tokenA, tokenB common.Address
		fee            uint32
	}

	var queries []v3Query
	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			for _, fee := range factory.FeeTiers {
				queries = append(queries, v3Query{tokenA: tokens[i], tokenB: tokens[j], fee: fee})
			}
		}
	}

	if len(queries) == 0 {
		return nil, nil
	}

	logger.Debug("[Sonic] V3: querying pool combinations",
		logger.String("factory", factory.Name),
		logger.Int("queries", len(queries)),
	)

	// Batch all getPool calls through multicall
	calls := make([]evm.Multicall3Call, 0, len(queries))
	packedQueries := make([]v3Query, 0, len(queries))
	for _, q := range queries {
		data, packErr := s.v3FactoryABI.Pack("getPool", q.tokenA, q.tokenB, big.NewInt(int64(q.fee)))
		if packErr != nil {
			continue
		}
		packedQueries = append(packedQueries, q)
		calls = append(calls, evm.Multicall3Call{
			Target:       factory.Address,
			AllowFailure: true,
			CallData:     data,
		})
	}

	results, err := evm.Multicall3Aggregate(ctx, s.evmClient, calls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall getPool for %s: %w", factory.Name, err)
	}

	// Parse results and build pools
	var pools []DiscoveredPool
	seen := make(map[common.Address]bool)

	for idx, r := range results {
		if idx >= len(packedQueries) {
			break
		}
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}

		unpacked, unpackErr := s.v3FactoryABI.Methods["getPool"].Outputs.Unpack(r.ReturnData)
		if unpackErr != nil || len(unpacked) == 0 {
			continue
		}

		poolAddr, addrOk := unpacked[0].(common.Address)
		if !addrOk || poolAddr == (common.Address{}) {
			continue
		}

		// Deduplicate
		if seen[poolAddr] {
			continue
		}
		seen[poolAddr] = true

		q := packedQueries[idx]

		dec0, decErr := s.getTokenDecimals(ctx, q.tokenA)
		if decErr != nil {
			dec0 = 18
		}
		dec1, decErr := s.getTokenDecimals(ctx, q.tokenB)
		if decErr != nil {
			dec1 = 18
		}

		// Canonical token ordering
		t0, t1, d0, d1 := q.tokenA, q.tokenB, dec0, dec1
		if bytes.Compare(q.tokenA.Bytes(), q.tokenB.Bytes()) > 0 {
			t0, t1, d0, d1 = q.tokenB, q.tokenA, dec1, dec0
		}

		pools = append(pools, DiscoveredPool{
			Pool:      poolAddr,
			PoolType:  factory.PoolType,
			Token0:    t0,
			Token1:    t1,
			Decimals0: d0,
			Decimals1: d1,
			Fee:       q.fee,
			Factory:   factory.Name,
		})
	}

	logger.Info("[Sonic] V3: multicall discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("queries", len(queries)),
		logger.Int("pools_found", len(pools)),
	)

	return pools, nil
}

//  RAMSES CL (Shadow V3) POOL DISCOVERY — Multicall3 batched

// discoverRamsesCLPools discovers concentrated-liquidity pools from a Ramses/Shadow CL factory.
// Ramses CL uses getPool(address,address,int24 tickSpacing) instead of UniV3's uint24 fee.
// Pools themselves expose standard V3 interface (slot0/liquidity/swap).
func (s *SonicPoolSyncer) discoverRamsesCLPools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	if len(factory.TickSpacings) == 0 {
		return nil, nil
	}

	logger.Info("[Sonic] scanning Ramses CL factory (multicall)",
		logger.String("factory", factory.Name),
		logger.Int("token_count", len(tokens)),
		logger.Int("tick_spacings", len(factory.TickSpacings)),
	)

	const mcBatchSize = 80

	type clQuery struct {
		tokenA, tokenB common.Address
		tickSpacing    int32
	}

	var queries []clQuery
	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			for _, ts := range factory.TickSpacings {
				queries = append(queries, clQuery{tokenA: tokens[i], tokenB: tokens[j], tickSpacing: ts})
			}
		}
	}

	if len(queries) == 0 {
		return nil, nil
	}

	logger.Debug("[Sonic] Ramses CL: querying pool combinations",
		logger.String("factory", factory.Name),
		logger.Int("queries", len(queries)),
	)

	// Build multicall: getPool(address,address,int24)
	calls := make([]evm.Multicall3Call, 0, len(queries))
	packedQueries := make([]clQuery, 0, len(queries))
	for _, q := range queries {
		data, packErr := s.ramsesCLFactoryABI.Pack("getPool", q.tokenA, q.tokenB, big.NewInt(int64(q.tickSpacing)))
		if packErr != nil {
			continue
		}
		packedQueries = append(packedQueries, q)
		calls = append(calls, evm.Multicall3Call{
			Target:       factory.Address,
			AllowFailure: true,
			CallData:     data,
		})
	}

	results, err := evm.Multicall3Aggregate(ctx, s.evmClient, calls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall getPool for %s: %w", factory.Name, err)
	}

	// Parse results — collect pool addresses
	type poolInfo struct {
		addr   common.Address
		tokenA common.Address
		tokenB common.Address
	}

	var foundPools []poolInfo
	seen := make(map[common.Address]bool)

	for idx, r := range results {
		if idx >= len(packedQueries) {
			break
		}
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}

		unpacked, unpackErr := s.ramsesCLFactoryABI.Methods["getPool"].Outputs.Unpack(r.ReturnData)
		if unpackErr != nil || len(unpacked) == 0 {
			continue
		}

		poolAddr, addrOk := unpacked[0].(common.Address)
		if !addrOk || poolAddr == (common.Address{}) {
			continue
		}

		if seen[poolAddr] {
			continue
		}
		seen[poolAddr] = true

		q := packedQueries[idx]
		foundPools = append(foundPools, poolInfo{addr: poolAddr, tokenA: q.tokenA, tokenB: q.tokenB})
	}

	if len(foundPools) == 0 {
		logger.Info("[Sonic] Ramses CL: no pools found", logger.String("factory", factory.Name))
		return nil, nil
	}

	// Batch-read fee() from each pool to get actual swap fee
	// fee() selector: 0xddca3f43 → returns uint24
	feeSel := []byte{0xdd, 0xca, 0x3f, 0x43}
	feeCalls := make([]evm.Multicall3Call, len(foundPools))
	for i, p := range foundPools {
		feeCalls[i] = evm.Multicall3Call{
			Target:       p.addr,
			AllowFailure: true,
			CallData:     feeSel,
		}
	}

	feeResults, feeErr := evm.Multicall3Aggregate(ctx, s.evmClient, feeCalls, mcBatchSize)
	if feeErr != nil {
		logger.Warn("[Sonic] Ramses CL: fee batch read failed, using default 3000",
			logger.String("factory", factory.Name),
			logger.Err(feeErr),
		)
	}

	// Build DiscoveredPool entries
	var pools []DiscoveredPool
	for i, p := range foundPools {
		var poolFee uint32 = 3000 // default if fee read fails
		if feeErr == nil && i < len(feeResults) && feeResults[i].Success && len(feeResults[i].ReturnData) >= 32 {
			feeVal := new(big.Int).SetBytes(feeResults[i].ReturnData[:32])
			if feeVal.IsUint64() && feeVal.Uint64() > 0 && feeVal.Uint64() <= 1_000_000 {
				poolFee = uint32(feeVal.Uint64())
			}
		}

		dec0, decErr := s.getTokenDecimals(ctx, p.tokenA)
		if decErr != nil {
			dec0 = 18
		}
		dec1, decErr := s.getTokenDecimals(ctx, p.tokenB)
		if decErr != nil {
			dec1 = 18
		}

		// Canonical token ordering
		t0, t1, d0, d1 := p.tokenA, p.tokenB, dec0, dec1
		if bytes.Compare(p.tokenA.Bytes(), p.tokenB.Bytes()) > 0 {
			t0, t1, d0, d1 = p.tokenB, p.tokenA, dec1, dec0
		}

		pools = append(pools, DiscoveredPool{
			Pool:      p.addr,
			PoolType:  factory.PoolType, // 1 = V3-compatible
			Token0:    t0,
			Token1:    t1,
			Decimals0: d0,
			Decimals1: d1,
			Fee:       poolFee,
			Factory:   factory.Name,
		})
	}

	logger.Info("[Sonic] Ramses CL: multicall discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("queries", len(queries)),
		logger.Int("pools_found", len(pools)),
	)

	return pools, nil
}

//  ALGEBRA V4 (SwapX) POOL DISCOVERY — Multicall3 batched

// discoverAlgebraPools discovers pools from an Algebra V4 factory (e.g. SwapX on Sonic).
// Algebra uses poolByPair(address,address) — no fee parameter since fees are dynamic.
// On-chain reserves read via globalState() (returns sqrtPriceX96, tick, fee, ...).
// Contract execution uses algebraSwapCallback (PoolType=3 in ArbitrumFlashBot.sol).
func (s *SonicPoolSyncer) discoverAlgebraPools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	logger.Info("[Sonic] scanning Algebra factory (multicall)",
		logger.String("factory", factory.Name),
		logger.Int("token_count", len(tokens)),
	)

	const mcBatchSize = 80

	type algebraQuery struct {
		tokenA, tokenB common.Address
	}

	var queries []algebraQuery
	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			queries = append(queries, algebraQuery{tokenA: tokens[i], tokenB: tokens[j]})
		}
	}

	if len(queries) == 0 {
		return nil, nil
	}

	logger.Debug("[Sonic] Algebra: querying pool pairs",
		logger.String("factory", factory.Name),
		logger.Int("queries", len(queries)),
	)

	// Build multicall: poolByPair(address,address)
	calls := make([]evm.Multicall3Call, 0, len(queries))
	packedQueries := make([]algebraQuery, 0, len(queries))
	for _, q := range queries {
		data, packErr := s.algebraFactoryABI.Pack("poolByPair", q.tokenA, q.tokenB)
		if packErr != nil {
			continue
		}
		packedQueries = append(packedQueries, q)
		calls = append(calls, evm.Multicall3Call{
			Target:       factory.Address,
			AllowFailure: true,
			CallData:     data,
		})
	}

	results, err := evm.Multicall3Aggregate(ctx, s.evmClient, calls, mcBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall poolByPair for %s: %w", factory.Name, err)
	}

	// Parse results — collect pool addresses
	type poolInfo struct {
		addr   common.Address
		tokenA common.Address
		tokenB common.Address
	}

	var foundPools []poolInfo
	seen := make(map[common.Address]bool)

	for idx, r := range results {
		if idx >= len(packedQueries) {
			break
		}
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}

		unpacked, unpackErr := s.algebraFactoryABI.Methods["poolByPair"].Outputs.Unpack(r.ReturnData)
		if unpackErr != nil || len(unpacked) == 0 {
			continue
		}

		poolAddr, addrOk := unpacked[0].(common.Address)
		if !addrOk || poolAddr == (common.Address{}) {
			continue
		}

		if seen[poolAddr] {
			continue
		}
		seen[poolAddr] = true

		q := packedQueries[idx]
		foundPools = append(foundPools, poolInfo{addr: poolAddr, tokenA: q.tokenA, tokenB: q.tokenB})
	}

	if len(foundPools) == 0 {
		logger.Info("[Sonic] Algebra: no pools found", logger.String("factory", factory.Name))
		return nil, nil
	}

	// Batch-read globalState() from each pool to get current fee
	// globalState() selector: 0xe76c01e4
	// Returns: (uint160 price, int24 tick, uint16 fee, ...)
	// Fee is at word index 2 (bytes 64..96)
	gsSel := []byte{0xe7, 0x6c, 0x01, 0xe4}
	gsCalls := make([]evm.Multicall3Call, len(foundPools))
	for i, p := range foundPools {
		gsCalls[i] = evm.Multicall3Call{
			Target:       p.addr,
			AllowFailure: true,
			CallData:     gsSel,
		}
	}

	gsResults, gsErr := evm.Multicall3Aggregate(ctx, s.evmClient, gsCalls, mcBatchSize)
	if gsErr != nil {
		logger.Warn("[Sonic] Algebra: globalState batch read failed, using default fee 3000",
			logger.String("factory", factory.Name),
			logger.Err(gsErr),
		)
	}

	// Build DiscoveredPool entries
	var pools []DiscoveredPool
	for i, p := range foundPools {
		var poolFee uint32 = 3000 // default if globalState read fails
		if gsErr == nil && i < len(gsResults) && gsResults[i].Success && len(gsResults[i].ReturnData) >= 96 {
			// globalState: word 0 = sqrtPriceX96, word 1 = tick, word 2 = fee (uint16)
			feeVal := new(big.Int).SetBytes(gsResults[i].ReturnData[64:96])
			if feeVal.IsUint64() && feeVal.Uint64() > 0 && feeVal.Uint64() <= 1_000_000 {
				poolFee = uint32(feeVal.Uint64())
			}
		}

		dec0, decErr := s.getTokenDecimals(ctx, p.tokenA)
		if decErr != nil {
			dec0 = 18
		}
		dec1, decErr := s.getTokenDecimals(ctx, p.tokenB)
		if decErr != nil {
			dec1 = 18
		}

		// Canonical token ordering
		t0, t1, d0, d1 := p.tokenA, p.tokenB, dec0, dec1
		if bytes.Compare(p.tokenA.Bytes(), p.tokenB.Bytes()) > 0 {
			t0, t1, d0, d1 = p.tokenB, p.tokenA, dec1, dec0
		}

		pools = append(pools, DiscoveredPool{
			Pool:      p.addr,
			PoolType:  factory.PoolType, // 3 = Algebra
			Token0:    t0,
			Token1:    t1,
			Decimals0: d0,
			Decimals1: d1,
			Fee:       poolFee,
			Factory:   factory.Name,
		})
	}

	logger.Info("[Sonic] Algebra: multicall discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("queries", len(queries)),
		logger.Int("pools_found", len(pools)),
	)

	return pools, nil
}

//  POOL REGISTRATION

// registerPoolsWithFallback registers pools in batches with individual fallback.
func (s *SonicPoolSyncer) registerPoolsWithFallback(ctx context.Context, pools []DiscoveredPool) int {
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
		logger.Info("[Sonic] all pools already registered")
		return 0
	}

	totalRegistered := 0
	batchSuccess := 0
	batchFail := 0
	singleSuccess := 0
	singleFail := 0
	transientRetries := 0

	for batchStart := 0; batchStart < len(unregistered); batchStart += s.batchSize {
		if ctx.Err() != nil {
			break
		}

		batchEnd := batchStart + s.batchSize
		if batchEnd > len(unregistered) {
			batchEnd = len(unregistered)
		}
		batch := unregistered[batchStart:batchEnd]

		// Try batch registration first
		_, err := s.registerBatchSafe(ctx, batch)
		if err == nil {
			batchSuccess++
			totalRegistered += len(batch)
			transientRetries = 0

			s.registeredMu.Lock()
			for _, p := range batch {
				s.registered[p.Pool] = true
			}
			s.registeredMu.Unlock()

			// Progress logging
			if batchSuccess%10 == 0 || batchStart+s.batchSize >= len(unregistered) {
				logger.Info("[Sonic] pool registration progress",
					logger.Int("registered", totalRegistered),
					logger.Int("remaining", len(unregistered)-batchEnd),
					logger.Int("batch_ok", batchSuccess),
					logger.Int("batch_fail", batchFail),
				)
			}

			// Cooldown between batches (Sonic 0.5s blocks, use 3s interval)
			time.Sleep(3 * time.Second)
			continue
		}

		// Batch failed — check if transient (reconnect/timeout) vs revert
		errMsg := err.Error()
		isTransient := strings.Contains(errMsg, "reconnect") ||
			strings.Contains(errMsg, "timeout") ||
			strings.Contains(errMsg, "not confirmed") ||
			strings.Contains(errMsg, "connection") ||
			strings.Contains(errMsg, "EOF")

		if isTransient {
			transientRetries++
			if transientRetries > 5 {
				// Max retries exceeded — skip this batch
				batchFail++
				logger.Error("[Sonic] batch registration: max transient retries exceeded, skipping batch",
					logger.Int("batch_start", batchStart),
					logger.Int("batch_size", len(batch)),
					logger.Err(err),
				)
				transientRetries = 0
				continue
			}
			// Transient error: wait and retry the same batch
			logger.Warn("[Sonic] batch registration transient error, retrying after 5s",
				logger.Int("batch_start", batchStart),
				logger.Int("batch_size", len(batch)),
				logger.Int("retry", transientRetries),
				logger.Err(err),
			)
			time.Sleep(5 * time.Second)
			// Retry same batch (decrement batchStart so the loop re-runs it)
			batchStart -= s.batchSize
			continue
		}

		// Revert error: try each pool individually to find the bad one
		batchFail++
		logger.Info("[Sonic] batch failed (revert), trying individual registration",
			logger.Int("batch_start", batchStart),
			logger.Int("batch_size", len(batch)),
			logger.Err(err),
		)

		for _, pool := range batch {
			if ctx.Err() != nil {
				break
			}

			_, regErr := s.registerBatchSafe(ctx, []DiscoveredPool{pool})
			if regErr != nil {
				singleFail++
				logger.Debug("[Sonic] invalid pool skipped",
					logger.String("pool", pool.Pool.Hex()),
					logger.String("factory", pool.Factory),
					logger.Err(regErr),
				)
				continue
			}

			singleSuccess++
			totalRegistered++

			s.registeredMu.Lock()
			s.registered[pool.Pool] = true
			s.registeredMu.Unlock()
		}
	}

	logger.Info("[Sonic] pool registration batch finished",
		logger.Int("total_registered", totalRegistered),
		logger.Int("batch_ok", batchSuccess),
		logger.Int("batch_fail", batchFail),
		logger.Int("single_ok", singleSuccess),
		logger.Int("single_fail", singleFail),
	)

	return totalRegistered
}

// registerBatchSafe sends a registerPoolBatch transaction on Sonic.
// Returns (gasUsed, error). Uses EIP-1559 with 2x gas buffer.
func (s *SonicPoolSyncer) registerBatchSafe(ctx context.Context, batch []DiscoveredPool) (uint64, error) {
	if s.wallet == nil {
		return 0, fmt.Errorf("wallet not configured for Sonic pool registration")
	}

	// Build the PoolInfo[] array for the ABI call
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

	// 2x gas buffer
	gasLimit := gasEstimate * 2
	if gasLimit > 30_000_000 {
		gasLimit = 30_000_000
	}

	// Sanity check
	gasPerPool := gasEstimate / uint64(len(batch))
	if gasPerPool > 500_000 {
		return 0, fmt.Errorf("gas per pool too high: %d (estimate %d for %d pools)", gasPerPool, gasEstimate, len(batch))
	}

	// Build + sign + send transaction (EIP-1559 on Sonic)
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

	logger.Info("[Sonic] pool registration tx sent",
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

//  SYNC FROM DB POOLS

// SyncFromDBPools registers pools from database entries (for pools discovered
// from external sources like TheGraph).
func (s *SonicPoolSyncer) SyncFromDBPools(ctx context.Context, dbPools []DBPool) error {
	if len(dbPools) == 0 {
		return nil
	}

	logger.Info("[Sonic] syncing from DB pools",
		logger.Int("db_pools", len(dbPools)),
	)

	// Convert DBPools to DiscoveredPools
	var toRegister []DiscoveredPool
	s.registeredMu.RLock()
	for _, dbp := range dbPools {
		poolAddr := common.HexToAddress(dbp.PoolAddress)
		if s.registered[poolAddr] {
			continue
		}

		poolType, ok := sonicDexNameToPoolType(dbp.DEX)
		if !ok {
			continue
		}

		dec0 := uint8(dbp.Token0Decimals)
		dec1 := uint8(dbp.Token1Decimals)
		if dec0 == 0 {
			dec0 = 18
		}
		if dec1 == 0 {
			dec1 = 18
		}

		toRegister = append(toRegister, DiscoveredPool{
			Pool:      poolAddr,
			PoolType:  poolType,
			Token0:    common.HexToAddress(dbp.Token0Address),
			Token1:    common.HexToAddress(dbp.Token1Address),
			Decimals0: dec0,
			Decimals1: dec1,
			Fee:       uint32(dbp.FeeBps),
			Factory:   dbp.DEX,
		})
	}
	s.registeredMu.RUnlock()

	if len(toRegister) == 0 {
		logger.Info("[Sonic] no new DB pools to register")
		return nil
	}

	registered := s.registerPoolsWithFallback(ctx, toRegister)

	s.registeredMu.RLock()
	finalCount := len(s.registered)
	s.registeredMu.RUnlock()

	logger.Info("[Sonic] DB pool sync complete",
		logger.Int("total_in_contract", finalCount),
		logger.Int("newly_registered", registered),
		logger.Int("attempted", len(toRegister)),
	)

	return nil
}

// SyncV3Pools discovers V3 pools from ALL V3 factories and registers any that are not yet in the contract.
func (s *SonicPoolSyncer) SyncV3Pools(ctx context.Context) error {
	var v3Factories []DEXFactory
	for _, f := range s.factories {
		if f.IsV3 || f.IsAlgebra {
			v3Factories = append(v3Factories, f)
		}
	}
	if len(v3Factories) == 0 {
		logger.Info("[Sonic] no V3/Algebra factories configured, skipping V3 sync")
		return nil
	}

	var allDiscovered []DiscoveredPool
	for _, factory := range v3Factories {
		logger.Info("[Sonic] scanning V3/CL/Algebra factory for sync",
			logger.String("factory", factory.Name),
			logger.Int("tokens", len(sonicCommonTokens)),
			logger.Int("fee_tiers", len(factory.FeeTiers)),
		)

		var discovered []DiscoveredPool
		var err error
		switch {
		case factory.IsRamsesCL:
			discovered, err = s.discoverRamsesCLPools(ctx, factory, sonicCommonTokens)
		case factory.IsAlgebra:
			discovered, err = s.discoverAlgebraPools(ctx, factory, sonicCommonTokens)
		default:
			discovered, err = s.discoverV3Pools(ctx, factory, sonicCommonTokens)
		}
		if err != nil {
			logger.Warn("[Sonic] V3/CL/Algebra factory scan failed, continuing",
				logger.String("factory", factory.Name),
				logger.Err(err),
			)
			continue
		}

		logger.Info("[Sonic] V3/CL/Algebra factory scan complete",
			logger.String("factory", factory.Name),
			logger.Int("pools_found", len(discovered)),
		)
		allDiscovered = append(allDiscovered, discovered...)
	}

	if len(allDiscovered) == 0 {
		logger.Info("[Sonic] no V3 pools found across all factories")
		return nil
	}

	// Filter out already-registered pools
	s.registeredMu.RLock()
	var toRegister []DiscoveredPool
	for _, p := range allDiscovered {
		if !s.registered[p.Pool] {
			toRegister = append(toRegister, p)
		}
	}
	s.registeredMu.RUnlock()

	if len(toRegister) == 0 {
		logger.Info("[Sonic] all V3 pools already registered",
			logger.Int("discovered", len(allDiscovered)),
		)
		return nil
	}

	logger.Info("[Sonic] registering V3 pools",
		logger.Int("discovered", len(allDiscovered)),
		logger.Int("new", len(toRegister)),
	)

	registered := s.registerPoolsWithFallback(ctx, toRegister)

	logger.Info("[Sonic] V3 pool sync complete",
		logger.Int("registered", registered),
		logger.Int("attempted", len(toRegister)),
	)

	return nil
}

//  EVENT-BASED POOL DISCOVERY

// SubscribeNewPools listens for PairCreated/PoolCreated events from all known factories.
// New pools are added to the discovered map for the next sync registration cycle.
// Should be called in a goroutine after initial sync completes.
func (s *SonicPoolSyncer) SubscribeNewPools(ctx context.Context) {
	// V2: PairCreated(address indexed token0, address indexed token1, address pair, uint)
	pairCreatedTopic := common.HexToHash("0x0d3648bd0f6ba80134a33ba9275ac585d9d315f0ad8355cddefde31afa28d0e9")
	// V3: PoolCreated(address indexed token0, address indexed token1, uint24 indexed fee, int24 tickSpacing, address pool)
	poolCreatedV3Topic := common.HexToHash("0x783cca1c0412dd0d695e784568c96da2e9c22ff989357a2e8b1d9b2b4e6b7118")
	// Algebra V4: Pool(address indexed token0, address indexed token1, address pool)
	algebraPoolCreatedTopic := common.HexToHash("0xab0d57f0df537bb25e80245fa1de9da39b70afc1d3ecc7a0440bff7e5d7b869a")

	allTopics := []common.Hash{pairCreatedTopic, poolCreatedV3Topic, algebraPoolCreatedTopic}

	// Collect all factory addresses for the subscription filter
	factoryAddrs := make([]common.Address, 0, len(s.factories))
	factoryNameMap := make(map[common.Address]DEXFactory, len(s.factories))
	for _, f := range s.factories {
		factoryAddrs = append(factoryAddrs, f.Address)
		factoryNameMap[f.Address] = f
	}

	query := ethereum.FilterQuery{
		Addresses: factoryAddrs,
		Topics:    [][]common.Hash{allTopics},
	}

	logsCh := make(chan types.Log, 64)
	sub, err := s.evmClient.SubscribeToLogs(ctx, query, logsCh)
	if err != nil {
		logger.Warn("[Sonic] Failed to subscribe to PairCreated events, falling back to polling",
			logger.Err(err),
		)
		s.pollNewPools(ctx, allTopics, factoryAddrs, factoryNameMap)
		return
	}
	defer sub.Unsubscribe()

	logger.Info("[Sonic] subscribed to PairCreated/PoolCreated/AlgebraPool events",
		logger.Int("factories", len(factoryAddrs)),
	)

	for {
		select {
		case <-ctx.Done():
			return
		case err := <-sub.Err():
			logger.Warn("[Sonic] pool event subscription error, falling back to polling",
				logger.Err(err),
			)
			s.pollNewPools(ctx, allTopics, factoryAddrs, factoryNameMap)
			return
		case vLog := <-logsCh:
			if len(vLog.Topics) == 0 {
				continue
			}
			switch vLog.Topics[0] {
			case pairCreatedTopic:
				s.handlePairCreatedLog(vLog, factoryNameMap)
			case poolCreatedV3Topic:
				s.handlePoolCreatedV3Log(vLog, factoryNameMap)
			case algebraPoolCreatedTopic:
				s.handleAlgebraPoolCreatedLog(vLog, factoryNameMap)
			}
		}
	}
}

// pollNewPools is a fallback when WebSocket subscription is unavailable.
// Polls FilterLogs every 15 seconds for PairCreated/PoolCreated events.
// (Sonic has 0.5s blocks, so 15s = 30 blocks — sufficient for new pool detection.)
func (s *SonicPoolSyncer) pollNewPools(
	ctx context.Context,
	eventTopics []common.Hash,
	factoryAddrs []common.Address,
	factoryNameMap map[common.Address]DEXFactory,
) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	var lastBlock uint64

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pool := s.evmClient.GetPool()
			if pool == nil {
				continue
			}
			client, err := pool.GetClient()
			if err != nil {
				logger.Debug("[Sonic] pollNewPools: failed to get client", logger.Err(err))
				continue
			}

			header, err := client.HeaderByNumber(ctx, nil)
			if err != nil {
				logger.Debug("[Sonic] pollNewPools: failed to get latest block", logger.Err(err))
				continue
			}

			currentBlock := header.Number.Uint64()
			if lastBlock == 0 {
				// Start from 30 blocks ago (~15s on Sonic)
				if currentBlock > 30 {
					lastBlock = currentBlock - 30
				}
			}
			if currentBlock <= lastBlock {
				continue
			}

			query := ethereum.FilterQuery{
				FromBlock: new(big.Int).SetUint64(lastBlock + 1),
				ToBlock:   new(big.Int).SetUint64(currentBlock),
				Addresses: factoryAddrs,
				Topics:    [][]common.Hash{eventTopics},
			}

			logs, err := client.FilterLogs(ctx, query)
			if err != nil {
				logger.Debug("[Sonic] pollNewPools: FilterLogs failed", logger.Err(err))
				continue
			}

			pairCreatedTopic := eventTopics[0]
			poolCreatedV3Topic := eventTopics[1]
			var algebraPoolCreatedTopic common.Hash
			if len(eventTopics) >= 3 {
				algebraPoolCreatedTopic = eventTopics[2]
			}
			for _, vLog := range logs {
				if len(vLog.Topics) == 0 {
					continue
				}
				switch vLog.Topics[0] {
				case pairCreatedTopic:
					s.handlePairCreatedLog(vLog, factoryNameMap)
				case poolCreatedV3Topic:
					s.handlePoolCreatedV3Log(vLog, factoryNameMap)
				case algebraPoolCreatedTopic:
					s.handleAlgebraPoolCreatedLog(vLog, factoryNameMap)
				}
			}

			lastBlock = currentBlock
		}
	}
}

// handlePairCreatedLog parses a V2/Solidly PairCreated event.
func (s *SonicPoolSyncer) handlePairCreatedLog(vLog types.Log, factoryNameMap map[common.Address]DEXFactory) {
	if len(vLog.Topics) < 3 || len(vLog.Data) < 32 {
		return
	}

	token0 := common.BytesToAddress(vLog.Topics[1].Bytes())
	token1 := common.BytesToAddress(vLog.Topics[2].Bytes())
	pairAddr := common.BytesToAddress(vLog.Data[:32])

	factory, ok := factoryNameMap[vLog.Address]
	if !ok {
		return
	}

	logger.Info("[Sonic] New pool via PairCreated event",
		logger.String("factory", factory.Name),
		logger.String("token0", token0.Hex()),
		logger.String("token1", token1.Hex()),
		logger.String("pair", pairAddr.Hex()),
		logger.Uint64("block", vLog.BlockNumber),
	)

	s.addDiscoveredPool(token0, token1, pairAddr, factory)
}

// handlePoolCreatedV3Log parses a V3 PoolCreated event.
// V3 PoolCreated: token0 (indexed), token1 (indexed), fee (indexed in Topics[3]),
// tickSpacing (data[0:32]), pool (data[32:64])
func (s *SonicPoolSyncer) handlePoolCreatedV3Log(vLog types.Log, factoryNameMap map[common.Address]DEXFactory) {
	if len(vLog.Topics) < 4 || len(vLog.Data) < 64 {
		return
	}

	token0 := common.BytesToAddress(vLog.Topics[1].Bytes())
	token1 := common.BytesToAddress(vLog.Topics[2].Bytes())
	poolAddr := common.BytesToAddress(vLog.Data[32:64])

	// Extract fee from Topics[3] (indexed uint24)
	var eventFee uint32
	if len(vLog.Topics) >= 4 {
		fee := new(big.Int).SetBytes(vLog.Topics[3].Bytes()).Uint64()
		if fee > 0 && fee <= 1_000_000 {
			eventFee = uint32(fee)
		}
	}

	factory, ok := factoryNameMap[vLog.Address]
	if !ok {
		return
	}

	// Use event fee if available, otherwise fall back to factory default
	poolFee := factory.Fee
	if eventFee > 0 {
		poolFee = eventFee
	}

	logger.Info("[Sonic] New V3 pool via PoolCreated event",
		logger.String("factory", factory.Name),
		logger.String("token0", token0.Hex()),
		logger.String("token1", token1.Hex()),
		logger.String("pool", poolAddr.Hex()),
		logger.Uint64("block", vLog.BlockNumber),
		logger.Uint64("fee", uint64(poolFee)),
	)

	s.addDiscoveredPoolWithFee(token0, token1, poolAddr, factory, poolFee)
}

// handleAlgebraPoolCreatedLog parses an Algebra V4 Pool created event.
// Algebra Pool event: token0 (indexed), token1 (indexed), pool (in data)
func (s *SonicPoolSyncer) handleAlgebraPoolCreatedLog(vLog types.Log, factoryNameMap map[common.Address]DEXFactory) {
	if len(vLog.Topics) < 3 || len(vLog.Data) < 32 {
		return
	}

	token0 := common.BytesToAddress(vLog.Topics[1].Bytes())
	token1 := common.BytesToAddress(vLog.Topics[2].Bytes())
	poolAddr := common.BytesToAddress(vLog.Data[:32])

	factory, ok := factoryNameMap[vLog.Address]
	if !ok {
		return
	}

	logger.Info("[Sonic] New Algebra pool via Pool event",
		logger.String("factory", factory.Name),
		logger.String("token0", token0.Hex()),
		logger.String("token1", token1.Hex()),
		logger.String("pool", poolAddr.Hex()),
		logger.Uint64("block", vLog.BlockNumber),
	)

	// Algebra pools have dynamic fees; use 3000 as initial estimate (updated on reserve scan)
	s.addDiscoveredPoolWithFee(token0, token1, poolAddr, factory, 3000)
}

// addDiscoveredPool adds a newly discovered pool to the discovered map using factory default fee.
func (s *SonicPoolSyncer) addDiscoveredPool(token0, token1, pairAddr common.Address, factory DEXFactory) {
	s.addDiscoveredPoolWithFee(token0, token1, pairAddr, factory, factory.Fee)
}

// addDiscoveredPoolWithFee adds a newly discovered pool with an explicit fee value.
func (s *SonicPoolSyncer) addDiscoveredPoolWithFee(token0, token1, pairAddr common.Address, factory DEXFactory, fee uint32) {
	// Check if at least one token is a base token
	baseSet := sonicBaseTokenSet()
	t0isBase := baseSet[token0]
	t1isBase := baseSet[token1]
	if !t0isBase && !t1isBase {
		return
	}

	// Check honeypot status for non-base tokens
	if !t0isBase && s.isHoneypotToken(token0) {
		logger.Debug("[Sonic] Skipping discovered pool — token0 is honeypot",
			logger.String("pair", pairAddr.Hex()),
			logger.String("token0", token0.Hex()),
			logger.String("factory", factory.Name),
		)
		return
	}
	if !t1isBase && s.isHoneypotToken(token1) {
		logger.Debug("[Sonic] Skipping discovered pool — token1 is honeypot",
			logger.String("pair", pairAddr.Hex()),
			logger.String("token1", token1.Hex()),
			logger.String("factory", factory.Name),
		)
		return
	}

	// Check if already registered
	s.registeredMu.RLock()
	if s.registered[pairAddr] {
		s.registeredMu.RUnlock()
		return
	}
	s.registeredMu.RUnlock()

	// Resolve decimals: knownSonicDecimals → decimalsCache → default 18
	dec0 := knownSonicDecimals[token0]
	if dec0 == 0 {
		s.decimalsCacheMu.RLock()
		if cached, ok := s.decimalsCache[token0]; ok {
			dec0 = cached
		}
		s.decimalsCacheMu.RUnlock()
	}
	if dec0 == 0 {
		dec0 = 18
	}

	dec1 := knownSonicDecimals[token1]
	if dec1 == 0 {
		s.decimalsCacheMu.RLock()
		if cached, ok := s.decimalsCache[token1]; ok {
			dec1 = cached
		}
		s.decimalsCacheMu.RUnlock()
	}
	if dec1 == 0 {
		dec1 = 18
	}

	pool := DiscoveredPool{
		Pool:      pairAddr,
		PoolType:  factory.PoolType,
		Token0:    token0,
		Token1:    token1,
		Decimals0: dec0,
		Decimals1: dec1,
		Fee:       fee,
		Factory:   factory.Name,
	}

	s.discoveredMu.Lock()
	if _, exists := s.discovered[pairAddr]; !exists {
		s.discovered[pairAddr] = pool
		logger.Info("[Sonic] Pool added to discovery queue via event",
			logger.String("pair", pairAddr.Hex()),
			logger.String("factory", factory.Name),
			logger.Uint64("fee", uint64(fee)),
		)
	}
	s.discoveredMu.Unlock()
}

//  HELPER FUNCTIONS

// sonicBaseTokenSetOnce guards one-time initialization of the cached base token set.
var sonicBaseTokenSetOnce sync.Once
var sonicBaseTokenSetCached map[common.Address]bool

// sonicBaseTokenSet returns a cached set of Sonic base tokens for O(1) lookup.
// Thread-safe via sync.Once — computed exactly once on first call.
func sonicBaseTokenSet() map[common.Address]bool {
	sonicBaseTokenSetOnce.Do(func() {
		sonicBaseTokenSetCached = make(map[common.Address]bool, len(sonicBaseTokens))
		for _, t := range sonicBaseTokens {
			sonicBaseTokenSetCached[t] = true
		}
	})
	return sonicBaseTokenSetCached
}

// makeSonicBaseTokenSet creates a set from sonicBaseTokens for O(1) lookup.
// Deprecated: use sonicBaseTokenSet() for cached version.
func makeSonicBaseTokenSet() map[common.Address]bool {
	return sonicBaseTokenSet()
}

// isSonicBaseToken checks if a token is in the Sonic base token set.
func isSonicBaseToken(token common.Address, baseSet map[common.Address]bool) bool {
	return baseSet[token]
}

// getTokenDecimals queries the ERC20 decimals() function with caching on Sonic.
func (s *SonicPoolSyncer) getTokenDecimals(ctx context.Context, token common.Address) (uint8, error) {
	// Check cache first
	s.decimalsCacheMu.RLock()
	if dec, ok := s.decimalsCache[token]; ok {
		s.decimalsCacheMu.RUnlock()
		return dec, nil
	}
	s.decimalsCacheMu.RUnlock()

	// Check well-known Sonic decimals
	if dec, ok := knownSonicDecimals[token]; ok {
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
		return 18, nil
	}

	dec, ok := results[0].(uint8)
	if !ok {
		return 18, nil
	}

	// Cache it (evict if too many)
	s.decimalsCacheMu.Lock()
	if len(s.decimalsCache) < 10000 {
		s.decimalsCache[token] = dec
	}
	s.decimalsCacheMu.Unlock()

	return dec, nil
}

// sonicDexNameToPoolType maps Sonic DEX names to contract PoolType enum.
func sonicDexNameToPoolType(dex string) (uint8, bool) {
	dex = strings.ToLower(dex)
	switch {
	// V2-style AMMs
	case dex == "spookyswap_v2_sonic" || dex == "spookyswap_v2" || dex == "spookyswap":
		return 0, true
	// V3-style concentrated liquidity
	case dex == "spookyswap_v3_sonic" || dex == "spookyswap_v3":
		return 1, true
	// V3-style concentrated liquidity (Shadow CL / Ramses CL)
	case dex == "shadow_cl_sonic" || dex == "shadow_cl":
		return 1, true
	// Algebra V4 (SwapX)
	case dex == "swapx_sonic" || dex == "swapx":
		return 3, true
	// Solidly (ve(3,3))
	case dex == "shadow_sonic" || dex == "shadow" ||
		dex == "equalizer_sonic" || dex == "equalizer":
		return 2, true
	default:
		return dexNameToPoolType(dex)
	}
}

// GetNewlyDiscoveredPools returns pools that have been discovered via events
// but not yet registered in the contract. Used for fast-tracking into the graph.
func (s *SonicPoolSyncer) GetNewlyDiscoveredPools() []DiscoveredPool {
	s.discoveredMu.RLock()
	defer s.discoveredMu.RUnlock()

	result := make([]DiscoveredPool, 0, len(s.discovered))
	s.registeredMu.RLock()
	defer s.registeredMu.RUnlock()

	for _, p := range s.discovered {
		if !s.registered[p.Pool] {
			result = append(result, p)
		}
	}
	return result
}

// GetRegisteredCount returns the number of currently registered pools.
func (s *SonicPoolSyncer) GetRegisteredCount() int {
	s.registeredMu.RLock()
	defer s.registeredMu.RUnlock()
	return len(s.registered)
}
