package executor

import (
	"math/big"
)

//  ARBITRUM MATH — On-chain swap formula implementations in pure big.Int
//
//  These mirror the Solidity contract's math but run off-chain in Go for:
//  1. Finding best opportunities (before calling the contract)
//  2. Binary search for optimal flash loan amount
//  3. Estimating profit before simulation
//
//  ALL math uses *big.Int — NEVER float64. This handles real money.
//  No panics — zero divisors return zero.
//  Input parameters are never modified — always create new big.Int.

// Pre-computed constants

// SAFETY: These globals are READ-ONLY constants. Never pass them as receivers
// to arithmetic methods (Add, Mul, Sub, Div, Set, etc.) — only use as arguments
// to read-only methods like Cmp() or as non-receiver args to new(big.Int).Exp() etc.
var (
	bigOne   = big.NewInt(1)
	bigThree = big.NewInt(3)
	bigTen   = big.NewInt(10)

	// Q96 = 2^96 — used in UniswapV3 sqrt price encoding
	q96 = new(big.Int).Exp(big.NewInt(2), big.NewInt(96), nil)

	// e18 = 10^18 — used for Solidly stable normalization
	e18 = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

	// e36 = 10^36 — used for Solidly K invariant divisor
	e36 = new(big.Int).Mul(new(big.Int).Set(e18), new(big.Int).Set(e18))

	// bps10000 = 10000 — basis points denominator
	bps10000 = big.NewInt(10000)

	// millionBps = 1000000 — UniswapV3 fee denominator
	millionBps = big.NewInt(1000000)
)

// Pool type enum (mirrors DexType in contract_executor.go)

// PoolType identifies the AMM formula to use for a pool.
type PoolType uint8

const (
	PoolTypeV2              PoolType = 0 // UniswapV2 constant-product (x*y=k)
	PoolTypeV3              PoolType = 1 // UniswapV3 concentrated liquidity
	PoolTypeSolidlyVolatile PoolType = 2 // Solidly volatile (x*y=k, same as V2)
	PoolTypeSolidlyStable   PoolType = 3 // Solidly stable (x*y*(x^2+y^2)=k)
	PoolTypeLiquidityBook   PoolType = 4 // TraderJoe LiquidityBook (active bin)
)

// On-chain data structures for binary search & route simulation

// RouteStep describes a single hop in a multi-pool arbitrage route.
type RouteStep struct {
	PoolIndex  uint64 // Key into reserves/pools maps
	ZeroForOne bool   // true = token0->token1, false = token1->token0
}

// NOTE: OnchainReserveData and OnchainPoolInfo are defined in arbitrum_onchain.go
// (the canonical versions with all fields for V2/V3/Solidly/LB/Algebra).
// Math functions below work with those types via helper accessors.

//  1. V2 Amount Out — Constant Product AMM (UniswapV2)

// CalcV2AmountOut calculates output for a constant-product AMM (UniswapV2).
// amountIn: input amount (raw token units)
// reserveIn: reserve of input token
// reserveOut: reserve of output token
// feeBps: fee in basis points (e.g., 30 = 0.3%)
//
// Formula: amountOut = (amountIn * (10000 - feeBps) * reserveOut) /
//
//	(reserveIn * 10000 + amountIn * (10000 - feeBps))
//
// Returns 0 if any input is nil, zero, or negative, or if feeBps >= 10000.
func CalcV2AmountOut(amountIn, reserveIn, reserveOut *big.Int, feeBps uint64) *big.Int {
	if amountIn == nil || reserveIn == nil || reserveOut == nil {
		return new(big.Int)
	}
	if amountIn.Sign() <= 0 || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return new(big.Int)
	}
	if feeBps >= 10000 {
		return new(big.Int)
	}

	// feeMultiplier = 10000 - feeBps
	feeMultiplier := big.NewInt(int64(10000 - feeBps))

	// numerator = amountIn * feeMultiplier * reserveOut
	amountInWithFee := new(big.Int).Mul(amountIn, feeMultiplier)
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)

	// denominator = reserveIn * 10000 + amountIn * feeMultiplier
	reserveInScaled := new(big.Int).Mul(reserveIn, new(big.Int).Set(bps10000))
	denominator := new(big.Int).Add(reserveInScaled, amountInWithFee)

	if denominator.Sign() <= 0 {
		return new(big.Int)
	}

	// amountOut = numerator / denominator
	amountOut := new(big.Int).Div(numerator, denominator)
	return amountOut
}

//  2. V3 Amount Out — Concentrated Liquidity (UniswapV3 / Algebra)

// CalcV3AmountOut calculates output for a concentrated liquidity AMM.
// For small swaps that stay within a single tick range, uses the fast exact formula.
// For large swaps (>5% of tick liquidity), uses multi-tick simulation with
// conservative 20% liquidity reduction per tick crossing to avoid overestimation.
//
// amountIn: input amount (raw token units)
// sqrtPriceX96: current sqrt price in Q64.96 format
// liquidity: current liquidity (uint128)
// fee: fee in millionths (3000 = 0.3%)
// zeroForOne: true = token0->token1, false = token1->token0
//
// Returns 0 if inputs are invalid.
func CalcV3AmountOut(amountIn, sqrtPriceX96, liquidity *big.Int, fee uint32, zeroForOne bool) *big.Int {
	if amountIn == nil || sqrtPriceX96 == nil || liquidity == nil {
		return new(big.Int)
	}
	if amountIn.Sign() <= 0 || sqrtPriceX96.Sign() <= 0 || liquidity.Sign() <= 0 {
		return new(big.Int)
	}
	if fee >= 1000000 {
		return new(big.Int)
	}

	// amountInAfterFee = amountIn * (1000000 - fee) / 1000000
	feeComplement := big.NewInt(int64(1000000 - fee))
	amountInAfterFee := new(big.Int).Mul(amountIn, feeComplement)
	amountInAfterFee.Div(amountInAfterFee, new(big.Int).Set(millionBps))

	if amountInAfterFee.Sign() <= 0 {
		return new(big.Int)
	}

	q96Local := new(big.Int).Set(q96)

	// Check if we need multi-tick simulation (amount > 5% of tick liquidity capacity).
	useMultiTick := false
	if zeroForOne {
		capacity := new(big.Int).Mul(liquidity, q96Local)
		capacity.Div(capacity, sqrtPriceX96)
		threshold := new(big.Int).Div(capacity, big.NewInt(20))
		if threshold.Sign() > 0 && amountInAfterFee.Cmp(threshold) > 0 {
			useMultiTick = true
		}
	} else {
		capacity := new(big.Int).Mul(liquidity, sqrtPriceX96)
		capacity.Div(capacity, q96Local)
		threshold := new(big.Int).Div(capacity, big.NewInt(20))
		if threshold.Sign() > 0 && amountInAfterFee.Cmp(threshold) > 0 {
			useMultiTick = true
		}
	}

	if useMultiTick {
		result := calcV3AmountOutMultiTick(
			new(big.Int).Set(sqrtPriceX96),
			new(big.Int).Set(liquidity),
			amountInAfterFee, fee, zeroForOne, q96Local,
		)
		if result == nil {
			return new(big.Int)
		}
		return result
	}

	// Single-tick fast path
	if zeroForOne {
		// Selling token0, buying token1. sqrtPrice goes DOWN.
		addend := new(big.Int).Mul(amountInAfterFee, sqrtPriceX96)
		addend.Div(addend, q96Local)

		denominator := new(big.Int).Add(new(big.Int).Set(liquidity), addend)
		if denominator.Sign() <= 0 {
			return new(big.Int)
		}

		sqrtPriceNewX96 := new(big.Int).Mul(sqrtPriceX96, liquidity)
		sqrtPriceNewX96.Div(sqrtPriceNewX96, denominator)

		delta := new(big.Int).Sub(sqrtPriceX96, sqrtPriceNewX96)
		if delta.Sign() <= 0 {
			return new(big.Int)
		}

		amountOut := new(big.Int).Mul(liquidity, delta)
		amountOut.Div(amountOut, q96Local)
		return amountOut
	}

	// Selling token1, buying token0. sqrtPrice goes UP.
	deltaSqrtPrice := new(big.Int).Mul(amountInAfterFee, q96Local)
	deltaSqrtPrice.Div(deltaSqrtPrice, liquidity)

	sqrtPriceNewX96 := new(big.Int).Add(new(big.Int).Set(sqrtPriceX96), deltaSqrtPrice)
	if sqrtPriceNewX96.Sign() <= 0 {
		return new(big.Int)
	}

	// amountOut = L * Q96 * diff / (sqrtP * newSqrtP)
	diff := new(big.Int).Sub(sqrtPriceNewX96, sqrtPriceX96)
	if diff.Sign() <= 0 {
		return new(big.Int)
	}
	productSqrtP := new(big.Int).Mul(sqrtPriceX96, sqrtPriceNewX96)
	if productSqrtP.Sign() <= 0 {
		return new(big.Int)
	}
	numerator := new(big.Int).Mul(liquidity, diff)
	numerator.Mul(numerator, q96Local)
	amountOut := new(big.Int).Div(numerator, productSqrtP)
	if amountOut.Sign() <= 0 {
		return new(big.Int)
	}
	return amountOut
}

// calcV3AmountOutMultiTick simulates a V3 swap crossing multiple tick boundaries.
// Uses conservative 20% liquidity reduction per tick crossing since we don't
// have the on-chain tick bitmap. Returns nil if output is zero.
func calcV3AmountOutMultiTick(
	sqrtPriceX96 *big.Int,
	liquidity *big.Int,
	amountInAfterFee *big.Int,
	fee uint32,
	zeroForOne bool,
	q96Local *big.Int,
) *big.Int {
	remaining := new(big.Int).Set(amountInAfterFee)
	totalOut := new(big.Int)
	curSqrtP := new(big.Int).Set(sqrtPriceX96)
	curL := new(big.Int).Set(liquidity)

	tickSpacing := v3TickSpacingFromFee(fee)

	const maxCrossings = 5

	for i := 0; i < maxCrossings && remaining.Sign() > 0; i++ {
		if curL.Sign() <= 0 {
			break
		}

		nextBoundarySqrtP := v3NextTickBoundarySqrtPrice(curSqrtP, tickSpacing, zeroForOne, q96Local)
		if nextBoundarySqrtP == nil || nextBoundarySqrtP.Sign() <= 0 {
			break
		}

		amountToEdge, outToEdge := v3ComputeStepAmounts(curSqrtP, nextBoundarySqrtP, curL, zeroForOne, q96Local)
		if amountToEdge == nil || amountToEdge.Sign() <= 0 {
			break
		}

		if remaining.Cmp(amountToEdge) <= 0 {
			out := v3ComputeSwapOutput(curSqrtP, curL, remaining, zeroForOne, q96Local)
			if out != nil && out.Sign() > 0 {
				totalOut.Add(totalOut, out)
			}
			remaining.SetInt64(0)
			break
		}

		if outToEdge != nil && outToEdge.Sign() > 0 {
			totalOut.Add(totalOut, outToEdge)
		}
		remaining.Sub(remaining, amountToEdge)

		curSqrtP.Set(nextBoundarySqrtP)
		reduction := new(big.Int).Div(curL, big.NewInt(5))
		curL.Sub(curL, reduction)
	}

	if remaining.Sign() > 0 && curL.Sign() > 0 {
		out := v3ComputeSwapOutput(curSqrtP, curL, remaining, zeroForOne, q96Local)
		if out != nil && out.Sign() > 0 {
			totalOut.Add(totalOut, out)
		}
	}

	if totalOut.Sign() <= 0 {
		return nil
	}
	return totalOut
}

//  3. Solidly Volatile Amount Out — Same as V2 (x*y=k)

// CalcSolidlyVolatileAmountOut calculates output for Solidly volatile pairs.
// The invariant is x*y=k, identical to UniswapV2.
func CalcSolidlyVolatileAmountOut(amountIn, reserveIn, reserveOut *big.Int, feeBps uint64) *big.Int {
	return CalcV2AmountOut(amountIn, reserveIn, reserveOut, feeBps)
}

//  4. Solidly Stable Amount Out — x*y*(x^2+y^2) = k

// CalcSolidlyStableAmountOut calculates output for Solidly stable pairs.
// Invariant: x*y*(x^2+y^2) = k, where x,y are normalized to 1e18.
//
// amountIn: input amount (raw token units)
// reserveIn, reserveOut: reserves (raw token units)
// decimalsIn, decimalsOut: token decimals
// feeBps: fee in basis points
//
// Returns 0 if inputs are invalid.
func CalcSolidlyStableAmountOut(amountIn, reserveIn, reserveOut *big.Int, decimalsIn, decimalsOut uint8, feeBps uint64) *big.Int {
	if amountIn == nil || reserveIn == nil || reserveOut == nil {
		return new(big.Int)
	}
	if amountIn.Sign() <= 0 || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return new(big.Int)
	}
	if feeBps >= 10000 {
		return new(big.Int)
	}

	// Decimal scaling factors
	scaleIn := new(big.Int).Exp(bigTen, big.NewInt(int64(decimalsIn)), nil)
	scaleOut := new(big.Int).Exp(bigTen, big.NewInt(int64(decimalsOut)), nil)

	if scaleIn.Sign() <= 0 || scaleOut.Sign() <= 0 {
		return new(big.Int)
	}

	// Normalize reserves to 1e18
	// x = reserveIn * e18 / 10^decimalsIn
	x := new(big.Int).Mul(reserveIn, new(big.Int).Set(e18))
	x.Div(x, scaleIn)

	// y = reserveOut * e18 / 10^decimalsOut
	y := new(big.Int).Mul(reserveOut, new(big.Int).Set(e18))
	y.Div(y, scaleOut)

	// Apply fee to input
	feeMultiplier := big.NewInt(int64(10000 - feeBps))
	amountInAfterFee := new(big.Int).Mul(amountIn, feeMultiplier)
	amountInAfterFee.Div(amountInAfterFee, new(big.Int).Set(bps10000))

	// Normalize input to 1e18
	// dx = amountInAfterFee * e18 / 10^decimalsIn
	dx := new(big.Int).Mul(amountInAfterFee, new(big.Int).Set(e18))
	dx.Div(dx, scaleIn)

	if dx.Sign() <= 0 {
		return new(big.Int)
	}

	// Current invariant value using solidlyF (same scale as solidlyGetY's Newton-Raphson).
	// NOTE: solidlyK uses a single /e36 division which produces different rounding than
	// solidlyF's step-by-step /e18 divisions (matching Solidity's _f()). Since solidlyGetY
	// compares the target against solidlyF internally, we must use solidlyF here too.
	k := solidlyF(x, y)

	// New x after swap
	newX := new(big.Int).Add(new(big.Int).Set(x), dx)

	// Find new y using Newton-Raphson: solidlyK(newX, newY) = k
	newY := solidlyGetY(newX, k, new(big.Int).Set(y))

	// dy = y - newY (output in normalized 1e18 space)
	dy := new(big.Int).Sub(y, newY)
	if dy.Sign() <= 0 {
		return new(big.Int)
	}

	// De-normalize: amountOut = dy * 10^decimalsOut / e18
	amountOut := new(big.Int).Mul(dy, scaleOut)
	amountOut.Div(amountOut, new(big.Int).Set(e18))

	if amountOut.Sign() <= 0 {
		return new(big.Int)
	}

	return amountOut
}

// solidlyK computes the Solidly stable invariant: x*y*(x^2+y^2) / e36
// All inputs are in 1e18-normalized space.
func solidlyK(x, y *big.Int) *big.Int {
	if x == nil || y == nil || x.Sign() <= 0 || y.Sign() <= 0 {
		return new(big.Int)
	}

	// xy = x * y
	xy := new(big.Int).Mul(x, y)

	// x2 = x * x
	x2 := new(big.Int).Mul(x, x)

	// y2 = y * y
	y2 := new(big.Int).Mul(y, y)

	// x2y2 = x^2 + y^2
	x2y2 := new(big.Int).Add(x2, y2)

	// k = xy * x2y2 / e36
	k := new(big.Int).Mul(xy, x2y2)
	k.Div(k, new(big.Int).Set(e36))

	return k
}

// solidlyF computes x0^3*y + x0*y^3.
// This is the numerator of the invariant (before dividing by e36).
// Used in Newton-Raphson to evaluate f(y) = solidlyF(x0, y) - xy_target.
func solidlyF(x0, y *big.Int) *big.Int {
	if x0 == nil || y == nil {
		return new(big.Int)
	}

	// Mirrors Solidly's Solidity code exactly:
	//   function _f(uint256 x0, uint256 y) internal pure returns (uint256) {
	//       return x0*(y*y/1e18*y/1e18)/1e18 + (x0*x0/1e18*x0/1e18)*y/1e18;
	//   }
	//
	// Division ordering must match Solidity to produce identical rounding.

	// term1 = x0 * (y*y/e18 * y/e18) / e18
	yy := new(big.Int).Mul(y, y)
	yy.Div(yy, new(big.Int).Set(e18))
	yyy := new(big.Int).Mul(yy, y)
	yyy.Div(yyy, new(big.Int).Set(e18))
	term1 := new(big.Int).Mul(x0, yyy)
	term1.Div(term1, new(big.Int).Set(e18))

	// term2 = (x0*x0/e18 * x0/e18) * y / e18
	xx := new(big.Int).Mul(x0, x0)
	xx.Div(xx, new(big.Int).Set(e18))
	xxx := new(big.Int).Mul(xx, x0)
	xxx.Div(xxx, new(big.Int).Set(e18))
	term2 := new(big.Int).Mul(xxx, y)
	term2.Div(term2, new(big.Int).Set(e18))

	result := new(big.Int).Add(term1, term2)
	return result
}

// solidlyD computes the derivative df/dy = 3*x0*y^2 + x0^3, scaled to match solidlyF.
//
// In Solidly's Solidity code:
//
//	function _d(uint256 x0, uint256 y) internal pure returns (uint256) {
//	    return 3*x0*(y*y/1e18)/1e18 + (x0*x0/1e18*x0/1e18);
//	}
func solidlyD(x0, y *big.Int) *big.Int {
	if x0 == nil || y == nil {
		return new(big.Int)
	}

	// term1 = 3 * x0 * (y*y/e18) / e18
	yy := new(big.Int).Mul(y, y)
	yy.Div(yy, new(big.Int).Set(e18))
	term1 := new(big.Int).Mul(bigThree, x0)
	term1.Mul(term1, yy)
	term1.Div(term1, new(big.Int).Set(e18))

	// term2 = x0*x0/e18 * x0/e18
	xx := new(big.Int).Mul(x0, x0)
	xx.Div(xx, new(big.Int).Set(e18))
	term2 := new(big.Int).Mul(xx, x0)
	term2.Div(term2, new(big.Int).Set(e18))

	result := new(big.Int).Add(term1, term2)
	return result
}

// solidlyGetY uses Newton-Raphson to find y given x0, xy (target invariant value), and starting y.
// The iteration solves: solidlyF(x0, y) = xy
// Max 255 iterations, convergence when |y_new - y_old| <= 1.
//
// Mirrors Solidity:
//
//	function _get_y(uint256 x0, uint256 xy, uint256 y) internal pure returns (uint256) {
//	    for (uint256 i = 0; i < 255; i++) {
//	        uint256 y_prev = y;
//	        uint256 k = _f(x0, y);
//	        if (k < xy) {
//	            uint256 dy = (xy - k)*1e18/_d(x0, y);
//	            y = y + dy;
//	        } else {
//	            uint256 dy = (k - xy)*1e18/_d(x0, y);
//	            y = y - dy;
//	        }
//	        if (y > y_prev) {
//	            if (y - y_prev <= 1) { return y; }
//	        } else {
//	            if (y_prev - y <= 1) { return y; }
//	        }
//	    }
//	    return y;
//	}
func solidlyGetY(x0, xy, y *big.Int) *big.Int {
	if x0 == nil || xy == nil || y == nil {
		return new(big.Int)
	}
	if x0.Sign() <= 0 || y.Sign() <= 0 {
		return new(big.Int)
	}

	yResult := new(big.Int).Set(y)

	for i := 0; i < 255; i++ {
		yPrev := new(big.Int).Set(yResult)

		k := solidlyF(x0, yResult)

		d := solidlyD(x0, yResult)
		if d.Sign() <= 0 {
			// Derivative is zero or negative — cannot proceed
			return yResult
		}

		if k.Cmp(xy) < 0 {
			// k < xy → need to increase y
			diff := new(big.Int).Sub(xy, k)
			dy := new(big.Int).Mul(diff, new(big.Int).Set(e18))
			dy.Div(dy, d)
			yResult.Add(yResult, dy)
		} else {
			// k >= xy → need to decrease y
			diff := new(big.Int).Sub(k, xy)
			dy := new(big.Int).Mul(diff, new(big.Int).Set(e18))
			dy.Div(dy, d)
			if dy.Cmp(yResult) >= 0 {
				// Would go negative — return current
				return yResult
			}
			yResult.Sub(yResult, dy)
		}

		// Check convergence: |y - yPrev| <= 1
		delta := new(big.Int).Sub(yResult, yPrev)
		delta.Abs(delta)
		if delta.Cmp(bigOne) <= 0 {
			return yResult
		}
	}

	return yResult
}

//  5. LiquidityBook Amount Out (TraderJoe) — Active bin approximation

// CalcLBAmountOut calculates output for TraderJoe LiquidityBook (active bin only).
// LiquidityBook uses LINEAR pricing within the active bin (not x*y=k).
//
// amountIn: input amount (raw token units)
// reserveX, reserveY: reserves of the active bin
// binStep: the bin step parameter (NOT a fee — it's the bin width in bps)
// swapForY: true = swap X for Y, false = swap Y for X
//
// Fee derivation: the Solidity contract's getLBAmountOut() uses feeBps = binStep directly.
// e.g., binStep=20 → 20 bps = 0.2%. We must match the contract to avoid profit overestimation.
//
// Within the active bin, pricing is linear: amountOut = amountIn * (1 - fee) * reserveOut / reserveIn.
// Output is capped at reserveOut (cannot drain more than the bin holds).
//
// Returns 0 if inputs are invalid.
func CalcLBAmountOut(amountIn, reserveX, reserveY *big.Int, binStep uint16, swapForY bool) *big.Int {
	if amountIn == nil || reserveX == nil || reserveY == nil {
		return new(big.Int)
	}
	if amountIn.Sign() <= 0 || reserveX.Sign() <= 0 || reserveY.Sign() <= 0 {
		return new(big.Int)
	}

	// Derive fee in bps from binStep — must match the Solidity contract's getLBAmountOut().
	// Contract uses: feeBps = binStep directly (e.g., binStep=20 → 20 bps = 0.2%).
	feeBps := uint64(binStep)
	if feeBps == 0 {
		feeBps = 1
	}
	if feeBps >= 10000 {
		return new(big.Int)
	}

	var reserveIn, reserveOut *big.Int
	if swapForY {
		reserveIn = reserveX
		reserveOut = reserveY
	} else {
		reserveIn = reserveY
		reserveOut = reserveX
	}

	// feeMultiplier = 10000 - feeBps
	feeMultiplier := big.NewInt(int64(10000 - feeBps))

	// amountInAfterFee = amountIn * (10000 - feeBps) / 10000
	amountInAfterFee := new(big.Int).Mul(amountIn, feeMultiplier)
	amountInAfterFee.Div(amountInAfterFee, new(big.Int).Set(bps10000))

	if amountInAfterFee.Sign() <= 0 {
		return new(big.Int)
	}

	// Linear pricing: amountOut = amountInAfterFee * reserveOut / reserveIn
	numerator := new(big.Int).Mul(amountInAfterFee, reserveOut)
	amountOut := new(big.Int).Div(numerator, reserveIn)

	// Cap at reserveOut — cannot drain more than the bin holds
	if amountOut.Cmp(reserveOut) > 0 {
		amountOut.Set(reserveOut)
	}

	if amountOut.Sign() <= 0 {
		return new(big.Int)
	}

	return amountOut
}

//  6. Binary Search for Optimal Flash Loan Amount (Ternary Search)

// FindOptimalAmount performs ternary search to find the flash loan amount
// that maximizes profit. Profit is assumed to be unimodal (rises then falls)
// as trade size increases — this holds for standard AMM pools.
//
// route: sequence of pools to trade through
// reserves: current reserve snapshot keyed by pool index
// pools: pool info keyed by pool index
// minAmount: minimum flash amount to try
// maxAmount: maximum flash amount to try
// iterations: number of ternary search steps (typically 20, giving ~3^20 precision)
//
// Returns (optimalAmount, expectedProfit). Both are >= 0.
// If no profitable amount is found, returns (0, 0).
func FindOptimalAmount(
	route []RouteStep,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	minAmount, maxAmount *big.Int,
	iterations int,
) (*big.Int, *big.Int) {
	if len(route) == 0 || reserves == nil || pools == nil {
		return new(big.Int), new(big.Int)
	}
	if minAmount == nil || maxAmount == nil {
		return new(big.Int), new(big.Int)
	}
	if minAmount.Sign() <= 0 || maxAmount.Sign() <= 0 {
		return new(big.Int), new(big.Int)
	}
	if minAmount.Cmp(maxAmount) >= 0 {
		return new(big.Int), new(big.Int)
	}
	if iterations <= 0 {
		iterations = 20
	}

	lo := new(big.Int).Set(minAmount)
	hi := new(big.Int).Set(maxAmount)
	bestAmount := new(big.Int).Set(lo)
	bestProfit := new(big.Int)

	for i := 0; i < iterations; i++ {
		// mid1 = lo + (hi - lo) / 3
		span := new(big.Int).Sub(hi, lo)
		third := new(big.Int).Div(span, bigThree)

		mid1 := new(big.Int).Add(new(big.Int).Set(lo), third)
		mid2 := new(big.Int).Sub(new(big.Int).Set(hi), third)

		profit1 := SimulateRouteProfit(route, reserves, pools, mid1)
		profit2 := SimulateRouteProfit(route, reserves, pools, mid2)

		// nil means route is not viable at this amount — treat as zero profit
		if profit1 == nil {
			profit1 = new(big.Int)
		}
		if profit2 == nil {
			profit2 = new(big.Int)
		}

		if profit1.Cmp(profit2) < 0 {
			// profit1 < profit2 → optimum is in [mid1, hi]
			lo.Set(mid1)
			if profit2.Cmp(bestProfit) > 0 {
				bestProfit.Set(profit2)
				bestAmount.Set(mid2)
			}
		} else {
			// profit1 >= profit2 → optimum is in [lo, mid2]
			hi.Set(mid2)
			if profit1.Cmp(bestProfit) > 0 {
				bestProfit.Set(profit1)
				bestAmount.Set(mid1)
			}
		}
	}

	// If best profit is negative, return zero
	if bestProfit.Sign() <= 0 {
		return new(big.Int), new(big.Int)
	}

	return bestAmount, bestProfit
}

//  7. SimulateRouteProfit — Run a route and return profit

// SimulateRouteProfit simulates executing a route with given input amount.
// Returns the profit (output - input), which can be negative.
//
// The function iterates through each step, calling the appropriate
// AMM formula based on pool type, and passes output as the next step's input.
//
// OnchainPoolInfo.PoolType: 0=V2, 1=V3, 2=Solidly, 3=Algebra, 4=LB, 5=BalancerV3
// OnchainPoolInfo.Fee: bps for V2/Solidly (30=0.3%), millionths for V3 (3000=0.3%)
func SimulateRouteProfit(
	route []RouteStep,
	reserves map[uint64]*OnchainReserveData,
	pools map[uint64]*OnchainPoolInfo,
	amountIn *big.Int,
) *big.Int {
	if len(route) == 0 || reserves == nil || pools == nil || amountIn == nil {
		return nil
	}
	if amountIn.Sign() <= 0 {
		return nil
	}

	currentAmount := new(big.Int).Set(amountIn)

	for _, step := range route {
		rd, rdOk := reserves[step.PoolIndex]
		pi, piOk := pools[step.PoolIndex]
		if !rdOk || !piOk || rd == nil || pi == nil {
			// Missing pool data — cannot simulate
			return nil
		}

		var amountOut *big.Int

		switch pi.PoolType {
		case 0: // V2 — constant product
			feeBps := uint64(pi.Fee)
			if feeBps == 0 {
				feeBps = 30 // default 0.3%
			}
			if step.ZeroForOne {
				amountOut = CalcV2AmountOut(currentAmount, rd.Reserve0, rd.Reserve1, feeBps)
			} else {
				amountOut = CalcV2AmountOut(currentAmount, rd.Reserve1, rd.Reserve0, feeBps)
			}

		case 1: // V3 — concentrated liquidity
			feeV3 := pi.Fee
			if feeV3 == 0 {
				feeV3 = 3000 // default 0.3%
			}
			amountOut = CalcV3AmountOut(currentAmount, rd.SqrtPriceX96, rd.Liquidity, feeV3, step.ZeroForOne)

		case 2: // Solidly (volatile or stable)
			feeBps := uint64(pi.Fee)
			if feeBps == 0 {
				feeBps = 30
			}
			if rd.IsStable {
				// Solidly stable: x*y*(x^2+y^2) = k
				if step.ZeroForOne {
					amountOut = CalcSolidlyStableAmountOut(currentAmount, rd.Reserve0, rd.Reserve1, pi.Decimals0, pi.Decimals1, feeBps)
				} else {
					amountOut = CalcSolidlyStableAmountOut(currentAmount, rd.Reserve1, rd.Reserve0, pi.Decimals1, pi.Decimals0, feeBps)
				}
			} else {
				// Solidly volatile: same as V2
				if step.ZeroForOne {
					amountOut = CalcSolidlyVolatileAmountOut(currentAmount, rd.Reserve0, rd.Reserve1, feeBps)
				} else {
					amountOut = CalcSolidlyVolatileAmountOut(currentAmount, rd.Reserve1, rd.Reserve0, feeBps)
				}
			}

		case 3: // Algebra — similar to V3 with dynamic fee
			feeV3 := pi.Fee
			if feeV3 == 0 && rd.DynamicFee > 0 {
				feeV3 = uint32(rd.DynamicFee)
			}
			if feeV3 == 0 {
				feeV3 = 3000
			}
			amountOut = CalcV3AmountOut(currentAmount, rd.SqrtPriceX96, rd.Liquidity, feeV3, step.ZeroForOne)

		case 4: // LiquidityBook
			binStep := rd.BinStep
			if binStep == 0 {
				binStep = 20 // default binStep when unknown
			}
			amountOut = CalcLBAmountOut(currentAmount, rd.Reserve0, rd.Reserve1, binStep, step.ZeroForOne)

		default:
			// Unknown pool type — treat as V2
			feeBps := uint64(pi.Fee)
			if feeBps == 0 {
				feeBps = 30
			}
			if step.ZeroForOne {
				amountOut = CalcV2AmountOut(currentAmount, rd.Reserve0, rd.Reserve1, feeBps)
			} else {
				amountOut = CalcV2AmountOut(currentAmount, rd.Reserve1, rd.Reserve0, feeBps)
			}
		}

		if amountOut == nil || amountOut.Sign() <= 0 {
			// Zero output at any step means route is not viable.
			// Return nil to signal unviable route — callers MUST check for nil.
			return nil
		}

		currentAmount = amountOut
	}

	// profit = finalAmount - amountIn
	profit := new(big.Int).Sub(currentAmount, amountIn)
	return profit
}

//  8. CalcOptimalV2V2Amount — Analytical formula for simple V2-V2 arb

// CalcOptimalV2V2Amount calculates the optimal input for a two-pool V2-V2 arbitrage
// using a closed-form analytical solution (no binary search needed).
//
// Pool A: buy token B with token A (rA0, rA1)
// Pool B: sell token B for token A (rB0=B reserve, rB1=A reserve)
// Both pools use the same fee.
//
// rA0, rA1: Pool A reserves (input token, output token)
// rB0, rB1: Pool B reserves (input from A's output, output back to start token)
// feeBps: fee in basis points (same for both pools)
//
// Returns optimal input amount, or 0 if no profitable arb exists.
func CalcOptimalV2V2Amount(rA0, rA1, rB0, rB1 *big.Int, feeBps uint64) *big.Int {
	if rA0 == nil || rA1 == nil || rB0 == nil || rB1 == nil {
		return new(big.Int)
	}
	if rA0.Sign() <= 0 || rA1.Sign() <= 0 || rB0.Sign() <= 0 || rB1.Sign() <= 0 {
		return new(big.Int)
	}
	if feeBps >= 10000 {
		return new(big.Int)
	}

	// f = (10000 - feeBps) / 10000  (represented as fraction f_num/f_den)
	// For the two-pool V2 arbitrage, the standard analytical optimal input is:
	//
	//   optimalIn = (sqrt(f^2 * rA1 * rB0 * rA0 * rB1) - rA0 * (f * rB0 + rB1))
	//              / (f^2 * rB0 + f * rB1)
	//
	// Simplified (same fee on both pools, f = (10000-feeBps)/10000):
	//   numerator   = f * sqrt(rA0 * rA1 * rB0 * rB1) - rA0 * rB1
	//   denominator = f * rB0 + rB1
	//   optimalIn   = numerator / denominator
	//
	// (The f^2 in the full formula is absorbed because both pools share the same fee.)

	f := big.NewInt(int64(10000 - feeBps))

	// sqrtAll = sqrt(rA0 * rA1 * rB0 * rB1)
	// Compute as sqrt(rA0*rA1) * sqrt(rB0*rB1) to reduce overflow risk.
	prodA := new(big.Int).Mul(rA0, rA1)
	sqrtA := new(big.Int).Sqrt(prodA)

	prodB := new(big.Int).Mul(rB0, rB1)
	sqrtB := new(big.Int).Sqrt(prodB)

	sqrtAll := new(big.Int).Mul(sqrtA, sqrtB)

	// numerator = f * sqrtAll / 10000 - rA0 * rB1 / (f * rB0 + rB1)
	// To avoid precision loss, compute with common denominator:
	//   numerator_raw = f * sqrtAll * (f * rB0 + rB1) - rA0 * rB1 * 10000
	//   denominator_raw = 10000 * (f * rB0 + rB1)
	//   optimalIn = numerator_raw / denominator_raw

	// denom_inner = f * rB0 + rB1 * 10000 / 10000 ... let's keep it simpler:
	// denominator = f * rB0 / 10000 + rB1
	// But to avoid losing precision, scale everything by 10000.

	// f_rB0 = f * rB0  (still scaled by 10000)
	fRB0 := new(big.Int).Mul(f, rB0)

	// denominator_scaled = f * rB0 + rB1 * 10000  (all in 10000-scale)
	rB1Scaled := new(big.Int).Mul(rB1, new(big.Int).Set(bps10000))
	denominator := new(big.Int).Add(fRB0, rB1Scaled)

	if denominator.Sign() <= 0 {
		return new(big.Int)
	}

	// numerator_scaled = f * sqrtAll - rA0 * 10000  (rA0 * 10000 to match f * sqrtAll scale)
	fSqrtAll := new(big.Int).Mul(f, sqrtAll)
	rA0Scaled := new(big.Int).Mul(rA0, new(big.Int).Set(bps10000))
	numerator := new(big.Int).Sub(fSqrtAll, rA0Scaled)

	if numerator.Sign() <= 0 {
		// No profitable arbitrage exists
		return new(big.Int)
	}

	// optimalIn = numerator_scaled * 10000 / denominator_scaled
	// The extra *10000 cancels the scaling in the denominator.
	numeratorFinal := new(big.Int).Mul(numerator, new(big.Int).Set(bps10000))
	optimalIn := new(big.Int).Div(numeratorFinal, denominator)

	// Cap at 10% of smaller reserve to avoid excessive price impact
	minReserve := new(big.Int).Set(rA0)
	if rB0.Cmp(minReserve) < 0 {
		minReserve.Set(rB0)
	}
	maxTrade := new(big.Int).Div(minReserve, bigTen)

	if maxTrade.Sign() > 0 && optimalIn.Cmp(maxTrade) > 0 {
		optimalIn.Set(maxTrade)
	}

	if optimalIn.Sign() <= 0 {
		return new(big.Int)
	}

	return optimalIn
}

//  Helpers — power of 10 lookup

// pow10 returns 10^exp as a new *big.Int. Handles exp=0 (returns 1).
func pow10(exp uint8) *big.Int {
	return new(big.Int).Exp(bigTen, big.NewInt(int64(exp)), nil)
}
