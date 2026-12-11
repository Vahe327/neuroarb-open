"""
NEUROARB Brain ML — Slippage Model
Estimate slippage from pool reserves and trade size.

Three estimation methods:
1. V2 formula-based (constant product AMM)
2. V3 concentrated liquidity approximation
3. Historical median from feature store (if available)
"""

import logging
from typing import Optional

logger = logging.getLogger("brain_ml")


class SlippageModel:
    """
    Estimates expected slippage in basis points (bps) for different pool types.

    Uses AMM math to calculate price impact:
    - V2: constant product formula x * y = k
    - V3: concentrated liquidity approximation
    - Historical: median slippage from similar-sized swaps

    Thread-safe (stateless calculations, no shared mutable state).
    """

    def estimate_v2_slippage(
        self,
        amount_in: float,
        reserve_in: float,
        reserve_out: float,
        fee_bps: int = 30,
    ) -> float:
        """
        Estimate slippage for a Uniswap V2-style constant product pool.

        Price impact = how much the effective price deviates from the spot price.
        For constant product: price_impact ~ amount_in / reserve_in (first order).

        Args:
            amount_in: Trade amount in input token units.
            reserve_in: Pool reserve of the input token.
            reserve_out: Pool reserve of the output token.
            fee_bps: Pool fee in basis points (default 30 = 0.3%).

        Returns:
            Estimated slippage in basis points.
        """
        if reserve_in <= 0 or reserve_out <= 0 or amount_in <= 0:
            logger.warning(
                "slippage_model: invalid v2 params amount_in=%.4f reserve_in=%.4f reserve_out=%.4f",
                amount_in, reserve_in, reserve_out,
            )
            return 0.0

        # Price impact in bps: first-order approximation
        price_impact_bps = (amount_in / reserve_in) * 10000.0

        # Adjust for fee: the fee effectively increases the slippage the trader experiences
        fee_factor = 1.0 + fee_bps / 10000.0
        actual_bps = price_impact_bps * fee_factor

        return actual_bps

    def estimate_v3_slippage(
        self,
        amount_in: float,
        liquidity: float,
        tick_spacing: int,
    ) -> float:
        """
        Estimate slippage for a Uniswap V3-style concentrated liquidity pool.

        Simplified model: slippage is inversely proportional to available liquidity
        and tick spacing (wider ticks = more slippage per unit).

        Args:
            amount_in: Trade amount in token units.
            liquidity: Available liquidity in the active tick range.
            tick_spacing: Tick spacing of the pool (1, 10, 60, 200).

        Returns:
            Estimated slippage in basis points.
        """
        if liquidity <= 0 or tick_spacing <= 0 or amount_in <= 0:
            logger.warning(
                "slippage_model: invalid v3 params amount_in=%.4f liquidity=%.4f tick_spacing=%d",
                amount_in, liquidity, tick_spacing,
            )
            return 0.0

        # Simplified: bps proportional to amount relative to liquidity * tick range
        bps = (amount_in / (liquidity * tick_spacing)) * 10000.0
        return bps

    def estimate_from_historical(
        self,
        pool_address: str,
        amount_in: float,
        feature_store=None,
    ) -> float:
        """
        Estimate slippage from historical swap data for similar trade sizes.

        If a feature store is available with recent swap records, finds swaps
        of similar size and returns the median observed slippage.
        Falls back to a conservative formula-based estimate if no data.

        Args:
            pool_address: The pool contract address.
            amount_in: Trade amount.
            feature_store: Optional feature store with historical swap data.
                Expected interface: feature_store.get_recent_slippages(pool_address, amount_in)
                returns list of float (slippage in bps).

        Returns:
            Estimated slippage in basis points.
        """
        if feature_store is not None:
            try:
                slippages = feature_store.get_recent_slippages(pool_address, amount_in)
                if slippages and len(slippages) > 0:
                    sorted_slippages = sorted(slippages)
                    mid = len(sorted_slippages) // 2
                    if len(sorted_slippages) % 2 == 0:
                        median = (sorted_slippages[mid - 1] + sorted_slippages[mid]) / 2.0
                    else:
                        median = sorted_slippages[mid]
                    logger.debug(
                        "slippage_model: historical estimate for %s amount=%.2f median=%.1f bps (%d samples)",
                        pool_address, amount_in, median, len(sorted_slippages),
                    )
                    return median
            except Exception as e:
                logger.warning(
                    "slippage_model: failed to get historical data for %s: %s",
                    pool_address, e,
                )

        # Fallback: conservative estimate assuming typical V2 pool with $100K reserves
        # This is a rough heuristic; real data is always preferable.
        fallback_reserve = 100_000.0
        fallback_bps = (amount_in / fallback_reserve) * 10000.0
        return max(fallback_bps, 5.0)  # minimum 5 bps
