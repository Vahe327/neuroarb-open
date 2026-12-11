package middleware

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/api/auth"
	"neuroarb/internal/models"
)

// JWTMiddleware creates a JWT authentication middleware
func JWTMiddleware(jwtService *auth.JWTService) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Get token from Authorization header only (no query params for security)
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			// For WebSocket connections, accept token via Sec-WebSocket-Protocol header
			if wsProtocol := c.GetHeader("Sec-WebSocket-Protocol"); wsProtocol != "" {
				// Protocol format: "access_token, <token_value>"
				parts := strings.SplitN(wsProtocol, ", ", 2)
				if len(parts) == 2 && parts[0] == "access_token" {
					authHeader = "Bearer " + parts[1]
				}
			}
		}
		if authHeader == "" {
			c.JSON(http.StatusUnauthorized, models.Response{
				Success: false,
				Error:   "Authorization required",
				Code:    "UNAUTHORIZED",
				Time:    time.Now(),
			})
			c.Abort()
			return
		}

		// Extract token
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
			c.JSON(http.StatusUnauthorized, models.Response{
				Success: false,
				Error:   "Invalid authorization header format",
				Code:    "INVALID_TOKEN",
				Time:    time.Now(),
			})
			c.Abort()
			return
		}

		tokenString := parts[1]

		// Validate token
		claims, err := jwtService.ValidateToken(tokenString)
		if err != nil {
			var errorMsg string
			var errorCode string

			switch err {
			case auth.ErrExpiredToken:
				errorMsg = "Token has expired"
				errorCode = "TOKEN_EXPIRED"
			case auth.ErrInvalidToken:
				errorMsg = "Invalid token"
				errorCode = "INVALID_TOKEN"
			default:
				errorMsg = "Authentication failed"
				errorCode = "AUTH_FAILED"
			}

			c.JSON(http.StatusUnauthorized, models.Response{
				Success: false,
				Error:   errorMsg,
				Code:    errorCode,
				Time:    time.Now(),
			})
			c.Abort()
			return
		}

		// Set user info in context
		c.Set("userID", claims.UserID)
		c.Set("email", claims.Email)
		c.Set("claims", claims)

		c.Next()
	}
}

// OptionalJWTMiddleware creates an optional JWT authentication middleware
// It doesn't fail if token is not provided, but sets user info if valid token is present
func OptionalJWTMiddleware(jwtService *auth.JWTService) gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			// For WebSocket connections, accept token via Sec-WebSocket-Protocol header
			if wsProtocol := c.GetHeader("Sec-WebSocket-Protocol"); wsProtocol != "" {
				parts := strings.SplitN(wsProtocol, ", ", 2)
				if len(parts) == 2 && parts[0] == "access_token" {
					authHeader = "Bearer " + parts[1]
				}
			}
		}

		if authHeader == "" {
			c.Next()
			return
		}

		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
			c.Next()
			return
		}

		tokenString := parts[1]
		claims, err := jwtService.ValidateToken(tokenString)
		if err != nil {
			c.Next()
			return
		}

		c.Set("userID", claims.UserID)
		c.Set("email", claims.Email)
		c.Set("claims", claims)

		c.Next()
	}
}

// APIKeyMiddleware creates an API key authentication middleware (legacy support)
func APIKeyMiddleware(validAPIKey string) gin.HandlerFunc {
	return func(c *gin.Context) {
		apiKey := c.GetHeader("X-API-Key")
		if apiKey == "" {
			apiKey = c.Query("api_key")
		}

		if apiKey == "" {
			c.JSON(http.StatusUnauthorized, models.Response{
				Success: false,
				Error:   "API key required",
				Code:    "UNAUTHORIZED",
				Time:    time.Now(),
			})
			c.Abort()
			return
		}

		// Use constant-time comparison to prevent timing attacks
		if subtle.ConstantTimeCompare([]byte(apiKey), []byte(validAPIKey)) != 1 {
			c.JSON(http.StatusUnauthorized, models.Response{
				Success: false,
				Error:   "Invalid API key",
				Code:    "INVALID_API_KEY",
				Time:    time.Now(),
			})
			c.Abort()
			return
		}

		c.Next()
	}
}

// CombinedAuthMiddleware supports both JWT and API key authentication
func CombinedAuthMiddleware(jwtService *auth.JWTService, validAPIKey string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Try API key first (for backward compatibility) - header only
		// Use constant-time comparison
		apiKey := c.GetHeader("X-API-Key")
		if apiKey != "" && subtle.ConstantTimeCompare([]byte(apiKey), []byte(validAPIKey)) == 1 {
			c.Next()
			return
		}

		// Try JWT from Authorization header only
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			// For WebSocket connections, accept token via Sec-WebSocket-Protocol header
			if wsProtocol := c.GetHeader("Sec-WebSocket-Protocol"); wsProtocol != "" {
				parts := strings.SplitN(wsProtocol, ", ", 2)
				if len(parts) == 2 && parts[0] == "access_token" {
					authHeader = "Bearer " + parts[1]
				}
			}
		}

		if authHeader != "" {
			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) == 2 && strings.ToLower(parts[0]) == "bearer" {
				tokenString := parts[1]
				claims, err := jwtService.ValidateToken(tokenString)
				if err == nil {
					c.Set("userID", claims.UserID)
					c.Set("email", claims.Email)
					c.Set("claims", claims)
					c.Next()
					return
				}
			}
		}

		c.JSON(http.StatusUnauthorized, models.Response{
			Success: false,
			Error:   "Authentication required",
			Code:    "UNAUTHORIZED",
			Time:    time.Now(),
		})
		c.Abort()
	}
}
