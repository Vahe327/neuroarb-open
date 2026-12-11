use alloy::primitives::Address;
use alloy::providers::{DynProvider, Provider};
use eyre::Result;
use parking_lot::RwLock;
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use tracing::{debug, error, info, warn};

use crate::chain::constants;

//  ON-CHAIN TRADE — parsed from blockchain transaction + receipt

#[derive(Debug, Clone, Serialize)]
pub struct OnchainTrade {
    pub block_number: u64,
    pub tx_hash: String,
    pub route: String,
    pub flash_token: String,
    pub flash_amount: String,
    pub gas_used: u64,
    pub gas_price_gwei: String,
    pub status: String,
    pub timestamp: u64,
    pub gas_cost_s: String,
}

#[derive(Debug, Clone, Serialize)]
pub struct OnchainTradeSummary {
    pub total: u64,
    pub confirmed: u64,
    pub reverted: u64,
}

//  RAW JSON-RPC RESPONSE TYPES (for eth_getBlockByNumber with full TXs)

#[derive(Debug, Deserialize)]
struct RawBlock {
    #[serde(default, deserialize_with = "deserialize_hex_u64")]
    timestamp: u64,
    #[serde(default)]
    transactions: Vec<RawTransaction>,
}

#[derive(Debug, Deserialize)]
struct RawTransaction {
    #[serde(default)]
    hash: String,
    #[serde(default)]
    from: String,
    #[serde(default)]
    to: Option<String>,
    #[serde(default)]
    input: String,
}

#[derive(Debug, Deserialize)]
struct RawReceipt {
    #[serde(default, deserialize_with = "deserialize_hex_u64")]
    status: u64,
    #[serde(default, rename = "gasUsed", deserialize_with = "deserialize_hex_u64")]
    gas_used: u64,
    #[serde(
        default,
        rename = "effectiveGasPrice",
        deserialize_with = "deserialize_hex_u128"
    )]
    effective_gas_price: u128,
}

fn deserialize_hex_u64<'de, D>(deserializer: D) -> std::result::Result<u64, D::Error>
where
    D: serde::Deserializer<'de>,
{
    let s: String = String::deserialize(deserializer)?;
    u64::from_str_radix(s.trim_start_matches("0x"), 16).map_err(serde::de::Error::custom)
}

fn deserialize_hex_u128<'de, D>(deserializer: D) -> std::result::Result<u128, D::Error>
where
    D: serde::Deserializer<'de>,
{
    let s: String = String::deserialize(deserializer)?;
    u128::from_str_radix(s.trim_start_matches("0x"), 16).map_err(serde::de::Error::custom)
}

//  ON-CHAIN TX STORE

pub struct OnchainTxStore {
    trades: RwLock<Vec<OnchainTrade>>,
    scanned_up_to: AtomicU64,
    executor: Address,
    contract: Address,
    pool_symbols: RwLock<HashMap<u64, (String, String)>>,
}

impl OnchainTxStore {
    pub fn new(executor: Address, contract: Address) -> Arc<Self> {
        Arc::new(Self {
            trades: RwLock::new(Vec::new()),
            scanned_up_to: AtomicU64::new(0),
            executor,
            contract,
            pool_symbols: RwLock::new(HashMap::new()),
        })
    }

    pub fn set_pool_symbols(&self, symbols: HashMap<u64, (String, String)>) {
        *self.pool_symbols.write() = symbols;
    }

    pub fn get_recent_trades(&self, limit: usize) -> Vec<OnchainTrade> {
        let trades = self.trades.read();
        trades.iter().take(limit).cloned().collect()
    }

    pub fn get_summary(&self) -> OnchainTradeSummary {
        let trades = self.trades.read();
        let total = trades.len() as u64;
        let confirmed = trades.iter().filter(|t| t.status == "confirmed").count() as u64;
        let reverted = trades.iter().filter(|t| t.status == "reverted").count() as u64;
        OnchainTradeSummary {
            total,
            confirmed,
            reverted,
        }
    }

    fn add_trade(&self, trade: OnchainTrade) {
        let mut trades = self.trades.write();
        if trades.iter().any(|t| t.tx_hash == trade.tx_hash) {
            return;
        }
        let pos = trades
            .iter()
            .position(|t| t.block_number < trade.block_number)
            .unwrap_or(trades.len());
        trades.insert(pos, trade);
    }

    fn reconstruct_route(&self, calldata_hex: &str) -> String {
        let calldata = match hex::decode(calldata_hex.trim_start_matches("0x")) {
            Ok(d) => d,
            Err(_) => return "unknown".to_string(),
        };
        if calldata.len() < 4 {
            return "unknown".to_string();
        }

        match decode_arb_params(&calldata[4..]) {
            Some((flash_token_addr, steps)) => {
                let pool_syms = self.pool_symbols.read();
                let token_syms = constants::token_symbol_map();

                let flash_sym = token_syms
                    .get(&flash_token_addr)
                    .map(|s| s.to_string())
                    .unwrap_or_else(|| short_addr(flash_token_addr));

                let mut route_parts = vec![flash_sym];

                for (pool_index, zero_for_one) in &steps {
                    if let Some((sym0, sym1)) = pool_syms.get(pool_index) {
                        let out_sym = if *zero_for_one { sym1 } else { sym0 };
                        route_parts.push(out_sym.clone());
                    } else {
                        route_parts.push(format!("pool#{}", pool_index));
                    }
                }

                route_parts.join("->")
            }
            None => "unknown".to_string(),
        }
    }

    fn executor_hex(&self) -> String {
        format!("{:#x}", self.executor).to_lowercase()
    }

    fn contract_hex(&self) -> String {
        format!("{:#x}", self.contract).to_lowercase()
    }
}

fn decode_arb_params(data: &[u8]) -> Option<(Address, Vec<(u64, bool)>)> {
    if data.len() < 32 {
        return None;
    }
    let struct_offset = u256_to_usize(&data[0..32])?;
    if struct_offset + 256 > data.len() {
        return None;
    }
    let s = &data[struct_offset..];
    if s.len() < 256 {
        return None;
    }

    let flash_token = Address::from_slice(&s[12..32]);
    let steps_offset = u256_to_usize(&s[64..96])?;
    if struct_offset + steps_offset + 32 > data.len() {
        return None;
    }

    let steps_data = &s[steps_offset..];
    if steps_data.len() < 32 {
        return None;
    }
    let steps_len = u256_to_usize(&steps_data[0..32])?;
    if steps_len > 10 {
        return None;
    }

    let mut steps = Vec::with_capacity(steps_len);
    for i in 0..steps_len {
        let base = 32 + i * 96;
        if base + 96 > steps_data.len() {
            break;
        }
        let pool_index = u256_to_u64(&steps_data[base..base + 32])?;
        let zero_for_one = steps_data[base + 63] != 0;
        steps.push((pool_index, zero_for_one));
    }

    Some((flash_token, steps))
}

fn u256_to_usize(bytes: &[u8]) -> Option<usize> {
    if bytes.len() != 32 {
        return None;
    }
    if bytes[..24].iter().any(|&b| b != 0) {
        return None;
    }
    let mut arr = [0u8; 8];
    arr.copy_from_slice(&bytes[24..32]);
    Some(u64::from_be_bytes(arr) as usize)
}

fn u256_to_u64(bytes: &[u8]) -> Option<u64> {
    if bytes.len() != 32 {
        return None;
    }
    if bytes[..24].iter().any(|&b| b != 0) {
        return None;
    }
    let mut arr = [0u8; 8];
    arr.copy_from_slice(&bytes[24..32]);
    Some(u64::from_be_bytes(arr))
}

fn short_addr(addr: Address) -> String {
    let s = format!("{:#x}", addr);
    if s.len() > 10 {
        format!("{}..{}", &s[..6], &s[s.len() - 4..])
    } else {
        s
    }
}

//  BACKGROUND SCANNER — uses raw HTTP JSON-RPC for speed

/// HTTP client for raw JSON-RPC calls (bypasses alloy overhead).
struct RpcClient {
    client: reqwest::Client,
    url: String,
}

impl RpcClient {
    fn new(url: &str) -> Self {
        Self {
            client: reqwest::Client::new(),
            url: url.to_string(),
        }
    }

    async fn get_block_with_txs(&self, block_num: u64) -> Result<Option<RawBlock>> {
        let hex_block = format!("0x{:x}", block_num);
        let body = serde_json::json!({
            "jsonrpc": "2.0",
            "method": "eth_getBlockByNumber",
            "params": [hex_block, true],
            "id": 1
        });

        let resp = self
            .client
            .post(&self.url)
            .json(&body)
            .send()
            .await
            .map_err(|e| eyre::eyre!("RPC request failed: {}", e))?;

        let json: serde_json::Value = resp
            .json()
            .await
            .map_err(|e| eyre::eyre!("RPC response parse failed: {}", e))?;

        if json["result"].is_null() {
            return Ok(None);
        }

        let block: RawBlock = serde_json::from_value(json["result"].clone())
            .map_err(|e| eyre::eyre!("Block parse failed: {}", e))?;

        Ok(Some(block))
    }

    async fn get_receipt(&self, tx_hash: &str) -> Result<Option<RawReceipt>> {
        let body = serde_json::json!({
            "jsonrpc": "2.0",
            "method": "eth_getTransactionReceipt",
            "params": [tx_hash],
            "id": 1
        });

        let resp = self
            .client
            .post(&self.url)
            .json(&body)
            .send()
            .await
            .map_err(|e| eyre::eyre!("Receipt request failed: {}", e))?;

        let json: serde_json::Value = resp
            .json()
            .await
            .map_err(|e| eyre::eyre!("Receipt response parse failed: {}", e))?;

        if json["result"].is_null() {
            return Ok(None);
        }

        let receipt: RawReceipt = serde_json::from_value(json["result"].clone())
            .map_err(|e| eyre::eyre!("Receipt parse failed: {}", e))?;

        Ok(Some(receipt))
    }
}

/// Scan historical blocks for executor→contract transactions.
/// Uses raw HTTP JSON-RPC with concurrent requests for speed.
pub async fn scan_historical(
    store: &Arc<OnchainTxStore>,
    provider: DynProvider,
    lookback_blocks: u64,
) {
    let current_block = match provider.get_block_number().await {
        Ok(b) => b,
        Err(e) => {
            error!(error = %e, "Failed to get current block for tx history scan");
            return;
        }
    };

    let start_block = current_block.saturating_sub(lookback_blocks);
    let rpc_url = "http://localhost:18545";
    let rpc = Arc::new(RpcClient::new(rpc_url));

    info!(
        from = start_block,
        to = current_block,
        blocks = lookback_blocks,
        "Scanning on-chain tx history (raw JSON-RPC, concurrent)"
    );

    let executor_hex = store.executor_hex();
    let contract_hex = store.contract_hex();

    // Scan with concurrent batch requests (50 blocks in parallel)
    let concurrency = 50usize;
    let mut found = 0u64;
    let mut block = start_block;

    while block <= current_block {
        let batch_end = (block + concurrency as u64 - 1).min(current_block);
        let mut handles = Vec::new();

        for b in block..=batch_end {
            let rpc_clone = Arc::clone(&rpc);
            let exec = executor_hex.clone();
            let contr = contract_hex.clone();
            handles.push(tokio::spawn(async move {
                scan_single_block(&rpc_clone, b, &exec, &contr).await
            }));
        }

        for handle in handles {
            match handle.await {
                Ok(Ok(txs)) => {
                    for (block_num, timestamp, tx_hash, input, status, gas_used, gas_price) in txs {
                        let route = store.reconstruct_route(&input);

                        let (flash_token, _flash_amount) = {
                            let calldata =
                                hex::decode(input.trim_start_matches("0x")).unwrap_or_default();
                            if calldata.len() > 4 {
                                decode_arb_params(&calldata[4..])
                                    .map(|(ft, _)| (format!("{:#x}", ft), "0".to_string()))
                                    .unwrap_or(("0x".to_string(), "0".to_string()))
                            } else {
                                ("0x".to_string(), "0".to_string())
                            }
                        };

                        let gas_price_gwei = format!("{:.4}", gas_price as f64 / 1e9);
                        let gas_cost_wei = gas_price * gas_used as u128;
                        let gas_cost_s = format!("{:.8}", gas_cost_wei as f64 / 1e18);

                        let trade = OnchainTrade {
                            block_number: block_num,
                            tx_hash,
                            route,
                            flash_token,
                            flash_amount: "0".to_string(),
                            gas_used,
                            gas_price_gwei,
                            status: if status == 1 {
                                "confirmed".to_string()
                            } else {
                                "reverted".to_string()
                            },
                            timestamp,
                            gas_cost_s,
                        };
                        store.add_trade(trade);
                        found += 1;
                    }
                }
                Ok(Err(e)) => {
                    debug!(error = %e, "Block scan error");
                }
                Err(e) => {
                    debug!(error = %e, "Block scan task panicked");
                }
            }
        }

        block = batch_end + 1;

        // Progress log every 10K blocks
        if (block - start_block) % 10_000 < concurrency as u64 {
            info!(
                progress = format!("{}/{}", block - start_block, current_block - start_block),
                found = found,
                "Tx history scan progress"
            );
        }
    }

    store.scanned_up_to.store(current_block, Ordering::Relaxed);

    info!(
        blocks_scanned = current_block - start_block,
        transactions_found = found,
        "On-chain tx history scan complete"
    );
}

/// Scan a single block, return matching transactions as tuples.
/// Returns: Vec<(block_number, timestamp, tx_hash, input, status, gas_used, effective_gas_price)>
async fn scan_single_block(
    rpc: &RpcClient,
    block_num: u64,
    executor_hex: &str,
    contract_hex: &str,
) -> Result<Vec<(u64, u64, String, String, u64, u64, u128)>> {
    let block = match rpc.get_block_with_txs(block_num).await? {
        Some(b) => b,
        None => return Ok(Vec::new()),
    };

    let mut results = Vec::new();

    for tx in &block.transactions {
        let tx_from = tx.from.to_lowercase();
        let tx_to = tx.to.as_ref().map(|s| s.to_lowercase());

        if tx_from != executor_hex || tx_to.as_deref() != Some(contract_hex) {
            continue;
        }

        // Found a matching TX — get receipt
        match rpc.get_receipt(&tx.hash).await {
            Ok(Some(receipt)) => {
                results.push((
                    block_num,
                    block.timestamp,
                    tx.hash.clone(),
                    tx.input.clone(),
                    receipt.status,
                    receipt.gas_used,
                    receipt.effective_gas_price,
                ));
            }
            Ok(None) => {
                results.push((
                    block_num,
                    block.timestamp,
                    tx.hash.clone(),
                    tx.input.clone(),
                    0,
                    0,
                    0,
                ));
            }
            Err(e) => {
                debug!(tx = %tx.hash, error = %e, "Failed to get receipt");
            }
        }
    }

    Ok(results)
}

/// Process a single new block for executor→contract transactions.
pub async fn process_new_block(
    store: &Arc<OnchainTxStore>,
    provider: &DynProvider,
    block_num: u64,
) {
    let last_scanned = store.scanned_up_to.load(Ordering::Relaxed);
    if block_num <= last_scanned {
        return;
    }

    let rpc = RpcClient::new("http://localhost:18545");
    let executor_hex = store.executor_hex();
    let contract_hex = store.contract_hex();

    match scan_single_block(&rpc, block_num, &executor_hex, &contract_hex).await {
        Ok(txs) => {
            for (bn, timestamp, tx_hash, input, status, gas_used, gas_price) in txs {
                let route = store.reconstruct_route(&input);
                let (flash_token, _) = {
                    let calldata = hex::decode(input.trim_start_matches("0x")).unwrap_or_default();
                    if calldata.len() > 4 {
                        decode_arb_params(&calldata[4..])
                            .map(|(ft, _)| (format!("{:#x}", ft), "0".to_string()))
                            .unwrap_or(("0x".to_string(), "0".to_string()))
                    } else {
                        ("0x".to_string(), "0".to_string())
                    }
                };

                let gas_price_gwei = format!("{:.4}", gas_price as f64 / 1e9);
                let gas_cost_s = format!("{:.8}", (gas_price * gas_used as u128) as f64 / 1e18);

                let trade = OnchainTrade {
                    block_number: bn,
                    tx_hash,
                    route,
                    flash_token,
                    flash_amount: "0".to_string(),
                    gas_used,
                    gas_price_gwei,
                    status: if status == 1 {
                        "confirmed".to_string()
                    } else {
                        "reverted".to_string()
                    },
                    timestamp,
                    gas_cost_s,
                };
                store.add_trade(trade);
                debug!(block = bn, "New on-chain trade detected");
            }
        }
        Err(e) => {
            debug!(block = block_num, error = %e, "Failed to scan new block for trades");
        }
    }

    store.scanned_up_to.store(block_num, Ordering::Relaxed);
}
