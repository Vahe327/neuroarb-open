
import numpy as np
from brain_ml.models.base import BaseModel
from brain_ml.utils.features import chain_features, CHAIN_FEATURE_DIM


class ChainEvaluator(BaseModel):

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="chain_evaluator",
            input_dim=CHAIN_FEATURE_DIM,
            output_dim=1,
            hidden_sizes=[64, 32, 16],
            learning_rate=0.001,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )

    def learn_chain_performance(
        self,
        chain: str,
        total_opportunities: int,
        real_opportunities: int,
        phantom_opportunities: int,
        total_trades: int,
        successful_trades: int,
        total_profit_usd: float,
        avg_spread_pct: float,
        avg_duration_sec: float,
        hourly_distribution: list = None,
    ) -> None:
        features = chain_features(
            chain=chain,
            total_opportunities=total_opportunities,
            real_opportunities=real_opportunities,
            phantom_opportunities=phantom_opportunities,
            total_trades=total_trades,
            successful_trades=successful_trades,
            total_profit_usd=total_profit_usd,
            avg_spread_pct=avg_spread_pct,
            avg_duration_sec=avg_duration_sec,
            hourly_distribution=hourly_distribution,
        )

        if total_opportunities == 0:
            target = 0.1
        else:
            real_ratio = real_opportunities / max(total_opportunities, 1)
            success_ratio = successful_trades / max(total_trades, 1) if total_trades > 0 else 0.5
            profit_factor = min(total_profit_usd / max(float(total_trades), 1.0) / 10.0, 1.0) if total_trades > 0 else 0.0

            target = (
                0.4 * real_ratio +
                0.3 * success_ratio +         # 30% — success rate
                0.2 * profit_factor +
                0.1 * min(avg_duration_sec / 60.0, 1.0)
            )
            target = max(0.0, min(1.0, target))

        weight = min(float(total_opportunities) / 100.0, 2.0) + 0.5

        self.add_experience(
            features=features,
            target=np.array([target], dtype=np.float32),
            weight=weight,
            category="chain",
        )

    def evaluate_chain(
        self,
        chain: str,
        total_opportunities: int,
        real_opportunities: int,
        phantom_opportunities: int,
        total_trades: int,
        successful_trades: int,
        total_profit_usd: float,
        avg_spread_pct: float,
        avg_duration_sec: float,
        hourly_distribution: list = None,
    ) -> float:
        features = chain_features(
            chain=chain,
            total_opportunities=total_opportunities,
            real_opportunities=real_opportunities,
            phantom_opportunities=phantom_opportunities,
            total_trades=total_trades,
            successful_trades=successful_trades,
            total_profit_usd=total_profit_usd,
            avg_spread_pct=avg_spread_pct,
            avg_duration_sec=avg_duration_sec,
            hourly_distribution=hourly_distribution,
        )
        raw = self.predict(features)
        return float(np.clip(raw[0], 0.0, 1.0))
