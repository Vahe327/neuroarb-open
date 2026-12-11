package memory

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// LongTermMemory provides ClickHouse-backed storage for permanent aggregated data
// Stores aggregated statistics that never expire
type LongTermMemory struct {
	db     *sql.DB
	config *LongTermConfig
}

// LongTermConfig holds long-term memory configuration
type LongTermConfig struct {
	BatchSize    int           `json:"batch_size"`
	QueryTimeout time.Duration `json:"query_timeout"`
}

// DefaultLongTermConfig returns default configuration
func DefaultLongTermConfig() *LongTermConfig {
	return &LongTermConfig{
		BatchSize:    1000,
		QueryTimeout: 60 * time.Second,
	}
}

// NewLongTermMemory creates a new long-term memory store
func NewLongTermMemory(db *sql.DB, config *LongTermConfig) *LongTermMemory {
	if config == nil {
		config = DefaultLongTermConfig()
	}

	return &LongTermMemory{
		db:     db,
		config: config,
	}
}

// Initialize creates the required ClickHouse tables
func (ltm *LongTermMemory) Initialize(ctx context.Context) error {
	queries := []string{
		// Hourly price aggregates (OHLC)
		`CREATE TABLE IF NOT EXISTS memory_prices_hourly (
			chain LowCardinality(String),
			dex LowCardinality(String),
			pool_address String,
			token0 String,
			token1 String,
			hour DateTime,
			open_price Float64,
			high_price Float64,
			low_price Float64,
			close_price Float64,
			avg_price Float64,
			total_updates Int64,
			avg_liquidity_usd Float64,
			min_liquidity_usd Float64,
			max_liquidity_usd Float64,
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = ReplacingMergeTree(created_at)
		ORDER BY (chain, dex, pool_address, hour)
		PARTITION BY toYYYYMM(hour)`,

		// Hourly trade aggregates
		`CREATE TABLE IF NOT EXISTS memory_trades_hourly (
			chain LowCardinality(String),
			dex LowCardinality(String),
			hour DateTime,
			total_trades Int32,
			successful_trades Int32,
			failed_trades Int32,
			simulated_trades Int32,
			total_volume_in Float64,
			total_volume_out Float64,
			total_profit_usd Float64,
			total_loss_usd Float64,
			net_profit_usd Float64,
			total_gas_cost Float64,
			avg_slippage Float64,
			max_slippage Float64,
			avg_latency_ms Float64,
			best_trade_profit Float64,
			worst_trade_loss Float64,
			win_rate Float64,
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = ReplacingMergeTree(created_at)
		ORDER BY (chain, dex, hour)
		PARTITION BY toYYYYMM(hour)`,

		// Daily trade aggregates
		`CREATE TABLE IF NOT EXISTS memory_trades_daily (
			chain LowCardinality(String),
			dex LowCardinality(String),
			date Date,
			total_trades Int32,
			successful_trades Int32,
			failed_trades Int32,
			simulated_trades Int32,
			total_volume_usd Float64,
			total_profit_usd Float64,
			total_loss_usd Float64,
			net_profit_usd Float64,
			total_gas_cost Float64,
			avg_slippage Float64,
			avg_latency_ms Float64,
			win_rate Float64,
			unique_pools Int32,
			unique_tokens Int32,
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = ReplacingMergeTree(created_at)
		ORDER BY (chain, dex, date)
		PARTITION BY toYYYYMM(date)`,

		// Hourly arbitrage aggregates
		`CREATE TABLE IF NOT EXISTS memory_arbitrages_hourly (
			chain LowCardinality(String),
			arb_type LowCardinality(String),
			hour DateTime,
			total_opportunities Int32,
			executed Int32,
			successful Int32,
			total_expected_profit Float64,
			total_actual_profit Float64,
			avg_spread_bps Float64,
			max_spread_bps Int32,
			avg_detection_time_ms Float64,
			avg_execution_time_ms Float64,
			execution_rate Float64,
			success_rate Float64,
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = ReplacingMergeTree(created_at)
		ORDER BY (chain, arb_type, hour)
		PARTITION BY toYYYYMM(hour)`,

		// Pool performance aggregates
		`CREATE TABLE IF NOT EXISTS memory_pool_stats (
			pool_address String,
			chain LowCardinality(String),
			dex LowCardinality(String),
			date Date,
			trade_count Int32,
			arb_opportunities Int32,
			successful_arbs Int32,
			total_volume Float64,
			total_profit Float64,
			avg_slippage Float64,
			avg_liquidity Float64,
			success_rate Float64,
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = ReplacingMergeTree(created_at)
		ORDER BY (pool_address, chain, date)
		PARTITION BY toYYYYMM(date)`,

		// Node performance history
		`CREATE TABLE IF NOT EXISTS memory_nodes_daily (
			node_id String,
			chain LowCardinality(String),
			dex LowCardinality(String),
			date Date,
			avg_life_force Float64,
			avg_confidence Float64,
			total_trades Int32,
			success_rate Float64,
			total_profit Float64,
			snapshots Int32,
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = ReplacingMergeTree(created_at)
		ORDER BY (node_id, chain, date)
		PARTITION BY toYYYYMM(date)`,

		// Connection evolution history
		`CREATE TABLE IF NOT EXISTS memory_connections_daily (
			connection_id String,
			source_id String,
			target_id String,
			date Date,
			avg_weight Float64,
			avg_strength Float64,
			total_ltp Int32,
			total_ltd Int32,
			snapshots Int32,
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = ReplacingMergeTree(created_at)
		ORDER BY (connection_id, date)
		PARTITION BY toYYYYMM(date)`,
	}

	for _, query := range queries {
		if _, err := ltm.db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("initialize long-term memory: %w", err)
		}
	}

	logger.Info("Long-term memory initialized (ClickHouse)")

	return nil
}

// Price Aggregation

// StorePriceHourly stores hourly price aggregates
func (ltm *LongTermMemory) StorePriceHourly(ctx context.Context, agg *PriceHourlyAggregate) error {
	query := `INSERT INTO memory_prices_hourly (
		chain, dex, pool_address, token0, token1, hour,
		open_price, high_price, low_price, close_price, avg_price,
		total_updates, avg_liquidity_usd, min_liquidity_usd, max_liquidity_usd
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	_, err := ltm.db.ExecContext(ctx, query,
		agg.Chain, agg.DEX, agg.PoolAddress, agg.Token0, agg.Token1, agg.Hour,
		agg.OpenPrice.InexactFloat64(), agg.HighPrice.InexactFloat64(), agg.LowPrice.InexactFloat64(), agg.ClosePrice.InexactFloat64(), agg.AvgPrice.InexactFloat64(),
		agg.TotalUpdates, agg.AvgLiquidity.InexactFloat64(), agg.MinLiquidity.InexactFloat64(), agg.MaxLiquidity.InexactFloat64(),
	)
	if err != nil {
		return fmt.Errorf("store price hourly: %w", err)
	}

	return nil
}

// StorePriceHourlyBatch stores multiple hourly price aggregates
func (ltm *LongTermMemory) StorePriceHourlyBatch(ctx context.Context, aggregates []*PriceHourlyAggregate) error {
	if len(aggregates) == 0 {
		return nil
	}

	tx, err := ltm.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `INSERT INTO memory_prices_hourly (
		chain, dex, pool_address, token0, token1, hour,
		open_price, high_price, low_price, close_price, avg_price,
		total_updates, avg_liquidity_usd, min_liquidity_usd, max_liquidity_usd
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, agg := range aggregates {
		_, err = stmt.ExecContext(ctx,
			agg.Chain, agg.DEX, agg.PoolAddress, agg.Token0, agg.Token1, agg.Hour,
			agg.OpenPrice.InexactFloat64(), agg.HighPrice.InexactFloat64(), agg.LowPrice.InexactFloat64(), agg.ClosePrice.InexactFloat64(), agg.AvgPrice.InexactFloat64(),
			agg.TotalUpdates, agg.AvgLiquidity.InexactFloat64(), agg.MinLiquidity.InexactFloat64(), agg.MaxLiquidity.InexactFloat64(),
		)
		if err != nil {
			logger.Debug("Failed to insert price hourly",
				logger.String("pool", agg.PoolAddress),
				logger.Err(err),
			)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

// Trade Aggregation

// StoreTradeHourly stores hourly trade aggregates
func (ltm *LongTermMemory) StoreTradeHourly(ctx context.Context, agg *TradeHourlyAggregate) error {
	query := `INSERT INTO memory_trades_hourly (
		chain, dex, hour, total_trades, successful_trades, failed_trades, simulated_trades,
		total_volume_in, total_volume_out, total_profit_usd, total_loss_usd, net_profit_usd,
		total_gas_cost, avg_slippage, max_slippage, avg_latency_ms,
		best_trade_profit, worst_trade_loss, win_rate
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	winRate := float64(0)
	if agg.TotalTrades > 0 {
		winRate = float64(agg.SuccessfulTrades) / float64(agg.TotalTrades) * 100
	}

	_, err := ltm.db.ExecContext(ctx, query,
		agg.Chain, agg.DEX, agg.Hour, agg.TotalTrades, agg.SuccessfulTrades, agg.FailedTrades, agg.SimulatedTrades,
		agg.TotalVolumeIn.InexactFloat64(), agg.TotalVolumeOut.InexactFloat64(), agg.TotalProfitUSD.InexactFloat64(), agg.TotalLossUSD.InexactFloat64(), agg.NetProfitUSD.InexactFloat64(),
		agg.TotalGasCost.InexactFloat64(), agg.AvgSlippage.InexactFloat64(), agg.MaxSlippage.InexactFloat64(), agg.AvgLatencyMs,
		agg.BestTradeProfit.InexactFloat64(), agg.WorstTradeLoss.InexactFloat64(), winRate,
	)
	if err != nil {
		return fmt.Errorf("store trade hourly: %w", err)
	}

	return nil
}

// StoreTradeHourlyBatch stores multiple hourly trade aggregates
func (ltm *LongTermMemory) StoreTradeHourlyBatch(ctx context.Context, aggregates []*TradeHourlyAggregate) error {
	if len(aggregates) == 0 {
		return nil
	}

	tx, err := ltm.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `INSERT INTO memory_trades_hourly (
		chain, dex, hour, total_trades, successful_trades, failed_trades, simulated_trades,
		total_volume_in, total_volume_out, total_profit_usd, total_loss_usd, net_profit_usd,
		total_gas_cost, avg_slippage, max_slippage, avg_latency_ms,
		best_trade_profit, worst_trade_loss, win_rate
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, agg := range aggregates {
		winRate := float64(0)
		if agg.TotalTrades > 0 {
			winRate = float64(agg.SuccessfulTrades) / float64(agg.TotalTrades) * 100
		}

		_, err = stmt.ExecContext(ctx,
			agg.Chain, agg.DEX, agg.Hour, agg.TotalTrades, agg.SuccessfulTrades, agg.FailedTrades, agg.SimulatedTrades,
			agg.TotalVolumeIn.InexactFloat64(), agg.TotalVolumeOut.InexactFloat64(), agg.TotalProfitUSD.InexactFloat64(), agg.TotalLossUSD.InexactFloat64(), agg.NetProfitUSD.InexactFloat64(),
			agg.TotalGasCost.InexactFloat64(), agg.AvgSlippage.InexactFloat64(), agg.MaxSlippage.InexactFloat64(), agg.AvgLatencyMs,
			agg.BestTradeProfit.InexactFloat64(), agg.WorstTradeLoss.InexactFloat64(), winRate,
		)
		if err != nil {
			logger.Debug("Failed to insert trade hourly",
				logger.String("chain", agg.Chain),
				logger.Err(err),
			)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

// StoreTradeDaily stores daily trade aggregates
func (ltm *LongTermMemory) StoreTradeDaily(ctx context.Context, agg *TradeDailyAggregate) error {
	query := `INSERT INTO memory_trades_daily (
		chain, dex, date, total_trades, successful_trades, failed_trades, simulated_trades,
		total_volume_usd, total_profit_usd, total_loss_usd, net_profit_usd,
		total_gas_cost, avg_slippage, avg_latency_ms, win_rate, unique_pools, unique_tokens
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	winRate := float64(0)
	if agg.TotalTrades > 0 {
		winRate = float64(agg.SuccessfulTrades) / float64(agg.TotalTrades) * 100
	}

	_, err := ltm.db.ExecContext(ctx, query,
		agg.Chain, agg.DEX, agg.Date, agg.TotalTrades, agg.SuccessfulTrades, agg.FailedTrades, agg.SimulatedTrades,
		agg.TotalVolumeUSD.InexactFloat64(), agg.TotalProfitUSD.InexactFloat64(), agg.TotalLossUSD.InexactFloat64(), agg.NetProfitUSD.InexactFloat64(),
		agg.TotalGasCost.InexactFloat64(), agg.AvgSlippage.InexactFloat64(), agg.AvgLatencyMs, winRate, agg.UniquePools, agg.UniqueTokens,
	)
	if err != nil {
		return fmt.Errorf("store trade daily: %w", err)
	}

	return nil
}

// Arbitrage Aggregation

// StoreArbitrageHourly stores hourly arbitrage aggregates
func (ltm *LongTermMemory) StoreArbitrageHourly(ctx context.Context, agg *ArbitrageHourlyAggregate) error {
	query := `INSERT INTO memory_arbitrages_hourly (
		chain, arb_type, hour, total_opportunities, executed, successful,
		total_expected_profit, total_actual_profit, avg_spread_bps, max_spread_bps,
		avg_detection_time_ms, avg_execution_time_ms, execution_rate, success_rate
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	executionRate := float64(0)
	successRate := float64(0)
	if agg.TotalOpportunities > 0 {
		executionRate = float64(agg.Executed) / float64(agg.TotalOpportunities) * 100
	}
	if agg.Executed > 0 {
		successRate = float64(agg.Successful) / float64(agg.Executed) * 100
	}

	_, err := ltm.db.ExecContext(ctx, query,
		agg.Chain, agg.ArbType, agg.Hour, agg.TotalOpportunities, agg.Executed, agg.Successful,
		agg.TotalExpectedProfit.InexactFloat64(), agg.TotalActualProfit.InexactFloat64(), agg.AvgSpreadBps.InexactFloat64(), agg.MaxSpreadBps,
		agg.AvgDetectionTimeMs, agg.AvgExecutionTimeMs, executionRate, successRate,
	)
	if err != nil {
		return fmt.Errorf("store arbitrage hourly: %w", err)
	}

	return nil
}

// StoreArbitrageHourlyBatch stores multiple hourly arbitrage aggregates
func (ltm *LongTermMemory) StoreArbitrageHourlyBatch(ctx context.Context, aggregates []*ArbitrageHourlyAggregate) error {
	if len(aggregates) == 0 {
		return nil
	}

	tx, err := ltm.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `INSERT INTO memory_arbitrages_hourly (
		chain, arb_type, hour, total_opportunities, executed, successful,
		total_expected_profit, total_actual_profit, avg_spread_bps, max_spread_bps,
		avg_detection_time_ms, avg_execution_time_ms, execution_rate, success_rate
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, agg := range aggregates {
		executionRate := float64(0)
		successRate := float64(0)
		if agg.TotalOpportunities > 0 {
			executionRate = float64(agg.Executed) / float64(agg.TotalOpportunities) * 100
		}
		if agg.Executed > 0 {
			successRate = float64(agg.Successful) / float64(agg.Executed) * 100
		}

		_, err = stmt.ExecContext(ctx,
			agg.Chain, agg.ArbType, agg.Hour, agg.TotalOpportunities, agg.Executed, agg.Successful,
			agg.TotalExpectedProfit.InexactFloat64(), agg.TotalActualProfit.InexactFloat64(), agg.AvgSpreadBps.InexactFloat64(), agg.MaxSpreadBps,
			agg.AvgDetectionTimeMs, agg.AvgExecutionTimeMs, executionRate, successRate,
		)
		if err != nil {
			logger.Debug("Failed to insert arbitrage hourly",
				logger.String("chain", agg.Chain),
				logger.Err(err),
			)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

// Node Aggregation

// StoreNodeDaily stores daily node aggregates
func (ltm *LongTermMemory) StoreNodeDaily(ctx context.Context, agg *NodeDailyAggregate) error {
	query := `INSERT INTO memory_nodes_daily (
		node_id, chain, dex, date, avg_life_force, avg_confidence,
		total_trades, success_rate, total_profit, snapshots
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	_, err := ltm.db.ExecContext(ctx, query,
		agg.NodeID, agg.Chain, agg.DEX, agg.Date, agg.AvgLifeForce, agg.AvgConfidence,
		agg.TotalTrades, agg.SuccessRate, agg.TotalProfit, agg.Snapshots,
	)
	if err != nil {
		return fmt.Errorf("store node daily: %w", err)
	}

	return nil
}

// StoreNodeDailyBatch stores multiple daily node aggregates
func (ltm *LongTermMemory) StoreNodeDailyBatch(ctx context.Context, aggregates []*NodeDailyAggregate) error {
	if len(aggregates) == 0 {
		return nil
	}

	tx, err := ltm.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `INSERT INTO memory_nodes_daily (
		node_id, chain, dex, date, avg_life_force, avg_confidence,
		total_trades, success_rate, total_profit, snapshots
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, agg := range aggregates {
		_, err = stmt.ExecContext(ctx,
			agg.NodeID, agg.Chain, agg.DEX, agg.Date, agg.AvgLifeForce, agg.AvgConfidence,
			agg.TotalTrades, agg.SuccessRate, agg.TotalProfit, agg.Snapshots,
		)
		if err != nil {
			logger.Debug("Failed to insert node daily",
				logger.String("node_id", agg.NodeID),
				logger.Err(err),
			)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

// Query Methods

// GetTradeStatsHourly retrieves hourly trade stats
func (ltm *LongTermMemory) GetTradeStatsHourly(ctx context.Context, chain string, hours int) ([]*TradeHourlyAggregate, error) {
	query := `SELECT
		chain, dex, hour, total_trades, successful_trades, failed_trades, simulated_trades,
		total_volume_in, total_volume_out, total_profit_usd, total_loss_usd, net_profit_usd,
		total_gas_cost, avg_slippage, max_slippage, avg_latency_ms,
		best_trade_profit, worst_trade_loss, win_rate
	FROM memory_trades_hourly
	WHERE chain = ? AND hour >= now() - INTERVAL ? HOUR
	ORDER BY hour DESC`

	rows, err := ltm.db.QueryContext(ctx, query, chain, hours)
	if err != nil {
		return nil, fmt.Errorf("query trade stats hourly: %w", err)
	}
	defer rows.Close()

	var stats []*TradeHourlyAggregate
	for rows.Next() {
		s := &TradeHourlyAggregate{}
		var winRate float64
		var volIn, volOut, profitUSD, lossUSD, netProfitUSD, gasCost, avgSlip, maxSlip, bestProfit, worstLoss float64
		if err := rows.Scan(
			&s.Chain, &s.DEX, &s.Hour, &s.TotalTrades, &s.SuccessfulTrades, &s.FailedTrades, &s.SimulatedTrades,
			&volIn, &volOut, &profitUSD, &lossUSD, &netProfitUSD,
			&gasCost, &avgSlip, &maxSlip, &s.AvgLatencyMs,
			&bestProfit, &worstLoss, &winRate,
		); err != nil {
			return nil, fmt.Errorf("scan trade stats: %w", err)
		}
		s.TotalVolumeIn = decimal.NewFromFloat(volIn)
		s.TotalVolumeOut = decimal.NewFromFloat(volOut)
		s.TotalProfitUSD = decimal.NewFromFloat(profitUSD)
		s.TotalLossUSD = decimal.NewFromFloat(lossUSD)
		s.NetProfitUSD = decimal.NewFromFloat(netProfitUSD)
		s.TotalGasCost = decimal.NewFromFloat(gasCost)
		s.AvgSlippage = decimal.NewFromFloat(avgSlip)
		s.MaxSlippage = decimal.NewFromFloat(maxSlip)
		s.BestTradeProfit = decimal.NewFromFloat(bestProfit)
		s.WorstTradeLoss = decimal.NewFromFloat(worstLoss)
		stats = append(stats, s)
	}

	return stats, nil
}

// GetTradeStatsDaily retrieves daily trade stats
func (ltm *LongTermMemory) GetTradeStatsDaily(ctx context.Context, chain string, days int) ([]*TradeDailyAggregate, error) {
	query := `SELECT
		chain, dex, date, total_trades, successful_trades, failed_trades, simulated_trades,
		total_volume_usd, total_profit_usd, total_loss_usd, net_profit_usd,
		total_gas_cost, avg_slippage, avg_latency_ms, win_rate, unique_pools, unique_tokens
	FROM memory_trades_daily
	WHERE chain = ? AND date >= today() - INTERVAL ? DAY
	ORDER BY date DESC`

	rows, err := ltm.db.QueryContext(ctx, query, chain, days)
	if err != nil {
		return nil, fmt.Errorf("query trade stats daily: %w", err)
	}
	defer rows.Close()

	var stats []*TradeDailyAggregate
	for rows.Next() {
		s := &TradeDailyAggregate{}
		var winRate float64
		var volUSD, profitUSD, lossUSD, netProfitUSD, gasCost, avgSlip float64
		if err := rows.Scan(
			&s.Chain, &s.DEX, &s.Date, &s.TotalTrades, &s.SuccessfulTrades, &s.FailedTrades, &s.SimulatedTrades,
			&volUSD, &profitUSD, &lossUSD, &netProfitUSD,
			&gasCost, &avgSlip, &s.AvgLatencyMs, &winRate, &s.UniquePools, &s.UniqueTokens,
		); err != nil {
			return nil, fmt.Errorf("scan trade stats: %w", err)
		}
		s.TotalVolumeUSD = decimal.NewFromFloat(volUSD)
		s.TotalProfitUSD = decimal.NewFromFloat(profitUSD)
		s.TotalLossUSD = decimal.NewFromFloat(lossUSD)
		s.NetProfitUSD = decimal.NewFromFloat(netProfitUSD)
		s.TotalGasCost = decimal.NewFromFloat(gasCost)
		s.AvgSlippage = decimal.NewFromFloat(avgSlip)
		stats = append(stats, s)
	}

	return stats, nil
}

// GetPriceHistory retrieves hourly OHLC for a pool
func (ltm *LongTermMemory) GetPriceHistory(ctx context.Context, chain, poolAddress string, hours int) ([]*PriceHourlyAggregate, error) {
	query := `SELECT
		chain, dex, pool_address, token0, token1, hour,
		open_price, high_price, low_price, close_price, avg_price,
		total_updates, avg_liquidity_usd, min_liquidity_usd, max_liquidity_usd
	FROM memory_prices_hourly
	WHERE chain = ? AND pool_address = ? AND hour >= now() - INTERVAL ? HOUR
	ORDER BY hour DESC`

	rows, err := ltm.db.QueryContext(ctx, query, chain, poolAddress, hours)
	if err != nil {
		return nil, fmt.Errorf("query price history: %w", err)
	}
	defer rows.Close()

	var history []*PriceHourlyAggregate
	for rows.Next() {
		p := &PriceHourlyAggregate{}
		var openP, highP, lowP, closeP, avgP, avgLiq, minLiq, maxLiq float64
		if err := rows.Scan(
			&p.Chain, &p.DEX, &p.PoolAddress, &p.Token0, &p.Token1, &p.Hour,
			&openP, &highP, &lowP, &closeP, &avgP,
			&p.TotalUpdates, &avgLiq, &minLiq, &maxLiq,
		); err != nil {
			return nil, fmt.Errorf("scan price history: %w", err)
		}
		p.OpenPrice = decimal.NewFromFloat(openP)
		p.HighPrice = decimal.NewFromFloat(highP)
		p.LowPrice = decimal.NewFromFloat(lowP)
		p.ClosePrice = decimal.NewFromFloat(closeP)
		p.AvgPrice = decimal.NewFromFloat(avgP)
		p.AvgLiquidity = decimal.NewFromFloat(avgLiq)
		p.MinLiquidity = decimal.NewFromFloat(minLiq)
		p.MaxLiquidity = decimal.NewFromFloat(maxLiq)
		history = append(history, p)
	}

	return history, nil
}

// GetArbitrageStats retrieves arbitrage statistics
func (ltm *LongTermMemory) GetArbitrageStats(ctx context.Context, chain string, hours int) ([]*ArbitrageHourlyAggregate, error) {
	query := `SELECT
		chain, arb_type, hour, total_opportunities, executed, successful,
		total_expected_profit, total_actual_profit, avg_spread_bps, max_spread_bps,
		avg_detection_time_ms, avg_execution_time_ms, execution_rate, success_rate
	FROM memory_arbitrages_hourly
	WHERE chain = ? AND hour >= now() - INTERVAL ? HOUR
	ORDER BY hour DESC`

	rows, err := ltm.db.QueryContext(ctx, query, chain, hours)
	if err != nil {
		return nil, fmt.Errorf("query arbitrage stats: %w", err)
	}
	defer rows.Close()

	var stats []*ArbitrageHourlyAggregate
	for rows.Next() {
		s := &ArbitrageHourlyAggregate{}
		var executionRate, successRate float64
		var expectedProfit, actualProfit, avgSpread float64
		if err := rows.Scan(
			&s.Chain, &s.ArbType, &s.Hour, &s.TotalOpportunities, &s.Executed, &s.Successful,
			&expectedProfit, &actualProfit, &avgSpread, &s.MaxSpreadBps,
			&s.AvgDetectionTimeMs, &s.AvgExecutionTimeMs, &executionRate, &successRate,
		); err != nil {
			return nil, fmt.Errorf("scan arbitrage stats: %w", err)
		}
		s.TotalExpectedProfit = decimal.NewFromFloat(expectedProfit)
		s.TotalActualProfit = decimal.NewFromFloat(actualProfit)
		s.AvgSpreadBps = decimal.NewFromFloat(avgSpread)
		stats = append(stats, s)
	}

	return stats, nil
}

// GetStats returns memory statistics
func (ltm *LongTermMemory) GetStats(ctx context.Context) (map[string]interface{}, error) {
	stats := make(map[string]interface{})

	tables := map[string]string{
		"prices_hourly":     "memory_prices_hourly",
		"trades_hourly":     "memory_trades_hourly",
		"trades_daily":      "memory_trades_daily",
		"arbitrages_hourly": "memory_arbitrages_hourly",
		"nodes_daily":       "memory_nodes_daily",
		"connections_daily": "memory_connections_daily",
	}

	for name, table := range tables {
		var count int64
		query := fmt.Sprintf("SELECT count() FROM %s", table)
		if err := ltm.db.QueryRowContext(ctx, query).Scan(&count); err != nil {
			stats[name] = -1
		} else {
			stats[name] = count
		}
	}

	return stats, nil
}

// Aggregate Types

// PriceHourlyAggregate represents hourly OHLC price data
type PriceHourlyAggregate struct {
	Chain        string          `json:"chain"`
	DEX          string          `json:"dex"`
	PoolAddress  string          `json:"pool_address"`
	Token0       string          `json:"token0"`
	Token1       string          `json:"token1"`
	Hour         time.Time       `json:"hour"`
	OpenPrice    decimal.Decimal `json:"open_price"`
	HighPrice    decimal.Decimal `json:"high_price"`
	LowPrice     decimal.Decimal `json:"low_price"`
	ClosePrice   decimal.Decimal `json:"close_price"`
	AvgPrice     decimal.Decimal `json:"avg_price"`
	TotalUpdates int64           `json:"total_updates"`
	AvgLiquidity decimal.Decimal `json:"avg_liquidity"`
	MinLiquidity decimal.Decimal `json:"min_liquidity"`
	MaxLiquidity decimal.Decimal `json:"max_liquidity"`
}

// TradeHourlyAggregate represents hourly trade statistics
type TradeHourlyAggregate struct {
	Chain            string          `json:"chain"`
	DEX              string          `json:"dex"`
	Hour             time.Time       `json:"hour"`
	TotalTrades      int             `json:"total_trades"`
	SuccessfulTrades int             `json:"successful_trades"`
	FailedTrades     int             `json:"failed_trades"`
	SimulatedTrades  int             `json:"simulated_trades"`
	TotalVolumeIn    decimal.Decimal `json:"total_volume_in"`
	TotalVolumeOut   decimal.Decimal `json:"total_volume_out"`
	TotalProfitUSD   decimal.Decimal `json:"total_profit_usd"`
	TotalLossUSD     decimal.Decimal `json:"total_loss_usd"`
	NetProfitUSD     decimal.Decimal `json:"net_profit_usd"`
	TotalGasCost     decimal.Decimal `json:"total_gas_cost"`
	AvgSlippage      decimal.Decimal `json:"avg_slippage"`
	MaxSlippage      decimal.Decimal `json:"max_slippage"`
	AvgLatencyMs     float64         `json:"avg_latency_ms"`
	BestTradeProfit  decimal.Decimal `json:"best_trade_profit"`
	WorstTradeLoss   decimal.Decimal `json:"worst_trade_loss"`
}

// TradeDailyAggregate represents daily trade statistics
type TradeDailyAggregate struct {
	Chain            string          `json:"chain"`
	DEX              string          `json:"dex"`
	Date             time.Time       `json:"date"`
	TotalTrades      int             `json:"total_trades"`
	SuccessfulTrades int             `json:"successful_trades"`
	FailedTrades     int             `json:"failed_trades"`
	SimulatedTrades  int             `json:"simulated_trades"`
	TotalVolumeUSD   decimal.Decimal `json:"total_volume_usd"`
	TotalProfitUSD   decimal.Decimal `json:"total_profit_usd"`
	TotalLossUSD     decimal.Decimal `json:"total_loss_usd"`
	NetProfitUSD     decimal.Decimal `json:"net_profit_usd"`
	TotalGasCost     decimal.Decimal `json:"total_gas_cost"`
	AvgSlippage      decimal.Decimal `json:"avg_slippage"`
	AvgLatencyMs     float64         `json:"avg_latency_ms"`
	UniquePools      int             `json:"unique_pools"`
	UniqueTokens     int             `json:"unique_tokens"`
}

// ArbitrageHourlyAggregate represents hourly arbitrage statistics
type ArbitrageHourlyAggregate struct {
	Chain               string          `json:"chain"`
	ArbType             string          `json:"arb_type"`
	Hour                time.Time       `json:"hour"`
	TotalOpportunities  int             `json:"total_opportunities"`
	Executed            int             `json:"executed"`
	Successful          int             `json:"successful"`
	TotalExpectedProfit decimal.Decimal `json:"total_expected_profit"`
	TotalActualProfit   decimal.Decimal `json:"total_actual_profit"`
	AvgSpreadBps        decimal.Decimal `json:"avg_spread_bps"`
	MaxSpreadBps        int             `json:"max_spread_bps"`
	AvgDetectionTimeMs  float64         `json:"avg_detection_time_ms"`
	AvgExecutionTimeMs  float64         `json:"avg_execution_time_ms"`
}

// NodeDailyAggregate represents daily node statistics
type NodeDailyAggregate struct {
	NodeID        string          `json:"node_id"`
	Chain         string          `json:"chain"`
	DEX           string          `json:"dex"`
	Date          time.Time       `json:"date"`
	AvgLifeForce  float64         `json:"avg_life_force"`
	AvgConfidence float64         `json:"avg_confidence"`
	TotalTrades   int             `json:"total_trades"`
	SuccessRate   float64         `json:"success_rate"`
	TotalProfit   decimal.Decimal `json:"total_profit"`
	Snapshots     int             `json:"snapshots"`
}

// ConnectionDailyAggregate represents daily connection statistics
type ConnectionDailyAggregate struct {
	ConnectionID string    `json:"connection_id"`
	SourceID     string    `json:"source_id"`
	TargetID     string    `json:"target_id"`
	Date         time.Time `json:"date"`
	AvgWeight    float64   `json:"avg_weight"`
	AvgStrength  float64   `json:"avg_strength"`
	TotalLTP     int       `json:"total_ltp"`
	TotalLTD     int       `json:"total_ltd"`
	Snapshots    int       `json:"snapshots"`
}
