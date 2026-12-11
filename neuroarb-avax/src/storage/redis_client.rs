use alloy::primitives::Address;
use eyre::Result;
use parking_lot::Mutex;
use redis::aio::ConnectionManager;
use redis::AsyncCommands;
use rust_decimal::Decimal;
use serde_json::json;
use std::collections::HashMap;
use std::sync::Arc;
use tokio::time::{interval, Duration};
use tracing::{debug, error, info};

use crate::config::RedisConfig;
use crate::types::{PoolInfo, PoolType, ReserveData};

/// Redis client with write-coalescing buffer (matches Go implementation).
pub struct RedisClient {
    conn: ConnectionManager,
    prefix: String,
    buffer: Arc<Mutex<HashMap<String, (String, u64)>>>, // key -> (value, ttl_seconds)
    flush_interval_ms: u64,
}

impl RedisClient {
    pub async fn new(config: &RedisConfig) -> Result<Self> {
        let client = redis::Client::open(config.url.as_str())?;
        let conn = ConnectionManager::new(client).await?;

        // Log host only — URL may contain password
        let safe_url = config.url.split('@').last().unwrap_or(&config.url);
        info!(host = safe_url, "Redis connected");

        Ok(Self {
            conn,
            prefix: config.key_prefix.clone(),
            buffer: Arc::new(Mutex::new(HashMap::new())),
            flush_interval_ms: config.flush_interval_ms,
        })
    }

    /// Start the background flush loop.
    pub fn start_flush_loop(self: &Arc<Self>) {
        let this = Arc::clone(self);
        tokio::spawn(async move {
            let mut tick = interval(Duration::from_millis(this.flush_interval_ms));
            loop {
                tick.tick().await;
                if let Err(e) = this.flush().await {
                    error!(error = %e, "Redis flush failed");
                }
            }
        });
    }

    /// Buffer a key-value pair for coalesced write.
    /// Maximum buffer size to prevent unbounded memory growth during Redis outages.
    const MAX_BUFFER_SIZE: usize = 10_000;

    pub fn buffer_set(&self, key: &str, value: String, ttl_seconds: u64) {
        let full_key = format!("{}{}", self.prefix, key);
        let mut buf = self.buffer.lock();
        if buf.len() >= Self::MAX_BUFFER_SIZE {
            return; // Drop writes to prevent OOM during prolonged Redis outage
        }
        buf.insert(full_key, (value, ttl_seconds));
    }

    /// Flush all buffered writes via Redis pipeline.
    /// On failure, re-inserts entries back into the buffer so they are retried next flush.
    async fn flush(&self) -> Result<()> {
        let entries: Vec<(String, String, u64)> = {
            let mut buf = self.buffer.lock();
            if buf.is_empty() {
                return Ok(());
            }
            buf.drain().map(|(k, (v, ttl))| (k, v, ttl)).collect()
        };

        let mut pipe = redis::pipe();
        for (key, value, ttl) in &entries {
            pipe.cmd("SET")
                .arg(key)
                .arg(value)
                .arg("EX")
                .arg(*ttl as usize);
        }

        match pipe.query_async::<()>(&mut self.conn.clone()).await {
            Ok(()) => Ok(()),
            Err(e) => {
                // Re-insert failed entries back into buffer for retry on next flush.
                // Use or_insert to avoid overwriting newer values that may have been
                // buffered while the flush was in progress.
                let mut buf = self.buffer.lock();
                for (key, value, ttl) in entries {
                    buf.entry(key).or_insert((value, ttl));
                }
                Err(e.into())
            }
        }
    }

    /// Direct get (no buffer).
    pub async fn get(&self, key: &str) -> Result<Option<String>> {
        let full_key = format!("{}{}", self.prefix, key);
        let val: Option<String> = self.conn.clone().get(&full_key).await?;
        Ok(val)
    }

    /// Write price data for Avalanche pool.
    /// Key format matches Go exactly: neuroarb:price:avalanche:{token0}_{token1}_{dex}
    /// Tokens are lowercase, alphabetically ordered.
    pub fn write_price(&self, pool: &PoolInfo, reserves: &ReserveData, price: Decimal) {
        let (t0, t1) = order_tokens(pool.token0, pool.token1);
        let key = format!(
            "price:avalanche:{}_{}_{}",
            format!("{}", t0).to_lowercase(),
            format!("{}", t1).to_lowercase(),
            pool.dex_name,
        );

        let value = json!({
            "price": price.to_string(),
            "reserve0": reserves.reserve0.to_string(),
            "reserve1": reserves.reserve1.to_string(),
            "pool": format!("{}", pool.pool),
            "dex": pool.dex_name,
            "block": reserves.block_number,
            "timestamp": chrono::Utc::now().timestamp(),
        });

        self.buffer_set(&key, value.to_string(), 30);
    }

    /// Write reserve data for Avalanche pool.
    /// Key format: neuroarb:reserves:avalanche:{dex}_{token0}_{token1}
    pub fn write_reserves(&self, pool: &PoolInfo, reserves: &ReserveData) {
        let (t0, t1) = order_tokens(pool.token0, pool.token1);
        let key = format!(
            "reserves:avalanche:{}_{}_{}",
            pool.dex_name,
            format!("{}", t0).to_lowercase(),
            format!("{}", t1).to_lowercase(),
        );

        let value = match pool.pool_type {
            PoolType::UniswapV2 | PoolType::Solidly | PoolType::BalancerV3 | PoolType::Fluid => {
                json!({
                    "reserve0": reserves.reserve0.to_string(),
                    "reserve1": reserves.reserve1.to_string(),
                    "pool": format!("{}", pool.pool),
                    "type": pool.pool_type as u8,
                    "fee": pool.fee,
                    "block": reserves.block_number,
                })
            }
            PoolType::UniswapV3 | PoolType::Algebra => {
                json!({
                    "sqrtPriceX96": reserves.sqrt_price_x96.to_string(),
                    "tick": reserves.tick,
                    "liquidity": reserves.liquidity.to_string(),
                    "pool": format!("{}", pool.pool),
                    "type": pool.pool_type as u8,
                    "fee": pool.fee,
                    "block": reserves.block_number,
                })
            }
            PoolType::TraderJoeLB => {
                json!({
                    "reserveX": reserves.reserve_x.to_string(),
                    "reserveY": reserves.reserve_y.to_string(),
                    "activeId": reserves.active_id,
                    "binStep": reserves.bin_step,
                    "pool": format!("{}", pool.pool),
                    "type": pool.pool_type as u8,
                    "block": reserves.block_number,
                })
            }
        };

        self.buffer_set(&key, value.to_string(), 30);
    }
}

/// Order two addresses alphabetically (lowercase) for consistent key generation.
fn order_tokens(a: Address, b: Address) -> (Address, Address) {
    let a_str = format!("{}", a).to_lowercase();
    let b_str = format!("{}", b).to_lowercase();
    if a_str <= b_str {
        (a, b)
    } else {
        (b, a)
    }
}
