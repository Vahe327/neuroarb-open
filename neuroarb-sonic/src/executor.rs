use alloy::primitives::{Address, U256};
use rust_decimal::Decimal;
use std::collections::HashSet;
use std::sync::atomic::Ordering;
use std::sync::Arc;
use std::time::Instant;
use tokio::sync::broadcast;
use tracing::{debug, error, info, warn};

use crate::backrun;
use crate::chain::client::EvmClient;
use crate::chain::simulation::{encode_execute_calldata, simulate_execution, RevertReason};
use crate::config::AppConfig;
use crate::graph::evaluator::{
    gas_limit_for_hops, PriceCache, SonicOpportunity as EvalOpportunity,
};
use crate::receipt::track_receipt;
use crate::state::SharedState;
use crate::storage::{ClickHouseClient, OpportunityRecord, RedisClient, TradeRecord};
use crate::types::{FlashSource, SwapStepParam};

fn flash_source_name(id: u8) -> &'static str {
    match id {
        0 => "BEETS",
        1 => "AaveV3",
        2 => "V3Flash",
        3 => "V2Flash",
        _ => "unknown",
    }
}

//  EXECUTE OPPORTUNITY

/// Execute the best opportunity: pending TX gate, blacklist check, flash source selection,
/// simulation with min_profit=0, then TX send with simProfit/2.
///
/// Full flow (matching Go SonicOnchainExecutor.executeTopOpportunities):
/// 1. Check pending TX gate (one TX at a time)
/// 2. Auto-clear stale pending TX (>60 blocks)
/// 3. Blacklist check (session + permanent + phantom)
/// 4. Phantom profit check
/// 5. Flash source selection (BEETS → V3 → Aave → V2)
/// 6. 2-leg flash inversion if no source found
/// 7. Simulation with min_profit=0 to get actual profit
/// 8. Build TX with min_profit=simProfit/2 (MEV protection)
/// 9. Fire-and-forget TX send
/// 10. Background receipt tracker
pub(crate) async fn execute_opportunity(
    best_opp: &EvalOpportunity,
    block_num: u64,
    cycle_start: &Instant,
    evm_client: &Arc<EvmClient>,
    state: &Arc<SharedState>,
    config: &AppConfig,
    clickhouse: &Arc<ClickHouseClient>,
    redis: &Arc<RedisClient>,
    trade_tx: &broadcast::Sender<String>,
    opp_tx: &broadcast::Sender<String>,
    sim_before_send: bool,
    circuit_breaker_fails: u32,
    circuit_breaker_pause: u64,
    backrun_gas: Option<(u128, u128)>,
    from_mempool: bool,
) {
    let has_pre_resolved =
        best_opp.resolved_flash_source.is_some() && best_opp.validated_sim_profit.is_some();

    // Step 1: No pending TX gate
    // Sonic uses DAG-based async consensus — multiple TXs can be in flight simultaneously.
    // No single-TX restriction. Nonce is managed atomically in EvmClient.

    // Step 1.5: sim_before_send gate
    // Check this BEFORE flash source selection to avoid wasted RPC calls.
    if !sim_before_send {
        warn!("Simulation disabled — skipping execution for safety");
        return;
    }

    // Step 2: Blacklist check
    let has_bl = {
        let pools_guard = state.pool_list.read();
        let map_guard = state.pool_map.read();
        let opp_wrapper = wrap_eval_opp(best_opp, block_num, from_mempool);
        state
            .blacklist
            .has_blacklisted_token(&opp_wrapper, &*pools_guard, &*map_guard, block_num)
    };

    if has_bl.is_some() {
        debug!(
            route = %best_opp.route,
            token = ?has_bl,
            "Skipping opp: blacklisted token"
        );
        return;
    }

    // Step 3: Phantom profit check (RELAXED)
    // With FeeM 90% gas refund, TX cost ≈ $0.00001. Real simulation
    // (executeWithoutCheck eth_call) will catch truly unprofitable routes.
    // We only block OBVIOUS phantoms: profit > $10K cap (LAW G).
    // Track phantom for logging/stats but do NOT block execution.
    // Track phantom for stats/logging (result not used for execution gating —
    // with FeeM 90% gas refund, real simulation is cheap enough to always run)
    state
        .blacklist
        .track_phantom(&best_opp.route, best_opp.profit_usd, block_num);

    // Phantom profit cap: $10,000 (LAW G) — only block absurd profits
    let phantom_cap = config.executor.phantom_profit_cap_usd;
    if best_opp.profit_usd > phantom_cap {
        debug!(
            route = %best_opp.route,
            profit = %best_opp.profit_usd,
            cap = %phantom_cap,
            "Skipping opp: profit exceeds phantom cap"
        );
        return;
    }

    // Early profit check: skip if estimated profit < min_profit_usd.
    // But SKIP this check for pre-resolved opps — they already passed real sim.
    let min_profit_usd = config.executor.min_profit_usd;
    if !has_pre_resolved && best_opp.profit_usd < min_profit_usd {
        info!(
            route = %best_opp.route,
            profit_usd = %best_opp.profit_usd,
            min = %min_profit_usd,
            "EXEC-SKIP: profit below min_profit_usd (pre-sim)"
        );
        return;
    }

    // Log that we passed all pre-checks and are proceeding to flash source + simulation
    info!(
        route = %best_opp.route,
        profit = %best_opp.profit_usd,
        flash_token = %best_opp.flash_token,
        flash_amount = %best_opp.flash_amount,
        "Attempting execution: passed blacklist + phantom + min_profit checks"
    );

    // Step 4+5: Flash source + simulation
    // FAST PATH: If validation loop already resolved flash source and ran
    // executeWithoutCheck, skip both steps entirely (saves ~80-150ms).
    let steps: Vec<(U256, bool, U256)> = best_opp
        .steps
        .iter()
        .map(|s| (s.pool_index, s.zero_for_one, U256::ZERO))
        .collect();

    let deadline = {
        let now = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs();
        U256::from(now + 60)
    };
    let gas_limit = gas_limit_for_hops(steps.len());

    let (
        flash_token,
        flash_amount,
        final_steps,
        flash_source_u8,
        flash_pool,
        flash_fee_bps,
        sim_profit,
        any_sim_success,
    );
    let sim_duration: std::time::Duration;

    if has_pre_resolved {
        // PRE-RESOLVED PATH: skip flash source RPC + executeWithoutCheck sim
        flash_token = best_opp.flash_token;
        flash_amount = best_opp.flash_amount;
        final_steps = steps;
        flash_source_u8 = best_opp.resolved_flash_source.unwrap();
        flash_pool = best_opp.resolved_flash_pool.unwrap_or(Address::ZERO);
        flash_fee_bps = best_opp.resolved_flash_fee_bps.unwrap_or(U256::ZERO);
        sim_profit = best_opp.validated_sim_profit.unwrap();
        any_sim_success = true;

        sim_duration = std::time::Duration::ZERO;

        info!(
            route = %best_opp.route,
            sim_profit = %sim_profit,
            flash_source = flash_source_u8,
            "FAST EXEC: using pre-resolved flash source + sim (skipped ~80ms)"
        );
    } else {
        // SLOW PATH: resolve flash source + run sim from scratch
        let route_pool_addrs: HashSet<Address> = {
            let pools_guard = state.pool_list.read();
            let map_guard = state.pool_map.read();
            best_opp
                .steps
                .iter()
                .filter_map(|s| {
                    let pidx = s.pool_index.to::<u64>();
                    map_guard
                        .get(&pidx)
                        .and_then(|&pos| pools_guard.get(pos))
                        .map(|p| p.pool)
                })
                .collect()
        };

        let pools_snapshot = state.pool_list.read().clone();
        let reserves_snapshot = state.reserves.read().clone();
        let aave_max = state.aave_flash_max.read().clone();

        info!(
            route = %best_opp.route,
            flash_token = %best_opp.flash_token,
            flash_amount = %best_opp.flash_amount,
            route_pools = route_pool_addrs.len(),
            "Determining flash source..."
        );

        let flash_result = crate::flash_source::determine_flash_source(
            evm_client,
            best_opp.flash_token,
            best_opp.flash_amount,
            &route_pool_addrs,
            &pools_snapshot,
            &reserves_snapshot,
            &aave_max,
        )
        .await;

        info!(
            route = %best_opp.route,
            found = flash_result.is_some(),
            source = flash_result.as_ref().map(|s| s.source.name()).unwrap_or("none"),
            "Flash source result"
        );

        // Try 2-leg inversion if no source found
        let resolved = match flash_result {
            Some(src) => (best_opp.flash_token, best_opp.flash_amount, steps, src),
            None => {
                let pool_map_snapshot = state.pool_map.read().clone();
                let price_cache = {
                    let reserves = state.reserves.read();
                    let pools = state.pools.read();
                    let sonic_price = *state.sonic_price_usd.read();
                    PriceCache::build(sonic_price, &*reserves, &*pools)
                };

                match crate::flash_source::try_invert_two_leg_flash(
                    evm_client,
                    best_opp.flash_token,
                    best_opp.flash_amount,
                    &best_opp
                        .steps
                        .iter()
                        .map(|s| (s.pool_index, s.zero_for_one, U256::ZERO))
                        .collect::<Vec<_>>(),
                    &pools_snapshot,
                    &reserves_snapshot,
                    &pool_map_snapshot,
                    &aave_max,
                    price_cache.as_map(),
                )
                .await
                {
                    Some((inv_token, inv_amount, inv_steps, inv_src)) => {
                        info!(
                            route = %best_opp.route,
                            original = %best_opp.flash_token,
                            inverted = %inv_token,
                            source = inv_src.source.name(),
                            "Using inverted 2-leg flash"
                        );
                        (inv_token, inv_amount, inv_steps, inv_src)
                    }
                    None => {
                        info!(
                            route = %best_opp.route,
                            token = %best_opp.flash_token,
                            "No flash source found (including inversion), skipping"
                        );
                        return;
                    }
                }
            }
        };

        flash_token = resolved.0;
        flash_amount = resolved.1;
        final_steps = resolved.2;
        flash_source_u8 = resolved.3.source as u8;
        flash_pool = resolved.3.flash_pool.unwrap_or(Address::ZERO);
        flash_fee_bps = resolved.3.flash_fee_bps;

        info!(
            route = %best_opp.route,
            flash_source = flash_source_u8,
            flash_pool = %flash_pool,
            steps = final_steps.len(),
            "Proceeding to real simulation (executeWithoutCheck eth_call)..."
        );

        // REAL simulation via executeWithoutCheck eth_call
        let sim_start = Instant::now();

        let sim_params_inner = crate::chain::simulation::SimulationParams {
            flash_token,
            flash_amount,
            steps: final_steps.clone(),
            min_profit: U256::ZERO,
            deadline,
            flash_source: flash_source_u8,
            flash_pool,
            flash_fee_bps,
        };

        let sim_result =
            crate::chain::simulation::simulate_execution(evm_client, &sim_params_inner).await;

        sim_duration = sim_start.elapsed();
        state.last_sim_ms.store(
            sim_duration.as_millis() as u64,
            std::sync::atomic::Ordering::Relaxed,
        );

        let (sp, ss) = match &sim_result {
            Ok(r) if r.success && r.profit > U256::from(1000u64) => (r.profit, true),
            Ok(r) => {
                let reason_str = r
                    .revert_reason
                    .as_ref()
                    .map(|rr| format!("{}", rr))
                    .unwrap_or_else(|| format!("profit_dust={}", r.profit));
                info!(
                    route = %best_opp.route,
                    reason = %reason_str,
                    flash_source = flash_source_u8,
                    flash_amount = %flash_amount,
                    sim_profit = %r.profit,
                    sim_ms = sim_duration.as_millis() as u64,
                    "Real sim FAILED (executeWithoutCheck eth_call)"
                );
                (U256::ZERO, false)
            }
            Err(e) => {
                info!(
                    route = %best_opp.route,
                    error = %e,
                    flash_source = flash_source_u8,
                    sim_ms = sim_duration.as_millis() as u64,
                    "Real sim ERROR"
                );
                (U256::ZERO, false)
            }
        };

        sim_profit = sp;
        any_sim_success = ss;
    } // end else (slow path)

    if !any_sim_success {
        let reason_str = "real_sim_revert (executeWithoutCheck eth_call failed)".to_string();

        emit_onchain_eval(
            opp_tx,
            &best_opp.route,
            "sim_fail",
            &reason_str,
            block_num,
            &best_opp.profit_usd.to_string(),
            "0",
            "0",
            "0",
            &flash_source_u8.to_string(),
            &format!("{:?}", flash_token),
            if from_mempool { "mempool" } else { "block" },
            0,
        );

        let opp_wrapper = wrap_eval_opp(best_opp, block_num, from_mempool);
        let pools_guard = state.pool_list.read();
        let map_guard = state.pool_map.read();
        state.blacklist.record_failure(
            &opp_wrapper,
            &reason_str,
            &*pools_guard,
            &*map_guard,
            block_num,
        );

        state
            .route_loss_cooldown
            .insert(best_opp.route.clone(), block_num + 600);

        return;
    }

    // Step 5b: Convert real sim profit to USD and check minimum
    // sim_profit is in flash_token wei. Must convert to USD to filter dust.
    let sim_profit_usd = {
        let sonic_price = *state.sonic_price_usd.read();
        let reserves_snap = state.reserves.read();
        let pools_snap = state.pools.read();
        let pc = PriceCache::build(sonic_price, &*reserves_snap, &*pools_snap);
        let token_price = pc.get(&flash_token).unwrap_or(sonic_price);

        // sim_profit is in wei of flash_token. Use actual token decimals for conversion.
        let flash_decimals_for_profit: u8 = {
            let pools = state.pools.read();
            let mut dec = 18u8;
            for pool in pools.values() {
                if pool.token0 == flash_token {
                    dec = pool.decimals0;
                    break;
                }
                if pool.token1 == flash_token {
                    dec = pool.decimals1;
                    break;
                }
            }
            dec
        };
        let profit_dec = Decimal::from_str_exact(&sim_profit.to_string()).unwrap_or(Decimal::ZERO);
        let divisor = Decimal::from_str_exact(&format!(
            "1{}",
            "0".repeat(flash_decimals_for_profit as usize)
        ))
        .unwrap_or(Decimal::ONE);
        (profit_dec / divisor) * token_price
    };

    let min_profit_usd = config.executor.min_profit_usd;

    // Gas cost estimate in USD (with FeeM 90% discount)
    let gas_cost_usd = {
        let sonic_price = *state.sonic_price_usd.read();
        let gas_est = gas_limit_for_hops(final_steps.len());
        let base_fee_gwei = {
            let bf_wei = evm_client.get_base_fee();
            let bf_dec = rust_decimal::Decimal::from_str_exact(&bf_wei.to_string())
                .unwrap_or(rust_decimal::Decimal::from(1_000_000_000u64)); // 1 gwei fallback
            bf_dec / rust_decimal::Decimal::from(1_000_000_000u64)
        };
        let gas_cost_s = base_fee_gwei * rust_decimal::Decimal::from(gas_est)
            / rust_decimal::Decimal::from(1_000_000_000u64);
        let feem_discount = config.executor.feem_gas_discount; // 0.90
        gas_cost_s * (rust_decimal::Decimal::ONE - feem_discount) * sonic_price
    };

    // Simple check: sim_profit must exceed gas cost + min_profit.
    // TX uses execute() with min_profit=$0.001 USD in wei → contract reverts early
    // if real profit is too low (minimal gas wasted on revert ~$0.0003).
    if sim_profit_usd < min_profit_usd || sim_profit_usd < gas_cost_usd {
        info!(
            route = %best_opp.route,
            sim_profit_usd = %sim_profit_usd,
            min_profit_usd = %min_profit_usd,
            gas_cost_usd = %gas_cost_usd,
            flash_token = %flash_token,
            "Sim profit below gas cost — skipping"
        );
        return;
    }

    info!(
        route = %best_opp.route,
        sim_profit = %sim_profit,
        sim_profit_usd = %sim_profit_usd,
        gas_cost_usd = %gas_cost_usd,
        flash_source = flash_source_name(flash_source_u8),
        sim_ms = sim_duration.as_millis() as u64,
        "Real simulation PASSED + USD check OK"
    );

    emit_onchain_eval(
        opp_tx,
        &best_opp.route,
        "sim_pass",
        "",
        block_num,
        &sim_profit_usd.to_string(),
        &format!("{}", sim_profit),
        "0",
        &sim_profit_usd.to_string(),
        flash_source_name(flash_source_u8),
        &format!("{:?}", flash_token),
        if from_mempool { "mempool" } else { "block" },
        sim_duration.as_millis() as i64,
    );

    // Step 6: Build TX with min_profit = $0.001 USD floor in token wei
    // executeWithoutCheck eth_call overestimates profit vs real execution.
    // Instead of sim_profit/2 (which inherits the overestimate), compute
    // min_profit from a hard USD floor: the contract must produce at least
    // $0.001 USD worth of flash_token profit, or it reverts (saving gas).
    //
    // min_profit_wei = ($0.001 / token_price_usd) * 10^decimals
    let min_profit_usd_floor = Decimal::from_str_exact("0.001").unwrap_or(Decimal::ONE);
    let token_price_for_floor = {
        let sp = *state.sonic_price_usd.read();
        let rs = state.reserves.read();
        let ps = state.pools.read();
        let pc = PriceCache::build(sp, &*rs, &*ps);
        pc.get(&flash_token).unwrap_or(sp)
    };
    let flash_decimals = {
        let pools = state.pools.read();
        let pidx = best_opp
            .steps
            .first()
            .map(|s| s.pool_index.to::<u64>())
            .unwrap_or(0);
        if let Some(pool) = pools.get(&pidx) {
            if pool.token0 == flash_token {
                pool.decimals0
            } else if pool.token1 == flash_token {
                pool.decimals1
            } else {
                18
            }
        } else {
            18
        }
    };

    let tx_min_profit = if token_price_for_floor > Decimal::ZERO {
        // tokens_needed = $0.001 / price_per_token
        let tokens_needed = min_profit_usd_floor / token_price_for_floor;
        // wei = tokens_needed * 10^decimals
        let scale = Decimal::from(10u64.pow(flash_decimals as u32));
        let wei_dec = tokens_needed * scale;
        // Convert Decimal → U256
        let wei_str = wei_dec.trunc().to_string();
        U256::from_str_radix(&wei_str, 10).unwrap_or(U256::from(1_000_000_000_000_000u64))
    } else {
        // Fallback: 0.001 tokens at 18 decimals
        U256::from(1_000_000_000_000_000u64) // 0.001 * 1e18
    };

    info!(
        route = %best_opp.route,
        min_profit_wei = %tx_min_profit,
        min_profit_usd = %min_profit_usd_floor,
        token_price = %token_price_for_floor,
        "TX min_profit set from USD floor"
    );

    let tx_params = crate::chain::simulation::SimulationParams {
        flash_token,
        flash_amount,
        steps: final_steps,
        min_profit: tx_min_profit,
        deadline,
        flash_source: flash_source_u8,
        flash_pool,
        flash_fee_bps,
    };

    let calldata = encode_execute_calldata(&tx_params);
    let contract_addr = evm_client.contract_addr;

    // Step 7: Send TX (Sonic DAG: multiple TXs allowed simultaneously)
    let tx_start = Instant::now();

    // If this is a mempool-triggered backrun with decoded victim gas, use competitive gas.
    // Otherwise fall back to standard gas (block-triggered path or decode failed).
    let send_result = if let Some((victim_tip, victim_fee_cap)) = backrun_gas {
        let base_fee = evm_client.get_base_fee();
        let max_gas_gwei = config.executor.max_gas_gwei;
        let (our_tip, our_fee_cap) =
            backrun::build_competitive_gas(victim_tip, victim_fee_cap, base_fee, max_gas_gwei);
        debug!(
            our_tip_gwei = our_tip / 1_000_000_000,
            our_fee_cap_gwei = our_fee_cap / 1_000_000_000,
            victim_tip_gwei = victim_tip / 1_000_000_000,
            "Using competitive backrun gas"
        );
        evm_client
            .send_eip1559_tx_with_gas(contract_addr, calldata, gas_limit, our_tip, our_fee_cap)
            .await
    } else {
        evm_client
            .send_eip1559_tx(contract_addr, calldata, gas_limit, U256::ZERO)
            .await
    };

    match send_result {
        Ok(tx_hash) => {
            let tx_duration = tx_start.elapsed();
            let total_latency_ms = cycle_start.elapsed().as_millis() as u32;
            state
                .last_exec_ms
                .store(tx_duration.as_millis() as u64, Ordering::Relaxed);

            // Push execution event to recent_events for frontend
            crate::state::push_event(
                state,
                serde_json::json!({
                    "time": chrono::Utc::now().to_rfc3339(),
                    "type": "execution",
                    "chain": "sonic",
                    "route": best_opp.route,
                    "profit_usd": sim_profit_usd.to_string(),
                    "sim_profit_usd": sim_profit_usd.to_string(),
                    "tx_hash": format!("{:?}", tx_hash),
                    "block_num": block_num,
                    "flash_source": flash_source_name(flash_source_u8),
                    "gas_cost_usd": gas_cost_usd.to_string(),
                }),
            );

            // Emit onchain_eval: tx_sent
            emit_onchain_eval(
                opp_tx,
                &best_opp.route,
                "tx_sent",
                "",
                block_num,
                &sim_profit_usd.to_string(),
                &sim_profit_usd.to_string(),
                &gas_cost_usd.to_string(),
                &(sim_profit_usd - gas_cost_usd).to_string(),
                flash_source_name(flash_source_u8),
                &format!("{:?}", flash_token),
                if from_mempool { "mempool" } else { "block" },
                sim_duration.as_millis() as i64,
            );

            // Log opportunity to ClickHouse AFTER successful TX send only.
            // executed=1 must reflect a real submitted TX, not a pre-send state.
            clickhouse.insert_opportunity(OpportunityRecord {
                timestamp: time::OffsetDateTime::now_utc(),
                block_number: block_num,
                route: best_opp.route.clone(),
                flash_token: format!("{:?}", flash_token).to_lowercase(),
                profit_usd: best_opp.profit_usd.to_string(),
                gas_cost_usd: "0".to_string(),
                flash_source: flash_source_name(flash_source_u8).to_string(),
                executed: 1,
            });

            state.total_executed.fetch_add(1, Ordering::Relaxed);
            // NOTE: consecutive_reverts is NOT reset here on TX send.
            // It must only be reset on confirmed on-chain success (receipt.rs).
            // Resetting on send would mask reverts that follow a successful send.

            info!(
                tx = %tx_hash,
                route = %best_opp.route,
                profit = %best_opp.profit_usd,
                sim_profit = %sim_profit,
                min_profit = %tx_min_profit,
                flash_source = flash_source_name(flash_source_u8),
                tx_ms = tx_duration.as_millis() as u64,
                total_ms = total_latency_ms,
                "TX sent (fire-and-forget)"
            );

            redis.set_pending_tx(&format!("{:?}", tx_hash));

            // Log trade to ClickHouse
            clickhouse.insert_trade(TradeRecord {
                timestamp: time::OffsetDateTime::now_utc(),
                block_number: block_num,
                tx_hash: format!("{:?}", tx_hash),
                route: best_opp.route.clone(),
                flash_token: format!("{:?}", flash_token).to_lowercase(),
                flash_amount: flash_amount.to_string(),
                expected_profit_usd: sim_profit_usd.to_string(),
                actual_profit_usd: "0".to_string(),
                gas_used: 0,
                gas_price_gwei: "0".to_string(),
                status: "sent".to_string(),
                revert_reason: String::new(),
                latency_ms: total_latency_ms,
            });

            // Broadcast trade update via WS — matches AVAX ExecutionResult format exactly
            if let Ok(trade_json) = serde_json::to_string(&serde_json::json!({
                "id": uuid::Uuid::new_v4().to_string(),
                "opportunity_id": format!("{:?}", tx_hash),
                "status": "sent",
                "error": "",
                "tx_hash": format!("{:?}", tx_hash),
                "block_number": block_num,
                "chain": "sonic",
                "actual_profit_usd": sim_profit_usd.to_string(),
                "expected_profit_usd": sim_profit_usd.to_string(),
                "gas_cost_usd": gas_cost_usd.to_string(),
                "gas_used": gas_limit as u64,
                "execution_time_ms": tx_duration.as_millis() as i64,
                "flash_loan_source": flash_source_name(flash_source_u8),
                "route": best_opp.route,
                "legs": serde_json::Value::Array(vec![]),
                "submitted_at": chrono::Utc::now().to_rfc3339(),
                "confirmed_at": "",
            })) {
                let _ = trade_tx.send(trade_json);
            }

            // Fire-and-forget receipt tracker — parses Transfer events for REAL profit
            let receipt_client = Arc::clone(evm_client);
            let receipt_state = Arc::clone(state);
            let receipt_ch = Arc::clone(clickhouse);
            let receipt_redis = Arc::clone(redis);
            let receipt_route = best_opp.route.clone();
            let receipt_profit = sim_profit_usd;
            let receipt_flash_token = flash_token;
            let receipt_contract = evm_client.contract_addr;
            let receipt_trade_tx = trade_tx.clone();
            let pending_timeout = config.executor.pending_tx_timeout_secs;
            let pending_poll = config.executor.pending_tx_poll_ms;
            // Get flash token decimals for profit conversion
            let receipt_decimals = {
                let pools = state.pools.read();
                let first_pidx = best_opp
                    .steps
                    .first()
                    .map(|s| s.pool_index.to::<u64>())
                    .unwrap_or(0);
                if let Some(pool) = pools.get(&first_pidx) {
                    if pool.token0 == flash_token {
                        pool.decimals0
                    } else if pool.token1 == flash_token {
                        pool.decimals1
                    } else {
                        18
                    }
                } else {
                    18
                }
            };
            let receipt_token_price = {
                let sonic_price = *state.sonic_price_usd.read();
                let reserves_snap = state.reserves.read();
                let pools_snap = state.pools.read();
                let pc = PriceCache::build(sonic_price, &*reserves_snap, &*pools_snap);
                pc.get(&flash_token).unwrap_or(sonic_price)
            };

            tokio::spawn(async move {
                track_receipt(
                    tx_hash.into(),
                    block_num,
                    &receipt_route,
                    receipt_profit,
                    receipt_flash_token,
                    receipt_decimals,
                    receipt_token_price,
                    receipt_contract,
                    &receipt_client,
                    &receipt_state,
                    &receipt_ch,
                    &receipt_redis,
                    &receipt_trade_tx,
                    pending_timeout,
                    pending_poll,
                    circuit_breaker_fails,
                    circuit_breaker_pause,
                )
                .await;
            });
        }
        Err(e) => {
            error!(route = %best_opp.route, error = %e, "TX send failed");

            // Check if nonce error — resync
            let err_str = e.to_string().to_lowercase();
            if err_str.contains("nonce") || err_str.contains("replacement") {
                let resync_client = Arc::clone(evm_client);
                tokio::spawn(async move {
                    if let Err(ne) = resync_client.resync_nonce().await {
                        error!(error = %ne, "Nonce resync failed");
                    }
                });
            }
        }
    }
}

//  HONEYPOT DETECTION

/// Emit an onchain_eval event via opp_tx channel (tagged format for api/mod.rs).
/// Matches Go's OnchainEvalEvent struct for frontend compatibility.
fn emit_onchain_eval(
    opp_tx: &broadcast::Sender<String>,
    route: &str,
    status: &str,
    reason: &str,
    block_num: u64,
    graph_profit_usd: &str,
    sim_profit_usd: &str,
    gas_cost_usd: &str,
    net_profit_usd: &str,
    flash_source: &str,
    flash_token: &str,
    pipeline: &str,
    sim_duration_ms: i64,
) {
    let eval = serde_json::json!({
        "time": chrono::Utc::now().to_rfc3339(),
        "chain": "sonic",
        "route": route,
        "routeAddresses": "",
        "status": status,
        "reason": reason,
        "blockNum": block_num,
        "graphProfitUsd": graph_profit_usd,
        "simProfitUsd": sim_profit_usd,
        "gasCostUsd": gas_cost_usd,
        "netProfitUsd": net_profit_usd,
        "minProfitUsd": "0.001",
        "flashSource": flash_source,
        "flashToken": flash_token,
        "flashAmountUsd": "",
        "pipeline": pipeline,
        "simDurationMs": sim_duration_ms,
    });
    if let Ok(json) = serde_json::to_string(&eval) {
        let tagged = format!(r#"{{"__type":"onchain_eval","__data":{}}}"#, json);
        let _ = opp_tx.send(tagged);
    }
}

/// Handle potential honeypot token detection from TransferFailed or OutOfGas revert.
pub(crate) fn handle_potential_honeypot(opp: &EvalOpportunity, state: &SharedState) {
    let pools_guard = state.pool_list.read();
    let map_guard = state.pool_map.read();
    let safe = &crate::chain::constants::safe_token_set();

    let mut suspects: HashSet<Address> = HashSet::new();
    for step in &opp.steps {
        let pidx = step.pool_index.to::<u64>();
        if let Some(&pos) = map_guard.get(&pidx) {
            if let Some(pool) = pools_guard.get(pos) {
                if !safe.contains(&pool.token0) {
                    suspects.insert(pool.token0);
                }
                if !safe.contains(&pool.token1) {
                    suspects.insert(pool.token1);
                }
            }
        }
    }

    if !suspects.is_empty() {
        state.blacklist.add_permanent_batch(&suspects);
        warn!(
            tokens = suspects.len(),
            route = %opp.route,
            "Potential honeypot tokens added to permanent blacklist"
        );
    }
}

//  WRAP EVAL OPP

/// Wrap an evaluator SonicOpportunity into a types::SonicOpportunity for blacklist checking.
///
/// NOTE: FlashSource::Beets is hardcoded here. This is intentional and correct
/// for this wrapper's sole purpose: blacklist checking. The blacklist check logic
/// (`has_blacklisted_token`, `record_failure`, `track_phantom`) operates only on pool
/// indices, tokens, and route labels — it never branches on flash_source. The actual
/// flash source is determined separately in execute_opportunity via determine_flash_source().
pub(crate) fn wrap_eval_opp(
    opp: &EvalOpportunity,
    block_num: u64,
    from_mempool: bool,
) -> crate::types::SonicOpportunity {
    crate::types::SonicOpportunity {
        id: uuid::Uuid::new_v4().to_string(),
        route_index: opp.route_index,
        route_label: opp.route.clone(),
        flash_token: opp.flash_token,
        flash_amount: opp.flash_amount,
        flash_source: FlashSource::Beets,
        flash_pool: None,
        flash_fee_bps: 0,
        steps: opp
            .steps
            .iter()
            .map(|s| SwapStepParam {
                pool_index: s.pool_index,
                zero_for_one: s.zero_for_one,
                amount_out_min: U256::ZERO,
            })
            .collect(),
        expected_profit: opp.expected_profit,
        profit_usd: opp.profit_usd,
        gas_cost_usd: Decimal::ZERO,
        net_profit_usd: opp.profit_usd,
        min_profit: opp.expected_profit / U256::from(2u64),
        gas_estimate: opp.gas_estimate,
        block_number: block_num,
        detected_at: chrono::Utc::now(),
        from_mempool,
    }
}
