package handlers

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/brain"
	"neuroarb/pkg/logger"
)

// BrainMLHandler handles Brain ML (Python gRPC) API requests.
// It wraps the MLClient to expose model stats, chain rankings,
// recommendations, and health checks via HTTP.
type BrainMLHandler struct {
	mlClient *brain.MLClient
}

// NewBrainMLHandler creates a new Brain ML handler.
func NewBrainMLHandler(mlClient *brain.MLClient) *BrainMLHandler {
	return &BrainMLHandler{
		mlClient: mlClient,
	}
}

// NewBrainMLHandlerFromInterface creates a Brain ML handler from interface{}.
// Used to avoid import cycles when called from server.go.
func NewBrainMLHandlerFromInterface(client interface{}) *BrainMLHandler {
	if client == nil {
		return nil
	}
	mlClient, ok := client.(*brain.MLClient)
	if !ok {
		return nil
	}
	return NewBrainMLHandler(mlClient)
}

// DTOs

// BrainMLStatsDTO represents ML model statistics for the frontend.
type BrainMLStatsDTO struct {
	TotalTrainingSamples int64             `json:"totalTrainingSamples"`
	TotalPredictions     int64             `json:"totalPredictions"`
	UptimeSec            string            `json:"uptimeSec"`
	ReplayBufferSize     int32             `json:"replayBufferSize"`
	ReplayBufferCapacity int32             `json:"replayBufferCapacity"`
	Models               []BrainMLModelDTO `json:"models"`
	CPUUsagePct          string            `json:"cpuUsagePct"`
	MemoryMB             string            `json:"memoryMb"`
	LastTrainMs          int64             `json:"lastTrainMs"`
	AvgPredictionMs      string            `json:"avgPredictionMs"`
	// Client-side metrics
	ClientConnected bool  `json:"clientConnected"`
	ClientHealthy   bool  `json:"clientHealthy"`
	TotalCalls      int64 `json:"totalCalls"`
	TotalErrors     int64 `json:"totalErrors"`
	AvgLatencyMs    int64 `json:"avgLatencyMs"`
	// V2 fields
	FeatureStoreSize    int32  `json:"featureStoreSize"`
	PoolsTracked        int32  `json:"poolsTracked"`
	V2ModelsCount       int32  `json:"v2ModelsCount"`
	TotalModelsCount    int32  `json:"totalModelsCount"`
	ActiveHypotheses    int32  `json:"activeHypotheses"`
	ConfirmedHypotheses int32  `json:"confirmedHypotheses"`
	RejectedHypotheses  int32  `json:"rejectedHypotheses"`
	OpinionsCount       int32  `json:"opinionsCount"`
	TotalMissedProfit   string `json:"totalMissedProfit"`
	WorstMiss           string `json:"worstMiss"`
	WhatIfQueueSize     int32  `json:"whatIfQueueSize"`
	CuriosityActive     int32  `json:"curiosityTasksActive"`
	MetaLearnerStatus   string `json:"metaLearnerStatus"`
	MemoryUsageMBV2     string `json:"memoryUsageMb"`
}

// BrainMLModelDTO represents a single ML model's info.
type BrainMLModelDTO struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	Parameters   int32  `json:"parameters"`
	Accuracy     string `json:"accuracy"`
	Loss         string `json:"loss"`
	TrainCount   int64  `json:"trainCount"`
	PredictCount int64  `json:"predictCount"`
}

// BrainMLChainDTO represents ML chain ranking for the frontend.
type BrainMLChainDTO struct {
	Chain                string `json:"chain"`
	TotalOpportunities   int64  `json:"totalOpportunities"`
	RealOpportunities    int64  `json:"realOpportunities"`
	PhantomOpportunities int64  `json:"phantomOpportunities"`
	TotalTrades          int64  `json:"totalTrades"`
	SuccessfulTrades     int64  `json:"successfulTrades"`
	TotalProfitUSD       string `json:"totalProfitUsd"`
	QualityScore         string `json:"qualityScore"`
	SuccessRate          string `json:"successRate"`
	IsEnabled            bool   `json:"isEnabled"`
	DisabledReason       string `json:"disabledReason,omitempty"`
}

// BrainMLRecommendationDTO represents a single ML recommendation.
type BrainMLRecommendationDTO struct {
	Type       string `json:"type"`
	Target     string `json:"target"`
	Reason     string `json:"reason"`
	Confidence string `json:"confidence"`
	Impact     string `json:"impact"`
}

// BrainMLHealthDTO represents the ML health check result.
type BrainMLHealthDTO struct {
	Connected bool   `json:"connected"`
	Healthy   bool   `json:"healthy"`
	Status    string `json:"status"`
}

// Handlers

// GetModelStats returns ML model statistics.
// GET /api/v1/brain/ml/stats
func (h *BrainMLHandler) GetModelStats(c *gin.Context) {
	if h.mlClient == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "ML client not available",
			Time:    time.Now(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	stats, err := h.mlClient.GetModelStats(ctx)
	if err != nil {
		logger.Error("Failed to get ML model stats",
			logger.Err(err),
		)
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Failed to get ML model stats: service unavailable",
			Time:    time.Now(),
		})
		return
	}

	// Get client-side connection metrics
	clientStats := h.mlClient.GetStats()

	// Transform model info
	modelDTOs := make([]BrainMLModelDTO, 0, len(stats.Models))
	for _, m := range stats.Models {
		modelDTOs = append(modelDTOs, BrainMLModelDTO{
			Name:         m.Name,
			Type:         m.Type,
			Parameters:   m.Parameters,
			Accuracy:     m.Accuracy,
			Loss:         m.Loss,
			TrainCount:   m.TrainCount,
			PredictCount: m.PredictCount,
		})
	}

	dto := BrainMLStatsDTO{
		TotalTrainingSamples: stats.TotalTrainingSamples,
		TotalPredictions:     stats.TotalPredictions,
		UptimeSec:            stats.UptimeSec,
		ReplayBufferSize:     stats.ReplayBufferSize,
		ReplayBufferCapacity: stats.ReplayBufferCapacity,
		Models:               modelDTOs,
		CPUUsagePct:          stats.CPUUsagePct,
		MemoryMB:             stats.MemoryMB,
		LastTrainMs:          stats.LastTrainMs,
		AvgPredictionMs:      stats.AvgPredictionMs,
	}

	// Attach client-side metrics (safe type assertions)
	if connected, ok := clientStats["connected"].(bool); ok {
		dto.ClientConnected = connected
	}
	if healthy, ok := clientStats["healthy"].(bool); ok {
		dto.ClientHealthy = healthy
	}
	if totalCalls, ok := clientStats["total_calls"].(int64); ok {
		dto.TotalCalls = totalCalls
	}
	if totalErrors, ok := clientStats["total_errors"].(int64); ok {
		dto.TotalErrors = totalErrors
	}
	if avgLatency, ok := clientStats["avg_latency_ms"].(int64); ok {
		dto.AvgLatencyMs = avgLatency
	}

	// Try to get V2 stats
	v2Stats, v2Err := h.mlClient.GetV2Stats(ctx)
	if v2Err == nil && v2Stats != nil {
		dto.FeatureStoreSize = v2Stats.FeatureStoreSize
		dto.PoolsTracked = v2Stats.PoolsTracked
		dto.V2ModelsCount = v2Stats.V2ModelsCount
		dto.TotalModelsCount = v2Stats.TotalModels
		dto.ActiveHypotheses = v2Stats.ActiveHypotheses
		dto.ConfirmedHypotheses = v2Stats.ConfirmedHypotheses
		dto.RejectedHypotheses = v2Stats.RejectedHypotheses
		dto.OpinionsCount = v2Stats.OpinionsCount
		dto.TotalMissedProfit = v2Stats.TotalMissedProfit
		dto.WorstMiss = v2Stats.WorstMiss
		dto.WhatIfQueueSize = v2Stats.WhatIfQueueSize
		dto.CuriosityActive = v2Stats.CuriosityActive
		dto.MetaLearnerStatus = v2Stats.MetaLearnerStatus
		dto.MemoryUsageMBV2 = v2Stats.MemoryUsageMB
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    dto,
		Time:    time.Now(),
	})
}

// GetChainRanking returns ML chain ranking.
// GET /api/v1/brain/ml/chains
func (h *BrainMLHandler) GetChainRanking(c *gin.Context) {
	if h.mlClient == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "ML client not available",
			Time:    time.Now(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	chains, err := h.mlClient.GetChainRanking(ctx)
	if err != nil {
		logger.Error("Failed to get ML chain ranking",
			logger.Err(err),
		)
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Failed to get ML chain ranking: service unavailable",
			Time:    time.Now(),
		})
		return
	}

	dtos := make([]BrainMLChainDTO, 0, len(chains))
	for _, ch := range chains {
		dtos = append(dtos, BrainMLChainDTO{
			Chain:                ch.Chain,
			TotalOpportunities:   ch.TotalOpportunities,
			RealOpportunities:    ch.RealOpportunities,
			PhantomOpportunities: ch.PhantomOpportunities,
			TotalTrades:          ch.TotalTrades,
			SuccessfulTrades:     ch.SuccessfulTrades,
			TotalProfitUSD:       ch.TotalProfitUSD.String(),
			QualityScore:         ch.QualityScore.String(),
			SuccessRate:          ch.SuccessRate.String(),
			IsEnabled:            ch.IsEnabled,
			DisabledReason:       ch.DisabledReason,
		})
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"count":  len(dtos),
			"chains": dtos,
		},
		Time: time.Now(),
	})
}

// GetRecommendations returns ML recommendations.
// GET /api/v1/brain/ml/recommendations
func (h *BrainMLHandler) GetRecommendations(c *gin.Context) {
	if h.mlClient == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "ML client not available",
			Time:    time.Now(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	recs, err := h.mlClient.GetRecommendations(ctx)
	if err != nil {
		logger.Error("Failed to get ML recommendations",
			logger.Err(err),
		)
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Failed to get ML recommendations: service unavailable",
			Time:    time.Now(),
		})
		return
	}

	dtos := make([]BrainMLRecommendationDTO, 0, len(recs))
	for _, r := range recs {
		dtos = append(dtos, BrainMLRecommendationDTO{
			Type:       r.Type,
			Target:     r.Target,
			Reason:     r.Reason,
			Confidence: r.Confidence,
			Impact:     r.Impact,
		})
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"count":           len(dtos),
			"recommendations": dtos,
		},
		Time: time.Now(),
	})
}

// GetHealth returns ML brain health status.
// GET /api/v1/brain/ml/health
func (h *BrainMLHandler) GetHealth(c *gin.Context) {
	if h.mlClient == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "ML client not available",
			Time:    time.Now(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()

	healthy, status, err := h.mlClient.HealthCheck(ctx)
	if err != nil {
		logger.Warn("ML health check failed",
			logger.Err(err),
		)
		// Return a valid response even on error -- the frontend
		// needs to know the service is unhealthy, not get a 500.
		c.JSON(http.StatusOK, Response{
			Success: true,
			Data: BrainMLHealthDTO{
				Connected: h.mlClient.IsConnected(),
				Healthy:   false,
				Status:    "health check failed",
			},
			Time: time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: BrainMLHealthDTO{
			Connected: h.mlClient.IsConnected(),
			Healthy:   healthy,
			Status:    status,
		},
		Time: time.Now(),
	})
}

// GetModelStatsForWS returns model stats in a format suitable for WebSocket broadcast.
// This is called by the server's periodic broadcast goroutine, not directly as a handler.
func (h *BrainMLHandler) GetModelStatsForWS(ctx context.Context) (interface{}, error) {
	if h.mlClient == nil {
		return nil, nil
	}

	stats, err := h.mlClient.GetModelStats(ctx)
	if err != nil {
		return nil, err
	}

	clientStats := h.mlClient.GetStats()

	modelDTOs := make([]BrainMLModelDTO, 0, len(stats.Models))
	for _, m := range stats.Models {
		modelDTOs = append(modelDTOs, BrainMLModelDTO{
			Name:         m.Name,
			Type:         m.Type,
			Parameters:   m.Parameters,
			Accuracy:     m.Accuracy,
			Loss:         m.Loss,
			TrainCount:   m.TrainCount,
			PredictCount: m.PredictCount,
		})
	}

	dto := BrainMLStatsDTO{
		TotalTrainingSamples: stats.TotalTrainingSamples,
		TotalPredictions:     stats.TotalPredictions,
		UptimeSec:            stats.UptimeSec,
		ReplayBufferSize:     stats.ReplayBufferSize,
		ReplayBufferCapacity: stats.ReplayBufferCapacity,
		Models:               modelDTOs,
		CPUUsagePct:          stats.CPUUsagePct,
		MemoryMB:             stats.MemoryMB,
		LastTrainMs:          stats.LastTrainMs,
		AvgPredictionMs:      stats.AvgPredictionMs,
	}

	if connected, ok := clientStats["connected"].(bool); ok {
		dto.ClientConnected = connected
	}
	if healthy, ok := clientStats["healthy"].(bool); ok {
		dto.ClientHealthy = healthy
	}
	if totalCalls, ok := clientStats["total_calls"].(int64); ok {
		dto.TotalCalls = totalCalls
	}
	if totalErrors, ok := clientStats["total_errors"].(int64); ok {
		dto.TotalErrors = totalErrors
	}
	if avgLatency, ok := clientStats["avg_latency_ms"].(int64); ok {
		dto.AvgLatencyMs = avgLatency
	}

	// Try to get V2 stats
	v2Stats, v2Err := h.mlClient.GetV2Stats(ctx)
	if v2Err == nil && v2Stats != nil {
		dto.FeatureStoreSize = v2Stats.FeatureStoreSize
		dto.PoolsTracked = v2Stats.PoolsTracked
		dto.V2ModelsCount = v2Stats.V2ModelsCount
		dto.TotalModelsCount = v2Stats.TotalModels
		dto.ActiveHypotheses = v2Stats.ActiveHypotheses
		dto.ConfirmedHypotheses = v2Stats.ConfirmedHypotheses
		dto.RejectedHypotheses = v2Stats.RejectedHypotheses
		dto.OpinionsCount = v2Stats.OpinionsCount
		dto.TotalMissedProfit = v2Stats.TotalMissedProfit
		dto.WorstMiss = v2Stats.WorstMiss
		dto.WhatIfQueueSize = v2Stats.WhatIfQueueSize
		dto.CuriosityActive = v2Stats.CuriosityActive
		dto.MetaLearnerStatus = v2Stats.MetaLearnerStatus
		dto.MemoryUsageMBV2 = v2Stats.MemoryUsageMB
	}

	return dto, nil
}
