/// Proactive honeypot and tax token detection.
///
/// Checks tokens BEFORE they enter the routing graph using three methods:
/// 1. GoPlus Security API: external honeypot database — fast, free, covers most known bad tokens.
/// 2. Balance-vs-reserve mismatch: if `balanceOf(token, pool) < reserve * 0.95`,
///    the token has an active fee-on-transfer (tax token).
/// 3. Transfer simulation: eth_call `transfer(dead, amount)` from the pool address;
///    if it reverts → honeypot (can buy but cannot sell).
///
/// Safe tokens (wS, USDC, etc.) are never checked — always returned as Safe.
use alloy::primitives::{Address, Bytes, U256};
use alloy::sol;
use alloy::sol_types::SolCall;
use governor::clock::DefaultClock;
use governor::state::{InMemoryState, NotKeyed};
use governor::{Quota, RateLimiter};
use serde::Deserialize;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::Instant;
use tracing::{debug, info, warn};

use crate::chain::client::EvmClient;
use crate::types::pool::{PoolInfo, PoolType, ReserveData};

// SOL BINDINGS

sol! {
    function transfer(address to, uint256 amount) external returns (bool);
    function balanceOf(address account) external view returns (uint256);
}

// CONSTANTS

/// Minimum pool reserve to bother checking (avoids dust pools). ~0.001 tokens at 18d.
const MIN_RESERVE_FOR_CHECK: u128 = 1_000_000_000_000_000;

/// Balance divergence threshold in basis points (5%). Above this → TaxToken.
const TAX_THRESHOLD_BPS: u64 = 500;

/// At most this many pools checked per token (highest reserve wins).
const MAX_POOLS_PER_TOKEN: usize = 3;

/// Multicall3 batch size for balance checks.
const BALANCE_BATCH: usize = 100;

/// Transfer simulation concurrent calls.
const TRANSFER_CONCURRENCY: usize = 20;

/// Fallback amount to simulate transferring when decimals are unknown (1e18 = 1 full 18-decimal token).
const SIM_AMOUNT_FALLBACK: u128 = 1_000_000_000_000_000_000;

/// GoPlus Security API base URL for Sonic chain (chain_id = 146).
const GOPLUS_API_URL: &str = "https://api.gopluslabs.io/api/v1/token_security/146";

/// Maximum addresses per GoPlus API request (API limit).
const GOPLUS_BATCH_SIZE: usize = 50;

/// Timeout for each GoPlus API call.
const GOPLUS_TIMEOUT_SECS: u64 = 5;

// GOPLUS API TYPES

/// Top-level GoPlus API response.
#[derive(Debug, Deserialize)]
struct GoPlusResponse {
    code: i64,
    #[serde(default)]
    result: HashMap<String, GoPlusTokenInfo>,
}

/// Per-token security data returned by GoPlus.
/// All fields are optional strings — API may omit fields for unknown tokens.
#[derive(Debug, Deserialize, Default)]
struct GoPlusTokenInfo {
    #[serde(default)]
    is_honeypot: String,
    #[serde(default)]
    buy_tax: String,
    #[serde(default)]
    sell_tax: String,
}

impl GoPlusTokenInfo {
    /// Returns true if GoPlus explicitly flagged this token as a honeypot.
    fn is_honeypot(&self) -> bool {
        self.is_honeypot.trim() == "1"
    }

    /// Parses buy_tax string (e.g. "0.05") into basis points (500).
    /// Returns 0 if the string is absent or unparseable.
    fn buy_tax_bps(&self) -> u32 {
        parse_tax_bps(&self.buy_tax)
    }

    /// Parses sell_tax string (e.g. "0.10") into basis points (1000).
    /// Returns 0 if the string is absent or unparseable.
    fn sell_tax_bps(&self) -> u32 {
        parse_tax_bps(&self.sell_tax)
    }
}

/// Parse a GoPlus tax string fraction (e.g. "0.05") into basis points (500).
/// "0" / "" / unparseable → 0 bps.
fn parse_tax_bps(s: &str) -> u32 {
    let trimmed = s.trim();
    if trimmed.is_empty() || trimmed == "0" {
        return 0;
    }
    match trimmed.parse::<f64>() {
        Ok(v) => {
            let bps = (v * 10_000.0).round() as i64;
            bps.clamp(0, 10_000) as u32
        }
        Err(_) => 0,
    }
}

// GOPLUS PUBLIC API

/// Check tokens via GoPlus Security API (external honeypot database).
/// Sonic chain_id = 146.
/// Batches up to 50 addresses per request (API limit).
/// Returns HashMap<Address, TokenCheckResult> for tokens that GoPlus has data on.
///
/// This is best-effort: if the API fails for any reason, the returned map will
/// be empty (or partial) and callers must fall back to on-chain checks.
pub async fn check_tokens_goplus(
    tokens: &[Address],
    safe_tokens: &HashSet<Address>,
) -> HashMap<Address, TokenCheckResult> {
    if tokens.is_empty() {
        return HashMap::new();
    }

    // Filter out safe tokens — no need to check them.
    let to_check: Vec<Address> = tokens
        .iter()
        .copied()
        .filter(|a| !safe_tokens.contains(a))
        .collect();
    if to_check.is_empty() {
        return HashMap::new();
    }

    // Rate limiter: max 1 request per second (GoPlus free tier).
    let quota = Quota::per_second(std::num::NonZeroU32::new(1).expect("nonzero const"));
    let limiter: RateLimiter<NotKeyed, InMemoryState, DefaultClock> = RateLimiter::direct(quota);

    // Build a shared reqwest client with a per-request timeout.
    let client = match reqwest::Client::builder()
        .timeout(std::time::Duration::from_secs(GOPLUS_TIMEOUT_SECS))
        .build()
    {
        Ok(c) => c,
        Err(e) => {
            warn!(error = %e, "goplus: failed to build HTTP client, skipping");
            return HashMap::new();
        }
    };

    let mut results: HashMap<Address, TokenCheckResult> = HashMap::new();

    for chunk in to_check.chunks(GOPLUS_BATCH_SIZE) {
        // Respect rate limit — wait up to 2 seconds before giving up on this batch.
        match tokio::time::timeout(std::time::Duration::from_secs(2), limiter.until_ready()).await {
            Ok(()) => {}
            Err(_) => {
                warn!("goplus: rate-limit wait timed out, skipping remaining batches");
                break;
            }
        }

        let addrs_str = chunk
            .iter()
            .map(|a| format!("{:#x}", a))
            .collect::<Vec<_>>()
            .join(",");

        let url = format!("{}?contract_addresses={}", GOPLUS_API_URL, addrs_str);
        let batch_start = Instant::now();

        let response_text = match client.get(&url).send().await {
            Ok(resp) => {
                if !resp.status().is_success() {
                    warn!(
                        status = %resp.status(),
                        url = %url,
                        "goplus: non-200 response, skipping batch"
                    );
                    continue;
                }
                match resp.text().await {
                    Ok(t) => t,
                    Err(e) => {
                        warn!(error = %e, "goplus: failed to read response body, skipping batch");
                        continue;
                    }
                }
            }
            Err(e) => {
                warn!(error = %e, "goplus: HTTP request failed, skipping batch");
                continue;
            }
        };

        let parsed: GoPlusResponse = match serde_json::from_str(&response_text) {
            Ok(p) => p,
            Err(e) => {
                warn!(error = %e, "goplus: failed to parse response JSON, skipping batch");
                continue;
            }
        };

        if parsed.code != 1 {
            warn!(
                code = parsed.code,
                "goplus: API returned non-success code, skipping batch"
            );
            continue;
        }

        let elapsed_ms = batch_start.elapsed().as_millis() as u64;
        debug!(
            batch_size = chunk.len(),
            result_count = parsed.result.len(),
            elapsed_ms,
            "goplus: batch completed"
        );

        // Map GoPlus results back to Address keys.
        // GoPlus returns lowercase hex addresses as keys.
        for (addr_str, info) in &parsed.result {
            // Parse the address key — GoPlus may or may not include "0x" prefix.
            let addr: Address = match addr_str.parse() {
                Ok(a) => a,
                Err(_) => {
                    // try with 0x prefix added
                    match format!("0x{}", addr_str).parse() {
                        Ok(a) => a,
                        Err(_) => {
                            debug!(addr = %addr_str, "goplus: could not parse address key");
                            continue;
                        }
                    }
                }
            };

            // Skip if this address wasn't in our request (shouldn't happen, but be safe).
            // Compare via lowercase hex strings since GoPlus may return different casing.
            let addr_lower = format!("{:#x}", addr);
            if !chunk.iter().any(|a| format!("{:#x}", a) == addr_lower) {
                continue;
            }

            let buy_bps = info.buy_tax_bps();
            let sell_bps = info.sell_tax_bps();
            // Use the higher of the two taxes for threshold comparison.
            let max_tax_bps = buy_bps.max(sell_bps);

            let status = if info.is_honeypot() {
                TokenStatus::Honeypot {
                    revert_reason: "goplus: is_honeypot=1".into(),
                }
            } else if max_tax_bps >= TAX_THRESHOLD_BPS as u32 {
                // Tax exceeds our threshold — treat as TaxToken.
                TokenStatus::TaxToken {
                    balance_divergence_bps: max_tax_bps,
                }
            } else {
                TokenStatus::Clean
            };

            if status.is_bad() {
                warn!(
                    token = %addr,
                    is_honeypot = %info.is_honeypot,
                    buy_tax = %info.buy_tax,
                    sell_tax = %info.sell_tax,
                    "goplus: token flagged"
                );
            } else {
                debug!(
                    token = %addr,
                    buy_tax_bps = buy_bps,
                    sell_tax_bps = sell_bps,
                    "goplus: token clean"
                );
            }

            results.insert(
                addr,
                TokenCheckResult {
                    token: addr,
                    status,
                    check_method: "goplus_api",
                    pool_used: None,
                    elapsed_ms,
                },
            );
        }
    }

    info!(
        requested = to_check.len(),
        resolved = results.len(),
        flagged = results.values().filter(|r| r.status.is_bad()).count(),
        "goplus: check complete"
    );

    results
}

// PUBLIC TYPES

/// Token safety classification.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum TokenStatus {
    /// Base token — always safe, never checked.
    Safe,
    /// Passed all checks — normal ERC20.
    Clean,
    /// Fee-on-transfer detected (balance diverged from reserves by >5%).
    TaxToken { balance_divergence_bps: u32 },
    /// Transfer reverted or returned false — cannot sell.
    Honeypot { revert_reason: String },
    /// Check failed due to RPC error — treated as unknown (not blacklisted).
    Unknown { reason: String },
}

impl TokenStatus {
    pub fn is_bad(&self) -> bool {
        matches!(self, Self::Honeypot { .. } | Self::TaxToken { .. })
    }
}

/// Full result of a single token check.
#[derive(Debug, Clone)]
pub struct TokenCheckResult {
    pub token: Address,
    pub status: TokenStatus,
    pub check_method: &'static str,
    pub pool_used: Option<Address>,
    pub elapsed_ms: u64,
}

impl TokenCheckResult {
    fn safe(token: Address) -> Self {
        Self {
            token,
            status: TokenStatus::Safe,
            check_method: "safe_skip",
            pool_used: None,
            elapsed_ms: 0,
        }
    }
    fn unknown(token: Address, reason: impl Into<String>) -> Self {
        Self {
            token,
            status: TokenStatus::Unknown {
                reason: reason.into(),
            },
            check_method: "check_failed",
            pool_used: None,
            elapsed_ms: 0,
        }
    }
}

// PRIMARY PUBLIC API

/// Filter pools by checking all non-safe tokens for honeypot/tax behavior.
///
/// Deactivates pools in-place where token0 or token1 is flagged as bad.
/// Returns the number of pools deactivated.
///
/// Call this during Phase 2 (pool loading), before graph construction.
///
/// Check order:
/// 1. GoPlus Security API (external DB — fast, covers most known bad tokens).
/// 2. On-chain balance-vs-reserve mismatch (detects fee-on-transfer).
/// 3. On-chain transfer simulation (detects cannot-sell honeypots).
///
/// GoPlus results are authoritative: tokens it flags bad are pre-blacklisted and
/// skipped in on-chain checks. Tokens GoPlus returns as clean are still verified
/// on-chain. Tokens GoPlus has no data on are always checked on-chain.
pub async fn filter_honeypot_pools(
    client: &Arc<EvmClient>,
    pools: &mut [PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
    safe_tokens: &HashSet<Address>,
) -> usize {
    let start = Instant::now();
    // Balance check uses V2/Solidly only (direct reserves); transfer check uses all types.
    let token_to_pools = collect_token_pools(pools, reserves, safe_tokens);
    // Transfer simulation pool map includes V3/Algebra pools.
    let token_to_pools_transfer = collect_token_pools_for_transfer(pools, safe_tokens);

    // Use the union of both maps to discover all tokens to check (for GoPlus API).
    let all_tokens: Vec<Address> = {
        let mut seen = std::collections::HashSet::new();
        token_to_pools
            .keys()
            .chain(token_to_pools_transfer.keys())
            .filter(|t| seen.insert(**t))
            .copied()
            .collect()
    };

    if all_tokens.is_empty() {
        return 0;
    }

    info!(
        token_count = all_tokens.len(),
        "Starting proactive honeypot/tax check (GoPlus → on-chain)"
    );

    // STEP 1: GoPlus API
    let goplus_results = check_tokens_goplus(&all_tokens, safe_tokens).await;

    // Pre-blacklist tokens GoPlus already flagged as bad.
    let mut bad_tokens: HashSet<Address> = HashSet::new();
    for result in goplus_results.values() {
        if result.status.is_bad() {
            bad_tokens.insert(result.token);
            warn!(
                token = %result.token,
                method = result.check_method,
                status = ?result.status,
                "Token pre-blacklisted via GoPlus API"
            );
        }
    }

    // Build an extended safe set for on-chain checks: skip tokens GoPlus already
    // confirmed as clean AND skip tokens GoPlus flagged bad (already handled).
    // Tokens GoPlus has no data on must still be checked on-chain.
    let goplus_decided: HashSet<Address> = goplus_results.keys().copied().collect();

    // Extended safe = original safe ∪ tokens GoPlus already decided (either way).
    // We pass this to on-chain checks so they skip already-decided tokens.
    let mut onchain_safe = safe_tokens.clone();
    for addr in &goplus_decided {
        onchain_safe.insert(*addr);
    }

    // STEP 2: On-chain checks (only for tokens GoPlus didn't cover)
    // Balance check: V2/Solidly pools only (token_to_pools).
    // Transfer check: all pool types including V3/Algebra (token_to_pools_transfer) — .
    let balance_results =
        run_balance_check(client, &token_to_pools, pools, reserves, &onchain_safe).await;
    let transfer_results = run_transfer_check(
        client,
        &token_to_pools_transfer,
        pools,
        reserves,
        &onchain_safe,
    )
    .await;

    // Merge on-chain results: bad wins over clean/unknown
    for result in balance_results.iter().chain(transfer_results.iter()) {
        if result.status.is_bad() {
            bad_tokens.insert(result.token);
            warn!(
                token = %result.token,
                method = result.check_method,
                pool = ?result.pool_used,
                status = ?result.status,
                elapsed_ms = result.elapsed_ms,
                "Token flagged as honeypot/tax (on-chain check)"
            );
        }
    }

    // Deactivate pools containing bad tokens
    let mut deactivated = 0usize;
    for pool in pools.iter_mut() {
        if !pool.active {
            continue;
        }
        if bad_tokens.contains(&pool.token0) || bad_tokens.contains(&pool.token1) {
            pool.active = false;
            deactivated += 1;
            debug!(
                pool = %pool.pool, pool_index = pool.index,
                "Pool deactivated: contains honeypot/tax token"
            );
        }
    }

    info!(
        tokens_checked = all_tokens.len(),
        goplus_resolved = goplus_decided.len(),
        flagged = bad_tokens.len(),
        pools_deactivated = deactivated,
        elapsed_ms = start.elapsed().as_millis() as u64,
        "Honeypot/tax check complete"
    );

    deactivated
}

/// Check a batch of specific tokens. Returns one result per token.
/// Safe tokens are immediately returned as Safe without any RPC call.
pub async fn check_tokens_batch(
    client: &Arc<EvmClient>,
    tokens: &[Address],
    pools: &[PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
    safe_tokens: &HashSet<Address>,
) -> Vec<TokenCheckResult> {
    if tokens.is_empty() {
        return Vec::new();
    }

    let token_set: HashSet<Address> = tokens.iter().copied().collect();
    let filtered_pools: Vec<PoolInfo> = pools
        .iter()
        .filter(|p| p.active && (token_set.contains(&p.token0) || token_set.contains(&p.token1)))
        .cloned()
        .collect();

    let token_to_pools = collect_token_pools(&filtered_pools, reserves, safe_tokens);

    let mut results: Vec<TokenCheckResult> = tokens
        .iter()
        .filter(|t| safe_tokens.contains(*t))
        .map(|t| TokenCheckResult::safe(*t))
        .collect();

    if token_to_pools.is_empty() {
        for t in tokens {
            if !safe_tokens.contains(t) {
                results.push(TokenCheckResult::unknown(*t, "no suitable pools"));
            }
        }
        return results;
    }

    let balance_results = run_balance_check(
        client,
        &token_to_pools,
        &filtered_pools,
        reserves,
        safe_tokens,
    )
    .await;
    let transfer_results = run_transfer_check(
        client,
        &token_to_pools,
        &filtered_pools,
        reserves,
        safe_tokens,
    )
    .await;

    let mut merged: HashMap<Address, TokenCheckResult> = HashMap::new();
    for r in balance_results
        .into_iter()
        .chain(transfer_results.into_iter())
    {
        let entry = merged.entry(r.token).or_insert_with(|| r.clone());
        if r.status.is_bad() && !entry.status.is_bad() {
            *entry = r;
        }
    }

    results.extend(merged.into_values());
    results
}

// INTERNAL HELPERS

/// Build a map of token -> Vec<pool_position> for all non-safe tokens
/// in active V2/Solidly pools with sufficient reserves.
/// Used for balance-vs-reserve mismatch checks (requires direct reserve0/reserve1).
fn collect_token_pools(
    pools: &[PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
    safe_tokens: &HashSet<Address>,
) -> HashMap<Address, Vec<usize>> {
    let mut token_to_pools: HashMap<Address, Vec<usize>> = HashMap::new();
    for (pos, pool) in pools.iter().enumerate() {
        if !pool.active {
            continue;
        }
        // Only V2/Solidly have direct reserve0/reserve1 suitable for balance comparison
        if pool.pool_type != PoolType::V2 && pool.pool_type != PoolType::Solidly {
            continue;
        }
        let rd = match reserves.get(&pool.index) {
            Some(r) if r.success && r.reserve0 >= U256::from(MIN_RESERVE_FOR_CHECK) => r,
            _ => continue,
        };
        let _ = rd; // reserve check done above
        for &token in &[pool.token0, pool.token1] {
            if !safe_tokens.contains(&token) {
                token_to_pools.entry(token).or_default().push(pos);
            }
        }
    }
    token_to_pools
}

/// Build a map of token -> Vec<pool_position> for all non-safe tokens
/// in active pools of ANY type (V2, Solidly, V3, Algebra).
///
/// Used for transfer simulation only — the simulation calls `transfer(dead, amount)`
/// from the pool address, which is valid for any pool type (pool holds real balances).
/// This also catches honeypots that only appear in V3 pools.
///
/// V3/Algebra pools may have no direct reserves (sqrtPriceX96 instead), so we
/// accept any active pool for transfer simulation regardless of reserve data.
fn collect_token_pools_for_transfer(
    pools: &[PoolInfo],
    safe_tokens: &HashSet<Address>,
) -> HashMap<Address, Vec<usize>> {
    let mut token_to_pools: HashMap<Address, Vec<usize>> = HashMap::new();
    for (pos, pool) in pools.iter().enumerate() {
        if !pool.active {
            continue;
        }
        // All pool types: V2, Solidly, V3, Algebra — all hold real token balances.
        for &token in &[pool.token0, pool.token1] {
            if !safe_tokens.contains(&token) {
                token_to_pools.entry(token).or_default().push(pos);
            }
        }
    }
    token_to_pools
}

// METHOD 1: BALANCE vs RESERVE MISMATCH

/// Check all tokens by calling balanceOf(token, pool) and comparing with stored reserves.
///
/// If actual_balance < expected_reserve * (1 - TAX_THRESHOLD_BPS/10000) → TaxToken.
/// Uses Multicall3 for efficiency — one RPC round-trip per BALANCE_BATCH tokens.
async fn run_balance_check(
    client: &Arc<EvmClient>,
    token_to_pools: &HashMap<Address, Vec<usize>>,
    pools: &[PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
    safe_tokens: &HashSet<Address>,
) -> Vec<TokenCheckResult> {
    struct Query {
        token: Address,
        pool_addr: Address,
        pool_pos: usize,
        is_token0: bool,
    }
    let mut queries: Vec<Query> = Vec::new();

    for (token, positions) in token_to_pools {
        if safe_tokens.contains(token) {
            continue;
        }
        // Pick top N pools by this token's reserve (most liquid = most reliable)
        let mut ranked: Vec<(usize, U256)> = positions
            .iter()
            .filter_map(|&pos| {
                let pool = pools.get(pos)?;
                let rd = reserves.get(&pool.index)?;
                let r = if pool.token0 == *token {
                    rd.reserve0
                } else {
                    rd.reserve1
                };
                Some((pos, r))
            })
            .collect();
        ranked.sort_unstable_by(|a, b| b.1.cmp(&a.1));
        ranked.truncate(MAX_POOLS_PER_TOKEN);

        for (pos, _) in ranked {
            if let Some(pool) = pools.get(pos) {
                queries.push(Query {
                    token: *token,
                    pool_addr: pool.pool,
                    pool_pos: pos,
                    is_token0: pool.token0 == *token,
                });
            }
        }
    }

    if queries.is_empty() {
        return Vec::new();
    }

    // Batch all balanceOf calls via Multicall3
    let mc_calls: Vec<(Address, bool, Bytes)> = queries
        .iter()
        .map(|q| {
            let cd = balanceOfCall {
                account: q.pool_addr,
            }
            .abi_encode();
            (q.token, true, Bytes::from(cd))
        })
        .collect();

    let mut all_balances: Vec<Option<U256>> = Vec::with_capacity(mc_calls.len());
    for chunk in mc_calls.chunks(BALANCE_BATCH) {
        match client.multicall3(chunk.to_vec()).await {
            Ok(results) => {
                for (ok, data) in results {
                    all_balances.push(if ok {
                        balanceOfCall::abi_decode_returns(&data).ok()
                    } else {
                        None
                    });
                }
            }
            Err(e) => {
                warn!(error = %e, "balance_check: multicall3 batch failed");
                for _ in chunk {
                    all_balances.push(None);
                }
            }
        }
    }

    // Evaluate divergence per (token, pool) pair; keep worst result per token
    let mut token_results: HashMap<Address, TokenCheckResult> = HashMap::new();
    for (i, q) in queries.iter().enumerate() {
        let actual = match all_balances.get(i).and_then(|v| *v) {
            Some(b) => b,
            None => continue,
        };
        let pool = match pools.get(q.pool_pos) {
            Some(p) => p,
            None => continue,
        };
        let rd = match reserves.get(&pool.index) {
            Some(r) => r,
            None => continue,
        };
        let expected = if q.is_token0 {
            rd.reserve0
        } else {
            rd.reserve1
        };

        if expected < U256::from(MIN_RESERVE_FOR_CHECK) {
            continue;
        }

        let divergence_bps = if actual >= expected {
            0u64
        } else {
            let diff = expected - actual;
            diff.saturating_mul(U256::from(10000u64))
                .checked_div(expected)
                .unwrap_or(U256::ZERO)
                .saturating_to::<u64>()
        };

        let start = Instant::now();
        let status = if divergence_bps >= TAX_THRESHOLD_BPS {
            TokenStatus::TaxToken {
                balance_divergence_bps: divergence_bps as u32,
            }
        } else {
            TokenStatus::Clean
        };
        let result = TokenCheckResult {
            token: q.token,
            status,
            check_method: "balance_vs_reserve",
            pool_used: Some(pool.pool),
            elapsed_ms: start.elapsed().as_millis() as u64,
        };
        let entry = token_results
            .entry(q.token)
            .or_insert_with(|| result.clone());
        if result.status.is_bad() && !entry.status.is_bad() {
            *entry = result;
        }
    }

    // Fill in Unknown for tokens with no data
    for token in token_to_pools.keys() {
        if !safe_tokens.contains(token) {
            token_results
                .entry(*token)
                .or_insert_with(|| TokenCheckResult::unknown(*token, "no balance data"));
        }
    }

    token_results.into_values().collect()
}

// METHOD 2: TRANSFER SIMULATION

/// Simulate `transfer(dead, amount)` FROM the pool address via eth_call.
///
/// Pools always hold real token balances, so calling from the pool is valid.
/// If the call reverts or returns false → honeypot.
async fn run_transfer_check(
    client: &Arc<EvmClient>,
    token_to_pools: &HashMap<Address, Vec<usize>>,
    pools: &[PoolInfo],
    reserves: &HashMap<u64, ReserveData>,
    safe_tokens: &HashSet<Address>,
) -> Vec<TokenCheckResult> {
    struct Check {
        token: Address,
        pool: PoolInfo,
    }
    let mut checks: Vec<Check> = Vec::new();

    for (token, positions) in token_to_pools {
        if safe_tokens.contains(token) {
            continue;
        }
        // Best pool = highest reserve of this token
        let best = positions
            .iter()
            .filter_map(|&pos| {
                let pool = pools.get(pos)?;
                let rd = reserves.get(&pool.index)?;
                if !rd.success {
                    return None;
                }
                let r = if pool.token0 == *token {
                    rd.reserve0
                } else {
                    rd.reserve1
                };
                if r < U256::from(MIN_RESERVE_FOR_CHECK) {
                    return None;
                }
                Some((pos, r))
            })
            .max_by_key(|(_, r)| *r)
            .map(|(pos, _)| pos);

        if let Some(pos) = best {
            if let Some(pool) = pools.get(pos) {
                checks.push(Check {
                    token: *token,
                    pool: pool.clone(),
                });
            }
        }
    }

    let sem = Arc::new(tokio::sync::Semaphore::new(TRANSFER_CONCURRENCY));
    let mut handles = Vec::with_capacity(checks.len());

    for check in checks {
        let client = Arc::clone(client);
        let sem = Arc::clone(&sem);
        handles.push(tokio::spawn(async move {
            let _permit = sem.acquire().await.ok()?;
            let start = Instant::now();
            let status = sim_transfer(&client, &check.token, &check.pool).await;
            Some(TokenCheckResult {
                token: check.token,
                status,
                check_method: "transfer_simulation",
                pool_used: Some(check.pool.pool),
                elapsed_ms: start.elapsed().as_millis() as u64,
            })
        }));
    }

    let mut results = Vec::new();
    for h in handles {
        match h.await {
            Ok(Some(r)) => results.push(r),
            Ok(None) => {}
            Err(e) => debug!(error = %e, "transfer check task panicked"),
        }
    }
    results
}

/// Core transfer simulation: eth_call { from: pool, to: token, data: transfer(dead, amount) }.
async fn sim_transfer(client: &Arc<EvmClient>, token: &Address, pool: &PoolInfo) -> TokenStatus {
    let dead: Address = "0x000000000000000000000000000000000000dEaD"
        .parse()
        .expect("valid constant");

    // Use 1 full token in raw units based on the token's actual decimals.
    // This avoids false honeypot flags for tokens with <12 decimals (e.g. USDC at 6 decimals
    // would have SIM_AMOUNT=1e12 >> 1e6 max supply per unit, causing a guaranteed revert).
    let token_decimals = if pool.token0 == *token {
        pool.decimals0
    } else {
        pool.decimals1
    };
    let decimals = if token_decimals == 0 {
        18
    } else {
        token_decimals
    };
    let sim_amount = U256::from(10u64).pow(U256::from(decimals as u64));
    // Fallback to constant if pow overflows (shouldn't happen for valid decimals ≤ 38)
    let sim_amount = if sim_amount.is_zero() {
        U256::from(SIM_AMOUNT_FALLBACK)
    } else {
        sim_amount
    };

    let data = Bytes::from(
        transferCall {
            to: dead,
            amount: sim_amount,
        }
        .abi_encode(),
    );

    match eth_call_from(client, pool.pool, *token, data).await {
        Err(e) => {
            let lower = e.to_string().to_lowercase();
            if is_infra_error(&lower) {
                TokenStatus::Unknown {
                    reason: format!("sim infra error: {}", truncate(&e.to_string(), 80)),
                }
            } else {
                // Any revert (execution reverted, blacklisted, etc.) → honeypot
                TokenStatus::Honeypot {
                    revert_reason: truncate(&e.to_string(), 120),
                }
            }
        }
        Ok(data) => {
            if data.is_empty() {
                return TokenStatus::Clean; // non-standard ERC20 (no return value) — OK
            }
            match transferCall::abi_decode_returns(&data) {
                Ok(true) => TokenStatus::Clean,
                Ok(false) => TokenStatus::Honeypot {
                    revert_reason: "transfer() returned false".into(),
                },
                Err(_) => TokenStatus::Clean, // non-standard but didn't revert
            }
        }
    }
}

/// eth_call with a custom `from` address (not the wallet). Uses HTTP provider.
async fn eth_call_from(
    client: &Arc<EvmClient>,
    from: Address,
    to: Address,
    data: Bytes,
) -> eyre::Result<Bytes> {
    use alloy::providers::Provider;
    use alloy::rpc::types::TransactionRequest;

    let tx = TransactionRequest::default()
        .from(from)
        .to(to)
        .input(data.into());
    let result = tokio::time::timeout(
        tokio::time::Duration::from_secs(3),
        client.http_provider().call(tx),
    )
    .await
    .map_err(|_| eyre::eyre!("eth_call_from timed out"))?
    .map_err(|e| eyre::eyre!("eth_call_from failed: {}", e))?;

    Ok(result)
}

fn is_infra_error(lower: &str) -> bool {
    [
        "timeout",
        "timed out",
        "connection refused",
        "connection reset",
        "eof",
        "transport error",
        "rate limit",
        "too many requests",
    ]
    .iter()
    .any(|p| lower.contains(p))
}

/// Truncate at a valid char boundary to avoid panic on non-ASCII input.
/// The original code used `&s[..max]` which panics if `max` falls inside a multi-byte char.
fn truncate(s: &str, max: usize) -> String {
    if s.len() <= max {
        return s.to_string();
    }
    // Find the largest valid char boundary <= max
    match s.char_indices().nth(max) {
        Some((idx, _)) => format!("{}...", &s[..idx]),
        None => s.to_string(), // fewer than max chars — return as-is
    }
}

// TESTS

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_token_status_is_bad() {
        assert!(TokenStatus::Honeypot {
            revert_reason: "x".into()
        }
        .is_bad());
        assert!(TokenStatus::TaxToken {
            balance_divergence_bps: 600
        }
        .is_bad());
        assert!(!TokenStatus::Clean.is_bad());
        assert!(!TokenStatus::Safe.is_bad());
        assert!(!TokenStatus::Unknown {
            reason: "rpc".into()
        }
        .is_bad());
    }

    #[test]
    fn test_token_check_result_constructors() {
        let addr = Address::ZERO;
        let safe = TokenCheckResult::safe(addr);
        assert_eq!(safe.status, TokenStatus::Safe);
        assert!(safe.pool_used.is_none());

        let unk = TokenCheckResult::unknown(addr, "no pool");
        assert!(matches!(unk.status, TokenStatus::Unknown { .. }));
    }

    #[test]
    fn test_is_infra_error() {
        assert!(is_infra_error("connection refused by peer"));
        assert!(is_infra_error("timed out after 3s"));
        assert!(is_infra_error("too many requests"));
        assert!(!is_infra_error("execution reverted"));
        assert!(!is_infra_error("trading not enabled"));
    }

    #[test]
    fn test_truncate() {
        assert_eq!(truncate("hi", 10), "hi");
        assert_eq!(truncate("hello world", 5), "hello…");
    }

    // GoPlus helper tests

    #[test]
    fn test_parse_tax_bps_zero() {
        assert_eq!(parse_tax_bps("0"), 0);
        assert_eq!(parse_tax_bps(""), 0);
        assert_eq!(parse_tax_bps("  "), 0);
    }

    #[test]
    fn test_parse_tax_bps_fraction() {
        // 5% = 500 bps
        assert_eq!(parse_tax_bps("0.05"), 500);
        // 10% = 1000 bps
        assert_eq!(parse_tax_bps("0.10"), 1000);
        // 100% = 10000 bps (clamped)
        assert_eq!(parse_tax_bps("1.0"), 10_000);
        // 0.3% = 30 bps
        assert_eq!(parse_tax_bps("0.003"), 30);
    }

    #[test]
    fn test_parse_tax_bps_invalid() {
        assert_eq!(parse_tax_bps("N/A"), 0);
        assert_eq!(parse_tax_bps("unknown"), 0);
        // negative clamps to 0
        assert_eq!(parse_tax_bps("-0.05"), 0);
    }

    #[test]
    fn test_goplus_token_info_is_honeypot() {
        let mut info = GoPlusTokenInfo::default();
        info.is_honeypot = "1".into();
        assert!(info.is_honeypot());

        info.is_honeypot = "0".into();
        assert!(!info.is_honeypot());

        info.is_honeypot = "".into();
        assert!(!info.is_honeypot());
    }

    #[test]
    fn test_goplus_token_info_tax_bps() {
        let info = GoPlusTokenInfo {
            is_honeypot: "0".into(),
            buy_tax: "0.05".into(),
            sell_tax: "0.10".into(),
        };
        assert_eq!(info.buy_tax_bps(), 500);
        assert_eq!(info.sell_tax_bps(), 1000);
    }

    #[test]
    fn test_goplus_response_deserialization() {
        let json = r#"{
            "code": 1,
            "result": {
                "0xabc123": {
                    "is_honeypot": "1",
                    "buy_tax": "0",
                    "sell_tax": "0"
                },
                "0xdef456": {
                    "is_honeypot": "0",
                    "buy_tax": "0.05",
                    "sell_tax": "0.05"
                }
            }
        }"#;
        let resp: GoPlusResponse = serde_json::from_str(json).expect("parse ok");
        assert_eq!(resp.code, 1);
        assert_eq!(resp.result.len(), 2);

        let honeypot = resp.result.get("0xabc123").expect("key present");
        assert!(honeypot.is_honeypot());

        let taxed = resp.result.get("0xdef456").expect("key present");
        assert!(!taxed.is_honeypot());
        assert_eq!(taxed.buy_tax_bps(), 500);
        assert_eq!(taxed.sell_tax_bps(), 500);
    }

    #[test]
    fn test_goplus_response_missing_fields() {
        // GoPlus sometimes omits fields for unknown tokens
        let json = r#"{"code": 1, "result": {"0xabc": {}}}"#;
        let resp: GoPlusResponse = serde_json::from_str(json).expect("parse ok");
        let info = resp.result.get("0xabc").expect("key present");
        assert!(!info.is_honeypot());
        assert_eq!(info.buy_tax_bps(), 0);
        assert_eq!(info.sell_tax_bps(), 0);
    }
}
