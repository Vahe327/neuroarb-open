package middleware

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// maxRateLimitEntries caps the rate limiter map size to prevent unbounded growth
const maxRateLimitEntries = 10000

// RateLimiter implements rate limiting middleware
type RateLimiter struct {
	requests map[string][]time.Time
	mu       sync.RWMutex
	limit    int
	window   time.Duration
}

// NewRateLimiter creates a new rate limiter
func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	rl := &RateLimiter{
		requests: make(map[string][]time.Time),
		limit:    limit,
		window:   window,
	}

	// Start cleanup routine
	go rl.cleanup()

	return rl
}

// Middleware returns the rate limiter middleware
func (rl *RateLimiter) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := c.ClientIP()

		if !rl.allow(ip) {
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"success": false,
				"error":   "Rate limit exceeded",
				"time":    time.Now(),
			})
			return
		}

		c.Next()
	}
}

// allow checks if request is allowed
func (rl *RateLimiter) allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	// Cap the rate limiter map size to prevent DoS via many unique IPs
	if len(rl.requests) >= maxRateLimitEntries {
		if _, exists := rl.requests[key]; !exists {
			// New client but map is full -- reject to prevent unbounded growth
			return false
		}
	}

	now := time.Now()
	windowStart := now.Add(-rl.window)

	// Get requests for this key
	requests := rl.requests[key]

	// Filter out old requests
	var valid []time.Time
	for _, t := range requests {
		if t.After(windowStart) {
			valid = append(valid, t)
		}
	}

	// Check limit
	if len(valid) >= rl.limit {
		return false
	}

	// Add new request
	valid = append(valid, now)
	rl.requests[key] = valid

	return true
}

// cleanup periodically removes old entries
func (rl *RateLimiter) cleanup() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		rl.mu.Lock()
		now := time.Now()
		windowStart := now.Add(-rl.window)

		for key, requests := range rl.requests {
			var valid []time.Time
			for _, t := range requests {
				if t.After(windowStart) {
					valid = append(valid, t)
				}
			}
			if len(valid) == 0 {
				delete(rl.requests, key)
			} else {
				rl.requests[key] = valid
			}
		}
		rl.mu.Unlock()
	}
}

// Logger returns logging middleware
func Logger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		path := c.Request.URL.Path

		c.Next()

		latency := time.Since(start)
		status := c.Writer.Status()

		logger.Debug("HTTP request",
			logger.String("method", c.Request.Method),
			logger.String("path", path),
			logger.Int("status", status),
			logger.Any("latency", latency),
			logger.String("ip", c.ClientIP()),
		)

		// Update metrics
		metrics.Get().APIRequests.WithLabelValues(c.Request.Method, path).Inc()
		metrics.Get().APILatency.WithLabelValues(path).Observe(latency.Seconds())
	}
}

// Recovery returns recovery middleware
func Recovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if err := recover(); err != nil {
				logger.Error("Panic recovered",
					logger.Any("error", err),
					logger.String("path", c.Request.URL.Path),
				)

				c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
					"success": false,
					"error":   "Internal server error",
					"time":    time.Now(),
				})
			}
		}()

		c.Next()
	}
}

// CORS returns CORS middleware
func CORS(allowedOrigins []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		origin := c.Request.Header.Get("Origin")

		// Check if origin is allowed
		allowed := false
		for _, o := range allowedOrigins {
			if o == "*" || o == origin {
				allowed = true
				break
			}
		}

		if allowed {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key")
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Header("Access-Control-Max-Age", "86400")
		}

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}

		c.Next()
	}
}

// APIKeyAuth returns API key authentication middleware
// Uses constant-time comparison to prevent timing attacks
func APIKeyAuth(validKeys []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Skip auth for health check
		if c.Request.URL.Path == "/health" {
			c.Next()
			return
		}

		apiKey := c.GetHeader("X-API-Key")
		if apiKey == "" {
			apiKey = c.Query("api_key")
		}

		if apiKey == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"error":   "API key required",
				"time":    time.Now(),
			})
			return
		}

		// Use constant-time comparison for each key to prevent timing attacks
		valid := false
		for _, key := range validKeys {
			if subtle.ConstantTimeCompare([]byte(apiKey), []byte(key)) == 1 {
				valid = true
				break
			}
		}

		if !valid {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"success": false,
				"error":   "Invalid API key",
				"time":    time.Now(),
			})
			return
		}

		c.Next()
	}
}

// SecureHeaders adds security headers
func SecureHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("X-XSS-Protection", "1; mode=block")
		c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		c.Header("Content-Security-Policy", "default-src 'self'")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")

		c.Next()
	}
}

// RequestID adds a unique request ID
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		requestID := c.GetHeader("X-Request-ID")
		if requestID == "" {
			requestID = generateRequestID()
		}

		c.Set("request_id", requestID)
		c.Header("X-Request-ID", requestID)

		c.Next()
	}
}

// generateRequestID generates a unique request ID
func generateRequestID() string {
	return time.Now().Format("20060102150405") + "-" + randomString(8)
}

// randomString generates a cryptographically secure random string
func randomString(n int) string {
	b := make([]byte, (n+1)/2) // each byte -> 2 hex chars
	if _, err := rand.Read(b); err != nil {
		// Fallback: should never happen with crypto/rand
		logger.Error("crypto/rand failed", logger.Err(err))
		return time.Now().Format("20060102150405.000000000")
	}
	return hex.EncodeToString(b)[:n]
}

// IPWhitelist returns IP whitelist middleware
// Use exact IP match or proper CIDR notation instead of prefix match
func IPWhitelist(allowed []string) gin.HandlerFunc {
	// Separate exact IPs and CIDR ranges
	exactIPs := make(map[string]bool)
	var cidrNets []*net.IPNet

	for _, entry := range allowed {
		if strings.Contains(entry, "/") {
			// CIDR notation
			_, ipNet, err := net.ParseCIDR(entry)
			if err == nil {
				cidrNets = append(cidrNets, ipNet)
			} else {
				logger.Warn("Invalid CIDR in IP whitelist", logger.String("entry", entry))
			}
		} else {
			// Exact IP
			exactIPs[entry] = true
		}
	}

	return func(c *gin.Context) {
		clientIP := c.ClientIP()

		// Check exact match first
		if exactIPs[clientIP] {
			c.Next()
			return
		}

		// Check CIDR ranges
		parsedIP := net.ParseIP(clientIP)
		if parsedIP != nil {
			for _, cidr := range cidrNets {
				if cidr.Contains(parsedIP) {
					c.Next()
					return
				}
			}
		}

		if len(exactIPs) > 0 || len(cidrNets) > 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"success": false,
				"error":   "IP not allowed",
				"time":    time.Now(),
			})
			return
		}

		c.Next()
	}
}

// Timeout returns timeout middleware.
// Sets a context deadline so handlers respect it via ctx.Done().
// No goroutines — avoids race conditions with gin's response writer.
func Timeout(timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()

		c.Request = c.Request.WithContext(ctx)
		c.Next()

		// If context deadline exceeded and handler didn't write a response, send 504
		if ctx.Err() == context.DeadlineExceeded && !c.Writer.Written() {
			c.AbortWithStatusJSON(http.StatusGatewayTimeout, gin.H{
				"success": false,
				"error":   "Request timeout",
				"time":    time.Now(),
			})
		}
	}
}

// RequestBodyLimit limits the request body size to prevent DoS
func RequestBodyLimit(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		}
		c.Next()
	}
}
