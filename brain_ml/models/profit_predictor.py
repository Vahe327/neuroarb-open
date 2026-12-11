
import numpy as np
from brain_ml.models.base import BaseModel
from brain_ml.utils.features import opportunity_features, OPPORTUNITY_FEATURE_DIM


class ProfitPredictor(BaseModel):

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="profit_predictor",
            input_dim=OPPORTUNITY_FEATURE_DIM,
            output_dim=4,
            hidden_sizes=[64, 32, 16],
            learning_rate=0.0005,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )
        self._profit_scale = 100.0

    def learn_from_trade(
        self,
        chain: str,
        opp_type: str,
        spread_pct: float,
        estimated_profit_usd: float,
        actual_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        hour_utc: int,
        detection_count: int,
        duration_ms: int,
        tokens: list = None,
        dexes: list = None,
        success: bool = True,
    ) -> None:
        features = opportunity_features(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
            detection_count=detection_count, duration_ms=duration_ms,
            tokens=tokens, dexes=dexes,
        )

        norm_profit = actual_profit_usd / self._profit_scale
        norm_estimated = estimated_profit_usd / self._profit_scale

        if estimated_profit_usd > 0:
            ratio = actual_profit_usd / estimated_profit_usd
            confidence = max(0.0, min(1.0, 1.0 - abs(1.0 - ratio)))
        else:
            confidence = 0.1

        if not success:
            norm_profit = -abs(norm_estimated) * 0.1
            confidence = 0.3

        # Min/max = profit ± uncertainty
        uncertainty = abs(norm_estimated - norm_profit) + 0.1
        min_profit = norm_profit - uncertainty
        max_profit = norm_profit + uncertainty

        target = np.array([norm_profit, confidence, min_profit, max_profit], dtype=np.float32)

        weight = 3.0 if success else 2.0

        self.add_experience(
            features=features,
            target=target,
            weight=weight,
            category="trade",
        )

    def learn_from_simulation(
        self,
        chain: str,
        opp_type: str,
        spread_pct: float,
        estimated_profit_usd: float,
        simulated_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        hour_utc: int,
        detection_count: int,
        duration_ms: int,
        tokens: list = None,
        dexes: list = None,
        sim_success: bool = True,
    ) -> None:
        features = opportunity_features(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
            detection_count=detection_count, duration_ms=duration_ms,
            tokens=tokens, dexes=dexes,
        )

        if sim_success:
            norm_profit = simulated_profit_usd / self._profit_scale
            confidence = 0.5
        else:
            norm_profit = -0.1
            confidence = 0.3

        uncertainty = 0.3
        target = np.array([
            norm_profit,
            confidence,
            norm_profit - uncertainty,
            norm_profit + uncertainty,
        ], dtype=np.float32)

        self.add_experience(
            features=features,
            target=target,
            weight=1.0,
            category="simulation",
        )

    def predict_profit(
        self,
        chain: str,
        opp_type: str,
        spread_pct: float,
        estimated_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        hour_utc: int,
        detection_count: int = 1,
        duration_ms: int = 0,
        tokens: list = None,
        dexes: list = None,
    ) -> dict:
        features = opportunity_features(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
            detection_count=detection_count, duration_ms=duration_ms,
            tokens=tokens, dexes=dexes,
        )
        raw = self.predict(features)

        return {
            "predicted_profit_usd": float(raw[0]) * self._profit_scale,
            "confidence": float(np.clip(raw[1], 0.0, 1.0)),
            "min_profit_usd": float(raw[2]) * self._profit_scale,
            "max_profit_usd": float(raw[3]) * self._profit_scale,
        }
