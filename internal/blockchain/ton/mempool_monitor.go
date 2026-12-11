package ton

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xssnick/tonutils-go/tvm/cell"

	"neuroarb/pkg/logger"
)

// MEMPOOL MONITOR - Pre-confirmation transaction detection
// Monitors TON mempool to detect swap transactions BEFORE they're confirmed
// This gives us ~2-3 seconds head start for arbitrage detection

const (
	MempoolWSURL      = "wss://tonapi.io/v2/websocket"
	MempoolBufferSize = 5000 // Reduced from 50000 to lower RAM
)

// MempoolTx represents a pending transaction from mempool
type MempoolTx struct {
	Hash        string `json:"hash"`
	Source      string `json:"source"`      // Sender address
	Destination string `json:"destination"` // Pool address
	Opcode      string `json:"opcode"`
	Value       string `json:"value"`
	Timestamp   time.Time
}

// MempoolMonitor watches mempool for pending swap transactions
type MempoolMonitor struct {
	conn   *websocket.Conn
	apiKey string

	// Pool addresses to watch (for filtering)
	pools   map[string]bool
	poolsMu sync.RWMutex

	// Output channel for pending transactions
	pending chan *MempoolTx

	// Stats
	txReceived atomic.Uint64
	txMatched  atomic.Uint64
	reconnects atomic.Uint64
	lastTx     atomic.Value
	connected  atomic.Bool

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewMempoolMonitor creates a new mempool monitor
func NewMempoolMonitor(apiKey string) *MempoolMonitor {
	return &MempoolMonitor{
		apiKey:  apiKey,
		pools:   make(map[string]bool),
		pending: make(chan *MempoolTx, MempoolBufferSize),
	}
}

// RegisterPool adds a pool address to watch
func (m *MempoolMonitor) RegisterPool(addr string) {
	m.poolsMu.Lock()
	m.pools[addr] = true
	m.poolsMu.Unlock()
}

// RegisterPools adds multiple pool addresses
func (m *MempoolMonitor) RegisterPools(addrs []string) {
	m.poolsMu.Lock()
	for _, addr := range addrs {
		m.pools[addr] = true
	}
	m.poolsMu.Unlock()

	logger.Info("MempoolMonitor: Pools registered",
		logger.Int("count", len(addrs)),
		logger.Int("total", len(m.pools)),
	)
}

// Start begins mempool monitoring
func (m *MempoolMonitor) Start(ctx context.Context) error {
	m.ctx, m.cancel = context.WithCancel(ctx)

	m.wg.Add(1)
	go m.runLoop()

	logger.Info("MempoolMonitor started")
	return nil
}

func (m *MempoolMonitor) runLoop() {
	defer m.wg.Done()

	for {
		select {
		case <-m.ctx.Done():
			return
		default:
		}

		if err := m.connect(); err != nil {
			m.reconnects.Add(1)
			logger.Debug("Mempool connection failed",
				logger.Err(err),
			)
			time.Sleep(2 * time.Second)
			continue
		}

		m.readLoop()
		m.connected.Store(false)
		m.reconnects.Add(1)
		time.Sleep(time.Second)
	}
}

func (m *MempoolMonitor) connect() error {
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	headers := make(map[string][]string)
	if m.apiKey != "" {
		headers["Authorization"] = []string{"Bearer " + m.apiKey}
	}

	conn, _, err := dialer.DialContext(m.ctx, MempoolWSURL, headers)
	if err != nil {
		return err
	}

	m.conn = conn
	m.connected.Store(true)

	// Subscribe to mempool
	msg := map[string]interface{}{
		"id":      1,
		"jsonrpc": "2.0",
		"method":  "subscribe_mempool",
		"params":  []interface{}{},
	}

	if err := conn.WriteJSON(msg); err != nil {
		conn.Close()
		return err
	}

	logger.Debug("Mempool connection established")
	return nil
}

func (m *MempoolMonitor) readLoop() {
	for {
		select {
		case <-m.ctx.Done():
			return
		default:
		}

		_, message, err := m.conn.ReadMessage()
		if err != nil {
			return
		}

		m.txReceived.Add(1)
		m.processMessage(message)
	}
}

func (m *MempoolMonitor) processMessage(data []byte) {
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Boc string `json:"boc"` // Serialized BOC message
		} `json:"params"`
	}

	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}

	if msg.Method != "mempool_message" {
		return
	}

	if msg.Params.Boc == "" {
		return
	}

	// Parse BOC to extract destination and opcode using TVM cell deserialization
	bocBytes, err := base64.StdEncoding.DecodeString(msg.Params.Boc)
	if err != nil {
		return
	}

	parsedCell, err := cell.FromBOC(bocBytes)
	if err != nil {
		return
	}

	// Parse the external message to extract destination
	slice := parsedCell.BeginParse()

	// Skip message flags (4 bits for ext_in_msg_info)
	_, err = slice.LoadUInt(4)
	if err != nil {
		return
	}

	// recover from MustLoadAddr panics on malformed data
	var destStr string
	func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Debug("Failed to parse mempool message address",
					logger.String("panic", fmt.Sprintf("%v", r)),
				)
			}
		}()
		// Load source address (addr_none for external messages)
		_ = slice.MustLoadAddr() // src - usually addr_none
		// Load destination address
		destAddr := slice.MustLoadAddr()
		if destAddr != nil {
			destStr = destAddr.String()
		}
	}()
	if destStr == "" {
		return
	}

	tx := &MempoolTx{
		Destination: destStr,
		Timestamp:   time.Now(),
	}

	m.lastTx.Store(time.Now())

	// Check if destination is one of our pools
	m.poolsMu.RLock()
	isPool := m.pools[tx.Destination]
	m.poolsMu.RUnlock()

	if isPool {
		m.txMatched.Add(1)
		select {
		case m.pending <- tx:
		default:
		}
	}
}

// GetPending returns channel for pending transactions
func (m *MempoolMonitor) GetPending() <-chan *MempoolTx {
	return m.pending
}

// GetStats returns monitor statistics
func (m *MempoolMonitor) GetStats() map[string]interface{} {
	lastTx, _ := m.lastTx.Load().(time.Time)

	m.poolsMu.RLock()
	poolCount := len(m.pools)
	m.poolsMu.RUnlock()

	return map[string]interface{}{
		"connected":   m.connected.Load(),
		"pools":       poolCount,
		"tx_received": m.txReceived.Load(),
		"tx_matched":  m.txMatched.Load(),
		"reconnects":  m.reconnects.Load(),
		"last_tx":     lastTx,
		"queue_size":  len(m.pending),
	}
}

// Stop stops the monitor
func (m *MempoolMonitor) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	if m.conn != nil {
		m.conn.Close()
	}
	m.wg.Wait()
	close(m.pending)

	logger.Info("MempoolMonitor stopped",
		logger.Uint64("tx_received", m.txReceived.Load()),
		logger.Uint64("tx_matched", m.txMatched.Load()),
	)
}
