.PHONY: all build run test clean deps lint fmt vet install help

# Build variables
BINARY_NAME=neuroarb
BUILD_DIR=./build
CMD_DIR=./cmd/neuroarb
VERSION=$(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT=$(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
BUILD_DATE=$(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS=-ldflags "-X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(BUILD_DATE)"

# Go variables
GOCMD=go
GOBUILD=$(GOCMD) build
GORUN=$(GOCMD) run
GOTEST=$(GOCMD) test
GOGET=$(GOCMD) get
GOMOD=$(GOCMD) mod
GOFMT=$(GOCMD) fmt
GOVET=$(GOCMD) vet

# Default target
all: deps build

# Build the application
build:
	@echo "Building $(BINARY_NAME)..."
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME) $(CMD_DIR)
	@echo "Build complete: $(BUILD_DIR)/$(BINARY_NAME)"

# Build for production
build-prod:
	@echo "Building $(BINARY_NAME) for production..."
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 $(GOBUILD) $(LDFLAGS) -a -installsuffix cgo -o $(BUILD_DIR)/$(BINARY_NAME) $(CMD_DIR)
	@echo "Production build complete: $(BUILD_DIR)/$(BINARY_NAME)"

# Run the application
run:
	@echo "Running $(BINARY_NAME)..."
	$(GORUN) $(CMD_DIR) -config configs/config.yaml

# Run in development mode
run-dev:
	@echo "Running $(BINARY_NAME) in development mode..."
	$(GORUN) $(CMD_DIR) -config configs/config.yaml

# Run with hot reload (requires air: go install github.com/cosmtrek/air@latest)
dev:
	@which air > /dev/null || (echo "Installing air..." && go install github.com/cosmtrek/air@latest)
	air

# Validate configuration
validate:
	@echo "Validating configuration..."
	$(GORUN) $(CMD_DIR) -config configs/config.yaml -validate

# Run tests
test:
	@echo "Running tests..."
	$(GOTEST) -v -race -cover ./...

# Run tests with coverage
test-coverage:
	@echo "Running tests with coverage..."
	$(GOTEST) -v -race -coverprofile=coverage.out ./...
	$(GOCMD) tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

# Run benchmarks
bench:
	@echo "Running benchmarks..."
	$(GOTEST) -bench=. -benchmem ./...

# Download dependencies
deps:
	@echo "Downloading dependencies..."
	$(GOMOD) download
	$(GOMOD) tidy
	@echo "Dependencies downloaded"

# Update dependencies
deps-update:
	@echo "Updating dependencies..."
	$(GOGET) -u ./...
	$(GOMOD) tidy
	@echo "Dependencies updated"

# Format code
fmt:
	@echo "Formatting code..."
	$(GOFMT) ./...
	@echo "Code formatted"

# Run go vet
vet:
	@echo "Running vet..."
	$(GOVET) ./...
	@echo "Vet complete"

# Run linter (requires golangci-lint)
lint:
	@which golangci-lint > /dev/null || (echo "Installing golangci-lint..." && go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest)
	@echo "Running linter..."
	golangci-lint run ./...
	@echo "Lint complete"

# Install the application
install: build
	@echo "Installing $(BINARY_NAME)..."
	cp $(BUILD_DIR)/$(BINARY_NAME) $(GOPATH)/bin/
	@echo "Installed to $(GOPATH)/bin/$(BINARY_NAME)"

# Clean build artifacts
clean:
	@echo "Cleaning..."
	rm -rf $(BUILD_DIR)
	rm -f coverage.out coverage.html
	$(GOCMD) clean
	@echo "Clean complete"

# Generate code (if needed)
generate:
	@echo "Generating code..."
	$(GOCMD) generate ./...
	@echo "Code generation complete"

# Check for security vulnerabilities
security:
	@which gosec > /dev/null || (echo "Installing gosec..." && go install github.com/securego/gosec/v2/cmd/gosec@latest)
	@echo "Running security scan..."
	gosec ./...

# Initialize project (first time setup)
init:
	@echo "Initializing project..."
	@mkdir -p configs data logs
	@test -f configs/config.yaml || cp configs/config.example.yaml configs/config.yaml
	@echo "Project initialized"
	@echo "Edit configs/config.yaml with your settings"

# Create encrypted key file
create-key:
	@echo "Creating encrypted key file..."
	@read -p "Enter encryption password: " -s password; \
	echo ""; \
	read -p "Enter private key: " -s privkey; \
	echo ""; \
	$(GORUN) $(CMD_DIR) -create-key -password "$$password" -key "$$privkey" -output data/wallet.enc

# Show help
help:
	@echo "NeuroArb Makefile"
	@echo ""
	@echo "Usage:"
	@echo "  make              - Download deps and build"
	@echo "  make build        - Build the application"
	@echo "  make build-prod   - Build for production (static binary)"
	@echo "  make run          - Run the application"
	@echo "  make run-dev      - Run in development mode"
	@echo "  make dev          - Run with hot reload"
	@echo "  make validate     - Validate configuration"
	@echo "  make test         - Run tests"
	@echo "  make test-coverage- Run tests with coverage"
	@echo "  make bench        - Run benchmarks"
	@echo "  make deps         - Download dependencies"
	@echo "  make deps-update  - Update dependencies"
	@echo "  make fmt          - Format code"
	@echo "  make vet          - Run go vet"
	@echo "  make lint         - Run linter"
	@echo "  make install      - Install to GOPATH/bin"
	@echo "  make clean        - Clean build artifacts"
	@echo "  make generate     - Generate code"
	@echo "  make security     - Run security scan"
	@echo "  make init         - Initialize project"
	@echo "  make help         - Show this help"
