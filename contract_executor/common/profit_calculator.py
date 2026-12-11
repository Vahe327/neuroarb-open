"""
NEUROARB Contract Executor -- Profit Calculator
Computes net profit in USD for arbitrage trades across EVM, TON, and Solana.

Accounts for:
- Flash loan fees (0 for Balancer, 0.3% for UniV2)
- DEX swap fees (per-router, typically 0.25-0.3%)
- Gas / compute / forward costs
- Estimated slippage

NOTE: This is ML / brain-side code. Per brain_ml convention, float is
acceptable here (not financial settlement precision).
"""

import logging
from dataclasses import dataclass, field
from typing import List, Optional

logger = logging.getLogger("contract_executor")


@dataclass
class SwapStep:
    """One leg of a multi-hop swap route."""
    dex_name: str
    token_in: str
    token_out: str
    amount_in_usd: float
    fee_bps: int = 30             # DEX fee in basis points
    estimated_slippage_bps: int = 0


@dataclass
class Route:
    """Full swap route (may have 1+ steps)."""
    steps: List[SwapStep] = field(default_factory=list)
    flash_loan_fee_bps: int = 0   # 0 for Balancer, 30 for UniV2 flash
    amount_usd: float = 0.0       # total input amount

    @property
    def total_swap_fee_bps(self) -> int:
        """Sum of all DEX fees across hops."""
        return sum(s.fee_bps for s in self.steps)

    @property
    def total_slippage_bps(self) -> int:
        """Sum of estimated slippage across hops."""
        return sum(s.estimated_slippage_bps for s in self.steps)


class ProfitCalculator:
    """
    Calculates net profit for arbitrage opportunities on different chains.

    All values in USD (float, ML-side code).
    Positive result = profitable trade.
    """

    def calculate_evm_profit(
        self,
        route: Route,
        gas_estimate: int,
        gas_price_gwei: float,
        native_price_usd: float,
    ) -> float:
        """
        Calculate net profit for an EVM-chain arbitrage.

        Args:
            route: The swap route with fee info.
            gas_estimate: Estimated gas units for the transaction.
            gas_price_gwei: Current gas price in gwei.
            native_price_usd: USD price of the chain's native token (ETH/BNB/MATIC).

        Returns:
            Net profit in USD. Negative means loss.
        """
        if route.amount_usd <= 0.0:
            logger.warning("EVM profit calc: route amount is zero")
            return -1.0

        if native_price_usd <= 0.0:
            logger.error("EVM profit calc: native token price is zero or negative")
            return -1.0

        # Gross spread revenue
        gross_usd = route.amount_usd

        # Flash loan cost
        flash_fee_usd = gross_usd * (route.flash_loan_fee_bps / 10_000.0)

        # DEX swap fees
        swap_fee_usd = gross_usd * (route.total_swap_fee_bps / 10_000.0)

        # Slippage cost estimate
        slippage_usd = gross_usd * (route.total_slippage_bps / 10_000.0)

        # Gas cost
        gas_cost_eth = gas_estimate * gas_price_gwei * 1e-9  # gwei to ETH
        gas_cost_usd = gas_cost_eth * native_price_usd

        # Net profit
        net = gross_usd - flash_fee_usd - swap_fee_usd - slippage_usd - gas_cost_usd

        logger.debug(
            "EVM profit calculated",
            extra={
                "gross_usd": round(gross_usd, 4),
                "flash_fee_usd": round(flash_fee_usd, 4),
                "swap_fee_usd": round(swap_fee_usd, 4),
                "slippage_usd": round(slippage_usd, 4),
                "gas_cost_usd": round(gas_cost_usd, 4),
                "net_usd": round(net, 4),
                "gas_estimate": gas_estimate,
                "gas_price_gwei": gas_price_gwei,
            },
        )

        return net

    def calculate_ton_profit(
        self,
        route: Route,
        forward_ton: float,
        ton_price_usd: float,
    ) -> float:
        """
        Calculate net profit for a TON-chain arbitrage.

        Args:
            route: The swap route with fee info.
            forward_ton: Total forward fees in TON (message fees + storage).
            ton_price_usd: USD price of TON.

        Returns:
            Net profit in USD.
        """
        if route.amount_usd <= 0.0:
            logger.warning("TON profit calc: route amount is zero")
            return -1.0

        if ton_price_usd <= 0.0:
            logger.error("TON profit calc: TON price is zero or negative")
            return -1.0

        gross_usd = route.amount_usd

        # No flash loans on TON
        # flash_fee = 0 (TON does not support Balancer-style flash loans)

        # DEX fees
        swap_fee_usd = gross_usd * (route.total_swap_fee_bps / 10_000.0)

        # Slippage
        slippage_usd = gross_usd * (route.total_slippage_bps / 10_000.0)

        # Forward / message fees
        forward_cost_usd = forward_ton * ton_price_usd

        net = gross_usd - swap_fee_usd - slippage_usd - forward_cost_usd

        logger.debug(
            "TON profit calculated",
            extra={
                "gross_usd": round(gross_usd, 4),
                "swap_fee_usd": round(swap_fee_usd, 4),
                "slippage_usd": round(slippage_usd, 4),
                "forward_cost_usd": round(forward_cost_usd, 4),
                "forward_ton": forward_ton,
                "net_usd": round(net, 4),
            },
        )

        return net

    def calculate_solana_profit(
        self,
        route: Route,
        compute_units: int,
        sol_price_usd: float,
        tip_lamports: int = 0,
    ) -> float:
        """
        Calculate net profit for a Solana arbitrage.

        Args:
            route: The swap route with fee info.
            compute_units: Estimated compute units consumed.
            sol_price_usd: USD price of SOL.
            tip_lamports: Jito/validator tip in lamports (for priority).

        Returns:
            Net profit in USD.
        """
        if route.amount_usd <= 0.0:
            logger.warning("Solana profit calc: route amount is zero")
            return -1.0

        if sol_price_usd <= 0.0:
            logger.error("Solana profit calc: SOL price is zero or negative")
            return -1.0

        gross_usd = route.amount_usd

        # DEX fees
        swap_fee_usd = gross_usd * (route.total_swap_fee_bps / 10_000.0)

        # Slippage
        slippage_usd = gross_usd * (route.total_slippage_bps / 10_000.0)

        # Compute cost
        # Solana base fee: 5000 lamports per signature
        # Priority fee: compute_units * micro_lamports_per_cu
        # Simplified: base fee is negligible; tip is the main cost
        base_fee_lamports = 5000  # per signature, typically 1 signature
        total_lamports = base_fee_lamports + tip_lamports

        # Also account for compute unit pricing (1 lamport per 1M CU as baseline)
        # Typical priority: ~1-10 micro-lamports per CU
        # We use a conservative 10 micro-lamports/CU
        compute_fee_lamports = int(compute_units * 10 / 1_000_000)
        total_lamports += compute_fee_lamports

        compute_cost_sol = total_lamports / 1e9  # lamports to SOL
        compute_cost_usd = compute_cost_sol * sol_price_usd

        net = gross_usd - swap_fee_usd - slippage_usd - compute_cost_usd

        logger.debug(
            "Solana profit calculated",
            extra={
                "gross_usd": round(gross_usd, 4),
                "swap_fee_usd": round(swap_fee_usd, 4),
                "slippage_usd": round(slippage_usd, 4),
                "compute_cost_usd": round(compute_cost_usd, 6),
                "compute_units": compute_units,
                "tip_lamports": tip_lamports,
                "net_usd": round(net, 4),
            },
        )

        return net

    def is_profitable(
        self,
        net_profit_usd: float,
        min_profit_usd: float = 5.0,
        gas_cost_usd: float = 0.0,
        max_gas_fraction: float = 0.5,
    ) -> bool:
        """
        Check whether a trade meets profitability thresholds.

        Args:
            net_profit_usd: Net profit after all fees.
            min_profit_usd: Minimum acceptable profit.
            gas_cost_usd: Gas/compute cost for the gas-fraction check.
            max_gas_fraction: Gas must be less than this fraction of profit.

        Returns:
            True if the trade is worth executing.
        """
        if net_profit_usd < min_profit_usd:
            return False

        # Gas must not consume more than max_gas_fraction of the gross profit
        if gas_cost_usd > 0.0 and net_profit_usd > 0.0:
            gross_approx = net_profit_usd + gas_cost_usd
            if gas_cost_usd / gross_approx > max_gas_fraction:
                return False

        return True
