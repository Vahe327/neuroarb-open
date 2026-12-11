use alloy::primitives::{Address, Bytes, B256};
use alloy::providers::{Provider, ProviderBuilder};
use alloy::rpc::types::Filter;
use alloy::sol_types::SolCall;
use alloy::transports::ipc::IpcConnect;
use dashmap::DashSet;
use eyre::Result;
use futures_util::StreamExt;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;
use tracing::{debug, error, info, warn};

use crate::chain::client::*;
use crate::chain::constants::*;
use crate::config::DiscoveryConfig;
use crate::types::PoolType;

use super::types::DiscoveredPool;

/// Listen for PairCreated/PoolCreated events from all factory contracts via IPC.
/// Discovered pools are sent to the `tx` channel for registration.
pub async fn run_factory_event_listener(
    client: Arc<EvmClient>,
    config: DiscoveryConfig,
    ipc_path: String,
    ws_url: String,
    known_pools: Arc<DashSet<Address>>,
    base_token_set: HashSet<Address>,
    decimals_cache: Arc<parking_lot::RwLock<HashMap<Address, u8>>>,
    tx: mpsc::Sender<Vec<DiscoveredPool>>,
    cancel: CancellationToken,
) {
    loop {
        if cancel.is_cancelled() {
            return;
        }

        // Try IPC first, fall back to WS
        let result = if !ipc_path.is_empty() {
            match subscribe_via_ipc(
                &ipc_path,
                &client,
                &config,
                &known_pools,
                &base_token_set,
                &decimals_cache,
                &tx,
                &cancel,
            )
            .await
            {
                Ok(()) => return,
                Err(e) => {
                    warn!(error = %e, "[DISCOVERY] IPC event subscription failed, falling back to WS");
                    subscribe_via_ws(
                        &ws_url,
                        &client,
                        &config,
                        &known_pools,
                        &base_token_set,
                        &decimals_cache,
                        &tx,
                        &cancel,
                    )
                    .await
                }
            }
        } else {
            subscribe_via_ws(
                &ws_url,
                &client,
                &config,
                &known_pools,
                &base_token_set,
                &decimals_cache,
                &tx,
                &cancel,
            )
            .await
        };

        match result {
            Ok(()) => return,
            Err(e) => {
                error!(error = %e, "[DISCOVERY] Event subscription ended, reconnecting in 5s");
                tokio::select! {
                    _ = cancel.cancelled() => return,
                    _ = tokio::time::sleep(tokio::time::Duration::from_secs(5)) => {},
                }
            }
        }
    }
}

async fn subscribe_via_ipc(
    ipc_path: &str,
    client: &Arc<EvmClient>,
    config: &DiscoveryConfig,
    known_pools: &Arc<DashSet<Address>>,
    base_token_set: &HashSet<Address>,
    decimals_cache: &Arc<parking_lot::RwLock<HashMap<Address, u8>>>,
    tx: &mpsc::Sender<Vec<DiscoveredPool>>,
    cancel: &CancellationToken,
) -> Result<()> {
    info!(
        "[DISCOVERY] Connecting to IPC for factory events: {}",
        ipc_path
    );
    let ipc = IpcConnect::from(ipc_path.to_string());
    let provider = ProviderBuilder::new().connect_ipc(ipc).await?;

    let filter = build_factory_filter();
    let sub = provider.subscribe_logs(&filter).await?;
    let mut stream = sub.into_stream();

    info!("[DISCOVERY] IPC factory event subscription active");

    process_event_stream(
        &mut stream,
        client,
        config,
        known_pools,
        base_token_set,
        decimals_cache,
        tx,
        cancel,
    )
    .await
}

async fn subscribe_via_ws(
    ws_url: &str,
    client: &Arc<EvmClient>,
    config: &DiscoveryConfig,
    known_pools: &Arc<DashSet<Address>>,
    base_token_set: &HashSet<Address>,
    decimals_cache: &Arc<parking_lot::RwLock<HashMap<Address, u8>>>,
    tx: &mpsc::Sender<Vec<DiscoveredPool>>,
    cancel: &CancellationToken,
) -> Result<()> {
    info!(
        "[DISCOVERY] Connecting to WS for factory events: {}",
        ws_url
    );
    let provider = ProviderBuilder::new().connect(ws_url).await?;

    let filter = build_factory_filter();
    let sub = provider.subscribe_logs(&filter).await?;
    let mut stream = sub.into_stream();

    info!("[DISCOVERY] WS factory event subscription active");

    process_event_stream(
        &mut stream,
        client,
        config,
        known_pools,
        base_token_set,
        decimals_cache,
        tx,
        cancel,
    )
    .await
}

fn build_factory_filter() -> Filter {
    Filter::new()
        .address(factory_addresses())
        .event_signature(factory_event_topics())
}

async fn process_event_stream<S>(
    stream: &mut S,
    client: &Arc<EvmClient>,
    config: &DiscoveryConfig,
    known_pools: &Arc<DashSet<Address>>,
    base_token_set: &HashSet<Address>,
    decimals_cache: &Arc<parking_lot::RwLock<HashMap<Address, u8>>>,
    tx: &mpsc::Sender<Vec<DiscoveredPool>>,
    cancel: &CancellationToken,
) -> Result<()>
where
    S: StreamExt<Item = alloy::rpc::types::Log> + Unpin,
{
    let factory_map = factory_address_to_config();
    let pair_created = pair_created_topic();
    let pool_created_v3 = pool_created_v3_topic();
    let algebra_pool = algebra_pool_created_topic();

    loop {
        tokio::select! {
            _ = cancel.cancelled() => return Ok(()),
            log = stream.next() => {
                let log = match log {
                    Some(l) => l,
                    None => return Err(eyre::eyre!("Event stream ended")),
                };

                let topic0 = match log.topics().first() {
                    Some(t) => *t,
                    None => continue,
                };

                let factory_addr = log.address();
                let factory_cfg = match factory_map.get(&factory_addr) {
                    Some(cfg) => cfg,
                    None => continue,
                };

                let pool = if topic0 == pair_created {
                    decode_pair_created(&log, factory_cfg)
                } else if topic0 == pool_created_v3 {
                    decode_pool_created_v3(&log, factory_cfg)
                } else if topic0 == algebra_pool {
                    decode_algebra_pool(&log, factory_cfg)
                } else {
                    None
                };

                let mut pool = match pool {
                    Some(p) => p,
                    None => continue,
                };

                // Dedup check
                if known_pools.contains(&pool.pool_address) {
                    continue;
                }

                // Base token filter
                if config.base_token_filter
                    && !base_token_set.contains(&pool.token0)
                    && !base_token_set.contains(&pool.token1)
                {
                    debug!(
                        pool = %pool.pool_address,
                        "[DISCOVERY] Skipping non-base-token pool"
                    );
                    continue;
                }

                // Resolve decimals
                pool.decimals0 = super::factory_scanner::resolve_decimals(
                    client, pool.token0, decimals_cache,
                ).await;
                pool.decimals1 = super::factory_scanner::resolve_decimals(
                    client, pool.token1, decimals_cache,
                ).await;

                known_pools.insert(pool.pool_address);

                info!(
                    pool = %pool.pool_address,
                    dex = pool.dex_name,
                    t0 = %pool.token0,
                    t1 = %pool.token1,
                    "[DISCOVERY] New pool from factory event"
                );

                let _ = tx.send(vec![pool]).await;
            }
        }
    }
}

/// Decode PairCreated event (V2/Solidly factories).
/// PairCreated(address indexed token0, address indexed token1, address pair, uint256)
fn decode_pair_created(
    log: &alloy::rpc::types::Log,
    factory: &DexConfig,
) -> Option<DiscoveredPool> {
    let topics = log.topics();
    if topics.len() < 3 {
        return None;
    }
    let data = log.data().data.as_ref();
    if data.len() < 32 {
        return None;
    }

    let token0 = Address::from_slice(&topics[1].0[12..32]);
    let token1 = Address::from_slice(&topics[2].0[12..32]);
    let pair = Address::from_slice(&data[12..32]);

    if pair.is_zero() || token0.is_zero() || token1.is_zero() {
        return None;
    }

    Some(DiscoveredPool {
        pool_address: pair,
        pool_type: if factory.pool_type == POOL_TYPE_SOLIDLY {
            PoolType::Solidly
        } else {
            PoolType::V2
        },
        token0,
        token1,
        decimals0: 18, // placeholder, resolved later
        decimals1: 18,
        fee: factory.default_fee_bps,
        is_stable: false,
        is_ramses_cl: false,
        is_algebra: false,
        dex_name: factory.name.to_string(),
    })
}

/// Decode PoolCreated event (V3 factories).
/// PoolCreated(address indexed token0, address indexed token1, uint24 indexed fee, int24 tickSpacing, address pool)
fn decode_pool_created_v3(
    log: &alloy::rpc::types::Log,
    factory: &DexConfig,
) -> Option<DiscoveredPool> {
    let topics = log.topics();
    if topics.len() < 4 {
        return None;
    }
    let data = log.data().data.as_ref();
    if data.len() < 64 {
        return None;
    }

    let token0 = Address::from_slice(&topics[1].0[12..32]);
    let token1 = Address::from_slice(&topics[2].0[12..32]);
    // topics[3] = fee (uint24, padded to 32 bytes)
    let fee = u32::from_be_bytes([
        topics[3].0[28],
        topics[3].0[29],
        topics[3].0[30],
        topics[3].0[31],
    ]);
    // data[32..64] = pool address
    let pool = Address::from_slice(&data[44..64]);

    if pool.is_zero() || token0.is_zero() || token1.is_zero() {
        return None;
    }

    Some(DiscoveredPool {
        pool_address: pool,
        pool_type: PoolType::V3,
        token0,
        token1,
        decimals0: 18,
        decimals1: 18,
        fee,
        is_stable: false,
        is_ramses_cl: factory.is_ramses_cl,
        is_algebra: false,
        dex_name: factory.name.to_string(),
    })
}

/// Decode Algebra Pool event.
/// Pool(address indexed token0, address indexed token1, address pool)
fn decode_algebra_pool(
    log: &alloy::rpc::types::Log,
    factory: &DexConfig,
) -> Option<DiscoveredPool> {
    let topics = log.topics();
    if topics.len() < 3 {
        return None;
    }
    let data = log.data().data.as_ref();
    if data.len() < 32 {
        return None;
    }

    let token0 = Address::from_slice(&topics[1].0[12..32]);
    let token1 = Address::from_slice(&topics[2].0[12..32]);
    let pool = Address::from_slice(&data[12..32]);

    if pool.is_zero() || token0.is_zero() || token1.is_zero() {
        return None;
    }

    Some(DiscoveredPool {
        pool_address: pool,
        pool_type: PoolType::Algebra,
        token0,
        token1,
        decimals0: 18,
        decimals1: 18,
        fee: 3000, // dynamic, will be resolved on first scan
        is_stable: false,
        is_ramses_cl: false,
        is_algebra: true,
        dex_name: factory.name.to_string(),
    })
}
