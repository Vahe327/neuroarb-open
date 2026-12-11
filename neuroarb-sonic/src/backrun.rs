//! Backrunning engine: decode pending swaps, apply pool impact, build competitive gas.
//! Mirrors Go's SonicMempoolScanner.{decodePendingSwap,applySwapImpact,buildCompetitiveGas}.

use alloy::consensus::Transaction as TxTrait;
use alloy::primitives::{Address, U256};
use alloy::rpc::types::Transaction;
use dashmap::DashMap;
use rust_decimal::Decimal;
use std::collections::HashMap;
use tracing::{debug, trace, warn};

use crate::graph::amm_math::Q96;
use crate::types::{PoolInfo, PoolType, ReserveData};

// V2 selectors
const SEL_V2_EXACT_IN: [u8; 4] = [0x38, 0xed, 0x17, 0x39];
const SEL_V2_EXACT_IN_FOT: [u8; 4] = [0x5c, 0x11, 0xd7, 0x95];
const SEL_V2_EXACT_ETH: [u8; 4] = [0x7f, 0xf3, 0x6a, 0xb5];
const SEL_V2_EXACT_ETH_FOT: [u8; 4] = [0xb6, 0xf9, 0xde, 0x95];
const SEL_V2_EXACT_FOR_ETH: [u8; 4] = [0x18, 0xcb, 0xaf, 0xe5];
const SEL_V2_EXACT_FOR_ETH_FOT: [u8; 4] = [0x79, 0x1a, 0xc9, 0x47];
const SEL_V2_FOR_EXACT: [u8; 4] = [0x88, 0x03, 0xdb, 0xee];
const SEL_V2_FOR_EXACT_ETH: [u8; 4] = [0x4a, 0x25, 0xd9, 0x4a];
// V3 selectors
const SEL_V3_EXACT_INPUT_SINGLE: [u8; 4] = [0x41, 0x4b, 0xf3, 0x89];
const SEL_V3_EXACT_INPUT: [u8; 4] = [0xc0, 0x4b, 0x8d, 0x59];
// Multicall selectors
const SEL_MULTICALL_DL: [u8; 4] = [0x5a, 0xe4, 0x01, 0xdc];
const SEL_MULTICALL: [u8; 4] = [0xac, 0x96, 0x50, 0xd8];
// Solidly selectors
const SEL_SOL_EXACT: [u8; 4] = [0xf4, 0x17, 0x66, 0xd8];
const SEL_SOL_EXACT_FACTORY: [u8; 4] = [0xca, 0xc8, 0x8e, 0xa9];
const SEL_SOL_EXACT_ETH: [u8; 4] = [0x67, 0xff, 0xb6, 0x6a];
const SEL_SOL_EXACT_FOR_ETH: [u8; 4] = [0x18, 0xa1, 0x30, 0x86];
const SEL_SOL_FOT: [u8; 4] = [0x6c, 0xc1, 0xae, 0x13];
const SEL_SOL_ETH_FOT: [u8; 4] = [0x76, 0xc7, 0x27, 0x51];
const SEL_SOL_FOR_ETH_FOT: [u8; 4] = [0x7a, 0xf7, 0x28, 0xc8];

/// 1 gwei in wei.
const ONE_GWEI: u128 = 1_000_000_000;

//  DecodedSwap

/// Decoded parameters of a pending DEX transaction.
#[derive(Debug, Clone)]
pub struct DecodedSwap {
    /// Function name (e.g. "swapExactTokensForTokens").
    pub method: String,
    /// Input amount in wei (exact-in) or amountInMax (exact-out).
    pub amount_in: U256,
    /// Token path [tokenIn, ..., tokenOut].
    pub token_path: Vec<Address>,
    /// Pool index for each hop (len = token_path.len()-1). `u64::MAX` = not matched.
    pub pool_indices: Vec<u64>,
    /// Victim's maxPriorityFeePerGas (wei).
    pub victim_gas_tip: u128,
    /// Victim's maxFeePerGas (wei).
    pub victim_gas_fee_cap: u128,
}

//  decode_pending_swap

/// Decode a pending TX's calldata to extract swap parameters for backrunning.
///
/// Returns `None` for non-swap transactions, malformed calldata, or if the
/// swap amount is below `min_victim_amount_usd` (dust filter).
///
/// `token_prices` maps token address -> USD price (from PriceCache).
/// `token_decimals` maps token address -> decimals (from PoolInfo).
pub fn decode_pending_swap(
    tx: &Transaction,
    base_fee: U256,
    pools: &[PoolInfo],
    _pool_addr_to_index: &DashMap<Address, u64>,
    min_victim_amount_usd: Decimal,
    token_prices: &HashMap<Address, Decimal>,
    token_decimals: &HashMap<Address, u8>,
) -> Option<DecodedSwap> {
    let input = tx.input();
    if input.len() < 4 {
        return None;
    }

    let selector = &input[..4];
    let calldata = &input[4..];
    let (victim_gas_tip, victim_gas_fee_cap) = extract_gas_params(tx, base_fee);

    let mut decoded = decode_selector(
        selector,
        calldata,
        tx.value(),
        victim_gas_tip,
        victim_gas_fee_cap,
    )?;

    if decoded.amount_in.is_zero() || decoded.token_path.len() < 2 {
        return None;
    }

    // Dust filter: skip swaps below min_victim_amount_usd
    if min_victim_amount_usd > Decimal::ZERO {
        let token_in = decoded.token_path[0];
        if let Some(&price_usd) = token_prices.get(&token_in) {
            if price_usd > Decimal::ZERO {
                let decimals = token_decimals.get(&token_in).copied().unwrap_or(18);
                let divisor = Decimal::from(10u64.pow(decimals as u32));
                // Convert amount_in (U256 wei) to human-readable decimal
                let amount_str = decoded.amount_in.to_string();
                let amount_dec = Decimal::from_str_exact(&amount_str).unwrap_or(Decimal::ZERO);
                let amount_human = amount_dec / divisor;
                let amount_usd = amount_human * price_usd;
                if amount_usd < min_victim_amount_usd {
                    trace!(
                        amount_usd = %amount_usd,
                        min = %min_victim_amount_usd,
                        token = %token_in,
                        "decode_pending_swap: skipping dust swap"
                    );
                    return None;
                }
            }
        }
    }

    decoded.pool_indices = match_hops_to_pools(&decoded.token_path, pools);

    trace!(
        method = %decoded.method,
        hops = decoded.token_path.len() - 1,
        matched_pools = decoded.pool_indices.len(),
        amount_in = %decoded.amount_in,
        "decode_pending_swap"
    );

    Some(decoded)
}

//  apply_swap_impact

/// Simulate the victim's swap on a deep copy of reserves.
///
/// Walks each hop, applies AMM math, and returns (modified_reserves, affected_pool_indices).
/// The original `reserves` map is never modified.
///
/// V2/Solidly: constant-product (conservative for Solidly stable — underestimates
/// output, slightly overestimates remaining liquidity → fewer false positives).
/// V3/Algebra: single-tick sqrtPriceX96 update.
pub fn apply_swap_impact(
    decoded: &DecodedSwap,
    reserves: &HashMap<u64, ReserveData>,
    pools: &[PoolInfo],
    pool_map: &HashMap<u64, usize>,
    _pool_addr_to_index: &DashMap<Address, u64>,
) -> Option<(HashMap<u64, ReserveData>, Vec<u64>)> {
    if decoded.token_path.len() < 2 {
        return None;
    }

    // Deep copy — never mutate the original reserve map
    let mut modified: HashMap<u64, ReserveData> = reserves
        .iter()
        .map(|(&k, v)| (k, clone_reserve(v)))
        .collect();

    let mut current_amount = decoded.amount_in;
    let mut affected: Vec<u64> = Vec::with_capacity(decoded.token_path.len() - 1);

    for i in 0..decoded.token_path.len() - 1 {
        let token_in = decoded.token_path[i];
        let token_out = decoded.token_path[i + 1];

        let (pool_idx, pool, res_snapshot) =
            find_best_pool_for_pair(token_in, token_out, pools, pool_map, &modified)?;

        let zero_for_one = pool.token0 == token_in;

        let amount_out = apply_hop_impact(
            pool,
            &res_snapshot,
            zero_for_one,
            current_amount,
            &mut modified,
            pool_idx,
        )?;

        affected.push(pool_idx);
        current_amount = amount_out;
    }

    if affected.is_empty() {
        return None;
    }

    debug!(
        hops = affected.len(),
        ?affected,
        "apply_swap_impact: reserves updated"
    );
    Some((modified, affected))
}

//  build_competitive_gas

/// Compute EIP-1559 gas params to land our backrun after the victim.
///
/// our_tip     = max(victim_tip * 110%, 1 gwei)
/// our_fee_cap = max(victim_fee_cap * 110%, base_fee * 2 + our_tip)
/// Both capped at `max_gas_gwei` gwei.
///
/// Returns (tip_wei, fee_cap_wei).
pub fn build_competitive_gas(
    victim_tip: u128,
    victim_fee_cap: u128,
    base_fee: U256,
    max_gas_gwei: u64,
) -> (u128, u128) {
    let max_cap_wei: u128 = (max_gas_gwei as u128) * ONE_GWEI;
    let base_fee_u128 = base_fee_to_u128(base_fee);

    // Absolute floor: max(3 gwei, base_fee / 10)
    let abs_floor = (3 * ONE_GWEI).max(base_fee_u128 / 10);

    // If victim_tip == 0, use base_fee / 5 as minimum tip instead of 1 gwei
    let min_tip = if victim_tip == 0 {
        (base_fee_u128 / 5).max(abs_floor)
    } else {
        abs_floor
    };

    let our_tip = victim_tip
        .saturating_mul(110)
        .checked_div(100)
        .unwrap_or(min_tip)
        .max(min_tip)
        .min(max_cap_wei);

    let bumped_victim_cap = victim_fee_cap
        .saturating_mul(110)
        .checked_div(100)
        .unwrap_or(0);
    let base_fee_formula = base_fee_u128.saturating_mul(2).saturating_add(our_tip);
    let our_fee_cap = bumped_victim_cap.max(base_fee_formula).min(max_cap_wei);

    // Invariant: tip ≤ fee_cap
    let our_tip = our_tip.min(our_fee_cap);
    (our_tip, our_fee_cap)
}

//  SELECTOR DISPATCH

fn decode_selector(
    selector: &[u8],
    calldata: &[u8],
    tx_value: U256,
    victim_gas_tip: u128,
    victim_gas_fee_cap: u128,
) -> Option<DecodedSwap> {
    let mk = |method: &str, amount_in: U256, token_path: Vec<Address>| DecodedSwap {
        method: method.to_string(),
        amount_in,
        token_path,
        pool_indices: Vec::new(),
        victim_gas_tip,
        victim_gas_fee_cap,
    };

    // V2 swapExactTokensForTokens
    if sel_eq(selector, &SEL_V2_EXACT_IN) && calldata.len() >= 160 {
        let p = decode_v2_path(calldata, read_usize(calldata, 64))?;
        return Some(mk("swapExactTokensForTokens", read_u256(calldata, 0), p));
    }
    if sel_eq(selector, &SEL_V2_EXACT_IN_FOT) && calldata.len() >= 160 {
        let p = decode_v2_path(calldata, read_usize(calldata, 64))?;
        return Some(mk("swapExactTokensForTokensFOT", read_u256(calldata, 0), p));
    }
    // V2 swapExactETHForTokens
    if sel_eq(selector, &SEL_V2_EXACT_ETH) && calldata.len() >= 128 {
        let p = decode_v2_path(calldata, read_usize(calldata, 32))?;
        return Some(mk("swapExactETHForTokens", tx_value, p));
    }
    if sel_eq(selector, &SEL_V2_EXACT_ETH_FOT) && calldata.len() >= 128 {
        let p = decode_v2_path(calldata, read_usize(calldata, 32))?;
        return Some(mk("swapExactETHForTokensFOT", tx_value, p));
    }
    // V2 swapExactTokensForETH
    if sel_eq(selector, &SEL_V2_EXACT_FOR_ETH) && calldata.len() >= 160 {
        let p = decode_v2_path(calldata, read_usize(calldata, 64))?;
        return Some(mk("swapExactTokensForETH", read_u256(calldata, 0), p));
    }
    if sel_eq(selector, &SEL_V2_EXACT_FOR_ETH_FOT) && calldata.len() >= 160 {
        let p = decode_v2_path(calldata, read_usize(calldata, 64))?;
        return Some(mk("swapExactTokensForETHFOT", read_u256(calldata, 0), p));
    }
    // V2 swapTokensForExact* (amountInMax as conservative bound)
    if sel_eq(selector, &SEL_V2_FOR_EXACT) && calldata.len() >= 160 {
        let p = decode_v2_path(calldata, read_usize(calldata, 64))?;
        return Some(mk("swapTokensForExactTokens", read_u256(calldata, 32), p));
    }
    if sel_eq(selector, &SEL_V2_FOR_EXACT_ETH) && calldata.len() >= 160 {
        let p = decode_v2_path(calldata, read_usize(calldata, 64))?;
        return Some(mk("swapTokensForExactETH", read_u256(calldata, 32), p));
    }
    // V3 exactInputSingle: (tokenIn,tokenOut,fee,recipient,deadline,amountIn,...)
    if sel_eq(selector, &SEL_V3_EXACT_INPUT_SINGLE) && calldata.len() >= 256 {
        let token_in = read_addr(calldata, 0);
        let token_out = read_addr(calldata, 32);
        let amount_in = read_u256(calldata, 160);
        if !token_in.is_zero() && !token_out.is_zero() && !amount_in.is_zero() {
            return Some(mk("exactInputSingle", amount_in, vec![token_in, token_out]));
        }
        return None;
    }
    // V3 exactInput: (bytes path, recipient, deadline, amountIn, amountOutMin)
    if sel_eq(selector, &SEL_V3_EXACT_INPUT) && calldata.len() >= 160 {
        let path = decode_v3_packed_path_at(calldata, read_usize(calldata, 0))?;
        let amount_in = read_u256(calldata, 96);
        if !amount_in.is_zero() && path.len() >= 2 {
            return Some(mk("exactInput", amount_in, path));
        }
        return None;
    }
    // Multicall
    if sel_eq(selector, &SEL_MULTICALL_DL) {
        return decode_multicall_inner(
            calldata,
            true,
            tx_value,
            victim_gas_tip,
            victim_gas_fee_cap,
        );
    }
    if sel_eq(selector, &SEL_MULTICALL) {
        return decode_multicall_inner(
            calldata,
            false,
            tx_value,
            victim_gas_tip,
            victim_gas_fee_cap,
        );
    }
    // Solidly 3-tuple (from, to, stable)
    if sel_eq(selector, &SEL_SOL_EXACT) && calldata.len() >= 160 {
        let p = decode_solidly_route(calldata, read_usize(calldata, 64), 3)?;
        return Some(mk(
            "solidly_swapExactTokensForTokens",
            read_u256(calldata, 0),
            p,
        ));
    }
    // Solidly 4-tuple (from, to, stable, factory)
    if sel_eq(selector, &SEL_SOL_EXACT_FACTORY) && calldata.len() >= 160 {
        let p = decode_solidly_route(calldata, read_usize(calldata, 64), 4)?;
        return Some(mk(
            "solidly_swapExactTokensForTokens_factory",
            read_u256(calldata, 0),
            p,
        ));
    }
    if sel_eq(selector, &SEL_SOL_EXACT_ETH) && calldata.len() >= 128 {
        let p = decode_solidly_route(calldata, read_usize(calldata, 32), 3)?;
        return Some(mk("solidly_swapExactETHForTokens", tx_value, p));
    }
    if sel_eq(selector, &SEL_SOL_EXACT_FOR_ETH) && calldata.len() >= 160 {
        let p = decode_solidly_route(calldata, read_usize(calldata, 64), 3)?;
        return Some(mk(
            "solidly_swapExactTokensForETH",
            read_u256(calldata, 0),
            p,
        ));
    }
    if sel_eq(selector, &SEL_SOL_FOT) && calldata.len() >= 160 {
        let p = decode_solidly_route(calldata, read_usize(calldata, 64), 3)?;
        return Some(mk(
            "solidly_swapExactTokensForTokensFOT",
            read_u256(calldata, 0),
            p,
        ));
    }
    if sel_eq(selector, &SEL_SOL_ETH_FOT) && calldata.len() >= 128 {
        let p = decode_solidly_route(calldata, read_usize(calldata, 32), 3)?;
        return Some(mk("solidly_swapExactETHForTokensFOT", tx_value, p));
    }
    if sel_eq(selector, &SEL_SOL_FOR_ETH_FOT) && calldata.len() >= 160 {
        let p = decode_solidly_route(calldata, read_usize(calldata, 64), 3)?;
        return Some(mk(
            "solidly_swapExactTokensForETHFOT",
            read_u256(calldata, 0),
            p,
        ));
    }

    None
}

//  MULTICALL

fn decode_multicall_inner(
    payload: &[u8],
    has_deadline: bool,
    tx_value: U256,
    victim_gas_tip: u128,
    victim_gas_fee_cap: u128,
) -> Option<DecodedSwap> {
    if payload.len() < 64 {
        return None;
    }
    let array_start = if has_deadline {
        if read_usize(payload, 32) != 64 {
            return None;
        }
        64usize
    } else {
        if read_usize(payload, 0) != 32 {
            return None;
        }
        32usize
    };
    if array_start + 32 > payload.len() {
        return None;
    }
    let num_calls = read_usize(payload, array_start);
    if num_calls == 0 || num_calls > 20 {
        return None;
    }
    let header_start = array_start + 32;
    for i in 0..num_calls {
        let ptr_pos = header_start + i * 32;
        if ptr_pos + 32 > payload.len() {
            break;
        }
        let call_offset = read_usize(payload, ptr_pos);
        let abs_offset = array_start + 32 + call_offset;
        if abs_offset + 32 > payload.len() {
            continue;
        }
        let call_len = read_usize(payload, abs_offset);
        let call_start = abs_offset + 32;
        if call_len < 4 || call_start + call_len > payload.len() {
            continue;
        }
        let inner = &payload[call_start..call_start + call_len];
        if let Some(d) = decode_inner_v3_call(inner, tx_value, victim_gas_tip, victim_gas_fee_cap) {
            return Some(d);
        }
    }
    None
}

fn decode_inner_v3_call(
    calldata: &[u8],
    _tx_value: U256,
    victim_gas_tip: u128,
    victim_gas_fee_cap: u128,
) -> Option<DecodedSwap> {
    if calldata.len() < 4 {
        return None;
    }
    let sel = &calldata[..4];
    let inner = &calldata[4..];
    let mk = |method: &str, amount_in: U256, path: Vec<Address>| DecodedSwap {
        method: method.to_string(),
        amount_in,
        token_path: path,
        pool_indices: Vec::new(),
        victim_gas_tip,
        victim_gas_fee_cap,
    };
    if sel_eq(sel, &SEL_V3_EXACT_INPUT_SINGLE) && inner.len() >= 224 {
        let token_in = read_addr(inner, 0);
        let token_out = read_addr(inner, 32);
        let amount_in = read_u256(inner, 160);
        if !token_in.is_zero() && !token_out.is_zero() && !amount_in.is_zero() {
            return Some(mk("exactInputSingle", amount_in, vec![token_in, token_out]));
        }
    }
    if sel_eq(sel, &SEL_V3_EXACT_INPUT) && inner.len() >= 160 {
        let path_offset = read_usize(inner, 0);
        let amount_in = read_u256(inner, 96);
        if !amount_in.is_zero() {
            if let Some(path) = decode_v3_packed_path_at(inner, path_offset) {
                if path.len() >= 2 {
                    return Some(mk("exactInput", amount_in, path));
                }
            }
        }
    }
    None
}

//  PATH DECODERS

/// Decode ABI-encoded address[] from calldata. `path_offset` is a byte offset
/// to the array's length word.
fn decode_v2_path(calldata: &[u8], path_offset: usize) -> Option<Vec<Address>> {
    if calldata.len() < path_offset + 32 {
        return None;
    }
    let length = read_usize(calldata, path_offset);
    if length < 2 || length > 10 {
        return None;
    }
    let data_start = path_offset + 32;
    if calldata.len() < data_start + length * 32 {
        return None;
    }
    let mut path = Vec::with_capacity(length);
    for i in 0..length {
        let addr = read_addr(calldata, data_start + i * 32);
        if addr.is_zero() {
            return None;
        }
        path.push(addr);
    }
    Some(path)
}

/// Decode V3 packed path from ABI bytes at a given offset.
/// Format: token(20) + fee(3) + token(20) + ...
fn decode_v3_packed_path_at(calldata: &[u8], path_offset: usize) -> Option<Vec<Address>> {
    if calldata.len() < path_offset + 32 {
        return None;
    }
    let path_len = read_usize(calldata, path_offset);
    if path_len < 43 || path_len > 500 {
        return None;
    } // min: 20+3+20
    let path_start = path_offset + 32;
    if calldata.len() < path_start + path_len {
        return None;
    }
    decode_v3_packed_path(&calldata[path_start..path_start + path_len])
}

fn decode_v3_packed_path(packed: &[u8]) -> Option<Vec<Address>> {
    if packed.len() < 20 {
        return None;
    }
    let mut addresses = Vec::new();
    let first = Address::from_slice(&packed[..20]);
    if first.is_zero() {
        return None;
    }
    addresses.push(first);
    let mut offset = 20;
    while offset + 23 <= packed.len() {
        offset += 3;
        let addr = Address::from_slice(&packed[offset..offset + 20]);
        if addr.is_zero() {
            return None;
        }
        addresses.push(addr);
        offset += 20;
    }
    if addresses.len() < 2 {
        return None;
    }
    Some(addresses)
}

/// Decode Solidly route array. `words_per_entry`: 3 for (from,to,stable), 4 for factory variant.
fn decode_solidly_route(
    calldata: &[u8],
    route_offset: usize,
    words_per_entry: usize,
) -> Option<Vec<Address>> {
    if calldata.len() < route_offset + 32 {
        return None;
    }
    let length = read_usize(calldata, route_offset);
    if length < 1 || length > 10 {
        return None;
    }
    let bytes_per_entry = words_per_entry * 32;
    let route_start = route_offset + 32;
    if calldata.len() < route_start + length * bytes_per_entry {
        return None;
    }
    let mut path = Vec::with_capacity(length + 1);
    for i in 0..length {
        let entry = route_start + i * bytes_per_entry;
        let from = read_addr(calldata, entry);
        let to = read_addr(calldata, entry + 32);
        if from.is_zero() || to.is_zero() {
            return None;
        }
        if i == 0 {
            path.push(from);
        }
        path.push(to);
    }
    if path.len() < 2 {
        return None;
    }
    Some(path)
}

//  HOP MATCHING

fn match_hops_to_pools(token_path: &[Address], pools: &[PoolInfo]) -> Vec<u64> {
    let mut result = Vec::with_capacity(token_path.len().saturating_sub(1));
    for i in 0..token_path.len().saturating_sub(1) {
        let best = find_best_pool_index_for_pair(token_path[i], token_path[i + 1], pools);
        result.push(best.unwrap_or(u64::MAX));
    }
    result
}

fn find_best_pool_index_for_pair(
    token_a: Address,
    token_b: Address,
    pools: &[PoolInfo],
) -> Option<u64> {
    for pool in pools {
        if (pool.token0 == token_a && pool.token1 == token_b)
            || (pool.token0 == token_b && pool.token1 == token_a)
        {
            return Some(pool.index);
        }
    }
    None
}

//  PAIR LOOKUP WITH RESERVES (for apply_swap_impact)

fn find_best_pool_for_pair<'a>(
    token_a: Address,
    token_b: Address,
    pools: &'a [PoolInfo],
    pool_map: &HashMap<u64, usize>,
    reserves: &HashMap<u64, ReserveData>,
) -> Option<(u64, &'a PoolInfo, ReserveData)> {
    let mut best_idx: Option<u64> = None;
    let mut best_pool: Option<&PoolInfo> = None;
    let mut best_res: Option<ReserveData> = None;
    let mut best_liq = U256::ZERO;

    for pool in pools {
        if !((pool.token0 == token_a && pool.token1 == token_b)
            || (pool.token0 == token_b && pool.token1 == token_a))
        {
            continue;
        }
        let res = match reserves.get(&pool.index) {
            Some(r) if r.success => r,
            _ => continue,
        };
        let liq = match pool.pool_type {
            PoolType::V2 | PoolType::Solidly => res.reserve0.saturating_add(res.reserve1),
            PoolType::V3 | PoolType::Algebra => res.liquidity,
        };
        if liq > best_liq {
            best_liq = liq;
            best_idx = Some(pool.index);
            if let Some(&pos) = pool_map.get(&pool.index) {
                best_pool = pools.get(pos);
                best_res = Some(clone_reserve(res));
            }
        }
    }
    match (best_idx, best_pool, best_res) {
        (Some(idx), Some(pool), Some(res)) => Some((idx, pool, res)),
        _ => None,
    }
}

//  HOP IMPACT

fn apply_hop_impact(
    pool: &PoolInfo,
    res: &ReserveData,
    zero_for_one: bool,
    amount_in: U256,
    modified: &mut HashMap<u64, ReserveData>,
    pool_idx: u64,
) -> Option<U256> {
    if amount_in.is_zero() {
        return None;
    }
    let mod_res = modified.get_mut(&pool_idx)?;
    match pool.pool_type {
        PoolType::V2 | PoolType::Solidly => {
            apply_v2_hop(pool, res, zero_for_one, amount_in, mod_res)
        }
        PoolType::V3 | PoolType::Algebra => {
            apply_v3_hop(pool, res, zero_for_one, amount_in, mod_res)
        }
    }
}

/// Constant-product swap impact (V2 / Solidly volatile and stable).
/// amountOut = (amountIn * feeFactor * reserveOut) / (reserveIn * 10000 + amountIn * feeFactor)
fn apply_v2_hop(
    pool: &PoolInfo,
    res: &ReserveData,
    zero_for_one: bool,
    amount_in: U256,
    mod_res: &mut ReserveData,
) -> Option<U256> {
    let (reserve_in, reserve_out) = if zero_for_one {
        (res.reserve0, res.reserve1)
    } else {
        (res.reserve1, res.reserve0)
    };
    if reserve_in.is_zero() || reserve_out.is_zero() {
        return None;
    }

    // Default 20 bps per LAW G: V2 pool fee default = 20 bps
    let fee_bps = if pool.fee > 0 { pool.fee as u64 } else { 20 };
    if fee_bps >= 10000 {
        return None;
    }

    let fee_factor = U256::from(10000u64 - fee_bps);
    let amount_in_w_fee = amount_in * fee_factor;
    let numerator = amount_in_w_fee * reserve_out;
    let denominator = reserve_in * U256::from(10000u64) + amount_in_w_fee;
    if denominator.is_zero() {
        return None;
    }

    if pool.is_stable {
        // Use actual Solidly stable math (x³y + xy³ = k) via Newton-Raphson
        // instead of constant-product + haircut. This gives accurate victim impact.
        let stable_out = crate::graph::amm_math::sim_solidly_stable_swap(
            pool,
            res,
            zero_for_one,
            amount_in,
            if pool.fee > 0 { pool.fee } else { 20 },
        );
        match stable_out {
            Some(out) if !out.is_zero() && out < reserve_out => {
                if zero_for_one {
                    mod_res.reserve0 = reserve_in + amount_in;
                    mod_res.reserve1 = reserve_out.saturating_sub(out);
                } else {
                    mod_res.reserve1 = reserve_in + amount_in;
                    mod_res.reserve0 = reserve_out.saturating_sub(out);
                }
                return Some(out);
            }
            _ => return None,
        }
    }

    let amount_out = numerator / denominator;
    if amount_out.is_zero() || amount_out >= reserve_out {
        return None;
    }

    if zero_for_one {
        mod_res.reserve0 = reserve_in + amount_in;
        mod_res.reserve1 = reserve_out - amount_out;
    } else {
        mod_res.reserve1 = reserve_in + amount_in;
        mod_res.reserve0 = reserve_out - amount_out;
    }
    Some(amount_out)
}

/// Single-tick V3/Algebra swap impact. Updates sqrtPriceX96 and tick.
fn apply_v3_hop(
    pool: &PoolInfo,
    res: &ReserveData,
    zero_for_one: bool,
    amount_in: U256,
    mod_res: &mut ReserveData,
) -> Option<U256> {
    if res.sqrt_price_x96.is_zero() || res.liquidity.is_zero() {
        return None;
    }

    let fee_ppm = {
        let f = if pool.pool_type == PoolType::Algebra && res.dynamic_fee > 0 {
            res.dynamic_fee as u32
        } else if pool.pool_type == PoolType::V3 {
            // Shadow CL stores tick_spacing in pool.fee, not fee PPM.
            // Use same mapping as amm_math::simulate_pool_swap.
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
        if f == 0 {
            3000u32
        } else {
            f
        }
    };

    let fee_ppm_clamped = (fee_ppm as u64).min(999_999); // prevent underflow
    let fee_numer = U256::from(1_000_000u64) - U256::from(fee_ppm_clamped);
    let amount_after_fee = amount_in * fee_numer / U256::from(1_000_000u64);
    if amount_after_fee.is_zero() {
        return None;
    }

    let sqrt_p = res.sqrt_price_x96;
    let l = res.liquidity;

    let (amount_out, new_sqrt_p) = if zero_for_one {
        let amount_sqrt_p = amount_after_fee * sqrt_p / Q96;
        let denom = l + amount_sqrt_p;
        if denom.is_zero() {
            return None;
        }
        // Guard against overflow in l * sqrt_p (pool too large for single-tick approximation)
        let l_sqrt_p = match l.checked_mul(sqrt_p) {
            Some(v) => v,
            None => return None,
        };
        let new_sqrt_p = (l_sqrt_p + denom - U256::from(1u64)) / denom;
        if new_sqrt_p >= sqrt_p {
            return None;
        }
        let delta = sqrt_p - new_sqrt_p;
        let out = l * delta / Q96;
        if out.is_zero() {
            return None;
        }
        (out, new_sqrt_p)
    } else {
        let delta_sqrt_p = amount_after_fee * Q96 / l;
        let new_sqrt_p = sqrt_p + delta_sqrt_p;
        if new_sqrt_p.is_zero() {
            return None;
        }
        let diff = new_sqrt_p - sqrt_p;
        let product = sqrt_p * new_sqrt_p;
        if product.is_zero() {
            return None;
        }
        let out = l * diff * Q96 / product;
        if out.is_zero() {
            return None;
        }
        (out, new_sqrt_p)
    };

    mod_res.sqrt_price_x96 = new_sqrt_p;
    mod_res.tick = approx_tick_from_sqrt_price(new_sqrt_p);

    if !res.reserve0.is_zero() || !res.reserve1.is_zero() {
        if zero_for_one {
            mod_res.reserve0 = res.reserve0 + amount_in;
            mod_res.reserve1 = res.reserve1.saturating_sub(amount_out);
        } else {
            mod_res.reserve1 = res.reserve1 + amount_in;
            mod_res.reserve0 = res.reserve0.saturating_sub(amount_out);
        }
    }
    Some(amount_out)
}

//  UTILITIES

/// Approximate tick from sqrtPriceX96. Cheap bit-count proxy matching Go's approxTickFromSqrtPrice.
fn approx_tick_from_sqrt_price(sqrt_price_x96: U256) -> i32 {
    if sqrt_price_x96.is_zero() {
        return 0;
    }
    let ratio = sqrt_price_x96 / Q96;
    let bits: i32 = if ratio.is_zero() {
        0
    } else {
        let limbs = ratio.as_limbs();
        let mut b = 0i32;
        for (i, &limb) in limbs.iter().enumerate().rev() {
            if limb != 0 {
                b = (i as i32) * 64 + (64 - limb.leading_zeros() as i32);
                break;
            }
        }
        b
    };
    bits.saturating_mul(13862) / 1000
}

/// Extract EIP-1559 gas params. Falls back to gasPrice for legacy TXs.
fn extract_gas_params(tx: &Transaction, base_fee: U256) -> (u128, u128) {
    let fee_cap: u128 = tx.max_fee_per_gas();
    let tip: u128 = tx.max_priority_fee_per_gas().unwrap_or(0);

    if fee_cap > 0 || tip > 0 {
        return (tip, fee_cap);
    }

    let gas_price = tx.gas_price().unwrap_or(0) as u128;
    if gas_price > 0 {
        let base = base_fee_to_u128(base_fee);
        let derived_tip = gas_price.saturating_sub(base).max(ONE_GWEI);
        return (derived_tip, gas_price);
    }

    (ONE_GWEI, 100 * ONE_GWEI)
}

/// Convert U256 base fee to u128 (safe for any practical Sonic fee ≤ u64).
fn base_fee_to_u128(base_fee: U256) -> u128 {
    let limbs = base_fee.as_limbs();
    if limbs[1] == 0 && limbs[2] == 0 && limbs[3] == 0 {
        limbs[0] as u128
    } else {
        warn!("Base fee exceeds u64; clamping to 500 gwei for gas calc");
        500 * ONE_GWEI
    }
}

/// Deep-copy a ReserveData (U256 is Copy).
fn clone_reserve(r: &ReserveData) -> ReserveData {
    ReserveData {
        pool_index: r.pool_index,
        success: r.success,
        reserve0: r.reserve0,
        reserve1: r.reserve1,
        block_timestamp_last: r.block_timestamp_last,
        sqrt_price_x96: r.sqrt_price_x96,
        tick: r.tick,
        liquidity: r.liquidity,
        dynamic_fee: r.dynamic_fee,
        actual_balance0: r.actual_balance0,
        actual_balance1: r.actual_balance1,
        is_stable: r.is_stable,
        block_number: r.block_number,
        last_update_ts: r.last_update_ts,
    }
}

#[inline(always)]
fn sel_eq(data: &[u8], expected: &[u8; 4]) -> bool {
    data.len() >= 4
        && data[0] == expected[0]
        && data[1] == expected[1]
        && data[2] == expected[2]
        && data[3] == expected[3]
}

#[inline]
fn read_u256(calldata: &[u8], offset: usize) -> U256 {
    if calldata.len() < offset + 32 {
        return U256::ZERO;
    }
    U256::from_be_slice(&calldata[offset..offset + 32])
}

#[inline]
fn read_usize(calldata: &[u8], offset: usize) -> usize {
    if calldata.len() < offset + 32 {
        return 0;
    }
    let w = &calldata[offset..offset + 32];
    u64::from_be_bytes([w[24], w[25], w[26], w[27], w[28], w[29], w[30], w[31]]) as usize
}

#[inline]
fn read_addr(calldata: &[u8], offset: usize) -> Address {
    if calldata.len() < offset + 32 {
        return Address::ZERO;
    }
    Address::from_slice(&calldata[offset + 12..offset + 32])
}

//  TESTS

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_build_competitive_gas_basic() {
        let (tip, fee_cap) = build_competitive_gas(
            2_000_000_000,                // 2 gwei victim tip
            10_000_000_000,               // 10 gwei victim fee_cap
            U256::from(1_000_000_000u64), // 1 gwei base fee
            500,
        );
        assert!(tip >= 3 * ONE_GWEI, "tip >= 3 gwei absolute floor");
        assert!(fee_cap >= tip, "fee_cap >= tip (EIP-1559 invariant)");
        assert!(
            tip > 2_000_000_000,
            "tip should be bumped above victim (110%)"
        );
    }

    #[test]
    fn test_build_competitive_gas_zero_victim() {
        // base_fee = 1 gwei → abs_floor = max(3 gwei, 0.1 gwei) = 3 gwei
        // victim_tip=0 → min_tip = max(base/5=0.2 gwei, 3 gwei) = 3 gwei
        let (tip, fee_cap) = build_competitive_gas(0, 0, U256::from(1_000_000_000u64), 500);
        assert_eq!(tip, 3 * ONE_GWEI, "zero-victim tip should be 3 gwei floor");
        assert!(fee_cap >= tip);
    }

    #[test]
    fn test_build_competitive_gas_cap_applied() {
        let (tip, fee_cap) = build_competitive_gas(
            100 * ONE_GWEI,
            200 * ONE_GWEI,
            U256::ZERO,
            5, // cap = 5 gwei
        );
        assert!(tip <= 5 * ONE_GWEI, "tip capped at 5 gwei, got {}", tip);
        assert!(
            fee_cap <= 5 * ONE_GWEI,
            "fee_cap capped at 5 gwei, got {}",
            fee_cap
        );
        assert!(tip <= fee_cap);
    }

    #[test]
    fn test_approx_tick_zero() {
        assert_eq!(approx_tick_from_sqrt_price(U256::ZERO), 0);
    }

    #[test]
    fn test_approx_tick_near_zero() {
        let tick = approx_tick_from_sqrt_price(Q96); // sqrtPrice = 1.0 → tick ≈ 0
        assert!(tick.abs() < 500, "tick near Q96 should be ~0, got {}", tick);
    }

    #[test]
    fn test_decode_v2_path() {
        let mut calldata = vec![0u8; 32]; // length = 2
        calldata[31] = 2;
        let addr1: Vec<u8> = [0u8; 12]
            .iter()
            .chain([0x11u8; 20].iter())
            .copied()
            .collect();
        let addr2: Vec<u8> = [0u8; 12]
            .iter()
            .chain([0x22u8; 20].iter())
            .copied()
            .collect();
        calldata.extend_from_slice(&addr1);
        calldata.extend_from_slice(&addr2);
        let path = decode_v2_path(&calldata, 0).unwrap();
        assert_eq!(path.len(), 2);
        assert_eq!(path[0], Address::from([0x11u8; 20]));
        assert_eq!(path[1], Address::from([0x22u8; 20]));
    }

    #[test]
    fn test_clone_reserve_independence() {
        let original = ReserveData::new(1);
        let mut cloned = clone_reserve(&original);
        cloned.reserve0 = U256::from(9999u64);
        assert_eq!(
            original.reserve0,
            U256::ZERO,
            "original must not be affected"
        );
    }

    #[test]
    fn test_v2_hop_impact() {
        use crate::types::{PoolInfo, PoolType};
        let pool = PoolInfo {
            index: 0,
            pool_type: PoolType::V2,
            pool: Address::ZERO,
            token0: Address::from([1u8; 20]),
            token1: Address::from([2u8; 20]),
            decimals0: 18,
            decimals1: 18,
            fee: 20,
            active: true,
            is_stable: false,
            is_ramses_cl: false,
            is_algebra: false,
            dex_name: "test".to_string(),
        };
        let scale = U256::from(1_000_000u64) * U256::from(1_000_000_000_000_000_000u64);
        let res = ReserveData {
            pool_index: 0,
            success: true,
            reserve0: scale,
            reserve1: scale,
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
        let mut mod_res = clone_reserve(&res);
        let amount_in = U256::from(1_000_000_000_000_000_000u64);
        let out = apply_v2_hop(&pool, &res, true, amount_in, &mut mod_res).unwrap();
        assert!(out > U256::ZERO);
        assert!(out < amount_in, "output < input (fee + slippage)");
        assert_eq!(mod_res.reserve0, res.reserve0 + amount_in);
        assert_eq!(mod_res.reserve1, res.reserve1 - out);
    }

    #[test]
    fn test_sel_eq() {
        let data = [0x38u8, 0xed, 0x17, 0x39, 0x00];
        assert!(sel_eq(&data, &SEL_V2_EXACT_IN));
        assert!(!sel_eq(&data, &SEL_V2_EXACT_ETH));
    }

    #[test]
    fn test_read_addr() {
        let mut word = [0u8; 32];
        word[12..].copy_from_slice(&[0xabu8; 20]);
        assert_eq!(read_addr(&word, 0), Address::from([0xabu8; 20]));
    }
}
