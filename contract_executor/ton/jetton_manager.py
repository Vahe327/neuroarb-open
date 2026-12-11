"""
NEUROARB Contract Executor -- Jetton Manager

Manages jetton wallet addresses and jetton transfers on TON.

Jettons on TON use a two-level architecture:
  - Jetton Master: the "token contract" that defines the token
  - Jetton Wallet: per-owner contract that holds the owner's balance

To transfer jettons, you send a message to YOUR jetton wallet (not the master).
The wallet derives from (master, owner) pair and is unique per owner.

This module:
  1. Derives jetton wallet addresses (with caching)
  2. Queries jetton balances
  3. Sends jetton transfers with proper forward_ton_amount

Thread-safe: all cache access protected by lock.
"""

import asyncio
import logging
import threading
import time
from typing import Any, Dict, Optional, Tuple

from contract_executor.txgate import ensure_open

logger = logging.getLogger("ton_executor")

# Lazy imports
_LiteBalancer = None
_Address = None
_begin_cell = None
_Cell = None


def _ensure_pytoniq() -> None:
    """Lazily import pytoniq types."""
    global _LiteBalancer, _Address, _begin_cell, _Cell
    if _LiteBalancer is None:
        from pytoniq import LiteBalancer  # type: ignore[import]
        from pytoniq_core import Address, Cell, begin_cell  # type: ignore[import]
        _LiteBalancer = LiteBalancer
        _Address = Address
        _begin_cell = begin_cell
        _Cell = Cell


# TEP-74 Jetton standard opcodes
JETTON_TRANSFER_OP: int = 0x0F8A7EA5

# Cache limits
MAX_WALLET_CACHE: int = 10_000
WALLET_CACHE_TTL: float = 3600.0  # 1 hour -- wallet addresses don't change


class JettonManager:
    """
    Manages jetton wallet resolution, balance queries, and transfers.

    Jetton wallet addresses are deterministic (derived from master + owner)
    and cached aggressively since they never change for a given pair.

    Thread-safe via internal lock on cache access.
    """

    def __init__(self, config: Dict[str, Any]) -> None:
        """
        Initialize the jetton manager.

        Args:
            config: Configuration dict with keys:
                - wallet_address: str -- our wallet/contract address (the owner)
                - wallet_key: bytes -- private key for signing transfers
                - network: str -- "mainnet" or "testnet"
        """
        self._wallet_address: str = config["wallet_address"]
        self._wallet_key: Optional[bytes] = config.get("wallet_key")
        self._network: str = config.get("network", "mainnet")

        # Lazy-initialized LiteBalancer
        self._client: Optional[Any] = None
        self._client_lock = asyncio.Lock()

        # Cache: (jetton_master, owner) -> (jetton_wallet_address, timestamp)
        self._wallet_cache: Dict[Tuple[str, str], Tuple[str, float]] = {}
        self._cache_lock = threading.Lock()

        logger.info(
            "JettonManager initialized",
            extra={
                "wallet": self._wallet_address,
                "network": self._network,
            },
        )

    # Connection

    async def _get_client(self) -> Any:
        """Get or create the LiteBalancer client."""
        if self._client is not None:
            return self._client

        async with self._client_lock:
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
                "LiteBalancer connected for JettonManager",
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
                    "Error closing LiteBalancer for JettonManager",
                    extra={"error": str(exc)},
                )
            finally:
                self._client = None

    # Jetton Wallet Resolution

    async def get_jetton_wallet(
        self,
        jetton_master: str,
        owner: Optional[str] = None,
    ) -> str:
        """
        Get the jetton wallet address for an owner.

        Calls get_wallet_address on the jetton master contract.
        Results are cached for 1 hour (wallet addresses are deterministic).

        Args:
            jetton_master: Jetton master contract address.
            owner: Owner address. Defaults to our wallet address.

        Returns:
            Jetton wallet address as string.

        Raises:
            ConnectionError: If liteserver is unreachable.
            ValueError: If jetton master doesn't implement get_wallet_address.
        """
        if owner is None:
            owner = self._wallet_address

        # Check cache
        cached = self._get_cached_wallet(jetton_master, owner)
        if cached is not None:
            return cached

        client = await self._get_client()
        _ensure_pytoniq()

        try:
            master_addr = _Address(jetton_master)
            owner_addr = _Address(owner)

            # Build owner cell slice for get_wallet_address parameter
            owner_cell = _begin_cell().store_address(owner_addr).end_cell()

            result = await client.run_get_method(
                address=master_addr,
                method="get_wallet_address",
                stack=[owner_cell.begin_parse()],
            )

            if not result or len(result) == 0:
                raise ValueError(
                    f"get_wallet_address returned empty result for master={jetton_master}"
                )

            # Result[0] is the wallet address (as Address or slice)
            wallet_addr = result[0]
            if hasattr(wallet_addr, "to_str"):
                wallet_addr_str = wallet_addr.to_str()
            else:
                wallet_addr_str = str(wallet_addr)

            # Cache it
            self._set_cached_wallet(jetton_master, owner, wallet_addr_str)

            logger.debug(
                "Jetton wallet resolved",
                extra={
                    "master": jetton_master[:20] + "...",
                    "owner": owner[:20] + "...",
                    "wallet": wallet_addr_str[:20] + "...",
                },
            )
            return wallet_addr_str

        except ValueError:
            raise
        except Exception as exc:
            logger.error(
                "Failed to resolve jetton wallet",
                extra={
                    "master": jetton_master[:20] + "...",
                    "owner": owner[:20] + "...",
                    "error": str(exc),
                },
            )
            raise ConnectionError(
                f"Failed to resolve jetton wallet for {jetton_master}: {exc}"
            ) from exc

    # Jetton Balance

    async def get_jetton_balance(
        self,
        jetton_master: str,
        owner: Optional[str] = None,
    ) -> int:
        """
        Get jetton balance for an owner.

        Flow:
          1. Resolve jetton wallet address via get_wallet_address
          2. Call get_wallet_data on the jetton wallet
          3. Return balance (first element)

        Args:
            jetton_master: Jetton master contract address.
            owner: Owner address. Defaults to our wallet address.

        Returns:
            Balance in nanojettons. 0 if wallet doesn't exist.

        Raises:
            ConnectionError: If liteserver is unreachable.
        """
        if owner is None:
            owner = self._wallet_address

        client = await self._get_client()
        _ensure_pytoniq()

        try:
            # Resolve wallet address
            wallet_addr_str = await self.get_jetton_wallet(jetton_master, owner)
            wallet_addr = _Address(wallet_addr_str)

            # Check if wallet contract is deployed
            account_state = await client.get_account_state(wallet_addr)
            if account_state is None or not account_state.is_active:
                # Wallet not deployed = 0 balance
                return 0

            # Get wallet data
            result = await client.run_get_method(
                address=wallet_addr,
                method="get_wallet_data",
                stack=[],
            )

            if not result or len(result) == 0:
                return 0

            # get_wallet_data returns: (balance, owner, jetton_master, wallet_code)
            balance = int(result[0])

            logger.debug(
                "Jetton balance queried",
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

    # Jetton Transfer

    async def transfer_jettons(
        self,
        jetton_master: str,
        to_address: str,
        amount: int,
        forward_ton: int = 0,
        forward_payload: Optional[bytes] = None,
        response_address: Optional[str] = None,
    ) -> str:
        """
        Transfer jettons from our wallet to another address.

        Sends a jetton::transfer (opcode 0x0f8a7ea5) message to our
        jetton wallet contract.

        Args:
            jetton_master: Jetton master contract address.
            to_address: Destination address for the jettons.
            amount: Amount in nanojettons.
            forward_ton: TON to forward with the transfer notification.
            forward_payload: Optional payload to forward to recipient.
            response_address: Where to send excess TON. Defaults to our wallet.

        Returns:
            Transaction hash as hex string.

        Raises:
            RuntimeError: If wallet key is not configured.
            ConnectionError: If liteserver is unreachable.
            ValueError: If parameters are invalid.
        """
        if self._wallet_key is None:
            raise RuntimeError(
                "Cannot transfer jettons: wallet_key not configured"
            )
        if amount <= 0:
            raise ValueError(f"Transfer amount must be positive, got {amount}")

        client = await self._get_client()
        _ensure_pytoniq()

        if response_address is None:
            response_address = self._wallet_address

        try:
            # Resolve our jetton wallet
            our_jetton_wallet = await self.get_jetton_wallet(jetton_master)
            our_wallet_addr = _Address(our_jetton_wallet)
            dest_addr = _Address(to_address)
            resp_addr = _Address(response_address)

            # Build transfer body (TEP-74)
            body_builder = _begin_cell()
            body_builder.store_uint(JETTON_TRANSFER_OP, 32)   # opcode
            body_builder.store_uint(int(time.time()), 64)      # query_id
            body_builder.store_coins(amount)                   # amount
            body_builder.store_address(dest_addr)              # destination
            body_builder.store_address(resp_addr)              # response_destination
            body_builder.store_uint(0, 1)                      # no custom_payload

            body_builder.store_coins(forward_ton)              # forward_ton_amount

            if forward_payload is not None:
                body_builder.store_uint(1, 1)                  # forward_payload in ref
                payload_cell = _Cell.from_boc(forward_payload) if isinstance(forward_payload, bytes) else forward_payload
                body_builder.store_ref(payload_cell)
            else:
                body_builder.store_uint(0, 1)                  # no forward_payload

            body_cell = body_builder.end_cell()

            # Gas for the jetton transfer message
            # forward_ton + 50M for jetton wallet processing
            gas_amount = forward_ton + 50_000_000

            # Send via wallet (external message -> our wallet -> jetton wallet)
            from pytoniq import WalletV4R2  # type: ignore[import]
            wallet = await WalletV4R2.from_private_key(
                provider=client,
                private_key=self._wallet_key,
            )

            ensure_open()
            tx_hash = await wallet.transfer(
                destination=our_wallet_addr,
                amount=gas_amount,
                body=body_cell,
            )

            tx_hash_hex = tx_hash.hex() if isinstance(tx_hash, bytes) else str(tx_hash)

            logger.info(
                "Jetton transfer sent",
                extra={
                    "master": jetton_master[:20] + "...",
                    "to": to_address[:20] + "...",
                    "amount": amount,
                    "forward_ton": forward_ton,
                    "tx_hash": tx_hash_hex,
                },
            )
            return tx_hash_hex

        except (RuntimeError, ValueError):
            raise
        except Exception as exc:
            logger.error(
                "Failed to transfer jettons",
                extra={
                    "master": jetton_master[:20] + "...",
                    "to": to_address[:20] + "...",
                    "amount": amount,
                    "error": str(exc),
                },
            )
            raise ConnectionError(
                f"Failed to transfer jettons: {exc}"
            ) from exc

    # Cache Management

    def _get_cached_wallet(self, master: str, owner: str) -> Optional[str]:
        """Return cached wallet address if fresh, else None."""
        with self._cache_lock:
            entry = self._wallet_cache.get((master, owner))
            if entry is not None:
                addr, ts = entry
                if time.monotonic() - ts < WALLET_CACHE_TTL:
                    return addr
                # Expired -- remove
                del self._wallet_cache[(master, owner)]
        return None

    def _set_cached_wallet(self, master: str, owner: str, wallet_addr: str) -> None:
        """Store wallet address in cache with eviction."""
        with self._cache_lock:
            # Evict if over limit
            if len(self._wallet_cache) >= MAX_WALLET_CACHE:
                # Remove oldest 10%
                items = sorted(
                    self._wallet_cache.items(),
                    key=lambda x: x[1][1],
                )
                to_remove = len(items) // 10
                for key, _ in items[:max(to_remove, 1)]:
                    del self._wallet_cache[key]

            self._wallet_cache[(master, owner)] = (wallet_addr, time.monotonic())

    def invalidate_cache(self, jetton_master: Optional[str] = None) -> None:
        """
        Invalidate cached wallet addresses.

        Args:
            jetton_master: If provided, only invalidate for this master.
                          If None, clear all cached wallets.
        """
        with self._cache_lock:
            if jetton_master is None:
                self._wallet_cache.clear()
            else:
                to_remove = [
                    key for key in self._wallet_cache
                    if key[0] == jetton_master
                ]
                for key in to_remove:
                    del self._wallet_cache[key]

    def cache_size(self) -> int:
        """Return current cache size."""
        with self._cache_lock:
            return len(self._wallet_cache)
