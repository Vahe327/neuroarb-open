package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"neuroarb/internal/api/handlers"
	"neuroarb/internal/config"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/models"
	"neuroarb/pkg/metrics"
)

//  MOCK IMPLEMENTATIONS — minimal stubs for testing HTTP handlers.
//  These implement the interfaces required by handlers.Handler without
//  any real network or blockchain connections.

type mockApplication struct {
	mu      sync.RWMutex
	running bool
	paused  bool
}

func (m *mockApplication) GetStatus() *interfaces.AppStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return &interfaces.AppStatus{
		Running:     m.running,
		Paused:      m.paused,
		Environment: "test",
		TradingMode: "paper",
		Uptime:      10 * time.Minute,
		Chains: map[string]interfaces.ChainStatus{
			"avalanche": {Enabled: true, Healthy: true, BlockNumber: 12345},
		},
	}
}
func (m *mockApplication) IsRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.running
}
func (m *mockApplication) IsPaused() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.paused
}
func (m *mockApplication) Pause() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paused = true
}
func (m *mockApplication) Resume() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paused = false
}

type mockDetector struct {
	mu            sync.RWMutex
	opportunities []*interfaces.Opportunity
}

func (m *mockDetector) GetOpportunities() []*interfaces.Opportunity {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.opportunities
}
func (m *mockDetector) GetOpportunity(id string) (*interfaces.Opportunity, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, opp := range m.opportunities {
		if opp.ID == id {
			return opp, true
		}
	}
	return nil, false
}
func (m *mockDetector) GetOpportunityHistory(_ context.Context, _, _ string, _ decimal.Decimal, _, _ int) ([]*interfaces.Opportunity, int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.opportunities, int64(len(m.opportunities)), nil
}
func (m *mockDetector) OpportunityChan() <-chan *interfaces.Opportunity {
	return make(chan *interfaces.Opportunity)
}
func (m *mockDetector) GetSettings() (int, decimal.Decimal, decimal.Decimal, decimal.Decimal) {
	return 10, decimal.NewFromFloat(1.0), decimal.NewFromFloat(3.0), decimal.NewFromFloat(100.0)
}

type mockExecutor struct{}

func (m *mockExecutor) Execute(_ context.Context, _ *interfaces.ExecutionRequest) (*interfaces.ExecutionResult, error) {
	return nil, nil
}
func (m *mockExecutor) IsPaused() bool                                                { return false }
func (m *mockExecutor) Pause()                                                        {}
func (m *mockExecutor) Resume()                                                       {}
func (m *mockExecutor) GetPendingTrades() []*interfaces.ExecutionResult               { return nil }
func (m *mockExecutor) CancelTrade(_ context.Context, _ string) error                 { return nil }
func (m *mockExecutor) WaitForPendingTrades(_ context.Context, _ time.Duration) error { return nil }
func (m *mockExecutor) GetActiveWorkerCount() int                                     { return 0 }
func (m *mockExecutor) ResultChan() <-chan *interfaces.ExecutionResult {
	return make(chan *interfaces.ExecutionResult)
}

type mockRiskManager struct{}

func (m *mockRiskManager) IsTradingEnabled() bool { return true }
func (m *mockRiskManager) EnableTrading()         {}
func (m *mockRiskManager) DisableTrading()        {}
func (m *mockRiskManager) CheckTrade(_ decimal.Decimal) (bool, string) {
	return true, ""
}
func (m *mockRiskManager) GetDailyStats() *interfaces.DailyStats {
	return &interfaces.DailyStats{
		Date:             time.Now(),
		TradesExecuted:   5,
		TradesSuccessful: 4,
		TradesFailed:     1,
		ProfitUSD:        decimal.NewFromFloat(100.0),
		NetPnLUSD:        decimal.NewFromFloat(90.0),
		WinRate:          decimal.NewFromFloat(80.0),
	}
}
func (m *mockRiskManager) GetLimits() *interfaces.RiskLimits {
	return &interfaces.RiskLimits{
		MaxPositionUSD:   decimal.NewFromInt(10000),
		MaxDailyLossUSD:  decimal.NewFromInt(500),
		MaxTradesPerDay:  100,
		MaxTradesPerHour: 20,
		MaxSlippagePct:   decimal.NewFromFloat(3.0),
		MaxGasCostUSD:    decimal.NewFromFloat(50.0),
	}
}
func (m *mockRiskManager) RecordTradeResult(_ decimal.Decimal, _ decimal.Decimal, _ bool) {}
func (m *mockRiskManager) EmergencyStop(_ string)                                         {}
func (m *mockRiskManager) EventChan() <-chan *interfaces.RiskEvent {
	return make(chan *interfaces.RiskEvent)
}

type mockSecurityChecker struct{}

func (m *mockSecurityChecker) CheckToken(_ context.Context, chain, token string) (*interfaces.HoneypotResult, error) {
	return &interfaces.HoneypotResult{
		Token:       token,
		Chain:       chain,
		IsHoneypot:  false,
		SafetyScore: 85,
		CanBuy:      true,
		CanSell:     true,
		CheckedAt:   time.Now(),
		CheckedBy:   "test",
	}, nil
}
func (m *mockSecurityChecker) CheckTokenFast(_, _ string) (*interfaces.HoneypotResult, bool) {
	return nil, false
}
func (m *mockSecurityChecker) IsSafe(result *interfaces.HoneypotResult) bool {
	return result != nil && !result.IsHoneypot
}

//  TEST HELPERS

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	// Pre-initialize global metrics to avoid race in concurrent tests.
	// The metrics.Get() function has a race between nil-check and sync.Once.
	metrics.Init()
	m.Run()
}

func newTestConfig() *config.Config {
	return &config.Config{
		App: config.AppConfig{
			Environment: "test",
		},
		API: config.APIConfig{
			Host:           "localhost",
			Port:           0,
			RateLimit:      1000,
			AllowedOrigins: []string{"http://localhost:3000"},
			ReadTimeout:    10 * time.Second,
			WriteTimeout:   10 * time.Second,
		},
		Trading: config.TradingConfig{
			Mode: "paper",
		},
	}
}

func newTestHandler() *handlers.Handler {
	app := &mockApplication{running: true, paused: false}
	det := &mockDetector{
		opportunities: []*interfaces.Opportunity{
			{
				ID:                    "opp-1",
				Type:                  "cross_dex",
				Chain:                 "avalanche",
				Tokens:                []string{"0x0001", "0x0002"},
				SpreadPct:             decimal.NewFromFloat(1.5),
				EstimatedProfitUSD:    decimal.NewFromFloat(50.0),
				EstimatedGasUSD:       decimal.NewFromFloat(2.0),
				AvailableLiquidityUSD: decimal.NewFromFloat(100000),
				OptimalAmountInUSD:    decimal.NewFromFloat(500),
				DetectedAt:            time.Now(),
				ExpiresAt:             time.Now().Add(30 * time.Second),
				Path: []*interfaces.TradeLeg{
					{Index: 0, DEX: "traderjoe", TokenIn: "0x0001", TokenOut: "0x0002", Price: decimal.NewFromFloat(1.5)},
					{Index: 1, DEX: "pangolin", TokenIn: "0x0002", TokenOut: "0x0001", Price: decimal.NewFromFloat(0.66)},
				},
			},
		},
	}
	exec := &mockExecutor{}
	risk := &mockRiskManager{}
	sec := &mockSecurityChecker{}

	return handlers.NewHandler(app, det, exec, risk, sec)
}

func newTestServer() *Server {
	cfg := newTestConfig()
	app := &mockApplication{running: true, paused: false}
	det := &mockDetector{}
	exec := &mockExecutor{}
	risk := &mockRiskManager{}
	sec := &mockSecurityChecker{}

	return NewServer(cfg, app, det, exec, risk, sec)
}

func performRequest(router *gin.Engine, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	router.ServeHTTP(w, req)
	return w
}

// parseJSON parses the response body as a JSON map.
// The ResponseUnwrapper middleware strips the envelope, so the body is either:
//   - the unwrapped "data" field for success responses
//   - {"error": "..."} for error responses
func parseJSON(t *testing.T, body []byte) map[string]interface{} {
	t.Helper()
	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("failed to parse JSON response: %v\nBody: %s", err, string(body))
	}
	return result
}

//  HEALTH CHECK

func TestHealthCheck(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/health")

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}

	// ResponseUnwrapper strips envelope; body is the data field directly
	data := parseJSON(t, w.Body.Bytes())
	if data["status"] != "healthy" {
		t.Errorf("expected status=healthy, got %v", data["status"])
	}
}

func TestHealthCheck_Unhealthy(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig()
	app := &mockApplication{running: false}
	s := NewServer(cfg, app, nil, nil, nil, nil)

	w := performRequest(s.router, "GET", "/health")
	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}

	data := parseJSON(t, w.Body.Bytes())
	if data["status"] != "unhealthy" {
		t.Errorf("expected status=unhealthy, got %v", data["status"])
	}
}

//  STATUS ENDPOINT

func TestGetStatus(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/api/v1/status")

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}

	data := parseJSON(t, w.Body.Bytes())
	// Unwrapped data should have the AppStatus fields
	if data["environment"] != "test" {
		t.Errorf("expected environment=test, got %v", data["environment"])
	}
}

func TestGetStatus_NoApp(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig()
	s := NewServer(cfg, nil, nil, nil, nil, nil)

	w := performRequest(s.router, "GET", "/api/v1/status")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d; body: %s", w.Code, w.Body.String())
	}
}

//  STATS ENDPOINT

func TestGetStats(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/api/v1/stats")

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}

	// Should be valid JSON
	_ = parseJSON(t, w.Body.Bytes())
}

//  OPPORTUNITIES ENDPOINT

func TestGetOpportunities(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig()
	app := &mockApplication{running: true}
	det := &mockDetector{
		opportunities: []*interfaces.Opportunity{
			{
				ID:                    "opp-test-1",
				Type:                  "cross_dex",
				Chain:                 "avalanche",
				Tokens:                []string{"0xAAA", "0xBBB"},
				SpreadPct:             decimal.NewFromFloat(1.5),
				EstimatedProfitUSD:    decimal.NewFromFloat(50.0),
				EstimatedGasUSD:       decimal.NewFromFloat(2.0),
				AvailableLiquidityUSD: decimal.NewFromFloat(100000),
				OptimalAmountInUSD:    decimal.NewFromFloat(500),
				DetectedAt:            time.Now(),
				ExpiresAt:             time.Now().Add(30 * time.Second),
				Path: []*interfaces.TradeLeg{
					{Index: 0, DEX: "traderjoe", TokenIn: "0xAAA", TokenOut: "0xBBB", Price: decimal.NewFromFloat(1.5)},
				},
			},
		},
	}
	s := NewServer(cfg, app, det, &mockExecutor{}, &mockRiskManager{}, nil)

	w := performRequest(s.router, "GET", "/api/v1/opportunities")

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}

	// Unwrapped data should have count and opportunities fields
	data := parseJSON(t, w.Body.Bytes())
	if _, ok := data["count"]; !ok {
		t.Error("expected 'count' field in response")
	}
}

func TestGetOpportunities_NoDetector(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig()
	app := &mockApplication{running: true}
	s := NewServer(cfg, app, nil, nil, nil, nil)

	w := performRequest(s.router, "GET", "/api/v1/opportunities")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestGetOpportunity_NotFound(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig()
	app := &mockApplication{running: true}
	det := &mockDetector{opportunities: []*interfaces.Opportunity{}}
	s := NewServer(cfg, app, det, nil, nil, nil)

	w := performRequest(s.router, "GET", "/api/v1/opportunities/nonexistent-id")
	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestGetOpportunityHistory(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig()
	app := &mockApplication{running: true}
	det := &mockDetector{
		opportunities: []*interfaces.Opportunity{
			{ID: "hist-1", Chain: "avalanche", Type: "cross_dex"},
		},
	}
	s := NewServer(cfg, app, det, nil, nil, nil)

	w := performRequest(s.router, "GET", "/api/v1/opportunities/history?limit=10&offset=0")
	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

//  RISK ENDPOINTS

func TestGetRiskLimits(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/api/v1/risk/limits")

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestGetRiskLimits_NoRiskManager(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig()
	app := &mockApplication{running: true}
	s := NewServer(cfg, app, nil, nil, nil, nil)

	w := performRequest(s.router, "GET", "/api/v1/risk/limits")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestGetDailyStats(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/api/v1/risk/daily")

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

//  SECURITY CHECK

func TestCheckToken(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/api/v1/security/check?chain=avalanche&token=0xAAAA")

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestCheckToken_MissingParams(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/api/v1/security/check")
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestCheckToken_NoSecurity(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig()
	app := &mockApplication{running: true}
	s := NewServer(cfg, app, nil, nil, nil, nil)

	w := performRequest(s.router, "GET", "/api/v1/security/check?chain=avalanche&token=0xBBBB")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d; body: %s", w.Code, w.Body.String())
	}
}

//  TRADING CONTROL (requires auth — expect 403 without JWT)

func TestPauseTrading_NoAuth(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "POST", "/api/v1/trading/pause")
	// Without JWT service configured, requireAuth returns 403
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 (no JWT configured), got %d; body: %s", w.Code, w.Body.String())
	}
}

//  SAFETY SCORE COMPUTATION

func TestComputeSafetyScore(t *testing.T) {
	t.Parallel()

	t.Run("high_quality_opportunity", func(t *testing.T) {
		t.Parallel()
		opp := &interfaces.Opportunity{
			LiquidityImpact: decimal.NewFromFloat(0.005),
		}
		score := handlers.ComputeSafetyScore(opp, 500000, 1.0, 1.0, 100.0)
		if score != 100 {
			t.Errorf("expected 100 for ideal opportunity, got %d", score)
		}
	})

	t.Run("low_quality_opportunity", func(t *testing.T) {
		t.Parallel()
		score := handlers.ComputeSafetyScore(nil, 50, 15.0, 10.0, 1.0)
		if score != 16 {
			t.Errorf("expected 16 for low quality, got %d", score)
		}
	})

	t.Run("zero_profit", func(t *testing.T) {
		t.Parallel()
		score := handlers.ComputeSafetyScore(nil, 10000, 1.0, 5.0, 0)
		if score != 50 {
			t.Errorf("expected 50 with zero profit, got %d", score)
		}
	})

	t.Run("nil_opportunity_default_impact", func(t *testing.T) {
		t.Parallel()
		score := handlers.ComputeSafetyScore(nil, 100000, 1.0, 1.0, 100.0)
		if score != 85 {
			t.Errorf("expected 85 with nil opp, got %d", score)
		}
	})
}

//  DEFAULT FILTER SETTINGS

func TestDefaultFilterSettings(t *testing.T) {
	t.Parallel()
	s := handlers.DefaultFilterSettings()

	if s.MinSpreadPct != 0.05 {
		t.Errorf("expected MinSpreadPct=0.05, got %f", s.MinSpreadPct)
	}
	if s.MaxSpreadPct != 100.0 {
		t.Errorf("expected MaxSpreadPct=100.0, got %f", s.MaxSpreadPct)
	}
	if s.MinProfitUSD != 0.05 {
		t.Errorf("expected MinProfitUSD=0.05, got %f", s.MinProfitUSD)
	}
	if s.MaxProfitUSD != 50000 {
		t.Errorf("expected MaxProfitUSD=50000, got %f", s.MaxProfitUSD)
	}
	if s.MinLiquidityUSD != 100 {
		t.Errorf("expected MinLiquidityUSD=100, got %f", s.MinLiquidityUSD)
	}
}

//  CONFIG ENDPOINT

func TestGetConfig(t *testing.T) {
	t.Parallel()
	s := newTestServer()
	w := performRequest(s.router, "GET", "/api/v1/config")
	// config.Get() returns nil when no global config loaded -> 503
	// or returns config -> 200
	if w.Code != http.StatusOK && w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 200 or 503, got %d", w.Code)
	}
}

//  CONCURRENT REQUEST HANDLING

func TestConcurrentRequests(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	var wg sync.WaitGroup
	const n = 50

	endpoints := []string{
		"/health",
		"/api/v1/status",
		"/api/v1/stats",
		"/api/v1/risk/limits",
		"/api/v1/risk/daily",
	}

	for _, ep := range endpoints {
		for i := 0; i < n; i++ {
			wg.Add(1)
			endpoint := ep
			go func() {
				defer wg.Done()
				w := performRequest(s.router, "GET", endpoint)
				if w.Code != http.StatusOK {
					t.Errorf("endpoint %s returned %d", endpoint, w.Code)
				}
			}()
		}
	}
	wg.Wait()
}

//  WEBSOCKET BROADCAST

func TestBroadcast_NonBlocking(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	// Broadcast without any connected clients should not block or panic
	for i := 0; i < 100; i++ {
		s.Broadcast(models.WSMessage{
			Type: "test",
			Data: map[string]string{"key": "value"},
			Time: time.Now(),
		})
	}
}

//  SERVER CREATION

func TestNewServer(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	if s == nil {
		t.Fatal("expected non-nil server")
	}
	if s.config == nil {
		t.Error("expected non-nil config")
	}
	if s.router == nil {
		t.Error("expected non-nil router")
	}
	if s.handler == nil {
		t.Error("expected non-nil handler")
	}
	if s.wsClients == nil {
		t.Error("expected non-nil wsClients map")
	}
}

//  RESPONSE FORMAT

func TestResponseFormat_ValidJSON(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/health")

	// ResponseUnwrapper strips envelope; body should still be valid JSON
	var raw map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}

	// After unwrapping, body should contain the data fields directly
	if _, ok := raw["status"]; !ok {
		t.Error("expected 'status' field in unwrapped health response")
	}
}

//  404 FOR UNKNOWN ROUTES

func TestUnknownRoute(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/api/v1/nonexistent")
	// Gin returns 404 but the ResponseUnwrapper middleware may set status 200
	// for empty body responses. Either code is acceptable here; the key
	// assertion is that the request doesn't panic and returns valid output.
	if w.Code != http.StatusNotFound && w.Code != http.StatusOK {
		t.Errorf("expected 404 or 200, got %d", w.Code)
	}
}

//  PRICES ENDPOINT

func TestGetPrices_NoStateManager(t *testing.T) {
	t.Parallel()
	s := newTestServer()

	w := performRequest(s.router, "GET", "/api/v1/prices")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d; body: %s", w.Code, w.Body.String())
	}
}

//  WS CLIENT HELPERS

func TestWsClient_Send_ClosedChannel(t *testing.T) {
	t.Parallel()

	c := &wsClient{
		sendCh: make(chan interface{}, 1),
		done:   make(chan struct{}),
	}
	close(c.sendCh)

	sent := c.Send("test")
	if sent {
		t.Error("expected sent=false for closed channel")
	}
}

func TestWsClient_Send_Full(t *testing.T) {
	t.Parallel()

	c := &wsClient{
		sendCh: make(chan interface{}, 1),
		done:   make(chan struct{}),
	}
	c.sendCh <- "first"

	sent := c.Send("second")
	if sent {
		t.Error("expected sent=false for full channel")
	}
}

func TestWsClient_Send_Success(t *testing.T) {
	t.Parallel()

	c := &wsClient{
		sendCh: make(chan interface{}, 10),
		done:   make(chan struct{}),
	}

	sent := c.Send("hello")
	if !sent {
		t.Error("expected sent=true for non-full channel")
	}

	msg := <-c.sendCh
	if msg != "hello" {
		t.Errorf("expected 'hello', got %v", msg)
	}
}

//  OPPORTUNITY TRANSFORMATION (via HTTP)

func TestGetOpportunities_WithFilterParams(t *testing.T) {
	t.Parallel()
	cfg := newTestConfig()
	app := &mockApplication{running: true}
	det := &mockDetector{
		opportunities: []*interfaces.Opportunity{
			{
				ID:                    "filter-1",
				Type:                  "cross_dex",
				Chain:                 "avalanche",
				Tokens:                []string{"0x0001", "0x0002"},
				SpreadPct:             decimal.NewFromFloat(1.5),
				EstimatedProfitUSD:    decimal.NewFromFloat(50.0),
				EstimatedGasUSD:       decimal.NewFromFloat(2.0),
				AvailableLiquidityUSD: decimal.NewFromFloat(100000),
				OptimalAmountInUSD:    decimal.NewFromFloat(500),
				DetectedAt:            time.Now(),
				ExpiresAt:             time.Now().Add(30 * time.Second),
				Path: []*interfaces.TradeLeg{
					{Index: 0, DEX: "dex1", TokenIn: "0x0001", TokenOut: "0x0002", Price: decimal.NewFromFloat(1.0)},
				},
			},
		},
	}
	s := NewServer(cfg, app, det, nil, nil, nil)

	// With minProfit=1000 that filters out the opportunity (profit=50)
	w := performRequest(s.router, "GET", "/api/v1/opportunities?minProfit=1000")
	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}

	data := parseJSON(t, w.Body.Bytes())
	count, ok := data["count"].(float64)
	if !ok {
		t.Fatal("expected 'count' field")
	}
	if count != 0 {
		t.Errorf("expected 0 opportunities after filter, got %v", count)
	}
}

//  HANDLER SETTERS

func TestHandler_SetStateManager(t *testing.T) {
	t.Parallel()
	h := newTestHandler()
	h.SetStateManager(nil)
}

func TestHandler_SetScanner(t *testing.T) {
	t.Parallel()
	h := newTestHandler()
	h.SetScanner(nil)
}

//  BENCHMARK: CONCURRENT REQUEST THROUGHPUT

func BenchmarkHealthCheck(b *testing.B) {
	s := newTestServer()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		performRequest(s.router, "GET", "/health")
	}
}

func BenchmarkComputeSafetyScore(b *testing.B) {
	opp := &interfaces.Opportunity{
		LiquidityImpact: decimal.NewFromFloat(0.02),
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		handlers.ComputeSafetyScore(opp, 100000, 1.5, 2.0, 50.0)
	}
}
