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

// Orca Whirlpool constants
const (
	// Orca Whirlpool Program ID
	OrcaWhirlpoolProgramID = "whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc"

	// Default fee: 0.3% = 30 basis points (varies by pool)
	OrcaDefaultFeeBps = 30

	// Whirlpool account data layout offsets (total: 653 bytes)
	whirlpoolDiscriminatorOffset = 0   // [8]byte
	whirlpoolConfigOffset        = 8   // pubkey (32 bytes)
	whirlpoolBumpOffset          = 40  // [1]byte
	tickSpacingOffset            = 41  // u16 (2 bytes)
	tickSpacingSeedOffset        = 43  // [2]byte
	feeRateOffset                = 45  // u16 (2 bytes)
	protocolFeeRateOffset        = 47  // u16 (2 bytes)
	liquidityOffset              = 49  // u128 (16 bytes)
	sqrtPriceOffset              = 65  // u128 (16 bytes)
	tickCurrentIndexOffset       = 81  // i32 (4 bytes)
	protocolFeeOwedAOffset       = 85  // u64 (8 bytes)
	protocolFeeOwedBOffset       = 93  // u64 (8 bytes)
	tokenMintAOffset             = 101 // pubkey (32 bytes)
	tokenVaultAOffset            = 133 // pubkey (32 bytes)
	feeGrowthGlobalAOffset       = 165 // u128 (16 bytes)
	tokenMintBOffset             = 181 // pubkey (32 bytes)
	tokenVaultBOffset            = 213 // pubkey (32 bytes)
	feeGrowthGlobalBOffset       = 245 // u128 (16 bytes)
	rewardLastUpdatedTimestamp   = 261 // u64 (8 bytes)
	// rewards[0..2] - 3 reward infos, each 128 bytes
)

// OrcaClient implements DEXClient for Orca Whirlpool
type OrcaClient struct {
	client        *solanapkg.SolanaClient
	programID     solana.PublicKey
	poolCache     map[string]*PoolInfo
	poolCacheMu   sync.RWMutex
	subscriptions map[string]context.CancelFunc
	subsMu        sync.RWMutex
	ctx           context.Context
	cancel        context.CancelFunc
	closed        atomic.Bool
}

// WhirlpoolState represents decoded Whirlpool state
type WhirlpoolState struct {
	TokenMintA  solana.PublicKey
	TokenMintB  solana.PublicKey
	TokenVaultA solana.PublicKey
	TokenVaultB solana.PublicKey
	TickSpacing int16
	FeeRate     uint16 // in hundredths of a basis point
	SqrtPrice   *big.Int
	TickCurrent int32
	Liquidity   *big.Int
}

// NewOrcaClient creates a new Orca Whirlpool client
func NewOrcaClient(client *solanapkg.SolanaClient) (*OrcaClient, error) {
	programID := solana.MustPublicKeyFromBase58(OrcaWhirlpoolProgramID)

	ctx, cancel := context.WithCancel(context.Background())

	orca := &OrcaClient{
		client:        client,
		programID:     programID,
		poolCache:     make(map[string]*PoolInfo),
		subscriptions: make(map[string]context.CancelFunc),
		ctx:           ctx,
		cancel:        cancel,
	}

	logger.Info("Orca Whirlpool client initialized",
		logger.String("program_id", programID.String()),
	)

	return orca, nil
}

// GetName returns the DEX name
func (c *OrcaClient) GetName() string {
	return "Orca"
}

// GetType returns the DEX type
func (c *OrcaClient) GetType() DEXType {
	return DEXTypeOrca
}

// GetFee returns the default fee in basis points
func (c *OrcaClient) GetFee() int {
	return OrcaDefaultFeeBps
}

// GetPoolAddress returns pool address for a token pair
func (c *OrcaClient) GetPoolAddress(ctx context.Context, tokenA, tokenB solana.PublicKey) (solana.PublicKey, error) {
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

	return solana.PublicKey{}, fmt.Errorf("pool not found for %s/%s - use RegisterPool to add known pools", tokenA, tokenB)
}

// RegisterPool registers a known pool address
func (c *OrcaClient) RegisterPool(pool solana.PublicKey, info *PoolInfo) {
	cacheKey := fmt.Sprintf("%s_%s", info.TokenA.String(), info.TokenB.String())

	c.poolCacheMu.Lock()
	c.poolCache[cacheKey] = info
	c.poolCache[pool.String()] = info
	c.poolCacheMu.Unlock()

	logger.Debug("Registered Orca pool",
		logger.String("pool", pool.String()),
		logger.String("token_a", info.TokenA.String()),
		logger.String("token_b", info.TokenB.String()),
	)
}

// GetReserves returns current pool reserves
// For CLMM (concentrated liquidity), we approximate reserves from sqrtPrice and liquidity
func (c *OrcaClient) GetReserves(ctx context.Context, pool solana.PublicKey) (*Reserves, error) {
	start := time.Now()

	state, err := c.getWhirlpoolState(ctx, pool)
	if err != nil {
		return nil, err
	}

	// Get vault balances for actual reserves
	vaultA, err := c.client.GetAccountInfo(ctx, state.TokenVaultA)
	if err != nil {
		return nil, fmt.Errorf("get vault A: %w", err)
	}

	vaultB, err := c.client.GetAccountInfo(ctx, state.TokenVaultB)
	if err != nil {
		return nil, fmt.Errorf("get vault B: %w", err)
	}

	// Parse SPL token account balances (amount is at offset 64)
	reserveA := binary.LittleEndian.Uint64(vaultA.Data.GetBinary()[64:72])
	reserveB := binary.LittleEndian.Uint64(vaultB.Data.GetBinary()[64:72])

	// Fee rate is in hundredths of a basis point
	feeBps := int(state.FeeRate) / 100

	metrics.Get().RecordRPCLatency("solana", "orca_get_reserves", time.Since(start))

	return &Reserves{
		TokenA:      state.TokenMintA,
		TokenB:      state.TokenMintB,
		ReserveA:    new(big.Int).SetUint64(reserveA),
		ReserveB:    new(big.Int).SetUint64(reserveB),
		PoolAddress: pool,
		Fee:         feeBps,
		Timestamp:   time.Now(),
	}, nil
}

// getWhirlpoolState decodes Whirlpool account data
func (c *OrcaClient) getWhirlpoolState(ctx context.Context, pool solana.PublicKey) (*WhirlpoolState, error) {
	accountInfo, err := c.client.GetAccountInfo(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("get account info: %w", err)
	}

	data := accountInfo.Data.GetBinary()
	if len(data) < 270 {
		return nil, fmt.Errorf("invalid whirlpool data size: %d", len(data))
	}

	return c.decodeWhirlpoolState(data)
}

// decodeWhirlpoolState decodes Whirlpool account data
func (c *OrcaClient) decodeWhirlpoolState(data []byte) (*WhirlpoolState, error) {
	if len(data) < 270 {
		return nil, fmt.Errorf("data too short: %d bytes", len(data))
	}

	state := &WhirlpoolState{}

	// Tick spacing (u16 at offset 41)
	state.TickSpacing = int16(binary.LittleEndian.Uint16(data[tickSpacingOffset : tickSpacingOffset+2]))

	// Fee rate (u16 at offset 45) - in hundredths of a basis point
	state.FeeRate = binary.LittleEndian.Uint16(data[feeRateOffset : feeRateOffset+2])

	// Liquidity (u128 at offset 49)
	state.Liquidity = new(big.Int).SetBytes(reverseBytes(data[liquidityOffset : liquidityOffset+16]))

	// SqrtPrice (u128 at offset 65) - Q64.64 fixed point
	state.SqrtPrice = new(big.Int).SetBytes(reverseBytes(data[sqrtPriceOffset : sqrtPriceOffset+16]))

	// Tick current (i32 at offset 81)
	state.TickCurrent = int32(binary.LittleEndian.Uint32(data[tickCurrentIndexOffset : tickCurrentIndexOffset+4]))

	// Token mint A (pubkey at offset 101)
	copy(state.TokenMintA[:], data[tokenMintAOffset:tokenMintAOffset+32])

	// Token vault A (pubkey at offset 133)
	copy(state.TokenVaultA[:], data[tokenVaultAOffset:tokenVaultAOffset+32])

	// Token mint B (pubkey at offset 181)
	copy(state.TokenMintB[:], data[tokenMintBOffset:tokenMintBOffset+32])

	// Token vault B (pubkey at offset 213)
	copy(state.TokenVaultB[:], data[tokenVaultBOffset:tokenVaultBOffset+32])

	return state, nil
}

// reverseBytes reverses a byte slice (for little-endian u128)
func reverseBytes(b []byte) []byte {
	reversed := make([]byte, len(b))
	for i := 0; i < len(b); i++ {
		reversed[i] = b[len(b)-1-i]
	}
	return reversed
}

// q64 is 2^64 as big.Int for Q64.64 fixed-point arithmetic
var q64 = new(big.Int).Exp(big.NewInt(2), big.NewInt(64), nil)

// sqrtPriceToPrice converts Q64.64 sqrt price to decimal price using pure big.Int math
func sqrtPriceToPrice(sqrtPrice *big.Int, decimalsA, decimalsB uint8) decimal.Decimal {
	if sqrtPrice == nil || sqrtPrice.Sign() == 0 {
		return decimal.Zero
	}

	// sqrtPrice is Q64.64 fixed point
	// price = (sqrtPrice / 2^64)^2 * 10^(decimalsA - decimalsB)
	// = sqrtPrice^2 / 2^128 * 10^(decimalsA - decimalsB)

	// sqrtPrice^2
	sqrtPriceSq := new(big.Int).Mul(sqrtPrice, sqrtPrice)

	// Use decimal for precise division
	numerator := decimal.NewFromBigInt(sqrtPriceSq, 0)
	denominator := decimal.NewFromBigInt(new(big.Int).Mul(q64, q64), 0) // 2^128

	price := numerator.Div(denominator)

	// Adjust for decimal difference
	decDiff := int(decimalsA) - int(decimalsB)
	if decDiff != 0 {
		adjustment := decimal.New(1, int32(decDiff)) // 10^decDiff
		price = price.Mul(adjustment)
	}

	return price
}

// calculateCLMMReserves calculates virtual reserves from sqrtPrice and liquidity
// For concentrated liquidity: reserveA = L * 2^64 / sqrtPrice, reserveB = L * sqrtPrice / 2^64
func calculateCLMMReserves(sqrtPrice, liquidity *big.Int) (reserveA, reserveB *big.Int) {
	if sqrtPrice == nil || sqrtPrice.Sign() == 0 || liquidity == nil || liquidity.Sign() == 0 {
		return big.NewInt(0), big.NewInt(0)
	}

	// reserveA (token A) = L * 2^64 / sqrtPrice
	numeratorA := new(big.Int).Mul(liquidity, q64)
	reserveA = new(big.Int).Div(numeratorA, sqrtPrice)

	// reserveB (token B) = L * sqrtPrice / 2^64
	numeratorB := new(big.Int).Mul(liquidity, sqrtPrice)
	reserveB = new(big.Int).Div(numeratorB, q64)

	return reserveA, reserveB
}

// fetchTokenDecimals fetches token decimals from SPL mint account
func (c *OrcaClient) fetchTokenDecimals(ctx context.Context, mint solana.PublicKey) (uint8, error) {
	info, err := c.client.GetAccountInfo(ctx, mint)
	if err != nil {
		return 0, fmt.Errorf("get mint account %s: %w", mint, err)
	}
	data := info.Data.GetBinary()
	if len(data) < 45 {
		return 0, fmt.Errorf("mint account data too short: %d", len(data))
	}
	// SPL Token mint layout: decimals at offset 44 (u8)
	return data[44], nil
}

// GetPrice returns price of tokenIn in terms of tokenOut
func (c *OrcaClient) GetPrice(ctx context.Context, tokenIn, tokenOut solana.PublicKey, amountIn *big.Int) (*big.Int, error) {
	pool, err := c.GetPoolAddress(ctx, tokenIn, tokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, pool)
	if err != nil {
		return nil, err
	}

	var reserveIn, reserveOut *big.Int
	if tokenIn.Equals(reserves.TokenA) {
		reserveIn = reserves.ReserveA
		reserveOut = reserves.ReserveB
	} else {
		reserveIn = reserves.ReserveB
		reserveOut = reserves.ReserveA
	}

	// Use constant product formula (approximation for CLMM)
	amountOut := CalculateAmountOut(amountIn, reserveIn, reserveOut, reserves.Fee)
	return amountOut, nil
}

// EstimateSwap estimates swap result
func (c *OrcaClient) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
	reserves, err := c.GetReserves(ctx, params.Pool)
	if err != nil {
		return nil, err
	}

	var reserveIn, reserveOut *big.Int
	if params.TokenIn.Equals(reserves.TokenA) {
		reserveIn = reserves.ReserveA
		reserveOut = reserves.ReserveB
	} else {
		reserveIn = reserves.ReserveB
		reserveOut = reserves.ReserveA
	}

	amountOut := CalculateAmountOut(params.AmountIn, reserveIn, reserveOut, reserves.Fee)
	priceImpact := CalculatePriceImpact(params.AmountIn, amountOut, reserveIn, reserveOut)

	slippageMultiplier := decimal.NewFromInt(1).Sub(params.Slippage)
	minAmountOut := decimal.NewFromBigInt(amountOut, 0).Mul(slippageMultiplier).BigInt()

	feeAmount := new(big.Int).Mul(params.AmountIn, big.NewInt(int64(reserves.Fee)))
	feeAmount = feeAmount.Div(feeAmount, big.NewInt(10000))

	return &SwapEstimate{
		AmountIn:     params.AmountIn,
		AmountOut:    amountOut,
		MinAmountOut: minAmountOut,
		PriceImpact:  priceImpact,
		Fee:          feeAmount,
		Route: []SwapHop{{
			Pool:     params.Pool,
			DEX:      DEXTypeOrca,
			TokenIn:  params.TokenIn,
			TokenOut: params.TokenOut,
		}},
	}, nil
}

// SubscribePoolUpdates subscribes to pool state changes via WebSocket
func (c *OrcaClient) SubscribePoolUpdates(ctx context.Context, pools []solana.PublicKey) (<-chan *PoolUpdate, error) {
	updates := make(chan *PoolUpdate, 1000)

	for i, pool := range pools {
		poolStr := pool.String()

		c.subsMu.Lock()
		if _, exists := c.subscriptions[poolStr]; exists {
			c.subsMu.Unlock()
			continue
		}

		subCtx, subCancel := context.WithCancel(ctx)
		c.subscriptions[poolStr] = subCancel
		c.subsMu.Unlock()

		// Rate-limit subscriptions: 10 per second to avoid WS overload
		if i > 0 && i%10 == 0 {
			select {
			case <-ctx.Done():
				return updates, nil
			case <-time.After(time.Second):
			}
		}

		go c.subscribeToPool(subCtx, pool, updates)
	}

	return updates, nil
}

// subscribeToPool handles WebSocket subscription for a single pool
func (c *OrcaClient) subscribeToPool(ctx context.Context, pool solana.PublicKey, updates chan<- *PoolUpdate) {
	poolStr := pool.String()

	defer func() {
		c.subsMu.Lock()
		delete(c.subscriptions, poolStr)
		c.subsMu.Unlock()
		logger.Debug("Orca pool subscription closed", logger.String("pool", poolStr))
	}()

	accountUpdates, err := c.client.SubscribeAccount(ctx, pool)
	if err != nil {
		logger.Error("Failed to subscribe to Orca pool",
			logger.String("pool", poolStr),
			logger.Err(err),
		)
		return
	}

	logger.Info("Subscribed to Orca pool",
		logger.String("pool", poolStr),
	)

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.ctx.Done():
			return
		case update, ok := <-accountUpdates:
			if !ok {
				logger.Warn("Orca subscription channel closed",
					logger.String("pool", poolStr),
				)
				return
			}

			state, err := c.decodeWhirlpoolState(update.Data)
			if err != nil {
				logger.Error("Failed to decode Orca pool update",
					logger.String("pool", poolStr),
					logger.Err(err),
				)
				continue
			}

			// Get or fetch decimals (one-time per pool)
			c.poolCacheMu.RLock()
			poolInfo := c.poolCache[poolStr]
			c.poolCacheMu.RUnlock()

			var decimalsA, decimalsB uint8
			if poolInfo != nil {
				decimalsA = poolInfo.DecimalsA
				decimalsB = poolInfo.DecimalsB
			} else {
				// Fetch token mint decimals (one-time per pool)
				fetchCtx, fetchCancel := context.WithTimeout(ctx, 5*time.Second)
				dA, errA := c.fetchTokenDecimals(fetchCtx, state.TokenMintA)
				dB, errB := c.fetchTokenDecimals(fetchCtx, state.TokenMintB)
				fetchCancel()

				if errA != nil || errB != nil {
					logger.Warn("Failed to fetch Orca token decimals, skipping pool",
						logger.String("pool", poolStr),
						logger.Err(errA),
					)
					continue
				}
				decimalsA = dA
				decimalsB = dB

				// Cache for future updates
				feeBps := int(state.FeeRate) / 100
				c.RegisterPool(pool, &PoolInfo{
					Address:   pool,
					DEX:       DEXTypeOrca,
					TokenA:    state.TokenMintA,
					TokenB:    state.TokenMintB,
					VaultA:    state.TokenVaultA,
					VaultB:    state.TokenVaultB,
					Fee:       feeBps,
					DecimalsA: decimalsA,
					DecimalsB: decimalsB,
				})
			}

			// Calculate price from sqrtPrice using pure decimal arithmetic
			price := sqrtPriceToPrice(state.SqrtPrice, decimalsA, decimalsB)
			priceReverse := decimal.Zero
			if !price.IsZero() {
				priceReverse = decimal.NewFromInt(1).Div(price)
			}

			// Calculate virtual reserves from CLMM formula
			reserveA, reserveB := calculateCLMMReserves(state.SqrtPrice, state.Liquidity)

			poolUpdate := &PoolUpdate{
				Pool:         pool,
				DEX:          DEXTypeOrca,
				TokenA:       state.TokenMintA,
				TokenB:       state.TokenMintB,
				ReserveA:     reserveA,
				ReserveB:     reserveB,
				Price:        price,
				PriceReverse: priceReverse,
				DecimalsA:    decimalsA,
				DecimalsB:    decimalsB,
				Slot:         update.Slot,
				Timestamp:    update.Timestamp,
			}

			select {
			case updates <- poolUpdate:
				metrics.Get().IncrementCounter("solana_orca_updates", map[string]string{
					"pool": poolStr[:8],
				})
			default:
				logger.Warn("Orca updates channel full",
					logger.String("pool", poolStr),
				)
			}
		}
	}
}

// UnsubscribePool unsubscribes from a pool
func (c *OrcaClient) UnsubscribePool(pool solana.PublicKey) {
	poolStr := pool.String()

	c.subsMu.Lock()
	if cancel, ok := c.subscriptions[poolStr]; ok {
		cancel()
		delete(c.subscriptions, poolStr)
	}
	c.subsMu.Unlock()
}

// Close closes the client
func (c *OrcaClient) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}

	c.cancel()

	c.subsMu.Lock()
	for _, cancel := range c.subscriptions {
		cancel()
	}
	c.subscriptions = make(map[string]context.CancelFunc)
	c.subsMu.Unlock()

	logger.Info("Orca client closed")
	return nil
}
