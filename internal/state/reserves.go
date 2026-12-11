package state

import (
	"strings"
	"sync"
	"time"

	"neuroarb/internal/blockchain/common"
)

// reserveShard is a single shard of the reserves map
type reserveShard struct {
	mu       sync.RWMutex
	reserves map[string]*common.Reserves // "chain\x00pool" -> Reserves
}

// ReservesState manages pool reserves data using sharded map for GC-friendly memory
type ReservesState struct {
	shards  [numShards]*reserveShard
	count   int64
	countMu sync.Mutex
}

// NewReservesState creates a new reserves state
func NewReservesState() *ReservesState {
	rs := &ReservesState{}
	for i := range rs.shards {
		rs.shards[i] = &reserveShard{
			reserves: make(map[string]*common.Reserves, 512),
		}
	}
	return rs
}

// reserveKey builds a composite key: "chain\x00pool"
func reserveKey(chain, pool string) string {
	return chain + "\x00" + pool
}

// getShard returns the shard for a given key using FNV-1a hash
func (rs *ReservesState) getShard(key string) *reserveShard {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return rs.shards[h%numShards]
}

// Set sets reserves for a pool
func (rs *ReservesState) Set(chain, pool string, reserves *common.Reserves) {
	key := reserveKey(chain, pool)
	shard := rs.getShard(key)

	shard.mu.Lock()
	_, exists := shard.reserves[key]
	shard.reserves[key] = reserves
	shard.mu.Unlock()

	if !exists {
		rs.countMu.Lock()
		rs.count++
		rs.countMu.Unlock()
	}
}

// Get returns reserves for a pool
func (rs *ReservesState) Get(chain, pool string) (*common.Reserves, bool) {
	key := reserveKey(chain, pool)
	shard := rs.getShard(key)

	shard.mu.RLock()
	reserves, ok := shard.reserves[key]
	shard.mu.RUnlock()

	return reserves, ok
}

// GetAll returns all reserves for a chain
func (rs *ReservesState) GetAll(chain string) map[string]*common.Reserves {
	result := make(map[string]*common.Reserves)
	prefix := chain + "\x00"

	for _, shard := range rs.shards {
		shard.mu.RLock()
		for key, reserves := range shard.reserves {
			if strings.HasPrefix(key, prefix) {
				pool := key[len(prefix):]
				result[pool] = reserves
			}
		}
		shard.mu.RUnlock()
	}

	return result
}

// Delete removes reserves for a pool
func (rs *ReservesState) Delete(chain, pool string) {
	key := reserveKey(chain, pool)
	shard := rs.getShard(key)

	shard.mu.Lock()
	_, exists := shard.reserves[key]
	if exists {
		delete(shard.reserves, key)
	}
	shard.mu.Unlock()

	if exists {
		rs.countMu.Lock()
		rs.count--
		rs.countMu.Unlock()
	}
}

// Count returns the total number of reserves entries
func (rs *ReservesState) Count() int {
	rs.countMu.Lock()
	c := rs.count
	rs.countMu.Unlock()
	return int(c)
}

// GetAllChains returns all chains with reserves
func (rs *ReservesState) GetAllChains() []string {
	chainSet := make(map[string]struct{})

	for _, shard := range rs.shards {
		shard.mu.RLock()
		for key := range shard.reserves {
			if idx := strings.IndexByte(key, '\x00'); idx > 0 {
				chainSet[key[:idx]] = struct{}{}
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

// GetAllPools returns all pools for a chain
func (rs *ReservesState) GetAllPools(chain string) []string {
	var pools []string
	prefix := chain + "\x00"

	for _, shard := range rs.shards {
		shard.mu.RLock()
		for key := range shard.reserves {
			if strings.HasPrefix(key, prefix) {
				pools = append(pools, key[len(prefix):])
			}
		}
		shard.mu.RUnlock()
	}

	return pools
}

// CleanOld removes reserves older than the given duration.
// Unlike sync.Map.Delete(), this actually frees memory via Go's map shrinking.
func (rs *ReservesState) CleanOld(maxAge time.Duration) int {
	var removed int
	cutoff := time.Now().Add(-maxAge)

	for _, shard := range rs.shards {
		shard.mu.Lock()
		for key, reserves := range shard.reserves {
			if reserves.Timestamp.Before(cutoff) {
				delete(shard.reserves, key)
				removed++
			}
		}
		shard.mu.Unlock()
	}

	if removed > 0 {
		rs.countMu.Lock()
		rs.count -= int64(removed)
		rs.countMu.Unlock()
	}

	return removed
}
