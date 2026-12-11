"""
NEUROARB EVM Balance Tracker
Tracks contract and token balances with configurable cache refresh.

All balances in wei (integers). Supports ERC-20 and native token balances.
Provides profit withdrawal functionality.
"""

from __future__ import annotations

import json
import logging
import os
import threading
import time
from dataclasses import dataclass
from typing import Any, Dict, List, Optional

from ..txgate import ensure_open

logger = logging.getLogger("neuroarb.evm.balance_tracker")

# Path to ABI files
_ABI_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), "abi")

# Default cache refresh interval
DEFAULT_REFRESH_INTERVAL_SEC = 15.0


@dataclass
class BalanceSnapshot:
    """Snapshot of a balance at a specific time."""
    balance: int             # Balance in wei
    token: str               # Token address (or "native" for ETH/BNB/etc.)
    timestamp: float         # When this was fetched
    block_number: int        # Block at which balance was read


class EvmBalanceTracker:
    """
    Tracks contract balances for profit tokens and native gas token.

    Maintains a cache of ERC-20 and native balances for the arbitrage contract,
    with configurable refresh interval. Provides withdrawal functionality
    for extracting accumulated profits.
    """

    def __init__(
        self,
        chain_config: Dict[str, Any],
        contract_address: str,
        refresh_interval_sec: float = DEFAULT_REFRESH_INTERVAL_SEC,
    ) -> None:
        """
        Initialize balance tracker.

        Args:
            chain_config: Dict with:
                - rpc_url: RPC endpoint
                - chain: chain name
                - private_key: for signing withdrawal transactions (optional)
                - owner_address: address to withdraw profits to (optional)
            contract_address: Deployed SafeFlashArbitrage contract address.
            refresh_interval_sec: How often to auto-refresh balances (seconds).
        """
        self._chain = chain_config.get("chain", "unknown")
        self._rpc_url = chain_config.get("rpc_url", "")
        self._private_key = chain_config.get("private_key", "")
        self._owner_address = chain_config.get("owner_address", "")
        self._contract_address = contract_address
        self._refresh_interval = refresh_interval_sec

        self._w3 = None
        self._contract = None
        self._erc20_abi = None

        # Cache: token_address (lowercase) -> BalanceSnapshot
        self._cache: Dict[str, BalanceSnapshot] = {}
        self._cache_lock = threading.Lock()

        logger.info(
            "EvmBalanceTracker initialized",
            extra={
                "chain": self._chain,
                "contract": contract_address[:10] + "...",
                "refresh_sec": refresh_interval_sec,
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
                "web3 package required for EvmBalanceTracker. Install: pip install web3"
            ) from exc

        if not self._rpc_url:
            raise ValueError("rpc_url is required for EvmBalanceTracker")

        if self._rpc_url.startswith("ws"):
            self._w3 = Web3(Web3.WebsocketProvider(self._rpc_url))
        else:
            self._w3 = Web3(Web3.HTTPProvider(self._rpc_url))

        if not self._w3.is_connected():
            raise ConnectionError(f"Failed to connect to RPC: {self._rpc_url}")

        # Load ERC-20 ABI
        erc20_path = os.path.join(_ABI_DIR, "ERC20.json")
        try:
            with open(erc20_path, "r") as f:
                self._erc20_abi = json.load(f)
        except (FileNotFoundError, json.JSONDecodeError) as exc:
            raise RuntimeError(f"Failed to load ERC20 ABI: {exc}") from exc

        # Load contract ABI (for withdraw function)
        contract_abi_path = os.path.join(_ABI_DIR, "SafeFlashArbitrage.json")
        try:
            with open(contract_abi_path, "r") as f:
                contract_abi = json.load(f)
        except (FileNotFoundError, json.JSONDecodeError) as exc:
            raise RuntimeError(f"Failed to load contract ABI: {exc}") from exc

        self._contract = self._w3.eth.contract(
            address=self._w3.to_checksum_address(self._contract_address),
            abi=contract_abi,
        )

        return self._w3

    # Public: balance queries

    def get_contract_balance(self, token_address: str) -> int:
        """
        Get the contract's ERC-20 token balance.

        Uses cache if within refresh interval, otherwise fetches from chain.

        Args:
            token_address: ERC-20 token address.

        Returns:
            Balance in wei (token's smallest unit).
        """
        token_lower = token_address.lower()

        # Check cache
        cached = self._get_cached(token_lower)
        if cached is not None:
            return cached.balance

        # Fetch from chain
        w3 = self._ensure_web3()

        try:
            checksum_token = w3.to_checksum_address(token_address)
            checksum_contract = w3.to_checksum_address(self._contract_address)

            erc20 = w3.eth.contract(address=checksum_token, abi=self._erc20_abi)
            balance = erc20.functions.balanceOf(checksum_contract).call()
            block = w3.eth.block_number
        except Exception as exc:
            logger.error(
                "Failed to get token balance",
                extra={
                    "chain": self._chain,
                    "token": token_address[:10] + "...",
                    "error": str(exc)[:100],
                },
            )
            raise

        snapshot = BalanceSnapshot(
            balance=balance,
            token=token_address,
            timestamp=time.time(),
            block_number=block,
        )

        self._set_cached(token_lower, snapshot)

        return balance

    def get_native_balance(self) -> int:
        """
        Get the contract's native token balance (ETH/BNB/MATIC/etc.).

        Returns:
            Native balance in wei.
        """
        key = "native"

        cached = self._get_cached(key)
        if cached is not None:
            return cached.balance

        w3 = self._ensure_web3()

        try:
            checksum_contract = w3.to_checksum_address(self._contract_address)
            balance = w3.eth.get_balance(checksum_contract)
            block = w3.eth.block_number
        except Exception as exc:
            logger.error(
                "Failed to get native balance",
                extra={
                    "chain": self._chain,
                    "contract": self._contract_address[:10] + "...",
                    "error": str(exc)[:100],
                },
            )
            raise

        snapshot = BalanceSnapshot(
            balance=balance,
            token="native",
            timestamp=time.time(),
            block_number=block,
        )

        self._set_cached(key, snapshot)

        return balance

    def get_all_balances(self, token_list: List[str]) -> Dict[str, int]:
        """
        Get balances for multiple tokens at once.

        Args:
            token_list: List of ERC-20 token addresses.

        Returns:
            Dict mapping token address -> balance in wei.
            Includes "native" key for native token balance.
        """
        result: Dict[str, int] = {}

        # Fetch native balance
        try:
            result["native"] = self.get_native_balance()
        except Exception as exc:
            logger.warning("Failed to get native balance: %s", str(exc)[:80])
            result["native"] = 0

        # Fetch each token balance
        for token in token_list:
            try:
                result[token] = self.get_contract_balance(token)
            except Exception as exc:
                logger.warning(
                    "Failed to get balance for %s: %s",
                    token[:10] + "...", str(exc)[:80],
                )
                result[token] = 0

        return result

    # Public: profit withdrawal

    def withdraw_profit(
        self,
        token: str,
        amount: int,
        to_address: str,
    ) -> str:
        """
        Withdraw accumulated profit from the contract.

        Calls the contract's withdraw(token, amount) function.
        Only the contract owner can call this.

        Args:
            token: ERC-20 token address to withdraw.
            amount: Amount in wei to withdraw.
            to_address: Destination address (usually owner wallet).

        Returns:
            Transaction hash as hex string.

        Raises:
            ValueError: If private key or owner address not configured.
            Exception: If transaction fails.
        """
        if not self._private_key:
            raise ValueError("private_key required for withdrawal transactions")

        w3 = self._ensure_web3()

        try:
            from web3 import Account
        except ImportError:
            from eth_account import Account

        checksum_token = w3.to_checksum_address(token)
        account = Account.from_key(self._private_key)
        sender = account.address

        # Build withdraw transaction
        try:
            tx = self._contract.functions.withdraw(
                checksum_token, amount
            ).build_transaction({
                "from": sender,
                "nonce": w3.eth.get_transaction_count(sender),
                "gas": 0,  # Will be estimated
                "maxFeePerGas": 0,
                "maxPriorityFeePerGas": 0,
            })
        except Exception as exc:
            logger.error(
                "Failed to build withdraw tx",
                extra={
                    "chain": self._chain,
                    "token": token[:10] + "...",
                    "amount": str(amount),
                    "error": str(exc)[:100],
                },
            )
            raise

        # Estimate gas
        try:
            gas_estimate = w3.eth.estimate_gas(tx)
            tx["gas"] = (gas_estimate * 12) // 10  # 20% buffer
        except Exception as exc:
            logger.error("Withdraw gas estimation failed: %s", str(exc)[:100])
            raise

        # Get gas prices
        try:
            block = w3.eth.get_block("latest")
            base_fee = block.get("baseFeePerGas", w3.eth.gas_price)
            priority_fee = w3.eth.max_priority_fee if hasattr(w3.eth, "max_priority_fee") else 2_000_000_000
            tx["maxFeePerGas"] = base_fee * 2 + priority_fee
            tx["maxPriorityFeePerGas"] = priority_fee
        except Exception:
            # Fallback to legacy gas price
            tx.pop("maxFeePerGas", None)
            tx.pop("maxPriorityFeePerGas", None)
            tx["gasPrice"] = w3.eth.gas_price

        # Sign and send
        ensure_open()
        signed = w3.eth.account.sign_transaction(tx, self._private_key)
        ensure_open()
        tx_hash = w3.eth.send_raw_transaction(signed.raw_transaction)
        tx_hash_hex = tx_hash.hex()

        logger.info(
            "Withdraw transaction sent",
            extra={
                "chain": self._chain,
                "token": token[:10] + "...",
                "amount": str(amount),
                "tx_hash": tx_hash_hex,
                "to": to_address,
            },
        )

        # Invalidate cache for this token
        self._invalidate_cache(token.lower())

        return tx_hash_hex

    # Cache management

    def _get_cached(self, key: str) -> Optional[BalanceSnapshot]:
        """Get cached balance if within refresh interval."""
        with self._cache_lock:
            snapshot = self._cache.get(key)
            if snapshot is None:
                return None
            if time.time() - snapshot.timestamp > self._refresh_interval:
                del self._cache[key]
                return None
            return snapshot

    def _set_cached(self, key: str, snapshot: BalanceSnapshot) -> None:
        """Store balance snapshot in cache."""
        with self._cache_lock:
            self._cache[key] = snapshot

    def _invalidate_cache(self, key: str) -> None:
        """Remove a specific entry from cache."""
        with self._cache_lock:
            self._cache.pop(key, None)

    def invalidate_all(self) -> None:
        """Clear entire balance cache, forcing fresh reads."""
        with self._cache_lock:
            self._cache.clear()

        logger.debug("Balance cache cleared for %s", self._chain)
