use alloy::primitives::{Address, U256};
use rust_decimal::Decimal;
use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};
use tracing::{debug, trace};

use crate::chain::constants::BASE_FEE_FALLBACK_GWEI;
use crate::types::{PoolInfo, PrecomputedRoute, ReserveData, RouteStep, SwapStepParam};

use super::builder::{
    sonic_token_decimals, SONIC_LBTC, SONIC_SCETH, SONIC_SOLVBTC, SONIC_STS, SONIC_WBTC,
    SONIC_WETH, SONIC_WOS, SONIC_WS,
};

use super::amm_math::{
    get_input_reserve, get_safety_divisor, is_stablecoin, is_staked_token, pow10_u256,
    simulate_pool_swap as amm_simulate_pool_swap, wei_to_usd,
};

pub use super::price_cache::PriceCache;

//  SONIC OPPORTUNITY

/// A profitable arbitrage opportunity on Sonic.
#[derive(Debug, Clone)]
pub struct SonicOpportunity {
    /// Flash loan base token.
    pub flash_token: Address,
    /// Optimal flash loan amount in wei.
    pub flash_amount: U256,
    /// Swap steps for on-chain execution.
    pub steps: Vec<SwapStepParam>,
    /// Expected profit in flash token units (wei).
    pub expected_profit: U256,
    /// Expected profit in USD (after gas deduction).
    pub profit_usd: Decimal,
    /// Human-readable route label.
    pub route: String,
    /// Estimated gas usage.
    pub gas_estimate: u64,
    /// Route index in precomputed route table.
    pub route_index: u32,
    /// Pre-resolved flash source (set by validation loop to skip RPC in executor).
    pub resolved_flash_source: Option<u8>,
    /// Pre-resolved flash pool address.
    pub resolved_flash_pool: Option<Address>,
    /// Pre-resolved flash fee in bps.
    pub resolved_flash_fee_bps: Option<U256>,
    /// Pre-validated sim profit from executeWithoutCheck (skips re-sim in executor).
    pub validated_sim_profit: Option<U256>,
}

//  DIAGNOSTIC COUNTERS

/// Per-scan-cycle diagnostic counters for route evaluation.
/// Reset at the beginning of each scan cycle.
pub struct DiagCounters {
    pub missing_pool: AtomicU64,
    pub inactive: AtomicU64,
    pub dead_reserves: AtomicU64,
    pub v3_stale: AtomicU64,
    pub no_token_price: AtomicU64,
    pub flash_zero: AtomicU64,
    pub quick_check: AtomicU64,
    pub ternary: AtomicU64,
    pub flash_fee: AtomicU64,
    pub gas_cost: AtomicU64,
    pub dust_liq: AtomicU64,
    pub passed: AtomicU64,
    pub min_profit: AtomicU64,
    pub ternary_zero: AtomicU64,
    pub metadata_bad: AtomicU64,
    pub dup_pool: AtomicU64,
}

impl DiagCounters {
    pub fn new() -> Self {
        Self {
            missing_pool: AtomicU64::new(0),
            inactive: AtomicU64::new(0),
            dead_reserves: AtomicU64::new(0),
            v3_stale: AtomicU64::new(0),
            no_token_price: AtomicU64::new(0),
            flash_zero: AtomicU64::new(0),
            quick_check: AtomicU64::new(0),
            ternary: AtomicU64::new(0),
            flash_fee: AtomicU64::new(0),
            gas_cost: AtomicU64::new(0),
            dust_liq: AtomicU64::new(0),
            passed: AtomicU64::new(0),
            min_profit: AtomicU64::new(0),
            ternary_zero: AtomicU64::new(0),
            metadata_bad: AtomicU64::new(0),
            dup_pool: AtomicU64::new(0),
        }
    }

    pub fn reset(&self) {
        self.missing_pool.store(0, Ordering::Relaxed);
        self.inactive.store(0, Ordering::Relaxed);
        self.dead_reserves.store(0, Ordering::Relaxed);
        self.v3_stale.store(0, Ordering::Relaxed);
        self.no_token_price.store(0, Ordering::Relaxed);
        self.flash_zero.store(0, Ordering::Relaxed);
        self.quick_check.store(0, Ordering::Relaxed);
        self.ternary.store(0, Ordering::Relaxed);
        self.flash_fee.store(0, Ordering::Relaxed);
        self.gas_cost.store(0, Ordering::Relaxed);
        self.dust_liq.store(0, Ordering::Relaxed);
        self.passed.store(0, Ordering::Relaxed);
        self.min_profit.store(0, Ordering::Relaxed);
        self.ternary_zero.store(0, Ordering::Relaxed);
        self.metadata_bad.store(0, Ordering::Relaxed);
        self.dup_pool.store(0, Ordering::Relaxed);
    }
}

impl Default for DiagCounters {
    fn default() -> Self {
        Self::new()
    }
}

//  ROUTE EVALUATION

/// Gas base cost (flash loan overhead).
const GAS_BASE: u64 = 80_000;

/// Estimate gas for a route based on pool types.
pub fn estimate_gas(steps: &[RouteStep], pools: &HashMap<u64, PoolInfo>) -> u64 {
    let mut gas = GAS_BASE;
    for step in steps {
        let hop_gas = match pools.get(&step.pool_index) {
            Some(p) => p.pool_type.gas_per_hop(),
            None => 85_000, // unknown pool type fallback
        };
        gas += hop_gas;
    }
    gas
}

/// Gas limit for on-chain TX based on hop count. Matches Go's sonicGasLimitForHops.
pub fn gas_limit_for_hops(num_hops: usize) -> u64 {
    let limit = 500_000u64 + (num_hops as u64) * 800_000u64;
    if limit > 8_000_000 {
        8_000_000
    } else {
        limit
    }
}

/// Evaluate a single precomputed route against current reserves.
/// Returns a SonicOpportunity if profitable, or an error string for diagnostics.
pub fn evaluate_route(
    route: &PrecomputedRoute,
    pools: &HashMap<u64, PoolInfo>,
    reserves: &HashMap<u64, ReserveData>,
    price_cache: &PriceCache,
    sonic_price_usd: Decimal,
    base_fee_wei: U256,
    min_profit_usd: Decimal,
    phantom_cap_usd: Decimal,
    feem_gas_discount: Decimal,
    lst_profit_cap_usd: Decimal,
    diag: &DiagCounters,
) -> Result<SonicOpportunity, &'static str> {
    // Validate: all pools exist and have reserves
    let pool_infos: Vec<&PoolInfo> = route
        .steps
        .iter()
        .filter_map(|s| pools.get(&s.pool_index))
        .collect();

    if pool_infos.len() != route.steps.len() {
        diag.missing_pool.fetch_add(1, Ordering::Relaxed);
        debug!(
            route = %route.label,
            found = pool_infos.len(),
            required = route.steps.len(),
            "rejected: missing pool(s) in route"
        );
        return Err("missing_pool");
    }

    let route_reserves: Vec<&ReserveData> = route
        .steps
        .iter()
        .filter_map(|s| reserves.get(&s.pool_index))
        .collect();

    if route_reserves.len() != route.steps.len() {
        diag.dead_reserves.fetch_add(1, Ordering::Relaxed);
        return Err("missing_reserves");
    }

    // Check all pools have liquidity
    for (i, (pool, res)) in pool_infos.iter().zip(route_reserves.iter()).enumerate() {
        if !res.has_liquidity(pool.pool_type) {
            diag.dead_reserves.fetch_add(1, Ordering::Relaxed);
            trace!(
                route = %route.label,
                pool_idx = pool.index,
                hop = i,
                "rejected: no liquidity"
            );
            return Err("no_liquidity");
        }
    }

    // Check for duplicate pool indices (would cause reentrancy issues on-chain)
    {
        let mut seen_pools = [0u64; 4]; // max 4 hops
        for (i, step) in route.steps.iter().enumerate() {
            for j in 0..i {
                if seen_pools[j] == step.pool_index {
                    diag.dup_pool.fetch_add(1, Ordering::Relaxed);
                    return Err("dup_pool");
                }
            }
            if i < 4 {
                seen_pools[i] = step.pool_index;
            }
        }
    }

    // Quick check: sample at several fractions of first pool's input reserve
    let first_input_reserve = get_input_reserve(
        pool_infos[0],
        route_reserves[0],
        route.steps[0].zero_for_one,
    );
    if first_input_reserve.is_zero() {
        diag.dust_liq.fetch_add(1, Ordering::Relaxed);
        return Err("dust_liquidity");
    }

    let sample_fracs: [u64; 5] = [10000, 1000, 100, 10, 2];
    let mut found_any_profit = false;
    for &frac in &sample_fracs {
        let sample = first_input_reserve / U256::from(frac);
        if sample.is_zero() {
            continue;
        }
        let out = simulate_route_output(&pool_infos, &route_reserves, &route.steps, sample);
        if out > sample {
            found_any_profit = true;
            break;
        }
    }

    // Also try absolute amounts (0.1, 1, 10 units of base token)
    if !found_any_profit {
        let base_decimals = get_token_decimals(route.base_token);
        let dec_scale = pow10_u256(base_decimals);
        for &mult in &[1u64, 10, 100] {
            let sample = U256::from(mult) * dec_scale / U256::from(10u64);
            if sample.is_zero() || sample > first_input_reserve {
                continue;
            }
            let out = simulate_route_output(&pool_infos, &route_reserves, &route.steps, sample);
            if out > sample {
                found_any_profit = true;
                break;
            }
        }
    }

    if !found_any_profit {
        diag.quick_check.fetch_add(1, Ordering::Relaxed);
        return Err("quick_check_no_profit");
    }

    // Ternary search for optimal flash amount (multi-start with 2 regions)
    let (best_amount, best_profit) = match ternary_search_optimal(
        &pool_infos,
        &route_reserves,
        &route.steps,
        &first_input_reserve,
    ) {
        Some(v) => v,
        None => {
            diag.ternary.fetch_add(1, Ordering::Relaxed);
            return Err("ternary_no_result");
        }
    };

    if best_profit.is_zero() {
        diag.ternary_zero.fetch_add(1, Ordering::Relaxed);
        return Err("ternary_zero_profit");
    }

    // Phantom ratio check: real arb rarely returns > 200% of flash amount.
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
    // get_token_decimals uses a hardcoded 16-token map.
    // BEETS-discovered base tokens (57 total) may have non-18 decimals (e.g. 6 for USDC variants).
    // Derive decimals from pool metadata first (route's first pool knows the base token's decimals).
    let base_decimals = get_token_decimals_from_pools(route.base_token, &pool_infos, &route.steps);
    if base_decimals == 0 {
        return Err("zero_decimals");
    }
    let token_price = get_base_token_price(route.base_token, sonic_price_usd, price_cache);
    let profit_usd = wei_to_usd(best_profit, base_decimals, token_price);

    // Gas cost in USD (always in Sonic terms, 18 decimals)
    let gas_est = estimate_gas(&route.steps, pools);
    // BASE_FEE_FALLBACK_GWEI is 1 gwei (LAW G: Sonic base fee, NOT 50 gwei)
    let base_fee_fallback = U256::from(BASE_FEE_FALLBACK_GWEI) * U256::from(1_000_000_000u64);
    let gas_fee_cap = if base_fee_wei.is_zero() {
        base_fee_fallback
    } else {
        base_fee_wei * U256::from(2u64) + base_fee_fallback
    };
    let gas_cost_wei = U256::from(gas_est) * gas_fee_cap;
    let mut gas_cost_usd = wei_to_usd(gas_cost_wei, 18, sonic_price_usd);

    // Apply FeeM gas discount (Sonic refunds gas fees via FeeM mechanism).
    // feem_gas_discount is already validated at config load time (clamped to [0, 0.99]).
    gas_cost_usd = gas_cost_usd * (Decimal::ONE - feem_gas_discount);

    let net_profit_usd = profit_usd - gas_cost_usd;

    // Phantom profit check
    if net_profit_usd > phantom_cap_usd {
        debug!(route = %route.label, net = %net_profit_usd, cap = %phantom_cap_usd, "rejected: phantom cap exceeded");
        return Err("phantom_cap");
    }

    // LST profit cap: apply when ANY token in the route is a staked/LST token.
    // Routes like wS→stS→wS pass through an LST even when the base token is not one,
    // from the exchange rate drift. Check all tokens in the route path.
    let has_lst = route.tokens.iter().any(|t| is_staked_token(*t));
    if has_lst && net_profit_usd > lst_profit_cap_usd {
        debug!(route = %route.label, net = %net_profit_usd, cap = %lst_profit_cap_usd, "rejected: LST profit cap");
        return Err("lst_cap");
    }

    // Min profit check
    if net_profit_usd < min_profit_usd {
        diag.min_profit.fetch_add(1, Ordering::Relaxed);
        return Err("below_min_profit");
    }

    diag.passed.fetch_add(1, Ordering::Relaxed);

    // Build swap steps for on-chain execution
    let steps: Vec<SwapStepParam> = route
        .steps
        .iter()
        .map(|s| SwapStepParam {
            pool_index: U256::from(s.pool_index),
            zero_for_one: s.zero_for_one,
            amount_out_min: U256::ZERO, // checked on-chain via minProfit
        })
        .collect();

    Ok(SonicOpportunity {
        flash_token: route.base_token,
        flash_amount: best_amount,
        steps,
        expected_profit: best_profit,
        profit_usd: net_profit_usd,
        route: route.label.clone(),
        gas_estimate: gas_est,
        route_index: route.index,
        resolved_flash_source: None,
        resolved_flash_pool: None,
        resolved_flash_fee_bps: None,
        validated_sim_profit: None,
    })
}

//  ROUTE SIMULATION

/// Simulate the full route forward: flash_amount -> final output amount.
/// Returns the output after all swaps (NOT profit; profit = output - input).
pub fn simulate_route(
    pools: &[&PoolInfo],
    reserves: &[&ReserveData],
    steps: &[RouteStep],
    flash_amount: U256,
) -> U256 {
    simulate_route_output(pools, reserves, steps, flash_amount)
}

/// Internal: simulate route, returning final output amount.
fn simulate_route_output(
    pools: &[&PoolInfo],
    reserves: &[&ReserveData],
    steps: &[RouteStep],
    flash_amount: U256,
) -> U256 {
    let mut current = flash_amount;
    for (i, step) in steps.iter().enumerate() {
        let out = match simulate_pool_swap(pools[i], reserves[i], step.zero_for_one, current) {
            Some(o) => o,
            None => return U256::ZERO,
        };

        // Per-hop safety margin
        let divisor = get_safety_divisor(pools[i], reserves[i]);
        let margin = out / U256::from(divisor);
        current = out - margin;

        if current.is_zero() {
            return U256::ZERO;
        }
    }
    current
}

/// Conservative flash loan fee for ternary search profit calculation (basis points).
/// 5 bps (the Aave fee) is a middle ground: BEETS and V3Flash cost 0%, V2 flash
/// swaps cost more, and the on-chain minProfit check covers the difference.
const WORST_CASE_FLASH_FEE_BPS: u64 = 5;

/// Simulate route returning profit (output - input - worst_case_flash_fee).
/// Returns None if net profit (after flash fee) is zero or negative.
///
/// Subtracting the worst-case flash fee here ensures the ternary search optimises
/// for *net* profit and does not select amounts where gross profit < flash fee.
fn simulate_route_profit(
    pools: &[&PoolInfo],
    reserves: &[&ReserveData],
    steps: &[RouteStep],
    amount_in: U256,
) -> Option<U256> {
    let output = simulate_route_output(pools, reserves, steps, amount_in);
    // Worst-case flash fee: 20 bps of flash amount (V2 flash swap, LAW G)
    let worst_case_fee = amount_in * U256::from(WORST_CASE_FLASH_FEE_BPS) / U256::from(10000u64);
    let net = output.checked_sub(amount_in + worst_case_fee)?;
    if net.is_zero() {
        None
    } else {
        Some(net)
    }
}

//  AMM SIMULATION — POOL SWAP (public re-export)

/// Simulate a single pool swap. Routes to the appropriate AMM math.
/// Returns None if the swap is invalid or would produce zero output.
pub fn simulate_pool_swap(
    pool: &PoolInfo,
    res: &ReserveData,
    zero_for_one: bool,
    amount_in: U256,
) -> Option<U256> {
    amm_simulate_pool_swap(pool, res, zero_for_one, amount_in)
}

//  TERNARY SEARCH OPTIMIZATION

/// Multi-start ternary search over input amount to find optimal flash loan size.
/// Uses 2 regions x 10 iterations, matching Go's ternarySearchOptimal.
fn ternary_search_optimal(
    pools: &[&PoolInfo],
    reserves: &[&ReserveData],
    steps: &[RouteStep],
    max_amount: &U256,
) -> Option<(U256, U256)> {
    if max_amount.is_zero() {
        return None;
    }

    let min_amount = *max_amount / U256::from(1000u64);
    let min_amount = if min_amount.is_zero() {
        U256::from(1u64)
    } else {
        min_amount
    };

    // Quick check: is there any profit in the range?
    let mut found_any_profit = false;
    for &frac in &[10000u64, 1000, 100, 10, 2] {
        let sample = *max_amount / U256::from(frac);
        if sample.is_zero() {
            continue;
        }
        if let Some(_) = simulate_route_profit(pools, reserves, steps, sample) {
            found_any_profit = true;
            break;
        }
    }

    if !found_any_profit {
        return None;
    }

    // Multi-start: dynamic region count based on search range width.
    // Wider ranges (e.g. 1M:1 ratio) benefit from more starting points to find the global optimum.
    let ratio = if min_amount.is_zero() {
        U256::from(1000u64)
    } else {
        *max_amount / min_amount
    };
    let num_regions: u64 = if ratio > U256::from(1_000_000u64) {
        5
    } else if ratio > U256::from(1_000u64) {
        3
    } else {
        2
    };
    let range_size = *max_amount - min_amount;
    let region_size = range_size / U256::from(num_regions);

    if region_size < U256::from(4u64) {
        return ternary_search_region(pools, reserves, steps, min_amount, *max_amount);
    }

    let mut global_best_amount = U256::ZERO;
    let mut global_best_profit = U256::ZERO;

    for region in 0..num_regions {
        let region_low = min_amount + region_size * U256::from(region);
        let region_high = if region == num_regions - 1 {
            *max_amount
        } else {
            region_low + region_size
        };

        if let Some((amt, prof)) =
            ternary_search_region(pools, reserves, steps, region_low, region_high)
        {
            if prof > global_best_profit {
                global_best_amount = amt;
                global_best_profit = prof;
            }
        }
    }

    if global_best_profit.is_zero() {
        None
    } else {
        Some((global_best_amount, global_best_profit))
    }
}

/// Ternary search within a single [low, high] region. 10 iterations.
/// Matches Go's ternarySearchRegion exactly.
fn ternary_search_region(
    pools: &[&PoolInfo],
    reserves: &[&ReserveData],
    steps: &[RouteStep],
    low: U256,
    high: U256,
) -> Option<(U256, U256)> {
    const ITERATIONS: usize = 10;

    let mut best_amount = low;
    let mut best_profit = simulate_route_profit(pools, reserves, steps, low).unwrap_or(U256::ZERO);

    // Test high boundary
    if let Some(p) = simulate_route_profit(pools, reserves, steps, high) {
        if p > best_profit {
            best_amount = high;
            best_profit = p;
        }
    }

    let mut lo = low;
    let mut hi = high;

    for _ in 0..ITERATIONS {
        if hi <= lo + U256::from(3u64) {
            break;
        }

        let diff = hi - lo;
        let third = diff / U256::from(3u64);
        let mid1 = lo + third;
        let mid2 = hi - third;

        let profit1 = simulate_route_profit(pools, reserves, steps, mid1);
        let profit2 = simulate_route_profit(pools, reserves, steps, mid2);

        let p1 = profit1.unwrap_or(U256::ZERO);
        let p2 = profit2.unwrap_or(U256::ZERO);

        let p1_positive = !p1.is_zero();
        let p2_positive = !p2.is_zero();

        if !p1_positive && !p2_positive {
            // Both unprofitable: only shrink hi to avoid skipping the optimum.
            hi = mid2;
            continue;
        }

        if p1_positive && p1 > best_profit {
            best_amount = mid1;
            best_profit = p1;
        }
        if p2_positive && p2 > best_profit {
            best_amount = mid2;
            best_profit = p2;
        }

        if !p1_positive {
            lo = mid1;
        } else if !p2_positive {
            hi = mid2;
        } else if p1 < p2 {
            lo = mid1;
        } else {
            hi = mid2;
        }
    }

    if best_profit.is_zero() {
        None
    } else {
        Some((best_amount, best_profit))
    }
}

//  HELPER FUNCTIONS

/// Get token decimals from known constants. Falls back to 18 for unknown tokens.
fn get_token_decimals(token: Address) -> u8 {
    let known = sonic_token_decimals();
    known.get(&token).copied().unwrap_or(18)
}

/// Get token decimals from pool metadata first, then fallback to hardcoded map.
/// The hardcoded map only has 16 tokens. BEETS-discovered base tokens
/// (up to 57) may have non-18 decimals. Pool metadata always has correct decimals.
fn get_token_decimals_from_pools(token: Address, pools: &[&PoolInfo], steps: &[RouteStep]) -> u8 {
    // First pool in the route contains the base token as either token0 or token1
    if let Some(pool) = pools.first() {
        if pool.token0 == token && pool.decimals0 > 0 {
            return pool.decimals0;
        }
        if pool.token1 == token && pool.decimals1 > 0 {
            return pool.decimals1;
        }
    }
    // Last pool also contains the base token (circular route: base→...→base)
    if let Some(pool) = pools.last() {
        if pool.token0 == token && pool.decimals0 > 0 {
            return pool.decimals0;
        }
        if pool.token1 == token && pool.decimals1 > 0 {
            return pool.decimals1;
        }
    }
    // Fallback to hardcoded map
    get_token_decimals(token)
}

/// Get USD price for a base token. Uses price cache first, then static fallbacks.
fn get_base_token_price(
    token: Address,
    sonic_price_usd: Decimal,
    price_cache: &PriceCache,
) -> Decimal {
    // Check price cache first (most accurate, derived from reserves)
    if let Some(p) = price_cache.get(&token) {
        if p > Decimal::ZERO {
            return p;
        }
    }

    let ws = super::builder::addr(SONIC_WS);
    if token == ws {
        return sonic_price_usd;
    }

    // Stablecoins -> $1
    if is_stablecoin(token) {
        return Decimal::ONE;
    }

    // Static fallbacks for major tokens
    let weth = super::builder::addr(SONIC_WETH);
    let sceth = super::builder::addr(SONIC_SCETH);
    let wbtc = super::builder::addr(SONIC_WBTC);
    let solvbtc = super::builder::addr(SONIC_SOLVBTC);
    let lbtc = super::builder::addr(SONIC_LBTC);

    if token == weth || token == sceth {
        return Decimal::new(3500, 0);
    }
    if token == wbtc || token == solvbtc || token == lbtc {
        return Decimal::new(90_000, 0);
    }

    // LSTs track wS price
    let sts = super::builder::addr(SONIC_STS);
    let wos = super::builder::addr(SONIC_WOS);
    if token == sts || token == wos {
        return sonic_price_usd; // approximate, close enough for filtering
    }

    // Fallback: $1 (conservative, prevents overestimation)
    Decimal::ONE
}

#[cfg(test)]
mod tests {
    use super::super::amm_math::{
        decimal_pow10, pow10_u256, sim_v2_swap, solidly_f, wei_to_usd, E18,
    };
    use super::*;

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
        // With 20 bps fee and equal reserves, output ~= 0.998 * (1000*1) / (1000+0.998) ~ 0.997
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
        // Trying to get more output than reserve should return None
        let huge_in = U256::from(1_000_000u64);
        let out = sim_v2_swap(&res, true, huge_in, 20);
        // result = 998_000_000_000 / 9_981_000_000 = ~99.98 -> rounds to 99
        // 99 < 100 reserve, so it should be Some(99)
        assert!(out.is_some());
    }

    #[test]
    fn test_solidly_f_basic() {
        // With x=1e18, y=1e18: f = x*(y^3/e54) + (x^3/e54)*y = 2e18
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
    fn test_ternary_search_region_basic() {
        // Trivial test: V2 pool with equal reserves, searching for optimal amount
        let pool = PoolInfo {
            index: 1,
            pool_type: PoolType::V2,
            pool: Address::ZERO,
            token0: Address::ZERO,
            token1: Address::from([1u8; 20]),
            decimals0: 18,
            decimals1: 18,
            fee: 20,
            active: true,
            is_stable: false,
            is_ramses_cl: false,
            is_algebra: false,
            dex_name: "test".to_string(),
        };
        let pool2 = PoolInfo {
            index: 2,
            pool_type: PoolType::V2,
            pool: Address::from([2u8; 20]),
            token0: Address::ZERO,
            token1: Address::from([1u8; 20]),
            decimals0: 18,
            decimals1: 18,
            fee: 30, // Different fee = creates arb opportunity
            active: true,
            is_stable: false,
            is_ramses_cl: false,
            is_algebra: false,
            dex_name: "test2".to_string(),
        };

        let res1 = ReserveData {
            pool_index: 1,
            success: true,
            reserve0: U256::from(1000u64) * E18,
            reserve1: U256::from(1000u64) * E18,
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
        // Pool 2 has a higher price for token1 (more reserve0 per reserve1)
        let res2 = ReserveData {
            pool_index: 2,
            success: true,
            reserve0: U256::from(900u64) * E18,
            reserve1: U256::from(1100u64) * E18,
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

        let pools_ref: Vec<&PoolInfo> = vec![&pool, &pool2];
        let reserves_ref: Vec<&ReserveData> = vec![&res1, &res2];
        let steps = vec![
            RouteStep {
                pool_index: 1,
                zero_for_one: true,
            },
            RouteStep {
                pool_index: 2,
                zero_for_one: false,
            },
        ];

        let max_amount = U256::from(100u64) * E18;
        let result = ternary_search_region(
            &pools_ref,
            &reserves_ref,
            &steps,
            U256::from(1u64) * E18,
            max_amount,
        );
        // With unequal reserves, there should be an arbitrage opportunity
        assert!(result.is_some(), "Should find profitable amount");
    }

    #[test]
    fn test_wei_to_usd() {
        let amount = U256::from(1_000_000_000_000_000_000u128); // 1e18 = 1 token
        let price = Decimal::new(2, 0); // $2 per token
        let usd = wei_to_usd(amount, 18, price);
        assert_eq!(usd, Decimal::new(2, 0));
    }

    #[test]
    fn test_decimal_pow10() {
        assert_eq!(decimal_pow10(0), Decimal::ONE);
        assert_eq!(decimal_pow10(6), Decimal::from(1_000_000u64));
        assert_eq!(
            decimal_pow10(18),
            Decimal::from(1_000_000_000_000_000_000u64)
        );
    }
}
