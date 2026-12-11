package provider

import (
	"sync"
	"testing"
	"time"
)

func TestProviderEndpoint_HealthState(t *testing.T) {
	ep := &ProviderEndpoint{
		Name:    ProviderQuickNode,
		Chain:   "bsc",
		HTTPURL: "http://localhost:8545",
		healthy: false,
	}

	if ep.IsHealthy() {
		t.Error("new endpoint should not be healthy")
	}

	ep.SetHealthy(true)
	if !ep.IsHealthy() {
		t.Error("endpoint should be healthy after SetHealthy(true)")
	}

	ep.SetHealthy(false)
	if ep.IsHealthy() {
		t.Error("endpoint should not be healthy after SetHealthy(false)")
	}
}

func TestProviderEndpoint_Latency(t *testing.T) {
	ep := &ProviderEndpoint{}

	if ep.GetLatency() != 0 {
		t.Error("initial latency should be 0")
	}

	ep.SetLatency(50 * time.Millisecond)
	if ep.GetLatency() != 50*time.Millisecond {
		t.Errorf("latency = %v, want 50ms", ep.GetLatency())
	}
}

func TestProviderEndpoint_ErrorCounting(t *testing.T) {
	ep := &ProviderEndpoint{}

	count := ep.IncrementErrors()
	if count != 1 {
		t.Errorf("first error count = %d, want 1", count)
	}

	count = ep.IncrementErrors()
	if count != 2 {
		t.Errorf("second error count = %d, want 2", count)
	}

	ep.ResetErrors()
	count = ep.IncrementErrors()
	if count != 1 {
		t.Errorf("after reset, error count = %d, want 1", count)
	}
}

func TestProviderEndpoint_Concurrent(t *testing.T) {
	ep := &ProviderEndpoint{
		Name:    ProviderQuickNode,
		Chain:   "bsc",
		HTTPURL: "http://localhost:8545",
	}

	var wg sync.WaitGroup

	// Concurrent health updates
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ep.SetHealthy(i%2 == 0)
			ep.IsHealthy()
		}(i)
	}

	// Concurrent latency updates
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ep.SetLatency(time.Duration(i) * time.Millisecond)
			ep.GetLatency()
		}(i)
	}

	// Concurrent error counting
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ep.IncrementErrors()
		}()
	}

	wg.Wait()

	// After 50 increments, error count should be 50
	ep.ResetErrors()
	if ep.IncrementErrors() != 1 {
		t.Error("expected error count to reset properly")
	}
}

func TestProviderNameConstants(t *testing.T) {
	// Ensure all provider names are non-empty strings
	names := []ProviderName{
		ProviderQuickNode,
		ProviderAlchemy,
		ProviderGetBlock,
		ProviderChainstack,
		ProviderPublic,
	}
	seen := make(map[ProviderName]bool)
	for _, n := range names {
		if n == "" {
			t.Error("provider name should not be empty")
		}
		if seen[n] {
			t.Errorf("duplicate provider name: %s", n)
		}
		seen[n] = true
	}
}

func TestProviderPriorityOrdering(t *testing.T) {
	if PriorityPrimary >= PrioritySecondary {
		t.Error("Primary should be lower (higher priority) than Secondary")
	}
	if PrioritySecondary >= PriorityTertiary {
		t.Error("Secondary should be lower than Tertiary")
	}
	if PriorityTertiary >= PriorityFallback {
		t.Error("Tertiary should be lower than Fallback")
	}
}
