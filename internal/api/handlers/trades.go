package handlers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/models"
	"neuroarb/internal/storage/clickhouse"
)

// TradesHandler handles trade-related endpoints
type TradesHandler struct {
	storage *clickhouse.TradeStorage
}

// NewTradesHandler creates a new trades handler
func NewTradesHandler(storage *clickhouse.TradeStorage) *TradesHandler {
	return &TradesHandler{
		storage: storage,
	}
}

// GetTrades returns trades with filtering and pagination
// GET /api/v1/trades
func (h *TradesHandler) GetTrades(c *gin.Context) {
	filter := &models.TradeFilter{}

	// Parse query parameters
	if chain := c.Query("chain"); chain != "" {
		filter.Chain = models.ChainType(chain)
	}
	if status := c.Query("status"); status != "" {
		filter.Status = models.TradeStatus(status)
	}
	if tradeType := c.Query("type"); tradeType != "" {
		filter.Type = models.TradeType(tradeType)
	}
	filter.DateFrom = c.Query("dateFrom")
	filter.DateTo = c.Query("dateTo")

	if page, err := strconv.Atoi(c.DefaultQuery("page", "1")); err == nil {
		filter.Page = page
	} else {
		filter.Page = 1
	}
	if pageSize, err := strconv.Atoi(c.DefaultQuery("pageSize", "20")); err == nil {
		filter.PageSize = pageSize
	} else {
		filter.PageSize = 20
	}

	trades, total, err := h.storage.GetTrades(c.Request.Context(), filter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to retrieve trades",
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	totalPages := int(total) / filter.PageSize
	if int(total)%filter.PageSize > 0 {
		totalPages++
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: models.PaginatedResponse{
			Items:      trades,
			Total:      total,
			Page:       filter.Page,
			PageSize:   filter.PageSize,
			TotalPages: totalPages,
		},
		Time: time.Now(),
	})
}

// GetTrade returns a single trade by ID
// GET /api/v1/trades/:id
func (h *TradesHandler) GetTrade(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Trade ID is required",
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	trade, err := h.storage.GetTrade(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to retrieve trade",
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	if trade == nil {
		c.JSON(http.StatusNotFound, models.Response{
			Success: false,
			Error:   "Trade not found",
			Code:    "NOT_FOUND",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"trade": trade,
		},
		Time: time.Now(),
	})
}

// GetRecentTrades returns the most recent trades
// GET /api/v1/trades/recent
func (h *TradesHandler) GetRecentTrades(c *gin.Context) {
	limit := 10
	if l, err := strconv.Atoi(c.DefaultQuery("limit", "10")); err == nil && l > 0 && l <= 100 {
		limit = l
	}

	trades, err := h.storage.GetRecentTrades(c.Request.Context(), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to retrieve recent trades",
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"trades": trades,
		},
		Time: time.Now(),
	})
}

// GetTradeStats returns trade statistics
// GET /api/v1/trades/stats
func (h *TradesHandler) GetTradeStats(c *gin.Context) {
	days := 30
	if d, err := strconv.Atoi(c.DefaultQuery("days", "30")); err == nil && d > 0 && d <= 365 {
		days = d
	}

	chain := c.Query("chain")

	stats, err := h.storage.GetTradeStats(c.Request.Context(), days, chain)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to retrieve trade statistics",
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"stats": stats,
		},
		Time: time.Now(),
	})
}
