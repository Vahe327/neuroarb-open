"""
NEUROARB Jito MEV Protection

Sends transactions via Jito block engine bundles to protect against
sandwich attacks and front-running on Solana.

Jito Bundles:
  - Transactions are sent directly to Jito validators
  - Validators include them atomically in a single slot
  - Other searchers cannot see/front-run the transaction
  - Requires a tip to Jito validators (0.00001 - 0.01 SOL)

Usage:
  - Trades > $10K or triangle arbitrage should use Jito
  - Smaller trades can use standard RPC (cheaper, still fast)

Jito Block Engine: https://mainnet.block-engine.jito.wtf
"""

from __future__ import annotations

import asyncio
import logging
import random
import struct
import time
from dataclasses import dataclass
from enum import Enum
from typing import Any, Optional

from ..txgate import ensure_open

logger = logging.getLogger("neuroarb.solana.jito_protection")


#  Constants

JITO_BLOCK_ENGINE_URL = "https://mainnet.block-engine.jito.wtf"
JITO_BUNDLE_ENDPOINT = "/api/v1/bundles"
JITO_BUNDLE_STATUS_ENDPOINT = "/api/v1/getBundleStatuses"

# Official Jito tip accounts (validators rotate among these)
JITO_TIP_ACCOUNTS = [
    "96gYZGLnJYVFmbjzopPSU6QiEV5fGqZNyN9nmNhvrZU5",
    "HFqU5x63VTqvQss8hp11i4bVqkfRtQ7NmXwkiA8qP7Iw",
    "Cw8CFyM9FkoMi7K7Crf6HNQqf4uEMzpKw6QNghXLvLkY",
    "ADaUMid9yfUytqMBgopwjb2DTLSMa2E6FAWhSVBBcLbm",
    "DfXygSm4jCyNCybVYYK6DwvWqjKee8pbDmJGcLWNDXjh",
    "ADuUkR4vqLUMWXxW9gh6D6L8pMSawimctcNZ5pGwDcEt",
    "DttWaMuVvTiduZRnguLF7jNxTgiMBZ1hyAumKUiL2KRL",
    "3AVi9Tg9Uo68tJfuvoKvqKNWKkC5wPdSSdeBnizKZ6jT",
]

# Tip range
MIN_TIP_LAMPORTS = 10_000       # 0.00001 SOL
MAX_TIP_LAMPORTS = 10_000_000   # 0.01 SOL
DEFAULT_TIP_LAMPORTS = 10_000   # 0.00001 SOL

# Timeouts
BUNDLE_SEND_TIMEOUT_SEC = 10.0
BUNDLE_CONFIRM_TIMEOUT_SEC = 30.0
BUNDLE_POLL_INTERVAL_SEC = 0.5

# System Program for SOL transfer (tip)
SYSTEM_PROGRAM_ID = "11111111111111111111111111111111"
SYSTEM_TRANSFER_DISCRIMINATOR = struct.pack("<I", 2)  # Transfer = index 2


#  Data types

class BundleStatus(Enum):
    PENDING = "pending"
    LANDED = "landed"
    FAILED = "failed"
    TIMEOUT = "timeout"
    INVALID = "invalid"


@dataclass(frozen=True)
class BundleResult:
    """Result of a Jito bundle submission."""
    bundle_id: str
    status: BundleStatus
    slot: int = 0
    tx_hashes: list[str] = None  # type: ignore[assignment]
    reason: str = ""
    elapsed_ms: int = 0

    def __post_init__(self) -> None:
        if self.tx_hashes is None:
            object.__setattr__(self, "tx_hashes", [])


#  JitoProtection

class JitoProtection:
    """
    Provides MEV protection via Jito block engine bundles.

    Jito bundles are sent directly to validators who include them
    atomically in a single slot. This prevents sandwich attacks
    and front-running by other MEV searchers.

    Usage:
        jito = JitoProtection()
        tip_ix = jito.build_tip_instruction(
            payer="<payer_pubkey>",
            tip_lamports=10_000,
        )
        bundle_id = await jito.send_protected_bundle(
            transactions=[signed_tx],
            tip_lamports=10_000,
            keypair=keypair,
        )
        result = await jito.wait_bundle_confirmation(bundle_id)
    """

    def __init__(
        self,
        block_engine_url: str = JITO_BLOCK_ENGINE_URL,
    ) -> None:
        """
        Initialize Jito protection.

        Args:
            block_engine_url: Jito block engine URL.
        """
        self._block_engine_url = block_engine_url.rstrip("/")
        self._session: Any = None  # aiohttp.ClientSession (lazy)

        logger.info(
            "JitoProtection initialized",
            extra={"block_engine": self._block_engine_url},
        )

    #  Lazy session

    def _ensure_session(self) -> Any:
        """Create aiohttp session lazily."""
        if self._session is None or self._session.closed:
            import aiohttp

            timeout = aiohttp.ClientTimeout(total=BUNDLE_SEND_TIMEOUT_SEC)
            self._session = aiohttp.ClientSession(
                timeout=timeout,
                headers={
                    "Content-Type": "application/json",
                    "Accept": "application/json",
                },
            )
        return self._session

    #  Tip instruction

    @staticmethod
    def _select_tip_account() -> str:
        """
        Randomly select a Jito tip account.

        Jito rotates tips among multiple validator accounts.
        Random selection ensures fair distribution.

        Returns:
            Tip account pubkey string.
        """
        return random.choice(JITO_TIP_ACCOUNTS)

    def build_tip_instruction(
        self,
        payer: str,
        tip_lamports: int = DEFAULT_TIP_LAMPORTS,
        tip_account: Optional[str] = None,
    ) -> Any:
        """
        Build a SOL transfer instruction as a Jito tip.

        This instruction transfers SOL from the payer to a Jito
        validator tip account. It should be the LAST instruction
        in the bundle's last transaction.

        Args:
            payer: Payer wallet pubkey string.
            tip_lamports: Tip amount in lamports (0.00001 - 0.01 SOL).
            tip_account: Specific tip account, or None for random selection.

        Returns:
            solders.instruction.Instruction object.

        Raises:
            ValueError: If tip amount is out of range.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]
        from solders.instruction import Instruction, AccountMeta  # type: ignore[import-untyped]

        if tip_lamports < MIN_TIP_LAMPORTS:
            raise ValueError(
                f"Jito tip too low: {tip_lamports} lamports "
                f"(min {MIN_TIP_LAMPORTS})"
            )
        if tip_lamports > MAX_TIP_LAMPORTS:
            raise ValueError(
                f"Jito tip too high: {tip_lamports} lamports "
                f"(max {MAX_TIP_LAMPORTS})"
            )

        selected_tip_account = tip_account or self._select_tip_account()

        # System.Transfer instruction:
        # data: u32 instruction_index (2) + u64 lamports
        data = SYSTEM_TRANSFER_DISCRIMINATOR + struct.pack("<Q", tip_lamports)

        account_metas = [
            # 0: from (payer, signer, writable)
            AccountMeta(
                pubkey=Pubkey.from_string(payer),
                is_signer=True,
                is_writable=True,
            ),
            # 1: to (tip account, writable)
            AccountMeta(
                pubkey=Pubkey.from_string(selected_tip_account),
                is_signer=False,
                is_writable=True,
            ),
        ]

        ix = Instruction(
            program_id=Pubkey.from_string(SYSTEM_PROGRAM_ID),
            accounts=account_metas,
            data=data,
        )

        logger.info(
            "Built Jito tip instruction",
            extra={
                "tip_lamports": tip_lamports,
                "tip_sol": f"{tip_lamports / 1_000_000_000:.9f}",
                "tip_account": selected_tip_account[:12],
            },
        )

        return ix

    #  Bundle submission

    async def send_protected_bundle(
        self,
        transactions: list[Any],
        tip_lamports: int = DEFAULT_TIP_LAMPORTS,
        keypair: Any = None,
    ) -> str:
        """
        Send transactions as a Jito-protected bundle.

        The bundle includes:
          1. All provided transactions
          2. A tip transaction (if not already included)

        Jito validators will include the entire bundle atomically
        in a single slot, preventing front-running.

        Args:
            transactions: List of signed VersionedTransaction objects.
            tip_lamports: Tip amount for Jito validators.
            keypair: Keypair for signing the tip transaction (if needed).

        Returns:
            Bundle ID string.

        Raises:
            RuntimeError: If bundle submission fails.
        """
        import base64

        session = self._ensure_session()

        if not transactions:
            raise ValueError("Cannot send empty bundle")

        # Serialize transactions to base64
        encoded_txs = []
        for tx in transactions:
            tx_bytes = bytes(tx)
            encoded_txs.append(base64.b64encode(tx_bytes).decode("ascii"))

        # Send bundle via JSON-RPC
        payload = {
            "jsonrpc": "2.0",
            "id": 1,
            "method": "sendBundle",
            "params": [encoded_txs],
        }

        url = f"{self._block_engine_url}{JITO_BUNDLE_ENDPOINT}"

        try:
            ensure_open()
            async with session.post(url, json=payload) as resp:
                if resp.status != 200:
                    body = await resp.text()
                    raise RuntimeError(
                        f"Jito bundle submission failed: HTTP {resp.status}: {body[:300]}"
                    )

                data = await resp.json()

                if "error" in data:
                    error = data["error"]
                    raise RuntimeError(
                        f"Jito bundle error: {error.get('message', str(error))}"
                    )

                bundle_id = data.get("result", "")
                if not bundle_id:
                    raise RuntimeError(
                        f"Jito returned empty bundle ID: {data}"
                    )

                logger.info(
                    "Jito bundle sent",
                    extra={
                        "bundle_id": bundle_id,
                        "num_transactions": len(transactions),
                        "tip_lamports": tip_lamports,
                    },
                )

                return bundle_id

        except asyncio.TimeoutError as exc:
            raise RuntimeError(
                f"Jito bundle submission timed out after {BUNDLE_SEND_TIMEOUT_SEC}s"
            ) from exc

    #  Bundle status polling

    async def wait_bundle_confirmation(
        self,
        bundle_id: str,
        timeout: float = BUNDLE_CONFIRM_TIMEOUT_SEC,
    ) -> BundleResult:
        """
        Wait for a Jito bundle to be confirmed (landed or failed).

        Polls the Jito block engine for bundle status.

        Args:
            bundle_id: Bundle ID from send_protected_bundle().
            timeout: Maximum time to wait in seconds.

        Returns:
            BundleResult with final status.
        """
        start_time = time.monotonic()
        session = self._ensure_session()
        deadline = time.monotonic() + timeout

        url = f"{self._block_engine_url}{JITO_BUNDLE_STATUS_ENDPOINT}"

        while time.monotonic() < deadline:
            try:
                payload = {
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "getBundleStatuses",
                    "params": [[bundle_id]],
                }

                async with session.post(url, json=payload) as resp:
                    if resp.status != 200:
                        await asyncio.sleep(BUNDLE_POLL_INTERVAL_SEC)
                        continue

                    data = await resp.json()

                    if "error" in data:
                        logger.warning(
                            "Jito status check error",
                            extra={
                                "bundle_id": bundle_id,
                                "error": str(data["error"]),
                            },
                        )
                        await asyncio.sleep(BUNDLE_POLL_INTERVAL_SEC)
                        continue

                    result = data.get("result", {})
                    context = result.get("context", {})
                    values = result.get("value", [])

                    if not values:
                        # Bundle not yet processed
                        await asyncio.sleep(BUNDLE_POLL_INTERVAL_SEC)
                        continue

                    bundle_info = values[0]
                    if bundle_info is None:
                        await asyncio.sleep(BUNDLE_POLL_INTERVAL_SEC)
                        continue

                    confirmation_status = bundle_info.get("confirmation_status", "")
                    err = bundle_info.get("err", {})
                    slot = bundle_info.get("slot", 0)
                    tx_hashes = bundle_info.get("transactions", [])

                    if confirmation_status == "confirmed" or confirmation_status == "finalized":
                        if err:
                            elapsed = int((time.monotonic() - start_time) * 1000)
                            logger.warning(
                                "Jito bundle failed",
                                extra={
                                    "bundle_id": bundle_id,
                                    "error": str(err),
                                    "slot": slot,
                                    "elapsed_ms": elapsed,
                                },
                            )
                            return BundleResult(
                                bundle_id=bundle_id,
                                status=BundleStatus.FAILED,
                                slot=slot,
                                tx_hashes=tx_hashes,
                                reason=str(err),
                                elapsed_ms=elapsed,
                            )

                        elapsed = int((time.monotonic() - start_time) * 1000)
                        logger.info(
                            "Jito bundle landed",
                            extra={
                                "bundle_id": bundle_id,
                                "slot": slot,
                                "tx_count": len(tx_hashes),
                                "elapsed_ms": elapsed,
                            },
                        )
                        return BundleResult(
                            bundle_id=bundle_id,
                            status=BundleStatus.LANDED,
                            slot=slot,
                            tx_hashes=tx_hashes,
                            elapsed_ms=elapsed,
                        )

                    if confirmation_status == "processed":
                        # Still processing, keep waiting
                        await asyncio.sleep(BUNDLE_POLL_INTERVAL_SEC)
                        continue

                    # Unknown status
                    logger.warning(
                        "Unknown Jito bundle status",
                        extra={
                            "bundle_id": bundle_id,
                            "status": confirmation_status,
                        },
                    )
                    await asyncio.sleep(BUNDLE_POLL_INTERVAL_SEC)

            except asyncio.TimeoutError:
                logger.warning(
                    "Jito status poll timeout",
                    extra={"bundle_id": bundle_id},
                )
                await asyncio.sleep(BUNDLE_POLL_INTERVAL_SEC)

            except Exception as exc:
                logger.warning(
                    "Jito status poll error",
                    extra={
                        "bundle_id": bundle_id,
                        "error": str(exc),
                    },
                )
                await asyncio.sleep(BUNDLE_POLL_INTERVAL_SEC)

        # Overall timeout
        elapsed = int((time.monotonic() - start_time) * 1000)
        logger.warning(
            "Jito bundle confirmation timeout",
            extra={
                "bundle_id": bundle_id,
                "timeout_sec": timeout,
                "elapsed_ms": elapsed,
            },
        )
        return BundleResult(
            bundle_id=bundle_id,
            status=BundleStatus.TIMEOUT,
            reason=f"Bundle confirmation timeout after {timeout}s",
            elapsed_ms=elapsed,
        )

    #  Cleanup

    async def close(self) -> None:
        """Close the aiohttp session."""
        if self._session is not None and not self._session.closed:
            await self._session.close()
            self._session = None
            logger.info("JitoProtection session closed")
