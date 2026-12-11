
import numpy as np
from brain_ml.models.base import BaseModel
from brain_ml.utils.features import timing_features, TIMING_FEATURE_DIM


class TimingModel(BaseModel):

    def __init__(self, buffer_capacity: int = 5000, **kwargs):
        super().__init__(
            name="timing_model",
            input_dim=TIMING_FEATURE_DIM,
            output_dim=3,
            hidden_sizes=[32, 16],
            learning_rate=0.001,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )

    def learn_from_opportunity(
        self,
        chain: str,
        hour_utc: int,
        is_real: bool,
        spread_pct: float = 0.0,
    ) -> None:
        features = timing_features(hour_utc, chain)

        quality = 0.7 if is_real else 0.2
        density = 0.8 if is_real else 0.3

        target = np.array([quality, density, 0.5], dtype=np.float32)

        self.add_experience(
            features=features,
            target=target,
            weight=1.0,
            category="opportunity",
        )

    def learn_from_trade(
        self,
        chain: str,
        hour_utc: int,
        success: bool,
        profit_usd: float,
    ) -> None:
        features = timing_features(hour_utc, chain)

        if success and profit_usd > 0:
            quality = 0.9
            success_rate = 1.0
        elif success:
            quality = 0.5
            success_rate = 0.7
        else:
            quality = 0.2
            success_rate = 0.0

        target = np.array([quality, 0.5, success_rate], dtype=np.float32)

        weight = 3.0 if success else 2.0

        self.add_experience(
            features=features,
            target=target,
            weight=weight,
            category="trade",
        )

    def get_hour_quality(self, chain: str, hour_utc: int) -> dict:
        features = timing_features(hour_utc, chain)
        raw = self.predict(features)

        return {
            "hour_utc": hour_utc,
            "quality": float(np.clip(raw[0], 0.0, 1.0)),
            "opportunity_density": float(np.clip(raw[1], 0.0, 1.0)),
            "success_rate": float(np.clip(raw[2], 0.0, 1.0)),
        }

    def get_all_hours(self, chain: str) -> list:
        results = []
        for h in range(24):
            results.append(self.get_hour_quality(chain, h))
        return results

    def get_best_window(self, chain: str) -> dict:
        hours = self.get_all_hours(chain)

        best = max(hours, key=lambda x: x["quality"])
        worst = min(hours, key=lambda x: x["quality"])

        return {
            "best_hour": best["hour_utc"],
            "best_quality": best["quality"],
            "worst_hour": worst["hour_utc"],
            "worst_quality": worst["quality"],
            "hours": hours,
        }
