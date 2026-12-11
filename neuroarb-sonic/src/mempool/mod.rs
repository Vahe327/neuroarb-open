pub mod decoder;

use alloy::consensus::Transaction as TxTrait;
use alloy::primitives::{Address, B256};
use alloy::providers::Provider;
use alloy::rpc::types::Transaction;
use dashmap::DashMap;
use eyre::Result;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Instant;
use tokio::sync::{mpsc, Semaphore};
use tokio::time::{timeout, Duration};
use tracing::{debug, info, warn};

use crate::chain::constants::{known_aggregators, known_routers};

/// Mempool trigger event sent to the main executor via mpsc channel.
/// Contains the matched pool indices and the triggering tx hash.
#[derive(Debug, Clone)]
pub struct MempoolTrigger {
    /// The pending transaction hash that triggered this event.
    pub tx_hash: B256,
    /// Pool indices that were found in the transaction (tx.to or calldata scan).
    pub matched_pools: Vec<u64>,
    /// Whether the tx targets a known DEX router.
    pub is_router_tx: bool,
    /// Router name if is_router_tx is true.
    pub router_name: String,
    /// Full transaction data (for backrun decode by executor).
    pub tx: Option<Transaction>,
}

/// Mempool scanner statistics (atomic counters for lock-free access).
pub struct MempoolStats {
    /// Total pending tx hashes received from the WS subscription.
    pub total_pending: AtomicU64,
    /// Total txs matching a known pool address or router.
    pub total_matched: AtomicU64,
    /// Total arb scans triggered (after rate limiting).
    pub total_triggered: AtomicU64,
    /// Total txs dropped due to semaphore limit.
    pub total_dropped: AtomicU64,
}

impl MempoolStats {
    fn new() -> Self {
        Self {
            total_pending: AtomicU64::new(0),
            total_matched: AtomicU64::new(0),
            total_triggered: AtomicU64::new(0),
            total_dropped: AtomicU64::new(0),
        }
    }
}

/// Mempool scanner for Sonic chain.
///
/// Subscribes to `eth_subscribe("newPendingTransactions")` via WebSocket,
/// fetches full transaction data, scans for known pool addresses in calldata,
/// and triggers arbitrage scans on match.
///
/// Architecture:
/// - WS subscription loop with exponential backoff reconnect
/// - Per-TX processing with concurrency limit (Semaphore)
/// - Rate limiting: max 1 trigger per 30ms (configurable)
/// - Seen TX dedup: DashMap<TxHash, Instant> with TTL (configurable, default 15s)
/// - Hourly cleanup of expired dedup entries
/// - On match: sends MempoolTrigger to the executor via mpsc channel
pub struct MempoolScanner {
    /// HTTP provider for fetching full TX data.
    http_url: String,
    /// WebSocket URL for pending TX subscription.
    ws_url: String,
    /// Pool address -> pool index lookup (shared with executor, read-only here).
    pool_addr_to_index: Arc<DashMap<Address, u64>>,
    /// Known DEX router addresses -> name.
    known_routers: Arc<DashMap<Address, String>>,
    /// Known aggregator addresses -> name.
    known_aggregators: Arc<DashMap<Address, String>>,
    /// Channel to send triggers to the executor.
    trigger_tx: mpsc::Sender<MempoolTrigger>,
    /// Deduplication: recently seen tx hashes with their first-seen time.
    seen_txs: Arc<DashMap<B256, Instant>>,
    /// Concurrency limiter for TX processing goroutines.
    semaphore: Arc<Semaphore>,
    /// Rate limiter: minimum interval between triggers.
    rate_limit_ms: u64,
    /// Last trigger timestamp (for rate limiting).
    last_trigger: Arc<parking_lot::Mutex<Instant>>,
    /// TX fetch timeout.
    tx_fetch_timeout_ms: u64,
    /// Seen TX TTL for dedup.
    seen_tx_ttl_secs: u64,
    /// Cleanup interval for expired seen TX entries.
    cleanup_interval_secs: u64,
    /// Public stats.
    pub stats: Arc<MempoolStats>,
}

impl MempoolScanner {
    /// Create a new MempoolScanner from config.
    ///
    /// # Arguments
    /// - `ws_url`: WebSocket RPC URL for pending TX subscription
    /// - `http_url`: HTTP RPC URL for fetching full TX data
    /// - `pool_addr_to_index`: Shared pool address lookup (updated by scanner module)
    /// - `trigger_tx`: Channel sender for triggering arb scans in the executor
    /// - `rate_limit_ms`: Minimum interval between triggers (default 30ms)
    /// - `max_concurrent`: Maximum concurrent TX processing tasks (default 50)
    /// - `tx_fetch_timeout_ms`: Timeout for fetching full TX data (default 500ms)
    /// - `seen_tx_ttl_secs`: Dedup TTL for seen TX hashes (default 15s)
    /// - `cleanup_interval_secs`: Interval for cleaning expired dedup entries (default 3600s)
    pub fn new(
        ws_url: String,
        http_url: String,
        pool_addr_to_index: Arc<DashMap<Address, u64>>,
        trigger_tx: mpsc::Sender<MempoolTrigger>,
        rate_limit_ms: u64,
        max_concurrent: usize,
        tx_fetch_timeout_ms: u64,
        seen_tx_ttl_secs: u64,
        cleanup_interval_secs: u64,
    ) -> Self {
        let known_routers_map: DashMap<Address, String> = DashMap::new();
        let known_aggregators_map: DashMap<Address, String> = DashMap::new();

        // Populate from chain::constants to avoid duplication
        for (addr, name) in known_routers() {
            known_routers_map.insert(addr, name.to_string());
        }
        for (addr, name) in known_aggregators() {
            known_aggregators_map.insert(addr, name.to_string());
        }

        let known_routers = Arc::new(known_routers_map);
        let known_aggregators = Arc::new(known_aggregators_map);

        Self {
            http_url,
            ws_url,
            pool_addr_to_index,
            known_routers,
            known_aggregators,
            trigger_tx,
            seen_txs: Arc::new(DashMap::new()),
            semaphore: Arc::new(Semaphore::new(max_concurrent)),
            rate_limit_ms,
            last_trigger: Arc::new(parking_lot::Mutex::new(
                Instant::now()
                    .checked_sub(Duration::from_secs(10))
                    .unwrap_or_else(Instant::now),
            )),
            tx_fetch_timeout_ms,
            seen_tx_ttl_secs,
            cleanup_interval_secs,
            stats: Arc::new(MempoolStats::new()),
        }
    }

    /// Start the mempool scanner. Spawns the subscription loop and cleanup task.
    /// Returns a JoinHandle that can be used for graceful shutdown.
    pub fn start(self: Arc<Self>, cancel: tokio_util::sync::CancellationToken) {
        let scanner = Arc::clone(&self);
        let cancel_clone = cancel.clone();

        // Main subscription loop with reconnect
        tokio::spawn(async move {
            scanner.subscription_loop(cancel_clone).await;
        });

        // Cleanup loop for expired seen TX entries
        let scanner2 = Arc::clone(&self);
        let cancel2 = cancel.clone();
        tokio::spawn(async move {
            scanner2.cleanup_loop(cancel2).await;
        });

        info!(
            rate_limit_ms = self.rate_limit_ms,
            max_concurrent = self.semaphore.available_permits(),
            seen_tx_ttl_secs = self.seen_tx_ttl_secs,
            "Sonic mempool scanner started"
        );
    }

    /// Main subscription loop with exponential backoff reconnect.
    async fn subscription_loop(&self, cancel: tokio_util::sync::CancellationToken) {
        let mut backoff = Duration::from_secs(1);
        let max_backoff = Duration::from_secs(30);

        loop {
            if cancel.is_cancelled() {
                return;
            }

            let start_time = Instant::now();
            let result = self.run_subscription(&cancel).await;

            if cancel.is_cancelled() {
                return;
            }

            match result {
                Ok(()) => return, // Clean shutdown
                Err(e) => {
                    // If subscription ran for >5s before failing, it was working — reset backoff
                    if start_time.elapsed() > Duration::from_secs(5) {
                        backoff = Duration::from_secs(1);
                    }

                    warn!(
                        error = %e,
                        backoff_ms = backoff.as_millis() as u64,
                        "Mempool subscription error, reconnecting"
                    );

                    tokio::select! {
                        _ = cancel.cancelled() => return,
                        _ = tokio::time::sleep(backoff) => {}
                    }

                    backoff = (backoff * 2).min(max_backoff);
                }
            }
        }
    }

    /// Run the pending TX subscription until error or cancellation.
    async fn run_subscription(&self, cancel: &tokio_util::sync::CancellationToken) -> Result<()> {
        // Connect via WS for the subscription
        let ws_provider = alloy::providers::ProviderBuilder::new()
            .connect_ws(alloy::providers::WsConnect::new(&self.ws_url))
            .await
            .map_err(|e| eyre::eyre!("WS provider connect failed: {}", e))?;

        // Subscribe to newPendingTransactions
        let sub = ws_provider
            .subscribe_pending_transactions()
            .await
            .map_err(|e| eyre::eyre!("eth_subscribe newPendingTransactions failed: {}", e))?;

        let mut stream = sub.into_stream();

        info!("Mempool: newPendingTransactions subscription active");

        // Build HTTP provider for fetching full TX data
        let http_provider = alloy::providers::ProviderBuilder::new().connect_http(
            self.http_url
                .parse()
                .map_err(|e| eyre::eyre!("HTTP URL parse: {}", e))?,
        );

        let http_provider = Arc::new(http_provider);

        loop {
            tokio::select! {
                _ = cancel.cancelled() => return Ok(()),

                maybe_hash = futures_util::StreamExt::next(&mut stream) => {
                    match maybe_hash {
                        Some(tx_hash) => {
                            self.stats.total_pending.fetch_add(1, Ordering::Relaxed);

                            // Dedup check
                            if self.seen_txs.contains_key(&tx_hash) {
                                continue;
                            }
                            self.seen_txs.insert(tx_hash, Instant::now());

                            // Try to acquire semaphore permit (non-blocking)
                            let permit = match self.semaphore.clone().try_acquire_owned() {
                                Ok(p) => p,
                                Err(_) => {
                                    self.stats.total_dropped.fetch_add(1, Ordering::Relaxed);
                                    continue;
                                }
                            };

                            // Spawn task to process this TX
                            let scanner = self.clone_refs();
                            let provider = Arc::clone(&http_provider);
                            tokio::spawn(async move {
                                let _permit = permit; // held until task completes
                                scanner.process_pending_tx(tx_hash, &provider).await;
                            });
                        }
                        None => {
                            return Err(eyre::eyre!("Mempool subscription stream ended"));
                        }
                    }
                }
            }
        }
    }

    /// Scan tx.to and calldata for addresses of known pools.
    /// Returns matched pool indices. Uses pool_addr_to_index DashMap for O(1) lookup.
    fn scan_for_pool_addresses(&self, tx: &Transaction) -> Vec<u64> {
        if self.pool_addr_to_index.is_empty() {
            return Vec::new();
        }

        let mut matched: Vec<u64> = Vec::new();
        let mut seen_indices = std::collections::HashSet::new();

        // Check tx.to
        if let Some(to) = tx.to() {
            if let Some(entry) = self.pool_addr_to_index.get(&to) {
                let idx = *entry.value();
                if seen_indices.insert(idx) {
                    matched.push(idx);
                }
            }
        }

        // Scan calldata for 20-byte addresses in ABI-encoded 32-byte words.
        // ABI encoding places addresses in bytes [12:32] of each 32-byte word.
        let input = tx.input();
        if input.len() > 4 {
            let payload = &input[4..]; // skip 4-byte method selector
            let mut offset = 0;
            while offset + 32 <= payload.len() {
                let word = &payload[offset..offset + 32];
                offset += 32;

                // Check if first 12 bytes are zero (ABI-encoded address)
                let is_addr = word[..12].iter().all(|&b| b == 0);
                if !is_addr {
                    continue;
                }

                // Extract address from bytes [12:32]
                let addr = Address::from_slice(&word[12..32]);
                if addr.is_zero() {
                    continue;
                }

                if let Some(entry) = self.pool_addr_to_index.get(&addr) {
                    let idx = *entry.value();
                    if seen_indices.insert(idx) {
                        matched.push(idx);
                    }
                }
            }
        }

        matched
    }

    /// Check if the transaction targets a known DEX router or aggregator.
    fn check_router(&self, tx: &Transaction) -> (bool, String) {
        if let Some(to) = tx.to() {
            if let Some(entry) = self.known_routers.get(&to) {
                return (true, entry.value().clone());
            }
            if let Some(entry) = self.known_aggregators.get(&to) {
                return (true, entry.value().clone());
            }
        }
        (false, String::new())
    }

    /// Cleanup loop: removes expired entries from the seen_txs DashMap.
    async fn cleanup_loop(&self, cancel: tokio_util::sync::CancellationToken) {
        let mut tick = tokio::time::interval(Duration::from_secs(self.cleanup_interval_secs));

        loop {
            tokio::select! {
                _ = cancel.cancelled() => return,
                _ = tick.tick() => {
                    let ttl = Duration::from_secs(self.seen_tx_ttl_secs);
                    let now = Instant::now();
                    let before = self.seen_txs.len();

                    self.seen_txs.retain(|_, first_seen| {
                        now.duration_since(*first_seen) < ttl
                    });

                    let removed = before.saturating_sub(self.seen_txs.len());
                    if removed > 0 {
                        debug!(
                            removed = removed,
                            remaining = self.seen_txs.len(),
                            "Mempool seen TX cleanup"
                        );
                    }
                }
            }
        }
    }

    /// Create a lightweight clone of shared references for spawned tasks.
    /// This avoids cloning the entire MempoolScanner struct.
    fn clone_refs(&self) -> MempoolScannerRef {
        MempoolScannerRef {
            pool_addr_to_index: Arc::clone(&self.pool_addr_to_index),
            known_routers: Arc::clone(&self.known_routers),
            known_aggregators: Arc::clone(&self.known_aggregators),
            trigger_tx: self.trigger_tx.clone(),
            seen_txs: Arc::clone(&self.seen_txs),
            last_trigger: Arc::clone(&self.last_trigger),
            rate_limit_ms: self.rate_limit_ms,
            tx_fetch_timeout_ms: self.tx_fetch_timeout_ms,
            stats: Arc::clone(&self.stats),
        }
    }
}

/// Lightweight reference holder for spawned per-TX tasks.
/// Contains only Arc clones — no large data.
struct MempoolScannerRef {
    pool_addr_to_index: Arc<DashMap<Address, u64>>,
    known_routers: Arc<DashMap<Address, String>>,
    known_aggregators: Arc<DashMap<Address, String>>,
    trigger_tx: mpsc::Sender<MempoolTrigger>,
    seen_txs: Arc<DashMap<B256, Instant>>,
    last_trigger: Arc<parking_lot::Mutex<Instant>>,
    rate_limit_ms: u64,
    tx_fetch_timeout_ms: u64,
    stats: Arc<MempoolStats>,
}

impl MempoolScannerRef {
    /// Process a single pending transaction (same logic as MempoolScanner::process_pending_tx).
    async fn process_pending_tx<P: Provider + Send + Sync>(&self, tx_hash: B256, provider: &P) {
        // Rate limit BEFORE the expensive RPC fetch.
        // This avoids wasting eth_getTransactionByHash calls when we would
        // drop the result anyway due to the trigger rate cap.
        {
            let last = self.last_trigger.lock();
            if last.elapsed() < Duration::from_millis(self.rate_limit_ms) {
                return;
            }
            // Don't update last_trigger yet — only update on actual match + send.
        }

        // Fetch full TX with timeout
        let tx = match timeout(
            Duration::from_millis(self.tx_fetch_timeout_ms),
            provider.get_transaction_by_hash(tx_hash),
        )
        .await
        {
            Ok(Ok(Some(tx))) => tx,
            Ok(Ok(None)) => return,
            Ok(Err(e)) => {
                debug!(tx = %tx_hash, error = %e, "Failed to fetch pending TX");
                return;
            }
            Err(_) => return,
        };

        // Scan for pool addresses
        let matched_pools = self.scan_for_pool_addresses(&tx);
        let (is_router_tx, router_name) = self.check_router(&tx);

        if matched_pools.is_empty() && !is_router_tx {
            return;
        }

        self.stats.total_matched.fetch_add(1, Ordering::Relaxed);

        // Update rate limit timestamp on actual trigger
        {
            let mut last = self.last_trigger.lock();
            *last = Instant::now();
        }

        self.stats.total_triggered.fetch_add(1, Ordering::Relaxed);

        debug!(
            tx = %tx_hash,
            pools = matched_pools.len(),
            is_router = is_router_tx,
            router = %router_name,
            "Mempool trigger"
        );

        let trigger = MempoolTrigger {
            tx_hash,
            matched_pools,
            is_router_tx,
            router_name,
            tx: Some(tx),
        };

        if let Err(e) = self.trigger_tx.try_send(trigger) {
            debug!(error = %e, "Mempool trigger channel full or closed");
        }
    }

    fn scan_for_pool_addresses(&self, tx: &Transaction) -> Vec<u64> {
        if self.pool_addr_to_index.is_empty() {
            return Vec::new();
        }

        let mut matched: Vec<u64> = Vec::new();
        let mut seen_indices = std::collections::HashSet::new();

        if let Some(to) = tx.to() {
            if let Some(entry) = self.pool_addr_to_index.get(&to) {
                let idx = *entry.value();
                if seen_indices.insert(idx) {
                    matched.push(idx);
                }
            }
        }

        let input = tx.input();
        if input.len() > 4 {
            let payload = &input[4..];
            let mut offset = 0;
            while offset + 32 <= payload.len() {
                let word = &payload[offset..offset + 32];
                offset += 32;

                let is_addr = word[..12].iter().all(|&b| b == 0);
                if !is_addr {
                    continue;
                }

                let addr = Address::from_slice(&word[12..32]);
                if addr.is_zero() {
                    continue;
                }

                if let Some(entry) = self.pool_addr_to_index.get(&addr) {
                    let idx = *entry.value();
                    if seen_indices.insert(idx) {
                        matched.push(idx);
                    }
                }
            }
        }

        matched
    }

    fn check_router(&self, tx: &Transaction) -> (bool, String) {
        if let Some(to) = tx.to() {
            if let Some(entry) = self.known_routers.get(&to) {
                return (true, entry.value().clone());
            }
            if let Some(entry) = self.known_aggregators.get(&to) {
                return (true, entry.value().clone());
            }
        }
        (false, String::new())
    }
}
