-- Migration: Analytics Views and Tables
-- Version: 003
-- Description: Create analytics materialized views for dashboard

-- PnL history table for equity curve
CREATE TABLE IF NOT EXISTS neuroarb.pnl_history (
    timestamp DateTime64(3),
    equity Float64,
    daily_pnl Float64,
    cumulative_pnl Float64
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(timestamp)
ORDER BY timestamp
TTL timestamp + INTERVAL 730 DAY;

-- Token statistics table
CREATE TABLE IF NOT EXISTS neuroarb.token_stats (
    date Date,
    token String,
    symbol String,
    chain LowCardinality(String),
    trades UInt64,
    volume_usd Float64,
    profit_usd Float64,
    win_count UInt64,
    loss_count UInt64
) ENGINE = SummingMergeTree()
PARTITION BY toYYYYMM(date)
ORDER BY (date, chain, token);

-- Chain statistics table
CREATE TABLE IF NOT EXISTS neuroarb.chain_stats (
    date Date,
    chain LowCardinality(String),
    trades UInt64,
    volume_usd Float64,
    profit_usd Float64,
    win_count UInt64,
    loss_count UInt64,
    avg_execution_time Float64,
    total_gas_cost Float64
) ENGINE = SummingMergeTree()
PARTITION BY toYYYYMM(date)
ORDER BY (date, chain);

-- Hourly aggregation for recent activity
CREATE TABLE IF NOT EXISTS neuroarb.hourly_stats (
    hour DateTime,
    chain LowCardinality(String),
    trades UInt64,
    volume_usd Float64,
    profit_usd Float64,
    opportunities_detected UInt64,
    opportunities_executed UInt64
) ENGINE = SummingMergeTree()
PARTITION BY toDate(hour)
ORDER BY (hour, chain)
TTL hour + INTERVAL 30 DAY;

-- Materialized view for daily aggregation from trades
CREATE MATERIALIZED VIEW IF NOT EXISTS neuroarb.mv_daily_trades
TO neuroarb.daily_stats
AS SELECT
    toDate(timestamp) as date,
    chain,
    count() as total_opportunities,
    countIf(status = 'success') as successful,
    count() as executed,
    sum(profit_usd) as total_profit,
    avg(slippage) as avg_slippage,
    avg(execution_time_ms) as avg_execution_time
FROM neuroarb.trades
GROUP BY date, chain;
