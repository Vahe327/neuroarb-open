use alloy::primitives::{Address, U256};
use rust_decimal::Decimal;
use std::collections::HashMap;
use tracing::{debug, trace};

use crate::chain::constants::gas_limit_for_hops;
use crate::chain::simulation::simulate_swap;
use crate::types::*;

/// Evaluate a route with given reserves, finding the optimal flash amount
/// via multi-start ternary search. Returns an opportunity if profitable.
pub fn evaluate_route(
    route: &Route,
    pools: &[PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
    avax_price_usd: Decimal,
    base_fee: U256,
    min_profit_usd: Decimal,
    phantom_cap_usd: Decimal,
) -> Result<Opportunity, &'static str> {
    evaluate_route_indexed(
        route,
        pools,
        None,
        reserves,
        avax_price_usd,
        base_fee,
        min_profit_usd,
        phantom_cap_usd,
    )
}

/// Evaluate with pre-built pool index for O(1) lookup instead of O(n) linear scan.
pub fn evaluate_route_indexed(
    route: &Route,
    pools: &[PoolInfo],
    pool_map: Option<&HashMap<u64, usize>>, // pool_index → position in pools array
    reserves: &HashMap<u64, ReserveData>,
    avax_price_usd: Decimal,
    base_fee: U256,
    min_profit_usd: Decimal,
    phantom_cap_usd: Decimal,
) -> Result<Opportunity, &'static str> {
    // Quick validation: all pools must have reserves
    let pool_infos: Vec<&PoolInfo> = if let Some(map) = pool_map {
        // O(1) HashMap lookup per pool
        route
            .pool_indices
            .iter()
            .filter_map(|idx| map.get(idx).and_then(|&pos| pools.get(pos)))
            .collect()
    } else {
        // Fallback: O(n) linear search (slow!)
        route
            .pool_indices
            .iter()
            .filter_map(|idx| pools.iter().find(|p| p.index == *idx))
            .collect()
    };

    if pool_infos.len() != route.pool_indices.len() {
        trace!(route = %route.label, have = pool_infos.len(), need = route.pool_indices.len(), "rejected: missing pool");
        return Err("missing_pool");
    }

    let route_reserves: Vec<&ReserveData> = route
        .pool_indices
        .iter()
        .filter_map(|idx| reserves.get(idx))
        .collect();

    if route_reserves.len() != route.pool_indices.len() {
        trace!(route = %route.label, have = route_reserves.len(), need = route.pool_indices.len(), "rejected: missing reserves");
        return Err("missing_reserves");
    }

    // Check all pools have liquidity
    for (i, (pool, res)) in pool_infos.iter().zip(route_reserves.iter()).enumerate() {
        if !res.has_liquidity(pool.pool_type) {
            trace!(
                route = %route.label,
                pool_idx = pool.index,
                pool_type = ?pool.pool_type,
                hop = i,
                r0 = %res.reserve0,
                r1 = %res.reserve1,
                liq = res.liquidity,
                sqrt = %res.sqrt_price_x96,
                "rejected: no liquidity"
            );
            return Err("no_liquidity");
        }
    }

    // Quick check: simulate with 5 sample amounts to see if any profit exists
    let sample_amounts = quick_check_amounts(&pool_infos, &route_reserves, &route.zero_for_one);
    let mut any_profitable = false;
    let mut diag_best_ratio: i64 = -10000; // track best out/in ratio in bps
    for &amount in &sample_amounts {
        if amount.is_zero() {
            continue;
        }
        let out = simulate_route(&pool_infos, &route_reserves, &route.zero_for_one, amount);
        if out > amount {
            any_profitable = true;
            break;
        }
        // Track how close we got (negative = loss)
        if !amount.is_zero() && !out.is_zero() {
            // ratio_bps = (out - amount) * 10000 / amount (can be negative)
            let ratio = if out >= amount {
                let diff = out - amount;
                if let Ok(r) = i64::try_from((diff * U256::from(10000u64)) / amount) {
                    r
                } else {
                    0
                }
            } else {
                let diff = amount - out;
                if let Ok(r) = i64::try_from((diff * U256::from(10000u64)) / amount) {
                    -(r)
                } else {
                    -10000
                }
            };
            if ratio > diag_best_ratio {
                diag_best_ratio = ratio;
            }
        }
    }

    if !any_profitable {
        // Log with trace; detector will log summary at info level
        trace!(
            route = %route.label,
            best_ratio_bps = diag_best_ratio,
            samples = sample_amounts.len(),
            "rejected: quick_check no profit"
        );
        return Err("quick_check_no_profit");
    }

    // Ternary search for optimal flash amount (multi-start with 2 regions)
    let (best_amount, best_profit) =
        match ternary_search_optimal(&pool_infos, &route_reserves, &route.zero_for_one) {
            Some(v) => v,
            None => {
                debug!(route = %route.label, "rejected: ternary search returned None");
                return Err("ternary_no_result");
            }
        };

    if best_profit.is_zero() {
        debug!(route = %route.label, "rejected: best_profit is zero after ternary");
        return Err("ternary_zero_profit");
    }

    // Phantom ratio check — real arbitrage rarely returns > 200% of flash amount.
    if best_profit > best_amount * U256::from(2u64) {
        debug!(
            route = %route.label,
            profit = %best_profit,
            amount = %best_amount,
            "rejected: phantom ratio > 200%"
        );
        return Err("phantom_ratio");
    }

    // Calculate USD profit
    let base_token = route.base_token;
    // Get correct decimals for base token (could be token0 or token1 of first pool)
    let decimals = if pool_infos[0].token0 == base_token {
        pool_infos[0].decimals0
    } else {
        pool_infos[0].decimals1
    };

    // Get base token price: if it's WAVAX use avax_price, if stablecoin use $1
    let token_price = get_base_token_price(base_token, avax_price_usd);
    let profit_usd = wei_to_usd(best_profit, decimals, token_price);

    // Gas cost in USD (always in AVAX terms, 18 decimals)
    let gas_limit = gas_limit_for_hops(route.num_hops as usize);
    let gas_cost_wei = U256::from(gas_limit) * base_fee;
    let gas_cost_usd = wei_to_usd(gas_cost_wei, 18, avax_price_usd); // gas is always in AVAX

    let net_profit_usd = profit_usd - gas_cost_usd;

    // Phantom profit check
    if net_profit_usd > phantom_cap_usd {
        debug!(route = %route.label, net = %net_profit_usd, cap = %phantom_cap_usd, "rejected: phantom cap exceeded");
        return Err("phantom_cap");
    }

    // Min profit check
    if net_profit_usd < min_profit_usd {
        // Only log near-profitable routes (>10% of min) to avoid flood
        let near_threshold = min_profit_usd * Decimal::new(1, 1);
        if profit_usd > near_threshold {
            let min_val = min_profit_usd;
            debug!(
                route = %route.label,
                profit_usd = %profit_usd,
                gas_usd = %gas_cost_usd,
                net = %net_profit_usd,
                min_profit_threshold = %min_val,
                near_threshold = %near_threshold,
                best_profit_wei = %best_profit,
                best_amount_wei = %best_amount,
                decimals = decimals,
                token_price = %token_price,
                "rejected: below min_profit (NEAR)"
            );
        }
        return Err("below_min_profit");
    }

    // Build swap steps for on-chain execution
    let steps: Vec<SwapStep> = route
        .pool_indices
        .iter()
        .zip(route.zero_for_one.iter())
        .map(|(&pidx, &zfo)| SwapStep {
            pool_index: pidx,
            zero_for_one: zfo,
            amount_out_min: U256::ZERO, // set during preflight
        })
        .collect();

    // Calculate 70% of expected profit as minProfit
    let min_profit_wei = best_profit * U256::from(70u64) / U256::from(100u64);

    Ok(Opportunity {
        id: uuid::Uuid::new_v4().to_string(),
        route_index: route.index,
        route_label: route.label.clone(),
        flash_token: base_token,
        flash_amount: best_amount,
        flash_source: FlashSource::Balancer, // default, will be set by executor
        flash_pool: None,
        flash_fee_bps: 0,
        steps,
        expected_profit: best_profit,
        profit_usd,
        gas_cost_usd,
        net_profit_usd,
        min_profit: min_profit_wei,
        block_number: 0,
        detected_at: chrono::Utc::now(),
    })
}

/// Simulate the full route forward: flash_amount → final_amount.
pub fn simulate_route(
    pools: &[&PoolInfo],
    reserves: &[&ReserveData],
    zero_for_one: &[bool],
    flash_amount: U256,
) -> U256 {
    let mut current = flash_amount;
    for i in 0..pools.len() {
        match simulate_swap(pools[i], reserves[i], current, zero_for_one[i]) {
            Some(out) => current = out,
            None => return U256::ZERO,
        }
    }
    current
}

/// Get the effective input reserve for a pool, handling all pool types.
/// For V2/Solidly: returns the input-side reserve (reserve0 or reserve1).
/// For V3/Algebra: derives available input from liquidity and sqrtPriceX96.
/// For TraderJoe LB: returns reserve_x or reserve_y.
fn get_input_reserve(pool: &PoolInfo, reserves: &ReserveData, zero_for_one: bool) -> U256 {
    match pool.pool_type {
        PoolType::UniswapV2 | PoolType::Solidly | PoolType::BalancerV3 | PoolType::Fluid => {
            if zero_for_one {
                reserves.reserve0
            } else {
                reserves.reserve1
            }
        }
        PoolType::UniswapV3 | PoolType::Algebra => {
            // Derive approximate available input amount from liquidity and sqrtPriceX96.
            // This gives the amount of input token that can be swapped within the current
            // tick range before crossing a tick boundary.
            let q96 = U256::from(1u128) << 96;
            let liquidity = U256::from(reserves.liquidity);
            let sqrt_price = reserves.sqrt_price_x96;

            if liquidity.is_zero() || sqrt_price.is_zero() {
                return U256::ZERO;
            }

            if zero_for_one {
                // Swapping token0 → token1: available token0 in current tick ≈ L * Q96 / sqrtP
                (liquidity * q96) / sqrt_price
            } else {
                // Swapping token1 → token0: available token1 in current tick ≈ L * sqrtP / Q96
                (liquidity * sqrt_price) / q96
            }
        }
        PoolType::TraderJoeLB => {
            if zero_for_one {
                reserves.reserve_x
            } else {
                reserves.reserve_y
            }
        }
    }
}

/// Multi-start ternary search to find optimal flash loan amount.
///
/// Flash loan amount is bounded by the OUTPUT reserve of the first pool (what the pool can give us).
/// We search up to 95% of the output reserve — the AMM price impact naturally limits profitable size.
/// Uses 4 geometrically-spaced regions to cover 6 orders of magnitude (from $1 to $1M equivalent).
fn ternary_search_optimal(
    pools: &[&PoolInfo],
    reserves: &[&ReserveData],
    zero_for_one: &[bool],
) -> Option<(U256, U256)> {
    // Use pool-type-aware reserve lookup for first pool.
    let first_input_reserve = get_input_reserve(pools[0], reserves[0], zero_for_one[0]);

    if first_input_reserve.is_zero() {
        return None;
    }

    // Upper bound: 95% of first pool's input reserve.
    // The AMM math handles the rest — at some point more input = negative profit.
    // For flash loans (Balancer/Aave), the source has much more liquidity than any pool,
    // so the bottleneck is always the AMM pools, not the flash source.
    let upper = first_input_reserve * U256::from(95u64) / U256::from(100u64);

    // Lower bound: something meaningful (avoid dust).
    // 0.001% of reserve — for a pool with 10K WAVAX this is 0.1 WAVAX ≈ $2.
    let lower = first_input_reserve / U256::from(100_000u64);

    if upper <= lower {
        return None;
    }

    // 4 geometrically-spaced regions covering the full range.
    // This ensures we don't miss the optimal whether it's at 0.01% or 80% of reserve.
    //   Region 1: 0.001% - 0.1%   (micro amounts, deep stablecoin arb)
    //   Region 2: 0.1%   - 3%     (small/medium)
    //   Region 3: 3%     - 20%    (medium/large)
    //   Region 4: 20%    - 95%    (large, max extraction)
    let boundaries = [
        lower,
        first_input_reserve / U256::from(1_000u64), // 0.1%
        first_input_reserve * U256::from(3u64) / U256::from(100u64), // 3%
        first_input_reserve / U256::from(5u64),     // 20%
        upper,                                      // 95%
    ];

    let mut best_amount = U256::ZERO;
    let mut best_profit = U256::ZERO;

    for i in 0..4 {
        let lo = boundaries[i];
        let hi = boundaries[i + 1];
        if hi <= lo {
            continue;
        }
        if let Some((amt, profit)) = ternary_search_region(pools, reserves, zero_for_one, lo, hi) {
            if profit > best_profit {
                best_amount = amt;
                best_profit = profit;
            }
        }
    }

    if best_profit.is_zero() {
        None
    } else {
        Some((best_amount, best_profit))
    }
}

fn ternary_search_region(
    pools: &[&PoolInfo],
    reserves: &[&ReserveData],
    zero_for_one: &[bool],
    mut low: U256,
    mut high: U256,
) -> Option<(U256, U256)> {
    let mut best_amount = U256::ZERO;
    let mut best_profit = U256::ZERO;

    // Also test the boundaries themselves — optimal could be near edges
    for &test_amount in &[low, high] {
        if test_amount.is_zero() {
            continue;
        }
        let out = simulate_route(pools, reserves, zero_for_one, test_amount);
        if out > test_amount {
            let p = out - test_amount;
            if p > best_profit {
                best_profit = p;
                best_amount = test_amount;
            }
        }
    }

    // 30 iterations: converges to range / 3^30 ≈ range / 2e14 precision
    for _ in 0..30 {
        if high <= low + U256::from(1000u64) {
            break;
        }

        let third = (high - low) / U256::from(3u64);
        let m1 = low + third;
        let m2 = high - third;

        let out1 = simulate_route(pools, reserves, zero_for_one, m1);
        let out2 = simulate_route(pools, reserves, zero_for_one, m2);

        let profit1 = if out1 > m1 { out1 - m1 } else { U256::ZERO };
        let profit2 = if out2 > m2 { out2 - m2 } else { U256::ZERO };

        if profit1 > best_profit {
            best_profit = profit1;
            best_amount = m1;
        }
        if profit2 > best_profit {
            best_profit = profit2;
            best_amount = m2;
        }

        if profit1 < profit2 {
            low = m1;
        } else {
            high = m2;
        }
    }

    if best_profit.is_zero() {
        None
    } else {
        Some((best_amount, best_profit))
    }
}

/// Generate quick-check sample amounts from the first pool's reserves.
fn quick_check_amounts(
    pools: &[&PoolInfo],
    reserves: &[&ReserveData],
    zero_for_one: &[bool],
) -> Vec<U256> {
    // Use pool-type-aware reserve lookup for first pool
    let first_reserve = get_input_reserve(pools[0], reserves[0], zero_for_one[0]);

    if first_reserve.is_zero() {
        return vec![];
    }

    vec![
        first_reserve / U256::from(100_000u64), // 0.001%
        first_reserve / U256::from(10_000u64),  // 0.01%
        first_reserve / U256::from(1_000u64),   // 0.1%
        first_reserve / U256::from(100u64),     // 1%
        first_reserve / U256::from(10u64),      // 10%
        first_reserve / U256::from(3u64),       // 33%
        first_reserve * U256::from(80u64) / U256::from(100u64), // 80%
    ]
}

/// Convert wei amount to USD using token decimals and price.
pub fn wei_to_usd(amount: U256, decimals: u8, token_price_usd: Decimal) -> Decimal {
    // Avoid 10u64.pow(decimals) which panics when decimals >= 20
    // because 10^20 > u64::MAX (~1.8e19). Build the divisor via Decimal multiplication
    // which safely handles up to 28 digits of precision.
    let divisor = decimal_pow10(decimals);
    let amount_dec = u256_to_decimal(amount);
    (amount_dec / divisor) * token_price_usd
}

/// Get the USD price for a base token.
/// WAVAX → avax_price_usd, stablecoins → $1, major tokens → estimated prices,
/// others → $1 as conservative fallback.
pub fn get_base_token_price(token: Address, avax_price_usd: Decimal) -> Decimal {
    let token_lower = format!("{}", token).to_lowercase();

    // WAVAX
    if token_lower == "0xb31f66aa3c1e785363f0875a1b74e27b85fd66c7" {
        return avax_price_usd;
    }

    // Stablecoins (USDC, USDC.e, USDT, USDT.e, DAI.e, FRAX, MAI, MIM)
    let stablecoins = [
        "0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e", // USDC
        "0xa7d7079b0fead91f3e65f86e8915cb59c1a4c664", // USDC.e
        "0x9702230a8ea53601f5cd2dc00fdbc13d4df4a8c7", // USDT
        "0xc7198437980c041c805a1edcba50c1ce5db95118", // USDT.e
        "0xd586e7f844cea2f87f50152665bcbc2c279d8d70", // DAI.e
        "0xd24c2ad096400b6fbcd2ad8b24e7acbc21a1da64", // FRAX
        "0x5c49b268c9841aff1cc3b0a418ff5c3442ee3f3b", // MAI
        "0x130966628846bfd36ff31a822705796e8cb8c18d", // MIM
    ];
    for &sc in &stablecoins {
        if token_lower == sc {
            return Decimal::ONE;
        }
    }

    // Proper price mapping for major non-stablecoin, non-WAVAX base tokens.
    // WETH.e and WBTC.e differ from the AVAX price by orders of magnitude.

    // WETH.e — conservative $3500
    if token_lower == "0x49d5c2bdffac6ce2bfdb6640f4f80f226bc10bab" {
        return Decimal::new(3500, 0);
    }

    // WBTC.e — conservative $90,000
    if token_lower == "0x50b7545627a5162f82a992c33b87adc75187b218" {
        return Decimal::new(90000, 0);
    }

    // BTC.b — conservative $90,000
    if token_lower == "0x152b9d0fdc40c096de345826220927edbee18f71" {
        return Decimal::new(90000, 0);
    }

    // sAVAX (staked AVAX, Benqi) — ~5% premium over AVAX
    if token_lower == "0x2b2c81e08f1af8835a78bb2a90ae924ace0ea4be" {
        return avax_price_usd * Decimal::new(105, 2);
    }

    // ggAVAX (GoGoPool staked AVAX) — ~5% premium over AVAX
    if token_lower == "0xa25eaf2906fa1a3a13edac9b9657108af7b703e3" {
        return avax_price_usd * Decimal::new(105, 2);
    }

    // For other tokens (JOE, QI, PNG, GMX, etc.) — most are $0.01-$5.
    // Use $1 as a conservative fallback. This is safe because:
    // - Using avax_price ($25-40) for a $0.05 token would overestimate profit by 500-800x
    // - $1 may underestimate slightly for expensive tokens but won't cause phantom profits
    // - The min_profit_usd threshold will correctly filter marginal opportunities
    Decimal::ONE
}

/// Compute 10^exp as Decimal without overflowing u64.
/// For exp <= 18, uses u64::pow directly. For exp > 18, builds via repeated multiplication.
/// Returns Decimal::MAX for exp > 28 (Decimal's max precision), which effectively zeroes
/// the converted amount — a safe fallback for absurdly high decimal tokens.
fn decimal_pow10(exp: u8) -> Decimal {
    if exp <= 18 {
        // 10^18 = 1_000_000_000_000_000_000 fits in u64
        Decimal::from(10u64.pow(exp as u32))
    } else if exp <= 28 {
        // Build in two steps: 10^18 * 10^(exp-18)
        let base = Decimal::from(10u64.pow(18));
        let rest = Decimal::from(10u64.pow((exp - 18) as u32));
        base * rest
    } else {
        // Decimal can't represent 10^29+; return MAX to effectively zero the result
        Decimal::MAX
    }
}

/// Convert U256 to Decimal (lossy for very large numbers, but fine for practical amounts).
fn u256_to_decimal(val: U256) -> Decimal {
    // U256 can be huge; Decimal handles up to 96 bits of mantissa.
    // For practical arb amounts (< 10^30), this is fine.
    let s = val.to_string();
    Decimal::from_str_exact(&s).unwrap_or_default()
}
