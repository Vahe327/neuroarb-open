package ton

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xssnick/tonutils-go/address"

	"neuroarb/pkg/logger"
)

// TonAPI SSE Streaming Client
// Subscribes to ALL blockchain transactions and filters by registered pools
// Much faster than LiteClient polling - push instead of pull

const (
	TonAPISSEEndpoint    = "https://tonapi.io/v2/sse/accounts/traces"
	TonAPIWSEndpoint     = "wss://tonapi.io/v2/websocket"
	SSEReconnectDelay    = 2 * time.Second
	SSEMaxReconnectDelay = 30 * time.Second
	TraceBufferSize      = 5000 // Reduced from 100000 to lower RAM
)

// TraceEvent represents a transaction trace from TonAPI
type TraceEvent struct {
	AccountID string   `json:"account_id"`
	Lt        uint64   `json:"lt"`
	TxHash    string   `json:"tx_hash"`
	Accounts  []string `json:"accounts"` // All accounts involved in trace
}

// SSEMessage represents SSE message format
type SSEMessage struct {
	Event string `json:"event"`
	Data  string `json:"data"`
}

// TonAPIStreamClient handles real-time transaction streaming via TonAPI SSE
type TonAPIStreamClient struct {
	apiKey string

	// Pool registry for filtering - O(1) lookup
	pools   map[string]*WatchedPool // normalized address -> pool info
	poolsMu sync.RWMutex

	// Priority pools for SSE subscription (from AdaptivePoolSelector)
	priorityPools   []*address.Address
	priorityPoolsMu sync.RWMutex

	// Signal to reconnect with new priority pools
	reconnectSignal chan struct{}

	// Output channel for matched traces
	traces chan *PoolTraceEvent

	// Stats
	tracesReceived  atomic.Uint64
	tracesMatched   atomic.Uint64
	reconnects      atomic.Uint64
	lastTraceTime   atomic.Value // time.Time
	connectionAlive atomic.Bool

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// PoolTraceEvent represents a trace that matched one of our pools
type PoolTraceEvent struct {
	Pool      *address.Address
	PoolInfo  *WatchedPool
	TxHash    string
	Lt        uint64
	Accounts  []string
	Timestamp time.Time
}

// NewTonAPIStreamClient creates a new TonAPI SSE streaming client
func NewTonAPIStreamClient(apiKey string) *TonAPIStreamClient {
	return &TonAPIStreamClient{
		apiKey:          apiKey,
		pools:           make(map[string]*WatchedPool),
		traces:          make(chan *PoolTraceEvent, TraceBufferSize),
		reconnectSignal: make(chan struct{}, 1),
	}
}

// UpdatePriorityPools updates the list of pools to subscribe via SSE
// This triggers a reconnection with the new pool list
func (c *TonAPIStreamClient) UpdatePriorityPools(pools []*address.Address) {
	c.priorityPoolsMu.Lock()
	c.priorityPools = pools
	c.priorityPoolsMu.Unlock()

	logger.Info("TonAPI Stream: Priority pools updated",
		logger.Int("count", len(pools)),
	)

	// Signal reconnection needed
	select {
	case c.reconnectSignal <- struct{}{}:
	default:
		// Already signaled
	}
}

// RegisterPools registers pools for monitoring
func (c *TonAPIStreamClient) RegisterPools(pools []*WatchedPool) {
	c.poolsMu.Lock()
	defer c.poolsMu.Unlock()

	for _, pool := range pools {
		key := normalizeAddressForTonAPI(pool.Address)
		c.pools[key] = pool
	}

	logger.Info("TonAPI Stream: Pools registered",
		logger.Int("count", len(pools)),
		logger.Int("total", len(c.pools)),
	)
}

// normalizeAddressForTonAPI converts address to TonAPI format (0:hex lowercase)
func normalizeAddressForTonAPI(addr *address.Address) string {
	if addr == nil {
		return ""
	}
	return strings.ToLower(fmt.Sprintf("%d:%x", addr.Workchain(), addr.Data()))
}

// normalizeAccountID normalizes an account ID for comparison
// TonAPI may return addresses in various formats:
// - Raw: "0:abc123..." (workchain:hex)
// - User-friendly: "EQAbc..." or "UQAbc..."
func normalizeAccountID(accountID string) string {
	accountID = strings.TrimSpace(accountID)

	// If it's already in raw format (contains ":")
	if strings.Contains(accountID, ":") {
		return strings.ToLower(accountID)
	}

	// Try to parse as user-friendly address
	if len(accountID) > 0 && (accountID[0] == 'E' || accountID[0] == 'U' ||
		accountID[0] == 'k' || accountID[0] == '0') {
		addr, err := address.ParseAddr(accountID)
		if err == nil {
			return normalizeAddressForTonAPI(addr)
		}
	}

	// Return as lowercase if can't parse
	return strings.ToLower(accountID)
}

// Start begins streaming all transactions via SSE
func (c *TonAPIStreamClient) Start(ctx context.Context) error {
	c.ctx, c.cancel = context.WithCancel(ctx)

	c.wg.Add(1)
	go c.streamLoop()

	logger.Info("TonAPI SSE Stream started",
		logger.String("endpoint", TonAPISSEEndpoint),
		logger.Int("pools_registered", len(c.pools)),
	)

	return nil
}

// streamLoop maintains SSE connection with automatic reconnection
func (c *TonAPIStreamClient) streamLoop() {
	defer c.wg.Done()

	reconnectDelay := SSEReconnectDelay

	for {
		select {
		case <-c.ctx.Done():
			logger.Info("TonAPI SSE Stream stopping (context done)")
			return
		case <-c.reconnectSignal:
			// Priority pools changed, reconnect immediately
			logger.Info("TonAPI SSE: Reconnecting due to priority pools update")
			reconnectDelay = SSEReconnectDelay
			continue
		default:
		}

		// Create a child context that can be cancelled for reconnection
		streamCtx, streamCancel := context.WithCancel(c.ctx)

		// Monitor reconnect signal in background
		go func() {
			select {
			case <-c.reconnectSignal:
				logger.Info("TonAPI SSE: Cancelling stream for priority pools update")
				streamCancel()
			case <-streamCtx.Done():
			}
		}()

		err := c.connectAndStreamWithContext(streamCtx)
		streamCancel() // Clean up

		if err != nil {
			if c.ctx.Err() != nil {
				return // Main context cancelled
			}

			// Check if it was a reconnect signal
			select {
			case <-c.reconnectSignal:
				// Drain any pending signal and reconnect immediately
				logger.Info("TonAPI SSE: Reconnecting with new priority pools")
				reconnectDelay = SSEReconnectDelay
				continue
			default:
			}

			c.reconnects.Add(1)
			logger.Warn("TonAPI SSE connection error, reconnecting",
				logger.Err(err),
				logger.String("delay", reconnectDelay.String()),
				logger.Uint64("reconnects", c.reconnects.Load()),
			)

			select {
			case <-c.ctx.Done():
				return
			case <-c.reconnectSignal:
				// Priority pools updated during wait, reconnect immediately
				logger.Info("TonAPI SSE: Priority pools updated during backoff")
				reconnectDelay = SSEReconnectDelay
				continue
			case <-time.After(reconnectDelay):
			}

			// Exponential backoff
			reconnectDelay = reconnectDelay * 2
			if reconnectDelay > SSEMaxReconnectDelay {
				reconnectDelay = SSEMaxReconnectDelay
			}
		} else {
			// Reset delay on successful connection
			reconnectDelay = SSEReconnectDelay
		}
	}
}

// connectAndStreamWithContext establishes SSE connection and processes events
// Uses provided context for cancellation (allows reconnection on priority pools update)
func (c *TonAPIStreamClient) connectAndStreamWithContext(ctx context.Context) error {
	// Build URL with specific pool addresses
	// TonAPI allows up to ~100 accounts per SSE connection
	maxAccounts := 100
	accounts := make([]string, 0, maxAccounts)
	usedAddresses := make(map[string]bool)

	// First, add priority pools (from AdaptivePoolSelector)
	c.priorityPoolsMu.RLock()
	priorityCount := len(c.priorityPools)
	for _, addr := range c.priorityPools {
		if addr != nil && len(accounts) < maxAccounts {
			addrStr := addr.String()
			if !usedAddresses[addrStr] {
				accounts = append(accounts, addrStr)
				usedAddresses[addrStr] = true
			}
		}
	}
	c.priorityPoolsMu.RUnlock()

	// Fill remaining slots with other registered pools
	c.poolsMu.RLock()
	poolCount := len(c.pools)
	for _, pool := range c.pools {
		if pool.Address != nil && len(accounts) < maxAccounts {
			addrStr := pool.Address.String()
			if !usedAddresses[addrStr] {
				accounts = append(accounts, addrStr)
				usedAddresses[addrStr] = true
			}
		}
	}
	c.poolsMu.RUnlock()

	if len(accounts) == 0 {
		// No pools registered yet, wait and retry
		logger.Debug("TonAPI SSE: No pools registered yet, waiting...")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
		return nil
	}

	// Build URL with accounts parameter
	url := TonAPISSEEndpoint + "?accounts=" + strings.Join(accounts, ",")

	hasKey := c.apiKey != ""
	logger.Info("TonAPI SSE connecting",
		logger.Int("priority_pools", priorityCount),
		logger.Int("accounts", len(accounts)),
		logger.Int("total_pools", poolCount),
		logger.Bool("has_api_key", hasKey),
	)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Connection", "keep-alive")

	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	client := &http.Client{
		Timeout: 0, // No timeout for SSE (long-lived connection)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Read error body for more details
		body := make([]byte, 1024)
		n, _ := resp.Body.Read(body)
		return fmt.Errorf("unexpected status: %d, body: %s", resp.StatusCode, string(body[:n]))
	}

	c.connectionAlive.Store(true)
	defer c.connectionAlive.Store(false)

	logger.Info("TonAPI SSE connected",
		logger.String("status", resp.Status),
	)

	// Stale connection watchdog: if no data received for 60s, force reconnect.
	// TonAPI sends heartbeats every ~30s, so 60s without data means the connection is dead.
	const staleTimeout = 60 * time.Second
	staleTimer := time.NewTimer(staleTimeout)
	defer staleTimer.Stop()

	// Channel to receive lines from scanner goroutine
	type scanResult struct {
		line string
		err  error
		done bool
	}
	lineCh := make(chan scanResult, 100)

	// Scanner goroutine reads lines and sends them to lineCh
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 1024*1024), 1024*1024)

		for scanner.Scan() {
			select {
			case lineCh <- scanResult{line: scanner.Text()}:
			case <-ctx.Done():
				return
			}
		}

		scanErr := scanner.Err()
		select {
		case lineCh <- scanResult{err: scanErr, done: true}:
		case <-ctx.Done():
		}
	}()

	var eventType string
	var dataLines []string

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-staleTimer.C:
			return fmt.Errorf("SSE connection stale: no data received for %s", staleTimeout)

		case result := <-lineCh:
			if result.done {
				if result.err != nil {
					return fmt.Errorf("read stream: %w", result.err)
				}
				return nil // Stream ended cleanly
			}

			// Reset stale timer on any data received
			if !staleTimer.Stop() {
				select {
				case <-staleTimer.C:
				default:
				}
			}
			staleTimer.Reset(staleTimeout)

			line := result.line

			if line == "" {
				// Empty line = end of event
				if eventType != "" && len(dataLines) > 0 {
					data := strings.Join(dataLines, "\n")
					c.processEvent(eventType, data)
				}
				eventType = ""
				dataLines = nil
				continue
			}

			if strings.HasPrefix(line, "event:") {
				eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimPrefix(line, "data:"))
			}
		}
	}
}

// processEvent handles incoming SSE events
func (c *TonAPIStreamClient) processEvent(eventType, data string) {
	c.tracesReceived.Add(1)
	c.lastTraceTime.Store(time.Now())

	switch eventType {
	case "trace":
		c.handleTraceEvent(data)
	case "heartbeat":
		// Heartbeat - connection alive
		logger.Debug("TonAPI SSE heartbeat received")
	case "message":
		// Initial connection message
		logger.Debug("TonAPI SSE message", logger.String("data", data[:min(100, len(data))]))
	default:
		// Unknown event type
		logger.Debug("TonAPI SSE unknown event", logger.String("type", eventType))
	}

	// Log stats periodically (every 1000 traces)
	if c.tracesReceived.Load()%1000 == 0 {
		c.poolsMu.RLock()
		poolCount := len(c.pools)
		c.poolsMu.RUnlock()

		logger.Info("TonAPI SSE stats",
			logger.Uint64("traces_received", c.tracesReceived.Load()),
			logger.Uint64("traces_matched", c.tracesMatched.Load()),
			logger.Int("pools_registered", poolCount),
		)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// handleTraceEvent processes a trace event and checks for pool matches
func (c *TonAPIStreamClient) handleTraceEvent(data string) {
	var trace TraceEvent
	if err := json.Unmarshal([]byte(data), &trace); err != nil {
		logger.Debug("Failed to parse trace event",
			logger.Err(err),
		)
		return
	}

	// Check if any account in trace is one of our pools
	c.poolsMu.RLock()
	defer c.poolsMu.RUnlock()

	for _, accountID := range trace.Accounts {
		// Normalize accountID for comparison (TonAPI may return different formats)
		normalizedID := normalizeAccountID(accountID)
		poolInfo, exists := c.pools[normalizedID]
		if !exists {
			continue
		}

		// Match found!
		c.tracesMatched.Add(1)

		event := &PoolTraceEvent{
			Pool:      poolInfo.Address,
			PoolInfo:  poolInfo,
			TxHash:    trace.TxHash,
			Lt:        trace.Lt,
			Accounts:  trace.Accounts,
			Timestamp: time.Now(),
		}

		// Send to channel (non-blocking)
		select {
		case c.traces <- event:
		default:
			// Channel full - drop oldest
			select {
			case <-c.traces:
				select {
				case c.traces <- event:
				default:
				}
			default:
			}
		}

		logger.Debug("TonAPI: Pool trace matched",
			logger.String("pool", poolInfo.Address.String()),
			logger.String("dex", poolInfo.DEX),
			logger.String("tx_hash", trace.TxHash),
		)
	}
}

// GetTraces returns channel for receiving pool trace events
func (c *TonAPIStreamClient) GetTraces() <-chan *PoolTraceEvent {
	return c.traces
}

// GetStats returns streaming statistics
func (c *TonAPIStreamClient) GetStats() map[string]interface{} {
	lastTrace, _ := c.lastTraceTime.Load().(time.Time)

	c.poolsMu.RLock()
	poolCount := len(c.pools)
	c.poolsMu.RUnlock()

	return map[string]interface{}{
		"connected":        c.connectionAlive.Load(),
		"pools_registered": poolCount,
		"traces_received":  c.tracesReceived.Load(),
		"traces_matched":   c.tracesMatched.Load(),
		"reconnects":       c.reconnects.Load(),
		"last_trace_time":  lastTrace,
		"queue_size":       len(c.traces),
	}
}

// Stop stops the streaming client
func (c *TonAPIStreamClient) Stop() {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
	close(c.traces)

	logger.Info("TonAPI SSE Stream stopped",
		logger.Uint64("traces_received", c.tracesReceived.Load()),
		logger.Uint64("traces_matched", c.tracesMatched.Load()),
	)
}
