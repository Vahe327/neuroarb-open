package mev

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"

	"neuroarb/internal/benchmark"
	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/executor"
	"neuroarb/pkg/logger"
)

// MEV EXECUTOR - CEX-DEX Arbitrage Orchestrator
//
// Ties together:
//   1. BinanceFeed   - real-time CEX price stream via WebSocket
//   2. CEXDEXDetector - compares CEX prices with on-chain DEX reserves
//   3. ArbitrumFlashBot contract - atomic on-chain execution
//
// Flow: Binance price update -> detect spread -> simulate route (free eth_call)
//       -> if profitable after gas: send executeWithCheck tx
//
// All monetary values use decimal.Decimal . On-chain amounts use *big.Int.

// MEVConfig holds configuration for the MEV module.
type MEVConfig struct {
	Enabled           bool
	MinSpreadPct      decimal.Decimal
	MinProfitUSD      decimal.Decimal
	MaxSpreadPct      decimal.Decimal
	CooldownMs        int
	CircuitBreakerMax int32
	BinanceSymbols    []string
}

// MEVExecutor orchestrates the CEX-DEX MEV strategy for Arbitrum.
// It connects Binance price feed -> spread detector -> on-chain execution.
type MEVExecutor struct {
	// Components
	feed     *BinanceFeed
	detector *CEXDEXDetector
	cexStore *CEXPriceStore
	poolData PoolDataProvider
	stats    *MEVStats

	// On-chain execution
	evmClient    *evm.EVMClient
	contractAddr common.Address
	contractABI  abi.ABI
	walletAddr   common.Address

	// Dedup with DEX-DEX arb
	executingPools  sync.Map             // poolIndex(uint64) -> struct{} (currently executing)
	lastExecution   map[uint64]time.Time // poolIndex -> last execution time
	lastExecutionMu sync.RWMutex
	cooldownPeriod  time.Duration

	// Circuit breaker
	consecutiveFailures atomic.Int32
	circuitBreakerMax   int32
	circuitBreakerPause time.Duration
	circuitOpen         atomic.Bool
	circuitOpenUntil    atomic.Int64 // unix nano

	// Notification channel from BinanceFeed
	updateCh chan struct{}

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool

	// Benchmark timing
	benchTracker *benchmark.Tracker

	// ETH price for gas cost estimation
	ethPriceUSD decimal.Decimal
	ethPriceMu  sync.RWMutex
}

// NewMEVExecutor creates a new CEX-DEX MEV executor.
func NewMEVExecutor(
	cfg MEVConfig,
	evmClient *evm.EVMClient,
	contractAddrHex string,
	poolData PoolDataProvider,
	tokenMappings ...[]*TokenMapping,
) (*MEVExecutor, error) {
	if evmClient == nil {
		return nil, fmt.Errorf("MEV executor: evmClient is nil")
	}

	contractAddr := common.HexToAddress(contractAddrHex)

	// Parse ABI from the executor package constant
	parsedABI, err := abi.JSON(strings.NewReader(executor.ArbitrumFlashBotABI))
	if err != nil {
		return nil, fmt.Errorf("MEV executor: parse ABI: %w", err)
	}

	wallet := evmClient.GetWallet()
	if wallet == nil {
		return nil, fmt.Errorf("MEV executor: no wallet configured")
	}

	// Defaults
	cooldown := time.Duration(cfg.CooldownMs) * time.Millisecond
	if cooldown == 0 {
		cooldown = 2 * time.Second
	}

	cbMax := cfg.CircuitBreakerMax
	if cbMax == 0 {
		cbMax = 5
	}

	symbols := cfg.BinanceSymbols
	if len(symbols) == 0 {
		symbols = []string{"ethusdt", "btcusdt", "arbusdt", "linkusdt", "gmxusdt"}
	}

	cexStore := NewCEXPriceStore()
	updateCh := make(chan struct{}, 1)

	feed := NewBinanceFeed(cexStore, symbols, updateCh)

	// Use custom token mappings if provided, otherwise default to Arbitrum
	mappings := DefaultTokenMappings()
	if len(tokenMappings) > 0 && len(tokenMappings[0]) > 0 {
		mappings = tokenMappings[0]
	}

	detector := NewCEXDEXDetector(cexStore, poolData, mappings, DetectorConfig{
		MinSpreadPct: cfg.MinSpreadPct,
		MinProfitUSD: cfg.MinProfitUSD,
		MaxSpreadPct: cfg.MaxSpreadPct,
	})

	return &MEVExecutor{
		feed:                feed,
		detector:            detector,
		cexStore:            cexStore,
		poolData:            poolData,
		stats:               &MEVStats{},
		evmClient:           evmClient,
		contractAddr:        contractAddr,
		contractABI:         parsedABI,
		walletAddr:          wallet.Address(),
		lastExecution:       make(map[uint64]time.Time),
		cooldownPeriod:      cooldown,
		circuitBreakerMax:   cbMax,
		circuitBreakerPause: 30 * time.Second,
		updateCh:            updateCh,
		ethPriceUSD:         decimal.Zero, // Will be set from CEX feed; zero until real price arrives
	}, nil
}

// Start begins the MEV executor: connects to Binance and starts detection loop.
func (m *MEVExecutor) Start(ctx context.Context) error {
	if m.running.Swap(true) {
		return fmt.Errorf("MEV executor already running")
	}

	m.ctx, m.cancel = context.WithCancel(ctx)

	// Build pool index for detector
	m.detector.BuildPoolIndex()

	// Start Binance feed
	if err := m.feed.Start(m.ctx); err != nil {
		m.running.Store(false)
		return fmt.Errorf("start binance feed: %w", err)
	}

	// Start detection loop + ETH price updater
	m.wg.Add(2)
	go m.detectionLoop()
	go m.priceUpdateLoop()

	logger.Info("MEV executor started",
		logger.String("contract", m.contractAddr.Hex()),
		logger.String("wallet", m.walletAddr.Hex()),
		logger.String("min_spread_pct", m.detector.minSpreadPct.String()),
		logger.String("min_profit_usd", m.detector.minProfitUSD.String()),
	)

	return nil
}

// Stop gracefully shuts down the MEV executor.
func (m *MEVExecutor) Stop() {
	if !m.running.Swap(false) {
		return
	}
	m.cancel()
	m.feed.Stop()
	m.wg.Wait()

	profitUSD, gasCostUSD, _ := m.stats.GetSnapshot()
	logger.Info("MEV executor stopped",
		logger.String("total_profit_usd", profitUSD.String()),
		logger.String("total_gas_cost_usd", gasCostUSD.String()),
		logger.String("executions_succeeded", fmt.Sprintf("%d", m.stats.ExecutionsSucceeded.Load())),
		logger.String("executions_failed", fmt.Sprintf("%d", m.stats.ExecutionsFailed.Load())),
	)
}

// GetStats returns the MEV stats struct (fields are atomic/mutex-protected).
func (m *MEVExecutor) GetStats() *MEVStats {
	return m.stats
}

// IsRunning returns true if the executor is active.
func (m *MEVExecutor) IsRunning() bool {
	return m.running.Load()
}

// SetBenchmarkTracker sets the benchmark tracker for timing instrumentation.
func (m *MEVExecutor) SetBenchmarkTracker(t *benchmark.Tracker) {
	m.benchTracker = t
}

// Detection Loop

// detectionLoop is the main goroutine that reacts to CEX price updates.
func (m *MEVExecutor) detectionLoop() {
	defer m.wg.Done()

	// Throttle detection to max 10 per second (every 100ms)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.updateCh:
			// CEX price updated, wait for throttle tick
			select {
			case <-ticker.C:
			case <-m.ctx.Done():
				return
			}

			m.runDetectionCycle()
		}
	}
}

// priceUpdateLoop periodically updates the ETH price from CEX store and gas price from EVM client.
func (m *MEVExecutor) priceUpdateLoop() {
	defer m.wg.Done()

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			if cexPrice, ok := m.cexStore.Get("ETHUSDT"); ok {
				m.ethPriceMu.Lock()
				m.ethPriceUSD = cexPrice.Price
				m.ethPriceMu.Unlock()
			}

			// Update gas price from EVM client for accurate profit calculations
			gasPriceCtx, gasPriceCancel := context.WithTimeout(m.ctx, 5*time.Second)
			gasPrice, err := m.evmClient.GetGasPrice(gasPriceCtx)
			gasPriceCancel()
			if err != nil {
				logger.Debug("MEV: failed to update gas price for detector",
					logger.Err(err),
				)
			} else if gasPrice != nil {
				m.detector.SetGasPriceWei(decimal.NewFromBigInt(gasPrice, 0))
			}
		}
	}
}

// runDetectionCycle performs one detection + execution attempt.
func (m *MEVExecutor) runDetectionCycle() {
	var bm benchmark.CycleMeasurement
	bm.Source = "cex_dex"
	bm.BlockReceived = time.Now() // CEX update triggered this cycle

	// Check circuit breaker
	if m.circuitOpen.Load() {
		if time.Now().UnixNano() < m.circuitOpenUntil.Load() {
			return
		}
		m.circuitOpen.Store(false)
		m.consecutiveFailures.Store(0)
		logger.Info("MEV circuit breaker closed")
	}

	// Detect spreads
	bm.ScanStart = time.Now()
	spreads := m.detector.DetectSpreads()
	bm.ScanEnd = time.Now()
	bm.ScanPools = len(spreads)

	if len(spreads) == 0 {
		if m.benchTracker != nil {
			m.benchTracker.Record(bm)
		}
		return
	}

	m.stats.SpreadsDetected.Add(uint64(len(spreads)))

	// Grab latest CEX event time for latency tracking
	// Pick the most recent event time from the store
	if cexPrice, ok := m.cexStore.Get("ETHUSDT"); ok {
		bm.CEXEventTimeMs = cexPrice.EventTimeMs
	}

	// Log significant spreads
	onePercent := decimal.NewFromInt(1)
	for _, s := range spreads {
		if s.SpreadPct.Abs().GreaterThan(onePercent) {
			logger.Info("CEX-DEX spread detected",
				logger.String("token", s.Mapping.BaseSymbol),
				logger.String("cex_price", s.CEXPrice.StringFixed(4)),
				logger.String("dex_price", s.DEXPrice.StringFixed(4)),
				logger.String("spread_pct", s.SpreadPct.StringFixed(4)),
				logger.String("pool_index", fmt.Sprintf("%d", s.PoolIndex)),
			)
		}
	}

	// Find best opportunity — only if ETH price has been set from CEX feed
	m.ethPriceMu.RLock()
	ethPrice := m.ethPriceUSD
	m.ethPriceMu.RUnlock()

	if ethPrice.IsZero() {
		logger.Debug("MEV: skipping detection cycle, ETH price not yet available from CEX feed")
		if m.benchTracker != nil {
			m.benchTracker.Record(bm)
		}
		return
	}

	// Verify CEX feed is actively providing ETHUSDT data (not just stale)
	if _, ok := m.cexStore.Get("ETHUSDT"); !ok {
		logger.Warn("MEV: skipping detection cycle, no ETHUSDT price from CEX feed")
		if m.benchTracker != nil {
			m.benchTracker.Record(bm)
		}
		return
	}

	bm.RouteStart = time.Now()
	opp := m.detector.FindBestOpportunity(spreads, ethPrice)
	bm.RouteEnd = time.Now()

	if opp == nil {
		bm.ProfitableFound = 0
		if m.benchTracker != nil {
			m.benchTracker.Record(bm)
		}
		return
	}

	bm.ProfitableFound = 1
	m.stats.OpportunitiesFound.Add(1)
	m.stats.LastOpportunity.Store(time.Now().UnixNano())

	logger.Info("MEV opportunity found",
		logger.String("id", opp.ID),
		logger.String("route", opp.Route),
		logger.String("expected_profit", opp.ExpectedProfit.StringFixed(4)),
		logger.String("spread_pct", opp.Spread.SpreadPct.StringFixed(4)),
		logger.String("gas_cost_usd", opp.GasCostUSD.StringFixed(4)),
	)

	// Execute (timing is captured inside executeOpportunity and merged into bm)
	if err := m.executeOpportunityBenchmarked(opp, &bm); err != nil {
		logger.Warn("MEV execution failed",
			logger.String("id", opp.ID),
			logger.Err(err),
		)
	}

	if m.benchTracker != nil {
		m.benchTracker.Record(bm)
	}
}

// Execution Pipeline

// executeOpportunityBenchmarked wraps executeOpportunity with benchmark timing.
// It fills in the sim/tx timing fields in the provided CycleMeasurement.
func (m *MEVExecutor) executeOpportunityBenchmarked(opp *MEVOpportunity, bm *benchmark.CycleMeasurement) error {
	// Dedup check: are any pools currently being executed?
	for _, step := range opp.Steps {
		poolIdx := step.PoolIndex.Uint64()
		if _, executing := m.executingPools.Load(poolIdx); executing {
			return fmt.Errorf("pool %d already executing", poolIdx)
		}
	}

	// Cooldown check
	m.lastExecutionMu.RLock()
	for _, step := range opp.Steps {
		poolIdx := step.PoolIndex.Uint64()
		if lastExec, ok := m.lastExecution[poolIdx]; ok {
			if time.Since(lastExec) < m.cooldownPeriod {
				m.lastExecutionMu.RUnlock()
				return fmt.Errorf("pool %d in cooldown", poolIdx)
			}
		}
	}
	m.lastExecutionMu.RUnlock()

	// Mark pools as executing (dedup guard)
	for _, step := range opp.Steps {
		m.executingPools.Store(step.PoolIndex.Uint64(), struct{}{})
	}
	defer func() {
		for _, step := range opp.Steps {
			m.executingPools.Delete(step.PoolIndex.Uint64())
		}
	}()

	m.stats.ExecutionsAttempted.Add(1)

	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
	defer cancel()

	// Step 1: Simulate route (free eth_call)
	bm.SimStart = time.Now()
	simOutput, err := m.simulateRoute(ctx, opp)
	bm.SimEnd = time.Now()
	if err != nil {
		bm.SimOK = false
		m.stats.SimulationsFailed.Add(1)
		m.handleFailure()
		return fmt.Errorf("simulation failed: %w", err)
	}

	// Check simulation confirms profit
	if simOutput.Cmp(opp.FlashAmount) <= 0 {
		bm.SimOK = false
		return fmt.Errorf("simulation shows no profit: output=%s, flash=%s",
			simOutput.String(), opp.FlashAmount.String())
	}

	bm.SimOK = true
	simProfit := new(big.Int).Sub(simOutput, opp.FlashAmount)
	logger.Info("MEV simulation confirmed profit",
		logger.String("id", opp.ID),
		logger.String("sim_output", simOutput.String()),
		logger.String("sim_profit_raw", simProfit.String()),
	)

	// Step 2: Execute real transaction
	bm.TxSendStart = time.Now()
	txHash, profit, err := m.executeOnChain(ctx, opp)
	bm.TxSendEnd = time.Now()
	if err != nil {
		bm.TxSuccess = false
		m.stats.ExecutionsFailed.Add(1)
		m.handleFailure()
		return fmt.Errorf("execution failed: %w", err)
	}

	bm.TxConfirmed = time.Now()
	bm.TxSuccess = true

	// Success!
	m.consecutiveFailures.Store(0)
	m.stats.ExecutionsSucceeded.Add(1)
	m.stats.LastExecution.Store(time.Now().UnixNano())

	// Calculate profit in USD using quote token decimals
	profitDec := decimal.NewFromBigInt(profit, 0)
	quoteDec := decimal.New(1, int32(opp.Spread.Mapping.QuoteDecimals))
	profitUSD := profitDec.Div(quoteDec)

	m.stats.AddProfit(profitUSD, opp.GasCostUSD)

	// Record cooldown
	m.lastExecutionMu.Lock()
	for _, step := range opp.Steps {
		m.lastExecution[step.PoolIndex.Uint64()] = time.Now()
	}
	m.lastExecutionMu.Unlock()

	logger.Info("MEV execution SUCCESS",
		logger.String("id", opp.ID),
		logger.String("tx_hash", txHash.Hex()),
		logger.String("profit_usd", profitUSD.StringFixed(4)),
		logger.String("route", opp.Route),
	)

	return nil
}

// executeOpportunity delegates to executeOpportunityBenchmarked with a no-op measurement.
// Kept for API compatibility; the benchmarked variant is the primary entry point.
func (m *MEVExecutor) executeOpportunity(opp *MEVOpportunity) error {
	bm := &benchmark.CycleMeasurement{}
	return m.executeOpportunityBenchmarked(opp, bm)
}

// Contract Interaction

// simulateRoute calls simulateRoute on the contract via eth_call (free, no gas cost).
// ABI: simulateRoute(SwapStep[] steps, uint256 startAmount) view returns (uint256)
func (m *MEVExecutor) simulateRoute(ctx context.Context, opp *MEVOpportunity) (*big.Int, error) {
	// Build ABI-compatible swap step structs (matches ArbitrumFlashBot.sol struct SwapStep)
	type abiSwapStep struct {
		PoolIndex    *big.Int `abi:"poolIndex"`
		ZeroForOne   bool     `abi:"zeroForOne"`
		AmountOutMin *big.Int `abi:"amountOutMin"`
	}

	abiSteps := make([]abiSwapStep, len(opp.Steps))
	for i, s := range opp.Steps {
		abiSteps[i] = abiSwapStep{
			PoolIndex:    safeBigInt(s.PoolIndex),
			ZeroForOne:   s.ZeroForOne,
			AmountOutMin: safeBigInt(s.AmountOutMin),
		}
	}

	callData, err := m.contractABI.Pack("simulateRoute", abiSteps, safeBigInt(opp.FlashAmount))
	if err != nil {
		return nil, fmt.Errorf("pack simulateRoute: %w", err)
	}

	result, err := m.evmClient.CallContract(ctx, ethereum.CallMsg{
		To:   &m.contractAddr,
		Data: callData,
		Gas:  5_000_000, // simulation may need substantial gas for multi-hop
	})
	if err != nil {
		return nil, fmt.Errorf("call simulateRoute: %w", err)
	}

	outputs, err := m.contractABI.Methods["simulateRoute"].Outputs.Unpack(result)
	if err != nil {
		return nil, fmt.Errorf("unpack simulateRoute: %w", err)
	}

	if len(outputs) == 0 {
		return nil, fmt.Errorf("simulateRoute returned no outputs")
	}

	output, ok := outputs[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("simulateRoute output type assertion failed: got %T", outputs[0])
	}

	return output, nil
}

// executeOnChain builds, signs, and sends the real executeWithCheck transaction.
// ABI: executeWithCheck(ArbParams params) returns (uint256 profit)
// Returns the tx hash, profit from the TradeExecuted event, and any error.
func (m *MEVExecutor) executeOnChain(ctx context.Context, opp *MEVOpportunity) (common.Hash, *big.Int, error) {
	wallet := m.evmClient.GetWallet()
	if wallet == nil {
		return common.Hash{}, nil, fmt.Errorf("MEV wallet not configured")
	}

	// Build ABI-encoded call to executeWithCheck(ArbParams)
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

	abiSteps := make([]abiSwapStep, len(opp.Steps))
	for i, s := range opp.Steps {
		abiSteps[i] = abiSwapStep{
			PoolIndex:    safeBigInt(s.PoolIndex),
			ZeroForOne:   s.ZeroForOne,
			AmountOutMin: safeBigInt(s.AmountOutMin),
		}
	}

	// Calculate minimum on-chain profit that covers gas cost with 1.5x safety margin
	// This prevents executing trades that are profitable on paper but lose money after gas
	minProfitWei := big.NewInt(1) // absolute floor: 1 wei
	m.ethPriceMu.RLock()
	currentETHPrice := m.ethPriceUSD
	m.ethPriceMu.RUnlock()

	if opp.GasCostUSD.IsPositive() && currentETHPrice.IsPositive() {
		// Convert gas cost USD to quote token units (USDC = 6 decimals)
		// minProfit = gasCostUSD * 1.5 * 10^quoteDecimals
		quoteDecimals := int32(6) // USDC default
		if opp.Spread != nil && opp.Spread.Mapping != nil {
			quoteDecimals = int32(opp.Spread.Mapping.QuoteDecimals)
		}
		safetyMultiplier := decimal.RequireFromString("1.5")
		minProfitDec := opp.GasCostUSD.Mul(safetyMultiplier).Mul(decimal.New(1, quoteDecimals))
		minProfitBig := minProfitDec.Truncate(0).BigInt()
		if minProfitBig.Sign() > 0 {
			minProfitWei = minProfitBig
		}
	}

	params := abiArbParams{
		FlashToken:  opp.FlashToken,
		FlashAmount: safeBigInt(opp.FlashAmount),
		Steps:       abiSteps,
		MinProfit:   minProfitWei,
		Deadline:    big.NewInt(time.Now().Unix() + 60), // 60 second deadline
	}

	callData, err := m.contractABI.Pack("executeWithCheck", params)
	if err != nil {
		return common.Hash{}, nil, fmt.Errorf("pack executeWithCheck: %w", err)
	}

	// Estimate gas (with retry on rate limit)
	callMsg := ethereum.CallMsg{
		From: wallet.Address(),
		To:   &m.contractAddr,
		Data: callData,
	}

	var gasLimit uint64
	for attempt := 0; attempt < 3; attempt++ {
		estimateCtx, estimateCancel := context.WithTimeout(ctx, 10*time.Second)
		gasLimit, err = m.evmClient.EstimateGas(estimateCtx, callMsg)
		estimateCancel()

		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "429") || attempt == 2 {
			return common.Hash{}, nil, fmt.Errorf("estimateGas executeWithCheck failed (tx would revert): %w", err)
		}

		logger.Warn("MEV estimateGas rate limited, retrying",
			logger.Int("attempt", attempt+1),
		)
		timer := time.NewTimer(time.Duration(attempt+1) * 2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return common.Hash{}, nil, ctx.Err()
		case <-timer.C:
		}
	}

	// EVMClient.EstimateGas already adds 20% buffer, add extra for flash loan complexity
	gasLimit = gasLimit + gasLimit*10/100 // Additional 10% (total ~32% over estimate)

	const minGasLimit = uint64(500_000)
	const maxGasLimit = uint64(10_000_000)
	if gasLimit < minGasLimit {
		gasLimit = minGasLimit
	}
	if gasLimit > maxGasLimit {
		gasLimit = maxGasLimit
	}

	// Get gas price
	gasPriceCtx, gasPriceCancel := context.WithTimeout(ctx, 10*time.Second)
	gasPrice, err := m.evmClient.GetGasPrice(gasPriceCtx)
	gasPriceCancel()
	if err != nil {
		return common.Hash{}, nil, fmt.Errorf("get gas price for executeWithCheck: %w", err)
	}

	// Get nonce
	nonceCtx, nonceCancel := context.WithTimeout(ctx, 10*time.Second)
	nonce, err := m.evmClient.GetPendingNonce(nonceCtx, wallet.Address())
	nonceCancel()
	if err != nil {
		return common.Hash{}, nil, fmt.Errorf("get nonce for executeWithCheck: %w", err)
	}

	// Build and sign transaction -- prefer EIP-1559 on Arbitrum
	var signedTx *types.Transaction
	baseFeeCtx, baseFeeCancel := context.WithTimeout(ctx, 5*time.Second)
	baseFee, baseFeeErr := m.evmClient.GetBaseFee(baseFeeCtx)
	baseFeeCancel()

	if baseFeeErr == nil && baseFee != nil {
		// EIP-1559 transaction (preferred for Arbitrum)
		gasTipCtx, gasTipCancel := context.WithTimeout(ctx, 5*time.Second)
		gasTip, gasTipErr := m.evmClient.GetGasTipCap(gasTipCtx)
		gasTipCancel()

		if gasTipErr != nil || gasTip == nil {
			gasTip = big.NewInt(100_000_000) // 0.1 gwei fallback
		}

		gasFeeCap := new(big.Int).Add(baseFee, gasTip)
		gasFeeCap = new(big.Int).Mul(gasFeeCap, big.NewInt(2)) // 2x for safety

		signedTx, err = wallet.BuildAndSignEIP1559Transaction(
			nonce,
			m.contractAddr,
			big.NewInt(0), // No ETH value
			gasLimit,
			gasTip,
			gasFeeCap,
			callData,
		)
		if err != nil {
			return common.Hash{}, nil, fmt.Errorf("sign EIP-1559 tx: %w", err)
		}
	} else {
		// Legacy transaction fallback
		signedTx, err = wallet.BuildAndSignTransaction(
			nonce,
			m.contractAddr,
			big.NewInt(0),
			gasLimit,
			gasPrice,
			callData,
		)
		if err != nil {
			return common.Hash{}, nil, fmt.Errorf("sign legacy tx: %w", err)
		}
	}

	// Send transaction — prefer private RPC to avoid frontrunning
	var txHash common.Hash
	chain := m.evmClient.GetChainName()
	if privateEndpoint, privErr := executor.GetPrivateRPCEndpoint(chain); privErr == nil {
		txHash, err = m.evmClient.SendTransactionViaEndpoint(ctx, signedTx, privateEndpoint)
		if err != nil {
			logger.Warn("MEV: failed to send via private RPC, falling back to standard send",
				logger.String("chain", chain),
				logger.Err(err),
			)
			// Fallback to standard send (sequencer -> RPC pool)
			txHash, err = m.evmClient.SendTransaction(ctx, signedTx)
			if err != nil {
				return common.Hash{}, nil, fmt.Errorf("send executeWithCheck tx: %w", err)
			}
		}
	} else {
		txHash, err = m.evmClient.SendTransaction(ctx, signedTx)
		if err != nil {
			return common.Hash{}, nil, fmt.Errorf("send executeWithCheck tx: %w", err)
		}
	}

	logger.Info("MEV tx sent",
		logger.String("tx_hash", txHash.Hex()),
		logger.Uint64("nonce", nonce),
		logger.Uint64("gas_limit", gasLimit),
	)

	// Wait for receipt
	receipt, err := m.evmClient.WaitForReceipt(ctx, txHash, 60*time.Second)
	if err != nil {
		return txHash, nil, fmt.Errorf("executeWithCheck tx not confirmed: %w", err)
	}

	if receipt.Status == 0 {
		return txHash, nil, fmt.Errorf("executeWithCheck tx reverted (block %d, gas used %d)",
			receipt.BlockNumber.Uint64(), receipt.GasUsed)
	}

	// Parse TradeExecuted event from receipt logs
	profit, parseErr := m.parseTradeExecutedEvent(receipt)
	if parseErr != nil {
		logger.Warn("Could not parse TradeExecuted event, tx succeeded but profit unknown",
			logger.String("tx_hash", txHash.Hex()),
			logger.Err(parseErr),
		)
		// Transaction succeeded but we can't parse profit -- return zero profit, no error
		return txHash, big.NewInt(0), nil
	}

	return txHash, profit, nil
}

// Event Parsing

// parseTradeExecutedEvent extracts profit from the TradeExecuted event in receipt logs.
// Event: TradeExecuted(uint256 indexed tradeId, address flashToken, uint256 flashAmount, uint256 profit, uint8 hops, uint256 gasUsed)
// Non-indexed fields order: flashToken(0), flashAmount(1), profit(2), hops(3), gasUsed(4)
func (m *MEVExecutor) parseTradeExecutedEvent(receipt *types.Receipt) (*big.Int, error) {
	tradeExecutedEvent, ok := m.contractABI.Events["TradeExecuted"]
	if !ok {
		return nil, fmt.Errorf("TradeExecuted event not found in ABI")
	}

	for _, vLog := range receipt.Logs {
		if len(vLog.Topics) == 0 {
			continue
		}
		if vLog.Topics[0] != tradeExecutedEvent.ID {
			continue
		}

		// Decode non-indexed fields from Data
		values, err := tradeExecutedEvent.Inputs.NonIndexed().Unpack(vLog.Data)
		if err != nil {
			return nil, fmt.Errorf("unpack TradeExecuted event: %w", err)
		}

		// profit is index 2 in non-indexed (flashToken=0, flashAmount=1, profit=2)
		if len(values) < 3 {
			return nil, fmt.Errorf("TradeExecuted event has %d non-indexed values, expected at least 3", len(values))
		}

		profit, ok := values[2].(*big.Int)
		if !ok {
			return nil, fmt.Errorf("TradeExecuted profit field is not *big.Int, got %T", values[2])
		}

		logger.Debug("MEV TradeExecuted event parsed",
			logger.String("profit_wei", profit.String()),
			logger.String("tx_hash", receipt.TxHash.Hex()),
		)

		return profit, nil
	}

	return nil, fmt.Errorf("TradeExecuted event not found in receipt logs (tx %s)", receipt.TxHash.Hex())
}

// Circuit Breaker

// handleFailure increments failure counter and opens circuit breaker if needed.
func (m *MEVExecutor) handleFailure() {
	failures := m.consecutiveFailures.Add(1)
	if failures >= m.circuitBreakerMax {
		m.circuitOpen.Store(true)
		m.circuitOpenUntil.Store(time.Now().Add(m.circuitBreakerPause).UnixNano())
		logger.Warn("MEV circuit breaker OPEN",
			logger.String("failures", fmt.Sprintf("%d", failures)),
			logger.String("pause", m.circuitBreakerPause.String()),
		)
	}
}

// Helpers

// safeBigInt returns the value if non-nil, or big.NewInt(0) otherwise.
// Prevents nil dereference in ABI encoding.
func safeBigInt(v *big.Int) *big.Int {
	if v == nil {
		return big.NewInt(0)
	}
	return v
}
