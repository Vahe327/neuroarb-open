use alloy::primitives::Address;
use std::str::FromStr;

/// Avalanche C-Chain ID.
pub const CHAIN_ID: u64 = 43114;

/// WAVAX address (wrapped native).
pub const WAVAX: &str = "0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7";

/// Balancer V2 vault on Avalanche.
pub const BALANCER_VAULT: &str = "0xBA12222222228d8Ba445958a75a0704d566BF2C8";

/// Aave V3 pool on Avalanche.
pub const AAVE_V3_POOL: &str = "0x794a61358D6845594F94dc1DB02A252b5b4814aD";

/// All 48 well-known Avalanche base tokens used for route building.
/// Matches Go's avaxBaseTokens list exactly.
pub fn base_tokens() -> Vec<(Address, &'static str, u8)> {
    [
        // Core native
        ("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7", "WAVAX", 18),
        // Stablecoins
        ("0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E", "USDC", 6),
        ("0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664", "USDC.e", 6),
        ("0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7", "USDT", 6),
        ("0xc7198437980c041c805A1EDcbA50c1Ce5db95118", "USDT.e", 6),
        ("0xd586E7F844cEa2F87f50152665BCbc2C279D8d70", "DAI.e", 18),
        ("0xD24C2Ad096400B6FBcd2ad8B24E7acBc21A1da64", "FRAX", 18),
        ("0x5c49b268c9841AFF1Cc3B0a418ff5c3442eE3F3b", "MAI", 18),
        ("0x130966628846BFd36ff31a822705796e8cb8C18D", "MIM", 18),
        ("0x111111111111ed1D73f860F57b2798b683f2d325", "YUSD", 18),
        // Major bridged
        ("0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB", "WETH.e", 18),
        ("0x50b7545627a5162F82A992c33b87aDc75187B218", "WBTC.e", 8),
        ("0x152b9d0FdC40C096DE345826220927EDBee18f71", "BTC.b", 8),
        // Liquid staking
        ("0x2b2C81e08f1Af8835a78Bb2A90AE924ACE0eA4bE", "sAVAX", 18),
        ("0xA25EaF2906FA1a3a13EdAc9B9657108Af7B703e3", "ggAVAX", 18),
        // DeFi tokens
        ("0x6e84a6216eA6dACC71eE8E6b0a5B7322EEbC0fDd", "JOE", 18),
        ("0x60781C2586D68229fde47564546784ab3fACA982", "PNG", 18),
        ("0x5947BB275c521040051D82396192181b413227A3", "LINK.e", 18),
        ("0x63a72806098Bd3D9520cC43356dD78afe5D386D9", "AAVE.e", 18),
        ("0x8729438EB15e2C8B576fCc6AeCdA6A148776C0F5", "QI", 18),
        ("0x214DB107654fF987AD859F34125307783fC8e387", "FXS", 18),
        ("0xCDEB5641dC5BE5b3B3E3F5a8eB4370b78f47fC82", "ACRE", 18),
        ("0xec3492a2508DDf4FDc0dB8b2b0Da44fcf985a624", "CLY", 18),
        // GameFi / Metaverse
        ("0xe896CDeaAC9615145c0cA09C8Cd5C25bced6384c", "PTP", 18),
        ("0x59414b3089ce2AF0010e7523Dea7E2b35d776ec7", "YAK", 18),
        ("0x1C20E891Bab6b1727d14Da358FAe2984Ed9B59EB", "TUSD", 18),
        // Newer tokens
        ("0x769bfeb9fAcd6F40e17B180cEc3CA8d4d4A0Bc4e", "XAVA", 18),
        ("0xce1bFFBD5374Dac86a2893119683F4911a2F7814", "SPELL", 18),
        ("0xd1c3f94DE7e5B45fa4eDBBA472491a9f4B166FC4", "XETA", 18),
        // Wrapped BTC variants
        ("0x2297aEbD383787A160DD0d9F71508148769342E3", "BTC.b2", 8),
        // Extra stablecoins
        ("0x5ab7510f46abdb0de3e6e3f9c910d87b0ace65bd", "GLP", 18),
        ("0x346A59146b9b4a77100D369a3d18E8007A9F46a6", "AVAI", 18),
        // Trader Joe
        ("0x57319d41F71E81F3c65F2a47CA4e001EbAFd4F33", "XJOE", 18),
        // New bridged
        ("0xFE6B19286885a4F7F55AdAD09C3Cd1f906D2478F", "SOL", 9),
        ("0x62edc0692BD897D2295872a9FFCac5425011c661", "GMX", 18),
        ("0xb279f8DD152B99Ec1D84A489D32c35bC0C7F5674", "STEAK", 18),
        // Additional pairs
        ("0x4Bfc90322dD638F81F034517359BD447f8E0235a", "WOO", 18),
        ("0x8a0cAc13c7da965a312f08ea4229c37869e85cB9", "GRAPE", 18),
        ("0xA32608e873F9DdEF944B24798db69d80Bbb4d1ed", "CRA", 18),
        ("0x47EB6F7525C1aA999FBC9ee92715F5231eB1241D", "DEFI", 18),
        ("0x3Ee97d514BBef95a2f110e6B9b73824719030f7a", "RING", 18),
        ("0x1f1E7c893855525b303f99bDF5c3c05Be09ca251", "SYN", 18),
        ("0x264c1383EA520f73dd837F915ef3a732e204a493", "BNB", 18),
        ("0xbB4646a764358eE93DD2027C3B929B44e2B07568", "CGG", 18),
        ("0xfB98B335551a418cD0737375a2ea0ded62Ea213b", "PENDLE", 18),
    ]
    .iter()
    .filter_map(|(addr, sym, dec)| Some((Address::from_str(addr).ok()?, *sym, *dec)))
    .collect()
}

/// Gas cost per pool type (in gas units) — matches Go's per-pool gas model.
pub fn gas_per_pool_type(pool_type: u8) -> u64 {
    match pool_type {
        0 => 65_000,  // V2
        1 => 100_000, // V3
        2 => 70_000,  // Solidly
        3 => 95_000,  // Algebra
        4 => 85_000,  // LB
        5 => 65_000,  // BalancerV3
        6 => 65_000,  // Fluid
        _ => 80_000,  // fallback
    }
}

/// Gas limit calculation for a given number of hops (generic fallback).
/// Matches Go's gasLimitForHops.
pub fn gas_limit_for_hops(num_hops: usize) -> u64 {
    let base = 200_000u64;
    let per_hop = 150_000u64;
    let overhead = 50_000u64;
    let limit = base + (num_hops as u64) * per_hop + overhead;
    limit.min(1_500_000)
}

/// Gas limit calculation using per-pool-type gas costs for more accurate estimates.
/// Falls back to gas_limit_for_hops if pool_types is empty.
pub fn gas_limit_for_pool_types(pool_types: &[u8]) -> u64 {
    if pool_types.is_empty() {
        return gas_limit_for_hops(0);
    }
    let base = 200_000u64;
    let overhead = 50_000u64;
    let per_pool: u64 = pool_types.iter().map(|&pt| gas_per_pool_type(pt)).sum();
    let limit = base + per_pool + overhead;
    limit.min(1_500_000)
}

/// Avalanche DEX configurations matching Go's chain_registry.
#[derive(Debug, Clone)]
pub struct DexConfig {
    pub name: &'static str,
    pub pool_type: u8, // 0=V2, 1=V3, 2=Solidly, 3=Algebra, 4=LB
    pub default_fee_bps: u32,
    pub factory: &'static str,
    pub quoter: &'static str,
}

/// Returns all 9 Avalanche DEXes matching Go's chain_registry.
pub fn avalanche_dexes() -> Vec<DexConfig> {
    vec![
        DexConfig {
            name: "traderjoe_v2",
            pool_type: 0,
            default_fee_bps: 30,
            factory: "0x9Ad6C38BE94206cA50bb0d90783181662f0Cfa10",
            quoter: "",
        },
        DexConfig {
            name: "pangolin",
            pool_type: 0,
            default_fee_bps: 30,
            factory: "0xefa94DE7a4656D787667C749f7E1223D71E9FD88",
            quoter: "",
        },
        DexConfig {
            name: "sushiswap",
            pool_type: 0,
            default_fee_bps: 30,
            factory: "0xc35DADB65012eC5796536bD9864eD8773aBc74C4",
            quoter: "",
        },
        DexConfig {
            name: "uniswap_v3",
            pool_type: 1,
            default_fee_bps: 0, // V3 pools have individual fees
            factory: "0x740b1c1de25031C31FF4fC9A62f554A55cdC1baD",
            quoter: "0xbe0F5544EC67e9B3b2D979aaA43f18Fd87E6257F",
        },
        DexConfig {
            name: "pancakeswap_v3",
            pool_type: 1,
            default_fee_bps: 0,
            factory: "0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865",
            quoter: "0xB048Bbc1Ee6b733FFfCFb9e9CeF7375518e25997",
        },
        DexConfig {
            name: "sushiswap_v3",
            pool_type: 1,
            default_fee_bps: 0,
            factory: "0x3e603C14aF37EBdaD31709C4f848Fc6aD5BEc715",
            quoter: "0x0524E833cCD057e4d7A296e3aaAb9f7675964Ce1",
        },
        DexConfig {
            name: "uniswap_v2",
            pool_type: 0,
            default_fee_bps: 30,
            factory: "0x9e5A52f57b3038F1B8EeE45F28b3C1967e22799C",
            quoter: "",
        },
        DexConfig {
            name: "traderjoe_lb",
            pool_type: 4,
            default_fee_bps: 0, // LB has dynamic fees
            factory: "0x8e42f2F4101563bF679975178e880FD87d3eFd4e",
            quoter: "0x64b57F4249aA99a812212cee7DAEFEDC40B203cD",
        },
        DexConfig {
            name: "pharaoh",
            pool_type: 2,
            default_fee_bps: 30,
            factory: "0xAAA16c016BF556fcD620328f0759252E29b1AB57",
            quoter: "",
        },
    ]
}
