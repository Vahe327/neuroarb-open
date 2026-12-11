package provider

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// ProviderName identifies an RPC provider.
type ProviderName string

const (
	ProviderQuickNode  ProviderName = "quicknode"
	ProviderAlchemy    ProviderName = "alchemy"
	ProviderGetBlock   ProviderName = "getblock"
	ProviderChainstack ProviderName = "chainstack"
	ProviderPublic     ProviderName = "public" // Free public RPCs (publicnode.com, etc.)
)

// ProviderPriority determines failover order (lower = higher priority).
type ProviderPriority int

const (
	PriorityPrimary   ProviderPriority = 0
	PrioritySecondary ProviderPriority = 1
	PriorityTertiary  ProviderPriority = 2
	PriorityFallback  ProviderPriority = 3 // Free public RPCs — last resort
)

// ProviderEndpoint represents a single provider's endpoints for a specific chain.
type ProviderEndpoint struct {
	Name     ProviderName     `json:"name"`
	Priority ProviderPriority `json:"priority"`
	HTTPURL  string           `json:"http_url"`
	WSURL    string           `json:"ws_url,omitempty"`
	Chain    string           `json:"chain"`
	ChainID  int64            `json:"chain_id"`

	// Rate limiting
	MaxRPS   int `json:"max_rps"`
	MaxBurst int `json:"max_burst"`

	// Health state (protected by mu)
	mu         sync.RWMutex  `json:"-"`
	healthy    bool          `json:"-"`
	latency    time.Duration `json:"-"`
	lastCheck  time.Time     `json:"-"`
	errorCount int64         `json:"-"`
	limiter    *rate.Limiter `json:"-"`
}

// IsHealthy returns the endpoint's health status.
func (e *ProviderEndpoint) IsHealthy() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.healthy
}

// SetHealthy sets the endpoint's health status.
func (e *ProviderEndpoint) SetHealthy(healthy bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.healthy = healthy
	e.lastCheck = time.Now()
}

// GetLatency returns the endpoint's last measured latency.
func (e *ProviderEndpoint) GetLatency() time.Duration {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.latency
}

// SetLatency sets the endpoint's latency.
func (e *ProviderEndpoint) SetLatency(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.latency = d
}

// IncrementErrors increments the error counter and returns the new count.
func (e *ProviderEndpoint) IncrementErrors() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.errorCount++
	return e.errorCount
}

// ResetErrors resets the error counter.
func (e *ProviderEndpoint) ResetErrors() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.errorCount = 0
}

// GetLimiter returns the rate limiter for this endpoint.
func (e *ProviderEndpoint) GetLimiter() *rate.Limiter {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.limiter
}

// ChainProviders holds all provider endpoints for a single chain.
type ChainProviders struct {
	ChainID   int64
	ChainName string
	Endpoints []*ProviderEndpoint
	mu        sync.RWMutex
}

// ProviderStats contains monitoring statistics for a provider endpoint.
type ProviderStats struct {
	Name       ProviderName  `json:"name"`
	Chain      string        `json:"chain"`
	Healthy    bool          `json:"healthy"`
	Latency    time.Duration `json:"latency"`
	ErrorCount int64         `json:"error_count"`
	LastCheck  time.Time     `json:"last_check"`
	HasHTTP    bool          `json:"has_http"`
	HasWS      bool          `json:"has_ws"`
}
