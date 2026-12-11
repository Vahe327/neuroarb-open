
import logging
from typing import Tuple

import numpy as np
import torch

from brain_ml.models.base import BaseModel, BaseMLP

logger = logging.getLogger("brain_ml")

GAS_FEATURE_DIM = 15

FEE_MULTIPLIER_MIN = 0.5
FEE_MULTIPLIER_MAX = 3.0


class GasOptimizerModel(BaseModel):

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="gas_optimizer",
            input_dim=GAS_FEATURE_DIM,
            output_dim=2,  # fee_multiplier + net_profit
            hidden_sizes=[64, 32],
            learning_rate=0.001,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )

    def _weighted_loss(
        self,
        output: torch.Tensor,
        target: torch.Tensor,
        weights: torch.Tensor,
    ) -> torch.Tensor:
        output = torch.nan_to_num(output)
        # Fee multiplier prediction (MSE)
        mult_loss = (output[:, 0] - target[:, 0]) ** 2

        profit_loss = torch.nn.functional.huber_loss(
            output[:, 1], target[:, 1], reduction="none", delta=10.0,
        )

        combined = 0.5 * mult_loss + 0.5 * profit_loss
        weighted = combined * weights
        return weighted.mean()

    def learn_from_trade(
        self,
        features: np.ndarray,
        actual_gas_paid: float,
        actual_profit: float,
        median_gas: float,
    ) -> None:
        if features.shape[0] != GAS_FEATURE_DIM:
            logger.warning(
                "gas_optimizer: expected %d features, got %d",
                GAS_FEATURE_DIM, features.shape[0],
            )
            return

        if median_gas > 0:
            actual_multiplier = actual_gas_paid / median_gas
        else:
            actual_multiplier = 1.0

        net_profit = actual_profit - actual_gas_paid

        if net_profit > 0:
            optimal_multiplier = actual_multiplier
            weight = 1.5
        else:
            optimal_multiplier = max(FEE_MULTIPLIER_MIN, actual_multiplier * 0.7)
            weight = 2.0

        if actual_multiplier > 2.0 and net_profit < actual_gas_paid:
            optimal_multiplier = 1.0
            weight = 2.5

        optimal_multiplier = max(FEE_MULTIPLIER_MIN, min(FEE_MULTIPLIER_MAX, optimal_multiplier))

        target = np.array([optimal_multiplier, net_profit], dtype=np.float32)

        self.add_experience(
            features=features,
            target=target,
            weight=weight,
            category="gas_trade",
        )

        logger.debug(
            "gas_optimizer: learned trade gas=$%.2f, profit=$%.2f, net=$%.2f, mult=%.2f",
            actual_gas_paid, actual_profit, net_profit, optimal_multiplier,
        )

    def predict_optimal_fee(
        self,
        features: np.ndarray,
    ) -> Tuple[float, float]:
        if features.shape[0] != GAS_FEATURE_DIM:
            logger.warning(
                "gas_optimizer: predict expected %d features, got %d",
                GAS_FEATURE_DIM, features.shape[0],
            )
            return 1.0, 0.0

        raw = self.predict(features)

        raw_mult = float(raw[0])
        multiplier = FEE_MULTIPLIER_MIN + (FEE_MULTIPLIER_MAX - FEE_MULTIPLIER_MIN) * (
            1.0 / (1.0 + np.exp(-raw_mult))
        )

        net_profit = float(raw[1])

        return multiplier, net_profit

    @staticmethod
    def extract_gas_features(
        base_fee_gwei: float,
        median_gas_usd: float,
        block_fullness_pct: float,
        spread_pct: float,
        pool_reserve_usd: float,
        chain_id: int,
        hour_utc: int,
        pending_tx_count: int,
        trade_amount_usd: float,
        expected_profit_usd: float,
        gas_price_percentile: float,
        recent_gas_trend: float,
        is_priority_opp: bool,
        competitor_count: int,
        block_time_sec: float,
    ) -> np.ndarray:
        features = np.array([
            min(base_fee_gwei / 100.0, 10.0),           # 0: base fee
            min(median_gas_usd / 10.0, 10.0),           # 1: median gas cost
            block_fullness_pct / 100.0,                   # 2: block fullness
            min(spread_pct / 5.0, 5.0),                  # 3: spread
            np.log1p(pool_reserve_usd) / 25.0,          # 4: log reserves
            float(chain_id % 100) / 100.0,               # 5: chain
            float(hour_utc) / 24.0,                      # 6: time of day
            min(pending_tx_count / 1000.0, 10.0),        # 7: mempool
            min(trade_amount_usd / 10000.0, 10.0),       # 8: trade size
            min(expected_profit_usd / 50.0, 10.0),       # 9: expected profit
            gas_price_percentile / 100.0,                 # 10: gas percentile
            max(-1.0, min(1.0, recent_gas_trend)),       # 11: gas trend
            float(is_priority_opp),                       # 12: priority flag
            min(competitor_count / 10.0, 5.0),           # 13: competition
            min(block_time_sec / 30.0, 5.0),             # 14: block time
        ], dtype=np.float32)

        return features

    def get_stats(self) -> dict:
        stats = super().get_stats()
        stats["type"] = "gas_optimizer"
        stats["input_dim"] = GAS_FEATURE_DIM
        stats["output_heads"] = [
            f"fee_multiplier [{FEE_MULTIPLIER_MIN}, {FEE_MULTIPLIER_MAX}]",
            "net_profit (regression)",
        ]
        stats["description"] = "Optimize gas/fee for maximum net profit"
        return stats
