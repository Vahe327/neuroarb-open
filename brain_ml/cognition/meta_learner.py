"""
NEUROARB Brain ML — Meta Learner
Learn to learn: track model performance, adapt learning rates dynamically,
and rollback to checkpoints when degradation is detected.

Monitors per-model accuracy trends and adjusts learning rates up or down.
Maintains up to 3 model checkpoints for emergency rollback.

Thread-safe. All buffers bounded. No Decimal (ML code uses float).
"""

import copy
import logging
import threading
import time
from collections import deque
from dataclasses import dataclass, field
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml")

# Default learning rates per model

DEFAULT_LRS = {
    "signal_filter": 0.001,
    "slippage": 0.001,
    "pool_health": 0.0005,
    "timing": 0.0005,
    "profit": 0.001,
    "gas": 0.001,
    "bot": 0.001,
    "route": 0.0005,
}

LR_MIN = 0.0001
LR_MAX = 0.01
EVALUATE_EVERY = 100
MAX_CHECKPOINTS = 3
METRICS_WINDOW_SIZE = 1000


# Dataclasses

@dataclass
class DecisionRecord:
    """Record of a single decision and its outcome."""
    predicted_profit: float
    actual_profit: float
    was_correct: bool               # did we make money (or correctly reject)?
    model_scores: Dict[str, float]  # per-model confidence/score
    timestamp: float = field(default_factory=time.time)


# MetaLearner

class MetaLearner:
    """
    Tracks decision outcomes, adapts per-model learning rates,
    and maintains model checkpoints for rollback on degradation.
    """

    def __init__(self):
        self._lock = threading.Lock()

        # Rolling window of decision outcomes
        self.metrics_window: deque = deque(maxlen=METRICS_WINDOW_SIZE)

        # Model checkpoints (state dicts), most recent last
        self.checkpoints: deque = deque(maxlen=MAX_CHECKPOINTS)

        # Adaptive learning rates per model
        self.adaptive_lr: Dict[str, float] = {k: v for k, v in DEFAULT_LRS.items()}

        # Counters
        self._decisions_since_eval = 0
        self._total_decisions = 0
        self._total_evaluations = 0
        self._total_rollbacks = 0
        self._total_lr_adjustments = 0
        self._last_accuracy = 0.0
        self._last_trend = 0.0
        self._last_action = "none"
        self._created_at = time.time()

        logger.info("MetaLearner initialized with %d tracked models", len(self.adaptive_lr))

    # Record decisions

    def record_decision(self, decision: dict, actual_outcome: dict) -> None:
        """
        Record a decision and its actual outcome for meta-learning.

        decision: predicted_profit, confidence, model_scores
        actual_outcome: actual_profit, success (bool)
        """
        predicted_profit = decision.get("predicted_profit", 0.0)
        actual_profit = actual_outcome.get("actual_profit", 0.0)
        success = actual_outcome.get("success", False)

        # Determine correctness:
        #  - If we traded and made profit → correct
        #  - If we skipped and simulated loss → correct
        #  - Otherwise → incorrect
        was_correct = success if actual_profit != 0.0 else not success

        model_scores = decision.get("model_scores", {})

        record = DecisionRecord(
            predicted_profit=predicted_profit,
            actual_profit=actual_profit,
            was_correct=was_correct,
            model_scores=model_scores,
        )

        with self._lock:
            self.metrics_window.append(record)
            self._decisions_since_eval += 1
            self._total_decisions += 1

            # Auto-evaluate every EVALUATE_EVERY decisions
            if self._decisions_since_eval >= EVALUATE_EVERY:
                self._evaluate_and_adapt_locked()
                self._decisions_since_eval = 0

    # Evaluate and adapt

    def evaluate_and_adapt(self) -> None:
        """
        Manually trigger evaluation and adaptation.
        Called automatically every EVALUATE_EVERY decisions.
        """
        with self._lock:
            self._evaluate_and_adapt_locked()

    def _evaluate_and_adapt_locked(self) -> None:
        """Internal evaluation (must hold lock)."""
        records = list(self.metrics_window)
        n = len(records)
        if n < 20:
            return

        self._total_evaluations += 1

        # Overall accuracy
        correct = sum(1 for r in records if r.was_correct)
        accuracy = correct / n

        # Trend: compare first half vs second half accuracy
        mid = n // 2
        first_half = records[:mid]
        second_half = records[mid:]
        first_acc = sum(1 for r in first_half if r.was_correct) / max(len(first_half), 1)
        second_acc = sum(1 for r in second_half if r.was_correct) / max(len(second_half), 1)
        trend = second_acc - first_acc  # positive = improving, negative = degrading

        self._last_accuracy = accuracy
        self._last_trend = trend

        logger.info("MetaLearner eval #%d: accuracy=%.3f, trend=%.3f (n=%d)",
                     self._total_evaluations, accuracy, trend, n)

        # Handle degradation
        if trend < -0.1:
            self._handle_degradation(accuracy, trend)
        elif trend > 0.05:
            # Things are improving, can be slightly more aggressive
            logger.info("MetaLearner: positive trend, maintaining LRs")
            self._last_action = "maintain (improving)"

        # Per-model LR adaptation
        self._adapt_per_model_lr(records)

    def _handle_degradation(self, accuracy: float, trend: float) -> None:
        """Handle detected performance degradation (must hold lock)."""
        if accuracy < 0.3 and self.checkpoints:
            # Critical degradation: rollback
            logger.warning(
                "DEGRADATION: accuracy=%.2f, trend=%.2f, action=ROLLBACK",
                accuracy, trend,
            )
            self._last_action = f"rollback (accuracy={accuracy:.2f}, trend={trend:.2f})"
            # Rollback is deferred: caller must call restore_checkpoint() with models
            self._total_rollbacks += 1

        elif accuracy < 0.5:
            # Moderate degradation: boost all LRs 2x
            for model_name in self.adaptive_lr:
                old_lr = self.adaptive_lr[model_name]
                new_lr = min(old_lr * 2.0, LR_MAX)
                self.adaptive_lr[model_name] = new_lr
            logger.warning(
                "DEGRADATION: accuracy=%.2f, trend=%.2f, action=BOOST_LR_2x",
                accuracy, trend,
            )
            self._last_action = f"boost_lr_2x (accuracy={accuracy:.2f}, trend={trend:.2f})"
            self._total_lr_adjustments += 1

        else:
            logger.info(
                "DEGRADATION: accuracy=%.2f, trend=%.2f, action=MONITOR",
                accuracy, trend,
            )
            self._last_action = f"monitor (accuracy={accuracy:.2f}, trend={trend:.2f})"

    def _adapt_per_model_lr(self, records: list) -> None:
        """Adapt learning rate per model based on recent accuracy (must hold lock)."""
        # Collect per-model accuracy from records that have model scores
        model_correct: Dict[str, int] = {}
        model_total: Dict[str, int] = {}

        for r in records:
            for model_name, score in r.model_scores.items():
                if model_name not in model_total:
                    model_total[model_name] = 0
                    model_correct[model_name] = 0
                model_total[model_name] += 1
                # If model gave high confidence (>0.5) and decision was correct,
                # or low confidence and decision was wrong → model was right
                model_agreed = (score > 0.5) == r.was_correct
                if model_agreed:
                    model_correct[model_name] += 1

        for model_name in self.adaptive_lr:
            if model_name not in model_total or model_total[model_name] < 10:
                continue

            model_acc = model_correct[model_name] / model_total[model_name]

            old_lr = self.adaptive_lr[model_name]
            if model_acc < 0.4:
                # Model underperforming: increase LR to learn faster
                new_lr = min(old_lr * 1.5, LR_MAX)
                if new_lr != old_lr:
                    logger.info("MetaLearner: %s accuracy=%.2f, LR %.5f → %.5f (boost)",
                                model_name, model_acc, old_lr, new_lr)
                    self.adaptive_lr[model_name] = new_lr
                    self._total_lr_adjustments += 1
            elif model_acc > 0.8:
                # Model performing well: decrease LR for stability
                new_lr = max(old_lr * 0.8, LR_MIN)
                if new_lr != old_lr:
                    logger.info("MetaLearner: %s accuracy=%.2f, LR %.5f → %.5f (stabilize)",
                                model_name, model_acc, old_lr, new_lr)
                    self.adaptive_lr[model_name] = new_lr
                    self._total_lr_adjustments += 1

    # Checkpoints

    def save_checkpoint(self, models: dict) -> None:
        """
        Save a checkpoint of all model state dicts (deep copy).
        Keeps only the last MAX_CHECKPOINTS.

        models: dict of {name: model_with_state_dict}
        """
        checkpoint = {}
        for name, model in models.items():
            if hasattr(model, "state_dict"):
                try:
                    checkpoint[name] = copy.deepcopy(model.state_dict())
                except Exception as e:
                    logger.error("Failed to checkpoint model %s: %s", name, e)
            elif hasattr(model, "model") and hasattr(model.model, "state_dict"):
                try:
                    checkpoint[name] = copy.deepcopy(model.model.state_dict())
                except Exception as e:
                    logger.error("Failed to checkpoint model %s: %s", name, e)

        if not checkpoint:
            logger.warning("No model states to checkpoint")
            return

        with self._lock:
            self.checkpoints.append({
                "states": checkpoint,
                "timestamp": time.time(),
                "accuracy": self._last_accuracy,
            })

        logger.info("Checkpoint saved (%d models, %d/%d slots)",
                     len(checkpoint), len(self.checkpoints), MAX_CHECKPOINTS)

    def restore_checkpoint(self, models: dict) -> bool:
        """
        Restore models from the last checkpoint.
        Returns True if restored, False if no checkpoint available.

        models: dict of {name: model_with_load_state_dict}
        """
        with self._lock:
            if not self.checkpoints:
                logger.warning("No checkpoints available for rollback")
                return False

            checkpoint = self.checkpoints[-1]

        states = checkpoint["states"]
        restored_count = 0

        for name, state_dict in states.items():
            if name in models:
                model = models[name]
                try:
                    if hasattr(model, "load_state_dict"):
                        model.load_state_dict(state_dict)
                        restored_count += 1
                    elif hasattr(model, "model") and hasattr(model.model, "load_state_dict"):
                        model.model.load_state_dict(state_dict)
                        restored_count += 1
                except Exception as e:
                    logger.error("Failed to restore model %s: %s", name, e)

        if restored_count > 0:
            logger.info("Restored %d/%d models from checkpoint (saved at accuracy=%.2f)",
                         restored_count, len(states), checkpoint.get("accuracy", 0.0))
            return True

        logger.warning("Checkpoint found but no models could be restored")
        return False

    # Stats

    def get_stats(self) -> dict:
        """Return meta-learner statistics."""
        with self._lock:
            return {
                "total_decisions": self._total_decisions,
                "total_evaluations": self._total_evaluations,
                "total_rollbacks": self._total_rollbacks,
                "total_lr_adjustments": self._total_lr_adjustments,
                "last_accuracy": self._last_accuracy,
                "last_trend": self._last_trend,
                "last_action": self._last_action,
                "adaptive_lr": dict(self.adaptive_lr),
                "checkpoints_count": len(self.checkpoints),
                "metrics_window_size": len(self.metrics_window),
                "uptime_sec": time.time() - self._created_at,
            }
