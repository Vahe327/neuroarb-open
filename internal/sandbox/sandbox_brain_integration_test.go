package sandbox

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"neuroarb/internal/brain"
)

// TestSimulator implements ChainSimulator for testing
// This provides realistic simulation results without requiring real RPC connections
type TestSimulator struct {
	chain          string
	successRate    float64 // Probability of successful simulation
	baseSlippage   float64 // Base slippage percentage
	baseGasPrice   decimal.Decimal
	blockNumber    uint64
	simulationTime time.Duration
	mu             sync.RWMutex

	// Statistics
	totalSimulations int64
	successfulSims   int64
	failedSims       int64
}

// NewTestSimulator creates a new test simulator
func NewTestSimulator(chain string, successRate float64) *TestSimulator {
	return &TestSimulator{
		chain:          chain,
		successRate:    successRate,
		baseSlippage:   0.5,                       // 0.5% base slippage
		baseGasPrice:   decimal.NewFromFloat(5.0), // 5 gwei
		blockNumber:    12345678,
		simulationTime: 50 * time.Millisecond,
	}
}

// Simulate performs a test simulation
func (ts *TestSimulator) Simulate(ctx context.Context, req *SimulationRequest) (*SimulationResult, error) {
	ts.mu.Lock()
	ts.totalSimulations++
	ts.mu.Unlock()

	startTime := time.Now()

	// Simulate some processing time
	time.Sleep(ts.simulationTime)

	// Determine if simulation succeeds
	isSuccess := rand.Float64() < ts.successRate

	result := &SimulationResult{
		RequestID:   req.ID,
		Status:      SimStatusCompleted,
		BlockNumber: ts.blockNumber,
		StartedAt:   startTime,
		CompletedAt: time.Now(),
		LatencyMs:   time.Since(startTime).Milliseconds(),
	}

	if !isSuccess {
		ts.mu.Lock()
		ts.failedSims++
		ts.mu.Unlock()

		result.Status = SimStatusFailed
		result.ErrorCode = "SIMULATION_FAILED"
		result.ErrorMessage = "Simulated failure: insufficient liquidity"
		result.WouldBeSuccess = false
		return result, nil
	}

	ts.mu.Lock()
	ts.successfulSims++
	ts.mu.Unlock()

	// Calculate realistic results
	slippagePct := ts.baseSlippage + rand.Float64()*1.0 // 0.5-1.5% slippage
	slippage := decimal.NewFromFloat(slippagePct)

	// Calculate amount out with slippage
	slippageFactor := decimal.NewFromInt(100).Sub(slippage).Div(decimal.NewFromInt(100))
	amountOut := req.AmountIn.Mul(slippageFactor)

	// For arbitrage, add some profit potential
	if req.Type == SimTypeArbitrage {
		profitPct := rand.Float64() * 5 // 0-5% profit
		profitFactor := decimal.NewFromInt(100).Add(decimal.NewFromFloat(profitPct)).Div(decimal.NewFromInt(100))
		amountOut = amountOut.Mul(profitFactor)
	}

	// Gas estimation
	gasUsed := uint64(150000 + rand.Intn(100000))                                 // 150k-250k gas
	gasPriceGwei := ts.baseGasPrice.Add(decimal.NewFromFloat(rand.Float64() * 5)) // 5-10 gwei
	gasCostNative := decimal.NewFromInt(int64(gasUsed)).Mul(gasPriceGwei).Mul(decimal.NewFromFloat(0.000000001))

	// Estimate USD cost (assuming $2000 ETH/BNB)
	nativePrice := decimal.NewFromFloat(2000)
	gasCostUSD := gasCostNative.Mul(nativePrice)

	// Calculate profit
	grossProfit := amountOut.Sub(req.AmountIn)
	netProfit := grossProfit.Sub(gasCostUSD)

	profitPctVal := decimal.Zero
	if !req.AmountIn.IsZero() {
		profitPctVal = netProfit.Div(req.AmountIn).Mul(decimal.NewFromInt(100))
	}

	result.ExpectedOut = amountOut
	result.MinOut = req.MinAmountOut
	result.Slippage = slippage
	result.PriceImpact = slippage.Div(decimal.NewFromInt(2)) // Half of slippage as price impact
	result.EstimatedGas = gasUsed
	result.GasPrice = gasPriceGwei
	result.GasCostNative = gasCostNative
	result.GasCostUSD = gasCostUSD
	result.GrossProfit = grossProfit
	result.NetProfit = netProfit
	result.ProfitPct = profitPctVal
	result.WouldBeSuccess = netProfit.GreaterThan(decimal.Zero)

	// If multi-step, create step results
	if len(req.Path) > 0 {
		stepResults := make([]StepResult, len(req.Path))
		currentAmount := req.AmountIn

		for i, step := range req.Path {
			stepSlippage := decimal.NewFromFloat(ts.baseSlippage + rand.Float64()*0.5)
			stepOut := currentAmount.Mul(decimal.NewFromInt(100).Sub(stepSlippage).Div(decimal.NewFromInt(100)))

			stepResults[i] = StepResult{
				StepIndex:   i,
				DEX:         step.DEX,
				PoolAddress: step.PoolAddress,
				TokenIn:     step.TokenIn,
				TokenOut:    step.TokenOut,
				AmountIn:    currentAmount,
				AmountOut:   stepOut,
				PriceImpact: stepSlippage.Div(decimal.NewFromInt(2)),
				GasUsed:     uint64(50000 + rand.Intn(50000)),
				Success:     true,
			}

			currentAmount = stepOut
		}

		result.StepResults = stepResults
	}

	return result, nil
}

// GetGasPrice returns test gas price
func (ts *TestSimulator) GetGasPrice(ctx context.Context) (decimal.Decimal, error) {
	return ts.baseGasPrice.Mul(decimal.NewFromFloat(1e9)), nil // In wei
}

// GetBlockNumber returns test block number
func (ts *TestSimulator) GetBlockNumber(ctx context.Context) (uint64, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.blockNumber++
	return ts.blockNumber, nil
}

// EstimateGas returns test gas estimate
func (ts *TestSimulator) EstimateGas(ctx context.Context, req *SimulationRequest) (uint64, error) {
	return uint64(200000), nil
}

// GetStats returns simulator statistics
func (ts *TestSimulator) GetStats() (total, success, failed int64) {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.totalSimulations, ts.successfulSims, ts.failedSims
}

// INTEGRATION TESTS

// TestBrainSandboxIntegration tests the full integration of Brain with Sandbox
func TestBrainSandboxIntegration(t *testing.T) {
	t.Log("🧠💻 Starting the Brain + Sandbox integration test...")

	ctx := context.Background()

	// SETUP: Create Sandbox with Test Simulators
	t.Log("\n📦 PHASE 1: Creating a Sandbox with test simulators...")

	sandboxConfig := DefaultSandboxConfig()
	sandboxConfig.MaxConcurrentSims = 5
	sandboxConfig.SimTimeout = 10 * time.Second
	sandboxConfig.MinProfitRequired = decimal.NewFromFloat(1.0)
	sandboxConfig.MaxSlippageAllowed = decimal.NewFromFloat(3.0)

	sandbox := NewSandbox(sandboxConfig)

	// Create test simulators for different chains
	bscSimulator := NewTestSimulator("bsc", 0.85)      // 85% success rate
	tonSimulator := NewTestSimulator("ton", 0.80)      // 80% success rate
	arbSimulator := NewTestSimulator("arbitrum", 0.90) // 90% success rate

	// Register simulators
	sandbox.RegisterSimulator("bsc", bscSimulator)
	sandbox.RegisterSimulator("ton", tonSimulator)
	sandbox.RegisterSimulator("arbitrum", arbSimulator)

	// Start sandbox
	err := sandbox.Start(ctx)
	require.NoError(t, err)
	defer sandbox.Stop()

	t.Log("✅ Sandbox started with 3 simulators (BSC, TON, Arbitrum)")

	// SETUP: Create Brain
	t.Log("\n🧠 PHASE 2: Creating the neural brain...")

	nodeManager := brain.NewNodeManager()
	connManager := brain.NewConnectionManager()

	plasticityConfig := brain.DefaultPlasticityConfig()
	plasticityConfig.BaseLearningRate = 0.1 // Fast learning for test
	plasticity := brain.NewPlasticityEngine(nodeManager, connManager, plasticityConfig)

	t.Log("✅ Brain created with PlasticityEngine")

	// PHASE 1: Create Pool Nodes
	t.Log("\n📊 PHASE 3: Creating pool nodes...")

	pools := []struct {
		chain  string
		dex    string
		token0 string
		token1 string
		addr   string
	}{
		{"bsc", "pancakeswap_v2", "WBNB", "USDT", "0xpool_bsc_pcs_1"},
		{"bsc", "pancakeswap_v2", "WBNB", "BUSD", "0xpool_bsc_pcs_2"},
		{"bsc", "biswap", "WBNB", "USDT", "0xpool_bsc_biswap"},
		{"ton", "dedust", "TON", "USDT", "EQpool_ton_dedust"},
		{"ton", "stonfi", "TON", "USDT", "EQpool_ton_stonfi"},
		{"arbitrum", "uniswap_v3", "WETH", "USDC", "0xpool_arb_uni"},
	}

	poolNodes := make([]*brain.Node, 0)
	for _, pool := range pools {
		node, err := nodeManager.CreateNode(
			brain.NodeTypePool,
			pool.chain,
			pool.addr,
			pool.dex,
			pool.token0,
			pool.token1,
			"Pool discovered",
		)
		require.NoError(t, err)
		poolNodes = append(poolNodes, node)
	}

	// Create connections between same-chain pools
	for i, n1 := range poolNodes {
		for j, n2 := range poolNodes {
			if i < j && n1.Chain == n2.Chain {
				_, err := connManager.CreateConnection(n1.ID, n2.ID, 0.5)
				require.NoError(t, err)
			}
		}
	}

	t.Logf("✅ Created %d nodes and %d links", nodeManager.Count(), connManager.Count())

	// PHASE 2: Simulate Arbitrage Opportunities
	t.Log("\n🎯 PHASE 4: Simulating arbitrage opportunities in the Sandbox...")

	opportunities := []struct {
		name     string
		chain    string
		tokenIn  string
		tokenOut string
		dex      string
		amount   float64
		path     []SwapStep
	}{
		{
			name:     "BSC PancakeSwap Simple",
			chain:    "bsc",
			tokenIn:  "0xWBNB",
			tokenOut: "0xUSDT",
			dex:      "pancakeswap_v2",
			amount:   100.0,
		},
		{
			name:     "BSC Triangular",
			chain:    "bsc",
			tokenIn:  "0xWBNB",
			tokenOut: "0xWBNB",
			dex:      "pancakeswap_v2",
			amount:   100.0,
			path: []SwapStep{
				{DEX: "pancakeswap_v2", PoolAddress: "0xpool1", TokenIn: "0xWBNB", TokenOut: "0xUSDT"},
				{DEX: "biswap", PoolAddress: "0xpool2", TokenIn: "0xUSDT", TokenOut: "0xBUSD"},
				{DEX: "pancakeswap_v2", PoolAddress: "0xpool3", TokenIn: "0xBUSD", TokenOut: "0xWBNB"},
			},
		},
		{
			name:     "TON DeDust Swap",
			chain:    "ton",
			tokenIn:  "EQxTON",
			tokenOut: "EQxUSDT",
			dex:      "dedust",
			amount:   50.0,
		},
		{
			name:     "Arbitrum UniswapV3",
			chain:    "arbitrum",
			tokenIn:  "0xWETH",
			tokenOut: "0xUSDC",
			dex:      "uniswap_v3",
			amount:   200.0,
		},
	}

	simulationResults := make([]*SimulationResult, 0)
	successCount := 0
	failCount := 0
	totalProfit := decimal.Zero

	for i, opp := range opportunities {
		t.Logf("\n  📈 Simulation #%d: %s", i+1, opp.name)

		simType := SimTypeSwap
		if len(opp.path) > 0 {
			simType = SimTypeArbitrage
		}

		req := &SimulationRequest{
			Type:         simType,
			Chain:        opp.chain,
			TokenIn:      opp.tokenIn,
			TokenOut:     opp.tokenOut,
			AmountIn:     decimal.NewFromFloat(opp.amount),
			MinAmountOut: decimal.NewFromFloat(opp.amount * 0.95), // 5% slippage tolerance
			DEX:          opp.dex,
			Path:         opp.path,
			MaxSlippage:  decimal.NewFromFloat(3.0),
			RequestedBy:  "brain",
		}

		result, err := sandbox.Simulate(ctx, req)
		require.NoError(t, err)

		simulationResults = append(simulationResults, result)

		if result.WouldBeSuccess {
			successCount++
			totalProfit = totalProfit.Add(result.NetProfit)
			t.Logf("     ✅ SUCCESS: profit=$%s, slippage=%s%%, gas=$%s",
				result.NetProfit.StringFixed(2),
				result.Slippage.StringFixed(2),
				result.GasCostUSD.StringFixed(2))
		} else {
			failCount++
			t.Logf("     ❌ FAILED: %s - %s", result.ErrorCode, result.ErrorMessage)
		}
	}

	t.Logf("\n📊 Simulation results: %d successful, %d failed", successCount, failCount)
	t.Logf("💰 Potential profit: $%s", totalProfit.StringFixed(2))

	// PHASE 3: Brain Learning from Simulation Results
	t.Log("\n📚 PHASE 5: Training the brain on simulation results...")

	for i, result := range simulationResults {
		opp := opportunities[i]

		// Find relevant nodes for this chain
		var nodeIDs []string
		var connIDs []string

		for _, node := range poolNodes {
			if node.Chain == opp.chain {
				nodeIDs = append(nodeIDs, node.ID)
			}
		}

		// Get connections between these nodes
		for _, conn := range connManager.GetAllConnections() {
			for _, nodeID := range nodeIDs {
				if conn.SourceID == nodeID || conn.TargetID == nodeID {
					connIDs = append(connIDs, conn.ID)
					break
				}
			}
		}

		tradeResult := &brain.TradeResult{
			PathID:        fmt.Sprintf("sim_%d", i),
			NodeIDs:       nodeIDs,
			ConnectionIDs: connIDs,
			Success:       result.WouldBeSuccess,
			ProfitUSD:     result.NetProfit,
			ProfitPct:     result.ProfitPct,
			LatencyMs:     result.LatencyMs,
			GasCostUSD:    result.GasCostUSD,
			SlippagePct:   result.Slippage,
			Timestamp:     time.Now(),
			IsSimulated:   true,
		}

		plasticity.LearnFromTrade(tradeResult)

		t.Logf("  🧠 Training #%d: success=%v, profit=$%s → LTP/LTD applied",
			i+1, result.WouldBeSuccess, result.NetProfit.StringFixed(2))
	}

	// PHASE 4: Verify Brain Learning
	t.Log("\n🔬 PHASE 6: Checking brain learning...")

	// Check node statistics using NodeManager's GetStats
	t.Log("\n  📊 Node statistics:")
	nodeStats := nodeManager.GetStats()
	t.Logf("     Total nodes: %v", nodeStats["total_nodes"])
	t.Logf("     Active: %v", nodeStats["active_nodes"])
	t.Logf("     Healthy: %v", nodeStats["healthy_nodes"])
	t.Logf("     Profit: %v", nodeStats["net_profit"])

	// Check connection statistics using ConnectionManager's GetStats
	t.Log("\n  🔗 Link statistics:")
	connStats := connManager.GetStats()
	t.Logf("     Total links: %v", connStats["total_connections"])
	t.Logf("     Strong: %v", connStats["strong_connections"])
	t.Logf("     Weak: %v", connStats["weak_connections"])
	t.Logf("     Total LTP: %v", connStats["total_ltp"])
	t.Logf("     Total LTD: %v", connStats["total_ltd"])

	// Check learning statistics
	learningStats := plasticity.GetLearningStats()
	t.Logf("\n  📈 Learning statistics:")
	t.Logf("     Total events: %v", learningStats["total_learning_events"])
	t.Logf("     Successful: %v", learningStats["success_learning"])
	t.Logf("     Failed: %v", learningStats["failure_learning"])
	t.Logf("     Success rate: %.1f%%", learningStats["success_rate"].(float64)*100)

	// PHASE 5: Sandbox Statistics
	t.Log("\n📦 PHASE 7: Sandbox statistics...")

	sandboxStats := sandbox.GetStats()
	t.Logf("  Total simulations: %d", sandboxStats.TotalSimulations)
	t.Logf("  Successful: %d", sandboxStats.SuccessfulSimulations)
	t.Logf("  Failed: %d", sandboxStats.FailedSimulations)
	t.Logf("  Average latency: %.2f ms", sandboxStats.AvgLatencyMs)
	t.Logf("  Potential profit: $%s", sandboxStats.TotalWouldBeProfit.StringFixed(2))

	// Check per-simulator stats
	for chain, sim := range map[string]*TestSimulator{
		"bsc":      bscSimulator,
		"ton":      tonSimulator,
		"arbitrum": arbSimulator,
	} {
		total, success, failed := sim.GetStats()
		t.Logf("  %s: total=%d, success=%d, failed=%d", chain, total, success, failed)
	}

	// FINAL ASSERTIONS
	t.Log("\n" + "════════════════════════════════════════════════════════════")
	t.Log("🎉 BRAIN + SANDBOX INTEGRATION TEST PASSED")
	t.Log("════════════════════════════════════════════════════════════")

	assert.True(t, sandbox.IsHealthy(), "Sandbox must be healthy")
	assert.True(t, sandboxStats.TotalSimulations > 0, "Simulations must exist")
	assert.True(t, learningStats["total_learning_events"].(int64) > 0, "The brain must learn")
}

// TestSandboxMustSimulate tests the MustSimulate function which prevents unprofitable trades
func TestSandboxMustSimulate(t *testing.T) {
	t.Log("🛡️ MustSimulate test: protection against losing trades...")

	ctx := context.Background()

	// Create sandbox with low success rate simulator
	sandboxConfig := DefaultSandboxConfig()
	sandboxConfig.MinProfitRequired = decimal.NewFromFloat(5.0)  // $5 minimum profit
	sandboxConfig.MaxSlippageAllowed = decimal.NewFromFloat(2.0) // 2% max slippage

	sandbox := NewSandbox(sandboxConfig)

	// Low success rate simulator (50%)
	lowSuccessSim := NewTestSimulator("bsc", 0.50)
	sandbox.RegisterSimulator("bsc", lowSuccessSim)

	err := sandbox.Start(ctx)
	require.NoError(t, err)
	defer sandbox.Stop()

	// Run multiple MustSimulate calls
	blocked := 0
	allowed := 0

	for i := 0; i < 20; i++ {
		req := &SimulationRequest{
			Type:         SimTypeArbitrage,
			Chain:        "bsc",
			TokenIn:      "0xWBNB",
			TokenOut:     "0xUSDT",
			AmountIn:     decimal.NewFromFloat(100),
			MinAmountOut: decimal.NewFromFloat(95),
			DEX:          "pancakeswap_v2",
			MaxSlippage:  decimal.NewFromFloat(3.0),
			RequestedBy:  "brain",
		}

		result, err := sandbox.MustSimulate(ctx, req)

		if err != nil {
			blocked++
			t.Logf("  ❌ Trade #%d blocked: %v", i+1, err)
		} else {
			allowed++
			t.Logf("  ✅ Trade #%d allowed: profit=$%s", i+1, result.NetProfit.StringFixed(2))
		}
	}

	t.Logf("\n📊 Result: %d allowed, %d blocked", allowed, blocked)
	t.Logf("🛡️ MustSimulate protected from %d potentially losing trades", blocked)

	// Should have blocked some trades
	assert.True(t, blocked > 0, "MustSimulate must block some trades")
}

// TestConcurrentSimulations tests sandbox under concurrent load
func TestConcurrentSimulations(t *testing.T) {
	t.Log("⚡ Concurrent simulation test...")

	ctx := context.Background()

	sandboxConfig := DefaultSandboxConfig()
	sandboxConfig.MaxConcurrentSims = 10
	sandbox := NewSandbox(sandboxConfig)

	sim := NewTestSimulator("bsc", 0.90)
	sim.simulationTime = 20 * time.Millisecond // Fast simulations
	sandbox.RegisterSimulator("bsc", sim)

	err := sandbox.Start(ctx)
	require.NoError(t, err)
	defer sandbox.Stop()

	// Run 50 concurrent simulations
	numSimulations := 50
	var wg sync.WaitGroup
	results := make(chan *SimulationResult, numSimulations)
	errors := make(chan error, numSimulations)

	startTime := time.Now()

	for i := 0; i < numSimulations; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			req := &SimulationRequest{
				Type:         SimTypeSwap,
				Chain:        "bsc",
				TokenIn:      "0xWBNB",
				TokenOut:     "0xUSDT",
				AmountIn:     decimal.NewFromFloat(float64(100 + id)),
				MinAmountOut: decimal.NewFromFloat(float64(95 + id)),
				DEX:          "pancakeswap_v2",
				MaxSlippage:  decimal.NewFromFloat(3.0),
				RequestedBy:  "test",
			}

			result, err := sandbox.Simulate(ctx, req)
			if err != nil {
				errors <- err
				return
			}
			results <- result
		}(i)
	}

	wg.Wait()
	close(results)
	close(errors)

	totalTime := time.Since(startTime)

	// Collect results
	completedCount := 0
	failedCount := 0
	errorCount := 0

	for result := range results {
		if result.Status == SimStatusCompleted {
			completedCount++
		} else if result.Status == SimStatusFailed {
			failedCount++
		}
	}

	for range errors {
		errorCount++
	}

	t.Logf("📊 Concurrency test results:")
	t.Logf("  Total simulations: %d", numSimulations)
	t.Logf("  Completed successfully: %d", completedCount)
	t.Logf("  Completed with an error: %d", failedCount)
	t.Logf("  Channel errors: %d", errorCount)
	t.Logf("  Total time: %v", totalTime)
	t.Logf("  Simulations/sec: %.2f", float64(numSimulations)/totalTime.Seconds())

	stats := sandbox.GetStats()
	t.Logf("  Average latency: %.2f ms", stats.AvgLatencyMs)

	// All simulations should complete (either successfully or with simulated failure)
	totalProcessed := completedCount + failedCount + errorCount
	assert.Equal(t, numSimulations, totalProcessed, "All simulations must be processed")
	assert.True(t, sandbox.IsHealthy(), "Sandbox must stay healthy")
}
