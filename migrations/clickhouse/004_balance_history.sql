-- Migration: Balance History Table
-- Version: 004
-- Description: Create table for tracking balance history

-- Balance history table for portfolio tracking
CREATE TABLE IF NOT EXISTS neuroarb.balance_history (
    timestamp DateTime64(3),
    chain LowCardinality(String),
    total_usd Float64,
    tokens_json String
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(timestamp)
ORDER BY (chain, timestamp)
TTL timestamp + INTERVAL 365 DAY;

-- Balance snapshots for daily portfolio value
CREATE TABLE IF NOT EXISTS neuroarb.balance_snapshots (
    date Date,
    chain LowCardinality(String),
    total_usd Float64,
    gas_balance Float64,
    gas_balance_usd Float64,
    token_count UInt32
) ENGINE = ReplacingMergeTree()
PARTITION BY toYYYYMM(date)
ORDER BY (date, chain);

-- Create index for faster lookups
ALTER TABLE neuroarb.balance_history
ADD INDEX IF NOT EXISTS idx_chain_timestamp (chain, timestamp) TYPE minmax GRANULARITY 1;
