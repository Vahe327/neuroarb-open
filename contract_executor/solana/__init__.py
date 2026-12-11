"""
NEUROARB Contract Executor -- Solana Chain

Solana execution layer for flash arbitrage with atomic multi-instruction transactions.

Key differences from EVM/TON:
  - One TX = multiple instructions = FREE atomicity (no flash loan wrapper needed)
  - Flash loans via MarginFi (0% fee), Program ID: MFv2hWf31Z9kbCa1snEPYctwafyhdvnV7FZnsebVacA
  - Swaps via Jupiter V6 aggregator API (best route across all DEXes)
  - Our program = VERIFIER only (pre-snapshot + post-verify, reverts if no profit)
  - Gas ~$0.001 (very cheap vs EVM)
  - Compute Units: default 200K, triangle arb 400-800K, max 1.4M
  - Priority Fee: 1000-50000 micro-lamports per CU for faster inclusion
  - Jito Bundles for MEV protection on large trades (>$10K)

Transaction flow:
  IX 0: ComputeBudget.setComputeUnitLimit(800_000)
  IX 1: ComputeBudget.setComputeUnitPrice(priority_fee)
  IX 2: pre_trade_snapshot(trade_id, token_account)
  IX 3: MarginFi flash_borrow(token, amount)
  IX 4: Jupiter swap A -> B
  IX 5: Jupiter swap B -> C
  IX 6: Jupiter swap C -> A
  IX 7: MarginFi flash_repay(token, amount)
  IX 8: post_trade_verify(trade_id, min_profit, hops)

If IX 8 fails -> ENTIRE transaction reverts atomically.

Contracts:
  - flash_arb.rs: Anchor verifier program (pre/post trade snapshots)
  - MarginFi: flash loan provider (0% fee)
  - Jupiter V6: DEX aggregator for optimal swap routing
"""

from contract_executor.solana.flash_executor import SolanaFlashExecutor
from contract_executor.solana.jupiter_builder import JupiterBuilder
from contract_executor.solana.flash_loan_builder import FlashLoanBuilder
from contract_executor.solana.snapshot_manager import SnapshotManager
from contract_executor.solana.balance_tracker import SolanaBalanceTracker
from contract_executor.solana.jito_protection import JitoProtection

__all__ = [
    "SolanaFlashExecutor",
    "JupiterBuilder",
    "FlashLoanBuilder",
    "SnapshotManager",
    "SolanaBalanceTracker",
    "JitoProtection",
]
