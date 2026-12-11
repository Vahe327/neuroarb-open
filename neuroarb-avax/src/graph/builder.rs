use alloy::primitives::Address;
use parking_lot::RwLock;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use tracing::{info, warn};

use crate::chain::constants::base_tokens;
use crate::types::{PoolInfo, Route, TokenBlacklist};

/// The precomputed route graph for Avalanche arbitrage.
pub struct AvalancheGraph {
    /// All precomputed routes (2-hop, 3-hop, optionally 4-hop).
    pub routes: Vec<Route>,
    /// Map from pool_index → list of route indices that touch that pool.
    pub pool_to_routes: HashMap<u64, Vec<u32>>,
    /// Set of pool indices used in any route (for reserve scanning optimization).
    pub route_pool_set: HashSet<u64>,
    /// Base tokens on Avalanche.
    pub base_token_set: HashSet<Address>,
}

impl AvalancheGraph {
    /// Build the route graph from the list of registered pools.
    /// This is the BFS-based route precomputation matching Go's buildRoutes.
    /// If token_blacklist is provided, pools containing permanently blacklisted
    /// tokens (honeypots, tax tokens) are excluded from graph building.
    pub fn build(pools: &[PoolInfo], max_hops: u8) -> Self {
        Self::build_with_filter(pools, max_hops, None)
    }

    /// Build with optional token blacklist filter.
    pub fn build_with_filter(
        pools: &[PoolInfo],
        max_hops: u8,
        token_blacklist: Option<&TokenBlacklist>,
    ) -> Self {
        let base_token_list = base_tokens();
        let base_token_set: HashSet<Address> = base_token_list.iter().map(|(a, _, _)| *a).collect();

        // Build adjacency: token → Vec<(pool_index, other_token, zero_for_one)>
        let mut adjacency: HashMap<Address, Vec<(u64, Address, bool)>> = HashMap::new();
        let mut skipped_honeypot = 0usize;
        for pool in pools {
            if !pool.active {
                continue;
            }
            // Skip pools containing permanently blacklisted tokens
            if let Some(bl) = token_blacklist {
                if bl.is_permanent(&pool.token0) || bl.is_permanent(&pool.token1) {
                    skipped_honeypot += 1;
                    continue;
                }
            }
            adjacency
                .entry(pool.token0)
                .or_default()
                .push((pool.index, pool.token1, true));
            adjacency
                .entry(pool.token1)
                .or_default()
                .push((pool.index, pool.token0, false));
        }
        if skipped_honeypot > 0 {
            info!(
                skipped = skipped_honeypot,
                "Pools excluded from graph (honeypot/tax tokens)"
            );
        }

        let pool_map: HashMap<u64, &PoolInfo> = pools.iter().map(|p| (p.index, p)).collect();

        let mut routes = Vec::new();
        let mut route_idx = 0u32;
        let mut four_hop_count = 0u64;

        // For each base token, BFS to find circular routes
        for (base_addr, base_sym, _) in &base_token_list {
            let neighbors = match adjacency.get(base_addr) {
                Some(n) => n.clone(),
                None => continue,
            };

            // 2-hop routes: base → t1 → base
            for &(pool1_idx, t1, z1) in &neighbors {
                if t1 == *base_addr {
                    continue;
                }
                if let Some(t1_neighbors) = adjacency.get(&t1) {
                    for &(pool2_idx, t2, z2) in t1_neighbors {
                        if t2 != *base_addr {
                            continue;
                        }
                        if pool2_idx == pool1_idx {
                            continue;
                        } // no self-loop

                        let p1 = pool_map.get(&pool1_idx).unwrap();
                        let p2 = pool_map.get(&pool2_idx).unwrap();
                        let t1_sym = token_symbol(t1, &pool_map);

                        routes.push(Route {
                            index: route_idx,
                            base_token: *base_addr,
                            pool_indices: vec![pool1_idx, pool2_idx],
                            token_path: vec![*base_addr, t1, *base_addr],
                            zero_for_one: vec![z1, z2],
                            label: format!("{}→{}→{}", base_sym, t1_sym, base_sym),
                            num_hops: 2,
                        });
                        route_idx += 1;
                    }
                }

                // 3-hop routes: base → t1 → t2 → base
                if max_hops >= 3 {
                    if let Some(t1_neighbors) = adjacency.get(&t1) {
                        for &(pool2_idx, t2, z2) in t1_neighbors {
                            if t2 == *base_addr || t2 == t1 {
                                continue;
                            }
                            if pool2_idx == pool1_idx {
                                continue;
                            }

                            if let Some(t2_neighbors) = adjacency.get(&t2) {
                                for &(pool3_idx, t3, z3) in t2_neighbors {
                                    if t3 != *base_addr {
                                        continue;
                                    }
                                    if pool3_idx == pool1_idx || pool3_idx == pool2_idx {
                                        continue;
                                    }

                                    let t1_sym = token_symbol(t1, &pool_map);
                                    let t2_sym = token_symbol(t2, &pool_map);

                                    routes.push(Route {
                                        index: route_idx,
                                        base_token: *base_addr,
                                        pool_indices: vec![pool1_idx, pool2_idx, pool3_idx],
                                        token_path: vec![*base_addr, t1, t2, *base_addr],
                                        zero_for_one: vec![z1, z2, z3],
                                        label: format!(
                                            "{}→{}→{}→{}",
                                            base_sym, t1_sym, t2_sym, base_sym
                                        ),
                                        num_hops: 3,
                                    });
                                    route_idx += 1;

                                    // 4-hop routes: base → t1 → t2 → t3 → base
                                    // Cap at 1M 4-hop routes to avoid memory explosion
                                    if max_hops >= 4 && four_hop_count < 1_000_000 {
                                        // Don't start 4-hop from this point — continue below
                                    }
                                }
                            }

                            // 4-hop: base → t1 → t2 → t3 → base
                            if max_hops >= 4 && four_hop_count < 1_000_000 {
                                if let Some(t2_neighbors) = adjacency.get(&t2) {
                                    for &(pool3_idx, t3, z3) in t2_neighbors {
                                        if t3 == *base_addr || t3 == t1 || t3 == t2 {
                                            continue;
                                        }
                                        if pool3_idx == pool1_idx || pool3_idx == pool2_idx {
                                            continue;
                                        }

                                        if let Some(t3_neighbors) = adjacency.get(&t3) {
                                            for &(pool4_idx, t4, z4) in t3_neighbors {
                                                if t4 != *base_addr {
                                                    continue;
                                                }
                                                if pool4_idx == pool1_idx
                                                    || pool4_idx == pool2_idx
                                                    || pool4_idx == pool3_idx
                                                {
                                                    continue;
                                                }

                                                if four_hop_count >= 1_000_000 {
                                                    break;
                                                }

                                                let t1_sym = token_symbol(t1, &pool_map);
                                                let t2_sym = token_symbol(t2, &pool_map);
                                                let t3_sym = token_symbol(t3, &pool_map);

                                                routes.push(Route {
                                                    index: route_idx,
                                                    base_token: *base_addr,
                                                    pool_indices: vec![
                                                        pool1_idx, pool2_idx, pool3_idx, pool4_idx,
                                                    ],
                                                    token_path: vec![
                                                        *base_addr, t1, t2, t3, *base_addr,
                                                    ],
                                                    zero_for_one: vec![z1, z2, z3, z4],
                                                    label: format!(
                                                        "{}→{}→{}→{}→{}",
                                                        base_sym, t1_sym, t2_sym, t3_sym, base_sym
                                                    ),
                                                    num_hops: 4,
                                                });
                                                route_idx += 1;
                                                four_hop_count += 1;
                                            }
                                        }
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }

        // Build pool → routes index
        let mut pool_to_routes: HashMap<u64, Vec<u32>> = HashMap::new();
        let mut route_pool_set = HashSet::new();
        for route in &routes {
            for &pidx in &route.pool_indices {
                pool_to_routes.entry(pidx).or_default().push(route.index);
                route_pool_set.insert(pidx);
            }
        }

        info!(
            routes = routes.len(),
            route_pools = route_pool_set.len(),
            total_pools = pools.len(),
            "Graph built"
        );

        Self {
            routes,
            pool_to_routes,
            route_pool_set,
            base_token_set,
        }
    }

    /// Get all route indices that touch any of the given pool indices.
    pub fn routes_for_pools(&self, pool_indices: &[u64]) -> Vec<u32> {
        let mut result = HashSet::new();
        for pidx in pool_indices {
            if let Some(routes) = self.pool_to_routes.get(pidx) {
                for &ridx in routes {
                    result.insert(ridx);
                }
            }
        }
        result.into_iter().collect()
    }
}

fn token_symbol(addr: Address, pool_map: &HashMap<u64, &PoolInfo>) -> String {
    // Try to get symbol from base tokens
    for (a, sym, _) in base_tokens() {
        if a == addr {
            return sym.to_string();
        }
    }
    // Fallback: first 8 chars of address
    format!("0x{}", hex::encode(&addr.0[..4]))
}
