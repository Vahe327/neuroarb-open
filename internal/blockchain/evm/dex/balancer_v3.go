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

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/evm/contracts"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

const (
	DEXTypeBalancer DEXType = "balancer"

	BalancerGasEstimateSwap uint64 = 250000
)

// BalancerV3Client implements DEXClient for Balancer V3.
// Key differences from UniswapV2/V3:
// - All swaps go through a central Vault contract
// - Pool discovery via events from factory contracts
// - Token balances stored in Vault, not in individual pool contracts
// - querySwapSingleTokenExactIn on Router for quotes
// DiscoveredPool represents a pool found during Balancer V3 factory enumeration.
type DiscoveredPool struct {
	PoolAddress common.Address
	Token0      common.Address
	Token1      common.Address
}

type BalancerV3Client struct {
	client      *evm.EVMClient
	name        string
	routerAddr  common.Address
	vaultAddr   common.Address
	factoryAddr common.Address
	routerABI   abi.ABI
	vaultABI    abi.ABI
	factoryABI  abi.ABI
	poolCache   map[string]common.Address
	cacheMu     sync.RWMutex
}

func NewBalancerV3Client(client *evm.EVMClient, name string, router, factory, vault common.Address) (*BalancerV3Client, error) {
	routerABI, err := abi.JSON(strings.NewReader(contracts.BalancerV3RouterABI))
	if err != nil {
		return nil, fmt.Errorf("parse balancer router ABI: %w", err)
	}

	vaultABI, err := abi.JSON(strings.NewReader(contracts.BalancerV3VaultABI))
	if err != nil {
		return nil, fmt.Errorf("parse balancer vault ABI: %w", err)
	}

	factoryABI, err := abi.JSON(strings.NewReader(contracts.BalancerV3PoolFactoryABI))
	if err != nil {
		return nil, fmt.Errorf("parse balancer factory ABI: %w", err)
	}

	logger.Info("Balancer V3 client initialized",
		logger.String("name", name),
		logger.String("router", router.Hex()),
		logger.String("vault", vault.Hex()),
	)

	return &BalancerV3Client{
		client:      client,
		name:        name,
		routerAddr:  router,
		vaultAddr:   vault,
		factoryAddr: factory,
		routerABI:   routerABI,
		vaultABI:    vaultABI,
		factoryABI:  factoryABI,
		poolCache:   make(map[string]common.Address),
	}, nil
}

func (c *BalancerV3Client) GetName() string                   { return c.name }
func (c *BalancerV3Client) GetType() DEXType                  { return DEXTypeBalancer }
func (c *BalancerV3Client) GetFee() int                       { return 30 } // Approximate
func (c *BalancerV3Client) GetRouterAddress() common.Address  { return c.routerAddr }
func (c *BalancerV3Client) GetFactoryAddress() common.Address { return c.factoryAddr }

// GetPairAddress is not directly applicable for Balancer V3 (multi-token pools).
// Returns zero address — use GetPoolTokens() for pool discovery.
func (c *BalancerV3Client) GetPairAddress(_ context.Context, _, _ common.Address) (common.Address, error) {
	return common.Address{}, ErrPairNotFound
}

// GetPoolTokens returns tokens and balances for a pool from the Vault.
// Uses getPoolTokens() for token addresses and getCurrentLiveBalances() for balances.
func (c *BalancerV3Client) GetPoolTokens(ctx context.Context, poolAddr common.Address) ([]common.Address, []*big.Int, error) {
	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, nil, err
	}

	// Step 1: Get token addresses
	tokensData, err := c.vaultABI.Pack("getPoolTokens", poolAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("pack getPoolTokens: %w", err)
	}

	tokensResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.vaultAddr,
		Data: tokensData,
	}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("getPoolTokens call: %w", err)
	}

	tokensOutputs, err := c.vaultABI.Methods["getPoolTokens"].Outputs.Unpack(tokensResult)
	if err != nil {
		return nil, nil, fmt.Errorf("unpack getPoolTokens: %w", err)
	}

	if len(tokensOutputs) == 0 {
		return nil, nil, fmt.Errorf("getPoolTokens: empty outputs")
	}

	tokens, ok := tokensOutputs[0].([]common.Address)
	if !ok {
		return nil, nil, fmt.Errorf("getPoolTokens: invalid tokens type")
	}

	// Step 2: Get current live balances
	balancesData, err := c.vaultABI.Pack("getCurrentLiveBalances", poolAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("pack getCurrentLiveBalances: %w", err)
	}

	balancesResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.vaultAddr,
		Data: balancesData,
	}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("getCurrentLiveBalances call: %w", err)
	}

	balancesOutputs, err := c.vaultABI.Methods["getCurrentLiveBalances"].Outputs.Unpack(balancesResult)
	if err != nil {
		return nil, nil, fmt.Errorf("unpack getCurrentLiveBalances: %w", err)
	}

	if len(balancesOutputs) == 0 {
		return nil, nil, fmt.Errorf("getCurrentLiveBalances: empty outputs")
	}

	balances, ok := balancesOutputs[0].([]*big.Int)
	if !ok {
		return nil, nil, fmt.Errorf("getCurrentLiveBalances: invalid balances type")
	}

	return tokens, balances, nil
}

// GetReserves returns reserves for a 2-token pool.
func (c *BalancerV3Client) GetReserves(ctx context.Context, poolAddress common.Address) (*Reserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_reserves_balancer", time.Since(start))
	}()

	tokens, balances, err := c.GetPoolTokens(ctx, poolAddress)
	if err != nil {
		return nil, err
	}

	if len(tokens) < 2 || len(balances) < 2 {
		return nil, fmt.Errorf("pool has fewer than 2 tokens")
	}

	return &Reserves{
		Token0:      tokens[0],
		Token1:      tokens[1],
		Reserve0:    balances[0],
		Reserve1:    balances[1],
		PairAddress: poolAddress,
		Fee:         30, // Balancer typical fee
		Timestamp:   time.Now(),
	}, nil
}

// GetPrice queries the Router for a swap quote.
func (c *BalancerV3Client) GetPrice(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (*big.Int, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "quote_balancer", time.Since(start))
	}()

	// querySwapSingleTokenExactIn requires a known pool
	// For now, this requires the caller to set up pool addresses
	return nil, fmt.Errorf("balancer GetPrice requires pool address; use EstimateSwapWithPool instead")
}

// EstimateSwapWithPool estimates swap for a specific pool using Router.querySwapSingleTokenExactIn.
func (c *BalancerV3Client) EstimateSwapWithPool(ctx context.Context, pool, tokenIn, tokenOut common.Address, amountIn *big.Int, sender common.Address) (*big.Int, error) {
	data, err := c.routerABI.Pack("querySwapSingleTokenExactIn",
		pool, tokenIn, tokenOut, amountIn, sender, []byte{},
	)
	if err != nil {
		return nil, fmt.Errorf("pack querySwapSingleTokenExactIn: %w", err)
	}

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.routerAddr,
		Data: data,
	}, nil)
	if err != nil {
		return nil, err
	}

	if len(result) < 32 {
		return nil, fmt.Errorf("invalid balancer quote response")
	}

	return new(big.Int).SetBytes(result[:32]), nil
}

func (c *BalancerV3Client) EstimateSwap(_ context.Context, _ *SwapParams) (*SwapEstimate, error) {
	return nil, fmt.Errorf("balancer EstimateSwap requires pool address")
}

func (c *BalancerV3Client) BuildSwapTx(_ context.Context, _ *SwapParams) (*types.Transaction, error) {
	return nil, fmt.Errorf("balancer BuildSwapTx: use contract executor instead")
}

// DiscoverPools enumerates all pools from the factory and returns 2-token pools.
func (c *BalancerV3Client) DiscoverPools(ctx context.Context) ([]DiscoveredPool, error) {
	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, err
	}

	// Step 1: Get pool count from factory
	countData, err := c.factoryABI.Pack("getPoolCount")
	if err != nil {
		return nil, fmt.Errorf("pack getPoolCount: %w", err)
	}

	countResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: countData,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("getPoolCount call: %w", err)
	}

	if len(countResult) < 32 {
		return nil, fmt.Errorf("getPoolCount: result too short")
	}

	poolCount := new(big.Int).SetBytes(countResult[:32]).Uint64()
	if poolCount == 0 {
		return nil, nil
	}

	// Cap at 500 to limit RPC calls
	if poolCount > 500 {
		poolCount = 500
	}

	logger.Info("Balancer V3 factory pool count",
		logger.String("factory", c.factoryAddr.Hex()),
		logger.Uint64("count", poolCount),
	)

	// Step 2: Get pool addresses in range
	rangeData, err := c.factoryABI.Pack("getPoolsInRange", big.NewInt(0), new(big.Int).SetUint64(poolCount))
	if err != nil {
		return nil, fmt.Errorf("pack getPoolsInRange: %w", err)
	}

	rangeResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: rangeData,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("getPoolsInRange call: %w", err)
	}

	rangeOutputs, err := c.factoryABI.Methods["getPoolsInRange"].Outputs.Unpack(rangeResult)
	if err != nil {
		return nil, fmt.Errorf("unpack getPoolsInRange: %w", err)
	}

	if len(rangeOutputs) == 0 {
		return nil, nil
	}

	poolAddrs, ok := rangeOutputs[0].([]common.Address)
	if !ok {
		return nil, fmt.Errorf("getPoolsInRange: invalid type")
	}

	// Step 3: For each pool, get tokens from Vault and keep only 2-token pools
	var discovered []DiscoveredPool
	for _, poolAddr := range poolAddrs {
		tokensCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		tokens, _, err := c.GetPoolTokens(tokensCtx, poolAddr)
		cancel()
		if err != nil {
			continue
		}

		if len(tokens) == 2 {
			discovered = append(discovered, DiscoveredPool{
				PoolAddress: poolAddr,
				Token0:      tokens[0],
				Token1:      tokens[1],
			})
		}
	}

	return discovered, nil
}
