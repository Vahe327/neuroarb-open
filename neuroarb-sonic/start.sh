#!/usr/bin/env bash
#
# NeuroArb Sonic (Rust) — Standalone Start/Stop
#
# Usage:
#   ./start.sh          — start
#   ./start.sh stop     — stop
#   ./start.sh restart  — restart
#   ./start.sh status   — check status
#   ./start.sh logs     — tail logs
#   ./start.sh build    — build release binary

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

BINARY="$SCRIPT_DIR/target/release/neuroarb_sonic"
PID_FILE="$SCRIPT_DIR/.neuroarb_sonic.pid"
LOG_FILE="$SCRIPT_DIR/logs/neuroarb_sonic.log"
CONFIG="$SCRIPT_DIR/config.yaml"

# Load env from parent neuroarb project if exists
if [[ -f "$SCRIPT_DIR/../.env" ]]; then
    set -a
    source "$SCRIPT_DIR/../.env"
    set +a
fi

# Also load local .env
if [[ -f "$SCRIPT_DIR/.env" ]]; then
    set -a
    source "$SCRIPT_DIR/.env"
    set +a
fi

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m'

mkdir -p "$SCRIPT_DIR/logs" "$SCRIPT_DIR/data"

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
    echo -e "${YELLOW}Building NeuroArb Sonic (Rust) release...${NC}"
    cargo build --release 2>&1
    echo -e "${GREEN}Build complete: $BINARY${NC}"
}

do_start() {
    if is_running; then
        echo -e "${YELLOW}Already running (PID $(cat "$PID_FILE"))${NC}"
        return
    fi

    if [[ ! -f "$BINARY" ]]; then
        echo -e "${YELLOW}Binary not found, building...${NC}"
        do_build
    fi

    echo -e "${GREEN}Starting NeuroArb Sonic (Rust)...${NC}"
    RUST_LOG="${RUST_LOG:-neuroarb_sonic=info}" nohup "$BINARY" --config "$CONFIG" >> "$LOG_FILE" 2>&1 &
    echo $! > "$PID_FILE"
    echo -e "${GREEN}Started (PID $!)${NC}"
    echo -e "Logs: $LOG_FILE"
    echo -e "WS API: ws://localhost:8082/ws"
    echo -e "Health: http://localhost:8082/health"
    echo -e "Metrics: http://localhost:8082/metrics"
}

do_stop() {
    if ! is_running; then
        echo -e "${YELLOW}Not running${NC}"
        return
    fi

    local pid
    pid=$(cat "$PID_FILE")
    echo -e "${YELLOW}Stopping PID $pid...${NC}"
    kill "$pid" 2>/dev/null || true

    # Wait up to 10 seconds for graceful shutdown
    for i in $(seq 1 10); do
        if ! kill -0 "$pid" 2>/dev/null; then
            rm -f "$PID_FILE"
            echo -e "${GREEN}Stopped${NC}"
            return
        fi
        sleep 1
    done

    # Force kill if still running
    echo -e "${RED}Force killing...${NC}"
    kill -9 "$pid" 2>/dev/null || true
    rm -f "$PID_FILE"
    echo -e "${GREEN}Stopped (forced)${NC}"
}

do_status() {
    if is_running; then
        local pid
        pid=$(cat "$PID_FILE")
        echo -e "${GREEN}Running (PID $pid)${NC}"
        ps -p "$pid" -o pid,vsz,rss,%cpu,%mem,etime,args --no-headers 2>/dev/null || true
    else
        echo -e "${RED}Not running${NC}"
    fi
}

do_logs() {
    if [[ -f "$LOG_FILE" ]]; then
        tail -100f "$LOG_FILE"
    else
        echo "No log file yet: $LOG_FILE"
    fi
}

case "${1:-start}" in
    start)   do_start ;;
    stop)    do_stop ;;
    restart) do_stop; sleep 1; do_start ;;
    status)  do_status ;;
    logs)    do_logs ;;
    build)   do_build ;;
    *)
        echo "Usage: $0 {start|stop|restart|status|logs|build}"
        exit 1
        ;;
esac
