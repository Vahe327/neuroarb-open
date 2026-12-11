package ton

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/ton"

	"neuroarb/pkg/logger"
)

// OPTIMIZED TON WATCHER - Maximum Speed Architecture
// 1. Multiple parallel WebSocket connections (batched by 1000 pools each)
// 2. Opcode filtering on TonAPI side (only swap events)
// 3. LiteClient pool with round-robin load balancing
// 4. Lock-free state with sharded map
// 5. Worker pool for parallel event processing
// 6. Mempool monitoring for pre-confirmation updates

const (
	// WebSocket settings
	TonAPIWSURL        = "wss://tonapi.io/v2/websocket"
	PoolsPerConnection = 1000 // Max accounts per WS connection
	MaxConnections     = 100  // Max parallel WS connections
	WSReconnectDelay   = time.Second
	WSPingInterval     = 30 * time.Second
	WSReadTimeout      = 60 * time.Second

	// LiteClient pool settings - OPTIMIZED for lower CPU
	LiteClientPoolSize = 5                      // Reduced from 10
	LiteClientTimeout  = 500 * time.Millisecond // Fast timeout
	LiteClientRetries  = 2

	// Worker pool settings - OPTIMIZED for lower CPU/RAM
	WorkerPoolSize  = 8     // Reduced from 64
	EventQueueSize  = 10000 // Reduced from 100000
	UpdateQueueSize = 10000 // Reduced from 100000

	// Opcodes for WebSocket filtering (hex strings for TonAPI)
	OpStonfiSwapStr         = "0x25938561"
	OpStonfiSwapV2Str       = "0xf93bb43f"
	OpDedustSwapStr         = "0x9c610de3"
	OpDedustSwapInternalStr = "0xe3a0d482"
)

// SHARDED MAP - Lock-free concurrent access

const shardCount = 256 // Must be power of 2

type ShardedPoolMap struct {
	shards [shardCount]*poolShard
}

type poolShard struct {
	mu    sync.RWMutex
	pools map[string]*PoolState
}

type PoolState struct {
	Address    *address.Address
	Token0     *address.Address
	Token1     *address.Address
	Reserve0   *big.Int
	Reserve1   *big.Int
	Price      decimal.Decimal
	DEX        string
	Version    int
	LastLT     uint64
	LastUpdate time.Time
	Pending    bool // True if from mempool (unconfirmed)
}

func NewShardedPoolMap() *ShardedPoolMap {
	m := &ShardedPoolMap{}
	for i := 0; i < shardCount; i++ {
		m.shards[i] = &poolShard{
			pools: make(map[string]*PoolState),
		}
	}
	return m
}

func (m *ShardedPoolMap) getShard(key string) *poolShard {
	hash := fnv32(key)
	return m.shards[hash&(shardCount-1)]
}

func fnv32(key string) uint32 {
	hash := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= 16777619
	}
	return hash
}

func (m *ShardedPoolMap) Get(key string) (*PoolState, bool) {
	shard := m.getShard(key)
	shard.mu.RLock()
	v, ok := shard.pools[key]
	shard.mu.RUnlock()
	return v, ok
}

func (m *ShardedPoolMap) Set(key string, value *PoolState) {
	shard := m.getShard(key)
	shard.mu.Lock()
	shard.pools[key] = value
	shard.mu.Unlock()
}

func (m *ShardedPoolMap) Update(key string, fn func(*PoolState)) {
	shard := m.getShard(key)
	shard.mu.Lock()
	if p, ok := shard.pools[key]; ok {
		fn(p)
	}
	shard.mu.Unlock()
}

func (m *ShardedPoolMap) Count() int {
	total := 0
	for _, shard := range m.shards {
		shard.mu.RLock()
		total += len(shard.pools)
		shard.mu.RUnlock()
	}
	return total
}

func (m *ShardedPoolMap) Keys() []string {
	var keys []string
	for _, shard := range m.shards {
		shard.mu.RLock()
		for k := range shard.pools {
			keys = append(keys, k)
		}
		shard.mu.RUnlock()
	}
	return keys
}

// LITECLIENT POOL - Parallel connections with load balancing

type LiteClientPool struct {
	clients   []ton.APIClientWrapped
	available chan int        // Available client indexes
	inUse     []atomic.Bool   // Track which clients are in use
	requests  []atomic.Uint64 // Request count per client
	errors    []atomic.Uint64 // Error count per client
	mu        sync.RWMutex
}

func NewLiteClientPool(factory func() (ton.APIClientWrapped, error), size int) (*LiteClientPool, error) {
	pool := &LiteClientPool{
		clients:   make([]ton.APIClientWrapped, size),
		available: make(chan int, size),
		inUse:     make([]atomic.Bool, size),
		requests:  make([]atomic.Uint64, size),
		errors:    make([]atomic.Uint64, size),
	}

	for i := 0; i < size; i++ {
		client, err := factory()
		if err != nil {
			// Log but continue - we want as many clients as possible
			logger.Warn("Failed to create LiteClient",
				logger.Int("index", i),
				logger.Err(err),
			)
			continue
		}
		pool.clients[i] = client
		pool.available <- i
	}

	activeCount := len(pool.available)
	if activeCount == 0 {
		return nil, fmt.Errorf("no LiteClient connections established")
	}

	logger.Info("LiteClient pool created",
		logger.Int("active", activeCount),
		logger.Int("requested", size),
	)

	return pool, nil
}

// Acquire gets a client from pool (round-robin with availability check)
func (p *LiteClientPool) Acquire(ctx context.Context) (ton.APIClientWrapped, int, error) {
	select {
	case <-ctx.Done():
		return nil, -1, ctx.Err()
	case idx := <-p.available:
		if p.clients[idx] == nil {
			// Client not available, try next
			p.available <- idx
			return p.Acquire(ctx)
		}
		p.inUse[idx].Store(true)
		p.requests[idx].Add(1)
		return p.clients[idx], idx, nil
	case <-time.After(LiteClientTimeout):
		return nil, -1, fmt.Errorf("no available LiteClient (timeout)")
	}
}

// Release returns client to pool
func (p *LiteClientPool) Release(idx int) {
	if idx >= 0 && idx < len(p.clients) {
		p.inUse[idx].Store(false)
		p.available <- idx
	}
}

// MarkError marks client as having error (for monitoring)
func (p *LiteClientPool) MarkError(idx int) {
	if idx >= 0 && idx < len(p.errors) {
		p.errors[idx].Add(1)
	}
}

func (p *LiteClientPool) GetStats() map[string]interface{} {
	stats := make(map[string]interface{})
	for i := range p.clients {
		stats[fmt.Sprintf("client_%d", i)] = map[string]interface{}{
			"requests": p.requests[i].Load(),
			"errors":   p.errors[i].Load(),
			"in_use":   p.inUse[i].Load(),
		}
	}
	stats["available"] = len(p.available)
	return stats
}

// WEBSOCKET CONNECTION MANAGER

type WSConnection struct {
	id      int
	conn    *websocket.Conn
	pools   []string          // Pool addresses this connection monitors
	opcodes []string          // Opcodes to filter
	events  chan<- *PoolEvent // Output channel
	ctx     context.Context
	cancel  context.CancelFunc

	// Stats
	messagesReceived atomic.Uint64
	eventsMatched    atomic.Uint64
	reconnects       atomic.Uint64
	lastMessage      atomic.Value // time.Time
	connected        atomic.Bool
}

type PoolEvent struct {
	PoolAddress string
	TxHash      string
	Lt          uint64
	Opcode      string
	Timestamp   time.Time
	FromMempool bool
}

func NewWSConnection(id int, pools []string, opcodes []string, events chan<- *PoolEvent) *WSConnection {
	ctx, cancel := context.WithCancel(context.Background())
	return &WSConnection{
		id:      id,
		pools:   pools,
		opcodes: opcodes,
		events:  events,
		ctx:     ctx,
		cancel:  cancel,
	}
}

func (c *WSConnection) Start(apiKey string) error {
	go c.runLoop(apiKey)
	return nil
}

func (c *WSConnection) runLoop(apiKey string) {
	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		if err := c.connect(apiKey); err != nil {
			c.reconnects.Add(1)
			logger.Debug("WS connection failed, reconnecting",
				logger.Int("conn_id", c.id),
				logger.Err(err),
			)
			time.Sleep(WSReconnectDelay)
			continue
		}

		c.readLoop()

		// Connection lost, reconnect
		c.connected.Store(false)
		c.reconnects.Add(1)
		time.Sleep(WSReconnectDelay)
	}
}

func (c *WSConnection) connect(apiKey string) error {
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	headers := make(map[string][]string)
	if apiKey != "" {
		headers["Authorization"] = []string{"Bearer " + apiKey}
	}

	conn, _, err := dialer.DialContext(c.ctx, TonAPIWSURL, headers)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}

	c.conn = conn
	c.connected.Store(true)

	// Subscribe to accounts with opcode filtering
	if err := c.subscribe(); err != nil {
		conn.Close()
		return fmt.Errorf("subscribe: %w", err)
	}

	logger.Debug("WS connection established",
		logger.Int("conn_id", c.id),
		logger.Int("pools", len(c.pools)),
	)

	return nil
}

func (c *WSConnection) subscribe() error {
	// Build subscription params with opcode filter
	// Format: "account_id;operations=op1,op2"
	params := make([]string, len(c.pools))
	opFilter := ""
	if len(c.opcodes) > 0 {
		opFilter = ";operations=" + joinOpcodes(c.opcodes)
	}

	for i, pool := range c.pools {
		params[i] = pool + opFilter
	}

	msg := map[string]interface{}{
		"id":      c.id,
		"jsonrpc": "2.0",
		"method":  "subscribe_account",
		"params":  params,
	}

	return c.conn.WriteJSON(msg)
}

func joinOpcodes(opcodes []string) string {
	result := ""
	for i, op := range opcodes {
		if i > 0 {
			result += ","
		}
		result += op
	}
	return result
}

func (c *WSConnection) readLoop() {
	c.conn.SetReadDeadline(time.Now().Add(WSReadTimeout))

	// Ping handler
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(WSReadTimeout))
		return nil
	})

	// track ping goroutine with WaitGroup so it doesn't leak
	var pingWg sync.WaitGroup
	pingWg.Add(1)
	go func() {
		defer pingWg.Done()
		ticker := time.NewTicker(WSPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-c.ctx.Done():
				return
			case <-ticker.C:
				if c.conn != nil {
					c.conn.WriteMessage(websocket.PingMessage, nil)
				}
			}
		}
	}()
	defer pingWg.Wait()

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		_, message, err := c.conn.ReadMessage()
		if err != nil {
			logger.Debug("WS read error",
				logger.Int("conn_id", c.id),
				logger.Err(err),
			)
			return
		}

		c.messagesReceived.Add(1)
		c.lastMessage.Store(time.Now())
		c.conn.SetReadDeadline(time.Now().Add(WSReadTimeout))

		c.processMessage(message)
	}
}

func (c *WSConnection) processMessage(data []byte) {
	var msg struct {
		Method string `json:"method"`
		Params struct {
			AccountID string `json:"account_id"`
			Lt        uint64 `json:"lt"`
			TxHash    string `json:"tx_hash"`
		} `json:"params"`
	}

	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}

	if msg.Method != "account_transaction" {
		return
	}

	c.eventsMatched.Add(1)

	event := &PoolEvent{
		PoolAddress: msg.Params.AccountID,
		TxHash:      msg.Params.TxHash,
		Lt:          msg.Params.Lt,
		Timestamp:   time.Now(),
	}

	select {
	case c.events <- event:
	default:
		// Queue full, drop event (shouldn't happen with large buffer)
	}
}

func (c *WSConnection) Stop() {
	c.cancel()
	if c.conn != nil {
		c.conn.Close()
	}
}

func (c *WSConnection) GetStats() map[string]interface{} {
	lastMsg, _ := c.lastMessage.Load().(time.Time)
	return map[string]interface{}{
		"id":                c.id,
		"pools":             len(c.pools),
		"connected":         c.connected.Load(),
		"messages_received": c.messagesReceived.Load(),
		"events_matched":    c.eventsMatched.Load(),
		"reconnects":        c.reconnects.Load(),
		"last_message":      lastMsg,
	}
}

// OPTIMIZED WATCHER - Main orchestrator

type OptimizedWatcher struct {
	// State
	pools      *ShardedPoolMap
	poolKeys   []string // All pool addresses for batching
	poolKeysMu sync.RWMutex
	poolGraph  *PoolGraph // Graph for O(k) arbitrage detection

	// Connections
	wsConns  []*WSConnection
	litePool *LiteClientPool
	apiKey   string

	// Channels
	events  chan *PoolEvent     // Raw events from WebSocket
	updates chan *PoolUpdate    // Processed updates with reserves
	arbOpps chan *ArbitragePath // Arbitrage opportunities

	// Workers
	workerWg sync.WaitGroup

	// Stats
	eventsReceived  atomic.Uint64
	reservesFetched atomic.Uint64
	updatesSent     atomic.Uint64
	arbsDetected    atomic.Uint64
	errors          atomic.Uint64
	lastUpdate      atomic.Value

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewOptimizedWatcher(liteClientFactory func() (ton.APIClientWrapped, error), apiKey string) (*OptimizedWatcher, error) {
	// Create LiteClient pool
	litePool, err := NewLiteClientPool(liteClientFactory, LiteClientPoolSize)
	if err != nil {
		return nil, fmt.Errorf("create LiteClient pool: %w", err)
	}

	return &OptimizedWatcher{
		pools:     NewShardedPoolMap(),
		poolGraph: NewPoolGraph(),
		litePool:  litePool,
		apiKey:    apiKey,
		events:    make(chan *PoolEvent, EventQueueSize),
		updates:   make(chan *PoolUpdate, UpdateQueueSize),
		arbOpps:   make(chan *ArbitragePath, 10000),
	}, nil
}

// RegisterPools registers pools for monitoring
func (w *OptimizedWatcher) RegisterPools(pools []*WatchedPool) {
	w.poolKeysMu.Lock()
	defer w.poolKeysMu.Unlock()

	for _, p := range pools {
		key := normalizeAddressForTonAPI(p.Address)
		w.poolKeys = append(w.poolKeys, key)

		w.pools.Set(key, &PoolState{
			Address: p.Address,
			Token0:  p.Token0,
			Token1:  p.Token1,
			DEX:     p.DEX,
			Version: 1,
		})

		// Add to pool graph for O(k) arbitrage detection
		token0Str := ""
		token1Str := ""
		if p.Token0 != nil {
			token0Str = p.Token0.String()
		}
		if p.Token1 != nil {
			token1Str = p.Token1.String()
		}
		w.poolGraph.AddPool(key, token0Str, token1Str, p.DEX)
	}

	logger.Info("OptimizedWatcher: Pools registered",
		logger.Int("count", len(pools)),
		logger.Int("total", len(w.poolKeys)),
	)
}

// Start begins monitoring
func (w *OptimizedWatcher) Start(ctx context.Context) error {
	w.ctx, w.cancel = context.WithCancel(ctx)

	// Start worker pool
	for i := 0; i < WorkerPoolSize; i++ {
		w.workerWg.Add(1)
		go w.worker(i)
	}

	// Create WebSocket connections (batched)
	w.poolKeysMu.RLock()
	poolKeys := make([]string, len(w.poolKeys))
	copy(poolKeys, w.poolKeys)
	w.poolKeysMu.RUnlock()

	opcodes := []string{OpStonfiSwapStr, OpStonfiSwapV2Str, OpDedustSwapStr, OpDedustSwapInternalStr}

	connCount := (len(poolKeys) + PoolsPerConnection - 1) / PoolsPerConnection
	if connCount > MaxConnections {
		connCount = MaxConnections
	}

	w.wsConns = make([]*WSConnection, 0, connCount)

	for i := 0; i < connCount; i++ {
		start := i * PoolsPerConnection
		end := start + PoolsPerConnection
		if end > len(poolKeys) {
			end = len(poolKeys)
		}

		batch := poolKeys[start:end]
		conn := NewWSConnection(i, batch, opcodes, w.events)

		if err := conn.Start(w.apiKey); err != nil {
			logger.Warn("Failed to start WS connection",
				logger.Int("conn_id", i),
				logger.Err(err),
			)
			continue
		}

		w.wsConns = append(w.wsConns, conn)
	}

	// Start stats reporter
	w.wg.Add(1)
	go w.statsReporter()

	logger.Info("OptimizedWatcher started",
		logger.Int("ws_connections", len(w.wsConns)),
		logger.Int("workers", WorkerPoolSize),
		logger.Int("pools", len(poolKeys)),
		logger.Int("lite_clients", LiteClientPoolSize),
	)

	return nil
}

// worker processes events from the queue
func (w *OptimizedWatcher) worker(id int) {
	defer w.workerWg.Done()

	for {
		select {
		case <-w.ctx.Done():
			return
		case event, ok := <-w.events:
			if !ok {
				return
			}
			w.processEvent(event)
		}
	}
}

// processEvent handles a single pool event
func (w *OptimizedWatcher) processEvent(event *PoolEvent) {
	w.eventsReceived.Add(1)

	// Get pool state
	poolState, exists := w.pools.Get(event.PoolAddress)
	if !exists {
		return
	}

	// Skip if we already processed this LT
	if event.Lt <= poolState.LastLT {
		return
	}

	// Fetch reserves via LiteClient pool
	ctx, cancel := context.WithTimeout(w.ctx, LiteClientTimeout)
	reserves, err := w.fetchReserves(ctx, poolState)
	cancel()

	if err != nil {
		w.errors.Add(1)
		return
	}

	w.reservesFetched.Add(1)

	// Update pool state
	w.pools.Update(event.PoolAddress, func(p *PoolState) {
		p.Reserve0 = reserves.Reserve0
		p.Reserve1 = reserves.Reserve1
		p.LastLT = event.Lt
		p.LastUpdate = time.Now()
		p.Pending = event.FromMempool

		// Calculate price
		if reserves.Reserve0 != nil && reserves.Reserve0.Sign() > 0 {
			r0 := decimal.NewFromBigInt(reserves.Reserve0, 0)
			r1 := decimal.NewFromBigInt(reserves.Reserve1, 0)
			p.Price = r1.Div(r0)
		}
	})

	// Update pool graph for O(k) arbitrage detection
	if reserves.Reserve0 != nil && reserves.Reserve1 != nil {
		r0 := decimal.NewFromBigInt(reserves.Reserve0, 0)
		r1 := decimal.NewFromBigInt(reserves.Reserve1, 0)
		w.poolGraph.UpdatePoolReserves(event.PoolAddress, r0, r1)
	}

	// Check for arbitrage opportunities from pool graph
	select {
	case arb := <-w.poolGraph.GetOpportunities():
		w.arbsDetected.Add(1)
		select {
		case w.arbOpps <- arb:
		default:
		}
	default:
	}

	// Send update
	update := &PoolUpdate{
		Pool:      poolState.Address,
		Token0:    poolState.Token0,
		Token1:    poolState.Token1,
		Reserve0:  reserves.Reserve0,
		Reserve1:  reserves.Reserve1,
		TxLT:      event.Lt,
		TxHash:    []byte(event.TxHash),
		DEX:       poolState.DEX,
		Timestamp: time.Now(),
	}

	select {
	case w.updates <- update:
		w.updatesSent.Add(1)
		w.lastUpdate.Store(time.Now())
	default:
		// Queue full
	}
}

// fetchReserves gets reserves using LiteClient pool
func (w *OptimizedWatcher) fetchReserves(ctx context.Context, pool *PoolState) (*PoolReserves, error) {
	client, idx, err := w.litePool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer w.litePool.Release(idx)

	master, err := client.GetMasterchainInfo(ctx)
	if err != nil {
		w.litePool.MarkError(idx)
		return nil, err
	}

	// Method depends on DEX
	methodName := "get_pool_data"
	if pool.DEX == "dedust" {
		methodName = "get_reserves"
	}

	result, err := client.RunGetMethod(ctx, master, pool.Address, methodName)
	if err != nil {
		w.litePool.MarkError(idx)
		return nil, err
	}

	// Parse reserves
	reserves := &PoolReserves{UpdatedAt: time.Now()}

	r0, err := result.Int(0)
	if err != nil {
		// Try alternative indexes for v2
		r0, _ = result.Int(1)
	}

	r1, err := result.Int(1)
	if err != nil {
		r1, _ = result.Int(2)
	}

	if r0 == nil || r1 == nil {
		return nil, fmt.Errorf("failed to parse reserves")
	}

	reserves.Reserve0 = r0
	reserves.Reserve1 = r1

	return reserves, nil
}

// statsReporter logs stats periodically
func (w *OptimizedWatcher) statsReporter() {
	defer w.wg.Done()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			lastUpdate, _ := w.lastUpdate.Load().(time.Time)

			// Count connected WS
			connectedWS := 0
			for _, conn := range w.wsConns {
				if conn.connected.Load() {
					connectedWS++
				}
			}

			logger.Info("OptimizedWatcher stats",
				logger.Int("pools", w.pools.Count()),
				logger.Int("ws_connected", connectedWS),
				logger.Int("ws_total", len(w.wsConns)),
				logger.Uint64("events_received", w.eventsReceived.Load()),
				logger.Uint64("reserves_fetched", w.reservesFetched.Load()),
				logger.Uint64("updates_sent", w.updatesSent.Load()),
				logger.Uint64("errors", w.errors.Load()),
				logger.Int("event_queue", len(w.events)),
				logger.Int("update_queue", len(w.updates)),
				logger.String("last_update", lastUpdate.Format(time.RFC3339)),
			)
		}
	}
}

// GetUpdates returns channel for pool updates
func (w *OptimizedWatcher) GetUpdates() <-chan *PoolUpdate {
	return w.updates
}

// GetStats returns watcher statistics
func (w *OptimizedWatcher) GetStats() map[string]interface{} {
	lastUpdate, _ := w.lastUpdate.Load().(time.Time)

	connectedWS := 0
	wsStats := make([]map[string]interface{}, len(w.wsConns))
	for i, conn := range w.wsConns {
		if conn.connected.Load() {
			connectedWS++
		}
		wsStats[i] = conn.GetStats()
	}

	return map[string]interface{}{
		"pools":            w.pools.Count(),
		"ws_connected":     connectedWS,
		"ws_total":         len(w.wsConns),
		"events_received":  w.eventsReceived.Load(),
		"reserves_fetched": w.reservesFetched.Load(),
		"updates_sent":     w.updatesSent.Load(),
		"arbs_detected":    w.arbsDetected.Load(),
		"errors":           w.errors.Load(),
		"event_queue":      len(w.events),
		"update_queue":     len(w.updates),
		"arb_queue":        len(w.arbOpps),
		"last_update":      lastUpdate,
		"ws_connections":   wsStats,
		"lite_pool":        w.litePool.GetStats(),
		"pool_graph":       w.poolGraph.GetStats(),
	}
}

// Stop stops the watcher
func (w *OptimizedWatcher) Stop() {
	if w.cancel != nil {
		w.cancel()
	}

	// Stop WebSocket connections
	for _, conn := range w.wsConns {
		conn.Stop()
	}

	// Wait for workers
	close(w.events)
	w.workerWg.Wait()

	w.wg.Wait()
	close(w.updates)
	close(w.arbOpps)

	// Close pool graph
	w.poolGraph.Close()

	logger.Info("OptimizedWatcher stopped",
		logger.Uint64("events_received", w.eventsReceived.Load()),
		logger.Uint64("updates_sent", w.updatesSent.Load()),
		logger.Uint64("arbs_detected", w.arbsDetected.Load()),
	)
}

// GetPoolCount returns number of registered pools
func (w *OptimizedWatcher) GetPoolCount() int {
	return w.pools.Count()
}

// GetPoolState returns current state of a pool
func (w *OptimizedWatcher) GetPoolState(addr string) (*PoolState, bool) {
	return w.pools.Get(addr)
}

// BuildArbitragePathCache pre-computes paths for key tokens (TON, USDT, etc.)
// Call this after registering pools for better arbitrage detection performance
func (w *OptimizedWatcher) BuildArbitragePathCache(keyTokens []string) {
	w.poolGraph.BuildPathCache(keyTokens)
	logger.Info("OptimizedWatcher: Arbitrage path cache built",
		logger.Int("key_tokens", len(keyTokens)),
	)
}

// GetArbitrageOpportunities returns the channel for detected arbitrage opportunities
// Uses O(k) graph-based detection instead of O(n²) brute force
func (w *OptimizedWatcher) GetArbitrageOpportunities() <-chan *ArbitragePath {
	return w.arbOpps
}

// GetPoolGraph returns the pool graph for direct access if needed
func (w *OptimizedWatcher) GetPoolGraph() *PoolGraph {
	return w.poolGraph
}
