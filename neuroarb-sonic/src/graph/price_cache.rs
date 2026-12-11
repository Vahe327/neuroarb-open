use alloy::primitives::{Address, U256};
use rust_decimal::Decimal;
use std::collections::HashMap;
use std::str::FromStr;
use tracing::warn;

use crate::types::{PoolInfo, PoolType, ReserveData};

use super::builder::{
    addr, SONIC_AXLUSDC, SONIC_EURC, SONIC_FRXUSD, SONIC_LBTC, SONIC_SCETH, SONIC_SCUSD,
    SONIC_SOLVBTC, SONIC_STS, SONIC_USDC, SONIC_USDT, SONIC_WBTC, SONIC_WETH, SONIC_WOS, SONIC_WS,
};

use super::amm_math::is_stablecoin;

//  PRICE CACHE

/// Per-cycle token price cache. Built once from on-chain reserves before parallel
/// route evaluation. All evaluator threads read from this; no writes during evaluation.
pub struct PriceCache {
    prices: HashMap<Address, Decimal>,
}

/// Sanity check: is the derived price within expected bounds for known token categories?
/// Prevents BFS from assigning $84K to stS or $700K to SHADOW.
fn price_sane(token: Address, price: Decimal) -> bool {
    let sts = addr(SONIC_STS);
    let wos = addr(SONIC_WOS);
    let weth = addr(SONIC_WETH);
    let sceth = addr(SONIC_SCETH);
    let wbtc = addr(SONIC_WBTC);
    let solvbtc = addr(SONIC_SOLVBTC);
    let lbtc = addr(SONIC_LBTC);
    let eurc = addr(SONIC_EURC);

    let d001 = Decimal::from_str("0.01").unwrap_or(Decimal::ZERO);
    let d100 = Decimal::new(100, 0);
    let d100k = Decimal::new(100_000, 0);
    let d10k = Decimal::new(10_000, 0);
    let d500k = Decimal::new(500_000, 0);
    let d050 = Decimal::from_str("0.50").unwrap_or(Decimal::ZERO);
    let d3 = Decimal::new(3, 0);
    let d_tiny = Decimal::from_str("0.0000001").unwrap_or(Decimal::ZERO);

    if token == sts || token == wos {
        return price > d001 && price < d100;
    }
    if token == weth || token == sceth {
        return price > d100 && price < d100k;
    }
    if token == wbtc || token == solvbtc || token == lbtc {
        return price > d10k && price < d500k;
    }
    if token == eurc {
        return price > d050 && price < d3;
    }
    // Unknown tokens: allow $0.0000001 to $100K
    price > d_tiny
}

impl PriceCache {
    /// Build price cache from reserves. Two-pass derivation from anchor tokens (wS + stablecoins).
    /// sonic_price_usd: external oracle price for wS (Sonic native token).
    pub fn build(
        sonic_price_usd: Decimal,
        reserves: &HashMap<u64, ReserveData>,
        pools: &HashMap<u64, PoolInfo>,
    ) -> Self {
        let mut cache: HashMap<Address, Decimal> = HashMap::with_capacity(256);

        // Seed: wS price from external oracle
        let ws = addr(SONIC_WS);
        if sonic_price_usd.is_sign_positive() && sonic_price_usd > Decimal::ZERO {
            cache.insert(ws, sonic_price_usd);
        }

        // Seed: stablecoins at $1.00 (anchors, never overwritten)
        let one = Decimal::ONE;
        cache.insert(addr(SONIC_USDC), one);
        cache.insert(addr(SONIC_USDT), one);
        cache.insert(addr(SONIC_SCUSD), one);
        cache.insert(addr(SONIC_AXLUSDC), one);
        cache.insert(addr(SONIC_FRXUSD), one);

        // Two-pass derivation
        derive_prices_from_pools(&mut cache, reserves, pools);
        derive_prices_from_pools(&mut cache, reserves, pools);

        // Sanity sweep: remove insane prices ($500K cap matches per-token BTC bound)
        let max_sane = Decimal::new(500_000, 0);
        let mut insane_count = 0;
        cache.retain(|_tok, p| {
            if *p > max_sane {
                insane_count += 1;
                false
            } else {
                true
            }
        });
        if insane_count > 0 {
            warn!(
                removed = insane_count,
                remaining = cache.len(),
                "[SONIC] PriceCache: removed insane prices"
            );
        }

        Self { prices: cache }
    }

    /// Get USD price for a token. Returns None if no price available.
    pub fn get(&self, token: &Address) -> Option<Decimal> {
        self.prices.get(token).copied()
    }

    /// Get USD price, returning Decimal::ZERO if not found.
    pub fn get_or_zero(&self, token: &Address) -> Decimal {
        self.prices.get(token).copied().unwrap_or(Decimal::ZERO)
    }

    /// Number of tokens with known prices.
    pub fn len(&self) -> usize {
        self.prices.len()
    }

    /// Whether the cache is empty.
    pub fn is_empty(&self) -> bool {
        self.prices.is_empty()
    }

    /// Return a reference to the inner price map (for flash_source inversion).
    pub fn as_map(&self) -> &HashMap<Address, Decimal> {
        &self.prices
    }
}

/// Derive token prices from pool reserves. Scans reserves (small set ~800),
/// not all pools (large set ~12K). Uses f64 for intermediate price estimation
/// (this is filtering, not trade execution). Updates cache in-place.
fn derive_prices_from_pools(
    cache: &mut HashMap<Address, Decimal>,
    reserves: &HashMap<u64, ReserveData>,
    pools: &HashMap<u64, PoolInfo>,
) {
    let ws = addr(SONIC_WS);
    let q96_f64: f64 = 79228162514264337593543950336.0; // 2^96 as f64

    struct BestEntry {
        price: f64,
        liq_usd: f64,
    }
    let mut best: HashMap<Address, BestEntry> = HashMap::with_capacity(128);

    // Pre-convert cache to f64 for fast lookup
    let mut cache_f: HashMap<Address, f64> = cache
        .iter()
        .map(|(a, p)| {
            // Decimal -> f64 for intermediate price math only
            let f = decimal_to_f64(*p);
            (*a, f)
        })
        .collect();

    for (idx, res) in reserves {
        if !res.success {
            continue;
        }
        let pool = match pools.get(idx) {
            Some(p) if p.active => p,
            _ => continue,
        };

        // Try both directions
        for pass in 0..2u8 {
            let (known, unknown, known_is_0) = if pass == 0 {
                (pool.token0, pool.token1, true)
            } else {
                (pool.token1, pool.token0, false)
            };

            let known_price_f = match cache_f.get(&known) {
                Some(&p) if p > 0.0 => p,
                _ => continue,
            };

            // Never overwrite anchor tokens
            if unknown == ws || is_stablecoin(unknown) {
                continue;
            }

            let (token_price_f, liq_f) = match pool.pool_type {
                PoolType::V2 | PoolType::Solidly => {
                    if res.reserve0.is_zero() || res.reserve1.is_zero() {
                        continue;
                    }
                    let r0f = u256_to_f64_shifted(res.reserve0, pool.decimals0);
                    let r1f = u256_to_f64_shifted(res.reserve1, pool.decimals1);
                    if r0f <= 0.0 || r1f <= 0.0 {
                        continue;
                    }
                    if known_is_0 {
                        ((r0f / r1f) * known_price_f, r0f * known_price_f * 2.0)
                    } else {
                        ((r1f / r0f) * known_price_f, r1f * known_price_f * 2.0)
                    }
                }
                PoolType::V3 | PoolType::Algebra => {
                    if res.sqrt_price_x96.is_zero() || res.liquidity.is_zero() {
                        continue;
                    }
                    let sqrt_p_f = u256_to_f64(res.sqrt_price_x96);
                    let sqrt_p_norm = sqrt_p_f / q96_f64;
                    let price_raw = sqrt_p_norm * sqrt_p_norm; // token1/token0
                    let dec_diff = pool.decimals0 as i32 - pool.decimals1 as i32;
                    let price_adj = price_raw * 10f64.powi(dec_diff);
                    if price_adj <= 0.0 {
                        continue;
                    }
                    let tp = if known_is_0 {
                        known_price_f / price_adj
                    } else {
                        price_adj * known_price_f
                    };
                    let liq_f = u256_to_f64_shifted(res.liquidity, 18) * known_price_f;
                    (tp, liq_f)
                }
            };

            if token_price_f <= 0.0 || token_price_f > 100_000.0 {
                continue;
            }
            if liq_f < 50.0 {
                continue;
            }
            // Per-category sanity via Decimal
            let price_dec =
                Decimal::from_str(&format!("{:.18}", token_price_f)).unwrap_or(Decimal::ZERO);
            if !price_sane(unknown, price_dec) {
                continue;
            }
            // Keep highest-liquidity price
            let entry = best.get(&unknown);
            if entry.is_none() || liq_f > entry.map_or(0.0, |e| e.liq_usd) {
                best.insert(
                    unknown,
                    BestEntry {
                        price: token_price_f,
                        liq_usd: liq_f,
                    },
                );
                cache_f.insert(unknown, token_price_f);
            }
        }
    }

    // Write results back to Decimal cache
    for (address, entry) in best {
        let price_dec = Decimal::from_str(&format!("{:.18}", entry.price)).unwrap_or(Decimal::ZERO);
        cache.insert(address, price_dec);
    }
}

/// Convert U256 to f64 (lossy, for price estimation only).
fn u256_to_f64(val: U256) -> f64 {
    let s = val.to_string();
    s.parse::<f64>().unwrap_or(0.0)
}

/// Convert U256 to f64 with decimal shift (divide by 10^decimals).
/// For price estimation only, not trade execution.
fn u256_to_f64_shifted(val: U256, decimals: u8) -> f64 {
    let f = u256_to_f64(val);
    f / 10f64.powi(decimals as i32)
}

/// Convert Decimal to f64 (lossy, for price estimation only).
fn decimal_to_f64(d: Decimal) -> f64 {
    d.to_string().parse::<f64>().unwrap_or(0.0)
}
