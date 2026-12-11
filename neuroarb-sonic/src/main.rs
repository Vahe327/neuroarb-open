mod api;
mod backrun;
mod chain;
mod config;
mod discovery;
mod executor;
mod flash_source;
mod graph;
mod mempool;
mod metrics;
mod receipt;
mod scanner;
mod state;
mod storage;
mod token_checker;
mod txgate;
mod types;

use alloy::primitives::{Address, U256};
use dashmap::{DashMap, DashSet};
use eyre::Result;
use parking_lot::RwLock;
use rust_decimal::Decimal;
use std::collections::{HashMap, HashSet};
use std::str::FromStr;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Instant;
use tokio::sync::{broadcast, mpsc};
use tokio::time::{timeout, Duration};
use tokio_util::sync::CancellationToken;
use tracing::{debug, error, info, warn};

use crate::chain::client::EvmClient;
use crate::chain::events::{build_pool_address_map, EventProcessor};
use crate::config::AppConfig;
use crate::executor::execute_opportunity;
use crate::graph::evaluator::{evaluate_route, PriceCache, SonicOpportunity as EvalOpportunity};
use crate::graph::{compute_low_liquidity_pools, SonicGraph};
use crate::mempool::{MempoolScanner, MempoolTrigger};
use crate::state::{broadcast_stats, count_active_reserves, get_mempool_stats, SharedState};
use crate::storage::{ClickHouseClient, PostgresClient, RedisClient, ScannerStatsRecord};
use crate::types::*;

//  MAIN ENTRY POINT

#[tokio::main]
async fn main() -> Result<()> {
    // Phase 0: Config + Logging

    // Load .env from neuroarb root (shared secrets)
    let env_path = ".env";
    if std::path::Path::new(env_path).exists() {
        dotenvy::from_path(env_path).ok();
    }

    // Init structured JSON logging (like zap in Go)
    tracing_subscriber::fmt()
        .with_env_filter(
            tracing_subscriber::EnvFilter::try_from_default_env()
                .unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("info")),
        )
        .json()
        .with_target(true)
        .with_thread_names(true)
        .with_line_number(true)
        .init();

    // Parse CLI args: --config <path>
    let config_path = parse_config_path();

    info!(
        config = %config_path,
        version = env!("CARGO_PKG_VERSION"),
        "Starting NeuroArb Sonic (Rust)"
    );

    let config = AppConfig::load(&config_path)?;
    info!(
        chain_id = config.chain.chain_id,
        contract = %config.executor.contract_address,
        min_profit = %config.executor.min_profit_usd,
        feem = %config.executor.feem_gas_discount,
        max_hops = config.executor.max_hops,
        scan_deadline_ms = config.executor.scan_deadline_ms,
        "Configuration loaded"
    );

    // Validate wallet key is present
    if config.executor.wallet_private_key.is_empty() {
        warn!("SONIC_WALLET_PRIVATE_KEY not set — running in DRY-RUN mode (no TX execution)");
    }

    // Graceful shutdown token
    let cancel = CancellationToken::new();
    let cancel_signal = cancel.clone();

    // SIGTERM/SIGINT handler
    tokio::spawn(async move {
        let ctrl_c = tokio::signal::ctrl_c();
        let mut sigterm = tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())
            .expect("failed to register SIGTERM handler");

        tokio::select! {
            _ = ctrl_c => {
                info!("Received SIGINT (Ctrl+C), initiating shutdown");
            }
            _ = sigterm.recv() => {
                info!("Received SIGTERM, initiating shutdown");
            }
        }
        cancel_signal.cancel();
    });

    // Phase 1: Connect Services

    info!("Phase 1: Connecting services...");

    let evm_client = EvmClient::new(&config).await?;
    info!(
        wallet = %evm_client.wallet_address,
        contract = %evm_client.contract_addr,
        ipc = %evm_client.ipc_path(),
        ws = %evm_client.ws_url(),
        http = %evm_client.http_url(),
        "EvmClient connected"
    );

    // Initialize nonce from chain
    if evm_client.has_signer() {
        evm_client.init_nonce().await?;
    }

    // Start block subscription (background — reconnects automatically)
    evm_client.start_block_subscription();

    // Wait for first block
    let initial_block = {
        let mut block_rx = evm_client.subscribe_blocks();
        let first = timeout(Duration::from_secs(30), block_rx.recv()).await;
        match first {
            Ok(Ok(b)) => {
                info!(block = b, "First block received from subscription");
                b
            }
            _ => {
                // Fallback: get block number via HTTP
                let b = evm_client.get_block_number().await?;
                info!(
                    block = b,
                    "Got block number via HTTP (WS not yet available)"
                );
                b
            }
        }
    };

    // Redis
    let redis = Arc::new(
        RedisClient::new(
            &config.redis.url,
            &config.redis.key_prefix,
            config.redis.flush_interval_ms,
        )
        .await?,
    );
    redis.start_flush_loop();

    // ClickHouse
    let clickhouse = Arc::new(ClickHouseClient::new(
        &config.clickhouse.url,
        &config.clickhouse.database,
        &config.clickhouse.username,
        &config.clickhouse.password,
    )?);
    clickhouse.ensure_tables().await?;
    clickhouse.start_flush_loop();

    // PostgreSQL
    let postgres = Arc::new(
        PostgresClient::new(
            &config.postgres.host,
            config.postgres.port,
            &config.postgres.user,
            &config.postgres.password_env,
            &config.postgres.database,
            config.postgres.max_connections,
        )
        .await?,
    );

    // Phase 2: Load Pools

    info!("Phase 2: Loading pools...");

    // Load from contract
    let pool_count = evm_client.get_pool_count().await?;
    info!(pool_count = pool_count, "Contract pool count");

    let raw_pools = if pool_count > 0 {
        evm_client.get_pool_batch(0, pool_count).await?
    } else {
        Vec::new()
    };

    // Supplement from PostgreSQL
    let pg_pools = match postgres.get_sonic_pools().await {
        Ok(p) => p,
        Err(e) => {
            warn!(error = %e, "PostgreSQL pool load failed, using contract-only pools");
            Vec::new()
        }
    };

    // Build PoolInfo from contract data
    let mut pools_map: HashMap<u64, PoolInfo> = HashMap::with_capacity(raw_pools.len());
    let mut pool_list: Vec<PoolInfo> = Vec::with_capacity(raw_pools.len());
    let pool_addr_to_index: Arc<DashMap<Address, u64>> =
        Arc::new(DashMap::with_capacity(raw_pools.len()));

    let mut v2_count = 0u32;
    let mut v3_count = 0u32;
    let mut solidly_count = 0u32;
    let mut algebra_count = 0u32;

    for (idx, cp) in &raw_pools {
        let pool_type = match PoolType::from_u8(cp.poolType) {
            Some(pt) => pt,
            None => continue,
        };

        let pool_info = PoolInfo {
            index: *idx,
            pool_type,
            pool: cp.pool,
            token0: cp.token0,
            token1: cp.token1,
            decimals0: cp.decimals0,
            decimals1: cp.decimals1,
            fee: cp.fee.to::<u32>(),
            active: cp.active,
            is_stable: false,
            is_ramses_cl: false,
            is_algebra: pool_type == PoolType::Algebra,
            dex_name: String::new(),
        };

        match pool_type {
            PoolType::V2 => v2_count += 1,
            PoolType::V3 => v3_count += 1,
            PoolType::Solidly => solidly_count += 1,
            PoolType::Algebra => algebra_count += 1,
        }

        pool_addr_to_index.insert(cp.pool, *idx);
        pools_map.insert(*idx, pool_info.clone());
        pool_list.push(pool_info);
    }

    // Supplement pool metadata from PostgreSQL (dex_name, is_stable, is_ramses_cl)
    for pg_pool in &pg_pools {
        let pidx = pg_pool.pool_index as u64;
        if let Some(pool) = pools_map.get_mut(&pidx) {
            pool.is_stable = pg_pool.is_stable;
            pool.dex_name = pg_pool.dex_name.clone();
            if pg_pool.dex_name.contains("shadow_cl") || pg_pool.dex_name.contains("ramses") {
                pool.is_ramses_cl = true;
            }
        }
    }

    // Also update pool_list
    for pool in &mut pool_list {
        if let Some(updated) = pools_map.get(&pool.index) {
            pool.is_stable = updated.is_stable;
            pool.dex_name = updated.dex_name.clone();
            pool.is_ramses_cl = updated.is_ramses_cl;
        }
    }

    // Build pool_map: index -> position in pool_list
    let pool_map_idx: HashMap<u64, usize> = pool_list
        .iter()
        .enumerate()
        .map(|(pos, p)| (p.index, pos))
        .collect();

    info!(
        total = pool_list.len(),
        v2 = v2_count,
        v3 = v3_count,
        solidly = solidly_count,
        algebra = algebra_count,
        "Pools loaded"
    );

    // Phase 3: Initial Reserve Scan

    info!("Phase 3: Scanning reserves for all pools...");

    let all_indices: Vec<u64> = pools_map.keys().copied().collect();
    let scan_start = Instant::now();
    let raw_reserves = evm_client.scan_reserves(&all_indices).await?;
    let scan_duration = scan_start.elapsed();

    let mut reserves_map: HashMap<u64, ReserveData> = HashMap::with_capacity(raw_reserves.len());
    let mut active_reserves_count = 0u32;

    let now_ts = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs();

    for cr in &raw_reserves {
        let pool_index = cr.poolIndex.to::<u64>();
        let mut rd = ReserveData::new(pool_index);
        rd.success = cr.success;
        rd.sqrt_price_x96 = U256::from(cr.sqrtPriceX96);
        rd.tick = cr.tick.as_i32();
        rd.liquidity = U256::from(cr.liq);
        rd.dynamic_fee = cr.dynamicFee;
        rd.block_number = initial_block;
        rd.last_update_ts = now_ts;

        // For V3/Algebra, reserve0/reserve1 from scanReserves are actual token
        // balances, not virtual reserves. Store properly per pool type.
        if let Some(pool) = pools_map.get(&pool_index) {
            match pool.pool_type {
                PoolType::V3 | PoolType::Algebra => {
                    rd.actual_balance0 = U256::from(cr.reserve0);
                    rd.actual_balance1 = U256::from(cr.reserve1);
                    if !rd.sqrt_price_x96.is_zero() && !rd.liquidity.is_zero() {
                        let q96 = U256::from(1u128) << 96;
                        rd.reserve0 = rd.liquidity * q96 / rd.sqrt_price_x96;
                        rd.reserve1 = rd.liquidity * rd.sqrt_price_x96 / q96;
                    }
                }
                _ => {
                    rd.reserve0 = U256::from(cr.reserve0);
                    rd.reserve1 = U256::from(cr.reserve1);
                }
            }
            if rd.has_liquidity(pool.pool_type) {
                active_reserves_count += 1;
            }
            rd.is_stable = pool.is_stable;
        } else {
            // Pool not found — store raw reserves as fallback
            rd.reserve0 = U256::from(cr.reserve0);
            rd.reserve1 = U256::from(cr.reserve1);
        }

        reserves_map.insert(pool_index, rd);
    }

    info!(
        total = raw_reserves.len(),
        active = active_reserves_count,
        duration_ms = scan_duration.as_millis() as u64,
        "Initial reserve scan complete"
    );

    // Phase 3b is deferred to background (after API server starts) to avoid blocking startup.
    // See "Background honeypot check" task below in Phase 6b.

    // Phase 3c: Discover flashable tokens from BEETS Vault

    info!("Phase 3c: Discovering flashable tokens from BEETS Vault...");

    // Minimum vault balance to qualify as a flash-loan base token: 1e15 wei (~$0.50 for 18d).
    let min_flash_balance = U256::from(1_000_000_000_000_000u64);

    let beets_discovered: Vec<(Address, U256)> = match evm_client
        .discover_flashable_tokens(&pool_list, min_flash_balance)
        .await
    {
        Ok(found) => {
            info!(
                count = found.len(),
                "Phase 3c: BEETS Vault flashable token discovery complete"
            );
            found
        }
        Err(e) => {
            warn!(error = %e, "Phase 3c: BEETS Vault discovery failed, using hardcoded base tokens only");
            Vec::new()
        }
    };

    // Build the merged base token list for graph construction.
    // Start from BEETS-discovered tokens (address, decimals), deduplicated against hardcoded list.
    // Hardcoded tokens are always included as fallback.
    let hardcoded_base = crate::graph::builder::sonic_base_tokens();

    // Collect decimals from pool data for discovered tokens
    let pool_dec_map: HashMap<Address, u8> = {
        let mut m = HashMap::new();
        for pool in &pool_list {
            if pool.decimals0 > 0 {
                m.entry(pool.token0).or_insert(pool.decimals0);
            }
            if pool.decimals1 > 0 {
                m.entry(pool.token1).or_insert(pool.decimals1);
            }
        }
        m
    };

    // Build base token list for graph: ONLY hardcoded base tokens.
    // BEETS-discovered tokens are kept for flash loan availability checks,
    // but NOT used as route base tokens. Otherwise shitcoins with BEETS vault
    // balance become flash_token and profit stays as illiquid tokens on contract.
    let hardcoded_set: HashSet<Address> = hardcoded_base.iter().map(|(a, _, _)| *a).collect();

    let mut flashable_base: Vec<(Address, u8)> = Vec::new();
    for (addr, _, dec) in &hardcoded_base {
        flashable_base.push((*addr, *dec));
    }

    // Count how many BEETS-discovered tokens are NOT base tokens (informational)
    let shitcoin_count = beets_discovered
        .iter()
        .filter(|(addr, _)| !hardcoded_set.contains(addr))
        .count();

    info!(
        discovered = beets_discovered.len(),
        hardcoded = hardcoded_base.len(),
        shitcoins_excluded = shitcoin_count,
        total_base = flashable_base.len(),
        "Flashable base tokens for graph (shitcoins excluded from routes)"
    );

    // Phase 4: Build Token Graph

    info!("Phase 4: Building token graph and precomputing routes...");

    // Load the persistent blacklist early so graph builder can exclude permanently
    // blacklisted tokens from route precomputation.
    let early_bl_set: std::collections::HashSet<alloy::primitives::Address> = {
        let path = std::path::Path::new(&config.blacklist.persistent_file);
        if path.exists() {
            #[derive(serde::Deserialize)]
            struct BLFile {
                tokens: Vec<BLEntry>,
            }
            #[derive(serde::Deserialize)]
            struct BLEntry {
                address: String,
            }
            match std::fs::read_to_string(path)
                .ok()
                .and_then(|s| serde_json::from_str::<BLFile>(&s).ok())
            {
                Some(f) => f
                    .tokens
                    .iter()
                    .filter_map(|e| e.address.parse::<alloy::primitives::Address>().ok())
                    .collect(),
                None => std::collections::HashSet::new(),
            }
        } else {
            std::collections::HashSet::new()
        }
    };

    let token_graph = Arc::new(SonicGraph::new(config.executor.max_hops));
    // Use dynamically discovered base tokens from BEETS Vault (with hardcoded fallback).
    token_graph.build_from_pools_with_base(&pool_list, Some(&early_bl_set), Some(&flashable_base));

    let graph_data = token_graph.load();
    info!(
        routes = graph_data.routes.len(),
        two_hop = graph_data.two_hop_end,
        three_hop = graph_data.three_hop_end - graph_data.two_hop_end,
        four_hop = graph_data.routes.len() - graph_data.three_hop_end,
        route_pools = graph_data.route_pool_set.len(),
        "Token graph built"
    );
    drop(graph_data);

    // Phase 5: Initial Prices

    info!("Phase 5: Getting initial prices...");

    // Find wS/USDC pool with HIGHEST liquidity for price lookups.
    // The first pool found could be a dust pool, so pick the one with the largest wS
    // reserve among all V2 and Solidly wS/USDC pools.
    let ws_addr = crate::graph::builder::addr(crate::graph::builder::SONIC_WS);
    let usdc_addr = crate::graph::builder::addr(crate::graph::builder::SONIC_USDC);

    {
        let mut best_pool: Option<&PoolInfo> = None;
        let mut best_reserve = U256::ZERO;

        for pool in &pool_list {
            if !pool.active {
                continue;
            }
            // Accept V2 and Solidly pools (both have direct reserves)
            if pool.pool_type != PoolType::V2 && pool.pool_type != PoolType::Solidly {
                continue;
            }
            let has_ws = (pool.token0 == ws_addr && pool.token1 == usdc_addr)
                || (pool.token1 == ws_addr && pool.token0 == usdc_addr);
            if !has_ws {
                continue;
            }
            // Pick by highest wS reserve (= most liquid)
            if let Some(rd) = reserves_map.get(&pool.index) {
                let ws_reserve = if pool.token0 == ws_addr {
                    rd.reserve0
                } else {
                    rd.reserve1
                };
                if ws_reserve > best_reserve {
                    best_reserve = ws_reserve;
                    best_pool = Some(pool);
                }
            }
        }

        if let Some(pool) = best_pool {
            let ws_is_token0 = pool.token0 == ws_addr;
            evm_client.set_ws_usdc_pool(pool.pool, ws_is_token0);
            info!(
                pool = %pool.pool,
                pool_index = pool.index,
                ws_is_token0,
                ws_reserve = %best_reserve,
                "Set wS/USDC pool for price lookups (highest liquidity)"
            );
        } else {
            warn!("No wS/USDC V2/Solidly pool found among active pools");
        }
    }

    let sonic_price = evm_client.get_sonic_price().await?;
    let sonic_price = if sonic_price.is_zero() {
        // Fallback was $0.50 but wS actually trades around $0.04-0.06.
        // $0.50 caused 11x gas overestimation, killing all non-LST opportunities.
        // Use $0.05 as a safer fallback — still approximate but within 2x of reality.
        warn!("wS price from pool is zero, using fallback $0.05");
        Decimal::from_str("0.05").unwrap_or(Decimal::ONE)
    } else {
        sonic_price
    };
    info!(price = %sonic_price, "Initial wS price (USD)");

    // Build initial price cache
    let initial_price_cache = PriceCache::build(sonic_price, &reserves_map, &pools_map);
    info!(
        tokens = initial_price_cache.len(),
        "Initial price cache built"
    );

    // Store prices in Redis
    for (addr, _, _) in crate::chain::constants::base_tokens() {
        if let Some(price) = initial_price_cache.get(&addr) {
            redis.set_price(addr, &price, initial_block);
        }
    }

    // Phase 6: Initialize Shared State

    let safe_tokens = crate::chain::constants::safe_token_set();
    let staked_tokens = crate::chain::constants::staked_token_set();

    let blacklist = TokenBlacklist::new(
        safe_tokens,
        config.blacklist.session_ttl_blocks,
        config.blacklist.phantom_threshold_blocks,
        config.blacklist.decay_interval_secs,
        config.blacklist.persistent_file.clone(),
    );

    let latest_block_atomic = Arc::new(AtomicU64::new(initial_block));
    let latest_stats_json = Arc::new(parking_lot::RwLock::new(String::new()));

    let state = Arc::new(SharedState {
        pools: RwLock::new(pools_map),
        pool_list: RwLock::new(pool_list),
        pool_map: RwLock::new(pool_map_idx),
        pool_addr_to_index: Arc::clone(&pool_addr_to_index),
        reserves: RwLock::new(reserves_map),
        graph: Arc::clone(&token_graph),
        blacklist: Arc::clone(&blacklist),
        sonic_price_usd: RwLock::new(sonic_price),
        sonic_price_last_refresh: RwLock::new(Instant::now()),
        latest_block: Arc::clone(&latest_block_atomic),
        highest_processed_block: AtomicU64::new(initial_block),
        total_scans: AtomicU64::new(0),
        total_opps_found: AtomicU64::new(0),
        total_executed: AtomicU64::new(0),
        total_reverts: AtomicU64::new(0),
        total_profit_usd: RwLock::new(Decimal::ZERO),
        consecutive_reverts: AtomicU64::new(0),
        circuit_breaker_until: RwLock::new(None),
        is_active: AtomicBool::new(true),
        last_scan_duration_ms: AtomicU64::new(0),
        diag: crate::graph::evaluator::DiagCounters::new(),
        last_opp_json: RwLock::new(None),
        mempool_stats: RwLock::new(None),
        staked_tokens: staked_tokens.clone(),
        // pending_tx_active and pending_tx_block removed — dead code.
        wallet_address: RwLock::new(format!("{:#x}", evm_client.wallet_address)),
        contract_address: RwLock::new(format!("{:#x}", evm_client.contract_addr)),
        wallet_balance_s: RwLock::new("0".to_string()),
        wallet_balance_ws: RwLock::new("0".to_string()),
        contract_balance_s: RwLock::new("0".to_string()),
        contract_token_balances: RwLock::new(Vec::new()),
        start_time_secs: AtomicU64::new(
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap_or_default()
                .as_secs(),
        ),
        aave_flash_max: RwLock::new(HashMap::new()),
        flashable_tokens: RwLock::new(beets_discovered),
        flashable_base_for_graph: RwLock::new(flashable_base),
        last_route_eval_ms: AtomicU64::new(0),
        last_sim_ms: AtomicU64::new(0),
        last_exec_ms: AtomicU64::new(0),
        recent_events: RwLock::new(Vec::with_capacity(50)),
        route_loss_cooldown: DashMap::new(),
        event_dirty_pools: Arc::new(DashSet::new()),
    });

    // Phase 6a: Populate Aave V3 flash loan maximums
    // Query each base token's balance in the Aave pool — that is the max flash amount.
    // Must happen after SharedState is created so we can write into state.aave_flash_max.
    {
        let aave_pool_addr: Address = crate::chain::constants::AAVE_V3_POOL
            .parse()
            .expect("AAVE_V3_POOL constant is a valid address");
        let mut aave_max = state.aave_flash_max.write();
        for (token_addr, symbol, _decimals) in crate::chain::constants::base_tokens() {
            match evm_client.balance_of(token_addr, aave_pool_addr).await {
                Ok(bal) if !bal.is_zero() => {
                    aave_max.insert(token_addr, bal);
                }
                Ok(_) => {
                    debug!(
                        token = symbol,
                        "Aave V3 pool has zero balance for token, skipping"
                    );
                }
                Err(e) => {
                    debug!(token = symbol, error = %e, "Aave V3 balance query failed");
                }
            }
        }
        if !aave_max.is_empty() {
            info!(
                tokens = aave_max.len(),
                "Aave V3 flash loan maximums loaded"
            );
        } else {
            warn!("Aave V3 flash loan maximums: all tokens returned zero or error");
        }
    }

    // Phase 6b: Start Background Tasks

    info!("Phase 6: Starting background tasks...");

    // Background honeypot/tax token check (non-blocking — runs while main loop starts)
    if config.honeypot_check.enabled {
        let hp_client = Arc::clone(&evm_client);
        let hp_state = Arc::clone(&state);
        let hp_graph = Arc::clone(&token_graph);
        let hp_blacklist = Arc::clone(&blacklist);
        let hp_config = config.clone();
        let hp_safe = crate::chain::constants::safe_token_set();
        tokio::spawn(async move {
            info!("Background honeypot check starting...");
            let mut pool_list_copy = hp_state.pool_list.read().clone();
            let reserves_copy = hp_state.reserves.read().clone();
            let deactivated = crate::token_checker::filter_honeypot_pools(
                &hp_client,
                &mut pool_list_copy,
                &reserves_copy,
                &hp_safe,
            )
            .await;
            if deactivated > 0 {
                // Apply deactivations to shared state
                // Lock individually to avoid deadlock with other writers.
                {
                    let mut pools = hp_state.pools.write();
                    for pool in &pool_list_copy {
                        if !pool.active {
                            if let Some(p) = pools.get_mut(&pool.index) {
                                p.active = false;
                            }
                        }
                    }
                }
                {
                    let mut plist = hp_state.pool_list.write();
                    *plist = pool_list_copy;
                }
                // Rebuild graph with updated pool active status, preserving dynamic base tokens
                let pools = hp_state.pool_list.read().clone();
                let bl_set = hp_blacklist.permanent_addresses();
                let base_tokens = hp_state.flashable_base_for_graph.read().clone();
                let base_override = if base_tokens.is_empty() {
                    None
                } else {
                    Some(base_tokens.as_slice())
                };
                hp_graph.set_skip_pools(std::collections::HashSet::new());
                hp_graph.build_from_pools_with_base(&pools, Some(&bl_set), base_override);
                info!(
                    deactivated = deactivated,
                    routes = hp_graph.route_count(),
                    "Background honeypot check complete — graph rebuilt"
                );
            } else {
                info!("Background honeypot check complete — no bad tokens found");
            }
        });
    }

    // Event processor for Sync/Swap events
    let pool_address_pairs: Vec<(Address, u64)> = state
        .pool_addr_to_index
        .iter()
        .map(|entry| (*entry.key(), *entry.value()))
        .collect();
    let pool_addr_map = build_pool_address_map(&pool_address_pairs);
    let event_processor = Arc::new(
        EventProcessor::new(pool_addr_map, config.chain.ws_rpc_url.clone())
            .with_ipc(config.chain.ipc_path.clone()),
    );

    // Create event broadcast channel for WS frontend (must be created before event loop)
    let (event_tx, _) = broadcast::channel::<String>(config.api.ws_broadcast_buffer);
    event_processor.set_event_broadcast(event_tx.clone());
    event_processor.set_state(Arc::clone(&state));

    // Event-driven fast path: when Sync/V3 Swap arrives, immediately trigger evaluation
    // instead of waiting for the next block (saves 0-500ms latency).
    let (event_eval_tx, event_eval_rx) = mpsc::channel::<Vec<u64>>(500);
    let event_eval_rx = Arc::new(tokio::sync::Mutex::new(event_eval_rx));

    // Start event subscription (background — reconnects automatically)
    let ep_clone = Arc::clone(&event_processor);
    let event_dirty_set = Arc::clone(&state.event_dirty_pools);
    let event_fast_tx = event_eval_tx.clone();
    tokio::spawn(async move {
        let dirty_set = event_dirty_set;
        let fast_tx = event_fast_tx;
        let callback = Arc::new(move |dirty_pools: &[u64]| {
            // Mark dirty for block loop (fallback)
            for &pidx in dirty_pools {
                dirty_set.insert(pidx);
            }
            // ALSO send immediately to fast-path eval (non-blocking)
            let _ = fast_tx.try_send(dirty_pools.to_vec());
        });
        ep_clone.run_event_loop(callback).await;
    });

    // Phase 5c: Pool Discovery & Auto-Registration
    let known_pools: Arc<DashSet<Address>> = Arc::new(DashSet::new());
    {
        let plist = state.pool_list.read();
        for pool in plist.iter() {
            known_pools.insert(pool.pool);
        }
        info!(
            known = known_pools.len(),
            "Known pool addresses loaded for dedup"
        );
    }

    let mut pool_discovery = crate::discovery::PoolDiscovery::new(
        Arc::clone(&evm_client),
        config.clone(),
        Arc::clone(&state),
        Arc::clone(&token_graph),
        Arc::clone(&event_processor),
        Arc::clone(&known_pools),
    );

    if config.discovery.enabled && config.discovery.bulk_scan_at_startup {
        info!("Phase 5c: Discovering unregistered pools from all factories...");
        match pool_discovery.run_bulk_scan().await {
            Ok(count) if count > 0 => {
                info!(
                    discovered = count,
                    "Bulk scan found new pools — registration queued"
                );
            }
            Ok(_) => {
                info!("Bulk scan complete — no new pools found");
            }
            Err(e) => {
                warn!(error = %e, "Bulk scan failed (non-fatal, continuing)");
            }
        }
    }

    // Start pool discovery background tasks (event listener + registration loop)
    pool_discovery.spawn_event_listener(cancel.clone());
    pool_discovery.spawn_registration_loop(cancel.clone());

    // On-chain transaction history store (reads trades from blockchain, not ClickHouse)
    let onchain_tx_store = crate::chain::tx_history::OnchainTxStore::new(
        evm_client.wallet_address,
        evm_client.contract_addr,
    );

    // Build pool_index -> (token0_symbol, token1_symbol) mapping for route reconstruction
    {
        let token_syms = crate::chain::constants::token_symbol_map();
        let pools_guard = state.pool_list.read();
        let mut pool_symbols = HashMap::new();
        for pool in pools_guard.iter() {
            let sym0 = token_syms
                .get(&pool.token0)
                .map(|s| s.to_string())
                .unwrap_or_else(|| format!("{:#x}", pool.token0));
            let sym1 = token_syms
                .get(&pool.token1)
                .map(|s| s.to_string())
                .unwrap_or_else(|| format!("{:#x}", pool.token1));
            pool_symbols.insert(pool.index, (sym0, sym1));
        }
        onchain_tx_store.set_pool_symbols(pool_symbols);
        info!(
            pools = pools_guard.len(),
            "Pool symbols loaded for tx history route reconstruction"
        );
    }

    // Spawn background historical scan (scans last ~200K blocks ≈ ~1 day on Sonic)
    {
        let scan_store = Arc::clone(&onchain_tx_store);
        let scan_provider = evm_client.http_provider();
        tokio::spawn(async move {
            crate::chain::tx_history::scan_historical(&scan_store, scan_provider, 200_000).await;
        });
    }

    // WS API server
    let (monitor_tx, _) = broadcast::channel::<String>(config.api.ws_broadcast_buffer);
    let (trade_tx, _) = broadcast::channel::<String>(config.api.ws_broadcast_buffer);
    let (opp_tx, _) = broadcast::channel::<String>(config.api.ws_broadcast_buffer);

    let api_listen = config.api.listen_addr.clone();
    let api_monitor_tx = monitor_tx.clone();
    let api_trade_tx = trade_tx.clone();
    let api_opp_tx = opp_tx.clone();
    let api_event_tx = event_tx.clone();
    let api_block = Arc::clone(&latest_block_atomic);
    let api_stats = Arc::clone(&latest_stats_json);
    let api_clickhouse = Arc::clone(&clickhouse);
    let api_tx_store = Arc::clone(&onchain_tx_store);

    tokio::spawn(async move {
        if let Err(e) = crate::api::start_server(
            &api_listen,
            api_monitor_tx,
            api_trade_tx,
            api_opp_tx,
            api_event_tx,
            api_block,
            api_stats,
            api_clickhouse,
            api_tx_store,
        )
        .await
        {
            error!(error = %e, "API server failed");
        }
    });

    // Mempool scanner (if enabled)
    let (mempool_trigger_tx, mempool_trigger_rx) = mpsc::channel::<MempoolTrigger>(2048);
    let mempool_trigger_rx = Arc::new(tokio::sync::Mutex::new(mempool_trigger_rx));

    if config.mempool.enabled {
        let scanner = Arc::new(MempoolScanner::new(
            config.chain.ws_rpc_url.clone(),
            config.chain.http_rpc_url.clone(),
            Arc::clone(&pool_addr_to_index),
            mempool_trigger_tx.clone(),
            config.mempool.rate_limit_ms,
            config.mempool.max_concurrent as usize,
            config.mempool.tx_fetch_timeout_ms,
            config.mempool.seen_tx_ttl_secs,
            config.mempool.cleanup_interval_secs,
        ));

        *state.mempool_stats.write() = Some(Arc::clone(&scanner.stats));
        scanner.start(cancel.clone());
        info!("Mempool scanner started");
    } else {
        info!("Mempool scanner disabled");
    }

    // Stats broadcaster (every N seconds)
    let stats_interval = config.api.stats_interval_secs;
    let stats_state = Arc::clone(&state);
    let stats_redis = Arc::clone(&redis);
    let stats_monitor_tx = monitor_tx.clone();
    let stats_latest = Arc::clone(&latest_stats_json);
    let stats_clickhouse = Arc::clone(&clickhouse);
    let stats_cancel = cancel.clone();
    let stats_graph = Arc::clone(&token_graph);
    let stats_evm = Arc::clone(&evm_client);

    tokio::spawn(async move {
        let mut tick = tokio::time::interval(Duration::from_secs(stats_interval));
        let mut stats_report_counter = 0u64;
        loop {
            tokio::select! {
                _ = stats_cancel.cancelled() => return,
                _ = tick.tick() => {
                    // Refresh wallet + contract balances every 6 intervals (~30s at 5s interval)
                    if stats_report_counter % 6 == 0 {
                        let wallet = stats_evm.wallet_address;
                        let contract = stats_evm.contract_addr;
                        let ws_token: Address = "0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38"
                            .parse().unwrap();

                        // Native S balance (wallet)
                        if let Ok(bal) = stats_evm.get_balance(wallet).await {
                            let s = alloy::primitives::utils::format_ether(bal);
                            *stats_state.wallet_balance_s.write() = s;
                        }
                        // wS balance (wallet)
                        if let Ok(bal) = stats_evm.balance_of(ws_token, wallet).await {
                            let s = alloy::primitives::utils::format_ether(bal);
                            *stats_state.wallet_balance_ws.write() = s;
                        }
                        // Native S balance (contract)
                        if let Ok(bal) = stats_evm.get_balance(contract).await {
                            let s = alloy::primitives::utils::format_ether(bal);
                            *stats_state.contract_balance_s.write() = s;
                        }

                        // All base token balances on contract
                        let base = crate::chain::constants::base_tokens();
                        let queries: Vec<(Address, Address)> = base.iter()
                            .map(|(addr, _, _)| (*addr, contract))
                            .collect();
                        if let Ok(balances) = stats_evm.balance_of_batch(&queries).await {
                            let mut token_bals = Vec::new();
                            for (i, maybe_bal) in balances.iter().enumerate() {
                                if let Some(bal) = maybe_bal {
                                    if !bal.is_zero() {
                                        let (_, sym, decimals) = &base[i];
                                        let formatted = if *decimals == 18 {
                                            alloy::primitives::utils::format_ether(*bal)
                                        } else {
                                            // Manual formatting for non-18 decimals
                                            let divisor = U256::from(10u64).pow(U256::from(*decimals));
                                            let whole = *bal / divisor;
                                            let frac = *bal % divisor;
                                            format!("{}.{:0>width$}", whole, frac, width = *decimals as usize)
                                        };
                                        token_bals.push((sym.to_string(), formatted));
                                    }
                                }
                            }
                            *stats_state.contract_token_balances.write() = token_bals;
                        }
                    }

                    broadcast_stats(
                        &stats_state,
                        &stats_redis,
                        &stats_monitor_tx,
                        &stats_latest,
                        &stats_graph,
                    );
                    stats_report_counter += 1;
                    // Insert scanner stats into ClickHouse every 12 intervals (~60s at 5s interval)
                    if stats_report_counter % 12 == 0 {
                        let block = stats_state.latest_block.load(Ordering::Relaxed);
                        let pools = stats_state.pool_list.read().len() as u32;
                        let active = count_active_reserves(&stats_state);
                        let routes = stats_graph.route_count() as u32;
                        let scan_ms = stats_state.last_scan_duration_ms.load(Ordering::Relaxed) as u32;
                        let opps = stats_state.total_opps_found.load(Ordering::Relaxed) as u32;
                        let (mp_seen, mp_triggered) = get_mempool_stats(&stats_state);

                        stats_clickhouse.insert_scanner_stats(ScannerStatsRecord {
                            timestamp: time::OffsetDateTime::now_utc(),
                            block_number: block,
                            total_pools: pools,
                            active_pools: active,
                            total_routes: routes,
                            scan_duration_ms: scan_ms,
                            opportunities_found: opps,
                            mempool_txs_seen: mp_seen,
                            mempool_triggers: mp_triggered,
                        });
                    }
                }
            }
        }
    });

    // Pool refresh from PostgreSQL (every 5 minutes)
    let refresh_state = Arc::clone(&state);
    let refresh_pg = Arc::clone(&postgres);
    let refresh_client = Arc::clone(&evm_client);
    let refresh_cancel = cancel.clone();
    let refresh_graph = Arc::clone(&token_graph);
    let refresh_blacklist = Arc::clone(&blacklist);
    let refresh_pool_addr = Arc::clone(&pool_addr_to_index);
    let refresh_config = config.clone();

    tokio::spawn(async move {
        let mut tick = tokio::time::interval(Duration::from_secs(300));
        tick.tick().await; // skip first immediate tick — pools already loaded at startup
        loop {
            tokio::select! {
                _ = refresh_cancel.cancelled() => return,
                _ = tick.tick() => {
                    match refresh_pg.get_sonic_pools().await {
                        Ok(pg_pools) => {
                            let mut new_pools_added = 0u32;

                            for pg_pool in &pg_pools {
                                let pidx = pg_pool.pool_index as u64;
                                let already_exists = refresh_state.pools.read().contains_key(&pidx);
                                if already_exists {
                                    continue;
                                }
                                // New pool found — try to load from contract
                                match refresh_client.get_pool_batch(pidx, 1).await {
                                    Ok(batch) if !batch.is_empty() => {
                                        let (idx, cp) = &batch[0];
                                        if let Some(pool_type) = PoolType::from_u8(cp.poolType) {
                                            let pool_info = PoolInfo {
                                                index: *idx,
                                                pool_type,
                                                pool: cp.pool,
                                                token0: cp.token0,
                                                token1: cp.token1,
                                                decimals0: cp.decimals0,
                                                decimals1: cp.decimals1,
                                                fee: cp.fee.to::<u32>(),
                                                active: cp.active,
                                                is_stable: pg_pool.is_stable,
                                                is_ramses_cl: pg_pool.dex_name.contains("shadow_cl") || pg_pool.dex_name.contains("ramses"),
                                                is_algebra: pool_type == PoolType::Algebra,
                                                dex_name: pg_pool.dex_name.clone(),
                                            };

                                            refresh_pool_addr.insert(cp.pool, *idx);
                                            // Insert with short-lived individual locks to avoid
                                            // ABBA deadlock with main-thread readers.
                                            // pool_list+pool_map locked together (they're always
                                            // read together so brief joint lock is safe).
                                            {
                                                let mut pools_w = refresh_state.pools.write();
                                                pools_w.insert(*idx, pool_info.clone());
                                            }
                                            {
                                                let mut plist_w = refresh_state.pool_list.write();
                                                let mut pmap_w = refresh_state.pool_map.write();
                                                plist_w.push(pool_info);
                                                let new_pos = plist_w.len() - 1;
                                                pmap_w.insert(*idx, new_pos);
                                            }
                                            new_pools_added += 1;
                                        }
                                    }
                                    Ok(_) => {
                                        debug!(pool_index = pidx, "Pool refresh: contract returned empty batch for new pool");
                                    }
                                    Err(e) => {
                                        debug!(pool_index = pidx, error = %e, "Pool refresh: failed to fetch new pool from contract");
                                    }
                                }
                            }

                            if new_pools_added > 0 {
                                // Rebuild graph with new pools, preserving dynamic base tokens
                                let pools = refresh_state.pool_list.read().clone();
                                let bl_set = refresh_blacklist.permanent_addresses();
                                let base_tokens = refresh_state.flashable_base_for_graph.read().clone();
                                let base_override = if base_tokens.is_empty() { None } else { Some(base_tokens.as_slice()) };
                                refresh_graph.set_skip_pools(std::collections::HashSet::new());
                                refresh_graph.build_from_pools_with_base(&pools, Some(&bl_set), base_override);
                                info!(
                                    new_pools = new_pools_added,
                                    total = pools.len(),
                                    routes = refresh_graph.route_count(),
                                    "Hot-reloaded new pools from PostgreSQL"
                                );
                            }
                        }
                        Err(e) => {
                            debug!(error = %e, "PostgreSQL pool refresh failed");
                        }
                    }
                }
            }
        }
    });

    // wS price refresher (every N seconds)
    let price_interval = config.scanner.sonic_price_refresh_secs;
    let price_client = Arc::clone(&evm_client);
    let price_state = Arc::clone(&state);
    let price_cancel = cancel.clone();

    tokio::spawn(async move {
        let mut tick = tokio::time::interval(Duration::from_secs(price_interval));
        loop {
            tokio::select! {
                _ = price_cancel.cancelled() => return,
                _ = tick.tick() => {
                    match price_client.get_sonic_price().await {
                        Ok(price) if price > Decimal::ZERO => {
                            *price_state.sonic_price_usd.write() = price;
                            *price_state.sonic_price_last_refresh.write() = Instant::now();
                            debug!(price = %price, "wS price refreshed");
                        }
                        Ok(_) => {
                            debug!("wS price query returned zero, keeping cached value");
                        }
                        Err(e) => {
                            debug!(error = %e, "wS price refresh failed, keeping cached value");
                        }
                    }
                }
            }
        }
    });

    // Aave flash max refresher (every 5 minutes)
    {
        let aave_state = Arc::clone(&state);
        let aave_client = Arc::clone(&evm_client);
        let aave_cancel = cancel.clone();
        tokio::spawn(async move {
            let aave_pool: Address = crate::chain::constants::AAVE_V3_POOL
                .parse()
                .expect("AAVE_V3_POOL constant is a valid address");
            let mut tick = tokio::time::interval(Duration::from_secs(300));
            tick.tick().await; // skip first tick — already populated at startup
            loop {
                tokio::select! {
                    _ = aave_cancel.cancelled() => return,
                    _ = tick.tick() => {
                        let mut new_max = HashMap::new();
                        for (token_addr, _symbol, _dec) in crate::chain::constants::base_tokens() {
                            if let Ok(bal) = aave_client.balance_of(token_addr, aave_pool).await {
                                if !bal.is_zero() {
                                    new_max.insert(token_addr, bal);
                                }
                            }
                        }
                        if !new_max.is_empty() {
                            let count = new_max.len();
                            *aave_state.aave_flash_max.write() = new_max;
                            debug!(tokens = count, "Aave V3 flash loan maximums refreshed");
                        }
                    }
                }
            }
        });
    }

    // Phase 7: MAIN BLOCK LOOP

    info!(block = initial_block, "Phase 7: Entering main block loop");

    let mut block_rx = evm_client.subscribe_blocks();

    let scan_deadline_ms = config.executor.scan_deadline_ms;
    let min_profit_usd = config.executor.min_profit_usd;
    let phantom_cap_usd = config.executor.phantom_profit_cap_usd;
    let lst_profit_cap = config.executor.lst_profit_cap_usd;
    let feem_gas_discount = config.executor.feem_gas_discount;
    let full_scan_interval = config.scanner.full_scan_interval_blocks;
    let graph_rebuild_interval = config.scanner.graph_rebuild_interval_blocks;
    let min_pool_liquidity_usd = config.scanner.min_pool_liquidity_usd;
    let background_refresh_blocks = config.scanner.background_refresh_blocks;
    let circuit_breaker_fails = config.executor.circuit_breaker_fails;
    let circuit_breaker_pause = config.executor.circuit_breaker_pause_secs;
    let sim_before_send = config.executor.simulation_before_send;

    let last_full_scan_block = Arc::new(AtomicU64::new(initial_block));
    let last_graph_rebuild_block = Arc::new(AtomicU64::new(initial_block));
    let mut last_price_refresh_block = initial_block;

    // Pool cooldown: pools used in recent TX blocked for N blocks
    let mut pool_cooldown: HashMap<u64, u64> = HashMap::new();
    let pool_cooldown_blocks: u64 = 60;
    // Route cooldown: don't execute same route within N blocks
    let mut route_cooldown: HashMap<String, u64> = HashMap::new();
    let route_cooldown_blocks: u64 = 600;
    // Phantom sim_profit detection: consecutive identical profits
    let mut last_sim_profits: HashMap<String, (U256, u32)> = HashMap::new();
    // Per-route broadcast tracker: route_label -> (last_profit_wei, last_broadcast_time)
    // Only broadcast a route again if profit changed >5% OR >30s elapsed
    let mut route_broadcast_tracker: HashMap<String, (U256, Instant)> = HashMap::new();

    loop {
        // Wait for new block or mempool trigger, with shutdown check
        let block_num: u64;
        let is_mempool_trigger: bool;
        let mut mempool_dirty_pools: Vec<u64> = Vec::new();
        let mut mempool_tx: Option<alloy::rpc::types::Transaction> = None;

        let mut is_event_trigger = false;
        let mut event_dirty_indices: Vec<u64> = Vec::new();

        {
            let mut mp_rx = mempool_trigger_rx.lock().await;
            let mut ev_rx = event_eval_rx.lock().await;
            tokio::select! {
                _ = cancel.cancelled() => {
                    info!("Shutdown signal received, exiting block loop");
                    break;
                }
                // Fast path: event-driven evaluation (Sync/V3 Swap arrived)
                Some(dirty) = ev_rx.recv() => {
                    block_num = state.latest_block.load(Ordering::Relaxed);
                    is_mempool_trigger = false;
                    is_event_trigger = true;
                    event_dirty_indices = dirty;
                    // Drain any additional pending events (batch them)
                    while let Ok(more) = ev_rx.try_recv() {
                        event_dirty_indices.extend(more);
                    }
                    event_dirty_indices.sort_unstable();
                    event_dirty_indices.dedup();
                }
                block_result = block_rx.recv() => {
                    match block_result {
                        Ok(b) => {
                            block_num = b;
                            is_mempool_trigger = false;
                        }
                        Err(broadcast::error::RecvError::Lagged(n)) => {
                            warn!(lagged = n, "Block subscription lagged, catching up");
                            block_num = evm_client.highest_block();
                            is_mempool_trigger = false;
                        }
                        Err(broadcast::error::RecvError::Closed) => {
                            error!("Block subscription channel closed");
                            break;
                        }
                    }
                }
                mp_trigger = mp_rx.recv() => {
                    match mp_trigger {
                        Some(trigger) => {
                            block_num = state.latest_block.load(Ordering::Relaxed);
                            is_mempool_trigger = true;
                            mempool_dirty_pools = trigger.matched_pools;
                            mempool_tx = trigger.tx.clone();

                            // If matched_pools is empty (router TX without inline pool addrs),
                            // use TxDecoder to extract token addresses from calldata and look up
                            // which pools they belong to via pool metadata.
                            if mempool_dirty_pools.is_empty() {
                                if let Some(ref tx) = trigger.tx {
                                    use alloy::consensus::Transaction as ConsensusTx;
                                    let decoder = crate::mempool::decoder::TxDecoder::new();
                                    let token_addrs = decoder.extract_pool_addresses(tx.input());
                                    let pools_snap = state.pool_list.read();
                                    let mut found_indices = HashSet::new();
                                    for token_addr in &token_addrs {
                                        // Check if this address IS a pool
                                        if let Some(entry) = state.pool_addr_to_index.get(token_addr) {
                                            found_indices.insert(*entry.value());
                                        }
                                        // Also find pools that have this token
                                        for pool in pools_snap.iter() {
                                            if pool.active && (pool.token0 == *token_addr || pool.token1 == *token_addr) {
                                                found_indices.insert(pool.index);
                                            }
                                        }
                                    }
                                    mempool_dirty_pools = found_indices.into_iter().collect();
                                }
                            }

                            debug!(
                                tx = %trigger.tx_hash,
                                pools = mempool_dirty_pools.len(),
                                router = %trigger.router_name,
                                "Mempool trigger received"
                            );
                        }
                        None => continue,
                    }
                }
            }
        }

        let cycle_start = Instant::now();

        // EVENT-DRIVEN FAST PATH: evaluate immediately on Sync/V3 Swap
        // No waiting for eth_getLogs or scanReserves — use cached reserves
        // updated by EventProcessor (hot path, <5ms latency)
        if is_event_trigger && !event_dirty_indices.is_empty() {
            let eval_start = Instant::now();
            let graph_data = state.graph.load();
            let reserves_guard = state.reserves.read();
            let pools_guard = state.pools.read();

            // Find routes through dirty pools
            let mut route_set = std::collections::HashSet::with_capacity(5000);
            for &pidx in &event_dirty_indices {
                if let Some(routes) = graph_data.pool_to_routes.get(&pidx) {
                    for &ridx in routes {
                        route_set.insert(ridx);
                    }
                }
            }

            // Quick filter: routes with liquidity
            let mut candidates: Vec<(u32, U256)> = Vec::with_capacity(500);
            for &ridx in &route_set {
                let route = match graph_data.routes.get(ridx as usize) {
                    Some(r) => r,
                    None => continue,
                };
                if route.tokens.iter().any(|t| state.staked_tokens.contains(t)) {
                    continue;
                }

                let mut all_have_liq = true;
                let mut min_reserve = U256::MAX;
                for step in &route.steps {
                    if let Some(res) = reserves_guard.get(&step.pool_index) {
                        if let Some(pool) = pools_guard.get(&step.pool_index) {
                            if !res.has_liquidity(pool.pool_type) {
                                all_have_liq = false;
                                break;
                            }
                            let r = if step.zero_for_one {
                                res.reserve0
                            } else {
                                res.reserve1
                            };
                            if r < min_reserve {
                                min_reserve = r;
                            }
                        } else {
                            all_have_liq = false;
                            break;
                        }
                    } else {
                        all_have_liq = false;
                        break;
                    }
                }
                if all_have_liq {
                    candidates.push((ridx, min_reserve));
                }
            }

            candidates.sort_by(|a, b| b.1.cmp(&a.1));
            let max_batch = 30.min(candidates.len());
            let top = &candidates[..max_batch];

            // Build batch with 5 flash amounts per route for better ternary search:
            // 2%, 5%, 10%, 20%, 30% of input reserve
            let mut batch_routes: Vec<(u32, Vec<(U256, bool)>, U256)> =
                Vec::with_capacity(max_batch * 5);
            for &(route_idx, _) in top {
                if let Some(route) = graph_data.routes.get(route_idx as usize) {
                    let steps: Vec<(U256, bool)> = route
                        .steps
                        .iter()
                        .map(|s| (U256::from(s.pool_index), s.zero_for_one))
                        .collect();
                    let first = &route.steps[0];
                    let input_res = if let Some(res) = reserves_guard.get(&first.pool_index) {
                        if first.zero_for_one {
                            res.reserve0
                        } else {
                            res.reserve1
                        }
                    } else {
                        continue;
                    };
                    if input_res.is_zero() {
                        continue;
                    }
                    // 5 amounts: 2%, 5%, 10%, 20%, 30%
                    for divisor in [50u64, 20, 10, 5, 3] {
                        let flash = input_res / U256::from(divisor);
                        if !flash.is_zero() {
                            batch_routes.push((route_idx, steps.clone(), flash));
                        }
                    }
                }
            }
            drop(reserves_guard);
            drop(pools_guard);

            if !batch_routes.is_empty() {
                let batch_refs: Vec<(&[(U256, bool)], U256)> = batch_routes
                    .iter()
                    .map(|(_, steps, amt)| (steps.as_slice(), *amt))
                    .collect();

                if let Ok(results) = evm_client.batch_simulate_routes(&batch_refs).await {
                    let graph_data = state.graph.load();
                    // Find the best (route, flash_amount) by REAL profit (amount_out - flash - fee)
                    let mut best_opp: Option<EvalOpportunity> = None;
                    let mut best_profit = U256::ZERO;
                    for (i, maybe_out) in results.iter().enumerate() {
                        if i >= batch_routes.len() {
                            break;
                        }
                        let (route_idx, _, flash_amount) = &batch_routes[i];
                        if let Some(amount_out) = maybe_out {
                            if *amount_out <= *flash_amount {
                                continue;
                            }
                            // Subtract flash loan fee estimate: 5 bps (Aave middle ground).
                            // BEETS and V3Flash (both 0%) carry most routes.
                            let fee = *flash_amount * U256::from(5u64) / U256::from(10000u64);
                            let profit_wei =
                                amount_out.saturating_sub(*flash_amount).saturating_sub(fee);

                            if profit_wei > best_profit {
                                if let Some(route) = graph_data.routes.get(*route_idx as usize) {
                                    best_profit = profit_wei;
                                    best_opp = Some(EvalOpportunity {
                                        flash_token: route.base_token,
                                        flash_amount: *flash_amount,
                                        steps: route
                                            .steps
                                            .iter()
                                            .map(|s| crate::types::route::SwapStepParam {
                                                pool_index: U256::from(s.pool_index),
                                                zero_for_one: s.zero_for_one,
                                                amount_out_min: U256::ZERO,
                                            })
                                            .collect(),
                                        expected_profit: profit_wei,
                                        profit_usd: Decimal::ZERO,
                                        route: route.label.clone(),
                                        gas_estimate: 80_000 + (route.steps.len() as u64) * 80_000,
                                        route_index: route.index,
                                        resolved_flash_source: None,
                                        resolved_flash_pool: None,
                                        resolved_flash_fee_bps: None,
                                        validated_sim_profit: None,
                                    });
                                }
                            }
                        }
                    }

                    if let Some(mut opp) = best_opp {
                        // Convert profit_wei to USD
                        let sonic_price = *state.sonic_price_usd.read();
                        let reserves_snap = state.reserves.read().clone();
                        let pools_snap = state.pools.read().clone();
                        let pc = PriceCache::build(sonic_price, &reserves_snap, &pools_snap);
                        let token_price = pc.get(&opp.flash_token).unwrap_or(sonic_price);
                        if token_price > Decimal::ZERO {
                            let profit_dec =
                                Decimal::from_str_exact(&opp.expected_profit.to_string())
                                    .unwrap_or(Decimal::ZERO);
                            let decimals = pools_snap
                                .values()
                                .find(|p| {
                                    p.token0 == opp.flash_token || p.token1 == opp.flash_token
                                })
                                .map(|p| {
                                    if p.token0 == opp.flash_token {
                                        p.decimals0
                                    } else {
                                        p.decimals1
                                    }
                                })
                                .unwrap_or(18);
                            let divisor = Decimal::from(10u64.pow(decimals as u32));
                            opp.profit_usd = (profit_dec / divisor) * token_price;
                        }

                        // Skip if profit too small BEFORE expensive executeWithoutCheck
                        if opp.profit_usd < config.executor.min_profit_usd {
                            // too small, don't waste time on full sim
                        } else {
                            let latency = eval_start.elapsed().as_millis() as u64;
                            info!(
                                route = %opp.route,
                                profit_wei = %opp.expected_profit,
                                profit_usd = %opp.profit_usd,
                                flash_amount = %opp.flash_amount,
                                dirty_pools = event_dirty_indices.len(),
                                routes_checked = route_set.len(),
                                latency_ms = latency,
                                "[FAST-PATH] Profitable opportunity → executing"
                            );
                            execute_opportunity(
                                &opp,
                                block_num,
                                &cycle_start,
                                &evm_client,
                                &state,
                                &config,
                                &clickhouse,
                                &redis,
                                &trade_tx,
                                &opp_tx,
                                sim_before_send,
                                circuit_breaker_fails,
                                circuit_breaker_pause,
                                None,
                                false,
                            )
                            .await;
                        }
                    }
                }
            }

            // Don't block — continue to normal block processing
            continue;
        }

        // DAG check: only advance highest_processed if this block is >= previous
        if !is_mempool_trigger {
            let prev_highest = state
                .highest_processed_block
                .fetch_max(block_num, Ordering::Relaxed);
            if block_num < prev_highest {
                debug!(
                    block = block_num,
                    highest = prev_highest,
                    "Skipping stale DAG block"
                );
                continue;
            }
        }

        state.latest_block.store(block_num, Ordering::Relaxed);
        redis.set_block(block_num);

        // Update on-chain tx history for new blocks
        if !is_mempool_trigger {
            let tx_store = Arc::clone(&onchain_tx_store);
            let tx_provider = evm_client.http_provider();
            let tx_block = block_num;
            tokio::spawn(async move {
                crate::chain::tx_history::process_new_block(&tx_store, &tx_provider, tx_block)
                    .await;
            });
        }

        // Clean expired cooldowns
        pool_cooldown.retain(|_, until| block_num < *until);
        route_cooldown.retain(|_, until| block_num < *until);
        state
            .route_loss_cooldown
            .retain(|_, until| block_num < *until);
        // Clean stale phantom entries (keep only last 1000)
        if last_sim_profits.len() > 1000 {
            last_sim_profits.clear();
        }

        // Circuit breaker check
        {
            let cb_until = state.circuit_breaker_until.read();
            if let Some(until) = *cb_until {
                if Instant::now() < until {
                    debug!(
                        block = block_num,
                        remaining_secs = (until - Instant::now()).as_secs(),
                        "Circuit breaker active, skipping scan"
                    );
                    continue;
                }
                // Circuit breaker expired — reset
                drop(cb_until);
                *state.circuit_breaker_until.write() = None;
                state.consecutive_reverts.store(0, Ordering::Relaxed);
                state.is_active.store(true, Ordering::Relaxed);
                info!(
                    block = block_num,
                    "Circuit breaker reset, resuming execution"
                );
            }
        }

        // Reset diagnostic counters for this cycle
        state.diag.reset();
        state.total_scans.fetch_add(1, Ordering::Relaxed);

        // SINGLE eth_getLogs: fetch Sync/Swap events for THIS block BEFORE eval
        // This is the ONLY getLogs call per block (removed duplicate from scan cycle).
        // Marks dirty pools AND updates reserves inline for zero-lag evaluation.
        if !is_mempool_trigger {
            use alloy::providers::Provider;
            use alloy::rpc::types::Filter;

            let sync_topic = crate::chain::constants::sync_event_topic();
            let swap_topic = crate::chain::constants::swap_event_topic();

            let filter = Filter::new()
                .from_block(block_num)
                .to_block(block_num)
                .event_signature(vec![sync_topic, swap_topic]);

            match tokio::time::timeout(
                Duration::from_millis(200),
                evm_client.http_provider().get_logs(&filter),
            )
            .await
            {
                Ok(Ok(logs)) => {
                    for log in &logs {
                        let log_addr = log.address();
                        if let Some(entry) = state.pool_addr_to_index.get(&log_addr) {
                            let pidx = *entry.value();
                            state.event_dirty_pools.insert(pidx);

                            // Update reserves inline from log data
                            if !log.topics().is_empty() {
                                let topic0 = log.topics()[0];
                                let data = log.data().data.as_ref();

                                if topic0 == sync_topic && data.len() >= 64 {
                                    let r0 = U256::from_be_slice(&data[0..32]);
                                    let r1 = U256::from_be_slice(&data[32..64]);
                                    event_processor.process_update(
                                        &crate::chain::events::ReserveUpdate {
                                            pool_address: log_addr,
                                            pool_index: pidx,
                                            update_type: crate::chain::events::EventType::Sync,
                                            reserve0: Some(r0),
                                            reserve1: Some(r1),
                                            sqrt_price_x96: None,
                                            liquidity: None,
                                            tick: None,
                                            block_number: block_num,
                                        },
                                    );
                                } else if topic0 == swap_topic && data.len() >= 160 {
                                    let sqrt_price = U256::from_be_slice(&data[64..96]);
                                    let liq_raw = U256::from_be_slice(&data[96..128]);
                                    let tick_raw = U256::from_be_slice(&data[128..160]);
                                    let liquidity = liq_raw.to::<u128>();
                                    let tick = tick_raw.as_limbs()[0] as i32;

                                    event_processor.process_update(
                                        &crate::chain::events::ReserveUpdate {
                                            pool_address: log_addr,
                                            pool_index: pidx,
                                            update_type: crate::chain::events::EventType::SwapV3,
                                            reserve0: None,
                                            reserve1: None,
                                            sqrt_price_x96: Some(sqrt_price),
                                            liquidity: Some(liquidity),
                                            tick: Some(tick),
                                            block_number: block_num,
                                        },
                                    );
                                }
                            }
                        }
                    }
                    if block_num % 50 == 0 {
                        info!(
                            block = block_num,
                            total_logs = logs.len(),
                            dirty = state.event_dirty_pools.len(),
                            "SCAN-DIAG eth_getLogs"
                        );
                    }
                }
                Ok(Err(e)) => {
                    debug!(block = block_num, error = %e, "Inline eth_getLogs failed");
                }
                Err(_) => {
                    debug!(block = block_num, "Inline eth_getLogs timeout (>200ms)");
                }
            }
        }

        // Step 3-7: Fetch events, scan reserves, update state

        // BACKGROUND SCAN: non-blocking reserve update
        // Scan reserves in background — does NOT block the evaluation pipeline.
        // Quick filter + batch sim read current on-chain state via contract,
        // so they don't need fresh cached reserves to be accurate.
        // Cached reserves are only used for quick filter candidate selection.
        {
            let bg_client = Arc::clone(&evm_client);
            let bg_ep = Arc::clone(&event_processor);
            let bg_state = Arc::clone(&state);
            let bg_block = block_num;
            let bg_full_interval = full_scan_interval;
            let bg_graph_interval = graph_rebuild_interval;
            let bg_last_full = Arc::clone(&last_full_scan_block);
            let bg_last_graph = Arc::clone(&last_graph_rebuild_block);
            let bg_mempool_dirty = mempool_dirty_pools.clone();
            let bg_is_mempool = is_mempool_trigger;
            let bg_min_pool_liq = min_pool_liquidity_usd;

            tokio::spawn(async move {
                let _ = run_scan_cycle_bg(
                    bg_block,
                    bg_is_mempool,
                    &bg_mempool_dirty,
                    &bg_client,
                    &bg_ep,
                    &bg_state,
                    bg_full_interval,
                    &bg_last_full,
                    bg_graph_interval,
                    &bg_last_graph,
                    bg_min_pool_liq,
                )
                .await;
            });
        }

        // Step 8: Periodic background price refresh

        if block_num.saturating_sub(last_price_refresh_block) >= background_refresh_blocks {
            last_price_refresh_block = block_num;
            debug!(block = block_num, "Background price cache refresh");
        }

        // Step 9: Get cached wS price

        let sonic_price = *state.sonic_price_usd.read();

        // Step 9b: Backrun decode (mempool triggers only)

        let mut backrun_reserves: Option<HashMap<u64, ReserveData>> = None;
        let mut backrun_gas: Option<(u128, u128)> = None;
        let mut backrun_affected_pools: Vec<u64> = Vec::new();

        if is_mempool_trigger && config.backrun.enabled {
            if let Some(ref tx) = mempool_tx {
                let pools_snap = state.pool_list.read().clone();
                let base_fee_val = evm_client.get_base_fee();
                // Build token price + decimals maps for dust filter
                let reserves_for_prices = state.reserves.read().clone();
                let pool_map_for_prices: HashMap<u64, PoolInfo> = {
                    let pm = state.pool_map.read();
                    pm.iter()
                        .filter_map(|(&idx, &pos)| pools_snap.get(pos).map(|p| (idx, p.clone())))
                        .collect()
                };
                let price_cache =
                    PriceCache::build(sonic_price, &reserves_for_prices, &pool_map_for_prices);
                let token_prices = price_cache.as_map().clone();
                let token_decimals: HashMap<Address, u8> = pools_snap
                    .iter()
                    .flat_map(|p| vec![(p.token0, p.decimals0), (p.token1, p.decimals1)])
                    .collect();
                if let Some(decoded) = backrun::decode_pending_swap(
                    tx,
                    base_fee_val,
                    &pools_snap,
                    &state.pool_addr_to_index,
                    config.backrun.min_victim_amount_usd,
                    &token_prices,
                    &token_decimals,
                ) {
                    let reserves_snap = state.reserves.read().clone();
                    let pool_map_snap = state.pool_map.read().clone();
                    if let Some((modified_reserves, affected)) = backrun::apply_swap_impact(
                        &decoded,
                        &reserves_snap,
                        &pools_snap,
                        &pool_map_snap,
                        &state.pool_addr_to_index,
                    ) {
                        backrun_gas = Some((decoded.victim_gas_tip, decoded.victim_gas_fee_cap));
                        backrun_affected_pools = affected.clone();
                        backrun_reserves = Some(modified_reserves);
                        info!(
                            affected_pools = affected.len(),
                            victim_tip_gwei = decoded.victim_gas_tip / 1_000_000_000,
                            method = %decoded.method,
                            hops = decoded.token_path.len() - 1,
                            amount_in = %decoded.amount_in,
                            "Backrun: decoded victim swap, applied impact to reserves"
                        );
                    }
                }
            }
        }

        // Step 10: Evaluate opportunities
        //
        // THREE PATHS:
        // A) BACKRUN PATH (mempool trigger + successful decode):
        //    - Use post-impact reserves (backrun_reserves) for off-chain AMM evaluation
        //    - Only evaluate routes that touch the victim's affected pools
        //    - This finds arbitrage created BY the victim's swap
        //
        // B) MEMPOOL TARGETED PATH (mempool trigger, decode failed but matched_pools known):
        //    - Targeted batch simulateRoute (eth_call with pending block state) for routes
        //      touching matched_pools only — the node's pending state includes the victim TX
        //    - Faster than full scan: only affected routes, not all 500
        //
        // C) BLOCK PATH (new block):
        //    - Batch simulateRoute via Multicall3 on current on-chain state
        //    - Evaluates all routes (standard pipeline)

        let eval_start = Instant::now();

        let opportunities = if let Some(ref br_reserves) = backrun_reserves {
            // PATH A: BACKRUN — off-chain eval with post-impact reserves
            let graph_data = state.graph.load();
            let pools_guard = state.pools.read();
            let base_fee_val = evm_client.get_base_fee();

            // Find routes that touch ANY of the victim's affected pools
            let affected_route_indices: HashSet<u32> = {
                let mut set = HashSet::new();
                for pidx in &backrun_affected_pools {
                    if let Some(routes) = graph_data.pool_to_routes.get(pidx) {
                        for &ridx in routes {
                            set.insert(ridx);
                        }
                    }
                }
                set
            };

            // Build reserves HashMap for evaluate_route (merge: backrun overrides + current state)
            let current_reserves = state.reserves.read();
            let mut eval_reserves: HashMap<u64, ReserveData> = current_reserves.clone();
            // Overlay post-impact reserves from backrun
            for (pidx, rd) in br_reserves.iter() {
                eval_reserves.insert(*pidx, rd.clone());
            }
            drop(current_reserves);

            let sonic_price = *state.sonic_price_usd.read();
            let price_cache = PriceCache::build(sonic_price, &eval_reserves, &*pools_guard);

            let min_profit_usd = config.executor.min_profit_usd;
            let phantom_cap = config.executor.phantom_profit_cap_usd;
            let feem_discount = config.executor.feem_gas_discount;
            let lst_cap = config.executor.lst_profit_cap_usd;

            let mut backrun_opps: Vec<EvalOpportunity> = Vec::new();

            for &ridx in &affected_route_indices {
                if let Some(route) = graph_data.routes.get(ridx as usize) {
                    // Skip LST routes
                    if route.tokens.iter().any(|t| state.staked_tokens.contains(t)) {
                        continue;
                    }

                    match evaluate_route(
                        route,
                        &*pools_guard,
                        &eval_reserves,
                        &price_cache,
                        sonic_price,
                        base_fee_val,
                        min_profit_usd,
                        phantom_cap,
                        feem_discount,
                        lst_cap,
                        &state.diag,
                    ) {
                        Ok(opp) => {
                            backrun_opps.push(opp);
                        }
                        Err(_reason) => {
                            // Not profitable on post-impact state — expected for most routes
                        }
                    }
                }
            }

            backrun_opps.sort_by(|a, b| b.profit_usd.cmp(&a.profit_usd));

            let offchain_ms = eval_start.elapsed().as_millis() as u64;

            // REAL SIM VALIDATION for backrun candidates
            let real_sim_start = Instant::now();
            let mut validated_backrun: Vec<EvalOpportunity> = Vec::new();

            let br_candidates: Vec<&EvalOpportunity> = backrun_opps
                .iter()
                .filter(|o| match state.route_loss_cooldown.get(&o.route) {
                    Some(entry) => block_num >= *entry.value(),
                    None => true,
                })
                .take(8)
                .collect();

            let deadline = {
                let now = std::time::SystemTime::now()
                    .duration_since(std::time::UNIX_EPOCH)
                    .unwrap_or_default()
                    .as_secs();
                U256::from(now + 60)
            };

            drop(pools_guard); // release read lock before async calls

            for opp in &br_candidates {
                let route_pool_addrs: HashSet<Address> = {
                    let pg = state.pool_list.read();
                    let mg = state.pool_map.read();
                    opp.steps
                        .iter()
                        .filter_map(|s| {
                            let pidx = s.pool_index.to::<u64>();
                            mg.get(&pidx).and_then(|&pos| pg.get(pos)).map(|p| p.pool)
                        })
                        .collect()
                };
                let ps = state.pool_list.read().clone();
                let rs = state.reserves.read().clone();
                let am = state.aave_flash_max.read().clone();
                let fr = crate::flash_source::determine_flash_source(
                    &evm_client,
                    opp.flash_token,
                    opp.flash_amount,
                    &route_pool_addrs,
                    &ps,
                    &rs,
                    &am,
                )
                .await;
                let (fs_u8, fs_pool, fs_fee) = match fr {
                    Some(src) => (
                        src.source as u8,
                        src.flash_pool.unwrap_or(Address::ZERO),
                        src.flash_fee_bps,
                    ),
                    None => continue,
                };
                let sp = crate::chain::simulation::SimulationParams {
                    flash_token: opp.flash_token,
                    flash_amount: opp.flash_amount,
                    steps: opp
                        .steps
                        .iter()
                        .map(|s| (s.pool_index, s.zero_for_one, U256::ZERO))
                        .collect(),
                    min_profit: U256::ZERO,
                    deadline,
                    flash_source: fs_u8,
                    flash_pool: fs_pool,
                    flash_fee_bps: fs_fee,
                };
                match crate::chain::simulation::simulate_execution(&evm_client, &sp).await {
                    Ok(r) if r.success && r.profit > U256::from(1000u64) => {
                        let mut v = (*opp).clone();
                        v.expected_profit = r.profit;
                        // Recalc USD from real profit
                        let bd = {
                            let p = state.pools.read();
                            let pidx = v
                                .steps
                                .first()
                                .map(|s| s.pool_index.to::<u64>())
                                .unwrap_or(0);
                            if let Some(pool) = p.get(&pidx) {
                                if pool.token0 == v.flash_token {
                                    pool.decimals0
                                } else if pool.token1 == v.flash_token {
                                    pool.decimals1
                                } else {
                                    18
                                }
                            } else {
                                18
                            }
                        };
                        let tp = price_cache.get(&v.flash_token).unwrap_or(sonic_price);
                        let div = crate::graph::amm_math::pow10_u256(bd);
                        if !div.is_zero() {
                            let pd = rust_decimal::Decimal::from_str_exact(&r.profit.to_string())
                                .unwrap_or(Decimal::ZERO);
                            let dd = rust_decimal::Decimal::from_str_exact(&div.to_string())
                                .unwrap_or(Decimal::ONE);
                            v.profit_usd = (pd / dd) * tp;
                        }
                        validated_backrun.push(v);
                    }
                    Ok(_) => {} // profit too low or sim failed — skip this cycle
                    Err(_) => {}
                }
            }

            validated_backrun.sort_by(|a, b| b.profit_usd.cmp(&a.profit_usd));
            let real_sim_ms = real_sim_start.elapsed().as_millis() as u64;

            if !validated_backrun.is_empty() || block_num % 50 == 0 {
                info!(
                    block = block_num,
                    affected_pools = backrun_affected_pools.len(),
                    offchain_candidates = backrun_opps.len(),
                    validated = validated_backrun.len(),
                    phantom_blocked = 0,
                    offchain_ms,
                    real_sim_ms,
                    pipeline = "backrun",
                    "Backrun: offchain eval → real sim"
                );
            }

            // onchain_eval per-route removed — opportunity broadcast handles frontend updates

            validated_backrun
        } else if is_mempool_trigger && !mempool_dirty_pools.is_empty() {
            // PATH B: MEMPOOL TARGETED — decode failed but we know which pools
            // the pending TX touches. Use targeted batch simulateRoute via
            // eth_call(pending) which sees the node's pending state including
            // the victim TX. Only simulate routes touching dirty pools.

            // Cap dirty pools to avoid full-graph scan disguised as mempool path.
            // When wS is involved, nearly ALL pools match. Limit to top 100 by
            // keeping only the first 100 — they're already in insertion order
            // which correlates with the actual affected pools from the trigger.
            if mempool_dirty_pools.len() > 100 {
                mempool_dirty_pools.truncate(100);
            }

            let graph_data = state.graph.load();
            let reserves_guard = state.reserves.read();
            let pools_guard = state.pools.read();

            // Find routes touching dirty pools
            let targeted_route_indices: HashSet<u32> = {
                let mut set = HashSet::new();
                for pidx in &mempool_dirty_pools {
                    if let Some(routes) = graph_data.pool_to_routes.get(pidx) {
                        for &ridx in routes {
                            set.insert(ridx);
                        }
                    }
                }
                set
            };

            if targeted_route_indices.is_empty() {
                debug!(
                    block = block_num,
                    dirty_pools = mempool_dirty_pools.len(),
                    "Mempool targeted: no routes touch dirty pools"
                );
                Vec::new()
            } else {
                // Build batch sim inputs for targeted routes only
                let mut batch_routes: Vec<(u32, Vec<(U256, bool)>, U256)> =
                    Vec::with_capacity(targeted_route_indices.len());

                for &ridx in &targeted_route_indices {
                    if let Some(route) = graph_data.routes.get(ridx as usize) {
                        // Skip LST
                        if route.tokens.iter().any(|t| state.staked_tokens.contains(t)) {
                            continue;
                        }
                        // Check liquidity
                        let mut all_have_liq = true;
                        for step in &route.steps {
                            if let Some(res) = reserves_guard.get(&step.pool_index) {
                                if let Some(pool) = pools_guard.get(&step.pool_index) {
                                    if !res.has_liquidity(pool.pool_type) {
                                        all_have_liq = false;
                                        break;
                                    }
                                } else {
                                    all_have_liq = false;
                                    break;
                                }
                            } else {
                                all_have_liq = false;
                                break;
                            }
                        }
                        if !all_have_liq {
                            continue;
                        }

                        let steps: Vec<(U256, bool)> = route
                            .steps
                            .iter()
                            .map(|s| (U256::from(s.pool_index), s.zero_for_one))
                            .collect();
                        let first_step = &route.steps[0];
                        let input_res =
                            if let Some(res) = reserves_guard.get(&first_step.pool_index) {
                                if first_step.zero_for_one {
                                    res.reserve0
                                } else {
                                    res.reserve1
                                }
                            } else {
                                continue;
                            };
                        if input_res.is_zero() {
                            continue;
                        }
                        // Test 3 flash amounts (1%, 10%, 30%) for better profit capture
                        for divisor in [100u64, 10, 3] {
                            let flash_amount = input_res / U256::from(divisor);
                            if !flash_amount.is_zero() {
                                batch_routes.push((ridx as u32, steps.clone(), flash_amount));
                            }
                        }
                        // OPT: Limit mempool batch to 30 routes (10 routes × 3 amounts)
                        if batch_routes.len() >= 30 {
                            break;
                        }
                    }
                }

                drop(reserves_guard);
                drop(pools_guard);

                let batch_refs: Vec<(&[(U256, bool)], U256)> = batch_routes
                    .iter()
                    .map(|(_, steps, amt)| (steps.as_slice(), *amt))
                    .collect();

                let sim_start = Instant::now();
                let mut confirmed_opps: Vec<EvalOpportunity> = Vec::new();

                // eth_call uses pending block state → sees victim TX effect
                // Tight 500ms timeout for mempool path — speed over completeness
                match evm_client
                    .batch_simulate_routes_with_timeout(&batch_refs, 500)
                    .await
                {
                    Ok(results) => {
                        let graph_data = state.graph.load();
                        for (i, maybe_out) in results.iter().enumerate() {
                            if i >= batch_routes.len() {
                                break;
                            }
                            let (route_idx, _, flash_amount) = &batch_routes[i];
                            if let Some(amount_out) = maybe_out {
                                let flash_fee =
                                    *flash_amount * U256::from(20u64) / U256::from(10000u64);
                                let profit_wei = amount_out
                                    .saturating_sub(*flash_amount)
                                    .saturating_sub(flash_fee);
                                if profit_wei > U256::from(1000u64) {
                                    if let Some(route) = graph_data.routes.get(*route_idx as usize)
                                    {
                                        confirmed_opps.push(EvalOpportunity {
                                            flash_token: route.base_token,
                                            flash_amount: *flash_amount,
                                            steps: route
                                                .steps
                                                .iter()
                                                .map(|s| SwapStepParam {
                                                    pool_index: U256::from(s.pool_index),
                                                    zero_for_one: s.zero_for_one,
                                                    amount_out_min: U256::ZERO,
                                                })
                                                .collect(),
                                            expected_profit: profit_wei,
                                            profit_usd: Decimal::ZERO,
                                            route: route.label.clone(),
                                            gas_estimate: 80_000
                                                + (route.steps.len() as u64) * 80_000,
                                            route_index: route.index,
                                            resolved_flash_source: None,
                                            resolved_flash_pool: None,
                                            resolved_flash_fee_bps: None,
                                            validated_sim_profit: None,
                                        });
                                    }
                                }
                            }
                        }
                    }
                    Err(e) => {
                        warn!(error = %e, "Mempool targeted batch simulate failed");
                    }
                }

                let batch_sim_ms = sim_start.elapsed().as_millis() as u64;

                // Calculate USD profit for batch candidates
                let sonic_price = *state.sonic_price_usd.read();
                let price_cache = {
                    let reserves = state.reserves.read();
                    let pools = state.pools.read();
                    PriceCache::build(sonic_price, &*reserves, &*pools)
                };
                for opp in &mut confirmed_opps {
                    let base_decimals = {
                        let pools = state.pools.read();
                        let first_pidx = opp
                            .steps
                            .first()
                            .map(|s| s.pool_index.to::<u64>())
                            .unwrap_or(0);
                        if let Some(pool) = pools.get(&first_pidx) {
                            if pool.token0 == opp.flash_token {
                                pool.decimals0
                            } else if pool.token1 == opp.flash_token {
                                pool.decimals1
                            } else {
                                18
                            }
                        } else {
                            18
                        }
                    };
                    let token_price = price_cache.get(&opp.flash_token).unwrap_or(sonic_price);
                    let divisor = crate::graph::amm_math::pow10_u256(base_decimals);
                    if !divisor.is_zero() {
                        let profit_dec =
                            rust_decimal::Decimal::from_str_exact(&opp.expected_profit.to_string())
                                .unwrap_or(Decimal::ZERO);
                        let divisor_dec =
                            rust_decimal::Decimal::from_str_exact(&divisor.to_string())
                                .unwrap_or(Decimal::ONE);
                        opp.profit_usd = (profit_dec / divisor_dec) * token_price;
                    }
                }
                confirmed_opps.sort_by(|a, b| b.profit_usd.cmp(&a.profit_usd));

                // REAL SIM VALIDATION (same as block pipeline)
                let real_sim_start = Instant::now();
                let mut validated_opps: Vec<EvalOpportunity> = Vec::new();
                let max_real = 8.min(confirmed_opps.len());

                let mp_candidates: Vec<&EvalOpportunity> = confirmed_opps
                    .iter()
                    .filter(|o| match state.route_loss_cooldown.get(&o.route) {
                        Some(entry) => block_num >= *entry.value(),
                        None => true,
                    })
                    .take(max_real)
                    .collect();

                let deadline = {
                    let now = std::time::SystemTime::now()
                        .duration_since(std::time::UNIX_EPOCH)
                        .unwrap_or_default()
                        .as_secs();
                    U256::from(now + 60)
                };

                for opp in &mp_candidates {
                    let route_pool_addrs: HashSet<Address> = {
                        let pools_guard = state.pool_list.read();
                        let map_guard = state.pool_map.read();
                        opp.steps
                            .iter()
                            .filter_map(|s| {
                                let pidx = s.pool_index.to::<u64>();
                                map_guard
                                    .get(&pidx)
                                    .and_then(|&pos| pools_guard.get(pos))
                                    .map(|p| p.pool)
                            })
                            .collect()
                    };
                    let pools_snap = state.pool_list.read().clone();
                    let reserves_snap = state.reserves.read().clone();
                    let aave_max = state.aave_flash_max.read().clone();

                    let flash_result = crate::flash_source::determine_flash_source(
                        &evm_client,
                        opp.flash_token,
                        opp.flash_amount,
                        &route_pool_addrs,
                        &pools_snap,
                        &reserves_snap,
                        &aave_max,
                    )
                    .await;

                    let (fs_u8, fs_pool, fs_fee) = match flash_result {
                        Some(src) => (
                            src.source as u8,
                            src.flash_pool.unwrap_or(Address::ZERO),
                            src.flash_fee_bps,
                        ),
                        None => continue,
                    };

                    let sim_params = crate::chain::simulation::SimulationParams {
                        flash_token: opp.flash_token,
                        flash_amount: opp.flash_amount,
                        steps: opp
                            .steps
                            .iter()
                            .map(|s| (s.pool_index, s.zero_for_one, U256::ZERO))
                            .collect(),
                        min_profit: U256::ZERO,
                        deadline,
                        flash_source: fs_u8,
                        flash_pool: fs_pool,
                        flash_fee_bps: fs_fee,
                    };

                    match crate::chain::simulation::simulate_execution(&evm_client, &sim_params)
                        .await
                    {
                        Ok(r) if r.success && r.profit > U256::from(1000u64) => {
                            let mut v = (*opp).clone();
                            let base_decimals = {
                                let pools = state.pools.read();
                                let pidx = v
                                    .steps
                                    .first()
                                    .map(|s| s.pool_index.to::<u64>())
                                    .unwrap_or(0);
                                if let Some(pool) = pools.get(&pidx) {
                                    if pool.token0 == v.flash_token {
                                        pool.decimals0
                                    } else if pool.token1 == v.flash_token {
                                        pool.decimals1
                                    } else {
                                        18
                                    }
                                } else {
                                    18
                                }
                            };
                            let tp = price_cache.get(&v.flash_token).unwrap_or(sonic_price);
                            let div = crate::graph::amm_math::pow10_u256(base_decimals);
                            if !div.is_zero() {
                                let pd =
                                    rust_decimal::Decimal::from_str_exact(&r.profit.to_string())
                                        .unwrap_or(Decimal::ZERO);
                                let dd = rust_decimal::Decimal::from_str_exact(&div.to_string())
                                    .unwrap_or(Decimal::ONE);
                                v.profit_usd = (pd / dd) * tp;
                            }
                            v.expected_profit = r.profit;
                            // Pre-resolve so executor skips re-sim
                            v.resolved_flash_source = Some(fs_u8);
                            v.resolved_flash_pool = Some(fs_pool);
                            v.resolved_flash_fee_bps = Some(fs_fee);
                            v.validated_sim_profit = Some(r.profit);
                            validated_opps.push(v);
                        }
                        Ok(_) => {}
                        Err(_) => {}
                    }
                }

                validated_opps.sort_by(|a, b| b.profit_usd.cmp(&a.profit_usd));
                let real_sim_ms = real_sim_start.elapsed().as_millis() as u64;

                if !validated_opps.is_empty() || block_num % 50 == 0 {
                    info!(
                        block = block_num,
                        dirty_pools = mempool_dirty_pools.len(),
                        targeted_routes = targeted_route_indices.len(),
                        batch_sim = confirmed_opps.len(),
                        validated = validated_opps.len(),
                        phantom_blocked = 0,
                        batch_sim_ms,
                        real_sim_ms,
                        pipeline = "mempool_targeted",
                        "Mempool targeted: batch → real sim"
                    );
                }

                validated_opps
            }
        } else {
            // PATH C: BLOCK — dirty-only targeted scan (optimized from full scan)
            // Instead of scanning ALL 500K routes, scan only routes touching
            // pools that changed in this block. Falls back to full scan every
            // 10 blocks to catch any missed updates.
            let graph_data = state.graph.load();
            let reserves_guard = state.reserves.read();
            let pools_guard = state.pools.read();

            // Collect dirty pool indices from event-driven updates
            let block_dirty: Vec<u64> = state.event_dirty_pools.iter().map(|r| *r.key()).collect();
            for idx in &block_dirty {
                state.event_dirty_pools.remove(idx);
            }

            // Determine route indices to evaluate
            // Full scan reduced from every 10 blocks to every 100 — it never finds
            // opportunities (batch_sim=0 always) and wastes CPU scanning 500K routes.
            // Dirty-pool scan is the real money-maker.
            let targeted_indices: Vec<u32> = if block_dirty.is_empty() && block_num % 100 != 0 {
                // No dirty pools and not a full-scan block → skip heavy eval
                Vec::new()
            } else if !block_dirty.is_empty() && block_num % 100 != 0 {
                // Dirty-only: scan routes touching changed pools
                let mut route_set = std::collections::HashSet::with_capacity(5000);
                for &pidx in &block_dirty {
                    if let Some(routes) = graph_data.pool_to_routes.get(&pidx) {
                        for &ridx in routes {
                            route_set.insert(ridx);
                        }
                    }
                }
                route_set.into_iter().collect()
            } else {
                // Full scan every 100th block (safety net only)
                (0..graph_data.routes.len() as u32).collect()
            };

            // Quick filter: collect routes where ALL pools have liquidity
            let mut candidates: Vec<(u32, U256)> = Vec::with_capacity(2000);

            for &ridx in &targeted_indices {
                let route = match graph_data.routes.get(ridx as usize) {
                    Some(r) => r,
                    None => continue,
                };
                // Skip LST routes
                if route.tokens.iter().any(|t| state.staked_tokens.contains(t)) {
                    continue;
                }

                let mut all_have_liq = true;
                let mut min_reserve = U256::MAX;
                for step in &route.steps {
                    if let Some(res) = reserves_guard.get(&step.pool_index) {
                        if let Some(pool) = pools_guard.get(&step.pool_index) {
                            if !res.has_liquidity(pool.pool_type) {
                                all_have_liq = false;
                                break;
                            }
                            let r = if step.zero_for_one {
                                res.reserve0
                            } else {
                                res.reserve1
                            };
                            if r < min_reserve {
                                min_reserve = r;
                            }
                        } else {
                            all_have_liq = false;
                            break;
                        }
                    } else {
                        all_have_liq = false;
                        break;
                    }
                }

                if all_have_liq {
                    candidates.push((route.index, min_reserve));
                }
            }

            candidates.sort_by(|a, b| b.1.cmp(&a.1));

            // Limit batch: top 30 by liquidity for dirty scans, top 50 for full scans
            let max_batch = if block_num % 100 == 0 { 50 } else { 30 }.min(candidates.len());
            let top_candidates = &candidates[..max_batch];

            let mut batch_routes: Vec<(u32, Vec<(U256, bool)>, U256)> =
                Vec::with_capacity(max_batch * 3);

            for &(route_idx, _) in top_candidates {
                if let Some(route) = graph_data.routes.get(route_idx as usize) {
                    let steps: Vec<(U256, bool)> = route
                        .steps
                        .iter()
                        .map(|s| (U256::from(s.pool_index), s.zero_for_one))
                        .collect();

                    let first_step = &route.steps[0];
                    let input_res = if let Some(res) = reserves_guard.get(&first_step.pool_index) {
                        if first_step.zero_for_one {
                            res.reserve0
                        } else {
                            res.reserve1
                        }
                    } else {
                        continue;
                    };
                    if input_res.is_zero() {
                        continue;
                    }

                    // OPT: Test 3 flash amounts per route (1%, 10%, 30% of reserve)
                    // to approximate ternary search optimal. AMM profit curve peaks
                    // at 5-30% of reserve for typical imbalances.
                    for divisor in [100u64, 10, 3] {
                        let flash_amount = input_res / U256::from(divisor);
                        if !flash_amount.is_zero() {
                            batch_routes.push((route_idx, steps.clone(), flash_amount));
                        }
                    }
                }
            }

            drop(reserves_guard);
            drop(pools_guard);

            let filter_ms = eval_start.elapsed().as_millis() as u64;

            let batch_refs: Vec<(&[(U256, bool)], U256)> = batch_routes
                .iter()
                .map(|(_, steps, amt)| (steps.as_slice(), *amt))
                .collect();

            let sim_start = Instant::now();
            let mut confirmed_opps: Vec<EvalOpportunity> = Vec::new();

            match evm_client.batch_simulate_routes(&batch_refs).await {
                Ok(results) => {
                    let graph_data = state.graph.load();
                    for (i, maybe_out) in results.iter().enumerate() {
                        if i >= batch_routes.len() {
                            break;
                        }
                        let (route_idx, _, flash_amount) = &batch_routes[i];

                        if let Some(amount_out) = maybe_out {
                            let flash_fee =
                                *flash_amount * U256::from(20u64) / U256::from(10000u64);
                            let profit_wei = amount_out
                                .saturating_sub(*flash_amount)
                                .saturating_sub(flash_fee);

                            if profit_wei > U256::from(1000u64) {
                                if let Some(route) = graph_data.routes.get(*route_idx as usize) {
                                    confirmed_opps.push(EvalOpportunity {
                                        flash_token: route.base_token,
                                        flash_amount: *flash_amount,
                                        steps: route
                                            .steps
                                            .iter()
                                            .map(|s| SwapStepParam {
                                                pool_index: U256::from(s.pool_index),
                                                zero_for_one: s.zero_for_one,
                                                amount_out_min: U256::ZERO,
                                            })
                                            .collect(),
                                        expected_profit: profit_wei,
                                        profit_usd: Decimal::ZERO,
                                        route: route.label.clone(),
                                        gas_estimate: 80_000 + (route.steps.len() as u64) * 80_000,
                                        route_index: route.index,
                                        resolved_flash_source: None,
                                        resolved_flash_pool: None,
                                        resolved_flash_fee_bps: None,
                                        validated_sim_profit: None,
                                    });
                                }
                            }
                        }
                    }
                }
                Err(e) => {
                    warn!(error = %e, "Batch simulate failed");
                }
            }

            let batch_sim_ms = sim_start.elapsed().as_millis() as u64;

            // Calculate USD profit for batch sim candidates
            let sonic_price = *state.sonic_price_usd.read();
            let price_cache = {
                let reserves = state.reserves.read();
                let pools = state.pools.read();
                PriceCache::build(sonic_price, &*reserves, &*pools)
            };

            for opp in &mut confirmed_opps {
                let base_decimals = {
                    let pools = state.pools.read();
                    let first_pidx = opp
                        .steps
                        .first()
                        .map(|s| s.pool_index.to::<u64>())
                        .unwrap_or(0);
                    if let Some(pool) = pools.get(&first_pidx) {
                        if pool.token0 == opp.flash_token {
                            pool.decimals0
                        } else if pool.token1 == opp.flash_token {
                            pool.decimals1
                        } else {
                            18
                        }
                    } else {
                        18
                    }
                };
                let token_price = price_cache.get(&opp.flash_token).unwrap_or(sonic_price);
                let divisor = crate::graph::amm_math::pow10_u256(base_decimals);
                if !divisor.is_zero() {
                    let profit_dec =
                        rust_decimal::Decimal::from_str_exact(&opp.expected_profit.to_string())
                            .unwrap_or(Decimal::ZERO);
                    let divisor_dec = rust_decimal::Decimal::from_str_exact(&divisor.to_string())
                        .unwrap_or(Decimal::ONE);
                    opp.profit_usd = (profit_dec / divisor_dec) * token_price;
                }
            }

            confirmed_opps.sort_by(|a, b| b.profit_usd.cmp(&a.profit_usd));

            // INSTITUTIONAL: Real sim validation (executeWithoutCheck eth_call)
            // batch simulateRoute is a rough screen. It doesn't account for
            // flash loan mechanics, so many "profitable" routes are phantom.
            // Only routes that pass executeWithoutCheck are real opportunities.
            let real_sim_start = Instant::now();
            let mut validated_opps: Vec<EvalOpportunity> = Vec::new();
            let max_real_sim = 10.min(confirmed_opps.len());

            // Filter out routes already known to fail real sim
            let candidates_for_real_sim: Vec<&EvalOpportunity> = confirmed_opps
                .iter()
                .filter(|o| match state.route_loss_cooldown.get(&o.route) {
                    Some(entry) => block_num >= *entry.value(),
                    None => true,
                })
                .take(max_real_sim)
                .collect();

            let deadline = {
                let now = std::time::SystemTime::now()
                    .duration_since(std::time::UNIX_EPOCH)
                    .unwrap_or_default()
                    .as_secs();
                U256::from(now + 60)
            };

            for opp in &candidates_for_real_sim {
                // Determine flash source (BEETS primary, Aave fallback)
                let route_pool_addrs: HashSet<Address> = {
                    let pools_guard = state.pool_list.read();
                    let map_guard = state.pool_map.read();
                    opp.steps
                        .iter()
                        .filter_map(|s| {
                            let pidx = s.pool_index.to::<u64>();
                            map_guard
                                .get(&pidx)
                                .and_then(|&pos| pools_guard.get(pos))
                                .map(|p| p.pool)
                        })
                        .collect()
                };

                let pools_snap = state.pool_list.read().clone();
                let reserves_snap = state.reserves.read().clone();
                let aave_max = state.aave_flash_max.read().clone();

                let flash_result = crate::flash_source::determine_flash_source(
                    &evm_client,
                    opp.flash_token,
                    opp.flash_amount,
                    &route_pool_addrs,
                    &pools_snap,
                    &reserves_snap,
                    &aave_max,
                )
                .await;

                let (flash_source_u8, flash_pool, flash_fee_bps) = match flash_result {
                    Some(src) => (
                        src.source as u8,
                        src.flash_pool.unwrap_or(Address::ZERO),
                        src.flash_fee_bps,
                    ),
                    None => {
                        // No flash source available → can't execute → skip
                        debug!(route = %opp.route, "No flash source for real sim, skipping");
                        continue;
                    }
                };

                let sim_params = crate::chain::simulation::SimulationParams {
                    flash_token: opp.flash_token,
                    flash_amount: opp.flash_amount,
                    steps: opp
                        .steps
                        .iter()
                        .map(|s| (s.pool_index, s.zero_for_one, U256::ZERO))
                        .collect(),
                    min_profit: U256::ZERO,
                    deadline,
                    flash_source: flash_source_u8,
                    flash_pool,
                    flash_fee_bps,
                };

                match crate::chain::simulation::simulate_execution(&evm_client, &sim_params).await {
                    Ok(r) if r.success && r.profit > U256::from(1000u64) => {
                        // REAL SIM PASSED — this is a genuine opportunity
                        let mut validated = (*opp).clone();
                        // Recalculate profit_usd from real sim profit
                        let base_decimals = {
                            let pools = state.pools.read();
                            let first_pidx = validated
                                .steps
                                .first()
                                .map(|s| s.pool_index.to::<u64>())
                                .unwrap_or(0);
                            if let Some(pool) = pools.get(&first_pidx) {
                                if pool.token0 == validated.flash_token {
                                    pool.decimals0
                                } else if pool.token1 == validated.flash_token {
                                    pool.decimals1
                                } else {
                                    18
                                }
                            } else {
                                18
                            }
                        };
                        let token_price = price_cache
                            .get(&validated.flash_token)
                            .unwrap_or(sonic_price);
                        let divisor = crate::graph::amm_math::pow10_u256(base_decimals);
                        if !divisor.is_zero() {
                            let profit_dec =
                                rust_decimal::Decimal::from_str_exact(&r.profit.to_string())
                                    .unwrap_or(Decimal::ZERO);
                            let divisor_dec =
                                rust_decimal::Decimal::from_str_exact(&divisor.to_string())
                                    .unwrap_or(Decimal::ONE);
                            validated.profit_usd = (profit_dec / divisor_dec) * token_price;
                        }
                        validated.expected_profit = r.profit;
                        // Pre-resolve flash source + sim profit so executor skips re-sim
                        validated.resolved_flash_source = Some(flash_source_u8);
                        validated.resolved_flash_pool = Some(flash_pool);
                        validated.resolved_flash_fee_bps = Some(flash_fee_bps);
                        validated.validated_sim_profit = Some(r.profit);

                        debug!(
                            route = %validated.route,
                            sim_profit = %r.profit,
                            profit_usd = %validated.profit_usd,
                            "REAL SIM PASS (pre-resolved for fast exec)"
                        );
                        validated_opps.push(validated);
                    }
                    Ok(r) => {
                        // Real sim FAILED — phantom route, add to cooldown
                        let reason = r
                            .revert_reason
                            .as_ref()
                            .map(|rr| format!("{}", rr))
                            .unwrap_or_else(|| "dust_profit".to_string());
                        debug!(
                            route = %opp.route,
                            reason = %reason,
                            cooldown_blocks = 600,
                            "REAL SIM FAIL → phantom blocked"
                        );
                    }
                    Err(e) => {
                        debug!(route = %opp.route, error = %e, "Real sim error");
                    }
                }
            }

            validated_opps.sort_by(|a, b| b.profit_usd.cmp(&a.profit_usd));

            let real_sim_ms = real_sim_start.elapsed().as_millis() as u64;

            if block_num % 20 == 0 || !validated_opps.is_empty() {
                let pipe_type = if block_num % 100 == 0 {
                    "block_full"
                } else if block_dirty.is_empty() {
                    "block_skip"
                } else {
                    "block_dirty"
                };
                info!(
                    block = block_num,
                    routes_scanned = targeted_indices.len(),
                    dirty_pools = block_dirty.len(),
                    quick_filter = candidates.len(),
                    batch_sim = confirmed_opps.len(),
                    real_sim_candidates = candidates_for_real_sim.len(),
                    validated = validated_opps.len(),
                    phantom_blocked = 0,
                    batch_sim_ms,
                    real_sim_ms,
                    pipeline = pipe_type,
                    "Pipeline: batch screen → real sim validation"
                );
            }

            // Per-route onchain_eval removed — opportunity broadcast handles all frontend updates

            validated_opps
        };

        let eval_duration = eval_start.elapsed();
        state
            .last_route_eval_ms
            .store(eval_duration.as_millis() as u64, Ordering::Relaxed);

        // opportunities already sorted by profit_usd, LST filtered, on-chain confirmed
        let sorted_opps = opportunities;

        // Step 11b: Broadcast onchain_eval message (matches AVAX format)
        {
            let routes_total = state.graph.route_count();
            let profitable = sorted_opps.len();
            let best_profit_usd = sorted_opps
                .first()
                .map(|o| o.profit_usd.to_string())
                .unwrap_or_else(|| "0".to_string());
            let best_route_str = sorted_opps
                .first()
                .map(|o| o.route.clone())
                .unwrap_or_default();
            let eval_ms = eval_duration.as_millis() as u64;
            let missing_pool = state.diag.missing_pool.load(Ordering::Relaxed);
            let inactive = state.diag.inactive.load(Ordering::Relaxed);
            let dead_reserves = state.diag.dead_reserves.load(Ordering::Relaxed);
            let quick_check = state.diag.quick_check.load(Ordering::Relaxed);
            let ternary = state.diag.ternary.load(Ordering::Relaxed);
            let passed = state.diag.passed.load(Ordering::Relaxed);

            // Send onchain_eval via opp_tx (not monitor_tx — that's for execution_monitor only).
            // api/mod.rs wraps as {"type":"onchain_eval","data":<this>,"time":"..."}
            let eval_data = serde_json::json!({
                "chain": "sonic",
                "block": block_num,
                "routes_evaluated": routes_total,
                "profitable": profitable,
                "best_profit_usd": best_profit_usd,
                "best_route": best_route_str,
                "eval_duration_ms": eval_ms,
                "diag": {
                    "missing_pool": missing_pool,
                    "inactive": inactive,
                    "dead_reserves": dead_reserves,
                    "quick_check": quick_check,
                    "ternary": ternary,
                    "passed": passed,
                },
            });
            if let Ok(eval_json) = serde_json::to_string(&eval_data) {
                // Use a tagged format so api can distinguish from opportunity
                let tagged = format!(r#"{{"__type":"onchain_eval","__data":{}}}"#, eval_json);
                let _ = opp_tx.send(tagged);
            }
        }

        // Log diagnostic counters every cycle (INFO level for visibility)
        {
            let missing_pool = state.diag.missing_pool.load(Ordering::Relaxed);
            let dead_reserves = state.diag.dead_reserves.load(Ordering::Relaxed);
            let quick_check = state.diag.quick_check.load(Ordering::Relaxed);
            let ternary = state.diag.ternary.load(Ordering::Relaxed);
            let ternary_zero = state.diag.ternary_zero.load(Ordering::Relaxed);
            let min_profit = state.diag.min_profit.load(Ordering::Relaxed);
            let passed = state.diag.passed.load(Ordering::Relaxed);
            let dup_pool = state.diag.dup_pool.load(Ordering::Relaxed);
            let dust_liq = state.diag.dust_liq.load(Ordering::Relaxed);

            // Log every 50 blocks to avoid spam
            if block_num % 50 == 0 {
                info!(
                    block = block_num,
                    routes_total = state.graph.route_count(),
                    missing_pool,
                    dead_reserves,
                    quick_check,
                    ternary,
                    ternary_zero,
                    min_profit,
                    dust_liq,
                    dup_pool,
                    passed,
                    opps = sorted_opps.len(),
                    sonic_price = %(*state.sonic_price_usd.read()),
                    "DIAG cycle"
                );
            }
        }

        if !sorted_opps.is_empty() {
            state
                .total_opps_found
                .fetch_add(sorted_opps.len() as u64, Ordering::Relaxed);

            let pipeline_name = if backrun_reserves.is_some() {
                "backrun"
            } else if is_mempool_trigger {
                "mempool_targeted"
            } else {
                "block"
            };

            // Log top 3 non-LST opportunities periodically
            if block_num % 50 == 0 {
                for (i, opp) in sorted_opps
                    .iter()
                    .filter(|o| !o.route.contains("stS") && !o.route.contains("wOS"))
                    .take(3)
                    .enumerate()
                {
                    info!(rank = i + 1, route = %opp.route, profit_usd = %opp.profit_usd,
                        flash_amount = %opp.flash_amount, "TOP validated opp");
                }
            }

            // INSTITUTIONAL BROADCAST: per-route dedup
            // Each validated route broadcasts ONCE. Re-broadcasts only when:
            // - profit changed >5% from last broadcast for that route, OR
            // - >30 seconds elapsed since last broadcast for that route
            // This eliminates spam while keeping frontend updated on changes.
            let mut broadcast_count = 0u32;
            let flash_source_name = if backrun_reserves.is_some() {
                "backrun"
            } else {
                "validated"
            };

            for opp in sorted_opps.iter().take(10) {
                // Skip LST
                if opp.route.contains("stS") || opp.route.contains("wOS") {
                    continue;
                }

                // Per-route dedup check
                let should_broadcast = match route_broadcast_tracker.get(&opp.route) {
                    Some(&(last_profit, last_time)) => {
                        // Profit changed >5%?
                        let profit_changed = if last_profit.is_zero() {
                            !opp.expected_profit.is_zero()
                        } else {
                            let diff = if opp.expected_profit > last_profit {
                                opp.expected_profit - last_profit
                            } else {
                                last_profit - opp.expected_profit
                            };
                            // diff / last_profit > 0.05 → diff * 20 > last_profit
                            diff * U256::from(20u64) > last_profit
                        };
                        // Or 30s elapsed?
                        profit_changed || last_time.elapsed() > Duration::from_secs(30)
                    }
                    None => true, // First time seeing this route
                };

                if !should_broadcast {
                    continue;
                }

                // Update tracker
                route_broadcast_tracker
                    .insert(opp.route.clone(), (opp.expected_profit, Instant::now()));

                // Push to recent_events (for execution_monitor WS)
                crate::state::push_event(
                    &state,
                    serde_json::json!({
                        "time": chrono::Utc::now().to_rfc3339(),
                        "type": "opportunity",
                        "chain": "sonic",
                        "route": opp.route,
                        "profit_usd": opp.profit_usd.to_string(),
                        "block_num": block_num,
                        "opp_count": sorted_opps.len(),
                        "pipeline": pipeline_name,
                    }),
                );

                // Broadcast opportunity WS message
                let opp_id = uuid::Uuid::new_v4().to_string();
                if let Ok(opp_json) = serde_json::to_string(&serde_json::json!({
                    "id": opp_id,
                    "chain": "sonic",
                    "type": "flash_arb",
                    "route": opp.route,
                    "profit_usd": opp.profit_usd.to_string(),
                    "gas_cost_usd": "0",
                    "net_profit_usd": opp.profit_usd.to_string(),
                    "flash_token": format!("{:?}", opp.flash_token),
                    "flash_amount": opp.flash_amount.to_string(),
                    "flash_source": flash_source_name,
                    "gas_estimate": opp.gas_estimate,
                    "block_number": block_num,
                    "pipeline": pipeline_name,
                    "path": opp.route,
                    "estimatedProfitUsd": opp.profit_usd.to_string(),
                    "netProfitUsd": opp.profit_usd.to_string(),
                    "flashAmount": opp.flash_amount.to_string(),
                    "flashSource": flash_source_name,
                    "gasEstimate": opp.gas_estimate,
                    "timestamp": chrono::Utc::now().to_rfc3339(),
                })) {
                    *state.last_opp_json.write() = Some(opp_json.clone());
                    let _ = opp_tx.send(opp_json);
                }

                broadcast_count += 1;
            }

            if broadcast_count > 0 || block_num % 50 == 0 {
                info!(
                    block = block_num,
                    validated = sorted_opps.len(),
                    broadcast = broadcast_count,
                    pipeline = pipeline_name,
                    eval_ms = eval_duration.as_millis() as u64,
                    "Cycle complete"
                );
            }

            // Step 12: Execute best opportunity
            // Iterate top candidates (up to 20) — skip phantom/blacklisted, try next.
            // CRITICAL: Deduplicate by pool set — don't send multiple TXs that use the same
            // pools, because the first TX changes reserves and all subsequent ones will revert.
            // On Sonic DAG we CAN send multiple TXs, but only if they use DIFFERENT pools.

            // FAST PATH: batch sim already confirmed → skip executor probes, send TX directly.
            // Batch simulation used simulateRoute (view) which confirmed amountOut > flashAmount.
            // Now: flash source → 1 quick sim (executeWithoutCheck) → TX send.
            // Target: <100ms from batch sim result to TX submission.
            // Circuit breaker recovery: check if pause has expired and re-enable execution
            if !state.is_active.load(Ordering::Relaxed) {
                if let Some(until) = *state.circuit_breaker_until.read() {
                    if std::time::Instant::now() >= until {
                        state.is_active.store(true, Ordering::Relaxed);
                        state.consecutive_reverts.store(0, Ordering::Relaxed);
                        *state.circuit_breaker_until.write() = None;
                        info!("Circuit breaker released — resuming execution");
                    }
                }
            }

            if evm_client.has_signer() && state.is_active.load(Ordering::Relaxed) {
                // STRICT: max 2 TXs per block cycle to avoid spam reverts
                let max_candidates = 20.min(sorted_opps.len());
                let max_txs_per_cycle = 1u32;
                let mut txs_sent_this_cycle = 0u32;
                let mut used_pools: HashSet<u64> = HashSet::new();

                for candidate_opp in sorted_opps.iter().take(max_candidates) {
                    if txs_sent_this_cycle >= max_txs_per_cycle {
                        info!(route = %candidate_opp.route, "EXEC-FILTER: max_txs_per_cycle reached");
                        break;
                    }

                    // Skip LST routes
                    if candidate_opp.route.contains("stS") || candidate_opp.route.contains("wOS") {
                        info!(route = %candidate_opp.route, "EXEC-FILTER: LST route skipped");
                        continue;
                    }

                    // Route-level cooldown — don't repeat same route within N blocks
                    if route_cooldown
                        .get(&candidate_opp.route)
                        .map(|&until| block_num < until)
                        .unwrap_or(false)
                    {
                        info!(route = %candidate_opp.route, "EXEC-FILTER: route_cooldown active");
                        continue;
                    }

                    // Loss cooldown — route lost money on-chain, skip until cooldown expires
                    if let Some(entry) = state.route_loss_cooldown.get(&candidate_opp.route) {
                        if block_num < *entry.value() {
                            info!(route = %candidate_opp.route, "EXEC-FILTER: loss_cooldown active");
                            continue;
                        }
                    }

                    // Phantom detection: if same route has same expected_profit for 3+ cycles, skip.
                    // Skip this check for pre-resolved opps — they already passed executeWithoutCheck
                    // which is the definitive test. Phantom detection is only for batch_sim estimates.
                    if candidate_opp.validated_sim_profit.is_none() {
                        let entry = last_sim_profits
                            .entry(candidate_opp.route.clone())
                            .or_insert((U256::ZERO, 0));
                        if entry.0 == candidate_opp.expected_profit
                            && candidate_opp.expected_profit > U256::ZERO
                        {
                            entry.1 += 1;
                            if entry.1 >= 3 {
                                debug!(route = %candidate_opp.route, count = entry.1, "EXEC-FILTER: phantom profit (same profit 3x)");
                                route_cooldown.insert(candidate_opp.route.clone(), block_num + 600);
                                continue;
                            }
                        } else {
                            *entry = (candidate_opp.expected_profit, 1);
                        }
                    }

                    // Deduplicate by pool set — don't use same pool twice in one cycle
                    let opp_pools: Vec<u64> = candidate_opp
                        .steps
                        .iter()
                        .map(|s| s.pool_index.to::<u64>())
                        .collect();
                    if opp_pools.iter().any(|p| used_pools.contains(p)) {
                        info!(route = %candidate_opp.route, "EXEC-FILTER: pool already used this cycle");
                        continue;
                    }

                    // Global pool cooldown — skip pools used in recent TXs
                    if opp_pools.iter().any(|p| {
                        pool_cooldown
                            .get(p)
                            .map(|&until| block_num < until)
                            .unwrap_or(false)
                    }) {
                        continue;
                    }

                    for &p in &opp_pools {
                        used_pools.insert(p);
                    }

                    // Fast execute: flash source + real sim + TX send
                    execute_opportunity(
                        candidate_opp,
                        block_num,
                        &cycle_start,
                        &evm_client,
                        &state,
                        &config,
                        &clickhouse,
                        &redis,
                        &trade_tx,
                        &opp_tx,
                        sim_before_send,
                        circuit_breaker_fails,
                        circuit_breaker_pause,
                        backrun_gas,
                        is_mempool_trigger,
                    )
                    .await;
                    txs_sent_this_cycle += 1;

                    // Add pool cooldown — prevent reusing these pools for N blocks
                    for &p in &opp_pools {
                        pool_cooldown.insert(p, block_num + pool_cooldown_blocks);
                    }
                    // Add route cooldown — don't repeat same route for N blocks
                    route_cooldown.insert(
                        candidate_opp.route.clone(),
                        block_num + route_cooldown_blocks,
                    );
                }
            }
        } else {
            debug!(
                block = block_num,
                eval_ms = eval_duration.as_millis() as u64,
                pipeline = if backrun_reserves.is_some() {
                    "backrun"
                } else if is_mempool_trigger {
                    "mempool"
                } else {
                    "block"
                },
                "No opportunities found"
            );
        }

        // Step 14-15: Update stats, log cycle timing

        let cycle_duration = cycle_start.elapsed();
        state
            .last_scan_duration_ms
            .store(cycle_duration.as_millis() as u64, Ordering::Relaxed);

        debug!(
            block = block_num,
            cycle_ms = cycle_duration.as_millis() as u64,
            opps = sorted_opps.len(),
            passed = state.diag.passed.load(Ordering::Relaxed),
            pipeline = if backrun_reserves.is_some() {
                "backrun"
            } else if is_mempool_trigger {
                "mempool"
            } else {
                "block"
            },
            "Cycle complete"
        );

        // Periodic cleanup (every 100 blocks)
        if block_num % 100 == 0 {
            state.blacklist.cleanup(block_num);
            if last_sim_profits.len() > 500 {
                last_sim_profits.clear();
            }
            // Expire stale route broadcast entries (>2 min old)
            route_broadcast_tracker.retain(|_, (_, t)| t.elapsed() < Duration::from_secs(120));
        }
    }

    // Graceful Shutdown

    info!("Shutting down...");
    cancel.cancel();

    // Allow background tasks a moment to flush
    tokio::time::sleep(Duration::from_secs(2)).await;

    let total_scans = state.total_scans.load(Ordering::Relaxed);
    let total_opps = state.total_opps_found.load(Ordering::Relaxed);
    let total_exec = state.total_executed.load(Ordering::Relaxed);
    let total_reverts_final = state.total_reverts.load(Ordering::Relaxed);
    let total_profit = state.total_profit_usd.read().clone();

    info!(
        total_scans = total_scans,
        total_opps = total_opps,
        total_executed = total_exec,
        total_reverts = total_reverts_final,
        total_profit_usd = %total_profit,
        "Final stats — NeuroArb Sonic shutdown complete"
    );

    Ok(())
}

//  HELPER FUNCTIONS

/// Parse --config CLI arg, defaulting to config.yaml in the project directory.
fn parse_config_path() -> String {
    let args: Vec<String> = std::env::args().collect();
    for i in 0..args.len() {
        if args[i] == "--config" {
            if let Some(path) = args.get(i + 1) {
                return path.clone();
            }
        }
    }
    "config.yaml".to_string()
}

/// Background scan cycle wrapper with AtomicU64 counters.
async fn run_scan_cycle_bg(
    block_num: u64,
    is_mempool_trigger: bool,
    mempool_dirty_pools: &[u64],
    evm_client: &Arc<EvmClient>,
    event_processor: &Arc<EventProcessor>,
    state: &Arc<SharedState>,
    full_scan_interval: u64,
    last_full_scan_block: &Arc<AtomicU64>,
    graph_rebuild_interval: u64,
    last_graph_rebuild_block: &Arc<AtomicU64>,
    min_pool_liquidity_usd: Decimal,
) -> Result<()> {
    let mut lfs = last_full_scan_block.load(Ordering::Relaxed);
    let mut lgr = last_graph_rebuild_block.load(Ordering::Relaxed);
    let result = run_scan_cycle(
        block_num,
        is_mempool_trigger,
        mempool_dirty_pools,
        evm_client,
        event_processor,
        state,
        full_scan_interval,
        &mut lfs,
        graph_rebuild_interval,
        &mut lgr,
        min_pool_liquidity_usd,
    )
    .await;
    last_full_scan_block.store(lfs, Ordering::Relaxed);
    last_graph_rebuild_block.store(lgr, Ordering::Relaxed);
    result
}

/// Run a single scan cycle: fetch events, scan reserves, update state.
async fn run_scan_cycle(
    block_num: u64,
    is_mempool_trigger: bool,
    mempool_dirty_pools: &[u64],
    evm_client: &Arc<EvmClient>,
    event_processor: &Arc<EventProcessor>,
    state: &Arc<SharedState>,
    full_scan_interval: u64,
    last_full_scan_block: &mut u64,
    graph_rebuild_interval: u64,
    last_graph_rebuild_block: &mut u64,
    min_pool_liquidity_usd: Decimal,
) -> Result<()> {
    // Step 1: eth_getLogs for this block (matches Go eventDrivenScan)
    // WebSocket log subscriptions lag behind newHeads on Sonic, so logs for the current
    // block are fetched with eth_getLogs.
    use alloy::providers::Provider;
    use alloy::rpc::types::Filter;

    let mut changed_pools: HashSet<u64> = HashSet::with_capacity(64);

    // Add mempool dirty pools
    for &idx in mempool_dirty_pools {
        changed_pools.insert(idx);
    }

    // Drain WS event-dirty pools (populated by the event subscription callback)
    {
        let event_dirty: Vec<u64> = state.event_dirty_pools.iter().map(|r| *r.key()).collect();
        for idx in &event_dirty {
            state.event_dirty_pools.remove(idx);
            changed_pools.insert(*idx);
        }
    }

    // eth_getLogs removed — now handled ONCE in inline block (before eval).
    // Reserve updates from logs are applied there; changed_pools are populated
    // from event_dirty_pools drain above.

    // Step 2: Determine which pools to scan via scanReserves
    // Strategy: scanReserves only the top-500 pools by liquidity.
    // ALL other pools rely on Sync/V3 Swap events (free, real-time via IPC).
    // Events are the primary source; scanReserves is the safety net for top pools.
    let indices_to_scan = get_top_pools_for_scan(state, 500);

    if !indices_to_scan.is_empty() {
        let scan_start = Instant::now();
        match evm_client.scan_reserves(&indices_to_scan).await {
            Ok(raw_reserves) => {
                let scan_dur = scan_start.elapsed();
                let now_ts = std::time::SystemTime::now()
                    .duration_since(std::time::UNIX_EPOCH)
                    .unwrap_or_default()
                    .as_secs();

                // Merge scan results + event cache into reserve store
                let mut reserves = state.reserves.write();
                let pools_guard = state.pools.read();
                for cr in &raw_reserves {
                    let pool_index = cr.poolIndex.to::<u64>();
                    let entry = reserves
                        .entry(pool_index)
                        .or_insert_with(|| ReserveData::new(pool_index));

                    entry.success = cr.success;
                    entry.sqrt_price_x96 = U256::from(cr.sqrtPriceX96);
                    entry.tick = cr.tick.as_i32();
                    entry.liquidity = U256::from(cr.liq);
                    entry.dynamic_fee = cr.dynamicFee;
                    entry.block_number = block_num;
                    entry.last_update_ts = now_ts;

                    // For V3/Algebra pools, scanReserves returns actual token
                    // balances in reserve0/reserve1 (not virtual reserves). Store them
                    // in actual_balance fields and compute virtual reserves from L/sqrtP.
                    let pool_type = pools_guard.get(&pool_index).map(|p| p.pool_type);
                    match pool_type {
                        Some(PoolType::V3) | Some(PoolType::Algebra) => {
                            entry.actual_balance0 = U256::from(cr.reserve0);
                            entry.actual_balance1 = U256::from(cr.reserve1);
                            // Compute virtual reserves from liquidity + sqrtPrice
                            if !entry.sqrt_price_x96.is_zero() && !entry.liquidity.is_zero() {
                                let q96 = U256::from(1u128) << 96;
                                entry.reserve0 = entry.liquidity * q96 / entry.sqrt_price_x96;
                                entry.reserve1 = entry.liquidity * entry.sqrt_price_x96 / q96;
                            }
                        }
                        _ => {
                            // V2/Solidly: reserve0/reserve1 are direct reserves
                            entry.reserve0 = U256::from(cr.reserve0);
                            entry.reserve1 = U256::from(cr.reserve1);
                        }
                    }

                    if let Some(pool) = pools_guard.get(&pool_index) {
                        entry.is_stable = pool.is_stable;
                    }

                    // Merge event cache (events may be more recent than scan for hot pools)
                    if let Some(ec) = event_processor.event_cache().get(&pool_index) {
                        if ec.last_event_block >= block_num {
                            if !ec.reserve0.is_zero() || !ec.reserve1.is_zero() {
                                entry.reserve0 = ec.reserve0;
                                entry.reserve1 = ec.reserve1;
                            }
                            if !ec.sqrt_price_x96.is_zero() {
                                entry.sqrt_price_x96 = ec.sqrt_price_x96;
                                entry.liquidity = U256::from(ec.liquidity);
                                entry.tick = ec.tick;
                            }
                        }
                    }
                }
                drop(reserves);

                debug!(
                    block = block_num,
                    scanned = raw_reserves.len(),
                    scan_ms = scan_dur.as_millis() as u64,
                    "Reserve scan complete"
                );
            }
            Err(e) => {
                warn!(block = block_num, error = %e, "Reserve scan failed");
            }
        }
    }

    // Periodic graph rebuild
    if block_num.saturating_sub(*last_graph_rebuild_block) >= graph_rebuild_interval {
        *last_graph_rebuild_block = block_num;
        let pools = state.pool_list.read().clone();
        let bl_set = state.blacklist.permanent_addresses();
        let base_tokens = state.flashable_base_for_graph.read().clone();
        let base_override = if base_tokens.is_empty() {
            None
        } else {
            Some(base_tokens.as_slice())
        };
        // Clear skip_pools — let all active non-blacklisted pools into the graph.
        // Low-liquidity filtering is handled by the evaluator (min_profit check).
        state.graph.set_skip_pools(std::collections::HashSet::new());
        state
            .graph
            .build_from_pools_with_base(&pools, Some(&bl_set), base_override);
        info!(
            block = block_num,
            routes = state.graph.route_count(),
            "Graph rebuilt"
        );
    }

    Ok(())
}

/// Get the top N pools by liquidity (USD TVL) for periodic scanReserves polling.
/// Only active route pools considered. Remaining pools rely on Sync/V3 Swap events.
fn get_top_pools_for_scan(state: &Arc<SharedState>, top_n: usize) -> Vec<u64> {
    let route_pool_set = state.graph.route_pool_indices();
    let reserves = state.reserves.read();
    let pools = state.pools.read();
    let sonic_price: f64 = state
        .sonic_price_usd
        .read()
        .to_string()
        .parse()
        .unwrap_or(0.5);

    let mut pool_tvls: Vec<(u64, f64)> = Vec::with_capacity(route_pool_set.len());

    for &idx in &route_pool_set {
        let pool = match pools.get(&idx) {
            Some(p) if p.active => p,
            _ => continue,
        };
        let res = match reserves.get(&idx) {
            Some(r) if r.success => r,
            _ => continue,
        };

        let tvl = match pool.pool_type {
            crate::types::PoolType::V2 | crate::types::PoolType::Solidly => {
                let r0 = scan_u256_to_f64(res.reserve0, pool.decimals0);
                let r1 = scan_u256_to_f64(res.reserve1, pool.decimals1);
                let p0 = scan_token_price(pool.token0, sonic_price);
                let p1 = scan_token_price(pool.token1, sonic_price);
                r0 * p0 + r1 * p1
            }
            crate::types::PoolType::V3 | crate::types::PoolType::Algebra => {
                let b0 = scan_u256_to_f64(res.actual_balance0, pool.decimals0);
                let b1 = scan_u256_to_f64(res.actual_balance1, pool.decimals1);
                let p0 = scan_token_price(pool.token0, sonic_price);
                let p1 = scan_token_price(pool.token1, sonic_price);
                b0 * p0 + b1 * p1
            }
        };

        if tvl > 0.0 {
            pool_tvls.push((idx, tvl));
        }
    }

    pool_tvls.sort_by(|a, b| b.1.partial_cmp(&a.1).unwrap_or(std::cmp::Ordering::Equal));
    pool_tvls.truncate(top_n);

    pool_tvls.into_iter().map(|(idx, _)| idx).collect()
}

fn scan_u256_to_f64(val: alloy::primitives::U256, decimals: u8) -> f64 {
    let s = val.to_string();
    let f: f64 = s.parse().unwrap_or(0.0);
    f / 10f64.powi(decimals as i32)
}

fn scan_token_price(token: Address, ws_price: f64) -> f64 {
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
