
import logging
from typing import Dict, Tuple

import numpy as np
import torch

from brain_ml.models.base import BaseModel, BaseMLP

logger = logging.getLogger("brain_ml")

POOL_HEALTH_FEATURE_DIM = 25

HEALTH_CATEGORIES = {
    0: "healthy",
    1: "dying",
    2: "honeypot",
    3: "suspicious",
}

CATEGORY_TO_IDX = {v: k for k, v in HEALTH_CATEGORIES.items()}


class PoolHealthModel(BaseModel):

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="pool_health",
            input_dim=POOL_HEALTH_FEATURE_DIM,
            output_dim=5,  # 1 health_score + 4 category logits
            hidden_sizes=[64, 32],
            learning_rate=0.0005,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )
        self._ce_loss = torch.nn.CrossEntropyLoss(reduction="none")

    def _weighted_loss(
        self,
        output: torch.Tensor,
        target: torch.Tensor,
        weights: torch.Tensor,
    ) -> torch.Tensor:
        output = torch.nan_to_num(output)
        # Health score regression (MSE)
        health_pred = output[:, 0]
        health_target = target[:, 0]
        mse_loss = (health_pred - health_target) ** 2

        # Category classification (CE)
        category_logits = output[:, 1:]  # [batch, 4]
        category_target = target[:, 1].long()  # [batch] — class indices
        ce_loss = self._ce_loss(category_logits, category_target)

        combined = 0.6 * mse_loss + 0.4 * ce_loss
        weighted = combined * weights
        return weighted.mean()

    def learn_from_pool_stats(
        self,
        features: np.ndarray,
        health_score: float,
        category: int,
    ) -> None:
        if features.shape[0] != POOL_HEALTH_FEATURE_DIM:
            logger.warning(
                "pool_health: expected %d features, got %d",
                POOL_HEALTH_FEATURE_DIM, features.shape[0],
            )
            return

        if category not in HEALTH_CATEGORIES:
            logger.warning("pool_health: invalid category %d", category)
            return

        health_score = max(0.0, min(1.0, health_score))

        # Target: [health_score, category_idx, 0, 0, 0]
        target = np.zeros(5, dtype=np.float32)
        target[0] = health_score
        target[1] = float(category)

        if category in (2, 3):
            weight = 2.5
        elif category == 1:
            weight = 1.5
        else:
            weight = 1.0

        cat_name = HEALTH_CATEGORIES[category]
        self.add_experience(
            features=features,
            target=target,
            weight=weight,
            category=f"pool_{cat_name}",
        )

        logger.debug(
            "pool_health: learned pool (score=%.2f, category=%s)",
            health_score, cat_name,
        )

    def predict_health(
        self,
        features: np.ndarray,
    ) -> Tuple[float, str, Dict[str, float]]:
        if features.shape[0] != POOL_HEALTH_FEATURE_DIM:
            logger.warning(
                "pool_health: predict expected %d features, got %d",
                POOL_HEALTH_FEATURE_DIM, features.shape[0],
            )
            return 0.5, "suspicious", {c: 0.25 for c in HEALTH_CATEGORIES.values()}

        raw = self.predict(features)

        health_score = float(torch.sigmoid(torch.tensor(raw[0])).item())

        category_logits = torch.tensor(raw[1:])
        category_probs = torch.softmax(category_logits, dim=0).numpy()

        category_idx = int(np.argmax(category_probs))
        category_name = HEALTH_CATEGORIES.get(category_idx, "suspicious")

        probabilities = {
            HEALTH_CATEGORIES[i]: float(category_probs[i])
            for i in range(4)
        }

        return health_score, category_name, probabilities

    def is_safe_to_trade(self, features: np.ndarray) -> bool:
        health_score, category, _ = self.predict_health(features)
        return health_score > 0.5 and category in ("healthy",)

    def get_stats(self) -> dict:
        stats = super().get_stats()
        stats["type"] = "pool_health"
        stats["input_dim"] = POOL_HEALTH_FEATURE_DIM
        stats["output_heads"] = ["health_score (regression)", "category (4-class)"]
        stats["categories"] = list(HEALTH_CATEGORIES.values())
        stats["description"] = "Assesses pool health: healthy/dying/honeypot/suspicious"
        return stats
