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
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/evm/contracts"
	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// Gas limit constants for UniswapV2 transactions
const (
	V2GasEstimateSwap uint64 = 200000 // Typical V2 swap gas estimate
	V2GasLimitSwap    uint64 = 250000 // Gas limit for V2 swap transactions
)

var (
	ErrPairNotFound = errors.New("pair not found")
	ErrNoLiquidity  = errors.New("insufficient liquidity")
)

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "429") ||
		strings.Contains(msg, "rate limit") ||
		strings.Contains(msg, "limit reached") ||
		strings.Contains(msg, "too many requests")
}

// UniswapV2Client implements DEX client for Uniswap V2 and forks
type UniswapV2Client struct {
	client      *evm.EVMClient
	name        string
	routerAddr  common.Address
	factoryAddr common.Address
	fee         int // basis points
	routerABI   abi.ABI
	factoryABI  abi.ABI
	pairABI     abi.ABI
	pairCache   map[string]common.Address
	cacheMu     sync.RWMutex

	// Cached working factory method names (avoid retrying all selectors)
	// Protected by methodMu for concurrent access
	workingLengthMethod string // e.g. "allPairsLength", "poolsLength"
	workingPairAtMethod string // e.g. "allPairs", "pools"
	methodMu            sync.RWMutex
}

// NewUniswapV2Client creates a new Uniswap V2 client
func NewUniswapV2Client(client *evm.EVMClient, name string, router, factory common.Address, fee int) (*UniswapV2Client, error) {
	routerABI, err := abi.JSON(strings.NewReader(contracts.UniswapV2RouterABI))
	if err != nil {
		return nil, fmt.Errorf("failed to parse router ABI: %w", err)
	}

	factoryABI, err := abi.JSON(strings.NewReader(contracts.UniswapV2FactoryABI))
	if err != nil {
		return nil, fmt.Errorf("failed to parse factory ABI: %w", err)
	}

	pairABI, err := abi.JSON(strings.NewReader(contracts.UniswapV2PairABI))
	if err != nil {
		return nil, fmt.Errorf("failed to parse pair ABI: %w", err)
	}

	logger.Info("UniswapV2 client initialized",
		logger.String("name", name),
		logger.String("router", router.Hex()),
		logger.String("factory", factory.Hex()),
	)

	return &UniswapV2Client{
		client:      client,
		name:        name,
		routerAddr:  router,
		factoryAddr: factory,
		fee:         fee,
		routerABI:   routerABI,
		factoryABI:  factoryABI,
		pairABI:     pairABI,
		pairCache:   make(map[string]common.Address),
	}, nil
}

// GetName returns the DEX name
func (c *UniswapV2Client) GetName() string {
	return c.name
}

// GetType returns the DEX type
func (c *UniswapV2Client) GetType() DEXType {
	return DEXTypeUniswapV2
}

// GetFee returns the fee in basis points
func (c *UniswapV2Client) GetFee() int {
	return c.fee
}

// GetRouterAddress returns the router address
func (c *UniswapV2Client) GetRouterAddress() common.Address {
	return c.routerAddr
}

// GetFactoryAddress returns the factory address
func (c *UniswapV2Client) GetFactoryAddress() common.Address {
	return c.factoryAddr
}

// GetPairAddress returns the pair address for a token pair
func (c *UniswapV2Client) GetPairAddress(ctx context.Context, token0, token1 common.Address) (common.Address, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_pair", time.Since(start))
	}()

	// Check cache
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

	// Call factory.getPair(tokenA, tokenB)
	data, err := c.factoryABI.Pack("getPair", token0, token1)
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

	pairAddr := common.BytesToAddress(result[12:32])
	if pairAddr == (common.Address{}) {
		return common.Address{}, ErrPairNotFound
	}

	// Cache the result
	c.cacheMu.Lock()
	c.pairCache[cacheKey] = pairAddr
	c.cacheMu.Unlock()

	return pairAddr, nil
}

// GetReserves returns the reserves for a pair
func (c *UniswapV2Client) GetReserves(ctx context.Context, pairAddress common.Address) (*Reserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "get_reserves", time.Since(start))
	}()

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, err
	}

	// Call getReserves()
	data, err := c.pairABI.Pack("getReserves")
	if err != nil {
		return nil, err
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pairAddress,
		Data: data,
	}, nil)
	if err != nil {
		return nil, err
	}

	var reserves struct {
		Reserve0           *big.Int
		Reserve1           *big.Int
		BlockTimestampLast uint32
	}

	if err := c.pairABI.UnpackIntoInterface(&reserves, "getReserves", result); err != nil {
		return nil, err
	}

	// Get token0 and token1
	token0Data, err := c.pairABI.Pack("token0")
	if err != nil {
		return nil, err
	}
	token0Result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pairAddress,
		Data: token0Data,
	}, nil)
	if err != nil {
		return nil, err
	}
	if len(token0Result) < 32 {
		return nil, fmt.Errorf("token0 call returned empty result for pair %s", pairAddress.Hex())
	}
	token0 := common.BytesToAddress(token0Result[12:32])

	token1Data, err := c.pairABI.Pack("token1")
	if err != nil {
		return nil, err
	}
	token1Result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pairAddress,
		Data: token1Data,
	}, nil)
	if err != nil {
		return nil, err
	}
	if len(token1Result) < 32 {
		return nil, fmt.Errorf("token1 call returned empty result for pair %s", pairAddress.Hex())
	}
	token1 := common.BytesToAddress(token1Result[12:32])

	return &Reserves{
		Token0:         token0,
		Token1:         token1,
		Reserve0:       reserves.Reserve0,
		Reserve1:       reserves.Reserve1,
		BlockTimestamp: reserves.BlockTimestampLast,
		PairAddress:    pairAddress,
		Fee:            c.fee,
		Timestamp:      time.Now(),
	}, nil
}

// GetPrice calculates the output amount for a given input
func (c *UniswapV2Client) GetPrice(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (*big.Int, error) {
	pairAddr, err := c.GetPairAddress(ctx, tokenIn, tokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, pairAddr)
	if err != nil {
		return nil, err
	}

	var reserveIn, reserveOut *big.Int
	if reserves.Token0 == tokenIn {
		reserveIn = reserves.Reserve0
		reserveOut = reserves.Reserve1
	} else {
		reserveIn = reserves.Reserve1
		reserveOut = reserves.Reserve0
	}

	amountOut := CalculateAmountOut(amountIn, reserveIn, reserveOut, c.fee)
	if amountOut == nil {
		return nil, ErrNoLiquidity
	}

	return amountOut, nil
}

// GetAmountsOut uses router's getAmountsOut function
func (c *UniswapV2Client) GetAmountsOut(ctx context.Context, amountIn *big.Int, path []common.Address) ([]*big.Int, error) {
	data, err := c.routerABI.Pack("getAmountsOut", amountIn, path)
	if err != nil {
		return nil, err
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

	var amounts []*big.Int
	if err := c.routerABI.UnpackIntoInterface(&amounts, "getAmountsOut", result); err != nil {
		return nil, err
	}

	return amounts, nil
}

// EstimateSwap estimates the result of a swap
func (c *UniswapV2Client) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
	path := params.Path
	if len(path) == 0 {
		path = []common.Address{params.TokenIn, params.TokenOut}
	}

	amounts, err := c.GetAmountsOut(ctx, params.AmountIn, path)
	if err != nil {
		return nil, err
	}

	if len(amounts) < 2 {
		return nil, errors.New("invalid amounts returned")
	}

	amountOut := amounts[len(amounts)-1]

	// Calculate price impact
	pairAddr, err := c.GetPairAddress(ctx, params.TokenIn, params.TokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, pairAddr)
	if err != nil {
		return nil, err
	}

	var reserveIn, reserveOut *big.Int
	if reserves.Token0 == params.TokenIn {
		reserveIn = reserves.Reserve0
		reserveOut = reserves.Reserve1
	} else {
		reserveIn = reserves.Reserve1
		reserveOut = reserves.Reserve0
	}

	priceImpact := CalculatePriceImpact(params.AmountIn, amountOut, reserveIn, reserveOut)

	// Calculate fee
	fee := new(big.Int).Mul(params.AmountIn, big.NewInt(int64(c.fee)))
	fee = fee.Div(fee, big.NewInt(10000))

	return &SwapEstimate{
		AmountOut:   amountOut,
		PriceImpact: priceImpact,
		GasEstimate: V2GasEstimateSwap,
		Route:       path,
		Fee:         fee,
	}, nil
}

// BuildSwapTx builds a swap transaction
func (c *UniswapV2Client) BuildSwapTx(ctx context.Context, params *SwapParams) (*types.Transaction, error) {
	wallet := c.client.GetWallet()
	if wallet == nil {
		return nil, evm.ErrWalletNotLoaded
	}

	path := params.Path
	if len(path) == 0 {
		path = []common.Address{params.TokenIn, params.TokenOut}
	}

	deadline := params.Deadline
	if deadline == nil {
		deadline = DefaultSwapDeadline()
	}

	// Build swap data
	data, err := c.routerABI.Pack(
		"swapExactTokensForTokens",
		params.AmountIn,
		params.MinAmountOut,
		path,
		params.Recipient,
		deadline,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to pack swap data: %w", err)
	}

	// Get gas price
	gasPrice, err := c.client.GetGasPrice(ctx)
	if err != nil {
		return nil, err
	}

	// Get nonce
	nonce, err := c.client.GetPendingNonce(ctx, wallet.Address())
	if err != nil {
		return nil, err
	}

	// Build and sign transaction
	tx, err := wallet.BuildAndSignTransaction(
		nonce,
		c.routerAddr,
		big.NewInt(0),
		V2GasLimitSwap,
		gasPrice,
		data,
	)
	if err != nil {
		return nil, err
	}

	return tx, nil
}

// BuildSwapETHForTokensTx builds a swap transaction from ETH/BNB to tokens
func (c *UniswapV2Client) BuildSwapETHForTokensTx(ctx context.Context, params *SwapParams, amountETH *big.Int) (*types.Transaction, error) {
	wallet := c.client.GetWallet()
	if wallet == nil {
		return nil, evm.ErrWalletNotLoaded
	}

	path := params.Path
	if len(path) == 0 {
		return nil, errors.New("path required for ETH swap")
	}

	deadline := params.Deadline
	if deadline == nil {
		deadline = DefaultSwapDeadline()
	}

	data, err := c.routerABI.Pack(
		"swapExactETHForTokens",
		params.MinAmountOut,
		path,
		params.Recipient,
		deadline,
	)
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
		amountETH,
		V2GasLimitSwap,
		gasPrice,
		data,
	)
	if err != nil {
		return nil, err
	}

	return tx, nil
}

// BuildSwapTokensForETHTx builds a swap transaction from tokens to ETH/BNB
func (c *UniswapV2Client) BuildSwapTokensForETHTx(ctx context.Context, params *SwapParams) (*types.Transaction, error) {
	wallet := c.client.GetWallet()
	if wallet == nil {
		return nil, evm.ErrWalletNotLoaded
	}

	path := params.Path
	if len(path) == 0 {
		return nil, errors.New("path required for ETH swap")
	}

	deadline := params.Deadline
	if deadline == nil {
		deadline = DefaultSwapDeadline()
	}

	data, err := c.routerABI.Pack(
		"swapExactTokensForETH",
		params.AmountIn,
		params.MinAmountOut,
		path,
		params.Recipient,
		deadline,
	)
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
		V2GasLimitSwap,
		gasPrice,
		data,
	)
	if err != nil {
		return nil, err
	}

	return tx, nil
}

// SubscribeToSwaps subscribes to swap events on pairs
func (c *UniswapV2Client) SubscribeToSwaps(ctx context.Context, pairs []common.Address, ch chan<- *SwapEvent) (ethereum.Subscription, error) {
	logCh := make(chan types.Log)

	query := ethereum.FilterQuery{
		Addresses: pairs,
		Topics:    [][]common.Hash{{SwapEventSignatureV2}},
	}

	sub, err := c.client.SubscribeToLogs(ctx, query, logCh)
	if err != nil {
		return nil, err
	}

	go func() {
		for log := range logCh {
			event, err := c.decodeSwapEvent(log)
			if err != nil {
				logger.Warn("Failed to decode swap event", logger.Err(err))
				continue
			}
			select {
			case ch <- event:
			case <-ctx.Done():
				return
			}
		}
	}()

	return sub, nil
}

// decodeSwapEvent decodes a swap event from a log
func (c *UniswapV2Client) decodeSwapEvent(log types.Log) (*SwapEvent, error) {
	if len(log.Topics) < 3 {
		return nil, errors.New("invalid log topics")
	}

	event := &SwapEvent{
		TxHash:    log.TxHash,
		LogIndex:  log.Index,
		Pair:      log.Address,
		Sender:    common.BytesToAddress(log.Topics[1].Bytes()[12:]),
		Recipient: common.BytesToAddress(log.Topics[2].Bytes()[12:]),
		Timestamp: time.Now(),
	}

	// Decode data: amount0In, amount1In, amount0Out, amount1Out
	if len(log.Data) >= 128 {
		event.Amount0In = new(big.Int).SetBytes(log.Data[0:32])
		event.Amount1In = new(big.Int).SetBytes(log.Data[32:64])
		event.Amount0Out = new(big.Int).SetBytes(log.Data[64:96])
		event.Amount1Out = new(big.Int).SetBytes(log.Data[96:128])
	}

	return event, nil
}

// GetAllPairsLength returns the total number of pairs in the factory.
// Tries multiple selectors to support various DEX factory ABIs:
// 1. allPairsLength() — standard Uniswap V2
// 2. allPoolsLength() — Solidly forks (Velodrome, Aerodrome, Equalizer)
// 3. poolsLength() — SyncSwap, SpaceFi
// 4. getNumberOfLBPairs() — TraderJoe V2 LBFactory
func (c *UniswapV2Client) GetAllPairsLength(ctx context.Context) (uint64, error) {
	ethClient, err := c.client.GetClient()
	if err != nil {
		return 0, err
	}

	// Use cached working method if known (thread-safe access)
	c.methodMu.RLock()
	cachedMethod := c.workingLengthMethod
	c.methodMu.RUnlock()

	if cachedMethod != "" {
		length, err := c.callFactoryLength(ctx, ethClient, cachedMethod)
		if err == nil {
			return length, nil
		}
		// Reset cache on failure — maybe RPC changed
		c.methodMu.Lock()
		c.workingLengthMethod = ""
		c.methodMu.Unlock()
	}

	methods := []string{"allPairsLength", "allPoolsLength", "poolsLength", "getNumberOfLBPairs"}
	var firstErr error
	for _, method := range methods {
		var length uint64
		var err error
		for retry := 0; ; retry++ {
			length, err = c.callFactoryLength(ctx, ethClient, method)
			if err != nil && isRateLimitError(err) && retry < 5 {
				time.Sleep(time.Duration((retry+1)*(retry+1)) * 200 * time.Millisecond)
				continue
			}
			break
		}
		if err == nil {
			c.methodMu.Lock()
			c.workingLengthMethod = method
			c.methodMu.Unlock()
			logger.Debug("Factory method detected",
				logger.String("dex", c.name),
				logger.String("length_method", method),
				logger.Int("pairs", int(length)),
			)
			return length, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}

	return 0, fmt.Errorf("failed to get pairs count: %w", firstErr)
}

// factoryLengthSelectors maps method names to their 4-byte Keccak256 selectors.
var factoryLengthSelectors = map[string][]byte{
	"allPairsLength":     {0x57, 0x4f, 0x2b, 0xa3}, // keccak256("allPairsLength()")
	"allPoolsLength":     {0xef, 0xde, 0x4e, 0x64}, // keccak256("allPoolsLength()")
	"poolsLength":        {0x27, 0x16, 0xae, 0x66}, // keccak256("poolsLength()")
	"getNumberOfLBPairs": {0x4e, 0x93, 0x7c, 0x3a}, // keccak256("getNumberOfLBPairs()")
}

// callFactoryLength calls a length-returning function on the factory contract.
func (c *UniswapV2Client) callFactoryLength(ctx context.Context, ethClient interface {
	CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)
}, method string) (uint64, error) {
	selector, ok := factoryLengthSelectors[method]
	if !ok {
		return 0, fmt.Errorf("unknown method: %s", method)
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: selector,
	}, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to call %s: %w", method, err)
	}

	if len(result) < 32 {
		return 0, fmt.Errorf("invalid result length from %s: %d bytes", method, len(result))
	}

	length := new(big.Int).SetBytes(result[:32])
	return length.Uint64(), nil
}

// GetPairByIndex returns the pair address at the given index.
// Tries multiple selectors: allPairs, allPools, pools, getLBPairAtIndex.
func (c *UniswapV2Client) GetPairByIndex(ctx context.Context, index uint64) (common.Address, error) {
	ethClient, err := c.client.GetClient()
	if err != nil {
		return common.Address{}, err
	}

	// Use cached working method if known (thread-safe access)
	c.methodMu.RLock()
	cachedPairMethod := c.workingPairAtMethod
	c.methodMu.RUnlock()

	if cachedPairMethod != "" {
		addr, err := c.callFactoryPairAt(ctx, ethClient, cachedPairMethod, index)
		if err == nil {
			return addr, nil
		}
		c.methodMu.Lock()
		c.workingPairAtMethod = ""
		c.methodMu.Unlock()
	}

	methods := []string{"allPairs", "allPools", "pools", "getLBPairAtIndex"}
	var firstErr error
	for _, method := range methods {
		addr, err := c.callFactoryPairAt(ctx, ethClient, method, index)
		if err == nil {
			c.methodMu.Lock()
			c.workingPairAtMethod = method
			c.methodMu.Unlock()
			return addr, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}

	return common.Address{}, fmt.Errorf("failed to get pair at index %d: %w", index, firstErr)
}

// factoryPairAtSelectors maps method names to their 4-byte Keccak256 selectors.
var factoryPairAtSelectors = map[string][]byte{
	"allPairs":         {0x1e, 0x3d, 0xd1, 0x8b}, // keccak256("allPairs(uint256)")
	"allPools":         {0x41, 0xd1, 0xde, 0x97}, // keccak256("allPools(uint256)")
	"pools":            {0xac, 0x4a, 0xfa, 0x38}, // keccak256("pools(uint256)")
	"getLBPairAtIndex": {0x7d, 0xaf, 0x5d, 0x66}, // keccak256("getLBPairAtIndex(uint256)")
}

// callFactoryPairAt calls allPairs/allPools/pools/getLBPairAtIndex(uint256) on the factory.
func (c *UniswapV2Client) callFactoryPairAt(ctx context.Context, ethClient interface {
	CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)
}, method string, index uint64) (common.Address, error) {
	selector, ok := factoryPairAtSelectors[method]
	if !ok {
		return common.Address{}, fmt.Errorf("unknown method: %s", method)
	}

	indexBytes := common.LeftPadBytes(new(big.Int).SetUint64(index).Bytes(), 32)
	calldata := make([]byte, 0, 36)
	calldata = append(calldata, selector...)
	calldata = append(calldata, indexBytes...)

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: calldata,
	}, nil)
	if err != nil {
		return common.Address{}, fmt.Errorf("failed to call %s(%d): %w", method, index, err)
	}

	if len(result) < 32 {
		return common.Address{}, fmt.Errorf("invalid result length from %s: %d bytes", method, len(result))
	}

	return common.BytesToAddress(result[12:32]), nil
}

// GetPairTokens returns token0 and token1 addresses for a pair
func (c *UniswapV2Client) GetPairTokens(ctx context.Context, pairAddr common.Address) (common.Address, common.Address, error) {
	ethClient, err := c.client.GetClient()
	if err != nil {
		return common.Address{}, common.Address{}, err
	}

	// Get token0
	token0Data, err := c.pairABI.Pack("token0")
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("failed to pack token0: %w", err)
	}

	result0, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pairAddr,
		Data: token0Data,
	}, nil)
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("failed to call token0: %w", err)
	}

	if len(result0) < 32 {
		return common.Address{}, common.Address{}, errors.New("invalid token0 result")
	}
	token0 := common.BytesToAddress(result0[12:32])

	// Get token1
	token1Data, err := c.pairABI.Pack("token1")
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("failed to pack token1: %w", err)
	}

	result1, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &pairAddr,
		Data: token1Data,
	}, nil)
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("failed to call token1: %w", err)
	}

	if len(result1) < 32 {
		return common.Address{}, common.Address{}, errors.New("invalid token1 result")
	}
	token1 := common.BytesToAddress(result1[12:32])

	return token0, token1, nil
}

// DiscoveredPair contains info about a discovered pair
type DiscoveredPair struct {
	PairAddress  common.Address
	Token0       common.Address
	Token1       common.Address
	Reserve0     *big.Int
	Reserve1     *big.Int
	LiquidityUSD decimal.Decimal
}

// DiscoverTopPairs discovers pairs from factory. maxPairs=0 means no limit.
// minLiquidityUSD is kept for signature compat but NOT used.
func (c *UniswapV2Client) DiscoverTopPairs(ctx context.Context, maxPairs int, _ decimal.Decimal) ([]*DiscoveredPair, error) {
	logger.Info("Starting FULL pair discovery (no limits)",
		logger.String("dex", c.name),
	)

	totalPairs, err := c.GetAllPairsLength(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get pairs count: %w", err)
	}

	logger.Info("Total pairs in factory",
		logger.String("dex", c.name),
		logger.Uint64("count", totalPairs),
	)

	if totalPairs == 0 {
		return nil, nil
	}

	// Scan ALL pairs from index 0. No limits, no start offset.
	// Rate limiting is handled by the RPC provider layer.
	var discovered []*DiscoveredPair
	scanned := 0
	errCount := 0
	emptyCount := 0
	delayMs := limits.Get().Scanner.Discovery.RateDelayMs
	baseDelay := time.Duration(delayMs) * time.Millisecond // 0 = no delay (local nodes)
	backoff := time.Duration(0)
	maxRetries := 5

	for i := uint64(0); i < totalPairs; i++ {
		// Check context cancellation
		if ctx.Err() != nil {
			logger.Info("Pair discovery interrupted by context",
				logger.String("dex", c.name),
				logger.Int("discovered", len(discovered)),
				logger.Int("scanned", scanned),
			)
			break
		}

		// Respect maxPairs if set (0 = unlimited)
		if maxPairs > 0 && len(discovered) >= maxPairs {
			break
		}

		if baseDelay > 0 {
			time.Sleep(baseDelay + backoff)
		}

		var pairAddr common.Address
		var err error
		for retry := 0; ; retry++ {
			pairAddr, err = c.GetPairByIndex(ctx, i)
			if err != nil && isRateLimitError(err) && retry < maxRetries {
				backoff = backoff*2 + baseDelay
				if backoff > 5*time.Second {
					backoff = 5 * time.Second
				}
				time.Sleep(backoff)
				continue
			}
			break
		}
		if err != nil {
			errCount++
			if errCount > 50 && scanned < 10 {
				// Factory ABI likely incompatible — abort early
				return discovered, fmt.Errorf("too many errors (%d), factory may be incompatible: %w", errCount, err)
			}
			continue
		}
		backoff = 0

		scanned++

		// Get tokens only (no reserves — reserves fetched by scanner later).
		// This halves the RPC calls per pair.
		var token0, token1 common.Address
		for retry := 0; ; retry++ {
			token0, token1, err = c.GetPairTokens(ctx, pairAddr)
			if err != nil && isRateLimitError(err) && retry < maxRetries {
				backoff = backoff*2 + baseDelay
				if backoff > 5*time.Second {
					backoff = 5 * time.Second
				}
				time.Sleep(backoff)
				continue
			}
			break
		}
		if err != nil {
			errCount++
			continue
		}
		backoff = 0

		// Skip zero-address tokens
		if token0 == (common.Address{}) || token1 == (common.Address{}) {
			emptyCount++
			continue
		}

		discovered = append(discovered, &DiscoveredPair{
			PairAddress:  pairAddr,
			Token0:       token0,
			Token1:       token1,
			Reserve0:     big.NewInt(0), // Will be fetched by scanner
			Reserve1:     big.NewInt(0),
			LiquidityUSD: decimal.Zero,
		})

		// Log progress every 1000 pairs
		if len(discovered)%1000 == 0 {
			logger.Info("Pair discovery progress",
				logger.String("dex", c.name),
				logger.Int("discovered", len(discovered)),
				logger.Uint64("of_total", totalPairs),
			)
		}
	}

	logger.Info("Pair discovery completed",
		logger.String("dex", c.name),
		logger.Int("discovered", len(discovered)),
		logger.Int("scanned", scanned),
		logger.Int("errors", errCount),
		logger.Int("empty", emptyCount),
		logger.Uint64("factory_total", totalPairs),
	)

	return discovered, nil
}
