mod api;
mod chain;
mod config;
mod detector;
mod executor;
mod graph;
mod scanner;
mod storage;
mod txgate;
mod types;

use alloy::primitives::{Address, Bytes, U256};
use alloy::sol_types::SolCall;
use eyre::Result;
use parking_lot::RwLock;
use rust_decimal::Decimal;
use std::collections::HashMap;
use std::str::FromStr;
use std::sync::Arc;
use tokio::sync::{broadcast, mpsc};
use tracing::{debug, error, info, warn};

use crate::chain::client::EvmClient;
use crate::chain::constants;
use crate::config::AppConfig;
use crate::detector::Detector;
use crate::executor::{ExecutionResult, Executor};
use crate::graph::AvalancheGraph;
use crate::storage::{ClickHouseClient, RedisClient};
use crate::types::*;

/// Number of pools per scanReserves eth_call.
const SCAN_BATCH_SIZE: usize = 1000;
/// Max concurrent scanReserves batches.
const SCAN_CONCURRENCY: usize = 4;
/// How often to rebuild the graph (in blocks).
const GRAPH_REBUILD_INTERVAL: u64 = 100;
/// How often to do a full reserve scan (in blocks) even without dirty pools.
/// Keep this high — events handle most updates, full scan is just a safety net.
const FULL_SCAN_INTERVAL: u64 = 50;
/// AVAX price refresh interval in seconds.
const AVAX_PRICE_REFRESH_SECS: u64 = 30;
/// Monitor stats broadcast interval in seconds.
const MONITOR_BROADCAST_SECS: u64 = 5;

#[tokio::main]
async fn main() -> Result<()> {
    // Load .env
    dotenvy::dotenv().ok();

    // Initialize structured logging (JSON, like zap in Go)
    tracing_subscriber::fmt()
        .with_env_filter(
            tracing_subscriber::EnvFilter::try_from_default_env()
                .unwrap_or_else(|_| "neuroarb_avax=info".into()),
        )
        .json()
        .init();

    info!("NeuroArb Avalanche (Rust) starting...");

    // Load config
    let config_path = std::env::args()
        .nth(1)
        .unwrap_or_else(|| "config.yaml".into());
    let config = AppConfig::load(&config_path)?;

    info!(
        chain_id = config.chain.chain_id,
        contract = config.executor.contract_address,
        min_profit = %config.executor.min_profit_usd,
        min_profit_debug = ?config.executor.min_profit_usd,
        max_gas_gwei = config.executor.max_gas_gwei,
        "Config loaded"
    );

    // Sanity check: min_profit_usd should be small (< $1)
    if config.executor.min_profit_usd > Decimal::new(1, 0) {
        warn!(
            min_profit = %config.executor.min_profit_usd,
            "min_profit_usd seems too high (> $1.00), check config"
        );
    }

    // Validate required config
    if config.chain.ws_rpc_url.is_empty() {
        error!("AVALANCHE_WS_RPC_URL not set");
        std::process::exit(1);
    }
    if config.chain.http_rpc_url.is_empty() {
        error!("AVALANCHE_HTTP_RPC_URL not set");
        std::process::exit(1);
    }
    if config.executor.wallet_private_key.is_empty() {
        warn!("AVALANCHE_WALLET_PRIVATE_KEY not set — dry-run mode (no tx sending)");
    }

    // Initialize EVM client
    let client = EvmClient::new(&config).await?;
    let block_num = client.get_block_number().await?;
    info!(block = block_num, "Connected to Avalanche C-Chain");

    // Start WS block subscription
    client.start_block_subscription();

    // Initialize storage
    let redis = Arc::new(RedisClient::new(&config.redis).await?);
    redis.start_flush_loop();

    let clickhouse = Arc::new(ClickHouseClient::new(&config.clickhouse)?);
    // Ensure ClickHouse tables exist
    if let Err(e) = clickhouse.ensure_tables().await {
        warn!(error = %e, "ClickHouse table creation failed (non-fatal)");
    }

    // PostgreSQL (shared with Go backend — token_checks, pools, etc.)
    let postgres = Arc::new(crate::storage::PostgresClient::new(&config.postgres).await?);
    {
        let (total, honeypots, safe) = postgres.count_token_checks().await.unwrap_or((0, 0, 0));
        info!(total, honeypots, safe, "PostgreSQL token_checks loaded");
    }

    // Broadcast channels for WebSocket API
    let (eval_broadcast_tx, _) = broadcast::channel::<OnchainEvalEvent>(1024);
    let (result_broadcast_tx, _) = broadcast::channel::<String>(256);
    let (monitor_broadcast_tx, _) = broadcast::channel::<String>(64);
    let (opp_broadcast_tx, _) = broadcast::channel::<String>(256);

    // Internal channels
    let (eval_tx, mut eval_rx) = mpsc::channel::<OnchainEvalEvent>(1024);
    let (opp_tx, opp_rx) = mpsc::channel::<Opportunity>(4096);
    let (result_tx, mut result_rx) = mpsc::channel::<ExecutionResult>(100);

    // Forward eval events to broadcast channel
    let eval_broadcast = eval_broadcast_tx.clone();
    tokio::spawn(async move {
        while let Some(event) = eval_rx.recv().await {
            let _ = eval_broadcast.send(event);
        }
    });

    // Forward execution results to broadcast channel + ClickHouse
    let result_broadcast = result_broadcast_tx.clone();
    let ch_client = Arc::clone(&clickhouse);
    tokio::spawn(async move {
        while let Some(result) = result_rx.recv().await {
            // Broadcast to WS clients
            if let Ok(json) = serde_json::to_string(&result) {
                let _ = result_broadcast.send(json);
            }

            // Record to ClickHouse
            let trade = storage::clickhouse_client::TradeRecord {
                id: result.id.clone(),
                chain: "avalanche".into(),
                r#type: "flash_arb".into(),
                tokens: vec![],
                dexes: vec![],
                amount_in: String::new(),
                amount_out: String::new(),
                expected_out: String::new(),
                profit_usd: result.actual_profit_usd.clone(),
                gas_cost_usd: result.gas_cost_usd.clone(),
                slippage: "0".into(),
                status: result.status.clone(),
                tx_hash: result.tx_hash.clone(),
                timestamp: time::OffsetDateTime::now_utc(),
                execution_time_ms: result.execution_time_ms,
                ai_confidence: 0,
                ai_risk_score: 0,
                error_message: result.error.clone(),
            };
            if let Err(e) = ch_client.record_trade(&trade).await {
                warn!(error = %e, "ClickHouse trade recording failed");
            }
        }
    });

    // Shared state
    let pools: Arc<RwLock<Vec<PoolInfo>>> = Arc::new(RwLock::new(Vec::new()));
    let reserves: Arc<RwLock<HashMap<u64, ReserveData>>> = Arc::new(RwLock::new(HashMap::new()));
    let graph: Arc<RwLock<Option<AvalancheGraph>>> = Arc::new(RwLock::new(None));
    // Fetch initial AVAX price: try CoinGecko → on-chain pool → $10 fallback
    let initial_avax_price = {
        let http_client = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(5))
            .build()
            .unwrap_or_default();
        match fetch_avax_price_coingecko(&http_client).await {
            Ok(p) => {
                info!(price = %p, "Initial AVAX price from CoinGecko");
                p
            }
            Err(e) => {
                warn!(error = %e, "CoinGecko failed, trying on-chain price derivation");
                // Try on-chain fallback
                match derive_avax_price_from_pool(&client).await {
                    Ok(p) if !p.is_zero() => {
                        info!(price = %p, "Initial AVAX price from on-chain pool");
                        p
                    }
                    _ => {
                        warn!("Both price sources failed, using $10 fallback");
                        Decimal::new(10, 0)
                    }
                }
            }
        }
    };
    let avax_price: Arc<RwLock<Decimal>> = Arc::new(RwLock::new(initial_avax_price));

    // Start API server (separate port from Go backend)
    let api_addr = config.api.listen_addr.clone();
    let api_eval_tx = eval_broadcast_tx.clone();
    let api_result_tx = result_broadcast_tx.clone();
    let api_monitor_tx = monitor_broadcast_tx.clone();
    let api_opp_tx = opp_broadcast_tx.clone();
    tokio::spawn(async move {
        if let Err(e) = api::start_server(
            &api_addr,
            api_eval_tx,
            api_result_tx,
            api_monitor_tx,
            api_opp_tx,
        )
        .await
        {
            error!(error = %e, "API server failed");
        }
    });

    // Shared token blacklist (used by both Executor and Detector)
    let token_blacklist = TokenBlacklist::new();

    // Start executor
    let mut executor = Executor::new(
        Arc::clone(&client),
        config.clone(),
        opp_rx,
        eval_tx.clone(),
        result_tx,
        Arc::clone(&avax_price),
        Arc::clone(&pools),
        Arc::clone(&token_blacklist),
    );
    // Clone executor stats before moving executor into spawned task
    let exec_total_executed = Arc::clone(&executor.total_executed);
    let exec_total_success = Arc::clone(&executor.total_success);
    let exec_total_reverted = Arc::clone(&executor.total_reverted);
    let exec_total_profit = Arc::clone(&executor.total_profit_usd);
    tokio::spawn(async move {
        if let Err(e) = executor.run().await {
            error!(error = %e, "Executor failed");
        }
    });

    // Start detector
    let detector = Arc::new(Detector::new(
        Arc::clone(&pools),
        Arc::clone(&reserves),
        Arc::clone(&graph),
        Arc::clone(&avax_price),
        config.executor.min_profit_usd,
        config.executor.phantom_profit_cap_usd,
        opp_tx,
        eval_tx.clone(),
        opp_broadcast_tx.clone(),
        Arc::clone(&token_blacklist),
        exec_total_executed,
        exec_total_success,
        exec_total_reverted,
        exec_total_profit,
    ));

    // PHASE 1: Load pools from contract
    info!("Phase 1: Loading pools from contract...");
    let loaded_pools = load_pools_from_contract(&client, &config).await?;
    info!(count = loaded_pools.len(), "Pools loaded from contract");

    {
        let mut p = pools.write();
        *p = loaded_pools;
    }

    // PHASE 2: Initial full reserve scan
    info!("Phase 2: Scanning reserves...");
    {
        let pool_indices: Vec<u64> = pools.read().iter().map(|p| p.index).collect();
        let scanned = scan_reserves_batch(&client, &config, &pool_indices, block_num).await?;
        let mut r = reserves.write();
        for (idx, data) in scanned {
            r.insert(idx, data);
        }
        info!(count = r.len(), "Reserves scanned");
    }

    // Deactivate pools that failed reserve scanning (success=false from contract)
    // and pools with zero liquidity. This prevents the graph builder from creating
    // routes through pools we can never evaluate, wasting the 50K route cap.
    {
        let r = reserves.read();
        let mut p = pools.write();
        let mut deactivated_no_reserves = 0usize;
        let mut deactivated_no_liquidity = 0usize;
        for pool in p.iter_mut() {
            if !pool.active {
                continue;
            }
            match r.get(&pool.index) {
                None => {
                    pool.active = false;
                    deactivated_no_reserves += 1;
                }
                Some(rd) => {
                    if !rd.has_liquidity(pool.pool_type) {
                        pool.active = false;
                        deactivated_no_liquidity += 1;
                    }
                }
            }
        }
        if deactivated_no_reserves > 0 || deactivated_no_liquidity > 0 {
            info!(
                no_reserves = deactivated_no_reserves,
                no_liquidity = deactivated_no_liquidity,
                "Pools deactivated after reserve scan"
            );
        }
        // Track dead pools for detector
        for pool in p.iter() {
            let has_liq = r
                .get(&pool.index)
                .map(|rd| rd.has_liquidity(pool.pool_type))
                .unwrap_or(false);
            detector.track_dead_pool(pool.index, has_liq);
        }
    }

    // PHASE 2.5: Honeypot pre-scan
    info!("Phase 2.5: Scanning tokens for honeypots/tax...");
    {
        let hp_scanner = scanner::honeypot::HoneypotScanner::new(Arc::clone(&client));
        let p = pools.read();
        let r = reserves.read();
        let honeypot_tokens = hp_scanner.scan_pools_cached(&p, &r, &postgres).await;
        drop(r);
        drop(p);

        if !honeypot_tokens.is_empty() {
            // Add to permanent blacklist
            token_blacklist.add_permanent(&honeypot_tokens);

            // Deactivate pools containing honeypot tokens
            let mut p = pools.write();
            let deactivated = scanner::honeypot::filter_honeypot_pools(&mut p, &honeypot_tokens);
            info!(
                honeypot_tokens = honeypot_tokens.len(),
                deactivated_pools = deactivated,
                "Honeypot pre-scan: pools deactivated"
            );
        }
    }

    // PHASE 3: Build graph
    info!("Phase 3: Building route graph...");
    {
        let p = pools.read();
        let g =
            AvalancheGraph::build_with_filter(&p, config.executor.max_hops, Some(&token_blacklist));
        *graph.write() = Some(g);
    }

    // PHASE 4: Start AVAX price feed
    let avax_price_ref = Arc::clone(&avax_price);
    let client_price = Arc::clone(&client);
    tokio::spawn(async move {
        update_avax_price_loop(avax_price_ref, client_price).await;
    });

    // PHASE 5: Start event listener (Sync/Swap events)
    {
        let pool_addr_map = chain::events::build_pool_address_map(&pools.read());
        let pool_addr_map = Arc::new(RwLock::new(pool_addr_map));
        let pools_events = Arc::clone(&pools);
        let reserves_events = Arc::clone(&reserves);
        let detector_events = Arc::clone(&detector);
        let ws_url = config.chain.ws_rpc_url.clone();

        let dirty_cb: Arc<dyn Fn(&[u64]) + Send + Sync> = Arc::new(move |indices: &[u64]| {
            detector_events.mark_dirty(indices);
        });

        tokio::spawn(async move {
            loop {
                match chain::events::start_event_listener(
                    &ws_url,
                    Arc::clone(&pool_addr_map),
                    Arc::clone(&pools_events),
                    Arc::clone(&reserves_events),
                    Arc::clone(&dirty_cb),
                )
                .await
                {
                    Ok(()) => {
                        warn!("Event listener ended, reconnecting in 2s... (block loop timeout will trigger full scan)");
                    }
                    Err(e) => {
                        warn!(error = %e, "Event listener failed, reconnecting in 2s... (block loop timeout will trigger full scan)");
                    }
                }
                tokio::time::sleep(tokio::time::Duration::from_secs(2)).await;
            }
        });
        info!("Event listener started (Sync/Swap V2/V3/LB events)");
    }

    // PHASE 5.5: Background honeypot re-scanner
    // Re-checks tokens marked as honeypot using correct pool/router/fee.
    // Releases false positives back into the clean pool.
    {
        let rescanner = Arc::new(scanner::rescan::HoneypotRescanner::new(
            Arc::clone(&client),
            Arc::clone(&postgres),
        ));
        rescanner.start_background(Arc::clone(&pools));
        info!("Background honeypot re-scanner started (runs every 30min)");
    }

    // PHASE 6: Monitor stats broadcast (every 5s)
    let detector_monitor = Arc::clone(&detector);
    let monitor_tx = monitor_broadcast_tx.clone();
    tokio::spawn(async move {
        let mut interval =
            tokio::time::interval(tokio::time::Duration::from_secs(MONITOR_BROADCAST_SECS));
        loop {
            interval.tick().await;
            let stats = detector_monitor.get_monitor_stats();
            let mut chains = HashMap::new();
            chains.insert("avalanche".to_string(), stats);
            let data = ExecutionMonitorData {
                chains,
                timestamp: chrono::Utc::now().to_rfc3339(),
                detector_opps: None,
            };
            if let Ok(json) = serde_json::to_string(&data) {
                let _ = monitor_tx.send(json);
            }
        }
    });

    // PHASE 7: Blacklist cleanup (detector + executor shared token blacklist)
    let detector_cleanup = Arc::clone(&detector);
    let token_blacklist_cleanup = Arc::clone(&token_blacklist);
    tokio::spawn(async move {
        let mut interval = tokio::time::interval(tokio::time::Duration::from_secs(300));
        loop {
            interval.tick().await;
            detector_cleanup.cleanup_blacklist();
            token_blacklist_cleanup.cleanup();
        }
    });

    // MAIN BLOCK LOOP
    info!("Starting main block loop...");
    let mut block_rx = client.subscribe_blocks();
    let mut last_block = block_num;
    let mut blocks_since_graph_rebuild = 0u64;
    let mut blocks_since_full_scan = 0u64;
    let mut first_eval = true; // Force full eval on first block (all routes, not just dirty)

    // Write initial reserves to Redis
    {
        let p = pools.read();
        let r = reserves.read();
        for pool in p.iter() {
            if let Some(rd) = r.get(&pool.index) {
                redis.write_reserves(pool, rd);
            }
        }
    }

    loop {
        // Wait for new block notification from WS
        match tokio::time::timeout(tokio::time::Duration::from_secs(10), block_rx.recv()).await {
            Ok(Ok(new_block)) => {
                if new_block <= last_block {
                    continue;
                }

                let blocks_behind = new_block - last_block;
                if blocks_behind > 5 {
                    warn!(
                        last = last_block,
                        current = new_block,
                        behind = blocks_behind,
                        "Catching up on blocks"
                    );
                }

                blocks_since_graph_rebuild += blocks_behind;
                blocks_since_full_scan += blocks_behind;

                // Scan reserves — only dirty pools from event listener (fast)
                // Full scan every FULL_SCAN_INTERVAL blocks (slow but thorough)
                let scan_start = std::time::Instant::now();
                let do_full_scan = first_eval || blocks_since_full_scan >= FULL_SCAN_INTERVAL;
                if do_full_scan {
                    blocks_since_full_scan = 0;
                }

                let pool_indices: Vec<u64> = if do_full_scan {
                    let p = pools.read();
                    p.iter()
                        .filter(|pool| pool.active && !detector.is_blacklisted(pool.index))
                        .map(|p| p.index)
                        .collect()
                } else {
                    // Only scan pools that received events (dirty)
                    let dirty: Vec<u64> = detector.dirty_pools.read().iter().copied().collect();
                    if dirty.is_empty() {
                        // No dirty pools — skip reserve scan entirely
                        Vec::new()
                    } else {
                        dirty
                    }
                };

                match scan_reserves_batch(&client, &config, &pool_indices, new_block).await {
                    Ok(scanned) => {
                        let mut changed: Vec<u64> = Vec::new();
                        let mut r = reserves.write();
                        for (idx, data) in scanned {
                            // Track which pools actually changed
                            if let Some(old) = r.get(&idx) {
                                if old.reserve0 != data.reserve0
                                    || old.reserve1 != data.reserve1
                                    || old.sqrt_price_x96 != data.sqrt_price_x96
                                    || old.liquidity != data.liquidity
                                {
                                    changed.push(idx);
                                }
                            } else {
                                changed.push(idx);
                            }
                            r.insert(idx, data);
                        }

                        // Write changed reserves to Redis
                        {
                            let p = pools.read();
                            for &idx in &changed {
                                if let Some(pool) = p.iter().find(|pp| pp.index == idx) {
                                    if let Some(rd) = r.get(&idx) {
                                        redis.write_reserves(pool, rd);
                                    }
                                }
                            }
                        }

                        // Mark changed pools as dirty so detector evaluates them.
                        // On both incremental and full scans: if reserves actually changed,
                        // the detector must re-evaluate routes through those pools.
                        if !changed.is_empty() {
                            detector.mark_dirty(&changed);
                        }
                        if do_full_scan {
                            info!(
                                changed = changed.len(),
                                total_scanned = pool_indices.len(),
                                "Full scan complete"
                            );
                        }
                    }
                    Err(e) => {
                        warn!(error = %e, "Reserve scan failed");
                    }
                }

                let scan_ms = scan_start.elapsed().as_millis();

                // Rebuild graph periodically (with honeypot filter)
                if blocks_since_graph_rebuild >= GRAPH_REBUILD_INTERVAL {
                    let p = pools.read();
                    let g = AvalancheGraph::build_with_filter(
                        &p,
                        config.executor.max_hops,
                        Some(&token_blacklist),
                    );
                    *graph.write() = Some(g);
                    blocks_since_graph_rebuild = 0;
                    info!(block = new_block, "Graph rebuilt");
                }

                // Evaluate routes — always use dirty set (fast, event-driven)
                let base_fee = client.last_base_fee();
                let _opps = detector
                    .evaluate_block(
                        new_block,
                        base_fee,
                        &[], // empty = use dirty set from events + reserve scan changes
                    )
                    .await;
                first_eval = false;

                last_block = new_block;
            }
            Ok(Err(_)) => {
                // Broadcast channel lagged, retry
                block_rx = client.subscribe_blocks();
            }
            Err(_) => {
                // Timeout — poll manually and run full reserve scan + evaluation
                match client.get_block_number().await {
                    Ok(new_block) => {
                        if new_block > last_block {
                            let blocks_behind = new_block - last_block;
                            blocks_since_graph_rebuild += blocks_behind;
                            blocks_since_full_scan += blocks_behind;
                            warn!(
                                last_block = last_block,
                                new_block = new_block,
                                missed = blocks_behind,
                                "WS timeout — polling block and running full scan"
                            );
                            client.notify_block(new_block);

                            // Full reserve scan since WS events may have been lost
                            let pool_indices: Vec<u64> =
                                pools.read().iter().map(|p| p.index).collect();
                            match scan_reserves_batch(&client, &config, &pool_indices, new_block)
                                .await
                            {
                                Ok(scanned) => {
                                    let mut r = reserves.write();
                                    for (idx, data) in scanned {
                                        r.insert(idx, data);
                                    }
                                }
                                Err(e) => {
                                    warn!(error = %e, "Timeout reserve scan failed");
                                }
                            }

                            // Mark ALL pools as dirty so evaluate_block picks them up
                            detector.mark_dirty(&pool_indices);

                            // Evaluate routes (empty slice = use dirty set populated above)
                            let base_fee = client.last_base_fee();
                            let _opps = detector.evaluate_block(new_block, base_fee, &[]).await;

                            last_block = new_block;
                        }
                    }
                    Err(e) => {
                        warn!(error = %e, "Block poll failed");
                        tokio::time::sleep(tokio::time::Duration::from_secs(2)).await;
                    }
                }
            }
        }
    }
}

/// Load pools from the on-chain registry contract.
/// 1. Call getPoolCount() to get total
/// 2. Call getPoolBatch(indices) in batches of 200 (matching Go)
/// 3. Decode ABI-encoded ContractPoolInfo[] structs
async fn load_pools_from_contract(
    client: &Arc<EvmClient>,
    config: &AppConfig,
) -> Result<Vec<PoolInfo>> {
    use crate::executor::{ContractPoolInfo, FlashBot};
    use alloy::sol_types::SolCall;

    let contract = client.contract_addr;

    // Step 1: getPoolCount()
    let count_calldata = Executor::encode_get_pool_count();
    let count_result = client.simulate_call(contract, count_calldata).await?;

    if count_result.len() < 32 {
        warn!("getPoolCount returned empty data");
        return Ok(Vec::new());
    }

    let pool_count = U256::from_be_slice(&count_result[..32]).to::<u64>();
    if pool_count == 0 {
        warn!("Contract has 0 registered pools");
        return Ok(Vec::new());
    }

    info!(count = pool_count, "Contract has registered pools");

    // Step 2: Load in batches of 200 (matching Go)
    let batch_size = 200u64;
    let mut all_pools = Vec::new();
    let mut failed_batches = 0u32;

    let dex_configs = constants::avalanche_dexes();

    for offset in (0..pool_count).step_by(batch_size as usize) {
        let end = (offset + batch_size).min(pool_count);
        let indices: Vec<u64> = (offset..end).collect();

        let calldata = Executor::encode_get_pool_batch(&indices);

        // Retry up to 3 times
        let mut result = None;
        for attempt in 0..3u32 {
            if attempt > 0 {
                tokio::time::sleep(tokio::time::Duration::from_millis(
                    (attempt * attempt) as u64 * 500,
                ))
                .await;
            }

            match client.simulate_call(contract, calldata.clone()).await {
                Ok(data) => {
                    result = Some(data);
                    break;
                }
                Err(e) => {
                    warn!(offset = offset, attempt = attempt, error = %e, "getPoolBatch failed");
                }
            }
        }

        let raw = match result {
            Some(r) => r,
            None => {
                failed_batches += 1;
                continue;
            }
        };

        // Decode ABI: getPoolBatch returns ContractPoolInfo[]
        // Standard ABI for dynamic array: offset(32) + length(32) + N * tuple_size
        // Each tuple has 8 fields, each padded to 32 bytes = 256 bytes per pool
        match FlashBot::getPoolBatchCall::abi_decode_returns(&raw) {
            Ok(decoded) => {
                for (i, info) in decoded.iter().enumerate() {
                    let pool_index = offset + i as u64;

                    // Skip junk pools (matching Go's filters)
                    if info.pool == Address::ZERO {
                        continue;
                    }
                    if info.token0 == Address::ZERO || info.token1 == Address::ZERO {
                        continue;
                    }
                    if info.token0 == info.token1 {
                        continue;
                    }
                    if info.token0 == info.pool || info.token1 == info.pool {
                        continue;
                    }

                    let pool_type_raw = info.poolType;
                    let pool_type = match PoolType::from_u8(pool_type_raw) {
                        Some(pt) => pt,
                        None => continue,
                    };

                    // Undo double-converted V3/Algebra fees (if fee > 10000, divide by 100).
                    let mut fee: u32 = info.fee.to::<u32>();
                    if (pool_type_raw == 1 || pool_type_raw == 3) && fee > 10000 {
                        fee /= 100;
                    }

                    // Determine DEX name from pool type.
                    // When multiple DEXes share the same pool_type (e.g. V3: uniswap_v3,
                    // pancakeswap_v3, sushiswap_v3), we can't disambiguate without the
                    // factory address. Use a generic label for shared types.
                    let dex_name = {
                        let matches: Vec<_> = dex_configs
                            .iter()
                            .filter(|d| d.pool_type == pool_type_raw)
                            .collect();
                        if matches.len() == 1 {
                            matches[0].name
                        } else if matches.is_empty() {
                            "unknown"
                        } else {
                            // Multiple DEXes with same pool_type — use type-based name
                            match pool_type_raw {
                                0 => "v2_pool",
                                1 => "v3_pool",
                                2 => "solidly_pool",
                                3 => "algebra_pool",
                                4 => "lb_pool",
                                _ => "unknown",
                            }
                        }
                    };

                    // Solidly pools: fee <= 4 bps typically indicates a stable pair (stableswap curve).
                    // Volatile Solidly pools use higher fees (20-30 bps) and the standard x*y=k curve.
                    // Go uses the same heuristic: isStable = poolType == Solidly && fee <= 4.
                    let is_stable = pool_type == PoolType::Solidly && fee <= 4;

                    all_pools.push(PoolInfo {
                        index: pool_index,
                        pool_type,
                        pool: info.pool,
                        token0: info.token0,
                        token1: info.token1,
                        decimals0: info.decimals0,
                        decimals1: info.decimals1,
                        fee,
                        active: info.active,
                        dex_name: dex_name.to_string(),
                        is_stable,
                    });
                }
            }
            Err(e) => {
                warn!(offset = offset, error = %e, "Failed to decode getPoolBatch result");
                failed_batches += 1;
            }
        }

        if (offset / batch_size) % 10 == 0 && offset > 0 {
            info!(
                offset = offset,
                total = pool_count,
                loaded = all_pools.len(),
                "Loading pools..."
            );
        }
    }

    if failed_batches > 0 {
        warn!(
            loaded = all_pools.len(),
            total = pool_count,
            failed = failed_batches,
            "Some batches failed"
        );
    }

    Ok(all_pools)
}

/// Scan reserves for a list of pool indices via scanReserves multicall.
/// Uses batching: SCAN_BATCH_SIZE pools per call, SCAN_CONCURRENCY concurrent calls.
async fn scan_reserves_batch(
    client: &Arc<EvmClient>,
    _config: &AppConfig,
    pool_indices: &[u64],
    block_number: u64,
) -> Result<Vec<(u64, ReserveData)>> {
    use crate::executor::FlashBot;
    use alloy::sol_types::SolCall;
    use futures_util::stream::{self, StreamExt};

    if pool_indices.is_empty() {
        return Ok(Vec::new());
    }

    let contract = client.contract_addr;

    // Split into batches
    let batches: Vec<Vec<u64>> = pool_indices
        .chunks(SCAN_BATCH_SIZE)
        .map(|c| c.to_vec())
        .collect();

    let results: Vec<Result<Vec<(u64, ReserveData)>>> = stream::iter(batches)
        .map(|batch| {
            let client = Arc::clone(client);
            let contract = contract;
            let block_number = block_number;
            async move {
                let calldata = Executor::encode_scan_reserves(&batch);
                let result = client.simulate_call(contract, calldata).await?;

                // Decode ABI: scanReserves returns ContractReserveData[]
                match FlashBot::scanReservesCall::abi_decode_returns(&result) {
                    Ok(decoded) => {
                        let mut parsed = Vec::with_capacity(decoded.len());
                        for entry in &decoded {
                            if !entry.success {
                                continue;
                            }

                            let pool_idx = entry.poolIndex.to::<u64>();

                            let rd = ReserveData {
                                reserve0: U256::from(entry.reserve0),
                                reserve1: U256::from(entry.reserve1),
                                sqrt_price_x96: U256::from(entry.sqrtPriceX96),
                                tick: entry.tick.as_i32(),
                                liquidity: entry.liq,
                                dynamic_fee: entry.dynamicFee as u32,
                                reserve_x: entry.reserveX,
                                reserve_y: entry.reserveY,
                                active_id: entry.activeId.to::<u32>(),
                                bin_step: entry.binStep,
                                base_factor: 0, // not in contract struct, derived separately
                                actual_balance0: estimate_v3_balance0(
                                    U256::from(entry.sqrtPriceX96),
                                    entry.liq,
                                ),
                                actual_balance1: estimate_v3_balance1(
                                    U256::from(entry.sqrtPriceX96),
                                    entry.liq,
                                ),
                                block_number: block_number,
                                last_update_ts: chrono::Utc::now().timestamp() as u64,
                            };

                            parsed.push((pool_idx, rd));
                        }
                        Ok(parsed)
                    }
                    Err(e) => Err(eyre::eyre!("Failed to decode scanReserves: {}", e)),
                }
            }
        })
        .buffer_unordered(SCAN_CONCURRENCY)
        .collect()
        .await;

    let mut all_reserves = Vec::new();
    for result in results {
        match result {
            Ok(entries) => all_reserves.extend(entries),
            Err(e) => {
                warn!(error = %e, "Reserve scan batch failed");
            }
        }
    }

    Ok(all_reserves)
}

/// Parse reserve data from scanReserves return bytes.
/// Layout (76 bytes, matching Go's OnchainReserveData):
/// For V2: reserve0(32) + reserve1(32) + padding(12)
/// For V3: sqrtPriceX96(32) + liquidity(16) + tick(4) + padding(24)
/// For LB: reserveX(32) + reserveY(32) + activeId(4) + binStep(2) + baseFactor(2) + padding(4)
/// The actual layout is type-dependent. We read the full 76 bytes and interpret based on pool type.
/// Background AVAX price update loop.
/// Fetches from CoinGecko, fallback to on-chain WAVAX/USDC pair price.
async fn update_avax_price_loop(avax_price: Arc<RwLock<Decimal>>, client: Arc<EvmClient>) {
    let mut interval =
        tokio::time::interval(tokio::time::Duration::from_secs(AVAX_PRICE_REFRESH_SECS));

    // Persistent HTTP client — reuses connection pool across all CoinGecko requests
    let http_client = reqwest::Client::builder()
        .pool_max_idle_per_host(2)
        .timeout(std::time::Duration::from_secs(5))
        .build()
        .expect("failed to build reqwest client for price feed");

    loop {
        interval.tick().await;

        // Try CoinGecko first
        match fetch_avax_price_coingecko(&http_client).await {
            Ok(price) if !price.is_zero() => {
                *avax_price.write() = price;
                info!(price = %price, "AVAX price updated from CoinGecko");
                continue;
            }
            Ok(_) => {}
            Err(e) => {
                debug!(error = %e, "CoinGecko price fetch failed, trying on-chain fallback");
            }
        }

        // Fallback: derive from WAVAX/USDC reserves via RPC
        match derive_avax_price_from_pool(&client).await {
            Ok(price) if !price.is_zero() => {
                *avax_price.write() = price;
                info!(price = %price, "AVAX price derived from on-chain pool");
            }
            Ok(_) => {
                // Keep current price
            }
            Err(e) => {
                warn!(error = %e, "Both CoinGecko and on-chain price derivation failed");
            }
        }
    }
}

/// Fetch AVAX/USD price from CoinGecko API.
/// Takes a persistent reqwest::Client to reuse connections.
async fn fetch_avax_price_coingecko(http_client: &reqwest::Client) -> Result<Decimal> {
    let url = "https://api.coingecko.com/api/v3/simple/price?ids=avalanche-2&vs_currencies=usd";

    let resp = http_client.get(url).send().await?;

    let status = resp.status();
    if status == reqwest::StatusCode::TOO_MANY_REQUESTS {
        return Err(eyre::eyre!("CoinGecko rate limited (429)"));
    }
    if !status.is_success() {
        return Err(eyre::eyre!("CoinGecko HTTP error: {}", status));
    }

    let json: serde_json::Value = resp.json().await?;
    let price_val = json
        .get("avalanche-2")
        .and_then(|v| v.get("usd"))
        .ok_or_else(|| eyre::eyre!("Missing price in CoinGecko response: {}", json))?;

    // Parse as string to avoid f64 precision loss
    let price_str = match price_val {
        serde_json::Value::Number(n) => n.to_string(),
        _ => return Err(eyre::eyre!("CoinGecko price is not a number")),
    };
    let price = Decimal::from_str_exact(&price_str).unwrap_or_else(|_| Decimal::new(35, 0));

    Ok(price)
}

/// Derive AVAX price from WAVAX/USDC pool reserves on-chain.
/// Queries the TraderJoe V2 WAVAX/USDC pair via getReserves().
/// Token order: WAVAX (0xB31f...) < USDC (0xB97E...) so WAVAX=token0, USDC=token1.
/// WAVAX has 18 decimals, USDC has 6 decimals.
/// Price = reserve1 * 10^12 / reserve0  (adjusts for decimal difference).
async fn derive_avax_price_from_pool(client: &Arc<EvmClient>) -> Result<Decimal> {
    // TraderJoe V2 WAVAX/USDC pair on Avalanche C-Chain
    let pool_addr = Address::from_str("0xf4003F4efBE8691B60249E6afbD307aBE7758adb")?;

    // getReserves() selector: 0x0902f1ac
    let selector = Bytes::from(hex::decode("0902f1ac").unwrap());
    let result = client.simulate_call(pool_addr, selector).await?;

    if result.len() < 64 {
        return Err(eyre::eyre!(
            "getReserves returned short data ({} bytes, need >= 64)",
            result.len()
        ));
    }

    // ABI decode: (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast)
    // Each value is padded to 32 bytes.
    let reserve0 = U256::from_be_slice(&result[0..32]); // WAVAX (18 decimals)
    let reserve1 = U256::from_be_slice(&result[32..64]); // USDC  (6 decimals)

    if reserve0.is_zero() {
        return Err(eyre::eyre!("WAVAX reserve is zero in TraderJoe pool"));
    }

    // price_usd = (reserve_usdc / 10^6) / (reserve_wavax / 10^18)
    //           = reserve_usdc * 10^12 / reserve_wavax
    let scale = U256::from(10u64).pow(U256::from(12u64));
    let price_raw = (reserve1 * scale) / reserve0;

    // Convert U256 to Decimal. price_raw is already in whole USD units (integer).
    // For fractional precision, we scale up further then divide.
    // Actually: multiply reserve1 by 10^(12+6) / reserve0 gives price with 6 decimal places.
    let precision_scale = U256::from(10u64).pow(U256::from(18u64));
    let price_scaled = (reserve1 * precision_scale) / reserve0;
    // price_scaled has 6 extra digits of precision (18 - 12 = 6)
    let price_str = price_scaled.to_string();

    // Interpret as a number with 6 decimal places
    let price = if price_str.len() > 6 {
        let (whole, frac) = price_str.split_at(price_str.len() - 6);
        Decimal::from_str_exact(&format!("{}.{}", whole, frac)).unwrap_or(Decimal::new(35, 0))
    } else {
        // Price less than $1 — pad with leading zeros
        let padded = format!("0.{:0>6}", price_str);
        Decimal::from_str_exact(&padded).unwrap_or(Decimal::new(35, 0))
    };

    if price < Decimal::new(1, 0) || price > Decimal::new(10_000, 0) {
        return Err(eyre::eyre!(
            "Derived AVAX price {} is out of sane range ($1-$10000)",
            price
        ));
    }

    Ok(price)
}

/// Estimate token0 balance in a V3 pool from sqrtPriceX96 and liquidity.
/// Uses single-tick approximation: balance0 ≈ L * Q96 / sqrtPrice.
/// This is a conservative lower-bound used for phantom detection only.
fn estimate_v3_balance0(sqrt_price_x96: U256, liquidity: u128) -> U256 {
    let sqrt_price = sqrt_price_x96;
    if sqrt_price.is_zero() || liquidity == 0 {
        return U256::ZERO;
    }
    let q96 = U256::from(1u128) << 96;
    U256::from(liquidity) * q96 / sqrt_price
}

/// Estimate token1 balance in a V3 pool from sqrtPriceX96 and liquidity.
/// Uses single-tick approximation: balance1 ≈ L * sqrtPrice / Q96.
fn estimate_v3_balance1(sqrt_price_x96: U256, liquidity: u128) -> U256 {
    let sqrt_price = sqrt_price_x96;
    if sqrt_price.is_zero() || liquidity == 0 {
        return U256::ZERO;
    }
    let q96 = U256::from(1u128) << 96;
    U256::from(liquidity) * sqrt_price / q96
}
