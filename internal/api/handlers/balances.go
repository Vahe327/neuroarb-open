package handlers

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"neuroarb/internal/interfaces"
	"neuroarb/internal/models"
	"neuroarb/internal/state"
	"neuroarb/internal/storage/clickhouse"
)

// BalancesHandler handles balance-related endpoints
type BalancesHandler struct {
	stateManager  *state.StateManager
	tradeStorage  *clickhouse.TradeStorage
	priceProvider interfaces.PriceProvider
}

// NewBalancesHandler creates a new balances handler
func NewBalancesHandler(
	stateManager *state.StateManager,
	tradeStorage *clickhouse.TradeStorage,
	priceProviders ...interfaces.PriceProvider,
) *BalancesHandler {
	var priceProvider interfaces.PriceProvider
	if len(priceProviders) > 0 {
		priceProvider = priceProviders[0]
	}

	return &BalancesHandler{
		stateManager:  stateManager,
		tradeStorage:  tradeStorage,
		priceProvider: priceProvider,
	}
}

// GetBalances returns balances for all chains or a specific chain
// GET /api/v1/balances
func (h *BalancesHandler) GetBalances(c *gin.Context) {
	chain := c.Query("chain")

	if h.stateManager == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "State manager not available",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	ctx := c.Request.Context()
	result := make([]*models.ChainBalance, 0)

	chains := []string{"ton", "bsc", "arbitrum", "base", "avalanche", "sonic", "solana"}
	if chain != "" {
		chains = []string{chain}
	}

	for _, ch := range chains {
		chainBalance := h.getChainBalance(ctx, ch)
		if chainBalance != nil {
			result = append(result, chainBalance)
		}
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"chains": result,
		},
		Time: time.Now(),
	})
}

// GetChainBalance returns balance for a specific chain
// GET /api/v1/balances/:chain
func (h *BalancesHandler) GetChainBalance(c *gin.Context) {
	chain := c.Param("chain")

	if h.stateManager == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "State manager not available",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	ctx := c.Request.Context()
	chainBalance := h.getChainBalance(ctx, chain)
	if chainBalance == nil {
		c.JSON(http.StatusNotFound, models.Response{
			Success: false,
			Error:   "Chain not found or no balances",
			Code:    "NOT_FOUND",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data:    chainBalance,
		Time:    time.Now(),
	})
}

// GetBalanceHistory returns balance history
// GET /api/v1/balances/history
func (h *BalancesHandler) GetBalanceHistory(c *gin.Context) {
	chain := c.Query("chain")
	days := 30
	if d, err := strconv.Atoi(c.DefaultQuery("days", "30")); err == nil && d > 0 && d <= 365 {
		days = d
	}

	if h.tradeStorage == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "Storage not available",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	history, err := h.tradeStorage.GetBalanceHistory(c.Request.Context(), chain, days)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to get balance history: " + err.Error(),
			Code:    "STORAGE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"history": history,
		},
		Time: time.Now(),
	})
}

// RefreshBalances forces a balance refresh
// POST /api/v1/balances/refresh
func (h *BalancesHandler) RefreshBalances(c *gin.Context) {
	chain := c.Query("chain")

	if h.stateManager == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "State manager not available",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	// Request balance refresh (non-blocking)
	if chain != "" {
		h.stateManager.RequestBalanceRefresh(chain)
	} else {
		h.stateManager.RequestBalanceRefresh("ton")
		h.stateManager.RequestBalanceRefresh("bsc")
		h.stateManager.RequestBalanceRefresh("arbitrum")
		h.stateManager.RequestBalanceRefresh("base")
		h.stateManager.RequestBalanceRefresh("avalanche")
		h.stateManager.RequestBalanceRefresh("sonic")
		h.stateManager.RequestBalanceRefresh("solana")
	}

	// Return 202 Accepted immediately instead of blocking with time.Sleep.
	// The client should poll GET /api/v1/balances to get updated data.
	c.JSON(http.StatusAccepted, models.Response{
		Success: true,
		Data: gin.H{
			"message": "Balance refresh requested. Poll GET /api/v1/balances for updated data.",
		},
		Time: time.Now(),
	})
}

// getChainBalance helper to get balance for a chain with proper format
func (h *BalancesHandler) getChainBalance(ctx context.Context, chain string) *models.ChainBalance {
	// Get real wallet address from StateManager first
	walletAddress := h.stateManager.GetWalletAddress(chain)

	balances := h.stateManager.GetAllBalances(chain)

	// If no wallet address AND no balances, return nil (truly no wallet)
	// If wallet exists but no balances synced yet, still return chain balance
	if walletAddress == "" && len(balances) == 0 {
		return nil
	}

	chainBalance := &models.ChainBalance{
		Chain:         models.ChainType(chain),
		WalletAddress: walletAddress,
		Tokens:        make([]*models.TokenBalance, 0),
	}

	totalUsd := decimal.Zero
	gasToken := getGasToken(chain)

	for tokenAddr, balanceInfo := range balances {
		// Convert raw balance (*big.Int) to human-readable using decimals
		humanBalance := "0"
		if balanceInfo.Balance != nil {
			humanBalance = decimal.NewFromBigInt(balanceInfo.Balance, -int32(balanceInfo.Decimals)).String()
		}

		tokenBalance := &models.TokenBalance{
			Token:      tokenAddr,
			Symbol:     balanceInfo.Symbol,
			Balance:    humanBalance,
			BalanceUsd: balanceInfo.BalanceUsd,
			Decimals:   balanceInfo.Decimals,
			Price:      balanceInfo.Price,
			Change24h:  decimal.Zero, // Will be fetched from price provider
		}

		// Get 24h change from price provider if available
		if h.priceProvider != nil {
			if change24h, ok := h.priceProvider.GetChange24h(chain, tokenAddr); ok {
				tokenBalance.Change24h = change24h
			}
		}

		totalUsd = totalUsd.Add(balanceInfo.BalanceUsd)
		chainBalance.Tokens = append(chainBalance.Tokens, tokenBalance)

		// Check if this is the gas token
		if tokenAddr == gasToken || balanceInfo.Symbol == gasToken {
			chainBalance.GasBalance = humanBalance
			chainBalance.GasBalanceUsd = balanceInfo.BalanceUsd
		}
	}

	chainBalance.TotalUsd = totalUsd

	return chainBalance
}

// getGasToken returns the native gas token for a chain
func getGasToken(chain string) string {
	switch chain {
	case "ton":
		return "TON"
	case "bsc":
		return "BNB"
	case "arbitrum":
		return "ETH"
	case "base":
		return "ETH"
	case "avalanche":
		return "AVAX"
	case "sonic":
		return "S"
	case "solana":
		return "SOL"
	default:
		return ""
	}
}
