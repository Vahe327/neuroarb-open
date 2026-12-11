package evm

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

var (
	ErrNoHealthyRPCs    = errors.New("no healthy RPC endpoints available")
	ErrConnectionFailed = errors.New("failed to connect to RPC")
	ErrPoolClosed       = errors.New("RPC pool is closed")
)

// RPCConnection represents a connection to an RPC endpoint
type RPCConnection struct {
	URL         string
	Client      *ethclient.Client
	RPC         *rpc.Client
	Latency     time.Duration
	Healthy     bool
	LastCheck   time.Time
	BlockHeight uint64
	ChainID     int64
	IsWebSocket bool
	IsIPC       bool // Unix socket — fastest, no rate limits
	mu          sync.RWMutex
}

// RPCPool manages a pool of RPC connections
type RPCPool struct {
	connections   []*RPCConnection
	chainID       int64
	chainName     string
	mu            sync.RWMutex
	healthTick    *time.Ticker
	ctx           context.Context
	cancel        context.CancelFunc
	closed        bool
	checkInterval time.Duration
	rr            uint64
}

// NewRPCPool creates a new RPC pool
func NewRPCPool(chainID int64, chainName string, primaryURL string, backupURLs []string) (*RPCPool, error) {
	return NewRPCPoolWithIPC(chainID, chainName, primaryURL, backupURLs, "")
}

// NewRPCPoolWithIPC creates a new RPC pool with optional IPC socket priority.
// If ipcPath is set and the socket exists, it becomes the primary connection (~0.1ms latency).
// HTTP/WS endpoints serve as fallbacks.
func NewRPCPoolWithIPC(chainID int64, chainName string, primaryURL string, backupURLs []string, ipcPath string) (*RPCPool, error) {
	if primaryURL == "" && ipcPath == "" {
		return nil, errors.New("primary RPC URL or IPC path is required")
	}

	ctx, cancel := context.WithCancel(context.Background())

	pool := &RPCPool{
		connections:   make([]*RPCConnection, 0),
		chainID:       chainID,
		chainName:     chainName,
		ctx:           ctx,
		cancel:        cancel,
		checkInterval: 15 * time.Second,
	}

	// Build URL list: IPC first (fastest), then primary HTTP/WS, then backups
	allURLs := make([]string, 0, len(backupURLs)+2)
	if ipcPath != "" {
		allURLs = append(allURLs, ipcPath)
	}
	if primaryURL != "" {
		allURLs = append(allURLs, primaryURL)
	}
	allURLs = append(allURLs, backupURLs...)

	var connectedCount int
	var hasIPC bool

	for _, url := range allURLs {
		conn, err := pool.connect(url)
		if err != nil {
			logger.Warn("Failed to connect to RPC",
				logger.String("chain", chainName),
				logger.String("url", maskURL(url)),
				logger.Err(err),
			)
			continue
		}
		pool.connections = append(pool.connections, conn)
		connectedCount++
		if conn.IsIPC {
			hasIPC = true
		}
	}

	if connectedCount == 0 {
		cancel()
		return nil, ErrNoHealthyRPCs
	}

	ipcStatus := ""
	if hasIPC {
		ipcStatus = " (IPC primary)"
	}

	logger.Info("RPC pool initialized"+ipcStatus,
		logger.String("chain", chainName),
		logger.Int("total_endpoints", len(allURLs)),
		logger.Int("connected", connectedCount),
		logger.Bool("ipc_connected", hasIPC),
	)

	// Start health check routine
	pool.startHealthCheck()

	return pool, nil
}

// connect establishes a connection to an RPC endpoint
func (p *RPCPool) connect(url string) (*RPCConnection, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	isWS := strings.HasPrefix(url, "wss://") || strings.HasPrefix(url, "ws://")
	isIPC := strings.HasSuffix(url, ".ipc") || strings.HasPrefix(url, "/")

	start := time.Now()
	client, err := ethclient.DialContext(ctx, url)
	if err != nil {
		return nil, err
	}
	latency := time.Since(start)

	// Verify chain ID
	chainID, err := client.ChainID(ctx)
	if err != nil {
		client.Close()
		return nil, err
	}

	if chainID.Int64() != p.chainID {
		client.Close()
		return nil, errors.New("chain ID mismatch")
	}

	// Get current block
	blockNumber, err := client.BlockNumber(ctx)
	if err != nil {
		logger.Warn("Failed to get block number", logger.Err(err))
	}

	// Get RPC client for direct calls
	rpcClient, err := rpc.DialContext(ctx, url)
	if err != nil {
		client.Close()
		return nil, err
	}

	conn := &RPCConnection{
		URL:         url,
		Client:      client,
		RPC:         rpcClient,
		Latency:     latency,
		Healthy:     true,
		LastCheck:   time.Now(),
		BlockHeight: blockNumber,
		ChainID:     chainID.Int64(),
		IsWebSocket: isWS,
		IsIPC:       isIPC,
	}

	connType := "HTTP"
	if isIPC {
		connType = "IPC"
	} else if isWS {
		connType = "WebSocket"
	}

	logger.Info("Connected to RPC",
		logger.String("chain", p.chainName),
		logger.String("url", maskURL(url)),
		logger.String("type", connType),
		logger.Any("latency", latency),
	)

	return conn, nil
}

// GetClient returns the client with minimum latency
func (p *RPCPool) GetClient() (*ethclient.Client, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		return nil, ErrPoolClosed
	}

	// Prefer IPC > HTTP > WS.  WS connections carry subscriptions (newHeads,
	// event logs) — flooding them with eth_call / eth_getLogs kills the
	// subscriptions and triggers "client reconnected" cascading failures.
	// WS is only used as a last resort when no HTTP/IPC is healthy.
	var httpConns []*RPCConnection
	var wsConns []*RPCConnection

	for _, conn := range p.connections {
		conn.mu.RLock()
		isHealthy := conn.Healthy
		isIPC := conn.IsIPC
		isWS := conn.IsWebSocket
		conn.mu.RUnlock()

		if !isHealthy {
			continue
		}

		// IPC always preferred — return immediately
		if isIPC {
			return conn.Client, nil
		}
		if isWS {
			wsConns = append(wsConns, conn)
		} else {
			httpConns = append(httpConns, conn)
		}
	}

	// Prefer HTTP connections to protect WS subscriptions
	if len(httpConns) > 0 {
		idx := int(atomic.AddUint64(&p.rr, 1) % uint64(len(httpConns)))
		return httpConns[idx].Client, nil
	}

	// Fallback to WS only if no HTTP available
	if len(wsConns) > 0 {
		idx := int(atomic.AddUint64(&p.rr, 1) % uint64(len(wsConns)))
		return wsConns[idx].Client, nil
	}

	return nil, ErrNoHealthyRPCs
}

// GetPrimaryClient returns the primary (first) RPC connection.
// Used for latency-critical calls that must go to the local node.
func (p *RPCPool) GetPrimaryClient() (*ethclient.Client, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		return nil, ErrPoolClosed
	}
	if len(p.connections) == 0 {
		return nil, ErrNoHealthyRPCs
	}

	// Primary is always connections[0] (first URL passed to NewRPCPool)
	conn := p.connections[0]
	conn.mu.RLock()
	isHealthy := conn.Healthy
	conn.mu.RUnlock()

	if !isHealthy {
		return nil, fmt.Errorf("primary RPC %s is unhealthy", maskURL(conn.URL))
	}

	return conn.Client, nil
}

// GetRPCClient returns the RPC client for direct calls
func (p *RPCPool) GetRPCClient() (*rpc.Client, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		return nil, ErrPoolClosed
	}

	// Same priority as GetClient(): IPC > HTTP > WS.
	// Protects WS subscriptions from being flooded with batch calls.
	var httpConns []*RPCConnection
	var wsConns []*RPCConnection

	for _, conn := range p.connections {
		conn.mu.RLock()
		isHealthy := conn.Healthy
		isIPC := conn.IsIPC
		isWS := conn.IsWebSocket
		conn.mu.RUnlock()

		if !isHealthy {
			continue
		}
		if isIPC {
			return conn.RPC, nil
		}
		if isWS {
			wsConns = append(wsConns, conn)
		} else {
			httpConns = append(httpConns, conn)
		}
	}

	if len(httpConns) > 0 {
		idx := int(atomic.AddUint64(&p.rr, 1) % uint64(len(httpConns)))
		return httpConns[idx].RPC, nil
	}
	if len(wsConns) > 0 {
		idx := int(atomic.AddUint64(&p.rr, 1) % uint64(len(wsConns)))
		return wsConns[idx].RPC, nil
	}

	return nil, ErrNoHealthyRPCs
}

// GetWebSocketRPCClient returns a low-level *rpc.Client over WebSocket or IPC.
// Use this for eth_subscribe calls (newPendingTransactions, newHeads, etc.)
// which require a streaming transport — HTTP does NOT support subscriptions.
func (p *RPCPool) GetWebSocketRPCClient() (*rpc.Client, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		return nil, ErrPoolClosed
	}

	healthy := make([]*RPCConnection, 0)
	for _, conn := range p.connections {
		conn.mu.RLock()
		isHealthy := conn.Healthy
		isWS := conn.IsWebSocket
		isIPC := conn.IsIPC
		conn.mu.RUnlock()

		if isHealthy {
			// IPC supports subscriptions and is fastest — return immediately
			if isIPC {
				return conn.RPC, nil
			}
			if isWS {
				healthy = append(healthy, conn)
			}
		}
	}

	if len(healthy) == 0 {
		return nil, errors.New("no healthy WebSocket/IPC endpoints available for subscriptions")
	}

	idx := int(atomic.AddUint64(&p.rr, 1) % uint64(len(healthy)))
	return healthy[idx].RPC, nil
}

// GetWebSocketClient returns a WebSocket or IPC client if available.
// IPC supports subscriptions (eth_subscribe) just like WebSocket, so it's preferred.
func (p *RPCPool) GetWebSocketClient() (*ethclient.Client, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		return nil, ErrPoolClosed
	}

	healthy := make([]*RPCConnection, 0)
	for _, conn := range p.connections {
		conn.mu.RLock()
		isHealthy := conn.Healthy
		isWS := conn.IsWebSocket
		isIPC := conn.IsIPC
		conn.mu.RUnlock()

		if isHealthy {
			// IPC supports subscriptions and is fastest — return immediately
			if isIPC {
				return conn.Client, nil
			}
			if isWS {
				healthy = append(healthy, conn)
			}
		}
	}

	if len(healthy) == 0 {
		return nil, errors.New("no healthy WebSocket/IPC endpoints available")
	}

	idx := int(atomic.AddUint64(&p.rr, 1) % uint64(len(healthy)))
	return healthy[idx].Client, nil
}

// GetHealthy returns all healthy connections
func (p *RPCPool) GetHealthy() []*RPCConnection {
	p.mu.RLock()
	defer p.mu.RUnlock()

	healthy := make([]*RPCConnection, 0)
	for _, conn := range p.connections {
		conn.mu.RLock()
		if conn.Healthy {
			healthy = append(healthy, conn)
		}
		conn.mu.RUnlock()
	}

	return healthy
}

// startHealthCheck starts the periodic health check routine
func (p *RPCPool) startHealthCheck() {
	p.healthTick = time.NewTicker(p.checkInterval)

	go func() {
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-p.healthTick.C:
				p.healthCheck()
			}
		}
	}()
}

// healthCheck performs health check on all connections
func (p *RPCPool) healthCheck() {
	p.mu.RLock()
	conns := make([]*RPCConnection, len(p.connections))
	copy(conns, p.connections)
	p.mu.RUnlock()

	var wg sync.WaitGroup
	for _, conn := range conns {
		wg.Add(1)
		go func(c *RPCConnection) {
			defer wg.Done()
			p.checkConnection(c)
		}(conn)
	}
	wg.Wait()

	// Auto-reconnect any unhealthy WebSocket connections.
	// This ensures WS recovers even if the scanner hasn't triggered ReconnectWebSocket yet.
	hasUnhealthyWS := false
	for _, conn := range conns {
		conn.mu.RLock()
		if conn.IsWebSocket && !conn.Healthy {
			hasUnhealthyWS = true
		}
		conn.mu.RUnlock()
		if hasUnhealthyWS {
			break
		}
	}
	if hasUnhealthyWS {
		p.ReconnectWebSocket()
	}

	// Update metrics
	healthy := p.GetHealthy()
	metrics.Get().BlockHeight.WithLabelValues(p.chainName).Set(float64(p.getHighestBlock()))

	logger.Debug("RPC health check completed",
		logger.String("chain", p.chainName),
		logger.Int("healthy", len(healthy)),
		logger.Int("total", len(conns)),
	)
}

// checkConnection checks health of a single connection
func (p *RPCPool) checkConnection(conn *RPCConnection) {
	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()

	start := time.Now()
	blockNumber, err := conn.Client.BlockNumber(ctx)
	latency := time.Since(start)

	conn.mu.Lock()
	defer conn.mu.Unlock()

	conn.LastCheck = time.Now()
	conn.Latency = latency

	if err != nil {
		conn.Healthy = false
		logger.Warn("RPC health check failed",
			logger.String("chain", p.chainName),
			logger.String("url", maskURL(conn.URL)),
			logger.Err(err),
		)
		metrics.Get().RPCErrors.WithLabelValues(p.chainName, "health_check", "connection").Inc()
		return
	}

	conn.Healthy = true
	conn.BlockHeight = blockNumber

	metrics.Get().RecordRPCLatency(p.chainName, "health_check", latency)
}

// getHighestBlock returns the highest block from all connections
func (p *RPCPool) getHighestBlock() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var highest uint64
	for _, conn := range p.connections {
		conn.mu.RLock()
		if conn.Healthy && conn.BlockHeight > highest {
			highest = conn.BlockHeight
		}
		conn.mu.RUnlock()
	}
	return highest
}

// SortByLatency returns connections sorted by latency
func (p *RPCPool) SortByLatency() []*RPCConnection {
	p.mu.RLock()
	conns := make([]*RPCConnection, len(p.connections))
	copy(conns, p.connections)
	p.mu.RUnlock()

	sort.Slice(conns, func(i, j int) bool {
		conns[i].mu.RLock()
		conns[j].mu.RLock()
		defer conns[i].mu.RUnlock()
		defer conns[j].mu.RUnlock()

		if !conns[i].Healthy {
			return false
		}
		if !conns[j].Healthy {
			return true
		}
		return conns[i].Latency < conns[j].Latency
	})

	return conns
}

// GetStats returns pool statistics
func (p *RPCPool) GetStats() *PoolStats {
	p.mu.RLock()
	defer p.mu.RUnlock()

	stats := &PoolStats{
		ChainID:          p.chainID,
		ChainName:        p.chainName,
		TotalEndpoints:   len(p.connections),
		HealthyEndpoints: 0,
		Endpoints:        make([]EndpointStats, 0, len(p.connections)),
	}

	for _, conn := range p.connections {
		conn.mu.RLock()
		endpointStats := EndpointStats{
			URL:         maskURL(conn.URL),
			Healthy:     conn.Healthy,
			Latency:     conn.Latency,
			BlockHeight: conn.BlockHeight,
			IsWebSocket: conn.IsWebSocket,
			LastCheck:   conn.LastCheck,
		}
		conn.mu.RUnlock()

		if endpointStats.Healthy {
			stats.HealthyEndpoints++
		}
		stats.Endpoints = append(stats.Endpoints, endpointStats)
	}

	return stats
}

// PoolStats represents pool statistics
type PoolStats struct {
	ChainID          int64           `json:"chain_id"`
	ChainName        string          `json:"chain_name"`
	TotalEndpoints   int             `json:"total_endpoints"`
	HealthyEndpoints int             `json:"healthy_endpoints"`
	Endpoints        []EndpointStats `json:"endpoints"`
}

// EndpointStats represents single endpoint statistics
type EndpointStats struct {
	URL         string        `json:"url"`
	Healthy     bool          `json:"healthy"`
	Latency     time.Duration `json:"latency"`
	BlockHeight uint64        `json:"block_height"`
	IsWebSocket bool          `json:"is_websocket"`
	LastCheck   time.Time     `json:"last_check"`
}

// HasLocalNode returns true if the pool has an IPC or localhost connection (no rate limits).
func (p *RPCPool) HasLocalNode() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, conn := range p.connections {
		if conn.IsIPC {
			return true
		}
		u := strings.ToLower(conn.URL)
		if strings.Contains(u, "localhost") || strings.Contains(u, "127.0.0.1") || strings.Contains(u, "0.0.0.0") {
			return true
		}
	}
	return false
}

// Close closes all connections in the pool
func (p *RPCPool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return nil
	}

	p.closed = true
	p.cancel()

	if p.healthTick != nil {
		p.healthTick.Stop()
	}

	for _, conn := range p.connections {
		conn.mu.Lock()
		if conn.Client != nil {
			conn.Client.Close()
		}
		if conn.RPC != nil {
			conn.RPC.Close()
		}
		conn.Healthy = false
		conn.mu.Unlock()
	}

	logger.Info("RPC pool closed", logger.String("chain", p.chainName))
	return nil
}

// NewRPCPoolFromProvider creates an RPC pool using URLs from ProviderManager.
// This is the preferred constructor for multi-provider failover setups.
func NewRPCPoolFromProvider(chainID int64, chainName string, primaryHTTP, primaryWS string, backupHTTPs []string) (*RPCPool, error) {
	if primaryHTTP == "" {
		return nil, errors.New("primary HTTP URL is required")
	}

	ctx, cancel := context.WithCancel(context.Background())

	pool := &RPCPool{
		connections:   make([]*RPCConnection, 0),
		chainID:       chainID,
		chainName:     chainName,
		ctx:           ctx,
		cancel:        cancel,
		checkInterval: 15 * time.Second,
	}

	// Connect to primary HTTP
	conn, err := pool.connect(primaryHTTP)
	if err != nil {
		logger.Warn("Failed to connect to primary HTTP RPC",
			logger.String("chain", chainName),
			logger.String("url", maskURL(primaryHTTP)),
			logger.Err(err),
		)
	} else {
		pool.connections = append(pool.connections, conn)
	}

	// Connect to primary WS if available
	if primaryWS != "" {
		wsConn, err := pool.connect(primaryWS)
		if err != nil {
			logger.Warn("Failed to connect to primary WS RPC",
				logger.String("chain", chainName),
				logger.String("url", maskURL(primaryWS)),
				logger.Err(err),
			)
		} else {
			pool.connections = append(pool.connections, wsConn)
		}
	}

	// Connect to backup HTTP endpoints
	for _, backupURL := range backupHTTPs {
		backupConn, err := pool.connect(backupURL)
		if err != nil {
			logger.Warn("Failed to connect to backup RPC",
				logger.String("chain", chainName),
				logger.String("url", maskURL(backupURL)),
				logger.Err(err),
			)
			continue
		}
		pool.connections = append(pool.connections, backupConn)
	}

	if len(pool.connections) == 0 {
		cancel()
		return nil, ErrNoHealthyRPCs
	}

	logger.Info("RPC pool initialized from provider",
		logger.String("chain", chainName),
		logger.Int("connected", len(pool.connections)),
	)

	pool.startHealthCheck()

	return pool, nil
}

// ReconnectWebSocket closes broken WS connections and reconnects them.
// Called by scanner when WS subscription fails, to get a fresh WS connection.
func (p *RPCPool) ReconnectWebSocket() {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return
	}

	for i, conn := range p.connections {
		conn.mu.RLock()
		isWS := conn.IsWebSocket
		healthy := conn.Healthy
		url := conn.URL
		conn.mu.RUnlock()

		if !isWS {
			continue
		}

		// Skip if connection is still healthy (verified via BlockNumber)
		if healthy {
			ctx, cancel := context.WithTimeout(p.ctx, 3*time.Second)
			_, err := conn.Client.BlockNumber(ctx)
			cancel()
			if err == nil {
				continue // WS is actually alive
			}
		}

		// Close old broken connection
		logger.Info("Reconnecting broken WebSocket",
			logger.String("chain", p.chainName),
			logger.String("url", maskURL(url)),
		)

		conn.mu.Lock()
		if conn.Client != nil {
			conn.Client.Close()
		}
		if conn.RPC != nil {
			conn.RPC.Close()
		}
		conn.mu.Unlock()

		// Create new connection
		newConn, err := p.connectNoLock(url)
		if err != nil {
			logger.Warn("WS reconnection failed, will retry later",
				logger.String("chain", p.chainName),
				logger.Err(err),
			)
			// Mark old connection as unhealthy but keep it for URL tracking
			conn.mu.Lock()
			conn.Healthy = false
			conn.mu.Unlock()
			continue
		}

		// Replace in connections slice
		p.connections[i] = newConn
		logger.Info("WebSocket reconnected successfully",
			logger.String("chain", p.chainName),
			logger.String("url", maskURL(url)),
		)
	}
}

// connectNoLock is like connect() but assumes the caller holds no pool-level lock
// that would conflict. Used for reconnection within pool methods that already hold p.mu.
func (p *RPCPool) connectNoLock(url string) (*RPCConnection, error) {
	ctx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
	defer cancel()

	isWS := strings.HasPrefix(url, "wss://") || strings.HasPrefix(url, "ws://")

	start := time.Now()
	client, err := ethclient.DialContext(ctx, url)
	if err != nil {
		return nil, err
	}
	latency := time.Since(start)

	chainID, err := client.ChainID(ctx)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("chainID check failed: %w", err)
	}

	if chainID.Int64() != p.chainID {
		client.Close()
		return nil, errors.New("chain ID mismatch")
	}

	blockNumber, err := client.BlockNumber(ctx)
	if err != nil {
		logger.Warn("Failed to get block number during WS reconnect", logger.Err(err))
	}

	rpcClient, err := rpc.DialContext(ctx, url)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("rpc dial failed: %w", err)
	}

	conn := &RPCConnection{
		URL:         url,
		Client:      client,
		RPC:         rpcClient,
		Latency:     latency,
		Healthy:     true,
		LastCheck:   time.Now(),
		BlockHeight: blockNumber,
		ChainID:     chainID.Int64(),
		IsWebSocket: isWS,
	}

	return conn, nil
}

// maskURL masks sensitive parts of the URL for logging
func maskURL(url string) string {
	// IPC paths are local — no secrets to mask
	if strings.HasSuffix(url, ".ipc") || (strings.HasPrefix(url, "/") && !strings.Contains(url, "://")) {
		return "ipc:" + url
	}
	// Mask API keys in URLs
	if idx := strings.Index(url, "/v2/"); idx != -1 {
		return url[:idx+4] + "***"
	}
	if idx := strings.Index(url, "/v3/"); idx != -1 {
		return url[:idx+4] + "***"
	}
	// Return just the host part for WebSocket URLs
	if strings.HasPrefix(url, "wss://") {
		parts := strings.Split(url[6:], "/")
		return "wss://" + parts[0] + "/***"
	}
	return url
}
