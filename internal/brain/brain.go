package brain

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
)

// Brain is the central neural controller for the arbitrage system
// It is NOT a neural network - it's a living adaptive topology that learns from trades
type Brain struct {
	// Core components
	nodes       *NodeManager
	connections *ConnectionManager

	// Learning engines
	plasticity   *PlasticityEngine
	neurogenesis *NeurogenesisEngine
	apoptosis    *ApoptosisEngine

	// Path finding and decision making
	topology *TopologyManager
	decision *DecisionEngine

	// Advanced subsystems
	prediction *PredictionEngine
	sharding   *ShardManager
	hypotheses *HypothesesEngine

	// Configuration
	config    *BrainConfig
	userFlags *UserFlags

	// State
	birthTime     time.Time
	maturityStage MaturityStage
	isRunning     bool

	// Statistics
	stats *BrainStats

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.RWMutex
}

// NewBrain creates a new neural brain
func NewBrain(config *BrainConfig, userFlags *UserFlags) *Brain {
	if config == nil {
		config = DefaultBrainConfig()
	}
	if userFlags == nil {
		userFlags = DefaultUserFlags()
	}

	// Initialize birth time if not set
	if config.BirthTime.IsZero() {
		config.BirthTime = time.Now()
	}

	// Determine maturity stage
	maturity := GetMaturityFromAge(config.BirthTime)

	nodes := NewNodeManager()
	connections := NewConnectionManager()

	plasticity := NewPlasticityEngine(nodes, connections, &PlasticityConfig{
		BaseLearningRate:    config.LearningRate,
		SuccessMultiplier:   limits.Get().Brain.Plasticity.SuccessMultiplier,
		FailureMultiplier:   limits.Get().Brain.Plasticity.FailureMultiplier,
		ConnectionDecayRate: config.DecayRate,
		NodeLifeDecay:       config.LifeForceDecay,
		ProfitModulation:    true,
		MaxProfitBonus:      2.0,
		AntiHebbianEnabled:  true,
		AntiHebbianStrength: limits.Get().Brain.Plasticity.AntiHebbianStr,
		SimulationLearning:  true,
		SimulationDiscount:  limits.Get().Brain.Plasticity.SimulationDiscount,
	})

	neurogenesis := NewNeurogenesisEngine(nodes, connections, &NeurogenesisConfig{
		MinActivityForBirth:     config.BirthThreshold,
		MinProfitForBirth:       config.MinProfitUSD,
		MinSuccessRateForBirth:  limits.Get().Brain.Neurogenesis.MinSuccessRate,
		MaxNodesPerHour:         limits.Get().Brain.Neurogenesis.MaxNodesPerHour,
		MaxTotalNodes:           config.MaxNodes,
		MaxNodesPerChain:        limits.Get().Brain.Neurogenesis.MaxNodesPerChain,
		MaxNodesPerDEX:          limits.Get().Brain.Neurogenesis.MaxNodesPerDEX,
		InitialConnectionWeight: limits.Get().Brain.Neurogenesis.InitialConnWeight,
		AutoConnectThreshold:    limits.Get().Brain.Neurogenesis.AutoConnectThreshold,
		RequireProofOfValue:     maturity == StageEmbryo || maturity == StageInfant,
		ProofPeriodHours:        limits.Get().Brain.Neurogenesis.ProofPeriodHours,
	})

	apoptosis := NewApoptosisEngine(nodes, connections, &ApoptosisConfig{
		MinLifeForce:         config.DeathThreshold,
		MinConfidence:        limits.Get().Brain.Apoptosis.MinConfidence,
		MinConnections:       limits.Get().Brain.Apoptosis.MinConnections,
		LifeForceGracePeriod: limits.Get().Brain.Apoptosis.LifeForceGracePeriod,
		InactivityPeriod:     limits.Get().Brain.Apoptosis.InactivityPeriod,
		MinNodeAge:           limits.Get().Brain.Apoptosis.MinNodeAge,
		MinTradesBeforeDeath: limits.Get().Brain.Apoptosis.MinTradesBeforeDeath,
		ProtectedNodes:       []string{},
		MaxDeathsPerCycle:    limits.Get().Brain.Apoptosis.MaxDeathsPerCycle,
		CleanupInterval:      limits.Get().Brain.Apoptosis.CleanupInterval,
	})

	// Initialize topology manager for path finding
	topology := NewTopologyManager(nodes, connections, DefaultTopologyConfig())

	brain := &Brain{
		nodes:         nodes,
		connections:   connections,
		plasticity:    plasticity,
		neurogenesis:  neurogenesis,
		apoptosis:     apoptosis,
		topology:      topology,
		config:        config,
		userFlags:     userFlags,
		birthTime:     config.BirthTime,
		maturityStage: maturity,
		stats:         &BrainStats{},
	}

	// Initialize decision engine (needs brain reference)
	brain.decision = NewDecisionEngine(brain, topology, DefaultDecisionConfig())

	// Initialize prediction engine for outcome prediction
	brain.prediction = NewPredictionEngine(brain, topology, DefaultPredictionConfig())

	// Initialize sharding manager for multi-chain organization
	brain.sharding = NewShardManager(nodes, connections, topology, DefaultShardingConfig())

	// Initialize hypotheses engine for curiosity-driven exploration
	brain.hypotheses = NewHypothesesEngine(brain, topology, brain.prediction, brain.sharding, DefaultHypothesesConfig())

	return brain
}

// DefaultBrainConfig returns default brain configuration
func DefaultBrainConfig() *BrainConfig {
	return &BrainConfig{
		MaturityStage:    StageEmbryo,
		BirthTime:        time.Now(),
		LearningRate:     0.05,
		DecayRate:        0.01,
		LifeForceDecay:   0.005,
		BirthThreshold:   0.3,
		DeathThreshold:   0.1,
		MaxNodes:         100000,
		MaxConnections:   500000,
		MaxTradeUSD:      decimal.NewFromInt(999_999_999), // No practical limit
		MinProfitUSD:     decimal.NewFromFloat(0.01),      // Effectively no limit
		MaxSlippagePct:   decimal.NewFromFloat(3.0),
		AutoTradeEnabled: false,
		SimulationOnly:   true, // Start in simulation mode
	}
}

// DefaultUserFlags returns default user flags
func DefaultUserFlags() *UserFlags {
	return &UserFlags{
		MaxTradeUSD:        decimal.NewFromInt(999_999_999),
		MaxDailyLossUSD:    decimal.NewFromInt(999_999_999),
		MaxSingleLossUSD:   decimal.NewFromInt(999_999_999),
		MaxSlippagePct:     decimal.NewFromFloat(3.0),
		AllowedChains:      []string{"ton", "bsc", "arbitrum"},
		BlockedTokens:      []string{},
		AllowedDEXes:       []string{},
		SwapAccessLevel:    0, // Off by default
		MaxAutoTradesDaily: 10,
		RequireSimulation:  true,
		HoneypotCheckLevel: 2, // Block
		UpdatedAt:          time.Now(),
	}
}

// Start begins brain operation
func (b *Brain) Start(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.isRunning {
		return fmt.Errorf("brain already running")
	}

	b.ctx, b.cancel = context.WithCancel(ctx)
	b.isRunning = true

	// Update maturity stage
	b.maturityStage = GetMaturityFromAge(b.birthTime)

	// Build initial topology graph
	b.topology.RebuildGraph()

	// Start maintenance loops
	b.wg.Add(4)
	go b.plasticityLoop()
	go b.neurogenesisLoop()
	go b.apoptosisLoop()
	go b.topologyLoop()

	logger.Info("Brain started",
		logger.String("maturity_stage", string(b.maturityStage)),
		logger.String("birth_time", b.birthTime.String()),
		logger.Float64("age_hours", time.Since(b.birthTime).Hours()),
		logger.Bool("simulation_only", b.config.SimulationOnly),
		logger.Bool("auto_trade_enabled", b.config.AutoTradeEnabled),
	)

	return nil
}

// Stop stops brain operation
func (b *Brain) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.isRunning {
		return
	}

	b.cancel()
	b.wg.Wait()
	b.isRunning = false

	logger.Info("Brain stopped",
		logger.Int("total_nodes", b.nodes.Count()),
		logger.Int("total_connections", b.connections.Count()),
	)
}

// plasticityLoop applies decay and learning periodically
func (b *Brain) plasticityLoop() {
	defer b.wg.Done()

	ticker := time.NewTicker(limits.Get().Brain.Plasticity.LoopInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			b.plasticity.ApplyDecay()
			b.updateStats()
		}
	}
}

// neurogenesisLoop processes pending node births
// OPTIMIZED: Increased from 1 min to 5 min to reduce CPU
func (b *Brain) neurogenesisLoop() {
	defer b.wg.Done()

	ticker := time.NewTicker(limits.Get().Brain.Neurogenesis.LoopInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			birthed := b.neurogenesis.ProcessPendingBirths()
			if birthed > 0 {
				logger.Info("Nodes born this cycle",
					logger.Int("count", birthed),
					logger.Int("total_nodes", b.nodes.Count()),
				)
			}
		}
	}
}

// apoptosisLoop checks and executes node deaths
func (b *Brain) apoptosisLoop() {
	defer b.wg.Done()

	ticker := time.NewTicker(limits.Get().Brain.Apoptosis.CleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			// Check for death candidates
			candidates := b.apoptosis.RunApoptosisCheck()
			if len(candidates) > 0 {
				logger.Debug("Death candidates found",
					logger.Int("count", len(candidates)),
				)
			}

			// Execute pending deaths
			deaths := b.apoptosis.ExecutePendingDeaths()
			if deaths > 0 {
				logger.Info("Nodes died this cycle",
					logger.Int("count", deaths),
					logger.Int("total_nodes", b.nodes.Count()),
				)
			}

			// Clean weak connections
			b.apoptosis.CleanWeakConnections(0.1)

			// Update maturity stage
			b.updateMaturityStage()
		}
	}
}

// topologyLoop periodically rebuilds the topology graph
// OPTIMIZED: Increased from 1 min to 5 min to reduce CPU
func (b *Brain) topologyLoop() {
	defer b.wg.Done()

	ticker := time.NewTicker(limits.Get().Brain.Topology.RebuildInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			// Rebuild topology if needed
			if b.topology.NeedsRebuild(limits.Get().Brain.Topology.RebuildInterval) {
				b.topology.RebuildGraph()
				logger.Debug("Topology graph rebuilt",
					logger.Int("total_nodes", b.nodes.Count()),
				)
			}
		}
	}
}

// updateMaturityStage updates the brain's maturity based on age
func (b *Brain) updateMaturityStage() {
	b.mu.Lock()
	defer b.mu.Unlock()

	newStage := GetMaturityFromAge(b.birthTime)
	if newStage != b.maturityStage {
		oldStage := b.maturityStage
		b.maturityStage = newStage
		b.config.MaturityStage = newStage

		// Update simulation mode based on maturity
		// Only disable simulation when transitioning FROM embryo,
		// not on every maturity change. Otherwise, re-enabling simulation manually
		// would be overridden by any maturity transition.
		if oldStage == StageEmbryo && newStage != StageEmbryo {
			b.config.SimulationOnly = false
		}

		// Update max trade based on maturity
		maxTrade, desc := GetMaturityLimits(newStage)
		b.config.MaxTradeUSD = maxTrade

		logger.Info("Brain maturity stage changed",
			logger.String("from", string(oldStage)),
			logger.String("to", string(newStage)),
			logger.String("max_trade", maxTrade.String()),
			logger.String("description", desc),
		)
	}
}

// LearnFromTrade processes a trade result and updates brain
func (b *Brain) LearnFromTrade(result *TradeResult) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.plasticity.LearnFromTrade(result)
	b.stats.TotalTrades++

	if result.Success {
		b.stats.SuccessfulTrades++
		b.stats.TotalProfit = b.stats.TotalProfit.Add(result.ProfitUSD)
	} else {
		b.stats.FailedTrades++
		b.stats.TotalLoss = b.stats.TotalLoss.Add(result.ProfitUSD.Abs())
	}

	b.stats.NetProfit = b.stats.TotalProfit.Sub(b.stats.TotalLoss)

	if b.stats.TotalTrades > 0 {
		b.stats.SuccessRate = float64(b.stats.SuccessfulTrades) / float64(b.stats.TotalTrades)
	}
}

// LearnFromSimulation processes a simulation result
func (b *Brain) LearnFromSimulation(sim *SimulationResult) {
	b.mu.Lock()
	defer b.mu.Unlock()

	wouldHaveProfit := decimal.Zero
	if sim.WouldBeSuccess {
		wouldHaveProfit = sim.ExpectedProfit.Sub(sim.EstimatedGas)
	}

	b.plasticity.LearnFromSimulation(sim, wouldHaveProfit)
	b.stats.SimulationCount++

	if sim.WouldBeSuccess {
		b.stats.SimProfitIfReal = b.stats.SimProfitIfReal.Add(wouldHaveProfit)
	}
}

// EvaluateOpportunity evaluates an arbitrage opportunity using brain knowledge
func (b *Brain) EvaluateOpportunity(pathNodeIDs []string, expectedProfit decimal.Decimal) *ArbitrageSignal {
	b.mu.RLock()
	defer b.mu.RUnlock()

	// Calculate path confidence from nodes
	totalConfidence := float64(0)
	totalLifeForce := float64(0)
	validNodes := 0

	for _, nodeID := range pathNodeIDs {
		node := b.nodes.GetNode(nodeID)
		if node == nil {
			continue
		}

		node.mu.RLock()
		totalConfidence += node.Confidence
		totalLifeForce += node.LifeForce
		node.mu.RUnlock()
		validNodes++
	}

	avgConfidence := float64(0.5) // Default neutral
	avgLifeForce := float64(0.5)
	if validNodes > 0 {
		avgConfidence = totalConfidence / float64(validNodes)
		avgLifeForce = totalLifeForce / float64(validNodes)
	}

	// Calculate path weight from connections
	pathWeight := b.connections.GetPathWeight(pathNodeIDs)

	// Combined brain score (0-1)
	sw := limits.Get().Brain.ScoreWeights
	brainScore := (avgConfidence*sw.Confidence + avgLifeForce*sw.LifeForce + (pathWeight+1)/2*sw.PathWeight)

	// Check maturity limits
	maxTrade, _ := GetMaturityLimits(b.maturityStage)

	// Check user flags
	shouldExecute := true
	reason := "approved"

	if b.maturityStage == StageEmbryo {
		shouldExecute = false
		reason = "embryo_stage_simulation_only"
	} else if expectedProfit.LessThan(b.config.MinProfitUSD) {
		shouldExecute = false
		reason = "profit_below_minimum"
	} else if brainScore < limits.Get().Brain.Decision.MinBrainScore {
		shouldExecute = false
		reason = "low_brain_score"
	} else if expectedProfit.GreaterThan(maxTrade) {
		// Can execute but with reduced amount
		reason = "amount_limited_by_maturity"
	}

	// Apply user flags (HARD LIMITS)
	// Set ShouldExecute=false when exceeding user max trade
	// Compare AmountIn (not profit) against trade limit
	// Note: We don't have AmountIn here, so we enforce the profit-based check.
	// The actual AmountIn check happens in DecisionEngine.validateUserFlags.
	if expectedProfit.GreaterThan(b.userFlags.MaxTradeUSD) {
		shouldExecute = false
		reason = "exceeds_user_max_trade"
	}

	return &ArbitrageSignal{
		ExpectedProfit: expectedProfit,
		Confidence:     avgConfidence,
		BrainScore:     brainScore,
		MaxSlippage:    b.config.MaxSlippagePct,
		ShouldExecute:  shouldExecute,
		Reason:         reason,
		DetectedAt:     time.Now(),
	}
}

// RegisterPool registers a new pool in the brain
// OPTIMIZED: Limited connections per pool to prevent O(n²) memory explosion
func (b *Brain) RegisterPool(chain, address, dex, token0, token1 string) (*Node, error) {
	node, err := b.nodes.CreateNode(NodeTypePool, chain, address, dex, token0, token1, "pool_registration")
	if err != nil {
		return nil, err
	}

	// Create connections to related pools (LIMITED to prevent memory explosion)
	maxConnsPerPool := limits.Get().Brain.Neurogenesis.MaxConnectionsPerPool
	connectedPools := b.nodes.GetConnectedPools(node)

	// Log connection creation errors instead of ignoring them
	connectionCount := 0
	for _, otherNode := range connectedPools {
		if connectionCount >= maxConnsPerPool {
			break // Stop after reaching limit
		}
		if otherNode.Chain == chain {
			// Create bidirectional connections
			if _, err := b.connections.CreateConnection(node.ID, otherNode.ID, 0.5); err != nil {
				logger.Debug("Failed to create forward connection in RegisterPool",
					logger.String("from", node.ID),
					logger.String("to", otherNode.ID),
					logger.Err(err),
				)
			}
			if _, err := b.connections.CreateConnection(otherNode.ID, node.ID, 0.5); err != nil {
				logger.Debug("Failed to create reverse connection in RegisterPool",
					logger.String("from", otherNode.ID),
					logger.String("to", node.ID),
					logger.Err(err),
				)
			}
			connectionCount++
		}
	}

	return node, nil
}

// UpdateUserFlags updates the user's hard limits
func (b *Brain) UpdateUserFlags(flags *UserFlags) {
	b.mu.Lock()
	defer b.mu.Unlock()
	flags.UpdatedAt = time.Now()
	b.userFlags = flags
}

// GetUserFlags returns a copy of the current user flags
// Return a copy to prevent external callers from mutating brain's
// internal state without going through UpdateUserFlags().
func (b *Brain) GetUserFlags() *UserFlags {
	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.userFlags == nil {
		return nil
	}

	// Return a shallow copy to prevent external mutation
	flagsCopy := *b.userFlags

	// Deep copy slices to prevent mutation through slice references
	if b.userFlags.AllowedChains != nil {
		flagsCopy.AllowedChains = make([]string, len(b.userFlags.AllowedChains))
		copy(flagsCopy.AllowedChains, b.userFlags.AllowedChains)
	}
	if b.userFlags.BlockedTokens != nil {
		flagsCopy.BlockedTokens = make([]string, len(b.userFlags.BlockedTokens))
		copy(flagsCopy.BlockedTokens, b.userFlags.BlockedTokens)
	}
	if b.userFlags.AllowedDEXes != nil {
		flagsCopy.AllowedDEXes = make([]string, len(b.userFlags.AllowedDEXes))
		copy(flagsCopy.AllowedDEXes, b.userFlags.AllowedDEXes)
	}

	return &flagsCopy
}

// GetMaturityStage returns current maturity stage
func (b *Brain) GetMaturityStage() MaturityStage {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.maturityStage
}

// GetConfig returns a copy of brain configuration
// Return a copy to prevent external mutation of internal state
func (b *Brain) GetConfig() *BrainConfig {
	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.config == nil {
		return nil
	}

	configCopy := *b.config
	return &configCopy
}

// updateStats updates internal statistics
// Safe type assertions to prevent panics
func (b *Brain) updateStats() {
	nodeStats := b.nodes.GetStats()

	b.mu.Lock()
	defer b.mu.Unlock()

	if v, ok := nodeStats["total_nodes"].(int); ok {
		b.stats.TotalNodes = v
	}
	b.stats.TotalConnections = b.connections.Count()
	if v, ok := nodeStats["active_nodes"].(int); ok {
		b.stats.ActiveNodes = v
	}
	if v, ok := nodeStats["healthy_nodes"].(int); ok {
		b.stats.HealthyNodes = v
	}
	if v, ok := nodeStats["dying_nodes"].(int); ok {
		b.stats.DyingNodes = v
	}
	b.stats.MaturityStage = b.maturityStage
	b.stats.AgeHours = time.Since(b.birthTime).Hours()
	b.stats.LastUpdate = time.Now()
}

// IsRunning returns whether the brain is currently running
func (b *Brain) IsRunning() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.isRunning
}

// GetStats returns current brain statistics
func (b *Brain) GetStats() *BrainStats {
	b.mu.RLock()
	defer b.mu.RUnlock()

	// Make a copy
	stats := *b.stats
	return &stats
}

// GetDetailedStats returns comprehensive statistics
func (b *Brain) GetDetailedStats() map[string]interface{} {
	b.mu.RLock()
	defer b.mu.RUnlock()

	return map[string]interface{}{
		"brain": map[string]interface{}{
			"maturity_stage":  b.maturityStage,
			"age_hours":       time.Since(b.birthTime).Hours(),
			"is_running":      b.isRunning,
			"simulation_only": b.config.SimulationOnly,
			"auto_trade":      b.config.AutoTradeEnabled,
		},
		"nodes":        b.nodes.GetStats(),
		"connections":  b.connections.GetStats(),
		"plasticity":   b.plasticity.GetLearningStats(),
		"neurogenesis": b.neurogenesis.GetStats(),
		"apoptosis":    b.apoptosis.GetStats(),
		"trades": map[string]interface{}{
			"total":        b.stats.TotalTrades,
			"successful":   b.stats.SuccessfulTrades,
			"failed":       b.stats.FailedTrades,
			"success_rate": b.stats.SuccessRate,
			"total_profit": b.stats.TotalProfit.String(),
			"total_loss":   b.stats.TotalLoss.String(),
			"net_profit":   b.stats.NetProfit.String(),
		},
		"simulations": map[string]interface{}{
			"count":          b.stats.SimulationCount,
			"profit_if_real": b.stats.SimProfitIfReal.String(),
		},
	}
}

// SaveState saves brain state to file
func (b *Brain) SaveState(filepath string) error {
	b.mu.RLock()
	defer b.mu.RUnlock()

	state := map[string]interface{}{
		"birth_time":     b.birthTime,
		"maturity_stage": b.maturityStage,
		"config":         b.config,
		"user_flags":     b.userFlags,
		"stats":          b.stats,
		"nodes":          b.nodes.GetAllNodes(),
		"connections":    b.connections.GetAllConnections(),
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	if err := os.WriteFile(filepath, data, 0644); err != nil {
		return fmt.Errorf("write state file: %w", err)
	}

	logger.Info("Brain state saved",
		logger.String("filepath", filepath),
		logger.Int("nodes", b.nodes.Count()),
		logger.Int("connections", b.connections.Count()),
	)

	return nil
}

// LoadState loads brain state from file
func (b *Brain) LoadState(filepath string) error {
	data, err := os.ReadFile(filepath)
	if err != nil {
		return fmt.Errorf("read state file: %w", err)
	}

	var state struct {
		BirthTime     time.Time     `json:"birth_time"`
		MaturityStage MaturityStage `json:"maturity_stage"`
		Config        *BrainConfig  `json:"config"`
		UserFlags     *UserFlags    `json:"user_flags"`
		Stats         *BrainStats   `json:"stats"`
		Nodes         []*Node       `json:"nodes"`
		Connections   []*Connection `json:"connections"`
	}

	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("unmarshal state: %w", err)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.birthTime = state.BirthTime
	b.maturityStage = state.MaturityStage
	b.config = state.Config
	b.userFlags = state.UserFlags
	b.stats = state.Stats

	// Restore nodes and connections from state, rebuilding all indexes.
	// Previous code only restored config/stats, losing all learned topology on restart.
	restoredNodes := 0
	for _, node := range state.Nodes {
		if node == nil {
			continue
		}
		// Use CreateNode to properly rebuild all indexes (byAddress, byType, byChain, byToken, byDEX)
		_, err := b.nodes.CreateNode(node.Type, node.Chain, node.Address, node.DEX, node.Token0, node.Token1, node.CreatedReason)
		if err != nil {
			// Node might already exist (duplicate in state file), skip
			continue
		}
		restoredNodes++
	}

	restoredConns := 0
	for _, conn := range state.Connections {
		if conn == nil {
			continue
		}
		_, err := b.connections.CreateConnection(conn.SourceID, conn.TargetID, conn.Weight)
		if err != nil {
			continue
		}
		restoredConns++
	}

	// Rebuild topology graph with restored nodes
	if b.topology != nil {
		b.topology.RebuildGraph()
	}

	logger.Info("Brain state loaded",
		logger.String("filepath", filepath),
		logger.String("maturity_stage", string(state.MaturityStage)),
		logger.Float64("age_hours", time.Since(state.BirthTime).Hours()),
		logger.Int("restored_nodes", restoredNodes),
		logger.Int("restored_connections", restoredConns),
	)

	return nil
}

// GetTopology returns the topology manager
func (b *Brain) GetTopology() *TopologyManager {
	return b.topology
}

// GetDecisionEngine returns the decision engine
func (b *Brain) GetDecisionEngine() *DecisionEngine {
	return b.decision
}

// FindArbitragePaths finds all arbitrage paths between two tokens
func (b *Brain) FindArbitragePaths(chain, tokenIn, tokenOut string, maxHops int) []*ArbitragePath {
	return b.topology.FindAllPaths(chain, tokenIn, tokenOut, maxHops)
}

// FindTriangularArbitrage finds triangular arbitrage opportunities
func (b *Brain) FindTriangularArbitrage(chain, baseToken string) []*ArbitragePath {
	return b.topology.FindTriangularPaths(chain, baseToken, 4)
}

// FindOptimalArbitragePaths finds the best arbitrage paths sorted by brain score
func (b *Brain) FindOptimalArbitragePaths(chain, tokenIn, tokenOut string, maxHops, maxResults int) []*ArbitragePath {
	return b.topology.FindOptimalPaths(chain, tokenIn, tokenOut, maxHops, maxResults)
}

// MakeTradeDecision makes a trading decision for an opportunity
func (b *Brain) MakeTradeDecision(ctx context.Context, opp *OpportunityContext) *Decision {
	return b.decision.MakeDecision(ctx, opp)
}

// RecordTradeDecisionOutcome records the outcome of a trade for learning
func (b *Brain) RecordTradeDecisionOutcome(decision *Decision, success bool, profitUSD decimal.Decimal) {
	b.decision.RecordTradeOutcome(decision, success, profitUSD)
}

// GetDecisionStats returns decision engine statistics
func (b *Brain) GetDecisionStats() map[string]interface{} {
	return b.decision.GetDailyStats()
}

// GetTopologyStats returns topology statistics
func (b *Brain) GetTopologyStats() map[string]interface{} {
	return b.topology.GetStats()
}

// GetPredictionEngine returns the prediction engine
func (b *Brain) GetPredictionEngine() *PredictionEngine {
	return b.prediction
}

// GetShardManager returns the shard manager
func (b *Brain) GetShardManager() *ShardManager {
	return b.sharding
}

// GetHypothesesEngine returns the hypotheses engine
func (b *Brain) GetHypothesesEngine() *HypothesesEngine {
	return b.hypotheses
}

// PredictOutcome predicts the outcome of an arbitrage opportunity
func (b *Brain) PredictOutcome(ctx context.Context, opp *OpportunityContext) *Prediction {
	if b.prediction == nil {
		return nil
	}
	return b.prediction.PredictOutcome(ctx, opp)
}

// GetShardStats returns statistics for a specific chain shard
func (b *Brain) GetShardStats(chain ChainType) map[string]interface{} {
	if b.sharding == nil {
		return nil
	}
	return b.sharding.GetShardStats(chain)
}

// GetGlobalShardStats returns global statistics across all shards
func (b *Brain) GetGlobalShardStats() map[string]interface{} {
	if b.sharding == nil {
		return nil
	}
	return b.sharding.GetGlobalStats()
}

// FindCrossChainPaths finds cross-chain arbitrage paths
func (b *Brain) FindCrossChainPaths(startChain ChainType, startToken string, endChain ChainType, endToken string, maxHops int) ([]*CrossChainPath, error) {
	if b.sharding == nil {
		return nil, fmt.Errorf("sharding not initialized")
	}
	return b.sharding.FindCrossChainPaths(startChain, startToken, endChain, endToken, maxHops)
}

// GenerateHypotheses generates new hypotheses for exploration
func (b *Brain) GenerateHypotheses(ctx context.Context) []*Hypothesis {
	if b.hypotheses == nil {
		return nil
	}
	return b.hypotheses.GenerateHypotheses(ctx)
}

// GetTopHypotheses returns top hypotheses by importance
func (b *Brain) GetTopHypotheses(n int) []*Hypothesis {
	if b.hypotheses == nil {
		return nil
	}
	return b.hypotheses.GetTopHypotheses(n)
}

// GetHypothesesStats returns hypotheses engine statistics
func (b *Brain) GetHypothesesStats() map[string]interface{} {
	if b.hypotheses == nil {
		return nil
	}
	return b.hypotheses.GetStats()
}

// ShouldExplore determines if the brain should explore new opportunities
func (b *Brain) ShouldExplore() bool {
	if b.hypotheses == nil {
		return false
	}
	return b.hypotheses.ShouldExplore()
}

// SyncShards synchronizes all chain shards
func (b *Brain) SyncShards() {
	if b.sharding != nil {
		b.sharding.SyncAllShards()
	}
}

// RecordPriceUpdate records a price update for prediction learning
func (b *Brain) RecordPriceUpdate(token, chain string, price, volume decimal.Decimal) {
	if b.prediction != nil {
		b.prediction.RecordPriceUpdate(token, chain, price, volume)
	}
}

// RecordVolumeUpdate records a volume update for prediction learning
func (b *Brain) RecordVolumeUpdate(chain, pool string, volume decimal.Decimal) {
	if b.prediction != nil {
		b.prediction.RecordVolumeUpdate(chain, pool, volume)
	}
}

// RecordGasPrice records gas price for prediction learning
func (b *Brain) RecordGasPrice(chain string, gasPrice, baseFee decimal.Decimal) {
	if b.prediction != nil {
		b.prediction.RecordGasPrice(chain, gasPrice, baseFee)
	}
}

// GetPredictionStats returns prediction engine statistics
func (b *Brain) GetPredictionStats() map[string]interface{} {
	if b.prediction == nil {
		return nil
	}
	return b.prediction.GetStats()
}

// GetNodeManager returns the node manager (for external integration)
func (b *Brain) GetNodeManager() *NodeManager {
	return b.nodes
}

// GetConnectionManager returns the connection manager (for external integration)
func (b *Brain) GetConnectionManager() *ConnectionManager {
	return b.connections
}
