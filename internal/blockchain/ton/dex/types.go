package dex

import (
	"context"
	"math/big"
	"time"

	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

// DEXType represents the type of DEX
type DEXType string

const (
	DEXTypeSTONfi DEXType = "stonfi"
	DEXTypeDedust DEXType = "dedust"
)

// DEXClient defines the interface for TON DEX clients
type DEXClient interface {
	// GetName returns the DEX name
	GetName() string

	// GetType returns the DEX type
	GetType() DEXType

	// GetPoolAddress returns the pool address for a token pair
	GetPoolAddress(ctx context.Context, token0, token1 *address.Address) (*address.Address, error)

	// GetReserves returns the reserves for a pool
	GetReserves(ctx context.Context, poolAddress *address.Address) (*Reserves, error)

	// GetPrice calculates the output amount for a given input
	GetPrice(ctx context.Context, tokenIn, tokenOut *address.Address, amountIn *big.Int) (*big.Int, error)

	// EstimateSwap estimates the result of a swap
	EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error)

	// BuildSwapMessage builds a swap message
	BuildSwapMessage(params *SwapParams) (*cell.Cell, error)

	// GetFee returns the DEX fee in basis points
	GetFee() int
}

// Reserves represents pool reserves
type Reserves struct {
	Token0      *address.Address `json:"token0"`
	Token1      *address.Address `json:"token1"`
	Reserve0    *big.Int         `json:"reserve0"`
	Reserve1    *big.Int         `json:"reserve1"`
	TotalSupply *big.Int         `json:"total_supply,omitempty"`
	PoolAddress *address.Address `json:"pool_address"`
	Fee         int              `json:"fee"` // basis points
	Timestamp   time.Time        `json:"timestamp"`
}

// SwapParams represents parameters for a swap
type SwapParams struct {
	TokenIn      *address.Address `json:"token_in"`
	TokenOut     *address.Address `json:"token_out"`
	AmountIn     *big.Int         `json:"amount_in"`
	MinAmountOut *big.Int         `json:"min_amount_out"`
	Recipient    *address.Address `json:"recipient"`
	ReferralAddr *address.Address `json:"referral_addr,omitempty"`
	QueryID      uint64           `json:"query_id"`
	Deadline     time.Time        `json:"deadline"`
}

// SwapEstimate represents an estimated swap result
type SwapEstimate struct {
	AmountOut    *big.Int        `json:"amount_out"`
	PriceImpact  decimal.Decimal `json:"price_impact_percent"`
	Fee          *big.Int        `json:"fee"`
	Route        []string        `json:"route"`
	MinAmountOut *big.Int        `json:"min_amount_out"` // with slippage
}

// PoolInfo represents pool information
type PoolInfo struct {
	Address     *address.Address `json:"address"`
	DEX         DEXType          `json:"dex"`
	Token0      *TokenInfo       `json:"token0"`
	Token1      *TokenInfo       `json:"token1"`
	Reserve0    *big.Int         `json:"reserve0"`
	Reserve1    *big.Int         `json:"reserve1"`
	TotalSupply *big.Int         `json:"total_supply"`
	Fee         int              `json:"fee"`
	TVL         decimal.Decimal  `json:"tvl_usd"`
}

// TokenInfo represents token information
type TokenInfo struct {
	Address  *address.Address `json:"address"`
	Symbol   string           `json:"symbol"`
	Name     string           `json:"name"`
	Decimals int              `json:"decimals"`
}

// SwapRoute represents a swap route
type SwapRoute struct {
	Pools       []*PoolInfo     `json:"pools"`
	TokenPath   []string        `json:"token_path"`
	AmountsOut  []*big.Int      `json:"amounts_out"`
	TotalFee    int             `json:"total_fee"`
	PriceImpact decimal.Decimal `json:"price_impact"`
}

// LiquidityParams represents parameters for adding liquidity
type LiquidityParams struct {
	Token0      *address.Address `json:"token0"`
	Token1      *address.Address `json:"token1"`
	Amount0     *big.Int         `json:"amount0"`
	Amount1     *big.Int         `json:"amount1"`
	MinLPAmount *big.Int         `json:"min_lp_amount"`
	Recipient   *address.Address `json:"recipient"`
	QueryID     uint64           `json:"query_id"`
}

// RemoveLiquidityParams represents parameters for removing liquidity
type RemoveLiquidityParams struct {
	PoolAddress *address.Address `json:"pool_address"`
	LPAmount    *big.Int         `json:"lp_amount"`
	MinAmount0  *big.Int         `json:"min_amount0"`
	MinAmount1  *big.Int         `json:"min_amount1"`
	Recipient   *address.Address `json:"recipient"`
	QueryID     uint64           `json:"query_id"`
}

// CalculateAmountOut calculates output amount using constant product formula
// amountOut = (amountIn * reserveOut * (10000 - fee)) / (reserveIn * 10000 + amountIn * (10000 - fee))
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

	// Spot price = reserveOut / reserveIn
	spotPrice := decimal.NewFromBigInt(reserveOut, 0).Div(decimal.NewFromBigInt(reserveIn, 0))

	// Execution price = amountOut / amountIn
	execPrice := decimal.NewFromBigInt(amountOut, 0).Div(decimal.NewFromBigInt(amountIn, 0))

	// Price impact = (spotPrice - execPrice) / spotPrice * 100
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

// IsTONAddress checks if an address is the TON native token (pseudo-address)
func IsTONAddress(addr *address.Address) bool {
	if addr == nil {
		return false
	}
	// TON is often represented as a zero address or special marker
	return addr.IsAddrNone() || addr.String() == "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"
}

// TON pseudo-addresses used by different DEXes
var (
	// TON address for STON.fi
	TONAddressSTONfi = address.MustParseAddr("EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c")

	// TON address for DeDust (uses native)
	TONAddressDedust *address.Address = nil // DeDust uses native TON differently
)

// PoolUpdate represents a pool state update from transaction monitoring
type PoolUpdate struct {
	Pool         *address.Address `json:"pool"`
	DEX          DEXType          `json:"dex"`
	Token0       *address.Address `json:"token0"`
	Token1       *address.Address `json:"token1"`
	Reserve0     *big.Int         `json:"reserve0"`
	Reserve1     *big.Int         `json:"reserve1"`
	Price        decimal.Decimal  `json:"price"`
	PriceReverse decimal.Decimal  `json:"price_reverse"`
	TxLT         uint64           `json:"tx_lt"`
	Timestamp    time.Time        `json:"timestamp"`
}

// Common swap opcodes
const (
	OpSwap        uint32 = 0x25938561 // Common swap opcode
	OpProvideLiq  uint32 = 0xfcf9e58f // Provide liquidity
	OpWithdrawLiq uint32 = 0x3eb11c38 // Withdraw liquidity
	OpDirectSwap  uint32 = 0xf93bb43f // Direct swap
)
