use alloy::primitives::{Address, U256};
use serde::{Deserialize, Serialize};

/// Pool type enum matching the on-chain pool type encoding in SonicFlashBot contract.
/// Type 0=V2 (constant product), 1=V3 (concentrated liquidity), 2=Solidly (stable/volatile),
/// 3=Algebra (dynamic fee concentrated liquidity).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[repr(u8)]
pub enum PoolType {
    /// UniswapV2-style constant product (xy=k). Used by SpookySwap V2.
    /// Default fee: 20 bps (0.2%).
    V2 = 0,
    /// UniswapV3-style concentrated liquidity with sqrtPriceX96.
    /// Used by SpookySwap V3, Shadow CL (Ramses CL).
    /// Fee tiers: 100, 500, 3000, 10000 bps or tick spacing for Ramses.
    V3 = 1,
    /// Solidly-style AMM — stable (x^3*y + y^3*x = k) or volatile (xy=k).
    /// Used by Shadow AMM, Equalizer.
    /// Default fee: 20 bps.
    Solidly = 2,
    /// Algebra-style concentrated liquidity with dynamic fee from globalState().
    /// Used by SwapX.
    Algebra = 3,
}

impl PoolType {
    /// Convert a raw u8 from on-chain data to a PoolType.
    /// Returns None for unknown pool types.
    pub fn from_u8(v: u8) -> Option<Self> {
        match v {
            0 => Some(Self::V2),
            1 => Some(Self::V3),
            2 => Some(Self::Solidly),
            3 => Some(Self::Algebra),
            _ => None,
        }
    }

    /// Safety divisor for off-chain margin deduction per pool type.
    /// Applied as: amount_out = amount_out - amount_out / safety_divisor.
    /// Higher divisor = smaller margin = tighter estimate.
    pub fn safety_divisor(&self) -> u64 {
        match self {
            // V2: 0.4% margin per hop (1/250)
            Self::V2 => 250,
            // V3: variable by fee tier, this is the default for medium fee tiers
            Self::V3 => 200,
            // Solidly: 0.2% margin per hop (1/500)
            Self::Solidly => 500,
            // Algebra: similar to V3 but with dynamic fee uncertainty
            Self::Algebra => 200,
        }
    }

    /// V3 safety divisor based on fee tier.
    /// Lower fee tiers get tighter margins (more reliable pricing).
    pub fn v3_safety_divisor_for_fee(fee_tier: u32) -> u64 {
        if fee_tier <= 100 {
            1000 // 0.1%
        } else if fee_tier <= 500 {
            400 // 0.25%
        } else if fee_tier <= 3000 {
            200 // 0.5%
        } else if fee_tier <= 10000 {
            50 // 2%
        } else {
            20 // 5%
        }
    }

    /// Gas cost per hop for this pool type (in gas units).
    pub fn gas_per_hop(&self) -> u64 {
        match self {
            Self::V2 => 65_000,
            Self::V3 => 100_000,
            Self::Solidly => 70_000,
            Self::Algebra => 110_000,
        }
    }
}

/// On-chain pool info matching Go's OnchainPoolInfo and the SonicFlashBot contract storage.
/// This struct represents a registered pool in the flash bot contract.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PoolInfo {
    /// Unique index in the SonicFlashBot contract's pool registry.
    pub index: u64,
    /// The type of AMM (V2, V3, Solidly, Algebra).
    pub pool_type: PoolType,
    /// On-chain address of the pool contract.
    pub pool: Address,
    /// Address of token0 in the pool's pair ordering.
    pub token0: Address,
    /// Address of token1 in the pool's pair ordering.
    pub token1: Address,
    /// Decimals of token0 (e.g. 18 for wS, 6 for USDC).
    pub decimals0: u8,
    /// Decimals of token1.
    pub decimals1: u8,
    /// Fee in basis points (V2/Solidly) or tick spacing (V3/Shadow CL).
    /// For V2: typically 20 bps. For V3: 100/500/3000/10000.
    /// For Shadow CL: tick spacing values like 1, 10, 50, 100, 200.
    pub fee: u32,
    /// Whether the pool is active and should be scanned for reserves.
    pub active: bool,
    /// For Solidly pools: true = stable (x^3*y + y^3*x = k), false = volatile (xy=k).
    /// Ignored for non-Solidly pool types.
    pub is_stable: bool,
    /// Whether this is a Ramses CL pool (Shadow CL uses Ramses fork).
    /// Affects V3 math: Ramses CL uses tick spacing instead of fee tiers.
    pub is_ramses_cl: bool,
    /// Whether this is an Algebra pool (SwapX uses Algebra V4).
    /// Affects fee handling: reads dynamic fee from globalState().
    pub is_algebra: bool,
    /// DEX name for display and diagnostics (e.g. "spookyswap_v2", "shadow_cl").
    pub dex_name: String,
}

/// On-chain reserve data for a pool. Union of all pool type reserve formats.
/// Populated via Multicall3 batched calls to scanReserves() on the contract,
/// or via individual getReserves()/slot0()/globalState() calls.
#[derive(Debug, Clone)]
pub struct ReserveData {
    /// Pool index this reserve data belongs to.
    pub pool_index: u64,
    /// Whether the on-chain reserve query was successful.
    pub success: bool,

    // V2 / Solidly reserves
    /// Reserve of token0 in the pool (raw wei).
    pub reserve0: U256,
    /// Reserve of token1 in the pool (raw wei).
    pub reserve1: U256,
    /// Last block timestamp from the pool's getReserves() call.
    pub block_timestamp_last: u32,

    // V3 / Algebra concentrated liquidity fields
    /// Current sqrt price in Q64.96 fixed-point format.
    /// price = (sqrtPriceX96 / 2^96)^2.
    pub sqrt_price_x96: U256,
    /// Current tick index. Determines which liquidity positions are active.
    pub tick: i32,
    /// Active liquidity at the current tick. Used for single-tick swap math.
    pub liquidity: U256,
    /// Dynamic fee from Algebra's globalState() (basis points * 100).
    /// Only populated for PoolType::Algebra pools.
    pub dynamic_fee: u16,

    // V3 actual token balances (cap output to prevent over-estimation)
    /// Actual token0 balance held by the V3 pool contract.
    /// Used to cap calculated output: output cannot exceed actual balance.
    pub actual_balance0: U256,
    /// Actual token1 balance held by the V3 pool contract.
    pub actual_balance1: U256,

    // Solidly-specific
    /// Whether this Solidly pool uses the stable curve (x^3*y + y^3*x = k).
    /// If false, uses volatile curve (xy=k, same as V2).
    pub is_stable: bool,

    // Metadata
    /// Block number when these reserves were last updated.
    pub block_number: u64,
    /// Unix timestamp (seconds) when these reserves were last fetched.
    pub last_update_ts: u64,
}

impl ReserveData {
    /// Create a new empty ReserveData for a given pool index.
    /// All numeric fields start at zero; success=false.
    pub fn new(pool_index: u64) -> Self {
        Self {
            pool_index,
            success: false,
            reserve0: U256::ZERO,
            reserve1: U256::ZERO,
            block_timestamp_last: 0,
            sqrt_price_x96: U256::ZERO,
            tick: 0,
            liquidity: U256::ZERO,
            dynamic_fee: 0,
            actual_balance0: U256::ZERO,
            actual_balance1: U256::ZERO,
            is_stable: false,
            block_number: 0,
            last_update_ts: 0,
        }
    }

    /// Returns true if this pool has meaningful liquidity for its pool type.
    /// Used to skip empty/dead pools during route evaluation.
    pub fn has_liquidity(&self, pool_type: PoolType) -> bool {
        match pool_type {
            PoolType::V2 | PoolType::Solidly => {
                !self.reserve0.is_zero() && !self.reserve1.is_zero()
            }
            PoolType::V3 | PoolType::Algebra => {
                !self.liquidity.is_zero() && !self.sqrt_price_x96.is_zero()
            }
        }
    }

    /// Returns true if reserves are stale (not updated for longer than the given seconds).
    pub fn is_stale(&self, max_age_secs: u64, current_ts: u64) -> bool {
        if self.last_update_ts == 0 {
            return true;
        }
        current_ts.saturating_sub(self.last_update_ts) > max_age_secs
    }
}
