use crate::types::{PoolInfo, PoolType, ReserveData};
use alloy::primitives::U256;

/// Simulate a swap through a pool, returning the output amount.
/// Replicates Go off-chain simulation for each pool type with safety margins.
/// All arithmetic uses U256 to match on-chain precision.
pub fn simulate_swap(
    pool: &PoolInfo,
    reserves: &ReserveData,
    amount_in: U256,
    zero_for_one: bool,
) -> Option<U256> {
    if amount_in.is_zero() {
        return None;
    }

    match pool.pool_type {
        PoolType::UniswapV2 | PoolType::BalancerV3 | PoolType::Fluid => {
            simulate_v2(pool, reserves, amount_in, zero_for_one)
        }
        PoolType::UniswapV3 => simulate_v3(pool, reserves, amount_in, zero_for_one),
        PoolType::Solidly => {
            if pool.is_stable {
                simulate_solidly_stable(pool, reserves, amount_in, zero_for_one)
            } else {
                simulate_v2(pool, reserves, amount_in, zero_for_one)
            }
        }
        PoolType::Algebra => simulate_algebra(pool, reserves, amount_in, zero_for_one),
        PoolType::TraderJoeLB => simulate_lb_multi_bin(pool, reserves, amount_in, zero_for_one),
    }
}

/// Uniswap V2 constant product: amountOut = (amountIn * (10000 - fee) * reserveOut) / (reserveIn * 10000 + amountIn * (10000 - fee))
/// fee=0 defaults to 30 bps; fee > 200 on V2 pool defaults to 30 (V3-scale fee on V2 pool).
fn simulate_v2(
    pool: &PoolInfo,
    reserves: &ReserveData,
    amount_in: U256,
    zero_for_one: bool,
) -> Option<U256> {
    let (reserve_in, reserve_out) = if zero_for_one {
        (reserves.reserve0, reserves.reserve1)
    } else {
        (reserves.reserve1, reserves.reserve0)
    };

    if reserve_in.is_zero() || reserve_out.is_zero() {
        return None;
    }

    // fee=0 defaults to 30 bps; V2 pools with fee > 200 are misconfigs (V3-scale fee), default to 30
    let fee_bps = if pool.fee == 0 {
        30u64
    } else if pool.fee > 200 {
        30u64
    } else {
        pool.fee as u64
    };

    let fee_complement = U256::from(10_000u64.saturating_sub(fee_bps));
    let amount_in_with_fee = amount_in * fee_complement;
    let numerator = amount_in_with_fee * reserve_out;
    let denominator: U256 = reserve_in * U256::from(10_000u64) + amount_in_with_fee;

    if denominator.is_zero() {
        return None;
    }

    let amount_out = numerator / denominator;

    // Safety margin
    let safety = U256::from(pool.pool_type.safety_divisor());
    let margin = amount_out / safety;
    let safe_out = amount_out.saturating_sub(margin);

    if safe_out.is_zero() || safe_out >= reserve_out {
        return None;
    }

    Some(safe_out)
}

/// Uniswap V3 simulation with single-tick math and multi-tick approximation.
/// Uses sqrtPriceX96 and liquidity for precise calculation.
/// Multi-tick: applies 35% liquidity reduction per tick crossing (matches Go).
fn simulate_v3(
    pool: &PoolInfo,
    reserves: &ReserveData,
    amount_in: U256,
    zero_for_one: bool,
) -> Option<U256> {
    if reserves.liquidity == 0 || reserves.sqrt_price_x96.is_zero() {
        return None;
    }

    let liquidity = U256::from(reserves.liquidity);
    let sqrt_price = reserves.sqrt_price_x96;
    let q96 = U256::from(1u128) << 96;

    // V3 fees are in hundredths of a bip (1e-6), e.g., 3000 = 0.30%
    let fee_ppm = pool.fee as u64;
    let fee_complement = U256::from(1_000_000u64.saturating_sub(fee_ppm));
    let effective_in = (amount_in * fee_complement) / U256::from(1_000_000u64);

    if effective_in.is_zero() {
        return None;
    }

    // Estimate how many ticks we'd cross based on input size vs liquidity
    // Use 20% of tick capacity as limit (Go: tickCapacityLimit = 0.20)
    let single_tick_capacity = if zero_for_one {
        // token0 capacity in current tick = liquidity / sqrtPrice * Q96
        if sqrt_price.is_zero() {
            return None;
        }
        (liquidity * q96) / sqrt_price
    } else {
        // token1 capacity in current tick = liquidity * sqrtPrice / Q96
        (liquidity * sqrt_price) / q96
    };

    let tick_limit = single_tick_capacity / U256::from(5u64); // 20% capacity limit

    if effective_in <= tick_limit {
        // Single-tick swap — exact math
        // pass actual balances instead of zeros
        simulate_v3_single_tick(
            liquidity,
            sqrt_price,
            q96,
            effective_in,
            zero_for_one,
            pool,
            &reserves.actual_balance0,
            &reserves.actual_balance1,
        )
    } else {
        // Reject swaps that exceed 20% of tick capacity (matches Go behavior).
        // Go returns nil for large inputs rather than attempting multi-tick simulation,
        // because multi-tick approximation diverges too much from on-chain execution.
        None
    }
}

/// Single-tick V3 swap (exact math).
/// ceiling division for sqrt_price_new in zeroForOne.
/// accepts actual balances for balance cap.
fn simulate_v3_single_tick(
    liquidity: U256,
    sqrt_price: U256,
    q96: U256,
    effective_in: U256,
    zero_for_one: bool,
    pool: &PoolInfo,
    actual_balance0: &U256,
    actual_balance1: &U256,
) -> Option<U256> {
    let amount_out: U256 = if zero_for_one {
        // token0 -> token1
        let numerator = liquidity * sqrt_price;
        let denom_add = (effective_in * sqrt_price) / q96;
        let denominator: U256 = liquidity + denom_add;
        if denominator.is_zero() {
            return None;
        }
        // ceiling division — (numerator + denominator - 1) / denominator
        let sqrt_price_new = (numerator + denominator - U256::from(1u64)) / denominator;
        if sqrt_price_new >= sqrt_price {
            return None;
        }
        let delta_sqrt = sqrt_price - sqrt_price_new;
        (liquidity * delta_sqrt) / q96
    } else {
        // token1 -> token0
        let delta_sqrt = (effective_in * q96) / liquidity;
        let sqrt_price_new = sqrt_price + delta_sqrt;
        let numerator = liquidity * q96 * delta_sqrt;
        let denominator: U256 = sqrt_price * sqrt_price_new;
        if denominator.is_zero() {
            return None;
        }
        numerator / denominator
    };

    if amount_out.is_zero() {
        return None;
    }

    // pass actual balances instead of zeros
    apply_v3_safety(
        amount_out,
        zero_for_one,
        pool,
        actual_balance0,
        actual_balance1,
    )
}

/// Apply safety margin and balance cap for V3 output.
/// apply Go's safety margins — 5% reduction, 80% balance cap, phantom pool detection.
fn apply_v3_safety(
    amount_out: U256,
    zero_for_one: bool,
    _pool: &PoolInfo,
    actual_balance0: &U256,
    actual_balance1: &U256,
) -> Option<U256> {
    // V3 safety reduction: 2% accounts for tick crossing slippage without killing real opps.
    let safe_out = amount_out * U256::from(98u64) / U256::from(100u64);

    if safe_out.is_zero() {
        return None;
    }

    // Cap by actual token balance in the pool
    let actual_balance = if zero_for_one {
        *actual_balance1
    } else {
        *actual_balance0
    };

    if !actual_balance.is_zero() {
        // phantom pool detection — if amount_out > 10x actual balance, pool is phantom
        let phantom_threshold = actual_balance * U256::from(10u64);
        if safe_out > phantom_threshold {
            return None;
        }

        // 80% balance cap (not 100%)
        let balance_cap = actual_balance * U256::from(80u64) / U256::from(100u64);
        if safe_out > balance_cap {
            return Some(balance_cap);
        }
    }

    Some(safe_out)
}

/// Solidly stable pool: x^3*y + y^3*x = k
/// Uses Newton's method to find the output amount (matches Go's simSolidlyStableSwap).
fn simulate_solidly_stable(
    pool: &PoolInfo,
    reserves: &ReserveData,
    amount_in: U256,
    zero_for_one: bool,
) -> Option<U256> {
    let (reserve_in, reserve_out) = if zero_for_one {
        (reserves.reserve0, reserves.reserve1)
    } else {
        (reserves.reserve1, reserves.reserve0)
    };

    if reserve_in.is_zero() || reserve_out.is_zero() {
        return None;
    }

    // Apply fee — default to 30 bps if fee is 0 (same as V2 default)
    let fee_bps = if pool.fee == 0 {
        30u64
    } else {
        pool.fee as u64
    };
    let effective_in = amount_in * U256::from(10_000u64 - fee_bps) / U256::from(10_000u64);

    // Scale to 18 decimals for precision
    let scale0 = U256::from(10u64).pow(U256::from(18 - pool.decimals0.min(18)));
    let scale1 = U256::from(10u64).pow(U256::from(18 - pool.decimals1.min(18)));

    let (scale_in, scale_out) = if zero_for_one {
        (scale0, scale1)
    } else {
        (scale1, scale0)
    };

    let x_old = reserve_in * scale_in;
    let y_old = reserve_out * scale_out;
    let x_new = (reserve_in + effective_in) * scale_in;

    // Compute invariant k = x^3*y + y^3*x using old reserves
    let k = compute_stable_k(x_old, y_old);

    // Newton's method to find y_new such that k(x_new, y_new) = k
    let mut y = y_old; // starting guess
    let precision = U256::from(1u64);

    for _ in 0..255 {
        let k_current = compute_stable_k(x_new, y);
        if k_current == k {
            break;
        }

        // f(y) = x_new^3 * y + y^3 * x_new - k
        // f'(y) = x_new^3 + 3 * y^2 * x_new
        // use overflow-safe computations for f_prime
        let x3 = compute_cube_safe(x_new);
        let y2 = compute_square_safe(y);
        let f_val = if k_current > k {
            k_current - k
        } else {
            k - k_current
        };

        // f_prime = x3 + 3 * y2 * x_new — use checked arithmetic
        let three_y2 = match y2.checked_mul(U256::from(3u64)) {
            Some(v) => v,
            None => {
                // Overflow: scale down y2 and x_new
                let y2_scaled = y2 / U256::from(1_000_000u64);
                let x_new_scaled = x_new / U256::from(1_000_000u64);
                let partial = y2_scaled * U256::from(3u64) * x_new_scaled;
                // f_prime is huge; use scaled delta
                let x3_scaled = compute_cube_safe(x_new / U256::from(1_000_000u64));
                let f_prime_scaled = x3_scaled + partial;
                if f_prime_scaled.is_zero() {
                    break;
                }
                // f_val also needs scaling: divide by 1e12 (two factors of 1e6)
                let f_val_scaled = f_val / U256::from(1_000_000_000_000u64);
                let delta = f_val_scaled / f_prime_scaled;
                if delta <= precision {
                    break;
                }
                if k_current > k {
                    y = y.saturating_sub(delta);
                } else {
                    y += delta;
                }
                continue;
            }
        };

        let f_prime = match three_y2.checked_mul(x_new) {
            Some(v) => x3 + v,
            None => {
                // Same overflow fallback
                let y2_scaled = y2 / U256::from(1_000_000u64);
                let x_new_scaled = x_new / U256::from(1_000_000u64);
                let partial = y2_scaled * U256::from(3u64) * x_new_scaled;
                let x3_scaled = compute_cube_safe(x_new / U256::from(1_000_000u64));
                let f_prime_scaled = x3_scaled + partial;
                if f_prime_scaled.is_zero() {
                    break;
                }
                let f_val_scaled = f_val / U256::from(1_000_000_000_000u64);
                let delta = f_val_scaled / f_prime_scaled;
                if delta <= precision {
                    break;
                }
                if k_current > k {
                    y = y.saturating_sub(delta);
                } else {
                    y += delta;
                }
                continue;
            }
        };

        if f_prime.is_zero() {
            break;
        }

        let delta = f_val / f_prime;
        if delta <= precision {
            break;
        }

        if k_current > k {
            y = y.saturating_sub(delta);
        } else {
            y += delta;
        }
    }

    if y >= y_old {
        return None;
    }

    let amount_out_scaled = y_old - y;
    let amount_out = amount_out_scaled / scale_out;

    let safety = U256::from(pool.pool_type.safety_divisor());
    let margin = amount_out / safety;
    let safe_out = amount_out.saturating_sub(margin);

    if safe_out.is_zero() || safe_out >= reserve_out {
        return None;
    }

    Some(safe_out)
}

/// Compute x^2 safely, returning U256::MAX on overflow (will trigger safe path in caller).
fn compute_square_safe(x: U256) -> U256 {
    match x.checked_mul(x) {
        Some(v) => v,
        None => U256::MAX,
    }
}

/// Compute x^3 safely with intermediate division to prevent overflow.
/// Returns x * x * x, or falls back to (x/1e6)^3 * 1e18 if overflow.
fn compute_cube_safe(x: U256) -> U256 {
    match x.checked_mul(x) {
        Some(x2) => {
            match x2.checked_mul(x) {
                Some(x3) => x3,
                None => {
                    // x^2 fits but x^3 doesn't: compute (x/1e6)^2 * x * 1e6
                    let scale = U256::from(1_000_000u64);
                    let x_s = x / scale;
                    x_s * x_s * x * scale
                }
            }
        }
        None => {
            // x^2 doesn't fit: (x/1e6)^3 * 1e18
            let scale = U256::from(1_000_000u64);
            let x_s = x / scale;
            let x_s3 = x_s * x_s * x_s;
            x_s3 * scale * scale * scale
        }
    }
}

/// Compute stable invariant k = x^3*y + y^3*x with overflow protection.
/// Uses checked_mul and falls back to scaled arithmetic if overflow occurs.
fn compute_stable_k(x: U256, y: U256) -> U256 {
    // Try direct: k = x^3*y + y^3*x = xy(x^2 + y^2)
    let xy = match x.checked_mul(y) {
        Some(v) => v,
        None => {
            // x*y overflows — scale both down by 1e9
            return compute_stable_k_scaled(x, y);
        }
    };

    let x2 = match x.checked_mul(x) {
        Some(v) => v,
        None => return compute_stable_k_scaled(x, y),
    };

    let y2 = match y.checked_mul(y) {
        Some(v) => v,
        None => return compute_stable_k_scaled(x, y),
    };

    let sum_sq = match x2.checked_add(y2) {
        Some(v) => v,
        None => return compute_stable_k_scaled(x, y),
    };

    match xy.checked_mul(sum_sq) {
        Some(v) => v,
        None => compute_stable_k_scaled(x, y),
    }
}

/// Scaled fallback for compute_stable_k when values are too large.
/// k = (x/s)^3 * (y/s) + (y/s)^3 * (x/s) where s=1e6
/// This loses some precision but prevents overflow.
fn compute_stable_k_scaled(x: U256, y: U256) -> U256 {
    let scale = U256::from(1_000_000u64);
    let xs = x / scale;
    let ys = y / scale;

    // (xs^3 * ys) + (ys^3 * xs)
    let xs2 = xs * xs;
    let ys2 = ys * ys;

    // Check if even scaled values overflow
    let term1 = match xs2.checked_mul(xs) {
        Some(xs3) => {
            match xs3.checked_mul(ys) {
                Some(v) => v,
                None => {
                    // Scale down more aggressively
                    let s2 = U256::from(1_000_000_000u64);
                    let xs2 = (x / s2) * (x / s2);
                    let ys2 = (y / s2) * (y / s2);
                    return (xs2 * (x / s2) * (y / s2)) + (ys2 * (y / s2) * (x / s2));
                }
            }
        }
        None => {
            let s2 = U256::from(1_000_000_000u64);
            let xs2 = (x / s2) * (x / s2);
            let ys2 = (y / s2) * (y / s2);
            return (xs2 * (x / s2) * (y / s2)) + (ys2 * (y / s2) * (x / s2));
        }
    };

    let term2 = match ys2.checked_mul(ys) {
        Some(ys3) => match ys3.checked_mul(xs) {
            Some(v) => v,
            None => {
                let s2 = U256::from(1_000_000_000u64);
                let xs_s = x / s2;
                let ys_s = y / s2;
                return (xs_s * xs_s * xs_s * ys_s) + (ys_s * ys_s * ys_s * xs_s);
            }
        },
        None => {
            let s2 = U256::from(1_000_000_000u64);
            let xs_s = x / s2;
            let ys_s = y / s2;
            return (xs_s * xs_s * xs_s * ys_s) + (ys_s * ys_s * ys_s * xs_s);
        }
    };

    term1 + term2
}

/// Algebra V3 — like V3 but with dynamic fee. Default fee 0 -> 3000.
fn simulate_algebra(
    pool: &PoolInfo,
    reserves: &ReserveData,
    amount_in: U256,
    zero_for_one: bool,
) -> Option<U256> {
    // if both dynamic_fee and pool.fee are 0, default to 3000 (0.30%)
    let effective_fee = if reserves.dynamic_fee > 0 {
        reserves.dynamic_fee as u32
    } else if pool.fee > 0 {
        pool.fee
    } else {
        3000u32
    };

    let mut temp_pool = pool.clone();
    temp_pool.fee = effective_fee;
    temp_pool.pool_type = PoolType::UniswapV3;

    simulate_v3(&temp_pool, reserves, amount_in, zero_for_one)
}

/// TraderJoe LB simulation — matches contract's getLBAmountOut() exactly.
///
/// The contract uses a simple LINEAR model within the active bin:
///   amountOut = amountIn * (10000 - binStep) / 10000 * reserveOut / reserveIn
///
/// This is NOT constant-product (x*y=k). LB bins trade at a fixed price;
/// output is linear in input, capped at reserveOut.
///
/// The previous multi-bin exponential pricing caused "Joe: K" reverts because
/// the off-chain calculation diverged from the on-chain contract's simulateRoute.
/// By matching the contract's formula exactly, simulation = on-chain.
fn simulate_lb_multi_bin(
    pool: &PoolInfo,
    reserves: &ReserveData,
    amount_in: U256,
    zero_for_one: bool,
) -> Option<U256> {
    if reserves.bin_step == 0 {
        return None;
    }

    // TraderJoe LB uses tokenX/tokenY (not token0/token1).
    // zeroForOne=true maps to swapForY=true (X→Y) because token0 is usually tokenX.
    let (reserve_in, reserve_out) = if zero_for_one {
        (reserves.reserve_x, reserves.reserve_y)
    } else {
        (reserves.reserve_y, reserves.reserve_x)
    };

    if reserve_in.is_zero() || reserve_out.is_zero() {
        return None;
    }

    // Fee: binStep is in basis points (e.g., 25 = 0.25%)
    // This matches the contract's getLBAmountOut exactly.
    let fee_bps = reserves.bin_step as u64;
    if fee_bps >= 10000 {
        return None;
    }

    // amountInAfterFee = amountIn * (10000 - feeBps) / 10000
    let fee_complement = U256::from(10000u64 - fee_bps);
    let amount_in_after_fee = (amount_in * fee_complement) / U256::from(10000u64);

    if amount_in_after_fee.is_zero() {
        return None;
    }

    // Linear pricing: amountOut = amountInAfterFee * reserveOut / reserveIn
    let amount_out = (amount_in_after_fee * reserve_out) / reserve_in;

    // Cap at reserveOut
    let amount_out = amount_out.min(reserve_out);

    if amount_out.is_zero() {
        return None;
    }

    // Safety margin: 2% reduction to account for variable fees and bin crossing
    // The contract's getLBAmountOut uses binStep as fee, but the real LB pool has
    // additional variable fees (baseFee + variableFee). The 2% margin covers this.
    let safety = U256::from(pool.pool_type.safety_divisor());
    let margin = amount_out / safety;
    let safe_out = amount_out.saturating_sub(margin);

    if safe_out.is_zero() {
        return None;
    }

    Some(safe_out)
}

/// Compute LB bin price: price = (1 + binStep/10000)^(id - center), scaled by 1e18.
/// Uses iterative multiplication for the power computation.
/// For exponent=0: price = 1e18.
/// For positive exponents: multiply iteratively.
/// For negative exponents: compute positive power then invert.
fn compute_lb_price(id: u32, center: u32, bin_step: u64, scale18: &U256) -> U256 {
    let exponent: i64 = id as i64 - center as i64;

    if exponent == 0 {
        return *scale18; // price = 1.0 * 1e18
    }

    let abs_exp = exponent.unsigned_abs();

    // For very large exponents, the price is either astronomically large or near-zero
    // Cap at reasonable range to prevent computation issues
    if abs_exp > 500_000 {
        if exponent > 0 {
            return U256::MAX; // Effectively infinite price
        } else {
            return U256::ZERO; // Effectively zero price
        }
    }

    // Compute (1 + binStep/10000)^abs_exp using fixed-point 1e18
    // ratio = (10000 + binStep) / 10000 per step
    // Use exponentiation by squaring in fixed-point
    let numerator_per_step = U256::from(10_000u64 + bin_step);
    let denom_per_step = U256::from(10_000u64);

    // result = scale18, and we multiply by (numerator/denom) for each bit of abs_exp
    let mut result = *scale18;
    let mut base_num = numerator_per_step;
    let base_den = denom_per_step;
    let mut exp = abs_exp;

    // Fast exponentiation by squaring in fixed-point:
    // We keep result scaled by 1e18. At each step we either multiply result by (base_num/base_den)
    // or square the base ratio.
    while exp > 0 {
        if exp & 1 == 1 {
            result = (result * base_num) / base_den;
            // Check for extreme values
            if result.is_zero() {
                return U256::ZERO;
            }
        }
        exp >>= 1;
        if exp > 0 {
            // Square the base ratio: base = base^2
            // (base_num/base_den)^2 = base_num^2 / base_den^2
            // To prevent overflow, reduce by GCD or divide intermediate
            // Since base_num and base_den grow, we normalize by dividing both by base_den
            // new ratio = (base_num * base_num) / (base_den * base_den)
            // Simplify: base_num = base_num * base_num / base_den, base_den stays
            // This keeps fixed-point at base_den scale
            let new_num = match base_num.checked_mul(base_num) {
                Some(v) => v / base_den,
                None => {
                    // Overflow in squaring: use intermediate division
                    let half = base_num / base_den;
                    let remainder = base_num % base_den;
                    // base_num^2 / base_den = half * base_num + remainder * base_num / base_den
                    let term1 = half * base_num;
                    let term2 = (remainder * base_num) / base_den;
                    term1 + term2
                }
            };
            base_num = new_num;
            // base_den stays the same (we already divided by one factor)
        }
    }

    if exponent > 0 {
        // Price > 1.0
        result
    } else {
        // Price < 1.0: invert. price = 1e18 * 1e18 / result
        if result.is_zero() {
            return U256::ZERO;
        }
        (*scale18 * *scale18) / result
    }
}
