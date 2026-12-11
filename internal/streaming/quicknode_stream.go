package streaming

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/gorilla/websocket"

	"neuroarb/pkg/logger"

	"go.uber.org/zap"
)

const (
	wsWriteWait  = 10 * time.Second
	wsPongWait   = 60 * time.Second
	wsPingPeriod = 30 * time.Second
)

// QuickNodeStream connects to a QuickNode Streams WebSocket endpoint
// and processes incoming blockchain events in real-time.
type QuickNodeStream struct {
	chainName string
	streamID  string
	token     string
	handler   StreamHandler

	conn   *websocket.Conn
	connMu sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // Tracks all goroutines (readLoop, pingLoop)

	stats     StreamStats
	statsMu   sync.RWMutex
	startTime time.Time

	reconnectInterval    time.Duration
	maxReconnectAttempts int

	closed atomic.Bool
}

// NewQuickNodeStream creates a new QuickNode Stream client.
func NewQuickNodeStream(
	ctx context.Context,
	chainName, streamID, token string,
	handler StreamHandler,
	reconnectInterval time.Duration,
	maxReconnectAttempts int,
) *QuickNodeStream {
	childCtx, cancel := context.WithCancel(ctx)
	return &QuickNodeStream{
		chainName:            chainName,
		streamID:             streamID,
		token:                token,
		handler:              handler,
		ctx:                  childCtx,
		cancel:               cancel,
		startTime:            time.Now(),
		reconnectInterval:    reconnectInterval,
		maxReconnectAttempts: maxReconnectAttempts,
		stats: StreamStats{
			ChainName: chainName,
		},
	}
}

// streamMessage represents a message from QuickNode Streams.
type streamMessage struct {
	// QuickNode Streams sends logs as JSON-RPC style messages.
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// streamLogResult holds the log data from a stream.
type streamLogResult struct {
	Result *streamLogData `json:"result"`
}

type streamLogData struct {
	Address     string   `json:"address"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	BlockNumber string   `json:"blockNumber"`
	TxHash      string   `json:"transactionHash"`
	LogIndex    string   `json:"logIndex"`
}

// Start connects to the QuickNode Stream and begins processing events.
func (s *QuickNodeStream) Start() error {
	if err := s.connect(); err != nil {
		return fmt.Errorf("initial connection to stream %s: %w", s.chainName, err)
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.readLoop()
	}()

	logger.Info("QuickNode Stream started",
		zap.String("chain", s.chainName),
		zap.String("stream_id", s.streamID),
	)

	return nil
}

// connect establishes a WebSocket connection to QuickNode Streams.
func (s *QuickNodeStream) connect() error {
	url := fmt.Sprintf("wss://stream.quicknode.com/%s?token=%s", s.streamID, s.token)

	header := http.Header{}
	header.Set("Origin", "neuroarb")

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	conn, _, err := dialer.DialContext(s.ctx, url, header)
	if err != nil {
		return fmt.Errorf("websocket dial: %w", err)
	}

	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	s.connMu.Lock()
	s.conn = conn
	s.connMu.Unlock()

	s.statsMu.Lock()
	s.stats.Connected = true
	s.statsMu.Unlock()

	return nil
}

// readLoop reads messages from the WebSocket and dispatches them.
func (s *QuickNodeStream) readLoop() {
	defer s.handleDisconnect()

	// Start ping ticker (tracked in WaitGroup).
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.pingLoop()
	}()

	for {
		select {
		case <-s.ctx.Done():
			return
		default:
		}

		s.connMu.Lock()
		conn := s.conn
		s.connMu.Unlock()

		if conn == nil {
			return
		}

		_, message, err := conn.ReadMessage()
		if err != nil {
			if s.closed.Load() {
				return
			}
			logger.Warn("Stream read error",
				zap.String("chain", s.chainName),
				zap.Error(err),
			)
			s.statsMu.Lock()
			s.stats.Errors++
			s.stats.Connected = false
			s.statsMu.Unlock()

			s.reconnect()
			return
		}

		s.statsMu.Lock()
		s.stats.EventsReceived++
		s.statsMu.Unlock()

		s.processMessage(message)
	}
}

// processMessage parses and handles a single stream message.
func (s *QuickNodeStream) processMessage(data []byte) {
	var msg streamMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		logger.Debug("Failed to parse stream message",
			zap.String("chain", s.chainName),
			zap.Error(err),
		)
		return
	}

	// Parse the log data.
	var logResult streamLogResult
	if err := json.Unmarshal(msg.Params, &logResult); err != nil {
		return
	}

	if logResult.Result == nil {
		return
	}

	event := s.decodeLogData(logResult.Result)
	if event == nil {
		return
	}

	if err := s.handler.HandleStreamEvent(event); err != nil {
		logger.Warn("Failed to handle stream event",
			zap.String("chain", s.chainName),
			zap.Error(err),
		)
		s.statsMu.Lock()
		s.stats.Errors++
		s.statsMu.Unlock()
		return
	}

	s.statsMu.Lock()
	s.stats.EventsProcessed++
	s.stats.LastEvent = time.Now()
	s.statsMu.Unlock()
}

// decodeLogData converts raw stream log data to a StreamEvent.
func (s *QuickNodeStream) decodeLogData(log *streamLogData) *StreamEvent {
	if len(log.Topics) == 0 {
		return nil
	}

	topicHash := ethcommon.HexToHash(log.Topics[0])

	switch topicHash {
	case SyncEventSignature:
		dataBytes := ethcommon.FromHex(log.Data)
		if len(dataBytes) < 64 {
			return nil
		}
		reserve0 := new(big.Int).SetBytes(dataBytes[:32])
		reserve1 := new(big.Int).SetBytes(dataBytes[32:64])

		blockNum, err := hexutil.DecodeUint64(log.BlockNumber)
		if err != nil {
			logger.Warn("Failed to decode Sync event block number",
				zap.String("chain", s.chainName),
				zap.String("block_number", log.BlockNumber),
				zap.Error(err),
			)
			return nil
		}

		return &StreamEvent{
			Chain:     s.chainName,
			Pool:      ethcommon.HexToAddress(log.Address),
			Reserve0:  reserve0,
			Reserve1:  reserve1,
			BlockNum:  blockNum,
			TxHash:    ethcommon.HexToHash(log.TxHash),
			EventType: EventTypeSync,
			Timestamp: time.Now(),
		}

	case SwapV2EventSignature:
		blockNum, err := hexutil.DecodeUint64(log.BlockNumber)
		if err != nil {
			logger.Warn("Failed to decode Swap event block number",
				zap.String("chain", s.chainName),
				zap.String("block_number", log.BlockNumber),
				zap.Error(err),
			)
			return nil
		}
		return &StreamEvent{
			Chain:     s.chainName,
			Pool:      ethcommon.HexToAddress(log.Address),
			BlockNum:  blockNum,
			TxHash:    ethcommon.HexToHash(log.TxHash),
			EventType: EventTypeSwap,
			Timestamp: time.Now(),
		}

	case SwapV3EventSignature:
		// V3 Swap events: decode amount0/amount1 for reserve/price tracking
		dataBytes := ethcommon.FromHex(log.Data)
		if len(dataBytes) < 160 {
			return nil
		}
		blockNum, err := hexutil.DecodeUint64(log.BlockNumber)
		if err != nil {
			return nil
		}
		// Decode signed int256 amount0 and amount1
		amount0 := new(big.Int).SetBytes(dataBytes[:32])
		if dataBytes[0]&0x80 != 0 {
			amount0.Sub(amount0, new(big.Int).Lsh(big.NewInt(1), 256))
		}
		amount1 := new(big.Int).SetBytes(dataBytes[32:64])
		if dataBytes[32]&0x80 != 0 {
			amount1.Sub(amount1, new(big.Int).Lsh(big.NewInt(1), 256))
		}
		return &StreamEvent{
			Chain:     s.chainName,
			Pool:      ethcommon.HexToAddress(log.Address),
			Reserve0:  amount0,
			Reserve1:  amount1,
			BlockNum:  blockNum,
			TxHash:    ethcommon.HexToHash(log.TxHash),
			EventType: EventTypeSwap,
			Timestamp: time.Now(),
		}

	case SwapLBEventSignature:
		// TraderJoe LB Swap events: decode packed amountsIn/amountsOut
		dataBytes := ethcommon.FromHex(log.Data)
		if len(dataBytes) < 96 {
			return nil
		}
		blockNum, err := hexutil.DecodeUint64(log.BlockNumber)
		if err != nil {
			return nil
		}
		mask128 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
		amountsIn := new(big.Int).SetBytes(dataBytes[32:64])
		amountsOut := new(big.Int).SetBytes(dataBytes[64:96])
		amountXIn := new(big.Int).And(amountsIn, mask128)
		amountYIn := new(big.Int).Rsh(amountsIn, 128)
		amountXOut := new(big.Int).And(amountsOut, mask128)
		amountYOut := new(big.Int).Rsh(amountsOut, 128)
		netX := new(big.Int).Sub(amountXIn, amountXOut)
		netY := new(big.Int).Sub(amountYIn, amountYOut)
		return &StreamEvent{
			Chain:     s.chainName,
			Pool:      ethcommon.HexToAddress(log.Address),
			Reserve0:  netX,
			Reserve1:  netY,
			BlockNum:  blockNum,
			TxHash:    ethcommon.HexToHash(log.TxHash),
			EventType: EventTypeSwap,
			Timestamp: time.Now(),
		}

	default:
		return nil
	}
}

// pingLoop sends periodic pings to keep the connection alive.
func (s *QuickNodeStream) pingLoop() {
	ticker := time.NewTicker(wsPingPeriod)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.connMu.Lock()
			conn := s.conn
			s.connMu.Unlock()

			if conn == nil {
				return
			}

			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteWait)); err != nil {
				logger.Debug("Ping failed",
					zap.String("chain", s.chainName),
					zap.Error(err),
				)
				return
			}
		}
	}
}

// handleDisconnect is called when the connection is lost.
func (s *QuickNodeStream) handleDisconnect() {
	s.connMu.Lock()
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
	s.connMu.Unlock()

	s.statsMu.Lock()
	s.stats.Connected = false
	s.statsMu.Unlock()
}

// reconnect attempts to reconnect with exponential backoff.
func (s *QuickNodeStream) reconnect() {
	delay := s.reconnectInterval

	for attempt := 1; attempt <= s.maxReconnectAttempts; attempt++ {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(delay):
		}

		logger.Info("Attempting stream reconnect",
			zap.String("chain", s.chainName),
			zap.Int("attempt", attempt),
		)

		if err := s.connect(); err != nil {
			logger.Warn("Stream reconnect failed",
				zap.String("chain", s.chainName),
				zap.Int("attempt", attempt),
				zap.Error(err),
			)
			delay *= 2
			if delay > 60*time.Second {
				delay = 60 * time.Second
			}
			continue
		}

		// Reconnected successfully, restart read loop (tracked in WaitGroup).
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.readLoop()
		}()
		return
	}

	logger.Error("Stream reconnection exhausted",
		zap.String("chain", s.chainName),
		zap.Int("max_attempts", s.maxReconnectAttempts),
	)
}

// GetStats returns current stream statistics.
func (s *QuickNodeStream) GetStats() StreamStats {
	s.statsMu.RLock()
	defer s.statsMu.RUnlock()

	stats := s.stats
	stats.Uptime = time.Since(s.startTime)
	return stats
}

// Stop gracefully closes the stream connection.
func (s *QuickNodeStream) Stop() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	s.cancel()

	s.connMu.Lock()
	if s.conn != nil {
		s.conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(wsWriteWait),
		)
		s.conn.Close()
		s.conn = nil
	}
	s.connMu.Unlock()

	// Wait for all goroutines (readLoop, pingLoop) to finish
	s.wg.Wait()

	logger.Info("QuickNode Stream stopped",
		zap.String("chain", s.chainName),
	)
}
