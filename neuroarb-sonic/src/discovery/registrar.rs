use alloy::primitives::{Address, Bytes, U256};
use alloy::sol_types::SolCall;
use dashmap::DashSet;
use eyre::Result;
use std::collections::HashMap;
use std::str::FromStr;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Instant;
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;
use tracing::{debug, error, info, warn};

use crate::chain::client::*;
use crate::chain::events::EventProcessor;
use crate::config::DiscoveryConfig;
use crate::graph::SonicGraph;
use crate::state::SharedState;
use crate::types::{PoolInfo, PoolType, ReserveData};

use super::types::DiscoveredPool;

/// Drains the discovery channel, batches pools, registers on-chain,
/// and integrates into live state.
pub async fn run_registration_loop(
    client: Arc<EvmClient>,
    config: DiscoveryConfig,
    contract_address: Address,
    state: Arc<SharedState>,
    graph: Arc<SonicGraph>,
    event_processor: Arc<EventProcessor>,
    mut rx: mpsc::Receiver<Vec<DiscoveredPool>>,
    cancel: CancellationToken,
    known_pools: Arc<DashSet<Address>>,
) {
    let batch_size = config.register_batch_size as usize;
    let cooldown = tokio::time::Duration::from_millis(config.cooldown_between_batches_ms);
    let retry_count = config.register_retry_count;
    let debounce = tokio::time::Duration::from_millis(config.graph_rebuild_debounce_ms);

    let mut pending: Vec<DiscoveredPool> = Vec::new();
    let mut last_graph_rebuild = Instant::now();

    info!(
        "[DISCOVERY] Registration loop started (batch_size={}, cooldown={}ms)",
        batch_size, config.cooldown_between_batches_ms
    );

    loop {
        // Drain channel or wait with timeout
        let timeout = tokio::time::sleep(tokio::time::Duration::from_secs(5));
        tokio::select! {
            _ = cancel.cancelled() => {
                // Register any remaining pending pools before exit
                if !pending.is_empty() {
                    let _ = register_batch(
                        &client, &config, contract_address, &state, &graph,
                        &event_processor, &mut pending, &known_pools,
                    ).await;
                }
                return;
            }
            pools = rx.recv() => {
                match pools {
                    Some(new_pools) => {
                        pending.extend(new_pools);
                    }
                    None => return, // Channel closed
                }
            }
            _ = timeout => {} // Timeout, check if we have pending pools
        }

        // Register when we have enough pools or timeout triggered
        if pending.len() >= batch_size || (!pending.is_empty() && pending.len() < batch_size) {
            match register_batch(
                &client,
                &config,
                contract_address,
                &state,
                &graph,
                &event_processor,
                &mut pending,
                &known_pools,
            )
            .await
            {
                Ok(count) if count > 0 => {
                    info!(
                        registered = count,
                        "[DISCOVERY] Batch registered successfully"
                    );

                    // Debounced graph rebuild
                    if last_graph_rebuild.elapsed() >= debounce {
                        rebuild_graph(&state, &graph);
                        last_graph_rebuild = Instant::now();
                    }

                    tokio::time::sleep(cooldown).await;
                }
                Ok(_) => {}
                Err(e) => {
                    warn!(error = %e, "[DISCOVERY] Batch registration failed");
                    tokio::time::sleep(cooldown).await;
                }
            }
        }
    }
}

/// Register a batch of discovered pools on-chain.
/// Removes successfully registered pools from `pending`.
async fn register_batch(
    client: &Arc<EvmClient>,
    config: &DiscoveryConfig,
    contract_address: Address,
    state: &Arc<SharedState>,
    graph: &Arc<SonicGraph>,
    event_processor: &Arc<EventProcessor>,
    pending: &mut Vec<DiscoveredPool>,
    known_pools: &Arc<DashSet<Address>>,
) -> Result<u32> {
    if pending.is_empty() {
        return Ok(0);
    }

    let batch_size = config.register_batch_size as usize;
    let batch: Vec<DiscoveredPool> = pending.drain(..pending.len().min(batch_size)).collect();

    // Get current pool count before registration
    let old_count = {
        let count_call = getPoolCountCall {}.abi_encode();
        let result = client
            .eth_call(contract_address, Bytes::from(count_call))
            .await?;
        if result.len() >= 32 {
            U256::from_be_slice(&result[..32]).to::<u64>()
        } else {
            return Err(eyre::eyre!("Failed to get pool count"));
        }
    };

    // Build RegisterPoolInfo array
    let register_infos: Vec<RegisterPoolInfo> = batch
        .iter()
        .map(|p| RegisterPoolInfo {
            pool: p.pool_address,
            poolType: p.pool_type as u8,
            token0: p.token0,
            token1: p.token1,
            decimals0: p.decimals0,
            decimals1: p.decimals1,
            fee: alloy::primitives::Uint::from(p.fee),
            active: true,
        })
        .collect();

    let pool_count = register_infos.len();

    // SAFETY: Dry-run via eth_call BEFORE sending real TX.
    // This prevents wasting gas on reverts (out of gas, duplicate pools, etc.)
    let calldata = if register_infos.len() == 1 {
        use alloy::sol_types::SolCall;
        registerPoolCall {
            info: register_infos[0].clone(),
        }
        .abi_encode()
    } else {
        use alloy::sol_types::SolCall;
        registerPoolBatchCall {
            infos: register_infos.clone(),
        }
        .abi_encode()
    };

    match client
        .eth_call(contract_address, Bytes::from(calldata))
        .await
    {
        Ok(_) => {
            info!(
                count = pool_count,
                "[DISCOVERY] Dry-run OK, sending real TX"
            );
        }
        Err(e) => {
            warn!(count = pool_count, error = %e, "[DISCOVERY] Dry-run REVERTED — skipping batch to save gas");
            // Don't retry — these pools likely have issues (duplicates, zero address, etc.)
            return Ok(0);
        }
    }

    // Send real TX
    let tx_hash = match client
        .register_pool_batch(contract_address, register_infos.clone())
        .await
    {
        Ok(hash) => hash,
        Err(e) => {
            warn!(error = %e, "[DISCOVERY] TX send failed");
            // Put pools back for retry
            pending.extend(batch);
            return Ok(0);
        }
    };

    info!(tx = %tx_hash, "[DISCOVERY] Registration TX sent, waiting for confirmation");

    // Wait for receipt
    match wait_for_receipt(client, tx_hash).await {
        Ok(true) => {
            info!(tx = %tx_hash, count = pool_count, "[DISCOVERY] Registration confirmed on-chain");
            integrate_new_pools(
                client,
                contract_address,
                old_count,
                state,
                event_processor,
                &batch,
                known_pools,
            )
            .await;
            Ok(pool_count as u32)
        }
        Ok(false) => {
            warn!(tx = %tx_hash, "[DISCOVERY] Registration TX reverted");
            // Put pools back for retry
            pending.extend(batch);
            Ok(0)
        }
        Err(e) => {
            warn!(tx = %tx_hash, error = %e, "[DISCOVERY] Receipt polling failed");
            Ok(0)
        }
    }
}

/// Integrate newly registered pools into live state.
async fn integrate_new_pools(
    client: &Arc<EvmClient>,
    contract_address: Address,
    old_count: u64,
    state: &Arc<SharedState>,
    event_processor: &Arc<EventProcessor>,
    batch: &[DiscoveredPool],
    known_pools: &Arc<DashSet<Address>>,
) {
    // Get new pool count
    let new_count = match get_pool_count(client, contract_address).await {
        Ok(c) => c,
        Err(e) => {
            warn!(error = %e, "[DISCOVERY] Failed to get new pool count");
            return;
        }
    };

    if new_count <= old_count {
        return;
    }

    // Fetch new pool data from contract
    let indices: Vec<U256> = (old_count..new_count).map(U256::from).collect();
    let batch_call = getPoolBatchCall { indices }.abi_encode();

    let new_pools = match client
        .eth_call(contract_address, Bytes::from(batch_call))
        .await
    {
        Ok(data) => match getPoolBatchCall::abi_decode_returns(&data) {
            Ok(decoded) => decoded,
            Err(e) => {
                warn!(error = %e, "[DISCOVERY] Failed to decode getPoolBatch result");
                return;
            }
        },
        Err(e) => {
            warn!(error = %e, "[DISCOVERY] Failed to fetch new pools from contract");
            return;
        }
    };

    // Prepare all pool data BEFORE acquiring any locks to avoid deadlock.
    // Main thread takes read locks in order reserves→pools; taking multiple
    // write locks simultaneously caused ABBA deadlock (see incident 2026-03-24).
    let mut prepared: Vec<(u64, PoolInfo)> = Vec::new();
    let mut event_pairs: Vec<(Address, u64)> = Vec::new();

    for (i, cp) in new_pools.iter().enumerate() {
        let idx = old_count + i as u64;
        let pool_type = match PoolType::from_u8(cp.poolType) {
            Some(pt) => pt,
            None => continue,
        };

        let disc = batch.iter().find(|p| p.pool_address == cp.pool);

        let pool_info = PoolInfo {
            index: idx,
            pool_type,
            pool: cp.pool,
            token0: cp.token0,
            token1: cp.token1,
            decimals0: cp.decimals0,
            decimals1: cp.decimals1,
            fee: cp.fee.to::<u32>(),
            active: cp.active,
            is_stable: disc.map(|d| d.is_stable).unwrap_or(false),
            is_ramses_cl: disc.map(|d| d.is_ramses_cl).unwrap_or(false),
            is_algebra: disc.map(|d| d.is_algebra).unwrap_or(false),
            dex_name: disc
                .map(|d| d.dex_name.clone())
                .unwrap_or_else(|| "unknown".to_string()),
        };

        state.pool_addr_to_index.insert(cp.pool, idx);
        known_pools.insert(cp.pool);
        event_pairs.push((cp.pool, idx));
        prepared.push((idx, pool_info));
    }

    // Insert into each collection with individual short-lived locks.
    // Lock ordering: reserves → pools → pool_list → pool_map
    // (matches main-thread read ordering to prevent deadlock).
    {
        let mut reserves_w = state.reserves.write();
        for (idx, _) in &prepared {
            reserves_w.insert(*idx, ReserveData::new(*idx));
        }
    }
    {
        let mut pools_w = state.pools.write();
        for (idx, info) in &prepared {
            pools_w.insert(*idx, info.clone());
        }
    }
    {
        let mut plist_w = state.pool_list.write();
        let mut pmap_w = state.pool_map.write();
        for (idx, info) in prepared {
            let pos = plist_w.len();
            plist_w.push(info);
            pmap_w.insert(idx, pos);
        }
    }

    // Add to event processor for real-time event listening
    if !event_pairs.is_empty() {
        event_processor.add_pools(&event_pairs);
        info!(
            count = event_pairs.len(),
            "[DISCOVERY] Integrated new pools into live state"
        );
    }
}

/// Simple receipt polling.
async fn wait_for_receipt(
    client: &Arc<EvmClient>,
    tx_hash: alloy::primitives::FixedBytes<32>,
) -> Result<bool> {
    use alloy::providers::Provider;

    let provider = client.http_provider();
    let deadline = tokio::time::Instant::now() + tokio::time::Duration::from_secs(60);

    loop {
        if tokio::time::Instant::now() > deadline {
            return Err(eyre::eyre!("Receipt timeout after 60s"));
        }

        match provider.get_transaction_receipt(tx_hash).await? {
            Some(receipt) => {
                return Ok(receipt.status());
            }
            None => {
                tokio::time::sleep(tokio::time::Duration::from_millis(500)).await;
            }
        }
    }
}

async fn get_pool_count(client: &Arc<EvmClient>, contract: Address) -> Result<u64> {
    let calldata = getPoolCountCall {}.abi_encode();
    let result = client.eth_call(contract, Bytes::from(calldata)).await?;
    if result.len() >= 32 {
        Ok(U256::from_be_slice(&result[..32]).to::<u64>())
    } else {
        Err(eyre::eyre!("Invalid getPoolCount response"))
    }
}

fn rebuild_graph(state: &Arc<SharedState>, graph: &Arc<SonicGraph>) {
    let pools = state.pool_list.read().clone();
    let bl_set = state.blacklist.permanent_addresses();
    let base_tokens = state.flashable_base_for_graph.read().clone();
    let base_override = if base_tokens.is_empty() {
        None
    } else {
        Some(base_tokens.as_slice())
    };
    graph.build_from_pools_with_base(&pools, Some(&bl_set), base_override);
    info!(
        routes = graph.route_count(),
        "[DISCOVERY] Graph rebuilt with new pools"
    );
}
