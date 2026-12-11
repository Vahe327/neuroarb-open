package executor

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gorilla/websocket"

	"neuroarb/pkg/logger"
)

//  FLASHBLOCKS CLIENT — Base L2 200ms Sub-Block Streaming
//
//  Connects to the raw Flashblocks WebSocket stream (Brotli + JSON).
//  Each full 2s block is divided into ~10 flashblocks (index 0–9).
//  The client parses transaction receipts and extracts Sync/Swap events
//  to update the reserve cache at 200ms granularity.
//
//  Protocol:
//    - WS messages: either JSON text or Brotli-compressed binary
//    - Flashblock index 0: full block header
//    - Flashblock index 1-9: differential (only new txs/receipts)
//    - Logs inside receipts contain Sync/Swap events from DEX pools

// FlashblocksClient connects to the raw Flashblocks WebSocket stream.
type FlashblocksClient struct {
	wsURL string

	// Callback for reserve updates from Flashblock logs
	onReserveUpdate func(poolAddr common.Address, reserve0, reserve1 *big.Int, blockNumber uint64)
	onV3SwapUpdate  func(poolAddr common.Address, sqrtPriceX96, liquidity *big.Int, tick int32, blockNumber uint64)

	// Callback for new flashblock (triggers opportunity scan)
	onFlashblock func(blockNumber uint64, flashIndex int)

	// Known Sync and Swap event signatures
	syncEventSig   common.Hash
	swapV3EventSig common.Hash

	// Write mutex to protect concurrent WebSocket writes (ping vs read goroutine).
	// gorilla/websocket allows concurrent reads but NOT concurrent writes.
	writeMu sync.Mutex

	// Stats
	totalFlashblocks  atomic.Uint64
	totalLogs         atomic.Uint64
	totalSyncEvents   atomic.Uint64
	totalSwapV3Events atomic.Uint64
	totalErrors       atomic.Uint64
	lastBlockNumber   atomic.Uint64
	lastFlashIndex    atomic.Int64

	// Channel to signal first successful message (resets backoff in connectLoop)
	backoffResetCh chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	running atomic.Bool
}

// Flashblock is a single 200ms sub-block from the raw stream.
type Flashblock struct {
	Diff     FlashblockDiff     `json:"diff"`
	Index    int                `json:"index"` // 0-9 within full 2s block
	Metadata FlashblockMetadata `json:"metadata"`
}

// FlashblockDiff contains the differential data for this sub-block.
type FlashblockDiff struct {
	BlockHash       string   `json:"block_hash"`
	GasUsed         string   `json:"gas_used"`
	LogsBloom       string   `json:"logs_bloom"`
	ReceiptsRoot    string   `json:"receipts_root"`
	StateRoot       string   `json:"state_root"`
	Transactions    []string `json:"transactions"`
	BlobGasUsed     string   `json:"blob_gas_used"`
	WithdrawalsRoot string   `json:"withdrawals_root"`
}

// FlashblockMetadata holds block-level metadata and receipts.
type FlashblockMetadata struct {
	BlockNumber        uint64                       `json:"block_number"`
	NewAccountBalances map[string]string            `json:"new_account_balances"`
	Receipts           map[string]FlashblockReceipt `json:"receipts"` // TxHash -> Receipt
}

// FlashblockReceipt wraps EIP-1559 or Legacy receipt.
type FlashblockReceipt struct {
	Eip1559 *FlashblockReceiptData `json:"eip1559,omitempty"`
	Legacy  *FlashblockReceiptData `json:"legacy,omitempty"`
}

// GetData returns the receipt data regardless of type.
func (r *FlashblockReceipt) GetData() *FlashblockReceiptData {
	if r.Eip1559 != nil {
		return r.Eip1559
	}
	return r.Legacy
}

// FlashblockReceiptData is the actual receipt content.
type FlashblockReceiptData struct {
	CumulativeGasUsed string          `json:"cumulative_gas_used"`
	Logs              []FlashblockLog `json:"logs"`
	Status            string          `json:"status"` // "0x1" = success
}

// FlashblockLog is a single log entry in a Flashblock receipt.
type FlashblockLog struct {
	Address string   `json:"address"`
	Data    string   `json:"data"`
	Topics  []string `json:"topics"`
}

// NewFlashblocksClient creates a new Flashblocks WebSocket client.
func NewFlashblocksClient(wsURL string) *FlashblocksClient {
	fc := &FlashblocksClient{
		wsURL: wsURL,
		// UniswapV2 Sync(uint112,uint112)
		syncEventSig: common.HexToHash("0x1c411e9a96e071241c2f21f7726b17ae89e3cab4c78be50e062b03a9fffbbad1"),
		// UniswapV3 Swap(address,address,int256,int256,uint160,uint128,int24)
		swapV3EventSig: common.HexToHash("0xc42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67"),
	}
	// Initialize lastFlashIndex to -1 so the first flashblock (index=0) is processed.
	// Default atomic.Int64 is 0, which would cause the M22 monotonicity check to skip index=0.
	fc.lastFlashIndex.Store(-1)
	return fc
}

// SetReserveUpdateCallback sets the callback for V2 Sync events.
func (fc *FlashblocksClient) SetReserveUpdateCallback(cb func(poolAddr common.Address, reserve0, reserve1 *big.Int, blockNumber uint64)) {
	fc.onReserveUpdate = cb
}

// SetV3SwapUpdateCallback sets the callback for V3 Swap events.
func (fc *FlashblocksClient) SetV3SwapUpdateCallback(cb func(poolAddr common.Address, sqrtPriceX96, liquidity *big.Int, tick int32, blockNumber uint64)) {
	fc.onV3SwapUpdate = cb
}

// SetFlashblockCallback sets the callback for new flashblock arrival.
func (fc *FlashblocksClient) SetFlashblockCallback(cb func(blockNumber uint64, flashIndex int)) {
	fc.onFlashblock = cb
}

// Start begins the Flashblocks WebSocket connection with auto-reconnect.
func (fc *FlashblocksClient) Start() {
	if fc.running.Load() {
		return
	}
	fc.ctx, fc.cancel = context.WithCancel(context.Background())
	fc.running.Store(true)

	fc.wg.Add(1)
	go fc.connectLoop()

	logger.Info("Flashblocks client started",
		logger.String("ws_url", fc.wsURL),
	)
}

// Stop gracefully shuts down the client.
func (fc *FlashblocksClient) Stop() {
	if !fc.running.Load() {
		return
	}
	fc.running.Store(false)
	fc.cancel()
	fc.wg.Wait()

	logger.Info("Flashblocks client stopped",
		logger.Uint64("total_flashblocks", fc.totalFlashblocks.Load()),
		logger.Uint64("total_sync_events", fc.totalSyncEvents.Load()),
		logger.Uint64("total_swap_v3_events", fc.totalSwapV3Events.Load()),
		logger.Uint64("total_errors", fc.totalErrors.Load()),
	)
}

// GetStats returns Flashblocks client statistics.
func (fc *FlashblocksClient) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"running":              fc.running.Load(),
		"total_flashblocks":    fc.totalFlashblocks.Load(),
		"total_logs":           fc.totalLogs.Load(),
		"total_sync_events":    fc.totalSyncEvents.Load(),
		"total_swap_v3_events": fc.totalSwapV3Events.Load(),
		"total_errors":         fc.totalErrors.Load(),
		"last_block_number":    fc.lastBlockNumber.Load(),
		"last_flash_index":     fc.lastFlashIndex.Load(),
	}
}

// connectLoop handles WebSocket connection and auto-reconnect.
func (fc *FlashblocksClient) connectLoop() {
	defer fc.wg.Done()

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for fc.running.Load() {
		// Create a channel that runConnection will close after first successful message.
		// This allows backoff reset even when connection eventually fails with error.
		fc.backoffResetCh = make(chan struct{})

		err := fc.runConnection()
		if !fc.running.Load() {
			return
		}
		if err != nil {
			fc.totalErrors.Add(1)
			// Check if we received at least one message before the error.
			// If yes, the connection was established and working — reset backoff.
			select {
			case <-fc.backoffResetCh:
				// Got at least one successful message before error — reset backoff
				backoff = time.Second
			default:
				// Never received a message — connection failed immediately, keep backoff
			}
			logger.Warn("Flashblocks connection error, reconnecting",
				logger.Err(err),
				logger.String("backoff", backoff.String()),
			)
		} else {
			// Clean disconnect — reset backoff
			backoff = time.Second
		}

		timer := time.NewTimer(backoff)
		select {
		case <-fc.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// runConnection establishes a single WS connection and reads messages.
func (fc *FlashblocksClient) runConnection() error {
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	conn, _, err := dialer.DialContext(fc.ctx, fc.wsURL, nil)
	if err != nil {
		return fmt.Errorf("dial flashblocks ws %s: %w", fc.wsURL, err)
	}
	defer conn.Close()

	// Set read limit high enough for flashblock messages
	conn.SetReadLimit(16 * 1024 * 1024) // 16 MB

	// Ping/pong: extend read deadline on every pong to keep connection alive
	conn.SetPongHandler(func(appData string) error {
		return conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	})

	// Start ping goroutine to keep WebSocket alive through proxies/load balancers.
	// Protect WriteControl with writeMu — gorilla/websocket does NOT allow
	// concurrent writes even though reads are safe for concurrency.
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-fc.ctx.Done():
				return
			case <-ticker.C:
				fc.writeMu.Lock()
				writeErr := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(2*time.Second))
				fc.writeMu.Unlock()
				if writeErr != nil {
					return
				}
			}
		}
	}()
	defer func() { <-pingDone }()

	logger.Info("Flashblocks WebSocket connected",
		logger.String("url", fc.wsURL),
	)

	// Track whether we signalled backoff reset (only once per connection)
	backoffResetSent := false

	for fc.running.Load() {
		// Set read deadline
		if err := conn.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
			return fmt.Errorf("set read deadline: %w", err)
		}

		messageType, data, err := conn.ReadMessage()
		if err != nil {
			if fc.running.Load() {
				return fmt.Errorf("read message: %w", err)
			}
			return nil
		}

		fb, parseErr := fc.parseMessage(messageType, data)
		if parseErr != nil {
			fc.totalErrors.Add(1)
			logger.Debug("Flashblocks parse error",
				logger.Err(parseErr),
			)
			continue
		}

		// Signal backoff reset after first successful message.
		// Even if connection later fails, the reconnect should use reset backoff.
		if !backoffResetSent {
			close(fc.backoffResetCh)
			backoffResetSent = true
		}

		fc.processFlashblock(fb)
	}

	return nil
}

// parseMessage handles both JSON text and Brotli binary messages.
func (fc *FlashblocksClient) parseMessage(messageType int, data []byte) (*Flashblock, error) {
	var raw []byte

	switch messageType {
	case websocket.BinaryMessage:
		// Brotli-compressed
		reader := brotli.NewReader(bytes.NewReader(data))
		decompressed, err := io.ReadAll(io.LimitReader(reader, 32*1024*1024))
		if err != nil {
			return nil, fmt.Errorf("brotli decompress: %w", err)
		}
		raw = decompressed
	case websocket.TextMessage:
		raw = data
	default:
		return nil, fmt.Errorf("unexpected message type: %d", messageType)
	}

	var fb Flashblock
	if err := json.Unmarshal(raw, &fb); err != nil {
		return nil, fmt.Errorf("unmarshal flashblock: %w", err)
	}

	return &fb, nil
}

// processFlashblock extracts Sync/Swap logs and triggers callbacks.
func (fc *FlashblocksClient) processFlashblock(fb *Flashblock) {
	// Block monotonicity check — skip flashblocks from older/already-processed blocks.
	// If same block: only process if flash index is strictly higher (no re-processing).
	// This prevents stale data from being injected if the stream replays messages.
	currentBlock := fc.lastBlockNumber.Load()
	currentFlash := fc.lastFlashIndex.Load()
	if fb.Metadata.BlockNumber < currentBlock {
		return // Old block — skip entirely
	}
	if fb.Metadata.BlockNumber == currentBlock && int64(fb.Index) <= currentFlash {
		return // Same block but already-processed or equal flash index — skip
	}

	fc.totalFlashblocks.Add(1)
	fc.lastBlockNumber.Store(fb.Metadata.BlockNumber)
	fc.lastFlashIndex.Store(int64(fb.Index))

	// Process all receipts for DEX events
	for _, receipt := range fb.Metadata.Receipts {
		data := receipt.GetData()
		if data == nil {
			continue
		}

		// Only process successful transactions
		if data.Status != "0x1" {
			continue
		}

		for _, log := range data.Logs {
			fc.totalLogs.Add(1)
			fc.processLog(log, fb.Metadata.BlockNumber)
		}
	}

	// Notify about new flashblock (triggers opportunity scan)
	if fc.onFlashblock != nil {
		fc.onFlashblock(fb.Metadata.BlockNumber, fb.Index)
	}
}

// processLog checks if a log is a Sync or Swap event and fires callbacks.
func (fc *FlashblocksClient) processLog(log FlashblockLog, blockNumber uint64) {
	if len(log.Topics) == 0 {
		return
	}

	topicHash := common.HexToHash(log.Topics[0])
	poolAddr := common.HexToAddress(log.Address)

	switch topicHash {
	case fc.syncEventSig:
		fc.handleSyncEvent(poolAddr, log.Data, blockNumber)
	case fc.swapV3EventSig:
		fc.handleSwapV3Event(poolAddr, log.Data, blockNumber)
	}
}

// handleSyncEvent parses UniswapV2 Sync(uint112 reserve0, uint112 reserve1).
func (fc *FlashblocksClient) handleSyncEvent(poolAddr common.Address, dataHex string, blockNumber uint64) {
	data, err := hexToBytes(dataHex)
	if err != nil || len(data) < 64 {
		return
	}

	reserve0 := new(big.Int).SetBytes(data[:32])
	reserve1 := new(big.Int).SetBytes(data[32:64])

	fc.totalSyncEvents.Add(1)

	if fc.onReserveUpdate != nil {
		fc.onReserveUpdate(poolAddr, reserve0, reserve1, blockNumber)
	}
}

// handleSwapV3Event parses UniswapV3 Swap event (extracts sqrtPriceX96, liquidity, tick).
func (fc *FlashblocksClient) handleSwapV3Event(poolAddr common.Address, dataHex string, blockNumber uint64) {
	data, err := hexToBytes(dataHex)
	if err != nil || len(data) < 160 {
		return
	}

	// Data layout: amount0(32) | amount1(32) | sqrtPriceX96(32) | liquidity(32) | tick(32)
	sqrtPriceX96 := new(big.Int).SetBytes(data[64:96])
	liquidity := new(big.Int).SetBytes(data[96:128])
	// tick is int24 (stored as int256 in ABI, two's complement for negatives)
	tickBytes := data[128:160]
	tickBig := new(big.Int).SetBytes(tickBytes)
	if tickBytes[0]&0x80 != 0 {
		// Negative value: two's complement — subtract 2^256
		max256 := new(big.Int).Lsh(big.NewInt(1), 256)
		tickBig.Sub(tickBig, max256)
	}
	// Validate tick is in int24 range (-887272 to 887272) before narrowing to int32.
	// Out-of-range ticks indicate corrupted event data — skip silently.
	tickInt64 := tickBig.Int64()
	if tickInt64 < -887272 || tickInt64 > 887272 {
		return
	}
	tick := int32(tickInt64)

	fc.totalSwapV3Events.Add(1)

	if fc.onV3SwapUpdate != nil {
		fc.onV3SwapUpdate(poolAddr, sqrtPriceX96, liquidity, tick, blockNumber)
	}
}

// hexToBytes converts "0x..." hex string to bytes.
func hexToBytes(s string) ([]byte, error) {
	s = strings.TrimPrefix(s, "0x")
	if len(s)%2 != 0 {
		s = "0" + s
	}
	return hex.DecodeString(s)
}

// SendRawTransactionSync sends a signed transaction and waits for preconfirmation.
// This uses the Base-specific eth_sendRawTransactionSync RPC method.
// Returns the receipt immediately (~200ms) instead of requiring polling.
type FlashblocksTxReceipt struct {
	BlockHash   string `json:"blockHash"`
	BlockNumber string `json:"blockNumber"`
	Status      string `json:"status"` // "0x1" = success
	GasUsed     string `json:"gasUsed"`
	TxHash      string `json:"transactionHash"`
}
