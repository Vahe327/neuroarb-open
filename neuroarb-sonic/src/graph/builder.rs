use alloy::primitives::Address;
use arc_swap::ArcSwap;
use parking_lot::RwLock;
use rust_decimal::Decimal;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use tracing::info;

use crate::types::{GraphEdge, PoolInfo, PoolType, PrecomputedRoute, ReserveData, RouteStep};

//  WELL-KNOWN SONIC ADDRESSES

/// Core native token: Wrapped Sonic (wS).
pub const SONIC_WS: &str = "0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38";
/// stS: Beets Staked Sonic LST.
pub const SONIC_STS: &str = "0xE5DA20F15420aD15DE0fa650600aFc998bbE3955";
/// wOS: Wrapped Origin Sonic LST.
pub const SONIC_WOS: &str = "0x9F0dF7799F6FdAd409300080cfF680f5A23Df4b1";
/// USDC: Circle native on Sonic.
pub const SONIC_USDC: &str = "0x29219dd400f2Bf60E5a23d13Be72B486D4038894";
/// USDT: Sonic Labs official.
pub const SONIC_USDT: &str = "0x6047828dc181963ba44974801FF68e538dA5eaF9";
/// scUSD: Rings Protocol stablecoin.
pub const SONIC_SCUSD: &str = "0xd3DCe716f3eF535C5Ff8d041c1A41C3bd89b97aE";
/// WETH: Sonic Labs official.
pub const SONIC_WETH: &str = "0x50c42dEAcD8Fc9773493ED674b675bE577f2634b";
/// WBTC.
pub const SONIC_WBTC: &str = "0x0555E30da8f98308EdB960aa94C0Db47230d2B9c";
/// scETH: Rings ETH.
pub const SONIC_SCETH: &str = "0x3bcE5CB273F0F148010BbEa2470e7b5df84C7812";
/// BEETS: Beethoven X.
pub const SONIC_BEETS: &str = "0x2D0E0814E62D80056181F5cd932274405966e4f0";
/// SHADOW: Shadow DEX token.
pub const SONIC_SHADOW: &str = "0x3333b97138D4b086720b5aE8A7844b1345a33333";

/// axlUSDC: Axelar bridged.
pub const SONIC_AXLUSDC: &str = "0xd8Abc2B16bCA24A498EF6E3bB54C60a40e0aa1fA";
/// frxUSD: Frax.
pub const SONIC_FRXUSD: &str = "0x80Eede496655FB9047DD39d9f418d5483ED600df";
/// EURC.e: Circle EUR.
pub const SONIC_EURC: &str = "0xe715cba7b5ccb33790cebff1436809d36cb17e57";
/// SolvBTC.
pub const SONIC_SOLVBTC: &str = "0x12e66C8F215DddC4d64355256E3C7c40e79B1fC3";
/// LBTC: Lombard.
pub const SONIC_LBTC: &str = "0x541FD749B7b4dF6e9B891b1eA9F40C0dB24a5b49";
/// HeyAnon (Anon): active DeFi token on Sonic.
pub const SONIC_ANON: &str = "0x79bbF4508B1391af3A0f4B30bb5fc4AA9ab0e07c";

/// Parse a hex address string. Panics only at startup with const addresses.
pub fn addr(s: &str) -> Address {
    s.parse::<Address>()
        .unwrap_or_else(|_| panic!("Invalid address constant: {}", s))
}

/// Sonic base tokens for route precomputation: 11 tokens with deep liquidity.
/// Matches Go's sonicGraphBaseTokens().
pub fn sonic_base_tokens() -> Vec<(Address, &'static str, u8)> {
    vec![
        (addr(SONIC_WS), "wS", 18),
        (addr(SONIC_STS), "stS", 18),
        (addr(SONIC_WOS), "wOS", 18),
        (addr(SONIC_USDC), "USDC", 6),
        (addr(SONIC_USDT), "USDT", 6),
        (addr(SONIC_SCUSD), "scUSD", 18),
        (addr(SONIC_WETH), "WETH", 18),
        (addr(SONIC_WBTC), "WBTC", 8),
        (addr(SONIC_SCETH), "scETH", 18),
        (addr(SONIC_BEETS), "BEETS", 18),
        (addr(SONIC_SHADOW), "SHADOW", 18),
        (addr(SONIC_ANON), "ANON", 18),
    ]
}

/// Build a HashSet of base token addresses for O(1) membership checks.
pub fn sonic_base_token_set() -> HashSet<Address> {
    sonic_base_tokens().iter().map(|(a, _, _)| *a).collect()
}

/// All known Sonic token decimals (base + additional known tokens).
pub fn sonic_token_decimals() -> HashMap<Address, u8> {
    let mut m = HashMap::new();
    for (a, _, d) in sonic_base_tokens() {
        m.insert(a, d);
    }
    m.insert(addr(SONIC_AXLUSDC), 6);
    m.insert(addr(SONIC_FRXUSD), 18);
    m.insert(addr(SONIC_EURC), 6);
    m.insert(addr(SONIC_SOLVBTC), 18);
    m.insert(addr(SONIC_LBTC), 8);
    m.insert(addr(SONIC_ANON), 18);
    m
}

/// All known Sonic token symbols.
pub fn sonic_token_symbols() -> HashMap<Address, &'static str> {
    let mut m = HashMap::new();
    for (a, s, _) in sonic_base_tokens() {
        m.insert(a, s);
    }
    m.insert(addr(SONIC_AXLUSDC), "axlUSDC");
    m.insert(addr(SONIC_FRXUSD), "frxUSD");
    m.insert(addr(SONIC_EURC), "EURC");
    m.insert(addr(SONIC_SOLVBTC), "SolvBTC");
    m.insert(addr(SONIC_LBTC), "LBTC");
    m
}

/// Return the human-readable symbol for a token, or abbreviated hex if unknown.
fn token_symbol_lookup(address: Address, symbols: &HashMap<Address, &str>) -> String {
    if let Some(sym) = symbols.get(&address) {
        sym.to_string()
    } else {
        let hex = hex::encode(address.0);
        format!("0x{}", &hex[..8])
    }
}

//  SONIC GRAPH

/// Maximum total precomputed routes across all hop counts.
const MAX_ROUTES: usize = 500_000;
/// Maximum 4-hop routes to prevent memory explosion.
const MAX_FOUR_HOP_ROUTES: usize = 200_000;

/// The precomputed route graph for Sonic flash arbitrage.
/// Stored behind ArcSwap for lock-free reads from concurrent evaluators.
pub struct SonicGraphData {
    /// All precomputed routes, ordered: [2-hop | 3-hop | 4-hop].
    pub routes: Vec<PrecomputedRoute>,
    /// Index of first 3-hop route (routes[0..two_hop_end] are 2-hop).
    pub two_hop_end: usize,
    /// Index of first 4-hop route (routes[two_hop_end..three_hop_end] are 3-hop).
    pub three_hop_end: usize,
    /// Reverse index: pool_index -> list of route indices touching that pool.
    pub pool_to_routes: HashMap<u64, Vec<u32>>,
    /// Set of all pool indices used by any precomputed route (for reserve scanning).
    pub route_pool_set: HashSet<u64>,
    /// Base token set for O(1) membership checks.
    pub base_token_set: HashSet<Address>,
}

/// Main graph struct. Wraps SonicGraphData in ArcSwap for lock-free reads.
/// Evaluators load the current Arc snapshot; builders swap in a new one atomically.
pub struct SonicGraph {
    /// Lock-free graph data pointer. Evaluators call `data.load()` for a snapshot.
    data: ArcSwap<SonicGraphData>,
    /// Token adjacency list used during build (not read during evaluation).
    adjacency: RwLock<HashMap<Address, Vec<GraphEdge>>>,
    /// Known token decimals (populated from pools and base token constants).
    pub token_decimals: RwLock<HashMap<Address, u8>>,
    /// Known token symbols.
    pub token_symbols: RwLock<HashMap<Address, &'static str>>,
    /// Maximum hop count for route precomputation (2, 3, or 4).
    max_hops: u8,
    /// Set of pool indices to skip during route precomputation (low-TVL etc.).
    skip_pools: RwLock<HashSet<u64>>,
    /// Last known pool count, used to detect when graph needs rebuild.
    last_pool_count: RwLock<usize>,
}

impl SonicGraph {
    /// Create a new SonicGraph with the specified max hop count.
    /// Default max_hops = 3 if value < 2.
    pub fn new(max_hops: u8) -> Self {
        let max_hops = if max_hops < 2 { 3 } else { max_hops };
        let empty = SonicGraphData {
            routes: Vec::new(),
            two_hop_end: 0,
            three_hop_end: 0,
            pool_to_routes: HashMap::new(),
            route_pool_set: HashSet::new(),
            base_token_set: sonic_base_token_set(),
        };
        Self {
            data: ArcSwap::from_pointee(empty),
            adjacency: RwLock::new(HashMap::new()),
            token_decimals: RwLock::new(sonic_token_decimals()),
            token_symbols: RwLock::new(sonic_token_symbols()),
            max_hops,
            skip_pools: RwLock::new(HashSet::new()),
            last_pool_count: RwLock::new(0),
        }
    }

    /// Load the current graph data snapshot (lock-free).
    /// Returns an Arc that remains valid even if a new graph is swapped in concurrently.
    pub fn load(&self) -> arc_swap::Guard<Arc<SonicGraphData>> {
        self.data.load()
    }

    /// Returns the current route count.
    pub fn route_count(&self) -> usize {
        self.data.load().routes.len()
    }

    /// Returns true if a rebuild is needed based on pool count change.
    pub fn needs_rebuild(&self, current_pool_count: usize) -> bool {
        let last = *self.last_pool_count.read();
        current_pool_count != last
    }

    /// Set pool indices to skip during route precomputation.
    pub fn set_skip_pools(&self, skip: HashSet<u64>) {
        *self.skip_pools.write() = skip;
    }

    /// Get all unique pool indices used in precomputed routes.
    /// Returns a cloned set (safe for concurrent use).
    pub fn route_pool_indices(&self) -> HashSet<u64> {
        self.data.load().route_pool_set.clone()
    }

    /// Get all route indices that touch any of the given pool indices.
    /// Used for event-driven route invalidation (refresh only affected routes).
    pub fn routes_for_pools(&self, pool_indices: &[u64]) -> Vec<u32> {
        let data = self.data.load();
        let mut result = HashSet::new();
        for pidx in pool_indices {
            if let Some(routes) = data.pool_to_routes.get(pidx) {
                for &ridx in routes {
                    result.insert(ridx);
                }
            }
        }
        result.into_iter().collect()
    }

    //  GRAPH BUILD

    /// Build the token graph from pools and precompute routes.
    /// Filters inactive, unsupported, and blacklisted pools. Optionally takes
    /// a permanent blacklist of token addresses (honeypots/tax tokens).
    ///
    /// `base_tokens_override`: if Some, use these (address, decimals) pairs as base tokens
    /// for route precomputation instead of the hardcoded `sonic_base_tokens()` list.
    /// If None, uses the hardcoded list (backward compatible).
    pub fn build_from_pools(&self, pools: &[PoolInfo], blacklist: Option<&HashSet<Address>>) {
        self.build_from_pools_with_base(pools, blacklist, None)
    }

    /// Build the token graph with an explicit base token list for route precomputation.
    /// `base_override`: slice of (token_address, token_decimals) pairs.
    /// If empty, falls back to hardcoded `sonic_base_tokens()`.
    pub fn build_from_pools_with_base(
        &self,
        pools: &[PoolInfo],
        blacklist: Option<&HashSet<Address>>,
        base_override: Option<&[(Address, u8)]>,
    ) {
        let base_token_set: HashSet<Address> = if let Some(overrides) = base_override {
            if overrides.is_empty() {
                sonic_base_token_set()
            } else {
                overrides.iter().map(|(a, _)| *a).collect()
            }
        } else {
            sonic_base_token_set()
        };

        // Build adjacency list
        let mut adjacency: HashMap<Address, Vec<GraphEdge>> =
            HashMap::with_capacity(pools.len() * 2);
        let mut skipped_inactive = 0usize;
        let mut skipped_blacklist = 0usize;
        let mut skipped_bad_meta = 0usize;
        let mut skipped_unsupported = 0usize;
        let mut v2_count = 0usize;
        let mut v3_count = 0usize;
        let mut solidly_count = 0usize;
        let mut algebra_count = 0usize;

        for pool in pools {
            if !pool.active {
                skipped_inactive += 1;
                continue;
            }

            // Only support V2 (0), V3 (1), Solidly (2), Algebra (3)
            let pt_raw = pool.pool_type as u8;
            if pt_raw > 3 {
                skipped_unsupported += 1;
                continue;
            }

            // Blacklist check
            if let Some(bl) = blacklist {
                if bl.contains(&pool.token0) || bl.contains(&pool.token1) {
                    skipped_blacklist += 1;
                    continue;
                }
            }

            // V3/Algebra metadata validation: both tokens must have decimals,
            // and token0 < token1 in byte ordering (CL canonical order).
            if pool.pool_type == PoolType::V3 || pool.pool_type == PoolType::Algebra {
                if pool.decimals0 == 0 || pool.decimals1 == 0 {
                    skipped_bad_meta += 1;
                    continue;
                }
                if pool.token0.0 > pool.token1.0 {
                    skipped_bad_meta += 1;
                    continue;
                }
            }

            match pool.pool_type {
                PoolType::V2 => v2_count += 1,
                PoolType::V3 => v3_count += 1,
                PoolType::Solidly => solidly_count += 1,
                PoolType::Algebra => algebra_count += 1,
            }

            // Add bidirectional edges: token0 -> token1 (zeroForOne=true)
            //                          token1 -> token0 (zeroForOne=false)
            adjacency.entry(pool.token0).or_default().push(GraphEdge {
                pool_index: pool.index,
                pool: pool.pool,
                pool_type: pt_raw,
                other_token: pool.token1,
                zero_for_one: true,
                fee: pool.fee,
                decimals0: pool.decimals0,
                decimals1: pool.decimals1,
            });
            adjacency.entry(pool.token1).or_default().push(GraphEdge {
                pool_index: pool.index,
                pool: pool.pool,
                pool_type: pt_raw,
                other_token: pool.token0,
                zero_for_one: false,
                fee: pool.fee,
                decimals0: pool.decimals0,
                decimals1: pool.decimals1,
            });

            // Update token decimals from pool metadata
            {
                let mut dec = self.token_decimals.write();
                if pool.decimals0 > 0 {
                    dec.insert(pool.token0, pool.decimals0);
                }
                if pool.decimals1 > 0 {
                    dec.insert(pool.token1, pool.decimals1);
                }
            }
        }

        let accepted = v2_count + v3_count + solidly_count + algebra_count;

        // Diagnostic: count pools touching base tokens
        let pools_touching_base: usize = base_token_set
            .iter()
            .filter_map(|bt| adjacency.get(bt))
            .map(|edges| edges.len())
            .sum();

        info!(
            total_pools = pools.len(),
            accepted,
            tokens = adjacency.len(),
            v2_count,
            v3_count,
            solidly_count,
            algebra_count,
            skipped_inactive,
            skipped_blacklist,
            skipped_bad_meta,
            skipped_unsupported,
            pools_touching_base,
            base_tokens = base_token_set.len(),
            "[SONIC][GRAPH-PREFILTER]"
        );

        // Store adjacency for potential re-use, then precompute routes
        *self.adjacency.write() = adjacency.clone();

        // Build the resolved base token list for route precomputation.
        // If base_override was provided and non-empty, use it; otherwise use hardcoded list.
        let resolved_base_tokens: Vec<(Address, String, u8)> = if let Some(overrides) =
            base_override
        {
            if overrides.is_empty() {
                sonic_base_tokens()
                    .into_iter()
                    .map(|(a, s, d)| (a, s.to_string(), d))
                    .collect()
            } else {
                // Overrides contain (address, decimals). Build a symbol via the token_decimals/symbols
                // maps if available, otherwise use abbreviated hex.
                let symbols = self.token_symbols.read().clone();
                overrides
                    .iter()
                    .map(|(addr, dec)| {
                        let sym = symbols.get(addr).map(|s| s.to_string()).unwrap_or_else(|| {
                            let hex = hex::encode(addr.0);
                            format!("0x{}", &hex[..8])
                        });
                        (*addr, sym, *dec)
                    })
                    .collect()
            }
        } else {
            sonic_base_tokens()
                .into_iter()
                .map(|(a, s, d)| (a, s.to_string(), d))
                .collect()
        };

        let graph_data = self.precompute_routes(&adjacency, &resolved_base_tokens);

        info!(
            total = graph_data.routes.len(),
            two_hop = graph_data.two_hop_end,
            three_hop = graph_data.three_hop_end - graph_data.two_hop_end,
            four_hop = graph_data.routes.len() - graph_data.three_hop_end,
            pool_to_routes_keys = graph_data.pool_to_routes.len(),
            route_pools = graph_data.route_pool_set.len(),
            "[SONIC] Routes precomputed"
        );

        // Update last pool count
        *self.last_pool_count.write() = pools.len();

        // Atomically swap in the new graph (lock-free for readers)
        self.data.store(Arc::new(graph_data));
    }

    //  ROUTE PRECOMPUTATION (DFS)

    /// Precompute all 2-hop, 3-hop, and 4-hop circular arbitrage routes.
    /// `base_tokens_resolved`: the list of (address, symbol, decimals) to use as route endpoints.
    /// Returns a fully built SonicGraphData ready to be swapped in.
    fn precompute_routes(
        &self,
        adj: &HashMap<Address, Vec<GraphEdge>>,
        base_tokens_resolved: &[(Address, String, u8)],
    ) -> SonicGraphData {
        let skip_pools = self.skip_pools.read().clone();
        let symbols = self.token_symbols.read().clone();
        let base_tokens = base_tokens_resolved;
        let base_token_set: HashSet<Address> = base_tokens.iter().map(|(a, _, _)| *a).collect();

        let mut seen: HashSet<String> = HashSet::with_capacity(100_000);
        let mut routes: Vec<PrecomputedRoute> = Vec::with_capacity(50_000);
        let mut two_hop = 0u32;
        let mut three_hop = 0u32;
        let mut four_hop = 0u32;

        let is_skipped = |idx: u64| -> bool { skip_pools.contains(&idx) };

        // Helper: build canonical route key for dedup.
        // Order is preserved for all hop counts: with different pool fees the direction matters.
        let canonical_key = |indices: &[u64]| -> String {
            indices
                .iter()
                .map(|i| i.to_string())
                .collect::<Vec<_>>()
                .join(",")
        };

        let sym = |address: Address| -> String { token_symbol_lookup(address, &symbols) };

        let mut route_idx: u32 = 0;

        // 2-hop: B -> X -> B (through 2 different pools)
        for (base_addr, base_sym, _) in base_tokens {
            let edges_bx = match adj.get(base_addr) {
                Some(e) => e,
                None => continue,
            };

            for edge_bx in edges_bx {
                if is_skipped(edge_bx.pool_index) {
                    continue;
                }
                let token_x = edge_bx.other_token;
                if token_x == *base_addr {
                    continue;
                }

                let edges_xb = match adj.get(&token_x) {
                    Some(e) => e,
                    None => continue,
                };

                for edge_xb in edges_xb {
                    if edge_xb.other_token != *base_addr {
                        continue;
                    }
                    if is_skipped(edge_xb.pool_index) {
                        continue;
                    }
                    if edge_bx.pool == edge_xb.pool {
                        continue; // same pool, no arb
                    }

                    let key = canonical_key(&[edge_bx.pool_index, edge_xb.pool_index]);
                    if seen.contains(&key) {
                        continue;
                    }
                    seen.insert(key);

                    let x_sym = sym(token_x);
                    routes.push(PrecomputedRoute {
                        index: route_idx,
                        base_token: *base_addr,
                        tokens: vec![*base_addr, token_x, *base_addr],
                        steps: vec![
                            RouteStep {
                                pool_index: edge_bx.pool_index,
                                zero_for_one: edge_bx.zero_for_one,
                            },
                            RouteStep {
                                pool_index: edge_xb.pool_index,
                                zero_for_one: edge_xb.zero_for_one,
                            },
                        ],
                        label: format!("{}->{}->{}", base_sym, x_sym, base_sym),
                        num_hops: 2,
                    });
                    route_idx += 1;
                    two_hop += 1;

                    if routes.len() >= MAX_ROUTES {
                        return self.finalize_routes(
                            routes,
                            two_hop,
                            three_hop,
                            four_hop,
                            base_token_set,
                        );
                    }
                }
            }
        }

        // 3-hop: B -> X -> Y -> B
        for (base_addr, base_sym, _) in base_tokens {
            let edges_bx = match adj.get(base_addr) {
                Some(e) => e,
                None => continue,
            };

            for edge_bx in edges_bx {
                if is_skipped(edge_bx.pool_index) {
                    continue;
                }
                let token_x = edge_bx.other_token;
                if token_x == *base_addr {
                    continue;
                }

                let edges_xy = match adj.get(&token_x) {
                    Some(e) => e,
                    None => continue,
                };

                for edge_xy in edges_xy {
                    if is_skipped(edge_xy.pool_index) {
                        continue;
                    }
                    let token_y = edge_xy.other_token;
                    if token_y == *base_addr || token_y == token_x {
                        continue;
                    }
                    if edge_xy.pool == edge_bx.pool {
                        continue;
                    }

                    let edges_yb = match adj.get(&token_y) {
                        Some(e) => e,
                        None => continue,
                    };

                    for edge_yb in edges_yb {
                        if edge_yb.other_token != *base_addr {
                            continue;
                        }
                        if is_skipped(edge_yb.pool_index) {
                            continue;
                        }
                        if edge_yb.pool == edge_bx.pool || edge_yb.pool == edge_xy.pool {
                            continue;
                        }

                        let key = canonical_key(&[
                            edge_bx.pool_index,
                            edge_xy.pool_index,
                            edge_yb.pool_index,
                        ]);
                        if seen.contains(&key) {
                            continue;
                        }
                        seen.insert(key);

                        let x_sym = sym(token_x);
                        let y_sym = sym(token_y);
                        routes.push(PrecomputedRoute {
                            index: route_idx,
                            base_token: *base_addr,
                            tokens: vec![*base_addr, token_x, token_y, *base_addr],
                            steps: vec![
                                RouteStep {
                                    pool_index: edge_bx.pool_index,
                                    zero_for_one: edge_bx.zero_for_one,
                                },
                                RouteStep {
                                    pool_index: edge_xy.pool_index,
                                    zero_for_one: edge_xy.zero_for_one,
                                },
                                RouteStep {
                                    pool_index: edge_yb.pool_index,
                                    zero_for_one: edge_yb.zero_for_one,
                                },
                            ],
                            label: format!("{}->{}->{}->{}", base_sym, x_sym, y_sym, base_sym),
                            num_hops: 3,
                        });
                        route_idx += 1;
                        three_hop += 1;

                        if routes.len() >= MAX_ROUTES {
                            return self.finalize_routes(
                                routes,
                                two_hop,
                                three_hop,
                                four_hop,
                                base_token_set,
                            );
                        }
                    }
                }
            }
        }

        // 4-hop: B -> X -> Y -> Z -> B (only if max_hops >= 4)
        if self.max_hops >= 4 {
            'outer_4hop: for (base_addr, base_sym, _) in base_tokens {
                let edges_bx = match adj.get(base_addr) {
                    Some(e) => e,
                    None => continue,
                };

                // Per-base-token 4-hop counter. When it reaches MAX_FOUR_HOP_ROUTES,
                // we break only the inner loops (continuing to the next base token).
                let base_four_hop_start = four_hop;

                'bx: for edge_bx in edges_bx {
                    if is_skipped(edge_bx.pool_index) {
                        continue;
                    }
                    let token_x = edge_bx.other_token;
                    if token_x == *base_addr {
                        continue;
                    }

                    let edges_xy = match adj.get(&token_x) {
                        Some(e) => e,
                        None => continue,
                    };

                    for edge_xy in edges_xy {
                        if is_skipped(edge_xy.pool_index) {
                            continue;
                        }
                        let token_y = edge_xy.other_token;
                        if token_y == *base_addr || token_y == token_x {
                            continue;
                        }
                        if edge_xy.pool == edge_bx.pool {
                            continue;
                        }

                        let edges_yz = match adj.get(&token_y) {
                            Some(e) => e,
                            None => continue,
                        };

                        for edge_yz in edges_yz {
                            if is_skipped(edge_yz.pool_index) {
                                continue;
                            }
                            let token_z = edge_yz.other_token;
                            if token_z == *base_addr || token_z == token_x || token_z == token_y {
                                continue;
                            }
                            if edge_yz.pool == edge_bx.pool || edge_yz.pool == edge_xy.pool {
                                continue;
                            }

                            let edges_zb = match adj.get(&token_z) {
                                Some(e) => e,
                                None => continue,
                            };

                            for edge_zb in edges_zb {
                                if edge_zb.other_token != *base_addr {
                                    continue;
                                }
                                if is_skipped(edge_zb.pool_index) {
                                    continue;
                                }
                                if edge_zb.pool == edge_bx.pool
                                    || edge_zb.pool == edge_xy.pool
                                    || edge_zb.pool == edge_yz.pool
                                {
                                    continue;
                                }

                                let key = canonical_key(&[
                                    edge_bx.pool_index,
                                    edge_xy.pool_index,
                                    edge_yz.pool_index,
                                    edge_zb.pool_index,
                                ]);
                                if seen.contains(&key) {
                                    continue;
                                }
                                seen.insert(key);

                                let x_sym = sym(token_x);
                                let y_sym = sym(token_y);
                                let z_sym = sym(token_z);
                                routes.push(PrecomputedRoute {
                                    index: route_idx,
                                    base_token: *base_addr,
                                    tokens: vec![*base_addr, token_x, token_y, token_z, *base_addr],
                                    steps: vec![
                                        RouteStep {
                                            pool_index: edge_bx.pool_index,
                                            zero_for_one: edge_bx.zero_for_one,
                                        },
                                        RouteStep {
                                            pool_index: edge_xy.pool_index,
                                            zero_for_one: edge_xy.zero_for_one,
                                        },
                                        RouteStep {
                                            pool_index: edge_yz.pool_index,
                                            zero_for_one: edge_yz.zero_for_one,
                                        },
                                        RouteStep {
                                            pool_index: edge_zb.pool_index,
                                            zero_for_one: edge_zb.zero_for_one,
                                        },
                                    ],
                                    label: format!(
                                        "{}->{}->{}->{}->{}",
                                        base_sym, x_sym, y_sym, z_sym, base_sym
                                    ),
                                    num_hops: 4,
                                });
                                route_idx += 1;
                                four_hop += 1;

                                // Per-base-token limit: stop inner loops, continue to next base token.
                                if (four_hop - base_four_hop_start) as usize >= MAX_FOUR_HOP_ROUTES
                                {
                                    break 'bx;
                                }
                                // Global cap: stop all base tokens.
                                if routes.len() >= MAX_ROUTES {
                                    break 'outer_4hop;
                                }
                            }
                        }
                    }
                }
            }
        }

        self.finalize_routes(routes, two_hop, three_hop, four_hop, base_token_set)
    }

    /// Build reverse indexes and return the completed SonicGraphData.
    fn finalize_routes(
        &self,
        routes: Vec<PrecomputedRoute>,
        two_hop: u32,
        three_hop: u32,
        _four_hop: u32,
        base_token_set: HashSet<Address>,
    ) -> SonicGraphData {
        let mut pool_to_routes: HashMap<u64, Vec<u32>> = HashMap::with_capacity(routes.len() / 2);
        let mut route_pool_set: HashSet<u64> = HashSet::with_capacity(routes.len() * 3);

        for (i, route) in routes.iter().enumerate() {
            for step in &route.steps {
                pool_to_routes
                    .entry(step.pool_index)
                    .or_default()
                    .push(i as u32);
                route_pool_set.insert(step.pool_index);
            }
        }

        SonicGraphData {
            routes,
            two_hop_end: two_hop as usize,
            three_hop_end: (two_hop + three_hop) as usize,
            pool_to_routes,
            route_pool_set,
            base_token_set,
        }
    }
}

//  LOW-LIQUIDITY POOL FILTER

/// Compute the set of pool indices whose USD liquidity is below `min_liquidity_usd`.
/// Uses the same reserve→USD logic as PriceCache (f64 estimation, not trade execution).
/// Returns pool indices that should be excluded from graph building via `set_skip_pools`.
///
/// For V2/Solidly pools: TVL = reserve0_usd + reserve1_usd (either side priced).
/// For V3/Algebra pools: uses actual_balance0/balance1 if available, else liquidity estimate.
/// Pools with no price data for either token are excluded (conservative: skip unknown).
pub fn compute_low_liquidity_pools(
    pools: &HashMap<u64, PoolInfo>,
    reserves: &HashMap<u64, ReserveData>,
    token_prices_usd: &HashMap<Address, Decimal>,
    min_liquidity_usd: Decimal,
) -> HashSet<u64> {
    let min_liq_f64: f64 = min_liquidity_usd
        .to_string()
        .parse::<f64>()
        .unwrap_or(500.0);

    let price_f64 = |addr: &Address| -> Option<f64> {
        token_prices_usd
            .get(addr)
            .and_then(|d| d.to_string().parse::<f64>().ok())
            .filter(|&p| p > 0.0)
    };

    let mut low_liq = HashSet::new();

    for (idx, pool) in pools {
        if !pool.active {
            continue;
        }

        let res = match reserves.get(idx) {
            Some(r) if r.success => r,
            _ => {
                // No reserves data — skip this pool (conservative)
                low_liq.insert(*idx);
                continue;
            }
        };

        let tvl_usd = match pool.pool_type {
            PoolType::V2 | PoolType::Solidly => {
                if res.reserve0.is_zero() && res.reserve1.is_zero() {
                    0.0
                } else {
                    let mut tvl = 0.0f64;
                    let mut sides_priced = 0u8;
                    if let Some(p0) = price_f64(&pool.token0) {
                        let r0 = u256_to_f64_shifted(res.reserve0, pool.decimals0);
                        tvl += r0 * p0;
                        sides_priced += 1;
                    }
                    if let Some(p1) = price_f64(&pool.token1) {
                        let r1 = u256_to_f64_shifted(res.reserve1, pool.decimals1);
                        tvl += r1 * p1;
                        sides_priced += 1;
                    }
                    // If only one side priced, double it (standard TVL estimate)
                    if sides_priced == 1 {
                        tvl * 2.0
                    } else {
                        tvl
                    }
                }
            }
            PoolType::V3 | PoolType::Algebra => {
                // Use actual token balances if available
                let mut tvl = 0.0f64;
                let mut sides_priced = 0u8;
                if !res.actual_balance0.is_zero() {
                    if let Some(p0) = price_f64(&pool.token0) {
                        tvl += u256_to_f64_shifted(res.actual_balance0, pool.decimals0) * p0;
                        sides_priced += 1;
                    }
                }
                if !res.actual_balance1.is_zero() {
                    if let Some(p1) = price_f64(&pool.token1) {
                        tvl += u256_to_f64_shifted(res.actual_balance1, pool.decimals1) * p1;
                        sides_priced += 1;
                    }
                }
                // If only one side priced, double it
                if sides_priced == 1 {
                    tvl * 2.0
                }
                // If no side priced but pool has liquidity, don't filter it
                // (it's a V3 pool with unknown tokens but active trading)
                else if sides_priced == 0 && !res.liquidity.is_zero() {
                    min_liq_f64 // keep it (just at threshold)
                } else {
                    tvl
                }
            }
        };

        if tvl_usd < min_liq_f64 {
            low_liq.insert(*idx);
        }
    }

    low_liq
}

/// Convert U256 to f64 with decimal shift (for liquidity estimation only).
fn u256_to_f64_shifted(val: alloy::primitives::U256, decimals: u8) -> f64 {
    let s = val.to_string();
    let f: f64 = s.parse().unwrap_or(0.0);
    f / 10f64.powi(decimals as i32)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::types::PoolType;

    fn make_pool(
        index: u64,
        token0: Address,
        token1: Address,
        pool_type: PoolType,
        fee: u32,
    ) -> PoolInfo {
        PoolInfo {
            index,
            pool_type,
            pool: Address::from([index as u8; 20]),
            token0,
            token1,
            decimals0: 18,
            decimals1: 18,
            fee,
            active: true,
            is_stable: false,
            is_ramses_cl: false,
            is_algebra: false,
            dex_name: "test".to_string(),
        }
    }

    #[test]
    fn test_build_2hop_routes() {
        let ws = addr(SONIC_WS);
        let usdc = addr(SONIC_USDC);
        // Two pools: wS/USDC on different DEXes -> should produce 2-hop route
        let pools = vec![
            make_pool(1, ws, usdc, PoolType::V2, 20),
            make_pool(2, ws, usdc, PoolType::V3, 500),
        ];
        let graph = SonicGraph::new(3);
        graph.build_from_pools(&pools, None);
        let data = graph.load();
        // Should have at least 1 route: wS->USDC->wS
        assert!(
            data.routes.len() >= 1,
            "Expected at least 1 route, got {}",
            data.routes.len()
        );
        assert!(data.route_pool_set.contains(&1));
        assert!(data.route_pool_set.contains(&2));
    }

    #[test]
    fn test_blacklist_excludes_pools() {
        let ws = addr(SONIC_WS);
        let usdc = addr(SONIC_USDC);
        let pools = vec![
            make_pool(1, ws, usdc, PoolType::V2, 20),
            make_pool(2, ws, usdc, PoolType::V3, 500),
        ];
        let mut blacklist = HashSet::new();
        blacklist.insert(usdc);
        let graph = SonicGraph::new(3);
        graph.build_from_pools(&pools, Some(&blacklist));
        let data = graph.load();
        assert_eq!(data.routes.len(), 0, "All pools should be excluded");
    }

    #[test]
    fn test_inactive_pools_skipped() {
        let ws = addr(SONIC_WS);
        let usdc = addr(SONIC_USDC);
        let mut pool = make_pool(1, ws, usdc, PoolType::V2, 20);
        pool.active = false;
        let pools = vec![pool, make_pool(2, ws, usdc, PoolType::V3, 500)];
        let graph = SonicGraph::new(3);
        graph.build_from_pools(&pools, None);
        let data = graph.load();
        // Only 1 active pool -> cannot form 2-hop route
        assert_eq!(data.routes.len(), 0);
    }
}
