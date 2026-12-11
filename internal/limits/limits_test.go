package limits

import (
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	l := Defaults()
	if l == nil {
		t.Fatal("Defaults() returned nil")
	}

	// Provider defaults
	if l.Provider.QuickNode.RPS != 25 {
		t.Errorf("QuickNode RPS = %d, want 25", l.Provider.QuickNode.RPS)
	}
	if l.Provider.QuickNode.Burst != 50 {
		t.Errorf("QuickNode Burst = %d, want 50", l.Provider.QuickNode.Burst)
	}
	if l.Provider.Public.RPS != 5 {
		t.Errorf("Public RPS = %d, want 5", l.Provider.Public.RPS)
	}
	if l.Provider.MaxConsecutiveErrors != 5 {
		t.Errorf("MaxConsecutiveErrors = %d, want 5", l.Provider.MaxConsecutiveErrors)
	}

	// RPC Pool
	if l.RPCPool.HealthCheckInterval != 15*time.Second {
		t.Errorf("HealthCheckInterval = %v, want 15s", l.RPCPool.HealthCheckInterval)
	}

	// Scanner
	if l.Scanner.EVM.BatchSize != 200 {
		t.Errorf("EVM BatchSize = %d, want 200", l.Scanner.EVM.BatchSize)
	}
	if l.Scanner.EVM.WorkerCount != 20 {
		t.Errorf("EVM WorkerCount = %d, want 20", l.Scanner.EVM.WorkerCount)
	}
	if l.Scanner.Discovery.MaxPools != 50000 {
		t.Errorf("MaxPools = %d, want 50000", l.Scanner.Discovery.MaxPools)
	}
	if l.Scanner.Channels.PriceUpdates != 2000 {
		t.Errorf("PriceUpdates channel = %d, want 2000", l.Scanner.Channels.PriceUpdates)
	}

	// Brain
	if l.Brain.Core.LearningRate != 0.05 {
		t.Errorf("LearningRate = %f, want 0.05", l.Brain.Core.LearningRate)
	}
	if l.Brain.Core.MaxNodes != 100000 {
		t.Errorf("MaxNodes = %d, want 100000", l.Brain.Core.MaxNodes)
	}
	if l.Brain.Topology.MaxPathLength != 4 {
		t.Errorf("MaxPathLength = %d, want 4", l.Brain.Topology.MaxPathLength)
	}
	if l.Brain.Decision.MaxDailyTrades != 100 {
		t.Errorf("MaxDailyTrades = %d, want 100", l.Brain.Decision.MaxDailyTrades)
	}

	// Detector
	if l.Detector.OpportunityBuffer != 1000 {
		t.Errorf("OpportunityBuffer = %d, want 1000", l.Detector.OpportunityBuffer)
	}

	// Executor
	if l.Executor.DefaultGasLimit != 300000 {
		t.Errorf("DefaultGasLimit = %d, want 300000", l.Executor.DefaultGasLimit)
	}
	if l.Executor.MaxRetries != 3 {
		t.Errorf("MaxRetries = %d, want 3", l.Executor.MaxRetries)
	}

	// Risk
	if l.Risk.ApprovalThreshold != 50 {
		t.Errorf("ApprovalThreshold = %d, want 50", l.Risk.ApprovalThreshold)
	}
	if l.Risk.Penalties.Honeypot != 100 {
		t.Errorf("Honeypot penalty = %d, want 100", l.Risk.Penalties.Honeypot)
	}

	// Security
	if l.Security.BaseSafetyScore != 100 {
		t.Errorf("BaseSafetyScore = %d, want 100", l.Security.BaseSafetyScore)
	}

	// Storage
	if l.Storage.Redis.KeyPrefix != "neuroarb:" {
		t.Errorf("Redis KeyPrefix = %q, want 'neuroarb:'", l.Storage.Redis.KeyPrefix)
	}

	// Trading Hours
	if l.TradingHours.PeakStart != 13 {
		t.Errorf("PeakStart = %d, want 13", l.TradingHours.PeakStart)
	}
}

func TestBlockSkipFor(t *testing.T) {
	l := Defaults()

	tests := []struct {
		chain    string
		expected uint64
	}{
		{"bsc", 5},
		{"arbitrum", 10},
		{"avalanche", 1},
		{"polygon", 3},
		{"unknown_chain", 2}, // falls back to "default"
	}

	for _, tt := range tests {
		t.Run(tt.chain, func(t *testing.T) {
			result := l.Scanner.BlockSkipFor(tt.chain)
			if result != tt.expected {
				t.Errorf("BlockSkipFor(%q) = %d, want %d", tt.chain, result, tt.expected)
			}
		})
	}
}

func TestBlockSkipFor_EmptyMap(t *testing.T) {
	l := &Limits{}
	l.Scanner.EVM.BlockSkip = map[string]uint64{}

	result := l.Scanner.BlockSkipFor("any")
	if result != 2 {
		t.Errorf("BlockSkipFor with empty map = %d, want 2 (hardcoded fallback)", result)
	}
}

func TestDefaultsNonZeroDurations(t *testing.T) {
	l := Defaults()

	// Verify critical durations are not zero
	durations := map[string]time.Duration{
		"Provider.HealthRecoveryInterval": l.Provider.HealthRecoveryInterval,
		"RPCPool.HealthCheckInterval":     l.RPCPool.HealthCheckInterval,
		"RPCPool.ConnectionTimeout":       l.RPCPool.ConnectionTimeout,
		"Scanner.Polling.Interval":        l.Scanner.Polling.Interval,
		"Scanner.Discovery.Interval":      l.Scanner.Discovery.Interval,
		"Executor.TxDeadline":             l.Executor.TxDeadline,
		"Executor.TxTimeout":              l.Executor.TxTimeout,
		"State.MaxPriceAge":               l.State.MaxPriceAge,
		"Security.HTTPTimeout":            l.Security.HTTPTimeout,
		"Storage.Redis.TTL":               l.Storage.Redis.TTL,
	}

	for name, d := range durations {
		if d == 0 {
			t.Errorf("%s = 0, expected non-zero default", name)
		}
	}
}
