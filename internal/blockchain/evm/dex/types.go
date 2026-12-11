package dex

import (
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
)

// DEXType represents the type of DEX
type DEXType string

const (
	DEXTypeUniswapV2 DEXType = "uniswap_v2"
	DEXTypeUniswapV3 DEXType = "uniswap_v3"
)

// DEXClient defines the interface for DEX clients
type DEXClient interface {
	// GetName returns the DEX name
	GetName() string

	// GetType returns the DEX type
	GetType() DEXType

	// GetPairAddress returns the pair/pool address for a token pair
	GetPairAddress(ctx context.Context, token0, token1 common.Address) (common.Address, error)

	// GetReserves returns the reserves for a pair
	GetReserves(ctx context.Context, pairAddress common.Address) (*Reserves, error)

	// GetPrice calculates the output amount for a given input
	GetPrice(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (*big.Int, error)

	// EstimateSwap estimates the result of a swap
	EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error)

	// BuildSwapTx builds a swap transaction
	BuildSwapTx(ctx context.Context, params *SwapParams) (*types.Transaction, error)

	// GetFee returns the DEX fee in basis points
	GetFee() int

	// GetRouterAddress returns the router address
	GetRouterAddress() common.Address

	// GetFactoryAddress returns the factory address
	GetFactoryAddress() common.Address
}

// Reserves represents pool reserves
type Reserves struct {
	Token0         common.Address `json:"token0"`
	Token1         common.Address `json:"token1"`
	Reserve0       *big.Int       `json:"reserve0"`
	Reserve1       *big.Int       `json:"reserve1"`
	BlockTimestamp uint32         `json:"block_timestamp_last"`
	PairAddress    common.Address `json:"pair_address"`
	Fee            int            `json:"fee"` // basis points
	Timestamp      time.Time      `json:"timestamp"`
	// LB-specific: populated by batchGetReservesLB for correct price calculation
	ActiveId *big.Int `json:"active_id,omitempty"` // LB active bin ID
	BinStep  uint16   `json:"bin_step,omitempty"`  // LB bin step (fee)
	IsLB     bool     `json:"is_lb,omitempty"`     // true for LB pools
	// Sum of reserves in bins around activeId (±LBBinsRange bins).
	// Represents TRADEABLE liquidity near the current price.
	// Total getReserves() includes all bins (most empty/distant), so it overstates liquidity.
	ActiveBinReserve0 *big.Int `json:"active_bin_reserve0,omitempty"` // sum of nearby bins' reserveX
	ActiveBinReserve1 *big.Int `json:"active_bin_reserve1,omitempty"` // sum of nearby bins' reserveY
	// V3/Algebra-specific: raw concentrated liquidity parameters (for detector V3 math).
	SqrtPriceX96  *big.Int `json:"sqrt_price_x96,omitempty"`
	TickLiquidity *big.Int `json:"tick_liquidity,omitempty"`
	// True when BatchTarget Token0 > Token1 (reversed vs on-chain canonical order).
	TokensReversed bool `json:"tokens_reversed,omitempty"`
}

// SwapParams represents parameters for a swap
type SwapParams struct {
	TokenIn      common.Address   `json:"token_in"`
	TokenOut     common.Address   `json:"token_out"`
	AmountIn     *big.Int         `json:"amount_in"`
	MinAmountOut *big.Int         `json:"min_amount_out"`
	Recipient    common.Address   `json:"recipient"`
	Deadline     *big.Int         `json:"deadline"`
	Path         []common.Address `json:"path,omitempty"`
	Fee          uint32           `json:"fee,omitempty"` // for V3
}

// SwapEstimate represents an estimated swap result
type SwapEstimate struct {
	AmountOut   *big.Int         `json:"amount_out"`
	PriceImpact decimal.Decimal  `json:"price_impact_percent"`
	GasEstimate uint64           `json:"gas_estimate"`
	Route       []common.Address `json:"route"`
	Fee         *big.Int         `json:"fee"`
}

// PoolInfo represents pool information
type PoolInfo struct {
	Address  common.Address  `json:"address"`
	Token0   common.Address  `json:"token0"`
	Token1   common.Address  `json:"token1"`
	Reserve0 *big.Int        `json:"reserve0"`
	Reserve1 *big.Int        `json:"reserve1"`
	Fee      int             `json:"fee"`
	DEX      string          `json:"dex"`
	TVL      decimal.Decimal `json:"tvl_usd,omitempty"`
}

// SwapEvent represents a decoded swap event
type SwapEvent struct {
	TxHash     common.Hash    `json:"tx_hash"`
	LogIndex   uint           `json:"log_index"`
	Pair       common.Address `json:"pair"`
	Sender     common.Address `json:"sender"`
	Recipient  common.Address `json:"recipient"`
	Amount0In  *big.Int       `json:"amount0_in"`
	Amount1In  *big.Int       `json:"amount1_in"`
	Amount0Out *big.Int       `json:"amount0_out"`
	Amount1Out *big.Int       `json:"amount1_out"`
	Timestamp  time.Time      `json:"timestamp"`
}

// SyncEvent represents a decoded Sync event
type SyncEvent struct {
	TxHash    common.Hash    `json:"tx_hash"`
	LogIndex  uint           `json:"log_index"`
	Pair      common.Address `json:"pair"`
	Reserve0  *big.Int       `json:"reserve0"`
	Reserve1  *big.Int       `json:"reserve1"`
	Timestamp time.Time      `json:"timestamp"`
}

// Event topic signatures
var (
	SwapEventSignatureV2 = common.HexToHash("0xd78ad95fa46c994b6551d0da85fc275fe613ce37657fb8d5e3d130840159d822")
	SyncEventSignature   = common.HexToHash("0x1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1")
	SwapEventSignatureV3 = common.HexToHash("0xc42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67")
)

// CalculateAmountOut calculates output amount using constant product formula
func CalculateAmountOut(amountIn, reserveIn, reserveOut *big.Int, feeBps int) *big.Int {
	if amountIn == nil || reserveIn == nil || reserveOut == nil {
		return nil
	}
	if amountIn.Sign() <= 0 || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	feeMultiplier := big.NewInt(int64(10000 - feeBps))
	feeDenominator := big.NewInt(10000)

	amountInWithFee := new(big.Int).Mul(amountIn, feeMultiplier)
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
	denominator := new(big.Int).Add(
		new(big.Int).Mul(reserveIn, feeDenominator),
		amountInWithFee,
	)

	return new(big.Int).Div(numerator, denominator)
}

// CalculateAmountIn calculates required input amount for desired output
func CalculateAmountIn(amountOut, reserveIn, reserveOut *big.Int, feeBps int) *big.Int {
	if amountOut == nil || reserveIn == nil || reserveOut == nil {
		return nil
	}
	if amountOut.Sign() <= 0 || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}
	if amountOut.Cmp(reserveOut) >= 0 {
		return nil
	}

	feeMultiplier := big.NewInt(int64(10000 - feeBps))
	feeDenominator := big.NewInt(10000)

	numerator := new(big.Int).Mul(
		new(big.Int).Mul(reserveIn, amountOut),
		feeDenominator,
	)
	denominator := new(big.Int).Mul(
		new(big.Int).Sub(reserveOut, amountOut),
		feeMultiplier,
	)

	return new(big.Int).Add(
		new(big.Int).Div(numerator, denominator),
		big.NewInt(1),
	)
}

// CalculatePriceImpact calculates the price impact of a swap
func CalculatePriceImpact(amountIn, amountOut, reserveIn, reserveOut *big.Int) decimal.Decimal {
	if amountIn == nil || amountOut == nil || reserveIn == nil || reserveOut == nil {
		return decimal.Zero
	}
	if reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return decimal.Zero
	}

	spotPrice := decimal.NewFromBigInt(reserveOut, 0).Div(decimal.NewFromBigInt(reserveIn, 0))
	execPrice := decimal.NewFromBigInt(amountOut, 0).Div(decimal.NewFromBigInt(amountIn, 0))

	diff := spotPrice.Sub(execPrice)
	impact := diff.Div(spotPrice).Mul(decimal.NewFromInt(100))

	return impact
}

// CalculateMinAmountOut calculates minimum amount out with slippage
func CalculateMinAmountOut(amountOut *big.Int, slippageBps int) *big.Int {
	if amountOut == nil {
		return nil
	}

	multiplier := big.NewInt(int64(10000 - slippageBps))
	denominator := big.NewInt(10000)

	return new(big.Int).Div(
		new(big.Int).Mul(amountOut, multiplier),
		denominator,
	)
}

// SortTokens sorts two token addresses (smaller address first)
func SortTokens(tokenA, tokenB common.Address) (common.Address, common.Address) {
	if tokenA.Hex() < tokenB.Hex() {
		return tokenA, tokenB
	}
	return tokenB, tokenA
}

// MaxUint256 is the maximum value for uint256
var MaxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// DefaultSwapDeadlineTimeout is the default deadline for swap transactions.
// 3 minutes provides enough time for tx inclusion while limiting MEV exposure.
const DefaultSwapDeadlineTimeout = 3 * time.Minute

// DefaultSwapDeadline returns a deadline 3 minutes from now
func DefaultSwapDeadline() *big.Int {
	return big.NewInt(time.Now().Add(DefaultSwapDeadlineTimeout).Unix())
}
