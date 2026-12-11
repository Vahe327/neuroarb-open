"""
NEUROARB Contract Executor -- TON Single Swap Executor

Executes single swaps via the atomic_swap.fc contract.

Contract: atomic_swap.fc
  Opcode: 0x1a2b3c4d (execute_swap)
  Supported DEXes: StonFi V2 (type=1), DeDust (type=2)
  Swap types: 0=TON->Jetton, 1=Jetton->TON, 2=Jetton->Jetton

Flow:
  1. Get contract seqno (replay protection)
  2. Calculate forward_ton_amount via ForwardOptimizer (or brain override)
  3. Calculate min_out from opportunity with slippage
  4. Build BOC message body via BocBuilder
  5. Send external message to our wallet -> contract
  6. Wait for result (poll contract state + tx history)
  7. Return TradeResult with profit/loss info

Key TON differences from EVM:
  - NO flash loans, use own funds
  - forward_ton_amount critical for gas
  - Results after 1-2 blocks (5-10 seconds)
  - No atomic multi-call (each message is separate)
  - MEV risk minimal

All amounts in nanotons (1 TON = 1_000_000_000 nanotons).
"""

import asyncio
import logging
import time
from dataclasses import dataclass, field
from typing import Any, Dict, Optional

from contract_executor.txgate import ensure_open
from contract_executor.ton.boc_builder import (
    BocBuilder,
    DEX_DEDUST,
    DEX_STONFI,
    SWAP_JETTON_TO_JETTON,
    SWAP_JETTON_TO_TON,
    SWAP_TON_TO_JETTON,
)
from contract_executor.ton.forward_optimizer import ForwardOptimizer

logger = logging.getLogger("ton_executor")

# Lazy imports for pytoniq
_LiteBalancer = None
_Address = None
_WalletV4R2 = None


def _ensure_pytoniq() -> None:
    """Lazily import pytoniq types."""
    global _LiteBalancer, _Address, _WalletV4R2
    if _LiteBalancer is None:
        from pytoniq import LiteBalancer, WalletV4R2  # type: ignore[import]
        from pytoniq_core import Address  # type: ignore[import]
        _LiteBalancer = LiteBalancer
        _Address = Address
        _WalletV4R2 = WalletV4R2


# Constants

# Default deadline offset (seconds from now)
DEFAULT_DEADLINE_OFFSET: int = 300  # 5 minutes

# Min forward in nanotons (below this almost always fails)
MIN_FORWARD_NANOTON: int = 150_000_000  # 0.15 TON

# Value buffer added on top of amount + forward (nanotons)
VALUE_BUFFER: int = 100_000_000  # 0.1 TON

# Wait for result polling
RESULT_POLL_INTERVAL: float = 3.0   # seconds between polls
RESULT_MAX_TIMEOUT: float = 60.0    # max seconds to wait

# Min balance to keep on contract (nanotons)
MIN_CONTRACT_RESERVE: int = 100_000_000  # 0.1 TON


# TradeResult

@dataclass
class TradeResult:
    """Result of a swap execution."""
    success: bool
    profit_nano: int = 0              # Profit in nanotons (can be negative)
    tx_hash: str = ""
    reason: str = ""                  # Human-readable result description
    execution_time_ms: int = 0        # Total execution time in milliseconds
    exit_code: int = 0                # TON VM exit code (0=success)
    forward_used: int = 0             # Forward amount actually used
    dex_type: int = 0
    swap_type: int = 0
    amount_in: int = 0                # Input amount
    amount_out: int = 0               # Output amount (0 if unknown)
    gas_used: int = 0                 # Approximate gas cost in nanotons


class TonSwapExecutor:
    """
    Executes single swaps via the atomic_swap.fc contract on TON.

    Handles the full lifecycle:
      1. Seqno check (replay protection)
      2. Forward amount optimization
      3. BOC construction
      4. Transaction sending
      5. Result waiting and verification

    Requires pytoniq for blockchain interaction.
    """

    def __init__(self, config: Dict[str, Any]) -> None:
        """
        Initialize the swap executor.

        Args:
            config: Configuration dict with keys:
                - contract_address: str -- atomic_swap.fc deployed address
                - wallet_address: str -- our wallet address (owner/brain)
                - wallet_key: bytes -- private key for signing
                - network: str -- "mainnet" or "testnet"
                - max_slippage_bps: int -- max slippage in basis points (default 300 = 3%)
                - deadline_offset: int -- seconds until deadline (default 300)
        """
        self._contract_address: str = config["contract_address"]
        self._wallet_address: str = config["wallet_address"]
        self._wallet_key: bytes = config["wallet_key"]
        self._network: str = config.get("network", "mainnet")
        self._max_slippage_bps: int = config.get("max_slippage_bps", 300)
        self._deadline_offset: int = config.get("deadline_offset", DEFAULT_DEADLINE_OFFSET)

        # Forward amount optimizer
        self._forward_optimizer = ForwardOptimizer()

        # Lazy-initialized LiteBalancer
        self._client: Optional[Any] = None
        self._client_lock = asyncio.Lock()

        # Track if connected
        self._connected: bool = False

        logger.info(
            "TonSwapExecutor initialized",
            extra={
                "contract": self._contract_address,
                "wallet": self._wallet_address,
                "network": self._network,
                "max_slippage_bps": self._max_slippage_bps,
                "deadline_offset": self._deadline_offset,
            },
        )

    # Connection

    async def connect(self) -> None:
        """
        Lazily initialize the pytoniq LiteBalancer connection.

        Safe to call multiple times -- will only connect once.
        """
        if self._client is not None:
            return

        async with self._client_lock:
            if self._client is not None:
                return

            _ensure_pytoniq()
            is_testnet = self._network == "testnet"

            client = _LiteBalancer.from_mainnet_config(
                trust_level=1
            ) if not is_testnet else _LiteBalancer.from_testnet_config(
                trust_level=1
            )
            await client.start_up()
            self._client = client
            self._connected = True

            logger.info(
                "TonSwapExecutor: LiteBalancer connected",
                extra={"network": self._network},
            )

    async def close(self) -> None:
        """Close the LiteBalancer connection."""
        if self._client is not None:
            try:
                await self._client.close_all()
            except Exception as exc:
                logger.warning(
                    "Error closing LiteBalancer",
                    extra={"error": str(exc)},
                )
            finally:
                self._client = None
                self._connected = False

    @property
    def is_connected(self) -> bool:
        """Whether the executor has an active connection."""
        return self._connected

    # Main: Execute Swap

    async def execute_swap(
        self,
        opportunity: Dict[str, Any],
        brain_decision: Optional[Dict[str, Any]] = None,
    ) -> TradeResult:
        """
        Execute a single swap via the atomic_swap.fc contract.

        Full flow:
          1. Ensure connected
          2. Get contract seqno
          3. Validate opportunity parameters
          4. Calculate forward_ton_amount
          5. Calculate min_out with slippage protection
          6. Build BOC message body
          7. Send transaction
          8. Wait for on-chain result
          9. Report outcome to forward optimizer

        Args:
            opportunity: Dict with swap parameters:
                - dex_type: int (1=StonFi, 2=DeDust)
                - swap_type: int (0=TON->Jetton, 1=Jetton->TON, 2=Jetton->Jetton)
                - amount: int (nanotons/nanojettons)
                - expected_out: int (expected output amount)
                - router_or_vault: str (DEX router/vault address)
                - token_wallet: str (jetton wallet address for the pool)
                - pool_address: str (optional, for forward optimizer)
            brain_decision: Optional brain ML decision with:
                - forward_override: int (nanotons, optional)
                - slippage_override_bps: int (optional)
                - should_execute: bool (if False, abort)
                - confidence: float

        Returns:
            TradeResult with success/failure info.
        """
        start_time = time.monotonic()

        # Check brain veto
        if brain_decision is not None:
            should_execute = brain_decision.get("should_execute", True)
            if not should_execute:
                confidence = brain_decision.get("confidence", 0.0)
                logger.info(
                    "Brain vetoed swap execution",
                    extra={"confidence": confidence},
                )
                return TradeResult(
                    success=False,
                    reason=f"Brain vetoed execution (confidence={confidence:.2f})",
                    execution_time_ms=self._elapsed_ms(start_time),
                )

        # Ensure connected
        await self.connect()

        # Extract params
        dex_type: int = opportunity["dex_type"]
        swap_type: int = opportunity["swap_type"]
        amount: int = opportunity["amount"]
        expected_out: int = opportunity["expected_out"]
        router_or_vault: str = opportunity["router_or_vault"]
        token_wallet: str = opportunity["token_wallet"]
        pool_address: str = opportunity.get("pool_address", "")

        logger.info(
            "Executing swap",
            extra={
                "dex_type": dex_type,
                "swap_type": swap_type,
                "amount": amount,
                "expected_out": expected_out,
                "router": router_or_vault[:20] + "...",
            },
        )

        # Step 1: Get seqno
        try:
            seqno = await self.get_seqno()
        except Exception as exc:
            logger.error("Failed to get seqno", extra={"error": str(exc)})
            return TradeResult(
                success=False,
                reason=f"Failed to get seqno: {exc}",
                execution_time_ms=self._elapsed_ms(start_time),
                dex_type=dex_type,
                swap_type=swap_type,
                amount_in=amount,
            )

        # Step 2: Calculate forward amount
        brain_forward = None
        if brain_decision is not None:
            brain_forward = brain_decision.get("forward_override")

        forward_amount = self._forward_optimizer.get_optimal_forward(
            dex_type=dex_type,
            swap_type=swap_type,
            pool_address=pool_address,
            is_multi_hop=False,
            brain_override=brain_forward,
        )

        # Enforce minimum
        if forward_amount < MIN_FORWARD_NANOTON:
            forward_amount = MIN_FORWARD_NANOTON

        # Step 3: Calculate min_out with slippage
        slippage_bps = self._max_slippage_bps
        if brain_decision is not None:
            slippage_bps = brain_decision.get("slippage_override_bps", slippage_bps)

        # min_out = expected_out * (1 - slippage)
        # Using integer arithmetic to avoid float
        min_out = expected_out * (10000 - slippage_bps) // 10000
        if min_out < 0:
            min_out = 0

        # Step 4: Calculate deadline
        deadline = int(time.time()) + self._deadline_offset

        # Step 5: Build BOC
        try:
            boc_bytes = BocBuilder.encode_swap_body(
                seqno=seqno,
                dex_type=dex_type,
                swap_type=swap_type,
                amount=amount,
                min_out=min_out,
                deadline=deadline,
                forward_amount=forward_amount,
                router_or_vault=router_or_vault,
                token_wallet=token_wallet,
            )
        except Exception as exc:
            logger.error("Failed to build swap BOC", extra={"error": str(exc)})
            return TradeResult(
                success=False,
                reason=f"Failed to build BOC: {exc}",
                execution_time_ms=self._elapsed_ms(start_time),
                dex_type=dex_type,
                swap_type=swap_type,
                amount_in=amount,
                forward_used=forward_amount,
            )

        # Step 6: Calculate value to send
        total_value = BocBuilder.compute_swap_value(
            swap_type=swap_type,
            amount=amount,
            forward_amount=forward_amount,
        )

        # Step 7: Send transaction
        try:
            tx_hash = await self._send_to_contract(boc_bytes, total_value)
        except Exception as exc:
            logger.error("Failed to send swap transaction", extra={"error": str(exc)})
            return TradeResult(
                success=False,
                reason=f"Failed to send transaction: {exc}",
                execution_time_ms=self._elapsed_ms(start_time),
                dex_type=dex_type,
                swap_type=swap_type,
                amount_in=amount,
                forward_used=forward_amount,
            )

        logger.info(
            "Swap transaction sent, waiting for result",
            extra={
                "tx_hash": tx_hash,
                "seqno": seqno,
                "forward": forward_amount,
                "min_out": min_out,
            },
        )

        # Step 8: Wait for result
        result = await self.wait_for_result(
            tx_hash=tx_hash,
            timeout=RESULT_MAX_TIMEOUT,
            seqno_before=seqno,
        )

        # Fill in known fields
        result.dex_type = dex_type
        result.swap_type = swap_type
        result.amount_in = amount
        result.forward_used = forward_amount
        result.execution_time_ms = self._elapsed_ms(start_time)

        # Step 9: Report to forward optimizer
        self._forward_optimizer.learn_from_result(
            dex_type=dex_type,
            swap_type=swap_type,
            forward_used=forward_amount,
            success=result.success,
            exit_code=result.exit_code,
            pool_address=pool_address,
        )

        if result.success:
            logger.info(
                "Swap completed successfully",
                extra={
                    "tx_hash": result.tx_hash,
                    "profit_nano": result.profit_nano,
                    "execution_ms": result.execution_time_ms,
                },
            )
        else:
            logger.warning(
                "Swap failed",
                extra={
                    "tx_hash": result.tx_hash,
                    "reason": result.reason,
                    "exit_code": result.exit_code,
                    "execution_ms": result.execution_time_ms,
                },
            )

        return result

    # Contract Interaction: get_seqno

    async def get_seqno(self) -> int:
        """
        Get the current sequence number from the contract.

        Calls the get_seqno() get-method on the atomic_swap contract.

        Returns:
            Current seqno value.

        Raises:
            ConnectionError: If liteserver is unreachable.
            ValueError: If contract doesn't have get_seqno method.
        """
        await self.connect()
        _ensure_pytoniq()

        try:
            contract_addr = _Address(self._contract_address)
            result = await self._client.run_get_method(
                address=contract_addr,
                method="get_seqno",
                stack=[],
            )

            if not result or len(result) == 0:
                raise ValueError("get_seqno returned empty result")

            seqno = int(result[0])
            logger.debug("Contract seqno fetched", extra={"seqno": seqno})
            return seqno

        except ValueError:
            raise
        except Exception as exc:
            raise ConnectionError(f"Failed to get seqno: {exc}") from exc

    # Contract Interaction: get_stats

    async def get_stats(self) -> Dict[str, int]:
        """
        Get contract statistics via get_stats() get-method.

        Returns:
            Dict with keys: trades, profit, locked, seqno.
        """
        await self.connect()
        _ensure_pytoniq()

        try:
            contract_addr = _Address(self._contract_address)
            result = await self._client.run_get_method(
                address=contract_addr,
                method="get_stats",
                stack=[],
            )

            if not result or len(result) < 4:
                raise ValueError("get_stats returned insufficient data")

            return {
                "trades": int(result[0]),
                "profit": int(result[1]),
                "locked": int(result[2]),
                "seqno": int(result[3]),
            }
        except Exception as exc:
            raise ConnectionError(f"Failed to get stats: {exc}") from exc

    # Wait For Result

    async def wait_for_result(
        self,
        tx_hash: str,
        timeout: float = RESULT_MAX_TIMEOUT,
        seqno_before: Optional[int] = None,
    ) -> TradeResult:
        """
        Wait for the swap transaction result by monitoring contract state.

        Strategy:
          - Poll contract seqno every RESULT_POLL_INTERVAL seconds
          - If seqno increments, the transaction was processed
          - Check if contract is still locked (indicates failure mid-execution)
          - Check stats for trade count increment

        Args:
            tx_hash: Transaction hash to track.
            timeout: Maximum seconds to wait.
            seqno_before: Seqno before sending (to detect processing).

        Returns:
            TradeResult with success/failure determination.
        """
        _ensure_pytoniq()
        start = time.monotonic()

        while time.monotonic() - start < timeout:
            await asyncio.sleep(RESULT_POLL_INTERVAL)

            try:
                stats = await self.get_stats()
                current_seqno = stats["seqno"]
                is_locked = stats["locked"]

                # If seqno advanced past our send, transaction was processed
                if seqno_before is not None and current_seqno > seqno_before:
                    if is_locked:
                        # Contract still locked -- should not happen after processing
                        # This indicates a failure that didn't unlock
                        return TradeResult(
                            success=False,
                            tx_hash=tx_hash,
                            reason="Contract remained locked after seqno advance (possible revert)",
                            exit_code=-1,
                        )

                    # Transaction processed, seqno advanced, unlocked = success
                    # We can't determine exact profit from contract alone
                    # (need to compare balances before/after or read events)
                    return TradeResult(
                        success=True,
                        tx_hash=tx_hash,
                        reason="Swap processed (seqno advanced, contract unlocked)",
                    )

            except Exception as exc:
                logger.warning(
                    "Error polling contract state",
                    extra={"error": str(exc), "elapsed": time.monotonic() - start},
                )
                # Continue polling -- transient errors are expected

        # Timeout
        return TradeResult(
            success=False,
            tx_hash=tx_hash,
            reason=f"Timeout waiting for result after {timeout}s",
            exit_code=-2,
        )

    # Send Transaction

    async def _send_to_contract(self, body_boc: bytes, value: int) -> str:
        """
        Send an internal message to the contract via our wallet.

        Args:
            body_boc: BOC-encoded message body.
            value: TON value to attach in nanotons.

        Returns:
            Transaction hash as hex string.

        Raises:
            ConnectionError: If sending fails.
        """
        _ensure_pytoniq()

        try:
            from pytoniq_core import Cell  # type: ignore[import]

            contract_addr = _Address(self._contract_address)
            body_cell = Cell.from_boc(body_boc)
            if isinstance(body_cell, list):
                body_cell = body_cell[0]

            # Create wallet instance
            wallet = await _WalletV4R2.from_private_key(
                provider=self._client,
                private_key=self._wallet_key,
            )

            # Send internal message: wallet -> contract
            ensure_open()
            tx_hash = await wallet.transfer(
                destination=contract_addr,
                amount=value,
                body=body_cell,
            )

            tx_hash_hex = tx_hash.hex() if isinstance(tx_hash, bytes) else str(tx_hash)
            return tx_hash_hex

        except Exception as exc:
            raise ConnectionError(f"Failed to send to contract: {exc}") from exc

    # Utility

    @staticmethod
    def _elapsed_ms(start: float) -> int:
        """Calculate elapsed milliseconds since start."""
        return int((time.monotonic() - start) * 1000)

    @property
    def forward_optimizer(self) -> ForwardOptimizer:
        """Access the forward optimizer (for stats/debugging)."""
        return self._forward_optimizer
