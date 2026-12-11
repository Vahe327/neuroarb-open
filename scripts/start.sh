#!/bin/bash
# Start NeuroArb Trading Bot
# Usage: ./scripts/start.sh [production|development]

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(dirname "$SCRIPT_DIR")"

# Load environment
ENV=${1:-development}
ENV_FILE="$PROJECT_DIR/.env.$ENV"

if [ -f "$ENV_FILE" ]; then
    export $(grep -v '^#' "$ENV_FILE" | xargs)
fi

# Set default values
export APP_ENV=${APP_ENV:-$ENV}
export API_PORT=${API_PORT:-8080}
export LOG_LEVEL=${LOG_LEVEL:-info}

# Check required environment variables
check_required_vars() {
    local missing=()

    [ -z "$TON_API_KEY" ] && missing+=("TON_API_KEY")
    [ -z "$BSC_RPC_URL" ] && missing+=("BSC_RPC_URL")
    [ -z "$ARB_RPC_URL" ] && missing+=("ARB_RPC_URL")
    [ -z "$REDIS_URL" ] && missing+=("REDIS_URL")
    [ -z "$CLICKHOUSE_HOST" ] && missing+=("CLICKHOUSE_HOST")

    if [ ${#missing[@]} -ne 0 ]; then
        echo "ERROR: Missing required environment variables:"
        printf '  - %s\n' "${missing[@]}"
        exit 1
    fi
}

# Create data directories
mkdir -p "$PROJECT_DIR/data/logs"
mkdir -p "$PROJECT_DIR/data/sqlite"

# Check if already running
PID_FILE="$PROJECT_DIR/data/neuroarb.pid"
if [ -f "$PID_FILE" ]; then
    PID=$(cat "$PID_FILE")
    if ps -p "$PID" > /dev/null 2>&1; then
        echo "NeuroArb is already running (PID: $PID)"
        exit 1
    fi
fi

# Run database migrations
echo "Running database migrations..."
"$PROJECT_DIR/bin/neuroarb" migrate

# Start the bot
echo "Starting NeuroArb Trading Bot..."
echo "Environment: $APP_ENV"
echo "API Port: $API_PORT"
echo "Log Level: $LOG_LEVEL"

if [ "$APP_ENV" = "production" ]; then
    check_required_vars

    # Production mode - run in background with logging
    nohup "$PROJECT_DIR/bin/neuroarb" run \
        --config "$PROJECT_DIR/configs/config.yaml" \
        > "$PROJECT_DIR/data/logs/neuroarb.log" 2>&1 &

    echo $! > "$PID_FILE"
    echo "NeuroArb started in background (PID: $(cat $PID_FILE))"
    echo "Logs: $PROJECT_DIR/data/logs/neuroarb.log"
else
    # Development mode - run in foreground
    echo "Running in development mode (foreground)..."
    "$PROJECT_DIR/bin/neuroarb" run --config "$PROJECT_DIR/configs/config.yaml"
fi
