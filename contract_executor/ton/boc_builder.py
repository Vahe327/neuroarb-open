"""
NEUROARB Contract Executor -- TON BOC (Bag of Cells) Builder

Static utility for constructing TON cells and BOC messages.
Wraps tonsdk if available, otherwise uses manual bit packing.

Cell layout reference (from atomic_swap.fc / multi_hop.fc):
  - execute_swap body: opcode(32) | query_id(64) | seqno(32) | dex_type(8)
    | swap_type(8) | amount(coins) | min_out(coins) | deadline(32)
    | forward_amount(coins) | ref[router_or_vault addr | token_wallet addr]
  - start_route body: opcode(32) | query_id(64) | seqno(32) | total_steps(8)
    | start_amount(coins) | min_profit(coins) | deadline(32) | ref[steps linked list]
  - step cell: dex_type(8) | swap_type(8) | min_out(coins) | forward_amount(coins)
    | router_or_vault(addr) | token_wallet(addr) | [optional ref: next_step]
"""

import hashlib
import logging
import struct
import time
from typing import Any, Dict, List, Optional, Tuple

logger = logging.getLogger("ton_executor")

# Try to import tonsdk for proper BOC serialization
_HAS_TONSDK = False
_Cell = None
_Builder = None
_Address = None
_begin_cell = None

try:
    from tonsdk.boc import Cell, begin_cell
    from tonsdk.utils import Address

    _HAS_TONSDK = True
    _Cell = Cell
    _begin_cell = begin_cell
    _Address = Address
except ImportError:
    pass

# Also try pytoniq_core as alternative
_HAS_PYTONIQ_CORE = False
try:
    if not _HAS_TONSDK:
        from pytoniq_core import Cell, Builder, Address, begin_cell  # type: ignore[assignment]

        _HAS_PYTONIQ_CORE = True
        _Cell = Cell
        _Builder = Builder
        _Address = Address
        _begin_cell = begin_cell
except ImportError:
    pass


# Contract opcodes -- must match .fc sources exactly
OP_EXECUTE_SWAP = 0x1A2B3C4D
OP_START_ROUTE = 0xAA01BB02
OP_ABORT_ROUTE = 0xCC03DD04
OP_WITHDRAW = 0x3C4D5E6F
OP_WITHDRAW_JETTON = 0x4D5E6F7A

# DEX type constants
DEX_STONFI = 1
DEX_DEDUST = 2

# Swap type constants
SWAP_TON_TO_JETTON = 0
SWAP_JETTON_TO_TON = 1
SWAP_JETTON_TO_JETTON = 2


class BocBuilder:
    """
    Static methods for building TON BOC (Bag of Cells) messages.

    Supports two backends:
      1. tonsdk (preferred) -- mature Python TON SDK
      2. pytoniq_core -- alternative from pytoniq ecosystem
      3. manual bit-packing fallback (limited, for simple cases)

    All amounts are in nanotons (1 TON = 1_000_000_000 nanotons).
    """

    # Public: check availability

    @staticmethod
    def is_available() -> bool:
        """Return True if at least one cell-building backend is available."""
        return _HAS_TONSDK or _HAS_PYTONIQ_CORE

    @staticmethod
    def backend_name() -> str:
        """Return name of the active backend."""
        if _HAS_TONSDK:
            return "tonsdk"
        if _HAS_PYTONIQ_CORE:
            return "pytoniq_core"
        return "manual"

    # Public: encode swap body for atomic_swap.fc

    @staticmethod
    def encode_swap_body(
        *,
        seqno: int,
        dex_type: int,
        swap_type: int,
        amount: int,
        min_out: int,
        deadline: int,
        forward_amount: int,
        router_or_vault: str,
        token_wallet: str,
        query_id: Optional[int] = None,
    ) -> bytes:
        """
        Build the execute_swap message body as BOC bytes.

        Layout (from atomic_swap.fc recv_internal):
          opcode:       uint32  = 0x1a2b3c4d
          query_id:     uint64
          seqno:        uint32
          dex_type:     uint8
          swap_type:    uint8
          amount:       coins (VarUInteger 16)
          min_out:      coins
          deadline:     uint32
          forward_amount: coins
          ref cell:
            router_or_vault: MsgAddressInt
            token_wallet:    MsgAddressInt

        Args:
            seqno: Contract sequence number (replay protection).
            dex_type: 1=StonFi, 2=DeDust.
            swap_type: 0=TON->Jetton, 1=Jetton->TON, 2=Jetton->Jetton.
            amount: Swap amount in nanotons/nanojettons.
            min_out: Minimum output (slippage protection).
            deadline: Unix timestamp deadline.
            forward_amount: TON attached for internal gas.
            router_or_vault: DEX router (StonFi) or vault (DeDust) address.
            token_wallet: Jetton wallet address for the pool.
            query_id: Optional query ID (defaults to current timestamp).

        Returns:
            BOC-serialized bytes ready to send.

        Raises:
            RuntimeError: If no cell-building backend is available.
            ValueError: If parameters are out of valid range.
        """
        if query_id is None:
            query_id = int(time.time())

        # Validate
        if dex_type not in (DEX_STONFI, DEX_DEDUST):
            raise ValueError(f"Invalid dex_type: {dex_type}, expected 1 (StonFi) or 2 (DeDust)")
        if swap_type not in (SWAP_TON_TO_JETTON, SWAP_JETTON_TO_TON, SWAP_JETTON_TO_JETTON):
            raise ValueError(f"Invalid swap_type: {swap_type}, expected 0, 1, or 2")
        if amount <= 0:
            raise ValueError(f"amount must be positive, got {amount}")
        if min_out < 0:
            raise ValueError(f"min_out must be non-negative, got {min_out}")
        if forward_amount < 0:
            raise ValueError(f"forward_amount must be non-negative, got {forward_amount}")

        if not BocBuilder.is_available():
            raise RuntimeError(
                "No TON cell builder available. Install tonsdk or pytoniq-core: "
                "pip install tonsdk  OR  pip install pytoniq-core"
            )

        if _HAS_TONSDK:
            return BocBuilder._encode_swap_body_tonsdk(
                seqno=seqno,
                dex_type=dex_type,
                swap_type=swap_type,
                amount=amount,
                min_out=min_out,
                deadline=deadline,
                forward_amount=forward_amount,
                router_or_vault=router_or_vault,
                token_wallet=token_wallet,
                query_id=query_id,
            )

        return BocBuilder._encode_swap_body_pytoniq(
            seqno=seqno,
            dex_type=dex_type,
            swap_type=swap_type,
            amount=amount,
            min_out=min_out,
            deadline=deadline,
            forward_amount=forward_amount,
            router_or_vault=router_or_vault,
            token_wallet=token_wallet,
            query_id=query_id,
        )

    # Public: encode route body for multi_hop.fc

    @staticmethod
    def encode_route_body(
        *,
        seqno: int,
        total_steps: int,
        start_amount: int,
        min_profit: int,
        deadline: int,
        steps: List[Dict[str, Any]],
        query_id: Optional[int] = None,
    ) -> bytes:
        """
        Build the start_route message body as BOC bytes.

        Layout (from multi_hop.fc recv_internal):
          opcode:        uint32  = 0xaa01bb02
          query_id:      uint64
          seqno:         uint32
          total_steps:   uint8
          start_amount:  coins
          min_profit:    coins
          deadline:      uint32
          ref: steps     (linked list of cells)

        Each step cell:
          dex_type:          uint8
          swap_type:         uint8
          min_out:           coins
          forward_amount:    coins
          router_or_vault:   MsgAddressInt
          token_wallet:      MsgAddressInt
          [optional ref:     next step cell]

        Args:
            seqno: Contract sequence number.
            total_steps: Number of hops (2-4).
            start_amount: Initial swap amount in nanotons/nanojettons.
            min_profit: Minimum acceptable profit in nanotons.
            deadline: Unix timestamp deadline for entire route.
            steps: List of step dicts, each with keys:
                   dex_type, swap_type, min_out, forward_amount,
                   router_or_vault, token_wallet.
            query_id: Optional query ID.

        Returns:
            BOC-serialized bytes.

        Raises:
            RuntimeError: If no cell-building backend is available.
            ValueError: If parameters are invalid.
        """
        if query_id is None:
            query_id = int(time.time())

        if not 2 <= total_steps <= 4:
            raise ValueError(f"total_steps must be 2-4, got {total_steps}")
        if len(steps) != total_steps:
            raise ValueError(f"steps length ({len(steps)}) != total_steps ({total_steps})")
        if start_amount <= 0:
            raise ValueError(f"start_amount must be positive, got {start_amount}")
        if min_profit < 0:
            raise ValueError(f"min_profit must be non-negative, got {min_profit}")

        for i, step in enumerate(steps):
            for key in ("dex_type", "swap_type", "min_out", "forward_amount",
                        "router_or_vault", "token_wallet"):
                if key not in step:
                    raise ValueError(f"Step {i} missing required key: {key}")

        if not BocBuilder.is_available():
            raise RuntimeError(
                "No TON cell builder available. Install tonsdk or pytoniq-core."
            )

        if _HAS_TONSDK:
            return BocBuilder._encode_route_body_tonsdk(
                seqno=seqno,
                total_steps=total_steps,
                start_amount=start_amount,
                min_profit=min_profit,
                deadline=deadline,
                steps=steps,
                query_id=query_id,
            )

        return BocBuilder._encode_route_body_pytoniq(
            seqno=seqno,
            total_steps=total_steps,
            start_amount=start_amount,
            min_profit=min_profit,
            deadline=deadline,
            steps=steps,
            query_id=query_id,
        )

    # Public: encode abort_route body

    @staticmethod
    def encode_abort_route_body(*, query_id: Optional[int] = None) -> bytes:
        """
        Build abort_route message body (opcode 0xcc03dd04).

        Args:
            query_id: Optional query ID.

        Returns:
            BOC-serialized bytes.
        """
        if query_id is None:
            query_id = int(time.time())

        if not BocBuilder.is_available():
            raise RuntimeError("No TON cell builder available.")

        b = _begin_cell()
        b.store_uint(OP_ABORT_ROUTE, 32)
        b.store_uint(query_id, 64)
        cell = b.end_cell()
        return cell.to_boc()

    # Public: encode withdraw body

    @staticmethod
    def encode_withdraw_body(
        *,
        amount: int,
        query_id: Optional[int] = None,
    ) -> bytes:
        """
        Build withdraw TON message body (opcode 0x3c4d5e6f).

        Args:
            amount: Amount in nanotons to withdraw.
            query_id: Optional query ID.

        Returns:
            BOC-serialized bytes.
        """
        if query_id is None:
            query_id = int(time.time())

        if not BocBuilder.is_available():
            raise RuntimeError("No TON cell builder available.")

        b = _begin_cell()
        b.store_uint(OP_WITHDRAW, 32)
        b.store_uint(query_id, 64)
        b.store_coins(amount)
        cell = b.end_cell()
        return cell.to_boc()

    # Internal: tonsdk implementation

    @staticmethod
    def _encode_swap_body_tonsdk(
        *,
        seqno: int,
        dex_type: int,
        swap_type: int,
        amount: int,
        min_out: int,
        deadline: int,
        forward_amount: int,
        router_or_vault: str,
        token_wallet: str,
        query_id: int,
    ) -> bytes:
        """Build swap body using tonsdk."""
        # Address ref cell: router_or_vault + token_wallet
        addr_builder = _begin_cell()
        addr_builder.store_address(_Address(router_or_vault))
        addr_builder.store_address(_Address(token_wallet))
        addr_cell = addr_builder.end_cell()

        # Main body
        body = _begin_cell()
        body.store_uint(OP_EXECUTE_SWAP, 32)
        body.store_uint(query_id, 64)
        body.store_uint(seqno, 32)
        body.store_uint(dex_type, 8)
        body.store_uint(swap_type, 8)
        body.store_coins(amount)
        body.store_coins(min_out)
        body.store_uint(deadline, 32)
        body.store_coins(forward_amount)
        body.store_ref(addr_cell)
        cell = body.end_cell()

        return cell.to_boc()

    @staticmethod
    def _encode_route_body_tonsdk(
        *,
        seqno: int,
        total_steps: int,
        start_amount: int,
        min_profit: int,
        deadline: int,
        steps: List[Dict[str, Any]],
        query_id: int,
    ) -> bytes:
        """Build route body using tonsdk."""
        # Build steps as linked list (last step first, then chain refs)
        steps_cell = BocBuilder._build_steps_linked_list(steps)

        # Main body
        body = _begin_cell()
        body.store_uint(OP_START_ROUTE, 32)
        body.store_uint(query_id, 64)
        body.store_uint(seqno, 32)
        body.store_uint(total_steps, 8)
        body.store_coins(start_amount)
        body.store_coins(min_profit)
        body.store_uint(deadline, 32)
        body.store_ref(steps_cell)
        cell = body.end_cell()

        return cell.to_boc()

    # Internal: pytoniq_core implementation

    @staticmethod
    def _encode_swap_body_pytoniq(
        *,
        seqno: int,
        dex_type: int,
        swap_type: int,
        amount: int,
        min_out: int,
        deadline: int,
        forward_amount: int,
        router_or_vault: str,
        token_wallet: str,
        query_id: int,
    ) -> bytes:
        """Build swap body using pytoniq_core."""
        addr_builder = _begin_cell()
        addr_builder.store_address(_Address(router_or_vault))
        addr_builder.store_address(_Address(token_wallet))
        addr_cell = addr_builder.end_cell()

        body = _begin_cell()
        body.store_uint(OP_EXECUTE_SWAP, 32)
        body.store_uint(query_id, 64)
        body.store_uint(seqno, 32)
        body.store_uint(dex_type, 8)
        body.store_uint(swap_type, 8)
        body.store_coins(amount)
        body.store_coins(min_out)
        body.store_uint(deadline, 32)
        body.store_coins(forward_amount)
        body.store_ref(addr_cell)
        cell = body.end_cell()

        return cell.to_boc()

    @staticmethod
    def _encode_route_body_pytoniq(
        *,
        seqno: int,
        total_steps: int,
        start_amount: int,
        min_profit: int,
        deadline: int,
        steps: List[Dict[str, Any]],
        query_id: int,
    ) -> bytes:
        """Build route body using pytoniq_core."""
        steps_cell = BocBuilder._build_steps_linked_list(steps)

        body = _begin_cell()
        body.store_uint(OP_START_ROUTE, 32)
        body.store_uint(query_id, 64)
        body.store_uint(seqno, 32)
        body.store_uint(total_steps, 8)
        body.store_coins(start_amount)
        body.store_coins(min_profit)
        body.store_uint(deadline, 32)
        body.store_ref(steps_cell)
        cell = body.end_cell()

        return cell.to_boc()

    # Internal: build linked list of step cells

    @staticmethod
    def _build_steps_linked_list(steps: List[Dict[str, Any]]) -> Any:
        """
        Build a linked list of step cells from the last step to the first.

        Each step cell contains:
          dex_type(8) | swap_type(8) | min_out(coins) | forward_amount(coins)
          | router_or_vault(addr) | token_wallet(addr)
          | [optional ref: next_step]

        The list is built in reverse so step[0] is the outermost cell
        containing a ref to step[1], which refs step[2], etc.
        """
        # Build from last to first (innermost has no ref)
        current_cell = None

        for i in range(len(steps) - 1, -1, -1):
            step = steps[i]
            b = _begin_cell()
            b.store_uint(step["dex_type"], 8)
            b.store_uint(step["swap_type"], 8)
            b.store_coins(step["min_out"])
            b.store_coins(step["forward_amount"])
            b.store_address(_Address(step["router_or_vault"]))
            b.store_address(_Address(step["token_wallet"]))

            if current_cell is not None:
                b.store_ref(current_cell)

            current_cell = b.end_cell()

        return current_cell

    # Public: utility for computing value to send with swap

    @staticmethod
    def compute_swap_value(
        swap_type: int,
        amount: int,
        forward_amount: int,
    ) -> int:
        """
        Compute total TON value to attach to the swap message.

        For TON->Jetton: amount + forward_amount + buffer
        For Jetton->X:   forward_amount + buffer (TON for gas only)

        Args:
            swap_type: 0=TON->Jetton, 1=Jetton->TON, 2=Jetton->Jetton.
            amount: Swap amount in nanotons/nanojettons.
            forward_amount: Forward TON for internal gas.

        Returns:
            Total nanotons to attach to the external message.
        """
        buffer = 100_000_000  # 0.1 TON safety buffer

        if swap_type == SWAP_TON_TO_JETTON:
            # Sending TON as the swap asset + gas
            return amount + forward_amount + buffer
        else:
            # Sending jettons; only need gas TON
            return forward_amount + buffer

    @staticmethod
    def compute_route_value(
        steps: List[Dict[str, Any]],
        start_amount: int,
    ) -> int:
        """
        Compute total TON value to attach to the start_route message.

        The first step determines whether we are spending TON or jettons.
        Sum all forward_amounts for gas across all steps, plus buffer.

        Args:
            steps: List of step dicts with swap_type, forward_amount.
            start_amount: Initial amount for the route.

        Returns:
            Total nanotons to attach.
        """
        buffer = 200_000_000  # 0.2 TON buffer for multi-hop

        total_forward = sum(step["forward_amount"] for step in steps)

        first_swap_type = steps[0]["swap_type"]
        if first_swap_type == SWAP_TON_TO_JETTON:
            return start_amount + total_forward + buffer
        else:
            return total_forward + buffer
