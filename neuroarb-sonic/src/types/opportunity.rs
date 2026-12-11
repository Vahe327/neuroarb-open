use alloy::primitives::{Address, U256};
use rust_decimal::Decimal;
use serde::{Deserialize, Serialize};

use super::route::SwapStepParam;

/// Flash loan source type, matching the SonicFlashBot contract's flashSource enum.
/// Priority order: BEETS (0% fee) > V3Flash (0% fee) > AaveV3 (5 bps) > V2Flash (pool fee).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[repr(u8)]
pub enum FlashSource {
    /// BEETS Vault (Balancer V2) — 0% flash loan fee. Primary flash source.
    /// Uses flashLoan(tokens[], amounts[], data) callback.
    Beets = 0,
    /// Aave V3 Pool — 0.05% (5 bps) flash loan fee. Secondary backup.
    /// Uses flashLoanSimple(receiver, token, amount, data) callback.
    AaveV3 = 1,
    /// UniswapV3-style pool flash — 0% fee (pays via callback).
    /// Uses flash(recipient, amount0, amount1, data) callback.
    /// The flash pool address must NOT overlap with any route pool (reentrancy lock).
    V3Flash = 2,
    /// V2 flash swap — pays pool fee (typically 20-30 bps).
    /// Uses swap() with callback (uniswapV2Call/pancakeCall).
    /// The flash pool address must NOT overlap with any route pool.
    V2Flash = 3,
}

impl FlashSource {
    /// Convert a raw u8 from contract data to a FlashSource.
    pub fn from_u8(v: u8) -> Option<Self> {
        match v {
            0 => Some(Self::Beets),
            1 => Some(Self::AaveV3),
            2 => Some(Self::V3Flash),
            3 => Some(Self::V2Flash),
            _ => None,
        }
    }

    /// Human-readable name for logging and WebSocket API.
    pub fn name(&self) -> &'static str {
        match self {
            Self::Beets => "BEETS",
            Self::AaveV3 => "AaveV3",
            Self::V3Flash => "V3Flash",
            Self::V2Flash => "V2Flash",
        }
    }
}

/// Result of flash source selection for a given flash token.
/// Determines which flash loan mechanism to use and its associated pool/fee.
#[derive(Debug, Clone)]
pub struct FlashSourceResult {
    /// The flash loan source to use (BEETS, AaveV3, V3Flash, V2Flash).
    pub source: FlashSource,
    /// For V3Flash/V2Flash: the pool address providing the flash loan.
    /// None for BEETS and AaveV3 (they use fixed contract addresses).
    pub flash_pool: Option<Address>,
    /// Flash loan fee in basis points (0 for BEETS, 5 for AaveV3, pool fee for V2Flash).
    pub flash_fee_bps: U256,
}

/// A detected arbitrage opportunity ready for simulation and execution.
/// Contains all data needed to build and send the on-chain transaction.
#[derive(Debug, Clone)]
pub struct SonicOpportunity {
    /// Unique identifier for this opportunity (UUID v4).
    pub id: String,
    /// Index into the precomputed route table.
    pub route_index: u32,
    /// Human-readable route label (e.g. "wS->USDC->WETH->wS").
    pub route_label: String,

    // Flash loan parameters
    /// Token to borrow via flash loan (start/end of arbitrage cycle).
    pub flash_token: Address,
    /// Amount to borrow in raw wei (optimized via ternary search).
    pub flash_amount: U256,
    /// Selected flash loan source and associated parameters.
    pub flash_source: FlashSource,
    /// Pool address for V3Flash/V2Flash sources. None for BEETS/AaveV3.
    pub flash_pool: Option<Address>,
    /// Flash loan fee in basis points.
    pub flash_fee_bps: u64,

    // Execution steps
    /// Ordered swap steps for on-chain execution via executeWithoutCheck().
    pub steps: Vec<SwapStepParam>,

    // Profit calculation
    /// Expected profit in flash token wei (before gas, after flash fee).
    pub expected_profit: U256,
    /// Expected profit in USD (after gas cost deduction including FeeM discount).
    pub profit_usd: Decimal,
    /// Gas cost in USD (already includes FeeM discount: raw_cost * (1 - feem_discount)).
    pub gas_cost_usd: Decimal,
    /// Net profit in USD: profit_usd - gas_cost_usd.
    pub net_profit_usd: Decimal,
    /// Minimum acceptable profit for the on-chain check (simProfit / 2 for MEV protection).
    pub min_profit: U256,

    // Gas estimation
    /// Estimated gas units for this transaction.
    pub gas_estimate: u64,

    // Metadata
    /// Block number when this opportunity was detected.
    pub block_number: u64,
    /// Timestamp when this opportunity was detected.
    pub detected_at: chrono::DateTime<chrono::Utc>,
    /// Whether this was triggered by mempool scanning (vs. block event).
    pub from_mempool: bool,
}

/// On-chain evaluation event — broadcast to WebSocket clients for monitoring.
/// Matches Go's OnchainEvalEvent for client compatibility.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct OnchainEvalEvent {
    /// ISO 8601 timestamp of the evaluation.
    pub time: String,
    /// Chain identifier ("sonic").
    pub chain: String,
    /// Route label (e.g. "wS->USDC->WETH->wS").
    pub route: String,
    /// Route pool addresses as comma-separated hex strings.
    #[serde(rename = "routeAddresses")]
    pub route_addresses: String,
    /// Evaluation status: "executed", "simulated", "rejected", "reverted".
    pub status: String,
    /// Rejection/revert reason if status is not "executed".
    pub reason: String,
    /// Block number at time of evaluation.
    #[serde(rename = "blockNum")]
    pub block_num: u64,
    /// Profit estimated by graph evaluation (before simulation).
    #[serde(rename = "graphProfitUsd")]
    pub graph_profit_usd: String,
    /// Profit from on-chain simulation (eth_call).
    #[serde(rename = "simProfitUsd")]
    pub sim_profit_usd: String,
    /// Gas cost in USD (including FeeM discount).
    #[serde(rename = "gasCostUsd")]
    pub gas_cost_usd: String,
    /// Net profit after gas: simProfitUsd - gasCostUsd.
    #[serde(rename = "netProfitUsd")]
    pub net_profit_usd: String,
    /// Minimum profit threshold in USD from config.
    #[serde(rename = "minProfitUsd")]
    pub min_profit_usd: String,
    /// Flash loan source name (BEETS, AaveV3, V3Flash, V2Flash).
    #[serde(rename = "flashSource")]
    pub flash_source: String,
    /// Flash token symbol or address.
    #[serde(rename = "flashToken")]
    pub flash_token: String,
    /// Flash loan amount in USD.
    #[serde(rename = "flashAmountUsd")]
    pub flash_amount_usd: String,
    /// Pipeline that generated this event ("block" or "mempool").
    pub pipeline: String,
    /// Duration of the simulation call in milliseconds.
    #[serde(rename = "simDurationMs")]
    pub sim_duration_ms: i64,
}

/// Chain monitor stats for the Sonic executor — broadcast via WebSocket API.
/// Matches Go's ChainMonitorStats format for client compatibility.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ChainMonitorStats {
    /// Chain name ("sonic").
    pub chain: String,
    /// Whether the executor is currently active.
    pub enabled: bool,
    /// Latest processed block number.
    pub block_num: u64,
    /// ISO 8601 timestamp of the stats snapshot.
    pub timestamp: String,
    /// Total number of block scans performed since startup.
    pub total_scans: u64,
    /// Duration of the last scan cycle in milliseconds.
    pub scan_duration_ms: i64,
    /// Total number of precomputed routes.
    pub routes_total: usize,
    /// Number of pools with active (non-stale) reserves.
    pub pools_active: usize,
    /// Total number of registered pools.
    pub pools_total: usize,
    /// Diagnostic rejection counters (reason -> count).
    pub rejections: std::collections::HashMap<String, i64>,
    /// Total profitable opportunities found since startup.
    pub total_opps_found: u64,
    /// Total transactions executed (sent to chain).
    pub total_executed: u64,
    /// Total on-chain reverts.
    pub total_reverts: u64,
    /// Total cumulative profit in USD as a string.
    pub total_profit: String,
    /// Opportunities received by the detector.
    pub detector_received: u64,
    /// Opportunities rejected during preflight simulation.
    pub detector_preflight_reject: u64,
    /// Opportunities that failed on-chain simulation.
    pub detector_sim_fail: u64,
    /// Opportunities that were executed on-chain.
    pub detector_executed: u64,
    /// Timing breakdown of the last scan cycle.
    pub timing: Option<MonitorCycleTiming>,
    /// Mempool scanner statistics.
    pub mempool: Option<MonitorMempoolStats>,
    /// Blacklist statistics.
    pub blacklist: MonitorBlacklistStats,
    /// Recent evaluation events (ring buffer, last N).
    pub recent_events: Vec<MonitorEvent>,
}

/// Timing breakdown of a single scan cycle.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MonitorCycleTiming {
    /// Time from block arrival to scan start (ms).
    pub block_to_scan_ms: i64,
    /// Reserve scanning duration (ms).
    pub scan_ms: i64,
    /// Route evaluation duration (ms).
    pub route_ms: i64,
    /// Simulation duration (ms).
    pub sim_ms: i64,
    /// Transaction execution duration (ms).
    pub exec_ms: i64,
    /// Total cycle duration (ms).
    pub total_ms: i64,
}

/// Mempool scanner statistics.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MonitorMempoolStats {
    /// Total pending transactions seen.
    pub total_pending: u64,
    /// Transactions matched to known pools/routers.
    pub total_matched: u64,
    /// Mempool-triggered scans executed.
    pub total_scanned: u64,
}

/// Blacklist statistics for monitoring.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MonitorBlacklistStats {
    /// Number of tokens in temporary (session) blacklist.
    pub temp_count: usize,
    /// Number of tokens in permanent blacklist.
    pub perm_count: usize,
    /// Number of pools deactivated due to blacklisted tokens.
    pub deactivated_pools: usize,
}

/// A single monitoring event for the recent events ring buffer.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MonitorEvent {
    /// ISO 8601 timestamp.
    pub time: String,
    /// Event type: "opportunity", "execution", "revert", "blacklist", etc.
    #[serde(rename = "type")]
    pub event_type: String,
    /// Chain name ("sonic").
    pub chain: String,
    /// Route label if applicable.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub route: Option<String>,
    /// Profit in USD if applicable.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub profit_usd: Option<String>,
    /// Reason for rejection/revert if applicable.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
    /// Block number if applicable.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub block_num: Option<u64>,
    /// Number of opportunities found in this cycle.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub opp_count: Option<usize>,
    /// Pipeline source ("block" or "mempool").
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pipeline: Option<String>,
    /// Flash source name.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flash_source: Option<String>,
    /// Flash token address or symbol.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flash_token: Option<String>,
    /// Gas cost in USD.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub gas_cost_usd: Option<String>,
    /// Simulated profit in USD.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub sim_profit_usd: Option<String>,
    /// Net profit in USD.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub net_profit_usd: Option<String>,
    /// Transaction hash if executed.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tx_hash: Option<String>,
    /// Number of hops in the route.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub hops: Option<usize>,
    /// Comma-separated DEX names used in the route.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub dex_list: Option<String>,
}

/// Execution monitor data wrapping the Sonic chain stats.
/// Top-level WebSocket message payload matching Go's format.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ExecutionMonitorData {
    /// Chain stats keyed by chain name (only "sonic" for this bot).
    pub chains: std::collections::HashMap<String, ChainMonitorStats>,
    /// ISO 8601 timestamp of this snapshot.
    pub timestamp: String,
}
