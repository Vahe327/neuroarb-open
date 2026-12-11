"""
NEUROARB Snapshot Manager

Builds pre-trade and post-trade verification instructions for our
flash_arb.rs Anchor program on Solana.

Our program is a VERIFIER:
  - pre_trade_snapshot: records token balance before swaps (creates PDA)
  - post_trade_verify: checks balance after swaps, reverts if profit < min_profit
  - The snapshot PDA is closed after verification (rent reclaimed)

If post_trade_verify fails, the ENTIRE transaction reverts atomically.
This means flash loans are returned, swaps are undone, and only the
base transaction fee (~$0.001) is lost.

Program instructions match the Anchor IDL in Contrackt/solana/flash_arb.rs.
"""

from __future__ import annotations

import hashlib
import logging
import struct
from typing import Any

logger = logging.getLogger("neuroarb.solana.snapshot_manager")


#  Constants

# Anchor instruction discriminators are the first 8 bytes of
# sha256("global:<instruction_name>")
def _anchor_discriminator(name: str) -> bytes:
    """Compute Anchor instruction discriminator."""
    hash_bytes = hashlib.sha256(f"global:{name}".encode()).digest()
    return hash_bytes[:8]


PRE_TRADE_SNAPSHOT_DISCRIMINATOR = _anchor_discriminator("pre_trade_snapshot")
POST_TRADE_VERIFY_DISCRIMINATOR = _anchor_discriminator("post_trade_verify")

# System program
SYSTEM_PROGRAM_ID = "11111111111111111111111111111111"


#  SnapshotManager

class SnapshotManager:
    """
    Manages pre-trade and post-trade verification instructions
    for the flash_arb Anchor program.

    The program records the token balance before arbitrage swaps
    (pre_trade_snapshot) and verifies profit after swaps
    (post_trade_verify). If the profit is below min_profit,
    the instruction fails and the entire atomic transaction reverts.

    Usage:
        manager = SnapshotManager(program_id="FLASHarb111...")
        pre_ix = manager.build_pre_trade_snapshot(
            trade_id=12345,
            token_accounts=["<token_account_pubkey>"],
            authority="<authority_pubkey>",
        )
        # ... swap instructions in between ...
        post_ix = manager.build_post_trade_verify(
            trade_id=12345,
            token_accounts=["<token_account_pubkey>"],
            min_profit=1_000_000,
            route_hops=3,
            authority="<authority_pubkey>",
        )
    """

    def __init__(self, program_id: str) -> None:
        """
        Initialize the SnapshotManager.

        Args:
            program_id: The deployed flash_arb program ID on Solana.
        """
        self._program_id = program_id
        logger.info(
            "SnapshotManager initialized",
            extra={"program_id": program_id},
        )

    #  PDA derivation

    def _derive_bot_state_pda(self) -> tuple[Any, int]:
        """
        Derive the BotState PDA.

        Seeds: [b"bot_state"]

        Returns:
            Tuple of (Pubkey, bump).
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]

        program_pk = Pubkey.from_string(self._program_id)
        pda, bump = Pubkey.find_program_address(
            seeds=[b"bot_state"],
            program_id=program_pk,
        )
        return pda, bump

    def _derive_snapshot_pda(self, trade_id: int) -> tuple[Any, int]:
        """
        Derive the TradeSnapshot PDA for a given trade_id.

        Seeds: [b"snapshot", trade_id.to_le_bytes()]

        Args:
            trade_id: Unique trade identifier (u64).

        Returns:
            Tuple of (Pubkey, bump).
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]

        program_pk = Pubkey.from_string(self._program_id)
        trade_id_bytes = struct.pack("<Q", trade_id)

        pda, bump = Pubkey.find_program_address(
            seeds=[b"snapshot", trade_id_bytes],
            program_id=program_pk,
        )
        return pda, bump

    #  Instruction builders

    def build_pre_trade_snapshot(
        self,
        trade_id: int,
        token_accounts: list[str],
        authority: str,
    ) -> Any:
        """
        Build the pre_trade_snapshot instruction.

        This instruction creates a TradeSnapshot PDA that records:
          - trade_id
          - token_mint (from the token account)
          - balance_before (current balance)
          - timestamp (clock)

        Must be called BEFORE the swap instructions in the transaction.

        Args:
            trade_id: Unique trade identifier (u64).
            token_accounts: List of token account pubkeys to snapshot.
                            Currently only the first is used (primary token).
            authority: The signer/authority pubkey (bot owner or brain).

        Returns:
            solders.instruction.Instruction object.

        Raises:
            ValueError: If token_accounts is empty or trade_id invalid.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]
        from solders.instruction import Instruction, AccountMeta  # type: ignore[import-untyped]

        if not token_accounts:
            raise ValueError("At least one token account is required for snapshot")
        if trade_id < 0 or trade_id > 0xFFFFFFFFFFFFFFFF:
            raise ValueError(f"trade_id must be u64, got {trade_id}")

        bot_state_pda, _bot_bump = self._derive_bot_state_pda()
        snapshot_pda, _snap_bump = self._derive_snapshot_pda(trade_id)
        token_account_pk = Pubkey.from_string(token_accounts[0])
        authority_pk = Pubkey.from_string(authority)

        # Instruction data: discriminator (8) + trade_id (u64, 8)
        data = PRE_TRADE_SNAPSHOT_DISCRIMINATOR + struct.pack("<Q", trade_id)

        # Account layout matches PreTradeSnapshot context in flash_arb.rs:
        #   0: bot_state (PDA, seeds=[b"bot_state"])
        #   1: trade_snapshot (PDA, init, seeds=[b"snapshot", trade_id])
        #   2: token_account (the SPL token account to snapshot)
        #   3: authority (signer, mut -- pays rent for snapshot PDA)
        #   4: system_program
        account_metas = [
            AccountMeta(
                pubkey=bot_state_pda,
                is_signer=False,
                is_writable=False,
            ),
            AccountMeta(
                pubkey=snapshot_pda,
                is_signer=False,
                is_writable=True,  # init
            ),
            AccountMeta(
                pubkey=token_account_pk,
                is_signer=False,
                is_writable=False,
            ),
            AccountMeta(
                pubkey=authority_pk,
                is_signer=True,
                is_writable=True,  # payer for PDA rent
            ),
            AccountMeta(
                pubkey=Pubkey.from_string(SYSTEM_PROGRAM_ID),
                is_signer=False,
                is_writable=False,
            ),
        ]

        ix = Instruction(
            program_id=Pubkey.from_string(self._program_id),
            accounts=account_metas,
            data=data,
        )

        logger.info(
            "Built pre_trade_snapshot instruction",
            extra={
                "trade_id": trade_id,
                "token_account": token_accounts[0][:12],
                "snapshot_pda": str(snapshot_pda)[:12],
            },
        )

        return ix

    def build_post_trade_verify(
        self,
        trade_id: int,
        token_accounts: list[str],
        min_profit: int,
        route_hops: int,
        authority: str,
    ) -> Any:
        """
        Build the post_trade_verify instruction.

        This instruction:
          1. Reads the TradeSnapshot PDA (balance_before)
          2. Reads the current token account balance (balance_after)
          3. Checks: balance_after > balance_before
          4. Checks: (balance_after - balance_before) >= min_profit
          5. Updates BotState statistics
          6. Closes the snapshot PDA (returns rent to authority)

        If checks fail, the instruction fails and the ENTIRE transaction
        reverts atomically -- including flash loans and swaps.

        Args:
            trade_id: Must match the pre-snapshot trade_id.
            token_accounts: Same token accounts as pre-snapshot.
            min_profit: Minimum profit in token smallest units.
            route_hops: Number of swap hops (u8, for statistics).
            authority: The signer/authority pubkey.

        Returns:
            solders.instruction.Instruction object.

        Raises:
            ValueError: If parameters are invalid.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]
        from solders.instruction import Instruction, AccountMeta  # type: ignore[import-untyped]

        if not token_accounts:
            raise ValueError("At least one token account is required for verify")
        if trade_id < 0 or trade_id > 0xFFFFFFFFFFFFFFFF:
            raise ValueError(f"trade_id must be u64, got {trade_id}")
        if min_profit < 0 or min_profit > 0xFFFFFFFFFFFFFFFF:
            raise ValueError(f"min_profit must be u64, got {min_profit}")
        if route_hops < 0 or route_hops > 255:
            raise ValueError(f"route_hops must be u8, got {route_hops}")

        bot_state_pda, _bot_bump = self._derive_bot_state_pda()
        snapshot_pda, _snap_bump = self._derive_snapshot_pda(trade_id)
        token_account_pk = Pubkey.from_string(token_accounts[0])
        authority_pk = Pubkey.from_string(authority)

        # Instruction data: discriminator (8) + min_profit (u64, 8) + route_hops (u8, 1)
        data = (
            POST_TRADE_VERIFY_DISCRIMINATOR
            + struct.pack("<Q", min_profit)
            + struct.pack("<B", route_hops)
        )

        # Account layout matches PostTradeVerify context in flash_arb.rs:
        #   0: bot_state (PDA, mut -- updates stats)
        #   1: trade_snapshot (PDA, mut, close=authority -- returns rent)
        #   2: token_account (read current balance)
        #   3: authority (signer, mut -- receives rent from closed snapshot)
        account_metas = [
            AccountMeta(
                pubkey=bot_state_pda,
                is_signer=False,
                is_writable=True,  # updates total_trades, total_profit
            ),
            AccountMeta(
                pubkey=snapshot_pda,
                is_signer=False,
                is_writable=True,  # close after verify
            ),
            AccountMeta(
                pubkey=token_account_pk,
                is_signer=False,
                is_writable=False,
            ),
            AccountMeta(
                pubkey=authority_pk,
                is_signer=True,
                is_writable=True,  # receives rent from closed snapshot
            ),
        ]

        ix = Instruction(
            program_id=Pubkey.from_string(self._program_id),
            accounts=account_metas,
            data=data,
        )

        logger.info(
            "Built post_trade_verify instruction",
            extra={
                "trade_id": trade_id,
                "min_profit": min_profit,
                "route_hops": route_hops,
                "token_account": token_accounts[0][:12],
                "snapshot_pda": str(snapshot_pda)[:12],
            },
        )

        return ix
