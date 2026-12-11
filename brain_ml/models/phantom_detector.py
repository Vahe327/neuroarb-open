
import numpy as np
from brain_ml.models.base import BaseModel
from brain_ml.utils.features import opportunity_features, OPPORTUNITY_FEATURE_DIM


class PhantomDetector(BaseModel):

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="phantom_detector",
            input_dim=OPPORTUNITY_FEATURE_DIM,
            output_dim=1,
            hidden_sizes=[64, 32, 16],
            learning_rate=0.001,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )

    def learn_from_expiry(
        self,
        chain: str,
        opp_type: str,
        spread_pct: float,
        estimated_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        hour_utc: int,
        detection_count: int,
        duration_ms: int,
        tokens: list = None,
        dexes: list = None,
        was_executed: bool = False,
    ) -> None:
        features = opportunity_features(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
            detection_count=detection_count, duration_ms=duration_ms,
            tokens=tokens, dexes=dexes,
        )

        phantom_score = 0.0

        if duration_ms > 300_000 and spread_pct > 10.0:
            phantom_score += 0.4
        elif duration_ms > 600_000:
            phantom_score += 0.3

        if detection_count > 10:
            phantom_score += 0.3
        elif detection_count > 5:
            phantom_score += 0.15

        if liquidity_usd < 5000 and spread_pct > 5.0:
            phantom_score += 0.2

        if dexes and len(dexes) <= 1:
            phantom_score += 0.1

        if was_executed:
            phantom_score = max(0.0, phantom_score - 0.5)

        target = max(0.0, min(1.0, phantom_score))

        weight = min(1.0 + duration_ms / 300_000.0, 3.0)

        self.add_experience(
            features=features,
            target=np.array([target], dtype=np.float32),
            weight=weight,
            category="expiry",
        )

    def learn_from_trade(
        self,
        chain: str,
        opp_type: str,
        spread_pct: float,
        estimated_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        hour_utc: int,
        detection_count: int,
        duration_ms: int,
        tokens: list = None,
        dexes: list = None,
        success: bool = True,
        actual_profit_usd: float = 0.0,
    ) -> None:
        features = opportunity_features(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
            detection_count=detection_count, duration_ms=duration_ms,
            tokens=tokens, dexes=dexes,
        )

        if success and actual_profit_usd > 0:
            target = 0.0
            weight = 3.0
        elif success and actual_profit_usd <= 0:
            target = 0.3
            weight = 2.0
        else:
            target = 0.6
            weight = 2.0

        self.add_experience(
            features=features,
            target=np.array([target], dtype=np.float32),
            weight=weight,
            category="trade",
        )

    def learn_from_simulation(
        self,
        chain: str,
        opp_type: str,
        spread_pct: float,
        estimated_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        hour_utc: int,
        detection_count: int,
        duration_ms: int,
        tokens: list = None,
        dexes: list = None,
        sim_success: bool = True,
        sim_profit_usd: float = 0.0,
    ) -> None:
        features = opportunity_features(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
            detection_count=detection_count, duration_ms=duration_ms,
            tokens=tokens, dexes=dexes,
        )

        if sim_success and sim_profit_usd > 0:
            target = 0.1
        elif not sim_success:
            target = 0.7
        else:
            target = 0.4

        self.add_experience(
            features=features,
            target=np.array([target], dtype=np.float32),
            weight=1.5,
            category="simulation",
        )

    def is_phantom(
        self,
        chain: str,
        opp_type: str,
        spread_pct: float,
        estimated_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        hour_utc: int,
        detection_count: int,
        duration_ms: int,
        tokens: list = None,
        dexes: list = None,
    ) -> tuple:
        features = opportunity_features(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
            detection_count=detection_count, duration_ms=duration_ms,
            tokens=tokens, dexes=dexes,
        )
        raw = self.predict(features)
        prob = float(np.clip(raw[0], 0.0, 1.0))

        reasons = []
        if duration_ms > 300_000:
            reasons.append(f"long-lived ({duration_ms/1000:.0f}s)")
        if detection_count > 10:
            reasons.append(f"re-detected {detection_count}x")
        if spread_pct > 10.0 and liquidity_usd < 5000:
            reasons.append(f"high spread {spread_pct:.1f}% + low liquidity ${liquidity_usd:.0f}")
        if not reasons:
            reasons.append("model prediction")

        reason = "; ".join(reasons) if prob > 0.5 else "likely real opportunity"

        return prob > 0.7, prob, reason
