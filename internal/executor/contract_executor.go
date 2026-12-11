package executor

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/evm/contracts"
	"neuroarb/internal/detector"
	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
)

//  CONTRACT EXECUTOR — Flash Loan Turbo Mode
//
//  Instead of executing each swap leg separately (Direct Router mode),
//  this packs the entire arbitrage route into a single atomic transaction
//  that calls our SafeFlashArbitrage smart contract.
//
//  Benefits:
//  - Atomic: all-or-nothing, no stuck tokens on partial failure
//  - Flash loans: borrow unlimited capital at 0% fee (Balancer)
//  - Single tx: lower total gas, faster execution
//  - Built-in safety: contract has its own honeypot detection

// FlashSource mirrors the Solidity enum FlashSource
type FlashSource uint8

const (
	FlashSourceNone      FlashSource = 0
	FlashSourceBalancer  FlashSource = 1
	FlashSourceUniswapV2 FlashSource = 2
	FlashSourceUniswapV3 FlashSource = 3
)

// DexType mirrors the Solidity enum DexType.
// Contract supports: UniswapV2 (0), UniswapV3 (1), Solidly (2).
type DexType uint8

const (
	DexTypeUniswapV2     DexType = 0
	DexTypeUniswapV3     DexType = 1
	DexTypeSolidly       DexType = 2
	DexTypeAlgebra       DexType = 3 // Not yet in contract
	DexTypeLiquidityBook DexType = 4 // Not yet in contract
	DexTypeBalancerV3    DexType = 5 // Not yet in contract
	DexTypeFluid         DexType = 6 // Not yet in contract
)

// toContractDexType maps internal DexType to the contract's supported types.
// The Solidity contract supports: UniswapV2 (0), UniswapV3 (1), Solidly (2).
// Returns (contractType, ok). If ok is false, the DEX type is unsupported.
func toContractDexType(dt uint8) (uint8, bool) {
	switch DexType(dt) {
	case DexTypeUniswapV2:
		return 0, true // V2
	case DexTypeUniswapV3:
		return 1, true // V3
	case DexTypeSolidly:
		return 2, true // Solidly (Chronos, Ramses, Velodrome, etc.)
	default:
		return 0, false
	}
}

// ContractSwapStep mirrors the Solidity SwapStep struct
type ContractSwapStep struct {
	Router       common.Address
	DexType      uint8
	TokenIn      common.Address
	TokenOut     common.Address
	Pair         common.Address
	Fee          *big.Int // uint24 in Solidity, but ABI uses uint24 → big.Int
	AmountOutMin *big.Int
}

// ContractArbitrageRoute mirrors the Solidity ArbitrageRoute struct
type ContractArbitrageRoute struct {
	FlashSource uint8
	FlashToken  common.Address
	FlashAmount *big.Int
	FlashPool   common.Address
	Steps       []ContractSwapStep
	MinProfit   *big.Int
	Deadline    *big.Int
}

// executeEVMViaContract executes an arbitrage opportunity via the SafeFlashArbitrage contract.
// This is a single atomic transaction that handles flash loans + multi-hop swaps.
func (e *Executor) executeEVMViaContract(ctx context.Context, req *ExecutionRequest, result *ExecutionResult) error {
	opp := req.Opportunity
	chain := opp.Chain

	client, ok := e.evmClients[chain]
	if !ok {
		return fmt.Errorf("EVM client not found for chain: %s", chain)
	}

	wallet := client.GetWallet()
	if wallet == nil {
		return fmt.Errorf("wallet not configured for chain: %s", chain)
	}

	// Get contract address for this chain
	contractAddr, ok := e.config.Executor.ContractAddresses[chain]
	if !ok || contractAddr == "" {
		return fmt.Errorf("SafeFlashArbitrage contract not configured for chain: %s (falling back to direct mode is not allowed in contract mode)", chain)
	}

	contractAddress := common.HexToAddress(contractAddr)

	// Set execution tracking fields from real data
	result.Chain = chain
	result.ExecutionMode = "contract"
	result.ContractAddress = contractAddr

	// Parse SafeFlashArbitrage ABI
	flashABI, err := abi.JSON(strings.NewReader(contracts.SafeFlashArbitrageABI))
	if err != nil {
		return fmt.Errorf("failed to parse SafeFlashArbitrage ABI: %w", err)
	}

	// Step 1: Check gas price
	gasPrice, err := e.getCachedGasPrice(ctx, chain)
	if err != nil {
		return fmt.Errorf("failed to get gas price: %w", err)
	}
	maxGasPriceWei := new(big.Int).Mul(
		big.NewInt(int64(limits.Get().Executor.MaxGasPriceGwei)),
		big.NewInt(1000000000),
	)
	if gasPrice.Cmp(maxGasPriceWei) > 0 {
		return fmt.Errorf("gas price %s exceeds maximum %s", gasPrice.String(), maxGasPriceWei.String())
	}

	// Step 2: Check wallet has enough native token for gas
	// In contract mode, flash loan provides trading capital — only gas needed.
	amountIn := req.AmountIn
	if amountIn == nil {
		amountIn = opp.OptimalAmountIn
	}
	{
		nativeBalance, balErr := e.getCachedBalance(ctx, chain, wallet.Address())
		if balErr != nil {
			return fmt.Errorf("failed to get native balance for gas: %w", balErr)
		}
		maxGasLimit := limits.Get().Executor.MaxGasLimit
		gasCost := new(big.Int).Mul(gasPrice, big.NewInt(int64(maxGasLimit)))
		if nativeBalance.Cmp(gasCost) < 0 {
			return fmt.Errorf("insufficient native balance for gas: have %s, need %s", nativeBalance.String(), gasCost.String())
		}
	}

	// Step 3: Build ArbitrageRoute struct
	route, err := e.buildContractRoute(opp, amountIn, req)
	if err != nil {
		if strings.Contains(err.Error(), "not compatible") {
			logger.Debug("Skipping opportunity — incompatible DEX for contract mode",
				logger.String("opp_id", opp.ID),
				logger.String("chain", chain),
				logger.Err(err),
			)
			return fmt.Errorf("incompatible DEX: %w", err)
		}
		return fmt.Errorf("failed to build contract route: %w", err)
	}

	// Determine flash loan source from the real route config
	switch FlashSource(route.FlashSource) {
	case FlashSourceBalancer:
		result.FlashLoanSource = "balancer"
	case FlashSourceUniswapV2:
		result.FlashLoanSource = "uniswap_v2"
	case FlashSourceUniswapV3:
		result.FlashLoanSource = "uniswap_v3"
	default:
		result.FlashLoanSource = "own_funds"
	}

	logger.Info("Contract route built",
		logger.String("opp_id", opp.ID),
		logger.String("chain", chain),
		logger.Int("hops", len(route.Steps)),
		logger.String("flash_amount", route.FlashAmount.String()),
		logger.Int("flash_source", int(route.FlashSource)),
		logger.String("flash_token", route.FlashToken.Hex()),
		logger.String("min_profit", route.MinProfit.String()),
		logger.String("deadline", route.Deadline.String()),
	)
	for i, step := range route.Steps {
		dexName := ""
		if i < len(opp.Path) && opp.Path[i] != nil {
			dexName = opp.Path[i].DEX
		}
		logger.Info("Route hop detail",
			logger.String("opp_id", opp.ID),
			logger.Int("hop", i),
			logger.String("dex", dexName),
			logger.Int("dex_type", int(step.DexType)),
			logger.String("router", step.Router.Hex()),
			logger.String("token_in", step.TokenIn.Hex()),
			logger.String("token_out", step.TokenOut.Hex()),
			logger.String("pair", step.Pair.Hex()),
			logger.String("fee", step.Fee.String()),
			logger.String("amount_out_min", step.AmountOutMin.String()),
		)
	}

	// Step 4: Ensure contract allowlist (routers/tokens) for this route
	// Must run BEFORE simulate() because the contract's preflight()
	// checks approvedTokens[] and approvedRouters[] mappings.
	// Approval txs are one-time per token (cached on-chain forever).
	if err := e.ensureContractAllowList(ctx, chain, client, wallet, contractAddress, flashABI, route.Steps); err != nil {
		return fmt.Errorf("contract allowlist check failed: %w", err)
	}

	// Step 5: Simulate the trade (free eth_call)
	// Now tokens are approved, simulate() can check actual swap profitability.
	// simulate() returns (wouldSucceed, expectedProfit, bestSource, info)
	{
		simData, simPackErr := flashABI.Pack("simulate", route)
		if simPackErr != nil {
			return fmt.Errorf("failed to encode simulate() call: %w", simPackErr)
		}
		simMsg := ethereum.CallMsg{
			From: wallet.Address(),
			To:   &contractAddress,
			Data: simData,
			Gas:  3_000_000, // simulate needs plenty of gas for multi-hop quotes
		}
		simOut, simErr := client.CallContract(ctx, simMsg)
		if simErr != nil {
			logger.Warn("Contract simulate() reverted — trade would fail, skipping",
				logger.String("opp_id", opp.ID),
				logger.String("chain", chain),
				logger.String("spread_pct", opp.SpreadPct.StringFixed(2)),
				logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
				logger.Err(simErr),
			)
			return fmt.Errorf("simulate() reverted: %w", simErr)
		}
		// Decode simulate output
		simResults, simUnpackErr := flashABI.Methods["simulate"].Outputs.Unpack(simOut)
		if simUnpackErr == nil && len(simResults) >= 4 {
			wouldSucceed, okSucceed := simResults[0].(bool)
			expectedProfit, okProfit := simResults[1].(*big.Int)
			bestSrc, okSrc := simResults[2].(uint8)
			info, okInfo := simResults[3].(string)
			if !okSucceed || !okProfit || !okSrc || !okInfo {
				logger.Warn("Contract simulate() type assertion failed, skipping simulation check",
					logger.String("opp_id", opp.ID),
				)
			} else {
				logger.Info("Contract simulate() result",
					logger.String("opp_id", opp.ID),
					logger.Bool("would_succeed", wouldSucceed),
					logger.String("expected_profit", expectedProfit.String()),
					logger.Int("best_source", int(bestSrc)),
					logger.String("info", info),
				)
				if !wouldSucceed {
					return fmt.Errorf("simulate() says trade would fail: %s", info)
				}
			}
		}
	}

	// Step 6: Encode the execute() call
	callData, err := flashABI.Pack("execute", route)
	if err != nil {
		return fmt.Errorf("failed to encode execute() call: %w", err)
	}

	// Step 7: Estimate gas (retry with backoff on rate limit)

	// Log full route details for debugging reverts
	for i, step := range route.Steps {
		logger.Info("Contract route step",
			logger.String("opp_id", opp.ID),
			logger.Int("step", i),
			logger.String("router", step.Router.Hex()),
			logger.Int("dex_type", int(step.DexType)),
			logger.String("token_in", step.TokenIn.Hex()),
			logger.String("token_out", step.TokenOut.Hex()),
			logger.String("pair", step.Pair.Hex()),
			logger.String("fee", step.Fee.String()),
			logger.String("amount_out_min", step.AmountOutMin.String()),
		)
	}
	logger.Info("Contract route params",
		logger.String("opp_id", opp.ID),
		logger.Int("flash_source", int(route.FlashSource)),
		logger.String("flash_token", route.FlashToken.Hex()),
		logger.String("flash_amount", route.FlashAmount.String()),
		logger.String("flash_pool", route.FlashPool.Hex()),
		logger.String("min_profit", route.MinProfit.String()),
		logger.String("deadline", route.Deadline.String()),
	)

	// Use estimateGas instead of hardcoded limits per route length.
	// Different DEX types (Solidly/LB/V3) have vastly different gas costs.
	estimateMsg := ethereum.CallMsg{
		From: wallet.Address(),
		To:   &contractAddress,
		Data: callData,
	}
	gasEstimate, estimateErr := client.EstimateGas(ctx, estimateMsg)
	var gasLimit uint64
	if estimateErr != nil {
		// Fallback to conservative per-step estimate if estimateGas fails
		numSteps := len(route.Steps)
		switch numSteps {
		case 2:
			gasLimit = 500_000
		case 3:
			gasLimit = 700_000
		case 4:
			gasLimit = 1_000_000
		default:
			gasLimit = 800_000
		}
		logger.Warn("estimateGas failed, using fallback gas limit",
			logger.String("opp_id", opp.ID),
			logger.Uint64("fallback_gas", gasLimit),
			logger.Err(estimateErr),
		)
	} else {
		// Add 20% buffer to estimate
		gasLimit = gasEstimate * 6 / 5
		// Minimum floor per step count
		minGas := uint64(300_000) + uint64(len(route.Steps))*150_000
		if gasLimit < minGas {
			gasLimit = minGas
		}
	}
	if limits.Get().Executor.MaxGasLimit > 0 && gasLimit > limits.Get().Executor.MaxGasLimit {
		gasLimit = limits.Get().Executor.MaxGasLimit
	}

	// Step 8: Get nonce, build, sign and send transaction
	nonce, err := e.getNonce(ctx, chain, client, wallet.Address())
	if err != nil {
		return fmt.Errorf("failed to get nonce: %w", err)
	}

	// EIP-1559 dynamic fee transaction (replaces legacy tx)
	baseFee, err := client.GetBaseFee(ctx)
	if err != nil {
		return fmt.Errorf("failed to get base fee: %w", err)
	}

	gasTipCap, err := client.GetGasTipCap(ctx)
	if err != nil {
		// Fallback tip: 1.5 nAVAX
		gasTipCap = big.NewInt(1_500_000_000)
	}

	// Apply gas price multiplier to tip
	multiplierScaled := e.gasPriceMultiplier.Mul(decimal.NewFromInt(100)).IntPart()
	gasTipCap = new(big.Int).Mul(gasTipCap, big.NewInt(multiplierScaled))
	gasTipCap.Div(gasTipCap, big.NewInt(100))

	// gasFeeCap = baseFee * 2 + gasTipCap
	gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	gasFeeCap.Add(gasFeeCap, gasTipCap)

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   client.GetChainID(),
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        &contractAddress,
		Value:     big.NewInt(0), // No ETH value — flash loans provide capital
		Data:      callData,
	})

	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		return fmt.Errorf("failed to sign contract tx: %w", err)
	}

	// Apply anti-MEV strategy for large trades.
	// Route through private RPC to avoid sandwich attacks on significant amounts.
	mevRisk := opp.MevRisk // from Brain ML assessment (0.0 if not available)
	flashAmountUSD := opp.OptimalAmountInUSD
	strategy := SelectAntiMevStrategy(mevRisk, flashAmountUSD, chain)
	result.AntiMevStrategy = strategy.String()

	var txHash common.Hash
	if strategy == StrategyPrivateRPC || strategy == StrategyCommitReveal {
		// Send via private RPC to hide from public mempool
		privateURL, privErr := GetPrivateRPCEndpoint(chain)
		if privErr == nil && privateURL != "" {
			txHash, err = client.SendTransactionViaEndpoint(ctx, signedTx, privateURL)
			if err != nil {
				logger.Warn("Private RPC send failed, falling back to public",
					logger.String("opp_id", opp.ID),
					logger.String("strategy", strategy.String()),
					logger.Err(err),
				)
				// Fall back to public RPC
				txHash, err = client.SendTransaction(ctx, signedTx)
			} else {
				logger.Info("Transaction sent via private RPC",
					logger.String("opp_id", opp.ID),
					logger.String("strategy", strategy.String()),
					logger.String("private_rpc", privateURL),
				)
			}
		} else {
			txHash, err = client.SendTransaction(ctx, signedTx)
		}
	} else {
		txHash, err = client.SendTransaction(ctx, signedTx)
	}
	if err != nil {
		// Reset nonce on send failure to prevent nonce gap
		e.resetNonce(chain, wallet.Address())
		return fmt.Errorf("failed to send contract tx: %w", err)
	}

	result.TxHash = txHash.Hex()
	result.TxHashes = []string{txHash.Hex()}
	result.SubmittedAt = time.Now()

	logger.Info("Contract transaction submitted",
		logger.String("opp_id", opp.ID),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("contract", contractAddr),
		logger.Uint64("gas_limit", gasLimit),
		logger.String("anti_mev", strategy.String()),
	)

	// Step 7: Wait for confirmation and parse result
	receipt, err := e.waitForConfirmation(ctx, chain, client, txHash.Hex())
	if err != nil {
		return fmt.Errorf("contract tx failed: %w", err)
	}

	result.GasUsed = receipt.GasUsed
	result.GasPrice = gasFeeCap.Uint64()
	result.BlockNumber = receipt.BlockNumber.Uint64()
	result.ConfirmedAt = time.Now()

	// Step 8: Parse TradeExecuted event for profit
	profit, err := e.parseTradeExecutedEvent(receipt, flashABI)
	if err != nil {
		logger.Warn("Failed to parse TradeExecuted event, using receipt status",
			logger.String("tx_hash", txHash.Hex()),
			logger.Err(err),
		)
		// Transaction succeeded (receipt.Status == 1) but we couldn't parse the event
		// This shouldn't happen but handle gracefully
		result.Status = ExecutionStatusConfirmed
		result.AmountIn = amountIn
		return nil
	}

	result.AmountIn = amountIn
	result.AmountOut = new(big.Int).Add(amountIn, profit)
	result.Status = ExecutionStatusConfirmed

	// Calculate profit in USD
	tokenDecimals := 18
	if len(opp.Path) > 0 && opp.Path[0] != nil && opp.Path[0].TokenInDec > 0 {
		tokenDecimals = int(opp.Path[0].TokenInDec)
	}
	divisor := decimal.New(1, int32(tokenDecimals))
	if !divisor.IsZero() {
		profitDec := decimal.NewFromBigInt(profit, 0)
		profitTokens := profitDec.Div(divisor)
		// Use token price for USD conversion
		if !req.TokenPriceUSD.IsZero() {
			result.ActualProfitUSD = profitTokens.Mul(req.TokenPriceUSD)
		} else {
			result.ActualProfitUSD = profitTokens // assume stablecoin if no price available
		}
	}

	// Calculate gas cost (same formula as direct executor)
	// StandardUSD is already USD per gas unit (wei→gwei→USD conversion done in scanner).
	// No extra division needed: gasUsed * StandardUSD = total gas cost in USD.
	gasPriceState, gpOk := e.state.GetGasPrice(chain)
	if gpOk && gasPriceState != nil && !gasPriceState.StandardUSD.IsZero() {
		result.GasCostUSD = decimal.NewFromInt(int64(receipt.GasUsed)).
			Mul(gasPriceState.StandardUSD)
	}

	// Deduct gas cost from profit (same as direct executor)
	result.ActualProfitUSD = result.ActualProfitUSD.Sub(result.GasCostUSD)

	// Build leg results for consistency with direct mode
	for i, leg := range opp.Path {
		if leg == nil {
			continue
		}
		legResult := &LegResult{
			Index:    i,
			DEX:      leg.DEX,
			Pool:     leg.Pool,
			TokenIn:  leg.TokenIn,
			TokenOut: leg.TokenOut,
			TxHash:   txHash.Hex(), // All legs share same tx
			Status:   ExecutionStatusConfirmed,
		}
		if i < len(result.Legs) {
			result.Legs[i] = legResult
		}
	}

	logger.Info("Contract execution completed",
		logger.String("opp_id", opp.ID),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("profit", profit.String()),
		logger.String("profit_usd", result.ActualProfitUSD.String()),
		logger.String("gas_cost_usd", result.GasCostUSD.String()),
		logger.Uint64("gas_used", receipt.GasUsed),
	)

	return nil
}

// buildContractRoute converts an Opportunity into a ContractArbitrageRoute struct.
func (e *Executor) buildContractRoute(opp *detector.Opportunity, amountIn *big.Int, req *ExecutionRequest) (*ContractArbitrageRoute, error) {
	if len(opp.Path) == 0 {
		return nil, fmt.Errorf("opportunity has no path")
	}

	chain := opp.Chain

	// Get DEX configs from ChainRegistry for proper type detection
	registryDEXes := contracts.GetDEXConfigsByName(chain)

	// Contract-compatible DEX whitelist.
	// The Solidity contract only supports standard UniswapV2 and UniswapV3 router ABIs.
	// Solidly forks (Chronos, Ramses, Velodrome, Thena, Aerodrome) use different
	// function signatures (Route[] instead of address[]) and are NOT compatible.
	// Algebra (Camelot V3) and LiquidityBook (TraderJoe LB) also have different ABIs.
	contractCompatibleDEXes := map[string]bool{
		// V2-compatible (standard getAmountsOut/swapExactTokensForTokens)
		"uniswap_v2":        true,
		"sushiswap":         true,
		"camelot":           true, // Camelot V2 uses standard V2 interface
		"traderjoe":         true, // TraderJoe V1 uses standard V2 interface
		"traderjoe_v2":      true, // TraderJoe V2 uses standard V2 interface
		"traderjoe_v2_avax": true, // Avalanche-specific name
		"pangolin":          true, // Pangolin (Avalanche) uses standard V2 interface
		"zyber":             true,
		"zyberswap":         true,
		"baseswap":          true,
		"pancakeswap":       true,
		"sushiswap_avax":    true, // Avalanche-specific name
		// V3-compatible (standard exactInputSingle/quoteExactInputSingle)
		"uniswap_v3":     true,
		"sushiswap_v3":   true,
		"pancakeswap_v3": true,
		// Base-specific V2/V3 names
		"uniswap_v2_base":      true,
		"sushiswap_base":       true,
		"uniswap_v3_base":      true,
		"sushiswap_v3_base":    true,
		"pancakeswap_v3_base":  true,
		"aerodrome_slipstream": true,
		// Solidly-compatible (Route[] interface — Chronos, Ramses, Velodrome, Aerodrome, Thena)
		"chronos":   true,
		"ramses_v2": true,
		"velodrome": true,
		"aerodrome": true,
		"thena":     true,
	}

	// Build swap steps
	steps := make([]ContractSwapStep, 0, len(opp.Path))
	for _, leg := range opp.Path {
		if leg == nil {
			continue
		}

		// Check DEX compatibility with the contract's ABI
		dexLowerName := strings.ToLower(leg.DEX)
		if !contractCompatibleDEXes[dexLowerName] {
			return nil, fmt.Errorf("DEX %s is not compatible with SafeFlashArbitrage contract (Solidly/Algebra/LB fork)", leg.DEX)
		}

		routerAddr := contracts.GetRouterAddress(chain, leg.DEX)
		if routerAddr == "" {
			return nil, fmt.Errorf("router not found for DEX %s on %s", leg.DEX, chain)
		}

		// Determine DEX type from ChainRegistry (authoritative source)
		var dexType uint8
		var dexFound bool
		if registryDEXes != nil {
			// Try exact match
			if cfg, ok := registryDEXes[leg.DEX]; ok {
				dexType, dexFound = mapRegistryTypeToDexType(cfg.Type)
			}
			// Try partial match
			if !dexFound {
				dexLower := strings.ToLower(leg.DEX)
				for name, cfg := range registryDEXes {
					if strings.Contains(strings.ToLower(name), dexLower) || strings.Contains(dexLower, strings.ToLower(name)) {
						dexType, dexFound = mapRegistryTypeToDexType(cfg.Type)
						if dexFound {
							break
						}
					}
				}
			}
		}

		// Last resort: name heuristic for DEXes not in ChainRegistry
		if !dexFound {
			dexLower := strings.ToLower(leg.DEX)
			switch {
			// Slipstream MUST be checked BEFORE "aerodrome" — it uses V3 concentrated liquidity,
			// NOT Solidly constant-product. Sending Solidly calldata to Slipstream reverts.
			case strings.Contains(dexLower, "slipstream"):
				dexType = uint8(DexTypeUniswapV3)
				dexFound = true
			case strings.Contains(dexLower, "chronos") || strings.Contains(dexLower, "ramses") ||
				strings.Contains(dexLower, "velodrome") || strings.Contains(dexLower, "aerodrome") ||
				strings.Contains(dexLower, "thena"):
				dexType = uint8(DexTypeSolidly)
				dexFound = true
			case strings.Contains(dexLower, "v3") || strings.Contains(dexLower, "pancakeswap_v3"):
				dexType = uint8(DexTypeUniswapV3)
				dexFound = true
			default:
				// Default to V2 for any swap-like DEX
				dexType = uint8(DexTypeUniswapV2)
				dexFound = true
			}
		}

		if !dexFound {
			return nil, fmt.Errorf("could not determine DEX type for %s on %s", leg.DEX, chain)
		}

		// Calculate minAmountOut with slippage
		minAmountOut := big.NewInt(0)
		if leg.AmountOut != nil {
			slippageInt := e.defaultSlippage.Mul(decimal.NewFromInt(100)).IntPart()
			slippageFactor := big.NewInt(10000 - slippageInt)
			minAmountOut = new(big.Int).Mul(leg.AmountOut, slippageFactor)
			minAmountOut.Div(minAmountOut, big.NewInt(10000))
		}

		// Fee field meaning depends on DexType:
		// - UniswapV3: pool fee tier (100, 500, 3000, 10000)
		// - LiquidityBook: binStep (e.g. 15, 20, 25)
		// - Algebra/BalancerV3/Fluid: not used (set to 0)
		fee := big.NewInt(int64(leg.PoolFee))
		if fee.Sign() == 0 && dexType == uint8(DexTypeUniswapV3) {
			fee = big.NewInt(3000) // default 0.3% for V3
		}
		if fee.Sign() == 0 && dexType == uint8(DexTypeLiquidityBook) {
			fee = big.NewInt(20) // default binStep for LB
		}

		contractDexType, supported := toContractDexType(dexType)
		if !supported {
			logger.Warn("Unsupported DEX type for contract, skipping leg",
				logger.String("dex", leg.DEX),
				logger.Int("dex_type", int(dexType)),
				logger.String("chain", chain),
			)
			return nil, fmt.Errorf("DEX %s has unsupported type %d for contract execution", leg.DEX, dexType)
		}

		step := ContractSwapStep{
			Router:       common.HexToAddress(routerAddr),
			DexType:      contractDexType,
			TokenIn:      common.HexToAddress(leg.TokenIn),
			TokenOut:     common.HexToAddress(leg.TokenOut),
			Pair:         common.HexToAddress(leg.Pool),
			Fee:          fee,
			AmountOutMin: minAmountOut,
		}
		steps = append(steps, step)
	}

	if len(steps) == 0 {
		return nil, fmt.Errorf("no valid steps in route")
	}

	// Flash token is the first token in the path
	flashToken := common.HexToAddress(opp.Path[0].TokenIn)

	// Flash source: use override from execution loop, or auto-select
	var flashSource uint8
	var flashPool common.Address
	if req.FlashSourceOverride > 0 {
		// Execution loop has already determined the best flash source for this chain
		flashSource = uint8(req.FlashSourceOverride)
		if req.FlashPoolOverride != "" {
			flashPool = common.HexToAddress(req.FlashPoolOverride)
		}
	} else if req.UseFlashLoan {
		// Legacy path: try Balancer (only valid on chains that have it)
		flashSource = uint8(FlashSourceBalancer)
	} else {
		flashSource = uint8(FlashSourceNone)
	}

	// Min profit: set to ~50% of estimated profit in token units.
	// EstimatedProfitUSD is in USD; we must divide by tokenPriceUSD to get token amount,
	// then scale by 10^decimals to get raw wei units.
	// Example: profit=$18, WETH=$1954 → 18/2/1954 = 0.0046 WETH → 0.0046 * 10^18 wei
	minProfit := big.NewInt(0)
	if !opp.EstimatedProfitUSD.IsZero() {
		tokenDecimals := int32(18)
		if len(opp.Path) > 0 && opp.Path[0] != nil && opp.Path[0].TokenInDec > 0 {
			tokenDecimals = int32(opp.Path[0].TokenInDec)
		} else {
			// Same decimals fallback as convertToRawUnits
			if len(opp.Path) > 0 && opp.Path[0] != nil {
				tokenLower := strings.ToLower(opp.Path[0].TokenIn)
				if info, ok := knownStablecoins[tokenLower]; ok {
					tokenDecimals = int32(info.decimals)
				} else if dec, ok := knownTokenDecimals[tokenLower]; ok {
					tokenDecimals = int32(dec)
				}
			}
		}

		halfProfitUSD := opp.EstimatedProfitUSD.Div(decimal.NewFromInt(2))

		// Convert USD to token units using tokenPriceUSD from execution loop
		var profitInTokens decimal.Decimal
		if !req.TokenPriceUSD.IsZero() {
			profitInTokens = halfProfitUSD.Div(req.TokenPriceUSD)
		} else {
			// Fallback: assume stablecoin (1 USD = 1 token)
			profitInTokens = halfProfitUSD
		}

		// Scale to raw units: profitInTokens * 10^decimals
		scaled := profitInTokens.Mul(decimal.New(1, tokenDecimals))
		minProfit = scaled.BigInt()
		if minProfit.Sign() < 0 {
			minProfit = big.NewInt(0)
		}
	}

	// Deadline
	deadline := big.NewInt(time.Now().Add(limits.Get().Executor.TxDeadline).Unix())

	route := &ContractArbitrageRoute{
		FlashSource: flashSource,
		FlashToken:  flashToken,
		FlashAmount: amountIn,
		FlashPool:   flashPool,
		Steps:       steps,
		MinProfit:   minProfit,
		Deadline:    deadline,
	}

	return route, nil
}

// PreloadContractApprovals checks on-chain approval state for all known routers/tokens
// and sends approval transactions for any that are not yet approved.
// This runs at startup so that during execution we never waste time on approvals.
func (e *Executor) PreloadContractApprovals(chain string) {
	e.approvalMu.Lock()
	if e.approvedRouters[chain] == nil {
		e.approvedRouters[chain] = make(map[common.Address]bool)
	}
	if e.approvedTokens[chain] == nil {
		e.approvedTokens[chain] = make(map[common.Address]bool)
	}
	e.approvalMu.Unlock()

	contractAddrStr, ok := e.config.Executor.ContractAddresses[chain]
	if !ok || contractAddrStr == "" {
		return
	}
	contractAddress := common.HexToAddress(contractAddrStr)

	client := e.evmClients[chain]
	if client == nil {
		logger.Warn("No EVM client for chain, skipping pre-approval", logger.String("chain", chain))
		return
	}
	wallet := client.GetWallet()
	if wallet == nil {
		logger.Warn("No wallet for chain, skipping pre-approval", logger.String("chain", chain))
		return
	}

	flashABI, err := abi.JSON(strings.NewReader(contracts.SafeFlashArbitrageABI))
	if err != nil {
		logger.Error("Failed to parse flash ABI for pre-approval", logger.Err(err))
		return
	}

	// Collect all known routers
	var routers []common.Address
	dexConfigs := contracts.GetDEXConfigsByName(chain)
	for _, cfg := range dexConfigs {
		if (cfg.Router != common.Address{}) {
			routers = append(routers, cfg.Router)
		}
	}

	// Collect all known tokens (wrapped native + stablecoins)
	var tokens []common.Address
	if info, ok := contracts.ChainRegistry[chain]; ok {
		if (info.WrappedNative != common.Address{}) {
			tokens = append(tokens, info.WrappedNative)
		}
		for _, addr := range info.StableCoins {
			if (addr != common.Address{}) {
				tokens = append(tokens, addr)
			}
		}
	}

	// Hardcoded well-known Arbitrum tokens
	if chain == "arbitrum" {
		extraTokens := []string{
			"0x2f2a2543B76A4166549F7aaB2e75Bef0aefC5B0f", // WBTC
			"0x912CE59144191C1204E64559FE8253a0e49E6548", // ARB
			"0xfc5A1A6EB076a2C7aD06eD22C90d7E710E35ad0a", // GMX
			"0xf97f4df75117a78c1A5a0DBb814Af92458539FB4", // LINK
			"0xFa7F8980b0f1E64A2062791cc3b0871572f1F7f0", // UNI
			"0x3d9907F9a368ad0a51Be60f7Da3b97cf940982D8", // GRAIL
		}
		for _, addr := range extraTokens {
			tokens = append(tokens, common.HexToAddress(addr))
		}
	}

	// Hardcoded well-known Base tokens
	if chain == "base" {
		extraTokens := []string{
			"0xd9aAEc86B65D86f6A7B5B1b0c42FFA531710b6CA", // USDbC
			"0x2Ae3F1Ec7F1F5012CFEab0185bfc7aa3cf0DEc22", // cbETH
			"0x940181a94A35A4569E4529A3CDfB74e38FD98631", // AERO
			"0x50c5725949A6F0c72E6C4a641F24049A917DB0Cb", // DAI
			"0xcbB7C0000aB88B473b1f5aFd9ef808440eed33Bf", // cbBTC
		}
		for _, addr := range extraTokens {
			tokens = append(tokens, common.HexToAddress(addr))
		}
	}

	logger.Info("Pre-approving known addresses on-chain",
		logger.String("chain", chain),
		logger.Int("routers", len(routers)),
		logger.Int("tokens", len(tokens)),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	approvedR, sentR := 0, 0
	for _, router := range routers {
		ok, err := e.isContractApprovedWithRetry(ctx, client, contractAddress, flashABI, "approvedRouters", router, chain)
		if err != nil {
			logger.Debug("Pre-approval: router check failed, will check lazily",
				logger.String("chain", chain), logger.String("router", router.Hex()), logger.Err(err))
			continue
		}
		if ok {
			e.setRouterApproved(chain, router)
			approvedR++
			continue
		}
		// Not approved — send approval tx
		if err := e.sendContractApprovalTx(ctx, chain, client, wallet, contractAddress, flashABI, "approveRouter", router); err != nil {
			logger.Warn("Pre-approval: router approval tx failed",
				logger.String("chain", chain), logger.String("router", router.Hex()), logger.Err(err))
			if strings.Contains(err.Error(), "nonce") {
				e.resetNonce(chain, wallet.Address())
			}
			continue
		}
		e.setRouterApproved(chain, router)
		sentR++
	}

	approvedT, sentT := 0, 0
	for _, token := range tokens {
		ok, err := e.isContractApprovedWithRetry(ctx, client, contractAddress, flashABI, "approvedTokens", token, chain)
		if err != nil {
			logger.Debug("Pre-approval: token check failed, will check lazily",
				logger.String("chain", chain), logger.String("token", token.Hex()), logger.Err(err))
			continue
		}
		if ok {
			e.setTokenApproved(chain, token)
			approvedT++
			continue
		}
		// Not approved — send approval tx
		if err := e.sendContractApprovalTx(ctx, chain, client, wallet, contractAddress, flashABI, "approveToken", token); err != nil {
			logger.Warn("Pre-approval: token approval tx failed",
				logger.String("chain", chain), logger.String("token", token.Hex()), logger.Err(err))
			if strings.Contains(err.Error(), "nonce") {
				e.resetNonce(chain, wallet.Address())
			}
			continue
		}
		e.setTokenApproved(chain, token)
		sentT++
	}

	logger.Info("Pre-approval complete",
		logger.String("chain", chain),
		logger.Int("routers_already_ok", approvedR),
		logger.Int("routers_approved_now", sentR),
		logger.Int("tokens_already_ok", approvedT),
		logger.Int("tokens_approved_now", sentT),
	)
}

// ensureContractAllowList checks if routers/tokens are in the approval cache.
// For cached addresses, no RPC call is needed.
// For uncached addresses, it tries a single on-chain check with rate-limit awareness.
// If rate-limited, it skips the check — estimateGas will catch any "not approved" revert.
// This prevents Alchemy rate limit errors from blocking ALL trades.
func (e *Executor) ensureContractAllowList(
	ctx context.Context,
	chain string,
	client *evm.EVMClient,
	wallet *evm.Wallet,
	contractAddress common.Address,
	flashABI abi.ABI,
	steps []ContractSwapStep,
) error {
	if len(steps) == 0 {
		return nil
	}

	routers := make(map[common.Address]struct{})
	tokens := make(map[common.Address]struct{})
	for _, s := range steps {
		if (s.Router != common.Address{}) {
			routers[s.Router] = struct{}{}
		}
		if (s.TokenIn != common.Address{}) {
			tokens[s.TokenIn] = struct{}{}
		}
		if (s.TokenOut != common.Address{}) {
			tokens[s.TokenOut] = struct{}{}
		}
	}

	e.approvalMu.Lock()
	if e.approvedRouters[chain] == nil {
		e.approvedRouters[chain] = make(map[common.Address]bool)
	}
	if e.approvedTokens[chain] == nil {
		e.approvedTokens[chain] = make(map[common.Address]bool)
	}
	e.approvalMu.Unlock()

	// Check routers — only do on-chain check for uncached ones
	for router := range routers {
		if e.isRouterApprovedCached(chain, router) {
			continue
		}
		if e.isRouterApprovalPending(chain, router) {
			continue
		}
		if e.isApprovalInCooldown(chain, "approveRouter", router) {
			logger.Debug("Router approval in cooldown, skipping",
				logger.String("chain", chain),
				logger.String("router", router.Hex()),
			)
			continue
		}
		// Uncached router — try on-chain check with retry on rate limit
		ok, checkErr := e.isContractApprovedWithRetry(ctx, client, contractAddress, flashABI, "approvedRouters", router, chain)
		if checkErr != nil && !strings.Contains(checkErr.Error(), "429") && !strings.Contains(checkErr.Error(), "rate limit") {
			return fmt.Errorf("check router approval: %w", checkErr)
		}
		if ok {
			e.setRouterApproved(chain, router)
			e.clearApprovalCooldown(chain, "approveRouter", router)
			continue
		}
		// If rate-limited OR not approved — proceed with approval (safe: idempotent)
		// Router not approved on-chain — simulate first (free eth_call), then send real tx
		logger.Warn("Router not approved on-chain, simulating approval tx",
			logger.String("chain", chain),
			logger.String("router", router.Hex()),
		)
		if simErr := e.simulateApprovalTx(ctx, client, wallet, contractAddress, flashABI, "approveRouter", router); simErr != nil {
			logger.Error("Router approval simulation failed (would revert on-chain), skipping",
				logger.String("chain", chain),
				logger.String("router", router.Hex()),
				logger.Err(simErr),
			)
			e.markApprovalFailed(chain, "approveRouter", router)
			continue // Don't waste gas on a tx that will revert
		}
		if err := e.sendContractApprovalTx(ctx, chain, client, wallet, contractAddress, flashABI, "approveRouter", router); err != nil {
			errStr := err.Error()
			if strings.Contains(errStr, "429") || strings.Contains(errStr, "capacity") {
				logger.Warn("Rate limited sending router approval, skipping",
					logger.String("chain", chain),
					logger.String("router", router.Hex()),
				)
				continue
			}
			if strings.Contains(errStr, "nonce") {
				e.resetNonce(chain, wallet.Address())
			}
			e.markApprovalFailed(chain, "approveRouter", router)
			logger.Error("Router approval tx failed, cooldown 10min",
				logger.String("chain", chain),
				logger.String("router", router.Hex()),
				logger.Err(err),
			)
			continue // Don't fail the whole opportunity — skip this router
		}
		e.setRouterApproved(chain, router)
		e.clearApprovalCooldown(chain, "approveRouter", router)
	}

	// Check tokens — only do on-chain check for uncached ones
	for token := range tokens {
		if e.isTokenApprovedCached(chain, token) {
			continue
		}
		if e.isTokenApprovalPending(chain, token) {
			continue
		}
		if e.isApprovalInCooldown(chain, "approveToken", token) {
			logger.Debug("Token approval in cooldown, skipping",
				logger.String("chain", chain),
				logger.String("token", token.Hex()),
			)
			continue
		}
		// Uncached token — try on-chain check with retry on rate limit
		ok, checkErr := e.isContractApprovedWithRetry(ctx, client, contractAddress, flashABI, "approvedTokens", token, chain)
		if checkErr != nil && !strings.Contains(checkErr.Error(), "429") && !strings.Contains(checkErr.Error(), "rate limit") {
			return fmt.Errorf("check token approval: %w", checkErr)
		}
		if ok {
			e.setTokenApproved(chain, token)
			e.clearApprovalCooldown(chain, "approveToken", token)
			continue
		}
		// If rate-limited OR not approved — proceed with approval (safe: idempotent)
		// Token not approved on-chain — simulate first (free eth_call), then send real tx
		logger.Warn("Token not approved on-chain, simulating approval tx",
			logger.String("chain", chain),
			logger.String("token", token.Hex()),
		)
		if simErr := e.simulateApprovalTx(ctx, client, wallet, contractAddress, flashABI, "approveToken", token); simErr != nil {
			logger.Error("Token approval simulation failed (would revert on-chain), skipping",
				logger.String("chain", chain),
				logger.String("token", token.Hex()),
				logger.Err(simErr),
			)
			e.markApprovalFailed(chain, "approveToken", token)
			continue // Don't waste gas on a tx that will revert
		}
		if err := e.sendContractApprovalTx(ctx, chain, client, wallet, contractAddress, flashABI, "approveToken", token); err != nil {
			errStr := err.Error()
			if strings.Contains(errStr, "429") || strings.Contains(errStr, "capacity") {
				logger.Warn("Rate limited sending token approval, skipping",
					logger.String("chain", chain),
					logger.String("token", token.Hex()),
				)
				continue
			}
			if strings.Contains(errStr, "nonce") {
				e.resetNonce(chain, wallet.Address())
			}
			e.markApprovalFailed(chain, "approveToken", token)
			logger.Error("Token approval tx failed, cooldown 10min",
				logger.String("chain", chain),
				logger.String("token", token.Hex()),
				logger.Err(err),
			)
			continue // Don't fail the whole opportunity — skip this token
		}
		e.setTokenApproved(chain, token)
		e.clearApprovalCooldown(chain, "approveToken", token)
	}

	return nil
}

func (e *Executor) PreApproveTokens(ctx context.Context, chain string, tokens []common.Address) error {
	if len(tokens) == 0 {
		return nil
	}

	client, ok := e.evmClients[chain]
	if !ok {
		return fmt.Errorf("EVM client not found for chain: %s", chain)
	}

	wallet := client.GetWallet()
	if wallet == nil {
		return fmt.Errorf("wallet not configured for chain: %s", chain)
	}

	contractAddrHex, ok := e.config.Executor.ContractAddresses[chain]
	if !ok || contractAddrHex == "" {
		return fmt.Errorf("SafeFlashArbitrage contract not configured for chain: %s", chain)
	}
	contractAddress := common.HexToAddress(contractAddrHex)

	flashABI, err := abi.JSON(strings.NewReader(contracts.SafeFlashArbitrageABI))
	if err != nil {
		return fmt.Errorf("failed to parse SafeFlashArbitrage ABI: %w", err)
	}

	for _, token := range tokens {
		if e.isTokenApprovedCached(chain, token) || e.isTokenApprovalPending(chain, token) {
			continue
		}
		// Check cooldown — don't retry failed approvals for 10 minutes
		if e.isApprovalInCooldown(chain, "approveToken", token) {
			continue
		}
		ok, err := e.isContractTokenApproved(ctx, client, contractAddress, flashABI, token)
		if err != nil {
			// On RPC errors, don't fail the whole batch — skip this token
			logger.Debug("PreApproveTokens: on-chain check failed, skipping",
				logger.String("chain", chain),
				logger.String("token", token.Hex()),
				logger.Err(err),
			)
			continue
		}
		if ok {
			e.setTokenApproved(chain, token)
			e.clearApprovalCooldown(chain, "approveToken", token)
			continue
		}
		// Simulate first (free eth_call) before sending real tx
		if simErr := e.simulateApprovalTx(ctx, client, wallet, contractAddress, flashABI, "approveToken", token); simErr != nil {
			logger.Debug("PreApproveTokens: simulation failed, skipping",
				logger.String("chain", chain),
				logger.String("token", token.Hex()),
				logger.Err(simErr),
			)
			e.markApprovalFailed(chain, "approveToken", token)
			continue
		}
		if err := e.sendContractApprovalTx(ctx, chain, client, wallet, contractAddress, flashABI, "approveToken", token); err != nil {
			e.markApprovalFailed(chain, "approveToken", token)
			// On nonce errors, stop the entire batch — all further txs will also fail
			errStr := err.Error()
			if strings.Contains(errStr, "nonce") {
				logger.Warn("PreApproveTokens: nonce error, stopping batch and resetting nonce",
					logger.String("chain", chain),
					logger.Err(err),
				)
				e.resetNonce(chain, wallet.Address())
				return nil // Don't return error — let next scan retry with fresh nonce
			}
			logger.Warn("PreApproveTokens: approval tx failed, cooldown 10min",
				logger.String("chain", chain),
				logger.String("token", token.Hex()),
				logger.Err(err),
			)
			continue // Don't fail the whole batch
		}
		e.setTokenApproved(chain, token)
		e.clearApprovalCooldown(chain, "approveToken", token)
	}

	return nil
}

func (e *Executor) isContractRouterApproved(ctx context.Context, client *evm.EVMClient, contractAddress common.Address, flashABI abi.ABI, router common.Address) (bool, error) {
	data, err := flashABI.Pack("approvedRouters", router)
	if err != nil {
		return false, err
	}
	out, err := client.CallContract(ctx, ethereum.CallMsg{To: &contractAddress, Data: data})
	if err != nil {
		return false, err
	}
	decoded, err := flashABI.Methods["approvedRouters"].Outputs.Unpack(out)
	if err != nil || len(decoded) == 0 {
		return false, err
	}
	ok, _ := decoded[0].(bool)
	return ok, nil
}

func (e *Executor) isContractTokenApproved(ctx context.Context, client *evm.EVMClient, contractAddress common.Address, flashABI abi.ABI, token common.Address) (bool, error) {
	data, err := flashABI.Pack("approvedTokens", token)
	if err != nil {
		return false, err
	}
	out, err := client.CallContract(ctx, ethereum.CallMsg{To: &contractAddress, Data: data})
	if err != nil {
		return false, err
	}
	decoded, err := flashABI.Methods["approvedTokens"].Outputs.Unpack(out)
	if err != nil || len(decoded) == 0 {
		return false, err
	}
	ok, _ := decoded[0].(bool)
	return ok, nil
}

// isContractApprovedWithRetry checks on-chain approval (approvedRouters/approvedTokens mapping)
// with retry on 429 rate limit errors. Returns (true, nil) if approved, (false, nil) if not,
// or (false, err) if a non-rate-limit error occurs or persistent rate limit after retries.
func (e *Executor) isContractApprovedWithRetry(
	ctx context.Context,
	client *evm.EVMClient,
	contractAddress common.Address,
	flashABI abi.ABI,
	mappingName string,
	target common.Address,
	chain string,
) (bool, error) {
	data, err := flashABI.Pack(mappingName, target)
	if err != nil {
		return false, fmt.Errorf("pack %s: %w", mappingName, err)
	}
	callMsg := ethereum.CallMsg{To: &contractAddress, Data: data}

	for attempt := 0; attempt < 3; attempt++ {
		out, callErr := client.CallContract(ctx, callMsg)
		if callErr == nil {
			decoded, unpackErr := flashABI.Methods[mappingName].Outputs.Unpack(out)
			if unpackErr != nil || len(decoded) == 0 {
				return false, unpackErr
			}
			ok, _ := decoded[0].(bool)
			return ok, nil
		}
		errStr := callErr.Error()
		if strings.Contains(errStr, "429") || strings.Contains(errStr, "rate limit") || strings.Contains(errStr, "capacity") {
			logger.Debug("On-chain approval check rate limited, retrying",
				logger.String("chain", chain),
				logger.String("mapping", mappingName),
				logger.String("target", target.Hex()),
				logger.Int("attempt", attempt+1),
			)
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
			continue
		}
		return false, callErr
	}
	// Persistent rate limit — return false so caller proceeds with approval
	logger.Warn("On-chain approval check: persistent rate limit, assuming not approved",
		logger.String("chain", chain),
		logger.String("mapping", mappingName),
		logger.String("target", target.Hex()),
	)
	return false, fmt.Errorf("rate limit after 3 retries for %s check", mappingName)
}

// simulateApprovalTx does a free eth_call to check if the approval tx would succeed.
// This prevents wasting gas on txs that will definitely revert.
func (e *Executor) simulateApprovalTx(
	ctx context.Context,
	client *evm.EVMClient,
	wallet *evm.Wallet,
	contractAddress common.Address,
	flashABI abi.ABI,
	method string,
	target common.Address,
) error {
	data, err := flashABI.Pack(method, target, true)
	if err != nil {
		return fmt.Errorf("pack %s: %w", method, err)
	}
	from := wallet.Address()
	callMsg := ethereum.CallMsg{
		From: from,
		To:   &contractAddress,
		Data: data,
		Gas:  150_000,
	}
	// Retry on 429 rate limit (up to 3 attempts with 2s backoff)
	for attempt := 0; attempt < 3; attempt++ {
		_, err = client.CallContract(ctx, callMsg)
		if err == nil {
			return nil
		}
		if strings.Contains(err.Error(), "429") || strings.Contains(err.Error(), "rate limit") {
			logger.Debug("simulateApprovalTx rate limited, retrying",
				logger.String("method", method),
				logger.String("target", target.Hex()),
				logger.Int("attempt", attempt+1),
			)
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
			continue
		}
		return fmt.Errorf("eth_call simulation reverted: %w", err)
	}
	// Skip approval simulation on persistent rate limit — proceed with actual tx
	// (the on-chain tx will revert if it's truly invalid, costing only gas)
	logger.Warn("simulateApprovalTx: persistent rate limit, skipping simulation",
		logger.String("method", method),
		logger.String("target", target.Hex()),
	)
	return nil
}

func (e *Executor) sendContractApprovalTx(
	ctx context.Context,
	chain string,
	client *evm.EVMClient,
	wallet *evm.Wallet,
	contractAddress common.Address,
	flashABI abi.ABI,
	method string,
	target common.Address,
) error {
	data, err := flashABI.Pack(method, target, true)
	if err != nil {
		return err
	}

	nonce, err := e.getNonce(ctx, chain, client, wallet.Address())
	if err != nil {
		return err
	}

	// Contract approveToken/approveRouter calls an internal function on the contract,
	// NOT a standard ERC20 approve. They need more gas than a simple approve (50K).
	// Use 150K to cover the contract logic + internal approve call.
	tx := &evm.Transaction{
		To:       contractAddress,
		Value:    big.NewInt(0),
		Data:     data,
		GasLimit: 150_000,
		Nonce:    nonce,
	}

	built, err := client.BuildTransaction(ctx, tx)
	if err != nil {
		return err
	}
	signed, err := wallet.SignTransaction(built)
	if err != nil {
		return err
	}

	txHash, err := client.SendTransaction(ctx, signed)
	if err != nil {
		return err
	}

	logger.Info("Contract approval submitted, waiting for confirmation",
		logger.String("chain", chain),
		logger.String("method", method),
		logger.String("target", target.Hex()),
		logger.String("tx_hash", txHash.Hex()),
	)

	// Wait for the approval tx to be confirmed before returning.
	// Without this, estimateGas would run before the token is approved on-chain.
	confirmCtx, confirmCancel := context.WithTimeout(ctx, 15*time.Second)
	defer confirmCancel()
	receipt, waitErr := e.waitForConfirmation(confirmCtx, chain, client, txHash.Hex())
	if waitErr != nil {
		logger.Warn("Approval tx failed or timed out",
			logger.String("chain", chain),
			logger.String("method", method),
			logger.String("target", target.Hex()),
			logger.Err(waitErr),
		)
		return fmt.Errorf("approval tx not confirmed: %w", waitErr)
	}
	if receipt.Status == 0 {
		return fmt.Errorf("approval tx reverted: %s", txHash.Hex())
	}

	logger.Info("Contract approval confirmed",
		logger.String("chain", chain),
		logger.String("method", method),
		logger.String("target", target.Hex()),
	)
	return nil
}

func (e *Executor) setRouterApproved(chain string, router common.Address) {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	if e.approvedRouters[chain] == nil {
		e.approvedRouters[chain] = make(map[common.Address]bool)
	}
	e.approvedRouters[chain][router] = true
}

func (e *Executor) setTokenApproved(chain string, token common.Address) {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	if e.approvedTokens[chain] == nil {
		e.approvedTokens[chain] = make(map[common.Address]bool)
	}
	e.approvedTokens[chain][token] = true
}

func (e *Executor) isRouterApprovedCached(chain string, router common.Address) bool {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	return e.approvedRouters[chain][router]
}

func (e *Executor) isTokenApprovedCached(chain string, token common.Address) bool {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	return e.approvedTokens[chain][token]
}

func (e *Executor) isRouterApprovalPending(chain string, router common.Address) bool {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	return e.pendingRouters[chain][router]
}

func (e *Executor) isTokenApprovalPending(chain string, token common.Address) bool {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	return e.pendingTokens[chain][token]
}

// approvalCooldownKey builds a key for the failed approval cooldown map.
func approvalCooldownKey(chain, method string, addr common.Address) string {
	return chain + ":" + method + ":" + addr.Hex()
}

// isApprovalInCooldown returns true if a failed approval is still in cooldown (10 minutes).
func (e *Executor) isApprovalInCooldown(chain, method string, addr common.Address) bool {
	key := approvalCooldownKey(chain, method, addr)
	if v, ok := e.failedApprovalCooldown.Load(key); ok {
		failedAt, _ := v.(time.Time)
		if time.Since(failedAt) < 10*time.Minute {
			return true
		}
		// Cooldown expired — remove entry
		e.failedApprovalCooldown.Delete(key)
	}
	return false
}

// markApprovalFailed records a failed approval to prevent retrying for 10 minutes.
func (e *Executor) markApprovalFailed(chain, method string, addr common.Address) {
	key := approvalCooldownKey(chain, method, addr)
	e.failedApprovalCooldown.Store(key, time.Now())
}

// clearApprovalCooldown removes the cooldown for an address (e.g. after successful approval).
func (e *Executor) clearApprovalCooldown(chain, method string, addr common.Address) {
	key := approvalCooldownKey(chain, method, addr)
	e.failedApprovalCooldown.Delete(key)
}

func (e *Executor) markApprovalPending(chain string, method string, target common.Address) {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	switch method {
	case "approveRouter":
		if e.pendingRouters[chain] == nil {
			e.pendingRouters[chain] = make(map[common.Address]bool)
		}
		e.pendingRouters[chain][target] = true
	case "approveToken":
		if e.pendingTokens[chain] == nil {
			e.pendingTokens[chain] = make(map[common.Address]bool)
		}
		e.pendingTokens[chain][target] = true
	}
}

// parseTradeExecutedEvent extracts the profit from TradeExecuted event logs.
func (e *Executor) parseTradeExecutedEvent(receipt *types.Receipt, flashABI abi.ABI) (*big.Int, error) {
	tradeExecutedEvent := flashABI.Events["TradeExecuted"]
	if tradeExecutedEvent.ID == (common.Hash{}) {
		return nil, fmt.Errorf("TradeExecuted event not found in ABI")
	}

	for _, vLog := range receipt.Logs {
		if len(vLog.Topics) == 0 {
			continue
		}
		if vLog.Topics[0] != tradeExecutedEvent.ID {
			continue
		}

		// Decode non-indexed fields: source(uint8), flashAmount(uint256), profit(uint256), hops(uint8), gasUsed(uint256)
		values, err := tradeExecutedEvent.Inputs.NonIndexed().Unpack(vLog.Data)
		if err != nil {
			return nil, fmt.Errorf("failed to unpack TradeExecuted: %w", err)
		}

		if len(values) < 3 {
			return nil, fmt.Errorf("TradeExecuted event has %d values, expected at least 3", len(values))
		}

		// values[2] is profit (uint256)
		profit, ok := values[2].(*big.Int)
		if !ok {
			return nil, fmt.Errorf("profit field is not *big.Int")
		}

		logger.Debug("TradeExecuted event parsed",
			logger.String("profit", profit.String()),
		)

		return profit, nil
	}

	return nil, fmt.Errorf("TradeExecuted event not found in receipt logs")
}

// mapRegistryTypeToDexType converts ChainRegistry DEX type string to Solidity DexType enum value.
func mapRegistryTypeToDexType(registryType string) (uint8, bool) {
	switch registryType {
	case "v2":
		return uint8(DexTypeUniswapV2), true
	case "v3":
		return uint8(DexTypeUniswapV3), true
	case "solidly":
		return uint8(DexTypeSolidly), true
	case "algebra":
		return uint8(DexTypeAlgebra), true
	case "lb":
		return uint8(DexTypeLiquidityBook), true
	case "balancer":
		return uint8(DexTypeBalancerV3), true
	case "fluid":
		return uint8(DexTypeFluid), true
	default:
		return 0, false
	}
}
