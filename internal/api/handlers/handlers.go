package handlers

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"neuroarb/internal/config"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
)

// Handler holds all HTTP handlers
// ExecutionMonitorProvider provides real-time execution pipeline data.
type ExecutionMonitorProvider interface {
	GetExecutionMonitorData() interface{}
}

type Handler struct {
	app              interfaces.Application
	detector         interfaces.OpportunityProvider
	executor         interfaces.TradeExecutor
	risk             interfaces.RiskManager
	security         interfaces.SecurityChecker
	stateManager     *state.StateManager
	scanner          interfaces.ScannerProvider
	executionMonitor ExecutionMonitorProvider
}

// NewHandler creates a new handler
func NewHandler(
	application interfaces.Application,
	det interfaces.OpportunityProvider,
	exec interfaces.TradeExecutor,
	riskMgr interfaces.RiskManager,
	secChecker interfaces.SecurityChecker,
) *Handler {
	return &Handler{
		app:      application,
		detector: det,
		executor: exec,
		risk:     riskMgr,
		security: secChecker,
	}
}

// SetStateManager sets the state manager
func (h *Handler) SetStateManager(sm *state.StateManager) {
	h.stateManager = sm
}

// SetExecutionMonitor sets the execution monitor for cross-page data access.
func (h *Handler) SetExecutionMonitor(em ExecutionMonitorProvider) {
	h.executionMonitor = em
}

// SetScanner sets the scanner provider for token symbol resolution
func (h *Handler) SetScanner(s interfaces.ScannerProvider) {
	h.scanner = s
}

// Response represents a standard API response
type Response struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data,omitempty"`
	Error   string      `json:"error,omitempty"`
	Time    time.Time   `json:"time"`
}

// TradeLegDTO represents a single leg in the trade path for HTTP response
type TradeLegDTO struct {
	Index          int    `json:"index"`
	DEX            string `json:"dex"`
	TokenIn        string `json:"tokenIn"`
	TokenOut       string `json:"tokenOut"`
	TokenInSymbol  string `json:"tokenInSymbol"`
	TokenOutSymbol string `json:"tokenOutSymbol"`
	Price          string `json:"price"`
	PoolFee        int    `json:"poolFee"`
	PriceImpact    string `json:"priceImpact,omitempty"`
}

// OpportunityDTO is the frontend-expected opportunity format
type OpportunityDTO struct {
	ID                 string        `json:"id"`
	Chain              string        `json:"chain"`
	Type               string        `json:"type"`
	Tokens             []string      `json:"tokens"`
	TokenAddresses     []string      `json:"tokenAddresses"`
	Dexes              []string      `json:"dexes"`
	Path               []TradeLegDTO `json:"path"`
	SpreadPercent      float64       `json:"spreadPercent"`
	LiquidityUsd       float64       `json:"liquidityUsd"`
	GrossProfitUsd     float64       `json:"grossProfitUsd"`
	EstimatedProfitUsd float64       `json:"estimatedProfitUsd"`
	GasCostUsd         float64       `json:"gasCostUsd"`
	NetProfitUsd       float64       `json:"netProfitUsd"`
	SafetyScore        int           `json:"safetyScore"`
	Timestamp          string        `json:"timestamp"`
	ExpiresAt          string        `json:"expiresAt"`
	TradeAmountUsd     float64       `json:"tradeAmountUsd"`
	LiquidityImpact    string        `json:"liquidityImpact,omitempty"`
	EstimatedProfitPct string        `json:"estimatedProfitPct,omitempty"`
}

// HealthCheck handles health check requests
func (h *Handler) HealthCheck(c *gin.Context) {
	status := "healthy"
	if h.app != nil && !h.app.IsRunning() {
		status = "unhealthy"
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"status":  status,
			"version": "1.0.0",
		},
		Time: time.Now(),
	})
}

// GetStatus returns application status
func (h *Handler) GetStatus(c *gin.Context) {
	if h.app == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Application not available",
			Time:    time.Now(),
		})
		return
	}

	status := h.app.GetStatus()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    status,
		Time:    time.Now(),
	})
}

// GetConfig returns safe configuration (without secrets)
func (h *Handler) GetConfig(c *gin.Context) {
	cfg := config.Get()
	if cfg == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Configuration not available",
			Time:    time.Now(),
		})
		return
	}

	// Return safe config without secrets
	safeConfig := gin.H{
		"environment":   cfg.App.Environment,
		"trading_mode":  cfg.Trading.Mode,
		"scan_interval": cfg.Trading.ScanInterval,
		"chains": gin.H{
			"ton": gin.H{
				"enabled": cfg.Chains.TON.Enabled,
			},
			"bsc": gin.H{
				"enabled": cfg.Chains.BSC.Enabled,
			},
			"arbitrum": gin.H{
				"enabled": cfg.Chains.Arbitrum.Enabled,
			},
		},
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    safeConfig,
		Time:    time.Now(),
	})
}

// OpportunityFilterSettings holds user-configured filter settings
type OpportunityFilterSettings struct {
	MinSpreadPct    float64
	MaxSpreadPct    float64
	MinProfitUSD    float64
	MaxProfitUSD    float64
	MinLiquidityUSD float64
}

// DefaultFilterSettings returns default filter settings if detector not available
func DefaultFilterSettings() OpportunityFilterSettings {
	return OpportunityFilterSettings{
		MinSpreadPct:    0.05,  // 0.05% minimum spread
		MaxSpreadPct:    100.0, // 100% maximum spread
		MinProfitUSD:    0.05,  // $0.05 minimum profit
		MaxProfitUSD:    50000, // $50k maximum (filter out unrealistic)
		MinLiquidityUSD: 100,   // $100 minimum liquidity
	}
}

// checksumEVMAddr returns EIP-55 checksummed address for EVM chains.
func checksumEVMAddr(addr string) string {
	if strings.HasPrefix(addr, "0x") || strings.HasPrefix(addr, "0X") {
		return common.HexToAddress(addr).Hex()
	}
	return addr
}

// transformOpportunityWithDebug converts opportunity with filtering and full path data
func (h *Handler) transformOpportunityWithDebug(opp *interfaces.Opportunity, settings OpportunityFilterSettings, filteredBySpread, filteredByProfit, filteredByLiquidity *int) *OpportunityDTO {
	if opp == nil {
		return nil
	}

	// Extract DEXes from Path
	dexes := make([]string, 0)
	if opp.Path != nil {
		for _, leg := range opp.Path {
			if leg != nil && leg.DEX != "" {
				dexes = append(dexes, leg.DEX)
			}
		}
	}

	// Get raw values
	spreadPct, _ := opp.SpreadPct.Float64()
	estimatedProfit, _ := opp.EstimatedProfitUSD.Float64()
	gasCost, _ := opp.EstimatedGasUSD.Float64()
	liquidity, _ := opp.AvailableLiquidityUSD.Float64()
	tradeAmount, _ := opp.OptimalAmountInUSD.Float64()

	// FILTER using user settings (from client)
	if spreadPct < settings.MinSpreadPct || spreadPct > settings.MaxSpreadPct {
		*filteredBySpread++
		return nil
	}
	if estimatedProfit < settings.MinProfitUSD || estimatedProfit > settings.MaxProfitUSD {
		*filteredByProfit++
		return nil
	}
	if liquidity < settings.MinLiquidityUSD {
		*filteredByLiquidity++
		return nil
	}

	// Filter out dust/scam tokens with unrealistic prices in path legs
	if opp.Path != nil {
		for _, leg := range opp.Path {
			if leg == nil {
				continue
			}
			if p, _ := leg.Price.Float64(); p > 1e12 || (p > 0 && p < 1e-15) {
				// Price > 1 trillion or < 1 quadrillionth = clearly dust/scam
				return nil
			}
		}
	}

	// EstimatedProfitUSD from detector already has gas deducted (it IS net profit).
	// Gross = net + gas. Don't subtract gas again.
	grossProfit := estimatedProfit + gasCost
	netProfit := estimatedProfit // already net
	if netProfit < 0 {
		netProfit = 0
	}

	safetyScore := ComputeSafetyScore(opp, liquidity, spreadPct, gasCost, estimatedProfit)

	// Resolve token symbols
	symbols := make([]string, len(opp.Tokens))
	tokenAddresses := make([]string, len(opp.Tokens))
	for i, addr := range opp.Tokens {
		tokenAddresses[i] = checksumEVMAddr(addr)
		if h.scanner != nil {
			symbols[i] = h.scanner.GetTokenSymbol(opp.Chain, addr)
		} else {
			symbols[i] = addr
		}
	}

	// Build path legs with per-DEX prices, fees, symbols
	pathLegs := make([]TradeLegDTO, 0, len(opp.Path))
	if opp.Path != nil {
		for _, leg := range opp.Path {
			if leg == nil {
				continue
			}
			tokenInSym := leg.TokenIn
			tokenOutSym := leg.TokenOut
			if h.scanner != nil {
				tokenInSym = h.scanner.GetTokenSymbol(opp.Chain, leg.TokenIn)
				tokenOutSym = h.scanner.GetTokenSymbol(opp.Chain, leg.TokenOut)
			}
			priceStr := ""
			if !leg.Price.IsZero() {
				priceStr = leg.Price.String()
			}
			pathLegs = append(pathLegs, TradeLegDTO{
				Index:          leg.Index,
				DEX:            leg.DEX,
				TokenIn:        checksumEVMAddr(leg.TokenIn),
				TokenOut:       checksumEVMAddr(leg.TokenOut),
				TokenInSymbol:  tokenInSym,
				TokenOutSymbol: tokenOutSym,
				Price:          priceStr,
				PoolFee:        int(leg.PoolFee),
			})
		}
	}

	return &OpportunityDTO{
		ID:                 opp.ID,
		Chain:              opp.Chain,
		Type:               opp.Type,
		Tokens:             symbols,
		TokenAddresses:     tokenAddresses,
		Dexes:              dexes,
		Path:               pathLegs,
		SpreadPercent:      spreadPct,
		LiquidityUsd:       liquidity,
		GrossProfitUsd:     grossProfit,
		EstimatedProfitUsd: netProfit,
		GasCostUsd:         gasCost,
		NetProfitUsd:       netProfit,
		SafetyScore:        safetyScore,
		Timestamp:          opp.DetectedAt.Format(time.RFC3339),
		ExpiresAt:          opp.ExpiresAt.Format(time.RFC3339),
		TradeAmountUsd:     tradeAmount,
		LiquidityImpact: func() string {
			if !opp.LiquidityImpact.IsZero() {
				return opp.LiquidityImpact.String()
			}
			return ""
		}(),
		EstimatedProfitPct: func() string {
			if !opp.EstimatedProfitPct.IsZero() {
				return opp.EstimatedProfitPct.String()
			}
			return ""
		}(),
	}
}

// GetOpportunities returns current opportunities
func (h *Handler) GetOpportunities(c *gin.Context) {
	if h.detector == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Detector not available",
			Time:    time.Now(),
		})
		return
	}

	opportunities := h.detector.GetOpportunities()

	// Get filter settings: start with detector settings, then allow query param overrides
	settings := DefaultFilterSettings()
	minSpreadBps, minProfitUSD, _, minLiquidityUSD := h.detector.GetSettings()
	if minSpreadBps > 0 {
		settings.MinSpreadPct = float64(minSpreadBps) / 100.0 // bps to percent
	}
	minProfitFloat, _ := minProfitUSD.Float64()
	if minProfitFloat > 0 {
		settings.MinProfitUSD = minProfitFloat
	}
	minLiquidityFloat, _ := minLiquidityUSD.Float64()
	if minLiquidityFloat > 0 {
		settings.MinLiquidityUSD = minLiquidityFloat
	}

	// Allow query parameter overrides for filter settings
	if qMinSpread := c.Query("minSpread"); qMinSpread != "" {
		var v float64
		if n, err := fmt.Sscanf(qMinSpread, "%f", &v); n == 1 && err == nil && v >= 0 {
			settings.MinSpreadPct = v
		}
	}
	if qMaxSpread := c.Query("maxSpread"); qMaxSpread != "" {
		var v float64
		if n, err := fmt.Sscanf(qMaxSpread, "%f", &v); n == 1 && err == nil && v > 0 {
			settings.MaxSpreadPct = v
		}
	}
	if qMinProfit := c.Query("minProfit"); qMinProfit != "" {
		var v float64
		if n, err := fmt.Sscanf(qMinProfit, "%f", &v); n == 1 && err == nil && v >= 0 {
			settings.MinProfitUSD = v
		}
	}
	if qMaxProfit := c.Query("maxProfit"); qMaxProfit != "" {
		var v float64
		if n, err := fmt.Sscanf(qMaxProfit, "%f", &v); n == 1 && err == nil && v > 0 {
			settings.MaxProfitUSD = v
		}
	}
	if qMinLiquidity := c.Query("minLiquidity"); qMinLiquidity != "" {
		var v float64
		if n, err := fmt.Sscanf(qMinLiquidity, "%f", &v); n == 1 && err == nil && v >= 0 {
			settings.MinLiquidityUSD = v
		}
	}

	// Debug: log before transformation
	byChain := make(map[string]int)
	byType := make(map[string]int)
	for _, opp := range opportunities {
		byChain[opp.Chain]++
		byType[opp.Type]++
	}
	logger.Debug("Handler received opportunities from detector",
		logger.Int("count", len(opportunities)),
		logger.Any("by_chain", byChain),
		logger.Any("by_type", byType),
		logger.Float64("min_spread_pct", settings.MinSpreadPct),
		logger.Float64("min_profit_usd", settings.MinProfitUSD),
		logger.Float64("min_liquidity_usd", settings.MinLiquidityUSD),
	)

	// Transform to frontend format using user settings
	dtos := make([]*OpportunityDTO, 0, len(opportunities))
	filteredBySpread := 0
	filteredByProfit := 0
	filteredByLiquidity := 0

	for _, opp := range opportunities {
		dto := h.transformOpportunityWithDebug(opp, settings, &filteredBySpread, &filteredByProfit, &filteredByLiquidity)
		if dto != nil {
			dtos = append(dtos, dto)
		}
	}

	// Debug: log after transformation
	if len(opportunities) > 0 {
		logger.Debug("Handler transformation complete",
			logger.Int("input", len(opportunities)),
			logger.Int("output", len(dtos)),
			logger.Int("filtered_by_spread", filteredBySpread),
			logger.Int("filtered_by_profit", filteredByProfit),
			logger.Int("filtered_by_liquidity", filteredByLiquidity),
		)
	}

	respData := gin.H{
		"count":         len(dtos),
		"opportunities": dtos,
	}

	// Include execution monitor data so Brain page can show graph scanner stats
	if h.executionMonitor != nil {
		respData["monitor"] = h.executionMonitor.GetExecutionMonitorData()
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    respData,
		Time:    time.Now(),
	})
}

// GetOpportunity returns a specific opportunity
func (h *Handler) GetOpportunity(c *gin.Context) {
	id := c.Param("id")

	if h.detector == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Detector not available",
			Time:    time.Now(),
		})
		return
	}

	opp, found := h.detector.GetOpportunity(id)
	if !found {
		c.JSON(http.StatusNotFound, Response{
			Success: false,
			Error:   "Opportunity not found",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    opp,
		Time:    time.Now(),
	})
}

// GetOpportunityHistory returns historical opportunities
func (h *Handler) GetOpportunityHistory(c *gin.Context) {
	if h.detector == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Detector not available",
			Time:    time.Now(),
		})
		return
	}

	// Parse query parameters
	chain := c.Query("chain")
	oppType := c.Query("type")

	minProfit := decimal.Zero
	if mp := c.Query("minProfit"); mp != "" {
		var minProfitFloat float64
		if n, err := fmt.Sscanf(mp, "%f", &minProfitFloat); n != 1 || err != nil {
			c.JSON(http.StatusBadRequest, Response{
				Success: false,
				Error:   fmt.Sprintf("invalid minProfit parameter: %q", mp),
				Time:    time.Now(),
			})
			return
		}
		minProfit = decimal.NewFromFloat(minProfitFloat)
	}

	var offset, limit int
	if o := c.Query("offset"); o != "" {
		if n, err := fmt.Sscanf(o, "%d", &offset); n != 1 || err != nil {
			c.JSON(http.StatusBadRequest, Response{
				Success: false,
				Error:   fmt.Sprintf("invalid offset parameter: %q", o),
				Time:    time.Now(),
			})
			return
		}
	}
	if l := c.Query("limit"); l != "" {
		if n, err := fmt.Sscanf(l, "%d", &limit); n != 1 || err != nil {
			c.JSON(http.StatusBadRequest, Response{
				Success: false,
				Error:   fmt.Sprintf("invalid limit parameter: %q", l),
				Time:    time.Now(),
			})
			return
		}
	}

	// Set defaults
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	opportunities, total, err := h.detector.GetOpportunityHistory(ctx, chain, oppType, minProfit, offset, limit)
	if err != nil {
		// Don't leak internal error details to client
		logger.Error("Failed to get opportunity history",
			logger.Err(err),
		)
		c.JSON(http.StatusInternalServerError, Response{
			Success: false,
			Error:   "Failed to get opportunity history",
			Time:    time.Now(),
		})
		return
	}

	// Calculate pagination info
	page := offset/limit + 1
	if limit > 0 {
		page = offset/limit + 1
	}
	totalPages := int(total) / limit
	if int(total)%limit > 0 {
		totalPages++
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"items":      opportunities,
			"total":      total,
			"page":       page,
			"pageSize":   limit,
			"totalPages": totalPages,
		},
		Time: time.Now(),
	})
}

// GetStats returns various statistics
func (h *Handler) GetStats(c *gin.Context) {
	stats := gin.H{}

	if h.stateManager != nil {
		stats["state"] = h.stateManager.GetStats()
	}

	if h.risk != nil {
		stats["daily"] = h.risk.GetDailyStats()
		stats["limits"] = h.risk.GetLimits()
	}

	if h.executor != nil {
		stats["pending_trades"] = h.executor.GetPendingTrades()
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    stats,
		Time:    time.Now(),
	})
}

// GetBalances returns wallet balances
func (h *Handler) GetBalances(c *gin.Context) {
	chain := c.Query("chain")

	if h.stateManager == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "State not available",
			Time:    time.Now(),
		})
		return
	}

	if chain != "" {
		chainBalances := h.stateManager.GetAllBalances(chain)
		if len(chainBalances) > 0 {
			c.JSON(http.StatusOK, Response{
				Success: true,
				Data:    chainBalances,
				Time:    time.Now(),
			})
			return
		}
		c.JSON(http.StatusNotFound, Response{
			Success: false,
			Error:   "Chain not found or no balances",
			Time:    time.Now(),
		})
		return
	}

	balances := h.stateManager.GetAllBalancesAllChains()
	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    balances,
		Time:    time.Now(),
	})
}

// GetPrices returns current prices
func (h *Handler) GetPrices(c *gin.Context) {
	chain := c.Query("chain")
	dexFilter := c.Query("dex")
	pair := c.Query("pair")

	if h.stateManager == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "State not available",
			Time:    time.Now(),
		})
		return
	}

	// If chain is specified, get prices for that chain only
	if chain != "" {
		chainPrices := h.stateManager.GetAllPricesForChain(chain)
		// Return empty prices instead of 404 - chain may be valid but no data loaded yet
		if len(chainPrices) == 0 {
			c.JSON(http.StatusOK, Response{
				Success: true,
				Data: gin.H{
					"chain":  chain,
					"prices": map[string]interface{}{},
				},
				Time: time.Now(),
			})
			return
		}

		// If pair is specified, filter by pair
		if pair != "" {
			if pairPrices, ok := chainPrices[pair]; ok {
				// If dex is specified, filter by dex
				if dexFilter != "" {
					if dexPrice, ok := pairPrices[dexFilter]; ok {
						c.JSON(http.StatusOK, Response{
							Success: true,
							Data:    dexPrice,
							Time:    time.Now(),
						})
						return
					}
					c.JSON(http.StatusNotFound, Response{
						Success: false,
						Error:   "DEX not found for pair",
						Time:    time.Now(),
					})
					return
				}
				c.JSON(http.StatusOK, Response{
					Success: true,
					Data:    pairPrices,
					Time:    time.Now(),
				})
				return
			}
			c.JSON(http.StatusNotFound, Response{
				Success: false,
				Error:   "Pair not found",
				Time:    time.Now(),
			})
			return
		}

		c.JSON(http.StatusOK, Response{
			Success: true,
			Data:    chainPrices,
			Time:    time.Now(),
		})
		return
	}

	// Return all prices across all chains
	prices := h.stateManager.GetAllPrices()
	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    prices,
		Time:    time.Now(),
	})
}

// CheckToken performs a security check on a token
func (h *Handler) CheckToken(c *gin.Context) {
	chain := c.Query("chain")
	token := c.Query("token")

	if chain == "" || token == "" {
		c.JSON(http.StatusBadRequest, Response{
			Success: false,
			Error:   "chain and token parameters are required",
			Time:    time.Now(),
		})
		return
	}

	if h.security == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Security checker not available",
			Time:    time.Now(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	result, err := h.security.CheckToken(ctx, chain, token)
	if err != nil {
		// Don't leak internal error details to client
		logger.Error("Security check failed",
			logger.String("chain", chain),
			logger.String("token", token),
			logger.Err(err),
		)
		c.JSON(http.StatusInternalServerError, Response{
			Success: false,
			Error:   "Security check failed",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    result,
		Time:    time.Now(),
	})
}

// PauseTrading pauses trading
func (h *Handler) PauseTrading(c *gin.Context) {
	if h.app == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Application not available",
			Time:    time.Now(),
		})
		return
	}

	h.app.Pause()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"status": "paused",
		},
		Time: time.Now(),
	})
}

// ResumeTrading resumes trading
func (h *Handler) ResumeTrading(c *gin.Context) {
	if h.app == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Application not available",
			Time:    time.Now(),
		})
		return
	}

	h.app.Resume()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"status": "resumed",
		},
		Time: time.Now(),
	})
}

// GetRiskLimits returns risk limits
func (h *Handler) GetRiskLimits(c *gin.Context) {
	if h.risk == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Risk manager not available",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    h.risk.GetLimits(),
		Time:    time.Now(),
	})
}

// GetDailyStats returns daily trading stats
func (h *Handler) GetDailyStats(c *gin.Context) {
	if h.risk == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Risk manager not available",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    h.risk.GetDailyStats(),
		Time:    time.Now(),
	})
}

// EnableTrading enables trading
func (h *Handler) EnableTrading(c *gin.Context) {
	if h.app == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Application not available",
			Time:    time.Now(),
		})
		return
	}

	h.app.Resume()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"trading_enabled": true,
		},
		Time: time.Now(),
	})
}

// DisableTrading disables trading
func (h *Handler) DisableTrading(c *gin.Context) {
	if h.app == nil {
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Application not available",
			Time:    time.Now(),
		})
		return
	}

	h.app.Pause()

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data: gin.H{
			"trading_enabled": false,
		},
		Time: time.Now(),
	})
}

// ComputeSafetyScore calculates a safety score from real opportunity data.
// Factors: liquidity depth, spread reasonableness, gas/profit ratio, liquidity impact.
// Returns a score from 0-100.
func ComputeSafetyScore(opp *interfaces.Opportunity, liquidity, spreadPct, gasCost, estimatedProfit float64) int {
	score := 0

	// Factor 1: Liquidity depth (0-30 points)
	switch {
	case liquidity >= 500000:
		score += 30
	case liquidity >= 100000:
		score += 25
	case liquidity >= 50000:
		score += 20
	case liquidity >= 10000:
		score += 15
	case liquidity >= 1000:
		score += 8
	default:
		score += 2
	}

	// Factor 2: Spread reasonableness (0-25 points)
	switch {
	case spreadPct >= 0.1 && spreadPct <= 2.0:
		score += 25
	case spreadPct > 2.0 && spreadPct <= 5.0:
		score += 18
	case spreadPct > 5.0 && spreadPct <= 10.0:
		score += 10
	case spreadPct > 10.0:
		score += 3
	default:
		score += 5
	}

	// Factor 3: Gas/profit ratio (0-25 points)
	if estimatedProfit > 0 {
		gasProfitRatio := gasCost / estimatedProfit
		switch {
		case gasProfitRatio < 0.1:
			score += 25
		case gasProfitRatio < 0.25:
			score += 20
		case gasProfitRatio < 0.5:
			score += 12
		case gasProfitRatio < 0.75:
			score += 5
		default:
			score += 1
		}
	}

	// Factor 4: Liquidity impact (0-20 points)
	if opp != nil && !opp.LiquidityImpact.IsZero() {
		impact, _ := opp.LiquidityImpact.Float64()
		switch {
		case impact < 0.01:
			score += 20
		case impact < 0.03:
			score += 15
		case impact < 0.05:
			score += 10
		case impact < 0.1:
			score += 5
		default:
			score += 1
		}
	} else {
		score += 10
	}

	if score > 100 {
		score = 100
	}
	if score < 0 {
		score = 0
	}

	return score
}
