use alloy::primitives::{Address, U256};
use serde::{Deserialize, Serialize};

/// Pool type enum matching Go's pool type constants.
/// Type 0=V2, 1=V3, 2=Solidly, 3=Algebra, 4=LB, 5=BalancerV3, 6=Fluid
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[repr(u8)]
pub enum PoolType {
    UniswapV2 = 0,
    UniswapV3 = 1,
    Solidly = 2,
    Algebra = 3,
    TraderJoeLB = 4,
    BalancerV3 = 5,
    Fluid = 6,
}

impl PoolType {
    pub fn from_u8(v: u8) -> Option<Self> {
        match v {
            0 => Some(Self::UniswapV2),
            1 => Some(Self::UniswapV3),
            2 => Some(Self::Solidly),
            3 => Some(Self::Algebra),
            4 => Some(Self::TraderJoeLB),
            5 => Some(Self::BalancerV3),
            6 => Some(Self::Fluid),
            _ => None,
        }
    }

    /// Safety divisor for off-chain margin deduction per pool type.
    pub fn safety_divisor(&self) -> u64 {
        match self {
            Self::UniswapV2 => 10_000,
            Self::UniswapV3 => 5_000,
            Self::Solidly => 5_000,
            Self::Algebra => 5_000,
            Self::TraderJoeLB => 2_000,
            Self::BalancerV3 => 10_000,
            Self::Fluid => 10_000,
        }
    }
}

/// On-chain pool info matching Go's OnchainPoolInfo (76 bytes on-chain).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PoolInfo {
    pub index: u64,
    pub pool_type: PoolType,
    pub pool: Address,
    pub token0: Address,
    pub token1: Address,
    pub decimals0: u8,
    pub decimals1: u8,
    pub fee: u32,
    pub active: bool,
    /// DEX name for display (e.g., "pangolin", "traderjoe_v2", "uniswap_v3")
    pub dex_name: String,
    /// Is this a Solidly stable pool?
    pub is_stable: bool,
}

/// On-chain reserve data for a pool. Union of all pool type reserve formats.
#[derive(Debug, Clone, Default)]
pub struct ReserveData {
    // V2 / Solidly / Balancer / Fluid
    pub reserve0: U256,
    pub reserve1: U256,

    // V3 / Algebra
    pub sqrt_price_x96: U256,
    pub tick: i32,
    pub liquidity: u128,
    pub dynamic_fee: u32, // Algebra only

    // TraderJoe LB
    pub reserve_x: U256,
    pub reserve_y: U256,
    pub active_id: u32,
    pub bin_step: u16,
    pub base_factor: u16,

    // Actual token balances (for V3 cap)
    pub actual_balance0: U256,
    pub actual_balance1: U256,

    pub block_number: u64,
    pub last_update_ts: u64,
}

impl ReserveData {
    /// Returns true if reserves are non-zero (pool has liquidity).
    pub fn has_liquidity(&self, pool_type: PoolType) -> bool {
        match pool_type {
            PoolType::UniswapV2 | PoolType::Solidly | PoolType::BalancerV3 | PoolType::Fluid => {
                !self.reserve0.is_zero() && !self.reserve1.is_zero()
            }
            PoolType::UniswapV3 | PoolType::Algebra => {
                self.liquidity > 0 && !self.sqrt_price_x96.is_zero()
            }
            PoolType::TraderJoeLB => {
                (!self.reserve_x.is_zero() || !self.reserve_y.is_zero()) && self.active_id > 0
            }
        }
    }
}
