#!/bin/bash
# NeuroArb Solana Flash Arb - Deployment Script
#
# Prerequisites:
#   - Rust + cargo installed
#   - Solana CLI installed: sh -c "$(curl -sSfL https://release.solana.com/stable/install)"
#   - Anchor CLI installed: cargo install --git https://github.com/coral-xyz/anchor anchor-cli
#   - Wallet configured: solana-keygen new (or import existing)
#
# Usage:
#   chmod +x deploy.sh
#   ./deploy.sh devnet    # Deploy to devnet (test)
#   ./deploy.sh mainnet   # Deploy to mainnet

set -euo pipefail

CLUSTER="${1:-devnet}"
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
DEPLOY_JSON="$SCRIPT_DIR/../deployments.json"

echo "============================================================"
echo "  NeuroArb Solana FlashArb Deployment"
echo "  Cluster: $CLUSTER"
echo "============================================================"

# Configure cluster
if [ "$CLUSTER" = "mainnet" ]; then
    solana config set --url https://api.mainnet-beta.solana.com
    echo "WARNING: Deploying to MAINNET. Ctrl+C to cancel (5s)..."
    sleep 5
elif [ "$CLUSTER" = "devnet" ]; then
    solana config set --url https://api.devnet.solana.com
    echo "Deploying to devnet..."
else
    echo "ERROR: Unknown cluster '$CLUSTER'. Use 'devnet' or 'mainnet'"
    exit 1
fi

# Show wallet info
WALLET=$(solana address)
BALANCE=$(solana balance --lamports | awk '{print $1}')
BALANCE_SOL=$(echo "scale=4; $BALANCE / 1000000000" | bc)
echo ""
echo "  Wallet:  $WALLET"
echo "  Balance: $BALANCE_SOL SOL"
echo ""

# Check minimum balance (3 SOL for deployment)
MIN_BALANCE=3000000000
if [ "$BALANCE" -lt "$MIN_BALANCE" ]; then
    if [ "$CLUSTER" = "devnet" ]; then
        echo "  Low balance. Requesting airdrop..."
        solana airdrop 2
        sleep 5
    else
        echo "ERROR: Need at least 3 SOL for deployment. Current: $BALANCE_SOL SOL"
        exit 1
    fi
fi

# Step 1: Generate program keypair if not exists
echo "[1/5] Checking program keypair..."
KEYPAIR_DIR="$SCRIPT_DIR/target/deploy"
KEYPAIR_FILE="$KEYPAIR_DIR/flash_arb-keypair.json"

mkdir -p "$KEYPAIR_DIR"

if [ ! -f "$KEYPAIR_FILE" ]; then
    echo "  Generating program keypair (looking for FLASH prefix)..."
    solana-keygen grind --starts-with FLASH:1 --count 1
    GENERATED=$(ls FLASH*.json 2>/dev/null | head -1)
    if [ -n "$GENERATED" ]; then
        mv "$GENERATED" "$KEYPAIR_FILE"
    else
        echo "  Prefix grind failed, generating random keypair..."
        solana-keygen new --outfile "$KEYPAIR_FILE" --no-bip39-passphrase --force
    fi
fi

PROGRAM_ID=$(solana address -k "$KEYPAIR_FILE")
echo "  Program ID: $PROGRAM_ID"

# Step 2: Update program ID in source
echo ""
echo "[2/5] Updating program ID in source..."
FLASH_ARB="$SCRIPT_DIR/flash_arb.rs"
if [ -f "$FLASH_ARB" ]; then
    # Replace declare_id! line
    sed -i "s|declare_id!(\"[^\"]*\")|declare_id!(\"$PROGRAM_ID\")|" "$FLASH_ARB"
    echo "  Updated declare_id! in flash_arb.rs"
fi

# Step 3: Build
echo ""
echo "[3/5] Building program..."
cd "$SCRIPT_DIR"
if [ -f "Anchor.toml" ]; then
    # Update Anchor.toml with program ID
    sed -i "s|flash_arb = \"[^\"]*\"|flash_arb = \"$PROGRAM_ID\"|g" Anchor.toml
    anchor build
else
    echo "  WARNING: No Anchor.toml found. Building with cargo..."
    cargo build-bpf
fi

# Step 4: Deploy
echo ""
echo "[4/5] Deploying program..."
if [ -f "Anchor.toml" ]; then
    anchor deploy --provider.cluster "$CLUSTER"
else
    solana program deploy \
        --program-id "$KEYPAIR_FILE" \
        target/deploy/flash_arb.so
fi

echo "  Program deployed at: $PROGRAM_ID"

# Step 5: Save deployment info
echo ""
echo "[5/5] Saving deployment info..."

DEPLOY_INFO="{
  \"cluster\": \"$CLUSTER\",
  \"program_id\": \"$PROGRAM_ID\",
  \"deployer\": \"$WALLET\",
  \"timestamp\": \"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"
}"

echo "$DEPLOY_INFO" > "$SCRIPT_DIR/deployment_${CLUSTER}.json"
echo "  Saved to deployment_${CLUSTER}.json"

# Update main deployments.json if exists
if [ -f "$DEPLOY_JSON" ]; then
    python3 -c "
import json, sys
with open('$DEPLOY_JSON', 'r') as f:
    cfg = json.load(f)
sol = cfg['networks']['solana']['mainnet']['contracts']['FlashArb']
sol['program_id'] = '$PROGRAM_ID'
sol['deployer'] = '$WALLET'
with open('$DEPLOY_JSON', 'w') as f:
    json.dump(cfg, f, indent=2)
print('  Updated deployments.json')
" 2>/dev/null || true
fi

echo ""
echo "============================================================"
echo "  DEPLOYMENT COMPLETE"
echo "============================================================"
echo "  Program ID:  $PROGRAM_ID"
echo "  Cluster:     $CLUSTER"
echo "  Deployer:    $WALLET"
echo "============================================================"
echo ""
echo "Next steps:"
echo "  1. Initialize the program:"
echo "  2. Set brain address"
echo "  3. Create bot token accounts"
echo "  4. Test with small trades on devnet first!"
