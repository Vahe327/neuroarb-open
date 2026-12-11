package handlers

import (
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/models"
	"neuroarb/pkg/logger"
)

// AllowRegistrationEnv enables creating accounts besides the owner.
const AllowRegistrationEnv = "NEUROARB_ALLOW_REGISTRATION"

func registrationEnabled(configured bool) bool {
	enabled, err := strconv.ParseBool(os.Getenv(AllowRegistrationEnv))
	return configured || (err == nil && enabled)
}

// RequireOwner rejects authenticated users other than the owner. It must run
// after the JWT middleware.
func (h *AuthHandler) RequireOwner() gin.HandlerFunc {
	return func(c *gin.Context) {
		deny := func(status int, code, message string) {
			c.AbortWithStatusJSON(status, models.Response{
				Success: false,
				Error:   message,
				Code:    code,
				Time:    time.Now(),
			})
		}
		if h == nil || h.userService == nil {
			deny(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Authentication service is not configured")
			return
		}
		owner, err := h.userService.IsOwner(c.Request.Context(), c.GetString("userID"))
		if err != nil {
			logger.Error("AUTH: owner check failed", logger.Err(err))
			deny(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Cannot verify account")
			return
		}
		if !owner {
			deny(http.StatusForbidden, "FORBIDDEN", "Only the owner account may do this")
		}
	}
}
