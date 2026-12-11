package brain

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
)

// NeurogenesisEngine handles the birth of new neural nodes
// New nodes are born when:
// 1. New pools are discovered with high activity
// 2. Successful paths reveal beneficial intermediate nodes
// 3. Cross-chain opportunities emerge
type NeurogenesisEngine struct {
	nodes       *NodeManager
	connections *ConnectionManager
	config      *NeurogenesisConfig

	// Birth statistics
	totalBirths    int64
	poolNodeBirths int64
	pathNodeBirths int64
	lastBirthTime  time.Time

	// Pending births (batched for efficiency)
	pendingBirths []*PendingBirth

	mu sync.RWMutex
}

// NeurogenesisConfig holds neurogenesis parameters
type NeurogenesisConfig struct {
	// Activity thresholds
	MinActivityForBirth    float64         `json:"min_activity_for_birth"`     // Min activity score to trigger birth
	MinProfitForBirth      decimal.Decimal `json:"min_profit_for_birth"`       // Min profit to justify new node
	MinSuccessRateForBirth float64         `json:"min_success_rate_for_birth"` // Min success rate

	// Limits
	MaxNodesPerHour  int `json:"max_nodes_per_hour"`  // Rate limit for births
	MaxTotalNodes    int `json:"max_total_nodes"`     // Absolute maximum
	MaxNodesPerChain int `json:"max_nodes_per_chain"` // Per-chain limit
	MaxNodesPerDEX   int `json:"max_nodes_per_dex"`   // Per-DEX limit

	// Connection settings
	InitialConnectionWeight float64 `json:"initial_connection_weight"` // Default weight for new connections
	AutoConnectThreshold    float64 `json:"auto_connect_threshold"`    // Connect to nodes with similarity > this

	// Maturity requirements
	RequireProofOfValue bool `json:"require_proof_of_value"` // New node needs demonstrated value
	ProofPeriodHours    int  `json:"proof_period_hours"`     // Hours before permanent acceptance
}

// PendingBirth represents a node waiting to be born
type PendingBirth struct {
	NodeType    NodeType
	Chain       string
	Address     string
	DEX         string
	Token0      string
	Token1      string
	Reason      string
	Priority    float64 // Higher = more urgent
	Activity    float64 // Activity that triggered birth
	Profit      decimal.Decimal
	RequestedAt time.Time
}

// DefaultNeurogenesisConfig returns default settings
func DefaultNeurogenesisConfig() *NeurogenesisConfig {
	nl := limits.Get().Brain.Neurogenesis
	return &NeurogenesisConfig{
		MinActivityForBirth:     nl.MinActivity,
		MinProfitForBirth:       decimal.NewFromFloat(nl.MinProfit),
		MinSuccessRateForBirth:  nl.MinSuccessRate,
		MaxNodesPerHour:         nl.MaxNodesPerHour,
		MaxTotalNodes:           limits.Get().Brain.Core.MaxNodes,
		MaxNodesPerChain:        nl.MaxNodesPerChain,
		MaxNodesPerDEX:          nl.MaxNodesPerDEX,
		InitialConnectionWeight: nl.InitialConnWeight,
		AutoConnectThreshold:    nl.AutoConnectThreshold,
		RequireProofOfValue:     true,
		ProofPeriodHours:        nl.ProofPeriodHours,
	}
}

// NewNeurogenesisEngine creates a new neurogenesis engine
func NewNeurogenesisEngine(nodes *NodeManager, connections *ConnectionManager, config *NeurogenesisConfig) *NeurogenesisEngine {
	if config == nil {
		config = DefaultNeurogenesisConfig()
	}

	return &NeurogenesisEngine{
		nodes:         nodes,
		connections:   connections,
		config:        config,
		pendingBirths: make([]*PendingBirth, 0),
	}
}

// RequestPoolNodeBirth requests birth of a new pool node
func (ne *NeurogenesisEngine) RequestPoolNodeBirth(chain, address, dex, token0, token1 string, activity float64, profit decimal.Decimal, reason string) error {
	ne.mu.Lock()
	defer ne.mu.Unlock()

	// Check if we can birth more nodes
	if ne.nodes.Count() >= ne.config.MaxTotalNodes {
		return fmt.Errorf("max total nodes reached: %d", ne.config.MaxTotalNodes)
	}

	// Check chain limit
	chainNodes := len(ne.nodes.GetNodesByChain(chain))
	if chainNodes >= ne.config.MaxNodesPerChain {
		return fmt.Errorf("max nodes for chain %s reached: %d", chain, ne.config.MaxNodesPerChain)
	}

	// Check DEX limit
	if dex != "" {
		dexNodes := len(ne.nodes.GetNodesByDEX(dex))
		if dexNodes >= ne.config.MaxNodesPerDEX {
			return fmt.Errorf("max nodes for DEX %s reached: %d", dex, ne.config.MaxNodesPerDEX)
		}
	}

	// Check activity threshold
	if activity < ne.config.MinActivityForBirth {
		return fmt.Errorf("activity %.2f below threshold %.2f", activity, ne.config.MinActivityForBirth)
	}

	// Check profit threshold
	if profit.LessThan(ne.config.MinProfitForBirth) {
		return fmt.Errorf("profit %s below threshold %s", profit.String(), ne.config.MinProfitForBirth.String())
	}

	// Calculate priority based on activity and profit
	profitFloat, _ := profit.Float64()
	priority := activity + profitFloat/100 // Higher activity and profit = higher priority

	birth := &PendingBirth{
		NodeType:    NodeTypePool,
		Chain:       chain,
		Address:     address,
		DEX:         dex,
		Token0:      token0,
		Token1:      token1,
		Reason:      reason,
		Priority:    priority,
		Activity:    activity,
		Profit:      profit,
		RequestedAt: time.Now(),
	}

	ne.pendingBirths = append(ne.pendingBirths, birth)

	logger.Debug("Pool node birth requested",
		logger.String("chain", chain),
		logger.String("address", address),
		logger.String("dex", dex),
		logger.Float64("activity", activity),
		logger.String("profit", profit.String()),
		logger.String("reason", reason),
	)

	return nil
}

// RequestPathNodeBirth requests birth of a path optimization node
func (ne *NeurogenesisEngine) RequestPathNodeBirth(chain, pathID string, activity float64, reason string) error {
	ne.mu.Lock()
	defer ne.mu.Unlock()

	if ne.nodes.Count() >= ne.config.MaxTotalNodes {
		return fmt.Errorf("max total nodes reached")
	}

	birth := &PendingBirth{
		NodeType:    NodeTypePath,
		Chain:       chain,
		Address:     pathID,
		Reason:      reason,
		Priority:    activity,
		Activity:    activity,
		RequestedAt: time.Now(),
	}

	ne.pendingBirths = append(ne.pendingBirths, birth)

	return nil
}

// ProcessPendingBirths creates nodes from pending birth requests
// Call this periodically (e.g., every minute)
func (ne *NeurogenesisEngine) ProcessPendingBirths() int {
	ne.mu.Lock()
	defer ne.mu.Unlock()

	if len(ne.pendingBirths) == 0 {
		return 0
	}

	// Sort by priority (highest first)
	ne.sortPendingBirths()

	// Determine how many we can birth this cycle.
	// The neurogenesis loop runs every 5 minutes (not every 1 minute), so
	// dividing by 60 makes the rate 5x slower than intended.
	// Use /12 (60min/5min = 12 cycles per hour) to match the 5-minute interval.
	maxBirths := ne.config.MaxNodesPerHour / 12 // Per 5-minute cycle
	if maxBirths < 1 {
		maxBirths = 1
	}

	birthsThisCycle := 0
	remainingBirths := make([]*PendingBirth, 0)

	for _, birth := range ne.pendingBirths {
		if birthsThisCycle >= maxBirths {
			remainingBirths = append(remainingBirths, birth)
			continue
		}

		// Create the node
		node, err := ne.nodes.CreateNode(
			birth.NodeType,
			birth.Chain,
			birth.Address,
			birth.DEX,
			birth.Token0,
			birth.Token1,
			birth.Reason,
		)

		if err != nil {
			// Node might already exist, skip
			logger.Debug("Failed to create node",
				logger.String("address", birth.Address),
				logger.Err(err),
			)
			continue
		}

		// Set initial activity
		if err := ne.nodes.UpdateNodeActivity(node.ID, birth.Activity); err != nil {
			logger.Debug("Failed to set initial activity",
				logger.String("node_id", node.ID),
				logger.Err(err),
			)
		}

		// Create connections to related nodes
		ne.createInitialConnections(node)

		birthsThisCycle++
		ne.totalBirths++

		switch birth.NodeType {
		case NodeTypePool:
			ne.poolNodeBirths++
		case NodeTypePath:
			ne.pathNodeBirths++
		}

		ne.lastBirthTime = time.Now()

		logger.Info("Node born",
			logger.String("node_id", node.ID),
			logger.String("type", string(birth.NodeType)),
			logger.String("chain", birth.Chain),
			logger.String("address", birth.Address),
			logger.String("reason", birth.Reason),
		)
	}

	ne.pendingBirths = remainingBirths

	return birthsThisCycle
}

// createInitialConnections creates connections from a new node to related nodes
// OPTIMIZED: Limited connections per pool to prevent O(n²) memory explosion
func (ne *NeurogenesisEngine) createInitialConnections(node *Node) {
	// For pool nodes, connect to other pools with shared tokens
	if node.Type == NodeTypePool {
		maxConnsPerPool := limits.Get().Brain.Neurogenesis.MaxConnectionsPerPool
		connectedPools := ne.nodes.GetConnectedPools(node)

		connectionCount := 0
		for _, otherNode := range connectedPools {
			if connectionCount >= maxConnsPerPool {
				break
			}

			// Skip if on different chains (cross-chain connections are special)
			if otherNode.Chain != node.Chain {
				continue
			}

			// Create bidirectional connections
			conn1, err := ne.connections.CreateConnection(node.ID, otherNode.ID, ne.config.InitialConnectionWeight)
			if err == nil {
				logger.Debug("Connection created",
					logger.String("from", node.ID),
					logger.String("to", otherNode.ID),
					logger.Float64("weight", conn1.Weight),
				)
			}

			conn2, err := ne.connections.CreateConnection(otherNode.ID, node.ID, ne.config.InitialConnectionWeight)
			if err == nil {
				logger.Debug("Reverse connection created",
					logger.String("from", otherNode.ID),
					logger.String("to", node.ID),
					logger.Float64("weight", conn2.Weight),
				)
			}
			connectionCount++
		}
	}
}

// sortPendingBirths sorts pending births by priority (highest first)
func (ne *NeurogenesisEngine) sortPendingBirths() {
	sort.Slice(ne.pendingBirths, func(i, j int) bool {
		return ne.pendingBirths[i].Priority > ne.pendingBirths[j].Priority
	})
}

// DiscoverAndBirthFromPools discovers new nodes from pool data
func (ne *NeurogenesisEngine) DiscoverAndBirthFromPools(pools []PoolDiscoveryData) int {
	birthed := 0

	for _, pool := range pools {
		// Check if activity/profit warrants a new node
		if pool.Activity < ne.config.MinActivityForBirth {
			continue
		}
		if pool.DailyVolume.LessThan(ne.config.MinProfitForBirth.Mul(decimal.NewFromInt(1000))) {
			continue
		}

		err := ne.RequestPoolNodeBirth(
			pool.Chain,
			pool.Address,
			pool.DEX,
			pool.Token0,
			pool.Token1,
			pool.Activity,
			pool.DailyVolume.Div(decimal.NewFromInt(1000)), // Estimated profit
			"pool_discovery",
		)

		if err == nil {
			birthed++
		}
	}

	return birthed
}

// PoolDiscoveryData represents pool data for discovery
type PoolDiscoveryData struct {
	Chain       string
	Address     string
	DEX         string
	Token0      string
	Token1      string
	Activity    float64
	DailyVolume decimal.Decimal
	Liquidity   decimal.Decimal
}

// GetStats returns neurogenesis statistics
func (ne *NeurogenesisEngine) GetStats() map[string]interface{} {
	ne.mu.RLock()
	defer ne.mu.RUnlock()

	return map[string]interface{}{
		"total_births":     ne.totalBirths,
		"pool_node_births": ne.poolNodeBirths,
		"path_node_births": ne.pathNodeBirths,
		"pending_births":   len(ne.pendingBirths),
		"last_birth_time":  ne.lastBirthTime,
		"config": map[string]interface{}{
			"min_activity_for_birth": ne.config.MinActivityForBirth,
			"min_profit_for_birth":   ne.config.MinProfitForBirth.String(),
			"max_nodes_per_hour":     ne.config.MaxNodesPerHour,
			"max_total_nodes":        ne.config.MaxTotalNodes,
		},
	}
}

// UpdateConfig updates neurogenesis configuration
func (ne *NeurogenesisEngine) UpdateConfig(config *NeurogenesisConfig) {
	ne.mu.Lock()
	defer ne.mu.Unlock()
	ne.config = config
}
