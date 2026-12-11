
import logging
from typing import Optional

import numpy as np

from brain_ml.models.base import BaseModel, BaseMLP

logger = logging.getLogger("brain_ml")

SIGNAL_FEATURE_DIM = 20


class SignalFilterModel(BaseModel):

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="signal_filter",
            input_dim=SIGNAL_FEATURE_DIM,
            output_dim=1,
            hidden_sizes=[64, 32],
            learning_rate=0.001,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )

    def learn_from_swap(
        self,
        swap_features: np.ndarray,
        was_real: bool,
        executed_profitably: Optional[bool] = None,
    ) -> None:
        if swap_features.shape[0] != SIGNAL_FEATURE_DIM:
            logger.warning(
                "signal_filter: expected %d features, got %d",
                SIGNAL_FEATURE_DIM, swap_features.shape[0],
            )
            return

        if not was_real:
            target = 0.0
            weight = 1.0
            category = "phantom"
        elif executed_profitably is True:
            target = 1.0
            weight = 2.0
            category = "real_profitable"
        elif executed_profitably is False:
            target = 0.3
            weight = 1.5
            category = "real_unprofitable"
        else:
            target = 0.6
            weight = 1.0
            category = "real_unknown"

        self.add_experience(
            features=swap_features,
            target=np.array([target], dtype=np.float32),
            weight=weight,
            category=category,
        )

        logger.debug(
            "signal_filter: learned swap (real=%s, profitable=%s, target=%.2f)",
            was_real, executed_profitably, target,
        )

    def predict_signal_quality(self, features: np.ndarray) -> float:
        if features.shape[0] != SIGNAL_FEATURE_DIM:
            logger.warning(
                "signal_filter: predict expected %d features, got %d",
                SIGNAL_FEATURE_DIM, features.shape[0],
            )
            return 0.5

        raw = self.predict(features)
        import torch
        score = torch.sigmoid(torch.tensor(raw[0])).item()
        return float(score)

    def get_stats(self) -> dict:
        stats = super().get_stats()
        stats["type"] = "signal_filter"
        stats["input_dim"] = SIGNAL_FEATURE_DIM
        stats["description"] = "Predicts if a price spread is real and executable"
        return stats
