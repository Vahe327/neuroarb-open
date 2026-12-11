use clickhouse::Client;
use eyre::Result;
use tracing::{error, info};

use crate::config::ClickHouseConfig;

/// ClickHouse client for trade recording.
/// Matches Go's ClickHouse schema exactly (Decimal128(8) for all USD fields).
pub struct ClickHouseClient {
    client: Client,
}

impl ClickHouseClient {
    pub fn new(config: &ClickHouseConfig) -> Result<Self> {
        let client = Client::default()
            .with_url(&config.url)
            .with_database(&config.database)
            .with_user(&config.username)
            .with_password(&config.password);

        info!(
            url = config.url,
            db = config.database,
            "ClickHouse configured"
        );

        Ok(Self { client })
    }

    /// Ensure required tables exist (idempotent).
    pub async fn ensure_tables(&self) -> Result<()> {
        // trades table
        self.client
            .query(
                "CREATE TABLE IF NOT EXISTS trades (
                id String,
                chain LowCardinality(String),
                type LowCardinality(String),
                tokens Array(String),
                dexes Array(String),
                amount_in String,
                amount_out String,
                expected_out String,
                profit_usd Decimal128(8),
                gas_cost_usd Decimal128(8),
                slippage Decimal128(8),
                status LowCardinality(String),
                tx_hash String,
                timestamp DateTime64(3),
                execution_time_ms Int64,
                ai_confidence Int32,
                ai_risk_score Int32,
                error_message String DEFAULT '',
                created_at DateTime64(3) DEFAULT now64()
            ) ENGINE = MergeTree()
            ORDER BY (timestamp, chain, id)
            PARTITION BY toYYYYMM(timestamp)",
            )
            .execute()
            .await?;

        // daily_stats table
        self.client
            .query(
                "CREATE TABLE IF NOT EXISTS daily_stats (
                date Date,
                chain LowCardinality(String),
                total_trades Int32,
                profitable_trades Int32,
                total_volume_usd Decimal128(8),
                gross_profit_usd Decimal128(8),
                gas_costs_usd Decimal128(8),
                net_profit_usd Decimal128(8),
                win_rate Decimal128(8),
                created_at DateTime64(3) DEFAULT now64()
            ) ENGINE = ReplacingMergeTree(created_at)
            ORDER BY (date, chain)",
            )
            .execute()
            .await?;

        info!("ClickHouse tables verified");
        Ok(())
    }

    /// Record an executed trade.
    pub async fn record_trade(&self, trade: &TradeRecord) -> Result<()> {
        let mut insert = self.client.insert("trades")?;
        insert.write(trade).await?;
        insert.end().await?;
        Ok(())
    }

    /// Record daily stats.
    pub async fn update_daily_stats(&self, stats: &DailyStats) -> Result<()> {
        let mut insert = self.client.insert("daily_stats")?;
        insert.write(stats).await?;
        insert.end().await?;
        Ok(())
    }
}

/// Trade record matching ClickHouse `trades` table schema.
#[derive(Debug, Clone, clickhouse::Row, serde::Serialize)]
pub struct TradeRecord {
    pub id: String,
    pub chain: String,
    pub r#type: String,
    pub tokens: Vec<String>,
    pub dexes: Vec<String>,
    pub amount_in: String,
    pub amount_out: String,
    pub expected_out: String,
    pub profit_usd: String,   // Decimal128(8) — stored as string
    pub gas_cost_usd: String, // Decimal128(8)
    pub slippage: String,     // Decimal128(8)
    pub status: String,
    pub tx_hash: String,
    #[serde(with = "clickhouse::serde::time::datetime64::millis")]
    pub timestamp: time::OffsetDateTime,
    pub execution_time_ms: i64,
    pub ai_confidence: i32,
    pub ai_risk_score: i32,
    pub error_message: String,
}

/// Daily stats matching ClickHouse `daily_stats` table.
#[derive(Debug, Clone, clickhouse::Row, serde::Serialize)]
pub struct DailyStats {
    #[serde(with = "clickhouse::serde::time::date")]
    pub date: time::Date,
    pub chain: String,
    pub total_trades: i32,
    pub profitable_trades: i32,
    pub total_volume_usd: String,
    pub gross_profit_usd: String,
    pub gas_costs_usd: String,
    pub net_profit_usd: String,
    pub win_rate: String,
    #[serde(with = "clickhouse::serde::time::datetime64::millis")]
    pub created_at: time::OffsetDateTime,
}
