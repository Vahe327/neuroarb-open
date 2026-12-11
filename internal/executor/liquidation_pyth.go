package executor

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// Pyth Hermes SSE Client — Real-time off-chain price feed for early detection

// PythPrice holds a parsed Pyth price for a token.
type PythPrice struct {
	Price     decimal.Decimal // USD price (human-readable)
	Conf      decimal.Decimal // Confidence interval
	Expo      int32           // Exponent
	Timestamp time.Time       // Publish time
}

// PythFeedMapping maps a Pyth feed ID to an on-chain token address.
type PythFeedMapping struct {
	FeedID string         // Pyth hex feed ID (without 0x)
	Token  common.Address // On-chain token address
	Symbol string         // Human-readable symbol
}

// PythHermesClient subscribes to Pyth Hermes SSE and maintains latest prices.
type PythHermesClient struct {
	mu         sync.RWMutex
	prices     map[common.Address]PythPrice // token → latest Pyth price
	updateData []byte                       // latest raw binary update data (VAA)
	updateMu   sync.RWMutex

	feedToToken map[string]common.Address // feedID → token
	tokenToFeed map[common.Address]string // token → feedID
	feedIDs     []string                  // all feed IDs to subscribe

	hermesURL string
	onUpdate  func(token common.Address, price PythPrice) // callback on price change

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewPythHermesClient creates a new Pyth Hermes SSE client.
func NewPythHermesClient(hermesURL string, mappings []PythFeedMapping) *PythHermesClient {
	c := &PythHermesClient{
		prices:      make(map[common.Address]PythPrice),
		feedToToken: make(map[string]common.Address),
		tokenToFeed: make(map[common.Address]string),
		hermesURL:   hermesURL,
	}

	for _, m := range mappings {
		feedID := strings.TrimPrefix(m.FeedID, "0x")
		c.feedToToken[feedID] = m.Token
		c.tokenToFeed[m.Token] = feedID
		c.feedIDs = append(c.feedIDs, feedID)
	}

	return c
}

// Start begins the SSE subscription loop. Blocks until ctx is done.
func (c *PythHermesClient) Start(ctx context.Context) {
	subCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.subscribeLoop(subCtx)
	}()
}

// Stop gracefully shuts down the SSE client.
func (c *PythHermesClient) Stop() {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
}

// GetPrice returns the latest Pyth price for a token.
func (c *PythHermesClient) GetPrice(token common.Address) (PythPrice, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.prices[token]
	return p, ok
}

// GetAllPrices returns a snapshot of all current Pyth prices.
func (c *PythHermesClient) GetAllPrices() map[common.Address]PythPrice {
	c.mu.RLock()
	defer c.mu.RUnlock()
	snapshot := make(map[common.Address]PythPrice, len(c.prices))
	for k, v := range c.prices {
		snapshot[k] = v
	}
	return snapshot
}

// GetLatestUpdateData returns the latest raw Pyth VAA data for bundling into TX.
func (c *PythHermesClient) GetLatestUpdateData() []byte {
	c.updateMu.RLock()
	defer c.updateMu.RUnlock()
	if c.updateData == nil {
		return nil
	}
	cp := make([]byte, len(c.updateData))
	copy(cp, c.updateData)
	return cp
}

// SetOnUpdate sets a callback that fires when any price changes.
func (c *PythHermesClient) SetOnUpdate(fn func(token common.Address, price PythPrice)) {
	c.onUpdate = fn
}

// subscribeLoop reconnects to Hermes SSE with exponential backoff.
func (c *PythHermesClient) subscribeLoop(ctx context.Context) {
	backoff := 2 * time.Second
	maxBackoff := 60 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		err := c.connectAndRead(ctx)
		if err != nil && ctx.Err() == nil {
			logger.Warn("[PYTH] Hermes SSE disconnected, reconnecting",
				logger.String("backoff", backoff.String()),
				logger.Err(err))
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			if backoff < maxBackoff {
				backoff = backoff * 2
			}
		}
	}
}

// connectAndRead connects to Hermes SSE and reads price updates.
func (c *PythHermesClient) connectAndRead(ctx context.Context) error {
	if len(c.feedIDs) == 0 {
		return fmt.Errorf("no feed IDs configured")
	}

	// Build SSE URL: /v2/updates/price/stream?ids[]=feed1&ids[]=feed2&...
	base := strings.TrimRight(c.hermesURL, "/")
	rawQuery := "parsed=true&allow_unordered=true&benchmarks_only=false"
	for _, id := range c.feedIDs {
		rawQuery += "&ids[]=" + id
	}
	fullURL := base + "/v2/updates/price/stream?" + rawQuery

	req, err := http.NewRequestWithContext(ctx, "GET", fullURL, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	// Force raw URL to prevent Go from escaping [] in query params
	req.URL.RawQuery = rawQuery
	req.Header.Set("Accept", "text/event-stream")

	logger.Info("[PYTH] Connecting to Hermes SSE",
		logger.String("url", req.URL.String()))

	// Force HTTP/1.1 — HTTP/2 causes "stream error: INTERNAL_ERROR" on Hermes SSE
	transport := &http.Transport{
		TLSNextProto:       make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		TLSClientConfig:    &tls.Config{},
		DialContext:        (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		IdleConnTimeout:    0,
		DisableCompression: true,
	}
	client := &http.Client{Timeout: 0, Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		body := make([]byte, 512)
		n, _ := resp.Body.Read(body)
		return fmt.Errorf("HTTP %d body=%s url=%s", resp.StatusCode, string(body[:n]), req.URL.String())
	}

	logger.Info("[PYTH] Hermes SSE connected",
		logger.String("url", c.hermesURL),
		logger.Int("feeds", len(c.feedIDs)))

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 256*1024), 256*1024) // 256KB buffer for large VAA payloads

	var dataLines []string
	for scanner.Scan() {
		line := scanner.Text()

		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimPrefix(line, "data:"))
			continue
		}

		// Empty line = end of SSE event
		if line == "" && len(dataLines) > 0 {
			fullData := strings.Join(dataLines, "")
			dataLines = nil
			c.parseSSEEvent(fullData)
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read: %w", err)
	}
	return fmt.Errorf("stream ended")
}

// hermesSSEEvent represents a parsed Hermes SSE price update.
type hermesSSEEvent struct {
	Binary struct {
		Data []string `json:"data"` // hex-encoded VAA update data
	} `json:"binary"`
	Parsed []struct {
		ID    string `json:"id"` // feed ID (hex, no 0x prefix)
		Price struct {
			Price       string `json:"price"`
			Conf        string `json:"conf"`
			Expo        int32  `json:"expo"`
			PublishTime int64  `json:"publish_time"`
		} `json:"price"`
		EMAPrice struct {
			Price string `json:"price"`
		} `json:"ema_price"`
	} `json:"parsed"`
}

// parseSSEEvent parses a Hermes SSE JSON event and updates prices.
func (c *PythHermesClient) parseSSEEvent(data string) {
	var evt hermesSSEEvent
	if err := json.Unmarshal([]byte(data), &evt); err != nil {
		return // Skip malformed events
	}

	// Store raw binary update data for TX bundling
	if len(evt.Binary.Data) > 0 {
		// Decode first binary data element (contains all feed updates)
		rawHex := strings.TrimPrefix(evt.Binary.Data[0], "0x")
		if decoded, err := hex.DecodeString(rawHex); err == nil {
			c.updateMu.Lock()
			c.updateData = decoded
			c.updateMu.Unlock()
		}
	}

	// Parse individual price updates
	for _, parsed := range evt.Parsed {
		feedID := strings.TrimPrefix(parsed.ID, "0x")
		token, ok := c.feedToToken[feedID]
		if !ok {
			continue
		}

		priceInt, ok := new(big.Int).SetString(parsed.Price.Price, 10)
		if !ok {
			continue
		}
		confInt, _ := new(big.Int).SetString(parsed.Price.Conf, 10)
		if confInt == nil {
			confInt = big.NewInt(0)
		}

		pythPrice := PythPrice{
			Price:     decimal.NewFromBigInt(priceInt, parsed.Price.Expo),
			Conf:      decimal.NewFromBigInt(confInt, parsed.Price.Expo),
			Expo:      parsed.Price.Expo,
			Timestamp: time.Unix(parsed.Price.PublishTime, 0),
		}

		c.mu.Lock()
		c.prices[token] = pythPrice
		c.mu.Unlock()

		if c.onUpdate != nil {
			c.onUpdate(token, pythPrice)
		}
	}
}

// Shadow HF Calculator — Off-chain health factor using Pyth prices

// ShadowHFResult holds the result of an off-chain HF computation.
type ShadowHFResult struct {
	Borrower     common.Address
	PythHF       decimal.Decimal // HF computed with Pyth prices
	OnChainHF    decimal.Decimal // Last known on-chain HF
	IsNewlyUnder bool            // true if Pyth HF < 1.0 but on-chain HF >= 1.0
}

// ComputeShadowHF computes health factor using Pyth off-chain prices
// for a borrower whose reserve balances are cached in the AaveV3Monitor.
// Returns decimal.Zero if computation fails (missing prices/balances).
func ComputeShadowHF(
	monitor *AaveV3Monitor,
	borrower common.Address,
	pythPrices map[common.Address]PythPrice,
) decimal.Decimal {
	if monitor == nil || len(pythPrices) == 0 {
		return decimal.Zero
	}

	reserves := monitor.GetReserves()
	if len(reserves) == 0 {
		return decimal.Zero
	}

	// We need per-borrower balances — these are fetched by FindLiquidationOpportunity
	// via multicall. For shadow HF we use the monitor's oracle prices as denominator
	// and apply Pyth price delta.
	//
	// Formula: HF = sum(coll_i * pythPrice_i * liqThreshold_i / 10000) / sum(debt_j * pythPrice_j)
	//
	// Since we don't cache per-borrower balances globally (too expensive),
	// we use a simplified approach: ratio of Pyth price to on-chain oracle price.
	// If Pyth price of collateral dropped X% vs oracle, HF drops by ~X%.
	//
	// shadowHF ≈ onChainHF * (pythCollPrice / oracleCollPrice)

	// For now, return Zero — the full implementation requires per-borrower balance cache
	// which will be built incrementally as borrowers are scanned.
	return decimal.Zero
}

// Pyth Feed Registry — Known Pyth feed IDs for Sonic Aave V3 reserves

// SonicPythFeeds returns Pyth feed mappings for ALL Sonic Aave V3 reserves.
// 100% coverage: WETH, USDC, wS, stS — all 4 reserves on Sonic Aave V3.
// Feed IDs verified against Pyth Hermes /v2/price_feeds endpoint 2026-03-23.
func SonicPythFeeds() []PythFeedMapping {
	return []PythFeedMapping{
		{
			FeedID: "ff61491a931112ddf1bd8147cd1b641375f79f5825126d665480874634fd0ace",
			Token:  common.HexToAddress("0x50c42dEAcD8Fc9773493ED674b675bE577f2634b"), // WETH
			Symbol: "ETH/USD",
		},
		{
			FeedID: "eaa020c61cc479712813461ce153894a96a6c00b21ed0cfc2798d1f9a9e9c94a",
			Token:  common.HexToAddress("0x29219dd400f2Bf60E5a23D13Be72B486D4038894"), // USDC
			Symbol: "USDC/USD",
		},
		{
			FeedID: "f490b178d0c85683b7a0f2388b40af2e6f7c90cbe0f96b31f315f08d0e5a2d6d",
			Token:  common.HexToAddress("0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38"), // wS (Wrapped Sonic)
			Symbol: "S/USD",
		},
		{
			FeedID: "19f463beb47cb398cf2e2c8037f1d0073583cf18209c91a636f051d755ce0662",
			Token:  common.HexToAddress("0xE5DA20F15420aD15DE0fa650600aFc998bbE3955"), // stS (Beets Staked Sonic)
			Symbol: "STS/USD",
		},
	}
}
