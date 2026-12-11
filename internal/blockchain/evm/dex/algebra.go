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
	DEXTypeAlgebra DEXType = "algebra"

	AlgebraGasEstimateSwap uint64 = 200000
)

// AlgebraClient implements DEXClient for Algebra-based DEXes (Camelot V3/V4).
// Key differences from UniswapV3:
// - Factory: poolByPair(tokenA, tokenB) — no fee param (dynamic fee per pool)
// - Pool: globalState() instead of slot0() — returns (sqrtPrice, tick, fee, ...)
// - Quoter: quoteExactInputSingle(tokenIn, tokenOut, amountIn, limitSqrtPrice) — no fee param
type AlgebraClient struct {
	client      *evm.EVMClient
	name        string
	routerAddr  common.Address
	factoryAddr common.Address
	quoterAddr  common.Address
	routerABI   abi.ABI
	factoryABI  abi.ABI
	quoterABI   abi.ABI
	poolABI     abi.ABI
	poolCache   map[string]common.Address
	cacheMu     sync.RWMutex
}

func NewAlgebraClient(client *evm.EVMClient, name string, router, factory, quoter common.Address) (*AlgebraClient, error) {
	routerABI, err := abi.JSON(strings.NewReader(contracts.AlgebraRouterABI))
	if err != nil {
		return nil, fmt.Errorf("parse algebra router ABI: %w", err)
	}

	factoryABI, err := abi.JSON(strings.NewReader(contracts.AlgebraFactoryABI))
	if err != nil {
		return nil, fmt.Errorf("parse algebra factory ABI: %w", err)
	}

	quoterABI, err := abi.JSON(strings.NewReader(contracts.AlgebraQuoterABI))
	if err != nil {
		return nil, fmt.Errorf("parse algebra quoter ABI: %w", err)
	}

	poolABI, err := abi.JSON(strings.NewReader(contracts.AlgebraPoolABI))
	if err != nil {
		return nil, fmt.Errorf("parse algebra pool ABI: %w", err)
	}

	logger.Info("Algebra client initialized",
		logger.String("name", name),
		logger.String("router", router.Hex()),
		logger.String("factory", factory.Hex()),
		logger.String("quoter", quoter.Hex()),
	)

	return &AlgebraClient{
		client:      client,
		name:        name,
		routerAddr:  router,
		factoryAddr: factory,
		quoterAddr:  quoter,
		routerABI:   routerABI,
		factoryABI:  factoryABI,
		quoterABI:   quoterABI,
		poolABI:     poolABI,
		poolCache:   make(map[string]common.Address),
	}, nil
}

func (c *AlgebraClient) GetName() string                   { return c.name }
func (c *AlgebraClient) GetType() DEXType                  { return DEXTypeAlgebra }
func (c *AlgebraClient) GetFee() int                       { return 0 } // Dynamic per pool
func (c *AlgebraClient) GetRouterAddress() common.Address  { return c.routerAddr }
func (c *AlgebraClient) GetFactoryAddress() common.Address { return c.factoryAddr }

// GetPairAddress returns pool via factory.poolByPair(tokenA, tokenB) — no fee parameter.
func (c *AlgebraClient) GetPairAddress(ctx context.Context, token0, token1 common.Address) (common.Address, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_pool_algebra", time.Since(start))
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

	data, err := c.factoryABI.Pack("poolByPair", token0, token1)
	if err != nil {
		return common.Address{}, fmt.Errorf("pack poolByPair: %w", err)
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

	poolAddr := common.BytesToAddress(result[12:32])
	if poolAddr == (common.Address{}) {
		return common.Address{}, ErrPairNotFound
	}

	c.cacheMu.Lock()
	c.poolCache[cacheKey] = poolAddr
	c.cacheMu.Unlock()

	return poolAddr, nil
}

// getPoolGlobalState returns sqrtPriceX96, tick, feeZto (token0→token1 fee) from pool's globalState().
// Algebra v1.9 globalState returns 8 values:
// uint160 price, int24 tick, uint16 feeZto, uint16 feeOtz, uint16 timepointIndex,
// uint8 communityFeeToken0, uint8 communityFeeToken1, bool unlocked
func (c *AlgebraClient) getPoolGlobalState(ctx context.Context, poolAddr common.Address) (sqrtPriceX96 *big.Int, tick *big.Int, fee uint16, err error) {
	data, err := c.poolABI.Pack("globalState")
	if err != nil {
		return nil, nil, 0, fmt.Errorf("pack globalState: %w", err)
	}

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, nil, 0, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: data,
	}, nil)
	if err != nil {
		return nil, nil, 0, err
	}

	// globalState returns 8 values: 8 x 32 bytes = 256 bytes minimum
	if len(result) < 128 {
		return nil, nil, 0, fmt.Errorf("globalState: result too short (%d bytes)", len(result))
	}

	sqrtPriceX96 = new(big.Int).SetBytes(result[0:32])
	tick = new(big.Int).SetBytes(result[32:64])
	// tick is int24, sign-extend if needed
	if tick.Bit(23) == 1 {
		tick.Sub(tick, new(big.Int).Lsh(big.NewInt(1), 24))
	}
	// feeZto = fee from token0 to token1 (result[64:96])
	feeZto := uint16(new(big.Int).SetBytes(result[64:96]).Uint64())
	// feeOtz = fee from token1 to token0 (result[96:128])
	// We return feeZto as the default fee; caller can use direction-specific fee if needed
	fee = feeZto

	return sqrtPriceX96, tick, fee, nil
}

func (c *AlgebraClient) getPoolLiquidity(ctx context.Context, poolAddr common.Address) (*big.Int, error) {
	data, err := c.poolABI.Pack("liquidity")
	if err != nil {
		return nil, err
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

	return new(big.Int).SetBytes(result), nil
}

// GetReserves returns virtual reserves computed from sqrtPriceX96 + liquidity (same math as V3).
func (c *AlgebraClient) GetReserves(ctx context.Context, pairAddress common.Address) (*Reserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_reserves_algebra", time.Since(start))
	}()

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, err
	}

	// Get token0
	token0Data, err := c.poolABI.Pack("token0")
	if err != nil {
		return nil, fmt.Errorf("pack token0: %w", err)
	}
	token0Result, err := ethClient.CallContract(ctx, ethereum.CallMsg{To: &pairAddress, Data: token0Data}, nil)
	if err != nil {
		return nil, err
	}
	token0 := common.BytesToAddress(token0Result[12:32])

	// Get token1
	token1Data, err := c.poolABI.Pack("token1")
	if err != nil {
		return nil, fmt.Errorf("pack token1: %w", err)
	}
	token1Result, err := ethClient.CallContract(ctx, ethereum.CallMsg{To: &pairAddress, Data: token1Data}, nil)
	if err != nil {
		return nil, err
	}
	token1 := common.BytesToAddress(token1Result[12:32])

	// Get globalState (sqrtPrice + fee)
	sqrtPriceX96, _, fee, err := c.getPoolGlobalState(ctx, pairAddress)
	if err != nil {
		sqrtPriceX96 = big.NewInt(0)
		fee = 0
	}

	// Get liquidity
	liquidity, err := c.getPoolLiquidity(ctx, pairAddress)
	if err != nil {
		liquidity = big.NewInt(0)
	}

	// Virtual reserves (same formula as V3)
	reserve0, reserve1 := v3VirtualReserves(sqrtPriceX96, liquidity)

	// Fee is in hundredths of a bip (1e-6), convert to bips
	feeBps := int(fee) / 100

	return &Reserves{
		Token0:      token0,
		Token1:      token1,
		Reserve0:    reserve0,
		Reserve1:    reserve1,
		PairAddress: pairAddress,
		Fee:         feeBps,
		Timestamp:   time.Now(),
	}, nil
}

// GetPrice uses Algebra quoter (no fee param — dynamic fee per pool).
// QuoterV2 takes a tuple QuoteExactInputSingleParams{tokenIn, tokenOut, amountIn, limitSqrtPrice}.
func (c *AlgebraClient) GetPrice(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (*big.Int, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "quote_algebra", time.Since(start))
	}()

	// Algebra QuoterV2 expects a tuple struct
	type QuoteExactInputSingleParams struct {
		TokenIn        common.Address
		TokenOut       common.Address
		AmountIn       *big.Int
		LimitSqrtPrice *big.Int
	}

	params := QuoteExactInputSingleParams{
		TokenIn:        tokenIn,
		TokenOut:       tokenOut,
		AmountIn:       amountIn,
		LimitSqrtPrice: big.NewInt(0), // 0 = no limit
	}

	data, err := c.quoterABI.Pack("quoteExactInputSingle", params)
	if err != nil {
		return nil, fmt.Errorf("pack quoteExactInputSingle: %w", err)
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

	// Returns 6 values: amountOut, amountIn, sqrtPriceX96After, initializedTicksCrossed, gasEstimate, feeAmount
	// We only need amountOut (first 32 bytes)
	if len(result) < 32 {
		return nil, fmt.Errorf("invalid algebra quote response")
	}

	return new(big.Int).SetBytes(result[:32]), nil
}

func (c *AlgebraClient) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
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

	_, _, poolFee, _ := c.getPoolGlobalState(ctx, poolAddr)
	feeAmount := new(big.Int).Mul(params.AmountIn, big.NewInt(int64(poolFee)))
	feeAmount = feeAmount.Div(feeAmount, big.NewInt(1000000))

	return &SwapEstimate{
		AmountOut:   amountOut,
		PriceImpact: priceImpact,
		GasEstimate: AlgebraGasEstimateSwap,
		Route:       []common.Address{params.TokenIn, params.TokenOut},
		Fee:         feeAmount,
	}, nil
}

func (c *AlgebraClient) BuildSwapTx(ctx context.Context, params *SwapParams) (*types.Transaction, error) {
	wallet := c.client.GetWallet()
	if wallet == nil {
		return nil, evm.ErrWalletNotLoaded
	}

	deadline := params.Deadline
	if deadline == nil {
		deadline = DefaultSwapDeadline()
	}

	type ExactInputSingleParams struct {
		TokenIn          common.Address
		TokenOut         common.Address
		Recipient        common.Address
		Deadline         *big.Int
		AmountIn         *big.Int
		AmountOutMinimum *big.Int
		LimitSqrtPrice   *big.Int
	}

	swapParams := ExactInputSingleParams{
		TokenIn:          params.TokenIn,
		TokenOut:         params.TokenOut,
		Recipient:        params.Recipient,
		Deadline:         deadline,
		AmountIn:         params.AmountIn,
		AmountOutMinimum: params.MinAmountOut,
		LimitSqrtPrice:   big.NewInt(0),
	}

	data, err := c.routerABI.Pack("exactInputSingle", swapParams)
	if err != nil {
		return nil, fmt.Errorf("pack algebra exactInputSingle: %w", err)
	}

	return c.client.BuildTransaction(ctx, &evm.Transaction{
		To:       c.routerAddr,
		Value:    big.NewInt(0),
		Data:     data,
		GasLimit: AlgebraGasEstimateSwap,
	})
}
