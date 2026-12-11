use alloy::primitives::{Address, B256, U256};
use alloy::providers::{Provider, ProviderBuilder};
use alloy::rpc::types::Filter;
use dashmap::DashMap;
use eyre::Result;
use futures_util::StreamExt;
use std::collections::HashMap;
use std::str::FromStr;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;
use tracing::{debug, error, info, warn};

/// Sync(uint112 reserve0, uint112 reserve1)
const SYNC_TOPIC: B256 = B256::new([
    0x1c, 0x41, 0x1e, 0x9a, 0x96, 0xe0, 0x71, 0x24, 0x1c, 0x2f, 0x21, 0xf7, 0x72, 0x6b, 0x17, 0xae,
    0x89, 0xe3, 0xca, 0xb4, 0xc7, 0x8b, 0xe5, 0x0e, 0x06, 0x2b, 0x03, 0xa9, 0xff, 0xfb, 0xba, 0xd1,
]);

/// Swap(address indexed sender, address indexed recipient, int256 amount0, int256 amount1, uint160 sqrtPriceX96, uint128 liquidity, int24 tick)
const SWAP_V3_TOPIC: B256 = B256::new([
    0xc4, 0x20, 0x79, 0xf9, 0x4a, 0x63, 0x50, 0xd7, 0xe6, 0x23, 0x5f, 0x29, 0x17, 0x49, 0x24, 0xf9,
    0x28, 0xcc, 0x2a, 0xc8, 0x18, 0xeb, 0x64, 0xfe, 0xd8, 0x00, 0x4e, 0x11, 0x5f, 0xbc, 0xca, 0x67,
]);

/// Mint(address sender, address indexed owner, int24 indexed tickLower, int24 indexed tickUpper, uint128 amount, uint256 amount0, uint256 amount1)
/// keccak256("Mint(address,address,int24,int24,uint128,uint256,uint256)")
const MINT_V3_TOPIC: B256 = B256::new([
    0x7a, 0x53, 0x08, 0x0b, 0xa4, 0x14, 0x15, 0x8b, 0xe7, 0xec, 0x69, 0xb9, 0x87, 0xb5, 0xfb, 0x7d,
    0x07, 0xde, 0xe1, 0x01, 0xfe, 0x85, 0x48, 0x8f, 0x08, 0x53, 0xae, 0x16, 0x23, 0x9d, 0x0b, 0xde,
]);

/// Burn(address indexed owner, int24 indexed tickLower, int24 indexed tickUpper, uint128 amount, uint256 amount0, uint256 amount1)
/// keccak256("Burn(address,int24,int24,uint128,uint256,uint256)") — correct signature: 1 address, not 2
const BURN_V3_TOPIC: B256 = B256::new([
    0x0c, 0x39, 0x6c, 0xd9, 0x89, 0xa3, 0x9f, 0x44, 0x59, 0xb5, 0xfa, 0x1a, 0xed, 0x6a, 0x9a, 0x8d,
    0xcd, 0xbc, 0x45, 0x90, 0x8a, 0xcf, 0xd6, 0x7e, 0x02, 0x8c, 0xd5, 0x68, 0xda, 0x98, 0x98, 0x2c,
]);

/// Deposit(address indexed dst, uint256 wad) — WETH/wS wrap event.
/// keccak256("Deposit(address,uint256)")
/// Large deposits signal upcoming big swaps.
const DEPOSIT_TOPIC: B256 = B256::new([
    0xe1, 0xff, 0xfc, 0xc4, 0x92, 0x3d, 0x04, 0xb5, 0x59, 0xf4, 0xd2, 0x9a, 0x8b, 0xfc, 0x6c, 0xda,
    0x04, 0xeb, 0x5b, 0x0d, 0x3c, 0x46, 0x07, 0x51, 0xc2, 0x40, 0x2c, 0x5c, 0x5c, 0xc9, 0x10, 0x9c,
]);

/// Withdrawal(address indexed src, uint256 wad) — WETH/wS unwrap event.
/// keccak256("Withdrawal(address,uint256)")
const WITHDRAWAL_TOPIC: B256 = B256::new([
    0x7f, 0xcf, 0x53, 0x2c, 0x15, 0xf0, 0xa6, 0xdb, 0x0b, 0xd6, 0xd0, 0xe0, 0x38, 0xbe, 0xa7, 0x1d,
    0x30, 0xd8, 0x08, 0xc7, 0xd9, 0x8c, 0xb3, 0xbf, 0x72, 0x68, 0xa9, 0x5b, 0xf5, 0x08, 0x1b, 0x65,
]);

/// wS (Wrapped Sonic) contract address for Deposit/Withdrawal monitoring.
const WS_CONTRACT: &str = "0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38";

/// Minimum wS Deposit/Withdrawal amount in wei to trigger early signal (~$100 at $0.5/S).
const WS_MIN_SIGNAL_WEI: u128 = 200_000_000_000_000_000_000; // 200 wS

/// Parsed reserve update from an on-chain event.
#[derive(Debug, Clone)]
pub struct ReserveUpdate {
    pub pool_address: Address,
    pub pool_index: u64,
    pub update_type: EventType,
    /// V2/Solidly Sync data
    pub reserve0: Option<U256>,
    pub reserve1: Option<U256>,
    /// V3/Algebra Swap data
    pub sqrt_price_x96: Option<U256>,
    pub liquidity: Option<u128>,
    pub tick: Option<i32>,
    /// Block number where this event originated
    pub block_number: u64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum EventType {
    /// V2/Solidly Sync — contains reserve0, reserve1
    Sync,
    /// V3/Algebra Swap — contains sqrtPriceX96, liquidity, tick
    SwapV3,
    /// V3 Mint or Burn — liquidity changed; pool marked dirty for rescan.
    /// No reserve/price data extracted — a full rescan is triggered instead.
    LiquidityDirty,
}

/// Cached event data for a single pool — hot path data from events.
/// Merged with Multicall3 scan results: events are hot (real-time), scan is cold (periodic).
#[derive(Debug, Clone)]
pub struct EventCacheEntry {
    pub pool_index: u64,
    /// V2/Solidly reserves from Sync event
    pub reserve0: U256,
    pub reserve1: U256,
    /// V3/Algebra data from Swap event
    pub sqrt_price_x96: U256,
    pub liquidity: u128,
    pub tick: i32,
    /// Block number of the latest event for this pool.
    /// DAG-aware: only update if block_number >= this value (idempotent).
    pub last_event_block: u64,
    /// Timestamp of last update (monotonic nanos for staleness check)
    pub last_update_nanos: u64,
}

/// DAG-aware event processor.
///
/// Sonic uses DAG consensus — blocks can arrive out of order.
/// The processor handles this by:
/// 1. Only updating cache if event block >= cached block (idempotent)
/// 2. Tracking highest seen block separately from highest processed block
/// 3. Using DashMap for lock-free concurrent access from multiple event streams
pub struct EventProcessor {
    /// Pool address -> pool index mapping. Uses DashMap for hot-adding new pools.
    pool_address_to_index: Arc<DashMap<Address, u64>>,
    /// Hot event cache: pool_index -> latest event data
    /// Uses DashMap for concurrent lock-free reads/writes from event stream
    event_cache: Arc<DashMap<u64, EventCacheEntry>>,
    /// Highest block number seen across all events
    highest_seen_block: AtomicU64,
    /// WS URL for event subscription
    ws_url: String,
    /// IPC path for event subscription (preferred over WS)
    ipc_path: String,
    /// Maximum number of pool addresses in a single log filter.
    /// Sonic nodes may reject filters with too many addresses.
    max_filter_addresses: usize,
    /// Flag to request resubscription with updated pool list
    resubscribe_flag: AtomicBool,
    /// Optional broadcast sender for forwarding events to WS API (frontend display).
    event_broadcast: parking_lot::RwLock<Option<tokio::sync::broadcast::Sender<String>>>,
    /// Shared state reference for enriching broadcast events with USD TVL.
    shared_state: parking_lot::RwLock<Option<Arc<crate::state::SharedState>>>,
}

impl EventProcessor {
    /// Create a new EventProcessor.
    ///
    /// `pool_address_to_index`: mapping from pool contract address to its registered index.
    /// `ws_url`: WebSocket RPC URL for log subscription.
    pub fn new(pool_address_to_index: HashMap<Address, u64>, ws_url: String) -> Self {
        let map = DashMap::with_capacity(pool_address_to_index.len());
        for (addr, idx) in pool_address_to_index {
            map.insert(addr, idx);
        }
        Self {
            pool_address_to_index: Arc::new(map),
            event_cache: Arc::new(DashMap::with_capacity(16384)),
            highest_seen_block: AtomicU64::new(0),
            ws_url,
            ipc_path: String::new(),
            max_filter_addresses: 10_000,
            resubscribe_flag: AtomicBool::new(false),
            event_broadcast: parking_lot::RwLock::new(None),
            shared_state: parking_lot::RwLock::new(None),
        }
    }

    /// Set the broadcast sender for forwarding events to WS API.
    pub fn set_event_broadcast(&self, tx: tokio::sync::broadcast::Sender<String>) {
        *self.event_broadcast.write() = Some(tx);
    }

    /// Set shared state reference for enriching broadcast events with USD TVL.
    pub fn set_state(&self, state: Arc<crate::state::SharedState>) {
        *self.shared_state.write() = Some(state);
    }

    /// Create with IPC path for subscription.
    pub fn with_ipc(mut self, ipc_path: String) -> Self {
        self.ipc_path = ipc_path;
        self
    }

    /// Add a single pool to the address→index mapping (hot-add).
    pub fn add_pool(&self, address: Address, index: u64) {
        self.pool_address_to_index.insert(address, index);
    }

    /// Add multiple pools to the address→index mapping (hot-add).
    pub fn add_pools(&self, pools: &[(Address, u64)]) {
        for &(addr, idx) in pools {
            self.pool_address_to_index.insert(addr, idx);
        }
    }

    /// Request the event loop to resubscribe with updated pool list.
    pub fn request_resubscribe(&self) {
        self.resubscribe_flag.store(true, Ordering::Release);
    }

    /// Estimate V3 pool TVL in USD from sqrtPriceX96 and liquidity.
    fn estimate_v3_tvl_usd(&self, pool_idx: u64, sqrt_price: U256, liquidity: u128) -> String {
        let state_guard = self.shared_state.read();
        let state = match state_guard.as_ref() {
            Some(s) => s,
            None => return "$0.00".to_string(),
        };

        let sonic_price_f: f64 = state
            .sonic_price_usd
            .read()
            .to_string()
            .parse()
            .unwrap_or(0.044);
        let pools_r = state.pools.read();
        let pool = match pools_r.get(&pool_idx) {
            Some(p) => p,
            None => return "$0.00".to_string(),
        };

        let q96: f64 = 79228162514264337593543950336.0;
        let sqrt_p_f: f64 = sqrt_price.to_string().parse().unwrap_or(0.0);
        if sqrt_p_f == 0.0 {
            return "$0.00".to_string();
        }

        let liq_f = liquidity as f64;
        let amount0 = liq_f * q96 / sqrt_p_f / 10f64.powi(pool.decimals0 as i32);
        let amount1 = liq_f * sqrt_p_f / q96 / 10f64.powi(pool.decimals1 as i32);

        let p0 = approx_token_price_usd(pool.token0, sonic_price_f);
        let p1 = approx_token_price_usd(pool.token1, sonic_price_f);

        format_usd(amount0 * p0 + amount1 * p1)
    }

    /// Estimate V2/Solidly pool TVL in USD from reserves.
    fn estimate_v2_tvl_usd(&self, pool_idx: u64, r0: U256, r1: U256) -> String {
        let state_guard = self.shared_state.read();
        let state = match state_guard.as_ref() {
            Some(s) => s,
            None => return "$0.00".to_string(),
        };

        let sonic_price_f: f64 = state
            .sonic_price_usd
            .read()
            .to_string()
            .parse()
            .unwrap_or(0.044);
        let pools_r = state.pools.read();
        let pool = match pools_r.get(&pool_idx) {
            Some(p) => p,
            None => return "$0.00".to_string(),
        };

        let r0f: f64 = r0.to_string().parse().unwrap_or(0.0) / 10f64.powi(pool.decimals0 as i32);
        let r1f: f64 = r1.to_string().parse().unwrap_or(0.0) / 10f64.powi(pool.decimals1 as i32);

        let p0 = approx_token_price_usd(pool.token0, sonic_price_f);
        let p1 = approx_token_price_usd(pool.token1, sonic_price_f);

        format_usd(r0f * p0 + r1f * p1)
    }

    /// Get a reference to the event cache (for merging with scan results).
    pub fn event_cache(&self) -> &Arc<DashMap<u64, EventCacheEntry>> {
        &self.event_cache
    }

    /// Get the highest block number seen across all events.
    pub fn highest_seen_block(&self) -> u64 {
        self.highest_seen_block.load(Ordering::Relaxed)
    }

    /// Read cached V2/Solidly reserves for a pool, if available.
    /// Returns (reserve0, reserve1, block_number) or None if no event cached.
    pub fn get_cached_reserves(&self, pool_index: u64) -> Option<(U256, U256, u64)> {
        self.event_cache
            .get(&pool_index)
            .map(|entry| (entry.reserve0, entry.reserve1, entry.last_event_block))
    }

    /// Read cached V3/Algebra data for a pool, if available.
    /// Returns (sqrtPriceX96, liquidity, tick, block_number) or None.
    pub fn get_cached_v3_data(&self, pool_index: u64) -> Option<(U256, u128, i32, u64)> {
        self.event_cache.get(&pool_index).map(|entry| {
            (
                entry.sqrt_price_x96,
                entry.liquidity,
                entry.tick,
                entry.last_event_block,
            )
        })
    }

    /// Get all pool indices that have been updated since a given block number.
    /// Used for targeted rescanning after events arrive.
    pub fn get_dirty_pools_since(&self, since_block: u64) -> Vec<u64> {
        let mut dirty = Vec::new();
        for entry in self.event_cache.iter() {
            if entry.value().last_event_block > since_block {
                dirty.push(*entry.key());
            }
        }
        dirty
    }

    /// Process a single parsed event update into the cache.
    /// DAG-aware: only updates if the event's block_number >= the cached block
    /// for that pool. This makes updates idempotent — the same block arriving
    /// twice (or out of order) will not corrupt state.
    pub fn process_update(&self, update: &ReserveUpdate) {
        // Update highest seen block (relaxed ordering is fine — advisory only)
        let _ = self
            .highest_seen_block
            .fetch_max(update.block_number, Ordering::Relaxed);

        // DAG-aware insert/update
        self.event_cache
            .entry(update.pool_index)
            .and_modify(|existing| {
                // Only update if this event is from a block >= the cached one.
                // This handles DAG out-of-order delivery: if block 100 arrives
                // before block 99, we keep block 100's data.
                if update.block_number >= existing.last_event_block {
                    apply_update_to_entry(existing, update);
                }
            })
            .or_insert_with(|| {
                let now_nanos = nanos_now();
                let mut entry = EventCacheEntry {
                    pool_index: update.pool_index,
                    reserve0: U256::ZERO,
                    reserve1: U256::ZERO,
                    sqrt_price_x96: U256::ZERO,
                    liquidity: 0,
                    tick: 0,
                    last_event_block: update.block_number,
                    last_update_nanos: now_nanos,
                };
                apply_update_to_entry(&mut entry, update);
                entry
            });
    }

    /// Start the event subscription loop.
    /// This runs forever, reconnecting on failure.
    /// Tries IPC first (faster), falls back to WS.
    pub async fn run_event_loop(
        self: &Arc<Self>,
        dirty_callback: Arc<dyn Fn(&[u64]) + Send + Sync>,
    ) {
        // Sonic node has broken eth_subscribe for logs — subscriptions are created
        // but events are never delivered via IPC or WS. Use eth_getLogs polling instead.
        // Poll every ~1 second (Sonic block time) for maximum responsiveness.
        info!("Event loop: using eth_getLogs polling (Sonic subscribe broken)");
        self.run_polling_loop(dirty_callback).await;
    }

    /// Poll-based event loop using eth_getLogs instead of eth_subscribe.
    /// Sonic's opera node does not deliver log events via subscriptions,
    /// so we poll every second for new Sync/Swap events.
    async fn run_polling_loop(self: &Arc<Self>, dirty_callback: Arc<dyn Fn(&[u64]) + Send + Sync>) {
        use alloy::rpc::types::Filter;

        // Use HTTP RPC for polling (not WS — port numbers differ)
        let http_url = "http://127.0.0.1:18545".to_string();

        let provider = match ProviderBuilder::new()
            .connect_http(
                http_url
                    .parse()
                    .unwrap_or_else(|_| "http://127.0.0.1:18545".parse().unwrap()),
            )
            .erased()
        {
            p => p,
        };

        let all_topics = vec![
            SYNC_TOPIC,
            SWAP_V3_TOPIC,
            MINT_V3_TOPIC,
            BURN_V3_TOPIC,
            DEPOSIT_TOPIC,
            WITHDRAWAL_TOPIC,
        ];

        let mut last_block: u64 = 0;
        let poll_interval = tokio::time::Duration::from_millis(100); // 100ms = 10x per block for minimum latency

        info!("Event polling loop started (100ms interval)");

        loop {
            tokio::time::sleep(poll_interval).await;

            // Get current block
            let current_block = match provider.get_block_number().await {
                Ok(b) => b,
                Err(_) => continue,
            };

            if current_block <= last_block {
                continue; // No new blocks
            }

            let from_block = if last_block == 0 {
                current_block // First iteration: only current block
            } else {
                last_block + 1
            };
            last_block = current_block;

            // eth_getLogs for new blocks
            let filter = Filter::new()
                .from_block(from_block)
                .to_block(current_block)
                .event_signature(all_topics.clone());

            let logs = match provider.get_logs(&filter).await {
                Ok(l) => l,
                Err(e) => {
                    debug!(error = %e, "eth_getLogs poll failed");
                    continue;
                }
            };

            // Log every poll cycle for debugging (remove once working)
            if from_block != current_block {
                info!(
                    total_logs = logs.len(),
                    from_block = from_block,
                    to_block = current_block,
                    "Event poll cycle"
                );
            }

            if logs.is_empty() {
                continue;
            }

            // Log all received events for diagnostics
            let mut matched = 0u32;
            let mut unmatched = 0u32;

            // Process events exactly like subscription handler
            let mut dirty_batch: Vec<u64> = Vec::with_capacity(logs.len());

            for log in &logs {
                let log_addr = log.address();
                let pool_idx = match self.pool_address_to_index.get(&log_addr) {
                    Some(entry) => {
                        matched += 1;
                        *entry.value()
                    }
                    None => {
                        unmatched += 1;
                        continue;
                    }
                };

                if log.topics().is_empty() {
                    continue;
                }

                let topic0 = log.topics()[0];
                let data = log.data().data.as_ref();
                let block_number = log.block_number.unwrap_or(current_block);

                if topic0 == SYNC_TOPIC && data.len() >= 64 {
                    let r0 = U256::from_be_slice(&data[0..32]);
                    let r1 = U256::from_be_slice(&data[32..64]);

                    let update = ReserveUpdate {
                        pool_address: log_addr,
                        pool_index: pool_idx,
                        update_type: EventType::Sync,
                        reserve0: Some(r0),
                        reserve1: Some(r1),
                        sqrt_price_x96: None,
                        liquidity: None,
                        tick: None,
                        block_number,
                    };
                    self.process_update(&update);
                    dirty_batch.push(pool_idx);

                    if let Some(ref state) = *self.shared_state.read() {
                        let mut reserves = state.reserves.write();
                        if let Some(entry) = reserves.get_mut(&pool_idx) {
                            if block_number >= entry.block_number {
                                entry.reserve0 = r0;
                                entry.reserve1 = r1;
                                entry.block_number = block_number;
                                entry.success = true;
                            }
                        }
                    }
                } else if topic0 == SWAP_V3_TOPIC && data.len() >= 160 {
                    // V3 Swap: (int256 amount0, int256 amount1, uint160 sqrtPriceX96, uint128 liquidity, int24 tick)
                    let sqrt_price = U256::from_be_slice(&data[64..96]);
                    let liquidity_raw = U256::from_be_slice(&data[96..128]);
                    let liquidity = liquidity_raw.to::<u128>();
                    let tick_raw = U256::from_be_slice(&data[128..160]);
                    let tick = if tick_raw.bit(255) {
                        -((!tick_raw).to::<i64>() as i32) - 1
                    } else {
                        tick_raw.to::<i32>()
                    };

                    let update = ReserveUpdate {
                        pool_address: log_addr,
                        pool_index: pool_idx,
                        update_type: EventType::SwapV3,
                        reserve0: None,
                        reserve1: None,
                        sqrt_price_x96: Some(sqrt_price),
                        liquidity: Some(liquidity),
                        tick: Some(tick),
                        block_number,
                    };
                    self.process_update(&update);
                    dirty_batch.push(pool_idx);

                    if let Some(ref state) = *self.shared_state.read() {
                        let mut reserves = state.reserves.write();
                        if let Some(entry) = reserves.get_mut(&pool_idx) {
                            if block_number >= entry.block_number {
                                entry.sqrt_price_x96 = sqrt_price;
                                entry.liquidity = liquidity_raw;
                                entry.tick = tick;
                                entry.block_number = block_number;
                                entry.success = true;
                            }
                        }
                    }
                }
                // DEPOSIT_TOPIC / WITHDRAWAL_TOPIC handled by main loop's wS price update
            }

            // Deduplicate and fire callback
            dirty_batch.sort_unstable();
            dirty_batch.dedup();

            if !dirty_batch.is_empty() || matched > 0 || unmatched > 0 {
                info!(
                    dirty = dirty_batch.len(),
                    total_logs = logs.len(),
                    matched = matched,
                    unmatched = unmatched,
                    from_block = from_block,
                    to_block = current_block,
                    "Event poll"
                );
            }
            if !dirty_batch.is_empty() {
                (dirty_callback)(&dirty_batch);
            }
        }
    }

    /// Connect via IPC and process log events.
    async fn subscribe_and_process_ipc(
        &self,
        dirty_callback: Arc<dyn Fn(&[u64]) + Send + Sync>,
    ) -> Result<()> {
        use alloy::transports::ipc::IpcConnect;

        let ipc = IpcConnect::from(self.ipc_path.clone());
        let provider = ProviderBuilder::new()
            .connect_ipc(ipc)
            .await
            .map_err(|e| eyre::eyre!("IPC connect for events failed: {}", e))?;

        info!("Event listener connected via IPC for Sync/Swap/Mint/Burn events");
        self.run_subscription(provider, dirty_callback).await
    }

    /// Connect via WS and process log events.
    async fn subscribe_and_process_ws(
        &self,
        dirty_callback: Arc<dyn Fn(&[u64]) + Send + Sync>,
    ) -> Result<()> {
        let provider = ProviderBuilder::new()
            .connect(&self.ws_url)
            .await
            .map_err(|e| eyre::eyre!("WS connect for events failed: {}", e))?;

        info!("Event listener connected via WS for Sync/Swap/Mint/Burn events");
        self.run_subscription(provider, dirty_callback).await
    }

    /// Internal: subscribe to logs and process events via any provider.
    async fn run_subscription<P: Provider + 'static>(
        &self,
        provider: P,
        dirty_callback: Arc<dyn Fn(&[u64]) + Send + Sync>,
    ) -> Result<()> {
        // Collect all pool addresses for the filter + wS contract for Deposit/Withdrawal
        let mut pool_addresses: Vec<Address> = self
            .pool_address_to_index
            .iter()
            .map(|entry| *entry.key())
            .collect();

        // Add wS contract for Deposit/Withdrawal early signals
        let ws_addr = Address::from_str(WS_CONTRACT).ok();
        if let Some(ws) = ws_addr {
            pool_addresses.push(ws);
        }

        let all_topics = vec![
            SYNC_TOPIC,
            SWAP_V3_TOPIC,
            MINT_V3_TOPIC,
            BURN_V3_TOPIC,
            DEPOSIT_TOPIC,
            WITHDRAWAL_TOPIC,
        ];

        // Build log filter. If pool list is too large, skip address filter
        // to avoid RPC rejection — we'll filter by address in the handler.
        let filter = if pool_addresses.len() <= self.max_filter_addresses {
            Filter::new()
                .address(pool_addresses)
                .event_signature(all_topics)
        } else {
            warn!(
                pool_count = pool_addresses.len(),
                "Too many pools for address filter (>{}), filtering by topic only",
                self.max_filter_addresses
            );
            Filter::new().event_signature(all_topics)
        };

        let sub = provider
            .subscribe_logs(&filter)
            .await
            .map_err(|e| eyre::eyre!("subscribe_logs failed: {}", e))?;
        let mut stream = sub.into_stream();

        // Batch dirty indices to reduce callback overhead
        let mut dirty_batch: Vec<u64> = Vec::with_capacity(64);
        let mut last_flush = std::time::Instant::now();
        let flush_interval = std::time::Duration::from_millis(10);

        while let Some(log) = stream.next().await {
            let log_addr = log.address();

            // Look up pool index — skip if not our pool
            let pool_idx = match self.pool_address_to_index.get(&log_addr) {
                Some(entry) => *entry.value(),
                None => continue,
            };

            if log.topics().is_empty() {
                continue;
            }

            let topic0 = log.topics()[0];
            let data = log.data().data.as_ref();
            let block_number = log.block_number.unwrap_or(0);

            if topic0 == SYNC_TOPIC {
                // Sync(uint112 reserve0, uint112 reserve1)
                // ABI-encoded as two uint256 words (padded from uint112)
                if data.len() >= 64 {
                    let r0 = U256::from_be_slice(&data[0..32]);
                    let r1 = U256::from_be_slice(&data[32..64]);

                    let update = ReserveUpdate {
                        pool_address: log_addr,
                        pool_index: pool_idx,
                        update_type: EventType::Sync,
                        reserve0: Some(r0),
                        reserve1: Some(r1),
                        sqrt_price_x96: None,
                        liquidity: None,
                        tick: None,
                        block_number,
                    };

                    self.process_update(&update);
                    dirty_batch.push(pool_idx);

                    // INSTANT update: write directly to SharedState.reserves
                    // so evaluator sees fresh data without waiting for merge cycle
                    if let Some(ref state) = *self.shared_state.read() {
                        let mut reserves = state.reserves.write();
                        if let Some(entry) = reserves.get_mut(&pool_idx) {
                            if block_number >= entry.block_number {
                                entry.reserve0 = r0;
                                entry.reserve1 = r1;
                                entry.block_number = block_number;
                                entry.success = true;
                            }
                        }
                    }

                    // Broadcast to WS frontend with USD TVL estimate
                    if let Some(ref tx) = *self.event_broadcast.read() {
                        let tvl_usd = self.estimate_v2_tvl_usd(pool_idx, r0, r1);
                        let _ = tx.send(
                            serde_json::json!({
                                "event": "Sync",
                                "pool": format!("{:#x}", log_addr),
                                "pool_index": pool_idx,
                                "block": block_number,
                                "reserve0": tvl_usd.clone(),
                                "reserve1": "",
                            })
                            .to_string(),
                        );
                    }

                    debug!(
                        pool = %log_addr,
                        pool_idx = pool_idx,
                        block = block_number,
                        "Sync event: r0={}, r1={}", r0, r1
                    );
                }
            } else if topic0 == SWAP_V3_TOPIC {
                // V3 Swap: data = (int256 amount0, int256 amount1, uint160 sqrtPriceX96, uint128 liquidity, int24 tick)
                // Each field is ABI-encoded as 32 bytes. Total = 160 bytes.
                if data.len() >= 160 {
                    let sqrt_price = U256::from_be_slice(&data[64..96]);
                    let liquidity_raw = U256::from_be_slice(&data[96..128]);
                    let tick_raw = U256::from_be_slice(&data[128..160]);

                    // liquidity is uint128 — safe to truncate
                    let liquidity = liquidity_raw.to::<u128>();

                    // tick is int24, ABI-encoded as int256 with sign extension.
                    // For negative values, the high bits are all 1s.
                    // Extract low 32 bits and interpret as i32 (int24 fits in i32).
                    let tick = tick_raw.as_limbs()[0] as i32;

                    let update = ReserveUpdate {
                        pool_address: log_addr,
                        pool_index: pool_idx,
                        update_type: EventType::SwapV3,
                        reserve0: None,
                        reserve1: None,
                        sqrt_price_x96: Some(sqrt_price),
                        liquidity: Some(liquidity),
                        tick: Some(tick),
                        block_number,
                    };

                    self.process_update(&update);
                    dirty_batch.push(pool_idx);

                    // INSTANT update: write V3 data directly to SharedState.reserves
                    if let Some(ref state) = *self.shared_state.read() {
                        let mut reserves = state.reserves.write();
                        if let Some(entry) = reserves.get_mut(&pool_idx) {
                            if block_number >= entry.block_number {
                                entry.sqrt_price_x96 = sqrt_price;
                                entry.liquidity = U256::from(liquidity);
                                entry.tick = tick;
                                entry.block_number = block_number;
                                entry.success = true;
                                // Virtual reserves
                                let q96 = U256::from(1u128) << 96;
                                let liq_u = U256::from(liquidity);
                                if !sqrt_price.is_zero() {
                                    entry.reserve0 = liq_u * q96 / sqrt_price;
                                    entry.reserve1 = liq_u * sqrt_price / q96;
                                }
                            }
                        }
                    }

                    // Broadcast to WS frontend with USD TVL estimate
                    if let Some(ref tx) = *self.event_broadcast.read() {
                        let tvl_usd = self.estimate_v3_tvl_usd(pool_idx, sqrt_price, liquidity);
                        let _ = tx.send(
                            serde_json::json!({
                                "event": "V3Swap",
                                "pool": format!("{:#x}", log_addr),
                                "pool_index": pool_idx,
                                "block": block_number,
                                "liquidity": tvl_usd,
                                "tick": tick,
                            })
                            .to_string(),
                        );
                    }

                    debug!(
                        pool = %log_addr,
                        pool_idx = pool_idx,
                        block = block_number,
                        "V3 Swap event: sqrtP={}, liq={}, tick={}", sqrt_price, liquidity, tick
                    );
                }
            } else if topic0 == MINT_V3_TOPIC || topic0 == BURN_V3_TOPIC {
                // V3 Mint or Burn: liquidity changed.
                // Parse amount0/amount1 from event data and immediately update
                // actual_balance estimates. Also fetch fresh slot0 via IPC.
                let event_name = if topic0 == MINT_V3_TOPIC {
                    "Mint"
                } else {
                    "Burn"
                };

                // Extract amount0, amount1 from Mint/Burn data
                let (amount0, amount1) = if topic0 == MINT_V3_TOPIC && data.len() >= 128 {
                    // Mint: data = sender(32) + amount(32) + amount0(32) + amount1(32)
                    let a0 = U256::from_be_slice(&data[64..96]);
                    let a1 = U256::from_be_slice(&data[96..128]);
                    (a0, a1)
                } else if topic0 == BURN_V3_TOPIC && data.len() >= 96 {
                    // Burn: data = amount(32) + amount0(32) + amount1(32)
                    let a0 = U256::from_be_slice(&data[32..64]);
                    let a1 = U256::from_be_slice(&data[64..96]);
                    (a0, a1)
                } else {
                    (U256::ZERO, U256::ZERO)
                };

                // Update cached reserves: Mint adds, Burn subtracts
                if let Some(mut entry) = self.event_cache.get_mut(&pool_idx) {
                    if block_number >= entry.last_event_block {
                        if topic0 == MINT_V3_TOPIC {
                            entry.reserve0 = entry.reserve0.saturating_add(amount0);
                            entry.reserve1 = entry.reserve1.saturating_add(amount1);
                        } else {
                            entry.reserve0 = entry.reserve0.saturating_sub(amount0);
                            entry.reserve1 = entry.reserve1.saturating_sub(amount1);
                        }
                        entry.last_event_block = block_number;
                        entry.last_update_nanos = nanos_now();
                    }
                } else {
                    // No cache entry yet — create with just the amounts
                    let update = ReserveUpdate {
                        pool_address: log_addr,
                        pool_index: pool_idx,
                        update_type: EventType::LiquidityDirty,
                        reserve0: None,
                        reserve1: None,
                        sqrt_price_x96: None,
                        liquidity: None,
                        tick: None,
                        block_number,
                    };
                    self.process_update(&update);
                }

                dirty_batch.push(pool_idx);

                // INSTANT update: apply Mint/Burn delta to SharedState.reserves
                if !amount0.is_zero() || !amount1.is_zero() {
                    if let Some(ref state) = *self.shared_state.read() {
                        let mut reserves = state.reserves.write();
                        if let Some(entry) = reserves.get_mut(&pool_idx) {
                            if block_number >= entry.block_number {
                                if topic0 == MINT_V3_TOPIC {
                                    entry.actual_balance0 =
                                        entry.actual_balance0.saturating_add(amount0);
                                    entry.actual_balance1 =
                                        entry.actual_balance1.saturating_add(amount1);
                                    entry.reserve0 = entry.reserve0.saturating_add(amount0);
                                    entry.reserve1 = entry.reserve1.saturating_add(amount1);
                                } else {
                                    entry.actual_balance0 =
                                        entry.actual_balance0.saturating_sub(amount0);
                                    entry.actual_balance1 =
                                        entry.actual_balance1.saturating_sub(amount1);
                                    entry.reserve0 = entry.reserve0.saturating_sub(amount0);
                                    entry.reserve1 = entry.reserve1.saturating_sub(amount1);
                                }
                                entry.block_number = block_number;
                            }
                        }
                    }
                }

                // Broadcast to WS frontend
                if let Some(ref tx) = *self.event_broadcast.read() {
                    let _ = tx.send(
                        serde_json::json!({
                            "event": event_name,
                            "pool": format!("{:#x}", log_addr),
                            "pool_index": pool_idx,
                            "block": block_number,
                            "amount0": amount0.to_string(),
                            "amount1": amount1.to_string(),
                        })
                        .to_string(),
                    );
                }

                debug!(
                    pool = %log_addr,
                    pool_idx = pool_idx,
                    block = block_number,
                    amount0 = %amount0,
                    amount1 = %amount1,
                    "V3 {} event: reserves updated instantly", event_name
                );
            } else if topic0 == DEPOSIT_TOPIC || topic0 == WITHDRAWAL_TOPIC {
                // wS Deposit/Withdrawal — early signal for large swaps.
                // When someone wraps a large amount of native S → wS, it usually
                // means a big swap is coming. Mark ALL wS-related pools dirty
                // to trigger immediate reserve refresh.
                if data.len() >= 32 {
                    let amount = U256::from_be_slice(&data[0..32]);
                    let amount_u128 = amount.to::<u128>();

                    if amount_u128 >= WS_MIN_SIGNAL_WEI {
                        let event_name = if topic0 == DEPOSIT_TOPIC {
                            "Deposit"
                        } else {
                            "Withdrawal"
                        };
                        let amount_f = amount_u128 as f64 / 1e18;

                        // Broadcast to WS frontend
                        if let Some(ref tx) = *self.event_broadcast.read() {
                            let _ = tx.send(
                                serde_json::json!({
                                    "event": format!("wS_{}", event_name),
                                    "pool": format!("{:#x}", log_addr),
                                    "block": block_number,
                                    "amount": format!("{:.2}", amount_f),
                                    "amount_usd": format!("{:.2}", amount_f * 0.5), // approx
                                })
                                .to_string(),
                            );
                        }

                        info!(
                            amount = format!("{:.1} wS", amount_f),
                            block = block_number,
                            "[SIGNAL] Large wS {} detected — marking wS pools dirty",
                            event_name
                        );

                        // Mark all pools involving wS as dirty
                        let ws = Address::from_str(WS_CONTRACT).ok();
                        if let Some(ws_addr) = ws {
                            for entry in self.pool_address_to_index.iter() {
                                // We don't know which pools have wS, so just mark all dirty
                                // The overhead is minimal (one extra scan cycle)
                                dirty_batch.push(*entry.value());
                            }
                        }
                    }
                }
            }

            // Flush dirty batch periodically to amortize callback cost
            if dirty_batch.len() >= 32 || last_flush.elapsed() >= flush_interval {
                if !dirty_batch.is_empty() {
                    dirty_callback(&dirty_batch);
                    dirty_batch.clear();
                }
                last_flush = std::time::Instant::now();
            }
        }

        // Flush remaining
        if !dirty_batch.is_empty() {
            dirty_callback(&dirty_batch);
        }

        Ok(())
    }
}

/// Build pool address -> index mapping from a slice of (address, index) pairs.
pub fn build_pool_address_map(pools: &[(Address, u64)]) -> HashMap<Address, u64> {
    let mut map = HashMap::with_capacity(pools.len());
    for &(addr, idx) in pools {
        map.insert(addr, idx);
    }
    map
}

/// Apply a ReserveUpdate to an EventCacheEntry.
fn apply_update_to_entry(entry: &mut EventCacheEntry, update: &ReserveUpdate) {
    let now_nanos = nanos_now();
    entry.last_event_block = update.block_number;
    entry.last_update_nanos = now_nanos;

    match update.update_type {
        EventType::Sync => {
            if let Some(r0) = update.reserve0 {
                entry.reserve0 = r0;
            }
            if let Some(r1) = update.reserve1 {
                entry.reserve1 = r1;
            }
        }
        EventType::SwapV3 => {
            if let Some(sp) = update.sqrt_price_x96 {
                entry.sqrt_price_x96 = sp;
            }
            if let Some(liq) = update.liquidity {
                entry.liquidity = liq;
            }
            if let Some(t) = update.tick {
                entry.tick = t;
            }
            // Update estimated V3 balances from new liquidity/price
            if !entry.sqrt_price_x96.is_zero() && entry.liquidity > 0 {
                let q96 = U256::from(1u128) << 96;
                let liq_u256 = U256::from(entry.liquidity);
                entry.reserve0 = liq_u256 * q96 / entry.sqrt_price_x96;
                entry.reserve1 = liq_u256 * entry.sqrt_price_x96 / q96;
            }
        }
        EventType::LiquidityDirty => {
            // Mint or Burn detected: only update the block/timestamp to mark the pool
            // as dirty. The cached price/liquidity values are NOT cleared — they remain
            // valid until the next multicall rescan overwrites them with fresh chain data.
            // The dirty flag (last_event_block update above) is sufficient to trigger rescan.
        }
    }
}

/// Get current monotonic time in nanoseconds (for staleness tracking).
/// Format a U256 wei value to human-readable string with given decimals.
fn format_wei(val: U256, decimals: u8) -> String {
    if val.is_zero() {
        return "0".to_string();
    }
    let s = val.to_string();
    let dec = decimals as usize;
    if s.len() <= dec {
        let zeros = dec - s.len();
        let frac = format!("0.{}{}", "0".repeat(zeros), s.trim_end_matches('0'));
        if frac == "0." {
            "0".to_string()
        } else {
            frac
        }
    } else {
        let (integer, frac) = s.split_at(s.len() - dec);
        let frac_trimmed = &frac[..frac.len().min(4)]; // max 4 decimal places
        if frac_trimmed.trim_end_matches('0').is_empty() {
            integer.to_string()
        } else {
            format!("{}.{}", integer, frac_trimmed.trim_end_matches('0'))
        }
    }
}

/// Format V3 liquidity (uint128) to human-readable with thousand separators.
fn format_liquidity_human(val: u128) -> String {
    let s = val.to_string();
    // Add thousand separators
    let mut result = String::new();
    for (i, ch) in s.chars().rev().enumerate() {
        if i > 0 && i % 3 == 0 {
            result.push(',');
        }
        result.push(ch);
    }
    result.chars().rev().collect()
}

/// Approximate USD price for known Sonic tokens.
fn approx_token_price_usd(token: Address, ws_price: f64) -> f64 {
    use crate::graph::builder::{
        addr, SONIC_AXLUSDC, SONIC_FRXUSD, SONIC_SCETH, SONIC_SCUSD, SONIC_STS, SONIC_USDC,
        SONIC_USDT, SONIC_WBTC, SONIC_WETH, SONIC_WOS, SONIC_WS,
    };
    let ws = addr(SONIC_WS);
    let sts = addr(SONIC_STS);
    let wos = addr(SONIC_WOS);
    let usdc = addr(SONIC_USDC);
    let usdt = addr(SONIC_USDT);
    let scusd = addr(SONIC_SCUSD);
    let weth = addr(SONIC_WETH);
    let wbtc = addr(SONIC_WBTC);
    let sceth = addr(SONIC_SCETH);
    let axlusdc = addr(SONIC_AXLUSDC);
    let frxusd = addr(SONIC_FRXUSD);

    if token == ws || token == sts || token == wos {
        ws_price
    } else if token == usdc
        || token == usdt
        || token == scusd
        || token == axlusdc
        || token == frxusd
    {
        1.0
    } else if token == weth || token == sceth {
        2500.0
    } else if token == wbtc {
        90000.0
    } else {
        0.0
    }
}

/// Format USD value as human-readable string.
fn format_usd(val: f64) -> String {
    if val >= 1_000_000.0 {
        format!("${:.2}M", val / 1_000_000.0)
    } else if val >= 1_000.0 {
        format!("${:.0}", val)
    } else if val >= 1.0 {
        format!("${:.2}", val)
    } else if val >= 0.01 {
        format!("${:.4}", val)
    } else {
        format!("${:.2}", val)
    }
}

fn nanos_now() -> u64 {
    use std::time::{SystemTime, UNIX_EPOCH};
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_nanos() as u64
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_dag_idempotent_update() {
        let pools = HashMap::new();
        let processor = EventProcessor::new(pools, "ws://localhost:0".to_string());

        // Insert block 100
        let update_100 = ReserveUpdate {
            pool_address: Address::ZERO,
            pool_index: 42,
            update_type: EventType::Sync,
            reserve0: Some(U256::from(1000u64)),
            reserve1: Some(U256::from(2000u64)),
            sqrt_price_x96: None,
            liquidity: None,
            tick: None,
            block_number: 100,
        };
        processor.process_update(&update_100);

        // Try to update with older block 99 — should NOT overwrite
        let update_99 = ReserveUpdate {
            pool_address: Address::ZERO,
            pool_index: 42,
            update_type: EventType::Sync,
            reserve0: Some(U256::from(500u64)),
            reserve1: Some(U256::from(600u64)),
            sqrt_price_x96: None,
            liquidity: None,
            tick: None,
            block_number: 99,
        };
        processor.process_update(&update_99);

        // Should still have block 100 data
        let (r0, r1, blk) = processor.get_cached_reserves(42).expect("should exist");
        assert_eq!(r0, U256::from(1000u64));
        assert_eq!(r1, U256::from(2000u64));
        assert_eq!(blk, 100);
    }

    #[test]
    fn test_same_block_update_idempotent() {
        let pools = HashMap::new();
        let processor = EventProcessor::new(pools, "ws://localhost:0".to_string());

        // Same block arriving twice — second should overwrite (same block = equal, not less)
        let update = ReserveUpdate {
            pool_address: Address::ZERO,
            pool_index: 10,
            update_type: EventType::Sync,
            reserve0: Some(U256::from(100u64)),
            reserve1: Some(U256::from(200u64)),
            sqrt_price_x96: None,
            liquidity: None,
            tick: None,
            block_number: 50,
        };
        processor.process_update(&update);

        let update2 = ReserveUpdate {
            pool_address: Address::ZERO,
            pool_index: 10,
            update_type: EventType::Sync,
            reserve0: Some(U256::from(150u64)),
            reserve1: Some(U256::from(250u64)),
            sqrt_price_x96: None,
            liquidity: None,
            tick: None,
            block_number: 50,
        };
        processor.process_update(&update2);

        let (r0, _, _) = processor.get_cached_reserves(10).expect("should exist");
        assert_eq!(r0, U256::from(150u64)); // Updated (block 50 >= 50)
    }

    #[test]
    fn test_v3_swap_event_updates_estimated_balances() {
        let pools = HashMap::new();
        let processor = EventProcessor::new(pools, "ws://localhost:0".to_string());

        let q96 = U256::from(1u128) << 96;
        let sqrt_price = q96 * U256::from(2u64); // price = 4 (sqrtPrice = 2 * Q96)
        let liquidity: u128 = 1_000_000_000_000_000_000; // 1e18

        let update = ReserveUpdate {
            pool_address: Address::ZERO,
            pool_index: 7,
            update_type: EventType::SwapV3,
            reserve0: None,
            reserve1: None,
            sqrt_price_x96: Some(sqrt_price),
            liquidity: Some(liquidity),
            tick: Some(100),
            block_number: 200,
        };
        processor.process_update(&update);

        let (sp, liq, tick, blk) = processor.get_cached_v3_data(7).expect("should exist");
        assert_eq!(sp, sqrt_price);
        assert_eq!(liq, liquidity);
        assert_eq!(tick, 100);
        assert_eq!(blk, 200);

        // Estimated balances should be computed
        let entry = processor.event_cache.get(&7).expect("should exist");
        assert!(!entry.reserve0.is_zero());
        assert!(!entry.reserve1.is_zero());
    }
}
