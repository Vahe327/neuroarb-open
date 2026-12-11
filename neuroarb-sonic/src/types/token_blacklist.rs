use alloy::primitives::Address;
use parking_lot::RwLock;
use serde::{Deserialize, Serialize};
use std::collections::{HashMap, HashSet};
use std::path::Path;
use std::sync::Arc;
use tracing::{error, info, warn};

use super::opportunity::SonicOpportunity;
use super::pool::PoolInfo;

/// Session blacklist entry: tracks failure count and expiry block for temporary blacklisting.
#[derive(Debug, Clone)]
struct SessionEntry {
    /// Block number at which this entry expires and the token becomes eligible again.
    expiry_block: u64,
    /// Number of consecutive failures recorded for this token.
    failure_count: u32,
    /// Timestamp (Instant) of the last failure, used for decay.
    last_failure: std::time::Instant,
}

/// Phantom profit tracker: detects routes with suspiciously stable profit across blocks.
/// LST tokens (stS, wOS) have internal exchange rate drift that produces phantom profits —
/// the same route shows the same profit bucket block after block but reverts on-chain.
#[derive(Debug, Clone)]
struct PhantomEntry {
    /// Quantized profit bucket (profit_usd rounded to nearest $0.01).
    last_bucket: i64,
    /// Number of consecutive blocks where profit fell in the same bucket.
    consecutive_count: u32,
    /// Block number of the last observation.
    last_block: u64,
}

/// Persistent blacklist entry for file serialization.
#[derive(Debug, Clone, Serialize, Deserialize)]
struct PersistentEntry {
    /// Token address as hex string.
    address: String,
    /// Reason for permanent blacklisting.
    reason: String,
    /// ISO 8601 timestamp when the token was blacklisted.
    added_at: String,
}

/// Persistent blacklist file format.
#[derive(Debug, Clone, Serialize, Deserialize)]
struct PersistentBlacklistFile {
    /// List of permanently blacklisted tokens.
    tokens: Vec<PersistentEntry>,
}

/// Combined token blacklist system for the Sonic arbitrage bot.
/// Provides three layers of protection:
/// 1. Session blacklist — temporary, TTL-based expiry in blocks, resets on restart.
/// 2. Permanent blacklist — persisted to file, survives restarts (honeypot tokens).
/// 3. Phantom tracker — detects routes with stable profit (LST exchange rate drift).
pub struct TokenBlacklist {
    /// Session blacklist: token -> entry with expiry block and failure count.
    session: RwLock<HashMap<Address, SessionEntry>>,
    /// Permanent blacklist: persisted honeypot/tax tokens (never expire).
    permanent: RwLock<HashSet<Address>>,
    /// Phantom profit tracker: route_key -> phantom entry.
    phantom: RwLock<HashMap<String, PhantomEntry>>,
    /// Tokens that should NEVER be blacklisted (all 11 Sonic base tokens).
    safe_tokens: HashSet<Address>,
    /// Session blacklist TTL in blocks.
    session_ttl_blocks: u64,
    /// Number of consecutive same-profit blocks before marking as phantom.
    phantom_threshold_blocks: u32,
    /// Failure counter decay interval (seconds).
    decay_interval_secs: u64,
    /// File path for persistent blacklist storage.
    persistent_file: String,
}

impl TokenBlacklist {
    /// Create a new token blacklist with the given configuration.
    /// Loads permanent blacklist from file if it exists.
    pub fn new(
        safe_tokens: HashSet<Address>,
        session_ttl_blocks: u64,
        phantom_threshold_blocks: u32,
        decay_interval_secs: u64,
        persistent_file: String,
    ) -> Arc<Self> {
        let bl = Arc::new(Self {
            session: RwLock::new(HashMap::new()),
            permanent: RwLock::new(HashSet::new()),
            phantom: RwLock::new(HashMap::new()),
            safe_tokens,
            session_ttl_blocks,
            phantom_threshold_blocks,
            decay_interval_secs,
            persistent_file,
        });

        // Load persistent blacklist from file
        bl.load_persistent();

        bl
    }

    /// Load the permanent blacklist from the persistent JSON file.
    fn load_persistent(&self) {
        let path = Path::new(&self.persistent_file);
        if !path.exists() {
            info!(file = %self.persistent_file, "No persistent blacklist file found, starting fresh");
            return;
        }

        match std::fs::read_to_string(path) {
            Ok(contents) => match serde_json::from_str::<PersistentBlacklistFile>(&contents) {
                Ok(file_data) => {
                    let mut perm = self.permanent.write();
                    let mut loaded = 0u32;
                    for entry in &file_data.tokens {
                        if let Ok(addr) = entry.address.parse::<Address>() {
                            if !self.safe_tokens.contains(&addr) {
                                perm.insert(addr);
                                loaded += 1;
                            }
                        } else {
                            warn!(address = %entry.address, "Invalid address in persistent blacklist, skipping");
                        }
                    }
                    info!(
                        count = loaded,
                        file = %self.persistent_file,
                        "Loaded persistent blacklist"
                    );
                }
                Err(e) => {
                    error!(error = %e, file = %self.persistent_file, "Failed to parse persistent blacklist JSON");
                }
            },
            Err(e) => {
                error!(error = %e, file = %self.persistent_file, "Failed to read persistent blacklist file");
            }
        }
    }

    /// Save the permanent blacklist to the persistent JSON file.
    fn save_persistent(&self) {
        let perm = self.permanent.read();
        let entries: Vec<PersistentEntry> = perm
            .iter()
            .map(|addr| PersistentEntry {
                address: format!("{:?}", addr),
                reason: "honeypot/tax token detected via execution failure".into(),
                added_at: chrono::Utc::now().to_rfc3339(),
            })
            .collect();

        let file_data = PersistentBlacklistFile { tokens: entries };

        // Ensure parent directory exists
        if let Some(parent) = Path::new(&self.persistent_file).parent() {
            if let Err(e) = std::fs::create_dir_all(parent) {
                error!(error = %e, path = %parent.display(), "Failed to create blacklist directory");
                return;
            }
        }

        match serde_json::to_string_pretty(&file_data) {
            Ok(json) => {
                if let Err(e) = std::fs::write(&self.persistent_file, json) {
                    error!(error = %e, file = %self.persistent_file, "Failed to write persistent blacklist");
                }
            }
            Err(e) => {
                error!(error = %e, "Failed to serialize persistent blacklist");
            }
        }
    }

    /// Add a token to the permanent blacklist (honeypot detected).
    /// Safe tokens are never blacklisted. Persists to file immediately.
    pub fn add_permanent(&self, token: Address, reason: &str) {
        if self.safe_tokens.contains(&token) {
            warn!(token = %token, "Attempted to permanently blacklist a safe token, ignoring");
            return;
        }

        let inserted = {
            let mut perm = self.permanent.write();
            perm.insert(token)
        };

        if inserted {
            info!(token = %token, reason = reason, "Token added to permanent blacklist");
            self.save_persistent();
        }
    }

    /// Add multiple tokens to the permanent blacklist.
    /// Safe tokens are filtered out. Persists to file after all insertions.
    pub fn add_permanent_batch(&self, tokens: &HashSet<Address>) {
        let mut any_inserted = false;
        {
            let mut perm = self.permanent.write();
            for &tok in tokens {
                if !self.safe_tokens.contains(&tok) && perm.insert(tok) {
                    any_inserted = true;
                }
            }
        }

        if any_inserted {
            self.save_persistent();
        }
    }

    /// Check if a token is permanently blacklisted.
    pub fn is_permanent(&self, token: &Address) -> bool {
        self.permanent.read().contains(token)
    }

    /// Check if a token is session-blacklisted at the given block number.
    pub fn is_session_blacklisted(&self, token: &Address, current_block: u64) -> bool {
        let session = self.session.read();
        if let Some(entry) = session.get(token) {
            entry.expiry_block > current_block
        } else {
            false
        }
    }

    /// Immediately session-blacklist a single token for one TTL period.
    /// Safe tokens are never blacklisted.
    /// Used for OutOfGas reverts where a single occurrence warrants temporary exclusion.
    pub fn session_blacklist_token(&self, token: Address, reason: &str, current_block: u64) {
        if self.safe_tokens.contains(&token) {
            return;
        }
        let expiry_block = current_block + self.session_ttl_blocks;
        let mut session = self.session.write();
        let entry = session.entry(token).or_insert(SessionEntry {
            expiry_block: 0,
            failure_count: 0,
            last_failure: std::time::Instant::now(),
        });
        // Only extend expiry if the new expiry is later
        if expiry_block > entry.expiry_block {
            entry.expiry_block = expiry_block;
        }
        entry.failure_count = entry.failure_count.saturating_add(1);
        entry.last_failure = std::time::Instant::now();
        warn!(
            token = %token,
            reason = reason,
            expiry_block = expiry_block,
            "Token session-blacklisted (OutOfGas)"
        );
    }

    /// Check if any token in the opportunity's route is blacklisted (session or permanent).
    /// Returns the first blacklisted token address if found, None otherwise.
    /// Uses an indexed pool map for O(1) pool lookups.
    pub fn has_blacklisted_token(
        &self,
        opp: &SonicOpportunity,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
        current_block: u64,
    ) -> Option<Address> {
        let perm = self.permanent.read();
        let session = self.session.read();

        for step in &opp.steps {
            let pool_index_u64 = step.pool_index.to::<u64>();
            if let Some(&pos) = pool_map.get(&pool_index_u64) {
                if let Some(pool) = pools.get(pos) {
                    for tok in [pool.token0, pool.token1] {
                        // Check permanent blacklist
                        if perm.contains(&tok) {
                            return Some(tok);
                        }
                        // Check session blacklist
                        if let Some(entry) = session.get(&tok) {
                            if entry.expiry_block > current_block {
                                return Some(tok);
                            }
                        }
                    }
                }
            }
        }
        None
    }

    /// Record a simulation failure for non-safe tokens in the route.
    /// After 3 failures within the decay interval, the token is session-blacklisted.
    /// AMM/timing errors are NOT counted (they don't indicate bad tokens).
    pub fn record_failure(
        &self,
        opp: &SonicOpportunity,
        error_msg: &str,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
        current_block: u64,
    ) {
        // Don't blacklist for AMM/timing errors
        if Self::is_amm_error(error_msg) {
            return;
        }

        let unsafe_tokens = self.get_route_unsafe_tokens(opp, pools, pool_map);
        if unsafe_tokens.is_empty() {
            return;
        }

        let now = std::time::Instant::now();
        let decay_duration = std::time::Duration::from_secs(self.decay_interval_secs);
        let mut session = self.session.write();

        for tok in &unsafe_tokens {
            let entry = session.entry(*tok).or_insert(SessionEntry {
                expiry_block: 0,
                failure_count: 0,
                last_failure: now,
            });

            // Apply decay: if last failure was more than decay_interval ago, reset counter
            if now.duration_since(entry.last_failure) > decay_duration {
                entry.failure_count = 0;
            }

            entry.failure_count += 1;
            entry.last_failure = now;

            if entry.failure_count >= 3 {
                entry.expiry_block = current_block + self.session_ttl_blocks;
                warn!(
                    token = %tok,
                    failures = entry.failure_count,
                    route = opp.route_label,
                    expiry_block = entry.expiry_block,
                    "Token session-blacklisted (repeated sim failures)"
                );
            }
        }
    }

    /// Track phantom profit for a route. Returns true if the route is phantom
    /// (same profit bucket for phantom_threshold_blocks consecutive blocks).
    pub fn track_phantom(
        &self,
        route_key: &str,
        profit_usd: rust_decimal::Decimal,
        current_block: u64,
    ) -> bool {
        // Quantize profit to nearest $0.10 bucket (multiply by 10, truncate to integer).
        // Was $0.01 granularity — phantom routes with micro-fluctuations (e.g.
        // $47.0531 vs $47.0534) stayed in the same $0.01 bucket but the 4th decimal
        // place drift in wS price caused them to shift buckets occasionally, resetting
        // the phantom counter. $0.10 buckets are more robust against price drift.
        let bucket = (profit_usd * rust_decimal::Decimal::new(10, 0))
            .trunc()
            .to_string()
            .parse::<i64>()
            .unwrap_or(0);

        let mut phantom = self.phantom.write();
        let entry = phantom
            .entry(route_key.to_string())
            .or_insert(PhantomEntry {
                last_bucket: bucket,
                // Start at 1: the first observation IS the first consecutive occurrence.
                consecutive_count: 1,
                last_block: current_block,
            });

        // Only count if this is a new block (not duplicate DAG block)
        if current_block <= entry.last_block {
            return entry.consecutive_count >= self.phantom_threshold_blocks;
        }

        if entry.last_bucket == bucket {
            entry.consecutive_count += 1;
            entry.last_block = current_block;
        } else {
            // Different profit bucket — reset counter
            entry.last_bucket = bucket;
            entry.consecutive_count = 1;
            entry.last_block = current_block;
        }

        if entry.consecutive_count >= self.phantom_threshold_blocks {
            warn!(
                route = route_key,
                bucket = bucket,
                consecutive_blocks = entry.consecutive_count,
                "Phantom profit detected — same profit bucket for {} blocks",
                entry.consecutive_count
            );
            return true;
        }

        false
    }

    /// Check if a route is currently flagged as phantom.
    pub fn is_phantom(&self, route_key: &str) -> bool {
        let phantom = self.phantom.read();
        if let Some(entry) = phantom.get(route_key) {
            entry.consecutive_count >= self.phantom_threshold_blocks
        } else {
            false
        }
    }

    /// Get non-safe tokens from an opportunity's route (candidates for blacklisting).
    fn get_route_unsafe_tokens(
        &self,
        opp: &SonicOpportunity,
        pools: &[PoolInfo],
        pool_map: &HashMap<u64, usize>,
    ) -> Vec<Address> {
        let mut result = Vec::new();
        let mut seen = HashSet::new();

        for step in &opp.steps {
            let pool_index_u64 = step.pool_index.to::<u64>();
            if let Some(&pos) = pool_map.get(&pool_index_u64) {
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

    /// Check if error is purely AMM/timing related (NOT a honeypot/tax/phantom token).
    /// These errors don't indicate bad tokens and should not trigger blacklisting.
    fn is_amm_error(err: &str) -> bool {
        let lower = err.to_lowercase();
        // Keep in sync with honeypot.rs is_amm_revert().
        // Missing patterns caused legitimate AMM errors to trigger token blacklisting.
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
            "solidly_k_invariant",
            "deadlineexpired",
            // Revert patterns shared with honeypot.rs:
            "insufficient profit",
            "gaspricetoohigh",
            "invalidpool",
            "poolnotactive",
            "reentrantcall",
        ];
        for p in &amm_patterns {
            if lower.contains(p) {
                return true;
            }
        }
        false
    }

    /// Cleanup expired session blacklist entries and stale phantom tracker entries.
    pub fn cleanup(&self, current_block: u64) {
        // Cleanup expired session entries
        {
            let mut session = self.session.write();
            session.retain(|_, entry| entry.expiry_block > current_block);
        }

        // Cleanup stale phantom entries (not updated for 1000 blocks)
        {
            let stale_threshold = current_block.saturating_sub(1000);
            let mut phantom = self.phantom.write();
            phantom.retain(|_, entry| entry.last_block > stale_threshold);
        }
    }

    /// Count of currently active session-blacklisted tokens.
    pub fn session_count(&self, current_block: u64) -> usize {
        self.session
            .read()
            .values()
            .filter(|entry| entry.expiry_block > current_block)
            .count()
    }

    /// Count of permanently blacklisted tokens.
    pub fn permanent_count(&self) -> usize {
        self.permanent.read().len()
    }

    /// Return a snapshot of all permanently blacklisted addresses.
    /// Used by the graph builder to exclude bad tokens from route precomputation.
    pub fn permanent_addresses(&self) -> HashSet<Address> {
        self.permanent.read().clone()
    }

    /// Count of routes currently flagged as phantom.
    pub fn phantom_count(&self) -> usize {
        let phantom = self.phantom.read();
        phantom
            .values()
            .filter(|entry| entry.consecutive_count >= self.phantom_threshold_blocks)
            .count()
    }
}
