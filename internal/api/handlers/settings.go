package handlers

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"neuroarb/internal/models"
	"neuroarb/internal/storage/postgres"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

// DetectorSettingsUpdater interface for updating detector settings
type DetectorSettingsUpdater interface {
	UpdateSettings(minSpreadPct, minProfitUSD, maxSlippagePct, minLiquidityUSD decimal.Decimal)
	UpdateRiskSettings(maxTradeUSD decimal.Decimal)
}

// ExecutionLoopModeUpdater allows settings handler to propagate trading mode changes
type ExecutionLoopModeUpdater interface {
	SetTradingMode(mode string)
}

// SettingsHandler handles settings-related endpoints
type SettingsHandler struct {
	storage       *postgres.SettingsStorage
	detector      DetectorSettingsUpdater
	executionLoop ExecutionLoopModeUpdater
}

// NewSettingsHandler creates a new settings handler from PostgreSQL client
func NewSettingsHandler(pgClient *postgres.Client) *SettingsHandler {
	if pgClient == nil {
		return &SettingsHandler{}
	}

	storage, err := pgClient.GetSettingsStorage()
	if err != nil {
		return &SettingsHandler{}
	}

	return &SettingsHandler{
		storage: storage,
	}
}

// SetDetector sets the detector for settings updates
func (h *SettingsHandler) SetDetector(detector DetectorSettingsUpdater) {
	h.detector = detector
}

// SetExecutionLoop sets the execution loop for trading mode propagation
func (h *SettingsHandler) SetExecutionLoop(el ExecutionLoopModeUpdater) {
	h.executionLoop = el
}

// applyTradingSettingsToDetector applies trading settings to the detector
func (h *SettingsHandler) applyTradingSettingsToDetector(settings *models.TradingSettings) {
	if h.detector == nil || settings == nil {
		return
	}

	h.detector.UpdateSettings(
		settings.MinSpreadPercent,
		settings.MinProfitUsd,
		settings.MaxSlippagePercent,
		settings.MinLiquidityUsd,
	)
	logger.Info("Applied trading settings to detector from client")
}

// storageAvailable checks if Postgres storage is connected.
// Returns false and responds with 503 if storage is nil.
func (h *SettingsHandler) storageAvailable(c *gin.Context) bool {
	if h.storage == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "Settings storage unavailable (PostgreSQL not connected)",
			Code:    "STORAGE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return false
	}
	return true
}

// applyTradingMode switches the transaction gate to a mode named in a request.
func (h *SettingsHandler) applyTradingMode(mode string) {
	txgate.SetMode(mode)
	if h.executionLoop != nil {
		h.executionLoop.SetTradingMode(mode)
	}
}

// effectiveTradingMode replaces a stored mode with the one the gate enforces.
func effectiveTradingMode(settings *models.TradingSettings) {
	if mode := txgate.Mode(); mode != "" && settings != nil {
		settings.Mode = models.TradingMode(mode)
	}
}

// GetSettings returns all settings
// GET /api/v1/settings
func (h *SettingsHandler) GetSettings(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	settings, err := h.storage.GetAllSettings(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get settings: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}
	effectiveTradingMode(settings.Trading)

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"settings": settings,
		},
		Time: time.Now(),
	})
}

// UpdateSettings updates all settings
// PUT /api/v1/settings
func (h *SettingsHandler) UpdateSettings(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	var settings models.AllSettings
	if err := c.ShouldBindJSON(&settings); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	var requestedMode string
	if settings.Trading != nil {
		requestedMode = string(settings.Trading.Mode)
	}
	// A mode that stops trading applies even if saving fails.
	if requestedMode != "" && requestedMode != txgate.ModeAuto {
		h.applyTradingMode(requestedMode)
	}

	// Get current settings and merge
	current, err := h.storage.GetAllSettings(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get current settings",
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	// Merge settings
	if settings.Trading != nil {
		current.Trading = settings.Trading
	}
	if requestedMode == "" {
		effectiveTradingMode(current.Trading)
	}
	if settings.Risk != nil {
		current.Risk = settings.Risk
	}
	if settings.Security != nil {
		current.Security = settings.Security
	}
	if settings.AI != nil {
		current.AI = settings.AI
	}
	if settings.Notifications != nil {
		current.Notifications = settings.Notifications
	}

	if err := h.storage.SaveAllSettings(c.Request.Context(), current); err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to save settings: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	if requestedMode == txgate.ModeAuto {
		h.applyTradingMode(requestedMode)
	}

	// Apply trading settings to detector
	if current.Trading != nil {
		h.applyTradingSettingsToDetector(current.Trading)
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"settings": current,
		},
		Time: time.Now(),
	})
}

// UpdateTradingSettings updates trading settings with merge (non-zero fields only).
// Zero-valued fields keep their current value.
// PUT /api/v1/settings/trading
func (h *SettingsHandler) UpdateTradingSettings(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	var incoming models.TradingSettings
	if err := c.ShouldBindJSON(&incoming); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	requestedMode := string(incoming.Mode)
	// A mode that stops trading applies even if saving fails.
	if requestedMode != "" && requestedMode != txgate.ModeAuto {
		h.applyTradingMode(requestedMode)
	}

	// Load current settings first to merge (not overwrite)
	current, err := h.storage.GetTradingSettings(c.Request.Context())
	if err != nil || current == nil {
		// No existing settings — use incoming as-is
		current = &incoming
	} else {
		// Merge: only overwrite non-zero fields from incoming
		if !incoming.MinSpreadPercent.IsZero() {
			current.MinSpreadPercent = incoming.MinSpreadPercent
		}
		if !incoming.MinLiquidityUsd.IsZero() {
			current.MinLiquidityUsd = incoming.MinLiquidityUsd
		}
		if !incoming.MaxSlippagePercent.IsZero() {
			current.MaxSlippagePercent = incoming.MaxSlippagePercent
		}
		if !incoming.MinProfitUsd.IsZero() {
			current.MinProfitUsd = incoming.MinProfitUsd
		}
		if !incoming.GasMultiplier.IsZero() {
			current.GasMultiplier = incoming.GasMultiplier
		}
		if !incoming.MaxGasCostUsd.IsZero() {
			current.MaxGasCostUsd = incoming.MaxGasCostUsd
		}
		if !incoming.MaxPriceImpactPct.IsZero() {
			current.MaxPriceImpactPct = incoming.MaxPriceImpactPct
		}
		if incoming.Mode != "" {
			current.Mode = incoming.Mode
		}
		if len(incoming.BaseAssets) > 0 {
			current.BaseAssets = incoming.BaseAssets
		}
	}

	if requestedMode == "" {
		effectiveTradingMode(current)
	}

	if err := h.storage.SaveTradingSettings(c.Request.Context(), current); err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to save settings: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	// Apply merged settings to detector
	h.applyTradingSettingsToDetector(current)

	if requestedMode == txgate.ModeAuto {
		h.applyTradingMode(requestedMode)
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"settings": current,
		},
		Time: time.Now(),
	})
}

// UpdateRiskSettings updates risk settings
// PUT /api/v1/settings/risk
func (h *SettingsHandler) UpdateRiskSettings(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	var settings models.RiskSettings
	if err := c.ShouldBindJSON(&settings); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	if err := h.storage.SaveRiskSettings(c.Request.Context(), &settings); err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to save settings: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	// Apply risk settings to detector (max trade amount)
	if h.detector != nil {
		h.detector.UpdateRiskSettings(settings.MaxTradeUsd)
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"settings": settings,
		},
		Time: time.Now(),
	})
}

// UpdateSecuritySettings updates security settings
// PUT /api/v1/settings/security
func (h *SettingsHandler) UpdateSecuritySettings(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	var settings models.SecuritySettings
	if err := c.ShouldBindJSON(&settings); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	if err := h.storage.SaveSecuritySettings(c.Request.Context(), &settings); err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to save settings: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"settings": settings,
		},
		Time: time.Now(),
	})
}

// UpdateAISettings updates AI settings
// PUT /api/v1/settings/ai
func (h *SettingsHandler) UpdateAISettings(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	var settings models.AISettings
	if err := c.ShouldBindJSON(&settings); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	if err := h.storage.SaveAISettings(c.Request.Context(), &settings); err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to save settings: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"settings": settings,
		},
		Time: time.Now(),
	})
}

// UpdateNotificationSettings updates notification settings
// PUT /api/v1/settings/notifications
func (h *SettingsHandler) UpdateNotificationSettings(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	var settings models.NotificationSettings
	if err := c.ShouldBindJSON(&settings); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	if err := h.storage.SaveNotificationSettings(c.Request.Context(), &settings); err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to save settings: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"settings": settings,
		},
		Time: time.Now(),
	})
}

// Token Lists

// GetWhitelist returns all whitelisted tokens
// GET /api/v1/tokens/whitelist
func (h *SettingsHandler) GetWhitelist(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	tokens, err := h.storage.GetWhitelist(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get whitelist: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"tokens": tokens,
		},
		Time: time.Now(),
	})
}

// AddToWhitelist adds a token to whitelist
// POST /api/v1/tokens/whitelist
func (h *SettingsHandler) AddToWhitelist(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	var req models.AddTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	// Use provided symbol/name or leave empty
	symbol := req.Symbol
	name := req.Name

	token, err := h.storage.AddToWhitelist(c.Request.Context(), req.Chain, req.Address, symbol, name)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to add to whitelist: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusCreated, models.Response{
		Success: true,
		Data: gin.H{
			"token": token,
		},
		Time: time.Now(),
	})
}

// RemoveFromWhitelist removes a token from whitelist
// DELETE /api/v1/tokens/whitelist/:chain/:address
func (h *SettingsHandler) RemoveFromWhitelist(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	chain := c.Param("chain")
	address := c.Param("address")

	if chain == "" || address == "" {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Chain and address are required",
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	if err := h.storage.RemoveFromWhitelist(c.Request.Context(), models.ChainType(chain), address); err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to remove from whitelist: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Time:    time.Now(),
	})
}

// GetBlacklist returns all blacklisted tokens
// GET /api/v1/tokens/blacklist
func (h *SettingsHandler) GetBlacklist(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	tokens, err := h.storage.GetBlacklist(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get blacklist: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"tokens": tokens,
		},
		Time: time.Now(),
	})
}

// AddToBlacklist adds a token to blacklist
// POST /api/v1/tokens/blacklist
func (h *SettingsHandler) AddToBlacklist(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	var req models.AddTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	symbol := ""
	name := ""

	token, err := h.storage.AddToBlacklist(c.Request.Context(), req.Chain, req.Address, symbol, name)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to add to blacklist: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusCreated, models.Response{
		Success: true,
		Data: gin.H{
			"token": token,
		},
		Time: time.Now(),
	})
}

// RemoveFromBlacklist removes a token from blacklist
// DELETE /api/v1/tokens/blacklist/:chain/:address
func (h *SettingsHandler) RemoveFromBlacklist(c *gin.Context) {
	if !h.storageAvailable(c) {
		return
	}

	chain := c.Param("chain")
	address := c.Param("address")

	if chain == "" || address == "" {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Chain and address are required",
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	if err := h.storage.RemoveFromBlacklist(c.Request.Context(), models.ChainType(chain), address); err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to remove from blacklist: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Time:    time.Now(),
	})
}
