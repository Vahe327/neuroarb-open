#!/bin/bash
set -e

# NeuroArb Server Setup Script
# Run once on a fresh server to set up the project

REPO_URL="https://github.com/Vahe327/NeuroArbitrage.git"
INSTALL_DIR="/opt/neuroarb"
SERVICE_NAME="neuroarb"

echo "=== NeuroArb Server Setup ==="

# Check Go is installed
if ! command -v go &>/dev/null; then
    echo "ERROR: Go is not installed. Install Go 1.22+ first."
    echo "  wget https://go.dev/dl/go1.24.1.linux-amd64.tar.gz"
    echo "  sudo tar -C /usr/local -xzf go1.24.1.linux-amd64.tar.gz"
    echo "  echo 'export PATH=\$PATH:/usr/local/go/bin' >> ~/.bashrc"
    exit 1
fi

echo "Go version: $(go version)"

# Clone repo if not exists
if [ ! -d "$INSTALL_DIR/.git" ]; then
    echo "Cloning repository..."
    git clone "$REPO_URL" "$INSTALL_DIR"
else
    echo "Repository already exists at $INSTALL_DIR"
    cd "$INSTALL_DIR"
    git pull origin main
fi

cd "$INSTALL_DIR"

# Create directories
mkdir -p logs data deploy build

# Build
echo "Building neuroarb..."
make build
cp build/neuroarb ./neuroarb

# Setup .env if not exists
if [ ! -f .env ]; then
    echo "Creating .env from template..."
    cp .env.example .env
    echo "IMPORTANT: Edit .env with your real secrets!"
fi

# Setup config if not exists
if [ ! -f configs/config.yaml ]; then
    echo "WARNING: configs/config.yaml not found."
    echo "Copy your config.yaml to configs/config.yaml"
fi

# Install systemd services
echo "Installing systemd services..."
sudo cp deploy/neuroarb.service /etc/systemd/system/neuroarb.service
sudo cp deploy/brain_ml.service /etc/systemd/system/brain_ml.service
sudo systemctl daemon-reload
sudo systemctl enable neuroarb brain_ml

echo ""
echo "=== Setup Complete ==="
echo ""
echo "Next steps:"
echo "  1. Edit .env with your secrets: nano $INSTALL_DIR/.env"
echo "  2. Place configs/config.yaml"
echo "  3. Start services:"
echo "     sudo systemctl start brain_ml"
echo "     sudo systemctl start neuroarb"
echo "  4. Check status:"
echo "     sudo systemctl status neuroarb"
echo "     sudo systemctl status brain_ml"
echo "  5. View logs:"
echo "     tail -f $INSTALL_DIR/logs/neuroarb.log"
