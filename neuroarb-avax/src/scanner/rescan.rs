use alloy::primitives::{Address, Bytes, U256};
use alloy::sol_types::SolCall;
use eyre::Result;
use std::collections::{HashMap, HashSet};
use std::str::FromStr;
use std::sync::Arc;
use tracing::{debug, error, info, warn};

use super::honeypot::{HoneypotChecker, TokenCheckRequest, TokenCheckResult, TokenScanResult};
use crate::chain::client::EvmClient;
use crate::storage::postgres_client::TokenCheckRow;
use crate::storage::PostgresClient;
use crate::types::{PoolInfo, PoolType, ReserveData};

/// Avalanche DEX router addresses for HoneypotChecker swap simulation.
/// The checker contract needs a router to actually perform buy/sell swaps.
struct DexRouter {
    name: &'static str,
    router: Address,
    pool_type: u8, // 0=V2, 1=V3, 2=LB
}

fn avalanche_routers() -> Vec<DexRouter> {
    vec![
        DexRouter {
            name: "traderjoe_v2",
            router: Address::from_str("0x60aE616a2155Ee3d9A68541Ba4544862310933d4").unwrap(),
            pool_type: 0,
        },
        DexRouter {
            name: "pangolin",
            router: Address::from_str("0xE54Ca86531e17Ef3616d22Ca28b0D458b6C89106").unwrap(),
            pool_type: 0,
        },
        DexRouter {
            name: "sushiswap",
            router: Address::from_str("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506").unwrap(),
            pool_type: 0,
        },
        DexRouter {
            name: "uniswap_v2",
            router: Address::from_str("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506").unwrap(), // same as sushi on avax
            pool_type: 0,
        },
        DexRouter {
            name: "uniswap_v3",
            router: Address::from_str("0xbb00FF08d01D300023C629E8fFfFcb65A5a578cE").unwrap(),
            pool_type: 1,
        },
        DexRouter {
            name: "sushiswap_v3",
            router: Address::from_str("0x33895c09a0Ec0718Ce66AB35A1AF6b1e60b3b72e").unwrap(),
            pool_type: 1,
        },
        DexRouter {
            name: "pancakeswap_v3",
            router: Address::from_str("0xbb00FF08d01D300023C629E8fFfFcb65A5a578cE").unwrap(),
            pool_type: 1,
        },
        DexRouter {
            name: "traderjoe_lb",
            router: Address::from_str("0x18556DA13313f3532c54711497A8FedAC273220E").unwrap(),
            pool_type: 2,
        },
        DexRouter {
            name: "pharaoh",
            router: Address::from_str("0xAAA45c8F5ef92a000a121d102F4e89278a711Faa").unwrap(),
            pool_type: 0, // solidly uses V2 interface
        },
    ]
}

/// Base tokens that can be used for test swaps.
fn base_token_set() -> HashSet<Address> {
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
    ]
    .iter()
    .filter_map(|s| Address::from_str(s).ok())
    .collect()
}

/// WAVAX address and balance slot for state override injection.
const WAVAX: &str = "0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7";
const WAVAX_BALANCE_SLOT: u64 = 3;
fn honeypot_checker_addr() -> Address {
    std::env::var("AVALANCHE_HONEYPOT_CHECKER_ADDRESS")
        .ok()
        .and_then(|v| Address::from_str(&v).ok())
        .unwrap_or(Address::ZERO)
}
const TEST_AMOUNT_WEI: u128 = 10_000_000_000_000_000; // 0.01 AVAX

/// Real honeypot threshold: 10% tax (matching Go's HONEYPOT_TAX_THRESHOLD = 1000 bps).
/// Tokens with < 10% tax are NOT honeypots, they're just tax tokens.
const HONEYPOT_TAX_BPS: u16 = 1000;

/// Low-tax threshold: tokens with ≤ 3% tax are tradeable.
const LOW_TAX_THRESHOLD_BPS: u16 = 300;

/// Info about best pool to test a token through.
#[derive(Debug, Clone)]
struct TokenPoolMatch {
    token: Address,
    base_token: Address,
    router: Address,
    pool_type: u8, // 0=V2, 1=V3, 2=LB for HoneypotChecker
    fee: u32,
    dex_name: String,
}

/// Background re-scanner that verifies tokens currently marked as honeypot.
/// Many are false positives from the initial scan (wrong router, wrong base token).
/// This scanner finds the correct pool/router for each token and re-checks.
pub struct HoneypotRescanner {
    client: Arc<EvmClient>,
    pg: Arc<PostgresClient>,
    checker_addr: Address,
    wavax: Address,
}

impl HoneypotRescanner {
    pub fn new(client: Arc<EvmClient>, pg: Arc<PostgresClient>) -> Self {
        Self {
            client,
            pg,
            checker_addr: honeypot_checker_addr(),
            wavax: Address::from_str(WAVAX).unwrap(),
        }
    }

    /// Start background re-scan loop. Runs every 30 minutes.
    /// Re-checks tokens marked as honeypot using the correct pool/router.
    pub fn start_background(self: Arc<Self>, pools: Arc<parking_lot::RwLock<Vec<PoolInfo>>>) {
        tokio::spawn(async move {
            // Wait 2 minutes for the bot to fully start
            tokio::time::sleep(tokio::time::Duration::from_secs(120)).await;

            loop {
                match self.run_rescan(&pools).await {
                    Ok((rescanned, released)) => {
                        info!(
                            rescanned = rescanned,
                            released = released,
                            "Honeypot re-scan cycle complete"
                        );
                    }
                    Err(e) => {
                        error!(error = %e, "Honeypot re-scan failed");
                    }
                }

                // Wait 30 minutes before next re-scan
                tokio::time::sleep(tokio::time::Duration::from_secs(1800)).await;
            }
        });
    }

    /// Run one re-scan cycle:
    /// 1. Load honeypot tokens from PG
    /// 2. Find correct pool/router for each
    /// 3. Re-check via HoneypotChecker
    /// 4. Update PG with corrected results
    async fn run_rescan(&self, pools: &parking_lot::RwLock<Vec<PoolInfo>>) -> Result<(u32, u32)> {
        // Step 1: Load tokens currently marked as honeypot
        let honeypot_tokens = self.pg.load_honeypot_tokens().await?;
        if honeypot_tokens.is_empty() {
            return Ok((0, 0));
        }

        // Step 2: Find correct pool/router match for each token
        let matches = {
            let p = pools.read();
            self.find_pool_matches(&honeypot_tokens, &p)
        };

        info!(
            total_honeypots = honeypot_tokens.len(),
            with_pool_match = matches.len(),
            "Re-scan: found pool matches for honeypot tokens"
        );

        if matches.is_empty() {
            return Ok((0, 0));
        }

        // Step 3: Re-check in batches
        let mut rescanned = 0u32;
        let mut released = 0u32;
        let mut check_rows: Vec<TokenCheckRow> = Vec::new();
        let mut released_tokens: HashSet<Address> = HashSet::new();

        let batch_size = 3usize;
        let concurrency = 2usize;

        for chunk in matches.chunks(batch_size * concurrency) {
            let batches: Vec<&[TokenPoolMatch]> = chunk.chunks(batch_size).collect();

            let mut handles = Vec::new();
            for batch in batches {
                let batch_vec: Vec<TokenPoolMatch> = batch.to_vec();
                let client = Arc::clone(&self.client);
                let checker_addr = self.checker_addr;
                let wavax = self.wavax;

                handles.push(tokio::spawn(async move {
                    match tokio::time::timeout(
                        tokio::time::Duration::from_secs(20),
                        rescan_batch(&client, checker_addr, wavax, &batch_vec),
                    )
                    .await
                    {
                        Ok(Ok(results)) => Ok(results),
                        Ok(Err(e)) => Err(format!("rescan error: {}", e)),
                        Err(_) => Err("timeout".into()),
                    }
                }));
            }

            for handle in handles {
                match handle.await {
                    Ok(Ok(results)) => {
                        for (result, pool_match) in &results {
                            rescanned += 1;

                            // Determine if token is really a honeypot with correct thresholds
                            let is_real_honeypot = !result.can_buy
                                || !result.can_sell
                                || result.buy_tax_bps >= HONEYPOT_TAX_BPS
                                || result.sell_tax_bps >= HONEYPOT_TAX_BPS;

                            if !is_real_honeypot {
                                released += 1;
                                released_tokens.insert(result.token);
                                debug!(
                                    token = %result.token,
                                    buy_tax = result.buy_tax_bps,
                                    sell_tax = result.sell_tax_bps,
                                    dex = pool_match.dex_name,
                                    "Token RELEASED from honeypot list (false positive)"
                                );
                            }

                            check_rows.push(TokenCheckRow {
                                token_address: format!("{}", result.token),
                                is_honeypot: is_real_honeypot,
                                can_buy: result.can_buy,
                                can_sell: result.can_sell,
                                buy_tax_bps: (result.buy_tax_bps.min(i16::MAX as u16)) as i16,
                                sell_tax_bps: (result.sell_tax_bps.min(i16::MAX as u16)) as i16,
                                risk_score: (result.risk_score.min(i16::MAX as u8)) as i16,
                                reason: if is_real_honeypot {
                                    result.reason.clone()
                                } else {
                                    format!("re-scanned via {} — cleared", pool_match.dex_name)
                                },
                            });
                        }
                    }
                    Ok(Err(e)) => {
                        debug!(error = %e, "Re-scan batch failed (non-fatal)");
                    }
                    Err(e) => {
                        debug!(error = %e, "Re-scan task panicked");
                    }
                }
            }

            // Save to PG in batches of 200
            if check_rows.len() >= 200 {
                if let Err(e) = self.pg.save_token_checks(&check_rows).await {
                    error!(error = %e, "Failed to save re-scan results to PostgreSQL");
                }
                check_rows.clear();
            }

            // Log progress
            if rescanned > 0 && rescanned % 500 == 0 {
                info!(
                    rescanned = rescanned,
                    released = released,
                    remaining = matches.len() as u32 - rescanned,
                    "Re-scan progress"
                );
            }
        }

        // Save remaining
        if !check_rows.is_empty() {
            if let Err(e) = self.pg.save_token_checks(&check_rows).await {
                error!(error = %e, "Failed to save re-scan results to PostgreSQL");
            }
        }

        // Reactivate pools whose honeypot tokens were released (false positives)
        if !released_tokens.is_empty() {
            let mut p = pools.write();
            let mut reactivated = 0u32;
            for pool in p.iter_mut() {
                if !pool.active {
                    let t0_released = released_tokens.contains(&pool.token0);
                    let t1_released = released_tokens.contains(&pool.token1);
                    if t0_released || t1_released {
                        // Reactivate — if the other token is still honeypot,
                        // the evaluation pipeline will filter it out anyway.
                        pool.active = true;
                        reactivated += 1;
                    }
                }
            }
            if reactivated > 0 {
                info!(
                    reactivated = reactivated,
                    released = released_tokens.len(),
                    "Re-scan: pools reactivated after false-positive clearing"
                );
            }
        }

        Ok((rescanned, released))
    }

    /// For each honeypot token, find the best pool with a base token.
    /// Returns matches with correct router/poolType/fee.
    fn find_pool_matches(
        &self,
        honeypot_tokens: &HashSet<Address>,
        pools: &[PoolInfo],
    ) -> Vec<TokenPoolMatch> {
        let bases = base_token_set();
        let routers = avalanche_routers();
        let router_map: HashMap<&str, &DexRouter> = routers.iter().map(|r| (r.name, r)).collect();

        let mut matches: Vec<TokenPoolMatch> = Vec::new();
        let mut seen: HashSet<Address> = HashSet::new();

        // For each pool (including deactivated — they were deactivated BECAUSE of honeypot),
        // if one side is honeypot and other is base → match
        for pool in pools {
            let (target, base) =
                if honeypot_tokens.contains(&pool.token0) && bases.contains(&pool.token1) {
                    (pool.token0, pool.token1)
                } else if honeypot_tokens.contains(&pool.token1) && bases.contains(&pool.token0) {
                    (pool.token1, pool.token0)
                } else {
                    continue;
                };

            // Skip if already matched this token (take first/best pool)
            if !seen.insert(target) {
                continue;
            }

            // Map pool_type to HoneypotChecker pool_type (0=V2, 1=V3, 2=LB)
            let checker_pool_type = match pool.pool_type {
                PoolType::UniswapV2 | PoolType::Solidly => 0,
                PoolType::UniswapV3 | PoolType::Algebra => 1,
                PoolType::TraderJoeLB => 2,
                _ => 0,
            };

            // Find router for this DEX
            let router = match router_map.get(pool.dex_name.as_str()) {
                Some(r) => r.router,
                None => {
                    // Fallback: use generic V2 router for unknown DEX
                    if checker_pool_type == 0 {
                        Address::from_str("0x60aE616a2155Ee3d9A68541Ba4544862310933d4").unwrap()
                    } else {
                        continue; // Can't match without router
                    }
                }
            };

            matches.push(TokenPoolMatch {
                token: target,
                base_token: base,
                router,
                pool_type: checker_pool_type,
                fee: pool.fee,
                dex_name: pool.dex_name.clone(),
            });
        }

        matches
    }
}

/// Execute a batch of re-scan checks via HoneypotChecker contract.
async fn rescan_batch(
    client: &EvmClient,
    checker_addr: Address,
    wavax: Address,
    batch: &[TokenPoolMatch],
) -> Result<Vec<(TokenScanResult, TokenPoolMatch)>> {
    if batch.is_empty() {
        return Ok(vec![]);
    }

    // Build batch request with correct router/base/fee per token
    let requests: Vec<TokenCheckRequest> = batch
        .iter()
        .map(|m| TokenCheckRequest {
            token: m.token,
            baseToken: m.base_token,
            router: m.router,
            poolType: m.pool_type,
            fee: m.fee.try_into().unwrap_or(0u32.try_into().unwrap()),
            testAmount: U256::from(TEST_AMOUNT_WEI),
        })
        .collect();

    let call = HoneypotChecker::batchCheckCall { requests };
    let calldata = Bytes::from(call.abi_encode());

    // Execute with state override (inject WAVAX balance into checker)
    let result = simulate_with_override(client, checker_addr, wavax, calldata).await?;

    // Decode results
    let decoded = HoneypotChecker::batchCheckCall::abi_decode_returns(&result)
        .map_err(|e| eyre::eyre!("Failed to decode batchCheck: {}", e))?;

    let mut scan_results = Vec::with_capacity(batch.len());
    for (i, m) in batch.iter().enumerate() {
        if i >= decoded.len() {
            break;
        }
        let r = &decoded[i];

        // Use Go's threshold: 10% (1000 bps) for honeypot, not 1% (100 bps)
        let is_honeypot = r.isHoneypot
            || !r.canBuy
            || !r.canSell
            || r.buyTaxBps >= HONEYPOT_TAX_BPS
            || r.sellTaxBps >= HONEYPOT_TAX_BPS;

        scan_results.push((
            TokenScanResult {
                token: m.token,
                is_honeypot,
                can_buy: r.canBuy,
                can_sell: r.canSell,
                buy_tax_bps: r.buyTaxBps,
                sell_tax_bps: r.sellTaxBps,
                risk_score: r.riskScore,
                reason: r.reason.clone(),
            },
            m.clone(),
        ));
    }

    Ok(scan_results)
}

/// Execute eth_call with state override to inject WAVAX balance.
async fn simulate_with_override(
    client: &EvmClient,
    checker_addr: Address,
    wavax: Address,
    calldata: Bytes,
) -> Result<Bytes> {
    use alloy::providers::{Provider, ProviderBuilder};
    use alloy::rpc::types::TransactionRequest;

    let provider = ProviderBuilder::new().connect_http(client.http_url().parse()?);

    let tx = TransactionRequest::default()
        .to(checker_addr)
        .input(calldata.into())
        .gas_limit(15_000_000);

    let storage_key = super::honeypot::compute_balance_slot(checker_addr, WAVAX_BALANCE_SLOT);
    let balance_value = U256::from(100u64) * U256::from(10u64).pow(U256::from(18u64));

    let state_override = serde_json::json!({
        format!("{}", wavax): {
            "stateDiff": {
                format!("{:#066x}", storage_key): format!("{:#066x}", balance_value)
            }
        }
    });

    let params = serde_json::json!([tx, "latest", state_override]);
    let result: Bytes = provider.raw_request("eth_call".into(), params).await?;
    Ok(result)
}
