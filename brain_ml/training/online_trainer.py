"""
NEUROARB Brain ML V2 -- Online Trainer

After EACH of our own trades, immediately update all models with
a single gradient step.  This keeps the models current without the
cost of a full batch retrain.

Learning rate is 10x smaller than the batch trainer to avoid
overfitting to a single trade observation.

Thread-safe: a single threading.Lock guards the training path so
concurrent calls from the gRPC handler are serialized.
"""

import logging
import threading
import time
from collections import deque
from typing import Any, Dict, List, Optional

import numpy as np

from brain_ml.utils.replay_buffer import Experience, ReplayBuffer

logger = logging.getLogger("brain_ml")

# Online LR is 10x smaller than the batch default (0.001) to
# prevent catastrophic updates from a single sample.
_ONLINE_LR = 0.0001


class OnlineTrainer:
    """
    Immediate single-step trainer triggered after every own trade.

    Parameters
    ----------
    models : dict[str, BaseModel]
        Mapping of model_name -> model instance.  Each model must
        expose ``add_experience(features, target, weight, category)``
        and ``train_step(epochs, recency_bias) -> Optional[float]``.
    feature_store : object or None
        FeatureStore for pulling pre-computed features (may be None
        during early bootstrap).
    config : object or None
        BrainConfig — used for buffer sizes etc.  Falls back to
        reasonable defaults when None.
    replay_buffer : ReplayBuffer or None
        Shared replay buffer where every trade result is also
        persisted for future batch training.
    """

    def __init__(
        self,
        models: Dict[str, Any],
        feature_store: Optional[Any] = None,
        config: Optional[Any] = None,
        replay_buffer: Optional[ReplayBuffer] = None,
    ):
        self._models = models
        self._feature_store = feature_store
        self._config = config
        self._replay_buffer = replay_buffer or ReplayBuffer(capacity=50_000)

        self._lock = threading.Lock()

        # Queue for skipped opportunities (regret analysis).
        self._skipped_queue: deque = deque(maxlen=5_000)

        # Bookkeeping
        self._total_updates = 0
        self._total_trades = 0
        self._last_update_time = 0.0

        logger.info(
            "OnlineTrainer initialized: %d models, online_lr=%s",
            len(self._models),
            _ONLINE_LR,
        )

    #  PUBLIC API

    def on_trade_completed(self, trade_result: dict) -> Dict[str, Optional[float]]:
        """
        Called after each of our own trades.  Updates every relevant
        model with one gradient step and returns a dict of losses.

        ``trade_result`` keys
        ---------------------
        opportunity_key, chain, tokens (list), dexes (list),
        success (bool), expected_profit_usd, actual_profit_usd,
        expected_slippage, actual_slippage, gas_used, gas_price_gwei,
        execution_time_ms, failure_reason, timestamp_ms
        """
        with self._lock:
            losses: Dict[str, Optional[float]] = {}
            key = trade_result.get("opportunity_key", "unknown")
            actual_profit = float(trade_result.get("actual_profit_usd", 0.0))
            expected_profit = float(trade_result.get("expected_profit_usd", 0.0))
            actual_slippage = float(trade_result.get("actual_slippage", 0.0))
            success = bool(trade_result.get("success", False))
            gas_used = float(trade_result.get("gas_used", 0.0))
            gas_price_gwei = float(trade_result.get("gas_price_gwei", 0.0))

            # Build generic feature vector from trade_result
            features = self._build_features(trade_result)

            # 1. signal_filter: binary label (profitable or not)
            if "signal_filter" in self._models:
                label = 1.0 if actual_profit > 0 else 0.0
                weight = 2.0 if actual_profit != 0 else 1.0
                target = np.array([label], dtype=np.float32)
                self._models["signal_filter"].add_experience(
                    features=features,
                    target=target,
                    weight=weight,
                    category="trade_online",
                )
                losses["signal_filter"] = self._models["signal_filter"].train_step(
                    epochs=1, recency_bias=0.8,
                )

            # 2. slippage_predictor: supervised (actual slippage)
            if "slippage_predictor" in self._models:
                target = np.array([actual_slippage], dtype=np.float32)
                self._models["slippage_predictor"].add_experience(
                    features=features,
                    target=target,
                    weight=1.0,
                    category="trade_online",
                )
                losses["slippage_predictor"] = self._models["slippage_predictor"].train_step(
                    epochs=1, recency_bias=0.8,
                )

            # 3. pool_health: reward based on success
            if "pool_health" in self._models:
                reward = 1.0 if success else -0.5
                # Scale reward by how much profit was made / lost
                if actual_profit > 0:
                    reward += min(actual_profit / 100.0, 1.0)
                elif actual_profit < 0:
                    reward -= min(abs(actual_profit) / 100.0, 1.0)
                target = np.array([reward], dtype=np.float32)
                self._models["pool_health"].add_experience(
                    features=features,
                    target=target,
                    weight=1.5,
                    category="trade_online",
                )
                losses["pool_health"] = self._models["pool_health"].train_step(
                    epochs=1, recency_bias=0.8,
                )

            # 4. profit_estimator: supervised (actual profit USD)
            if "profit_estimator" in self._models:
                target = np.array([actual_profit], dtype=np.float32)
                self._models["profit_estimator"].add_experience(
                    features=features,
                    target=target,
                    weight=2.0,
                    category="trade_online",
                )
                losses["profit_estimator"] = self._models["profit_estimator"].train_step(
                    epochs=1, recency_bias=0.8,
                )

            # 5. gas_optimizer: reward = profit - gas_cost
            if "gas_optimizer" in self._models:
                gas_cost_usd = gas_used * gas_price_gwei * 1e-9 * 2000.0  # rough ETH price
                gas_reward = actual_profit - gas_cost_usd
                # Extra penalty for overpaying gas on failed trades
                if not success:
                    gas_reward -= gas_cost_usd * 0.5
                target = np.array([gas_reward], dtype=np.float32)
                self._models["gas_optimizer"].add_experience(
                    features=features,
                    target=target,
                    weight=1.0,
                    category="trade_online",
                )
                losses["gas_optimizer"] = self._models["gas_optimizer"].train_step(
                    epochs=1, recency_bias=0.8,
                )

            # 6. risk_assessor: update risk score on outcome
            if "risk_assessor" in self._models:
                # Risk label: low if successful+profitable, high if failed
                if success and actual_profit > 0:
                    risk_label = 0.1
                elif success and actual_profit <= 0:
                    risk_label = 0.5
                else:
                    risk_label = 0.9
                target = np.array([risk_label], dtype=np.float32)
                self._models["risk_assessor"].add_experience(
                    features=features,
                    target=target,
                    weight=1.5,
                    category="trade_online",
                )
                losses["risk_assessor"] = self._models["risk_assessor"].train_step(
                    epochs=1, recency_bias=0.8,
                )

            # Persist to shared replay buffer
            self._save_to_replay_buffer(trade_result, features)

            self._total_updates += 1
            self._total_trades += 1
            self._last_update_time = time.time()

            n_updated = sum(1 for v in losses.values() if v is not None)
            logger.info(
                "Online training: trade %s, profit=$%.2f, updated %d models",
                key,
                actual_profit,
                n_updated,
            )

            return losses

    def on_opportunity_skipped(self, opportunity: dict, reason: str) -> None:
        """
        Queue a skipped opportunity for later regret analysis.

        The what-if simulator will consume these to estimate
        potential missed profits.
        """
        with self._lock:
            entry = {
                "opportunity": opportunity,
                "reason": reason,
                "timestamp": time.time(),
            }
            self._skipped_queue.append(entry)

        logger.debug(
            "Opportunity skipped: %s reason=%s (queue=%d)",
            opportunity.get("opportunity_key", "?"),
            reason,
            len(self._skipped_queue),
        )

    #  METRICS

    def get_stats(self) -> dict:
        """Return bookkeeping counters."""
        return {
            "total_updates": self._total_updates,
            "total_trades": self._total_trades,
            "last_update_time": self._last_update_time,
            "skipped_queue_size": len(self._skipped_queue),
        }

    def get_skipped_opportunities(self, n: int = 50) -> List[dict]:
        """Return up to *n* most-recent skipped opportunities."""
        with self._lock:
            items = list(self._skipped_queue)
        return items[-n:]

    #  INTERNAL HELPERS

    def _build_features(self, trade_result: dict) -> np.ndarray:
        """
        Build a generic numeric feature vector from a trade_result dict.

        If the FeatureStore is available, delegate to it.  Otherwise
        construct a minimal 20-dim feature vector inline so that
        training can proceed even during bootstrap.
        """
        # Try feature_store first
        if self._feature_store is not None:
            try:
                return self._feature_store.trade_to_features(trade_result)
            except Exception:
                pass  # fall through to manual construction

        # Manual feature vector (20 dims to match signal_filter)
        chain_hash = hash(trade_result.get("chain", "")) % 1000 / 1000.0
        expected_profit = float(trade_result.get("expected_profit_usd", 0.0))
        actual_profit = float(trade_result.get("actual_profit_usd", 0.0))
        expected_slippage = float(trade_result.get("expected_slippage", 0.0))
        actual_slippage = float(trade_result.get("actual_slippage", 0.0))
        gas_used = float(trade_result.get("gas_used", 0.0))
        gas_price = float(trade_result.get("gas_price_gwei", 0.0))
        exec_time = float(trade_result.get("execution_time_ms", 0.0))
        success_f = 1.0 if trade_result.get("success", False) else 0.0
        ts = float(trade_result.get("timestamp_ms", 0))

        # Time-of-day features (sin/cos for hour)
        hour_utc = int((ts / 3600000.0) % 24) if ts > 0 else 0
        import math
        hour_sin = math.sin(2.0 * math.pi * hour_utc / 24.0)
        hour_cos = math.cos(2.0 * math.pi * hour_utc / 24.0)

        n_tokens = len(trade_result.get("tokens", []))
        n_dexes = len(trade_result.get("dexes", []))

        # Derived
        profit_ratio = (actual_profit / expected_profit) if expected_profit != 0 else 0.0
        slippage_diff = actual_slippage - expected_slippage
        gas_cost_est = gas_used * gas_price * 1e-9

        features = np.array([
            chain_hash,
            min(abs(expected_profit) / 1000.0, 1.0),
            min(abs(actual_profit) / 1000.0, 1.0),
            min(expected_slippage, 1.0),
            min(actual_slippage, 1.0),
            min(gas_used / 1e6, 1.0),
            min(gas_price / 200.0, 1.0),
            min(exec_time / 30000.0, 1.0),
            success_f,
            hour_sin,
            hour_cos,
            min(n_tokens / 5.0, 1.0),
            min(n_dexes / 5.0, 1.0),
            min(abs(profit_ratio), 5.0) / 5.0,
            min(abs(slippage_diff), 1.0),
            min(gas_cost_est / 0.1, 1.0),
            0.0,  # placeholder: pool_reserves_norm
            0.0,  # placeholder: pool_volume_norm
            0.0,  # placeholder: bot_activity_norm
            0.0,  # placeholder: mempool_pressure
        ], dtype=np.float32)

        return np.nan_to_num(features, nan=0.0)

    def _save_to_replay_buffer(
        self, trade_result: dict, features: np.ndarray,
    ) -> None:
        """Persist the trade result into the shared replay buffer."""
        actual_profit = float(trade_result.get("actual_profit_usd", 0.0))
        success = bool(trade_result.get("success", False))

        # Composite target: [profit, slippage, success_flag]
        target = np.array([
            actual_profit,
            float(trade_result.get("actual_slippage", 0.0)),
            1.0 if success else 0.0,
        ], dtype=np.float32)

        weight = 2.0 if abs(actual_profit) > 10.0 else 1.0

        exp = Experience(
            features=features,
            target=target,
            weight=weight,
            category="trade",
        )
        self._replay_buffer.add(exp)
