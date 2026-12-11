package clickhouse

// Migration represents a database migration
type Migration struct {
	Version int
	Name    string
	SQL     string
}

// Migrations contains all database migrations
var Migrations = []Migration{
	{
		Version: 1,
		Name:    "create_opportunities",
		SQL: `
			CREATE TABLE IF NOT EXISTS opportunities (
				timestamp DateTime64(3),
				chain LowCardinality(String),
				type LowCardinality(String),
				tokens Array(String),
				dexes Array(String),
				spread_pct Float32,
				liquidity_usd Float32,
				estimated_profit_usd Float32,
				decision LowCardinality(String),
				decision_reason String,
				ai_confidence UInt8,
				ai_risk_score UInt8
			) ENGINE = MergeTree()
			PARTITION BY toYYYYMM(timestamp)
			ORDER BY (chain, timestamp)
			TTL timestamp + INTERVAL 90 DAY
		`,
	},
	{
		Version: 2,
		Name:    "create_executions",
		SQL: `
			CREATE TABLE IF NOT EXISTS executions (
				timestamp DateTime64(3),
				chain LowCardinality(String),
				tx_hash String,
				type LowCardinality(String),
				tokens Array(String),
				amount_in Float64,
				amount_out Float64,
				expected_out Float64,
				slippage_actual Float32,
				gas_cost_usd Float32,
				profit_usd Float32,
				status LowCardinality(String),
				error_message Nullable(String),
				execution_time_ms UInt32
			) ENGINE = MergeTree()
			PARTITION BY toYYYYMM(timestamp)
			ORDER BY (chain, timestamp)
			TTL timestamp + INTERVAL 365 DAY
		`,
	},
	{
		Version: 3,
		Name:    "create_balances_history",
		SQL: `
			CREATE TABLE IF NOT EXISTS balances_history (
				timestamp DateTime64(3),
				chain LowCardinality(String),
				token String,
				balance Float64,
				balance_usd Float64
			) ENGINE = MergeTree()
			PARTITION BY toYYYYMM(timestamp)
			ORDER BY (chain, token, timestamp)
			TTL timestamp + INTERVAL 365 DAY
		`,
	},
	{
		Version: 4,
		Name:    "create_daily_stats",
		SQL: `
			CREATE TABLE IF NOT EXISTS daily_stats (
				date Date,
				chain LowCardinality(String),
				total_opportunities UInt64,
				executed UInt64,
				successful UInt64,
				failed UInt64,
				total_volume_usd Float64,
				total_profit_usd Float64,
				total_gas_usd Float64,
				avg_spread_pct Float32,
				avg_slippage_pct Float32,
				avg_execution_time_ms Float32,
				win_rate Float32
			) ENGINE = ReplacingMergeTree()
			PARTITION BY toYYYYMM(date)
			ORDER BY (chain, date)
		`,
	},
	{
		Version: 5,
		Name:    "create_prices_history",
		SQL: `
			CREATE TABLE IF NOT EXISTS prices_history (
				timestamp DateTime64(3),
				chain LowCardinality(String),
				pair String,
				dex LowCardinality(String),
				price Float64,
				reserve0 Float64,
				reserve1 Float64
			) ENGINE = MergeTree()
			PARTITION BY toYYYYMM(timestamp)
			ORDER BY (chain, pair, dex, timestamp)
			TTL timestamp + INTERVAL 30 DAY
		`,
	},
	{
		Version: 6,
		Name:    "create_honeypot_checks",
		SQL: `
			CREATE TABLE IF NOT EXISTS honeypot_checks (
				timestamp DateTime64(3),
				chain LowCardinality(String),
				token String,
				is_honeypot UInt8,
				safety_score UInt8,
				reasons Array(String),
				buy_tax Float32,
				sell_tax Float32,
				creator String
			) ENGINE = ReplacingMergeTree()
			PARTITION BY toYYYYMM(timestamp)
			ORDER BY (chain, token)
		`,
	},
	{
		Version: 7,
		Name:    "create_ai_decisions",
		SQL: `
			CREATE TABLE IF NOT EXISTS ai_decisions (
				timestamp DateTime64(3),
				opportunity_id String,
				chain LowCardinality(String),
				action LowCardinality(String),
				confidence UInt8,
				risk_score UInt8,
				reasoning String,
				amount_suggested Float64,
				latency_ms UInt32,
				provider LowCardinality(String)
			) ENGINE = MergeTree()
			PARTITION BY toYYYYMM(timestamp)
			ORDER BY (chain, timestamp)
			TTL timestamp + INTERVAL 90 DAY
		`,
	},
	{
		Version: 8,
		Name:    "create_materialized_views",
		SQL: `
			CREATE MATERIALIZED VIEW IF NOT EXISTS mv_hourly_stats
			ENGINE = SummingMergeTree()
			PARTITION BY toYYYYMM(hour)
			ORDER BY (chain, hour)
			AS SELECT
				toStartOfHour(timestamp) AS hour,
				chain,
				count() AS executions,
				countIf(status = 'confirmed') AS successful,
				sum(profit_usd) AS total_profit,
				avg(slippage_actual) AS avg_slippage
			FROM executions
			GROUP BY hour, chain
		`,
	},
	{
		Version: 9,
		Name:    "add_daily_stats_columns",
		SQL: `
			ALTER TABLE daily_stats
			ADD COLUMN IF NOT EXISTS total_trades Int32 DEFAULT 0,
			ADD COLUMN IF NOT EXISTS profitable_trades Int32 DEFAULT 0,
			ADD COLUMN IF NOT EXISTS gross_profit_usd Float64 DEFAULT 0,
			ADD COLUMN IF NOT EXISTS gas_costs_usd Float64 DEFAULT 0,
			ADD COLUMN IF NOT EXISTS net_profit_usd Float64 DEFAULT 0
		`,
	},
	{
		Version: 10,
		Name:    "convert_financial_columns_to_decimal",
		SQL: `
			ALTER TABLE opportunities
			MODIFY COLUMN IF EXISTS spread_pct Decimal(18,8),
			MODIFY COLUMN IF EXISTS liquidity_usd Decimal(18,8),
			MODIFY COLUMN IF EXISTS estimated_profit_usd Decimal(18,8)
		`,
	},
	{
		Version: 11,
		Name:    "convert_executions_to_decimal",
		SQL: `
			ALTER TABLE executions
			MODIFY COLUMN IF EXISTS amount_in Decimal(38,18),
			MODIFY COLUMN IF EXISTS amount_out Decimal(38,18),
			MODIFY COLUMN IF EXISTS expected_out Decimal(38,18),
			MODIFY COLUMN IF EXISTS slippage_actual Decimal(18,8),
			MODIFY COLUMN IF EXISTS gas_cost_usd Decimal(18,8),
			MODIFY COLUMN IF EXISTS profit_usd Decimal(18,8)
		`,
	},
}
