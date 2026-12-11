package mev

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"
	"golang.org/x/time/rate"

	"neuroarb/pkg/logger"
)

// BinanceFeed connects to Binance WebSocket combined streams
// and publishes real-time bookTicker price updates to CEXPriceStore.
type BinanceFeed struct {
	store   *CEXPriceStore
	symbols []string // lowercase: ["ethusdt", "btcusdt", ...]

	// Notification channel for price updates
	updateCh chan struct{}

	conn   *websocket.Conn
	connMu sync.Mutex

	// Reconnection rate limiting
	reconnectLimiter *rate.Limiter

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool

	// Stats
	updatesReceived atomic.Uint64
	errors          atomic.Uint64
	reconnects      atomic.Uint64
}

// binanceStreamMsg is the combined stream wrapper.
type binanceStreamMsg struct {
	Stream string          `json:"stream"`
	Data   json.RawMessage `json:"data"`
}

// binanceBookTicker is the bookTicker payload.
type binanceBookTicker struct {
	EventTime int64  `json:"E"` // Binance server timestamp (unix ms)
	Symbol    string `json:"s"` // "ETHUSDT"
	BidPrice  string `json:"b"` // Best bid price
	BidQty    string `json:"B"` // Best bid qty
	AskPrice  string `json:"a"` // Best ask price
	AskQty    string `json:"A"` // Best ask qty
}

const (
	binanceWSBaseURL    = "wss://stream.binance.com:9443/stream?streams="
	binancePingInterval = 3 * time.Minute
	binanceReadTimeout  = 5 * time.Minute // If no message in 5min, reconnect
	maxReconnectBackoff = 30 * time.Second
)

// NewBinanceFeed creates a new Binance WebSocket price feed.
// updateCh receives a signal on every price update (non-blocking send).
func NewBinanceFeed(store *CEXPriceStore, symbols []string, updateCh chan struct{}) *BinanceFeed {
	return &BinanceFeed{
		store:            store,
		symbols:          symbols,
		updateCh:         updateCh,
		reconnectLimiter: rate.NewLimiter(rate.Every(5*time.Second), 1),
	}
}

// Start connects to Binance WS and begins streaming prices.
func (f *BinanceFeed) Start(ctx context.Context) error {
	if f.running.Swap(true) {
		return fmt.Errorf("binance feed already running")
	}

	f.ctx, f.cancel = context.WithCancel(ctx)

	f.wg.Add(1)
	go f.connectionLoop()

	logger.Info("Binance feed started",
		logger.Int("symbols", len(f.symbols)),
	)
	return nil
}

// Stop gracefully shuts down the Binance feed.
func (f *BinanceFeed) Stop() {
	if !f.running.Swap(false) {
		return
	}
	f.cancel()
	f.closeConn()
	f.wg.Wait()
	logger.Info("Binance feed stopped",
		logger.String("updates_received", fmt.Sprintf("%d", f.updatesReceived.Load())),
	)
}

// IsConnected returns true if WebSocket is active.
func (f *BinanceFeed) IsConnected() bool {
	f.connMu.Lock()
	defer f.connMu.Unlock()
	return f.conn != nil
}

// GetUpdateCount returns total updates received.
func (f *BinanceFeed) GetUpdateCount() uint64 {
	return f.updatesReceived.Load()
}

func (f *BinanceFeed) connectionLoop() {
	defer f.wg.Done()

	backoff := time.Second

	for f.running.Load() {
		select {
		case <-f.ctx.Done():
			return
		default:
		}

		// Rate limit reconnections
		if err := f.reconnectLimiter.Wait(f.ctx); err != nil {
			return // Context cancelled
		}

		err := f.connectAndStream()
		if err != nil {
			if f.ctx.Err() != nil {
				return // Shutting down
			}
			f.errors.Add(1)
			f.reconnects.Add(1)
			logger.Warn("Binance WS disconnected, reconnecting",
				logger.Err(err),
				logger.String("backoff", backoff.String()),
			)

			// Exponential backoff
			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
			case <-f.ctx.Done():
				timer.Stop()
				return
			}
			backoff = backoff * 2
			if backoff > maxReconnectBackoff {
				backoff = maxReconnectBackoff
			}
		} else {
			backoff = time.Second // Reset on clean disconnect
		}
	}
}

func (f *BinanceFeed) connectAndStream() error {
	// Build combined stream URL
	streams := make([]string, len(f.symbols))
	for i, s := range f.symbols {
		streams[i] = s + "@bookTicker"
	}
	url := binanceWSBaseURL + strings.Join(streams, "/")

	// Connect
	dialer := websocket.DefaultDialer
	dialer.HandshakeTimeout = 10 * time.Second

	conn, _, err := dialer.DialContext(f.ctx, url, nil)
	if err != nil {
		return fmt.Errorf("binance WS dial: %w", err)
	}

	f.connMu.Lock()
	f.conn = conn
	f.connMu.Unlock()

	logger.Info("Binance WS connected",
		logger.Int("streams", len(f.symbols)),
	)

	// Start ping goroutine
	pingDone := make(chan struct{})
	f.wg.Add(1)
	go f.pingLoop(conn, pingDone)

	// Read messages
	err = f.readPump(conn)

	// Cleanup
	close(pingDone)
	f.closeConn()

	return err
}

func (f *BinanceFeed) readPump(conn *websocket.Conn) error {
	for {
		select {
		case <-f.ctx.Done():
			return nil
		default:
		}

		// Set read deadline
		if err := conn.SetReadDeadline(time.Now().Add(binanceReadTimeout)); err != nil {
			return fmt.Errorf("set read deadline: %w", err)
		}

		_, msg, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				return nil
			}
			return fmt.Errorf("read message: %w", err)
		}

		f.handleMessage(msg)
	}
}

func (f *BinanceFeed) handleMessage(msg []byte) {
	var streamMsg binanceStreamMsg
	if err := json.Unmarshal(msg, &streamMsg); err != nil {
		logger.Debug("Binance WS parse error", logger.Err(err))
		return
	}

	// Parse bookTicker data
	var ticker binanceBookTicker
	if err := json.Unmarshal(streamMsg.Data, &ticker); err != nil {
		logger.Debug("Binance bookTicker parse error", logger.Err(err))
		return
	}

	// Parse prices using decimal (no float64)
	bidPrice, err := decimal.NewFromString(ticker.BidPrice)
	if err != nil {
		return
	}
	askPrice, err2 := decimal.NewFromString(ticker.AskPrice)
	if err2 != nil {
		return
	}
	bidQty, err3 := decimal.NewFromString(ticker.BidQty)
	if err3 != nil {
		bidQty = decimal.Zero
	}
	askQty, err4 := decimal.NewFromString(ticker.AskQty)
	if err4 != nil {
		askQty = decimal.Zero
	}

	// Mid price = (bid + ask) / 2
	two := decimal.NewFromInt(2)
	midPrice := bidPrice.Add(askPrice).Div(two)

	// Log Binance feed latency when event time is available
	if ticker.EventTime > 0 {
		binanceTime := time.UnixMilli(ticker.EventTime)
		latency := time.Since(binanceTime)
		if latency > 500*time.Millisecond {
			logger.Debug("Binance feed latency high",
				logger.String("symbol", ticker.Symbol),
				logger.String("latency", latency.String()),
			)
		}
	}

	// Store
	f.store.Update(&CEXPrice{
		Symbol:      ticker.Symbol,
		Price:       midPrice,
		BidPrice:    bidPrice,
		AskPrice:    askPrice,
		BidQty:      bidQty,
		AskQty:      askQty,
		Timestamp:   time.Now(),
		EventTimeMs: ticker.EventTime,
	})

	f.updatesReceived.Add(1)

	// Non-blocking notification to detector
	select {
	case f.updateCh <- struct{}{}:
	default:
		// Channel full, detector is busy - skip
	}
}

func (f *BinanceFeed) pingLoop(conn *websocket.Conn, done <-chan struct{}) {
	defer f.wg.Done()

	ticker := time.NewTicker(binancePingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return
		case <-f.ctx.Done():
			return
		case <-ticker.C:
			f.connMu.Lock()
			if f.conn == conn {
				if err := conn.WriteControl(
					websocket.PingMessage,
					nil,
					time.Now().Add(10*time.Second),
				); err != nil {
					logger.Debug("Binance WS ping failed", logger.Err(err))
				}
			}
			f.connMu.Unlock()
		}
	}
}

func (f *BinanceFeed) closeConn() {
	f.connMu.Lock()
	defer f.connMu.Unlock()
	if f.conn != nil {
		_ = f.conn.Close()
		f.conn = nil
	}
}
