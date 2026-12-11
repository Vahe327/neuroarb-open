"""
NEUROARB Brain ML — Trade Simulator
Simulate trades before execution to verify profitability.

Supports:
- Uniswap V2-style constant product swaps
- Uniswap V3-style concentrated liquidity swaps
- Full multi-step arbitrage route simulation
- Convenience method for standard opportunity dicts

All math uses float (ML/simulation code, not on-chain accounting).
"""

import logging
from dataclasses import dataclass, field
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml")


@dataclass
class SimResult:
    """Result of a single swap simulation step."""
    amount_out: float
    price_impact: float  # as a fraction (0.01 = 1%)
    effective_price: float  # actual price received (amount_out / amount_in)


@dataclass
class FullSimResult:
    """Result of a full multi-step arbitrage simulation."""
    net_profit: float  # final amount minus initial amount minus gas
    total_gas: float  # total gas cost in USD
    viable: bool  # True if net_profit > 0
    steps_detail: List[dict] = field(default_factory=list)


class TradeSimulator:
    """
    Simulates swap executions to estimate profitability before sending real transactions.

    Thread-safe (stateless calculations, no shared mutable state).
    """

    def simulate_v2_swap(
        self,
        reserve_in: float,
        reserve_out: float,
        amount_in: float,
        fee_bps: int = 30,
    ) -> SimResult:
        """
        Simulate a Uniswap V2-style constant product swap.

        Formula:
            amount_in_with_fee = amount_in * (10000 - fee_bps) / 10000
            amount_out = reserve_out * amount_in_with_fee / (reserve_in + amount_in_with_fee)

        Args:
            reserve_in: Pool reserve of input token.
            reserve_out: Pool reserve of output token.
            amount_in: Amount of input token to swap.
            fee_bps: Pool fee in basis points (default 30 = 0.3%).

        Returns:
            SimResult with amount_out, price_impact, effective_price.
        """
        if reserve_in <= 0 or reserve_out <= 0 or amount_in <= 0:
            logger.warning(
                "simulator: invalid v2 swap params reserve_in=%.4f reserve_out=%.4f amount_in=%.4f",
                reserve_in, reserve_out, amount_in,
            )
            return SimResult(amount_out=0.0, price_impact=1.0, effective_price=0.0)

        # Apply fee
        amount_in_with_fee = amount_in * (10000 - fee_bps) / 10000.0

        # Constant product formula
        amount_out = (reserve_out * amount_in_with_fee) / (reserve_in + amount_in_with_fee)

        # Spot price before swap (no impact)
        spot_price = reserve_out / reserve_in

        # Effective price (what the trader actually gets)
        effective_price = amount_out / amount_in if amount_in > 0 else 0.0

        # Price impact: deviation from spot price (0.0 = no impact, 1.0 = 100% impact)
        if spot_price > 0:
            price_impact = 1.0 - (effective_price / spot_price)
        else:
            price_impact = 1.0

        # Clamp price_impact to [0, 1]
        price_impact = max(0.0, min(1.0, price_impact))

        return SimResult(
            amount_out=amount_out,
            price_impact=price_impact,
            effective_price=effective_price,
        )

    def simulate_v3_swap(
        self,
        sqrt_price_x96: int,
        liquidity: int,
        amount_in: float,
        fee_tier: int,
    ) -> SimResult:
        """
        Simulate a Uniswap V3-style concentrated liquidity swap (simplified).

        Uses the sqrt price to compute the expected output.
        This is a simplified model — real V3 swaps cross ticks, which changes
        the available liquidity at each price level.

        Formula:
            price = (sqrt_price_x96 / 2^96)^2
            output = amount_in * price * (10000 - fee_tier) / 10000
            price_impact estimated from liquidity depth

        Args:
            sqrt_price_x96: The pool's sqrt price in Q64.96 format.
            liquidity: Active liquidity in the current tick range.
            amount_in: Amount of input token to swap.
            fee_tier: Fee tier in basis points (e.g. 5, 30, 100, 500).

        Returns:
            SimResult with amount_out, price_impact, effective_price.
        """
        if sqrt_price_x96 <= 0 or liquidity <= 0 or amount_in <= 0:
            logger.warning(
                "simulator: invalid v3 swap params sqrt_price=%.4f liquidity=%d amount_in=%.4f",
                float(sqrt_price_x96), liquidity, amount_in,
            )
            return SimResult(amount_out=0.0, price_impact=1.0, effective_price=0.0)

        # Compute price from sqrtPriceX96
        sqrt_price = sqrt_price_x96 / (2 ** 96)
        price = sqrt_price * sqrt_price

        # Apply fee
        fee_multiplier = (10000 - fee_tier) / 10000.0
        amount_out = amount_in * price * fee_multiplier

        # Effective price
        effective_price = amount_out / amount_in if amount_in > 0 else 0.0

        # Simplified price impact from liquidity depth
        # Higher liquidity = lower impact for same trade size
        if liquidity > 0:
            price_impact = amount_in / (float(liquidity) + amount_in)
        else:
            price_impact = 1.0

        price_impact = max(0.0, min(1.0, price_impact))

        return SimResult(
            amount_out=amount_out,
            price_impact=price_impact,
            effective_price=effective_price,
        )

    def simulate_full_arb(
        self,
        route: List[dict],
        amount_in: float,
        gas_prices: Dict[str, float],
    ) -> FullSimResult:
        """
        Simulate a full multi-step arbitrage route.

        Chains all swap steps together: output of step N becomes input of step N+1.
        Deducts gas cost at the end to compute net profit.

        Args:
            route: List of swap steps. Each step is a dict:
                {
                    "pool_type": "v2" or "v3",
                    "reserves": (reserve_in, reserve_out),  # for V2
                    "sqrt_price_x96": int,                  # for V3
                    "liquidity": int,                       # for V3
                    "fee_bps": int,
                    "chain": str,
                }
            amount_in: Initial amount to swap.
            gas_prices: Dict mapping chain name to gas cost in USD for one swap.
                Example: {"arb": 0.15, "bsc": 0.10}

        Returns:
            FullSimResult with net_profit, total_gas, viable, steps_detail.
        """
        if not route or amount_in <= 0:
            logger.warning("simulator: empty route or zero amount_in")
            return FullSimResult(net_profit=0.0, total_gas=0.0, viable=False, steps_detail=[])

        current_amount = amount_in
        total_gas = 0.0
        steps_detail = []

        for i, step in enumerate(route):
            pool_type = step.get("pool_type", "v2")
            fee_bps = step.get("fee_bps", 30)
            chain = step.get("chain", "unknown")

            try:
                if pool_type == "v2":
                    reserves = step.get("reserves", (0, 0))
                    if len(reserves) < 2:
                        logger.warning("simulator: step %d missing reserves", i)
                        return FullSimResult(
                            net_profit=0.0, total_gas=total_gas,
                            viable=False, steps_detail=steps_detail,
                        )
                    sim = self.simulate_v2_swap(
                        reserve_in=reserves[0],
                        reserve_out=reserves[1],
                        amount_in=current_amount,
                        fee_bps=fee_bps,
                    )
                elif pool_type == "v3":
                    sqrt_price = step.get("sqrt_price_x96", 0)
                    liquidity = step.get("liquidity", 0)
                    sim = self.simulate_v3_swap(
                        sqrt_price_x96=sqrt_price,
                        liquidity=liquidity,
                        amount_in=current_amount,
                        fee_tier=fee_bps,
                    )
                else:
                    logger.warning("simulator: unknown pool_type '%s' at step %d", pool_type, i)
                    return FullSimResult(
                        net_profit=0.0, total_gas=total_gas,
                        viable=False, steps_detail=steps_detail,
                    )

                # Accumulate gas for this chain
                chain_gas = gas_prices.get(chain, 0.0)
                total_gas += chain_gas

                step_detail = {
                    "step": i,
                    "pool_type": pool_type,
                    "chain": chain,
                    "amount_in": current_amount,
                    "amount_out": sim.amount_out,
                    "price_impact": sim.price_impact,
                    "effective_price": sim.effective_price,
                    "gas_usd": chain_gas,
                }
                steps_detail.append(step_detail)

                # Output becomes input for next step
                current_amount = sim.amount_out

                if current_amount <= 0:
                    logger.debug("simulator: step %d produced zero output, aborting route", i)
                    return FullSimResult(
                        net_profit=-amount_in, total_gas=total_gas,
                        viable=False, steps_detail=steps_detail,
                    )

            except Exception as e:
                logger.error("simulator: step %d failed: %s", i, e)
                return FullSimResult(
                    net_profit=0.0, total_gas=total_gas,
                    viable=False, steps_detail=steps_detail,
                )

        # Net profit = final output - initial input - total gas
        net_profit = current_amount - amount_in - total_gas
        viable = net_profit > 0

        return FullSimResult(
            net_profit=net_profit,
            total_gas=total_gas,
            viable=viable,
            steps_detail=steps_detail,
        )

    def simulate_arb_opportunity(self, opportunity: dict) -> dict:
        """
        Convenience method: simulate a standard opportunity dict.

        Builds a 2-step V2 route from the opportunity's reserve data.
        Estimates gas from the chain and gas_price_gwei fields.

        Args:
            opportunity: Standard opportunity dict with keys:
                chain, reserves_from_usd, reserves_to_usd, amount_usd,
                gas_price_gwei, spread_bps, etc.

        Returns:
            dict: {success: bool, net_profit: float, slippage: float, reason: str}
        """
        try:
            chain = opportunity.get("chain", "unknown")
            amount_usd = opportunity.get("amount_usd", 0.0)
            reserves_from = opportunity.get("reserves_from_usd", 0.0)
            reserves_to = opportunity.get("reserves_to_usd", 0.0)
            gas_gwei = opportunity.get("gas_price_gwei", 0.0)

            if amount_usd <= 0 or reserves_from <= 0 or reserves_to <= 0:
                return {
                    "success": False,
                    "net_profit": 0.0,
                    "slippage": 0.0,
                    "reason": "invalid opportunity data: zero amount or reserves",
                }

            # Estimate gas cost in USD (simplified: gas_gwei * avg_gas_units * eth_price / 1e9)
            # Rough estimate: 150K gas units, $3000 ETH price
            gas_usd_estimate = gas_gwei * 150_000 * 3000.0 / 1e9

            # Build a simple 2-step route (buy on pool_from, sell on pool_to)
            # Assume half reserves for each side of the pool pair
            route = [
                {
                    "pool_type": "v2",
                    "reserves": (reserves_from / 2.0, reserves_from / 2.0),
                    "fee_bps": 30,
                    "chain": chain,
                },
                {
                    "pool_type": "v2",
                    "reserves": (reserves_to / 2.0, reserves_to / 2.0),
                    "fee_bps": 30,
                    "chain": chain,
                },
            ]

            gas_prices = {chain: gas_usd_estimate}
            result = self.simulate_full_arb(route, amount_usd, gas_prices)

            # Calculate slippage as bps
            if amount_usd > 0 and result.steps_detail:
                # Slippage from first step
                first_impact = result.steps_detail[0].get("price_impact", 0.0)
                slippage_bps = first_impact * 10000.0
            else:
                slippage_bps = 0.0

            return {
                "success": result.viable,
                "net_profit": result.net_profit,
                "slippage": slippage_bps,
                "reason": "viable" if result.viable else f"not viable: net_profit=${result.net_profit:.4f}",
            }

        except Exception as e:
            logger.error("simulator: simulate_arb_opportunity failed: %s", e)
            return {
                "success": False,
                "net_profit": 0.0,
                "slippage": 0.0,
                "reason": f"simulation error: {e}",
            }
