
import logging
from typing import Optional

import numpy as np
import torch

from brain_ml.models.base import BaseModel, BaseMLP

logger = logging.getLogger("brain_ml")

PROFIT_FEATURE_DIM = 30


class ProfitEstimatorModel(BaseModel):

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="profit_estimator",
            input_dim=PROFIT_FEATURE_DIM,
            output_dim=1,
            hidden_sizes=[128, 64, 32],
            learning_rate=0.001,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )
        self._huber_loss = torch.nn.HuberLoss(delta=20.0)

    def _weighted_loss(
        self,
        output: torch.Tensor,
        target: torch.Tensor,
        weights: torch.Tensor,
    ) -> torch.Tensor:
        output = torch.nan_to_num(output)
        loss_per_sample = torch.nn.functional.huber_loss(
            output.squeeze(-1), target.squeeze(-1), reduction="none", delta=20.0,
        )
        weighted = loss_per_sample * weights
        return weighted.mean()

    def learn_from_trade(
        self,
        features: np.ndarray,
        actual_profit_usd: float,
    ) -> None:
        if features.shape[0] != PROFIT_FEATURE_DIM:
            logger.warning(
                "profit_estimator: expected %d features, got %d",
                PROFIT_FEATURE_DIM, features.shape[0],
            )
            return

        abs_profit = abs(actual_profit_usd)
        if abs_profit > 50.0:
            weight = 3.0
            category = "high_impact"
        elif abs_profit > 10.0:
            weight = 2.0
            category = "medium_impact"
        else:
            weight = 1.0
            category = "low_impact"

        if actual_profit_usd < 0:
            weight *= 1.5
            category = f"loss_{category}"

        self.add_experience(
            features=features,
            target=np.array([actual_profit_usd], dtype=np.float32),
            weight=weight,
            category=category,
        )

        logger.debug(
            "profit_estimator: learned trade profit=$%.2f, weight=%.1f",
            actual_profit_usd, weight,
        )

    def predict_profit(self, features: np.ndarray) -> float:
        if features.shape[0] != PROFIT_FEATURE_DIM:
            logger.warning(
                "profit_estimator: predict expected %d features, got %d",
                PROFIT_FEATURE_DIM, features.shape[0],
            )
            return 0.0

        raw = self.predict(features)
        return float(raw[0])

    @staticmethod
    def build_combined_features(
        opp_features: np.ndarray,
        slippage_pred_bps: float,
        health_score: float,
        timing_confidence: float,
        gas_cost_usd: float,
        spread_pct: float = 0.0,
        liquidity_usd: float = 0.0,
        volume_24h_usd: float = 0.0,
        pool_age_days: float = 0.0,
        success_rate_1d: float = 0.5,
        avg_profit_1d: float = 0.0,
        trade_count_1d: int = 0,
        chain_id: int = 0,
        dex_id: int = 0,
        hour_utc: int = 0,
    ) -> np.ndarray:
        combined = np.zeros(PROFIT_FEATURE_DIM, dtype=np.float32)

        n_opp = min(len(opp_features), 15)
        combined[:n_opp] = opp_features[:n_opp]

        combined[15] = slippage_pred_bps / 100.0         # normalized slippage
        combined[16] = health_score                       # 0-1
        combined[17] = timing_confidence                  # 0-1
        combined[18] = min(gas_cost_usd / 50.0, 5.0)    # normalized gas
        combined[19] = min(spread_pct / 10.0, 5.0)      # normalized spread

        combined[20] = np.log1p(liquidity_usd) / 25.0    # log liquidity
        combined[21] = np.log1p(volume_24h_usd) / 25.0   # log volume
        combined[22] = min(pool_age_days / 365.0, 5.0)   # pool maturity
        combined[23] = success_rate_1d                     # historical success
        combined[24] = avg_profit_1d / 50.0               # normalized avg profit

        combined[25] = min(trade_count_1d / 100.0, 10.0) # trade activity
        combined[26] = float(chain_id % 100) / 100.0     # chain encoding
        combined[27] = float(dex_id % 50) / 50.0         # dex encoding
        combined[28] = float(hour_utc) / 24.0            # time of day
        combined[29] = 1.0 if gas_cost_usd < spread_pct * liquidity_usd / 10000.0 else 0.0  # gas feasibility

        return combined

    def get_stats(self) -> dict:
        stats = super().get_stats()
        stats["type"] = "profit_estimator"
        stats["input_dim"] = PROFIT_FEATURE_DIM
        stats["loss_fn"] = "HuberLoss(delta=20)"
        stats["description"] = "Realistic profit estimate including all costs"
        return stats
