package state

import (
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

// Price represents a price entry
type Price struct {
	Value     decimal.Decimal `json:"value"`
	Timestamp time.Time       `json:"timestamp"`
	Source    string          `json:"source"`
	DEX       string          `json:"dex"`
}

// priceKey builds a composite key: "chain\x00pair\x00dex"
func priceKey(chain, pair, dex string) string {
	return chain + "\x00" + pair + "\x00" + dex
}

// pairKey builds a key for pair-level lookups: "chain\x00pair"
func pairKey(chain, pair string) string {
	return chain + "\x00" + pair
}

// splitPriceKey splits a composite key back into chain, pair, dex
func splitPriceKey(key string) (chain, pair, dex string) {
	parts := strings.SplitN(key, "\x00", 3)
	if len(parts) == 3 {
		return parts[0], parts[1], parts[2]
	}
	return "", "", ""
}

const numShards = 32

// priceShard is a single shard of the price map
type priceShard struct {
	mu     sync.RWMutex
	prices map[string]*Price // composite key -> Price
}

// PriceState manages price data using sharded map for GC-friendly memory
type PriceState struct {
	shards  [numShards]*priceShard
	count   int64
	countMu sync.Mutex
}

// NewPriceState creates a new price state
func NewPriceState() *PriceState {
	ps := &PriceState{}
	for i := range ps.shards {
		ps.shards[i] = &priceShard{
			prices: make(map[string]*Price, 1024),
		}
	}
	return ps
}

// getShard returns the shard for a given key using FNV-1a hash
func (ps *PriceState) getShard(key string) *priceShard {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return ps.shards[h%numShards]
}

// Set sets a price
func (ps *PriceState) Set(chain, pair, dex string, price *Price) {
	key := priceKey(chain, pair, dex)
	shard := ps.getShard(key)

	shard.mu.Lock()
	_, exists := shard.prices[key]
	shard.prices[key] = price
	shard.mu.Unlock()

	if !exists {
		ps.countMu.Lock()
		ps.count++
		ps.countMu.Unlock()
	}
}

// Get returns a price
func (ps *PriceState) Get(chain, pair, dex string) (*Price, bool) {
	key := priceKey(chain, pair, dex)
	shard := ps.getShard(key)

	shard.mu.RLock()
	price, ok := shard.prices[key]
	shard.mu.RUnlock()

	return price, ok
}

// GetAllForPair returns all prices for a pair
func (ps *PriceState) GetAllForPair(chain, pair string) map[string]*Price {
	result := make(map[string]*Price)
	prefix := pairKey(chain, pair) + "\x00"

	// Must check all shards since keys hash differently
	for _, shard := range ps.shards {
		shard.mu.RLock()
		for key, price := range shard.prices {
			if strings.HasPrefix(key, prefix) {
				_, _, dex := splitPriceKey(key)
				result[dex] = price
			}
		}
		shard.mu.RUnlock()
	}

	return result
}

// GetSpread calculates the spread between two DEXes for a pair
func (ps *PriceState) GetSpread(chain, pair, dex1, dex2 string) (decimal.Decimal, error) {
	price1, ok := ps.Get(chain, pair, dex1)
	if !ok {
		return decimal.Zero, nil
	}

	price2, ok := ps.Get(chain, pair, dex2)
	if !ok {
		return decimal.Zero, nil
	}

	if price1.Value.IsZero() || price2.Value.IsZero() {
		return decimal.Zero, nil
	}

	var high, low decimal.Decimal
	if price1.Value.GreaterThan(price2.Value) {
		high = price1.Value
		low = price2.Value
	} else {
		high = price2.Value
		low = price1.Value
	}

	diff := high.Sub(low)
	spread := diff.Div(low).Mul(decimal.NewFromInt(100))

	return spread, nil
}

// GetBestPrices returns the best buy and sell prices for a pair
func (ps *PriceState) GetBestPrices(chain, pair string) (buyDEX string, buyPrice *Price, sellDEX string, sellPrice *Price) {
	prices := ps.GetAllForPair(chain, pair)

	for dex, price := range prices {
		// Best buy = lowest price
		if buyPrice == nil || price.Value.LessThan(buyPrice.Value) {
			buyDEX = dex
			buyPrice = price
		}
		// Best sell = highest price
		if sellPrice == nil || price.Value.GreaterThan(sellPrice.Value) {
			sellDEX = dex
			sellPrice = price
		}
	}

	return
}

// GetAllChains returns all chains with prices
func (ps *PriceState) GetAllChains() []string {
	chainSet := make(map[string]struct{})

	for _, shard := range ps.shards {
		shard.mu.RLock()
		for key := range shard.prices {
			chain, _, _ := splitPriceKey(key)
			if chain != "" {
				chainSet[chain] = struct{}{}
			}
		}
		shard.mu.RUnlock()
	}

	chains := make([]string, 0, len(chainSet))
	for chain := range chainSet {
		chains = append(chains, chain)
	}
	return chains
}

// GetAllPairs returns all pairs for a chain
func (ps *PriceState) GetAllPairs(chain string) []string {
	pairSet := make(map[string]struct{})
	prefix := chain + "\x00"

	for _, shard := range ps.shards {
		shard.mu.RLock()
		for key := range shard.prices {
			if strings.HasPrefix(key, prefix) {
				_, pair, _ := splitPriceKey(key)
				if pair != "" {
					pairSet[pair] = struct{}{}
				}
			}
		}
		shard.mu.RUnlock()
	}

	pairs := make([]string, 0, len(pairSet))
	for pair := range pairSet {
		pairs = append(pairs, pair)
	}
	return pairs
}

// Count returns the total number of prices
func (ps *PriceState) Count() int {
	ps.countMu.Lock()
	c := ps.count
	ps.countMu.Unlock()
	return int(c)
}

// CleanOld removes prices older than the given duration.
// Unlike sync.Map.Delete(), this actually frees memory via Go's map shrinking.
func (ps *PriceState) CleanOld(maxAge time.Duration) int {
	var removed int
	cutoff := time.Now().Add(-maxAge)

	for _, shard := range ps.shards {
		shard.mu.Lock()
		for key, price := range shard.prices {
			if price.Timestamp.Before(cutoff) {
				delete(shard.prices, key)
				removed++
			}
		}
		shard.mu.Unlock()
	}

	if removed > 0 {
		ps.countMu.Lock()
		ps.count -= int64(removed)
		ps.countMu.Unlock()
	}

	return removed
}
