use alloy::primitives::{Address, B256};
use std::collections::{HashMap, HashSet};
use std::str::FromStr;

/// Sonic chain ID.
pub const CHAIN_ID: u64 = 146;

// CONTRACT ADDRESSES

/// SonicFlashBot arbitrage contract.

/// BEETS Vault (Balancer V2) — 0% flash loan fee. Primary flash source.
pub const BEETS_VAULT: &str = "0xBA12222222228d8Ba445958a75a0704d566BF2C8";

/// Aave V3 Pool — 0.05% flash loan fee. Secondary backup flash source.
pub const AAVE_V3_POOL: &str = "0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3";

/// Multicall3 universal contract (same address on all EVM chains).
pub const MULTICALL3: &str = "0xcA11bde05977b3631167028862bE2a173976CA11";

/// SonicLiquidationBot contract.
pub const LIQUIDATION_BOT: &str = "0x9b90B8F9cbDc92729F8604FAa3F4408119FF0D0A";

/// SonicLiquidationBot FeeM variant.

/// Aave V3 Data Provider on Sonic.
pub const AAVE_V3_DATA_PROVIDER: &str = "0xc0a344398908214f8aB1A78a1E1f3C3b8dff21a9";

/// Executor wallet address (public, not secret).

// POOL TYPE CONSTANTS

/// V2 constant product (xy=k). SpookySwap V2.
pub const POOL_TYPE_V2: u8 = 0;

/// V3 concentrated liquidity (sqrtPriceX96). SpookySwap V3, Shadow CL.
pub const POOL_TYPE_V3: u8 = 1;

/// Solidly stable (x^3*y + y^3*x = k) / volatile (xy=k). Shadow AMM, Equalizer.
pub const POOL_TYPE_SOLIDLY: u8 = 2;

/// Algebra dynamic fee concentrated liquidity. SwapX.
pub const POOL_TYPE_ALGEBRA: u8 = 3;

// BASE TOKENS (11) — used for route building and flash loan sources

/// All 11 Sonic base tokens with address, symbol, and decimals.
/// These tokens serve as route endpoints (flash loan tokens) and intermediate hops.
pub fn base_tokens() -> Vec<(Address, &'static str, u8)> {
    [
        ("0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38", "wS", 18),
        ("0xE5DA20F15420aD15DE0fa650600aFc998bbE3955", "stS", 18),
        ("0x9F0dF7799F6FdAd409300080cfF680f5A23Df4b1", "wOS", 18),
        ("0x29219dd400f2Bf60E5a23d13Be72B486D4038894", "USDC", 6),
        ("0x6047828dc181963ba44974801FF68e538dA5eaF9", "USDT", 6),
        ("0xd3DCe716f3eF535C5Ff8d041c1A41C3bd89b97aE", "scUSD", 18),
        ("0x50c42dEAcD8Fc9773493ED674b675bE577f2634b", "WETH", 18),
        ("0x0555E30da8f98308EdB960aa94C0Db47230d2B9c", "WBTC", 8),
        ("0x3bcE5CB273F0F148010BbEa2470e7b5df84C7812", "scETH", 18),
        ("0x2D0E0814E62D80056181F5cd932274405966e4f0", "BEETS", 18),
        ("0x3333b97138D4b086720b5aE8A7844b1345a33333", "SHADOW", 18),
    ]
    .iter()
    .filter_map(|(addr, sym, dec)| Some((Address::from_str(addr).ok()?, *sym, *dec)))
    .collect()
}

/// Additional well-known tokens on Sonic (not base tokens but commonly seen in pools).
pub fn additional_tokens() -> Vec<(Address, &'static str, u8)> {
    [
        ("0xd8Abc2B16bCA24A498EF6E3bB54C60a40e0aa1fA", "axlUSDC", 6),
        ("0x80Eede496655FB9047DD39d9f418d5483ED600df", "frxUSD", 18),
        ("0xe715cba7b5ccb33790cebff1436809d36cb17e57", "EURC.e", 18),
        ("0x12e66C8F215DddC4d64355256E3C7c40e79B1fC3", "SolvBTC", 18),
        ("0x541FD749B7b4dF6e9B891b1eA9F40C0dB24a5b49", "LBTC", 18),
        ("0x2F6F07CDcf3588944Bf4C42aC74ff24bF56e7590", "STG", 18),
        ("0xddF26B42C1d903De8962d3F79a74a501420d5f19", "EQUAL", 18),
        ("0xA04BC7140c26fc9Bb1f36b1a604C7a5a88fb0e70", "SWPx", 18),
        ("0xc3eC80343bFFC57E01BdBe2db926b56982814A29", "SILO", 18),
        ("0x5cc61a78f164885776AA610fb0FE1257df78E59B", "BOO", 18),
    ]
    .iter()
    .filter_map(|(addr, sym, dec)| Some((Address::from_str(addr).ok()?, *sym, *dec)))
    .collect()
}

/// Build a token decimals map from base + additional tokens.
/// Returns: address -> decimals.
pub fn token_decimals_map() -> HashMap<Address, u8> {
    let mut map = HashMap::new();
    for (addr, _, dec) in base_tokens() {
        map.insert(addr, dec);
    }
    for (addr, _, dec) in additional_tokens() {
        map.insert(addr, dec);
    }
    map
}

/// Build a token symbol map from base + additional tokens.
/// Returns: address -> symbol.
pub fn token_symbol_map() -> HashMap<Address, &'static str> {
    let mut map = HashMap::new();
    for (addr, sym, _) in base_tokens() {
        map.insert(addr, sym);
    }
    for (addr, sym, _) in additional_tokens() {
        map.insert(addr, sym);
    }
    map
}

/// Set of safe tokens that should NEVER be blacklisted (all 11 base tokens).
pub fn safe_token_set() -> HashSet<Address> {
    base_tokens().iter().map(|(addr, _, _)| *addr).collect()
}

/// Set of staked/LST tokens with phantom profit risk.
/// Routes through these tokens are capped at lst_profit_cap_usd.
pub fn staked_token_set() -> HashSet<Address> {
    [
        "0xE5DA20F15420aD15DE0fa650600aFc998bbE3955", // stS
        "0x9F0dF7799F6FdAd409300080cfF680f5A23Df4b1", // wOS
    ]
    .iter()
    .filter_map(|s| Address::from_str(s).ok())
    .collect()
}

// DEX FACTORIES

/// Sonic DEX configuration for factory addresses and pool type mappings.
#[derive(Debug, Clone)]
pub struct DexConfig {
    /// Human-readable DEX name.
    pub name: &'static str,
    /// Pool type constant (0=V2, 1=V3, 2=Solidly, 3=Algebra).
    pub pool_type: u8,
    /// Default fee in basis points (0 for V3/Algebra which have per-pool fees).
    pub default_fee_bps: u32,
    /// Factory contract address.
    pub factory: &'static str,
    /// Whether this is a Ramses CL fork (Shadow CL).
    pub is_ramses_cl: bool,
    /// Whether this is an Algebra fork (SwapX).
    pub is_algebra: bool,
    /// How to discover pools from this factory.
    pub discovery_method: DiscoveryMethod,
    /// V3 fee tiers for combinatorial discovery (e.g. [100, 500, 3000, 10000]).
    pub fee_tiers: Option<&'static [u32]>,
    /// Ramses CL tick spacings for combinatorial discovery (e.g. [1, 10, 50, 100, 200]).
    pub tick_spacings: Option<&'static [i32]>,
}

/// Discovery method for each factory type.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DiscoveryMethod {
    /// V2/Solidly: allPairs(i) enumeration
    PairCreated,
    /// V3: getPool(tokenA, tokenB, fee) combinatorial
    PoolCreatedV3,
    /// Ramses CL: getPool(tokenA, tokenB, tickSpacing) combinatorial
    PoolCreatedRamses,
    /// Algebra: poolByPair(tokenA, tokenB) combinatorial
    AlgebraPool,
}

/// All 10 Sonic DEX factories (6 existing + 4 new).
pub fn sonic_dex_factories() -> Vec<DexConfig> {
    vec![
        // Existing factories
        DexConfig {
            name: "spookyswap_v2",
            pool_type: POOL_TYPE_V2,
            default_fee_bps: 20,
            factory: "0xEE4bC42157cf65291Ba2FE839AE127e3Cc76f741",
            is_ramses_cl: false,
            is_algebra: false,
            discovery_method: DiscoveryMethod::PairCreated,
            fee_tiers: None,
            tick_spacings: None,
        },
        DexConfig {
            name: "spookyswap_v3",
            pool_type: POOL_TYPE_V3,
            default_fee_bps: 0,
            factory: "0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad",
            is_ramses_cl: false,
            is_algebra: false,
            discovery_method: DiscoveryMethod::PoolCreatedV3,
            fee_tiers: Some(&[100, 500, 3000, 10000]),
            tick_spacings: None,
        },
        DexConfig {
            name: "shadow_cl",
            pool_type: POOL_TYPE_V3,
            default_fee_bps: 0,
            factory: "0xcD2d0637c94fe77C2896BbCBB174cefFb08DE6d7",
            is_ramses_cl: true,
            is_algebra: false,
            discovery_method: DiscoveryMethod::PoolCreatedRamses,
            fee_tiers: None,
            tick_spacings: Some(&[1, 10, 50, 100, 200]),
        },
        DexConfig {
            name: "shadow_solidly",
            pool_type: POOL_TYPE_SOLIDLY,
            default_fee_bps: 20,
            factory: "0x2dA25E7446A70D7be65fd4c053948BEcAA6374c8",
            is_ramses_cl: false,
            is_algebra: false,
            discovery_method: DiscoveryMethod::PairCreated,
            fee_tiers: None,
            tick_spacings: None,
        },
        DexConfig {
            name: "equalizer",
            pool_type: POOL_TYPE_SOLIDLY,
            default_fee_bps: 20,
            factory: "0xDDD9845Ba0D8f38d3045f804f67A1a8B9A528FcC",
            is_ramses_cl: false,
            is_algebra: false,
            discovery_method: DiscoveryMethod::PairCreated,
            fee_tiers: None,
            tick_spacings: None,
        },
        DexConfig {
            name: "swapx",
            pool_type: POOL_TYPE_ALGEBRA,
            default_fee_bps: 0,
            factory: "0x8121a3F8c4176E9765deEa0B95FA2BDfD3016794",
            is_ramses_cl: false,
            is_algebra: true,
            discovery_method: DiscoveryMethod::AlgebraPool,
            fee_tiers: None,
            tick_spacings: None,
        },
        // New factories (verified on-chain 2026-03-24)
        DexConfig {
            name: "wagmi_v3",
            pool_type: POOL_TYPE_V3,
            default_fee_bps: 0,
            factory: "0x56CFC796bC88C9c7e1b38C2b0aF9B7120B079aef",
            is_ramses_cl: false,
            is_algebra: false,
            discovery_method: DiscoveryMethod::PoolCreatedV3,
            fee_tiers: Some(&[100, 500, 3000, 10000]),
            tick_spacings: None,
        },
        DexConfig {
            name: "silverswap",
            pool_type: POOL_TYPE_ALGEBRA,
            default_fee_bps: 0,
            factory: "0xb860200BD68dc39cEAfd6ebb82883f189f4CdA76",
            is_ramses_cl: false,
            is_algebra: true,
            discovery_method: DiscoveryMethod::AlgebraPool,
            fee_tiers: None,
            tick_spacings: None,
        },
        DexConfig {
            name: "metropolis_v2",
            pool_type: POOL_TYPE_V2,
            default_fee_bps: 20,
            factory: "0x1570300e9cFEC66c9Fb0C8bc14366C86EB170Ad0",
            is_ramses_cl: false,
            is_algebra: false,
            discovery_method: DiscoveryMethod::PairCreated,
            fee_tiers: None,
            tick_spacings: None,
        },
        DexConfig {
            name: "sushiswap_v3",
            pool_type: POOL_TYPE_V3,
            default_fee_bps: 0,
            factory: "0x46b3fdf7b5cde91ac049936bf0bdb12c5d22202e",
            is_ramses_cl: false,
            is_algebra: false,
            discovery_method: DiscoveryMethod::PoolCreatedV3,
            fee_tiers: Some(&[100, 500, 3000, 10000]),
            tick_spacings: None,
        },
    ]
}

// ROUTERS (for mempool monitoring — match TX.To against these)

/// Known DEX router addresses on Sonic.
/// Used by the mempool scanner to identify swap transactions for backrun opportunities.
pub fn known_routers() -> Vec<(Address, &'static str)> {
    [
        (
            "0x1D368773735ee1E678950B7A97bcA2CafB330CDc",
            "Shadow Router",
        ),
        (
            "0x5543c6176FEb9B4b179078205d7C29EEa2e2d695",
            "Shadow Swap Router",
        ),
        (
            "0x3D4a5908C66e51D40A38b64c26528e73755Ed95e",
            "Shadow CL Router",
        ),
        (
            "0xcC6169aA1E879d3a4227536671F85afdb2d23fAD",
            "Equalizer V3 Router",
        ),
        (
            "0x7635cD591CFE965bE8beC60Da6eA69b6dcD27e4b",
            "Equalizer V2 Router",
        ),
        (
            "0xa6AD18C2aC47803E193F75c3677b14BF19B94883",
            "SpookySwap V2 Router",
        ),
        (
            "0x0C2BC01d435CfEb2DC6Ad7cEC0E473e2DBaBdd87",
            "SpookySwap V3 Router",
        ),
        ("0x0FeEE982e3C820E428C94966e4bADA94Fb95c5d7", "SwapX Router"),
        // New routers (Wagmi, Metropolis, SilverSwap, SushiSwap)
        (
            "0x1Ac569879EF7EacB17CC373EF801cDcE4acCdeD5",
            "Wagmi SwapRouter02",
        ),
        (
            "0xC81dAe2Cdf2f6C0076aE3E174a54985040626D19",
            "Wagmi UniversalRouter",
        ),
        (
            "0x9282a6C62932431B127753C1CD2ac4F6cC4CFD49",
            "Wagmi SwapRouter",
        ),
        (
            "0x95a7e403d7cF20F675fF9273D66e94d35ba49fA3",
            "Metropolis V2 Router",
        ),
        (
            "0x4882198dd2064D1E35b24735e6B9E5e3B45AcD6b",
            "SilverSwap Router",
        ),
    ]
    .iter()
    .filter_map(|(addr, name)| Some((Address::from_str(addr).ok()?, *name)))
    .collect()
}

/// Build a HashSet of known router addresses for O(1) lookup in mempool scanner.
pub fn known_router_set() -> HashSet<Address> {
    known_routers().iter().map(|(addr, _)| *addr).collect()
}

// AGGREGATORS (for mempool backrun opportunities)

/// Known aggregator addresses on Sonic.
/// Aggregator transactions often involve multiple pools and create backrun opportunities.
pub fn known_aggregators() -> Vec<(Address, &'static str)> {
    [
        ("0xaC041Df48dF9791B0654f1Dbbf2CC8450C5f2e9D", "Odos V3"),
        ("0x6131B5fae19EA4f9D964eAc0408E4408b66337b5", "KyberSwap"),
        ("0xDC13700Db7F7CdA382e10DbA643574abDeD4FD5b", "Banana Gun"),
        ("0x111111125421cA6dc452d289314280a0f8842A65", "1inch V6"),
        ("0x6352a56caadC4F1E25CD6c75970Fa768A3304e64", "OpenOcean"),
        ("0x1231DEB6f5749EF6cE6943a275A1D3E7486F4EaE", "LiFi/Jumper"),
        ("0x663DC15D3C1aC63ff12E45Ab68FeA3F0a883C251", "deBridge"),
        ("0x6A000F20005980200259B80c5102003040001068", "Paraswap V6"),
        ("0x3a23F943181408EAC424116Af7b7790c94Cb97a5", "Socket"),
        ("0x69460570c93f9DE5E2edbC3052bf10125f0Ca22d", "Rango V2"),
        ("0x80EbA3855878739F4710233A8a19d89Bdd2ffB8E", "Enso"),
    ]
    .iter()
    .filter_map(|(addr, name)| Some((Address::from_str(addr).ok()?, *name)))
    .collect()
}

/// Build a HashSet of known aggregator addresses for O(1) lookup.
pub fn known_aggregator_set() -> HashSet<Address> {
    known_aggregators().iter().map(|(addr, _)| *addr).collect()
}

// GAS ESTIMATION CONSTANTS

/// Base gas overhead for flash loan setup/teardown (constant across all routes).
pub const BASE_GAS: u64 = 80_000;

/// Gas cost per V2 (constant product) hop.
pub const GAS_PER_V2_HOP: u64 = 65_000;

/// Gas cost per V3 (concentrated liquidity) hop.
pub const GAS_PER_V3_HOP: u64 = 100_000;

/// Gas cost per Solidly (stable/volatile) hop.
pub const GAS_PER_SOLIDLY_HOP: u64 = 70_000;

/// Gas cost per Algebra (dynamic fee CL) hop.
pub const GAS_PER_ALGEBRA_HOP: u64 = 110_000;

/// Gas cost for unknown pool types (fallback).
pub const GAS_PER_UNKNOWN_HOP: u64 = 85_000;

/// Gas cost per hop by pool type.
pub fn gas_per_pool_type(pool_type: u8) -> u64 {
    match pool_type {
        POOL_TYPE_V2 => GAS_PER_V2_HOP,
        POOL_TYPE_V3 => GAS_PER_V3_HOP,
        POOL_TYPE_SOLIDLY => GAS_PER_SOLIDLY_HOP,
        POOL_TYPE_ALGEBRA => GAS_PER_ALGEBRA_HOP,
        _ => GAS_PER_UNKNOWN_HOP,
    }
}

/// Sonic base gas limit formula: min(base + hops * per_hop, max).
/// Matches Go's sonicGasLimitForHops().
pub fn gas_limit_for_hops(num_hops: usize) -> u64 {
    let base: u64 = 500_000;
    let per_hop: u64 = 800_000;
    let max_limit: u64 = 8_000_000;
    let limit = base + (num_hops as u64) * per_hop;
    limit.min(max_limit)
}

/// Maximum gas price in gwei before rejecting execution.
pub const MAX_GAS_PRICE_GWEI: u64 = 200;

/// Default gas tip cap in gwei (EIP-1559 maxPriorityFeePerGas).
pub const GAS_TIP_CAP_GWEI: u64 = 1;

/// Sonic base fee fallback in gwei (LAW G: 1 gwei, NOT 50 gwei).
pub const BASE_FEE_FALLBACK_GWEI: u64 = 1;

// EVENT TOPIC HASHES

/// Sync event topic0 (V2/Solidly pools).
/// keccak256("Sync(uint112,uint112)")
pub fn sync_event_topic() -> B256 {
    B256::from_str("0x1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1")
        .expect("valid constant sync event topic hash")
}

/// Swap event topic0 (V3 pools).
/// keccak256("Swap(address,address,int256,int256,uint160,uint128,int24)")
pub fn swap_event_topic() -> B256 {
    B256::from_str("0xc42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67")
        .expect("valid constant swap event topic hash")
}

// Factory event topics (for pool discovery)

/// PairCreated(address indexed token0, address indexed token1, address pair, uint256)
/// Used by V2 and Solidly factories.
pub fn pair_created_topic() -> B256 {
    B256::from_str("0x0d3648bd0f6ba80134a33ba9275ac585d9d315f0ad8355cddefde31afa28d0e9")
        .expect("valid PairCreated topic hash")
}

/// PoolCreated(address indexed token0, address indexed token1, uint24 indexed fee, int24 tickSpacing, address pool)
/// Used by V3 factories (Uniswap V3, Wagmi, SushiSwap V3, SpookySwap V3).
pub fn pool_created_v3_topic() -> B256 {
    B256::from_str("0x783cca1c0412dd0d695e784568c96da2e9c22ff989357a2e8b1d9b2b4e6b7118")
        .expect("valid V3 PoolCreated topic hash")
}

/// Pool(address indexed token0, address indexed token1, address pool)
/// Used by Algebra factories (SwapX, SilverSwap).
pub fn algebra_pool_created_topic() -> B256 {
    B256::from_str("0x91ccaa7a278130b65168c3a0c8d3bcae84cf5e43704342bd3ec0b59e59c036db")
        .expect("valid Algebra Pool topic hash")
}

/// All factory event topics for subscription filter.
pub fn factory_event_topics() -> Vec<B256> {
    vec![
        pair_created_topic(),
        pool_created_v3_topic(),
        algebra_pool_created_topic(),
    ]
}

/// All factory addresses for subscription filter.
pub fn factory_addresses() -> Vec<Address> {
    sonic_dex_factories()
        .iter()
        .filter_map(|f| Address::from_str(f.factory).ok())
        .collect()
}

/// Build factory address → DexConfig name lookup map.
pub fn factory_address_to_config() -> HashMap<Address, DexConfig> {
    sonic_dex_factories()
        .into_iter()
        .filter_map(|f| Address::from_str(f.factory).ok().map(|addr| (addr, f)))
        .collect()
}

// REVERT ERROR SELECTORS (first 4 bytes of keccak256 of error signature)

/// Custom error selectors from SonicFlashBot contract.
/// Used to parse revert reasons from failed eth_call simulations.
pub fn revert_selectors() -> HashMap<[u8; 4], &'static str> {
    let mut map = HashMap::new();
    map.insert(hex_selector("82b42900"), "Unauthorized");
    map.insert(hex_selector("ab35696f"), "ContractPaused");
    map.insert(hex_selector("37ed32e8"), "ReentrantCall");
    map.insert(hex_selector("9a36fd9c"), "InvalidPhase");
    map.insert(hex_selector("1ab7da6b"), "DeadlineExpired");
    map.insert(hex_selector("c5fb504c"), "GasPriceTooHigh");
    map.insert(hex_selector("4e88422a"), "InsufficientProfit");
    map.insert(hex_selector("2083cd40"), "InvalidPool");
    map.insert(hex_selector("7862e959"), "InvalidBatchSize");
    map.insert(hex_selector("71815202"), "PoolNotActive");
    map.insert(hex_selector("e6c4247b"), "InvalidAddress");
    map.insert(hex_selector("90b8ec18"), "TransferFailed");
    map.insert(hex_selector("81ceff30"), "SwapFailed");
    map.insert(hex_selector("ced0f98c"), "InvalidCallbackCaller");
    map.insert(hex_selector("25f20c6d"), "NoStepsProvided");
    map.insert(hex_selector("e61debdd"), "InvalidStepIndex");
    map.insert(hex_selector("a932492f"), "Solidly_K_invariant");
    map.insert(hex_selector("4e487b71"), "Panic");
    map
}

/// Parse a 4-byte hex string into a selector array.
fn hex_selector(hex_str: &str) -> [u8; 4] {
    let bytes = hex::decode(hex_str).expect("valid constant hex selector");
    let mut selector = [0u8; 4];
    selector.copy_from_slice(&bytes[..4]);
    selector
}

// V3 MATH CONSTANTS

/// Q96 constant for V3 sqrtPriceX96 math: 2^96.
pub fn q96() -> alloy::primitives::U256 {
    alloy::primitives::U256::from(1u128) << 96
}

/// Q192 constant for V3 price math: 2^192 (Q96 * Q96).
pub fn q192() -> alloy::primitives::U256 {
    alloy::primitives::U256::from(1u128) << 192
}

/// Shadow CL tick spacing values used for pool discovery.
pub const SHADOW_CL_TICK_SPACINGS: &[i32] = &[1, 10, 50, 100, 200];

/// SpookySwap V3 fee tiers in basis points.
pub const SPOOKY_V3_FEE_TIERS: &[u32] = &[100, 500, 3000, 10000];

/// Minimum V3 tiny balance threshold (skip pools with balance below this).
pub const V3_MIN_BALANCE_WEI: u64 = 1_000;

/// Maximum ratio of virtual reserves to actual balance before flagging as unreliable.
/// If virtual_reserve / actual_balance > this ratio, skip the pool.
pub const V3_MAX_VIRTUAL_TO_ACTUAL_RATIO: u64 = 10;

/// Maximum percentage of actual V3 balance that can be used as output (80%).
pub const V3_MAX_OUTPUT_PCT: u64 = 80;

/// Final safety margin percentage applied to all V3 outputs (5%).
pub const V3_FINAL_SAFETY_PCT: u64 = 5;

/// Maximum tick crossings for multi-tick V3 simulation.
pub const V3_MAX_TICK_CROSSINGS: u32 = 5;

/// Liquidity reduction factor per tick crossing in multi-tick V3 simulation (35%).
pub const V3_LIQUIDITY_REDUCTION_PER_TICK_PCT: u64 = 35;

/// Threshold for single-tick vs multi-tick V3 simulation (2% of tick capacity).
pub const V3_SINGLE_TICK_THRESHOLD_PCT: u64 = 2;

/// Maximum remaining amount after tick crossings before returning None (20%).
pub const V3_MAX_REMAINING_AFTER_CROSSINGS_PCT: u64 = 20;

/// Solidly stable swap minimum reserve threshold (1e18 wei) to prevent rounding errors.
pub const SOLIDLY_MIN_RESERVE_WEI: u128 = 1_000_000_000_000_000_000;

// ROUTE LIMITS

/// Maximum total precomputed routes.
pub const MAX_ROUTES: usize = 500_000;

/// Maximum 4-hop routes (subset of MAX_ROUTES).
pub const MAX_4HOP_ROUTES: usize = 200_000;

/// Multicall3 batch size for reserve scanning.
pub const MULTICALL_BATCH_SIZE: usize = 200;

// DIAGNOSTIC COUNTER NAMES

/// Diagnostic counter names matching Go's diag* constants.
pub const DIAG_MISSING_POOL: &str = "missing_pool";
pub const DIAG_INACTIVE: &str = "inactive";
pub const DIAG_DEAD_RESERVES: &str = "dead_reserves";
pub const DIAG_V3_STALE: &str = "v3_stale";
pub const DIAG_NO_TOKEN_PRICE: &str = "no_token_price";
pub const DIAG_FLASH_ZERO: &str = "flash_zero";
pub const DIAG_QUICK_CHECK: &str = "quick_check";
pub const DIAG_TERNARY: &str = "ternary";
pub const DIAG_FLASH_FEE: &str = "flash_fee";
pub const DIAG_GAS_COST: &str = "gas_cost";
pub const DIAG_DUST_LIQ: &str = "dust_liq";
pub const DIAG_PASSED: &str = "passed";
pub const DIAG_MIN_PROFIT: &str = "min_profit";
pub const DIAG_METADATA_BAD: &str = "metadata_bad";
pub const DIAG_DUP_POOL: &str = "dup_pool";
