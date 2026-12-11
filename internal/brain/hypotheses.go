package brain

import (
	"context"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// Safe string truncation to prevent panics on short strings
func truncStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

type HypothesisType string

const (
	HypothesisNewPath  HypothesisType = "new_path"
	HypothesisNewPair  HypothesisType = "new_pair"
	HypothesisNewDEX   HypothesisType = "new_dex"
	HypothesisNewToken HypothesisType = "new_token"

	HypothesisTimePattern   HypothesisType = "time_pattern"
	HypothesisVolumePattern HypothesisType = "volume_pattern"
	HypothesisPricePattern  HypothesisType = "price_pattern"
	HypothesisCorrelation   HypothesisType = "correlation"

	HypothesisOptimalAmount HypothesisType = "optimal_amount"
	HypothesisOptimalTiming HypothesisType = "optimal_timing"
	HypothesisOptimalGas    HypothesisType = "optimal_gas"

	HypothesisRiskFactor    HypothesisType = "risk_factor"
	HypothesisSlippageModel HypothesisType = "slippage_model"
)

type HypothesisStatus string

const (
	HypothesisPending   HypothesisStatus = "pending"
	HypothesisTesting   HypothesisStatus = "testing"
	HypothesisConfirmed HypothesisStatus = "confirmed"
	HypothesisRejected  HypothesisStatus = "rejected"
	HypothesisExpired   HypothesisStatus = "expired"
)

type Hypothesis struct {
	ID     string           `json:"id"`
	Type   HypothesisType   `json:"type"`
	Status HypothesisStatus `json:"status"`
	Chain  string           `json:"chain"`

	Title       string   `json:"title"`
	Description string   `json:"description"`
	Evidence    []string `json:"evidence"`
	Prediction  string   `json:"prediction"`

	RelatedNodes  []string `json:"related_nodes"`
	RelatedPaths  []string `json:"related_paths"`
	RelatedTokens []string `json:"related_tokens"`
	RelatedPools  []string `json:"related_pools"`

	Confidence float64 `json:"confidence"`
	Curiosity  float64 `json:"curiosity"`
	Importance float64 `json:"importance"`
	Novelty    float64 `json:"novelty"`

	ExpectedProfit decimal.Decimal `json:"expected_profit"`
	ExpectedRisk   float64         `json:"expected_risk"`

	TestConditions []TestCondition `json:"test_conditions"`
	TestResults    []TestResult    `json:"test_results"`
	TestCount      int             `json:"test_count"`
	SuccessCount   int             `json:"success_count"`

	CreatedAt   time.Time `json:"created_at"`
	TestedAt    time.Time `json:"tested_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	ConfirmedAt time.Time `json:"confirmed_at,omitempty"`

	Source   string   `json:"source"`
	ParentID string   `json:"parent_id"`
	ChildIDs []string `json:"child_ids"`

	mu sync.RWMutex
}

type TestCondition struct {
	Type      string          `json:"type"` // price_above, volume_above, time_window, etc.
	Parameter string          `json:"parameter"`
	Value     decimal.Decimal `json:"value"`
	Operator  string          `json:"operator"` // gt, lt, eq, gte, lte
}

type TestResult struct {
	Timestamp      time.Time       `json:"timestamp"`
	Success        bool            `json:"success"`
	ActualProfit   decimal.Decimal `json:"actual_profit"`
	ExpectedProfit decimal.Decimal `json:"expected_profit"`
	Notes          string          `json:"notes"`
	Simulated      bool            `json:"simulated"`
}

type HypothesesConfig struct {
	MaxActiveHypotheses   int           `json:"max_active_hypotheses"`
	HypothesisTTL         time.Duration `json:"hypothesis_ttl"`
	MinConfidenceToTest   float64       `json:"min_confidence_to_test"`
	MinTestsToConfirm     int           `json:"min_tests_to_confirm"`
	ConfirmationThreshold float64       `json:"confirmation_threshold"`
	CuriosityDecay        float64       `json:"curiosity_decay"`
	ExplorationRate       float64       `json:"exploration_rate"`
	GenerationInterval    time.Duration `json:"generation_interval"`
	CleanupInterval       time.Duration `json:"cleanup_interval"`
}

func DefaultHypothesesConfig() *HypothesesConfig {
	return &HypothesesConfig{
		MaxActiveHypotheses:   100,
		HypothesisTTL:         24 * time.Hour,
		MinConfidenceToTest:   0.3,
		MinTestsToConfirm:     5,
		ConfirmationThreshold: 0.7,
		CuriosityDecay:        0.05,
		ExplorationRate:       0.2,
		GenerationInterval:    5 * time.Minute,
		CleanupInterval:       1 * time.Hour,
	}
}

type HypothesesEngine struct {
	brain      *Brain
	topology   *TopologyManager
	prediction *PredictionEngine
	sharding   *ShardManager
	config     *HypothesesConfig

	hypotheses map[string]*Hypothesis
	byType     map[HypothesisType]map[string]*Hypothesis
	byChain    map[string]map[string]*Hypothesis
	byStatus   map[HypothesisStatus]map[string]*Hypothesis

	testQueue   []*Hypothesis
	testQueueMu sync.Mutex

	globalCuriosity float64
	exploredAreas   map[string]time.Time

	totalGenerated       int
	totalConfirmed       int
	totalRejected        int
	profitFromHypotheses decimal.Decimal

	mu sync.RWMutex
}

func NewHypothesesEngine(
	brain *Brain,
	topology *TopologyManager,
	prediction *PredictionEngine,
	sharding *ShardManager,
	config *HypothesesConfig,
) *HypothesesEngine {
	if config == nil {
		config = DefaultHypothesesConfig()
	}

	return &HypothesesEngine{
		brain:                brain,
		topology:             topology,
		prediction:           prediction,
		sharding:             sharding,
		config:               config,
		hypotheses:           make(map[string]*Hypothesis),
		byType:               make(map[HypothesisType]map[string]*Hypothesis),
		byChain:              make(map[string]map[string]*Hypothesis),
		byStatus:             make(map[HypothesisStatus]map[string]*Hypothesis),
		testQueue:            make([]*Hypothesis, 0),
		globalCuriosity:      1.0,
		exploredAreas:        make(map[string]time.Time),
		profitFromHypotheses: decimal.Zero,
	}
}

func (he *HypothesesEngine) GenerateHypotheses(ctx context.Context) []*Hypothesis {
	he.mu.Lock()
	if len(he.hypotheses) >= he.config.MaxActiveHypotheses {
		he.mu.Unlock()
		return nil
	}
	he.mu.Unlock()

	var generated []*Hypothesis

	pathHypotheses := he.generatePathHypotheses(ctx)
	generated = append(generated, pathHypotheses...)

	patternHypotheses := he.generatePatternHypotheses(ctx)
	generated = append(generated, patternHypotheses...)

	optimizationHypotheses := he.generateOptimizationHypotheses(ctx)
	generated = append(generated, optimizationHypotheses...)

	correlationHypotheses := he.generateCorrelationHypotheses(ctx)
	generated = append(generated, correlationHypotheses...)

	for _, h := range generated {
		he.RegisterHypothesis(h)
	}

	return generated
}

func (he *HypothesesEngine) generatePathHypotheses(ctx context.Context) []*Hypothesis {
	var hypotheses []*Hypothesis

	if he.topology == nil {
		return hypotheses
	}

	var activeChains []string
	if he.sharding != nil {
		for _, shard := range he.sharding.GetActiveShards() {
			activeChains = append(activeChains, string(shard.Chain))
		}
	}

	for _, chain := range activeChains {
		chainNodes := he.brain.nodes.GetNodesByChain(chain)
		tokenActivity := make(map[string]float64)

		for _, node := range chainNodes {
			if node.Type == NodeTypePool {
				node.mu.RLock()
				activity := node.Activity * node.Confidence
				if node.Token0 != "" {
					tokenActivity[node.Token0] += activity
				}
				if node.Token1 != "" {
					tokenActivity[node.Token1] += activity
				}
				node.mu.RUnlock()
			}
		}

		type tokenScore struct {
			token string
			score float64
		}
		var sortedTokens []tokenScore
		for t, s := range tokenActivity {
			sortedTokens = append(sortedTokens, tokenScore{t, s})
		}
		sort.Slice(sortedTokens, func(i, j int) bool {
			return sortedTokens[i].score > sortedTokens[j].score
		})

		topN := 10
		if len(sortedTokens) < topN {
			topN = len(sortedTokens)
		}

		for i := 0; i < topN; i++ {
			for j := i + 1; j < topN; j++ {
				tokenA := sortedTokens[i].token
				tokenB := sortedTokens[j].token

				areaKey := fmt.Sprintf("%s:%s-%s", chain, tokenA, tokenB)
				he.mu.RLock()
				lastExplored, exists := he.exploredAreas[areaKey]
				he.mu.RUnlock()

				if exists && time.Since(lastExplored) < 1*time.Hour {
					continue
				}

				paths := he.topology.FindAllPaths(chain, tokenA, tokenB, 4)

				if len(paths) < 2 {
					h := &Hypothesis{
						ID:             uuid.New().String(),
						Type:           HypothesisNewPath,
						Status:         HypothesisPending,
						Chain:          chain,
						Title:          fmt.Sprintf("Explore paths %s → %s", truncStr(tokenA, 8), truncStr(tokenB, 8)),
						Description:    fmt.Sprintf("There may be unused paths between the tokens. Current path count: %d", len(paths)),
						Evidence:       []string{"Few known paths", "High activity of both tokens"},
						Prediction:     "New arbitrage opportunities will be found",
						RelatedTokens:  []string{tokenA, tokenB},
						Confidence:     0.4,
						Curiosity:      0.8,
						Importance:     0.6,
						Novelty:        0.7,
						ExpectedProfit: decimal.NewFromInt(10),
						ExpectedRisk:   0.3,
						CreatedAt:      time.Now(),
						ExpiresAt:      time.Now().Add(he.config.HypothesisTTL),
						Source:         "path_exploration",
					}
					hypotheses = append(hypotheses, h)
				}

				he.mu.Lock()
				he.exploredAreas[areaKey] = time.Now()
				he.mu.Unlock()
			}
		}
	}

	return hypotheses
}

func (he *HypothesesEngine) generatePatternHypotheses(ctx context.Context) []*Hypothesis {
	var hypotheses []*Hypothesis

	if he.prediction == nil {
		return hypotheses
	}

	patterns := he.prediction.GetActivePatterns()

	for _, pattern := range patterns {
		patternChains := ""
		if len(pattern.Chains) > 0 {
			patternChains = pattern.Chains[0]
		}
		patternKey := fmt.Sprintf("pattern:%s:%s", pattern.Type, patternChains)
		he.mu.RLock()
		_, exists := he.exploredAreas[patternKey]
		he.mu.RUnlock()

		if exists {
			continue
		}

		var hypType HypothesisType
		switch pattern.Type {
		case PatternSpreadSpike:
			hypType = HypothesisPricePattern
		case PatternVolumeAnomaly:
			hypType = HypothesisVolumePattern
		case PatternGasDropp:
			hypType = HypothesisOptimalGas
		default:
			hypType = HypothesisTimePattern
		}

		patternChain := ""
		if len(pattern.Chains) > 0 {
			patternChain = pattern.Chains[0]
		}

		h := &Hypothesis{
			ID:             uuid.New().String(),
			Type:           hypType,
			Status:         HypothesisPending,
			Chain:          patternChain,
			Title:          fmt.Sprintf("Pattern %s", pattern.Type),
			Description:    fmt.Sprintf("Detected a %s pattern with success rate %.2f", pattern.Type, pattern.SuccessRate),
			Evidence:       []string{fmt.Sprintf("Pattern success rate: %.2f", pattern.SuccessRate)},
			Prediction:     "The pattern will repeat soon",
			RelatedTokens:  pattern.TokenPairs,
			Confidence:     pattern.Confidence,
			Curiosity:      0.6,
			Importance:     pattern.SuccessRate,
			Novelty:        0.5,
			ExpectedProfit: decimal.NewFromFloat(pattern.AvgProfitPct),
			ExpectedRisk:   1 - pattern.Confidence,
			TestConditions: []TestCondition{
				{
					Type:      "pattern_repeats",
					Parameter: string(pattern.Type),
					Operator:  "eq",
				},
			},
			CreatedAt: time.Now(),
			ExpiresAt: time.Now().Add(he.config.HypothesisTTL),
			Source:    "pattern_detection",
		}

		hypotheses = append(hypotheses, h)

		he.mu.Lock()
		he.exploredAreas[patternKey] = time.Now()
		he.mu.Unlock()
	}

	return hypotheses
}

func (he *HypothesesEngine) generateOptimizationHypotheses(ctx context.Context) []*Hypothesis {
	var hypotheses []*Hypothesis

	if he.brain == nil || he.brain.nodes == nil {
		return hypotheses
	}

	allNodes := he.brain.nodes.GetAllNodes()

	for _, node := range allNodes {
		if node.Type != NodeTypePool {
			continue
		}

		node.mu.RLock()
		activity := node.Activity
		trades := node.TradeCount
		successRate := float64(0)
		if trades > 0 {
			successRate = float64(node.SuccessCount) / float64(trades)
		}
		avgProfitPct := node.AvgProfitPct
		node.mu.RUnlock()

		if activity > 0.3 && trades > 5 && successRate > 0.3 && successRate < 0.7 {
			h := &Hypothesis{
				ID:          uuid.New().String(),
				Type:        HypothesisOptimalAmount,
				Status:      HypothesisPending,
				Chain:       node.Chain,
				Title:       fmt.Sprintf("Size optimization for pool %s", truncStr(node.Address, 10)),
				Description: fmt.Sprintf("The pool has %d trades with success rate %.1f%%. The trade size may not be optimal.", trades, successRate*100),
				Evidence: []string{
					fmt.Sprintf("Current success rate: %.1f%%", successRate*100),
					fmt.Sprintf("Average profit: %s%%", avgProfitPct.String()),
				},
				Prediction:   "Changing the trade size will improve results",
				RelatedPools: []string{node.Address},
				RelatedNodes: []string{node.ID},
				Confidence:   0.5,
				Curiosity:    0.7,
				Importance:   0.6,
				Novelty:      0.4,
				ExpectedRisk: 0.2,
				CreatedAt:    time.Now(),
				ExpiresAt:    time.Now().Add(he.config.HypothesisTTL),
				Source:       "trade_analysis",
			}
			hypotheses = append(hypotheses, h)
		}
	}

	return hypotheses
}

func (he *HypothesesEngine) generateCorrelationHypotheses(ctx context.Context) []*Hypothesis {
	var hypotheses []*Hypothesis

	if he.prediction == nil {
		return hypotheses
	}

	// Iterate priceHistory under lock and make deep copy of data
	// Previous code released lock then iterated the map reference — data race.
	type tokenPrices struct {
		token  string
		prices []float64
		times  []time.Time
	}

	var tokenData []tokenPrices
	he.prediction.mu.RLock()
	for key, history := range he.prediction.priceHistory {
		if len(history.Prices) < 10 {
			continue
		}

		prices := make([]float64, len(history.Prices))
		times := make([]time.Time, len(history.Prices))
		for i, pp := range history.Prices {
			priceFloat, _ := pp.Price.Float64()
			prices[i] = priceFloat
			times[i] = pp.Timestamp
		}

		tokenData = append(tokenData, tokenPrices{
			token:  key,
			prices: prices,
			times:  times,
		})
	}
	he.prediction.mu.RUnlock()

	for i := 0; i < len(tokenData); i++ {
		for j := i + 1; j < len(tokenData); j++ {
			correlation := he.calculateCorrelation(tokenData[i].prices, tokenData[j].prices)

			if math.Abs(correlation) > 0.8 {
				corrType := "positive"
				if correlation < 0 {
					corrType = "negative"
				}

				h := &Hypothesis{
					ID:          uuid.New().String(),
					Type:        HypothesisCorrelation,
					Status:      HypothesisPending,
					Title:       fmt.Sprintf("Correlation between %s and %s", truncStr(tokenData[i].token, 8), truncStr(tokenData[j].token, 8)),
					Description: fmt.Sprintf("Detected a %s correlation %.2f between tokens", corrType, correlation),
					Evidence: []string{
						fmt.Sprintf("Correlation coefficient: %.3f", correlation),
						fmt.Sprintf("Based on %d data points", min(len(tokenData[i].prices), len(tokenData[j].prices))),
					},
					Prediction:    "Token price movements will be correlated",
					RelatedTokens: []string{tokenData[i].token, tokenData[j].token},
					Confidence:    math.Abs(correlation),
					Curiosity:     0.8,
					Importance:    0.7,
					Novelty:       0.6,
					ExpectedRisk:  0.3,
					CreatedAt:     time.Now(),
					ExpiresAt:     time.Now().Add(he.config.HypothesisTTL),
					Source:        "correlation_analysis",
				}
				hypotheses = append(hypotheses, h)
			}
		}
	}

	return hypotheses
}

func (he *HypothesesEngine) calculateCorrelation(x, y []float64) float64 {
	n := min(len(x), len(y))
	if n < 2 {
		return 0
	}

	x = x[len(x)-n:]
	y = y[len(y)-n:]

	var sumX, sumY, sumXY, sumX2, sumY2 float64

	for i := 0; i < n; i++ {
		sumX += x[i]
		sumY += y[i]
		sumXY += x[i] * y[i]
		sumX2 += x[i] * x[i]
		sumY2 += y[i] * y[i]
	}

	nf := float64(n)
	numerator := nf*sumXY - sumX*sumY
	denominator := math.Sqrt((nf*sumX2 - sumX*sumX) * (nf*sumY2 - sumY*sumY))

	if denominator == 0 {
		return 0
	}

	return numerator / denominator
}

func (he *HypothesesEngine) RegisterHypothesis(h *Hypothesis) error {
	if h == nil {
		return fmt.Errorf("hypothesis cannot be nil")
	}
	if h.ID == "" {
		h.ID = uuid.New().String()
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = time.Now()
	}
	if h.ExpiresAt.IsZero() {
		h.ExpiresAt = time.Now().Add(he.config.HypothesisTTL)
	}
	if h.Status == "" {
		h.Status = HypothesisPending
	}

	he.mu.Lock()
	defer he.mu.Unlock()

	if len(he.hypotheses) >= he.config.MaxActiveHypotheses {
		return fmt.Errorf("max hypotheses limit reached (%d)", he.config.MaxActiveHypotheses)
	}

	he.hypotheses[h.ID] = h
	he.totalGenerated++

	if he.byType[h.Type] == nil {
		he.byType[h.Type] = make(map[string]*Hypothesis)
	}
	he.byType[h.Type][h.ID] = h

	if h.Chain != "" {
		if he.byChain[h.Chain] == nil {
			he.byChain[h.Chain] = make(map[string]*Hypothesis)
		}
		he.byChain[h.Chain][h.ID] = h
	}

	if he.byStatus[h.Status] == nil {
		he.byStatus[h.Status] = make(map[string]*Hypothesis)
	}
	he.byStatus[h.Status][h.ID] = h

	return nil
}

func (he *HypothesesEngine) GetHypothesis(id string) *Hypothesis {
	he.mu.RLock()
	defer he.mu.RUnlock()
	return he.hypotheses[id]
}

func (he *HypothesesEngine) GetHypothesesByType(hypType HypothesisType) []*Hypothesis {
	he.mu.RLock()
	defer he.mu.RUnlock()

	typeMap := he.byType[hypType]
	if typeMap == nil {
		return nil
	}

	result := make([]*Hypothesis, 0, len(typeMap))
	for _, h := range typeMap {
		result = append(result, h)
	}
	return result
}

func (he *HypothesesEngine) GetHypothesesByStatus(status HypothesisStatus) []*Hypothesis {
	he.mu.RLock()
	defer he.mu.RUnlock()

	statusMap := he.byStatus[status]
	if statusMap == nil {
		return nil
	}

	result := make([]*Hypothesis, 0, len(statusMap))
	for _, h := range statusMap {
		result = append(result, h)
	}
	return result
}

func (he *HypothesesEngine) GetTopHypotheses(n int) []*Hypothesis {
	he.mu.RLock()
	defer he.mu.RUnlock()

	pending := make([]*Hypothesis, 0)
	for _, h := range he.hypotheses {
		if h.Status == HypothesisPending {
			pending = append(pending, h)
		}
	}

	sort.Slice(pending, func(i, j int) bool {
		scoreI := pending[i].Curiosity * pending[i].Importance
		scoreJ := pending[j].Curiosity * pending[j].Importance
		return scoreI > scoreJ
	})

	if n > len(pending) {
		n = len(pending)
	}

	return pending[:n]
}

func (he *HypothesesEngine) TestHypothesis(h *Hypothesis, result *TestResult) error {
	if h == nil {
		return fmt.Errorf("hypothesis cannot be nil")
	}

	// First update hypothesis fields under h.mu only
	h.mu.Lock()
	h.TestResults = append(h.TestResults, *result)
	h.TestCount++
	if result.Success {
		h.SuccessCount++
	}
	h.TestedAt = time.Now()

	// Update confidence based on results
	if h.TestCount > 0 {
		h.Confidence = float64(h.SuccessCount) / float64(h.TestCount)
	}

	// Decrease curiosity after test
	h.Curiosity *= (1 - he.config.CuriosityDecay)

	// Collect data needed for status update while holding h.mu
	testCount := h.TestCount
	successCount := h.SuccessCount
	oldStatus := h.Status
	hID := h.ID
	hType := h.Type
	hChain := h.Chain
	h.mu.Unlock()

	// Now determine new status without holding h.mu
	newStatus := oldStatus
	if testCount >= he.config.MinTestsToConfirm {
		successRate := float64(successCount) / float64(testCount)
		if successRate >= he.config.ConfirmationThreshold {
			newStatus = HypothesisConfirmed
		} else if successRate < 0.3 {
			newStatus = HypothesisRejected
		}
	}

	// Update status if changed -- acquire he.mu first, then h.mu (correct order)
	if oldStatus != newStatus {
		he.mu.Lock()
		h.mu.Lock()
		h.Status = newStatus
		if newStatus == HypothesisConfirmed {
			h.ConfirmedAt = time.Now()
			he.totalConfirmed++
		} else if newStatus == HypothesisRejected {
			he.totalRejected++
		}
		h.mu.Unlock()

		// Update status index
		delete(he.byStatus[oldStatus], hID)
		if he.byStatus[newStatus] == nil {
			he.byStatus[newStatus] = make(map[string]*Hypothesis)
		}
		he.byStatus[newStatus][hID] = h
		he.mu.Unlock()

		_ = hType  // suppress unused
		_ = hChain // suppress unused
	}

	return nil
}

func (he *HypothesesEngine) QueueForTesting(h *Hypothesis) {
	if h.Confidence < he.config.MinConfidenceToTest {
		return
	}

	he.testQueueMu.Lock()
	defer he.testQueueMu.Unlock()

	for _, queued := range he.testQueue {
		if queued.ID == h.ID {
			return
		}
	}

	h.mu.Lock()
	h.Status = HypothesisTesting
	h.mu.Unlock()

	he.testQueue = append(he.testQueue, h)

	sort.Slice(he.testQueue, func(i, j int) bool {
		return he.testQueue[i].Importance > he.testQueue[j].Importance
	})
}

func (he *HypothesesEngine) GetNextToTest() *Hypothesis {
	he.testQueueMu.Lock()
	defer he.testQueueMu.Unlock()

	if len(he.testQueue) == 0 {
		return nil
	}

	h := he.testQueue[0]
	he.testQueue = he.testQueue[1:]

	return h
}

func (he *HypothesesEngine) Cleanup() int {
	he.mu.Lock()
	defer he.mu.Unlock()

	now := time.Now()
	removed := 0

	for id, h := range he.hypotheses {
		// Lock ordering: he.mu (held) -> h.mu
		h.mu.Lock()
		expired := h.ExpiresAt.Before(now) && h.Status == HypothesisPending
		if expired {
			h.Status = HypothesisExpired
		}
		hType := h.Type
		hChain := h.Chain
		h.mu.Unlock()

		if expired {
			// Remove from indexes
			delete(he.hypotheses, id)
			delete(he.byType[hType], id)
			if hChain != "" {
				delete(he.byChain[hChain], id)
			}
			delete(he.byStatus[HypothesisPending], id)

			removed++
		}
	}

	// Decrease global curiosity over time
	he.globalCuriosity *= 0.99

	// Clean old explored areas to prevent unbounded growth
	for area, lastTime := range he.exploredAreas {
		if time.Since(lastTime) > 24*time.Hour {
			delete(he.exploredAreas, area)
		}
	}

	return removed
}

func (he *HypothesesEngine) ApplyCuriosityDecay() {
	he.mu.Lock()
	defer he.mu.Unlock()

	for _, h := range he.hypotheses {
		h.mu.Lock()
		h.Curiosity *= (1 - he.config.CuriosityDecay)
		if h.Curiosity < 0.1 {
			h.Curiosity = 0.1 // Minimum threshold
		}
		h.mu.Unlock()
	}
}

func (he *HypothesesEngine) RecordProfitFromHypothesis(hypothesisID string, profit decimal.Decimal) {
	he.mu.Lock()
	defer he.mu.Unlock()

	he.profitFromHypotheses = he.profitFromHypotheses.Add(profit)

	if profit.IsPositive() {
		he.globalCuriosity = math.Min(he.globalCuriosity*1.1, 1.0)
	}
}

func (he *HypothesesEngine) GetStats() map[string]interface{} {
	he.mu.RLock()
	defer he.mu.RUnlock()

	byTypeCount := make(map[string]int)
	for t, m := range he.byType {
		byTypeCount[string(t)] = len(m)
	}

	byStatusCount := make(map[string]int)
	for s, m := range he.byStatus {
		byStatusCount[string(s)] = len(m)
	}

	he.testQueueMu.Lock()
	queueLen := len(he.testQueue)
	he.testQueueMu.Unlock()

	confirmationRate := float64(0)
	if he.totalGenerated > 0 {
		confirmationRate = float64(he.totalConfirmed) / float64(he.totalGenerated)
	}

	return map[string]interface{}{
		"total_hypotheses":       len(he.hypotheses),
		"total_generated":        he.totalGenerated,
		"total_confirmed":        he.totalConfirmed,
		"total_rejected":         he.totalRejected,
		"confirmation_rate":      confirmationRate,
		"global_curiosity":       he.globalCuriosity,
		"test_queue_length":      queueLen,
		"explored_areas":         len(he.exploredAreas),
		"profit_from_hypotheses": he.profitFromHypotheses.String(),
		"by_type":                byTypeCount,
		"by_status":              byStatusCount,
	}
}

func (he *HypothesesEngine) ShouldExplore() bool {
	he.mu.RLock()
	defer he.mu.RUnlock()

	explorationProbability := he.config.ExplorationRate * he.globalCuriosity

	pendingCount := len(he.byStatus[HypothesisPending])
	if pendingCount < 10 {
		return true
	}

	return explorationProbability > 0.5
}

func (he *HypothesesEngine) GetConfirmedHypotheses() []*Hypothesis {
	return he.GetHypothesesByStatus(HypothesisConfirmed)
}
