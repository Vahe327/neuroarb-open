use axum::{
    extract::ws::{Message, WebSocket, WebSocketUpgrade},
    extract::State,
    response::IntoResponse,
    routing::get,
    Router,
};
use serde_json::json;
use std::sync::Arc;
use tokio::sync::{broadcast, mpsc};
use tracing::{debug, info, warn};

use crate::executor::ExecutionResult;
use crate::types::{ExecutionMonitorData, OnchainEvalEvent};

/// Shared state for the API server.
pub struct ApiState {
    pub eval_rx: broadcast::Sender<OnchainEvalEvent>,
    pub result_rx: broadcast::Sender<String>, // trade_update JSON
    pub monitor_rx: broadcast::Sender<String>, // execution_monitor JSON
    pub opp_rx: broadcast::Sender<String>,    // opportunity JSON
}

/// Start the WebSocket API server.
/// Broadcasts all event types to connected clients (matching Go behavior).
pub async fn start_server(
    listen_addr: &str,
    eval_tx: broadcast::Sender<OnchainEvalEvent>,
    result_tx: broadcast::Sender<String>,
    monitor_tx: broadcast::Sender<String>,
    opp_tx: broadcast::Sender<String>,
) -> eyre::Result<()> {
    let state = Arc::new(ApiState {
        eval_rx: eval_tx,
        result_rx: result_tx,
        monitor_rx: monitor_tx,
        opp_rx: opp_tx,
    });

    let app = Router::new()
        .route("/ws", get(ws_handler))
        .route("/api/v1/health", get(health_handler))
        .route("/api/v1/stats", get(stats_handler))
        .with_state(state);

    let listener = tokio::net::TcpListener::bind(listen_addr).await?;
    info!(addr = listen_addr, "API server started");

    axum::serve(listener, app).await?;
    Ok(())
}

async fn health_handler() -> impl IntoResponse {
    axum::Json(json!({
        "status": "ok",
        "chain": "avalanche",
        "version": env!("CARGO_PKG_VERSION"),
    }))
}

async fn stats_handler() -> impl IntoResponse {
    axum::Json(json!({
        "chain": "avalanche",
        "status": "running",
    }))
}

async fn ws_handler(ws: WebSocketUpgrade, State(state): State<Arc<ApiState>>) -> impl IntoResponse {
    ws.on_upgrade(move |socket| handle_ws(socket, state))
}

async fn handle_ws(mut socket: WebSocket, state: Arc<ApiState>) {
    let mut eval_rx = state.eval_rx.subscribe();
    let mut result_rx = state.result_rx.subscribe();
    let mut monitor_rx = state.monitor_rx.subscribe();
    let mut opp_rx = state.opp_rx.subscribe();

    info!("WebSocket client connected");

    // Send initial subscribed confirmation (matches Go behavior)
    let sub_msg = json!({
        "type": "subscribed",
        "data": {
            "chain": "avalanche",
            "message": "Connected to NeuroArb Avalanche (Rust)"
        },
        "time": chrono::Utc::now().to_rfc3339(),
    });
    if let Ok(text) = serde_json::to_string(&sub_msg) {
        let _ = socket.send(Message::Text(text.into())).await;
    }

    loop {
        tokio::select! {
            // Forward onchain_eval events
            Ok(event) = eval_rx.recv() => {
                let msg = json!({
                    "type": "onchain_eval",
                    "data": event,
                    "time": chrono::Utc::now().to_rfc3339(),
                });
                if let Ok(text) = serde_json::to_string(&msg) {
                    if socket.send(Message::Text(text.into())).await.is_err() {
                        break;
                    }
                }
            }

            // Forward trade_update (execution results)
            Ok(result_json) = result_rx.recv() => {
                let msg = format!(
                    r#"{{"type":"trade_update","data":{},"time":"{}"}}"#,
                    result_json,
                    chrono::Utc::now().to_rfc3339(),
                );
                if socket.send(Message::Text(msg.into())).await.is_err() {
                    break;
                }
            }

            // Forward execution_monitor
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

            // Forward opportunity
            Ok(opp_json) = opp_rx.recv() => {
                let msg = format!(
                    r#"{{"type":"opportunity","data":{},"time":"{}"}}"#,
                    opp_json,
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
                        let _ = socket.send(Message::Pong(data)).await;
                    }
                    Some(Ok(Message::Text(text))) => {
                        // Handle client commands (ping, get_status, etc.)
                        if let Ok(parsed) = serde_json::from_str::<serde_json::Value>(&text) {
                            let msg_type = parsed.get("type").and_then(|t| t.as_str()).unwrap_or("");
                            match msg_type {
                                "ping" => {
                                    let pong = json!({"type": "pong", "time": chrono::Utc::now().to_rfc3339()});
                                    if let Ok(t) = serde_json::to_string(&pong) {
                                        let _ = socket.send(Message::Text(t.into())).await;
                                    }
                                }
                                "get_status" => {
                                    let status = json!({
                                        "type": "system_status",
                                        "data": {"chain": "avalanche", "status": "running"},
                                        "time": chrono::Utc::now().to_rfc3339(),
                                    });
                                    if let Ok(t) = serde_json::to_string(&status) {
                                        let _ = socket.send(Message::Text(t.into())).await;
                                    }
                                }
                                _ => {
                                    debug!(msg_type = msg_type, "Unknown WS message type");
                                }
                            }
                        }
                    }
                    _ => {}
                }
            }
        }
    }

    info!("WebSocket client disconnected");
}
