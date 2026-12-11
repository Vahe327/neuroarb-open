use axum::{
    extract::ws::{Message, WebSocket, WebSocketUpgrade},
    extract::State,
    http::header,
    response::{IntoResponse, Response},
    routing::get,
    Router,
};
use serde::{Deserialize, Serialize};
use serde_json::json;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use tokio::sync::broadcast;
use tower_http::cors::CorsLayer;
use tracing::{debug, info};

/// Shared state for the API server.
/// Contains broadcast channels for fan-out to multiple WS clients.
pub struct ApiState {
    /// Broadcast channel for execution_monitor messages (JSON strings).
    pub monitor_tx: broadcast::Sender<String>,
    /// Broadcast channel for trade_update messages (JSON strings).
    pub trade_tx: broadcast::Sender<String>,
    /// Broadcast channel for opportunity messages (JSON strings).
    pub opp_tx: broadcast::Sender<String>,
    /// Broadcast channel for on-chain event feed (Sync, V3 Swap, Mint, Burn, PairCreated).
    pub event_tx: broadcast::Sender<String>,
    /// Server start time for uptime calculation.
    pub start_time: std::time::Instant,
    /// Latest processed block number (shared atomic for health endpoint).
    pub latest_block: Arc<AtomicU64>,
    /// Latest stats JSON (shared for /api/stats endpoint).
    pub latest_stats: Arc<parking_lot::RwLock<String>>,
    /// ClickHouse client for querying trade history.
    pub clickhouse: Arc<crate::storage::ClickHouseClient>,
    /// On-chain transaction store — trades read directly from blockchain.
    pub onchain_tx_store: Arc<crate::chain::tx_history::OnchainTxStore>,
}

/// Execution monitor data matching the Go backend format for client compatibility.
/// This is the primary WS message type broadcast to the frontend.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ExecutionMonitorData {
    pub chain: String,
    pub block: u64,
    pub total_scans: u64,
    pub total_opps: u64,
    pub total_executed: u64,
    pub total_reverts: u64,
    pub total_profit_usd: String,
    pub pools_monitored: u64,
    pub routes_precomputed: u64,
    pub mempool_txs_seen: u64,
    pub scan_duration_ms: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_opp: Option<serde_json::Value>,
}

/// Start the WebSocket API server on the configured listen address.
///
/// Endpoints:
/// - `GET /ws` — WebSocket for real-time updates
/// - `GET /health` — Health check (JSON with status, uptime, block number)
/// - `GET /api/stats` — Current executor stats JSON
///
/// All WS messages match the Go backend format for frontend compatibility.
pub async fn start_server(
    listen_addr: &str,
    monitor_tx: broadcast::Sender<String>,
    trade_tx: broadcast::Sender<String>,
    opp_tx: broadcast::Sender<String>,
    event_tx: broadcast::Sender<String>,
    latest_block: Arc<AtomicU64>,
    latest_stats: Arc<parking_lot::RwLock<String>>,
    clickhouse: Arc<crate::storage::ClickHouseClient>,
    onchain_tx_store: Arc<crate::chain::tx_history::OnchainTxStore>,
) -> eyre::Result<()> {
    let state = Arc::new(ApiState {
        monitor_tx,
        trade_tx,
        opp_tx,
        event_tx,
        start_time: std::time::Instant::now(),
        latest_block,
        latest_stats,
        clickhouse,
        onchain_tx_store,
    });

    let app = Router::new()
        .route("/ws", get(ws_handler))
        .route("/health", get(health_handler))
        .route("/api/stats", get(stats_handler))
        .route("/api/trades", get(trades_handler))
        .route("/metrics", get(metrics_handler))
        .layer(CorsLayer::permissive())
        .with_state(state);

    let listener = tokio::net::TcpListener::bind(listen_addr)
        .await
        .map_err(|e| eyre::eyre!("Failed to bind API server to {}: {}", listen_addr, e))?;

    info!(addr = listen_addr, "Sonic API server started");

    axum::serve(listener, app)
        .await
        .map_err(|e| eyre::eyre!("API server error: {}", e))?;

    Ok(())
}

/// Health check endpoint.
/// Returns JSON: {"status": "ok", "chain": "sonic", "uptime_secs": N, "block": N, "version": "..."}
async fn health_handler(State(state): State<Arc<ApiState>>) -> impl IntoResponse {
    let uptime = state.start_time.elapsed().as_secs();
    let block = state.latest_block.load(Ordering::Relaxed);

    axum::Json(json!({
        "status": "ok",
        "chain": "sonic",
        "uptime_secs": uptime,
        "block": block,
        "version": env!("CARGO_PKG_VERSION"),
    }))
}

/// Stats endpoint — returns the latest executor stats JSON snapshot.
async fn stats_handler(State(state): State<Arc<ApiState>>) -> impl IntoResponse {
    let stats_json = state.latest_stats.read().clone();
    if stats_json.is_empty() {
        return axum::Json(json!({
            "chain": "sonic",
            "status": "initializing",
            "block": state.latest_block.load(Ordering::Relaxed),
        }));
    }

    // Parse and return as JSON value to avoid double-encoding
    match serde_json::from_str::<serde_json::Value>(&stats_json) {
        Ok(val) => axum::Json(val),
        Err(_) => axum::Json(json!({
            "chain": "sonic",
            "status": "running",
            "block": state.latest_block.load(Ordering::Relaxed),
        })),
    }
}

/// Trades history endpoint — returns recent trades from on-chain data (blockchain).
/// All data is read directly from the smart contract transactions, not from ClickHouse.
/// GET /api/trades?limit=100
async fn trades_handler(
    State(state): State<Arc<ApiState>>,
    axum::extract::Query(params): axum::extract::Query<std::collections::HashMap<String, String>>,
) -> impl IntoResponse {
    let limit = params
        .get("limit")
        .and_then(|v| v.parse::<usize>().ok())
        .unwrap_or(100)
        .min(500);

    let trades = state.onchain_tx_store.get_recent_trades(limit);
    let summary = state.onchain_tx_store.get_summary();

    axum::Json(json!({
        "trades": trades,
        "summary": summary,
    }))
}

/// Prometheus metrics endpoint.
/// Returns all metrics in text/plain; version=0.0.4 format.
async fn metrics_handler() -> Response {
    let body = crate::metrics::render();
    ([(header::CONTENT_TYPE, "text/plain; version=0.0.4")], body).into_response()
}

/// WebSocket upgrade handler.
async fn ws_handler(ws: WebSocketUpgrade, State(state): State<Arc<ApiState>>) -> impl IntoResponse {
    ws.on_upgrade(move |socket| handle_ws(socket, state))
}

/// Handle a single WebSocket connection.
/// Subscribes to all broadcast channels and forwards messages to the client.
/// Also handles incoming client messages (ping, get_status).
async fn handle_ws(mut socket: WebSocket, state: Arc<ApiState>) {
    let mut monitor_rx = state.monitor_tx.subscribe();
    let mut trade_rx = state.trade_tx.subscribe();
    let mut opp_rx = state.opp_tx.subscribe();
    let mut event_rx = state.event_tx.subscribe();

    info!("WebSocket client connected");

    // Send initial subscription confirmation (matches Go backend format)
    let sub_msg = json!({
        "type": "subscribed",
        "data": {
            "chain": "sonic",
            "message": "Connected to NeuroArb Sonic (Rust)",
            "block": state.latest_block.load(Ordering::Relaxed),
        },
        "time": chrono::Utc::now().to_rfc3339(),
    });
    if let Ok(text) = serde_json::to_string(&sub_msg) {
        if socket.send(Message::Text(text.into())).await.is_err() {
            return;
        }
    }

    loop {
        tokio::select! {
            // Forward execution_monitor messages
            Ok(monitor_json) = monitor_rx.recv() => {
                let msg = format!(
                    r#"{{"type":"execution_monitor","data":{},"time":"{}"}}"#,
                    monitor_json,
                    chrono::Utc::now().to_rfc3339(),
                );
                if socket.send(Message::Text(msg.into())).await.is_err() {
                    break;
                }
            }

            // Forward trade_update messages (execution results)
            Ok(trade_json) = trade_rx.recv() => {
                let msg = format!(
                    r#"{{"type":"trade_update","data":{},"time":"{}"}}"#,
                    trade_json,
                    chrono::Utc::now().to_rfc3339(),
                );
                if socket.send(Message::Text(msg.into())).await.is_err() {
                    break;
                }
            }

            // Forward opportunity and onchain_eval messages
            Ok(opp_json) = opp_rx.recv() => {
                // Check if this is a tagged onchain_eval message
                let msg = if opp_json.starts_with(r#"{"__type":"onchain_eval","__data":"#) {
                    // Extract the inner data from tagged format
                    let inner = &opp_json[r#"{"__type":"onchain_eval","__data":"#.len()..opp_json.len()-1];
                    format!(
                        r#"{{"type":"onchain_eval","data":{},"time":"{}"}}"#,
                        inner,
                        chrono::Utc::now().to_rfc3339(),
                    )
                } else {
                    format!(
                        r#"{{"type":"opportunity","data":{},"time":"{}"}}"#,
                        opp_json,
                        chrono::Utc::now().to_rfc3339(),
                    )
                };
                if socket.send(Message::Text(msg.into())).await.is_err() {
                    break;
                }
            }

            // Forward on-chain event feed (Sync, V3 Swap, Mint/Burn, PairCreated)
            Ok(event_json) = event_rx.recv() => {
                let msg = format!(
                    r#"{{"type":"chain_event","data":{},"time":"{}"}}"#,
                    event_json,
                    chrono::Utc::now().to_rfc3339(),
                );
                if socket.send(Message::Text(msg.into())).await.is_err() {
                    break;
                }
            }

            // Handle incoming messages from client
            msg = socket.recv() => {
                match msg {
                    Some(Ok(Message::Close(_))) | None => break,
                    Some(Ok(Message::Ping(data))) => {
                        if socket.send(Message::Pong(data)).await.is_err() {
                            break;
                        }
                    }
                    Some(Ok(Message::Text(text))) => {
                        handle_client_message(&mut socket, &state, &text).await;
                    }
                    Some(Err(e)) => {
                        debug!(error = %e, "WebSocket receive error");
                        break;
                    }
                    _ => {}
                }
            }
        }
    }

    info!("WebSocket client disconnected");
}

/// Handle an incoming text message from a WS client.
/// Supports: ping, get_status commands.
async fn handle_client_message(socket: &mut WebSocket, state: &ApiState, text: &str) {
    let parsed = match serde_json::from_str::<serde_json::Value>(text) {
        Ok(v) => v,
        Err(_) => return,
    };

    let msg_type = parsed.get("type").and_then(|t| t.as_str()).unwrap_or("");

    match msg_type {
        "ping" => {
            let pong = json!({
                "type": "pong",
                "time": chrono::Utc::now().to_rfc3339(),
            });
            if let Ok(t) = serde_json::to_string(&pong) {
                let _ = socket.send(Message::Text(t.into())).await;
            }
        }
        "get_status" => {
            let status = json!({
                "type": "system_status",
                "data": {
                    "chain": "sonic",
                    "status": "running",
                    "block": state.latest_block.load(Ordering::Relaxed),
                    "uptime_secs": state.start_time.elapsed().as_secs(),
                },
                "time": chrono::Utc::now().to_rfc3339(),
            });
            if let Ok(t) = serde_json::to_string(&status) {
                let _ = socket.send(Message::Text(t.into())).await;
            }
        }
        _ => {
            debug!(msg_type = msg_type, "Unknown WS client message type");
        }
    }
}
