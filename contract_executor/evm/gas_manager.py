"""
NEUROARB EVM Gas Manager
Handles EIP-1559 gas pricing, estimation, and cost calculation.

Caches gas prices per block. Provides chain-specific priority fee defaults.
All gas amounts in wei (integer). No float for financial calculations.
"""

from __future__ import annotations

import logging
import threading
import time
from dataclasses import dataclass
from decimal import Decimal, ROUND_UP
from typing import Any, Dict, Optional

logger = logging.getLogger("neuroarb.evm.gas_manager")


# Chain-specific default priority fees (in wei)

# These are sensible defaults per chain. Actual priority fee is read from
# the network and these serve as minimums / fallbacks.
DEFAULT_PRIORITY_FEES: Dict[str, int] = {
    "arbitrum": 10_000_000,        # 0.01 gwei — Arbitrum is very cheap
    "bsc": 3_000_000_000,          # 3 gwei — BSC standard
    "polygon": 30_000_000_000,     # 30 gwei — Polygon baseline
    "ethereum": 2_000_000_000,     # 2 gwei — Ethereum L1
    "optimism": 1_000_000,         # 0.001 gwei — OP is very cheap
    "base": 1_000_000,             # 0.001 gwei — Base is very cheap
    "avalanche": 25_000_000_000,   # 25 gwei — AVAX C-Chain
    "gnosis": 2_000_000_000,       # 2 gwei — xDai
    "scroll": 100_000_000,         # 0.1 gwei — Scroll L2
    "linea": 100_000_000,          # 0.1 gwei — Linea L2
    "zksync": 250_000_000,         # 0.25 gwei — zkSync Era
    "fantom": 3_000_000_000,       # 3 gwei — Fantom
}

# Gas cache refresh interval (approximately every block on fast chains)
GAS_CACHE_TTL_SEC = 3.0

# Gas estimate buffer multiplier: 120% of estimate (integer math: * 12 / 10)
GAS_ESTIMATE_BUFFER_NUM = 12
GAS_ESTIMATE_BUFFER_DEN = 10


@dataclass
class GasPriceInfo:
    """Cached gas price information for a block."""
    base_fee: int            # Base fee in wei
    priority_fee: int        # Suggested priority fee in wei
    max_fee: int             # baseFee * 2 + priorityFee
    block_number: int        # Block at which this was fetched
    timestamp: float         # When this was fetched


class GasManager:
    """
    Manages EIP-1559 gas pricing for EVM transactions.

    Features:
    - Reads baseFee from latest block header
    - Chain-specific default priority fees
    - Brain-adjustable priority fee multiplier
    - Gas estimation with 20% buffer
    - USD cost calculation for profit checks
    - Caches gas prices (~1 block TTL)
    """

    def __init__(self, chain_config: Dict[str, Any]) -> None:
        """
        Initialize gas manager.

        Args:
            chain_config: Dict with:
                - rpc_url: RPC endpoint
                - chain: chain name (e.g. "arbitrum", "bsc")
                - max_gas_price: absolute max gas price in wei (optional)
                - priority_fee_override: override default priority fee in wei (optional)
        """
        self._chain = chain_config.get("chain", "unknown")
        self._rpc_url = chain_config.get("rpc_url", "")
        self._max_gas_price = int(chain_config.get("max_gas_price", 0))
        self._priority_fee_override = chain_config.get("priority_fee_override")

        self._w3 = None
        self._cached_gas: Optional[GasPriceInfo] = None
        self._cache_lock = threading.Lock()

        # Default priority fee for this chain
        self._default_priority = DEFAULT_PRIORITY_FEES.get(
            self._chain.lower(), 2_000_000_000  # 2 gwei fallback
        )

        logger.info(
            "GasManager initialized",
            extra={
                "chain": self._chain,
                "default_priority_gwei": self._default_priority / 1e9,
                "max_gas_price": self._max_gas_price,
            },
        )

    # Lazy web3 initialization

    def _ensure_web3(self) -> Any:
        """Lazily initialize web3 connection."""
        if self._w3 is not None:
            return self._w3

        try:
            from web3 import Web3
        except ImportError as exc:
            raise RuntimeError(
                "web3 package required for GasManager. Install: pip install web3"
            ) from exc

        if not self._rpc_url:
            raise ValueError("rpc_url is required for GasManager")

        if self._rpc_url.startswith("ws"):
            self._w3 = Web3(Web3.WebsocketProvider(self._rpc_url))
        else:
            self._w3 = Web3(Web3.HTTPProvider(self._rpc_url))

        if not self._w3.is_connected():
            raise ConnectionError(f"Failed to connect to RPC: {self._rpc_url}")

        return self._w3

    # Gas price fetching (cached per block)

    def _refresh_gas_prices(self) -> GasPriceInfo:
        """
        Fetch current gas prices from the network.

        Reads baseFee from the latest block header and computes:
          maxFeePerGas = baseFee * 2 + priorityFee

        This ensures the transaction can be included even if baseFee
        doubles in the next block (standard EIP-1559 strategy).
        """
        w3 = self._ensure_web3()

        block = w3.eth.get_block("latest")
        base_fee = block.get("baseFeePerGas", 0)
        block_number = block.get("number", 0)

        if base_fee == 0:
            # Pre-EIP-1559 chain (e.g. BSC legacy) — use gasPrice
            gas_price = w3.eth.gas_price
            base_fee = gas_price

        # Priority fee: network suggestion or default
        priority_fee = self._get_network_priority_fee(w3)

        # maxFeePerGas = baseFee * 2 + priorityFee
        max_fee = base_fee * 2 + priority_fee

        # Apply absolute cap if configured
        if self._max_gas_price > 0 and max_fee > self._max_gas_price:
            max_fee = self._max_gas_price

        info = GasPriceInfo(
            base_fee=base_fee,
            priority_fee=priority_fee,
            max_fee=max_fee,
            block_number=block_number,
            timestamp=time.time(),
        )

        logger.debug(
            "Gas prices refreshed",
            extra={
                "chain": self._chain,
                "base_fee_gwei": base_fee / 1e9,
                "priority_gwei": priority_fee / 1e9,
                "max_fee_gwei": max_fee / 1e9,
                "block": block_number,
            },
        )

        return info

    def _get_network_priority_fee(self, w3: Any) -> int:
        """Get priority fee from network or fall back to chain default."""
        if self._priority_fee_override is not None:
            return int(self._priority_fee_override)

        try:
            # eth_maxPriorityFeePerGas — supported by most modern nodes
            suggested = w3.eth.max_priority_fee
            if suggested > 0:
                return max(suggested, self._default_priority)
        except Exception:
            pass

        return self._default_priority

    def _get_gas_info(self) -> GasPriceInfo:
        """Get cached gas info, refreshing if stale."""
        with self._cache_lock:
            if (
                self._cached_gas is not None
                and time.time() - self._cached_gas.timestamp < GAS_CACHE_TTL_SEC
            ):
                return self._cached_gas

        # Refresh outside lock (network call)
        info = self._refresh_gas_prices()

        with self._cache_lock:
            self._cached_gas = info

        return info

    # Public: gas pricing

    def get_max_fee(self) -> int:
        """
        Get maxFeePerGas for EIP-1559 transactions.

        Returns:
            maxFeePerGas in wei (baseFee * 2 + priorityFee).
        """
        info = self._get_gas_info()
        return info.max_fee

    def get_priority_fee(self, brain_multiplier: float = 1.0) -> int:
        """
        Get maxPriorityFeePerGas, optionally adjusted by brain ML.

        The brain can increase priority fee for time-sensitive opportunities
        (multiplier > 1.0) or decrease for less urgent ones (multiplier < 1.0).

        Args:
            brain_multiplier: Factor from brain ML (1.0 = default).
                              Clamped to [0.5, 3.0] for safety.

        Returns:
            maxPriorityFeePerGas in wei.
        """
        info = self._get_gas_info()

        # Clamp multiplier for safety
        multiplier = max(0.5, min(3.0, brain_multiplier))

        # Integer arithmetic: priority * (multiplier * 100) / 100
        multiplier_int = int(multiplier * 100)
        adjusted = (info.priority_fee * multiplier_int) // 100

        return adjusted

    def get_base_fee(self) -> int:
        """
        Get current baseFee from latest block.

        Returns:
            baseFee in wei.
        """
        info = self._get_gas_info()
        return info.base_fee

    # Public: gas estimation

    def estimate_gas(self, tx_dict: Dict[str, Any]) -> int:
        """
        Estimate gas for a transaction with safety buffer.

        Calls eth_estimateGas and adds 20% buffer to handle
        state changes between estimation and execution.

        Args:
            tx_dict: Transaction dict with 'from', 'to', 'data', etc.

        Returns:
            Gas units with 20% buffer applied.

        Raises:
            Exception: If estimation fails (transaction would revert).
        """
        w3 = self._ensure_web3()

        try:
            estimated = w3.eth.estimate_gas(tx_dict)
        except Exception as exc:
            logger.error(
                "Gas estimation failed",
                extra={
                    "chain": self._chain,
                    "to": tx_dict.get("to", "unknown"),
                    "error": str(exc)[:200],
                },
            )
            raise

        # Add 20% buffer: estimated * 12 / 10
        buffered = (estimated * GAS_ESTIMATE_BUFFER_NUM) // GAS_ESTIMATE_BUFFER_DEN

        logger.debug(
            "Gas estimated",
            extra={
                "chain": self._chain,
                "estimated": estimated,
                "buffered": buffered,
            },
        )

        return buffered

    # Public: cost calculation

    def get_gas_cost_wei(self, gas_used: int) -> int:
        """
        Calculate gas cost in native token wei.

        gas_cost = gas_used * maxFeePerGas

        This is a worst-case estimate; actual cost may be lower since
        EIP-1559 refunds the difference between maxFee and actual baseFee+priority.

        Args:
            gas_used: Gas units consumed.

        Returns:
            Cost in wei (native token).
        """
        info = self._get_gas_info()
        return gas_used * info.max_fee

    def get_gas_price_usd(self, gas_used: int, native_price_usd: Decimal) -> Decimal:
        """
        Calculate gas cost in USD using Decimal for precision.

        Args:
            gas_used: Gas units consumed.
            native_price_usd: Price of 1 native token in USD (Decimal).

        Returns:
            Gas cost in USD (Decimal).
        """
        cost_wei = self.get_gas_cost_wei(gas_used)

        # Convert wei to ether: cost_wei / 10^18
        cost_native = Decimal(str(cost_wei)) / Decimal("1000000000000000000")
        cost_usd = cost_native * native_price_usd

        return cost_usd.quantize(Decimal("0.000001"), rounding=ROUND_UP)

    # Public: validation

    def is_gas_price_acceptable(self) -> bool:
        """
        Check if current gas price is below the configured maximum.

        Returns:
            True if gas price is acceptable, False if too high.
        """
        if self._max_gas_price <= 0:
            return True  # No limit configured

        info = self._get_gas_info()
        return info.max_fee <= self._max_gas_price

    def get_current_block(self) -> int:
        """
        Get current block number.

        Returns:
            Latest block number.
        """
        info = self._get_gas_info()
        return info.block_number
