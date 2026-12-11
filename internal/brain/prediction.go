package brain

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// PredictionEngine handles outcome prediction and pattern recognition
// Uses historical data, brain knowledge, and statistical analysis
type PredictionEngine struct {
	brain    *Brain
	topology *TopologyManager

	// Historical data for predictions
	priceHistory  map[string]*PriceHistory  // token -> history
	spreadHistory map[string]*SpreadHistory // path_key -> history
	volumeHistory map[string]*VolumeHistory // pool -> history
	gasHistory    map[string]*GasHistory    // chain -> history

	// Pattern recognition
	patterns       map[string]*Pattern // pattern_id -> pattern
	activePatterns []string            // Currently active pattern IDs

	// Prediction cache
	predictionCache map[string]*CachedPrediction
	cacheTTL        time.Duration

	// Configuration
	config *PredictionConfig

	// Statistics
	totalPredictions    int64
	accuratePredictions int64
	lastAccuracyUpdate  time.Time

	mu sync.RWMutex
}

// PredictionConfig holds prediction engine configuration
type PredictionConfig struct {
	// History settings
	PriceHistoryWindow  time.Duration `json:"price_history_window"`  // How long to keep price history
	SpreadHistoryWindow time.Duration `json:"spread_history_window"` // How long to keep spread history
	MinDataPoints       int           `json:"min_data_points"`       // Minimum data points for prediction

	// Prediction settings
	ConfidenceThreshold float64       `json:"confidence_threshold"` // Minimum confidence to return prediction
	PredictionCacheTTL  time.Duration `json:"prediction_cache_ttl"` // How long to cache predictions

	// Pattern settings
	PatternMinOccurrences int     `json:"pattern_min_occurrences"` // Minimum times to see pattern
	PatternDecayRate      float64 `json:"pattern_decay_rate"`      // How fast patterns decay
}

// DefaultPredictionConfig returns default configuration
func DefaultPredictionConfig() *PredictionConfig {
	return &PredictionConfig{
		PriceHistoryWindow:    1 * time.Hour,
		SpreadHistoryWindow:   30 * time.Minute,
		MinDataPoints:         10,
		ConfidenceThreshold:   0.3,
		PredictionCacheTTL:    5 * time.Second,
		PatternMinOccurrences: 5,
		PatternDecayRate:      0.1,
	}
}

// PriceHistory stores price history for a token
type PriceHistory struct {
	Token      string       `json:"token"`
	Chain      string       `json:"chain"`
	Prices     []PricePoint `json:"prices"`
	LastUpdate time.Time    `json:"last_update"`
}

// PricePoint represents a single price observation
type PricePoint struct {
	Price     decimal.Decimal `json:"price"`
	Volume    decimal.Decimal `json:"volume"`
	Timestamp time.Time       `json:"timestamp"`
}

// SpreadHistory stores spread history for a path
type SpreadHistory struct {
	PathKey    string           `json:"path_key"`
	Spreads    []SpreadPoint    `json:"spreads"`
	Executions []ExecutionPoint `json:"executions"`
	LastUpdate time.Time        `json:"last_update"`
}

// SpreadPoint represents a spread observation
type SpreadPoint struct {
	Spread     decimal.Decimal `json:"spread"`
	Profitable bool            `json:"profitable"` // After fees
	GasCost    decimal.Decimal `json:"gas_cost"`
	Timestamp  time.Time       `json:"timestamp"`
}

// ExecutionPoint represents an execution outcome
type ExecutionPoint struct {
	ExpectedProfit decimal.Decimal `json:"expected_profit"`
	ActualProfit   decimal.Decimal `json:"actual_profit"`
	Slippage       decimal.Decimal `json:"slippage"`
	Success        bool            `json:"success"`
	LatencyMs      int64           `json:"latency_ms"`
	Timestamp      time.Time       `json:"timestamp"`
}

// VolumeHistory stores volume history for a pool
type VolumeHistory struct {
	PoolAddress string        `json:"pool_address"`
	Chain       string        `json:"chain"`
	Volumes     []VolumePoint `json:"volumes"`
	LastUpdate  time.Time     `json:"last_update"`
}

// VolumePoint represents a volume observation
type VolumePoint struct {
	Volume24h  decimal.Decimal `json:"volume_24h"`
	Liquidity  decimal.Decimal `json:"liquidity"`
	TradeCount int             `json:"trade_count"`
	Timestamp  time.Time       `json:"timestamp"`
}

// GasHistory stores gas price history for a chain
type GasHistory struct {
	Chain      string     `json:"chain"`
	GasPrices  []GasPoint `json:"gas_prices"`
	LastUpdate time.Time  `json:"last_update"`
}

// GasPoint represents a gas price observation
type GasPoint struct {
	GasPrice  decimal.Decimal `json:"gas_price"`
	BaseFee   decimal.Decimal `json:"base_fee"`
	Timestamp time.Time       `json:"timestamp"`
}

// Pattern represents a recognized trading pattern
type Pattern struct {
	ID          string      `json:"id"`
	Type        PatternType `json:"type"`
	Description string      `json:"description"`

	// Pattern conditions
	TimeOfDay  *TimeRange `json:"time_of_day"` // When pattern typically occurs
	DayOfWeek  []int      `json:"day_of_week"` // Days when pattern is active (0=Sunday)
	Chains     []string   `json:"chains"`      // Chains where pattern is observed
	TokenPairs []string   `json:"token_pairs"` // Token pairs involved

	// Pattern statistics
	Occurrences  int       `json:"occurrences"`
	SuccessRate  float64   `json:"success_rate"`
	AvgProfitPct float64   `json:"avg_profit_pct"`
	LastSeen     time.Time `json:"last_seen"`
	Confidence   float64   `json:"confidence"`

	// Pattern parameters
	Parameters map[string]float64 `json:"parameters"`
}

// PatternType represents the type of pattern
type PatternType string

const (
	PatternSpreadSpike     PatternType = "spread_spike"      // Sudden spread increase
	PatternVolumeAnomaly   PatternType = "volume_anomaly"    // Unusual volume
	PatternGasDropp        PatternType = "gas_drop"          // Gas price decrease
	PatternLiquidityShift  PatternType = "liquidity_shift"   // Liquidity movement
	PatternTimeBasedSpread PatternType = "time_based_spread" // Time-correlated spread
	PatternCrossChainGap   PatternType = "cross_chain_gap"   // Cross-chain price gap
)

// TimeRange represents a time range within a day
type TimeRange struct {
	StartHour int `json:"start_hour"` // 0-23
	EndHour   int `json:"end_hour"`   // 0-23
}

// Prediction represents a prediction result
type Prediction struct {
	// Core prediction
	PredictedOutcome PredictedOutcome `json:"predicted_outcome"`
	Confidence       float64          `json:"confidence"` // 0.0 - 1.0

	// Spread prediction
	ExpectedSpread   decimal.Decimal `json:"expected_spread"`
	SpreadDuration   time.Duration   `json:"spread_duration"`    // How long spread will last
	OptimalEntryTime time.Duration   `json:"optimal_entry_time"` // When to enter

	// Execution prediction
	ExpectedSlippage   decimal.Decimal `json:"expected_slippage"`
	ExpectedGasCost    decimal.Decimal `json:"expected_gas_cost"`
	SuccessProbability float64         `json:"success_probability"`

	// Position sizing
	OptimalAmount decimal.Decimal `json:"optimal_amount"`
	MaxSafeAmount decimal.Decimal `json:"max_safe_amount"`

	// Pattern influence
	ActivePatterns    []string `json:"active_patterns"`
	PatternConfidence float64  `json:"pattern_confidence"`

	// Reasoning
	Factors []PredictionFactor `json:"factors"`

	// Metadata
	PredictedAt time.Time `json:"predicted_at"`
	ValidUntil  time.Time `json:"valid_until"`
}

// PredictedOutcome represents the predicted trade outcome
type PredictedOutcome string

const (
	OutcomeProfitable   PredictedOutcome = "profitable"
	OutcomeBreakEven    PredictedOutcome = "break_even"
	OutcomeUnprofitable PredictedOutcome = "unprofitable"
	OutcomeUncertain    PredictedOutcome = "uncertain"
)

// PredictionFactor represents a factor in the prediction
type PredictionFactor struct {
	Name         string  `json:"name"`
	Weight       float64 `json:"weight"`
	Value        float64 `json:"value"`
	Contribution float64 `json:"contribution"` // Weight * Value
	Description  string  `json:"description"`
}

// CachedPrediction stores a cached prediction
type CachedPrediction struct {
	Prediction *Prediction
	CachedAt   time.Time
	HitCount   int
}

// NewPredictionEngine creates a new prediction engine
func NewPredictionEngine(brain *Brain, topology *TopologyManager, config *PredictionConfig) *PredictionEngine {
	if config == nil {
		config = DefaultPredictionConfig()
	}

	return &PredictionEngine{
		brain:           brain,
		topology:        topology,
		priceHistory:    make(map[string]*PriceHistory),
		spreadHistory:   make(map[string]*SpreadHistory),
		volumeHistory:   make(map[string]*VolumeHistory),
		gasHistory:      make(map[string]*GasHistory),
		patterns:        make(map[string]*Pattern),
		predictionCache: make(map[string]*CachedPrediction),
		cacheTTL:        config.PredictionCacheTTL,
		config:          config,
	}
}

// Predict generates a prediction for a path
// Reads and writes use separate lock sections.
func (pe *PredictionEngine) Predict(path *ArbitragePath, amountIn decimal.Decimal) *Prediction {
	cacheKey := pe.getCacheKey(path, amountIn)

	// Phase 1: Check cache under read lock
	pe.mu.RLock()
	if cached, ok := pe.predictionCache[cacheKey]; ok {
		if time.Since(cached.CachedAt) < pe.cacheTTL {
			cached.HitCount++
			pe.mu.RUnlock()
			return cached.Prediction
		}
	}
	pe.mu.RUnlock()

	// Phase 2: Compute prediction (methods internally acquire their own locks as needed)
	startTime := time.Now()

	prediction := &Prediction{
		PredictedAt: startTime,
		ValidUntil:  startTime.Add(pe.cacheTTL),
		Factors:     make([]PredictionFactor, 0),
	}

	// Collect prediction factors (reads from internal maps under pe.mu.RLock)
	pe.mu.RLock()
	factors := pe.collectFactors(path, amountIn)
	pe.mu.RUnlock()

	prediction.Factors = factors

	// Calculate base predictions from factors (pure computation, no lock needed)
	pe.calculateBasePredictions(prediction, factors)

	// Apply pattern recognition
	pe.mu.RLock()
	pe.applyPatternRecognition(prediction, path)
	pe.mu.RUnlock()

	// Calculate final confidence (pure computation)
	pe.calculateFinalConfidence(prediction)

	// Calculate optimal amounts (reads brain maturity, which has its own lock)
	pe.mu.RLock()
	pe.calculateOptimalAmounts(prediction, path, amountIn)
	pe.mu.RUnlock()

	// Determine outcome (pure computation)
	pe.determineOutcome(prediction)

	// Phase 3: Cache prediction under write lock
	// Limit prediction cache size to prevent unbounded growth
	pe.mu.Lock()
	pe.totalPredictions++
	const maxPredictionCache = 5000
	if len(pe.predictionCache) >= maxPredictionCache {
		// Evict expired or oldest entries
		var oldestKey string
		var oldestTime time.Time
		for k, v := range pe.predictionCache {
			if time.Since(v.CachedAt) > pe.cacheTTL {
				delete(pe.predictionCache, k)
			} else if oldestKey == "" || v.CachedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.CachedAt
			}
		}
		// If still over limit, evict oldest
		if len(pe.predictionCache) >= maxPredictionCache && oldestKey != "" {
			delete(pe.predictionCache, oldestKey)
		}
	}
	pe.predictionCache[cacheKey] = &CachedPrediction{
		Prediction: prediction,
		CachedAt:   time.Now(),
	}
	pe.mu.Unlock()

	logger.Debug("Prediction generated",
		logger.String("path_id", path.ID),
		logger.String("outcome", string(prediction.PredictedOutcome)),
		logger.Float64("confidence", prediction.Confidence),
		logger.Float64("success_probability", prediction.SuccessProbability),
	)

	return prediction
}

// collectFactors collects all prediction factors
func (pe *PredictionEngine) collectFactors(path *ArbitragePath, amountIn decimal.Decimal) []PredictionFactor {
	factors := make([]PredictionFactor, 0)

	// Factor 1: Brain node confidence
	brainFactor := pe.getBrainFactor(path)
	factors = append(factors, brainFactor)

	// Factor 2: Historical success rate
	historyFactor := pe.getHistoryFactor(path)
	factors = append(factors, historyFactor)

	// Factor 3: Spread stability
	spreadFactor := pe.getSpreadFactor(path)
	factors = append(factors, spreadFactor)

	// Factor 4: Volume/liquidity factor
	liquidityFactor := pe.getLiquidityFactor(path, amountIn)
	factors = append(factors, liquidityFactor)

	// Factor 5: Gas price factor
	gasFactor := pe.getGasFactor(path.Chain)
	factors = append(factors, gasFactor)

	// Factor 6: Time-based factor
	timeFactor := pe.getTimeFactor()
	factors = append(factors, timeFactor)

	// Factor 7: Path complexity factor
	complexityFactor := pe.getComplexityFactor(path)
	factors = append(factors, complexityFactor)

	return factors
}

// getBrainFactor returns the brain confidence factor
func (pe *PredictionEngine) getBrainFactor(path *ArbitragePath) PredictionFactor {
	totalConfidence := 0.0
	totalLifeForce := 0.0
	count := 0

	for _, nodeID := range path.NodeIDs {
		node := pe.brain.nodes.GetNode(nodeID)
		if node != nil {
			node.mu.RLock()
			totalConfidence += node.Confidence
			totalLifeForce += node.LifeForce
			node.mu.RUnlock()
			count++
		}
	}

	value := 0.5 // Default neutral
	if count > 0 {
		avgConfidence := totalConfidence / float64(count)
		avgLifeForce := totalLifeForce / float64(count)
		value = avgConfidence*0.6 + avgLifeForce*0.4
	}

	return PredictionFactor{
		Name:         "brain_confidence",
		Weight:       0.25,
		Value:        value,
		Contribution: 0.25 * value,
		Description:  "Neural network confidence in path nodes",
	}
}

// getHistoryFactor returns the historical success factor
func (pe *PredictionEngine) getHistoryFactor(path *ArbitragePath) PredictionFactor {
	pathKey := pe.getPathKey(path)
	history := pe.spreadHistory[pathKey]

	value := 0.5 // Default neutral for unknown paths
	description := "No historical data available"

	if history != nil && len(history.Executions) >= pe.config.MinDataPoints {
		successCount := 0
		totalProfit := decimal.Zero

		for _, exec := range history.Executions {
			if exec.Success {
				successCount++
				totalProfit = totalProfit.Add(exec.ActualProfit)
			}
		}

		successRate := float64(successCount) / float64(len(history.Executions))
		avgProfitFloat, _ := totalProfit.Div(decimal.NewFromInt(int64(len(history.Executions)))).Float64()

		// Combine success rate and profitability
		profitFactor := math.Min(avgProfitFloat/10.0, 1.0) // 10% profit = max factor
		if profitFactor < 0 {
			profitFactor = 0
		}

		value = successRate*0.7 + profitFactor*0.3
		description = "Based on historical execution data"
	}

	return PredictionFactor{
		Name:         "historical_success",
		Weight:       0.20,
		Value:        value,
		Contribution: 0.20 * value,
		Description:  description,
	}
}

// getSpreadFactor returns the spread stability factor
func (pe *PredictionEngine) getSpreadFactor(path *ArbitragePath) PredictionFactor {
	pathKey := pe.getPathKey(path)
	history := pe.spreadHistory[pathKey]

	value := 0.5 // Default neutral
	description := "No spread data available"

	if history != nil && len(history.Spreads) >= pe.config.MinDataPoints {
		// Calculate spread volatility
		var spreads []float64
		for _, s := range history.Spreads {
			spreadFloat, _ := s.Spread.Float64()
			spreads = append(spreads, spreadFloat)
		}

		volatility := pe.calculateVolatility(spreads)

		// Lower volatility is better (more predictable)
		value = math.Max(0, 1.0-volatility*10) // 10% volatility = 0 value
		description = "Based on spread stability"
	}

	return PredictionFactor{
		Name:         "spread_stability",
		Weight:       0.15,
		Value:        value,
		Contribution: 0.15 * value,
		Description:  description,
	}
}

// getLiquidityFactor returns the liquidity adequacy factor
func (pe *PredictionEngine) getLiquidityFactor(path *ArbitragePath, amountIn decimal.Decimal) PredictionFactor {
	value := 0.5 // Default neutral
	description := "Liquidity assessment"

	totalLiquidity := decimal.Zero
	poolCount := 0

	for _, poolAddr := range path.PoolAddrs {
		if history, ok := pe.volumeHistory[poolAddr]; ok && len(history.Volumes) > 0 {
			lastVolume := history.Volumes[len(history.Volumes)-1]
			totalLiquidity = totalLiquidity.Add(lastVolume.Liquidity)
			poolCount++
		}
	}

	if poolCount > 0 {
		avgLiquidity := totalLiquidity.Div(decimal.NewFromInt(int64(poolCount)))

		// Check if liquidity is sufficient (10x trade amount is safe)
		minSafeLiquidity := amountIn.Mul(decimal.NewFromInt(10))

		if avgLiquidity.GreaterThanOrEqual(minSafeLiquidity) {
			value = 1.0
			description = "Adequate liquidity for trade size"
		} else if avgLiquidity.GreaterThanOrEqual(amountIn.Mul(decimal.NewFromInt(5))) {
			value = 0.7
			description = "Moderate liquidity"
		} else if avgLiquidity.GreaterThanOrEqual(amountIn.Mul(decimal.NewFromInt(2))) {
			value = 0.4
			description = "Low liquidity - higher slippage expected"
		} else {
			value = 0.1
			description = "Insufficient liquidity - high slippage risk"
		}
	}

	return PredictionFactor{
		Name:         "liquidity_adequacy",
		Weight:       0.15,
		Value:        value,
		Contribution: 0.15 * value,
		Description:  description,
	}
}

// getGasFactor returns the gas price favorability factor
func (pe *PredictionEngine) getGasFactor(chain string) PredictionFactor {
	value := 0.5 // Default neutral
	description := "Gas price assessment"

	if history, ok := pe.gasHistory[chain]; ok && len(history.GasPrices) >= 3 {
		prices := history.GasPrices
		current := prices[len(prices)-1].GasPrice

		// Calculate average of recent prices
		sum := decimal.Zero
		for _, p := range prices[max(0, len(prices)-10):] {
			sum = sum.Add(p.GasPrice)
		}
		avg := sum.Div(decimal.NewFromInt(int64(min(10, len(prices)))))

		// Compare current to average
		ratio, _ := current.Div(avg).Float64()

		if ratio < 0.8 {
			value = 1.0
			description = "Gas price below average - favorable"
		} else if ratio < 1.0 {
			value = 0.8
			description = "Gas price slightly below average"
		} else if ratio < 1.2 {
			value = 0.5
			description = "Gas price near average"
		} else if ratio < 1.5 {
			value = 0.3
			description = "Gas price above average"
		} else {
			value = 0.1
			description = "Gas price significantly elevated"
		}
	}

	return PredictionFactor{
		Name:         "gas_favorability",
		Weight:       0.10,
		Value:        value,
		Contribution: 0.10 * value,
		Description:  description,
	}
}

// getTimeFactor returns the time-based factor
func (pe *PredictionEngine) getTimeFactor() PredictionFactor {
	now := time.Now()
	hour := now.Hour()
	weekday := int(now.Weekday())

	value := 0.5 // Default neutral
	description := "Time-based assessment"

	// Trading activity patterns (simplified)
	// Higher activity generally means better liquidity but more competition

	// Peak hours: 13-21 UTC (US + EU overlap)
	if hour >= 13 && hour <= 21 {
		value = 0.7
		description = "Peak trading hours - good liquidity"
	} else if hour >= 8 && hour <= 12 {
		value = 0.6
		description = "EU trading hours"
	} else if hour >= 22 || hour <= 4 {
		value = 0.4
		description = "Low activity hours - lower competition but less liquidity"
	}

	// Weekend adjustment
	if weekday == 0 || weekday == 6 {
		value *= 0.9
		description += " (weekend - reduced activity)"
	}

	return PredictionFactor{
		Name:         "time_factor",
		Weight:       0.05,
		Value:        value,
		Contribution: 0.05 * value,
		Description:  description,
	}
}

// getComplexityFactor returns the path complexity factor
func (pe *PredictionEngine) getComplexityFactor(path *ArbitragePath) PredictionFactor {
	// More hops = more complexity = more risk
	hopCount := path.HopCount

	var value float64
	var description string

	switch {
	case hopCount <= 2:
		value = 1.0
		description = "Simple path - low complexity"
	case hopCount == 3:
		value = 0.7
		description = "Moderate complexity"
	case hopCount == 4:
		value = 0.4
		description = "Complex path - higher failure risk"
	default:
		value = 0.2
		description = "Very complex path - high risk"
	}

	// DEX diversity penalty
	uniqueDEXes := make(map[string]bool)
	for _, dex := range path.DEXes {
		uniqueDEXes[dex] = true
	}
	if len(uniqueDEXes) > 2 {
		value *= 0.9
		description += " (multiple DEXes)"
	}

	return PredictionFactor{
		Name:         "path_complexity",
		Weight:       0.10,
		Value:        value,
		Contribution: 0.10 * value,
		Description:  description,
	}
}

// calculateBasePredictions calculates base predictions from factors
func (pe *PredictionEngine) calculateBasePredictions(prediction *Prediction, factors []PredictionFactor) {
	// Sum weighted contributions
	totalContribution := 0.0
	for _, factor := range factors {
		totalContribution += factor.Contribution
	}

	// Base success probability
	prediction.SuccessProbability = totalContribution

	// Estimate slippage based on liquidity factor
	for _, factor := range factors {
		if factor.Name == "liquidity_adequacy" {
			// Lower liquidity = higher slippage
			slippagePct := (1.0 - factor.Value) * 3.0 // 0-3% range
			prediction.ExpectedSlippage = decimal.NewFromFloat(slippagePct)
		}
	}
}

// applyPatternRecognition applies pattern recognition to prediction
func (pe *PredictionEngine) applyPatternRecognition(prediction *Prediction, path *ArbitragePath) {
	activePatterns := pe.findActivePatterns(path)
	prediction.ActivePatterns = activePatterns

	if len(activePatterns) == 0 {
		prediction.PatternConfidence = 0.5 // Neutral
		return
	}

	// Calculate pattern influence
	totalConfidence := 0.0
	for _, patternID := range activePatterns {
		if pattern, ok := pe.patterns[patternID]; ok {
			totalConfidence += pattern.Confidence * pattern.SuccessRate
		}
	}
	avgConfidence := totalConfidence / float64(len(activePatterns))
	prediction.PatternConfidence = avgConfidence

	// Adjust success probability based on patterns
	patternWeight := 0.2 // 20% influence
	prediction.SuccessProbability = prediction.SuccessProbability*(1-patternWeight) + avgConfidence*patternWeight
}

// findActivePatterns finds patterns that match current conditions
func (pe *PredictionEngine) findActivePatterns(path *ArbitragePath) []string {
	var active []string
	now := time.Now()
	currentHour := now.Hour()
	currentDay := int(now.Weekday())

	for id, pattern := range pe.patterns {
		// Check time of day
		// Handle overnight time ranges (e.g., StartHour=22, EndHour=4)
		if pattern.TimeOfDay != nil {
			start := pattern.TimeOfDay.StartHour
			end := pattern.TimeOfDay.EndHour
			if start <= end {
				// Normal range (e.g., 8-17)
				if currentHour < start || currentHour > end {
					continue
				}
			} else {
				// Overnight range (e.g., 22-4)
				if currentHour < start && currentHour > end {
					continue
				}
			}
		}

		// Check day of week
		if len(pattern.DayOfWeek) > 0 {
			dayMatch := false
			for _, day := range pattern.DayOfWeek {
				if day == currentDay {
					dayMatch = true
					break
				}
			}
			if !dayMatch {
				continue
			}
		}

		// Check chain
		if len(pattern.Chains) > 0 {
			chainMatch := false
			for _, chain := range pattern.Chains {
				if chain == path.Chain {
					chainMatch = true
					break
				}
			}
			if !chainMatch {
				continue
			}
		}

		// Pattern matches
		active = append(active, id)
	}

	return active
}

// calculateFinalConfidence calculates the final prediction confidence
func (pe *PredictionEngine) calculateFinalConfidence(prediction *Prediction) {
	// Combine success probability with pattern confidence
	baseConfidence := prediction.SuccessProbability
	patternInfluence := prediction.PatternConfidence

	// Weight pattern influence based on number of active patterns
	patternWeight := math.Min(float64(len(prediction.ActivePatterns))*0.1, 0.3)

	prediction.Confidence = baseConfidence*(1-patternWeight) + patternInfluence*patternWeight

	// Apply confidence threshold
	if prediction.Confidence < pe.config.ConfidenceThreshold {
		prediction.Confidence = pe.config.ConfidenceThreshold
	}
}

// calculateOptimalAmounts calculates optimal and max safe amounts
func (pe *PredictionEngine) calculateOptimalAmounts(prediction *Prediction, path *ArbitragePath, requestedAmount decimal.Decimal) {
	// Start with requested amount
	prediction.OptimalAmount = requestedAmount

	// Adjust based on confidence
	if prediction.Confidence < 0.7 {
		multiplier := decimal.NewFromFloat(prediction.Confidence / 0.7)
		prediction.OptimalAmount = requestedAmount.Mul(multiplier)
	}

	// Calculate max safe amount based on liquidity
	// This would typically use pool liquidity data
	prediction.MaxSafeAmount = requestedAmount.Mul(decimal.NewFromFloat(2.0))

	// Apply maturity limits
	maturity := pe.brain.GetMaturityStage()
	maxByMaturity, _ := GetMaturityLimits(maturity)
	if prediction.OptimalAmount.GreaterThan(maxByMaturity) {
		prediction.OptimalAmount = maxByMaturity
	}
	if prediction.MaxSafeAmount.GreaterThan(maxByMaturity) {
		prediction.MaxSafeAmount = maxByMaturity
	}
}

// determineOutcome determines the predicted outcome
func (pe *PredictionEngine) determineOutcome(prediction *Prediction) {
	switch {
	case prediction.SuccessProbability >= 0.7:
		prediction.PredictedOutcome = OutcomeProfitable
	case prediction.SuccessProbability >= 0.5:
		prediction.PredictedOutcome = OutcomeBreakEven
	case prediction.SuccessProbability >= 0.3:
		prediction.PredictedOutcome = OutcomeUncertain
	default:
		prediction.PredictedOutcome = OutcomeUnprofitable
	}
}

// RecordPriceUpdate records a price update for prediction
func (pe *PredictionEngine) RecordPriceUpdate(token, chain string, price, volume decimal.Decimal) {
	pe.mu.Lock()
	defer pe.mu.Unlock()

	key := chain + ":" + token

	// Limit total price history entries to prevent unbounded growth
	const maxPriceHistoryKeys = 10000
	if _, ok := pe.priceHistory[key]; !ok {
		if len(pe.priceHistory) >= maxPriceHistoryKeys {
			// Evict oldest entry
			var oldestKey string
			var oldestTime time.Time
			for k, v := range pe.priceHistory {
				if oldestKey == "" || v.LastUpdate.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.LastUpdate
				}
			}
			if oldestKey != "" {
				delete(pe.priceHistory, oldestKey)
			}
		}
		pe.priceHistory[key] = &PriceHistory{
			Token:  token,
			Chain:  chain,
			Prices: make([]PricePoint, 0),
		}
	}

	history := pe.priceHistory[key]
	history.Prices = append(history.Prices, PricePoint{
		Price:     price,
		Volume:    volume,
		Timestamp: time.Now(),
	})
	history.LastUpdate = time.Now()

	// Trim old entries
	cutoff := time.Now().Add(-pe.config.PriceHistoryWindow)
	trimIndex := 0
	for i, p := range history.Prices {
		if p.Timestamp.After(cutoff) {
			trimIndex = i
			break
		}
	}
	if trimIndex > 0 {
		history.Prices = history.Prices[trimIndex:]
	}
}

// RecordSpreadObservation records a spread observation
func (pe *PredictionEngine) RecordSpreadObservation(path *ArbitragePath, spread, gasCost decimal.Decimal, profitable bool) {
	pe.mu.Lock()
	defer pe.mu.Unlock()

	pathKey := pe.getPathKey(path)
	if _, ok := pe.spreadHistory[pathKey]; !ok {
		pe.spreadHistory[pathKey] = &SpreadHistory{
			PathKey:    pathKey,
			Spreads:    make([]SpreadPoint, 0),
			Executions: make([]ExecutionPoint, 0),
		}
	}

	history := pe.spreadHistory[pathKey]
	history.Spreads = append(history.Spreads, SpreadPoint{
		Spread:     spread,
		Profitable: profitable,
		GasCost:    gasCost,
		Timestamp:  time.Now(),
	})
	history.LastUpdate = time.Now()

	// Trim old entries
	pe.trimSpreadHistory(history)
}

// RecordExecutionOutcome records an execution outcome for learning
func (pe *PredictionEngine) RecordExecutionOutcome(path *ArbitragePath, expectedProfit, actualProfit, slippage decimal.Decimal, success bool, latencyMs int64) {
	pe.mu.Lock()
	defer pe.mu.Unlock()

	pathKey := pe.getPathKey(path)
	if _, ok := pe.spreadHistory[pathKey]; !ok {
		pe.spreadHistory[pathKey] = &SpreadHistory{
			PathKey:    pathKey,
			Spreads:    make([]SpreadPoint, 0),
			Executions: make([]ExecutionPoint, 0),
		}
	}

	history := pe.spreadHistory[pathKey]
	history.Executions = append(history.Executions, ExecutionPoint{
		ExpectedProfit: expectedProfit,
		ActualProfit:   actualProfit,
		Slippage:       slippage,
		Success:        success,
		LatencyMs:      latencyMs,
		Timestamp:      time.Now(),
	})
	history.LastUpdate = time.Now()

	// Update prediction accuracy
	// Compare if prediction matched actual outcome
}

// RecordGasPrice records a gas price observation
func (pe *PredictionEngine) RecordGasPrice(chain string, gasPrice, baseFee decimal.Decimal) {
	pe.mu.Lock()
	defer pe.mu.Unlock()

	if _, ok := pe.gasHistory[chain]; !ok {
		pe.gasHistory[chain] = &GasHistory{
			Chain:     chain,
			GasPrices: make([]GasPoint, 0),
		}
	}

	history := pe.gasHistory[chain]
	history.GasPrices = append(history.GasPrices, GasPoint{
		GasPrice:  gasPrice,
		BaseFee:   baseFee,
		Timestamp: time.Now(),
	})
	history.LastUpdate = time.Now()

	// Keep last 100 gas prices
	if len(history.GasPrices) > 100 {
		history.GasPrices = history.GasPrices[len(history.GasPrices)-100:]
	}
}

// RegisterPattern registers a new pattern
func (pe *PredictionEngine) RegisterPattern(pattern *Pattern) {
	pe.mu.Lock()
	defer pe.mu.Unlock()
	pe.patterns[pattern.ID] = pattern
}

// GetStats returns prediction statistics
func (pe *PredictionEngine) GetStats() map[string]interface{} {
	pe.mu.RLock()
	defer pe.mu.RUnlock()

	accuracy := float64(0)
	if pe.totalPredictions > 0 {
		accuracy = float64(pe.accuratePredictions) / float64(pe.totalPredictions)
	}

	return map[string]interface{}{
		"total_predictions":    pe.totalPredictions,
		"accurate_predictions": pe.accuratePredictions,
		"accuracy":             accuracy,
		"price_histories":      len(pe.priceHistory),
		"spread_histories":     len(pe.spreadHistory),
		"gas_histories":        len(pe.gasHistory),
		"active_patterns":      len(pe.patterns),
		"cache_size":           len(pe.predictionCache),
	}
}

// Helper functions

func (pe *PredictionEngine) getCacheKey(path *ArbitragePath, amountIn decimal.Decimal) string {
	return path.ID + ":" + amountIn.String()
}

func (pe *PredictionEngine) getPathKey(path *ArbitragePath) string {
	key := path.Chain
	for _, pool := range path.PoolAddrs {
		key += ":" + pool
	}
	return key
}

func (pe *PredictionEngine) trimSpreadHistory(history *SpreadHistory) {
	cutoff := time.Now().Add(-pe.config.SpreadHistoryWindow)

	// Trim spreads
	trimIndex := 0
	for i, s := range history.Spreads {
		if s.Timestamp.After(cutoff) {
			trimIndex = i
			break
		}
	}
	if trimIndex > 0 {
		history.Spreads = history.Spreads[trimIndex:]
	}

	// Keep last 100 executions regardless of time
	if len(history.Executions) > 100 {
		history.Executions = history.Executions[len(history.Executions)-100:]
	}
}

func (pe *PredictionEngine) calculateVolatility(values []float64) float64 {
	if len(values) < 2 {
		return 0
	}

	// Calculate mean
	sum := 0.0
	for _, v := range values {
		sum += v
	}
	mean := sum / float64(len(values))

	// Calculate variance
	variance := 0.0
	for _, v := range values {
		diff := v - mean
		variance += diff * diff
	}
	variance /= float64(len(values))

	// Standard deviation as volatility
	return math.Sqrt(variance)
}

// PredictOutcome predicts the outcome for an opportunity context
func (pe *PredictionEngine) PredictOutcome(ctx context.Context, opp *OpportunityContext) *Prediction {
	if opp == nil || opp.Path == nil {
		return nil
	}
	return pe.Predict(opp.Path, opp.AmountIn)
}

// RecordVolumeUpdate records a volume update for a pool
func (pe *PredictionEngine) RecordVolumeUpdate(chain, pool string, volume decimal.Decimal) {
	pe.mu.Lock()
	defer pe.mu.Unlock()

	key := chain + ":" + pool
	if _, ok := pe.volumeHistory[key]; !ok {
		pe.volumeHistory[key] = &VolumeHistory{
			PoolAddress: pool,
			Chain:       chain,
			Volumes:     make([]VolumePoint, 0),
		}
	}

	history := pe.volumeHistory[key]
	history.Volumes = append(history.Volumes, VolumePoint{
		Volume24h:  volume,
		Liquidity:  decimal.Zero, // Will be updated separately
		TradeCount: 0,
		Timestamp:  time.Now(),
	})
	history.LastUpdate = time.Now()

	// Keep last 100 volume points
	if len(history.Volumes) > 100 {
		history.Volumes = history.Volumes[len(history.Volumes)-100:]
	}
}

// GetActivePatterns returns currently active patterns
func (pe *PredictionEngine) GetActivePatterns() []*Pattern {
	pe.mu.RLock()
	defer pe.mu.RUnlock()

	var result []*Pattern
	for _, id := range pe.activePatterns {
		if pattern, ok := pe.patterns[id]; ok {
			result = append(result, pattern)
		}
	}
	return result
}

// DetectPatterns detects and activates patterns based on current data
func (pe *PredictionEngine) DetectPatterns() {
	pe.mu.Lock()
	defer pe.mu.Unlock()

	pe.activePatterns = make([]string, 0)

	// Check each pattern for activation conditions
	for id, pattern := range pe.patterns {
		if pe.isPatternActive(pattern) {
			pe.activePatterns = append(pe.activePatterns, id)
			pattern.LastSeen = time.Now()
		}
	}
}

// isPatternActive checks if a pattern's conditions are currently met
func (pe *PredictionEngine) isPatternActive(pattern *Pattern) bool {
	now := time.Now()
	currentHour := now.Hour()
	currentDay := int(now.Weekday())

	// Check time of day
	// Handle overnight time ranges (e.g., StartHour=22, EndHour=4)
	if pattern.TimeOfDay != nil {
		start := pattern.TimeOfDay.StartHour
		end := pattern.TimeOfDay.EndHour
		if start <= end {
			if currentHour < start || currentHour > end {
				return false
			}
		} else {
			// Overnight range
			if currentHour < start && currentHour > end {
				return false
			}
		}
	}

	// Check day of week
	if len(pattern.DayOfWeek) > 0 {
		dayMatch := false
		for _, day := range pattern.DayOfWeek {
			if day == currentDay {
				dayMatch = true
				break
			}
		}
		if !dayMatch {
			return false
		}
	}

	// Pattern conditions are met
	return true
}
