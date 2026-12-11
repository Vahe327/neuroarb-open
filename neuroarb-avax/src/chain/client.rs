use alloy::network::{EthereumWallet, TransactionBuilder};
use alloy::primitives::{Address, Bytes, FixedBytes, U256};
use alloy::providers::{DynProvider, Provider, ProviderBuilder};
use alloy::rpc::types::TransactionRequest;
use alloy::signers::local::PrivateKeySigner;
use eyre::Result;
use parking_lot::RwLock;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use tokio::sync::broadcast;
use tracing::{debug, info, warn};

use crate::config::AppConfig;

use crate::txgate::{ensure_open, GatedSigner};

/// EVM client for Avalanche C-Chain.
/// Handles RPC calls, block subscriptions, transaction signing, and nonce management.
pub struct EvmClient {
    pub wallet_address: Address,
    pub chain_id: u64,
    pub contract_addr: Address,
    last_base_fee: RwLock<U256>,
    block_tx: broadcast::Sender<u64>,
    nonce: AtomicU64,
    nonce_initialized: RwLock<bool>,
    max_gas_gwei: u64,
    ws_url: String,
    http_url: String,
    signer: Option<PrivateKeySigner>,
    wallet: Option<EthereumWallet>,
    /// Cached HTTP provider — avoids creating a new reqwest::Client (and connection pool)
    /// on every RPC call. DynProvider is type-erased, Clone, and internally Arc'd.
    cached_http_provider: DynProvider,
    /// Cached wallet-equipped provider for sending signed transactions.
    /// None when no wallet is configured (dry-run mode).
    cached_wallet_provider: Option<DynProvider>,
}

impl EvmClient {
    /// Create a new EVM client from config.
    pub async fn new(config: &AppConfig) -> Result<Arc<Self>> {
        let (signer, wallet, wallet_address) = if !config.executor.wallet_private_key.is_empty() {
            let s: PrivateKeySigner = config.executor.wallet_private_key.parse()?;
            let addr = s.address();
            let w = EthereumWallet::from(GatedSigner(s.clone()));
            (Some(s), Some(w), addr)
        } else {
            (None, None, Address::ZERO)
        };

        let contract_addr = config.contract_address()?;

        let (block_tx, _) = broadcast::channel(64);

        // Create a persistent HTTP provider — reuses the same reqwest::Client
        // and its underlying connection pool across all RPC calls.
        // .erased() wraps it in DynProvider (type-erased, Clone, Arc'd).
        let http_url_parsed: reqwest::Url = config
            .chain
            .http_rpc_url
            .parse()
            .expect("invalid http rpc url");

        let cached_http_provider = ProviderBuilder::new()
            .connect_http(http_url_parsed.clone())
            .erased();

        // Create a wallet-equipped provider for sending signed transactions (reuses connection pool)
        let cached_wallet_provider = wallet.as_ref().map(|w| {
            ProviderBuilder::new()
                .wallet(w.clone())
                .connect_http(http_url_parsed)
                .erased()
        });

        let client = Arc::new(Self {
            wallet_address,
            chain_id: config.chain.chain_id,
            contract_addr,
            last_base_fee: RwLock::new(U256::from(25_000_000_000u64)), // 25 gwei default
            block_tx,
            nonce: AtomicU64::new(0),
            nonce_initialized: RwLock::new(false),
            max_gas_gwei: config.executor.max_gas_gwei,
            ws_url: config.chain.ws_rpc_url.clone(),
            http_url: config.chain.http_rpc_url.clone(),
            signer,
            wallet,
            cached_http_provider,
            cached_wallet_provider,
        });

        Ok(client)
    }

    /// Get the cached HTTP provider (cheap clone — internally Arc'd, reuses connection pool).
    pub fn http_provider(&self) -> DynProvider {
        self.cached_http_provider.clone()
    }

    /// Subscribe to new block numbers.
    pub fn subscribe_blocks(&self) -> broadcast::Receiver<u64> {
        self.block_tx.subscribe()
    }

    /// Start background block subscription via WS newHeads.
    pub fn start_block_subscription(self: &Arc<Self>) {
        let this = Arc::clone(self);
        tokio::spawn(async move {
            loop {
                match this.run_ws_block_loop().await {
                    Ok(()) => {
                        warn!("WS block subscription ended, reconnecting in 2s...");
                    }
                    Err(e) => {
                        warn!(error = %e, "WS block subscription failed, reconnecting in 2s...");
                    }
                }
                tokio::time::sleep(tokio::time::Duration::from_secs(2)).await;
            }
        });

        // Background baseFee refresh every 2s
        let this2 = Arc::clone(self);
        tokio::spawn(async move {
            let mut interval = tokio::time::interval(tokio::time::Duration::from_secs(2));
            loop {
                interval.tick().await;
                if let Err(e) = this2.refresh_base_fee().await {
                    debug!(error = %e, "baseFee refresh failed");
                }
            }
        });
    }

    /// WS subscription loop for newHeads.
    async fn run_ws_block_loop(&self) -> Result<()> {
        let ws_provider = ProviderBuilder::new().connect(&self.ws_url).await?;

        info!("WS connected for block subscription");

        let sub = ws_provider.subscribe_blocks().await?;
        let mut stream = sub.into_stream();

        use futures_util::StreamExt;
        while let Some(block) = stream.next().await {
            let block_num = block.number;

            // Update baseFee from header
            if let Some(base_fee) = block.base_fee_per_gas {
                self.set_base_fee(U256::from(base_fee));
            }

            let _ = self.block_tx.send(block_num);
        }

        Ok(())
    }

    /// Refresh baseFee from latest block header via HTTP.
    async fn refresh_base_fee(&self) -> Result<()> {
        let provider = self.http_provider();
        let block = provider
            .get_block_by_number(alloy::eips::BlockNumberOrTag::Latest)
            .await?;

        if let Some(block) = block {
            if let Some(base_fee) = block.header.base_fee_per_gas {
                self.set_base_fee(U256::from(base_fee));
            }
        }

        Ok(())
    }

    /// Get the latest block number.
    pub async fn get_block_number(&self) -> Result<u64> {
        Ok(self.http_provider().get_block_number().await?)
    }

    /// Get native token (AVAX) balance.
    pub async fn get_balance(&self, addr: Address) -> Result<U256> {
        Ok(self.http_provider().get_balance(addr).await?)
    }

    /// Get current base fee.
    pub fn last_base_fee(&self) -> U256 {
        *self.last_base_fee.read()
    }

    /// Update base fee from block header.
    pub fn set_base_fee(&self, fee: U256) {
        *self.last_base_fee.write() = fee;
    }

    /// Initialize nonce from chain (called once on first tx).
    pub async fn init_nonce(&self) -> Result<u64> {
        let count = self
            .http_provider()
            .get_transaction_count(self.wallet_address)
            .await?;
        self.nonce.store(count, Ordering::SeqCst);
        *self.nonce_initialized.write() = true;
        info!(nonce = count, "Nonce initialized from chain");
        Ok(count)
    }

    /// Get and increment nonce (local management).
    pub async fn get_next_nonce(&self) -> Result<u64> {
        if !*self.nonce_initialized.read() {
            self.init_nonce().await?;
        }
        Ok(self.nonce.fetch_add(1, Ordering::SeqCst))
    }

    /// Resync nonce from chain (after error).
    pub async fn resync_nonce(&self) -> Result<()> {
        let count = self
            .http_provider()
            .get_transaction_count(self.wallet_address)
            .await?;
        self.nonce.store(count, Ordering::SeqCst);
        warn!(nonce = count, "Nonce resynced from chain");
        Ok(())
    }

    /// Simulate a contract call (eth_call) — free, no gas consumed.
    /// Sets `from` to wallet address so contract sees correct msg.sender
    /// (required for flash loan execution simulation).
    pub async fn simulate_call(&self, to: Address, data: Bytes) -> Result<Bytes> {
        self.simulate_call_with_gas(to, data, 0).await
    }

    /// Simulate a contract call with explicit gas limit (eth_call).
    /// gas_limit=0 means use default (block gas limit).
    pub async fn simulate_call_with_gas(
        &self,
        to: Address,
        data: Bytes,
        gas_limit: u64,
    ) -> Result<Bytes> {
        let mut tx = TransactionRequest::default().to(to).input(data.into());

        // Set from address so contract sees correct msg.sender
        if self.wallet_address != Address::ZERO {
            tx = tx.from(self.wallet_address);
        }

        if gas_limit > 0 {
            tx = tx.gas_limit(gas_limit);
        }

        let result = self.http_provider().call(tx).await?;
        Ok(result)
    }

    /// Send a signed EIP-1559 transaction. Returns tx hash.
    pub async fn send_eip1559_tx(
        &self,
        to: Address,
        data: Bytes,
        gas_limit: u64,
        value: U256,
    ) -> Result<FixedBytes<32>> {
        ensure_open()?;
        let provider = self
            .cached_wallet_provider
            .as_ref()
            .ok_or_else(|| eyre::eyre!("No wallet configured — cannot send transactions"))?;

        let nonce = self.get_next_nonce().await?;
        let base_fee = self.last_base_fee();
        let tip_cap = U256::from(2_000_000_000u64); // 2 gwei min tip
        let fee_cap = base_fee * U256::from(2u64) + tip_cap;

        // Cap at max gas price
        let max_fee = U256::from(self.max_gas_gwei) * U256::from(1_000_000_000u64);
        let fee_cap = fee_cap.min(max_fee);

        // Check balance
        let balance = self.get_balance(self.wallet_address).await?;
        let gas_cost = U256::from(gas_limit) * fee_cap + value;
        if balance < gas_cost {
            // Roll back nonce increment, but guard against underflow
            let _ = self
                .nonce
                .fetch_update(Ordering::SeqCst, Ordering::SeqCst, |n| {
                    Some(n.saturating_sub(1))
                });
            return Err(eyre::eyre!(
                "Insufficient AVAX: balance={}, needed={}",
                balance,
                gas_cost
            ));
        }

        let tx = TransactionRequest::default()
            .to(to)
            .input(data.into())
            .nonce(nonce)
            .gas_limit(gas_limit)
            .max_fee_per_gas(fee_cap.to::<u128>())
            .max_priority_fee_per_gas(tip_cap.to::<u128>());

        let pending = provider.send_transaction(tx).await?;
        let tx_hash = *pending.tx_hash();

        info!(
            tx = %tx_hash,
            nonce = nonce,
            gas_limit = gas_limit,
            "Transaction sent"
        );

        Ok(tx_hash)
    }

    /// Notify subscribers about a new block.
    pub fn notify_block(&self, block_num: u64) {
        let _ = self.block_tx.send(block_num);
    }

    /// Check if we have a signer configured (not dry-run mode).
    pub fn has_signer(&self) -> bool {
        self.signer.is_some()
    }

    /// Get the HTTP RPC URL (for raw provider construction).
    pub fn http_url(&self) -> &str {
        &self.http_url
    }
}
