pub mod honeypot;

use alloy::primitives::{Address, U256};
use dashmap::DashMap;
use eyre::Result;
use parking_lot::RwLock;
use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Instant, SystemTime, UNIX_EPOCH};
use tracing::{debug, error, info, warn};

use crate::chain::client::{ContractPoolInfo, ContractReserveData, EvmClient};
use crate::chain::events::EventProcessor;
use crate::config::AppConfig;
use crate::types::pool::{PoolInfo, PoolType, ReserveData};

// Pool Scanner — loads pools and scans reserves via Multicall3

/// Failure count threshold: pools that fail this many times consecutively
/// are excluded from scanning to avoid wasting multicall gas.
const FAILURE_THRESHOLD: u32 = 5;

/// PoolScanner handles:
/// 1. Initial pool loading from on-chain contract (getPoolBatch)
/// 2. Reserve scanning via Multicall3 batched calls (scanReserves)
/// 3. Failure tracking per pool index (bad pools filtered out)
/// 4. Merging event cache data with scan results (DAG-aware)
pub struct PoolScanner {
    /// Shared EVM client for RPC calls.
    client: Arc<EvmClient>,

    /// Shared reserve store: indexed by pool_index.
    /// All writers (scan, event merge) go through this single store.
    reserves: Arc<RwLock<Vec<ReserveData>>>,

    /// Pool failure counters: pool_index -> (consecutive failure count, last failure time).
    /// Pools exceeding FAILURE_THRESHOLD within the decay window are skipped.
    /// Counters automatically decay after 5 minutes of no failures.
    failure_counts: DashMap<u64, (u32, Instant)>,

    /// Stale timeout in seconds from config.
    stale_timeout_secs: u64,

    /// Scan batch size from config (Multicall3 calls per batch).
    scan_batch_size: usize,

    /// Number of parallel scan batches.
    scan_concurrency: usize,

    /// Total scan count for diagnostics.
    total_scans: AtomicU64,

    /// Last scan duration in milliseconds.
    last_scan_duration_ms: AtomicU64,
}

impl PoolScanner {
    /// Create a new PoolScanner from config.
    pub fn new(
        client: Arc<EvmClient>,
        reserves: Arc<RwLock<Vec<ReserveData>>>,
        config: &AppConfig,
    ) -> Self {
        Self {
            client,
            reserves,
            failure_counts: DashMap::with_capacity(4096),
            stale_timeout_secs: config.scanner.stale_timeout_secs,
            scan_batch_size: config.scanner.scan_batch_size as usize,
            scan_concurrency: config.scanner.scan_concurrency as usize,
            total_scans: AtomicU64::new(0),
            last_scan_duration_ms: AtomicU64::new(0),
        }
    }

    /// Get reference to the shared reserve store.
    pub fn reserves(&self) -> &Arc<RwLock<Vec<ReserveData>>> {
        &self.reserves
    }

    /// Total number of scans performed.
    pub fn total_scans(&self) -> u64 {
        self.total_scans.load(Ordering::Relaxed)
    }

    /// Duration of the last scan in milliseconds.
    pub fn last_scan_duration_ms(&self) -> u64 {
        self.last_scan_duration_ms.load(Ordering::Relaxed)
    }

    // Pool Loading

    /// Load all registered pools from the SonicFlashBot contract.
    ///
    /// Calls getPoolCount() to determine the total number of pools,
    /// then calls getPoolBatch() in batches to load all pool metadata.
    /// Converts the on-chain ContractPoolInfo into our PoolInfo struct.
    ///
    /// Also initializes the reserve store with empty entries for each pool.
    pub async fn load_pools_from_contract(
        client: &Arc<EvmClient>,
        config: &AppConfig,
    ) -> Result<Vec<PoolInfo>> {
        let start = Instant::now();

        let pool_count = client
            .get_pool_count()
            .await
            .map_err(|e| eyre::eyre!("load_pools_from_contract: getPoolCount failed: {}", e))?;

        if pool_count == 0 {
            warn!("No pools registered in the contract");
            return Ok(Vec::new());
        }

        info!(pool_count = pool_count, "Loading pools from contract");

        let batch_size = config.scanner.scan_batch_size as u64;
        let mut all_pools: Vec<PoolInfo> = Vec::with_capacity(pool_count as usize);

        // Load in batches
        let mut loaded = 0u64;
        while loaded < pool_count {
            let count = (pool_count - loaded).min(batch_size);
            match client.get_pool_batch(loaded, count).await {
                Ok(batch) => {
                    for (idx, cp) in batch {
                        match convert_contract_pool(idx, &cp) {
                            Some(pool) => all_pools.push(pool),
                            None => {
                                debug!(
                                    pool_index = idx,
                                    pool_type = cp.poolType,
                                    "Skipping pool with unknown pool type"
                                );
                            }
                        }
                    }
                    loaded += count;
                }
                Err(e) => {
                    error!(
                        from = loaded,
                        count = count,
                        error = %e,
                        "getPoolBatch failed, retrying with smaller batch"
                    );
                    // Retry one-by-one for the failed range
                    for idx in loaded..loaded + count {
                        match client.get_pool_batch(idx, 1).await {
                            Ok(batch) => {
                                for (i, cp) in batch {
                                    if let Some(pool) = convert_contract_pool(i, &cp) {
                                        all_pools.push(pool);
                                    }
                                }
                            }
                            Err(e2) => {
                                warn!(
                                    pool_index = idx,
                                    error = %e2,
                                    "Failed to load individual pool, skipping"
                                );
                            }
                        }
                    }
                    loaded += count;
                }
            }

            if loaded > 0 && loaded % 1000 == 0 {
                debug!(loaded = loaded, total = pool_count, "Pool loading progress");
            }
        }

        let active_count = all_pools.iter().filter(|p| p.active).count();
        let elapsed = start.elapsed();

        info!(
            total = all_pools.len(),
            active = active_count,
            elapsed_ms = elapsed.as_millis() as u64,
            "Pool loading complete"
        );

        Ok(all_pools)
    }

    // Reserve Scanning

    /// Scan reserves for the given pool indices.
    ///
    /// Uses the EvmClient's scan_reserves method which internally handles
    /// Multicall3 batching and concurrency. Results are parsed from
    /// ContractReserveData and written into the shared reserve store.
    ///
    /// DAG-aware: only updates a pool's reserves if the new block_number
    /// is >= the stored block_number (prevents out-of-order corruption).
    ///
    /// Returns the number of successfully updated reserves.
    pub async fn scan_reserves_for_indices(
        &self,
        indices: &[u64],
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
        current_block: u64,
    ) -> u64 {
        if indices.is_empty() {
            return 0;
        }

        let start = Instant::now();

        // Filter out indices that have exceeded the failure threshold
        let filtered_indices: Vec<u64> = indices
            .iter()
            .copied()
            .filter(|idx| {
                match self.failure_counts.get(idx) {
                    Some(entry) => {
                        let (count, last_failure) = *entry;
                        // Decay: if no failures in 5 minutes, reset and allow scanning
                        if last_failure.elapsed() > std::time::Duration::from_secs(300) {
                            true
                        } else {
                            count < FAILURE_THRESHOLD
                        }
                    }
                    None => true,
                }
            })
            .collect();

        if filtered_indices.is_empty() {
            return 0;
        }

        // Call the client's scan_reserves which handles multicall batching
        let contract_results = match self.client.scan_reserves(&filtered_indices).await {
            Ok(results) => results,
            Err(e) => {
                error!(
                    error = %e,
                    indices_count = filtered_indices.len(),
                    "scan_reserves RPC call failed"
                );
                // Increment failure count for all indices in this batch
                for idx in &filtered_indices {
                    self.failure_counts
                        .entry(*idx)
                        .and_modify(|(c, t)| {
                            *c = c.saturating_add(1);
                            *t = Instant::now();
                        })
                        .or_insert((1, Instant::now()));
                }
                return 0;
            }
        };

        let now_ts = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs();

        let mut updated = 0u64;
        let mut failed = 0u64;

        // Write results into the shared reserve store
        let mut reserves_guard = self.reserves.write();

        for crd in &contract_results {
            let pool_index = crd.poolIndex.to::<u64>();

            if !crd.success {
                failed += 1;
                self.failure_counts
                    .entry(pool_index)
                    .and_modify(|(c, t)| {
                        *c = c.saturating_add(1);
                        *t = Instant::now();
                    })
                    .or_insert((1, Instant::now()));
                continue;
            }

            // Reset failure count on success
            self.failure_counts.remove(&pool_index);

            // Look up pool info for type-aware parsing
            let pool_type = match pool_map.get(&pool_index) {
                Some(&pos) => {
                    if let Some(pool) = pools.get(pos) {
                        pool.pool_type
                    } else {
                        continue;
                    }
                }
                None => continue,
            };

            // Ensure reserve store is large enough
            let store_idx = pool_index as usize;
            while reserves_guard.len() <= store_idx {
                let new_idx = reserves_guard.len() as u64;
                reserves_guard.push(ReserveData::new(new_idx));
            }

            let existing = &mut reserves_guard[store_idx];

            // DAG-aware: only update if current_block >= stored block
            if current_block < existing.block_number {
                continue;
            }

            // Parse ContractReserveData into ReserveData based on pool type
            parse_contract_reserve_data(crd, existing, pool_type, current_block, now_ts);
            updated += 1;
        }

        drop(reserves_guard);

        let elapsed = start.elapsed();
        self.total_scans.fetch_add(1, Ordering::Relaxed);
        self.last_scan_duration_ms
            .store(elapsed.as_millis() as u64, Ordering::Relaxed);

        if failed > 0 {
            debug!(
                updated = updated,
                failed = failed,
                total = contract_results.len(),
                elapsed_ms = elapsed.as_millis() as u64,
                "Reserve scan complete (some failures)"
            );
        }

        updated
    }

    /// Full reserve scan: scan ALL active pool indices.
    /// Used as a safety net (every full_scan_interval_blocks).
    pub async fn full_scan(
        &self,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
        current_block: u64,
    ) -> u64 {
        let active_indices: Vec<u64> = pools.iter().filter(|p| p.active).map(|p| p.index).collect();

        if active_indices.is_empty() {
            return 0;
        }

        let start = Instant::now();
        info!(
            pool_count = active_indices.len(),
            block = current_block,
            "Starting full reserve scan"
        );

        let updated = self
            .scan_reserves_for_indices(&active_indices, pools, pool_map, current_block)
            .await;

        let elapsed = start.elapsed();
        info!(
            updated = updated,
            total = active_indices.len(),
            elapsed_ms = elapsed.as_millis() as u64,
            block = current_block,
            "Full reserve scan complete"
        );

        updated
    }

    /// Merge event cache data into the reserve store.
    ///
    /// For each pool that has cached event data newer than the current
    /// reserve store data, update the store with the event data.
    /// This provides real-time reserve updates between Multicall scans.
    pub fn merge_event_cache(
        &self,
        event_processor: &EventProcessor,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
    ) {
        let event_cache = event_processor.event_cache();
        let now_ts = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs();

        let mut reserves_guard = self.reserves.write();
        let mut merged = 0u64;

        for entry in event_cache.iter() {
            let pool_index = *entry.key();
            let cache_entry = entry.value();

            let store_idx = pool_index as usize;
            if store_idx >= reserves_guard.len() {
                continue;
            }

            let existing = &mut reserves_guard[store_idx];

            // DAG-aware: only merge if event block >= stored block
            if cache_entry.last_event_block < existing.block_number {
                continue;
            }

            // Look up pool type
            let pool_type = match pool_map.get(&pool_index) {
                Some(&pos) => {
                    if let Some(pool) = pools.get(pos) {
                        pool.pool_type
                    } else {
                        continue;
                    }
                }
                None => continue,
            };

            match pool_type {
                PoolType::V2 | PoolType::Solidly => {
                    if !cache_entry.reserve0.is_zero() && !cache_entry.reserve1.is_zero() {
                        existing.reserve0 = cache_entry.reserve0;
                        existing.reserve1 = cache_entry.reserve1;
                        existing.block_number = cache_entry.last_event_block;
                        existing.last_update_ts = now_ts;
                        existing.success = true;
                        merged += 1;
                    }
                }
                PoolType::V3 | PoolType::Algebra => {
                    if !cache_entry.sqrt_price_x96.is_zero() && cache_entry.liquidity > 0 {
                        existing.sqrt_price_x96 = cache_entry.sqrt_price_x96;
                        existing.liquidity = U256::from(cache_entry.liquidity);
                        existing.tick = cache_entry.tick;
                        // Also update estimated V3 token balances from event
                        existing.actual_balance0 = cache_entry.reserve0;
                        existing.actual_balance1 = cache_entry.reserve1;
                        existing.block_number = cache_entry.last_event_block;
                        existing.last_update_ts = now_ts;
                        existing.success = true;
                        merged += 1;
                    }
                }
            }
        }

        if merged > 0 {
            debug!(merged = merged, "Merged event cache into reserve store");
        }
    }

    /// Count active (non-stale, non-zero) reserves.
    pub fn count_active_reserves(&self, pools: &[PoolInfo]) -> usize {
        let now_ts = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs();
        let reserves_guard = self.reserves.read();
        let mut count = 0usize;
        for pool in pools {
            if !pool.active {
                continue;
            }
            let idx = pool.index as usize;
            if idx >= reserves_guard.len() {
                continue;
            }
            let rd = &reserves_guard[idx];
            if rd.success
                && rd.has_liquidity(pool.pool_type)
                && !rd.is_stale(self.stale_timeout_secs, now_ts)
            {
                count += 1;
            }
        }
        count
    }

    /// Get a snapshot of reserves for a set of pool indices.
    /// Returns a HashMap of pool_index -> ReserveData (deep copy).
    pub fn get_reserves_snapshot(&self, indices: &[u64]) -> HashMap<u64, ReserveData> {
        let reserves_guard = self.reserves.read();
        let mut snapshot = HashMap::with_capacity(indices.len());
        for &idx in indices {
            let store_idx = idx as usize;
            if store_idx < reserves_guard.len() {
                snapshot.insert(idx, reserves_guard[store_idx].clone());
            }
        }
        snapshot
    }

    /// Initialize the reserve store with empty entries for all pools.
    pub fn init_reserve_store(&self, pool_count: usize) {
        let mut reserves_guard = self.reserves.write();
        reserves_guard.clear();
        reserves_guard.reserve(pool_count);
        for idx in 0..pool_count {
            reserves_guard.push(ReserveData::new(idx as u64));
        }
        info!(capacity = pool_count, "Reserve store initialized");
    }

    /// Get failure count for a specific pool index (with decay).
    pub fn failure_count(&self, pool_index: u64) -> u32 {
        self.failure_counts
            .get(&pool_index)
            .map(|entry| {
                let (count, last_failure) = *entry;
                if last_failure.elapsed() > std::time::Duration::from_secs(300) {
                    0
                } else {
                    count
                }
            })
            .unwrap_or(0)
    }

    /// Reset failure counts (e.g., after contract redeployment).
    pub fn reset_failure_counts(&self) {
        self.failure_counts.clear();
    }

    /// Number of pools currently filtered out due to excessive failures.
    pub fn filtered_pool_count(&self) -> usize {
        self.failure_counts
            .iter()
            .filter(|entry| {
                let (count, last_failure) = *entry.value();
                last_failure.elapsed() <= std::time::Duration::from_secs(300)
                    && count >= FAILURE_THRESHOLD
            })
            .count()
    }
}

// Helper: Convert ContractPoolInfo to PoolInfo

/// Convert a contract-returned pool info into our internal PoolInfo struct.
/// Returns None for unknown pool types.
fn convert_contract_pool(index: u64, cp: &ContractPoolInfo) -> Option<PoolInfo> {
    let pool_type = PoolType::from_u8(cp.poolType)?;

    // Determine DEX name based on pool type and address patterns.
    // In production, this mapping comes from the pool discovery system,
    // but for pools loaded directly from the contract, we use the pool type
    // as a best-effort heuristic.
    let dex_name = match pool_type {
        PoolType::V2 => "spookyswap_v2",
        PoolType::V3 => "v3_pool",
        PoolType::Solidly => "solidly_pool",
        PoolType::Algebra => "swapx",
    };

    // Determine is_stable from fee heuristic for Solidly pools:
    // Solidly stable pools typically have lower fees.
    // This is a best-effort — the real is_stable comes from the pool contract.
    // The reserve scanner will read the actual isStable from on-chain data.
    let is_stable = false; // Default false; actual is_stable comes from ReserveData after scan

    Some(PoolInfo {
        index,
        pool_type,
        pool: cp.pool,
        token0: cp.token0,
        token1: cp.token1,
        decimals0: cp.decimals0,
        decimals1: cp.decimals1,
        fee: cp.fee.to::<u32>(),
        active: cp.active,
        is_stable,
        is_ramses_cl: false, // Will be determined during DEX-aware pool sync
        is_algebra: pool_type == PoolType::Algebra,
        dex_name: dex_name.to_string(),
    })
}

// Helper: Parse ContractReserveData into ReserveData

/// Parse contract-returned reserve data into our internal ReserveData struct.
///
/// Handles all 4 pool types:
/// - V2: reserve0, reserve1, blockTimestampLast
/// - V3: sqrtPriceX96 (from reserveX), tick (from activeId), liquidity (from liq),
///        actualBalance0 (from reserve0), actualBalance1 (from reserve1)
/// - Solidly: reserve0, reserve1, isStable (from dynamicFee bit)
/// - Algebra: sqrtPriceX96 (from reserveX), tick (from activeId), liquidity (from liq),
///            dynamicFee, actualBalance0 (from reserve0), actualBalance1 (from reserve1)
///
/// The ContractReserveData uses a union layout — fields have different meanings
/// depending on pool type. This function correctly interprets each field.
fn parse_contract_reserve_data(
    crd: &ContractReserveData,
    rd: &mut ReserveData,
    pool_type: PoolType,
    block_number: u64,
    now_ts: u64,
) {
    rd.pool_index = crd.poolIndex.to::<u64>();
    rd.success = crd.success;
    rd.block_number = block_number;
    rd.last_update_ts = now_ts;

    match pool_type {
        PoolType::V2 => {
            // V2: straightforward reserve0/reserve1
            rd.reserve0 = U256::from(crd.reserve0);
            rd.reserve1 = U256::from(crd.reserve1);
            // blockTimestampLast from the lower 32 bits of reserveX
            rd.block_timestamp_last = crd.reserveX.to::<u32>();
        }
        PoolType::V3 => {
            // V3: sqrtPriceX96 in the dedicated field
            rd.sqrt_price_x96 = U256::from(crd.sqrtPriceX96);
            // tick from the int24 field
            rd.tick = crd.tick.as_i32();
            // liquidity from liq field
            rd.liquidity = U256::from(crd.liq);
            // Actual token balances stored in reserve0/reserve1 (these are the
            // pool's real balanceOf, not virtual reserves)
            rd.actual_balance0 = U256::from(crd.reserve0);
            rd.actual_balance1 = U256::from(crd.reserve1);
            // For V3, also populate reserve0/reserve1 as estimated virtual reserves
            // from liquidity and sqrtPrice (for compatibility with has_liquidity check)
            if !rd.sqrt_price_x96.is_zero() && !rd.liquidity.is_zero() {
                let q96 = U256::from(1u128) << 96;
                rd.reserve0 = rd.liquidity * q96 / rd.sqrt_price_x96;
                rd.reserve1 = rd.liquidity * rd.sqrt_price_x96 / q96;
            }
        }
        PoolType::Solidly => {
            // Solidly: reserve0, reserve1 same as V2
            rd.reserve0 = U256::from(crd.reserve0);
            rd.reserve1 = U256::from(crd.reserve1);
            // isStable encoded in the dynamicFee field: nonzero = stable
            rd.is_stable = crd.dynamicFee != 0;
            rd.block_timestamp_last = crd.reserveX.to::<u32>();
        }
        PoolType::Algebra => {
            // Algebra: similar to V3 but with dynamic fee
            rd.sqrt_price_x96 = U256::from(crd.sqrtPriceX96);
            rd.tick = crd.tick.as_i32();
            rd.liquidity = U256::from(crd.liq);
            rd.dynamic_fee = crd.dynamicFee;
            // Actual balances
            rd.actual_balance0 = U256::from(crd.reserve0);
            rd.actual_balance1 = U256::from(crd.reserve1);
            // Estimated virtual reserves (same as V3)
            if !rd.sqrt_price_x96.is_zero() && !rd.liquidity.is_zero() {
                let q96 = U256::from(1u128) << 96;
                rd.reserve0 = rd.liquidity * q96 / rd.sqrt_price_x96;
                rd.reserve1 = rd.liquidity * rd.sqrt_price_x96 / q96;
            }
        }
    }
}

// Helper: Build pool_index -> position map for O(1) lookups

/// Build a mapping from pool_index -> position in the pools Vec.
/// This allows O(1) lookup of pool info by index.
pub fn build_pool_index_map(pools: &[PoolInfo]) -> HashMap<u64, usize> {
    let mut map = HashMap::with_capacity(pools.len());
    for (pos, pool) in pools.iter().enumerate() {
        map.insert(pool.index, pos);
    }
    map
}

/// Build a mapping from pool address -> pool_index.
/// Used by EventProcessor for matching log events to pool indices.
pub fn build_pool_address_to_index(pools: &[PoolInfo]) -> HashMap<Address, u64> {
    let mut map = HashMap::with_capacity(pools.len());
    for pool in pools {
        if pool.active {
            map.insert(pool.pool, pool.index);
        }
    }
    map
}

/// Collect all unique pool indices referenced by a set of precomputed routes.
/// Used for targeted reserve scanning (only scan pools that matter for evaluation).
pub fn collect_route_pool_indices(routes: &[crate::types::route::PrecomputedRoute]) -> Vec<u64> {
    let mut indices = std::collections::HashSet::new();
    for route in routes {
        for step in &route.steps {
            indices.insert(step.pool_index);
        }
    }
    indices.into_iter().collect()
}

/// Identify the wS/USDC pool with the highest liquidity and register it with the client
/// for native token price lookups.
///
/// Accepts V2 and Solidly pools and picks the one with the largest wS reserve.
/// With an empty `reserves` map it falls back to the first pool found.
pub fn find_and_set_ws_usdc_pool(
    pools: &[PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
    client: &Arc<EvmClient>,
) {
    let ws_addr = Address::from_str_radix("039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38", 16);
    let usdc_addr = Address::from_str_radix("29219dd400f2Bf60E5a23d13Be72B486D4038894", 16);

    let (ws_addr, usdc_addr) = match (ws_addr, usdc_addr) {
        (Ok(ws), Ok(usdc)) => (ws, usdc),
        _ => return,
    };

    let mut best_pool: Option<&PoolInfo> = None;
    let mut best_reserve = alloy::primitives::U256::ZERO;

    for pool in pools {
        if !pool.active {
            continue;
        }
        // Accept V2 and Solidly pools (both have direct reserves for price calc)
        if pool.pool_type != PoolType::V2 && pool.pool_type != PoolType::Solidly {
            continue;
        }
        let has_ws = pool.token0 == ws_addr || pool.token1 == ws_addr;
        let has_usdc = pool.token0 == usdc_addr || pool.token1 == usdc_addr;
        if !has_ws || !has_usdc {
            continue;
        }
        // Pick by highest wS reserve
        if let Some(rd) = reserves.get(&pool.index) {
            let ws_reserve = if pool.token0 == ws_addr {
                rd.reserve0
            } else {
                rd.reserve1
            };
            if ws_reserve > best_reserve {
                best_reserve = ws_reserve;
                best_pool = Some(pool);
            }
        } else if best_pool.is_none() {
            // No reserves yet — accept first pool as fallback
            best_pool = Some(pool);
        }
    }

    if let Some(pool) = best_pool {
        let ws_is_token0 = pool.token0 == ws_addr;
        client.set_ws_usdc_pool(pool.pool, ws_is_token0);
        info!(
            pool = %pool.pool,
            pool_index = pool.index,
            ws_reserve = %best_reserve,
            "Found and registered wS/USDC pool for price lookups (highest liquidity)"
        );
    } else {
        warn!("No wS/USDC V2/Solidly pool found among active pools — native price unavailable");
    }
}

// Trait for address parsing without unwrap

trait AddressFromStrRadix {
    fn from_str_radix(hex: &str, radix: u32) -> Result<Address>;
}

impl AddressFromStrRadix for Address {
    fn from_str_radix(hex: &str, _radix: u32) -> Result<Address> {
        let full = format!("0x{}", hex);
        full.parse::<Address>()
            .map_err(|e| eyre::eyre!("Invalid address '{}': {}", full, e))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy::primitives::Uint;

    #[test]
    fn test_build_pool_index_map() {
        let pools = vec![
            PoolInfo {
                index: 5,
                pool_type: PoolType::V2,
                pool: Address::ZERO,
                token0: Address::ZERO,
                token1: Address::ZERO,
                decimals0: 18,
                decimals1: 6,
                fee: 20,
                active: true,
                is_stable: false,
                is_ramses_cl: false,
                is_algebra: false,
                dex_name: "test".to_string(),
            },
            PoolInfo {
                index: 10,
                pool_type: PoolType::V3,
                pool: Address::ZERO,
                token0: Address::ZERO,
                token1: Address::ZERO,
                decimals0: 18,
                decimals1: 18,
                fee: 500,
                active: true,
                is_stable: false,
                is_ramses_cl: false,
                is_algebra: false,
                dex_name: "test".to_string(),
            },
        ];

        let map = build_pool_index_map(&pools);
        assert_eq!(map.get(&5), Some(&0));
        assert_eq!(map.get(&10), Some(&1));
        assert_eq!(map.get(&99), None);
    }

    #[test]
    fn test_convert_contract_pool_valid() {
        let cp = ContractPoolInfo {
            pool: Address::ZERO,
            poolType: 0,
            token0: Address::ZERO,
            token1: Address::ZERO,
            decimals0: 18,
            decimals1: 6,
            fee: Uint::from(20u32),
            active: true,
        };

        let result = convert_contract_pool(42, &cp);
        assert!(result.is_some());
        let pool = result.expect("should convert");
        assert_eq!(pool.index, 42);
        assert_eq!(pool.pool_type, PoolType::V2);
        assert_eq!(pool.fee, 20);
        assert!(pool.active);
    }

    #[test]
    fn test_convert_contract_pool_unknown_type() {
        let cp = ContractPoolInfo {
            pool: Address::ZERO,
            poolType: 99,
            token0: Address::ZERO,
            token1: Address::ZERO,
            decimals0: 18,
            decimals1: 18,
            fee: Uint::from(0u32),
            active: true,
        };

        let result = convert_contract_pool(1, &cp);
        assert!(result.is_none());
    }
}
