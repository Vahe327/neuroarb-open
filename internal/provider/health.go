package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"

	"go.uber.org/zap"
)

// StartHealthChecks begins background health monitoring for all provider endpoints.
func (pm *ProviderManager) StartHealthChecks() {
	pm.healthTicker = time.NewTicker(limits.Get().RPCPool.HealthCheckInterval)

	go func() {
		// Run initial check immediately
		pm.checkAllEndpoints()

		for {
			select {
			case <-pm.ctx.Done():
				return
			case <-pm.healthTicker.C:
				pm.checkAllEndpoints()
			}
		}
	}()

	logger.Info("Provider health checks started",
		zap.Duration("interval", limits.Get().RPCPool.HealthCheckInterval),
	)
}

// checkAllEndpoints checks health of every configured endpoint.
// Uses a semaphore to limit concurrent goroutines and a WaitGroup for clean completion.
func (pm *ProviderManager) checkAllEndpoints() {
	pm.mu.RLock()
	chains := make(map[string]*ChainProviders, len(pm.evmChains))
	for k, v := range pm.evmChains {
		chains[k] = v
	}
	solana := pm.solana
	pm.mu.RUnlock()

	var wg sync.WaitGroup
	sem := make(chan struct{}, 20) // max concurrent health checks

	for _, cp := range chains {
		cp.mu.RLock()
		endpoints := make([]*ProviderEndpoint, len(cp.Endpoints))
		copy(endpoints, cp.Endpoints)
		cp.mu.RUnlock()

		for _, ep := range endpoints {
			wg.Add(1)
			sem <- struct{}{} // Acquire slot
			go func(e *ProviderEndpoint) {
				defer wg.Done()
				defer func() { <-sem }() // Release slot
				pm.checkEndpoint(e)
			}(ep)
		}
	}

	if solana != nil && solana.Providers != nil {
		solana.Providers.mu.RLock()
		endpoints := make([]*ProviderEndpoint, len(solana.Providers.Endpoints))
		copy(endpoints, solana.Providers.Endpoints)
		solana.Providers.mu.RUnlock()

		for _, ep := range endpoints {
			wg.Add(1)
			sem <- struct{}{} // Acquire slot
			go func(e *ProviderEndpoint) {
				defer wg.Done()
				defer func() { <-sem }() // Release slot
				pm.checkEndpoint(e)
			}(ep)
		}
	}

	wg.Wait()
}

// checkEndpoint performs an HTTP health check on a single endpoint.
func (pm *ProviderManager) checkEndpoint(ep *ProviderEndpoint) {
	if ep.HTTPURL == "" {
		return
	}

	ctx, cancel := context.WithTimeout(pm.ctx, limits.Get().RPCPool.HealthCheckTimeout)
	defer cancel()

	start := time.Now()
	err := pingRPCEndpoint(ctx, ep.HTTPURL, ep.Chain)
	latency := time.Since(start)

	if err != nil {
		count := ep.IncrementErrors()
		if count >= limits.Get().Provider.MaxConsecutiveErrors && ep.IsHealthy() {
			ep.SetHealthy(false)
			logger.Warn("Provider health check failed, marking unhealthy",
				zap.String("chain", ep.Chain),
				zap.String("provider", string(ep.Name)),
				zap.Duration("latency", latency),
				zap.Int64("errors", count),
				zap.Error(err),
			)
		}
		return
	}

	ep.ResetErrors()
	ep.SetLatency(latency)

	wasUnhealthy := !ep.IsHealthy()
	ep.SetHealthy(true)

	if wasUnhealthy {
		logger.Info("Provider endpoint recovered after health check",
			zap.String("chain", ep.Chain),
			zap.String("provider", string(ep.Name)),
			zap.Duration("latency", latency),
		)
	}
}

// pingRPCEndpoint sends a minimal JSON-RPC request to verify endpoint connectivity.
func pingRPCEndpoint(ctx context.Context, httpURL string, chain string) error {
	var body string
	if chain == "solana" {
		body = `{"jsonrpc":"2.0","id":1,"method":"getHealth"}`
	} else {
		body = `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpURL,
		io.NopCloser(strings.NewReader(body)))
	if err != nil {
		return fmt.Errorf("create health check request for %s: %w", chain, err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: limits.Get().RPCPool.HealthCheckTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("rpc ping %s: %w", chain, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("rpc ping %s: status %d", chain, resp.StatusCode)
	}

	return nil
}
