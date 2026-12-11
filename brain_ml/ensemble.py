"""
NEUROARB Brain ML — Ensemble V2
10-step decision pipeline combining all ML models.

Pipeline:
1. Hard limits check (chain, position size)
2. Signal filter (is this a real signal?)
3. Pool health check
4. Bot competition detection
5. Slippage prediction
6. Gas optimization
7. Fee & profit calculation
8. Timing analysis (wait for better spread?)
9. Profit estimation (final ML prediction)
10. Sandbox simulation (dry-run the trade)

Each step is wrapped in try/except — if a model fails, use neutral default.
Thread-safe for concurrent gRPC calls.
"""

import logging
import threading
import time
from collections import Counter
from typing import Any, Dict, Optional

import numpy as np

logger = logging.getLogger("brain_ml")


class BrainEnsembleV2:
    """
    10-step decision pipeline combining all ML models for trade/skip/wait decisions.

    Models are injected via dict. Any model can be None — graceful degradation
    with neutral defaults (0.5 score).

    Thread-safe: uses a lock for stats, but model predictions are individually
    thread-safe via their own locks (see BaseModel).
    """

    def __init__(
        self,
        models: Dict[str, Any],
        sandbox=None,
        fee_optimizer=None,
        opinion_system=None,
    ):
        """
        Args:
            models: Dict of model name -> model instance. Expected keys:
                signal_filter, slippage_predictor, pool_health, timing_predictor,
                profit_estimator, gas_optimizer, route_encoder, bot_detector,
                chain_evaluator, phantom_detector, risk_assessor
            sandbox: Optional TradeSimulator instance for step 10.
            fee_optimizer: Optional fee optimizer for step 6.
            opinion_system: Optional opinion/voting system (future use).
        """
        self._models = models or {}
        self._sandbox = sandbox
        self._fee_optimizer = fee_optimizer
        self._opinion_system = opinion_system

        # Statistics (thread-safe)
        self._stats_lock = threading.Lock()
        self._total_decisions = 0
        self._trades = 0
        self._skips = 0
        self._waits = 0
        self._skip_reasons: Counter = Counter()
        self._created_at = time.time()
        self._last_decision_time = 0.0

    def _get_model(self, name: str):
        """Get a model by name, return None if not found."""
        return self._models.get(name)

    def _safe_predict(self, model_name: str, features: np.ndarray, default: float = 0.5) -> float:
        """
        Safely call model.predict() and return the first output value.
        Returns default if model is None, features are invalid, or prediction fails.
        """
        model = self._get_model(model_name)
        if model is None:
            return default

        try:
            raw = model.predict(features)
            if raw is None or len(raw) == 0:
                return default
            value = float(raw[0])
            # Clamp to reasonable range
            if np.isnan(value) or np.isinf(value):
                return default
            return value
        except Exception as e:
            logger.warning("ensemble: %s predict failed: %s", model_name, e)
            return default

    def _safe_predict_multi(self, model_name: str, features: np.ndarray, count: int, default: float = 0.5) -> list:
        """
        Safely call model.predict() and return multiple output values.
        Returns list of defaults if model is None or prediction fails.
        """
        model = self._get_model(model_name)
        if model is None:
            return [default] * count

        try:
            raw = model.predict(features)
            if raw is None or len(raw) < count:
                return [default] * count
            result = []
            for i in range(count):
                v = float(raw[i])
                if np.isnan(v) or np.isinf(v):
                    v = default
                result.append(v)
            return result
        except Exception as e:
            logger.warning("ensemble: %s predict_multi failed: %s", model_name, e)
            return [default] * count

    def _record_decision(self, action: str, reason: str) -> None:
        """Record decision statistics (thread-safe)."""
        with self._stats_lock:
            self._total_decisions += 1
            self._last_decision_time = time.time()
            if action == "TRADE":
                self._trades += 1
            elif action == "SKIP":
                self._skips += 1
                self._skip_reasons[reason] += 1
            elif action == "WAIT":
                self._waits += 1

    def _make_result(
        self,
        action: str,
        reason: str,
        pipeline_scores: dict,
        expected_profit_usd: float = 0.0,
        confidence: float = 0.0,
        predicted_slippage_bps: float = 0.0,
        wait_ms: int = 0,
        gas_multiplier: float = 1.0,
    ) -> dict:
        """Build the standard decision result dict."""
        self._record_decision(action, reason)
        return {
            "action": action,
            "expected_profit_usd": expected_profit_usd,
            "confidence": confidence,
            "predicted_slippage_bps": predicted_slippage_bps,
            "wait_ms": wait_ms,
            "reason": reason,
            "gas_multiplier": gas_multiplier,
            "pipeline_scores": pipeline_scores,
        }

    def decide(self, opportunity: dict, user_limits: dict) -> dict:
        """
        Main 10-step decision pipeline.

        Args:
            opportunity: dict with keys:
                key, chain, dex_from, dex_to, pool_from, pool_to,
                token_in, token_out, spread_bps, amount_usd,
                reserves_from_usd, reserves_to_usd, gas_price_gwei,
                timestamp, features (np.ndarray), pool_features (np.ndarray),
                temporal_sequence (np.ndarray, optional)

            user_limits: dict with keys:
                max_slippage_bps, min_profit_usd, max_gas_usd,
                max_position_usd, allowed_chains, allowed_dexes

        Returns:
            dict: {action, expected_profit_usd, confidence, predicted_slippage_bps,
                   wait_ms, reason, gas_multiplier, pipeline_scores}
        """
        pipeline_scores = {}

        # Extract common fields
        chain = opportunity.get("chain", "")
        amount_usd = opportunity.get("amount_usd", 0.0)
        spread_bps = opportunity.get("spread_bps", 0.0)
        gas_price_gwei = opportunity.get("gas_price_gwei", 0.0)
        features = opportunity.get("features")
        pool_features = opportunity.get("pool_features")
        temporal_sequence = opportunity.get("temporal_sequence")

        allowed_chains = user_limits.get("allowed_chains", [])
        allowed_dexes = user_limits.get("allowed_dexes", [])
        max_position_usd = user_limits.get("max_position_usd", float("inf"))
        max_slippage_bps = user_limits.get("max_slippage_bps", 300.0)
        min_profit_usd = user_limits.get("min_profit_usd", 5.0)
        max_gas_usd = user_limits.get("max_gas_usd", 50.0)

        # STEP 1: Hard Limits Check
        try:
            if allowed_chains and chain not in allowed_chains:
                pipeline_scores["step1_hard_limits"] = 0.0
                return self._make_result(
                    action="SKIP",
                    reason=f"chain {chain} not in allowed chains",
                    pipeline_scores=pipeline_scores,
                )

            dex_from = opportunity.get("dex_from", "")
            dex_to = opportunity.get("dex_to", "")
            if allowed_dexes:
                if dex_from and dex_from not in allowed_dexes:
                    pipeline_scores["step1_hard_limits"] = 0.0
                    return self._make_result(
                        action="SKIP",
                        reason=f"dex {dex_from} not in allowed dexes",
                        pipeline_scores=pipeline_scores,
                    )
                if dex_to and dex_to not in allowed_dexes:
                    pipeline_scores["step1_hard_limits"] = 0.0
                    return self._make_result(
                        action="SKIP",
                        reason=f"dex {dex_to} not in allowed dexes",
                        pipeline_scores=pipeline_scores,
                    )

            if amount_usd > max_position_usd:
                pipeline_scores["step1_hard_limits"] = 0.0
                return self._make_result(
                    action="SKIP",
                    reason=f"amount ${amount_usd:.2f} exceeds max position ${max_position_usd:.2f}",
                    pipeline_scores=pipeline_scores,
                )

            pipeline_scores["step1_hard_limits"] = 1.0
        except Exception as e:
            logger.warning("ensemble: step 1 (hard limits) failed: %s", e)
            pipeline_scores["step1_hard_limits"] = 0.5

        # STEP 2: Signal Filter
        try:
            if features is not None:
                signal_score = self._safe_predict("signal_filter", features, default=0.5)
            else:
                signal_score = 0.5  # no features = uncertain

            pipeline_scores["step2_signal_filter"] = signal_score

            if signal_score < 0.7:
                return self._make_result(
                    action="SKIP",
                    reason=f"phantom signal: {signal_score:.3f}",
                    pipeline_scores=pipeline_scores,
                )
        except Exception as e:
            logger.warning("ensemble: step 2 (signal filter) failed: %s", e)
            pipeline_scores["step2_signal_filter"] = 0.5

        # STEP 3: Pool Health Check
        try:
            if pool_features is not None:
                health_score = self._safe_predict("pool_health", pool_features, default=0.5)
            else:
                health_score = 0.5

            pipeline_scores["step3_pool_health"] = health_score

            if health_score < 0.5:
                return self._make_result(
                    action="SKIP",
                    reason=f"unhealthy pool: {health_score:.3f}",
                    pipeline_scores=pipeline_scores,
                )
        except Exception as e:
            logger.warning("ensemble: step 3 (pool health) failed: %s", e)
            pipeline_scores["step3_pool_health"] = 0.5

        # STEP 4: Bot Competition Detection
        try:
            if features is not None:
                bot_raw = self._safe_predict("bot_detector", features, default=0.0)
                # bot_raw represents estimated bot count / competition level
                bot_count = max(0.0, bot_raw)
                competition_factor = 1.0 / (1.0 + bot_count * 0.1)
            else:
                bot_count = 0.0
                competition_factor = 1.0

            pipeline_scores["step4_bot_detector"] = competition_factor
        except Exception as e:
            logger.warning("ensemble: step 4 (bot detector) failed: %s", e)
            competition_factor = 1.0
            pipeline_scores["step4_bot_detector"] = 1.0

        # STEP 5: Slippage Prediction
        try:
            if features is not None:
                predicted_slippage = self._safe_predict("slippage_predictor", features, default=50.0)
                predicted_slippage = max(0.0, predicted_slippage)
            else:
                # Conservative fallback based on spread
                predicted_slippage = spread_bps * 0.1 if spread_bps > 0 else 50.0

            pipeline_scores["step5_slippage"] = predicted_slippage

            if predicted_slippage > max_slippage_bps:
                return self._make_result(
                    action="SKIP",
                    reason=f"slippage too high: {predicted_slippage:.1f} bps > max {max_slippage_bps:.1f} bps",
                    pipeline_scores=pipeline_scores,
                    predicted_slippage_bps=predicted_slippage,
                )
        except Exception as e:
            logger.warning("ensemble: step 5 (slippage) failed: %s", e)
            predicted_slippage = 50.0
            pipeline_scores["step5_slippage"] = predicted_slippage

        # STEP 6: Gas Optimization
        try:
            gas_features = np.array([
                gas_price_gwei / 200.0,  # normalized gas price
                amount_usd / 10000.0,    # normalized amount
                spread_bps / 500.0,      # normalized spread
            ], dtype=np.float32)

            if self._fee_optimizer is not None:
                try:
                    fee_result = self._fee_optimizer.optimize(gas_features)
                    gas_multiplier = float(fee_result.get("multiplier", 1.0))
                except Exception as e:
                    logger.warning("ensemble: fee_optimizer failed: %s", e)
                    gas_multiplier = 1.0
            else:
                gas_raw = self._safe_predict("gas_optimizer", gas_features, default=1.0)
                gas_multiplier = max(0.5, min(2.0, gas_raw))  # clamp to reasonable range

            # Estimate gas cost in USD
            # Rough: gas_gwei * 150K gas units * $3000 ETH / 1e9, scaled by multiplier
            estimated_gas_usd = gas_price_gwei * 150_000 * 3000.0 / 1e9 * gas_multiplier

            pipeline_scores["step6_gas_optimizer"] = gas_multiplier
        except Exception as e:
            logger.warning("ensemble: step 6 (gas optimizer) failed: %s", e)
            gas_multiplier = 1.0
            estimated_gas_usd = gas_price_gwei * 150_000 * 3000.0 / 1e9
            pipeline_scores["step6_gas_optimizer"] = 1.0

        # STEP 7: Fee & Profit Calculation
        try:
            # Gross profit from spread
            gross_profit = amount_usd * spread_bps / 10000.0

            # DEX fees (typically 0.3% per swap, 2 swaps)
            dex_fees = amount_usd * 0.003 * 2.0

            # Slippage cost
            slippage_cost = amount_usd * predicted_slippage / 10000.0

            # Net profit after all costs
            net_profit_estimate = gross_profit - dex_fees - estimated_gas_usd - slippage_cost

            # Apply competition factor (more bots = lower expected profit)
            net_profit_estimate *= competition_factor

            pipeline_scores["step7_fee_profit"] = net_profit_estimate

            if net_profit_estimate <= 0:
                return self._make_result(
                    action="SKIP",
                    reason=f"gas eats profit: net=${net_profit_estimate:.4f} "
                           f"(gross=${gross_profit:.4f} - fees=${dex_fees:.4f} "
                           f"- gas=${estimated_gas_usd:.4f} - slip=${slippage_cost:.4f})",
                    pipeline_scores=pipeline_scores,
                    predicted_slippage_bps=predicted_slippage,
                    gas_multiplier=gas_multiplier,
                )

            if estimated_gas_usd > max_gas_usd:
                return self._make_result(
                    action="SKIP",
                    reason=f"gas too expensive: ${estimated_gas_usd:.2f} > max ${max_gas_usd:.2f}",
                    pipeline_scores=pipeline_scores,
                    predicted_slippage_bps=predicted_slippage,
                    gas_multiplier=gas_multiplier,
                )
        except Exception as e:
            logger.warning("ensemble: step 7 (fee profit calc) failed: %s", e)
            net_profit_estimate = 0.0
            pipeline_scores["step7_fee_profit"] = 0.0

        # STEP 8: Timing Analysis
        wait_ms = 0
        try:
            if temporal_sequence is not None:
                timing_outputs = self._safe_predict_multi(
                    "timing_predictor", temporal_sequence, count=2, default=0.5,
                )
                # timing_outputs: [direction_score, confidence]
                # direction_score > 0.5 means spread is expanding, < 0.5 means contracting
                direction_score = timing_outputs[0]
                timing_confidence = timing_outputs[1]

                pipeline_scores["step8_timing_direction"] = direction_score
                pipeline_scores["step8_timing_confidence"] = timing_confidence

                # If spread is expanding with high confidence, wait for better entry
                if direction_score > 0.5 and timing_confidence > 0.6:
                    # Wait proportional to confidence (max 2000ms)
                    wait_ms = int(min(timing_confidence * 2000, 2000))
                    return self._make_result(
                        action="WAIT",
                        reason=f"spread expanding (dir={direction_score:.2f}, conf={timing_confidence:.2f}), wait {wait_ms}ms",
                        pipeline_scores=pipeline_scores,
                        expected_profit_usd=net_profit_estimate,
                        confidence=timing_confidence,
                        predicted_slippage_bps=predicted_slippage,
                        wait_ms=wait_ms,
                        gas_multiplier=gas_multiplier,
                    )
            else:
                pipeline_scores["step8_timing_direction"] = 0.5
                pipeline_scores["step8_timing_confidence"] = 0.5
        except Exception as e:
            logger.warning("ensemble: step 8 (timing) failed: %s", e)
            pipeline_scores["step8_timing_direction"] = 0.5
            pipeline_scores["step8_timing_confidence"] = 0.5

        # STEP 9: Profit Estimation (ML prediction)
        try:
            if features is not None:
                # Combine features with pipeline context for richer prediction
                gas_norm = gas_price_gwei / 200.0
                slippage_norm = predicted_slippage / 500.0
                competition_norm = competition_factor
                combined = np.concatenate([
                    features,
                    np.array([gas_norm, slippage_norm, competition_norm], dtype=np.float32),
                ])
                ml_profit = self._safe_predict("profit_estimator", combined, default=net_profit_estimate)
            else:
                ml_profit = net_profit_estimate

            pipeline_scores["step9_profit_estimator"] = ml_profit

            if ml_profit < min_profit_usd:
                return self._make_result(
                    action="SKIP",
                    reason=f"profit too low: ${ml_profit:.4f} < min ${min_profit_usd:.2f}",
                    pipeline_scores=pipeline_scores,
                    expected_profit_usd=ml_profit,
                    predicted_slippage_bps=predicted_slippage,
                    gas_multiplier=gas_multiplier,
                )
        except Exception as e:
            logger.warning("ensemble: step 9 (profit estimator) failed: %s", e)
            ml_profit = net_profit_estimate
            pipeline_scores["step9_profit_estimator"] = ml_profit

        # STEP 10: Sandbox Simulation
        try:
            if self._sandbox is not None:
                sim_result = self._sandbox.simulate_arb_opportunity(opportunity)
                pipeline_scores["step10_sandbox_success"] = 1.0 if sim_result.get("success") else 0.0
                pipeline_scores["step10_sandbox_profit"] = sim_result.get("net_profit", 0.0)

                if not sim_result.get("success", False):
                    return self._make_result(
                        action="SKIP",
                        reason=f"simulation failed: {sim_result.get('reason', 'unknown')}",
                        pipeline_scores=pipeline_scores,
                        expected_profit_usd=ml_profit,
                        predicted_slippage_bps=predicted_slippage,
                        gas_multiplier=gas_multiplier,
                    )
            else:
                pipeline_scores["step10_sandbox_success"] = -1.0  # not available
                pipeline_scores["step10_sandbox_profit"] = -1.0
        except Exception as e:
            logger.warning("ensemble: step 10 (sandbox) failed: %s", e)
            pipeline_scores["step10_sandbox_success"] = -1.0
            pipeline_scores["step10_sandbox_profit"] = -1.0
            # Sandbox failure is not fatal — proceed with TRADE if everything else passed

        # ALL STEPS PASSED → TRADE
        # Calculate overall confidence from pipeline scores
        positive_scores = [
            pipeline_scores.get("step2_signal_filter", 0.5),
            pipeline_scores.get("step3_pool_health", 0.5),
            pipeline_scores.get("step4_bot_detector", 1.0),
        ]
        confidence = sum(positive_scores) / len(positive_scores)
        confidence = max(0.0, min(1.0, confidence))

        return self._make_result(
            action="TRADE",
            reason=f"all checks passed: profit=${ml_profit:.4f}, confidence={confidence:.3f}",
            pipeline_scores=pipeline_scores,
            expected_profit_usd=ml_profit,
            confidence=confidence,
            predicted_slippage_bps=predicted_slippage,
            gas_multiplier=gas_multiplier,
        )

    def get_stats(self) -> dict:
        """
        Get decision statistics.

        Returns:
            dict with total_decisions, trades, skips, waits, skip_reasons, etc.
        """
        with self._stats_lock:
            return {
                "total_decisions": self._total_decisions,
                "trades": self._trades,
                "skips": self._skips,
                "waits": self._waits,
                "trade_rate": self._trades / max(self._total_decisions, 1),
                "skip_rate": self._skips / max(self._total_decisions, 1),
                "wait_rate": self._waits / max(self._total_decisions, 1),
                "skip_reasons": dict(self._skip_reasons.most_common(20)),
                "uptime_sec": time.time() - self._created_at,
                "last_decision_time": self._last_decision_time,
                "models_available": [
                    name for name, model in self._models.items() if model is not None
                ],
                "models_missing": [
                    name for name in [
                        "signal_filter", "slippage_predictor", "pool_health",
                        "timing_predictor", "profit_estimator", "gas_optimizer",
                        "route_encoder", "bot_detector", "chain_evaluator",
                        "phantom_detector", "risk_assessor",
                    ] if name not in self._models or self._models[name] is None
                ],
                "sandbox_available": self._sandbox is not None,
                "fee_optimizer_available": self._fee_optimizer is not None,
                "opinion_system_available": self._opinion_system is not None,
            }
