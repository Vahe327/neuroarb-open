package handlers

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/interfaces"
	"neuroarb/pkg/logger"
)

// ScannerHandler handles scanner-related endpoints
type ScannerHandler struct {
	scanner interfaces.ScannerProvider
}

// NewScannerHandler creates a new scanner handler
func NewScannerHandler(scanner interfaces.ScannerProvider) *ScannerHandler {
	logger.Debug("Creating scanner handler",
		logger.Bool("scanner_nil", scanner == nil),
	)
	return &ScannerHandler{
		scanner: scanner,
	}
}

// GetStatus returns the current scanner status
func (h *ScannerHandler) GetStatus(c *gin.Context) {
	logger.Debug("Scanner status requested",
		logger.Bool("scanner_nil", h.scanner == nil),
	)

	if h.scanner == nil {
		logger.Warn("Scanner not available in handler")
		c.JSON(http.StatusServiceUnavailable, Response{
			Success: false,
			Error:   "Scanner not available",
			Time:    time.Now(),
		})
		return
	}

	status := h.scanner.GetStatus()
	logger.Debug("Got scanner status",
		logger.Bool("status_nil", status == nil),
	)

	c.JSON(http.StatusOK, Response{
		Success: true,
		Data:    status,
		Time:    time.Now(),
	})
}
