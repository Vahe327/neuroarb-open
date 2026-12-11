"""
NEUROARB Contract Executor -- TON Chain

TON execution layer for atomic swap and multi-hop arbitrage contracts.

Key differences from EVM:
  - NO flash loans -- use own funds only
  - Each swap = separate message (not atomic between swaps)
  - forward_ton_amount is CRITICAL: too low = fail, too high = overpay
  - Results arrive after 1-2 blocks (5-10 seconds)
  - Jetton wallets needed for token operations
  - StonFi DEX type=1, DeDust DEX type=2
  - MEV risk minimal on TON

Contracts:
  - atomic_swap.fc: single swap (opcode 0x1a2b3c4d for execute_swap)
  - multi_hop.fc: triangle arb orchestrator (opcode 0xaa01bb02 for start_route)
"""

from contract_executor.ton.swap_executor import TonSwapExecutor
from contract_executor.ton.multi_hop_executor import TonMultiHopExecutor
from contract_executor.ton.jetton_manager import JettonManager
from contract_executor.ton.forward_optimizer import ForwardOptimizer
from contract_executor.ton.balance_tracker import TonBalanceTracker
from contract_executor.ton.boc_builder import BocBuilder

__all__ = [
    "TonSwapExecutor",
    "TonMultiHopExecutor",
    "JettonManager",
    "ForwardOptimizer",
    "TonBalanceTracker",
    "BocBuilder",
]
