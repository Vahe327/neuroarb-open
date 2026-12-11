package limits

import "github.com/spf13/viper"

// Defaults returns Limits with all default values (used when limits.yaml not found).
func Defaults() *Limits {
	v := viper.New()
	applyDefaults(v)
	l := &Limits{}
	l.load(v)
	return l
}

// applyDefaults sets all viper keys to their default values.
func applyDefaults(v *viper.Viper) {
	// Provider
	v.SetDefault("provider.quicknode.rps", 25)
	v.SetDefault("provider.quicknode.burst", 50)
	v.SetDefault("provider.getblock.rps", 10)
	v.SetDefault("provider.getblock.burst", 20)
	v.SetDefault("provider.chainstack.rps", 10)
	v.SetDefault("provider.chainstack.burst", 20)
	v.SetDefault("provider.public.rps", 5)
	v.SetDefault("provider.public.burst", 10)
	v.SetDefault("provider.max_consecutive_errors", 5)
	v.SetDefault("provider.health_recovery_interval", "30s")

	// RPC Pool
	v.SetDefault("rpc_pool.health_check_interval", "15s")
	v.SetDefault("rpc_pool.connection_timeout", "10s")
	v.SetDefault("rpc_pool.health_check_timeout", "5s")

	// Scanner EVM
	v.SetDefault("scanner.evm.batch_size", 200)
	v.SetDefault("scanner.evm.worker_count", 20)
	v.SetDefault("scanner.evm.batch_delay_ms", 10)
	v.SetDefault("scanner.evm.multicall_batch_size", 200)
	v.SetDefault("scanner.evm.local_node_unlimited", true)
	v.SetDefault("scanner.evm.rpc_call_timeout", "10s")
	v.SetDefault("scanner.evm.block_skip.arbitrum", 10)
	v.SetDefault("scanner.evm.block_skip.polygon", 3)
	v.SetDefault("scanner.evm.block_skip.optimism", 3)
	v.SetDefault("scanner.evm.block_skip.base", 3)
	v.SetDefault("scanner.evm.block_skip.bsc", 5)
	v.SetDefault("scanner.evm.block_skip.scroll", 2)
	v.SetDefault("scanner.evm.block_skip.linea", 2)
	v.SetDefault("scanner.evm.block_skip.mantle", 2)
	v.SetDefault("scanner.evm.block_skip.blast", 2)
	v.SetDefault("scanner.evm.block_skip.avalanche", 1)
	v.SetDefault("scanner.evm.block_skip.default", 2)

	// Scanner Polling
	v.SetDefault("scanner.polling.interval", "5s")
	v.SetDefault("scanner.polling.ws_retry_after", "60s")
	v.SetDefault("scanner.polling.batch_size", 500)

	// Scanner Discovery
	v.SetDefault("scanner.discovery.max_pools", 50000)
	v.SetDefault("scanner.discovery.max_targets", 100000)
	v.SetDefault("scanner.discovery.max_pairs_per_dex", 500)
	v.SetDefault("scanner.discovery.min_liquidity_usd", 1000.0)
	v.SetDefault("scanner.discovery.semaphore", 10)
	v.SetDefault("scanner.discovery.max_decimals_cache", 10000)
	v.SetDefault("scanner.discovery.interval", "5m")
	v.SetDefault("scanner.discovery.rate_delay_ms", 200)
	v.SetDefault("scanner.discovery.event_range_size", 5000)
	v.SetDefault("scanner.discovery.event_range_min", 500)
	v.SetDefault("scanner.discovery.event_max_retries", 20)
	v.SetDefault("scanner.discovery.skip_v3_pools", false)

	// Scanner Avalanche
	v.SetDefault("scanner.avalanche.v2_max_pairs", 50000)
	v.SetDefault("scanner.avalanche.lb_max_pairs", 10000)
	v.SetDefault("scanner.avalanche.registration_interval_ms", 5000)

	// Scanner Channels
	v.SetDefault("scanner.channels.price_updates", 2000)
	v.SetDefault("scanner.channels.reserves_updates", 2000)
	v.SetDefault("scanner.channels.gas_updates", 500)
	v.SetDefault("scanner.channels.swap_events", 2000)
	v.SetDefault("scanner.channels.status_broadcast", 50)

	// Scanner Solana/TON
	v.SetDefault("scanner.solana.max_pools_per_dex", 300)
	v.SetDefault("scanner.solana.min_liquidity_lamports", 5000000000)
	v.SetDefault("scanner.ton.max_pools_per_dex", 100000)
	v.SetDefault("scanner.ton.quote_refresh_interval", "5s")

	// Scanner Timeouts
	v.SetDefault("scanner.timeouts.token_decimals", "5s")
	v.SetDefault("scanner.timeouts.pool_discovery", "30s")
	v.SetDefault("scanner.timeouts.pool_lookup", "3s")
	v.SetDefault("scanner.timeouts.price_quote", "30s")
	v.SetDefault("scanner.timeouts.token_lookup", "10s")
	v.SetDefault("scanner.timeouts.stream_event", "5s")
	v.SetDefault("scanner.timeouts.ton_reserve_fetch", "10s")
	v.SetDefault("scanner.timeouts.ton_token_fetch", "5s")
	v.SetDefault("scanner.timeouts.common_pair_lookup", "5s")
	v.SetDefault("scanner.timeouts.fast_quote", "3s")
	v.SetDefault("scanner.timeouts.generic_http", "60s")
	v.SetDefault("scanner.timeouts.stonfi_pools_api", "240s")
	v.SetDefault("scanner.timeouts.ton_dex_pools_api", "180s")
	v.SetDefault("scanner.timeouts.solana_pools_api", "60s")
	v.SetDefault("scanner.timeouts.token_metadata_api", "60s")
	v.SetDefault("scanner.timeouts.tx_history_api", "120s")

	// Brain Core
	v.SetDefault("brain.core.learning_rate", 0.05)
	v.SetDefault("brain.core.decay_rate", 0.01)
	v.SetDefault("brain.core.life_force_decay", 0.005)
	v.SetDefault("brain.core.birth_threshold", 0.3)
	v.SetDefault("brain.core.death_threshold", 0.1)
	v.SetDefault("brain.core.max_nodes", 100000)
	v.SetDefault("brain.core.max_connections", 500000)
	v.SetDefault("brain.core.min_profit_usd", 0.01)
	v.SetDefault("brain.core.max_slippage_pct", 3.0)

	// Brain Plasticity
	v.SetDefault("brain.plasticity.success_multiplier", 1.5)
	v.SetDefault("brain.plasticity.failure_multiplier", 2.0)
	v.SetDefault("brain.plasticity.anti_hebbian_strength", 0.5)
	v.SetDefault("brain.plasticity.simulation_discount", 0.5)
	v.SetDefault("brain.plasticity.loop_interval", "5m")

	// Brain Neurogenesis
	v.SetDefault("brain.neurogenesis.min_activity", 0.3)
	v.SetDefault("brain.neurogenesis.min_profit", 1.0)
	v.SetDefault("brain.neurogenesis.min_success_rate", 0.5)
	v.SetDefault("brain.neurogenesis.max_nodes_per_hour", 100)
	v.SetDefault("brain.neurogenesis.max_nodes_per_chain", 30000)
	v.SetDefault("brain.neurogenesis.max_nodes_per_dex", 15000)
	v.SetDefault("brain.neurogenesis.initial_connection_weight", 0.5)
	v.SetDefault("brain.neurogenesis.auto_connect_threshold", 0.7)
	v.SetDefault("brain.neurogenesis.proof_period_hours", 24)
	v.SetDefault("brain.neurogenesis.max_connections_per_pool", 20)
	v.SetDefault("brain.neurogenesis.loop_interval", "5m")

	// Brain Apoptosis
	v.SetDefault("brain.apoptosis.min_life_force", 0.1)
	v.SetDefault("brain.apoptosis.min_confidence", 0.2)
	v.SetDefault("brain.apoptosis.min_connections", 1)
	v.SetDefault("brain.apoptosis.life_force_grace_period", "1h")
	v.SetDefault("brain.apoptosis.inactivity_period", "24h")
	v.SetDefault("brain.apoptosis.min_node_age", "1h")
	v.SetDefault("brain.apoptosis.min_trades_before_death", 5)
	v.SetDefault("brain.apoptosis.max_deaths_per_cycle", 100)
	v.SetDefault("brain.apoptosis.cleanup_interval", "5m")
	v.SetDefault("brain.apoptosis.weak_connection_threshold", 0.1)

	// Brain Topology
	v.SetDefault("brain.topology.max_path_length", 4)
	v.SetDefault("brain.topology.path_cache_ttl", "30s")
	v.SetDefault("brain.topology.max_paths_per_query", 100)
	v.SetDefault("brain.topology.rebuild_interval", "1m")

	// Brain Decision
	v.SetDefault("brain.decision.min_brain_score", 0.3)
	v.SetDefault("brain.decision.min_confidence", 0.5)
	v.SetDefault("brain.decision.max_risk_score", 0.7)
	v.SetDefault("brain.decision.min_profit_usd", 0.01)
	v.SetDefault("brain.decision.max_daily_trades", 100)
	v.SetDefault("brain.decision.max_daily_loss_usd", 999999999.0)
	v.SetDefault("brain.decision.max_decision_time", "500ms")
	v.SetDefault("brain.decision.opportunity_ttl", "10s")

	// Brain Prediction
	v.SetDefault("brain.prediction.price_history_window", "1h")
	v.SetDefault("brain.prediction.spread_history_window", "30m")
	v.SetDefault("brain.prediction.min_data_points", 10)
	v.SetDefault("brain.prediction.confidence_threshold", 0.3)
	v.SetDefault("brain.prediction.cache_ttl", "30s")
	v.SetDefault("brain.prediction.pattern_min_occurrences", 5)
	v.SetDefault("brain.prediction.pattern_decay_rate", 0.1)
	v.SetDefault("brain.prediction.weights.brain", 0.25)
	v.SetDefault("brain.prediction.weights.history", 0.20)
	v.SetDefault("brain.prediction.weights.spread", 0.15)
	v.SetDefault("brain.prediction.weights.liquidity", 0.15)
	v.SetDefault("brain.prediction.weights.gas", 0.10)
	v.SetDefault("brain.prediction.weights.time", 0.05)
	v.SetDefault("brain.prediction.weights.complexity", 0.10)
	v.SetDefault("brain.prediction.safe_liquidity_multiplier", 10.0)
	v.SetDefault("brain.prediction.moderate_liquidity_multiplier", 5.0)
	v.SetDefault("brain.prediction.low_liquidity_multiplier", 2.0)
	v.SetDefault("brain.prediction.very_low_liquidity_multiplier", 1.0)
	v.SetDefault("brain.prediction.max_slippage_pct", 3.0)
	v.SetDefault("brain.prediction.confidence_adjust_threshold", 0.7)
	v.SetDefault("brain.prediction.max_safe_amount_multiplier", 2.0)
	v.SetDefault("brain.prediction.profitable_threshold", 0.7)
	v.SetDefault("brain.prediction.breakeven_threshold", 0.5)
	v.SetDefault("brain.prediction.uncertain_threshold", 0.3)
	v.SetDefault("brain.prediction.gas_price_history_size", 100)
	v.SetDefault("brain.prediction.execution_history_size", 100)
	v.SetDefault("brain.prediction.volume_history_size", 100)

	// Brain Hypotheses
	v.SetDefault("brain.hypotheses.max_active", 100)
	v.SetDefault("brain.hypotheses.ttl", "24h")
	v.SetDefault("brain.hypotheses.min_tests_to_confirm", 5)
	v.SetDefault("brain.hypotheses.generation_interval", "5m")
	v.SetDefault("brain.hypotheses.cleanup_interval", "1h")

	// Brain Sharding
	v.SetDefault("brain.sharding.cross_chain_timeout", "30m")
	v.SetDefault("brain.sharding.shard_sync_interval", "30s")
	v.SetDefault("brain.sharding.bridge_update_interval", "5m")
	v.SetDefault("brain.sharding.path_cache_ttl", "5m")

	// Brain Score Weights
	v.SetDefault("brain.score_weights.confidence", 0.4)
	v.SetDefault("brain.score_weights.life_force", 0.3)
	v.SetDefault("brain.score_weights.path_weight", 0.3)

	// Detector
	v.SetDefault("detector.opportunity_buffer", 1000)
	v.SetDefault("detector.min_detection_interval", "2s")
	v.SetDefault("detector.price_graph_cache_ttl", "1s")
	v.SetDefault("detector.base_tokens_cache_ttl", "30s")
	v.SetDefault("detector.batch_interval", "100ms")
	v.SetDefault("detector.opportunity_ttl", "10s")
	v.SetDefault("detector.main_loop_interval", "10s")
	v.SetDefault("detector.context_timeout", "5s")

	// Executor
	v.SetDefault("executor.tx_deadline", "5m")
	v.SetDefault("executor.execute_interval", "2s")
	v.SetDefault("executor.nonce_monitor_interval", "2s")
	v.SetDefault("executor.pending_monitor_interval", "10s")
	v.SetDefault("executor.pending_poll_interval", "500ms")
	v.SetDefault("executor.default_gas_limit", 300000)
	v.SetDefault("executor.max_gas_limit", 500000)
	v.SetDefault("executor.max_gas_price_gwei", 100)
	v.SetDefault("executor.tx_timeout", "30s")
	v.SetDefault("executor.confirmation_blocks", 2)
	v.SetDefault("executor.max_retries", 3)
	v.SetDefault("executor.retry_delay", "1s")
	v.SetDefault("executor.nonce_timeout", "60s")
	v.SetDefault("executor.min_execution_liquidity_usd", 50)

	// Risk
	v.SetDefault("risk.approval_threshold", 50)
	v.SetDefault("risk.min_profit_gas_ratio", 2.0)
	v.SetDefault("risk.levels.critical", 75)
	v.SetDefault("risk.levels.high", 50)
	v.SetDefault("risk.levels.medium", 25)
	v.SetDefault("risk.penalties.daily_trade_limit", 30)
	v.SetDefault("risk.penalties.hourly_trade_limit", 20)
	v.SetDefault("risk.penalties.daily_loss_limit", 50)
	v.SetDefault("risk.penalties.consecutive_losses", 40)
	v.SetDefault("risk.penalties.min_time_between", 10)
	v.SetDefault("risk.penalties.position_size", 15)
	v.SetDefault("risk.penalties.high_gas", 20)
	v.SetDefault("risk.penalties.low_liquidity", 25)
	v.SetDefault("risk.penalties.high_impact", 20)
	v.SetDefault("risk.penalties.honeypot", 100)
	v.SetDefault("risk.penalties.low_safety", 30)
	v.SetDefault("risk.penalties.high_buy_tax", 25)
	v.SetDefault("risk.penalties.high_sell_tax", 25)

	// Security
	v.SetDefault("security.http_timeout", "30s")
	v.SetDefault("security.cache_cleanup_interval", "5m")
	v.SetDefault("security.goplus_confidence", 90)
	v.SetDefault("security.honeypot_is_confidence", 85)
	v.SetDefault("security.base_safety_score", 100)
	v.SetDefault("security.penalties.honeypot", 100)
	v.SetDefault("security.penalties.cannot_buy", 50)
	v.SetDefault("security.penalties.cannot_sell", 100)
	v.SetDefault("security.penalties.high_buy_tax", 30)
	v.SetDefault("security.penalties.high_sell_tax", 30)
	v.SetDefault("security.penalties.not_verified", 20)
	v.SetDefault("security.penalties.uses_proxy", 15)
	v.SetDefault("security.penalties.mintable", 15)
	v.SetDefault("security.penalties.pausable", 15)
	v.SetDefault("security.penalties.has_blacklist", 10)
	v.SetDefault("security.penalties.ownership_active", 10)
	v.SetDefault("security.penalties.high_concentration", 15)
	v.SetDefault("security.penalties.creator_holdings", 10)
	v.SetDefault("security.penalties.low_holders", 10)
	v.SetDefault("security.penalties.high_slippage", 15)
	v.SetDefault("security.penalties.low_liquidity", 10)
	v.SetDefault("security.penalties.unusual_holders", 20)
	v.SetDefault("security.penalties.recent_contract", 25)
	v.SetDefault("security.penalties.suspicious_name", 10)
	v.SetDefault("security.penalties.missing_metadata", 15)
	v.SetDefault("security.penalties.small_decimals", 5)
	v.SetDefault("security.penalties.critical_issues", 30)
	v.SetDefault("security.onchain.low_score", 50)
	v.SetDefault("security.onchain.low_confidence", 30)
	v.SetDefault("security.onchain.moderate_score", 70)
	v.SetDefault("security.onchain.moderate_confidence", 50)
	v.SetDefault("security.onchain.non_standard_decimals_penalty", 20)
	v.SetDefault("security.onchain.invalid_decimals_penalty", 10)
	v.SetDefault("security.onchain.max_valid_decimals", 18)

	// State
	v.SetDefault("state.max_price_age", "10s")

	// Storage
	v.SetDefault("storage.redis.min_idle_conns", 2)
	v.SetDefault("storage.redis.dial_timeout", "5s")
	v.SetDefault("storage.redis.read_timeout", "3s")
	v.SetDefault("storage.redis.write_timeout", "3s")
	v.SetDefault("storage.redis.health_timeout", "10s")
	v.SetDefault("storage.redis.key_prefix", "neuroarb:")
	v.SetDefault("storage.redis.ttl", "10s")
	v.SetDefault("storage.redis.cleanup_interval", "10s")
	v.SetDefault("storage.clickhouse.max_execution_time", "60s")
	v.SetDefault("storage.clickhouse.dial_timeout", "10s")
	v.SetDefault("storage.clickhouse.max_open_conns", 10)
	v.SetDefault("storage.clickhouse.max_idle_conns", 5)
	v.SetDefault("storage.clickhouse.conn_max_lifetime", "1h")
	v.SetDefault("storage.clickhouse.health_timeout", "10s")
	v.SetDefault("storage.defaults.max_consecutive_losses", 3)
	v.SetDefault("storage.defaults.cooldown_after_loss", "300s")
	v.SetDefault("storage.defaults.min_safety_score", 70)

	// Trading Hours
	v.SetDefault("trading_hours.peak_start", 13)
	v.SetDefault("trading_hours.peak_end", 21)
	v.SetDefault("trading_hours.high_start", 8)
	v.SetDefault("trading_hours.high_end", 12)
	v.SetDefault("trading_hours.night_start", 22)
	v.SetDefault("trading_hours.night_end", 4)
}
