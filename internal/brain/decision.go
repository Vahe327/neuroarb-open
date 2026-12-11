package brain

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
)

// DecisionEngine handles trade decision-making with multi-factor analysis
// Combines brain knowledge, user flags, risk assessment, and ML evaluation
type DecisionEngine struct {
	brain     *Brain
	topology  *TopologyManager
	userFlags *UserFlags
	mlClient  *MLClient // ML brain gRPC client

	// Decision tracking
	decisionsToday   int
	profitableToday  int
	lossesToday      decimal.Decimal
	lastDecisionTime time.Time
	dailyResetTime   time.Time

	// Configuration
	config *DecisionConfig

	mu sync.RWMutex
}

// OpportunityContext contains all context for decision-making
type OpportunityContext struct {
	Path             *ArbitragePath             `json:"path"`
	ExpectedProfit   decimal.Decimal            `json:"expected_profit"`
	AmountIn         decimal.Decimal            `json:"amount_in"`
	MinAmountOut     decimal.Decimal            `json:"min_amount_out"`
	GasEstimate      decimal.Decimal            `json:"gas_estimate"`
	SlippageEstimate decimal.Decimal            `json:"slippage_estimate"`
	CurrentPrices    map[string]decimal.Decimal `json:"current_prices"` // token -> price
	PoolLiquidity    map[string]decimal.Decimal `json:"pool_liquidity"` // pool -> liquidity
	RecentHistory    *PathHistory               `json:"recent_history"`
	DetectedAt       time.Time                  `json:"detected_at"`
}

// PathHistory contains historical performance data for a path
type PathHistory struct {
	ExecutionCount int             `json:"execution_count"`
	SuccessCount   int             `json:"success_count"`
	AvgProfitPct   decimal.Decimal `json:"avg_profit_pct"`
	AvgSlippage    decimal.Decimal `json:"avg_slippage"`
	AvgLatencyMs   int64           `json:"avg_latency_ms"`
	LastExecution  time.Time       `json:"last_execution"`
	RecentFailRate float64         `json:"recent_fail_rate"` // Last 10 trades
}

// Decision represents the final trade decision
type Decision struct {
	// Core decision
	ShouldExecute bool           `json:"should_execute"`
	Action        DecisionAction `json:"action"`
	Reason        string         `json:"reason"`
	Confidence    float64        `json:"confidence"` // 0.0 - 1.0

	// Execution parameters
	AmountIn     decimal.Decimal `json:"amount_in"`
	MinAmountOut decimal.Decimal `json:"min_amount_out"`
	MaxSlippage  decimal.Decimal `json:"max_slippage"`
	GasBudget    decimal.Decimal `json:"gas_budget"`
	Deadline     time.Time       `json:"deadline"`

	// Analysis scores
	BrainScore   float64 `json:"brain_score"`   // Neural network assessment
	RiskScore    float64 `json:"risk_score"`    // Risk assessment (lower is better)
	ProfitScore  float64 `json:"profit_score"`  // Expected profit score
	HistoryScore float64 `json:"history_score"` // Historical success score
	MLScore      float64 `json:"ml_score"`      // ML brain evaluation score

	// Flags validation
	PassedUserFlags bool     `json:"passed_user_flags"`
	FlagViolations  []string `json:"flag_violations"`

	// Metadata
	Path              *ArbitragePath `json:"path"`
	DecisionTime      time.Time      `json:"decision_time"`
	DecisionLatencyMs int64          `json:"decision_latency_ms"`
}

// DecisionAction represents what action to take
type DecisionAction string

const (
	ActionExecute   DecisionAction = "execute"   // Execute the trade
	ActionSkip      DecisionAction = "skip"      // Skip this opportunity
	ActionSimulate  DecisionAction = "simulate"  // Run in simulation only
	ActionQueue     DecisionAction = "queue"     // Queue for later execution
	ActionEmergency DecisionAction = "emergency" // Emergency stop triggered
)

// DecisionConfig holds decision engine configuration
type DecisionConfig struct {
	// Thresholds
	MinBrainScore float64         `json:"min_brain_score"` // Minimum brain score to consider
	MinConfidence float64         `json:"min_confidence"`  // Minimum overall confidence
	MaxRiskScore  float64         `json:"max_risk_score"`  // Maximum acceptable risk
	MinProfitUSD  decimal.Decimal `json:"min_profit_usd"`  // Minimum profit to execute

	// ML brain settings
	MLEnabled       bool    `json:"ml_enabled"`        // Enable ML brain evaluation
	MLWeight        float64 `json:"ml_weight"`         // Weight of ML score in confidence (0-1)
	MLVetoThreshold float64 `json:"ml_veto_threshold"` // ML confidence above this can veto trade

	// Safety
	RequireSimulation bool            `json:"require_simulation"` // Always simulate first
	MaxDailyTrades    int             `json:"max_daily_trades"`   // Maximum trades per day
	MaxDailyLoss      decimal.Decimal `json:"max_daily_loss"`     // Maximum daily loss

	// Timing
	MaxDecisionTime time.Duration `json:"max_decision_time"` // Maximum time to make decision
	OpportunityTTL  time.Duration `json:"opportunity_ttl"`   // How long opportunity is valid
}

// DefaultDecisionConfig returns default configuration
func DefaultDecisionConfig() *DecisionConfig {
	dl := limits.Get().Brain.Decision
	return &DecisionConfig{
		MinBrainScore:     dl.MinBrainScore,
		MinConfidence:     dl.MinConfidence,
		MaxRiskScore:      dl.MaxRiskScore,
		MinProfitUSD:      decimal.NewFromFloat(dl.MinProfitUSD),
		MLEnabled:         true,
		MLWeight:          0.15,
		MLVetoThreshold:   0.7,
		RequireSimulation: true,
		MaxDailyTrades:    dl.MaxDailyTrades,
		MaxDailyLoss:      decimal.NewFromFloat(dl.MaxDailyLossUSD),
		MaxDecisionTime:   dl.MaxDecisionTime,
		OpportunityTTL:    dl.OpportunityTTL,
	}
}

// NewDecisionEngine creates a new decision engine
func NewDecisionEngine(brain *Brain, topology *TopologyManager, config *DecisionConfig) *DecisionEngine {
	if config == nil {
		config = DefaultDecisionConfig()
	}

	// validateUserFlags reads fresh flags from de.brain.GetUserFlags(), so changes
	// are seen immediately.
	return &DecisionEngine{
		brain:          brain,
		topology:       topology,
		userFlags:      brain.GetUserFlags(),
		config:         config,
		dailyResetTime: time.Now().Truncate(24 * time.Hour),
		lossesToday:    decimal.Zero,
	}
}

// SetMLClient sets the ML brain gRPC client for decision evaluation
func (de *DecisionEngine) SetMLClient(client *MLClient) {
	de.mu.Lock()
	defer de.mu.Unlock()
	de.mlClient = client
}

// MakeDecision makes a trading decision for an opportunity
func (de *DecisionEngine) MakeDecision(ctx context.Context, opp *OpportunityContext) *Decision {
	startTime := time.Now()

	de.mu.Lock()
	// Reset daily counters if needed
	if time.Now().After(de.dailyResetTime.Add(24 * time.Hour)) {
		de.decisionsToday = 0
		de.profitableToday = 0
		de.lossesToday = decimal.Zero
		de.dailyResetTime = time.Now().Truncate(24 * time.Hour)
	}
	de.mu.Unlock()

	decision := &Decision{
		Path:         opp.Path,
		DecisionTime: time.Now(),
	}

	// Step 1: Check maturity stage
	maturity := de.brain.GetMaturityStage()
	if maturity == StageEmbryo {
		decision.ShouldExecute = false
		decision.Action = ActionSimulate
		decision.Reason = "brain_in_embryo_stage_simulation_only"
		decision.Confidence = 0
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
		return decision
	}

	// Step 2: Validate against user flags (HARD LIMITS - cannot be overridden)
	flagsOK, violations := de.validateUserFlags(opp)
	decision.PassedUserFlags = flagsOK
	decision.FlagViolations = violations

	if !flagsOK {
		decision.ShouldExecute = false
		decision.Action = ActionSkip
		decision.Reason = fmt.Sprintf("user_flag_violation: %v", violations)
		decision.Confidence = 0
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
		return decision
	}

	// Step 3: Check daily limits
	de.mu.RLock()
	if de.decisionsToday >= de.config.MaxDailyTrades {
		de.mu.RUnlock()
		decision.ShouldExecute = false
		decision.Action = ActionSkip
		decision.Reason = "max_daily_trades_reached"
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
		return decision
	}
	if de.lossesToday.GreaterThan(de.config.MaxDailyLoss) {
		de.mu.RUnlock()
		decision.ShouldExecute = false
		decision.Action = ActionEmergency
		decision.Reason = "max_daily_loss_exceeded"
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
		return decision
	}
	de.mu.RUnlock()

	// Step 4: Calculate brain score
	brainScore := de.calculateBrainScore(opp)
	decision.BrainScore = brainScore

	if brainScore < de.config.MinBrainScore {
		decision.ShouldExecute = false
		decision.Action = ActionSkip
		decision.Reason = fmt.Sprintf("brain_score_too_low: %.2f < %.2f", brainScore, de.config.MinBrainScore)
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
		return decision
	}

	// Step 5: Calculate risk score
	riskScore := de.calculateRiskScore(opp)
	decision.RiskScore = riskScore

	if riskScore > de.config.MaxRiskScore {
		decision.ShouldExecute = false
		decision.Action = ActionSkip
		decision.Reason = fmt.Sprintf("risk_too_high: %.2f > %.2f", riskScore, de.config.MaxRiskScore)
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
		return decision
	}

	// Step 6: Calculate profit score
	profitScore := de.calculateProfitScore(opp)
	decision.ProfitScore = profitScore

	if opp.ExpectedProfit.LessThan(de.config.MinProfitUSD) {
		decision.ShouldExecute = false
		decision.Action = ActionSkip
		decision.Reason = fmt.Sprintf("profit_below_minimum: %s < %s", opp.ExpectedProfit, de.config.MinProfitUSD)
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
		return decision
	}

	// Step 7: Calculate history score
	historyScore := de.calculateHistoryScore(opp)
	decision.HistoryScore = historyScore

	// Step 7b: Fast-path bypass for obvious high-profit opportunities with proven history
	// Skips ML evaluation entirely when profit is high and route has strong track record
	if opp.ExpectedProfit.GreaterThan(decimal.NewFromFloat(50)) &&
		opp.RecentHistory != nil &&
		opp.RecentHistory.ExecutionCount > 10 &&
		opp.RecentHistory.SuccessCount > 0 &&
		float64(opp.RecentHistory.SuccessCount)/float64(opp.RecentHistory.ExecutionCount) > 0.8 {

		logger.Info("fast-path bypass: obvious opportunity, skipping ML evaluation",
			logger.String("chain", opp.Path.Chain),
			logger.String("profit_usd", opp.ExpectedProfit.String()),
			logger.Int("execution_count", opp.RecentHistory.ExecutionCount),
			logger.Float64("success_rate", float64(opp.RecentHistory.SuccessCount)/float64(opp.RecentHistory.ExecutionCount)),
		)

		decision.ShouldExecute = true
		decision.Action = ActionExecute
		decision.Confidence = 0.95
		decision.Reason = "fast_path: high_profit + proven_route"
		decision.BrainScore = brainScore
		decision.RiskScore = riskScore
		decision.ProfitScore = profitScore
		decision.HistoryScore = historyScore
		decision.MLScore = 0.95 // virtual high score for fast-path
		decision.AmountIn = de.calculateOptimalAmount(opp, 0.95)
		decision.MinAmountOut = opp.MinAmountOut
		decision.MaxSlippage = de.brain.GetUserFlags().MaxSlippagePct
		decision.GasBudget = opp.GasEstimate.Mul(decimal.NewFromFloat(1.2))
		decision.Deadline = time.Now().Add(30 * time.Second)
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()

		// Still respect maturity and swap access level
		maturityForFP := de.brain.GetMaturityStage()
		if de.config.RequireSimulation || maturityForFP == StageInfant {
			decision.Action = ActionSimulate
			decision.Reason = "fast_path: simulation_required"
		} else if de.userFlags.SwapAccessLevel == 0 {
			decision.ShouldExecute = false
			decision.Action = ActionQueue
			decision.Reason = "fast_path: swap_access_disabled"
		} else if de.userFlags.SwapAccessLevel == 1 {
			decision.Action = ActionQueue
			decision.Reason = "fast_path: awaiting_user_approval"
		}

		// Update counters
		de.mu.Lock()
		de.decisionsToday++
		de.lastDecisionTime = time.Now()
		de.mu.Unlock()

		logger.Info("Fast-path trade decision made",
			logger.String("action", string(decision.Action)),
			logger.Bool("should_execute", decision.ShouldExecute),
			logger.Float64("confidence", decision.Confidence),
			logger.Int64("latency_ms", decision.DecisionLatencyMs),
		)

		return decision
	}

	// Step 8: ML brain evaluation (V1 + V2 in PARALLEL)
	mlScore := 0.5 // neutral default
	if de.config.MLEnabled {
		de.mu.RLock()
		mlClient := de.mlClient
		de.mu.RUnlock()

		// Shared ML data for both V1 and V2
		mlData := de.buildMLData(opp)

		var (
			v1Score float64
			v1Eval  *MLEvaluation
			v2Resp  *MLEvaluationV2
			v2Err   error
		)

		var mlWg sync.WaitGroup

		// Launch V1 evaluation in goroutine
		mlWg.Add(1)
		go func() {
			defer mlWg.Done()
			v1Score, v1Eval = de.calculateMLScore(ctx, opp)
		}()

		// Launch V2 evaluation in goroutine (if client is connected)
		v2Available := mlClient != nil && mlClient.IsConnected()
		if v2Available {
			mlWg.Add(1)
			go func() {
				defer mlWg.Done()
				v2Ctx, v2Cancel := context.WithTimeout(ctx, 3*time.Second)
				defer v2Cancel()
				v2Resp, v2Err = mlClient.EvaluateOpportunityV2(v2Ctx, mlData)
			}()
		}

		// Wait for both to complete (max ~3s instead of ~6s)
		mlWg.Wait()

		// Process V1 result (errors handled inside calculateMLScore via graceful degradation)
		mlScore = v1Score
		decision.MLScore = mlScore

		if v1Eval != nil {
			logger.Info("ML evaluation result",
				logger.String("chain", opp.Path.Chain),
				logger.Bool("should_execute", v1Eval.ShouldExecute),
				logger.String("confidence", v1Eval.Confidence.String()),
				logger.String("risk_score", v1Eval.RiskScore.String()),
				logger.String("phantom_score", v1Eval.PhantomScore.String()),
				logger.String("reason", v1Eval.Reason),
				logger.Int64("latency_ms", v1Eval.LatencyMs),
			)

			// ML veto: if ML says don't execute with high confidence, block the trade
			mlConfFloat, _ := v1Eval.Confidence.Float64()
			if !v1Eval.ShouldExecute && mlConfFloat > de.config.MLVetoThreshold {
				decision.ShouldExecute = false
				decision.Action = ActionSkip
				decision.Reason = fmt.Sprintf("ml_brain_vetoed: confidence=%.2f reason=%s", mlConfFloat, v1Eval.Reason)
				decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
				return decision
			}
		}

		// Process V2 result
		if v2Available {
			if v2Err != nil {
				logger.Debug("ML V2 evaluation failed, continuing with V1 only",
					logger.String("error", v2Err.Error()),
				)
			} else if v2Resp != nil {
				v2ConfFloat, _ := v2Resp.Confidence.Float64()
				logger.Info("ML V2 evaluation result",
					logger.String("chain", opp.Path.Chain),
					logger.Bool("should_execute", v2Resp.ShouldExecute),
					logger.String("confidence", v2Resp.Confidence.String()),
					logger.String("signal_quality", v2Resp.SignalQuality.String()),
					logger.String("pool_health", v2Resp.PoolHealthScore.String()),
					logger.String("bot_competition", v2Resp.BotCompetition.String()),
					logger.String("net_profit_usd", v2Resp.NetProfitUSD.String()),
					logger.String("reason", v2Resp.Reason),
					logger.Int64("latency_ms", v2Resp.LatencyMs),
					logger.Int("pipeline_passed", int(v2Resp.PipelineStepsPassed)),
					logger.Int("pipeline_total", int(v2Resp.PipelineStepsTotal)),
				)

				// V2 veto: if V2 says don't execute with high confidence, block the trade
				if !v2Resp.ShouldExecute && v2ConfFloat > de.config.MLVetoThreshold {
					decision.ShouldExecute = false
					decision.Action = ActionSkip
					decision.Reason = fmt.Sprintf("ml_v2_vetoed: confidence=%.2f reason=%s", v2ConfFloat, v2Resp.Reason)
					decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
					return decision
				}
			}
		}
	} else {
		decision.MLScore = mlScore
	}

	// Step 9: Combined confidence calculation
	baseConfidence := de.calculateCombinedConfidence(brainScore, riskScore, profitScore, historyScore)

	// Step 10: Calculate final confidence with ML weight
	// Base confidence takes the weight not assigned to ML
	mlW := de.config.MLWeight
	baseW := 1.0 - mlW
	if baseW < 0 {
		baseW = 0
	}
	finalConfidence := baseConfidence*baseW + mlScore*mlW
	decision.Confidence = finalConfidence

	if finalConfidence < de.config.MinConfidence {
		decision.ShouldExecute = false
		decision.Action = ActionSkip
		decision.Reason = fmt.Sprintf("final_confidence_too_low: %.2f < %.2f", finalConfidence, de.config.MinConfidence)
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
		return decision
	}

	// Step 11: Check opportunity freshness
	if time.Since(opp.DetectedAt) > de.config.OpportunityTTL {
		decision.ShouldExecute = false
		decision.Action = ActionSkip
		decision.Reason = "opportunity_expired"
		decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()
		return decision
	}

	// Step 12: Calculate execution parameters
	decision.AmountIn = de.calculateOptimalAmount(opp, finalConfidence)
	decision.MinAmountOut = opp.MinAmountOut
	decision.MaxSlippage = de.userFlags.MaxSlippagePct
	decision.GasBudget = opp.GasEstimate.Mul(decimal.NewFromFloat(1.2)) // 20% buffer
	decision.Deadline = time.Now().Add(30 * time.Second)

	// Step 13: Determine action based on maturity and flags
	if de.config.RequireSimulation || maturity == StageInfant {
		decision.ShouldExecute = true
		decision.Action = ActionSimulate
		decision.Reason = "simulation_required"
	} else if de.userFlags.SwapAccessLevel == 0 {
		decision.ShouldExecute = false
		decision.Action = ActionQueue
		decision.Reason = "swap_access_disabled"
	} else if de.userFlags.SwapAccessLevel == 1 {
		decision.ShouldExecute = true
		decision.Action = ActionQueue // Needs user approval
		decision.Reason = "awaiting_user_approval"
	} else {
		// SwapAccessLevel == 2 (auto)
		decision.ShouldExecute = true
		decision.Action = ActionExecute
		decision.Reason = "approved_for_execution"
	}

	decision.DecisionLatencyMs = time.Since(startTime).Milliseconds()

	// Update counters
	de.mu.Lock()
	de.decisionsToday++
	de.lastDecisionTime = time.Now()
	de.mu.Unlock()

	logger.Info("Trade decision made",
		logger.String("action", string(decision.Action)),
		logger.Bool("should_execute", decision.ShouldExecute),
		logger.Float64("confidence", decision.Confidence),
		logger.Float64("brain_score", decision.BrainScore),
		logger.Float64("risk_score", decision.RiskScore),
		logger.Float64("ml_score", decision.MLScore),
		logger.String("reason", decision.Reason),
		logger.Int64("latency_ms", decision.DecisionLatencyMs),
	)

	return decision
}

// RecordTradeOutcome records the outcome of a trade for learning
func (de *DecisionEngine) RecordTradeOutcome(decision *Decision, success bool, profitUSD decimal.Decimal) {
	de.mu.Lock()
	defer de.mu.Unlock()

	if success {
		de.profitableToday++
	} else {
		de.lossesToday = de.lossesToday.Add(profitUSD.Abs())
	}
}

// validateUserFlags checks if opportunity passes user-defined hard limits
// Always read fresh flags from brain instead of stale cached copy
func (de *DecisionEngine) validateUserFlags(opp *OpportunityContext) (bool, []string) {
	var violations []string

	// Read fresh flags from brain (brain.GetUserFlags uses its own lock)
	flags := de.brain.GetUserFlags()

	if flags == nil {
		return true, nil
	}

	// Check max trade amount
	if opp.AmountIn.GreaterThan(flags.MaxTradeUSD) {
		violations = append(violations, fmt.Sprintf("amount %s exceeds max %s", opp.AmountIn, flags.MaxTradeUSD))
	}

	// Check expected profit vs potential loss
	if opp.ExpectedProfit.IsNegative() {
		expectedLoss := opp.ExpectedProfit.Abs()
		if expectedLoss.GreaterThan(flags.MaxSingleLossUSD) {
			violations = append(violations, fmt.Sprintf("potential loss %s exceeds max %s", expectedLoss, flags.MaxSingleLossUSD))
		}
	}

	// Check slippage
	if opp.SlippageEstimate.GreaterThan(flags.MaxSlippagePct) {
		violations = append(violations, fmt.Sprintf("slippage %s%% exceeds max %s%%", opp.SlippageEstimate, flags.MaxSlippagePct))
	}

	// Check allowed chains
	if len(flags.AllowedChains) > 0 {
		chainAllowed := false
		for _, chain := range flags.AllowedChains {
			if chain == opp.Path.Chain {
				chainAllowed = true
				break
			}
		}
		if !chainAllowed {
			violations = append(violations, fmt.Sprintf("chain %s not in allowed list", opp.Path.Chain))
		}
	}

	// Check blocked tokens
	for _, token := range opp.Path.TokenPath {
		for _, blocked := range flags.BlockedTokens {
			if token == blocked {
				violations = append(violations, fmt.Sprintf("token %s is blocked", token))
			}
		}
	}

	// Check allowed DEXes
	if len(flags.AllowedDEXes) > 0 {
		for _, dex := range opp.Path.DEXes {
			dexAllowed := false
			for _, allowed := range flags.AllowedDEXes {
				if dex == allowed {
					dexAllowed = true
					break
				}
			}
			if !dexAllowed {
				violations = append(violations, fmt.Sprintf("DEX %s not in allowed list", dex))
			}
		}
	}

	// Check honeypot level
	if flags.HoneypotCheckLevel == 2 {
		// Strict mode - would need to check honeypot status here
		// This is handled by security module before reaching decision engine
	}

	return len(violations) == 0, violations
}

// calculateBrainScore calculates the brain's assessment of the opportunity
func (de *DecisionEngine) calculateBrainScore(opp *OpportunityContext) float64 {
	if opp.Path == nil {
		return 0
	}

	// Get node scores from brain
	totalConfidence := 0.0
	totalLifeForce := 0.0
	validNodes := 0

	for _, nodeID := range opp.Path.NodeIDs {
		node := de.brain.nodes.GetNode(nodeID)
		if node == nil {
			continue
		}

		node.mu.RLock()
		totalConfidence += node.Confidence
		totalLifeForce += node.LifeForce
		node.mu.RUnlock()
		validNodes++
	}

	if validNodes == 0 {
		return 0.5 // Neutral for unknown paths
	}

	avgConfidence := totalConfidence / float64(validNodes)
	avgLifeForce := totalLifeForce / float64(validNodes)

	// Get connection weight
	pathWeight := de.topology.GetPathWeight(opp.Path.NodeIDs)
	normalizedWeight := (pathWeight + 1) / 2 // -1..1 -> 0..1

	// Combined brain score
	sw := limits.Get().Brain.ScoreWeights
	return avgConfidence*sw.Confidence + avgLifeForce*sw.LifeForce + normalizedWeight*sw.PathWeight
}

// calculateRiskScore calculates risk assessment (0 = no risk, 1 = maximum risk)
func (de *DecisionEngine) calculateRiskScore(opp *OpportunityContext) float64 {
	risk := 0.0

	// Factor 1: Path length (more hops = more risk)
	hopRisk := float64(opp.Path.HopCount-1) * 0.1 // Each hop adds 10% risk
	if hopRisk > 0.4 {
		hopRisk = 0.4
	}
	risk += hopRisk

	// Factor 2: Slippage estimate
	slippageFloat, _ := opp.SlippageEstimate.Float64()
	slippageRisk := slippageFloat / 10.0 // 10% slippage = 100% this factor
	if slippageRisk > 0.3 {
		slippageRisk = 0.3
	}
	risk += slippageRisk

	// Factor 3: Gas vs profit ratio
	if !opp.ExpectedProfit.IsZero() {
		gasRatio, _ := opp.GasEstimate.Div(opp.ExpectedProfit).Float64()
		gasRisk := gasRatio * 0.2 // Gas > 50% of profit = 10% risk
		if gasRisk > 0.2 {
			gasRisk = 0.2
		}
		risk += gasRisk
	}

	// Factor 4: Historical fail rate
	if opp.RecentHistory != nil && opp.RecentHistory.ExecutionCount > 5 {
		failRateRisk := opp.RecentHistory.RecentFailRate * 0.3
		risk += failRateRisk
	}

	// Factor 5: Liquidity check
	for _, poolAddr := range opp.Path.PoolAddrs {
		if liq, ok := opp.PoolLiquidity[poolAddr]; ok {
			// Low liquidity increases risk
			if liq.LessThan(opp.AmountIn.Mul(decimal.NewFromInt(10))) {
				risk += 0.1 // Pool liquidity < 10x trade = risky
			}
		}
	}

	// Cap at 1.0
	if risk > 1.0 {
		risk = 1.0
	}

	return risk
}

// calculateProfitScore calculates expected profit score (0-1)
func (de *DecisionEngine) calculateProfitScore(opp *OpportunityContext) float64 {
	if opp.ExpectedProfit.IsNegative() || opp.ExpectedProfit.IsZero() {
		return 0
	}

	// Score based on profit relative to amount
	profitPct, _ := opp.ExpectedProfit.Div(opp.AmountIn).Float64()

	// 0.1% = 0.1 score, 1% = 0.5 score, 5% = 1.0 score
	score := profitPct * 20 // 5% * 20 = 1.0
	if score > 1.0 {
		score = 1.0
	}

	return score
}

// calculateHistoryScore calculates score based on historical performance
func (de *DecisionEngine) calculateHistoryScore(opp *OpportunityContext) float64 {
	if opp.RecentHistory == nil || opp.RecentHistory.ExecutionCount == 0 {
		return 0.5 // Neutral for new paths
	}

	h := opp.RecentHistory

	// Success rate component (60%)
	successRate := float64(h.SuccessCount) / float64(h.ExecutionCount)
	successScore := successRate * 0.6

	// Average profit component (20%)
	avgProfitFloat, _ := h.AvgProfitPct.Float64()
	profitScore := avgProfitFloat * 10 // 10% profit = max score
	if profitScore > 0.2 {
		profitScore = 0.2
	}
	if profitScore < 0 {
		profitScore = 0
	}

	// Latency component (10%) - faster is better
	latencyScore := 0.1
	if h.AvgLatencyMs > 1000 {
		latencyScore = 0.05 // Slow execution
	}
	if h.AvgLatencyMs > 5000 {
		latencyScore = 0 // Very slow
	}

	// Recency component (10%) - recent activity is better
	recencyScore := 0.1
	if time.Since(h.LastExecution) > 1*time.Hour {
		recencyScore = 0.05
	}
	if time.Since(h.LastExecution) > 24*time.Hour {
		recencyScore = 0
	}

	return successScore + profitScore + latencyScore + recencyScore
}

// calculateMLScore evaluates opportunity using the ML brain client.
// Returns a score in [0, 1]. If ML client is not connected or errors out, returns 0.5 (neutral).
// Thread-safe: reads mlClient under RLock.
func (de *DecisionEngine) calculateMLScore(ctx context.Context, opp *OpportunityContext) (float64, *MLEvaluation) {
	de.mu.RLock()
	client := de.mlClient
	de.mu.RUnlock()

	if client == nil || !client.IsConnected() {
		return 0.5, nil // neutral when ML not available
	}

	// Build ML data from opportunity context (shared with V2)
	mlData := de.buildMLData(opp)

	// 3s timeout for ML evaluation
	mlCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	eval, err := client.EvaluateOpportunity(mlCtx, mlData)
	if err != nil {
		logger.Warn("ML evaluation failed, using neutral score",
			logger.String("error", err.Error()),
			logger.String("chain", opp.Path.Chain),
		)
		return 0.5, nil // graceful degradation
	}

	// Convert ML confidence (decimal.Decimal) to float64 for scoring
	confidenceFloat, _ := eval.Confidence.Float64()

	// Clamp to [0, 1]
	if confidenceFloat < 0 {
		confidenceFloat = 0
	}
	if confidenceFloat > 1 {
		confidenceFloat = 1
	}

	// If ML says don't execute, invert the score (low = don't trade)
	if !eval.ShouldExecute {
		confidenceFloat = 1.0 - confidenceFloat
	}

	return confidenceFloat, eval
}

// calculateCombinedConfidence combines all scores into final confidence
func (de *DecisionEngine) calculateCombinedConfidence(brainScore, riskScore, profitScore, historyScore float64) float64 {
	// Weights
	brainWeight := 0.35
	riskWeight := 0.25 // Inverted: lower risk = higher confidence
	profitWeight := 0.25
	historyWeight := 0.15

	// Risk is inverted (lower is better)
	invertedRisk := 1.0 - riskScore

	return brainScore*brainWeight + invertedRisk*riskWeight + profitScore*profitWeight + historyScore*historyWeight
}

// calculateOptimalAmount calculates the optimal trade amount based on confidence
func (de *DecisionEngine) calculateOptimalAmount(opp *OpportunityContext, confidence float64) decimal.Decimal {
	// Start with requested amount
	amount := opp.AmountIn

	// Apply maturity limits
	maturity := de.brain.GetMaturityStage()
	maxByMaturity, _ := GetMaturityLimits(maturity)
	if amount.GreaterThan(maxByMaturity) {
		amount = maxByMaturity
	}

	// Apply user limit
	// Read fresh flags from brain
	maxByUser := de.brain.GetUserFlags().MaxTradeUSD
	if amount.GreaterThan(maxByUser) {
		amount = maxByUser
	}

	// Reduce amount for lower confidence
	// Below 0.7 confidence, reduce proportionally
	if confidence < 0.7 {
		multiplier := decimal.NewFromFloat(confidence / 0.7)
		amount = amount.Mul(multiplier)
	}

	// Ensure minimum viable amount
	minAmount := decimal.NewFromFloat(1.0) // $1 minimum
	if amount.LessThan(minAmount) {
		amount = minAmount
	}

	return amount
}

// GetDailyStats returns today's decision statistics
func (de *DecisionEngine) GetDailyStats() map[string]interface{} {
	de.mu.RLock()
	defer de.mu.RUnlock()

	successRate := float64(0)
	if de.decisionsToday > 0 {
		successRate = float64(de.profitableToday) / float64(de.decisionsToday)
	}

	return map[string]interface{}{
		"decisions_today":  de.decisionsToday,
		"profitable_today": de.profitableToday,
		"losses_today":     de.lossesToday.String(),
		"success_rate":     successRate,
		"last_decision":    de.lastDecisionTime,
		"daily_reset_time": de.dailyResetTime,
	}
}

// UpdateUserFlags updates the user flags
func (de *DecisionEngine) UpdateUserFlags(flags *UserFlags) {
	de.mu.Lock()
	defer de.mu.Unlock()
	de.userFlags = flags
}

// GetConfig returns current configuration
func (de *DecisionEngine) GetConfig() *DecisionConfig {
	de.mu.RLock()
	defer de.mu.RUnlock()
	return de.config
}

// UpdateConfig updates decision configuration
func (de *DecisionEngine) UpdateConfig(config *DecisionConfig) {
	de.mu.Lock()
	defer de.mu.Unlock()
	de.config = config
}

// buildMLData constructs OpportunityMLData from an OpportunityContext.
// Used by both V1 calculateMLScore and V2 ensemble evaluation.
func (de *DecisionEngine) buildMLData(opp *OpportunityContext) *OpportunityMLData {
	mlData := &OpportunityMLData{
		Key:   fmt.Sprintf("%s_%d", opp.Path.Chain, opp.DetectedAt.UnixMilli()),
		Chain: opp.Path.Chain,
	}

	if opp.Path != nil {
		mlData.Tokens = opp.Path.TokenPath
		mlData.DEXes = opp.Path.DEXes
		if opp.Path.HopCount <= 2 {
			mlData.Type = "direct"
		} else {
			mlData.Type = "triangular"
		}
	}

	// Use decimal for money values
	if !opp.ExpectedProfit.IsZero() && !opp.AmountIn.IsZero() {
		mlData.SpreadPct = opp.ExpectedProfit.Div(opp.AmountIn).Mul(decimal.NewFromInt(100))
	}
	mlData.EstimatedProfitUSD = opp.ExpectedProfit
	mlData.GasPriceGwei = opp.GasEstimate // approximate
	mlData.TimestampMs = opp.DetectedAt.UnixMilli()

	// Calculate total pool liquidity
	totalLiquidity := decimal.Zero
	for _, liq := range opp.PoolLiquidity {
		totalLiquidity = totalLiquidity.Add(liq)
	}
	mlData.LiquidityUSD = totalLiquidity

	if opp.RecentHistory != nil {
		mlData.DetectionCount = int32(opp.RecentHistory.ExecutionCount)
	}

	return mlData
}
