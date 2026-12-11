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

//  BASE POOL SYNCER — Discover on-chain pools and register them in FlashBot on Base
//
//  Same architecture as Arbitrum PoolSyncer but with Base chain tokens and DEXes.
//  Reuses the same ABI JSON constants from arbitrum_pool_sync.go.

// BasePoolSyncer handles discovering and registering pools in the FlashBot contract on Base.
type BasePoolSyncer struct {
	evmClient    *evm.EVMClient
	contractAddr common.Address
	contractABI  abi.ABI

	// Known DEX factories on Base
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
	maxPoolsToRegister int
	batchSize          int

	// Wallet for signing txs
	wallet  *evm.Wallet
	chainID *big.Int

	// Decimals cache
	decimalsCache   map[common.Address]uint8
	decimalsCacheMu sync.RWMutex

	// Factory ABI cache (parsed once)
	v2FactoryABI        abi.ABI
	v3FactoryABI        abi.ABI
	solidlyFactoryABI   abi.ABI // Aerodrome: allPoolsLength/allPools
	algebraABI          abi.ABI
	lbFactoryABI        abi.ABI
	v2PairABI           abi.ABI
	lbPairABI           abi.ABI
	erc20ABI            abi.ABI
	aerodromePoolFeeABI abi.ABI // Aerodrome pool fee() query
	getReservesABI      abi.ABI // V2/Solidly pair getReserves()
}

// Base chain base tokens used for pool filtering.
var baseChainBaseTokens = []common.Address{
	common.HexToAddress("0x4200000000000000000000000000000000000006"), // WETH (OP Stack native)
	common.HexToAddress("0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"), // USDC (native)
	common.HexToAddress("0xd9aAEc86B65D86f6A7B5B1b0c42FFA531710b6CA"), // USDbC (bridged)
	common.HexToAddress("0x2Ae3F1Ec7F1F5012CFEab0185bfc7aa3cf0DEC22"), // cbETH
	common.HexToAddress("0x940181a94A35A4569E4529A3CDFb74e38FD98631"), // AERO
	common.HexToAddress("0xcbB7C0000aB88B473b1f5aFd9ef808440eed33Bf"), // cbBTC
}

// Additional common tokens for V3 pair enumeration on Base.
var baseChainCommonTokens = []common.Address{
	common.HexToAddress("0x4200000000000000000000000000000000000006"), // WETH
	common.HexToAddress("0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"), // USDC
	common.HexToAddress("0xd9aAEc86B65D86f6A7B5B1b0c42FFA531710b6CA"), // USDbC
	common.HexToAddress("0x2Ae3F1Ec7F1F5012CFEab0185bfc7aa3cf0DEC22"), // cbETH
	common.HexToAddress("0x940181a94A35A4569E4529A3CDFb74e38FD98631"), // AERO
	common.HexToAddress("0x50c5725949A6F0c72E6C4a641F24049A917DB0Cb"), // DAI
	common.HexToAddress("0xc1CBa3fCea344f92D9239c08C0568f6F2F0ee452"), // wstETH
	common.HexToAddress("0xB6fe221Fe9EeF5aBa221c348bA20A1Bf5e73624c"), // rETH
	common.HexToAddress("0x4ed4E862860beD51a9570b96d89aF5E1B0Efefed"), // DEGEN
	common.HexToAddress("0x532f27101965dd16442E59d40670FaF5eBB142E4"), // BRETT
	common.HexToAddress("0x9EaF8C1E34F05a589EDa6BAfdF391Cf6Ad3CB239"), // YFI
	common.HexToAddress("0x236aa50979D5f3De3Bd1Eeb40E81137F22ab794b"), // tBTC
	common.HexToAddress("0xcbB7C0000aB88B473b1f5aFd9ef808440eed33Bf"), // cbBTC
}

// maxBaseTotalRegistered is the absolute cap on pools in the Base contract.
// Increased to allow non-base-token pools (e.g. DEGEN/BRETT) that pass the liquidity filter.
const maxBaseTotalRegistered = 8000

// NewBasePoolSyncer creates a new BasePoolSyncer with Base DEX factories.
// Returns error if any ABI parsing fails (these are static strings that must always parse).
func NewBasePoolSyncer(
	evmClient *evm.EVMClient,
	contractAddr common.Address,
	contractABI abi.ABI,
	wallet *evm.Wallet,
	chainID *big.Int,
) (*BasePoolSyncer, error) {
	// Parse factory ABIs (reuse JSON constants from arbitrum_pool_sync.go)
	v2Fabi, err := abi.JSON(strings.NewReader(v2FactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V2 factory ABI for Base: %w", err)
	}
	v3Fabi, err := abi.JSON(strings.NewReader(v3FactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V3 factory ABI for Base: %w", err)
	}
	solidlyFabi, err := abi.JSON(strings.NewReader(solidlyFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse Solidly factory ABI for Base: %w", err)
	}
	algAbi, err := abi.JSON(strings.NewReader(algebraFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse Algebra factory ABI for Base: %w", err)
	}
	lbFabi, err := abi.JSON(strings.NewReader(lbFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse LB factory ABI for Base: %w", err)
	}
	v2Pabi, err := abi.JSON(strings.NewReader(v2PairABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse V2 pair ABI for Base: %w", err)
	}
	lbPabi, err := abi.JSON(strings.NewReader(lbPairABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse LB pair ABI for Base: %w", err)
	}
	erc20Abi, err := abi.JSON(strings.NewReader(erc20ABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse ERC20 ABI for Base: %w", err)
	}
	aeroFeeAbi, err := abi.JSON(strings.NewReader(aerodromePoolFeeABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse Aerodrome pool fee ABI for Base: %w", err)
	}
	// ABI for querying V2/Solidly pair reserves during liquidity-based discovery
	const getReservesABIJSON = `[{"inputs":[],"name":"getReserves","outputs":[{"type":"uint112"},{"type":"uint112"},{"type":"uint32"}],"stateMutability":"view","type":"function"}]`
	reservesAbi, err := abi.JSON(strings.NewReader(getReservesABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse getReserves ABI for Base: %w", err)
	}

	s := &BasePoolSyncer{
		evmClient:    evmClient,
		contractAddr: contractAddr,
		contractABI:  contractABI,
		wallet:       wallet,
		chainID:      chainID,

		discovered:    make(map[common.Address]DiscoveredPool),
		registered:    make(map[common.Address]bool),
		decimalsCache: make(map[common.Address]uint8),

		limiter:            rate.NewLimiter(rate.Limit(15), 3),
		maxPoolsToRegister: 3000,
		batchSize:          5,

		v2FactoryABI:        v2Fabi,
		v3FactoryABI:        v3Fabi,
		solidlyFactoryABI:   solidlyFabi,
		algebraABI:          algAbi,
		lbFactoryABI:        lbFabi,
		v2PairABI:           v2Pabi,
		lbPairABI:           lbPabi,
		erc20ABI:            erc20Abi,
		aerodromePoolFeeABI: aeroFeeAbi,
		getReservesABI:      reservesAbi,
	}

	// Base DEX factories
	s.factories = []DEXFactory{
		// V2 factories (PoolType=0)
		{Name: "uniswap_v2_base", Address: common.HexToAddress("0x8909Dc15e40173Ff4699343b6eB8132c65e18eC6"), PoolType: 0, Fee: 30},
		{Name: "baseswap", Address: common.HexToAddress("0xFDa619b6d20975be80A10332cD39b9a4b0FAa8BB"), PoolType: 0, Fee: 25},
		{Name: "sushiswap_base", Address: common.HexToAddress("0x71524B4f93c58fcbF659783284e38825f0622859"), PoolType: 0, Fee: 30},
		{Name: "swapbased", Address: common.HexToAddress("0x04C9f118d21e8B767D2e50C946f0cC9F6C367300"), PoolType: 0, Fee: 30},

		// AlienBase V2
		{Name: "alienbase_v2", Address: common.HexToAddress("0x3E84D913803b02A4a7f027165E8cA42C14C0FdE7"), PoolType: 0, Fee: 30},

		// RocketSwap V2
		{Name: "rocketswap_v2", Address: common.HexToAddress("0x1b8128c3A1B7D20053D10763ff02466ca7FF99FC"), PoolType: 0, Fee: 30},

		// Solidly / Aerodrome (PoolType=2) — largest DEX on Base
		{Name: "aerodrome", Address: common.HexToAddress("0x420DD381b31aEf6683db6B902084cB0FFECe40Da"), PoolType: 2, Fee: 30},

		// Velocimeter V2 (Solidly fork)
		{Name: "velocimeter_v2", Address: common.HexToAddress("0xe21aac7f113bd5dc2389e4d8a8db854a87fd6951"), PoolType: 2, Fee: 30},

		// Equalizer (Solidly fork)
		{Name: "equalizer", Address: common.HexToAddress("0xABB0Ef1956F52f414B8Bff0a20F9e742Fbc40cBf"), PoolType: 2, Fee: 30},

		// V3 factories (PoolType=1, IsV3=true)
		{Name: "uniswap_v3_base", Address: common.HexToAddress("0x33128a8fC17869897dcE68Ed026d694621f6FDfD"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},
		{Name: "pancakeswap_v3_base", Address: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 2500, 10000}},
		{Name: "sushiswap_v3_base", Address: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), PoolType: 1, IsV3: true, FeeTiers: []uint32{100, 500, 3000, 10000}},
		{Name: "aerodrome_slipstream", Address: common.HexToAddress("0xeC8E5342B19977B4eF8892e02D8DAEcfa1315831"), PoolType: 1, IsV3: true, FeeTiers: []uint32{1, 50, 100, 200, 500, 3000}},
	}

	return s, nil
}

// SyncPools is the main synchronization function for Base pools.
func (s *BasePoolSyncer) SyncPools(ctx context.Context) error {
	logger.Info("Base pool sync started",
		logger.String("contract", s.contractAddr.Hex()),
		logger.Int("factories", len(s.factories)),
	)

	// Step 1: Load already-registered pools from contract
	existingPools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		logger.Warn("Failed to load registered pools from Base contract, starting fresh",
			logger.Err(err),
		)
	} else {
		s.registeredMu.Lock()
		for _, p := range existingPools {
			s.registered[p.Pool] = true
		}
		s.registeredMu.Unlock()
		logger.Info("Loaded registered pools from Base contract",
			logger.Int("count", len(existingPools)),
		)
	}

	s.registeredMu.RLock()
	currentRegistered := len(s.registered)
	s.registeredMu.RUnlock()

	if currentRegistered >= maxBaseTotalRegistered {
		logger.Warn("Base: maximum registered pools reached, skipping discovery",
			logger.Int("registered", currentRegistered),
			logger.Int("max", maxBaseTotalRegistered),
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
			pools, discErr = s.discoverLBPools(ctx, factory)
		case factory.PoolType == 3:
			pools, discErr = s.discoverAlgebraPools(ctx, factory, baseChainCommonTokens)
		case factory.IsV3:
			pools, discErr = s.discoverV3Pools(ctx, factory, baseChainCommonTokens)
		case factory.PoolType == 0 || factory.PoolType == 2:
			pools, discErr = s.discoverV2Pools(ctx, factory)
		default:
			logger.Warn("Base: unknown factory type, skipping",
				logger.String("factory", factory.Name),
				logger.Int("pool_type", int(factory.PoolType)),
			)
			continue
		}

		if discErr != nil {
			logger.Warn("Base: factory discovery failed, continuing with others",
				logger.String("factory", factory.Name),
				logger.Err(discErr),
			)
			continue
		}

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
		logger.Info("Base: discovered pools from factory",
			logger.String("factory", factory.Name),
			logger.Int("found", len(pools)),
			logger.Int("new", added),
		)
	}

	logger.Info("Base pool discovery complete",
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
		logger.Info("Base: no new pools to register")
		return nil
	}

	// Re-read currentRegistered to avoid TOCTOU race.
	// The initial read was at the start of DiscoverAndSync; pools may have been
	// registered by other goroutines in the meantime.
	s.registeredMu.RLock()
	freshRegistered := len(s.registered)
	s.registeredMu.RUnlock()
	remaining := maxBaseTotalRegistered - freshRegistered
	if remaining <= 0 {
		logger.Warn("Base: no remaining capacity after re-check",
			logger.Int("registered", freshRegistered),
			logger.Int("max", maxBaseTotalRegistered),
		)
		return nil
	}
	if len(toRegister) > remaining {
		toRegister = toRegister[:remaining]
	}

	logger.Info("Base: registering new pools in contract",
		logger.Int("count", len(toRegister)),
	)

	registered := s.registerPoolsWithFallback(ctx, toRegister)

	// Verify registration by re-loading pools from the contract.
	// Ensures pools were actually added on-chain (not just marked locally).
	if registered > 0 {
		verifyCtx, verifyCancel := context.WithTimeout(ctx, 15*time.Second)
		verifiedPools, verifyErr := s.loadRegisteredPools(verifyCtx)
		verifyCancel()
		if verifyErr != nil {
			logger.Warn("Base: failed to verify pool registration",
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
			for addr := range s.registered {
				if !verifiedSet[addr] {
					delete(s.registered, addr)
					removed++
				}
			}
			s.registeredMu.Unlock()
			if removed > 0 {
				logger.Warn("Base: removed locally-registered pools not found on-chain",
					logger.Int("removed", removed),
					logger.Int("verified_on_chain", len(verifiedPools)),
				)
			}
		}
	}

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

	logger.Info("Base pool sync complete",
		logger.Int("total_registered", finalCount),
		logger.Int("newly_registered", registered),
	)

	return nil
}

// GetAllPools returns all registered pools from the Base contract.
func (s *BasePoolSyncer) GetAllPools(ctx context.Context) ([]OnchainPoolInfo, error) {
	return s.loadRegisteredPools(ctx)
}

// loadRegisteredPools queries the Base contract for all existing pools.
func (s *BasePoolSyncer) loadRegisteredPools(ctx context.Context) ([]OnchainPoolInfo, error) {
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

	logger.Info("Base contract has registered pools",
		logger.Uint64("count", poolCount),
	)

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

		poolInfos, err := s.decodePoolInfoArray(batchResults[0], offset)
		if err != nil {
			logger.Warn("Base: failed to decode pool batch, skipping",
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
func (s *BasePoolSyncer) decodePoolInfoArray(raw interface{}, startIndex uint64) ([]OnchainPoolInfo, error) {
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
	skippedJunk := 0
	for i, info := range infos {
		// Filter scam pools (token == pool address, identical tokens, zero address)
		zeroAddr := common.Address{}
		if info.Token0 == info.Pool || info.Token1 == info.Pool {
			skippedJunk++
			continue
		}
		if info.Token0 == info.Token1 || info.Token0 == zeroAddr || info.Token1 == zeroAddr || info.Pool == zeroAddr {
			skippedJunk++
			continue
		}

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

	if skippedJunk > 0 {
		logger.Warn("Base: filtered junk pools (token==pool or token0==token1)",
			logger.Int("skipped", skippedJunk),
			logger.Uint64("batch_start", startIndex),
		)
	}

	return result, nil
}

// isSolidlyFactory checks if a factory uses Solidly/Aerodrome naming (allPoolsLength/allPools).
func isSolidlyFactory(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "aerodrome") || strings.Contains(lower, "velodrome") ||
		strings.Contains(lower, "thena") || strings.Contains(lower, "chronos") ||
		strings.Contains(lower, "ramses")
}

// discoverV2Pools discovers pools from a V2/Solidly factory on Base.
// Aerodrome uses allPoolsLength/allPools, while V2 uses allPairsLength/allPairs.
func (s *BasePoolSyncer) discoverV2Pools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for %s factory length: %w", factory.Name, err)
	}

	// Choose ABI based on factory type: Aerodrome/Velodrome use allPoolsLength/allPools
	useSolidlyABI := isSolidlyFactory(factory.Name)
	var lengthMethod, pairMethod string
	var factoryABI abi.ABI
	if useSolidlyABI {
		lengthMethod = "allPoolsLength"
		pairMethod = "allPools"
		factoryABI = s.solidlyFactoryABI
	} else {
		lengthMethod = "allPairsLength"
		pairMethod = "allPairs"
		factoryABI = s.v2FactoryABI
	}

	lengthData, err := factoryABI.Pack(lengthMethod)
	if err != nil {
		// Fallback: try the other ABI if the primary one fails
		if useSolidlyABI {
			lengthMethod = "allPairsLength"
			pairMethod = "allPairs"
			factoryABI = s.v2FactoryABI
		} else {
			lengthMethod = "allPoolsLength"
			pairMethod = "allPools"
			factoryABI = s.solidlyFactoryABI
		}
		lengthData, err = factoryABI.Pack(lengthMethod)
		if err != nil {
			return nil, fmt.Errorf("pack %s for %s: %w", lengthMethod, factory.Name, err)
		}
	}

	factoryAddr := factory.Address
	lengthOut, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: lengthData,
	})
	if err != nil {
		// If the primary method fails, try the fallback
		if useSolidlyABI {
			// Already tried allPoolsLength, try allPairsLength
			lengthMethod = "allPairsLength"
			pairMethod = "allPairs"
			factoryABI = s.v2FactoryABI
		} else {
			// Already tried allPairsLength, try allPoolsLength
			lengthMethod = "allPoolsLength"
			pairMethod = "allPools"
			factoryABI = s.solidlyFactoryABI
		}
		fallbackData, packErr := factoryABI.Pack(lengthMethod)
		if packErr != nil {
			return nil, fmt.Errorf("call %s on %s (both ABIs failed): %w", lengthMethod, factory.Name, err)
		}
		lengthOut, err = s.evmClient.CallContract(callCtx, ethereum.CallMsg{
			To:   &factoryAddr,
			Data: fallbackData,
		})
		if err != nil {
			return nil, fmt.Errorf("call %s on %s: %w", lengthMethod, factory.Name, err)
		}
		logger.Info("Base: factory responded to fallback ABI",
			logger.String("factory", factory.Name),
			logger.String("method", lengthMethod),
		)
	}

	lengthResults, err := factoryABI.Methods[lengthMethod].Outputs.Unpack(lengthOut)
	if err != nil {
		return nil, fmt.Errorf("unpack %s for %s: %w", lengthMethod, factory.Name, err)
	}
	if len(lengthResults) == 0 {
		return nil, nil
	}

	totalPairsBig, ok := lengthResults[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("%s result is not *big.Int for %s", lengthMethod, factory.Name)
	}

	totalPairs := totalPairsBig.Uint64()
	if totalPairs == 0 {
		return nil, nil
	}

	maxPairs := uint64(5000)
	if isSolidlyFactory(factory.Name) {
		maxPairs = uint64(5000) // Aerodrome has 10K+ pools
	}
	if totalPairs > maxPairs {
		logger.Info("Base: factory has more pairs than scan limit",
			logger.String("factory", factory.Name),
			logger.Uint64("total", totalPairs),
			logger.Uint64("scanning", maxPairs),
		)
		totalPairs = maxPairs
	}

	logger.Info("Base: scanning V2/Solidly factory",
		logger.String("factory", factory.Name),
		logger.String("abi_method", pairMethod),
		logger.Uint64("pairs_to_scan", totalPairs),
	)

	baseTokenSet := makeBaseChainBaseTokenSet()
	var pools []DiscoveredPool
	errCount := 0
	const maxConsecutiveErrors = 10

	for i := uint64(0); i < totalPairs; i++ {
		if ctx.Err() != nil {
			return pools, ctx.Err()
		}

		pool, token0, token1, err := s.getV2PairInfoWithABI(ctx, factory, i, factoryABI, pairMethod)
		if err != nil {
			errCount++
			if errCount >= maxConsecutiveErrors {
				logger.Warn("Base: too many errors scanning factory, stopping",
					logger.String("factory", factory.Name),
					logger.Uint64("stopped_at", i),
					logger.Err(err),
				)
				break
			}
			continue
		}
		errCount = 0

		if pool == (common.Address{}) {
			continue
		}

		dec0, err := s.getTokenDecimals(ctx, token0)
		if err != nil {
			dec0 = 18
		}
		dec1, err := s.getTokenDecimals(ctx, token1)
		if err != nil {
			dec1 = 18
		}

		// Accept pool if it has at least one base token (guaranteed good liquidity).
		// For non-base-token pools (e.g. DEGEN/BRETT), verify on-chain reserves
		// to ensure meaningful liquidity before registering.
		hasBaseToken := isBaseChainBaseToken(token0, baseTokenSet) || isBaseChainBaseToken(token1, baseTokenSet)
		if !hasBaseToken {
			reserves, reserveErr := s.getPoolReserves(ctx, pool)
			if reserveErr != nil || reserves == nil {
				continue // Can't verify liquidity, skip
			}
			if !hasMinimumLiquidity(reserves, dec0, dec1) {
				continue // Not enough liquidity for meaningful arbitrage
			}
		}

		// For Solidly/Aerodrome pools, query the actual fee from the pool contract
		poolFee := factory.Fee
		if factory.PoolType == 2 {
			poolFee = s.getAerodromeFee(ctx, pool, factory.Fee)
		}

		pools = append(pools, DiscoveredPool{
			Pool:      pool,
			PoolType:  factory.PoolType,
			Token0:    token0,
			Token1:    token1,
			Decimals0: dec0,
			Decimals1: dec1,
			Fee:       poolFee,
			Factory:   factory.Name,
		})
	}

	return pools, nil
}

// getV2PairInfo gets pair address and tokens for a V2 factory pair at index on Base.
// Uses the default V2 ABI (allPairs method).
func (s *BasePoolSyncer) getV2PairInfo(ctx context.Context, factory DEXFactory, index uint64) (common.Address, common.Address, common.Address, error) {
	return s.getV2PairInfoWithABI(ctx, factory, index, s.v2FactoryABI, "allPairs")
}

// getV2PairInfoWithABI gets pair address and tokens using a configurable factory ABI and method name.
// This supports both V2 (allPairs) and Solidly/Aerodrome (allPools) conventions.
func (s *BasePoolSyncer) getV2PairInfoWithABI(ctx context.Context, factory DEXFactory, index uint64, factoryABI abi.ABI, pairMethod string) (common.Address, common.Address, common.Address, error) {
	pairCtx, pairCancel := context.WithTimeout(ctx, 10*time.Second)
	defer pairCancel()

	if err := s.limiter.Wait(pairCtx); err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("rate limit: %w", err)
	}

	pairData, err := factoryABI.Pack(pairMethod, new(big.Int).SetUint64(index))
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("pack %s: %w", pairMethod, err)
	}

	factoryAddr := factory.Address
	pairOut, err := s.evmClient.CallContract(pairCtx, ethereum.CallMsg{
		To:   &factoryAddr,
		Data: pairData,
	})
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("call %s(%d): %w", pairMethod, index, err)
	}

	pairResults, err := factoryABI.Methods[pairMethod].Outputs.Unpack(pairOut)
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("unpack %s: %w", pairMethod, err)
	}
	if len(pairResults) == 0 {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("%s returned empty", pairMethod)
	}

	pairAddr, ok := pairResults[0].(common.Address)
	if !ok {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("%s result is not address", pairMethod)
	}
	if pairAddr == (common.Address{}) {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("pair at index %d is zero address", index)
	}

	token0, err := s.callAddressGetter(ctx, pairAddr, s.v2PairABI, "token0")
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("get token0 for pair %s: %w", pairAddr.Hex(), err)
	}
	token1, err := s.callAddressGetter(ctx, pairAddr, s.v2PairABI, "token1")
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("get token1 for pair %s: %w", pairAddr.Hex(), err)
	}

	return pairAddr, token0, token1, nil
}

// discoverV3Pools discovers pools from a V3 factory on Base.
func (s *BasePoolSyncer) discoverV3Pools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	if len(factory.FeeTiers) == 0 {
		return nil, nil
	}

	logger.Info("Base: scanning V3 factory",
		logger.String("factory", factory.Name),
		logger.Int("token_count", len(tokens)),
		logger.Int("fee_tiers", len(factory.FeeTiers)),
	)

	var pools []DiscoveredPool

	// V3 discovery enumerates all pairs from the curated token list.
	// No base-token filter needed: the token list (baseChainCommonTokens)
	// is small enough (~13 tokens) that the cross-product is manageable,
	// and we want ALL pairs (including DEGEN/BRETT, etc.) for triangular routes.
	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			if ctx.Err() != nil {
				return pools, ctx.Err()
			}
			tokenA := tokens[i]
			tokenB := tokens[j]

			for _, fee := range factory.FeeTiers {
				pool, err := s.getV3Pool(ctx, factory, tokenA, tokenB, fee)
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

				t0, t1, d0, d1 := tokenA, tokenB, dec0, dec1
				if bytes.Compare(tokenA.Bytes(), tokenB.Bytes()) > 0 {
					t0, t1, d0, d1 = tokenB, tokenA, dec1, dec0
				}

				// For Aerodrome Slipstream, the fee tiers are tick spacings, not actual fees.
				// Query the pool's fee() to get the real fee in hundredths of bps.
				actualFee := fee
				if factory.Name == "aerodrome_slipstream" {
					queriedFee, feeErr := s.queryPoolFee(ctx, pool)
					if feeErr == nil && queriedFee > 0 {
						actualFee = uint32(queriedFee)
					} else {
						// Map tick spacing to approximate fee in bps.
						// Tick spacing is NOT a fee — storing it directly causes
						// massive fee underestimation (e.g. tickSpacing=1 → 0.0001% vs real ~0.01%).
						actualFee = slipstreamTickSpacingToFee(fee)
						logger.Warn("Base: failed to query Slipstream pool fee, mapped tick spacing to fee",
							logger.String("pool", pool.Hex()),
							logger.Uint32("tick_spacing", fee),
							logger.Uint32("mapped_fee_bps", actualFee),
							logger.Err(feeErr),
						)
					}
				}

				pools = append(pools, DiscoveredPool{
					Pool:      pool,
					PoolType:  factory.PoolType,
					Token0:    t0,
					Token1:    t1,
					Decimals0: d0,
					Decimals1: d1,
					Fee:       actualFee,
					Factory:   factory.Name,
				})
			}
		}
	}

	return pools, nil
}

// getV3Pool queries a V3 factory on Base for a pool at a specific fee tier.
func (s *BasePoolSyncer) getV3Pool(ctx context.Context, factory DEXFactory, tokenA, tokenB common.Address, fee uint32) (common.Address, error) {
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

// discoverAlgebraPools discovers pools from an Algebra factory on Base.
func (s *BasePoolSyncer) discoverAlgebraPools(ctx context.Context, factory DEXFactory, tokens []common.Address) ([]DiscoveredPool, error) {
	logger.Info("Base: scanning Algebra factory",
		logger.String("factory", factory.Name),
		logger.Int("token_count", len(tokens)),
	)

	var pools []DiscoveredPool

	// Algebra discovery enumerates all pairs from the curated token list.
	// No base-token filter: same reasoning as V3 — token list is small,
	// and we want ALL pairs for triangular arbitrage routes.
	for i := 0; i < len(tokens); i++ {
		for j := i + 1; j < len(tokens); j++ {
			if ctx.Err() != nil {
				return pools, ctx.Err()
			}
			tokenA := tokens[i]
			tokenB := tokens[j]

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
				Fee:       0,
				Factory:   factory.Name,
			})
		}
	}

	return pools, nil
}

// getAlgebraPool queries an Algebra factory for a pool by token pair on Base.
func (s *BasePoolSyncer) getAlgebraPool(ctx context.Context, factory DEXFactory, tokenA, tokenB common.Address) (common.Address, error) {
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

// discoverLBPools discovers pools from a TraderJoe LB factory on Base.
func (s *BasePoolSyncer) discoverLBPools(ctx context.Context, factory DEXFactory) ([]DiscoveredPool, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for %s: %w", factory.Name, err)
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

	maxPairs := uint64(1000) // Increased to capture more LB pools
	if totalPairs > maxPairs {
		totalPairs = maxPairs
	}

	logger.Info("Base: scanning LB factory",
		logger.String("factory", factory.Name),
		logger.Uint64("pairs_to_scan", totalPairs),
	)

	// LB pools use concentrated liquidity bins and are typically higher quality.
	// Accept all LB pools regardless of base token — the factory scan limit
	// already constrains the count, and LB pools enable triangular routes
	// through non-base tokens (e.g. DEGEN/BRETT on TraderJoe LB).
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
				break
			}
			continue
		}
		errCount = 0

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
			Fee:       0,
			Factory:   factory.Name,
		})
	}

	return pools, nil
}

// getLBPairInfo gets the pair address and tokens for an LB factory pair at index on Base.
func (s *BasePoolSyncer) getLBPairInfo(ctx context.Context, factory DEXFactory, index uint64) (common.Address, common.Address, common.Address, error) {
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

	tokenX, err := s.callAddressGetter(ctx, pairAddr, s.lbPairABI, "getTokenX")
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("get tokenX: %w", err)
	}
	tokenY, err := s.callAddressGetter(ctx, pairAddr, s.lbPairABI, "getTokenY")
	if err != nil {
		return common.Address{}, common.Address{}, common.Address{}, fmt.Errorf("get tokenY: %w", err)
	}

	return pairAddr, tokenX, tokenY, nil
}

// registerPoolsWithFallback registers pools in batches with fallback on Base.
func (s *BasePoolSyncer) registerPoolsWithFallback(ctx context.Context, pools []DiscoveredPool) int {
	if err := txgate.Check(); err != nil {
		logger.Info("Pool registration skipped", logger.Int("pools", len(pools)), logger.Err(err))
		return 0
	}
	if len(pools) == 0 {
		return 0
	}

	s.registeredMu.RLock()
	var unregistered []DiscoveredPool
	for _, p := range pools {
		if !s.registered[p.Pool] {
			unregistered = append(unregistered, p)
		}
	}
	s.registeredMu.RUnlock()

	if len(unregistered) == 0 {
		return 0
	}

	const maxTotalGasBudget = uint64(50_000_000)
	var totalGasUsed uint64
	totalRegistered := 0

	for batchStart := 0; batchStart < len(unregistered); batchStart += s.batchSize {
		if ctx.Err() != nil {
			break
		}
		if totalGasUsed >= maxTotalGasBudget {
			break
		}

		batchEnd := batchStart + s.batchSize
		if batchEnd > len(unregistered) {
			batchEnd = len(unregistered)
		}
		batch := unregistered[batchStart:batchEnd]

		gasUsed, err := s.registerBatchSafe(ctx, batch)
		if err == nil {
			totalGasUsed += gasUsed
			totalRegistered += len(batch)
			s.registeredMu.Lock()
			for _, p := range batch {
				s.registered[p.Pool] = true
			}
			s.registeredMu.Unlock()
			continue
		}

		// Batch failed → try individually
		for _, pool := range batch {
			if ctx.Err() != nil {
				break
			}
			if totalGasUsed >= maxTotalGasBudget {
				break
			}
			gasUsed, regErr := s.registerBatchSafe(ctx, []DiscoveredPool{pool})
			if regErr != nil {
				continue
			}
			totalGasUsed += gasUsed
			totalRegistered++
			s.registeredMu.Lock()
			s.registered[pool.Pool] = true
			s.registeredMu.Unlock()
		}
	}

	logger.Info("Base pool registration finished",
		logger.Int("total_registered", totalRegistered),
		logger.Uint64("total_gas", totalGasUsed),
	)

	return totalRegistered
}

// registerBatchSafe sends a registerPoolBatch transaction on Base.
func (s *BasePoolSyncer) registerBatchSafe(ctx context.Context, batch []DiscoveredPool) (uint64, error) {
	if s.wallet == nil {
		return 0, fmt.Errorf("wallet not configured for Base pool registration")
	}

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

	gasLimit := gasEstimate * 2
	if gasLimit > 30_000_000 {
		gasLimit = 30_000_000
	}

	gasPerPool := gasEstimate / uint64(len(batch))
	if gasPerPool > 500_000 {
		return 0, fmt.Errorf("gas per pool too high: %d", gasPerPool)
	}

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

	logger.Info("Base pool registration tx sent",
		logger.String("tx", txHash.Hex()),
		logger.Int("pools", len(batch)),
	)

	confirmCtx, confirmCancel := context.WithTimeout(ctx, 60*time.Second)
	defer confirmCancel()

	receipt, err := s.evmClient.WaitForReceipt(confirmCtx, txHash, 60*time.Second)
	if err != nil {
		return 0, fmt.Errorf("tx not confirmed: %w", err)
	}

	if receipt.Status == 0 {
		return 0, fmt.Errorf("tx reverted: %s", txHash.Hex())
	}

	return receipt.GasUsed, nil
}

// getTokenDecimals queries the ERC20 decimals() function with caching on Base.
func (s *BasePoolSyncer) getTokenDecimals(ctx context.Context, token common.Address) (uint8, error) {
	s.decimalsCacheMu.RLock()
	if dec, ok := s.decimalsCache[token]; ok {
		s.decimalsCacheMu.RUnlock()
		return dec, nil
	}
	s.decimalsCacheMu.RUnlock()

	if dec, ok := knownBaseDecimals[token]; ok {
		s.decimalsCacheMu.Lock()
		s.decimalsCache[token] = dec
		s.decimalsCacheMu.Unlock()
		return dec, nil
	}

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

	s.decimalsCacheMu.Lock()
	if len(s.decimalsCache) < 10000 {
		s.decimalsCache[token] = dec
	}
	s.decimalsCacheMu.Unlock()

	return dec, nil
}

// callAddressGetter calls a no-arg function returning address on Base.
func (s *BasePoolSyncer) callAddressGetter(ctx context.Context, target common.Address, parsedABI abi.ABI, methodName string) (common.Address, error) {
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

// makeBaseChainBaseTokenSet creates a set from baseChainBaseTokens for O(1) lookup.
func makeBaseChainBaseTokenSet() map[common.Address]struct{} {
	set := make(map[common.Address]struct{}, len(baseChainBaseTokens))
	for _, t := range baseChainBaseTokens {
		set[t] = struct{}{}
	}
	return set
}

// isBaseChainBaseToken checks if a token is in the Base chain base token set.
func isBaseChainBaseToken(token common.Address, baseSet map[common.Address]struct{}) bool {
	_, ok := baseSet[token]
	return ok
}

// SyncFromDBPools loads pool data from the DB and registers them in the contract.
// This is faster than factory discovery because pools are already known from the scanner.
func (s *BasePoolSyncer) SyncFromDBPools(ctx context.Context, dbPools []DBPool) error {
	if len(dbPools) == 0 {
		return fmt.Errorf("no DB pools provided")
	}

	logger.Info("Base pool sync from DB started",
		logger.String("contract", s.contractAddr.Hex()),
		logger.Int("db_pools", len(dbPools)),
	)

	// Step 1: Load already-registered pools from contract
	existingPools, err := s.loadRegisteredPools(ctx)
	if err != nil {
		logger.Warn("Failed to load registered Base pools, starting fresh", logger.Err(err))
	} else {
		s.registeredMu.Lock()
		for _, p := range existingPools {
			s.registered[p.Pool] = true
		}
		s.registeredMu.Unlock()
		logger.Info("Loaded existing registered Base pools", logger.Int("count", len(existingPools)))
	}

	// Step 2: Convert DB pools to DiscoveredPool, filter valid ones
	baseSet := make(map[common.Address]bool, len(baseChainBaseTokens))
	for _, t := range baseChainBaseTokens {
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

		if poolAddr == zeroAddr || token0 == zeroAddr || token1 == zeroAddr {
			skippedZero++
			continue
		}

		if token0 == token1 {
			skippedSame++
			continue
		}

		poolType, known := dexNameToPoolType(dp.DEX)
		if !known {
			skippedDex++
			continue
		}

		dec0 := uint8(dp.Token0Decimals)
		dec1 := uint8(dp.Token1Decimals)
		// Use known decimals map before defaulting to 18.
		// USDC/USDT are 6 decimals; defaulting to 18 causes 1e12 mismatch in reserve calculations.
		if dec0 == 0 {
			if knownDec, ok := knownBaseDecimals[token0]; ok {
				dec0 = knownDec
			} else {
				dec0 = 18
			}
		}
		if dec1 == 0 {
			if knownDec, ok := knownBaseDecimals[token1]; ok {
				dec1 = knownDec
			} else {
				dec1 = 18
			}
		}

		// Accept pools with at least one base token (guaranteed good).
		// For non-base-token pools from DB: accept if they have known decimals,
		// since they were previously discovered by the scanner with real data.
		// Skip only if both tokens have unknown decimals (0 before default),
		// which signals a broken or unverified pool.
		if !baseSet[token0] && !baseSet[token1] {
			if dp.Token0Decimals == 0 && dp.Token1Decimals == 0 {
				skippedBase++
				continue
			}
			// DB pool without base token but with valid decimals — accept it.
			// It was discovered by the scanner for a reason (had reserves).
		}

		fee := uint32(dp.FeeBps)
		if fee == 0 {
			fee = 30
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

		if len(toRegister) >= maxBaseTotalRegistered {
			break
		}
	}
	s.registeredMu.RUnlock()

	logger.Info("Filtered Base DB pools for registration",
		logger.Int("total_db", len(dbPools)),
		logger.Int("to_register", len(toRegister)),
		logger.Int("skipped_zero_addr", skippedZero),
		logger.Int("skipped_same_tokens", skippedSame),
		logger.Int("skipped_unknown_dex", skippedDex),
		logger.Int("skipped_no_base_token", skippedBase),
	)

	if len(toRegister) == 0 {
		logger.Info("No new Base pools to register from DB")
		return nil
	}

	// Step 3: Register with retry-per-pool strategy
	registered := s.registerPoolsWithFallback(ctx, toRegister)

	s.registeredMu.RLock()
	finalCount := len(s.registered)
	s.registeredMu.RUnlock()

	logger.Info("Base pool sync from DB complete",
		logger.Int("total_in_contract", finalCount),
		logger.Int("newly_registered", registered),
		logger.Int("attempted", len(toRegister)),
	)

	return nil
}

// PoolReserves holds reserve data returned by V2/Solidly getReserves().
type PoolReserves struct {
	Reserve0 *big.Int
	Reserve1 *big.Int
}

// getPoolReserves queries getReserves() on a V2/Solidly pool to check liquidity.
// Returns nil if the pool cannot be queried (V3 pools, broken pools, etc).
func (s *BasePoolSyncer) getPoolReserves(ctx context.Context, poolAddr common.Address) (*PoolReserves, error) {
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return nil, fmt.Errorf("rate limit for getReserves on %s: %w", poolAddr.Hex(), err)
	}

	data, err := s.getReservesABI.Pack("getReserves")
	if err != nil {
		return nil, fmt.Errorf("pack getReserves for %s: %w", poolAddr.Hex(), err)
	}

	result, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("call getReserves on %s: %w", poolAddr.Hex(), err)
	}

	outputs, err := s.getReservesABI.Methods["getReserves"].Outputs.Unpack(result)
	if err != nil {
		return nil, fmt.Errorf("unpack getReserves for %s: %w", poolAddr.Hex(), err)
	}
	if len(outputs) < 2 {
		return nil, fmt.Errorf("getReserves for %s: expected 2+ outputs, got %d", poolAddr.Hex(), len(outputs))
	}

	r0, ok0 := outputs[0].(*big.Int)
	r1, ok1 := outputs[1].(*big.Int)
	if !ok0 || !ok1 {
		return nil, fmt.Errorf("getReserves for %s: unexpected types r0=%T r1=%T", poolAddr.Hex(), outputs[0], outputs[1])
	}

	return &PoolReserves{Reserve0: r0, Reserve1: r1}, nil
}

// hasMinimumLiquidity checks if a pool has enough reserve to be worth registering.
// For non-base-token pools, we require at least 100 full tokens of each side.
// This is a rough heuristic: 100 tokens * 10^decimals raw units.
func hasMinimumLiquidity(reserves *PoolReserves, dec0, dec1 uint8) bool {
	if reserves == nil || reserves.Reserve0 == nil || reserves.Reserve1 == nil {
		return false
	}
	// Threshold: 100 * 10^decimals (100 full tokens of each side)
	threshold0 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(dec0)+2), nil)
	threshold1 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(dec1)+2), nil)
	return reserves.Reserve0.Cmp(threshold0) >= 0 && reserves.Reserve1.Cmp(threshold1) >= 0
}

// getAerodromeFee queries the actual fee from an Aerodrome/Solidly pool.
// Aerodrome V2 pools expose fee() returning the fee in bps.
// Falls back to defaultFee if the query fails.
func (s *BasePoolSyncer) getAerodromeFee(ctx context.Context, poolAddr common.Address, defaultFee uint32) uint32 {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return defaultFee
	}

	data, err := s.aerodromePoolFeeABI.Pack("fee")
	if err != nil {
		return defaultFee
	}

	out, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: data,
	})
	if err != nil {
		return defaultFee
	}

	results, err := s.aerodromePoolFeeABI.Methods["fee"].Outputs.Unpack(out)
	if err != nil {
		return defaultFee
	}
	if len(results) == 0 {
		return defaultFee
	}

	feeBig, ok := results[0].(*big.Int)
	if !ok {
		return defaultFee
	}

	fee := uint32(feeBig.Uint64())
	if fee == 0 || fee > 10000 {
		return defaultFee
	}

	return fee
}

// queryPoolFee queries a CL pool's fee() function to get the actual fee.
// slipstreamTickSpacingToFee maps Aerodrome Slipstream tick spacing values to
// approximate fees in bps. Tick spacing is NOT a fee — using it directly causes
// massive fee underestimation (e.g., tickSpacing=1 treated as 0.0001% fee when
// real fee is ~0.01%, a 100x error that creates phantom arbitrage opportunities).
func slipstreamTickSpacingToFee(tickSpacing uint32) uint32 {
	switch tickSpacing {
	case 1:
		return 100 // 0.01%
	case 10:
		return 500 // 0.05%
	case 50:
		return 3000 // 0.3%
	case 100:
		return 3000 // 0.3%
	case 200:
		return 10000 // 1%
	default:
		return 3000 // conservative default 0.3%
	}
}

// For Aerodrome Slipstream pools, the factory uses tick spacings for pool lookup,
// but the pool itself stores the actual fee in hundredths of bps (e.g., 500 = 0.05%).
// This method calls pool.fee() which returns uint24.
func (s *BasePoolSyncer) queryPoolFee(ctx context.Context, poolAddr common.Address) (uint64, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.limiter.Wait(callCtx); err != nil {
		return 0, fmt.Errorf("rate limit for pool fee query: %w", err)
	}

	// CL pools expose fee() returning uint24 (hundredths of bps)
	// Use cached aerodromePoolFeeABI instead of re-parsing JSON on every call
	data, err := s.aerodromePoolFeeABI.Pack("fee")
	if err != nil {
		return 0, fmt.Errorf("pack fee call: %w", err)
	}

	result, err := s.evmClient.CallContract(callCtx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: data,
	})
	if err != nil {
		return 0, fmt.Errorf("call fee(): %w", err)
	}

	outputs, err := s.aerodromePoolFeeABI.Methods["fee"].Outputs.Unpack(result)
	if err != nil {
		return 0, fmt.Errorf("unpack fee: %w", err)
	}
	if len(outputs) == 0 {
		return 0, fmt.Errorf("fee() returned empty result")
	}

	// fee() returns uint24, go-ethereum decodes as *big.Int
	feeBig, ok := outputs[0].(*big.Int)
	if !ok {
		return 0, fmt.Errorf("fee result is not *big.Int: %T", outputs[0])
	}

	return feeBig.Uint64(), nil
}

// knownBaseDecimals maps well-known Base token addresses to their decimals.
var knownBaseDecimals = map[common.Address]uint8{
	common.HexToAddress("0x4200000000000000000000000000000000000006"): 18, // WETH
	common.HexToAddress("0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"): 6,  // USDC
	common.HexToAddress("0xd9aAEc86B65D86f6A7B5B1b0c42FFA531710b6CA"): 6,  // USDbC
	common.HexToAddress("0x2Ae3F1Ec7F1F5012CFEab0185bfc7aa3cf0DEC22"): 18, // cbETH
	common.HexToAddress("0x940181a94A35A4569E4529A3CDFb74e38FD98631"): 18, // AERO
	common.HexToAddress("0x50c5725949A6F0c72E6C4a641F24049A917DB0Cb"): 18, // DAI
	common.HexToAddress("0xc1CBa3fCea344f92D9239c08C0568f6F2F0ee452"): 18, // wstETH
	common.HexToAddress("0xB6fe221Fe9EeF5aBa221c348bA20A1Bf5e73624c"): 18, // rETH
	common.HexToAddress("0x4ed4E862860beD51a9570b96d89aF5E1B0Efefed"): 18, // DEGEN
	common.HexToAddress("0x532f27101965dd16442E59d40670FaF5eBB142E4"): 18, // BRETT
	common.HexToAddress("0xcbB7C0000aB88B473b1f5aFd9ef808440eed33Bf"): 8,  // cbBTC
}
