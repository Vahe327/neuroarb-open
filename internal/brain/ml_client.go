package brain

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	pb "neuroarb/internal/brain/brainpb"

	"github.com/shopspring/decimal"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

type MLClient struct {
	conn   *grpc.ClientConn
	client pb.BrainMLClient
	logger *zap.Logger

	mu        sync.RWMutex
	connected atomic.Bool
	healthy   atomic.Bool

	// Circuit breaker
	failures    atomic.Int64
	maxFailures int64
	lastFailure atomic.Int64 // unix ms
	cooldownMs  int64

	// Metrics
	totalCalls   atomic.Int64
	totalErrors  atomic.Int64
	avgLatencyMs atomic.Int64

	socketPath string
	tcpAddr    string
}

func NewMLClient(socketPath string, tcpAddr string, logger *zap.Logger) *MLClient {
	return &MLClient{
		logger:      logger,
		socketPath:  socketPath,
		tcpAddr:     tcpAddr,
		maxFailures: 15,
		cooldownMs:  30000, // 30 sec cooldown after circuit break
	}
}

func (c *MLClient) Connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                10 * time.Second,
			Timeout:             5 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(10*1024*1024),
			grpc.MaxCallSendMsgSize(10*1024*1024),
		),
	}

	var conn *grpc.ClientConn
	var err error

	if c.socketPath != "" {
		conn, err = grpc.NewClient(
			"unix://"+c.socketPath,
			opts...,
		)
		if err == nil {
			_, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			testConn, testErr := net.DialTimeout("unix", c.socketPath, 2*time.Second)
			if testErr == nil {
				testConn.Close()
				c.conn = conn
				c.client = pb.NewBrainMLClient(conn)
				c.connected.Store(true)
				c.logger.Info("ML client connected via Unix socket",
					zap.String("socket", c.socketPath))

				// Do first health check immediately
				if h, _, hErr := c.HealthCheck(context.Background()); hErr == nil && h {
					c.healthy.Store(true)
				}

				// Periodic health check with long-lived context
				go c.healthCheck(context.Background())
				return nil
			}
			conn.Close()
		}
	}

	if c.tcpAddr != "" {
		conn, err = grpc.NewClient(
			c.tcpAddr,
			opts...,
		)
		if err != nil {
			return fmt.Errorf("connect to brain ML: %w", err)
		}

		c.conn = conn
		c.client = pb.NewBrainMLClient(conn)
		c.connected.Store(true)
		c.logger.Info("ML client connected via TCP",
			zap.String("addr", c.tcpAddr))

		// Do first health check immediately
		if h, _, hErr := c.HealthCheck(context.Background()); hErr == nil && h {
			c.healthy.Store(true)
		}

		// Periodic health check with long-lived context
		go c.healthCheck(context.Background())
		return nil
	}

	return fmt.Errorf("no brain ML address configured")
}

func (c *MLClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.connected.Store(false)
	c.healthy.Store(false)

	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

func (c *MLClient) IsConnected() bool {
	return c.connected.Load() && c.healthy.Load()
}

// CIRCUIT BREAKER

func (c *MLClient) isCircuitOpen() bool {
	if c.failures.Load() < c.maxFailures {
		return false
	}
	// Check cooldown
	lastFail := c.lastFailure.Load()
	if time.Now().UnixMilli()-lastFail > c.cooldownMs {
		c.failures.Store(0)
		return false
	}
	return true
}

func (c *MLClient) recordSuccess() {
	c.failures.Store(0)
	c.totalCalls.Add(1)
}

func (c *MLClient) recordFailure() {
	c.failures.Add(1)
	c.lastFailure.Store(time.Now().UnixMilli())
	c.totalErrors.Add(1)
	c.totalCalls.Add(1)
}

func (c *MLClient) TrainOnOpportunity(ctx context.Context, opp *OpportunityMLData) error {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil // graceful degradation
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req := &pb.OpportunityEvent{
		Key:                opp.Key,
		Chain:              opp.Chain,
		Type:               opp.Type,
		Tokens:             opp.Tokens,
		Dexes:              opp.DEXes,
		SpreadPct:          opp.SpreadPct.String(),
		EstimatedProfitUsd: opp.EstimatedProfitUSD.String(),
		LiquidityUsd:       opp.LiquidityUSD.String(),
		GasPriceGwei:       opp.GasPriceGwei.String(),
		TimestampMs:        opp.TimestampMs,
		DurationMs:         opp.DurationMs,
		DetectionCount:     opp.DetectionCount,
		IsExpired:          opp.IsExpired,
	}

	_, err := c.client.TrainOnOpportunity(ctx, req)
	if err != nil {
		c.recordFailure()
		c.logger.Debug("ML train opportunity failed", zap.Error(err))
		return nil
	}

	c.recordSuccess()
	return nil
}

func (c *MLClient) TrainOnTradeResult(ctx context.Context, trade *TradeMLData) error {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req := &pb.TradeResultEvent{
		OpportunityKey:    trade.OpportunityKey,
		Chain:             trade.Chain,
		Type:              trade.Type,
		Tokens:            trade.Tokens,
		Dexes:             trade.DEXes,
		Success:           trade.Success,
		ExpectedProfitUsd: trade.ExpectedProfitUSD.String(),
		ActualProfitUsd:   trade.ActualProfitUSD.String(),
		ExpectedSlippage:  trade.ExpectedSlippage.String(),
		ActualSlippage:    trade.ActualSlippage.String(),
		GasUsed:           trade.GasUsed.String(),
		GasPriceGwei:      trade.GasPriceGwei.String(),
		ExecutionTimeMs:   trade.ExecutionTimeMs,
		FailureReason:     trade.FailureReason,
		TimestampMs:       trade.TimestampMs,
		SpreadPct:         trade.SpreadPct.String(),
		LiquidityUsd:      trade.LiquidityUSD.String(),
		PoolReserveUsd:    trade.PoolReserveUSD.String(),
		HoneypotResult:    string(trade.HoneypotResult),
	}

	_, err := c.client.TrainOnTradeResult(ctx, req)
	if err != nil {
		c.recordFailure()
		c.logger.Debug("ML train trade failed", zap.Error(err))
		return nil
	}

	c.recordSuccess()
	return nil
}

func (c *MLClient) TrainOnSimulation(ctx context.Context, sim *SimulationMLData) error {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req := &pb.SimulationEvent{
		OpportunityKey:     sim.OpportunityKey,
		Chain:              sim.Chain,
		Tokens:             sim.Tokens,
		Dexes:              sim.DEXes,
		WouldSucceed:       sim.WouldSucceed,
		SimulatedProfitUsd: sim.SimulatedProfitUSD.String(),
		SimulatedSlippage:  sim.SimulatedSlippage.String(),
		SimulatedGas:       sim.SimulatedGas.String(),
		ErrorMessage:       sim.ErrorMessage,
		TimestampMs:        sim.TimestampMs,
	}

	_, err := c.client.TrainOnSimulation(ctx, req)
	if err != nil {
		c.recordFailure()
		return nil
	}

	c.recordSuccess()
	return nil
}

func (c *MLClient) EvaluateOpportunity(ctx context.Context, opp *OpportunityMLData) (*MLEvaluation, error) {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil, fmt.Errorf("brain ML not connected")
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	start := time.Now()

	req := &pb.EvaluateRequest{
		Key:                opp.Key,
		Chain:              opp.Chain,
		Type:               opp.Type,
		Tokens:             opp.Tokens,
		Dexes:              opp.DEXes,
		SpreadPct:          opp.SpreadPct.String(),
		EstimatedProfitUsd: opp.EstimatedProfitUSD.String(),
		LiquidityUsd:       opp.LiquidityUSD.String(),
		GasPriceGwei:       opp.GasPriceGwei.String(),
		HourUtc:            int64(time.Now().UTC().Hour()),
		DetectionCount:     opp.DetectionCount,
		DurationMs:         opp.DurationMs,
	}

	resp, err := c.client.EvaluateOpportunity(ctx, req)
	if err != nil {
		c.recordFailure()
		return nil, fmt.Errorf("ML evaluate: %w", err)
	}

	c.recordSuccess()
	latency := time.Since(start)
	c.avgLatencyMs.Store(latency.Milliseconds())

	eval := &MLEvaluation{
		ShouldExecute:      resp.ShouldExecute,
		Confidence:         decimalFromString(resp.Confidence),
		PredictedProfitUSD: decimalFromString(resp.PredictedProfitUsd),
		RiskScore:          decimalFromString(resp.RiskScore),
		PhantomScore:       decimalFromString(resp.PhantomScore),
		ChainQuality:       decimalFromString(resp.ChainQuality),
		TimingScore:        decimalFromString(resp.TimingScore),
		Reason:             resp.Reason,
		LatencyMs:          latency.Milliseconds(),
	}

	for _, f := range resp.Factors {
		eval.Factors = append(eval.Factors, MLFactor{
			Name:         f.Name,
			Value:        f.Value,
			Weight:       f.Weight,
			Contribution: f.Contribution,
		})
	}

	return eval, nil
}

func (c *MLClient) GetChainRanking(ctx context.Context) ([]MLChainStats, error) {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil, fmt.Errorf("brain ML not connected")
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	resp, err := c.client.GetChainRanking(ctx, &pb.ChainRankingRequest{})
	if err != nil {
		c.recordFailure()
		return nil, fmt.Errorf("ML chain ranking: %w", err)
	}

	c.recordSuccess()

	var result []MLChainStats
	for _, ch := range resp.Chains {
		result = append(result, MLChainStats{
			Chain:                ch.Chain,
			TotalOpportunities:   ch.TotalOpportunities,
			RealOpportunities:    ch.RealOpportunities,
			PhantomOpportunities: ch.PhantomOpportunities,
			TotalTrades:          ch.TotalTrades,
			SuccessfulTrades:     ch.SuccessfulTrades,
			TotalProfitUSD:       decimalFromString(ch.TotalProfitUsd),
			QualityScore:         decimalFromString(ch.QualityScore),
			SuccessRate:          decimalFromString(ch.SuccessRate),
			IsEnabled:            ch.IsEnabled,
			DisabledReason:       ch.DisabledReason,
		})
	}

	return result, nil
}

func (c *MLClient) GetRecommendations(ctx context.Context) ([]MLRecommendation, error) {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil, fmt.Errorf("brain ML not connected")
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	resp, err := c.client.GetRecommendations(ctx, &pb.RecommendationsRequest{})
	if err != nil {
		c.recordFailure()
		return nil, fmt.Errorf("ML recommendations: %w", err)
	}

	c.recordSuccess()

	var result []MLRecommendation
	for _, r := range resp.Recommendations {
		result = append(result, MLRecommendation{
			Type:       r.Type,
			Target:     r.Target,
			Reason:     r.Reason,
			Confidence: r.Confidence,
			Impact:     r.Impact,
		})
	}

	return result, nil
}

func (c *MLClient) GetModelStats(ctx context.Context) (*MLModelStats, error) {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil, fmt.Errorf("brain ML not connected")
	}

	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	resp, err := c.client.GetModelStats(ctx, &pb.ModelStatsRequest{})
	if err != nil {
		c.recordFailure()
		return nil, fmt.Errorf("ML model stats: %w", err)
	}

	c.recordSuccess()

	stats := &MLModelStats{
		TotalTrainingSamples: resp.TotalTrainingSamples,
		TotalPredictions:     resp.TotalPredictions,
		UptimeSec:            resp.UptimeSec,
		ReplayBufferSize:     resp.ReplayBufferSize,
		ReplayBufferCapacity: resp.ReplayBufferCapacity,
		CPUUsagePct:          resp.CpuUsagePct,
		MemoryMB:             resp.MemoryMb,
		LastTrainMs:          resp.LastTrainMs,
		AvgPredictionMs:      resp.AvgPredictionMs,
	}

	for _, m := range resp.Models {
		stats.Models = append(stats.Models, MLModelInfo{
			Name:         m.Name,
			Type:         m.Type,
			Parameters:   m.Parameters,
			Accuracy:     m.Accuracy,
			Loss:         m.Loss,
			TrainCount:   m.TrainCount,
			PredictCount: m.PredictCount,
		})
	}

	return stats, nil
}

// V2 METHODS

func (c *MLClient) FeedSwapData(ctx context.Context, swaps []SwapMLData) (int32, error) {
	if !c.connected.Load() || c.isCircuitOpen() || len(swaps) == 0 {
		return 0, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	protoSwaps := make([]*pb.SwapData, 0, len(swaps))
	for _, s := range swaps {
		protoSwaps = append(protoSwaps, &pb.SwapData{
			Chain:               s.Chain,
			Dex:                 s.DEX,
			PoolAddress:         s.PoolAddress,
			TokenA:              s.TokenA,
			TokenB:              s.TokenB,
			AmountA:             s.AmountA.String(),
			AmountB:             s.AmountB.String(),
			ReserveA:            s.ReserveA.String(),
			ReserveB:            s.ReserveB.String(),
			Price:               s.Price.String(),
			Sender:              s.Sender,
			TxHash:              s.TxHash,
			BlockNumber:         s.BlockNumber,
			TimestampMs:         s.TimestampMs,
			GasPriceGwei:        s.GasPriceGwei.String(),
			GasUsed:             s.GasUsed.String(),
			SpreadBps:           s.SpreadBps.String(),
			Pair:                s.Pair,
			AmountInUsd:         s.AmountInUSD.String(),
			NativeTokenPriceUsd: s.NativeTokenPriceUSD.String(),
		})
	}

	c.totalCalls.Add(1)
	resp, err := c.client.FeedSwapData(ctx, &pb.FeedSwapRequest{Swaps: protoSwaps})
	if err != nil {
		c.recordFailure()
		return 0, fmt.Errorf("feed swap data: %w", err)
	}

	return resp.GetProcessed(), nil
}

func (c *MLClient) GetV2Stats(ctx context.Context) (*MLV2Stats, error) {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil, fmt.Errorf("brain ML not connected")
	}

	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	c.totalCalls.Add(1)
	resp, err := c.client.GetV2Stats(ctx, &pb.V2StatsRequest{})
	if err != nil {
		c.recordFailure()
		return nil, fmt.Errorf("get V2 stats: %w", err)
	}

	result := &MLV2Stats{
		FeatureStoreSize: resp.GetFeatureStoreSize(),
		PoolsTracked:     resp.GetPoolsTracked(),
		V2ModelsCount:    resp.GetV2ModelsCount(),
		TotalModels:      resp.GetTotalModels(),
		MemoryUsageMB:    resp.GetMemoryUsageMb(),
	}

	if cog := resp.GetCognition(); cog != nil {
		result.ActiveHypotheses = cog.GetActiveHypotheses()
		result.ConfirmedHypotheses = cog.GetConfirmedHypotheses()
		result.RejectedHypotheses = cog.GetRejectedHypotheses()
		result.OpinionsCount = cog.GetOpinionsCount()
		result.TotalMissedProfit = cog.GetTotalMissedProfitUsd()
		result.WorstMiss = cog.GetWorstMissUsd()
		result.WhatIfQueueSize = cog.GetWhatIfQueueSize()
		result.CuriosityActive = cog.GetCuriosityTasksActive()
		result.MetaLearnerStatus = cog.GetMetaLearnerStatus()
	}

	return result, nil
}

func (c *MLClient) HealthCheck(ctx context.Context) (bool, string, error) {
	if !c.connected.Load() {
		return false, "not connected", nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	resp, err := c.client.HealthCheck(ctx, &pb.HealthRequest{})
	if err != nil {
		c.healthy.Store(false)
		return false, "", fmt.Errorf("ML health check: %w", err)
	}

	c.healthy.Store(resp.Healthy)
	return resp.Healthy, resp.Status, nil
}

func (c *MLClient) healthCheck(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			healthy, status, err := c.HealthCheck(ctx)
			if err != nil {
				c.logger.Debug("ML health check failed", zap.Error(err))
				c.healthy.Store(false)
			} else if healthy {
				c.healthy.Store(true)
				c.logger.Debug("ML healthy", zap.String("status", status))
			}
		}
	}
}

func (c *MLClient) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"connected":      c.connected.Load(),
		"healthy":        c.healthy.Load(),
		"total_calls":    c.totalCalls.Load(),
		"total_errors":   c.totalErrors.Load(),
		"failures":       c.failures.Load(),
		"avg_latency_ms": c.avgLatencyMs.Load(),
		"v2_available":   true,
	}
}

// DATA TYPES

type OpportunityMLData struct {
	Key                string
	Chain              string
	Type               string
	Tokens             []string
	DEXes              []string
	SpreadPct          decimal.Decimal
	EstimatedProfitUSD decimal.Decimal
	LiquidityUSD       decimal.Decimal
	GasPriceGwei       decimal.Decimal
	TimestampMs        int64
	DurationMs         int64
	DetectionCount     int32
	IsExpired          bool
}

// HoneypotResult classifies the honeypot check outcome for ML training.
type HoneypotResult string

const (
	// HoneypotNotChecked — honeypot check was not performed or skipped.
	HoneypotNotChecked HoneypotResult = ""
	// HoneypotFailed — token is a scam (true negative for phantom_detector).
	HoneypotFailed HoneypotResult = "honeypot_failed"
	// HoneypotPassedButRevert — token is clean but trade reverted (partial positive).
	HoneypotPassedButRevert HoneypotResult = "honeypot_passed_but_revert"
	// HoneypotPassedAndExecuted — token is clean and trade succeeded (full positive).
	HoneypotPassedAndExecuted HoneypotResult = "honeypot_passed_and_executed"
)

type TradeMLData struct {
	OpportunityKey    string
	Chain             string
	Type              string
	Tokens            []string
	DEXes             []string
	Success           bool
	ExpectedProfitUSD decimal.Decimal
	ActualProfitUSD   decimal.Decimal
	ExpectedSlippage  decimal.Decimal
	ActualSlippage    decimal.Decimal
	GasUsed           decimal.Decimal
	GasPriceGwei      decimal.Decimal
	ExecutionTimeMs   int64
	FailureReason     string
	TimestampMs       int64
	SpreadPct         decimal.Decimal
	LiquidityUSD      decimal.Decimal
	PoolReserveUSD    decimal.Decimal
	HoneypotResult    HoneypotResult // Classified honeypot outcome for ML
}

type SimulationMLData struct {
	OpportunityKey     string
	Chain              string
	Tokens             []string
	DEXes              []string
	WouldSucceed       bool
	SimulatedProfitUSD decimal.Decimal
	SimulatedSlippage  decimal.Decimal
	SimulatedGas       decimal.Decimal
	ErrorMessage       string
	TimestampMs        int64
}

type MLEvaluation struct {
	ShouldExecute      bool
	Confidence         decimal.Decimal
	PredictedProfitUSD decimal.Decimal
	RiskScore          decimal.Decimal
	PhantomScore       decimal.Decimal
	ChainQuality       decimal.Decimal
	TimingScore        decimal.Decimal
	Reason             string
	Factors            []MLFactor
	LatencyMs          int64
}

type MLFactor struct {
	Name         string
	Value        string
	Weight       string
	Contribution string
}

type MLChainStats struct {
	Chain                string
	TotalOpportunities   int64
	RealOpportunities    int64
	PhantomOpportunities int64
	TotalTrades          int64
	SuccessfulTrades     int64
	TotalProfitUSD       decimal.Decimal
	QualityScore         decimal.Decimal
	SuccessRate          decimal.Decimal
	IsEnabled            bool
	DisabledReason       string
}

type MLRecommendation struct {
	Type       string
	Target     string
	Reason     string
	Confidence string
	Impact     string
}

type MLModelStats struct {
	TotalTrainingSamples int64
	TotalPredictions     int64
	UptimeSec            string
	ReplayBufferSize     int32
	ReplayBufferCapacity int32
	Models               []MLModelInfo
	CPUUsagePct          string
	MemoryMB             string
	LastTrainMs          int64
	AvgPredictionMs      string
}

type MLModelInfo struct {
	Name         string
	Type         string
	Parameters   int32
	Accuracy     string
	Loss         string
	TrainCount   int64
	PredictCount int64
}

type SwapMLData struct {
	Chain               string
	PoolAddress         string
	DEX                 string
	TokenA              string
	TokenB              string
	AmountA             decimal.Decimal
	AmountB             decimal.Decimal
	ReserveA            decimal.Decimal
	ReserveB            decimal.Decimal
	Price               decimal.Decimal
	Sender              string
	TxHash              string
	BlockNumber         int64
	TimestampMs         int64
	GasPriceGwei        decimal.Decimal
	GasUsed             decimal.Decimal
	SpreadBps           decimal.Decimal
	Pair                string
	AmountInUSD         decimal.Decimal
	NativeTokenPriceUSD decimal.Decimal
}

type MLV2Stats struct {
	FeatureStoreSize    int32
	PoolsTracked        int32
	V2ModelsCount       int32
	TotalModels         int32
	MemoryUsageMB       string
	ActiveHypotheses    int32
	ConfirmedHypotheses int32
	RejectedHypotheses  int32
	OpinionsCount       int32
	TotalMissedProfit   string
	WorstMiss           string
	WhatIfQueueSize     int32
	CuriosityActive     int32
	MetaLearnerStatus   string
}

type MLPoolHealth struct {
	HealthScore     string
	Category        string
	Warnings        []string
	SwapCount1h     int32
	Volume1hUSD     string
	UniqueTraders1h int32
	BotRatio        string
}

type MLFeeOpt struct {
	OptimalFeeGwei      string
	FeeMultiplier       string
	EstimatedGasCostUSD string
	NetProfitUSD        string
	IsProfitable        bool
}

type MLEvaluationV2 struct {
	ShouldExecute        bool
	Confidence           decimal.Decimal
	PredictedProfitUSD   decimal.Decimal
	RiskScore            decimal.Decimal
	PhantomScore         decimal.Decimal
	ChainQuality         decimal.Decimal
	TimingScore          decimal.Decimal
	Reason               string
	Factors              []MLFactor
	SignalQuality        decimal.Decimal
	PoolHealthScore      decimal.Decimal
	BotCompetition       decimal.Decimal
	SlippagePredictedBps decimal.Decimal
	FeeOptimizedGwei     decimal.Decimal
	NetProfitUSD         decimal.Decimal
	PipelineStepsPassed  int32
	PipelineStepsTotal   int32
	LatencyMs            int64
}

// EvaluateOpportunityV2 calls the V2 ensemble pipeline for a more thorough evaluation.
// Returns enriched evaluation with pool health, bot competition, fee optimization.
// Uses graceful degradation: returns nil on error so V1 decision flow continues.
func (c *MLClient) EvaluateOpportunityV2(ctx context.Context, opp *OpportunityMLData) (*MLEvaluationV2, error) {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil, fmt.Errorf("brain ML not connected")
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	start := time.Now()

	req := &pb.EvaluateRequest{
		Key:                opp.Key,
		Chain:              opp.Chain,
		Type:               opp.Type,
		Tokens:             opp.Tokens,
		Dexes:              opp.DEXes,
		SpreadPct:          opp.SpreadPct.String(),
		EstimatedProfitUsd: opp.EstimatedProfitUSD.String(),
		LiquidityUsd:       opp.LiquidityUSD.String(),
		GasPriceGwei:       opp.GasPriceGwei.String(),
		HourUtc:            int64(time.Now().UTC().Hour()),
		DetectionCount:     opp.DetectionCount,
		DurationMs:         opp.DurationMs,
	}

	c.totalCalls.Add(1)
	resp, err := c.client.EvaluateOpportunityV2(ctx, req)
	latency := time.Since(start)
	c.avgLatencyMs.Store(latency.Milliseconds())

	if err != nil {
		c.recordFailure()
		return nil, fmt.Errorf("evaluate V2: %w", err)
	}

	c.recordSuccess()

	eval := &MLEvaluationV2{
		ShouldExecute:        resp.ShouldExecute,
		Confidence:           decimalFromString(resp.Confidence),
		PredictedProfitUSD:   decimalFromString(resp.PredictedProfitUsd),
		RiskScore:            decimalFromString(resp.RiskScore),
		PhantomScore:         decimalFromString(resp.PhantomScore),
		ChainQuality:         decimalFromString(resp.ChainQuality),
		TimingScore:          decimalFromString(resp.TimingScore),
		Reason:               resp.Reason,
		SignalQuality:        decimalFromString(resp.SignalQuality),
		PoolHealthScore:      decimalFromString(resp.PoolHealthScore),
		BotCompetition:       decimalFromString(resp.BotCompetition),
		SlippagePredictedBps: decimalFromString(resp.SlippagePredictedBps),
		FeeOptimizedGwei:     decimalFromString(resp.FeeOptimizedGwei),
		NetProfitUSD:         decimalFromString(resp.NetProfitUsd),
		PipelineStepsPassed:  resp.PipelineStepsPassed,
		PipelineStepsTotal:   resp.PipelineStepsTotal,
		LatencyMs:            latency.Milliseconds(),
	}

	for _, f := range resp.Factors {
		eval.Factors = append(eval.Factors, MLFactor{
			Name:         f.Name,
			Value:        f.Value,
			Weight:       f.Weight,
			Contribution: f.Contribution,
		})
	}

	return eval, nil
}

// V3: FLASH LOAN SIZING

// FlashAmountResult holds the brain's flash loan sizing recommendation.
type FlashAmountResult struct {
	RecommendedFlashUSD decimal.Decimal
	Confidence          decimal.Decimal
	FractionPct         decimal.Decimal
	RiskScore           decimal.Decimal
	Reasoning           string
	UseFlashLoan        bool
}

// CalculateFlashAmount asks the brain ML to determine the optimal flash loan
// amount based on opportunity parameters, pool liquidity, and learned patterns.
// Returns nil and error if brain is unavailable (caller should fall back to heuristic).
func (c *MLClient) CalculateFlashAmount(
	ctx context.Context,
	chain, oppType string,
	spreadPct, liquidityUSD, estimatedProfitUSD, gasPriceGwei decimal.Decimal,
	poolReserveUSD, maxFlashUSD, minFlashUSD decimal.Decimal,
	tokens, dexes []string,
) (*FlashAmountResult, error) {
	if !c.connected.Load() || c.isCircuitOpen() {
		return nil, fmt.Errorf("brain ML not connected")
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	start := time.Now()

	req := &pb.FlashAmountRequest{
		Chain:              chain,
		Type:               oppType,
		SpreadPct:          spreadPct.String(),
		LiquidityUsd:       liquidityUSD.String(),
		EstimatedProfitUsd: estimatedProfitUSD.String(),
		GasPriceGwei:       gasPriceGwei.String(),
		Tokens:             tokens,
		Dexes:              dexes,
		PoolReserveUsd:     poolReserveUSD.String(),
		MaxFlashUsd:        maxFlashUSD.String(),
		MinFlashUsd:        minFlashUSD.String(),
	}

	resp, err := c.client.CalculateFlashAmount(ctx, req)
	if err != nil {
		c.recordFailure()
		return nil, fmt.Errorf("ML calculate flash amount: %w", err)
	}

	c.recordSuccess()
	latency := time.Since(start)
	c.avgLatencyMs.Store(latency.Milliseconds())

	result := &FlashAmountResult{
		RecommendedFlashUSD: decimalFromString(resp.RecommendedFlashUsd),
		Confidence:          decimalFromString(resp.Confidence),
		FractionPct:         decimalFromString(resp.FractionPct),
		RiskScore:           decimalFromString(resp.RiskScore),
		Reasoning:           resp.Reasoning,
		UseFlashLoan:        resp.UseFlashLoan,
	}

	return result, nil
}

func decimalFromString(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero
	}
	return d
}
