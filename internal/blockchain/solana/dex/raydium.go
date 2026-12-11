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

// Raydium AMM V4 constants
const (
	// Raydium AMM V4 Program ID
	RaydiumAMMProgramID = "675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8"

	// Fee: 0.25% = 25 basis points
	RaydiumFeeBps = 25

	// AMM V4 account data layout offsets
	// Total size: 752 bytes
	ammStatusOffset          = 0   // u64 (8 bytes)
	nonceOffset              = 8   // u64 (8 bytes)
	orderNumOffset           = 16  // u64 (8 bytes)
	depthOffset              = 24  // u64 (8 bytes)
	coinDecimalsOffset       = 32  // u64 (8 bytes)
	pcDecimalsOffset         = 40  // u64 (8 bytes)
	stateOffset              = 48  // u64 (8 bytes)
	resetFlagOffset          = 56  // u64 (8 bytes)
	minSizeOffset            = 64  // u64 (8 bytes)
	volMaxCutRatioOffset     = 72  // u64 (8 bytes)
	amountWaveRatioOffset    = 80  // u64 (8 bytes)
	coinLotSizeOffset        = 88  // u64 (8 bytes)
	pcLotSizeOffset          = 96  // u64 (8 bytes)
	minPriceMultiplierOffset = 104 // u64 (8 bytes)
	maxPriceMultiplierOffset = 112 // u64 (8 bytes)
	sysDecimalValueOffset    = 120 // u64 (8 bytes)
	// ... more fields ...
	coinVaultOffset = 336 // pubkey (32 bytes)
	pcVaultOffset   = 368 // pubkey (32 bytes)
	coinMintOffset  = 400 // pubkey (32 bytes)
	pcMintOffset    = 432 // pubkey (32 bytes)
	// Pool reserves offsets (critical for price calculation)
	poolCoinAmountOffset = 624 // u64 (8 bytes) - token A reserve
	poolPcAmountOffset   = 632 // u64 (8 bytes) - token B reserve
)

// RaydiumClient implements DEXClient for Raydium AMM V4
type RaydiumClient struct {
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

// NewRaydiumClient creates a new Raydium client
func NewRaydiumClient(client *solanapkg.SolanaClient) (*RaydiumClient, error) {
	programID := solana.MustPublicKeyFromBase58(RaydiumAMMProgramID)

	ctx, cancel := context.WithCancel(context.Background())

	raydium := &RaydiumClient{
		client:        client,
		programID:     programID,
		poolCache:     make(map[string]*PoolInfo),
		subscriptions: make(map[string]context.CancelFunc),
		ctx:           ctx,
		cancel:        cancel,
	}

	logger.Info("Raydium client initialized",
		logger.String("program_id", programID.String()),
	)

	return raydium, nil
}

// GetName returns the DEX name
func (c *RaydiumClient) GetName() string {
	return "Raydium"
}

// GetType returns the DEX type
func (c *RaydiumClient) GetType() DEXType {
	return DEXTypeRaydium
}

// GetFee returns the fee in basis points
func (c *RaydiumClient) GetFee() int {
	return RaydiumFeeBps
}

// GetPoolAddress returns pool address for a token pair
func (c *RaydiumClient) GetPoolAddress(ctx context.Context, tokenA, tokenB solana.PublicKey) (solana.PublicKey, error) {
	// Check cache first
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

	// For Raydium, pool addresses are not derived deterministically
	// They need to be looked up from a known list or discovered via getProgramAccounts
	// For now, return error - pools should be pre-cached
	return solana.PublicKey{}, fmt.Errorf("pool not found for %s/%s - use RegisterPool to add known pools", tokenA, tokenB)
}

// RegisterPool registers a known pool address
func (c *RaydiumClient) RegisterPool(pool solana.PublicKey, info *PoolInfo) {
	cacheKey := fmt.Sprintf("%s_%s", info.TokenA.String(), info.TokenB.String())

	c.poolCacheMu.Lock()
	c.poolCache[cacheKey] = info
	c.poolCache[pool.String()] = info
	c.poolCacheMu.Unlock()

	logger.Debug("Registered Raydium pool",
		logger.String("pool", pool.String()),
		logger.String("token_a", info.TokenA.String()),
		logger.String("token_b", info.TokenB.String()),
	)
}

// GetReserves returns current pool reserves
func (c *RaydiumClient) GetReserves(ctx context.Context, pool solana.PublicKey) (*Reserves, error) {
	start := time.Now()

	accountInfo, err := c.client.GetAccountInfo(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("get account info: %w", err)
	}

	data := accountInfo.Data.GetBinary()
	if len(data) < 640 {
		return nil, fmt.Errorf("invalid pool data size: %d", len(data))
	}

	reserves, err := c.decodeAMMState(pool, data)
	if err != nil {
		return nil, fmt.Errorf("decode amm state: %w", err)
	}

	metrics.Get().RecordRPCLatency("solana", "raydium_get_reserves", time.Since(start))

	return reserves, nil
}

// ErrUnsupportedPoolFormat indicates pool uses a different format (CPMM/CLMM)
var ErrUnsupportedPoolFormat = fmt.Errorf("unsupported pool format")

// DecodedAMMState contains reserves plus decimals read from account data
type DecodedAMMState struct {
	Reserves  *Reserves
	DecimalsA uint8
	DecimalsB uint8
}

// decodeAMMState decodes Raydium AMM V4 account data
func (c *RaydiumClient) decodeAMMState(pool solana.PublicKey, data []byte) (*Reserves, error) {
	decoded, err := c.decodeAMMStateFull(pool, data)
	if err != nil {
		return nil, err
	}
	return decoded.Reserves, nil
}

// decodeAMMStateFull decodes Raydium AMM V4 account data including decimals
func (c *RaydiumClient) decodeAMMStateFull(pool solana.PublicKey, data []byte) (*DecodedAMMState, error) {
	// AMM V4 requires at least 640 bytes (752 full, but reserves at 624-640)
	// CPMM pools have ~637 bytes and different layout - skip them
	if len(data) < 640 {
		return nil, ErrUnsupportedPoolFormat
	}

	// Read decimals from account data (u64 LE at offsets 32 and 40)
	coinDecimals := binary.LittleEndian.Uint64(data[coinDecimalsOffset : coinDecimalsOffset+8])
	pcDecimals := binary.LittleEndian.Uint64(data[pcDecimalsOffset : pcDecimalsOffset+8])

	// Sanity check decimals (0-18 are valid for SPL tokens)
	if coinDecimals > 18 {
		coinDecimals = 9 // fallback
	}
	if pcDecimals > 18 {
		pcDecimals = 6 // fallback
	}

	// Read reserve amounts (u64 little-endian)
	reserveA := binary.LittleEndian.Uint64(data[poolCoinAmountOffset : poolCoinAmountOffset+8])
	reserveB := binary.LittleEndian.Uint64(data[poolPcAmountOffset : poolPcAmountOffset+8])

	// Read token mints (pubkeys)
	var tokenA, tokenB solana.PublicKey
	copy(tokenA[:], data[coinMintOffset:coinMintOffset+32])
	copy(tokenB[:], data[pcMintOffset:pcMintOffset+32])

	return &DecodedAMMState{
		Reserves: &Reserves{
			TokenA:      tokenA,
			TokenB:      tokenB,
			ReserveA:    new(big.Int).SetUint64(reserveA),
			ReserveB:    new(big.Int).SetUint64(reserveB),
			PoolAddress: pool,
			Fee:         RaydiumFeeBps,
			Timestamp:   time.Now(),
		},
		DecimalsA: uint8(coinDecimals),
		DecimalsB: uint8(pcDecimals),
	}, nil
}

// GetPrice returns price of tokenIn in terms of tokenOut
func (c *RaydiumClient) GetPrice(ctx context.Context, tokenIn, tokenOut solana.PublicKey, amountIn *big.Int) (*big.Int, error) {
	pool, err := c.GetPoolAddress(ctx, tokenIn, tokenOut)
	if err != nil {
		return nil, err
	}

	reserves, err := c.GetReserves(ctx, pool)
	if err != nil {
		return nil, err
	}

	// Determine which reserve is in/out
	var reserveIn, reserveOut *big.Int
	if tokenIn.Equals(reserves.TokenA) {
		reserveIn = reserves.ReserveA
		reserveOut = reserves.ReserveB
	} else {
		reserveIn = reserves.ReserveB
		reserveOut = reserves.ReserveA
	}

	amountOut := CalculateAmountOut(amountIn, reserveIn, reserveOut, RaydiumFeeBps)
	return amountOut, nil
}

// EstimateSwap estimates swap result
func (c *RaydiumClient) EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error) {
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

	amountOut := CalculateAmountOut(params.AmountIn, reserveIn, reserveOut, RaydiumFeeBps)
	priceImpact := CalculatePriceImpact(params.AmountIn, amountOut, reserveIn, reserveOut)

	// Calculate min amount out with slippage
	slippageMultiplier := decimal.NewFromInt(1).Sub(params.Slippage)
	minAmountOut := decimal.NewFromBigInt(amountOut, 0).Mul(slippageMultiplier).BigInt()

	// Calculate fee
	feeAmount := new(big.Int).Mul(params.AmountIn, big.NewInt(RaydiumFeeBps))
	feeAmount = feeAmount.Div(feeAmount, big.NewInt(10000))

	return &SwapEstimate{
		AmountIn:     params.AmountIn,
		AmountOut:    amountOut,
		MinAmountOut: minAmountOut,
		PriceImpact:  priceImpact,
		Fee:          feeAmount,
		Route: []SwapHop{{
			Pool:     params.Pool,
			DEX:      DEXTypeRaydium,
			TokenIn:  params.TokenIn,
			TokenOut: params.TokenOut,
		}},
	}, nil
}

// SubscribePoolUpdates subscribes to pool state changes via WebSocket
func (c *RaydiumClient) SubscribePoolUpdates(ctx context.Context, pools []solana.PublicKey) (<-chan *PoolUpdate, error) {
	updates := make(chan *PoolUpdate, 1000)

	for i, pool := range pools {
		poolStr := pool.String()

		c.subsMu.Lock()
		if _, exists := c.subscriptions[poolStr]; exists {
			c.subsMu.Unlock()
			continue // Already subscribed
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

		// Start subscription goroutine
		go c.subscribeToPool(subCtx, pool, updates)
	}

	return updates, nil
}

// subscribeToPool handles WebSocket subscription for a single pool
func (c *RaydiumClient) subscribeToPool(ctx context.Context, pool solana.PublicKey, updates chan<- *PoolUpdate) {
	poolStr := pool.String()

	defer func() {
		c.subsMu.Lock()
		delete(c.subscriptions, poolStr)
		c.subsMu.Unlock()
		logger.Debug("Raydium pool subscription closed", logger.String("pool", poolStr))
	}()

	// Subscribe to account changes
	accountUpdates, err := c.client.SubscribeAccount(ctx, pool)
	if err != nil {
		logger.Error("Failed to subscribe to Raydium pool",
			logger.String("pool", poolStr),
			logger.Err(err),
		)
		return
	}

	logger.Info("Subscribed to Raydium pool",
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
				logger.Warn("Raydium subscription channel closed",
					logger.String("pool", poolStr),
				)
				return
			}

			// Decode the new state (with decimals from account data)
			decoded, err := c.decodeAMMStateFull(pool, update.Data)
			if err != nil {
				// Silently skip CPMM/CLMM pools - they have different format
				if err == ErrUnsupportedPoolFormat {
					continue
				}
				logger.Error("Failed to decode Raydium pool update",
					logger.String("pool", poolStr),
					logger.Err(err),
				)
				continue
			}

			reserves := decoded.Reserves
			decimalsA := decoded.DecimalsA
			decimalsB := decoded.DecimalsB

			// Auto-register pool info if not cached (one-time per pool)
			c.poolCacheMu.RLock()
			_, cached := c.poolCache[poolStr]
			c.poolCacheMu.RUnlock()
			if !cached {
				c.RegisterPool(pool, &PoolInfo{
					Address:   pool,
					DEX:       DEXTypeRaydium,
					TokenA:    reserves.TokenA,
					TokenB:    reserves.TokenB,
					Fee:       RaydiumFeeBps,
					DecimalsA: decimalsA,
					DecimalsB: decimalsB,
				})
			}

			// Calculate prices using actual decimals from account data
			price := CalculatePrice(reserves.ReserveA, reserves.ReserveB, decimalsA, decimalsB)
			priceReverse := CalculatePrice(reserves.ReserveB, reserves.ReserveA, decimalsB, decimalsA)

			poolUpdate := &PoolUpdate{
				Pool:         pool,
				DEX:          DEXTypeRaydium,
				TokenA:       reserves.TokenA,
				TokenB:       reserves.TokenB,
				ReserveA:     reserves.ReserveA,
				ReserveB:     reserves.ReserveB,
				Price:        price,
				PriceReverse: priceReverse,
				DecimalsA:    decimalsA,
				DecimalsB:    decimalsB,
				Slot:         update.Slot,
				Timestamp:    update.Timestamp,
			}

			select {
			case updates <- poolUpdate:
				metrics.Get().IncrementCounter("solana_raydium_updates", map[string]string{
					"pool": poolStr[:8],
				})
			default:
				// Channel full, log warning
				logger.Warn("Raydium updates channel full",
					logger.String("pool", poolStr),
				)
			}
		}
	}
}

// UnsubscribePool unsubscribes from a pool
func (c *RaydiumClient) UnsubscribePool(pool solana.PublicKey) {
	poolStr := pool.String()

	c.subsMu.Lock()
	if cancel, ok := c.subscriptions[poolStr]; ok {
		cancel()
		delete(c.subscriptions, poolStr)
	}
	c.subsMu.Unlock()
}

// Close closes the client
func (c *RaydiumClient) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}

	c.cancel()

	// Cancel all subscriptions
	c.subsMu.Lock()
	for _, cancel := range c.subscriptions {
		cancel()
	}
	c.subscriptions = make(map[string]context.CancelFunc)
	c.subsMu.Unlock()

	logger.Info("Raydium client closed")
	return nil
}
