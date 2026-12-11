package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/shopspring/decimal"

	"neuroarb/internal/config"
	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
)

// Client wraps ClickHouse connection
type Client struct {
	conn     driver.Conn
	db       *sql.DB
	database string
	ctx      context.Context
}

// NewClient creates a new ClickHouse client
func NewClient(cfg *config.ClickHouseConfig) (*Client, error) {
	password := ""
	if cfg.PasswordEnv != "" {
		password = config.GetEnvOrDefault(cfg.PasswordEnv, "")
	}

	lim := limits.Get().Storage.ClickHouse

	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{cfg.Host},
		Auth: clickhouse.Auth{
			Database: cfg.Database,
			Username: cfg.Username,
			Password: password,
		},
		Settings: clickhouse.Settings{
			"max_execution_time": int(lim.MaxExecutionTime.Seconds()),
		},
		DialTimeout:     lim.DialTimeout,
		MaxOpenConns:    lim.MaxOpenConns,
		MaxIdleConns:    lim.MaxIdleConns,
		ConnMaxLifetime: lim.ConnMaxLifetime,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open clickhouse: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), lim.HealthTimeout)
	defer cancel()

	if err := conn.Ping(ctx); err != nil {
		return nil, fmt.Errorf("failed to ping clickhouse: %w", err)
	}

	client := &Client{
		conn:     conn,
		database: cfg.Database,
		ctx:      context.Background(),
	}

	// Initialize sql.DB for compatibility with standard Go database/sql
	if err := client.InitDB(cfg); err != nil {
		logger.Warn("Failed to initialize sql.DB", logger.Err(err))
		// Continue anyway, native driver is still available
	}

	logger.Info("ClickHouse client initialized",
		logger.String("host", cfg.Host),
		logger.String("database", cfg.Database),
	)

	return client, nil
}

// GetConn returns the underlying connection
func (c *Client) GetConn() driver.Conn {
	return c.conn
}

// GetDB returns a database/sql compatible connection
func (c *Client) GetDB() *sql.DB {
	if c.db != nil {
		return c.db
	}
	return nil
}

// InitDB initializes the sql.DB connection
func (c *Client) InitDB(cfg *config.ClickHouseConfig) error {
	password := ""
	if cfg.PasswordEnv != "" {
		password = config.GetEnvOrDefault(cfg.PasswordEnv, "")
	}

	dsn := fmt.Sprintf("clickhouse://%s:%s@%s/%s",
		cfg.Username, password, cfg.Host, cfg.Database)

	db, err := sql.Open("clickhouse", dsn)
	if err != nil {
		return fmt.Errorf("failed to open sql.DB: %w", err)
	}

	chLim := limits.Get().Storage.ClickHouse
	db.SetMaxOpenConns(chLim.MaxOpenConns)
	db.SetMaxIdleConns(chLim.MaxIdleConns)
	db.SetConnMaxLifetime(chLim.ConnMaxLifetime)

	c.db = db
	return nil
}

// Exec executes a query without returning rows
func (c *Client) Exec(ctx context.Context, query string, args ...interface{}) error {
	return c.conn.Exec(ctx, query, args...)
}

// Query executes a query and returns rows
func (c *Client) Query(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
	return c.conn.Query(ctx, query, args...)
}

// QueryRow executes a query and returns a single row
func (c *Client) QueryRow(ctx context.Context, query string, args ...interface{}) driver.Row {
	return c.conn.QueryRow(ctx, query, args...)
}

// PrepareBatch prepares a batch for bulk insert
func (c *Client) PrepareBatch(ctx context.Context, query string) (driver.Batch, error) {
	return c.conn.PrepareBatch(ctx, query)
}

// Migrate runs all migrations
func (c *Client) Migrate(ctx context.Context) error {
	for _, migration := range Migrations {
		logger.Info("Running migration",
			logger.Int("version", migration.Version),
			logger.String("name", migration.Name),
		)

		if err := c.conn.Exec(ctx, migration.SQL); err != nil {
			return fmt.Errorf("migration %d (%s) failed: %w", migration.Version, migration.Name, err)
		}
	}

	logger.Info("All migrations completed",
		logger.Int("count", len(Migrations)),
	)

	return nil
}

// InsertOpportunity inserts an opportunity record
func (c *Client) InsertOpportunity(ctx context.Context, opp *OpportunityRecord) error {
	return c.conn.Exec(ctx, `
		INSERT INTO opportunities (
			timestamp, chain, type, tokens, dexes, spread_pct,
			liquidity_usd, estimated_profit_usd, decision,
			decision_reason, ai_confidence, ai_risk_score
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		opp.Timestamp, opp.Chain, opp.Type, opp.Tokens, opp.DEXes,
		opp.SpreadPct, opp.LiquidityUSD, opp.EstimatedProfitUSD,
		opp.Decision, opp.DecisionReason, opp.AIConfidence, opp.AIRiskScore,
	)
}

// InsertExecution inserts an execution record
func (c *Client) InsertExecution(ctx context.Context, exec *ExecutionRecord) error {
	return c.conn.Exec(ctx, `
		INSERT INTO executions (
			timestamp, chain, tx_hash, type, tokens, amount_in,
			amount_out, expected_out, slippage_actual, gas_cost_usd,
			profit_usd, status, error_message, execution_time_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		exec.Timestamp, exec.Chain, exec.TxHash, exec.Type, exec.Tokens,
		exec.AmountIn, exec.AmountOut, exec.ExpectedOut, exec.SlippageActual,
		exec.GasCostUSD, exec.ProfitUSD, exec.Status, exec.ErrorMessage,
		exec.ExecutionTimeMs,
	)
}

// GetDailyStats returns daily statistics
func (c *Client) GetDailyStats(ctx context.Context, date time.Time, chain string) (*DailyStats, error) {
	row := c.conn.QueryRow(ctx, `
		SELECT
			count() as total_opportunities,
			countIf(decision = 'EXECUTE') as executed,
			countIf(status = 'confirmed') as successful,
			sum(profit_usd) as total_profit,
			avg(slippage_actual) as avg_slippage,
			avg(execution_time_ms) as avg_execution_time
		FROM executions
		WHERE toDate(timestamp) = ? AND chain = ?
	`, date.Format("2006-01-02"), chain)

	var stats DailyStats
	var totalProfitF, avgSlippageF float64
	if err := row.Scan(
		&stats.TotalOpportunities,
		&stats.Executed,
		&stats.Successful,
		&totalProfitF,
		&avgSlippageF,
		&stats.AvgExecutionTime,
	); err != nil {
		return nil, err
	}
	stats.TotalProfit = decimal.NewFromFloat(totalProfitF)
	stats.AvgSlippage = decimal.NewFromFloat(avgSlippageF)

	stats.Date = date
	stats.Chain = chain

	return &stats, nil
}

// GetWinRate returns the win rate for a token
func (c *Client) GetWinRate(ctx context.Context, chain, token string, days int) (float64, error) {
	var winRate float64

	row := c.conn.QueryRow(ctx, `
		SELECT
			countIf(profit_usd > 0) / count() * 100
		FROM executions
		WHERE chain = ?
			AND has(tokens, ?)
			AND timestamp > now() - INTERVAL ? DAY
			AND status = 'confirmed'
	`, chain, token, days)

	if err := row.Scan(&winRate); err != nil {
		return 0, err
	}

	return winRate, nil
}

// GetRecentExecutions returns recent executions
func (c *Client) GetRecentExecutions(ctx context.Context, chain string, limit int) ([]*ExecutionRecord, error) {
	rows, err := c.conn.Query(ctx, `
		SELECT
			timestamp, chain, tx_hash, type, tokens, amount_in,
			amount_out, expected_out, slippage_actual, gas_cost_usd,
			profit_usd, status, error_message, execution_time_ms
		FROM executions
		WHERE chain = ?
		ORDER BY timestamp DESC
		LIMIT ?
	`, chain, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var executions []*ExecutionRecord
	for rows.Next() {
		var exec ExecutionRecord
		if err := rows.Scan(
			&exec.Timestamp, &exec.Chain, &exec.TxHash, &exec.Type,
			&exec.Tokens, &exec.AmountIn, &exec.AmountOut, &exec.ExpectedOut,
			&exec.SlippageActual, &exec.GasCostUSD, &exec.ProfitUSD,
			&exec.Status, &exec.ErrorMessage, &exec.ExecutionTimeMs,
		); err != nil {
			return nil, err
		}
		executions = append(executions, &exec)
	}

	return executions, nil
}

// Close closes both the native driver connection and the sql.DB connection
func (c *Client) Close() error {
	logger.Info("Closing ClickHouse connection")

	// Close sql.DB if it was initialized
	if c.db != nil {
		if err := c.db.Close(); err != nil {
			logger.Warn("Failed to close ClickHouse sql.DB",
				logger.Err(err),
			)
		}
		c.db = nil
	}

	return c.conn.Close()
}

// OpportunityRecord represents an opportunity record (string for financial values)
// ClickHouse columns are Float32/Float64 but we pass string values for precision.
// ClickHouse will parse the string to the column type server-side.
type OpportunityRecord struct {
	Timestamp          time.Time `json:"timestamp"`
	Chain              string    `json:"chain"`
	Type               string    `json:"type"`
	Tokens             []string  `json:"tokens"`
	DEXes              []string  `json:"dexes"`
	SpreadPct          string    `json:"spread_pct"`
	LiquidityUSD       string    `json:"liquidity_usd"`
	EstimatedProfitUSD string    `json:"estimated_profit_usd"`
	Decision           string    `json:"decision"`
	DecisionReason     string    `json:"decision_reason"`
	AIConfidence       uint8     `json:"ai_confidence"`
	AIRiskScore        uint8     `json:"ai_risk_score"`
}

// ExecutionRecord represents an execution record (string for financial values)
type ExecutionRecord struct {
	Timestamp       time.Time `json:"timestamp"`
	Chain           string    `json:"chain"`
	TxHash          string    `json:"tx_hash"`
	Type            string    `json:"type"`
	Tokens          []string  `json:"tokens"`
	AmountIn        string    `json:"amount_in"`
	AmountOut       string    `json:"amount_out"`
	ExpectedOut     string    `json:"expected_out"`
	SlippageActual  string    `json:"slippage_actual"`
	GasCostUSD      string    `json:"gas_cost_usd"`
	ProfitUSD       string    `json:"profit_usd"`
	Status          string    `json:"status"`
	ErrorMessage    *string   `json:"error_message"`
	ExecutionTimeMs uint32    `json:"execution_time_ms"`
}

// DailyStats represents daily statistics
type DailyStats struct {
	Date               time.Time       `json:"date"`
	Chain              string          `json:"chain"`
	TotalOpportunities uint64          `json:"total_opportunities"`
	Executed           uint64          `json:"executed"`
	Successful         uint64          `json:"successful"`
	TotalProfit        decimal.Decimal `json:"total_profit"`
	AvgSlippage        decimal.Decimal `json:"avg_slippage"`
	AvgExecutionTime   float64         `json:"avg_execution_time"`
}
