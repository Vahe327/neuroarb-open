//! Prometheus metrics for Sonic arbitrage bot.
//! Exported at GET /metrics endpoint.

use lazy_static::lazy_static;
use prometheus::{
    register_gauge, register_int_counter, register_int_gauge, Gauge, IntCounter, IntGauge,
};
use std::sync::atomic::{AtomicU64, Ordering};

lazy_static! {
    // Block processing
    pub static ref LATEST_BLOCK: IntGauge = register_int_gauge!(
        "sonic_latest_block", "Latest processed block number"
    ).unwrap();

    pub static ref SCAN_DURATION_MS: Gauge = register_gauge!(
        "sonic_scan_duration_ms", "Last scan cycle duration in milliseconds"
    ).unwrap();

    // Opportunities
    pub static ref TOTAL_SCANS: IntCounter = register_int_counter!(
        "sonic_total_scans", "Total scan cycles since startup"
    ).unwrap();

    pub static ref TOTAL_OPPS_FOUND: IntCounter = register_int_counter!(
        "sonic_total_opps_found", "Total profitable opportunities found"
    ).unwrap();

    pub static ref TOTAL_EXECUTED: IntCounter = register_int_counter!(
        "sonic_total_executed", "Total transactions sent"
    ).unwrap();

    pub static ref TOTAL_REVERTS: IntCounter = register_int_counter!(
        "sonic_total_reverts", "Total on-chain reverts"
    ).unwrap();

    pub static ref TOTAL_PROFIT_USD: Gauge = register_gauge!(
        "sonic_total_profit_usd", "Total cumulative profit in USD"
    ).unwrap();

    // Pools
    pub static ref POOLS_MONITORED: IntGauge = register_int_gauge!(
        "sonic_pools_monitored", "Number of pools being monitored"
    ).unwrap();

    pub static ref ROUTES_PRECOMPUTED: IntGauge = register_int_gauge!(
        "sonic_routes_precomputed", "Number of precomputed routes"
    ).unwrap();

    // Mempool
    pub static ref MEMPOOL_TXS_SEEN: IntCounter = register_int_counter!(
        "sonic_mempool_txs_seen", "Total pending TXs seen from mempool"
    ).unwrap();

    pub static ref MEMPOOL_TRIGGERS: IntCounter = register_int_counter!(
        "sonic_mempool_triggers", "Total mempool arb scan triggers"
    ).unwrap();

    // Circuit breaker
    pub static ref CIRCUIT_BREAKER_ACTIVE: IntGauge = register_int_gauge!(
        "sonic_circuit_breaker_active", "1 if circuit breaker is active, 0 otherwise"
    ).unwrap();

    pub static ref CONSECUTIVE_REVERTS: IntGauge = register_int_gauge!(
        "sonic_consecutive_reverts", "Current consecutive revert count"
    ).unwrap();

    // Blacklist
    pub static ref BLACKLISTED_TOKENS: IntGauge = register_int_gauge!(
        "sonic_blacklisted_tokens", "Number of permanently blacklisted tokens"
    ).unwrap();
}

// Previous counter values for delta-based IntCounter updates.
static PREV_SCANS: AtomicU64 = AtomicU64::new(0);
static PREV_OPPS: AtomicU64 = AtomicU64::new(0);
static PREV_EXECUTED: AtomicU64 = AtomicU64::new(0);
static PREV_REVERTS: AtomicU64 = AtomicU64::new(0);
static PREV_MP_SEEN: AtomicU64 = AtomicU64::new(0);
static PREV_MP_TRIGGERS: AtomicU64 = AtomicU64::new(0);

/// Increment IntCounters by delta from last call (absolute → monotonic counter).
pub fn sync_counters(
    total_scans: u64,
    total_opps: u64,
    total_executed: u64,
    total_reverts: u64,
    mp_seen: u64,
    mp_triggers: u64,
) {
    let delta = |prev: &AtomicU64, cur: u64| -> u64 {
        let old = prev.swap(cur, Ordering::Relaxed);
        cur.saturating_sub(old)
    };
    TOTAL_SCANS.inc_by(delta(&PREV_SCANS, total_scans));
    TOTAL_OPPS_FOUND.inc_by(delta(&PREV_OPPS, total_opps));
    TOTAL_EXECUTED.inc_by(delta(&PREV_EXECUTED, total_executed));
    TOTAL_REVERTS.inc_by(delta(&PREV_REVERTS, total_reverts));
    MEMPOOL_TXS_SEEN.inc_by(delta(&PREV_MP_SEEN, mp_seen));
    MEMPOOL_TRIGGERS.inc_by(delta(&PREV_MP_TRIGGERS, mp_triggers));
}

/// Update all gauge metrics from shared state.
/// Called from broadcast_stats after computing stats.
pub fn update_from_state(
    block: u64,
    scan_ms: u64,
    pools: u64,
    routes: u64,
    profit: f64,
    consecutive_reverts: u64,
    circuit_breaker_active: bool,
    blacklisted: u64,
) {
    LATEST_BLOCK.set(block as i64);
    SCAN_DURATION_MS.set(scan_ms as f64);
    POOLS_MONITORED.set(pools as i64);
    ROUTES_PRECOMPUTED.set(routes as i64);
    TOTAL_PROFIT_USD.set(profit);
    CONSECUTIVE_REVERTS.set(consecutive_reverts as i64);
    CIRCUIT_BREAKER_ACTIVE.set(if circuit_breaker_active { 1 } else { 0 });
    BLACKLISTED_TOKENS.set(blacklisted as i64);
}

/// Render all metrics in Prometheus text format.
pub fn render() -> String {
    use prometheus::Encoder;
    let encoder = prometheus::TextEncoder::new();
    let metric_families = prometheus::gather();
    let mut buffer = Vec::new();
    encoder
        .encode(&metric_families, &mut buffer)
        .unwrap_or_default();
    String::from_utf8(buffer).unwrap_or_default()
}
