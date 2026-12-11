#!/bin/bash
# Stop NeuroArb Trading Bot
# Usage: ./scripts/stop.sh [--force]

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(dirname "$SCRIPT_DIR")"
PID_FILE="$PROJECT_DIR/data/neuroarb.pid"

FORCE=false
if [ "$1" = "--force" ] || [ "$1" = "-f" ]; then
    FORCE=true
fi

if [ ! -f "$PID_FILE" ]; then
    echo "NeuroArb is not running (no PID file found)"
    exit 0
fi

PID=$(cat "$PID_FILE")

if ! ps -p "$PID" > /dev/null 2>&1; then
    echo "NeuroArb is not running (stale PID file)"
    rm -f "$PID_FILE"
    exit 0
fi

echo "Stopping NeuroArb Trading Bot (PID: $PID)..."

if [ "$FORCE" = true ]; then
    echo "Force stopping..."
    kill -9 "$PID" 2>/dev/null || true
else
    # Graceful shutdown with SIGTERM
    kill -TERM "$PID" 2>/dev/null || true

    # Wait for graceful shutdown (max 30 seconds)
    TIMEOUT=30
    while ps -p "$PID" > /dev/null 2>&1 && [ $TIMEOUT -gt 0 ]; do
        echo "Waiting for graceful shutdown... ($TIMEOUT seconds remaining)"
        sleep 1
        TIMEOUT=$((TIMEOUT - 1))
    done

    # Force kill if still running
    if ps -p "$PID" > /dev/null 2>&1; then
        echo "Graceful shutdown timed out, force killing..."
        kill -9 "$PID" 2>/dev/null || true
    fi
fi

rm -f "$PID_FILE"
echo "NeuroArb stopped successfully"
