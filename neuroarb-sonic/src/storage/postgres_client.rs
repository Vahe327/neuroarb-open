use alloy::primitives::Address;
use eyre::Result;
use sqlx::postgres::{PgConnectOptions, PgPoolOptions};
use sqlx::{PgPool, Row};
use std::collections::HashMap;
use std::str::FromStr;
use tracing::{debug, info, warn};

/// PostgreSQL client for shared data with the Go backend.
/// READ-ONLY from Rust — Go manages pool registration and token metadata.
///
/// Used for:
/// - Initial pool loading (sonic_pools table)
/// - Token metadata/decimals lookup (tokens table)
pub struct PostgresClient {
    pool: PgPool,
}

/// Pool record from the sonic_pools table (shared with Go backend).
#[derive(Debug, Clone)]
pub struct SonicPoolRow {
    /// Pool contract address.
    pub pool_address: String,
    /// Pool type: 0=V2, 1=V3, 2=Solidly, 3=Algebra.
    pub pool_type: i16,
    /// Token0 address.
    pub token0: String,
    /// Token1 address.
    pub token1: String,
    /// Decimals of token0.
    pub decimals0: i16,
    /// Decimals of token1.
    pub decimals1: i16,
    /// Fee in basis points or tick spacing.
    pub fee: i32,
    /// Whether the pool is active.
    pub active: bool,
    /// Whether the pool uses stable curve (Solidly).
    pub is_stable: bool,
    /// DEX name identifier.
    pub dex_name: String,
    /// On-chain pool index in the SonicFlashBot contract.
    pub pool_index: i64,
}

/// Token metadata from the tokens table.
#[derive(Debug, Clone)]
pub struct TokenMetadata {
    /// Token contract address (checksummed).
    pub address: String,
    /// Token symbol (e.g. "USDC").
    pub symbol: String,
    /// Token decimals (e.g. 6 for USDC, 18 for wS).
    pub decimals: i16,
    /// Whether this token is a known base token for route building.
    pub is_base_token: bool,
}

impl PostgresClient {
    /// Create a new PostgresClient from config parameters.
    /// Password is read from the environment variable specified by `password_env`.
    pub async fn new(
        host: &str,
        port: u16,
        user: &str,
        password_env: &str,
        database: &str,
        max_connections: u32,
    ) -> Result<Self> {
        let password = std::env::var(password_env).unwrap_or_default();

        let options = PgConnectOptions::new()
            .host(host)
            .port(port)
            .username(user)
            .password(&password)
            .database(database);

        let pool = PgPoolOptions::new()
            .max_connections(max_connections)
            .acquire_timeout(std::time::Duration::from_secs(5))
            .connect_with(options)
            .await
            .map_err(|e| eyre::eyre!("PostgreSQL connection failed ({}:{}): {}", host, port, e))?;

        info!(
            host = host,
            port = port,
            database = database,
            max_connections = max_connections,
            "PostgreSQL connected for Sonic (read-only)"
        );

        Ok(Self { pool })
    }

    /// Load all Sonic pools from the sonic_pools table.
    /// This is the initial pool registry load at startup.
    /// Returns pools ordered by pool_index for deterministic processing.
    pub async fn get_sonic_pools(&self) -> Result<Vec<SonicPoolRow>> {
        let rows = sqlx::query(
            r#"SELECT
                pool_address,
                pool_type,
                token0,
                token1,
                decimals0,
                decimals1,
                fee,
                active,
                COALESCE(is_stable, false) as is_stable,
                COALESCE(dex_name, '') as dex_name,
                pool_index
            FROM sonic_pools
            WHERE active = true
            ORDER BY pool_index ASC"#,
        )
        .fetch_all(&self.pool)
        .await
        .map_err(|e| eyre::eyre!("PostgreSQL query sonic_pools failed: {}", e))?;

        let pools: Vec<SonicPoolRow> = rows
            .iter()
            .filter_map(|row| {
                let result = (|| -> Result<SonicPoolRow, sqlx::Error> {
                    Ok(SonicPoolRow {
                        pool_address: row.get("pool_address"),
                        pool_type: row.get("pool_type"),
                        token0: row.get("token0"),
                        token1: row.get("token1"),
                        decimals0: row.get("decimals0"),
                        decimals1: row.get("decimals1"),
                        fee: row.get("fee"),
                        active: row.get("active"),
                        is_stable: row.get("is_stable"),
                        dex_name: row.get("dex_name"),
                        pool_index: row.get("pool_index"),
                    })
                })();
                match result {
                    Ok(pool) => Some(pool),
                    Err(e) => {
                        warn!(error = %e, "Failed to parse sonic_pools row, skipping");
                        None
                    }
                }
            })
            .collect();

        info!(count = pools.len(), "Loaded Sonic pools from PostgreSQL");
        Ok(pools)
    }

    /// Get token metadata for all Sonic tokens (chain_id = 146).
    /// Returns a map of lowercase address -> TokenMetadata.
    pub async fn get_token_metadata(&self) -> Result<HashMap<Address, TokenMetadata>> {
        let rows = sqlx::query(
            r#"SELECT
                LOWER(address) as address,
                symbol,
                decimals,
                COALESCE(is_base_token, false) as is_base_token
            FROM tokens
            WHERE chain_id = 146"#,
        )
        .fetch_all(&self.pool)
        .await
        .map_err(|e| eyre::eyre!("PostgreSQL query tokens failed: {}", e))?;

        let mut tokens = HashMap::new();
        for row in &rows {
            let addr_str: String = row.get("address");
            let address = match Address::from_str(&addr_str) {
                Ok(a) => a,
                Err(e) => {
                    debug!(address = addr_str, error = %e, "Skipping invalid token address");
                    continue;
                }
            };

            let meta = TokenMetadata {
                address: addr_str,
                symbol: row.get("symbol"),
                decimals: row.get("decimals"),
                is_base_token: row.get("is_base_token"),
            };

            tokens.insert(address, meta);
        }

        info!(
            count = tokens.len(),
            "Loaded Sonic token metadata from PostgreSQL"
        );
        Ok(tokens)
    }
}
