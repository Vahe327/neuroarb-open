use alloy::primitives::Address;
use parking_lot::RwLock;
use std::collections::{HashMap, HashSet};
use std::str::FromStr;
use std::sync::Arc;
use tracing::warn;

use super::opportunity::Opportunity;
use super::pool::PoolInfo;

/// Shared token blacklist accessible by both Detector and Executor.
/// Tokens that repeatedly cause on-chain simulation failures (honeypot, tax, broken)
/// are temporarily blacklisted to avoid wasting gas and spamming the pipeline.
pub struct TokenBlacklist {
    /// token_address -> (blacklist_expiry, failure_count)
    entries: RwLock<HashMap<Address, (std::time::Instant, u32)>>,
    /// Permanent honeypot/tax tokens detected by pre-scan (never expire).
    permanent: RwLock<HashSet<Address>>,
    /// Tokens that should NEVER be blacklisted (only core liquidity tokens).
    safe_tokens: HashSet<Address>,
}

/// Only truly safe tokens that should never be blacklisted.
/// This is NOT the same as base_tokens (which includes DeFi tokens like SPELL, JOE
/// that may have transfer fees).
fn core_safe_tokens() -> HashSet<Address> {
    [
        "0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7", // WAVAX
        "0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E", // USDC
        "0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664", // USDC.e
        "0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7", // USDT
        "0xc7198437980c041c805A1EDcbA50c1Ce5db95118", // USDT.e
        "0xd586E7F844cEa2F87f50152665BCbc2C279D8d70", // DAI.e
        "0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB", // WETH.e
        "0x50b7545627a5162F82A992c33b87aDc75187B218", // WBTC.e
        "0x152b9d0FdC40C096DE345826220927EDBee18f71", // BTC.b
        "0x2b2C81e08f1Af8835a78Bb2A90AE924ACE0eA4bE", // sAVAX
        "0xA25EaF2906FA1a3a13EdAc9B9657108Af7B703e3", // ggAVAX
    ]
    .iter()
    .filter_map(|s| Address::from_str(s).ok())
    .collect()
}

impl TokenBlacklist {
    /// Create a new shared token blacklist.
    pub fn new() -> Arc<Self> {
        Arc::new(Self {
            entries: RwLock::new(HashMap::new()),
            permanent: RwLock::new(HashSet::new()),
            safe_tokens: core_safe_tokens(),
        })
    }

    /// Add tokens to the permanent blacklist (honeypot pre-scan results).
    /// These never expire and are excluded from graph building.
    pub fn add_permanent(&self, tokens: &HashSet<Address>) {
        let mut perm = self.permanent.write();
        for &tok in tokens {
            if !self.safe_tokens.contains(&tok) {
                perm.insert(tok);
            }
        }
    }

    /// Check if a token is permanently blacklisted (honeypot/tax).
    pub fn is_permanent(&self, token: &Address) -> bool {
        self.permanent.read().contains(token)
    }

    /// Get count of permanently blacklisted tokens.
    pub fn permanent_count(&self) -> usize {
        self.permanent.read().len()
    }

    /// Check if any token in the opportunity's route is currently blacklisted.
    /// Returns the blacklisted token address if found.
    /// Accepts optional pool_map for O(1) lookup.
    pub fn has_blacklisted_token_indexed(
        &self,
        opp: &Opportunity,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
    ) -> Option<Address> {
        let perm = self.permanent.read();
        let bl = self.entries.read();

        let now = std::time::Instant::now();
        for step in &opp.steps {
            if let Some(pool) = pool_map
                .get(&step.pool_index)
                .and_then(|&pos| pools.get(pos))
            {
                for tok in [pool.token0, pool.token1] {
                    if perm.contains(&tok) {
                        return Some(tok);
                    }
                    if let Some(&(expiry, _count)) = bl.get(&tok) {
                        if expiry > now {
                            return Some(tok);
                        }
                    }
                }
            }
        }
        None
    }

    /// Check if any token in the opportunity's route is currently blacklisted.
    /// Returns the blacklisted token address if found.
    pub fn has_blacklisted_token(&self, opp: &Opportunity, pools: &[PoolInfo]) -> Option<Address> {
        let perm = self.permanent.read();
        let bl = self.entries.read();

        let now = std::time::Instant::now();
        for step in &opp.steps {
            if let Some(pool) = pools.iter().find(|p| p.index == step.pool_index) {
                for tok in [pool.token0, pool.token1] {
                    // Check permanent blacklist first (honeypot pre-scan)
                    if perm.contains(&tok) {
                        return Some(tok);
                    }
                    // Then check temporary blacklist (runtime failures)
                    if let Some(&(expiry, _count)) = bl.get(&tok) {
                        if expiry > now {
                            return Some(tok);
                        }
                    }
                }
            }
        }
        None
    }

    /// Record a simulation failure for non-safe tokens in the route.
    /// After 3 failures, the token is blacklisted for 1 hour.
    /// AMM/timing errors are NOT counted (they don't indicate bad tokens).
    pub fn blacklist_route_tokens(&self, opp: &Opportunity, error_msg: &str, pools: &[PoolInfo]) {
        // Don't blacklist for AMM/timing errors
        if Self::is_amm_error(error_msg) {
            return;
        }

        let unsafe_tokens = self.get_route_unsafe_tokens(opp, pools);
        if unsafe_tokens.is_empty() {
            return;
        }

        let mut bl = self.entries.write();
        for tok in &unsafe_tokens {
            let entry = bl.entry(*tok).or_insert((
                std::time::Instant::now() + std::time::Duration::from_secs(600), // 10min counting window
                0,
            ));
            entry.1 += 1;

            if entry.1 >= 3 {
                // Upgrade to full 1-hour blacklist
                entry.0 = std::time::Instant::now() + std::time::Duration::from_secs(3600);
                warn!(
                    token = %tok,
                    failures = entry.1,
                    route = opp.route_label,
                    "Token blacklisted (repeated sim failures)"
                );
            }
        }
    }

    /// Get non-safe tokens from opportunity's route (candidates for blacklisting).
    fn get_route_unsafe_tokens(&self, opp: &Opportunity, pools: &[PoolInfo]) -> Vec<Address> {
        let mut result = Vec::new();
        let mut seen = HashSet::new();

        for step in &opp.steps {
            if let Some(pool) = pools.iter().find(|p| p.index == step.pool_index) {
                for tok in [pool.token0, pool.token1] {
                    if !self.safe_tokens.contains(&tok) && seen.insert(tok) {
                        result.push(tok);
                    }
                }
            }
        }
        result
    }

    /// Check if error is purely AMM/timing related (NOT a honeypot/tax/phantom token).
    /// "insufficient profit" is NOT an AMM error — it means the graph overestimates
    /// profit (phantom), so the token SHOULD be counted for blacklisting.
    fn is_amm_error(err: &str) -> bool {
        let lower = err.to_lowercase();
        let amm_patterns = [
            "insufficient output",
            "insufficient liquidity",
            "expired",
            "slippage",
            "ds-math",
            "overflow",
            "out of gas",
            "context canceled",
            "context deadline",
            "locked",
            "paused",
            "zero input",
            "zero amount",
            "v2: zero",
        ];
        for p in &amm_patterns {
            if lower.contains(p) {
                return true;
            }
        }
        false
    }

    /// Cleanup expired blacklist entries.
    pub fn cleanup(&self) {
        let now = std::time::Instant::now();
        let mut bl = self.entries.write();
        bl.retain(|_, (expiry, _)| *expiry > now);
    }

    /// Count of currently active blacklisted tokens.
    pub fn count(&self) -> usize {
        let now = std::time::Instant::now();
        self.entries
            .read()
            .values()
            .filter(|(exp, _)| *exp > now)
            .count()
    }
}
