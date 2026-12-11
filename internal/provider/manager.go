package provider

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"

	"go.uber.org/zap"
)

// maxConsecutiveErrors and healthRecoveryInterval are configured via limits.yaml.
// Access via limits.Get().Provider.MaxConsecutiveErrors etc.

// ProviderManager manages multi-provider failover for all chains.
type ProviderManager struct {
	evmChains    map[string]*ChainProviders
	solana       *SolanaProviderConfig
	mu           sync.RWMutex
	ctx          context.Context
	cancel       context.CancelFunc
	healthTicker *time.Ticker
}

// NewProviderManager creates a ProviderManager from environment configuration.
// If allowedEVMChains is non-nil, only chains in the map will have providers created.
func NewProviderManager(ctx context.Context, allowedEVMChains map[string]bool) (*ProviderManager, error) {
	childCtx, cancel := context.WithCancel(ctx)

	evmChains, err := BuildEVMProvidersFromEnv()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("build evm providers: %w", err)
	}

	// Filter EVM chains to only keep allowed ones
	if allowedEVMChains != nil {
		for name := range evmChains {
			if !allowedEVMChains[name] {
				delete(evmChains, name)
			}
		}
	}

	solana, err := BuildSolanaProvidersFromEnv()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("build solana providers: %w", err)
	}

	pm := &ProviderManager{
		evmChains: evmChains,
		solana:    solana,
		ctx:       childCtx,
		cancel:    cancel,
	}

	configuredCount := len(evmChains)
	if solana.Providers != nil {
		configuredCount++
	}

	logger.Info("Provider manager initialized",
		zap.Int("evm_chains", len(evmChains)),
		zap.Bool("solana_configured", solana.Providers != nil),
		zap.Bool("yellowstone_configured", solana.YellowstoneURL != ""),
	)

	return pm, nil
}

// GetEVMEndpoints returns ordered provider endpoints for an EVM chain.
// Endpoints are sorted by: healthy first, then by priority, then by latency.
func (pm *ProviderManager) GetEVMEndpoints(chainName string) []*ProviderEndpoint {
	pm.mu.RLock()
	cp, ok := pm.evmChains[chainName]
	pm.mu.RUnlock()

	if !ok {
		return nil
	}

	cp.mu.RLock()
	endpoints := make([]*ProviderEndpoint, len(cp.Endpoints))
	copy(endpoints, cp.Endpoints)
	cp.mu.RUnlock()

	sort.Slice(endpoints, func(i, j int) bool {
		hi := endpoints[i].IsHealthy()
		hj := endpoints[j].IsHealthy()
		if hi != hj {
			return hi // healthy first
		}
		if endpoints[i].Priority != endpoints[j].Priority {
			return endpoints[i].Priority < endpoints[j].Priority
		}
		return endpoints[i].GetLatency() < endpoints[j].GetLatency()
	})

	return endpoints
}

// GetPrimaryHTTP returns the best HTTP URL for an EVM chain.
func (pm *ProviderManager) GetPrimaryHTTP(chainName string) string {
	endpoints := pm.GetEVMEndpoints(chainName)
	for _, ep := range endpoints {
		if ep.HTTPURL != "" && ep.IsHealthy() {
			return ep.HTTPURL
		}
	}
	// Fallback to first available even if unhealthy
	for _, ep := range endpoints {
		if ep.HTTPURL != "" {
			return ep.HTTPURL
		}
	}
	return ""
}

// GetPrimaryWS returns the best WebSocket URL for an EVM chain.
func (pm *ProviderManager) GetPrimaryWS(chainName string) string {
	endpoints := pm.GetEVMEndpoints(chainName)
	for _, ep := range endpoints {
		if ep.WSURL != "" && ep.IsHealthy() {
			return ep.WSURL
		}
	}
	for _, ep := range endpoints {
		if ep.WSURL != "" {
			return ep.WSURL
		}
	}
	return ""
}

// GetBackupHTTPs returns backup URLs for an EVM chain (all except primary).
// Includes both HTTP and WS URLs from backup providers. The RPC pool's connect()
// function auto-detects WS by URL prefix and creates appropriate connections.
func (pm *ProviderManager) GetBackupHTTPs(chainName string) []string {
	endpoints := pm.GetEVMEndpoints(chainName)
	if len(endpoints) <= 1 {
		return nil
	}
	backups := make([]string, 0, len(endpoints)*2)
	for i, ep := range endpoints {
		if i == 0 {
			continue // skip primary
		}
		if ep.HTTPURL != "" {
			backups = append(backups, ep.HTTPURL)
		}
		// Also include WS URLs from backup providers (RPC pool auto-detects WS by prefix).
		// This ensures we have WS fallback when primary WS (QuickNode) is unavailable.
		if ep.WSURL != "" {
			backups = append(backups, ep.WSURL)
		}
	}
	return backups
}

// GetSolanaProviders returns Solana provider configuration.
func (pm *ProviderManager) GetSolanaProviders() *SolanaProviderConfig {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.solana
}

// GetSolanaPrimaryHTTP returns the best Solana HTTP endpoint.
func (pm *ProviderManager) GetSolanaPrimaryHTTP() string {
	pm.mu.RLock()
	sp := pm.solana
	pm.mu.RUnlock()

	if sp == nil || sp.Providers == nil {
		return ""
	}

	sp.Providers.mu.RLock()
	defer sp.Providers.mu.RUnlock()

	for _, ep := range sp.Providers.Endpoints {
		if ep.HTTPURL != "" && ep.IsHealthy() {
			return ep.HTTPURL
		}
	}
	for _, ep := range sp.Providers.Endpoints {
		if ep.HTTPURL != "" {
			return ep.HTTPURL
		}
	}
	return ""
}

// GetSolanaPrimaryWS returns the best Solana WebSocket endpoint.
func (pm *ProviderManager) GetSolanaPrimaryWS() string {
	pm.mu.RLock()
	sp := pm.solana
	pm.mu.RUnlock()

	if sp == nil || sp.Providers == nil {
		return ""
	}

	sp.Providers.mu.RLock()
	defer sp.Providers.mu.RUnlock()

	for _, ep := range sp.Providers.Endpoints {
		if ep.WSURL != "" && ep.IsHealthy() {
			return ep.WSURL
		}
	}
	for _, ep := range sp.Providers.Endpoints {
		if ep.WSURL != "" {
			return ep.WSURL
		}
	}
	return ""
}

// ReportError reports an RPC error for a provider endpoint on a given chain.
// After maxConsecutiveErrors, the endpoint is marked unhealthy.
func (pm *ProviderManager) ReportError(chainName string, providerName ProviderName, err error) {
	ep := pm.findEndpoint(chainName, providerName)
	if ep == nil {
		return
	}

	count := ep.IncrementErrors()
	if count >= limits.Get().Provider.MaxConsecutiveErrors && ep.IsHealthy() {
		ep.SetHealthy(false)
		logger.Warn("Provider endpoint marked unhealthy",
			zap.String("chain", chainName),
			zap.String("provider", string(providerName)),
			zap.Int64("consecutive_errors", count),
			zap.Error(err),
		)
	}
}

// ReportSuccess reports a successful RPC call for a provider endpoint.
func (pm *ProviderManager) ReportSuccess(chainName string, providerName ProviderName, latency time.Duration) {
	ep := pm.findEndpoint(chainName, providerName)
	if ep == nil {
		return
	}

	ep.ResetErrors()
	ep.SetLatency(latency)

	if !ep.IsHealthy() {
		ep.SetHealthy(true)
		logger.Info("Provider endpoint recovered",
			zap.String("chain", chainName),
			zap.String("provider", string(providerName)),
			zap.Duration("latency", latency),
		)
	}
}

// RetainOnlyChains removes all EVM chains from provider manager except the ones listed.
// Call this BEFORE StartHealthChecks to avoid wasting RPC calls on unused chains.
func (pm *ProviderManager) RetainOnlyChains(allowed map[string]bool) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	for name := range pm.evmChains {
		if !allowed[name] {
			delete(pm.evmChains, name)
			logger.Info("Removed unused chain from provider manager",
				zap.String("chain", name),
			)
		}
	}
}

// GetConfiguredEVMChains returns names of all configured EVM chains.
func (pm *ProviderManager) GetConfiguredEVMChains() []string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	chains := make([]string, 0, len(pm.evmChains))
	for name := range pm.evmChains {
		chains = append(chains, name)
	}
	return chains
}

// GetStats returns statistics for all provider endpoints across all chains.
func (pm *ProviderManager) GetStats() []ProviderStats {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	var stats []ProviderStats

	for _, cp := range pm.evmChains {
		cp.mu.RLock()
		for _, ep := range cp.Endpoints {
			ep.mu.RLock()
			stats = append(stats, ProviderStats{
				Name:       ep.Name,
				Chain:      ep.Chain,
				Healthy:    ep.healthy,
				Latency:    ep.latency,
				ErrorCount: ep.errorCount,
				LastCheck:  ep.lastCheck,
				HasHTTP:    ep.HTTPURL != "",
				HasWS:      ep.WSURL != "",
			})
			ep.mu.RUnlock()
		}
		cp.mu.RUnlock()
	}

	if pm.solana != nil && pm.solana.Providers != nil {
		pm.solana.Providers.mu.RLock()
		for _, ep := range pm.solana.Providers.Endpoints {
			ep.mu.RLock()
			stats = append(stats, ProviderStats{
				Name:       ep.Name,
				Chain:      "solana",
				Healthy:    ep.healthy,
				Latency:    ep.latency,
				ErrorCount: ep.errorCount,
				LastCheck:  ep.lastCheck,
				HasHTTP:    ep.HTTPURL != "",
				HasWS:      ep.WSURL != "",
			})
			ep.mu.RUnlock()
		}
		pm.solana.Providers.mu.RUnlock()
	}

	return stats
}

// Close shuts down the provider manager.
func (pm *ProviderManager) Close() {
	pm.cancel()
	if pm.healthTicker != nil {
		pm.healthTicker.Stop()
	}
	logger.Info("Provider manager closed")
}

// findEndpoint locates a specific provider endpoint for a chain.
func (pm *ProviderManager) findEndpoint(chainName string, providerName ProviderName) *ProviderEndpoint {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	// Check EVM chains
	if cp, ok := pm.evmChains[chainName]; ok {
		cp.mu.RLock()
		defer cp.mu.RUnlock()
		for _, ep := range cp.Endpoints {
			if ep.Name == providerName {
				return ep
			}
		}
	}

	// Check Solana
	if chainName == "solana" && pm.solana != nil && pm.solana.Providers != nil {
		pm.solana.Providers.mu.RLock()
		defer pm.solana.Providers.mu.RUnlock()
		for _, ep := range pm.solana.Providers.Endpoints {
			if ep.Name == providerName {
				return ep
			}
		}
	}

	return nil
}
