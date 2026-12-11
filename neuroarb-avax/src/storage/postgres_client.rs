use alloy::primitives::Address;
use eyre::Result;
use sqlx::postgres::PgPoolOptions;
use sqlx::{PgPool, Row};
use std::collections::HashSet;
use std::str::FromStr;
use tracing::{error, info};

use crate::config::PostgresConfig;

/// PostgreSQL client for shared data with Go backend.
/// Reads/writes token_checks table (honeypot scan results).
pub struct PostgresClient {
    pool: PgPool,
}

impl PostgresClient {
    pub async fn new(config: &PostgresConfig) -> Result<Self> {
        let password = std::env::var(&config.password_env).unwrap_or_default();
        let url = format!(
            "postgres://{}:{}@{}:{}/{}",
            config.user, password, config.host, config.port, config.database
        );

        let pool = PgPoolOptions::new()
            .max_connections(config.max_connections)
            .connect(&url)
            .await?;

        info!(
            host = config.host,
            database = config.database,
            "PostgreSQL connected"
        );

        Ok(Self { pool })
    }

    /// Load all honeypot AND high-tax token addresses for avalanche chain.
    /// Any token with buy/sell tax >= 300 bps (3%) is included — even small taxes
    /// break arbitrage profitability and cause "Joe: K" reverts on fee-on-transfer tokens.
    pub async fn load_honeypot_tokens(&self) -> Result<HashSet<Address>> {
        let rows = sqlx::query(
            "SELECT LOWER(token_address) as addr FROM token_checks WHERE chain = 'avalanche' AND (is_honeypot = true OR buy_tax_bps >= 300 OR sell_tax_bps >= 300)"
        )
        .fetch_all(&self.pool)
        .await?;

        let set = rows
            .iter()
            .filter_map(|row| {
                let addr: String = row.get("addr");
                Address::from_str(&addr).ok()
            })
            .collect();

        Ok(set)
    }

    /// Load all clean (safe) token addresses for avalanche chain.
    pub async fn load_clean_tokens(&self) -> Result<HashSet<Address>> {
        let rows = sqlx::query(
            "SELECT LOWER(token_address) as addr FROM token_checks WHERE chain = 'avalanche' AND is_honeypot = false AND can_buy = true AND can_sell = true"
        )
        .fetch_all(&self.pool)
        .await?;

        let set = rows
            .iter()
            .filter_map(|row| {
                let addr: String = row.get("addr");
                Address::from_str(&addr).ok()
            })
            .collect();

        Ok(set)
    }

    /// Batch upsert token check results into PostgreSQL.
    /// Uses the same table/schema as Go backend (token_checks).
    pub async fn save_token_checks(&self, checks: &[TokenCheckRow]) -> Result<()> {
        if checks.is_empty() {
            return Ok(());
        }

        for chunk in checks.chunks(50) {
            let mut tx = self.pool.begin().await?;
            for c in chunk {
                sqlx::query(
                    r#"INSERT INTO token_checks (token_address, chain, is_honeypot, can_buy, can_sell,
                        buy_tax_bps, sell_tax_bps, risk_score, reason, checked_at)
                    VALUES ($1, 'avalanche', $2, $3, $4, $5, $6, $7, $8, NOW())
                    ON CONFLICT (chain, token_address) DO UPDATE SET
                        is_honeypot = EXCLUDED.is_honeypot,
                        can_buy = EXCLUDED.can_buy,
                        can_sell = EXCLUDED.can_sell,
                        buy_tax_bps = EXCLUDED.buy_tax_bps,
                        sell_tax_bps = EXCLUDED.sell_tax_bps,
                        risk_score = EXCLUDED.risk_score,
                        reason = EXCLUDED.reason,
                        checked_at = EXCLUDED.checked_at"#
                )
                .bind(&c.token_address)
                .bind(c.is_honeypot)
                .bind(c.can_buy)
                .bind(c.can_sell)
                .bind(c.buy_tax_bps)
                .bind(c.sell_tax_bps)
                .bind(c.risk_score)
                .bind(&c.reason)
                .execute(&mut *tx)
                .await?;
            }
            tx.commit().await?;
        }

        Ok(())
    }

    /// Get counts of token checks for monitoring.
    pub async fn count_token_checks(&self) -> Result<(i64, i64, i64)> {
        let row = sqlx::query(
            r#"SELECT
                COUNT(*) as total,
                COUNT(*) FILTER (WHERE is_honeypot = true) as honeypots,
                COUNT(*) FILTER (WHERE is_honeypot = false AND can_buy = true AND can_sell = true) as safe
            FROM token_checks WHERE chain = 'avalanche'"#
        )
        .fetch_one(&self.pool)
        .await?;

        Ok((row.get("total"), row.get("honeypots"), row.get("safe")))
    }
}

/// Row for batch insert into token_checks.
pub struct TokenCheckRow {
    pub token_address: String,
    pub is_honeypot: bool,
    pub can_buy: bool,
    pub can_sell: bool,
    pub buy_tax_bps: i16,
    pub sell_tax_bps: i16,
    pub risk_score: i16,
    pub reason: String,
}
