package memory

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// ConsolidationEngine manages memory transfer between layers
// Short-term (RAM) → Mid-term (PostgreSQL) → Long-term (ClickHouse)
type ConsolidationEngine struct {
	shortTerm *ShortTermMemory
	midTerm   *MidTermMemory
	longTerm  *LongTermMemory
	config    *ConsolidationConfig

	// State
	isRunning bool
	lastRun   map[string]time.Time // task name -> last run time

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.RWMutex
}

// ConsolidationConfig holds consolidation settings
type ConsolidationConfig struct {
	// Short → Mid consolidation
	ShortToMidInterval  time.Duration `json:"short_to_mid_interval"`
	ShortToMidThreshold time.Duration `json:"short_to_mid_threshold"` // Move data older than this

	// Mid → Long consolidation (aggregation)
	MidToLongInterval  time.Duration `json:"mid_to_long_interval"`
	MidToLongThreshold time.Duration `json:"mid_to_long_threshold"` // Aggregate data older than this

	// Batch sizes
	PriceBatchSize     int `json:"price_batch_size"`
	TradeBatchSize     int `json:"trade_batch_size"`
	ArbitrageBatchSize int `json:"arbitrage_batch_size"`
	NodeBatchSize      int `json:"node_batch_size"`

	// Enable/disable specific consolidations
	EnablePriceConsolidation     bool `json:"enable_price_consolidation"`
	EnableTradeConsolidation     bool `json:"enable_trade_consolidation"`
	EnableArbitrageConsolidation bool `json:"enable_arbitrage_consolidation"`
	EnableNodeConsolidation      bool `json:"enable_node_consolidation"`
}

// DefaultConsolidationConfig returns default settings
func DefaultConsolidationConfig() *ConsolidationConfig {
	return &ConsolidationConfig{
		ShortToMidInterval:           5 * time.Minute,
		ShortToMidThreshold:          10 * time.Minute, // Move data older than 10 min
		MidToLongInterval:            1 * time.Hour,
		MidToLongThreshold:           24 * time.Hour, // Aggregate data older than 1 day
		PriceBatchSize:               10000,
		TradeBatchSize:               1000,
		ArbitrageBatchSize:           500,
		NodeBatchSize:                500,
		EnablePriceConsolidation:     true,
		EnableTradeConsolidation:     true,
		EnableArbitrageConsolidation: true,
		EnableNodeConsolidation:      true,
	}
}

// NewConsolidationEngine creates a new consolidation engine
func NewConsolidationEngine(shortTerm *ShortTermMemory, midTerm *MidTermMemory, longTerm *LongTermMemory, config *ConsolidationConfig) *ConsolidationEngine {
	if config == nil {
		config = DefaultConsolidationConfig()
	}

	return &ConsolidationEngine{
		shortTerm: shortTerm,
		midTerm:   midTerm,
		longTerm:  longTerm,
		config:    config,
		lastRun:   make(map[string]time.Time),
	}
}

// SetLongTerm sets the long-term memory (ClickHouse) for aggregation
func (ce *ConsolidationEngine) SetLongTerm(longTerm *LongTermMemory) {
	ce.mu.Lock()
	defer ce.mu.Unlock()
	ce.longTerm = longTerm
}

// Start begins the consolidation loops
func (ce *ConsolidationEngine) Start(ctx context.Context) error {
	ce.mu.Lock()
	defer ce.mu.Unlock()

	if ce.isRunning {
		return nil
	}

	ce.ctx, ce.cancel = context.WithCancel(ctx)
	ce.isRunning = true

	// Start consolidation loops
	ce.wg.Add(2)
	go ce.shortToMidLoop()
	go ce.midToLongLoop()

	logger.Info("Consolidation engine started",
		logger.String("short_to_mid_interval", ce.config.ShortToMidInterval.String()),
		logger.String("mid_to_long_interval", ce.config.MidToLongInterval.String()),
	)

	return nil
}

// Stop stops the consolidation engine
func (ce *ConsolidationEngine) Stop() {
	ce.mu.Lock()
	defer ce.mu.Unlock()

	if !ce.isRunning {
		return
	}

	ce.cancel()
	ce.wg.Wait()
	ce.isRunning = false

	logger.Info("Consolidation engine stopped")
}

// shortToMidLoop consolidates RAM → PostgreSQL
func (ce *ConsolidationEngine) shortToMidLoop() {
	defer ce.wg.Done()

	ticker := time.NewTicker(ce.config.ShortToMidInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ce.ctx.Done():
			return
		case <-ticker.C:
			ce.consolidateShortToMid()
		}
	}
}

// midToLongLoop consolidates PostgreSQL → ClickHouse (aggregated)
func (ce *ConsolidationEngine) midToLongLoop() {
	defer ce.wg.Done()

	ticker := time.NewTicker(ce.config.MidToLongInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ce.ctx.Done():
			return
		case <-ticker.C:
			ce.consolidateMidToLong()
		}
	}
}

// consolidateShortToMid moves data from RAM to PostgreSQL
func (ce *ConsolidationEngine) consolidateShortToMid() {
	ctx, cancel := context.WithTimeout(ce.ctx, 5*time.Minute)
	defer cancel()

	startTime := time.Now()
	stats := map[string]int{
		"prices":     0,
		"trades":     0,
		"arbitrages": 0,
	}

	// Consolidate prices
	if ce.config.EnablePriceConsolidation {
		expiredPrices := ce.shortTerm.GetExpiredPrices(ce.config.ShortToMidThreshold)
		if len(expiredPrices) > 0 {
			// Batch process
			for i := 0; i < len(expiredPrices); i += ce.config.PriceBatchSize {
				end := i + ce.config.PriceBatchSize
				if end > len(expiredPrices) {
					end = len(expiredPrices)
				}
				batch := expiredPrices[i:end]

				if err := ce.midTerm.StorePrices(ctx, batch); err != nil {
					logger.Error("Failed to consolidate prices",
						logger.Int("batch_size", len(batch)),
						logger.Err(err),
					)
				} else {
					stats["prices"] += len(batch)
				}
			}
		}
	}

	// Consolidate trades
	if ce.config.EnableTradeConsolidation {
		expiredTrades := ce.shortTerm.GetExpiredTrades(ce.config.ShortToMidThreshold)
		if len(expiredTrades) > 0 {
			for i := 0; i < len(expiredTrades); i += ce.config.TradeBatchSize {
				end := i + ce.config.TradeBatchSize
				if end > len(expiredTrades) {
					end = len(expiredTrades)
				}
				batch := expiredTrades[i:end]

				if err := ce.midTerm.StoreTrades(ctx, batch); err != nil {
					logger.Error("Failed to consolidate trades",
						logger.Int("batch_size", len(batch)),
						logger.Err(err),
					)
				} else {
					stats["trades"] += len(batch)
				}
			}
		}
	}

	// Consolidate arbitrages
	if ce.config.EnableArbitrageConsolidation {
		expiredArbs := ce.shortTerm.GetExpiredArbitrages(ce.config.ShortToMidThreshold)
		if len(expiredArbs) > 0 {
			for i := 0; i < len(expiredArbs); i += ce.config.ArbitrageBatchSize {
				end := i + ce.config.ArbitrageBatchSize
				if end > len(expiredArbs) {
					end = len(expiredArbs)
				}
				batch := expiredArbs[i:end]

				if err := ce.midTerm.StoreArbitrages(ctx, batch); err != nil {
					logger.Error("Failed to consolidate arbitrages",
						logger.Int("batch_size", len(batch)),
						logger.Err(err),
					)
				} else {
					stats["arbitrages"] += len(batch)
				}
			}
		}
	}

	ce.mu.Lock()
	ce.lastRun["short_to_mid"] = time.Now()
	ce.mu.Unlock()

	totalConsolidated := stats["prices"] + stats["trades"] + stats["arbitrages"]
	if totalConsolidated > 0 {
		logger.Info("Short → Mid consolidation completed",
			logger.Int("prices", stats["prices"]),
			logger.Int("trades", stats["trades"]),
			logger.Int("arbitrages", stats["arbitrages"]),
			logger.String("duration", time.Since(startTime).String()),
		)
	}
}

// consolidateMidToLong aggregates data from PostgreSQL to ClickHouse
func (ce *ConsolidationEngine) consolidateMidToLong() {
	ctx, cancel := context.WithTimeout(ce.ctx, 10*time.Minute)
	defer cancel()

	startTime := time.Now()
	stats := map[string]int{
		"prices_hourly":     0,
		"trades_hourly":     0,
		"arbitrages_hourly": 0,
		"nodes_daily":       0,
	}

	// Check if long-term memory is available
	if ce.longTerm == nil {
		logger.Warn("Long-term memory (ClickHouse) not configured, skipping Mid → Long consolidation")
		// Still clean up old data from mid-term
		deleted, err := ce.midTerm.CleanupOldData(ctx)
		if err != nil {
			logger.Error("Mid-term cleanup failed", logger.Err(err))
		} else if deleted > 0 {
			logger.Info("Mid-term cleanup completed (no ClickHouse)", logger.Int64("deleted", deleted))
		}
		return
	}

	// Get the cutoff time for aggregation (data older than threshold)
	cutoff := time.Now().Add(-ce.config.MidToLongThreshold)
	hourStart := cutoff.Truncate(time.Hour)

	// 1. Aggregate and store prices (hourly OHLC)
	if ce.config.EnablePriceConsolidation {
		priceAggs, err := ce.aggregatePricesHourly(ctx, hourStart)
		if err != nil {
			logger.Error("Failed to aggregate prices", logger.Err(err))
		} else if len(priceAggs) > 0 {
			if err := ce.longTerm.StorePriceHourlyBatch(ctx, priceAggs); err != nil {
				logger.Error("Failed to store price aggregates", logger.Err(err))
			} else {
				stats["prices_hourly"] = len(priceAggs)
			}
		}
	}

	// 2. Aggregate and store trades (hourly)
	if ce.config.EnableTradeConsolidation {
		tradeAggs, err := ce.aggregateTradesHourly(ctx, hourStart)
		if err != nil {
			logger.Error("Failed to aggregate trades", logger.Err(err))
		} else if len(tradeAggs) > 0 {
			if err := ce.longTerm.StoreTradeHourlyBatch(ctx, tradeAggs); err != nil {
				logger.Error("Failed to store trade aggregates", logger.Err(err))
			} else {
				stats["trades_hourly"] = len(tradeAggs)
			}
		}
	}

	// 3. Aggregate and store arbitrages (hourly)
	if ce.config.EnableArbitrageConsolidation {
		arbAggs, err := ce.aggregateArbitragesHourly(ctx, hourStart)
		if err != nil {
			logger.Error("Failed to aggregate arbitrages", logger.Err(err))
		} else if len(arbAggs) > 0 {
			if err := ce.longTerm.StoreArbitrageHourlyBatch(ctx, arbAggs); err != nil {
				logger.Error("Failed to store arbitrage aggregates", logger.Err(err))
			} else {
				stats["arbitrages_hourly"] = len(arbAggs)
			}
		}
	}

	// 4. Aggregate and store node snapshots (daily)
	if ce.config.EnableNodeConsolidation {
		nodeAggs, err := ce.aggregateNodesDaily(ctx, cutoff)
		if err != nil {
			logger.Error("Failed to aggregate nodes", logger.Err(err))
		} else if len(nodeAggs) > 0 {
			if err := ce.longTerm.StoreNodeDailyBatch(ctx, nodeAggs); err != nil {
				logger.Error("Failed to store node aggregates", logger.Err(err))
			} else {
				stats["nodes_daily"] = len(nodeAggs)
			}
		}
	}

	// 5. Clean up processed data from PostgreSQL
	deleted, err := ce.midTerm.CleanupOldData(ctx)
	if err != nil {
		logger.Error("Mid-term cleanup failed", logger.Err(err))
	}

	ce.mu.Lock()
	ce.lastRun["mid_to_long"] = time.Now()
	ce.mu.Unlock()

	totalAggregated := stats["prices_hourly"] + stats["trades_hourly"] + stats["arbitrages_hourly"] + stats["nodes_daily"]
	if totalAggregated > 0 || deleted > 0 {
		logger.Info("Mid → Long consolidation completed",
			logger.Int("prices_hourly", stats["prices_hourly"]),
			logger.Int("trades_hourly", stats["trades_hourly"]),
			logger.Int("arbitrages_hourly", stats["arbitrages_hourly"]),
			logger.Int("nodes_daily", stats["nodes_daily"]),
			logger.Int64("deleted_from_mid", deleted),
			logger.String("duration", time.Since(startTime).String()),
		)
	}
}

// aggregatePricesHourly aggregates price data into hourly OHLC
func (ce *ConsolidationEngine) aggregatePricesHourly(ctx context.Context, before time.Time) ([]*PriceHourlyAggregate, error) {
	query := `
		SELECT
			chain, dex, pool_address, token0, token1,
			date_trunc('hour', created_at) as hour,
			(ARRAY_AGG(price ORDER BY created_at ASC))[1] as open_price,
			MAX(price) as high_price,
			MIN(price) as low_price,
			(ARRAY_AGG(price ORDER BY created_at DESC))[1] as close_price,
			AVG(price) as avg_price,
			COUNT(*) as total_updates,
			AVG(liquidity_usd) as avg_liquidity,
			MIN(liquidity_usd) as min_liquidity,
			MAX(liquidity_usd) as max_liquidity
		FROM memory_prices
		WHERE created_at < $1
		GROUP BY chain, dex, pool_address, token0, token1, date_trunc('hour', created_at)
		ORDER BY hour DESC
		LIMIT $2
	`

	rows, err := ce.midTerm.db.QueryContext(ctx, query, before, ce.config.PriceBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var aggregates []*PriceHourlyAggregate
	for rows.Next() {
		agg := &PriceHourlyAggregate{}
		var openPrice, highPrice, lowPrice, closePrice, avgPrice sql.NullFloat64
		var avgLiq, minLiq, maxLiq sql.NullFloat64

		if err := rows.Scan(
			&agg.Chain, &agg.DEX, &agg.PoolAddress, &agg.Token0, &agg.Token1,
			&agg.Hour, &openPrice, &highPrice, &lowPrice, &closePrice, &avgPrice,
			&agg.TotalUpdates, &avgLiq, &minLiq, &maxLiq,
		); err != nil {
			return nil, err
		}

		if openPrice.Valid {
			agg.OpenPrice = decimal.NewFromFloat(openPrice.Float64)
		}
		if highPrice.Valid {
			agg.HighPrice = decimal.NewFromFloat(highPrice.Float64)
		}
		if lowPrice.Valid {
			agg.LowPrice = decimal.NewFromFloat(lowPrice.Float64)
		}
		if closePrice.Valid {
			agg.ClosePrice = decimal.NewFromFloat(closePrice.Float64)
		}
		if avgPrice.Valid {
			agg.AvgPrice = decimal.NewFromFloat(avgPrice.Float64)
		}
		if avgLiq.Valid {
			agg.AvgLiquidity = decimal.NewFromFloat(avgLiq.Float64)
		}
		if minLiq.Valid {
			agg.MinLiquidity = decimal.NewFromFloat(minLiq.Float64)
		}
		if maxLiq.Valid {
			agg.MaxLiquidity = decimal.NewFromFloat(maxLiq.Float64)
		}

		aggregates = append(aggregates, agg)
	}

	return aggregates, nil
}

// aggregateTradesHourly aggregates trade data into hourly statistics
func (ce *ConsolidationEngine) aggregateTradesHourly(ctx context.Context, before time.Time) ([]*TradeHourlyAggregate, error) {
	query := `
		SELECT
			chain, dex,
			date_trunc('hour', created_at) as hour,
			COUNT(*) as total_trades,
			SUM(CASE WHEN success THEN 1 ELSE 0 END) as successful_trades,
			SUM(CASE WHEN NOT success THEN 1 ELSE 0 END) as failed_trades,
			SUM(CASE WHEN is_simulated THEN 1 ELSE 0 END) as simulated_trades,
			COALESCE(SUM(amount_in), 0) as total_volume_in,
			COALESCE(SUM(amount_out), 0) as total_volume_out,
			COALESCE(SUM(CASE WHEN success AND profit_usd > 0 THEN profit_usd ELSE 0 END), 0) as total_profit,
			COALESCE(SUM(CASE WHEN NOT success OR profit_usd < 0 THEN ABS(profit_usd) ELSE 0 END), 0) as total_loss,
			COALESCE(SUM(profit_usd), 0) as net_profit,
			COALESCE(SUM(gas_cost), 0) as total_gas,
			COALESCE(AVG(slippage_pct), 0) as avg_slippage,
			COALESCE(MAX(slippage_pct), 0) as max_slippage,
			COALESCE(AVG(latency_ms), 0) as avg_latency,
			COALESCE(MAX(CASE WHEN profit_usd > 0 THEN profit_usd ELSE 0 END), 0) as best_profit,
			COALESCE(MIN(CASE WHEN profit_usd < 0 THEN profit_usd ELSE 0 END), 0) as worst_loss
		FROM memory_trades
		WHERE created_at < $1
		GROUP BY chain, dex, date_trunc('hour', created_at)
		ORDER BY hour DESC
		LIMIT $2
	`

	rows, err := ce.midTerm.db.QueryContext(ctx, query, before, ce.config.TradeBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var aggregates []*TradeHourlyAggregate
	for rows.Next() {
		agg := &TradeHourlyAggregate{}

		if err := rows.Scan(
			&agg.Chain, &agg.DEX, &agg.Hour,
			&agg.TotalTrades, &agg.SuccessfulTrades, &agg.FailedTrades, &agg.SimulatedTrades,
			&agg.TotalVolumeIn, &agg.TotalVolumeOut,
			&agg.TotalProfitUSD, &agg.TotalLossUSD, &agg.NetProfitUSD,
			&agg.TotalGasCost, &agg.AvgSlippage, &agg.MaxSlippage, &agg.AvgLatencyMs,
			&agg.BestTradeProfit, &agg.WorstTradeLoss,
		); err != nil {
			return nil, err
		}

		aggregates = append(aggregates, agg)
	}

	return aggregates, nil
}

// aggregateArbitragesHourly aggregates arbitrage data into hourly statistics
func (ce *ConsolidationEngine) aggregateArbitragesHourly(ctx context.Context, before time.Time) ([]*ArbitrageHourlyAggregate, error) {
	query := `
		SELECT
			chain, arb_type,
			date_trunc('hour', created_at) as hour,
			COUNT(*) as total_opportunities,
			SUM(CASE WHEN was_executed THEN 1 ELSE 0 END) as executed,
			SUM(CASE WHEN was_successful THEN 1 ELSE 0 END) as successful,
			COALESCE(SUM(expected_profit), 0) as total_expected_profit,
			COALESCE(SUM(CASE WHEN was_executed THEN actual_profit ELSE 0 END), 0) as total_actual_profit,
			COALESCE(AVG(spread_bps), 0) as avg_spread_bps,
			COALESCE(MAX(spread_bps), 0) as max_spread_bps,
			COALESCE(AVG(detection_time_ms), 0) as avg_detection_time,
			COALESCE(AVG(CASE WHEN was_executed THEN execution_time_ms ELSE NULL END), 0) as avg_execution_time
		FROM memory_arbitrages
		WHERE created_at < $1
		GROUP BY chain, arb_type, date_trunc('hour', created_at)
		ORDER BY hour DESC
		LIMIT $2
	`

	rows, err := ce.midTerm.db.QueryContext(ctx, query, before, ce.config.ArbitrageBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var aggregates []*ArbitrageHourlyAggregate
	for rows.Next() {
		agg := &ArbitrageHourlyAggregate{}

		if err := rows.Scan(
			&agg.Chain, &agg.ArbType, &agg.Hour,
			&agg.TotalOpportunities, &agg.Executed, &agg.Successful,
			&agg.TotalExpectedProfit, &agg.TotalActualProfit,
			&agg.AvgSpreadBps, &agg.MaxSpreadBps,
			&agg.AvgDetectionTimeMs, &agg.AvgExecutionTimeMs,
		); err != nil {
			return nil, err
		}

		aggregates = append(aggregates, agg)
	}

	return aggregates, nil
}

// aggregateNodesDaily aggregates node snapshot data into daily statistics
func (ce *ConsolidationEngine) aggregateNodesDaily(ctx context.Context, before time.Time) ([]*NodeDailyAggregate, error) {
	query := `
		SELECT
			node_id, chain, dex,
			DATE(created_at) as date,
			AVG(life_force) as avg_life_force,
			AVG(confidence) as avg_confidence,
			MAX(trade_count) as total_trades,
			AVG(success_rate) as success_rate,
			MAX(total_profit) as total_profit,
			COUNT(*) as snapshots
		FROM memory_nodes
		WHERE created_at < $1
		GROUP BY node_id, chain, dex, DATE(created_at)
		ORDER BY date DESC
		LIMIT $2
	`

	rows, err := ce.midTerm.db.QueryContext(ctx, query, before, ce.config.NodeBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var aggregates []*NodeDailyAggregate
	for rows.Next() {
		agg := &NodeDailyAggregate{}
		var dex sql.NullString

		if err := rows.Scan(
			&agg.NodeID, &agg.Chain, &dex, &agg.Date,
			&agg.AvgLifeForce, &agg.AvgConfidence,
			&agg.TotalTrades, &agg.SuccessRate, &agg.TotalProfit,
			&agg.Snapshots,
		); err != nil {
			return nil, err
		}

		if dex.Valid {
			agg.DEX = dex.String
		}

		aggregates = append(aggregates, agg)
	}

	return aggregates, nil
}

// ForceConsolidation triggers immediate consolidation.
// Goroutines are tracked in the engine's WaitGroup so Stop() waits for them.
func (ce *ConsolidationEngine) ForceConsolidation(taskType string) {
	switch taskType {
	case "short_to_mid":
		ce.wg.Add(1)
		go func() {
			defer ce.wg.Done()
			ce.consolidateShortToMid()
		}()
	case "mid_to_long":
		ce.wg.Add(1)
		go func() {
			defer ce.wg.Done()
			ce.consolidateMidToLong()
		}()
	case "all":
		ce.wg.Add(1)
		go func() {
			defer ce.wg.Done()
			ce.consolidateShortToMid()
			ce.consolidateMidToLong()
		}()
	}
}

// GetStats returns consolidation statistics
func (ce *ConsolidationEngine) GetStats() map[string]interface{} {
	ce.mu.RLock()
	defer ce.mu.RUnlock()

	shortTermStats := ce.shortTerm.GetStats()

	lastRuns := make(map[string]string)
	for task, t := range ce.lastRun {
		lastRuns[task] = t.Format(time.RFC3339)
	}

	return map[string]interface{}{
		"is_running": ce.isRunning,
		"last_runs":  lastRuns,
		"short_term": shortTermStats,
		"config": map[string]interface{}{
			"short_to_mid_interval":  ce.config.ShortToMidInterval.String(),
			"short_to_mid_threshold": ce.config.ShortToMidThreshold.String(),
			"mid_to_long_interval":   ce.config.MidToLongInterval.String(),
		},
	}
}

// UpdateConfig updates consolidation configuration
func (ce *ConsolidationEngine) UpdateConfig(config *ConsolidationConfig) {
	ce.mu.Lock()
	defer ce.mu.Unlock()
	ce.config = config
}
