package benchmark

import (
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	// maxHistory is the number of recent measurements kept per source.
	maxHistory = 500
)

// Tracker collects CycleMeasurement samples and computes aggregate stats.
// Thread-safe: multiple goroutines can call Record concurrently.
type Tracker struct {
	mu      sync.RWMutex
	history map[string][]CycleMeasurement // source -> ring buffer
	idx     map[string]int                // source -> next write index
	counts  map[string]int64              // source -> total measurements recorded
}

// NewTracker creates a new benchmark tracker.
func NewTracker() *Tracker {
	return &Tracker{
		history: make(map[string][]CycleMeasurement),
		idx:     make(map[string]int),
		counts:  make(map[string]int64),
	}
}

// Record stores a measurement. Overwrites oldest when maxHistory is reached.
func (t *Tracker) Record(m CycleMeasurement) {
	src := m.Source
	if src == "" {
		src = "unknown"
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.counts[src]++

	buf := t.history[src]
	if len(buf) < maxHistory {
		t.history[src] = append(buf, m)
		return
	}

	// Ring buffer overwrite
	idx := t.idx[src]
	t.history[src][idx] = m
	t.idx[src] = (idx + 1) % maxHistory
}

// Stats holds aggregate benchmark statistics for one source.
type Stats struct {
	Source      string `json:"source"`
	TotalCycles int64  `json:"total_cycles"`
	WindowSize  int    `json:"window_size"` // Number of samples in the current window

	AvgScanMs    float64 `json:"avg_scan_ms"`
	P50ScanMs    float64 `json:"p50_scan_ms"`
	P99ScanMs    float64 `json:"p99_scan_ms"`
	MaxScanMs    float64 `json:"max_scan_ms"`
	AvgScanPools float64 `json:"avg_scan_pools"`

	AvgRouteMs float64 `json:"avg_route_ms"`
	P50RouteMs float64 `json:"p50_route_ms"`
	P99RouteMs float64 `json:"p99_route_ms"`

	AvgSimMs float64 `json:"avg_sim_ms"`
	P50SimMs float64 `json:"p50_sim_ms"`
	P99SimMs float64 `json:"p99_sim_ms"`
	SimCount int     `json:"sim_count"` // How many had a simulation phase
	SimOKPct float64 `json:"sim_ok_pct"`

	AvgTxSendMs    float64 `json:"avg_tx_send_ms"`
	AvgTxConfirmMs float64 `json:"avg_tx_confirm_ms"`
	TxCount        int     `json:"tx_count"` // How many had a tx phase
	TxSuccessPct   float64 `json:"tx_success_pct"`

	AvgTotalMs float64 `json:"avg_total_ms"`
	P50TotalMs float64 `json:"p50_total_ms"`
	P99TotalMs float64 `json:"p99_total_ms"`

	// CEX-DEX specific
	AvgCEXLatencyMs float64 `json:"avg_cex_latency_ms,omitempty"`
	P50CEXLatencyMs float64 `json:"p50_cex_latency_ms,omitempty"`
	P99CEXLatencyMs float64 `json:"p99_cex_latency_ms,omitempty"`

	ProfitableRate float64 `json:"profitable_rate"` // Fraction of cycles that found a profitable opportunity

	LastCycleAt string `json:"last_cycle_at,omitempty"` // RFC3339
}

// GetStats returns stats for all sources.
func (t *Tracker) GetStats() map[string]*Stats {
	t.mu.RLock()
	defer t.mu.RUnlock()

	result := make(map[string]*Stats, len(t.history))
	for src, buf := range t.history {
		result[src] = t.computeStats(src, buf)
	}
	return result
}

// GetStatsForSource returns stats for a specific source.
func (t *Tracker) GetStatsForSource(source string) *Stats {
	t.mu.RLock()
	defer t.mu.RUnlock()

	buf, ok := t.history[source]
	if !ok {
		return nil
	}
	return t.computeStats(source, buf)
}

// computeStats computes aggregate stats from a buffer of measurements.
// Caller must hold at least a read lock.
func (t *Tracker) computeStats(source string, buf []CycleMeasurement) *Stats {
	n := len(buf)
	if n == 0 {
		return &Stats{Source: source}
	}

	s := &Stats{
		Source:      source,
		TotalCycles: t.counts[source],
		WindowSize:  n,
	}

	// Collect durations into slices for percentile computation
	scanDurs := make([]float64, 0, n)
	routeDurs := make([]float64, 0, n)
	simDurs := make([]float64, 0, n)
	txSendDurs := make([]float64, 0, n)
	txConfirmDurs := make([]float64, 0, n)
	totalDurs := make([]float64, 0, n)
	cexLatencies := make([]float64, 0, n)

	var scanPoolSum int64
	var profitableCount int
	var simOKCount int
	var txSuccessCount int
	var lastCycle time.Time

	for _, m := range buf {
		// Track last cycle
		if m.BlockReceived.After(lastCycle) {
			lastCycle = m.BlockReceived
		}

		// Scan
		if sd := m.ScanDuration(); sd > 0 {
			ms := float64(sd) / float64(time.Millisecond)
			scanDurs = append(scanDurs, ms)
		}
		scanPoolSum += int64(m.ScanPools)

		// Route
		if rd := m.RouteDuration(); rd > 0 {
			ms := float64(rd) / float64(time.Millisecond)
			routeDurs = append(routeDurs, ms)
		}

		if m.ProfitableFound > 0 {
			profitableCount++
		}

		// Sim
		if sd := m.SimDuration(); sd > 0 {
			ms := float64(sd) / float64(time.Millisecond)
			simDurs = append(simDurs, ms)
			if m.SimOK {
				simOKCount++
			}
		}

		// Tx
		if td := m.TxSendDuration(); td > 0 {
			ms := float64(td) / float64(time.Millisecond)
			txSendDurs = append(txSendDurs, ms)
		}
		if cd := m.TxConfirmDuration(); cd > 0 {
			ms := float64(cd) / float64(time.Millisecond)
			txConfirmDurs = append(txConfirmDurs, ms)
			if m.TxSuccess {
				txSuccessCount++
			}
		}

		// Total
		if td := m.TotalDuration(); td > 0 {
			ms := float64(td) / float64(time.Millisecond)
			totalDurs = append(totalDurs, ms)
		}

		// CEX latency
		if cl := m.CEXLatency(); cl > 0 {
			ms := float64(cl) / float64(time.Millisecond)
			cexLatencies = append(cexLatencies, ms)
		}
	}

	// Averages + percentiles
	s.AvgScanMs, s.P50ScanMs, s.P99ScanMs, s.MaxScanMs = avgP50P99Max(scanDurs)
	s.AvgRouteMs, s.P50RouteMs, s.P99RouteMs, _ = avgP50P99Max(routeDurs)
	s.AvgSimMs, s.P50SimMs, s.P99SimMs, _ = avgP50P99Max(simDurs)
	s.AvgTxSendMs, _, _, _ = avgP50P99Max(txSendDurs)
	s.AvgTxConfirmMs, _, _, _ = avgP50P99Max(txConfirmDurs)
	s.AvgTotalMs, s.P50TotalMs, s.P99TotalMs, _ = avgP50P99Max(totalDurs)
	s.AvgCEXLatencyMs, s.P50CEXLatencyMs, s.P99CEXLatencyMs, _ = avgP50P99Max(cexLatencies)

	if n > 0 {
		s.AvgScanPools = float64(scanPoolSum) / float64(n)
		s.ProfitableRate = float64(profitableCount) / float64(n)
	}

	s.SimCount = len(simDurs)
	if s.SimCount > 0 {
		s.SimOKPct = float64(simOKCount) / float64(s.SimCount) * 100.0
	}

	s.TxCount = len(txConfirmDurs)
	if s.TxCount > 0 {
		s.TxSuccessPct = float64(txSuccessCount) / float64(s.TxCount) * 100.0
	}

	if !lastCycle.IsZero() {
		s.LastCycleAt = lastCycle.Format(time.RFC3339)
	}

	return s
}

// avgP50P99Max returns average, p50, p99, and max from a sorted slice.
// Input slice is sorted in place.
func avgP50P99Max(vals []float64) (avg, p50, p99, max float64) {
	n := len(vals)
	if n == 0 {
		return 0, 0, 0, 0
	}

	// Sort for percentiles
	sortFloat64s(vals)

	var sum float64
	for _, v := range vals {
		sum += v
	}
	avg = sum / float64(n)
	p50 = vals[n/2]
	p99Idx := int(float64(n) * 0.99)
	if p99Idx >= n {
		p99Idx = n - 1
	}
	p99 = vals[p99Idx]
	max = vals[n-1]
	return
}

// LogStats logs current benchmark statistics to the provided zap logger.
// Intended to be called periodically (e.g. every 5 minutes).
func (t *Tracker) LogStats(lgr *zap.Logger) {
	stats := t.GetStats()
	if len(stats) == 0 {
		return
	}

	for _, s := range stats {
		if s.TotalCycles == 0 {
			continue
		}

		fields := []zap.Field{
			zap.String("source", s.Source),
			zap.Int64("total_cycles", s.TotalCycles),
			zap.Int("window", s.WindowSize),
			zap.String("scan_avg", fmt.Sprintf("%.2fms", s.AvgScanMs)),
			zap.String("scan_p50", fmt.Sprintf("%.2fms", s.P50ScanMs)),
			zap.String("scan_p99", fmt.Sprintf("%.2fms", s.P99ScanMs)),
			zap.String("route_avg", fmt.Sprintf("%.2fms", s.AvgRouteMs)),
			zap.String("total_avg", fmt.Sprintf("%.2fms", s.AvgTotalMs)),
			zap.String("total_p99", fmt.Sprintf("%.2fms", s.P99TotalMs)),
			zap.String("profitable", fmt.Sprintf("%.1f%%", s.ProfitableRate*100)),
		}

		if s.SimCount > 0 {
			fields = append(fields,
				zap.String("sim_avg", fmt.Sprintf("%.2fms", s.AvgSimMs)),
				zap.String("sim_ok", fmt.Sprintf("%.1f%%", s.SimOKPct)),
			)
		}

		if s.TxCount > 0 {
			fields = append(fields,
				zap.String("tx_send_avg", fmt.Sprintf("%.2fms", s.AvgTxSendMs)),
				zap.String("tx_success", fmt.Sprintf("%.1f%%", s.TxSuccessPct)),
			)
		}

		if s.AvgCEXLatencyMs > 0 {
			fields = append(fields,
				zap.String("cex_latency_avg", fmt.Sprintf("%.2fms", s.AvgCEXLatencyMs)),
				zap.String("cex_latency_p99", fmt.Sprintf("%.2fms", s.P99CEXLatencyMs)),
			)
		}

		lgr.Info("Benchmark stats", fields...)
	}
}

// sortFloat64s sorts a float64 slice using insertion sort (good for small N < 1000).
func sortFloat64s(a []float64) {
	for i := 1; i < len(a); i++ {
		key := a[i]
		j := i - 1
		for j >= 0 && a[j] > key {
			a[j+1] = a[j]
			j--
		}
		a[j+1] = key
	}
}
