package benchmark

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

//  LATENCY BENCHMARK RUNNER
//
//  Measures real end-to-end latency for on-chain arbitrage execution:
//    Phase 1: ABI encoding (CPU only)
//    Phase 2: scanReserves eth_call (network + contract)
//    Phase 3: simulateRoute eth_call (network + contract)
//    Phase 4: estimateGas for executeWithCheck (full flash loan simulation)
//    Phase 5: prefetchExecutionData (nonce + gasPrice + baseFee in parallel)
//    Phase 6: TX signing (CPU only)
//    Phase 7: TX submission to sequencer (network)
//
//  All phases are measured with nanosecond precision using time.Now().
//  No mocks — real RPC calls to real contracts .

// EVMCaller abstracts the EVM client methods needed for benchmarking.
// Implemented by *evm.EVMClient.
type EVMCaller interface {
	CallContract(ctx context.Context, msg ethereum.CallMsg) ([]byte, error)
	EstimateGas(ctx context.Context, msg ethereum.CallMsg) (uint64, error)
	GetPendingNonce(ctx context.Context, address common.Address) (uint64, error)
	GetGasPrice(ctx context.Context) (*big.Int, error)
	GetBaseFee(ctx context.Context) (*big.Int, error)
	GetGasTipCap(ctx context.Context) (*big.Int, error)
	SendTransaction(ctx context.Context, tx *types.Transaction) (common.Hash, error)
	GetChainID() *big.Int
}

// LatencyConfig configures the benchmark runner.
type LatencyConfig struct {
	// Chain identification
	ChainName string // "arbitrum" or "base"

	// Contract address (ArbitrumFlashBot)
	ContractAddr common.Address

	// EVM client (must be connected)
	Client EVMCaller

	// Wallet address for nonce/gas queries (can be zero if not testing TX send)
	WalletAddr common.Address

	// Test parameters
	PoolIndices  []uint64 // Pool indices to scan (use real registered pools)
	Iterations   int      // Number of iterations per phase (default 10)
	WarmupRounds int      // Number of warmup rounds before measurement (default 3)

	// Flash loan test params (for estimateGas phase)
	FlashToken  common.Address // e.g., USDC
	FlashAmount *big.Int       // e.g., 1000 USDC (1000e6)
	SwapSteps   []BenchSwapStep
}

// BenchSwapStep represents a swap step for benchmarking.
type BenchSwapStep struct {
	PoolIndex    uint64
	ZeroForOne   bool
	AmountOutMin *big.Int
}

// PhaseResult holds timing data for one benchmark phase.
type PhaseResult struct {
	Name    string
	Samples []time.Duration
	Errors  int
	LastErr error
}

// Stats returns avg, p50, p99, min, max for the phase.
func (p *PhaseResult) Stats() (avg, p50, p99, min, max time.Duration) {
	if len(p.Samples) == 0 {
		return 0, 0, 0, 0, 0
	}

	sorted := make([]time.Duration, len(p.Samples))
	copy(sorted, p.Samples)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	var total time.Duration
	for _, s := range sorted {
		total += s
	}

	n := len(sorted)
	avg = total / time.Duration(n)
	p50 = sorted[n/2]
	p99Idx := int(float64(n) * 0.99)
	if p99Idx >= n {
		p99Idx = n - 1
	}
	p99 = sorted[p99Idx]
	min = sorted[0]
	max = sorted[n-1]
	return
}

// LatencyReport contains all benchmark results.
type LatencyReport struct {
	ChainName    string
	ContractAddr string
	Timestamp    time.Time
	Iterations   int
	TotalPools   int

	Phases []*PhaseResult

	// Computed totals
	TotalAvg time.Duration
	TotalP50 time.Duration
	TotalP99 time.Duration
}

// FormatReport returns a human-readable benchmark report.
func (r *LatencyReport) FormatReport() string {
	var sb strings.Builder

	sb.WriteString(fmt.Sprintf("\n╔══════════════════════════════════════════════════════════════════╗\n"))
	sb.WriteString(fmt.Sprintf("║  LATENCY BENCHMARK: %s\n", r.ChainName))
	sb.WriteString(fmt.Sprintf("║  Contract: %s\n", r.ContractAddr))
	sb.WriteString(fmt.Sprintf("║  Time: %s\n", r.Timestamp.Format(time.RFC3339)))
	sb.WriteString(fmt.Sprintf("║  Iterations: %d, Pools: %d\n", r.Iterations, r.TotalPools))
	sb.WriteString(fmt.Sprintf("╠══════════════════════════════════════════════════════════════════╣\n"))

	sb.WriteString(fmt.Sprintf("║  %-30s %8s %8s %8s %8s %8s %5s\n",
		"Phase", "AVG", "P50", "P99", "MIN", "MAX", "ERR"))
	sb.WriteString(fmt.Sprintf("║  %-30s %8s %8s %8s %8s %8s %5s\n",
		"──────────────────────────────", "────────", "────────", "────────", "────────", "────────", "─────"))

	var totalAvg time.Duration
	for _, phase := range r.Phases {
		avg, p50, p99, min, max := phase.Stats()
		totalAvg += avg

		sb.WriteString(fmt.Sprintf("║  %-30s %8s %8s %8s %8s %8s %5d\n",
			phase.Name,
			fmtDur(avg), fmtDur(p50), fmtDur(p99), fmtDur(min), fmtDur(max),
			phase.Errors,
		))
	}

	sb.WriteString(fmt.Sprintf("║  %-30s %8s %8s %8s %8s %8s\n",
		"──────────────────────────────", "────────", "────────", "────────", "────────", "────────"))
	sb.WriteString(fmt.Sprintf("║  %-30s %8s\n", "TOTAL (sum of AVGs)", fmtDur(totalAvg)))
	sb.WriteString(fmt.Sprintf("╚══════════════════════════════════════════════════════════════════╝\n"))

	return sb.String()
}

// fmtDur formats a duration in a compact human-readable way.
func fmtDur(d time.Duration) string {
	if d == 0 {
		return "N/A"
	}
	if d < time.Microsecond {
		return fmt.Sprintf("%dns", d.Nanoseconds())
	}
	if d < time.Millisecond {
		return fmt.Sprintf("%.1fµs", float64(d.Nanoseconds())/1000.0)
	}
	if d < time.Second {
		return fmt.Sprintf("%.2fms", float64(d.Nanoseconds())/1e6)
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

// LatencyRunner executes latency benchmarks against a real EVM chain.
type LatencyRunner struct {
	cfg         LatencyConfig
	contractABI abi.ABI
}

// ParsedFlashBotABI is the pre-parsed ABI. Callers must set this before using LatencyRunner.
// Using a string constant would create a dependency on the executor package.
var ParsedFlashBotABI string

// NewLatencyRunner creates a new benchmark runner.
func NewLatencyRunner(cfg LatencyConfig, abiJSON string) (*LatencyRunner, error) {
	if cfg.Client == nil {
		return nil, fmt.Errorf("EVM client is required")
	}
	if cfg.ContractAddr == (common.Address{}) {
		return nil, fmt.Errorf("contract address is required")
	}
	if cfg.Iterations <= 0 {
		cfg.Iterations = 10
	}
	if cfg.WarmupRounds <= 0 {
		cfg.WarmupRounds = 3
	}
	if len(cfg.PoolIndices) == 0 {
		return nil, fmt.Errorf("at least one pool index is required")
	}

	parsedABI, err := abi.JSON(strings.NewReader(abiJSON))
	if err != nil {
		return nil, fmt.Errorf("parse contract ABI: %w", err)
	}

	return &LatencyRunner{
		cfg:         cfg,
		contractABI: parsedABI,
	}, nil
}

// RunAll executes all benchmark phases and returns a report.
func (r *LatencyRunner) RunAll(ctx context.Context) (*LatencyReport, error) {
	report := &LatencyReport{
		ChainName:    r.cfg.ChainName,
		ContractAddr: r.cfg.ContractAddr.Hex(),
		Timestamp:    time.Now(),
		Iterations:   r.cfg.Iterations,
		TotalPools:   len(r.cfg.PoolIndices),
	}

	// Phase 1: ABI encoding (CPU only)
	phase1 := r.benchABIEncoding(ctx)
	report.Phases = append(report.Phases, phase1)

	// Phase 2: scanReserves eth_call
	phase2 := r.benchScanReserves(ctx)
	report.Phases = append(report.Phases, phase2)

	// Phase 3: simulateRoute eth_call (if swap steps provided)
	if len(r.cfg.SwapSteps) > 0 && r.cfg.FlashAmount != nil {
		phase3 := r.benchSimulateRoute(ctx)
		report.Phases = append(report.Phases, phase3)
	}

	// Phase 4: estimateGas for executeWithCheck (full flash loan)
	if len(r.cfg.SwapSteps) > 0 && r.cfg.FlashAmount != nil && r.cfg.WalletAddr != (common.Address{}) {
		phase4 := r.benchEstimateGas(ctx)
		report.Phases = append(report.Phases, phase4)
	}

	// Phase 5: prefetchExecutionData (parallel nonce/gas/fee)
	if r.cfg.WalletAddr != (common.Address{}) {
		phase5 := r.benchPrefetch(ctx)
		report.Phases = append(report.Phases, phase5)
	}

	// Phase 6: ABI decoding (CPU only — measures decode of scanReserves result)
	phase6 := r.benchABIDecoding(ctx)
	report.Phases = append(report.Phases, phase6)

	// Phase 7: getPoolCount view call (lightest possible RPC — baseline latency)
	phase7 := r.benchGetPoolCount(ctx)
	report.Phases = append(report.Phases, phase7)

	return report, nil
}

//  Phase 1: ABI Encoding (CPU only)

func (r *LatencyRunner) benchABIEncoding(ctx context.Context) *PhaseResult {
	result := &PhaseResult{Name: "1. ABI encode scanReserves"}

	bigIndices := make([]*big.Int, len(r.cfg.PoolIndices))
	for i, idx := range r.cfg.PoolIndices {
		bigIndices[i] = new(big.Int).SetUint64(idx)
	}

	// Warmup
	for i := 0; i < r.cfg.WarmupRounds; i++ {
		_, _ = r.contractABI.Pack("scanReserves", bigIndices)
	}

	// Measure
	for i := 0; i < r.cfg.Iterations; i++ {
		start := time.Now()
		_, err := r.contractABI.Pack("scanReserves", bigIndices)
		elapsed := time.Since(start)

		if err != nil {
			result.Errors++
			result.LastErr = err
			continue
		}
		result.Samples = append(result.Samples, elapsed)
	}

	return result
}

//  Phase 2: scanReserves eth_call (network + contract execution)

func (r *LatencyRunner) benchScanReserves(ctx context.Context) *PhaseResult {
	result := &PhaseResult{Name: "2. scanReserves eth_call"}

	bigIndices := make([]*big.Int, len(r.cfg.PoolIndices))
	for i, idx := range r.cfg.PoolIndices {
		bigIndices[i] = new(big.Int).SetUint64(idx)
	}

	callData, err := r.contractABI.Pack("scanReserves", bigIndices)
	if err != nil {
		result.Errors++
		result.LastErr = fmt.Errorf("pack scanReserves: %w", err)
		return result
	}

	callMsg := ethereum.CallMsg{
		To:   &r.cfg.ContractAddr,
		Data: callData,
	}

	// Warmup
	for i := 0; i < r.cfg.WarmupRounds; i++ {
		warmupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _ = r.cfg.Client.CallContract(warmupCtx, callMsg)
		cancel()
	}

	// Measure
	for i := 0; i < r.cfg.Iterations; i++ {
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)

		start := time.Now()
		_, callErr := r.cfg.Client.CallContract(callCtx, callMsg)
		elapsed := time.Since(start)
		cancel()

		if callErr != nil {
			result.Errors++
			result.LastErr = callErr
			continue
		}
		result.Samples = append(result.Samples, elapsed)
	}

	return result
}

//  Phase 3: simulateRoute eth_call (network + contract swap simulation)

func (r *LatencyRunner) benchSimulateRoute(ctx context.Context) *PhaseResult {
	result := &PhaseResult{Name: "3. simulateRoute eth_call"}

	type abiSwapStep struct {
		PoolIndex    *big.Int `abi:"poolIndex"`
		ZeroForOne   bool     `abi:"zeroForOne"`
		AmountOutMin *big.Int `abi:"amountOutMin"`
	}

	abiSteps := make([]abiSwapStep, len(r.cfg.SwapSteps))
	for i, s := range r.cfg.SwapSteps {
		amtMin := s.AmountOutMin
		if amtMin == nil {
			amtMin = big.NewInt(0)
		}
		abiSteps[i] = abiSwapStep{
			PoolIndex:    new(big.Int).SetUint64(s.PoolIndex),
			ZeroForOne:   s.ZeroForOne,
			AmountOutMin: amtMin,
		}
	}

	callData, err := r.contractABI.Pack("simulateRoute", abiSteps, r.cfg.FlashAmount)
	if err != nil {
		result.Errors++
		result.LastErr = fmt.Errorf("pack simulateRoute: %w", err)
		return result
	}

	callMsg := ethereum.CallMsg{
		To:   &r.cfg.ContractAddr,
		Data: callData,
	}

	// Warmup
	for i := 0; i < r.cfg.WarmupRounds; i++ {
		warmupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _ = r.cfg.Client.CallContract(warmupCtx, callMsg)
		cancel()
	}

	// Measure
	for i := 0; i < r.cfg.Iterations; i++ {
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)

		start := time.Now()
		_, callErr := r.cfg.Client.CallContract(callCtx, callMsg)
		elapsed := time.Since(start)
		cancel()

		if callErr != nil {
			result.Errors++
			result.LastErr = callErr
			continue
		}
		result.Samples = append(result.Samples, elapsed)
	}

	return result
}

//  Phase 4: estimateGas for executeWithCheck (FULL flash loan simulation)

func (r *LatencyRunner) benchEstimateGas(ctx context.Context) *PhaseResult {
	result := &PhaseResult{Name: "4. estimateGas flashLoan TX"}

	type abiSwapStep struct {
		PoolIndex    *big.Int `abi:"poolIndex"`
		ZeroForOne   bool     `abi:"zeroForOne"`
		AmountOutMin *big.Int `abi:"amountOutMin"`
	}
	type abiArbParams struct {
		FlashToken  common.Address `abi:"flashToken"`
		FlashAmount *big.Int       `abi:"flashAmount"`
		Steps       []abiSwapStep  `abi:"steps"`
		MinProfit   *big.Int       `abi:"minProfit"`
		Deadline    *big.Int       `abi:"deadline"`
	}

	abiSteps := make([]abiSwapStep, len(r.cfg.SwapSteps))
	for i, s := range r.cfg.SwapSteps {
		amtMin := s.AmountOutMin
		if amtMin == nil {
			amtMin = big.NewInt(0)
		}
		abiSteps[i] = abiSwapStep{
			PoolIndex:    new(big.Int).SetUint64(s.PoolIndex),
			ZeroForOne:   s.ZeroForOne,
			AmountOutMin: amtMin,
		}
	}

	params := abiArbParams{
		FlashToken:  r.cfg.FlashToken,
		FlashAmount: r.cfg.FlashAmount,
		Steps:       abiSteps,
		MinProfit:   big.NewInt(0), // 0 for benchmark (just measuring latency)
		Deadline:    big.NewInt(time.Now().Add(5 * time.Minute).Unix()),
	}

	callData, err := r.contractABI.Pack("executeWithCheck", params)
	if err != nil {
		result.Errors++
		result.LastErr = fmt.Errorf("pack executeWithCheck: %w", err)
		return result
	}

	callMsg := ethereum.CallMsg{
		From: r.cfg.WalletAddr,
		To:   &r.cfg.ContractAddr,
		Data: callData,
	}

	// Warmup (estimateGas may revert — that's OK, we're measuring latency)
	for i := 0; i < r.cfg.WarmupRounds; i++ {
		warmupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _ = r.cfg.Client.EstimateGas(warmupCtx, callMsg)
		cancel()
	}

	// Measure (even revert responses tell us the latency)
	for i := 0; i < r.cfg.Iterations; i++ {
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)

		start := time.Now()
		_, gasErr := r.cfg.Client.EstimateGas(callCtx, callMsg)
		elapsed := time.Since(start)
		cancel()

		// We measure latency regardless of whether TX would revert.
		// The important thing is how fast the node responds.
		if gasErr != nil {
			// Check if it's a revert (expected for benchmark without real arb)
			if strings.Contains(gasErr.Error(), "execution reverted") ||
				strings.Contains(gasErr.Error(), "revert") {
				// Revert is expected — still a valid latency measurement
				result.Samples = append(result.Samples, elapsed)
				continue
			}
			// Real error (timeout, connection, etc.)
			result.Errors++
			result.LastErr = gasErr
			continue
		}
		result.Samples = append(result.Samples, elapsed)
	}

	return result
}

//  Phase 5: Prefetch execution data (parallel nonce + gasPrice + baseFee)

func (r *LatencyRunner) benchPrefetch(ctx context.Context) *PhaseResult {
	result := &PhaseResult{Name: "5. prefetch nonce+gas+fee"}

	// Warmup
	for i := 0; i < r.cfg.WarmupRounds; i++ {
		warmupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		r.doPrefetch(warmupCtx)
		cancel()
	}

	// Measure
	for i := 0; i < r.cfg.Iterations; i++ {
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)

		start := time.Now()
		err := r.doPrefetch(callCtx)
		elapsed := time.Since(start)
		cancel()

		if err != nil {
			result.Errors++
			result.LastErr = err
			continue
		}
		result.Samples = append(result.Samples, elapsed)
	}

	return result
}

func (r *LatencyRunner) doPrefetch(ctx context.Context) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error

	wg.Add(3)

	// Nonce
	go func() {
		defer wg.Done()
		nCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := r.cfg.Client.GetPendingNonce(nCtx, r.cfg.WalletAddr)
		if err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = fmt.Errorf("nonce: %w", err)
			}
			mu.Unlock()
		}
	}()

	// Gas price
	go func() {
		defer wg.Done()
		gCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := r.cfg.Client.GetGasPrice(gCtx)
		if err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = fmt.Errorf("gas price: %w", err)
			}
			mu.Unlock()
		}
	}()

	// Base fee + tip cap
	go func() {
		defer wg.Done()
		bCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := r.cfg.Client.GetBaseFee(bCtx)
		if err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = fmt.Errorf("base fee: %w", err)
			}
			mu.Unlock()
		}
	}()

	wg.Wait()
	return firstErr
}

//  Phase 6: ABI Decoding (CPU only — decode scanReserves output)

func (r *LatencyRunner) benchABIDecoding(ctx context.Context) *PhaseResult {
	result := &PhaseResult{Name: "6. ABI decode reserves"}

	// First, get a real scanReserves result to decode
	bigIndices := make([]*big.Int, len(r.cfg.PoolIndices))
	for i, idx := range r.cfg.PoolIndices {
		bigIndices[i] = new(big.Int).SetUint64(idx)
	}

	callData, err := r.contractABI.Pack("scanReserves", bigIndices)
	if err != nil {
		result.Errors++
		result.LastErr = fmt.Errorf("pack for decode bench: %w", err)
		return result
	}

	callMsg := ethereum.CallMsg{
		To:   &r.cfg.ContractAddr,
		Data: callData,
	}

	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	rawResult, err := r.cfg.Client.CallContract(callCtx, callMsg)
	cancel()
	if err != nil {
		result.Errors++
		result.LastErr = fmt.Errorf("call for decode bench: %w", err)
		return result
	}

	method := r.contractABI.Methods["scanReserves"]

	// Warmup
	for i := 0; i < r.cfg.WarmupRounds; i++ {
		_, _ = method.Outputs.Unpack(rawResult)
	}

	// Measure decode
	for i := 0; i < r.cfg.Iterations; i++ {
		start := time.Now()
		_, decErr := method.Outputs.Unpack(rawResult)
		elapsed := time.Since(start)

		if decErr != nil {
			result.Errors++
			result.LastErr = decErr
			continue
		}
		result.Samples = append(result.Samples, elapsed)
	}

	return result
}

//  Phase 7: getPoolCount (lightest RPC call — raw network baseline)

func (r *LatencyRunner) benchGetPoolCount(ctx context.Context) *PhaseResult {
	result := &PhaseResult{Name: "7. getPoolCount (baseline)"}

	callData, err := r.contractABI.Pack("getPoolCount")
	if err != nil {
		result.Errors++
		result.LastErr = fmt.Errorf("pack getPoolCount: %w", err)
		return result
	}

	callMsg := ethereum.CallMsg{
		To:   &r.cfg.ContractAddr,
		Data: callData,
	}

	// Warmup
	for i := 0; i < r.cfg.WarmupRounds; i++ {
		warmupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _ = r.cfg.Client.CallContract(warmupCtx, callMsg)
		cancel()
	}

	// Measure
	for i := 0; i < r.cfg.Iterations; i++ {
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)

		start := time.Now()
		_, callErr := r.cfg.Client.CallContract(callCtx, callMsg)
		elapsed := time.Since(start)
		cancel()

		if callErr != nil {
			result.Errors++
			result.LastErr = callErr
			continue
		}
		result.Samples = append(result.Samples, elapsed)
	}

	return result
}
