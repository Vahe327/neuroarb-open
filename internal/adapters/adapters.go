package adapters

import (
	"context"
	"time"

	"github.com/shopspring/decimal"
	"neuroarb/internal/detector"
	"neuroarb/internal/executor"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/models"
	"neuroarb/internal/risk"
	"neuroarb/internal/scanner"
	"neuroarb/internal/security"
)

// OpportunityStorageAdapter adapts clickhouse.TradeStorage to detector.OpportunityStorage
type OpportunityStorageAdapter struct {
	storage OpportunityStorageInterface
}

// OpportunityStorageInterface defines what we need from clickhouse.TradeStorage
type OpportunityStorageInterface interface {
	SaveOpportunity(ctx context.Context, opp *models.Opportunity) error
	GetOpportunityHistory(ctx context.Context, chain, oppType string, minProfit decimal.Decimal, offset, limit int) ([]*interfaces.Opportunity, int64, error)
}

// NewOpportunityStorageAdapter creates a new opportunity storage adapter
func NewOpportunityStorageAdapter(storage OpportunityStorageInterface) *OpportunityStorageAdapter {
	return &OpportunityStorageAdapter{storage: storage}
}

// SaveOpportunity saves an opportunity by converting detector.Opportunity to models.Opportunity
func (a *OpportunityStorageAdapter) SaveOpportunity(ctx context.Context, opp *detector.Opportunity) error {
	if a.storage == nil || opp == nil {
		return nil
	}

	// Collect DEXes from path
	dexes := make([]string, 0)
	if len(opp.Path) > 0 {
		for _, leg := range opp.Path {
			if leg != nil {
				dexes = append(dexes, leg.DEX)
			}
		}
	}

	// Calculate net profit
	netProfitUSD := opp.EstimatedProfitUSD.Sub(opp.EstimatedGasUSD)

	// Convert detector.Opportunity to models.Opportunity
	modelOpp := &models.Opportunity{
		ID:                 opp.ID,
		Chain:              models.ChainType(opp.Chain),
		Type:               models.TradeType(opp.Type),
		Tokens:             opp.Tokens,
		Dexes:              dexes,
		SpreadPercent:      opp.SpreadPct,
		LiquidityUsd:       opp.AvailableLiquidityUSD,
		EstimatedProfitUsd: opp.EstimatedProfitUSD,
		GasCostUsd:         opp.EstimatedGasUSD,
		NetProfitUsd:       netProfitUSD,
		SafetyScore:        100, // Default safety score
		Timestamp:          opp.DetectedAt,
		ExpiresAt:          opp.ExpiresAt,
	}

	return a.storage.SaveOpportunity(ctx, modelOpp)
}

// GetOpportunityHistory gets opportunity history
func (a *OpportunityStorageAdapter) GetOpportunityHistory(ctx context.Context, chain, oppType string, minProfit decimal.Decimal, offset, limit int) ([]*interfaces.Opportunity, int64, error) {
	if a.storage == nil {
		return nil, 0, nil
	}
	return a.storage.GetOpportunityHistory(ctx, chain, oppType, minProfit, offset, limit)
}

// DetectorAdapter adapts detector.Detector to interfaces.OpportunityProvider
type DetectorAdapter struct {
	detector *detector.Detector
}

// NewDetectorAdapter creates a new detector adapter
func NewDetectorAdapter(d *detector.Detector) *DetectorAdapter {
	return &DetectorAdapter{detector: d}
}

// GetOpportunities returns all active opportunities
func (a *DetectorAdapter) GetOpportunities() []*interfaces.Opportunity {
	if a.detector == nil {
		return nil
	}
	opps := a.detector.GetOpportunities()
	result := make([]*interfaces.Opportunity, len(opps))
	for i, opp := range opps {
		result[i] = convertOpportunity(opp)
	}
	return result
}

// GetOpportunity returns a single opportunity by ID
func (a *DetectorAdapter) GetOpportunity(id string) (*interfaces.Opportunity, bool) {
	if a.detector == nil {
		return nil, false
	}
	opp, ok := a.detector.GetOpportunity(id)
	if !ok {
		return nil, false
	}
	return convertOpportunity(opp), true
}

// GetOpportunityHistory returns historical opportunities
func (a *DetectorAdapter) GetOpportunityHistory(ctx context.Context, chain, oppType string, minProfit decimal.Decimal, offset, limit int) ([]*interfaces.Opportunity, int64, error) {
	if a.detector == nil {
		return nil, 0, nil
	}
	return a.detector.GetOpportunityHistory(ctx, chain, oppType, minProfit, offset, limit)
}

// OpportunityChan returns the opportunity channel
func (a *DetectorAdapter) OpportunityChan() <-chan *interfaces.Opportunity {
	// Create a channel that converts detector opportunities to interface opportunities
	if a.detector == nil {
		ch := make(chan *interfaces.Opportunity)
		close(ch)
		return ch
	}

	outChan := make(chan *interfaces.Opportunity, 100)
	go func() {
		defer close(outChan)
		for opp := range a.detector.OpportunityChan() {
			outChan <- convertOpportunity(opp)
		}
	}()
	return outChan
}

// GetSettings returns detector settings (from client configuration)
func (a *DetectorAdapter) GetSettings() (minSpreadBps int, minProfitUSD, maxSlippagePct, minLiquidityUSD decimal.Decimal) {
	if a.detector == nil {
		return 0, decimal.Zero, decimal.Zero, decimal.Zero
	}
	return a.detector.GetSettings()
}

// convertOpportunity converts detector.Opportunity to interfaces.Opportunity
func convertOpportunity(opp *detector.Opportunity) *interfaces.Opportunity {
	if opp == nil {
		return nil
	}

	iOpp := &interfaces.Opportunity{
		ID:                    opp.ID,
		Type:                  string(opp.Type),
		Status:                string(opp.Status),
		Chain:                 opp.Chain,
		Tokens:                opp.Tokens,
		BaseToken:             opp.BaseToken,
		SpreadPct:             opp.SpreadPct,
		SpreadBps:             opp.SpreadBps,
		EstimatedProfitUSD:    opp.EstimatedProfitUSD,
		EstimatedProfitPct:    opp.EstimatedProfitPct,
		OptimalAmountIn:       opp.OptimalAmountIn,
		OptimalAmountInUSD:    opp.OptimalAmountInUSD,
		EstimatedGasUSD:       opp.EstimatedGasUSD,
		EstimatedGas:          opp.EstimatedGas,
		AvailableLiquidityUSD: opp.AvailableLiquidityUSD,
		LiquidityImpact:       opp.LiquidityImpact,
		DetectedAt:            opp.DetectedAt,
		ExpiresAt:             opp.ExpiresAt,
		ValidityWindow:        opp.ValidityWindow,
		GasPrice:              opp.GasPrice,
	}

	// Convert trade legs
	if len(opp.Path) > 0 {
		iOpp.Path = make([]*interfaces.TradeLeg, len(opp.Path))
		for i, leg := range opp.Path {
			if leg != nil {
				iOpp.Path[i] = &interfaces.TradeLeg{
					Index:       leg.Index,
					DEX:         leg.DEX,
					Pool:        leg.Pool,
					TokenIn:     leg.TokenIn,
					TokenOut:    leg.TokenOut,
					TokenInDec:  leg.TokenInDec,
					TokenOutDec: leg.TokenOutDec,
					Price:       leg.Price,
					PoolFee:     leg.PoolFee,
				}
			}
		}
	}

	return iOpp
}

// ExecutorAdapter adapts executor.Executor to interfaces.TradeExecutor
type ExecutorAdapter struct {
	executor *executor.Executor
}

// NewExecutorAdapter creates a new executor adapter
func NewExecutorAdapter(e *executor.Executor) *ExecutorAdapter {
	return &ExecutorAdapter{executor: e}
}

// Execute executes a trade
func (a *ExecutorAdapter) Execute(ctx context.Context, req *interfaces.ExecutionRequest) (*interfaces.ExecutionResult, error) {
	if a.executor == nil {
		return nil, nil
	}

	// Convert interfaces request to executor request
	execReq := &executor.ExecutionRequest{
		AmountIn: req.AmountIn,
		Deadline: req.Deadline,
	}

	// Convert opportunity
	if req.Opportunity != nil {
		execReq.Opportunity = convertToDetectorOpportunity(req.Opportunity)
	}

	result, err := a.executor.Execute(ctx, execReq)
	if err != nil {
		return nil, err
	}

	return convertExecutionResult(result), nil
}

// IsPaused returns whether executor is paused
func (a *ExecutorAdapter) IsPaused() bool {
	if a.executor == nil {
		return true
	}
	return a.executor.IsPaused()
}

// Pause pauses the executor
func (a *ExecutorAdapter) Pause() {
	if a.executor != nil {
		a.executor.Pause()
	}
}

// Resume resumes the executor
func (a *ExecutorAdapter) Resume() {
	if a.executor != nil {
		a.executor.Resume()
	}
}

// GetPendingTrades returns pending trades
func (a *ExecutorAdapter) GetPendingTrades() []*interfaces.ExecutionResult {
	if a.executor == nil {
		return nil
	}
	pending := a.executor.GetPendingTrades()
	result := make([]*interfaces.ExecutionResult, len(pending))
	for i, p := range pending {
		result[i] = convertExecutionResult(p)
	}
	return result
}

// CancelTrade cancels a trade
func (a *ExecutorAdapter) CancelTrade(ctx context.Context, tradeID string) error {
	if a.executor == nil {
		return nil
	}
	return a.executor.CancelTrade(ctx, tradeID)
}

// WaitForPendingTrades waits for pending trades to complete
func (a *ExecutorAdapter) WaitForPendingTrades(ctx context.Context, timeout time.Duration) error {
	if a.executor == nil {
		return nil
	}
	return a.executor.WaitForPendingTrades(ctx, timeout)
}

// GetActiveWorkerCount returns the number of active workers
func (a *ExecutorAdapter) GetActiveWorkerCount() int {
	if a.executor == nil {
		return 0
	}
	return a.executor.GetActiveWorkerCount()
}

// ResultChan returns the result channel
func (a *ExecutorAdapter) ResultChan() <-chan *interfaces.ExecutionResult {
	if a.executor == nil {
		ch := make(chan *interfaces.ExecutionResult)
		close(ch)
		return ch
	}

	outChan := make(chan *interfaces.ExecutionResult, 100)
	go func() {
		defer close(outChan)
		for res := range a.executor.ResultChan() {
			outChan <- convertExecutionResult(res)
		}
	}()
	return outChan
}

// convertToDetectorOpportunity converts interfaces.Opportunity to detector.Opportunity
func convertToDetectorOpportunity(opp *interfaces.Opportunity) *detector.Opportunity {
	if opp == nil {
		return nil
	}

	dOpp := &detector.Opportunity{
		ID:                    opp.ID,
		Type:                  detector.OpportunityType(opp.Type),
		Status:                detector.OpportunityStatus(opp.Status),
		Chain:                 opp.Chain,
		Tokens:                opp.Tokens,
		BaseToken:             opp.BaseToken,
		SpreadPct:             opp.SpreadPct,
		SpreadBps:             opp.SpreadBps,
		EstimatedProfitUSD:    opp.EstimatedProfitUSD,
		EstimatedProfitPct:    opp.EstimatedProfitPct,
		OptimalAmountIn:       opp.OptimalAmountIn,
		OptimalAmountInUSD:    opp.OptimalAmountInUSD,
		EstimatedGasUSD:       opp.EstimatedGasUSD,
		EstimatedGas:          opp.EstimatedGas,
		AvailableLiquidityUSD: opp.AvailableLiquidityUSD,
		LiquidityImpact:       opp.LiquidityImpact,
		DetectedAt:            opp.DetectedAt,
		ExpiresAt:             opp.ExpiresAt,
		ValidityWindow:        opp.ValidityWindow,
		GasPrice:              opp.GasPrice,
	}

	// Convert trade legs
	if len(opp.Path) > 0 {
		dOpp.Path = make([]*detector.TradeLeg, len(opp.Path))
		for i, leg := range opp.Path {
			if leg != nil {
				dOpp.Path[i] = &detector.TradeLeg{
					Index:       leg.Index,
					DEX:         leg.DEX,
					Pool:        leg.Pool,
					TokenIn:     leg.TokenIn,
					TokenOut:    leg.TokenOut,
					TokenInDec:  leg.TokenInDec,
					TokenOutDec: leg.TokenOutDec,
					Price:       leg.Price,
					PoolFee:     leg.PoolFee,
				}
			}
		}
	}

	return dOpp
}

// convertExecutionResult converts executor.ExecutionResult to interfaces.ExecutionResult
func convertExecutionResult(res *executor.ExecutionResult) *interfaces.ExecutionResult {
	if res == nil {
		return nil
	}

	iResult := &interfaces.ExecutionResult{
		ID:                res.ID,
		OpportunityID:     res.OpportunityID,
		Status:            string(res.Status),
		TxHash:            res.TxHash,
		TxHashes:          res.TxHashes,
		AmountIn:          res.AmountIn,
		AmountOut:         res.AmountOut,
		ExpectedOut:       res.ExpectedOut,
		ExpectedProfitUSD: res.ExpectedProfitUSD,
		ActualProfitUSD:   res.ActualProfitUSD,
		ActualSlippage:    res.ActualSlippage,
		GasUsed:           res.GasUsed,
		GasCostUSD:        res.GasCostUSD,
		ExecutionTime:     res.ExecutionTime,
		Latency:           res.Latency,
		Error:             res.Error,
		SubmittedAt:       res.SubmittedAt,
		ConfirmedAt:       res.ConfirmedAt,
		// Execution tracking fields
		Chain:           res.Chain,
		ExecutionMode:   res.ExecutionMode,
		ContractAddress: res.ContractAddress,
		FlashLoanSource: res.FlashLoanSource,
		GasPrice:        res.GasPrice,
		BlockNumber:     res.BlockNumber,
	}

	// Convert per-leg details from executor.LegResult to interfaces.LegResult
	if len(res.Legs) > 0 {
		iResult.Legs = make([]*interfaces.LegResult, 0, len(res.Legs))
		for _, leg := range res.Legs {
			if leg == nil {
				continue
			}
			iLeg := &interfaces.LegResult{
				Index:    leg.Index,
				DEX:      leg.DEX,
				Pool:     leg.Pool,
				TokenIn:  leg.TokenIn,
				TokenOut: leg.TokenOut,
				GasUsed:  leg.GasUsed,
				TxHash:   leg.TxHash,
				Status:   string(leg.Status),
				Error:    leg.Error,
			}
			// Convert big.Int amounts to string (avoids JSON bigint issues)
			if leg.AmountIn != nil {
				iLeg.AmountIn = leg.AmountIn.String()
			}
			if leg.AmountOut != nil {
				iLeg.AmountOut = leg.AmountOut.String()
			}
			if !leg.Slippage.IsZero() {
				iLeg.Slippage = leg.Slippage.String()
			}
			iResult.Legs = append(iResult.Legs, iLeg)
		}
	}

	return iResult
}

// RiskAdapter adapts risk.Manager to interfaces.RiskManager
type RiskAdapter struct {
	manager *risk.Manager
}

// NewRiskAdapter creates a new risk adapter
func NewRiskAdapter(m *risk.Manager) *RiskAdapter {
	return &RiskAdapter{manager: m}
}

// IsTradingEnabled returns whether trading is enabled
func (a *RiskAdapter) IsTradingEnabled() bool {
	if a.manager == nil {
		return false
	}
	return a.manager.IsTradingEnabled()
}

// EnableTrading enables trading
func (a *RiskAdapter) EnableTrading() {
	if a.manager != nil {
		a.manager.EnableTrading()
	}
}

// DisableTrading disables trading
func (a *RiskAdapter) DisableTrading() {
	if a.manager != nil {
		a.manager.DisableTrading()
	}
}

// CheckTrade checks if a trade is allowed
func (a *RiskAdapter) CheckTrade(amountUSD decimal.Decimal) (bool, string) {
	if a.manager == nil {
		return false, "risk manager not initialized"
	}
	return a.manager.CheckTrade(amountUSD)
}

// GetDailyStats returns daily statistics
func (a *RiskAdapter) GetDailyStats() *interfaces.DailyStats {
	if a.manager == nil {
		return nil
	}
	stats := a.manager.GetDailyStats()
	return &interfaces.DailyStats{
		Date:              stats.Date,
		TradesExecuted:    stats.TradesExecuted,
		TradesSuccessful:  stats.TradesSuccessful,
		TradesFailed:      stats.TradesFailed,
		ProfitUSD:         stats.ProfitUSD,
		LossUSD:           stats.LossUSD,
		NetPnLUSD:         stats.NetPnLUSD,
		VolumeUSD:         stats.VolumeUSD,
		WinRate:           stats.WinRate,
		ConsecutiveLosses: stats.ConsecutiveLosses,
		ConsecutiveWins:   stats.ConsecutiveWins,
		TradesPerHour:     stats.TradesPerHour,
		PeakPnL:           stats.PeakPnL,
		Drawdown:          stats.Drawdown,
		MaxDrawdown:       stats.MaxDrawdown,
	}
}

// GetLimits returns risk limits
func (a *RiskAdapter) GetLimits() *interfaces.RiskLimits {
	if a.manager == nil {
		return nil
	}
	limits := a.manager.GetLimits()
	return &interfaces.RiskLimits{
		MaxPositionUSD:       limits.MaxPositionUSD,
		MaxPositionPct:       limits.MaxPositionPct,
		MaxDailyVolumeUSD:    limits.MaxDailyVolumeUSD,
		MaxDailyLossUSD:      limits.MaxDailyLossUSD,
		MaxDailyLossPct:      limits.MaxDailyLossPct,
		MaxTotalLossUSD:      limits.MaxTotalLossUSD,
		MaxConsecutiveLosses: limits.MaxConsecutiveLosses,
		MaxTradesPerDay:      limits.MaxTradesPerDay,
		MaxTradesPerHour:     limits.MaxTradesPerHour,
		MinTimeBetweenTrades: limits.MinTimeBetweenTrades,
		MaxGasCostUSD:        limits.MaxGasCostUSD,
		MaxGasPriceGwei:      limits.MaxGasPriceGwei,
		MaxSlippagePct:       limits.MaxSlippagePct,
		MaxPriceImpactPct:    limits.MaxPriceImpactPct,
		MinLiquidityUSD:      limits.MinLiquidityUSD,
		MinLiquidityRatio:    limits.MinLiquidityRatio,
		MinSafetyScore:       limits.MinSafetyScore,
		MaxBuyTax:            limits.MaxBuyTax,
		MaxSellTax:           limits.MaxSellTax,
	}
}

// RecordTradeResult records a trade result.
// amountUSD is the input trade amount in USD (used for daily volume tracking).
func (a *RiskAdapter) RecordTradeResult(profitUSD decimal.Decimal, amountUSD decimal.Decimal, success bool) {
	if a.manager != nil {
		a.manager.RecordTradeResult(profitUSD, amountUSD, success)
	}
}

// EmergencyStop stops trading immediately
func (a *RiskAdapter) EmergencyStop(reason string) {
	if a.manager != nil {
		a.manager.EmergencyStop(reason)
	}
}

// EventChan returns the risk event channel
func (a *RiskAdapter) EventChan() <-chan *interfaces.RiskEvent {
	if a.manager == nil {
		ch := make(chan *interfaces.RiskEvent)
		close(ch)
		return ch
	}

	outChan := make(chan *interfaces.RiskEvent, 100)
	go func() {
		defer close(outChan)
		for event := range a.manager.EventChan() {
			outChan <- &interfaces.RiskEvent{
				Type:      string(event.Type),
				Severity:  string(event.Severity),
				Message:   event.Message,
				Data:      event.Data,
				Timestamp: event.Timestamp,
			}
		}
	}()
	return outChan
}

// SecurityAdapter adapts security.Checker to interfaces.SecurityChecker
type SecurityAdapter struct {
	checker *security.Checker
}

// NewSecurityAdapter creates a new security adapter
func NewSecurityAdapter(c *security.Checker) *SecurityAdapter {
	return &SecurityAdapter{checker: c}
}

// CheckToken checks token security
func (a *SecurityAdapter) CheckToken(ctx context.Context, chain, token string) (*interfaces.HoneypotResult, error) {
	if a.checker == nil {
		return nil, nil
	}

	result, err := a.checker.CheckToken(ctx, chain, token)
	if err != nil {
		return nil, err
	}

	return convertHoneypotResult(result), nil
}

// CheckTokenFast performs a cache-only security check (no API calls).
// Returns (result, found). Used in detector hot path to avoid blocking.
func (a *SecurityAdapter) CheckTokenFast(chain, token string) (*interfaces.HoneypotResult, bool) {
	if a.checker == nil {
		return nil, false
	}
	result, found := a.checker.CheckTokenFast(chain, token)
	if !found {
		return nil, false
	}
	return convertHoneypotResult(result), true
}

// IsSafe checks if honeypot result is safe
func (a *SecurityAdapter) IsSafe(result *interfaces.HoneypotResult) bool {
	if a.checker == nil || result == nil {
		return false
	}

	// Convert back to security.HoneypotResult for the check
	secResult := &security.HoneypotResult{
		IsHoneypot:  result.IsHoneypot,
		SafetyScore: result.SafetyScore,
		BuyTax:      result.BuyTax,
		SellTax:     result.SellTax,
		CanBuy:      result.CanBuy,
		CanSell:     result.CanSell,
	}

	return a.checker.IsSafe(secResult)
}

// convertHoneypotResult converts security.HoneypotResult to interfaces.HoneypotResult
func convertHoneypotResult(res *security.HoneypotResult) *interfaces.HoneypotResult {
	if res == nil {
		return nil
	}

	return &interfaces.HoneypotResult{
		Token:            res.Token,
		Chain:            res.Chain,
		IsHoneypot:       res.IsHoneypot,
		SafetyScore:      res.SafetyScore,
		BuyTax:           res.BuyTax,
		SellTax:          res.SellTax,
		Reasons:          res.Reasons,
		CanBuy:           res.CanBuy,
		CanSell:          res.CanSell,
		CheckedAt:        res.CheckedAt,
		CheckedBy:        res.CheckedBy,
		Confidence:       res.Confidence,
		IsVerified:       res.IsVerified,
		HasProxy:         res.HasProxy,
		HasMintFunction:  res.HasMintFunction,
		HasPauseFunction: res.HasPauseFunction,
		HasBlacklist:     res.HasBlacklist,
		OwnerAddress:     res.OwnerAddress,
		IsRenounced:      res.IsRenounced,
		HolderCount:      res.HolderCount,
		TopHolderPct:     res.TopHolderPct,
		CreatorHoldings:  res.CreatorHoldings,
		LiquidityUSD:     res.LiquidityUSD,
		LiquidityLocked:  res.LiquidityLocked,
		LiquidityLockEnd: res.LiquidityLockEnd,
	}
}

// StateManagerAdapter adapts state.StateManager to api.StateSubscriber
type StateManagerAdapter struct {
	stateManager StateManagerInterface
}

// StateManagerInterface defines what we need from state.StateManager
type StateManagerInterface interface {
	Subscribe() <-chan StateUpdate
}

// StateUpdate matches state.StateUpdate
type StateUpdate struct {
	Type      string
	Chain     string
	Key       string
	Data      interface{}
	Timestamp time.Time
}

// StateUpdateMsg matches api.StateUpdateMsg
type StateUpdateMsg struct {
	Type      string
	Chain     string
	Key       string
	Data      interface{}
	Timestamp time.Time
}

// NewStateManagerAdapter creates a new state manager adapter
func NewStateManagerAdapter(sm StateManagerInterface) *StateManagerAdapter {
	return &StateManagerAdapter{stateManager: sm}
}

// Subscribe returns a channel that converts StateUpdate to StateUpdateMsg
func (a *StateManagerAdapter) Subscribe() <-chan StateUpdateMsg {
	outChan := make(chan StateUpdateMsg, 10000)

	if a.stateManager == nil {
		close(outChan)
		return outChan
	}

	go func() {
		defer close(outChan)
		inChan := a.stateManager.Subscribe()
		for update := range inChan {
			msg := StateUpdateMsg{
				Type:      update.Type,
				Chain:     update.Chain,
				Key:       update.Key,
				Data:      update.Data,
				Timestamp: update.Timestamp,
			}
			// Non-blocking send: drop if outChan full to avoid blocking inChan drain
			select {
			case outChan <- msg:
			default:
			}
		}
	}()

	return outChan
}

// ScannerAdapter adapts scanner.Scanner to interfaces.ScannerProvider
type ScannerAdapter struct {
	scanner *scanner.Scanner
}

// NewScannerAdapter creates a new scanner adapter
func NewScannerAdapter(s *scanner.Scanner) *ScannerAdapter {
	return &ScannerAdapter{scanner: s}
}

// GetStatus returns the scanner status converted to the interface type
func (a *ScannerAdapter) GetStatus() *interfaces.ScannerStatus {
	if a.scanner == nil {
		return nil
	}
	status := a.scanner.GetStatus()
	return convertScannerStatus(status)
}

// StatusBroadcastChan returns a channel that converts scanner status
func (a *ScannerAdapter) StatusBroadcastChan() <-chan *interfaces.ScannerStatus {
	if a.scanner == nil {
		ch := make(chan *interfaces.ScannerStatus)
		close(ch)
		return ch
	}

	outChan := make(chan *interfaces.ScannerStatus, 100)
	go func() {
		defer close(outChan)
		for status := range a.scanner.StatusBroadcastChan() {
			outChan <- convertScannerStatus(status)
		}
	}()
	return outChan
}

// GetTokenSymbol resolves a token address to a human-readable symbol
func (a *ScannerAdapter) GetTokenSymbol(chain, address string) string {
	if a.scanner == nil {
		if len(address) > 8 {
			return address[:8] + "..."
		}
		return address
	}
	return a.scanner.GetTokenSymbol(chain, address)
}

// convertScannerStatus converts scanner.ScannerStatus to interfaces.ScannerStatus
func convertScannerStatus(s *scanner.ScannerStatus) *interfaces.ScannerStatus {
	if s == nil {
		return nil
	}

	result := &interfaces.ScannerStatus{
		Running:      s.Running,
		ActiveChains: s.ActiveChains,
		DEXesByChain: s.DEXesByChain,
		Stats: interfaces.ScannerStats{
			PriceUpdates:      s.Stats.PriceUpdates,
			ReservesUpdates:   s.Stats.ReservesUpdates,
			GasUpdates:        s.Stats.GasUpdates,
			BlockUpdates:      s.Stats.BlockUpdates,
			SwapEvents:        s.Stats.SwapEvents,
			SyncEvents:        s.Stats.SyncEvents,
			Errors:            s.Stats.Errors,
			LastUpdateTime:    s.Stats.LastUpdateTime,
			AverageLatencyMs:  s.Stats.AverageLatency.Milliseconds(),
			PoolsMonitored:    s.Stats.PoolsMonitored,
			TokensMonitored:   s.Stats.TokensMonitored,
			ActiveConnections: s.Stats.ActiveConnections,
		},
		Discovery: interfaces.DiscoveryStatus{
			Phase:         s.Discovery.Phase,
			CurrentChain:  s.Discovery.CurrentChain,
			CurrentDEX:    s.Discovery.CurrentDEX,
			TotalPools:    s.Discovery.TotalPools,
			CommonPairs:   s.Discovery.CommonPairs,
			StartedAt:     s.Discovery.StartedAt,
			LastUpdate:    s.Discovery.LastUpdate,
			Message:       s.Discovery.Message,
			ChainProgress: make(map[string]*interfaces.ChainDiscovery),
		},
	}

	// Convert chain progress
	for chain, cp := range s.Discovery.ChainProgress {
		if cp == nil {
			continue
		}
		icp := &interfaces.ChainDiscovery{
			Chain:       cp.Chain,
			TotalPools:  cp.TotalPools,
			CommonPairs: cp.CommonPairs,
			Status:      cp.Status,
			Error:       cp.Error,
			DEXes:       make(map[string]*interfaces.DEXDiscovery),
		}
		for dex, dd := range cp.DEXes {
			if dd == nil {
				continue
			}
			icp.DEXes[dex] = &interfaces.DEXDiscovery{
				DEX:           dd.DEX,
				PoolsFound:    dd.PoolsFound,
				HoneypotPools: dd.HoneypotPools,
				ActivePools:   dd.ActivePools,
				Status:        dd.Status,
				Error:         dd.Error,
				TopPairs:      dd.TopPairs,
			}
		}
		result.Discovery.ChainProgress[chain] = icp
	}

	return result
}

// RiskPersistenceAdapter adapts clickhouse.RiskStatsStorage to risk.DailyStatsPersistence.
// Uses save/load function closures to avoid circular imports between clickhouse and risk packages.
type RiskPersistenceAdapter struct {
	saveFn func(ctx context.Context, state *risk.PersistentDailyState) error
	loadFn func(ctx context.Context) (*risk.PersistentDailyState, error)
}

// NewRiskPersistenceAdapter creates a new adapter with save/load closures.
func NewRiskPersistenceAdapter(
	saveFn func(ctx context.Context, state *risk.PersistentDailyState) error,
	loadFn func(ctx context.Context) (*risk.PersistentDailyState, error),
) *RiskPersistenceAdapter {
	return &RiskPersistenceAdapter{saveFn: saveFn, loadFn: loadFn}
}

// SaveDailyState delegates to the save closure.
func (a *RiskPersistenceAdapter) SaveDailyState(ctx context.Context, state *risk.PersistentDailyState) error {
	if a.saveFn == nil {
		return nil
	}
	return a.saveFn(ctx, state)
}

// LoadTodayState delegates to the load closure.
func (a *RiskPersistenceAdapter) LoadTodayState(ctx context.Context) (*risk.PersistentDailyState, error) {
	if a.loadFn == nil {
		return nil, nil
	}
	return a.loadFn(ctx)
}

// Ensure RiskPersistenceAdapter implements risk.DailyStatsPersistence
var _ risk.DailyStatsPersistence = (*RiskPersistenceAdapter)(nil)

// Ensure adapters implement interfaces
var _ interfaces.OpportunityProvider = (*DetectorAdapter)(nil)
var _ interfaces.TradeExecutor = (*ExecutorAdapter)(nil)
var _ interfaces.RiskManager = (*RiskAdapter)(nil)
var _ interfaces.SecurityChecker = (*SecurityAdapter)(nil)
var _ interfaces.ScannerProvider = (*ScannerAdapter)(nil)
