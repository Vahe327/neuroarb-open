package dex

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/shopspring/decimal"
	solanapkg "neuroarb/internal/blockchain/solana"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// Jupiter/Meteora constants
const (
	// Meteora Dynamic AMM Program ID (used by Jupiter)
	MeteoraDynamicAMMProgramID = "Eo7WjKq67rjJQSZxS6z3YkapzY3eMj6Xy8X5EQVn5UaB"

	// Meteora DLMM (Dynamic Liquidity Market Maker) Program ID
	MeteoraDLMMProgramID = "LBUZKhRxPF3XUpBCjp4YzTKgLccjZhTSDM9YuVaPwxo"

	// Default fee: 0.25% = 25 basis points (varies by pool)
	JupiterDefaultFeeBps = 25

	// Meteora Dynamic AMM account layout offsets
	// Based on Meteora's pool structure
	meteoraDiscriminatorOffset  = 0   // [8]byte
	meteoraLpMintOffset         = 8   // pubkey (32 bytes)
	meteoraTokenAMintOffset     = 40  // pubkey (32 bytes)
	meteoraTokenBMintOffset     = 72  // pubkey (32 bytes)
	meteoraAVaultOffset         = 104 // pubkey (32 bytes)
	meteoraBVaultOffset         = 136 // pubkey (32 bytes)
	meteoraAVaultLpOffset       = 168 // pubkey (32 bytes)
	meteoraBVaultLpOffset       = 200 // pubkey (32 bytes)
	meteoraAVaultLpBumpOffset   = 232 // u8
	meteoraEnabledOffset        = 233 // bool
	meteoraAdminTokenAFeeOffset = 234 // pubkey (32 bytes)
	meteoraAdminTokenBFeeOffset = 266 // pubkey (32 bytes)
	meteoraAdminOffset          = 298 // pubkey (32 bytes)
	meteoraFeesOffset           = 330 // Fees struct
	meteoraPoolTypeOffset       = 346 // u8
	meteoraStakeOffset          = 347 // pubkey (32 bytes)
	meteoraTotalLockedLpOffset  = 379 // u64
	// Virtual reserves for pricing
	meteoraVirtualPriceOffset = 387 // Virtual price data
)

// JupiterClient implements DEXClient for Jupiter (via Meteora pools)
type JupiterClient struct {
	client        *solanapkg.SolanaClient
	programID     solana.PublicKey
	dlmmProgramID solana.PublicKey
	poolCache     map[string]*PoolInfo
	poolCacheMu   sync.RWMutex
	subscriptions map[string]context.CancelFunc
	subsMu        sync.RWMutex
	ctx           context.Context
	cancel        context.CancelFunc
	closed        atomic.Bool
}

// NewJupiterClient creates a new Jupiter/Meteora client
func NewJupiterClient(client *solanapkg.SolanaClient) (*JupiterClient, error) {
	programID := solana.MustPublicKeyFromBase58(MeteoraDynamicAMMProgramID)
	dlmmProgramID := solana.MustPublicKeyFromBase58(MeteoraDLMMProgramID)

	ctx, cancel := context.WithCancel(context.Background())

	jupiter := &JupiterClient{
		client:        client,
		programID:     programID,
		dlmmProgramID: dlmmProgramID,
		poolCache:     make(map[string]*PoolInfo),
		subscriptions: make(map[string]context.CancelFunc),
		ctx:           ctx,
		cancel:        cancel,
	}

	logger.Info("Jupiter/Meteora client initialized",
		logger.String("dynamic_amm_program", programID.String()),
		logger.String("dlmm_program", dlmmProgramID.String()),
	)

	return jupiter, nil
}

// GetName returns the DEX name
func (c *JupiterClient) GetName() string {
	return "Jupiter"
}

// GetType returns the DEX type
func (c *JupiterClient) GetType() DEXType {
	return DEXTypeJupiter
}

// GetFee returns the default fee in basis points
func (c *JupiterClient) GetFee() int {
	return JupiterDefaultFeeBps
}

// GetPoolAddress returns pool address for a token pair
func (c *JupiterClient) GetPoolAddress(ctx context.Context, tokenA, tokenB solana.PublicKey) (solana.PublicKey, error) {
	cacheKey := fmt.Sprintf("%s_%s", tokenA.String(), tokenB.String())
	reverseCacheKey := fmt.Sprintf("%s_%s", tokenB.String(), tokenA.String())

	c.poolCacheMu.RLock()
	if pool, ok := c.poolCache[cacheKey]; ok {
		c.poolCacheMu.RUnlock()
		return pool.Address, nil
	}
	if pool, ok := c.poolCache[reverseCacheKey]; ok {
		c.poolCacheMu.RUnlock()
		return pool.Address, nil
	}
	c.poolCacheMu.RUnlock()

	return solana.PublicKey{}, fmt.Errorf("pool not found for %s/%s", tokenA, tokenB)
}

// RegisterPool registers a known pool address
func (c *JupiterClient) RegisterPool(pool solana.PublicKey, info *PoolInfo) {
	cacheKey := fmt.Sprintf("%s_%s", info.TokenA.String(), info.TokenB.String())

	c.poolCacheMu.Lock()
	c.poolCache[cacheKey] = info
	c.poolCache[pool.String()] = info
	c.poolCacheMu.Unlock()

	logger.Debug("Registered Jupiter/Meteora pool",
		logger.String("pool", pool.String()),
		logger.String("token_a", info.TokenA.String()),
		logger.String("token_b", info.TokenB.String()),
	)
}

// GetReserves returns current pool reserves
func (c *JupiterClient) GetReserves(ctx context.Context, pool solana.PublicKey) (*Reserves, error) {
	if c.closed.Load() {
		return nil, fmt.Errorf("client closed")
	}

	// Get pool account data
	accountInfo, err := c.client.GetAccountInfo(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("get account info: %w", err)
	}

	if accountInfo == nil {
		return nil, fmt.Errorf("account not found: %s", pool)
	}

	data := accountInfo.Data.GetBinary()
	if len(data) < 200 {
		return nil, fmt.Errorf("invalid pool data size: %d", len(data))
	}

	// Parse Meteora pool data
	reserves, err := c.parseMeteoraPoolData(pool, data)
	if err != nil {
		return nil, fmt.Errorf("parse pool data: %w", err)
	}

	return reserves, nil
}

// parseMeteoraPoolData parses Meteora Dynamic AMM pool account data
func (c *JupiterClient) parseMeteoraPoolData(pool solana.PublicKey, data []byte) (*Reserves, error) {
	if len(data) < 200 {
		return nil, fmt.Errorf("data too short: %d bytes", len(data))
	}

	// Extract token mints
	tokenAMint := solana.PublicKeyFromBytes(data[meteoraTokenAMintOffset : meteoraTokenAMintOffset+32])
	tokenBMint := solana.PublicKeyFromBytes(data[meteoraTokenBMintOffset : meteoraTokenBMintOffset+32])

	// Extract vault addresses
	vaultA := solana.PublicKeyFromBytes(data[meteoraAVaultOffset : meteoraAVaultOffset+32])
	vaultB := solana.PublicKeyFromBytes(data[meteoraBVaultOffset : meteoraBVaultOffset+32])

	ctx := context.Background()

	// Get vault A balance
	vaultABalance, decimalsA, err := c.client.GetTokenBalance(ctx, vaultA)
	if err != nil {
		return nil, fmt.Errorf("get vault A balance: %w", err)
	}

	// Get vault B balance
	vaultBBalance, decimalsB, err := c.client.GetTokenBalance(ctx, vaultB)
	if err != nil {
		return nil, fmt.Errorf("get vault B balance: %w", err)
	}

	// Cache pool info
	c.poolCacheMu.Lock()
	c.poolCache[pool.String()] = &PoolInfo{
		Address:   pool,
		DEX:       DEXTypeJupiter,
		TokenA:    tokenAMint,
		TokenB:    tokenBMint,
		VaultA:    vaultA,
		VaultB:    vaultB,
		Fee:       JupiterDefaultFeeBps,
		DecimalsA: decimalsA,
		DecimalsB: decimalsB,
	}
	c.poolCacheMu.Unlock()

	return &Reserves{
		TokenA:      tokenAMint,
		TokenB:      tokenBMint,
		ReserveA:    vaultABalance,
		ReserveB:    vaultBBalance,
		PoolAddress: pool,
		Fee:         JupiterDefaultFeeBps,
		Timestamp:   time.Now(),
	}, nil
}

// GetPrice returns price of tokenIn in terms of tokenOut
func (c *JupiterClient) GetPrice(ctx context.Context, tokenIn, tokenOut solana.PublicKey, amountIn *big.Int) (*big.Int, error) {
	pool, err := c.GetPoolAddress(ctx, tokenIn, tokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, pool)
	if err != nil {
		return nil, err
	}

	// Determine direction
	var reserveIn, reserveOut *big.Int
	if reserves.TokenA == tokenIn {
		reserveIn = reserves.ReserveA
		reserveOut = reserves.ReserveB
	} else {
		reserveIn = reserves.ReserveB
		reserveOut = reserves.ReserveA
	}

	// Calculate output using constant product formula
	amountOut := CalculateAmountOut(amountIn, reserveIn, reserveOut, reserves.Fee)

	return amountOut, nil
}

// EstimateSwap estimates swap result
func (c *JupiterClient) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
	reserves, err := c.GetReserves(ctx, params.Pool)
	if err != nil {
		return nil, err
	}

	var reserveIn, reserveOut *big.Int
	if reserves.TokenA == params.TokenIn {
		reserveIn = reserves.ReserveA
		reserveOut = reserves.ReserveB
	} else {
		reserveIn = reserves.ReserveB
		reserveOut = reserves.ReserveA
	}

	amountOut := CalculateAmountOut(params.AmountIn, reserveIn, reserveOut, reserves.Fee)
	priceImpact := CalculatePriceImpact(params.AmountIn, amountOut, reserveIn, reserveOut)

	// Calculate min amount out with slippage
	slippageMultiplier := decimal.NewFromInt(1).Sub(params.Slippage)
	minAmountOutDec := decimal.NewFromBigInt(amountOut, 0).Mul(slippageMultiplier)
	minAmountOut := minAmountOutDec.BigInt()

	// Calculate fee
	feeDec := decimal.NewFromBigInt(params.AmountIn, 0).Mul(decimal.NewFromInt(int64(reserves.Fee))).Div(decimal.NewFromInt(10000))
	fee := feeDec.BigInt()

	return &SwapEstimate{
		AmountIn:     params.AmountIn,
		AmountOut:    amountOut,
		MinAmountOut: minAmountOut,
		PriceImpact:  priceImpact,
		Fee:          fee,
		Route: []SwapHop{
			{
				Pool:     params.Pool,
				DEX:      DEXTypeJupiter,
				TokenIn:  params.TokenIn,
				TokenOut: params.TokenOut,
			},
		},
	}, nil
}

// SubscribePoolUpdates subscribes to pool state changes via WebSocket
func (c *JupiterClient) SubscribePoolUpdates(ctx context.Context, pools []solana.PublicKey) (<-chan *PoolUpdate, error) {
	updates := make(chan *PoolUpdate, 1000)

	for _, pool := range pools {
		poolCopy := pool
		go c.subscribeToPool(ctx, poolCopy, updates)
	}

	logger.Info("Jupiter pool subscriptions started",
		logger.Int("pool_count", len(pools)),
	)

	return updates, nil
}

// subscribeToPool handles WebSocket subscription for a single pool
func (c *JupiterClient) subscribeToPool(ctx context.Context, pool solana.PublicKey, updates chan<- *PoolUpdate) {
	poolStr := pool.String()

	// Create cancellable context for this subscription
	subCtx, cancel := context.WithCancel(ctx)
	c.subsMu.Lock()
	c.subscriptions[poolStr] = cancel
	c.subsMu.Unlock()

	defer func() {
		c.subsMu.Lock()
		delete(c.subscriptions, poolStr)
		c.subsMu.Unlock()
	}()

	// Subscribe to account changes
	accountUpdates, err := c.client.SubscribeAccount(subCtx, pool)
	if err != nil {
		logger.Error("Failed to subscribe to Jupiter pool",
			logger.String("pool", poolStr),
			logger.Err(err),
		)
		return
	}

	logger.Debug("Subscribed to Jupiter pool",
		logger.String("pool", poolStr),
	)

	for {
		select {
		case <-subCtx.Done():
			return
		case update, ok := <-accountUpdates:
			if !ok {
				logger.Warn("Jupiter pool subscription channel closed",
					logger.String("pool", poolStr),
				)
				return
			}

			// Parse pool data and emit update
			poolUpdate := c.parsePoolUpdate(pool, update)
			if poolUpdate != nil {
				select {
				case updates <- poolUpdate:
					metrics.Get().IncrementCounter("solana_jupiter_updates", map[string]string{
						"pool": pool.String()[:8],
					})
				default:
					logger.Warn("Jupiter updates channel full, dropping update")
				}
			}
		}
	}
}

// parsePoolUpdate parses account update into PoolUpdate
func (c *JupiterClient) parsePoolUpdate(pool solana.PublicKey, update *solanapkg.AccountUpdate) *PoolUpdate {
	if update == nil || len(update.Data) < 200 {
		return nil
	}

	data := update.Data

	// Extract token mints
	tokenAMint := solana.PublicKeyFromBytes(data[meteoraTokenAMintOffset : meteoraTokenAMintOffset+32])
	tokenBMint := solana.PublicKeyFromBytes(data[meteoraTokenBMintOffset : meteoraTokenBMintOffset+32])

	// For Meteora, we need to get vault balances separately
	// This is done via RPC call since WebSocket only gives us the pool account
	reserves, err := c.GetReserves(context.Background(), pool)
	if err != nil {
		logger.Debug("Failed to get reserves for pool update",
			logger.String("pool", pool.String()),
			logger.Err(err),
		)
		return nil
	}

	// Get cached pool info for decimals
	c.poolCacheMu.RLock()
	poolInfo := c.poolCache[pool.String()]
	c.poolCacheMu.RUnlock()

	var decimalsA, decimalsB uint8 = 9, 9 // Default to 9 (SOL decimals)
	if poolInfo != nil {
		decimalsA = poolInfo.DecimalsA
		decimalsB = poolInfo.DecimalsB
	}

	// Calculate price
	price := CalculatePrice(reserves.ReserveA, reserves.ReserveB, decimalsA, decimalsB)
	priceReverse := decimal.Zero
	if !price.IsZero() {
		priceReverse = decimal.NewFromInt(1).Div(price)
	}

	return &PoolUpdate{
		Pool:         pool,
		DEX:          DEXTypeJupiter,
		TokenA:       tokenAMint,
		TokenB:       tokenBMint,
		ReserveA:     reserves.ReserveA,
		ReserveB:     reserves.ReserveB,
		Price:        price,
		PriceReverse: priceReverse,
		DecimalsA:    decimalsA,
		DecimalsB:    decimalsB,
		Slot:         update.Slot,
		Timestamp:    update.Timestamp,
	}
}

// Close closes the client and all subscriptions
func (c *JupiterClient) Close() error {
	if c.closed.Swap(true) {
		return nil // Already closed
	}

	// Cancel all subscriptions
	c.subsMu.Lock()
	for _, cancel := range c.subscriptions {
		cancel()
	}
	c.subscriptions = make(map[string]context.CancelFunc)
	c.subsMu.Unlock()

	c.cancel()

	logger.Info("Jupiter client closed")
	return nil
}

// parseDLMMPoolData parses Meteora DLMM pool data (concentrated liquidity)
func (c *JupiterClient) parseDLMMPoolData(pool solana.PublicKey, data []byte) (*Reserves, error) {
	if len(data) < 150 {
		return nil, fmt.Errorf("DLMM data too short: %d bytes", len(data))
	}

	// DLMM has different structure - simplified parsing
	// Offsets for DLMM pool
	const (
		dlmmTokenXMintOffset = 8  // pubkey
		dlmmTokenYMintOffset = 40 // pubkey
		dlmmReserveXOffset   = 72 // pubkey (vault)
		dlmmReserveYOffset   = 104
		dlmmBinStepOffset    = 136 // u16
	)

	tokenXMint := solana.PublicKeyFromBytes(data[dlmmTokenXMintOffset : dlmmTokenXMintOffset+32])
	tokenYMint := solana.PublicKeyFromBytes(data[dlmmTokenYMintOffset : dlmmTokenYMintOffset+32])

	binStep := binary.LittleEndian.Uint16(data[dlmmBinStepOffset : dlmmBinStepOffset+2])

	// Get vault balances
	vaultX := solana.PublicKeyFromBytes(data[dlmmReserveXOffset : dlmmReserveXOffset+32])
	vaultY := solana.PublicKeyFromBytes(data[dlmmReserveYOffset : dlmmReserveYOffset+32])

	ctx := context.Background()

	reserveX, _, err := c.client.GetTokenBalance(ctx, vaultX)
	if err != nil {
		return nil, fmt.Errorf("get vault X balance: %w", err)
	}

	reserveY, _, err := c.client.GetTokenBalance(ctx, vaultY)
	if err != nil {
		return nil, fmt.Errorf("get vault Y balance: %w", err)
	}

	// Fee based on bin step (typically binStep / 10000)
	fee := int(binStep)

	return &Reserves{
		TokenA:      tokenXMint,
		TokenB:      tokenYMint,
		ReserveA:    reserveX,
		ReserveB:    reserveY,
		PoolAddress: pool,
		Fee:         fee,
		Timestamp:   time.Now(),
	}, nil
}
