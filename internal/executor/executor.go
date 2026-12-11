package executor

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
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/xssnick/tonutils-go/address"
	tonapi "github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/tvm/cell"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/evm/contracts"
	"neuroarb/internal/blockchain/ton"
	"neuroarb/internal/blockchain/ton/dex"
	"neuroarb/internal/config"
	"neuroarb/internal/detector"
	"neuroarb/internal/limits"
	"neuroarb/internal/sandbox"
	"neuroarb/internal/state"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
	"neuroarb/pkg/metrics"
)

// Executor handles trade execution
type Executor struct {
	config     *config.Config
	state      *state.StateManager
	tonClient  *ton.TONClient
	evmClients map[string]*evm.EVMClient

	// Sandbox for pre-trade simulation
	// Uses atomic.Pointer for concurrent-safe reads after SetSandbox
	sandbox atomic.Pointer[sandbox.Sandbox]

	// ABIs
	routerV2ABI abi.ABI
	routerV3ABI abi.ABI
	erc20ABI    abi.ABI

	// Nonce managers — sync.Map for per-address locking (OPT-7).
	// Key: "chain:address" (string) → Value: *NonceManager.
	// Each NonceManager has its own mu so chains don't block each other.
	nonceManagers sync.Map

	// Pending executions
	pending   map[string]*ExecutionResult
	pendingMu sync.RWMutex

	// Dedup lock for opportunities being executed
	executingOpps sync.Map // oppID -> struct{} — prevents double execution

	// Contract allowlist caches (routers/tokens) to avoid repeated approvals
	approvedRouters map[string]map[common.Address]bool
	approvedTokens  map[string]map[common.Address]bool
	pendingRouters  map[string]map[common.Address]bool
	pendingTokens   map[string]map[common.Address]bool
	approvalMu      sync.Mutex

	// Failed approval cooldown — prevents retrying failed approve txs (wastes gas)
	// Key: "chain:method:0xAddress" → Value: time.Time (when failed)
	failedApprovalCooldown sync.Map

	// Configuration
	gasPriceMultiplier decimal.Decimal
	maxGasPrice        uint64
	defaultSlippage    decimal.Decimal
	maxSlippage        decimal.Decimal
	txTimeout          time.Duration
	confirmBlocks      int
	maxRetries         int

	// Stats
	stats   ExecutorStats
	statsMu sync.RWMutex

	// Result channel
	resultChan chan *ExecutionResult

	// Trade callback for brain learning
	tradeCallback func(trade *TradeResult)
	tradeCbMu     sync.RWMutex

	// Trade persistence callback (ClickHouse)
	tradeSaver   func(result *ExecutionResult)
	tradeSaverMu sync.RWMutex

	// Alert callback for critical events (Telegram, etc.)
	alertCallback func(severity string, message string)
	alertCbMu     sync.RWMutex

	// Gas price cache (avoids RPC hammering during rate limits)
	gasPriceMu    sync.RWMutex
	gasPriceCache map[string]*gasPriceCacheEntry

	// Native balance cache (avoids RPC hammering during rate limits)
	balanceMu    sync.RWMutex
	balanceCache map[string]*balanceCacheEntry

	// Avalanche onchain executor for forwarding detector opportunities in onchain mode
	avalancheOnchain *AvalancheOnchainExecutor

	// BSC onchain executor for forwarding detector opportunities in onchain mode
	bscOnchain *BSCOnchainExecutor

	// Sonic onchain executor for forwarding detector opportunities in onchain mode
	sonicOnchain *SonicOnchainExecutor

	// Lifecycle
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running atomic.Bool
	paused  atomic.Bool
	stopped atomic.Bool // guards resultChan against send-after-close
}

// gasPriceCacheEntry holds a cached gas price with a TTL.
type gasPriceCacheEntry struct {
	price     *big.Int
	fetchedAt time.Time
}

// balanceCacheEntry holds a cached native balance with a TTL.
type balanceCacheEntry struct {
	balance   *big.Int
	fetchedAt time.Time
}

// NewExecutor creates a new executor
func NewExecutor(
	cfg *config.Config,
	stateManager *state.StateManager,
	tonClient *ton.TONClient,
	evmClients map[string]*evm.EVMClient,
	sb *sandbox.Sandbox,
) (*Executor, error) {
	ctx, cancel := context.WithCancel(context.Background())

	// Parse ABIs
	routerV2ABI, err := abi.JSON(strings.NewReader(contracts.UniswapV2RouterABI))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to parse router V2 ABI: %w", err)
	}

	routerV3ABI, err := abi.JSON(strings.NewReader(contracts.UniswapV3RouterABI))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to parse router V3 ABI: %w", err)
	}

	erc20ABI, err := abi.JSON(strings.NewReader(contracts.ERC20ABI))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to parse ERC20 ABI: %w", err)
	}

	executor := &Executor{
		config:      cfg,
		state:       stateManager,
		tonClient:   tonClient,
		evmClients:  evmClients,
		routerV2ABI: routerV2ABI,
		routerV3ABI: routerV3ABI,
		erc20ABI:    erc20ABI,
		// nonceManagers is sync.Map — zero-value is ready to use (OPT-7)
		pending:            make(map[string]*ExecutionResult),
		gasPriceMultiplier: decimal.NewFromFloat(cfg.Executor.GasPriceMultiplier),
		maxGasPrice:        cfg.Executor.MaxGasPrice,
		defaultSlippage:    decimal.NewFromFloat(cfg.Trading.MaxSlippagePct),
		maxSlippage:        decimal.NewFromFloat(cfg.Executor.MaxSlippage),
		txTimeout:          cfg.Executor.TxTimeout,
		confirmBlocks:      cfg.Executor.ConfirmationBlocks,
		maxRetries:         cfg.Executor.MaxRetries,
		resultChan:         make(chan *ExecutionResult, 100),
		approvedRouters:    make(map[string]map[common.Address]bool),
		approvedTokens:     make(map[string]map[common.Address]bool),
		pendingRouters:     make(map[string]map[common.Address]bool),
		pendingTokens:      make(map[string]map[common.Address]bool),
		gasPriceCache:      make(map[string]*gasPriceCacheEntry),
		balanceCache:       make(map[string]*balanceCacheEntry),
		ctx:                ctx,
		cancel:             cancel,
	}

	// Store sandbox via atomic pointer (concurrent-safe)
	if sb != nil {
		executor.sandbox.Store(sb)
	}

	return executor, nil
}

// SetSandbox sets the sandbox for pre-trade simulation (can be called after construction).
// Uses atomic.Pointer for concurrent-safe writes .
func (e *Executor) SetSandbox(sb *sandbox.Sandbox) {
	e.sandbox.Store(sb)
}

// SetAvalancheOnchain sets the AvalancheOnchainExecutor reference.
// When set, detector opportunities for Avalanche in onchain mode
// are forwarded to this executor instead of being skipped.
func (e *Executor) SetAvalancheOnchain(aoe *AvalancheOnchainExecutor) {
	e.avalancheOnchain = aoe
}

// SetBSCOnchain sets the BSCOnchainExecutor reference.
// When set, detector opportunities for BSC in onchain mode
// are forwarded to this executor instead of being skipped.
func (e *Executor) SetBSCOnchain(boe *BSCOnchainExecutor) {
	e.bscOnchain = boe
}

// SetSonicOnchain sets the SonicOnchainExecutor reference.
// When set, detector opportunities for Sonic in onchain mode
// are forwarded to this executor instead of being skipped.
func (e *Executor) SetSonicOnchain(soe *SonicOnchainExecutor) {
	e.sonicOnchain = soe
}

// GetSonicOnchain returns the SonicOnchainExecutor reference.
func (e *Executor) GetSonicOnchain() *SonicOnchainExecutor {
	return e.sonicOnchain
}

// Start starts the executor
func (e *Executor) Start() error {
	if e.running.Load() {
		return fmt.Errorf("executor already running")
	}

	logger.Info("Starting executor",
		logger.String("gas_multiplier", e.gasPriceMultiplier.String()),
		logger.String("max_slippage", e.maxSlippage.String()),
	)

	e.running.Store(true)

	// Start pending transaction monitor
	e.wg.Add(1)
	go e.monitorPendingTransactions()

	logger.Info("Executor started")
	return nil
}

// Stop stops the executor
func (e *Executor) Stop() error {
	if !e.running.Load() {
		return nil
	}

	logger.Info("Stopping executor")
	e.running.Store(false)
	e.stopped.Store(true) // prevent further sends BEFORE closing channel
	e.cancel()

	e.wg.Wait()
	close(e.resultChan)

	logger.Info("Executor stopped")
	return nil
}

// sendResult safely sends a result to resultChan, returning false if the
// executor has been stopped (channel closed). Uses defer/recover to handle
// the TOCTOU race between checking stopped and actually sending: the channel
// could be closed between the atomic check and the select, causing a panic.
func (e *Executor) sendResult(result *ExecutionResult) (sent bool) {
	if e.stopped.Load() {
		return false
	}

	// Recover from "send on closed channel" panic caused by the TOCTOU gap
	// between stopped.Load() above and the actual send below.
	defer func() {
		if r := recover(); r != nil {
			logger.Warn("sendResult: recovered from closed channel send",
				logger.Any("recover", r),
			)
			sent = false
		}
	}()

	select {
	case e.resultChan <- result:
		return true
	default:
		logger.Warn("Result channel full, dropping result")
		return false
	}
}

// Execute executes an arbitrage opportunity
func (e *Executor) Execute(ctx context.Context, req *ExecutionRequest) (*ExecutionResult, error) {
	startTime := time.Now()
	opp := req.Opportunity

	result := &ExecutionResult{
		ID:                uuid.New().String(),
		OpportunityID:     opp.ID,
		Opportunity:       opp,
		Status:            ExecutionStatusPending,
		SubmittedAt:       startTime,
		ExpectedProfitUSD: opp.EstimatedProfitUSD,
		Legs:              make([]*LegResult, len(opp.Path)),
		// Chain from the opportunity; ExecutionMode defaults to "direct"
		// (overridden by contract_executor or onchain executors)
		Chain:         opp.Chain,
		ExecutionMode: "direct",
	}

	// Check if trading is paused BEFORE anything else
	if e.paused.Load() {
		result.Status = ExecutionStatusCancelled
		result.Error = "executor is paused"
		return result, fmt.Errorf("executor is paused, trade rejected")
	}

	// Dedup — prevent same opportunity being executed twice
	if _, loaded := e.executingOpps.LoadOrStore(opp.ID, struct{}{}); loaded {
		result.Status = ExecutionStatusCancelled
		result.Error = "opportunity already being executed"
		return result, fmt.Errorf("duplicate execution for opportunity %s", opp.ID)
	}
	defer e.executingOpps.Delete(opp.ID)

	// Store in pending
	e.pendingMu.Lock()
	e.pending[result.ID] = result
	e.pendingMu.Unlock()

	defer func() {
		e.pendingMu.Lock()
		delete(e.pending, result.ID)
		e.pendingMu.Unlock()
	}()

	logger.Info("Executing opportunity",
		logger.String("id", result.ID),
		logger.String("opp_id", opp.ID),
		logger.String("chain", opp.Chain),
		logger.String("expected_profit", opp.EstimatedProfitUSD.String()),
	)

	// Pre-trade simulation via Sandbox BEFORE execution
	// In CONTRACT/ONCHAIN mode, sandbox is SKIPPED — the FlashBot contract
	// is atomic: if unprofitable, the entire tx reverts (no funds lost, only gas).
	// estimateGas in executeEVMViaContract catches reverts before broadcasting.
	isContractMode := e.config.Executor.Mode == config.ExecutorModeContract ||
		e.config.Executor.Mode == config.ExecutorModeOnchain
	sb := e.sandbox.Load() // atomic load
	if isContractMode {
		if _, hasContract := e.config.Executor.ContractAddresses[opp.Chain]; hasContract {
			logger.Debug("Contract mode — skipping sandbox simulation (contract is atomic)",
				logger.String("opp_id", opp.ID),
				logger.String("chain", opp.Chain),
			)
		} else {
			// No contract for this chain — run sandbox as safety net for direct mode fallback
			if sb != nil {
				simErr := e.preTradeSimulation(ctx, opp, req)
				if simErr != nil {
					result.Status = ExecutionStatusFailed
					result.Error = fmt.Sprintf("pre-trade simulation failed: %v", simErr)
					logger.Error("Pre-trade simulation rejected trade",
						logger.String("id", result.ID),
						logger.String("opp_id", opp.ID),
						logger.Err(simErr),
					)
					return result, simErr
				}
			}
		}
	} else if sb != nil {
		simErr := e.preTradeSimulation(ctx, opp, req)
		if simErr != nil {
			result.Status = ExecutionStatusFailed
			result.Error = fmt.Sprintf("pre-trade simulation failed: %v", simErr)
			logger.Error("Pre-trade simulation rejected trade",
				logger.String("id", result.ID),
				logger.String("opp_id", opp.ID),
				logger.Err(simErr),
			)
			return result, simErr
		}
	} else {
		logger.Warn("No sandbox configured — skipping pre-trade simulation (DANGEROUS)",
			logger.String("opp_id", opp.ID),
		)
	}

	// MEV Select anti-MEV strategy before execution.
	// Uses SelectAntiMevStrategy from anti_mev.go.
	mevRisk := decimal.NewFromFloat(0.3) // default conservative
	mevStrategy := SelectAntiMevStrategy(mevRisk, opp.OptimalAmountInUSD, opp.Chain)
	if mevStrategy != StrategyDirect {
		logger.Info("Anti-MEV strategy selected",
			logger.String("opp_id", opp.ID),
			logger.String("chain", opp.Chain),
			logger.String("strategy", mevStrategy.String()),
			logger.String("amount_usd", opp.OptimalAmountInUSD.String()),
		)
	}

	// Store strategy in result for traceability
	result.AntiMevStrategy = mevStrategy.String()

	// Execute based on chain and mode
	var err error
	switch opp.Chain {
	case "ton":
		// TON-01 Handle all executor modes correctly for TON
		// "onchain" mode is EVM-only (ArbitrumFlashBot) — for TON, use contract mode if available, else direct
		useContract := e.config.Executor.Mode == config.ExecutorModeContract ||
			e.config.Executor.Mode == config.ExecutorModeOnchain // onchain → treat as contract for TON
		if useContract {
			numLegs := len(opp.Path)
			var hasContract bool
			if numLegs > 1 {
				addr := e.config.Executor.ContractAddresses["ton_multihop"]
				hasContract = addr != ""
			} else {
				addr := e.config.Executor.ContractAddresses["ton"]
				hasContract = addr != ""
			}
			if hasContract {
				logger.Info("Using TON CONTRACT executor (atomic mode)",
					logger.String("opp_id", opp.ID),
					logger.Int("legs", numLegs),
					logger.String("config_mode", e.config.Executor.Mode),
				)
				err = e.executeTONViaContract(ctx, req, result)
			} else {
				// No contract deployed for this leg count — fallback to direct mode
				logger.Warn("TON contract not deployed, falling back to direct mode",
					logger.String("opp_id", opp.ID),
					logger.String("config_mode", e.config.Executor.Mode),
				)
				err = e.executeTON(ctx, req, result)
			}
		} else {
			err = e.executeTON(ctx, req, result)
		}
	case "sonic":
		if e.config.Executor.Mode == config.ExecutorModeOnchain && e.sonicOnchain != nil {
			logger.Info("Onchain mode: forwarding detector opportunity to SonicOnchainExecutor",
				logger.String("opp_id", opp.ID),
				logger.String("chain", opp.Chain),
				logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
			)
			execErr := e.sonicOnchain.ExecuteDetectorOpportunity(ctx, opp, result)
			if execErr != nil {
				result.Status = ExecutionStatusFailed
				result.Error = execErr.Error()
			}
			return result, nil
		}
		result.Status = ExecutionStatusCancelled
		result.Error = "sonic: no onchain executor available"
		return result, nil
	case "bsc", "arbitrum", "ethereum", "base", "polygon", "avalanche", "optimism":
		// Onchain mode: forward to AvalancheOnchainExecutor which uses ArbitrumFlashBotABI.
		// The regular executeEVMViaContract uses SafeFlashArbitrageABI — incompatible with deployed contract.
		if e.config.Executor.Mode == config.ExecutorModeOnchain {
			if e.avalancheOnchain != nil && opp.Chain == "avalanche" {
				logger.Info("Onchain mode: forwarding detector opportunity to AvalancheOnchainExecutor",
					logger.String("opp_id", opp.ID),
					logger.String("chain", opp.Chain),
					logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
				)
				execErr := e.avalancheOnchain.ExecuteDetectorOpportunity(ctx, opp, result)
				if execErr != nil {
					if result.GasCostUSD.IsZero() {
						result.Status = ExecutionStatusCancelled
						result.Error = execErr.Error()
						logger.Info("[EXECUTOR] Avalanche detector opp cancelled (no gas spent)",
							logger.String("opp_id", opp.ID),
							logger.String("error", execErr.Error()),
						)
					} else {
						err = execErr
					}
				}
			} else if opp.Chain == "bsc" && e.bscOnchain != nil {
				logger.Info("Onchain mode: forwarding detector opportunity to BSCOnchainExecutor",
					logger.String("opp_id", opp.ID),
					logger.String("chain", opp.Chain),
					logger.String("profit_usd", opp.EstimatedProfitUSD.String()),
				)
				execErr := e.bscOnchain.ExecuteDetectorOpportunity(ctx, opp, result)
				if execErr != nil {
					if result.GasCostUSD.IsZero() {
						result.Status = ExecutionStatusCancelled
						result.Error = execErr.Error()
						logger.Info("[EXECUTOR] BSC detector opp cancelled (no gas spent)",
							logger.String("opp_id", opp.ID),
							logger.String("error", execErr.Error()),
						)
					} else {
						err = execErr
					}
				}
			} else {
				logger.Debug("Onchain mode: no onchain executor for chain, skipping",
					logger.String("chain", opp.Chain),
					logger.String("opp_id", opp.ID),
				)
				return result, nil
			}
			break
		}
		// Contract mode (SafeFlashArbitrage): use executeEVMViaContract
		if e.config.Executor.Mode == config.ExecutorModeContract {
			if _, hasContract := e.config.Executor.ContractAddresses[opp.Chain]; hasContract {
				logger.Info("Using CONTRACT executor (flash loan mode)",
					logger.String("chain", opp.Chain),
					logger.String("opp_id", opp.ID),
					logger.String("mode", e.config.Executor.Mode),
				)
				req.UseFlashLoan = true
				err = e.executeEVMViaContract(ctx, req, result)
			} else {
				logger.Warn("Contract mode enabled but no contract for chain, falling back to direct",
					logger.String("chain", opp.Chain),
					logger.String("mode", e.config.Executor.Mode),
				)
				err = e.executeEVM(ctx, req, result)
			}
		} else {
			err = e.executeEVM(ctx, req, result)
		}
	default:
		// Try EVM as fallback for other chains
		if e.config.Executor.Mode == config.ExecutorModeOnchain {
			if e.avalancheOnchain != nil && opp.Chain == "avalanche" {
				execErr := e.avalancheOnchain.ExecuteDetectorOpportunity(ctx, opp, result)
				if execErr != nil {
					if result.GasCostUSD.IsZero() {
						result.Status = ExecutionStatusCancelled
						result.Error = execErr.Error()
						logger.Info("[EXECUTOR] Avalanche fallback opp cancelled (no gas spent)",
							logger.String("opp_id", opp.ID),
							logger.String("error", execErr.Error()),
						)
					} else {
						err = execErr
					}
				}
				break
			}
			return result, nil
		}
		if e.config.Executor.Mode == config.ExecutorModeContract {
			if _, hasContract := e.config.Executor.ContractAddresses[opp.Chain]; hasContract {
				req.UseFlashLoan = true
				err = e.executeEVMViaContract(ctx, req, result)
			} else {
				err = e.executeEVM(ctx, req, result)
			}
		} else {
			err = e.executeEVM(ctx, req, result)
		}
	}

	result.ExecutionTime = time.Since(startTime)
	result.Latency = result.ExecutionTime

	if err != nil {
		result.Status = ExecutionStatusFailed
		result.Error = err.Error()
		logger.Error("Execution failed",
			logger.String("id", result.ID),
			logger.Err(err),
		)
		e.updateStats(func(s *ExecutorStats) {
			s.FailedExecutions++
		})
		metrics.Get().ExecutionsFailed.WithLabelValues(opp.Chain, "error").Inc()
	} else if result.Status == ExecutionStatusCancelled ||
		(result.Status == ExecutionStatusFailed && result.TxHash == "" && result.GasCostUSD.IsZero()) {
		// Silently dropped: blacklisted token, sim-only failure (no TX sent, no gas spent).
		// Also catch sub-executors that set Failed status but return nil error —
		// these are sim failures, NOT real trades, and must NOT reach Risk Manager.
		// Don't count as success or failure. Don't notify brain/risk/ClickHouse.
		return result, nil
	} else {
		e.updateStats(func(s *ExecutorStats) {
			s.SuccessfulExecutions++
			s.TotalProfitUSD = s.TotalProfitUSD.Add(result.ActualProfitUSD)
			s.TotalGasCostUSD = s.TotalGasCostUSD.Add(result.GasCostUSD)
			s.AverageLatency = (s.AverageLatency + result.Latency) / 2
		})
		metrics.Get().ExecutionsSuccessful.WithLabelValues(opp.Chain).Inc()
		profitFloat, exact := result.ActualProfitUSD.Float64()
		if !exact {
			logger.Debug("Profit float64 conversion inexact", logger.String("profit", result.ActualProfitUSD.String()))
		}
		metrics.Get().ProfitTotal.WithLabelValues(opp.Chain).Add(profitFloat)
	}

	e.updateStats(func(s *ExecutorStats) {
		s.TotalExecutions++
		s.LastExecutionTime = time.Now()
		if s.SuccessfulExecutions > 0 {
			s.WinRate = decimal.NewFromInt(int64(s.SuccessfulExecutions)).
				Div(decimal.NewFromInt(int64(s.TotalExecutions))).
				Mul(decimal.NewFromInt(100))
		}
	})

	// Notify brain of completed trade
	e.notifyTradeComplete(result)

	// Send result (safe against stopped executor)
	e.sendResult(result)

	return result, err
}

// preTradeSimulation runs a sandbox simulation BEFORE executing a real trade
// Ensures every trade is simulated before execution
func (e *Executor) preTradeSimulation(ctx context.Context, opp *detector.Opportunity, req *ExecutionRequest) error {
	// Build simulation path from opportunity
	simPath := make([]sandbox.SwapStep, 0, len(opp.Path))
	for _, leg := range opp.Path {
		if leg == nil {
			continue
		}
		simPath = append(simPath, sandbox.SwapStep{
			DEX:         leg.DEX,
			PoolAddress: leg.Pool,
			TokenIn:     leg.TokenIn,
			TokenOut:    leg.TokenOut,
		})
	}

	amountIn := decimal.Zero
	if req.AmountIn != nil {
		amountIn = decimal.NewFromBigInt(req.AmountIn, 0)
	} else if opp.OptimalAmountIn != nil {
		amountIn = decimal.NewFromBigInt(opp.OptimalAmountIn, 0)
	}

	if amountIn.IsZero() {
		return fmt.Errorf("no amount specified for simulation")
	}

	simReq := &sandbox.SimulationRequest{
		Type:        sandbox.SimTypeArbitrage,
		Chain:       opp.Chain,
		Path:        simPath,
		AmountIn:    amountIn,
		MaxSlippage: e.maxSlippage,
		RequestedBy: "executor",
	}

	if len(simPath) > 0 {
		simReq.TokenIn = simPath[0].TokenIn
		simReq.TokenOut = simPath[len(simPath)-1].TokenOut
	}

	// Use MustSimulate — fails if simulation shows unprofitable trade
	sbPtr := e.sandbox.Load()
	if sbPtr == nil {
		return fmt.Errorf("sandbox not configured for simulation")
	}
	simResult, err := sbPtr.MustSimulate(ctx, simReq)
	if err != nil {
		return fmt.Errorf("sandbox rejected trade: %w", err)
	}

	logger.Info("Pre-trade simulation passed",
		logger.String("opp_id", opp.ID),
		logger.String("sim_net_profit", simResult.NetProfit.String()),
		logger.String("sim_slippage", simResult.Slippage.String()),
		logger.Bool("would_succeed", simResult.WouldBeSuccess),
	)

	return nil
}

// getCachedGasPrice returns gas price using a 15-second cache to avoid RPC hammering.
// Priority: cache → state manager → RPC call.
func (e *Executor) getCachedGasPrice(ctx context.Context, chain string) (*big.Int, error) {
	const gasPriceTTL = 15 * time.Second

	// 1. Check local cache
	e.gasPriceMu.RLock()
	if entry, ok := e.gasPriceCache[chain]; ok && time.Since(entry.fetchedAt) < gasPriceTTL {
		price := new(big.Int).Set(entry.price)
		e.gasPriceMu.RUnlock()
		return price, nil
	}
	e.gasPriceMu.RUnlock()

	// 2. Try state manager (updated by scanner/health module, no RPC call)
	if gp, ok := e.state.GetGasPrice(chain); ok && gp != nil && gp.Average != nil && gp.Average.Sign() > 0 {
		if time.Since(gp.Timestamp) < 60*time.Second {
			price := new(big.Int).Set(gp.Average)
			e.gasPriceMu.Lock()
			e.gasPriceCache[chain] = &gasPriceCacheEntry{price: price, fetchedAt: time.Now()}
			e.gasPriceMu.Unlock()
			return price, nil
		}
	}

	// 3. Fallback: actual RPC call
	client, ok := e.evmClients[chain]
	if !ok {
		return nil, fmt.Errorf("EVM client not found for chain: %s", chain)
	}
	price, err := client.GetGasPrice(ctx)
	if err != nil {
		return nil, err
	}

	e.gasPriceMu.Lock()
	e.gasPriceCache[chain] = &gasPriceCacheEntry{price: new(big.Int).Set(price), fetchedAt: time.Now()}
	e.gasPriceMu.Unlock()

	return price, nil
}

// getCachedBalance returns native balance using a 30-second cache.
func (e *Executor) getCachedBalance(ctx context.Context, chain string, walletAddr common.Address) (*big.Int, error) {
	const balanceTTL = 30 * time.Second
	key := chain + ":" + walletAddr.Hex()

	e.balanceMu.RLock()
	if entry, ok := e.balanceCache[key]; ok && time.Since(entry.fetchedAt) < balanceTTL {
		bal := new(big.Int).Set(entry.balance)
		e.balanceMu.RUnlock()
		return bal, nil
	}
	e.balanceMu.RUnlock()

	client, ok := e.evmClients[chain]
	if !ok {
		return nil, fmt.Errorf("EVM client not found for chain: %s", chain)
	}
	bal, err := client.GetBalance(ctx, walletAddr)
	if err != nil {
		return nil, err
	}

	e.balanceMu.Lock()
	e.balanceCache[key] = &balanceCacheEntry{balance: new(big.Int).Set(bal), fetchedAt: time.Now()}
	e.balanceMu.Unlock()

	return bal, nil
}

// invalidateBalanceCache clears balance cache for a chain after a transaction.
func (e *Executor) invalidateBalanceCache(chain string) {
	e.balanceMu.Lock()
	for k := range e.balanceCache {
		if len(k) > len(chain) && k[:len(chain)+1] == chain+":" {
			delete(e.balanceCache, k)
		}
	}
	e.balanceMu.Unlock()
}

// executeEVM executes an opportunity on EVM chain
func (e *Executor) executeEVM(ctx context.Context, req *ExecutionRequest, result *ExecutionResult) error {
	opp := req.Opportunity
	chain := opp.Chain

	client, ok := e.evmClients[chain]
	if !ok {
		return fmt.Errorf("EVM client not found for chain: %s", chain)
	}

	// Get wallet address
	wallet := client.GetWallet()
	if wallet == nil {
		return fmt.Errorf("wallet not configured for chain: %s", chain)
	}

	walletAddr := wallet.AddressString()

	// Calculate amounts with slippage
	amountIn := req.AmountIn
	if amountIn == nil {
		amountIn = opp.OptimalAmountIn
	}

	// Check gas price against maximum BEFORE execution
	// Uses cached gas price to avoid RPC hammering during rate limits.
	gasPrice, err := e.getCachedGasPrice(ctx, chain)
	if err != nil {
		return fmt.Errorf("failed to get gas price: %w", err)
	}
	maxGasPriceWei := new(big.Int).Mul(
		big.NewInt(int64(limits.Get().Executor.MaxGasPriceGwei)),
		big.NewInt(1000000000), // gwei -> wei
	)
	if gasPrice.Cmp(maxGasPriceWei) > 0 {
		return fmt.Errorf("gas price %s exceeds maximum %s (max %d gwei)",
			gasPrice.String(), maxGasPriceWei.String(), limits.Get().Executor.MaxGasPriceGwei)
	}

	// Check wallet balance BEFORE execution
	if err := e.checkEVMBalance(ctx, client, wallet, amountIn, gasPrice, chain); err != nil {
		return fmt.Errorf("balance check failed: %w", err)
	}

	// Execute each leg
	var lastAmountOut *big.Int
	currentAmountIn := amountIn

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
			AmountIn: currentAmountIn,
		}
		result.Legs[i] = legResult

		// Check and approve token if needed
		if err := e.ensureApproval(ctx, chain, client, leg.TokenIn, leg.DEX, currentAmountIn); err != nil {
			legResult.Status = ExecutionStatusFailed
			legResult.Error = fmt.Sprintf("approval failed: %v", err)
			// If leg > 0 fails, attempt recovery swap
			if i > 0 {
				e.attemptRecoverySwap(ctx, chain, client, wallet, opp, result, i)
			}
			return err
		}

		// Calculate minimum output with slippage
		expectedOut := leg.AmountOut
		if expectedOut == nil {
			expectedOut = e.calculateExpectedOutput(currentAmountIn, leg)
		}

		// Calculate slippage factor using decimal : 10000 - slippage_pct * 100
		slippageInt := e.defaultSlippage.Mul(decimal.NewFromInt(100)).IntPart()
		slippageFactor := big.NewInt(10000 - slippageInt)
		minAmountOut := new(big.Int).Mul(expectedOut, slippageFactor)
		minAmountOut.Div(minAmountOut, big.NewInt(10000))

		legResult.ExpectedOut = expectedOut

		// Build swap transaction
		swapParams := &SwapParams{
			DEX:          leg.DEX,
			TokenIn:      leg.TokenIn,
			TokenOut:     leg.TokenOut,
			AmountIn:     currentAmountIn,
			AmountOutMin: minAmountOut,
			Path:         []string{leg.TokenIn, leg.TokenOut},
			Recipient:    walletAddr,
			Deadline:     uint64(time.Now().Add(limits.Get().Executor.TxDeadline).Unix()),
			Fee:          leg.PoolFee,
		}

		// Execute swap
		txHash, amountOut, gasUsed, err := e.executeSwap(ctx, chain, client, swapParams)
		if err != nil {
			legResult.Status = ExecutionStatusFailed
			legResult.Error = err.Error()
			// If leg > 0 fails, attempt recovery
			if i > 0 {
				e.attemptRecoverySwap(ctx, chain, client, wallet, opp, result, i)
			}
			return fmt.Errorf("swap %d failed: %w", i, err)
		}

		legResult.TxHash = txHash
		legResult.AmountOut = amountOut
		legResult.GasUsed = gasUsed
		legResult.Status = ExecutionStatusConfirmed

		// Calculate slippage
		if expectedOut.Sign() > 0 {
			diffDec := decimal.NewFromBigInt(new(big.Int).Sub(expectedOut, amountOut), 0)
			expectedDec := decimal.NewFromBigInt(expectedOut, 0)
			legResult.Slippage = diffDec.Div(expectedDec).Mul(decimal.NewFromInt(100))
		}

		lastAmountOut = amountOut
		currentAmountIn = amountOut

		result.TxHashes = append(result.TxHashes, txHash)

		logger.Debug("Swap leg completed",
			logger.Int("leg", i),
			logger.String("dex", leg.DEX),
			logger.String("tx_hash", txHash),
			logger.String("amount_out", amountOut.String()),
		)
	}

	// Calculate final results
	result.AmountIn = amountIn
	result.AmountOut = lastAmountOut
	result.Status = ExecutionStatusConfirmed

	if len(result.TxHashes) > 0 {
		result.TxHash = result.TxHashes[len(result.TxHashes)-1]
	}

	// Calculate actual profit
	if result.AmountOut != nil && result.AmountIn != nil {
		profit := new(big.Int).Sub(result.AmountOut, result.AmountIn)
		// Use actual token decimals, not hardcoded 18
		tokenDecimals := 18 // default fallback
		if len(opp.Path) > 0 && opp.Path[0] != nil && opp.Path[0].TokenInDec > 0 {
			tokenDecimals = int(opp.Path[0].TokenInDec)
		}
		divisor := decimal.New(1, int32(tokenDecimals)) // 10^decimals
		profitDec := decimal.NewFromBigInt(profit, 0)
		if divisor.IsZero() {
			return fmt.Errorf("division by zero: token decimals divisor is zero")
		}
		// Convert token-unit profit to USD using the token's price.
		// profitDec.Div(divisor) gives profit in token units (e.g. 0.5 WETH).
		// Multiply by TokenPriceUSD to get actual USD value.
		profitInTokens := profitDec.Div(divisor)
		tokenPriceUSD := req.TokenPriceUSD
		if tokenPriceUSD.IsPositive() {
			result.ActualProfitUSD = profitInTokens.Mul(tokenPriceUSD)
		} else {
			// Fallback: if no token price was passed, use the token-unit value as-is
			// and log a warning. This shouldn't happen in production because
			// ExecutionLoop.resolveTokenPriceUSD always sets it.
			result.ActualProfitUSD = profitInTokens
			logger.Warn("M11: TokenPriceUSD not set in ExecutionRequest, profit is in token units not USD",
				logger.String("chain", chain),
				logger.String("opp_id", opp.ID),
				logger.String("profit_tokens", profitInTokens.String()),
			)
		}

		// Calculate total gas cost
		for _, leg := range result.Legs {
			if leg != nil {
				result.GasUsed += leg.GasUsed
			}
		}

		gasPriceState, ok := e.state.GetGasPrice(chain)
		if !ok {
			logger.Warn("Failed to get gas price for profit calculation",
				logger.String("chain", chain),
			)
		}
		if ok && gasPriceState != nil {
			if gasPriceState.StandardUSD.IsZero() {
				logger.Warn("Gas price StandardUSD is zero, skipping gas cost calculation",
					logger.String("chain", chain),
				)
			} else {
				// StandardUSD is already USD per gas unit (wei→gwei→USD conversion done in scanner).
				// No extra division needed: gasUsed * StandardUSD = total gas cost in USD.
				result.GasCostUSD = decimal.NewFromInt(int64(result.GasUsed)).
					Mul(gasPriceState.StandardUSD)

				// M10/For OP Stack L2s (Base, Optimism), the total gas cost includes
				// an L1 data posting fee on top of L2 execution cost.
				// Query GasPriceOracle at 0x420000000000000000000000000000000000000F
				// to get actual L1 fee instead of a static 5x multiplier.
				if chain == "base" || chain == "optimism" {
					l1FeeUSD := e.estimateOPStackL1FeeUSD(chain)
					if l1FeeUSD.IsPositive() {
						result.GasCostUSD = result.GasCostUSD.Add(l1FeeUSD)
					} else {
						// Fallback: conservative 5x multiplier if oracle query fails
						result.GasCostUSD = result.GasCostUSD.Mul(decimal.NewFromInt(5))
					}
				}
			}
		}

		result.ActualProfitUSD = result.ActualProfitUSD.Sub(result.GasCostUSD)
	}

	// Calculate actual slippage
	if result.ExpectedOut != nil && result.ExpectedOut.Sign() > 0 && result.AmountOut != nil {
		expectedDec := decimal.NewFromBigInt(result.ExpectedOut, 0)
		if expectedDec.IsZero() {
			return fmt.Errorf("division by zero: expected output is zero for slippage calculation")
		}
		diffDec := decimal.NewFromBigInt(new(big.Int).Sub(result.ExpectedOut, result.AmountOut), 0)
		result.ActualSlippage = diffDec.Div(expectedDec).Mul(decimal.NewFromInt(100))
	}

	logger.Info("Execution completed",
		logger.String("id", result.ID),
		logger.String("status", string(result.Status)),
		logger.String("profit_usd", result.ActualProfitUSD.String()),
		logger.String("slippage", result.ActualSlippage.String()),
	)

	return nil
}

// checkEVMBalance verifies wallet has sufficient balance for the trade
func (e *Executor) checkEVMBalance(ctx context.Context, client *evm.EVMClient, wallet *evm.Wallet, amountIn *big.Int, gasPrice *big.Int, chain string) error {
	if amountIn == nil || amountIn.Sign() <= 0 {
		return fmt.Errorf("invalid amount: must be positive")
	}

	// Check native token balance for gas
	nativeBalance, err := client.GetBalance(ctx, wallet.Address())
	if err != nil {
		return fmt.Errorf("failed to get native balance for %s: %w", chain, err)
	}

	// Estimate max gas cost
	maxGasLimit := limits.Get().Executor.MaxGasLimit
	gasCost := new(big.Int).Mul(gasPrice, big.NewInt(int64(maxGasLimit)))

	if nativeBalance.Cmp(gasCost) < 0 {
		return fmt.Errorf("insufficient native balance for gas: have %s, need at least %s",
			nativeBalance.String(), gasCost.String())
	}

	logger.Debug("Balance check passed",
		logger.String("chain", chain),
		logger.String("native_balance", nativeBalance.String()),
		logger.String("gas_cost_estimate", gasCost.String()),
	)

	return nil
}

// attemptRecoverySwap tries to swap back to the original token when a multi-leg trade fails
// Recovery mechanism for non-atomic multi-leg trades
func (e *Executor) attemptRecoverySwap(
	ctx context.Context,
	chain string,
	client *evm.EVMClient,
	wallet *evm.Wallet,
	opp *detector.Opportunity,
	result *ExecutionResult,
	failedLegIndex int,
) {
	if failedLegIndex <= 0 || len(opp.Path) < 2 {
		return
	}

	// Find the token we're currently holding (output of the last successful leg)
	lastSuccessfulLeg := result.Legs[failedLegIndex-1]
	if lastSuccessfulLeg == nil || lastSuccessfulLeg.AmountOut == nil || lastSuccessfulLeg.AmountOut.Sign() <= 0 {
		logger.Error("Recovery swap: no amount from last successful leg",
			logger.String("opp_id", opp.ID),
			logger.Int("failed_leg", failedLegIndex),
		)
		return
	}

	// The original token is the input of the first leg
	originalToken := opp.Path[0].TokenIn
	stuckToken := lastSuccessfulLeg.TokenOut
	stuckAmount := lastSuccessfulLeg.AmountOut

	if originalToken == stuckToken {
		// Already holding the original token, no recovery needed
		return
	}

	logger.Warn("Attempting recovery swap after multi-leg failure",
		logger.String("opp_id", opp.ID),
		logger.Int("failed_leg", failedLegIndex),
		logger.String("stuck_token", stuckToken),
		logger.String("stuck_amount", stuckAmount.String()),
		logger.String("target_token", originalToken),
	)

	// Try to swap back using the same DEX as the first leg (reverse direction)
	recoveryParams := &SwapParams{
		DEX:          opp.Path[0].DEX,
		TokenIn:      stuckToken,
		TokenOut:     originalToken,
		AmountIn:     stuckAmount,
		AmountOutMin: big.NewInt(1), // Accept any amount back
		Path:         []string{stuckToken, originalToken},
		Recipient:    wallet.AddressString(),
		Deadline:     uint64(time.Now().Add(limits.Get().Executor.TxDeadline).Unix()),
	}

	txHash, amountOut, _, err := e.executeSwap(ctx, chain, client, recoveryParams)
	if err != nil {
		logger.Error("Recovery swap FAILED — manual intervention required",
			logger.String("opp_id", opp.ID),
			logger.String("stuck_token", stuckToken),
			logger.String("stuck_amount", stuckAmount.String()),
			logger.Err(err),
		)
		e.sendAlert("critical", fmt.Sprintf(
			"RECOVERY SWAP FAILED — manual intervention required!\nOpp: %s\nStuck token: %s\nAmount: %s\nError: %v",
			opp.ID, stuckToken, stuckAmount.String(), err,
		))
		return
	}

	logger.Warn("Recovery swap completed",
		logger.String("opp_id", opp.ID),
		logger.String("recovery_tx", txHash),
		logger.String("recovered_amount", amountOut.String()),
	)
}

// executeSwap executes a single swap
func (e *Executor) executeSwap(ctx context.Context, chain string, client *evm.EVMClient, params *SwapParams) (string, *big.Int, uint64, error) {
	wallet := client.GetWallet()
	if wallet == nil {
		return "", nil, 0, fmt.Errorf("wallet not available")
	}

	// Get router address
	routerAddr := contracts.GetRouterAddress(chain, params.DEX)
	if routerAddr == "" {
		return "", nil, 0, fmt.Errorf("router not found for DEX: %s", params.DEX)
	}

	// Build transaction data
	var data []byte
	var err error

	if strings.Contains(strings.ToLower(params.DEX), "v3") {
		// Uniswap V3 style
		data, err = e.buildV3SwapData(params)
	} else {
		// Uniswap V2 style
		data, err = e.buildV2SwapData(params)
	}

	if err != nil {
		return "", nil, 0, fmt.Errorf("failed to build swap data: %w", err)
	}

	// Get nonce with proper management
	nonce, err := e.getNonce(ctx, chain, client, wallet.Address())
	if err != nil {
		return "", nil, 0, fmt.Errorf("failed to get nonce: %w", err)
	}

	// Get gas price (cached to avoid RPC hammering)
	gasPrice, err := e.getCachedGasPrice(ctx, chain)
	if err != nil {
		return "", nil, 0, fmt.Errorf("failed to get gas price: %w", err)
	}

	// Re-check gas price limit before sending
	maxGasPriceWei := new(big.Int).Mul(
		big.NewInt(int64(limits.Get().Executor.MaxGasPriceGwei)),
		big.NewInt(1000000000),
	)
	if gasPrice.Cmp(maxGasPriceWei) > 0 {
		return "", nil, 0, fmt.Errorf("gas price spike detected: %s > max %s", gasPrice.String(), maxGasPriceWei.String())
	}

	// Use estimateGas instead of hardcoded limits per hop count.
	routerAddress := common.HexToAddress(routerAddr)
	estimateMsg := ethereum.CallMsg{
		From:  wallet.Address(),
		To:    &routerAddress,
		Data:  data,
		Value: big.NewInt(0),
	}
	gasEstimate, estimateErr := client.EstimateGas(ctx, estimateMsg)
	var gasLimit uint64
	if estimateErr != nil {
		// Fallback: conservative per-hop estimate
		numHops := len(params.Path)
		switch {
		case numHops <= 2:
			gasLimit = 500_000
		case numHops == 3:
			gasLimit = 700_000
		case numHops >= 4:
			gasLimit = 1_000_000
		default:
			gasLimit = 800_000
		}
	} else {
		gasLimit = gasEstimate * 6 / 5 // 20% buffer
		minGas := uint64(200_000) + uint64(len(params.Path))*100_000
		if gasLimit < minGas {
			gasLimit = minGas
		}
	}
	if limits.Get().Executor.MaxGasLimit > 0 && gasLimit > limits.Get().Executor.MaxGasLimit {
		gasLimit = limits.Get().Executor.MaxGasLimit
	}

	// EIP-1559 dynamic fee transaction (replaces legacy tx)
	baseFee, err := client.GetBaseFee(ctx)
	if err != nil {
		return "", nil, 0, fmt.Errorf("failed to get base fee: %w", err)
	}

	gasTipCap, err := client.GetGasTipCap(ctx)
	if err != nil {
		// Fallback tip: 1.5 nAVAX
		gasTipCap = big.NewInt(1_500_000_000)
	}

	// Apply gas price multiplier to tip (decimal arithmetic)
	multiplierScaled := e.gasPriceMultiplier.Mul(decimal.NewFromInt(100)).IntPart()
	gasTipCap = new(big.Int).Mul(gasTipCap, big.NewInt(multiplierScaled))
	gasTipCap.Div(gasTipCap, big.NewInt(100))

	// gasFeeCap = baseFee * 2 + gasTipCap
	gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	gasFeeCap.Add(gasFeeCap, gasTipCap)

	// Build EIP-1559 transaction
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   client.GetChainID(),
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        &routerAddress,
		Value:     big.NewInt(0), // No ETH value for token swaps
		Data:      data,
	})

	// Sign transaction
	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		return "", nil, 0, fmt.Errorf("failed to sign transaction: %w", err)
	}

	// Send transaction
	txHashCommon, err := client.SendTransaction(ctx, signedTx)
	if err != nil {
		// Reset nonce on send failure to prevent nonce gap
		e.resetNonce(chain, wallet.Address())
		return "", nil, 0, fmt.Errorf("failed to send transaction: %w", err)
	}

	txHash := txHashCommon.Hex()

	logger.Debug("Transaction submitted",
		logger.String("tx_hash", txHash),
		logger.Uint64("nonce", nonce),
		logger.Uint64("gas_limit", gasLimit),
	)

	// Wait for confirmation
	receipt, err := e.waitForConfirmation(ctx, chain, client, txHash)
	if err != nil {
		return txHash, nil, 0, fmt.Errorf("transaction failed: %w", err)
	}

	// Parse amount out from logs with bounds checking
	amountOut := e.parseAmountOut(receipt, params.TokenOut, wallet.Address())

	return txHash, amountOut, receipt.GasUsed, nil
}

// buildV2SwapData builds Uniswap V2 swap calldata
func (e *Executor) buildV2SwapData(params *SwapParams) ([]byte, error) {
	path := make([]common.Address, len(params.Path))
	for i, addr := range params.Path {
		path[i] = common.HexToAddress(addr)
	}

	return e.routerV2ABI.Pack(
		"swapExactTokensForTokens",
		params.AmountIn,
		params.AmountOutMin,
		path,
		common.HexToAddress(params.Recipient),
		big.NewInt(int64(params.Deadline)),
	)
}

// buildV3SwapData builds Uniswap V3 swap calldata
func (e *Executor) buildV3SwapData(params *SwapParams) ([]byte, error) {
	// V3 exactInputSingle params
	swapParams := struct {
		TokenIn           common.Address
		TokenOut          common.Address
		Fee               *big.Int
		Recipient         common.Address
		Deadline          *big.Int
		AmountIn          *big.Int
		AmountOutMinimum  *big.Int
		SqrtPriceLimitX96 *big.Int
	}{
		TokenIn:           common.HexToAddress(params.TokenIn),
		TokenOut:          common.HexToAddress(params.TokenOut),
		Fee:               big.NewInt(int64(params.Fee)),
		Recipient:         common.HexToAddress(params.Recipient),
		Deadline:          big.NewInt(int64(params.Deadline)),
		AmountIn:          params.AmountIn,
		AmountOutMinimum:  params.AmountOutMin,
		SqrtPriceLimitX96: big.NewInt(0), // No price limit
	}

	return e.routerV3ABI.Pack("exactInputSingle", swapParams)
}

// ensureApproval ensures token is approved for spending
func (e *Executor) ensureApproval(ctx context.Context, chain string, client *evm.EVMClient, token, dexName string, amount *big.Int) error {
	wallet := client.GetWallet()
	if wallet == nil {
		return fmt.Errorf("wallet not available")
	}

	routerAddr := contracts.GetRouterAddress(chain, dexName)
	if routerAddr == "" {
		return fmt.Errorf("router not found")
	}

	// Check current allowance
	allowance, err := client.GetAllowance(ctx, token, wallet.Address(), routerAddr)
	if err != nil {
		return fmt.Errorf("failed to get allowance: %w", err)
	}

	// If allowance is sufficient, return
	if allowance.Cmp(amount) >= 0 {
		return nil
	}

	// Approve max amount
	maxApproval := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

	data, err := e.erc20ABI.Pack("approve", common.HexToAddress(routerAddr), maxApproval)
	if err != nil {
		return fmt.Errorf("failed to pack approve: %w", err)
	}

	nonce, err := e.getNonce(ctx, chain, client, wallet.Address())
	if err != nil {
		return err
	}

	// EIP-1559 gas parameters for approval
	baseFee, err := client.GetBaseFee(ctx)
	if err != nil {
		return fmt.Errorf("failed to get base fee for approval: %w", err)
	}

	gasTipCap, err := client.GetGasTipCap(ctx)
	if err != nil {
		// Fallback tip: 1.5 nAVAX
		gasTipCap = big.NewInt(1_500_000_000)
	}

	// gasFeeCap = baseFee * 2 + gasTipCap
	gasFeeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	gasFeeCap.Add(gasFeeCap, gasTipCap)

	// Estimate gas for approval instead of hardcoding
	tokenAddr := common.HexToAddress(token)
	callMsg := ethereum.CallMsg{
		From: wallet.Address(),
		To:   &tokenAddr,
		Data: data,
	}
	approvalGasLimit := uint64(100000) // default fallback
	estimatedGas, err := client.EstimateGas(ctx, callMsg)
	if err == nil {
		approvalGasLimit = estimatedGas + estimatedGas/10 // +10% buffer
	}

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   client.GetChainID(),
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       approvalGasLimit,
		To:        &tokenAddr,
		Value:     big.NewInt(0),
		Data:      data,
	})

	signedTx, err := wallet.SignTransaction(tx)
	if err != nil {
		return fmt.Errorf("failed to sign approval: %w", err)
	}

	if _, err := client.SendTransaction(ctx, signedTx); err != nil {
		return fmt.Errorf("failed to send approval: %w", err)
	}

	_, err = e.waitForConfirmation(ctx, chain, client, signedTx.Hash().Hex())
	if err != nil {
		return fmt.Errorf("approval failed: %w", err)
	}

	logger.Debug("Token approved",
		logger.String("token", token),
		logger.String("spender", routerAddr),
	)

	return nil
}

// getNonce gets and increments nonce with periodic resync.
// OPT-7: Uses per-address locking via NonceManager.mu so BSC and Avalanche
// nonce operations never block each other.
func (e *Executor) getNonce(ctx context.Context, chain string, client *evm.EVMClient, addr common.Address) (uint64, error) {
	// No nonce is reserved for a transaction that cannot be sent.
	if err := txgate.Check(); err != nil {
		return 0, err
	}
	epoch := txgate.Epoch()
	key := chain + ":" + addr.Hex()

	// LoadOrStore atomically: if manager exists, load it; otherwise create and store.
	val, loaded := e.nonceManagers.LoadOrStore(key, &NonceManager{
		chain:   chain,
		address: addr.Hex(),
		pending: make(map[uint64]time.Time),
	})
	manager := val.(*NonceManager)

	// Per-address lock — only this (chain, address) pair is serialized.
	manager.mu.Lock()
	defer manager.mu.Unlock()

	// If newly created, fetch current nonce from chain.
	if !loaded {
		nonce, err := client.GetPendingNonce(ctx, addr)
		if err != nil {
			// Remove the entry so next call retries creation.
			e.nonceManagers.Delete(key)
			return 0, fmt.Errorf("getNonce initial fetch for %s on %s: %w", addr.Hex(), chain, err)
		}
		manager.current = nonce
		manager.epoch = epoch
	} else if manager.epoch != epoch {
		// The gate closed since the last allocation: reserved nonces may be unused.
		nonce, err := client.GetPendingNonce(ctx, addr)
		if err != nil {
			return 0, fmt.Errorf("getNonce resync for %s on %s: %w", addr.Hex(), chain, err)
		}
		manager.current = nonce
		manager.pending = make(map[uint64]time.Time)
		manager.epoch = epoch
	}

	// + Clean stale pending entries, but only
	// resync nonce from chain if majority of pending are stale (not just 1).
	// A single slow TX shouldn't trigger a full nonce resync.
	if len(manager.pending) > 3 {
		staleCount := 0
		for nonce, submittedAt := range manager.pending {
			if time.Since(submittedAt) > limits.Get().Executor.NonceTimeout {
				delete(manager.pending, nonce)
				staleCount++
			}
		}
		// Only resync if majority of pending nonces were stale (>= 3),
		// indicating a systematic issue rather than a single slow TX.
		if staleCount >= 3 {
			chainNonce, err := client.GetPendingNonce(ctx, addr)
			if err == nil && chainNonce > manager.current {
				logger.Warn("Resyncing nonce after multiple stale entries",
					logger.String("chain", chain),
					logger.Uint64("old_nonce", manager.current),
					logger.Uint64("new_nonce", chainNonce),
					logger.Int("stale_count", staleCount),
				)
				manager.current = chainNonce
			}
		}
	}

	nonce := manager.current
	manager.current++
	manager.pending[nonce] = time.Now()

	return nonce, nil
}

// resetNonce forces a resync of the nonce from the chain for the given address.
// Call this after "nonce too high" errors to re-synchronize.
// OPT-7: Uses sync.Map.Delete — no global lock needed.
func (e *Executor) resetNonce(chain string, addr common.Address) {
	key := chain + ":" + addr.Hex()
	e.nonceManagers.Delete(key)
	logger.Info("Nonce manager reset for resync",
		logger.String("chain", chain),
		logger.String("address", addr.Hex()),
	)
}

// waitForConfirmation waits for transaction confirmation
func (e *Executor) waitForConfirmation(ctx context.Context, chain string, client *evm.EVMClient, txHash string) (*types.Receipt, error) {
	timer := time.NewTimer(e.txTimeout)
	defer timer.Stop()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, fmt.Errorf("transaction timeout")
		case <-ticker.C:
			receipt, err := client.GetTransactionReceipt(ctx, txHash)
			if err != nil {
				continue
			}
			if receipt == nil {
				continue
			}

			if receipt.Status == 0 {
				return receipt, fmt.Errorf("transaction reverted")
			}

			return receipt, nil
		}
	}
}

// parseAmountOut parses amount out from receipt logs, filtering for Transfer events
// where the recipient (Topics[2]) matches the wallet address.
func (e *Executor) parseAmountOut(receipt *types.Receipt, tokenOut string, walletAddr common.Address) *big.Int {
	// Look for Transfer event to recipient
	transferEventSig := common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")
	tokenOutAddr := common.HexToAddress(tokenOut)
	walletTopic := common.BytesToHash(walletAddr.Bytes()) // pad to 32 bytes for indexed param

	for _, log := range receipt.Logs {
		if len(log.Topics) < 3 {
			continue
		}
		// Topics[0] = Transfer sig, Topics[1] = from, Topics[2] = to
		if log.Topics[0] == transferEventSig && log.Address == tokenOutAddr && log.Topics[2] == walletTopic {
			if len(log.Data) >= 32 {
				return new(big.Int).SetBytes(log.Data[:32])
			}
		}
	}

	return big.NewInt(0)
}

// calculateExpectedOutput calculates expected output from reserves.
// Determines direction by comparing TokenIn address to pool token ordering:
// In UniV2-style pools, Reserve0 corresponds to the lower-address token (token0).
func (e *Executor) calculateExpectedOutput(amountIn *big.Int, leg *detector.TradeLeg) *big.Int {
	if leg.Reserves == nil || leg.Reserves.Reserve0 == nil || leg.Reserves.Reserve1 == nil {
		return big.NewInt(0)
	}

	// Determine direction: if TokenIn is the lower address, it's token0 → Reserve0 is reserveIn.
	// Otherwise TokenIn is token1 → Reserve1 is reserveIn.
	reserveIn := leg.Reserves.Reserve0
	reserveOut := leg.Reserves.Reserve1

	tokenInAddr := strings.ToLower(leg.TokenIn)
	tokenOutAddr := strings.ToLower(leg.TokenOut)
	if tokenInAddr > tokenOutAddr {
		// TokenIn is the higher address (token1), so Reserve1 is reserveIn
		reserveIn = leg.Reserves.Reserve1
		reserveOut = leg.Reserves.Reserve0
	}

	// AMM formula: amountOut = (amountIn * 997 * reserveOut) / (reserveIn * 1000 + amountIn * 997)
	// Apply fee (0.3%)
	amountInWithFee := new(big.Int).Mul(amountIn, big.NewInt(997))
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
	denominator := new(big.Int).Add(
		new(big.Int).Mul(reserveIn, big.NewInt(1000)),
		amountInWithFee,
	)

	return new(big.Int).Div(numerator, denominator)
}

// executeTON executes an opportunity on TON
func (e *Executor) executeTON(ctx context.Context, req *ExecutionRequest, result *ExecutionResult) error {
	opp := req.Opportunity

	// Validate wallet is available
	if e.tonClient == nil {
		return fmt.Errorf("TON client not initialized")
	}

	wallet := e.tonClient.GetWallet()
	if wallet == nil {
		return fmt.Errorf("TON wallet not loaded")
	}

	logger.Info("Executing TON opportunity",
		logger.String("id", opp.ID),
		logger.Int("legs", len(opp.Path)),
	)

	// Get TON API
	api, err := e.tonClient.GetAPI()
	if err != nil {
		return fmt.Errorf("failed to get TON API: %w", err)
	}

	// Check TON wallet balance before execution
	walletBalance, err := wallet.GetBalance(ctx)
	if err != nil {
		return fmt.Errorf("failed to get TON wallet balance: %w", err)
	}

	// Execute each leg of the trade
	var currentAmount *big.Int
	if req.AmountIn != nil {
		currentAmount = req.AmountIn
	} else if opp.OptimalAmountIn != nil {
		currentAmount = opp.OptimalAmountIn
	} else {
		return fmt.Errorf("no amount specified for execution")
	}

	// Estimate total gas needed (sum of all legs)
	totalGasNeeded := big.NewInt(0)
	for _, leg := range opp.Path {
		switch leg.DEX {
		case "dedust":
			totalGasNeeded.Add(totalGasNeeded, big.NewInt(200000000)) // 0.2 TON
		case "stonfi":
			totalGasNeeded.Add(totalGasNeeded, big.NewInt(400000000)) // 0.4 TON
		default:
			totalGasNeeded.Add(totalGasNeeded, big.NewInt(300000000)) // 0.3 TON
		}
	}

	// Check if wallet has enough for gas + amount (for native TON swaps)
	minBalance := new(big.Int).Add(currentAmount, totalGasNeeded)
	if walletBalance.Cmp(minBalance) < 0 {
		return fmt.Errorf("insufficient TON balance: have %s, need at least %s (amount + gas)",
			walletBalance.String(), minBalance.String())
	}

	// Get account state BEFORE sending for real confirmation tracking
	accountState, err := e.tonClient.GetAccountState(ctx, wallet.AddressString())
	if err != nil {
		return fmt.Errorf("failed to get pre-trade account state: %w", err)
	}
	preTradeLastLT := accountState.LastTxLT
	preTradeLastHash := accountState.LastTxHash

	for i, leg := range opp.Path {
		legResult := &LegResult{
			Index:    i,
			DEX:      leg.DEX,
			TokenIn:  leg.TokenIn,
			TokenOut: leg.TokenOut,
			AmountIn: currentAmount,
			Status:   ExecutionStatusPending,
		}
		result.Legs[i] = legResult

		logger.Info("Executing TON leg",
			logger.Int("leg", i),
			logger.String("dex", leg.DEX),
			logger.String("token_in", leg.TokenIn),
			logger.String("token_out", leg.TokenOut),
			logger.String("amount_in", currentAmount.String()),
		)

		// Execute swap based on DEX
		var amountOut *big.Int
		var txHash string
		var execErr error

		switch leg.DEX {
		case "dedust":
			amountOut, txHash, execErr = e.executeTONSwapDedust(ctx, api, wallet, leg, currentAmount, preTradeLastLT, preTradeLastHash)
		case "stonfi":
			amountOut, txHash, execErr = e.executeTONSwapStonfi(ctx, api, wallet, leg, currentAmount, preTradeLastLT, preTradeLastHash)
		default:
			execErr = fmt.Errorf("unsupported TON DEX: %s", leg.DEX)
		}

		if execErr != nil {
			legResult.Status = ExecutionStatusFailed
			legResult.Error = execErr.Error()
			return fmt.Errorf("leg %d failed: %w", i, execErr)
		}

		legResult.Status = ExecutionStatusConfirmed
		legResult.TxHash = txHash
		legResult.AmountOut = amountOut
		result.TxHashes = append(result.TxHashes, txHash)

		// Use output as input for next leg
		currentAmount = amountOut

		// Update pre-trade LT for next leg's confirmation tracking
		updatedState, err := e.tonClient.GetAccountState(ctx, wallet.AddressString())
		if err == nil {
			preTradeLastLT = updatedState.LastTxLT
			preTradeLastHash = updatedState.LastTxHash
		}

		logger.Info("TON leg completed",
			logger.Int("leg", i),
			logger.String("tx_hash", txHash),
			logger.String("amount_out", amountOut.String()),
		)
	}

	// TON-16 Calculate gas cost and verify profit
	result.Status = ExecutionStatusConfirmed
	result.AmountIn = req.AmountIn
	if result.AmountIn == nil {
		result.AmountIn = opp.OptimalAmountIn
	}
	result.AmountOut = currentAmount

	// Track gas cost in nanoTON
	result.GasUsed = totalGasNeeded.Uint64()

	// Estimate gas cost in USD (nanoTON → TON → USD)
	gasTONDecimal := decimal.NewFromBigInt(totalGasNeeded, 0).Div(decimal.NewFromInt(1_000_000_000))
	// Try to get real TON price from state for gas cost estimation
	if tonPriceFloat, ok := e.state.GetPriceFloat("ton", "dedust",
		"EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c",
		"EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs"); ok && tonPriceFloat > 0 {
		result.GasCostUSD = gasTONDecimal.Mul(decimal.NewFromFloat(tonPriceFloat))
	} else {
		result.GasCostUSD = gasTONDecimal.Mul(decimal.NewFromFloat(5.0)) // conservative fallback
	}

	// Calculate actual profit
	if result.AmountIn != nil && result.AmountOut != nil {
		profitNative := new(big.Int).Sub(result.AmountOut, result.AmountIn)
		profitAfterGasNative := new(big.Int).Sub(profitNative, totalGasNeeded)

		// Convert to USD for logging
		profitTON := decimal.NewFromBigInt(profitAfterGasNative, 0).Div(decimal.NewFromInt(1_000_000_000))
		if !gasTONDecimal.IsZero() {
			result.ActualProfitUSD = profitTON.Mul(result.GasCostUSD.Div(gasTONDecimal)) // use same $/TON rate
		} else {
			// Gas is zero — use fallback TON price ($5) for profit conversion
			result.ActualProfitUSD = profitTON.Mul(decimal.NewFromFloat(5.0))
		}

		logger.Info("TON execution completed — profit calculation",
			logger.String("opp_id", opp.ID),
			logger.String("amount_in", result.AmountIn.String()),
			logger.String("amount_out", result.AmountOut.String()),
			logger.String("gas_cost_usd", result.GasCostUSD.String()),
			logger.String("profit_after_gas_nanoton", profitAfterGasNative.String()),
			logger.String("actual_profit_usd", result.ActualProfitUSD.String()),
		)

		if profitAfterGasNative.Sign() < 0 {
			logger.Warn("TON trade was NET NEGATIVE after gas!",
				logger.String("opp_id", opp.ID),
				logger.String("loss_nanoton", profitAfterGasNative.String()),
				logger.String("loss_usd", result.ActualProfitUSD.String()),
			)
		}
	}

	if len(result.TxHashes) > 0 {
		result.TxHash = result.TxHashes[0]
	}

	return nil
}

// executeTONSwapDedust executes a swap on DeDust
// EXE-04 + Real confirmation via ListTransactions + actual output from tx
func (e *Executor) executeTONSwapDedust(
	ctx context.Context,
	api tonapi.APIClientWrapped,
	wallet *ton.Wallet,
	leg *detector.TradeLeg,
	amountIn *big.Int,
	preTradeLastLT uint64,
	preTradeLastHash []byte,
) (*big.Int, string, error) {
	// Parse token addresses
	var tokenIn, tokenOut *address.Address
	var err error

	if leg.TokenIn == "native" || leg.TokenIn == "TON" {
		tokenIn = nil // Native TON
	} else {
		tokenIn, err = address.ParseAddr(leg.TokenIn)
		if err != nil {
			return nil, "", fmt.Errorf("invalid token_in address: %w", err)
		}
	}

	if leg.TokenOut == "native" || leg.TokenOut == "TON" {
		tokenOut = nil
	} else {
		tokenOut, err = address.ParseAddr(leg.TokenOut)
		if err != nil {
			return nil, "", fmt.Errorf("invalid token_out address: %w", err)
		}
	}

	// Create DeDust client
	dedustClient, err := dex.NewDedustClient(api, &e.config.Chains.TON.DEX.Dedust)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create DeDust client: %w", err)
	}

	// Calculate min amount out using configured slippage (use output-based slippage)
	slippageInt := e.defaultSlippage.Mul(decimal.NewFromInt(100)).IntPart()
	slippageFactor := big.NewInt(10000 - slippageInt) // e.g., 9700 for 3% slippage

	// Build swap transaction
	swapParams := &dex.SwapParams{
		TokenIn:  tokenIn,
		TokenOut: tokenOut,
		AmountIn: amountIn,
		// MinAmountOut will be set after getting expected output
		Recipient: wallet.Address(),
	}

	swapTx, err := dedustClient.BuildSwapTransaction(ctx, swapParams)
	if err != nil {
		return nil, "", fmt.Errorf("failed to build swap transaction: %w", err)
	}

	// Set min amount out based on expected output (not input!)
	if swapTx.ExpectedOut != nil && swapTx.ExpectedOut.Sign() > 0 {
		minOut := new(big.Int).Mul(swapTx.ExpectedOut, slippageFactor)
		minOut.Div(minOut, big.NewInt(10000))
		swapParams.MinAmountOut = minOut
		swapTx.MinAmountOut = minOut
	} else {
		return nil, "", fmt.Errorf("DeDust did not return expected output — cannot set slippage protection")
	}

	// Convert to ton.SwapTransaction
	tonSwapTx := &ton.SwapTransaction{
		PoolAddress:   swapTx.PoolAddress,
		TokenIn:       swapTx.TokenIn,
		TokenOut:      swapTx.TokenOut,
		AmountIn:      swapTx.AmountIn,
		MinAmountOut:  swapTx.MinAmountOut,
		ExpectedOut:   swapTx.ExpectedOut,
		Payload:       swapTx.Payload,
		GasAmount:     swapTx.GasAmount,
		ForwardAmount: swapTx.ForwardAmount,
	}

	// Send transaction
	txHash, err := wallet.SendSwapTransaction(ctx, tonSwapTx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to send transaction: %w", err)
	}

	// Wait for REAL transaction confirmation using ListTransactions
	txInfo, err := e.tonClient.WaitForTransaction(ctx, wallet.Address(), preTradeLastLT, preTradeLastHash, e.txTimeout)
	if err != nil {
		return nil, txHash, fmt.Errorf("transaction not confirmed: %w", err)
	}

	if !txInfo.Success {
		return nil, txHash, fmt.Errorf("TON transaction failed with exit code %d", txInfo.ExitCode)
	}

	// Extract ACTUAL output from transaction, not ExpectedOut
	actualOut := e.extractTONSwapOutput(txInfo, tokenOut)
	if actualOut == nil || actualOut.Sign() <= 0 {
		// Fallback: if we cannot parse actual output, use expected but log warning
		logger.Warn("Could not extract actual output from TON tx, using expected output",
			logger.String("tx_hash", txHash),
			logger.String("expected_out", swapTx.ExpectedOut.String()),
		)
		actualOut = swapTx.ExpectedOut
	}

	return actualOut, txHash, nil
}

// executeTONSwapStonfi executes a swap on STON.fi
// EXE-04 + Real confirmation via ListTransactions + actual output from tx
func (e *Executor) executeTONSwapStonfi(
	ctx context.Context,
	api tonapi.APIClientWrapped,
	wallet *ton.Wallet,
	leg *detector.TradeLeg,
	amountIn *big.Int,
	preTradeLastLT uint64,
	preTradeLastHash []byte,
) (*big.Int, string, error) {
	// Parse token addresses (STON.fi uses pTON pseudo-address for native TON, not nil)
	var tokenIn, tokenOut *address.Address
	var err error

	if leg.TokenIn == "native" || leg.TokenIn == "TON" || strings.EqualFold(leg.TokenIn, "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c") {
		tokenIn = dex.TONAddressSTONfi // pTON pseudo-address
	} else {
		tokenIn, err = address.ParseAddr(leg.TokenIn)
		if err != nil {
			return nil, "", fmt.Errorf("invalid token_in address: %w", err)
		}
	}

	if leg.TokenOut == "native" || leg.TokenOut == "TON" || strings.EqualFold(leg.TokenOut, "EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c") {
		tokenOut = dex.TONAddressSTONfi // pTON pseudo-address
	} else {
		tokenOut, err = address.ParseAddr(leg.TokenOut)
		if err != nil {
			return nil, "", fmt.Errorf("invalid token_out address: %w", err)
		}
	}

	// Create STON.fi client
	stonfiClient, err := dex.NewSTONfiClient(api, &e.config.Chains.TON.DEX.STONfi)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create STON.fi client: %w", err)
	}

	// Calculate min amount out using configured slippage (use output-based slippage)
	slippageInt := e.defaultSlippage.Mul(decimal.NewFromInt(100)).IntPart()
	slippageFactor := big.NewInt(10000 - slippageInt)

	// Build swap transaction
	swapParams := &dex.SwapParams{
		TokenIn:   tokenIn,
		TokenOut:  tokenOut,
		AmountIn:  amountIn,
		Recipient: wallet.Address(),
		QueryID:   uint64(time.Now().UnixNano()),
	}

	swapTx, err := stonfiClient.BuildSwapTransaction(ctx, swapParams)
	if err != nil {
		return nil, "", fmt.Errorf("failed to build swap transaction: %w", err)
	}

	// Set min amount out based on expected output
	if swapTx.ExpectedOut != nil && swapTx.ExpectedOut.Sign() > 0 {
		minOut := new(big.Int).Mul(swapTx.ExpectedOut, slippageFactor)
		minOut.Div(minOut, big.NewInt(10000))
		swapTx.MinAmountOut = minOut
	} else {
		return nil, "", fmt.Errorf("STON.fi did not return expected output — cannot set slippage protection")
	}

	// Convert to ton.SwapTransaction
	tonSwapTx := &ton.SwapTransaction{
		PoolAddress:   swapTx.PoolAddress,
		TokenIn:       swapTx.TokenIn,
		TokenOut:      swapTx.TokenOut,
		AmountIn:      swapTx.AmountIn,
		MinAmountOut:  swapTx.MinAmountOut,
		ExpectedOut:   swapTx.ExpectedOut,
		Payload:       swapTx.Payload,
		GasAmount:     swapTx.GasAmount,
		ForwardAmount: swapTx.ForwardAmount,
	}

	// Send transaction
	txHash, err := wallet.SendSwapTransaction(ctx, tonSwapTx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to send transaction: %w", err)
	}

	// Wait for REAL transaction confirmation
	txInfo, err := e.tonClient.WaitForTransaction(ctx, wallet.Address(), preTradeLastLT, preTradeLastHash, e.txTimeout)
	if err != nil {
		return nil, txHash, fmt.Errorf("transaction not confirmed: %w", err)
	}

	if !txInfo.Success {
		return nil, txHash, fmt.Errorf("TON transaction failed with exit code %d", txInfo.ExitCode)
	}

	// Extract ACTUAL output from transaction
	actualOut := e.extractTONSwapOutput(txInfo, tokenOut)
	if actualOut == nil || actualOut.Sign() <= 0 {
		logger.Warn("Could not extract actual output from TON tx, using expected output",
			logger.String("tx_hash", txHash),
			logger.String("expected_out", swapTx.ExpectedOut.String()),
		)
		actualOut = swapTx.ExpectedOut
	}

	return actualOut, txHash, nil
}

// extractTONSwapOutput extracts the actual swap output amount from a TON transaction
// Use real transaction data instead of expected output
// TON-17 Iterate ALL out messages and find the largest value/jetton transfer,
// not just the first one (first may be gas refund or fee message)
func (e *Executor) extractTONSwapOutput(txInfo *ton.TransactionInfo, tokenOut *address.Address) *big.Int {
	if txInfo == nil {
		return nil
	}

	// For native TON output (tokenOut == nil or pTON pseudo-address), find the LARGEST outgoing value
	isNativeTONOut := tokenOut == nil || dex.IsTONAddress(tokenOut)

	if isNativeTONOut {
		var maxValue *big.Int
		for _, outMsg := range txInfo.OutMsgs {
			if outMsg == nil || outMsg.Value == nil || outMsg.Value.Sign() <= 0 {
				continue
			}
			// Take the largest outgoing value (swap output is typically > gas refund)
			if maxValue == nil || outMsg.Value.Cmp(maxValue) > 0 {
				maxValue = outMsg.Value
			}
		}
		return maxValue
	}

	// For jetton output, find ALL transfer_notification opcodes and take the largest
	var maxJettonAmount *big.Int
	for _, outMsg := range txInfo.OutMsgs {
		if outMsg == nil {
			continue
		}
		if outMsg.Opcode == ton.OpTransferNotify && len(outMsg.Body) > 0 {
			jettonAmount := parseJettonTransferNotification(outMsg.Body)
			if jettonAmount != nil && jettonAmount.Sign() > 0 {
				if maxJettonAmount == nil || jettonAmount.Cmp(maxJettonAmount) > 0 {
					maxJettonAmount = jettonAmount
				}
			}
		}
	}

	return maxJettonAmount
}

// parseJettonTransferNotification parses the body of a transfer_notification message
// to extract the actual jetton amount. Body format: query_id (64) + amount (Coins) + sender_addr
func parseJettonTransferNotification(body []byte) *big.Int {
	if len(body) == 0 {
		return nil
	}

	c, err := cell.FromBOC(body)
	if err != nil {
		return nil
	}

	slice := c.BeginParse()

	// Skip query_id (64 bits)
	_, err = slice.LoadUInt(64)
	if err != nil {
		return nil
	}

	// Load amount (Coins = VarUInt16)
	amount, err := slice.LoadBigCoins()
	if err != nil {
		return nil
	}

	return amount
}

// monitorPendingTransactions monitors pending transactions
func (e *Executor) monitorPendingTransactions() {
	defer e.wg.Done()

	ticker := time.NewTicker(limits.Get().Executor.PendingMonitorInterval)
	defer ticker.Stop()

	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			e.checkPendingTransactions()
		}
	}
}

// checkPendingTransactions checks status of pending transactions
func (e *Executor) checkPendingTransactions() {
	e.pendingMu.RLock()
	pending := make([]*ExecutionResult, 0, len(e.pending))
	for _, r := range e.pending {
		pending = append(pending, r)
	}
	e.pendingMu.RUnlock()

	e.updateStats(func(s *ExecutorStats) {
		s.PendingTransactions = len(pending)
	})

	metrics.Get().PendingTransactions.Set(float64(len(pending)))
}

// updateStats safely updates statistics
func (e *Executor) updateStats(updater func(*ExecutorStats)) {
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	updater(&e.stats)
}

// GetStats returns executor statistics
func (e *Executor) GetStats() ExecutorStats {
	e.statsMu.RLock()
	defer e.statsMu.RUnlock()
	return e.stats
}

// SetTradeCallback sets the callback for completed trades (for brain learning)
func (e *Executor) SetTradeCallback(callback func(trade *TradeResult)) {
	e.tradeCbMu.Lock()
	defer e.tradeCbMu.Unlock()
	e.tradeCallback = callback
	logger.Info("Trade callback set for executor (brain learning)")
}

// SetTradeSaver sets the callback for persisting execution results to storage.
func (e *Executor) SetTradeSaver(saver func(result *ExecutionResult)) {
	e.tradeSaverMu.Lock()
	defer e.tradeSaverMu.Unlock()
	e.tradeSaver = saver
	logger.Info("Trade saver set for executor (persistence)")
}

// GetTradeCallback returns the current trade callback (for wrapping/chaining).
func (e *Executor) GetTradeCallback() func(trade *TradeResult) {
	e.tradeCbMu.RLock()
	defer e.tradeCbMu.RUnlock()
	return e.tradeCallback
}

// SetAlertCallback sets the callback for critical alerts (Telegram, etc.)
func (e *Executor) SetAlertCallback(callback func(severity string, message string)) {
	e.alertCbMu.Lock()
	defer e.alertCbMu.Unlock()
	e.alertCallback = callback
	logger.Info("Alert callback set for executor")
}

// sendAlert sends a critical alert via callback (Telegram, etc.)
func (e *Executor) sendAlert(severity string, message string) {
	e.alertCbMu.RLock()
	cb := e.alertCallback
	e.alertCbMu.RUnlock()
	if cb != nil {
		cb(severity, message)
	}
}

// notifyTradeComplete notifies the brain of a completed trade
func (e *Executor) notifyTradeComplete(result *ExecutionResult) {
	e.tradeCbMu.RLock()
	callback := e.tradeCallback
	e.tradeCbMu.RUnlock()

	if callback == nil {
		return
	}

	// Convert to TradeResult and call callback
	tradeResult := result.ToTradeResult()
	go callback(tradeResult)
}

// ResultChan returns the result channel
func (e *Executor) ResultChan() <-chan *ExecutionResult {
	return e.resultChan
}

// PublishResult pushes an ExecutionResult to the result channel for WS broadcast.
// Used by on-chain executors (Base, Arbitrum, Avalanche) that bypass Execute()
// but still need their trade results to reach the brain, risk manager,
// and frontend via the "trade_update" WS message.
func (e *Executor) PublishResult(result *ExecutionResult) {
	if result == nil {
		return
	}

	// On-chain executors bypass Execute(), so we must manually trigger
	// the trade completion notification here.
	e.notifyTradeComplete(result)

	// Persist to storage (ClickHouse) — fire and forget in goroutine
	e.tradeSaverMu.RLock()
	saver := e.tradeSaver
	e.tradeSaverMu.RUnlock()
	if saver != nil {
		go saver(result)
	}

	if !e.sendResult(result) {
		chain := ""
		if result.Opportunity != nil {
			chain = result.Opportunity.Chain
		}
		logger.Warn("Failed to publish on-chain execution result (stopped or channel full)",
			logger.String("tx_hash", result.TxHash),
			logger.String("chain", chain),
		)
	}
}

// Pause pauses the executor
func (e *Executor) Pause() {
	e.paused.Store(true)
	logger.Info("Executor paused")
}

// Resume resumes the executor
func (e *Executor) Resume() {
	e.paused.Store(false)
	logger.Info("Executor resumed")
}

// IsPaused returns true if executor is paused
func (e *Executor) IsPaused() bool {
	return e.paused.Load()
}

// GetPendingTrades returns all pending trades
func (e *Executor) GetPendingTrades() []*ExecutionResult {
	e.pendingMu.RLock()
	defer e.pendingMu.RUnlock()

	result := make([]*ExecutionResult, 0, len(e.pending))
	for _, r := range e.pending {
		result = append(result, r)
	}
	return result
}

// CancelTrade cancels a pending trade
func (e *Executor) CancelTrade(ctx context.Context, tradeID string) error {
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()

	if trade, exists := e.pending[tradeID]; exists {
		trade.Status = ExecutionStatusCancelled
		trade.Error = "cancelled by user"
		delete(e.pending, tradeID)
		logger.Info("Trade cancelled", logger.String("tradeID", tradeID))
		return nil
	}

	return fmt.Errorf("trade not found: %s", tradeID)
}

// WaitForPendingTrades waits for all pending trades to complete
func (e *Executor) WaitForPendingTrades(ctx context.Context, timeout time.Duration) error {
	deadline := time.After(timeout)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("timeout waiting for pending trades")
		case <-ticker.C:
			e.pendingMu.RLock()
			count := len(e.pending)
			e.pendingMu.RUnlock()

			if count == 0 {
				return nil
			}
		}
	}
}

// GetActiveWorkerCount returns the number of active workers
func (e *Executor) GetActiveWorkerCount() int {
	e.pendingMu.RLock()
	defer e.pendingMu.RUnlock()
	return len(e.pending)
}

// estimateOPStackL1FeeUSD queries the OP Stack GasPriceOracle to estimate L1 data fee in USD.
// Works for Base, Optimism, and other OP Stack L2s.
// Returns zero if the oracle query fails (caller should use fallback).
func (e *Executor) estimateOPStackL1FeeUSD(chain string) decimal.Decimal {
	client, ok := e.evmClients[chain]
	if !ok || client == nil {
		return decimal.Zero
	}

	// Get ETH price for USD conversion
	nativePrice, ok := e.state.GetNativeTokenPrice(chain)
	if !ok || nativePrice.IsZero() {
		return decimal.Zero
	}

	// GasPriceOracle predeploy address (same on all OP Stack L2s)
	oracleAddr := common.HexToAddress("0x420000000000000000000000000000000000000F")

	// Function selectors:
	// l1BaseFee()  → 0x519b4bd3
	// overhead()   → 0x0c18c162
	// scalar()     → 0xf45e65d8
	l1BaseFeeSel := common.Hex2Bytes("519b4bd3")
	overheadSel := common.Hex2Bytes("0c18c162")
	scalarSel := common.Hex2Bytes("f45e65d8")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Fetch l1BaseFee
	result, err := client.CallContract(ctx, ethereum.CallMsg{
		To:   &oracleAddr,
		Data: l1BaseFeeSel,
	})
	if err != nil || len(result) < 32 {
		return decimal.Zero
	}
	l1BaseFee := new(big.Int).SetBytes(result[:32])

	// Fetch overhead
	result, err = client.CallContract(ctx, ethereum.CallMsg{
		To:   &oracleAddr,
		Data: overheadSel,
	})
	if err != nil || len(result) < 32 {
		return decimal.Zero
	}
	overhead := new(big.Int).SetBytes(result[:32])

	// Fetch scalar
	result, err = client.CallContract(ctx, ethereum.CallMsg{
		To:   &oracleAddr,
		Data: scalarSel,
	})
	if err != nil || len(result) < 32 {
		return decimal.Zero
	}
	scalar := new(big.Int).SetBytes(result[:32])

	// Estimated calldata gas for ~600 bytes calldata (16 gas per non-zero byte)
	txDataGas := big.NewInt(9600) // 600 bytes * 16

	// totalGas = txDataGas + overhead
	totalGas := new(big.Int).Add(txDataGas, overhead)

	// l1FeeWei = l1BaseFee * totalGas * scalar / 1e6
	l1FeeWei := new(big.Int).Mul(l1BaseFee, totalGas)
	l1FeeWei.Mul(l1FeeWei, scalar)
	l1FeeWei.Div(l1FeeWei, big.NewInt(1_000_000))

	// Convert wei to ETH, then to USD
	weiPerEth := decimal.New(1, 18)
	l1FeeETH := decimal.NewFromBigInt(l1FeeWei, 0).Div(weiPerEth)
	return l1FeeETH.Mul(nativePrice)
}
