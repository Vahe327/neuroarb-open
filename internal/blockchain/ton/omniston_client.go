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

	"neuroarb/pkg/logger"
)

// Omniston WebSocket endpoints and settings
const (
	OmnistonWSEndpoint     = "wss://omni-ws.ston.fi"
	OmnistonAPIVersion     = "v1beta7"
	OmnistonReconnectDelay = 2 * time.Second
	QuoteTimeout           = 10 * time.Second
	QuoteBufferSize        = 10000
)

// Omniston settlement methods
const (
	SettlementMethodSwap = 0
)

// OmnistonClient handles real-time quotes from Omniston aggregator
// Supports STON.fi v1, v2, DeDust, and other TON DEXes
type OmnistonClient struct {
	conn   *websocket.Conn
	connMu sync.Mutex

	// Request tracking
	requestID atomic.Uint64
	pending   map[uint64]chan *QuoteResponse
	pendingMu sync.RWMutex

	// Active RFQ subscriptions
	rfqSubs   map[string]*RFQSubscription // rfqId -> subscription
	rfqSubsMu sync.RWMutex

	// Quote cache for fast lookup
	quoteCache   map[string]*CachedQuote // "token0_token1" -> best quote
	quoteCacheMu sync.RWMutex

	// Output channel for quote updates
	quotes chan *QuoteUpdate

	// Stats
	quotesReceived atomic.Uint64
	quotesValid    atomic.Uint64
	errors         atomic.Uint64
	lastQuoteTime  atomic.Value

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// RFQSubscription tracks an active request-for-quote subscription
type RFQSubscription struct {
	RfqID      string
	BidAsset   string
	AskAsset   string
	Amount     string
	CreatedAt  time.Time
	LastQuote  *Quote
	QuoteCount int
}

// QuoteUpdate represents a price/gas update from Omniston
type QuoteUpdate struct {
	BidAsset           string          // Source token
	AskAsset           string          // Target token
	BidUnits           decimal.Decimal // Amount in
	AskUnits           decimal.Decimal // Amount out
	Price              decimal.Decimal // askUnits/bidUnits
	GasBudget          decimal.Decimal // Gas allocation
	EstimatedGas       decimal.Decimal // Estimated gas consumption
	ResolverID         string          // Which DEX/resolver
	ResolverName       string          // Human readable name
	ProtocolFee        decimal.Decimal
	QuoteTimestamp     time.Time
	TradeStartDeadline time.Time
	RecommendedMinAsk  decimal.Decimal
	MaxSlippageBps     int
	Timestamp          time.Time
}

// CachedQuote stores the best quote for a token pair
type CachedQuote struct {
	Quote     *QuoteUpdate
	UpdatedAt time.Time
	TTL       time.Duration
}

// Quote represents Omniston quote structure
type Quote struct {
	QuoteID                 string       `json:"quote_id"`
	ResolverID              string       `json:"resolver_id"`
	ResolverName            string       `json:"resolver_name"`
	BidAssetAddress         Asset        `json:"bid_asset_address"`
	AskAssetAddress         Asset        `json:"ask_asset_address"`
	BidUnits                string       `json:"bid_units"`
	AskUnits                string       `json:"ask_units"`
	ReferrerFeeUnits        string       `json:"referrer_fee_units"`
	ProtocolFeeUnits        string       `json:"protocol_fee_units"`
	QuoteTimestamp          int64        `json:"quote_timestamp"`
	TradeStartDeadline      int64        `json:"trade_start_deadline"`
	GasBudget               string       `json:"gas_budget"`
	EstimatedGasConsumption string       `json:"estimated_gas_consumption"`
	Params                  *QuoteParams `json:"params"`
}

// QuoteParams contains swap parameters
type QuoteParams struct {
	Swap *OmnistonSwapParams `json:"swap"`
}

// OmnistonSwapParams contains swap-specific parameters
type OmnistonSwapParams struct {
	MinAskAmount            string  `json:"min_ask_amount"`
	RecommendedMinAskAmount string  `json:"recommended_min_ask_amount"`
	Routes                  []Route `json:"routes"`
}

// Route represents a swap route
type Route struct {
	GasBudget string `json:"gas_budget"`
}

// Asset represents Omniston asset address
type Asset struct {
	Blockchain uint32 `json:"blockchain"`
	Address    string `json:"address"`
}

// QuoteRequest represents a request for quote
type QuoteRequest struct {
	SettlementMethods []int             `json:"settlement_methods"`
	AskAssetAddress   Asset             `json:"ask_asset_address"`
	BidAssetAddress   Asset             `json:"bid_asset_address"`
	Amount            AmountSpec        `json:"amount"`
	SettlementParams  *SettlementParams `json:"settlement_params,omitempty"`
	ReferrerAddress   *Asset            `json:"referrer_address,omitempty"`
	ReferrerFeeBps    int               `json:"referrer_fee_bps,omitempty"`
}

// AmountSpec specifies amount for quote
type AmountSpec struct {
	BidUnits string `json:"bid_units,omitempty"`
	AskUnits string `json:"ask_units,omitempty"`
}

// SettlementParams contains settlement configuration
type SettlementParams struct {
	MaxPriceSlippageBps int   `json:"max_price_slippage_bps"`
	GaslessSettlement   int32 `json:"gasless_settlement"`
	MaxOutgoingMessages int   `json:"max_outgoing_messages"`
	FlexibleReferrerFee bool  `json:"flexible_referrer_fee"`
}

// JSONRPCRequest represents a JSON-RPC 2.0 request
type JSONRPCRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params"`
	ID      uint64      `json:"id"`
}

// JSONRPCResponse represents a JSON-RPC 2.0 response
type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
	ID      uint64          `json:"id"`
}

// RPCError represents JSON-RPC error
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// QuoteResponse represents quote subscription response
type QuoteResponse struct {
	Type  string `json:"type"` // "ack", "quoteUpdated", "noQuote", "unsubscribed"
	RfqID string `json:"rfq_id,omitempty"`
	Quote *Quote `json:"quote,omitempty"`
}

// NewOmnistonClient creates a new Omniston client
func NewOmnistonClient() *OmnistonClient {
	return &OmnistonClient{
		pending:    make(map[uint64]chan *QuoteResponse),
		rfqSubs:    make(map[string]*RFQSubscription),
		quoteCache: make(map[string]*CachedQuote),
		quotes:     make(chan *QuoteUpdate, QuoteBufferSize),
	}
}

// Start connects to Omniston WebSocket
func (c *OmnistonClient) Start(ctx context.Context) error {
	c.ctx, c.cancel = context.WithCancel(ctx)

	if err := c.connect(); err != nil {
		return fmt.Errorf("initial connect: %w", err)
	}

	c.wg.Add(1)
	go c.readLoop()

	c.wg.Add(1)
	go c.heartbeatLoop()

	logger.Info("Omniston client started",
		logger.String("endpoint", OmnistonWSEndpoint),
	)

	return nil
}

// connect establishes WebSocket connection
func (c *OmnistonClient) connect() error {
	c.connMu.Lock()
	defer c.connMu.Unlock()

	if c.conn != nil {
		c.conn.Close()
	}

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	conn, _, err := dialer.DialContext(c.ctx, OmnistonWSEndpoint, nil)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}

	c.conn = conn
	return nil
}

// readLoop reads messages from WebSocket
func (c *OmnistonClient) readLoop() {
	defer c.wg.Done()

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		c.connMu.Lock()
		conn := c.conn
		c.connMu.Unlock()

		if conn == nil {
			time.Sleep(OmnistonReconnectDelay)
			if err := c.connect(); err != nil {
				logger.Warn("Omniston reconnect failed", logger.Err(err))
			}
			continue
		}

		_, message, err := conn.ReadMessage()
		if err != nil {
			c.errors.Add(1)
			logger.Warn("Omniston read error", logger.Err(err))
			c.connMu.Lock()
			c.conn = nil
			c.connMu.Unlock()
			continue
		}

		c.handleMessage(message)
	}
}

// handleMessage processes incoming WebSocket messages
func (c *OmnistonClient) handleMessage(message []byte) {
	var resp JSONRPCResponse
	if err := json.Unmarshal(message, &resp); err != nil {
		logger.Debug("Failed to parse Omniston message", logger.Err(err))
		return
	}

	// Check for error
	if resp.Error != nil {
		c.errors.Add(1)
		logger.Warn("Omniston RPC error",
			logger.Int("code", resp.Error.Code),
			logger.String("message", resp.Error.Message),
		)
		return
	}

	// Check if this is a response to a pending request
	c.pendingMu.RLock()
	ch, exists := c.pending[resp.ID]
	c.pendingMu.RUnlock()

	if exists {
		var quoteResp QuoteResponse
		if err := json.Unmarshal(resp.Result, &quoteResp); err == nil {
			select {
			case ch <- &quoteResp:
			default:
			}
		}
		return
	}

	// Handle subscription updates
	c.handleSubscriptionUpdate(resp.Result)
}

// handleSubscriptionUpdate processes quote subscription updates
func (c *OmnistonClient) handleSubscriptionUpdate(result json.RawMessage) {
	var quoteResp QuoteResponse
	if err := json.Unmarshal(result, &quoteResp); err != nil {
		return
	}

	c.quotesReceived.Add(1)
	c.lastQuoteTime.Store(time.Now())

	switch quoteResp.Type {
	case "quoteUpdated":
		if quoteResp.Quote != nil {
			c.processQuote(quoteResp.RfqID, quoteResp.Quote)
		}
	case "noQuote":
		logger.Debug("Omniston: No quote available",
			logger.String("rfq_id", quoteResp.RfqID),
		)
	case "ack":
		logger.Debug("Omniston: RFQ acknowledged",
			logger.String("rfq_id", quoteResp.RfqID),
		)
	}
}

// processQuote converts Omniston quote to internal format
func (c *OmnistonClient) processQuote(rfqID string, quote *Quote) {
	c.quotesValid.Add(1)

	bidUnits, err := decimal.NewFromString(quote.BidUnits)
	if err != nil {
		logger.Warn("Failed to parse bidUnits in Omniston quote",
			logger.String("value", quote.BidUnits),
			logger.Err(err),
		)
		return
	}
	askUnits, err := decimal.NewFromString(quote.AskUnits)
	if err != nil {
		logger.Warn("Failed to parse askUnits in Omniston quote",
			logger.String("value", quote.AskUnits),
			logger.Err(err),
		)
		return
	}
	gasBudget, err := decimal.NewFromString(quote.GasBudget)
	if err != nil {
		logger.Debug("Failed to parse gasBudget in Omniston quote",
			logger.String("value", quote.GasBudget),
			logger.Err(err),
		)
	}
	estimatedGas, err := decimal.NewFromString(quote.EstimatedGasConsumption)
	if err != nil {
		logger.Debug("Failed to parse estimatedGas in Omniston quote",
			logger.String("value", quote.EstimatedGasConsumption),
			logger.Err(err),
		)
	}
	protocolFee, err := decimal.NewFromString(quote.ProtocolFeeUnits)
	if err != nil {
		logger.Debug("Failed to parse protocolFee in Omniston quote",
			logger.String("value", quote.ProtocolFeeUnits),
			logger.Err(err),
		)
	}

	var price decimal.Decimal
	if !bidUnits.IsZero() {
		price = askUnits.Div(bidUnits)
	}

	var recommendedMinAsk decimal.Decimal
	if quote.Params != nil && quote.Params.Swap != nil {
		if rma, rmaErr := decimal.NewFromString(quote.Params.Swap.RecommendedMinAskAmount); rmaErr != nil {
			logger.Debug("Failed to parse recommendedMinAsk in Omniston quote",
				logger.String("value", quote.Params.Swap.RecommendedMinAskAmount),
				logger.Err(rmaErr),
			)
		} else {
			recommendedMinAsk = rma
		}
	}

	update := &QuoteUpdate{
		BidAsset:           quote.BidAssetAddress.Address,
		AskAsset:           quote.AskAssetAddress.Address,
		BidUnits:           bidUnits,
		AskUnits:           askUnits,
		Price:              price,
		GasBudget:          gasBudget,
		EstimatedGas:       estimatedGas,
		ResolverID:         quote.ResolverID,
		ResolverName:       quote.ResolverName,
		ProtocolFee:        protocolFee,
		QuoteTimestamp:     time.Unix(quote.QuoteTimestamp, 0),
		TradeStartDeadline: time.Unix(quote.TradeStartDeadline, 0),
		RecommendedMinAsk:  recommendedMinAsk,
		Timestamp:          time.Now(),
	}

	// Update RFQ subscription
	c.rfqSubsMu.Lock()
	if sub, exists := c.rfqSubs[rfqID]; exists {
		sub.LastQuote = quote
		sub.QuoteCount++
	}
	c.rfqSubsMu.Unlock()

	// Update cache
	cacheKey := fmt.Sprintf("%s_%s", quote.BidAssetAddress.Address, quote.AskAssetAddress.Address)
	c.quoteCacheMu.Lock()
	c.quoteCache[cacheKey] = &CachedQuote{
		Quote:     update,
		UpdatedAt: time.Now(),
		TTL:       30 * time.Second,
	}
	c.quoteCacheMu.Unlock()

	// Send to channel
	select {
	case c.quotes <- update:
	default:
		// Drop oldest if full
		select {
		case <-c.quotes:
			select {
			case c.quotes <- update:
			default:
			}
		default:
		}
	}

	logger.Debug("Omniston quote received",
		logger.String("resolver", quote.ResolverName),
		logger.String("bid_asset", quote.BidAssetAddress.Address[:20]+"..."),
		logger.String("ask_asset", quote.AskAssetAddress.Address[:20]+"..."),
		logger.String("price", price.String()),
		logger.String("gas", estimatedGas.String()),
	)
}

// RequestQuote requests a quote for a token pair
func (c *OmnistonClient) RequestQuote(ctx context.Context, bidAsset, askAsset string, amount *big.Int) (*QuoteUpdate, error) {
	req := &QuoteRequest{
		SettlementMethods: []int{SettlementMethodSwap},
		BidAssetAddress: Asset{
			Blockchain: 607,
			Address:    bidAsset,
		},
		AskAssetAddress: Asset{
			Blockchain: 607,
			Address:    askAsset,
		},
		Amount: AmountSpec{
			BidUnits: amount.String(),
		},
		SettlementParams: &SettlementParams{
			MaxPriceSlippageBps: 100, // 1%
			GaslessSettlement:   1,
			MaxOutgoingMessages: 4,
			FlexibleReferrerFee: true,
		},
	}

	id := c.requestID.Add(1)
	rpcReq := &JSONRPCRequest{
		JSONRPC: "2.0",
		Method:  OmnistonAPIVersion + ".quote",
		Params:  req,
		ID:      id,
	}

	// Create response channel
	respChan := make(chan *QuoteResponse, 10)
	c.pendingMu.Lock()
	c.pending[id] = respChan
	c.pendingMu.Unlock()

	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}()

	// Send request
	c.connMu.Lock()
	if c.conn == nil {
		c.connMu.Unlock()
		return nil, fmt.Errorf("omniston websocket not connected")
	}
	err := c.conn.WriteJSON(rpcReq)
	c.connMu.Unlock()

	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}

	// Wait for response
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(QuoteTimeout):
		return nil, fmt.Errorf("quote timeout")
	case resp := <-respChan:
		if resp.Type == "quoteUpdated" && resp.Quote != nil {
			// Convert to QuoteUpdate (handle errors)
			bidUnits, bidErr := decimal.NewFromString(resp.Quote.BidUnits)
			if bidErr != nil {
				return nil, fmt.Errorf("parse bidUnits %q: %w", resp.Quote.BidUnits, bidErr)
			}
			askUnits, askErr := decimal.NewFromString(resp.Quote.AskUnits)
			if askErr != nil {
				return nil, fmt.Errorf("parse askUnits %q: %w", resp.Quote.AskUnits, askErr)
			}
			gasBudget, gasErr := decimal.NewFromString(resp.Quote.GasBudget)
			if gasErr != nil {
				logger.Debug("Failed to parse gasBudget in quote response",
					logger.String("value", resp.Quote.GasBudget),
					logger.Err(gasErr),
				)
			}
			estimatedGas, estErr := decimal.NewFromString(resp.Quote.EstimatedGasConsumption)
			if estErr != nil {
				logger.Debug("Failed to parse estimatedGas in quote response",
					logger.String("value", resp.Quote.EstimatedGasConsumption),
					logger.Err(estErr),
				)
			}

			var price decimal.Decimal
			if !bidUnits.IsZero() {
				price = askUnits.Div(bidUnits)
			}

			return &QuoteUpdate{
				BidAsset:     bidAsset,
				AskAsset:     askAsset,
				BidUnits:     bidUnits,
				AskUnits:     askUnits,
				Price:        price,
				GasBudget:    gasBudget,
				EstimatedGas: estimatedGas,
				ResolverID:   resp.Quote.ResolverID,
				ResolverName: resp.Quote.ResolverName,
				Timestamp:    time.Now(),
			}, nil
		}
		return nil, fmt.Errorf("no quote available")
	}
}

// SubscribeQuotes subscribes to continuous quote updates for a token pair
func (c *OmnistonClient) SubscribeQuotes(bidAsset, askAsset string, amount *big.Int) (string, error) {
	req := &QuoteRequest{
		SettlementMethods: []int{SettlementMethodSwap},
		BidAssetAddress: Asset{
			Blockchain: 607,
			Address:    bidAsset,
		},
		AskAssetAddress: Asset{
			Blockchain: 607,
			Address:    askAsset,
		},
		Amount: AmountSpec{
			BidUnits: amount.String(),
		},
		SettlementParams: &SettlementParams{
			MaxPriceSlippageBps: 100,
			GaslessSettlement:   1,
			MaxOutgoingMessages: 4,
			FlexibleReferrerFee: true,
		},
	}

	id := c.requestID.Add(1)
	rpcReq := &JSONRPCRequest{
		JSONRPC: "2.0",
		Method:  OmnistonAPIVersion + ".quote",
		Params:  req,
		ID:      id,
	}

	c.connMu.Lock()
	if c.conn == nil {
		c.connMu.Unlock()
		return "", fmt.Errorf("omniston websocket not connected")
	}
	err := c.conn.WriteJSON(rpcReq)
	c.connMu.Unlock()

	if err != nil {
		return "", fmt.Errorf("send subscribe: %w", err)
	}

	// Generate pseudo RFQ ID for tracking
	rfqID := fmt.Sprintf("rfq_%d", id)

	c.rfqSubsMu.Lock()
	c.rfqSubs[rfqID] = &RFQSubscription{
		RfqID:     rfqID,
		BidAsset:  bidAsset,
		AskAsset:  askAsset,
		Amount:    amount.String(),
		CreatedAt: time.Now(),
	}
	c.rfqSubsMu.Unlock()

	return rfqID, nil
}

// GetCachedQuote returns cached quote for token pair
func (c *OmnistonClient) GetCachedQuote(bidAsset, askAsset string) *QuoteUpdate {
	cacheKey := fmt.Sprintf("%s_%s", bidAsset, askAsset)

	c.quoteCacheMu.RLock()
	cached, exists := c.quoteCache[cacheKey]
	c.quoteCacheMu.RUnlock()

	if !exists {
		return nil
	}

	// Check TTL
	if time.Since(cached.UpdatedAt) > cached.TTL {
		return nil
	}

	return cached.Quote
}

// GetQuotes returns channel for quote updates
func (c *OmnistonClient) GetQuotes() <-chan *QuoteUpdate {
	return c.quotes
}

// heartbeatLoop sends periodic pings
func (c *OmnistonClient) heartbeatLoop() {
	defer c.wg.Done()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.connMu.Lock()
			if c.conn != nil {
				c.conn.WriteMessage(websocket.PingMessage, nil)
			}
			c.connMu.Unlock()
		}
	}
}

// GetStats returns client statistics
func (c *OmnistonClient) GetStats() map[string]interface{} {
	lastQuote, _ := c.lastQuoteTime.Load().(time.Time)

	c.rfqSubsMu.RLock()
	activeRFQs := len(c.rfqSubs)
	c.rfqSubsMu.RUnlock()

	c.quoteCacheMu.RLock()
	cacheSize := len(c.quoteCache)
	c.quoteCacheMu.RUnlock()

	return map[string]interface{}{
		"quotes_received": c.quotesReceived.Load(),
		"quotes_valid":    c.quotesValid.Load(),
		"errors":          c.errors.Load(),
		"active_rfqs":     activeRFQs,
		"cache_size":      cacheSize,
		"last_quote_time": lastQuote,
		"queue_size":      len(c.quotes),
	}
}

// Stop closes connection and stops client
func (c *OmnistonClient) Stop() {
	if c.cancel != nil {
		c.cancel()
	}

	c.connMu.Lock()
	if c.conn != nil {
		c.conn.Close()
	}
	c.connMu.Unlock()

	c.wg.Wait()
	close(c.quotes)

	logger.Info("Omniston client stopped",
		logger.Uint64("quotes_received", c.quotesReceived.Load()),
	)
}

// GetGasEstimate returns current gas estimate for a swap
func (c *OmnistonClient) GetGasEstimate(ctx context.Context, bidAsset, askAsset string, amount *big.Int) (decimal.Decimal, error) {
	quote, err := c.RequestQuote(ctx, bidAsset, askAsset, amount)
	if err != nil {
		return decimal.Zero, err
	}
	return quote.EstimatedGas, nil
}

// GetBestPrice returns best price from Omniston aggregator
func (c *OmnistonClient) GetBestPrice(ctx context.Context, bidAsset, askAsset string, amount *big.Int) (decimal.Decimal, string, error) {
	quote, err := c.RequestQuote(ctx, bidAsset, askAsset, amount)
	if err != nil {
		return decimal.Zero, "", err
	}
	return quote.Price, quote.ResolverName, nil
}

// Helper to convert address.Address to Omniston format
func AddressToOmniston(addr *address.Address) string {
	if addr == nil {
		return ""
	}
	return addr.String()
}
