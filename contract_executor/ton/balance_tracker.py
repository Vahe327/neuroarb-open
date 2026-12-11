"""
NEUROARB Contract Executor -- TON Balance Tracker

Tracks TON and jetton balances for the executor wallet and contract.
Uses pytoniq LiteBalancer for real-time blockchain queries.

Key points:
  - Jetton balances require get_wallet_address + get_wallet_data on the jetton wallet
  - TON balance = account state balance
  - Contract balance = on-chain storage of atomic_swap or multi_hop contract
  - All values in nanotons / nanojettons (1 TON = 1_000_000_000)
  - Thread-safe with internal lock for cached values
"""

import asyncio
import logging
import threading
import time
from typing import Any, Dict, Optional

logger = logging.getLogger("ton_executor")

# Lazy imports for pytoniq
_LiteBalancer = None
_Address = None


def _ensure_pytoniq() -> None:
    """Lazily import pytoniq types."""
    global _LiteBalancer, _Address
    if _LiteBalancer is None:
        from pytoniq import LiteBalancer  # type: ignore[import]
        from pytoniq_core import Address  # type: ignore[import]
        _LiteBalancer = LiteBalancer
        _Address = Address


# Cache TTL for balance queries (seconds)
BALANCE_CACHE_TTL: float = 3.0
JETTON_CACHE_TTL: float = 5.0


class TonBalanceTracker:
    """
    Tracks TON and jetton balances on the TON blockchain.

    Uses pytoniq LiteBalancer for direct queries to liteservers.
    Caches results briefly to avoid excessive RPC calls.

    All returned values are integers in nanotons/nanojettons.
    """

    def __init__(
        self,
        config: Dict[str, Any],
    ) -> None:
        """
        Initialize the balance tracker.

        Args:
            config: Configuration dict with keys:
                - contract_address: str -- the executor contract address
                - wallet_address: str -- our wallet address
                - network: str -- "mainnet" or "testnet" (default "mainnet")
        """
        self._contract_address: str = config["contract_address"]
        self._wallet_address: str = config["wallet_address"]
        self._network: str = config.get("network", "mainnet")

        # Lazy-initialized LiteBalancer
        self._client: Optional[Any] = None
        self._client_lock = asyncio.Lock()

        # Balance cache: address -> (balance_nanotons, timestamp)
        self._ton_cache: Dict[str, tuple] = {}
        self._jetton_cache: Dict[str, tuple] = {}
        self._cache_lock = threading.Lock()

        logger.info(
            "TonBalanceTracker initialized",
            extra={
                "contract": self._contract_address,
                "wallet": self._wallet_address,
                "network": self._network,
            },
        )

    # Connection

    async def _get_client(self) -> Any:
        """Get or create the LiteBalancer client (lazy init)."""
        if self._client is not None:
            return self._client

        async with self._client_lock:
            # Double-check after acquiring lock
            if self._client is not None:
                return self._client

            _ensure_pytoniq()
            is_testnet = self._network == "testnet"

            client = _LiteBalancer.from_mainnet_config(
                trust_level=1
            ) if not is_testnet else _LiteBalancer.from_testnet_config(
                trust_level=1
            )
            await client.start_up()
            self._client = client

            logger.info(
                "LiteBalancer connected for balance tracking",
                extra={"network": self._network},
            )
            return self._client

    async def close(self) -> None:
        """Close the LiteBalancer connection."""
        if self._client is not None:
            try:
                await self._client.close_all()
            except Exception as exc:
                logger.warning(
                    "Error closing LiteBalancer for balance tracker",
                    extra={"error": str(exc)},
                )
            finally:
                self._client = None

    # TON Balance

    async def get_ton_balance(self, address: str) -> int:
        """
        Get TON balance of any address.

        Args:
            address: TON address (any format).

        Returns:
            Balance in nanotons. 0 if account not found.

        Raises:
            ConnectionError: If liteserver is unreachable.
            ValueError: If address is invalid.
        """
        # Check cache
        cached = self._get_cached_ton(address)
        if cached is not None:
            return cached

        client = await self._get_client()
        _ensure_pytoniq()

        try:
            addr = _Address(address)
            account_state = await client.get_account_state(addr)

            if account_state is None or account_state.balance is None:
                balance = 0
            else:
                balance = int(account_state.balance)

            self._set_cached_ton(address, balance)

            logger.debug(
                "TON balance fetched",
                extra={
                    "address": address[:20] + "...",
                    "balance_nano": balance,
                    "balance_ton": balance / 1_000_000_000,
                },
            )
            return balance

        except Exception as exc:
            logger.error(
                "Failed to get TON balance",
                extra={"address": address[:20] + "...", "error": str(exc)},
            )
            raise ConnectionError(f"Failed to get TON balance for {address}: {exc}") from exc

    async def get_contract_balance(self) -> int:
        """
        Get TON balance of the executor contract.

        Returns:
            Contract balance in nanotons.
        """
        return await self.get_ton_balance(self._contract_address)

    async def get_wallet_balance(self) -> int:
        """
        Get TON balance of our wallet.

        Returns:
            Wallet balance in nanotons.
        """
        return await self.get_ton_balance(self._wallet_address)

    # Jetton Balance

    async def get_jetton_balance(self, jetton_master: str, owner: str) -> int:
        """
        Get jetton balance for an owner address.

        Flow:
          1. Call get_wallet_address on jetton master to find the jetton wallet
          2. Call get_wallet_data on the jetton wallet to read balance

        Args:
            jetton_master: Jetton master contract address.
            owner: Owner address to check balance for.

        Returns:
            Balance in nanojettons. 0 if wallet doesn't exist.

        Raises:
            ConnectionError: If liteserver is unreachable.
        """
        cache_key = f"{jetton_master}:{owner}"
        cached = self._get_cached_jetton(cache_key)
        if cached is not None:
            return cached

        client = await self._get_client()
        _ensure_pytoniq()

        try:
            # Step 1: Get jetton wallet address
            master_addr = _Address(jetton_master)
            owner_addr = _Address(owner)

            # Build owner cell for get_wallet_address
            from pytoniq_core import begin_cell  # type: ignore[import]
            owner_cell = begin_cell().store_address(owner_addr).end_cell()

            wallet_addr_result = await client.run_get_method(
                address=master_addr,
                method="get_wallet_address",
                stack=[owner_cell.begin_parse()],
            )

            if not wallet_addr_result or len(wallet_addr_result) == 0:
                logger.debug(
                    "Jetton wallet not found (no get_wallet_address result)",
                    extra={"master": jetton_master[:20] + "...", "owner": owner[:20] + "..."},
                )
                self._set_cached_jetton(cache_key, 0)
                return 0

            jetton_wallet_addr = wallet_addr_result[0]

            # Step 2: Get wallet data (balance)
            wallet_data = await client.run_get_method(
                address=jetton_wallet_addr,
                method="get_wallet_data",
                stack=[],
            )

            if not wallet_data or len(wallet_data) == 0:
                self._set_cached_jetton(cache_key, 0)
                return 0

            # get_wallet_data returns: (balance, owner, jetton_master, wallet_code)
            balance = int(wallet_data[0])
            self._set_cached_jetton(cache_key, balance)

            logger.debug(
                "Jetton balance fetched",
                extra={
                    "master": jetton_master[:20] + "...",
                    "owner": owner[:20] + "...",
                    "balance": balance,
                },
            )
            return balance

        except Exception as exc:
            logger.error(
                "Failed to get jetton balance",
                extra={
                    "master": jetton_master[:20] + "...",
                    "owner": owner[:20] + "...",
                    "error": str(exc),
                },
            )
            raise ConnectionError(
                f"Failed to get jetton balance for {jetton_master}: {exc}"
            ) from exc

    # Refresh All Balances

    async def refresh_balances(self) -> Dict[str, int]:
        """
        Refresh and return all tracked balances.

        Returns:
            Dict with keys:
                - wallet_ton: our wallet TON balance
                - contract_ton: executor contract TON balance
        """
        # Invalidate cache
        with self._cache_lock:
            self._ton_cache.clear()

        wallet_bal = await self.get_wallet_balance()
        contract_bal = await self.get_contract_balance()

        result = {
            "wallet_ton": wallet_bal,
            "contract_ton": contract_bal,
        }

        logger.info(
            "Balances refreshed",
            extra={
                "wallet_ton": wallet_bal / 1_000_000_000,
                "contract_ton": contract_bal / 1_000_000_000,
            },
        )
        return result

    # Cache helpers (thread-safe)

    def _get_cached_ton(self, address: str) -> Optional[int]:
        """Return cached TON balance if fresh enough, else None."""
        with self._cache_lock:
            entry = self._ton_cache.get(address)
            if entry is not None:
                balance, ts = entry
                if time.monotonic() - ts < BALANCE_CACHE_TTL:
                    return balance
        return None

    def _set_cached_ton(self, address: str, balance: int) -> None:
        """Store TON balance in cache."""
        with self._cache_lock:
            self._ton_cache[address] = (balance, time.monotonic())

    def _get_cached_jetton(self, cache_key: str) -> Optional[int]:
        """Return cached jetton balance if fresh enough, else None."""
        with self._cache_lock:
            entry = self._jetton_cache.get(cache_key)
            if entry is not None:
                balance, ts = entry
                if time.monotonic() - ts < JETTON_CACHE_TTL:
                    return balance
        return None

    def _set_cached_jetton(self, cache_key: str, balance: int) -> None:
        """Store jetton balance in cache."""
        with self._cache_lock:
            self._jetton_cache[cache_key] = (balance, time.monotonic())

    def invalidate_cache(self) -> None:
        """Clear all cached balances (call after a trade)."""
        with self._cache_lock:
            self._ton_cache.clear()
            self._jetton_cache.clear()
