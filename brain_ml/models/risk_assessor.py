
import numpy as np
from brain_ml.models.base import BaseModel
from brain_ml.utils.features import risk_features, RISK_FEATURE_DIM


class RiskAssessor(BaseModel):

    RISK_LEVELS = {
        (0.0, 0.25): "low",
        (0.25, 0.5): "medium",
        (0.5, 0.75): "high",
        (0.75, 1.0): "critical",
    }

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="risk_assessor",
            input_dim=RISK_FEATURE_DIM,
            output_dim=2,
            hidden_sizes=[64, 32, 16],
            learning_rate=0.001,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )
        self._amount_scale = 10000.0  # $10K → 1.0

    def learn_from_trade(
        self,
        chain: str,
        opp_type: str,
        amount_usd: float,
        spread_pct: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        safety_scores: list = None,
        has_honeypot: bool = False,
        buy_tax: float = 0.0,
        sell_tax: float = 0.0,
        success: bool = True,
        actual_profit_usd: float = 0.0,
    ) -> None:
        features = risk_features(
            chain=chain, opp_type=opp_type, amount_usd=amount_usd,
            spread_pct=spread_pct, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, safety_scores=safety_scores,
            has_honeypot=has_honeypot, buy_tax=buy_tax, sell_tax=sell_tax,
        )

        if success and actual_profit_usd > 0:
            risk = 0.1
            safe_amount = amount_usd * 2.0
        elif success and actual_profit_usd <= 0:
            risk = 0.4
            safe_amount = amount_usd * 0.5
        elif has_honeypot:
            risk = 1.0
            safe_amount = 0.0
        else:
            risk = 0.7
            safe_amount = amount_usd * 0.3

        target = np.array([
            risk,
            min(safe_amount / self._amount_scale, 1.0),
        ], dtype=np.float32)

        weight = 3.0 if not success else 1.5
        if has_honeypot:
            weight = 5.0

        self.add_experience(
            features=features,
            target=target,
            weight=weight,
            category="trade",
        )

    def learn_from_security_check(
        self,
        chain: str,
        opp_type: str,
        amount_usd: float,
        spread_pct: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        safety_scores: list = None,
        has_honeypot: bool = False,
        buy_tax: float = 0.0,
        sell_tax: float = 0.0,
    ) -> None:
        features = risk_features(
            chain=chain, opp_type=opp_type, amount_usd=amount_usd,
            spread_pct=spread_pct, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, safety_scores=safety_scores,
            has_honeypot=has_honeypot, buy_tax=buy_tax, sell_tax=sell_tax,
        )

        min_safety = min(safety_scores or [100])
        risk = 1.0 - (min_safety / 100.0)
        if has_honeypot:
            risk = 1.0
        risk += min(buy_tax / 50.0, 0.3)
        risk += min(sell_tax / 50.0, 0.3)
        risk = min(risk, 1.0)

        safe_amount = max(0.0, (1.0 - risk) * amount_usd)

        target = np.array([
            risk,
            min(safe_amount / self._amount_scale, 1.0),
        ], dtype=np.float32)

        self.add_experience(
            features=features,
            target=target,
            weight=1.0,
            category="security",
        )

    def assess_risk(
        self,
        chain: str,
        opp_type: str,
        amount_usd: float,
        spread_pct: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        safety_scores: list = None,
        has_honeypot: bool = False,
        buy_tax: float = 0.0,
        sell_tax: float = 0.0,
    ) -> dict:
        features = risk_features(
            chain=chain, opp_type=opp_type, amount_usd=amount_usd,
            spread_pct=spread_pct, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, safety_scores=safety_scores,
            has_honeypot=has_honeypot, buy_tax=buy_tax, sell_tax=sell_tax,
        )
        raw = self.predict(features)

        risk_score = float(np.clip(raw[0], 0.0, 1.0))
        max_safe = float(np.clip(raw[1], 0.0, 1.0)) * self._amount_scale

        # Determine risk level
        risk_level = "critical"
        for (lo, hi), level in self.RISK_LEVELS.items():
            if lo <= risk_score < hi:
                risk_level = level
                break

        # Generate warnings
        warnings = []
        if has_honeypot:
            warnings.append("HONEYPOT DETECTED — DO NOT TRADE")
        if safety_scores and min(safety_scores) < 50:
            warnings.append(f"Low token safety score: {min(safety_scores)}")
        if buy_tax > 10:
            warnings.append(f"High buy tax: {buy_tax:.1f}%")
        if sell_tax > 10:
            warnings.append(f"High sell tax: {sell_tax:.1f}%")
        if liquidity_usd < 5000:
            warnings.append(f"Low liquidity: ${liquidity_usd:.0f}")
        if amount_usd > liquidity_usd * 0.1:
            warnings.append("Position size >10% of pool liquidity")
        if risk_score > 0.7:
            warnings.append("Model predicts HIGH risk based on historical patterns")

        return {
            "risk_score": risk_score,
            "risk_level": risk_level,
            "warnings": warnings,
            "max_safe_amount_usd": max_safe,
        }
