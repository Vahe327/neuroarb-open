package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	_ "net/http/pprof" // Enable pprof for CPU profiling
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"

	"neuroarb/internal/api/auth"
	"neuroarb/internal/api/handlers"
	"neuroarb/internal/api/middleware"
	"neuroarb/internal/benchmark"
	"neuroarb/internal/config"
	"neuroarb/internal/executor"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/models"
	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
)

// wsClient wraps a websocket connection with its own write mutex
type wsClient struct {
	conn          *websocket.Conn
	mu            sync.Mutex
	authenticated bool
	logSubscribed bool             // Whether this client is subscribed to log streaming
	logLevel      string           // Minimum log level: "debug", "info", "warn", "error"
	sendCh        chan interface{} // Per-client send channel
	done          chan struct{}    // Closed when sender goroutine exits
}

// WriteJSON safely writes JSON to the websocket connection
func (c *wsClient) WriteJSON(v interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteJSON(v)
}

// Close closes the websocket connection
func (c *wsClient) Close() error {
	return c.conn.Close()
}

// startSender runs a per-client sender goroutine that drains sendCh
func (c *wsClient) startSender() {
	defer close(c.done)
	for msg := range c.sendCh {
		if err := c.WriteJSON(msg); err != nil {
			// Write failed — close connection, handleWSMessages will clean up
			c.conn.Close()
			// Drain remaining messages to prevent goroutine leak
			for range c.sendCh {
			}
			return
		}
	}
}

// Send enqueues a message for this client. Non-blocking: drops if channel full or closed.
func (c *wsClient) Send(msg interface{}) (sent bool) {
	defer func() {
		if r := recover(); r != nil {
			sent = false // channel was closed — swallow panic
		}
	}()
	select {
	case c.sendCh <- msg:
		return true
	default:
		return false
	}
}

// maxWSConnections limits the number of concurrent WebSocket connections
const maxWSConnections = 100

// maxWSMessageSize limits the maximum WebSocket message size in bytes
const maxWSMessageSize = 32 * 1024 // 32KB

// maxRequestBodySize limits the maximum HTTP request body size
const maxRequestBodySize = 1 * 1024 * 1024 // 1MB

// Server represents the HTTP/WebSocket API server
type Server struct {
	config     *config.Config
	router     *gin.Engine
	httpServer *http.Server
	handler    *handlers.Handler

	// WebSocket
	upgrader    websocket.Upgrader
	wsClients   map[*websocket.Conn]*wsClient
	wsClientsMu sync.RWMutex
	broadcast   chan interface{}

	// Components (using interfaces to avoid import cycle)
	app          interfaces.Application
	detector     interfaces.OpportunityProvider
	executor     interfaces.TradeExecutor
	risk         interfaces.RiskManager
	security     interfaces.SecurityChecker
	scanner      interfaces.ScannerProvider
	stateManager StateSubscriber
	jwtService   *auth.JWTService

	// Brain handlers (for periodic WS broadcast)
	brainHandler   *handlers.BrainHandler
	brainMLHandler *handlers.BrainMLHandler

	// Execution loop stats provider (for WS broadcast)
	executionLoop ExecutionLoopStatsProvider

	// Execution monitor provider (for WS broadcast — real-time pipeline data)
	executionMonitor ExecutionMonitorProvider

	// Liquidation monitor provider (for WS broadcast — stats + events)
	liquidationMonitor LiquidationStatsProvider

	// Cached Rust bot execution_monitor data (merged into Go broadcast)
	rustMonitorData   json.RawMessage
	rustMonitorDataMu sync.RWMutex

	// Cached Sonic Rust bot execution_monitor data (merged into Go broadcast)
	sonicMonitorData   json.RawMessage
	sonicMonitorDataMu sync.RWMutex

	// Lifecycle
	running atomic.Bool

	ownerOnly gin.HandlerFunc
}

// ExecutionLoopStatsProvider provides execution loop stats for periodic WS broadcast.
type ExecutionLoopStatsProvider interface {
	GetStatsAny() interface{} // returns ExecutionLoopStats as interface to avoid import cycle
}

// SetExecutionLoop sets the execution loop for periodic stats broadcasting.
func (s *Server) SetExecutionLoop(el ExecutionLoopStatsProvider) {
	s.executionLoop = el
	go s.broadcastExecutionLoopStats()
}

// ExecutionMonitorProvider provides real-time execution pipeline data for WS broadcast.
type ExecutionMonitorProvider interface {
	GetExecutionMonitorData() interface{}
}

// SetExecutionMonitor sets the execution monitor for periodic WS broadcasting.
func (s *Server) SetExecutionMonitor(em ExecutionMonitorProvider) {
	s.executionMonitor = em
	// Also wire to handler so /api/v1/opportunities includes monitor data
	if s.handler != nil {
		s.handler.SetExecutionMonitor(em)
		logger.Info("Execution monitor wired to handler for /api/v1/opportunities")
	} else {
		logger.Warn("SetExecutionMonitor: handler is nil, cannot wire to handler")
	}
	go s.broadcastExecutionMonitor()
}

// LiquidationStatsProvider provides liquidation stats + event broadcast hookup.
type LiquidationStatsProvider interface {
	GetLiquidationStatsAny() interface{}
	GetBorrowerSnapshotAny() interface{}
	SetWSBroadcast(cb func(msgType string, data interface{}))
}

// SetLiquidationMonitor sets the liquidation monitor for WS stats + events.
func (s *Server) SetLiquidationMonitor(lm LiquidationStatsProvider) {
	s.liquidationMonitor = lm

	// Hook event broadcast: opportunities and results are pushed via callback
	lm.SetWSBroadcast(func(msgType string, data interface{}) {
		s.Broadcast(models.WSMessage{
			Type: msgType,
			Data: data,
			Time: time.Now(),
		})
	})

	// Start periodic stats broadcast
	go s.broadcastLiquidationStats()
	go s.broadcastBorrowerSnapshot()
}

// broadcastLiquidationStats sends liquidation stats to all WS clients every 5 seconds.
func (s *Server) broadcastLiquidationStats() {
	// Wait for server to start
	for i := 0; i < 60; i++ {
		if s.running.Load() {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if !s.running.Load() {
				return
			}
			if s.liquidationMonitor == nil {
				continue
			}
			stats := s.liquidationMonitor.GetLiquidationStatsAny()
			if stats != nil {
				s.Broadcast(models.WSMessage{
					Type: "liquidation_stats",
					Data: stats,
					Time: time.Now(),
				})
			}
		}
	}
}

// broadcastBorrowerSnapshot sends borrower positions to all WS clients every 10 seconds.
func (s *Server) broadcastBorrowerSnapshot() {
	for i := 0; i < 60; i++ {
		if s.running.Load() {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if !s.running.Load() {
				return
			}
			if s.liquidationMonitor == nil {
				continue
			}
			snap := s.liquidationMonitor.GetBorrowerSnapshotAny()
			if snap != nil {
				s.Broadcast(models.WSMessage{
					Type: "liquidation_borrowers",
					Data: snap,
					Time: time.Now(),
				})
			}
		}
	}
}

// StartAvaxRustProxy connects to the Avalanche Rust bot WebSocket and forwards
// its messages (onchain_eval, trade_update, execution_monitor, opportunity) to
// all Go WS clients. Reconnects automatically on disconnect.
func (s *Server) StartAvaxRustProxy(rustWSURL string) {
	go func() {
		backoff := time.Second
		maxBackoff := 30 * time.Second

		// Wait for server to start before connecting
		for i := 0; i < 60; i++ {
			if s.running.Load() {
				break
			}
			time.Sleep(time.Second)
		}

		for {
			dialer := websocket.Dialer{
				HandshakeTimeout: 5 * time.Second,
			}
			conn, _, err := dialer.Dial(rustWSURL, nil)
			if err != nil {
				logger.Warn("[AVAX-PROXY] Failed to connect to Rust bot WS",
					logger.String("url", rustWSURL),
					logger.Err(err),
				)
				time.Sleep(backoff)
				if backoff < maxBackoff {
					backoff *= 2
				}
				continue
			}

			logger.Info("[AVAX-PROXY] Connected to Avalanche Rust bot WS",
				logger.String("url", rustWSURL),
			)
			backoff = time.Second
			var proxyMsgCount int64
			lastLogTime := time.Now()

			// Read messages and forward to Go WS clients
			for {
				_, message, readErr := conn.ReadMessage()
				if readErr != nil {
					logger.Warn("[AVAX-PROXY] Rust bot WS read error, reconnecting",
						logger.Err(readErr),
					)
					conn.Close()
					break
				}

				// Parse the JSON message from Rust bot
				var rustMsg struct {
					Type string          `json:"type"`
					Data json.RawMessage `json:"data"`
					Time string          `json:"time"`
				}
				if jsonErr := json.Unmarshal(message, &rustMsg); jsonErr != nil {
					continue
				}

				// Skip subscribed/pong messages — only forward real data
				if rustMsg.Type == "subscribed" || rustMsg.Type == "pong" {
					continue
				}

				// Forward as-is to all Go WS clients
				var dataAny interface{}
				if jsonErr := json.Unmarshal(rustMsg.Data, &dataAny); jsonErr != nil {
					continue
				}
				proxyMsgCount++
				if proxyMsgCount == 1 || time.Since(lastLogTime) > 60*time.Second {
					logger.Info("[AVAX-PROXY] Forwarding Rust bot messages",
						logger.String("type", rustMsg.Type),
						logger.Int64("total_forwarded", proxyMsgCount),
					)
					lastLogTime = time.Now()
				}

				// execution_monitor: cache for merging into Go broadcast (not sent directly)
				if rustMsg.Type == "execution_monitor" {
					s.rustMonitorDataMu.Lock()
					s.rustMonitorData = rustMsg.Data
					s.rustMonitorDataMu.Unlock()
					continue
				}

				s.Broadcast(models.WSMessage{
					Type: rustMsg.Type,
					Data: dataAny,
					Time: time.Now(),
				})
			}
		}
	}()
}

// StartSonicRustProxy connects to the Sonic Rust bot WebSocket and forwards
// its messages (onchain_eval, trade_update, execution_monitor, opportunity) to
// all Go WS clients. Reconnects automatically on disconnect.
func (s *Server) StartSonicRustProxy(rustWSURL string) {
	go func() {
		backoff := time.Second
		maxBackoff := 30 * time.Second

		// Wait for server to start before connecting
		for i := 0; i < 60; i++ {
			if s.running.Load() {
				break
			}
			time.Sleep(time.Second)
		}

		for {
			dialer := websocket.Dialer{
				HandshakeTimeout: 5 * time.Second,
			}
			conn, _, err := dialer.Dial(rustWSURL, nil)
			if err != nil {
				logger.Warn("[SONIC-PROXY] Failed to connect to Sonic Rust bot WS",
					logger.String("url", rustWSURL),
					logger.Err(err),
				)
				time.Sleep(backoff)
				if backoff < maxBackoff {
					backoff *= 2
				}
				continue
			}

			logger.Info("[SONIC-PROXY] Connected to Sonic Rust bot WS",
				logger.String("url", rustWSURL),
			)
			backoff = time.Second
			var proxyMsgCount int64
			lastLogTime := time.Now()

			// Read messages and forward to Go WS clients
			for {
				_, message, readErr := conn.ReadMessage()
				if readErr != nil {
					logger.Warn("[SONIC-PROXY] Sonic Rust bot WS read error, reconnecting",
						logger.Err(readErr),
					)
					conn.Close()
					break
				}

				// Parse the JSON message from Rust bot
				var rustMsg struct {
					Type string          `json:"type"`
					Data json.RawMessage `json:"data"`
					Time string          `json:"time"`
				}
				if jsonErr := json.Unmarshal(message, &rustMsg); jsonErr != nil {
					continue
				}

				// Skip subscribed/pong messages — only forward real data
				if rustMsg.Type == "subscribed" || rustMsg.Type == "pong" {
					continue
				}

				// Forward as-is to all Go WS clients
				var dataAny interface{}
				if jsonErr := json.Unmarshal(rustMsg.Data, &dataAny); jsonErr != nil {
					continue
				}
				proxyMsgCount++
				if proxyMsgCount == 1 || time.Since(lastLogTime) > 60*time.Second {
					logger.Info("[SONIC-PROXY] Forwarding Sonic Rust bot messages",
						logger.String("type", rustMsg.Type),
						logger.Int64("total_forwarded", proxyMsgCount),
					)
					lastLogTime = time.Now()
				}

				// execution_monitor: cache for merging into Go broadcast (not sent directly)
				if rustMsg.Type == "execution_monitor" {
					s.sonicMonitorDataMu.Lock()
					s.sonicMonitorData = rustMsg.Data
					s.sonicMonitorDataMu.Unlock()
					continue
				}

				s.Broadcast(models.WSMessage{
					Type: rustMsg.Type,
					Data: dataAny,
					Time: time.Now(),
				})
			}
		}
	}()
}

// SetOnchainEvalChannel starts forwarding on-chain evaluation events to WS clients.
// The evalCh is a merged channel from all chain executors (BSC, Avalanche, Sonic).
func (s *Server) SetOnchainEvalChannel(evalCh <-chan executor.OnchainEvalEvent) {
	go s.forwardOnchainEvals(evalCh)
}

// forwardOnchainEvals reads on-chain eval events and broadcasts them individually to WS clients.
func (s *Server) forwardOnchainEvals(evalCh <-chan executor.OnchainEvalEvent) {
	// Wait for server to start
	for i := 0; i < 60; i++ {
		if s.running.Load() {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	for evt := range evalCh {
		if !s.running.Load() {
			return
		}
		s.Broadcast(models.WSMessage{
			Type: "onchain_eval",
			Data: evt,
			Time: time.Now(),
		})
	}
}

// StateSubscriber interface for state updates
type StateSubscriber interface {
	Subscribe() <-chan StateUpdateMsg
}

// StateUpdateMsg represents a state update
type StateUpdateMsg struct {
	Type      string
	Chain     string
	Key       string
	Data      interface{}
	Timestamp time.Time
}

// NewServer creates a new API server
func NewServer(
	cfg *config.Config,
	application interfaces.Application,
	det interfaces.OpportunityProvider,
	exec interfaces.TradeExecutor,
	riskMgr interfaces.RiskManager,
	secChecker interfaces.SecurityChecker,
) *Server {
	// Set Gin mode
	if cfg.App.Environment == "production" {
		gin.SetMode(gin.ReleaseMode)
	}

	router := gin.New()

	// Create handler
	handler := handlers.NewHandler(application, det, exec, riskMgr, secChecker)

	// Build allowed origins: defaults + env-based for production
	allowedOrigins := cfg.API.AllowedOrigins
	if len(allowedOrigins) == 0 || (len(allowedOrigins) == 1 && allowedOrigins[0] == "*") {
		// Replace wildcard with safe defaults
		allowedOrigins = []string{"http://localhost:5173", "http://localhost:3000", "http://127.0.0.1:5173", "http://127.0.0.1:3000"}
		// Add production origins from environment if set
		if envOrigins := os.Getenv("CORS_ALLOWED_ORIGINS"); envOrigins != "" {
			for _, o := range strings.Split(envOrigins, ",") {
				o = strings.TrimSpace(o)
				if o != "" {
					allowedOrigins = append(allowedOrigins, o)
				}
			}
		}
		logger.Info("CORS: replaced wildcard with specific origins",
			logger.Any("origins", allowedOrigins),
		)
	}
	// Store sanitized origins back in config for use by CORS middleware
	cfg.API.AllowedOrigins = allowedOrigins

	// Build origin set for WebSocket CheckOrigin
	originSet := make(map[string]bool, len(allowedOrigins))
	for _, o := range allowedOrigins {
		originSet[o] = true
	}

	server := &Server{
		config:   cfg,
		router:   router,
		handler:  handler,
		app:      application,
		detector: det,
		executor: exec,
		risk:     riskMgr,
		security: secChecker,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin: func(r *http.Request) bool {
				origin := r.Header.Get("Origin")
				if origin == "" {
					return true // Allow non-browser clients (curl, etc.)
				}
				return originSet[origin]
			},
		},
		wsClients: make(map[*websocket.Conn]*wsClient),
		broadcast: make(chan interface{}, 10000), // Per-client channels handle backpressure now
	}

	server.setupRoutes()

	return server
}

// setupRoutes configures all routes
func (s *Server) setupRoutes() {
	// Global middleware
	s.router.Use(middleware.Recovery())
	s.router.Use(middleware.Logger())
	s.router.Use(middleware.RequestID())
	s.router.Use(middleware.SecureHeaders())
	s.router.Use(middleware.CORS(s.config.API.AllowedOrigins))
	s.router.Use(middleware.ResponseUnwrapper())
	s.router.Use(middleware.RequestBodyLimit(maxRequestBodySize)) // limit request body size

	// Rate limiting
	rateLimiter := middleware.NewRateLimiter(s.config.API.RateLimit, time.Minute)
	s.router.Use(rateLimiter.Middleware())

	// Health check (no auth)
	s.router.GET("/health", s.handler.HealthCheck)

	// pprof endpoints require JWT authentication to prevent memory dump leaks
	// Note: pprof auth middleware is applied once jwtService is set via SetJWTService.
	// Until then, pprof routes are registered but protected by a guard that rejects
	// requests when no JWT service is configured.
	pprofGroup := s.router.Group("/debug/pprof")
	pprofGroup.Use(func(c *gin.Context) {
		if s.jwtService == nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"success": false,
				"error":   "Debug endpoints require authentication (JWT not configured)",
			})
			return
		}
		// Validate JWT from Authorization header
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"error":   "Authorization required for debug endpoints",
			})
			return
		}
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"error":   "Invalid authorization header",
			})
			return
		}
		if _, err := s.jwtService.ValidateToken(parts[1]); err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"error":   "Invalid or expired token",
			})
			return
		}
		c.Next()
	})
	{
		pprofGroup.GET("/", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/cmdline", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/profile", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/symbol", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/trace", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/allocs", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/block", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/goroutine", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/heap", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/mutex", gin.WrapF(http.DefaultServeMux.ServeHTTP))
		pprofGroup.GET("/threadcreate", gin.WrapF(http.DefaultServeMux.ServeHTTP))
	}

	// API v1
	v1 := s.router.Group("/api/v1")
	{
		// Status
		v1.GET("/status", s.handler.GetStatus)
		v1.GET("/config", s.handler.GetConfig)
		v1.GET("/stats", s.handler.GetStats)

		// Opportunities
		v1.GET("/opportunities", s.handler.GetOpportunities)
		v1.GET("/opportunities/history", s.handler.GetOpportunityHistory)
		v1.GET("/opportunities/:id", s.handler.GetOpportunity)

		// Prices and balances (legacy)
		v1.GET("/prices", s.handler.GetPrices)

		// Security
		v1.GET("/security/check", s.handler.CheckToken)

		// Risk
		v1.GET("/risk/limits", s.handler.GetRiskLimits)
		v1.GET("/risk/daily", s.handler.GetDailyStats)

		// Legacy trading control now requires JWT authentication.
		// These endpoints are registered here but protected via a guard that checks
		// the jwtService. The new /control/* routes (via SetupExtendedRoutes)
		// also require JWT via middleware.
		v1.POST("/trading/pause", s.requireAuth(s.handler.PauseTrading))
		v1.POST("/trading/resume", s.requireOwner(s.handler.ResumeTrading))
		v1.POST("/trading/enable", s.requireOwner(s.handler.EnableTrading))
		v1.POST("/trading/disable", s.requireAuth(s.handler.DisableTrading))

		// WebSocket
		v1.GET("/ws", s.handleWebSocket)
	}
}

// SetupExtendedRoutes registers extended API routes with handlers
// This should be called after creating specialized handlers
func (s *Server) SetupExtendedRoutes(
	authHandler *handlers.AuthHandler,
	tradesHandler *handlers.TradesHandler,
	settingsHandler *handlers.SettingsHandler,
	analyticsHandler *handlers.AnalyticsHandler,
	balancesHandler *handlers.BalancesHandler,
	controlHandler *handlers.ControlHandler,
	walletsHandler *handlers.WalletsHandler,
	jwtMiddleware gin.HandlerFunc,
) {
	v1 := s.router.Group("/api/v1")
	owner := authHandler.RequireOwner()
	s.ownerOnly = owner

	// Auth routes (no JWT required)
	auth := v1.Group("/auth")
	{
		auth.POST("/login", authHandler.Login)
		auth.POST("/register", authHandler.Register)
		auth.POST("/forgot-password", authHandler.ForgotPassword)
		auth.POST("/reset-password", authHandler.ResetPassword)
		auth.POST("/refresh", authHandler.Refresh)
	}

	// Protected auth routes
	authProtected := v1.Group("/auth")
	authProtected.Use(jwtMiddleware)
	{
		authProtected.POST("/logout", authHandler.Logout)
		authProtected.GET("/me", authHandler.Me)
	}

	// Protected routes
	protected := v1.Group("")
	protected.Use(jwtMiddleware)
	{
		// Wallets
		protected.GET("/wallets", owner, walletsHandler.GetWallets)
		protected.GET("/wallets/:chain", owner, walletsHandler.GetWalletByChain)
		protected.POST("/wallets/create", owner, walletsHandler.CreateWallet)
		protected.POST("/wallets/import", owner, walletsHandler.ImportWallet)
		protected.GET("/wallets/:chain/deposit", owner, walletsHandler.GetDepositAddress)
		protected.POST("/wallets/withdraw", owner, walletsHandler.Withdraw)
		protected.GET("/wallets/withdrawals", owner, walletsHandler.GetWithdrawals)

		// Balances
		protected.GET("/balances", balancesHandler.GetBalances)
		protected.GET("/balances/:chain", balancesHandler.GetChainBalance)
		protected.GET("/balances/history", balancesHandler.GetBalanceHistory)
		protected.POST("/balances/refresh", balancesHandler.RefreshBalances)

		// Trades
		protected.GET("/trades", tradesHandler.GetTrades)
		protected.GET("/trades/:id", tradesHandler.GetTrade)
		protected.GET("/trades/recent", tradesHandler.GetRecentTrades)
		protected.GET("/trades/stats", tradesHandler.GetTradeStats)

		// Settings
		protected.GET("/settings", settingsHandler.GetSettings)
		protected.PUT("/settings", owner, settingsHandler.UpdateSettings)
		protected.PUT("/settings/trading", owner, settingsHandler.UpdateTradingSettings)
		protected.PUT("/settings/risk", owner, settingsHandler.UpdateRiskSettings)
		protected.PUT("/settings/security", owner, settingsHandler.UpdateSecuritySettings)
		protected.PUT("/settings/ai", owner, settingsHandler.UpdateAISettings)
		protected.PUT("/settings/notifications", owner, settingsHandler.UpdateNotificationSettings)

		// Token lists
		protected.GET("/tokens/whitelist", settingsHandler.GetWhitelist)
		protected.POST("/tokens/whitelist", settingsHandler.AddToWhitelist)
		protected.DELETE("/tokens/whitelist/:chain/:address", settingsHandler.RemoveFromWhitelist)
		protected.GET("/tokens/blacklist", settingsHandler.GetBlacklist)
		protected.POST("/tokens/blacklist", settingsHandler.AddToBlacklist)
		protected.DELETE("/tokens/blacklist/:chain/:address", settingsHandler.RemoveFromBlacklist)

		// Control
		protected.GET("/control/status", controlHandler.GetStatus)
		protected.POST("/control/pause", controlHandler.Pause)
		protected.POST("/control/resume", owner, controlHandler.Resume)
		protected.POST("/control/emergency-stop", controlHandler.EmergencyStop)
		protected.POST("/control/rebalance", controlHandler.Rebalance)
		protected.POST("/control/restart", owner, controlHandler.Restart)

		// Analytics
		protected.GET("/analytics/daily", analyticsHandler.GetDailyStats)
		protected.GET("/analytics/pnl", analyticsHandler.GetPnL)
		protected.GET("/analytics/tokens", analyticsHandler.GetTokenStats)
		protected.GET("/analytics/chains", analyticsHandler.GetChainStats)
		protected.GET("/analytics/summary", analyticsHandler.GetSummary)
	}
}

// Start starts the API server
func (s *Server) Start() error {
	if s.running.Load() {
		return fmt.Errorf("server already running")
	}

	addr := fmt.Sprintf("%s:%d", s.config.API.Host, s.config.API.Port)

	s.httpServer = &http.Server{
		Addr:           addr,
		Handler:        s.router,
		ReadTimeout:    s.config.API.ReadTimeout,
		WriteTimeout:   s.config.API.WriteTimeout,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: maxRequestBodySize, // limit request header+body size
	}

	s.running.Store(true)

	// Start broadcast handler
	go s.broadcastHandler()

	// Start event forwarding
	go s.forwardEvents()

	// Start log forwarding to subscribed WS clients
	go s.forwardLogs()

	logger.Info("Starting API server",
		logger.String("addr", addr),
	)

	if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("API server error",
			logger.Err(err),
		)
		return err
	}

	return nil
}

// Stop stops the API server
func (s *Server) Stop(ctx context.Context) error {
	if !s.running.Load() {
		return nil
	}

	logger.Info("Stopping API server")

	s.running.Store(false)

	// Close broadcast channel
	close(s.broadcast)

	// Close all WebSocket connections
	s.wsClientsMu.Lock()
	for _, client := range s.wsClients {
		client.Close()
	}
	s.wsClientsMu.Unlock()

	// Shutdown HTTP server
	shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := s.httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("server shutdown error: %w", err)
	}

	logger.Info("API server stopped")
	return nil
}

// handleWebSocket handles WebSocket connections with JWT authentication.
// Supports two auth modes:
// 1. Pre-upgrade: Authorization header or Sec-WebSocket-Protocol (legacy)
// 2. Post-connect: First message { type: "auth", data: { token: "..." } } (preferred, more secure)
func (s *Server) handleWebSocket(c *gin.Context) {
	// Try to authenticate before upgrading (legacy mode)
	var tokenString string
	var preAuthenticated bool

	authHeader := c.GetHeader("Authorization")
	if authHeader != "" {
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) == 2 && strings.ToLower(parts[0]) == "bearer" {
			tokenString = parts[1]
		}
	}

	// Fallback: Sec-WebSocket-Protocol header (browsers can't set Authorization on WS)
	if tokenString == "" {
		wsProtocol := c.GetHeader("Sec-WebSocket-Protocol")
		if wsProtocol != "" {
			parts := strings.SplitN(wsProtocol, ", ", 2)
			if len(parts) == 2 && parts[0] == "access_token" {
				tokenString = parts[1]
			}
		}
	}

	// If token provided pre-upgrade, validate it now
	if tokenString != "" && s.jwtService != nil {
		claims, err := s.jwtService.ValidateToken(tokenString)
		if err != nil {
			logger.Warn("WebSocket pre-auth failed",
				logger.Err(err),
				logger.String("remote", c.ClientIP()),
			)
			c.JSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"error":   "Invalid or expired token",
			})
			return
		}
		preAuthenticated = true
		logger.Debug("WebSocket pre-authenticated",
			logger.String("user_id", claims.UserID),
			logger.String("remote", c.ClientIP()),
		)
	}

	// Set response header to confirm selected subprotocol if Sec-WebSocket-Protocol was used
	var responseHeader http.Header
	if c.GetHeader("Sec-WebSocket-Protocol") != "" {
		responseHeader = http.Header{}
		responseHeader.Set("Sec-WebSocket-Protocol", "access_token")
	}

	// Check connection limit before upgrading
	s.wsClientsMu.RLock()
	clientCount := len(s.wsClients)
	s.wsClientsMu.RUnlock()

	if clientCount >= maxWSConnections {
		logger.Warn("WebSocket connection limit reached",
			logger.Int("max", maxWSConnections),
			logger.Int("current", clientCount),
		)
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "Maximum WebSocket connections reached",
		})
		return
	}

	conn, err := s.upgrader.Upgrade(c.Writer, c.Request, responseHeader)
	if err != nil {
		logger.Error("WebSocket upgrade failed",
			logger.Err(err),
		)
		return
	}

	// Set maximum message size to prevent OOM
	conn.SetReadLimit(maxWSMessageSize)

	// Set read deadline and configure ping/pong
	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	client := &wsClient{
		conn:          conn,
		authenticated: preAuthenticated,
		sendCh:        make(chan interface{}, 256), // Per-client buffer
		done:          make(chan struct{}),
	}
	go client.startSender()

	s.wsClientsMu.Lock()
	s.wsClients[conn] = client
	s.wsClientsMu.Unlock()

	logger.Info("WebSocket client connected",
		logger.String("remote", conn.RemoteAddr().String()),
		logger.Bool("pre_authenticated", preAuthenticated),
	)

	if preAuthenticated {
		// Send subscribed confirmation and initial status
		s.sendToClient(client, models.WSMessage{
			Type: "subscribed",
			Time: time.Now(),
		})
		if s.app != nil {
			status := s.app.GetStatus()
			s.sendToClient(client, models.WSMessage{
				Type: "system_status",
				Data: status,
				Time: time.Now(),
			})
		}
	}
	// If not pre-authenticated, client must send { type: "auth" } as first message

	// Handle incoming messages
	go s.handleWSMessages(conn, client)
}

// handleWSMessages handles incoming WebSocket messages
func (s *Server) handleWSMessages(conn *websocket.Conn, client *wsClient) {
	defer func() {
		// Close send channel to stop sender goroutine
		close(client.sendCh)
		<-client.done // Wait for sender to finish

		s.wsClientsMu.Lock()
		delete(s.wsClients, conn)
		s.wsClientsMu.Unlock()
		conn.Close()
		logger.Info("WebSocket client disconnected",
			logger.String("remote", conn.RemoteAddr().String()),
		)
	}()

	// Start ping ticker to detect dead connections
	pingTicker := time.NewTicker(30 * time.Second)
	defer pingTicker.Stop()

	// Read messages in a separate goroutine to allow ping ticker to run concurrently
	msgChan := make(chan *models.WSMessage, 16)
	errChan := make(chan error, 1)
	go func() {
		for {
			var msg models.WSMessage
			if err := conn.ReadJSON(&msg); err != nil {
				errChan <- err
				return
			}
			// Reset read deadline on ANY successful read, not just WS PONG.
			// Client sends application-level ping every 15s — this keeps connection alive
			// even if WS protocol-level PONG frames don't reach through reverse proxy.
			conn.SetReadDeadline(time.Now().Add(60 * time.Second))
			msgChan <- &msg
		}
	}()

	for {
		select {
		case msg := <-msgChan:
			s.handleWSMessage(client, msg)
		case err := <-errChan:
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				logger.Warn("WebSocket read error",
					logger.Err(err),
					logger.String("remote", conn.RemoteAddr().String()),
				)
			}
			return
		case <-pingTicker.C:
			// Send ping with write deadline
			client.mu.Lock()
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			err := conn.WriteMessage(websocket.PingMessage, nil)
			conn.SetWriteDeadline(time.Time{}) // Reset deadline
			client.mu.Unlock()
			if err != nil {
				logger.Warn("WebSocket ping failed",
					logger.Err(err),
					logger.String("remote", conn.RemoteAddr().String()),
				)
				return
			}
		}
	}
}

// handleWSMessage handles a single WebSocket message
func (s *Server) handleWSMessage(client *wsClient, msg *models.WSMessage) {
	switch msg.Type {
	case "auth":
		// Post-connect authentication: { type: "auth", data: { token: "..." } }
		if client.authenticated {
			return // Already authenticated
		}
		dataMap, ok := msg.Data.(map[string]interface{})
		if !ok {
			s.sendToClient(client, models.WSMessage{
				Type: "error",
				Data: map[string]string{"error": "Invalid auth data format"},
				Time: time.Now(),
			})
			client.conn.Close()
			return
		}
		tokenStr, ok := dataMap["token"].(string)
		if !ok || tokenStr == "" {
			s.sendToClient(client, models.WSMessage{
				Type: "error",
				Data: map[string]string{"error": "Missing token"},
				Time: time.Now(),
			})
			client.conn.Close()
			return
		}
		if s.jwtService == nil {
			s.sendToClient(client, models.WSMessage{
				Type: "error",
				Data: map[string]string{"error": "Auth service not available"},
				Time: time.Now(),
			})
			client.conn.Close()
			return
		}
		claims, err := s.jwtService.ValidateToken(tokenStr)
		if err != nil {
			logger.Warn("WebSocket post-connect auth failed",
				logger.Err(err),
				logger.String("remote", client.conn.RemoteAddr().String()),
			)
			s.sendToClient(client, models.WSMessage{
				Type: "error",
				Data: map[string]string{"error": "Invalid or expired token"},
				Time: time.Now(),
			})
			client.conn.Close()
			return
		}
		client.authenticated = true
		logger.Info("WebSocket post-connect authenticated",
			logger.String("user_id", claims.UserID),
			logger.String("remote", client.conn.RemoteAddr().String()),
		)
		// Send subscribed confirmation
		s.sendToClient(client, models.WSMessage{
			Type: "subscribed",
			Time: time.Now(),
		})
		// Send initial status
		if s.app != nil {
			status := s.app.GetStatus()
			s.sendToClient(client, models.WSMessage{
				Type: "system_status",
				Data: status,
				Time: time.Now(),
			})
		}

	case "subscribe":
		// Handle subscription requests
		s.sendToClient(client, models.WSMessage{
			Type: "subscribed",
			Data: msg.Data,
			Time: time.Now(),
		})

	case "ping":
		s.sendToClient(client, models.WSMessage{
			Type: "pong",
			Time: time.Now(),
		})

	case "get_status":
		if s.app != nil {
			status := s.app.GetStatus()
			s.sendToClient(client, models.WSMessage{
				Type: "system_status",
				Data: status,
				Time: time.Now(),
			})
		}

	case "get_opportunities":
		if s.detector != nil {
			opps := s.detector.GetOpportunities()
			s.sendToClient(client, models.WSMessage{
				Type: "opportunities",
				Data: opps,
				Time: time.Now(),
			})
		}

	case "subscribe_logs":
		if !client.authenticated {
			return
		}
		level := "debug"
		if dataMap, ok := msg.Data.(map[string]interface{}); ok {
			if lvl, ok := dataMap["level"].(string); ok {
				switch lvl {
				case "debug", "info", "warn", "error":
					level = lvl
				}
			}
		}
		client.logSubscribed = true
		client.logLevel = level
		s.sendToClient(client, models.WSMessage{
			Type: "logs_subscribed",
			Data: map[string]string{"level": level},
			Time: time.Now(),
		})

	case "unsubscribe_logs":
		client.logSubscribed = false
		client.logLevel = ""
	}
}

// sendToClient sends a message to a specific client (thread-safe)
func (s *Server) sendToClient(client *wsClient, msg models.WSMessage) {
	if err := client.WriteJSON(msg); err != nil {
		logger.Debug("WebSocket write error",
			logger.Err(err),
		)
	}
}

// broadcastHandler fans out messages to per-client send channels.
// Each client has its own sender goroutine so a slow client cannot block others.
func (s *Server) broadcastHandler() {
	for msg := range s.broadcast {
		s.wsClientsMu.RLock()
		for _, client := range s.wsClients {
			if !client.authenticated {
				continue
			}
			// Non-blocking: if client's channel is full, drop for that client only
			client.Send(msg)
		}
		s.wsClientsMu.RUnlock()
	}
}

// forwardEvents forwards events from various sources to WebSocket
func (s *Server) forwardEvents() {
	// Forward opportunities (transformed to frontend format)
	if s.detector != nil {
		go func() {
			for opp := range s.detector.OpportunityChan() {
				if !s.running.Load() {
					return
				}
				// Transform to frontend-compatible format
				dto := s.transformOpportunityForWS(opp)
				if dto == nil {
					continue // Skip invalid opportunities
				}

				// Filter garbage before sending to UI:
				// - EVM chains: skip sub-$1 profit (gas alone is $0.05-$0.50)
				// - Skip sub-$500 liquidity (too thin to trade profitably)
				if opp.Chain != "ton" && opp.Chain != "solana" {
					if dto.NetProfitUsd < 0.05 {
						continue
					}
					if dto.LiquidityUsd < 500.0 {
						continue
					}
				}

				logger.Info("WS broadcast: opportunity",
					logger.String("chain", dto.Chain),
					logger.String("type", dto.Type),
					logger.Any("tokens", dto.Tokens),
					logger.Any("dexes", dto.Dexes),
					logger.Float64("gross_spread_pct", dto.SpreadPercent),
					logger.String("net_profit_pct", dto.EstimatedProfitPct),
					logger.Float64("net_profit_usd", dto.NetProfitUsd),
					logger.Float64("gas_usd", dto.GasCostUsd),
					logger.Float64("trade_usd", dto.TradeAmountUsd),
					logger.Float64("liquidity_usd", dto.LiquidityUsd),
				)
				s.Broadcast(models.WSMessage{
					Type: "opportunity",
					Data: dto,
					Time: time.Now(),
				})
			}
		}()
	}

	// Forward trade updates
	if s.executor != nil {
		go func() {
			for result := range s.executor.ResultChan() {
				if !s.running.Load() {
					return
				}
				s.Broadcast(models.WSMessage{
					Type: "trade_update",
					Data: result,
					Time: time.Now(),
				})
			}
		}()
	}

	// Forward alerts
	if s.risk != nil {
		go func() {
			for event := range s.risk.EventChan() {
				if !s.running.Load() {
					return
				}
				// Convert risk event to alert format
				alert := models.WSAlert{
					Level:   models.AlertLevel(event.Severity),
					Title:   event.Type,
					Message: event.Message,
				}
				s.Broadcast(models.WSMessage{
					Type: "alert",
					Data: alert,
					Time: time.Now(),
				})
			}
		}()
	}

	// Forward state updates (balances only — price_update disabled to reduce WS load).
	// With 74K+ pools, price_update was generating ~1000 msgs/sec (~500KB/s),
	// overwhelming mobile clients and causing WS disconnects after 12 seconds.
	// Prices are available via HTTP API /api/v1/prices if needed.
	if s.stateManager != nil {
		go func() {
			for update := range s.stateManager.Subscribe() {
				if !s.running.Load() {
					return
				}
				switch update.Type {
				case "price":
					// DISABLED: price_update flood was killing WS connections.
					// 74K pools × 2/sec = ~150K msgs/sec before rate limiting.
					continue
				case "balance":
					// Extract balance data from update
					balanceUpdate := s.extractBalanceUpdate(update)
					s.Broadcast(models.WSMessage{
						Type: "balance_update",
						Data: balanceUpdate,
						Time: time.Now(),
					})
				}
			}
		}()
	}
}

// extractPriceUpdate extracts price update from state update
func (s *Server) extractPriceUpdate(update StateUpdateMsg) models.WSPriceUpdate {
	result := models.WSPriceUpdate{
		Chain: models.ChainType(update.Chain),
		Pair:  update.Key,
	}

	// Type assert the data to get price details
	if priceData, ok := update.Data.(map[string]interface{}); ok {
		if dex, ok := priceData["dex"].(string); ok {
			result.Dex = dex
		}
		if price, ok := priceData["price"].(float64); ok {
			result.Price = fmt.Sprintf("%.8f", price)
		} else if price, ok := priceData["price"].(string); ok {
			result.Price = price
		}
		if change, ok := priceData["change24h"].(float64); ok {
			result.Change24h = decimal.NewFromFloat(change)
		}
	}

	return result
}

// extractBalanceUpdate extracts balance update from state update
func (s *Server) extractBalanceUpdate(update StateUpdateMsg) models.WSBalanceUpdate {
	result := models.WSBalanceUpdate{
		Chain: models.ChainType(update.Chain),
		Token: update.Key,
	}

	// Type assert the data to get balance details
	if balanceData, ok := update.Data.(map[string]interface{}); ok {
		if balance, ok := balanceData["balance"].(string); ok {
			result.Balance = balance
		} else if balance, ok := balanceData["balance"].(float64); ok {
			result.Balance = fmt.Sprintf("%.18f", balance)
		}
		if balanceUsd, ok := balanceData["balanceUsd"].(float64); ok {
			result.BalanceUsd = decimal.NewFromFloat(balanceUsd)
		}
	}

	return result
}

// Broadcast sends a message to all connected WebSocket clients
func (s *Server) Broadcast(msg models.WSMessage) {
	select {
	case s.broadcast <- msg:
	default:
		// This is a critical warning for arbitrage - messages shouldn't be dropped
		logger.Warn("Broadcast channel full, dropping WebSocket message",
			logger.String("message_type", msg.Type),
			logger.Int("channel_cap", cap(s.broadcast)),
		)
	}
}

// requireAuth wraps a handler with JWT authentication for legacy routes
func (s *Server) requireAuth(handler gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.jwtService == nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"success": false,
				"error":   "Authentication required but JWT service not configured",
			})
			return
		}
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"error":   "Authorization required",
			})
			return
		}
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"error":   "Invalid authorization header format",
			})
			return
		}
		claims, err := s.jwtService.ValidateToken(parts[1])
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"success": false,
				"error":   "Invalid or expired token",
			})
			return
		}
		c.Set("userID", claims.UserID)
		c.Set("email", claims.Email)
		handler(c)
	}
}

// requireOwner is requireAuth restricted to the owner account.
func (s *Server) requireOwner(handler gin.HandlerFunc) gin.HandlerFunc {
	return s.requireAuth(func(c *gin.Context) {
		if s.ownerOnly == nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"success": false,
				"error":   "Owner verification is not configured",
			})
			return
		}
		s.ownerOnly(c)
		if !c.IsAborted() {
			handler(c)
		}
	})
}

// SetJWTService sets the JWT service for WebSocket authentication
func (s *Server) SetJWTService(jwtService *auth.JWTService) {
	s.jwtService = jwtService
}

// SetStateManager sets the state manager for price and balance updates
func (s *Server) SetStateManager(sm StateSubscriber) {
	s.stateManager = sm
}

// SetHandlerStateManager sets the state manager for handler (for prices/balances endpoints)
func (s *Server) SetHandlerStateManager(sm *state.StateManager) {
	if s.handler != nil {
		s.handler.SetStateManager(sm)
	}
}

// SetScanner sets the scanner provider and registers the route
func (s *Server) SetScanner(scanner interfaces.ScannerProvider) {
	s.scanner = scanner

	// Also set scanner in handler for token symbol resolution in HTTP endpoints
	if s.handler != nil {
		s.handler.SetScanner(scanner)
	}

	logger.Info("Setting scanner for API server",
		logger.Bool("scanner_nil", scanner == nil),
	)

	// Register scanner status route
	v1 := s.router.Group("/api/v1")
	scannerHandler := handlers.NewScannerHandler(scanner)
	v1.GET("/scanner/status", scannerHandler.GetStatus)

	// Start forwarding scanner status updates to WebSocket
	go s.forwardScannerStatus()
}

// forwardScannerStatus forwards scanner status updates to WebSocket clients
func (s *Server) forwardScannerStatus() {
	if s.scanner == nil {
		return
	}

	for status := range s.scanner.StatusBroadcastChan() {
		if !s.running.Load() {
			return
		}
		s.Broadcast(models.WSMessage{
			Type: "scanner_status",
			Data: status,
			Time: time.Now(),
		})
	}
}

// SetIconHandler registers the token icon route
func (s *Server) SetIconHandler(iconHandler *handlers.IconHandler) {
	if iconHandler == nil {
		logger.Warn("Icon handler is nil, cannot register icon routes")
		return
	}

	v1 := s.router.Group("/api/v1")
	v1.GET("/tokens/icon/:chain/:address", iconHandler.GetIcon)

	logger.Info("Token icon routes registered")
}

// SetContractsHandler registers the /api/v1/contracts route.
func (s *Server) SetContractsHandler(contractsHandler *handlers.ContractsHandler) {
	if contractsHandler == nil {
		return
	}
	v1 := s.router.Group("/api/v1")
	v1.GET("/contracts", contractsHandler.GetContracts)
}

// SetBenchmarkTracker registers the /api/v1/benchmark route with the given tracker.
func (s *Server) SetBenchmarkTracker(tracker *benchmark.Tracker) {
	if tracker == nil {
		logger.Warn("Benchmark tracker is nil, cannot register benchmark route")
		return
	}

	benchHandler := handlers.NewBenchmarkHandler(tracker)
	if benchHandler == nil {
		return
	}

	v1 := s.router.Group("/api/v1")
	v1.GET("/benchmark", benchHandler.GetStats)

	logger.Info("Benchmark route registered: GET /api/v1/benchmark")
}

// BroadcastSystemStatus broadcasts system status to all clients
func (s *Server) BroadcastSystemStatus() {
	if s.app != nil {
		status := s.app.GetStatus()
		s.Broadcast(models.WSMessage{
			Type: "system_status",
			Data: status,
			Time: time.Now(),
		})
	}
}

// SetBrain sets the brain and registers brain routes
func (s *Server) SetBrain(brain interface{}) {
	if brain == nil {
		logger.Warn("Brain is nil, cannot set brain routes")
		return
	}

	// Type assert to *brain.Brain
	// We use interface{} to avoid import cycle
	brainHandler := handlers.NewBrainHandlerFromInterface(brain)
	if brainHandler == nil {
		logger.Warn("Failed to create brain handler")
		return
	}

	s.brainHandler = brainHandler

	// Register brain routes
	v1 := s.router.Group("/api/v1")
	brainGroup := v1.Group("/brain")
	{
		brainGroup.GET("/status", brainHandler.GetStatus)
		brainGroup.GET("/stats", brainHandler.GetDetailedStats)
		brainGroup.GET("/nodes", brainHandler.GetTopNodes)
		brainGroup.GET("/hypotheses", brainHandler.GetHypotheses)
		brainGroup.GET("/predictions", brainHandler.GetPredictionStats)
		brainGroup.GET("/shards", brainHandler.GetShardStats)
		brainGroup.GET("/decisions", brainHandler.GetDecisionStats)
	}

	// Start periodic WebSocket broadcast of brain_status (every 10s)
	go s.broadcastBrainStatus()

	logger.Info("Brain routes registered and WS broadcast started")
}

// SetBrainML sets the ML client and registers Brain ML routes (model stats, chain ranking, etc.).
// It also starts a background goroutine that broadcasts "brain_ml_stats" to all
// authenticated WebSocket clients every 10 seconds.
func (s *Server) SetBrainML(mlClient interface{}) {
	if mlClient == nil {
		logger.Warn("ML client is nil, cannot set brain ML routes")
		return
	}

	mlHandler := handlers.NewBrainMLHandlerFromInterface(mlClient)
	if mlHandler == nil {
		logger.Warn("Failed to create brain ML handler")
		return
	}

	s.brainMLHandler = mlHandler

	// Register Brain ML REST routes (JWT-protected like other brain endpoints)
	v1 := s.router.Group("/api/v1")
	mlGroup := v1.Group("/brain/ml")
	{
		mlGroup.GET("/stats", mlHandler.GetModelStats)
		mlGroup.GET("/chains", mlHandler.GetChainRanking)
		mlGroup.GET("/recommendations", mlHandler.GetRecommendations)
		mlGroup.GET("/health", mlHandler.GetHealth)
	}

	// Start periodic WebSocket broadcast of brain_ml_stats (every 10s)
	go s.broadcastBrainMLStats()

	logger.Info("Brain ML routes registered and WS broadcast started")
}

// broadcastBrainStatus periodically fetches brain status and broadcasts it
// to all authenticated WebSocket clients as "brain_status" messages.
func (s *Server) broadcastBrainStatus() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if !s.running.Load() {
				return
			}
			if s.brainHandler == nil {
				continue
			}

			data := s.brainHandler.GetStatusForWS()
			if data == nil {
				continue
			}

			s.Broadcast(models.WSMessage{
				Type: "brain_status",
				Data: data,
				Time: time.Now(),
			})
		}
	}
}

// broadcastBrainMLStats periodically fetches ML model stats and broadcasts them
// to all authenticated WebSocket clients as "brain_ml_stats" messages.
func (s *Server) broadcastBrainMLStats() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if !s.running.Load() {
				return
			}
			if s.brainMLHandler == nil {
				continue
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			data, err := s.brainMLHandler.GetModelStatsForWS(ctx)
			cancel()

			if err != nil {
				logger.Debug("Brain ML WS broadcast: failed to get stats",
					logger.Err(err),
				)
				continue
			}
			if data == nil {
				continue
			}

			s.Broadcast(models.WSMessage{
				Type: "brain_ml_stats",
				Data: data,
				Time: time.Now(),
			})
		}
	}
}

// broadcastExecutionLoopStats periodically broadcasts execution loop stats
// to all authenticated WebSocket clients as "execution_loop_stats" messages.
func (s *Server) broadcastExecutionLoopStats() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if !s.running.Load() {
				return
			}
			if s.executionLoop == nil {
				continue
			}

			stats := s.executionLoop.GetStatsAny()
			s.Broadcast(models.WSMessage{
				Type: "execution_loop_stats",
				Data: stats,
				Time: time.Now(),
			})
		}
	}
}

// broadcastExecutionMonitor sends real-time execution pipeline data every 2 seconds.
func (s *Server) broadcastExecutionMonitor() {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("broadcastExecutionMonitor: panic recovered",
				logger.Any("panic", r),
			)
		}
	}()

	// Wait for server to start (running flag set in Start())
	started := false
	for i := 0; i < 60; i++ {
		if s.running.Load() {
			started = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !started {
		logger.Warn("broadcastExecutionMonitor: server never started, exiting")
		return
	}
	logger.Info("broadcastExecutionMonitor: goroutine running")

	ticker := time.NewTicker(5 * time.Second) // reduced to limit WS traffic
	defer ticker.Stop()

	broadcastCount := 0
	for {
		select {
		case <-ticker.C:
			if !s.running.Load() {
				logger.Info("broadcastExecutionMonitor: server stopped, exiting")
				return
			}
			if s.executionMonitor == nil {
				if broadcastCount == 0 {
					logger.Warn("broadcastExecutionMonitor: executionMonitor is nil")
				}
				continue
			}

			data := s.executionMonitor.GetExecutionMonitorData()
			if data == nil {
				if broadcastCount == 0 {
					logger.Warn("broadcastExecutionMonitor: GetExecutionMonitorData returned nil")
				}
				continue
			}

			// Enrich with detector opportunity counts so Monitor page shows Brain data
			if s.detector != nil {
				opps := s.detector.GetOpportunities()
				byChain := make(map[string]int)
				for _, opp := range opps {
					byChain[opp.Chain]++
				}
				// Attach detector_opps to the data payload
				if monData, ok := data.(interface{ SetDetectorOpps(map[string]int) }); ok {
					monData.SetDetectorOpps(byChain)
				} else if m, ok := data.(*executor.ExecutionMonitorData); ok {
					m.DetectorOpps = byChain
				}
			}

			// Merge Rust bot Avalanche data into execution_monitor
			s.rustMonitorDataMu.RLock()
			rustData := s.rustMonitorData
			s.rustMonitorDataMu.RUnlock()
			if len(rustData) > 0 {
				if m, ok := data.(*executor.ExecutionMonitorData); ok && m.Chains != nil {
					var rustMonitor struct {
						Chains map[string]json.RawMessage `json:"chains"`
					}
					if jsonErr := json.Unmarshal(rustData, &rustMonitor); jsonErr == nil {
						for chain, chainData := range rustMonitor.Chains {
							var stats executor.ChainMonitorStats
							if jsonErr2 := json.Unmarshal(chainData, &stats); jsonErr2 == nil {
								m.Chains[chain] = &stats
							}
						}
					}
				}
			}

			// Merge Sonic Rust bot data into execution_monitor
			s.sonicMonitorDataMu.RLock()
			sonicData := s.sonicMonitorData
			s.sonicMonitorDataMu.RUnlock()
			if len(sonicData) > 0 {
				if m, ok := data.(*executor.ExecutionMonitorData); ok && m.Chains != nil {
					var sonicMonitor struct {
						Chains map[string]json.RawMessage `json:"chains"`
					}
					if jsonErr := json.Unmarshal(sonicData, &sonicMonitor); jsonErr == nil {
						for chain, chainData := range sonicMonitor.Chains {
							var stats executor.ChainMonitorStats
							if jsonErr2 := json.Unmarshal(chainData, &stats); jsonErr2 == nil {
								m.Chains[chain] = &stats
							}
						}
					}
				}
			}

			s.Broadcast(models.WSMessage{
				Type: "execution_monitor",
				Data: data,
				Time: time.Now(),
			})
			broadcastCount++
		}
	}
}

// logLevelPriority returns numeric priority for log level filtering.
func logLevelPriority(level string) int {
	switch level {
	case "debug":
		return 0
	case "info":
		return 1
	case "warn", "warning":
		return 2
	case "error":
		return 3
	default:
		return 0
	}
}

// forwardLogs reads log entries from the WSWriteSyncer channel,
// rate-limits them via batching, and sends only to subscribed clients.
// IMPORTANT: This method must NOT call any logger functions to avoid recursion.
func (s *Server) forwardLogs() {
	wsSyncer := logger.GetWSWriteSyncer()
	if wsSyncer == nil {
		return
	}

	// Batch and send at most every 100ms
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	var batch []logger.LogEntry
	const maxBatchSize = 50

	for {
		select {
		case entry, ok := <-wsSyncer.EntryChan():
			if !ok {
				return // Channel closed, server shutting down
			}
			batch = append(batch, entry)
			if len(batch) >= maxBatchSize {
				s.sendLogBatch(batch)
				batch = batch[:0]
			}

		case <-ticker.C:
			if len(batch) > 0 {
				s.sendLogBatch(batch)
				batch = batch[:0]
			}
		}
	}
}

// sendLogBatch sends log entries to all subscribed clients, filtered by level.
// IMPORTANT: This method must NOT call any logger functions to avoid recursion.
func (s *Server) sendLogBatch(entries []logger.LogEntry) {
	s.wsClientsMu.RLock()
	var subscribedClients []*wsClient
	for _, client := range s.wsClients {
		if client.authenticated && client.logSubscribed {
			subscribedClients = append(subscribedClients, client)
		}
	}
	s.wsClientsMu.RUnlock()

	if len(subscribedClients) == 0 {
		return // No subscribers — skip
	}

	for _, client := range subscribedClients {
		minPriority := logLevelPriority(client.logLevel)
		var filtered []logger.LogEntry
		for _, e := range entries {
			if logLevelPriority(e.Level) >= minPriority {
				filtered = append(filtered, e)
			}
		}
		if len(filtered) == 0 {
			continue
		}

		var msg models.WSMessage
		if len(filtered) == 1 {
			msg = models.WSMessage{
				Type: "log_entry",
				Data: filtered[0],
				Time: time.Now(),
			}
		} else {
			msg = models.WSMessage{
				Type: "log_entry_batch",
				Data: filtered,
				Time: time.Now(),
			}
		}

		// Use per-client send channel instead of direct WriteJSON.
		// Direct writes bypass the sender goroutine and compete for the write lock,
		// causing write contention and potentially blocking the ping ticker.
		client.Send(msg)
	}
}

// wsTradeLegDTO represents a single leg in an arbitrage trade path
type wsTradeLegDTO struct {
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

// wsOpportunityDTO is the WebSocket opportunity format (camelCase for frontend)
type wsOpportunityDTO struct {
	ID                 string          `json:"id"`
	Chain              string          `json:"chain"`
	Type               string          `json:"type"`
	Tokens             []string        `json:"tokens"`
	TokenAddresses     []string        `json:"tokenAddresses"`
	Dexes              []string        `json:"dexes"`
	SpreadPercent      float64         `json:"spreadPercent"`
	LiquidityUsd       float64         `json:"liquidityUsd"`
	GrossProfitUsd     float64         `json:"grossProfitUsd"`
	EstimatedProfitUsd float64         `json:"estimatedProfitUsd"`
	GasCostUsd         float64         `json:"gasCostUsd"`
	NetProfitUsd       float64         `json:"netProfitUsd"`
	SafetyScore        int             `json:"safetyScore"`
	Timestamp          string          `json:"timestamp"`
	ExpiresAt          string          `json:"expiresAt"`
	TradeAmountUsd     float64         `json:"tradeAmountUsd"`
	Path               []wsTradeLegDTO `json:"path"`
	LiquidityImpact    string          `json:"liquidityImpact,omitempty"`
	EstimatedProfitPct string          `json:"estimatedProfitPct,omitempty"`
}

// checksumEVMAddress returns EIP-55 checksummed address for EVM chains.
// Non-EVM addresses (TON EQ.., Solana base58) are returned as-is.
func checksumEVMAddress(addr string) string {
	if strings.HasPrefix(addr, "0x") || strings.HasPrefix(addr, "0X") {
		return common.HexToAddress(addr).Hex()
	}
	return addr
}

// transformOpportunityForWS transforms detector opportunity to WebSocket DTO
func (s *Server) transformOpportunityForWS(opp *interfaces.Opportunity) *wsOpportunityDTO {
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

	// Build path legs with per-DEX data
	pathLegs := make([]wsTradeLegDTO, 0, len(opp.Path))
	if opp.Path != nil {
		for _, leg := range opp.Path {
			if leg == nil {
				continue
			}
			tokenInSym := leg.TokenIn
			tokenOutSym := leg.TokenOut
			if s.scanner != nil {
				tokenInSym = s.scanner.GetTokenSymbol(opp.Chain, leg.TokenIn)
				tokenOutSym = s.scanner.GetTokenSymbol(opp.Chain, leg.TokenOut)
			}
			priceStr := ""
			if !leg.Price.IsZero() {
				priceStr = leg.Price.String()
			}
			pathLegs = append(pathLegs, wsTradeLegDTO{
				Index:          leg.Index,
				DEX:            leg.DEX,
				TokenIn:        checksumEVMAddress(leg.TokenIn),
				TokenOut:       checksumEVMAddress(leg.TokenOut),
				TokenInSymbol:  tokenInSym,
				TokenOutSymbol: tokenOutSym,
				Price:          priceStr,
				PoolFee:        int(leg.PoolFee),
			})
		}
	}

	// Get values
	spreadPct, _ := opp.SpreadPct.Float64()
	estimatedProfit, _ := opp.EstimatedProfitUSD.Float64()
	gasCost, _ := opp.EstimatedGasUSD.Float64()
	liquidity, _ := opp.AvailableLiquidityUSD.Float64()
	tradeAmount, _ := opp.OptimalAmountInUSD.Float64()

	// WS filter: relaxed compared to HTTP to let more opportunities through.
	// Frontend can do its own filtering. Key: show real-time data, don't over-filter.
	var minSpreadPct, maxSpreadPct, minProfitUSD, maxProfitUSD, minLiquidityUSD float64 = 0.05, 100, 0.05, 50000, 100

	if s.detector != nil {
		minSpreadBps, minProfit, _, minLiquidity := s.detector.GetSettings()
		if minSpreadBps > 0 {
			minSpreadPct = float64(minSpreadBps) / 100.0
		}
		if mp, _ := minProfit.Float64(); mp > 0 {
			minProfitUSD = mp
		}
		if ml, _ := minLiquidity.Float64(); ml > 0 {
			minLiquidityUSD = ml
		}
	}

	// FILTER using user settings from detector (configured by client)
	if spreadPct < minSpreadPct || spreadPct > maxSpreadPct {
		logger.Debug("WS filter: spread out of range",
			logger.String("opp_id", opp.ID),
			logger.String("chain", opp.Chain),
			logger.Float64("spread_pct", spreadPct),
			logger.Float64("min", minSpreadPct),
			logger.Float64("max", maxSpreadPct),
		)
		return nil
	}
	if estimatedProfit < minProfitUSD || estimatedProfit > maxProfitUSD {
		logger.Debug("WS filter: profit out of range",
			logger.String("opp_id", opp.ID),
			logger.String("chain", opp.Chain),
			logger.Float64("profit_usd", estimatedProfit),
			logger.Float64("min", minProfitUSD),
			logger.Float64("max", maxProfitUSD),
		)
		return nil
	}
	if liquidity < minLiquidityUSD {
		logger.Debug("WS filter: low liquidity",
			logger.String("opp_id", opp.ID),
			logger.String("chain", opp.Chain),
			logger.Float64("liquidity_usd", liquidity),
			logger.Float64("min", minLiquidityUSD),
		)
		return nil
	}

	// Filter out dust/scam tokens with unrealistic prices
	if opp.Path != nil {
		for _, leg := range opp.Path {
			if leg == nil {
				continue
			}
			if p, _ := leg.Price.Float64(); p > 1e12 || (p > 0 && p < 1e-15) {
				logger.Debug("WS filter: unrealistic leg price",
					logger.String("opp_id", opp.ID),
					logger.String("chain", opp.Chain),
					logger.String("price", leg.Price.String()),
					logger.String("dex", leg.DEX),
				)
				return nil
			}
		}
	}

	// EstimatedProfitUSD from detector already has gas deducted (it IS net profit).
	// Gross = net + gas. Don't subtract gas again.
	grossProfit := estimatedProfit + gasCost
	netProfit := estimatedProfit // already net (gas deducted by detector)
	if netProfit < 0 {
		netProfit = 0
	}

	// Safety score: computed from real data when available, configurable thresholds
	safetyScore := computeSafetyScore(opp, liquidity, spreadPct, gasCost, estimatedProfit)

	// Resolve token addresses to human-readable symbols
	symbols := make([]string, len(opp.Tokens))
	for i, addr := range opp.Tokens {
		if s.scanner != nil {
			symbols[i] = s.scanner.GetTokenSymbol(opp.Chain, addr)
		} else {
			symbols[i] = addr
		}
	}

	return &wsOpportunityDTO{
		ID:     opp.ID,
		Chain:  opp.Chain,
		Type:   opp.Type,
		Tokens: symbols,
		TokenAddresses: func() []string {
			out := make([]string, len(opp.Tokens))
			for i, addr := range opp.Tokens {
				out[i] = checksumEVMAddress(addr)
			}
			return out
		}(),
		Dexes:              dexes,
		SpreadPercent:      spreadPct,
		LiquidityUsd:       liquidity,
		GrossProfitUsd:     grossProfit,
		EstimatedProfitUsd: netProfit, // backward compat: now shows net
		GasCostUsd:         gasCost,
		NetProfitUsd:       netProfit,
		SafetyScore:        safetyScore,
		Timestamp:          opp.DetectedAt.Format(time.RFC3339),
		ExpiresAt:          opp.ExpiresAt.Format(time.RFC3339),
		TradeAmountUsd:     tradeAmount,
		Path:               pathLegs,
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

// computeSafetyScore calculates a safety score from real opportunity data.
// Factors: liquidity depth, spread reasonableness, gas/profit ratio, liquidity impact.
// Returns a score from 0-100.
func computeSafetyScore(opp *interfaces.Opportunity, liquidity, spreadPct, gasCost, estimatedProfit float64) int {
	score := 0

	// Factor 1: Liquidity depth (0-30 points)
	// Configurable thresholds based on real market conditions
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
		score += 2 // Very low liquidity is risky
	}

	// Factor 2: Spread reasonableness (0-25 points)
	// Very high spreads are suspicious (potential honeypot or stale data)
	switch {
	case spreadPct >= 0.1 && spreadPct <= 2.0:
		score += 25 // Normal arbitrage range
	case spreadPct > 2.0 && spreadPct <= 5.0:
		score += 18 // Elevated but possible
	case spreadPct > 5.0 && spreadPct <= 10.0:
		score += 10 // Suspicious
	case spreadPct > 10.0:
		score += 3 // Likely stale data or honeypot
	default:
		score += 5
	}

	// Factor 3: Gas/profit ratio (0-25 points)
	// Higher profit relative to gas = safer trade
	if estimatedProfit > 0 {
		gasProfitRatio := gasCost / estimatedProfit
		switch {
		case gasProfitRatio < 0.1:
			score += 25 // Gas is <10% of profit
		case gasProfitRatio < 0.25:
			score += 20
		case gasProfitRatio < 0.5:
			score += 12
		case gasProfitRatio < 0.75:
			score += 5
		default:
			score += 1 // Gas eats most of profit
		}
	}

	// Factor 4: Liquidity impact (0-20 points)
	// Lower impact on pool = safer
	if opp != nil && !opp.LiquidityImpact.IsZero() {
		impact, _ := opp.LiquidityImpact.Float64()
		switch {
		case impact < 0.01:
			score += 20 // <1% impact
		case impact < 0.03:
			score += 15
		case impact < 0.05:
			score += 10
		case impact < 0.1:
			score += 5
		default:
			score += 1 // >10% impact is dangerous
		}
	} else {
		// No impact data available, give moderate score
		score += 10
	}

	// Clamp to 0-100
	if score > 100 {
		score = 100
	}
	if score < 0 {
		score = 0
	}

	return score
}
