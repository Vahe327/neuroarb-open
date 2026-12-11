"""
NEUROARB EVM Route Builder
Builds ArbitrageRoute structs matching SafeFlashArbitrage.sol exactly.

Converts detector opportunities + brain decisions into on-chain executable routes.
All amounts in wei (integer). No float for money. No mocks.

Structs mirror Solidity:
  - FlashSource enum: None=0, Balancer=1, UniswapV2Flash=2, UniswapV3Flash=3
  - DexType enum: UniswapV2=0, UniswapV3=1
  - SwapStep(router, dexType, tokenIn, tokenOut, pair, fee, amountOutMin)
  - ArbitrageRoute(flashSource, flashToken, flashAmount, flashPool, steps, minProfit, deadline)
"""

from __future__ import annotations

import logging
import time
from dataclasses import dataclass, field
from decimal import Decimal, ROUND_DOWN
from enum import IntEnum
from typing import Any, Dict, List, Optional

logger = logging.getLogger("neuroarb.evm.route_builder")


# Enums — match Solidity exactly

class FlashSource(IntEnum):
    """Matches SafeFlashArbitrage.FlashSource in Solidity."""
    NONE = 0            # Own funds
    BALANCER = 1        # 0% fee, up to $200M+ liquidity
    UNISWAP_V2_FLASH = 2  # Flash swap (0.3% built-in AMM fee)
    UNISWAP_V3_FLASH = 3  # Flash (fee = pool tier)


class DexType(IntEnum):
    """Matches SafeFlashArbitrage.DexType in Solidity."""
    UNISWAP_V2 = 0
    UNISWAP_V3 = 1


# Dataclasses — match Solidity structs

@dataclass(frozen=True)
class SwapStep:
    """Single swap step. Matches SafeFlashArbitrage.SwapStep in Solidity."""
    router: str          # Router address (checksummed)
    dex_type: DexType    # 0=V2, 1=V3
    token_in: str        # Input token address
    token_out: str       # Output token address
    pair: str            # Pair/pool address
    fee: int             # V3 fee tier (500, 3000, 10000) or 0 for V2
    amount_out_min: int  # Minimum output amount (wei), 0 = no check

    def to_tuple(self) -> tuple:
        """Convert to tuple for Solidity ABI encoding."""
        return (
            self.router,
            int(self.dex_type),
            self.token_in,
            self.token_out,
            self.pair,
            self.fee,
            self.amount_out_min,
        )


@dataclass
class ArbitrageRoute:
    """Full arbitrage route. Matches SafeFlashArbitrage.ArbitrageRoute in Solidity."""
    flash_source: FlashSource
    flash_token: str     # Token to flash-borrow
    flash_amount: int    # Amount in wei
    flash_pool: str      # Pool address for UniV2/V3 flash (or 0x0 for Balancer)
    steps: List[SwapStep]
    min_profit: int      # Minimum profit in wei
    deadline: int        # Unix timestamp

    def to_tuple(self) -> tuple:
        """Convert to tuple for Solidity ABI encoding."""
        return (
            int(self.flash_source),
            self.flash_token,
            self.flash_amount,
            self.flash_pool,
            [step.to_tuple() for step in self.steps],
            self.min_profit,
            self.deadline,
        )


# DEX type map — which DEX names map to V2 vs V3

DEX_TYPE_MAP: Dict[str, DexType] = {
    # V2 forks
    "uniswap_v2": DexType.UNISWAP_V2,
    "sushiswap": DexType.UNISWAP_V2,
    "sushiswap_v2": DexType.UNISWAP_V2,
    "camelot_v2": DexType.UNISWAP_V2,
    "pancakeswap_v2": DexType.UNISWAP_V2,
    "pancakeswap": DexType.UNISWAP_V2,
    "baseswap": DexType.UNISWAP_V2,
    "spacefi": DexType.UNISWAP_V2,
    "traderjoe": DexType.UNISWAP_V2,
    "quickswap_v2": DexType.UNISWAP_V2,
    "spookyswap": DexType.UNISWAP_V2,
    "biswap": DexType.UNISWAP_V2,
    "apeswap": DexType.UNISWAP_V2,
    "thena_v1": DexType.UNISWAP_V2,
    # V3 forks
    "uniswap_v3": DexType.UNISWAP_V3,
    "camelot_v3": DexType.UNISWAP_V3,
    "pancakeswap_v3": DexType.UNISWAP_V3,
    "sushiswap_v3": DexType.UNISWAP_V3,
    "quickswap_v3": DexType.UNISWAP_V3,
    "thena_v3": DexType.UNISWAP_V3,
    "ramses_v2": DexType.UNISWAP_V3,
}

# Balancer Vault — same address on Arbitrum, Polygon, BSC, Ethereum, Optimism, etc.
BALANCER_VAULT = "0xBA12222222228d8Ba445958a75a0704d566BF2C8"

# Zero address
ZERO_ADDRESS = "0x0000000000000000000000000000000000000000"

# Default deadline offset: 120 seconds from now
DEFAULT_DEADLINE_OFFSET_SEC = 120

# Default slippage margin: 50 bps (0.5%)
DEFAULT_SLIPPAGE_MARGIN_BPS = 50

# Max flash amount relative to liquidity: 30%
MAX_FLASH_TO_LIQUIDITY_BPS = 3000


# EvmRouteBuilder

class EvmRouteBuilder:
    """
    Builds ArbitrageRoute from detector opportunities + brain decisions.

    The builder maps opportunity data (DEX names, token addresses, prices, liquidity)
    into the exact struct layout expected by SafeFlashArbitrage.sol.
    """

    def __init__(self, chain_config: Dict[str, Any]) -> None:
        """
        Initialize route builder.

        Args:
            chain_config: Chain configuration dict containing:
                - chain: chain name (e.g. "arbitrum", "bsc")
                - dex_routers: dict mapping dex_name -> router address
                - known_tokens: dict mapping symbol -> address
                - balancer_vault: override for Balancer Vault address (optional)
                - default_v3_fee: default V3 fee tier (optional, default 3000)
        """
        self.chain = chain_config.get("chain", "unknown")
        self.dex_routers: Dict[str, str] = chain_config.get("dex_routers", {})
        self.known_tokens: Dict[str, str] = chain_config.get("known_tokens", {})
        self.balancer_vault: str = chain_config.get("balancer_vault", BALANCER_VAULT)
        self.default_v3_fee: int = chain_config.get("default_v3_fee", 3000)
        self.dex_type_map: Dict[str, DexType] = dict(DEX_TYPE_MAP)

        # Allow chain_config to override/extend dex type mappings
        custom_dex_types = chain_config.get("dex_type_overrides", {})
        for dex_name, dtype in custom_dex_types.items():
            self.dex_type_map[dex_name] = DexType(dtype)

        logger.info(
            "EvmRouteBuilder initialized",
            extra={
                "chain": self.chain,
                "routers_count": len(self.dex_routers),
                "tokens_count": len(self.known_tokens),
            },
        )

    # Public: build routes

    def build_simple_arb(
        self,
        opportunity: Dict[str, Any],
        brain_decision: Optional[Dict[str, Any]] = None,
    ) -> ArbitrageRoute:
        """
        Build a 2-step arbitrage route (buy low on DEX A, sell high on DEX B).

        Args:
            opportunity: Opportunity dict from detector with keys:
                - token_a: base token address (e.g. WETH)
                - token_b: quote token address (e.g. USDT)
                - dex_buy: DEX name where price is lower
                - dex_sell: DEX name where price is higher
                - pair_buy: pair address on buy DEX
                - pair_sell: pair address on sell DEX
                - price_buy: buy price (Decimal or str)
                - price_sell: sell price (Decimal or str)
                - spread_bps: spread in basis points (int)
                - liquidity_buy: liquidity on buy side (int, wei)
                - liquidity_sell: liquidity on sell side (int, wei)
                - fee_buy: V3 fee tier on buy DEX (optional, int)
                - fee_sell: V3 fee tier on sell DEX (optional, int)
            brain_decision: Optional brain ML decision dict with:
                - slippage_margin_bps: override slippage (int)
                - flash_amount_override: override flash amount (int, wei)
                - skip_flash: force own-funds mode (bool)
                - deadline_offset_sec: override deadline offset (int)

        Returns:
            ArbitrageRoute ready for contract execution.

        Raises:
            ValueError: If required fields are missing or invalid.
        """
        # Validate required fields
        required = ["token_a", "token_b", "dex_buy", "dex_sell", "pair_buy", "pair_sell"]
        for key in required:
            if key not in opportunity:
                raise ValueError(f"Missing required field in opportunity: {key}")

        token_a = opportunity["token_a"]
        token_b = opportunity["token_b"]
        dex_buy = opportunity["dex_buy"]
        dex_sell = opportunity["dex_sell"]
        pair_buy = opportunity["pair_buy"]
        pair_sell = opportunity["pair_sell"]
        spread_bps = int(opportunity.get("spread_bps", 0))
        liquidity_buy = int(opportunity.get("liquidity_buy", 0))
        liquidity_sell = int(opportunity.get("liquidity_sell", 0))
        fee_buy = int(opportunity.get("fee_buy", self._get_default_fee(dex_buy)))
        fee_sell = int(opportunity.get("fee_sell", self._get_default_fee(dex_sell)))

        brain = brain_decision or {}
        slippage_bps = int(brain.get("slippage_margin_bps", DEFAULT_SLIPPAGE_MARGIN_BPS))
        deadline_offset = int(brain.get("deadline_offset_sec", DEFAULT_DEADLINE_OFFSET_SEC))

        # Determine flash token (the token we borrow)
        flash_token = self.determine_flash_token(opportunity)

        # Calculate optimal flash amount
        if brain.get("flash_amount_override"):
            flash_amount = int(brain["flash_amount_override"])
        else:
            flash_amount = self.calculate_optimal_flash(spread_bps, liquidity_buy, liquidity_sell)

        if flash_amount <= 0:
            raise ValueError(
                f"Flash amount must be positive, got {flash_amount} "
                f"(spread_bps={spread_bps}, liq_buy={liquidity_buy}, liq_sell={liquidity_sell})"
            )

        # Select flash source
        if brain.get("skip_flash", False):
            flash_source = FlashSource.NONE
            flash_pool = ZERO_ADDRESS
        else:
            flash_source = self.select_free_flash_source(flash_token, flash_amount, self.chain)
            flash_pool = self._get_flash_pool(flash_source, flash_token, opportunity)

        # Determine buy/sell directions
        # Simple arb: token_b -> buy token_a on cheap DEX -> sell token_a for token_b on expensive DEX
        # If flash_token == token_b: buy token_a with token_b, then sell token_a for token_b
        # If flash_token == token_a: sell for token_b first, buy back... (reverse)
        if flash_token.lower() == token_b.lower():
            # Standard: borrow token_b, buy token_a, sell token_a back for token_b
            step_buy = self._build_step(
                dex_name=dex_buy,
                token_in=token_b,
                token_out=token_a,
                pair=pair_buy,
                fee=fee_buy,
                amount_in=flash_amount,
                price=Decimal(str(opportunity.get("price_buy", "0"))),
                slippage_bps=slippage_bps,
                is_buy=True,
            )
            step_sell = self._build_step(
                dex_name=dex_sell,
                token_in=token_a,
                token_out=token_b,
                pair=pair_sell,
                fee=fee_sell,
                amount_in=0,  # Determined by first swap output
                price=Decimal(str(opportunity.get("price_sell", "0"))),
                slippage_bps=slippage_bps,
                is_buy=False,
            )
            steps = [step_buy, step_sell]
        else:
            # Reverse: borrow token_a, sell for token_b, buy back token_a
            step_sell = self._build_step(
                dex_name=dex_sell,
                token_in=token_a,
                token_out=token_b,
                pair=pair_sell,
                fee=fee_sell,
                amount_in=flash_amount,
                price=Decimal(str(opportunity.get("price_sell", "0"))),
                slippage_bps=slippage_bps,
                is_buy=False,
            )
            step_buy = self._build_step(
                dex_name=dex_buy,
                token_in=token_b,
                token_out=token_a,
                pair=pair_buy,
                fee=fee_buy,
                amount_in=0,
                price=Decimal(str(opportunity.get("price_buy", "0"))),
                slippage_bps=slippage_bps,
                is_buy=True,
            )
            steps = [step_sell, step_buy]

        # Min profit: at least spread - slippage - gas buffer
        # Use spread_bps as floor estimate: (flash_amount * spread_bps / 10000) * 30%
        raw_profit = (flash_amount * spread_bps) // 10000
        min_profit = max(raw_profit * 30 // 100, 1)  # At least 30% of theoretical or 1 wei

        deadline = int(time.time()) + deadline_offset

        route = ArbitrageRoute(
            flash_source=flash_source,
            flash_token=flash_token,
            flash_amount=flash_amount,
            flash_pool=flash_pool,
            steps=steps,
            min_profit=min_profit,
            deadline=deadline,
        )

        logger.info(
            "Built simple arb route",
            extra={
                "chain": self.chain,
                "flash_source": flash_source.name,
                "flash_token": flash_token[:10] + "...",
                "flash_amount": str(flash_amount),
                "steps": len(steps),
                "min_profit": str(min_profit),
                "dex_buy": dex_buy,
                "dex_sell": dex_sell,
            },
        )

        return route

    def build_triangle_arb(
        self,
        opportunity: Dict[str, Any],
        brain_decision: Optional[Dict[str, Any]] = None,
    ) -> ArbitrageRoute:
        """
        Build a 3-step triangular arbitrage route (A->B->C->A).

        Args:
            opportunity: Opportunity dict from detector with keys:
                - legs: list of 3 dicts, each with:
                    - token_in: address
                    - token_out: address
                    - dex: DEX name
                    - pair: pair address
                    - price: exchange rate (Decimal or str)
                    - fee: V3 fee tier (optional)
                    - liquidity: pool liquidity in wei (int)
                - spread_bps: total spread in basis points
                - flash_token: token to flash-borrow (start/end of cycle)
            brain_decision: Optional brain ML decision dict.

        Returns:
            ArbitrageRoute for triangular arbitrage.

        Raises:
            ValueError: If legs are invalid or route is not circular.
        """
        legs = opportunity.get("legs", [])
        if len(legs) < 3:
            raise ValueError(f"Triangle arb requires at least 3 legs, got {len(legs)}")

        # Validate circularity: first tokenIn == last tokenOut
        if legs[0]["token_in"].lower() != legs[-1]["token_out"].lower():
            raise ValueError(
                f"Route not circular: starts with {legs[0]['token_in'][:10]}... "
                f"but ends with {legs[-1]['token_out'][:10]}..."
            )

        brain = brain_decision or {}
        slippage_bps = int(brain.get("slippage_margin_bps", DEFAULT_SLIPPAGE_MARGIN_BPS))
        deadline_offset = int(brain.get("deadline_offset_sec", DEFAULT_DEADLINE_OFFSET_SEC))
        spread_bps = int(opportunity.get("spread_bps", 0))

        flash_token = opportunity.get("flash_token", legs[0]["token_in"])

        # Calculate optimal flash amount for triangle
        if brain.get("flash_amount_override"):
            flash_amount = int(brain["flash_amount_override"])
        else:
            flash_amount = self.calculate_optimal_flash_triangle(legs, spread_bps)

        if flash_amount <= 0:
            raise ValueError(f"Flash amount must be positive, got {flash_amount}")

        # Flash source
        if brain.get("skip_flash", False):
            flash_source = FlashSource.NONE
            flash_pool = ZERO_ADDRESS
        else:
            flash_source = self.select_free_flash_source(flash_token, flash_amount, self.chain)
            flash_pool = self._get_flash_pool_triangle(flash_source, flash_token, legs)

        # Build steps
        steps: List[SwapStep] = []
        for i, leg in enumerate(legs):
            fee = int(leg.get("fee", self._get_default_fee(leg["dex"])))
            price = Decimal(str(leg.get("price", "0")))

            step = self._build_step(
                dex_name=leg["dex"],
                token_in=leg["token_in"],
                token_out=leg["token_out"],
                pair=leg["pair"],
                fee=fee,
                amount_in=flash_amount if i == 0 else 0,
                price=price,
                slippage_bps=slippage_bps,
                is_buy=(i == 0),
            )
            steps.append(step)

        # Min profit
        raw_profit = (flash_amount * spread_bps) // 10000
        min_profit = max(raw_profit * 25 // 100, 1)  # 25% of theoretical for triangle

        deadline = int(time.time()) + deadline_offset

        route = ArbitrageRoute(
            flash_source=flash_source,
            flash_token=flash_token,
            flash_amount=flash_amount,
            flash_pool=flash_pool,
            steps=steps,
            min_profit=min_profit,
            deadline=deadline,
        )

        logger.info(
            "Built triangle arb route",
            extra={
                "chain": self.chain,
                "flash_source": flash_source.name,
                "flash_amount": str(flash_amount),
                "legs": len(legs),
                "min_profit": str(min_profit),
                "dexes": [leg["dex"] for leg in legs],
            },
        )

        return route

    # Flash amount calculation

    def calculate_optimal_flash(
        self,
        spread_bps: int,
        liquidity_buy: int,
        liquidity_sell: int,
    ) -> int:
        """
        Calculate optimal flash loan amount for simple 2-step arb.

        Uses conservative approach: min(buy_liq, sell_liq) * factor based on spread.
        Larger spread = can use more of the pool without moving price too much.

        Args:
            spread_bps: Price spread in basis points.
            liquidity_buy: Liquidity on buy side in wei.
            liquidity_sell: Liquidity on sell side in wei.

        Returns:
            Optimal flash amount in wei.
        """
        if spread_bps <= 0 or liquidity_buy <= 0 or liquidity_sell <= 0:
            return 0

        min_liquidity = min(liquidity_buy, liquidity_sell)

        # Scale factor: higher spread = can take more of the pool
        # 30 bps spread -> ~1% of pool
        # 100 bps spread -> ~3% of pool
        # 300 bps spread -> ~8% of pool
        # Cap at MAX_FLASH_TO_LIQUIDITY_BPS (30%)
        factor_bps = min(spread_bps * 3, MAX_FLASH_TO_LIQUIDITY_BPS)

        flash_amount = (min_liquidity * factor_bps) // 10000

        # Floor: at least 0.01% of liquidity if spread is positive
        min_floor = min_liquidity // 10000
        if flash_amount < min_floor:
            flash_amount = min_floor

        return flash_amount

    def calculate_optimal_flash_triangle(
        self,
        legs: List[Dict[str, Any]],
        spread_bps: int,
    ) -> int:
        """
        Calculate optimal flash amount for triangular arb.

        Uses the minimum liquidity across all legs as constraint.

        Args:
            legs: List of leg dicts, each with 'liquidity' (int, wei).
            spread_bps: Total spread in basis points.

        Returns:
            Optimal flash amount in wei.
        """
        if not legs or spread_bps <= 0:
            return 0

        liquidities = [int(leg.get("liquidity", 0)) for leg in legs]
        if any(liq <= 0 for liq in liquidities):
            return 0

        min_liquidity = min(liquidities)

        # More conservative for triangles: spread * 2 (vs * 3 for simple)
        factor_bps = min(spread_bps * 2, MAX_FLASH_TO_LIQUIDITY_BPS)

        flash_amount = (min_liquidity * factor_bps) // 10000

        min_floor = min_liquidity // 10000
        if flash_amount < min_floor:
            flash_amount = min_floor

        return flash_amount

    # Flash source selection

    def select_free_flash_source(
        self,
        token: str,
        amount: int,
        chain: str,
    ) -> FlashSource:
        """
        Select the best free flash loan source.

        Priority:
          1. Balancer (0% fee, huge liquidity) -- available on most EVM chains
          2. UniswapV2Flash (0.3% built-in AMM fee, not additional)
          3. UniswapV3Flash (fee = pool tier)
          4. Own funds (FlashSource.NONE)

        NEVER uses Aave (0.05% fee = wasted money).

        Args:
            token: Token address to borrow.
            amount: Amount needed in wei.
            chain: Chain name.

        Returns:
            FlashSource enum value.
        """
        # Balancer is available on Arbitrum, Polygon, BSC, Ethereum, Optimism, etc.
        # Always prefer it — 0% fee.
        chains_with_balancer = {
            "arbitrum", "polygon", "bsc", "ethereum", "optimism",
            "avalanche", "gnosis", "base", "zkevm",
        }

        if chain.lower() in chains_with_balancer:
            # Balancer Vault has massive liquidity for major tokens.
            # We trust the on-chain check in bestFreeSource() for exact availability.
            logger.debug(
                "Selected Balancer flash (0%% fee)",
                extra={"chain": chain, "token": token[:10] + "...", "amount": str(amount)},
            )
            return FlashSource.BALANCER

        # Fallback: UniswapV2 flash swap on chains without Balancer
        logger.debug(
            "Balancer not available on %s, falling back to UniswapV2Flash",
            chain,
        )
        return FlashSource.UNISWAP_V2_FLASH

    def determine_flash_token(self, opportunity: Dict[str, Any]) -> str:
        """
        Determine which token to flash-borrow.

        Prefers stablecoins and wrapped natives as flash token because:
        - Higher Balancer Vault liquidity
        - More predictable pricing
        - Lower volatility during execution

        Args:
            opportunity: Opportunity dict with token_a, token_b.

        Returns:
            Token address to use as flash token.
        """
        token_a = opportunity.get("token_a", "")
        token_b = opportunity.get("token_b", "")

        # Check if either token is a known stablecoin or wrapped native
        preferred_symbols = {"USDT", "USDC", "DAI", "BUSD", "WETH", "WBNB", "WMATIC", "WAVAX"}

        # Build reverse lookup: address -> symbol (case-insensitive)
        addr_to_symbol: Dict[str, str] = {}
        for sym, addr in self.known_tokens.items():
            addr_to_symbol[addr.lower()] = sym.upper()

        sym_a = addr_to_symbol.get(token_a.lower(), "")
        sym_b = addr_to_symbol.get(token_b.lower(), "")

        # Prefer stablecoin as flash token
        if sym_b in preferred_symbols and sym_a not in preferred_symbols:
            return token_b
        if sym_a in preferred_symbols and sym_b not in preferred_symbols:
            return token_a

        # Both are preferred or neither: pick token_b (usually the quote token)
        return token_b

    # Min output calculation

    @staticmethod
    def calc_min_out(amount_in: int, price: Decimal, slippage_margin_bps: int) -> int:
        """
        Calculate minimum output amount accounting for slippage.

        min_out = amount_in * price * (1 - slippage_bps / 10000)

        All arithmetic uses Decimal to avoid float precision loss.

        Args:
            amount_in: Input amount in wei.
            price: Exchange rate (how many tokenOut per tokenIn).
            slippage_margin_bps: Slippage tolerance in basis points.

        Returns:
            Minimum acceptable output in wei (integer).
        """
        if amount_in <= 0 or price <= 0:
            return 0

        amount_dec = Decimal(str(amount_in))
        slippage_factor = Decimal("1") - Decimal(str(slippage_margin_bps)) / Decimal("10000")
        min_out = amount_dec * price * slippage_factor

        # Truncate to integer (round down for safety)
        result = int(min_out.to_integral_value(rounding=ROUND_DOWN))
        return max(result, 0)

    # Private helpers

    def _build_step(
        self,
        dex_name: str,
        token_in: str,
        token_out: str,
        pair: str,
        fee: int,
        amount_in: int,
        price: Decimal,
        slippage_bps: int,
        is_buy: bool,
    ) -> SwapStep:
        """Build a single SwapStep."""
        router = self.dex_routers.get(dex_name)
        if not router:
            raise ValueError(
                f"No router configured for DEX '{dex_name}' on chain '{self.chain}'. "
                f"Available: {list(self.dex_routers.keys())}"
            )

        dex_type = self.dex_type_map.get(dex_name)
        if dex_type is None:
            raise ValueError(
                f"Unknown DEX type for '{dex_name}'. "
                f"Add it to DEX_TYPE_MAP or chain_config.dex_type_overrides"
            )

        # Calculate amountOutMin only if we know the input amount
        if amount_in > 0 and price > 0:
            amount_out_min = self.calc_min_out(amount_in, price, slippage_bps)
        else:
            # For steps where input comes from previous step output,
            # set 0 and let the contract check via balances
            amount_out_min = 0

        return SwapStep(
            router=router,
            dex_type=dex_type,
            token_in=token_in,
            token_out=token_out,
            pair=pair,
            fee=fee if dex_type == DexType.UNISWAP_V3 else 0,
            amount_out_min=amount_out_min,
        )

    def _get_default_fee(self, dex_name: str) -> int:
        """Get default V3 fee tier for a DEX. Returns 0 for V2 DEXes."""
        dex_type = self.dex_type_map.get(dex_name, DexType.UNISWAP_V2)
        if dex_type == DexType.UNISWAP_V3:
            return self.default_v3_fee
        return 0

    def _get_flash_pool(
        self,
        flash_source: FlashSource,
        flash_token: str,
        opportunity: Dict[str, Any],
    ) -> str:
        """Get the flash pool address for the selected source."""
        if flash_source == FlashSource.BALANCER:
            # Balancer Vault is a single address, not a pool
            return ZERO_ADDRESS

        if flash_source == FlashSource.UNISWAP_V2_FLASH:
            # Use the buy pair as flash pool (it has the flash token)
            return opportunity.get("pair_buy", ZERO_ADDRESS)

        if flash_source == FlashSource.UNISWAP_V3_FLASH:
            return opportunity.get("pair_buy", ZERO_ADDRESS)

        # FlashSource.NONE — own funds
        return ZERO_ADDRESS

    def _get_flash_pool_triangle(
        self,
        flash_source: FlashSource,
        flash_token: str,
        legs: List[Dict[str, Any]],
    ) -> str:
        """Get flash pool for triangle arb."""
        if flash_source in (FlashSource.BALANCER, FlashSource.NONE):
            return ZERO_ADDRESS

        # Use first leg's pair (it has the flash token as tokenIn)
        if legs:
            return legs[0].get("pair", ZERO_ADDRESS)

        return ZERO_ADDRESS
