package sandbox

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// Sandbox provides simulation capabilities for trades before execution
// CRITICAL: No real trade should happen without passing through Sandbox first
type Sandbox struct {
	config *SandboxConfig

	// Simulators by chain
	simulators map[string]ChainSimulator

	// Queue for pending simulations
	queue   chan *SimulationRequest
	results sync.Map // requestID -> *SimulationResult

	// Statistics
	stats *SimulationStats

	// Rate limiting
	activeSimulations atomic.Int32

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.RWMutex
}

// ChainSimulator interface for chain-specific simulation
type ChainSimulator interface {
	// Simulate performs a simulation and returns the result
	Simulate(ctx context.Context, req *SimulationRequest) (*SimulationResult, error)

	// GetGasPrice returns current gas price
	GetGasPrice(ctx context.Context) (decimal.Decimal, error)

	// GetBlockNumber returns current block number
	GetBlockNumber(ctx context.Context) (uint64, error)

	// EstimateGas estimates gas for a transaction
	EstimateGas(ctx context.Context, req *SimulationRequest) (uint64, error)
}

// NewSandbox creates a new sandbox
func NewSandbox(config *SandboxConfig) *Sandbox {
	if config == nil {
		config = DefaultSandboxConfig()
	}

	return &Sandbox{
		config:     config,
		simulators: make(map[string]ChainSimulator),
		queue:      make(chan *SimulationRequest, config.MaxQueueSize),
		stats: &SimulationStats{
			ByChain: make(map[string]*ChainSimStats),
		},
	}
}

// RegisterSimulator registers a chain-specific simulator
func (s *Sandbox) RegisterSimulator(chain string, sim ChainSimulator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.simulators[chain] = sim

	logger.Info("Sandbox simulator registered",
		logger.String("chain", chain),
	)
}

// Start begins the sandbox workers
func (s *Sandbox) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ctx, s.cancel = context.WithCancel(ctx)

	// Start worker pool
	numWorkers := s.config.MaxConcurrentSims
	for i := 0; i < numWorkers; i++ {
		s.wg.Add(1)
		go s.worker(i)
	}

	logger.Info("Sandbox started",
		logger.Int("workers", numWorkers),
		logger.Int("queue_size", s.config.MaxQueueSize),
	)

	return nil
}

// Stop stops the sandbox
func (s *Sandbox) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cancel != nil {
		s.cancel()
	}

	close(s.queue)
	s.wg.Wait()

	logger.Info("Sandbox stopped",
		logger.Int64("total_simulations", s.stats.TotalSimulations),
	)
}

// worker processes simulation requests
func (s *Sandbox) worker(id int) {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case req, ok := <-s.queue:
			if !ok {
				return
			}
			s.processRequest(req)
		}
	}
}

// Simulate submits a simulation request and waits for result
func (s *Sandbox) Simulate(ctx context.Context, req *SimulationRequest) (*SimulationResult, error) {
	// Validate request
	if errs := ValidateRequest(req); len(errs) > 0 {
		return &SimulationResult{
			Status:       SimStatusFailed,
			ErrorCode:    "VALIDATION_ERROR",
			ErrorMessage: errs[0].Message,
		}, fmt.Errorf("validation failed: %s", errs[0].Message)
	}

	// Assign ID if not set
	if req.ID == "" {
		req.ID = uuid.New().String()
	}
	req.CreatedAt = time.Now()

	// Check if we have a simulator for this chain
	s.mu.RLock()
	sim, exists := s.simulators[req.Chain]
	s.mu.RUnlock()

	if !exists {
		// Use fallback simulation
		return s.fallbackSimulation(ctx, req)
	}

	// Direct execution (synchronous)
	s.activeSimulations.Add(1)
	defer s.activeSimulations.Add(-1)

	result, err := s.executeSimulation(ctx, sim, req)
	if err != nil {
		return nil, err
	}

	// Update statistics
	s.updateStats(result)

	return result, nil
}

// SimulateAsync submits a simulation request asynchronously
func (s *Sandbox) SimulateAsync(req *SimulationRequest) (string, error) {
	// Validate request
	if errs := ValidateRequest(req); len(errs) > 0 {
		return "", fmt.Errorf("validation failed: %s", errs[0].Message)
	}

	// Assign ID if not set
	if req.ID == "" {
		req.ID = uuid.New().String()
	}
	req.CreatedAt = time.Now()

	// Submit to queue
	select {
	case s.queue <- req:
		return req.ID, nil
	default:
		return "", fmt.Errorf("simulation queue full")
	}
}

// GetResult retrieves a simulation result by request ID
func (s *Sandbox) GetResult(requestID string) *SimulationResult {
	if value, ok := s.results.Load(requestID); ok {
		return value.(*SimulationResult)
	}
	return nil
}

// processRequest processes a single simulation request
func (s *Sandbox) processRequest(req *SimulationRequest) {
	ctx, cancel := context.WithTimeout(s.ctx, s.config.SimTimeout)
	defer cancel()

	s.activeSimulations.Add(1)
	defer s.activeSimulations.Add(-1)

	s.mu.RLock()
	sim, exists := s.simulators[req.Chain]
	s.mu.RUnlock()

	var result *SimulationResult
	var err error

	if exists {
		result, err = s.executeSimulation(ctx, sim, req)
	} else {
		result, err = s.fallbackSimulation(ctx, req)
	}

	if err != nil {
		result = &SimulationResult{
			RequestID:    req.ID,
			Status:       SimStatusFailed,
			ErrorCode:    "EXECUTION_ERROR",
			ErrorMessage: err.Error(),
			CompletedAt:  time.Now(),
		}
	}

	// Store result
	s.results.Store(req.ID, result)

	// Update statistics
	s.updateStats(result)
}

// executeSimulation runs the actual simulation
func (s *Sandbox) executeSimulation(ctx context.Context, sim ChainSimulator, req *SimulationRequest) (*SimulationResult, error) {
	startTime := time.Now()

	result, err := sim.Simulate(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("simulation failed: %w", err)
	}

	result.RequestID = req.ID
	result.ID = uuid.New().String()
	result.LatencyMs = time.Since(startTime).Milliseconds()
	result.StartedAt = startTime
	result.CompletedAt = time.Now()

	// Calculate if would be profitable
	if result.NetProfit.GreaterThan(s.config.MinProfitRequired) &&
		result.Slippage.LessThanOrEqual(s.config.MaxSlippageAllowed) {
		result.WouldBeSuccess = true
	}

	return result, nil
}

// fallbackSimulation REJECTS trades when no chain-specific simulator exists
// Returning simulated data here would give false confidence.
// Without a real simulator, we CANNOT verify the trade will succeed.
func (s *Sandbox) fallbackSimulation(ctx context.Context, req *SimulationRequest) (*SimulationResult, error) {
	startTime := time.Now()

	// Return a FAILED result instead of fake "completed" data.
	// This ensures no trade is executed without real on-chain simulation.
	result := &SimulationResult{
		ID:             uuid.New().String(),
		RequestID:      req.ID,
		Status:         SimStatusFailed,
		ErrorCode:      "NO_SIMULATOR",
		ErrorMessage:   fmt.Sprintf("no chain simulator registered for %s — cannot verify trade safety", req.Chain),
		WouldBeSuccess: false,
		LatencyMs:      time.Since(startTime).Milliseconds(),
		StartedAt:      startTime,
		CompletedAt:    time.Now(),
	}

	logger.Error("Fallback simulation REJECTED trade — no chain simulator registered",
		logger.String("chain", req.Chain),
		logger.String("request_id", req.ID),
		logger.String("token_in", req.TokenIn),
		logger.String("token_out", req.TokenOut),
		logger.String("amount_in", req.AmountIn.String()),
	)

	return result, fmt.Errorf("no simulator registered for chain %s: cannot simulate trade safely", req.Chain)
}

// updateStats updates simulation statistics
func (s *Sandbox) updateStats(result *SimulationResult) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.stats.TotalSimulations++

	switch result.Status {
	case SimStatusCompleted:
		s.stats.SuccessfulSimulations++
		if result.WouldBeSuccess {
			s.stats.TotalWouldBeProfit = s.stats.TotalWouldBeProfit.Add(result.NetProfit)
		}
	case SimStatusFailed:
		s.stats.FailedSimulations++
		if result.NetProfit.IsNegative() {
			s.stats.TotalWouldBeLoss = s.stats.TotalWouldBeLoss.Add(result.NetProfit.Abs())
		}
	case SimStatusTimeout:
		s.stats.TimeoutSimulations++
	}

	// Update latency stats
	if s.stats.TotalSimulations > 0 {
		currentAvg := s.stats.AvgLatencyMs
		newLatency := float64(result.LatencyMs)
		s.stats.AvgLatencyMs = (currentAvg*float64(s.stats.TotalSimulations-1) + newLatency) / float64(s.stats.TotalSimulations)
	}
	if result.LatencyMs > s.stats.MaxLatencyMs {
		s.stats.MaxLatencyMs = result.LatencyMs
	}

	s.stats.LastUpdate = time.Now()
}

// GetStats returns simulation statistics
func (s *Sandbox) GetStats() *SimulationStats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Make a copy
	stats := *s.stats
	return &stats
}

// IsHealthy checks if sandbox is healthy
func (s *Sandbox) IsHealthy() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Check if we have at least one simulator
	if len(s.simulators) == 0 {
		return false
	}

	// Check queue is not too full
	queueUsage := float64(len(s.queue)) / float64(s.config.MaxQueueSize)
	if queueUsage > 0.9 {
		return false
	}

	return true
}

// MustSimulate runs simulation and returns error if would-be unsuccessful
// Use this before executing any real trade
func (s *Sandbox) MustSimulate(ctx context.Context, req *SimulationRequest) (*SimulationResult, error) {
	result, err := s.Simulate(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("simulation error: %w", err)
	}

	if result.Status != SimStatusCompleted {
		return result, fmt.Errorf("simulation failed: %s - %s", result.ErrorCode, result.ErrorMessage)
	}

	if !result.WouldBeSuccess {
		return result, fmt.Errorf("simulation shows unprofitable trade: net_profit=%s, slippage=%s%%",
			result.NetProfit.String(), result.Slippage.String())
	}

	return result, nil
}

// SimulateSwap is a convenience method for simple swaps
func (s *Sandbox) SimulateSwap(ctx context.Context, chain, dex, tokenIn, tokenOut string, amountIn decimal.Decimal) (*SimulationResult, error) {
	req := &SimulationRequest{
		Type:        SimTypeSwap,
		Chain:       chain,
		DEX:         dex,
		TokenIn:     tokenIn,
		TokenOut:    tokenOut,
		AmountIn:    amountIn,
		MaxSlippage: s.config.MaxSlippageAllowed,
		RequestedBy: "user",
	}

	return s.Simulate(ctx, req)
}

// SimulateArbitrage is a convenience method for arbitrage simulations
func (s *Sandbox) SimulateArbitrage(ctx context.Context, chain string, path []SwapStep, amountIn decimal.Decimal) (*SimulationResult, error) {
	req := &SimulationRequest{
		Type:        SimTypeArbitrage,
		Chain:       chain,
		Path:        path,
		AmountIn:    amountIn,
		MaxSlippage: s.config.MaxSlippageAllowed,
		RequestedBy: "brain",
	}

	if len(path) > 0 {
		req.TokenIn = path[0].TokenIn
		req.TokenOut = path[len(path)-1].TokenOut
	}

	return s.Simulate(ctx, req)
}
