package ton

import (
	"sort"
	"sync"
	"time"

	"github.com/xssnick/tonutils-go/address"

	"neuroarb/pkg/logger"
)

// AdaptivePoolSelector dynamically selects pools for SSE monitoring
// based on arbitrage opportunity history
type AdaptivePoolSelector struct {
	mu sync.RWMutex

	// Pool scores - higher score = more priority for SSE monitoring
	poolScores map[string]*PoolScore

	// Current SSE subscribed pools
	currentSSEPools map[string]bool

	// Max pools for SSE (TonAPI limit)
	maxSSEPools int

	// Callback to update SSE subscriptions
	onPoolsChanged func(pools []*address.Address)

	// Score decay - reduce scores over time for pools without activity
	decayInterval time.Duration
	lastDecay     time.Time
}

// PoolScore tracks arbitrage activity for a pool
type PoolScore struct {
	Address          *address.Address
	Token0           *address.Address
	Token1           *address.Address
	DEX              string
	Score            float64   // Higher = more arbitrage opportunities
	ArbitrageCount   int       // Total arbitrage opportunities found
	LastArbitrage    time.Time // Last time arbitrage was found
	LastUpdate       time.Time // Last price update
	TotalVolume      float64   // Estimated volume
	AvgProfitPercent float64   // Average profit percentage
	AddedAt          time.Time
}

// NewAdaptivePoolSelector creates a new adaptive pool selector
func NewAdaptivePoolSelector(maxSSEPools int) *AdaptivePoolSelector {
	return &AdaptivePoolSelector{
		poolScores:      make(map[string]*PoolScore),
		currentSSEPools: make(map[string]bool),
		maxSSEPools:     maxSSEPools,
		decayInterval:   5 * time.Minute,
		lastDecay:       time.Now(),
	}
}

// SetPoolsChangedCallback sets callback for when SSE pools should be updated
func (s *AdaptivePoolSelector) SetPoolsChangedCallback(cb func(pools []*address.Address)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onPoolsChanged = cb
}

// RecordArbitrageOpportunity records that an arbitrage opportunity was found
func (s *AdaptivePoolSelector) RecordArbitrageOpportunity(
	poolAddr *address.Address,
	token0, token1 *address.Address,
	dex string,
	profitPercent float64,
) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := normalizeAddressForTonAPI(poolAddr)

	score, exists := s.poolScores[key]
	if !exists {
		score = &PoolScore{
			Address: poolAddr,
			Token0:  token0,
			Token1:  token1,
			DEX:     dex,
			AddedAt: time.Now(),
		}
		s.poolScores[key] = score
	}

	// Update score
	score.ArbitrageCount++
	score.LastArbitrage = time.Now()
	score.LastUpdate = time.Now()

	// Score formula: recent arbitrages are worth more
	// Base: +10 for each arbitrage
	// Bonus: higher profit = higher score
	score.Score += 10 + (profitPercent * 100)

	// Update average profit
	if score.ArbitrageCount == 1 {
		score.AvgProfitPercent = profitPercent
	} else {
		score.AvgProfitPercent = (score.AvgProfitPercent*float64(score.ArbitrageCount-1) + profitPercent) / float64(score.ArbitrageCount)
	}

	logger.Debug("Arbitrage opportunity recorded",
		logger.String("pool", key),
		logger.String("dex", dex),
		logger.Float64("profit_pct", profitPercent),
		logger.Float64("new_score", score.Score),
		logger.Int("total_arb_count", score.ArbitrageCount),
	)

	// Check if we need to update SSE subscriptions
	s.maybeUpdateSSEPoolsLocked()
}

// RecordPriceUpdate records a price update for a pool
func (s *AdaptivePoolSelector) RecordPriceUpdate(poolAddr *address.Address, dex string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := normalizeAddressForTonAPI(poolAddr)

	if score, exists := s.poolScores[key]; exists {
		score.LastUpdate = time.Now()
		// Small score boost for activity
		score.Score += 0.1
	}
}

// AddInitialPools adds initial pools with base score
func (s *AdaptivePoolSelector) AddInitialPools(pools []*WatchedPool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, pool := range pools {
		key := normalizeAddressForTonAPI(pool.Address)

		if _, exists := s.poolScores[key]; !exists {
			// Base score - prioritize known DEXes
			baseScore := 1.0
			switch pool.DEX {
			case "stonfi", "stonfi_v2":
				baseScore = 5.0 // STON.fi is very active
			case "dedust":
				baseScore = 4.0 // DeDust is also active
			}

			s.poolScores[key] = &PoolScore{
				Address: pool.Address,
				Token0:  pool.Token0,
				Token1:  pool.Token1,
				DEX:     pool.DEX,
				Score:   baseScore,
				AddedAt: time.Now(),
			}
		}
	}

	logger.Info("Initial pools added to selector",
		logger.Int("count", len(pools)),
		logger.Int("total", len(s.poolScores)),
	)

	s.maybeUpdateSSEPoolsLocked()
}

// GetTopPools returns the top N pools by score
func (s *AdaptivePoolSelector) GetTopPools(n int) []*PoolScore {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Convert to slice
	pools := make([]*PoolScore, 0, len(s.poolScores))
	for _, score := range s.poolScores {
		pools = append(pools, score)
	}

	// Sort by score descending
	sort.Slice(pools, func(i, j int) bool {
		return pools[i].Score > pools[j].Score
	})

	if n > len(pools) {
		n = len(pools)
	}

	return pools[:n]
}

// GetSSEPools returns pools that should be subscribed via SSE
func (s *AdaptivePoolSelector) GetSSEPools() []*address.Address {
	s.mu.RLock()
	defer s.mu.RUnlock()

	topPools := s.getTopPoolsLocked(s.maxSSEPools)

	result := make([]*address.Address, len(topPools))
	for i, p := range topPools {
		result[i] = p.Address
	}

	return result
}

// getTopPoolsLocked returns top pools (must hold lock)
func (s *AdaptivePoolSelector) getTopPoolsLocked(n int) []*PoolScore {
	pools := make([]*PoolScore, 0, len(s.poolScores))
	for _, score := range s.poolScores {
		pools = append(pools, score)
	}

	sort.Slice(pools, func(i, j int) bool {
		return pools[i].Score > pools[j].Score
	})

	if n > len(pools) {
		n = len(pools)
	}

	return pools[:n]
}

// maybeUpdateSSEPoolsLocked checks if SSE subscriptions need updating
func (s *AdaptivePoolSelector) maybeUpdateSSEPoolsLocked() {
	// Apply decay if needed
	if time.Since(s.lastDecay) > s.decayInterval {
		s.applyDecayLocked()
		s.lastDecay = time.Now()
	}

	// Get new top pools
	topPools := s.getTopPoolsLocked(s.maxSSEPools)

	// Check if the set changed
	newSet := make(map[string]bool)
	for _, p := range topPools {
		key := normalizeAddressForTonAPI(p.Address)
		newSet[key] = true
	}

	// Compare with current
	changed := false
	if len(newSet) != len(s.currentSSEPools) {
		changed = true
	} else {
		for key := range newSet {
			if !s.currentSSEPools[key] {
				changed = true
				break
			}
		}
	}

	if changed && s.onPoolsChanged != nil {
		s.currentSSEPools = newSet

		addrs := make([]*address.Address, 0, len(topPools))
		for _, p := range topPools {
			addrs = append(addrs, p.Address)
		}

		logger.Info("SSE pool subscriptions updated",
			logger.Int("pools", len(addrs)),
		)

		// Call callback (outside lock would be better, but keep simple for now)
		go s.onPoolsChanged(addrs)
	}
}

// applyDecayLocked reduces scores for inactive pools
func (s *AdaptivePoolSelector) applyDecayLocked() {
	now := time.Now()
	decayFactor := 0.9 // Reduce by 10% each interval

	for key, score := range s.poolScores {
		// Decay based on time since last arbitrage
		timeSinceArb := now.Sub(score.LastArbitrage)

		if timeSinceArb > 1*time.Hour {
			// Strong decay for pools without recent arbitrage
			score.Score *= decayFactor * decayFactor
		} else if timeSinceArb > 10*time.Minute {
			// Normal decay
			score.Score *= decayFactor
		}

		// Remove pools with very low scores to save memory
		if score.Score < 0.1 && score.ArbitrageCount == 0 {
			delete(s.poolScores, key)
		}
	}
}

// GetStats returns selector statistics
func (s *AdaptivePoolSelector) GetStats() map[string]interface{} {
	s.mu.RLock()
	defer s.mu.RUnlock()

	totalArbitrages := 0
	poolsWithArbitrage := 0

	for _, score := range s.poolScores {
		totalArbitrages += score.ArbitrageCount
		if score.ArbitrageCount > 0 {
			poolsWithArbitrage++
		}
	}

	topPools := s.getTopPoolsLocked(5)
	topPoolsInfo := make([]map[string]interface{}, len(topPools))
	for i, p := range topPools {
		topPoolsInfo[i] = map[string]interface{}{
			"address":    normalizeAddressForTonAPI(p.Address),
			"dex":        p.DEX,
			"score":      p.Score,
			"arb_count":  p.ArbitrageCount,
			"avg_profit": p.AvgProfitPercent,
		}
	}

	return map[string]interface{}{
		"total_pools":          len(s.poolScores),
		"pools_with_arbitrage": poolsWithArbitrage,
		"total_arbitrages":     totalArbitrages,
		"sse_subscribed":       len(s.currentSSEPools),
		"max_sse_pools":        s.maxSSEPools,
		"top_pools":            topPoolsInfo,
	}
}
