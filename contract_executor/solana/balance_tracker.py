"""
NEUROARB Solana Balance Tracker

Tracks SOL and SPL token balances for the bot wallet on Solana.

Uses the Solana RPC API to query:
  - Native SOL balance (lamports)
  - SPL token account balances
  - All token accounts owned by the wallet

Includes a local cache with TTL to avoid excessive RPC calls.
"""

from __future__ import annotations

import asyncio
import logging
import time
from dataclasses import dataclass, field
from typing import Any, Optional

logger = logging.getLogger("neuroarb.solana.balance_tracker")


#  Constants

LAMPORTS_PER_SOL = 1_000_000_000
CACHE_TTL_SEC = 5.0  # Cache balances for 5 seconds
MAX_TOKEN_ACCOUNTS = 500  # Safety limit for getTokenAccountsByOwner


#  Data types

@dataclass
class TokenBalance:
    """Balance of a single SPL token account."""
    mint: str
    token_account: str
    amount: int          # raw amount in smallest units
    decimals: int
    ui_amount: str       # human-readable amount as string


@dataclass
class WalletBalances:
    """Complete wallet balance snapshot."""
    sol_lamports: int
    sol_ui: str
    tokens: dict[str, TokenBalance]  # mint -> TokenBalance
    timestamp: float


#  SolanaBalanceTracker

class SolanaBalanceTracker:
    """
    Tracks and caches Solana wallet balances.

    Provides methods to query SOL balance, individual token balances,
    and all token accounts. Results are cached with a configurable TTL
    to reduce RPC load.

    Usage:
        tracker = SolanaBalanceTracker(config={"rpc_url": "...", "commitment": "confirmed"})
        sol_balance = await tracker.get_sol_balance(pubkey)
        token_balance = await tracker.get_token_balance(token_account)
        all_tokens = await tracker.get_all_token_accounts(owner)
        await tracker.refresh()  # force cache refresh
    """

    def __init__(self, config: dict[str, Any]) -> None:
        """
        Initialize the balance tracker.

        Args:
            config: Dictionary with keys:
                - rpc_url: Solana RPC endpoint (str)
                - commitment: Commitment level, default "confirmed" (str)
                - cache_ttl: Cache TTL in seconds, default 5.0 (float)
        """
        self._rpc_url: str = config["rpc_url"]
        self._commitment: str = config.get("commitment", "confirmed")
        self._cache_ttl: float = config.get("cache_ttl", CACHE_TTL_SEC)

        # Lazy client
        self._client: Any = None

        # Cache
        self._sol_cache: dict[str, tuple[int, float]] = {}  # pubkey -> (lamports, timestamp)
        self._token_cache: dict[str, tuple[int, float]] = {}  # token_account -> (amount, timestamp)
        self._all_tokens_cache: dict[str, tuple[dict[str, TokenBalance], float]] = {}
        self._cache_lock = asyncio.Lock()

        logger.info(
            "SolanaBalanceTracker initialized",
            extra={
                "rpc_url": self._rpc_url[:40] + "...",
                "commitment": self._commitment,
                "cache_ttl": self._cache_ttl,
            },
        )

    #  Lazy client

    def _ensure_client(self) -> Any:
        """Lazily create the Solana async client."""
        if self._client is None:
            from solana.rpc.async_api import AsyncClient
            self._client = AsyncClient(self._rpc_url, commitment=self._commitment)
        return self._client

    #  SOL balance

    async def get_sol_balance(self, pubkey: str) -> int:
        """
        Get the native SOL balance for a wallet in lamports.

        Args:
            pubkey: Wallet public key string.

        Returns:
            Balance in lamports (1 SOL = 1_000_000_000 lamports).

        Raises:
            RuntimeError: If the RPC call fails.
        """
        # Check cache
        cached = self._sol_cache.get(pubkey)
        if cached is not None:
            balance, ts = cached
            if (time.monotonic() - ts) < self._cache_ttl:
                return balance

        client = self._ensure_client()

        try:
            from solders.pubkey import Pubkey  # type: ignore[import-untyped]
            pk = Pubkey.from_string(pubkey)
            resp = await client.get_balance(pk, commitment=self._commitment)

            if resp.value is None:
                raise RuntimeError(f"Failed to get SOL balance for {pubkey[:12]}..")

            balance = resp.value
            self._sol_cache[pubkey] = (balance, time.monotonic())

            logger.info(
                "SOL balance fetched",
                extra={
                    "pubkey": pubkey[:12],
                    "lamports": balance,
                    "sol": f"{balance / LAMPORTS_PER_SOL:.9f}",
                },
            )

            return balance

        except Exception as exc:
            logger.error(
                "Failed to get SOL balance",
                extra={"pubkey": pubkey[:12], "error": str(exc)},
            )
            raise RuntimeError(
                f"Failed to get SOL balance for {pubkey[:12]}..: {exc}"
            ) from exc

    #  Token balance (single account)

    async def get_token_balance(self, token_account: str) -> int:
        """
        Get the SPL token balance for a specific token account.

        Args:
            token_account: SPL token account pubkey string.

        Returns:
            Balance in token's smallest unit.

        Raises:
            RuntimeError: If the RPC call fails or account not found.
        """
        # Check cache
        cached = self._token_cache.get(token_account)
        if cached is not None:
            balance, ts = cached
            if (time.monotonic() - ts) < self._cache_ttl:
                return balance

        client = self._ensure_client()

        try:
            from solders.pubkey import Pubkey  # type: ignore[import-untyped]
            pk = Pubkey.from_string(token_account)
            resp = await client.get_token_account_balance(pk, commitment=self._commitment)

            if resp.value is None:
                raise RuntimeError(
                    f"Token account not found: {token_account[:12]}.."
                )

            amount_str = resp.value.amount
            amount = int(amount_str)
            self._token_cache[token_account] = (amount, time.monotonic())

            logger.info(
                "Token balance fetched",
                extra={
                    "token_account": token_account[:12],
                    "amount": amount,
                    "decimals": resp.value.decimals,
                    "ui_amount": resp.value.ui_amount_string,
                },
            )

            return amount

        except Exception as exc:
            logger.error(
                "Failed to get token balance",
                extra={"token_account": token_account[:12], "error": str(exc)},
            )
            raise RuntimeError(
                f"Failed to get token balance for {token_account[:12]}..: {exc}"
            ) from exc

    #  All token accounts

    async def get_all_token_accounts(self, owner: str) -> dict[str, TokenBalance]:
        """
        Get all SPL token accounts owned by a wallet.

        Args:
            owner: Wallet owner pubkey string.

        Returns:
            Dictionary mapping token mint -> TokenBalance.

        Raises:
            RuntimeError: If the RPC call fails.
        """
        # Check cache
        cached = self._all_tokens_cache.get(owner)
        if cached is not None:
            tokens, ts = cached
            if (time.monotonic() - ts) < self._cache_ttl:
                return dict(tokens)  # return copy

        client = self._ensure_client()

        try:
            from solders.pubkey import Pubkey  # type: ignore[import-untyped]
            from spl.token.constants import TOKEN_PROGRAM_ID  # type: ignore[import-untyped]

            owner_pk = Pubkey.from_string(owner)

            resp = await client.get_token_accounts_by_owner_json_parsed(
                owner_pk,
                opts={"programId": TOKEN_PROGRAM_ID},
                commitment=self._commitment,
            )

            if resp.value is None:
                logger.warning(
                    "No token accounts found",
                    extra={"owner": owner[:12]},
                )
                return {}

            tokens: dict[str, TokenBalance] = {}
            count = 0

            for account_info in resp.value:
                if count >= MAX_TOKEN_ACCOUNTS:
                    logger.warning(
                        "Token accounts limit reached",
                        extra={
                            "owner": owner[:12],
                            "limit": MAX_TOKEN_ACCOUNTS,
                        },
                    )
                    break

                try:
                    # Defensive access: verify each attribute exists
                    account = getattr(account_info, "account", None)
                    if account is None:
                        continue

                    data = getattr(account, "data", None)
                    if data is None:
                        continue

                    parsed = getattr(data, "parsed", None)
                    if not isinstance(parsed, dict):
                        continue

                    info = parsed.get("info")
                    if not isinstance(info, dict):
                        continue

                    token_amount = info.get("tokenAmount")
                    if not isinstance(token_amount, dict):
                        continue

                    mint = info.get("mint", "")
                    if not isinstance(mint, str) or not mint:
                        continue

                    amount_str = token_amount.get("amount", "0")
                    if not isinstance(amount_str, str):
                        amount_str = str(amount_str)

                    try:
                        amount = int(amount_str)
                    except (ValueError, TypeError):
                        logger.warning(
                            "Invalid token amount value",
                            extra={
                                "account": str(getattr(account_info, "pubkey", "?"))[:12],
                                "raw_amount": amount_str[:20],
                            },
                        )
                        continue

                    # Skip zero-balance accounts
                    if amount == 0:
                        continue

                    decimals_raw = token_amount.get("decimals", 0)
                    try:
                        decimals = int(decimals_raw)
                    except (ValueError, TypeError):
                        decimals = 0

                    ui_amount = str(token_amount.get("uiAmountString", "0"))

                    tokens[mint] = TokenBalance(
                        mint=mint,
                        token_account=str(account_info.pubkey),
                        amount=amount,
                        decimals=decimals,
                        ui_amount=ui_amount,
                    )
                    count += 1

                except Exception as parse_err:
                    logger.warning(
                        "Failed to parse token account",
                        extra={
                            "account": str(getattr(account_info, "pubkey", "?"))[:12],
                            "error": str(parse_err),
                            "error_type": type(parse_err).__name__,
                        },
                    )
                    continue

            self._all_tokens_cache[owner] = (tokens, time.monotonic())

            logger.info(
                "All token accounts fetched",
                extra={
                    "owner": owner[:12],
                    "total_accounts": count,
                    "non_zero": len(tokens),
                },
            )

            return dict(tokens)

        except Exception as exc:
            logger.error(
                "Failed to get token accounts",
                extra={"owner": owner[:12], "error": str(exc)},
            )
            raise RuntimeError(
                f"Failed to get token accounts for {owner[:12]}..: {exc}"
            ) from exc

    #  Cache refresh

    async def refresh(self) -> None:
        """
        Force-clear all cached balances.

        Next balance query will fetch fresh data from RPC.
        """
        async with self._cache_lock:
            self._sol_cache.clear()
            self._token_cache.clear()
            self._all_tokens_cache.clear()

        logger.info("Balance cache cleared")

    #  Full wallet snapshot

    async def get_wallet_snapshot(self, owner: str) -> WalletBalances:
        """
        Get a complete wallet balance snapshot (SOL + all tokens).

        Args:
            owner: Wallet owner pubkey string.

        Returns:
            WalletBalances with SOL and all token balances.
        """
        sol_balance, tokens = await asyncio.gather(
            self.get_sol_balance(owner),
            self.get_all_token_accounts(owner),
        )

        return WalletBalances(
            sol_lamports=sol_balance,
            sol_ui=f"{sol_balance / LAMPORTS_PER_SOL:.9f}",
            tokens=tokens,
            timestamp=time.time(),
        )

    #  Cleanup

    async def close(self) -> None:
        """Close the RPC client and clear caches."""
        if self._client is not None:
            await self._client.close()
            self._client = None

        self._sol_cache.clear()
        self._token_cache.clear()
        self._all_tokens_cache.clear()

        logger.info("SolanaBalanceTracker closed")
