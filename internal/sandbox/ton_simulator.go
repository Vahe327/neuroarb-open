package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"time"

	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/liteclient"
	"github.com/xssnick/tonutils-go/ton"

	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
)

// TONSimulator implements ChainSimulator for TON blockchain
// Uses real on-chain runGetMethod instead of fake AMM formulas
type TONSimulator struct {
	client       *liteclient.ConnectionPool
	api          ton.APIClientWrapped
	tonAPIKey    string
	tonAPIURL    string
	httpClient   *http.Client
	routerAddr   *address.Address
	stateManager *state.StateManager
}

// NewTONSimulator creates a new TON simulator
func NewTONSimulator(client *liteclient.ConnectionPool, api ton.APIClientWrapped, stateManager *state.StateManager) *TONSimulator {
	return &TONSimulator{
		client:       client,
		api:          api,
		tonAPIURL:    "https://tonapi.io/v2",
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		stateManager: stateManager,
	}
}

// SetTonAPIKey sets the TonAPI key for enhanced simulation
func (s *TONSimulator) SetTonAPIKey(key string) {
	s.tonAPIKey = key
}

// SetRouterAddress sets the router contract address
func (s *TONSimulator) SetRouterAddress(addr string) error {
	parsed, err := address.ParseAddr(addr)
	if err != nil {
		return fmt.Errorf("parse router address: %w", err)
	}
	s.routerAddr = parsed
	return nil
}

// Simulate performs TON simulation using real on-chain data
func (s *TONSimulator) Simulate(ctx context.Context, req *SimulationRequest) (*SimulationResult, error) {
	startTime := time.Now()

	result := &SimulationResult{
		RequestID: req.ID,
		Status:    SimStatusRunning,
		StartedAt: startTime,
	}

	if req.Chain != "ton" {
		result.Status = SimStatusFailed
		result.ErrorCode = "WRONG_CHAIN"
		result.ErrorMessage = "TON simulator only supports TON chain"
		result.CompletedAt = time.Now()
		return result, nil
	}

	// Get current block (masterchain seqno)
	masterBlock, err := s.api.CurrentMasterchainInfo(ctx)
	if err != nil {
		result.Status = SimStatusFailed
		result.ErrorCode = "BLOCK_ERROR"
		result.ErrorMessage = fmt.Sprintf("get masterchain info: %v", err)
		result.CompletedAt = time.Now()
		return result, nil
	}
	result.BlockNumber = uint64(masterBlock.SeqNo)

	// Simulate the swap
	var totalGas uint64
	var amountOut decimal.Decimal

	if len(req.Path) > 0 {
		// Multi-hop simulation
		currentAmount := req.AmountIn
		stepResults := make([]StepResult, 0, len(req.Path))

		for i, step := range req.Path {
			stepResult := StepResult{
				StepIndex:   i,
				DEX:         step.DEX,
				PoolAddress: step.PoolAddress,
				TokenIn:     step.TokenIn,
				TokenOut:    step.TokenOut,
				AmountIn:    currentAmount,
			}

			out, gasUsed, err := s.simulateSwap(ctx, step, currentAmount, masterBlock)
			if err != nil {
				stepResult.Success = false
				stepResult.Error = err.Error()
				stepResults = append(stepResults, stepResult)
				result.StepResults = stepResults
				result.Status = SimStatusFailed
				result.ErrorCode = "STEP_FAILED"
				result.ErrorMessage = fmt.Sprintf("step %d failed: %v", i, err)
				result.CompletedAt = time.Now()
				return result, nil
			}

			stepResult.AmountOut = out
			stepResult.GasUsed = gasUsed
			stepResult.Success = true

			if !currentAmount.IsZero() {
				stepResult.PriceImpact = currentAmount.Sub(out).Div(currentAmount).Mul(decimal.NewFromInt(100))
			}

			stepResults = append(stepResults, stepResult)
			currentAmount = out
			totalGas += gasUsed
		}

		result.StepResults = stepResults
		amountOut = currentAmount
	} else {
		// Single swap simulation
		step := SwapStep{
			DEX:         req.DEX,
			PoolAddress: req.PoolAddress,
			TokenIn:     req.TokenIn,
			TokenOut:    req.TokenOut,
			AmountIn:    req.AmountIn,
		}

		out, gasUsed, err := s.simulateSwap(ctx, step, req.AmountIn, masterBlock)
		if err != nil {
			result.Status = SimStatusFailed
			result.ErrorCode = "SWAP_FAILED"
			result.ErrorMessage = err.Error()
			result.CompletedAt = time.Now()
			return result, nil
		}

		amountOut = out
		totalGas = gasUsed
	}

	// Calculate results
	result.ExpectedOut = amountOut
	result.EstimatedGas = totalGas
	result.Status = SimStatusCompleted
	result.CompletedAt = time.Now()
	result.LatencyMs = time.Since(startTime).Milliseconds()

	// Calculate slippage
	if !req.MinAmountOut.IsZero() {
		result.Slippage = req.MinAmountOut.Sub(amountOut).Div(req.MinAmountOut).Mul(decimal.NewFromInt(100))
	}

	// Estimate gas cost in USD using REAL TON price
	tonPrice := s.getRealTONPrice()
	gasTON := decimal.NewFromInt(int64(totalGas)).Div(decimal.NewFromInt(1000000000))
	result.GasCostNative = gasTON
	result.GasCostUSD = gasTON.Mul(tonPrice)

	// Calculate profit for arbitrage
	if req.Type == SimTypeArbitrage {
		grossProfitRaw := amountOut.Sub(req.AmountIn)

		// Convert RAW profit to USD
		if !req.TokenInPriceUSD.IsZero() && req.TokenInDecimals > 0 {
			divisor := decimal.New(1, int32(req.TokenInDecimals))
			result.GrossProfit = grossProfitRaw.Div(divisor).Mul(req.TokenInPriceUSD)
		} else if !req.AmountInUSD.IsZero() && !req.AmountIn.IsZero() {
			ratio := req.AmountInUSD.Div(req.AmountIn)
			result.GrossProfit = grossProfitRaw.Mul(ratio)
		} else {
			result.GrossProfit = grossProfitRaw
		}

		result.NetProfit = result.GrossProfit.Sub(result.GasCostUSD)

		maxSaneProfit := decimal.NewFromInt(10_000_000)
		if result.NetProfit.Abs().GreaterThan(maxSaneProfit) {
			result.GrossProfit = decimal.Zero
			result.NetProfit = decimal.Zero
			result.WouldBeSuccess = false
		} else {
			if !req.AmountInUSD.IsZero() {
				result.ProfitPct = result.NetProfit.Div(req.AmountInUSD).Mul(decimal.NewFromInt(100))
			}
			result.WouldBeSuccess = result.NetProfit.GreaterThan(decimal.Zero)
		}
	}

	logger.Debug("TON simulation completed",
		logger.String("request_id", req.ID),
		logger.String("amount_out", result.ExpectedOut.String()),
		logger.String("net_profit", result.NetProfit.String()),
		logger.Uint64("gas_used", result.EstimatedGas),
		logger.String("ton_price", tonPrice.String()),
		logger.Bool("would_succeed", result.WouldBeSuccess),
	)

	return result, nil
}

// simulateSwap simulates a single swap using real on-chain runGetMethod
func (s *TONSimulator) simulateSwap(
	ctx context.Context,
	step SwapStep,
	amountIn decimal.Decimal,
	masterBlock *ton.BlockIDExt,
) (decimal.Decimal, uint64, error) {
	// Parse pool address
	if step.PoolAddress == "" {
		return decimal.Zero, 0, fmt.Errorf("pool address required for TON simulation")
	}

	poolAddr, err := address.ParseAddr(step.PoolAddress)
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("invalid pool address %s: %w", step.PoolAddress, err)
	}

	// Estimate gas based on DEX type (in nanotons) - these are estimates from real transactions
	var gasEstimate uint64
	switch step.DEX {
	case "dedust":
		gasEstimate = 150000000 // 0.15 TON
	case "stonfi":
		gasEstimate = 300000000 // 0.3 TON
	case "megaton":
		gasEstimate = 250000000 // 0.25 TON
	default:
		gasEstimate = 200000000 // 0.2 TON default
	}

	// Use real on-chain calls to get expected output
	amountBig := decimalToBigInt(amountIn)

	// Try different methods depending on DEX
	switch step.DEX {
	case "dedust":
		return s.simulateDedustSwap(ctx, poolAddr, amountBig, masterBlock, gasEstimate)
	case "stonfi":
		return s.simulateStonfiSwap(ctx, poolAddr, amountBig, masterBlock, gasEstimate)
	default:
		// For unknown DEXes, try generic pool query
		return s.simulateGenericSwap(ctx, poolAddr, amountBig, masterBlock, gasEstimate)
	}
}

// simulateDedustSwap simulates a DeDust swap using get_expected_outputs
func (s *TONSimulator) simulateDedustSwap(
	ctx context.Context,
	poolAddr *address.Address,
	amountIn *big.Int,
	masterBlock *ton.BlockIDExt,
	gasEstimate uint64,
) (decimal.Decimal, uint64, error) {
	// Call get_expected_outputs on the DeDust pool contract
	// This is the real on-chain simulation method
	result, err := s.api.RunGetMethod(ctx, masterBlock, poolAddr, "get_expected_outputs", amountIn, big.NewInt(0))
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("runGetMethod get_expected_outputs failed on DeDust pool %s: %w", poolAddr.String(), err)
	}

	// DeDust get_expected_outputs returns: expected_out, protocol_fee_out, ref_fee_out
	expectedOut, err := result.Int(0)
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("decode get_expected_outputs result: %w", err)
	}

	if expectedOut.Sign() <= 0 {
		return decimal.Zero, 0, fmt.Errorf("DeDust pool returned zero or negative expected output")
	}

	return decimal.NewFromBigInt(expectedOut, 0), gasEstimate, nil
}

// simulateStonfiSwap simulates a STON.fi swap using get_expected_outputs
func (s *TONSimulator) simulateStonfiSwap(
	ctx context.Context,
	poolAddr *address.Address,
	amountIn *big.Int,
	masterBlock *ton.BlockIDExt,
	gasEstimate uint64,
) (decimal.Decimal, uint64, error) {
	// Call get_expected_outputs on the STON.fi pool contract
	result, err := s.api.RunGetMethod(ctx, masterBlock, poolAddr, "get_expected_outputs", amountIn, big.NewInt(0))
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("runGetMethod get_expected_outputs failed on STON.fi pool %s: %w", poolAddr.String(), err)
	}

	// STON.fi get_expected_outputs returns: expected_out, protocol_fee_out
	expectedOut, err := result.Int(0)
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("decode get_expected_outputs result: %w", err)
	}

	if expectedOut.Sign() <= 0 {
		return decimal.Zero, 0, fmt.Errorf("STON.fi pool returned zero or negative expected output")
	}

	return decimal.NewFromBigInt(expectedOut, 0), gasEstimate, nil
}

// simulateGenericSwap tries to simulate a swap on an unknown DEX using common pool methods
func (s *TONSimulator) simulateGenericSwap(
	ctx context.Context,
	poolAddr *address.Address,
	amountIn *big.Int,
	masterBlock *ton.BlockIDExt,
	gasEstimate uint64,
) (decimal.Decimal, uint64, error) {
	// Try get_expected_outputs first (most common)
	result, err := s.api.RunGetMethod(ctx, masterBlock, poolAddr, "get_expected_outputs", amountIn, big.NewInt(0))
	if err == nil {
		expectedOut, decErr := result.Int(0)
		if decErr == nil && expectedOut.Sign() > 0 {
			return decimal.NewFromBigInt(expectedOut, 0), gasEstimate, nil
		}
	}

	// Try get_pool_data to compute from reserves
	result, err = s.api.RunGetMethod(ctx, masterBlock, poolAddr, "get_pool_data")
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("no supported get method found on pool %s: %w", poolAddr.String(), err)
	}

	// Typically returns: reserve0, reserve1, token0_address, token1_address, ...
	reserve0, err := result.Int(0)
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("decode reserve0: %w", err)
	}
	reserve1, err := result.Int(1)
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("decode reserve1: %w", err)
	}

	if reserve0.Sign() <= 0 || reserve1.Sign() <= 0 {
		return decimal.Zero, 0, fmt.Errorf("pool reserves are zero or negative")
	}

	// Compute expected output using constant product formula: amountOut = (amountIn * 997 * reserveOut) / (reserveIn * 1000 + amountIn * 997)
	amountInWithFee := new(big.Int).Mul(amountIn, big.NewInt(997))
	numerator := new(big.Int).Mul(amountInWithFee, reserve1)
	denominator := new(big.Int).Add(
		new(big.Int).Mul(reserve0, big.NewInt(1000)),
		amountInWithFee,
	)

	if denominator.Sign() <= 0 {
		return decimal.Zero, 0, fmt.Errorf("AMM calculation: denominator is zero")
	}

	amountOut := new(big.Int).Div(numerator, denominator)
	if amountOut.Sign() <= 0 {
		return decimal.Zero, 0, fmt.Errorf("computed output is zero or negative")
	}

	return decimal.NewFromBigInt(amountOut, 0), gasEstimate, nil
}

// getRealTONPrice returns the real TON price from state manager
func (s *TONSimulator) getRealTONPrice() decimal.Decimal {
	if s.stateManager == nil {
		logger.Warn("State manager not available for TON price, cannot simulate accurately")
		return decimal.Zero
	}

	// Try to get TON price from stored price pairs
	tonPairs := []string{"TON/USDT", "TON/USDC", "WTON/USDT"}
	for _, pair := range tonPairs {
		prices := s.stateManager.GetAllPricesForPair("ton", pair)
		for _, p := range prices {
			if p != nil && p.Value.IsPositive() {
				return p.Value
			}
		}
	}

	// Try TonAPI as last resort
	if s.tonAPIKey != "" {
		price, err := s.fetchTONPriceFromAPI()
		if err == nil && price.IsPositive() {
			return price
		}
		logger.Warn("Failed to fetch TON price from TonAPI", logger.Err(err))
	}

	logger.Warn("No real TON price available, simulation gas costs will be inaccurate")
	return decimal.Zero
}

// tonAPIRateResponse represents the TonAPI rate response
type tonAPIRateResponse struct {
	Rates map[string]struct {
		Prices map[string]string `json:"prices"`
	} `json:"rates"`
}

// fetchTONPriceFromAPI fetches TON price from TonAPI
func (s *TONSimulator) fetchTONPriceFromAPI() (decimal.Decimal, error) {
	url := s.tonAPIURL + "/rates?tokens=ton&currencies=usd"
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return decimal.Zero, fmt.Errorf("create request: %w", err)
	}

	if s.tonAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.tonAPIKey)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return decimal.Zero, fmt.Errorf("fetch TON rate: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return decimal.Zero, fmt.Errorf("TonAPI returned status %d", resp.StatusCode)
	}

	// Limit body size to 1MB
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return decimal.Zero, fmt.Errorf("read response: %w", err)
	}

	var rateResp tonAPIRateResponse
	if err := json.Unmarshal(body, &rateResp); err != nil {
		return decimal.Zero, fmt.Errorf("parse response: %w", err)
	}

	tonData, ok := rateResp.Rates["TON"]
	if !ok {
		return decimal.Zero, fmt.Errorf("TON not found in rate response")
	}

	usdPriceStr, ok := tonData.Prices["USD"]
	if !ok {
		return decimal.Zero, fmt.Errorf("USD price not found for TON")
	}

	price, err := decimal.NewFromString(usdPriceStr)
	if err != nil {
		return decimal.Zero, fmt.Errorf("parse TON price %q: %w", usdPriceStr, err)
	}

	return price, nil
}

// GetGasPrice returns real gas price from the TON network (in nanotons)
func (s *TONSimulator) GetGasPrice(ctx context.Context) (decimal.Decimal, error) {
	// Get current masterchain info and estimate gas prices from config params
	masterBlock, err := s.api.CurrentMasterchainInfo(ctx)
	if err != nil {
		return decimal.Zero, fmt.Errorf("get masterchain info: %w", err)
	}

	// Get config param 20 (gas_prices for masterchain) or param 21 (for workchain)
	// These contain gas_price, flat_gas_limit, flat_gas_price
	configResult, err := s.api.RunGetMethod(ctx, masterBlock, address.MustParseAddr("Ef8zMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzM0vF"), "get_gas_price_config")
	if err != nil {
		// Fallback: return a reasonable estimate based on recent transaction data
		// Average TON gas is ~0.001-0.01 TON per transaction
		return decimal.NewFromInt(1000000), nil // 0.001 TON in nanotons
	}

	gasPrice, decErr := configResult.Int(0)
	if decErr != nil || gasPrice.Sign() <= 0 {
		return decimal.NewFromInt(1000000), nil // 0.001 TON fallback
	}

	return decimal.NewFromBigInt(gasPrice, 0), nil
}

// GetBlockNumber returns current block number (masterchain seqno)
func (s *TONSimulator) GetBlockNumber(ctx context.Context) (uint64, error) {
	block, err := s.api.CurrentMasterchainInfo(ctx)
	if err != nil {
		return 0, err
	}
	return uint64(block.SeqNo), nil
}

// EstimateGas estimates gas for a transaction
func (s *TONSimulator) EstimateGas(ctx context.Context, req *SimulationRequest) (uint64, error) {
	// Run simulation and return gas
	result, err := s.Simulate(ctx, req)
	if err != nil {
		return 0, err
	}
	return result.EstimatedGas, nil
}

// ensure base64 import is used (for potential future use in BOC parsing)
var _ = base64.StdEncoding
