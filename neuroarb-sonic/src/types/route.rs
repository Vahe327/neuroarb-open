use alloy::primitives::{Address, U256};
use serde::{Deserialize, Serialize};

/// An edge in the token graph connecting two tokens through a pool.
/// Used during route precomputation (DFS) to build circular arbitrage paths.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct GraphEdge {
    /// Pool index in the SonicFlashBot contract's pool registry.
    pub pool_index: u64,
    /// On-chain address of the pool.
    pub pool: Address,
    /// Pool type (0=V2, 1=V3, 2=Solidly, 3=Algebra).
    pub pool_type: u8,
    /// The token on the other end of this edge (destination token).
    pub other_token: Address,
    /// Swap direction: true = token0->token1, false = token1->token0.
    pub zero_for_one: bool,
    /// Fee in basis points (V2/Solidly) or tick spacing (V3/Shadow CL).
    pub fee: u32,
    /// Decimals of token0 in this pool.
    pub decimals0: u8,
    /// Decimals of token1 in this pool.
    pub decimals1: u8,
}

/// A single step in a precomputed route — references a pool and swap direction.
/// Minimal representation used in route tables for memory efficiency.
#[derive(Debug, Clone, Copy, Serialize, Deserialize)]
pub struct RouteStep {
    /// Pool index in the contract registry.
    pub pool_index: u64,
    /// Swap direction: true = token0->token1, false = token1->token0.
    pub zero_for_one: bool,
}

/// A precomputed circular arbitrage route: baseToken -> ... -> baseToken.
/// Built during graph construction and cached for fast evaluation each block.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PrecomputedRoute {
    /// Unique index in the route table (for reverse index lookups).
    pub index: u32,
    /// Flash loan base token (start and end of the circular path).
    pub base_token: Address,
    /// All tokens in the route path, including the base token at start and end.
    /// Length = steps.len() + 1, first == last == base_token.
    pub tokens: Vec<Address>,
    /// Pool steps in execution order.
    pub steps: Vec<RouteStep>,
    /// Human-readable label (e.g. "wS->USDC->WETH->wS").
    pub label: String,
    /// Number of hops (same as steps.len()).
    pub num_hops: u8,
}

/// A swap step parameter for on-chain execution, matching the SonicFlashBot ABI.
/// Sent as part of ArbParams.steps in the executeWithoutCheck() call.
#[derive(Debug, Clone)]
pub struct SwapStepParam {
    /// Pool index in the contract registry (encoded as U256 for ABI compatibility).
    pub pool_index: U256,
    /// Swap direction: true = token0->token1, false = token1->token0.
    pub zero_for_one: bool,
    /// Minimum output amount for slippage protection (always 0 — checked on-chain via minProfit).
    pub amount_out_min: U256,
}
