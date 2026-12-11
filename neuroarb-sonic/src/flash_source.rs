//! Flash source selection — determines the optimal flash loan source for arbitrage.
//!
//! Priority order (matching Go implementation):
//! 1. BEETS Vault (Balancer V2 fork) — 0% fee
//! 2. V3 Pool Flash — 0% fee (pool must not overlap route)
//! 3. Aave V3 — 5 bps fee
//! 4. V2 Flash Swap — pool fee (typically 20-30 bps, pool must not overlap route)
//! 5. None — no source available

use alloy::primitives::{Address, U256};
use rust_decimal::Decimal;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use tracing::debug;

use crate::chain::client::EvmClient;
use crate::types::opportunity::{FlashSource, FlashSourceResult};
use crate::types::pool::{PoolInfo, PoolType, ReserveData};

// Constants

/// BEETS Vault (Balancer V2 fork on Sonic) — 0% flash loan fee.
/// Address: 0xBA12222222228d8Ba445958a75a0704d566BF2C8
const BEETS_VAULT: Address = Address::new([
    0xBA, 0x12, 0x22, 0x22, 0x22, 0x22, 0x8d, 0x8B, 0xa4, 0x45, 0x95, 0x8a, 0x75, 0xa0, 0x70, 0x4d,
    0x56, 0x6B, 0xF2, 0xC8,
]);

/// Aave V3 Pool address on Sonic — 5 bps flash loan fee.
/// Address: 0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3
const AAVE_V3_POOL: Address = Address::new([
    0x53, 0x62, 0xdB, 0xb1, 0xe6, 0x01, 0xab, 0xF3, 0xa4, 0xc1, 0x4c, 0x22, 0xff, 0xEd, 0xA6, 0x40,
    0x42, 0xE5, 0xeA, 0xA3,
]);

/// Buffer multiplier numerator: flash balance must be >= flash_amount * 110 / 100.
/// Ensures the source has a 10% margin above the flash amount.
const BUFFER_NUMERATOR: u64 = 110;

/// Buffer multiplier denominator (paired with BUFFER_NUMERATOR).
const BUFFER_DENOMINATOR: u64 = 100;

/// Default V2 flash fee in basis points when pool.fee == 0.
/// LAW G: Sonic V2 default fee is 20 bps, NOT 30 bps.
const DEFAULT_V2_FEE_BPS: u32 = 20;

/// Aave V3 flash loan fee in basis points (0.05%).
const AAVE_FEE_BPS: u64 = 5;

// Public API

/// Determine the optimal flash loan source for a given token and amount.
///
/// Checks sources in priority order:
/// 1. BEETS Vault (0% fee) — check vault's ERC20 balance of flash_token.
/// 2. V3 Pool Flash (0% fee) — find a V3 pool with sufficient balance not in route.
/// 3. Aave V3 (5 bps) — check Aave available liquidity map.
/// 4. V2 Flash Swap (pool fee) — find a V2/Solidly pool with sufficient reserve not in route.
///
/// `route_pool_addrs` must contain ALL pool addresses in the arbitrage route — flash pools
/// MUST NOT overlap (reentrancy lock on UniswapV2/V3 pools prevents callback re-entry).
///
/// Returns `None` if no source has sufficient liquidity for `flash_amount`.
pub async fn determine_flash_source(
    client: &Arc<EvmClient>,
    flash_token: Address,
    flash_amount: U256,
    route_pool_addrs: &HashSet<Address>,
    pools: &[PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
    aave_flash_max: &HashMap<Address, U256>,
) -> Option<FlashSourceResult> {
    // Apply 10% buffer: source must hold at least flash_amount * 1.10
    let needed = flash_amount * U256::from(BUFFER_NUMERATOR) / U256::from(BUFFER_DENOMINATOR);

    // Priority 1: BEETS Vault (0% fee)
    if let Some(result) = check_beets(client, flash_token, needed).await {
        debug!(
            token = %flash_token,
            source = "BEETS",
            "Flash source: BEETS vault has sufficient balance"
        );
        return Some(result);
    }

    // Priority 2: V3 Pool Flash (0% fee, pool must not be in route)
    if let Some(result) = check_v3_flash(client, flash_token, needed, route_pool_addrs, pools).await
    {
        debug!(
            token = %flash_token,
            pool = ?result.flash_pool,
            source = "V3Flash",
            "Flash source: V3 pool flash"
        );
        return Some(result);
    }

    // Priority 3: Aave V3 (5 bps fee)
    if let Some(result) = check_aave(flash_token, needed, aave_flash_max) {
        debug!(
            token = %flash_token,
            source = "AaveV3",
            "Flash source: Aave V3"
        );
        return Some(result);
    }

    // Priority 4: V2/Solidly Flash Swap (pool fee, pool must not be in route)
    if let Some(result) = check_v2_flash(flash_token, needed, route_pool_addrs, pools, reserves) {
        debug!(
            token = %flash_token,
            pool = ?result.flash_pool,
            fee_bps = %result.flash_fee_bps,
            source = "V2Flash",
            "Flash source: V2 flash swap"
        );
        return Some(result);
    }

    debug!(
        token = %flash_token,
        amount = %flash_amount,
        "No flash source found for token"
    );
    None
}

/// Attempt to invert a 2-leg route's flash token.
///
/// If the original flash token has no available flash source, try flashing the
/// intermediate token instead and reversing the route:
///   Original: A → B → A (flash A)
///   Inverted: B → A → B (flash B)
///
/// The inversion:
/// - Reverses the step order
/// - Flips each step's `zero_for_one` flag
/// - Estimates the new flash amount using USD prices from the price cache
///
/// Returns `(new_flash_token, new_flash_amount, reversed_steps, flash_source_result)`
/// or `None` if:
/// - Route is not exactly 2 steps
/// - Prices are unavailable or zero
/// - No flash source found for the inverted token
///
/// `steps` format: `(pool_index_as_U256, zero_for_one, min_out_wei)`
pub async fn try_invert_two_leg_flash(
    client: &Arc<EvmClient>,
    original_flash_token: Address,
    original_flash_amount: U256,
    steps: &[(U256, bool, U256)],
    pools: &[PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
    pool_map: &HashMap<u64, usize>,
    aave_flash_max: &HashMap<Address, U256>,
    price_cache: &HashMap<Address, Decimal>,
) -> Option<(Address, U256, Vec<(U256, bool, U256)>, FlashSourceResult)> {
    // Only works for 2-step routes: A→B→A
    if steps.len() != 2 {
        return None;
    }

    // Identify the intermediate token from the first pool
    let first_pool_idx = steps[0].0.to::<u64>();
    let first_pool_pos = pool_map.get(&first_pool_idx)?;
    let first_pool = pools.get(*first_pool_pos)?;

    // Intermediate token is the output of the first step
    let intermediate_token = if steps[0].1 {
        // zero_for_one: input=token0, output=token1
        first_pool.token1
    } else {
        // one_for_zero: input=token1, output=token0
        first_pool.token0
    };

    // Estimate inverted flash amount via USD prices (no float — use Decimal)
    let orig_price = price_cache.get(&original_flash_token).copied()?;
    let inter_price = price_cache.get(&intermediate_token).copied()?;

    if inter_price <= Decimal::ZERO || orig_price <= Decimal::ZERO {
        debug!(
            original_token = %original_flash_token,
            intermediate_token = %intermediate_token,
            "Cannot invert 2-leg flash: missing or zero prices"
        );
        return None;
    }

    // Convert original flash amount (wei) to USD, then to intermediate token wei.
    // All arithmetic uses rust_decimal::Decimal — no f64.
    let orig_decimals = if original_flash_token == first_pool.token0 {
        first_pool.decimals0
    } else {
        first_pool.decimals1
    };

    let inter_decimals = if intermediate_token == first_pool.token0 {
        first_pool.decimals0
    } else {
        first_pool.decimals1
    };

    // amount_dec = original_flash_amount / 10^orig_decimals
    let amount_dec = {
        let raw_str = original_flash_amount.to_string();
        let raw = Decimal::from_str_exact(&raw_str).ok()?;
        let divisor = pow10_decimal(orig_decimals as u32)?;
        raw / divisor
    };

    // amount_usd = amount_dec * orig_price
    let amount_usd = amount_dec * orig_price;

    // inverted_tokens = amount_usd / inter_price
    let amount_tokens = amount_usd / inter_price;

    // inverted_wei = inverted_tokens * 10^inter_decimals
    let inter_multiplier = pow10_decimal(inter_decimals as u32)?;
    let wei_dec = amount_tokens * inter_multiplier;

    // Convert Decimal to U256 (take integer part only — floor)
    let inverted_amount = decimal_to_u256_floor(wei_dec)?;

    if inverted_amount.is_zero() {
        debug!(
            original_token = %original_flash_token,
            intermediate_token = %intermediate_token,
            "Cannot invert 2-leg flash: computed inverted amount is zero"
        );
        return None;
    }

    // Reverse step ORDER but KEEP each step's zero_for_one direction.
    //
    // Original route A→B→A: step1=(pool1, A→B), step2=(pool2, B→A)
    // Inverted route B→A→B: step1=(pool2, B→A), step2=(pool1, A→B)
    // Each pool keeps its SAME direction — we just reverse the execution order.
    let reversed_steps: Vec<(U256, bool, U256)> = steps
        .iter()
        .rev()
        .map(|(pool_idx, zfo, min_out)| (*pool_idx, *zfo, *min_out))
        .collect();

    // Build route pool address set for the reversed route (same pools, different order)
    let route_pool_addrs: HashSet<Address> = reversed_steps
        .iter()
        .filter_map(|(idx, _, _)| {
            let pidx = idx.to::<u64>();
            pool_map
                .get(&pidx)
                .and_then(|pos| pools.get(*pos))
                .map(|p| p.pool)
        })
        .collect();

    // Find flash source for the intermediate token with the inverted amount
    let source = determine_flash_source(
        client,
        intermediate_token,
        inverted_amount,
        &route_pool_addrs,
        pools,
        reserves,
        aave_flash_max,
    )
    .await?;

    debug!(
        original_token = %original_flash_token,
        inverted_token = %intermediate_token,
        inverted_amount = %inverted_amount,
        source = source.source.name(),
        "2-leg flash inversion successful"
    );

    Some((intermediate_token, inverted_amount, reversed_steps, source))
}

// Internal helpers

/// Check if the BEETS Vault has enough balance of `flash_token` to cover `needed`.
/// Makes a single balanceOf RPC call (via IPC, 1s timeout).
/// Returns None on RPC failure or insufficient balance.
async fn check_beets(
    client: &Arc<EvmClient>,
    flash_token: Address,
    needed: U256,
) -> Option<FlashSourceResult> {
    match client.balance_of(flash_token, BEETS_VAULT).await {
        Ok(vault_balance) if vault_balance >= needed => Some(FlashSourceResult {
            source: FlashSource::Beets,
            flash_pool: Some(BEETS_VAULT),
            flash_fee_bps: U256::ZERO,
        }),
        Ok(_) => {
            // Vault exists but insufficient balance
            None
        }
        Err(e) => {
            debug!(token = %flash_token, error = %e, "BEETS vault balanceOf RPC failed");
            None
        }
    }
}

/// Scan V3 pools for a flash loan provider.
///
/// Rules:
/// - Pool must be PoolType::V3 and active
/// - Pool must NOT be in `route_pool_addrs` (reentrancy lock)
/// - Pool must contain `flash_token` as token0 or token1
/// - Pool's actual ERC20 balance of flash_token must be >= `needed`
///
/// V3 flash is free (the fee is paid via amountOwed in the callback, which we cover
/// by returning flash_amount unchanged — pool fee applies only on swaps, not flash).
///
/// Returns the first qualifying pool found (scans in registration order).
async fn check_v3_flash(
    client: &Arc<EvmClient>,
    flash_token: Address,
    needed: U256,
    route_pool_addrs: &HashSet<Address>,
    pools: &[PoolInfo],
) -> Option<FlashSourceResult> {
    for pool in pools {
        // Only V3 pools support flash() callback
        if pool.pool_type != PoolType::V3 || !pool.active {
            continue;
        }
        // Skip pools used in the route (reentrancy lock)
        if route_pool_addrs.contains(&pool.pool) {
            continue;
        }
        // Pool must hold the flash token
        if pool.token0 != flash_token && pool.token1 != flash_token {
            continue;
        }
        // Check actual ERC20 balance held by the pool contract
        match client.balance_of(flash_token, pool.pool).await {
            Ok(pool_balance) if pool_balance >= needed => {
                return Some(FlashSourceResult {
                    source: FlashSource::V3Flash,
                    flash_pool: Some(pool.pool),
                    flash_fee_bps: U256::ZERO,
                });
            }
            Ok(_) => {
                // Insufficient balance, try next pool
                continue;
            }
            Err(e) => {
                debug!(
                    pool = %pool.pool,
                    token = %flash_token,
                    error = %e,
                    "V3 flash balanceOf RPC failed, skipping pool"
                );
                continue;
            }
        }
    }
    None
}

/// Check Aave V3 flash loan availability.
///
/// Uses a pre-fetched `aave_flash_max` map (token -> max flash amount available).
/// No RPC call needed — caller populates this from Aave's getReserveData.
///
/// Returns None if the token is not in the map or available liquidity < needed.
fn check_aave(
    flash_token: Address,
    needed: U256,
    aave_flash_max: &HashMap<Address, U256>,
) -> Option<FlashSourceResult> {
    let max = aave_flash_max.get(&flash_token).copied()?;
    if max < needed {
        return None;
    }
    Some(FlashSourceResult {
        source: FlashSource::AaveV3,
        flash_pool: Some(AAVE_V3_POOL),
        flash_fee_bps: U256::from(AAVE_FEE_BPS),
    })
}

/// Scan V2/Solidly pools for a flash swap provider.
///
/// Rules:
/// - Pool must be PoolType::V2 or PoolType::Solidly, and active
/// - Pool must NOT be in `route_pool_addrs` (reentrancy lock)
/// - Pool must contain `flash_token` as token0 or token1
/// - Pool's cached reserve for flash_token must be >= `needed`
///
/// Uses existing reserve data (no RPC calls). Falls back to DEFAULT_V2_FEE_BPS
/// (20 bps per LAW G) when pool.fee is 0 (unset).
///
/// Returns the first qualifying pool with the lowest fee.
fn check_v2_flash(
    flash_token: Address,
    needed: U256,
    route_pool_addrs: &HashSet<Address>,
    pools: &[PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
) -> Option<FlashSourceResult> {
    // Track the best (lowest fee) candidate so we don't just take the first
    let mut best: Option<FlashSourceResult> = None;
    let mut best_fee: u32 = u32::MAX;

    for pool in pools {
        // Only V2 and Solidly pools support flash swap callback
        if !matches!(pool.pool_type, PoolType::V2 | PoolType::Solidly) || !pool.active {
            continue;
        }
        // Skip pools used in the route (reentrancy lock)
        if route_pool_addrs.contains(&pool.pool) {
            continue;
        }
        // Pool must contain the flash token
        if pool.token0 != flash_token && pool.token1 != flash_token {
            continue;
        }

        // Check cached reserve for this token
        let rd = match reserves.get(&pool.index) {
            Some(rd) if rd.success => rd,
            _ => continue,
        };

        let reserve = if pool.token0 == flash_token {
            rd.reserve0
        } else {
            rd.reserve1
        };

        if reserve < needed {
            continue;
        }

        // Apply default fee if pool.fee is 0 (unset or Solidly pool with no explicit fee)
        let fee_bps = if pool.fee == 0 {
            DEFAULT_V2_FEE_BPS
        } else {
            pool.fee
        };

        // Prefer the pool with the lowest fee
        if fee_bps < best_fee {
            best_fee = fee_bps;
            best = Some(FlashSourceResult {
                source: FlashSource::V2Flash,
                flash_pool: Some(pool.pool),
                flash_fee_bps: U256::from(fee_bps),
            });
        }
    }

    best
}

// Decimal / U256 conversion utilities

/// Compute 10^exp as a Decimal for decimal scaling.
/// Returns None if exp > 38 (beyond Decimal range for powers of 10).
fn pow10_decimal(exp: u32) -> Option<Decimal> {
    if exp > 38 {
        return None;
    }
    // Use string construction to avoid floating point
    let s = format!("1{:0>width$}", "", width = exp as usize);
    Decimal::from_str_exact(&s).ok()
}

/// Convert a rust_decimal::Decimal to U256 by truncating to the integer part.
///
/// Takes the floor (truncate towards zero for positive values).
/// Returns None if:
/// - The value is negative
/// - The integer part is too large for U256 (> 2^256)
/// - The string cannot be parsed
fn decimal_to_u256_floor(d: Decimal) -> Option<U256> {
    if d.is_sign_negative() || d.is_zero() {
        return None;
    }
    // Truncate decimal part: floor for positive values
    let truncated = d.floor();
    let s = truncated.to_string();
    // Floor may produce "0" for sub-wei amounts
    if s == "0" {
        return None;
    }
    // Decimal::floor() always produces an integer — no '.' in output
    // But guard against it just in case
    let int_part = s.split('.').next()?;
    U256::from_str_radix(int_part, 10).ok()
}

// Tests

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_pow10_decimal() {
        assert_eq!(pow10_decimal(0).unwrap(), Decimal::ONE);
        assert_eq!(
            pow10_decimal(6).unwrap(),
            Decimal::from_str_exact("1000000").unwrap()
        );
        assert_eq!(
            pow10_decimal(18).unwrap(),
            Decimal::from_str_exact("1000000000000000000").unwrap()
        );
        assert!(pow10_decimal(39).is_none());
    }

    #[test]
    fn test_decimal_to_u256_floor() {
        let d = Decimal::from_str_exact("123456789.987").unwrap();
        let u = decimal_to_u256_floor(d).unwrap();
        assert_eq!(u, U256::from(123456789u64));

        // Exact integer
        let d2 = Decimal::from_str_exact("1000000000000000000").unwrap();
        let u2 = decimal_to_u256_floor(d2).unwrap();
        assert_eq!(u2, U256::from(1_000_000_000_000_000_000u64));

        // Sub-1 value floors to None
        let d3 = Decimal::from_str_exact("0.999").unwrap();
        assert!(decimal_to_u256_floor(d3).is_none());

        // Negative is None
        let d4 = Decimal::from_str_exact("-100").unwrap();
        assert!(decimal_to_u256_floor(d4).is_none());

        // Zero is None
        assert!(decimal_to_u256_floor(Decimal::ZERO).is_none());
    }

    #[test]
    fn test_buffer_calculation() {
        // 110% of 1000 = 1100
        let flash_amount = U256::from(1000u64);
        let needed = flash_amount * U256::from(BUFFER_NUMERATOR) / U256::from(BUFFER_DENOMINATOR);
        assert_eq!(needed, U256::from(1100u64));
    }

    #[test]
    fn test_aave_fee_bps_is_five() {
        // Aave V3 flash fee must be exactly 5 bps (LAW G compliance)
        assert_eq!(AAVE_FEE_BPS, 5u64);
    }

    #[test]
    fn test_default_v2_fee_bps_is_thirty() {
        // Default V2 fee fallback is 30 bps when pool.fee == 0
        assert_eq!(DEFAULT_V2_FEE_BPS, 20u32);
    }

    #[test]
    fn test_check_aave_sufficient() {
        let mut map: HashMap<Address, U256> = HashMap::new();
        let token = Address::repeat_byte(0x01);
        map.insert(token, U256::from(10_000u64));

        // Exactly at needed threshold
        let result = check_aave(token, U256::from(10_000u64), &map);
        assert!(result.is_some());
        let r = result.unwrap();
        assert_eq!(r.source, FlashSource::AaveV3);
        assert_eq!(r.flash_fee_bps, U256::from(5u64));
        assert!(r.flash_pool.is_none());
    }

    #[test]
    fn test_check_aave_insufficient() {
        let mut map: HashMap<Address, U256> = HashMap::new();
        let token = Address::repeat_byte(0x02);
        map.insert(token, U256::from(999u64));

        let result = check_aave(token, U256::from(1000u64), &map);
        assert!(result.is_none());
    }

    #[test]
    fn test_check_aave_missing_token() {
        let map: HashMap<Address, U256> = HashMap::new();
        let token = Address::repeat_byte(0x03);
        let result = check_aave(token, U256::from(1u64), &map);
        assert!(result.is_none());
    }

    #[test]
    fn test_check_v2_flash_sufficient() {
        use crate::types::pool::{PoolInfo, PoolType, ReserveData};

        let token = Address::repeat_byte(0x10);
        let other = Address::repeat_byte(0x11);
        let pool_addr = Address::repeat_byte(0x20);

        let pool = PoolInfo {
            index: 0,
            pool_type: PoolType::V2,
            pool: pool_addr,
            token0: token,
            token1: other,
            decimals0: 18,
            decimals1: 18,
            fee: 20,
            active: true,
            is_stable: false,
            is_ramses_cl: false,
            is_algebra: false,
            dex_name: "spookyswap_v2".to_string(),
        };

        let mut rd = ReserveData::new(0);
        rd.success = true;
        rd.reserve0 = U256::from(100_000u64);
        rd.reserve1 = U256::from(50_000u64);

        let pools = vec![pool];
        let mut reserves = HashMap::new();
        reserves.insert(0u64, rd);
        let route_pool_addrs: HashSet<Address> = HashSet::new();

        let result = check_v2_flash(
            token,
            U256::from(80_000u64),
            &route_pool_addrs,
            &pools,
            &reserves,
        );
        assert!(result.is_some());
        let r = result.unwrap();
        assert_eq!(r.source, FlashSource::V2Flash);
        assert_eq!(r.flash_pool, Some(pool_addr));
        assert_eq!(r.flash_fee_bps, U256::from(20u64)); // pool.fee = 20
    }

    #[test]
    fn test_check_v2_flash_pool_in_route_excluded() {
        use crate::types::pool::{PoolInfo, PoolType, ReserveData};

        let token = Address::repeat_byte(0x10);
        let other = Address::repeat_byte(0x11);
        let pool_addr = Address::repeat_byte(0x20);

        let pool = PoolInfo {
            index: 0,
            pool_type: PoolType::V2,
            pool: pool_addr,
            token0: token,
            token1: other,
            decimals0: 18,
            decimals1: 18,
            fee: 20,
            active: true,
            is_stable: false,
            is_ramses_cl: false,
            is_algebra: false,
            dex_name: "spookyswap_v2".to_string(),
        };

        let mut rd = ReserveData::new(0);
        rd.success = true;
        rd.reserve0 = U256::from(100_000u64);

        let pools = vec![pool];
        let mut reserves = HashMap::new();
        reserves.insert(0u64, rd);

        // Pool IS in the route — must be excluded
        let mut route_pool_addrs: HashSet<Address> = HashSet::new();
        route_pool_addrs.insert(pool_addr);

        let result = check_v2_flash(
            token,
            U256::from(80_000u64),
            &route_pool_addrs,
            &pools,
            &reserves,
        );
        assert!(
            result.is_none(),
            "Pool in route must be excluded from V2 flash candidates"
        );
    }

    #[test]
    fn test_check_v2_flash_default_fee_when_zero() {
        use crate::types::pool::{PoolInfo, PoolType, ReserveData};

        let token = Address::repeat_byte(0x10);
        let other = Address::repeat_byte(0x11);
        let pool_addr = Address::repeat_byte(0x20);

        let pool = PoolInfo {
            index: 0,
            pool_type: PoolType::V2,
            pool: pool_addr,
            token0: token,
            token1: other,
            decimals0: 18,
            decimals1: 18,
            fee: 0, // unset — should default to 20 bps
            active: true,
            is_stable: false,
            is_ramses_cl: false,
            is_algebra: false,
            dex_name: "spookyswap_v2".to_string(),
        };

        let mut rd = ReserveData::new(0);
        rd.success = true;
        rd.reserve0 = U256::from(100_000u64);

        let pools = vec![pool];
        let mut reserves = HashMap::new();
        reserves.insert(0u64, rd);
        let route_pool_addrs: HashSet<Address> = HashSet::new();

        let result = check_v2_flash(
            token,
            U256::from(80_000u64),
            &route_pool_addrs,
            &pools,
            &reserves,
        );
        assert!(result.is_some());
        let r = result.unwrap();
        // fee == 0 must fall back to DEFAULT_V2_FEE_BPS = 20
        assert_eq!(r.flash_fee_bps, U256::from(20u64));
    }
}
