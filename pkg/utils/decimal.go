package utils

import (
	"math/big"

	"github.com/shopspring/decimal"
)

const (
	// Standard ERC20 decimals
	Decimals18 = 18
	Decimals6  = 6
	Decimals8  = 8
)

// BigIntToDecimal converts big.Int to decimal.Decimal with given decimals
func BigIntToDecimal(value *big.Int, decimals int) decimal.Decimal {
	if value == nil {
		return decimal.Zero
	}

	divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	wholePart := new(big.Int).Div(value, divisor)
	remainder := new(big.Int).Mod(value, divisor)

	wholeDecimal := decimal.NewFromBigInt(wholePart, 0)
	remainderDecimal := decimal.NewFromBigInt(remainder, int32(-decimals))

	return wholeDecimal.Add(remainderDecimal)
}

// DecimalToBigInt converts decimal.Decimal to big.Int with given decimals
func DecimalToBigInt(value decimal.Decimal, decimals int) *big.Int {
	multiplier := decimal.NewFromInt(10).Pow(decimal.NewFromInt(int64(decimals)))
	result := value.Mul(multiplier)
	return result.BigInt()
}

// BigIntToFloat64 converts big.Int to float64 with given decimals
func BigIntToFloat64(value *big.Int, decimals int) float64 {
	d := BigIntToDecimal(value, decimals)
	f, _ := d.Float64()
	return f
}

// BigIntToFloat is an alias for BigIntToFloat64 for convenience
func BigIntToFloat(value *big.Int, decimals uint8) float64 {
	return BigIntToFloat64(value, int(decimals))
}

// Float64ToBigInt converts float64 to big.Int with given decimals
func Float64ToBigInt(value float64, decimals int) *big.Int {
	d := decimal.NewFromFloat(value)
	return DecimalToBigInt(d, decimals)
}

// FormatAmount formats a big.Int amount with decimals to string
func FormatAmount(amount *big.Int, decimals int, precision int32) string {
	d := BigIntToDecimal(amount, decimals)
	return d.Round(precision).String()
}

// ParseAmount parses a string amount to big.Int with decimals
func ParseAmount(amount string, decimals int) (*big.Int, error) {
	d, err := decimal.NewFromString(amount)
	if err != nil {
		return nil, err
	}
	return DecimalToBigInt(d, decimals), nil
}

// CalculateSlippage calculates slippage between expected and actual amounts
func CalculateSlippage(expected, actual *big.Int) float64 {
	if expected == nil || actual == nil || expected.Sign() == 0 {
		return 0
	}

	expectedDec := decimal.NewFromBigInt(expected, 0)
	actualDec := decimal.NewFromBigInt(actual, 0)

	diff := expectedDec.Sub(actualDec)
	slippage := diff.Div(expectedDec).Mul(decimal.NewFromInt(100))

	result, _ := slippage.Float64()
	return result
}

// CalculateSpread calculates spread between two prices
func CalculateSpread(price1, price2 decimal.Decimal) decimal.Decimal {
	if price1.IsZero() || price2.IsZero() {
		return decimal.Zero
	}

	var high, low decimal.Decimal
	if price1.GreaterThan(price2) {
		high = price1
		low = price2
	} else {
		high = price2
		low = price1
	}

	diff := high.Sub(low)
	return diff.Div(low).Mul(decimal.NewFromInt(100))
}

// CalculateAmountOut calculates amount out for a swap using constant product formula
// amountOut = (amountIn * reserveOut * 997) / (reserveIn * 1000 + amountIn * 997)
func CalculateAmountOut(amountIn, reserveIn, reserveOut *big.Int, fee int) *big.Int {
	if amountIn == nil || reserveIn == nil || reserveOut == nil {
		return nil
	}
	if amountIn.Sign() <= 0 || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}

	// Fee calculation (e.g., 997 for 0.3% fee)
	feeMultiplier := big.NewInt(int64(1000 - fee))
	feeDenominator := big.NewInt(1000)

	amountInWithFee := new(big.Int).Mul(amountIn, feeMultiplier)
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
	denominator := new(big.Int).Add(
		new(big.Int).Mul(reserveIn, feeDenominator),
		amountInWithFee,
	)

	return new(big.Int).Div(numerator, denominator)
}

// CalculateAmountIn calculates amount in required for a desired amount out
// amountIn = (reserveIn * amountOut * 1000) / ((reserveOut - amountOut) * 997) + 1
func CalculateAmountIn(amountOut, reserveIn, reserveOut *big.Int, fee int) *big.Int {
	if amountOut == nil || reserveIn == nil || reserveOut == nil {
		return nil
	}
	if amountOut.Sign() <= 0 || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return nil
	}
	if amountOut.Cmp(reserveOut) >= 0 {
		return nil // Cannot withdraw more than reserve
	}

	feeMultiplier := big.NewInt(int64(1000 - fee))
	feeDenominator := big.NewInt(1000)

	numerator := new(big.Int).Mul(
		new(big.Int).Mul(reserveIn, amountOut),
		feeDenominator,
	)
	denominator := new(big.Int).Mul(
		new(big.Int).Sub(reserveOut, amountOut),
		feeMultiplier,
	)

	// Add 1 to round up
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
	executionPrice := decimal.NewFromBigInt(amountOut, 0).Div(decimal.NewFromBigInt(amountIn, 0))

	// Price impact = (spotPrice - executionPrice) / spotPrice * 100
	impact := spotPrice.Sub(executionPrice).Div(spotPrice).Mul(decimal.NewFromInt(100))

	return impact
}

// OptimalAmountIn calculates the optimal amount in for arbitrage
func OptimalAmountIn(reserveA0, reserveA1, reserveB0, reserveB1 *big.Int) *big.Int {
	// This implements the optimal trade size calculation for a simple two-pool arbitrage
	// Formula derived from maximizing profit function

	a0 := decimal.NewFromBigInt(reserveA0, 0)
	a1 := decimal.NewFromBigInt(reserveA1, 0)
	b0 := decimal.NewFromBigInt(reserveB0, 0)
	b1 := decimal.NewFromBigInt(reserveB1, 0)

	// Check if arbitrage is profitable
	// Price at A: a1/a0, Price at B: b1/b0
	// Arbitrage exists if a1/a0 != b1/b0

	priceA := a1.Div(a0)
	priceB := b1.Div(b0)

	if priceA.Equal(priceB) {
		return big.NewInt(0)
	}

	// Optimal amount calculation (simplified)
	// This is a simplified version; real implementation would need to account for fees

	product := a0.Mul(b1).Mul(decimal.NewFromFloat(0.997))
	sqrtProduct, _ := product.Float64()
	sqrtVal := decimal.NewFromFloat(sqrtProduct).Pow(decimal.NewFromFloat(0.5))

	numerator := sqrtVal.Sub(a0.Mul(decimal.NewFromFloat(0.997)))
	denominator := decimal.NewFromFloat(0.997)

	optimalAmount := numerator.Div(denominator)

	if optimalAmount.LessThan(decimal.Zero) {
		return big.NewInt(0)
	}

	return optimalAmount.BigInt()
}

// MinBigInt returns the minimum of two big.Int values
func MinBigInt(a, b *big.Int) *big.Int {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if a.Cmp(b) < 0 {
		return new(big.Int).Set(a)
	}
	return new(big.Int).Set(b)
}

// MaxBigInt returns the maximum of two big.Int values
func MaxBigInt(a, b *big.Int) *big.Int {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if a.Cmp(b) > 0 {
		return new(big.Int).Set(a)
	}
	return new(big.Int).Set(b)
}

// PercentOf calculates percent of a big.Int value
func PercentOf(value *big.Int, percent float64) *big.Int {
	if value == nil {
		return nil
	}

	d := decimal.NewFromBigInt(value, 0)
	result := d.Mul(decimal.NewFromFloat(percent / 100))

	return result.BigInt()
}

// AddPercent adds a percentage to a big.Int value
func AddPercent(value *big.Int, percent float64) *big.Int {
	if value == nil {
		return nil
	}

	addition := PercentOf(value, percent)
	return new(big.Int).Add(value, addition)
}

// SubPercent subtracts a percentage from a big.Int value
func SubPercent(value *big.Int, percent float64) *big.Int {
	if value == nil {
		return nil
	}

	subtraction := PercentOf(value, percent)
	return new(big.Int).Sub(value, subtraction)
}
