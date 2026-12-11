use alloy::network::EthereumWallet;
use alloy::primitives::{Address, Bytes, FixedBytes, U256};
use alloy::providers::{DynProvider, Provider, ProviderBuilder};
use alloy::rpc::types::TransactionRequest;
use alloy::signers::local::PrivateKeySigner;
use alloy::sol;
use alloy::sol_types::SolCall;
use alloy::transports::ipc::IpcConnect;
use eyre::Result;
use parking_lot::RwLock;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use tokio::sync::broadcast;
use tracing::{debug, info, warn};

use crate::config::AppConfig;

use crate::txgate::{ensure_open, GatedSigner};

// Solidity type bindings via alloy::sol! macro

sol! {
    /// Multicall3 aggregate3 interface
    struct Call3 {
        address target;
        bool allowFailure;
        bytes callData;
    }

    struct MulticallResult {
        bool success;
        bytes returnData;
    }

    function aggregate3(Call3[] calldata calls) external payable returns (MulticallResult[] memory returnData);

    /// SonicFlashBot.scanReserves return type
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

    /// SonicFlashBot.scanReserves
    function scanReserves(uint256[] calldata indices) external view returns (ContractReserveData[] memory results);

    /// SonicFlashBot.getPoolCount
    function getPoolCount() external view returns (uint256);

    /// SonicFlashBot.getPoolBatch — PoolInfo struct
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

    /// SonicFlashBot.getPoolBatch
    function getPoolBatch(uint256[] calldata indices) external view returns (ContractPoolInfo[] memory infos);

    /// V2 pair getReserves
    function getReserves() external view returns (uint112 reserve0, uint112 reserve1, uint32 blockTimestampLast);
}

sol! {
    /// ERC20 balanceOf
    function balanceOf(address account) external view returns (uint256);
    /// ERC20 decimals
    function decimals() external view returns (uint8);
}

// Pool Registration ABI (SonicFlashBot.registerPool/registerPoolBatch)
sol! {
    /// Matches SonicFlashBot.PoolInfo struct for registration
    struct RegisterPoolInfo {
        address pool;
        uint8 poolType;
        address token0;
        address token1;
        uint8 decimals0;
        uint8 decimals1;
        uint24 fee;
        bool active;
    }

    function registerPool(RegisterPoolInfo calldata info) external;
    function registerPoolBatch(RegisterPoolInfo[] calldata infos) external;
}

// Factory Discovery ABI
sol! {
    /// V2/Solidly factory
    function allPairsLength() external view returns (uint256);
    function allPairs(uint256 index) external view returns (address pair);

    /// Pool token queries
    function token0() external view returns (address);
    function token1() external view returns (address);

    /// Solidly pool queries
    function stable() external view returns (bool);
    #[sol(rename = "fee")]
    function poolFee() external view returns (uint256);

    /// V3 factory
    function getPool(address tokenA, address tokenB, uint24 fee) external view returns (address pool);

    /// Ramses CL factory — uses int24 tickSpacing instead of uint24 fee
    function getPool(address tokenA, address tokenB, int24 tickSpacing) external view returns (address pool);

    /// Algebra factory
    function poolByPair(address tokenA, address tokenB) external view returns (address pool);

    /// Algebra globalState (for dynamic fee)
    function globalState() external view returns (uint160 price, int24 tick, uint16 lastFee, uint8 pluginConfig, uint16 communityFee, bool unlocked);
}

/// Multicall3 universal address (same on all EVM chains).
const MULTICALL3_ADDRESS: Address = Address::new([
    0xca, 0x11, 0xbd, 0xe0, 0x59, 0x77, 0xb3, 0x63, 0x11, 0x67, 0x02, 0x88, 0x62, 0xbE, 0x2a, 0x17,
    0x39, 0x76, 0xCA, 0x11,
]);

/// EVM client for Sonic chain (chain ID 146).
///
/// Three transports:
/// - **IPC** (primary): fastest path for simulations and TX sends
/// - **WebSocket**: for block subscriptions (newHeads) and event subscriptions
/// - **HTTP**: fallback for all RPC calls when IPC/WS unavailable
///
/// DAG-aware block subscription: blocks may arrive out of order on Sonic.
pub struct EvmClient {
    pub wallet_address: Address,
    pub chain_id: u64,
    pub contract_addr: Address,

    /// Current base fee (updated from block headers)
    last_base_fee: RwLock<U256>,

    /// Block number broadcast channel
    block_tx: broadcast::Sender<u64>,

    /// Local nonce management (fire-and-forget pattern)
    nonce: AtomicU64,
    nonce_initialized: RwLock<bool>,
    /// Mutex used to serialize first-time nonce initialization (prevents race on startup).
    nonce_init_lock: tokio::sync::Mutex<bool>,

    /// Highest block number seen (DAG-aware — may not be sequential)
    highest_block: AtomicU64,

    /// Configuration
    max_gas_gwei: u64,
    gas_tip_cap_gwei: u64,
    scan_batch_size: usize,
    scan_concurrency: usize,

    /// Transport URLs / paths
    ipc_path: String,
    ws_url: String,
    http_url: String,

    /// Wallet signing
    signer: Option<PrivateKeySigner>,
    wallet: Option<EthereumWallet>,

    /// Cached IPC provider (fastest — used for simulations and TX sends).
    /// None if IPC path is not configured or connection failed.
    cached_ipc_provider: RwLock<Option<DynProvider>>,

    /// Cached HTTP provider (fallback — always available).
    cached_http_provider: DynProvider,

    /// Cached wallet-equipped provider for sending signed transactions.
    /// Uses IPC transport when available, HTTP otherwise.
    cached_wallet_provider: RwLock<Option<DynProvider>>,

    /// wS/USDC V2 pool address for price lookup (configurable)
    ws_usdc_pool: RwLock<Option<Address>>,
    /// True if wS is token0 in the wS/USDC pool (set together with ws_usdc_pool).
    ws_is_token0: RwLock<bool>,
}

impl EvmClient {
    /// Create a new Sonic EVM client from config.
    ///
    /// Initializes IPC (primary), HTTP (fallback), and prepares WS URL for subscriptions.
    /// IPC provider is created lazily on first use to avoid blocking startup if IPC
    /// socket is not yet available.
    pub async fn new(config: &AppConfig) -> Result<Arc<Self>> {
        let (signer, wallet, wallet_address) = if !config.executor.wallet_private_key.is_empty() {
            let s: PrivateKeySigner = config
                .executor
                .wallet_private_key
                .parse()
                .map_err(|e| eyre::eyre!("Failed to parse wallet private key: {}", e))?;
            let addr = s.address();
            let w = EthereumWallet::from(GatedSigner(s.clone()));
            (Some(s), Some(w), addr)
        } else {
            (None, None, Address::ZERO)
        };

        let contract_addr: Address = config.executor.contract_address.parse().map_err(|e| {
            eyre::eyre!(
                "Invalid contract address '{}': {}",
                config.executor.contract_address,
                e
            )
        })?;

        let (block_tx, _) = broadcast::channel(256);

        // Create persistent HTTP provider (always available as fallback)
        let http_url_parsed: reqwest::Url = config.chain.http_rpc_url.parse().map_err(|e| {
            eyre::eyre!(
                "Invalid HTTP RPC URL '{}': {}",
                config.chain.http_rpc_url,
                e
            )
        })?;

        let cached_http_provider = ProviderBuilder::new()
            .connect_http(http_url_parsed.clone())
            .erased();

        // Try to create IPC provider (best-effort — will retry later if unavailable)
        let cached_ipc_provider = if !config.chain.ipc_path.is_empty() {
            match ProviderBuilder::new()
                .connect_ipc(IpcConnect::from(config.chain.ipc_path.clone()))
                .await
            {
                Ok(p) => {
                    info!(path = %config.chain.ipc_path, "IPC provider connected");
                    Some(p.erased())
                }
                Err(e) => {
                    warn!(
                        path = %config.chain.ipc_path,
                        error = %e,
                        "IPC provider failed to connect, will use HTTP fallback"
                    );
                    None
                }
            }
        } else {
            None
        };

        // Create wallet provider (IPC preferred, HTTP fallback)
        let cached_wallet_provider = if let Some(ref w) = wallet {
            if let Some(ref _ipc) = cached_ipc_provider {
                // Try IPC-based wallet provider
                match ProviderBuilder::new()
                    .wallet(w.clone())
                    .connect_ipc(IpcConnect::from(config.chain.ipc_path.clone()))
                    .await
                {
                    Ok(p) => Some(p.erased()),
                    Err(_) => {
                        // Fallback to HTTP wallet provider
                        Some(
                            ProviderBuilder::new()
                                .wallet(w.clone())
                                .connect_http(http_url_parsed)
                                .erased(),
                        )
                    }
                }
            } else {
                Some(
                    ProviderBuilder::new()
                        .wallet(w.clone())
                        .connect_http(http_url_parsed)
                        .erased(),
                )
            }
        } else {
            None
        };

        let client = Arc::new(Self {
            wallet_address,
            chain_id: config.chain.chain_id,
            contract_addr,
            last_base_fee: RwLock::new(U256::from(1_000_000_000u64)), // 1 gwei default (Sonic-specific)
            block_tx,
            nonce: AtomicU64::new(0),
            nonce_initialized: RwLock::new(false),
            nonce_init_lock: tokio::sync::Mutex::new(false),
            highest_block: AtomicU64::new(0),
            max_gas_gwei: config.executor.max_gas_gwei,
            gas_tip_cap_gwei: config.executor.gas_tip_cap_gwei,
            scan_batch_size: config.scanner.scan_batch_size as usize,
            scan_concurrency: config.scanner.scan_concurrency as usize,
            ipc_path: config.chain.ipc_path.clone(),
            ws_url: config.chain.ws_rpc_url.clone(),
            http_url: config.chain.http_rpc_url.clone(),
            signer,
            wallet,
            cached_ipc_provider: RwLock::new(cached_ipc_provider),
            cached_http_provider,
            cached_wallet_provider: RwLock::new(cached_wallet_provider),
            ws_usdc_pool: RwLock::new(None),
            ws_is_token0: RwLock::new(true),
        });

        Ok(client)
    }

    // Provider Access

    /// Get the fastest available provider (IPC > HTTP).
    /// Used for simulations and calls that need lowest latency.
    fn fast_provider(&self) -> DynProvider {
        if let Some(ref ipc) = *self.cached_ipc_provider.read() {
            return ipc.clone();
        }
        self.cached_http_provider.clone()
    }

    /// Get the HTTP provider (cheap clone — internally Arc'd).
    pub fn http_provider(&self) -> DynProvider {
        self.cached_http_provider.clone()
    }

    /// Try to reconnect IPC provider (called periodically if IPC is down).
    pub async fn try_reconnect_ipc(&self) -> bool {
        if self.ipc_path.is_empty() {
            return false;
        }

        // Already connected
        if self.cached_ipc_provider.read().is_some() {
            return true;
        }

        match ProviderBuilder::new()
            .connect_ipc(IpcConnect::from(self.ipc_path.clone()))
            .await
        {
            Ok(p) => {
                *self.cached_ipc_provider.write() = Some(p.erased());
                info!(path = %self.ipc_path, "IPC provider reconnected");

                // Also reconnect wallet provider via IPC
                if let Some(ref w) = self.wallet {
                    if let Ok(wp) = ProviderBuilder::new()
                        .wallet(w.clone())
                        .connect_ipc(IpcConnect::from(self.ipc_path.clone()))
                        .await
                    {
                        *self.cached_wallet_provider.write() = Some(wp.erased());
                    }
                }
                true
            }
            Err(e) => {
                debug!(error = %e, "IPC reconnect failed");
                false
            }
        }
    }

    // Block Subscription (DAG-aware)

    /// Subscribe to new block numbers.
    pub fn subscribe_blocks(&self) -> broadcast::Receiver<u64> {
        self.block_tx.subscribe()
    }

    /// Get the highest block number seen.
    pub fn highest_block(&self) -> u64 {
        self.highest_block.load(Ordering::Relaxed)
    }

    /// Start background block subscription via WS newHeads.
    ///
    /// DAG-aware: blocks may arrive out of order on Sonic.
    /// We broadcast ALL block numbers (even if lower than previous)
    /// so that the block loop can process events from that block.
    /// The highest_block counter only moves forward.
    pub fn start_block_subscription(self: &Arc<Self>) {
        let this = Arc::clone(self);
        tokio::spawn(async move {
            loop {
                match this.run_ws_block_loop().await {
                    Ok(()) => {
                        warn!("WS block subscription ended, reconnecting in 2s");
                    }
                    Err(e) => {
                        warn!(error = %e, "WS block subscription failed, reconnecting in 2s");
                    }
                }
                tokio::time::sleep(tokio::time::Duration::from_secs(2)).await;
            }
        });

        // Background baseFee refresh every 2s (redundant with block headers, but catches gaps)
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

        // Background IPC reconnect every 10s (if IPC is configured but disconnected)
        if !self.ipc_path.is_empty() {
            let this3 = Arc::clone(self);
            tokio::spawn(async move {
                let mut interval = tokio::time::interval(tokio::time::Duration::from_secs(10));
                loop {
                    interval.tick().await;
                    this3.try_reconnect_ipc().await;
                }
            });
        }
    }

    /// Internal WS block subscription loop.
    async fn run_ws_block_loop(&self) -> Result<()> {
        let ws_provider = ProviderBuilder::new()
            .connect(&self.ws_url)
            .await
            .map_err(|e| eyre::eyre!("WS connect for blocks failed: {}", e))?;

        info!("WS connected for block subscription");

        let sub = ws_provider
            .subscribe_blocks()
            .await
            .map_err(|e| eyre::eyre!("subscribe_blocks failed: {}", e))?;
        let mut stream = sub.into_stream();

        use futures_util::StreamExt;
        while let Some(block) = stream.next().await {
            let block_num = block.number;

            // Update baseFee from header
            if let Some(base_fee) = block.base_fee_per_gas {
                self.set_base_fee(U256::from(base_fee));
            }

            // DAG-aware: update highest block (only moves forward)
            let _ = self.highest_block.fetch_max(block_num, Ordering::Relaxed);

            // Broadcast to all listeners (even if out-of-order)
            let _ = self.block_tx.send(block_num);

            debug!(block = block_num, "New block header received");
        }

        Ok(())
    }

    // Base Fee

    /// Get current base fee estimate.
    pub fn last_base_fee(&self) -> U256 {
        *self.last_base_fee.read()
    }

    /// Update base fee.
    pub fn set_base_fee(&self, fee: U256) {
        *self.last_base_fee.write() = fee;
    }

    /// Refresh baseFee from latest block header via HTTP.
    async fn refresh_base_fee(&self) -> Result<()> {
        let provider = self.http_provider();
        let block = provider
            .get_block_by_number(alloy::eips::BlockNumberOrTag::Latest)
            .await
            .map_err(|e| eyre::eyre!("get latest block for baseFee: {}", e))?;

        if let Some(block) = block {
            if let Some(base_fee) = block.header.base_fee_per_gas {
                self.set_base_fee(U256::from(base_fee));
            }
        }

        Ok(())
    }

    /// Get current base fee with fallback to 1 gwei (Sonic-specific default).
    pub fn get_base_fee(&self) -> U256 {
        let fee = self.last_base_fee();
        if fee.is_zero() {
            U256::from(1_000_000_000u64) // 1 gwei fallback
        } else {
            fee
        }
    }

    // Nonce Management

    /// Initialize nonce from chain (called once before first TX).
    /// Fetches the on-chain transaction count and stores it atomically.
    /// Does NOT update nonce_initialized — callers that own the nonce_init_lock do that.
    pub async fn init_nonce(&self) -> Result<u64> {
        // Use "pending" block tag to include in-flight (submitted but not yet mined)
        // transactions in the nonce count. Using "latest" would return the mined nonce,
        // causing nonce collisions when we have pending TXs in the mempool.
        let count = self
            .http_provider()
            .get_transaction_count(self.wallet_address)
            .block_id(alloy::eips::BlockNumberOrTag::Pending.into())
            .await
            .map_err(|e| eyre::eyre!("get nonce for {}: {}", self.wallet_address, e))?;
        self.nonce.store(count, Ordering::SeqCst);
        *self.nonce_initialized.write() = true;
        info!(
            nonce = count,
            "Nonce initialized from chain (pending block)"
        );
        Ok(count)
    }

    /// Get and increment nonce (local management for fire-and-forget).
    ///
    /// Uses a tokio::Mutex to serialize initialization so only one concurrent caller
    /// fetches the nonce from chain — all others wait until it is ready.
    pub async fn get_next_nonce(&self) -> Result<u64> {
        {
            let mut guard = self.nonce_init_lock.lock().await;
            if !*guard {
                self.init_nonce().await?;
                *guard = true;
            }
        }
        Ok(self.nonce.fetch_add(1, Ordering::SeqCst))
    }

    /// Resync nonce from chain (after nonce-related errors).
    /// Uses "pending" block tag to capture in-flight TX nonces.
    pub async fn resync_nonce(&self) -> Result<()> {
        let count = self
            .http_provider()
            .get_transaction_count(self.wallet_address)
            .block_id(alloy::eips::BlockNumberOrTag::Pending.into())
            .await
            .map_err(|e| eyre::eyre!("resync nonce for {}: {}", self.wallet_address, e))?;
        self.nonce.store(count, Ordering::SeqCst);
        warn!(nonce = count, "Nonce resynced from chain (pending block)");
        Ok(())
    }

    // Basic RPC Methods

    /// Get the latest block number.
    pub async fn get_block_number(&self) -> Result<u64> {
        self.http_provider()
            .get_block_number()
            .await
            .map_err(|e| eyre::eyre!("get_block_number: {}", e))
    }

    /// Get native token (S) balance.
    pub async fn get_balance(&self, addr: Address) -> Result<U256> {
        self.http_provider()
            .get_balance(addr)
            .await
            .map_err(|e| eyre::eyre!("get_balance for {}: {}", addr, e))
    }

    /// Check if we have a signer configured (not dry-run mode).
    pub fn has_signer(&self) -> bool {
        self.signer.is_some()
    }

    // Simulation / eth_call (via IPC — fastest)

    /// Read-only eth_call (multicall, reserve scans, balance checks).
    /// Does NOT set gas price — avoids "insufficient funds" errors when wallet is low.
    /// Sets `from` to wallet address so contract sees correct msg.sender.
    /// Timeout: 2 seconds.
    pub async fn eth_call(&self, to: Address, data: Bytes) -> Result<Bytes> {
        self.eth_call_inner(to, data, 0, false).await
    }

    /// Simulate a contract call with explicit gas limit (read-only, no gas price).
    /// gas_limit=0 means use default (block gas limit).
    pub async fn eth_call_with_gas(
        &self,
        to: Address,
        data: Bytes,
        gas_limit: u64,
    ) -> Result<Bytes> {
        self.eth_call_inner(to, data, gas_limit, false).await
    }

    /// Realistic simulation for execution (executeWithoutCheck, etc.).
    /// Sets gas price so contract's gas-price-dependent logic sees real values.
    /// Use this ONLY for final pre-execution simulation, not for reserve scans.
    pub async fn eth_call_realistic(
        &self,
        to: Address,
        data: Bytes,
        gas_limit: u64,
    ) -> Result<Bytes> {
        self.eth_call_inner(to, data, gas_limit, true).await
    }

    /// Internal eth_call implementation.
    /// `realistic_gas_price`: if true, sets maxFeePerGas based on current base fee
    /// so contract gas-price checks produce accurate results. This requires the
    /// `from` wallet to have sufficient balance for gas * price (node validates this).
    /// If false, gas price is left at zero — free for any wallet balance.
    async fn eth_call_inner(
        &self,
        to: Address,
        data: Bytes,
        gas_limit: u64,
        realistic_gas_price: bool,
    ) -> Result<Bytes> {
        let mut tx = TransactionRequest::default().to(to).input(data.into());

        if self.wallet_address != Address::ZERO {
            tx = tx.from(self.wallet_address);
        }

        if gas_limit > 0 {
            tx = tx.gas_limit(gas_limit);
        }

        if realistic_gas_price {
            // Set realistic gas price so contract's gas price checks pass in simulation.
            // Without this, eth_call runs with gasPrice=0 which bypasses GasPriceTooHigh
            // checks and produces inaccurate profit estimates.
            let base_fee = self.get_base_fee();
            let tip = U256::from(1_000_000_000u64); // 1 gwei tip
            let fee_cap = base_fee * U256::from(2u64) + tip;
            tx = tx
                .max_fee_per_gas(fee_cap.to::<u128>())
                .max_priority_fee_per_gas(tip.to::<u128>());
        }

        let provider = self.fast_provider();

        // Use "latest" (last mined block) — NOT "pending".
        // "pending" includes our own in-flight TXs which shift reserves and create
        // phantom profit (sim shows $0.004 but real execution gets $0.00002).
        // "latest" gives stable, reproducible state that matches what our TX will see
        // when mined in the NEXT block (current block state + our TX).
        let result = tokio::time::timeout(
            tokio::time::Duration::from_secs(2),
            provider.call(tx).block(alloy::eips::BlockId::latest()),
        )
        .await
        .map_err(|_| eyre::eyre!("eth_call timed out after 2s"))?
        .map_err(|e| eyre::eyre!("eth_call failed: {}", e))?;

        Ok(result)
    }

    // Transaction Sending (fire-and-forget via IPC)

    /// Send a raw signed transaction via IPC (fire-and-forget).
    /// Returns tx hash immediately without waiting for receipt.
    pub async fn send_raw_transaction(&self, signed_tx: Bytes) -> Result<FixedBytes<32>> {
        ensure_open()?;
        let provider = self.fast_provider();

        let pending = tokio::time::timeout(
            tokio::time::Duration::from_secs(5),
            provider.send_raw_transaction(&signed_tx),
        )
        .await
        .map_err(|_| eyre::eyre!("send_raw_transaction timed out after 5s"))?
        .map_err(|e| eyre::eyre!("send_raw_transaction failed: {}", e))?;

        let tx_hash = *pending.tx_hash();
        Ok(tx_hash)
    }

    /// Send a signed EIP-1559 transaction. Returns tx hash.
    /// Gas parameters: gasFeeCap = baseFee * 2 + tipCap, capped at max_gas_gwei.
    pub async fn send_eip1559_tx(
        &self,
        to: Address,
        data: Bytes,
        gas_limit: u64,
        _value: U256,
    ) -> Result<FixedBytes<32>> {
        ensure_open()?;
        let provider = {
            let guard = self.cached_wallet_provider.read();
            guard
                .as_ref()
                .ok_or_else(|| eyre::eyre!("No wallet configured — cannot send transactions"))?
                .clone()
        };

        let nonce = self.get_next_nonce().await?;
        let base_fee = self.get_base_fee();
        let tip_cap = U256::from(self.gas_tip_cap_gwei) * U256::from(1_000_000_000u64);
        let fee_cap = base_fee * U256::from(2u64) + tip_cap;

        // Cap at max gas price
        let max_fee = U256::from(self.max_gas_gwei) * U256::from(1_000_000_000u64);
        let fee_cap = fee_cap.min(max_fee);
        // EIP-1559 requires tip_cap <= fee_cap. Enforce after capping fee_cap.
        let tip_cap = tip_cap.min(fee_cap);

        let tx = TransactionRequest::default()
            .to(to)
            .input(data.into())
            .nonce(nonce)
            .gas_limit(gas_limit)
            .max_fee_per_gas(fee_cap.to::<u128>())
            .max_priority_fee_per_gas(tip_cap.to::<u128>());

        let pending = tokio::time::timeout(
            tokio::time::Duration::from_secs(5),
            provider.send_transaction(tx),
        )
        .await
        .map_err(|_| eyre::eyre!("send_transaction timed out after 5s"))?
        // Do NOT roll back nonce on send failure.
        // Rolling back is unsafe in concurrent usage: another goroutine may have
        // already fetched and used the next nonce, causing the rollback to corrupt
        // the counter. Background resync (triggered in executor.rs) will fix the nonce.
        .map_err(|e| eyre::eyre!("send_transaction failed: {}", e))?;

        let tx_hash = *pending.tx_hash();

        info!(
            tx = %tx_hash,
            nonce = nonce,
            gas_limit = gas_limit,
            fee_cap_gwei = fee_cap.to::<u128>() / 1_000_000_000,
            "Transaction sent (fire-and-forget)"
        );

        Ok(tx_hash)
    }

    /// Send a signed EIP-1559 transaction with explicit gas parameters.
    /// Used for competitive backrun TXs where gas must outbid the victim TX.
    /// tip_wei and fee_cap_wei are in wei (not gwei).
    pub async fn send_eip1559_tx_with_gas(
        &self,
        to: Address,
        data: Bytes,
        gas_limit: u64,
        tip_wei: u128,
        fee_cap_wei: u128,
    ) -> Result<FixedBytes<32>> {
        ensure_open()?;
        let provider = {
            let guard = self.cached_wallet_provider.read();
            guard
                .as_ref()
                .ok_or_else(|| eyre::eyre!("No wallet configured — cannot send transactions"))?
                .clone()
        };

        let nonce = self.get_next_nonce().await?;

        // Enforce tip <= fee_cap per EIP-1559 for competitive backrun TXs.
        let max_fee_cap = U256::from(self.max_gas_gwei) * U256::from(1_000_000_000u64);
        let fee_cap_capped = U256::from(fee_cap_wei).min(max_fee_cap);
        let tip_capped = U256::from(tip_wei).min(fee_cap_capped);
        let fee_cap_wei_final = fee_cap_capped.to::<u128>();
        let tip_wei_final = tip_capped.to::<u128>();

        let tx = TransactionRequest::default()
            .to(to)
            .input(data.into())
            .nonce(nonce)
            .gas_limit(gas_limit)
            .max_fee_per_gas(fee_cap_wei_final)
            .max_priority_fee_per_gas(tip_wei_final);

        let pending = tokio::time::timeout(
            tokio::time::Duration::from_secs(5),
            provider.send_transaction(tx),
        )
        .await
        .map_err(|_| eyre::eyre!("send_transaction timed out after 5s"))?
        // Do NOT roll back nonce on send failure.
        // Background resync handles nonce recovery without corruption risk.
        .map_err(|e| eyre::eyre!("send_transaction failed: {}", e))?;

        let tx_hash = *pending.tx_hash();

        info!(
            tx = %tx_hash,
            nonce = nonce,
            gas_limit = gas_limit,
            tip_gwei = tip_wei_final / 1_000_000_000,
            fee_cap_gwei = fee_cap_wei_final / 1_000_000_000,
            "Backrun TX sent (competitive gas)"
        );

        Ok(tx_hash)
    }

    // Pool Registration (SonicFlashBot.registerPool/registerPoolBatch)

    /// Register a batch of pools in the SonicFlashBot contract.
    /// Uses registerPoolBatch() for batches > 1, registerPool() for single.
    /// Returns the TX hash.
    pub async fn register_pool_batch(
        &self,
        contract: Address,
        pools: Vec<RegisterPoolInfo>,
    ) -> Result<alloy::primitives::FixedBytes<32>> {
        use alloy::sol_types::SolCall;

        let calldata = if pools.len() == 1 {
            registerPoolCall {
                info: pools.into_iter().next().unwrap(),
            }
            .abi_encode()
        } else {
            registerPoolBatchCall { infos: pools }.abi_encode()
        };

        // Gas: ~150K per pool + 100K base overhead, capped at 8M
        let pool_count = calldata.len() as u64 / 256; // rough: each pool ~256 bytes encoded
        let pool_count = pool_count.max(1);
        let estimated_gas = 100_000 + 150_000 * pool_count;
        let gas_limit = estimated_gas.min(8_000_000).max(300_000);

        self.send_eip1559_tx(
            contract,
            Bytes::from(calldata),
            gas_limit,
            alloy::primitives::U256::ZERO,
        )
        .await
    }

    // Multicall3 Batching

    /// Execute a batch of calls via Multicall3 aggregate3.
    /// Each call is (target, allowFailure, calldata).
    /// Returns Vec<(success, returnData)>.
    /// Timeout: 5 seconds.
    pub async fn multicall3(
        &self,
        calls: Vec<(Address, bool, Bytes)>,
    ) -> Result<Vec<(bool, Bytes)>> {
        if calls.is_empty() {
            return Ok(Vec::new());
        }

        let mc_calls: Vec<Call3> = calls
            .into_iter()
            .map(|(target, allow_failure, calldata)| Call3 {
                target,
                allowFailure: allow_failure,
                callData: calldata,
            })
            .collect();

        let calldata = aggregate3Call { calls: mc_calls }.abi_encode();

        let result = tokio::time::timeout(
            tokio::time::Duration::from_secs(5),
            self.eth_call(MULTICALL3_ADDRESS, Bytes::from(calldata)),
        )
        .await
        .map_err(|_| eyre::eyre!("multicall3 timed out after 5s"))?
        .map_err(|e| eyre::eyre!("multicall3 call failed: {}", e))?;

        // Decode aggregate3 return: MulticallResult[]
        let decoded = aggregate3Call::abi_decode_returns(&result)
            .map_err(|e| eyre::eyre!("multicall3 decode failed: {}", e))?;

        Ok(decoded
            .into_iter()
            .map(|r| (r.success, r.returnData))
            .collect())
    }

    // Contract-Specific Methods

    /// Scan reserves for a batch of pool indices via SonicFlashBot.scanReserves.
    /// Uses Multicall3 batching with configurable batch size and concurrency.
    /// Timeout: 5 seconds per batch.
    ///
    /// Returns decoded ReserveData for each index.
    pub async fn scan_reserves(&self, indices: &[u64]) -> Result<Vec<ContractReserveData>> {
        if indices.is_empty() {
            return Ok(Vec::new());
        }

        // Split indices into batches of scan_batch_size
        let batches: Vec<&[u64]> = indices.chunks(self.scan_batch_size).collect();

        // Build Multicall3 calls: each batch is one scanReserves call to the contract
        let mut mc_calls: Vec<(Address, bool, Bytes)> = Vec::with_capacity(batches.len());

        for batch in &batches {
            let idx_u256: Vec<U256> = batch.iter().map(|&i| U256::from(i)).collect();
            let calldata = scanReservesCall { indices: idx_u256 }.abi_encode();
            mc_calls.push((self.contract_addr, true, Bytes::from(calldata)));
        }

        // Execute batches with concurrency limit
        let mut all_results: Vec<ContractReserveData> = Vec::with_capacity(indices.len());

        // Process in groups of scan_concurrency
        for chunk in mc_calls.chunks(self.scan_concurrency) {
            let results = tokio::time::timeout(
                tokio::time::Duration::from_secs(5),
                self.multicall3(chunk.to_vec()),
            )
            .await
            .map_err(|_| eyre::eyre!("scan_reserves multicall timed out after 5s"))?
            .map_err(|e| eyre::eyre!("scan_reserves multicall failed: {}", e))?;

            for (success, return_data) in results {
                if !success {
                    warn!("scanReserves batch call failed, skipping batch");
                    continue;
                }

                match scanReservesCall::abi_decode_returns(&return_data) {
                    Ok(decoded) => {
                        all_results.extend(decoded);
                    }
                    Err(e) => {
                        warn!(error = %e, "Failed to decode scanReserves result, skipping batch");
                    }
                }
            }
        }

        Ok(all_results)
    }

    /// Get pool count from SonicFlashBot.getPoolCount().
    pub async fn get_pool_count(&self) -> Result<u64> {
        let calldata = getPoolCountCall {}.abi_encode();

        let result = tokio::time::timeout(
            tokio::time::Duration::from_secs(5),
            self.eth_call(self.contract_addr, Bytes::from(calldata)),
        )
        .await
        .map_err(|_| eyre::eyre!("getPoolCount timed out"))?
        .map_err(|e| eyre::eyre!("getPoolCount failed: {}", e))?;

        let decoded = getPoolCountCall::abi_decode_returns(&result)
            .map_err(|e| eyre::eyre!("getPoolCount decode failed: {}", e))?;

        Ok(decoded.to::<u64>())
    }

    /// Load pool info in batches from SonicFlashBot.getPoolBatch().
    /// Loads pools with indices [from..from+count).
    /// Timeout: 30 seconds for the full load.
    pub async fn get_pool_batch(
        &self,
        from: u64,
        count: u64,
    ) -> Result<Vec<(u64, ContractPoolInfo)>> {
        if count == 0 {
            return Ok(Vec::new());
        }

        let indices: Vec<U256> = (from..from + count).map(U256::from).collect();

        // Split into batches
        let batch_size = self.scan_batch_size;
        let mut all_pools: Vec<(u64, ContractPoolInfo)> = Vec::with_capacity(count as usize);

        for chunk in indices.chunks(batch_size) {
            let calldata = getPoolBatchCall {
                indices: chunk.to_vec(),
            }
            .abi_encode();

            let result = tokio::time::timeout(
                tokio::time::Duration::from_secs(30),
                self.eth_call(self.contract_addr, Bytes::from(calldata)),
            )
            .await
            .map_err(|_| eyre::eyre!("getPoolBatch timed out after 30s"))?
            .map_err(|e| eyre::eyre!("getPoolBatch failed: {}", e))?;

            let decoded = getPoolBatchCall::abi_decode_returns(&result)
                .map_err(|e| eyre::eyre!("getPoolBatch decode failed: {}", e))?;

            for (i, pool_info) in decoded.into_iter().enumerate() {
                let idx = chunk
                    .get(i)
                    .map(|u: &U256| u.to::<u64>())
                    .unwrap_or(from + i as u64);
                all_pools.push((idx, pool_info));
            }
        }

        Ok(all_pools)
    }

    /// Get wS (wrapped Sonic) price in USD from V2 pool reserves.
    ///
    /// Uses the wS/USDC V2 pool. Calculates midpoint price from reserves.
    /// Falls back to 0 if pool is not set or reserves are empty.
    ///
    /// Returns price as Decimal-compatible string (e.g., "0.42").
    pub async fn get_sonic_price(&self) -> Result<rust_decimal::Decimal> {
        // Try to find the wS/USDC pool
        let pool_addr = {
            let guard = self.ws_usdc_pool.read();
            *guard
        };

        let pool_addr = match pool_addr {
            Some(addr) => addr,
            None => {
                // No pool configured — caller should set it after pool discovery
                return Ok(rust_decimal::Decimal::ZERO);
            }
        };

        // Call getReserves on the V2 pool
        let calldata = getReservesCall {}.abi_encode();

        let result = tokio::time::timeout(
            tokio::time::Duration::from_secs(2),
            self.eth_call(pool_addr, Bytes::from(calldata)),
        )
        .await
        .map_err(|_| eyre::eyre!("get_sonic_price: getReserves timed out"))?
        .map_err(|e| eyre::eyre!("get_sonic_price: getReserves failed: {}", e))?;

        let decoded = getReservesCall::abi_decode_returns(&result)
            .map_err(|e| eyre::eyre!("get_sonic_price: decode failed: {}", e))?;

        let r0 = U256::from(decoded.reserve0);
        let r1 = U256::from(decoded.reserve1);

        if r0.is_zero() || r1.is_zero() {
            return Ok(rust_decimal::Decimal::ZERO);
        }

        // Determine which reserve is wS and which is USDC.
        // wS has 18 decimals, USDC has 6 decimals.
        // Price = USDC_reserve / wS_reserve (adjusted for decimals).
        //
        // ws_is_token0 is set when the pool is registered via set_ws_usdc_pool,
        // based on the actual pool.token0 field (not an address comparison heuristic).
        let ws_is_token0 = *self.ws_is_token0.read();

        // Use Decimal arithmetic: integer division yields 0 when the wS price is below $1.
        let r0_dec = rust_decimal::Decimal::from_str_exact(&r0.to_string())
            .unwrap_or(rust_decimal::Decimal::ZERO);
        let r1_dec = rust_decimal::Decimal::from_str_exact(&r1.to_string())
            .unwrap_or(rust_decimal::Decimal::ZERO);

        if r0_dec.is_zero() || r1_dec.is_zero() {
            return Ok(rust_decimal::Decimal::ZERO);
        }

        // wS has 18 decimals, USDC has 6 decimals.
        // price_usd = (USDC_reserve / 10^6) / (wS_reserve / 10^18)
        //           = USDC_reserve * 10^12 / wS_reserve
        let scale_factor = rust_decimal::Decimal::from_str_exact("1000000000000")
            .unwrap_or(rust_decimal::Decimal::ONE); // 1e12

        let final_price = if ws_is_token0 {
            // token0 = wS (18d), token1 = USDC (6d)
            // price = r1 * 1e12 / r0
            (r1_dec * scale_factor) / r0_dec
        } else {
            // token0 = USDC (6d), token1 = wS (18d)
            // price = r0 * 1e12 / r1
            (r0_dec * scale_factor) / r1_dec
        };

        Ok(final_price)
    }

    /// Set the wS/USDC pool address for price lookups, along with the correct token ordering.
    /// `ws_is_token0`: true if wS (wrapped Sonic) is token0 in the pool.
    /// Called after pool discovery identifies the correct pool and token ordering.
    pub fn set_ws_usdc_pool(&self, pool_address: Address, ws_is_token0: bool) {
        *self.ws_usdc_pool.write() = Some(pool_address);
        *self.ws_is_token0.write() = ws_is_token0;
    }

    /// Query ERC20 balanceOf for a single token at a specific holder address.
    /// Uses IPC for lowest latency. Timeout: 1 second.
    pub async fn balance_of(&self, token: Address, holder: Address) -> Result<U256> {
        let calldata = balanceOfCall { account: holder }.abi_encode();
        let result = tokio::time::timeout(
            tokio::time::Duration::from_secs(1),
            self.eth_call(token, Bytes::from(calldata)),
        )
        .await
        .map_err(|_| eyre::eyre!("balanceOf timed out after 1s"))?
        .map_err(|e| eyre::eyre!("balanceOf({}, {}) failed: {}", token, holder, e))?;

        let balance = balanceOfCall::abi_decode_returns(&result)
            .map_err(|e| eyre::eyre!("balanceOf decode failed: {}", e))?;
        Ok(balance)
    }

    /// Batch-query ERC20 balanceOf for multiple (token, holder) pairs via Multicall3.
    /// Returns Vec<Option<U256>> — None for failed calls.
    pub async fn balance_of_batch(
        &self,
        queries: &[(Address, Address)],
    ) -> Result<Vec<Option<U256>>> {
        if queries.is_empty() {
            return Ok(Vec::new());
        }

        let calls: Vec<(Address, bool, Bytes)> = queries
            .iter()
            .map(|(token, holder)| {
                let calldata = balanceOfCall { account: *holder }.abi_encode();
                (*token, true, Bytes::from(calldata))
            })
            .collect();

        let results = self.multicall3(calls).await?;

        Ok(results
            .into_iter()
            .map(|(success, data)| {
                if success {
                    balanceOfCall::abi_decode_returns(&data).ok()
                } else {
                    None
                }
            })
            .collect())
    }

    /// Discover all tokens with flash loan liquidity in BEETS Vault.
    ///
    /// Collects ALL unique token addresses from all pools (token0 + token1),
    /// then batch-queries `balanceOf(token, BEETS_VAULT)` via Multicall3 in chunks of 100.
    /// Returns tokens where vault balance >= `min_balance_wei`.
    ///
    /// Used at startup (once) to build a dynamic set of base tokens for route precomputation
    /// instead of relying solely on the hardcoded 11-token list.
    pub async fn discover_flashable_tokens(
        &self,
        pools: &[crate::types::PoolInfo],
        min_balance_wei: U256,
    ) -> Result<Vec<(Address, U256)>> {
        use std::collections::HashSet;

        // Parse BEETS Vault address from the constants module
        let beets_vault: Address = crate::chain::constants::BEETS_VAULT
            .parse()
            .map_err(|_| eyre::eyre!("BEETS_VAULT is not a valid address constant"))?;

        // Collect all unique token addresses from pools
        let mut token_set: HashSet<Address> = HashSet::with_capacity(pools.len() * 2);
        for pool in pools {
            token_set.insert(pool.token0);
            token_set.insert(pool.token1);
        }

        let token_list: Vec<Address> = token_set.into_iter().collect();
        let total = token_list.len();

        if total == 0 {
            return Ok(Vec::new());
        }

        info!(
            total_tokens = total,
            "discover_flashable_tokens: checking BEETS Vault balances"
        );

        // Build (token, beets_vault) queries for balance_of_batch
        // Process in chunks of 100 to avoid multicall size limits
        const CHUNK_SIZE: usize = 100;
        let mut results: Vec<(Address, U256)> = Vec::new();

        for chunk in token_list.chunks(CHUNK_SIZE) {
            let queries: Vec<(Address, Address)> =
                chunk.iter().map(|t| (*t, beets_vault)).collect();

            let balances = match self.balance_of_batch(&queries).await {
                Ok(b) => b,
                Err(e) => {
                    warn!(error = %e, "discover_flashable_tokens: batch query failed, skipping chunk");
                    continue;
                }
            };

            for (i, maybe_bal) in balances.iter().enumerate() {
                if let Some(bal) = maybe_bal {
                    if *bal >= min_balance_wei {
                        results.push((chunk[i], *bal));
                    }
                }
            }
        }

        info!(
            flashable = results.len(),
            total_tokens = total,
            "discover_flashable_tokens: complete"
        );

        Ok(results)
    }

    /// Batch-simulate multiple routes via Multicall3 + contract simulateRoute().
    /// Each entry: (steps as Vec<(pool_index, zero_for_one)>, flash_amount).
    /// Returns Vec<Option<U256>> — Some(amountOut) if simulation succeeded, None if reverted.
    /// All 500 routes in ONE eth_call → ~100-200ms total.
    /// Batch simulate with custom timeout (ms). Use for latency-sensitive paths.
    pub async fn batch_simulate_routes_with_timeout(
        &self,
        routes: &[(&[(U256, bool)], U256)],
        timeout_ms: u64,
    ) -> Result<Vec<Option<U256>>> {
        self.batch_simulate_routes_inner(routes, timeout_ms).await
    }

    pub async fn batch_simulate_routes(
        &self,
        routes: &[(&[(U256, bool)], U256)], // (steps, flash_amount)
    ) -> Result<Vec<Option<U256>>> {
        self.batch_simulate_routes_inner(routes, 1500).await
    }

    async fn batch_simulate_routes_inner(
        &self,
        routes: &[(&[(U256, bool)], U256)],
        timeout_ms: u64,
    ) -> Result<Vec<Option<U256>>> {
        use crate::chain::simulation::{simulateRouteCall, SwapStep};
        use alloy::sol_types::SolCall;

        if routes.is_empty() {
            return Ok(Vec::new());
        }

        // Build Multicall3 calls
        let mc_calls: Vec<(Address, bool, Bytes)> = routes
            .iter()
            .map(|(steps, flash_amount)| {
                let swap_steps: Vec<SwapStep> = steps
                    .iter()
                    .map(|(pool_index, zero_for_one)| SwapStep {
                        poolIndex: *pool_index,
                        zeroForOne: *zero_for_one,
                        amountOutMin: U256::ZERO,
                    })
                    .collect();
                let calldata = simulateRouteCall {
                    steps: swap_steps,
                    startAmount: *flash_amount,
                }
                .abi_encode();
                (self.contract_addr, true, Bytes::from(calldata))
            })
            .collect();

        // Split into chunks of 50 to reduce gas per call + lower latency
        let mut all_results: Vec<Option<U256>> = Vec::with_capacity(routes.len());

        for chunk in mc_calls.chunks(50) {
            match tokio::time::timeout(
                tokio::time::Duration::from_millis(timeout_ms),
                self.multicall3(chunk.to_vec()),
            )
            .await
            {
                Ok(Ok(results)) => {
                    for (success, data) in results {
                        if success && data.len() >= 32 {
                            let amount_out = U256::from_be_slice(&data[..32]);
                            all_results.push(Some(amount_out));
                        } else {
                            all_results.push(None); // Reverted
                        }
                    }
                }
                Ok(Err(e)) => {
                    warn!(error = %e, "batch_simulate_routes multicall failed");
                    for _ in chunk {
                        all_results.push(None);
                    }
                }
                Err(_) => {
                    warn!("batch_simulate_routes multicall timed out");
                    for _ in chunk {
                        all_results.push(None);
                    }
                }
            }
        }

        Ok(all_results)
    }

    /// Notify subscribers about a new block (manual trigger).
    pub fn notify_block(&self, block_num: u64) {
        let _ = self.highest_block.fetch_max(block_num, Ordering::Relaxed);
        let _ = self.block_tx.send(block_num);
    }

    /// Get the WS RPC URL.
    pub fn ws_url(&self) -> &str {
        &self.ws_url
    }

    /// Get the HTTP RPC URL.
    pub fn http_url(&self) -> &str {
        &self.http_url
    }

    /// Get the IPC path.
    pub fn ipc_path(&self) -> &str {
        &self.ipc_path
    }

    /// Get scan batch size.
    pub fn scan_batch_size(&self) -> usize {
        self.scan_batch_size
    }

    /// Get scan concurrency.
    pub fn scan_concurrency(&self) -> usize {
        self.scan_concurrency
    }
}
