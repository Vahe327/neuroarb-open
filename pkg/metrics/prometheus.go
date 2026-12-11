package metrics

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"neuroarb/pkg/logger"

	"go.uber.org/zap"
)

var (
	instance *Metrics
	once     sync.Once
)

// Metrics holds all Prometheus metrics for the application
type Metrics struct {
	// Opportunities
	OpportunitiesDetected *prometheus.CounterVec
	OpportunitiesExecuted *prometheus.CounterVec
	OpportunitiesSkipped  *prometheus.CounterVec
	SpreadPercent         *prometheus.GaugeVec

	// Executions
	ExecutionDuration *prometheus.HistogramVec
	ExecutionProfit   *prometheus.GaugeVec
	ExecutionSlippage *prometheus.HistogramVec
	ExecutionSuccess  *prometheus.CounterVec
	ExecutionFailed   *prometheus.CounterVec

	// Balances
	WalletBalance *prometheus.GaugeVec
	GasBalance    *prometheus.GaugeVec

	// Prices
	TokenPrice       *prometheus.GaugeVec
	PriceUpdateDelay *prometheus.HistogramVec

	// Blockchain
	RPCLatency     *prometheus.HistogramVec
	RPCErrors      *prometheus.CounterVec
	RPCRequests    *prometheus.CounterVec
	BlockHeight    *prometheus.GaugeVec
	PendingTxCount *prometheus.GaugeVec

	// Security
	HoneypotChecks     *prometheus.CounterVec
	HoneypotDetected   *prometheus.CounterVec
	SafetyScoreAverage *prometheus.GaugeVec

	// Risk
	DailyPnL            *prometheus.GaugeVec
	ConsecutiveLosses   *prometheus.GaugeVec
	ExposurePercent     *prometheus.GaugeVec
	CircuitBreakerTrips *prometheus.CounterVec

	// API
	HTTPRequestDuration  *prometheus.HistogramVec
	HTTPRequestTotal     *prometheus.CounterVec
	WebSocketConnections prometheus.Gauge

	// System
	GoroutineCount prometheus.Gauge
	MemoryUsage    prometheus.Gauge
	Uptime         prometheus.Counter

	// Scanner
	ScanLatency *prometheus.HistogramVec
	GasPrice    *prometheus.GaugeVec

	// Executions extended
	ExecutionsSuccessful *prometheus.CounterVec
	ExecutionsFailed     *prometheus.CounterVec
	ProfitTotal          *prometheus.CounterVec
	PendingTransactions  prometheus.Gauge

	// Risk extended
	RiskScore   prometheus.Gauge
	DailyProfit prometheus.Gauge
	DailyLoss   prometheus.Gauge
	WinRate     prometheus.Gauge

	// Security extended
	SecurityCheckLatency prometheus.Histogram

	// API extended
	APIRequests *prometheus.CounterVec
	APILatency  *prometheus.HistogramVec
}

// Init initializes the global metrics instance
func Init() *Metrics {
	once.Do(func() {
		instance = newMetrics()
		instance.register()
	})
	return instance
}

// Get returns the global metrics instance
func Get() *Metrics {
	if instance == nil {
		return Init()
	}
	return instance
}

func newMetrics() *Metrics {
	return &Metrics{
		// Opportunities
		OpportunitiesDetected: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_opportunities_detected_total",
				Help: "Total number of arbitrage opportunities detected",
			},
			[]string{"chain", "type"},
		),
		OpportunitiesExecuted: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_opportunities_executed_total",
				Help: "Total number of opportunities executed",
			},
			[]string{"chain", "type"},
		),
		OpportunitiesSkipped: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_opportunities_skipped_total",
				Help: "Total number of opportunities skipped",
			},
			[]string{"chain", "type", "reason"},
		),
		SpreadPercent: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_spread_percent",
				Help: "Current spread percentage by pair and dex",
			},
			[]string{"chain", "pair", "dex_buy", "dex_sell"},
		),

		// Executions
		ExecutionDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "neuroarb_execution_duration_seconds",
				Help:    "Duration of trade executions",
				Buckets: []float64{0.1, 0.5, 1, 2, 5, 10, 30},
			},
			[]string{"chain", "type"},
		),
		ExecutionProfit: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_execution_profit_usd",
				Help: "Profit from last execution in USD",
			},
			[]string{"chain"},
		),
		ExecutionSlippage: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "neuroarb_execution_slippage_percent",
				Help:    "Actual slippage percentage",
				Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10},
			},
			[]string{"chain", "dex"},
		),
		ExecutionSuccess: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_execution_success_total",
				Help: "Total successful executions",
			},
			[]string{"chain"},
		),
		ExecutionFailed: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_execution_failed_total",
				Help: "Total failed executions",
			},
			[]string{"chain", "error_type"},
		),

		// Balances
		WalletBalance: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_wallet_balance",
				Help: "Wallet balance by chain and token",
			},
			[]string{"chain", "token"},
		),
		GasBalance: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_gas_balance",
				Help: "Native token balance for gas",
			},
			[]string{"chain"},
		),

		// Prices
		TokenPrice: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_token_price_usd",
				Help: "Token price in USD",
			},
			[]string{"chain", "token", "dex"},
		),
		PriceUpdateDelay: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "neuroarb_price_update_delay_ms",
				Help:    "Delay in price updates",
				Buckets: []float64{10, 50, 100, 250, 500, 1000, 2000},
			},
			[]string{"chain", "dex"},
		),

		// Blockchain
		RPCLatency: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "neuroarb_rpc_latency_seconds",
				Help:    "RPC request latency",
				Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2},
			},
			[]string{"chain", "method"},
		),
		RPCErrors: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_rpc_errors_total",
				Help: "Total RPC errors",
			},
			[]string{"chain", "method", "error_type"},
		),
		RPCRequests: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_rpc_requests_total",
				Help: "Total RPC requests",
			},
			[]string{"chain", "method"},
		),
		BlockHeight: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_block_height",
				Help: "Current block height",
			},
			[]string{"chain"},
		),
		PendingTxCount: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_pending_tx_count",
				Help: "Number of pending transactions",
			},
			[]string{"chain"},
		),

		// Security
		HoneypotChecks: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_honeypot_checks_total",
				Help: "Total honeypot checks performed",
			},
			[]string{"chain"},
		),
		HoneypotDetected: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_honeypot_detected_total",
				Help: "Total honeypots detected",
			},
			[]string{"chain"},
		),
		SafetyScoreAverage: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_safety_score_average",
				Help: "Average safety score",
			},
			[]string{"chain"},
		),

		// Risk
		DailyPnL: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_daily_pnl_usd",
				Help: "Daily P&L in USD",
			},
			[]string{"chain"},
		),
		ConsecutiveLosses: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_consecutive_losses",
				Help: "Current consecutive losses count",
			},
			[]string{"chain"},
		),
		ExposurePercent: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_exposure_percent",
				Help: "Current exposure percentage",
			},
			[]string{"chain"},
		),
		CircuitBreakerTrips: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_circuit_breaker_trips_total",
				Help: "Total circuit breaker trips",
			},
			[]string{"chain", "reason"},
		),

		// API
		HTTPRequestDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "neuroarb_http_request_duration_seconds",
				Help:    "HTTP request duration",
				Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1},
			},
			[]string{"method", "path", "status"},
		),
		HTTPRequestTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_http_requests_total",
				Help: "Total HTTP requests",
			},
			[]string{"method", "path", "status"},
		),
		WebSocketConnections: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "neuroarb_websocket_connections",
				Help: "Current WebSocket connections",
			},
		),

		// System
		GoroutineCount: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "neuroarb_goroutines",
				Help: "Current number of goroutines",
			},
		),
		MemoryUsage: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "neuroarb_memory_bytes",
				Help: "Current memory usage in bytes",
			},
		),
		Uptime: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "neuroarb_uptime_seconds",
				Help: "Application uptime in seconds",
			},
		),

		// Scanner
		ScanLatency: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "neuroarb_scan_latency_seconds",
				Help:    "Scanner latency per chain",
				Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2},
			},
			[]string{"chain"},
		),
		GasPrice: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "neuroarb_gas_price_gwei",
				Help: "Current gas price in Gwei",
			},
			[]string{"chain"},
		),

		// Executions extended
		ExecutionsSuccessful: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_executions_successful_total",
				Help: "Total successful executions",
			},
			[]string{"chain"},
		),
		ExecutionsFailed: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_executions_failed_total",
				Help: "Total failed executions",
			},
			[]string{"chain", "reason"},
		),
		ProfitTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_profit_total_usd",
				Help: "Total profit in USD",
			},
			[]string{"chain"},
		),
		PendingTransactions: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "neuroarb_pending_transactions",
				Help: "Number of pending transactions",
			},
		),

		// Risk extended
		RiskScore: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "neuroarb_risk_score",
				Help: "Current risk score",
			},
		),
		DailyProfit: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "neuroarb_daily_profit_usd",
				Help: "Daily profit in USD",
			},
		),
		DailyLoss: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "neuroarb_daily_loss_usd",
				Help: "Daily loss in USD",
			},
		),
		WinRate: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "neuroarb_win_rate_percent",
				Help: "Current win rate percentage",
			},
		),

		// Security extended
		SecurityCheckLatency: prometheus.NewHistogram(
			prometheus.HistogramOpts{
				Name:    "neuroarb_security_check_latency_seconds",
				Help:    "Security check latency",
				Buckets: []float64{0.1, 0.5, 1, 2, 5, 10},
			},
		),

		// API extended
		APIRequests: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neuroarb_api_requests_total",
				Help: "Total API requests",
			},
			[]string{"method", "path"},
		),
		APILatency: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "neuroarb_api_latency_seconds",
				Help:    "API request latency",
				Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1},
			},
			[]string{"path"},
		),
	}
}

func (m *Metrics) register() {
	// Opportunities
	prometheus.MustRegister(m.OpportunitiesDetected)
	prometheus.MustRegister(m.OpportunitiesExecuted)
	prometheus.MustRegister(m.OpportunitiesSkipped)
	prometheus.MustRegister(m.SpreadPercent)

	// Executions
	prometheus.MustRegister(m.ExecutionDuration)
	prometheus.MustRegister(m.ExecutionProfit)
	prometheus.MustRegister(m.ExecutionSlippage)
	prometheus.MustRegister(m.ExecutionSuccess)
	prometheus.MustRegister(m.ExecutionFailed)

	// Balances
	prometheus.MustRegister(m.WalletBalance)
	prometheus.MustRegister(m.GasBalance)

	// Prices
	prometheus.MustRegister(m.TokenPrice)
	prometheus.MustRegister(m.PriceUpdateDelay)

	// Blockchain
	prometheus.MustRegister(m.RPCLatency)
	prometheus.MustRegister(m.RPCErrors)
	prometheus.MustRegister(m.RPCRequests)
	prometheus.MustRegister(m.BlockHeight)
	prometheus.MustRegister(m.PendingTxCount)

	// Security
	prometheus.MustRegister(m.HoneypotChecks)
	prometheus.MustRegister(m.HoneypotDetected)
	prometheus.MustRegister(m.SafetyScoreAverage)

	// Risk
	prometheus.MustRegister(m.DailyPnL)
	prometheus.MustRegister(m.ConsecutiveLosses)
	prometheus.MustRegister(m.ExposurePercent)
	prometheus.MustRegister(m.CircuitBreakerTrips)

	// API
	prometheus.MustRegister(m.HTTPRequestDuration)
	prometheus.MustRegister(m.HTTPRequestTotal)
	prometheus.MustRegister(m.WebSocketConnections)

	// System
	prometheus.MustRegister(m.GoroutineCount)
	prometheus.MustRegister(m.MemoryUsage)
	prometheus.MustRegister(m.Uptime)

	// Scanner
	prometheus.MustRegister(m.ScanLatency)
	prometheus.MustRegister(m.GasPrice)

	// Executions extended
	prometheus.MustRegister(m.ExecutionsSuccessful)
	prometheus.MustRegister(m.ExecutionsFailed)
	prometheus.MustRegister(m.ProfitTotal)
	prometheus.MustRegister(m.PendingTransactions)

	// Risk extended
	prometheus.MustRegister(m.RiskScore)
	prometheus.MustRegister(m.DailyProfit)
	prometheus.MustRegister(m.DailyLoss)
	prometheus.MustRegister(m.WinRate)

	// Security extended
	prometheus.MustRegister(m.SecurityCheckLatency)

	// API extended
	prometheus.MustRegister(m.APIRequests)
	prometheus.MustRegister(m.APILatency)
}

// Handler returns the Prometheus HTTP handler
func Handler() http.Handler {
	return promhttp.Handler()
}

// StartServer starts a metrics server on the given port
func StartServer(port int) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", Handler())

	server := &http.Server{
		Addr:    ":" + strconv.Itoa(port),
		Handler: mux,
	}

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			// Log error instead of panic — port conflict should not crash the process
			logger.Error("Metrics server failed to start",
				zap.Int("port", port),
				zap.Error(err),
			)
		}
	}()

	return server
}

// RecordRPCLatency records the latency of an RPC call
func (m *Metrics) RecordRPCLatency(chain, method string, duration time.Duration) {
	m.RPCLatency.WithLabelValues(chain, method).Observe(duration.Seconds())
	m.RPCRequests.WithLabelValues(chain, method).Inc()
}

// RecordRPCError records an RPC error
func (m *Metrics) RecordRPCError(chain, method, errorType string) {
	m.RPCErrors.WithLabelValues(chain, method, errorType).Inc()
}

// RecordExecution records an execution result
func (m *Metrics) RecordExecution(chain, execType string, duration time.Duration, profitUSD float64, success bool, errorType string) {
	m.ExecutionDuration.WithLabelValues(chain, execType).Observe(duration.Seconds())
	m.ExecutionProfit.WithLabelValues(chain).Set(profitUSD)

	if success {
		m.ExecutionSuccess.WithLabelValues(chain).Inc()
	} else {
		m.ExecutionFailed.WithLabelValues(chain, errorType).Inc()
	}
}

// RecordOpportunity records a detected opportunity
func (m *Metrics) RecordOpportunity(chain, oppType string, executed bool, skipReason string) {
	m.OpportunitiesDetected.WithLabelValues(chain, oppType).Inc()

	if executed {
		m.OpportunitiesExecuted.WithLabelValues(chain, oppType).Inc()
	} else if skipReason != "" {
		m.OpportunitiesSkipped.WithLabelValues(chain, oppType, skipReason).Inc()
	}
}

// UpdateBalance updates the wallet balance metric
func (m *Metrics) UpdateBalance(chain, token string, balance float64) {
	m.WalletBalance.WithLabelValues(chain, token).Set(balance)
}

// UpdateGasBalance updates the gas balance metric
func (m *Metrics) UpdateGasBalance(chain string, balance float64) {
	m.GasBalance.WithLabelValues(chain).Set(balance)
}

// IncrementCounter increments a generic counter
// This is a convenience method for incrementing counters with arbitrary labels
func (m *Metrics) IncrementCounter(name string, labels map[string]string) {
	// Use RPCRequests as a general-purpose counter for updates
	// In production, you might want to register dynamic counters
	chain := labels["pool"]
	if chain == "" {
		chain = "unknown"
	}
	m.RPCRequests.WithLabelValues(name, chain).Inc()
}
