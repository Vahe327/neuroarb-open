use alloy::primitives::{Address, Bytes, U256};
use alloy::sol;
use alloy::sol_types::SolCall;
use eyre::Result;
use std::collections::{HashMap, HashSet};
use std::str::FromStr;
use std::sync::Arc;
use tracing::{debug, error, info, warn};

use crate::chain::client::EvmClient;
use crate::storage::postgres_client::TokenCheckRow;
use crate::storage::PostgresClient;
use crate::types::{PoolInfo, ReserveData};

/// HoneypotChecker contract ABI.
sol! {
    #[derive(Debug)]
    struct TokenCheckRequest {
        address token;
        address baseToken;
        address router;
        uint8 poolType;   // 0=V2, 1=V3, 2=LB
        uint24 fee;
        uint256 testAmount;
    }

    #[derive(Debug)]
    struct TokenCheckResult {
        bool isHoneypot;
        bool canBuy;
        bool canSell;
        uint16 buyTaxBps;
        uint16 sellTaxBps;
        uint8 riskScore;
        string reason;
    }

    #[sol(rpc)]
    contract HoneypotChecker {
        function batchCheck(TokenCheckRequest[] calldata requests)
            external returns (TokenCheckResult[] memory results);
        function checkToken(TokenCheckRequest calldata req)
            external returns (TokenCheckResult memory result);
    }
}

/// Honeypot checker contract address on Avalanche.
fn honeypot_checker_addr() -> Address {
    std::env::var("AVALANCHE_HONEYPOT_CHECKER_ADDRESS")
        .ok()
        .and_then(|v| Address::from_str(&v).ok())
        .unwrap_or(Address::ZERO)
}

/// WAVAX address (used as base token for test swaps).
const WAVAX: &str = "0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7";

/// WAVAX balance storage slot (slot 3 for standard WETH9).
const WAVAX_BALANCE_SLOT: u64 = 3;

/// Test amount: 0.01 WAVAX (1e16 wei) — small to avoid price impact.
const TEST_AMOUNT_WEI: u128 = 10_000_000_000_000_000; // 0.01 AVAX

/// Tokens with buy+sell tax above this threshold are excluded.
const HONEYPOT_TAX_THRESHOLD_BPS: u16 = 1000; // 10% — matching Go's threshold

/// Batch size — small because each token does buy+sell swap (~2M gas each).
const BATCH_SIZE: usize = 5;

/// Max concurrent batches.
const CONCURRENCY: usize = 3;

/// Timeout per eth_call (seconds).
const CALL_TIMEOUT_SECS: u64 = 15;

/// TraderJoe V2 router on Avalanche.
const TRADERJOE_ROUTER: &str = "0x60aE616a2155Ee3d9A68541Ba4544862310933d4";

/// Result of scanning a token.
#[derive(Debug, Clone)]
pub struct TokenScanResult {
    pub token: Address,
    pub is_honeypot: bool,
    pub can_buy: bool,
    pub can_sell: bool,
    pub buy_tax_bps: u16,
    pub sell_tax_bps: u16,
    pub risk_score: u8,
    pub reason: String,
}

/// Async honeypot scanner that checks tokens via the HoneypotChecker contract
/// using eth_call with stateOverride (free, no gas).
///
/// Runs BEFORE graph building to exclude bad pools from the route graph.
pub struct HoneypotScanner {
    client: Arc<EvmClient>,
    checker_addr: Address,
    wavax: Address,
    router: Address,
}

impl HoneypotScanner {
    pub fn new(client: Arc<EvmClient>) -> Self {
        Self {
            client,
            checker_addr: honeypot_checker_addr(),
            wavax: Address::from_str(WAVAX).unwrap(),
            router: Address::from_str(TRADERJOE_ROUTER).unwrap(),
        }
    }

    /// Scan tokens with PostgreSQL cache: load known results, scan only new tokens, save back.
    /// Uses the same token_checks table as Go backend (shared data).
    /// Returns the FULL set of honeypot/tax tokens (cached + newly found).
    pub async fn scan_pools_cached(
        &self,
        pools: &[PoolInfo],
        reserves: &HashMap<u64, ReserveData>,
        pg: &Arc<PostgresClient>,
    ) -> HashSet<Address> {
        // Step 1: Load cached results from PostgreSQL (shared with Go backend)
        let cached_honeypots = pg.load_honeypot_tokens().await.unwrap_or_default();
        let cached_clean = pg.load_clean_tokens().await.unwrap_or_default();
        info!(
            cached_honeypots = cached_honeypots.len(),
            cached_clean = cached_clean.len(),
            "Loaded honeypot cache from PostgreSQL"
        );

        // Step 2: Get tokens with liquidity, subtract already-known tokens
        let all_tokens = self.extract_tokens_with_liquidity(pools, reserves);
        let new_tokens: HashSet<Address> = all_tokens
            .iter()
            .filter(|t| !cached_honeypots.contains(*t) && !cached_clean.contains(*t))
            .copied()
            .collect();

        info!(
            total_with_liquidity = all_tokens.len(),
            already_cached = all_tokens.len() - new_tokens.len(),
            to_scan = new_tokens.len(),
            "Honeypot pre-scan: only scanning new tokens"
        );

        // Step 3: Scan only new tokens
        let mut new_honeypots: HashSet<Address> = HashSet::new();
        let mut check_rows: Vec<TokenCheckRow> = Vec::new();

        if !new_tokens.is_empty() {
            let mut scanned = 0u32;
            let mut honeypots_found = 0u32;
            let mut scan_errors = 0u32;
            let token_list: Vec<Address> = new_tokens.into_iter().collect();

            for chunk in token_list.chunks(BATCH_SIZE * CONCURRENCY) {
                let batches: Vec<&[Address]> = chunk.chunks(BATCH_SIZE).collect();

                let mut handles = Vec::new();
                for batch in batches {
                    let batch_vec: Vec<Address> = batch.to_vec();
                    let scanner = self.clone_inner();
                    handles.push(tokio::spawn(async move {
                        match tokio::time::timeout(
                            tokio::time::Duration::from_secs(CALL_TIMEOUT_SECS),
                            scanner.scan_batch(&batch_vec),
                        )
                        .await
                        {
                            Ok(Ok(results)) => Ok(results),
                            Ok(Err(e)) => Err(format!("scan error: {}", e)),
                            Err(_) => Err("timeout".into()),
                        }
                    }));
                }

                for handle in handles {
                    match handle.await {
                        Ok(Ok(results)) => {
                            for result in &results {
                                scanned += 1;
                                let is_bad = result.is_honeypot
                                    || result.buy_tax_bps >= HONEYPOT_TAX_THRESHOLD_BPS
                                    || result.sell_tax_bps >= HONEYPOT_TAX_THRESHOLD_BPS;
                                if is_bad {
                                    honeypots_found += 1;
                                    new_honeypots.insert(result.token);
                                }
                                // Save full result to PG (both honeypot and clean)
                                check_rows.push(TokenCheckRow {
                                    token_address: format!("{}", result.token),
                                    is_honeypot: is_bad,
                                    can_buy: result.can_buy,
                                    can_sell: result.can_sell,
                                    buy_tax_bps: (result.buy_tax_bps.min(i16::MAX as u16)) as i16,
                                    sell_tax_bps: (result.sell_tax_bps.min(i16::MAX as u16)) as i16,
                                    risk_score: (result.risk_score.min(i16::MAX as u8)) as i16,
                                    reason: result.reason.clone(),
                                });
                            }
                        }
                        Ok(Err(e)) => {
                            scan_errors += 1;
                            debug!(error = %e, "Honeypot batch failed (non-fatal)");
                        }
                        Err(e) => {
                            scan_errors += 1;
                            debug!(error = %e, "Honeypot task panicked");
                        }
                    }
                }

                // Save to PG in batches of 500 to avoid memory buildup
                if check_rows.len() >= 500 {
                    if let Err(e) = pg.save_token_checks(&check_rows).await {
                        error!(error = %e, "Failed to save token checks to PostgreSQL");
                    }
                    check_rows.clear();
                }

                if scanned > 0 && scanned % 500 == 0 {
                    info!(
                        scanned = scanned,
                        honeypots = honeypots_found,
                        errors = scan_errors,
                        remaining = token_list.len() as u32 - scanned,
                        "Honeypot scan progress"
                    );
                }
            }

            // Save remaining rows
            if !check_rows.is_empty() {
                if let Err(e) = pg.save_token_checks(&check_rows).await {
                    error!(error = %e, "Failed to save token checks to PostgreSQL");
                }
            }

            info!(
                scanned = scanned,
                new_honeypots = honeypots_found,
                errors = scan_errors,
                "Honeypot scan of new tokens complete, saved to PostgreSQL"
            );
        }

        // Step 5: Return ALL honeypots (cached + new)
        let mut all_honeypots = cached_honeypots;
        all_honeypots.extend(new_honeypots);

        info!(
            total_honeypots = all_honeypots.len(),
            "Honeypot pre-scan complete (cached + new)"
        );

        all_honeypots
    }

    /// Extract unique non-safe tokens ONLY from pools with meaningful liquidity.
    /// Filters out dust pools (< MIN_RESERVE_WEI) to reduce scan from 52K to ~5K tokens.
    fn extract_tokens_with_liquidity(
        &self,
        pools: &[PoolInfo],
        reserves: &HashMap<u64, ReserveData>,
    ) -> HashSet<Address> {
        let safe = safe_tokens();
        let mut tokens = HashSet::new();
        // Minimum reserve to consider: ~1 AVAX worth (1e18 wei for 18-decimal tokens).
        // Pools below this have no chance of profitable arbitrage ($0.50 min profit).
        let min_reserve = U256::from(1_000_000_000_000_000_000u128); // 1e18

        for pool in pools {
            if !pool.active {
                continue;
            }
            let rd = match reserves.get(&pool.index) {
                Some(rd) => rd,
                None => continue,
            };
            if !rd.has_liquidity(pool.pool_type) {
                continue;
            }
            // Check minimum reserve: at least one side must have meaningful value
            let has_meaningful_liq = match pool.pool_type {
                crate::types::PoolType::UniswapV2 | crate::types::PoolType::Solidly => {
                    rd.reserve0 >= min_reserve || rd.reserve1 >= min_reserve
                }
                crate::types::PoolType::UniswapV3 | crate::types::PoolType::Algebra => {
                    // V3: check liquidity is meaningful (> 1e12)
                    rd.liquidity > 1_000_000_000_000
                }
                crate::types::PoolType::TraderJoeLB => {
                    rd.reserve_x >= min_reserve || rd.reserve_y >= min_reserve
                }
                _ => rd.reserve0 >= min_reserve || rd.reserve1 >= min_reserve,
            };
            if !has_meaningful_liq {
                continue;
            }
            if !safe.contains(&pool.token0) {
                tokens.insert(pool.token0);
            }
            if !safe.contains(&pool.token1) {
                tokens.insert(pool.token1);
            }
        }

        tokens
    }

    /// Clone inner references for spawning into tasks.
    fn clone_inner(&self) -> HoneypotScannerInner {
        HoneypotScannerInner {
            client: Arc::clone(&self.client),
            checker_addr: self.checker_addr,
            wavax: self.wavax,
            router: self.router,
        }
    }

    /// Scan a batch of tokens via eth_call to HoneypotChecker.batchCheck().
    async fn scan_batch(&self, tokens: &[Address]) -> Result<Vec<TokenScanResult>> {
        let inner = self.clone_inner();
        inner.scan_batch(tokens).await
    }
}

/// Inner scanner that can be sent across threads.
struct HoneypotScannerInner {
    client: Arc<EvmClient>,
    checker_addr: Address,
    wavax: Address,
    router: Address,
}

impl HoneypotScannerInner {
    async fn scan_batch(&self, tokens: &[Address]) -> Result<Vec<TokenScanResult>> {
        if tokens.is_empty() {
            return Ok(vec![]);
        }

        // Build batch request
        let requests: Vec<TokenCheckRequest> = tokens
            .iter()
            .map(|&token| {
                TokenCheckRequest {
                    token,
                    baseToken: self.wavax,
                    router: self.router,
                    poolType: 0, // V2
                    fee: 0.try_into().unwrap(),
                    testAmount: U256::from(TEST_AMOUNT_WEI),
                }
            })
            .collect();

        let call = HoneypotChecker::batchCheckCall { requests };
        let calldata = Bytes::from(call.abi_encode());

        let result = self.simulate_with_balance_override(calldata).await?;

        // Decode results
        let decoded = HoneypotChecker::batchCheckCall::abi_decode_returns(&result)
            .map_err(|e| eyre::eyre!("Failed to decode batchCheck: {}", e))?;

        let mut scan_results = Vec::with_capacity(tokens.len());
        for (i, token) in tokens.iter().enumerate() {
            if i >= decoded.len() {
                break;
            }
            let r = &decoded[i];

            let is_honeypot = r.isHoneypot
                || !r.canBuy
                || !r.canSell
                || r.buyTaxBps >= HONEYPOT_TAX_THRESHOLD_BPS
                || r.sellTaxBps >= HONEYPOT_TAX_THRESHOLD_BPS;

            scan_results.push(TokenScanResult {
                token: *token,
                is_honeypot,
                can_buy: r.canBuy,
                can_sell: r.canSell,
                buy_tax_bps: r.buyTaxBps,
                sell_tax_bps: r.sellTaxBps,
                risk_score: r.riskScore,
                reason: r.reason.clone(),
            });
        }

        Ok(scan_results)
    }

    /// Execute eth_call with stateOverride to inject WAVAX balance.
    async fn simulate_with_balance_override(&self, calldata: Bytes) -> Result<Bytes> {
        use alloy::providers::{Provider, ProviderBuilder};
        use alloy::rpc::types::TransactionRequest;

        let provider = ProviderBuilder::new().connect_http(self.client.http_url().parse()?);

        let tx = TransactionRequest::default()
            .to(self.checker_addr)
            .input(calldata.into())
            .gas_limit(25_000_000); // 25M gas limit (5 tokens × ~3M each)

        // Build stateOverride: give checker contract 100 WAVAX
        let storage_key = compute_balance_slot(self.checker_addr, WAVAX_BALANCE_SLOT);
        let balance_value = U256::from(100u64) * U256::from(10u64).pow(U256::from(18u64));

        let state_override = serde_json::json!({
            format!("{}", self.wavax): {
                "stateDiff": {
                    format!("{:#066x}", storage_key): format!("{:#066x}", balance_value)
                }
            }
        });

        let params = serde_json::json!([tx, "latest", state_override]);

        let result: Bytes = provider.raw_request("eth_call".into(), params).await?;
        Ok(result)
    }
}

/// Compute the storage slot for balanceOf(address) in a standard mapping at `slot`.
pub fn compute_balance_slot(address: Address, slot: u64) -> U256 {
    use alloy::primitives::keccak256;

    let mut data = [0u8; 64];
    data[12..32].copy_from_slice(address.as_slice());
    data[32..64].copy_from_slice(&U256::from(slot).to_be_bytes::<32>());

    let hash = keccak256(&data);
    U256::from_be_bytes(hash.0)
}

/// Tokens that are known-safe and should never be scanned.
fn safe_tokens() -> HashSet<Address> {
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
        "0xD24C2Ad096400B6FBcd2ad8B24E7acBc21A1da64", // FRAX
        "0x5c49b268c9841AFF1Cc3B0a418ff5c3442eE3F3b", // MAI
        "0x130966628846BFd36ff31a822705796e8cb8C18D", // MIM
    ]
    .iter()
    .filter_map(|s| Address::from_str(s).ok())
    .collect()
}

/// Filter pools: deactivate any pool where token0 OR token1 is in the honeypot set.
pub fn filter_honeypot_pools(pools: &mut [PoolInfo], honeypot_tokens: &HashSet<Address>) -> usize {
    let mut deactivated = 0usize;
    for pool in pools.iter_mut() {
        if !pool.active {
            continue;
        }
        if honeypot_tokens.contains(&pool.token0) || honeypot_tokens.contains(&pool.token1) {
            pool.active = false;
            deactivated += 1;
        }
    }
    deactivated
}
