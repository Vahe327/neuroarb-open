package dex

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/tvm/cell"

	tonpkg "neuroarb/internal/blockchain/ton"
	"neuroarb/internal/config"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

const (
	// STON.fi opcodes
	StonfiOpSwap       uint32 = 0x25938561
	StonfiOpProvideLiq uint32 = 0xfcf9e58f
	StonfiOpDirectSwap uint32 = 0xf93bb43f

	// STON.fi fee (0.3%)
	StonfiFeeBps = 30

	// STON.fi gas amounts (in nanoTON)
	StonfiGasAmount     int64 = 300000000 // 0.3 TON for gas
	StonfiForwardAmount int64 = 250000000 // 0.25 TON forward
)

var (
	ErrPoolNotFound = errors.New("pool not found")
	ErrInvalidPool  = errors.New("invalid pool data")
)

// STONfiClient implements DEX client for STON.fi
type STONfiClient struct {
	api         ton.APIClientWrapped
	routerAddr  *address.Address
	factoryAddr *address.Address
	poolCache   map[string]*address.Address
	poolCacheMu sync.RWMutex
	watcher     *tonpkg.TransactionWatcher
	watcherMu   sync.Mutex
}

// NewSTONfiClient creates a new STON.fi client
func NewSTONfiClient(api ton.APIClientWrapped, cfg *config.STONfiConfig) (*STONfiClient, error) {
	routerAddr, err := address.ParseAddr(cfg.RouterAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid router address: %w", err)
	}

	factoryAddr, err := address.ParseAddr(cfg.FactoryAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid factory address: %w", err)
	}

	logger.Info("STON.fi client initialized",
		logger.String("router", routerAddr.String()),
		logger.String("factory", factoryAddr.String()),
	)

	return &STONfiClient{
		api:         api,
		routerAddr:  routerAddr,
		factoryAddr: factoryAddr,
		poolCache:   make(map[string]*address.Address),
	}, nil
}

// GetName returns the DEX name
func (c *STONfiClient) GetName() string {
	return "STON.fi"
}

// GetType returns the DEX type
func (c *STONfiClient) GetType() DEXType {
	return DEXTypeSTONfi
}

// GetFee returns the fee in basis points
func (c *STONfiClient) GetFee() int {
	return StonfiFeeBps
}

// GetPoolAddress returns the pool address for a token pair
func (c *STONfiClient) GetPoolAddress(ctx context.Context, token0, token1 *address.Address) (*address.Address, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency("ton", "stonfi_get_pool", time.Since(start))
	}()

	// Check cache
	cacheKey := fmt.Sprintf("%s_%s", token0.String(), token1.String())
	reverseCacheKey := fmt.Sprintf("%s_%s", token1.String(), token0.String())

	c.poolCacheMu.RLock()
	if poolAddr, ok := c.poolCache[cacheKey]; ok {
		c.poolCacheMu.RUnlock()
		return poolAddr, nil
	}
	if poolAddr, ok := c.poolCache[reverseCacheKey]; ok {
		c.poolCacheMu.RUnlock()
		return poolAddr, nil
	}
	c.poolCacheMu.RUnlock()

	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Build cell with token addresses
	paramsCell := cell.BeginCell().
		MustStoreAddr(token0).
		MustStoreAddr(token1).
		EndCell()

	// Call get_pool_address on router
	result, err := c.api.RunGetMethod(ctx, master, c.routerAddr, "get_pool_address", paramsCell.BeginParse())
	if err != nil {
		return nil, fmt.Errorf("failed to get pool address: %w", err)
	}

	poolAddr := result.MustSlice(0).MustLoadAddr()

	// Verify pool exists
	account, err := c.api.GetAccount(ctx, master, poolAddr)
	if err != nil {
		return nil, err
	}

	if !account.IsActive {
		return nil, ErrPoolNotFound
	}

	// Cache the result
	c.poolCacheMu.Lock()
	c.poolCache[cacheKey] = poolAddr
	c.poolCacheMu.Unlock()

	return poolAddr, nil
}

// GetReserves returns the reserves for a pool
func (c *STONfiClient) GetReserves(ctx context.Context, poolAddress *address.Address) (*Reserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency("ton", "stonfi_get_reserves", time.Since(start))
	}()

	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Call get_pool_data
	result, err := c.api.RunGetMethod(ctx, master, poolAddress, "get_pool_data")
	if err != nil {
		return nil, fmt.Errorf("failed to get pool data: %w", err)
	}

	// Parse results
	// STON.fi pool data structure:
	// reserve0, reserve1, token0_address, token1_address, lp_fee, protocol_fee, ...
	reserve0 := result.MustInt(0)
	reserve1 := result.MustInt(1)
	token0 := result.MustSlice(2).MustLoadAddr()
	token1 := result.MustSlice(3).MustLoadAddr()

	reserves := &Reserves{
		Token0:      token0,
		Token1:      token1,
		Reserve0:    reserve0,
		Reserve1:    reserve1,
		PoolAddress: poolAddress,
		Fee:         StonfiFeeBps,
		Timestamp:   time.Now(),
	}

	// Try to get total supply if available
	if len(result.AsTuple()) > 6 {
		reserves.TotalSupply = result.MustInt(6)
	}

	return reserves, nil
}

// GetPrice calculates the output amount for a given input
func (c *STONfiClient) GetPrice(ctx context.Context, tokenIn, tokenOut *address.Address, amountIn *big.Int) (*big.Int, error) {
	poolAddr, err := c.GetPoolAddress(ctx, tokenIn, tokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, poolAddr)
	if err != nil {
		return nil, err
	}

	// Determine which reserve is which
	var reserveIn, reserveOut *big.Int
	if reserves.Token0.String() == tokenIn.String() {
		reserveIn = reserves.Reserve0
		reserveOut = reserves.Reserve1
	} else {
		reserveIn = reserves.Reserve1
		reserveOut = reserves.Reserve0
	}

	amountOut := CalculateAmountOut(amountIn, reserveIn, reserveOut, StonfiFeeBps)
	if amountOut == nil {
		return nil, errors.New("failed to calculate output amount")
	}

	return amountOut, nil
}

// EstimateSwap estimates the result of a swap
func (c *STONfiClient) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
	poolAddr, err := c.GetPoolAddress(ctx, params.TokenIn, params.TokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, poolAddr)
	if err != nil {
		return nil, err
	}

	// Determine direction
	var reserveIn, reserveOut *big.Int
	if reserves.Token0.String() == params.TokenIn.String() {
		reserveIn = reserves.Reserve0
		reserveOut = reserves.Reserve1
	} else {
		reserveIn = reserves.Reserve1
		reserveOut = reserves.Reserve0
	}

	amountOut := CalculateAmountOut(params.AmountIn, reserveIn, reserveOut, StonfiFeeBps)
	if amountOut == nil {
		return nil, errors.New("failed to calculate output amount")
	}

	priceImpact := CalculatePriceImpact(params.AmountIn, amountOut, reserveIn, reserveOut)

	// Calculate fee
	fee := new(big.Int).Mul(params.AmountIn, big.NewInt(int64(StonfiFeeBps)))
	fee = new(big.Int).Div(fee, big.NewInt(10000))

	// Calculate min amount out with 1% slippage
	minAmountOut := CalculateMinAmountOut(amountOut, 100)

	return &SwapEstimate{
		AmountOut:    amountOut,
		PriceImpact:  priceImpact,
		Fee:          fee,
		Route:        []string{params.TokenIn.String(), params.TokenOut.String()},
		MinAmountOut: minAmountOut,
	}, nil
}

// BuildSwapMessage builds a swap message for STON.fi
func (c *STONfiClient) BuildSwapMessage(params *SwapParams) (*cell.Cell, error) {
	if params.TokenIn == nil || params.TokenOut == nil {
		return nil, errors.New("token addresses required")
	}

	// Build forward payload for the swap
	// STON.fi swap payload structure:
	// op (32) | query_id (64) | min_out (coins) | to_address | refund_address | ...

	forwardPayload := cell.BeginCell().
		MustStoreUInt(uint64(StonfiOpSwap), 32).
		MustStoreUInt(params.QueryID, 64).
		MustStoreBigCoins(params.MinAmountOut).
		MustStoreAddr(params.Recipient).
		MustStoreBoolBit(params.ReferralAddr != nil)

	if params.ReferralAddr != nil {
		forwardPayload.MustStoreAddr(params.ReferralAddr)
	}

	return forwardPayload.EndCell(), nil
}

// BuildSwapTransaction builds a complete swap transaction
func (c *STONfiClient) BuildSwapTransaction(ctx context.Context, params *SwapParams) (*SwapTransaction, error) {
	poolAddr, err := c.GetPoolAddress(ctx, params.TokenIn, params.TokenOut)
	if err != nil {
		return nil, err
	}

	// Estimate swap
	estimate, err := c.EstimateSwap(ctx, params)
	if err != nil {
		return nil, err
	}

	// Update min amount if not set
	if params.MinAmountOut == nil || params.MinAmountOut.Cmp(big.NewInt(0)) == 0 {
		params.MinAmountOut = estimate.MinAmountOut
	}

	// Build swap payload
	swapPayload, err := c.BuildSwapMessage(params)
	if err != nil {
		return nil, err
	}

	// For jetton swaps, we need to send jettons to the pool with forward payload
	// The message goes: Wallet -> Jetton Wallet -> Pool

	return &SwapTransaction{
		PoolAddress:   poolAddr,
		TokenIn:       params.TokenIn,
		TokenOut:      params.TokenOut,
		AmountIn:      params.AmountIn,
		MinAmountOut:  params.MinAmountOut,
		ExpectedOut:   estimate.AmountOut,
		Payload:       swapPayload,
		GasAmount:     big.NewInt(StonfiGasAmount),
		ForwardAmount: big.NewInt(StonfiForwardAmount),
	}, nil
}

// SwapTransaction represents a prepared swap transaction
type SwapTransaction struct {
	PoolAddress   *address.Address
	TokenIn       *address.Address
	TokenOut      *address.Address
	AmountIn      *big.Int
	MinAmountOut  *big.Int
	ExpectedOut   *big.Int
	Payload       *cell.Cell
	GasAmount     *big.Int
	ForwardAmount *big.Int
}

// GetPoolInfo returns detailed pool information
func (c *STONfiClient) GetPoolInfo(ctx context.Context, poolAddress *address.Address) (*PoolInfo, error) {
	reserves, err := c.GetReserves(ctx, poolAddress)
	if err != nil {
		return nil, err
	}

	return &PoolInfo{
		Address:     poolAddress,
		DEX:         DEXTypeSTONfi,
		Reserve0:    reserves.Reserve0,
		Reserve1:    reserves.Reserve1,
		TotalSupply: reserves.TotalSupply,
		Fee:         StonfiFeeBps,
	}, nil
}

// GetRouterAddress returns the router address
func (c *STONfiClient) GetRouterAddress() *address.Address {
	return c.routerAddr
}

// GetFactoryAddress returns the factory address
func (c *STONfiClient) GetFactoryAddress() *address.Address {
	return c.factoryAddr
}

// SubscribePoolUpdates subscribes to pool state changes via transaction watching
// This replaces REST API polling with direct Liteserver monitoring
func (c *STONfiClient) SubscribePoolUpdates(ctx context.Context, pools []*address.Address) (<-chan *PoolUpdate, error) {
	c.watcherMu.Lock()
	defer c.watcherMu.Unlock()

	// Create watcher if not exists
	if c.watcher == nil {
		c.watcher = tonpkg.NewTransactionWatcher(c.api, pools)
		if err := c.watcher.Start(ctx); err != nil {
			return nil, fmt.Errorf("start watcher: %w", err)
		}
	} else {
		// Add new pools to existing watcher
		for _, pool := range pools {
			if err := c.watcher.AddPool(pool); err != nil {
				logger.Warn("Failed to add pool to watcher",
					logger.String("pool", pool.String()),
					logger.Err(err),
				)
			}
		}
	}

	// Create output channel
	updates := make(chan *PoolUpdate, 1000)

	// Start goroutine to convert watcher updates to PoolUpdate format
	go func() {
		defer close(updates)

		watcherUpdates := c.watcher.GetUpdates()
		for {
			select {
			case <-ctx.Done():
				return
			case tx, ok := <-watcherUpdates:
				if !ok {
					return
				}

				// Only process STON.fi swaps
				if tx.OpCode != tonpkg.OpStonfiSwap {
					continue
				}

				if tx.Reserves == nil {
					continue
				}

				// Calculate prices
				decimals0 := uint8(9) // Default TON decimals
				decimals1 := uint8(9)

				price := CalculatePriceFromReserves(
					tx.Reserves.Reserve0,
					tx.Reserves.Reserve1,
					decimals0,
					decimals1,
				)
				priceReverse := decimal.Zero
				if !price.IsZero() {
					priceReverse = decimal.NewFromInt(1).Div(price)
				}

				poolUpdate := &PoolUpdate{
					Pool:         tx.Pool,
					DEX:          DEXTypeSTONfi,
					Token0:       tx.Reserves.Token0,
					Token1:       tx.Reserves.Token1,
					Reserve0:     tx.Reserves.Reserve0,
					Reserve1:     tx.Reserves.Reserve1,
					Price:        price,
					PriceReverse: priceReverse,
					TxLT:         tx.TxLT,
					Timestamp:    tx.Timestamp,
				}

				select {
				case updates <- poolUpdate:
				default:
					logger.Warn("STON.fi updates channel full")
				}
			}
		}
	}()

	logger.Info("STON.fi pool subscriptions started",
		logger.Int("pools", len(pools)),
	)

	return updates, nil
}

// StopWatcher stops the transaction watcher
func (c *STONfiClient) StopWatcher() {
	c.watcherMu.Lock()
	defer c.watcherMu.Unlock()

	if c.watcher != nil {
		c.watcher.Stop()
		c.watcher = nil
	}
}

// CalculatePriceFromReserves calculates price from reserves with decimal adjustment
func CalculatePriceFromReserves(reserve0, reserve1 *big.Int, decimals0, decimals1 uint8) decimal.Decimal {
	if reserve0 == nil || reserve1 == nil {
		return decimal.Zero
	}
	if reserve0.Sign() <= 0 || reserve1.Sign() <= 0 {
		return decimal.Zero
	}

	dec0 := decimal.NewFromBigInt(reserve0, -int32(decimals0))
	dec1 := decimal.NewFromBigInt(reserve1, -int32(decimals1))

	return dec1.Div(dec0)
}
