use clickhouse::Client;
use eyre::Result;
use parking_lot::Mutex;
use std::collections::VecDeque;
use std::sync::Arc;
use tokio::time::{interval, Duration};
use tracing::{debug, error, info, warn};

/// Default batch flush interval (milliseconds).
const DEFAULT_FLUSH_INTERVAL_MS: u64 = 5000;

/// Maximum buffer size before force-flush to prevent unbounded memory growth.
const MAX_BUFFER_SIZE: usize = 5000;

/// ClickHouse client for Sonic trade history, opportunity logging, and scanner stats.
///
/// Architecture:
/// - Writes are buffered in memory and batch-flushed at configurable intervals.
/// - Tables are created on startup (idempotent CREATE IF NOT EXISTS).
/// - All operations are async with proper error handling (no panics in production).
pub struct ClickHouseClient {
    client: Client,
    /// Buffered trade records awaiting flush.
    trade_buffer: Arc<Mutex<VecDeque<TradeRecord>>>,
    /// Buffered opportunity records awaiting flush.
    opp_buffer: Arc<Mutex<VecDeque<OpportunityRecord>>>,
    /// Buffered scanner stats records awaiting flush.
    stats_buffer: Arc<Mutex<VecDeque<ScannerStatsRecord>>>,
    /// Flush interval in milliseconds.
    flush_interval_ms: u64,
}

impl ClickHouseClient {
    /// Create a new ClickHouseClient from config parameters.
    pub fn new(url: &str, database: &str, username: &str, password: &str) -> Result<Self> {
        let client = Client::default()
            .with_url(url)
            .with_database(database)
            .with_user(username)
            .with_password(password);

        info!(url = url, db = database, "ClickHouse configured for Sonic");

        Ok(Self {
            client,
            trade_buffer: Arc::new(Mutex::new(VecDeque::new())),
            opp_buffer: Arc::new(Mutex::new(VecDeque::new())),
            stats_buffer: Arc::new(Mutex::new(VecDeque::new())),
            flush_interval_ms: DEFAULT_FLUSH_INTERVAL_MS,
        })
    }

    /// Ensure all required tables exist. Idempotent — safe to call on every startup.
    /// Creates sonic_trades, sonic_opportunities, and sonic_scanner_stats tables.
    pub async fn ensure_tables(&self) -> Result<()> {
        // sonic_trades — INSERT on every execution attempt
        self.client
            .query(
                "CREATE TABLE IF NOT EXISTS sonic_trades (
                    timestamp DateTime64(3),
                    block_number UInt64,
                    tx_hash String,
                    route String,
                    flash_token String,
                    flash_amount String,
                    expected_profit_usd String,
                    actual_profit_usd String,
                    gas_used UInt64,
                    gas_price_gwei String,
                    status Enum8('sent'=0, 'confirmed'=1, 'reverted'=2, 'timeout'=3),
                    revert_reason String DEFAULT '',
                    latency_ms UInt32
                ) ENGINE = MergeTree()
                ORDER BY (timestamp, block_number)",
            )
            .execute()
            .await
            .map_err(|e| eyre::eyre!("ClickHouse create sonic_trades failed: {}", e))?;

        // sonic_opportunities — INSERT for every profitable opportunity found
        self.client
            .query(
                "CREATE TABLE IF NOT EXISTS sonic_opportunities (
                    timestamp DateTime64(3),
                    block_number UInt64,
                    route String,
                    flash_token String,
                    profit_usd String,
                    gas_cost_usd String,
                    flash_source String,
                    executed Boolean DEFAULT false
                ) ENGINE = MergeTree()
                ORDER BY (timestamp, block_number)",
            )
            .execute()
            .await
            .map_err(|e| eyre::eyre!("ClickHouse create sonic_opportunities failed: {}", e))?;

        // sonic_scanner_stats — INSERT every 60s
        self.client
            .query(
                "CREATE TABLE IF NOT EXISTS sonic_scanner_stats (
                    timestamp DateTime64(3),
                    block_number UInt64,
                    total_pools UInt32,
                    active_pools UInt32,
                    total_routes UInt32,
                    scan_duration_ms UInt32,
                    opportunities_found UInt32,
                    mempool_txs_seen UInt64,
                    mempool_triggers UInt64
                ) ENGINE = MergeTree()
                ORDER BY timestamp",
            )
            .execute()
            .await
            .map_err(|e| eyre::eyre!("ClickHouse create sonic_scanner_stats failed: {}", e))?;

        info!("ClickHouse Sonic tables verified");
        Ok(())
    }

    /// Start the background batch flush loop. Must be called after creation.
    pub fn start_flush_loop(self: &Arc<Self>) {
        let this = Arc::clone(self);
        tokio::spawn(async move {
            let mut tick = interval(Duration::from_millis(this.flush_interval_ms));
            loop {
                tick.tick().await;
                if let Err(e) = this.flush_all().await {
                    error!(error = %e, "ClickHouse flush failed");
                }
            }
        });
    }

    //  QUERY METHODS

    /// Get recent trades from ClickHouse (last N, ordered by timestamp desc).
    pub async fn get_recent_trades(&self, limit: u32) -> Result<Vec<TradeQueryRow>> {
        let query = format!(
            "SELECT timestamp, block_number, tx_hash, route, flash_token, \
             expected_profit_usd, actual_profit_usd, gas_used, status, revert_reason \
             FROM sonic_trades ORDER BY timestamp DESC LIMIT {}",
            limit
        );
        let rows = self
            .client
            .query(&query)
            .fetch_all::<TradeQueryRow>()
            .await
            .map_err(|e| eyre::eyre!("ClickHouse query sonic_trades failed: {}", e))?;
        Ok(rows)
    }

    /// Get trade summary stats from ClickHouse (all time).
    pub async fn get_trade_summary(&self) -> Result<TradeSummary> {
        let row = self
            .client
            .query(
                "SELECT \
                count() as total, \
                countIf(status = 'confirmed') as confirmed, \
                countIf(status = 'reverted') as reverted, \
                sumIf(toDecimal64(actual_profit_usd, 18), status = 'confirmed') as total_profit \
             FROM sonic_trades",
            )
            .fetch_one::<TradeSummary>()
            .await
            .map_err(|e| eyre::eyre!("ClickHouse trade summary failed: {}", e))?;
        Ok(row)
    }

    //  INSERT METHODS (buffered)

    /// Buffer a trade record for batch insertion.
    pub fn insert_trade(&self, record: TradeRecord) {
        let mut buf = self.trade_buffer.lock();
        if buf.len() >= MAX_BUFFER_SIZE {
            warn!("ClickHouse trade buffer full, dropping oldest entry");
            buf.pop_front();
        }
        buf.push_back(record);
    }

    /// Buffer an opportunity record for batch insertion.
    pub fn insert_opportunity(&self, record: OpportunityRecord) {
        let mut buf = self.opp_buffer.lock();
        if buf.len() >= MAX_BUFFER_SIZE {
            warn!("ClickHouse opportunity buffer full, dropping oldest entry");
            buf.pop_front();
        }
        buf.push_back(record);
    }

    /// Buffer a scanner stats record for batch insertion.
    pub fn insert_scanner_stats(&self, record: ScannerStatsRecord) {
        let mut buf = self.stats_buffer.lock();
        if buf.len() >= MAX_BUFFER_SIZE {
            warn!("ClickHouse stats buffer full, dropping oldest entry");
            buf.pop_front();
        }
        buf.push_back(record);
    }

    //  FLUSH INTERNALS

    /// Flush all buffered records to ClickHouse.
    /// Each table flushes independently — failure in one does not block others.
    async fn flush_all(&self) -> Result<()> {
        if let Err(e) = self.flush_trades().await {
            warn!(error = %e, "ClickHouse trades flush failed");
        }
        if let Err(e) = self.flush_opportunities().await {
            warn!(error = %e, "ClickHouse opportunities flush failed");
        }
        if let Err(e) = self.flush_scanner_stats().await {
            warn!(error = %e, "ClickHouse scanner_stats flush failed");
        }
        Ok(())
    }

    /// Flush buffered trade records.
    async fn flush_trades(&self) -> Result<()> {
        let records: Vec<TradeRecord> = {
            let mut buf = self.trade_buffer.lock();
            if buf.is_empty() {
                return Ok(());
            }
            buf.drain(..).collect()
        };

        let count = records.len();
        match self.write_trades_batch(&records).await {
            Ok(()) => {
                debug!(count = count, "ClickHouse flushed sonic_trades");
                Ok(())
            }
            Err(e) => {
                // Re-insert on failure for retry (prepend to front to preserve order)
                let mut buf = self.trade_buffer.lock();
                for r in records.into_iter().rev() {
                    if buf.len() < MAX_BUFFER_SIZE {
                        buf.push_front(r);
                    }
                }
                Err(eyre::eyre!("ClickHouse flush trades failed: {}", e))
            }
        }
    }

    /// Flush buffered opportunity records.
    async fn flush_opportunities(&self) -> Result<()> {
        let records: Vec<OpportunityRecord> = {
            let mut buf = self.opp_buffer.lock();
            if buf.is_empty() {
                return Ok(());
            }
            buf.drain(..).collect()
        };

        let count = records.len();
        match self.write_opportunities_batch(&records).await {
            Ok(()) => {
                debug!(count = count, "ClickHouse flushed sonic_opportunities");
                Ok(())
            }
            Err(e) => {
                let mut buf = self.opp_buffer.lock();
                for r in records.into_iter().rev() {
                    if buf.len() < MAX_BUFFER_SIZE {
                        buf.push_front(r);
                    }
                }
                Err(eyre::eyre!("ClickHouse flush opportunities failed: {}", e))
            }
        }
    }

    /// Flush buffered scanner stats records.
    async fn flush_scanner_stats(&self) -> Result<()> {
        let records: Vec<ScannerStatsRecord> = {
            let mut buf = self.stats_buffer.lock();
            if buf.is_empty() {
                return Ok(());
            }
            buf.drain(..).collect()
        };

        let count = records.len();
        match self.write_scanner_stats_batch(&records).await {
            Ok(()) => {
                debug!(count = count, "ClickHouse flushed sonic_scanner_stats");
                Ok(())
            }
            Err(e) => {
                let mut buf = self.stats_buffer.lock();
                for r in records.into_iter().rev() {
                    if buf.len() < MAX_BUFFER_SIZE {
                        buf.push_front(r);
                    }
                }
                Err(eyre::eyre!("ClickHouse flush scanner_stats failed: {}", e))
            }
        }
    }

    /// Write a batch of trade records using ClickHouse native insert.
    async fn write_trades_batch(&self, records: &[TradeRecord]) -> Result<()> {
        let mut insert = self
            .client
            .insert("sonic_trades")
            .map_err(|e| eyre::eyre!("ClickHouse insert prepare (trades) failed: {}", e))?;

        for record in records {
            insert
                .write(record)
                .await
                .map_err(|e| eyre::eyre!("ClickHouse write trade row failed: {}", e))?;
        }

        insert
            .end()
            .await
            .map_err(|e| eyre::eyre!("ClickHouse insert end (trades) failed: {}", e))?;

        Ok(())
    }

    /// Write a batch of opportunity records using ClickHouse native insert.
    async fn write_opportunities_batch(&self, records: &[OpportunityRecord]) -> Result<()> {
        let mut insert = self
            .client
            .insert("sonic_opportunities")
            .map_err(|e| eyre::eyre!("ClickHouse insert prepare (opps) failed: {}", e))?;

        for record in records {
            insert
                .write(record)
                .await
                .map_err(|e| eyre::eyre!("ClickHouse write opportunity row failed: {}", e))?;
        }

        insert
            .end()
            .await
            .map_err(|e| eyre::eyre!("ClickHouse insert end (opps) failed: {}", e))?;

        Ok(())
    }

    /// Write a batch of scanner stats records using ClickHouse native insert.
    async fn write_scanner_stats_batch(&self, records: &[ScannerStatsRecord]) -> Result<()> {
        let mut insert = self
            .client
            .insert("sonic_scanner_stats")
            .map_err(|e| eyre::eyre!("ClickHouse insert prepare (stats) failed: {}", e))?;

        for record in records {
            insert
                .write(record)
                .await
                .map_err(|e| eyre::eyre!("ClickHouse write stats row failed: {}", e))?;
        }

        insert
            .end()
            .await
            .map_err(|e| eyre::eyre!("ClickHouse insert end (stats) failed: {}", e))?;

        Ok(())
    }
}

/// Query row for reading trades back from ClickHouse.
#[derive(Debug, Clone, clickhouse::Row, serde::Deserialize, serde::Serialize)]
pub struct TradeQueryRow {
    #[serde(with = "clickhouse::serde::time::datetime64::millis")]
    pub timestamp: time::OffsetDateTime,
    pub block_number: u64,
    pub tx_hash: String,
    pub route: String,
    pub flash_token: String,
    pub expected_profit_usd: String,
    pub actual_profit_usd: String,
    pub gas_used: u64,
    pub status: String,
    pub revert_reason: String,
}

/// Aggregated trade summary from ClickHouse.
#[derive(Debug, Clone, clickhouse::Row, serde::Deserialize, serde::Serialize)]
pub struct TradeSummary {
    pub total: u64,
    pub confirmed: u64,
    pub reverted: u64,
    pub total_profit: f64,
}

/// Trade record matching ClickHouse `sonic_trades` table schema.
/// Status is stored as a string that maps to the Enum8 on insertion.
#[derive(Debug, Clone, clickhouse::Row, serde::Serialize)]
pub struct TradeRecord {
    /// Execution timestamp (millisecond precision).
    #[serde(with = "clickhouse::serde::time::datetime64::millis")]
    pub timestamp: time::OffsetDateTime,
    /// Block number at which the trade was attempted.
    pub block_number: u64,
    /// Transaction hash (0x-prefixed hex string).
    pub tx_hash: String,
    /// Human-readable route label (e.g. "wS->USDC->WETH->wS").
    pub route: String,
    /// Flash loan token address (0x-prefixed lowercase).
    pub flash_token: String,
    /// Flash loan amount as decimal string (Decimal128(18)).
    pub flash_amount: String,
    /// Expected profit in USD (Decimal64(6)).
    pub expected_profit_usd: String,
    /// Actual profit in USD after execution (Decimal64(6)). "0" if reverted/timeout.
    pub actual_profit_usd: String,
    /// Gas used by the transaction.
    pub gas_used: u64,
    /// Gas price in gwei (Decimal64(4)).
    pub gas_price_gwei: String,
    /// Execution status: "sent", "confirmed", "reverted", "timeout".
    pub status: String,
    /// Revert reason string (empty if successful).
    pub revert_reason: String,
    /// Total latency from opportunity detection to TX send (milliseconds).
    pub latency_ms: u32,
}

/// Opportunity record matching ClickHouse `sonic_opportunities` table schema.
#[derive(Debug, Clone, clickhouse::Row, serde::Serialize)]
pub struct OpportunityRecord {
    /// Detection timestamp (millisecond precision).
    #[serde(with = "clickhouse::serde::time::datetime64::millis")]
    pub timestamp: time::OffsetDateTime,
    /// Block number at which the opportunity was found.
    pub block_number: u64,
    /// Human-readable route label.
    pub route: String,
    /// Flash loan token address (0x-prefixed lowercase).
    pub flash_token: String,
    /// Estimated profit in USD (Decimal64(6)).
    pub profit_usd: String,
    /// Estimated gas cost in USD (Decimal64(6)).
    pub gas_cost_usd: String,
    /// Flash source: "beets", "aave_v3", "v3_flash", "v2_flash".
    pub flash_source: String,
    /// Whether this opportunity was actually executed.
    #[serde(rename = "executed")]
    pub executed: u8,
}

/// Scanner stats record matching ClickHouse `sonic_scanner_stats` table schema.
#[derive(Debug, Clone, clickhouse::Row, serde::Serialize)]
pub struct ScannerStatsRecord {
    /// Stats collection timestamp.
    #[serde(with = "clickhouse::serde::time::datetime64::millis")]
    pub timestamp: time::OffsetDateTime,
    /// Latest processed block number.
    pub block_number: u64,
    /// Total number of registered pools.
    pub total_pools: u32,
    /// Number of pools with active reserves.
    pub active_pools: u32,
    /// Total number of precomputed routes.
    pub total_routes: u32,
    /// Duration of the last scan cycle (milliseconds).
    pub scan_duration_ms: u32,
    /// Number of profitable opportunities found in this period.
    pub opportunities_found: u32,
    /// Total pending TX hashes seen by mempool scanner.
    pub mempool_txs_seen: u64,
    /// Number of mempool-triggered arb scans.
    pub mempool_triggers: u64,
}
