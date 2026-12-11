use alloy::primitives::{Address, U256};
use rust_decimal::Decimal;
use std::str::FromStr;

use crate::types::{PoolInfo, PoolType, ReserveData};

use super::builder::{
    addr, SONIC_AXLUSDC, SONIC_EURC, SONIC_FRXUSD, SONIC_SCUSD, SONIC_STS, SONIC_USDC, SONIC_USDT,
    SONIC_WOS,
};

//  CONSTANTS

/// Q96 = 2^96, used in Uniswap V3 sqrtPriceX96 fixed-point math.
pub(crate) const Q96: U256 = U256::from_limbs([0, 0x1_0000_0000, 0, 0]); // 2^96

/// 10000 as U256 for basis point arithmetic.
pub(crate) const BPS_10000: U256 = U256::from_limbs([10000, 0, 0, 0]);

/// 1_000_000 as U256 for V3 fee arithmetic (fee is in parts per million).
pub(crate) const FEE_DENOM: U256 = U256::from_limbs([1_000_000, 0, 0, 0]);

/// Minimum Solidly stable pool reserve in wei (1e18 = 1.0 token).
/// Below this, Newton's method has extreme rounding errors causing K-check failures.
pub(crate) const MIN_SOLIDLY_STABLE_RESERVE: U256 =
    U256::from_limbs([1_000_000_000_000_000_000u64, 0, 0, 0]); // 1e18

/// 1e18 as U256 for Solidly stable math normalization.
pub(crate) const E18: U256 = U256::from_limbs([1_000_000_000_000_000_000u64, 0, 0, 0]);

/// Default Algebra (SwapX) pool fee in parts per million when dynamic fee is unavailable.
/// 3000 ppm = 0.3%.
pub(crate) const DEFAULT_ALGEBRA_FEE_PPM: u32 = 3000;

/// Default V2 (SpookySwap/SpookyV2) pool fee in basis points on Sonic.
/// 20 bps = 0.2%.
pub(crate) const DEFAULT_V2_FEE_BPS: u32 = 20;

/// Maximum percentage of actual V3 balance extractable as output (80%).
/// Conservative cap to avoid simulation errors near pool boundaries.
pub(crate) const V3_MAX_OUTPUT_PCT: u64 = 80;

/// Liquidity reduction per tick crossing in multi-tick V3 simulation (35%).
/// Conservative heuristic: assumes 35% of liquidity is removed at each tick boundary
/// to account for concentrated positions that may have expired or been withdrawn.
pub(crate) const V3_TICK_LIQUIDITY_REDUCTION_PCT: u64 = 35;

/// Maximum Newton-Raphson iterations for Solidly stable swap solver.
/// 64 iterations is more than sufficient for convergence with 256-bit integers;
/// the Solidity contract uses 255 but converges well within 20 iterations in practice.
pub(crate) const SOLIDLY_MAX_NEWTON_ITERATIONS: u32 = 64;

//  TOKEN CLASSIFICATION HELPERS

/// Set of known staked/LST tokens that cause phantom profit risk.
pub(crate) fn is_staked_token(token: Address) -> bool {
    let sts = addr(SONIC_STS);
    let wos = addr(SONIC_WOS);
    token == sts || token == wos
}

/// Returns true if address is a known stablecoin on Sonic.
pub(crate) fn is_stablecoin(token: Address) -> bool {
    let stables = [
        addr(SONIC_USDC),
        addr(SONIC_USDT),
        addr(SONIC_SCUSD),
        addr(SONIC_AXLUSDC),
        addr(SONIC_FRXUSD),
        addr(SONIC_EURC),
    ];
    stables.contains(&token)
}

//  AMM SIMULATION — POOL SWAP DISPATCHER

/// Simulate a single pool swap. Routes to the appropriate AMM math.
/// Returns None if the swap is invalid or would produce zero output.
pub(crate) fn simulate_pool_swap(
    pool: &PoolInfo,
    res: &ReserveData,
    zero_for_one: bool,
    amount_in: U256,
) -> Option<U256> {
    if amount_in.is_zero() {
        return None;
    }

    let out = match pool.pool_type {
        PoolType::V2 => {
            return sim_v2_swap(res, zero_for_one, amount_in, pool.fee);
        }
        PoolType::V3 => {
            // Shadow CL (Ramses fork) stores tick_spacing in pool.fee,
            // NOT the actual fee in PPM. Standard V3 fee tiers are {500, 3000, 10000}.
            // Shadow CL tick spacings are {1, 10, 50, 100, 200}.
            // Overlap at fee=100: SpookyV3 0.01% tier vs Shadow CL ts=100 (1% real fee).
            // Conservative approach: if fee is NOT a known standard V3 tier (500/3000/10000),
            // treat it as a tick_spacing and convert to approximate fee PPM.
            // fee=100 is treated as tick_spacing (safer: 1% fee > 0.01% fee prevents phantom).
            let fee_ppm = match pool.fee {
                500 | 3000 | 10000 => pool.fee, // Standard V3 fee tiers — use as-is
                1 => 100,                       // Shadow CL ts=1 → 0.01%
                10 => 450,                      // Shadow CL ts=10 → 0.045%
                50 => 3000,                     // Shadow CL ts=50 → 0.3%
                100 => 10000, // Shadow CL ts=100 → 1.0% (conservative: beats SpookyV3 0.01%)
                200 => 15000, // Shadow CL ts=200 → 1.5%
                other => {
                    // Unknown: if small (<500), likely tick_spacing; otherwise assume PPM
                    if other < 500 {
                        (other as u64 * 100).min(15000) as u32
                    } else {
                        other
                    }
                }
            };
            sim_v3_swap(res, zero_for_one, amount_in, fee_ppm)?
        }
        PoolType::Solidly => {
            if res.is_stable {
                return sim_solidly_stable_swap(pool, res, zero_for_one, amount_in, pool.fee);
            } else {
                return sim_v2_swap(res, zero_for_one, amount_in, pool.fee);
            }
        }
        PoolType::Algebra => {
            let fee = if res.dynamic_fee > 0 {
                res.dynamic_fee as u32
            } else if pool.fee > 0 {
                pool.fee
            } else {
                DEFAULT_ALGEBRA_FEE_PPM
            };
            sim_v3_swap(res, zero_for_one, amount_in, fee)?
        }
    };

    // Cap V3/Algebra output by actual token balance in the pool.
    if !out.is_zero() {
        let (actual_bal, virtual_res) = if zero_for_one {
            (res.actual_balance1, res.reserve1) // output is token1
        } else {
            (res.actual_balance0, res.reserve0) // output is token0
        };

        if !actual_bal.is_zero() {
            // Virtual reserves > 10x actual -> unreliable simulation
            if !virtual_res.is_zero() {
                let ten_x_bal = actual_bal * U256::from(10u64);
                if virtual_res > ten_x_bal {
                    return None;
                }
            }

            // Cap at V3_MAX_OUTPUT_PCT% of actual balance
            let max_extractable = actual_bal * U256::from(V3_MAX_OUTPUT_PCT) / U256::from(100u64);
            let capped = if out > max_extractable {
                max_extractable
            } else {
                out
            };

            // 5% safety margin for V3/Algebra
            let final_out = capped * U256::from(95u64) / U256::from(100u64);
            if final_out.is_zero() {
                return None;
            }
            return Some(final_out);
        }

        // No actual balance info; still apply 5% safety margin
        let final_out = out * U256::from(95u64) / U256::from(100u64);
        if final_out.is_zero() {
            return None;
        }
        return Some(final_out);
    }

    None
}

//  V2 SWAP (CONSTANT PRODUCT xy=k)

/// Simulate Uniswap V2 style swap (constant product).
/// fee_bps: fee in basis points (default 20 = 0.2%).
pub(crate) fn sim_v2_swap(
    res: &ReserveData,
    zero_for_one: bool,
    amount_in: U256,
    fee: u32,
) -> Option<U256> {
    let (reserve_in, reserve_out) = directional_reserves(res, zero_for_one)?;
    if reserve_in.is_zero() || reserve_out.is_zero() {
        return None;
    }

    let fee_bps: u64 = if fee > 0 {
        fee as u64
    } else {
        DEFAULT_V2_FEE_BPS as u64
    };
    let fee_factor = U256::from(10000u64 - fee_bps);
    let amount_in_fee = amount_in * fee_factor;

    let numerator = amount_in_fee * reserve_out;
    let denominator = reserve_in * BPS_10000 + amount_in_fee;

    if denominator.is_zero() {
        return None;
    }

    let amount_out = numerator / denominator;

    // Would drain the pool
    if amount_out >= reserve_out {
        return None;
    }

    if amount_out.is_zero() {
        return None;
    }

    Some(amount_out)
}

//  V3 SWAP (CONCENTRATED LIQUIDITY)

/// Simulate a Uniswap V3 / Shadow CL / Algebra concentrated liquidity swap.
/// fee: fee in parts per million (e.g. 3000 = 0.3%).
pub(crate) fn sim_v3_swap(
    res: &ReserveData,
    zero_for_one: bool,
    amount_in: U256,
    fee: u32,
) -> Option<U256> {
    if res.sqrt_price_x96.is_zero() || res.liquidity.is_zero() {
        return None;
    }

    // Apply fee
    let fee_clamped = (fee as u64).min(999_999); // prevent underflow if fee > 1M
    let fee_numer = FEE_DENOM - U256::from(fee_clamped);
    let amount_in_after_fee = amount_in * fee_numer / FEE_DENOM;
    if amount_in_after_fee.is_zero() {
        return None;
    }

    let sqrt_p = res.sqrt_price_x96;
    let l = res.liquidity;

    // Check if multi-tick simulation is needed (>2% of tick capacity)
    let use_multi_tick;
    if zero_for_one {
        // Capacity: L * Q96 / sqrtP
        let capacity = if sqrt_p.is_zero() {
            return None;
        } else {
            l * Q96 / sqrt_p
        };
        let threshold = capacity / U256::from(50u64); // 2%
        use_multi_tick = !threshold.is_zero() && amount_in_after_fee > threshold;
        // Reject if > 20% of tick capacity
        let cap_limit = capacity / U256::from(5u64); // 20%
        if !cap_limit.is_zero() && amount_in_after_fee > cap_limit {
            return None;
        }
    } else {
        // Capacity: L * sqrtP / Q96
        let capacity = l * sqrt_p / Q96;
        let threshold = capacity / U256::from(50u64); // 2%
        use_multi_tick = !threshold.is_zero() && amount_in_after_fee > threshold;
        let cap_limit = capacity / U256::from(5u64);
        if !cap_limit.is_zero() && amount_in_after_fee > cap_limit {
            return None;
        }
    }

    if use_multi_tick {
        return sim_v3_swap_multi_tick(sqrt_p, l, amount_in_after_fee, fee, zero_for_one);
    }

    // Single-tick fast path
    if zero_for_one {
        // amountSqrtP = amountInAfterFee * sqrtP / Q96
        let amount_sqrt_p = amount_in_after_fee * sqrt_p / Q96;
        let denom = l + amount_sqrt_p;
        if denom.is_zero() {
            return None;
        }

        // Ceiling division for newSqrtP: (L * sqrtP + denom - 1) / denom
        // Guard against overflow in L * sqrtP (pool too large for single-tick approximation).
        let numer_sqrt_p = match l.checked_mul(sqrt_p) {
            Some(v) => v,
            None => return None, // Pool too large for single-tick approximation
        };
        let new_sqrt_p = (numer_sqrt_p + denom - U256::from(1u64)) / denom;

        if new_sqrt_p >= sqrt_p {
            return None; // delta would be zero or negative
        }
        let delta_sqrt_p = sqrt_p - new_sqrt_p;
        let amount_out = l * delta_sqrt_p / Q96;
        if amount_out.is_zero() {
            return None;
        }
        Some(amount_out)
    } else {
        // oneForZero
        let delta_sqrt_p = amount_in_after_fee * Q96 / l;
        let new_sqrt_p = sqrt_p + delta_sqrt_p;
        if new_sqrt_p.is_zero() {
            return None;
        }

        let diff = new_sqrt_p - sqrt_p;
        if diff.is_zero() {
            return None;
        }
        let product_sqrt_p = match sqrt_p.checked_mul(new_sqrt_p) {
            Some(v) if !v.is_zero() => v,
            _ => return None,
        };
        let numerator = match l.checked_mul(diff).and_then(|v| v.checked_mul(Q96)) {
            Some(v) => v,
            None => return None,
        };
        let amount_out = numerator / product_sqrt_p;
        if amount_out.is_zero() {
            return None;
        }
        Some(amount_out)
    }
}

/// Multi-tick V3 simulation: conservative 35% liquidity reduction per tick crossing.
/// Max 5 crossings. If >20% remaining after max crossings, returns None.
pub(crate) fn sim_v3_swap_multi_tick(
    sqrt_price_x96: U256,
    liquidity: U256,
    amount_in_after_fee: U256,
    fee: u32,
    zero_for_one: bool,
) -> Option<U256> {
    let mut remaining = amount_in_after_fee;
    let mut total_out = U256::ZERO;
    let mut cur_sqrt_p = sqrt_price_x96;
    let mut cur_l = liquidity;

    let tick_spacing = v3_tick_spacing_from_fee(fee);
    const MAX_CROSSINGS: usize = 5;

    for _ in 0..MAX_CROSSINGS {
        if remaining.is_zero() || cur_l.is_zero() {
            break;
        }

        let next_boundary_sqrt_p =
            v3_next_tick_boundary_sqrt_price(cur_sqrt_p, tick_spacing, zero_for_one);
        if next_boundary_sqrt_p.is_zero() {
            break;
        }

        let (amount_to_edge, out_to_edge) =
            v3_compute_step_amounts(cur_sqrt_p, next_boundary_sqrt_p, cur_l, zero_for_one);
        if amount_to_edge.is_zero() {
            break;
        }

        if remaining <= amount_to_edge {
            // Remaining fits within this tick
            if let Some(out) = v3_compute_swap_output(cur_sqrt_p, cur_l, remaining, zero_for_one) {
                total_out += out;
            }
            remaining = U256::ZERO;
            break;
        }

        total_out += out_to_edge;
        remaining -= amount_to_edge;

        // Cross tick: reduce liquidity by V3_TICK_LIQUIDITY_REDUCTION_PCT% (conservative heuristic)
        cur_sqrt_p = next_boundary_sqrt_p;
        let reduction = cur_l * U256::from(V3_TICK_LIQUIDITY_REDUCTION_PCT) / U256::from(100u64);
        cur_l = cur_l.saturating_sub(reduction);
    }

    // If >20% of original input remaining, reject as too speculative
    if !remaining.is_zero() {
        let twenty_pct = amount_in_after_fee / U256::from(5u64);
        if remaining > twenty_pct {
            return None;
        }
        // Small remainder: process with current (reduced) liquidity
        if !cur_l.is_zero() {
            if let Some(out) = v3_compute_swap_output(cur_sqrt_p, cur_l, remaining, zero_for_one) {
                total_out += out;
            }
        }
    }

    if total_out.is_zero() {
        None
    } else {
        Some(total_out)
    }
}

/// Estimate tick spacing from fee tier. Matches Go's v3TickSpacingFromFee.
pub(crate) fn v3_tick_spacing_from_fee(fee: u32) -> i32 {
    match fee {
        100 => 1,
        500 => 10,
        3000 => 60,
        10000 => 200,
        _ => {
            if fee <= 200 {
                1
            } else if fee <= 1000 {
                10
            } else if fee <= 5000 {
                60
            } else {
                200
            }
        }
    }
}

/// Compute sqrtPriceX96 at the next tick boundary.
/// Uses big.Int-compatible integer approximation matching Go exactly.
pub(crate) fn v3_next_tick_boundary_sqrt_price(
    cur_sqrt_p: U256,
    tick_spacing: i32,
    zero_for_one: bool,
) -> U256 {
    let ts = if tick_spacing <= 0 {
        60i64
    } else {
        tick_spacing as i64
    };
    let denom = 2_000_000i64;
    let shift = ts * 100;

    if zero_for_one {
        // Price decreasing: nextSqrtP = curSqrtP * (denom - shift) / denom
        let numer = denom - shift;
        if numer <= 0 {
            return U256::ZERO;
        }
        cur_sqrt_p * U256::from(numer as u64) / U256::from(denom as u64)
    } else {
        // Price increasing: nextSqrtP = curSqrtP * (denom + shift) / denom
        let numer = denom + shift;
        cur_sqrt_p * U256::from(numer as u64) / U256::from(denom as u64)
    }
}

/// Compute input/output amounts for moving from curSqrtP to targetSqrtP.
/// Returns (amount_in, amount_out). Matches Go's v3ComputeStepAmounts.
pub(crate) fn v3_compute_step_amounts(
    cur_sqrt_p: U256,
    target_sqrt_p: U256,
    l: U256,
    zero_for_one: bool,
) -> (U256, U256) {
    if cur_sqrt_p.is_zero() || target_sqrt_p.is_zero() || l.is_zero() {
        return (U256::ZERO, U256::ZERO);
    }

    if zero_for_one {
        // sqrtP decreasing: curSqrtP > targetSqrtP
        if cur_sqrt_p <= target_sqrt_p {
            return (U256::ZERO, U256::ZERO);
        }
        let diff = cur_sqrt_p - target_sqrt_p;
        let product = cur_sqrt_p * target_sqrt_p;
        if product.is_zero() {
            return (U256::ZERO, U256::ZERO);
        }
        // amountIn = L * Q96 * diff / (curSqrtP * targetSqrtP)
        let amount_in = l * diff * Q96 / product;
        // amountOut = L * diff / Q96
        let amount_out = l * diff / Q96;
        (amount_in, amount_out)
    } else {
        // oneForZero: sqrtP increasing
        if target_sqrt_p <= cur_sqrt_p {
            return (U256::ZERO, U256::ZERO);
        }
        let diff = target_sqrt_p - cur_sqrt_p;
        // amountIn = L * diff / Q96
        let amount_in = l * diff / Q96;
        // amountOut = L * Q96 * diff / (curSqrtP * targetSqrtP)
        let product = cur_sqrt_p * target_sqrt_p;
        if product.is_zero() {
            return (U256::ZERO, U256::ZERO);
        }
        let amount_out = l * diff * Q96 / product;
        (amount_in, amount_out)
    }
}

/// Compute swap output within a single tick range (no boundary crossing).
/// Matches Go's v3ComputeSwapOutput.
pub(crate) fn v3_compute_swap_output(
    sqrt_p: U256,
    l: U256,
    amount_in: U256,
    zero_for_one: bool,
) -> Option<U256> {
    if sqrt_p.is_zero() || l.is_zero() || amount_in.is_zero() {
        return None;
    }

    if zero_for_one {
        let amount_sqrt_p = amount_in * sqrt_p / Q96;
        let denom = l + amount_sqrt_p;
        if denom.is_zero() {
            return None;
        }
        // Guard against overflow in l * sqrt_p
        let l_sqrt_p = match l.checked_mul(sqrt_p) {
            Some(v) => v,
            None => return None, // Pool too large for single-tick approximation
        };
        let new_sqrt_p = l_sqrt_p / denom;
        if new_sqrt_p >= sqrt_p {
            return None;
        }
        let delta_sqrt_p = sqrt_p - new_sqrt_p;
        let amount_out = l * delta_sqrt_p / Q96;
        if amount_out.is_zero() {
            None
        } else {
            Some(amount_out)
        }
    } else {
        let delta_sqrt_p = amount_in * Q96 / l;
        let new_sqrt_p = sqrt_p + delta_sqrt_p;
        if new_sqrt_p.is_zero() || new_sqrt_p <= sqrt_p {
            return None;
        }
        let diff = new_sqrt_p - sqrt_p;
        let product_sqrt_p = sqrt_p * new_sqrt_p;
        if product_sqrt_p.is_zero() {
            return None;
        }
        let amount_out = l * diff * Q96 / product_sqrt_p;
        if amount_out.is_zero() {
            None
        } else {
            Some(amount_out)
        }
    }
}

//  SOLIDLY STABLE SWAP (x^3*y + y^3*x = k)

/// Simulate a Solidly stable pool swap using Newton-Raphson.
/// Matches Go's CalcSolidlyStableAmountOut from arbitrum_math.go exactly.
pub(crate) fn sim_solidly_stable_swap(
    pool: &PoolInfo,
    res: &ReserveData,
    zero_for_one: bool,
    amount_in: U256,
    fee: u32,
) -> Option<U256> {
    if res.reserve0.is_zero() || res.reserve1.is_zero() {
        return None;
    }

    // Skip stable pools with tiny reserves (K-check rounding errors)
    if res.reserve0 < MIN_SOLIDLY_STABLE_RESERVE || res.reserve1 < MIN_SOLIDLY_STABLE_RESERVE {
        return None;
    }

    let fee_bps: u64 = if fee > 0 {
        fee as u64
    } else {
        DEFAULT_V2_FEE_BPS as u64
    };
    if fee_bps >= 10000 {
        return None;
    }

    let (decimals_in, decimals_out) = if zero_for_one {
        (pool.decimals0, pool.decimals1)
    } else {
        (pool.decimals1, pool.decimals0)
    };
    let dec_in = if decimals_in == 0 { 18 } else { decimals_in };
    let dec_out = if decimals_out == 0 { 18 } else { decimals_out };

    let (reserve_in, reserve_out) = if zero_for_one {
        (res.reserve0, res.reserve1)
    } else {
        (res.reserve1, res.reserve0)
    };

    let amount_out = calc_solidly_stable_amount_out(
        amount_in,
        reserve_in,
        reserve_out,
        dec_in,
        dec_out,
        fee_bps,
    )?;

    // LST tokens (stS, wOS) have an internal exchange-rate vs wS that drifts upward
    // over time (staking rewards). The Solidly stable Newton-Raphson solver is optimistic
    // for near-1:1 pairs and overestimates output — apply an extra 5% haircut to account
    // for the exchange-rate drift and reduce phantom profit from LST routes.
    if is_staked_token(pool.token0) || is_staked_token(pool.token1) {
        let haircut = amount_out * U256::from(95u64) / U256::from(100u64);
        if haircut.is_zero() {
            return None;
        }
        return Some(haircut);
    }

    Some(amount_out)
}

/// Core Solidly stable swap math: x^3*y + y^3*x = k.
/// Uses Newton-Raphson to find output amount. All math in U256.
/// Matches Go's CalcSolidlyStableAmountOut exactly.
pub(crate) fn calc_solidly_stable_amount_out(
    amount_in: U256,
    reserve_in: U256,
    reserve_out: U256,
    decimals_in: u8,
    decimals_out: u8,
    fee_bps: u64,
) -> Option<U256> {
    if amount_in.is_zero() || reserve_in.is_zero() || reserve_out.is_zero() {
        return None;
    }
    if fee_bps >= 10000 {
        return None;
    }

    let scale_in = pow10_u256(decimals_in);
    let scale_out = pow10_u256(decimals_out);

    if scale_in.is_zero() || scale_out.is_zero() {
        return None;
    }

    // Normalize reserves to 1e18
    let x = reserve_in * E18 / scale_in;
    let y = reserve_out * E18 / scale_out;

    // Apply fee to input
    let fee_multiplier = U256::from(10000u64 - fee_bps);
    let amount_in_after_fee = amount_in * fee_multiplier / BPS_10000;

    // Normalize input to 1e18
    let dx = amount_in_after_fee * E18 / scale_in;
    if dx.is_zero() {
        return None;
    }

    // Current invariant value using solidly_f (matches Solidity's _f())
    let k = solidly_f(x, y);

    // New x after swap
    let new_x = x + dx;

    // Find new y using Newton-Raphson
    let new_y = solidly_get_y(new_x, k, y);

    // dy = y - newY (output in normalized 1e18 space)
    if new_y >= y {
        return None;
    }
    let dy = y - new_y;

    // De-normalize: amountOut = dy * 10^decimalsOut / e18
    let amount_out = dy * scale_out / E18;

    if amount_out.is_zero() || amount_out >= reserve_out {
        return None;
    }

    Some(amount_out)
}

/// Solidly _f(x0, y): x0*(y*y/1e18*y/1e18)/1e18 + (x0*x0/1e18*x0/1e18)*y/1e18
/// Division ordering matches Solidity to produce identical rounding.
pub(crate) fn solidly_f(x0: U256, y: U256) -> U256 {
    if x0.is_zero() || y.is_zero() {
        return U256::ZERO;
    }

    // term1 = x0 * (y*y/e18 * y/e18) / e18
    let yy = y * y / E18;
    let yyy = yy * y / E18;
    let term1 = x0 * yyy / E18;

    // term2 = (x0*x0/e18 * x0/e18) * y / e18
    let xx = x0 * x0 / E18;
    let xxx = xx * x0 / E18;
    let term2 = xxx * y / E18;

    term1 + term2
}

/// Solidly _d(x0, y): 3*x0*(y*y/1e18)/1e18 + (x0*x0/1e18*x0/1e18)
/// Derivative of solidly_f with respect to y.
pub(crate) fn solidly_d(x0: U256, y: U256) -> U256 {
    if x0.is_zero() {
        return U256::ZERO;
    }

    // term1 = 3 * x0 * (y*y/e18) / e18
    let yy = y * y / E18;
    let term1 = U256::from(3u64) * x0 * yy / E18;

    // term2 = x0*x0/e18 * x0/e18
    let xx = x0 * x0 / E18;
    let term2 = xx * x0 / E18;

    term1 + term2
}

/// Newton-Raphson solver: find y such that solidly_f(x0, y) = k.
/// Uses SOLIDLY_MAX_NEWTON_ITERATIONS iterations; converges when |y - y_prev| <= 1.
/// 64 iterations is more than sufficient — the Solidity contract uses 255 but
/// convergence occurs well within 20 iterations in practice.
pub(crate) fn solidly_get_y(x0: U256, xy: U256, y_init: U256) -> U256 {
    if x0.is_zero() || y_init.is_zero() {
        return U256::ZERO;
    }

    let mut y = y_init;

    for _ in 0..SOLIDLY_MAX_NEWTON_ITERATIONS {
        let y_prev = y;
        let k = solidly_f(x0, y);
        let d = solidly_d(x0, y);

        if d.is_zero() {
            return y;
        }

        if k < xy {
            // Need to increase y
            let diff = xy - k;
            let dy = diff * E18 / d;
            y = y + dy;
        } else {
            // Need to decrease y
            let diff = k - xy;
            let dy = diff * E18 / d;
            if dy >= y {
                return y; // Would go negative
            }
            y = y - dy;
        }

        // Check convergence: |y - y_prev| <= 1
        let delta = if y > y_prev { y - y_prev } else { y_prev - y };
        if delta <= U256::from(1u64) {
            return y;
        }
    }

    y
}

//  HELPER FUNCTIONS

/// Get directional reserves: returns (reserve_in, reserve_out).
pub(crate) fn directional_reserves(res: &ReserveData, zero_for_one: bool) -> Option<(U256, U256)> {
    if zero_for_one {
        Some((res.reserve0, res.reserve1))
    } else {
        Some((res.reserve1, res.reserve0))
    }
}

/// Get the effective input reserve for a pool (pool-type-aware).
/// For V2/Solidly: returns the input-side reserve.
/// For V3/Algebra: derives from liquidity and sqrtPriceX96.
pub(crate) fn get_input_reserve(pool: &PoolInfo, res: &ReserveData, zero_for_one: bool) -> U256 {
    match pool.pool_type {
        PoolType::V2 | PoolType::Solidly => {
            if zero_for_one {
                res.reserve0
            } else {
                res.reserve1
            }
        }
        PoolType::V3 | PoolType::Algebra => {
            if res.liquidity.is_zero() || res.sqrt_price_x96.is_zero() {
                return U256::ZERO;
            }
            if zero_for_one {
                // token0 available: L * Q96 / sqrtP
                res.liquidity * Q96 / res.sqrt_price_x96
            } else {
                // token1 available: L * sqrtP / Q96
                res.liquidity * res.sqrt_price_x96 / Q96
            }
        }
    }
}

/// Get the per-hop safety divisor for a pool, accounting for LST, Solidly stable, and V3 fee tiers.
/// Matches Go's getSonicSafetyDivisorWithRes.
pub(crate) fn get_safety_divisor(pool: &PoolInfo, res: &ReserveData) -> u64 {
    // LST tokens: 0.5% per hop (divisor 200)
    if is_staked_token(pool.token0) || is_staked_token(pool.token1) {
        return 200;
    }

    if pool.pool_type == PoolType::Solidly {
        if res.is_stable {
            return 500; // Solidly stable: 0.2% per hop
        }
        return 200; // Solidly volatile: 0.5% per hop
    }

    // V3 and Algebra: adaptive margin based on fee tier
    if pool.pool_type == PoolType::V3 || pool.pool_type == PoolType::Algebra {
        let fee = if pool.pool_type == PoolType::Algebra && res.dynamic_fee > 0 {
            res.dynamic_fee as u32
        } else if pool.pool_type == PoolType::V3 {
            // Shadow CL stores tick_spacing, not fee PPM.
            // Convert using the same mapping as simulate_pool_swap.
            match pool.fee {
                500 | 3000 | 10000 => pool.fee,
                1 => 100,
                10 => 450,
                50 => 3000,
                100 => 10000,
                200 => 15000,
                other if other < 500 => (other as u64 * 100).min(15000) as u32,
                other => other,
            }
        } else {
            pool.fee
        };
        return PoolType::v3_safety_divisor_for_fee(fee);
    }

    // V2 default: 0.4% per hop (divisor 250)
    pool.pool_type.safety_divisor()
}

/// 10^exp as U256.
pub(crate) fn pow10_u256(exp: u8) -> U256 {
    let mut result = U256::from(1u64);
    for _ in 0..exp {
        result *= U256::from(10u64);
    }
    result
}

/// Convert wei amount to USD using token decimals and price.
/// Uses Decimal for all monetary math (never f64).
pub fn wei_to_usd(amount: U256, decimals: u8, token_price_usd: Decimal) -> Decimal {
    let divisor = decimal_pow10(decimals);
    let amount_dec = u256_to_decimal(amount);
    (amount_dec / divisor) * token_price_usd
}

/// Compute 10^exp as Decimal without overflowing u64.
pub(crate) fn decimal_pow10(exp: u8) -> Decimal {
    if exp <= 18 {
        Decimal::from(10u64.pow(exp as u32))
    } else if exp <= 28 {
        let base = Decimal::from(10u64.pow(18));
        let rest = Decimal::from(10u64.pow((exp - 18) as u32));
        base * rest
    } else {
        Decimal::MAX
    }
}

/// Convert U256 to Decimal. Lossy for values exceeding Decimal's 96-bit mantissa,
/// but fine for practical arbitrage amounts (< 10^30).
pub(crate) fn u256_to_decimal(val: U256) -> Decimal {
    let s = val.to_string();
    Decimal::from_str(&s).unwrap_or(Decimal::ZERO)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::types::ReserveData;

    #[test]
    fn test_v2_swap_basic() {
        let res = ReserveData {
            pool_index: 0,
            success: true,
            reserve0: U256::from(1_000_000_000_000_000_000_000u128), // 1000 tokens (18 dec)
            reserve1: U256::from(1_000_000_000_000_000_000_000u128),
            block_timestamp_last: 0,
            sqrt_price_x96: U256::ZERO,
            tick: 0,
            liquidity: U256::ZERO,
            dynamic_fee: 0,
            actual_balance0: U256::ZERO,
            actual_balance1: U256::ZERO,
            is_stable: false,
            block_number: 0,
            last_update_ts: 0,
        };
        let amount_in = U256::from(1_000_000_000_000_000_000u128); // 1 token
        let out = sim_v2_swap(&res, true, amount_in, 20);
        assert!(out.is_some(), "V2 swap should produce output");
        let out_val = out.unwrap();
        assert!(out_val > U256::ZERO);
        assert!(out_val < amount_in); // less than input due to fee + price impact
    }

    #[test]
    fn test_v2_swap_drain_protection() {
        let res = ReserveData {
            pool_index: 0,
            success: true,
            reserve0: U256::from(100u64),
            reserve1: U256::from(100u64),
            block_timestamp_last: 0,
            sqrt_price_x96: U256::ZERO,
            tick: 0,
            liquidity: U256::ZERO,
            dynamic_fee: 0,
            actual_balance0: U256::ZERO,
            actual_balance1: U256::ZERO,
            is_stable: false,
            block_number: 0,
            last_update_ts: 0,
        };
        let huge_in = U256::from(1_000_000u64);
        let out = sim_v2_swap(&res, true, huge_in, 20);
        assert!(out.is_some());
    }

    #[test]
    fn test_solidly_f_basic() {
        let e18 = E18;
        let f = solidly_f(e18, e18);
        let expected = U256::from(2u64) * E18;
        assert_eq!(f, expected, "solidly_f(1e18, 1e18) should be 2e18");
    }

    #[test]
    fn test_pow10_u256() {
        assert_eq!(pow10_u256(0), U256::from(1u64));
        assert_eq!(pow10_u256(6), U256::from(1_000_000u64));
        assert_eq!(pow10_u256(18), U256::from(1_000_000_000_000_000_000u64));
    }

    #[test]
    fn test_wei_to_usd() {
        use rust_decimal::Decimal;
        let amount = U256::from(1_000_000_000_000_000_000u128); // 1e18 = 1 token
        let price = Decimal::new(2, 0); // $2 per token
        let usd = wei_to_usd(amount, 18, price);
        assert_eq!(usd, Decimal::new(2, 0));
    }

    #[test]
    fn test_decimal_pow10() {
        use rust_decimal::Decimal;
        assert_eq!(decimal_pow10(0), Decimal::ONE);
        assert_eq!(decimal_pow10(6), Decimal::from(1_000_000u64));
        assert_eq!(
            decimal_pow10(18),
            Decimal::from(1_000_000_000_000_000_000u64)
        );
    }
}
