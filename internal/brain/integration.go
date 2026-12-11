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

// SecurityCheckerInterface allows brain to check tokens for honeypots
type SecurityCheckerInterface interface {
	CheckTokenSafety(ctx context.Context, chain, token string) (*SecurityCheckResult, error)
}

// SecurityCheckResult contains the security check result
type SecurityCheckResult struct {
	IsHoneypot  bool
	SafetyScore int // 0-100
	CanBuy      bool
	CanSell     bool
	BuyTax      float64
	SellTax     float64
	Reasons     []string
}

// SandboxInterface allows brain to run trade simulations
type SandboxInterface interface {
	SimulateTrade(ctx context.Context, chain string, path []string, amountIn string) (*SandboxResult, error)
}

// SandboxResult contains sandbox simulation result
type SandboxResult struct {
	WouldBeSuccess bool
	NetProfitUSD   string // decimal string
	Slippage       string // decimal string
	GasCostUSD     string // decimal string
	ErrorMessage   string
}

// BrainIntegration provides integration between Brain and other system components
// This is the main entry point for connecting Brain to detector, executor, scanner
type BrainIntegration struct {
	brain *Brain

	// External interfaces (set by App)
	onOpportunityDetected func(signal *ArbitrageSignal)
	onTradeDecision       func(signal *ArbitrageSignal, approve bool, reason string)

	// Analytics & Security (set by App)
	analytics       *ChainAnalytics
	securityChecker SecurityCheckerInterface
	sandbox         SandboxInterface

	// Metrics
	opportunitiesEvaluated int64
	tradesLearned          int64
	poolsRegistered        int64

	mu sync.RWMutex
}

// NewBrainIntegration creates a new brain integration layer
func NewBrainIntegration(brain *Brain) *BrainIntegration {
	return &BrainIntegration{
		brain: brain,
	}
}

// SetOpportunityCallback sets callback for when brain detects opportunity worth executing
func (bi *BrainIntegration) SetOpportunityCallback(cb func(signal *ArbitrageSignal)) {
	bi.mu.Lock()
	defer bi.mu.Unlock()
	bi.onOpportunityDetected = cb
}

// SetTradeDecisionCallback sets callback for trade decisions
func (bi *BrainIntegration) SetTradeDecisionCallback(cb func(signal *ArbitrageSignal, approve bool, reason string)) {
	bi.mu.Lock()
	defer bi.mu.Unlock()
	bi.onTradeDecision = cb
}

// SetChainAnalytics sets the chain analytics module
func (bi *BrainIntegration) SetChainAnalytics(analytics *ChainAnalytics) {
	bi.mu.Lock()
	defer bi.mu.Unlock()
	bi.analytics = analytics
}

// SetSecurityChecker sets the security checker for honeypot detection in brain pipeline
func (bi *BrainIntegration) SetSecurityChecker(checker SecurityCheckerInterface) {
	bi.mu.Lock()
	defer bi.mu.Unlock()
	bi.securityChecker = checker
}

// SetSandbox sets the sandbox for trade simulation in brain pipeline
func (bi *BrainIntegration) SetSandbox(sandbox SandboxInterface) {
	bi.mu.Lock()
	defer bi.mu.Unlock()
	bi.sandbox = sandbox
}

// GetChainAnalytics returns the chain analytics module
func (bi *BrainIntegration) GetChainAnalytics() *ChainAnalytics {
	bi.mu.RLock()
	defer bi.mu.RUnlock()
	return bi.analytics
}

// Pool Registration

// MinLiquidityForBrain - minimum liquidity to register pool in brain (in native units)
// This filters out low-liquidity pools to save memory while keeping important ones
// For TON: 1e10 = 10 TON (~$50), for EVM chains adjusted accordingly
var MinLiquidityForBrain = decimal.NewFromInt(1e10)

// MaxBrainNodes returns the maximum nodes in brain to prevent memory explosion.
var MaxBrainNodes = limits.Get().Brain.Core.MaxNodes

// RegisterPoolFromDiscovery registers a pool discovered by scanner
// Only registers high-liquidity pools to optimize memory usage
func (bi *BrainIntegration) RegisterPoolFromDiscovery(chain, address, dex, token0, token1 string, liquidity decimal.Decimal) error {
	bi.mu.Lock()
	bi.poolsRegistered++
	bi.mu.Unlock()

	// Skip low liquidity pools - brain only needs to know about significant pools
	if liquidity.LessThan(MinLiquidityForBrain) {
		return nil
	}

	// Check if brain already has max nodes
	stats := bi.brain.GetStats()
	if stats.TotalNodes >= MaxBrainNodes {
		return nil // Brain is full, skip
	}

	node, err := bi.brain.RegisterPool(chain, address, dex, token0, token1)
	if err != nil {
		// Pool might already exist, not an error
		return nil
	}

	// Only log periodically to reduce log spam
	if bi.poolsRegistered%100 == 0 {
		logger.Debug("Brain pool registration progress",
			logger.Int64("registered", bi.poolsRegistered),
			logger.Int("brain_nodes", stats.TotalNodes),
		)
	}

	_ = node // avoid unused variable
	return nil
}

// RegisterPoolBatch registers multiple pools at once
func (bi *BrainIntegration) RegisterPoolBatch(pools []PoolRegistration) int {
	registered := 0
	for _, p := range pools {
		if err := bi.RegisterPoolFromDiscovery(p.Chain, p.Address, p.DEX, p.Token0, p.Token1, p.Liquidity); err == nil {
			registered++
		}
	}
	return registered
}

// PoolRegistration represents a pool to register
type PoolRegistration struct {
	Chain     string
	Address   string
	DEX       string
	Token0    string
	Token1    string
	Liquidity decimal.Decimal
}

// Opportunity Evaluation

// EvaluateOpportunity evaluates an arbitrage opportunity using brain knowledge
// Returns whether to execute, confidence level, and reason
func (bi *BrainIntegration) EvaluateOpportunity(ctx context.Context, opp *OpportunityData) (*EvaluationResult, error) {
	bi.mu.Lock()
	bi.opportunitiesEvaluated++
	bi.mu.Unlock()

	// Phantom Check
	if bi.analytics != nil && bi.analytics.IsPhantom(opp.Key) {
		return &EvaluationResult{
			ShouldExecute:   false,
			BrainScore:      0,
			Confidence:      0.9,
			Reason:          "phantom opportunity detected (stale spread)",
			MaxAllowedTrade: decimal.Zero,
		}, nil
	}

	// Security Check
	if bi.securityChecker != nil && len(opp.Tokens) > 0 {
		for _, token := range opp.Tokens {
			secResult, err := bi.securityChecker.CheckTokenSafety(ctx, opp.Chain, token)
			if err != nil {
				logger.Warn("Security check failed for token",
					logger.String("chain", opp.Chain),
					logger.String("token", token),
					logger.Err(err),
				)
				continue // Don't block on security check failures
			}
			if secResult != nil && secResult.IsHoneypot {
				return &EvaluationResult{
					ShouldExecute:   false,
					BrainScore:      0,
					Confidence:      0.95,
					Reason:          fmt.Sprintf("honeypot detected: %s (%v)", token, secResult.Reasons),
					MaxAllowedTrade: decimal.Zero,
				}, nil
			}
			if secResult != nil && secResult.SafetyScore < 50 {
				return &EvaluationResult{
					ShouldExecute:   false,
					BrainScore:      0,
					Confidence:      0.8,
					Reason:          fmt.Sprintf("low safety score: %s (score=%d)", token, secResult.SafetyScore),
					MaxAllowedTrade: decimal.Zero,
				}, nil
			}
		}
	}

	// Record opportunity in analytics
	if bi.analytics != nil {
		spreadF, _ := opp.SpreadPct.Float64()
		profitF, _ := opp.EstimatedProfitUSD.Float64()
		liqF, _ := opp.LiquidityUSD.Float64()
		bi.analytics.RecordOpportunity(&OpportunityRecord{
			Key:          opp.Key,
			Chain:        opp.Chain,
			Type:         opp.Type,
			Tokens:       opp.Tokens,
			DEXes:        opp.DEXes,
			SpreadPct:    spreadF,
			ProfitUSD:    profitF,
			LiquidityUSD: liqF,
		})
	}

	// Find node IDs for the pools in this opportunity
	nodeIDs := make([]string, 0)
	for _, poolAddr := range opp.Pools {
		nodes := bi.brain.nodes.GetNodesByChain(opp.Chain)
		for _, node := range nodes {
			if node.Address == poolAddr {
				nodeIDs = append(nodeIDs, node.ID)
				break
			}
		}
	}

	// Get brain's evaluation
	signal := bi.brain.EvaluateOpportunity(nodeIDs, opp.ExpectedProfit)

	// Build evaluation result
	result := &EvaluationResult{
		ShouldExecute:   signal.ShouldExecute,
		BrainScore:      signal.BrainScore,
		Confidence:      signal.Confidence,
		Reason:          signal.Reason,
		MaxAllowedTrade: bi.brain.config.MaxTradeUSD,
	}

	// Check maturity restrictions
	maturityLimit, _ := GetMaturityLimits(bi.brain.maturityStage)
	if opp.AmountIn.GreaterThan(maturityLimit) {
		result.ShouldExecute = false
		result.Reason = fmt.Sprintf("amount exceeds maturity limit: %s > %s", opp.AmountIn.String(), maturityLimit.String())
	}

	// Notify callback if set
	bi.mu.RLock()
	cb := bi.onTradeDecision
	bi.mu.RUnlock()

	if cb != nil {
		go cb(signal, result.ShouldExecute, result.Reason)
	}

	logger.Debug("Opportunity evaluated",
		logger.String("chain", opp.Chain),
		logger.Bool("should_execute", result.ShouldExecute),
		logger.Float64("brain_score", result.BrainScore),
		logger.Float64("confidence", result.Confidence),
		logger.String("reason", result.Reason),
	)

	return result, nil
}

// OpportunityData represents an opportunity for evaluation
type OpportunityData struct {
	ID                 string
	Key                string
	Chain              string
	Type               string // "two_leg", "triangular"
	Pools              []string
	Tokens             []string
	DEXes              []string
	TokenPath          []string
	AmountIn           decimal.Decimal
	ExpectedProfit     decimal.Decimal
	SpreadPct          decimal.Decimal
	EstimatedProfitUSD decimal.Decimal
	LiquidityUSD       decimal.Decimal
	ExpectedSlippage   decimal.Decimal
	GasCost            decimal.Decimal
}

// EvaluationResult represents the brain's evaluation of an opportunity
type EvaluationResult struct {
	ShouldExecute   bool            `json:"should_execute"`
	BrainScore      float64         `json:"brain_score"`
	Confidence      float64         `json:"confidence"`
	Reason          string          `json:"reason"`
	MaxAllowedTrade decimal.Decimal `json:"max_allowed_trade"`
}

// Trade Learning

// LearnFromTradeExecution learns from a completed trade
func (bi *BrainIntegration) LearnFromTradeExecution(trade *TradeExecutionData) error {
	bi.mu.Lock()
	bi.tradesLearned++
	bi.mu.Unlock()

	// Find node IDs for the pools in this trade
	nodeIDs := make([]string, 0)
	for _, poolAddr := range trade.Pools {
		nodes := bi.brain.nodes.GetNodesByChain(trade.Chain)
		for _, node := range nodes {
			if node.Address == poolAddr {
				nodeIDs = append(nodeIDs, node.ID)
				break
			}
		}
	}

	// Find connection IDs
	connectionIDs := make([]string, 0)
	for i := 0; i < len(nodeIDs)-1; i++ {
		conn := bi.brain.connections.GetConnectionByPair(nodeIDs[i], nodeIDs[i+1])
		if conn != nil {
			connectionIDs = append(connectionIDs, conn.ID)
		}
	}

	// Create trade result for learning
	result := &TradeResult{
		PathID:        trade.PathID,
		NodeIDs:       nodeIDs,
		ConnectionIDs: connectionIDs,
		Success:       trade.Success,
		ProfitUSD:     trade.ActualProfit,
		ProfitPct:     trade.ProfitPct,
		LatencyMs:     trade.LatencyMs,
		GasCostUSD:    trade.GasCost,
		SlippagePct:   trade.ActualSlippage,
		FailReason:    trade.FailReason,
		Timestamp:     trade.Timestamp,
		IsSimulated:   trade.IsSimulated,
	}

	// Learn from the trade
	bi.brain.LearnFromTrade(result)

	// Record trade result in analytics
	if bi.analytics != nil {
		bi.analytics.RecordTradeResult(
			trade.Chain,
			trade.Success,
			trade.ActualProfitUSD,
			trade.ActualSlippage,
		)
	}

	logger.Info("Brain learned from trade",
		logger.Bool("success", trade.Success),
		logger.String("profit", trade.ActualProfit.String()),
		logger.Int("nodes_affected", len(nodeIDs)),
		logger.Int("connections_affected", len(connectionIDs)),
	)

	return nil
}

// TradeExecutionData represents data about an executed trade
type TradeExecutionData struct {
	ID              string
	PathID          string
	Chain           string
	Pools           []string
	DEXes           []string
	TokenPath       []string
	AmountIn        decimal.Decimal
	AmountOut       decimal.Decimal
	ExpectedProfit  decimal.Decimal
	ActualProfit    decimal.Decimal
	ActualProfitUSD decimal.Decimal
	ProfitPct       decimal.Decimal
	ActualSlippage  decimal.Decimal
	GasCost         decimal.Decimal
	Success         bool
	FailReason      string
	TxHash          string
	LatencyMs       int64
	IsSimulated     bool
	Timestamp       time.Time
}

// Opportunity Learning

// LearnFromOpportunity learns from a detected opportunity (without execution)
// This helps brain learn patterns from opportunities even when not trading
func (bi *BrainIntegration) LearnFromOpportunity(opp *OpportunityLearningData) {
	if bi.brain == nil {
		return
	}

	// Register/update nodes for pools in this opportunity
	for i, poolAddr := range opp.Pools {
		dex := ""
		if i < len(opp.DEXes) {
			dex = opp.DEXes[i]
		}

		// Try to find existing node or create new one
		node, err := bi.brain.RegisterPool(opp.Chain, poolAddr, dex, "", "")
		if err != nil || node == nil {
			continue
		}

		// Update node activity based on opportunity quality
		if opp.IsViable {
			// Log errors from activity updates instead of ignoring
			if err := bi.brain.nodes.UpdateNodeActivity(node.ID, 0.1); err != nil {
				logger.Debug("Failed to update node activity from opportunity",
					logger.String("node_id", node.ID),
					logger.Err(err),
				)
			}
		}
	}

	// Create connections between pools in the path
	nodeIDs := bi.getNodeIDsForPools(opp.Chain, opp.Pools)
	for i := 0; i < len(nodeIDs)-1; i++ {
		fromID := nodeIDs[i]
		toID := nodeIDs[i+1]

		if fromID == "" || toID == "" {
			continue
		}

		// Ensure connection exists
		// Log errors from connection creation instead of ignoring
		conn := bi.brain.connections.GetConnectionByPair(fromID, toID)
		if conn == nil {
			if _, err := bi.brain.connections.CreateConnection(fromID, toID, 0.5); err != nil {
				logger.Debug("Failed to create connection for opportunity path",
					logger.String("from", fromID),
					logger.String("to", toID),
					logger.Err(err),
				)
			}
		}
	}

	// Learn spread/profit patterns
	// Log errors from ApplyLTP instead of ignoring
	if opp.SpreadPct.GreaterThan(decimal.NewFromFloat(0.5)) && opp.IsViable {
		// High spread viable opportunity - strengthen connections (LTP - Long Term Potentiation)
		for i := 0; i < len(nodeIDs)-1; i++ {
			if nodeIDs[i] != "" && nodeIDs[i+1] != "" {
				conn := bi.brain.connections.GetConnectionByPair(nodeIDs[i], nodeIDs[i+1])
				if conn != nil {
					if err := bi.brain.connections.ApplyLTP(conn.ID, 0.05); err != nil {
						logger.Debug("Failed to apply LTP from opportunity",
							logger.String("connection_id", conn.ID),
							logger.Err(err),
						)
					}
				}
			}
		}
	}

	logger.Debug("Brain learned from opportunity",
		logger.String("chain", opp.Chain),
		logger.String("type", opp.Type),
		logger.String("spread", opp.SpreadPct.String()),
		logger.Bool("viable", opp.IsViable),
	)
}

// OpportunityLearningData represents an opportunity for brain learning
type OpportunityLearningData struct {
	ID             string
	Chain          string
	Type           string // "two_leg", "triangular"
	Pools          []string
	DEXes          []string
	TokenPath      []string
	SpreadPct      decimal.Decimal
	ExpectedProfit decimal.Decimal
	LiquidityUSD   decimal.Decimal
	IsViable       bool // Whether this was a viable opportunity
	WasExecuted    bool
	Timestamp      time.Time
}

// getNodeIDsForPools finds node IDs for pool addresses
func (bi *BrainIntegration) getNodeIDsForPools(chain string, pools []string) []string {
	nodeIDs := make([]string, len(pools))
	nodes := bi.brain.nodes.GetNodesByChain(chain)

	for i, poolAddr := range pools {
		for _, node := range nodes {
			if node.Address == poolAddr {
				nodeIDs[i] = node.ID
				break
			}
		}
	}
	return nodeIDs
}

// Price Learning

// LearnFromPriceUpdate learns from price changes to detect patterns
func (bi *BrainIntegration) LearnFromPriceUpdate(chain, dex, pair string, oldPrice, newPrice, changePercent decimal.Decimal) {
	if bi.brain == nil {
		return
	}

	// Only learn from significant price changes (> 0.5%)
	if changePercent.Abs().LessThan(decimal.NewFromFloat(0.5)) {
		return
	}

	// GetNode looks up by UUID, not by chain_dex_pair string.
	// Use RegisterPool which handles dedup via byAddress index.
	// RegisterPool returns existing node if already registered.
	node, err := bi.brain.RegisterPool(chain, pair, dex, "", "")
	if err != nil {
		// Pool already exists — look it up by scanning chain nodes
		chainNodes := bi.brain.nodes.GetNodesByChain(chain)
		for _, n := range chainNodes {
			if n.Address == pair && n.DEX == dex {
				node = n
				break
			}
		}
	}

	if node == nil {
		return
	}

	// Large price movement = increased activity (potential opportunity)
	activityBoost := changePercent.Abs().Div(decimal.NewFromInt(100)).InexactFloat64()
	if activityBoost > 0.1 {
		activityBoost = 0.1 // Cap at 0.1
	}

	// Log errors from node updates instead of ignoring
	if err := bi.brain.nodes.UpdateNodeActivity(node.ID, activityBoost); err != nil {
		logger.Debug("Failed to update node activity from price",
			logger.String("node_id", node.ID),
			logger.Err(err),
		)
	}

	// If price dropped significantly, might indicate volatility or manipulation
	if changePercent.LessThan(decimal.NewFromFloat(-5)) {
		// Large drop - reduce confidence
		if err := bi.brain.nodes.UpdateNodeConfidence(node.ID, -0.05); err != nil {
			logger.Debug("Failed to update node confidence from price drop",
				logger.String("node_id", node.ID),
				logger.Err(err),
			)
		}
	}
}

// Simulation Learning

// LearnFromSimulation learns from a simulated trade
func (bi *BrainIntegration) LearnFromSimulation(sim *SimulationData) {
	// Create simulation result
	simResult := &SimulationResult{
		PathID:            sim.PathID,
		ExpectedProfit:    sim.ExpectedProfit,
		EstimatedGas:      sim.EstimatedGas,
		EstimatedSlippage: sim.EstimatedSlippage,
		WouldBeSuccess:    sim.WouldBeSuccess,
		BlockNumber:       sim.BlockNumber,
		Timestamp:         sim.Timestamp,
	}

	bi.brain.LearnFromSimulation(simResult)
}

// SimulationData represents simulation data for learning
type SimulationData struct {
	PathID            string
	ExpectedProfit    decimal.Decimal
	EstimatedGas      decimal.Decimal
	EstimatedSlippage decimal.Decimal
	WouldBeSuccess    bool
	BlockNumber       uint64
	Timestamp         time.Time
}

// Honeypot Detection

// MarkTokenAsHoneypot marks a token as honeypot and kills related nodes
func (bi *BrainIntegration) MarkTokenAsHoneypot(tokenAddress string) int {
	killed := bi.brain.apoptosis.KillHoneypotNodes([]string{tokenAddress})

	if killed > 0 {
		logger.Warn("Honeypot token detected, nodes killed",
			logger.String("token", tokenAddress),
			logger.Int("nodes_killed", killed),
		)
	}

	return killed
}

// Statistics

// GetIntegrationStats returns integration statistics
func (bi *BrainIntegration) GetIntegrationStats() map[string]interface{} {
	bi.mu.RLock()
	defer bi.mu.RUnlock()

	return map[string]interface{}{
		"opportunities_evaluated": bi.opportunitiesEvaluated,
		"trades_learned":          bi.tradesLearned,
		"pools_registered":        bi.poolsRegistered,
		"brain_stats":             bi.brain.GetStats(),
	}
}

// GetBrain returns the underlying brain instance
func (bi *BrainIntegration) GetBrain() *Brain {
	return bi.brain
}

// Autonomous Trading

// CheckAutonomousTradeAllowed checks if brain can trade autonomously
func (bi *BrainIntegration) CheckAutonomousTradeAllowed(amountUSD decimal.Decimal) (bool, string) {
	flags := bi.brain.GetUserFlags()
	maturity := bi.brain.GetMaturityStage()

	// Check maturity stage
	if maturity == StageEmbryo {
		return false, "embryo stage: simulation only"
	}

	// Check swap access level
	if flags.SwapAccessLevel == 0 {
		return false, "autonomous trading disabled"
	}

	// Check amount against maturity limit
	maxTrade, _ := GetMaturityLimits(maturity)
	if amountUSD.GreaterThan(maxTrade) {
		return false, fmt.Sprintf("amount exceeds maturity limit: %s", maxTrade.String())
	}

	// Check user flags
	if amountUSD.GreaterThan(flags.MaxTradeUSD) {
		return false, fmt.Sprintf("amount exceeds user limit: %s", flags.MaxTradeUSD.String())
	}

	return true, "approved"
}

// RequestAutonomousTrade requests an autonomous trade (for SwapAccessLevel=2)
func (bi *BrainIntegration) RequestAutonomousTrade(opp *OpportunityData) (*EvaluationResult, error) {
	// First check if autonomous trading is allowed
	allowed, reason := bi.CheckAutonomousTradeAllowed(opp.AmountIn)
	if !allowed {
		return &EvaluationResult{
			ShouldExecute: false,
			Reason:        reason,
		}, nil
	}

	// Evaluate the opportunity
	return bi.EvaluateOpportunity(context.Background(), opp)
}
