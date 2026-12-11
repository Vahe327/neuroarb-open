#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

BRAIN_PID_FILE="$SCRIPT_DIR/.brain_ml.pid"
BACKEND_PID_FILE="$SCRIPT_DIR/.neuroarb.pid"
BRAIN_LOG="$SCRIPT_DIR/logs/brain_ml.log"
BACKEND_LOG="$SCRIPT_DIR/logs/neuroarb.log"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
NC='\033[0m'

log_info()  { echo -e "${GREEN}[INFO]${NC} $*"; }
log_warn()  { echo -e "${YELLOW}[WARN]${NC} $*"; }
log_error() { echo -e "${RED}[ERROR]${NC} $*"; }
log_step()  { echo -e "${CYAN}[STEP]${NC} $*"; }


kill_old_processes() {
    local pids
    pids=$(pgrep -x "neuroarb" 2>/dev/null || true)
    if [[ -n "$pids" ]]; then
        log_warn "Killing old neuroarb processes: $pids"
        echo "$pids" | xargs kill -9 2>/dev/null || true
        sleep 1
    fi

    pkill -9 -f "brain_ml" 2>/dev/null || true
    sleep 1

    rm -f "$BRAIN_PID_FILE" "$BACKEND_PID_FILE"

    rm -f /tmp/neuroarb_brain.sock
}

is_running() {
    local pid_file="$1"
    if [[ -f "$pid_file" ]]; then
        local pid
        pid=$(cat "$pid_file")
        if kill -0 "$pid" 2>/dev/null; then
            return 0
        fi
        rm -f "$pid_file"
    fi
    return 1
}

wait_for_socket() {
    local socket="$1"
    local timeout="$2"
    local elapsed=0
    while [[ ! -S "$socket" ]] && [[ $elapsed -lt $timeout ]]; do
        sleep 1
        elapsed=$((elapsed + 1))
    done
    [[ -S "$socket" ]]
}


start_brain_ml() {
    log_step "Starting Brain ML (Python gRPC)..."

    mkdir -p "$SCRIPT_DIR/logs" "$SCRIPT_DIR/data"

    export PYTHONPATH="${SCRIPT_DIR}:${SCRIPT_DIR}/brain_ml/proto${PYTHONPATH:+:$PYTHONPATH}"
    export PROJECT_ROOT="$SCRIPT_DIR"

    # Use venv python (packages installed there)
    local PYTHON="$SCRIPT_DIR/brain_ml/venv/bin/python3"
    if [[ ! -x "$PYTHON" ]]; then
        PYTHON="python3"
        log_warn "Venv python not found, falling back to system python3"
    fi

    # Python logger already writes to logs/brain_ml.log via FileHandler;
    # redirect stdout/stderr to /dev/null to avoid duplicate lines.
    nohup "$PYTHON" "$SCRIPT_DIR/brain_ml/server.py" \
        > /dev/null 2>&1 &
    local pid=$!
    echo "$pid" > "$BRAIN_PID_FILE"

    log_info "Brain ML started (PID: $pid)"

    log_info "Waiting for gRPC socket..."
    if wait_for_socket /tmp/neuroarb_brain.sock 30; then
        log_info "Brain ML gRPC ready on unix:///tmp/neuroarb_brain.sock"
    else
        log_warn "Socket not yet available (Brain ML may still be initializing)"
        if ! kill -0 "$pid" 2>/dev/null; then
            log_error "Brain ML failed to start! Check: tail -50 $BRAIN_LOG"
            tail -10 "$BRAIN_LOG"
            return 1
        fi
    fi
}


start_backend() {
    log_step "Starting Go Backend..."

    # Full rebuild: vet + build
    log_info "Running go vet..."
    if ! go vet "$SCRIPT_DIR/cmd/neuroarb/" 2>&1; then
        log_error "go vet failed!"
        return 1
    fi

    log_info "Building backend binary..."
    if ! go build -o "$SCRIPT_DIR/neuroarb" "$SCRIPT_DIR/cmd/neuroarb/"; then
        log_error "go build failed!"
        return 1
    fi

    local bin_size
    bin_size=$(du -h "$SCRIPT_DIR/neuroarb" | cut -f1)
    log_info "Build OK: neuroarb ($bin_size)"

    if [[ -f "$SCRIPT_DIR/.env" ]]; then
        set -a
        source "$SCRIPT_DIR/.env"
        set +a
    fi

    # Contract auto-config disabled — run MANUALLY after first deploy only:
    #   cd neuroarb && go run ./cmd/configure_arbitrum_contract
    # Running at every startup wastes gas (~$0.50) and exhausts Alchemy rate limit.
    # The Go backend pre-loads approval caches from ChainRegistry at startup.

    GOGC=200 GOMEMLIMIT=6GiB nohup "$SCRIPT_DIR/neuroarb" \
        -config "$SCRIPT_DIR/configs/config.yaml" \
        >> "$BACKEND_LOG" 2>&1 &
    local pid=$!
    echo "$pid" > "$BACKEND_PID_FILE"

    log_info "Backend started (PID: $pid)"

    local elapsed=0
    while ! curl -s http://localhost:8080/api/v1/health > /dev/null 2>&1 && [[ $elapsed -lt 10 ]]; do
        sleep 1
        elapsed=$((elapsed + 1))
    done

    if curl -s http://localhost:8080/api/v1/health > /dev/null 2>&1; then
        log_info "Backend API ready on :8080"
    else
        if ! kill -0 "$pid" 2>/dev/null; then
            log_error "Backend failed to start! Check: tail -50 $BACKEND_LOG"
            tail -10 "$BACKEND_LOG"
            return 1
        fi
        log_warn "API not yet responding (backend may still be initializing)"
    fi
}


cmd_start() {
    echo -e "${CYAN}═══════════════════════════════════════${NC}"
    echo -e "${CYAN}  NEUROARB — Starting All Services     ${NC}"
    echo -e "${CYAN}═══════════════════════════════════════${NC}"

    kill_old_processes

    start_brain_ml || return 1

    # 2. Go Backend
    start_backend || return 1

    echo ""
    echo -e "${GREEN}═══════════════════════════════════════${NC}"
    echo -e "${GREEN}  All services started successfully!   ${NC}"
    echo -e "${GREEN}═══════════════════════════════════════${NC}"
    echo ""
    echo "  Brain ML:  PID $(cat "$BRAIN_PID_FILE") | unix:///tmp/neuroarb_brain.sock + :50051"
    echo "  Backend:   PID $(cat "$BACKEND_PID_FILE") | http://localhost:8080"
    echo "  Metrics:   http://localhost:9091/metrics"
    echo ""
    echo "  Logs:      tail -f $BRAIN_LOG"
    echo "             tail -f $BACKEND_LOG"
    echo ""
    echo "  Stop:      ./start.sh stop"
}

cmd_stop() {
    echo -e "${YELLOW}Stopping NEUROARB...${NC}"

    if is_running "$BACKEND_PID_FILE"; then
        local pid
        pid=$(cat "$BACKEND_PID_FILE")
        log_info "Stopping Backend (PID: $pid)..."
        kill -TERM "$pid" 2>/dev/null || true

        # Wait up to 10 seconds for graceful shutdown (brain state save etc.)
        local elapsed=0
        while kill -0 "$pid" 2>/dev/null && [[ $elapsed -lt 10 ]]; do
            sleep 1
            elapsed=$((elapsed + 1))
        done

        if kill -0 "$pid" 2>/dev/null; then
            log_warn "Backend did not exit in 10s, sending SIGKILL"
            kill -9 "$pid" 2>/dev/null || true
        else
            log_info "Backend exited gracefully after ${elapsed}s"
        fi
        rm -f "$BACKEND_PID_FILE"
    fi

    if is_running "$BRAIN_PID_FILE"; then
        local pid
        pid=$(cat "$BRAIN_PID_FILE")
        log_info "Stopping Brain ML (PID: $pid)..."
        kill -TERM "$pid" 2>/dev/null || true

        local elapsed=0
        while kill -0 "$pid" 2>/dev/null && [[ $elapsed -lt 5 ]]; do
            sleep 1
            elapsed=$((elapsed + 1))
        done

        if kill -0 "$pid" 2>/dev/null; then
            kill -9 "$pid" 2>/dev/null || true
        fi
        rm -f "$BRAIN_PID_FILE"
    fi

    kill_old_processes

    log_info "All services stopped"
}

cmd_restart() {
    cmd_stop
    sleep 1
    cmd_start
}

cmd_status() {
    echo -e "${CYAN}═══ NEUROARB Status ═══${NC}"

    if is_running "$BRAIN_PID_FILE"; then
        echo -e "  Brain ML:  ${GREEN}RUNNING${NC} (PID: $(cat "$BRAIN_PID_FILE"))"
    else
        echo -e "  Brain ML:  ${RED}STOPPED${NC}"
    fi

    if is_running "$BACKEND_PID_FILE"; then
        echo -e "  Backend:   ${GREEN}RUNNING${NC} (PID: $(cat "$BACKEND_PID_FILE"))"
        if curl -s http://localhost:8080/api/v1/health > /dev/null 2>&1; then
            echo -e "  API:       ${GREEN}HEALTHY${NC}"
        else
            echo -e "  API:       ${YELLOW}NOT RESPONDING${NC}"
        fi
    else
        echo -e "  Backend:   ${RED}STOPPED${NC}"
    fi

    if [[ -S /tmp/neuroarb_brain.sock ]]; then
        echo -e "  gRPC sock: ${GREEN}EXISTS${NC}"
    else
        echo -e "  gRPC sock: ${RED}MISSING${NC}"
    fi
}

cmd_logs() {
    tail -f "$BRAIN_LOG" "$BACKEND_LOG"
}

# Main

case "${1:-start}" in
    start)   cmd_start   ;;
    stop)    cmd_stop    ;;
    restart) cmd_restart ;;
    status)  cmd_status  ;;
    logs)    cmd_logs    ;;
    *)
        echo "Usage: $0 {start|stop|restart|status|logs}"
        exit 1
        ;;
esac
