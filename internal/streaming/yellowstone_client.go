package streaming

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"neuroarb/pkg/logger"

	"go.uber.org/zap"
)

// YellowstoneClient connects to QuickNode's Yellowstone gRPC-compatible endpoint
// for streaming Solana account updates. Falls back to WebSocket-based streaming
// if gRPC is not available.
type YellowstoneClient struct {
	endpoint string
	token    string
	handler  YellowstoneHandler

	conn   *websocket.Conn
	connMu sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc

	commitmentLevel      string
	reconnectInterval    time.Duration
	maxReconnectAttempts int

	wg sync.WaitGroup // tracks readLoop + pingLoop goroutines

	eventsReceived  atomic.Uint64
	eventsProcessed atomic.Uint64
	errors          atomic.Uint64
	connected       atomic.Bool
	startTime       time.Time
	closed          atomic.Bool
}

// YellowstoneHandler processes Solana account updates from Yellowstone.
type YellowstoneHandler interface {
	HandleAccountUpdate(update *SolanaAccountUpdate) error
}

// YellowstoneHandlerFunc is a function adapter for YellowstoneHandler.
type YellowstoneHandlerFunc func(update *SolanaAccountUpdate) error

func (f YellowstoneHandlerFunc) HandleAccountUpdate(update *SolanaAccountUpdate) error {
	return f(update)
}

// SolanaAccountUpdate represents a Solana account data change.
type SolanaAccountUpdate struct {
	Pubkey    string    `json:"pubkey"`
	Owner     string    `json:"owner"`
	Data      []byte    `json:"data"`
	Lamports  uint64    `json:"lamports"`
	Slot      uint64    `json:"slot"`
	Timestamp time.Time `json:"timestamp"`
}

// NewYellowstoneClient creates a new Yellowstone streaming client.
func NewYellowstoneClient(
	ctx context.Context,
	endpoint, token, commitmentLevel string,
	handler YellowstoneHandler,
	reconnectInterval time.Duration,
	maxReconnectAttempts int,
) *YellowstoneClient {
	childCtx, cancel := context.WithCancel(ctx)
	return &YellowstoneClient{
		endpoint:             endpoint,
		token:                token,
		handler:              handler,
		ctx:                  childCtx,
		cancel:               cancel,
		commitmentLevel:      commitmentLevel,
		reconnectInterval:    reconnectInterval,
		maxReconnectAttempts: maxReconnectAttempts,
		startTime:            time.Now(),
	}
}

// yellowstoneMessage represents a Yellowstone WebSocket message.
type yellowstoneMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type yellowstoneSubscribeResult struct {
	Result struct {
		Context struct {
			Slot uint64 `json:"slot"`
		} `json:"context"`
		Value struct {
			Pubkey  string `json:"pubkey"`
			Account struct {
				Lamports uint64   `json:"lamports"`
				Data     []string `json:"data"` // [base64_data, "base64"]
				Owner    string   `json:"owner"`
			} `json:"account"`
		} `json:"value"`
	} `json:"result"`
}

// Start connects and begins streaming account updates.
func (y *YellowstoneClient) Start(programIDs []string) error {
	if err := y.connect(); err != nil {
		return fmt.Errorf("connect to Yellowstone: %w", err)
	}

	// Subscribe to program accounts.
	for _, programID := range programIDs {
		if err := y.subscribeProgramAccounts(programID); err != nil {
			logger.Warn("Failed to subscribe to program",
				zap.String("program", programID),
				zap.Error(err),
			)
		}
	}

	y.wg.Add(1)
	go y.readLoop()

	logger.Info("Yellowstone client started",
		zap.Int("programs", len(programIDs)),
	)

	return nil
}

// connect establishes WebSocket connection to Yellowstone endpoint.
func (y *YellowstoneClient) connect() error {
	url := fmt.Sprintf("%s?token=%s", y.endpoint, y.token)

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	header := http.Header{}
	conn, _, err := dialer.DialContext(y.ctx, url, header)
	if err != nil {
		return fmt.Errorf("websocket dial: %w", err)
	}

	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	y.connMu.Lock()
	y.conn = conn
	y.connMu.Unlock()

	y.connected.Store(true)

	return nil
}

// subscribeProgramAccounts sends a programSubscribe request.
func (y *YellowstoneClient) subscribeProgramAccounts(programID string) error {
	y.connMu.Lock()
	conn := y.conn
	y.connMu.Unlock()

	if conn == nil {
		return fmt.Errorf("not connected")
	}

	msg := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "programSubscribe",
		"params": []interface{}{
			programID,
			map[string]interface{}{
				"encoding":   "base64",
				"commitment": y.commitmentLevel,
			},
		},
	}

	return conn.WriteJSON(msg)
}

// readLoop reads messages from the Yellowstone WebSocket.
func (y *YellowstoneClient) readLoop() {
	defer y.wg.Done()
	defer y.handleDisconnect()

	// track pingLoop in WaitGroup
	y.wg.Add(1)
	go y.pingLoop()

	for {
		select {
		case <-y.ctx.Done():
			return
		default:
		}

		y.connMu.Lock()
		conn := y.conn
		y.connMu.Unlock()

		if conn == nil {
			return
		}

		_, message, err := conn.ReadMessage()
		if err != nil {
			if y.closed.Load() {
				return
			}
			logger.Warn("Yellowstone read error",
				zap.Error(err),
			)
			y.errors.Add(1)
			y.connected.Store(false)
			y.reconnect()
			return
		}

		y.eventsReceived.Add(1)
		y.processMessage(message)
	}
}

// processMessage parses and dispatches a Yellowstone message.
func (y *YellowstoneClient) processMessage(data []byte) {
	var msg yellowstoneMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}

	if msg.Method != "programNotification" {
		return
	}

	var result yellowstoneSubscribeResult
	if err := json.Unmarshal(msg.Params, &result); err != nil {
		return
	}

	update := &SolanaAccountUpdate{
		Pubkey:    result.Result.Value.Pubkey,
		Owner:     result.Result.Value.Account.Owner,
		Lamports:  result.Result.Value.Account.Lamports,
		Slot:      result.Result.Context.Slot,
		Timestamp: time.Now(),
	}

	// Decode base64 data if available.
	if len(result.Result.Value.Account.Data) > 0 {
		// Data comes as base64 string, but we store raw bytes for the handler to decode.
		// The handler (scanner) knows the specific account layout.
		update.Data = []byte(result.Result.Value.Account.Data[0])
	}

	if err := y.handler.HandleAccountUpdate(update); err != nil {
		logger.Debug("Failed to handle Yellowstone update",
			zap.String("pubkey", update.Pubkey),
			zap.Error(err),
		)
		y.errors.Add(1)
		return
	}

	y.eventsProcessed.Add(1)
}

// pingLoop sends periodic pings.
func (y *YellowstoneClient) pingLoop() {
	defer y.wg.Done()
	ticker := time.NewTicker(wsPingPeriod)
	defer ticker.Stop()

	for {
		select {
		case <-y.ctx.Done():
			return
		case <-ticker.C:
			y.connMu.Lock()
			conn := y.conn
			y.connMu.Unlock()

			if conn == nil {
				return
			}

			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteWait)); err != nil {
				return
			}
		}
	}
}

// handleDisconnect cleans up after disconnect.
func (y *YellowstoneClient) handleDisconnect() {
	y.connMu.Lock()
	if y.conn != nil {
		y.conn.Close()
		y.conn = nil
	}
	y.connMu.Unlock()

	y.connected.Store(false)
}

// reconnect attempts reconnection with backoff.
func (y *YellowstoneClient) reconnect() {
	delay := y.reconnectInterval

	for attempt := 1; attempt <= y.maxReconnectAttempts; attempt++ {
		select {
		case <-y.ctx.Done():
			return
		case <-time.After(delay):
		}

		logger.Info("Yellowstone reconnect attempt",
			zap.Int("attempt", attempt),
		)

		if err := y.connect(); err != nil {
			delay *= 2
			if delay > 60*time.Second {
				delay = 60 * time.Second
			}
			continue
		}

		y.wg.Add(1)
		go y.readLoop()
		return
	}

	logger.Error("Yellowstone reconnection exhausted",
		zap.Int("max_attempts", y.maxReconnectAttempts),
	)
}

// GetStats returns Yellowstone client statistics.
func (y *YellowstoneClient) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"connected":        y.connected.Load(),
		"events_received":  y.eventsReceived.Load(),
		"events_processed": y.eventsProcessed.Load(),
		"errors":           y.errors.Load(),
		"uptime":           time.Since(y.startTime).String(),
	}
}

// Stop gracefully closes the Yellowstone client.
func (y *YellowstoneClient) Stop() {
	if !y.closed.CompareAndSwap(false, true) {
		return
	}
	y.cancel()

	y.connMu.Lock()
	if y.conn != nil {
		y.conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(wsWriteWait),
		)
		y.conn.Close()
		y.conn = nil
	}
	y.connMu.Unlock()

	// wait for all goroutines to finish
	y.wg.Wait()

	logger.Info("Yellowstone client stopped")
}
