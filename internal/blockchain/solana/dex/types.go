package dex

import (
	"context"
	"math/big"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/shopspring/decimal"
)

// DEXType identifies the DEX
type DEXType string

const (
	DEXTypeRaydium DEXType = "raydium"
	DEXTypeOrca    DEXType = "orca"
	DEXTypeJupiter DEXType = "jupiter"
)

// DEXClient interface for all Solana DEX clients
type DEXClient interface {
	// GetName returns the DEX name
	GetName() string

	// GetType returns the DEX type
	GetType() DEXType

	// GetPoolAddress returns pool address for a token pair
	GetPoolAddress(ctx context.Context, tokenA, tokenB solana.PublicKey) (solana.PublicKey, error)

	// GetReserves returns current pool reserves
	GetReserves(ctx context.Context, pool solana.PublicKey) (*Reserves, error)

	// GetPrice returns price of tokenIn in terms of tokenOut
	GetPrice(ctx context.Context, tokenIn, tokenOut solana.PublicKey, amountIn *big.Int) (*big.Int, error)

	// EstimateSwap estimates swap result
	EstimateSwap(ctx context.Context, params *SwapParams) (*SwapEstimate, error)

	// GetFee returns DEX fee in basis points
	GetFee() int

	// SubscribePoolUpdates subscribes to pool state changes via WebSocket
	SubscribePoolUpdates(ctx context.Context, pools []solana.PublicKey) (<-chan *PoolUpdate, error)

	// Close closes the client
	Close() error
}

// Reserves represents pool reserves
type Reserves struct {
	TokenA      solana.PublicKey `json:"token_a"`
	TokenB      solana.PublicKey `json:"token_b"`
	ReserveA    *big.Int         `json:"reserve_a"`
	ReserveB    *big.Int         `json:"reserve_b"`
	PoolAddress solana.PublicKey `json:"pool_address"`
	Fee         int              `json:"fee"` // basis points
	Timestamp   time.Time        `json:"timestamp"`
}

// PoolUpdate represents a pool state change
type PoolUpdate struct {
	Pool         solana.PublicKey `json:"pool"`
	DEX          DEXType          `json:"dex"`
	TokenA       solana.PublicKey `json:"token_a"`
	TokenB       solana.PublicKey `json:"token_b"`
	TokenASymbol string           `json:"token_a_symbol,omitempty"`
	TokenBSymbol string           `json:"token_b_symbol,omitempty"`
	ReserveA     *big.Int         `json:"reserve_a"`
	ReserveB     *big.Int         `json:"reserve_b"`
	Price        decimal.Decimal  `json:"price"`
	PriceReverse decimal.Decimal  `json:"price_reverse"`
	DecimalsA    uint8            `json:"decimals_a"`
	DecimalsB    uint8            `json:"decimals_b"`
	Slot         uint64           `json:"slot"`
	Timestamp    time.Time        `json:"timestamp"`
}

// SwapParams represents swap parameters
type SwapParams struct {
	Pool         solana.PublicKey `json:"pool"`
	TokenIn      solana.PublicKey `json:"token_in"`
	TokenOut     solana.PublicKey `json:"token_out"`
	AmountIn     *big.Int         `json:"amount_in"`
	MinAmountOut *big.Int         `json:"min_amount_out"`
	Slippage     decimal.Decimal  `json:"slippage"` // e.g., 0.01 = 1%
	User         solana.PublicKey `json:"user"`
}

// SwapEstimate represents estimated swap result
type SwapEstimate struct {
	AmountIn     *big.Int        `json:"amount_in"`
	AmountOut    *big.Int        `json:"amount_out"`
	MinAmountOut *big.Int        `json:"min_amount_out"`
	PriceImpact  decimal.Decimal `json:"price_impact"`
	Fee          *big.Int        `json:"fee"`
	Route        []SwapHop       `json:"route,omitempty"`
}

// SwapHop represents a single hop in a swap route
type SwapHop struct {
	Pool     solana.PublicKey `json:"pool"`
	DEX      DEXType          `json:"dex"`
	TokenIn  solana.PublicKey `json:"token_in"`
	TokenOut solana.PublicKey `json:"token_out"`
}

// PoolInfo represents static pool information
type PoolInfo struct {
	Address   solana.PublicKey `json:"address"`
	DEX       DEXType          `json:"dex"`
	TokenA    solana.PublicKey `json:"token_a"`
	TokenB    solana.PublicKey `json:"token_b"`
	VaultA    solana.PublicKey `json:"vault_a"`
	VaultB    solana.PublicKey `json:"vault_b"`
	Fee       int              `json:"fee"` // basis points
	DecimalsA uint8            `json:"decimals_a"`
	DecimalsB uint8            `json:"decimals_b"`
}

// Common token addresses on Solana mainnet
var (
	// Native SOL wrapped
	SOLMint = solana.MustPublicKeyFromBase58("So11111111111111111111111111111111111111112")

	// Stablecoins
	USDCMint = solana.MustPublicKeyFromBase58("EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v")
	USDTMint = solana.MustPublicKeyFromBase58("Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB")

	// Major tokens
	RAYMint  = solana.MustPublicKeyFromBase58("4k3Dyjzvzp8eMZWUXbBCjEvwSkkk59S5iCNLY3QrkX6R")
	ORCAMint = solana.MustPublicKeyFromBase58("orcaEKTdK7LKz57vaAYr9QeNsVEPfiu6QeMU1kektZE")
	JUPMint  = solana.MustPublicKeyFromBase58("JUPyiwrYJFskUPiHa7hkeR8VUtAeFoSYbKedZNsDvCN")
)

// Well-known pool addresses
var (
	// Raydium AMM V4 pools
	RaydiumSOLUSDC = solana.MustPublicKeyFromBase58("58oQChx4yWmvKdwLLZzBi4ChoCc2fqCUWBkwMihLYQo2")
	RaydiumSOLUSDT = solana.MustPublicKeyFromBase58("7XawhbbxtsRcQA8KTkHT9f9nc6d69UwqCDh6U5EEbEmX")
	RaydiumRAYUSDC = solana.MustPublicKeyFromBase58("6UmmUiYoBjSrhakAobJw8BvkmJtDVxaeBtbt7rxWo1mg")

	// Orca Whirlpool pools
	OrcaSOLUSDC = solana.MustPublicKeyFromBase58("HJPjoWUrhoZzkNfRpHuieeFk9WcZWjwy6PBjZ81ngndJ")
)

// ParsePublicKey parses a base58-encoded public key string
func ParsePublicKey(s string) (solana.PublicKey, error) {
	return solana.PublicKeyFromBase58(s)
}

// CalculateAmountOut calculates output using constant product formula
func CalculateAmountOut(amountIn, reserveIn, reserveOut *big.Int, feeBps int) *big.Int {
	if amountIn == nil || reserveIn == nil || reserveOut == nil {
		return big.NewInt(0)
	}
	if reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return big.NewInt(0)
	}

	// feeBps is in basis points (e.g., 25 = 0.25%)
	feeMultiplier := big.NewInt(int64(10000 - feeBps))
	feeDenominator := big.NewInt(10000)

	// amountInWithFee = amountIn * (10000 - feeBps)
	amountInWithFee := new(big.Int).Mul(amountIn, feeMultiplier)

	// numerator = amountInWithFee * reserveOut
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)

	// denominator = reserveIn * 10000 + amountInWithFee
	denominator := new(big.Int).Mul(reserveIn, feeDenominator)
	denominator = denominator.Add(denominator, amountInWithFee)

	// amountOut = numerator / denominator
	return new(big.Int).Div(numerator, denominator)
}

// CalculatePriceImpact calculates price impact percentage
func CalculatePriceImpact(amountIn, amountOut, reserveIn, reserveOut *big.Int) decimal.Decimal {
	if amountIn == nil || amountOut == nil || reserveIn == nil || reserveOut == nil {
		return decimal.Zero
	}
	if amountIn.Sign() <= 0 || reserveIn.Sign() <= 0 {
		return decimal.Zero
	}

	// Spot price = reserveOut / reserveIn
	spotPrice := decimal.NewFromBigInt(reserveOut, 0).Div(decimal.NewFromBigInt(reserveIn, 0))

	// Execution price = amountOut / amountIn
	execPrice := decimal.NewFromBigInt(amountOut, 0).Div(decimal.NewFromBigInt(amountIn, 0))

	// Price impact = (spotPrice - execPrice) / spotPrice * 100
	if spotPrice.IsZero() {
		return decimal.Zero
	}
	diff := spotPrice.Sub(execPrice)
	impact := diff.Div(spotPrice).Mul(decimal.NewFromInt(100))

	return impact.Abs()
}

// CalculatePrice calculates price from reserves
func CalculatePrice(reserveA, reserveB *big.Int, decimalsA, decimalsB uint8) decimal.Decimal {
	if reserveA == nil || reserveB == nil {
		return decimal.Zero
	}
	if reserveA.Sign() <= 0 || reserveB.Sign() <= 0 {
		return decimal.Zero
	}

	decA := decimal.NewFromBigInt(reserveA, -int32(decimalsA))
	decB := decimal.NewFromBigInt(reserveB, -int32(decimalsB))

	return decB.Div(decA)
}
