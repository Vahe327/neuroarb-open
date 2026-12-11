package sandbox

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/shopspring/decimal"

	"neuroarb/internal/state"
	"neuroarb/pkg/logger"
)

// EVMSimulator implements ChainSimulator for EVM-compatible chains
type EVMSimulator struct {
	clients map[string]*ethclient.Client // chain -> client
	routers map[string]common.Address    // chain -> router address
	abis    map[string]abi.ABI           // dex -> ABI

	// State manager for real gas prices and native token prices
	stateManager *state.StateManager

	// Mutex for concurrent access to maps
	mu sync.RWMutex
}

// NewEVMSimulator creates a new EVM simulator
func NewEVMSimulator(stateManager *state.StateManager) *EVMSimulator {
	return &EVMSimulator{
		clients:      make(map[string]*ethclient.Client),
		routers:      make(map[string]common.Address),
		abis:         make(map[string]abi.ABI),
		stateManager: stateManager,
	}
}

// RegisterClient registers an RPC client for a chain
func (s *EVMSimulator) RegisterClient(chain string, client *ethclient.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if client != nil {
		s.clients[chain] = client
	}
}

// RegisterRouter registers a router address for a chain
func (s *EVMSimulator) RegisterRouter(chain string, router common.Address) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routers[chain] = router
}

// RegisterABI registers an ABI for a DEX
func (s *EVMSimulator) RegisterABI(dex string, abiJSON string) error {
	parsed, err := abi.JSON(strings.NewReader(abiJSON))
	if err != nil {
		return fmt.Errorf("parse ABI for %s: %w", dex, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.abis[dex] = parsed
	return nil
}

// Simulate performs EVM simulation using eth_call
func (s *EVMSimulator) Simulate(ctx context.Context, req *SimulationRequest) (*SimulationResult, error) {
	startTime := time.Now()

	result := &SimulationResult{
		RequestID: req.ID,
		Status:    SimStatusRunning,
		StartedAt: startTime,
	}

	s.mu.RLock()
	client, ok := s.clients[req.Chain]
	s.mu.RUnlock()

	if !ok {
		result.Status = SimStatusFailed
		result.ErrorCode = "NO_CLIENT"
		result.ErrorMessage = fmt.Sprintf("no client registered for chain: %s", req.Chain)
		result.CompletedAt = time.Now()
		return result, nil
	}

	// Get current block number
	blockNumber, err := client.BlockNumber(ctx)
	if err != nil {
		result.Status = SimStatusFailed
		result.ErrorCode = "BLOCK_ERROR"
		result.ErrorMessage = fmt.Sprintf("get block number: %v", err)
		result.CompletedAt = time.Now()
		return result, nil
	}
	result.BlockNumber = blockNumber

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

			out, gasUsed, err := s.simulateSwap(ctx, client, req.Chain, step, currentAmount)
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

			// Calculate price impact for step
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

		out, gasUsed, err := s.simulateSwap(ctx, client, req.Chain, step, req.AmountIn)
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

	// Calculate slippage if min out was specified
	if !req.MinAmountOut.IsZero() {
		result.Slippage = req.MinAmountOut.Sub(amountOut).Div(req.MinAmountOut).Mul(decimal.NewFromInt(100))
	}

	// Calculate price impact
	if !req.AmountIn.IsZero() {
		result.PriceImpact = req.AmountIn.Sub(amountOut).Div(req.AmountIn).Mul(decimal.NewFromInt(100))
	}

	// Get REAL gas price from RPC, not hardcoded
	gasPriceWei, gasPriceErr := s.getRealGasPrice(ctx, client, req.Chain)
	if gasPriceErr != nil {
		logger.Warn("Failed to get real gas price for simulation, marking as failed",
			logger.String("chain", req.Chain),
			logger.Err(gasPriceErr),
		)
		result.Status = SimStatusFailed
		result.ErrorCode = "GAS_PRICE_ERROR"
		result.ErrorMessage = fmt.Sprintf("cannot get gas price: %v", gasPriceErr)
		result.CompletedAt = time.Now()
		return result, nil
	}

	// Get REAL native token price from state, not hardcoded
	nativePrice, nativePriceErr := s.getRealNativeTokenPrice(req.Chain)
	if nativePriceErr != nil {
		logger.Warn("Failed to get native token price for simulation, marking as failed",
			logger.String("chain", req.Chain),
			logger.Err(nativePriceErr),
		)
		result.Status = SimStatusFailed
		result.ErrorCode = "NATIVE_PRICE_ERROR"
		result.ErrorMessage = fmt.Sprintf("cannot get native token price: %v", nativePriceErr)
		result.CompletedAt = time.Now()
		return result, nil
	}

	// Calculate gas cost using REAL data
	gasLimit := decimal.NewFromInt(int64(totalGas))
	result.GasPrice = gasPriceWei
	// gasCostNative = gasUsed * gasPriceWei / 1e18 (convert from wei to native)
	weiDivisor := decimal.RequireFromString("1000000000000000000")
	result.GasCostNative = gasLimit.Mul(gasPriceWei).Div(weiDivisor)
	result.GasCostUSD = result.GasCostNative.Mul(nativePrice)

	// Calculate profit for arbitrage
	if req.Type == SimTypeArbitrage {
		// amountOut and req.AmountIn are both in RAW token units (same token for arb)
		grossProfitRaw := amountOut.Sub(req.AmountIn)

		// Convert RAW profit to USD using token price and decimals
		if !req.TokenInPriceUSD.IsZero() && req.TokenInDecimals > 0 {
			divisor := decimal.New(1, int32(req.TokenInDecimals))
			result.GrossProfit = grossProfitRaw.Div(divisor).Mul(req.TokenInPriceUSD)
		} else if !req.AmountInUSD.IsZero() && !req.AmountIn.IsZero() {
			// Fallback: derive price ratio from AmountInUSD / AmountIn
			ratio := req.AmountInUSD.Div(req.AmountIn)
			result.GrossProfit = grossProfitRaw.Mul(ratio)
		} else {
			// No normalization info — raw profit (will be wrong but won't overflow)
			result.GrossProfit = grossProfitRaw
		}

		result.NetProfit = result.GrossProfit.Sub(result.GasCostUSD)

		// Sanity check: if profit exceeds $10M, it's clearly a data error
		maxSaneProfit := decimal.NewFromInt(10_000_000)
		if result.NetProfit.Abs().GreaterThan(maxSaneProfit) {
			logger.Warn("Simulation profit exceeds sanity limit, zeroing",
				logger.String("chain", req.Chain),
				logger.String("raw_profit", result.NetProfit.String()),
			)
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

	logger.Debug("EVM simulation completed",
		logger.String("request_id", req.ID),
		logger.String("chain", req.Chain),
		logger.String("amount_out", result.ExpectedOut.String()),
		logger.String("net_profit", result.NetProfit.String()),
		logger.Uint64("gas_used", result.EstimatedGas),
		logger.String("gas_price_wei", gasPriceWei.String()),
		logger.String("native_price_usd", nativePrice.String()),
		logger.Bool("would_succeed", result.WouldBeSuccess),
	)

	return result, nil
}

// getRealGasPrice fetches real gas price from the RPC node
func (s *EVMSimulator) getRealGasPrice(ctx context.Context, client *ethclient.Client, chain string) (decimal.Decimal, error) {
	// First try state manager (cached gas prices)
	if s.stateManager != nil {
		gasPrice, ok := s.stateManager.GetGasPrice(chain)
		if ok && gasPrice != nil && gasPrice.Standard > 0 {
			// Return gas price in wei from state
			return decimal.NewFromInt(int64(gasPrice.Standard)), nil
		}
	}

	// Fallback: query RPC directly
	gasPriceBig, err := client.SuggestGasPrice(ctx)
	if err != nil {
		return decimal.Zero, fmt.Errorf("SuggestGasPrice for %s: %w", chain, err)
	}

	return decimal.NewFromBigInt(gasPriceBig, 0), nil
}

// getRealNativeTokenPrice fetches real native token price from state manager
// It tries to find the native token price from stored price pairs (e.g., WBNB/USDT, WETH/USDC)
func (s *EVMSimulator) getRealNativeTokenPrice(chain string) (decimal.Decimal, error) {
	if s.stateManager == nil {
		return decimal.Zero, fmt.Errorf("state manager not available")
	}

	// Derive native token price from gas price data:
	// If we have StandardUSD (cost per gas unit in USD) and Standard (gas price in wei),
	// then native_price_usd = StandardUSD * 1e9 / (Standard_in_gwei)
	// Alternatively, look for native/stablecoin price pair
	gasPrice, ok := s.stateManager.GetGasPrice(chain)
	if ok && gasPrice != nil && gasPrice.StandardUSD.IsPositive() && gasPrice.Standard > 0 {
		// StandardUSD is cost per gas unit in USD
		// NativePrice = StandardUSD / (Standard_in_wei / 1e18)
		// = StandardUSD * 1e18 / Standard_in_wei
		weiDivisor := decimal.RequireFromString("1000000000000000000")
		standardWei := decimal.NewFromInt(int64(gasPrice.Standard))
		if standardWei.IsPositive() {
			nativePrice := gasPrice.StandardUSD.Mul(weiDivisor).Div(standardWei)
			if nativePrice.IsPositive() {
				return nativePrice, nil
			}
		}
	}

	// Try to find native token price from price pairs
	nativePairs := getNativePairsForChain(chain)
	for _, pair := range nativePairs {
		price, found := s.stateManager.GetPrice(chain, pair, "")
		if found && price != nil && price.Value.IsPositive() {
			return price.Value, nil
		}
		// Try all DEXes for this pair
		prices := s.stateManager.GetAllPricesForPair(chain, pair)
		for _, p := range prices {
			if p != nil && p.Value.IsPositive() {
				return p.Value, nil
			}
		}
	}

	return decimal.Zero, fmt.Errorf("native token price not available for chain: %s", chain)
}

// getNativePairsForChain returns known stablecoin pairs for the chain's native token
func getNativePairsForChain(chain string) []string {
	switch chain {
	case "bsc":
		return []string{"WBNB/USDT", "WBNB/USDC", "WBNB/BUSD", "BNB/USDT"}
	case "arbitrum", "ethereum", "optimism", "base":
		return []string{"WETH/USDT", "WETH/USDC", "ETH/USDT", "ETH/USDC"}
	case "polygon":
		return []string{"WMATIC/USDT", "WMATIC/USDC", "MATIC/USDT"}
	case "avalanche":
		return []string{"WAVAX/USDT", "WAVAX/USDC", "AVAX/USDT"}
	default:
		return []string{"WETH/USDT", "WETH/USDC"}
	}
}

// simulateSwap simulates a single swap using eth_call
func (s *EVMSimulator) simulateSwap(
	ctx context.Context,
	client *ethclient.Client,
	chain string,
	step SwapStep,
	amountIn decimal.Decimal,
) (decimal.Decimal, uint64, error) {
	// Get router address
	s.mu.RLock()
	router, ok := s.routers[chain]
	s.mu.RUnlock()

	if !ok {
		// Use pool address as fallback
		if step.PoolAddress == "" {
			return decimal.Zero, 0, fmt.Errorf("no router for chain: %s", chain)
		}
		router = common.HexToAddress(step.PoolAddress)
	}

	// Build call data based on DEX type
	callData, err := s.buildSwapCallData(step, amountIn)
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("build call data: %w", err)
	}

	// Prepare eth_call message
	msg := ethereum.CallMsg{
		To:   &router,
		Data: callData,
	}

	// Execute eth_call (simulation) - this is the REAL on-chain simulation
	result, err := client.CallContract(ctx, msg, nil)
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("eth_call failed: %w", err)
	}

	// Decode result
	amountOut, err := s.decodeSwapResult(step.DEX, result)
	if err != nil {
		return decimal.Zero, 0, fmt.Errorf("decode result: %w", err)
	}

	// Estimate gas using real RPC
	gasEstimate, err := client.EstimateGas(ctx, msg)
	if err != nil {
		// Use default gas estimate if estimation fails
		gasEstimate = 200000
		logger.Warn("Gas estimation failed, using default",
			logger.String("chain", chain),
			logger.Err(err),
		)
	}

	return amountOut, gasEstimate, nil
}

// buildSwapCallData builds the call data for a swap
func (s *EVMSimulator) buildSwapCallData(step SwapStep, amountIn decimal.Decimal) ([]byte, error) {
	// Get ABI for DEX
	s.mu.RLock()
	dexABI, ok := s.abis[step.DEX]
	s.mu.RUnlock()

	if !ok {
		// Use default UniswapV2 ABI
		return s.buildUniswapV2CallData(step, amountIn)
	}

	// Convert amount properly to big.Int (use Coefficient * 10^Exponent)
	amountBig := decimalToBigInt(amountIn)

	// Build call data based on DEX type
	switch step.DEX {
	case "uniswap_v2", "pancakeswap", "sushiswap":
		return s.buildUniswapV2CallDataWithABI(dexABI, step, amountBig)
	case "uniswap_v3":
		return s.buildUniswapV3CallData(dexABI, step, amountBig)
	default:
		return s.buildUniswapV2CallData(step, amountIn)
	}
}

// decimalToBigInt converts decimal.Decimal to *big.Int without truncation
// For integer-valued decimals (amounts in wei/nanotons), this is lossless
func decimalToBigInt(d decimal.Decimal) *big.Int {
	// Use string conversion to avoid truncation
	coeff := d.Coefficient()
	exp := d.Exponent()

	if exp >= 0 {
		// Multiply by 10^exp
		multiplier := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil)
		return new(big.Int).Mul(coeff, multiplier)
	}

	// exp < 0: divide (may truncate fractional part)
	divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-exp)), nil)
	return new(big.Int).Div(coeff, divisor)
}

// buildUniswapV2CallData builds call data for UniswapV2-style DEXes
func (s *EVMSimulator) buildUniswapV2CallData(step SwapStep, amountIn decimal.Decimal) ([]byte, error) {
	// getAmountsOut(uint256 amountIn, address[] memory path)
	// Function selector: 0xd06ca61f
	selector := []byte{0xd0, 0x6c, 0xa6, 0x1f}

	// Use proper conversion
	amountBig := decimalToBigInt(amountIn)
	amountBytes := common.LeftPadBytes(amountBig.Bytes(), 32)

	// Encode path (simplified - just token in and out)
	tokenIn := common.HexToAddress(step.TokenIn)
	tokenOut := common.HexToAddress(step.TokenOut)

	// Build path array encoding
	offsetBytes := common.LeftPadBytes(big.NewInt(64).Bytes(), 32)
	lengthBytes := common.LeftPadBytes(big.NewInt(2).Bytes(), 32)
	tokenInBytes := common.LeftPadBytes(tokenIn.Bytes(), 32)
	tokenOutBytes := common.LeftPadBytes(tokenOut.Bytes(), 32)

	callData := make([]byte, 0, 4+32+32+32+32+32)
	callData = append(callData, selector...)
	callData = append(callData, amountBytes...)
	callData = append(callData, offsetBytes...)
	callData = append(callData, lengthBytes...)
	callData = append(callData, tokenInBytes...)
	callData = append(callData, tokenOutBytes...)

	return callData, nil
}

// buildUniswapV2CallDataWithABI builds call data using ABI
func (s *EVMSimulator) buildUniswapV2CallDataWithABI(dexABI abi.ABI, step SwapStep, amountIn *big.Int) ([]byte, error) {
	tokenIn := common.HexToAddress(step.TokenIn)
	tokenOut := common.HexToAddress(step.TokenOut)
	path := []common.Address{tokenIn, tokenOut}

	return dexABI.Pack("getAmountsOut", amountIn, path)
}

// buildUniswapV3CallData builds call data for UniswapV3
func (s *EVMSimulator) buildUniswapV3CallData(dexABI abi.ABI, step SwapStep, amountIn *big.Int) ([]byte, error) {
	// quoteExactInputSingle params
	params := struct {
		TokenIn           common.Address
		TokenOut          common.Address
		Fee               *big.Int
		AmountIn          *big.Int
		SqrtPriceLimitX96 *big.Int
	}{
		TokenIn:           common.HexToAddress(step.TokenIn),
		TokenOut:          common.HexToAddress(step.TokenOut),
		Fee:               big.NewInt(3000), // 0.3% fee tier
		AmountIn:          amountIn,
		SqrtPriceLimitX96: big.NewInt(0),
	}

	return dexABI.Pack("quoteExactInputSingle", params)
}

// decodeSwapResult decodes the result of a swap simulation
func (s *EVMSimulator) decodeSwapResult(dex string, result []byte) (decimal.Decimal, error) {
	if len(result) < 32 {
		return decimal.Zero, fmt.Errorf("result too short: %d bytes", len(result))
	}

	switch dex {
	case "uniswap_v2", "pancakeswap", "sushiswap":
		// Result is: offset (32) + length (32) + amounts...
		if len(result) < 96 {
			return decimal.Zero, fmt.Errorf("invalid result length for getAmountsOut")
		}
		lastAmountStart := len(result) - 32
		amountBig := new(big.Int).SetBytes(result[lastAmountStart:])
		return decimal.NewFromBigInt(amountBig, 0), nil

	case "uniswap_v3":
		amountBig := new(big.Int).SetBytes(result[:32])
		return decimal.NewFromBigInt(amountBig, 0), nil

	default:
		amountBig := new(big.Int).SetBytes(result[:32])
		return decimal.NewFromBigInt(amountBig, 0), nil
	}
}

// GetGasPrice returns REAL current gas price from RPC
func (s *EVMSimulator) GetGasPrice(ctx context.Context) (decimal.Decimal, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Try each client to get gas price
	for chain, client := range s.clients {
		gasPriceBig, err := client.SuggestGasPrice(ctx)
		if err != nil {
			logger.Debug("Failed to get gas price from client",
				logger.String("chain", chain),
				logger.Err(err),
			)
			continue
		}
		return decimal.NewFromBigInt(gasPriceBig, 0), nil
	}

	return decimal.Zero, fmt.Errorf("no clients available to query gas price")
}

// GetBlockNumber returns current block number
func (s *EVMSimulator) GetBlockNumber(ctx context.Context) (uint64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Get from first available client
	for _, client := range s.clients {
		return client.BlockNumber(ctx)
	}
	return 0, fmt.Errorf("no clients available")
}

// EstimateGas estimates gas for a transaction
func (s *EVMSimulator) EstimateGas(ctx context.Context, req *SimulationRequest) (uint64, error) {
	// Run simulation and return gas
	result, err := s.Simulate(ctx, req)
	if err != nil {
		return 0, err
	}
	return result.EstimatedGas, nil
}

// CheckReserves checks pool reserves to determine if there's sufficient liquidity
func (s *EVMSimulator) CheckReserves(ctx context.Context, chain string, poolAddress string) (decimal.Decimal, decimal.Decimal, error) {
	s.mu.RLock()
	client, ok := s.clients[chain]
	s.mu.RUnlock()

	if !ok {
		return decimal.Zero, decimal.Zero, fmt.Errorf("no client for chain: %s", chain)
	}

	// getReserves() function selector: 0x0902f1ac
	selector := []byte{0x09, 0x02, 0xf1, 0xac}
	pool := common.HexToAddress(poolAddress)

	msg := ethereum.CallMsg{
		To:   &pool,
		Data: selector,
	}

	result, err := client.CallContract(ctx, msg, nil)
	if err != nil {
		return decimal.Zero, decimal.Zero, fmt.Errorf("call getReserves: %w", err)
	}

	if len(result) < 64 {
		return decimal.Zero, decimal.Zero, fmt.Errorf("invalid reserves result")
	}

	reserve0 := new(big.Int).SetBytes(result[:32])
	reserve1 := new(big.Int).SetBytes(result[32:64])

	return decimal.NewFromBigInt(reserve0, 0), decimal.NewFromBigInt(reserve1, 0), nil
}
