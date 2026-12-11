package brain

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// ChainAnalytics tracks per-chain, per-DEX, per-pair performance metrics
// and detects phantom (unrealistic) opportunities
type ChainAnalytics struct {
	mu       sync.RWMutex
	chains   map[string]*ChainMetrics
	dexes    map[string]*DEXMetrics     // key: "chain:dex"
	pairs    map[string]*PairMetrics    // key: "chain:token0:token1"
	phantoms map[string]*PhantomTracker // key: oppKey

	// Configuration
	phantomMinDurationSec    float64 // default 300 (5 min)
	phantomMaxSpreadVariance float64 // default 1.0 (%)
	phantomMinDetectionCount int     // default 10
	phantomMinSpreadPct      float64 // default 10.0 (%)

	noOppWarnMinutes     int           // default 30
	noOppDisableMinutes  int           // default 120
	maxConsecFailures    int           // default 5
	probeIntervalMinutes int           // default 30
	evalInterval         time.Duration // default 5m

	// Brain reference (for auto-disable)
	brain *Brain

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// ChainMetrics holds per-chain performance data
type ChainMetrics struct {
	Chain                string
	TotalOpportunities   int64
	RealOpportunities    int64
	PhantomOpportunities int64
	TotalProfitUSD       decimal.Decimal
	TotalLossUSD         decimal.Decimal
	ExecutedTrades       int64
	SuccessfulTrades     int64
	FailedTrades         int64
	AvgDurationSec       float64
	AvgSpreadPct         float64
	MaxSpreadPct         float64
	MinSpreadPct         float64
	LastOpportunityAt    time.Time
	LastTradeAt          time.Time
	IsEnabled            bool
	DisabledReason       string
	DisabledAt           time.Time
	ConsecutiveFailures  int
	HourlyOpportunities  [24]int64

	// Slippage tracking
	AvgSlippagePct  float64
	MaxSlippagePct  float64
	SlippageSamples int

	// Success rate
	SuccessRate float64

	// Duration samples (ring buffer, last 100)
	durationSamples []float64
	spreadSamples   []float64
	slippageSamples []float64
}

// DEXMetrics holds per-DEX performance data
type DEXMetrics struct {
	Chain              string
	DEX                string
	TotalOpportunities int64
	RealOpportunities  int64
	AvgSpreadPct       float64
	AvgDurationSec     float64
	SuccessRate        float64
	LastOpportunityAt  time.Time
}

// PairMetrics holds per-pair performance data
type PairMetrics struct {
	Chain              string
	Token0             string
	Token1             string
	TotalOpportunities int64
	AvgSpreadPct       float64
	AvgDurationSec     float64
	IsPhantomProne     bool
	LastOpportunityAt  time.Time
}

// PhantomTracker tracks a potentially phantom (unrealistic) opportunity
type PhantomTracker struct {
	OppKey         string
	Chain          string
	Tokens         []string
	DEXes          []string
	FirstSeen      time.Time
	LastSeen       time.Time
	DetectionCount int
	SpreadSamples  []float64 // last 20 spread values
	IsPhantom      bool
	Reason         string
	LiquidityUSD   float64
}

// ChainAction represents an automated action on a chain
type ChainAction struct {
	Type   ChainActionType
	Chain  string
	Reason string
}

// ChainActionType classifies what action to take on a chain
type ChainActionType string

const (
	ChainActionDisable ChainActionType = "disable"
	ChainActionEnable  ChainActionType = "enable"
	ChainActionWarn    ChainActionType = "warn"
)

// Recommendation for the API
type Recommendation struct {
	Chain  string  `json:"chain"`
	Action string  `json:"action"` // "disable", "enable", "watch"
	Reason string  `json:"reason"`
	Score  float64 `json:"score"` // 0-1 confidence in recommendation
}

// OpportunityRecord is the data we need from detector for analytics
type OpportunityRecord struct {
	Key          string
	Chain        string
	Type         string // "two_leg", "triangular"
	Tokens       []string
	DEXes        []string
	SpreadPct    float64
	ProfitUSD    float64
	LiquidityUSD float64
	DurationSec  float64 // 0 if still active
	IsExpired    bool
}

// NewChainAnalytics creates a new ChainAnalytics instance
func NewChainAnalytics(brain *Brain) *ChainAnalytics {
	return &ChainAnalytics{
		chains:   make(map[string]*ChainMetrics),
		dexes:    make(map[string]*DEXMetrics),
		pairs:    make(map[string]*PairMetrics),
		phantoms: make(map[string]*PhantomTracker),
		brain:    brain,

		phantomMinDurationSec:    300,
		phantomMaxSpreadVariance: 1.0,
		phantomMinDetectionCount: 10,
		phantomMinSpreadPct:      10.0,

		noOppWarnMinutes:     30,
		noOppDisableMinutes:  120,
		maxConsecFailures:    5,
		probeIntervalMinutes: 30,
		evalInterval:         5 * time.Minute,
	}
}

// Start begins the analytics evaluation loop
func (ca *ChainAnalytics) Start(ctx context.Context) {
	ca.ctx, ca.cancel = context.WithCancel(ctx)
	ca.wg.Add(1)
	go ca.evaluationLoop()
	logger.Info("Chain analytics started")
}

// Stop gracefully shuts down the analytics
func (ca *ChainAnalytics) Stop() {
	if ca.cancel != nil {
		ca.cancel()
	}
	ca.wg.Wait()
	logger.Info("Chain analytics stopped")
}

// Core recording methods

// RecordOpportunity is called for every detected opportunity
func (ca *ChainAnalytics) RecordOpportunity(rec *OpportunityRecord) {
	ca.mu.Lock()
	defer ca.mu.Unlock()

	// Update chain metrics
	cm := ca.getOrCreateChain(rec.Chain)
	cm.TotalOpportunities++
	cm.LastOpportunityAt = time.Now()
	hour := time.Now().UTC().Hour()
	cm.HourlyOpportunities[hour]++

	// Update spread stats (running average via ring buffer)
	cm.spreadSamples = appendSample(cm.spreadSamples, rec.SpreadPct, 100)
	cm.AvgSpreadPct = averageSamples(cm.spreadSamples)
	if rec.SpreadPct > cm.MaxSpreadPct {
		cm.MaxSpreadPct = rec.SpreadPct
	}
	if cm.MinSpreadPct == 0 || rec.SpreadPct < cm.MinSpreadPct {
		cm.MinSpreadPct = rec.SpreadPct
	}

	// Update DEX metrics
	for _, dex := range rec.DEXes {
		key := fmt.Sprintf("%s:%s", rec.Chain, dex)
		dm := ca.getOrCreateDEX(key, rec.Chain, dex)
		dm.TotalOpportunities++
		dm.LastOpportunityAt = time.Now()
	}

	// Update pair metrics
	if len(rec.Tokens) >= 2 {
		pairKey := fmt.Sprintf("%s:%s:%s", rec.Chain, rec.Tokens[0], rec.Tokens[1])
		pm := ca.getOrCreatePair(pairKey, rec.Chain, rec.Tokens[0], rec.Tokens[1])
		pm.TotalOpportunities++
		pm.LastOpportunityAt = time.Now()
	}

	// Track phantom
	ca.trackPhantom(rec)

	// If phantom, count separately
	if pt, ok := ca.phantoms[rec.Key]; ok && pt.IsPhantom {
		cm.PhantomOpportunities++
	} else {
		cm.RealOpportunities++
		// Also update DEX real count
		for _, dex := range rec.DEXes {
			key := fmt.Sprintf("%s:%s", rec.Chain, dex)
			if dm, ok := ca.dexes[key]; ok {
				dm.RealOpportunities++
			}
		}
	}
}

// RecordExpiry is called when an opportunity expires
func (ca *ChainAnalytics) RecordExpiry(rec *OpportunityRecord) {
	ca.mu.Lock()
	defer ca.mu.Unlock()

	if rec.DurationSec <= 0 {
		return
	}

	cm := ca.getOrCreateChain(rec.Chain)
	cm.durationSamples = appendSample(cm.durationSamples, rec.DurationSec, 100)
	cm.AvgDurationSec = averageSamples(cm.durationSamples)

	// Update DEX avg duration
	for _, dex := range rec.DEXes {
		key := fmt.Sprintf("%s:%s", rec.Chain, dex)
		if dm, ok := ca.dexes[key]; ok {
			// Running average
			if dm.TotalOpportunities > 0 {
				dm.AvgDurationSec = (dm.AvgDurationSec*float64(dm.TotalOpportunities-1) + rec.DurationSec) / float64(dm.TotalOpportunities)
			}
		}
	}

	// Update pair avg duration
	if len(rec.Tokens) >= 2 {
		pairKey := fmt.Sprintf("%s:%s:%s", rec.Chain, rec.Tokens[0], rec.Tokens[1])
		if pm, ok := ca.pairs[pairKey]; ok {
			if pm.TotalOpportunities > 0 {
				pm.AvgDurationSec = (pm.AvgDurationSec*float64(pm.TotalOpportunities-1) + rec.DurationSec) / float64(pm.TotalOpportunities)
			}
		}
	}

	// Clean up phantom tracker for expired opportunities
	delete(ca.phantoms, rec.Key)
}

// RecordTradeResult records a trade result for chain-level analytics
func (ca *ChainAnalytics) RecordTradeResult(chain string, success bool, profitUSD, slippagePct decimal.Decimal) {
	ca.mu.Lock()
	defer ca.mu.Unlock()

	cm := ca.getOrCreateChain(chain)
	cm.ExecutedTrades++
	cm.LastTradeAt = time.Now()

	if success {
		cm.SuccessfulTrades++
		cm.TotalProfitUSD = cm.TotalProfitUSD.Add(profitUSD)
		cm.ConsecutiveFailures = 0
	} else {
		cm.FailedTrades++
		cm.TotalLossUSD = cm.TotalLossUSD.Add(profitUSD.Abs())
		cm.ConsecutiveFailures++
	}

	if cm.ExecutedTrades > 0 {
		cm.SuccessRate = float64(cm.SuccessfulTrades) / float64(cm.ExecutedTrades)
	}

	// Track slippage
	slipF, _ := slippagePct.Float64()
	cm.slippageSamples = appendSample(cm.slippageSamples, slipF, 100)
	cm.AvgSlippagePct = averageSamples(cm.slippageSamples)
	if slipF > cm.MaxSlippagePct {
		cm.MaxSlippagePct = slipF
	}
	cm.SlippageSamples++
}

// IsPhantom checks if a given opportunity key is a phantom
func (ca *ChainAnalytics) IsPhantom(oppKey string) bool {
	ca.mu.RLock()
	defer ca.mu.RUnlock()
	pt, ok := ca.phantoms[oppKey]
	return ok && pt.IsPhantom
}

// GetChainScore returns a normalized score 0-1 for how good a chain is for arbitrage
func (ca *ChainAnalytics) GetChainScore(chain string) float64 {
	ca.mu.RLock()
	defer ca.mu.RUnlock()

	cm, ok := ca.chains[chain]
	if !ok {
		return 0.5 // unknown chain = neutral score
	}

	score := 0.5 // base

	// Real opportunity ratio (more real = better)
	if cm.TotalOpportunities > 0 {
		realRatio := float64(cm.RealOpportunities) / float64(cm.TotalOpportunities)
		score += realRatio * 0.2
	}

	// Success rate bonus
	if cm.ExecutedTrades > 5 {
		score += cm.SuccessRate * 0.15
	}

	// Duration bonus (longer opportunities = more exploitable)
	if cm.AvgDurationSec > 10 {
		score += 0.1 // good duration
	} else if cm.AvgDurationSec > 1 {
		score += 0.05
	}

	// Recency bonus (active chains)
	sinceLastOpp := time.Since(cm.LastOpportunityAt)
	if sinceLastOpp < 5*time.Minute {
		score += 0.05
	} else if sinceLastOpp > 1*time.Hour {
		score -= 0.1
	}

	// Clamp 0-1
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}

	return score
}

// Phantom detection

func (ca *ChainAnalytics) trackPhantom(rec *OpportunityRecord) {
	pt, ok := ca.phantoms[rec.Key]
	if !ok {
		pt = &PhantomTracker{
			OppKey:    rec.Key,
			Chain:     rec.Chain,
			Tokens:    rec.Tokens,
			DEXes:     rec.DEXes,
			FirstSeen: time.Now(),
		}
		ca.phantoms[rec.Key] = pt
	}

	pt.LastSeen = time.Now()
	pt.DetectionCount++
	pt.LiquidityUSD = rec.LiquidityUSD

	// Keep last 20 spread samples
	if len(pt.SpreadSamples) >= 20 {
		pt.SpreadSamples = pt.SpreadSamples[1:]
	}
	pt.SpreadSamples = append(pt.SpreadSamples, rec.SpreadPct)

	// Check phantom conditions
	ca.evaluatePhantom(pt)
}

func (ca *ChainAnalytics) evaluatePhantom(pt *PhantomTracker) {
	// Need minimum detection count
	if pt.DetectionCount < ca.phantomMinDetectionCount {
		return
	}

	// Check duration
	duration := pt.LastSeen.Sub(pt.FirstSeen).Seconds()
	if duration < ca.phantomMinDurationSec {
		return
	}

	// Check spread variance (all samples should be close to each other)
	if len(pt.SpreadSamples) < 5 {
		return
	}

	avg := averageSamples(pt.SpreadSamples)
	maxDev := 0.0
	for _, s := range pt.SpreadSamples {
		if avg == 0 {
			break
		}
		dev := math.Abs(s-avg) / avg * 100
		if dev > maxDev {
			maxDev = dev
		}
	}

	var reasons []string

	// Stale spread: high spread with very low variance
	if avg > ca.phantomMinSpreadPct && maxDev < ca.phantomMaxSpreadVariance {
		reasons = append(reasons, fmt.Sprintf("stale spread %.1f%% (variance %.2f%%)", avg, maxDev))
	}

	// Very low liquidity with high spread
	if pt.LiquidityUSD < 5000 && avg > 5 {
		reasons = append(reasons, fmt.Sprintf("low liquidity $%.0f with %.1f%% spread", pt.LiquidityUSD, avg))
	}

	// Long-lived with constant high spread
	if duration > 600 && avg > 20 {
		reasons = append(reasons, fmt.Sprintf("persists %.0fs with %.1f%% spread", duration, avg))
	}

	if len(reasons) > 0 {
		if !pt.IsPhantom {
			// First time marking as phantom
			pt.IsPhantom = true
			pt.Reason = reasons[0]

			tokensStr := ""
			if len(pt.Tokens) > 0 {
				tokensStr = fmt.Sprintf("%v", pt.Tokens)
			}

			logger.Info("Phantom opportunity detected",
				logger.String("chain", pt.Chain),
				logger.String("tokens", tokensStr),
				logger.String("dexes", fmt.Sprintf("%v", pt.DEXes)),
				logger.String("reason", pt.Reason),
				logger.Float64("avg_spread_pct", avg),
				logger.Float64("duration_sec", duration),
				logger.Int("detection_count", pt.DetectionCount),
			)
		}
	}
}

// Chain auto-disable / enable

func (ca *ChainAnalytics) evaluationLoop() {
	defer ca.wg.Done()

	ticker := time.NewTicker(ca.evalInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ca.ctx.Done():
			return
		case <-ticker.C:
			actions := ca.EvaluateChains()
			ca.applyActions(actions)
			ca.cleanupPhantoms()
		}
	}
}

// EvaluateChains analyzes all chain metrics and returns recommended actions
func (ca *ChainAnalytics) EvaluateChains() []ChainAction {
	ca.mu.RLock()
	defer ca.mu.RUnlock()

	var actions []ChainAction
	now := time.Now()

	for chain, cm := range ca.chains {
		if !cm.IsEnabled {
			// Check if disabled chain should be probed
			if !cm.DisabledAt.IsZero() && now.Sub(cm.DisabledAt) > time.Duration(ca.probeIntervalMinutes)*time.Minute {
				actions = append(actions, ChainAction{
					Type:   ChainActionEnable,
					Chain:  chain,
					Reason: "probe after disable timeout",
				})
			}
			continue
		}

		sinceLastOpp := now.Sub(cm.LastOpportunityAt)

		// Warn: no opportunities for 30 min
		if sinceLastOpp > time.Duration(ca.noOppWarnMinutes)*time.Minute && cm.TotalOpportunities > 0 {
			actions = append(actions, ChainAction{
				Type:   ChainActionWarn,
				Chain:  chain,
				Reason: fmt.Sprintf("no opportunities for %d minutes", int(sinceLastOpp.Minutes())),
			})
		}

		// Disable: no opportunities for 2 hours
		if sinceLastOpp > time.Duration(ca.noOppDisableMinutes)*time.Minute && cm.TotalOpportunities > 0 {
			actions = append(actions, ChainAction{
				Type:   ChainActionDisable,
				Chain:  chain,
				Reason: fmt.Sprintf("no opportunities for %d minutes", int(sinceLastOpp.Minutes())),
			})
			continue
		}

		// Disable: consecutive execution failures
		if cm.ConsecutiveFailures >= ca.maxConsecFailures {
			actions = append(actions, ChainAction{
				Type:   ChainActionDisable,
				Chain:  chain,
				Reason: fmt.Sprintf("%d consecutive execution failures", cm.ConsecutiveFailures),
			})
			continue
		}

		// Disable: only phantom opportunities (after sufficient data)
		if cm.TotalOpportunities > 20 && cm.RealOpportunities == 0 {
			actions = append(actions, ChainAction{
				Type:   ChainActionDisable,
				Chain:  chain,
				Reason: "all opportunities are phantom",
			})
		}
	}

	return actions
}

func (ca *ChainAnalytics) applyActions(actions []ChainAction) {
	if len(actions) == 0 {
		return
	}

	ca.mu.Lock()
	defer ca.mu.Unlock()

	for _, action := range actions {
		cm, ok := ca.chains[action.Chain]
		if !ok {
			continue
		}

		switch action.Type {
		case ChainActionDisable:
			if cm.IsEnabled {
				cm.IsEnabled = false
				cm.DisabledReason = action.Reason
				cm.DisabledAt = time.Now()

				logger.Warn("Chain auto-disabled by analytics",
					logger.String("chain", action.Chain),
					logger.String("reason", action.Reason),
					logger.Int64("total_opportunities", cm.TotalOpportunities),
					logger.Int64("real_opportunities", cm.RealOpportunities),
					logger.Int64("phantom_opportunities", cm.PhantomOpportunities),
				)

				// Notify brain to update user flags (remove chain)
				if ca.brain != nil {
					go ca.notifyChainDisabled(action.Chain)
				}
			}

		case ChainActionEnable:
			if !cm.IsEnabled {
				cm.IsEnabled = true
				cm.DisabledReason = ""
				cm.DisabledAt = time.Time{}
				cm.ConsecutiveFailures = 0

				logger.Info("Chain re-enabled by analytics",
					logger.String("chain", action.Chain),
					logger.String("reason", action.Reason),
				)

				if ca.brain != nil {
					go ca.notifyChainEnabled(action.Chain)
				}
			}

		case ChainActionWarn:
			logger.Warn("Chain analytics warning",
				logger.String("chain", action.Chain),
				logger.String("reason", action.Reason),
			)
		}
	}
}

func (ca *ChainAnalytics) notifyChainDisabled(chain string) {
	if ca.brain == nil {
		return
	}
	flags := ca.brain.GetUserFlags()
	newAllowed := make([]string, 0, len(flags.AllowedChains))
	for _, c := range flags.AllowedChains {
		if c != chain {
			newAllowed = append(newAllowed, c)
		}
	}
	flags.AllowedChains = newAllowed
	ca.brain.UpdateUserFlags(flags)
}

func (ca *ChainAnalytics) notifyChainEnabled(chain string) {
	if ca.brain == nil {
		return
	}
	flags := ca.brain.GetUserFlags()
	// Check if already in list
	for _, c := range flags.AllowedChains {
		if c == chain {
			return
		}
	}
	flags.AllowedChains = append(flags.AllowedChains, chain)
	ca.brain.UpdateUserFlags(flags)
}

func (ca *ChainAnalytics) cleanupPhantoms() {
	ca.mu.Lock()
	defer ca.mu.Unlock()

	now := time.Now()
	for key, pt := range ca.phantoms {
		// Remove phantom trackers that haven't been seen for 10 minutes
		if now.Sub(pt.LastSeen) > 10*time.Minute {
			delete(ca.phantoms, key)
		}
	}
}

// Query methods (for API)

// GetChainRanking returns all chains sorted by score (best first)
func (ca *ChainAnalytics) GetChainRanking() []*ChainMetrics {
	ca.mu.RLock()
	defer ca.mu.RUnlock()

	result := make([]*ChainMetrics, 0, len(ca.chains))
	for _, cm := range ca.chains {
		// Make a copy to avoid race
		cmCopy := *cm
		result = append(result, &cmCopy)
	}

	// Sort by score (real opportunities ratio * success rate)
	// Simple sort since we'll have at most ~40 chains
	for i := 0; i < len(result); i++ {
		for j := i + 1; j < len(result); j++ {
			scoreI := ca.chainSortScore(result[i])
			scoreJ := ca.chainSortScore(result[j])
			if scoreJ > scoreI {
				result[i], result[j] = result[j], result[i]
			}
		}
	}

	return result
}

func (ca *ChainAnalytics) chainSortScore(cm *ChainMetrics) float64 {
	if cm.TotalOpportunities == 0 {
		return 0
	}
	realRatio := float64(cm.RealOpportunities) / float64(cm.TotalOpportunities)
	return realRatio * (cm.SuccessRate + 0.1) * float64(cm.RealOpportunities)
}

// GetRecommendations returns brain recommendations for all chains
func (ca *ChainAnalytics) GetRecommendations() []Recommendation {
	ca.mu.RLock()
	defer ca.mu.RUnlock()

	var recs []Recommendation

	for chain, cm := range ca.chains {
		rec := Recommendation{
			Chain: chain,
		}

		if !cm.IsEnabled {
			rec.Action = "disabled"
			rec.Reason = cm.DisabledReason
			rec.Score = 0
		} else if cm.TotalOpportunities == 0 {
			rec.Action = "watch"
			rec.Reason = "no opportunities detected yet"
			rec.Score = 0.3
		} else if cm.RealOpportunities == 0 {
			rec.Action = "disable"
			rec.Reason = "all opportunities are phantom"
			rec.Score = 0.9
		} else {
			realRatio := float64(cm.RealOpportunities) / float64(cm.TotalOpportunities)
			if realRatio < 0.1 {
				rec.Action = "disable"
				rec.Reason = fmt.Sprintf("only %.1f%% real opportunities", realRatio*100)
				rec.Score = 0.8
			} else if realRatio < 0.5 {
				rec.Action = "watch"
				rec.Reason = fmt.Sprintf("%.1f%% real, avg duration %.1fs", realRatio*100, cm.AvgDurationSec)
				rec.Score = 0.5
			} else {
				rec.Action = "enable"
				rec.Reason = fmt.Sprintf("%.1f%% real, %.1f%% success, avg %.1fs",
					realRatio*100, cm.SuccessRate*100, cm.AvgDurationSec)
				rec.Score = 0.2
			}
		}

		recs = append(recs, rec)
	}

	return recs
}

// GetPhantoms returns all current phantom opportunities
func (ca *ChainAnalytics) GetPhantoms() []*PhantomTracker {
	ca.mu.RLock()
	defer ca.mu.RUnlock()

	var result []*PhantomTracker
	for _, pt := range ca.phantoms {
		if pt.IsPhantom {
			ptCopy := *pt
			result = append(result, &ptCopy)
		}
	}
	return result
}

// GetChainMetrics returns metrics for a specific chain
func (ca *ChainAnalytics) GetChainMetrics(chain string) *ChainMetrics {
	ca.mu.RLock()
	defer ca.mu.RUnlock()

	cm, ok := ca.chains[chain]
	if !ok {
		return nil
	}
	cmCopy := *cm
	return &cmCopy
}

// GetStats returns overall analytics statistics
func (ca *ChainAnalytics) GetStats() map[string]interface{} {
	ca.mu.RLock()
	defer ca.mu.RUnlock()

	enabledChains := 0
	disabledChains := 0
	totalOpps := int64(0)
	totalReal := int64(0)
	totalPhantom := int64(0)

	for _, cm := range ca.chains {
		if cm.IsEnabled {
			enabledChains++
		} else {
			disabledChains++
		}
		totalOpps += cm.TotalOpportunities
		totalReal += cm.RealOpportunities
		totalPhantom += cm.PhantomOpportunities
	}

	return map[string]interface{}{
		"total_chains":          len(ca.chains),
		"enabled_chains":        enabledChains,
		"disabled_chains":       disabledChains,
		"total_dexes":           len(ca.dexes),
		"total_pairs":           len(ca.pairs),
		"active_phantoms":       len(ca.phantoms),
		"total_opportunities":   totalOpps,
		"real_opportunities":    totalReal,
		"phantom_opportunities": totalPhantom,
	}
}

// Internal helpers

func (ca *ChainAnalytics) getOrCreateChain(chain string) *ChainMetrics {
	cm, ok := ca.chains[chain]
	if !ok {
		cm = &ChainMetrics{
			Chain:     chain,
			IsEnabled: true,
		}
		ca.chains[chain] = cm
	}
	return cm
}

func (ca *ChainAnalytics) getOrCreateDEX(key, chain, dex string) *DEXMetrics {
	dm, ok := ca.dexes[key]
	if !ok {
		dm = &DEXMetrics{
			Chain: chain,
			DEX:   dex,
		}
		ca.dexes[key] = dm
	}
	return dm
}

func (ca *ChainAnalytics) getOrCreatePair(key, chain, token0, token1 string) *PairMetrics {
	pm, ok := ca.pairs[key]
	if !ok {
		pm = &PairMetrics{
			Chain:  chain,
			Token0: token0,
			Token1: token1,
		}
		ca.pairs[key] = pm
	}
	return pm
}

// appendSample appends to a ring buffer of max size maxLen
func appendSample(samples []float64, value float64, maxLen int) []float64 {
	if len(samples) >= maxLen {
		samples = samples[1:]
	}
	return append(samples, value)
}

// averageSamples computes the mean of a float64 slice
func averageSamples(samples []float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	sum := 0.0
	for _, s := range samples {
		sum += s
	}
	return sum / float64(len(samples))
}
