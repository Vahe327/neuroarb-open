use alloy::primitives::Address;
use eyre::Result;
use rust_decimal::Decimal;
use serde::Deserialize;
use std::str::FromStr;

/// Top-level application config loaded from YAML + env vars.
#[derive(Debug, Clone, Deserialize)]
pub struct AppConfig {
    pub chain: ChainConfig,
    pub executor: ExecutorConfig,
    pub flash: FlashConfig,
    pub redis: RedisConfig,
    pub clickhouse: ClickHouseConfig,
    pub postgres: PostgresConfig,
    pub api: ApiConfig,
}

#[derive(Debug, Clone, Deserialize)]
pub struct ChainConfig {
    pub chain_id: u64,
    pub ws_rpc_url: String,
    pub http_rpc_url: String,
    pub block_time_ms: u64,
}

#[derive(Clone, Deserialize)]
pub struct ExecutorConfig {
    pub contract_address: String,
    pub wallet_private_key: String,
    pub min_profit_usd: Decimal,
    pub max_gas_gwei: u64,
    pub max_slippage_pct: Decimal,
    pub phantom_profit_cap_usd: Decimal,
    pub max_hops: u8,
    pub simulation_before_send: bool,
}

impl std::fmt::Debug for ExecutorConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ExecutorConfig")
            .field("contract_address", &self.contract_address)
            .field("wallet_private_key", &"[REDACTED]")
            .field("min_profit_usd", &self.min_profit_usd)
            .field("max_gas_gwei", &self.max_gas_gwei)
            .field("max_slippage_pct", &self.max_slippage_pct)
            .field("phantom_profit_cap_usd", &self.phantom_profit_cap_usd)
            .field("max_hops", &self.max_hops)
            .field("simulation_before_send", &self.simulation_before_send)
            .finish()
    }
}

#[derive(Debug, Clone, Deserialize)]
pub struct FlashConfig {
    pub balancer_vault: String,
    pub aave_v3_pool: String,
}

#[derive(Clone, Deserialize)]
pub struct RedisConfig {
    pub url: String,
    pub key_prefix: String,
    pub flush_interval_ms: u64,
}

impl std::fmt::Debug for RedisConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("RedisConfig")
            .field("url", &"[REDACTED]")
            .field("key_prefix", &self.key_prefix)
            .field("flush_interval_ms", &self.flush_interval_ms)
            .finish()
    }
}

#[derive(Clone, Deserialize)]
pub struct ClickHouseConfig {
    pub url: String,
    pub database: String,
    pub username: String,
    pub password: String,
}

impl std::fmt::Debug for ClickHouseConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ClickHouseConfig")
            .field("url", &self.url)
            .field("database", &self.database)
            .field("username", &self.username)
            .field("password", &"[REDACTED]")
            .finish()
    }
}

#[derive(Clone, Deserialize)]
pub struct PostgresConfig {
    pub host: String,
    pub port: u16,
    pub user: String,
    pub password_env: String,
    pub database: String,
    pub max_connections: u32,
}

impl std::fmt::Debug for PostgresConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("PostgresConfig")
            .field("host", &self.host)
            .field("port", &self.port)
            .field("user", &self.user)
            .field("password_env", &"[REDACTED]")
            .field("database", &self.database)
            .field("max_connections", &self.max_connections)
            .finish()
    }
}

#[derive(Debug, Clone, Deserialize)]
pub struct ApiConfig {
    pub listen_addr: String,
    pub ws_broadcast_buffer: usize,
}

impl Default for AppConfig {
    fn default() -> Self {
        Self {
            chain: ChainConfig {
                chain_id: 43114,
                ws_rpc_url: String::new(),
                http_rpc_url: String::new(),
                block_time_ms: 2000,
            },
            executor: ExecutorConfig {
                contract_address: String::new(),
                wallet_private_key: String::new(),
                min_profit_usd: Decimal::new(50, 2), // $0.50
                max_gas_gwei: 50,
                max_slippage_pct: Decimal::new(2, 0), // 2%
                phantom_profit_cap_usd: Decimal::new(10_000, 0),
                max_hops: 3,
                simulation_before_send: true,
            },
            flash: FlashConfig {
                balancer_vault: "0xBA12222222228d8Ba445958a75a0704d566BF2C8".into(),
                aave_v3_pool: "0x794a61358D6845594F94dc1DB02A252b5b4814aD".into(),
            },
            redis: RedisConfig {
                url: "redis://127.0.0.1:6379/0".into(),
                key_prefix: "neuroarb:".into(),
                flush_interval_ms: 500,
            },
            clickhouse: ClickHouseConfig {
                url: "http://localhost:8123".into(),
                database: "neuroarb".into(),
                username: "default".into(),
                password: String::new(),
            },
            postgres: PostgresConfig {
                host: "localhost".into(),
                port: 5432,
                user: "neuroarb".into(),
                password_env: "POSTGRES_PASSWORD".into(),
                database: "neuroarb".into(),
                max_connections: 5,
            },
            api: ApiConfig {
                listen_addr: "0.0.0.0:8081".into(), // separate port from Go backend
                ws_broadcast_buffer: 1000,
            },
        }
    }
}

impl AppConfig {
    /// Load config from YAML file and override with environment variables.
    pub fn load(path: &str) -> Result<Self> {
        let contents = match std::fs::read_to_string(path) {
            Ok(c) => c,
            Err(e) => {
                tracing::warn!(path = path, error = %e, "Config file not found or unreadable, using defaults");
                String::new()
            }
        };

        let mut config: AppConfig = if contents.is_empty() {
            tracing::warn!("Config file empty, using all defaults + env vars");
            AppConfig::default()
        } else {
            serde_yaml::from_str(&contents)?
        };

        // Override from env vars
        if let Ok(v) = std::env::var("AVALANCHE_WS_RPC_URL") {
            config.chain.ws_rpc_url = v;
        }
        if let Ok(v) = std::env::var("AVALANCHE_HTTP_RPC_URL") {
            config.chain.http_rpc_url = v;
        }
        if let Ok(v) = std::env::var("AVALANCHE_WALLET_PRIVATE_KEY") {
            config.executor.wallet_private_key = v;
        }
        if let Ok(v) = std::env::var("AVALANCHE_FLASH_BOT_ADDRESS") {
            config.executor.contract_address = v;
        }
        if let Ok(v) = std::env::var("REDIS_URL") {
            config.redis.url = v;
        }
        if let Ok(v) = std::env::var("CLICKHOUSE_PASSWORD") {
            config.clickhouse.password = v;
        }

        // Validate required fields
        if config.chain.ws_rpc_url.is_empty() {
            return Err(eyre::eyre!(
                "ws_rpc_url is required (set AVALANCHE_WS_RPC_URL or in config.yaml)"
            ));
        }
        if config.chain.http_rpc_url.is_empty() {
            return Err(eyre::eyre!(
                "http_rpc_url is required (set AVALANCHE_HTTP_RPC_URL or in config.yaml)"
            ));
        }
        if config.executor.contract_address.is_empty() {
            return Err(eyre::eyre!(
                "contract_address is required (set AVALANCHE_FLASH_BOT_ADDRESS or in config.yaml)"
            ));
        }

        Ok(config)
    }

    pub fn contract_address(&self) -> Result<Address> {
        Ok(Address::from_str(&self.executor.contract_address)?)
    }

    pub fn balancer_vault(&self) -> Result<Address> {
        Ok(Address::from_str(&self.flash.balancer_vault)?)
    }

    pub fn aave_pool(&self) -> Result<Address> {
        Ok(Address::from_str(&self.flash.aave_v3_pool)?)
    }
}
