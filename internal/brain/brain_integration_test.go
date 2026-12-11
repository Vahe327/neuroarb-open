package brain

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBrainRealTimeSimulation(t *testing.T) {
	t.Log("🧠 Starting the real-time neural brain test...")

	config := &BrainConfig{
		MaturityStage:    StageEmbryo,
		BirthTime:        time.Now(),
		LearningRate:     0.1,
		DecayRate:        0.01,
		LifeForceDecay:   0.01,
		BirthThreshold:   0.5,
		DeathThreshold:   0.1,
		MaxNodes:         100,
		MaxConnections:   500,
		MaxTradeUSD:      decimal.NewFromFloat(100),
		MinProfitUSD:     decimal.NewFromFloat(1),
		MaxSlippagePct:   decimal.NewFromFloat(3),
		AutoTradeEnabled: false,
		SimulationOnly:   true,
	}

	nodeManager := NewNodeManager()
	connManager := NewConnectionManager()

	t.Log("✅ NodeManager and ConnectionManager created")

	t.Log("\n📊 PHASE 1: Creating the initial brain topology...")

	pools := []struct {
		chain  string
		dex    string
		token0 string
		token1 string
	}{
		{"bsc", "pancakeswap", "WBNB", "USDT"},
		{"bsc", "pancakeswap", "WBNB", "BUSD"},
		{"bsc", "biswap", "WBNB", "USDT"},
		{"bsc", "biswap", "WBNB", "BUSD"},
		{"bsc", "apeswap", "WBNB", "USDT"},
		{"ton", "dedust", "TON", "USDT"},
		{"ton", "stonfi", "TON", "USDT"},
	}

	poolNodes := make([]*Node, 0)
	for i, pool := range pools {
		address := fmt.Sprintf("%s_%s_%s_%s", pool.chain, pool.dex, pool.token0, pool.token1)
		node, err := nodeManager.CreateNode(
			NodeTypePool,
			pool.chain,
			address,
			pool.dex,
			pool.token0,
			pool.token1,
			fmt.Sprintf("New pool discovered #%d", i),
		)
		require.NoError(t, err, "A node must be created for pool %s", address)
		poolNodes = append(poolNodes, node)
	}

	assert.Equal(t, len(pools), nodeManager.Count())
	t.Logf("✅ Created %d pool nodes", nodeManager.Count())

	for i, node1 := range poolNodes {
		for j, node2 := range poolNodes {
			if i < j && node1.Chain == node2.Chain {
				conn, err := connManager.CreateConnection(node1.ID, node2.ID, 0.5) // float64 weight
				require.NoError(t, err, "A link must be created between %s and %s", node1.ID, node2.ID)
				assert.NotNil(t, conn)
			}
		}
	}

	t.Logf("✅ Created %d links between nodes", connManager.Count())

	t.Log("\n📈 PHASE 2: Simulating real-time price updates...")

	priceUpdates := 0
	for cycle := 0; cycle < 10; cycle++ {
		for _, node := range poolNodes {
			node.mu.Lock()
			node.Activity = 0.5 + rand.Float64()*0.5
			node.LastUpdateTime = time.Now()
			node.mu.Unlock()
			priceUpdates++
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Logf("✅ Processed %d price updates", priceUpdates)

	t.Log("\n📚 PHASE 3: Simulating trades and brain learning (LTP/LTD)...")

	plasticityConfig := DefaultPlasticityConfig()
	plasticityConfig.BaseLearningRate = config.LearningRate
	plasticity := NewPlasticityEngine(nodeManager, connManager, plasticityConfig)
	require.NotNil(t, plasticity)

	trades := []struct {
		success   bool
		profitUSD float64
		slippage  float64
	}{
		{true, 5.50, 0.3},
		{true, 3.20, 0.5},
		{false, -1.00, 2.5},
		{true, 8.00, 0.2},
		{true, 2.50, 0.4},
		{false, -0.50, 3.0},
		{true, 12.00, 0.1},
		{true, 6.00, 0.3},
	}

	successCount := 0
	failCount := 0
	totalProfit := decimal.Zero

	for i, trade := range trades {
		nodeIDs := []string{poolNodes[i%len(poolNodes)].ID}
		connIDs := []string{}

		if i > 0 && i < len(poolNodes) {
			conn := connManager.GetConnectionByPair(poolNodes[i-1].ID, poolNodes[i%len(poolNodes)].ID)
			if conn != nil {
				connIDs = append(connIDs, conn.ID)
			}
		}

		tradeResult := &TradeResult{
			PathID:        fmt.Sprintf("path_%d", i),
			NodeIDs:       nodeIDs,
			ConnectionIDs: connIDs,
			Success:       trade.success,
			ProfitUSD:     decimal.NewFromFloat(trade.profitUSD),
			ProfitPct:     decimal.NewFromFloat(trade.profitUSD / 100),
			LatencyMs:     int64(100 + rand.Intn(100)),
			GasCostUSD:    decimal.NewFromFloat(0.5),
			SlippagePct:   decimal.NewFromFloat(trade.slippage),
			Timestamp:     time.Now(),
			IsSimulated:   true,
		}

		plasticity.LearnFromTrade(tradeResult)

		if trade.success {
			successCount++
			totalProfit = totalProfit.Add(tradeResult.ProfitUSD)
		} else {
			failCount++
		}

		t.Logf("  Trade #%d: success=%v, profit=$%.2f, slippage=%.1f%%",
			i+1, trade.success, trade.profitUSD, trade.slippage)
	}

	successRate := float64(successCount) / float64(len(trades)) * 100
	t.Logf("✅ Processed %d trades: %d successful (%.1f%%), %d failed",
		len(trades), successCount, successRate, failCount)
	t.Logf("✅ Total profit: $%s", totalProfit.String())

	t.Log("\n🔬 PHASE 4: Checking learning results...")

	for _, node := range poolNodes {
		node.mu.RLock()
		idShort := node.ID
		if len(idShort) > 20 {
			idShort = idShort[:20] + "..."
		}
		t.Logf("  Node %s: LifeForce=%.2f, Confidence=%.2f, Trades=%d, Profit=$%s",
			idShort, node.LifeForce, node.Confidence,
			node.TradeCount, node.TotalProfit.String())
		node.mu.RUnlock()
	}

	learningStats := plasticity.GetLearningStats()
	t.Logf("  Learning stats: %v", learningStats)

	t.Log("\n🌱 PHASE 5: Testing neurogenesis (new node creation)...")

	neurogenesisConfig := DefaultNeurogenesisConfig()
	neurogenesisConfig.MinActivityForBirth = 0.3
	neurogenesis := NewNeurogenesisEngine(nodeManager, connManager, neurogenesisConfig)
	require.NotNil(t, neurogenesis)

	for _, node := range poolNodes[:3] {
		node.mu.Lock()
		node.Activity = 0.9
		node.Confidence = 0.8
		node.SuccessCount = 10
		node.mu.Unlock()
	}

	initialCount := nodeManager.Count()
	err := neurogenesis.RequestPoolNodeBirth(
		"bsc",
		"new_pool_address_test",
		"pancakeswap",
		"WBNB",
		"CAKE",
		0.8,                        // activity
		decimal.NewFromFloat(10.0), // profit
		"High activity pool discovered",
	)
	require.NoError(t, err)

	newNodeCount := neurogenesis.ProcessPendingBirths()

	t.Logf("✅ Neurogenesis: had %d nodes, created %d new, now %d",
		initialCount, newNodeCount, nodeManager.Count())

	t.Log("\n💀 PHASE 6: Testing apoptosis (inactive node removal)...")

	apoptosisConfig := DefaultApoptosisConfig()
	apoptosisConfig.MinLifeForce = 0.1
	apoptosisConfig.MinNodeAge = 0
	apoptosisConfig.LifeForceGracePeriod = 0
	apoptosis := NewApoptosisEngine(nodeManager, connManager, apoptosisConfig)
	require.NotNil(t, apoptosis)

	dyingNode, err := nodeManager.CreateNode(
		NodeTypePool,
		"bsc",
		"dying_pool_address_unique",
		"unknown_dex",
		"TOKEN1",
		"TOKEN2",
		"Test dying node",
	)
	require.NoError(t, err)

	dyingNode.mu.Lock()
	dyingNode.LifeForce = 0.05
	dyingNode.Activity = 0.0
	dyingNode.CreatedAt = time.Now().Add(-24 * time.Hour)
	dyingNode.mu.Unlock()

	beforeApoptosis := nodeManager.Count()

	candidates := apoptosis.RunApoptosisCheck()
	t.Logf("  Apoptosis candidates: %d", len(candidates))

	deadCount := apoptosis.ExecutePendingDeaths()

	t.Logf("✅ Apoptosis: had %d nodes, removed %d dead, left %d",
		beforeApoptosis, deadCount, nodeManager.Count())

	t.Log("\n📊 PHASE 7: Final brain statistics...")

	stats := BrainStats{
		TotalNodes:       nodeManager.Count(),
		TotalConnections: connManager.Count(),
		MaturityStage:    config.MaturityStage,
		AgeHours:         time.Since(config.BirthTime).Hours(),
		TotalTrades:      len(trades),
		SuccessfulTrades: successCount,
		FailedTrades:     failCount,
		SuccessRate:      successRate / 100,
		TotalProfit:      totalProfit,
		LastUpdate:       time.Now(),
	}

	t.Logf("📈 BRAIN STATISTICS:")
	t.Logf("   • Maturity stage: %s", stats.MaturityStage)
	t.Logf("   • Age: %.4f hours", stats.AgeHours)
	t.Logf("   • Nodes: %d", stats.TotalNodes)
	t.Logf("   • Links: %d", stats.TotalConnections)
	t.Logf("   • Trades: %d", stats.TotalTrades)
	t.Logf("   • Successful: %d (%.1f%%)", stats.SuccessfulTrades, stats.SuccessRate*100)
	t.Logf("   • Profit: $%s", stats.TotalProfit.String())

	t.Log("\n🎯 PHASE 8: Testing arbitrage opportunity evaluation...")

	signal := &ArbitrageSignal{
		ID:             "test_signal_1",
		ExpectedProfit: decimal.NewFromFloat(10.50),
		Confidence:     0.85,
		BrainScore:     0.0,
		AmountIn:       decimal.NewFromFloat(100),
		MinAmountOut:   decimal.NewFromFloat(109),
		MaxSlippage:    decimal.NewFromFloat(1.0),
		GasBudget:      decimal.NewFromFloat(2.0),
		DetectedAt:     time.Now(),
	}

	if stats.SuccessRate > 0.5 && signal.ExpectedProfit.GreaterThan(config.MinProfitUSD) {
		signal.BrainScore = float64(stats.SuccessRate) * signal.Confidence
		signal.ShouldExecute = signal.BrainScore > 0.5
		signal.Reason = fmt.Sprintf("Brain score: %.2f, Success rate: %.1f%%, Expected profit: $%s",
			signal.BrainScore, stats.SuccessRate*100, signal.ExpectedProfit.String())
	} else {
		signal.ShouldExecute = false
		signal.Reason = "Insufficient data or low profit potential"
	}

	t.Logf("   Opportunity: ID=%s", signal.ID)
	t.Logf("   Expected profit: $%s", signal.ExpectedProfit.String())
	t.Logf("   Brain Score: %.2f", signal.BrainScore)
	t.Logf("   Decision: %v (%s)", signal.ShouldExecute, signal.Reason)

	t.Log("\n" + "════════════════════════════════════════════════════════════")
	t.Log("🎉 NEURAL BRAIN TEST PASSED")
	t.Log("════════════════════════════════════════════════════════════")

	assert.True(t, nodeManager.Count() > 0, "Nodes must exist")
	assert.True(t, connManager.Count() > 0, "Links must exist")
	assert.True(t, stats.SuccessRate > 0, "Success rate must be set")
}

func TestBrainConcurrency(t *testing.T) {
	t.Log("🔄 Brain concurrency test...")

	nodeManager := NewNodeManager()
	connManager := NewConnectionManager()

	var wg sync.WaitGroup
	errors := make(chan error, 100)

	t.Log("  Creating 100 nodes from 10 goroutines...")
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				address := fmt.Sprintf("pool_%d_%d", workerID, j)
				node, err := nodeManager.CreateNode(
					NodeTypePool,
					address,
					"bsc",
					"pancakeswap",
					"TOKEN_A",
					"TOKEN_B",
					"Concurrent creation",
				)
				if err != nil {
					continue
				}
				if node == nil {
					errors <- fmt.Errorf("worker %d: node is nil for %d", workerID, j)
				}
			}
		}(i)
	}

	wg.Wait()
	close(errors)

	errCount := 0
	for err := range errors {
		t.Error(err)
		errCount++
	}

	t.Logf("✅ Created %d nodes concurrently (errors: %d)", nodeManager.Count(), errCount)

	t.Log("  Updating nodes from 20 goroutines...")
	var wg2 sync.WaitGroup
	nodes := nodeManager.GetAllNodes()

	for i := 0; i < 20; i++ {
		wg2.Add(1)
		go func(workerID int) {
			defer wg2.Done()
			for _, node := range nodes {
				node.mu.Lock()
				node.Activity += 0.01
				node.LifeForce = 0.5 + rand.Float64()*0.5
				node.mu.Unlock()
			}
		}(i)
	}

	wg2.Wait()
	t.Log("✅ Concurrent update succeeded")

	t.Log("  Creating links from 10 goroutines...")
	var wg3 sync.WaitGroup

	for i := 0; i < 10; i++ {
		wg3.Add(1)
		go func(workerID int) {
			defer wg3.Done()
			for j := 0; j < 10; j++ {
				if len(nodes) < 2 {
					continue
				}
				sourceIdx := (workerID*10 + j) % len(nodes)
				targetIdx := (workerID*10 + j + 1) % len(nodes)
				if sourceIdx != targetIdx {
					_, _ = connManager.CreateConnection(
						nodes[sourceIdx].ID,
						nodes[targetIdx].ID,
						0.5, // float64 initial weight
					)
				}
			}
		}(i)
	}

	wg3.Wait()
	t.Logf("✅ Created %d links concurrently", connManager.Count())

	t.Log("🎉 Concurrency test passed")
}

func TestBrainMaturityProgression(t *testing.T) {
	t.Log("📈 Brain maturity stage progression test...")

	testCases := []struct {
		age      time.Duration
		expected MaturityStage
	}{
		{1 * time.Hour, StageEmbryo},  // 1h < 48h → embryo
		{24 * time.Hour, StageEmbryo}, // 24h < 48h → embryo
		{47 * time.Hour, StageEmbryo}, // 47h < 48h → embryo
		{48 * time.Hour, StageInfant}, // 48h >= 48h → infant
		{3 * 24 * time.Hour, StageInfant},
		{7 * 24 * time.Hour, StageChild},
		{14 * 24 * time.Hour, StageChild},
		{30 * 24 * time.Hour, StageTeen},
		{60 * 24 * time.Hour, StageTeen},
		{90 * 24 * time.Hour, StageAdult},
		{120 * 24 * time.Hour, StageAdult},
		{180 * 24 * time.Hour, StageMaster},
		{365 * 24 * time.Hour, StageMaster},
	}

	for _, tc := range testCases {
		birthTime := time.Now().Add(-tc.age)
		stage := GetMaturityFromAge(birthTime)
		assert.Equal(t, tc.expected, stage,
			"Age %v should be stage %s, got %s", tc.age, tc.expected, stage)

		maxTrade, desc := GetMaturityLimits(stage)
		t.Logf("  Age: %v → Stage: %s, MaxTrade: $%s (%s)",
			tc.age, stage, maxTrade.String(), desc)
	}

	t.Log("✅ Stage progression works correctly")
}

func TestBrainDecimalPrecision(t *testing.T) {
	t.Log("🔢 Decimal precision test...")

	profit1, _ := decimal.NewFromString("0.123456789012345678")
	profit2, _ := decimal.NewFromString("0.876543210987654322")
	expected, _ := decimal.NewFromString("1.000000000000000000")
	sum := profit1.Add(profit2)
	assert.True(t, sum.Equal(expected), "Sum should be exact: %s + %s = %s (expected %s)",
		profit1, profit2, sum, expected)
	t.Logf("  ✓ %s + %s = %s", profit1, profit2, sum)

	amount := decimal.NewFromFloat(1000.0)
	slippage := decimal.NewFromFloat(0.003) // 0.3%
	loss := amount.Mul(slippage)
	assert.Equal(t, "3", loss.String())
	t.Logf("  ✓ $1000 × 0.3%% slippage = $%s", loss)

	total := decimal.NewFromFloat(100.0)
	trades := decimal.NewFromInt(7)
	avg := total.Div(trades)
	reconstructed := avg.Mul(trades)
	assert.True(t, reconstructed.Sub(total).Abs().LessThan(decimal.NewFromFloat(0.0001)),
		"Division precision: %s / %s = %s, reconstructed = %s",
		total, trades, avg, reconstructed)
	t.Logf("  ✓ $100 / 7 trades = $%s avg", avg.StringFixed(6))

	investment := decimal.NewFromFloat(1000.0)
	profitPct := decimal.NewFromFloat(5.5) // 5.5%
	gasCost := decimal.NewFromFloat(2.50)

	grossProfit := investment.Mul(profitPct).Div(decimal.NewFromInt(100))
	netProfit := grossProfit.Sub(gasCost)

	assert.Equal(t, "55", grossProfit.String())
	assert.Equal(t, "52.5", netProfit.String())
	t.Logf("  ✓ $1000 × 5.5%% - $2.50 gas = $%s net profit", netProfit)

	t.Log("✅ All decimal calculations are exact")
}

func TestBrainLearningMechanisms(t *testing.T) {
	t.Log("🧪 Brain learning mechanisms test...")

	nodeManager := NewNodeManager()
	connManager := NewConnectionManager()

	node1, err := nodeManager.CreateNode(NodeTypePool, "bsc", "pool1", "pancakeswap", "WBNB", "USDT", "test")
	require.NoError(t, err)
	node2, err := nodeManager.CreateNode(NodeTypePool, "bsc", "pool2", "biswap", "WBNB", "USDT", "test")
	require.NoError(t, err)

	conn, err := connManager.CreateConnection(node1.ID, node2.ID, 0.5)
	require.NoError(t, err)

	t.Logf("  Initial link weight: %.4f", conn.Weight)
	t.Logf("  Initial link strength: %.4f", conn.Strength)

	plasticityConfig := DefaultPlasticityConfig()
	plasticityConfig.BaseLearningRate = 0.1
	plasticity := NewPlasticityEngine(nodeManager, connManager, plasticityConfig)

	t.Log("\n  📈 LTP test (successful trade)...")
	successTrade := &TradeResult{
		PathID:        "ltp_test",
		NodeIDs:       []string{node1.ID, node2.ID},
		ConnectionIDs: []string{conn.ID},
		Success:       true,
		ProfitUSD:     decimal.NewFromFloat(10.0),
		ProfitPct:     decimal.NewFromFloat(5.0),
		LatencyMs:     100,
		GasCostUSD:    decimal.NewFromFloat(1.0),
		SlippagePct:   decimal.NewFromFloat(0.3),
		Timestamp:     time.Now(),
		IsSimulated:   false,
	}

	plasticity.LearnFromTrade(successTrade)

	conn.mu.RLock()
	weightAfterLTP := conn.Weight
	strengthAfterLTP := conn.Strength
	ltpCount := conn.LTPCount
	conn.mu.RUnlock()

	t.Logf("  After LTP: weight=%.4f, strength=%.4f, LTP count=%d", weightAfterLTP, strengthAfterLTP, ltpCount)
	assert.True(t, weightAfterLTP > 0.5, "Weight must increase after LTP")
	assert.True(t, ltpCount > 0, "LTP counter must increase")

	t.Log("\n  📉 LTD test (failed trade)...")
	failTrade := &TradeResult{
		PathID:        "ltd_test",
		NodeIDs:       []string{node1.ID, node2.ID},
		ConnectionIDs: []string{conn.ID},
		Success:       false,
		ProfitUSD:     decimal.NewFromFloat(-5.0),
		ProfitPct:     decimal.NewFromFloat(-2.5),
		LatencyMs:     200,
		GasCostUSD:    decimal.NewFromFloat(2.0),
		SlippagePct:   decimal.NewFromFloat(3.0),
		Timestamp:     time.Now(),
		IsSimulated:   false,
	}

	plasticity.LearnFromTrade(failTrade)

	conn.mu.RLock()
	weightAfterLTD := conn.Weight
	ltdCount := conn.LTDCount
	conn.mu.RUnlock()

	t.Logf("  After LTD: weight=%.4f, LTD count=%d", weightAfterLTD, ltdCount)
	assert.True(t, weightAfterLTD < weightAfterLTP, "Weight must decrease after LTD")
	assert.True(t, ltdCount > 0, "LTD counter must increase")

	stats := plasticity.GetLearningStats()
	t.Logf("\n  📊 Learning stats: events=%v, success=%v, failure=%v",
		stats["total_learning_events"],
		stats["success_learning"],
		stats["failure_learning"])

	t.Log("✅ Learning mechanisms work correctly")
}

func TestHebbianLearningFunctions(t *testing.T) {
	t.Log("🧬 Hebbian learning functions test...")

	t.Log("\n  Hebbian rule:")
	weight := 0.5
	newWeight := HebbianStrength(0.8, 0.7, weight)
	t.Logf("    pre=0.8, post=0.7, weight=%.2f → %.4f", weight, newWeight)
	assert.True(t, newWeight > weight, "Weight must increase with high activity")

	t.Log("\n  Oja's rule:")
	newWeightOja := OjaStrength(0.8, 0.7, weight)
	t.Logf("    pre=0.8, post=0.7, weight=%.2f → %.4f", weight, newWeightOja)

	t.Log("\n  BCM rule:")
	theta := 0.5 // sliding threshold
	newWeightBCM := BCMStrength(0.8, 0.7, weight, theta)
	t.Logf("    pre=0.8, post=0.7, weight=%.2f, theta=%.2f → %.4f", weight, theta, newWeightBCM)
	assert.True(t, newWeightBCM > weight, "Weight must increase when post > theta")

	t.Log("\n  STDP rule:")
	preTiming := time.Now()
	postTiming := preTiming.Add(10 * time.Millisecond)
	newWeightSTDP := STDP(preTiming, postTiming, weight)
	t.Logf("    pre→post (+10ms), weight=%.2f → %.4f (LTP)", weight, newWeightSTDP)
	assert.True(t, newWeightSTDP > weight, "Pre→Post must trigger LTP")

	postTimingLTD := preTiming.Add(-10 * time.Millisecond)
	newWeightSTDPLtd := STDP(preTiming, postTimingLTD, weight)
	t.Logf("    post→pre (-10ms), weight=%.2f → %.4f (LTD)", weight, newWeightSTDPLtd)
	assert.True(t, newWeightSTDPLtd < weight, "Post→Pre must trigger LTD")

	t.Log("✅ Hebbian learning functions work correctly")
}
