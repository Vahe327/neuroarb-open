package streaming

import (
	"context"
	"fmt"
	"sync"
	"time"

	"neuroarb/internal/provider"
	"neuroarb/pkg/logger"

	"go.uber.org/zap"
)

// StreamManager manages QuickNode Streams for all configured chains.
type StreamManager struct {
	streams map[string]*QuickNodeStream
	handler StreamHandler
	mu      sync.RWMutex
	ctx     context.Context
	cancel  context.CancelFunc

	reconnectInterval    time.Duration
	maxReconnectAttempts int
}

// NewStreamManager creates a new StreamManager.
func NewStreamManager(
	ctx context.Context,
	handler StreamHandler,
	reconnectInterval time.Duration,
	maxReconnectAttempts int,
) *StreamManager {
	childCtx, cancel := context.WithCancel(ctx)
	return &StreamManager{
		streams:              make(map[string]*QuickNodeStream),
		handler:              handler,
		ctx:                  childCtx,
		cancel:               cancel,
		reconnectInterval:    reconnectInterval,
		maxReconnectAttempts: maxReconnectAttempts,
	}
}

// StartChain starts a QuickNode Stream for a specific chain.
// streamID and token are loaded from environment variables via provider.GetStreamConfig().
func (m *StreamManager) StartChain(chainName string) error {
	streamID, token := provider.GetStreamConfig(chainName)
	if streamID == "" || token == "" {
		return fmt.Errorf("no stream config for chain %s (QUICKNODE_STREAM_%s_ID/TOKEN not set)", chainName, chainName)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.streams[chainName]; exists {
		return fmt.Errorf("stream already running for chain %s", chainName)
	}

	stream := NewQuickNodeStream(
		m.ctx,
		chainName,
		streamID,
		token,
		m.handler,
		m.reconnectInterval,
		m.maxReconnectAttempts,
	)

	if err := stream.Start(); err != nil {
		return fmt.Errorf("start stream for %s: %w", chainName, err)
	}

	m.streams[chainName] = stream

	logger.Info("Stream started for chain",
		zap.String("chain", chainName),
	)

	return nil
}

// StopChain stops the stream for a specific chain.
func (m *StreamManager) StopChain(chainName string) {
	m.mu.Lock()
	stream, ok := m.streams[chainName]
	if ok {
		delete(m.streams, chainName)
	}
	m.mu.Unlock()

	if ok {
		stream.Stop()
		logger.Info("Stream stopped for chain",
			zap.String("chain", chainName),
		)
	}
}

// StartAllConfigured starts streams for all chains that have stream config in env vars.
func (m *StreamManager) StartAllConfigured(chainNames []string) {
	for _, chain := range chainNames {
		streamID, token := provider.GetStreamConfig(chain)
		if streamID == "" || token == "" {
			continue
		}

		if err := m.StartChain(chain); err != nil {
			logger.Warn("Failed to start stream, falling back to polling/WS",
				zap.String("chain", chain),
				zap.Error(err),
			)
		}
	}
}

// IsStreaming returns true if a chain has an active stream.
func (m *StreamManager) IsStreaming(chainName string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.streams[chainName]
	return ok
}

// GetStats returns statistics for all active streams.
func (m *StreamManager) GetStats() map[string]StreamStats {
	m.mu.RLock()
	defer m.mu.RUnlock()

	stats := make(map[string]StreamStats, len(m.streams))
	for name, stream := range m.streams {
		stats[name] = stream.GetStats()
	}
	return stats
}

// GetActiveChains returns the names of chains with active streams.
func (m *StreamManager) GetActiveChains() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	chains := make([]string, 0, len(m.streams))
	for name := range m.streams {
		chains = append(chains, name)
	}
	return chains
}

// Close stops all streams and shuts down the manager.
func (m *StreamManager) Close() {
	m.cancel()

	m.mu.Lock()
	defer m.mu.Unlock()

	for name, stream := range m.streams {
		stream.Stop()
		logger.Info("Stream closed",
			zap.String("chain", name),
		)
	}
	m.streams = make(map[string]*QuickNodeStream)

	logger.Info("StreamManager closed")
}
