use crate::types::PoolType;
use alloy::primitives::Address;

/// A pool discovered from a factory event or bulk scan, pending registration.
#[derive(Debug, Clone)]
pub struct DiscoveredPool {
    /// Pool contract address.
    pub pool_address: Address,
    /// AMM type (V2, V3, Solidly, Algebra).
    pub pool_type: PoolType,
    /// Token 0 address.
    pub token0: Address,
    /// Token 1 address.
    pub token1: Address,
    /// Token 0 decimals.
    pub decimals0: u8,
    /// Token 1 decimals.
    pub decimals1: u8,
    /// Fee in basis points (V2/Solidly) or tick spacing (V3/Ramses CL).
    pub fee: u32,
    /// Whether this is a stable Solidly pool.
    pub is_stable: bool,
    /// Whether this is a Ramses CL fork pool.
    pub is_ramses_cl: bool,
    /// Whether this is an Algebra fork pool.
    pub is_algebra: bool,
    /// DEX name for diagnostics.
    pub dex_name: String,
}
