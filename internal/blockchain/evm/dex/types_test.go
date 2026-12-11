package dex

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

func TestCalculateAmountOut(t *testing.T) {
	tests := []struct {
		name       string
		amountIn   *big.Int
		reserveIn  *big.Int
		reserveOut *big.Int
		feeBps     int
		wantNil    bool
		expected   *big.Int // nil means just check non-nil
	}{
		{
			name:       "nil amountIn",
			amountIn:   nil,
			reserveIn:  big.NewInt(1000),
			reserveOut: big.NewInt(1000),
			feeBps:     30,
			wantNil:    true,
		},
		{
			name:       "zero amountIn",
			amountIn:   big.NewInt(0),
			reserveIn:  big.NewInt(1000),
			reserveOut: big.NewInt(1000),
			feeBps:     30,
			wantNil:    true,
		},
		{
			name:       "zero reserveIn",
			amountIn:   big.NewInt(100),
			reserveIn:  big.NewInt(0),
			reserveOut: big.NewInt(1000),
			feeBps:     30,
			wantNil:    true,
		},
		{
			name:       "negative amountIn",
			amountIn:   big.NewInt(-100),
			reserveIn:  big.NewInt(1000),
			reserveOut: big.NewInt(1000),
			feeBps:     30,
			wantNil:    true,
		},
		{
			name:       "valid swap 30bps fee",
			amountIn:   big.NewInt(1_000_000),     // 1 USDC
			reserveIn:  big.NewInt(1_000_000_000), // 1000 USDC
			reserveOut: big.NewInt(1_000_000_000), // 1000 USDC equivalent
			feeBps:     30,
			wantNil:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CalculateAmountOut(tt.amountIn, tt.reserveIn, tt.reserveOut, tt.feeBps)
			if tt.wantNil && result != nil {
				t.Errorf("expected nil, got %s", result)
			}
			if !tt.wantNil && result == nil {
				t.Error("expected non-nil")
			}
		})
	}

	// Verify constant product formula with 30 bps fee
	t.Run("formula correctness 30bps", func(t *testing.T) {
		amountIn := big.NewInt(1000)
		reserveIn := big.NewInt(100_000)
		reserveOut := big.NewInt(100_000)
		feeBps := 30

		result := CalculateAmountOut(amountIn, reserveIn, reserveOut, feeBps)
		// amountInWithFee = 1000 * 9970 = 9970000
		// numerator = 9970000 * 100000 = 997000000000
		// denominator = 100000 * 10000 + 9970000 = 1000000000 + 9970000 = 1009970000
		// result = 997000000000 / 1009970000 = 987
		expected := big.NewInt(987)
		if result.Cmp(expected) != 0 {
			t.Errorf("amountOut = %s, want %s", result, expected)
		}
	})
}

func TestCalculateAmountIn(t *testing.T) {
	t.Run("nil inputs", func(t *testing.T) {
		if CalculateAmountIn(nil, big.NewInt(1000), big.NewInt(1000), 30) != nil {
			t.Error("expected nil")
		}
	})

	t.Run("amountOut >= reserveOut", func(t *testing.T) {
		result := CalculateAmountIn(big.NewInt(1000), big.NewInt(1000), big.NewInt(1000), 30)
		if result != nil {
			t.Error("expected nil when amountOut >= reserveOut")
		}
	})

	t.Run("round trip consistency", func(t *testing.T) {
		// If we calculate amountOut for a given amountIn, then calculate
		// amountIn for that amountOut, it should be >= original amountIn
		amountIn := big.NewInt(1000)
		reserveIn := big.NewInt(100_000)
		reserveOut := big.NewInt(100_000)
		feeBps := 30

		amountOut := CalculateAmountOut(amountIn, reserveIn, reserveOut, feeBps)
		if amountOut == nil {
			t.Fatal("amountOut is nil")
		}

		requiredIn := CalculateAmountIn(amountOut, reserveIn, reserveOut, feeBps)
		if requiredIn == nil {
			t.Fatal("requiredIn is nil")
		}

		// Due to rounding, requiredIn should be >= amountIn
		if requiredIn.Cmp(amountIn) < 0 {
			t.Errorf("requiredIn (%s) < amountIn (%s), should be >=", requiredIn, amountIn)
		}
	})
}

func TestCalculatePriceImpact(t *testing.T) {
	t.Run("nil inputs", func(t *testing.T) {
		result := CalculatePriceImpact(nil, big.NewInt(1), big.NewInt(1), big.NewInt(1))
		if !result.IsZero() {
			t.Error("expected zero for nil input")
		}
	})

	t.Run("zero reserves", func(t *testing.T) {
		result := CalculatePriceImpact(big.NewInt(1), big.NewInt(1), big.NewInt(0), big.NewInt(1))
		if !result.IsZero() {
			t.Error("expected zero for zero reserve")
		}
	})

	t.Run("no impact", func(t *testing.T) {
		// If spot price = exec price, impact should be 0
		result := CalculatePriceImpact(big.NewInt(100), big.NewInt(100), big.NewInt(1000), big.NewInt(1000))
		if !result.IsZero() {
			t.Errorf("expected zero impact, got %s", result)
		}
	})

	t.Run("positive impact", func(t *testing.T) {
		// spot = 1000/1000 = 1, exec = 90/100 = 0.9 => impact = 10%
		result := CalculatePriceImpact(big.NewInt(100), big.NewInt(90), big.NewInt(1000), big.NewInt(1000))
		if result.LessThanOrEqual(decimal.Zero) {
			t.Errorf("expected positive impact, got %s", result)
		}
	})
}

func TestCalculateMinAmountOut(t *testing.T) {
	t.Run("nil input", func(t *testing.T) {
		if CalculateMinAmountOut(nil, 50) != nil {
			t.Error("expected nil")
		}
	})

	t.Run("0 slippage", func(t *testing.T) {
		result := CalculateMinAmountOut(big.NewInt(10000), 0)
		if result.Cmp(big.NewInt(10000)) != 0 {
			t.Errorf("0 slippage: %s, want 10000", result)
		}
	})

	t.Run("50 bps slippage (0.5%)", func(t *testing.T) {
		result := CalculateMinAmountOut(big.NewInt(10000), 50)
		expected := big.NewInt(9950) // 10000 * 9950 / 10000
		if result.Cmp(expected) != 0 {
			t.Errorf("50bps slippage: %s, want %s", result, expected)
		}
	})

	t.Run("100 bps slippage (1%)", func(t *testing.T) {
		result := CalculateMinAmountOut(big.NewInt(10000), 100)
		expected := big.NewInt(9900)
		if result.Cmp(expected) != 0 {
			t.Errorf("100bps slippage: %s, want %s", result, expected)
		}
	})
}

func TestSortTokens(t *testing.T) {
	tokenA := common.HexToAddress("0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	tokenB := common.HexToAddress("0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB")

	t0, t1 := SortTokens(tokenA, tokenB)
	if t0 != tokenA || t1 != tokenB {
		t.Error("tokens in order should remain in order")
	}

	t0, t1 = SortTokens(tokenB, tokenA)
	if t0 != tokenA || t1 != tokenB {
		t.Error("tokens out of order should be swapped")
	}
}

func TestMaxUint256(t *testing.T) {
	if MaxUint256.Sign() <= 0 {
		t.Error("MaxUint256 should be positive")
	}
	// 2^256 - 1 has 78 decimal digits
	if len(MaxUint256.String()) != 78 {
		t.Errorf("MaxUint256 has %d digits, expected 78", len(MaxUint256.String()))
	}
}

func TestDefaultSwapDeadline(t *testing.T) {
	before := big.NewInt(0).SetInt64(0)
	deadline := DefaultSwapDeadline()
	if deadline.Cmp(before) <= 0 {
		t.Error("deadline should be in the future")
	}
}

func BenchmarkCalculateAmountOut_DEX(b *testing.B) {
	amountIn := big.NewInt(1_000_000_000)
	reserveIn := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	reserveOut := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		CalculateAmountOut(amountIn, reserveIn, reserveOut, 30)
	}
}

func BenchmarkCalculateMinAmountOut(b *testing.B) {
	amount := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		CalculateMinAmountOut(amount, 50)
	}
}
