-- Migration: Initial Schema
-- Version: 001
-- Description: Create base tables for NeuroArb trading bot

-- Create database if not exists
CREATE DATABASE IF NOT EXISTS neuroarb;

-- Opportunities table - stores detected arbitrage opportunities
CREATE TABLE IF NOT EXISTS neuroarb.opportunities (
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
TTL timestamp + INTERVAL 90 DAY;

-- Executions table - stores trade execution results
CREATE TABLE IF NOT EXISTS neuroarb.executions (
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
TTL timestamp + INTERVAL 365 DAY;

-- Daily statistics materialized view
CREATE TABLE IF NOT EXISTS neuroarb.daily_stats (
    date Date,
    chain LowCardinality(String),
    total_opportunities UInt64,
    executed UInt64,
    successful UInt64,
    total_profit Float64,
    avg_slippage Float64,
    avg_execution_time Float64
) ENGINE = SummingMergeTree()
PARTITION BY toYYYYMM(date)
ORDER BY (date, chain);
