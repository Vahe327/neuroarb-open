package ton

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/xssnick/tonutils-go/liteclient"
	"github.com/xssnick/tonutils-go/ton"

	"neuroarb/internal/config"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

var (
	ErrNoHealthyServers = errors.New("no healthy liteservers available")
	ErrConnectionFailed = errors.New("failed to connect to liteserver")
	ErrPoolClosed       = errors.New("liteserver pool is closed")
)

// LiteserverConn represents a connection to a liteserver
type LiteserverConn struct {
	Host       string
	PublicKey  string
	Client     *liteclient.ConnectionPool
	API        ton.APIClientWrapped
	Latency    time.Duration
	Healthy    bool
	LastCheck  time.Time
	BlockSeqno uint32
	mu         sync.RWMutex
}

// LiteserverPool manages a pool of liteserver connections
type LiteserverPool struct {
	servers       []*LiteserverConn
	mu            sync.RWMutex
	healthTick    *time.Ticker
	ctx           context.Context
	cancel        context.CancelFunc
	closed        bool
	checkInterval time.Duration
}

// NewLiteserverPool creates a new liteserver pool
func NewLiteserverPool(servers []config.LiteserverConfig) (*LiteserverPool, error) {
	if len(servers) == 0 {
		return nil, errors.New("no liteservers provided")
	}

	ctx, cancel := context.WithCancel(context.Background())

	pool := &LiteserverPool{
		servers:       make([]*LiteserverConn, 0, len(servers)),
		ctx:           ctx,
		cancel:        cancel,
		checkInterval: 10 * time.Second,
	}

	// Connect to all liteservers
	var connectedCount int
	for _, serverCfg := range servers {
		conn, err := pool.connect(serverCfg)
		if err != nil {
			logger.Warn("Failed to connect to liteserver",
				logger.String("host", serverCfg.Host),
				logger.Err(err),
			)
			continue
		}
		pool.servers = append(pool.servers, conn)
		connectedCount++
	}

	if connectedCount == 0 {
		cancel()
		return nil, ErrNoHealthyServers
	}

	logger.Info("Liteserver pool initialized",
		logger.Int("total_servers", len(servers)),
		logger.Int("connected", connectedCount),
	)

	// Start health check routine
	pool.startHealthCheck()

	return pool, nil
}

// connect establishes connection to a liteserver
func (p *LiteserverPool) connect(cfg config.LiteserverConfig) (*LiteserverConn, error) {
	// Create connection pool
	client := liteclient.NewConnectionPool()

	// Connect with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	// AddConnection expects base64 encoded public key as string
	err := client.AddConnection(ctx, cfg.Host, cfg.PublicKey)
	if err != nil {
		return nil, err
	}
	latency := time.Since(start)

	// Create API client
	api := gateAPI(ton.NewAPIClient(client, ton.ProofCheckPolicyFast).WithRetry())

	conn := &LiteserverConn{
		Host:      cfg.Host,
		PublicKey: cfg.PublicKey,
		Client:    client,
		API:       api,
		Latency:   latency,
		Healthy:   true,
		LastCheck: time.Now(),
	}

	// Get current block to verify connection
	master, err := api.GetMasterchainInfo(ctx)
	if err == nil {
		conn.BlockSeqno = master.SeqNo
	}

	logger.Debug("Connected to liteserver",
		logger.String("host", cfg.Host),
		logger.Any("latency", latency),
	)

	return conn, nil
}

// GetFastest returns the server with minimum latency
func (p *LiteserverPool) GetFastest() (*LiteserverConn, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		return nil, ErrPoolClosed
	}

	var fastest *LiteserverConn
	minLatency := time.Hour

	for _, server := range p.servers {
		server.mu.RLock()
		healthy := server.Healthy
		latency := server.Latency
		server.mu.RUnlock()

		if healthy && latency < minLatency {
			minLatency = latency
			fastest = server
		}
	}

	if fastest == nil {
		return nil, ErrNoHealthyServers
	}

	return fastest, nil
}

// GetHealthy returns all healthy servers
func (p *LiteserverPool) GetHealthy() []*LiteserverConn {
	p.mu.RLock()
	defer p.mu.RUnlock()

	healthy := make([]*LiteserverConn, 0)
	for _, server := range p.servers {
		server.mu.RLock()
		if server.Healthy {
			healthy = append(healthy, server)
		}
		server.mu.RUnlock()
	}

	return healthy
}

// GetAPI returns the API client from the fastest server
func (p *LiteserverPool) GetAPI() (ton.APIClientWrapped, error) {
	server, err := p.GetFastest()
	if err != nil {
		return nil, err
	}
	return server.API, nil
}

// GetClient returns the connection pool from the fastest server
func (p *LiteserverPool) GetClient() (*liteclient.ConnectionPool, error) {
	server, err := p.GetFastest()
	if err != nil {
		return nil, err
	}
	return server.Client, nil
}

// startHealthCheck starts the periodic health check routine
func (p *LiteserverPool) startHealthCheck() {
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

// healthCheck performs health check on all servers
func (p *LiteserverPool) healthCheck() {
	p.mu.RLock()
	servers := make([]*LiteserverConn, len(p.servers))
	copy(servers, p.servers)
	p.mu.RUnlock()

	var wg sync.WaitGroup
	for _, server := range servers {
		wg.Add(1)
		go func(s *LiteserverConn) {
			defer wg.Done()
			p.checkServer(s)
		}(server)
	}
	wg.Wait()

	// Update metrics
	healthy := p.GetHealthy()
	metrics.Get().BlockHeight.WithLabelValues("ton").Set(float64(p.getHighestBlock()))

	logger.Debug("Liteserver health check completed",
		logger.Int("healthy", len(healthy)),
		logger.Int("total", len(servers)),
	)
}

// checkServer checks health of a single server
func (p *LiteserverPool) checkServer(server *LiteserverConn) {
	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()

	start := time.Now()
	master, err := server.API.GetMasterchainInfo(ctx)
	latency := time.Since(start)

	server.mu.Lock()
	defer server.mu.Unlock()

	server.LastCheck = time.Now()
	server.Latency = latency

	if err != nil {
		server.Healthy = false
		logger.Warn("Liteserver health check failed",
			logger.String("host", server.Host),
			logger.Err(err),
		)
		metrics.Get().RPCErrors.WithLabelValues("ton", "health_check", "connection").Inc()
		return
	}

	server.Healthy = true
	server.BlockSeqno = master.SeqNo

	metrics.Get().RecordRPCLatency("ton", "health_check", latency)
}

// getHighestBlock returns the highest block seqno from all servers
func (p *LiteserverPool) getHighestBlock() uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var highest uint32
	for _, server := range p.servers {
		server.mu.RLock()
		if server.Healthy && server.BlockSeqno > highest {
			highest = server.BlockSeqno
		}
		server.mu.RUnlock()
	}
	return highest
}

// SortByLatency sorts servers by latency (fastest first)
func (p *LiteserverPool) SortByLatency() []*LiteserverConn {
	p.mu.RLock()
	servers := make([]*LiteserverConn, len(p.servers))
	copy(servers, p.servers)
	p.mu.RUnlock()

	sort.Slice(servers, func(i, j int) bool {
		servers[i].mu.RLock()
		servers[j].mu.RLock()
		defer servers[i].mu.RUnlock()
		defer servers[j].mu.RUnlock()

		if !servers[i].Healthy {
			return false
		}
		if !servers[j].Healthy {
			return true
		}
		return servers[i].Latency < servers[j].Latency
	})

	return servers
}

// GetStats returns pool statistics
func (p *LiteserverPool) GetStats() *PoolStats {
	p.mu.RLock()
	defer p.mu.RUnlock()

	stats := &PoolStats{
		TotalServers:   len(p.servers),
		HealthyServers: 0,
		Servers:        make([]ServerStats, 0, len(p.servers)),
	}

	for _, server := range p.servers {
		server.mu.RLock()
		serverStats := ServerStats{
			Host:       server.Host,
			Healthy:    server.Healthy,
			Latency:    server.Latency,
			BlockSeqno: server.BlockSeqno,
			LastCheck:  server.LastCheck,
		}
		server.mu.RUnlock()

		if serverStats.Healthy {
			stats.HealthyServers++
		}
		stats.Servers = append(stats.Servers, serverStats)
	}

	return stats
}

// PoolStats represents pool statistics
type PoolStats struct {
	TotalServers   int           `json:"total_servers"`
	HealthyServers int           `json:"healthy_servers"`
	Servers        []ServerStats `json:"servers"`
}

// ServerStats represents single server statistics
type ServerStats struct {
	Host       string        `json:"host"`
	Healthy    bool          `json:"healthy"`
	Latency    time.Duration `json:"latency"`
	BlockSeqno uint32        `json:"block_seqno"`
	LastCheck  time.Time     `json:"last_check"`
}

// Close closes all connections in the pool
func (p *LiteserverPool) Close() error {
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

	for _, server := range p.servers {
		if server.Client != nil {
			// liteclient.ConnectionPool doesn't have Close method
			// but we mark it as closed
			server.mu.Lock()
			server.Healthy = false
			server.mu.Unlock()
		}
	}

	logger.Info("Liteserver pool closed")
	return nil
}
