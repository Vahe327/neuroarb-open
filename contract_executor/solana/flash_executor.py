"""
NEUROARB Solana Flash Executor

Orchestrates the full flash arbitrage transaction on Solana:
  ComputeBudget -> PreSnapshot -> FlashBorrow -> Swaps -> FlashRepay -> PostVerify

All instructions are packed into a single atomic transaction.
If the post-trade verify fails, the entire TX reverts -- no funds lost.
"""

from __future__ import annotations

import asyncio
import logging
import struct
import time
from dataclasses import dataclass, field
from decimal import Decimal
from enum import Enum
from pathlib import Path
from typing import Any, Optional, Sequence

from ..txgate import ensure_open

logger = logging.getLogger("neuroarb.solana.flash_executor")


#  Data types

class TradeStatus(Enum):
    SUCCESS = "success"
    REVERTED = "reverted"
    TIMEOUT = "timeout"
    SIMULATION_FAILED = "simulation_failed"
    BUILD_FAILED = "build_failed"
    SEND_FAILED = "send_failed"


@dataclass(frozen=True)
class TradeResult:
    """Result of a flash arbitrage execution."""
    success: bool
    status: TradeStatus
    profit_lamports: int = 0
    tx_hash: str = ""
    reason: str = ""
    compute_units_used: int = 0
    slot: int = 0
    elapsed_ms: int = 0


@dataclass
class SwapHop:
    """A single swap hop in the arbitrage route."""
    input_mint: str
    output_mint: str
    amount_in: int  # lamports / token smallest unit
    min_amount_out: int
    slippage_bps: int = 50  # 0.5% default


@dataclass
class ArbitrageOpportunity:
    """Opportunity descriptor passed from the detector."""
    opportunity_id: str
    hops: list[SwapHop]
    flash_loan_mint: str
    flash_loan_amount: int
    expected_profit: int  # in token smallest units
    min_profit: int
    use_jito: bool = False
    priority_fee_micro_lamports: int = 5000


@dataclass
class BrainDecision:
    """Decision from the brain ML module."""
    execute: bool
    confidence: float
    recommended_slippage_bps: int = 50
    recommended_priority_fee: int = 5000
    reason: str = ""


#  Compute Budget constants

# ComputeBudget program ID
COMPUTE_BUDGET_PROGRAM_ID = "ComputeBudget111111111111111111111111111111"

# Instruction discriminators
SET_COMPUTE_UNIT_LIMIT_DISCRIMINATOR = 2   # u8
SET_COMPUTE_UNIT_PRICE_DISCRIMINATOR = 3   # u8

# Limits
DEFAULT_CU_LIMIT = 200_000
TRIANGLE_CU_LIMIT = 800_000
MAX_CU_LIMIT = 1_400_000
MIN_PRIORITY_FEE = 1_000        # micro-lamports per CU
MAX_PRIORITY_FEE = 50_000       # micro-lamports per CU
DEFAULT_PRIORITY_FEE = 5_000


class SolanaFlashExecutor:
    """
    Orchestrates flash arbitrage transactions on Solana.

    Flow:
      1. Build compute budget instructions (CU limit + priority fee)
      2. Build pre-trade snapshot instruction (records balance before)
      3. Build flash borrow instruction (MarginFi, 0% fee)
      4. Build swap instructions for each hop (Jupiter V6)
      5. Build flash repay instruction
      6. Build post-trade verify instruction (reverts if no profit)
      7. Simulate the full transaction
      8. Send via Jito bundle or normal RPC
      9. Wait for confirmation
    """

    def __init__(self, config: dict[str, Any]) -> None:
        """
        Initialize the Solana flash executor.

        Args:
            config: Dictionary with keys:
                - rpc_url: Solana RPC endpoint (str)
                - keypair_path: Path to keypair JSON file (str)
                - program_id: Our flash_arb program ID (str)
                - ws_url: Optional WebSocket URL for subscriptions (str)
                - commitment: Commitment level, default "confirmed" (str)
                - skip_preflight: Skip preflight simulation, default False (bool)
                - max_retries: Max send retries, default 3 (int)
        """
        self._rpc_url: str = config["rpc_url"]
        self._keypair_path: str = config["keypair_path"]
        self._program_id: str = config["program_id"]
        self._ws_url: str = config.get("ws_url", self._rpc_url.replace("https://", "wss://"))
        self._commitment: str = config.get("commitment", "confirmed")
        self._skip_preflight: bool = config.get("skip_preflight", False)
        self._max_retries: int = config.get("max_retries", 3)

        # Lazy-loaded Solana SDK objects
        self._client: Any = None
        self._keypair: Any = None
        self._pubkey: Any = None

        # Sub-components (lazy-initialized)
        self._jupiter: Any = None
        self._flash_loan: Any = None
        self._snapshot: Any = None
        self._balance_tracker: Any = None
        self._jito: Any = None

        logger.info(
            "SolanaFlashExecutor initialized",
            extra={
                "program_id": self._program_id,
                "rpc_url": self._rpc_url[:40] + "...",
                "commitment": self._commitment,
            },
        )

    #  Lazy initialization

    def _ensure_client(self) -> None:
        """Lazily initialize the Solana async client and keypair."""
        if self._client is not None:
            return

        from solana.rpc.async_api import AsyncClient
        from solders.keypair import Keypair  # type: ignore[import-untyped]
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]

        self._client = AsyncClient(self._rpc_url, commitment=self._commitment)

        keypair_path = Path(self._keypair_path).expanduser()
        if not keypair_path.exists():
            raise FileNotFoundError(f"Keypair file not found: {keypair_path}")

        import json
        with open(keypair_path, "r") as f:
            secret_bytes = bytes(json.load(f))
        self._keypair = Keypair.from_bytes(secret_bytes)
        self._pubkey = self._keypair.pubkey()

        logger.info(
            "Solana client initialized",
            extra={"pubkey": str(self._pubkey)},
        )

    def _ensure_subcomponents(self) -> None:
        """Lazily initialize all sub-components."""
        if self._jupiter is not None:
            return

        from contract_executor.solana.jupiter_builder import JupiterBuilder
        from contract_executor.solana.flash_loan_builder import FlashLoanBuilder
        from contract_executor.solana.snapshot_manager import SnapshotManager
        from contract_executor.solana.balance_tracker import SolanaBalanceTracker
        from contract_executor.solana.jito_protection import JitoProtection

        self._jupiter = JupiterBuilder()
        self._flash_loan = FlashLoanBuilder()
        self._snapshot = SnapshotManager(program_id=self._program_id)
        self._balance_tracker = SolanaBalanceTracker(config={
            "rpc_url": self._rpc_url,
            "commitment": self._commitment,
        })
        self._jito = JitoProtection()

    #  Compute Budget instructions

    def _build_set_compute_unit_limit_ix(self, units: int) -> Any:
        """
        Build ComputeBudget.SetComputeUnitLimit instruction.

        Args:
            units: Compute unit limit (max 1_400_000).

        Returns:
            Instruction object.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]
        from solders.instruction import Instruction, AccountMeta  # type: ignore[import-untyped]

        clamped = max(DEFAULT_CU_LIMIT, min(units, MAX_CU_LIMIT))
        # Layout: u8 discriminator (2) + u32 units
        data = struct.pack("<BI", SET_COMPUTE_UNIT_LIMIT_DISCRIMINATOR, clamped)

        return Instruction(
            program_id=Pubkey.from_string(COMPUTE_BUDGET_PROGRAM_ID),
            accounts=[],
            data=data,
        )

    def _build_set_compute_unit_price_ix(self, micro_lamports: int) -> Any:
        """
        Build ComputeBudget.SetComputeUnitPrice instruction.

        Args:
            micro_lamports: Price in micro-lamports per compute unit.

        Returns:
            Instruction object.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]
        from solders.instruction import Instruction  # type: ignore[import-untyped]

        clamped = max(MIN_PRIORITY_FEE, min(micro_lamports, MAX_PRIORITY_FEE))
        # Layout: u8 discriminator (3) + u64 micro_lamports
        data = struct.pack("<BQ", SET_COMPUTE_UNIT_PRICE_DISCRIMINATOR, clamped)

        return Instruction(
            program_id=Pubkey.from_string(COMPUTE_BUDGET_PROGRAM_ID),
            accounts=[],
            data=data,
        )

    #  Pre/Post snapshot instructions (delegated to SnapshotManager)

    def build_pre_snapshot_ix(self, trade_id: int, token_account: str) -> Any:
        """
        Build pre-trade snapshot instruction.

        Records the token balance before the arbitrage swaps.

        Args:
            trade_id: Unique trade identifier (u64).
            token_account: SPL token account pubkey to snapshot.

        Returns:
            Instruction object.
        """
        self._ensure_client()
        self._ensure_subcomponents()

        return self._snapshot.build_pre_trade_snapshot(
            trade_id=trade_id,
            token_accounts=[token_account],
            authority=str(self._pubkey),
        )

    def build_post_verify_ix(
        self,
        trade_id: int,
        token_account: str,
        min_profit: int,
        hops: int,
    ) -> Any:
        """
        Build post-trade verify instruction.

        Compares balance after swaps with the snapshot. If profit < min_profit,
        the instruction fails and the ENTIRE transaction reverts.

        Args:
            trade_id: Must match the pre-snapshot trade_id.
            token_account: Same SPL token account as pre-snapshot.
            min_profit: Minimum profit in token smallest units.
            hops: Number of swap hops (for statistics).

        Returns:
            Instruction object.
        """
        self._ensure_client()
        self._ensure_subcomponents()

        return self._snapshot.build_post_trade_verify(
            trade_id=trade_id,
            token_accounts=[token_account],
            min_profit=min_profit,
            route_hops=hops,
            authority=str(self._pubkey),
        )

    #  Full execution flow

    async def execute_triangle(
        self,
        opportunity: ArbitrageOpportunity,
        brain_decision: BrainDecision,
    ) -> TradeResult:
        """
        Execute a triangle (or multi-hop) flash arbitrage on Solana.

        Full flow:
          1. Validate brain decision
          2. Build compute budget instructions
          3. Build pre-trade snapshot
          4. Build flash borrow (MarginFi)
          5. Build swap instructions for each hop (Jupiter V6)
          6. Build flash repay
          7. Build post-trade verify
          8. Simulate the full transaction
          9. Send via Jito bundle (if enabled) or normal RPC
          10. Wait for confirmation

        Args:
            opportunity: The arbitrage opportunity from the detector.
            brain_decision: The brain ML decision (execute/confidence/params).

        Returns:
            TradeResult with success status, profit, tx_hash, etc.
        """
        start_time = time.monotonic()
        trade_id = int(time.time() * 1000) & 0xFFFFFFFFFFFFFFFF  # u64

        logger.info(
            "Executing Solana flash arbitrage",
            extra={
                "opportunity_id": opportunity.opportunity_id,
                "trade_id": trade_id,
                "hops": len(opportunity.hops),
                "flash_loan_mint": opportunity.flash_loan_mint,
                "flash_loan_amount": opportunity.flash_loan_amount,
                "expected_profit": opportunity.expected_profit,
                "min_profit": opportunity.min_profit,
                "brain_confidence": brain_decision.confidence,
                "use_jito": opportunity.use_jito,
            },
        )

        # Step 0: Validate brain decision
        if not brain_decision.execute:
            logger.info(
                "Brain rejected execution",
                extra={
                    "opportunity_id": opportunity.opportunity_id,
                    "reason": brain_decision.reason,
                    "confidence": brain_decision.confidence,
                },
            )
            return TradeResult(
                success=False,
                status=TradeStatus.BUILD_FAILED,
                reason=f"Brain rejected: {brain_decision.reason}",
                elapsed_ms=_elapsed_ms(start_time),
            )

        try:
            self._ensure_client()
            self._ensure_subcomponents()
        except Exception as exc:
            logger.error(
                "Failed to initialize Solana client",
                extra={"error": str(exc)},
            )
            return TradeResult(
                success=False,
                status=TradeStatus.BUILD_FAILED,
                reason=f"Client init failed: {exc}",
                elapsed_ms=_elapsed_ms(start_time),
            )

        # Step 1: Determine compute budget and priority fee
        num_hops = len(opportunity.hops)
        cu_limit = self._estimate_cu_limit(num_hops)
        priority_fee = max(
            brain_decision.recommended_priority_fee,
            opportunity.priority_fee_micro_lamports,
        )
        priority_fee = max(MIN_PRIORITY_FEE, min(priority_fee, MAX_PRIORITY_FEE))

        # Step 2: Build all instructions
        try:
            instructions = await self._build_all_instructions(
                opportunity=opportunity,
                brain_decision=brain_decision,
                trade_id=trade_id,
                cu_limit=cu_limit,
                priority_fee=priority_fee,
            )
        except Exception as exc:
            logger.error(
                "Failed to build transaction instructions",
                extra={
                    "opportunity_id": opportunity.opportunity_id,
                    "trade_id": trade_id,
                    "error": str(exc),
                },
            )
            return TradeResult(
                success=False,
                status=TradeStatus.BUILD_FAILED,
                reason=f"Build failed: {exc}",
                elapsed_ms=_elapsed_ms(start_time),
            )

        # Step 3: Build and simulate the transaction
        try:
            tx = await self._build_transaction(instructions)
        except Exception as exc:
            logger.error(
                "Failed to build transaction object",
                extra={
                    "opportunity_id": opportunity.opportunity_id,
                    "error": str(exc),
                },
            )
            return TradeResult(
                success=False,
                status=TradeStatus.BUILD_FAILED,
                reason=f"TX build failed: {exc}",
                elapsed_ms=_elapsed_ms(start_time),
            )

        # Step 4: Simulate before sending
        sim_result = await self._simulate_transaction(tx)
        if not sim_result["success"]:
            logger.warning(
                "Transaction simulation failed",
                extra={
                    "opportunity_id": opportunity.opportunity_id,
                    "trade_id": trade_id,
                    "error": sim_result.get("error", "unknown"),
                    "logs": sim_result.get("logs", [])[-5:],
                },
            )
            return TradeResult(
                success=False,
                status=TradeStatus.SIMULATION_FAILED,
                reason=f"Simulation failed: {sim_result.get('error', 'unknown')}",
                compute_units_used=sim_result.get("units_consumed", 0),
                elapsed_ms=_elapsed_ms(start_time),
            )

        logger.info(
            "Simulation passed",
            extra={
                "opportunity_id": opportunity.opportunity_id,
                "trade_id": trade_id,
                "units_consumed": sim_result.get("units_consumed", 0),
            },
        )

        # Step 5: Send transaction
        try:
            tx_hash = await self._send_transaction(
                tx=tx,
                use_jito=opportunity.use_jito,
            )
        except Exception as exc:
            logger.error(
                "Failed to send transaction",
                extra={
                    "opportunity_id": opportunity.opportunity_id,
                    "trade_id": trade_id,
                    "error": str(exc),
                },
            )
            return TradeResult(
                success=False,
                status=TradeStatus.SEND_FAILED,
                reason=f"Send failed: {exc}",
                elapsed_ms=_elapsed_ms(start_time),
            )

        logger.info(
            "Transaction sent",
            extra={
                "opportunity_id": opportunity.opportunity_id,
                "trade_id": trade_id,
                "tx_hash": tx_hash,
                "use_jito": opportunity.use_jito,
            },
        )

        # Step 6: Wait for confirmation
        result = await self._wait_for_confirmation(
            tx_hash=tx_hash,
            trade_id=trade_id,
            opportunity=opportunity,
            start_time=start_time,
        )

        logger.info(
            "Trade completed",
            extra={
                "opportunity_id": opportunity.opportunity_id,
                "trade_id": trade_id,
                "success": result.success,
                "status": result.status.value,
                "profit_lamports": result.profit_lamports,
                "tx_hash": result.tx_hash,
                "compute_units_used": result.compute_units_used,
                "elapsed_ms": result.elapsed_ms,
            },
        )

        return result

    #  Internal: build all instructions

    async def _build_all_instructions(
        self,
        opportunity: ArbitrageOpportunity,
        brain_decision: BrainDecision,
        trade_id: int,
        cu_limit: int,
        priority_fee: int,
    ) -> list[Any]:
        """Build the full instruction list for the atomic transaction."""
        instructions: list[Any] = []

        # IX 0: SetComputeUnitLimit
        instructions.append(self._build_set_compute_unit_limit_ix(cu_limit))

        # IX 1: SetComputeUnitPrice (priority fee)
        instructions.append(self._build_set_compute_unit_price_ix(priority_fee))

        # IX 2: Pre-trade snapshot
        # The token account for the flash loan mint (our starting/ending token)
        token_account = await self._get_or_create_token_account(
            opportunity.flash_loan_mint
        )
        pre_ix = self._snapshot.build_pre_trade_snapshot(
            trade_id=trade_id,
            token_accounts=[str(token_account)],
            authority=str(self._pubkey),
        )
        instructions.append(pre_ix)

        # IX 3: Flash borrow from MarginFi
        marginfi_accounts = await self._flash_loan.get_marginfi_accounts(
            token_mint=opportunity.flash_loan_mint,
            rpc_client=self._client,
            borrower=str(self._pubkey),
        )
        borrow_ix = self._flash_loan.build_flash_borrow_ix(
            token_mint=opportunity.flash_loan_mint,
            amount=opportunity.flash_loan_amount,
            accounts=marginfi_accounts,
            borrower=str(self._pubkey),
        )
        instructions.append(borrow_ix)

        # IX 4..N: Swap instructions for each hop
        slippage = brain_decision.recommended_slippage_bps
        for i, hop in enumerate(opportunity.hops):
            hop_slippage = slippage if slippage > 0 else hop.slippage_bps
            quote = await self._jupiter.get_quote(
                input_mint=hop.input_mint,
                output_mint=hop.output_mint,
                amount=hop.amount_in,
                slippage_bps=hop_slippage,
            )
            if quote is None:
                raise RuntimeError(
                    f"Jupiter quote failed for hop {i}: "
                    f"{hop.input_mint[:8]}.. -> {hop.output_mint[:8]}.."
                )

            swap_ixs = await self._jupiter.get_swap_instructions(
                quote=quote,
                user_pubkey=str(self._pubkey),
            )
            instructions.extend(swap_ixs)

        # IX N+1: Flash repay to MarginFi
        repay_ix = self._flash_loan.build_flash_repay_ix(
            token_mint=opportunity.flash_loan_mint,
            amount=opportunity.flash_loan_amount,
            accounts=marginfi_accounts,
            borrower=str(self._pubkey),
        )
        instructions.append(repay_ix)

        # IX N+2: Post-trade verify (reverts entire TX if no profit)
        post_ix = self._snapshot.build_post_trade_verify(
            trade_id=trade_id,
            token_accounts=[str(token_account)],
            min_profit=opportunity.min_profit,
            route_hops=len(opportunity.hops),
            authority=str(self._pubkey),
        )
        instructions.append(post_ix)

        logger.info(
            "Built instruction set",
            extra={
                "trade_id": trade_id,
                "total_instructions": len(instructions),
                "cu_limit": cu_limit,
                "priority_fee": priority_fee,
                "hops": len(opportunity.hops),
            },
        )

        return instructions

    #  Internal: transaction building and simulation

    async def _build_transaction(self, instructions: list[Any]) -> Any:
        """Build a VersionedTransaction with all instructions."""
        from solders.message import MessageV0  # type: ignore[import-untyped]
        from solders.transaction import VersionedTransaction  # type: ignore[import-untyped]
        from solders.hash import Hash  # type: ignore[import-untyped]

        # Get recent blockhash
        resp = await self._client.get_latest_blockhash(commitment=self._commitment)
        blockhash = resp.value.blockhash

        # Build message
        msg = MessageV0.try_compile(
            payer=self._pubkey,
            instructions=instructions,
            address_lookup_table_accounts=[],
            recent_blockhash=blockhash,
        )

        # Sign and build versioned transaction
        ensure_open()
        tx = VersionedTransaction(msg, [self._keypair])
        return tx

    async def _simulate_transaction(self, tx: Any) -> dict[str, Any]:
        """
        Simulate the transaction before sending.

        Returns:
            Dict with keys: success (bool), error (str), logs (list),
            units_consumed (int).
        """
        try:
            resp = await self._client.simulate_transaction(tx)

            if resp.value.err is not None:
                return {
                    "success": False,
                    "error": str(resp.value.err),
                    "logs": resp.value.logs or [],
                    "units_consumed": resp.value.units_consumed or 0,
                }

            return {
                "success": True,
                "error": "",
                "logs": resp.value.logs or [],
                "units_consumed": resp.value.units_consumed or 0,
            }

        except Exception as exc:
            return {
                "success": False,
                "error": f"Simulation RPC error: {exc}",
                "logs": [],
                "units_consumed": 0,
            }

    #  Internal: send and confirm

    async def _send_transaction(self, tx: Any, use_jito: bool = False) -> str:
        """
        Send the transaction via Jito bundle or standard RPC.

        Args:
            tx: Signed VersionedTransaction.
            use_jito: Whether to use Jito MEV protection.

        Returns:
            Transaction signature string.
        """
        if use_jito:
            try:
                ensure_open()
                bundle_id = await self._jito.send_protected_bundle(
                    transactions=[tx],
                    tip_lamports=10_000,
                    keypair=self._keypair,
                )
                logger.info(
                    "Sent via Jito bundle",
                    extra={"bundle_id": bundle_id},
                )
                # Jito returns bundle ID, we need to get the TX hash
                # The first transaction in the bundle is ours
                return bundle_id
            except Exception as exc:
                logger.warning(
                    "Jito bundle failed, falling back to RPC",
                    extra={"error": str(exc)},
                )
                # Fall through to normal RPC send

        # Standard RPC send
        from solana.rpc.types import TxOpts

        opts = TxOpts(
            skip_preflight=self._skip_preflight,
            preflight_commitment=self._commitment,
            max_retries=self._max_retries,
        )

        ensure_open()
        resp = await self._client.send_transaction(tx, opts=opts)
        tx_hash = str(resp.value)

        return tx_hash

    async def _wait_for_confirmation(
        self,
        tx_hash: str,
        trade_id: int,
        opportunity: ArbitrageOpportunity,
        start_time: float,
        timeout: float = 30.0,
    ) -> TradeResult:
        """
        Wait for transaction confirmation with timeout.

        Args:
            tx_hash: Transaction signature.
            trade_id: Trade identifier.
            opportunity: The original opportunity.
            start_time: Monotonic start time for elapsed calculation.
            timeout: Timeout in seconds (default 30).

        Returns:
            TradeResult with final status.
        """
        deadline = time.monotonic() + timeout
        poll_interval = 0.4  # 400ms, roughly one Solana slot

        while time.monotonic() < deadline:
            try:
                resp = await self._client.get_transaction(
                    tx_hash,
                    commitment="confirmed",
                    max_supported_transaction_version=0,
                )

                if resp.value is None:
                    # Not yet confirmed
                    await asyncio.sleep(poll_interval)
                    continue

                tx_meta = resp.value.transaction.meta

                if tx_meta is None:
                    await asyncio.sleep(poll_interval)
                    continue

                # Check for errors
                if tx_meta.err is not None:
                    return TradeResult(
                        success=False,
                        status=TradeStatus.REVERTED,
                        tx_hash=tx_hash,
                        reason=f"TX reverted: {tx_meta.err}",
                        compute_units_used=tx_meta.compute_units_consumed or 0,
                        slot=resp.value.slot,
                        elapsed_ms=_elapsed_ms(start_time),
                    )

                # Transaction succeeded
                # Calculate actual profit from balance changes
                compute_used = tx_meta.compute_units_consumed or 0
                pre_balances = tx_meta.pre_token_balances or []
                post_balances = tx_meta.post_token_balances or []
                profit = self._calculate_profit(pre_balances, post_balances, opportunity)

                return TradeResult(
                    success=True,
                    status=TradeStatus.SUCCESS,
                    profit_lamports=profit,
                    tx_hash=tx_hash,
                    reason="",
                    compute_units_used=compute_used,
                    slot=resp.value.slot,
                    elapsed_ms=_elapsed_ms(start_time),
                )

            except Exception as exc:
                logger.warning(
                    "Error polling transaction status",
                    extra={
                        "tx_hash": tx_hash,
                        "trade_id": trade_id,
                        "error": str(exc),
                    },
                )
                await asyncio.sleep(poll_interval)

        # Timeout
        return TradeResult(
            success=False,
            status=TradeStatus.TIMEOUT,
            tx_hash=tx_hash,
            reason=f"Confirmation timeout after {timeout}s",
            elapsed_ms=_elapsed_ms(start_time),
        )

    #  Internal: helpers

    def _estimate_cu_limit(self, num_hops: int) -> int:
        """
        Estimate compute unit limit based on number of swap hops.

        Each Jupiter swap uses ~150-250K CU. Flash loan adds ~50K.
        Pre/post snapshot adds ~20K. ComputeBudget itself is negligible.

        Args:
            num_hops: Number of swap hops.

        Returns:
            Estimated CU limit clamped to [200K, 1.4M].
        """
        base = 100_000  # flash loan + snapshots + overhead
        per_hop = 250_000  # conservative per-swap estimate
        estimated = base + (num_hops * per_hop)
        return max(DEFAULT_CU_LIMIT, min(estimated, MAX_CU_LIMIT))

    def _calculate_profit(
        self,
        pre_balances: Sequence[Any],
        post_balances: Sequence[Any],
        opportunity: ArbitrageOpportunity,
    ) -> int:
        """
        Calculate actual profit from pre/post token balance changes.

        Looks at our wallet's balance of the flash loan token before and after.
        """
        flash_mint = opportunity.flash_loan_mint
        wallet = str(self._pubkey)

        pre_amount = 0
        pre_found = False
        post_amount = 0
        post_found = False

        for bal in pre_balances:
            if not hasattr(bal, "mint") or not hasattr(bal, "owner"):
                continue
            if str(bal.mint) == flash_mint and str(bal.owner) == wallet:
                if hasattr(bal, "ui_token_amount") and hasattr(bal.ui_token_amount, "amount"):
                    try:
                        pre_amount = int(bal.ui_token_amount.amount)
                        pre_found = True
                    except (ValueError, TypeError) as exc:
                        logger.warning(
                            "Failed to parse pre-balance amount",
                            extra={
                                "flash_mint": flash_mint[:12],
                                "raw_amount": str(getattr(bal.ui_token_amount, "amount", "N/A")),
                                "error": str(exc),
                            },
                        )
                break

        for bal in post_balances:
            if not hasattr(bal, "mint") or not hasattr(bal, "owner"):
                continue
            if str(bal.mint) == flash_mint and str(bal.owner) == wallet:
                if hasattr(bal, "ui_token_amount") and hasattr(bal.ui_token_amount, "amount"):
                    try:
                        post_amount = int(bal.ui_token_amount.amount)
                        post_found = True
                    except (ValueError, TypeError) as exc:
                        logger.warning(
                            "Failed to parse post-balance amount",
                            extra={
                                "flash_mint": flash_mint[:12],
                                "raw_amount": str(getattr(bal.ui_token_amount, "amount", "N/A")),
                                "error": str(exc),
                            },
                        )
                break

        if not pre_found:
            logger.warning(
                "Pre-trade balance not found in transaction metadata",
                extra={
                    "flash_mint": flash_mint[:12],
                    "wallet": wallet[:12],
                    "opportunity_id": opportunity.opportunity_id,
                    "pre_balances_count": len(pre_balances),
                },
            )

        if not post_found:
            logger.warning(
                "Post-trade balance not found in transaction metadata",
                extra={
                    "flash_mint": flash_mint[:12],
                    "wallet": wallet[:12],
                    "opportunity_id": opportunity.opportunity_id,
                    "post_balances_count": len(post_balances),
                },
            )

        profit = post_amount - pre_amount

        if profit < 0:
            logger.warning(
                "Negative profit detected (should not happen with post-verify)",
                extra={
                    "flash_mint": flash_mint[:12],
                    "pre_amount": pre_amount,
                    "post_amount": post_amount,
                    "profit": profit,
                    "opportunity_id": opportunity.opportunity_id,
                },
            )

        return max(0, profit)

    async def _get_or_create_token_account(self, token_mint: str) -> Any:
        """
        Get the associated token account for a mint, or raise if not found.

        We do NOT auto-create in production to avoid unexpected rent costs.

        Args:
            token_mint: SPL token mint pubkey string.

        Returns:
            Pubkey of the associated token account.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]
        from spl.token.constants import ASSOCIATED_TOKEN_PROGRAM_ID, TOKEN_PROGRAM_ID  # type: ignore[import-untyped]

        mint_pk = Pubkey.from_string(token_mint)

        # Derive associated token account (ATA)
        ata, _bump = Pubkey.find_program_address(
            seeds=[
                bytes(self._pubkey),
                bytes(TOKEN_PROGRAM_ID),
                bytes(mint_pk),
            ],
            program_id=ASSOCIATED_TOKEN_PROGRAM_ID,
        )

        # Verify it exists
        resp = await self._client.get_account_info(ata)
        if resp.value is None:
            raise RuntimeError(
                f"Associated token account not found for mint {token_mint}. "
                f"Create it first with `spl-token create-account {token_mint}`."
            )

        return ata

    async def close(self) -> None:
        """Close the async RPC client."""
        if self._client is not None:
            await self._client.close()
            self._client = None
            logger.info("Solana client closed")


#  Module-level helper

def _elapsed_ms(start: float) -> int:
    """Calculate elapsed milliseconds from a monotonic start time."""
    return int((time.monotonic() - start) * 1000)
