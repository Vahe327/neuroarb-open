package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// PriceFeed caches native token prices (BNB, AVAX) from CryptoCompare.
type PriceFeed struct {
	mu     sync.RWMutex
	prices map[string]decimal.Decimal // "BNB" → price USD
	client *http.Client
}

func NewPriceFeed() *PriceFeed {
	return &PriceFeed{
		prices: make(map[string]decimal.Decimal),
		client: &http.Client{Timeout: 5 * time.Second},
	}
}

// StartLoop refreshes prices every interval. Blocks until ctx is cancelled.
func (pf *PriceFeed) StartLoop(ctx context.Context, interval time.Duration) {
	pf.refresh() // immediate first fetch
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pf.refresh()
		}
	}
}

func (pf *PriceFeed) refresh() {
	tokens := []string{"BNB", "AVAX"}
	for _, tok := range tokens {
		price, err := pf.fetchCryptoComparePrice(tok)
		if err != nil {
			logger.Warn("[KEEPER] price fetch failed",
				logger.String("token", tok),
				logger.Err(err),
			)
			continue
		}
		pf.mu.Lock()
		pf.prices[tok] = price
		pf.mu.Unlock()
	}
}

func (pf *PriceFeed) fetchCryptoComparePrice(symbol string) (decimal.Decimal, error) {
	url := fmt.Sprintf("https://min-api.cryptocompare.com/data/price?fsym=%s&tsyms=USD", symbol)
	resp, err := pf.client.Get(url)
	if err != nil {
		return decimal.Zero, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return decimal.Zero, err
	}
	var result map[string]float64
	if err := json.Unmarshal(body, &result); err != nil {
		return decimal.Zero, fmt.Errorf("parse response: %w", err)
	}
	usd, ok := result["USD"]
	if !ok || usd <= 0 {
		return decimal.Zero, fmt.Errorf("no USD price in response: %s", string(body))
	}
	return decimal.NewFromFloat(usd), nil
}

// Get returns cached price for token ("BNB" or "AVAX").
func (pf *PriceFeed) Get(token string) decimal.Decimal {
	pf.mu.RLock()
	defer pf.mu.RUnlock()
	if p, ok := pf.prices[token]; ok {
		return p
	}
	return decimal.Zero
}
