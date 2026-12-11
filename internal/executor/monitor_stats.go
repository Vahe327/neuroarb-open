package executor

import (
	"sync"
	"time"
)

// ExecutionMonitorData is the top-level WS payload for execution_monitor messages.
type ExecutionMonitorData struct {
	Chains       map[string]*ChainMonitorStats `json:"chains"`
	Timestamp    string                        `json:"timestamp"`
	DetectorOpps map[string]int                `json:"detector_opps,omitempty"` // active detector opportunities per chain
}

// ChainMonitorStats holds all monitor data for a single chain.
type ChainMonitorStats struct {
	Chain     string `json:"chain"`
	Enabled   bool   `json:"enabled"`
	BlockNum  uint64 `json:"block_num"`
	Timestamp string `json:"timestamp"`

	// Scan stats
	TotalScans     uint64 `json:"total_scans"`
	ScanDurationMs int64  `json:"scan_duration_ms"`

	// Graph stats
	RoutesTotal int `json:"routes_total"`
	PoolsActive int `json:"pools_active"`
	PoolsTotal  int `json:"pools_total"`

	// Rejection breakdown from graph diagnostics
	Rejections map[string]int64 `json:"rejections"`

	// Opportunity stats (graph scanner)
	TotalOppsFound uint64 `json:"total_opps_found"`
	TotalExecuted  uint64 `json:"total_executed"`
	TotalReverts   uint64 `json:"total_reverts"`
	TotalProfit    string `json:"total_profit"`

	// Detector pipeline stats
	DetectorReceived        uint64 `json:"detector_received"`
	DetectorPreflightReject uint64 `json:"detector_preflight_reject"`
	DetectorSimFail         uint64 `json:"detector_sim_fail"`
	DetectorExecuted        uint64 `json:"detector_executed"`

	// Timing (last cycle, ms)
	Timing *MonitorCycleTiming `json:"timing,omitempty"`

	// Mempool (BSC only)
	Mempool *MonitorMempoolStats `json:"mempool,omitempty"`

	// Blacklist stats
	Blacklist MonitorBlacklistStats `json:"blacklist"`

	// Recent events (last 20)
	RecentEvents []MonitorEvent `json:"recent_events"`
}

// MonitorCycleTiming holds per-pipeline stage durations in milliseconds.
type MonitorCycleTiming struct {
	BlockToScanMs int64 `json:"block_to_scan_ms"`
	ScanMs        int64 `json:"scan_ms"`
	RouteMs       int64 `json:"route_ms"`
	SimMs         int64 `json:"sim_ms"`
	ExecMs        int64 `json:"exec_ms"`
	TotalMs       int64 `json:"total_ms"`
}

// MonitorMempoolStats holds BSC mempool scanner statistics.
type MonitorMempoolStats struct {
	TotalPending uint64 `json:"total_pending"`
	TotalMatched uint64 `json:"total_matched"`
	TotalScanned uint64 `json:"total_scanned"`
}

// MonitorBlacklistStats holds blacklist counts.
type MonitorBlacklistStats struct {
	TempCount        int `json:"temp_count"`
	PermCount        int `json:"perm_count"`
	DeactivatedPools int `json:"deactivated_pools"`
}

// MonitorEvent represents a single event in the execution timeline.
type MonitorEvent struct {
	Time      string `json:"time"`
	Type      string `json:"type"` // opp_found, sim_pass, sim_fail, exec_revert, blacklisted, tx_sent
	Chain     string `json:"chain"`
	Route     string `json:"route,omitempty"`
	ProfitUSD string `json:"profit_usd,omitempty"`
	Reason    string `json:"reason,omitempty"`
	BlockNum  uint64 `json:"block_num,omitempty"`

	// Extended fields for richer UI display
	OppCount      int    `json:"opp_count,omitempty"`       // total opportunities found (opp_found)
	Pipeline      string `json:"pipeline,omitempty"`        // block_scan, event_scan, detector, mempool
	FlashSource   string `json:"flash_source,omitempty"`    // aave_v3, pcs_v3, dodo, balancer
	FlashToken    string `json:"flash_token,omitempty"`     // WBNB, USDT, etc.
	FlashAmountUI string `json:"flash_amount_ui,omitempty"` // human-readable flash amount
	GasCostUSD    string `json:"gas_cost_usd,omitempty"`
	SimProfitUSD  string `json:"sim_profit_usd,omitempty"` // eth_call simulated profit
	NetProfitUSD  string `json:"net_profit_usd,omitempty"` // profit after gas
	TxHash        string `json:"tx_hash,omitempty"`
	Hops          int    `json:"hops,omitempty"`     // number of swap hops
	DexList       string `json:"dex_list,omitempty"` // "PCS_V2,MDEX,PCS_V3"
}

// monitorEventBuffer is a fixed-size ring buffer for MonitorEvent.
type monitorEventBuffer struct {
	mu     sync.Mutex
	events [20]MonitorEvent
	idx    int
	count  int
}

func (b *monitorEventBuffer) Add(evt MonitorEvent) {
	b.mu.Lock()
	b.events[b.idx] = evt
	b.idx = (b.idx + 1) % len(b.events)
	if b.count < len(b.events) {
		b.count++
	}
	b.mu.Unlock()
}

func (b *monitorEventBuffer) GetAll() []MonitorEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.count == 0 {
		return nil
	}
	result := make([]MonitorEvent, b.count)
	if b.count < len(b.events) {
		copy(result, b.events[:b.count])
	} else {
		// Ring buffer is full — read from oldest to newest
		start := b.idx // oldest is at current write position
		for i := 0; i < len(b.events); i++ {
			result[i] = b.events[(start+i)%len(b.events)]
		}
	}
	return result
}

// OnchainEvalEvent represents an on-chain simulation/execution evaluation result.
// Broadcast via WS "onchain_eval" event for frontend correlation with detector opportunities.
type OnchainEvalEvent struct {
	Time           string `json:"time"`
	Chain          string `json:"chain"`                    // "bsc", "avalanche", "sonic"
	Route          string `json:"route"`                    // "WBNB->USDT->WBNB"
	RouteAddresses string `json:"routeAddresses,omitempty"` // "0xbb4C->0x55d3->0xbb4C"
	Status         string `json:"status"`                   // "sim_pass","sim_fail","exec_revert","tx_sent","phantom","cooldown"
	Reason         string `json:"reason,omitempty"`         // failure reason
	BlockNum       uint64 `json:"blockNum"`
	GraphProfitUSD string `json:"graphProfitUsd,omitempty"` // Go-calculated profit
	SimProfitUSD   string `json:"simProfitUsd,omitempty"`   // eth_call sim profit
	GasCostUSD     string `json:"gasCostUsd,omitempty"`     // gas cost estimate
	NetProfitUSD   string `json:"netProfitUsd,omitempty"`   // sim - gas
	MinProfitUSD   string `json:"minProfitUsd,omitempty"`   // threshold used
	FlashSource    string `json:"flashSource,omitempty"`    // "aave_v3", "balancer", etc.
	FlashToken     string `json:"flashToken,omitempty"`     // token symbol
	FlashAmountUSD string `json:"flashAmountUsd,omitempty"`
	Pipeline       string `json:"pipeline"` // "block_scan","event_scan","detector","mempool"
	SimDurationMs  int64  `json:"simDurationMs,omitempty"`
}

// OnchainEvalProvider provides a channel of on-chain evaluation events.
type OnchainEvalProvider interface {
	OnchainEvalChan() <-chan OnchainEvalEvent
}

// emitEval sends an OnchainEvalEvent to a channel non-blocking.
func emitEval(ch chan OnchainEvalEvent, evt OnchainEvalEvent) {
	if ch == nil {
		return
	}
	select {
	case ch <- evt:
	default:
		// Channel full — don't block execution pipeline
	}
}

// MonitorCollector aggregates stats from multiple chain executors.
type MonitorCollector struct {
	avalanche AvalancheMonitorSource
	bsc       BSCMonitorSource
	sonic     SonicMonitorSource
}

// AvalancheMonitorSource interface for Avalanche executor monitor data.
type AvalancheMonitorSource interface {
	GetMonitorStats() *ChainMonitorStats
}

// BSCMonitorSource interface for BSC executor monitor data.
type BSCMonitorSource interface {
	GetMonitorStats() *ChainMonitorStats
}

// SonicMonitorSource interface for Sonic executor monitor data.
type SonicMonitorSource interface {
	GetMonitorStats() *ChainMonitorStats
}

// NewMonitorCollector creates a new collector with optional chain sources.
func NewMonitorCollector(avalanche AvalancheMonitorSource, bsc BSCMonitorSource, sonic SonicMonitorSource) *MonitorCollector {
	return &MonitorCollector{avalanche: avalanche, bsc: bsc, sonic: sonic}
}

// StartEvalFanIn merges on-chain eval channels from all chain executors into one.
func (mc *MonitorCollector) StartEvalFanIn(providers ...OnchainEvalProvider) <-chan OnchainEvalEvent {
	merged := make(chan OnchainEvalEvent, 200)
	for _, p := range providers {
		if p == nil {
			continue
		}
		ch := p.OnchainEvalChan()
		go func(src <-chan OnchainEvalEvent) {
			for evt := range src {
				select {
				case merged <- evt:
				default: // drop if full
				}
			}
		}(ch)
	}
	return merged
}

// GetExecutionMonitorData collects stats from all chains.
func (mc *MonitorCollector) GetExecutionMonitorData() interface{} {
	data := &ExecutionMonitorData{
		Chains:    make(map[string]*ChainMonitorStats),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if mc.avalanche != nil {
		if stats := mc.avalanche.GetMonitorStats(); stats != nil {
			data.Chains["avalanche"] = stats
		}
	}
	if mc.bsc != nil {
		if stats := mc.bsc.GetMonitorStats(); stats != nil {
			data.Chains["bsc"] = stats
		}
	}
	if mc.sonic != nil {
		if stats := mc.sonic.GetMonitorStats(); stats != nil {
			data.Chains["sonic"] = stats
		}
	}
	return data
}
