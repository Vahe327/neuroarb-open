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
	// DeDust opcodes
	DedustOpSwap         uint32 = 0xe3a0d482
	DedustOpDeposit      uint32 = 0x95db9d39
	DedustOpWithdraw     uint32 = 0x861eb5ad
	DedustOpSwapInternal uint32 = 0xea06185d

	// DeDust fee (0.3%)
	DedustFeeBps = 30

	// Asset types
	AssetTypeNative uint8 = 0 // TON
	AssetTypeJetton uint8 = 1 // Jetton

	// DeDust gas amounts (in nanoTON)
	DedustGasAmount     int64 = 300000000 // 0.3 TON for gas
	DedustForwardAmount int64 = 250000000 // 0.25 TON forward

	// DedustSwapDeadline is the default deadline for DeDust swap transactions
	DedustSwapDeadline = 3 * time.Minute
)

// DedustClient implements DEX client for DeDust
type DedustClient struct {
	api         ton.APIClientWrapped
	vaultAddr   *address.Address
	factoryAddr *address.Address
	poolCache   map[string]*address.Address
	poolCacheMu sync.RWMutex
	watcher     *tonpkg.TransactionWatcher
	watcherMu   sync.Mutex
}

// NewDedustClient creates a new DeDust client
func NewDedustClient(api ton.APIClientWrapped, cfg *config.DedustConfig) (*DedustClient, error) {
	vaultAddr, err := address.ParseAddr(cfg.VaultAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid vault address: %w", err)
	}

	factoryAddr, err := address.ParseAddr(cfg.FactoryAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid factory address: %w", err)
	}

	logger.Info("DeDust client initialized",
		logger.String("vault", vaultAddr.String()),
		logger.String("factory", factoryAddr.String()),
	)

	return &DedustClient{
		api:         api,
		vaultAddr:   vaultAddr,
		factoryAddr: factoryAddr,
		poolCache:   make(map[string]*address.Address),
	}, nil
}

// GetName returns the DEX name
func (c *DedustClient) GetName() string {
	return "DeDust"
}

// GetType returns the DEX type
func (c *DedustClient) GetType() DEXType {
	return DEXTypeDedust
}

// GetFee returns the fee in basis points
func (c *DedustClient) GetFee() int {
	return DedustFeeBps
}

// GetPoolAddress returns the pool address for a token pair
func (c *DedustClient) GetPoolAddress(ctx context.Context, token0, token1 *address.Address) (*address.Address, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency("ton", "dedust_get_pool", time.Since(start))
	}()

	// Check cache
	cacheKey := fmt.Sprintf("%s_%s", c.getAssetKey(token0), c.getAssetKey(token1))

	c.poolCacheMu.RLock()
	if poolAddr, ok := c.poolCache[cacheKey]; ok {
		c.poolCacheMu.RUnlock()
		return poolAddr, nil
	}
	c.poolCacheMu.RUnlock()

	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Build asset cells
	asset0 := c.buildAssetCell(token0)
	asset1 := c.buildAssetCell(token1)

	// Call get_pool_address on factory
	result, err := c.api.RunGetMethod(
		ctx, master, c.factoryAddr,
		"get_pool_address",
		big.NewInt(0), // pool_type = volatile
		asset0.BeginParse(),
		asset1.BeginParse(),
	)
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

// buildAssetCell builds a DeDust asset cell
func (c *DedustClient) buildAssetCell(token *address.Address) *cell.Cell {
	builder := cell.BeginCell()

	if token == nil || IsTONAddress(token) {
		// Native TON
		builder.MustStoreUInt(uint64(AssetTypeNative), 4)
	} else {
		// Jetton
		builder.MustStoreUInt(uint64(AssetTypeJetton), 4).
			MustStoreInt(int64(token.Workchain()), 8).
			MustStoreSlice(token.Data(), 256)
	}

	return builder.EndCell()
}

// getAssetKey returns a string key for an asset
func (c *DedustClient) getAssetKey(token *address.Address) string {
	if token == nil || IsTONAddress(token) {
		return "ton"
	}
	return token.String()
}

// GetReserves returns the reserves for a pool
func (c *DedustClient) GetReserves(ctx context.Context, poolAddress *address.Address) (*Reserves, error) {
	start := time.Now()
	defer func() {
		metrics.Get().RecordRPCLatency("ton", "dedust_get_reserves", time.Since(start))
	}()

	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Call get_reserves
	result, err := c.api.RunGetMethod(ctx, master, poolAddress, "get_reserves")
	if err != nil {
		return nil, fmt.Errorf("failed to get reserves: %w", err)
	}

	reserve0 := result.MustInt(0)
	reserve1 := result.MustInt(1)

	// Get pool assets
	assetsResult, err := c.api.RunGetMethod(ctx, master, poolAddress, "get_assets")
	if err != nil {
		logger.Warn("Failed to get pool assets",
			logger.String("pool", poolAddress.String()),
			logger.Err(err),
		)
	}

	reserves := &Reserves{
		Reserve0:    reserve0,
		Reserve1:    reserve1,
		PoolAddress: poolAddress,
		Fee:         DedustFeeBps,
		Timestamp:   time.Now(),
	}

	// Parse assets if available
	if assetsResult != nil && len(assetsResult.AsTuple()) >= 2 {
		reserves.Token0 = c.parseAssetAddress(assetsResult.MustSlice(0))
		reserves.Token1 = c.parseAssetAddress(assetsResult.MustSlice(1))
	}

	return reserves, nil
}

// parseAssetAddress parses an asset address from slice
func (c *DedustClient) parseAssetAddress(slice *cell.Slice) *address.Address {
	assetType, err := slice.LoadUInt(4)
	if err != nil {
		return nil
	}

	if assetType == uint64(AssetTypeNative) {
		return nil // TON
	}

	// Jetton
	workchain, err := slice.LoadInt(8)
	if err != nil {
		return nil
	}

	addrData, err := slice.LoadSlice(256)
	if err != nil {
		return nil
	}

	return address.NewAddress(0, byte(workchain), addrData)
}

// GetPrice calculates the output amount for a given input
func (c *DedustClient) GetPrice(ctx context.Context, tokenIn, tokenOut *address.Address, amountIn *big.Int) (*big.Int, error) {
	poolAddr, err := c.GetPoolAddress(ctx, tokenIn, tokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, poolAddr)
	if err != nil {
		return nil, err
	}

	// Determine direction based on asset order in pool
	var reserveIn, reserveOut *big.Int

	token0Key := c.getAssetKey(reserves.Token0)
	tokenInKey := c.getAssetKey(tokenIn)

	if token0Key == tokenInKey {
		reserveIn = reserves.Reserve0
		reserveOut = reserves.Reserve1
	} else {
		reserveIn = reserves.Reserve1
		reserveOut = reserves.Reserve0
	}

	amountOut := CalculateAmountOut(amountIn, reserveIn, reserveOut, DedustFeeBps)
	if amountOut == nil {
		return nil, errors.New("failed to calculate output amount")
	}

	return amountOut, nil
}

// EstimateSwap estimates the result of a swap
func (c *DedustClient) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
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

	token0Key := c.getAssetKey(reserves.Token0)
	tokenInKey := c.getAssetKey(params.TokenIn)

	if token0Key == tokenInKey {
		reserveIn = reserves.Reserve0
		reserveOut = reserves.Reserve1
	} else {
		reserveIn = reserves.Reserve1
		reserveOut = reserves.Reserve0
	}

	amountOut := CalculateAmountOut(params.AmountIn, reserveIn, reserveOut, DedustFeeBps)
	if amountOut == nil {
		return nil, errors.New("failed to calculate output amount")
	}

	priceImpact := CalculatePriceImpact(params.AmountIn, amountOut, reserveIn, reserveOut)

	// Calculate fee
	fee := new(big.Int).Mul(params.AmountIn, big.NewInt(int64(DedustFeeBps)))
	fee = new(big.Int).Div(fee, big.NewInt(10000))

	// Calculate min amount out with 1% slippage
	minAmountOut := CalculateMinAmountOut(amountOut, 100)

	return &SwapEstimate{
		AmountOut:    amountOut,
		PriceImpact:  priceImpact,
		Fee:          fee,
		Route:        []string{c.getAssetKey(params.TokenIn), c.getAssetKey(params.TokenOut)},
		MinAmountOut: minAmountOut,
	}, nil
}

// BuildSwapMessage builds a swap message for DeDust
func (c *DedustClient) BuildSwapMessage(params *SwapParams) (*cell.Cell, error) {
	if params.TokenIn == nil && params.TokenOut == nil {
		return nil, errors.New("at least one token address required")
	}

	// Build swap step
	swapStep := cell.BeginCell().
		MustStoreUInt(0, 1). // pool_kind = volatile
		MustStoreUInt(0, 1). // limit = none
		MustStoreRef(c.buildAssetCell(params.TokenOut)).
		EndCell()

	// Build swap params
	swapParams := cell.BeginCell().
		MustStoreUInt(uint64(time.Now().Add(DedustSwapDeadline).Unix()), 32). // deadline
		MustStoreAddr(params.Recipient).                                      // recipient
		MustStoreAddr(params.Recipient).                                      // referral (same as recipient)
		MustStoreBoolBit(false).                                              // fulfill_payload = none
		MustStoreBoolBit(false).                                              // reject_payload = none
		EndCell()

	// Build forward payload
	forwardPayload := cell.BeginCell().
		MustStoreUInt(uint64(DedustOpSwap), 32).
		MustStoreRef(c.buildAssetCell(params.TokenIn)).
		MustStoreRef(swapStep).
		MustStoreRef(swapParams).
		MustStoreBigCoins(params.MinAmountOut).
		EndCell()

	return forwardPayload, nil
}

// BuildSwapTransaction builds a complete swap transaction for DeDust
func (c *DedustClient) BuildSwapTransaction(ctx context.Context, params *SwapParams) (*SwapTransaction, error) {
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

	// Determine gas amount based on token type
	gasAmount := big.NewInt(DedustGasAmount)
	forwardAmount := big.NewInt(DedustForwardAmount)

	if IsTONAddress(params.TokenIn) {
		// For TON -> Jetton, gas is included in the swap amount
		gasAmount = new(big.Int).Add(params.AmountIn, big.NewInt(DedustGasAmount))
	}

	return &SwapTransaction{
		PoolAddress:   poolAddr,
		TokenIn:       params.TokenIn,
		TokenOut:      params.TokenOut,
		AmountIn:      params.AmountIn,
		MinAmountOut:  params.MinAmountOut,
		ExpectedOut:   estimate.AmountOut,
		Payload:       swapPayload,
		GasAmount:     gasAmount,
		ForwardAmount: forwardAmount,
	}, nil
}

// GetPoolInfo returns detailed pool information
func (c *DedustClient) GetPoolInfo(ctx context.Context, poolAddress *address.Address) (*PoolInfo, error) {
	reserves, err := c.GetReserves(ctx, poolAddress)
	if err != nil {
		return nil, err
	}

	return &PoolInfo{
		Address:     poolAddress,
		DEX:         DEXTypeDedust,
		Reserve0:    reserves.Reserve0,
		Reserve1:    reserves.Reserve1,
		TotalSupply: reserves.TotalSupply,
		Fee:         DedustFeeBps,
	}, nil
}

// GetVaultAddress returns the vault address
func (c *DedustClient) GetVaultAddress() *address.Address {
	return c.vaultAddr
}

// GetFactoryAddress returns the factory address
func (c *DedustClient) GetFactoryAddress() *address.Address {
	return c.factoryAddr
}

// GetNativeVault returns the native TON vault address for swaps
func (c *DedustClient) GetNativeVault(ctx context.Context) (*address.Address, error) {
	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Build native asset cell
	nativeAsset := cell.BeginCell().
		MustStoreUInt(uint64(AssetTypeNative), 4).
		EndCell()

	// Call get_vault_address on factory
	result, err := c.api.RunGetMethod(
		ctx, master, c.factoryAddr,
		"get_vault_address",
		nativeAsset.BeginParse(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get native vault: %w", err)
	}

	return result.MustSlice(0).MustLoadAddr(), nil
}

// GetJettonVault returns the jetton vault address for a specific jetton
func (c *DedustClient) GetJettonVault(ctx context.Context, jettonMaster *address.Address) (*address.Address, error) {
	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Build jetton asset cell
	jettonAsset := c.buildAssetCell(jettonMaster)

	// Call get_vault_address on factory
	result, err := c.api.RunGetMethod(
		ctx, master, c.factoryAddr,
		"get_vault_address",
		jettonAsset.BeginParse(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get jetton vault: %w", err)
	}

	return result.MustSlice(0).MustLoadAddr(), nil
}

// SubscribePoolUpdates subscribes to pool state changes via transaction watching
// This replaces REST API polling with direct Liteserver monitoring
func (c *DedustClient) SubscribePoolUpdates(ctx context.Context, pools []*address.Address) (<-chan *PoolUpdate, error) {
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

				// Only process DeDust swaps
				if tx.OpCode != tonpkg.OpDedustSwap {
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
					DEX:          DEXTypeDedust,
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
					logger.Warn("DeDust updates channel full")
				}
			}
		}
	}()

	logger.Info("DeDust pool subscriptions started",
		logger.Int("pools", len(pools)),
	)

	return updates, nil
}

// StopWatcher stops the transaction watcher
func (c *DedustClient) StopWatcher() {
	c.watcherMu.Lock()
	defer c.watcherMu.Unlock()

	if c.watcher != nil {
		c.watcher.Stop()
		c.watcher = nil
	}
}
