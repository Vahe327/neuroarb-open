package utils

import (
	"math/big"
	"testing"

	"github.com/shopspring/decimal"
)

func TestBigIntToDecimal(t *testing.T) {
	tests := []struct {
		name     string
		value    *big.Int
		decimals int
		expected string
	}{
		{
			name:     "nil value",
			value:    nil,
			decimals: 18,
			expected: "0",
		},
		{
			name:     "zero",
			value:    big.NewInt(0),
			decimals: 18,
			expected: "0",
		},
		{
			name:     "1 USDC (6 decimals)",
			value:    big.NewInt(1_000_000),
			decimals: 6,
			expected: "1",
		},
		{
			name:     "1.5 USDC",
			value:    big.NewInt(1_500_000),
			decimals: 6,
			expected: "1.5",
		},
		{
			name:     "1 ETH (18 decimals)",
			value:    new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil),
			decimals: 18,
			expected: "1",
		},
		{
			name:     "0.001 ETH",
			value:    new(big.Int).Exp(big.NewInt(10), big.NewInt(15), nil),
			decimals: 18,
			expected: "0.001",
		},
		{
			name:     "1 WBTC (8 decimals)",
			value:    big.NewInt(100_000_000),
			decimals: 8,
			expected: "1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := BigIntToDecimal(tt.value, tt.decimals)
			if result.String() != tt.expected {
				t.Errorf("BigIntToDecimal(%v, %d) = %s, want %s",
					tt.value, tt.decimals, result.String(), tt.expected)
			}
		})
	}
}

func TestDecimalToBigInt(t *testing.T) {
	tests := []struct {
		name     string
		value    decimal.Decimal
		decimals int
		expected *big.Int
	}{
		{
			name:     "1 USDC",
			value:    decimal.NewFromInt(1),
			decimals: 6,
			expected: big.NewInt(1_000_000),
		},
		{
			name:     "1.5 USDC",
			value:    decimal.RequireFromString("1.5"),
			decimals: 6,
			expected: big.NewInt(1_500_000),
		},
		{
			name:     "zero",
			value:    decimal.Zero,
			decimals: 18,
			expected: big.NewInt(0),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := DecimalToBigInt(tt.value, tt.decimals)
			if result.Cmp(tt.expected) != 0 {
				t.Errorf("DecimalToBigInt(%s, %d) = %s, want %s",
					tt.value, tt.decimals, result, tt.expected)
			}
		})
	}
}

func TestBigIntToDecimalRoundTrip(t *testing.T) {
	// Verify BigInt -> Decimal -> BigInt preserves value
	original := big.NewInt(123_456_789)
	decimals := 6
	d := BigIntToDecimal(original, decimals)
	result := DecimalToBigInt(d, decimals)
	if result.Cmp(original) != 0 {
		t.Errorf("Round trip failed: %s -> %s -> %s", original, d, result)
	}
}

func TestCalculateSlippage(t *testing.T) {
	tests := []struct {
		name     string
		expected *big.Int
		actual   *big.Int
		want     float64
	}{
		{
			name:     "no slippage",
			expected: big.NewInt(1000),
			actual:   big.NewInt(1000),
			want:     0,
		},
		{
			name:     "1% slippage",
			expected: big.NewInt(1000),
			actual:   big.NewInt(990),
			want:     1.0,
		},
		{
			name:     "nil expected",
			expected: nil,
			actual:   big.NewInt(1000),
			want:     0,
		},
		{
			name:     "nil actual",
			expected: big.NewInt(1000),
			actual:   nil,
			want:     0,
		},
		{
			name:     "zero expected",
			expected: big.NewInt(0),
			actual:   big.NewInt(1000),
			want:     0,
		},
		{
			name:     "negative slippage (got more than expected)",
			expected: big.NewInt(1000),
			actual:   big.NewInt(1010),
			want:     -1.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CalculateSlippage(tt.expected, tt.actual)
			if result != tt.want {
				t.Errorf("CalculateSlippage() = %f, want %f", result, tt.want)
			}
		})
	}
}

func TestCalculateSpread(t *testing.T) {
	tests := []struct {
		name   string
		price1 decimal.Decimal
		price2 decimal.Decimal
		want   string
	}{
		{
			name:   "zero price1",
			price1: decimal.Zero,
			price2: decimal.NewFromInt(100),
			want:   "0",
		},
		{
			name:   "zero price2",
			price1: decimal.NewFromInt(100),
			price2: decimal.Zero,
			want:   "0",
		},
		{
			name:   "equal prices",
			price1: decimal.NewFromInt(100),
			price2: decimal.NewFromInt(100),
			want:   "0",
		},
		{
			name:   "10% spread price1 > price2",
			price1: decimal.NewFromInt(110),
			price2: decimal.NewFromInt(100),
			want:   "10",
		},
		{
			name:   "10% spread price2 > price1",
			price1: decimal.NewFromInt(100),
			price2: decimal.NewFromInt(110),
			want:   "10",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CalculateSpread(tt.price1, tt.price2)
			if result.String() != tt.want {
				t.Errorf("CalculateSpread(%s, %s) = %s, want %s",
					tt.price1, tt.price2, result, tt.want)
			}
		})
	}
}

func TestCalculateAmountOut(t *testing.T) {
	tests := []struct {
		name       string
		amountIn   *big.Int
		reserveIn  *big.Int
		reserveOut *big.Int
		fee        int
		wantNil    bool
	}{
		{
			name:       "nil amountIn",
			amountIn:   nil,
			reserveIn:  big.NewInt(1000),
			reserveOut: big.NewInt(1000),
			fee:        3,
			wantNil:    true,
		},
		{
			name:       "zero amountIn",
			amountIn:   big.NewInt(0),
			reserveIn:  big.NewInt(1000),
			reserveOut: big.NewInt(1000),
			fee:        3,
			wantNil:    true,
		},
		{
			name:       "zero reserveIn",
			amountIn:   big.NewInt(100),
			reserveIn:  big.NewInt(0),
			reserveOut: big.NewInt(1000),
			fee:        3,
			wantNil:    true,
		},
		{
			name:       "valid swap with 0.3% fee",
			amountIn:   big.NewInt(1000),
			reserveIn:  big.NewInt(10000),
			reserveOut: big.NewInt(10000),
			fee:        3,
			wantNil:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CalculateAmountOut(tt.amountIn, tt.reserveIn, tt.reserveOut, tt.fee)
			if tt.wantNil && result != nil {
				t.Errorf("expected nil, got %s", result)
			}
			if !tt.wantNil && result == nil {
				t.Error("expected non-nil result")
			}
		})
	}

	// Verify constant product formula correctness
	t.Run("constant product formula", func(t *testing.T) {
		amountIn := big.NewInt(1000)
		reserveIn := big.NewInt(100_000)
		reserveOut := big.NewInt(100_000)
		fee := 3 // 0.3%

		result := CalculateAmountOut(amountIn, reserveIn, reserveOut, fee)
		// amountOut = (1000 * 100000 * 997) / (100000 * 1000 + 1000 * 997)
		// = 99700000000 / (100000000 + 997000) = 99700000000 / 100997000 = 987
		expected := big.NewInt(987)
		if result.Cmp(expected) != 0 {
			t.Errorf("amountOut = %s, want %s", result, expected)
		}
	})
}

func TestCalculateAmountIn(t *testing.T) {
	t.Run("nil inputs", func(t *testing.T) {
		if CalculateAmountIn(nil, big.NewInt(1000), big.NewInt(1000), 3) != nil {
			t.Error("expected nil for nil amountOut")
		}
	})

	t.Run("amountOut >= reserveOut", func(t *testing.T) {
		result := CalculateAmountIn(big.NewInt(1000), big.NewInt(1000), big.NewInt(1000), 3)
		if result != nil {
			t.Error("expected nil when amountOut >= reserveOut")
		}
	})

	t.Run("valid calculation", func(t *testing.T) {
		result := CalculateAmountIn(big.NewInt(100), big.NewInt(10000), big.NewInt(10000), 3)
		if result == nil {
			t.Fatal("expected non-nil")
		}
		if result.Sign() <= 0 {
			t.Error("expected positive amount")
		}
	})
}

func TestCalculatePriceImpact(t *testing.T) {
	t.Run("nil inputs", func(t *testing.T) {
		result := CalculatePriceImpact(nil, big.NewInt(1), big.NewInt(1), big.NewInt(1))
		if !result.IsZero() {
			t.Errorf("expected zero, got %s", result)
		}
	})

	t.Run("zero reserves", func(t *testing.T) {
		result := CalculatePriceImpact(big.NewInt(1), big.NewInt(1), big.NewInt(0), big.NewInt(1))
		if !result.IsZero() {
			t.Errorf("expected zero, got %s", result)
		}
	})

	t.Run("positive impact", func(t *testing.T) {
		// Spot price = 100/100 = 1, execution price = 90/100 = 0.9
		// Impact = (1 - 0.9) / 1 * 100 = 10%
		result := CalculatePriceImpact(big.NewInt(100), big.NewInt(90), big.NewInt(100), big.NewInt(100))
		if result.IsZero() {
			t.Error("expected non-zero impact")
		}
	})
}

func TestMinMaxBigInt(t *testing.T) {
	a := big.NewInt(10)
	b := big.NewInt(20)

	min := MinBigInt(a, b)
	if min.Cmp(a) != 0 {
		t.Errorf("MinBigInt(10, 20) = %s, want 10", min)
	}

	max := MaxBigInt(a, b)
	if max.Cmp(b) != 0 {
		t.Errorf("MaxBigInt(10, 20) = %s, want 20", max)
	}

	// nil handling
	if MinBigInt(nil, b).Cmp(b) != 0 {
		t.Error("MinBigInt(nil, b) should return b")
	}
	if MinBigInt(a, nil).Cmp(a) != 0 {
		t.Error("MinBigInt(a, nil) should return a")
	}
	if MaxBigInt(nil, b).Cmp(b) != 0 {
		t.Error("MaxBigInt(nil, b) should return b")
	}
	if MaxBigInt(a, nil).Cmp(a) != 0 {
		t.Error("MaxBigInt(a, nil) should return a")
	}

	// Verify Min/Max return copies (not modifying original)
	minResult := MinBigInt(a, b)
	minResult.SetInt64(999)
	if a.Int64() == 999 {
		t.Error("MinBigInt should return a copy, not a reference")
	}
}

func TestPercentOf(t *testing.T) {
	t.Run("nil value", func(t *testing.T) {
		if PercentOf(nil, 50) != nil {
			t.Error("expected nil")
		}
	})

	t.Run("50% of 1000", func(t *testing.T) {
		result := PercentOf(big.NewInt(1000), 50)
		if result.Int64() != 500 {
			t.Errorf("50%% of 1000 = %d, want 500", result.Int64())
		}
	})

	t.Run("0% of 1000", func(t *testing.T) {
		result := PercentOf(big.NewInt(1000), 0)
		if result.Int64() != 0 {
			t.Errorf("0%% of 1000 = %d, want 0", result.Int64())
		}
	})
}

func TestAddPercent(t *testing.T) {
	t.Run("nil value", func(t *testing.T) {
		if AddPercent(nil, 10) != nil {
			t.Error("expected nil")
		}
	})

	t.Run("add 10%", func(t *testing.T) {
		result := AddPercent(big.NewInt(1000), 10)
		if result.Int64() != 1100 {
			t.Errorf("1000 + 10%% = %d, want 1100", result.Int64())
		}
	})
}

func TestSubPercent(t *testing.T) {
	t.Run("nil value", func(t *testing.T) {
		if SubPercent(nil, 10) != nil {
			t.Error("expected nil")
		}
	})

	t.Run("sub 10%", func(t *testing.T) {
		result := SubPercent(big.NewInt(1000), 10)
		if result.Int64() != 900 {
			t.Errorf("1000 - 10%% = %d, want 900", result.Int64())
		}
	})
}

func TestFormatAmount(t *testing.T) {
	result := FormatAmount(big.NewInt(1_500_000), 6, 2)
	if result != "1.5" {
		t.Errorf("FormatAmount = %s, want 1.5", result)
	}
}

func TestParseAmount(t *testing.T) {
	result, err := ParseAmount("1.5", 6)
	if err != nil {
		t.Fatal(err)
	}
	if result.Int64() != 1_500_000 {
		t.Errorf("ParseAmount('1.5', 6) = %s, want 1500000", result)
	}

	_, err = ParseAmount("not_a_number", 6)
	if err == nil {
		t.Error("expected error for invalid input")
	}
}

func BenchmarkCalculateAmountOut(b *testing.B) {
	amountIn := big.NewInt(1_000_000_000)
	reserveIn := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	reserveOut := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		CalculateAmountOut(amountIn, reserveIn, reserveOut, 3)
	}
}

func BenchmarkBigIntToDecimal(b *testing.B) {
	value := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		BigIntToDecimal(value, 18)
	}
}

func BenchmarkCalculateSpread(b *testing.B) {
	p1 := decimal.RequireFromString("1850.50")
	p2 := decimal.RequireFromString("1848.25")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		CalculateSpread(p1, p2)
	}
}
