use alloy::primitives::Address;
use eyre::Result;
use parking_lot::Mutex;
use redis::aio::ConnectionManager;
use redis::AsyncCommands;
use rust_decimal::Decimal;
use serde_json::json;
use std::collections::{HashMap, HashSet};
use std::str::FromStr;
use std::sync::Arc;
use tokio::time::{interval, timeout, Duration};
use tracing::{debug, error, info, warn};

/// Redis key prefix for Sonic chain.
/// Full key format: `{config.key_prefix}sonic:{suffix}`
/// Example: `neuroarb:sonic:prices:0x039e...`
const SONIC_CHAIN_PREFIX: &str = "sonic:";

/// Maximum buffer size to prevent unbounded memory growth during Redis outages.
const MAX_BUFFER_SIZE: usize = 10_000;

/// Default TTL for price keys (seconds).
const PRICE_TTL_SECS: u64 = 30;

/// Default TTL for stats keys (seconds).
const STATS_TTL_SECS: u64 = 60;

/// Default TTL for block/pending tx keys (seconds).
const BLOCK_TTL_SECS: u64 = 120;

/// Default TTL for blacklist members is indefinite (set membership, no per-member TTL).
/// The set key itself gets a long TTL for safety.
const BLACKLIST_TTL_SECS: u64 = 86400;

/// Timeout for individual Redis operations.
const REDIS_OP_TIMEOUT: Duration = Duration::from_millis(500);

/// Redis client with write-coalescing buffer for the Sonic arbitrage bot.
/// Matches the Go backend Redis key format for compatibility with the shared frontend.
///
/// Architecture:
/// - Writes are buffered in memory and flushed via pipeline at configurable intervals.
/// - Reads bypass the buffer and go directly to Redis.
/// - A background flush loop runs as a tokio task.
/// - The `neuroarb:sonic:events` channel is used for pub/sub to the frontend.
pub struct RedisClient {
    conn: ConnectionManager,
    /// Full prefix: e.g. "neuroarb:sonic:"
    prefix: String,
    /// Write-coalescing buffer: key -> (value, ttl_seconds).
    buffer: Arc<Mutex<HashMap<String, (String, u64)>>>,
    /// Flush interval from config.
    flush_interval_ms: u64,
    /// Pub/sub channel name for real-time events.
    events_channel: String,
}

impl RedisClient {
    /// Create a new RedisClient from config.
    /// Connects via connection-manager which handles auto-reconnect.
    pub async fn new(url: &str, key_prefix: &str, flush_interval_ms: u64) -> Result<Self> {
        let client =
            redis::Client::open(url).map_err(|e| eyre::eyre!("Redis client open failed: {}", e))?;

        let conn = ConnectionManager::new(client)
            .await
            .map_err(|e| eyre::eyre!("Redis connection manager failed: {}", e))?;

        let prefix = format!("{}{}", key_prefix, SONIC_CHAIN_PREFIX);
        let events_channel = format!("{}events", prefix);

        // Log host only — URL may contain password
        let safe_url = url.split('@').last().unwrap_or(url);
        info!(host = safe_url, prefix = %prefix, "Redis connected for Sonic");

        Ok(Self {
            conn,
            prefix,
            buffer: Arc::new(Mutex::new(HashMap::new())),
            flush_interval_ms,
            events_channel,
        })
    }

    /// Start the background flush loop. Must be called after creation.
    /// The loop runs until the task is dropped.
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

    //  WRITE METHODS (buffered)

    /// Set a token price in Redis.
    /// Key: `neuroarb:sonic:prices:{token_address_lowercase}`
    /// Value: JSON with price, timestamp.
    pub fn set_price(&self, token: Address, price_usd: &Decimal, block_number: u64) {
        let key = format!("prices:{}", format!("{:?}", token).to_lowercase());
        let value = json!({
            "price": price_usd.to_string(),
            "block": block_number,
            "timestamp": chrono::Utc::now().timestamp(),
            "chain": "sonic",
        });
        self.buffer_set(&key, value.to_string(), PRICE_TTL_SECS);
    }

    /// Set executor stats in Redis and publish to the events channel.
    /// Key: `neuroarb:sonic:stats`
    /// Also publishes to `neuroarb:sonic:events` for frontend real-time updates.
    pub fn set_stats(&self, stats_json: &str) {
        self.buffer_set("stats", stats_json.to_string(), STATS_TTL_SECS);
        // Publish to events channel in background (non-blocking)
        let conn = self.conn.clone();
        let channel = self.events_channel.clone();
        let msg = stats_json.to_string();
        tokio::spawn(async move {
            let result: Result<(), _> = timeout(REDIS_OP_TIMEOUT, async {
                let mut c = conn;
                redis::cmd("PUBLISH")
                    .arg(&channel)
                    .arg(&msg)
                    .query_async::<()>(&mut c)
                    .await
                    .map_err(|e| eyre::eyre!("Redis PUBLISH failed: {}", e))?;
                Ok(())
            })
            .await
            .unwrap_or_else(|_| Err(eyre::eyre!("Redis PUBLISH timeout")));

            if let Err(e) = result {
                debug!(error = %e, "Redis publish to events channel failed");
            }
        });
    }

    /// Set the latest processed block number.
    /// Key: `neuroarb:sonic:block`
    pub fn set_block(&self, block_number: u64) {
        self.buffer_set("block", block_number.to_string(), BLOCK_TTL_SECS);
    }

    /// Set the current pending TX hash (being tracked for receipt).
    /// Key: `neuroarb:sonic:pending_tx`
    pub fn set_pending_tx(&self, tx_hash: &str) {
        self.buffer_set("pending_tx", tx_hash.to_string(), BLOCK_TTL_SECS);
    }

    //  READ METHODS (direct, no buffer)

    /// Get a token price from Redis.
    /// Returns None if key doesn't exist or on error.
    pub async fn get_price(&self, token: Address) -> Result<Option<Decimal>> {
        let key = format!(
            "{}prices:{}",
            self.prefix,
            format!("{:?}", token).to_lowercase()
        );

        let result = timeout(REDIS_OP_TIMEOUT, async {
            let val: Option<String> = self
                .conn
                .clone()
                .get(&key)
                .await
                .map_err(|e| eyre::eyre!("Redis GET price failed: {}", e))?;

            match val {
                Some(json_str) => {
                    let parsed: serde_json::Value = serde_json::from_str(&json_str)
                        .map_err(|e| eyre::eyre!("Redis price JSON parse failed: {}", e))?;
                    let price_str = parsed
                        .get("price")
                        .and_then(|v| v.as_str())
                        .ok_or_else(|| eyre::eyre!("Redis price JSON missing 'price' field"))?;
                    let price = Decimal::from_str(price_str)
                        .map_err(|e| eyre::eyre!("Redis price decimal parse failed: {}", e))?;
                    Ok(Some(price))
                }
                None => Ok(None),
            }
        })
        .await;

        match result {
            Ok(inner) => inner,
            Err(_) => {
                warn!("Redis GET price timeout for {}", format!("{:?}", token));
                Ok(None)
            }
        }
    }

    /// Get all blacklisted token addresses from the blacklist set.
    /// Key: `neuroarb:sonic:blacklist` (Redis SET)
    pub async fn get_blacklist(&self) -> Result<HashSet<String>> {
        let key = format!("{}blacklist", self.prefix);

        let result = timeout(REDIS_OP_TIMEOUT, async {
            let members: Vec<String> = self
                .conn
                .clone()
                .smembers(&key)
                .await
                .map_err(|e| eyre::eyre!("Redis SMEMBERS blacklist failed: {}", e))?;
            Ok(members.into_iter().collect::<HashSet<String>>())
        })
        .await;

        match result {
            Ok(inner) => inner,
            Err(_) => {
                warn!("Redis SMEMBERS blacklist timeout");
                Ok(HashSet::new())
            }
        }
    }

    /// Add a token address to the persistent blacklist set.
    /// Key: `neuroarb:sonic:blacklist` (Redis SET)
    pub async fn add_to_blacklist(&self, token_address: &str) -> Result<()> {
        let key = format!("{}blacklist", self.prefix);

        let result = timeout(REDIS_OP_TIMEOUT, async {
            let mut conn = self.conn.clone();
            let _: () = conn
                .sadd(&key, token_address)
                .await
                .map_err(|e| eyre::eyre!("Redis SADD blacklist failed: {}", e))?;
            let _: () = conn
                .expire(&key, BLACKLIST_TTL_SECS as i64)
                .await
                .map_err(|e| eyre::eyre!("Redis EXPIRE blacklist failed: {}", e))?;
            Ok(())
        })
        .await;

        match result {
            Ok(inner) => inner,
            Err(_) => {
                warn!(token = token_address, "Redis SADD blacklist timeout");
                Err(eyre::eyre!("Redis SADD blacklist timeout"))
            }
        }
    }

    /// Get a raw string value by key suffix (without prefix).
    pub async fn get(&self, key_suffix: &str) -> Result<Option<String>> {
        let full_key = format!("{}{}", self.prefix, key_suffix);

        let result = timeout(REDIS_OP_TIMEOUT, async {
            let val: Option<String> = self
                .conn
                .clone()
                .get(&full_key)
                .await
                .map_err(|e| eyre::eyre!("Redis GET failed for {}: {}", full_key, e))?;
            Ok(val)
        })
        .await;

        match result {
            Ok(inner) => inner,
            Err(_) => {
                warn!(key = full_key, "Redis GET timeout");
                Ok(None)
            }
        }
    }

    //  BUFFER INTERNALS

    /// Buffer a key-value pair for coalesced write.
    /// Key suffix is prefixed with the full chain prefix automatically.
    fn buffer_set(&self, key_suffix: &str, value: String, ttl_seconds: u64) {
        let full_key = format!("{}{}", self.prefix, key_suffix);
        let mut buf = self.buffer.lock();
        if buf.len() >= MAX_BUFFER_SIZE {
            // Drop writes to prevent OOM during prolonged Redis outage
            return;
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

        let count = entries.len();
        let mut pipe = redis::pipe();
        for (key, value, ttl) in &entries {
            pipe.cmd("SET")
                .arg(key)
                .arg(value)
                .arg("EX")
                .arg(*ttl as usize);
        }

        match timeout(
            Duration::from_secs(2),
            pipe.query_async::<()>(&mut self.conn.clone()),
        )
        .await
        {
            Ok(Ok(())) => {
                debug!(keys = count, "Redis flush completed");
                Ok(())
            }
            Ok(Err(e)) => {
                // Re-insert failed entries back into buffer for retry on next flush.
                let mut buf = self.buffer.lock();
                for (key, value, ttl) in entries {
                    buf.entry(key).or_insert((value, ttl));
                }
                Err(eyre::eyre!("Redis pipeline flush failed: {}", e))
            }
            Err(_) => {
                // Timeout — re-insert for retry
                let mut buf = self.buffer.lock();
                for (key, value, ttl) in entries {
                    buf.entry(key).or_insert((value, ttl));
                }
                Err(eyre::eyre!("Redis pipeline flush timed out"))
            }
        }
    }
}
