package executor

import (
	"math/big"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"

	"neuroarb/internal/detector"
)

func TestExecutionStatusConstants(t *testing.T) {
	assert.Equal(t, ExecutionStatus("pending"), ExecutionStatusPending)
	assert.Equal(t, ExecutionStatus("submitted"), ExecutionStatusSubmitted)
	assert.Equal(t, ExecutionStatus("confirmed"), ExecutionStatusConfirmed)
	assert.Equal(t, ExecutionStatus("failed"), ExecutionStatusFailed)
	assert.Equal(t, ExecutionStatus("reverted"), ExecutionStatusReverted)
	assert.Equal(t, ExecutionStatus("timeout"), ExecutionStatusTimeout)
	assert.Equal(t, ExecutionStatus("cancelled"), ExecutionStatusCancelled)
}

func TestExecutionResultInit(t *testing.T) {
	result := &ExecutionResult{
		ID:                "exec123",
		OpportunityID:     "opp123",
		Status:            ExecutionStatusPending,
		SubmittedAt:       time.Now(),
		ExpectedProfitUSD: decimal.NewFromFloat(10.50),
		ActualProfitUSD:   decimal.NewFromFloat(9.80),
		GasCostUSD:        decimal.NewFromFloat(0.70),
		ActualSlippage:    decimal.NewFromFloat(0.5),
	}

	assert.Equal(t, "exec123", result.ID)
	assert.Equal(t, ExecutionStatusPending, result.Status)
	assert.IsType(t, decimal.Decimal{}, result.ExpectedProfitUSD)
	assert.IsType(t, decimal.Decimal{}, result.ActualProfitUSD)
	assert.IsType(t, decimal.Decimal{}, result.GasCostUSD)
	assert.IsType(t, decimal.Decimal{}, result.ActualSlippage)
}

func TestLegResultInit(t *testing.T) {
	leg := &LegResult{
		Index:       0,
		DEX:         "uniswap_v2",
		Pool:        "0xpool123",
		TokenIn:     "0xtoken0",
		TokenOut:    "0xtoken1",
		AmountIn:    big.NewInt(1000000000000000000), // 1 token
		AmountOut:   big.NewInt(1500000000000000000), // 1.5 tokens
		ExpectedOut: big.NewInt(1520000000000000000), // 1.52 tokens
		Slippage:    decimal.NewFromFloat(1.3),
		Status:      ExecutionStatusConfirmed,
		GasUsed:     150000,
		TxHash:      "0xtxhash123",
	}

	assert.Equal(t, 0, leg.Index)
	assert.Equal(t, "uniswap_v2", leg.DEX)
	assert.Equal(t, "0xpool123", leg.Pool)
	assert.IsType(t, decimal.Decimal{}, leg.Slippage)
	assert.Equal(t, "1.3", leg.Slippage.String())
	assert.Equal(t, uint64(150000), leg.GasUsed)
	assert.NotNil(t, leg.AmountIn)
	assert.NotNil(t, leg.AmountOut)
}

func TestExecutorStatsInit(t *testing.T) {
	stats := ExecutorStats{
		TotalExecutions:      100,
		SuccessfulExecutions: 80,
		FailedExecutions:     20,
		TotalProfitUSD:       decimal.NewFromFloat(500.50),
		TotalLossUSD:         decimal.NewFromFloat(50.25),
		TotalGasCostUSD:      decimal.NewFromFloat(45.00),
		AverageProfit:        decimal.NewFromFloat(6.25),
		AverageSlippage:      decimal.NewFromFloat(0.8),
		AverageLatency:       150 * time.Millisecond,
		WinRate:              decimal.NewFromFloat(80.0),
		LastExecutionTime:    time.Now(),
		PendingTransactions:  5,
	}

	assert.Equal(t, uint64(100), stats.TotalExecutions)
	assert.Equal(t, uint64(80), stats.SuccessfulExecutions)
	assert.Equal(t, uint64(20), stats.FailedExecutions)
	assert.IsType(t, decimal.Decimal{}, stats.TotalProfitUSD)
	assert.IsType(t, decimal.Decimal{}, stats.TotalLossUSD)
	assert.IsType(t, decimal.Decimal{}, stats.TotalGasCostUSD)
	assert.IsType(t, decimal.Decimal{}, stats.WinRate)
	assert.Equal(t, 5, stats.PendingTransactions)
}

func TestSwapParamsInit(t *testing.T) {
	params := &SwapParams{
		DEX:          "pancakeswap_v2",
		Router:       "0xrouter123",
		TokenIn:      "0xtoken0",
		TokenOut:     "0xtoken1",
		AmountIn:     big.NewInt(1000000000000000000),
		AmountOutMin: big.NewInt(990000000000000000), // 1% slippage
		Path:         []string{"0xtoken0", "0xtoken1"},
		Recipient:    "0xrecipient",
		Deadline:     uint64(time.Now().Add(5 * time.Minute).Unix()),
		Fee:          3000, // 0.3%
	}

	assert.Equal(t, "pancakeswap_v2", params.DEX)
	assert.Equal(t, "0xrouter123", params.Router)
	assert.NotNil(t, params.AmountIn)
	assert.NotNil(t, params.AmountOutMin)
	assert.Equal(t, uint32(3000), params.Fee)
	assert.Equal(t, 2, len(params.Path))
}

func TestSlippageCalculation(t *testing.T) {
	expected := big.NewInt(1000)
	actual := big.NewInt(985)

	// Slippage = (expected - actual) / expected * 100
	diff := new(big.Int).Sub(expected, actual)
	slippageBps := new(big.Int).Mul(diff, big.NewInt(10000))
	slippageBps.Div(slippageBps, expected)

	// Should be 150 bps = 1.5%
	assert.Equal(t, int64(150), slippageBps.Int64())

	// Convert to decimal for precise percentage
	slippagePct := decimal.NewFromInt(slippageBps.Int64()).Div(decimal.NewFromInt(100))
	assert.Equal(t, "1.5", slippagePct.String())
}

func TestProfitCalculation(t *testing.T) {
	amountIn := big.NewInt(1000000000000000000)  // 1 ETH
	amountOut := big.NewInt(1050000000000000000) // 1.05 ETH
	gasUsed := uint64(150000)
	gasPriceGwei := decimal.NewFromFloat(30)

	// Profit in wei
	profit := new(big.Int).Sub(amountOut, amountIn)
	assert.Equal(t, int64(50000000000000000), profit.Int64()) // 0.05 ETH

	// Gas cost in wei
	gasCostWei := decimal.NewFromInt(int64(gasUsed)).Mul(gasPriceGwei).Mul(decimal.NewFromInt(1e9))
	assert.Equal(t, "4500000000000000", gasCostWei.String()) // 0.0045 ETH

	// Net profit
	profitDec := decimal.NewFromBigInt(profit, 0)
	netProfit := profitDec.Sub(gasCostWei)
	assert.Equal(t, "45500000000000000", netProfit.String()) // 0.0455 ETH
}

func TestNonceManagerInit(t *testing.T) {
	nm := &NonceManager{
		chain:   "bsc",
		address: "0xwallet123",
		current: 100,
		pending: make(map[uint64]time.Time),
	}

	assert.Equal(t, "bsc", nm.chain)
	assert.Equal(t, "0xwallet123", nm.address)
	assert.Equal(t, uint64(100), nm.current)
	assert.NotNil(t, nm.pending)
}

func TestExecutionRequestInit(t *testing.T) {
	opp := &detector.Opportunity{
		ID:    "opp123",
		Chain: "bsc",
	}

	req := &ExecutionRequest{
		Opportunity:        opp,
		AmountIn:           big.NewInt(1000000000000000000),
		MinAmountOut:       big.NewInt(990000000000000000),
		Deadline:           time.Now().Add(5 * time.Minute),
		GasPrice:           big.NewInt(5000000000), // 5 Gwei
		GasPriceMultiplier: decimal.NewFromFloat(1.1),
		MaxGas:             500000,
		UseFlashLoan:       false,
	}

	assert.NotNil(t, req.Opportunity)
	assert.NotNil(t, req.AmountIn)
	assert.NotNil(t, req.MinAmountOut)
	assert.IsType(t, decimal.Decimal{}, req.GasPriceMultiplier)
	assert.Equal(t, uint64(500000), req.MaxGas)
	assert.False(t, req.UseFlashLoan)
}

func TestExecutorConfigInit(t *testing.T) {
	config := ExecutorConfig{
		DefaultGasLimit:    300000,
		GasPriceMultiplier: decimal.NewFromFloat(1.1),
		MaxGasPrice:        100, // 100 Gwei
		UseEIP1559:         true,
		DefaultSlippage:    decimal.NewFromFloat(0.5),
		MaxSlippage:        decimal.NewFromFloat(3.0),
		TxTimeout:          30 * time.Second,
		ConfirmationBlocks: 2,
		MaxRetries:         3,
		RetryDelay:         1 * time.Second,
		SimulateFirst:      true,
		RequireApproval:    true,
		NonceTimeout:       60 * time.Second,
	}

	assert.Equal(t, uint64(300000), config.DefaultGasLimit)
	assert.IsType(t, decimal.Decimal{}, config.GasPriceMultiplier)
	assert.IsType(t, decimal.Decimal{}, config.DefaultSlippage)
	assert.IsType(t, decimal.Decimal{}, config.MaxSlippage)
	assert.True(t, config.UseEIP1559)
	assert.True(t, config.SimulateFirst)
	assert.Equal(t, 3, config.MaxRetries)
}

func TestTradeResultInit(t *testing.T) {
	result := TradeResult{
		ID:             "trade123",
		PathID:         "opp123",
		Chain:          "bsc",
		Pools:          []string{"0xpool1", "0xpool2"},
		DEXes:          []string{"pancakeswap_v2", "biswap"},
		TokenPath:      []string{"0xtoken0", "0xtoken1", "0xtoken0"},
		AmountIn:       decimal.NewFromFloat(100.0),
		AmountOut:      decimal.NewFromFloat(105.0),
		ExpectedProfit: decimal.NewFromFloat(5.5),
		ActualProfit:   decimal.NewFromFloat(5.0),
		ProfitPct:      decimal.NewFromFloat(5.0),
		ActualSlippage: decimal.NewFromFloat(0.8),
		GasCost:        decimal.NewFromFloat(0.5),
		Success:        true,
		TxHash:         "0xtxhash123",
		LatencyMs:      150,
		IsSimulated:    false,
		Timestamp:      time.Now(),
	}

	assert.Equal(t, "trade123", result.ID)
	assert.True(t, result.Success)
	assert.IsType(t, decimal.Decimal{}, result.AmountIn)
	assert.IsType(t, decimal.Decimal{}, result.ActualProfit)
	assert.IsType(t, decimal.Decimal{}, result.GasCost)
	assert.Equal(t, int64(150), result.LatencyMs)
}

func TestExecutionResultToTradeResult(t *testing.T) {
	opp := &detector.Opportunity{
		ID:        "opp123",
		Chain:     "bsc",
		Tokens:    []string{"0xtoken0", "0xtoken1"},
		BaseToken: "0xtoken0",
		Path: []*detector.TradeLeg{
			{
				DEX:      "pancakeswap_v2",
				Pool:     "0xpool1",
				TokenIn:  "0xtoken0",
				TokenOut: "0xtoken1",
			},
			{
				DEX:      "biswap",
				Pool:     "0xpool2",
				TokenIn:  "0xtoken1",
				TokenOut: "0xtoken0",
			},
		},
		OptimalAmountInUSD: decimal.NewFromFloat(100.0),
	}

	// Use SetString for large numbers that overflow int64
	amountIn := new(big.Int)
	amountIn.SetString("100000000000000000000", 10) // 100 * 10^18
	amountOut := new(big.Int)
	amountOut.SetString("110500000000000000000", 10) // 110.5 * 10^18

	execResult := &ExecutionResult{
		ID:                "exec123",
		OpportunityID:     "opp123",
		Opportunity:       opp,
		Status:            ExecutionStatusConfirmed,
		ActualProfitUSD:   decimal.NewFromFloat(10.50),
		ExpectedProfitUSD: decimal.NewFromFloat(11.00),
		GasCostUSD:        decimal.NewFromFloat(2.00),
		ActualSlippage:    decimal.NewFromFloat(0.8),
		TxHash:            "0xtxhash123",
		Latency:           150 * time.Millisecond,
		ConfirmedAt:       time.Now(),
		AmountIn:          amountIn,
		AmountOut:         amountOut,
	}

	// Convert to TradeResult
	tradeResult := execResult.ToTradeResult()

	assert.NotNil(t, tradeResult)
	assert.Equal(t, "exec123", tradeResult.ID)
	assert.Equal(t, "opp123", tradeResult.PathID)
	assert.Equal(t, "bsc", tradeResult.Chain)
	assert.True(t, tradeResult.Success)
	assert.Equal(t, "0xtxhash123", tradeResult.TxHash)
	assert.Equal(t, int64(150), tradeResult.LatencyMs)
	assert.True(t, execResult.ActualProfitUSD.Equal(tradeResult.ActualProfit))
	assert.True(t, execResult.ExpectedProfitUSD.Equal(tradeResult.ExpectedProfit))
}

func TestApprovalStatusInit(t *testing.T) {
	// Use SetString for large numbers that overflow int64
	allowance := new(big.Int)
	allowance.SetString("1000000000000000000000", 10) // Very large allowance

	status := ApprovalStatus{
		Token:     "0xtoken123",
		Spender:   "0xrouter123",
		Allowance: allowance,
		Approved:  true,
	}

	assert.Equal(t, "0xtoken123", status.Token)
	assert.Equal(t, "0xrouter123", status.Spender)
	assert.NotNil(t, status.Allowance)
	assert.True(t, status.Approved)
}

func TestTransactionParamsInit(t *testing.T) {
	params := TransactionParams{
		To:        "0xrouter123",
		Value:     big.NewInt(0),
		Data:      []byte{0x01, 0x02, 0x03},
		GasLimit:  300000,
		GasPrice:  big.NewInt(5000000000),
		GasTipCap: big.NewInt(1500000000),
		GasFeeCap: big.NewInt(6000000000),
		Nonce:     42,
	}

	assert.Equal(t, "0xrouter123", params.To)
	assert.NotNil(t, params.Value)
	assert.NotNil(t, params.Data)
	assert.Equal(t, uint64(300000), params.GasLimit)
	assert.Equal(t, uint64(42), params.Nonce)
}

func TestDecimalPrecisionInExecution(t *testing.T) {
	// Test high precision values
	profitStr := "123.456789012345678901234567890"
	gasCostStr := "1.111111111111111111111111111"

	profit, err := decimal.NewFromString(profitStr)
	assert.NoError(t, err)
	gasCost, err := decimal.NewFromString(gasCostStr)
	assert.NoError(t, err)

	net := profit.Sub(gasCost)

	// Decimal maintains full precision
	assert.True(t, net.GreaterThan(decimal.NewFromFloat(122)))
	assert.True(t, net.LessThan(decimal.NewFromFloat(123)))
}
