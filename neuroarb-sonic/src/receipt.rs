use alloy::primitives::{Address, FixedBytes, U256};
use alloy::providers::Provider;
use rust_decimal::Decimal;
use std::str::FromStr;
use std::sync::atomic::Ordering;
use std::sync::Arc;
use tokio::sync::broadcast;
use tokio::time::Duration;
use tracing::{debug, info, warn};

use crate::chain::client::EvmClient;
use crate::state::SharedState;
use crate::storage::{ClickHouseClient, RedisClient, TradeRecord};

// ERC-20 Transfer event topic: keccak256("Transfer(address,address,uint256)")
const TRANSFER_TOPIC: [u8; 32] = [
    0xdd, 0xf2, 0x52, 0xad, 0x1b, 0xe2, 0xc8, 0x9b, 0x69, 0xc2, 0xb0, 0x68, 0xfc, 0x37, 0x8d, 0xaa,
    0x95, 0x2b, 0xa7, 0xf1, 0x63, 0xc4, 0xa1, 0x16, 0x28, 0xf5, 0x5a, 0x4d, 0xf5, 0x23, 0xb3, 0xef,
];

//  RECEIPT TRACKER

/// Track a pending transaction receipt in the background.
/// Parses Transfer events from receipt to compute REAL on-chain profit.
pub(crate) async fn track_receipt(
    tx_hash: FixedBytes<32>,
    block_num: u64,
    route: &str,
    expected_profit: Decimal,
    flash_token: Address,
    flash_token_decimals: u8,
    token_price_usd: Decimal,
    contract_addr: Address,
    client: &Arc<EvmClient>,
    state: &Arc<SharedState>,
    clickhouse: &Arc<ClickHouseClient>,
    _redis: &Arc<RedisClient>,
    trade_tx: &broadcast::Sender<String>,
    timeout_secs: u64,
    poll_ms: u64,
    circuit_breaker_fails: u32,
    circuit_breaker_pause_secs: u64,
) {
    use std::time::Instant;

    let deadline = Instant::now() + Duration::from_secs(timeout_secs);
    let poll_interval = Duration::from_millis(poll_ms);

    loop {
        if Instant::now() >= deadline {
            warn!(tx = %tx_hash, route = route, "Receipt timeout — TX status unknown");
            clickhouse.insert_trade(TradeRecord {
                timestamp: time::OffsetDateTime::now_utc(),
                block_number: block_num,
                tx_hash: format!("{:?}", tx_hash),
                route: route.to_string(),
                flash_token: format!("{:?}", flash_token),
                flash_amount: "0".to_string(),
                expected_profit_usd: expected_profit.to_string(),
                actual_profit_usd: "0".to_string(),
                gas_used: 0,
                gas_price_gwei: "0".to_string(),
                status: "timeout".to_string(),
                revert_reason: String::new(),
                latency_ms: 0,
            });
            return;
        }

        tokio::time::sleep(poll_interval).await;

        let provider = client.http_provider();
        match provider.get_transaction_receipt(tx_hash).await {
            Ok(Some(receipt)) => {
                let success = receipt.status();
                let gas_used = receipt.gas_used;

                // Compute gas cost in USD
                let gas_price_wei = receipt.effective_gas_price;
                let gas_cost_s = Decimal::from(gas_used) * Decimal::from(gas_price_wei)
                    / Decimal::from_str("1000000000000000000").unwrap_or(Decimal::ONE);
                let sonic_price = *state.sonic_price_usd.read();
                let gas_cost_usd = gas_cost_s * sonic_price;

                if success {
                    // Parse Transfer events to compute REAL on-chain profit
                    // Net balance change of flash_token for our contract
                    let mut total_in = U256::ZERO; // flash_token received by contract
                    let mut total_out = U256::ZERO; // flash_token sent by contract

                    let contract_lower = contract_addr;
                    let flash_token_lower = flash_token;

                    for log in receipt.inner.logs() {
                        let topics = log.topics();
                        if topics.len() < 3 {
                            continue;
                        }
                        if topics[0].0 != TRANSFER_TOPIC {
                            continue;
                        }

                        // Check this is flash_token contract
                        if log.address() != flash_token_lower {
                            continue;
                        }

                        // Decode from/to from topics (20 bytes, right-aligned in 32-byte word)
                        let from = Address::from_slice(&topics[1].0[12..32]);
                        let to = Address::from_slice(&topics[2].0[12..32]);

                        // Decode amount from data
                        let data = log.data().data.as_ref();
                        if data.len() < 32 {
                            continue;
                        }
                        let amount = U256::from_be_slice(&data[..32]);

                        if to == contract_lower {
                            total_in = total_in.saturating_add(amount);
                        }
                        if from == contract_lower {
                            total_out = total_out.saturating_add(amount);
                        }
                    }

                    // Net profit in flash_token wei
                    let net_profit_wei = total_in.saturating_sub(total_out);

                    // Convert to USD
                    let divisor_val = 10u64.pow(flash_token_decimals as u32);
                    let net_profit_usd = if divisor_val > 0 && !net_profit_wei.is_zero() {
                        let profit_dec =
                            Decimal::from_str(&net_profit_wei.to_string()).unwrap_or(Decimal::ZERO);
                        let divisor_dec = Decimal::from(divisor_val);
                        (profit_dec / divisor_dec) * token_price_usd
                    } else {
                        Decimal::ZERO
                    };

                    let net_after_gas = net_profit_usd - gas_cost_usd;

                    info!(
                        tx = %tx_hash,
                        route = route,
                        gas_used = gas_used,
                        gas_cost_usd = %gas_cost_usd,
                        net_profit_wei = %net_profit_wei,
                        net_profit_usd = %net_profit_usd,
                        net_after_gas = %net_after_gas,
                        expected = %expected_profit,
                        flash_in = %total_in,
                        flash_out = %total_out,
                        "TX confirmed — real profit from Transfer events"
                    );

                    state.consecutive_reverts.store(0, Ordering::Relaxed);

                    // If route lost money → cooldown 600 blocks (~5 min)
                    // so we don't keep sending losing TXs on the same route
                    if net_after_gas < Decimal::ZERO {
                        let current_block = state.latest_block.load(Ordering::Relaxed);
                        state
                            .route_loss_cooldown
                            .insert(route.to_string(), current_block + 600);
                        warn!(
                            route = route,
                            net_after_gas = %net_after_gas,
                            "Route unprofitable on-chain → cooldown 600 blocks"
                        );
                    }

                    // Only accumulate REAL profit (can be negative after gas)
                    if net_after_gas > Decimal::ZERO {
                        let mut profit = state.total_profit_usd.write();
                        *profit += net_after_gas;
                    }

                    clickhouse.insert_trade(TradeRecord {
                        timestamp: time::OffsetDateTime::now_utc(),
                        block_number: receipt.block_number.unwrap_or(block_num),
                        tx_hash: format!("{:?}", tx_hash),
                        route: route.to_string(),
                        flash_token: format!("{:?}", flash_token),
                        flash_amount: total_in.to_string(),
                        expected_profit_usd: expected_profit.to_string(),
                        actual_profit_usd: net_after_gas.to_string(),
                        gas_used,
                        gas_price_gwei: format!(
                            "{:.4}",
                            gas_cost_s * Decimal::from(1_000_000_000u64)
                        ),
                        status: "confirmed".to_string(),
                        revert_reason: String::new(),
                        latency_ms: 0,
                    });

                    // Broadcast confirmed trade_update with distinct profit fields:
                    // - actual_profit_usd / profit_usd: token profit from flash loan (before gas)
                    // - net_profit_usd: after gas deduction (can be negative)
                    // - gas_cost_usd: gas cost in USD
                    if let Ok(trade_json) = serde_json::to_string(&serde_json::json!({
                        "id": uuid::Uuid::new_v4().to_string(),
                        "opportunity_id": format!("{:?}", tx_hash),
                        "status": "confirmed",
                        "error": "",
                        "tx_hash": format!("{:?}", tx_hash),
                        "block_number": receipt.block_number.unwrap_or(block_num),
                        "chain": "sonic",
                        "actual_profit_usd": net_profit_usd.to_string(),
                        "expected_profit_usd": expected_profit.to_string(),
                        "gas_cost_usd": gas_cost_usd.to_string(),
                        "gas_used": gas_used,
                        "execution_time_ms": 0i64,
                        "flash_loan_source": "",
                        "route": route,
                        "profit_usd": net_profit_usd.to_string(),
                        "net_profit_usd": net_after_gas.to_string(),
                        "submitted_at": "",
                        "confirmed_at": chrono::Utc::now().to_rfc3339(),
                    })) {
                        let _ = trade_tx.send(trade_json);
                    }

                    // Push event for frontend
                    crate::state::push_event(
                        state,
                        serde_json::json!({
                            "time": chrono::Utc::now().to_rfc3339(),
                            "type": "execution",
                            "chain": "sonic",
                            "route": route,
                            "profit_usd": net_profit_usd.to_string(),
                            "net_profit_usd": net_after_gas.to_string(),
                            "gas_cost_usd": gas_cost_usd.to_string(),
                            "tx_hash": format!("{:?}", tx_hash),
                            "block_num": receipt.block_number.unwrap_or(block_num),
                            "status": "confirmed",
                        }),
                    );
                } else {
                    // REVERTED
                    state.total_reverts.fetch_add(1, Ordering::Relaxed);
                    let consec = state.consecutive_reverts.fetch_add(1, Ordering::Relaxed) + 1;

                    warn!(
                        tx = %tx_hash,
                        route = route,
                        gas_used = gas_used,
                        gas_cost_usd = %gas_cost_usd,
                        consecutive = consec,
                        "TX reverted on-chain"
                    );

                    if consec >= circuit_breaker_fails as u64 {
                        let pause_until = std::time::Instant::now()
                            + Duration::from_secs(circuit_breaker_pause_secs);
                        *state.circuit_breaker_until.write() = Some(pause_until);
                        state.is_active.store(false, Ordering::Relaxed);
                        warn!(
                            consecutive = consec,
                            pause_secs = circuit_breaker_pause_secs,
                            "Circuit breaker triggered — pausing execution"
                        );
                    }

                    // Subtract gas cost from total profit (reverts cost money)
                    {
                        let mut profit = state.total_profit_usd.write();
                        *profit -= gas_cost_usd;
                    }

                    clickhouse.insert_trade(TradeRecord {
                        timestamp: time::OffsetDateTime::now_utc(),
                        block_number: receipt.block_number.unwrap_or(block_num),
                        tx_hash: format!("{:?}", tx_hash),
                        route: route.to_string(),
                        flash_token: format!("{:?}", flash_token),
                        flash_amount: "0".to_string(),
                        expected_profit_usd: expected_profit.to_string(),
                        actual_profit_usd: "0".to_string(),
                        gas_used,
                        gas_price_gwei: "0".to_string(),
                        status: "reverted".to_string(),
                        revert_reason: String::new(),
                        latency_ms: 0,
                    });

                    if let Ok(trade_json) = serde_json::to_string(&serde_json::json!({
                        "id": uuid::Uuid::new_v4().to_string(),
                        "opportunity_id": format!("{:?}", tx_hash),
                        "status": "reverted",
                        "error": "transaction reverted on-chain",
                        "tx_hash": format!("{:?}", tx_hash),
                        "block_number": receipt.block_number.unwrap_or(block_num),
                        "chain": "sonic",
                        "actual_profit_usd": "0",
                        "expected_profit_usd": expected_profit.to_string(),
                        "gas_cost_usd": gas_cost_usd.to_string(),
                        "gas_used": gas_used,
                        "route": route,
                        "profit_usd": "0",
                        "confirmed_at": chrono::Utc::now().to_rfc3339(),
                    })) {
                        let _ = trade_tx.send(trade_json);
                    }
                }
                return;
            }
            Ok(None) => {
                // Not yet mined — keep polling
            }
            Err(e) => {
                debug!(tx = %tx_hash, error = %e, "Receipt fetch error, retrying");
            }
        }
    }
}
