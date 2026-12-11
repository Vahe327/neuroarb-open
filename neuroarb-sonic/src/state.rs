use alloy::primitives::{Address, U256};
use dashmap::{DashMap, DashSet};

use parking_lot::RwLock;
use rust_decimal::Decimal;
use std::collections::{HashMap, HashSet};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Instant;
use tokio::sync::broadcast;

use crate::graph::evaluator::DiagCounters;
use crate::graph::SonicGraph;
use crate::storage::RedisClient;
use crate::types::{PoolInfo, ReserveData};

//  SHARED STATE

/// All shared mutable state for the Sonic executor.
/// Wrapped in Arc for concurrent access from block loop, mempool scanner, and API.
pub(crate) struct SharedState {
    /// All registered pools (indexed by pool_index).
    pub(crate) pools: RwLock<HashMap<u64, PoolInfo>>,
    /// Ordered pool list for iteration (same data as pools map).
    pub(crate) pool_list: RwLock<Vec<PoolInfo>>,
    /// Pool index -> position in pool_list (for O(1) lookup).
    pub(crate) pool_map: RwLock<HashMap<u64, usize>>,
    /// Pool address -> pool index (for event/mempool processing).
    pub(crate) pool_addr_to_index: Arc<DashMap<Address, u64>>,
    /// Current reserves for all pools.
    pub(crate) reserves: RwLock<HashMap<u64, ReserveData>>,
    /// Token graph with precomputed routes.
    pub(crate) graph: Arc<SonicGraph>,
    /// Token blacklist (session + permanent + phantom tracker).
    pub(crate) blacklist: Arc<crate::types::TokenBlacklist>,
    /// wS USD price (cached, refreshed every N seconds).
    pub(crate) sonic_price_usd: RwLock<Decimal>,
    /// Timestamp of last sonic price refresh.
    pub(crate) sonic_price_last_refresh: RwLock<Instant>,
    /// Latest processed block number.
    pub(crate) latest_block: Arc<AtomicU64>,
    /// Highest processed block (DAG-aware, only advances forward).
    pub(crate) highest_processed_block: AtomicU64,
    /// Total scan cycles since startup.
    pub(crate) total_scans: AtomicU64,
    /// Total profitable opportunities found.
    pub(crate) total_opps_found: AtomicU64,
    /// Total transactions executed (sent on-chain).
    pub(crate) total_executed: AtomicU64,
    /// Total on-chain reverts.
    pub(crate) total_reverts: AtomicU64,
    /// Total cumulative profit in USD.
    pub(crate) total_profit_usd: RwLock<Decimal>,
    /// Consecutive revert counter for circuit breaker.
    pub(crate) consecutive_reverts: AtomicU64,
    /// Circuit breaker: paused until this instant.
    pub(crate) circuit_breaker_until: RwLock<Option<Instant>>,
    /// Whether executor is currently active (not circuit-breaker paused).
    pub(crate) is_active: AtomicBool,
    /// Last scan cycle duration in milliseconds.
    pub(crate) last_scan_duration_ms: AtomicU64,
    /// Diagnostic counters for the current scan cycle.
    pub(crate) diag: DiagCounters,
    /// Last detected opportunity (for stats broadcast).
    pub(crate) last_opp_json: RwLock<Option<String>>,
    /// Mempool stats reference (if mempool is enabled).
    pub(crate) mempool_stats: RwLock<Option<Arc<crate::mempool::MempoolStats>>>,
    /// Set of staked/LST tokens for profit capping.
    pub(crate) staked_tokens: HashSet<Address>,
    // Sonic allows multiple transactions in flight, so there is no single-TX gate.
    /// Aave V3 flash loan maximum amounts per token (pre-fetched).
    pub(crate) aave_flash_max: RwLock<HashMap<Address, U256>>,
    /// Dynamically discovered flashable base tokens from BEETS Vault (populated at startup).
    /// Contains (token_address, vault_balance_wei) for tokens with >= min_balance_wei in BEETS.
    /// Fallback: hardcoded sonic_base_tokens() are always included.
    pub(crate) flashable_tokens: RwLock<Vec<(Address, U256)>>,
    /// Merged base token list for graph building: BEETS-discovered + hardcoded fallback.
    /// Contains (token_address, decimals). Used by graph rebuild calls to preserve
    /// the dynamic base token set discovered at startup.
    pub(crate) flashable_base_for_graph: RwLock<Vec<(Address, u8)>>,

    // Wallet info for frontend display
    /// Wallet address (set at startup).
    pub(crate) wallet_address: RwLock<String>,
    /// Contract address (set at startup).
    pub(crate) contract_address: RwLock<String>,
    /// Native S balance (wei string, updated periodically).
    pub(crate) wallet_balance_s: RwLock<String>,
    /// wS (wrapped Sonic) balance (wei string, updated periodically).
    pub(crate) wallet_balance_ws: RwLock<String>,
    /// Contract native S balance (wei string, updated periodically).
    pub(crate) contract_balance_s: RwLock<String>,
    /// Contract token balances: Vec<(symbol, balance_human_readable)>.
    pub(crate) contract_token_balances: RwLock<Vec<(String, String)>>,
    /// Start timestamp (unix seconds).
    pub(crate) start_time_secs: AtomicU64,

    // Timing fields for frontend display
    /// Last route evaluation duration in milliseconds.
    pub(crate) last_route_eval_ms: AtomicU64,
    /// Last simulation duration in milliseconds.
    pub(crate) last_sim_ms: AtomicU64,
    /// Last execution (TX send) duration in milliseconds.
    pub(crate) last_exec_ms: AtomicU64,

    // Recent events ring buffer for frontend
    /// Last N events for the "event feed" panel. Capped at 50 entries.
    pub(crate) recent_events: RwLock<Vec<serde_json::Value>>,

    // Route loss tracking (populated by receipt.rs)
    /// Routes that lost money on real execution → cooldown until block_num.
    /// Receipt tracker adds here when net_after_gas < 0.
    /// Main loop reads to skip unprofitable routes.
    pub(crate) route_loss_cooldown: DashMap<String, u64>,

    /// Pool indices marked dirty by the WS event subscription callback.
    /// Drained at the start of each scan cycle and merged into changed_pools.
    /// This bridges the gap between WS event arrival and the next block-based scan.
    pub(crate) event_dirty_pools: Arc<DashSet<u64>>,
}

//  STATS HELPER FUNCTIONS

/// Broadcast stats to WebSocket clients and Redis.
/// Builds a nested execution_monitor message matching the AVAX Rust bot format
/// so the Go proxy can forward them identically to the frontend.
pub(crate) fn broadcast_stats(
    state: &Arc<SharedState>,
    redis: &Arc<RedisClient>,
    monitor_tx: &broadcast::Sender<String>,
    latest_stats: &Arc<parking_lot::RwLock<String>>,
    graph: &Arc<SonicGraph>,
) {
    let block = state.latest_block.load(Ordering::Relaxed);
    let total_scans = state.total_scans.load(Ordering::Relaxed);
    let total_opps = state.total_opps_found.load(Ordering::Relaxed);
    let total_executed = state.total_executed.load(Ordering::Relaxed);
    let total_reverts = state.total_reverts.load(Ordering::Relaxed);
    let total_profit = state.total_profit_usd.read().to_string();
    let recent_events_snapshot = serde_json::Value::Array(state.recent_events.read().clone());
    let pools_list_len = state.pool_list.read().len();
    let pools_count = pools_list_len as u64;
    let routes_count = graph.route_count() as u64;
    let scan_ms = state.last_scan_duration_ms.load(Ordering::Relaxed);
    let is_active = state.is_active.load(Ordering::Relaxed);
    let (mp_seen, mp_triggered, mp_matched, _mp_dropped) = get_mempool_stats_full(state);
    let (bl_temp, bl_perm) = get_blacklist_stats(state);
    let active_pools = count_active_reserves(state) as usize;
    let now_ts = chrono::Utc::now().to_rfc3339();

    // Wallet info for frontend
    let wallet_addr = state.wallet_address.read().clone();
    let contract_addr = state.contract_address.read().clone();
    let balance_s = state.wallet_balance_s.read().clone();
    let balance_ws = state.wallet_balance_ws.read().clone();
    let contract_bal = state.contract_balance_s.read().clone();
    let contract_tokens: Vec<serde_json::Value> = state
        .contract_token_balances
        .read()
        .iter()
        .map(|(sym, bal)| serde_json::json!({ "symbol": sym, "balance": bal }))
        .collect();
    let start_secs = state.start_time_secs.load(Ordering::Relaxed);

    // Build nested ChainMonitorStats for "sonic" chain — matches AVAX format
    let chain_stats = serde_json::json!({
        "chain": "sonic",
        "enabled": is_active,
        "block_num": block,
        "timestamp": now_ts,
        "total_scans": total_scans,
        "scan_duration_ms": scan_ms as i64,
        "routes_total": routes_count as usize,
        "pools_active": active_pools,
        "pools_total": pools_list_len,
        "rejections": {},
        "total_opps_found": total_opps,
        "total_executed": total_executed,
        "total_reverts": total_reverts,
        "total_profit": total_profit,
        "detector_received": total_opps,
        "detector_preflight_reject": 0u64,
        "detector_sim_fail": 0u64,
        "detector_executed": total_executed,
        "timing": {
            "block_to_scan_ms": 0i64,
            "scan_ms": scan_ms as i64,
            "route_ms": state.last_route_eval_ms.load(Ordering::Relaxed) as i64,
            "sim_ms": state.last_sim_ms.load(Ordering::Relaxed) as i64,
            "exec_ms": state.last_exec_ms.load(Ordering::Relaxed) as i64,
            "total_ms": scan_ms as i64,
        },
        "mempool": {
            "total_pending": mp_seen,
            "total_matched": mp_matched,
            "total_scanned": mp_triggered,
        },
        "blacklist": {
            "temp_count": bl_temp,
            "perm_count": bl_perm,
            "deactivated_pools": 0usize,
        },
        "recent_events": recent_events_snapshot,
    });

    // Build ExecutionMonitorData wrapper — matches AVAX format + wallet info for Sonic page
    let monitor_data = serde_json::json!({
        "chains": {
            "sonic": chain_stats,
        },
        "timestamp": now_ts,
        "detector_opps": serde_json::Value::Null,
        "wallet": {
            "address": wallet_addr,
            "contract": contract_addr,
            "balance_s": balance_s,
            "balance_ws": balance_ws,
            "contract_balance_s": contract_bal,
            "contract_tokens": contract_tokens,
            "started_at": start_secs,
        },
    });

    // Also build a flat stats snapshot for Redis and /api/stats endpoint
    let stats_json = serde_json::json!({
        "chain": "sonic",
        "block": block,
        "total_scans": total_scans,
        "total_opps": total_opps,
        "total_executed": total_executed,
        "total_reverts": total_reverts,
        "total_profit_usd": total_profit,
        "pools_monitored": pools_count,
        "routes_precomputed": routes_count,
        "mempool_txs_seen": mp_seen,
        "scan_duration_ms": scan_ms,
        "mempool_triggers": mp_triggered,
    });

    // Update Prometheus counters (delta-based) and gauges.
    let consecutive_reverts = state.consecutive_reverts.load(Ordering::Relaxed);
    let circuit_breaker_active = state
        .circuit_breaker_until
        .read()
        .as_ref()
        .map(|until| Instant::now() < *until)
        .unwrap_or(false);
    let blacklisted = state.blacklist.permanent_count() as u64;
    let profit_f64: f64 = state
        .total_profit_usd
        .read()
        .to_string()
        .parse()
        .unwrap_or(0.0);

    crate::metrics::sync_counters(
        total_scans,
        total_opps,
        total_executed,
        total_reverts,
        mp_seen,
        mp_triggered,
    );
    crate::metrics::update_from_state(
        block,
        scan_ms,
        pools_count,
        routes_count,
        profit_f64,
        consecutive_reverts,
        circuit_breaker_active,
        blacklisted,
    );

    // Broadcast nested monitor_data to WS (matches AVAX format)
    if let Ok(monitor_json) = serde_json::to_string(&monitor_data) {
        let _ = monitor_tx.send(monitor_json);
    }

    // Store flat snapshot in Redis and /api/stats
    if let Ok(json_str) = serde_json::to_string(&stats_json) {
        *latest_stats.write() = json_str.clone();
        redis.set_stats(&json_str);
    }
}

/// Get mempool scanner stats (if available).
/// Returns (pending_seen, triggered).
pub(crate) fn get_mempool_stats(state: &SharedState) -> (u64, u64) {
    let guard = state.mempool_stats.read();
    if let Some(ref stats) = *guard {
        (
            stats.total_pending.load(Ordering::Relaxed),
            stats.total_triggered.load(Ordering::Relaxed),
        )
    } else {
        (0, 0)
    }
}

/// Get full mempool scanner stats (if available).
/// Returns (pending_seen, triggered, matched, dropped).
pub(crate) fn get_mempool_stats_full(state: &SharedState) -> (u64, u64, u64, u64) {
    let guard = state.mempool_stats.read();
    if let Some(ref stats) = *guard {
        (
            stats.total_pending.load(Ordering::Relaxed),
            stats.total_triggered.load(Ordering::Relaxed),
            stats.total_matched.load(Ordering::Relaxed),
            stats.total_dropped.load(Ordering::Relaxed),
        )
    } else {
        (0, 0, 0, 0)
    }
}

/// Get blacklist stats (temp count, permanent count).
pub(crate) fn get_blacklist_stats(state: &SharedState) -> (usize, usize) {
    let block = state.latest_block.load(Ordering::Relaxed);
    let temp = state.blacklist.session_count(block);
    let perm = state.blacklist.permanent_count();
    (temp, perm)
}

/// Maximum number of events in the ring buffer.
const MAX_RECENT_EVENTS: usize = 50;

/// Push an event into the recent_events ring buffer.
/// Evicts oldest events when buffer is full.
pub(crate) fn push_event(state: &SharedState, event: serde_json::Value) {
    let mut events = state.recent_events.write();
    events.push(event);
    if events.len() > MAX_RECENT_EVENTS {
        let excess = events.len() - MAX_RECENT_EVENTS;
        events.drain(..excess);
    }
}

/// Count pools with active (non-zero) reserves.
pub(crate) fn count_active_reserves(state: &SharedState) -> u32 {
    let reserves = state.reserves.read();
    let pools = state.pools.read();
    let mut count = 0u32;
    for (idx, rd) in reserves.iter() {
        if let Some(pool) = pools.get(idx) {
            if rd.has_liquidity(pool.pool_type) {
                count += 1;
            }
        }
    }
    count
}
