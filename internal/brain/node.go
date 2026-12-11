package brain

import (
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// NodeManager handles node operations
// BRN-003 LOCK ORDERING: When multiple locks needed, always acquire nm.mu before node.mu.
type NodeManager struct {
	nodes     map[string]*Node // ID (UUID) -> Node
	byAddress map[string]*Node // "chain:address" -> Node (dedup index)
	byType    map[NodeType]map[string]*Node
	byChain   map[string]map[string]*Node
	byToken   map[string]map[string]*Node // token address -> nodes containing this token
	byDEX     map[string]map[string]*Node
	mu        sync.RWMutex
}

// NewNodeManager creates a new node manager
func NewNodeManager() *NodeManager {
	return &NodeManager{
		nodes:     make(map[string]*Node),
		byAddress: make(map[string]*Node),
		byType:    make(map[NodeType]map[string]*Node),
		byChain:   make(map[string]map[string]*Node),
		byToken:   make(map[string]map[string]*Node),
		byDEX:     make(map[string]map[string]*Node),
	}
}

// CreateNode creates a new neural node
// Uses byAddress dedup index (chain:address -> Node) instead of
// checking UUID-indexed nodes map. Previous code checked nm.nodes[chain:address]
// but nm.nodes is keyed by UUID, so the check ALWAYS passed, creating unlimited duplicates.
func (nm *NodeManager) CreateNode(nodeType NodeType, chain, address, dex, token0, token1 string, reason string) (*Node, error) {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	// Check if node already exists for this address on this chain using dedup index
	existingKey := fmt.Sprintf("%s:%s", chain, address)
	if existing, exists := nm.byAddress[existingKey]; exists {
		return existing, fmt.Errorf("node already exists for %s", existingKey)
	}

	node := &Node{
		ID:             uuid.New().String(),
		Type:           nodeType,
		Address:        address,
		Chain:          chain,
		DEX:            dex,
		Token0:         token0,
		Token1:         token1,
		LifeForce:      1.0, // Start with full life force
		Confidence:     0.5, // Neutral confidence
		Activity:       0.0,
		TradeCount:     0,
		SuccessCount:   0,
		FailCount:      0,
		TotalProfit:    decimal.Zero,
		TotalLoss:      decimal.Zero,
		AvgProfitPct:   decimal.Zero,
		CreatedAt:      time.Now(),
		CreatedReason:  reason,
		LastUpdateTime: time.Now(),
	}

	// Add to main index
	nm.nodes[node.ID] = node

	// Add to dedup index
	nm.byAddress[existingKey] = node

	// Add to type index
	if nm.byType[nodeType] == nil {
		nm.byType[nodeType] = make(map[string]*Node)
	}
	nm.byType[nodeType][node.ID] = node

	// Add to chain index
	if nm.byChain[chain] == nil {
		nm.byChain[chain] = make(map[string]*Node)
	}
	nm.byChain[chain][node.ID] = node

	// Add to token indexes (for pool nodes)
	if token0 != "" {
		if nm.byToken[token0] == nil {
			nm.byToken[token0] = make(map[string]*Node)
		}
		nm.byToken[token0][node.ID] = node
	}
	if token1 != "" {
		if nm.byToken[token1] == nil {
			nm.byToken[token1] = make(map[string]*Node)
		}
		nm.byToken[token1][node.ID] = node
	}

	// Add to DEX index
	if dex != "" {
		if nm.byDEX[dex] == nil {
			nm.byDEX[dex] = make(map[string]*Node)
		}
		nm.byDEX[dex][node.ID] = node
	}

	return node, nil
}

// GetNode retrieves a node by ID
func (nm *NodeManager) GetNode(id string) *Node {
	nm.mu.RLock()
	defer nm.mu.RUnlock()
	return nm.nodes[id]
}

// GetNodesByType returns all nodes of a specific type
func (nm *NodeManager) GetNodesByType(nodeType NodeType) []*Node {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	typeMap := nm.byType[nodeType]
	if typeMap == nil {
		return nil
	}

	result := make([]*Node, 0, len(typeMap))
	for _, node := range typeMap {
		result = append(result, node)
	}
	return result
}

// GetNodesByChain returns all nodes for a specific blockchain
func (nm *NodeManager) GetNodesByChain(chain string) []*Node {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	chainMap := nm.byChain[chain]
	if chainMap == nil {
		return nil
	}

	result := make([]*Node, 0, len(chainMap))
	for _, node := range chainMap {
		result = append(result, node)
	}
	return result
}

// GetNodesByToken returns all pool nodes containing a specific token
func (nm *NodeManager) GetNodesByToken(tokenAddress string) []*Node {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	tokenMap := nm.byToken[tokenAddress]
	if tokenMap == nil {
		return nil
	}

	result := make([]*Node, 0, len(tokenMap))
	for _, node := range tokenMap {
		result = append(result, node)
	}
	return result
}

// GetNodesByDEX returns all nodes for a specific DEX
func (nm *NodeManager) GetNodesByDEX(dex string) []*Node {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	dexMap := nm.byDEX[dex]
	if dexMap == nil {
		return nil
	}

	result := make([]*Node, 0, len(dexMap))
	for _, node := range dexMap {
		result = append(result, node)
	}
	return result
}

// GetConnectedPools returns pools that share a token with the given pool
func (nm *NodeManager) GetConnectedPools(poolNode *Node) []*Node {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	connected := make(map[string]*Node)

	// Find pools with token0
	if poolNode.Token0 != "" {
		for id, node := range nm.byToken[poolNode.Token0] {
			if id != poolNode.ID && node.Type == NodeTypePool {
				connected[id] = node
			}
		}
	}

	// Find pools with token1
	if poolNode.Token1 != "" {
		for id, node := range nm.byToken[poolNode.Token1] {
			if id != poolNode.ID && node.Type == NodeTypePool {
				connected[id] = node
			}
		}
	}

	result := make([]*Node, 0, len(connected))
	for _, node := range connected {
		result = append(result, node)
	}
	return result
}

// UpdateNodeActivity updates a node's activity and life force
func (nm *NodeManager) UpdateNodeActivity(nodeID string, activityDelta float64) error {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	node, exists := nm.nodes[nodeID]
	if !exists {
		return fmt.Errorf("node %s not found", nodeID)
	}

	node.mu.Lock()
	defer node.mu.Unlock()

	// Update activity (bounded 0-1)
	node.Activity = clamp(node.Activity+activityDelta, 0, 1)

	// Activity increases life force
	if activityDelta > 0 {
		node.LifeForce = clamp(node.LifeForce+activityDelta*0.1, 0, 1)
	}

	node.LastUpdateTime = time.Now()
	return nil
}

// RecordTradeResult updates node stats after a trade
func (nm *NodeManager) RecordTradeResult(nodeID string, success bool, profitPct decimal.Decimal, profitUSD decimal.Decimal) error {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	node, exists := nm.nodes[nodeID]
	if !exists {
		return fmt.Errorf("node %s not found", nodeID)
	}

	node.mu.Lock()
	defer node.mu.Unlock()

	node.TradeCount++
	if success {
		node.SuccessCount++
		node.TotalProfit = node.TotalProfit.Add(profitUSD)
		// Increase confidence on success
		node.Confidence = clamp(node.Confidence+0.05, 0, 1)
		// Successful trade increases life force
		node.LifeForce = clamp(node.LifeForce+0.1, 0, 1)
	} else {
		node.FailCount++
		node.TotalLoss = node.TotalLoss.Add(profitUSD.Abs())
		// Decrease confidence on failure
		node.Confidence = clamp(node.Confidence-0.1, 0, 1)
		// Failed trade decreases life force
		node.LifeForce = clamp(node.LifeForce-0.05, 0, 1)
	}

	// Update average profit percentage
	// Use decimal arithmetic instead of float64 for financial calculations
	if node.TradeCount > 0 {
		prevCount := decimal.NewFromInt(int64(node.TradeCount - 1))
		totalCount := decimal.NewFromInt(int64(node.TradeCount))
		node.AvgProfitPct = node.AvgProfitPct.Mul(prevCount).Add(profitPct).Div(totalCount)
	}

	node.LastTradeTime = time.Now()
	node.LastUpdateTime = time.Now()

	return nil
}

// UpdateNodeConfidence updates the confidence score for a node
func (nm *NodeManager) UpdateNodeConfidence(nodeID string, confidenceDelta float64) error {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	node, exists := nm.nodes[nodeID]
	if !exists {
		return fmt.Errorf("node %s not found", nodeID)
	}

	node.mu.Lock()
	defer node.mu.Unlock()

	// Update confidence (bounded 0-1)
	node.Confidence = clamp(node.Confidence+confidenceDelta, 0, 1)
	node.LastUpdateTime = time.Now()
	return nil
}

// ApplyDecay applies time-based decay to all nodes
func (nm *NodeManager) ApplyDecay(decayRate float64) {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	for _, node := range nm.nodes {
		node.mu.Lock()

		// Decay life force based on time since last activity
		timeSinceActivity := time.Since(node.LastUpdateTime).Hours()
		decay := decayRate * timeSinceActivity / 24 // Daily decay rate

		node.LifeForce = clamp(node.LifeForce-decay, 0, 1)

		// Activity also decays
		node.Activity = clamp(node.Activity*0.95, 0, 1)

		node.mu.Unlock()
	}
}

// GetDyingNodes returns nodes with life force below threshold
func (nm *NodeManager) GetDyingNodes(threshold float64) []*Node {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	var dying []*Node
	for _, node := range nm.nodes {
		node.mu.RLock()
		if node.LifeForce < threshold {
			dying = append(dying, node)
		}
		node.mu.RUnlock()
	}
	return dying
}

// GetActiveNodes returns nodes with activity above threshold
func (nm *NodeManager) GetActiveNodes(threshold float64) []*Node {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	var active []*Node
	for _, node := range nm.nodes {
		node.mu.RLock()
		if node.Activity > threshold {
			active = append(active, node)
		}
		node.mu.RUnlock()
	}
	return active
}

// RemoveNode removes a node from all indexes
func (nm *NodeManager) RemoveNode(nodeID string) error {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	node, exists := nm.nodes[nodeID]
	if !exists {
		return fmt.Errorf("node %s not found", nodeID)
	}

	// Remove from all indexes
	delete(nm.nodes, nodeID)

	// Remove from dedup index
	addrKey := fmt.Sprintf("%s:%s", node.Chain, node.Address)
	delete(nm.byAddress, addrKey)

	if nm.byType[node.Type] != nil {
		delete(nm.byType[node.Type], nodeID)
	}
	if nm.byChain[node.Chain] != nil {
		delete(nm.byChain[node.Chain], nodeID)
	}
	if node.Token0 != "" && nm.byToken[node.Token0] != nil {
		delete(nm.byToken[node.Token0], nodeID)
	}
	if node.Token1 != "" && nm.byToken[node.Token1] != nil {
		delete(nm.byToken[node.Token1], nodeID)
	}
	if node.DEX != "" && nm.byDEX[node.DEX] != nil {
		delete(nm.byDEX[node.DEX], nodeID)
	}

	return nil
}

// GetStats returns node statistics
func (nm *NodeManager) GetStats() map[string]interface{} {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	totalNodes := len(nm.nodes)
	activeCount := 0
	healthyCount := 0
	dyingCount := 0
	var totalProfit decimal.Decimal
	var totalLoss decimal.Decimal

	for _, node := range nm.nodes {
		node.mu.RLock()
		if node.Activity > 0.1 {
			activeCount++
		}
		if node.LifeForce > 0.5 {
			healthyCount++
		}
		if node.LifeForce < 0.2 {
			dyingCount++
		}
		totalProfit = totalProfit.Add(node.TotalProfit)
		totalLoss = totalLoss.Add(node.TotalLoss)
		node.mu.RUnlock()
	}

	byTypeCount := make(map[string]int)
	for nodeType, nodes := range nm.byType {
		byTypeCount[string(nodeType)] = len(nodes)
	}

	byChainCount := make(map[string]int)
	for chain, nodes := range nm.byChain {
		byChainCount[chain] = len(nodes)
	}

	return map[string]interface{}{
		"total_nodes":   totalNodes,
		"active_nodes":  activeCount,
		"healthy_nodes": healthyCount,
		"dying_nodes":   dyingCount,
		"by_type":       byTypeCount,
		"by_chain":      byChainCount,
		"total_profit":  totalProfit.String(),
		"total_loss":    totalLoss.String(),
		"net_profit":    totalProfit.Sub(totalLoss).String(),
	}
}

// Count returns total node count
func (nm *NodeManager) Count() int {
	nm.mu.RLock()
	defer nm.mu.RUnlock()
	return len(nm.nodes)
}

// GetAllNodes returns all nodes (for serialization)
func (nm *NodeManager) GetAllNodes() []*Node {
	nm.mu.RLock()
	defer nm.mu.RUnlock()

	result := make([]*Node, 0, len(nm.nodes))
	for _, node := range nm.nodes {
		result = append(result, node)
	}
	return result
}

// clamp restricts a value to a range
func clamp(value, min, max float64) float64 {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}
