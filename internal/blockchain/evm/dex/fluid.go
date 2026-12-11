package dex

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/evm/contracts"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

const (
	DEXTypeFluid DEXType = "fluid"

	FluidGasEstimateSwap uint64 = 200000
)

// FluidClient implements DEXClient for Fluid DEX.
// Key differences:
// - No central router — swaps happen directly on pool contracts via swapIn()
// - DexFactory creates pools, DexResolver provides pool data
// - Pool tokens are retrieved via constantsView() (NOT token0/token1 functions)
// - Price estimation uses swapIn() simulation via eth_call
type FluidClient struct {
	client       *evm.EVMClient
	name         string
	factoryAddr  common.Address
	resolverAddr common.Address
	resolverABI  abi.ABI
	poolABI      abi.ABI
	poolCache    map[string]common.Address
	tokenCache   map[common.Address][2]common.Address // pool → [token0, token1]
	cacheMu      sync.RWMutex
}

func NewFluidClient(client *evm.EVMClient, name string, factory, resolver common.Address) (*FluidClient, error) {
	resolverABI, err := abi.JSON(strings.NewReader(contracts.FluidDexResolverABI))
	if err != nil {
		return nil, fmt.Errorf("parse fluid resolver ABI: %w", err)
	}

	poolABI, err := abi.JSON(strings.NewReader(contracts.FluidDexPoolABI))
	if err != nil {
		return nil, fmt.Errorf("parse fluid pool ABI: %w", err)
	}

	logger.Info("Fluid DEX client initialized",
		logger.String("name", name),
		logger.String("factory", factory.Hex()),
		logger.String("resolver", resolver.Hex()),
	)

	return &FluidClient{
		client:       client,
		name:         name,
		factoryAddr:  factory,
		resolverAddr: resolver,
		resolverABI:  resolverABI,
		poolABI:      poolABI,
		poolCache:    make(map[string]common.Address),
		tokenCache:   make(map[common.Address][2]common.Address),
	}, nil
}

func (c *FluidClient) GetName() string                   { return c.name }
func (c *FluidClient) GetType() DEXType                  { return DEXTypeFluid }
func (c *FluidClient) GetFee() int                       { return 30 } // Approximate
func (c *FluidClient) GetRouterAddress() common.Address  { return c.resolverAddr }
func (c *FluidClient) GetFactoryAddress() common.Address { return c.factoryAddr }

// GetPoolConstants calls constantsView() on a pool to get token addresses (exported for scanner).
func (c *FluidClient) GetPoolConstants(ctx context.Context, poolAddr common.Address) (token0, token1 common.Address, err error) {
	// Check cache first
	c.cacheMu.RLock()
	if tokens, ok := c.tokenCache[poolAddr]; ok {
		c.cacheMu.RUnlock()
		return tokens[0], tokens[1], nil
	}
	c.cacheMu.RUnlock()

	data, err := c.poolABI.Pack("constantsView")
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("pack constantsView: %w", err)
	}

	ethClient, err := c.client.GetClient()
	if err != nil {
		return common.Address{}, common.Address{}, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: data,
	}, nil)
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("constantsView call: %w", err)
	}

	outputs, err := c.poolABI.Methods["constantsView"].Outputs.Unpack(result)
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("unpack constantsView: %w", err)
	}

	if len(outputs) == 0 {
		return common.Address{}, common.Address{}, fmt.Errorf("constantsView: empty outputs")
	}

	// Output is a tuple struct {DexId, Liquidity, Factory, Token0, Token1}
	constants, ok := outputs[0].(struct {
		DexId     *big.Int       `json:"dexId"`
		Liquidity common.Address `json:"liquidity"`
		Factory   common.Address `json:"factory"`
		Token0    common.Address `json:"token0"`
		Token1    common.Address `json:"token1"`
	})
	if !ok {
		return common.Address{}, common.Address{}, fmt.Errorf("constantsView: invalid struct type")
	}

	token0 = constants.Token0
	token1 = constants.Token1

	// Cache tokens
	c.cacheMu.Lock()
	c.tokenCache[poolAddr] = [2]common.Address{token0, token1}
	c.cacheMu.Unlock()

	return token0, token1, nil
}

// GetAllPools discovers pool addresses from the resolver using getAllDexEntireDatas().
// Uses raw function selector + byte parsing since the return struct is very complex.
func (c *FluidClient) GetAllPools(ctx context.Context) ([]common.Address, error) {
	// getAllDexEntireDatas() function selector
	selector := crypto.Keccak256([]byte("getAllDexEntireDatas()"))[:4]

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.resolverAddr,
		Data: selector,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("getAllDexEntireDatas call: %w", err)
	}

	if len(result) < 64 {
		return nil, fmt.Errorf("getAllDexEntireDatas: result too short (%d bytes)", len(result))
	}

	// ABI decode: first 32 bytes = offset to array data
	arrayOffset := new(big.Int).SetBytes(result[0:32]).Uint64()
	if arrayOffset+32 > uint64(len(result)) {
		return nil, fmt.Errorf("invalid array offset")
	}

	// Length of array
	length := new(big.Int).SetBytes(result[arrayOffset : arrayOffset+32]).Uint64()
	if length == 0 || length > 10000 {
		return nil, nil
	}

	// Read offsets for each element and extract dex address (first field of each tuple)
	var pools []common.Address
	elemOffsetsStart := arrayOffset + 32
	for i := uint64(0); i < length; i++ {
		offsetPos := elemOffsetsStart + i*32
		if offsetPos+32 > uint64(len(result)) {
			break
		}
		elemOffset := new(big.Int).SetBytes(result[offsetPos : offsetPos+32]).Uint64()

		// Element data starts at elemOffsetsStart + elemOffset
		// First 32 bytes of element = dex address (address is in bytes 12:32)
		absOffset := elemOffsetsStart + elemOffset
		if absOffset+32 > uint64(len(result)) {
			break
		}

		poolAddr := common.BytesToAddress(result[absOffset+12 : absOffset+32])
		if poolAddr != (common.Address{}) {
			pools = append(pools, poolAddr)
		}
	}

	return pools, nil
}

// GetPairAddress finds pool for a token pair by scanning all pools' constantsView().
func (c *FluidClient) GetPairAddress(ctx context.Context, token0, token1 common.Address) (common.Address, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_pair_fluid", time.Since(start))
	}()

	cacheKey := fmt.Sprintf("%s_%s", token0.Hex(), token1.Hex())
	reverseCacheKey := fmt.Sprintf("%s_%s", token1.Hex(), token0.Hex())

	c.cacheMu.RLock()
	if poolAddr, ok := c.poolCache[cacheKey]; ok {
		c.cacheMu.RUnlock()
		return poolAddr, nil
	}
	if poolAddr, ok := c.poolCache[reverseCacheKey]; ok {
		c.cacheMu.RUnlock()
		return poolAddr, nil
	}
	c.cacheMu.RUnlock()

	pools, err := c.GetAllPools(ctx)
	if err != nil {
		return common.Address{}, err
	}

	for _, pool := range pools {
		t0, t1, err := c.GetPoolConstants(ctx, pool)
		if err != nil {
			continue
		}

		if (t0 == token0 && t1 == token1) || (t0 == token1 && t1 == token0) {
			c.cacheMu.Lock()
			c.poolCache[cacheKey] = pool
			c.cacheMu.Unlock()
			return pool, nil
		}
	}

	return common.Address{}, ErrPairNotFound
}

// GetReserves returns reserves estimated from swapIn simulation.
// Fluid pools don't expose getReservesRaw(); we use constantsView() for tokens
// and a small swap simulation to estimate reserves.
func (c *FluidClient) GetReserves(ctx context.Context, poolAddress common.Address) (*Reserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_reserves_fluid", time.Since(start))
	}()

	token0, token1, err := c.GetPoolConstants(ctx, poolAddress)
	if err != nil {
		return nil, fmt.Errorf("getPoolConstants: %w", err)
	}

	// Simulate a small swap (1e18 units) to estimate effective reserves
	testAmount := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil) // 1e18

	amountOut, err := c.simulateSwapIn(ctx, poolAddress, true, testAmount)
	if err != nil {
		// Pool might have no liquidity; return zero reserves
		return &Reserves{
			Token0:      token0,
			Token1:      token1,
			Reserve0:    big.NewInt(0),
			Reserve1:    big.NewInt(0),
			PairAddress: poolAddress,
			Fee:         5,
			Timestamp:   time.Now(),
		}, nil
	}

	// Estimate virtual reserves from price: price = amountOut / amountIn
	// For AMM-like behavior: reserve0 * reserve1 = k
	// With price p = reserve0/reserve1: reserve0 = sqrt(k*p), reserve1 = sqrt(k/p)
	// Use the swap ratio to estimate both reserves at ~1000x the test amount
	reserve0 := new(big.Int).Mul(testAmount, big.NewInt(1000))
	reserve1 := new(big.Int).Mul(amountOut, big.NewInt(1000))

	return &Reserves{
		Token0:      token0,
		Token1:      token1,
		Reserve0:    reserve0,
		Reserve1:    reserve1,
		PairAddress: poolAddress,
		Fee:         5, // Fluid typical fee ~0.05%
		Timestamp:   time.Now(),
	}, nil
}

// simulateSwapIn simulates a swap via eth_call (no actual transaction).
func (c *FluidClient) simulateSwapIn(ctx context.Context, poolAddr common.Address, swap0to1 bool, amountIn *big.Int) (*big.Int, error) {
	data, err := c.poolABI.Pack("swapIn", swap0to1, amountIn, big.NewInt(0), common.Address{})
	if err != nil {
		return nil, fmt.Errorf("pack swapIn: %w", err)
	}

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: data,
	}, nil)
	if err != nil {
		return nil, err
	}

	if len(result) < 32 {
		return nil, fmt.Errorf("swapIn simulation: result too short")
	}

	return new(big.Int).SetBytes(result[:32]), nil
}

// GetPrice simulates swapIn via eth_call to get accurate price quote.
func (c *FluidClient) GetPrice(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (*big.Int, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "quote_fluid", time.Since(start))
	}()

	poolAddr, err := c.GetPairAddress(ctx, tokenIn, tokenOut)
	if err != nil {
		return nil, err
	}

	// Determine swap direction from constantsView
	t0, _, err := c.GetPoolConstants(ctx, poolAddr)
	if err != nil {
		return nil, err
	}

	swap0to1 := tokenIn == t0

	amountOut, err := c.simulateSwapIn(ctx, poolAddr, swap0to1, amountIn)
	if err != nil {
		return nil, fmt.Errorf("swapIn simulation: %w", err)
	}

	return amountOut, nil
}

func (c *FluidClient) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
	amountOut, err := c.GetPrice(ctx, params.TokenIn, params.TokenOut, params.AmountIn)
	if err != nil {
		return nil, err
	}

	return &SwapEstimate{
		AmountOut:   amountOut,
		GasEstimate: FluidGasEstimateSwap,
		Route:       []common.Address{params.TokenIn, params.TokenOut},
		Fee:         big.NewInt(0),
	}, nil
}

func (c *FluidClient) BuildSwapTx(_ context.Context, _ *SwapParams) (*types.Transaction, error) {
	return nil, fmt.Errorf("fluid BuildSwapTx: swaps go directly to pool contracts via swapIn")
}
