use alloy::primitives::{Address, U256};
use rust_decimal::Decimal;
use serde::{Deserialize, Serialize};

use super::route::SwapStep;

/// Flash loan source type.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[repr(u8)]
pub enum FlashSource {
    /// Balancer V2 vault — 0% fee.
    Balancer = 0,
    /// Aave V3 pool — 0.05% fee.
    AaveV3 = 1,
    /// Uniswap V3 pool flash — pool fee tier.
    V3Flash = 2,
    /// V2 flash swap — ~0.3%.
    V2Flash = 3,
}

/// A detected arbitrage opportunity ready for execution.
#[derive(Debug, Clone)]
pub struct Opportunity {
    pub id: String,
    pub route_index: u32,
    pub route_label: String,

    // Flash loan params
    pub flash_token: Address,
    pub flash_amount: U256,
    pub flash_source: FlashSource,
    pub flash_pool: Option<Address>,
    pub flash_fee_bps: u64,

    // Execution steps
    pub steps: Vec<SwapStep>,

    // Profit calculation
    pub expected_profit: U256,
    pub profit_usd: Decimal,
    pub gas_cost_usd: Decimal,
    pub net_profit_usd: Decimal,
    pub min_profit: U256,

    // Metadata
    pub block_number: u64,
    pub detected_at: chrono::DateTime<chrono::Utc>,
}

/// On-chain evaluation event — broadcast to WebSocket clients.
/// Matches Go's OnchainEvalEvent exactly.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct OnchainEvalEvent {
    pub time: String,
    pub chain: String,
    pub route: String,
    #[serde(rename = "routeAddresses")]
    pub route_addresses: String,
    pub status: String,
    pub reason: String,
    #[serde(rename = "blockNum")]
    pub block_num: u64,
    #[serde(rename = "graphProfitUsd")]
    pub graph_profit_usd: String,
    #[serde(rename = "simProfitUsd")]
    pub sim_profit_usd: String,
    #[serde(rename = "gasCostUsd")]
    pub gas_cost_usd: String,
    #[serde(rename = "netProfitUsd")]
    pub net_profit_usd: String,
    #[serde(rename = "minProfitUsd")]
    pub min_profit_usd: String,
    #[serde(rename = "flashSource")]
    pub flash_source: String,
    #[serde(rename = "flashToken")]
    pub flash_token: String,
    #[serde(rename = "flashAmountUsd")]
    pub flash_amount_usd: String,
    pub pipeline: String,
    #[serde(rename = "simDurationMs")]
    pub sim_duration_ms: i64,
}

/// Monitor stats for the Avalanche chain — matches Go's ChainMonitorStats.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ChainMonitorStats {
    pub chain: String,
    pub enabled: bool,
    pub block_num: u64,
    pub timestamp: String,
    pub total_scans: u64,
    pub scan_duration_ms: i64,
    pub routes_total: usize,
    pub pools_active: usize,
    pub pools_total: usize,
    pub rejections: std::collections::HashMap<String, i64>,
    pub total_opps_found: u64,
    pub total_executed: u64,
    pub total_reverts: u64,
    pub total_profit: String,
    pub detector_received: u64,
    pub detector_preflight_reject: u64,
    pub detector_sim_fail: u64,
    pub detector_executed: u64,
    pub timing: Option<MonitorCycleTiming>,
    pub mempool: Option<MonitorMempoolStats>,
    pub blacklist: MonitorBlacklistStats,
    pub recent_events: Vec<MonitorEvent>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MonitorCycleTiming {
    pub block_to_scan_ms: i64,
    pub scan_ms: i64,
    pub route_ms: i64,
    pub sim_ms: i64,
    pub exec_ms: i64,
    pub total_ms: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct MonitorMempoolStats {
    pub total_pending: u64,
    pub total_matched: u64,
    pub total_scanned: u64,
}

#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct MonitorBlacklistStats {
    pub temp_count: usize,
    pub perm_count: usize,
    pub deactivated_pools: usize,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MonitorEvent {
    pub time: String,
    #[serde(rename = "type")]
    pub event_type: String,
    pub chain: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub route: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub profit_usd: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub block_num: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub opp_count: Option<usize>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pipeline: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flash_source: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flash_token: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub gas_cost_usd: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub sim_profit_usd: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub net_profit_usd: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tx_hash: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub hops: Option<usize>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub dex_list: Option<String>,
}

/// Execution monitor data wrapping all chains — matches Go's ExecutionMonitorData.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ExecutionMonitorData {
    pub chains: std::collections::HashMap<String, ChainMonitorStats>,
    pub timestamp: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub detector_opps: Option<std::collections::HashMap<String, usize>>,
}
