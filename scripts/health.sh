#!/bin/bash
# Health check for NeuroArb Trading Bot
# Usage: ./scripts/health.sh [--json] [--verbose]

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(dirname "$SCRIPT_DIR")"

JSON_OUTPUT=false
VERBOSE=false
API_HOST=${API_HOST:-localhost}
API_PORT=${API_PORT:-8080}

# Parse arguments
while [[ $# -gt 0 ]]; do
    case $1 in
        --json|-j)
            JSON_OUTPUT=true
            shift
            ;;
        --verbose|-v)
            VERBOSE=true
            shift
            ;;
        --port|-p)
            API_PORT="$2"
            shift 2
            ;;
        *)
            shift
            ;;
    esac
done

# Check functions
check_process() {
    local pid_file="$PROJECT_DIR/data/neuroarb.pid"
    if [ -f "$pid_file" ]; then
        local pid=$(cat "$pid_file")
        if ps -p "$pid" > /dev/null 2>&1; then
            echo "running:$pid"
            return 0
        fi
    fi
    echo "stopped:0"
    return 1
}

check_api() {
    local response
    response=$(curl -s -o /dev/null -w "%{http_code}" "http://$API_HOST:$API_PORT/health" 2>/dev/null || echo "000")
    if [ "$response" = "200" ]; then
        echo "healthy"
        return 0
    fi
    echo "unhealthy:$response"
    return 1
}

check_redis() {
    if [ -z "$REDIS_URL" ]; then
        echo "not_configured"
        return 1
    fi
    if redis-cli -u "$REDIS_URL" ping 2>/dev/null | grep -q "PONG"; then
        echo "connected"
        return 0
    fi
    echo "disconnected"
    return 1
}

check_clickhouse() {
    if [ -z "$CLICKHOUSE_HOST" ]; then
        echo "not_configured"
        return 1
    fi
    if clickhouse-client --host="$CLICKHOUSE_HOST" --query="SELECT 1" 2>/dev/null | grep -q "1"; then
        echo "connected"
        return 0
    fi
    echo "disconnected"
    return 1
}

get_api_status() {
    curl -s "http://$API_HOST:$API_PORT/api/v1/status" 2>/dev/null || echo "{}"
}

# Run checks
PROCESS_STATUS=$(check_process) || true
API_STATUS=$(check_api) || true
REDIS_STATUS=$(check_redis) || true
CLICKHOUSE_STATUS=$(check_clickhouse) || true

# Calculate overall health
OVERALL="healthy"
if [[ "$PROCESS_STATUS" == stopped* ]] || [[ "$API_STATUS" == unhealthy* ]]; then
    OVERALL="unhealthy"
fi

if [ "$JSON_OUTPUT" = true ]; then
    # JSON output
    cat << EOF
{
  "status": "$OVERALL",
  "timestamp": "$(date -Iseconds)",
  "checks": {
    "process": {
      "status": "${PROCESS_STATUS%%:*}",
      "pid": "${PROCESS_STATUS##*:}"
    },
    "api": {
      "status": "${API_STATUS%%:*}",
      "port": $API_PORT
    },
    "redis": {
      "status": "$REDIS_STATUS"
    },
    "clickhouse": {
      "status": "$CLICKHOUSE_STATUS"
    }
  }
}
EOF
else
    # Human-readable output
    echo "========================================="
    echo "NeuroArb Health Check"
    echo "========================================="
    echo "Timestamp: $(date)"
    echo ""
    echo "Status: $OVERALL"
    echo ""
    echo "Checks:"
    echo "  Process:    ${PROCESS_STATUS%%:*} (PID: ${PROCESS_STATUS##*:})"
    echo "  API:        ${API_STATUS%%:*} (port $API_PORT)"
    echo "  Redis:      $REDIS_STATUS"
    echo "  ClickHouse: $CLICKHOUSE_STATUS"

    if [ "$VERBOSE" = true ]; then
        echo ""
        echo "API Status Response:"
        get_api_status | jq . 2>/dev/null || echo "  (Could not fetch API status)"
    fi

    echo "========================================="
fi

# Exit with appropriate code
if [ "$OVERALL" = "healthy" ]; then
    exit 0
else
    exit 1
fi
