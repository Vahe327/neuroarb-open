"""
NEUROARB Contract Executor -- Route Optimizer
Determines optimal flash loan / trade amount for an arbitrage opportunity.

For constant-product AMM (x * y = k):
  optimal_amount = spread * liquidity / 2
  (maximises profit at the midpoint of the spread curve)

Brain ML predictions override the formula when confidence > 0.7.
"""

import logging
import math
from dataclasses import dataclass
from typing import Optional

logger = logging.getLogger("contract_executor")

# Limits
_MIN_TRADE_USD = 1_000.0       # $1K minimum (not worth gas below this)
_MAX_TRADE_USD = 500_000.0     # $500K cap
_MAX_POOL_FRACTION = 0.03      # Never more than 3% of smaller pool liquidity
_BRAIN_CONFIDENCE_THRESHOLD = 0.7


@dataclass
class OpportunityInfo:
    """Minimal opportunity data needed for route optimization."""
    spread_pct: float          # price spread between DEXes, e.g. 1.5 for 1.5%
    liquidity_a_usd: float     # USD liquidity of pool A (buy side)
    liquidity_b_usd: float     # USD liquidity of pool B (sell side)
    token_decimals: int        # decimals of the traded token
    token_price_usd: float     # current USD price of the token
    chain: str                 # chain name for logging


@dataclass
class BrainPrediction:
    """Brain ML prediction for this opportunity."""
    confidence: float                   # 0..1
    predicted_profit_usd: float         # expected profit in USD
    recommended_amount_usd: float       # brain's recommended trade size in USD
    should_execute: bool


@dataclass
class OptimizedRoute:
    """Result of route optimization."""
    amount_token_units: int     # amount in smallest token unit (wei/nano/lamports)
    amount_usd: float           # equivalent in USD
    source: str                 # "formula" or "brain"
    expected_profit_usd: float  # estimated profit


class RouteOptimizer:
    """
    Calculates the optimal trade amount for an arbitrage opportunity.

    Uses constant-product AMM math by default, with ML override
    when the brain is confident enough.
    """

    def __init__(
        self,
        min_trade_usd: float = _MIN_TRADE_USD,
        max_trade_usd: float = _MAX_TRADE_USD,
        max_pool_fraction: float = _MAX_POOL_FRACTION,
        brain_confidence_threshold: float = _BRAIN_CONFIDENCE_THRESHOLD,
    ):
        self._min_trade_usd = min_trade_usd
        self._max_trade_usd = max_trade_usd
        self._max_pool_fraction = max_pool_fraction
        self._brain_confidence_threshold = brain_confidence_threshold

    def optimize(
        self,
        opportunity: OpportunityInfo,
        brain_prediction: Optional[BrainPrediction] = None,
    ) -> Optional[OptimizedRoute]:
        """
        Determine the optimal trade amount.

        Returns None if the opportunity is not worth executing
        (e.g. spread too small, liquidity too low).
        """
        if opportunity.spread_pct <= 0.0:
            logger.debug(
                "Skipping opportunity with non-positive spread",
                extra={"chain": opportunity.chain, "spread_pct": opportunity.spread_pct},
            )
            return None

        if opportunity.token_price_usd <= 0.0:
            logger.warning(
                "Cannot optimize: token price is zero or negative",
                extra={"chain": opportunity.chain},
            )
            return None

        smaller_pool_usd = min(opportunity.liquidity_a_usd, opportunity.liquidity_b_usd)
        if smaller_pool_usd <= 0.0:
            logger.debug(
                "Skipping opportunity with zero liquidity",
                extra={"chain": opportunity.chain},
            )
            return None

        # Pool fraction cap
        max_by_pool = smaller_pool_usd * self._max_pool_fraction

        # Brain override
        if (
            brain_prediction is not None
            and brain_prediction.confidence >= self._brain_confidence_threshold
            and brain_prediction.should_execute
            and brain_prediction.recommended_amount_usd > 0.0
        ):
            amount_usd = brain_prediction.recommended_amount_usd
            source = "brain"
            expected_profit = brain_prediction.predicted_profit_usd
        else:
            # Constant-product formula
            # For spread s and liquidity L, optimal = s * L / 2
            spread_fraction = opportunity.spread_pct / 100.0
            amount_usd = spread_fraction * smaller_pool_usd / 2.0
            source = "formula"
            # Rough profit estimate: amount * spread - fees (~0.6% for 2 swaps)
            swap_fee_pct = 0.6  # 2 x 0.3% typical
            expected_profit = amount_usd * (spread_fraction - swap_fee_pct / 100.0)

        # Apply limits
        amount_usd = max(amount_usd, self._min_trade_usd)
        amount_usd = min(amount_usd, self._max_trade_usd)
        amount_usd = min(amount_usd, max_by_pool)

        # After clamping to min, re-check that we are still under pool cap
        if amount_usd > max_by_pool:
            logger.debug(
                "Trade amount exceeds pool fraction cap after applying minimum",
                extra={
                    "chain": opportunity.chain,
                    "amount_usd": amount_usd,
                    "max_by_pool": max_by_pool,
                },
            )
            return None

        # Convert to token smallest units
        tokens_float = amount_usd / opportunity.token_price_usd
        amount_token_units = int(tokens_float * (10 ** opportunity.token_decimals))

        if amount_token_units <= 0:
            logger.warning(
                "Computed zero token units",
                extra={
                    "chain": opportunity.chain,
                    "amount_usd": amount_usd,
                    "token_price": opportunity.token_price_usd,
                },
            )
            return None

        result = OptimizedRoute(
            amount_token_units=amount_token_units,
            amount_usd=amount_usd,
            source=source,
            expected_profit_usd=expected_profit,
        )

        logger.info(
            "Route optimized",
            extra={
                "chain": opportunity.chain,
                "amount_usd": round(amount_usd, 2),
                "amount_units": amount_token_units,
                "source": source,
                "spread_pct": opportunity.spread_pct,
                "expected_profit": round(expected_profit, 2),
            },
        )

        return result

    def estimate_slippage_pct(
        self,
        amount_usd: float,
        pool_liquidity_usd: float,
    ) -> float:
        """
        Estimate slippage for a given trade size against a pool.
        Uses constant-product approximation: slippage ~ amount / liquidity.
        """
        if pool_liquidity_usd <= 0.0:
            return 100.0  # infinite slippage
        return (amount_usd / pool_liquidity_usd) * 100.0
