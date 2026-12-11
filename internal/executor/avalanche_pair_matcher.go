package executor

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// PairKey is a canonical order-independent key for a token pair.
// Always: lower(addr) + "_" + higher(addr) (lexicographic).
type PairKey string

// MakePairKey creates a canonical pair key from two token addresses.
// Order-independent: MakePairKey(A,B) == MakePairKey(B,A).
func MakePairKey(tokenA, tokenB common.Address) PairKey {
	a := strings.ToLower(tokenA.Hex())
	b := strings.ToLower(tokenB.Hex())
	if a > b {
		a, b = b, a
	}
	return PairKey(a + "_" + b)
}

// PairPoolInfo holds one pool that services a specific token pair.
type PairPoolInfo struct {
	PoolIndex uint64
	Pool      common.Address
	PoolType  uint8
	DEX       string // factory name (e.g., "traderjoe_v2_avax")
	Fee       uint32
}

// CrossDEXPair represents a token pair available on 2+ DEXes.
type CrossDEXPair struct {
	PairKey   PairKey
	TokenA    common.Address // lower address
	TokenB    common.Address // higher address
	Pools     []PairPoolInfo
	DEXCount  int
	RouteHits int // how many precomputed routes use pools from this pair
}

// AvalanchePairMatcher analyzes pools, detects cross-DEX intersections,
// and classifies pools into hot/cold tiers for tiered scanning.
type AvalanchePairMatcher struct {
	// Pair index: pair_key -> list of pools servicing this pair
	pairIndex   map[PairKey][]PairPoolInfo
	pairIndexMu sync.RWMutex

	// Cross-DEX pairs (2+ DEXes)
	crossDEXPairs   map[PairKey]*CrossDEXPair
	crossDEXPairsMu sync.RWMutex

	// Hot pool indices (scan every block) — pools in precomputed routes
	hotPoolIndices   map[uint64]struct{}
	hotPoolIndicesMu sync.RWMutex

	// Cold pool indices (scan every N blocks) — pools NOT in any route
	coldPoolIndices   map[uint64]struct{}
	coldPoolIndicesMu sync.RWMutex

	// DB repos for persistence
	poolRepo *postgres.PoolRepository
	pairRepo *postgres.ArbitragePairRepository

	// DEX name resolver: pool address -> factory name
	dexNameResolver func(poolAddr common.Address) string
}

// NewAvalanchePairMatcher creates a new pair matcher.
func NewAvalanchePairMatcher(
	poolRepo *postgres.PoolRepository,
	pairRepo *postgres.ArbitragePairRepository,
) *AvalanchePairMatcher {
	return &AvalanchePairMatcher{
		pairIndex:       make(map[PairKey][]PairPoolInfo),
		crossDEXPairs:   make(map[PairKey]*CrossDEXPair),
		hotPoolIndices:  make(map[uint64]struct{}),
		coldPoolIndices: make(map[uint64]struct{}),
		poolRepo:        poolRepo,
		pairRepo:        pairRepo,
	}
}

// SetDEXNameResolver sets the callback to resolve pool address -> DEX name.
func (m *AvalanchePairMatcher) SetDEXNameResolver(fn func(common.Address) string) {
	m.dexNameResolver = fn
}

// ClassifyPools analyzes all pools, builds pair index, detects cross-DEX
// intersections, and classifies pools into hot/cold tiers.
//
// poolToRoutes: the poolToRoutes snapshot from AvalancheGraph — pools in this
// map participate in precomputed routes and become "hot" tier.
//
// Returns (hotCount, coldCount).
func (m *AvalanchePairMatcher) ClassifyPools(
	pools []OnchainPoolInfo,
	poolToRoutes map[uint64][]int,
) (int, int) {
	startTime := time.Now()

	// Step 1: Build pair index (in-memory, fast)
	pairIndex := make(map[PairKey][]PairPoolInfo, len(pools)/4)
	for i := range pools {
		p := &pools[i]
		if !p.Active {
			continue
		}
		pk := MakePairKey(p.Token0, p.Token1)
		dexName := ""
		if m.dexNameResolver != nil {
			dexName = m.dexNameResolver(p.Pool)
		}
		if dexName == "" {
			dexName = PoolTypeToString(p.PoolType)
		}
		pairIndex[pk] = append(pairIndex[pk], PairPoolInfo{
			PoolIndex: p.Index,
			Pool:      p.Pool,
			PoolType:  p.PoolType,
			DEX:       dexName,
			Fee:       p.Fee,
		})
	}

	m.pairIndexMu.Lock()
	m.pairIndex = pairIndex
	m.pairIndexMu.Unlock()

	// Step 2: Find cross-DEX pairs (same pair on 2+ distinct DEXes)
	crossDEXPairs := make(map[PairKey]*CrossDEXPair)
	for pk, poolInfos := range pairIndex {
		dexSet := make(map[string]struct{})
		for _, pi := range poolInfos {
			dexSet[pi.DEX] = struct{}{}
		}
		if len(dexSet) < 2 {
			continue
		}

		// Parse pair key back to addresses
		parts := strings.SplitN(string(pk), "_", 2)
		if len(parts) != 2 {
			continue
		}
		tokenA := common.HexToAddress(parts[0])
		tokenB := common.HexToAddress(parts[1])

		// Count route hits for pools in this pair
		routeHits := 0
		for _, pi := range poolInfos {
			if routes, ok := poolToRoutes[pi.PoolIndex]; ok {
				routeHits += len(routes)
			}
		}

		crossDEXPairs[pk] = &CrossDEXPair{
			PairKey:   pk,
			TokenA:    tokenA,
			TokenB:    tokenB,
			Pools:     poolInfos,
			DEXCount:  len(dexSet),
			RouteHits: routeHits,
		}
	}

	m.crossDEXPairsMu.Lock()
	m.crossDEXPairs = crossDEXPairs
	m.crossDEXPairsMu.Unlock()

	// Step 3: Classify into hot/cold
	// HOT: pools that appear in ANY precomputed route (poolToRoutes keys).
	// COLD: all other active pools not in any route.
	hotPools := make(map[uint64]struct{}, len(poolToRoutes))
	coldPools := make(map[uint64]struct{})

	for i := range pools {
		p := &pools[i]
		if !p.Active {
			continue
		}
		if _, inRoutes := poolToRoutes[p.Index]; inRoutes {
			hotPools[p.Index] = struct{}{}
		} else {
			coldPools[p.Index] = struct{}{}
		}
	}

	m.hotPoolIndicesMu.Lock()
	m.hotPoolIndices = hotPools
	m.hotPoolIndicesMu.Unlock()

	m.coldPoolIndicesMu.Lock()
	m.coldPoolIndices = coldPools
	m.coldPoolIndicesMu.Unlock()

	logger.Info("[PAIR-MATCHER] pool classification complete",
		logger.Int("total_active", len(hotPools)+len(coldPools)),
		logger.Int("hot_pools", len(hotPools)),
		logger.Int("cold_pools", len(coldPools)),
		logger.Int("total_pairs", len(pairIndex)),
		logger.Int("cross_dex_pairs", len(crossDEXPairs)),
		logger.String("elapsed", time.Since(startTime).Round(time.Millisecond).String()),
	)

	return len(hotPools), len(coldPools)
}

// GetHotPoolIndices returns a snapshot of hot pool indices.
func (m *AvalanchePairMatcher) GetHotPoolIndices() []uint64 {
	m.hotPoolIndicesMu.RLock()
	defer m.hotPoolIndicesMu.RUnlock()
	result := make([]uint64, 0, len(m.hotPoolIndices))
	for idx := range m.hotPoolIndices {
		result = append(result, idx)
	}
	return result
}

// GetColdPoolIndices returns a snapshot of cold pool indices.
func (m *AvalanchePairMatcher) GetColdPoolIndices() []uint64 {
	m.coldPoolIndicesMu.RLock()
	defer m.coldPoolIndicesMu.RUnlock()
	result := make([]uint64, 0, len(m.coldPoolIndices))
	for idx := range m.coldPoolIndices {
		result = append(result, idx)
	}
	return result
}

// GetCrossDEXPairCount returns the number of cross-DEX pairs found.
func (m *AvalanchePairMatcher) GetCrossDEXPairCount() int {
	m.crossDEXPairsMu.RLock()
	defer m.crossDEXPairsMu.RUnlock()
	return len(m.crossDEXPairs)
}

// GetCrossDEXPairsSnapshot returns a snapshot of all cross-DEX pairs.
func (m *AvalanchePairMatcher) GetCrossDEXPairsSnapshot() []*CrossDEXPair {
	m.crossDEXPairsMu.RLock()
	defer m.crossDEXPairsMu.RUnlock()
	result := make([]*CrossDEXPair, 0, len(m.crossDEXPairs))
	for _, p := range m.crossDEXPairs {
		result = append(result, p)
	}
	return result
}

// GetHotPoolCount returns the number of hot pools.
func (m *AvalanchePairMatcher) GetHotPoolCount() int {
	m.hotPoolIndicesMu.RLock()
	defer m.hotPoolIndicesMu.RUnlock()
	return len(m.hotPoolIndices)
}

// GetColdPoolCount returns the number of cold pools.
func (m *AvalanchePairMatcher) GetColdPoolCount() int {
	m.coldPoolIndicesMu.RLock()
	defer m.coldPoolIndicesMu.RUnlock()
	return len(m.coldPoolIndices)
}

// PersistToDB saves cross-DEX pairs to arbitrage_pairs and pair_pools tables.
func (m *AvalanchePairMatcher) PersistToDB(ctx context.Context) error {
	if m.pairRepo == nil {
		return nil
	}

	m.crossDEXPairsMu.RLock()
	pairs := make([]*CrossDEXPair, 0, len(m.crossDEXPairs))
	for _, p := range m.crossDEXPairs {
		pairs = append(pairs, p)
	}
	m.crossDEXPairsMu.RUnlock()

	if len(pairs) == 0 {
		return nil
	}

	// 1. Upsert arbitrage_pairs
	upserted := 0
	for _, cp := range pairs {
		dexes := make([]string, 0)
		dexSet := make(map[string]struct{})
		for _, pi := range cp.Pools {
			if _, ok := dexSet[pi.DEX]; !ok {
				dexSet[pi.DEX] = struct{}{}
				dexes = append(dexes, pi.DEX)
			}
		}

		// Priority: more DEXes + more route hits = higher priority (lower number)
		priority := 100
		if cp.DEXCount >= 4 {
			priority = 1
		} else if cp.DEXCount >= 3 {
			priority = 5
		} else if cp.DEXCount >= 2 {
			priority = 10
		}
		if cp.RouteHits > 50 && priority > 1 {
			priority = max(1, priority-5)
		}

		pair := &postgres.ArbitragePair{
			Chain:         "avalanche",
			Token0Address: cp.TokenA.Hex(),
			Token1Address: cp.TokenB.Hex(),
			DEXes:         dexes,
			DEXCount:      cp.DEXCount,
			Priority:      priority,
			IsActive:      true,
		}
		if err := m.pairRepo.UpsertArbitragePair(ctx, pair); err != nil {
			logger.Warn("[PAIR-MATCHER] failed to persist arbitrage pair",
				logger.String("pair", string(cp.PairKey)),
				logger.Err(err),
			)
			continue
		}
		upserted++
	}

	// 2. Upsert pair_pools
	if m.poolRepo != nil {
		if err := m.persistPairPools(ctx, pairs); err != nil {
			return fmt.Errorf("persist pair_pools: %w", err)
		}
	}

	logger.Info("[PAIR-MATCHER] persisted cross-DEX data to DB",
		logger.Int("arbitrage_pairs", upserted),
		logger.Int("total_cross_dex", len(pairs)),
	)
	return nil
}

// persistPairPools saves pair-pool mappings for all cross-DEX pairs.
func (m *AvalanchePairMatcher) persistPairPools(ctx context.Context, pairs []*CrossDEXPair) error {
	var pairPools []*postgres.PairPool
	for _, cp := range pairs {
		for _, pi := range cp.Pools {
			pairPools = append(pairPools, &postgres.PairPool{
				Chain:       "avalanche",
				PairKey:     string(cp.PairKey),
				PoolAddress: pi.Pool.Hex(),
				PoolIndex:   int64(pi.PoolIndex),
				DEX:         pi.DEX,
				PoolType:    int(pi.PoolType),
				FeeBps:      int(pi.Fee),
			})
		}
	}

	if len(pairPools) == 0 {
		return nil
	}

	// Batch in chunks of 500 to avoid huge transactions
	const batchSize = 500
	for i := 0; i < len(pairPools); i += batchSize {
		end := i + batchSize
		if end > len(pairPools) {
			end = len(pairPools)
		}
		if err := m.poolRepo.UpsertPairPoolsBatch(ctx, pairPools[i:end]); err != nil {
			return fmt.Errorf("batch %d: %w", i/batchSize, err)
		}
	}

	logger.Info("[PAIR-MATCHER] pair_pools persisted",
		logger.Int("count", len(pairPools)),
	)
	return nil
}
