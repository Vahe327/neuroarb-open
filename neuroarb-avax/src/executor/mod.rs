use alloy::primitives::{Address, Bytes, U256};
use alloy::sol;
use alloy::sol_types::SolCall;
use eyre::Result;
use parking_lot::RwLock;
use rust_decimal::Decimal;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use tokio::sync::mpsc;
use tracing::{debug, error, info, warn};

use crate::chain::client::EvmClient;
use crate::chain::constants::gas_limit_for_hops;
use crate::config::AppConfig;
use crate::graph::evaluator::{get_base_token_price, wei_to_usd};
use crate::types::*;

// Contract ABI via alloy sol! macro
sol! {
    #[derive(Debug)]
    struct ArbParams {
        address flashToken;
        uint256 flashAmount;
        SwapStep[] steps;
        uint256 minProfit;
        uint256 deadline;
        uint8 flashSource;
    }

    #[derive(Debug)]
    struct SwapStep {
        uint256 poolIndex;
        bool zeroForOne;
        uint256 amountOutMin;
    }

    #[derive(Debug)]
    struct ContractPoolInfo {
        address pool;
        uint8 poolType;
        address token0;
        address token1;
        uint8 decimals0;
        uint8 decimals1;
        uint24 fee;
        bool active;
    }

    #[derive(Debug)]
    struct ContractReserveData {
        uint256 poolIndex;
        bool success;
        uint112 reserve0;
        uint112 reserve1;
        uint160 sqrtPriceX96;
        int24 tick;
        uint128 liq;
        uint16 dynamicFee;
        uint256 reserveX;
        uint256 reserveY;
        uint256 activeId;
        uint16 binStep;
    }

    #[sol(rpc)]
    contract FlashBot {
        function executeWithoutCheck(ArbParams calldata params) external returns (uint256 profit);
        function simulateRoute(SwapStep[] calldata steps, uint256 startAmount) external view returns (uint256 amountOut);
        function getPoolCount() external view returns (uint256);
        function getPoolBatch(uint256[] calldata indices) external view returns (ContractPoolInfo[] memory infos);
        function scanReserves(uint256[] calldata indices) external view returns (ContractReserveData[] memory results);
    }
}

/// ERC20 balanceOf selector for checking flash loan source balances.
const BALANCE_OF_SELECTOR: [u8; 4] = [0x70, 0xa0, 0x82, 0x31];

/// The transaction executor: simulates and sends profitable arb txs.
pub struct Executor {
    client: Arc<EvmClient>,
    config: AppConfig,
    opp_rx: mpsc::Receiver<Opportunity>,
    eval_tx: mpsc::Sender<OnchainEvalEvent>,
    result_tx: mpsc::Sender<ExecutionResult>,
    pub total_executed: Arc<AtomicU64>,
    pub total_reverted: Arc<AtomicU64>,
    pub total_success: Arc<AtomicU64>,
    pub total_profit_usd: Arc<RwLock<Decimal>>,
    avax_price: Arc<RwLock<Decimal>>,
    // Shared token blacklist (also used by Detector to skip blacklisted routes early)
    token_blacklist: Arc<TokenBlacklist>,
    // Pool registry reference for extracting tokens from routes
    pools: Arc<RwLock<Vec<PoolInfo>>>,
    // Dedup: track recently submitted routes to avoid spamming same arb
    recent_routes: std::collections::HashMap<String, std::time::Instant>,
    // Consecutive revert counter: pause execution after N reverts in a row
    consecutive_reverts: Arc<AtomicU64>,
}

/// Execution result for broadcasting to WebSocket clients.
#[derive(Debug, Clone, serde::Serialize)]
pub struct ExecutionResult {
    pub id: String,
    pub opportunity_id: String,
    pub status: String,
    pub error: String,
    pub tx_hash: String,
    pub block_number: u64,
    pub chain: String,
    pub actual_profit_usd: String,
    pub expected_profit_usd: String,
    pub gas_cost_usd: String,
    pub gas_used: u64,
    pub execution_time_ms: i64,
    pub flash_loan_source: String,
    pub route: String,
    pub legs: Vec<LegResult>,
    pub submitted_at: String,
    pub confirmed_at: String,
}

#[derive(Debug, Clone, serde::Serialize)]
pub struct LegResult {
    pub index: u32,
    pub dex: String,
    pub pool: String,
    pub token_in: String,
    pub token_out: String,
    pub status: String,
}

impl Executor {
    pub fn new(
        client: Arc<EvmClient>,
        config: AppConfig,
        opp_rx: mpsc::Receiver<Opportunity>,
        eval_tx: mpsc::Sender<OnchainEvalEvent>,
        result_tx: mpsc::Sender<ExecutionResult>,
        avax_price: Arc<RwLock<Decimal>>,
        pools: Arc<RwLock<Vec<PoolInfo>>>,
        token_blacklist: Arc<TokenBlacklist>,
    ) -> Self {
        Self {
            client,
            config,
            opp_rx,
            eval_tx,
            result_tx,
            total_executed: Arc::new(AtomicU64::new(0)),
            total_reverted: Arc::new(AtomicU64::new(0)),
            total_success: Arc::new(AtomicU64::new(0)),
            total_profit_usd: Arc::new(RwLock::new(Decimal::ZERO)),
            avax_price,
            token_blacklist,
            pools,
            recent_routes: std::collections::HashMap::new(),
            consecutive_reverts: Arc::new(AtomicU64::new(0)),
        }
    }

    /// Main executor loop: receives opportunities, simulates, executes.
    pub async fn run(&mut self) -> Result<()> {
        info!("Executor started, waiting for opportunities...");

        while let Some(mut opp) = self.opp_rx.recv().await {
            let start = std::time::Instant::now();

            // 0a. Pause after consecutive reverts (gas protection)
            let reverts = self.consecutive_reverts.load(Ordering::Relaxed);
            if reverts >= 5 {
                warn!(
                    consecutive_reverts = reverts,
                    "Too many consecutive reverts, pausing executor for 30s"
                );
                tokio::time::sleep(std::time::Duration::from_secs(30)).await;
                self.consecutive_reverts.store(0, Ordering::Relaxed);
                // Drain queued opportunities during pause
                while self.opp_rx.try_recv().is_ok() {}
                continue;
            }

            // 0b. Dedup: skip if same route was submitted in last 10 seconds
            let route_key = opp.route_label.clone();
            let now = std::time::Instant::now();
            // Clean old entries (> 30s)
            self.recent_routes
                .retain(|_, t| now.duration_since(*t).as_secs() < 30);
            if let Some(last_time) = self.recent_routes.get(&route_key) {
                if now.duration_since(*last_time).as_secs() < 10 {
                    debug!(
                        route = opp.route_label,
                        "Skipping duplicate route (cooldown)"
                    );
                    continue;
                }
            }

            // 0c. Check token blacklist first (skip honeypot/tax tokens)
            if let Some(bad_token) = self.has_blacklisted_token(&opp) {
                debug!(
                    route = opp.route_label,
                    token = %bad_token,
                    "Skipping — contains blacklisted token"
                );
                self.send_eval_event(&opp, "blacklisted_token", &format!("{}", bad_token));
                continue;
            }

            info!(
                route = opp.route_label,
                profit_usd = %opp.profit_usd,
                net_usd = %opp.net_profit_usd,
                steps = opp.steps.len(),
                "Executor received opportunity"
            );

            // 1. Determine flash source
            if let Err(e) = self.select_flash_source(&mut opp).await {
                warn!(route = opp.route_label, error = %e, "Flash source selection failed");
                self.send_eval_event(&opp, "sim_fail", "flash_source_fail");
                continue;
            }

            // 2. Preflight simulation (eth_call — free)
            match self.simulate(&opp).await {
                Ok(sim_profit) => {
                    if sim_profit.is_zero() {
                        info!(route = opp.route_label, graph_profit = %opp.profit_usd, "Simulation returned zero profit");
                        self.send_eval_event(&opp, "sim_fail", "no_profit");
                        continue;
                    }

                    // 3. Check sim profit vs gas
                    let avax_price = *self.avax_price.read();
                    let gas_limit = gas_limit_for_hops(opp.steps.len());
                    let gas_cost_wei = U256::from(gas_limit) * self.client.last_base_fee();
                    let gas_cost_usd = wei_to_usd(gas_cost_wei, 18, avax_price); // gas is always in AVAX (18 decimals)

                    // Determine flash token decimals and USD price (not always 18 / AVAX!)
                    let (flash_decimals, flash_token_price) = self.get_flash_token_info(&opp);
                    let sim_profit_usd = wei_to_usd(sim_profit, flash_decimals, flash_token_price);
                    let net = sim_profit_usd - gas_cost_usd;

                    info!(
                        route = opp.route_label,
                        graph_profit = %opp.profit_usd,
                        sim_profit_usd = %sim_profit_usd,
                        gas_cost_usd = %gas_cost_usd,
                        net = %net,
                        "Simulation result"
                    );

                    // Send sim_pass eval event with actual sim results
                    let _ = self.eval_tx.try_send(OnchainEvalEvent {
                        time: chrono::Utc::now().to_rfc3339(),
                        chain: "avalanche".into(),
                        route: opp.route_label.clone(),
                        route_addresses: String::new(),
                        status: "sim_pass".into(),
                        reason: String::new(),
                        block_num: opp.block_number,
                        graph_profit_usd: opp.profit_usd.to_string(),
                        sim_profit_usd: sim_profit_usd.to_string(),
                        gas_cost_usd: gas_cost_usd.to_string(),
                        net_profit_usd: net.to_string(),
                        min_profit_usd: self.config.executor.min_profit_usd.to_string(),
                        flash_source: format!("{:?}", opp.flash_source),
                        flash_token: format!("{}", opp.flash_token),
                        flash_amount_usd: String::new(),
                        pipeline: "block_scan".into(),
                        sim_duration_ms: start.elapsed().as_millis() as i64,
                    });

                    if net < self.config.executor.min_profit_usd {
                        info!(
                            route = opp.route_label,
                            net = %net,
                            min = %self.config.executor.min_profit_usd,
                            "Below min profit after simulation"
                        );
                        self.send_eval_event(&opp, "sim_fail", "below_min_profit");
                        continue;
                    }

                    // LB pool verification: call getSwapOut() on each LB pool for exact quote.
                    // This catches "Joe: K" invariant failures BEFORE sending the transaction.
                    match self.verify_lb_pools(&opp, sim_profit).await {
                        Ok(lb_profit) if lb_profit.is_zero() => {
                            info!(
                                route = opp.route_label,
                                "LB verification: zero profit, skipping"
                            );
                            self.send_eval_event(&opp, "sim_fail", "lb_verify_zero");
                            continue;
                        }
                        Ok(lb_profit)
                            if lb_profit < sim_profit * U256::from(50u64) / U256::from(100u64) =>
                        {
                            // LB on-chain profit is less than 50% of simulation — likely stale reserves
                            info!(
                                route = opp.route_label,
                                sim_profit_wei = %sim_profit,
                                lb_profit_wei = %lb_profit,
                                "LB verification: profit too different from simulation"
                            );
                            self.send_eval_event(&opp, "sim_fail", "lb_verify_diverged");
                            continue;
                        }
                        Ok(_) => {
                            // LB verification passed
                        }
                        Err(e) => {
                            debug!(route = opp.route_label, error = %e, "LB verification error, proceeding with sim result");
                            // Proceed with simulateRoute() result on error (graceful degradation)
                        }
                    }

                    // Phantom check
                    if net > self.config.executor.phantom_profit_cap_usd {
                        warn!(
                            route = opp.route_label,
                            net = %net,
                            "Phantom profit detected, skipping"
                        );
                        self.send_eval_event(&opp, "phantom", "phantom_profit");
                        continue;
                    }

                    // 4. Skip actual send if no signer (dry-run mode)
                    if !self.client.has_signer() {
                        info!(
                            route = opp.route_label,
                            sim_profit_usd = %sim_profit_usd,
                            net_usd = %net,
                            "DRY-RUN: Would send transaction"
                        );
                        self.send_eval_event(&opp, "dry_run", "");
                        continue;
                    }

                    // 5. Update min_profit from simulation (tighter slippage protection)
                    // Use 90% of simulated profit as floor — leaves 10% headroom for
                    // block-to-block price movement while protecting against MEV sandwich
                    let sim_min_profit = sim_profit * U256::from(90u64) / U256::from(100u64);
                    if sim_min_profit > opp.min_profit {
                        opp.min_profit = sim_min_profit;
                    }

                    info!(
                        route = opp.route_label,
                        sim_profit_usd = %sim_profit_usd,
                        net_usd = %net,
                        elapsed_ms = start.elapsed().as_millis(),
                        "Sending transaction..."
                    );
                    self.send_eval_event(&opp, "tx_sent", "");

                    // Mark route as recently submitted (dedup cooldown)
                    self.recent_routes
                        .insert(route_key.clone(), std::time::Instant::now());

                    match self.send_tx(&opp).await {
                        Ok(tx_hash) => {
                            self.total_executed.fetch_add(1, Ordering::Relaxed);

                            let elapsed_ms = start.elapsed().as_millis() as i64;
                            info!(
                                route = opp.route_label,
                                tx = %tx_hash,
                                expected_profit_usd = %net,
                                elapsed_ms = elapsed_ms,
                                "Transaction submitted (awaiting confirmation)"
                            );

                            // Publish initial "submitted" result
                            let exec_id = uuid::Uuid::new_v4().to_string();
                            let result = ExecutionResult {
                                id: exec_id.clone(),
                                opportunity_id: opp.id.clone(),
                                status: "submitted".into(),
                                error: String::new(),
                                tx_hash: format!("{}", tx_hash),
                                block_number: opp.block_number,
                                chain: "avalanche".into(),
                                actual_profit_usd: net.to_string(),
                                expected_profit_usd: opp.profit_usd.to_string(),
                                gas_cost_usd: gas_cost_usd.to_string(),
                                gas_used: gas_limit,
                                execution_time_ms: elapsed_ms,
                                flash_loan_source: format!("{:?}", opp.flash_source),
                                route: opp.route_label.clone(),
                                legs: opp
                                    .steps
                                    .iter()
                                    .enumerate()
                                    .map(|(i, s)| LegResult {
                                        index: i as u32,
                                        dex: String::new(),
                                        pool: format!("pool_{}", s.pool_index),
                                        token_in: String::new(),
                                        token_out: String::new(),
                                        status: "submitted".into(),
                                    })
                                    .collect(),
                                submitted_at: chrono::Utc::now().to_rfc3339(),
                                confirmed_at: String::new(),
                            };
                            let _ = self.result_tx.try_send(result);

                            // Spawn receipt polling in background (non-blocking)
                            let receipt_client = Arc::clone(&self.client);
                            let receipt_result_tx = self.result_tx.clone();
                            let total_success = Arc::clone(&self.total_success);
                            let total_reverted = Arc::clone(&self.total_reverted);
                            let total_profit = Arc::clone(&self.total_profit_usd);
                            let consec_reverts = Arc::clone(&self.consecutive_reverts);
                            let expected_net = net;
                            let route_label = opp.route_label.clone();
                            let opp_id = opp.id.clone();
                            tokio::spawn(async move {
                                use alloy::providers::Provider;
                                let provider = receipt_client.http_provider();
                                let tx_hash_fixed = tx_hash;

                                // Poll for receipt up to 30 seconds (15 attempts, 2s interval).
                                // Check FIRST, then sleep — avoids missing fast receipts on Avalanche's 2s blocks.
                                for attempt in 0..15u32 {
                                    match provider.get_transaction_receipt(tx_hash_fixed).await {
                                        Ok(Some(receipt)) => {
                                            let success = receipt.status();
                                            let gas_used_actual = receipt.gas_used;
                                            if success {
                                                total_success.fetch_add(1, Ordering::Relaxed);
                                                consec_reverts.store(0, Ordering::Relaxed);
                                                {
                                                    let mut tp = total_profit.write();
                                                    *tp += expected_net;
                                                }
                                                info!(
                                                    route = route_label,
                                                    tx = %tx_hash_fixed,
                                                    gas_used = gas_used_actual,
                                                    profit_usd = %expected_net,
                                                    "Transaction CONFIRMED ✓"
                                                );
                                            } else {
                                                total_reverted.fetch_add(1, Ordering::Relaxed);
                                                consec_reverts.fetch_add(1, Ordering::Relaxed);
                                                warn!(
                                                    route = route_label,
                                                    tx = %tx_hash_fixed,
                                                    gas_used = gas_used_actual,
                                                    "Transaction REVERTED on-chain"
                                                );
                                            }

                                            let confirmed_result = ExecutionResult {
                                                id: exec_id,
                                                opportunity_id: opp_id,
                                                status: if success {
                                                    "confirmed".into()
                                                } else {
                                                    "reverted".into()
                                                },
                                                error: String::new(),
                                                tx_hash: format!("{}", tx_hash_fixed),
                                                block_number: receipt.block_number.unwrap_or(0),
                                                chain: "avalanche".into(),
                                                actual_profit_usd: if success {
                                                    expected_net.to_string()
                                                } else {
                                                    "0".into()
                                                },
                                                expected_profit_usd: expected_net.to_string(),
                                                gas_cost_usd: String::new(),
                                                gas_used: (gas_used_actual as u128)
                                                    .min(u64::MAX as u128)
                                                    as u64,
                                                execution_time_ms: 0,
                                                flash_loan_source: String::new(),
                                                route: route_label.clone(),
                                                legs: vec![],
                                                submitted_at: String::new(),
                                                confirmed_at: chrono::Utc::now().to_rfc3339(),
                                            };
                                            let _ = receipt_result_tx.try_send(confirmed_result);
                                            return;
                                        }
                                        Ok(None) => {
                                            // Not yet mined — sleep before next attempt
                                            if attempt == 14 {
                                                warn!(
                                                    route = route_label,
                                                    tx = %tx_hash_fixed,
                                                    "Receipt not found after 30s — tx may be stuck"
                                                );
                                            } else {
                                                tokio::time::sleep(
                                                    tokio::time::Duration::from_secs(2),
                                                )
                                                .await;
                                            }
                                        }
                                        Err(e) => {
                                            debug!(
                                                attempt = attempt,
                                                error = %e,
                                                "Receipt poll failed"
                                            );
                                            tokio::time::sleep(tokio::time::Duration::from_secs(2))
                                                .await;
                                        }
                                    }
                                }

                                // Timeout: receipt not found after 30 seconds
                                warn!(
                                    route = route_label,
                                    tx = %tx_hash_fixed,
                                    "Receipt timeout after 30s — marking as unknown"
                                );
                                let timeout_result = ExecutionResult {
                                    id: exec_id,
                                    opportunity_id: opp_id,
                                    status: "timeout".into(),
                                    error: "Receipt not found after 30s".into(),
                                    tx_hash: format!("{}", tx_hash_fixed),
                                    block_number: 0,
                                    chain: "avalanche".into(),
                                    actual_profit_usd: "0".into(),
                                    expected_profit_usd: expected_net.to_string(),
                                    gas_cost_usd: String::new(),
                                    gas_used: 0,
                                    execution_time_ms: 0,
                                    flash_loan_source: String::new(),
                                    route: route_label,
                                    legs: vec![],
                                    submitted_at: String::new(),
                                    confirmed_at: String::new(),
                                };
                                let _ = receipt_result_tx.try_send(timeout_result);
                            });
                        }
                        Err(e) => {
                            self.total_executed.fetch_add(1, Ordering::Relaxed);
                            self.total_reverted.fetch_add(1, Ordering::Relaxed);
                            error!(
                                route = opp.route_label,
                                error = %e,
                                "Transaction failed"
                            );
                            self.send_eval_event(&opp, "exec_revert", &e.to_string());

                            // Resync nonce on failure
                            if let Err(ne) = self.client.resync_nonce().await {
                                error!(error = %ne, "Nonce resync failed");
                            }
                        }
                    }
                }
                Err(e) => {
                    let err_str = e.to_string();
                    warn!(
                        route = opp.route_label,
                        error = %err_str,
                        "Simulation failed"
                    );
                    self.send_eval_event(&opp, "sim_fail", &err_str);

                    // Blacklist non-safe tokens from this route (honeypot/tax detection)
                    self.blacklist_route_tokens(&opp, &err_str);
                }
            }
        }

        Ok(())
    }

    /// Select the best flash loan source for an opportunity.
    /// Priority: Balancer (0% fee) → Aave V3 (0.05% fee)
    async fn select_flash_source(&self, opp: &mut Opportunity) -> Result<()> {
        let balancer_vault = self.config.balancer_vault()?;

        // Check Balancer vault balance for the flash token
        let balance = self
            .check_token_balance(opp.flash_token, balancer_vault)
            .await;

        if balance >= opp.flash_amount {
            opp.flash_source = FlashSource::Balancer;
            opp.flash_fee_bps = 0;
            opp.flash_pool = Some(balancer_vault);
            debug!(
                token = %opp.flash_token,
                balance = %balance,
                needed = %opp.flash_amount,
                "Using Balancer vault (0% fee)"
            );
            return Ok(());
        }

        // Fallback: Aave V3 (0.05% fee = 5 bps)
        let aave_pool = self.config.aave_pool()?;

        // Verify Aave V3 actually has sufficient liquidity for the flash token
        let aave_balance = self.check_token_balance(opp.flash_token, aave_pool).await;
        if aave_balance < opp.flash_amount {
            return Err(eyre::eyre!(
                "Neither Balancer nor Aave V3 has sufficient {} balance (need {}, Balancer has {}, Aave has {})",
                opp.flash_token, opp.flash_amount, balance, aave_balance
            ));
        }

        opp.flash_source = FlashSource::AaveV3;
        opp.flash_fee_bps = 5;
        opp.flash_pool = Some(aave_pool);

        // Reduce minProfit to account for flash fee (fee is already included in
        // contract's amountOwed = flashAmount + fee). The contract checks:
        //   finalAmount >= amountOwed + minProfit
        // So we SUBTRACT the fee from minProfit to keep the effective threshold
        // the same.
        let flash_fee = opp.flash_amount * U256::from(5u64) / U256::from(10_000u64);

        // Reject if flash fee exceeds expected profit — executing would be unprofitable
        if flash_fee > opp.expected_profit {
            return Err(eyre::eyre!(
                "Aave flash fee ({}) exceeds expected profit ({}), rejecting",
                flash_fee,
                opp.expected_profit
            ));
        }

        opp.min_profit = opp.min_profit.saturating_sub(flash_fee);
        opp.expected_profit = opp.expected_profit.saturating_sub(flash_fee);

        debug!(
            token = %opp.flash_token,
            balancer_balance = %balance,
            needed = %opp.flash_amount,
            flash_fee = %flash_fee,
            "Balancer insufficient, using Aave V3 (0.05% fee)"
        );

        Ok(())
    }

    /// Check ERC20 token balance at a given address.
    async fn check_token_balance(&self, token: Address, holder: Address) -> U256 {
        // Encode balanceOf(holder)
        let mut calldata = Vec::with_capacity(36);
        calldata.extend_from_slice(&BALANCE_OF_SELECTOR);
        calldata.extend_from_slice(&[0u8; 12]); // left-pad address to 32 bytes
        calldata.extend_from_slice(holder.as_slice());

        match self
            .client
            .simulate_call(token, Bytes::from(calldata))
            .await
        {
            Ok(result) => {
                if result.len() >= 32 {
                    U256::from_be_slice(&result[result.len() - 32..])
                } else {
                    U256::ZERO
                }
            }
            Err(e) => {
                debug!(error = %e, token = %token, "balanceOf failed");
                U256::ZERO
            }
        }
    }

    /// Simulate the arbitrage via eth_call (free, no gas consumed).
    /// Calls simulateRoute() which returns amountOut (the final token amount after all swaps).
    /// Profit = amountOut - flashAmount.
    async fn simulate(&self, opp: &Opportunity) -> Result<U256> {
        let calldata = self.encode_simulate_calldata(opp)?;
        let gas_limit = gas_limit_for_hops(opp.steps.len());

        // Log simulation parameters for debugging
        let step_indices: Vec<String> = opp
            .steps
            .iter()
            .map(|s| {
                format!(
                    "{}:{}",
                    s.pool_index,
                    if s.zero_for_one { "0→1" } else { "1→0" }
                )
            })
            .collect();
        debug!(
            route = opp.route_label,
            flash_token = %opp.flash_token,
            flash_amount = %opp.flash_amount,
            flash_source = opp.flash_source as u8,
            steps = %step_indices.join(", "),
            gas_limit = gas_limit,
            calldata_len = calldata.len(),
            contract = %self.client.contract_addr,
            "Simulating route on-chain"
        );

        let result = self
            .client
            .simulate_call_with_gas(self.client.contract_addr, calldata, gas_limit)
            .await?;

        // Decode returned uint256 amountOut (first 32 bytes)
        if result.len() >= 32 {
            let amount_out = U256::from_be_slice(&result[..32]);
            // Profit = amountOut - flashAmount (before flash fee deduction)
            let profit = amount_out.saturating_sub(opp.flash_amount);
            Ok(profit)
        } else {
            warn!(
                result_len = result.len(),
                route = opp.route_label,
                flash_token = %opp.flash_token,
                flash_amount = %opp.flash_amount,
                flash_source = opp.flash_source as u8,
                steps = %step_indices.join(", "),
                "Simulation returned short result (likely revert)"
            );
            Ok(U256::ZERO)
        }
    }

    /// Call getSwapOut() directly on a TraderJoe LB pool for exact output quote.
    /// Selector: 0xe77366f8 = getSwapOut(uint128,bool)
    /// Returns: (uint128 amountInLeft, uint128 amountOut, uint128 fee)
    async fn lb_get_swap_out(
        &self,
        pool_addr: Address,
        amount_in: U256,
        swap_for_y: bool,
    ) -> Result<U256> {
        let mut calldata = Vec::with_capacity(68);
        // Selector
        calldata.extend_from_slice(&[0xe7, 0x73, 0x66, 0xf8]);
        // uint128 amountIn — ABI encoded as 32 bytes (left-padded)
        let amount_bytes = amount_in.to_be_bytes::<32>();
        calldata.extend_from_slice(&amount_bytes);
        // bool swapForY — ABI encoded as 32 bytes
        let mut swap_bytes = [0u8; 32];
        if swap_for_y {
            swap_bytes[31] = 1;
        }
        calldata.extend_from_slice(&swap_bytes);

        let result = self
            .client
            .simulate_call(pool_addr, Bytes::from(calldata))
            .await?;

        // Decode: [0..32] = amountInLeft, [32..64] = amountOut, [64..96] = fee
        if result.len() < 96 {
            return Err(eyre::eyre!(
                "getSwapOut: short response ({} bytes)",
                result.len()
            ));
        }

        let amount_out = U256::from_be_slice(&result[32..64]);
        Ok(amount_out)
    }

    /// Verify LB pools in the route via on-chain getSwapOut() calls.
    /// For routes containing TraderJoe LB pools, calls getSwapOut() on each LB pool
    /// to verify the output matches simulation. This catches "Joe: K" invariant
    /// failures and stale reserve data BEFORE sending the actual transaction.
    /// Returns sim_profit unchanged if no LB pools, or U256::ZERO if LB check fails.
    async fn verify_lb_pools(&self, opp: &Opportunity, sim_profit: U256) -> Result<U256> {
        // Collect LB pool info under the lock, then drop the lock before any async calls.
        let lb_pools: Vec<(Address, u64, bool)> = {
            let pools = self.pools.read();
            let pool_map: std::collections::HashMap<u64, &PoolInfo> =
                pools.iter().map(|p| (p.index, p)).collect();

            opp.steps
                .iter()
                .filter_map(|step| {
                    let pool = pool_map.get(&step.pool_index)?;
                    if pool.pool_type == PoolType::TraderJoeLB {
                        Some((pool.pool, step.pool_index, step.zero_for_one))
                    } else {
                        None
                    }
                })
                .collect()
        }; // RwLockGuard dropped here

        if lb_pools.is_empty() {
            return Ok(sim_profit); // No LB pools in route
        }

        // Check each LB pool individually with a getSwapOut() call.
        let test_amount = opp.flash_amount;

        for (pool_addr, pool_idx, zero_for_one) in &lb_pools {
            match self
                .lb_get_swap_out(*pool_addr, test_amount, *zero_for_one)
                .await
            {
                Ok(lb_out) if !lb_out.is_zero() => {
                    debug!(
                        pool = %pool_addr,
                        pool_idx = pool_idx,
                        amount_in = %test_amount,
                        amount_out = %lb_out,
                        "LB on-chain verification passed"
                    );
                }
                Ok(_) => {
                    debug!(pool = %pool_addr, "LB getSwapOut returned zero — pool inactive or depleted");
                    return Ok(U256::ZERO);
                }
                Err(e) => {
                    debug!(pool = %pool_addr, error = %e, "LB getSwapOut call failed");
                    return Ok(U256::ZERO);
                }
            }
        }

        Ok(sim_profit)
    }

    /// Send the actual transaction on-chain via EIP-1559.
    async fn send_tx(&self, opp: &Opportunity) -> Result<alloy::primitives::FixedBytes<32>> {
        let calldata = self.encode_execute_calldata(opp)?;
        let gas_limit = gas_limit_for_hops(opp.steps.len());

        self.client
            .send_eip1559_tx(
                self.client.contract_addr,
                calldata,
                gas_limit,
                U256::ZERO, // no value needed for flash loan arb
            )
            .await
    }

    /// Encode ABI calldata for simulation using simulateRoute (view function).
    /// This is the correct function for preflight — it returns amountOut without
    /// requiring flash loan callbacks to execute.
    fn encode_simulate_calldata(&self, opp: &Opportunity) -> Result<Bytes> {
        let steps: Vec<SwapStep> = opp
            .steps
            .iter()
            .map(|s| SwapStep {
                poolIndex: U256::from(s.pool_index),
                zeroForOne: s.zero_for_one,
                amountOutMin: U256::ZERO,
            })
            .collect();

        // simulateRoute(SwapStep[] steps, uint256 startAmount) — NOT ArbParams!
        let call = FlashBot::simulateRouteCall {
            steps,
            startAmount: opp.flash_amount,
        };
        Ok(Bytes::from(call.abi_encode()))
    }

    /// Encode ABI calldata for executeWithoutCheck.
    fn encode_execute_calldata(&self, opp: &Opportunity) -> Result<Bytes> {
        let steps: Vec<SwapStep> = opp
            .steps
            .iter()
            .map(|s| SwapStep {
                poolIndex: U256::from(s.pool_index),
                zeroForOne: s.zero_for_one,
                amountOutMin: s.amount_out_min,
            })
            .collect();

        let params = ArbParams {
            flashToken: opp.flash_token,
            flashAmount: opp.flash_amount,
            steps,
            minProfit: opp.min_profit,
            deadline: U256::from(chrono::Utc::now().timestamp() as u64 + 60),
            flashSource: opp.flash_source as u8,
        };

        let call = FlashBot::executeWithoutCheckCall { params };
        Ok(Bytes::from(call.abi_encode()))
    }

    /// Encode calldata for getPoolCount.
    pub fn encode_get_pool_count() -> Bytes {
        let call = FlashBot::getPoolCountCall {};
        Bytes::from(call.abi_encode())
    }

    /// Encode calldata for getPoolBatch(uint256[] indices).
    pub fn encode_get_pool_batch(indices: &[u64]) -> Bytes {
        let idx: Vec<U256> = indices.iter().map(|&i| U256::from(i)).collect();
        let call = FlashBot::getPoolBatchCall { indices: idx };
        Bytes::from(call.abi_encode())
    }

    /// Encode calldata for scanReserves(uint256[] indices).
    pub fn encode_scan_reserves(pool_indices: &[u64]) -> Bytes {
        let indices: Vec<U256> = pool_indices.iter().map(|&i| U256::from(i)).collect();
        let call = FlashBot::scanReservesCall { indices };
        Bytes::from(call.abi_encode())
    }

    fn send_eval_event(&self, opp: &Opportunity, status: &str, reason: &str) {
        let _ = self.eval_tx.try_send(OnchainEvalEvent {
            time: chrono::Utc::now().to_rfc3339(),
            chain: "avalanche".into(),
            route: opp.route_label.clone(),
            route_addresses: String::new(),
            status: status.into(),
            reason: reason.into(),
            block_num: opp.block_number,
            graph_profit_usd: opp.profit_usd.to_string(),
            sim_profit_usd: String::new(),
            gas_cost_usd: opp.gas_cost_usd.to_string(),
            net_profit_usd: opp.net_profit_usd.to_string(),
            min_profit_usd: String::new(),
            flash_source: format!("{:?}", opp.flash_source),
            flash_token: format!("{}", opp.flash_token),
            flash_amount_usd: String::new(),
            pipeline: "block_scan".into(),
            sim_duration_ms: 0,
        });
    }

    pub fn stats(&self) -> (u64, u64, u64) {
        (
            self.total_executed.load(Ordering::Relaxed),
            self.total_success.load(Ordering::Relaxed),
            self.total_reverted.load(Ordering::Relaxed),
        )
    }

    /// Check if any token in the opportunity is blacklisted.
    fn has_blacklisted_token(&self, opp: &Opportunity) -> Option<Address> {
        let pools = self.pools.read();
        self.token_blacklist.has_blacklisted_token(opp, &pools)
    }

    /// Blacklist tokens from a failed route (delegates to shared TokenBlacklist).
    fn blacklist_route_tokens(&self, opp: &Opportunity, error_msg: &str) {
        let pools = self.pools.read();
        self.token_blacklist
            .blacklist_route_tokens(opp, error_msg, &pools);
    }

    /// Cleanup expired blacklist entries.
    pub fn cleanup_token_blacklist(&self) {
        self.token_blacklist.cleanup();
    }

    pub fn token_blacklist_count(&self) -> usize {
        self.token_blacklist.count()
    }

    /// Determine the flash token's decimals and USD price from pool info.
    /// The flash token may be USDC (6 decimals, $1), WAVAX (18 decimals, avax_price),
    /// or any other base token. Using hardcoded 18 decimals would miscalculate profit
    /// by 10^12 for 6-decimal tokens like USDC/USDT.
    fn get_flash_token_info(&self, opp: &Opportunity) -> (u8, Decimal) {
        let pools = self.pools.read();
        let avax_price = *self.avax_price.read();

        // Find decimals from the first pool in the route (flash_token is always
        // either token0 or token1 of the first pool)
        let decimals = if let Some(pool) = pools
            .iter()
            .find(|p| !opp.steps.is_empty() && p.index == opp.steps[0].pool_index)
        {
            if pool.token0 == opp.flash_token {
                pool.decimals0
            } else {
                pool.decimals1
            }
        } else {
            18 // fallback for unknown pools
        };

        let price = get_base_token_price(opp.flash_token, avax_price);
        (decimals, price)
    }
}
