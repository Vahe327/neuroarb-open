-- Migration: Trades History Table
-- Version: 002
-- Description: Create trades history table for the frontend API
-- Use Decimal128(8) instead of Float64 for financial columns
-- Decimal128 provides exact decimal arithmetic with 8 decimal places.

-- Trades table - stores complete trade records
CREATE TABLE IF NOT EXISTS neuroarb.trades (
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
    error_message Nullable(String),
    INDEX idx_id id TYPE bloom_filter GRANULARITY 1,
    INDEX idx_tx_hash tx_hash TYPE bloom_filter GRANULARITY 1
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(timestamp)
ORDER BY (chain, timestamp)
TTL timestamp + INTERVAL 365 DAY;

-- Opportunities history table
CREATE TABLE IF NOT EXISTS neuroarb.opportunities_history (
    id String,
    chain LowCardinality(String),
    type LowCardinality(String),
    tokens String,
    dexes String,
    spread_percent Decimal128(8),
    liquidity_usd Decimal128(8),
    estimated_profit_usd Decimal128(8),
    gas_cost_usd Decimal128(8),
    net_profit_usd Decimal128(8),
    safety_score Int32,
    timestamp DateTime64(3),
    expires_at DateTime64(3),
    INDEX idx_id id TYPE bloom_filter GRANULARITY 1
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(timestamp)
ORDER BY (chain, timestamp)
TTL timestamp + INTERVAL 90 DAY;
