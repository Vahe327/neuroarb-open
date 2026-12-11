"""
NEUROARB Brain ML V2 -- Swap Normalizer

Normalizes raw swap data from multiple sources (gRPC events, dicts)
into a uniform NormalizedSwap dataclass for downstream feature
extraction and model training.

All values are plain floats -- this is the ML pipeline, not the
financial execution path, so IEEE 754 precision is acceptable.
"""

import logging
import math
import time
from dataclasses import dataclass
from typing import Any, Dict, Optional

logger = logging.getLogger("brain_ml")


@dataclass(slots=True)
class NormalizedSwap:
    """
    Canonical representation of a single DEX swap event.

    Every field is a primitive (float / int / bool / str) so the struct
    can be serialized, hashed, or fed into numpy without conversion.
    """

    # identification
    chain: str                    # e.g. "arbitrum", "bsc", "ton"
    dex: str                      # e.g. "uniswap_v2", "pancakeswap"
    pool_address: str             # on-chain pool / pair address
    tx_hash: str                  # transaction hash
    block_number: int             # block in which the swap landed
    timestamp: float              # unix epoch seconds (float for sub-s)

    # swap amounts
    token_in: str                 # address or symbol of input token
    token_out: str                # address or symbol of output token
    amount_in: float              # raw amount of token_in
    amount_out: float             # raw amount of token_out
    amount_in_usd: float          # USD value of amount_in

    # derived pricing
    effective_price: float        # amount_out / amount_in (or vice-versa)
    slippage_bps: float           # realized slippage in basis points
    gas_cost_usd: float           # gas cost in USD for this swap

    # execution status
    success: bool                 # whether the swap succeeded on-chain

    # pool context
    pool_reserves_usd: float      # total pool TVL in USD at swap time
    pool_volume_1h: float         # pool's rolling 1-hour volume (USD)
    pool_swap_count_1h: int       # number of swaps in the pool last 1h

    # MEV / bot detection
    is_bot: bool                  # heuristic: sender is a known bot
    is_own: bool                  # True if this is our own transaction

    # P&L (filled only for own swaps)
    pnl: Optional[float] = None   # realised profit / loss in USD


#  SAFE CONVERSION HELPERS

def _safe_float(value: Any, default: float = 0.0) -> float:
    """Convert *anything* to a finite float without raising."""
    if value is None:
        return default
    try:
        v = float(value)
        if math.isnan(v) or math.isinf(v):
            return default
        return v
    except (ValueError, TypeError):
        return default


def _safe_int(value: Any, default: int = 0) -> int:
    """Convert *anything* to int without raising."""
    try:
        return int(value)
    except (ValueError, TypeError):
        return default


def _safe_str(value: Any, default: str = "") -> str:
    """Coerce to string, returning *default* on None."""
    if value is None:
        return default
    return str(value)


def _safe_bool(value: Any, default: bool = False) -> bool:
    """Coerce to bool, accepting 0/1, True/False, "true"/"false"."""
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return bool(value)
    if isinstance(value, str):
        return value.lower() in ("true", "1", "yes")
    return default


#  PUBLIC NORMALIZERS

def normalize_from_grpc(swap_data: Any) -> NormalizedSwap:
    """
    Build a NormalizedSwap from a gRPC message (or any object whose
    fields are accessed via attribute lookup).

    The gRPC message is expected to carry at least the fields listed
    in NormalizedSwap; missing attributes silently fall back to safe
    defaults so the pipeline never crashes on partial data.
    """
    def _attr(name: str, default: Any = None) -> Any:
        return getattr(swap_data, name, default)

    timestamp_raw = _safe_float(_attr("timestamp"), 0.0)
    # If the timestamp looks like milliseconds (> year 2100 in seconds),
    # convert to seconds.
    if timestamp_raw > 1e12:
        timestamp_raw /= 1000.0
    if timestamp_raw <= 0.0:
        timestamp_raw = time.time()

    return NormalizedSwap(
        chain=_safe_str(_attr("chain"), "unknown"),
        dex=_safe_str(_attr("dex"), "unknown"),
        pool_address=_safe_str(_attr("pool_address"), ""),
        tx_hash=_safe_str(_attr("tx_hash"), ""),
        block_number=_safe_int(_attr("block_number"), 0),
        timestamp=timestamp_raw,
        token_in=_safe_str(_attr("token_in"), ""),
        token_out=_safe_str(_attr("token_out"), ""),
        amount_in=_safe_float(_attr("amount_in")),
        amount_out=_safe_float(_attr("amount_out")),
        amount_in_usd=_safe_float(_attr("amount_in_usd")),
        effective_price=_safe_float(_attr("effective_price")),
        slippage_bps=_safe_float(_attr("slippage_bps")),
        gas_cost_usd=_safe_float(_attr("gas_cost_usd")),
        success=_safe_bool(_attr("success"), True),
        pool_reserves_usd=_safe_float(_attr("pool_reserves_usd")),
        pool_volume_1h=_safe_float(_attr("pool_volume_1h")),
        pool_swap_count_1h=_safe_int(_attr("pool_swap_count_1h"), 0),
        is_bot=_safe_bool(_attr("is_bot")),
        is_own=_safe_bool(_attr("is_own")),
        pnl=_safe_float(_attr("pnl")) if _attr("pnl") is not None else None,
    )


def normalize_from_dict(data: Dict[str, Any]) -> NormalizedSwap:
    """
    Build a NormalizedSwap from a plain Python dict.

    Supports both canonical keys (token_in, amount_in, ...) and
    Go scanner keys (token_a, amount_a, reserve_a, ...).  Missing
    keys fall back to safe defaults so the pipeline never crashes.
    """
    # Timestamp: try "timestamp", "timestamp_ms"
    timestamp_raw = _safe_float(data.get("timestamp"), 0.0)
    if timestamp_raw == 0.0:
        timestamp_raw = _safe_float(data.get("timestamp_ms"), 0.0)
    if timestamp_raw > 1e12:
        timestamp_raw /= 1000.0
    if timestamp_raw <= 0.0:
        timestamp_raw = time.time()

    # Tokens: canonical "token_in/out" or Go "token_a/b"
    token_in = _safe_str(data.get("token_in") or data.get("token_a"), "")
    token_out = _safe_str(data.get("token_out") or data.get("token_b"), "")

    # Amounts: canonical or Go format
    amount_in = _safe_float(data.get("amount_in") or data.get("amount_a"))
    amount_out = _safe_float(data.get("amount_out") or data.get("amount_b"))

    # Effective price: canonical or Go "price"
    effective_price = _safe_float(
        data.get("effective_price") or data.get("price")
    )

    # Slippage: canonical or Go "spread_bps" as proxy
    slippage_bps = _safe_float(data.get("slippage_bps"))
    if slippage_bps == 0.0:
        slippage_bps = _safe_float(data.get("spread_bps"))

    # Gas cost in USD: canonical or derive from gas_used * gas_price
    gas_cost_usd = _safe_float(data.get("gas_cost_usd"))
    if gas_cost_usd == 0.0:
        gas_used = _safe_float(data.get("gas_used"))
        gas_price_gwei = _safe_float(data.get("gas_price_gwei"))
        if gas_used > 0 and gas_price_gwei > 0:
            # gas_used * gas_price_gwei * 1e-9 = gas cost in native token
            # Estimate native price ~$2500 for ETH chains, ~$600 for BNB, etc.
            chain = _safe_str(data.get("chain"), "")
            native_price = _estimate_native_price(chain)
            gas_cost_usd = gas_used * gas_price_gwei * 1e-9 * native_price

    # Pool reserves: canonical or sum of reserve_a + reserve_b
    pool_reserves_usd = _safe_float(data.get("pool_reserves_usd"))
    if pool_reserves_usd == 0.0:
        reserve_a = _safe_float(data.get("reserve_a"))
        reserve_b = _safe_float(data.get("reserve_b"))
        if reserve_a > 0 and reserve_b > 0 and effective_price > 0:
            # Estimate: both sides in terms of token_out, then USD
            # For a balanced pool: TVL ≈ 2 * reserve_b (if price = a/b)
            # This is a rough estimate — better than 0
            pool_reserves_usd = reserve_a + reserve_b * effective_price

    # Amount in USD: derive from amount_in * price if possible
    amount_in_usd = _safe_float(data.get("amount_in_usd"))
    if amount_in_usd == 0.0 and amount_in > 0 and effective_price > 0:
        # amount_in_usd = amount_in * token_in_price_usd
        # We don't have token_in_price, but we can estimate from reserves
        amount_in_usd = amount_in * effective_price

    pnl_raw = data.get("pnl")
    pnl_value: Optional[float] = (
        _safe_float(pnl_raw) if pnl_raw is not None else None
    )

    return NormalizedSwap(
        chain=_safe_str(data.get("chain"), "unknown"),
        dex=_safe_str(data.get("dex"), "unknown"),
        pool_address=_safe_str(data.get("pool_address"), ""),
        tx_hash=_safe_str(data.get("tx_hash"), ""),
        block_number=_safe_int(data.get("block_number"), 0),
        timestamp=timestamp_raw,
        token_in=token_in,
        token_out=token_out,
        amount_in=amount_in,
        amount_out=amount_out,
        amount_in_usd=amount_in_usd,
        effective_price=effective_price,
        slippage_bps=slippage_bps,
        gas_cost_usd=gas_cost_usd,
        success=_safe_bool(data.get("success"), True),
        pool_reserves_usd=pool_reserves_usd,
        pool_volume_1h=_safe_float(data.get("pool_volume_1h")),
        pool_swap_count_1h=_safe_int(data.get("pool_swap_count_1h"), 0),
        is_bot=_safe_bool(data.get("is_bot")),
        is_own=_safe_bool(data.get("is_own")),
        pnl=pnl_value,
    )


# Live native token price tracker
# Learns native token prices from observed swaps involving wrapped
# native tokens (WETH, WBNB, WAVAX, etc.).  Falls back to initial
# estimates until real prices are observed.

import threading as _threading

# Known wrapped native token symbols/substrings (case-insensitive)
_WRAPPED_NATIVE = {
    "weth": "ethereum", "wbnb": "bsc", "wmatic": "polygon",
    "wavax": "avalanche", "wftm": "fantom", "wcelo": "celo",
    "wmnt": "mantle",
}

# Chain → which L1 native token it shares (for L2s using ETH)
_ETH_L2_CHAINS = {
    "arbitrum", "optimism", "base", "zksync", "scroll",
    "linea", "blast", "mode", "manta",
}


class NativePriceTracker:
    """Tracks native token prices from real swap data."""

    def __init__(self) -> None:
        self._lock = _threading.Lock()
        # chain → (price_usd, update_timestamp)
        self._prices: Dict[str, tuple] = {}

    def update_from_swap(self, swap: "NormalizedSwap") -> None:
        """Extract native token price if swap involves a wrapped native."""
        if not swap.token_in or not swap.token_out:
            return
        if swap.amount_in <= 0 or swap.amount_out <= 0:
            return

        token_in_lower = swap.token_in.lower()
        token_out_lower = swap.token_out.lower()

        # Check if either token is a wrapped native
        native_chain = None
        native_price = 0.0

        for symbol, chain in _WRAPPED_NATIVE.items():
            if symbol in token_in_lower and swap.amount_in_usd > 0:
                native_price = swap.amount_in_usd / swap.amount_in
                native_chain = chain
                break
            if symbol in token_out_lower and swap.amount_in_usd > 0:
                # Derive from output: price = amount_in_usd / amount_in (for input)
                # We need the OUT token price: use effective_price
                if swap.effective_price > 0:
                    native_price = swap.amount_in_usd / swap.amount_in / swap.effective_price
                native_chain = chain
                break

        if native_chain and native_price > 0.01:
            with self._lock:
                self._prices[native_chain] = (native_price, swap.timestamp)
                # Propagate ETH price to L2 chains
                if native_chain == "ethereum":
                    for l2 in _ETH_L2_CHAINS:
                        self._prices[l2] = (native_price, swap.timestamp)

    def get_price(self, chain: str) -> float:
        """Get native token price for a chain. Returns 0 if unknown."""
        chain_lower = chain.lower()
        with self._lock:
            # Direct match
            if chain_lower in self._prices:
                return self._prices[chain_lower][0]
            # Check if it's an ETH L2
            if chain_lower in _ETH_L2_CHAINS and "ethereum" in self._prices:
                return self._prices["ethereum"][0]
        return 0.0


# Global tracker instance
_native_tracker = NativePriceTracker()


def update_native_price(swap: "NormalizedSwap") -> None:
    """Update native price tracker from a swap observation."""
    _native_tracker.update_from_swap(swap)


def _estimate_native_price(chain: str) -> float:
    """Get native token price from tracker, or 0 if unknown."""
    return _native_tracker.get_price(chain)
