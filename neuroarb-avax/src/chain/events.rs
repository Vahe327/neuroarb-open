use alloy::primitives::{Address, B256, U256};
use alloy::providers::ProviderBuilder;
use alloy::rpc::types::Filter;
use eyre::Result;
use parking_lot::RwLock;
use std::collections::HashMap;
use std::sync::Arc;
use tracing::{debug, error, info, warn};

use crate::types::{PoolInfo, PoolType, ReserveData};

/// Event signatures (keccak256 of event signature).
/// Sync(uint112,uint112) — V2 pools
const SYNC_TOPIC: &str = "0x1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1";
/// Swap(address,uint256,uint256,uint256,uint256,address) — V2 pools
const SWAP_V2_TOPIC: &str = "0xd78ad95fa46c994b6551d0da85fc275fe613ce37657fb8d5e3d130840159d822";
/// Swap(address,address,int256,int256,uint160,uint128,int24) — V3 and Algebra pools
/// On Avalanche, Algebra/CamelotV3 uses the same Swap event signature as Uniswap V3.
/// A single topic subscription catches both V3 and Algebra events.
const SWAP_V3_TOPIC: &str = "0xc42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67";
/// TransferBatch — LB pools (bin update indicator)
const TRANSFER_BATCH_TOPIC: &str =
    "0x4a39dc06d4c0dbc64b70af90fd698a233a518aa5d07e595d983b8c0526c8f7fb";

/// Parsed reserve update from on-chain event.
pub struct ReserveUpdate {
    pub pool_address: Address,
    pub pool_index: u64,
    pub update_type: EventType,
    // V2 Sync data
    pub reserve0: Option<U256>,
    pub reserve1: Option<U256>,
    // V3 Swap data
    pub sqrt_price_x96: Option<U256>,
    pub liquidity: Option<u128>,
    pub tick: Option<i32>,
}

#[derive(Debug, Clone, Copy)]
pub enum EventType {
    Sync,
    SwapV2,
    SwapV3,
    SwapAlgebra,
    SwapLB,
}

/// Start event subscription for reserve updates.
/// Listens to Sync, Swap V2, Swap V3, Swap Algebra, and LB events via WS.
/// Updates reserves in real-time and returns changed pool indices.
pub async fn start_event_listener(
    ws_url: &str,
    pool_address_to_index: Arc<RwLock<HashMap<Address, u64>>>,
    pools: Arc<RwLock<Vec<PoolInfo>>>,
    reserves: Arc<RwLock<HashMap<u64, ReserveData>>>,
    dirty_callback: Arc<dyn Fn(&[u64]) + Send + Sync>,
) -> Result<()> {
    let provider = ProviderBuilder::new().connect(ws_url).await?;

    info!("Event listener connected via WS");

    // Build filter for all relevant event topics
    let sync_topic = B256::from_slice(&hex::decode(&SYNC_TOPIC[2..]).unwrap());
    let swap_v2_topic = B256::from_slice(&hex::decode(&SWAP_V2_TOPIC[2..]).unwrap());
    let swap_v3_topic = B256::from_slice(&hex::decode(&SWAP_V3_TOPIC[2..]).unwrap());
    let transfer_batch_topic = B256::from_slice(&hex::decode(&TRANSFER_BATCH_TOPIC[2..]).unwrap());

    // Get all pool addresses for filtering
    let pool_addresses: Vec<Address> = {
        let p = pools.read();
        p.iter().map(|pool| pool.pool).collect()
    };

    // Subscribe to logs with our pool addresses
    // We filter by event topics to catch Sync, SwapV2, SwapV3, and LB events
    // Also filter by pool addresses to reduce noise from irrelevant contracts.
    // If pool list is too large (>10000), some RPC nodes reject the filter —
    // in that case, skip address filtering and rely on the address check below.
    use alloy::providers::Provider;

    let filter = if pool_addresses.len() <= 10_000 {
        Filter::new()
            .address(pool_addresses.clone())
            .event_signature(vec![
                sync_topic,
                swap_v2_topic,
                swap_v3_topic,
                transfer_batch_topic,
            ])
    } else {
        warn!(
            pool_count = pool_addresses.len(),
            "Too many pools for address filter (>10000), filtering by topic only"
        );
        Filter::new().event_signature(vec![
            sync_topic,
            swap_v2_topic,
            swap_v3_topic,
            transfer_batch_topic,
        ])
    };

    let sub = provider.subscribe_logs(&filter).await?;
    let mut stream = sub.into_stream();

    use futures_util::StreamExt;
    while let Some(log) = stream.next().await {
        // Check if this log is from one of our pools
        let log_addr = log.address();

        let pool_idx = {
            let map = pool_address_to_index.read();
            match map.get(&log_addr) {
                Some(&idx) => idx,
                None => continue, // Not our pool
            }
        };

        // Parse based on event topic
        if log.topics().is_empty() {
            continue;
        }

        let topic0 = log.topics()[0];
        let data = log.data().data.as_ref();

        if topic0 == sync_topic {
            // Sync(uint112 reserve0, uint112 reserve1)
            if data.len() >= 64 {
                let r0 = U256::from_be_slice(&data[0..32]);
                let r1 = U256::from_be_slice(&data[32..64]);

                let mut r = reserves.write();
                if let Some(rd) = r.get_mut(&pool_idx) {
                    rd.reserve0 = r0;
                    rd.reserve1 = r1;
                    rd.last_update_ts = chrono::Utc::now().timestamp() as u64;
                }

                dirty_callback(&[pool_idx]);
                debug!(pool = %log_addr, pool_idx = pool_idx, "Sync event: r0={}, r1={}", r0, r1);
            }
        } else if topic0 == swap_v3_topic {
            // Swap V3: data contains (int256 amount0, int256 amount1, uint160 sqrtPriceX96, uint128 liquidity, int24 tick)
            if data.len() >= 160 {
                let sqrt_price = U256::from_be_slice(&data[64..96]);
                let liquidity_raw = U256::from_be_slice(&data[96..128]);
                let tick_raw = U256::from_be_slice(&data[128..160]);

                let liquidity = liquidity_raw.to::<u128>();
                // tick is int24 (signed), ABI-encoded as int256 with sign extension
                // For negative ticks, the U256 will be very large (2^256 - |tick|)
                // Extract low 32 bits and interpret as i32
                let tick = tick_raw.as_limbs()[0] as i32;

                let mut r = reserves.write();
                if let Some(rd) = r.get_mut(&pool_idx) {
                    rd.sqrt_price_x96 = sqrt_price;
                    rd.liquidity = liquidity;
                    rd.tick = tick;
                    rd.last_update_ts = chrono::Utc::now().timestamp() as u64;
                    // Update estimated V3 balances from new liquidity/price
                    if !sqrt_price.is_zero() && liquidity > 0 {
                        let q96 = U256::from(1u128) << 96;
                        rd.actual_balance0 = U256::from(liquidity) * q96 / sqrt_price;
                        rd.actual_balance1 = U256::from(liquidity) * sqrt_price / q96;
                    }
                }

                dirty_callback(&[pool_idx]);
                debug!(pool = %log_addr, pool_idx = pool_idx, "V3 Swap event: sqrtP={}", sqrt_price);
            }
        } else if topic0 == swap_v2_topic {
            // V2 Swap doesn't update reserves directly, but we mark it dirty
            // so the next scan picks up the change
            dirty_callback(&[pool_idx]);
        } else if topic0 == transfer_batch_topic {
            // LB transfer indicates bin changes
            dirty_callback(&[pool_idx]);
        }
    }

    Ok(())
}

/// Build pool address → index mapping for event listener.
pub fn build_pool_address_map(pools: &[PoolInfo]) -> HashMap<Address, u64> {
    let mut map = HashMap::new();
    for pool in pools {
        map.insert(pool.pool, pool.index);
    }
    map
}
