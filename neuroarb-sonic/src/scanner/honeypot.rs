use alloy::primitives::Address;
use rust_decimal::Decimal;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use tracing::{debug, info};

use crate::chain::constants;
use crate::types::pool::PoolInfo;
use crate::types::route::PrecomputedRoute;
use crate::types::token_blacklist::TokenBlacklist;

// Honeypot Detector — wraps TokenBlacklist with route-level operations

/// Consecutive TransferFailed failures before auto-blacklisting a token.
/// If the same token appears in 8+ consecutive routes that revert with
/// TransferFailed, it's almost certainly a fee-on-transfer/honeypot token.
const TRANSFER_FAILED_THRESHOLD: u32 = 8;

/// Known revert patterns indicating fee-on-transfer or honeypot tokens.
/// These are distinct from AMM errors (slippage, liquidity) and indicate
/// the token itself is problematic.
const HONEYPOT_REVERT_PATTERNS: &[&str] = &[
    "transferfailed",
    "transfer failed",
    "transfer_failed",
    "erc20: transfer amount exceeds balance",
    "safeerc20: low-level call failed",
    "insufficient balance",
    "blacklisted",
    "trading not enabled",
    "trading is not active",
    "max transaction amount",
    "max wallet",
    "anti bot",
    "not launched",
];

/// HoneypotDetector provides route-level token blacklist operations.
///
/// It wraps the TokenBlacklist from the types module and adds:
/// 1. Route-level blacklist checking (any token in route blacklisted?)
/// 2. Revert-based automatic detection (fee-on-transfer, OutOfGas)
/// 3. TransferFailed consecutive failure tracking (auto-blacklist)
/// 4. Phantom route profit tracking integration
/// 5. Safe token protection (11 base tokens never blacklisted)
pub struct HoneypotDetector {
    /// The underlying token blacklist (session + permanent + phantom).
    blacklist: Arc<TokenBlacklist>,

    /// Per-token consecutive TransferFailed counter with last failure time.
    /// When a token reaches TRANSFER_FAILED_THRESHOLD within the decay window (10 min),
    /// it gets permanently blacklisted. Counters decay after 10 minutes of no failures.
    transfer_fail_counts: parking_lot::RwLock<HashMap<Address, (u32, std::time::Instant)>>,

    /// Set of safe tokens that should never be blacklisted.
    safe_tokens: HashSet<Address>,

    /// Set of staked/LST tokens that may produce phantom profits.
    staked_tokens: HashSet<Address>,
}

impl HoneypotDetector {
    /// Create a new HoneypotDetector wrapping the given TokenBlacklist.
    pub fn new(blacklist: Arc<TokenBlacklist>) -> Self {
        Self {
            blacklist,
            transfer_fail_counts: parking_lot::RwLock::new(HashMap::new()),
            safe_tokens: constants::safe_token_set(),
            staked_tokens: constants::staked_token_set(),
        }
    }

    /// Get reference to the underlying blacklist.
    pub fn blacklist(&self) -> &Arc<TokenBlacklist> {
        &self.blacklist
    }

    // Route-Level Blacklist Checking

    /// Check if any token in a precomputed route is blacklisted.
    ///
    /// Checks both session blacklist (temporary) and permanent blacklist.
    /// Returns true if any token in any pool along the route is blacklisted.
    pub fn check_route_blacklisted(
        &self,
        route: &PrecomputedRoute,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
        current_block: u64,
    ) -> bool {
        for step in &route.steps {
            if let Some(&pos) = pool_map.get(&step.pool_index) {
                if let Some(pool) = pools.get(pos) {
                    for tok in [pool.token0, pool.token1] {
                        if self.blacklist.is_permanent(&tok) {
                            return true;
                        }
                        if self.blacklist.is_session_blacklisted(&tok, current_block) {
                            return true;
                        }
                    }
                }
            }
        }
        false
    }

    /// Check if a route contains any staked/LST tokens (stS, wOS).
    /// Used to apply lst_profit_cap_usd to routes with phantom profit risk.
    pub fn route_has_staked_token(
        &self,
        route: &PrecomputedRoute,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
    ) -> bool {
        for step in &route.steps {
            if let Some(&pos) = pool_map.get(&step.pool_index) {
                if let Some(pool) = pools.get(pos) {
                    if self.staked_tokens.contains(&pool.token0)
                        || self.staked_tokens.contains(&pool.token1)
                    {
                        return true;
                    }
                }
            }
        }
        false
    }

    // Revert Processing — auto-detection of bad tokens

    /// Process a revert from simulation or on-chain execution.
    ///
    /// Analyzes the revert reason and takes appropriate action:
    /// - TransferFailed: increment per-token counter, blacklist after threshold
    /// - OutOfGas/unknown revert: session-blacklist non-safe tokens in the route
    /// - AMM errors (slippage, liquidity): ignored (not a token problem)
    ///
    /// `route_tokens` should be the list of non-safe tokens in the route.
    pub fn process_revert(
        &self,
        route: &PrecomputedRoute,
        revert_reason: &str,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
        current_block: u64,
    ) {
        let lower = revert_reason.to_lowercase();

        // Check if this is a honeypot/fee-on-transfer revert
        let is_honeypot_revert = HONEYPOT_REVERT_PATTERNS
            .iter()
            .any(|pattern| lower.contains(pattern));

        if is_honeypot_revert {
            self.handle_transfer_failed(route, pools, pool_map, current_block, revert_reason);
            return;
        }

        // OutOfGas with unknown cause — may indicate fee-on-transfer
        let is_out_of_gas = lower.contains("out of gas")
            || lower.contains("outofgas")
            || lower.contains("gas required exceeds");

        if is_out_of_gas {
            // Session-blacklist non-safe tokens (temporary, will expire)
            let unsafe_tokens = self.get_route_unsafe_tokens(route, pools, pool_map);
            if !unsafe_tokens.is_empty() {
                debug!(
                    route = route.label,
                    tokens_count = unsafe_tokens.len(),
                    reason = revert_reason,
                    "OutOfGas revert — session-blacklisting non-safe tokens"
                );
                for &token in &unsafe_tokens {
                    self.blacklist
                        .session_blacklist_token(token, "OutOfGas", current_block);
                }
            }
            return;
        }

        // For completely unknown reverts (no recognized pattern at all),
        // also track as potential honeypot
        let is_amm_error = is_amm_revert(&lower);
        if !is_amm_error && !lower.is_empty() {
            self.handle_transfer_failed(route, pools, pool_map, current_block, revert_reason);
        }
    }

    /// Handle a TransferFailed revert: increment per-token counters.
    /// If a token reaches TRANSFER_FAILED_THRESHOLD consecutive failures,
    /// it gets permanently blacklisted as a honeypot.
    fn handle_transfer_failed(
        &self,
        route: &PrecomputedRoute,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
        _current_block: u64,
        revert_reason: &str,
    ) {
        let unsafe_tokens = self.get_route_unsafe_tokens(route, pools, pool_map);

        let mut counts = self.transfer_fail_counts.write();
        let now = std::time::Instant::now();
        let decay_window = std::time::Duration::from_secs(600); // 10 minutes

        for tok in &unsafe_tokens {
            let entry = counts.entry(*tok).or_insert((0, now));
            // Decay: if last failure was > 10 min ago, reset counter
            if entry.1.elapsed() > decay_window {
                *entry = (0, now);
            }
            entry.0 = entry.0.saturating_add(1);
            entry.1 = now;

            if entry.0 >= TRANSFER_FAILED_THRESHOLD {
                // Permanent blacklist — this token has consistently caused TransferFailed
                let reason = format!(
                    "auto-detected honeypot/fee-on-transfer: {} consecutive TransferFailed reverts (last: {})",
                    entry.0,
                    truncate_reason(revert_reason, 100)
                );
                self.blacklist.add_permanent(*tok, &reason);
                info!(
                    token = %tok,
                    consecutive_failures = entry.0,
                    "Token permanently blacklisted (repeated TransferFailed)"
                );
                // Reset counter after blacklisting
                entry.0 = 0;
            }
        }
    }

    /// Reset the TransferFailed counter for a token (e.g., after a successful trade).
    pub fn reset_transfer_fail_count(&self, token: &Address) {
        let mut counts = self.transfer_fail_counts.write();
        counts.remove(token);
    }

    /// Reset TransferFailed counters for all tokens in a successful route.
    pub fn reset_route_fail_counts(
        &self,
        route: &PrecomputedRoute,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
    ) {
        let unsafe_tokens = self.get_route_unsafe_tokens(route, pools, pool_map);
        if unsafe_tokens.is_empty() {
            return;
        }
        let mut counts = self.transfer_fail_counts.write();
        for tok in &unsafe_tokens {
            counts.remove(tok);
        }
    }

    // Phantom Profit Tracking

    /// Track phantom profit for a route.
    /// Returns true if the route is flagged as phantom (same profit bucket
    /// for phantom_threshold_blocks consecutive blocks).
    ///
    /// Used during evaluation to skip routes with phantom LST exchange rate drift.
    pub fn track_phantom_profit(
        &self,
        route: &PrecomputedRoute,
        profit_usd: Decimal,
        current_block: u64,
    ) -> bool {
        self.blacklist
            .track_phantom(&route.label, profit_usd, current_block)
    }

    /// Check if a route is currently flagged as phantom.
    pub fn is_phantom_route(&self, route_label: &str) -> bool {
        self.blacklist.is_phantom(route_label)
    }

    // Cleanup

    /// Periodic cleanup: expire old session blacklist entries and stale phantom tracker.
    pub fn cleanup(&self, current_block: u64) {
        self.blacklist.cleanup(current_block);

        // Also decay TransferFailed counters for tokens not seen in a while.
        // We keep them until explicitly reset or the token gets blacklisted,
        // so no time-based decay here — the blacklist's own session TTL handles expiry.
    }

    /// Get diagnostic statistics.
    pub fn stats(&self, current_block: u64) -> HoneypotStats {
        HoneypotStats {
            session_blacklisted: self.blacklist.session_count(current_block),
            permanent_blacklisted: self.blacklist.permanent_count(),
            phantom_routes: self.blacklist.phantom_count(),
            transfer_fail_tracked: self.transfer_fail_counts.read().len(),
        }
    }

    // Internal Helpers

    /// Get non-safe tokens from a route (candidates for blacklisting).
    fn get_route_unsafe_tokens(
        &self,
        route: &PrecomputedRoute,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
    ) -> Vec<Address> {
        let mut result = Vec::new();
        let mut seen = HashSet::new();

        for step in &route.steps {
            if let Some(&pos) = pool_map.get(&step.pool_index) {
                if let Some(pool) = pools.get(pos) {
                    for tok in [pool.token0, pool.token1] {
                        if !self.safe_tokens.contains(&tok) && seen.insert(tok) {
                            result.push(tok);
                        }
                    }
                }
            }
        }
        result
    }
}

/// Diagnostic statistics for the honeypot detector.
#[derive(Debug, Clone)]
pub struct HoneypotStats {
    /// Number of tokens currently in session blacklist.
    pub session_blacklisted: usize,
    /// Number of tokens permanently blacklisted.
    pub permanent_blacklisted: usize,
    /// Number of routes flagged as phantom.
    pub phantom_routes: usize,
    /// Number of tokens being tracked for TransferFailed.
    pub transfer_fail_tracked: usize,
}

/// Filter pools: deactivate any pool where token0 OR token1 is in the blacklist.
/// Returns the number of pools deactivated.
pub fn filter_blacklisted_pools(
    pools: &mut [PoolInfo],
    blacklist: &TokenBlacklist,
    current_block: u64,
) -> usize {
    let mut deactivated = 0usize;
    for pool in pools.iter_mut() {
        if !pool.active {
            continue;
        }
        for tok in [pool.token0, pool.token1] {
            if blacklist.is_permanent(&tok) || blacklist.is_session_blacklisted(&tok, current_block)
            {
                pool.active = false;
                deactivated += 1;
                break;
            }
        }
    }
    if deactivated > 0 {
        info!(
            deactivated = deactivated,
            "Pools deactivated due to blacklisted tokens"
        );
    }
    deactivated
}

/// Check if a revert reason indicates an AMM/timing error (NOT a honeypot).
/// These should not trigger token blacklisting.
fn is_amm_revert(lower_reason: &str) -> bool {
    let amm_patterns = [
        "insufficient output",
        "insufficient liquidity",
        "expired",
        "slippage",
        "ds-math",
        "overflow",
        "context canceled",
        "context deadline",
        "locked",
        "paused",
        "zero input",
        "zero amount",
        "v2: zero",
        "solidly_k_invariant",
        "deadlineexpired",
        "insufficient profit",
        "gaspricetoohigh",
        "invalidpool",
        "poolnotactive",
        "reentrantcall",
    ];
    for p in &amm_patterns {
        if lower_reason.contains(p) {
            return true;
        }
    }
    false
}

/// Truncate a string for logging (avoid huge revert messages in logs).
fn truncate_reason(reason: &str, max_len: usize) -> &str {
    if reason.len() <= max_len {
        reason
    } else {
        &reason[..max_len]
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_is_amm_revert() {
        assert!(is_amm_revert("insufficient liquidity for this trade"));
        assert!(is_amm_revert("ds-math-sub-underflow"));
        assert!(is_amm_revert("solidly_k_invariant violated"));
        assert!(is_amm_revert("deadlineexpired"));
        assert!(!is_amm_revert("transferfailed"));
        assert!(!is_amm_revert("trading not enabled"));
        assert!(!is_amm_revert("some random error"));
    }

    #[test]
    fn test_truncate_reason() {
        assert_eq!(truncate_reason("short", 10), "short");
        assert_eq!(truncate_reason("a long string here", 6), "a long");
    }
}
