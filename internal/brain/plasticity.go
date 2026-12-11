package brain

import (
	"math"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// PlasticityEngine handles brain learning through trade results
// Implements Hebbian learning: "Neurons that fire together, wire together"
type PlasticityEngine struct {
	nodes       *NodeManager
	connections *ConnectionManager
	config      *PlasticityConfig

	// Learning statistics
	totalLearningEvents int64
	successLearning     int64
	failureLearning     int64
	lastLearningTime    time.Time

	mu sync.RWMutex
}

// PlasticityConfig holds plasticity parameters
type PlasticityConfig struct {
	// Base learning rates
	BaseLearningRate  float64 `json:"base_learning_rate"` // 0.05 default
	SuccessMultiplier float64 `json:"success_multiplier"` // 1.5 = success is 1.5x stronger
	FailureMultiplier float64 `json:"failure_multiplier"` // 2.0 = failures teach more

	// Decay rates
	ConnectionDecayRate float64 `json:"connection_decay_rate"` // Per-hour decay
	NodeLifeDecay       float64 `json:"node_life_decay"`       // Per-hour decay

	// Profit-based modulation
	ProfitModulation bool    `json:"profit_modulation"` // Scale learning by profit
	MaxProfitBonus   float64 `json:"max_profit_bonus"`  // 2.0 = 2x learning at max profit

	// Anti-Hebbian for failures
	AntiHebbianEnabled  bool    `json:"anti_hebbian_enabled"`  // Weaken paths that fail
	AntiHebbianStrength float64 `json:"anti_hebbian_strength"` // 0.5 = 50% of normal LTP

	// Simulation learning
	SimulationLearning bool    `json:"simulation_learning"` // Learn from simulations
	SimulationDiscount float64 `json:"simulation_discount"` // 0.5 = 50% learning from sims
}

// DefaultPlasticityConfig returns default plasticity settings
func DefaultPlasticityConfig() *PlasticityConfig {
	return &PlasticityConfig{
		BaseLearningRate:    0.05,
		SuccessMultiplier:   1.5,
		FailureMultiplier:   2.0,
		ConnectionDecayRate: 0.01,  // 1% per hour
		NodeLifeDecay:       0.005, // 0.5% per hour
		ProfitModulation:    true,
		MaxProfitBonus:      2.0,
		AntiHebbianEnabled:  true,
		AntiHebbianStrength: 0.5,
		SimulationLearning:  true,
		SimulationDiscount:  0.5,
	}
}

// NewPlasticityEngine creates a new plasticity engine
func NewPlasticityEngine(nodes *NodeManager, connections *ConnectionManager, config *PlasticityConfig) *PlasticityEngine {
	if config == nil {
		config = DefaultPlasticityConfig()
	}

	return &PlasticityEngine{
		nodes:       nodes,
		connections: connections,
		config:      config,
	}
}

// LearnFromTrade processes a trade result and updates brain weights
func (pe *PlasticityEngine) LearnFromTrade(result *TradeResult) {
	pe.mu.Lock()
	defer pe.mu.Unlock()

	// Calculate learning rate modulation
	learningRate := pe.calculateLearningRate(result)

	if result.Success {
		pe.applySuccessLearning(result, learningRate)
		pe.successLearning++
	} else {
		pe.applyFailureLearning(result, learningRate)
		pe.failureLearning++
	}

	pe.totalLearningEvents++
	pe.lastLearningTime = time.Now()

	logger.Debug("Plasticity learning applied",
		logger.Bool("success", result.Success),
		logger.Float64("learning_rate", learningRate),
		logger.String("profit_pct", result.ProfitPct.String()),
		logger.Int("nodes_affected", len(result.NodeIDs)),
		logger.Int("connections_affected", len(result.ConnectionIDs)),
	)
}

// LearnFromSimulation processes a simulation result (with discount)
func (pe *PlasticityEngine) LearnFromSimulation(sim *SimulationResult, wouldHaveProfit decimal.Decimal) {
	if !pe.config.SimulationLearning {
		return
	}

	pe.mu.Lock()
	defer pe.mu.Unlock()

	// Create a pseudo trade result for learning
	result := &TradeResult{
		PathID:      sim.PathID,
		Success:     sim.WouldBeSuccess,
		ProfitUSD:   sim.ExpectedProfit,
		ProfitPct:   wouldHaveProfit,
		IsSimulated: true,
		Timestamp:   sim.Timestamp,
	}

	// Apply discounted learning
	learningRate := pe.calculateLearningRate(result) * pe.config.SimulationDiscount

	if result.Success {
		pe.applySuccessLearning(result, learningRate)
	} else {
		pe.applyFailureLearning(result, learningRate)
	}

	logger.Debug("Simulation learning applied",
		logger.Bool("would_succeed", sim.WouldBeSuccess),
		logger.Float64("learning_rate", learningRate),
		logger.String("expected_profit", sim.ExpectedProfit.String()),
	)
}

// calculateLearningRate computes the effective learning rate for a trade
func (pe *PlasticityEngine) calculateLearningRate(result *TradeResult) float64 {
	rate := pe.config.BaseLearningRate

	// Apply success/failure multiplier
	if result.Success {
		rate *= pe.config.SuccessMultiplier
	} else {
		rate *= pe.config.FailureMultiplier
	}

	// Profit modulation
	if pe.config.ProfitModulation && result.Success {
		profitPct, _ := result.ProfitPct.Float64()
		// Scale learning by profit percentage (capped at 10%)
		profitFactor := math.Min(profitPct/10.0, 1.0)
		bonus := 1.0 + (pe.config.MaxProfitBonus-1.0)*profitFactor
		rate *= bonus
	}

	// Simulation discount already applied in LearnFromSimulation
	return rate
}

// applySuccessLearning strengthens the path that succeeded (LTP)
func (pe *PlasticityEngine) applySuccessLearning(result *TradeResult, learningRate float64) {
	// Strengthen all connections in the path (Long-Term Potentiation)
	for _, connID := range result.ConnectionIDs {
		if err := pe.connections.ApplyLTP(connID, learningRate); err != nil {
			logger.Debug("Failed to apply LTP",
				logger.String("connection_id", connID),
				logger.Err(err),
			)
		}
	}

	// Increase node confidence and life force
	profitPct, _ := result.ProfitPct.Float64()
	for _, nodeID := range result.NodeIDs {
		if err := pe.nodes.RecordTradeResult(nodeID, true, result.ProfitPct, result.ProfitUSD); err != nil {
			logger.Debug("Failed to record node trade result",
				logger.String("node_id", nodeID),
				logger.Err(err),
			)
		}
		// Extra activity boost
		activityBoost := learningRate * (1.0 + profitPct*10) // Higher profit = more activity
		if err := pe.nodes.UpdateNodeActivity(nodeID, activityBoost); err != nil {
			logger.Debug("Failed to update node activity",
				logger.String("node_id", nodeID),
				logger.Err(err),
			)
		}
	}
}

// applyFailureLearning weakens the path that failed (LTD)
func (pe *PlasticityEngine) applyFailureLearning(result *TradeResult, learningRate float64) {
	if !pe.config.AntiHebbianEnabled {
		// Only update node stats, don't weaken connections
		for _, nodeID := range result.NodeIDs {
			if err := pe.nodes.RecordTradeResult(nodeID, false, result.ProfitPct, result.ProfitUSD); err != nil {
				logger.Debug("Failed to record node failure",
					logger.String("node_id", nodeID),
					logger.Err(err),
				)
			}
		}
		return
	}

	// Apply Long-Term Depression to connections
	ltdAmount := learningRate * pe.config.AntiHebbianStrength
	for _, connID := range result.ConnectionIDs {
		if err := pe.connections.ApplyLTD(connID, ltdAmount); err != nil {
			logger.Debug("Failed to apply LTD",
				logger.String("connection_id", connID),
				logger.Err(err),
			)
		}
	}

	// Update node stats
	for _, nodeID := range result.NodeIDs {
		if err := pe.nodes.RecordTradeResult(nodeID, false, result.ProfitPct, result.ProfitUSD); err != nil {
			logger.Debug("Failed to record node failure",
				logger.String("node_id", nodeID),
				logger.Err(err),
			)
		}
	}
}

// ApplyDecay applies time-based decay to all brain components
func (pe *PlasticityEngine) ApplyDecay() {
	pe.mu.Lock()
	defer pe.mu.Unlock()

	// Decay connections
	pe.connections.ApplyDecay(pe.config.ConnectionDecayRate)

	// Decay nodes
	pe.nodes.ApplyDecay(pe.config.NodeLifeDecay)

	logger.Debug("Brain decay applied",
		logger.Float64("connection_decay_rate", pe.config.ConnectionDecayRate),
		logger.Float64("node_decay_rate", pe.config.NodeLifeDecay),
	)
}

// GetLearningStats returns plasticity statistics
func (pe *PlasticityEngine) GetLearningStats() map[string]interface{} {
	pe.mu.RLock()
	defer pe.mu.RUnlock()

	successRate := float64(0)
	if pe.totalLearningEvents > 0 {
		successRate = float64(pe.successLearning) / float64(pe.totalLearningEvents)
	}

	return map[string]interface{}{
		"total_learning_events": pe.totalLearningEvents,
		"success_learning":      pe.successLearning,
		"failure_learning":      pe.failureLearning,
		"success_rate":          successRate,
		"last_learning_time":    pe.lastLearningTime,
		"config": map[string]interface{}{
			"base_learning_rate":   pe.config.BaseLearningRate,
			"success_multiplier":   pe.config.SuccessMultiplier,
			"failure_multiplier":   pe.config.FailureMultiplier,
			"anti_hebbian_enabled": pe.config.AntiHebbianEnabled,
			"simulation_learning":  pe.config.SimulationLearning,
		},
	}
}

// UpdateConfig updates plasticity configuration
func (pe *PlasticityEngine) UpdateConfig(config *PlasticityConfig) {
	pe.mu.Lock()
	defer pe.mu.Unlock()
	pe.config = config
}

// HebbianStrength calculates connection strength based on Hebbian learning
// "Neurons that fire together, wire together"
func HebbianStrength(preActivity, postActivity, currentWeight float64) float64 {
	// Hebbian rule: Δw = η * pre * post
	// where η is learning rate, pre is presynaptic activity, post is postsynaptic activity
	learningRate := 0.1
	delta := learningRate * preActivity * postActivity

	// Apply with bounds
	newWeight := currentWeight + delta
	return clamp(newWeight, -1, 1)
}

// OjaStrength calculates using Oja's rule (normalized Hebbian)
// Prevents unbounded weight growth
func OjaStrength(preActivity, postActivity, currentWeight float64) float64 {
	learningRate := 0.1
	// Oja's rule: Δw = η * post * (pre - post * w)
	delta := learningRate * postActivity * (preActivity - postActivity*currentWeight)
	newWeight := currentWeight + delta
	return clamp(newWeight, -1, 1)
}

// BCMStrength calculates using BCM (Bienenstock-Cooper-Munro) rule
// Includes sliding threshold for bidirectional plasticity
func BCMStrength(preActivity, postActivity, currentWeight, theta float64) float64 {
	learningRate := 0.1
	// BCM rule: Δw = η * pre * post * (post - θ)
	// LTP when post > theta, LTD when post < theta
	delta := learningRate * preActivity * postActivity * (postActivity - theta)
	newWeight := currentWeight + delta
	return clamp(newWeight, -1, 1)
}

// STDP implements Spike-Timing-Dependent Plasticity
// Strengthens if pre fires before post, weakens if post fires before pre
func STDP(preTiming, postTiming time.Time, currentWeight float64) float64 {
	// Time difference in milliseconds
	deltaT := postTiming.Sub(preTiming).Milliseconds()

	// STDP time constants
	tauPlus := float64(20)  // ms
	tauMinus := float64(20) // ms
	aPlus := 0.1
	aMinus := 0.1

	var delta float64
	if deltaT > 0 {
		// Pre before post: LTP
		delta = aPlus * math.Exp(-float64(deltaT)/tauPlus)
	} else {
		// Post before pre: LTD
		delta = -aMinus * math.Exp(float64(deltaT)/tauMinus)
	}

	newWeight := currentWeight + delta
	return clamp(newWeight, -1, 1)
}
