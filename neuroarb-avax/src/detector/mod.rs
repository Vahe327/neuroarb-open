use alloy::primitives::{Address, U256};
use parking_lot::RwLock;
use rust_decimal::Decimal;
use std::collections::{HashMap, HashSet, VecDeque};
use std::str::FromStr;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use tokio::sync::mpsc;
use tracing::{debug, info, warn};

use crate::graph::{evaluate_route_indexed, AvalancheGraph};
use crate::types::*;

/// Known rebasing/wrapped tokens whose balances change automatically between blocks.
/// These produce phantom arbitrage opportunities because the graph-evaluated reserves
/// diverge from actual on-chain balances by the time the transaction executes.
fn rebasing_tokens() -> HashSet<Address> {
    [
        "0x0da67235dD5787D67955420C84ca1cEcd4E5Bb3b", // WMemo (Wonderland wrapped)
        "0xD21CdCA47Fa45A0A51eec030E27AF390ab3aa489", // MEAD — 10% fee-on-transfer
    ]
    .iter()
    .filter_map(|s| Address::from_str(s).ok())
    .collect()
}

/// Ring buffer for recent monitor events (matches Go's monitorEventBuffer of 20).
struct EventRing {
    events: VecDeque<MonitorEvent>,
    max_size: usize,
}

impl EventRing {
    fn new(max_size: usize) -> Self {
        Self {
            events: VecDeque::with_capacity(max_size),
            max_size,
        }
    }

    fn push(&mut self, event: MonitorEvent) {
        if self.events.len() >= self.max_size {
            self.events.pop_front();
        }
        self.events.push_back(event);
    }

    fn snapshot(&self) -> Vec<MonitorEvent> {
        self.events.iter().cloned().collect()
    }
}

/// The arbitrage detector: evaluates routes on each new block.
pub struct Detector {
    pools: Arc<RwLock<Vec<PoolInfo>>>,
    reserves: Arc<RwLock<HashMap<u64, ReserveData>>>,
    graph: Arc<RwLock<Option<AvalancheGraph>>>,
    avax_price_usd: Arc<RwLock<Decimal>>,
    min_profit_usd: Decimal,
    phantom_cap_usd: Decimal,
    opp_tx: mpsc::Sender<Opportunity>,
    eval_tx: mpsc::Sender<OnchainEvalEvent>,
    opp_broadcast_tx: tokio::sync::broadcast::Sender<String>,
    // Shared token blacklist (also used by Executor)
    token_blacklist: Arc<TokenBlacklist>,
    // Stats
    pub total_scans: AtomicU64,
    pub total_opps_found: AtomicU64,
    pub last_scan_duration_ms: AtomicU64,
    pub last_block: AtomicU64,
    recent_events: Arc<RwLock<EventRing>>,
    // Dirty pool tracking: set of pool indices with updated reserves since last eval
    pub dirty_pools: Arc<RwLock<HashSet<u64>>>,
    // Blacklist
    temp_blacklist: Arc<RwLock<HashMap<u64, std::time::Instant>>>, // pool_index -> when blacklisted
    perm_blacklist: Arc<RwLock<HashSet<u64>>>,
    dead_pools: Arc<RwLock<HashMap<u64, u32>>>, // pool_index -> consecutive zero-reserve count
    // Rejections stats
    rejections: Arc<RwLock<HashMap<String, i64>>>,
    // Executor stats (shared Arc references for monitor display)
    exec_total_executed: Arc<AtomicU64>,
    exec_total_success: Arc<AtomicU64>,
    exec_total_reverted: Arc<AtomicU64>,
    exec_total_profit: Arc<RwLock<Decimal>>,
}

impl Detector {
    pub fn new(
        pools: Arc<RwLock<Vec<PoolInfo>>>,
        reserves: Arc<RwLock<HashMap<u64, ReserveData>>>,
        graph: Arc<RwLock<Option<AvalancheGraph>>>,
        avax_price_usd: Arc<RwLock<Decimal>>,
        min_profit_usd: Decimal,
        phantom_cap_usd: Decimal,
        opp_tx: mpsc::Sender<Opportunity>,
        eval_tx: mpsc::Sender<OnchainEvalEvent>,
        opp_broadcast_tx: tokio::sync::broadcast::Sender<String>,
        token_blacklist: Arc<TokenBlacklist>,
        exec_total_executed: Arc<AtomicU64>,
        exec_total_success: Arc<AtomicU64>,
        exec_total_reverted: Arc<AtomicU64>,
        exec_total_profit: Arc<RwLock<Decimal>>,
    ) -> Self {
        Self {
            pools,
            reserves,
            graph,
            avax_price_usd,
            min_profit_usd,
            phantom_cap_usd,
            opp_tx,
            eval_tx,
            opp_broadcast_tx,
            token_blacklist,
            total_scans: AtomicU64::new(0),
            total_opps_found: AtomicU64::new(0),
            last_scan_duration_ms: AtomicU64::new(0),
            last_block: AtomicU64::new(0),
            recent_events: Arc::new(RwLock::new(EventRing::new(20))),
            dirty_pools: Arc::new(RwLock::new(HashSet::new())),
            temp_blacklist: Arc::new(RwLock::new(HashMap::new())),
            perm_blacklist: Arc::new(RwLock::new(HashSet::new())),
            dead_pools: Arc::new(RwLock::new(HashMap::new())),
            rejections: Arc::new(RwLock::new(HashMap::new())),
            exec_total_executed,
            exec_total_success,
            exec_total_reverted,
            exec_total_profit,
        }
    }

    /// Mark pools as dirty (reserves changed).
    pub fn mark_dirty(&self, pool_indices: &[u64]) {
        let mut dirty = self.dirty_pools.write();
        for &idx in pool_indices {
            dirty.insert(idx);
        }
    }

    /// Temporarily blacklist a pool (1 hour).
    pub fn temp_blacklist_pool(&self, pool_index: u64) {
        self.temp_blacklist
            .write()
            .insert(pool_index, std::time::Instant::now());
    }

    /// Check if a pool is blacklisted.
    pub fn is_blacklisted(&self, pool_index: u64) -> bool {
        if self.perm_blacklist.read().contains(&pool_index) {
            return true;
        }
        if let Some(&when) = self.temp_blacklist.read().get(&pool_index) {
            if when.elapsed() < std::time::Duration::from_secs(3600) {
                return true;
            }
        }
        false
    }

    /// Track dead pool (3 consecutive zero-reserve scans -> deactivate).
    /// When a pool gets perm-blacklisted, remove it from dead_pools to save memory.
    /// When a previously dead pool gets liquidity back, also remove from perm_blacklist.
    pub fn track_dead_pool(&self, pool_index: u64, has_reserves: bool) {
        let mut dead = self.dead_pools.write();
        if has_reserves {
            dead.remove(&pool_index);
            // Pool got liquidity back — un-blacklist it so it can be used again
            self.perm_blacklist.write().remove(&pool_index);
        } else {
            let count = dead.entry(pool_index).or_insert(0);
            *count += 1;
            if *count >= 3 {
                self.perm_blacklist.write().insert(pool_index);
                // Already perm-blacklisted, no need to keep tracking in dead_pools
                dead.remove(&pool_index);
            }
        }
    }

    fn increment_rejection(&self, reason: &str) {
        let mut rej = self.rejections.write();
        *rej.entry(reason.to_string()).or_insert(0) += 1;
    }

    /// Evaluate all routes that touch changed pools after a new block.
    pub async fn evaluate_block(
        &self,
        block_number: u64,
        base_fee: U256,
        changed_pools: &[u64],
    ) -> Vec<Opportunity> {
        let start = std::time::Instant::now();
        self.total_scans.fetch_add(1, Ordering::Relaxed);
        self.last_block.store(block_number, Ordering::Relaxed);

        let avax_price = *self.avax_price_usd.read();

        if avax_price.is_zero() {
            warn!("AVAX price is zero, skipping evaluation");
            return vec![];
        }

        let graph_lock = self.graph.read();
        let graph = match graph_lock.as_ref() {
            Some(g) => g,
            None => {
                warn!("Graph not built yet");
                return vec![];
            }
        };

        // Get route indices affected by changed pools.
        // Always drain dirty_pools and merge with changed_pools so that
        // pools dirtied between blocks (e.g., by event handler) are included.
        let merged_pools: Vec<u64> = {
            let mut d = self.dirty_pools.write();
            let mut merged: HashSet<u64> = d.drain().collect();
            for &idx in changed_pools {
                merged.insert(idx);
            }
            merged.into_iter().collect()
        };

        if merged_pools.is_empty() {
            return vec![];
        }

        let target_routes = graph.routes_for_pools(&merged_pools);

        // Cap routes to prevent multi-second evaluations on large dirty sets.
        // At ~50K routes/180ms, 200K ≈ 720ms which fits within 2s block time.
        const MAX_ROUTES_PER_BLOCK: usize = 200_000;
        let target_routes = if target_routes.len() > MAX_ROUTES_PER_BLOCK {
            warn!(
                total = target_routes.len(),
                cap = MAX_ROUTES_PER_BLOCK,
                "Route count exceeds cap, truncating"
            );
            &target_routes[..MAX_ROUTES_PER_BLOCK]
        } else {
            &target_routes[..]
        };

        let pools = self.pools.read();
        let reserves = self.reserves.read();

        // Build pool_index → array_position map for O(1) lookup (vs O(n) linear search)
        let pool_map: HashMap<u64, usize> = pools
            .iter()
            .enumerate()
            .map(|(i, p)| (p.index, i))
            .collect();

        let rebasing = rebasing_tokens();

        let mut opps = Vec::new();
        let mut stats = EvalStats::default();
        stats.total_routes = target_routes.len();

        for &ridx in target_routes {
            if ridx as usize >= graph.routes.len() {
                continue;
            }
            let route = &graph.routes[ridx as usize];

            // Skip routes with blacklisted pools
            let has_blacklisted = route
                .pool_indices
                .iter()
                .any(|&pidx| self.is_blacklisted(pidx));
            if has_blacklisted {
                stats.rejected += 1;
                self.increment_rejection("blacklisted");
                continue;
            }

            // Skip routes containing rebasing tokens (phantom profit sources)
            let has_rebasing = route.token_path.iter().any(|t| rebasing.contains(t));
            if has_rebasing {
                stats.rejected += 1;
                self.increment_rejection("rebasing_token");
                continue;
            }

            match evaluate_route_indexed(
                route,
                &pools,
                Some(&pool_map),
                &reserves,
                avax_price,
                base_fee,
                self.min_profit_usd,
                self.phantom_cap_usd,
            ) {
                Ok(mut opp) => {
                    opp.block_number = block_number;

                    // Check token blacklist BEFORE sending to executor/frontend
                    if let Some(bad_token) = self
                        .token_blacklist
                        .has_blacklisted_token_indexed(&opp, &pools, &pool_map)
                    {
                        stats.rejected += 1;
                        self.increment_rejection("token_blacklisted");
                        debug!(
                            route = opp.route_label,
                            token = %bad_token,
                            "Detector: skipping route with blacklisted token"
                        );
                        continue;
                    }

                    stats.passed += 1;

                    // Send eval event (status="detected" — this is graph evaluation, NOT on-chain sim)
                    let _ = self.eval_tx.try_send(OnchainEvalEvent {
                        time: chrono::Utc::now().to_rfc3339(),
                        chain: "avalanche".into(),
                        route: opp.route_label.clone(),
                        route_addresses: String::new(),
                        status: "detected".into(),
                        reason: String::new(),
                        block_num: block_number,
                        graph_profit_usd: opp.profit_usd.to_string(),
                        sim_profit_usd: String::new(),
                        gas_cost_usd: opp.gas_cost_usd.to_string(),
                        net_profit_usd: opp.net_profit_usd.to_string(),
                        min_profit_usd: self.min_profit_usd.to_string(),
                        flash_source: String::new(),
                        flash_token: String::new(),
                        flash_amount_usd: String::new(),
                        pipeline: "block_scan".into(),
                        sim_duration_ms: 0,
                    });

                    // Broadcast opportunity to WS clients
                    // tokens[] must be symbols (matching eval route format) so the frontend
                    // can correlate opportunities with onchain_eval events by route key.
                    let token_symbols: Vec<&str> = opp.route_label.split('→').collect();
                    let opp_json = serde_json::json!({
                        "id": opp.id,
                        "chain": "avalanche",
                        "type": "flash_arb",
                        "tokens": token_symbols,
                        "tokenAddresses": route.token_path.iter().map(|t| format!("{}", t)).collect::<Vec<_>>(),
                        "dexes": [],
                        "estimatedProfitUsd": opp.profit_usd.to_string(),
                        "gasCostUsd": opp.gas_cost_usd.to_string(),
                        "netProfitUsd": opp.net_profit_usd.to_string(),
                        "timestamp": chrono::Utc::now().to_rfc3339(),
                        "path": route.label,
                    });
                    let _ = self.opp_broadcast_tx.send(opp_json.to_string());

                    // Push to recent events
                    {
                        let mut ring = self.recent_events.write();
                        ring.push(MonitorEvent {
                            time: chrono::Utc::now().to_rfc3339(),
                            event_type: "opp_found".into(),
                            chain: "avalanche".into(),
                            route: Some(opp.route_label.clone()),
                            profit_usd: Some(opp.net_profit_usd.to_string()),
                            reason: None,
                            block_num: Some(block_number),
                            opp_count: None,
                            pipeline: Some("block_scan".into()),
                            flash_source: None,
                            flash_token: None,
                            gas_cost_usd: Some(opp.gas_cost_usd.to_string()),
                            sim_profit_usd: None,
                            net_profit_usd: Some(opp.net_profit_usd.to_string()),
                            tx_hash: None,
                            hops: Some(route.num_hops as usize),
                            dex_list: None,
                        });
                    }

                    opps.push(opp);
                }
                Err(reason) => {
                    stats.rejected += 1;
                    self.increment_rejection(reason);
                }
            }
        }

        let elapsed = start.elapsed();
        self.last_scan_duration_ms
            .store(elapsed.as_millis() as u64, Ordering::Relaxed);
        self.total_opps_found
            .fetch_add(opps.len() as u64, Ordering::Relaxed);

        if !opps.is_empty() || stats.total_routes > 0 {
            info!(
                block = block_number,
                routes_checked = stats.total_routes,
                passed = stats.passed,
                rejected = stats.rejected,
                opps = opps.len(),
                elapsed_ms = elapsed.as_millis(),
                "Block evaluation complete"
            );
        }

        // Diagnostic: every 50 blocks, dump rejection breakdown
        let scan_count = self.total_scans.load(Ordering::Relaxed);
        if scan_count % 50 == 1 {
            let rej = self.rejections.read();
            if !rej.is_empty() {
                let mut breakdown: Vec<_> = rej.iter().collect();
                breakdown.sort_by(|a, b| b.1.cmp(a.1));
                let top: Vec<String> = breakdown
                    .iter()
                    .take(10)
                    .map(|(k, v)| format!("{}={}", k, v))
                    .collect();
                info!(
                    reserves_loaded = reserves.len(),
                    pools_loaded = pools.len(),
                    avax_price = %avax_price,
                    base_fee = %base_fee,
                    rejections = %top.join(", "),
                    "DIAGNOSTIC: rejection breakdown"
                );
            }
        }

        // Send opportunities to executor
        for opp in &opps {
            if let Err(e) = self.opp_tx.try_send(opp.clone()) {
                warn!(
                    route = opp.route_label,
                    error = %e,
                    "Opportunity channel full — dropped"
                );
            }
        }

        opps
    }

    /// Get current monitor stats (matches Go's GetMonitorStats).
    pub fn get_monitor_stats(&self) -> ChainMonitorStats {
        let pools = self.pools.read();
        let graph = self.graph.read();
        let routes_total = graph.as_ref().map(|g| g.routes.len()).unwrap_or(0);
        let pools_active = pools.iter().filter(|p| p.active).count();

        ChainMonitorStats {
            chain: "avalanche".into(),
            enabled: true,
            block_num: self.last_block.load(Ordering::Relaxed),
            timestamp: chrono::Utc::now().to_rfc3339(),
            total_scans: self.total_scans.load(Ordering::Relaxed),
            scan_duration_ms: self.last_scan_duration_ms.load(Ordering::Relaxed) as i64,
            routes_total,
            pools_active,
            pools_total: pools.len(),
            rejections: self.rejections.read().clone(),
            total_opps_found: self.total_opps_found.load(Ordering::Relaxed),
            total_executed: self.exec_total_executed.load(Ordering::Relaxed),
            total_reverts: self.exec_total_reverted.load(Ordering::Relaxed),
            total_profit: self.exec_total_profit.read().to_string(),
            detector_received: 0,
            detector_preflight_reject: 0,
            detector_sim_fail: 0,
            detector_executed: 0,
            timing: Some(MonitorCycleTiming {
                block_to_scan_ms: 0,
                scan_ms: 0,
                route_ms: self.last_scan_duration_ms.load(Ordering::Relaxed) as i64,
                sim_ms: 0,
                exec_ms: 0,
                total_ms: self.last_scan_duration_ms.load(Ordering::Relaxed) as i64,
            }),
            mempool: None,
            blacklist: MonitorBlacklistStats {
                temp_count: self.temp_blacklist.read().len(),
                perm_count: self.perm_blacklist.read().len(),
                deactivated_pools: self.perm_blacklist.read().len(),
            },
            recent_events: self.recent_events.read().snapshot(),
        }
    }

    /// Clean expired temp blacklist entries, dead pool tracking, and token blacklist.
    pub fn cleanup_blacklist(&self) {
        let mut bl = self.temp_blacklist.write();
        bl.retain(|_, when| when.elapsed() < std::time::Duration::from_secs(3600));
        drop(bl);

        // Clean accumulated dead pool entries that never reached perm_blacklist threshold.
        // Pools with count < 3 that recovered (got reserves back) are already removed by
        // track_dead_pool(), but pools that lost reserves once or twice and then stopped
        // being scanned will linger forever. Remove entries not in perm_blacklist.
        {
            let perm = self.perm_blacklist.read();
            let mut dead = self.dead_pools.write();
            dead.retain(|idx, _| !perm.contains(idx));
        }

        // Clean expired token blacklist entries
        self.token_blacklist.cleanup();
    }
}

#[derive(Default)]
struct EvalStats {
    total_routes: usize,
    passed: usize,
    rejected: usize,
}
