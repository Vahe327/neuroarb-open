package dex

import (
	"context"
	"errors"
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

// Gas limit constants for UniswapV3 transactions
const (
	V3GasEstimateSwap uint64 = 180000 // Typical V3 swap gas estimate
	V3GasLimitSwap    uint64 = 200000 // Gas limit for V3 swap transactions
)

// Common V3 fee tiers (in hundredths of a bip, i.e., 1e-6)
const (
	FeeLowest uint32 = 100   // 0.01%
	FeeLow    uint32 = 500   // 0.05%
	FeeMedium uint32 = 3000  // 0.30%
	FeeHigh   uint32 = 10000 // 1.00%
)

// UniswapV3Client implements DEX client for Uniswap V3
type UniswapV3Client struct {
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

// NewUniswapV3Client creates a new Uniswap V3 client
func NewUniswapV3Client(client *evm.EVMClient, name string, router, factory, quoter common.Address) (*UniswapV3Client, error) {
	routerABI, err := abi.JSON(strings.NewReader(contracts.UniswapV3RouterABI))
	if err != nil {
		return nil, fmt.Errorf("failed to parse router ABI: %w", err)
	}

	factoryABI, err := abi.JSON(strings.NewReader(contracts.UniswapV3FactoryABI))
	if err != nil {
		return nil, fmt.Errorf("failed to parse factory ABI: %w", err)
	}

	quoterABI, err := abi.JSON(strings.NewReader(contracts.UniswapV3QuoterABI))
	if err != nil {
		return nil, fmt.Errorf("failed to parse quoter ABI: %w", err)
	}

	poolABI, err := abi.JSON(strings.NewReader(contracts.UniswapV3PoolABI))
	if err != nil {
		return nil, fmt.Errorf("failed to parse pool ABI: %w", err)
	}

	logger.Info("UniswapV3 client initialized",
		logger.String("name", name),
		logger.String("router", router.Hex()),
		logger.String("factory", factory.Hex()),
		logger.String("quoter", quoter.Hex()),
	)

	return &UniswapV3Client{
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

// GetName returns the DEX name
func (c *UniswapV3Client) GetName() string {
	return c.name
}

// GetType returns the DEX type
func (c *UniswapV3Client) GetType() DEXType {
	return DEXTypeUniswapV3
}

// GetFee returns 0 as V3 has variable fees
func (c *UniswapV3Client) GetFee() int {
	return 0 // Variable per pool
}

// GetRouterAddress returns the router address
func (c *UniswapV3Client) GetRouterAddress() common.Address {
	return c.routerAddr
}

// GetFactoryAddress returns the factory address
func (c *UniswapV3Client) GetFactoryAddress() common.Address {
	return c.factoryAddr
}

// GetPairAddress returns the pool address for a token pair (using default medium fee)
func (c *UniswapV3Client) GetPairAddress(ctx context.Context, token0, token1 common.Address) (common.Address, error) {
	return c.GetPoolAddress(ctx, token0, token1, FeeMedium)
}

// GetPoolAddress returns the pool address for a token pair with specific fee
func (c *UniswapV3Client) GetPoolAddress(ctx context.Context, token0, token1 common.Address, fee uint32) (common.Address, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_pool_v3", time.Since(start))
	}()

	// Check cache
	cacheKey := fmt.Sprintf("%s_%s_%d", token0.Hex(), token1.Hex(), fee)
	reverseCacheKey := fmt.Sprintf("%s_%s_%d", token1.Hex(), token0.Hex(), fee)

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

	// Call factory.getPool(tokenA, tokenB, fee)
	data, err := c.factoryABI.Pack("getPool", token0, token1, fee)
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

	poolAddr := common.BytesToAddress(result[12:32])
	if poolAddr == (common.Address{}) {
		return common.Address{}, ErrPairNotFound
	}

	c.cacheMu.Lock()
	c.poolCache[cacheKey] = poolAddr
	c.cacheMu.Unlock()

	return poolAddr, nil
}

// FindBestPool finds the pool with best liquidity for a token pair
func (c *UniswapV3Client) FindBestPool(ctx context.Context, token0, token1 common.Address) (common.Address, uint32, error) {
	feeTiers := []uint32{FeeLowest, FeeLow, FeeMedium, FeeHigh}
	var bestPool common.Address
	var bestFee uint32
	var bestLiquidity *big.Int

	for _, fee := range feeTiers {
		poolAddr, err := c.GetPoolAddress(ctx, token0, token1, fee)
		if err != nil {
			continue
		}

		liquidity, err := c.getPoolLiquidity(ctx, poolAddr)
		if err != nil {
			continue
		}

		if bestLiquidity == nil || liquidity.Cmp(bestLiquidity) > 0 {
			bestPool = poolAddr
			bestFee = fee
			bestLiquidity = liquidity
		}
	}

	if bestPool == (common.Address{}) {
		return common.Address{}, 0, ErrPairNotFound
	}

	return bestPool, bestFee, nil
}

// getPoolLiquidity gets the liquidity of a pool
func (c *UniswapV3Client) getPoolLiquidity(ctx context.Context, poolAddr common.Address) (*big.Int, error) {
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

// getPoolSlot0 returns sqrtPriceX96 and tick from pool's slot0.
func (c *UniswapV3Client) getPoolSlot0(ctx context.Context, poolAddr common.Address) (sqrtPriceX96 *big.Int, tick *big.Int, err error) {
	data, err := c.poolABI.Pack("slot0")
	if err != nil {
		return nil, nil, fmt.Errorf("pack slot0: %w", err)
	}

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, nil, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &poolAddr,
		Data: data,
	}, nil)
	if err != nil {
		return nil, nil, err
	}

	if len(result) < 64 {
		return nil, nil, fmt.Errorf("slot0: result too short (%d bytes)", len(result))
	}

	sqrtPriceX96 = new(big.Int).SetBytes(result[0:32])
	tick = new(big.Int).SetBytes(result[32:64])
	// tick is int24, sign-extend if needed
	if tick.Bit(23) == 1 {
		tick.Sub(tick, new(big.Int).Lsh(big.NewInt(1), 24))
	}

	return sqrtPriceX96, tick, nil
}

// v3VirtualReserves computes virtual reserves from sqrtPriceX96 and liquidity.
// reserve0 = L * 2^96 / sqrtPriceX96
// reserve1 = L * sqrtPriceX96 / 2^96
// These satisfy: reserve1/reserve0 = price (token1/token0 in raw units).
func v3VirtualReserves(sqrtPriceX96, liquidity *big.Int) (reserve0, reserve1 *big.Int) {
	if sqrtPriceX96 == nil || sqrtPriceX96.Sign() <= 0 || liquidity == nil || liquidity.Sign() <= 0 {
		return big.NewInt(0), big.NewInt(0)
	}
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)
	reserve0 = new(big.Int).Mul(liquidity, q96)
	reserve0.Div(reserve0, sqrtPriceX96)
	reserve1 = new(big.Int).Mul(liquidity, sqrtPriceX96)
	reserve1.Div(reserve1, q96)
	return reserve0, reserve1
}

// GetReserves returns pool state (not reserves like V2)
func (c *UniswapV3Client) GetReserves(ctx context.Context, pairAddress common.Address) (*Reserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_reserves_v3", time.Since(start))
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
	token0Result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pairAddress,
		Data: token0Data,
	}, nil)
	if err != nil {
		return nil, err
	}
	token0 := common.BytesToAddress(token0Result[12:32])

	// Get token1
	token1Data, err := c.poolABI.Pack("token1")
	if err != nil {
		return nil, fmt.Errorf("pack token1: %w", err)
	}
	token1Result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pairAddress,
		Data: token1Data,
	}, nil)
	if err != nil {
		return nil, err
	}
	token1 := common.BytesToAddress(token1Result[12:32])

	// Get fee
	feeData, err := c.poolABI.Pack("fee")
	if err != nil {
		return nil, fmt.Errorf("pack fee: %w", err)
	}
	feeResult, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pairAddress,
		Data: feeData,
	}, nil)
	if err != nil {
		return nil, err
	}
	fee := int(new(big.Int).SetBytes(feeResult).Int64())

	// Get liquidity
	liquidity, err := c.getPoolLiquidity(ctx, pairAddress)
	if err != nil {
		liquidity = big.NewInt(0)
	}

	// Get sqrtPriceX96 from slot0 for correct virtual reserves
	sqrtPriceX96, _, err := c.getPoolSlot0(ctx, pairAddress)
	if err != nil {
		sqrtPriceX96 = big.NewInt(0)
	}

	// Compute virtual reserves: r0 = L * 2^96 / sqrtP, r1 = L * sqrtP / 2^96
	reserve0, reserve1 := v3VirtualReserves(sqrtPriceX96, liquidity)

	return &Reserves{
		Token0:      token0,
		Token1:      token1,
		Reserve0:    reserve0,
		Reserve1:    reserve1,
		PairAddress: pairAddress,
		Fee:         fee / 100, // Convert from hundredths of bip to bips
		Timestamp:   time.Now(),
	}, nil
}

// GetPrice uses the quoter to get the output amount
func (c *UniswapV3Client) GetPrice(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (*big.Int, error) {
	return c.QuoteExactInputSingle(ctx, tokenIn, tokenOut, FeeMedium, amountIn)
}

// QuoteExactInputSingle quotes a single swap
func (c *UniswapV3Client) QuoteExactInputSingle(ctx context.Context, tokenIn, tokenOut common.Address, fee uint32, amountIn *big.Int) (*big.Int, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "quote_v3", time.Since(start))
	}()

	// Pack the call data
	data, err := c.quoterABI.Pack(
		"quoteExactInputSingle",
		tokenIn,
		tokenOut,
		fee,
		amountIn,
		big.NewInt(0), // sqrtPriceLimitX96 = 0 means no limit
	)
	if err != nil {
		return nil, err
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

	if len(result) < 32 {
		return nil, errors.New("invalid quote response")
	}

	return new(big.Int).SetBytes(result[:32]), nil
}

// EstimateSwap estimates the result of a swap
func (c *UniswapV3Client) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
	fee := params.Fee
	if fee == 0 {
		fee = FeeMedium
	}

	amountOut, err := c.QuoteExactInputSingle(ctx, params.TokenIn, params.TokenOut, fee, params.AmountIn)
	if err != nil {
		return nil, err
	}

	// Get pool for price impact calculation
	poolAddr, err := c.GetPoolAddress(ctx, params.TokenIn, params.TokenOut, fee)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, poolAddr)
	if err != nil {
		return nil, err
	}

	priceImpact := CalculatePriceImpact(params.AmountIn, amountOut, reserves.Reserve0, reserves.Reserve1)

	// Calculate fee
	feeAmount := new(big.Int).Mul(params.AmountIn, big.NewInt(int64(fee)))
	feeAmount = feeAmount.Div(feeAmount, big.NewInt(1000000))

	return &SwapEstimate{
		AmountOut:   amountOut,
		PriceImpact: priceImpact,
		GasEstimate: V3GasEstimateSwap,
		Route:       []common.Address{params.TokenIn, params.TokenOut},
		Fee:         feeAmount,
	}, nil
}

// BuildSwapTx builds a V3 swap transaction
func (c *UniswapV3Client) BuildSwapTx(ctx context.Context, params *SwapParams) (*types.Transaction, error) {
	wallet := c.client.GetWallet()
	if wallet == nil {
		return nil, evm.ErrWalletNotLoaded
	}

	fee := params.Fee
	if fee == 0 {
		fee = FeeMedium
	}

	deadline := params.Deadline
	if deadline == nil {
		deadline = DefaultSwapDeadline()
	}

	// Build exactInputSingle params struct
	type ExactInputSingleParams struct {
		TokenIn           common.Address
		TokenOut          common.Address
		Fee               *big.Int
		Recipient         common.Address
		Deadline          *big.Int
		AmountIn          *big.Int
		AmountOutMinimum  *big.Int
		SqrtPriceLimitX96 *big.Int
	}

	swapParams := ExactInputSingleParams{
		TokenIn:           params.TokenIn,
		TokenOut:          params.TokenOut,
		Fee:               big.NewInt(int64(fee)),
		Recipient:         params.Recipient,
		Deadline:          deadline,
		AmountIn:          params.AmountIn,
		AmountOutMinimum:  params.MinAmountOut,
		SqrtPriceLimitX96: big.NewInt(0),
	}

	data, err := c.routerABI.Pack("exactInputSingle", swapParams)
	if err != nil {
		return nil, fmt.Errorf("failed to pack swap data: %w", err)
	}

	gasPrice, err := c.client.GetGasPrice(ctx)
	if err != nil {
		return nil, err
	}

	nonce, err := c.client.GetPendingNonce(ctx, wallet.Address())
	if err != nil {
		return nil, err
	}

	tx, err := wallet.BuildAndSignTransaction(
		nonce,
		c.routerAddr,
		big.NewInt(0),
		V3GasLimitSwap,
		gasPrice,
		data,
	)
	if err != nil {
		return nil, err
	}

	return tx, nil
}

// EncodePath encodes a path for multi-hop V3 swaps
func EncodePath(tokens []common.Address, fees []uint32) []byte {
	if len(tokens) != len(fees)+1 {
		return nil
	}

	path := make([]byte, 0, len(tokens)*20+len(fees)*3)

	for i := 0; i < len(tokens)-1; i++ {
		path = append(path, tokens[i].Bytes()...)
		feeBytes := make([]byte, 3)
		feeBytes[0] = byte(fees[i] >> 16)
		feeBytes[1] = byte(fees[i] >> 8)
		feeBytes[2] = byte(fees[i])
		path = append(path, feeBytes...)
	}
	path = append(path, tokens[len(tokens)-1].Bytes()...)

	return path
}
