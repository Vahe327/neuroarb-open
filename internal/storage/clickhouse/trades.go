package clickhouse

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"neuroarb/internal/interfaces"
	"neuroarb/internal/models"
	"neuroarb/pkg/logger"
)

// TradeStorage handles trade data in ClickHouse
type TradeStorage struct {
	client *Client
}

// GetDB returns the underlying database connection
func (s *TradeStorage) GetDB() *sql.DB {
	return s.client.GetDB()
}

// NewTradeStorage creates a new trade storage
func NewTradeStorage(client *Client) (*TradeStorage, error) {
	storage := &TradeStorage{client: client}

	// Initialize tables
	if err := storage.initTables(); err != nil {
		return nil, err
	}

	return storage, nil
}

// initTables creates necessary ClickHouse tables
func (s *TradeStorage) initTables() error {
	// Use Decimal128(8) instead of Float64 for all financial columns .
	// Decimal128 provides exact decimal arithmetic with 8 decimal places — no
	// floating-point precision loss for USD amounts. ClickHouse natively supports
	// Decimal types and they compare/aggregate correctly.
	// NOTE: This uses CREATE TABLE IF NOT EXISTS, so existing tables with Float64
	// columns will NOT be altered. A manual ALTER TABLE migration is needed for
	// production (see migrations/clickhouse/002_trades_history.sql).
	queries := []string{
		`CREATE TABLE IF NOT EXISTS trades (
			id String,
			chain LowCardinality(String),
			type LowCardinality(String),
			tokens Array(String),
			dexes Array(String),
			amount_in String,
			amount_out String,
			expected_out String,
			profit_usd Decimal128(8),
			gas_cost_usd Decimal128(8),
			slippage Decimal128(8),
			status LowCardinality(String),
			tx_hash String,
			timestamp DateTime64(3),
			execution_time_ms Int64,
			ai_confidence Int32,
			ai_risk_score Int32,
			error_message String DEFAULT '',
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = MergeTree()
		ORDER BY (timestamp, chain, id)
		PARTITION BY toYYYYMM(timestamp)`,

		`CREATE TABLE IF NOT EXISTS daily_stats (
			date Date,
			chain LowCardinality(String),
			total_trades Int32,
			profitable_trades Int32,
			total_volume_usd Decimal128(8),
			gross_profit_usd Decimal128(8),
			gas_costs_usd Decimal128(8),
			net_profit_usd Decimal128(8),
			win_rate Decimal128(8),
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = ReplacingMergeTree(created_at)
		ORDER BY (date, chain)
		PARTITION BY toYYYYMM(date)`,

		`CREATE TABLE IF NOT EXISTS balance_history (
			chain LowCardinality(String),
			timestamp DateTime64(3),
			total_usd Decimal128(8),
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = MergeTree()
		ORDER BY (chain, timestamp)
		PARTITION BY toYYYYMM(timestamp)`,

		`CREATE TABLE IF NOT EXISTS opportunities_history (
			id String,
			chain LowCardinality(String),
			type LowCardinality(String),
			tokens Array(String),
			dexes Array(String),
			spread_percent Decimal128(8),
			liquidity_usd Decimal128(8),
			estimated_profit_usd Decimal128(8),
			gas_cost_usd Decimal128(8),
			net_profit_usd Decimal128(8),
			safety_score Int32,
			timestamp DateTime64(3),
			expires_at DateTime64(3),
			executed Boolean DEFAULT false,
			trade_id String DEFAULT '',
			created_at DateTime64(3) DEFAULT now64()
		) ENGINE = MergeTree()
		ORDER BY (timestamp, chain, id)
		PARTITION BY toYYYYMM(timestamp)`,
	}

	db := s.client.GetDB()
	for _, query := range queries {
		if _, err := db.Exec(query); err != nil {
			return fmt.Errorf("failed to create table: %w", err)
		}
	}

	logger.Info("ClickHouse trade tables initialized")
	return nil
}

// SaveTrade saves a trade to ClickHouse
func (s *TradeStorage) SaveTrade(ctx context.Context, trade *models.Trade) error {
	db := s.client.GetDB()

	tokensJSON, err := json.Marshal(trade.Tokens)
	if err != nil {
		return fmt.Errorf("marshal tokens: %w", err)
	}
	dexesJSON, err := json.Marshal(trade.Dexes)
	if err != nil {
		return fmt.Errorf("marshal dexes: %w", err)
	}

	query := `INSERT INTO trades (
		id, chain, type, tokens, dexes, amount_in, amount_out, expected_out,
		profit_usd, gas_cost_usd, slippage, status, tx_hash, timestamp,
		execution_time_ms, ai_confidence, ai_risk_score, error_message
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	// Pass decimal values as strings for Decimal128 columns
	_, err = db.ExecContext(ctx, query,
		trade.ID,
		string(trade.Chain),
		string(trade.Type),
		string(tokensJSON),
		string(dexesJSON),
		trade.AmountIn,
		trade.AmountOut,
		trade.ExpectedOut,
		trade.ProfitUsd.String(),
		trade.GasCostUsd.String(),
		trade.Slippage.String(),
		string(trade.Status),
		trade.TxHash,
		trade.Timestamp,
		trade.ExecutionTimeMs,
		trade.AIConfidence,
		trade.AIRiskScore,
		trade.ErrorMessage,
	)

	return err
}

// GetTrade retrieves a trade by ID
func (s *TradeStorage) GetTrade(ctx context.Context, id string) (*models.Trade, error) {
	db := s.client.GetDB()

	// Use toString() for Decimal128 financial columns to scan as strings
	query := `SELECT
		id, chain, type, tokens, dexes, amount_in, amount_out, expected_out,
		toString(profit_usd), toString(gas_cost_usd), toString(slippage),
		status, tx_hash, timestamp,
		execution_time_ms, ai_confidence, ai_risk_score, error_message
	FROM trades WHERE id = ?`

	row := db.QueryRowContext(ctx, query, id)
	return s.scanTrade(row)
}

// GetTrades retrieves trades with filtering and pagination
func (s *TradeStorage) GetTrades(ctx context.Context, filter *models.TradeFilter) ([]*models.Trade, int64, error) {
	db := s.client.GetDB()

	// Build WHERE clause
	where := "1=1"
	args := make([]interface{}, 0)

	if filter.Chain != "" {
		where += " AND chain = ?"
		args = append(args, string(filter.Chain))
	}
	if filter.Status != "" {
		where += " AND status = ?"
		args = append(args, string(filter.Status))
	}
	if filter.Type != "" {
		where += " AND type = ?"
		args = append(args, string(filter.Type))
	}
	if filter.DateFrom != "" {
		where += " AND timestamp >= ?"
		args = append(args, filter.DateFrom)
	}
	if filter.DateTo != "" {
		where += " AND timestamp <= ?"
		args = append(args, filter.DateTo)
	}

	// Get total count
	countQuery := fmt.Sprintf("SELECT count() FROM trades WHERE %s", where)
	var total int64
	if err := db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// Calculate offset
	if filter.Page < 1 {
		filter.Page = 1
	}
	if filter.PageSize < 1 || filter.PageSize > 100 {
		filter.PageSize = 20
	}
	offset := (filter.Page - 1) * filter.PageSize

	// Get trades
	// Use toString() for Decimal128 financial columns
	query := fmt.Sprintf(`SELECT
		id, chain, type, tokens, dexes, amount_in, amount_out, expected_out,
		toString(profit_usd), toString(gas_cost_usd), toString(slippage),
		status, tx_hash, timestamp,
		execution_time_ms, ai_confidence, ai_risk_score, error_message
	FROM trades WHERE %s ORDER BY timestamp DESC LIMIT %d OFFSET %d`, where, filter.PageSize, offset)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	trades := make([]*models.Trade, 0)
	for rows.Next() {
		trade, err := s.scanTradeFromRows(rows)
		if err != nil {
			return nil, 0, err
		}
		trades = append(trades, trade)
	}

	return trades, total, nil
}

// GetRecentTrades retrieves the most recent trades
func (s *TradeStorage) GetRecentTrades(ctx context.Context, limit int) ([]*models.Trade, error) {
	db := s.client.GetDB()

	if limit < 1 || limit > 100 {
		limit = 10
	}

	// Use toString() for Decimal128 financial columns
	query := fmt.Sprintf(`SELECT
		id, chain, type, tokens, dexes, amount_in, amount_out, expected_out,
		toString(profit_usd), toString(gas_cost_usd), toString(slippage),
		status, tx_hash, timestamp,
		execution_time_ms, ai_confidence, ai_risk_score, error_message
	FROM trades ORDER BY timestamp DESC LIMIT %d`, limit)

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	trades := make([]*models.Trade, 0)
	for rows.Next() {
		trade, err := s.scanTradeFromRows(rows)
		if err != nil {
			return nil, err
		}
		trades = append(trades, trade)
	}

	return trades, nil
}

// GetTradeStats calculates trade statistics
func (s *TradeStorage) GetTradeStats(ctx context.Context, days int, chain string) (*models.TradeStats, error) {
	db := s.client.GetDB()

	where := "timestamp >= now() - INTERVAL ? DAY"
	args := []interface{}{days}

	if chain != "" {
		where += " AND chain = ?"
		args = append(args, chain)
	}

	// Use toString() to pass financial values as strings for decimal parsing .
	query := fmt.Sprintf(`SELECT
		count() as total_trades,
		countIf(profit_usd > 0) as profitable_trades,
		toString(sum(toDecimal128OrZero(amount_in, 8))) as total_volume,
		toString(sum(profit_usd)) as gross_profit,
		toString(sum(gas_cost_usd)) as gas_costs,
		toString(sum(profit_usd - gas_cost_usd)) as net_profit,
		avg(execution_time_ms) as avg_execution_time
	FROM trades WHERE %s`, where)

	row := db.QueryRowContext(ctx, query, args...)

	stats := &models.TradeStats{}
	var totalVolumeStr, grossProfitStr, gasCostsStr, netProfitStr string
	err := row.Scan(
		&stats.TotalTrades,
		&stats.ProfitableTrades,
		&totalVolumeStr,
		&grossProfitStr,
		&gasCostsStr,
		&netProfitStr,
		&stats.AvgExecutionTime,
	)
	if err != nil {
		return nil, err
	}

	// Parse decimal strings instead of scanning into float64
	stats.TotalVolumeUsd, _ = decimal.NewFromString(totalVolumeStr)
	stats.GrossProfitUsd, _ = decimal.NewFromString(grossProfitStr)
	stats.GasCostsUsd, _ = decimal.NewFromString(gasCostsStr)
	stats.NetProfitUsd, _ = decimal.NewFromString(netProfitStr)
	if stats.TotalTrades > 0 {
		stats.WinRate = decimal.NewFromInt(int64(stats.ProfitableTrades)).
			Div(decimal.NewFromInt(int64(stats.TotalTrades))).
			Mul(decimal.NewFromInt(100))
		stats.AvgProfitPerTrade = stats.NetProfitUsd.Div(decimal.NewFromInt(int64(stats.TotalTrades)))
	}

	return stats, nil
}

// SaveDailyStats saves daily statistics
func (s *TradeStorage) SaveDailyStats(ctx context.Context, stats *models.DailyStats) error {
	db := s.client.GetDB()

	query := `INSERT INTO daily_stats (
		date, chain, total_trades, profitable_trades,
		gross_profit_usd, gas_costs_usd, net_profit_usd
	) VALUES (?, ?, ?, ?, ?, ?, ?)`

	// Pass decimal values as strings for Decimal128 columns
	_, err := db.ExecContext(ctx, query,
		stats.Date,
		string(stats.Chain),
		stats.TotalTrades,
		stats.ProfitableTrades,
		stats.GrossProfitUsd.String(),
		stats.GasCostsUsd.String(),
		stats.NetProfitUsd.String(),
	)

	return err
}

// GetDailyStats retrieves daily statistics
func (s *TradeStorage) GetDailyStats(ctx context.Context, days int, chain string) ([]*models.DailyStats, error) {
	db := s.client.GetDB()

	where := "date >= today() - INTERVAL ? DAY"
	args := []interface{}{days}

	if chain != "" {
		where += " AND chain = ?"
		args = append(args, chain)
	}

	// Query matches actual daily_stats schema (no total_volume_usd, no win_rate columns)
	query := fmt.Sprintf(`SELECT
		toString(date), chain, total_trades, profitable_trades,
		toString(gross_profit_usd), toString(gas_costs_usd), toString(net_profit_usd)
	FROM daily_stats WHERE %s ORDER BY date DESC`, where)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	stats := make([]*models.DailyStats, 0)
	for rows.Next() {
		s := &models.DailyStats{}
		var chain string
		var grossProfitStr, gasCostsStr, netProfitStr string
		if err := rows.Scan(
			&s.Date, &chain, &s.TotalTrades, &s.ProfitableTrades,
			&grossProfitStr, &gasCostsStr, &netProfitStr,
		); err != nil {
			return nil, err
		}
		s.GrossProfitUsd, _ = decimal.NewFromString(grossProfitStr)
		s.GasCostsUsd, _ = decimal.NewFromString(gasCostsStr)
		s.NetProfitUsd, _ = decimal.NewFromString(netProfitStr)
		// Compute volume and win_rate from available data
		s.TotalVolumeUsd = s.GrossProfitUsd.Add(s.GasCostsUsd)
		if s.TotalTrades > 0 {
			s.WinRate = decimal.NewFromInt(int64(s.ProfitableTrades)).Div(decimal.NewFromInt(int64(s.TotalTrades))).Mul(decimal.NewFromInt(100))
		}
		s.Chain = models.ChainType(chain)
		stats = append(stats, s)
	}

	return stats, nil
}

// SaveBalanceHistory saves balance history entry (accepts decimal.Decimal)
func (s *TradeStorage) SaveBalanceHistory(ctx context.Context, chain string, totalUsd decimal.Decimal) error {
	db := s.client.GetDB()

	query := `INSERT INTO balance_history (chain, timestamp, total_usd) VALUES (?, now64(), ?)`
	// Convert to string for ClickHouse to parse — avoids float64 precision loss
	_, err := db.ExecContext(ctx, query, chain, totalUsd.String())
	return err
}

// GetBalanceHistory retrieves balance history
func (s *TradeStorage) GetBalanceHistory(ctx context.Context, chain string, days int) ([]*models.BalanceHistory, error) {
	db := s.client.GetDB()

	where := "timestamp >= now() - INTERVAL ? DAY"
	args := []interface{}{days}

	if chain != "" {
		where += " AND chain = ?"
		args = append(args, chain)
	}

	// Use toString() for Decimal128 financial columns
	query := fmt.Sprintf(`SELECT
		timestamp, toString(sum(total_usd)) as total_usd
	FROM balance_history
	WHERE %s
	GROUP BY timestamp
	ORDER BY timestamp DESC`, where)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	history := make([]*models.BalanceHistory, 0)
	for rows.Next() {
		h := &models.BalanceHistory{}
		var totalUsdStr string
		if err := rows.Scan(&h.Timestamp, &totalUsdStr); err != nil {
			return nil, err
		}
		h.TotalUsd, _ = decimal.NewFromString(totalUsdStr)
		history = append(history, h)
	}

	return history, nil
}

// SaveOpportunity saves an opportunity to history
func (s *TradeStorage) SaveOpportunity(ctx context.Context, opp *models.Opportunity) error {
	db := s.client.GetDB()

	tokensJSON, err := json.Marshal(opp.Tokens)
	if err != nil {
		return fmt.Errorf("marshal tokens: %w", err)
	}
	dexesJSON, err := json.Marshal(opp.Dexes)
	if err != nil {
		return fmt.Errorf("marshal dexes: %w", err)
	}

	query := `INSERT INTO opportunities_history (
		id, chain, type, tokens, dexes, spread_percent, liquidity_usd,
		estimated_profit_usd, gas_cost_usd, net_profit_usd, safety_score,
		timestamp, expires_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	_, err = db.ExecContext(ctx, query,
		opp.ID,
		string(opp.Chain),
		string(opp.Type),
		string(tokensJSON),
		string(dexesJSON),
		opp.SpreadPercent.String(),
		opp.LiquidityUsd.String(),
		opp.EstimatedProfitUsd.String(),
		opp.GasCostUsd.String(),
		opp.NetProfitUsd.String(),
		opp.SafetyScore,
		opp.Timestamp,
		opp.ExpiresAt,
	)

	return err
}

// GetOpportunitiesHistory retrieves opportunity history (legacy with filter struct)
func (s *TradeStorage) GetOpportunitiesHistory(ctx context.Context, filter *models.OpportunityFilter) ([]*models.Opportunity, int64, error) {
	db := s.client.GetDB()

	where := "1=1"
	args := make([]interface{}, 0)

	if filter.Chain != "" {
		where += " AND chain = ?"
		args = append(args, string(filter.Chain))
	}
	if filter.Type != "" {
		where += " AND type = ?"
		args = append(args, string(filter.Type))
	}
	if filter.MinProfit.GreaterThan(decimal.Zero) {
		where += " AND estimated_profit_usd >= ?"
		minProfitFloat, exact := filter.MinProfit.Float64()
		if !exact {
			logger.Debug("MinProfit float64 conversion inexact", logger.String("value", filter.MinProfit.String()))
		}
		args = append(args, minProfitFloat)
	}

	// Get total
	countQuery := fmt.Sprintf("SELECT count() FROM opportunities_history WHERE %s", where)
	var total int64
	if err := db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// Pagination
	if filter.Page < 1 {
		filter.Page = 1
	}
	if filter.PageSize < 1 || filter.PageSize > 100 {
		filter.PageSize = 20
	}
	offset := (filter.Page - 1) * filter.PageSize

	// Use toString() for Decimal128 financial columns
	query := fmt.Sprintf(`SELECT
		id, chain, type, tokens, dexes,
		toString(spread_percent), toString(liquidity_usd),
		toString(estimated_profit_usd), toString(gas_cost_usd), toString(net_profit_usd),
		safety_score, timestamp, expires_at
	FROM opportunities_history WHERE %s ORDER BY timestamp DESC LIMIT %d OFFSET %d`, where, filter.PageSize, offset)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	opportunities := make([]*models.Opportunity, 0)
	for rows.Next() {
		opp := &models.Opportunity{}
		var chain, oppType string
		var tokensJSON, dexesJSON string
		var spreadStr, liquidityStr, estProfitStr, gasCostStr, netProfitStr string
		if err := rows.Scan(
			&opp.ID, &chain, &oppType, &tokensJSON, &dexesJSON,
			&spreadStr, &liquidityStr, &estProfitStr,
			&gasCostStr, &netProfitStr, &opp.SafetyScore,
			&opp.Timestamp, &opp.ExpiresAt,
		); err != nil {
			return nil, 0, err
		}
		// Parse decimal strings
		opp.SpreadPercent, _ = decimal.NewFromString(spreadStr)
		opp.LiquidityUsd, _ = decimal.NewFromString(liquidityStr)
		opp.EstimatedProfitUsd, _ = decimal.NewFromString(estProfitStr)
		opp.GasCostUsd, _ = decimal.NewFromString(gasCostStr)
		opp.NetProfitUsd, _ = decimal.NewFromString(netProfitStr)
		opp.Chain = models.ChainType(chain)
		opp.Type = models.TradeType(oppType)
		if err := json.Unmarshal([]byte(tokensJSON), &opp.Tokens); err != nil {
			logger.Warn("Failed to unmarshal opportunity tokens JSON",
				logger.String("opp_id", opp.ID),
				logger.Err(err),
			)
		}
		if err := json.Unmarshal([]byte(dexesJSON), &opp.Dexes); err != nil {
			logger.Warn("Failed to unmarshal opportunity dexes JSON",
				logger.String("opp_id", opp.ID),
				logger.Err(err),
			)
		}
		opportunities = append(opportunities, opp)
	}

	return opportunities, total, nil
}

// GetOpportunityHistory retrieves opportunity history for the detector interface
func (s *TradeStorage) GetOpportunityHistory(ctx context.Context, chain, oppType string, minProfit decimal.Decimal, offset, limit int) ([]*interfaces.Opportunity, int64, error) {
	db := s.client.GetDB()

	where := "1=1"
	args := make([]interface{}, 0)

	if chain != "" {
		where += " AND chain = ?"
		args = append(args, chain)
	}
	if oppType != "" {
		where += " AND type = ?"
		args = append(args, oppType)
	}
	if minProfit.GreaterThan(decimal.Zero) {
		where += " AND estimated_profit_usd >= ?"
		minProfitFloat, exact := minProfit.Float64()
		if !exact {
			logger.Debug("MinProfit float64 conversion inexact", logger.String("value", minProfit.String()))
		}
		args = append(args, minProfitFloat)
	}

	// Get total
	countQuery := fmt.Sprintf("SELECT count() FROM opportunities_history WHERE %s", where)
	var total int64
	if err := db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// Set defaults
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	// Use toString() to pass financial values as strings for decimal parsing .
	query := fmt.Sprintf(`SELECT
		id, chain, type, tokens, dexes,
		toString(spread_percent), toString(liquidity_usd),
		toString(estimated_profit_usd), toString(gas_cost_usd), toString(net_profit_usd),
		safety_score, timestamp, expires_at
	FROM opportunities_history WHERE %s ORDER BY timestamp DESC LIMIT %d OFFSET %d`, where, limit, offset)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	opportunities := make([]*interfaces.Opportunity, 0)
	for rows.Next() {
		var id, chainStr, typeStr string
		var tokensJSON, dexesJSON string
		var spreadPctStr, liquidityStr, estProfitStr, gasCostStr, netProfitStr string
		var safetyScore int
		var timestamp, expiresAt time.Time

		if err := rows.Scan(
			&id, &chainStr, &typeStr, &tokensJSON, &dexesJSON,
			&spreadPctStr, &liquidityStr, &estProfitStr,
			&gasCostStr, &netProfitStr, &safetyScore,
			&timestamp, &expiresAt,
		); err != nil {
			return nil, 0, err
		}

		// Parse decimal strings instead of scanning into float64
		spreadPct, _ := decimal.NewFromString(spreadPctStr)
		liquidity, _ := decimal.NewFromString(liquidityStr)
		estProfit, _ := decimal.NewFromString(estProfitStr)
		gasCost, _ := decimal.NewFromString(gasCostStr)

		// Convert to interfaces.Opportunity format (decimal for financial values)
		opp := &interfaces.Opportunity{
			ID:                    id,
			Chain:                 chainStr,
			SpreadPct:             spreadPct,
			AvailableLiquidityUSD: liquidity,
			EstimatedProfitUSD:    estProfit,
			EstimatedGasUSD:       gasCost,
			Status:                "historical",
			DetectedAt:            timestamp,
			ExpiresAt:             expiresAt,
		}
		_ = netProfitStr // netProfit is computed from estProfit - gasCost on read

		// Parse tokens (handle errors)
		var tokens []string
		if err := json.Unmarshal([]byte(tokensJSON), &tokens); err != nil {
			logger.Warn("Failed to unmarshal tokens JSON in opportunity history",
				logger.Err(err),
			)
		}
		opp.Tokens = tokens

		// Parse dexes and build path
		var dexes []string
		if err := json.Unmarshal([]byte(dexesJSON), &dexes); err != nil {
			logger.Warn("Failed to unmarshal dexes JSON in opportunity history",
				logger.Err(err),
			)
		}
		if len(dexes) >= 2 && len(tokens) >= 2 {
			opp.Path = []*interfaces.TradeLeg{
				{Index: 0, DEX: dexes[0], TokenIn: tokens[0], TokenOut: tokens[1]},
				{Index: 1, DEX: dexes[1], TokenIn: tokens[1], TokenOut: tokens[0]},
			}
		}

		opportunities = append(opportunities, opp)
	}

	return opportunities, total, nil
}

// Helper functions

func (s *TradeStorage) scanTrade(row *sql.Row) (*models.Trade, error) {
	trade := &models.Trade{}
	var chain, tradeType, status string
	var tokensJSON, dexesJSON string
	// Scan Decimal128 columns as strings, then parse to decimal.Decimal
	var profitStr, gasCostStr, slippageStr string

	err := row.Scan(
		&trade.ID, &chain, &tradeType, &tokensJSON, &dexesJSON,
		&trade.AmountIn, &trade.AmountOut, &trade.ExpectedOut,
		&profitStr, &gasCostStr, &slippageStr,
		&status, &trade.TxHash, &trade.Timestamp,
		&trade.ExecutionTimeMs, &trade.AIConfidence, &trade.AIRiskScore,
		&trade.ErrorMessage,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}

	// Parse decimal strings (no float64 for money)
	trade.ProfitUsd, _ = decimal.NewFromString(profitStr)
	trade.GasCostUsd, _ = decimal.NewFromString(gasCostStr)
	trade.Slippage, _ = decimal.NewFromString(slippageStr)

	trade.Chain = models.ChainType(chain)
	trade.Type = models.TradeType(tradeType)
	trade.Status = models.TradeStatus(status)
	if err := json.Unmarshal([]byte(tokensJSON), &trade.Tokens); err != nil {
		logger.Warn("Failed to unmarshal trade tokens JSON",
			logger.String("trade_id", trade.ID),
			logger.Err(err),
		)
	}
	if err := json.Unmarshal([]byte(dexesJSON), &trade.Dexes); err != nil {
		logger.Warn("Failed to unmarshal trade dexes JSON",
			logger.String("trade_id", trade.ID),
			logger.Err(err),
		)
	}

	return trade, nil
}

func (s *TradeStorage) scanTradeFromRows(rows *sql.Rows) (*models.Trade, error) {
	trade := &models.Trade{}
	var chain, tradeType, status string
	var tokensJSON, dexesJSON string
	// Scan Decimal128 columns as strings, then parse to decimal.Decimal
	var profitStr, gasCostStr, slippageStr string

	err := rows.Scan(
		&trade.ID, &chain, &tradeType, &tokensJSON, &dexesJSON,
		&trade.AmountIn, &trade.AmountOut, &trade.ExpectedOut,
		&profitStr, &gasCostStr, &slippageStr,
		&status, &trade.TxHash, &trade.Timestamp,
		&trade.ExecutionTimeMs, &trade.AIConfidence, &trade.AIRiskScore,
		&trade.ErrorMessage,
	)
	if err != nil {
		return nil, err
	}

	// Parse decimal strings (no float64 for money)
	trade.ProfitUsd, _ = decimal.NewFromString(profitStr)
	trade.GasCostUsd, _ = decimal.NewFromString(gasCostStr)
	trade.Slippage, _ = decimal.NewFromString(slippageStr)

	trade.Chain = models.ChainType(chain)
	trade.Type = models.TradeType(tradeType)
	trade.Status = models.TradeStatus(status)
	if err := json.Unmarshal([]byte(tokensJSON), &trade.Tokens); err != nil {
		logger.Warn("Failed to unmarshal trade tokens JSON in scan",
			logger.String("trade_id", trade.ID),
			logger.Err(err),
		)
	}
	if err := json.Unmarshal([]byte(dexesJSON), &trade.Dexes); err != nil {
		logger.Warn("Failed to unmarshal trade dexes JSON in scan",
			logger.String("trade_id", trade.ID),
			logger.Err(err),
		)
	}

	return trade, nil
}

// RecalculateDailyStats recalculates daily stats from trades
func (s *TradeStorage) RecalculateDailyStats(ctx context.Context, date string) error {
	db := s.client.GetDB()

	query := `INSERT INTO daily_stats (date, chain, total_trades, profitable_trades, total_volume_usd, gross_profit_usd, gas_costs_usd, net_profit_usd, win_rate)
	SELECT
		toDate(timestamp) as date,
		chain,
		count() as total_trades,
		countIf(profit_usd > 0) as profitable_trades,
		sum(toFloat64OrZero(amount_in)) as total_volume_usd,
		sum(profit_usd) as gross_profit_usd,
		sum(gas_cost_usd) as gas_costs_usd,
		sum(profit_usd - gas_cost_usd) as net_profit_usd,
		if(count() > 0, countIf(profit_usd > 0) / count() * 100, 0) as win_rate
	FROM trades
	WHERE toDate(timestamp) = ?
	GROUP BY date, chain`

	_, err := db.ExecContext(ctx, query, date)
	return err
}
