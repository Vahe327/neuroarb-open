package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// IconHandler handles token icon endpoints
type IconHandler struct {
	iconRepo *postgres.IconRepository
}

// NewIconHandler creates a new icon handler
func NewIconHandler(iconRepo *postgres.IconRepository) *IconHandler {
	return &IconHandler{
		iconRepo: iconRepo,
	}
}

// GetIcon returns a cached token icon by chain and address.
// GET /api/v1/tokens/icon/:chain/:address
func (h *IconHandler) GetIcon(c *gin.Context) {
	chain := c.Param("chain")
	address := c.Param("address")

	if chain == "" || address == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "chain and address path parameters are required",
		})
		return
	}

	if h.iconRepo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "Icon service not available",
		})
		return
	}

	icon, err := h.iconRepo.GetIcon(c.Request.Context(), chain, address)
	if err != nil {
		logger.Error("Failed to get token icon",
			logger.String("chain", chain),
			logger.String("address", address),
			logger.Err(err),
		)
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to retrieve icon",
		})
		return
	}

	if icon == nil || len(icon.IconData) == 0 {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"error":   "Icon not found",
		})
		return
	}

	// Skip icons that were marked as not_found by the fetcher
	if icon.ContentType == "not_found" {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"error":   "Icon not found",
		})
		return
	}

	// ETag-based conditional response: if client sends If-None-Match and it matches, return 304
	if icon.ETag != "" {
		clientETag := c.GetHeader("If-None-Match")
		if clientETag == icon.ETag {
			c.Status(http.StatusNotModified)
			return
		}
	}

	// Set caching headers
	c.Header("Cache-Control", "public, max-age=86400")
	if icon.ETag != "" {
		c.Header("ETag", icon.ETag)
	}

	c.Data(http.StatusOK, icon.ContentType, icon.IconData)
}
