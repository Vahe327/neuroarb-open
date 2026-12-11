package handlers

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/brain"
)

// BrainHandler handles brain-related API requests
type BrainHandler struct {
	brain *brain.Brain
}

// NewBrainHandler creates a new brain handler
func NewBrainHandler(b *brain.Brain) *BrainHandler {
	return &BrainHandler{
		brain: b,
	}
}

// NewBrainHandlerFromInterface creates a brain handler from interface{}
// This is used to avoid import cycles in server.go
func NewBrainHandlerFromInterface(b interface{}) *BrainHandler {
	if b == nil {
		return nil
	}
	brainInstance, ok := b.(*brain.Brain)
	if !ok {
		return nil
	}
	return NewBrainHandler(brainInstance)
}

// BrainStatusDTO represents brain status for frontend
type BrainStatusDTO struct {
	// Core status
	IsRunning        bool    `json:"isRunning"`
	MaturityStage    string  `json:"maturityStage"`
	AgeHours         float64 `json:"ageHours"`
	BirthTime        string  `json:"birthTime"`
	SimulationOnly   bool    `json:"simulationOnly"`
	AutoTradeEnabled bool    `json:"autoTradeEnabled"`

	// Node statistics
	TotalNodes   int `json:"totalNodes"`
	ActiveNodes  int `json:"activeNodes"`
	HealthyNodes int `json:"healthyNodes"`
	DyingNodes   int `json:"dyingNodes"`

	// Connection statistics
	TotalConnections int `json:"totalConnections"`

	// Trade statistics
	TotalTrades      int     `json:"totalTrades"`
	SuccessfulTrades int     `json:"successfulTrades"`
	FailedTrades     int     `json:"failedTrades"`
	SuccessRate      float64 `json:"successRate"`
	TotalProfit      string  `json:"totalProfit"`
	TotalLoss        string  `json:"totalLoss"`
	NetProfit        string  `json:"netProfit"`

	// Simulation statistics
	SimulationCount int    `json:"simulationCount"`
	SimProfitIfReal string `json:"simProfitIfReal"`

	// Maturity limits
	MaxTradeUSD         string `json:"maxTradeUsd"`
	MaturityDescription string `json:"maturityDescription"`

	// Last update
	LastUpdate string `json:"lastUpdate"`
}

// BrainDetailedStatsDTO represents detailed brain statistics
type BrainDetailedStatsDTO struct {
	Brain        map[string]interface{} `json:"brain"`
	Nodes        map[string]interface{} `json:"nodes"`
	Connections  map[string]interface{} `json:"connections"`
	Plasticity   map[string]interface{} `json:"plasticity"`
	Neurogenesis map[string]interface{} `json:"neurogenesis"`
	Apoptosis    map[string]interface{} `json:"apoptosis"`
	Trades       map[string]interface{} `json:"trades"`
	Simulations  map[string]interface{} `json:"simulations"`
	Decision     map[string]interface{} `json:"decision,omitempty"`
	Topology     map[string]interface{} `json:"topology,omitempty"`
}

// GetStatus returns brain status for frontend dashboard
func (h *BrainHandler) GetStatus(c *gin.Context) {
	if h.brain == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Brain not available",
			Time:    time.Now(),
		})
		return
	}

	stats := h.brain.GetStats()
	config := h.brain.GetConfig()
	maturityStage := h.brain.GetMaturityStage()

	// Get maturity limits
	maxTrade, maturityDesc := brain.GetMaturityLimits(maturityStage)

	dto := BrainStatusDTO{
		IsRunning:           h.brain.IsRunning(), // Use actual running state
		MaturityStage:       string(maturityStage),
		AgeHours:            stats.AgeHours,
		BirthTime:           config.BirthTime.Format(time.RFC3339),
		SimulationOnly:      config.SimulationOnly,
		AutoTradeEnabled:    config.AutoTradeEnabled,
		TotalNodes:          stats.TotalNodes,
		ActiveNodes:         stats.ActiveNodes,
		HealthyNodes:        stats.HealthyNodes,
		DyingNodes:          stats.DyingNodes,
		TotalConnections:    stats.TotalConnections,
		TotalTrades:         stats.TotalTrades,
		SuccessfulTrades:    stats.SuccessfulTrades,
		FailedTrades:        stats.FailedTrades,
		SuccessRate:         stats.SuccessRate,
		TotalProfit:         stats.TotalProfit.String(),
		TotalLoss:           stats.TotalLoss.String(),
		NetProfit:           stats.NetProfit.String(),
		SimulationCount:     stats.SimulationCount,
		SimProfitIfReal:     stats.SimProfitIfReal.String(),
		MaxTradeUSD:         maxTrade.String(),
		MaturityDescription: maturityDesc,
		LastUpdate:          stats.LastUpdate.Format(time.RFC3339),
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    dto,
		Time:    time.Now(),
	})
}

// GetStatusForWS returns brain status in a format suitable for WebSocket broadcast.
// This is called by the server's periodic broadcast goroutine, not directly as a handler.
func (h *BrainHandler) GetStatusForWS() interface{} {
	if h.brain == nil {
		return nil
	}

	stats := h.brain.GetStats()
	config := h.brain.GetConfig()
	maturityStage := h.brain.GetMaturityStage()
	maxTrade, maturityDesc := brain.GetMaturityLimits(maturityStage)

	return BrainStatusDTO{
		IsRunning:           h.brain.IsRunning(),
		MaturityStage:       string(maturityStage),
		AgeHours:            stats.AgeHours,
		BirthTime:           config.BirthTime.Format(time.RFC3339),
		SimulationOnly:      config.SimulationOnly,
		AutoTradeEnabled:    config.AutoTradeEnabled,
		TotalNodes:          stats.TotalNodes,
		ActiveNodes:         stats.ActiveNodes,
		HealthyNodes:        stats.HealthyNodes,
		DyingNodes:          stats.DyingNodes,
		TotalConnections:    stats.TotalConnections,
		TotalTrades:         stats.TotalTrades,
		SuccessfulTrades:    stats.SuccessfulTrades,
		FailedTrades:        stats.FailedTrades,
		SuccessRate:         stats.SuccessRate,
		TotalProfit:         stats.TotalProfit.String(),
		TotalLoss:           stats.TotalLoss.String(),
		NetProfit:           stats.NetProfit.String(),
		SimulationCount:     stats.SimulationCount,
		SimProfitIfReal:     stats.SimProfitIfReal.String(),
		MaxTradeUSD:         maxTrade.String(),
		MaturityDescription: maturityDesc,
		LastUpdate:          stats.LastUpdate.Format(time.RFC3339),
	}
}

// GetDetailedStats returns comprehensive brain statistics
func (h *BrainHandler) GetDetailedStats(c *gin.Context) {
	if h.brain == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Brain not available",
			Time:    time.Now(),
		})
		return
	}

	detailedStats := h.brain.GetDetailedStats()

	// Add decision and topology stats
	decisionStats := h.brain.GetDecisionStats()
	topologyStats := h.brain.GetTopologyStats()

	// Safe type assertions with fallback to empty maps
	brainStats, _ := detailedStats["brain"].(map[string]interface{})
	if brainStats == nil {
		brainStats = map[string]interface{}{}
	}
	nodesStats, _ := detailedStats["nodes"].(map[string]interface{})
	if nodesStats == nil {
		nodesStats = map[string]interface{}{}
	}
	connectionsStats, _ := detailedStats["connections"].(map[string]interface{})
	if connectionsStats == nil {
		connectionsStats = map[string]interface{}{}
	}
	plasticityStats, _ := detailedStats["plasticity"].(map[string]interface{})
	if plasticityStats == nil {
		plasticityStats = map[string]interface{}{}
	}
	neurogenesisStats, _ := detailedStats["neurogenesis"].(map[string]interface{})
	if neurogenesisStats == nil {
		neurogenesisStats = map[string]interface{}{}
	}
	apoptosisStats, _ := detailedStats["apoptosis"].(map[string]interface{})
	if apoptosisStats == nil {
		apoptosisStats = map[string]interface{}{}
	}
	tradesStats, _ := detailedStats["trades"].(map[string]interface{})
	if tradesStats == nil {
		tradesStats = map[string]interface{}{}
	}
	simulationsStats, _ := detailedStats["simulations"].(map[string]interface{})
	if simulationsStats == nil {
		simulationsStats = map[string]interface{}{}
	}

	dto := BrainDetailedStatsDTO{
		Brain:        brainStats,
		Nodes:        nodesStats,
		Connections:  connectionsStats,
		Plasticity:   plasticityStats,
		Neurogenesis: neurogenesisStats,
		Apoptosis:    apoptosisStats,
		Trades:       tradesStats,
		Simulations:  simulationsStats,
		Decision:     decisionStats,
		Topology:     topologyStats,
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    dto,
		Time:    time.Now(),
	})
}

// GetTopNodes returns top performing nodes
func (h *BrainHandler) GetTopNodes(c *gin.Context) {
	if h.brain == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Brain not available",
			Time:    time.Now(),
		})
		return
	}

	chain := c.Query("chain")
	limit := 20 // Default limit

	// Get top nodes from topology
	topology := h.brain.GetTopology()
	if topology == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Topology not available",
			Time:    time.Now(),
		})
		return
	}

	// Get nodes sorted by confidence
	stats := topology.GetStats()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"chain":    chain,
			"limit":    limit,
			"topology": stats,
		},
		Time: time.Now(),
	})
}

// GetHypotheses returns brain hypotheses statistics
func (h *BrainHandler) GetHypotheses(c *gin.Context) {
	if h.brain == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Brain not available",
			Time:    time.Now(),
		})
		return
	}

	hypotheses := h.brain.GetHypothesesEngine()
	if hypotheses == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Hypotheses engine not available",
			Time:    time.Now(),
		})
		return
	}

	// Get hypotheses statistics
	stats := hypotheses.GetStats()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    stats,
		Time:    time.Now(),
	})
}

// GetPredictionStats returns prediction engine statistics
func (h *BrainHandler) GetPredictionStats(c *gin.Context) {
	if h.brain == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Brain not available",
			Time:    time.Now(),
		})
		return
	}

	prediction := h.brain.GetPredictionEngine()
	if prediction == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Prediction engine not available",
			Time:    time.Now(),
		})
		return
	}

	stats := prediction.GetStats()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    stats,
		Time:    time.Now(),
	})
}

// GetShardStats returns multi-chain shard statistics
func (h *BrainHandler) GetShardStats(c *gin.Context) {
	if h.brain == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Brain not available",
			Time:    time.Now(),
		})
		return
	}

	sharding := h.brain.GetShardManager()
	if sharding == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Shard manager not available",
			Time:    time.Now(),
		})
		return
	}

	// Get global stats across all shards
	stats := sharding.GetGlobalStats()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    stats,
		Time:    time.Now(),
	})
}

// GetDecisionStats returns decision engine daily statistics
func (h *BrainHandler) GetDecisionStats(c *gin.Context) {
	if h.brain == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Brain not available",
			Time:    time.Now(),
		})
		return
	}

	decision := h.brain.GetDecisionEngine()
	if decision == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Decision engine not available",
			Time:    time.Now(),
		})
		return
	}

	dailyStats := decision.GetDailyStats()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    dailyStats,
		Time:    time.Now(),
	})
}
