pub mod event_listener;
pub mod factory_scanner;
pub mod registrar;
pub mod types;

use alloy::primitives::Address;
use dashmap::DashSet;
use eyre::Result;
use std::collections::{HashMap, HashSet};
use std::str::FromStr;
use std::sync::Arc;
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;
use tracing::info;

use crate::chain::client::EvmClient;
use crate::chain::constants::{base_tokens, token_decimals_map};
use crate::chain::events::EventProcessor;
use crate::config::{AppConfig, DiscoveryConfig};
use crate::graph::SonicGraph;
use crate::state::SharedState;

use self::types::DiscoveredPool;

/// Pool discovery and auto-registration orchestrator.
pub struct PoolDiscovery {
    client: Arc<EvmClient>,
    config: DiscoveryConfig,
    app_config: AppConfig,
    state: Arc<SharedState>,
    graph: Arc<SonicGraph>,
    event_processor: Arc<EventProcessor>,
    known_pools: Arc<DashSet<Address>>,
    base_token_set: HashSet<Address>,
    decimals_cache: Arc<parking_lot::RwLock<HashMap<Address, u8>>>,
    tx: mpsc::Sender<Vec<DiscoveredPool>>,
    rx: Option<mpsc::Receiver<Vec<DiscoveredPool>>>,
}

impl PoolDiscovery {
    pub fn new(
        client: Arc<EvmClient>,
        config: AppConfig,
        state: Arc<SharedState>,
        graph: Arc<SonicGraph>,
        event_processor: Arc<EventProcessor>,
        known_pools: Arc<DashSet<Address>>,
    ) -> Self {
        let base_token_set: HashSet<Address> =
            base_tokens().iter().map(|(addr, _, _)| *addr).collect();

        let decimals_cache = Arc::new(parking_lot::RwLock::new(token_decimals_map()));

        let (tx, rx) = mpsc::channel(1000);

        Self {
            client,
            config: config.discovery.clone(),
            app_config: config,
            state,
            graph,
            event_processor,
            known_pools,
            base_token_set,
            decimals_cache,
            tx,
            rx: Some(rx),
        }
    }

    /// Run bulk scan at startup. Returns count of newly discovered pools.
    pub async fn run_bulk_scan(&self) -> Result<u32> {
        if !self.config.enabled || !self.config.bulk_scan_at_startup {
            info!("[DISCOVERY] Bulk scan disabled");
            return Ok(0);
        }

        info!("[DISCOVERY] Starting bulk factory scan...");

        let discovered = factory_scanner::bulk_scan_all_factories(
            &self.client,
            &self.config,
            &self.known_pools,
            &self.base_token_set,
            &self.decimals_cache,
        )
        .await?;

        if discovered.is_empty() {
            info!("[DISCOVERY] No new pools found during bulk scan");
            return Ok(0);
        }

        info!(
            total = discovered.len(),
            "[DISCOVERY] Bulk scan found new pools, sending to registration"
        );

        // Send all discovered pools to registration channel
        let count = discovered.len() as u32;
        let _ = self.tx.send(discovered).await;
        Ok(count)
    }

    /// Take the receiver for the registration loop.
    pub fn take_receiver(&mut self) -> Option<mpsc::Receiver<Vec<DiscoveredPool>>> {
        self.rx.take()
    }

    /// Get a clone of the sender for the event listener.
    pub fn sender(&self) -> mpsc::Sender<Vec<DiscoveredPool>> {
        self.tx.clone()
    }

    /// Spawn the event listener as a background task.
    pub fn spawn_event_listener(&self, cancel: CancellationToken) {
        if !self.config.enabled || !self.config.event_listener_enabled {
            info!("[DISCOVERY] Event listener disabled");
            return;
        }

        let client = Arc::clone(&self.client);
        let config = self.config.clone();
        let ipc_path = self.app_config.chain.ipc_path.clone();
        let ws_url = self.app_config.chain.ws_rpc_url.clone();
        let known_pools = Arc::clone(&self.known_pools);
        let base_token_set = self.base_token_set.clone();
        let decimals_cache = Arc::clone(&self.decimals_cache);
        let tx = self.tx.clone();

        tokio::spawn(async move {
            event_listener::run_factory_event_listener(
                client,
                config,
                ipc_path,
                ws_url,
                known_pools,
                base_token_set,
                decimals_cache,
                tx,
                cancel,
            )
            .await;
        });
    }

    /// Spawn the registration loop as a background task.
    pub fn spawn_registration_loop(&mut self, cancel: CancellationToken) {
        let rx = match self.rx.take() {
            Some(rx) => rx,
            None => {
                tracing::error!("[DISCOVERY] Registration loop already spawned (receiver taken)");
                return;
            }
        };

        let client = Arc::clone(&self.client);
        let config = self.config.clone();
        let contract_str = self.app_config.executor.contract_address.clone();
        let contract_address =
            Address::from_str(&contract_str).expect("valid contract address in config");
        let state = Arc::clone(&self.state);
        let graph = Arc::clone(&self.graph);
        let event_processor = Arc::clone(&self.event_processor);
        let known_pools = Arc::clone(&self.known_pools);

        tokio::spawn(async move {
            registrar::run_registration_loop(
                client,
                config,
                contract_address,
                state,
                graph,
                event_processor,
                rx,
                cancel,
                known_pools,
            )
            .await;
        });
    }
}
