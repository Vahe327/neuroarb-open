package security

import (
	"sync"
	"time"

	"neuroarb/pkg/logger"
)

// HoneypotCache caches honeypot check results
type HoneypotCache struct {
	// cache: chain -> token -> HoneypotResult
	cache sync.Map
	ttl   time.Duration
	count int
	mu    sync.RWMutex

	// Track cleanup goroutine so it can be stopped
	stopCh chan struct{}
}

// NewHoneypotCache creates a new honeypot cache
func NewHoneypotCache(ttl time.Duration) *HoneypotCache {
	hc := &HoneypotCache{
		ttl:    ttl,
		stopCh: make(chan struct{}),
	}

	// Start cleanup routine (tracked via stopCh)
	go hc.cleanupRoutine()

	return hc
}

// Set caches a honeypot result
func (hc *HoneypotCache) Set(chain, token string, result *HoneypotResult) {
	chainMapVal, _ := hc.cache.LoadOrStore(chain, &sync.Map{}) // bool indicates if loaded (not error)

	chainMap, ok := chainMapVal.(*sync.Map)
	if !ok {
		logger.Warn("honeypot cache: unexpected type for chain map",
			logger.String("chain", chain),
		)
		return
	}

	_, exists := chainMap.Load(token)
	chainMap.Store(token, result)

	if !exists {
		hc.mu.Lock()
		hc.count++
		hc.mu.Unlock()
	}
}

// Get returns a cached honeypot result
func (hc *HoneypotCache) Get(chain, token string) (*HoneypotResult, bool) {
	chainMapVal, ok := hc.cache.Load(chain)
	if !ok {
		return nil, false
	}

	chainMap, ok := chainMapVal.(*sync.Map)
	if !ok {
		return nil, false
	}

	result, ok := chainMap.Load(token)
	if !ok {
		return nil, false
	}

	honeypot, ok := result.(*HoneypotResult)
	if !ok {
		return nil, false
	}

	// Check if expired
	if time.Since(honeypot.CheckedAt) > hc.ttl {
		chainMap.Delete(token)
		hc.mu.Lock()
		hc.count--
		hc.mu.Unlock()
		return nil, false
	}

	return honeypot, true
}

// Delete removes a cached honeypot result
func (hc *HoneypotCache) Delete(chain, token string) {
	chainMapVal, ok := hc.cache.Load(chain)
	if !ok {
		return
	}

	chainMap, ok := chainMapVal.(*sync.Map)
	if !ok {
		return
	}

	if _, loaded := chainMap.LoadAndDelete(token); loaded {
		hc.mu.Lock()
		hc.count--
		hc.mu.Unlock()
	}
}

// Count returns the number of cached results
func (hc *HoneypotCache) Count() int {
	hc.mu.RLock()
	defer hc.mu.RUnlock()
	return hc.count
}

// Stop stops the cleanup goroutine (allows graceful shutdown)
func (hc *HoneypotCache) Stop() {
	close(hc.stopCh)
}

// cleanupRoutine periodically removes expired entries
func (hc *HoneypotCache) cleanupRoutine() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-hc.stopCh:
			return
		case <-ticker.C:
			hc.cleanup()
		}
	}
}

// cleanup removes expired entries
func (hc *HoneypotCache) cleanup() {
	var removed int

	hc.cache.Range(func(chainKey, chainValue interface{}) bool {
		chainMap, ok := chainValue.(*sync.Map)
		if !ok {
			return true
		}
		chainMap.Range(func(tokenKey, tokenValue interface{}) bool {
			result, ok := tokenValue.(*HoneypotResult)
			if !ok {
				chainMap.Delete(tokenKey)
				removed++
				return true
			}
			if time.Since(result.CheckedAt) > hc.ttl {
				chainMap.Delete(tokenKey)
				removed++
			}
			return true
		})
		return true
	})

	if removed > 0 {
		hc.mu.Lock()
		hc.count -= removed
		hc.mu.Unlock()
	}
}

// Clear clears all cached results
func (hc *HoneypotCache) Clear() {
	hc.cache = sync.Map{}
	hc.mu.Lock()
	hc.count = 0
	hc.mu.Unlock()
}
