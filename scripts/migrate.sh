#!/bin/bash
# Run database migrations for NeuroArb
# Usage: ./scripts/migrate.sh [up|down|status] [--env development|production]

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(dirname "$SCRIPT_DIR")"
MIGRATIONS_DIR="$PROJECT_DIR/migrations"

COMMAND=${1:-up}
ENV="development"

# Parse arguments
while [[ $# -gt 0 ]]; do
    case $1 in
        --env)
            ENV="$2"
            shift 2
            ;;
        up|down|status|create)
            COMMAND="$1"
            shift
            ;;
        *)
            shift
            ;;
    esac
done

# Load environment
ENV_FILE="$PROJECT_DIR/.env.$ENV"
if [ -f "$ENV_FILE" ]; then
    export $(grep -v '^#' "$ENV_FILE" | xargs)
fi

echo "Running migrations ($COMMAND) for environment: $ENV"

# ClickHouse migrations
run_clickhouse_migrations() {
    echo "=== ClickHouse Migrations ==="

    if [ -z "$CLICKHOUSE_HOST" ]; then
        echo "CLICKHOUSE_HOST not set, skipping ClickHouse migrations"
        return
    fi

    CLICKHOUSE_DB=${CLICKHOUSE_DATABASE:-neuroarb}
    CLICKHOUSE_USER=${CLICKHOUSE_USER:-default}
    CLICKHOUSE_PASS=${CLICKHOUSE_PASSWORD:-}

    for migration in "$MIGRATIONS_DIR/clickhouse"/*.sql; do
        if [ -f "$migration" ]; then
            filename=$(basename "$migration")
            echo "Applying: $filename"

            if [ -n "$CLICKHOUSE_PASS" ]; then
                clickhouse-client \
                    --host="$CLICKHOUSE_HOST" \
                    --database="$CLICKHOUSE_DB" \
                    --user="$CLICKHOUSE_USER" \
                    --password="$CLICKHOUSE_PASS" \
                    --multiquery < "$migration"
            else
                clickhouse-client \
                    --host="$CLICKHOUSE_HOST" \
                    --database="$CLICKHOUSE_DB" \
                    --user="$CLICKHOUSE_USER" \
                    --multiquery < "$migration"
            fi

            echo "Applied: $filename"
        fi
    done

    echo "ClickHouse migrations completed"
}

# SQLite migrations (embedded in the app)
run_sqlite_migrations() {
    echo "=== SQLite Migrations ==="
    echo "SQLite migrations are embedded in the application"
    echo "They will be applied on first run"
}

# Run migrations based on command
case $COMMAND in
    up)
        run_clickhouse_migrations
        run_sqlite_migrations
        ;;
    down)
        echo "Down migrations not implemented - use manual SQL"
        ;;
    status)
        echo "Migration status check..."
        "$PROJECT_DIR/bin/neuroarb" migrate --status 2>/dev/null || echo "Run the application to check migration status"
        ;;
    create)
        # Create new migration file
        if [ -z "$2" ]; then
            echo "Usage: ./scripts/migrate.sh create <migration_name>"
            exit 1
        fi
        TIMESTAMP=$(date +%Y%m%d%H%M%S)
        MIGRATION_NAME="$2"
        MIGRATION_FILE="$MIGRATIONS_DIR/clickhouse/${TIMESTAMP}_${MIGRATION_NAME}.sql"
        cat > "$MIGRATION_FILE" << 'EOF'
-- Migration: ${MIGRATION_NAME}
-- Created: ${TIMESTAMP}

-- Add your migration SQL here
EOF
        echo "Created: $MIGRATION_FILE"
        ;;
    *)
        echo "Unknown command: $COMMAND"
        echo "Usage: ./scripts/migrate.sh [up|down|status|create]"
        exit 1
        ;;
esac

echo "Done"
