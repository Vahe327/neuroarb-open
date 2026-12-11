package brain

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestMaturityStageConstants(t *testing.T) {
	assert.Equal(t, MaturityStage("embryo"), StageEmbryo)
	assert.Equal(t, MaturityStage("infant"), StageInfant)
	assert.Equal(t, MaturityStage("child"), StageChild)
	assert.Equal(t, MaturityStage("teen"), StageTeen)
	assert.Equal(t, MaturityStage("adult"), StageAdult)
	assert.Equal(t, MaturityStage("master"), StageMaster)
}

func TestGetMaturityLimits(t *testing.T) {
	testCases := []struct {
		stage    MaturityStage
		expected string
	}{
		{StageEmbryo, "0"},
		{StageInfant, "10"},
		{StageChild, "100"},
		{StageTeen, "500"},
		{StageAdult, "10000"},
		{StageMaster, "100000"},
	}

	for _, tc := range testCases {
		t.Run(string(tc.stage), func(t *testing.T) {
			maxTrade, _ := GetMaturityLimits(tc.stage)
			assert.Equal(t, tc.expected, maxTrade.String())
		})
	}
}

func TestBrainConfigDecimalTypes(t *testing.T) {
	config := &BrainConfig{
		MaturityStage:  StageEmbryo,
		BirthTime:      time.Now(),
		LearningRate:   0.05,
		DecayRate:      0.001,
		LifeForceDecay: 0.001,
		BirthThreshold: 0.7,
		DeathThreshold: 0.1,
		MaxNodes:       1000,
		MaxConnections: 5000,
		MaxTradeUSD:    decimal.NewFromFloat(100),
		MinProfitUSD:   decimal.NewFromFloat(5),
		MaxSlippagePct: decimal.NewFromFloat(1),
	}

	// Verify decimal types are used
	assert.IsType(t, decimal.Decimal{}, config.MaxTradeUSD)
	assert.IsType(t, decimal.Decimal{}, config.MinProfitUSD)
	assert.IsType(t, decimal.Decimal{}, config.MaxSlippagePct)
}

func TestTradeResultTypes(t *testing.T) {
	result := &TradeResult{
		PathID:      "path123",
		Success:     true,
		ProfitUSD:   decimal.NewFromFloat(10.50),
		ProfitPct:   decimal.NewFromFloat(5.0),
		LatencyMs:   150,
		GasCostUSD:  decimal.NewFromFloat(0.50),
		SlippagePct: decimal.NewFromFloat(0.3),
		Timestamp:   time.Now(),
		IsSimulated: false,
	}

	assert.True(t, result.Success)
	assert.Equal(t, "path123", result.PathID)
	assert.Equal(t, int64(150), result.LatencyMs)
	assert.IsType(t, decimal.Decimal{}, result.ProfitUSD)
	assert.IsType(t, decimal.Decimal{}, result.GasCostUSD)
}

func TestNodeTypes(t *testing.T) {
	node := &Node{
		ID:          "node123",
		Type:        NodeTypePool,
		Address:     "0xtoken123",
		Chain:       "bsc",
		DEX:         "pancakeswap",
		LifeForce:   0.8,
		Confidence:  0.7,
		TradeCount:  10,
		TotalProfit: decimal.NewFromFloat(50.0),
	}

	assert.Equal(t, "node123", node.ID)
	assert.Equal(t, NodeTypePool, node.Type)
	assert.Equal(t, "bsc", node.Chain)
	assert.IsType(t, decimal.Decimal{}, node.TotalProfit)
}

func TestConnectionTypes(t *testing.T) {
	conn := &Connection{
		ID:              "conn123",
		SourceID:        "node1",
		TargetID:        "node2",
		Weight:          0.5,
		Strength:        0.7,
		ActivationCount: 10,
		SuccessCount:    8,
		FailCount:       2,
		LTPCount:        10,
		LTDCount:        5,
	}

	assert.Equal(t, "conn123", conn.ID)
	assert.Equal(t, float64(0.5), conn.Weight)
	assert.Equal(t, float64(0.7), conn.Strength)
	assert.Equal(t, 10, conn.LTPCount)
}

func TestDecimalPrecision(t *testing.T) {
	// Test that decimal maintains precision for financial calculations
	maxTrade, err := decimal.NewFromString("100.123456789012345678")
	assert.NoError(t, err)

	minProfit, err := decimal.NewFromString("5.987654321098765432")
	assert.NoError(t, err)

	// Verify full precision is maintained
	assert.Equal(t, "100.123456789012345678", maxTrade.String())
	assert.Equal(t, "5.987654321098765432", minProfit.String())

	// Test arithmetic maintains precision
	result := maxTrade.Sub(minProfit)
	assert.True(t, result.GreaterThan(decimal.NewFromFloat(94)))
}

func TestNodeTypeConstants(t *testing.T) {
	assert.Equal(t, NodeType("pool"), NodeTypePool)
	assert.Equal(t, NodeType("token"), NodeTypeToken)
	assert.Equal(t, NodeType("dex"), NodeTypeDEX)
	assert.Equal(t, NodeType("path"), NodeTypePath)
	assert.Equal(t, NodeType("chain"), NodeTypeChain)
	assert.Equal(t, NodeType("resolver"), NodeTypeResolver)
}

func TestGetMaturityFromAge(t *testing.T) {
	now := time.Now()

	testCases := []struct {
		name      string
		birthTime time.Time
		expected  MaturityStage
	}{
		{"embryo_new", now.Add(-1 * time.Hour), StageEmbryo},
		{"embryo_24h", now.Add(-24 * time.Hour), StageEmbryo},
		{"infant_3d", now.Add(-3 * 24 * time.Hour), StageInfant},
		{"child_14d", now.Add(-14 * 24 * time.Hour), StageChild},
		{"teen_60d", now.Add(-60 * 24 * time.Hour), StageTeen},
		{"adult_120d", now.Add(-120 * 24 * time.Hour), StageAdult},
		{"master_200d", now.Add(-200 * 24 * time.Hour), StageMaster},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stage := GetMaturityFromAge(tc.birthTime)
			assert.Equal(t, tc.expected, stage)
		})
	}
}

func TestBrainStatsInit(t *testing.T) {
	stats := BrainStats{
		TotalNodes:       100,
		TotalConnections: 500,
		TotalPaths:       50,
		ActiveNodes:      80,
		HealthyNodes:     70,
		DyingNodes:       5,
		MaturityStage:    StageAdult,
		AgeHours:         2400.0,
		TotalTrades:      1000,
		SuccessfulTrades: 800,
		FailedTrades:     200,
		SuccessRate:      0.8,
		TotalProfit:      decimal.NewFromFloat(5000.0),
		TotalLoss:        decimal.NewFromFloat(500.0),
		NetProfit:        decimal.NewFromFloat(4500.0),
		LastUpdate:       time.Now(),
	}

	assert.Equal(t, 100, stats.TotalNodes)
	assert.Equal(t, StageAdult, stats.MaturityStage)
	assert.IsType(t, decimal.Decimal{}, stats.TotalProfit)
	assert.IsType(t, decimal.Decimal{}, stats.NetProfit)
}

func TestUserFlagsInit(t *testing.T) {
	flags := UserFlags{
		MaxTradeUSD:        decimal.NewFromFloat(1000),
		MaxDailyLossUSD:    decimal.NewFromFloat(100),
		MaxSingleLossUSD:   decimal.NewFromFloat(50),
		MaxSlippagePct:     decimal.NewFromFloat(3.0),
		AllowedChains:      []string{"bsc", "ton", "arbitrum"},
		BlockedTokens:      []string{},
		AllowedDEXes:       []string{"pancakeswap_v2", "dedust", "stonfi"},
		SwapAccessLevel:    1,
		MaxAutoTradesDaily: 100,
		RequireSimulation:  true,
		HoneypotCheckLevel: 2,
		UpdatedAt:          time.Now(),
	}

	assert.IsType(t, decimal.Decimal{}, flags.MaxTradeUSD)
	assert.Equal(t, 3, len(flags.AllowedChains))
	assert.Equal(t, 1, flags.SwapAccessLevel)
	assert.True(t, flags.RequireSimulation)
}

func TestArbitrageSignalInit(t *testing.T) {
	signal := ArbitrageSignal{
		ID:             "sig123",
		ExpectedProfit: decimal.NewFromFloat(10.50),
		Confidence:     0.85,
		BrainScore:     0.90,
		AmountIn:       decimal.NewFromFloat(100),
		MinAmountOut:   decimal.NewFromFloat(109),
		MaxSlippage:    decimal.NewFromFloat(1.0),
		GasBudget:      decimal.NewFromFloat(2.0),
		ShouldExecute:  true,
		Reason:         "High confidence",
		DetectedAt:     time.Now(),
	}

	assert.Equal(t, "sig123", signal.ID)
	assert.True(t, signal.ShouldExecute)
	assert.IsType(t, decimal.Decimal{}, signal.ExpectedProfit)
	assert.IsType(t, decimal.Decimal{}, signal.AmountIn)
}

func TestPathTemplateInit(t *testing.T) {
	path := PathTemplate{
		ID:             "path123",
		Nodes:          []string{"node1", "node2", "node3"},
		Pools:          []string{"pool1", "pool2"},
		DEXes:          []string{"pancakeswap_v2", "biswap"},
		TokenPath:      []string{"token0", "token1", "token0"},
		Chain:          "bsc",
		TotalWeight:    0.75,
		AvgConfidence:  0.80,
		ExecutionCount: 100,
		SuccessCount:   85,
		TotalProfit:    decimal.NewFromFloat(500.0),
		AvgLatencyMs:   150,
		CreatedAt:      time.Now(),
	}

	assert.Equal(t, "path123", path.ID)
	assert.Equal(t, "bsc", path.Chain)
	assert.Equal(t, 3, len(path.Nodes))
	assert.Equal(t, 2, len(path.DEXes))
	assert.IsType(t, decimal.Decimal{}, path.TotalProfit)
}

func TestSimulationResultInit(t *testing.T) {
	sim := SimulationResult{
		PathID:            "path123",
		ExpectedProfit:    decimal.NewFromFloat(10.50),
		EstimatedGas:      decimal.NewFromFloat(1.50),
		EstimatedSlippage: decimal.NewFromFloat(0.5),
		WouldBeSuccess:    true,
		BlockNumber:       12345678,
		Timestamp:         time.Now(),
	}

	assert.Equal(t, "path123", sim.PathID)
	assert.True(t, sim.WouldBeSuccess)
	assert.IsType(t, decimal.Decimal{}, sim.ExpectedProfit)
	assert.IsType(t, decimal.Decimal{}, sim.EstimatedGas)
}

// NodeManager tests

func TestNewNodeManager(t *testing.T) {
	nm := NewNodeManager()
	require.NotNil(t, nm)
	assert.Equal(t, 0, nm.Count())
}

func TestNodeManagerCreateNode(t *testing.T) {
	nm := NewNodeManager()

	node, err := nm.CreateNode(NodeTypePool, "bsc", "0xPool1", "pancakeswap", "0xA", "0xB", "test")
	require.NoError(t, err)
	require.NotNil(t, node)

	assert.NotEmpty(t, node.ID)
	assert.Equal(t, NodeTypePool, node.Type)
	assert.Equal(t, "bsc", node.Chain)
	assert.Equal(t, "0xPool1", node.Address)
	assert.Equal(t, "pancakeswap", node.DEX)
	assert.Equal(t, 1.0, node.LifeForce)
	assert.Equal(t, 0.5, node.Confidence)
	assert.Equal(t, 1, nm.Count())
}

func TestNodeManagerCreateNodeDuplicate(t *testing.T) {
	nm := NewNodeManager()

	_, err := nm.CreateNode(NodeTypePool, "bsc", "0xPool1", "pancakeswap", "0xA", "0xB", "test")
	require.NoError(t, err)

	// Same chain+address must return an error.
	existing, err := nm.CreateNode(NodeTypePool, "bsc", "0xPool1", "biswap", "0xC", "0xD", "dup")
	require.Error(t, err)
	assert.NotNil(t, existing) // returns existing node
	assert.Equal(t, 1, nm.Count())
}

func TestNodeManagerGetNode(t *testing.T) {
	nm := NewNodeManager()

	node, _ := nm.CreateNode(NodeTypePool, "bsc", "0xPool1", "pancakeswap", "0xA", "0xB", "test")

	found := nm.GetNode(node.ID)
	assert.NotNil(t, found)
	assert.Equal(t, node.ID, found.ID)

	notFound := nm.GetNode("nonexistent")
	assert.Nil(t, notFound)
}

func TestNodeManagerGetNodesByType(t *testing.T) {
	nm := NewNodeManager()

	nm.CreateNode(NodeTypePool, "bsc", "0x1", "pancakeswap", "0xA", "0xB", "pool")
	nm.CreateNode(NodeTypePool, "bsc", "0x2", "biswap", "0xA", "0xC", "pool2")
	nm.CreateNode(NodeTypeToken, "bsc", "0xA", "", "", "", "token")

	pools := nm.GetNodesByType(NodeTypePool)
	assert.Equal(t, 2, len(pools))

	tokens := nm.GetNodesByType(NodeTypeToken)
	assert.Equal(t, 1, len(tokens))

	dexes := nm.GetNodesByType(NodeTypeDEX)
	assert.Nil(t, dexes)
}

func TestNodeManagerGetNodesByChain(t *testing.T) {
	nm := NewNodeManager()

	nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xA", "0xB", "bsc pool")
	nm.CreateNode(NodeTypePool, "bsc", "0x2", "dex", "0xA", "0xC", "bsc pool 2")
	nm.CreateNode(NodeTypePool, "arbitrum", "0x3", "dex", "0xD", "0xE", "arb pool")

	bscNodes := nm.GetNodesByChain("bsc")
	assert.Equal(t, 2, len(bscNodes))

	arbNodes := nm.GetNodesByChain("arbitrum")
	assert.Equal(t, 1, len(arbNodes))

	tonNodes := nm.GetNodesByChain("ton")
	assert.Nil(t, tonNodes)
}

func TestNodeManagerGetNodesByToken(t *testing.T) {
	nm := NewNodeManager()

	nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xWBNB", "0xUSDT", "pool1")
	nm.CreateNode(NodeTypePool, "bsc", "0x2", "dex", "0xWBNB", "0xBUSD", "pool2")
	nm.CreateNode(NodeTypePool, "bsc", "0x3", "dex", "0xETH", "0xUSDT", "pool3")

	wbnbPools := nm.GetNodesByToken("0xWBNB")
	assert.Equal(t, 2, len(wbnbPools))

	usdtPools := nm.GetNodesByToken("0xUSDT")
	assert.Equal(t, 2, len(usdtPools))

	ethPools := nm.GetNodesByToken("0xETH")
	assert.Equal(t, 1, len(ethPools))
}

func TestNodeManagerGetNodesByDEX(t *testing.T) {
	nm := NewNodeManager()

	nm.CreateNode(NodeTypePool, "bsc", "0x1", "pancakeswap", "0xA", "0xB", "ps1")
	nm.CreateNode(NodeTypePool, "bsc", "0x2", "pancakeswap", "0xC", "0xD", "ps2")
	nm.CreateNode(NodeTypePool, "bsc", "0x3", "biswap", "0xE", "0xF", "bs1")

	psNodes := nm.GetNodesByDEX("pancakeswap")
	assert.Equal(t, 2, len(psNodes))

	bsNodes := nm.GetNodesByDEX("biswap")
	assert.Equal(t, 1, len(bsNodes))
}

func TestNodeManagerGetConnectedPools(t *testing.T) {
	nm := NewNodeManager()

	pool1, _ := nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xWBNB", "0xUSDT", "pool1")
	nm.CreateNode(NodeTypePool, "bsc", "0x2", "dex", "0xWBNB", "0xBUSD", "pool2")
	nm.CreateNode(NodeTypePool, "bsc", "0x3", "dex", "0xETH", "0xDAI", "pool3")

	connected := nm.GetConnectedPools(pool1)
	assert.Equal(t, 1, len(connected)) // pool2 shares WBNB
}

func TestNodeManagerUpdateNodeActivity(t *testing.T) {
	nm := NewNodeManager()
	node, _ := nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xA", "0xB", "test")

	err := nm.UpdateNodeActivity(node.ID, 0.5)
	require.NoError(t, err)

	found := nm.GetNode(node.ID)
	assert.Equal(t, 0.5, found.Activity)
	assert.Greater(t, found.LifeForce, 1.0-0.01) // LifeForce increased slightly

	// Non-existent node
	err = nm.UpdateNodeActivity("fake", 0.1)
	require.Error(t, err)
}

func TestNodeManagerRecordTradeResult(t *testing.T) {
	nm := NewNodeManager()
	node, _ := nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xA", "0xB", "test")

	// Successful trade
	err := nm.RecordTradeResult(node.ID, true, decimal.NewFromFloat(5.0), decimal.NewFromFloat(10.0))
	require.NoError(t, err)

	found := nm.GetNode(node.ID)
	assert.Equal(t, 1, found.TradeCount)
	assert.Equal(t, 1, found.SuccessCount)
	assert.True(t, found.TotalProfit.Equal(decimal.NewFromFloat(10.0)))
	assert.Greater(t, found.Confidence, 0.5) // increased from 0.5

	// Failed trade
	err = nm.RecordTradeResult(node.ID, false, decimal.NewFromFloat(-3.0), decimal.NewFromFloat(5.0))
	require.NoError(t, err)

	found = nm.GetNode(node.ID)
	assert.Equal(t, 2, found.TradeCount)
	assert.Equal(t, 1, found.FailCount)
	assert.True(t, found.TotalLoss.Equal(decimal.NewFromFloat(5.0)))
}

func TestNodeManagerUpdateNodeConfidence(t *testing.T) {
	nm := NewNodeManager()
	node, _ := nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xA", "0xB", "test")

	err := nm.UpdateNodeConfidence(node.ID, 0.3)
	require.NoError(t, err)

	found := nm.GetNode(node.ID)
	assert.Equal(t, 0.8, found.Confidence) // 0.5 + 0.3

	// Test clamping at 1.0
	err = nm.UpdateNodeConfidence(node.ID, 0.5)
	require.NoError(t, err)
	found = nm.GetNode(node.ID)
	assert.Equal(t, 1.0, found.Confidence) // clamped
}

func TestNodeManagerApplyDecay(t *testing.T) {
	nm := NewNodeManager()
	node, _ := nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xA", "0xB", "test")

	// Set last update to 48h ago so decay has visible effect
	nm.mu.Lock()
	node.mu.Lock()
	node.LastUpdateTime = time.Now().Add(-48 * time.Hour)
	node.mu.Unlock()
	nm.mu.Unlock()

	nm.ApplyDecay(0.1)

	found := nm.GetNode(node.ID)
	assert.Less(t, found.LifeForce, 1.0) // should have decayed
}

func TestNodeManagerGetDyingNodes(t *testing.T) {
	nm := NewNodeManager()
	node, _ := nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xA", "0xB", "test")

	// Set low life force
	nm.mu.Lock()
	node.mu.Lock()
	node.LifeForce = 0.05
	node.mu.Unlock()
	nm.mu.Unlock()

	dying := nm.GetDyingNodes(0.1)
	assert.Equal(t, 1, len(dying))
}

func TestNodeManagerGetActiveNodes(t *testing.T) {
	nm := NewNodeManager()
	node, _ := nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xA", "0xB", "test")

	nm.UpdateNodeActivity(node.ID, 0.5)

	active := nm.GetActiveNodes(0.3)
	assert.Equal(t, 1, len(active))

	active = nm.GetActiveNodes(0.6)
	assert.Equal(t, 0, len(active))
}

func TestNodeManagerRemoveNode(t *testing.T) {
	nm := NewNodeManager()
	node, _ := nm.CreateNode(NodeTypePool, "bsc", "0x1", "pancakeswap", "0xA", "0xB", "test")

	err := nm.RemoveNode(node.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, nm.Count())

	// Verify all indexes are cleaned
	assert.Nil(t, nm.GetNode(node.ID))
	assert.Empty(t, nm.GetNodesByDEX("pancakeswap"))
	assert.Empty(t, nm.GetNodesByChain("bsc"))
}

func TestNodeManagerGetStats(t *testing.T) {
	nm := NewNodeManager()
	nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xA", "0xB", "test")

	stats := nm.GetStats()
	assert.Equal(t, 1, stats["total_nodes"])
	assert.NotNil(t, stats["by_type"])
	assert.NotNil(t, stats["by_chain"])
}

func TestNodeManagerGetAllNodes(t *testing.T) {
	nm := NewNodeManager()
	nm.CreateNode(NodeTypePool, "bsc", "0x1", "dex", "0xA", "0xB", "n1")
	nm.CreateNode(NodeTypePool, "bsc", "0x2", "dex", "0xC", "0xD", "n2")

	all := nm.GetAllNodes()
	assert.Equal(t, 2, len(all))
}

// ConnectionManager tests

func TestNewConnectionManager(t *testing.T) {
	cm := NewConnectionManager()
	require.NotNil(t, cm)
	assert.Equal(t, 0, cm.Count())
}

func TestConnectionManagerCreateConnection(t *testing.T) {
	cm := NewConnectionManager()

	conn, err := cm.CreateConnection("nodeA", "nodeB", 0.5)
	require.NoError(t, err)
	require.NotNil(t, conn)

	assert.NotEmpty(t, conn.ID)
	assert.Equal(t, "nodeA", conn.SourceID)
	assert.Equal(t, "nodeB", conn.TargetID)
	assert.Equal(t, 0.5, conn.Weight)
	assert.Equal(t, 0.5, conn.Strength)
	assert.Equal(t, 1, cm.Count())
}

func TestConnectionManagerCreateConnectionDuplicate(t *testing.T) {
	cm := NewConnectionManager()

	conn1, _ := cm.CreateConnection("nodeA", "nodeB", 0.5)
	conn2, _ := cm.CreateConnection("nodeA", "nodeB", 0.8) // duplicate pair

	assert.Equal(t, conn1.ID, conn2.ID) // returns existing
	assert.Equal(t, 1, cm.Count())
}

func TestConnectionManagerCreateConnectionWeightClamped(t *testing.T) {
	cm := NewConnectionManager()

	conn, _ := cm.CreateConnection("a", "b", 5.0) // should clamp to 1
	assert.Equal(t, 1.0, conn.Weight)

	conn2, _ := cm.CreateConnection("c", "d", -5.0) // should clamp to -1
	assert.Equal(t, -1.0, conn2.Weight)
}

func TestConnectionManagerGetConnection(t *testing.T) {
	cm := NewConnectionManager()

	conn, _ := cm.CreateConnection("a", "b", 0.5)

	found := cm.GetConnection(conn.ID)
	assert.NotNil(t, found)

	notFound := cm.GetConnection("fake")
	assert.Nil(t, notFound)
}

func TestConnectionManagerGetConnectionByPair(t *testing.T) {
	cm := NewConnectionManager()
	cm.CreateConnection("a", "b", 0.5)

	found := cm.GetConnectionByPair("a", "b")
	assert.NotNil(t, found)

	notFound := cm.GetConnectionByPair("b", "a") // different direction
	assert.Nil(t, notFound)
}

func TestConnectionManagerGetOutgoingIncoming(t *testing.T) {
	cm := NewConnectionManager()
	cm.CreateConnection("a", "b", 0.5)
	cm.CreateConnection("a", "c", 0.3)
	cm.CreateConnection("b", "c", 0.4)

	outgoing := cm.GetOutgoingConnections("a")
	assert.Equal(t, 2, len(outgoing))

	incoming := cm.GetIncomingConnections("c")
	assert.Equal(t, 2, len(incoming))

	none := cm.GetOutgoingConnections("z")
	assert.Nil(t, none)
}

func TestConnectionManagerActivate(t *testing.T) {
	cm := NewConnectionManager()
	conn, _ := cm.CreateConnection("a", "b", 0.5)

	err := cm.Activate(conn.ID, true)
	require.NoError(t, err)

	found := cm.GetConnection(conn.ID)
	assert.Equal(t, 1, found.ActivationCount)
	assert.Equal(t, 1, found.SuccessCount)

	err = cm.Activate(conn.ID, false)
	require.NoError(t, err)
	found = cm.GetConnection(conn.ID)
	assert.Equal(t, 2, found.ActivationCount)
	assert.Equal(t, 1, found.FailCount)

	err = cm.Activate("fake", true)
	require.Error(t, err)
}

func TestConnectionManagerApplyLTP(t *testing.T) {
	cm := NewConnectionManager()
	conn, _ := cm.CreateConnection("a", "b", 0.5)

	err := cm.ApplyLTP(conn.ID, 0.2)
	require.NoError(t, err)

	found := cm.GetConnection(conn.ID)
	assert.Equal(t, 0.7, found.Weight)   // 0.5 + 0.2
	assert.Equal(t, 0.6, found.Strength) // 0.5 + 0.2*0.5
	assert.Equal(t, 1, found.LTPCount)

	err = cm.ApplyLTP("fake", 0.1)
	require.Error(t, err)
}

func TestConnectionManagerApplyLTD(t *testing.T) {
	cm := NewConnectionManager()
	conn, _ := cm.CreateConnection("a", "b", 0.5)

	err := cm.ApplyLTD(conn.ID, 0.2)
	require.NoError(t, err)

	found := cm.GetConnection(conn.ID)
	assert.InDelta(t, 0.3, found.Weight, 0.001)   // 0.5 - 0.2
	assert.InDelta(t, 0.4, found.Strength, 0.001) // 0.5 - 0.2*0.5
	assert.Equal(t, 1, found.LTDCount)
}

func TestConnectionManagerApplyDecay(t *testing.T) {
	cm := NewConnectionManager()
	conn, _ := cm.CreateConnection("a", "b", 0.8)

	// Set last activation to 48h ago
	cm.mu.Lock()
	conn.mu.Lock()
	conn.LastActivation = time.Now().Add(-48 * time.Hour)
	conn.mu.Unlock()
	cm.mu.Unlock()

	cm.ApplyDecay(0.1)

	found := cm.GetConnection(conn.ID)
	assert.Less(t, found.Strength, 0.5)
}

func TestConnectionManagerGetWeakStrongConnections(t *testing.T) {
	cm := NewConnectionManager()
	conn1, _ := cm.CreateConnection("a", "b", 0.5)
	conn2, _ := cm.CreateConnection("c", "d", 0.5)

	// Make conn1 strong, conn2 weak
	cm.ApplyLTP(conn1.ID, 0.4)
	cm.ApplyLTD(conn2.ID, 0.3)

	strong := cm.GetStrongConnections(0.6)
	assert.Equal(t, 1, len(strong))

	weak := cm.GetWeakConnections(0.4)
	assert.Equal(t, 1, len(weak))
}

func TestConnectionManagerRemoveConnection(t *testing.T) {
	cm := NewConnectionManager()
	conn, _ := cm.CreateConnection("a", "b", 0.5)

	err := cm.RemoveConnection(conn.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, cm.Count())

	// Verify indexes cleaned
	assert.Nil(t, cm.GetConnectionByPair("a", "b"))

	err = cm.RemoveConnection("fake")
	require.Error(t, err)
}

func TestConnectionManagerRemoveConnectionsByNode(t *testing.T) {
	cm := NewConnectionManager()
	cm.CreateConnection("a", "b", 0.5)
	cm.CreateConnection("a", "c", 0.3)
	cm.CreateConnection("b", "c", 0.4)

	removed := cm.RemoveConnectionsByNode("a")
	assert.Equal(t, 2, removed)    // a->b, a->c
	assert.Equal(t, 1, cm.Count()) // b->c remains
}

func TestConnectionManagerGetPathWeight(t *testing.T) {
	cm := NewConnectionManager()
	cm.CreateConnection("a", "b", 0.8)
	cm.CreateConnection("b", "c", 0.6)

	weight := cm.GetPathWeight([]string{"a", "b", "c"})
	assert.Greater(t, weight, 0.0)

	// Single node path
	weight = cm.GetPathWeight([]string{"a"})
	assert.Equal(t, 0.0, weight)

	// Missing connection in path
	weight = cm.GetPathWeight([]string{"a", "c"})
	assert.Equal(t, 0.0, weight)
}

func TestConnectionManagerGetStats(t *testing.T) {
	cm := NewConnectionManager()
	cm.CreateConnection("a", "b", 0.5)

	stats := cm.GetStats()
	assert.Equal(t, 1, stats["total_connections"])
}

func TestConnectionManagerGetAllConnections(t *testing.T) {
	cm := NewConnectionManager()
	cm.CreateConnection("a", "b", 0.5)
	cm.CreateConnection("c", "d", 0.3)

	all := cm.GetAllConnections()
	assert.Equal(t, 2, len(all))
}

// Concurrent NodeManager tests

func TestConcurrentNodeManagerOps(t *testing.T) {
	nm := NewNodeManager()

	var wg sync.WaitGroup

	// Concurrent creation
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			addr := fmt.Sprintf("0x%d", idx)
			nm.CreateNode(NodeTypePool, "bsc", addr, "dex", "0xA", "0xB", "concurrent")
		}(i)
	}
	wg.Wait()
	assert.Equal(t, 50, nm.Count())

	// Concurrent reads
	nodes := nm.GetAllNodes()
	for i := 0; i < 50; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			nm.GetNodesByChain("bsc")
		}()
		go func() {
			defer wg.Done()
			nm.GetNodesByType(NodeTypePool)
		}()
		go func(idx int) {
			defer wg.Done()
			if idx < len(nodes) {
				nm.GetNode(nodes[idx].ID)
			}
		}(i)
	}
	wg.Wait()
}

func TestConcurrentConnectionManagerOps(t *testing.T) {
	cm := NewConnectionManager()

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			src := fmt.Sprintf("node%d", idx)
			dst := fmt.Sprintf("node%d", idx+100)
			cm.CreateConnection(src, dst, 0.5)
		}(i)
	}
	wg.Wait()
	assert.Equal(t, 50, cm.Count())

	// Concurrent reads
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			cm.GetStats()
		}()
		go func() {
			defer wg.Done()
			cm.GetAllConnections()
		}()
	}
	wg.Wait()
}

// MLClient tests (circuit breaker, stats - no real gRPC)

func TestNewMLClient(t *testing.T) {
	l, _ := zap.NewDevelopment()
	client := NewMLClient("/tmp/test.sock", "", l)
	require.NotNil(t, client)
	assert.False(t, client.IsConnected())
}

func TestMLClientGetStats(t *testing.T) {
	l, _ := zap.NewDevelopment()
	client := NewMLClient("/tmp/test.sock", "", l)
	stats := client.GetStats()
	require.NotNil(t, stats)
	assert.Equal(t, false, stats["connected"])
	assert.Equal(t, int64(0), stats["total_calls"])
}

// DefaultBrainConfig / DefaultUserFlags

func TestDefaultBrainConfig(t *testing.T) {
	cfg := DefaultBrainConfig()
	require.NotNil(t, cfg)

	assert.Equal(t, StageEmbryo, cfg.MaturityStage)
	assert.True(t, cfg.MaxTradeUSD.GreaterThan(decimal.Zero))
	assert.Greater(t, cfg.LearningRate, 0.0)
	assert.Greater(t, cfg.MaxNodes, 0)
	assert.Greater(t, cfg.MaxConnections, 0)
}

func TestDefaultUserFlags(t *testing.T) {
	flags := DefaultUserFlags()
	require.NotNil(t, flags)

	assert.True(t, flags.MaxTradeUSD.GreaterThan(decimal.Zero))
	assert.True(t, flags.RequireSimulation)
	assert.Greater(t, flags.HoneypotCheckLevel, 0)
	assert.Greater(t, len(flags.AllowedChains), 0)
}

// Benchmarks

func BenchmarkNodeManagerCreateNode(b *testing.B) {
	nm := NewNodeManager()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		addr := fmt.Sprintf("0xBench%d", i)
		nm.CreateNode(NodeTypePool, "bsc", addr, "dex", "0xA", "0xB", "bench")
	}
}

func BenchmarkNodeManagerGetNodesByChain(b *testing.B) {
	nm := NewNodeManager()
	for i := 0; i < 1000; i++ {
		addr := fmt.Sprintf("0x%d", i)
		nm.CreateNode(NodeTypePool, "bsc", addr, "dex", "0xA", "0xB", "bench")
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		nm.GetNodesByChain("bsc")
	}
}

func BenchmarkConnectionManagerCreateConnection(b *testing.B) {
	cm := NewConnectionManager()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		src := fmt.Sprintf("src%d", i)
		dst := fmt.Sprintf("dst%d", i)
		cm.CreateConnection(src, dst, 0.5)
	}
}

func BenchmarkConnectionManagerActivate(b *testing.B) {
	cm := NewConnectionManager()
	conn, _ := cm.CreateConnection("a", "b", 0.5)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cm.Activate(conn.ID, i%2 == 0)
	}
}

func BenchmarkConnectionManagerGetPathWeight(b *testing.B) {
	cm := NewConnectionManager()
	nodeIDs := []string{"a", "b", "c", "d", "e"}
	for i := 0; i < len(nodeIDs)-1; i++ {
		cm.CreateConnection(nodeIDs[i], nodeIDs[i+1], 0.5)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cm.GetPathWeight(nodeIDs)
	}
}

func BenchmarkConcurrentNodeManagerReads(b *testing.B) {
	nm := NewNodeManager()
	for i := 0; i < 500; i++ {
		addr := fmt.Sprintf("0x%d", i)
		nm.CreateNode(NodeTypePool, "bsc", addr, "dex", "0xA", "0xB", "bench")
	}

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			nm.GetNodesByChain("bsc")
		}
	})
}
