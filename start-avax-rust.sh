#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
AVAX_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/neuroarb-avax"

BINARY="$AVAX_DIR/target/release/neuroarb_avax"
PID_FILE="$AVAX_DIR/.neuroarb_avax.pid"
LOG_FILE="$AVAX_DIR/logs/neuroarb_avax.log"
CONFIG="$AVAX_DIR/config.yaml"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
NC='\033[0m'

log_info()  { echo -e "${GREEN}[AVAX-RUST]${NC} $*"; }
log_warn()  { echo -e "${YELLOW}[AVAX-RUST]${NC} $*"; }
log_error() { echo -e "${RED}[AVAX-RUST]${NC} $*"; }

load_env() {
    if [[ -f "$SCRIPT_DIR/.env" ]]; then
        set -a
        source "$SCRIPT_DIR/.env"
        set +a
    else
        log_error ".env not found at $SCRIPT_DIR/.env"
        log_error "Required variables: AVALANCHE_WALLET_PRIVATE_KEY, AVALANCHE_FLASH_BOT_ADDRESS"
        exit 1
    fi

    if [[ -f "$AVAX_DIR/.env" ]]; then
        set -a
        source "$AVAX_DIR/.env"
        set +a
    fi
}


check_prerequisites() {
    if [[ ! -d "$AVAX_DIR" ]]; then
        log_error "Rust project not found at $AVAX_DIR"
        exit 1
    fi

    if [[ -z "${AVALANCHE_WALLET_PRIVATE_KEY:-}" ]]; then
        log_warn "AVALANCHE_WALLET_PRIVATE_KEY not set — will run in DRY-RUN mode"
    else
        log_info "Wallet key loaded (${#AVALANCHE_WALLET_PRIVATE_KEY} chars)"
    fi

    if [[ -n "${AVALANCHE_FLASH_BOT_ADDRESS:-}" ]]; then
        log_info "Contract: $AVALANCHE_FLASH_BOT_ADDRESS"
    else
        log_info "Contract: from config.yaml"
    fi

    if curl -s -o /dev/null -w "%{http_code}" http://localhost:9650/ext/bc/C/rpc \
       -X POST -H "Content-Type: application/json" \
       -d '{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}' 2>/dev/null | grep -q "200"; then
        log_info "Avalanche node: reachable (localhost:9650)"
    else
        log_warn "Avalanche node not responding on localhost:9650 — the bot will try to connect"
    fi

    if redis-cli ping 2>/dev/null | grep -q PONG; then
        log_info "Redis: OK"
    else
        log_warn "Redis not responding — the bot will start but cannot write data"
    fi
}

is_running() {
    if [[ -f "$PID_FILE" ]]; then
        local pid
        pid=$(cat "$PID_FILE")
        if kill -0 "$pid" 2>/dev/null; then
            return 0
        fi
        rm -f "$PID_FILE"
    fi
    return 1
}


do_build() {
    log_info "Building Rust bot (release)..."

    if ! command -v cargo &>/dev/null; then
        log_error "cargo not found. Install Rust: curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | sh"
        exit 1
    fi

    cd "$AVAX_DIR"

    local build_start
    build_start=$(date +%s)

    if cargo build --release 2>&1 | tail -5; then
        local build_end
        build_end=$(date +%s)
        local elapsed=$((build_end - build_start))
        local bin_size
        bin_size=$(du -h "$BINARY" | cut -f1)
        log_info "Build OK: neuroarb_avax ($bin_size) in ${elapsed}s"
    else
        log_error "Build failed!"
        exit 1
    fi

    cd "$SCRIPT_DIR"
}


do_start() {
    if is_running; then
        log_warn "Already running (PID $(cat "$PID_FILE"))"
        return
    fi

    if [[ ! -f "$BINARY" ]]; then
        log_info "Binary not found, building..."
        do_build
    fi

    mkdir -p "$(dirname "$LOG_FILE")"

    if [[ -f "$LOG_FILE" ]] && [[ $(stat -f%z "$LOG_FILE" 2>/dev/null || stat -c%s "$LOG_FILE" 2>/dev/null || echo 0) -gt 104857600 ]]; then
        mv "$LOG_FILE" "${LOG_FILE}.$(date +%Y%m%d_%H%M%S).old"
        log_info "Log rotated"
    fi

    log_info "Starting NeuroArb Avalanche (Rust)..."
    log_info "Config:  $CONFIG"
    log_info "API:     http://0.0.0.0:8081/ws"
    log_info "Log:     $LOG_FILE"

    RUST_LOG=neuroarb_avax=info nohup "$BINARY" "$CONFIG" >> "$LOG_FILE" 2>&1 &
    local pid=$!
    echo "$pid" > "$PID_FILE"

    sleep 3
    if kill -0 "$pid" 2>/dev/null; then
        log_info "Started (PID: $pid)"

        if curl -s http://localhost:8081/api/v1/health 2>/dev/null | grep -q "ok"; then
            log_info "API health: OK"
        else
            log_warn "API not yet responding (may still be initializing — loading pools, scanning reserves...)"
        fi
    else
        log_error "Process died immediately! Check logs:"
        tail -20 "$LOG_FILE"
        rm -f "$PID_FILE"
        exit 1
    fi
}

do_stop() {
    if ! is_running; then
        log_warn "Not running"
        return
    fi

    local pid
    pid=$(cat "$PID_FILE")
    log_info "Stopping PID $pid..."

    kill -TERM "$pid" 2>/dev/null || true

    local elapsed=0
    while kill -0 "$pid" 2>/dev/null && [[ $elapsed -lt 5 ]]; do
        sleep 1
        elapsed=$((elapsed + 1))
    done

    if kill -0 "$pid" 2>/dev/null; then
        log_warn "Process did not exit in 5s, sending SIGKILL"
        kill -9 "$pid" 2>/dev/null || true
    fi

    rm -f "$PID_FILE"
    log_info "Stopped"
}

do_status() {
    echo -e "${CYAN}═══ NEUROARB Avalanche (Rust) Status ═══${NC}"

    if is_running; then
        local pid
        pid=$(cat "$PID_FILE")
        echo -e "  Process:  ${GREEN}RUNNING${NC} (PID: $pid)"
        ps -p "$pid" -o pid,vsz,rss,%cpu,%mem,etime --no-headers 2>/dev/null | \
            awk '{printf "  Memory:   VSZ=%s RSS=%s CPU=%s MEM=%s Uptime=%s\n", $2, $3, $4, $5, $6}'

        if curl -s http://localhost:8081/api/v1/health 2>/dev/null | grep -q "ok"; then
            echo -e "  API:      ${GREEN}HEALTHY${NC} (http://localhost:8081)"
        else
            echo -e "  API:      ${YELLOW}NOT RESPONDING${NC}"
        fi
    else
        echo -e "  Process:  ${RED}STOPPED${NC}"
    fi

    if [[ -f "$SCRIPT_DIR/.neuroarb.pid" ]] && kill -0 "$(cat "$SCRIPT_DIR/.neuroarb.pid")" 2>/dev/null; then
        echo -e "  Go backend: ${GREEN}RUNNING${NC} (PID: $(cat "$SCRIPT_DIR/.neuroarb.pid"))"
    else
        echo -e "  Go backend: ${YELLOW}NOT RUNNING${NC}"
    fi
}

do_logs() {
    if [[ -f "$LOG_FILE" ]]; then
        tail -100f "$LOG_FILE"
    else
        echo "No log file yet: $LOG_FILE"
    fi
}

# Main

load_env

case "${1:-start}" in
    start)
        check_prerequisites
        do_start
        ;;
    stop)
        do_stop
        ;;
    restart)
        do_stop
        sleep 1
        check_prerequisites
        do_start
        ;;
    status)
        do_status
        ;;
    logs)
        do_logs
        ;;
    build)
        do_build
        ;;
    *)
        echo "Usage: $0 {start|stop|restart|status|logs|build}"
        exit 1
        ;;
esac
