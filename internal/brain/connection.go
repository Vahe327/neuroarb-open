package brain

import (
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ConnectionManager handles synaptic connections between nodes
type ConnectionManager struct {
	connections map[string]*Connection            // ID -> Connection
	bySource    map[string]map[string]*Connection // sourceID -> connectionID -> Connection
	byTarget    map[string]map[string]*Connection // targetID -> connectionID -> Connection
	byPair      map[string]*Connection            // "sourceID:targetID" -> Connection
	mu          sync.RWMutex
}

// NewConnectionManager creates a new connection manager
func NewConnectionManager() *ConnectionManager {
	return &ConnectionManager{
		connections: make(map[string]*Connection),
		bySource:    make(map[string]map[string]*Connection),
		byTarget:    make(map[string]map[string]*Connection),
		byPair:      make(map[string]*Connection),
	}
}

// CreateConnection creates a new connection between two nodes
func (cm *ConnectionManager) CreateConnection(sourceID, targetID string, initialWeight float64) (*Connection, error) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	// Check if connection already exists
	pairKey := cm.pairKey(sourceID, targetID)
	if existing, exists := cm.byPair[pairKey]; exists {
		return existing, nil // Return existing connection
	}

	conn := &Connection{
		ID:              uuid.New().String(),
		SourceID:        sourceID,
		TargetID:        targetID,
		Weight:          clamp(initialWeight, -1, 1),
		Strength:        0.5, // Start with neutral strength
		ActivationCount: 0,
		SuccessCount:    0,
		FailCount:       0,
		LTPCount:        0,
		LTDCount:        0,
		CreatedAt:       time.Now(),
	}

	// Add to main index
	cm.connections[conn.ID] = conn

	// Add to source index
	if cm.bySource[sourceID] == nil {
		cm.bySource[sourceID] = make(map[string]*Connection)
	}
	cm.bySource[sourceID][conn.ID] = conn

	// Add to target index
	if cm.byTarget[targetID] == nil {
		cm.byTarget[targetID] = make(map[string]*Connection)
	}
	cm.byTarget[targetID][conn.ID] = conn

	// Add to pair index
	cm.byPair[pairKey] = conn

	return conn, nil
}

// GetConnection retrieves a connection by ID
func (cm *ConnectionManager) GetConnection(id string) *Connection {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return cm.connections[id]
}

// GetConnectionByPair retrieves a connection by source and target node IDs
func (cm *ConnectionManager) GetConnectionByPair(sourceID, targetID string) *Connection {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return cm.byPair[cm.pairKey(sourceID, targetID)]
}

// GetOutgoingConnections returns all connections from a source node
func (cm *ConnectionManager) GetOutgoingConnections(sourceID string) []*Connection {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	sourceMap := cm.bySource[sourceID]
	if sourceMap == nil {
		return nil
	}

	result := make([]*Connection, 0, len(sourceMap))
	for _, conn := range sourceMap {
		result = append(result, conn)
	}
	return result
}

// GetIncomingConnections returns all connections to a target node
func (cm *ConnectionManager) GetIncomingConnections(targetID string) []*Connection {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	targetMap := cm.byTarget[targetID]
	if targetMap == nil {
		return nil
	}

	result := make([]*Connection, 0, len(targetMap))
	for _, conn := range targetMap {
		result = append(result, conn)
	}
	return result
}

// Activate records an activation through a connection
func (cm *ConnectionManager) Activate(connID string, success bool) error {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	conn, exists := cm.connections[connID]
	if !exists {
		return fmt.Errorf("connection %s not found", connID)
	}

	conn.mu.Lock()
	defer conn.mu.Unlock()

	conn.ActivationCount++
	conn.LastActivation = time.Now()

	if success {
		conn.SuccessCount++
	} else {
		conn.FailCount++
	}

	return nil
}

// ApplyLTP applies Long-Term Potentiation (strengthening) to a connection
func (cm *ConnectionManager) ApplyLTP(connID string, amount float64) error {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	conn, exists := cm.connections[connID]
	if !exists {
		return fmt.Errorf("connection %s not found", connID)
	}

	conn.mu.Lock()
	defer conn.mu.Unlock()

	// Increase weight (bounded)
	conn.Weight = clamp(conn.Weight+amount, -1, 1)
	// Increase strength
	conn.Strength = clamp(conn.Strength+amount*0.5, 0, 1)
	conn.LTPCount++

	return nil
}

// ApplyLTD applies Long-Term Depression (weakening) to a connection
func (cm *ConnectionManager) ApplyLTD(connID string, amount float64) error {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	conn, exists := cm.connections[connID]
	if !exists {
		return fmt.Errorf("connection %s not found", connID)
	}

	conn.mu.Lock()
	defer conn.mu.Unlock()

	// Decrease weight (bounded)
	conn.Weight = clamp(conn.Weight-amount, -1, 1)
	// Decrease strength
	conn.Strength = clamp(conn.Strength-amount*0.5, 0, 1)
	conn.LTDCount++

	return nil
}

// ApplyDecay applies time-based decay to all connections
func (cm *ConnectionManager) ApplyDecay(decayRate float64) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	for _, conn := range cm.connections {
		conn.mu.Lock()

		// Decay strength based on time since last activation
		if !conn.LastActivation.IsZero() {
			timeSinceActivation := time.Since(conn.LastActivation).Hours()
			decay := decayRate * timeSinceActivation / 24 // Daily decay rate

			conn.Strength = clamp(conn.Strength-decay, 0, 1)

			// Weight decays towards zero
			if conn.Weight > 0 {
				conn.Weight = clamp(conn.Weight-decay*0.1, 0, 1)
			} else if conn.Weight < 0 {
				conn.Weight = clamp(conn.Weight+decay*0.1, -1, 0)
			}
		}

		conn.mu.Unlock()
	}
}

// GetWeakConnections returns connections with strength below threshold
func (cm *ConnectionManager) GetWeakConnections(threshold float64) []*Connection {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	var weak []*Connection
	for _, conn := range cm.connections {
		conn.mu.RLock()
		if conn.Strength < threshold {
			weak = append(weak, conn)
		}
		conn.mu.RUnlock()
	}
	return weak
}

// GetStrongConnections returns connections with strength above threshold
func (cm *ConnectionManager) GetStrongConnections(threshold float64) []*Connection {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	var strong []*Connection
	for _, conn := range cm.connections {
		conn.mu.RLock()
		if conn.Strength > threshold {
			strong = append(strong, conn)
		}
		conn.mu.RUnlock()
	}
	return strong
}

// RemoveConnection removes a connection from all indexes
func (cm *ConnectionManager) RemoveConnection(connID string) error {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	conn, exists := cm.connections[connID]
	if !exists {
		return fmt.Errorf("connection %s not found", connID)
	}

	// Remove from all indexes
	delete(cm.connections, connID)

	if cm.bySource[conn.SourceID] != nil {
		delete(cm.bySource[conn.SourceID], connID)
	}
	if cm.byTarget[conn.TargetID] != nil {
		delete(cm.byTarget[conn.TargetID], connID)
	}

	pairKey := cm.pairKey(conn.SourceID, conn.TargetID)
	delete(cm.byPair, pairKey)

	return nil
}

// RemoveConnectionsByNode removes all connections involving a node
func (cm *ConnectionManager) RemoveConnectionsByNode(nodeID string) int {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	toRemove := make([]string, 0)

	// Find connections where node is source or target
	for connID, conn := range cm.connections {
		if conn.SourceID == nodeID || conn.TargetID == nodeID {
			toRemove = append(toRemove, connID)
		}
	}

	// Remove them
	for _, connID := range toRemove {
		conn := cm.connections[connID]
		delete(cm.connections, connID)

		if cm.bySource[conn.SourceID] != nil {
			delete(cm.bySource[conn.SourceID], connID)
		}
		if cm.byTarget[conn.TargetID] != nil {
			delete(cm.byTarget[conn.TargetID], connID)
		}

		pairKey := cm.pairKey(conn.SourceID, conn.TargetID)
		delete(cm.byPair, pairKey)
	}

	return len(toRemove)
}

// GetPathWeight calculates total weight along a path of nodes
func (cm *ConnectionManager) GetPathWeight(nodeIDs []string) float64 {
	if len(nodeIDs) < 2 {
		return 0
	}

	cm.mu.RLock()
	defer cm.mu.RUnlock()

	totalWeight := 0.0
	for i := 0; i < len(nodeIDs)-1; i++ {
		pairKey := cm.pairKey(nodeIDs[i], nodeIDs[i+1])
		if conn, exists := cm.byPair[pairKey]; exists {
			conn.mu.RLock()
			totalWeight += conn.Weight * conn.Strength
			conn.mu.RUnlock()
		}
	}

	return totalWeight / float64(len(nodeIDs)-1)
}

// GetStats returns connection statistics
func (cm *ConnectionManager) GetStats() map[string]interface{} {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	totalConns := len(cm.connections)
	strongCount := 0
	weakCount := 0
	positiveWeight := 0
	negativeWeight := 0
	totalActivations := 0
	totalLTP := 0
	totalLTD := 0

	for _, conn := range cm.connections {
		conn.mu.RLock()
		if conn.Strength > 0.7 {
			strongCount++
		}
		if conn.Strength < 0.3 {
			weakCount++
		}
		if conn.Weight > 0 {
			positiveWeight++
		} else if conn.Weight < 0 {
			negativeWeight++
		}
		totalActivations += conn.ActivationCount
		totalLTP += conn.LTPCount
		totalLTD += conn.LTDCount
		conn.mu.RUnlock()
	}

	return map[string]interface{}{
		"total_connections":  totalConns,
		"strong_connections": strongCount,
		"weak_connections":   weakCount,
		"positive_weight":    positiveWeight,
		"negative_weight":    negativeWeight,
		"total_activations":  totalActivations,
		"total_ltp":          totalLTP,
		"total_ltd":          totalLTD,
	}
}

// Count returns total connection count
func (cm *ConnectionManager) Count() int {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return len(cm.connections)
}

// GetAllConnections returns all connections (for serialization)
func (cm *ConnectionManager) GetAllConnections() []*Connection {
	cm.mu.RLock()
	defer cm.mu.RUnlock()

	result := make([]*Connection, 0, len(cm.connections))
	for _, conn := range cm.connections {
		result = append(result, conn)
	}
	return result
}

// pairKey generates a unique key for a source-target pair
func (cm *ConnectionManager) pairKey(sourceID, targetID string) string {
	return sourceID + ":" + targetID
}
