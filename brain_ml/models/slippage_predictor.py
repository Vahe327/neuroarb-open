
import logging
from typing import Optional

import numpy as np
import torch

from brain_ml.models.base import BaseModel, BaseMLP

logger = logging.getLogger("brain_ml")

SLIPPAGE_FEATURE_DIM = 15


class SlippagePredictorModel(BaseModel):

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="slippage_predictor",
            input_dim=SLIPPAGE_FEATURE_DIM,
            output_dim=1,
            hidden_sizes=[64, 32],
            learning_rate=0.0003,  # Lower LR to prevent gradient explosion with sparse data
            buffer_capacity=buffer_capacity,
            **kwargs,
        )
        self._huber_loss = torch.nn.HuberLoss(delta=50.0)

    def _weighted_loss(
        self,
        output: torch.Tensor,
        target: torch.Tensor,
        weights: torch.Tensor,
    ) -> torch.Tensor:
        output = torch.nan_to_num(output)
        loss_per_sample = torch.nn.functional.huber_loss(
            output.squeeze(-1), target.squeeze(-1), reduction="none", delta=50.0,
        )
        weighted = loss_per_sample * weights
        return weighted.mean()

    def learn_from_swap(
        self,
        features: np.ndarray,
        actual_slippage_bps: float,
    ) -> None:
        if features.shape[0] != SLIPPAGE_FEATURE_DIM:
            logger.warning(
                "slippage_predictor: expected %d features, got %d",
                SLIPPAGE_FEATURE_DIM, features.shape[0],
            )
            return

        # Skip degenerate samples: if >50% features are zero, data is too sparse
        zero_count = int(np.sum(np.abs(features) < 1e-9))
        if zero_count > SLIPPAGE_FEATURE_DIM // 2:
            logger.debug(
                "slippage_predictor: skipping sample with %d/%d zero features",
                zero_count, SLIPPAGE_FEATURE_DIM,
            )
            return

        # Clamp features to prevent extreme values from causing NaN gradients
        features = np.clip(features, -10.0, 10.0)

        if actual_slippage_bps > 200:
            weight = 2.5
        elif actual_slippage_bps > 50:
            weight = 1.5
        else:
            weight = 1.0

        self.add_experience(
            features=features,
            target=np.array([actual_slippage_bps], dtype=np.float32),
            weight=weight,
            category="swap_slippage",
        )

        logger.debug(
            "slippage_predictor: learned swap slippage=%.1f bps, weight=%.1f",
            actual_slippage_bps, weight,
        )

    def predict_slippage(self, features: np.ndarray) -> float:
        if features.shape[0] != SLIPPAGE_FEATURE_DIM:
            logger.warning(
                "slippage_predictor: predict expected %d features, got %d",
                SLIPPAGE_FEATURE_DIM, features.shape[0],
            )
            return 100.0

        raw = self.predict(features)
        return float(max(0.0, raw[0]))

    @staticmethod
    def extract_slippage_features(
        amount_usd: float,
        pool_reserve_a: float,
        pool_reserve_b: float,
        volume_24h_usd: float,
        swap_count_1h: int,
        chain_id: int,
        dex_id: int,
        hour_utc: int,
        is_stablecoin_pair: bool,
        pool_age_days: float,
        fee_bps: float,
        amount_to_reserve_ratio: float,
        recent_large_swap: bool,
        block_fullness_pct: float,
        pending_tx_count: int,
    ) -> np.ndarray:
        features = np.array([
            min(amount_usd / 100000.0, 10.0),          # 0: normalized amount
            np.log1p(pool_reserve_a) / 20.0,            # 1: log reserve A
            np.log1p(pool_reserve_b) / 20.0,            # 2: log reserve B
            np.log1p(volume_24h_usd) / 25.0,            # 3: log volume 24h
            min(swap_count_1h / 1000.0, 10.0),          # 4: swap activity
            float(chain_id % 100) / 100.0,              # 5: chain encoding
            float(dex_id % 50) / 50.0,                  # 6: dex encoding
            float(hour_utc) / 24.0,                     # 7: time of day
            float(is_stablecoin_pair),                   # 8: stablecoin flag
            min(pool_age_days / 365.0, 5.0),            # 9: pool maturity
            fee_bps / 100.0,                             # 10: pool fee
            min(amount_to_reserve_ratio, 1.0),           # 11: impact ratio
            float(recent_large_swap),                    # 12: recent big trade
            block_fullness_pct / 100.0,                  # 13: network congestion
            min(pending_tx_count / 1000.0, 10.0),       # 14: mempool activity
        ], dtype=np.float32)

        return features

    def get_stats(self) -> dict:
        stats = super().get_stats()
        stats["type"] = "slippage_predictor"
        stats["input_dim"] = SLIPPAGE_FEATURE_DIM
        stats["loss_fn"] = "HuberLoss(delta=50)"
        stats["description"] = "Predicts actual slippage in basis points"
        return stats
