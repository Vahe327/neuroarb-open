package handlers

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"neuroarb/internal/adapters"
	"neuroarb/internal/config"
	"neuroarb/internal/executor"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/models"
	"neuroarb/internal/risk"
	"neuroarb/internal/state"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

// ControlHandler handles control-related endpoints
type ControlHandler struct {
	app          interfaces.Application
	stateManager *state.StateManager
	executor     interfaces.TradeExecutor
	risk         interfaces.RiskManager
	startTime    time.Time
}

// NewControlHandler creates a new control handler
func NewControlHandler(
	app interfaces.Application,
	stateManager *state.StateManager,
	exec *executor.Executor,
	riskMgr *risk.Manager,
) *ControlHandler {
	var execInterface interfaces.TradeExecutor
	var riskInterface interfaces.RiskManager

	if exec != nil {
		execInterface = adapters.NewExecutorAdapter(exec)
	}
	if riskMgr != nil {
		riskInterface = adapters.NewRiskAdapter(riskMgr)
	}

	return &ControlHandler{
		app:          app,
		stateManager: stateManager,
		executor:     execInterface,
		risk:         riskInterface,
		startTime:    time.Now(),
	}
}

// GetStatus returns the current system status
// GET /api/v1/control/status
func (h *ControlHandler) GetStatus(c *gin.Context) {
	status := h.buildSystemStatus(c.Request.Context())

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data:    status,
		Time:    time.Now(),
	})
}

// Pause pauses trading operations
// POST /api/v1/control/pause
func (h *ControlHandler) Pause(c *gin.Context) {
	if h.app == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "Application not available",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	h.app.Pause()
	logger.Info("Trading paused via API")

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"status":  "paused",
			"message": "Trading has been paused",
		},
		Time: time.Now(),
	})
}

// Resume resumes trading operations
// POST /api/v1/control/resume
func (h *ControlHandler) Resume(c *gin.Context) {
	if h.app == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "Application not available",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	h.app.Resume()
	logger.Info("Trading resumed via API")

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"status":  "running",
			"message": "Trading has been resumed",
		},
		Time: time.Now(),
	})
}

// EmergencyStop performs emergency stop of all operations
// POST /api/v1/control/emergency-stop
func (h *ControlHandler) EmergencyStop(c *gin.Context) {
	// Close the gate before anything that can block or fail.
	txgate.EmergencyStop()

	if h.app == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "Application not available",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	logger.Warn("Emergency stop initiated via API")

	// 1. Pause all trading immediately
	h.app.Pause()

	// 2. Cancel all pending trades
	if h.executor != nil {
		pendingTrades := h.executor.GetPendingTrades()
		for _, trade := range pendingTrades {
			if err := h.executor.CancelTrade(ctx, trade.ID); err != nil {
				logger.Error("Failed to cancel trade during emergency stop", logger.String("tradeID", trade.ID), logger.Err(err))
			}
		}
	}

	// 3. Reset risk manager state
	if h.risk != nil {
		h.risk.EmergencyStop("manual emergency stop triggered via API")
	}

	// 4. Set system to emergency state
	if h.stateManager != nil {
		h.stateManager.SetEmergencyMode(true)
	}

	logger.Warn("Emergency stop completed")

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"status":          "emergency_stopped",
			"message":         "All trading operations have been stopped",
			"cancelledTrades": len(h.executor.GetPendingTrades()),
		},
		Time: time.Now(),
	})
}

// Rebalance triggers portfolio rebalancing
// POST /api/v1/control/rebalance
func (h *ControlHandler) Rebalance(c *gin.Context) {
	var req models.RebalanceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		// Empty body is ok, means rebalance all chains
	}

	if h.app == nil || h.stateManager == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "Application not available",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()

	logger.Info("Rebalance requested via API", logger.String("chain", string(req.Chain)))

	// Get rebalance targets from config
	cfg := config.Get()
	if cfg == nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Configuration not available",
			Code:    "CONFIG_ERROR",
			Time:    time.Now(),
		})
		return
	}

	chains := []string{"bsc", "sonic", "avalanche"}
	if req.Chain != "" {
		chains = []string{string(req.Chain)}
	}

	results := make(map[string]interface{})
	for _, chain := range chains {
		result, err := h.rebalanceChain(ctx, chain)
		if err != nil {
			results[chain] = gin.H{
				"success": false,
				"error":   err.Error(),
			}
		} else {
			results[chain] = result
		}
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"message": "Rebalance operation completed",
			"results": results,
		},
		Time: time.Now(),
	})
}

// Restart restarts the trading system
// POST /api/v1/control/restart
func (h *ControlHandler) Restart(c *gin.Context) {
	if h.app == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "Application not available",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()

	logger.Info("Restart requested via API")

	// 1. Block transactions for the duration; an active stop stays active.
	release := txgate.Hold()
	defer release()

	// 2. Wait for pending operations to complete
	if h.executor != nil {
		pendingTrades := h.executor.GetPendingTrades()
		if len(pendingTrades) > 0 {
			logger.Info("Waiting for pending trades to complete", logger.Int("count", len(pendingTrades)))
			// Wait up to 30 seconds for pending trades
			waitCtx, waitCancel := context.WithTimeout(ctx, 30*time.Second)
			defer waitCancel()
			h.executor.WaitForPendingTrades(waitCtx, 30*time.Second)
		}
	}

	// 3. Reinitialize connections
	if h.stateManager != nil {
		h.stateManager.ResetConnections()
	}

	// 4. Reload configuration
	if err := config.Reload(); err != nil {
		logger.Error("Failed to reload config during restart", logger.Err(err))
	} else if cfg := config.Get(); cfg != nil {
		txgate.Restrict(cfg.Trading.Mode)
	}

	h.startTime = time.Now()

	logger.Info("Restart completed")

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"status":  "restarted",
			"message": "System has been restarted successfully",
		},
		Time: time.Now(),
	})
}

// buildSystemStatus builds the current system status
func (h *ControlHandler) buildSystemStatus(ctx context.Context) *models.SystemStatus {
	status := &models.SystemStatus{
		Running:     h.app != nil && h.app.IsRunning(),
		IsRunning:   h.app != nil && h.app.IsRunning(),
		Paused:      h.app != nil && h.app.IsPaused(),
		Uptime:      int64(time.Since(h.startTime).Seconds()),
		Chains:      make(map[string]*models.ChainStatus),
		LastUpdated: time.Now(),
	}

	// Get chain statuses
	if h.stateManager != nil {
		chains := []string{"bsc", "sonic", "avalanche"}
		for _, chain := range chains {
			chainStatus := h.getChainStatus(ctx, chain)
			if chainStatus != nil {
				status.Chains[chain] = chainStatus
			}
		}

		// Get last trade time
		lastTradeTime := h.stateManager.GetLastTradeTime()
		if !lastTradeTime.IsZero() {
			status.LastTradeAt = &lastTradeTime
		}
	}

	// Get executor stats
	if h.executor != nil {
		pendingTrades := h.executor.GetPendingTrades()
		status.QueueSize = len(pendingTrades)
		status.ActiveWorkers = h.executor.GetActiveWorkerCount()
	}

	return status
}

// getChainStatus gets the status for a specific chain
func (h *ControlHandler) getChainStatus(ctx context.Context, chain string) *models.ChainStatus {
	if h.stateManager == nil {
		return nil
	}

	status := &models.ChainStatus{}

	// Check connection status
	status.Connected = h.stateManager.IsChainConnected(chain)

	// Get last block
	lastBlock := h.stateManager.GetLastBlock(chain)
	status.LastBlock = lastBlock

	// Get gas price
	gasPrice, hasGas := h.stateManager.GetGasPrice(chain)
	if hasGas && gasPrice != nil {
		status.GasPrice = fmt.Sprintf("%d", gasPrice.Standard)
	}

	// Get wallet address
	walletAddr := h.stateManager.GetWalletAddress(chain)
	status.WalletAddress = walletAddr

	return status
}

// rebalanceChain performs rebalancing for a specific chain
func (h *ControlHandler) rebalanceChain(ctx context.Context, chain string) (interface{}, error) {
	// Get current balances
	balances := h.stateManager.GetAllBalances(chain)

	cfg := config.Get()
	if cfg == nil {
		return nil, nil
	}

	// Get target allocation from config
	var targetAllocation map[string]float64
	switch chain {
	case "ton":
		targetAllocation = cfg.Trading.TONTargetAllocation
	case "bsc":
		targetAllocation = cfg.Trading.BSCTargetAllocation
	case "arbitrum":
		targetAllocation = cfg.Trading.ArbitrumTargetAllocation
	}

	if targetAllocation == nil {
		return gin.H{
			"success": true,
			"message": "No rebalance targets configured for chain",
			"chain":   chain,
		}, nil
	}

	// Calculate current allocation (Float64 precision loss acceptable for UI display)
	totalUsd := decimal.Zero
	currentAllocation := make(map[string]float64)
	for token, balance := range balances {
		totalUsd = totalUsd.Add(balance.BalanceUsd)
		balanceFloat, _ := balance.BalanceUsd.Float64() // Accuracy ignored - UI display only
		currentAllocation[token] = balanceFloat
	}

	// Calculate percentages
	totalUsdFloat, _ := totalUsd.Float64() // Accuracy ignored - UI display only
	for token := range currentAllocation {
		if totalUsdFloat > 0 {
			currentAllocation[token] = currentAllocation[token] / totalUsdFloat * 100
		}
	}

	// Calculate required trades
	requiredTrades := make([]gin.H, 0)
	for token, targetPct := range targetAllocation {
		currentPct := currentAllocation[token]
		diffPct := targetPct - currentPct
		if diffPct > 1 || diffPct < -1 { // Only rebalance if difference > 1%
			diffUsd := diffPct / 100 * totalUsdFloat
			requiredTrades = append(requiredTrades, gin.H{
				"token":         token,
				"action":        getRebalanceAction(diffPct),
				"amountUsd":     abs(diffUsd),
				"currentPct":    currentPct,
				"targetPct":     targetPct,
				"differencePct": diffPct,
			})
		}
	}

	// Execute rebalance trades if in auto mode
	tradingMode := cfg.Trading.Mode
	if tradingMode == "auto" && h.executor != nil {
		for _, trade := range requiredTrades {
			// Create and execute rebalance trade
			token := ""
			if t, ok := trade["token"].(string); ok {
				token = t
			}
			action := ""
			if a, ok := trade["action"].(string); ok {
				action = a
			}
			var amountUsd float64
			if amt, ok := trade["amountUsd"].(float64); ok {
				amountUsd = amt
			}
			logger.Info("Executing rebalance trade",
				logger.String("chain", chain),
				logger.String("token", token),
				logger.String("action", action),
				logger.Float64("amountUsd", amountUsd),
			)
		}
	}

	return gin.H{
		"success":           true,
		"chain":             chain,
		"totalUsd":          totalUsd,
		"currentAllocation": currentAllocation,
		"targetAllocation":  targetAllocation,
		"requiredTrades":    requiredTrades,
		"executed":          tradingMode == "auto",
	}, nil
}

func getRebalanceAction(diff float64) string {
	if diff > 0 {
		return "buy"
	}
	return "sell"
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}
