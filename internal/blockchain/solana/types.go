package solana

import (
	"math/big"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/shopspring/decimal"
)

// Constants
const (
	// Lamports per SOL
	LamportsPerSOL = 1_000_000_000

	// Default decimals for SPL tokens
	DefaultTokenDecimals = 9

	// Subscription buffer sizes
	AccountUpdateBufferSize = 10000
	PoolUpdateBufferSize    = 1000

	// Health check interval
	HealthCheckInterval = 15 * time.Second

	// Reconnection settings
	MaxReconnectAttempts  = 10
	InitialReconnectDelay = 100 * time.Millisecond
	MaxReconnectDelay     = 30 * time.Second

	// Timeouts
	DefaultRPCTimeout = 10 * time.Second
	WSPingInterval    = 30 * time.Second
	WSPongTimeout     = 10 * time.Second
)

// AccountUpdate represents an account state change from WebSocket subscription
type AccountUpdate struct {
	Pubkey    solana.PublicKey `json:"pubkey"`
	Data      []byte           `json:"data"`
	Owner     solana.PublicKey `json:"owner"`
	Lamports  uint64           `json:"lamports"`
	Slot      uint64           `json:"slot"`
	Timestamp time.Time        `json:"timestamp"`
}

// PoolUpdate represents a pool state update (unified format for all DEXes)
type PoolUpdate struct {
	Pool         solana.PublicKey `json:"pool"`
	DEX          string           `json:"dex"`
	TokenA       solana.PublicKey `json:"token_a"`
	TokenB       solana.PublicKey `json:"token_b"`
	ReserveA     *big.Int         `json:"reserve_a"`
	ReserveB     *big.Int         `json:"reserve_b"`
	Price        decimal.Decimal  `json:"price"`         // TokenA price in TokenB
	PriceReverse decimal.Decimal  `json:"price_reverse"` // TokenB price in TokenA
	Fee          int              `json:"fee"`           // Fee in basis points
	Slot         uint64           `json:"slot"`
	Timestamp    time.Time        `json:"timestamp"`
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

// TokenInfo represents SPL token information
type TokenInfo struct {
	Address  solana.PublicKey `json:"address"`
	Symbol   string           `json:"symbol"`
	Name     string           `json:"name"`
	Decimals uint8            `json:"decimals"`
	Supply   *big.Int         `json:"supply,omitempty"`
}

// SwapParams represents parameters for a swap operation
type SwapParams struct {
	TokenIn      solana.PublicKey `json:"token_in"`
	TokenOut     solana.PublicKey `json:"token_out"`
	AmountIn     *big.Int         `json:"amount_in"`
	MinAmountOut *big.Int         `json:"min_amount_out"`
	Slippage     decimal.Decimal  `json:"slippage"` // e.g., 0.01 = 1%
	Recipient    solana.PublicKey `json:"recipient"`
	Deadline     time.Time        `json:"deadline"`
}

// SwapEstimate represents estimated swap result
type SwapEstimate struct {
	AmountIn    *big.Int        `json:"amount_in"`
	AmountOut   *big.Int        `json:"amount_out"`
	PriceImpact decimal.Decimal `json:"price_impact"`
	Fee         *big.Int        `json:"fee"`
	Route       []SwapHop       `json:"route"`
}

// SwapHop represents a single hop in a multi-hop swap
type SwapHop struct {
	Pool     solana.PublicKey `json:"pool"`
	DEX      string           `json:"dex"`
	TokenIn  solana.PublicKey `json:"token_in"`
	TokenOut solana.PublicKey `json:"token_out"`
}

// SwapResult represents the result of an executed swap
type SwapResult struct {
	Signature solana.Signature `json:"signature"`
	AmountIn  *big.Int         `json:"amount_in"`
	AmountOut *big.Int         `json:"amount_out"`
	Fee       *big.Int         `json:"fee"`
	Slot      uint64           `json:"slot"`
	BlockTime time.Time        `json:"block_time"`
	Success   bool             `json:"success"`
	Error     string           `json:"error,omitempty"`
}

// ConnectionState represents WebSocket connection state
type ConnectionState int

const (
	StateDisconnected ConnectionState = iota
	StateConnecting
	StateConnected
	StateReconnecting
)

func (s ConnectionState) String() string {
	switch s {
	case StateDisconnected:
		return "disconnected"
	case StateConnecting:
		return "connecting"
	case StateConnected:
		return "connected"
	case StateReconnecting:
		return "reconnecting"
	default:
		return "unknown"
	}
}

// CalculateAmountOut calculates output amount using constant product formula
// amountOut = (amountIn * reserveOut * (10000 - feeBps)) / (reserveIn * 10000 + amountIn * (10000 - feeBps))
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

// CalculateAmountIn calculates input amount needed for desired output
func CalculateAmountIn(amountOut, reserveIn, reserveOut *big.Int, feeBps int) *big.Int {
	if amountOut == nil || reserveIn == nil || reserveOut == nil {
		return big.NewInt(0)
	}
	if reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return big.NewInt(0)
	}
	if amountOut.Cmp(reserveOut) >= 0 {
		return big.NewInt(0) // Cannot withdraw more than reserve
	}

	feeMultiplier := big.NewInt(int64(10000 - feeBps))
	feeDenominator := big.NewInt(10000)

	// numerator = reserveIn * amountOut * 10000
	numerator := new(big.Int).Mul(reserveIn, amountOut)
	numerator = numerator.Mul(numerator, feeDenominator)

	// denominator = (reserveOut - amountOut) * (10000 - feeBps)
	reserveOutMinusAmount := new(big.Int).Sub(reserveOut, amountOut)
	denominator := new(big.Int).Mul(reserveOutMinusAmount, feeMultiplier)

	// amountIn = numerator / denominator + 1 (round up)
	result := new(big.Int).Div(numerator, denominator)
	return result.Add(result, big.NewInt(1))
}

// CalculatePriceImpact calculates price impact as a percentage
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

// CalculatePrice calculates price from reserves with decimal adjustment
func CalculatePrice(reserveA, reserveB *big.Int, decimalsA, decimalsB uint8) decimal.Decimal {
	if reserveA == nil || reserveB == nil {
		return decimal.Zero
	}
	if reserveA.Sign() <= 0 || reserveB.Sign() <= 0 {
		return decimal.Zero
	}

	// Adjust for decimals: price = (reserveB / 10^decimalsB) / (reserveA / 10^decimalsA)
	decA := decimal.NewFromBigInt(reserveA, -int32(decimalsA))
	decB := decimal.NewFromBigInt(reserveB, -int32(decimalsB))

	return decB.Div(decA)
}
