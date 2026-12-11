use alloy::primitives::Address;
use eyre::Result;
use rust_decimal::Decimal;
use serde::Deserialize;
use std::str::FromStr;

/// Top-level application config loaded from config.yaml + environment variable overrides.
/// All USD values use Decimal (never f64). All durations in milliseconds or seconds as noted.
#[derive(Debug, Clone, Deserialize)]
pub struct AppConfig {
    /// Chain connection parameters (RPC URLs, chain ID, block time).
    pub chain: ChainConfig,
    /// Executor parameters (contract, wallet, profit thresholds, gas limits).
    pub executor: ExecutorConfig,
    /// Flash loan source addresses (BEETS vault, Aave V3 pool).
    pub flash: FlashConfig,
    /// Mempool scanner parameters (Sonic-specific: public mempool).
    pub mempool: MempoolConfig,
    /// Reserve scanner parameters (batch sizes, refresh intervals).
    pub scanner: ScannerConfig,
    /// Token blacklist parameters (TTLs, thresholds, persistence).
    pub blacklist: BlacklistConfig,
    /// Gas estimation parameters per pool type.
    pub gas: GasConfig,
    /// Redis connection and caching parameters.
    pub redis: RedisConfig,
    /// ClickHouse analytics storage parameters.
    pub clickhouse: ClickHouseConfig,
    /// PostgreSQL pool registry storage parameters.
    pub postgres: PostgresConfig,
    /// WebSocket API server parameters.
    pub api: ApiConfig,
    /// Backrunning parameters (mempool-triggered arb after victim swap).
    #[serde(default)]
    pub backrun: BackrunConfig,
    /// Proactive honeypot/tax token detection parameters.
    #[serde(default)]
    pub honeypot_check: HoneypotCheckConfig,
    /// Pool discovery and auto-registration parameters.
    #[serde(default)]
    pub discovery: DiscoveryConfig,
}

/// Chain connection configuration for Sonic (chain ID 146).
#[derive(Debug, Clone, Deserialize)]
pub struct ChainConfig {
    /// Sonic chain ID (146).
    pub chain_id: u64,
    /// IPC socket path for fastest local communication (simulations, TX send).
    pub ipc_path: String,
    /// WebSocket RPC URL for event subscriptions (newHeads, pendingTransactions).
    pub ws_rpc_url: String,
    /// HTTP RPC URL for fallback batch calls.
    pub http_rpc_url: String,
    /// Expected block time in milliseconds (~500ms for Sonic DAG).
    pub block_time_ms: u64,
    /// Whether to handle DAG-style out-of-order block delivery.
    pub dag_aware: bool,
}

/// Executor configuration — controls trade execution behavior.
#[derive(Clone, Deserialize)]
pub struct ExecutorConfig {
    /// SonicFlashBot contract address on Sonic chain.
    pub contract_address: String,
    /// Wallet private key (loaded from SONIC_WALLET_PRIVATE_KEY env var, never from YAML).
    #[serde(default)]
    pub wallet_private_key: String,
    /// Minimum net profit in USD after gas to execute a trade (Decimal, e.g. "0.001").
    pub min_profit_usd: Decimal,
    /// Maximum gas price in gwei — reject execution if base fee exceeds this.
    pub max_gas_gwei: u64,
    /// Gas tip cap in gwei (EIP-1559 maxPriorityFeePerGas).
    pub gas_tip_cap_gwei: u64,
    /// Maximum slippage percentage allowed (Decimal, e.g. "2.0" for 2%).
    pub max_slippage_pct: Decimal,
    /// Maximum acceptable profit in USD to filter phantom opportunities (Decimal).
    /// Profits above this cap are likely phantom/calculation errors.
    pub phantom_profit_cap_usd: Decimal,
    /// Maximum profit cap for routes involving LST tokens (stS, wOS) in USD.
    pub lst_profit_cap_usd: Decimal,
    /// Maximum number of hops in a single arbitrage route.
    pub max_hops: u8,
    /// Maximum flash loan amount in USD (Decimal).
    pub max_flash_amount_usd: Decimal,
    /// Whether to simulate via eth_call before sending the real transaction.
    pub simulation_before_send: bool,
    /// FeeM gas discount factor (Decimal, e.g. "0.90" for 90% gas refund).
    /// Clamped to max 0.99 to prevent negative gas cost.
    pub feem_gas_discount: Decimal,
    /// Maximum time in milliseconds to spend on scanning per block (80% of block time).
    pub scan_deadline_ms: u64,
    /// Whether to use fire-and-forget TX sending (don't wait for receipt in hot path).
    pub fire_and_forget: bool,
    /// Timeout in seconds for tracking a pending transaction receipt.
    pub pending_tx_timeout_secs: u64,
    /// Poll interval in milliseconds for checking pending transaction receipt.
    pub pending_tx_poll_ms: u64,
    /// Number of consecutive on-chain reverts before pausing execution.
    pub circuit_breaker_fails: u32,
    /// Duration in seconds to pause after circuit breaker triggers.
    pub circuit_breaker_pause_secs: u64,
}

/// Custom Debug impl to redact the wallet private key from logs.
impl std::fmt::Debug for ExecutorConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ExecutorConfig")
            .field("contract_address", &self.contract_address)
            .field("wallet_private_key", &"[REDACTED]")
            .field("min_profit_usd", &self.min_profit_usd)
            .field("max_gas_gwei", &self.max_gas_gwei)
            .field("gas_tip_cap_gwei", &self.gas_tip_cap_gwei)
            .field("max_slippage_pct", &self.max_slippage_pct)
            .field("phantom_profit_cap_usd", &self.phantom_profit_cap_usd)
            .field("lst_profit_cap_usd", &self.lst_profit_cap_usd)
            .field("max_hops", &self.max_hops)
            .field("max_flash_amount_usd", &self.max_flash_amount_usd)
            .field("simulation_before_send", &self.simulation_before_send)
            .field("feem_gas_discount", &self.feem_gas_discount)
            .field("scan_deadline_ms", &self.scan_deadline_ms)
            .field("fire_and_forget", &self.fire_and_forget)
            .field("pending_tx_timeout_secs", &self.pending_tx_timeout_secs)
            .field("pending_tx_poll_ms", &self.pending_tx_poll_ms)
            .field("circuit_breaker_fails", &self.circuit_breaker_fails)
            .field(
                "circuit_breaker_pause_secs",
                &self.circuit_breaker_pause_secs,
            )
            .finish()
    }
}

/// Flash loan source addresses.
#[derive(Debug, Clone, Deserialize)]
pub struct FlashConfig {
    /// BEETS Vault (Balancer V2) address — 0% flash loan fee (primary source).
    pub beets_vault: String,
    /// Aave V3 Pool address — 0.05% flash loan fee (secondary backup).
    pub aave_v3_pool: String,
}

/// Mempool scanner configuration (Sonic exposes full public mempool).
#[derive(Debug, Clone, Deserialize)]
pub struct MempoolConfig {
    /// Whether mempool scanning is enabled.
    pub enabled: bool,
    /// Minimum interval in milliseconds between mempool-triggered arb scans.
    pub rate_limit_ms: u64,
    /// Maximum number of concurrent mempool handler tasks.
    pub max_concurrent: u32,
    /// Timeout in milliseconds for fetching full transaction data by hash.
    pub tx_fetch_timeout_ms: u64,
    /// TTL in seconds for seen transaction deduplication cache.
    pub seen_tx_ttl_secs: u64,
    /// Interval in seconds for periodic cleanup of the seen TX cache.
    pub cleanup_interval_secs: u64,
}

/// Reserve scanner configuration.
#[derive(Debug, Clone, Deserialize)]
pub struct ScannerConfig {
    /// Number of pool reserve calls per Multicall3 batch (max 200 on Sonic).
    pub scan_batch_size: u32,
    /// Number of parallel Multicall3 batches.
    pub scan_concurrency: u32,
    /// Interval in blocks between full token graph rebuilds (route recomputation).
    pub graph_rebuild_interval_blocks: u64,
    /// Interval in blocks between full reserve scans (safety net for missed events).
    pub full_scan_interval_blocks: u64,
    /// Maximum age in seconds before reserves are considered stale.
    pub stale_timeout_secs: u64,
    /// Interval in blocks between full price cache refreshes.
    pub background_refresh_blocks: u64,
    /// Interval in seconds between wS (wrapped Sonic) USD price updates.
    pub sonic_price_refresh_secs: u64,
    /// Minimum pool liquidity in USD to include in graph building.
    /// Pools below this threshold are excluded from route precomputation.
    #[serde(default = "default_min_pool_liquidity_usd")]
    pub min_pool_liquidity_usd: Decimal,
}

fn default_min_pool_liquidity_usd() -> Decimal {
    Decimal::new(500, 0)
}

/// Token blacklist configuration.
#[derive(Debug, Clone, Deserialize)]
pub struct BlacklistConfig {
    /// Session blacklist TTL in blocks (entries expire after this many blocks).
    pub session_ttl_blocks: u64,
    /// Number of consecutive blocks with the same profit bucket to flag as phantom.
    pub phantom_threshold_blocks: u32,
    /// Interval in seconds for failure counter decay (resets if no failures in this window).
    pub decay_interval_secs: u64,
    /// File path for persistent blacklist JSON storage.
    pub persistent_file: String,
}

/// Gas estimation configuration per pool type.
#[derive(Debug, Clone, Deserialize)]
pub struct GasConfig {
    /// Base gas overhead for flash loan setup/teardown.
    pub base_gas: u64,
    /// Additional gas per V2 (constant product) hop.
    pub gas_per_v2_hop: u64,
    /// Additional gas per V3 (concentrated liquidity) hop.
    pub gas_per_v3_hop: u64,
    /// Additional gas per Solidly (stable/volatile) hop.
    pub gas_per_solidly_hop: u64,
    /// Additional gas per Algebra (dynamic fee CL) hop.
    pub gas_per_algebra_hop: u64,
    /// Base gas limit for the transaction.
    pub gas_limit_base: u64,
    /// Additional gas limit per hop.
    pub gas_limit_per_hop: u64,
    /// Maximum gas limit cap for any transaction.
    pub gas_limit_max: u64,
}

/// Redis connection and caching configuration.
#[derive(Clone, Deserialize)]
pub struct RedisConfig {
    /// Redis connection URL (e.g. "redis://127.0.0.1:6379/0").
    pub url: String,
    /// Key prefix for all Sonic bot keys (shared with Go backend: "neuroarb:").
    pub key_prefix: String,
    /// Flush interval in milliseconds for batched Redis writes.
    pub flush_interval_ms: u64,
}

/// Custom Debug impl to redact Redis URL (may contain password).
impl std::fmt::Debug for RedisConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("RedisConfig")
            .field("url", &"[REDACTED]")
            .field("key_prefix", &self.key_prefix)
            .field("flush_interval_ms", &self.flush_interval_ms)
            .finish()
    }
}

/// ClickHouse analytics storage configuration.
#[derive(Clone, Deserialize)]
pub struct ClickHouseConfig {
    /// ClickHouse HTTP URL (e.g. "http://localhost:8123").
    pub url: String,
    /// Database name (shared with Go backend: "neuroarb").
    pub database: String,
    /// ClickHouse username.
    pub username: String,
    /// ClickHouse password (loaded from CLICKHOUSE_PASSWORD env var).
    #[serde(default)]
    pub password: String,
}

/// Custom Debug impl to redact ClickHouse password.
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

/// PostgreSQL pool registry storage configuration.
#[derive(Clone, Deserialize)]
pub struct PostgresConfig {
    /// PostgreSQL host.
    pub host: String,
    /// PostgreSQL port.
    pub port: u16,
    /// PostgreSQL user.
    pub user: String,
    /// Environment variable name containing the PostgreSQL password.
    pub password_env: String,
    /// Database name (shared with Go backend: "neuroarb").
    pub database: String,
    /// Maximum number of connections in the pool.
    pub max_connections: u32,
}

/// Custom Debug impl to redact PostgreSQL password env var name.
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

/// WebSocket API server configuration.
#[derive(Debug, Clone, Deserialize)]
pub struct ApiConfig {
    /// Listen address (e.g. "0.0.0.0:8082").
    pub listen_addr: String,
    /// WebSocket broadcast channel buffer size.
    pub ws_broadcast_buffer: usize,
    /// Interval in seconds between stats broadcast messages.
    pub stats_interval_secs: u64,
}

/// Backrunning configuration — controls mempool-triggered backrun execution.
#[derive(Debug, Clone, Deserialize)]
pub struct BackrunConfig {
    /// Enable backrunning from mempool triggers.
    #[serde(default = "default_true")]
    pub enabled: bool,
    /// Minimum victim swap amount in USD to trigger backrun decode.
    /// Tiny swaps are not worth the decode overhead.
    #[serde(default = "default_min_victim_usd")]
    pub min_victim_amount_usd: Decimal,
    /// Gas multiplier for competitive gas (110 = 110% of victim gas).
    #[serde(default = "default_gas_multiplier")]
    pub gas_multiplier_pct: u32,
}

fn default_true() -> bool {
    true
}
fn default_min_victim_usd() -> Decimal {
    Decimal::new(1, 0)
} // $1
fn default_gas_multiplier() -> u32 {
    110
}

impl Default for BackrunConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            min_victim_amount_usd: default_min_victim_usd(),
            gas_multiplier_pct: 110,
        }
    }
}

/// Proactive honeypot/tax token detection configuration.
#[derive(Debug, Clone, Deserialize)]
pub struct HoneypotCheckConfig {
    /// Enable proactive honeypot/tax token detection during pool loading.
    #[serde(default = "default_true")]
    pub enabled: bool,
    /// Buy/sell tax threshold in basis points. Tokens with tax above this are deactivated.
    #[serde(default = "default_tax_threshold")]
    pub tax_threshold_bps: u32,
    /// Maximum concurrent transfer simulation calls.
    #[serde(default = "default_transfer_concurrency")]
    pub transfer_concurrency: usize,
    /// Minimum pool reserve in USD to bother checking a token.
    #[serde(default = "default_min_reserve_usd")]
    pub min_reserve_usd: Decimal,
}

fn default_tax_threshold() -> u32 {
    500
} // 5%
fn default_transfer_concurrency() -> usize {
    20
}
fn default_min_reserve_usd() -> Decimal {
    Decimal::new(100, 0)
} // $100

impl Default for HoneypotCheckConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            tax_threshold_bps: 500,
            transfer_concurrency: 20,
            min_reserve_usd: default_min_reserve_usd(),
        }
    }
}

/// Pool discovery and auto-registration configuration.
#[derive(Debug, Clone, Deserialize)]
#[serde(default)]
pub struct DiscoveryConfig {
    /// Enable pool discovery system.
    pub enabled: bool,
    /// Run bulk factory scan at startup to find unregistered pools.
    pub bulk_scan_at_startup: bool,
    /// Enable real-time event listener for PairCreated/PoolCreated events.
    pub event_listener_enabled: bool,
    /// Max pools per registerPoolBatch TX (contract max: 200).
    pub register_batch_size: u32,
    /// Retry count for failed registration TXs.
    pub register_retry_count: u32,
    /// Only register pools where at least one token is a base token.
    pub base_token_filter: bool,
    /// Multicall3 batch size for factory scanning.
    pub multicall_batch_size: u32,
    /// Cooldown in ms between registration batch TXs.
    pub cooldown_between_batches_ms: u64,
    /// Debounce time in ms for graph rebuild after new pools registered.
    pub graph_rebuild_debounce_ms: u64,
    /// Minimum USD liquidity to register a pool (V2/Solidly: reserve value, V3: balance).
    /// Pools below this are skipped during bulk scan. Default $500.
    pub min_liquidity_usd: Decimal,
}

fn default_discovery_min_liq() -> Decimal {
    Decimal::new(500, 0)
}

impl Default for DiscoveryConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            bulk_scan_at_startup: true,
            event_listener_enabled: true,
            register_batch_size: 20,
            register_retry_count: 3,
            base_token_filter: true,
            multicall_batch_size: 80,
            cooldown_between_batches_ms: 500,
            graph_rebuild_debounce_ms: 2000,
            min_liquidity_usd: default_discovery_min_liq(),
        }
    }
}

impl AppConfig {
    /// Load config from a YAML file, then override with environment variables.
    /// The wallet private key is ALWAYS loaded from SONIC_WALLET_PRIVATE_KEY env var
    /// (never stored in the YAML file for security).
    pub fn load(path: &str) -> Result<Self> {
        // Load .env file from the neuroarb root (shared secrets)
        let env_path = ".env";
        if std::path::Path::new(env_path).exists() {
            dotenvy::from_path(env_path).ok();
        }

        let contents = match std::fs::read_to_string(path) {
            Ok(c) => c,
            Err(e) => {
                return Err(eyre::eyre!("Failed to read config file '{}': {}", path, e));
            }
        };

        let mut config: AppConfig = serde_yaml::from_str(&contents)
            .map_err(|e| eyre::eyre!("Failed to parse config YAML '{}': {}", path, e))?;

        // Environment variable overrides

        // Wallet private key (CRITICAL: always from env, never from file)
        if let Ok(v) = std::env::var("SONIC_WALLET_PRIVATE_KEY") {
            config.executor.wallet_private_key = v;
        }

        // Chain connection overrides
        if let Ok(v) = std::env::var("SONIC_IPC_PATH") {
            config.chain.ipc_path = v;
        }
        if let Ok(v) = std::env::var("SONIC_WS_RPC_URL") {
            config.chain.ws_rpc_url = v;
        }
        if let Ok(v) = std::env::var("SONIC_HTTP_RPC_URL") {
            config.chain.http_rpc_url = v;
        }

        // Contract address override
        if let Ok(v) = std::env::var("SONIC_FLASH_BOT_ADDRESS") {
            config.executor.contract_address = v;
        }

        // Storage credential overrides
        if let Ok(v) = std::env::var("REDIS_URL") {
            config.redis.url = v;
        }
        if let Ok(v) = std::env::var("CLICKHOUSE_PASSWORD") {
            config.clickhouse.password = v;
        }

        // Clamp FeeM gas discount to max 0.99 (LAW G: prevent negative gas cost)
        let max_feem = Decimal::new(99, 2); // 0.99
        if config.executor.feem_gas_discount > max_feem {
            tracing::warn!(
                configured = %config.executor.feem_gas_discount,
                clamped_to = %max_feem,
                "FeeM gas discount exceeds max 0.99, clamping"
            );
            config.executor.feem_gas_discount = max_feem;
        }

        // Validate required fields
        if config.chain.ws_rpc_url.is_empty() {
            return Err(eyre::eyre!(
                "ws_rpc_url is required (set SONIC_WS_RPC_URL or in config.yaml chain.ws_rpc_url)"
            ));
        }

        if config.executor.contract_address.is_empty() {
            return Err(eyre::eyre!(
                "contract_address is required (set SONIC_FLASH_BOT_ADDRESS or in config.yaml executor.contract_address)"
            ));
        }

        Ok(config)
    }

    /// Parse the executor contract address.
    pub fn contract_address(&self) -> Result<Address> {
        Address::from_str(&self.executor.contract_address).map_err(|e| {
            eyre::eyre!(
                "Invalid contract address '{}': {}",
                self.executor.contract_address,
                e
            )
        })
    }

    /// Parse the BEETS vault address.
    pub fn beets_vault(&self) -> Result<Address> {
        Address::from_str(&self.flash.beets_vault).map_err(|e| {
            eyre::eyre!(
                "Invalid BEETS vault address '{}': {}",
                self.flash.beets_vault,
                e
            )
        })
    }

    /// Parse the Aave V3 pool address.
    pub fn aave_pool(&self) -> Result<Address> {
        Address::from_str(&self.flash.aave_v3_pool).map_err(|e| {
            eyre::eyre!(
                "Invalid Aave V3 pool address '{}': {}",
                self.flash.aave_v3_pool,
                e
            )
        })
    }

    /// Build the PostgreSQL connection string from config, loading password from env.
    pub fn postgres_url(&self) -> Result<String> {
        let password = std::env::var(&self.postgres.password_env).unwrap_or_default();
        Ok(format!(
            "postgres://{}:{}@{}:{}/{}",
            self.postgres.user,
            password,
            self.postgres.host,
            self.postgres.port,
            self.postgres.database,
        ))
    }

    /// Calculate gas estimate for a route with the given pool types.
    pub fn estimate_gas(&self, pool_types: &[u8]) -> u64 {
        let mut gas = self.gas.base_gas;
        for &pt in pool_types {
            gas += match pt {
                0 => self.gas.gas_per_v2_hop,
                1 => self.gas.gas_per_v3_hop,
                2 => self.gas.gas_per_solidly_hop,
                3 => self.gas.gas_per_algebra_hop,
                _ => 85_000, // unknown pool type fallback
            };
        }
        gas
    }

    /// Calculate the gas limit for a transaction with the given number of hops.
    pub fn gas_limit_for_hops(&self, num_hops: usize) -> u64 {
        let limit = self.gas.gas_limit_base + (num_hops as u64) * self.gas.gas_limit_per_hop;
        limit.min(self.gas.gas_limit_max)
    }
}
