package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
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
	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
)

//  BSC POOL SYNCER — Discover on-chain pools and register them in BSCFlashArb
//
//  Same architecture as AvalanchePoolSyncer but with BSC token and DEX addresses.
//  Reuses the same ABI JSON constants from arbitrum_pool_sync.go.
//
//  Supported DEXes (14 factories):
//    V2: PancakeSwap V2, BiSwap V2, ApeSwap, SushiSwap, BabySwap, MDEX, Nomiswap, BakerySwap
//    V3: PancakeSwap V3, BiSwap V3, Uniswap V3, Thena Fusion
//    Solidly: Thena V1
//    DODO: DPP, DSP (via DODO factory — different discovery)

// BSCPoolInfoInput mirrors the BSC Solidity PoolInfo struct for the legacy registerPoolBatch.
// Only used by registerPoolsBatchLegacy (BSCFlashArbDirect has no pool registry).
type BSCPoolInfoInput struct {
	Pool      common.Address
	PoolType  uint8
	Token0    common.Address
	Token1    common.Address
	Decimals0 uint8
	Decimals1 uint8
	Fee       *big.Int // uint24 in Solidity → *big.Int in go-ethereum ABI
	Active    bool
}

// BannedPoolInfo stores a pool that was filtered out during sync, with the ban reason.
type BannedPoolInfo struct {
	Pool      DiscoveredPool
	BanReason string // e.g. "honeypot:token0:0xabc...", "high_tax", "blacklisted"
}

// BSCPoolSyncer handles discovering and registering pools in the BSCFlashArb
// contract on BSC (BNB Smart Chain).
type BSCPoolSyncer struct {
	evmClient    *evm.EVMClient
	contractAddr common.Address
	contractABI  abi.ABI

	// Known DEX factories on BSC
	factories []DEXFactory

	// Discovered pools (not yet registered)
	discovered   map[common.Address]DiscoveredPool
	discoveredMu sync.Mutex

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
	poolToFactory   map[common.Address]string
	poolToFactoryMu sync.RWMutex

	// Token safety checker — returns (isUnsafe, reason).
	// If isUnsafe=true, pool should be skipped; reason explains why (e.g. "honeypot", "high_sell_tax:12.5%").
	tokenSafetyChecker func(chain, token string) (bool, string)

	// Banned pools collected during sync (honeypots, blacklisted, etc.)
	bannedPools   []BannedPoolInfo
	bannedPoolsMu sync.Mutex

	// Filtered (clean) pools — ready for DB save + contract registration.
	// Set by SyncPools/SyncFromDBPools, consumed by RegisterFilteredPools.
	filteredPools []DiscoveredPool
	filteredMu    sync.Mutex

	// Last sync duration tracking
	lastSyncDuration atomic.Int64

	// After initial registration completes, no new pools are written to the contract.
	initialSyncDone atomic.Bool

	// Fast-track callback: when set, new pools from PairCreated events are immediately
	// added to the executor's pool/reserve arrays for mempool scanning.
	onFastTrackPool func(pool DiscoveredPool)

	// Factory ABI cache (parsed once)
	v2FactoryABI      abi.ABI
	v3FactoryABI      abi.ABI
	solidlyFactoryABI abi.ABI
	v2PairABI         abi.ABI
	erc20ABI          abi.ABI
	getReservesABI    abi.ABI
	dodoFactoryABI    abi.ABI
	dodoPoolABI       abi.ABI

	// Dynamic V3 token list (loaded from configs/bsc_v3_tokens.json, falls back to bscCommonTokens)
	v3Tokens *bscLoadedV3Tokens

	// Trending tokens discovered from mempool (dynamically added for V3 discovery)
	trendingTokens   map[common.Address]int64 // token → last seen unix timestamp
	trendingTokensMu sync.RWMutex
}

// BSC base tokens used for pool filtering.
// Only pools containing at least one of these are worth registering.
// The list matches bscBaseTokens(), which the graph uses for routing.
var bscPoolBaseTokens = []common.Address{
	bscWBNB,
	bscUSDT,
	bscUSDC,
	bscBUSD,
	bscWETH,
	bscBTCB,
	bscCAKE,
	bscFRAX,
	bscTUSD,
	bscXRP,
	bscADA,
	bscDOT,
	bscLINK,
	bscUNI,
	bscDOGE,
	bscFIL,
	bscAAVE,
	bscUSDDe,
	bscTHE,
}

//  DYNAMIC TOKEN LIST — loads V3 discovery tokens from configs/bsc_v3_tokens.json

// bscV3TokenEntry represents a single token from the JSON config.
type bscV3TokenEntry struct {
	Address  string `json:"address"`
	Symbol   string `json:"symbol"`
	Decimals uint8  `json:"decimals"`
}

// bscV3TokenTier represents a tier of tokens.
type bscV3TokenTier struct {
	Description string            `json:"description"`
	Tokens      []bscV3TokenEntry `json:"tokens"`
}

// bscV3TokenConfig is the top-level JSON structure.
type bscV3TokenConfig struct {
	Description string                    `json:"description"`
	Tiers       map[string]bscV3TokenTier `json:"tiers"`
}

// bscLoadedV3Tokens holds tokens loaded from JSON, organized by tier.
// Populated once by loadBSCV3Tokens(). Falls back to hardcoded bscCommonTokens.
type bscLoadedV3Tokens struct {
	tier1 []common.Address // core: always, no honeypot check
	tier2 []common.Address // high-tvl: always, no honeypot check
	tier3 []common.Address // mid-cap: honeypot check required
	all   []common.Address // tier1 + tier2 + tier3 combined
	// decimals map for fast lookup
	decimals map[common.Address]uint8
}

// loadBSCV3Tokens loads the V3 token list from configs/bsc_v3_tokens.json.
// Returns nil on failure (caller should use hardcoded fallback).
func loadBSCV3Tokens(configPath string) *bscLoadedV3Tokens {
	data, err := os.ReadFile(configPath)
	if err != nil {
		logger.Warn("[BSC] Failed to read V3 token config, using hardcoded fallback",
			logger.String("path", configPath),
			logger.Err(err),
		)
		return nil
	}

	var cfg bscV3TokenConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		logger.Warn("[BSC] Failed to parse V3 token config, using hardcoded fallback",
			logger.String("path", configPath),
			logger.Err(err),
		)
		return nil
	}

	result := &bscLoadedV3Tokens{
		decimals: make(map[common.Address]uint8, 128),
	}

	parseTier := func(tierName string) []common.Address {
		tier, ok := cfg.Tiers[tierName]
		if !ok {
			return nil
		}
		addrs := make([]common.Address, 0, len(tier.Tokens))
		for _, t := range tier.Tokens {
			addr := common.HexToAddress(t.Address)
			addrs = append(addrs, addr)
			if t.Decimals > 0 {
				result.decimals[addr] = t.Decimals
			}
		}
		return addrs
	}

	result.tier1 = parseTier("tier1")
	result.tier2 = parseTier("tier2")
	result.tier3 = parseTier("tier3")

	// Build combined list
	result.all = make([]common.Address, 0, len(result.tier1)+len(result.tier2)+len(result.tier3))
	result.all = append(result.all, result.tier1...)
	result.all = append(result.all, result.tier2...)
	result.all = append(result.all, result.tier3...)

	// Deduplicate
	seen := make(map[common.Address]struct{}, len(result.all))
	deduped := make([]common.Address, 0, len(result.all))
	for _, a := range result.all {
		if _, dup := seen[a]; !dup {
			seen[a] = struct{}{}
			deduped = append(deduped, a)
		}
	}
	result.all = deduped

	logger.Info("[BSC] Loaded V3 token list from config",
		logger.String("path", configPath),
		logger.Int("tier1", len(result.tier1)),
		logger.Int("tier2", len(result.tier2)),
		logger.Int("tier3", len(result.tier3)),
		logger.Int("total", len(result.all)),
	)

	return result
}

// bscCommonTokens are used for V3 pair enumeration (check all pairs of these tokens).
// Expanded from 19 to 41 tokens — covers top BSC tokens by V3 TVL.
// This increases V3 discovery from ~1% to ~40-60% of V3 pools.
// C(41,2) × 4 fee tiers = 3,280 getPool() calls per V3 factory — fits in 7 Multicall3 batches.
// NOTE: This is the FALLBACK — loadBSCV3Tokens() from JSON is preferred.
var bscCommonTokens = []common.Address{
	// Core tokens (19 original)
	bscWBNB,
	bscUSDT,
	bscUSDC,
	bscBUSD,
	bscWETH,
	bscBTCB,
	bscCAKE,
	bscXRP,
	bscADA,
	bscDOT,
	bscLINK,
	bscUNI,
	bscDOGE,
	bscFIL,
	bscAAVE,
	bscTUSD,
	bscFRAX,
	bscUSDDe,
	bscTHE,
	// High-TVL tokens with significant V3 liquidity
	bscFLOKI,
	bscPEPE,
	bscSTG,
	bscRDNT,
	bscWOM,
	bscLISTA,
	bscSLISBNB,
	bscBNBx,
	bscMATIC,
	bscSOL,
	bscAVAX,
	bscLTC,
	bscATOM,
	bscINJ,
	bscTWT,
	bscALPACA,
	bscBSW,
	bscSFP,
	bscGMX,
	bscLDO,
	bscSNBNB,
	bscFDUSD,
}

// knownBSCDecimals maps well-known BSC token addresses to their decimals.
// Extended with 22 new tokens to match expanded bscCommonTokens.
var knownBSCDecimals = map[common.Address]uint8{
	bscWBNB:  18,
	bscUSDT:  18,
	bscUSDC:  18,
	bscBUSD:  18,
	bscDAI:   18,
	bscWETH:  18,
	bscBTCB:  18,
	bscCAKE:  18,
	bscXRP:   18,
	bscADA:   18,
	bscDOT:   18,
	bscLINK:  18,
	bscUNI:   18,
	bscDOGE:  8,
	bscFIL:   18,
	bscAAVE:  18,
	bscTUSD:  18,
	bscFRAX:  18,
	bscUSDDe: 18,
	bscTHE:   18,
	// New tokens
	bscFLOKI:   9,
	bscPEPE:    18,
	bscSTG:     18,
	bscRDNT:    18,
	bscWOM:     18,
	bscLISTA:   18,
	bscSLISBNB: 18,
	bscBNBx:    18,
	bscMATIC:   18,
	bscSOL:     18,
	bscAVAX:    18,
	bscLTC:     18,
	bscATOM:    18,
	bscINJ:     18,
	bscTWT:     18,
	bscALPACA:  18,
	bscBSW:     18,
	bscSFP:     18,
	bscGMX:     8,
	bscLDO:     18,
	bscSNBNB:   18,
	bscFDUSD:   18,
}

// maxBSCTotalRegistered — max pools to register in contract.
const maxBSCTotalRegistered = 500_000

// BSCPoolSyncStats holds statistics for pool synchronization.
type BSCPoolSyncStats struct {
	TotalDiscovered int
	TotalRegistered int
	ByFactory       map[string]int
	LastSyncTime    time.Time
	SyncDuration    time.Duration
}

// NewBSCPoolSyncer creates a new BSCPoolSyncer with BSC DEX factories.
func NewBSCPoolSyncer(
	evmClient *evm.EVMClient,
	contractAddr common.Address,
	contractABI abi.ABI,
	wallet *evm.Wallet,
	chainID *big.Int,
) (*BSCPoolSyncer, error) {
	// Parse factory ABIs (reuse JSON constants from arbitrum_pool_sync.go)
	v2Fabi, err := abi.JSON(strings.NewReader(v2FactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V2 factory ABI for BSC: %w", err)
	}
	v3Fabi, err := abi.JSON(strings.NewReader(v3FactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V3 factory ABI for BSC: %w", err)
	}
	solidlyFabi, err := abi.JSON(strings.NewReader(solidlyFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse Solidly factory ABI for BSC: %w", err)
	}
	v2Pabi, err := abi.JSON(strings.NewReader(v2PairABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V2 pair ABI for BSC: %w", err)
	}
	erc20Abi, err := abi.JSON(strings.NewReader(erc20ABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse ERC20 ABI for BSC: %w", err)
	}

	const getReservesABIJSON = `[{"inputs":[],"name":"getReserves","outputs":[{"type":"uint112"},{"type":"uint112"},{"type":"uint32"}],"stateMutability":"view","type":"function"}]`
	reservesAbi, err := abi.JSON(strings.NewReader(getReservesABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse getReserves ABI for BSC: %w", err)
	}

	// DODO factory and pool ABIs for DODO V2 pool discovery
	const dodoFactoryABIJSON = `[{"inputs":[{"type":"address"},{"type":"address"}],"name":"getDODOPoolBidirection","outputs":[{"type":"address[]"},{"type":"address[]"}],"stateMutability":"view","type":"function"}]`
	dodoFabi, err := abi.JSON(strings.NewReader(dodoFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse DODO factory ABI for BSC: %w", err)
	}
	const dodoPoolABIJSON = `[{"inputs":[],"name":"_BASE_TOKEN_","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"_QUOTE_TOKEN_","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"_LP_FEE_RATE_","outputs":[{"type":"uint256"}],"stateMutability":"view","type":"function"}]`
	dodoPabi, err := abi.JSON(strings.NewReader(dodoPoolABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse DODO pool ABI for BSC: %w", err)
	}

	s := &BSCPoolSyncer{
		evmClient:    evmClient,
		contractAddr: contractAddr,
		contractABI:  contractABI,
		wallet:       wallet,
		chainID:      chainID,

		discovered:    make(map[common.Address]DiscoveredPool),
		registered:    make(map[common.Address]bool),
		poolToFactory: make(map[common.Address]string, 65536),
		decimalsCache: make(map[common.Address]uint8),

		limiter:            rate.NewLimiter(rate.Limit(50), 5), // 50 req/sec for local IPC
		maxPoolsToRegister: maxBSCTotalRegistered,
		batchSize:          50,

		v2FactoryABI:      v2Fabi,
		v3FactoryABI:      v3Fabi,
		solidlyFactoryABI: solidlyFabi,
		v2PairABI:         v2Pabi,
		erc20ABI:          erc20Abi,
		getReservesABI:    reservesAbi,
		dodoFactoryABI:    dodoFabi,
		dodoPoolABI:       dodoPabi,

		trendingTokens: make(map[common.Address]int64, 64),
	}

	// Load dynamic V3 token list from JSON config.
	// Try multiple paths (relative to working dir and absolute).
	for _, path := range []string{
		"configs/bsc_v3_tokens.json",
	} {
		if tokens := loadBSCV3Tokens(path); tokens != nil {
			s.v3Tokens = tokens
			// Merge JSON decimals into knownBSCDecimals for pool discovery
			for addr, dec := range tokens.decimals {
				if _, exists := knownBSCDecimals[addr]; !exists {
					knownBSCDecimals[addr] = dec
				}
			}
			break
		}
	}

	// BSC DEX factories (verified addresses from official deployments)
	s.factories = []DEXFactory{
		// V2-compatible DEXes (PoolType=0)
		{Name: "pancakeswap_v2", Address: common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73"), PoolType: 0, Fee: 25},
		{Name: "biswap_v2", Address: common.HexToAddress("0x858E3312ed3A876947EA49d572A7C42DE08af7EE"), PoolType: 0, Fee: 2, HasPerPairFee: true}, // 0.02% default, per-pair swapFee queried on sync
		{Name: "apeswap", Address: common.HexToAddress("0x0841BD0B734E4F5853f0dD8d7Ea989fAf63089c4"), PoolType: 0, Fee: 20},
		{Name: "sushiswap_bsc", Address: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), PoolType: 0, Fee: 30},
		{Name: "babyswap", Address: common.HexToAddress("0x86407bEa2078ea5f5EB5A52B2caA963bC1F889Da"), PoolType: 0, Fee: 30},
		{Name: "mdex_bsc", Address: common.HexToAddress("0x3CD1C46068dAEa5Ebb0d3f55F6915B10648062B8"), PoolType: 0, Fee: 30},
		// DISABLED: NomiSwap — non-standard ABI causes "allPairsLength: 0 bytes" errors.
		// {Name: "nomiswap", Address: common.HexToAddress("0xd6715A8be3944ec72738F0BFDC739d48C3c29349"), PoolType: 0, Fee: 1, HasPerPairFee: true},
		{Name: "bakeryswap", Address: common.HexToAddress("0x01bF7C66c6BD861915CdaaE475042d3c4BaE16A7"), PoolType: 0, Fee: 30},

		// V3-compatible DEXes (PoolType=1, IsV3=true)
		{Name: "pancakeswap_v3_bsc", Address: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 2500, 10000}},
		{Name: "biswap_v3", Address: common.HexToAddress("0x7C3e86D0326FEa1b4C0306e22EC1C3874ef71a9D"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},
		{Name: "uniswap_v3_bsc", Address: common.HexToAddress("0xdB1d10011AD0Ff90774D0C6Bb92e5C5c8b4461F7"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},
		{Name: "thena_fusion", Address: common.HexToAddress("0x306F06C147f064A010530292A1EB6737c3e378e4"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},

		// Solidly fork — Thena V1 (PoolType=2)
		{Name: "thena_v1", Address: common.HexToAddress("0xAFD89d21BdB66d00817d4153E055830B1c2B3970"), PoolType: 2, Fee: 30},

		// DODO V2 pools (PoolType=3) — DPP (Private Pool) and DSP (Stable Pool)
		{Name: "dodo_dpp", Address: common.HexToAddress("0xAFe0A75DFFb395eaaBd0a7E1BBbd0b11f8609eeF"), PoolType: 3, Fee: 0},
		{Name: "dodo_dsp", Address: common.HexToAddress("0x0fb9815938Ad069Bf90E14FE6C596c514BedE767"), PoolType: 3, Fee: 0},
	}

	return s, nil
}

// SetTokenSafetyChecker sets the callback for comprehensive token safety detection.
// The callback returns (isUnsafe, reason) — isUnsafe=true means the token is dangerous
// (honeypot, high tax, can't buy/sell, low safety score).
func (s *BSCPoolSyncer) SetTokenSafetyChecker(checker func(chain, token string) (bool, string)) {
	s.tokenSafetyChecker = checker
}

// SetFastTrackCallback sets the callback for immediately adding new pools to the executor.
// Called after PairCreated events — pool is added to executor's pool/reserve arrays
// without waiting for batch registration, enabling mempool scanning on brand-new pools.
func (s *BSCPoolSyncer) SetFastTrackCallback(cb func(pool DiscoveredPool)) {
	s.onFastTrackPool = cb
}

// GetPoolDEXName returns the factory name for a given pool address.
func (s *BSCPoolSyncer) GetPoolDEXName(pool common.Address) string {
	s.poolToFactoryMu.RLock()
	defer s.poolToFactoryMu.RUnlock()
	return s.poolToFactory[pool]
}

// GetLastSyncDuration returns the duration of the last pool sync.
func (s *BSCPoolSyncer) GetLastSyncDuration() time.Duration {
	return time.Duration(s.lastSyncDuration.Load())
}

// IsInitialSyncDone returns whether the initial pool sync and registration is complete.
func (s *BSCPoolSyncer) IsInitialSyncDone() bool {
	return s.initialSyncDone.Load()
}

// SyncPools is the main synchronization function for BSC pools.
// It loads existing registrations, discovers new pools, filters, and registers them.
func (s *BSCPoolSyncer) SyncPools(ctx context.Context) error {
	startTime := time.Now()

	// Upgrade rate limiter for local/IPC nodes
	if s.evmClient.HasLocalNode() {
		s.limiter = rate.NewLimiter(rate.Inf, 0)
		logger.Info("[BSC] Local node detected, rate limiter disabled")
	}

	logger.Info("[BSC] Pool sync started",
		logger.String("contract", s.contractAddr.Hex()),
		logger.Int("factories", len(s.factories)),
	)

	// Step 1: Load already-registered pools from contract
	existingPools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		logger.Warn("[BSC] Failed to load registered pools, starting fresh",
			logger.Err(err),
		)
	} else {
		s.registeredMu.Lock()
		for _, p := range existingPools {
			s.registered[p.Pool] = true
		}
		s.registeredMu.Unlock()
		logger.Info("[BSC] Loaded registered pools from contract",
			logger.Int("count", len(existingPools)),
		)
	}

	s.registeredMu.RLock()
	currentRegistered := len(s.registered)
	s.registeredMu.RUnlock()

	if currentRegistered >= maxBSCTotalRegistered {
		logger.Warn("[BSC] Maximum registered pools reached, skipping discovery",
			logger.Int("registered", currentRegistered),
			logger.Int("max", maxBSCTotalRegistered),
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
			case f.IsV3:
				if limits.Get().Scanner.Discovery.SkipV3Pools {
					logger.Info("[BSC] Skipping V3 factory (skip_v3_pools=true)",
						logger.String("factory", f.Name))
					return
				}
				pools, discErr = s.discoverV3PoolsExpanded(ctx, f)
			case f.PoolType == 0:
				pools, discErr = s.discoverV2Pools(ctx, f)
			case f.PoolType == 2:
				pools, discErr = s.discoverSolidlyPools(ctx, f)
			case f.PoolType == 3: // DODO V2 pools
				pools, discErr = s.discoverDODOPools(ctx, f, bscCommonTokens)
			default:
				logger.Warn("[BSC] Unknown factory type, skipping",
					logger.String("factory", f.Name),
					logger.Int("poolType", int(f.PoolType)),
				)
				return
			}

			if discErr != nil {
				logger.Warn("[BSC] Factory discovery failed",
					logger.String("factory", f.Name),
					logger.Err(discErr),
				)
			}
			results <- factoryResult{pools: pools, name: f.Name, err: discErr}
		}(factory)
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	// Collect results
	var allPools []DiscoveredPool
	factoryStats := make(map[string]int)
	for r := range results {
		if r.err == nil && len(r.pools) > 0 {
			factoryStats[r.name] = len(r.pools)
			allPools = append(allPools, r.pools...)
		}
	}

	logger.Info("[BSC] Discovery complete",
		logger.Int("total_pools", len(allPools)),
	)
	for name, count := range factoryStats {
		logger.Info("[BSC] Factory pools",
			logger.String("factory", name),
			logger.Int("count", count),
		)
	}

	// Step 3: Filter pools — require at least 1 base token
	var filtered []DiscoveredPool
	baseTokenSet := make(map[common.Address]bool)
	for _, t := range bscPoolBaseTokens {
		baseTokenSet[t] = true
	}

	skippedNoBase := 0
	skippedHoneypot := 0
	for _, p := range allPools {
		if !baseTokenSet[p.Token0] && !baseTokenSet[p.Token1] {
			skippedNoBase++
			continue // Neither token is a base token
		}

		// Skip unsafe tokens (honeypot, high tax, can't buy/sell) — track banned with reason
		if unsafe, reason := s.isUnsafeToken(p.Token0); unsafe {
			s.addBannedPool(p, fmt.Sprintf("%s:token0:%s", reason, strings.ToLower(p.Token0.Hex())))
			skippedHoneypot++
			continue
		}
		if unsafe, reason := s.isUnsafeToken(p.Token1); unsafe {
			s.addBannedPool(p, fmt.Sprintf("%s:token1:%s", reason, strings.ToLower(p.Token1.Hex())))
			skippedHoneypot++
			continue
		}

		// Skip already registered
		s.registeredMu.RLock()
		alreadyRegistered := s.registered[p.Pool]
		s.registeredMu.RUnlock()
		if alreadyRegistered {
			continue
		}

		filtered = append(filtered, p)
	}

	// Dedup by pool address: same pool can appear from multiple factories
	{
		seen := make(map[common.Address]bool, len(filtered))
		deduped := make([]DiscoveredPool, 0, len(filtered))
		dupCount := 0
		for _, p := range filtered {
			if seen[p.Pool] {
				dupCount++
				continue
			}
			seen[p.Pool] = true
			deduped = append(deduped, p)
		}
		if dupCount > 0 {
			logger.Info("[BSC] Deduped filtered pools",
				logger.Int("before", len(filtered)),
				logger.Int("duplicates_removed", dupCount),
				logger.Int("after", len(deduped)),
			)
		}
		filtered = deduped
	}

	if skippedHoneypot > 0 {
		logger.Info("[BSC] Unsafe pools filtered (honeypot/tax/blocked)",
			logger.Int("unsafe_skipped", skippedHoneypot),
			logger.Int("no_base_token", skippedNoBase),
		)
	}

	logger.Info("[BSC] Filtered pools for registration",
		logger.Int("eligible", len(filtered)),
		logger.Int("already_registered", currentRegistered),
	)

	// Store filtered pools for later registration (app.go controls the order:
	// discover → filter → save DB → register → build graph)
	s.filteredMu.Lock()
	s.filteredPools = filtered
	s.filteredMu.Unlock()

	s.initialSyncDone.Store(true)
	duration := time.Since(startTime)
	s.lastSyncDuration.Store(int64(duration))

	logger.Info("[BSC] Pool discovery + filtering complete",
		logger.String("duration", duration.String()),
		logger.Int("clean_pools", len(filtered)),
		logger.Int("banned_pools", len(s.bannedPools)),
	)

	return nil
}

// GetFilteredPools returns the clean pools discovered by the last SyncPools run
// (after honeypot filtering and base-token check, but BEFORE contract registration).
func (s *BSCPoolSyncer) GetFilteredPools() []DiscoveredPool {
	s.filteredMu.Lock()
	defer s.filteredMu.Unlock()
	return s.filteredPools
}

// RegistrationCostEstimate holds dynamic cost estimation for pool registration.
type RegistrationCostEstimate struct {
	TotalPools    int
	BatchSize     int
	TotalBatches  int
	GasPriceGwei  float64
	GasPerBatch   uint64 // estimated from sample batch
	TotalGas      uint64
	TotalCostWei  *big.Int
	TotalCostBNB  string // human-readable
	WalletBalance *big.Int
	BalanceBNB    string
	CanAfford     bool
	Affordable    int // number of pools we can register with current balance
}

// EstimateRegistrationCost returns zero cost — BSCFlashArbDirect needs no pool registration.
func (s *BSCPoolSyncer) EstimateRegistrationCost(_ context.Context) (*RegistrationCostEstimate, error) {
	s.filteredMu.Lock()
	pools := s.filteredPools
	s.filteredMu.Unlock()
	return &RegistrationCostEstimate{
		TotalPools:    len(pools),
		CanAfford:     true,
		Affordable:    len(pools),
		TotalCostWei:  big.NewInt(0),
		WalletBalance: big.NewInt(0),
	}, nil
}

// RegisterFilteredPools registers the previously filtered pools in the contract.
// Should be called after discovery → filtering → DB save.
// minReserveWei: wallet balance threshold — stop registration when balance drops below this to keep BNB for trading.
// Pass nil or zero to register without reserve limit.
func (s *BSCPoolSyncer) RegisterFilteredPools(ctx context.Context, minReserveWei *big.Int) (int, error) {
	s.filteredMu.Lock()
	pools := s.filteredPools
	s.filteredMu.Unlock()

	if len(pools) == 0 {
		logger.Info("[BSC] No pools to register in contract")
		return 0, nil
	}

	// Skip already-registered pools + dedup by address
	s.registeredMu.RLock()
	seen := make(map[common.Address]bool, len(pools))
	var unregistered []DiscoveredPool
	for _, p := range pools {
		if s.registered[p.Pool] || seen[p.Pool] {
			continue
		}
		seen[p.Pool] = true
		unregistered = append(unregistered, p)
	}
	s.registeredMu.RUnlock()

	if len(unregistered) == 0 {
		logger.Info("[BSC] All filtered pools already registered",
			logger.Int("total", len(pools)),
		)
		return 0, nil
	}

	logger.Info("[BSC] Registering filtered pools in contract",
		logger.Int("total_filtered", len(pools)),
		logger.Int("unregistered", len(unregistered)),
		logger.Int("already_registered", len(pools)-len(unregistered)),
	)

	registered, err := s.registerPoolsBatch(ctx, unregistered, minReserveWei)
	if err != nil {
		logger.Warn("[BSC] Pool registration partially completed",
			logger.Err(err),
			logger.Int("registered", registered),
			logger.Int("remaining", len(unregistered)-registered),
		)
	} else if registered < len(unregistered) {
		// Paused due to min reserve — not an error
		logger.Info("[BSC] Pool registration paused (min reserve reached)",
			logger.Int("registered", registered),
			logger.Int("remaining", len(unregistered)-registered),
		)
	} else {
		logger.Info("[BSC] Pool registration complete",
			logger.Int("registered", registered),
		)
	}
	return registered, err
}

// GetUnregisteredPools returns filtered pools that haven't been registered yet.
func (s *BSCPoolSyncer) GetUnregisteredPools() []DiscoveredPool {
	s.filteredMu.Lock()
	pools := s.filteredPools
	s.filteredMu.Unlock()

	s.registeredMu.RLock()
	defer s.registeredMu.RUnlock()

	var unregistered []DiscoveredPool
	for _, p := range pools {
		if !s.registered[p.Pool] {
			unregistered = append(unregistered, p)
		}
	}
	return unregistered
}

// loadRegisteredPools loads all already-registered pools from the contract.
func (s *BSCPoolSyncer) loadRegisteredPools(ctx context.Context) ([]DiscoveredPool, error) {
	// Get pool count from contract
	data, err := s.contractABI.Pack("getPoolCount")
	if err != nil {
		return nil, fmt.Errorf("pack getPoolCount: %w", err)
	}

	result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &s.contractAddr,
		Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("call getPoolCount: %w", err)
	}

	outputs, err := s.contractABI.Unpack("getPoolCount", result)
	if err != nil {
		return nil, fmt.Errorf("unpack getPoolCount: %w", err)
	}
	if len(outputs) == 0 {
		return nil, fmt.Errorf("getPoolCount returned empty")
	}

	count := outputs[0].(*big.Int).Int64()
	if count == 0 {
		return nil, nil
	}

	// Load pools using getPoolBatch for efficiency (500 per batch call)
	var pools []DiscoveredPool
	batchSize := 500
	for i := int64(0); i < count; i += int64(batchSize) {
		end := i + int64(batchSize)
		if end > count {
			end = count
		}

		// Build indices array for getPoolBatch
		indices := make([]*big.Int, 0, end-i)
		for j := i; j < end; j++ {
			indices = append(indices, big.NewInt(j))
		}

		batchData, batchErr := s.contractABI.Pack("getPoolBatch", indices)
		if batchErr == nil {
			batchResult, callErr := s.evmClient.CallContract(ctx, ethereum.CallMsg{
				To:   &s.contractAddr,
				Data: batchData,
			})
			if callErr == nil {
				batchOutputs, unpackErr := s.contractABI.Unpack("getPoolBatch", batchResult)
				if unpackErr == nil && len(batchOutputs) > 0 {
					// getPoolBatch returns PoolInfo[] tuple array
					// Fee is *big.Int because ABI uint24 → *big.Int in go-ethereum
					// json tags required — go-ethereum ABI returns structs with json tags
					if infos, ok := batchOutputs[0].([]struct {
						Pool      common.Address `json:"pool"`
						PoolType  uint8          `json:"poolType"`
						Token0    common.Address `json:"token0"`
						Token1    common.Address `json:"token1"`
						Decimals0 uint8          `json:"decimals0"`
						Decimals1 uint8          `json:"decimals1"`
						Fee       *big.Int       `json:"fee"`
						Active    bool           `json:"active"`
					}); ok {
						for _, info := range infos {
							if info.Pool == (common.Address{}) {
								continue
							}
							// keep lock held through entire check-and-use
							// to eliminate TOCTOU race between concurrent callers.
							s.registeredMu.Lock()
							if s.registered[info.Pool] {
								s.registeredMu.Unlock()
								continue
							}
							s.registered[info.Pool] = true
							s.registeredMu.Unlock()
							fee := uint32(0)
							if info.Fee != nil {
								fee = uint32(info.Fee.Uint64())
							}
							pool := DiscoveredPool{
								Pool:      info.Pool,
								PoolType:  info.PoolType,
								Token0:    info.Token0,
								Token1:    info.Token1,
								Decimals0: info.Decimals0,
								Decimals1: info.Decimals1,
								Fee:       fee,
							}
							pools = append(pools, pool)
						}
						continue // batch succeeded, skip individual loading
					}
				}
			}
		}

		// Fallback: load individually if batch fails
		for j := i; j < end; j++ {
			// BSCFlashArb uses "getPool" not "getPoolInfo"
			data, err := s.contractABI.Pack("getPool", big.NewInt(j))
			if err != nil {
				continue
			}
			result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
				To:   &s.contractAddr,
				Data: data,
			})
			if err != nil {
				continue
			}
			// getPool returns a PoolInfo tuple — ABI unpacks as a struct
			outputs, err := s.contractABI.Unpack("getPool", result)
			if err != nil || len(outputs) == 0 {
				continue
			}

			// The ABI returns a single tuple, which go-ethereum unpacks as a struct
			// Fee is *big.Int because ABI uint24 → *big.Int in go-ethereum
			type poolInfoTuple struct {
				Pool      common.Address `json:"pool"`
				PoolType  uint8          `json:"poolType"`
				Token0    common.Address `json:"token0"`
				Token1    common.Address `json:"token1"`
				Decimals0 uint8          `json:"decimals0"`
				Decimals1 uint8          `json:"decimals1"`
				Fee       *big.Int       `json:"fee"`
				Active    bool           `json:"active"`
			}

			var info poolInfoTuple
			if pi, ok := outputs[0].(struct {
				Pool      common.Address `json:"pool"`
				PoolType  uint8          `json:"poolType"`
				Token0    common.Address `json:"token0"`
				Token1    common.Address `json:"token1"`
				Decimals0 uint8          `json:"decimals0"`
				Decimals1 uint8          `json:"decimals1"`
				Fee       *big.Int       `json:"fee"`
				Active    bool           `json:"active"`
			}); ok {
				info = poolInfoTuple(pi)
			} else {
				continue // unexpected format
			}

			if info.Pool == (common.Address{}) {
				continue
			}

			// keep lock held through entire check-and-use
			s.registeredMu.Lock()
			if s.registered[info.Pool] {
				s.registeredMu.Unlock()
				continue
			}
			s.registered[info.Pool] = true
			s.registeredMu.Unlock()

			var fee uint32
			if info.Fee != nil {
				fee = uint32(info.Fee.Uint64())
			}
			pool := DiscoveredPool{
				Pool:      info.Pool,
				PoolType:  info.PoolType,
				Token0:    info.Token0,
				Token1:    info.Token1,
				Decimals0: info.Decimals0,
				Decimals1: info.Decimals1,
				Fee:       fee,
			}
			pools = append(pools, pool)
		}
	}

	return pools, nil
}

// maxV2FactoryPools limits how many pairs we scan from very large V2 factories.
// PancakeSwap V2 has 2.4M+ pools; most newer ones are scam/dead tokens.
// We scan from the BEGINNING (oldest = most established & liquid pools like CAKE/WBNB,
// USDT/WBNB, ETH/BNB) which contain the real liquidity.
const maxV2FactoryPools = 200_000

// multicallV2BatchSize — how many allPairs() calls per multicall batch.
// Each returns 32 bytes (address). 500 * 32 = 16KB response — well within limits.
const multicallV2BatchSize = 500

// multicallTokenBatchSize — how many token0()+token1() calls per multicall batch.
const multicallTokenBatchSize = 500

// discoverV2Pools discovers V2-compatible pools from a factory using Multicall3 batching.
// For large factories (>maxV2FactoryPools), scans only the newest pools.
// Uses 3-phase multicall pipeline:
//
//	Phase 1: batch allPairs(index) → get pool addresses
//	Phase 2: batch token0()+token1() → get token pairs
//	Phase 3: filter by base tokens, then batch decimals() for unknown tokens
func (s *BSCPoolSyncer) discoverV2Pools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	// Get total pairs count
	data, err := s.v2FactoryABI.Pack("allPairsLength")
	if err != nil {
		return nil, fmt.Errorf("pack allPairsLength: %w", err)
	}

	addr := factory.Address
	result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &addr,
		Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("call allPairsLength on %s: %w", factory.Name, err)
	}

	outputs, err := s.v2FactoryABI.Unpack("allPairsLength", result)
	if err != nil {
		return nil, fmt.Errorf("unpack allPairsLength: %w", err)
	}
	if len(outputs) == 0 {
		return nil, fmt.Errorf("allPairsLength returned empty for %s", factory.Name)
	}

	totalPairs := outputs[0].(*big.Int).Int64()
	logger.Info("[BSC] V2 factory pairs",
		logger.String("factory", factory.Name),
		logger.Int64("total_pairs", totalPairs),
	)

	if totalPairs == 0 {
		return nil, nil
	}

	// For large factories, scan from BOTH ENDS:
	// - Oldest pools (index 0+): CAKE/WBNB, USDT/WBNB etc. — established, most liquid
	// - Newest pools (end-N): recently created pools — actively traded, arb opportunities
	// This ensures we cover both legacy blue-chip pools AND newly-listed tokens.
	startIdx := int64(0)
	scanCount := totalPairs
	newestStartIdx := int64(0) // 0 = disabled
	newestScanCount := int64(0)

	if totalPairs > maxV2FactoryPools {
		// Scan first 150K (oldest) + last 50K (newest)
		scanCount = maxV2FactoryPools - 50_000 // 150K from start
		newestStartIdx = totalPairs - 50_000   // last 50K
		newestScanCount = int64(50_000)
		if newestStartIdx <= scanCount {
			// Factory not large enough for split — just scan from start
			scanCount = maxV2FactoryPools
			newestScanCount = 0
		}
		logger.Info("[BSC] Large factory — bidirectional scan",
			logger.String("factory", factory.Name),
			logger.Int64("total_pairs", totalPairs),
			logger.Int64("oldest_range", scanCount),
			logger.Int64("newest_from", newestStartIdx),
			logger.Int64("newest_count", newestScanCount),
		)
	}

	// Phase 1: Multicall allPairs(index) to get pool addresses
	allPairsData, err := s.v2FactoryABI.Pack("allPairs", big.NewInt(0))
	if err != nil {
		return nil, fmt.Errorf("pack allPairs template: %w", err)
	}
	// allPairsData has method selector (4 bytes) + uint256 index (32 bytes)
	selectorAllPairs := allPairsData[:4]

	// Build calls for oldest range
	totalCalls := scanCount + newestScanCount
	calls := make([]evm.Multicall3Call, 0, totalCalls)
	for i := int64(0); i < scanCount; i++ {
		idx := big.NewInt(startIdx + i)
		callData := make([]byte, 36)
		copy(callData[:4], selectorAllPairs)
		idxBytes := idx.Bytes()
		copy(callData[36-len(idxBytes):], idxBytes) // right-aligned uint256
		calls = append(calls, evm.Multicall3Call{
			Target:       addr,
			AllowFailure: true,
			CallData:     callData,
		})
	}
	// Append calls for newest range (bidirectional scan)
	for i := int64(0); i < newestScanCount; i++ {
		idx := big.NewInt(newestStartIdx + i)
		callData := make([]byte, 36)
		copy(callData[:4], selectorAllPairs)
		idxBytes := idx.Bytes()
		copy(callData[36-len(idxBytes):], idxBytes)
		calls = append(calls, evm.Multicall3Call{
			Target:       addr,
			AllowFailure: true,
			CallData:     callData,
		})
	}

	logger.Info("[BSC] Phase 1: multicall allPairs",
		logger.String("factory", factory.Name),
		logger.Int("calls", len(calls)),
		logger.Int("batch_size", multicallV2BatchSize),
	)

	phase1Results, err := s.evmClient.BatchCallContract(ctx, calls, multicallV2BatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall allPairs on %s: %w", factory.Name, err)
	}

	// Extract valid pool addresses
	type indexedAddr struct {
		addr common.Address
	}
	var pairAddrs []indexedAddr
	for i, r := range phase1Results {
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}
		pairAddr := common.BytesToAddress(r.ReturnData[12:32])
		if pairAddr == (common.Address{}) {
			continue
		}
		_ = i // index not needed after this point
		pairAddrs = append(pairAddrs, indexedAddr{addr: pairAddr})
	}

	if len(pairAddrs) == 0 {
		return nil, nil
	}

	logger.Info("[BSC] Phase 1 complete: pool addresses resolved",
		logger.String("factory", factory.Name),
		logger.Int("valid_addresses", len(pairAddrs)),
	)

	// Phase 2: Multicall token0() + token1() for each pool
	token0Data, _ := s.v2PairABI.Pack("token0")
	token1Data, _ := s.v2PairABI.Pack("token1")

	tokenCalls := make([]evm.Multicall3Call, len(pairAddrs)*2)
	for i, pa := range pairAddrs {
		tokenCalls[i*2] = evm.Multicall3Call{
			Target:       pa.addr,
			AllowFailure: true,
			CallData:     token0Data,
		}
		tokenCalls[i*2+1] = evm.Multicall3Call{
			Target:       pa.addr,
			AllowFailure: true,
			CallData:     token1Data,
		}
	}

	logger.Info("[BSC] Phase 2: multicall token0+token1",
		logger.String("factory", factory.Name),
		logger.Int("calls", len(tokenCalls)),
	)

	phase2Results, err := s.evmClient.BatchCallContract(ctx, tokenCalls, multicallTokenBatchSize)
	if err != nil {
		return nil, fmt.Errorf("multicall tokens on %s: %w", factory.Name, err)
	}

	// Build base token set for fast lookup
	baseTokenSet := make(map[common.Address]bool, len(bscPoolBaseTokens))
	for _, t := range bscPoolBaseTokens {
		baseTokenSet[t] = true
	}

	// Parse token results and early-filter by base token
	type poolCandidate struct {
		pool   common.Address
		token0 common.Address
		token1 common.Address
	}
	var candidates []poolCandidate
	uniqueTokens := make(map[common.Address]struct{})

	for i, pa := range pairAddrs {
		r0 := phase2Results[i*2]
		r1 := phase2Results[i*2+1]
		if !r0.Success || !r1.Success || len(r0.ReturnData) < 32 || len(r1.ReturnData) < 32 {
			continue
		}
		t0 := common.BytesToAddress(r0.ReturnData[12:32])
		t1 := common.BytesToAddress(r1.ReturnData[12:32])
		if t0 == (common.Address{}) || t1 == (common.Address{}) {
			continue
		}

		// Early filter: require at least 1 base token (skip junk pools)
		if !baseTokenSet[t0] && !baseTokenSet[t1] {
			continue
		}

		candidates = append(candidates, poolCandidate{pool: pa.addr, token0: t0, token1: t1})
		uniqueTokens[t0] = struct{}{}
		uniqueTokens[t1] = struct{}{}
	}

	logger.Info("[BSC] Phase 2 complete: token pairs resolved",
		logger.String("factory", factory.Name),
		logger.Int("candidates_with_base_token", len(candidates)),
		logger.Int("unique_tokens", len(uniqueTokens)),
	)

	if len(candidates) == 0 {
		return nil, nil
	}

	// Phase 3: Multicall decimals() for unknown tokens
	// First, collect tokens that need decimals lookup (not in cache/known)
	var tokensNeedDecimals []common.Address
	for tok := range uniqueTokens {
		if _, ok := knownBSCDecimals[tok]; ok {
			continue
		}
		s.decimalsCacheMu.RLock()
		_, cached := s.decimalsCache[tok]
		s.decimalsCacheMu.RUnlock()
		if cached {
			continue
		}
		tokensNeedDecimals = append(tokensNeedDecimals, tok)
	}

	if len(tokensNeedDecimals) > 0 {
		decimalsCallData, _ := s.erc20ABI.Pack("decimals")
		decCalls := make([]evm.Multicall3Call, len(tokensNeedDecimals))
		for i, tok := range tokensNeedDecimals {
			decCalls[i] = evm.Multicall3Call{
				Target:       tok,
				AllowFailure: true,
				CallData:     decimalsCallData,
			}
		}

		logger.Info("[BSC] Phase 3: multicall decimals",
			logger.String("factory", factory.Name),
			logger.Int("tokens", len(decCalls)),
		)

		decResults, decErr := s.evmClient.BatchCallContract(ctx, decCalls, multicallTokenBatchSize)
		if decErr == nil {
			s.decimalsCacheMu.Lock()
			for i, r := range decResults {
				d := uint8(18) // default
				if r.Success && len(r.ReturnData) >= 32 {
					val := new(big.Int).SetBytes(r.ReturnData)
					if val.IsUint64() && val.Uint64() <= 255 {
						d = uint8(val.Uint64())
					}
				}
				s.decimalsCache[tokensNeedDecimals[i]] = d
			}
			s.decimalsCacheMu.Unlock()
		}
	}

	// Build final pool list
	pools := make([]DiscoveredPool, 0, len(candidates))
	for _, c := range candidates {
		d0 := s.getDecimals(ctx, c.token0) // now all cached
		d1 := s.getDecimals(ctx, c.token1)

		pool := DiscoveredPool{
			Pool:      c.pool,
			PoolType:  factory.PoolType,
			Token0:    c.token0,
			Token1:    c.token1,
			Decimals0: d0,
			Decimals1: d1,
			Fee:       factory.Fee,
			Factory:   factory.Name,
		}
		pools = append(pools, pool)

		s.poolToFactoryMu.Lock()
		s.poolToFactory[c.pool] = factory.Name
		s.poolToFactoryMu.Unlock()
	}

	// Per-pair swapFee query for BiSwap/NomiSwap (HasPerPairFee factories).
	// These DEXes have per-pair swap fees (typically 1-2 bps) that differ from
	// factory default. swapFee() selector: 0x54cf2aeb.
	if factory.HasPerPairFee && len(pools) > 0 {
		swapFeeSelector := common.Hex2Bytes("54cf2aeb")
		updated := 0
		for i := range pools {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			if err := s.limiter.Wait(callCtx); err != nil {
				cancel()
				continue
			}
			out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
				To:   &pools[i].Pool,
				Data: swapFeeSelector,
			})
			cancel()
			if err != nil || len(out) < 32 {
				continue
			}
			fee := new(big.Int).SetBytes(out)
			feeU32 := uint32(fee.Uint64())
			if feeU32 > 0 && feeU32 <= 100 { // sanity: 1-100 bps range
				pools[i].Fee = feeU32
				updated++
			}
		}
		logger.Info("[BSC] Per-pair swapFee query complete",
			logger.String("factory", factory.Name),
			logger.Int("pools", len(pools)),
			logger.Int("updated", updated),
		)
	}

	logger.Info("[BSC] V2 factory discovery complete",
		logger.String("factory", factory.Name),
		logger.Int("pools_discovered", len(pools)),
		logger.Int64("scanned_from_total", totalPairs),
	)

	return pools, nil
}

// discoverV3Pools discovers V3-compatible pools by checking all token pairs across fee tiers.
// v3PoolQuery stores the parameters for a single getPool() call so we can map
// Multicall3 results back to token pairs and fee tiers.
type v3PoolQuery struct {
	Token0 common.Address
	Token1 common.Address
	Fee    uint32
}

// multicall3V3BatchSize is the maximum number of getPool() calls per Multicall3 batch.
// 500 calls fit well within BSC's block gas limit for view calls.
const multicall3V3BatchSize = 500

// discoverV3PoolsExpanded discovers V3 pools using the expanded token list from JSON config.
// Architecture:
//  1. Uses tier1+tier2 tokens (safe, no honeypot check) as the primary brute-force set
//  2. Adds tier3 tokens (mid-cap, honeypot check required) — filters unsafe tokens before query
//  3. Adds trending tokens from mempool (also honeypot-checked)
//  4. Falls back to hardcoded bscCommonTokens if JSON config unavailable
//
// Query budget: C(N,2) × feeTiers per factory.
// With 102 tokens × 4 fees = ~20,604 getPool() calls → 42 Multicall3 batches.
// At ~100ms per batch, total ~4.2s per factory (acceptable at startup).
func (s *BSCPoolSyncer) discoverV3PoolsExpanded(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	if s.v3Tokens == nil {
		// Fallback: no JSON config loaded, use hardcoded
		logger.Info("[BSC] V3 expanded: using hardcoded bscCommonTokens (no JSON config)",
			logger.String("factory", factory.Name),
			logger.Int("tokens", len(bscCommonTokens)),
		)
		return s.discoverV3Pools(ctx, factory, bscCommonTokens)
	}

	// Phase 1: tier1 + tier2 (safe tokens, no honeypot check)
	safeTokens := make([]common.Address, 0, len(s.v3Tokens.tier1)+len(s.v3Tokens.tier2))
	safeTokens = append(safeTokens, s.v3Tokens.tier1...)
	safeTokens = append(safeTokens, s.v3Tokens.tier2...)

	// Phase 2: tier3 (mid-cap) — filter through honeypot checker
	var tier3Safe []common.Address
	if s.tokenSafetyChecker != nil {
		for _, addr := range s.v3Tokens.tier3 {
			unsafe, reason := s.tokenSafetyChecker("bsc", strings.ToLower(addr.Hex()))
			if unsafe {
				logger.Debug("[BSC] V3 expanded: skipping tier3 token (unsafe)",
					logger.String("token", addr.Hex()),
					logger.String("reason", reason),
				)
				continue
			}
			tier3Safe = append(tier3Safe, addr)
		}
		logger.Info("[BSC] V3 expanded: tier3 tokens filtered",
			logger.String("factory", factory.Name),
			logger.Int("total_tier3", len(s.v3Tokens.tier3)),
			logger.Int("safe_tier3", len(tier3Safe)),
		)
	} else {
		// No honeypot checker — include all tier3 (risky but better than missing pools)
		tier3Safe = s.v3Tokens.tier3
	}

	// Phase 3: trending tokens from mempool
	var trendingSafe []common.Address
	s.trendingTokensMu.RLock()
	now := time.Now().Unix()
	for addr, lastSeen := range s.trendingTokens {
		// Only include tokens seen in the last 10 minutes
		if now-lastSeen > 600 {
			continue
		}
		trendingSafe = append(trendingSafe, addr)
	}
	s.trendingTokensMu.RUnlock()

	// Filter trending tokens through honeypot checker
	if s.tokenSafetyChecker != nil && len(trendingSafe) > 0 {
		filtered := make([]common.Address, 0, len(trendingSafe))
		for _, addr := range trendingSafe {
			unsafe, _ := s.tokenSafetyChecker("bsc", strings.ToLower(addr.Hex()))
			if !unsafe {
				filtered = append(filtered, addr)
			}
		}
		trendingSafe = filtered
	}

	// Combine all tokens, deduplicate
	allTokens := make([]common.Address, 0, len(safeTokens)+len(tier3Safe)+len(trendingSafe))
	allTokens = append(allTokens, safeTokens...)
	allTokens = append(allTokens, tier3Safe...)
	allTokens = append(allTokens, trendingSafe...)

	seen := make(map[common.Address]struct{}, len(allTokens))
	deduped := make([]common.Address, 0, len(allTokens))
	for _, a := range allTokens {
		if _, dup := seen[a]; !dup {
			seen[a] = struct{}{}
			deduped = append(deduped, a)
		}
	}

	totalQueries := len(deduped) * (len(deduped) - 1) / 2 * len(factory.FeeTiers)
	logger.Info("[BSC] V3 expanded discovery starting",
		logger.String("factory", factory.Name),
		logger.Int("safe_tokens", len(safeTokens)),
		logger.Int("tier3_safe", len(tier3Safe)),
		logger.Int("trending", len(trendingSafe)),
		logger.Int("total_unique", len(deduped)),
		logger.Int("total_queries", totalQueries),
		logger.Int("batches", (totalQueries+multicall3V3BatchSize-1)/multicall3V3BatchSize),
	)

	return s.discoverV3Pools(ctx, factory, deduped)
}

// AddTrendingToken records a token address seen in mempool swaps.
// Called from BSC mempool scanner when it sees swap activity for unknown tokens.
// Tokens added here will be included in the next V3 discovery cycle.
func (s *BSCPoolSyncer) AddTrendingToken(token common.Address) {
	// Skip tokens already in tier1/tier2 (already covered)
	if s.v3Tokens != nil {
		for _, t := range s.v3Tokens.tier1 {
			if t == token {
				return
			}
		}
		for _, t := range s.v3Tokens.tier2 {
			if t == token {
				return
			}
		}
	}

	s.trendingTokensMu.Lock()
	s.trendingTokens[token] = time.Now().Unix()
	// Cap trending tokens at 200 to prevent unbounded growth
	if len(s.trendingTokens) > 200 {
		// Evict oldest entries
		oldest := time.Now().Unix()
		var oldestAddr common.Address
		for addr, ts := range s.trendingTokens {
			if ts < oldest {
				oldest = ts
				oldestAddr = addr
			}
		}
		delete(s.trendingTokens, oldestAddr)
	}
	s.trendingTokensMu.Unlock()
}

// GetV3TokenCount returns the number of tokens used for V3 discovery.
func (s *BSCPoolSyncer) GetV3TokenCount() int {
	if s.v3Tokens != nil {
		return len(s.v3Tokens.all)
	}
	return len(bscCommonTokens)
}

func (s *BSCPoolSyncer) discoverV3Pools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	addr := factory.Address

	// Build all getPool() calls upfront for Multicall3 batching.
	// Instead of N individual eth_calls (one per token pair × fee tier),
	// batch up to 500 into a single Multicall3 aggregate3() call.
	var queries []v3PoolQuery
	var calls []evm.Multicall3Call

	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			t0, t1 := tokens[i], tokens[j]
			// Sort tokens (V3 convention: token0 < token1)
			if bytes.Compare(t0.Bytes(), t1.Bytes()) > 0 {
				t0, t1 = t1, t0
			}

			for _, fee := range factory.FeeTiers {
				data, err := s.v3FactoryABI.Pack("getPool", t0, t1, big.NewInt(int64(fee)))
				if err != nil {
					continue
				}
				queries = append(queries, v3PoolQuery{Token0: t0, Token1: t1, Fee: fee})
				calls = append(calls, evm.Multicall3Call{
					Target:       addr,
					AllowFailure: true, // don't abort batch on missing pool
					CallData:     data,
				})
			}
		}
	}

	if len(calls) == 0 {
		return nil, nil
	}

	logger.Info("[BSC] V3 discovery via Multicall3",
		logger.String("factory", factory.Name),
		logger.Int("total_queries", len(calls)),
		logger.Int("batch_size", multicall3V3BatchSize),
	)

	// Execute all getPool() calls via Multicall3 (parallel batches of 500)
	results, err := evm.Multicall3Aggregate(ctx, s.evmClient, calls, multicall3V3BatchSize)
	if err != nil {
		// Fallback: if Multicall3 fails entirely, fall back to sequential calls
		logger.Warn("[BSC] Multicall3 V3 discovery failed, falling back to sequential",
			logger.String("factory", factory.Name),
			logger.Err(err),
		)
		return s.discoverV3PoolsSequential(ctx, factory, tokens)
	}

	// Parse results — each successful call returns a pool address
	var pools []DiscoveredPool
	for i, res := range results {
		if !res.Success || len(res.ReturnData) < 32 {
			continue
		}
		outputs, unpackErr := s.v3FactoryABI.Unpack("getPool", res.ReturnData)
		if unpackErr != nil || len(outputs) == 0 {
			continue
		}
		poolAddr, ok := outputs[0].(common.Address)
		if !ok || poolAddr == (common.Address{}) {
			continue
		}

		q := queries[i]
		d0 := s.getDecimals(ctx, q.Token0)
		d1 := s.getDecimals(ctx, q.Token1)

		pool := DiscoveredPool{
			Pool:      poolAddr,
			PoolType:  factory.PoolType,
			Token0:    q.Token0,
			Token1:    q.Token1,
			Decimals0: d0,
			Decimals1: d1,
			Fee:       q.Fee,
			Factory:   factory.Name,
		}
		pools = append(pools, pool)

		s.poolToFactoryMu.Lock()
		s.poolToFactory[poolAddr] = factory.Name
		s.poolToFactoryMu.Unlock()
	}

	logger.Info("[BSC] V3 factory pools discovered via Multicall3",
		logger.String("factory", factory.Name),
		logger.Int("count", len(pools)),
		logger.Int("queries", len(calls)),
	)

	return pools, nil
}

// discoverV3PoolsSequential is the fallback for V3 discovery when Multicall3 is unavailable.
// Makes individual eth_calls for each (tokenA, tokenB, fee) combination.
func (s *BSCPoolSyncer) discoverV3PoolsSequential(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	var pools []DiscoveredPool
	addr := factory.Address

	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			t0, t1 := tokens[i], tokens[j]
			if bytes.Compare(t0.Bytes(), t1.Bytes()) > 0 {
				t0, t1 = t1, t0
			}

			for _, fee := range factory.FeeTiers {
				if err := s.limiter.Wait(ctx); err != nil {
					return pools, err
				}

				data, err := s.v3FactoryABI.Pack("getPool", t0, t1, big.NewInt(int64(fee)))
				if err != nil {
					continue
				}
				result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
					To:   &addr,
					Data: data,
				})
				if err != nil {
					continue
				}
				outputs, err := s.v3FactoryABI.Unpack("getPool", result)
				if err != nil || len(outputs) == 0 {
					continue
				}
				poolAddr := outputs[0].(common.Address)
				if poolAddr == (common.Address{}) {
					continue
				}

				d0 := s.getDecimals(ctx, t0)
				d1 := s.getDecimals(ctx, t1)

				pool := DiscoveredPool{
					Pool:      poolAddr,
					PoolType:  factory.PoolType,
					Token0:    t0,
					Token1:    t1,
					Decimals0: d0,
					Decimals1: d1,
					Fee:       fee,
					Factory:   factory.Name,
				}
				pools = append(pools, pool)

				s.poolToFactoryMu.Lock()
				s.poolToFactory[poolAddr] = factory.Name
				s.poolToFactoryMu.Unlock()
			}
		}
	}

	logger.Info("[BSC] V3 factory pools discovered (sequential fallback)",
		logger.String("factory", factory.Name),
		logger.Int("count", len(pools)),
	)

	return pools, nil
}

// discoverSolidlyPools discovers Solidly-style pools (Thena V1) using allPoolsLength/allPools.
// Uses 3-phase Multicall3 pipeline instead of individual RPC calls:
//
//	Phase 1: batch allPools(i) → get pool addresses
//	Phase 2: batch token0() + token1() + stable() + fee() → get pool metadata
//	Phase 3: batch decimals() for unknown tokens
func (s *BSCPoolSyncer) discoverSolidlyPools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	addr := factory.Address

	// Try allPoolsLength first, then allPairsLength as fallback
	data, err := s.solidlyFactoryABI.Pack("allPoolsLength")
	if err != nil {
		return nil, fmt.Errorf("pack allPoolsLength: %w", err)
	}

	result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &addr,
		Data: data,
	})
	if err != nil {
		// Fallback to allPairsLength (Thena V1 uses allPairs not allPools)
		logger.Info("[BSC] Solidly allPoolsLength failed, falling back to V2 discovery with stable+fee enrichment",
			logger.String("factory", factory.Name),
			logger.Err(err),
		)
		pools, v2Err := s.discoverV2Pools(ctx, factory)
		if v2Err != nil {
			return nil, v2Err
		}
		s.enrichSolidlyMetadata(ctx, pools)
		return pools, nil
	}

	outputs, err := s.solidlyFactoryABI.Unpack("allPoolsLength", result)
	if err != nil || len(outputs) == 0 {
		logger.Info("[BSC] Solidly allPoolsLength unpack failed, falling back to V2 discovery with stable+fee enrichment",
			logger.String("factory", factory.Name),
		)
		pools, v2Err := s.discoverV2Pools(ctx, factory)
		if v2Err != nil {
			return nil, v2Err
		}
		s.enrichSolidlyMetadata(ctx, pools)
		return pools, nil
	}

	totalPools := outputs[0].(*big.Int).Int64()
	logger.Info("[BSC] Solidly factory pools",
		logger.String("factory", factory.Name),
		logger.Int64("total_pools", totalPools),
	)

	if totalPools == 0 {
		return nil, nil
	}

	// Phase 1: Multicall allPools(index) to get pool addresses
	allPoolsData, err := s.solidlyFactoryABI.Pack("allPools", big.NewInt(0))
	if err != nil {
		return nil, fmt.Errorf("pack allPools template: %w", err)
	}
	selectorAllPools := allPoolsData[:4]

	phase1Calls := make([]evm.Multicall3Call, totalPools)
	for i := int64(0); i < totalPools; i++ {
		idx := big.NewInt(i)
		callData := make([]byte, 36)
		copy(callData[:4], selectorAllPools)
		idxBytes := idx.Bytes()
		copy(callData[36-len(idxBytes):], idxBytes) // right-aligned uint256
		phase1Calls[i] = evm.Multicall3Call{
			Target:       addr,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	logger.Info("[BSC] Solidly Phase 1: multicall allPools(i)",
		logger.String("factory", factory.Name),
		logger.Int("calls", len(phase1Calls)),
	)

	phase1Results, err := s.evmClient.BatchCallContract(ctx, phase1Calls, multicallV2BatchSize)
	if err != nil {
		return nil, fmt.Errorf("solidly multicall allPools on %s: %w", factory.Name, err)
	}

	// Parse pool addresses
	var poolAddrs []common.Address
	for _, r := range phase1Results {
		if !r.Success || len(r.ReturnData) < 32 {
			continue
		}
		poolAddr := common.BytesToAddress(r.ReturnData[12:32])
		if poolAddr == (common.Address{}) {
			continue
		}
		poolAddrs = append(poolAddrs, poolAddr)
	}

	if len(poolAddrs) == 0 {
		return nil, nil
	}

	logger.Info("[BSC] Solidly Phase 1 complete: pool addresses resolved",
		logger.String("factory", factory.Name),
		logger.Int("valid_pools", len(poolAddrs)),
	)

	// Phase 2: Multicall token0() + token1() + stable() + fee() for each pool
	// 4 calls per pool: token0, token1, stable, fee
	token0Data, _ := s.v2PairABI.Pack("token0")
	token1Data, _ := s.v2PairABI.Pack("token1")
	stableSelector := common.Hex2Bytes("22be3de1") // stable() — correct selector
	feeSelector := common.Hex2Bytes("ddca3f43")    // fee()

	phase2Calls := make([]evm.Multicall3Call, len(poolAddrs)*4)
	for i, pa := range poolAddrs {
		phase2Calls[i*4] = evm.Multicall3Call{
			Target:       pa,
			AllowFailure: true,
			CallData:     token0Data,
		}
		phase2Calls[i*4+1] = evm.Multicall3Call{
			Target:       pa,
			AllowFailure: true,
			CallData:     token1Data,
		}
		stableCallData := make([]byte, 4)
		copy(stableCallData, stableSelector)
		phase2Calls[i*4+2] = evm.Multicall3Call{
			Target:       pa,
			AllowFailure: true,
			CallData:     stableCallData,
		}
		feeCallData := make([]byte, 4)
		copy(feeCallData, feeSelector)
		phase2Calls[i*4+3] = evm.Multicall3Call{
			Target:       pa,
			AllowFailure: true,
			CallData:     feeCallData,
		}
	}

	logger.Info("[BSC] Solidly Phase 2: multicall token0+token1+stable+fee",
		logger.String("factory", factory.Name),
		logger.Int("calls", len(phase2Calls)),
	)

	phase2Results, err := s.evmClient.BatchCallContract(ctx, phase2Calls, multicallTokenBatchSize)
	if err != nil {
		return nil, fmt.Errorf("solidly multicall metadata on %s: %w", factory.Name, err)
	}

	// Build base token set for fast lookup
	baseTokenSet := make(map[common.Address]bool, len(bscPoolBaseTokens))
	for _, t := range bscPoolBaseTokens {
		baseTokenSet[t] = true
	}

	// Parse metadata and filter by base token
	type solidlyCandidate struct {
		pool   common.Address
		token0 common.Address
		token1 common.Address
		stable bool
		fee    uint32
	}
	var candidates []solidlyCandidate
	uniqueTokens := make(map[common.Address]struct{})

	for i, pa := range poolAddrs {
		r0 := phase2Results[i*4]
		r1 := phase2Results[i*4+1]
		rStable := phase2Results[i*4+2]
		rFee := phase2Results[i*4+3]

		// token0/token1 are required
		if !r0.Success || !r1.Success || len(r0.ReturnData) < 32 || len(r1.ReturnData) < 32 {
			continue
		}
		t0 := common.BytesToAddress(r0.ReturnData[12:32])
		t1 := common.BytesToAddress(r1.ReturnData[12:32])
		if t0 == (common.Address{}) || t1 == (common.Address{}) {
			continue
		}

		// Early filter: require at least 1 base token
		if !baseTokenSet[t0] && !baseTokenSet[t1] {
			continue
		}

		// Parse stable flag (default: false if call fails)
		isStable := false
		if rStable.Success && len(rStable.ReturnData) >= 32 {
			if new(big.Int).SetBytes(rStable.ReturnData).Sign() != 0 {
				isStable = true
			}
		}

		// Parse fee (default: factory.Fee if call fails)
		poolFee := factory.Fee
		if rFee.Success && len(rFee.ReturnData) >= 32 {
			fee := new(big.Int).SetBytes(rFee.ReturnData)
			feeU32 := uint32(fee.Uint64())
			if feeU32 > 0 && feeU32 <= 100000 {
				poolFee = feeU32
			}
		}

		candidates = append(candidates, solidlyCandidate{
			pool:   pa,
			token0: t0,
			token1: t1,
			stable: isStable,
			fee:    poolFee,
		})
		uniqueTokens[t0] = struct{}{}
		uniqueTokens[t1] = struct{}{}
	}

	logger.Info("[BSC] Solidly Phase 2 complete: metadata resolved",
		logger.String("factory", factory.Name),
		logger.Int("candidates_with_base_token", len(candidates)),
		logger.Int("unique_tokens", len(uniqueTokens)),
	)

	if len(candidates) == 0 {
		return nil, nil
	}

	// Phase 3: Multicall decimals() for unknown tokens
	// Collect tokens that need decimals lookup (not in cache or known)
	var tokensNeedDecimals []common.Address
	for tok := range uniqueTokens {
		if _, ok := knownBSCDecimals[tok]; ok {
			continue
		}
		s.decimalsCacheMu.RLock()
		_, cached := s.decimalsCache[tok]
		s.decimalsCacheMu.RUnlock()
		if cached {
			continue
		}
		tokensNeedDecimals = append(tokensNeedDecimals, tok)
	}

	if len(tokensNeedDecimals) > 0 {
		decimalsData, _ := s.erc20ABI.Pack("decimals")
		decCalls := make([]evm.Multicall3Call, len(tokensNeedDecimals))
		for i, tok := range tokensNeedDecimals {
			decCalls[i] = evm.Multicall3Call{
				Target:       tok,
				AllowFailure: true,
				CallData:     decimalsData,
			}
		}

		logger.Info("[BSC] Solidly Phase 3: multicall decimals()",
			logger.String("factory", factory.Name),
			logger.Int("tokens", len(decCalls)),
		)

		decResults, decErr := s.evmClient.BatchCallContract(ctx, decCalls, multicallTokenBatchSize)
		if decErr == nil {
			s.decimalsCacheMu.Lock()
			for i, tok := range tokensNeedDecimals {
				d := uint8(18) // default
				if i < len(decResults) && decResults[i].Success && len(decResults[i].ReturnData) >= 32 {
					val := new(big.Int).SetBytes(decResults[i].ReturnData)
					if val.Uint64() <= 255 {
						d = uint8(val.Uint64())
					}
				}
				s.decimalsCache[tok] = d
			}
			s.decimalsCacheMu.Unlock()
		} else {
			logger.Warn("[BSC] Solidly Phase 3: decimals multicall failed, using defaults",
				logger.String("factory", factory.Name),
				logger.Err(decErr),
			)
		}
	}

	// Build final pool list
	pools := make([]DiscoveredPool, 0, len(candidates))
	for _, c := range candidates {
		d0 := s.getDecimalsCached(c.token0)
		d1 := s.getDecimalsCached(c.token1)

		pool := DiscoveredPool{
			Pool:      c.pool,
			PoolType:  factory.PoolType,
			Token0:    c.token0,
			Token1:    c.token1,
			Decimals0: d0,
			Decimals1: d1,
			Fee:       c.fee,
			Factory:   factory.Name,
			Stable:    c.stable,
		}
		pools = append(pools, pool)

		s.poolToFactoryMu.Lock()
		s.poolToFactory[c.pool] = factory.Name
		s.poolToFactoryMu.Unlock()
	}

	logger.Info("[BSC] Solidly discovery complete via Multicall3",
		logger.String("factory", factory.Name),
		logger.Int("pools", len(pools)),
	)

	return pools, nil
}

// discoverDODOPools discovers DODO V2 pools (DPP, DSP) by querying getDODOPoolBidirection
// for all pairs of common tokens. ()
func (s *BSCPoolSyncer) discoverDODOPools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	var pools []DiscoveredPool
	addr := factory.Address
	seen := make(map[common.Address]bool)

	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			if err := s.limiter.Wait(ctx); err != nil {
				return pools, err
			}

			data, err := s.dodoFactoryABI.Pack("getDODOPoolBidirection", tokens[i], tokens[j])
			if err != nil {
				continue
			}
			result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
				To:   &addr,
				Data: data,
			})
			if err != nil {
				continue
			}
			outputs, err := s.dodoFactoryABI.Unpack("getDODOPoolBidirection", result)
			if err != nil || len(outputs) < 2 {
				continue
			}

			// getDODOPoolBidirection returns (address[] baseToken0Pool, address[] baseToken1Pool)
			addrs0, ok0 := outputs[0].([]common.Address)
			addrs1, ok1 := outputs[1].([]common.Address)
			if !ok0 || !ok1 {
				continue
			}

			allAddrs := append(addrs0, addrs1...)
			for _, poolAddr := range allAddrs {
				if poolAddr == (common.Address{}) || seen[poolAddr] {
					continue
				}
				seen[poolAddr] = true

				// Read base/quote tokens from DODO pool
				t0, t1, err := s.getDODOPoolTokens(ctx, poolAddr)
				if err != nil {
					continue
				}

				d0 := s.getDecimals(ctx, t0)
				d1 := s.getDecimals(ctx, t1)

				// Read actual LP fee from DODO pool contract instead of hardcoded 0.
				// _LP_FEE_RATE_ returns fee in 1e18 units (e.g., 3e15 = 0.3% = 30 bps).
				var poolFee uint32
				if feeData, feeErr := s.dodoPoolABI.Pack("_LP_FEE_RATE_"); feeErr == nil {
					if feeResult, feeErr := s.evmClient.CallContract(ctx, ethereum.CallMsg{
						To: &poolAddr, Data: feeData,
					}); feeErr == nil {
						if feeOutputs, feeErr := s.dodoPoolABI.Unpack("_LP_FEE_RATE_", feeResult); feeErr == nil && len(feeOutputs) > 0 {
							if feeRate, ok := feeOutputs[0].(*big.Int); ok && feeRate.Sign() > 0 {
								// Convert from 1e18 to bps: bps = rate * 10000 / 1e18
								bps := new(big.Int).Mul(feeRate, big.NewInt(10000))
								bps.Div(bps, new(big.Int).SetUint64(1e18))
								poolFee = uint32(bps.Uint64())
							}
						}
					}
				}

				pool := DiscoveredPool{
					Pool:      poolAddr,
					PoolType:  factory.PoolType,
					Token0:    t0,
					Token1:    t1,
					Decimals0: d0,
					Decimals1: d1,
					Fee:       poolFee,
					Factory:   factory.Name,
				}
				pools = append(pools, pool)

				s.poolToFactoryMu.Lock()
				s.poolToFactory[poolAddr] = factory.Name
				s.poolToFactoryMu.Unlock()
			}
		}
	}

	logger.Info("[BSC] DODO factory pools discovered",
		logger.String("factory", factory.Name),
		logger.Int("count", len(pools)),
	)

	return pools, nil
}

// getDODOPoolTokens reads _BASE_TOKEN_ and _QUOTE_TOKEN_ from a DODO V2 pool contract.
func (s *BSCPoolSyncer) getDODOPoolTokens(ctx context.Context, pool common.Address) (common.Address, common.Address, error) {
	data0, err := s.dodoPoolABI.Pack("_BASE_TOKEN_")
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	result0, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pool,
		Data: data0,
	})
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	out0, err := s.dodoPoolABI.Unpack("_BASE_TOKEN_", result0)
	if err != nil || len(out0) == 0 {
		return common.Address{}, common.Address{}, fmt.Errorf("unpack _BASE_TOKEN_: %w", err)
	}

	data1, err := s.dodoPoolABI.Pack("_QUOTE_TOKEN_")
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	result1, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pool,
		Data: data1,
	})
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	out1, err := s.dodoPoolABI.Unpack("_QUOTE_TOKEN_", result1)
	if err != nil || len(out1) == 0 {
		return common.Address{}, common.Address{}, fmt.Errorf("unpack _QUOTE_TOKEN_: %w", err)
	}

	return out0[0].(common.Address), out1[0].(common.Address), nil
}

// getV2PairTokens reads token0() and token1() from a V2-style pair contract.
func (s *BSCPoolSyncer) getV2PairTokens(ctx context.Context, pair common.Address) (common.Address, common.Address, error) {
	data0, err := s.v2PairABI.Pack("token0")
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	result0, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pair,
		Data: data0,
	})
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	out0, err := s.v2PairABI.Unpack("token0", result0)
	if err != nil || len(out0) == 0 {
		return common.Address{}, common.Address{}, fmt.Errorf("unpack token0: %w", err)
	}

	data1, err := s.v2PairABI.Pack("token1")
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	result1, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pair,
		Data: data1,
	})
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	out1, err := s.v2PairABI.Unpack("token1", result1)
	if err != nil || len(out1) == 0 {
		return common.Address{}, common.Address{}, fmt.Errorf("unpack token1: %w", err)
	}

	return out0[0].(common.Address), out1[0].(common.Address), nil
}

// getDecimals returns token decimals, using cache first, then RPC.
func (s *BSCPoolSyncer) getDecimals(ctx context.Context, token common.Address) uint8 {
	// Check known decimals first
	if d, ok := knownBSCDecimals[token]; ok {
		return d
	}

	// Check cache
	s.decimalsCacheMu.RLock()
	if d, ok := s.decimalsCache[token]; ok {
		s.decimalsCacheMu.RUnlock()
		return d
	}
	s.decimalsCacheMu.RUnlock()

	// Query RPC
	data, err := s.erc20ABI.Pack("decimals")
	if err != nil {
		return 18 // default
	}
	result, err := s.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &token,
		Data: data,
	})
	if err != nil || len(result) == 0 {
		return 18
	}
	outputs, err := s.erc20ABI.Unpack("decimals", result)
	if err != nil || len(outputs) == 0 {
		return 18
	}

	var d uint8
	switch v := outputs[0].(type) {
	case uint8:
		d = v
	case *big.Int:
		d = uint8(v.Uint64())
	default:
		d = 18
	}

	s.decimalsCacheMu.Lock()
	s.decimalsCache[token] = d
	s.decimalsCacheMu.Unlock()

	return d
}

// getDecimalsCached returns token decimals from cache or known list only (no RPC).
// Used after Phase 3 multicall has already populated the cache.
func (s *BSCPoolSyncer) getDecimalsCached(token common.Address) uint8 {
	if d, ok := knownBSCDecimals[token]; ok {
		return d
	}
	s.decimalsCacheMu.RLock()
	d, ok := s.decimalsCache[token]
	s.decimalsCacheMu.RUnlock()
	if ok {
		return d
	}
	return 18 // default if somehow not in cache
}

// getV2PairSwapFee queries swapFee() on BiSwap/NomiSwap V2 pair contracts.
// These DEXes store per-pair swap fees (typically 1-2 bps = 0.01-0.02%).
// Returns 0 if the query fails or the pool doesn't support swapFee().
func (s *BSCPoolSyncer) getV2PairSwapFee(ctx context.Context, poolAddr common.Address) uint32 {
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return 0
	}

	// swapFee() selector: 0x54cf2aeb
	callData := common.Hex2Bytes("54cf2aeb")
	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: callData,
	})
	if err != nil || len(out) < 32 {
		return 0
	}

	fee := new(big.Int).SetBytes(out)
	feeU32 := uint32(fee.Uint64())
	if feeU32 > 100 { // sanity: >1% is invalid for BiSwap/NomiSwap
		return 0
	}
	return feeU32
}

// getSolidlyPoolFee queries ISolidlyPair(pool).fee() to get the actual fee in bps.
// Falls back to defaultFee if the query fails. Also works for IUniswapV3Pool.fee()
// since both use the same selector (0xddca3f43).
func (s *BSCPoolSyncer) getSolidlyPoolFee(ctx context.Context, poolAddr common.Address, defaultFee uint32) uint32 {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return defaultFee
	}

	// ABI for fee(): function fee() external view returns (uint256)
	// Method ID: 0xddca3f43
	callData := common.Hex2Bytes("ddca3f43")
	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: callData,
	})
	if err != nil || len(out) < 32 {
		return defaultFee
	}

	fee := new(big.Int).SetBytes(out)
	feeU32 := uint32(fee.Uint64())
	if feeU32 == 0 || feeU32 > 100000 { // sanity: 0 or >10% → use default
		return defaultFee
	}
	return feeU32
}

// getSolidlyPoolStable queries the stable() flag from a Solidly pair contract.
// Returns true for stable pools (x³y+y³x=k), false for volatile (xy=k).
func (s *BSCPoolSyncer) getSolidlyPoolStable(ctx context.Context, poolAddr common.Address) bool {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return false
	}

	// ABI for stable(): function stable() external view returns (bool)
	// Method ID: 0x22be3de1
	callData := common.Hex2Bytes("22be3de1")
	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: callData,
	})
	if err != nil || len(out) < 32 {
		return false
	}

	return new(big.Int).SetBytes(out).Sign() != 0
}

// enrichSolidlyMetadata batch-queries .stable() and .fee() for Solidly pools discovered
// via the V2 fallback path (which doesn't query these Solidly-specific fields).
// Uses Multicall3 for efficiency — 2 calls per pool batched into multicall chunks.
func (s *BSCPoolSyncer) enrichSolidlyMetadata(ctx context.Context, pools []DiscoveredPool) {
	if len(pools) == 0 {
		return
	}

	// Build multicall: stable() + fee() for each pool
	stableSelector := common.Hex2Bytes("22be3de1") // stable() — correct selector
	feeSelector := common.Hex2Bytes("ddca3f43")    // fee()

	calls := make([]evm.Multicall3Call, len(pools)*2)
	for i, p := range pools {
		stableCallData := make([]byte, 4)
		copy(stableCallData, stableSelector)
		feeCallData := make([]byte, 4)
		copy(feeCallData, feeSelector)

		calls[i*2] = evm.Multicall3Call{
			Target:       p.Pool,
			AllowFailure: true,
			CallData:     stableCallData,
		}
		calls[i*2+1] = evm.Multicall3Call{
			Target:       p.Pool,
			AllowFailure: true,
			CallData:     feeCallData,
		}
	}

	results, err := s.evmClient.BatchCallContract(ctx, calls, multicallV2BatchSize)
	if err != nil {
		logger.Warn("[BSC] enrichSolidlyMetadata multicall failed, falling back to individual queries",
			logger.Int("pools", len(pools)),
			logger.Err(err),
		)
		// Fallback: individual queries (slow but correct)
		for i, p := range pools {
			pools[i].Stable = s.getSolidlyPoolStable(ctx, p.Pool)
			pools[i].Fee = s.getSolidlyPoolFee(ctx, p.Pool, pools[i].Fee)
		}
		return
	}

	stableCount := 0
	for i := range pools {
		// Parse stable() result
		stableIdx := i * 2
		if stableIdx < len(results) && results[stableIdx].Success && len(results[stableIdx].ReturnData) >= 32 {
			if new(big.Int).SetBytes(results[stableIdx].ReturnData).Sign() != 0 {
				pools[i].Stable = true
				stableCount++
			}
		}

		// Parse fee() result
		feeIdx := i*2 + 1
		if feeIdx < len(results) && results[feeIdx].Success && len(results[feeIdx].ReturnData) >= 32 {
			fee := new(big.Int).SetBytes(results[feeIdx].ReturnData)
			feeU32 := uint32(fee.Uint64())
			if feeU32 > 0 && feeU32 <= 100000 {
				pools[i].Fee = feeU32
			}
		}
	}

	logger.Info("[BSC] Solidly metadata enrichment complete",
		logger.Int("total_pools", len(pools)),
		logger.Int("stable_pools", stableCount),
		logger.Int("volatile_pools", len(pools)-stableCount),
	)
}

// enrichV3Fees batch-queries fee() for V3 pools using Multicall3.
// DB fee_bps is unreliable for V3 pools — e.g., WBNB-USDT/100 stored as 10000 instead of 100.
// This corrects all V3 pool fees to match on-chain values.
func (s *BSCPoolSyncer) enrichV3Fees(ctx context.Context, pools []DiscoveredPool) {
	// Collect indices of V3 pools
	var v3Indices []int
	for i, p := range pools {
		if p.PoolType == 1 {
			v3Indices = append(v3Indices, i)
		}
	}
	if len(v3Indices) == 0 {
		return
	}

	// Build multicall: fee() for each V3 pool
	feeSelector := common.Hex2Bytes("ddca3f43") // fee()
	calls := make([]evm.Multicall3Call, len(v3Indices))
	for ci, pi := range v3Indices {
		callData := make([]byte, 4)
		copy(callData, feeSelector)
		calls[ci] = evm.Multicall3Call{
			Target:       pools[pi].Pool,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	results, err := s.evmClient.BatchCallContract(ctx, calls, multicallV2BatchSize)
	if err != nil {
		logger.Warn("[BSC] enrichV3Fees multicall failed, using DB fees as-is",
			logger.Int("v3_pools", len(v3Indices)),
			logger.Err(err),
		)
		return
	}

	corrected := 0
	for ci, pi := range v3Indices {
		if ci < len(results) && results[ci].Success && len(results[ci].ReturnData) >= 32 {
			fee := new(big.Int).SetBytes(results[ci].ReturnData)
			feeU32 := uint32(fee.Uint64())
			if feeU32 > 0 && feeU32 <= 100000 && feeU32 != pools[pi].Fee {
				corrected++
				pools[pi].Fee = feeU32
			}
		}
	}

	logger.Info("[BSC] V3 fee enrichment complete",
		logger.Int("v3_pools", len(v3Indices)),
		logger.Int("fees_corrected", corrected),
	)
}

// registerPoolsBatch is a no-op for BSCFlashArbDirect — no pool registry needed.
// Pool addresses are passed directly in calldata via DirectSwapStep.
// Still marks pools as registered so GetUnregisteredPools() returns empty and
// bscBackgroundRegistration exits its 60-second loop.
func (s *BSCPoolSyncer) registerPoolsBatch(_ context.Context, pools []DiscoveredPool, _ *big.Int) (int, error) {
	// Mark all as registered so the background loop terminates
	s.registeredMu.Lock()
	for _, p := range pools {
		s.registered[p.Pool] = true
	}
	s.registeredMu.Unlock()

	logger.Info("[BSC] Pool registration skipped — BSCFlashArbDirect needs no registry",
		logger.Int("pools_marked", len(pools)),
	)
	return len(pools), nil
}

// registerPoolsBatchLegacy was the original batch registration for BSCFlashArb (with registry).
// Kept for reference but unused with BSCFlashArbDirect.
func (s *BSCPoolSyncer) registerPoolsBatchLegacy(ctx context.Context, pools []DiscoveredPool, minReserveWei *big.Int) (int, error) {
	registered := 0
	batchSize := s.batchSize

	for i := 0; i < len(pools); i += batchSize {
		if minReserveWei != nil && minReserveWei.Sign() > 0 && s.wallet != nil {
			balance, balErr := s.evmClient.GetBalance(ctx, s.wallet.Address())
			if balErr == nil && balance.Cmp(minReserveWei) < 0 {
				reserveBNB := new(big.Float).Quo(new(big.Float).SetInt(minReserveWei), new(big.Float).SetInt(big.NewInt(1e18)))
				balBNB := new(big.Float).Quo(new(big.Float).SetInt(balance), new(big.Float).SetInt(big.NewInt(1e18)))
				logger.Info("[BSC] Balance below min reserve — pausing registration, starting executor",
					logger.String("balance_bnb", balBNB.Text('f', 6)),
					logger.String("min_reserve_bnb", reserveBNB.Text('f', 6)),
					logger.Int("registered_so_far", registered),
					logger.Int("remaining", len(pools)-i),
				)
				return registered, nil // not an error — just paused
			}
		}

		end := i + batchSize
		if end > len(pools) {
			end = len(pools)
		}
		batch := pools[i:end]

		// Build PoolInfo struct array for registerPoolBatch
		infos := make([]BSCPoolInfoInput, len(batch))
		for j, p := range batch {
			infos[j] = BSCPoolInfoInput{
				Pool:      p.Pool,
				PoolType:  p.PoolType,
				Token0:    p.Token0,
				Token1:    p.Token1,
				Decimals0: p.Decimals0,
				Decimals1: p.Decimals1,
				Fee:       new(big.Int).SetUint64(uint64(p.Fee)),
				Active:    true,
			}
		}

		data, err := s.contractABI.Pack("registerPoolBatch", infos)
		if err != nil {
			logger.Warn("[BSC] Failed to pack registerPoolBatch",
				logger.Err(err),
				logger.Int("batch_size", len(batch)),
			)
			// Fallback: register individually
			for _, p := range batch {
				info := BSCPoolInfoInput{
					Pool:      p.Pool,
					PoolType:  p.PoolType,
					Token0:    p.Token0,
					Token1:    p.Token1,
					Decimals0: p.Decimals0,
					Decimals1: p.Decimals1,
					Fee:       new(big.Int).SetUint64(uint64(p.Fee)),
					Active:    true,
				}
				singleData, sErr := s.contractABI.Pack("registerPool", info)
				if sErr != nil {
					continue
				}
				tx, sErr := s.buildAndSendTx(ctx, singleData)
				if sErr != nil {
					logger.Warn("[BSC] Failed to register pool individually",
						logger.Err(sErr),
						logger.String("pool", p.Pool.Hex()),
					)
					continue
				}
				// verify TX receipt before marking as registered
				receipt, rErr := s.waitForReceipt(ctx, tx.Hash())
				if rErr != nil {
					logger.Warn("[BSC] Receipt failed for individual pool registration",
						logger.Err(rErr),
						logger.String("pool", p.Pool.Hex()),
					)
					continue
				}
				if receipt.Status != types.ReceiptStatusSuccessful {
					logger.Warn("[BSC] Pool registration TX reverted",
						logger.String("pool", p.Pool.Hex()),
						logger.String("tx", tx.Hash().Hex()),
					)
					continue
				}
				registered++
				s.registeredMu.Lock()
				s.registered[p.Pool] = true
				s.registeredMu.Unlock()
			}
			continue
		}

		// Build and send batch transaction
		tx, err := s.buildAndSendTx(ctx, data)
		if err != nil {
			logger.Warn("[BSC] Failed to register pool batch",
				logger.Err(err),
				logger.Int("batch_size", len(batch)),
			)
			// Early exit on insufficient funds — no point retrying remaining batches
			if strings.Contains(err.Error(), "insufficient funds") {
				logger.Warn("[BSC] Insufficient BNB for gas — stopping registration",
					logger.Int("registered_so_far", registered),
					logger.Int("total_pools", len(pools)),
				)
				return registered, fmt.Errorf("insufficient funds for gas after %d pools: %w", registered, err)
			}
			continue
		}

		// verify TX receipt before marking batch as registered
		receipt, rErr := s.waitForReceipt(ctx, tx.Hash())
		if rErr != nil {
			logger.Warn("[BSC] Receipt failed for batch registration",
				logger.Err(rErr),
				logger.String("tx", tx.Hash().Hex()),
				logger.Int("batch_size", len(batch)),
			)
			continue
		}
		if receipt.Status != types.ReceiptStatusSuccessful {
			logger.Warn("[BSC] Batch registration TX reverted",
				logger.String("tx", tx.Hash().Hex()),
				logger.Int("batch_size", len(batch)),
				logger.Uint64("gas_used", receipt.GasUsed),
			)
			continue
		}

		registered += len(batch)

		s.registeredMu.Lock()
		for _, p := range batch {
			s.registered[p.Pool] = true
		}
		s.registeredMu.Unlock()

		logger.Info("[BSC] Batch registered pools",
			logger.Int("count", len(batch)),
			logger.Int("total", registered),
			logger.String("tx", tx.Hash().Hex()),
		)
	}

	return registered, nil
}

// waitForReceipt waits for a transaction receipt with timeout and verifies success. ()
func (s *BSCPoolSyncer) waitForReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error) {
	const pollInterval = 500 * time.Millisecond // BSC Fermi ~0.45s blocks
	const maxWait = 30 * time.Second
	const maxConsecutiveErrors = 5

	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var consecutiveErrors int

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("receipt timeout for BSC tx %s", txHash.Hex())
		case <-ticker.C:
			receiptCtx, receiptCancel := context.WithTimeout(ctx, 5*time.Second)
			receipt, err := s.evmClient.GetTransactionReceipt(receiptCtx, txHash.Hex())
			receiptCancel()
			if err != nil {
				if strings.Contains(err.Error(), "not found") {
					consecutiveErrors = 0
					continue // not mined yet
				}
				consecutiveErrors++
				if consecutiveErrors >= maxConsecutiveErrors {
					return nil, fmt.Errorf("receipt polling failed after %d errors for tx %s: %w",
						consecutiveErrors, txHash.Hex(), err)
				}
				continue
			}
			if receipt == nil {
				continue
			}
			return receipt, nil
		}
	}
}

// buildAndSendTx builds, signs, and sends a transaction to the contract.
func (s *BSCPoolSyncer) buildAndSendTx(ctx context.Context, data []byte) (*types.Transaction, error) {
	if s.wallet == nil {
		return nil, fmt.Errorf("wallet not set for BSC pool syncer")
	}

	gasPrice, err := s.evmClient.GetGasPrice(ctx)
	if err != nil {
		return nil, fmt.Errorf("get gas price: %w", err)
	}

	nonce, err := s.evmClient.GetPendingNonce(ctx, s.wallet.Address())
	if err != nil {
		return nil, fmt.Errorf("get nonce: %w", err)
	}

	gasLimit, err := s.evmClient.EstimateGas(ctx, ethereum.CallMsg{
		From: s.wallet.Address(),
		To:   &s.contractAddr,
		Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("estimate gas: %w", err)
	}

	tx := types.NewTransaction(
		nonce,
		s.contractAddr,
		big.NewInt(0),
		gasLimit,
		gasPrice,
		data,
	)

	signedTx, err := s.wallet.SignTransaction(tx)
	if err != nil {
		return nil, fmt.Errorf("sign tx: %w", err)
	}

	if _, err := s.evmClient.SendTransaction(ctx, signedTx); err != nil {
		return nil, fmt.Errorf("send tx: %w", err)
	}

	return signedTx, nil
}

// GetAllDiscoveredPools returns all discovered pools (both registered and unregistered).
func (s *BSCPoolSyncer) GetAllDiscoveredPools() []DiscoveredPool {
	s.discoveredMu.Lock()
	defer s.discoveredMu.Unlock()

	pools := make([]DiscoveredPool, 0, len(s.discovered))
	for _, p := range s.discovered {
		pools = append(pools, p)
	}
	return pools
}

// GetRegisteredCount returns the number of registered pools.
func (s *BSCPoolSyncer) GetRegisteredCount() int {
	s.registeredMu.RLock()
	defer s.registeredMu.RUnlock()
	return len(s.registered)
}

// SyncFromDBPools loads pools from PostgreSQL and registers them in the contract.
// Filters honeypots before registration. Tracks banned pools with reasons.
func (s *BSCPoolSyncer) SyncFromDBPools(ctx context.Context, dbPools []DBPool) error {
	if len(dbPools) == 0 {
		return fmt.Errorf("no DB pools provided")
	}

	logger.Info("[BSC] Pool sync from DB started",
		logger.String("contract", s.contractAddr.Hex()),
		logger.Int("db_pools", len(dbPools)),
	)

	// Step 1: Load already-registered pools from contract
	existingPools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		logger.Warn("[BSC] Failed to load registered pools, starting fresh", logger.Err(err))
	} else {
		s.registeredMu.Lock()
		for _, p := range existingPools {
			s.registered[p.Pool] = true
		}
		s.registeredMu.Unlock()
		logger.Info("[BSC] Loaded existing registered pools", logger.Int("count", len(existingPools)))
	}

	// Step 2: Build base token set
	baseSet := make(map[common.Address]bool, len(bscPoolBaseTokens))
	for _, t := range bscPoolBaseTokens {
		baseSet[t] = true
	}

	zeroAddr := common.Address{}
	var toRegister []DiscoveredPool
	skippedZero := 0
	skippedSame := 0
	skippedDex := 0
	skippedBase := 0
	skippedHoneypot := 0
	skippedRegistered := 0

	// Step 3: Convert DB pools → DiscoveredPool, filter
	// copy registered set under short lock to avoid holding RLock during RPC calls
	s.registeredMu.RLock()
	registeredSnapshot := make(map[common.Address]bool, len(s.registered))
	for k, v := range s.registered {
		registeredSnapshot[k] = v
	}
	s.registeredMu.RUnlock()

	for _, dp := range dbPools {
		if !common.IsHexAddress(dp.PoolAddress) || !common.IsHexAddress(dp.Token0Address) || !common.IsHexAddress(dp.Token1Address) {
			continue
		}

		poolAddr := common.HexToAddress(dp.PoolAddress)
		if registeredSnapshot[poolAddr] {
			skippedRegistered++
			continue
		}

		token0 := common.HexToAddress(dp.Token0Address)
		token1 := common.HexToAddress(dp.Token1Address)

		if poolAddr == zeroAddr || token0 == zeroAddr || token1 == zeroAddr {
			skippedZero++
			continue
		}
		if token0 == token1 {
			skippedSame++
			continue
		}

		// Safety filter — honeypot, high tax, can't buy/sell — track banned with reason
		if unsafe, reason := s.isUnsafeToken(token0); unsafe {
			s.addBannedPool(DiscoveredPool{Pool: poolAddr, Token0: token0, Token1: token1, Factory: dp.DEX},
				fmt.Sprintf("%s:token0:%s", reason, strings.ToLower(token0.Hex())))
			skippedHoneypot++
			continue
		}
		if unsafe, reason := s.isUnsafeToken(token1); unsafe {
			s.addBannedPool(DiscoveredPool{Pool: poolAddr, Token0: token0, Token1: token1, Factory: dp.DEX},
				fmt.Sprintf("%s:token1:%s", reason, strings.ToLower(token1.Hex())))
			skippedHoneypot++
			continue
		}

		poolType, known := bscDexNameToPoolType(dp.DEX)
		if !known {
			skippedDex++
			continue
		}

		// Resolve decimals: DB > known map > default 18
		dec0 := uint8(dp.Token0Decimals)
		dec1 := uint8(dp.Token1Decimals)
		if dec0 == 0 {
			if knownDec, ok := knownBSCDecimals[token0]; ok {
				dec0 = knownDec
			} else {
				dec0 = 18
			}
		}
		if dec1 == 0 {
			if knownDec, ok := knownBSCDecimals[token1]; ok {
				dec1 = knownDec
			} else {
				dec1 = 18
			}
		}

		// Skip pools with no base token and no known decimals from DB
		if !baseSet[token0] && !baseSet[token1] {
			if dp.Token0Decimals == 0 && dp.Token1Decimals == 0 {
				skippedBase++
				continue
			}
		}

		// Fee handling: V3 stores raw fee tier (100/500/2500/3000/10000).
		// DB fee_bps is frequently WRONG for V3 pools — e.g., WBNB-USDT/100 (0x172fcd)
		// stored as fee_bps=10000 in DB, but on-chain fee()=100.
		// V3 fees are batch-corrected after loop via multicall (see enrichV3Fees below).
		fee := uint32(dp.FeeBps)
		if poolType == 1 { // V3
			// Just apply basic bps→V3 scale conversion here.
			// Actual on-chain fee will be set by enrichV3Fees batch query.
			if fee > 0 && fee <= 200 {
				fee = fee * 100 // bps → V3 scale
			}
			if fee == 0 {
				fee = 3000 // temporary default, will be corrected by batch query
			}
		} else {
			// BiSwap/NomiSwap: override DB fee with verified on-chain defaults.
			// BiSwap swapFee=2 (0.02%), NomiSwap swapFee=1 (0.01%) confirmed on-chain.
			// DB may store incorrect fee (e.g., 10 bps from old factory default).
			if dp.DEX == "biswap" || dp.DEX == "biswap_v2" {
				fee = 2 // 0.02% — verified on-chain (most pairs are swapFee=2)
			} else if dp.DEX == "nomiswap" {
				fee = 1 // 0.01% — verified on-chain
			} else if fee == 0 {
				fee = 30 // default 0.3% for V2/Solidly
			}
		}

		// Query stable flag for Solidly pools (Thena V1) — determines swap formula
		isStable := false
		if poolType == 2 {
			isStable = s.getSolidlyPoolStable(ctx, poolAddr)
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
			Stable:    isStable,
		})

		// Track factory mapping
		s.poolToFactoryMu.Lock()
		s.poolToFactory[poolAddr] = dp.DEX
		s.poolToFactoryMu.Unlock()

		if len(toRegister) >= maxBSCTotalRegistered {
			break
		}
	}

	// Dedup by pool address: DB may contain duplicate entries
	{
		seen := make(map[common.Address]bool, len(toRegister))
		deduped := make([]DiscoveredPool, 0, len(toRegister))
		dupCount := 0
		for _, p := range toRegister {
			if seen[p.Pool] {
				dupCount++
				continue
			}
			seen[p.Pool] = true
			deduped = append(deduped, p)
		}
		if dupCount > 0 {
			logger.Info("[BSC] Deduped DB pools",
				logger.Int("before", len(toRegister)),
				logger.Int("duplicates_removed", dupCount),
				logger.Int("after", len(deduped)),
			)
		}
		toRegister = deduped
	}

	// Batch-correct V3 pool fees using on-chain multicall.
	// DB fee_bps is frequently wrong (e.g., V3/100 pools stored as fee=10000).
	s.enrichV3Fees(ctx, toRegister)

	logger.Info("[BSC] Filtered DB pools for registration",
		logger.Int("total_db", len(dbPools)),
		logger.Int("to_register", len(toRegister)),
		logger.Int("already_registered", skippedRegistered),
		logger.Int("skipped_zero_addr", skippedZero),
		logger.Int("skipped_same_tokens", skippedSame),
		logger.Int("skipped_unknown_dex", skippedDex),
		logger.Int("skipped_no_base_token", skippedBase),
		logger.Int("skipped_honeypot", skippedHoneypot),
	)

	// Store filtered pools for later registration (app.go controls the order:
	// discover/load → filter → save DB → register → build graph)
	s.filteredMu.Lock()
	s.filteredPools = toRegister
	s.filteredMu.Unlock()

	s.initialSyncDone.Store(true)

	logger.Info("[BSC] DB pool filtering complete",
		logger.Int("clean_pools", len(toRegister)),
		logger.Int("banned_pools", len(s.bannedPools)),
	)

	return nil
}

// GetAllPools loads all registered pools from the contract as OnchainPoolInfo.
// Index is the position in the contract's pool array (0-based).
func (s *BSCPoolSyncer) GetAllPools(ctx context.Context) ([]OnchainPoolInfo, error) {
	discovered, err := s.loadRegisteredPools(ctx)
	if err != nil {
		return nil, fmt.Errorf("load registered pools: %w", err)
	}

	pools := make([]OnchainPoolInfo, 0, len(discovered))
	for i, d := range discovered {
		pools = append(pools, OnchainPoolInfo{
			Index:     uint64(i),
			Pool:      d.Pool,
			PoolType:  d.PoolType,
			Token0:    d.Token0,
			Token1:    d.Token1,
			Decimals0: d.Decimals0,
			Decimals1: d.Decimals1,
			Fee:       d.Fee,
			Active:    true,
		})
	}
	return pools, nil
}

// GetBannedPools returns all pools that were filtered out during sync.
func (s *BSCPoolSyncer) GetBannedPools() []BannedPoolInfo {
	s.bannedPoolsMu.Lock()
	defer s.bannedPoolsMu.Unlock()
	result := make([]BannedPoolInfo, len(s.bannedPools))
	copy(result, s.bannedPools)
	return result
}

// isHoneypotToken checks if a token is a known honeypot via the honeypot checker callback.
// isUnsafeToken checks if a token fails safety checks (honeypot, high tax, can't buy/sell).
// Returns (isUnsafe, reason).
func (s *BSCPoolSyncer) isUnsafeToken(token common.Address) (bool, string) {
	if s.tokenSafetyChecker == nil {
		return false, ""
	}
	return s.tokenSafetyChecker("bsc", strings.ToLower(token.Hex()))
}

// addBannedPool records a pool that was filtered out during sync.
func (s *BSCPoolSyncer) addBannedPool(pool DiscoveredPool, reason string) {
	s.bannedPoolsMu.Lock()
	s.bannedPools = append(s.bannedPools, BannedPoolInfo{Pool: pool, BanReason: reason})
	s.bannedPoolsMu.Unlock()
}

// bscDexNameToPoolType maps a DEX name (from DB) to the BSC contract pool type.
func bscDexNameToPoolType(dex string) (uint8, bool) {
	dex = strings.ToLower(dex)
	switch {
	case dex == "pancakeswap_v2" || dex == "pancakeswap" ||
		dex == "biswap_v2" || dex == "biswap" ||
		dex == "apeswap" ||
		dex == "sushiswap_bsc" ||
		dex == "babyswap" ||
		dex == "mdex_bsc" || dex == "mdex" ||
		dex == "nomiswap" || dex == "bakeryswap":
		return 0, true // V2
	case dex == "pancakeswap_v3_bsc" || dex == "biswap_v3" ||
		dex == "uniswap_v3_bsc" || dex == "thena_fusion":
		return 1, true // V3
	case dex == "thena_v1":
		return 2, true // Solidly
	case dex == "dodo_dpp" || dex == "dodo_dsp":
		return 3, true // DODO
	default:
		return 0, false
	}
}

//  EVENT-BASED POOL DISCOVERY
//
//  Subscribe to PairCreated (V2) and PoolCreated (V3) events from all BSC
//  factories. When a new pool is created on-chain, it's immediately added
//  to the discovered set — no need to wait for next full SyncPools() cycle.
//
//  Architecture (same as AvalanchePoolSyncer.subscribeNewPools):
//    1. Try WebSocket subscription (SubscribeToLogs)
//    2. Fallback to polling (FilterLogs every 30s)
//    3. Parse event, filter by base tokens, add to discovered map
//    4. BSCOnchainExecutor picks up new pools in next graph rebuild

// SubscribeNewPools starts a goroutine that listens for PairCreated/PoolCreated events
// from all BSC DEX factories. Call this after initial SyncPools() completes.
func (s *BSCPoolSyncer) SubscribeNewPools(ctx context.Context) {
	// V2: PairCreated(address indexed token0, address indexed token1, address pair, uint)
	pairCreatedTopic := common.HexToHash("0x0d3648bd0f6ba80134a33ba9275ac585d9d315f0ad8355cddefde31afa28d0e9")
	// V3: PoolCreated(address indexed token0, address indexed token1, uint24 indexed fee, int24 tickSpacing, address pool)
	poolCreatedV3Topic := common.HexToHash("0x783cca1c0412dd0d695e784568c96da2e9c22ff989357a2e8b1d9b2b4e6b7118")

	// Collect all factory addresses for the subscription filter
	factoryAddrs := make([]common.Address, 0, len(s.factories))
	factoryNameMap := make(map[common.Address]DEXFactory, len(s.factories))
	for _, f := range s.factories {
		factoryAddrs = append(factoryAddrs, f.Address)
		factoryNameMap[f.Address] = f
	}

	eventTopics := []common.Hash{pairCreatedTopic, poolCreatedV3Topic}

	query := ethereum.FilterQuery{
		Addresses: factoryAddrs,
		Topics:    [][]common.Hash{eventTopics},
	}

	logsCh := make(chan types.Log, 64)
	sub, err := s.evmClient.SubscribeToLogs(ctx, query, logsCh)
	if err != nil {
		logger.Warn("[BSC] Failed to subscribe to factory events, falling back to polling",
			logger.Err(err),
		)
		s.pollNewPools(ctx, eventTopics, factoryAddrs, factoryNameMap)
		return
	}
	defer sub.Unsubscribe()

	logger.Info("[BSC] Subscribed to PairCreated/PoolCreated events",
		logger.Int("factories", len(factoryAddrs)),
	)

	for {
		select {
		case <-ctx.Done():
			return
		case err := <-sub.Err():
			logger.Warn("[BSC] Factory event subscription error, falling back to polling",
				logger.Err(err),
			)
			s.pollNewPools(ctx, eventTopics, factoryAddrs, factoryNameMap)
			return
		case vLog := <-logsCh:
			if len(vLog.Topics) == 0 {
				continue
			}
			switch vLog.Topics[0] {
			case pairCreatedTopic:
				s.handleBSCPairCreatedLog(vLog, factoryNameMap)
			case poolCreatedV3Topic:
				s.handleBSCPoolCreatedV3Log(vLog, factoryNameMap)
			}
		}
	}
}

// pollNewPools is a fallback for SubscribeNewPools when WebSocket subscription
// is unavailable. Polls FilterLogs every 30 seconds for PairCreated/PoolCreated events.
func (s *BSCPoolSyncer) pollNewPools(
	ctx context.Context,
	eventTopics []common.Hash,
	factoryAddrs []common.Address,
	factoryNameMap map[common.Address]DEXFactory,
) {
	// V2: PairCreated, V3: PoolCreated
	pairCreatedTopic := eventTopics[0]
	poolCreatedV3Topic := eventTopics[1]

	ticker := time.NewTicker(30 * time.Second)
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
				logger.Debug("[BSC] pollNewPools: failed to get client", logger.Err(err))
				continue
			}

			header, err := client.HeaderByNumber(ctx, nil)
			if err != nil {
				logger.Debug("[BSC] pollNewPools: failed to get latest block", logger.Err(err))
				continue
			}

			currentBlock := header.Number.Uint64()
			if lastBlock == 0 {
				// Start from 10 blocks ago (~4.5s on BSC Fermi @ 0.45s/block)
				if currentBlock > 10 {
					lastBlock = currentBlock - 10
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
				logger.Debug("[BSC] pollNewPools: FilterLogs failed", logger.Err(err))
				continue
			}

			for _, vLog := range logs {
				if len(vLog.Topics) == 0 {
					continue
				}
				switch vLog.Topics[0] {
				case pairCreatedTopic:
					s.handleBSCPairCreatedLog(vLog, factoryNameMap)
				case poolCreatedV3Topic:
					s.handleBSCPoolCreatedV3Log(vLog, factoryNameMap)
				}
			}

			lastBlock = currentBlock
		}
	}
}

// handleBSCPairCreatedLog parses a V2 PairCreated event and adds the pool.
// PairCreated(address indexed token0, address indexed token1, address pair, uint)
func (s *BSCPoolSyncer) handleBSCPairCreatedLog(vLog types.Log, factoryNameMap map[common.Address]DEXFactory) {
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

	logger.Info("[BSC] New V2 pool via PairCreated event",
		logger.String("factory", factory.Name),
		logger.String("token0", token0.Hex()),
		logger.String("token1", token1.Hex()),
		logger.String("pair", pairAddr.Hex()),
		logger.Uint64("block", vLog.BlockNumber),
	)

	s.addBSCDiscoveredPool(token0, token1, pairAddr, factory)
}

// handleBSCPoolCreatedV3Log parses a V3 PoolCreated event and adds the pool.
// PoolCreated(address indexed token0, address indexed token1, uint24 indexed fee, int24 tickSpacing, address pool)
func (s *BSCPoolSyncer) handleBSCPoolCreatedV3Log(vLog types.Log, factoryNameMap map[common.Address]DEXFactory) {
	if len(vLog.Topics) < 4 || len(vLog.Data) < 64 {
		return
	}

	token0 := common.BytesToAddress(vLog.Topics[1].Bytes())
	token1 := common.BytesToAddress(vLog.Topics[2].Bytes())
	// fee is in Topics[3] (indexed)
	feeBig := vLog.Topics[3].Big()
	fee := uint32(feeBig.Uint64())
	// Pool address is in data[32:64] (second word, after tickSpacing)
	poolAddr := common.BytesToAddress(vLog.Data[32:64])

	factory, ok := factoryNameMap[vLog.Address]
	if !ok {
		return
	}

	logger.Info("[BSC] New V3 pool via PoolCreated event",
		logger.String("factory", factory.Name),
		logger.String("token0", token0.Hex()),
		logger.String("token1", token1.Hex()),
		logger.String("pool", poolAddr.Hex()),
		logger.Uint32("fee", fee),
		logger.Uint64("block", vLog.BlockNumber),
	)

	// Override factory fee with actual pool fee from event
	factoryCopy := factory
	factoryCopy.Fee = fee
	s.addBSCDiscoveredPool(token0, token1, poolAddr, factoryCopy)
}

// addBSCDiscoveredPool validates and adds a newly discovered pool to the discovery queue.
// Checks: at least one base token, not already registered, not honeypot, resolves decimals.
func (s *BSCPoolSyncer) addBSCDiscoveredPool(token0, token1, pairAddr common.Address, factory DEXFactory) {
	// Check if at least one token is a base token
	baseSet := make(map[common.Address]struct{}, len(bscPoolBaseTokens))
	for _, t := range bscPoolBaseTokens {
		baseSet[t] = struct{}{}
	}
	_, t0isBase := baseSet[token0]
	_, t1isBase := baseSet[token1]
	if !t0isBase && !t1isBase {
		return
	}

	// Check token safety for non-base tokens (honeypot, high tax, etc.)
	if s.tokenSafetyChecker != nil {
		if !t0isBase {
			if unsafe, reason := s.tokenSafetyChecker("bsc", strings.ToLower(token0.Hex())); unsafe {
				logger.Debug("[BSC] Skipping event pool — token0 unsafe",
					logger.String("pair", pairAddr.Hex()),
					logger.String("token0", token0.Hex()),
					logger.String("reason", reason),
				)
				return
			}
		}
		if !t1isBase {
			if unsafe, reason := s.tokenSafetyChecker("bsc", strings.ToLower(token1.Hex())); unsafe {
				logger.Debug("[BSC] Skipping event pool — token1 unsafe",
					logger.String("pair", pairAddr.Hex()),
					logger.String("token1", token1.Hex()),
					logger.String("reason", reason),
				)
				return
			}
		}
	}

	// Check if already registered
	s.registeredMu.RLock()
	if s.registered[pairAddr] {
		s.registeredMu.RUnlock()
		return
	}
	s.registeredMu.RUnlock()

	// Resolve decimals (use known cache, fallback to 18)
	dec0 := knownBSCDecimals[token0]
	dec1 := knownBSCDecimals[token1]
	if dec0 == 0 {
		s.decimalsCacheMu.RLock()
		dec0 = s.decimalsCache[token0]
		s.decimalsCacheMu.RUnlock()
	}
	if dec1 == 0 {
		s.decimalsCacheMu.RLock()
		dec1 = s.decimalsCache[token1]
		s.decimalsCacheMu.RUnlock()
	}
	if dec0 == 0 {
		dec0 = 18 // default
	}
	if dec1 == 0 {
		dec1 = 18 // default
	}

	pool := DiscoveredPool{
		Pool:      pairAddr,
		PoolType:  factory.PoolType,
		Token0:    token0,
		Token1:    token1,
		Decimals0: dec0,
		Decimals1: dec1,
		Fee:       factory.Fee,
		Factory:   factory.Name,
	}

	s.discoveredMu.Lock()
	if _, exists := s.discovered[pairAddr]; !exists {
		s.discovered[pairAddr] = pool
		logger.Info("[BSC] Pool added to discovery queue via event",
			logger.String("pair", pairAddr.Hex()),
			logger.String("factory", factory.Name),
			logger.String("token0", token0.Hex()),
			logger.String("token1", token1.Hex()),
		)
	}
	s.discoveredMu.Unlock()

	// Also add to pool→factory mapping
	s.poolToFactoryMu.Lock()
	s.poolToFactory[pairAddr] = factory.Name
	s.poolToFactoryMu.Unlock()

	// Fast-track: immediately add to executor for mempool scanning
	if s.onFastTrackPool != nil {
		go s.onFastTrackPool(pool)
	}
}

// GetNewlyDiscoveredPools returns pools discovered via events since the last call.
// After returning, the discovered map is cleared for the next batch.
// Used by BSCOnchainExecutor to incrementally add pools to the graph.
func (s *BSCPoolSyncer) GetNewlyDiscoveredPools() []DiscoveredPool {
	s.discoveredMu.Lock()

	if len(s.discovered) == 0 {
		s.discoveredMu.Unlock()
		return nil
	}

	// copy discovered under discoveredMu, then check registered
	// without nesting locks (was discoveredMu → registeredMu, while
	// handlePairCreated does registeredMu → discoveredMu → deadlock).
	rawPools := make([]DiscoveredPool, 0, len(s.discovered))
	for _, p := range s.discovered {
		rawPools = append(rawPools, p)
	}

	// Clear discovered map for next batch
	s.discovered = make(map[common.Address]DiscoveredPool)
	s.discoveredMu.Unlock()

	// filter registered AFTER releasing discoveredMu to avoid lock nesting
	s.registeredMu.RLock()
	pools := make([]DiscoveredPool, 0, len(rawPools))
	for _, p := range rawPools {
		if !s.registered[p.Pool] {
			pools = append(pools, p)
		}
	}
	s.registeredMu.RUnlock()

	return pools
}

// Ensure import satisfaction
var _ = (*types.Transaction)(nil)
