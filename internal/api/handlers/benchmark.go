package handlers

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/benchmark"
)

// BenchmarkHandler serves benchmark timing statistics.
type BenchmarkHandler struct {
	tracker *benchmark.Tracker
}

// NewBenchmarkHandler creates a new BenchmarkHandler.
func NewBenchmarkHandler(tracker *benchmark.Tracker) *BenchmarkHandler {
	if tracker == nil {
		return nil
	}
	return &BenchmarkHandler{tracker: tracker}
}

// GetStats returns aggregate benchmark statistics for all pipeline sources.
// GET /api/v1/benchmark
func (h *BenchmarkHandler) GetStats(c *gin.Context) {
	if h.tracker == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Benchmark tracker not available",
			Time:    time.Now(),
		})
		return
	}

	// Optional: filter by source query param
	source := c.Query("source")
	if source != "" {
		stats := h.tracker.GetStatsForSource(source)
		if stats == nil {
			c.JSON(http.StatusNotFound, Response{
				Success: false,
				Error:   "No data for source: " + source,
				Time:    time.Now(),
			})
			return
		}
		c.JSON(http.StatusOK, Response{
			Success: true,
			Data:    stats,
			Time:    time.Now(),
		})
		return
	}

	allStats := h.tracker.GetStats()
	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    allStats,
		Time:    time.Now(),
	})
}
