
import logging
from typing import Dict, Optional

import numpy as np
import torch

from brain_ml.models.base import BaseModel, BaseMLP

logger = logging.getLogger("brain_ml")

BOT_FEATURE_DIM = 12


class BotDetectorModel(BaseModel):

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="bot_detector",
            input_dim=BOT_FEATURE_DIM,
            output_dim=1,
            hidden_sizes=[32],
            learning_rate=0.001,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )

    def learn_from_classification(
        self,
        features: np.ndarray,
        is_bot: bool,
    ) -> None:
        if features.shape[0] != BOT_FEATURE_DIM:
            logger.warning(
                "bot_detector: expected %d features, got %d",
                BOT_FEATURE_DIM, features.shape[0],
            )
            return

        target = 1.0 if is_bot else 0.0

        weight = 1.0
        if is_bot:
            category = "bot"
            weight = 1.5
        else:
            category = "human"

        self.add_experience(
            features=features,
            target=np.array([target], dtype=np.float32),
            weight=weight,
            category=category,
        )

        logger.debug(
            "bot_detector: learned classification is_bot=%s",
            is_bot,
        )

    def predict_bot_probability(self, features: np.ndarray) -> float:
        if features.shape[0] != BOT_FEATURE_DIM:
            logger.warning(
                "bot_detector: predict expected %d features, got %d",
                BOT_FEATURE_DIM, features.shape[0],
            )
            return 0.5

        raw = self.predict(features)
        prob = float(torch.sigmoid(torch.tensor(raw[0])).item())
        return prob

    @staticmethod
    def extract_bot_features(
        is_round_amount: bool,
        gas_price_percentile: float,
        reaction_time_ms: float,
        is_contract: bool,
        daily_tx_count: int,
        amount_variance: float,
        avg_interval_sec: float,
        gas_precision_digits: int,
        success_rate: float,
        same_block_count: int,
        uses_flashloan: bool,
        known_bot: bool,
    ) -> np.ndarray:
        features = np.array([
            float(is_round_amount),                       # 0: round amount flag
            gas_price_percentile / 100.0,                 # 1: gas percentile
            min(reaction_time_ms / 10000.0, 10.0),       # 2: reaction time
            float(is_contract),                            # 3: contract flag
            min(daily_tx_count / 1000.0, 10.0),          # 4: tx frequency
            min(amount_variance, 10.0),                    # 5: amount variance
            min(avg_interval_sec / 3600.0, 10.0),        # 6: avg interval
            min(gas_precision_digits / 10.0, 2.0),       # 7: gas precision
            success_rate,                                  # 8: success rate
            min(same_block_count / 10.0, 5.0),           # 9: same block txs
            float(uses_flashloan),                         # 10: flashloan flag
            float(known_bot),                              # 11: known bot flag
        ], dtype=np.float32)

        return features

    def classify(self, features: np.ndarray) -> Dict:
        prob = self.predict_bot_probability(features)

        is_bot = prob > 0.5

        if prob > 0.8 or prob < 0.2:
            confidence = "high"
        elif prob > 0.65 or prob < 0.35:
            confidence = "medium"
        else:
            confidence = "low"

        if prob > 0.8:
            risk_level = "dangerous"
        elif prob > 0.5:
            risk_level = "moderate"
        else:
            risk_level = "safe"

        return {
            "is_bot": is_bot,
            "probability": prob,
            "confidence": confidence,
            "risk_level": risk_level,
        }

    def get_stats(self) -> dict:
        stats = super().get_stats()
        stats["type"] = "bot_detector"
        stats["input_dim"] = BOT_FEATURE_DIM
        stats["description"] = "Classifies if a transaction is from a bot or human"
        return stats
