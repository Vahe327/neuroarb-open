use alloy::primitives::Address;
use serde::{Deserialize, Serialize};

/// A precomputed arbitrage route (circular path: baseToken → ... → baseToken).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Route {
    /// Unique index in the route table.
    pub index: u32,
    /// Base token address (start and end of the circular path).
    pub base_token: Address,
    /// Pool indices in execution order.
    pub pool_indices: Vec<u64>,
    /// Token path (len = pool_indices.len() + 1, first == last == base_token).
    pub token_path: Vec<Address>,
    /// Whether each hop swaps token0→token1 (true) or token1→token0 (false).
    pub zero_for_one: Vec<bool>,
    /// Human-readable label (e.g., "WAVAX→USDC→WETH→WAVAX").
    pub label: String,
    /// Number of hops.
    pub num_hops: u8,
}

/// A swap step for on-chain execution (matches contract ABI).
#[derive(Debug, Clone)]
pub struct SwapStep {
    pub pool_index: u64,
    pub zero_for_one: bool,
    pub amount_out_min: alloy::primitives::U256,
}
