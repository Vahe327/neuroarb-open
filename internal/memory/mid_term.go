package memory

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"neuroarb/pkg/logger"
)

// MidTermMemory provides PostgreSQL-backed storage for 7-day retention
// Stores detailed data that's too large for RAM but needed for recent analysis
type MidTermMemory struct {
	db     *sql.DB
	config *MidTermConfig
}

// MidTermConfig holds mid-term memory configuration
type MidTermConfig struct {
	RetentionDays int           `json:"retention_days"`
	CleanupHour   int           `json:"cleanup_hour"` // Hour of day to run cleanup (0-23)
	BatchSize     int           `json:"batch_size"`
	QueryTimeout  time.Duration `json:"query_timeout"`
}

// DefaultMidTermConfig returns default configuration
func DefaultMidTermConfig() *MidTermConfig {
	return &MidTermConfig{
		RetentionDays: 7,
		CleanupHour:   3, // 3 AM
		BatchSize:     1000,
		QueryTimeout:  30 * time.Second,
	}
}

// NewMidTermMemory creates a new mid-term memory store
func NewMidTermMemory(db *sql.DB, config *MidTermConfig) *MidTermMemory {
	if config == nil {
		config = DefaultMidTermConfig()
	}

	return &MidTermMemory{
		db:     db,
		config: config,
	}
}

// Initialize creates the required tables
func (mtm *MidTermMemory) Initialize(ctx context.Context) error {
	queries := []string{
		// Price history table
		`CREATE TABLE IF NOT EXISTS memory_prices (
			id SERIAL PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			dex VARCHAR(50) NOT NULL,
			pool_address VARCHAR(100) NOT NULL,
			token0 VARCHAR(100) NOT NULL,
			token1 VARCHAR(100) NOT NULL,
			price DECIMAL(38,18) NOT NULL,
			reserve0 DECIMAL(38,0),
			reserve1 DECIMAL(38,0),
			liquidity_usd DECIMAL(20,2),
			block_number BIGINT,
			created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
			CONSTRAINT unique_price UNIQUE (chain, dex, pool_address, block_number)
		)`,

		// Trade history table
		`CREATE TABLE IF NOT EXISTS memory_trades (
			id VARCHAR(64) PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			dex VARCHAR(50) NOT NULL,
			pool_address VARCHAR(100) NOT NULL,
			token_in VARCHAR(100) NOT NULL,
			token_out VARCHAR(100) NOT NULL,
			amount_in DECIMAL(38,18) NOT NULL,
			amount_out DECIMAL(38,18) NOT NULL,
			expected_out DECIMAL(38,18),
			slippage_pct DECIMAL(10,4),
			gas_cost DECIMAL(38,18),
			gas_price DECIMAL(38,18),
			profit_usd DECIMAL(20,4),
			profit_pct DECIMAL(10,4),
			success BOOLEAN NOT NULL,
			fail_reason TEXT,
			tx_hash VARCHAR(100),
			block_number BIGINT,
			latency_ms INTEGER,
			is_simulated BOOLEAN DEFAULT FALSE,
			created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW()
		)`,

		// Arbitrage history table
		`CREATE TABLE IF NOT EXISTS memory_arbitrages (
			id VARCHAR(64) PRIMARY KEY,
			chain VARCHAR(20) NOT NULL,
			arb_type VARCHAR(20) NOT NULL,
			pools JSONB NOT NULL,
			dexes JSONB NOT NULL,
			token_path JSONB NOT NULL,
			spread_bps INTEGER NOT NULL,
			expected_profit DECIMAL(20,4) NOT NULL,
			actual_profit DECIMAL(20,4),
			was_executed BOOLEAN DEFAULT FALSE,
			was_successful BOOLEAN DEFAULT FALSE,
			detection_time_ms INTEGER,
			execution_time_ms INTEGER,
			created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW()
		)`,

		// Node state history table
		`CREATE TABLE IF NOT EXISTS memory_nodes (
			id SERIAL PRIMARY KEY,
			node_id VARCHAR(64) NOT NULL,
			address VARCHAR(100) NOT NULL,
			chain VARCHAR(20) NOT NULL,
			dex VARCHAR(50),
			life_force DECIMAL(5,4) NOT NULL,
			confidence DECIMAL(5,4) NOT NULL,
			trade_count INTEGER NOT NULL,
			success_rate DECIMAL(5,4),
			total_profit DECIMAL(20,4),
			created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW()
		)`,

		// Connection state history table
		`CREATE TABLE IF NOT EXISTS memory_connections (
			id SERIAL PRIMARY KEY,
			connection_id VARCHAR(64) NOT NULL,
			source_id VARCHAR(64) NOT NULL,
			target_id VARCHAR(64) NOT NULL,
			weight DECIMAL(5,4) NOT NULL,
			strength DECIMAL(5,4) NOT NULL,
			ltp_count INTEGER NOT NULL,
			ltd_count INTEGER NOT NULL,
			created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW()
		)`,

		// Indexes
		`CREATE INDEX IF NOT EXISTS idx_memory_prices_chain_time ON memory_prices(chain, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_trades_chain_time ON memory_trades(chain, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_arbs_chain_time ON memory_arbitrages(chain, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_nodes_node_id ON memory_nodes(node_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_connections_conn_id ON memory_connections(connection_id, created_at DESC)`,
	}

	for _, query := range queries {
		if _, err := mtm.db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("initialize mid-term memory: %w", err)
		}
	}

	logger.Info("Mid-term memory initialized",
		logger.Int("retention_days", mtm.config.RetentionDays),
	)

	return nil
}

// Price Operations

// StorePrices batch stores prices
func (mtm *MidTermMemory) StorePrices(ctx context.Context, prices []*PriceMemory) error {
	if len(prices) == 0 {
		return nil
	}

	tx, err := mtm.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO memory_prices (chain, dex, pool_address, token0, token1, price, reserve0, reserve1, liquidity_usd, block_number, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (chain, dex, pool_address, block_number) DO NOTHING
	`)
	if err != nil {
		return fmt.Errorf("prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, p := range prices {
		_, err = stmt.ExecContext(ctx,
			p.Chain, p.DEX, p.PoolAddress, p.Token0, p.Token1,
			p.Price, p.Reserve0, p.Reserve1, p.Liquidity, p.BlockNumber, p.Timestamp,
		)
		if err != nil {
			logger.Debug("Failed to insert price",
				logger.String("pool", p.PoolAddress),
				logger.Err(err),
			)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

// GetPriceHistory retrieves price history for a pool
func (mtm *MidTermMemory) GetPriceHistory(ctx context.Context, chain, poolAddress string, limit int) ([]*PriceMemory, error) {
	query := `
		SELECT chain, dex, pool_address, token0, token1, price, reserve0, reserve1, liquidity_usd, block_number, created_at
		FROM memory_prices
		WHERE chain = $1 AND pool_address = $2
		ORDER BY created_at DESC
		LIMIT $3
	`

	rows, err := mtm.db.QueryContext(ctx, query, chain, poolAddress, limit)
	if err != nil {
		return nil, fmt.Errorf("query price history: %w", err)
	}
	defer rows.Close()

	var prices []*PriceMemory
	for rows.Next() {
		p := &PriceMemory{}
		if err := rows.Scan(
			&p.Chain, &p.DEX, &p.PoolAddress, &p.Token0, &p.Token1,
			&p.Price, &p.Reserve0, &p.Reserve1, &p.Liquidity, &p.BlockNumber, &p.Timestamp,
		); err != nil {
			return nil, fmt.Errorf("scan price: %w", err)
		}
		prices = append(prices, p)
	}

	return prices, nil
}

// Trade Operations

// StoreTrade stores a trade
func (mtm *MidTermMemory) StoreTrade(ctx context.Context, trade *TradeMemory) error {
	query := `
		INSERT INTO memory_trades (
			id, chain, dex, pool_address, token_in, token_out,
			amount_in, amount_out, expected_out, slippage_pct,
			gas_cost, gas_price, profit_usd, profit_pct,
			success, fail_reason, tx_hash, block_number,
			latency_ms, is_simulated, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21)
		ON CONFLICT (id) DO NOTHING
	`

	_, err := mtm.db.ExecContext(ctx, query,
		trade.ID, trade.Chain, trade.DEX, trade.PoolAddress, trade.TokenIn, trade.TokenOut,
		trade.AmountIn, trade.AmountOut, trade.ExpectedOut, trade.SlippagePct,
		trade.GasCost, trade.GasPrice, trade.ProfitUSD, trade.ProfitPct,
		trade.Success, trade.FailReason, trade.TxHash, trade.BlockNumber,
		trade.LatencyMs, trade.IsSimulated, trade.Timestamp,
	)
	if err != nil {
		return fmt.Errorf("store trade: %w", err)
	}

	return nil
}

// StoreTrades batch stores trades
func (mtm *MidTermMemory) StoreTrades(ctx context.Context, trades []*TradeMemory) error {
	for _, trade := range trades {
		if err := mtm.StoreTrade(ctx, trade); err != nil {
			logger.Debug("Failed to store trade",
				logger.String("id", trade.ID),
				logger.Err(err),
			)
		}
	}
	return nil
}

// GetTradeHistory retrieves trade history
func (mtm *MidTermMemory) GetTradeHistory(ctx context.Context, chain string, limit int) ([]*TradeMemory, error) {
	query := `
		SELECT id, chain, dex, pool_address, token_in, token_out,
			amount_in, amount_out, expected_out, slippage_pct,
			gas_cost, gas_price, profit_usd, profit_pct,
			success, fail_reason, tx_hash, block_number,
			latency_ms, is_simulated, created_at
		FROM memory_trades
		WHERE chain = $1
		ORDER BY created_at DESC
		LIMIT $2
	`

	rows, err := mtm.db.QueryContext(ctx, query, chain, limit)
	if err != nil {
		return nil, fmt.Errorf("query trade history: %w", err)
	}
	defer rows.Close()

	var trades []*TradeMemory
	for rows.Next() {
		t := &TradeMemory{}
		var failReason, txHash sql.NullString
		if err := rows.Scan(
			&t.ID, &t.Chain, &t.DEX, &t.PoolAddress, &t.TokenIn, &t.TokenOut,
			&t.AmountIn, &t.AmountOut, &t.ExpectedOut, &t.SlippagePct,
			&t.GasCost, &t.GasPrice, &t.ProfitUSD, &t.ProfitPct,
			&t.Success, &failReason, &txHash, &t.BlockNumber,
			&t.LatencyMs, &t.IsSimulated, &t.Timestamp,
		); err != nil {
			return nil, fmt.Errorf("scan trade: %w", err)
		}
		if failReason.Valid {
			t.FailReason = failReason.String
		}
		if txHash.Valid {
			t.TxHash = txHash.String
		}
		trades = append(trades, t)
	}

	return trades, nil
}

// GetTradeStats returns trade statistics for a period
func (mtm *MidTermMemory) GetTradeStats(ctx context.Context, chain string, days int) (map[string]interface{}, error) {
	query := `
		SELECT
			COUNT(*) as total_trades,
			SUM(CASE WHEN success THEN 1 ELSE 0 END) as successful_trades,
			SUM(CASE WHEN NOT success THEN 1 ELSE 0 END) as failed_trades,
			COALESCE(SUM(CASE WHEN success THEN profit_usd ELSE 0 END), 0) as total_profit,
			COALESCE(SUM(CASE WHEN NOT success THEN ABS(profit_usd) ELSE 0 END), 0) as total_loss,
			COALESCE(AVG(slippage_pct), 0) as avg_slippage,
			COALESCE(AVG(latency_ms), 0) as avg_latency
		FROM memory_trades
		WHERE chain = $1 AND created_at > NOW() - INTERVAL '1 day' * $2
	`

	var stats struct {
		TotalTrades      int
		SuccessfulTrades int
		FailedTrades     int
		TotalProfit      decimal.Decimal
		TotalLoss        decimal.Decimal
		AvgSlippage      decimal.Decimal
		AvgLatency       float64
	}

	err := mtm.db.QueryRowContext(ctx, query, chain, days).Scan(
		&stats.TotalTrades, &stats.SuccessfulTrades, &stats.FailedTrades,
		&stats.TotalProfit, &stats.TotalLoss, &stats.AvgSlippage, &stats.AvgLatency,
	)
	if err != nil {
		return nil, fmt.Errorf("query trade stats: %w", err)
	}

	successRate := float64(0)
	if stats.TotalTrades > 0 {
		successRate = float64(stats.SuccessfulTrades) / float64(stats.TotalTrades)
	}

	return map[string]interface{}{
		"total_trades":      stats.TotalTrades,
		"successful_trades": stats.SuccessfulTrades,
		"failed_trades":     stats.FailedTrades,
		"success_rate":      successRate,
		"total_profit":      stats.TotalProfit.String(),
		"total_loss":        stats.TotalLoss.String(),
		"net_profit":        stats.TotalProfit.Sub(stats.TotalLoss).String(),
		"avg_slippage":      stats.AvgSlippage.String(),
		"avg_latency_ms":    stats.AvgLatency,
	}, nil
}

// Arbitrage Operations

// StoreArbitrage stores an arbitrage opportunity
func (mtm *MidTermMemory) StoreArbitrage(ctx context.Context, arb *ArbitrageMemory) error {
	query := `
		INSERT INTO memory_arbitrages (
			id, chain, arb_type, pools, dexes, token_path,
			spread_bps, expected_profit, actual_profit,
			was_executed, was_successful, detection_time_ms, execution_time_ms, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (id) DO NOTHING
	`

	_, err := mtm.db.ExecContext(ctx, query,
		arb.ID, arb.Chain, arb.Type, arb.Pools, arb.DEXes, arb.TokenPath,
		arb.SpreadBps, arb.ExpectedProfit, arb.ActualProfit,
		arb.WasExecuted, arb.WasSuccessful, arb.DetectionTimeMs, arb.ExecutionTimeMs, arb.Timestamp,
	)
	if err != nil {
		return fmt.Errorf("store arbitrage: %w", err)
	}

	return nil
}

// StoreArbitrages batch stores arbitrages
func (mtm *MidTermMemory) StoreArbitrages(ctx context.Context, arbs []*ArbitrageMemory) error {
	for _, arb := range arbs {
		if err := mtm.StoreArbitrage(ctx, arb); err != nil {
			logger.Debug("Failed to store arbitrage",
				logger.String("id", arb.ID),
				logger.Err(err),
			)
		}
	}
	return nil
}

// Node/Connection Operations

// StoreNodeSnapshot stores a node state snapshot
func (mtm *MidTermMemory) StoreNodeSnapshot(ctx context.Context, node *NodeMemory) error {
	query := `
		INSERT INTO memory_nodes (node_id, address, chain, dex, life_force, confidence, trade_count, success_rate, total_profit, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`

	_, err := mtm.db.ExecContext(ctx, query,
		node.NodeID, node.Address, node.Chain, node.DEX,
		node.LifeForce, node.Confidence, node.TradeCount, node.SuccessRate, node.TotalProfit, node.Timestamp,
	)
	if err != nil {
		return fmt.Errorf("store node snapshot: %w", err)
	}

	return nil
}

// StoreConnectionSnapshot stores a connection state snapshot
func (mtm *MidTermMemory) StoreConnectionSnapshot(ctx context.Context, conn *ConnectionMemory) error {
	query := `
		INSERT INTO memory_connections (connection_id, source_id, target_id, weight, strength, ltp_count, ltd_count, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`

	_, err := mtm.db.ExecContext(ctx, query,
		conn.ConnectionID, conn.SourceID, conn.TargetID,
		conn.Weight, conn.Strength, conn.LTPCount, conn.LTDCount, conn.Timestamp,
	)
	if err != nil {
		return fmt.Errorf("store connection snapshot: %w", err)
	}

	return nil
}

// Cleanup

// CleanupOldData removes data older than retention period
func (mtm *MidTermMemory) CleanupOldData(ctx context.Context) (int64, error) {
	cutoff := time.Now().AddDate(0, 0, -mtm.config.RetentionDays)
	totalDeleted := int64(0)

	tables := []string{
		"memory_prices",
		"memory_trades",
		"memory_arbitrages",
		"memory_nodes",
		"memory_connections",
	}

	for _, table := range tables {
		query := fmt.Sprintf("DELETE FROM %s WHERE created_at < $1", table)
		result, err := mtm.db.ExecContext(ctx, query, cutoff)
		if err != nil {
			logger.Error("Failed to cleanup table",
				logger.String("table", table),
				logger.Err(err),
			)
			continue
		}
		rows, _ := result.RowsAffected()
		totalDeleted += rows
	}

	logger.Info("Mid-term memory cleanup completed",
		logger.Int64("deleted", totalDeleted),
		logger.Int("retention_days", mtm.config.RetentionDays),
	)

	return totalDeleted, nil
}

// GetStats returns memory statistics
func (mtm *MidTermMemory) GetStats(ctx context.Context) (map[string]interface{}, error) {
	stats := make(map[string]interface{})

	tables := map[string]string{
		"prices":      "memory_prices",
		"trades":      "memory_trades",
		"arbitrages":  "memory_arbitrages",
		"nodes":       "memory_nodes",
		"connections": "memory_connections",
	}

	for name, table := range tables {
		var count int64
		query := fmt.Sprintf("SELECT COUNT(*) FROM %s", table)
		if err := mtm.db.QueryRowContext(ctx, query).Scan(&count); err != nil {
			stats[name] = -1
		} else {
			stats[name] = count
		}
	}

	stats["retention_days"] = mtm.config.RetentionDays

	return stats, nil
}
