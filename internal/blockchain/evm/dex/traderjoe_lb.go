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
	DEXTypeLB DEXType = "lb"

	LBGasEstimateSwap uint64 = 250000
)

// TraderJoeLBClient implements DEXClient for Trader Joe Liquidity Book.
// LB uses bins instead of ticks for concentrated liquidity.
// Key differences from V2:
// - getReserves() returns (uint128 reserveX, uint128 reserveY) — direct reserves
// - getTokenX()/getTokenY() instead of token0()/token1()
// - Uses binStep for fee calculation instead of fixed fee
type TraderJoeLBClient struct {
	client      *evm.EVMClient
	name        string
	routerAddr  common.Address
	factoryAddr common.Address
	quoterAddr  common.Address
	routerABI   abi.ABI
	factoryABI  abi.ABI
	quoterABI   abi.ABI
	pairABI     abi.ABI
	pairCache   map[string]common.Address
	cacheMu     sync.RWMutex
}

func NewTraderJoeLBClient(client *evm.EVMClient, name string, router, factory, quoter common.Address) (*TraderJoeLBClient, error) {
	routerABI, err := abi.JSON(strings.NewReader(contracts.LBRouterABI))
	if err != nil {
		return nil, fmt.Errorf("parse LB router ABI: %w", err)
	}

	factoryABI, err := abi.JSON(strings.NewReader(contracts.LBFactoryABI))
	if err != nil {
		return nil, fmt.Errorf("parse LB factory ABI: %w", err)
	}

	quoterABI, err := abi.JSON(strings.NewReader(contracts.LBQuoterABI))
	if err != nil {
		return nil, fmt.Errorf("parse LB quoter ABI: %w", err)
	}

	pairABI, err := abi.JSON(strings.NewReader(contracts.LBPairABI))
	if err != nil {
		return nil, fmt.Errorf("parse LB pair ABI: %w", err)
	}

	logger.Info("Trader Joe LB client initialized",
		logger.String("name", name),
		logger.String("router", router.Hex()),
		logger.String("factory", factory.Hex()),
		logger.String("quoter", quoter.Hex()),
	)

	return &TraderJoeLBClient{
		client:      client,
		name:        name,
		routerAddr:  router,
		factoryAddr: factory,
		quoterAddr:  quoter,
		routerABI:   routerABI,
		factoryABI:  factoryABI,
		quoterABI:   quoterABI,
		pairABI:     pairABI,
		pairCache:   make(map[string]common.Address),
	}, nil
}

func (c *TraderJoeLBClient) GetName() string                   { return c.name }
func (c *TraderJoeLBClient) GetType() DEXType                  { return DEXTypeLB }
func (c *TraderJoeLBClient) GetFee() int                       { return 0 } // Dynamic per bin step
func (c *TraderJoeLBClient) GetRouterAddress() common.Address  { return c.routerAddr }
func (c *TraderJoeLBClient) GetFactoryAddress() common.Address { return c.factoryAddr }

// GetPairAddress finds the best LB pair for a token pair using factory.getAllLBPairs.
func (c *TraderJoeLBClient) GetPairAddress(ctx context.Context, token0, token1 common.Address) (common.Address, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_pair_lb", time.Since(start))
	}()

	cacheKey := fmt.Sprintf("%s_%s", token0.Hex(), token1.Hex())
	reverseCacheKey := fmt.Sprintf("%s_%s", token1.Hex(), token0.Hex())

	c.cacheMu.RLock()
	if pairAddr, ok := c.pairCache[cacheKey]; ok {
		c.cacheMu.RUnlock()
		return pairAddr, nil
	}
	if pairAddr, ok := c.pairCache[reverseCacheKey]; ok {
		c.cacheMu.RUnlock()
		return pairAddr, nil
	}
	c.cacheMu.RUnlock()

	data, err := c.factoryABI.Pack("getAllLBPairs", token0, token1)
	if err != nil {
		return common.Address{}, fmt.Errorf("pack getAllLBPairs: %w", err)
	}

	ethClient, err := c.client.GetClient()
	if err != nil {
		return common.Address{}, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: data,
	}, nil)
	if err != nil {
		return common.Address{}, err
	}

	// Parse ABI-encoded dynamic array of LBPairInformation tuples
	outputs, err := c.factoryABI.Methods["getAllLBPairs"].Outputs.Unpack(result)
	if err != nil {
		return common.Address{}, fmt.Errorf("unpack getAllLBPairs: %w", err)
	}

	if len(outputs) == 0 {
		return common.Address{}, ErrPairNotFound
	}

	// The output is an array of structs
	type lbPairInfo struct {
		BinStep           uint16
		LBPair            common.Address
		CreatedByOwner    bool
		IgnoredForRouting bool
	}

	pairs, ok := outputs[0].([]struct {
		BinStep           uint16         `json:"binStep"`
		LBPair            common.Address `json:"LBPair"`
		CreatedByOwner    bool           `json:"createdByOwner"`
		IgnoredForRouting bool           `json:"ignoredForRouting"`
	})
	if !ok || len(pairs) == 0 {
		return common.Address{}, ErrPairNotFound
	}

	// Find first non-ignored pair
	var bestPair common.Address
	for _, p := range pairs {
		if !p.IgnoredForRouting && p.LBPair != (common.Address{}) {
			bestPair = p.LBPair
			break
		}
	}
	if bestPair == (common.Address{}) {
		// If all are ignored, use the first one anyway
		bestPair = pairs[0].LBPair
	}

	if bestPair == (common.Address{}) {
		return common.Address{}, ErrPairNotFound
	}

	c.cacheMu.Lock()
	c.pairCache[cacheKey] = bestPair
	c.cacheMu.Unlock()

	return bestPair, nil
}

// GetReserves returns direct reserves from LBPair.getReserves().
func (c *TraderJoeLBClient) GetReserves(ctx context.Context, pairAddress common.Address) (*Reserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_reserves_lb", time.Since(start))
	}()

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, err
	}

	// Get tokenX
	tokenXData, err := c.pairABI.Pack("getTokenX")
	if err != nil {
		return nil, fmt.Errorf("pack getTokenX: %w", err)
	}
	tokenXResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{To: &pairAddress, Data: tokenXData}, nil)
	if err != nil {
		return nil, err
	}
	tokenX := common.BytesToAddress(tokenXResult[12:32])

	// Get tokenY
	tokenYData, err := c.pairABI.Pack("getTokenY")
	if err != nil {
		return nil, fmt.Errorf("pack getTokenY: %w", err)
	}
	tokenYResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{To: &pairAddress, Data: tokenYData}, nil)
	if err != nil {
		return nil, err
	}
	tokenY := common.BytesToAddress(tokenYResult[12:32])

	// Get reserves
	reservesData, err := c.pairABI.Pack("getReserves")
	if err != nil {
		return nil, fmt.Errorf("pack getReserves: %w", err)
	}
	reservesResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{To: &pairAddress, Data: reservesData}, nil)
	if err != nil {
		return nil, err
	}

	if len(reservesResult) < 64 {
		return nil, fmt.Errorf("getReserves: result too short (%d bytes)", len(reservesResult))
	}

	reserveX := new(big.Int).SetBytes(reservesResult[0:32])
	reserveY := new(big.Int).SetBytes(reservesResult[32:64])

	// Get binStep for fee calculation: fee ≈ binStep (in basis points / 100)
	binStepData, err := c.pairABI.Pack("getBinStep")
	if err != nil {
		return nil, fmt.Errorf("pack getBinStep: %w", err)
	}
	binStepResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{To: &pairAddress, Data: binStepData}, nil)
	feeBps := 30 // default
	if err == nil && len(binStepResult) >= 32 {
		binStep := new(big.Int).SetBytes(binStepResult).Int64()
		// LB fee ≈ baseFee + variableFee. baseFee = binStep * baseFactor / 1e4.
		// For simplicity, approximate fee as binStep bps (conservative estimate)
		if binStep > 0 && binStep < 1000 {
			feeBps = int(binStep)
		}
	}

	return &Reserves{
		Token0:      tokenX,
		Token1:      tokenY,
		Reserve0:    reserveX,
		Reserve1:    reserveY,
		PairAddress: pairAddress,
		Fee:         feeBps,
		Timestamp:   time.Now(),
	}, nil
}

// GetPairTokens returns tokenX and tokenY addresses for an LB pair
func (c *TraderJoeLBClient) GetPairTokens(ctx context.Context, pairAddress common.Address) (common.Address, common.Address, error) {
	ethClient, err := c.client.GetClient()
	if err != nil {
		return common.Address{}, common.Address{}, err
	}

	// tokenX
	tokenXData, err := c.pairABI.Pack("getTokenX")
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("pack getTokenX: %w", err)
	}
	tokenXResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{To: &pairAddress, Data: tokenXData}, nil)
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	tokenX := common.BytesToAddress(tokenXResult[12:32])

	// tokenY
	tokenYData, err := c.pairABI.Pack("getTokenY")
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("pack getTokenY: %w", err)
	}
	tokenYResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{To: &pairAddress, Data: tokenYData}, nil)
	if err != nil {
		return common.Address{}, common.Address{}, err
	}
	tokenY := common.BytesToAddress(tokenYResult[12:32])

	if tokenX == (common.Address{}) || tokenY == (common.Address{}) {
		return common.Address{}, common.Address{}, ErrPairNotFound
	}

	return tokenX, tokenY, nil
}

// GetPrice uses LBQuoter.findBestPathFromAmountIn for quotes.
func (c *TraderJoeLBClient) GetPrice(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (*big.Int, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "quote_lb", time.Since(start))
	}()

	route := []common.Address{tokenIn, tokenOut}

	// amountIn must be uint128 for LB quoter
	maxU128 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
	amountInU128 := new(big.Int).Set(amountIn)
	if amountInU128.Cmp(maxU128) > 0 {
		amountInU128 = maxU128
	}

	data, err := c.quoterABI.Pack("findBestPathFromAmountIn", route, amountInU128)
	if err != nil {
		return nil, fmt.Errorf("pack findBestPathFromAmountIn: %w", err)
	}

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.quoterAddr,
		Data: data,
	}, nil)
	if err != nil {
		return nil, err
	}

	// Unpack the Quote struct
	outputs, err := c.quoterABI.Methods["findBestPathFromAmountIn"].Outputs.Unpack(result)
	if err != nil {
		return nil, fmt.Errorf("unpack findBestPathFromAmountIn: %w", err)
	}

	if len(outputs) == 0 {
		return nil, fmt.Errorf("empty LB quoter response")
	}

	// The output is a Quote struct with amounts array
	// versions is uint8[] (enum Version { V1, V2, V2_1, V2_2 })
	quote, ok := outputs[0].(struct {
		Route                         []common.Address `json:"route"`
		Pairs                         []common.Address `json:"pairs"`
		BinSteps                      []*big.Int       `json:"binSteps"`
		Versions                      []uint8          `json:"versions"`
		Amounts                       []*big.Int       `json:"amounts"`
		VirtualAmountsWithoutSlippage []*big.Int       `json:"virtualAmountsWithoutSlippage"`
		Fees                          []*big.Int       `json:"fees"`
	})
	if !ok {
		return nil, fmt.Errorf("invalid LB quote struct type")
	}

	// amounts[last] is the output amount
	if len(quote.Amounts) < 2 {
		return nil, ErrNoLiquidity
	}

	amountOut := quote.Amounts[len(quote.Amounts)-1]
	if amountOut == nil || amountOut.Sign() <= 0 {
		return nil, ErrNoLiquidity
	}

	return amountOut, nil
}

func (c *TraderJoeLBClient) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
	amountOut, err := c.GetPrice(ctx, params.TokenIn, params.TokenOut, params.AmountIn)
	if err != nil {
		return nil, err
	}

	poolAddr, err := c.GetPairAddress(ctx, params.TokenIn, params.TokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, poolAddr)
	if err != nil {
		return nil, err
	}

	priceImpact := CalculatePriceImpact(params.AmountIn, amountOut, reserves.Reserve0, reserves.Reserve1)

	return &SwapEstimate{
		AmountOut:   amountOut,
		PriceImpact: priceImpact,
		GasEstimate: LBGasEstimateSwap,
		Route:       []common.Address{params.TokenIn, params.TokenOut},
		Fee:         big.NewInt(0), // Included in amountOut
	}, nil
}

func (c *TraderJoeLBClient) BuildSwapTx(_ context.Context, _ *SwapParams) (*types.Transaction, error) {
	// LB router swap requires path struct with binSteps and versions
	// For now, use the quoter + manual path construction
	return nil, fmt.Errorf("LB BuildSwapTx: use contract executor instead")
}

// GetNumberOfLBPairs returns total pair count from factory.
func (c *TraderJoeLBClient) GetNumberOfLBPairs(ctx context.Context) (int64, error) {
	data, err := c.factoryABI.Pack("getNumberOfLBPairs")
	if err != nil {
		return 0, err
	}

	ethClient, err := c.client.GetClient()
	if err != nil {
		return 0, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: data,
	}, nil)
	if err != nil {
		return 0, err
	}

	return new(big.Int).SetBytes(result).Int64(), nil
}

// GetLBPairAtIndex returns pair address at given index.
func (c *TraderJoeLBClient) GetLBPairAtIndex(ctx context.Context, index int64) (common.Address, error) {
	data, err := c.factoryABI.Pack("getLBPairAtIndex", big.NewInt(index))
	if err != nil {
		return common.Address{}, err
	}

	ethClient, err := c.client.GetClient()
	if err != nil {
		return common.Address{}, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: data,
	}, nil)
	if err != nil {
		return common.Address{}, err
	}

	if len(result) < 32 {
		return common.Address{}, ErrPairNotFound
	}

	return common.BytesToAddress(result[12:32]), nil
}
