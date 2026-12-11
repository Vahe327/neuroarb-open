package handlers

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/config"
	"neuroarb/internal/models"
)

// ContractInfo represents a deployed contract
type ContractInfo struct {
	Chain   string `json:"chain"`
	Type    string `json:"type"` // "arbitrage" or "liquidation"
	Name    string `json:"name"`
	Address string `json:"address"`
}

// ContractsHandler handles contract-related endpoints
type ContractsHandler struct {
	cfg *config.Config
}

// NewContractsHandler creates a new contracts handler
func NewContractsHandler(cfg *config.Config) *ContractsHandler {
	return &ContractsHandler{cfg: cfg}
}

// activeChains returns chains that have a wallet address configured
func (h *ContractsHandler) activeChains() map[string]bool {
	active := make(map[string]bool)
	if h.cfg.Chains.BSC.Wallet.Address != "" {
		active["bsc"] = true
	}
	if h.cfg.Chains.Avalanche.Wallet.Address != "" {
		active["avalanche"] = true
	}
	if h.cfg.Chains.Sonic.Wallet.Address != "" {
		active["sonic"] = true
	}
	if h.cfg.Chains.Arbitrum.Wallet.Address != "" {
		active["arbitrum"] = true
	}
	return active
}

// GetContracts returns all deployed contract addresses for active chains
// GET /api/v1/contracts
func (h *ContractsHandler) GetContracts(c *gin.Context) {
	active := h.activeChains()
	seen := make(map[string]bool) // chain:address dedup key

	contracts := make([]ContractInfo, 0)

	add := func(chain, typ, name, addr string) {
		if addr == "" || !active[chain] {
			return
		}
		key := chain + ":" + addr
		if seen[key] {
			return
		}
		seen[key] = true
		contracts = append(contracts, ContractInfo{
			Chain:   chain,
			Type:    typ,
			Name:    name,
			Address: addr,
		})
	}

	// Arbitrage — primary flash bot contracts
	add("bsc", "arbitrage", "BSCFlashArbDirect", h.cfg.Executor.BSCFlashBotAddress)
	add("avalanche", "arbitrage", "AvalancheFlashBot", h.cfg.Executor.AvalancheFlashBotAddress)
	add("sonic", "arbitrage", "SonicFlashBot", h.cfg.Executor.SonicFlashBotAddress)
	add("arbitrum", "arbitrage", "ArbitrumFlashBot", h.cfg.Executor.ArbitrumFlashBotAddress)

	// SafeFlashArbitrage (legacy) — only if different address from FlashBot
	for chain, addr := range h.cfg.Executor.ContractAddresses {
		add(chain, "arbitrage", "SafeFlashArbitrage", addr)
	}

	// Liquidation contracts
	add("bsc", "liquidation", "LiquidationBot V5", h.cfg.Liquidation.BSCContractAddress)
	add("avalanche", "liquidation", "LiquidationBot V5", h.cfg.Liquidation.AvalancheContractAddress)
	add("sonic", "liquidation", "SonicLiquidationBot V6", h.cfg.Liquidation.SonicContractAddress)

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"contracts": contracts,
		},
		Time: time.Now(),
	})
}
