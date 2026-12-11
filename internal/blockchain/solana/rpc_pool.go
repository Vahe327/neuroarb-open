package solana

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/ws"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// MaxSubscriptionsPerWS is the maximum number of account subscriptions per WebSocket connection.
// Solana RPC nodes typically support ~100-200 subscriptions per WS connection.
// We use 100 as a conservative limit to avoid broken pipe errors.
const MaxSubscriptionsPerWS = 100

// RPCConnection represents a single RPC connection
type RPCConnection struct {
	URL         string
	WSURL       string
	Client      *rpc.Client
	WSClient    *ws.Client
	Latency     time.Duration
	Healthy     atomic.Bool
	LastCheck   time.Time
	SlotHeight  uint64
	IsWebSocket bool
	mu          sync.RWMutex
}

// WSPooledConn represents a pooled WebSocket connection with subscription tracking
type WSPooledConn struct {
	Client    *ws.Client
	SubCount  atomic.Int64
	CreatedAt time.Time
	ID        int
}

// RPCPool manages multiple Solana RPC connections
type RPCPool struct {
	connections   []*RPCConnection
	mu            sync.RWMutex
	healthTick    *time.Ticker
	ctx           context.Context
	cancel        context.CancelFunc
	checkInterval time.Duration
	closed        atomic.Bool

	// WebSocket connection pool for subscriptions
	wsPool   []*WSPooledConn
	wsPoolMu sync.Mutex
	wsURL    string // cached WS URL for creating new connections
	wsNextID int    // monotonic ID for WS connections
}

// NewRPCPool creates a new RPC pool with primary and backup endpoints
func NewRPCPool(ctx context.Context, primaryHTTP, primaryWS string, backupURLs []string) (*RPCPool, error) {
	poolCtx, cancel := context.WithCancel(ctx)

	pool := &RPCPool{
		connections:   make([]*RPCConnection, 0),
		checkInterval: HealthCheckInterval,
		ctx:           poolCtx,
		cancel:        cancel,
	}

	// Add primary connection
	if err := pool.addConnection(primaryHTTP, primaryWS, true); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to add primary connection: %w", err)
	}

	// Add backup connections
	for _, url := range backupURLs {
		if err := pool.addConnection(url, "", false); err != nil {
			logger.Warn("Failed to add backup RPC",
				logger.String("url", url),
				logger.Err(err),
			)
		}
	}

	// Start health check
	pool.startHealthCheck()

	logger.Info("Solana RPC pool initialized",
		logger.Int("connections", len(pool.connections)),
		logger.String("primary", primaryHTTP),
	)

	return pool, nil
}

// addConnection adds a new RPC connection to the pool
func (p *RPCPool) addConnection(httpURL, wsURL string, isPrimary bool) error {
	client := newGatedClient(httpURL)

	conn := &RPCConnection{
		URL:    httpURL,
		WSURL:  wsURL,
		Client: client,
	}
	conn.Healthy.Store(false)

	// Initial health check
	if err := p.checkConnection(conn); err != nil {
		if isPrimary {
			return fmt.Errorf("primary connection unhealthy: %w", err)
		}
		logger.Warn("Backup connection unhealthy",
			logger.String("url", httpURL),
			logger.Err(err),
		)
	}

	p.mu.Lock()
	p.connections = append(p.connections, conn)
	p.mu.Unlock()

	return nil
}

// GetClient returns the healthiest RPC client (lowest latency)
func (p *RPCPool) GetClient() (*rpc.Client, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var best *RPCConnection
	minLatency := time.Hour

	for _, conn := range p.connections {
		if conn.Healthy.Load() {
			conn.mu.RLock()
			latency := conn.Latency
			conn.mu.RUnlock()

			if latency < minLatency {
				minLatency = latency
				best = conn
			}
		}
	}

	if best == nil {
		return nil, fmt.Errorf("no healthy connections available")
	}

	return best.Client, nil
}

// GetWSClient returns a WebSocket client with available subscription capacity.
// Uses connection pooling: max MaxSubscriptionsPerWS subscriptions per connection.
// Automatically creates new WS connections when existing ones are at capacity.
// Each call increments the subscription count; callers MUST call ReleaseWSSubscription
// when the subscription ends to free the slot.
func (p *RPCPool) GetWSClient() (*ws.Client, error) {
	p.wsPoolMu.Lock()
	defer p.wsPoolMu.Unlock()

	// Resolve WS URL if not cached
	if p.wsURL == "" {
		p.mu.RLock()
		for _, conn := range p.connections {
			if conn.WSURL != "" && conn.Healthy.Load() {
				p.wsURL = conn.WSURL
				break
			}
		}
		p.mu.RUnlock()

		if p.wsURL == "" {
			return nil, fmt.Errorf("no WebSocket endpoint available")
		}
	}

	// Find a pooled connection with available capacity
	for _, pooled := range p.wsPool {
		if pooled.Client != nil && pooled.SubCount.Load() < int64(MaxSubscriptionsPerWS) {
			pooled.SubCount.Add(1)
			logger.Debug("Reusing WS connection",
				logger.Int("ws_id", pooled.ID),
				logger.Int64("subscriptions", pooled.SubCount.Load()),
			)
			return pooled.Client, nil
		}
	}

	// All connections at capacity (or no connections yet) — create a new one
	wsClient, err := ws.Connect(p.ctx, p.wsURL)
	if err != nil {
		return nil, fmt.Errorf("connect new WS connection: %w", err)
	}

	p.wsNextID++
	pooled := &WSPooledConn{
		Client:    wsClient,
		CreatedAt: time.Now(),
		ID:        p.wsNextID,
	}
	pooled.SubCount.Store(1)
	p.wsPool = append(p.wsPool, pooled)

	// Also set the legacy WSClient on RPCConnection for backward compatibility
	if len(p.wsPool) == 1 {
		p.mu.RLock()
		for _, conn := range p.connections {
			if conn.WSURL != "" {
				conn.mu.Lock()
				if conn.WSClient == nil {
					conn.WSClient = wsClient
					conn.IsWebSocket = true
				}
				conn.mu.Unlock()
				break
			}
		}
		p.mu.RUnlock()
	}

	logger.Info("New WS connection created for subscription pool",
		logger.Int("ws_id", pooled.ID),
		logger.Int("total_ws_connections", len(p.wsPool)),
		logger.String("url", p.wsURL),
	)

	return wsClient, nil
}

// ReleaseWSSubscription decrements the subscription count for the given WS client.
// Must be called when a subscription ends to free the slot for reuse.
func (p *RPCPool) ReleaseWSSubscription(client *ws.Client) {
	if client == nil {
		return
	}

	p.wsPoolMu.Lock()
	defer p.wsPoolMu.Unlock()

	for _, pooled := range p.wsPool {
		if pooled.Client == client {
			newCount := pooled.SubCount.Add(-1)
			if newCount < 0 {
				pooled.SubCount.Store(0)
			}
			logger.Debug("Released WS subscription",
				logger.Int("ws_id", pooled.ID),
				logger.Int64("remaining_subs", pooled.SubCount.Load()),
			)
			return
		}
	}
}

// GetWSPoolStats returns statistics about the WebSocket connection pool
func (p *RPCPool) GetWSPoolStats() map[string]interface{} {
	p.wsPoolMu.Lock()
	defer p.wsPoolMu.Unlock()

	stats := map[string]interface{}{
		"total_ws_connections": len(p.wsPool),
		"max_subs_per_ws":      MaxSubscriptionsPerWS,
	}

	totalSubs := int64(0)
	for _, pooled := range p.wsPool {
		totalSubs += pooled.SubCount.Load()
	}
	stats["total_subscriptions"] = totalSubs

	return stats
}

// startHealthCheck starts periodic health checking
func (p *RPCPool) startHealthCheck() {
	p.healthTick = time.NewTicker(p.checkInterval)

	go func() {
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-p.healthTick.C:
				p.healthCheckAll()
			}
		}
	}()
}

// healthCheckAll checks all connections in parallel
func (p *RPCPool) healthCheckAll() {
	p.mu.RLock()
	conns := make([]*RPCConnection, len(p.connections))
	copy(conns, p.connections)
	p.mu.RUnlock()

	var wg sync.WaitGroup
	for _, conn := range conns {
		wg.Add(1)
		go func(c *RPCConnection) {
			defer wg.Done()
			if err := p.checkConnection(c); err != nil {
				logger.Debug("Health check failed",
					logger.String("url", c.URL),
					logger.Err(err),
				)
			}
		}(conn)
	}
	wg.Wait()
}

// checkConnection performs a health check on a single connection
func (p *RPCPool) checkConnection(conn *RPCConnection) error {
	ctx, cancel := context.WithTimeout(p.ctx, DefaultRPCTimeout)
	defer cancel()

	start := time.Now()
	slot, err := conn.Client.GetSlot(ctx, rpc.CommitmentFinalized)
	latency := time.Since(start)

	conn.mu.Lock()
	conn.LastCheck = time.Now()
	conn.Latency = latency

	if err != nil {
		conn.Healthy.Store(false)
		conn.mu.Unlock()
		metrics.Get().RecordRPCLatency("solana", "health_check_failed", latency)
		return fmt.Errorf("slot query failed: %w", err)
	}

	conn.SlotHeight = slot
	conn.Healthy.Store(true)
	conn.mu.Unlock()

	metrics.Get().RecordRPCLatency("solana", "health_check", latency)

	return nil
}

// GetHealthy returns all healthy connections
func (p *RPCPool) GetHealthy() []*RPCConnection {
	p.mu.RLock()
	defer p.mu.RUnlock()

	healthy := make([]*RPCConnection, 0)
	for _, conn := range p.connections {
		if conn.Healthy.Load() {
			healthy = append(healthy, conn)
		}
	}
	return healthy
}

// GetStats returns pool statistics
func (p *RPCPool) GetStats() map[string]interface{} {
	p.mu.RLock()
	defer p.mu.RUnlock()

	stats := make(map[string]interface{})
	stats["total_connections"] = len(p.connections)

	healthy := 0
	var avgLatency time.Duration
	var maxSlot uint64

	for _, conn := range p.connections {
		if conn.Healthy.Load() {
			healthy++
			conn.mu.RLock()
			avgLatency += conn.Latency
			if conn.SlotHeight > maxSlot {
				maxSlot = conn.SlotHeight
			}
			conn.mu.RUnlock()
		}
	}

	stats["healthy_connections"] = healthy
	if healthy > 0 {
		stats["avg_latency_ms"] = avgLatency.Milliseconds() / int64(healthy)
	}
	stats["max_slot"] = maxSlot

	// Add WS pool stats
	wsStats := p.GetWSPoolStats()
	for k, v := range wsStats {
		stats["ws_"+k] = v
	}

	return stats
}

// ReconnectWS attempts to reconnect WebSocket.
// Creates a fresh WS connection and adds it to the pool.
func (p *RPCPool) ReconnectWS() error {
	// Determine WS URL
	wsURL := ""
	p.mu.RLock()
	for _, conn := range p.connections {
		if conn.WSURL != "" {
			wsURL = conn.WSURL
			break
		}
	}
	p.mu.RUnlock()

	if wsURL == "" {
		return fmt.Errorf("no WebSocket endpoint configured")
	}

	// Attempt reconnection with exponential backoff
	delay := InitialReconnectDelay
	for attempt := 1; attempt <= MaxReconnectAttempts; attempt++ {
		wsClient, err := ws.Connect(p.ctx, wsURL)
		if err == nil {
			// Add new connection to pool
			p.wsPoolMu.Lock()
			p.wsNextID++
			pooled := &WSPooledConn{
				Client:    wsClient,
				CreatedAt: time.Now(),
				ID:        p.wsNextID,
			}
			p.wsPool = append(p.wsPool, pooled)
			p.wsPoolMu.Unlock()

			// Update legacy connection reference
			p.mu.RLock()
			for _, conn := range p.connections {
				if conn.WSURL != "" {
					conn.mu.Lock()
					conn.WSClient = wsClient
					conn.mu.Unlock()
					break
				}
			}
			p.mu.RUnlock()

			logger.Info("Solana WebSocket reconnected",
				logger.String("url", wsURL),
				logger.Int("attempt", attempt),
			)
			return nil
		}

		logger.Warn("WebSocket reconnect attempt failed",
			logger.Int("attempt", attempt),
			logger.Err(err),
		)

		select {
		case <-p.ctx.Done():
			return p.ctx.Err()
		case <-time.After(delay):
		}

		// Exponential backoff
		delay *= 2
		if delay > MaxReconnectDelay {
			delay = MaxReconnectDelay
		}
	}

	return fmt.Errorf("failed to reconnect after %d attempts", MaxReconnectAttempts)
}

// Close closes all connections including the WebSocket pool
func (p *RPCPool) Close() error {
	if !p.closed.CompareAndSwap(false, true) {
		return nil // Already closed
	}

	p.cancel()

	if p.healthTick != nil {
		p.healthTick.Stop()
	}

	// Close all pooled WS connections (actually close WS connections)
	p.wsPoolMu.Lock()
	for _, pooled := range p.wsPool {
		if pooled.Client != nil {
			pooled.Client.Close()
			pooled.Client = nil
		}
	}
	p.wsPool = nil
	p.wsPoolMu.Unlock()

	p.mu.Lock()
	defer p.mu.Unlock()

	for _, conn := range p.connections {
		conn.mu.Lock()
		if conn.WSClient != nil {
			conn.WSClient.Close()
			conn.WSClient = nil
		}
		conn.mu.Unlock()
	}

	logger.Info("Solana RPC pool closed")
	return nil
}
