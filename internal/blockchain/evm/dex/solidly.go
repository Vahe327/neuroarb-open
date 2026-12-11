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
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// DEXTypeSolidly is the DEX type identifier for Solidly-based AMMs (Aerodrome, Velodrome, etc.)
const DEXTypeSolidly DEXType = "solidly"

// Gas limit constants for Solidly transactions
const (
	SolidlyGasEstimateSwap uint64 = 250000
	SolidlyGasLimitSwap    uint64 = 350000
)

var (
	ErrStablePoolMathOverflow = errors.New("stable pool math overflow")
)

// Solidly pool ABI JSON for getReserves, stable, fee, token0, token1
const solidlyPoolABIJSON = `[
	{"inputs":[],"name":"getReserves","outputs":[{"name":"_reserve0","type":"uint256"},{"name":"_reserve1","type":"uint256"},{"name":"_blockTimestampLast","type":"uint256"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"stable","outputs":[{"type":"bool"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"fee","outputs":[{"type":"uint256"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"token0","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"token1","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"decimals","outputs":[{"type":"uint8"}],"stateMutability":"view","type":"function"},
	{"inputs":[],"name":"metadata","outputs":[{"name":"dec0","type":"uint256"},{"name":"dec1","type":"uint256"},{"name":"r0","type":"uint256"},{"name":"r1","type":"uint256"},{"name":"st","type":"bool"},{"name":"t0","type":"address"},{"name":"t1","type":"address"}],"stateMutability":"view","type":"function"}
]`

// Solidly factory ABI JSON (Aerodrome/Velodrome use allPoolsLength/allPools)
const solidlyFactoryABIJSON = `[
	{"inputs":[],"name":"allPoolsLength","outputs":[{"type":"uint256"}],"stateMutability":"view","type":"function"},
	{"inputs":[{"name":"","type":"uint256"}],"name":"allPools","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},
	{"inputs":[{"name":"tokenA","type":"address"},{"name":"tokenB","type":"address"},{"name":"stable","type":"bool"}],"name":"getPool","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},
	{"inputs":[{"name":"tokenA","type":"address"},{"name":"tokenB","type":"address"},{"name":"stable","type":"bool"}],"name":"getPair","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"}
]`

// Solidly router ABI JSON (Aerodrome/Velodrome)
const solidlyRouterABIJSON = `[
	{"inputs":[{"name":"amountIn","type":"uint256"},{"name":"tokenIn","type":"address"},{"components":[{"name":"from","type":"address"},{"name":"to","type":"address"},{"name":"stable","type":"bool"},{"name":"factory","type":"address"}],"name":"routes","type":"tuple[]"}],"name":"getAmountsOut","outputs":[{"name":"amounts","type":"uint256[]"}],"stateMutability":"view","type":"function"},
	{"inputs":[{"name":"amountIn","type":"uint256"},{"name":"amountOutMin","type":"uint256"},{"components":[{"name":"from","type":"address"},{"name":"to","type":"address"},{"name":"stable","type":"bool"},{"name":"factory","type":"address"}],"name":"routes","type":"tuple[]"},{"name":"to","type":"address"},{"name":"deadline","type":"uint256"}],"name":"swapExactTokensForTokens","outputs":[{"name":"amounts","type":"uint256[]"}],"stateMutability":"nonpayable","type":"function"}
]`

// SolidlyReserves extends Reserves with Solidly-specific data
type SolidlyReserves struct {
	Reserves
	IsStable  bool   // true for x^3*y + x*y^3 = k pools
	PoolFee   uint32 // fee in bps from pool contract
	Decimals0 uint8  // token0 decimals for stable math
	Decimals1 uint8  // token1 decimals for stable math
}

// SolidlyClient implements DEX client for Solidly/Aerodrome/Velodrome AMMs.
// Supports both volatile (xy=k) and stable (x^3*y + x*y^3 = k) pool types.
type SolidlyClient struct {
	client      *evm.EVMClient
	name        string
	routerAddr  common.Address
	factoryAddr common.Address
	fee         int // default fee in basis points (actual fee queried per-pool)
	routerABI   abi.ABI
	factoryABI  abi.ABI
	poolABI     abi.ABI

	// Pool cache: address -> pool info
	poolCache   map[string]common.Address
	stableCache map[common.Address]bool
	feeCache    map[common.Address]uint32
	cacheMu     sync.RWMutex
}

// NewSolidlyClient creates a new Solidly/Aerodrome DEX client.
func NewSolidlyClient(client *evm.EVMClient, name string, router, factory common.Address, fee int) (*SolidlyClient, error) {
	routerABI, err := abi.JSON(strings.NewReader(solidlyRouterABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse solidly router ABI: %w", err)
	}

	factoryABI, err := abi.JSON(strings.NewReader(solidlyFactoryABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse solidly factory ABI: %w", err)
	}

	poolABI, err := abi.JSON(strings.NewReader(solidlyPoolABIJSON))
	if err != nil {
		return nil, fmt.Errorf("parse solidly pool ABI: %w", err)
	}

	logger.Info("Solidly client initialized",
		logger.String("name", name),
		logger.String("router", router.Hex()),
		logger.String("factory", factory.Hex()),
	)

	return &SolidlyClient{
		client:      client,
		name:        name,
		routerAddr:  router,
		factoryAddr: factory,
		fee:         fee,
		routerABI:   routerABI,
		factoryABI:  factoryABI,
		poolABI:     poolABI,
		poolCache:   make(map[string]common.Address),
		stableCache: make(map[common.Address]bool),
		feeCache:    make(map[common.Address]uint32),
	}, nil
}

// GetName returns the DEX name
func (c *SolidlyClient) GetName() string {
	return c.name
}

// GetType returns the DEX type
func (c *SolidlyClient) GetType() DEXType {
	return DEXTypeSolidly
}

// GetFee returns the default fee in basis points
func (c *SolidlyClient) GetFee() int {
	return c.fee
}

// GetRouterAddress returns the router address
func (c *SolidlyClient) GetRouterAddress() common.Address {
	return c.routerAddr
}

// GetFactoryAddress returns the factory address
func (c *SolidlyClient) GetFactoryAddress() common.Address {
	return c.factoryAddr
}

// GetPairAddress returns the pool address for a token pair.
// Tries volatile pool first, then stable pool.
func (c *SolidlyClient) GetPairAddress(ctx context.Context, token0, token1 common.Address) (common.Address, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "solidly_get_pair", time.Since(start))
	}()

	// Check cache
	cacheKey := fmt.Sprintf("%s_%s", token0.Hex(), token1.Hex())
	reverseCacheKey := fmt.Sprintf("%s_%s", token1.Hex(), token0.Hex())

	c.cacheMu.RLock()
	if pairAddr, ok := c.poolCache[cacheKey]; ok {
		c.cacheMu.RUnlock()
		return pairAddr, nil
	}
	if pairAddr, ok := c.poolCache[reverseCacheKey]; ok {
		c.cacheMu.RUnlock()
		return pairAddr, nil
	}
	c.cacheMu.RUnlock()

	// Try volatile pool first (more common), then stable
	poolAddr, err := c.getPoolFromFactory(ctx, token0, token1, false)
	if err != nil || poolAddr == (common.Address{}) {
		// Try stable pool
		poolAddr, err = c.getPoolFromFactory(ctx, token0, token1, true)
		if err != nil {
			return common.Address{}, fmt.Errorf("get solidly pool for %s/%s: %w", token0.Hex(), token1.Hex(), err)
		}
	}

	if poolAddr == (common.Address{}) {
		return common.Address{}, ErrPairNotFound
	}

	// Cache the result
	c.cacheMu.Lock()
	c.poolCache[cacheKey] = poolAddr
	c.cacheMu.Unlock()

	return poolAddr, nil
}

// getPoolFromFactory queries the factory for a pool address.
func (c *SolidlyClient) getPoolFromFactory(ctx context.Context, tokenA, tokenB common.Address, stable bool) (common.Address, error) {
	ethClient, err := c.client.GetClient()
	if err != nil {
		return common.Address{}, err
	}

	// Try getPool first (Aerodrome V2), fall back to getPair (older Solidly)
	data, err := c.factoryABI.Pack("getPool", tokenA, tokenB, stable)
	if err != nil {
		// Fallback to getPair
		data, err = c.factoryABI.Pack("getPair", tokenA, tokenB, stable)
		if err != nil {
			return common.Address{}, fmt.Errorf("pack factory call: %w", err)
		}
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: data,
	}, nil)
	if err != nil {
		// Try getPair as fallback
		data2, packErr := c.factoryABI.Pack("getPair", tokenA, tokenB, stable)
		if packErr != nil {
			return common.Address{}, fmt.Errorf("call factory getPool/getPair: %w", err)
		}
		result, err = ethClient.CallContract(ctx, ethereum.CallMsg{
			To:   &c.factoryAddr,
			Data: data2,
		}, nil)
		if err != nil {
			return common.Address{}, fmt.Errorf("call factory getPair: %w", err)
		}
	}

	if len(result) < 32 {
		return common.Address{}, nil
	}

	poolAddr := common.BytesToAddress(result[12:32])
	return poolAddr, nil
}

// GetReserves returns the reserves for a Solidly pool.
func (c *SolidlyClient) GetReserves(ctx context.Context, poolAddress common.Address) (*Reserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency(c.client.GetChainName(), "solidly_get_reserves", time.Since(start))
	}()

	ethClient, err := c.client.GetClient()
	if err != nil {
		return nil, err
	}

	// Call getReserves()
	data, err := c.poolABI.Pack("getReserves")
	if err != nil {
		return nil, fmt.Errorf("pack getReserves: %w", err)
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &poolAddress,
		Data: data,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("call getReserves on %s: %w", poolAddress.Hex(), err)
	}

	outputs, err := c.poolABI.Methods["getReserves"].Outputs.Unpack(result)
	if err != nil {
		return nil, fmt.Errorf("unpack getReserves: %w", err)
	}
	if len(outputs) < 2 {
		return nil, fmt.Errorf("getReserves returned %d outputs, expected 3", len(outputs))
	}

	reserve0, ok0 := outputs[0].(*big.Int)
	reserve1, ok1 := outputs[1].(*big.Int)
	if !ok0 || !ok1 {
		return nil, fmt.Errorf("getReserves: unexpected types r0=%T r1=%T", outputs[0], outputs[1])
	}

	// Get token0 and token1
	token0, err := c.callAddressGetter(ctx, ethClient, poolAddress, "token0")
	if err != nil {
		return nil, fmt.Errorf("get token0 for pool %s: %w", poolAddress.Hex(), err)
	}
	token1, err := c.callAddressGetter(ctx, ethClient, poolAddress, "token1")
	if err != nil {
		return nil, fmt.Errorf("get token1 for pool %s: %w", poolAddress.Hex(), err)
	}

	// Query pool fee
	poolFee := c.GetPoolFee(ctx, poolAddress)

	var blockTS uint32
	if len(outputs) >= 3 {
		if ts, ok := outputs[2].(*big.Int); ok {
			blockTS = uint32(ts.Uint64())
		}
	}

	return &Reserves{
		Token0:         token0,
		Token1:         token1,
		Reserve0:       reserve0,
		Reserve1:       reserve1,
		BlockTimestamp: blockTS,
		PairAddress:    poolAddress,
		Fee:            int(poolFee),
		Timestamp:      time.Now(),
	}, nil
}

// IsStablePool queries the pool's stable() function to determine pool type.
func (c *SolidlyClient) IsStablePool(ctx context.Context, poolAddress common.Address) (bool, error) {
	// Check cache
	c.cacheMu.RLock()
	if stable, ok := c.stableCache[poolAddress]; ok {
		c.cacheMu.RUnlock()
		return stable, nil
	}
	c.cacheMu.RUnlock()

	ethClient, err := c.client.GetClient()
	if err != nil {
		return false, err
	}

	data, err := c.poolABI.Pack("stable")
	if err != nil {
		return false, fmt.Errorf("pack stable(): %w", err)
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &poolAddress,
		Data: data,
	}, nil)
	if err != nil {
		return false, fmt.Errorf("call stable() on %s: %w", poolAddress.Hex(), err)
	}

	outputs, err := c.poolABI.Methods["stable"].Outputs.Unpack(result)
	if err != nil {
		return false, fmt.Errorf("unpack stable(): %w", err)
	}
	if len(outputs) == 0 {
		return false, nil
	}

	isStable, ok := outputs[0].(bool)
	if !ok {
		return false, nil
	}

	// Cache result
	c.cacheMu.Lock()
	if len(c.stableCache) < 10000 {
		c.stableCache[poolAddress] = isStable
	}
	c.cacheMu.Unlock()

	return isStable, nil
}

// GetPoolFee queries the actual fee from a Solidly pool (in bps).
// Falls back to the default fee if the query fails.
func (c *SolidlyClient) GetPoolFee(ctx context.Context, poolAddress common.Address) uint32 {
	// Check cache
	c.cacheMu.RLock()
	if fee, ok := c.feeCache[poolAddress]; ok {
		c.cacheMu.RUnlock()
		return fee
	}
	c.cacheMu.RUnlock()

	ethClient, err := c.client.GetClient()
	if err != nil {
		return uint32(c.fee)
	}

	data, err := c.poolABI.Pack("fee")
	if err != nil {
		return uint32(c.fee)
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &poolAddress,
		Data: data,
	}, nil)
	if err != nil {
		return uint32(c.fee)
	}

	outputs, err := c.poolABI.Methods["fee"].Outputs.Unpack(result)
	if err != nil {
		return uint32(c.fee)
	}
	if len(outputs) == 0 {
		return uint32(c.fee)
	}

	feeBig, ok := outputs[0].(*big.Int)
	if !ok {
		return uint32(c.fee)
	}

	fee := uint32(feeBig.Uint64())
	if fee == 0 || fee > 10000 {
		return uint32(c.fee)
	}

	// Cache result
	c.cacheMu.Lock()
	if len(c.feeCache) < 10000 {
		c.feeCache[poolAddress] = fee
	}
	c.cacheMu.Unlock()

	return fee
}

// GetAmountOut calculates the output amount for a Solidly pool.
// Dispatches to volatile or stable formula based on pool type.
func (c *SolidlyClient) GetAmountOut(amountIn, reserveIn, reserveOut *big.Int, stable bool) *big.Int {
	if amountIn == nil || reserveIn == nil || reserveOut == nil {
		return nil
	}
	if amountIn.Sign() <= 0 || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	if stable {
		return c.getAmountOutStable(amountIn, reserveIn, reserveOut)
	}
	return c.getAmountOutVolatile(amountIn, reserveIn, reserveOut, c.fee)
}

// getAmountOutVolatile calculates output for volatile (xy=k) pools.
// Same as Uniswap V2 but with configurable fee structure.
func (c *SolidlyClient) getAmountOutVolatile(amountIn, reserveIn, reserveOut *big.Int, feeBps int) *big.Int {
	// amountOut = (amountIn * (10000 - fee) * reserveOut) / (reserveIn * 10000 + amountIn * (10000 - fee))
	feeMultiplier := big.NewInt(int64(10000 - feeBps))
	feeDenominator := big.NewInt(10000)

	amountInWithFee := new(big.Int).Mul(amountIn, feeMultiplier)
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
	denominator := new(big.Int).Add(
		new(big.Int).Mul(reserveIn, feeDenominator),
		amountInWithFee,
	)

	if denominator.Sign() <= 0 {
		return nil
	}

	return new(big.Int).Div(numerator, denominator)
}

// getAmountOutStable calculates output for stable (x^3*y + x*y^3 = k) pools.
// This uses Newton's method to find the output amount on the curve.
// The invariant is: x^3*y + x*y^3 = k (Solidly stableswap).
//
// NOTE: This is a simplified implementation that applies the fee to amountIn
// and then uses binary search to find the output that preserves the invariant.
// For production-grade precision, the on-chain getAmountOut should be preferred
// via eth_call simulation.
func (c *SolidlyClient) getAmountOutStable(amountIn, reserveIn, reserveOut *big.Int) *big.Int {
	// Apply fee: amountIn * (10000 - fee) / 10000
	feeBps := c.fee
	feeMultiplier := big.NewInt(int64(10000 - feeBps))
	feeDenominator := big.NewInt(10000)
	adjustedIn := new(big.Int).Div(new(big.Int).Mul(amountIn, feeMultiplier), feeDenominator)

	if adjustedIn.Sign() <= 0 {
		return nil
	}

	// k = f(x, y) = x^3*y + x*y^3
	k := solidlyInvariant(reserveIn, reserveOut)
	if k == nil || k.Sign() <= 0 {
		return nil
	}

	// New x = reserveIn + adjustedIn
	newReserveIn := new(big.Int).Add(reserveIn, adjustedIn)

	// Find new y such that f(newX, newY) = k using binary search
	newReserveOut := solidlyFindY(newReserveIn, k, reserveOut)
	if newReserveOut == nil {
		return nil
	}

	// amountOut = reserveOut - newReserveOut
	amountOut := new(big.Int).Sub(reserveOut, newReserveOut)
	if amountOut.Sign() <= 0 {
		return nil
	}

	return amountOut
}

// solidlyInvariant computes k = x^3*y + x*y^3 for the Solidly stableswap curve.
func solidlyInvariant(x, y *big.Int) *big.Int {
	if x == nil || y == nil || x.Sign() <= 0 || y.Sign() <= 0 {
		return nil
	}

	// x^3 = x * x * x
	x2 := new(big.Int).Mul(x, x)
	x3 := new(big.Int).Mul(x2, x)

	// y^3 = y * y * y
	y2 := new(big.Int).Mul(y, y)
	y3 := new(big.Int).Mul(y2, y)

	// k = x^3*y + x*y^3
	term1 := new(big.Int).Mul(x3, y)
	term2 := new(big.Int).Mul(x, y3)

	return new(big.Int).Add(term1, term2)
}

// solidlyFindY uses Newton's method to find y given x and k for the curve x^3*y + x*y^3 = k.
// The derivative of f(y) = x^3*y + x*y^3 - k with respect to y is: x^3 + 3*x*y^2
func solidlyFindY(x, k, yHint *big.Int) *big.Int {
	if x == nil || k == nil || x.Sign() <= 0 || k.Sign() <= 0 {
		return nil
	}

	// Start from the hint (old reserveOut)
	y := new(big.Int).Set(yHint)
	if y.Sign() <= 0 {
		y = new(big.Int).Set(k)
	}

	x2 := new(big.Int).Mul(x, x)
	x3 := new(big.Int).Mul(x2, x)
	three := big.NewInt(3)

	// Newton's method: y_new = y - f(y) / f'(y)
	// f(y) = x^3*y + x*y^3 - k
	// f'(y) = x^3 + 3*x*y^2
	for i := 0; i < 255; i++ {
		y2 := new(big.Int).Mul(y, y)
		y3 := new(big.Int).Mul(y2, y)

		// f(y) = x^3*y + x*y^3 - k
		fy := new(big.Int).Add(
			new(big.Int).Mul(x3, y),
			new(big.Int).Mul(x, y3),
		)
		fy.Sub(fy, k)

		// f'(y) = x^3 + 3*x*y^2
		fpy := new(big.Int).Add(
			x3,
			new(big.Int).Mul(three, new(big.Int).Mul(x, y2)),
		)

		if fpy.Sign() <= 0 {
			return nil
		}

		// delta = f(y) / f'(y)
		delta := new(big.Int).Div(fy, fpy)

		// Convergence check
		if delta.Sign() == 0 {
			return y
		}
		if delta.CmpAbs(big.NewInt(1)) <= 0 {
			// If f(y) > 0, y is slightly too high, subtract 1
			if fy.Sign() > 0 {
				y.Sub(y, big.NewInt(1))
			}
			return y
		}

		y.Sub(y, delta)

		// Safety: y must remain positive
		if y.Sign() <= 0 {
			return nil
		}
	}

	// Did not converge
	return y
}

// GetPrice calculates the output amount for a given input using on-chain reserves.
func (c *SolidlyClient) GetPrice(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (*big.Int, error) {
	poolAddr, err := c.GetPairAddress(ctx, tokenIn, tokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, poolAddr)
	if err != nil {
		return nil, err
	}

	isStable, err := c.IsStablePool(ctx, poolAddr)
	if err != nil {
		// Default to volatile if we can't determine
		isStable = false
	}

	var reserveIn, reserveOut *big.Int
	if reserves.Token0 == tokenIn {
		reserveIn = reserves.Reserve0
		reserveOut = reserves.Reserve1
	} else {
		reserveIn = reserves.Reserve1
		reserveOut = reserves.Reserve0
	}

	amountOut := c.GetAmountOut(amountIn, reserveIn, reserveOut, isStable)
	if amountOut == nil {
		return nil, ErrNoLiquidity
	}

	return amountOut, nil
}

// EstimateSwap estimates the result of a swap.
func (c *SolidlyClient) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
	poolAddr, err := c.GetPairAddress(ctx, params.TokenIn, params.TokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, poolAddr)
	if err != nil {
		return nil, err
	}

	isStable, _ := c.IsStablePool(ctx, poolAddr)

	var reserveIn, reserveOut *big.Int
	if reserves.Token0 == params.TokenIn {
		reserveIn = reserves.Reserve0
		reserveOut = reserves.Reserve1
	} else {
		reserveIn = reserves.Reserve1
		reserveOut = reserves.Reserve0
	}

	amountOut := c.GetAmountOut(params.AmountIn, reserveIn, reserveOut, isStable)
	if amountOut == nil {
		return nil, ErrNoLiquidity
	}

	priceImpact := CalculatePriceImpact(params.AmountIn, amountOut, reserveIn, reserveOut)

	poolFee := c.GetPoolFee(ctx, poolAddr)
	fee := new(big.Int).Mul(params.AmountIn, big.NewInt(int64(poolFee)))
	fee = fee.Div(fee, big.NewInt(10000))

	path := params.Path
	if len(path) == 0 {
		path = []common.Address{params.TokenIn, params.TokenOut}
	}

	return &SwapEstimate{
		AmountOut:   amountOut,
		PriceImpact: priceImpact,
		GasEstimate: SolidlyGasEstimateSwap,
		Route:       path,
		Fee:         fee,
	}, nil
}

// BuildSwapTx builds a swap transaction for a Solidly router.
func (c *SolidlyClient) BuildSwapTx(ctx context.Context, params *SwapParams) (*types.Transaction, error) {
	wallet := c.client.GetWallet()
	if wallet == nil {
		return nil, evm.ErrWalletNotLoaded
	}

	// Determine if the pool is stable
	poolAddr, err := c.GetPairAddress(ctx, params.TokenIn, params.TokenOut)
	if err != nil {
		return nil, err
	}
	isStable, _ := c.IsStablePool(ctx, poolAddr)

	// Build route struct for Solidly router
	type Route struct {
		From    common.Address
		To      common.Address
		Stable  bool
		Factory common.Address
	}
	routes := []Route{{
		From:    params.TokenIn,
		To:      params.TokenOut,
		Stable:  isStable,
		Factory: c.factoryAddr,
	}}

	deadline := params.Deadline
	if deadline == nil {
		deadline = DefaultSwapDeadline()
	}

	data, err := c.routerABI.Pack(
		"swapExactTokensForTokens",
		params.AmountIn,
		params.MinAmountOut,
		routes,
		params.Recipient,
		deadline,
	)
	if err != nil {
		return nil, fmt.Errorf("pack solidly swap data: %w", err)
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
		SolidlyGasLimitSwap,
		gasPrice,
		data,
	)
	if err != nil {
		return nil, err
	}

	return tx, nil
}

// GetAllPoolsLength returns the total number of pools in the Solidly factory.
func (c *SolidlyClient) GetAllPoolsLength(ctx context.Context) (uint64, error) {
	ethClient, err := c.client.GetClient()
	if err != nil {
		return 0, err
	}

	data, err := c.factoryABI.Pack("allPoolsLength")
	if err != nil {
		return 0, fmt.Errorf("pack allPoolsLength: %w", err)
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: data,
	}, nil)
	if err != nil {
		return 0, fmt.Errorf("call allPoolsLength: %w", err)
	}

	if len(result) < 32 {
		return 0, fmt.Errorf("allPoolsLength returned %d bytes", len(result))
	}

	length := new(big.Int).SetBytes(result[:32])
	return length.Uint64(), nil
}

// GetPoolByIndex returns the pool address at a given index.
func (c *SolidlyClient) GetPoolByIndex(ctx context.Context, index uint64) (common.Address, error) {
	ethClient, err := c.client.GetClient()
	if err != nil {
		return common.Address{}, err
	}

	data, err := c.factoryABI.Pack("allPools", new(big.Int).SetUint64(index))
	if err != nil {
		return common.Address{}, fmt.Errorf("pack allPools: %w", err)
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &c.factoryAddr,
		Data: data,
	}, nil)
	if err != nil {
		return common.Address{}, fmt.Errorf("call allPools(%d): %w", index, err)
	}

	if len(result) < 32 {
		return common.Address{}, fmt.Errorf("allPools returned %d bytes", len(result))
	}

	return common.BytesToAddress(result[12:32]), nil
}

// DiscoverTopPairs discovers pools from the Solidly factory.
func (c *SolidlyClient) DiscoverTopPairs(ctx context.Context, maxPairs int, _ decimal.Decimal) ([]*DiscoveredPair, error) {
	totalPools, err := c.GetAllPoolsLength(ctx)
	if err != nil {
		return nil, fmt.Errorf("get pools count: %w", err)
	}

	logger.Info("Solidly factory pool count",
		logger.String("dex", c.name),
		logger.Uint64("total", totalPools),
	)

	if totalPools == 0 {
		return nil, nil
	}

	var discovered []*DiscoveredPair
	errCount := 0

	for i := uint64(0); i < totalPools; i++ {
		if ctx.Err() != nil {
			break
		}
		if maxPairs > 0 && len(discovered) >= maxPairs {
			break
		}

		poolAddr, err := c.GetPoolByIndex(ctx, i)
		if err != nil {
			errCount++
			if errCount > 50 {
				return discovered, fmt.Errorf("too many errors: %w", err)
			}
			continue
		}
		if poolAddr == (common.Address{}) {
			continue
		}

		ethClient, err := c.client.GetClient()
		if err != nil {
			continue
		}

		token0, err := c.callAddressGetter(ctx, ethClient, poolAddr, "token0")
		if err != nil {
			errCount++
			continue
		}
		token1, err := c.callAddressGetter(ctx, ethClient, poolAddr, "token1")
		if err != nil {
			errCount++
			continue
		}

		if token0 == (common.Address{}) || token1 == (common.Address{}) {
			continue
		}

		errCount = 0
		discovered = append(discovered, &DiscoveredPair{
			PairAddress:  poolAddr,
			Token0:       token0,
			Token1:       token1,
			Reserve0:     big.NewInt(0),
			Reserve1:     big.NewInt(0),
			LiquidityUSD: decimal.Zero,
		})

		if len(discovered)%500 == 0 {
			logger.Info("Solidly pool discovery progress",
				logger.String("dex", c.name),
				logger.Int("discovered", len(discovered)),
				logger.Uint64("of_total", totalPools),
			)
		}
	}

	logger.Info("Solidly pool discovery completed",
		logger.String("dex", c.name),
		logger.Int("discovered", len(discovered)),
		logger.Uint64("factory_total", totalPools),
	)

	return discovered, nil
}

// callAddressGetter is a helper to call a no-arg function returning an address.
func (c *SolidlyClient) callAddressGetter(ctx context.Context, ethClient interface {
	CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)
}, target common.Address, method string) (common.Address, error) {
	data, err := c.poolABI.Pack(method)
	if err != nil {
		return common.Address{}, fmt.Errorf("pack %s: %w", method, err)
	}

	result, err := ethClient.CallContract(ctx, ethereum.CallMsg{
		To:   &target,
		Data: data,
	}, nil)
	if err != nil {
		return common.Address{}, fmt.Errorf("call %s: %w", method, err)
	}

	if len(result) < 32 {
		return common.Address{}, fmt.Errorf("%s returned %d bytes", method, len(result))
	}

	return common.BytesToAddress(result[12:32]), nil
}
