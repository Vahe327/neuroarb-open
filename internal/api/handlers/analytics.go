package handlers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"neuroarb/internal/models"
	"neuroarb/internal/storage/clickhouse"
	"neuroarb/pkg/logger"
)

// AnalyticsHandler handles analytics-related endpoints
type AnalyticsHandler struct {
	storage *clickhouse.TradeStorage
}

// NewAnalyticsHandler creates a new analytics handler
func NewAnalyticsHandler(storage *clickhouse.TradeStorage) *AnalyticsHandler {
	return &AnalyticsHandler{
		storage: storage,
	}
}

// GetDailyStats returns daily trading statistics
// GET /api/v1/analytics/daily
func (h *AnalyticsHandler) GetDailyStats(c *gin.Context) {
	if h.storage == nil {
		c.JSON(http.StatusOK, models.Response{
			Success: true,
			Data:    gin.H{"stats": []interface{}{}},
			Time:    time.Now(),
		})
		return
	}

	days := 30
	if d, err := strconv.Atoi(c.DefaultQuery("days", "30")); err == nil && d > 0 && d <= 365 {
		days = d
	}

	chain := c.Query("chain")

	stats, err := h.storage.GetDailyStats(c.Request.Context(), days, chain)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get daily stats: " + err.Error(),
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

// GetPnL returns P&L data over time
// GET /api/v1/analytics/pnl
func (h *AnalyticsHandler) GetPnL(c *gin.Context) {
	if h.storage == nil {
		c.JSON(http.StatusOK, models.Response{
			Success: true,
			Data: gin.H{
				"pnl": []interface{}{},
			},
			Time: time.Now(),
		})
		return
	}

	period := c.DefaultQuery("period", "month")

	// Calculate days based on period
	days := 30
	switch period {
	case "day":
		days = 1
	case "week":
		days = 7
	case "month":
		days = 30
	case "year":
		days = 365
	}

	// Get daily stats
	stats, err := h.storage.GetDailyStats(c.Request.Context(), days, "")
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get PnL data: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	// Convert to PnL entries with cumulative calculation
	pnl := make([]*models.PnLEntry, 0)
	cumulativePnl := decimal.Zero
	equity := decimal.NewFromInt(10000) // Starting equity (should come from config/balance)

	for i := len(stats) - 1; i >= 0; i-- {
		s := stats[i]
		dailyPnl := s.NetProfitUsd
		cumulativePnl = cumulativePnl.Add(dailyPnl)
		equity = equity.Add(dailyPnl)

		timestamp, err := time.Parse("2006-01-02", s.Date)
		if err != nil {
			logger.Warn("Failed to parse date in PnL calculation",
				logger.String("date", s.Date),
				logger.Err(err),
			)
			continue
		}
		pnl = append(pnl, &models.PnLEntry{
			Timestamp:     timestamp,
			Equity:        equity,
			DailyPnl:      dailyPnl,
			CumulativePnl: cumulativePnl,
		})
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"pnl": pnl,
		},
		Time: time.Now(),
	})
}

// GetTokenStats returns token-level trading statistics
// GET /api/v1/analytics/tokens
func (h *AnalyticsHandler) GetTokenStats(c *gin.Context) {
	days := 30
	if d, err := strconv.Atoi(c.DefaultQuery("days", "30")); err == nil && d > 0 && d <= 365 {
		days = d
	}

	// This would require a dedicated ClickHouse query
	// For now, return aggregated data from trades
	db := h.storage.GetDB()
	if db == nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Database not available",
			Code:    "DB_ERROR",
			Time:    time.Now(),
		})
		return
	}

	query := `SELECT
		arrayJoin(tokens) as token_addr,
		count() as total_trades,
		sum(toFloat64OrZero(amount_in)) as total_volume_usd,
		sum(profit_usd) as total_profit_usd,
		if(count() > 0, countIf(profit_usd > 0) / count() * 100, 0) as calculated_win_rate
	FROM trades
	WHERE timestamp >= now() - INTERVAL ? DAY
	GROUP BY token_addr
	ORDER BY total_volume_usd DESC
	LIMIT 50`

	rows, err := db.QueryContext(c.Request.Context(), query, days)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get token stats: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}
	defer rows.Close()

	tokens := make([]*models.TokenStats, 0)
	for rows.Next() {
		t := &models.TokenStats{}
		if err := rows.Scan(&t.Token, &t.Trades, &t.VolumeUsd, &t.ProfitUsd, &t.WinRate); err != nil {
			continue
		}
		t.Symbol = t.Token // Would need token info lookup
		tokens = append(tokens, t)
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"tokens": tokens,
		},
		Time: time.Now(),
	})
}

// GetChainStats returns chain-level trading statistics
// GET /api/v1/analytics/chains
func (h *AnalyticsHandler) GetChainStats(c *gin.Context) {
	days := 30
	if d, err := strconv.Atoi(c.DefaultQuery("days", "30")); err == nil && d > 0 && d <= 365 {
		days = d
	}

	db := h.storage.GetDB()
	if db == nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Database not available",
			Code:    "DB_ERROR",
			Time:    time.Now(),
		})
		return
	}

	query := `SELECT
		chain,
		count() as total_trades,
		sum(toFloat64OrZero(amount_in)) as total_volume_usd,
		sum(profit_usd) as total_profit_usd,
		if(count() > 0, countIf(profit_usd > 0) / count() * 100, 0) as calculated_win_rate,
		avg(execution_time_ms) as avg_exec_time
	FROM trades
	WHERE timestamp >= now() - INTERVAL ? DAY
	GROUP BY chain
	ORDER BY total_volume_usd DESC`

	rows, err := db.QueryContext(c.Request.Context(), query, days)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get chain stats: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}
	defer rows.Close()

	chains := make([]*models.ChainStats, 0)
	for rows.Next() {
		cs := &models.ChainStats{}
		var chain string
		if err := rows.Scan(&chain, &cs.Trades, &cs.VolumeUsd, &cs.ProfitUsd, &cs.WinRate, &cs.AvgExecutionTime); err != nil {
			continue
		}
		cs.Chain = models.ChainType(chain)
		chains = append(chains, cs)
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"chains": chains,
		},
		Time: time.Now(),
	})
}

// GetSummary returns overall analytics summary
// GET /api/v1/analytics/summary
func (h *AnalyticsHandler) GetSummary(c *gin.Context) {
	if h.storage == nil {
		c.JSON(http.StatusOK, models.Response{
			Success: true,
			Data: &models.AnalyticsSummary{
				TotalProfitUsd: decimal.Zero,
				TotalVolumeUsd: decimal.Zero,
			},
			Time: time.Now(),
		})
		return
	}

	days := 30
	if d, err := strconv.Atoi(c.DefaultQuery("days", "30")); err == nil && d > 0 && d <= 365 {
		days = d
	}

	// Get overall stats
	stats, err := h.storage.GetTradeStats(c.Request.Context(), days, "")
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get summary: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	// Get best and worst days
	db := h.storage.GetDB()
	if db == nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Database not available",
			Code:    "DB_ERROR",
			Time:    time.Now(),
		})
		return
	}

	var bestDay, worstDay *models.DayPnL

	// Best day
	bestQuery := `SELECT toString(toDate(timestamp)) as date, sum(profit_usd - gas_cost_usd) as profit
		FROM trades
		WHERE timestamp >= now() - INTERVAL ? DAY
		GROUP BY date
		ORDER BY profit DESC
		LIMIT 1`

	row := db.QueryRowContext(c.Request.Context(), bestQuery, days)
	bestDay = &models.DayPnL{}
	if err := row.Scan(&bestDay.Date, &bestDay.ProfitUsd); err != nil {
		bestDay = nil
	}

	// Worst day
	worstQuery := `SELECT toString(toDate(timestamp)) as date, sum(profit_usd - gas_cost_usd) as profit
		FROM trades
		WHERE timestamp >= now() - INTERVAL ? DAY
		GROUP BY date
		ORDER BY profit ASC
		LIMIT 1`

	row = db.QueryRowContext(c.Request.Context(), worstQuery, days)
	worstDay = &models.DayPnL{}
	if err := row.Scan(&worstDay.Date, &worstDay.ProfitUsd); err != nil {
		worstDay = nil
	}

	summary := &models.AnalyticsSummary{
		TotalProfitUsd: stats.NetProfitUsd,
		TotalVolumeUsd: stats.TotalVolumeUsd,
		TotalTrades:    stats.TotalTrades,
		WinRate:        stats.WinRate,
		BestDay:        bestDay,
		WorstDay:       worstDay,
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data:    summary,
		Time:    time.Now(),
	})
}
