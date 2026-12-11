"""
NEUROARB Brain ML V2 -- Batch Trainer

Every ``train_interval_sec`` (default 600 s = 10 minutes), retrain
models on accumulated on-chain swap data pulled from the FeatureStore
and the shared replay buffer.

Runs in its own daemon thread so it never blocks inference.

Training budget: max 5 seconds wall-clock per batch cycle.
"""

import logging
import threading
import time
from typing import Any, Dict, List, Optional

import numpy as np
import torch

from brain_ml.utils.replay_buffer import Experience, ReplayBuffer

logger = logging.getLogger("brain_ml")

# Defaults
_DEFAULT_TRAIN_INTERVAL_SEC = 60    # 1 minute — continuous learning
_DEFAULT_BATCH_SIZE = 32
_DEFAULT_EPOCHS = 3
_DEFAULT_MAX_TRAIN_TIME_SEC = 15.0
_DEFAULT_MAX_SWAPS = 10000


class BatchTrainer:
    """
    Periodic batch trainer that retrains on accumulated swap data.

    Parameters
    ----------
    models : dict[str, BaseModel]
        Mapping model_name -> model instance.  Models must expose
        ``add_experience()``, ``train_step()``, and ``buffer`` attribute.
    feature_store : object or None
        FeatureStore to pull the last N swaps.  Must expose
        ``get_recent_swaps(n) -> list[NormalizedSwap]``  and
        ``swap_to_features(swap) -> np.ndarray``.
        May be None during bootstrap.
    replay_buffer : ReplayBuffer
        Shared replay buffer (fed by OnlineTrainer's trade results).
    config : object or None
        BrainConfig for tunables.
    """

    def __init__(
        self,
        models: Dict[str, Any],
        feature_store: Optional[Any] = None,
        replay_buffer: Optional[ReplayBuffer] = None,
        config: Optional[Any] = None,
    ):
        self._models = models
        self._feature_store = feature_store
        self._replay_buffer = replay_buffer or ReplayBuffer(capacity=50_000)
        self._config = config

        # Tunables (pull from config when present)
        self._train_interval_sec: float = (
            getattr(config, "batch_train_interval_sec", None)
            or _DEFAULT_TRAIN_INTERVAL_SEC
        )
        self._batch_size: int = (
            getattr(config, "batch_size", None)
            or _DEFAULT_BATCH_SIZE
        )
        self._epochs: int = (
            getattr(config, "epochs_per_train", None)
            or _DEFAULT_EPOCHS
        )
        self._max_train_time_sec: float = (
            getattr(config, "max_train_time_sec", None)
            or _DEFAULT_MAX_TRAIN_TIME_SEC
        )
        self._max_swaps: int = _DEFAULT_MAX_SWAPS

        # State
        self._lock = threading.Lock()
        self._last_metrics: Dict[str, Any] = {}
        self._total_batches = 0
        self._total_swaps_trained = 0
        self._last_train_time = 0.0

        # Daemon thread
        self._stop_event = threading.Event()
        self._thread: Optional[threading.Thread] = None

        logger.info(
            "BatchTrainer initialized: %d models, interval=%ds, batch=%d, epochs=%d",
            len(self._models),
            self._train_interval_sec,
            self._batch_size,
            self._epochs,
        )

    #  PUBLIC API

    def train_batch(self) -> Dict[str, Any]:
        """
        Run one full batch training cycle over recent swap data.

        Returns a dict of per-model metrics (losses, sample counts).
        """
        cycle_start = time.time()
        metrics: Dict[str, Any] = {}
        swaps_fed = 0

        # 1. Pull recent swaps from the feature store
        raw_swaps: List[Any] = []
        if self._feature_store is not None:
            try:
                raw_swaps = self._feature_store.get_recent_swaps(self._max_swaps)
            except Exception as e:
                logger.warning("BatchTrainer: feature_store.get_recent_swaps failed: %s", e)

        # 2. Feed swaps into per-model buffers
        for swap in raw_swaps:
            if time.time() - cycle_start > self._max_train_time_sec:
                logger.warning("BatchTrainer: time limit hit during swap ingestion")
                break

            features = self._swap_to_features(swap)
            if features is None:
                continue

            self._feed_swap_to_models(swap, features)
            swaps_fed += 1

        # 3. Also ingest from shared replay buffer
        replay_batch = self._replay_buffer.sample(min(self._batch_size * 4, 256))
        replay_count = 0
        if replay_batch is not None:
            feats_t, targets_t, weights_t = replay_batch
            replay_count = feats_t.shape[0]

        # 4. Train each model for up to _epochs epochs
        for model_name, model in self._models.items():
            if time.time() - cycle_start > self._max_train_time_sec:
                logger.warning(
                    "BatchTrainer: time limit reached, skipping remaining models"
                )
                break

            # Use the model's own batch_size as minimum samples threshold
            # (V1 models have batch_size=8, V2 models default to 32)
            min_samples = getattr(model, "batch_size", self._batch_size)
            if model.buffer.size < min_samples:
                metrics[model_name] = {
                    "loss": None,
                    "samples": model.buffer.size,
                    "status": "insufficient_data",
                }
                continue

            epoch_losses: List[float] = []
            for epoch_idx in range(self._epochs):
                if time.time() - cycle_start > self._max_train_time_sec:
                    break
                try:
                    loss = model.train_step(epochs=1, recency_bias=0.5)
                    if loss is not None:
                        epoch_losses.append(loss)
                except Exception as e:
                    logger.error(
                        "BatchTrainer: train_step failed for %s: %s",
                        model_name, e, exc_info=True,
                    )
                    break
                time.sleep(0.001)

            avg_loss = sum(epoch_losses) / len(epoch_losses) if epoch_losses else None
            metrics[model_name] = {
                "loss": avg_loss,
                "epochs_completed": len(epoch_losses),
                "samples": model.buffer.size,
                "status": "trained" if epoch_losses else "no_loss",
            }

            if avg_loss is not None:
                logger.info(
                    "Batch training: %s — epoch %d/%d, loss=%.6f, buf=%d",
                    model_name,
                    len(epoch_losses),
                    self._epochs,
                    avg_loss,
                    model.buffer.size,
                )

        elapsed = time.time() - cycle_start

        # 5. Aggregate cycle metrics
        result: Dict[str, Any] = {
            "models": metrics,
            "swaps_ingested": swaps_fed,
            "replay_samples": replay_count,
            "elapsed_sec": elapsed,
            "batch_index": self._total_batches,
        }

        with self._lock:
            self._last_metrics = result
            self._total_batches += 1
            self._total_swaps_trained += swaps_fed
            self._last_train_time = time.time()

        losses_summary = {
            k: f"{v['loss']:.6f}" if v.get("loss") is not None else "N/A"
            for k, v in metrics.items()
        }
        logger.info(
            "Batch training: %d swaps, elapsed=%.2fs, losses: %s",
            swaps_fed,
            elapsed,
            losses_summary,
        )

        return result

    def run_loop(self) -> None:
        """
        Start the background training loop.

        Creates a daemon thread that calls ``train_batch()`` every
        ``train_interval_sec``.  Call ``stop()`` to terminate.
        """
        if self._thread is not None and self._thread.is_alive():
            logger.warning("BatchTrainer loop already running")
            return

        self._stop_event.clear()
        self._thread = threading.Thread(
            target=self._loop_body,
            daemon=True,
            name="brain-batch-trainer",
        )
        self._thread.start()
        logger.info(
            "BatchTrainer loop started (interval=%ds)",
            self._train_interval_sec,
        )

    def stop(self) -> None:
        """Stop the background training loop."""
        self._stop_event.set()
        if self._thread is not None and self._thread.is_alive():
            self._thread.join(timeout=self._max_train_time_sec + 2.0)
        logger.info("BatchTrainer loop stopped")

    def get_metrics(self) -> Dict[str, Any]:
        """Return the last training cycle metrics."""
        with self._lock:
            return {
                "last_cycle": dict(self._last_metrics),
                "total_batches": self._total_batches,
                "total_swaps_trained": self._total_swaps_trained,
                "last_train_time": self._last_train_time,
            }

    #  INTERNAL

    def _loop_body(self) -> None:
        """Target for the daemon thread."""
        logger.info("BatchTrainer: background loop entering")
        while not self._stop_event.is_set():
            try:
                self.train_batch()
            except Exception as e:
                logger.error("BatchTrainer: train_batch error: %s", e, exc_info=True)

            # Sleep in small increments so stop() is responsive
            self._stop_event.wait(timeout=self._train_interval_sec)

        logger.info("BatchTrainer: background loop exiting")

    def _swap_to_features(self, swap: Any) -> Optional[np.ndarray]:
        """Convert a swap object to a feature vector, if possible."""
        if self._feature_store is not None:
            try:
                return self._feature_store.swap_to_features(swap)
            except Exception:
                pass

        # Fallback: try dict-like access (NormalizedSwap has attributes)
        try:
            import math

            chain_hash = hash(getattr(swap, "chain", "")) % 1000 / 1000.0
            amount_in_usd = float(getattr(swap, "amount_in_usd", 0.0))
            slippage_bps = float(getattr(swap, "slippage_bps", 0.0))
            gas_cost_usd = float(getattr(swap, "gas_cost_usd", 0.0))
            reserves = float(getattr(swap, "pool_reserves_usd", 0.0))
            volume = float(getattr(swap, "pool_volume_1h", 0.0))
            swap_count = int(getattr(swap, "pool_swap_count_1h", 0))
            eff_price = float(getattr(swap, "effective_price", 0.0))
            success_f = 1.0 if getattr(swap, "success", True) else 0.0
            is_bot = 1.0 if getattr(swap, "is_bot", False) else 0.0
            timestamp = float(getattr(swap, "timestamp", 0.0))

            hour_utc = int((timestamp / 3600.0) % 24) if timestamp > 0 else 0
            hour_sin = math.sin(2.0 * math.pi * hour_utc / 24.0)
            hour_cos = math.cos(2.0 * math.pi * hour_utc / 24.0)

            features = np.array([
                chain_hash,
                min(amount_in_usd / 100_000.0, 1.0),
                min(abs(slippage_bps) / 500.0, 1.0),
                min(gas_cost_usd / 50.0, 1.0),
                min(reserves / 10_000_000.0, 1.0),
                min(volume / 1_000_000.0, 1.0),
                min(swap_count / 500.0, 1.0),
                min(abs(eff_price) / 100_000.0, 1.0),
                success_f,
                is_bot,
                hour_sin,
                hour_cos,
                0.0,  # padding
                0.0,
                0.0,
                0.0,
                0.0,
                0.0,
                0.0,
                0.0,
            ], dtype=np.float32)
            return np.nan_to_num(features, nan=0.0)

        except Exception as e:
            logger.debug("BatchTrainer: swap_to_features fallback failed: %s", e)
            return None

    @staticmethod
    def _adapt_features(features: np.ndarray, target_dim: int) -> np.ndarray:
        """Resize feature vector to match a model's expected input_dim.

        Truncates if features is longer, zero-pads if shorter.
        """
        if features.shape[0] == target_dim:
            return features
        if features.shape[0] > target_dim:
            return features[:target_dim]
        # Pad with zeros
        padded = np.zeros(target_dim, dtype=np.float32)
        padded[:features.shape[0]] = features
        return padded

    def _feed_swap_to_models(self, swap: Any, features: np.ndarray) -> None:
        """Distribute one swap's data to relevant model buffers."""
        slippage_bps = float(getattr(swap, "slippage_bps", 0.0))
        success = getattr(swap, "success", True)
        is_bot = getattr(swap, "is_bot", False)
        pnl = getattr(swap, "pnl", None)
        is_own = getattr(swap, "is_own", False)

        # slippage_predictor: supervised (slippage in bps)
        if "slippage_predictor" in self._models:
            model = self._models["slippage_predictor"]
            adapted = self._adapt_features(features, model.input_dim)
            target = np.array([slippage_bps / 100.0], dtype=np.float32)  # normalize
            model.add_experience(
                features=adapted,
                target=target,
                weight=1.0,
                category="batch_swap",
            )

        # signal_filter: was someone able to trade profitably?
        if "signal_filter" in self._models:
            model = self._models["signal_filter"]
            adapted = self._adapt_features(features, model.input_dim)
            if pnl is not None:
                label = 1.0 if float(pnl) > 0 else 0.0
                weight = 1.5 if is_own else 1.0
            elif success:
                label = 0.6  # successful swap, unknown profit
                weight = 0.5
            else:
                label = 0.1  # failed swap
                weight = 0.8
            model.add_experience(
                features=adapted,
                target=np.array([label], dtype=np.float32),
                weight=weight,
                category="batch_swap",
            )

        # pool_health: aggregate pool stats
        if "pool_health" in self._models:
            model = self._models["pool_health"]
            adapted = self._adapt_features(features, model.input_dim)
            health_score = 1.0 if success else 0.0
            reserves = float(getattr(swap, "pool_reserves_usd", 0.0))
            if reserves > 100_000:
                health_score += 0.2
            volume_1h = float(getattr(swap, "pool_volume_1h", 0.0))
            if volume_1h > 10_000:
                health_score += 0.1
            health_score = min(health_score, 1.5) / 1.5  # normalize to [0, 1]
            # pool_health output_dim=5: [health_score, cat0, cat1, cat2, cat3]
            pool_target = np.zeros(model.output_dim, dtype=np.float32)
            pool_target[0] = health_score
            model.add_experience(
                features=adapted,
                target=pool_target,
                weight=1.0,
                category="batch_swap",
            )

        # bot_detector: classify if sender is bot
        if "bot_detector" in self._models:
            model = self._models["bot_detector"]
            adapted = self._adapt_features(features, model.input_dim)
            bot_label = 1.0 if is_bot else 0.0
            model.add_experience(
                features=adapted,
                target=np.array([bot_label], dtype=np.float32),
                weight=1.0,
                category="batch_swap",
            )

        # timing_predictor: temporal buffer for LSTM
        if "timing_predictor" in self._models:
            model = self._models["timing_predictor"]
            adapted = self._adapt_features(features, model.input_dim)
            timestamp = float(getattr(swap, "timestamp", 0.0))
            target_val = 1.0 if (pnl is not None and float(pnl) > 0) else 0.0
            model.add_experience(
                features=adapted,
                target=np.array([target_val], dtype=np.float32),
                weight=1.0,
                category="batch_temporal",
            )

        # profit_estimator: supervised (PnL when known, estimated otherwise)
        if "profit_estimator" in self._models:
            model = self._models["profit_estimator"]
            adapted = self._adapt_features(features, model.input_dim)
            if pnl is not None:
                # Real PnL: high weight
                model.add_experience(
                    features=adapted,
                    target=np.array([float(pnl)], dtype=np.float32),
                    weight=1.5 if is_own else 1.0,
                    category="batch_swap",
                )
            else:
                # Estimated PnL from slippage/gas: proxy training (low weight)
                gas_cost = float(getattr(swap, "gas_cost_usd", 0.0))
                amount_usd = float(getattr(swap, "amount_in_usd", 0.0))
                slip = abs(slippage_bps) / 10000.0  # convert bps to fraction
                # Estimated net: amount * slippage_loss - gas
                estimated_pnl = -(amount_usd * slip + gas_cost)
                model.add_experience(
                    features=adapted,
                    target=np.array([estimated_pnl], dtype=np.float32),
                    weight=0.3,  # low weight — proxy data
                    category="batch_proxy",
                )

        # gas_optimizer: learn gas cost patterns from swaps
        if "gas_optimizer" in self._models:
            model = self._models["gas_optimizer"]
            adapted = self._adapt_features(features, model.input_dim)
            gas_cost_usd = float(getattr(swap, "gas_cost_usd", 0.0))
            # gas_optimizer output_dim=2: [fee_multiplier, net_profit]
            gas_target_mult = 1.0  # default multiplier
            gas_net = float(getattr(swap, "pnl", 0.0) or 0.0) - gas_cost_usd
            model.add_experience(
                features=adapted,
                target=np.array([gas_target_mult, gas_net], dtype=np.float32),
                weight=1.0,
                category="batch_swap",
            )

        # route_encoder: learn swap route patterns
        if "route_encoder" in self._models:
            model = self._models["route_encoder"]
            adapted = self._adapt_features(features, model.input_dim)
            # route_encoder output_dim=16 (embedding), use zero target for now
            # contrastive learning is done via learn_from_similarity;
            # here we just feed swap patterns as reconstruction targets
            route_target = np.zeros(model.output_dim, dtype=np.float32)
            route_quality = 1.0 if success else 0.0
            route_target[0] = route_quality
            model.add_experience(
                features=adapted,
                target=route_target,
                weight=1.0,
                category="batch_swap",
            )

        # mev_detector: detect MEV-like patterns
        if "mev_detector" in self._models:
            model = self._models["mev_detector"]
            adapted = self._adapt_features(features, model.input_dim)
            # High slippage + high gas = possible MEV/sandwich
            abs_slip = abs(slippage_bps)
            gas_cost_usd = float(getattr(swap, "gas_cost_usd", 0.0))
            mev_signal = 1.0 if (abs_slip > 50 and gas_cost_usd > 5.0) else 0.0
            if is_bot:
                mev_signal = max(mev_signal, 0.8)
            # mev_detector output_dim=3: [risk_score, gas_multiplier, wait_blocks]
            mev_gas_mult = 0.5 if mev_signal > 0.5 else 0.0
            mev_wait = 1.0 if mev_signal > 0.5 else 0.0
            model.add_experience(
                features=adapted,
                target=np.array([mev_signal, mev_gas_mult, mev_wait], dtype=np.float32),
                weight=1.0,
                category="batch_swap",
            )
