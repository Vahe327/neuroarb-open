package executor

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/pkg/logger"
)

// LIQUIDATION MODULE — Execution Pipeline
//
// Handles the actual transaction building, simulation, and sending for liquidations.
// Follows the same pattern as BSCOnchainExecutor: eth_call sim → gas estimate → send TX.

// executeLiquidation performs the full execution pipeline for a liquidation opportunity.
func (lm *LiquidationMonitor) executeLiquidation(
	ctx context.Context,
	opp *LiquidationOpportunity,
) (*LiquidationResult, error) {
	start := time.Now()

	// Pipeline latency tracking timestamps
	var preflightDone, simDone, buildSignDone, sendDone time.Time

	result := &LiquidationResult{
		OpportunityID:  opp.ID,
		Borrower:       opp.Borrower,
		Protocol:       opp.Protocol,
		Chain:          opp.Chain,
		ProfitExpected: opp.NetProfitUSD,
		ExecutedAt:     start,
	}

	// 1. Determine chain client and contract (use dedicated liquidation client if available)
	client, ok := lm.getChainClient(opp.Chain)
	if !ok {
		return nil, fmt.Errorf("no EVM client for chain %s", opp.Chain)
	}

	var contractAddr common.Address
	if opp.Chain == "bsc" {
		contractAddr = lm.bscContractAddr
	} else if opp.Chain == "sonic" {
		contractAddr = lm.sonicContractAddr
	} else {
		contractAddr = lm.avaxContractAddr
	}

	if contractAddr == (common.Address{}) {
		return nil, fmt.Errorf("no liquidation contract deployed on %s", opp.Chain)
	}

	// 2. Find swap route for collateral sale (direct or multi-hop)
	if opp.CollAmount == nil || opp.CollAmount.Sign() <= 0 {
		return nil, fmt.Errorf("collateral amount is nil or zero for %s", opp.Borrower.Hex()[:10])
	}
	if opp.SwapRoute == nil && opp.DexPool == (common.Address{}) {
		route, err := lm.findBestSwapRouteBatched(ctx, client, opp.Chain, opp.CollToken, opp.DebtToken, opp.CollAmount)
		if err != nil {
			return nil, fmt.Errorf("no swap route for collateral sale: %w", err)
		}
		opp.SwapRoute = route
		// Set DexPool from first hop for compatibility (logs, preflight)
		opp.DexPool = route.Hops[0].Pool
		opp.ZeroForOne = route.Hops[0].ZeroForOne
		opp.DexFeeBps = route.Hops[0].FeeBps
	}

	// 3. Validate flash loan source (should be set by evaluateAndQueue)
	if opp.FlashPool == (common.Address{}) {
		// Fallback: find flash source now (shouldn't happen normally — evaluateAndQueue sets it)
		flashSource, flashErr := lm.findFlashLoanSource(ctx, opp.DebtToken, opp.Chain, opp.RepayAmount)
		if flashErr != nil {
			lm.noFlashTokens.Store(opp.DebtToken, time.Now())
			return nil, fmt.Errorf("no flash loan source for %s: %w", opp.DebtToken.Hex()[:10], flashErr)
		}
		opp.FlashSource = flashSource.SourceID
		opp.FlashPool = flashSource.Pool
	}

	// 4. Build calldata
	protocolID := liqProtocolID(opp.Protocol)
	// Set contract-level minimum profit to 0.1% of repay amount
	// Real profit check is in Go, but contract enforces floor to prevent dust-profit execution
	minProfit := new(big.Int).Div(opp.RepayAmount, big.NewInt(1000)) // 0.1% of repay
	deadline := big.NewInt(time.Now().Add(30 * time.Second).Unix())

	// Determine if single-hop uses V3
	singleHopV3 := opp.SwapRoute != nil && !opp.SwapRoute.IsMultiHop &&
		len(opp.SwapRoute.Hops) == 1 && opp.SwapRoute.Hops[0].IsV3

	// For single-hop V3: signal via dexFeeBps > 1_000_000 convention
	dexFeeBps := new(big.Int).SetUint64(opp.DexFeeBps)
	if singleHopV3 {
		// V3 fee signal: 1_000_000 + actual V3 fee (e.g. 1_003_000 for 3000 = 0.3%)
		dexFeeBps = new(big.Int).SetUint64(1_000_000 + uint64(opp.SwapRoute.Hops[0].V3Fee))
	} else if opp.DexFeeBps > 10000 {
		return nil, fmt.Errorf("invalid dex fee %d bps > 10000", opp.DexFeeBps)
	}

	params := LiquidationParamsInput{
		Protocol:             protocolID,
		Borrower:             opp.Borrower,
		DebtToken:            opp.DebtToken,
		DebtMarket:           opp.DebtMarket,
		RepayAmount:          opp.RepayAmount,
		CollateralMarket:     opp.CollMarket,
		CollateralToken:      opp.CollToken,
		DexPool:              opp.DexPool,
		CollateralZeroForOne: opp.ZeroForOne,
		DexFeeBps:            dexFeeBps,
		MinProfit:            minProfit,
		Deadline:             deadline,
		FlashSource:          opp.FlashSource,
		FlashPool:            opp.FlashPool,
	}

	var calldata []byte
	var err error
	hasPyth := len(opp.PythUpdateData) > 0 && opp.Chain == "sonic"

	if opp.SwapRoute != nil && opp.SwapRoute.IsMultiHop {
		// Multi-hop: pack path, pools, fees, isV3 arrays
		swapPath := make([]common.Address, 0, len(opp.SwapRoute.Hops)+1)
		swapPools := make([]common.Address, 0, len(opp.SwapRoute.Hops))
		swapFeeBps := make([]*big.Int, 0, len(opp.SwapRoute.Hops))
		swapIsV3 := make([]bool, 0, len(opp.SwapRoute.Hops))

		for i, hop := range opp.SwapRoute.Hops {
			if i == 0 {
				swapPath = append(swapPath, hop.TokenIn)
			}
			swapPath = append(swapPath, hop.TokenOut)
			swapPools = append(swapPools, hop.Pool)
			swapFeeBps = append(swapFeeBps, new(big.Int).SetUint64(hop.FeeBps))
			swapIsV3 = append(swapIsV3, hop.IsV3)
		}

		if hasPyth {
			calldata, err = lm.liquidationBotABI.Pack("executeLiquidationMultiHopWithPyth",
				params, swapPath, swapPools, swapFeeBps, swapIsV3, opp.PythUpdateData)
		} else {
			calldata, err = lm.liquidationBotABI.Pack("executeLiquidationMultiHop",
				params, swapPath, swapPools, swapFeeBps, swapIsV3)
		}
		if err != nil {
			return nil, fmt.Errorf("pack executeLiquidationMultiHop: %w", err)
		}

		logger.Info("[LIQUIDATION] MULTI-HOP route",
			logger.String("id", opp.ID[:8]),
			logger.Int("hops", len(opp.SwapRoute.Hops)),
			logger.String("path_0", swapPath[0].Hex()[:10]),
			logger.String("path_last", swapPath[len(swapPath)-1].Hex()[:10]),
			logger.Bool("pyth_bundled", hasPyth),
		)
	} else {
		if hasPyth {
			calldata, err = lm.liquidationBotABI.Pack("executeLiquidationWithPyth", params, opp.PythUpdateData)
		} else {
			calldata, err = lm.liquidationBotABI.Pack("executeLiquidation", params)
		}
		if err != nil {
			return nil, fmt.Errorf("pack executeLiquidation: %w", err)
		}
	}

	// Pick correct unpack method name for simulation output
	abiMethodName := "executeLiquidation"
	if opp.SwapRoute != nil && opp.SwapRoute.IsMultiHop {
		if hasPyth {
			abiMethodName = "executeLiquidationMultiHopWithPyth"
		} else {
			abiMethodName = "executeLiquidationMultiHop"
		}
	} else if hasPyth {
		abiMethodName = "executeLiquidationWithPyth"
	}

	ethClient, err := client.GetClient()
	if err != nil {
		return nil, fmt.Errorf("get eth client: %w", err)
	}

	wallet := client.GetWallet()
	if wallet == nil {
		return nil, fmt.Errorf("no wallet configured for chain %s (dedicated client missing wallet)", opp.Chain)
	}
	fromAddr := wallet.Address()

	var simProfitUSD decimal.Decimal
	var gasLimit uint64

	// OPTIMISTIC PIPELINE: For high-profit opportunities (>$5, non-speculative),
	// run preflight health check IN PARALLEL with simulation instead of sequentially.
	// Saves 30-100ms on the critical path. If preflight rejects, simulation result
	// is discarded (wasted RPC but no gas spent). Gas risk on revert: $0.01-0.05.
	// Optimistic parallel path: net_profit >= $5 AND hf < 1.05
	// Includes speculative opportunities (hf < 1.05) — they are most competitive.
	// hf > 1.05 and hf == 999 are already filtered in evaluateAndQueue.
	optimistic := opp.NetProfitUSD.GreaterThanOrEqual(decimal.NewFromInt(5)) &&
		opp.HealthFactor.LessThanOrEqual(decimal.NewFromFloat(1.05))
	if optimistic {
		lm.optimisticSent.Add(1)
	}

	// OPT-SKIP-SIM: For pre-built HOT positions (HF < 1.05), skip eth_call sim entirely.
	// Saves 200-300ms. Preflight health check above already validated the position is liquidatable.
	if opp.SkipSim && len(opp.PrebuiltCalldata) > 0 {
		// Even skip-sim path does preflight (fast, 1 RPC) — but NOT for speculative.
		// Speculative positions have HF >= 1.0 / shortfall=0 by definition — preflight would always reject.
		// Let CallContractPending (simulation) decide — it sees mempool state with pending oracle updates.
		if !opp.Speculative {
			if stale, reason := lm.preflightHealthCheck(ctx, client, opp); stale {
				detectToPreflightMs := time.Since(opp.QueuedAt).Milliseconds()
				logger.Info("[LIQUIDATION] preflight rejected — borrower no longer liquidatable",
					logger.String("id", opp.ID[:8]),
					logger.String("borrower", opp.Borrower.Hex()[:10]),
					logger.String("chain", opp.Chain),
					logger.String("protocol", opp.Protocol.String()),
					logger.String("reason", reason),
					logger.String("hf", opp.HealthFactor.StringFixed(4)),
					logger.Int64("detect_to_preflight_ms", detectToPreflightMs),
					logger.Bool("speculative", opp.Speculative),
				)
				return nil, fmt.Errorf("preflight rejected (stale): %s", reason)
			}
		}
		preflightDone = time.Now()

		// Use prebuilt calldata directly — skip eth_call + EstimateGas
		calldata = opp.PrebuiltCalldata
		gasLimit = opp.PrebuiltGasLimit
		if gasLimit == 0 {
			gasLimit = 3_000_000
		}
		simProfitUSD = opp.NetProfitUSD // Trust evaluateAndQueue profit calculation
		simDone = time.Now()

		logger.Info("[LIQUIDATION] SKIP-SIM execution (HOT prebuilt)",
			logger.String("id", opp.ID[:8]),
			logger.String("borrower", opp.Borrower.Hex()[:10]),
			logger.String("chain", opp.Chain),
			logger.String("expected_profit", opp.NetProfitUSD.StringFixed(4)),
			logger.Uint64("gas_limit", gasLimit),
		)
	} else if optimistic {
		// OPTIMISTIC PATH: preflight + simulation in parallel
		// Run both concurrently. If preflight returns stale before simulation
		// completes, cancel simulation via context. Net savings: 30-100ms.

		simCtx, simCancel := context.WithTimeout(ctx, 5*time.Second)
		defer simCancel()

		callMsg := ethereum.CallMsg{
			From: fromAddr,
			To:   &contractAddr,
			Gas:  uint64(3_000_000),
			Data: calldata,
		}

		// Preflight result channels
		type preflightResult struct {
			stale  bool
			reason string
		}
		preflightCh := make(chan preflightResult, 1)

		// Simulation result channels
		type simResultData struct {
			output       []byte
			err          error
			estimatedGas uint64
			estErr       error
		}
		simCh := make(chan simResultData, 1)

		// Goroutine A: preflight health check
		go func() {
			stale, reason := lm.preflightHealthCheck(simCtx, client, opp)
			preflightCh <- preflightResult{stale: stale, reason: reason}
		}()

		// Goroutine B: simulation + EstimateGas (parallel internally)
		go func() {
			var sd simResultData
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				sd.output, sd.err = client.CallContractPending(simCtx, callMsg)
			}()
			go func() {
				defer wg.Done()
				sd.estimatedGas, sd.estErr = ethClient.EstimateGas(simCtx, callMsg)
			}()
			wg.Wait()
			simCh <- sd
		}()

		// Wait for BOTH results (order doesn't matter — both are needed)
		var pfResult preflightResult
		var sd simResultData
		received := 0
		for received < 2 {
			select {
			case pfResult = <-preflightCh:
				received++
				// If preflight rejects early, cancel simulation context
				if pfResult.stale {
					simCancel()
				}
			case sd = <-simCh:
				received++
			}
		}
		preflightDone = time.Now()

		// Check preflight result — but speculative positions skip this check.
		// Speculative positions have HF >= 1.0 / shortfall=0 by definition — preflight would always reject.
		// Let the simulation (CallContractPending) decide — it sees mempool state with pending oracle updates.
		if pfResult.stale && !opp.Speculative {
			detectToPreflightMs := time.Since(opp.QueuedAt).Milliseconds()
			logger.Info("[LIQUIDATION] preflight rejected — borrower no longer liquidatable",
				logger.String("id", opp.ID[:8]),
				logger.String("borrower", opp.Borrower.Hex()[:10]),
				logger.String("chain", opp.Chain),
				logger.String("protocol", opp.Protocol.String()),
				logger.String("reason", pfResult.reason),
				logger.String("hf", opp.HealthFactor.StringFixed(4)),
				logger.Int64("detect_to_preflight_ms", detectToPreflightMs),
				logger.Bool("optimistic", true),
			)
			lm.optimisticReverted.Add(1)
			return nil, fmt.Errorf("preflight rejected (stale): %s", pfResult.reason)
		}

		// Check simulation result
		if sd.err != nil {
			revertReason := sd.err.Error()
			if len(revertReason) > 200 {
				revertReason = revertReason[:200]
			}
			return nil, fmt.Errorf("eth_call simulation reverted: %s", revertReason)
		}

		if len(sd.output) == 0 {
			return nil, fmt.Errorf("eth_call returned empty result — cannot verify profit")
		}

		// Decode profit from simulation result
		simOutputs, decErr := lm.liquidationBotABI.Unpack(abiMethodName, sd.output)
		if decErr != nil {
			return nil, fmt.Errorf("unpack simulation result: %w", decErr)
		}
		if len(simOutputs) == 0 {
			return nil, fmt.Errorf("simulation returned 0 outputs — cannot verify profit")
		}
		simProfit, simOk := simOutputs[0].(*big.Int)
		if !simOk || simProfit == nil || simProfit.Sign() <= 0 {
			return nil, fmt.Errorf("simulation shows no profit: %v", simOutputs[0])
		}

		simProfitDec := decimal.NewFromBigInt(simProfit, -int32(opp.DebtDecimals))
		repayAmountDec := decimal.NewFromBigInt(opp.RepayAmount, -int32(opp.DebtDecimals))
		simProfitUSD = simProfitDec
		if repayAmountDec.IsPositive() && opp.RepayAmountUSD.IsPositive() {
			debtTokenPrice := opp.RepayAmountUSD.Div(repayAmountDec)
			simProfitUSD = simProfitDec.Mul(debtTokenPrice)
		}
		simDone = time.Now()

		// Dynamic gas limit
		if sd.estErr == nil && sd.estimatedGas > 0 {
			gasLimit = sd.estimatedGas * 130 / 100
			if gasLimit < 500_000 {
				gasLimit = 500_000
			}
			if gasLimit > 3_000_000 {
				gasLimit = 3_000_000
			}
		} else {
			if opp.SwapRoute != nil && opp.SwapRoute.IsMultiHop {
				gasLimit = 3_000_000
			} else {
				gasLimit = 2_000_000
			}
		}

		logger.Info("[LIQUIDATION] Simulation PASSED (optimistic parallel)",
			logger.String("id", opp.ID[:8]),
			logger.String("sim_profit_usd", simProfitUSD.StringFixed(4)),
			logger.String("sim_profit_token", simProfitDec.StringFixed(6)),
			logger.Int64("sim_ms", simDone.Sub(preflightDone).Milliseconds()),
			logger.Uint64("gas_limit", gasLimit),
			logger.Uint64("estimated_gas", sd.estimatedGas),
		)
		lm.optimisticSuccess.Add(1)
	} else {
		// SEQUENTIAL PATH: preflight first, then simulation
		// For speculative opportunities, skip preflight — let simulation (CallContractPending) decide.
		// Speculative positions have HF >= 1.0 / shortfall=0 by definition — preflight would always reject.
		if !opp.Speculative {
			if stale, reason := lm.preflightHealthCheck(ctx, client, opp); stale {
				detectToPreflightMs := time.Since(opp.QueuedAt).Milliseconds()
				logger.Info("[LIQUIDATION] preflight rejected — borrower no longer liquidatable",
					logger.String("id", opp.ID[:8]),
					logger.String("borrower", opp.Borrower.Hex()[:10]),
					logger.String("chain", opp.Chain),
					logger.String("protocol", opp.Protocol.String()),
					logger.String("reason", reason),
					logger.String("hf", opp.HealthFactor.StringFixed(4)),
					logger.Int64("detect_to_preflight_ms", detectToPreflightMs),
					logger.Bool("speculative", opp.Speculative),
				)
				return nil, fmt.Errorf("preflight rejected (stale): %s", reason)
			}
		}
		preflightDone = time.Now()

		// 5. Parallel eth_call simulation + EstimateGas (dynamic gas, 0ms extra latency)
		// simulate before every TX
		simGas := uint64(3_000_000) // 3M gas cap for simulation

		// eth_call timeout — prevent RPC hangs from blocking the pipeline
		simCtx, simCancel := context.WithTimeout(ctx, 5*time.Second)
		defer simCancel()

		callMsg := ethereum.CallMsg{
			From: fromAddr,
			To:   &contractAddr,
			Gas:  simGas,
			Data: calldata,
		}

		// Run CallContractPending + EstimateGas in parallel (0ms extra latency)
		var simResult []byte
		var simErr error
		var estimatedGas uint64
		var estErr error

		var simWg sync.WaitGroup
		simWg.Add(2)
		go func() {
			defer simWg.Done()
			// pending state sees uncommitted TX in mempool for fresh state
			simResult, simErr = client.CallContractPending(simCtx, callMsg)
		}()
		go func() {
			defer simWg.Done()
			estimatedGas, estErr = ethClient.EstimateGas(simCtx, callMsg)
		}()
		simWg.Wait()

		if simErr != nil {
			// 13b: Try to parse ABI revert reason for better diagnostics
			revertReason := simErr.Error()
			if len(revertReason) > 200 {
				revertReason = revertReason[:200]
			}
			return nil, fmt.Errorf("eth_call simulation reverted: %s", revertReason)
		}

		if len(simResult) == 0 {
			return nil, fmt.Errorf("eth_call returned empty result — cannot verify profit")
		}

		// Decode profit from simulation result
		simOutputs, decErr := lm.liquidationBotABI.Unpack(abiMethodName, simResult)
		if decErr != nil {
			return nil, fmt.Errorf("unpack simulation result: %w", decErr)
		}

		if len(simOutputs) == 0 {
			return nil, fmt.Errorf("simulation returned 0 outputs — cannot verify profit")
		}

		simProfit, simOk := simOutputs[0].(*big.Int)
		if !simOk || simProfit == nil || simProfit.Sign() <= 0 {
			return nil, fmt.Errorf("simulation shows no profit: %v", simOutputs[0])
		}

		// Convert profit from debt token units to USD
		simProfitDec := decimal.NewFromBigInt(simProfit, -int32(opp.DebtDecimals))
		repayAmountDec := decimal.NewFromBigInt(opp.RepayAmount, -int32(opp.DebtDecimals))
		simProfitUSD = simProfitDec // fallback: assume 1:1 (stablecoin)
		if repayAmountDec.IsPositive() && opp.RepayAmountUSD.IsPositive() {
			debtTokenPrice := opp.RepayAmountUSD.Div(repayAmountDec)
			simProfitUSD = simProfitDec.Mul(debtTokenPrice)
		}
		simDone = time.Now()

		// Dynamic gas limit — use EstimateGas result + 30% safety margin
		if estErr == nil && estimatedGas > 0 {
			gasLimit = estimatedGas * 130 / 100
			if gasLimit < 500_000 {
				gasLimit = 500_000 // floor
			}
			if gasLimit > 3_000_000 {
				gasLimit = 3_000_000 // cap
			}
		} else {
			// Fallback to fixed limits if EstimateGas failed
			if opp.SwapRoute != nil && opp.SwapRoute.IsMultiHop {
				gasLimit = 3_000_000
			} else {
				gasLimit = 2_000_000
			}
		}

		logger.Info("[LIQUIDATION] Simulation PASSED",
			logger.String("id", opp.ID[:8]),
			logger.String("sim_profit_usd", simProfitUSD.StringFixed(4)),
			logger.String("sim_profit_token", simProfitDec.StringFixed(6)),
			logger.Int64("sim_ms", simDone.Sub(preflightDone).Milliseconds()),
			logger.Uint64("gas_limit", gasLimit),
			logger.Uint64("estimated_gas", estimatedGas),
		)
	}

	// 6. Gas limit is now dynamic (set above)

	// 7. Get gas price from cache (refreshed every block via refreshGasPriceLoop)
	gasPrice, gasTipCap, gasCached := lm.gasCache.get(opp.Chain)
	if !gasCached {
		// Fallback to RPC (first call before cache is warm)
		gasPrice, err = ethClient.SuggestGasPrice(ctx)
		if err != nil {
			return nil, fmt.Errorf("suggest gas price: %w", err)
		}
	}

	// Gas price cap: use pre-computed decimal values (no float64 in hot paths)
	maxGweiDec := lm.liqCfg.BSCMaxGasGweiDec
	if opp.Chain == "avalanche" {
		maxGweiDec = lm.liqCfg.AvalancheMaxGasGweiDec
	} else if opp.Chain == "sonic" {
		maxGweiDec = lm.liqCfg.SonicMaxGasGweiDec
	}
	maxGasWei := maxGweiDec.Mul(decimal.NewFromInt(1_000_000_000)).BigInt()
	if maxGweiDec.IsPositive() && gasPrice.Cmp(maxGasWei) > 0 {
		return nil, fmt.Errorf("gas price %s > max %s gwei", gasPrice, maxGweiDec)
	}

	// 8. Adaptive gas bidding — boost gas price based on expected profit tier.
	// Higher profit → more aggressive gas → higher priority in block.
	// ALL tiers get a boost — even micro-profit liquidations need priority to win the race.
	// Tiers: $0.10-0.50 → +10%, $0.50-2 → +15%, $2-10 → +25%, $10-50 → +50%, $50+ → +80%
	// Max fraction of profit allowed for gas: 20%/30%/40%/50%/60% respectively.
	var gasBoostPct int64 = 10
	var maxProfitFractionPct int64 = 20 // default: micro-profit tier
	if simProfitUSD.GreaterThanOrEqual(decimal.NewFromInt(50)) {
		gasBoostPct = 80
		maxProfitFractionPct = 60
	} else if simProfitUSD.GreaterThanOrEqual(decimal.NewFromInt(10)) {
		gasBoostPct = 50
		maxProfitFractionPct = 50
	} else if simProfitUSD.GreaterThanOrEqual(decimal.NewFromInt(2)) {
		gasBoostPct = 25
		maxProfitFractionPct = 40
	} else if simProfitUSD.GreaterThanOrEqual(decimal.NewFromFloat(0.5)) {
		gasBoostPct = 15
		maxProfitFractionPct = 30
	}

	// Apply boost to gas price (Legacy) and tip (EIP-1559)
	boostedGasPrice := new(big.Int).Set(gasPrice)
	if gasBoostPct > 0 {
		boostedGasPrice = new(big.Int).Mul(gasPrice, big.NewInt(100+gasBoostPct))
		boostedGasPrice.Div(boostedGasPrice, big.NewInt(100))
	}
	// Cap boosted gas at config max
	if maxGweiDec.IsPositive() && boostedGasPrice.Cmp(maxGasWei) > 0 {
		boostedGasPrice = new(big.Int).Set(maxGasWei)
	}

	// Calculate gas cost in USD with boosted price
	gasCostWei := new(big.Int).Mul(big.NewInt(int64(gasLimit)), boostedGasPrice)
	gasCostUSD, err := lm.weiToUSD(gasCostWei, opp.Chain)
	if err != nil {
		return nil, fmt.Errorf("gas cost conversion: %w", err)
	}

	// Cap gas cost at maxProfitFraction of simProfit
	maxGasBudget := simProfitUSD.Mul(decimal.NewFromInt(maxProfitFractionPct)).Div(decimal.NewFromInt(100))
	if gasCostUSD.GreaterThan(maxGasBudget) {
		// Scale back boostedGasPrice so gas cost = maxGasBudget
		ratio := maxGasBudget.Div(gasCostUSD)
		scaledGas := ratio.Mul(decimal.NewFromBigInt(boostedGasPrice, 0)).BigInt()
		if scaledGas.Sign() > 0 {
			boostedGasPrice = scaledGas
		}
		// Recalculate gas cost
		gasCostWei = new(big.Int).Mul(big.NewInt(int64(gasLimit)), boostedGasPrice)
		var gasCostErr error
		gasCostUSD, gasCostErr = lm.weiToUSD(gasCostWei, opp.Chain)
		if gasCostErr != nil {
			logger.Warn("[LIQUIDATION] weiToUSD failed for boosted gas, using previous estimate",
				logger.String("chain", opp.Chain),
				logger.Err(gasCostErr))
		}
	}

	// Final safety: net profit after gas must exceed chain's minProfit
	minProfitDec := lm.liqCfg.BSCMinProfitDec
	if opp.Chain == "avalanche" {
		minProfitDec = lm.liqCfg.AvalancheMinProfitDec
	} else if opp.Chain == "sonic" {
		minProfitDec = lm.liqCfg.SonicMinProfitDec
	}
	netAfterGas := simProfitUSD.Sub(gasCostUSD)
	if simProfitUSD.IsZero() {
		return nil, fmt.Errorf("sim profit is zero — cannot proceed")
	}
	if netAfterGas.LessThan(minProfitDec) {
		return nil, fmt.Errorf("net profit $%s (sim $%s - gas $%s, boost +%d%%) < min $%s",
			netAfterGas.StringFixed(2), simProfitUSD.StringFixed(2),
			gasCostUSD.StringFixed(2), gasBoostPct, minProfitDec.StringFixed(2))
	}

	logger.Info("[LIQUIDATION] Gas bidding",
		logger.String("chain", opp.Chain),
		logger.String("sim_profit", simProfitUSD.StringFixed(2)),
		logger.String("gas_cost", gasCostUSD.StringFixed(2)),
		logger.String("net_profit", netAfterGas.StringFixed(2)),
		logger.Int64("boost_pct", gasBoostPct),
		logger.Int64("max_fraction_pct", maxProfitFractionPct),
	)

	// 9. Build and sign TX — use shared NonceManager to avoid collision with arb module
	nonce, err := lm.executor.getNonce(ctx, opp.Chain, client, fromAddr)
	if err != nil {
		return nil, fmt.Errorf("get nonce: %w", err)
	}

	// G4: EIP-1559 (DynamicFeeTx) for ALL chains including BSC (BEP-336 support).
	// Better gas estimation, less overpayment, priority fee control.
	var tx *types.Transaction
	if gasTipCap == nil {
		var tipErr error
		gasTipCap, tipErr = ethClient.SuggestGasTipCap(ctx)
		if tipErr != nil {
			gasTipCap = big.NewInt(1_000_000_000) // fallback 1 gwei tip
		}
	}
	// Boost tip by same percentage as gas price
	if gasBoostPct > 0 {
		gasTipCap = new(big.Int).Mul(gasTipCap, big.NewInt(100+gasBoostPct))
		gasTipCap.Div(gasTipCap, big.NewInt(100))
	}
	// EIP-1559 invariant — GasFeeCap MUST be >= GasTipCap.
	// If boosted tip exceeds fee cap (e.g. high-profit tier boost), clamp tip or raise cap.
	gasFeeCap := boostedGasPrice
	if gasTipCap.Cmp(gasFeeCap) > 0 {
		gasFeeCap = new(big.Int).Set(gasTipCap)
	}
	// Pyth bundled TX needs msg.value for updatePriceFeeds fee (typically 1 wei per feed)
	txValue := big.NewInt(0)
	if hasPyth {
		txValue = big.NewInt(int64(len(opp.PythUpdateData))) // 1 wei per feed (conservative)
	}

	tx = types.NewTx(&types.DynamicFeeTx{
		ChainID:   client.GetChainID(),
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        &contractAddr,
		Value:     txValue,
		Data:      calldata,
	})

	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		return nil, fmt.Errorf("sign TX: %w", err)
	}
	buildSignDone = time.Now()

	// 10. Send TX via dual-submit (private relay + direct)
	err = lm.sendLiquidationTx(ctx, opp.Chain, signedTx)
	if err != nil {
		// B3: Nonce recovery — detect nonce-related errors and resync
		errMsg := err.Error()
		if strings.Contains(errMsg, "nonce too low") || strings.Contains(errMsg, "nonce too high") ||
			strings.Contains(errMsg, "already known") {
			lm.executor.resetNonce(opp.Chain, fromAddr)
			logger.Warn("[LIQUIDATION] Nonce error — resync triggered",
				logger.String("id", opp.ID[:8]),
				logger.String("chain", opp.Chain),
				logger.Err(err),
			)
		}
		return nil, fmt.Errorf("send TX: %w", err)
	}

	sendDone = time.Now()
	result.TxHash = signedTx.Hash()

	// Build pipeline latency breakdown
	lat := &PipelineLatency{
		Chain:    opp.Chain,
		Protocol: opp.Protocol.String(),
	}
	// Scan stage: scanStart → evalStart (includes ScanBorrowerHealth RPC)
	if !opp.ScanStartedAt.IsZero() {
		lat.ScanMs = opp.EvalStartedAt.Sub(opp.ScanStartedAt).Milliseconds()
	}
	// Eval stage: evalStart → flashRouteStart (includes FindLiquidationOpportunity RPC)
	if !opp.EvalStartedAt.IsZero() && !opp.FlashRouteAt.IsZero() {
		lat.EvalMs = opp.FlashRouteAt.Sub(opp.EvalStartedAt).Milliseconds()
	}
	// Flash+Route stage: flashRouteStart → queuedAt (parallel discovery)
	if !opp.FlashRouteAt.IsZero() && !opp.QueuedAt.IsZero() {
		lat.FlashRouteMs = opp.QueuedAt.Sub(opp.FlashRouteAt).Milliseconds()
	}
	// Queue stage: queuedAt → execPickedAt (time in channel)
	if !opp.QueuedAt.IsZero() && !opp.ExecPickedAt.IsZero() {
		lat.QueueMs = opp.ExecPickedAt.Sub(opp.QueuedAt).Milliseconds()
	}
	// Preflight stage: execStart → preflightDone
	lat.PreflightMs = preflightDone.Sub(start).Milliseconds()
	// Simulation stage: preflightDone → simDone
	lat.SimMs = simDone.Sub(preflightDone).Milliseconds()
	// Build+Sign stage: simDone → buildSignDone
	lat.BuildSignMs = buildSignDone.Sub(simDone).Milliseconds()
	// Send stage: buildSignDone → sendDone
	lat.SendMs = sendDone.Sub(buildSignDone).Milliseconds()
	// Total E2E: scanStart (or evalStart) → sendDone
	if !opp.ScanStartedAt.IsZero() {
		lat.TotalMs = sendDone.Sub(opp.ScanStartedAt).Milliseconds()
	} else if !opp.EvalStartedAt.IsZero() {
		lat.TotalMs = sendDone.Sub(opp.EvalStartedAt).Milliseconds()
	} else {
		lat.TotalMs = sendDone.Sub(start).Milliseconds()
	}
	result.Latency = lat

	logger.Info("[LIQUIDATION] TX SENT",
		logger.String("id", opp.ID[:8]),
		logger.String("chain", opp.Chain),
		logger.String("protocol", opp.Protocol.String()),
		logger.String("borrower", opp.Borrower.Hex()[:10]),
		logger.String("tx_hash", signedTx.Hash().Hex()),
		logger.String("repay_usd", opp.RepayAmountUSD.StringFixed(2)),
		logger.String("expected_profit", opp.NetProfitUSD.StringFixed(2)),
		logger.Uint64("gas_limit", gasLimit),
	)

	// Log full pipeline latency breakdown
	logger.Info("[LIQUIDATION] PIPELINE LATENCY",
		logger.String("id", opp.ID[:8]),
		logger.String("chain", opp.Chain),
		logger.Int64("scan_ms", lat.ScanMs),
		logger.Int64("eval_ms", lat.EvalMs),
		logger.Int64("flash_route_ms", lat.FlashRouteMs),
		logger.Int64("queue_ms", lat.QueueMs),
		logger.Int64("preflight_ms", lat.PreflightMs),
		logger.Int64("sim_ms", lat.SimMs),
		logger.Int64("build_sign_ms", lat.BuildSignMs),
		logger.Int64("send_ms", lat.SendMs),
		logger.Int64("total_ms", lat.TotalMs),
	)

	// 11. Wait for receipt with R1: speed-up TX after 5s if not confirmed
	var receipt *types.Receipt
	{
		deadline := time.Now().Add(60 * time.Second)
		pollTicker := time.NewTicker(300 * time.Millisecond)
		defer pollTicker.Stop()
		speedUpTimer := time.NewTimer(5 * time.Second)
		defer speedUpTimer.Stop()
		speedUpSent := false
		var speedUpHash common.Hash
		var speedUpHashMu sync.Mutex

		for receipt == nil {
			select {
			case <-ctx.Done():
				receiptDone := time.Now()
				if lat != nil {
					lat.ReceiptMs = receiptDone.Sub(sendDone).Milliseconds()
					lat.Success = false
					lm.latencyAgg.Add(*lat)
					lm.broadcastWS("liquidation_latency", lat)
				}
				result.Error = "context cancelled waiting for receipt"
				return result, ctx.Err()

			case <-speedUpTimer.C:
				// R1: Speed-up — same nonce, +30% gas price
				if !speedUpSent {
					speedUpSent = true
					go func() {
						defer func() {
							if r := recover(); r != nil {
								logger.Error("[LIQUIDATION] Panic in speed-up goroutine",
									logger.String("id", opp.ID[:8]),
									logger.String("panic", fmt.Sprintf("%v", r)))
							}
						}()
						newFeeCap := new(big.Int).Mul(boostedGasPrice, big.NewInt(130))
						newFeeCap.Div(newFeeCap, big.NewInt(100))
						newTipCap := new(big.Int).Set(gasTipCap)
						if newTipCap != nil {
							newTipCap = new(big.Int).Mul(newTipCap, big.NewInt(130))
							newTipCap.Div(newTipCap, big.NewInt(100))
						}
						speedTx := types.NewTx(&types.DynamicFeeTx{
							ChainID:   client.GetChainID(),
							Nonce:     nonce,
							GasTipCap: newTipCap,
							GasFeeCap: newFeeCap,
							Gas:       gasLimit,
							To:        &contractAddr,
							Data:      calldata,
						})
						speedSigned, sErr := wallet.SignTransaction(speedTx)
						if sErr != nil {
							logger.Warn("[LIQUIDATION] Speed-up sign failed", logger.Err(sErr))
							return
						}
						if sErr := lm.sendLiquidationTx(ctx, opp.Chain, speedSigned); sErr != nil {
							logger.Warn("[LIQUIDATION] Speed-up send failed", logger.Err(sErr))
							return
						}
						speedUpHashMu.Lock()
						speedUpHash = speedSigned.Hash()
						speedUpHashMu.Unlock()
						logger.Info("[LIQUIDATION] Speed-up TX sent",
							logger.String("id", opp.ID[:8]),
							logger.String("old_hash", signedTx.Hash().Hex()[:14]),
							logger.String("new_hash", speedSigned.Hash().Hex()[:14]),
						)
					}()
				}

			case <-pollTicker.C:
				if time.Now().After(deadline) {
					receiptDone := time.Now()
					if lat != nil {
						lat.ReceiptMs = receiptDone.Sub(sendDone).Milliseconds()
						lat.Success = false
						lm.latencyAgg.Add(*lat)
						lm.broadcastWS("liquidation_latency", lat)
					}
					result.Error = "receipt timeout after 60s"
					return result, fmt.Errorf("receipt timeout after 60s")
				}
				// Check original TX hash
				r, rErr := ethClient.TransactionReceipt(ctx, signedTx.Hash())
				if rErr == nil {
					receipt = r
				} else {
					// Also check speed-up TX hash if sent
					speedUpHashMu.Lock()
					suHash := speedUpHash
					speedUpHashMu.Unlock()
					if suHash != (common.Hash{}) {
						r2, r2Err := ethClient.TransactionReceipt(ctx, suHash)
						if r2Err == nil {
							receipt = r2
						}
					}
				}
			}
		}
	}
	receiptDone := time.Now()

	result.BlockNumber = receipt.BlockNumber.Uint64()
	result.GasUsed = receipt.GasUsed
	result.GasPrice = receipt.EffectiveGasPrice

	if receipt.Status == 0 {
		result.Success = false
		result.Error = "TX reverted"
		if lat != nil {
			lat.ReceiptMs = receiptDone.Sub(sendDone).Milliseconds()
			lat.Success = false
			lm.latencyAgg.Add(*lat)
			lm.broadcastWS("liquidation_latency", lat)
		}
		logger.Error("[LIQUIDATION] TX REVERTED",
			logger.String("id", opp.ID[:8]),
			logger.String("tx_hash", signedTx.Hash().Hex()),
			logger.Uint64("gas_used", receipt.GasUsed),
		)
		return result, fmt.Errorf("liquidation TX reverted")
	}

	// Success — calculate actual profit
	actualGasCostUSD, gasPriceErr := lm.weiToUSD(
		new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), receipt.EffectiveGasPrice),
		opp.Chain,
	)

	result.Success = true
	if gasPriceErr == nil {
		// ProfitActual = simulated on-chain profit (fresh) minus real gas cost
		result.ProfitActual = simProfitUSD.Sub(actualGasCostUSD)
	} else {
		// TX succeeded but can't calculate exact gas cost — subtract estimated gas
		result.ProfitActual = simProfitUSD.Sub(opp.GasCostUSD)
	}

	// Finalize pipeline latency with receipt
	if lat != nil {
		lat.ReceiptMs = receiptDone.Sub(sendDone).Milliseconds()
		lat.Success = true
		lm.latencyAgg.Add(*lat)
		lm.broadcastWS("liquidation_latency", lat)
	}

	logger.Info("[LIQUIDATION] SUCCESS",
		logger.String("id", opp.ID[:8]),
		logger.String("chain", opp.Chain),
		logger.String("protocol", opp.Protocol.String()),
		logger.String("tx_hash", signedTx.Hash().Hex()),
		logger.String("borrower", opp.Borrower.Hex()[:10]),
		logger.String("repay_usd", opp.RepayAmountUSD.StringFixed(2)),
		logger.String("profit_actual", result.ProfitActual.StringFixed(2)),
		logger.Uint64("gas_used", receipt.GasUsed),
		logger.String("gas_cost_usd", actualGasCostUSD.StringFixed(4)),
		logger.Uint64("block", receipt.BlockNumber.Uint64()),
	)

	return result, nil
}

// DEX Pool Discovery

// findDEXPool finds a V2 pool for selling collateral → debt token.
func (lm *LiquidationMonitor) findDEXPool(
	ctx context.Context,
	client *evm.EVMClient,
	chain string,
	collToken, debtToken common.Address,
) (poolAddr common.Address, zeroForOne bool, feeBps uint64, err error) {
	// Try factories in order of liquidity
	var factories []struct {
		addr    common.Address
		fee     uint64
		solidly bool
	}

	if chain == "bsc" {
		factories = []struct {
			addr    common.Address
			fee     uint64
			solidly bool
		}{
			{liqBSCPCSV2Factory, 25, false},   // PancakeSwap V2: 0.25%
			{liqBSCBiSwapFactory, 2, false},   // BiSwap: 0.02% (per-pair, most pairs swapFee=2 on-chain)
			{liqBSCApeSwapFactory, 20, false}, // ApeSwap: 0.20%
			{liqBSCSushiFactory, 30, false},   // SushiSwap: 0.30%
		}
	} else if chain == "sonic" {
		factories = []struct {
			addr    common.Address
			fee     uint64
			solidly bool
		}{
			{liqSonicSpookyV2Factory, 20, false}, // SpookySwap V2: 0.20%
			{liqSonicShadowV2Factory, 20, true},  // Shadow Solidly: 0.20%
			{liqSonicEqualizerFactory, 30, true}, // Equalizer Solidly: 0.30% volatile
			{liqSonicSushiV2Factory, 30, false},  // SushiSwap V2: 0.30%
		}
	} else {
		factories = []struct {
			addr    common.Address
			fee     uint64
			solidly bool
		}{
			{liqAvaxTraderJoeV2Factory, 30, false}, // TraderJoe: 0.30%
			{liqAvaxPangolinFactory, 30, false},    // Pangolin: 0.30%
			{liqAvaxSushiFactory, 30, false},       // SushiSwap: 0.30%
		}
	}

	// Canonical token order
	token0, token1 := collToken, debtToken
	zeroForOne = true
	if common.BytesToHash(collToken.Bytes()).Big().Cmp(common.BytesToHash(debtToken.Bytes()).Big()) > 0 {
		token0, token1 = debtToken, collToken
		zeroForOne = false
	}

	for _, factory := range factories {
		// For Solidly factories, try BOTH volatile and stable pairs.
		// Stable pairs (e.g. USDC/USDT) often have deeper liquidity than volatile.
		stableVariants := []bool{false}
		if factory.solidly {
			stableVariants = []bool{false, true} // volatile first, then stable
		}

		for _, isStable := range stableVariants {
			var callData []byte
			if factory.solidly {
				// Solidly: getPair(address,address,bool) — 3 params
				callData = make([]byte, 4+32+32+32)
				copy(callData, liqSelectorGetPairSolidly)
				copy(callData[4:], common.LeftPadBytes(token0.Bytes(), 32))
				copy(callData[36:], common.LeftPadBytes(token1.Bytes(), 32))
				if isStable {
					// stable=true — set last byte to 1
					callData[4+32+32+31] = 1
				}
			} else {
				// UniV2: getPair(address,address) — 2 params
				callData = make([]byte, 4+32+32)
				copy(callData, liqSelectorGetPair)
				copy(callData[4:], common.LeftPadBytes(token0.Bytes(), 32))
				copy(callData[36:], common.LeftPadBytes(token1.Bytes(), 32))
			}

			result, err := client.CallContract(ctx, ethereum.CallMsg{
				To:   &factory.addr,
				Data: callData,
			})
			if err != nil {
				continue
			}

			if len(result) < 32 {
				continue
			}

			pairAddr := common.BytesToAddress(result[12:32])
			if pairAddr == (common.Address{}) {
				continue // Pair doesn't exist
			}

			// Verify pool has liquidity
			reservesData := make([]byte, 4)
			copy(reservesData, liqSelectorGetReserves)

			resResult, err := client.CallContract(ctx, ethereum.CallMsg{
				To:   &pairAddr,
				Data: reservesData,
			})
			if err != nil || len(resResult) < 64 {
				continue
			}

			r0 := new(big.Int).SetBytes(resResult[0:32])
			r1 := new(big.Int).SetBytes(resResult[32:64])

			if r0.Sign() > 0 && r1.Sign() > 0 {
				return pairAddr, zeroForOne, factory.fee, nil
			}
		}
	}

	return common.Address{}, false, 0, fmt.Errorf("no liquid DEX pool for %s → %s on %s",
		collToken.Hex()[:10], debtToken.Hex()[:10], chain)
}

// Flash Loan Source Discovery (Batched Multicall3)

// findFlashLoanSource finds the best available flash loan source for a given token.
// Priority on BSC: PCS V3 (0 bps) → Aave V3 (5 bps) → DEX flash swap (25-30 bps).
// Priority on Avalanche: Aave V3 (5 bps) → Aave V2 (9 bps) → DEX flash swap (25-30 bps).
//
// Uses Multicall3 to batch ALL discovery RPC calls into 1-2 calls instead of 3-8 sequential.
func (lm *LiquidationMonitor) findFlashLoanSource(
	ctx context.Context,
	token common.Address,
	chain string,
	amount *big.Int,
) (*FlashLoanSource, error) {
	// Fast path: Aave V3 cache check (0 RPC)
	if source := lm.tryAaveV3Flash(token, chain); source != nil {
		return source, nil
	}

	client, ok := lm.getChainClient(chain)
	if !ok {
		return nil, fmt.Errorf("no EVM client for chain %s", chain)
	}

	// Build Multicall3 batch: PCS V3 getPool + Aave V2 getReserveData + DEX getPair
	type callMeta struct {
		sourceID uint8
		feeBps   uint64
		base     common.Address // base token in pair (for DEX)
		factory  common.Address // factory address (for DEX)
	}

	var calls []evm.Multicall3Call
	var metas []callMeta

	getPoolSelector := []byte{0x16, 0x98, 0xee, 0x82} // factory.getPool(tokenA, tokenB, fee)

	// PCS V3: getPool × 3 fee tiers (BSC only)
	if chain == "bsc" {
		feeTiers := []uint64{500, 2500, 10000}
		base := liqWBNB
		if token == base {
			base = liqUSDTBSC
		}
		for _, fee := range feeTiers {
			callData := make([]byte, 4+32+32+32)
			copy(callData, getPoolSelector)
			copy(callData[4:], common.LeftPadBytes(token.Bytes(), 32))
			copy(callData[36:], common.LeftPadBytes(base.Bytes(), 32))
			new(big.Int).SetUint64(fee).FillBytes(callData[68:100])

			calls = append(calls, evm.Multicall3Call{
				Target:       liqBSCPCSV3Factory,
				AllowFailure: true,
				CallData:     callData,
			})
			metas = append(metas, callMeta{sourceID: LiqFlashPCSV3, feeBps: 0})
		}
	}

	// Sonic: BEETS Vault balanceOf (0% flash fee) + SpookySwap V3 getPool (0% flash fee)
	if chain == "sonic" {
		// BEETS Vault: call token.balanceOf(vault) — check if vault holds enough for flash loan
		balCallData := make([]byte, 4+32)
		copy(balCallData, liqSelectorBalanceOf)
		copy(balCallData[4:], common.LeftPadBytes(liqSonicBEETSVault.Bytes(), 32))

		calls = append(calls, evm.Multicall3Call{
			Target:       token, // call balanceOf ON the token contract, passing vault as arg
			AllowFailure: true,
			CallData:     balCallData,
		})
		metas = append(metas, callMeta{sourceID: LiqFlashBalancer, feeBps: 0})

		// SpookySwap V3: getPool × 3 fee tiers
		sonicFeeTiers := []uint64{500, 3000, 10000}
		sonicBase := liqWS
		if token == sonicBase {
			sonicBase = liqUSDCSonic
		}
		for _, fee := range sonicFeeTiers {
			callData := make([]byte, 4+32+32+32)
			copy(callData, getPoolSelector)
			copy(callData[4:], common.LeftPadBytes(token.Bytes(), 32))
			copy(callData[36:], common.LeftPadBytes(sonicBase.Bytes(), 32))
			new(big.Int).SetUint64(fee).FillBytes(callData[68:100])

			calls = append(calls, evm.Multicall3Call{
				Target:       liqSonicSpookyV3Factory,
				AllowFailure: true,
				CallData:     callData,
			})
			metas = append(metas, callMeta{sourceID: LiqFlashPCSV3, feeBps: 0})
		}
	}

	// Aave V2: getReserveData (Avalanche only)
	if chain == "avalanche" {
		callData := make([]byte, 4+32)
		copy(callData, liqSelectorGetReserveData)
		copy(callData[4:], common.LeftPadBytes(token.Bytes(), 32))

		calls = append(calls, evm.Multicall3Call{
			Target:       liqAaveV2PoolAvax,
			AllowFailure: true,
			CallData:     callData,
		})
		metas = append(metas, callMeta{sourceID: LiqFlashAAVEV2, feeBps: 9})
	}

	// DEX V2: getPair for each factory
	type dexPair struct {
		base    common.Address
		factory common.Address
		feeBps  uint64
	}
	var dexPairs []dexPair
	if chain == "bsc" {
		dexPairs = []dexPair{
			{liqWBNB, liqBSCPCSV2Factory, 25},
			{liqWBNB, liqBSCBiSwapFactory, 2}, // BiSwap: 0.02% (on-chain default)
		}
	} else if chain == "sonic" {
		dexPairs = []dexPair{
			{liqWS, liqSonicSpookyV2Factory, 20}, // SpookySwap V2: 0.20%
			{liqWS, liqSonicShadowV2Factory, 20}, // Shadow Solidly: 0.20%
		}
	} else {
		dexPairs = []dexPair{
			{liqWAVAX, liqAvaxTraderJoeV2Factory, 30},
			{liqWAVAX, liqAvaxPangolinFactory, 30},
		}
	}

	for _, dp := range dexPairs {
		if token == dp.base {
			continue
		}
		// Canonical order
		token0, token1 := token, dp.base
		if common.BytesToHash(token.Bytes()).Big().Cmp(common.BytesToHash(dp.base.Bytes()).Big()) > 0 {
			token0, token1 = dp.base, token
		}
		callData := make([]byte, 4+32+32)
		copy(callData, liqSelectorGetPair)
		copy(callData[4:], common.LeftPadBytes(token0.Bytes(), 32))
		copy(callData[36:], common.LeftPadBytes(token1.Bytes(), 32))

		calls = append(calls, evm.Multicall3Call{
			Target:       dp.factory,
			AllowFailure: true,
			CallData:     callData,
		})
		metas = append(metas, callMeta{
			sourceID: LiqFlashDEXV2,
			feeBps:   dp.feeBps,
			base:     dp.base,
			factory:  dp.factory,
		})
	}

	if len(calls) == 0 {
		return nil, fmt.Errorf("no flash loan source for token %s on %s", token.Hex()[:10], chain)
	}

	// Execute Multicall3 #1: discovery
	results, err := evm.Multicall3Aggregate(ctx, client, calls, 200)
	if err != nil {
		return nil, fmt.Errorf("flash discovery multicall: %w", err)
	}

	// Parse results by priority

	// 0. BEETS Vault (Sonic only, 0% fee — best for Sonic)
	for i, m := range metas {
		if m.sourceID != LiqFlashBalancer {
			continue
		}
		if i >= len(results) || !results[i].Success || len(results[i].ReturnData) < 32 {
			continue
		}
		balance := new(big.Int).SetBytes(results[i].ReturnData[0:32])
		if balance.Cmp(amount) >= 0 {
			return &FlashLoanSource{
				SourceID: LiqFlashBalancer,
				Pool:     liqSonicBEETSVault,
				Fee:      decimal.Zero,
			}, nil
		}
	}

	// 1. PCS V3 / SpookySwap V3 pools (0% fee — best for BSC/Sonic)
	for i, m := range metas {
		if m.sourceID != LiqFlashPCSV3 {
			continue
		}
		if i >= len(results) || !results[i].Success || len(results[i].ReturnData) < 32 {
			continue
		}
		poolAddr := common.BytesToAddress(results[i].ReturnData[12:32])
		if poolAddr == (common.Address{}) {
			continue
		}
		return &FlashLoanSource{
			SourceID: LiqFlashPCSV3,
			Pool:     poolAddr,
			Fee:      decimal.Zero,
		}, nil
	}

	// 2. Aave V2 (Avalanche, 9 bps)
	for i, m := range metas {
		if m.sourceID != LiqFlashAAVEV2 {
			continue
		}
		if i >= len(results) || !results[i].Success || len(results[i].ReturnData) < 32 {
			continue
		}
		configWord := new(big.Int).SetBytes(results[i].ReturnData[0:32])
		if configWord.Sign() == 0 {
			continue
		}
		aaveV2Fee, _ := decimal.NewFromString("0.0009")
		return &FlashLoanSource{
			SourceID: LiqFlashAAVEV2,
			Pool:     liqAaveV2PoolAvax,
			Fee:      aaveV2Fee,
		}, nil
	}

	// 3. DEX V2 flash swap — need 2nd Multicall3 for getReserves on found pairs
	type foundPair struct {
		pairAddr common.Address
		feeBps   uint64
		base     common.Address
	}
	var foundPairs []foundPair
	for i, m := range metas {
		if m.sourceID != LiqFlashDEXV2 {
			continue
		}
		if i >= len(results) || !results[i].Success || len(results[i].ReturnData) < 32 {
			continue
		}
		pairAddr := common.BytesToAddress(results[i].ReturnData[12:32])
		if pairAddr == (common.Address{}) {
			continue
		}
		foundPairs = append(foundPairs, foundPair{
			pairAddr: pairAddr,
			feeBps:   m.feeBps,
			base:     m.base,
		})
	}

	if len(foundPairs) == 0 {
		return nil, fmt.Errorf("no flash loan source for token %s on %s", token.Hex()[:10], chain)
	}

	// Multicall3 #2: getReserves for found DEX pairs
	var reserveCalls []evm.Multicall3Call
	reserveCallData := make([]byte, 4)
	copy(reserveCallData, liqSelectorGetReserves)

	for _, fp := range foundPairs {
		reserveCalls = append(reserveCalls, evm.Multicall3Call{
			Target:       fp.pairAddr,
			AllowFailure: true,
			CallData:     reserveCallData,
		})
	}

	resResults, err := evm.Multicall3Aggregate(ctx, client, reserveCalls, 200)
	if err != nil {
		// If reserves batch fails, return the first pair anyway (simulation will verify)
		fee := decimal.NewFromInt(int64(foundPairs[0].feeBps)).Div(decimal.NewFromInt(10000))
		return &FlashLoanSource{
			SourceID: LiqFlashDEXV2,
			Pool:     foundPairs[0].pairAddr,
			Fee:      fee,
		}, nil
	}

	// Pick best DEX pair by liquidity
	for j, fp := range foundPairs {
		if j >= len(resResults) || !resResults[j].Success || len(resResults[j].ReturnData) < 64 {
			continue
		}

		r0 := new(big.Int).SetBytes(resResults[j].ReturnData[0:32])
		r1 := new(big.Int).SetBytes(resResults[j].ReturnData[32:64])

		if r0.Sign() <= 0 || r1.Sign() <= 0 {
			continue
		}

		// Determine which reserve holds our token
		token0 := token
		if common.BytesToHash(token.Bytes()).Big().Cmp(common.BytesToHash(fp.base.Bytes()).Big()) > 0 {
			token0 = fp.base
		}
		var tokenReserve *big.Int
		if token == token0 {
			tokenReserve = r0
		} else {
			tokenReserve = r1
		}

		// Check liquidity (2x amount for safety)
		minLiquidity := new(big.Int).Mul(amount, big.NewInt(2))
		if tokenReserve.Cmp(minLiquidity) < 0 {
			continue
		}

		fee := decimal.NewFromInt(int64(fp.feeBps)).Div(decimal.NewFromInt(10000))
		return &FlashLoanSource{
			SourceID: LiqFlashDEXV2,
			Pool:     fp.pairAddr,
			Fee:      fee,
		}, nil
	}

	return nil, fmt.Errorf("no flash loan source for token %s on %s", token.Hex()[:10], chain)
}

// tryAaveV3Flash checks if the token is available in Aave V3 for flash loans (0 RPC — cache only).
func (lm *LiquidationMonitor) tryAaveV3Flash(
	token common.Address,
	chain string,
) *FlashLoanSource {
	var monitor *AaveV3Monitor

	if chain == "bsc" {
		if lm.bscAaveOfficialMonitor != nil && lm.bscAaveOfficialMonitor.HasReserve(token) {
			monitor = lm.bscAaveOfficialMonitor
		} else if lm.bscAaveMonitor != nil && lm.bscAaveMonitor.HasReserve(token) {
			monitor = lm.bscAaveMonitor
		}
	} else if chain == "avalanche" {
		if lm.aaveMonitor != nil && lm.aaveMonitor.HasReserve(token) {
			monitor = lm.aaveMonitor
		}
	} else if chain == "sonic" {
		if lm.sonicAaveMonitor != nil && lm.sonicAaveMonitor.HasReserve(token) {
			monitor = lm.sonicAaveMonitor
		}
	}

	if monitor == nil {
		return nil
	}

	fee := decimal.NewFromInt(int64(monitor.FlashLoanPremiumBps())).
		Div(decimal.NewFromInt(10000))
	if fee.IsZero() {
		fee, _ = decimal.NewFromString("0.0005") // Default 5 bps
	}

	return &FlashLoanSource{
		SourceID: LiqFlashAAVE,
		Pool:     monitor.Pool(),
		Fee:      fee,
	}
}

// Preflight Health Check (Multicall3 — reject stale false positives before sim)

// preflightHealthCheck batch-reads the borrower's latest health factor (Aave) or
// account liquidity (Compound) via Multicall3 to reject stale false positives BEFORE
// the expensive eth_call simulation. Returns (true, reason) if the opportunity is stale.
func (lm *LiquidationMonitor) preflightHealthCheck(
	ctx context.Context,
	client *evm.EVMClient,
	opp *LiquidationOpportunity,
) (bool, string) {
	switch opp.Protocol {
	case ProtocolAaveV3, ProtocolAaveV3BSC, ProtocolAaveV3OfficialBSC, ProtocolAaveV3Sonic:
		return lm.preflightAave(ctx, client, opp)
	case ProtocolVenus, ProtocolBenqi, ProtocolBankerJoe:
		return lm.preflightCompound(ctx, client, opp)
	default:
		return false, "" // Unknown protocol — let simulation decide
	}
}

// preflightAave calls getUserAccountData via Multicall3 and checks if HF < 1e18.
func (lm *LiquidationMonitor) preflightAave(
	ctx context.Context,
	client *evm.EVMClient,
	opp *LiquidationOpportunity,
) (bool, string) {
	// Determine pool address from protocol
	var poolAddr common.Address
	switch opp.Protocol {
	case ProtocolAaveV3OfficialBSC:
		if lm.bscAaveOfficialMonitor != nil {
			poolAddr = lm.bscAaveOfficialMonitor.Pool()
		}
	case ProtocolAaveV3BSC:
		if lm.bscAaveMonitor != nil {
			poolAddr = lm.bscAaveMonitor.Pool()
		}
	case ProtocolAaveV3:
		if lm.aaveMonitor != nil {
			poolAddr = lm.aaveMonitor.Pool()
		}
	case ProtocolAaveV3Sonic:
		if lm.sonicAaveMonitor != nil {
			poolAddr = lm.sonicAaveMonitor.Pool()
		}
	}
	if poolAddr == (common.Address{}) {
		return false, "" // No pool — skip preflight
	}

	// getUserAccountData(address) → returns (totalCollateral, totalDebt, availableBorrow, currentLtv, ltv, healthFactor)
	callData := make([]byte, 4+32)
	copy(callData, liqSelectorGetUserAccountData)
	copy(callData[4:], common.LeftPadBytes(opp.Borrower.Bytes(), 32))

	calls := []evm.Multicall3Call{{
		Target:       poolAddr,
		AllowFailure: true,
		CallData:     callData,
	}}

	results, err := evm.Multicall3Aggregate(ctx, client, calls, 200)
	if err != nil || len(results) == 0 || !results[0].Success || len(results[0].ReturnData) < 192 {
		return false, "" // RPC error — let simulation decide
	}

	// healthFactor is the 6th word (bytes 160:192) in getUserAccountData return
	healthFactor := new(big.Int).SetBytes(results[0].ReturnData[160:192])
	oneE18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

	if healthFactor.Cmp(oneE18) >= 0 {
		return true, fmt.Sprintf("HF=%s >= 1e18 (no longer liquidatable)", healthFactor.String())
	}

	return false, ""
}

// preflightCompound calls getAccountLiquidity via Multicall3 and checks if shortfall > 0.
func (lm *LiquidationMonitor) preflightCompound(
	ctx context.Context,
	client *evm.EVMClient,
	opp *LiquidationOpportunity,
) (bool, string) {
	// Determine comptroller address from protocol
	var comptrollerAddr common.Address
	switch opp.Protocol {
	case ProtocolVenus:
		if lm.venusMonitor != nil {
			comptrollerAddr = lm.venusMonitor.ComptrollerAddress()
		}
	case ProtocolBenqi:
		if lm.benqiMonitor != nil {
			comptrollerAddr = lm.benqiMonitor.ComptrollerAddress()
		}
	case ProtocolBankerJoe:
		if lm.bankerJoeMonitor != nil {
			comptrollerAddr = lm.bankerJoeMonitor.ComptrollerAddress()
		}
	}
	if comptrollerAddr == (common.Address{}) {
		return false, "" // No comptroller — skip preflight
	}

	// getAccountLiquidity(address) → returns (error, liquidity, shortfall)
	callData := make([]byte, 4+32)
	copy(callData, liqSelectorGetAccountLiquidity)
	copy(callData[4:], common.LeftPadBytes(opp.Borrower.Bytes(), 32))

	calls := []evm.Multicall3Call{{
		Target:       comptrollerAddr,
		AllowFailure: true,
		CallData:     callData,
	}}

	results, err := evm.Multicall3Aggregate(ctx, client, calls, 200)
	if err != nil || len(results) == 0 || !results[0].Success || len(results[0].ReturnData) < 96 {
		return false, "" // RPC error — let simulation decide
	}

	// error code = word 0, liquidity = word 1, shortfall = word 2
	errCode := new(big.Int).SetBytes(results[0].ReturnData[0:32])
	shortfall := new(big.Int).SetBytes(results[0].ReturnData[64:96])

	if errCode.Sign() != 0 {
		return false, "" // Comptroller error — let simulation decide
	}

	if shortfall.Sign() <= 0 {
		return true, "shortfall=0 (no longer liquidatable)"
	}

	return false, ""
}

// Helpers

// weiToUSD converts wei amount to USD using native token price from state manager.
// Returns error if price is unavailable — caller must reject the liquidation.
func (lm *LiquidationMonitor) weiToUSD(weiAmount *big.Int, chain string) (decimal.Decimal, error) {
	if lm.executor.state != nil {
		if price, ok := lm.executor.state.GetNativeTokenPrice(chain); ok && price.IsPositive() {
			amountDec := decimal.NewFromBigInt(weiAmount, -18)
			return amountDec.Mul(price), nil
		}
	}

	return decimal.Zero, fmt.Errorf("native token price unavailable for %s", chain)
}

// waitForReceipt waits for a transaction receipt with timeout.
func (lm *LiquidationMonitor) waitForReceipt(
	ctx context.Context,
	client interface {
		TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error)
	},
	txHash common.Hash,
	timeout time.Duration,
) (*types.Receipt, error) {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("receipt timeout after %v", timeout)
			}

			receipt, err := client.TransactionReceipt(ctx, txHash)
			if err != nil {
				continue // Not mined yet
			}
			return receipt, nil
		}
	}
}

// Multi-Hop Route Builder

// maxPoolImpactPct is the maximum fraction of a pool's reserve we allow a single trade to consume.
// Exceeding this results in repay sizing reduction.
var maxPoolImpactPct = decimal.RequireFromString("0.30") // 30%

// simV2AmountOut calculates V2 AMM output (pure math, no RPC).
// Mirrors _getV2AmountOut in LiquidationBot.sol exactly:
//
//	amountInWithFee = amountIn * (10000 - feeBps)
//	numerator       = amountInWithFee * reserveOut
//	denominator     = reserveIn * 10000 + amountInWithFee
//	amountOut       = numerator / denominator
func simV2AmountOut(amountIn, reserveIn, reserveOut *big.Int, feeBps uint64) *big.Int {
	if amountIn == nil || reserveIn == nil || reserveOut == nil {
		return new(big.Int)
	}
	if amountIn.Sign() <= 0 || reserveIn.Sign() <= 0 || reserveOut.Sign() <= 0 {
		return new(big.Int)
	}
	feeMultiplier := new(big.Int).SetUint64(10000 - feeBps)
	amountInWithFee := new(big.Int).Mul(amountIn, feeMultiplier)
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
	denominator := new(big.Int).Add(
		new(big.Int).Mul(reserveIn, big.NewInt(10000)),
		amountInWithFee,
	)
	return new(big.Int).Div(numerator, denominator)
}

// simV3AmountOut simulates a Uniswap V3 single-tick swap.
// fee is in V3 millionths (e.g. 3000 = 0.3%).
func simV3AmountOut(amountIn, sqrtPriceX96, liquidity *big.Int, fee uint32, zeroForOne bool) *big.Int {
	if amountIn == nil || sqrtPriceX96 == nil || liquidity == nil {
		return new(big.Int)
	}
	if amountIn.Sign() <= 0 || sqrtPriceX96.Sign() <= 0 || liquidity.Sign() <= 0 {
		return new(big.Int)
	}

	feeDenom := big.NewInt(1_000_000)
	feeNumer := new(big.Int).Sub(feeDenom, big.NewInt(int64(fee)))
	amountAfterFee := new(big.Int).Mul(amountIn, feeNumer)
	amountAfterFee.Div(amountAfterFee, feeDenom)
	if amountAfterFee.Sign() <= 0 {
		return new(big.Int)
	}

	sqrtP := new(big.Int).Set(sqrtPriceX96)
	L := new(big.Int).Set(liquidity)
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)

	var amountOut *big.Int
	if zeroForOne {
		// Selling token0 for token1
		amountSqrtP := new(big.Int).Mul(amountAfterFee, sqrtP)
		amountSqrtP.Div(amountSqrtP, q96)
		denom := new(big.Int).Add(L, amountSqrtP)
		if denom.Sign() <= 0 {
			return new(big.Int)
		}
		numerSqrtP := new(big.Int).Mul(L, sqrtP)
		newSqrtP := new(big.Int).Add(numerSqrtP, new(big.Int).Sub(denom, big.NewInt(1)))
		newSqrtP.Div(newSqrtP, denom)
		deltaSqrtP := new(big.Int).Sub(sqrtP, newSqrtP)
		if deltaSqrtP.Sign() <= 0 {
			return new(big.Int)
		}
		amountOut = new(big.Int).Mul(L, deltaSqrtP)
		amountOut.Div(amountOut, q96)
	} else {
		// Selling token1 for token0
		deltaSqrtP := new(big.Int).Mul(amountAfterFee, q96)
		deltaSqrtP.Div(deltaSqrtP, L)
		newSqrtP := new(big.Int).Add(sqrtP, deltaSqrtP)
		if newSqrtP.Sign() <= 0 {
			return new(big.Int)
		}
		diff := new(big.Int).Sub(newSqrtP, sqrtP)
		if diff.Sign() <= 0 {
			return new(big.Int)
		}
		productSqrtP := new(big.Int).Mul(sqrtP, newSqrtP)
		if productSqrtP.Sign() <= 0 {
			return new(big.Int)
		}
		numerator := new(big.Int).Mul(L, diff)
		numerator.Mul(numerator, q96)
		amountOut = new(big.Int).Div(numerator, productSqrtP)
	}
	if amountOut == nil || amountOut.Sign() <= 0 {
		return new(big.Int)
	}
	return amountOut
}

// findBestSwapRoute finds the optimal swap route for selling collateral → debt token.
// Strategy: try direct swap first; if no pool or impact > 30%, try multi-hop via intermediates.
func (lm *LiquidationMonitor) findBestSwapRoute(
	ctx context.Context,
	client *evm.EVMClient,
	chain string,
	collToken, debtToken common.Address,
	collAmount *big.Int,
) (*SwapRoute, error) {
	if collAmount == nil || collAmount.Sign() <= 0 {
		return nil, fmt.Errorf("collateral amount is nil or zero")
	}

	// 1. Try direct swap
	directHop, err := lm.findPoolWithReserves(ctx, client, chain, collToken, debtToken)
	if err == nil && directHop != nil {
		output := simV2AmountOut(collAmount, directHop.ReserveIn, directHop.ReserveOut, directHop.FeeBps)
		// Check pool impact
		impactDec := decimal.NewFromBigInt(collAmount, 0).Div(decimal.NewFromBigInt(directHop.ReserveIn, 0))
		if impactDec.LessThanOrEqual(maxPoolImpactPct) && output.Sign() > 0 {
			return &SwapRoute{
				Hops:        []SwapHop{*directHop},
				TotalOutput: output,
				IsMultiHop:  false,
			}, nil
		}
		// Direct pool exists but impact too high — still keep as fallback
	}

	// 2. Try multi-hop via intermediate tokens
	intermediates, ok := liqIntermediateTokens[chain]
	if !ok {
		if directHop != nil {
			// Return direct even with high impact — better than nothing
			output := simV2AmountOut(collAmount, directHop.ReserveIn, directHop.ReserveOut, directHop.FeeBps)
			return &SwapRoute{
				Hops:        []SwapHop{*directHop},
				TotalOutput: output,
				IsMultiHop:  false,
			}, nil
		}
		return nil, fmt.Errorf("no intermediates for chain %s and no direct pool", chain)
	}

	var bestRoute *SwapRoute

	for _, intermediate := range intermediates {
		// Skip if intermediate is one of the endpoints
		if intermediate == collToken || intermediate == debtToken {
			continue
		}

		// Hop 1: collateral → intermediate
		hop1, err := lm.findPoolWithReserves(ctx, client, chain, collToken, intermediate)
		if err != nil || hop1 == nil {
			continue
		}

		// Hop 2: intermediate → debt
		hop2, err := lm.findPoolWithReserves(ctx, client, chain, intermediate, debtToken)
		if err != nil || hop2 == nil {
			continue
		}

		// Simulate 2-hop output
		midAmount := simV2AmountOut(collAmount, hop1.ReserveIn, hop1.ReserveOut, hop1.FeeBps)
		if midAmount.Sign() <= 0 {
			continue
		}
		finalOutput := simV2AmountOut(midAmount, hop2.ReserveIn, hop2.ReserveOut, hop2.FeeBps)
		if finalOutput.Sign() <= 0 {
			continue
		}

		if bestRoute == nil || finalOutput.Cmp(bestRoute.TotalOutput) > 0 {
			bestRoute = &SwapRoute{
				Hops:        []SwapHop{*hop1, *hop2},
				TotalOutput: finalOutput,
				IsMultiHop:  true,
			}
		}
	}

	if bestRoute != nil {
		// Compare with direct (if exists) — pick whichever gives more output
		if directHop != nil {
			directOutput := simV2AmountOut(collAmount, directHop.ReserveIn, directHop.ReserveOut, directHop.FeeBps)
			if directOutput.Cmp(bestRoute.TotalOutput) >= 0 {
				return &SwapRoute{
					Hops:        []SwapHop{*directHop},
					TotalOutput: directOutput,
					IsMultiHop:  false,
				}, nil
			}
		}
		return bestRoute, nil
	}

	// Fallback: direct pool with any impact
	if directHop != nil {
		output := simV2AmountOut(collAmount, directHop.ReserveIn, directHop.ReserveOut, directHop.FeeBps)
		return &SwapRoute{
			Hops:        []SwapHop{*directHop},
			TotalOutput: output,
			IsMultiHop:  false,
		}, nil
	}

	return nil, fmt.Errorf("no swap route for %s → %s on %s (tried direct + %d intermediates)",
		collToken.Hex()[:10], debtToken.Hex()[:10], chain, len(intermediates))
}

// findPoolWithReserves finds a V2 pool and returns a SwapHop with reserves populated.
// Tries all factories for the chain, returns the first with liquidity.
func (lm *LiquidationMonitor) findPoolWithReserves(
	ctx context.Context,
	client *evm.EVMClient,
	chain string,
	tokenIn, tokenOut common.Address,
) (*SwapHop, error) {
	var factories []struct {
		addr    common.Address
		fee     uint64
		solidly bool
	}

	if chain == "bsc" {
		factories = []struct {
			addr    common.Address
			fee     uint64
			solidly bool
		}{
			{liqBSCPCSV2Factory, 25, false},
			{liqBSCBiSwapFactory, 2, false}, // BiSwap: 0.02% (on-chain default)
			{liqBSCApeSwapFactory, 20, false},
			{liqBSCSushiFactory, 30, false},
		}
	} else if chain == "sonic" {
		factories = []struct {
			addr    common.Address
			fee     uint64
			solidly bool
		}{
			{liqSonicSpookyV2Factory, 20, false}, // SpookySwap V2: 0.20%
			{liqSonicShadowV2Factory, 20, true},  // Shadow Solidly: 0.20%
			{liqSonicEqualizerFactory, 30, true}, // Equalizer Solidly: 0.30% volatile
			{liqSonicSushiV2Factory, 30, false},  // SushiSwap V2: 0.30%
		}
	} else {
		factories = []struct {
			addr    common.Address
			fee     uint64
			solidly bool
		}{
			{liqAvaxTraderJoeV2Factory, 30, false},
			{liqAvaxPangolinFactory, 30, false},
			{liqAvaxSushiFactory, 30, false},
		}
	}

	// Canonical token order
	token0, token1 := tokenIn, tokenOut
	zeroForOne := true
	if common.BytesToHash(tokenIn.Bytes()).Big().Cmp(common.BytesToHash(tokenOut.Bytes()).Big()) > 0 {
		token0, token1 = tokenOut, tokenIn
		zeroForOne = false
	}

	var bestHop *SwapHop
	var bestReserveOut *big.Int

	for _, factory := range factories {
		var callData []byte
		if factory.solidly {
			// Solidly: getPair(address,address,bool) — 3 params, query volatile (false)
			callData = make([]byte, 4+32+32+32)
			copy(callData, liqSelectorGetPairSolidly)
			copy(callData[4:], common.LeftPadBytes(token0.Bytes(), 32))
			copy(callData[36:], common.LeftPadBytes(token1.Bytes(), 32))
			// stable=false (volatile pair) — last 32 bytes stay zero
		} else {
			// UniV2: getPair(address,address) — 2 params
			callData = make([]byte, 4+32+32)
			copy(callData, liqSelectorGetPair)
			copy(callData[4:], common.LeftPadBytes(token0.Bytes(), 32))
			copy(callData[36:], common.LeftPadBytes(token1.Bytes(), 32))
		}

		result, err := client.CallContract(ctx, ethereum.CallMsg{
			To:   &factory.addr,
			Data: callData,
		})
		if err != nil || len(result) < 32 {
			continue
		}

		pairAddr := common.BytesToAddress(result[12:32])
		if pairAddr == (common.Address{}) {
			continue
		}

		// getReserves
		reservesData := make([]byte, 4)
		copy(reservesData, liqSelectorGetReserves)

		resResult, err := client.CallContract(ctx, ethereum.CallMsg{
			To:   &pairAddr,
			Data: reservesData,
		})
		if err != nil || len(resResult) < 64 {
			continue
		}

		r0 := new(big.Int).SetBytes(resResult[0:32])
		r1 := new(big.Int).SetBytes(resResult[32:64])
		if r0.Sign() <= 0 || r1.Sign() <= 0 {
			continue
		}

		var reserveIn, reserveOut *big.Int
		if zeroForOne {
			reserveIn, reserveOut = r0, r1
		} else {
			reserveIn, reserveOut = r1, r0
		}

		// Pick pool with most output-side liquidity
		if bestHop == nil || reserveOut.Cmp(bestReserveOut) > 0 {
			bestReserveOut = new(big.Int).Set(reserveOut)
			bestHop = &SwapHop{
				Pool:       pairAddr,
				TokenIn:    tokenIn,
				TokenOut:   tokenOut,
				ZeroForOne: zeroForOne,
				FeeBps:     factory.fee,
				ReserveIn:  new(big.Int).Set(reserveIn),
				ReserveOut: new(big.Int).Set(reserveOut),
			}
		}
	}

	if bestHop == nil {
		return nil, fmt.Errorf("no pool for %s → %s on %s", tokenIn.Hex()[:10], tokenOut.Hex()[:10], chain)
	}
	return bestHop, nil
}

// adjustRepayForLiquidity reduces repay amount if collateral sale would exceed
// maxPoolImpactPct (30%) of the bottleneck pool's reserve.
// Returns the adjusted opportunity, or nil if profit falls below minimum.
func (lm *LiquidationMonitor) adjustRepayForLiquidity(
	opp *LiquidationOpportunity,
	route *SwapRoute,
) *LiquidationOpportunity {
	if route == nil || len(route.Hops) == 0 || opp.CollAmount == nil || opp.CollAmount.Sign() <= 0 {
		return opp
	}

	// Find bottleneck — the hop where our sell has the highest impact
	collAmountDec := decimal.NewFromBigInt(opp.CollAmount, 0)
	amountIn := new(big.Int).Set(opp.CollAmount)

	// Track the tightest constraint across all hops
	worstRatio := decimal.NewFromInt(1) // 1.0 = no constraint

	for i, hop := range route.Hops {
		var currentIn *big.Int
		if i == 0 {
			currentIn = amountIn
		} else {
			// Simulate output of previous hop — dispatch V2 vs V3
			prev := route.Hops[i-1]
			if prev.IsV3 && prev.SqrtPriceX96 != nil && prev.Liquidity != nil {
				currentIn = simV3AmountOut(amountIn, prev.SqrtPriceX96, prev.Liquidity, prev.V3Fee, prev.ZeroForOne)
			} else {
				currentIn = simV2AmountOut(amountIn, prev.ReserveIn, prev.ReserveOut, prev.FeeBps)
			}
		}
		if currentIn.Sign() <= 0 {
			break
		}

		// V3 pools: skip reserve-based impact check (V3 handles partial fills via tick crossing)
		if hop.IsV3 {
			continue
		}

		currentInDec := decimal.NewFromBigInt(currentIn, 0)
		reserveInDec := decimal.NewFromBigInt(hop.ReserveIn, 0)
		if reserveInDec.IsZero() {
			continue
		}

		impact := currentInDec.Div(reserveInDec)
		if impact.GreaterThan(maxPoolImpactPct) {
			// How much we need to scale down
			ratio := maxPoolImpactPct.Div(impact)
			if ratio.LessThan(worstRatio) {
				worstRatio = ratio
			}
		}
	}

	// No adjustment needed
	if worstRatio.Equal(decimal.NewFromInt(1)) {
		return opp
	}

	// Scale down repay amount
	originalRepayDec := decimal.NewFromBigInt(opp.RepayAmount, 0)
	newRepayDec := originalRepayDec.Mul(worstRatio).Truncate(0)
	newRepay := newRepayDec.BigInt()

	if newRepay.Sign() <= 0 {
		logger.Warn("[LIQUIDATION] REPAY-SIZED to zero, skipping",
			logger.String("id", opp.ID[:8]),
			logger.String("original_repay", opp.RepayAmountUSD.StringFixed(2)),
		)
		return nil
	}

	// Recalculate all dependent values
	ratio := newRepayDec.Div(originalRepayDec)
	adjusted := *opp // shallow copy

	adjusted.RepayAmount = newRepay
	adjusted.RepayAmountUSD = opp.RepayAmountUSD.Mul(ratio)
	adjusted.CollAmountUSD = opp.CollAmountUSD.Mul(ratio)

	// CollAmount = repayAmount * (liquidationBonus) / debt_price * coll_price
	// Simplified: just scale proportionally
	newCollDec := decimal.NewFromBigInt(opp.CollAmount, 0).Mul(ratio).Truncate(0)
	adjusted.CollAmount = newCollDec.BigInt()

	// Recalculate costs
	adjusted.FlashFeeUSD = opp.FlashFeeUSD.Mul(ratio)
	adjusted.DexSlippageUSD = opp.DexSlippageUSD.Mul(ratio)
	// Gas cost stays the same (fixed per TX)

	// Net profit = collateral_value - repay_value - flash_fee - gas - slippage
	// Simplified: grossProfit * ratio - fixed_gas
	grossProfitOriginal := opp.NetProfitUSD.Add(opp.GasCostUSD).Add(opp.FlashFeeUSD).Add(opp.DexSlippageUSD)
	grossProfitNew := grossProfitOriginal.Mul(ratio)
	adjusted.NetProfitUSD = grossProfitNew.Sub(opp.GasCostUSD).Sub(adjusted.FlashFeeUSD).Sub(adjusted.DexSlippageUSD)

	// Check minimum profit (pre-computed decimal, no float64 in hot path)
	var minProfit decimal.Decimal
	if opp.Chain == "bsc" {
		minProfit = lm.liqCfg.BSCMinProfitDec
	} else if opp.Chain == "sonic" {
		minProfit = lm.liqCfg.SonicMinProfitDec
	} else {
		minProfit = lm.liqCfg.AvalancheMinProfitDec
	}

	if adjusted.NetProfitUSD.LessThan(minProfit) {
		logger.Info("[LIQUIDATION] REPAY-SIZED below min profit, skipping",
			logger.String("id", opp.ID[:8]),
			logger.String("original_repay_usd", opp.RepayAmountUSD.StringFixed(2)),
			logger.String("adjusted_repay_usd", adjusted.RepayAmountUSD.StringFixed(2)),
			logger.String("adjusted_profit", adjusted.NetProfitUSD.StringFixed(2)),
			logger.String("min_profit", minProfit.StringFixed(2)),
			logger.String("ratio", ratio.StringFixed(4)),
		)
		return nil
	}

	logger.Info("[LIQUIDATION] REPAY-SIZED",
		logger.String("id", opp.ID[:8]),
		logger.String("chain", opp.Chain),
		logger.String("borrower", opp.Borrower.Hex()[:10]),
		logger.String("original_repay_usd", opp.RepayAmountUSD.StringFixed(2)),
		logger.String("adjusted_repay_usd", adjusted.RepayAmountUSD.StringFixed(2)),
		logger.String("original_profit", opp.NetProfitUSD.StringFixed(2)),
		logger.String("adjusted_profit", adjusted.NetProfitUSD.StringFixed(2)),
		logger.String("ratio", ratio.StringFixed(4)),
		logger.String("collateral", collAmountDec.StringFixed(0)),
	)

	return &adjusted
}

// OPT-4: Multicall3-batched Route Discovery (104 RPC → 2)

// liqFactoriesForChain returns the V2 DEX factories for a given chain.
func liqFactoriesForChain(chain string) []liqFactory {
	if chain == "bsc" {
		return []liqFactory{
			{liqBSCPCSV2Factory, 25, false},   // PancakeSwap V2: 0.25%
			{liqBSCBiSwapFactory, 2, false},   // BiSwap: 0.02% (on-chain default)
			{liqBSCApeSwapFactory, 20, false}, // ApeSwap: 0.20%
			{liqBSCSushiFactory, 30, false},   // SushiSwap: 0.30%
		}
	}
	if chain == "sonic" {
		return []liqFactory{
			{liqSonicSpookyV2Factory, 20, false}, // SpookySwap V2: 0.20%
			{liqSonicShadowV2Factory, 20, true},  // Shadow Solidly: 0.20% (3-param getPair)
			{liqSonicEqualizerFactory, 30, true}, // Equalizer Solidly: 0.30% volatile (3-param getPair)
			{liqSonicSushiV2Factory, 30, false},  // SushiSwap V2: 0.30%
		}
	}
	return []liqFactory{
		{liqAvaxTraderJoeV2Factory, 30, false}, // TraderJoe: 0.30%
		{liqAvaxPangolinFactory, 30, false},    // Pangolin: 0.30%
		{liqAvaxSushiFactory, 30, false},       // SushiSwap: 0.30%
	}
}

// canonicalTokenOrder returns (token0, token1) in canonical address order and whether tokenIn == token0.
func canonicalTokenOrder(tokenIn, tokenOut common.Address) (token0, token1 common.Address, zeroForOne bool) {
	if common.BytesToHash(tokenIn.Bytes()).Big().Cmp(common.BytesToHash(tokenOut.Bytes()).Big()) < 0 {
		return tokenIn, tokenOut, true
	}
	return tokenOut, tokenIn, false
}

// pairQuery tracks a getPair() query for batched processing.
type pairQuery struct {
	tokenIn      common.Address
	tokenOut     common.Address
	factory      common.Address
	feeBps       uint64
	solidly      bool           // true for Solidly factories (3-param getPair)
	intermediate common.Address // zero for direct swap
	hopIndex     int            // 0=first hop, 1=second hop (for multi-hop)
}

// findBestSwapRouteBatched finds the optimal swap route using Multicall3 batching.
// Instead of up to 104 sequential eth_calls, uses exactly 2 Multicall3 calls:
//  1. Batch all getPair() queries → find pool addresses
//  2. Batch all getReserves() for found pools → get liquidity
//
// Then picks the best route via pure math (simV2AmountOut).
func (lm *LiquidationMonitor) findBestSwapRouteBatched(
	ctx context.Context,
	client *evm.EVMClient,
	chain string,
	collToken, debtToken common.Address,
	collAmount *big.Int,
) (*SwapRoute, error) {
	if collAmount == nil || collAmount.Sign() <= 0 {
		return nil, fmt.Errorf("collateral amount is nil or zero")
	}

	factories := liqFactoriesForChain(chain)
	intermediates, _ := liqIntermediateTokens[chain]

	// Build all getPair() queries
	var queries []pairQuery

	// Direct: collToken → debtToken for each factory
	for _, f := range factories {
		queries = append(queries, pairQuery{
			tokenIn: collToken, tokenOut: debtToken,
			factory: f.Addr, feeBps: f.Fee, solidly: f.Solidly,
		})
	}

	// Multi-hop: for each intermediate × each factory × 2 hops
	for _, mid := range intermediates {
		if mid == collToken || mid == debtToken {
			continue
		}
		for _, f := range factories {
			queries = append(queries, pairQuery{
				tokenIn: collToken, tokenOut: mid,
				factory: f.Addr, feeBps: f.Fee, solidly: f.Solidly,
				intermediate: mid, hopIndex: 0,
			})
			queries = append(queries, pairQuery{
				tokenIn: mid, tokenOut: debtToken,
				factory: f.Addr, feeBps: f.Fee, solidly: f.Solidly,
				intermediate: mid, hopIndex: 1,
			})
		}
	}

	if len(queries) == 0 {
		return nil, fmt.Errorf("no factories for chain %s", chain)
	}

	// Step 1: Batch all getPair() into single Multicall3
	getPairCalls := make([]evm.Multicall3Call, len(queries))
	for i, q := range queries {
		token0, token1, _ := canonicalTokenOrder(q.tokenIn, q.tokenOut)
		var callData []byte
		if q.solidly {
			// Solidly: getPair(address,address,bool) — 3 params, query volatile (false)
			callData = make([]byte, 4+32+32+32)
			copy(callData, liqSelectorGetPairSolidly)
			copy(callData[4:], common.LeftPadBytes(token0.Bytes(), 32))
			copy(callData[36:], common.LeftPadBytes(token1.Bytes(), 32))
			// stable=false (volatile pair) — last 32 bytes stay zero
		} else {
			// UniV2: getPair(address,address) — 2 params
			callData = make([]byte, 4+32+32)
			copy(callData, liqSelectorGetPair)
			copy(callData[4:], common.LeftPadBytes(token0.Bytes(), 32))
			copy(callData[36:], common.LeftPadBytes(token1.Bytes(), 32))
		}

		getPairCalls[i] = evm.Multicall3Call{
			Target:       q.factory,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	pairResults, err := evm.Multicall3Aggregate(ctx, client, getPairCalls, 200)
	if err != nil {
		return nil, fmt.Errorf("multicall getPair batch: %w", err)
	}

	// Parse results: filter valid pool addresses
	type poolWithQuery struct {
		query      pairQuery
		pool       common.Address
		zeroForOne bool
	}
	var validPools []poolWithQuery

	for i, res := range pairResults {
		if !res.Success || len(res.ReturnData) < 32 {
			continue
		}
		pairAddr := common.BytesToAddress(res.ReturnData[12:32])
		if pairAddr == (common.Address{}) {
			continue
		}

		_, _, zfo := canonicalTokenOrder(queries[i].tokenIn, queries[i].tokenOut)
		validPools = append(validPools, poolWithQuery{
			query:      queries[i],
			pool:       pairAddr,
			zeroForOne: zfo,
		})
	}

	if len(validPools) == 0 {
		return nil, fmt.Errorf("no pools found for %s → %s on %s", collToken.Hex()[:10], debtToken.Hex()[:10], chain)
	}

	// Step 2: Batch all getReserves() into single Multicall3
	reservesCalls := make([]evm.Multicall3Call, len(validPools))
	for i, p := range validPools {
		callData := make([]byte, 4)
		copy(callData, liqSelectorGetReserves)
		reservesCalls[i] = evm.Multicall3Call{
			Target:       p.pool,
			AllowFailure: true,
			CallData:     callData,
		}
	}

	reservesResults, err := evm.Multicall3Aggregate(ctx, client, reservesCalls, 200)
	if err != nil {
		return nil, fmt.Errorf("multicall getReserves batch: %w", err)
	}

	// Step 3: Build SwapHops from results (pure math, 0 RPC)
	type resolvedPool struct {
		query        pairQuery
		pool         common.Address
		zeroForOne   bool
		reserveIn    *big.Int
		reserveOut   *big.Int
		isV3         bool
		v3Fee        uint32
		sqrtPriceX96 *big.Int
		v3Liquidity  *big.Int
		v3Tick       int32
	}
	var resolved []resolvedPool

	for i, res := range reservesResults {
		if !res.Success || len(res.ReturnData) < 64 {
			continue
		}
		r0 := new(big.Int).SetBytes(res.ReturnData[0:32])
		r1 := new(big.Int).SetBytes(res.ReturnData[32:64])
		if r0.Sign() <= 0 || r1.Sign() <= 0 {
			continue
		}

		var reserveIn, reserveOut *big.Int
		if validPools[i].zeroForOne {
			reserveIn, reserveOut = r0, r1
		} else {
			reserveIn, reserveOut = r1, r0
		}

		resolved = append(resolved, resolvedPool{
			query:      validPools[i].query,
			pool:       validPools[i].pool,
			zeroForOne: validPools[i].zeroForOne,
			reserveIn:  reserveIn,
			reserveOut: reserveOut,
		})
	}

	// Step 2b — V3 pool discovery (BSC: PancakeSwap V3, Sonic: SpookyV3 + Shadow CL)
	type v3FactoryDef struct {
		factory  common.Address
		tiers    []uint32 // fee tiers (UniV3) or tickSpacings (Ramses/Shadow CL)
		isRamses bool     // true: getPool(addr,addr,int24) with tickSpacing; false: getPool(addr,addr,uint24) with fee
	}
	var v3Factories []v3FactoryDef
	if chain == "bsc" {
		v3Factories = []v3FactoryDef{
			{liqBSCPCSV3PoolFactory, []uint32{100, 500, 2500, 10000}, false},
		}
	} else if chain == "sonic" {
		v3Factories = []v3FactoryDef{
			{liqSonicSpookyV3Factory, []uint32{100, 500, 3000, 10000}, false}, // standard UniV3
			{liqSonicShadowCLFactory, []uint32{1, 10, 50, 100, 200}, true},    // Ramses fork: tickSpacing as key
		}
	}
	if len(v3Factories) > 0 {
		// Build getPool queries for all V3 factories
		type v3PoolQuery struct {
			tokenIn, tokenOut common.Address
			param             uint32 // fee (UniV3) or tickSpacing (Ramses)
			factory           common.Address
			isRamses          bool
			intermediate      common.Address // zero for direct
			hopIndex          int            // 0=first hop, 1=second hop
		}
		var v3PoolQueries []v3PoolQuery
		for _, fDef := range v3Factories {
			for _, tier := range fDef.tiers {
				v3PoolQueries = append(v3PoolQueries, v3PoolQuery{
					tokenIn: collToken, tokenOut: debtToken, param: tier,
					factory: fDef.factory, isRamses: fDef.isRamses,
				})
			}
			for _, mid := range intermediates {
				if mid == collToken || mid == debtToken {
					continue
				}
				for _, tier := range fDef.tiers {
					v3PoolQueries = append(v3PoolQueries, v3PoolQuery{
						tokenIn: collToken, tokenOut: mid, param: tier,
						factory: fDef.factory, isRamses: fDef.isRamses,
						intermediate: mid, hopIndex: 0,
					})
					v3PoolQueries = append(v3PoolQueries, v3PoolQuery{
						tokenIn: mid, tokenOut: debtToken, param: tier,
						factory: fDef.factory, isRamses: fDef.isRamses,
						intermediate: mid, hopIndex: 1,
					})
				}
			}
		}

		// Batch 1: getPool() for all V3 tiers across all factories
		v3GetPoolCalls := make([]evm.Multicall3Call, len(v3PoolQueries))
		for i, q := range v3PoolQueries {
			token0, token1, _ := canonicalTokenOrder(q.tokenIn, q.tokenOut)
			callData := make([]byte, 4+32+32+32)
			if q.isRamses {
				copy(callData, liqSelectorGetPoolInt24) // getPool(address,address,int24) for Shadow CL
			} else {
				copy(callData, liqSelectorGetPool) // getPool(address,address,uint24) for standard UniV3
			}
			copy(callData[4:], common.LeftPadBytes(token0.Bytes(), 32))
			copy(callData[36:], common.LeftPadBytes(token1.Bytes(), 32))
			paramBig := new(big.Int).SetUint64(uint64(q.param))
			copy(callData[68:], common.LeftPadBytes(paramBig.Bytes(), 32))
			v3GetPoolCalls[i] = evm.Multicall3Call{
				Target:       q.factory,
				AllowFailure: true,
				CallData:     callData,
			}
		}

		v3PoolResults, v3Err := evm.Multicall3Aggregate(ctx, client, v3GetPoolCalls, 200)
		if v3Err == nil {
			// Parse valid V3 pools
			type v3PoolInfo struct {
				pool     common.Address
				tokenIn  common.Address
				tokenOut common.Address
				fee      uint32 // actual V3 fee (e.g. 3000 = 0.3%)
				isRamses bool
				queryIdx int // index into v3PoolQueries for intermediate/hopIndex
			}
			var v3ValidPools []v3PoolInfo
			for i, res := range v3PoolResults {
				if !res.Success || len(res.ReturnData) < 32 {
					continue
				}
				poolAddr := common.BytesToAddress(res.ReturnData[12:32])
				if poolAddr == (common.Address{}) {
					continue
				}
				fee := v3PoolQueries[i].param // for standard UniV3, param IS the fee
				v3ValidPools = append(v3ValidPools, v3PoolInfo{
					pool:     poolAddr,
					tokenIn:  v3PoolQueries[i].tokenIn,
					tokenOut: v3PoolQueries[i].tokenOut,
					fee:      fee,
					isRamses: v3PoolQueries[i].isRamses,
					queryIdx: i,
				})
			}

			if len(v3ValidPools) > 0 {
				// Batch 2: slot0() + liquidity() + fee() for found V3 pools
				// For Ramses pools, fee() is needed (param was tickSpacing, not fee)
				// Layout: [slot0, liquidity, fee?] per pool
				callsPerPool := 2
				hasRamses := false
				for _, p := range v3ValidPools {
					if p.isRamses {
						hasRamses = true
						break
					}
				}
				if hasRamses {
					callsPerPool = 3 // add fee() call
				}
				v3DataCalls := make([]evm.Multicall3Call, len(v3ValidPools)*callsPerPool)
				for i, p := range v3ValidPools {
					base := i * callsPerPool
					// slot0()
					slot0Data := make([]byte, 4)
					copy(slot0Data, liqSelectorSlot0)
					v3DataCalls[base] = evm.Multicall3Call{
						Target: p.pool, AllowFailure: true, CallData: slot0Data,
					}
					// liquidity()
					liqData := make([]byte, 4)
					copy(liqData, liqSelectorV3Liq)
					v3DataCalls[base+1] = evm.Multicall3Call{
						Target: p.pool, AllowFailure: true, CallData: liqData,
					}
					// fee() — for Ramses pools to get actual fee; for standard UniV3 it's redundant but harmless
					if callsPerPool == 3 {
						feeData := make([]byte, 4)
						copy(feeData, liqSelectorFee)
						v3DataCalls[base+2] = evm.Multicall3Call{
							Target: p.pool, AllowFailure: true, CallData: feeData,
						}
					}
				}

				v3DataResults, v3DataErr := evm.Multicall3Aggregate(ctx, client, v3DataCalls, 200)
				if v3DataErr == nil {
					for i, p := range v3ValidPools {
						base := i * callsPerPool
						slot0Res := v3DataResults[base]
						liqRes := v3DataResults[base+1]
						if !slot0Res.Success || len(slot0Res.ReturnData) < 64 {
							continue
						}
						if !liqRes.Success || len(liqRes.ReturnData) < 32 {
							continue
						}

						sqrtPriceX96 := new(big.Int).SetBytes(slot0Res.ReturnData[0:32])
						tickRaw := new(big.Int).SetBytes(slot0Res.ReturnData[32:64])
						tick := int32(tickRaw.Int64())
						liquidity := new(big.Int).SetBytes(liqRes.ReturnData[0:32])

						if sqrtPriceX96.Sign() <= 0 || liquidity.Sign() <= 0 {
							continue
						}

						// For Ramses pools, read actual fee from fee() call
						actualFee := p.fee
						if p.isRamses && callsPerPool == 3 {
							feeRes := v3DataResults[base+2]
							if feeRes.Success && len(feeRes.ReturnData) >= 32 {
								actualFee = uint32(new(big.Int).SetBytes(feeRes.ReturnData[0:32]).Uint64())
							}
						}

						_, _, zfo := canonicalTokenOrder(p.tokenIn, p.tokenOut)

						resolved = append(resolved, resolvedPool{
							query: pairQuery{
								tokenIn:      p.tokenIn,
								tokenOut:     p.tokenOut,
								feeBps:       uint64(actualFee) / 100, // V3 fee units to bps
								intermediate: v3PoolQueries[p.queryIdx].intermediate,
								hopIndex:     v3PoolQueries[p.queryIdx].hopIndex,
							},
							pool:         p.pool,
							zeroForOne:   zfo,
							reserveIn:    liquidity,
							reserveOut:   liquidity,
							isV3:         true,
							v3Fee:        actualFee,
							sqrtPriceX96: sqrtPriceX96,
							v3Liquidity:  liquidity,
							v3Tick:       tick,
						})
					}
				}
			}
		}
	}

	if len(resolved) == 0 {
		return nil, fmt.Errorf("no liquid pools for %s → %s on %s", collToken.Hex()[:10], debtToken.Hex()[:10], chain)
	}

	// Step 4: Find best route — direct or multi-hop
	// Separate direct pools and multi-hop hops
	var directPools []resolvedPool
	// hop1Pools[intermediate] = best pool for collToken→intermediate
	hop1Pools := make(map[common.Address]*resolvedPool)
	// hop2Pools[intermediate] = best pool for intermediate→debtToken
	hop2Pools := make(map[common.Address]*resolvedPool)

	for i := range resolved {
		rp := &resolved[i]
		if rp.query.intermediate == (common.Address{}) {
			directPools = append(directPools, *rp)
		} else if rp.query.hopIndex == 0 {
			// Hop 1: collToken → intermediate. Pick best by reserveOut
			if existing, ok := hop1Pools[rp.query.intermediate]; !ok || rp.reserveOut.Cmp(existing.reserveOut) > 0 {
				hop1Pools[rp.query.intermediate] = rp
			}
		} else {
			// Hop 2: intermediate → debtToken. Pick best by reserveOut
			if existing, ok := hop2Pools[rp.query.intermediate]; !ok || rp.reserveOut.Cmp(existing.reserveOut) > 0 {
				hop2Pools[rp.query.intermediate] = rp
			}
		}
	}

	// Evaluate direct pools
	var bestRoute *SwapRoute
	for i := range directPools {
		dp := &directPools[i]
		var output *big.Int
		if dp.isV3 {
			output = simV3AmountOut(collAmount, dp.sqrtPriceX96, dp.v3Liquidity, dp.v3Fee, dp.zeroForOne)
		} else {
			output = simV2AmountOut(collAmount, dp.reserveIn, dp.reserveOut, dp.query.feeBps)
		}
		if output.Sign() <= 0 {
			continue
		}
		impactDec := decimal.NewFromBigInt(collAmount, 0).Div(decimal.NewFromBigInt(dp.reserveIn, 0))
		// Prefer direct with low impact; still consider it with high impact as fallback
		if bestRoute == nil || output.Cmp(bestRoute.TotalOutput) > 0 {
			hop := SwapHop{
				Pool:       dp.pool,
				TokenIn:    dp.query.tokenIn,
				TokenOut:   dp.query.tokenOut,
				ZeroForOne: dp.zeroForOne,
				FeeBps:     dp.query.feeBps,
				ReserveIn:  new(big.Int).Set(dp.reserveIn),
				ReserveOut: new(big.Int).Set(dp.reserveOut),
				IsV3:       dp.isV3,
				V3Fee:      dp.v3Fee,
			}
			if dp.isV3 {
				hop.SqrtPriceX96 = new(big.Int).Set(dp.sqrtPriceX96)
				hop.Liquidity = new(big.Int).Set(dp.v3Liquidity)
				hop.Tick = dp.v3Tick
			}
			bestRoute = &SwapRoute{
				Hops:        []SwapHop{hop},
				TotalOutput: output,
				IsMultiHop:  false,
			}
			// If direct has low impact, it's good enough
			if impactDec.LessThanOrEqual(maxPoolImpactPct) {
				// Still check multi-hop — might give better output
			}
		}
	}

	// Evaluate multi-hop routes
	for mid, h1 := range hop1Pools {
		h2, ok := hop2Pools[mid]
		if !ok {
			continue
		}

		var midAmount *big.Int
		if h1.isV3 {
			midAmount = simV3AmountOut(collAmount, h1.sqrtPriceX96, h1.v3Liquidity, h1.v3Fee, h1.zeroForOne)
		} else {
			midAmount = simV2AmountOut(collAmount, h1.reserveIn, h1.reserveOut, h1.query.feeBps)
		}
		if midAmount.Sign() <= 0 {
			continue
		}
		var finalOutput *big.Int
		if h2.isV3 {
			finalOutput = simV3AmountOut(midAmount, h2.sqrtPriceX96, h2.v3Liquidity, h2.v3Fee, h2.zeroForOne)
		} else {
			finalOutput = simV2AmountOut(midAmount, h2.reserveIn, h2.reserveOut, h2.query.feeBps)
		}
		if finalOutput.Sign() <= 0 {
			continue
		}

		if bestRoute == nil || finalOutput.Cmp(bestRoute.TotalOutput) > 0 {
			hop1 := SwapHop{
				Pool:       h1.pool,
				TokenIn:    h1.query.tokenIn,
				TokenOut:   h1.query.tokenOut,
				ZeroForOne: h1.zeroForOne,
				FeeBps:     h1.query.feeBps,
				ReserveIn:  new(big.Int).Set(h1.reserveIn),
				ReserveOut: new(big.Int).Set(h1.reserveOut),
				IsV3:       h1.isV3,
				V3Fee:      h1.v3Fee,
			}
			if h1.isV3 {
				hop1.SqrtPriceX96 = new(big.Int).Set(h1.sqrtPriceX96)
				hop1.Liquidity = new(big.Int).Set(h1.v3Liquidity)
				hop1.Tick = h1.v3Tick
			}
			hop2 := SwapHop{
				Pool:       h2.pool,
				TokenIn:    h2.query.tokenIn,
				TokenOut:   h2.query.tokenOut,
				ZeroForOne: h2.zeroForOne,
				FeeBps:     h2.query.feeBps,
				ReserveIn:  new(big.Int).Set(h2.reserveIn),
				ReserveOut: new(big.Int).Set(h2.reserveOut),
				IsV3:       h2.isV3,
				V3Fee:      h2.v3Fee,
			}
			if h2.isV3 {
				hop2.SqrtPriceX96 = new(big.Int).Set(h2.sqrtPriceX96)
				hop2.Liquidity = new(big.Int).Set(h2.v3Liquidity)
				hop2.Tick = h2.v3Tick
			}
			bestRoute = &SwapRoute{
				Hops:        []SwapHop{hop1, hop2},
				TotalOutput: finalOutput,
				IsMultiHop:  true,
			}
		}
	}

	if bestRoute == nil {
		return nil, fmt.Errorf("no swap route for %s → %s on %s (tried direct + %d intermediates, %d pools resolved)",
			collToken.Hex()[:10], debtToken.Hex()[:10], chain, len(intermediates), len(resolved))
	}

	return bestRoute, nil
}

// OPT-8: Warm Route Cache — findBestSwapRouteWithCache + warmRouteCacheLoop

// findBestSwapRouteWithCache first checks the warm route cache for a recent entry.
// On cache hit: pure math route selection (0 RPC). On miss: delegates to findBestSwapRouteBatched
// and populates the cache for future lookups.
func (lm *LiquidationMonitor) findBestSwapRouteWithCache(
	ctx context.Context,
	client *evm.EVMClient,
	chain string,
	collToken, debtToken common.Address,
	collAmount *big.Int,
	currentBlock uint64,
) (*SwapRoute, error) {
	if collAmount == nil || collAmount.Sign() <= 0 {
		return nil, fmt.Errorf("collateral amount is nil or zero")
	}

	// Cache staleness: 5 blocks BSC (~2.5s), 2 blocks Sonic (~1s), 3 blocks Avalanche (~6s)
	var maxAge uint64
	if chain == "bsc" {
		maxAge = 5
	} else if chain == "sonic" {
		maxAge = 2
	} else {
		maxAge = 3
	}

	cached := lm.routeCache.Get(collToken, debtToken, chain, currentBlock, maxAge)
	if cached != nil {
		// Cache hit: re-evaluate routes with cached reserves and current collAmount
		route := lm.selectBestRouteFromCache(cached, collToken, debtToken, collAmount)
		if route != nil {
			return route, nil
		}
		// All cached pools are now dry or insufficient — fall through to batched
	}

	// Cache miss or stale — do full batched lookup
	route, err := lm.findBestSwapRouteBatched(ctx, client, chain, collToken, debtToken, collAmount)
	if err != nil {
		return nil, err
	}

	// Populate cache with discovered pools for future lookups
	lm.cacheRouteResult(chain, collToken, debtToken, route, currentBlock)

	return route, nil
}

// selectBestRouteFromCache uses pure math to find the best route from cached pool data.
func (lm *LiquidationMonitor) selectBestRouteFromCache(
	cached *CachedRoute,
	collToken, debtToken common.Address,
	collAmount *big.Int,
) *SwapRoute {
	var bestRoute *SwapRoute

	// Evaluate direct pools (V2 and V3)
	for _, dp := range cached.DirectPools {
		_, _, zfo := canonicalTokenOrder(collToken, debtToken)
		var output *big.Int

		if dp.IsV3 && dp.SqrtPriceX96 != nil && dp.Liquidity != nil {
			// V3 pool: use V3 simulation
			output = simV3AmountOut(collAmount, dp.SqrtPriceX96, dp.Liquidity, dp.V3Fee, zfo)
		} else {
			// V2 pool: use V2 simulation
			if dp.Reserve0 == nil || dp.Reserve1 == nil || dp.Reserve0.Sign() <= 0 || dp.Reserve1.Sign() <= 0 {
				continue
			}
			var reserveIn, reserveOut *big.Int
			if zfo {
				reserveIn, reserveOut = dp.Reserve0, dp.Reserve1
			} else {
				reserveIn, reserveOut = dp.Reserve1, dp.Reserve0
			}
			output = simV2AmountOut(collAmount, reserveIn, reserveOut, dp.FeeBps)
		}

		if output == nil || output.Sign() <= 0 {
			continue
		}

		if bestRoute == nil || output.Cmp(bestRoute.TotalOutput) > 0 {
			hop := SwapHop{
				Pool:       dp.Pool,
				TokenIn:    collToken,
				TokenOut:   debtToken,
				ZeroForOne: zfo,
				FeeBps:     dp.FeeBps,
				IsV3:       dp.IsV3,
				V3Fee:      dp.V3Fee,
			}
			if dp.IsV3 {
				if dp.SqrtPriceX96 != nil {
					hop.SqrtPriceX96 = new(big.Int).Set(dp.SqrtPriceX96)
				}
				if dp.Liquidity != nil {
					hop.Liquidity = new(big.Int).Set(dp.Liquidity)
				}
			} else {
				if zfo {
					hop.ReserveIn = new(big.Int).Set(dp.Reserve0)
					hop.ReserveOut = new(big.Int).Set(dp.Reserve1)
				} else {
					hop.ReserveIn = new(big.Int).Set(dp.Reserve1)
					hop.ReserveOut = new(big.Int).Set(dp.Reserve0)
				}
			}
			bestRoute = &SwapRoute{
				Hops:        []SwapHop{hop},
				TotalOutput: output,
				IsMultiHop:  false,
			}
		}
	}

	// If a cached multi-hop route exists and has fresh reserves, try it too
	if cached.BestMultiHop != nil && len(cached.BestMultiHop.Hops) >= 2 {
		mh := cached.BestMultiHop
		if mh.Hops[0].ReserveIn != nil && mh.Hops[0].ReserveIn.Sign() > 0 || (mh.Hops[0].IsV3 && mh.Hops[0].SqrtPriceX96 != nil && mh.Hops[0].Liquidity != nil) {
			var midAmount *big.Int
			if mh.Hops[0].IsV3 && mh.Hops[0].SqrtPriceX96 != nil && mh.Hops[0].Liquidity != nil {
				midAmount = simV3AmountOut(collAmount, mh.Hops[0].SqrtPriceX96, mh.Hops[0].Liquidity, mh.Hops[0].V3Fee, mh.Hops[0].ZeroForOne)
			} else {
				midAmount = simV2AmountOut(collAmount, mh.Hops[0].ReserveIn, mh.Hops[0].ReserveOut, mh.Hops[0].FeeBps)
			}
			if midAmount.Sign() > 0 {
				var finalOutput *big.Int
				if mh.Hops[1].IsV3 && mh.Hops[1].SqrtPriceX96 != nil && mh.Hops[1].Liquidity != nil {
					finalOutput = simV3AmountOut(midAmount, mh.Hops[1].SqrtPriceX96, mh.Hops[1].Liquidity, mh.Hops[1].V3Fee, mh.Hops[1].ZeroForOne)
				} else {
					finalOutput = simV2AmountOut(midAmount, mh.Hops[1].ReserveIn, mh.Hops[1].ReserveOut, mh.Hops[1].FeeBps)
				}
				if finalOutput.Sign() > 0 && (bestRoute == nil || finalOutput.Cmp(bestRoute.TotalOutput) > 0) {
					// Deep copy hops to avoid race with concurrent cache refresh
					hopsCopy := make([]SwapHop, len(mh.Hops))
					for hi, h := range mh.Hops {
						hopsCopy[hi] = h
						if h.ReserveIn != nil {
							hopsCopy[hi].ReserveIn = new(big.Int).Set(h.ReserveIn)
						}
						if h.ReserveOut != nil {
							hopsCopy[hi].ReserveOut = new(big.Int).Set(h.ReserveOut)
						}
						if h.SqrtPriceX96 != nil {
							hopsCopy[hi].SqrtPriceX96 = new(big.Int).Set(h.SqrtPriceX96)
						}
						if h.Liquidity != nil {
							hopsCopy[hi].Liquidity = new(big.Int).Set(h.Liquidity)
						}
					}
					bestRoute = &SwapRoute{
						Hops:        hopsCopy,
						TotalOutput: finalOutput,
						IsMultiHop:  true,
					}
				}
			}
		}
	}

	return bestRoute
}

// cacheRouteResult stores a successfully discovered route into the warm cache.
func (lm *LiquidationMonitor) cacheRouteResult(chain string, collToken, debtToken common.Address, route *SwapRoute, blockNum uint64) {
	entry := &CachedRoute{
		LastRefreshedBlock: blockNum,
		LastRefreshedAt:    time.Now(),
	}

	if route.IsMultiHop {
		// Store multi-hop as the best known multi-hop route
		entry.BestMultiHop = route
	} else if len(route.Hops) == 1 {
		hop := route.Hops[0]
		cp := CachedPool{
			Pool:       hop.Pool,
			FeeBps:     hop.FeeBps,
			IsV3:       hop.IsV3,
			V3Fee:      hop.V3Fee,
			ZeroForOne: hop.ZeroForOne,
		}
		if hop.IsV3 {
			if hop.SqrtPriceX96 != nil {
				cp.SqrtPriceX96 = new(big.Int).Set(hop.SqrtPriceX96)
			}
			if hop.Liquidity != nil {
				cp.Liquidity = new(big.Int).Set(hop.Liquidity)
			}
		} else {
			// Store reserves in canonical order (r0 < r1 by token address)
			if hop.ZeroForOne {
				cp.Reserve0 = new(big.Int).Set(hop.ReserveIn)
				cp.Reserve1 = new(big.Int).Set(hop.ReserveOut)
			} else {
				cp.Reserve0 = new(big.Int).Set(hop.ReserveOut)
				cp.Reserve1 = new(big.Int).Set(hop.ReserveIn)
			}
		}
		entry.DirectPools = []CachedPool{cp}
	}

	lm.routeCache.Set(collToken, debtToken, chain, entry)
}

// warmRouteCacheLoop periodically refreshes reserves for all cached pools via a single Multicall3.
// Runs every 5 blocks BSC / 3 blocks Avalanche. This keeps the cache warm so findBestSwapRouteWithCache
// gets 0-RPC cache hits for known token pairs.
func (lm *LiquidationMonitor) warmRouteCacheLoop(chain string) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("[LIQUIDATION] warmRouteCacheLoop panic",
				logger.String("chain", chain),
				logger.Any("panic", r),
			)
		}
	}()

	client, hasClient := lm.getChainClient(chain)
	if !hasClient {
		return
	}

	// Block interval for refresh
	var refreshInterval uint64
	if chain == "bsc" {
		refreshInterval = 5 // ~2.5s
	} else if chain == "sonic" {
		refreshInterval = 2 // ~1s
	} else {
		refreshInterval = 3 // ~6s
	}

	var lastRefreshedBlock uint64
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-lm.ctx.Done():
			return
		case <-ticker.C:
		}

		// Get current block from gas cache (already tracked by refreshGasPriceLoop)
		currentBlock := lm.gasCache.getBlock(chain)
		if currentBlock == 0 || currentBlock-lastRefreshedBlock < refreshInterval {
			continue
		}

		poolInfos := lm.routeCache.AllPoolAddressesWithType(chain)
		if len(poolInfos) == 0 {
			continue
		}

		// Build Multicall3: V2 pools get getReserves(), V3 pools get slot0() + liquidity()
		var calls []evm.Multicall3Call
		type callMeta struct {
			pool common.Address
			isV3 bool
			// For V3: index of slot0 call and liquidity call in calls slice
			slot0Idx int
			liqIdx   int
			// For V2: index of getReserves call
			resIdx int
		}
		metas := make([]callMeta, 0, len(poolInfos))

		for _, pi := range poolInfos {
			if pi.IsV3 {
				slot0Data := make([]byte, 4)
				copy(slot0Data, liqSelectorSlot0)
				slot0Idx := len(calls)
				calls = append(calls, evm.Multicall3Call{Target: pi.Pool, AllowFailure: true, CallData: slot0Data})

				liqData := make([]byte, 4)
				copy(liqData, liqSelectorV3Liq)
				liqIdx := len(calls)
				calls = append(calls, evm.Multicall3Call{Target: pi.Pool, AllowFailure: true, CallData: liqData})

				metas = append(metas, callMeta{pool: pi.Pool, isV3: true, slot0Idx: slot0Idx, liqIdx: liqIdx})
			} else {
				resData := make([]byte, 4)
				copy(resData, liqSelectorGetReserves)
				resIdx := len(calls)
				calls = append(calls, evm.Multicall3Call{Target: pi.Pool, AllowFailure: true, CallData: resData})

				metas = append(metas, callMeta{pool: pi.Pool, isV3: false, resIdx: resIdx})
			}
		}

		ctx, cancel := context.WithTimeout(lm.ctx, 3*time.Second)
		results, err := evm.Multicall3Aggregate(ctx, client, calls, 200)
		cancel()

		if err != nil {
			logger.Warn("[LIQUIDATION] warmRouteCacheLoop Multicall3 failed",
				logger.String("chain", chain),
				logger.String("error", err.Error()),
			)
			continue
		}

		// Build pool→reserves map (V2) and pool→slot0/liq map (V3)
		type v2Data struct{ r0, r1 *big.Int }
		type v3Data struct {
			sqrtPriceX96 *big.Int
			tick         int32
			liquidity    *big.Int
		}
		v2Map := make(map[common.Address]v2Data, len(metas))
		v3Map := make(map[common.Address]v3Data, len(metas))

		for _, m := range metas {
			if m.isV3 {
				if m.slot0Idx < len(results) && results[m.slot0Idx].Success && len(results[m.slot0Idx].ReturnData) >= 64 &&
					m.liqIdx < len(results) && results[m.liqIdx].Success && len(results[m.liqIdx].ReturnData) >= 32 {
					sqrtP := new(big.Int).SetBytes(results[m.slot0Idx].ReturnData[0:32])
					tickBig := new(big.Int).SetBytes(results[m.slot0Idx].ReturnData[32:64])
					liq := new(big.Int).SetBytes(results[m.liqIdx].ReturnData[0:32])
					if sqrtP.Sign() > 0 && liq.Sign() > 0 {
						tick := int32(tickBig.Int64())
						v3Map[m.pool] = v3Data{sqrtPriceX96: sqrtP, tick: tick, liquidity: liq}
					}
				}
			} else {
				if m.resIdx < len(results) && results[m.resIdx].Success && len(results[m.resIdx].ReturnData) >= 64 {
					r0 := new(big.Int).SetBytes(results[m.resIdx].ReturnData[0:32])
					r1 := new(big.Int).SetBytes(results[m.resIdx].ReturnData[32:64])
					if r0.Sign() > 0 && r1.Sign() > 0 {
						v2Map[m.pool] = v2Data{r0: r0, r1: r1}
					}
				}
			}
		}

		// Update all cached routes with fresh data (deep copy before mutation)
		poolAddrs := make([]common.Address, 0, len(poolInfos))
		for _, pi := range poolInfos {
			poolAddrs = append(poolAddrs, pi.Pool)
		}
		pairKeys := lm.routeCache.AllPairKeys(chain)
		for _, key := range pairKeys {
			entry := lm.routeCache.Get(key.tokenA, key.tokenB, chain, currentBlock, 9999) // get regardless of age
			if entry == nil {
				continue
			}

			// Deep copy entry before mutation to avoid races with concurrent readers
			entryCopy := *entry
			dpCopy := make([]CachedPool, len(entry.DirectPools))
			copy(dpCopy, entry.DirectPools)
			entryCopy.DirectPools = dpCopy

			updated := false

			// Update direct pool data
			for i := range entryCopy.DirectPools {
				dp := &entryCopy.DirectPools[i]
				if dp.IsV3 {
					if d, ok := v3Map[dp.Pool]; ok {
						dp.SqrtPriceX96 = d.sqrtPriceX96
						dp.Liquidity = d.liquidity
						updated = true
					}
				} else {
					if d, ok := v2Map[dp.Pool]; ok {
						dp.Reserve0 = d.r0
						dp.Reserve1 = d.r1
						updated = true
					}
				}
			}

			// Update multi-hop pool data (deep copy hops)
			if entry.BestMultiHop != nil {
				mhCopy := *entry.BestMultiHop
				hopsCopy := make([]SwapHop, len(entry.BestMultiHop.Hops))
				copy(hopsCopy, entry.BestMultiHop.Hops)
				mhCopy.Hops = hopsCopy
				entryCopy.BestMultiHop = &mhCopy

				for i := range hopsCopy {
					h := &hopsCopy[i]
					if h.IsV3 {
						if d, ok := v3Map[h.Pool]; ok {
							h.SqrtPriceX96 = d.sqrtPriceX96
							h.Liquidity = d.liquidity
							h.Tick = d.tick
							updated = true
						}
					} else if d, ok := v2Map[h.Pool]; ok {
						_, _, zfo := canonicalTokenOrder(h.TokenIn, h.TokenOut)
						if zfo {
							h.ReserveIn = d.r0
							h.ReserveOut = d.r1
						} else {
							h.ReserveIn = d.r1
							h.ReserveOut = d.r0
						}
						updated = true
					}
				}
			}

			if updated {
				entryCopy.LastRefreshedBlock = currentBlock
				entryCopy.LastRefreshedAt = time.Now()
				lm.routeCache.Set(key.tokenA, key.tokenB, chain, &entryCopy)
			}
		}

		lastRefreshedBlock = currentBlock
		logger.Debug("[LIQUIDATION] route cache refreshed",
			logger.String("chain", chain),
			logger.Int("pools", len(poolInfos)),
			logger.Int("v2_updated", len(v2Map)),
			logger.Int("v3_updated", len(v3Map)),
			logger.Uint64("block", currentBlock),
		)
	}
}

// liqProtocolID returns the Solidity enum value for a lending protocol.
func liqProtocolID(p LendingProtocol) uint8 {
	switch p {
	case ProtocolVenus:
		return LiqProtocolVenus
	case ProtocolAaveV3, ProtocolAaveV3BSC, ProtocolAaveV3OfficialBSC, ProtocolAaveV3Sonic:
		return LiqProtocolAaveV3
	case ProtocolBenqi, ProtocolBankerJoe:
		return LiqProtocolBenqi // Same Compound-style liquidation interface
	case ProtocolSiloV2Sonic:
		return LiqProtocolSiloV2
	default:
		return 0
	}
}
