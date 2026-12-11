package brain

import (
	"fmt"
	"sync"
	"time"

	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
)

// ApoptosisEngine handles the death of neural nodes
// Nodes die when:
// 1. LifeForce drops below threshold (inactivity)
// 2. Confidence drops below threshold (too many failures)
// 3. They become disconnected from the main topology
// 4. Their underlying pool/token becomes inactive or honeypot
type ApoptosisEngine struct {
	nodes       *NodeManager
	connections *ConnectionManager
	config      *ApoptosisConfig

	// Death statistics
	totalDeaths         int64
	lifeForceDeaths     int64
	confidenceDeaths    int64
	disconnectionDeaths int64
	honeypotDeaths      int64
	lastDeathTime       time.Time

	// Nodes pending death (grace period)
	pendingDeaths map[string]time.Time

	mu sync.RWMutex
}

// ApoptosisConfig holds apoptosis parameters
type ApoptosisConfig struct {
	// Thresholds
	MinLifeForce   float64 `json:"min_life_force"`  // Below this = death candidate
	MinConfidence  float64 `json:"min_confidence"`  // Below this after N trades = death
	MinConnections int     `json:"min_connections"` // Disconnected nodes die

	// Grace periods
	LifeForceGracePeriod time.Duration `json:"life_force_grace_period"` // Time before death
	InactivityPeriod     time.Duration `json:"inactivity_period"`       // Time without activity = death

	// Protection
	MinNodeAge           time.Duration `json:"min_node_age"`            // Don't kill young nodes
	MinTradesBeforeDeath int           `json:"min_trades_before_death"` // Need N trades before confidence death
	ProtectedNodes       []string      `json:"protected_nodes"`         // Node IDs that can't die

	// Cleanup settings
	MaxDeathsPerCycle int           `json:"max_deaths_per_cycle"` // Prevent mass extinction
	CleanupInterval   time.Duration `json:"cleanup_interval"`
}

// DefaultApoptosisConfig returns default settings
func DefaultApoptosisConfig() *ApoptosisConfig {
	al := limits.Get().Brain.Apoptosis
	return &ApoptosisConfig{
		MinLifeForce:         al.MinLifeForce,
		MinConfidence:        al.MinConfidence,
		MinConnections:       al.MinConnections,
		LifeForceGracePeriod: al.LifeForceGracePeriod,
		InactivityPeriod:     al.InactivityPeriod,
		MinNodeAge:           al.MinNodeAge,
		MinTradesBeforeDeath: al.MinTradesBeforeDeath,
		ProtectedNodes:       []string{},
		MaxDeathsPerCycle:    al.MaxDeathsPerCycle,
		CleanupInterval:      al.CleanupInterval,
	}
}

// NewApoptosisEngine creates a new apoptosis engine
func NewApoptosisEngine(nodes *NodeManager, connections *ConnectionManager, config *ApoptosisConfig) *ApoptosisEngine {
	if config == nil {
		config = DefaultApoptosisConfig()
	}

	return &ApoptosisEngine{
		nodes:         nodes,
		connections:   connections,
		config:        config,
		pendingDeaths: make(map[string]time.Time),
	}
}

// RunApoptosisCheck identifies and marks nodes for death
func (ae *ApoptosisEngine) RunApoptosisCheck() []string {
	ae.mu.Lock()
	defer ae.mu.Unlock()

	var candidates []string

	allNodes := ae.nodes.GetAllNodes()

	for _, node := range allNodes {
		// Skip protected nodes
		if ae.isProtected(node.ID) {
			continue
		}

		// Skip young nodes
		if time.Since(node.CreatedAt) < ae.config.MinNodeAge {
			continue
		}

		node.mu.RLock()
		lifeForce := node.LifeForce
		confidence := node.Confidence
		tradeCount := node.TradeCount
		lastUpdate := node.LastUpdateTime
		node.mu.RUnlock()

		deathReason := ""

		// Check life force threshold
		if lifeForce < ae.config.MinLifeForce {
			deathReason = "low_life_force"
		}

		// Check confidence threshold (only after enough trades)
		if tradeCount >= ae.config.MinTradesBeforeDeath && confidence < ae.config.MinConfidence {
			deathReason = "low_confidence"
		}

		// Check inactivity
		if time.Since(lastUpdate) > ae.config.InactivityPeriod {
			deathReason = "inactivity"
		}

		// Check connections
		outgoing := ae.connections.GetOutgoingConnections(node.ID)
		incoming := ae.connections.GetIncomingConnections(node.ID)
		if len(outgoing)+len(incoming) < ae.config.MinConnections {
			deathReason = "disconnection"
		}

		if deathReason != "" {
			// Add to pending deaths if not already
			if _, exists := ae.pendingDeaths[node.ID]; !exists {
				ae.pendingDeaths[node.ID] = time.Now()
				logger.Debug("Node marked for death",
					logger.String("node_id", node.ID),
					logger.String("reason", deathReason),
					logger.Float64("life_force", lifeForce),
					logger.Float64("confidence", confidence),
				)
			}
			candidates = append(candidates, node.ID)
		} else {
			// Remove from pending deaths if recovered
			if _, exists := ae.pendingDeaths[node.ID]; exists {
				delete(ae.pendingDeaths, node.ID)
				logger.Debug("Node recovered from pending death",
					logger.String("node_id", node.ID),
				)
			}
		}
	}

	return candidates
}

// ExecutePendingDeaths kills nodes that have been pending long enough
func (ae *ApoptosisEngine) ExecutePendingDeaths() int {
	ae.mu.Lock()
	defer ae.mu.Unlock()

	deathsThisCycle := 0
	now := time.Now()
	toDelete := make([]string, 0)

	for nodeID, markedTime := range ae.pendingDeaths {
		if deathsThisCycle >= ae.config.MaxDeathsPerCycle {
			break
		}

		// Check if grace period has passed
		if now.Sub(markedTime) < ae.config.LifeForceGracePeriod {
			continue
		}

		// Get node for logging
		node := ae.nodes.GetNode(nodeID)
		if node == nil {
			// Already dead, clean up
			toDelete = append(toDelete, nodeID)
			continue
		}

		// Determine death reason
		deathReason := ae.determineDeathReason(node)

		// Remove connections first
		removedConns := ae.connections.RemoveConnectionsByNode(nodeID)

		// Remove node (wrap error with context)
		if err := ae.nodes.RemoveNode(nodeID); err != nil {
			wrappedErr := fmt.Errorf("apoptosis: failed to remove node %s (reason: %s, removed %d connections): %w",
				nodeID, deathReason, removedConns, err)
			logger.Error("Apoptosis node removal failed",
				logger.String("node_id", nodeID),
				logger.String("death_reason", deathReason),
				logger.Int("removed_connections", removedConns),
				logger.Err(wrappedErr),
			)
			continue
		}

		// Update statistics
		ae.totalDeaths++
		switch deathReason {
		case "low_life_force":
			ae.lifeForceDeaths++
		case "low_confidence":
			ae.confidenceDeaths++
		case "disconnection":
			ae.disconnectionDeaths++
		case "honeypot":
			ae.honeypotDeaths++
		}

		ae.lastDeathTime = now
		toDelete = append(toDelete, nodeID)
		deathsThisCycle++

		logger.Info("Node died (apoptosis)",
			logger.String("node_id", nodeID),
			logger.String("reason", deathReason),
			logger.String("chain", node.Chain),
			logger.String("address", node.Address),
			logger.Int("connections_removed", removedConns),
			logger.String("age", time.Since(node.CreatedAt).String()),
		)
	}

	// Clean up pending deaths
	for _, nodeID := range toDelete {
		delete(ae.pendingDeaths, nodeID)
	}

	return deathsThisCycle
}

// KillNode forcefully kills a node (e.g., honeypot detected)
func (ae *ApoptosisEngine) KillNode(nodeID string, reason string) error {
	ae.mu.Lock()
	defer ae.mu.Unlock()

	if ae.isProtected(nodeID) {
		logger.Warn("Attempted to kill protected node",
			logger.String("node_id", nodeID),
			logger.String("reason", reason),
		)
		return nil // Don't kill protected nodes
	}

	node := ae.nodes.GetNode(nodeID)
	if node == nil {
		return nil // Already dead
	}

	// Remove connections
	removedConns := ae.connections.RemoveConnectionsByNode(nodeID)

	// Remove node
	if err := ae.nodes.RemoveNode(nodeID); err != nil {
		return err
	}

	// Update statistics
	ae.totalDeaths++
	if reason == "honeypot" {
		ae.honeypotDeaths++
	}
	ae.lastDeathTime = time.Now()

	// Remove from pending deaths
	delete(ae.pendingDeaths, nodeID)

	logger.Info("Node forcefully killed",
		logger.String("node_id", nodeID),
		logger.String("reason", reason),
		logger.Int("connections_removed", removedConns),
	)

	return nil
}

// KillHoneypotNodes kills all nodes associated with honeypot tokens
func (ae *ApoptosisEngine) KillHoneypotNodes(tokenAddresses []string) int {
	killed := 0

	for _, tokenAddr := range tokenAddresses {
		nodes := ae.nodes.GetNodesByToken(tokenAddr)
		for _, node := range nodes {
			if err := ae.KillNode(node.ID, "honeypot"); err == nil {
				killed++
			}
		}
	}

	return killed
}

// determineDeathReason analyzes why a node is dying
func (ae *ApoptosisEngine) determineDeathReason(node *Node) string {
	node.mu.RLock()
	defer node.mu.RUnlock()

	if node.LifeForce < ae.config.MinLifeForce {
		return "low_life_force"
	}
	if node.TradeCount >= ae.config.MinTradesBeforeDeath && node.Confidence < ae.config.MinConfidence {
		return "low_confidence"
	}
	if time.Since(node.LastUpdateTime) > ae.config.InactivityPeriod {
		return "inactivity"
	}
	return "disconnection"
}

// isProtected checks if a node is protected from death
func (ae *ApoptosisEngine) isProtected(nodeID string) bool {
	for _, protected := range ae.config.ProtectedNodes {
		if protected == nodeID {
			return true
		}
	}
	return false
}

// AddProtectedNode adds a node to the protected list
func (ae *ApoptosisEngine) AddProtectedNode(nodeID string) {
	ae.mu.Lock()
	defer ae.mu.Unlock()
	ae.config.ProtectedNodes = append(ae.config.ProtectedNodes, nodeID)
}

// RemoveProtectedNode removes a node from the protected list
func (ae *ApoptosisEngine) RemoveProtectedNode(nodeID string) {
	ae.mu.Lock()
	defer ae.mu.Unlock()

	newProtected := make([]string, 0, len(ae.config.ProtectedNodes))
	for _, id := range ae.config.ProtectedNodes {
		if id != nodeID {
			newProtected = append(newProtected, id)
		}
	}
	ae.config.ProtectedNodes = newProtected
}

// GetPendingDeaths returns nodes marked for death
func (ae *ApoptosisEngine) GetPendingDeaths() map[string]time.Time {
	ae.mu.RLock()
	defer ae.mu.RUnlock()

	result := make(map[string]time.Time, len(ae.pendingDeaths))
	for k, v := range ae.pendingDeaths {
		result[k] = v
	}
	return result
}

// GetStats returns apoptosis statistics
func (ae *ApoptosisEngine) GetStats() map[string]interface{} {
	ae.mu.RLock()
	defer ae.mu.RUnlock()

	return map[string]interface{}{
		"total_deaths":          ae.totalDeaths,
		"life_force_deaths":     ae.lifeForceDeaths,
		"confidence_deaths":     ae.confidenceDeaths,
		"disconnection_deaths":  ae.disconnectionDeaths,
		"honeypot_deaths":       ae.honeypotDeaths,
		"pending_deaths":        len(ae.pendingDeaths),
		"last_death_time":       ae.lastDeathTime,
		"protected_nodes_count": len(ae.config.ProtectedNodes),
		"config": map[string]interface{}{
			"min_life_force":       ae.config.MinLifeForce,
			"min_confidence":       ae.config.MinConfidence,
			"grace_period":         ae.config.LifeForceGracePeriod.String(),
			"inactivity_period":    ae.config.InactivityPeriod.String(),
			"max_deaths_per_cycle": ae.config.MaxDeathsPerCycle,
		},
	}
}

// UpdateConfig updates apoptosis configuration
func (ae *ApoptosisEngine) UpdateConfig(config *ApoptosisConfig) {
	ae.mu.Lock()
	defer ae.mu.Unlock()
	ae.config = config
}

// CleanWeakConnections removes connections that are too weak
func (ae *ApoptosisEngine) CleanWeakConnections(threshold float64) int {
	ae.mu.Lock()
	defer ae.mu.Unlock()

	weakConns := ae.connections.GetWeakConnections(threshold)
	removed := 0

	for _, conn := range weakConns {
		// Only remove very old weak connections
		if time.Since(conn.CreatedAt) < 24*time.Hour {
			continue
		}

		if err := ae.connections.RemoveConnection(conn.ID); err == nil {
			removed++
		}
	}

	if removed > 0 {
		logger.Info("Weak connections cleaned",
			logger.Int("removed", removed),
			logger.Float64("threshold", threshold),
		)
	}

	return removed
}
