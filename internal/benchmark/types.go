package benchmark

import "time"

// CycleMeasurement captures timing for a single detection+execution cycle.
// All time fields are wall-clock timestamps; durations are derived.
type CycleMeasurement struct {
	// Source identifies the pipeline: "dex_dex" or "cex_dex"
	Source string

	// Block info
	BlockNumber   uint64
	BlockReceived time.Time // When the price update / block was received

	// Scan phase: enumerate pools / detect spreads
	ScanStart  time.Time
	ScanEnd    time.Time
	ScanPools  int // Number of pools / spreads scanned
	CacheHits  int // Reserves from event cache (OPT-2)
	RPCScanned int // Reserves via RPC eth_call

	// Route phase: pick best opportunity
	RouteStart      time.Time
	RouteEnd        time.Time
	RoutesChecked   int // Number of routes evaluated
	ProfitableFound int // 0 or 1

	// Simulation phase (eth_call / sandbox)
	SimStart time.Time
	SimEnd   time.Time
	SimOK    bool

	// Prefetch phase (nonce/gas/baseFee in parallel with sim)
	PrefetchStart time.Time
	PrefetchEnd   time.Time

	// Transaction build
	TxBuildStart time.Time
	TxBuildEnd   time.Time

	// Transaction send + confirmation
	TxSendStart time.Time
	TxSendEnd   time.Time
	TxConfirmed time.Time
	TxSuccess   bool
	TxHash      string

	// CEX feed latency (cex_dex only): how old is the Binance event
	CEXEventTimeMs int64 // Binance server timestamp (unix ms); 0 if N/A
}

// ScanDuration returns scan phase duration.
func (m *CycleMeasurement) ScanDuration() time.Duration {
	if m.ScanEnd.IsZero() || m.ScanStart.IsZero() {
		return 0
	}
	return m.ScanEnd.Sub(m.ScanStart)
}

// RouteDuration returns route selection phase duration.
func (m *CycleMeasurement) RouteDuration() time.Duration {
	if m.RouteEnd.IsZero() || m.RouteStart.IsZero() {
		return 0
	}
	return m.RouteEnd.Sub(m.RouteStart)
}

// SimDuration returns simulation phase duration.
func (m *CycleMeasurement) SimDuration() time.Duration {
	if m.SimEnd.IsZero() || m.SimStart.IsZero() {
		return 0
	}
	return m.SimEnd.Sub(m.SimStart)
}

// PrefetchDuration returns prefetch phase duration.
func (m *CycleMeasurement) PrefetchDuration() time.Duration {
	if m.PrefetchEnd.IsZero() || m.PrefetchStart.IsZero() {
		return 0
	}
	return m.PrefetchEnd.Sub(m.PrefetchStart)
}

// TxBuildDuration returns tx build duration.
func (m *CycleMeasurement) TxBuildDuration() time.Duration {
	if m.TxBuildEnd.IsZero() || m.TxBuildStart.IsZero() {
		return 0
	}
	return m.TxBuildEnd.Sub(m.TxBuildStart)
}

// TxSendDuration returns tx send duration.
func (m *CycleMeasurement) TxSendDuration() time.Duration {
	if m.TxSendEnd.IsZero() || m.TxSendStart.IsZero() {
		return 0
	}
	return m.TxSendEnd.Sub(m.TxSendStart)
}

// TxConfirmDuration returns time from send to confirmation.
func (m *CycleMeasurement) TxConfirmDuration() time.Duration {
	if m.TxConfirmed.IsZero() || m.TxSendStart.IsZero() {
		return 0
	}
	return m.TxConfirmed.Sub(m.TxSendStart)
}

// TotalDuration returns total time from block received to last event.
func (m *CycleMeasurement) TotalDuration() time.Duration {
	start := m.BlockReceived
	if start.IsZero() {
		start = m.ScanStart
	}
	if start.IsZero() {
		return 0
	}

	// Find the latest non-zero timestamp
	end := start
	for _, t := range []time.Time{
		m.ScanEnd, m.RouteEnd, m.SimEnd,
		m.PrefetchEnd, m.TxBuildEnd, m.TxSendEnd, m.TxConfirmed,
	} {
		if t.After(end) {
			end = t
		}
	}
	return end.Sub(start)
}

// CEXLatency returns how old the Binance event was when block was received.
// Returns 0 if CEXEventTimeMs is not set.
func (m *CycleMeasurement) CEXLatency() time.Duration {
	if m.CEXEventTimeMs <= 0 || m.BlockReceived.IsZero() {
		return 0
	}
	binanceTime := time.UnixMilli(m.CEXEventTimeMs)
	return m.BlockReceived.Sub(binanceTime)
}
