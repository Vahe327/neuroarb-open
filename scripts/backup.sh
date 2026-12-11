#!/bin/bash
# Backup NeuroArb data
# Usage: ./scripts/backup.sh [--output /path/to/backup]

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(dirname "$SCRIPT_DIR")"
DATA_DIR="$PROJECT_DIR/data"

TIMESTAMP=$(date +%Y%m%d_%H%M%S)
BACKUP_DIR=${1:-"$PROJECT_DIR/backups/$TIMESTAMP"}

# Parse arguments
while [[ $# -gt 0 ]]; do
    case $1 in
        --output|-o)
            BACKUP_DIR="$2"
            shift 2
            ;;
        *)
            shift
            ;;
    esac
done

mkdir -p "$BACKUP_DIR"

echo "Creating backup at: $BACKUP_DIR"
echo "Timestamp: $TIMESTAMP"

# Backup SQLite database
if [ -f "$DATA_DIR/sqlite/neuroarb.db" ]; then
    echo "Backing up SQLite database..."
    cp "$DATA_DIR/sqlite/neuroarb.db" "$BACKUP_DIR/neuroarb.db"
    echo "SQLite backup completed"
fi

# Backup configuration
echo "Backing up configuration..."
cp -r "$PROJECT_DIR/configs" "$BACKUP_DIR/configs"
echo "Configuration backup completed"

# Backup environment files (without secrets)
echo "Backing up environment template..."
if [ -f "$PROJECT_DIR/.env.example" ]; then
    cp "$PROJECT_DIR/.env.example" "$BACKUP_DIR/.env.example"
fi

# Create backup manifest
cat > "$BACKUP_DIR/manifest.json" << EOF
{
  "timestamp": "$TIMESTAMP",
  "version": "1.0.0",
  "contents": [
    "neuroarb.db",
    "configs/",
    ".env.example"
  ],
  "notes": "Backup created by scripts/backup.sh"
}
EOF

# Create compressed archive
ARCHIVE_NAME="neuroarb_backup_$TIMESTAMP.tar.gz"
echo "Creating archive: $ARCHIVE_NAME"
tar -czf "$PROJECT_DIR/backups/$ARCHIVE_NAME" -C "$BACKUP_DIR" .

# Cleanup temporary directory
rm -rf "$BACKUP_DIR"

echo ""
echo "Backup completed successfully!"
echo "Archive: $PROJECT_DIR/backups/$ARCHIVE_NAME"
echo ""
echo "To restore, extract the archive and:"
echo "  1. Copy neuroarb.db to data/sqlite/"
echo "  2. Copy configs/ to project root"
echo "  3. Update .env files with your secrets"
