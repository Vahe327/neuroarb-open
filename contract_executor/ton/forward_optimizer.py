"""
NEUROARB Contract Executor -- TON Forward Amount Optimizer

forward_ton_amount is the TON attached to internal messages for gas.
This is CRITICAL on TON:
  - Too low  -> exit_code=11 (out of gas), swap fails, funds may stick
  - Too high -> overpayment (excess usually returns, but not always)
  - Optimal: minimum reliable forward with >99% success rate

Learns from real transaction outcomes per (dex_type, swap_type) pair.
Brain ML can override with its own predictions.

Default values (nanotons):
  StonFi single swap:  250_000_000  (0.25 TON)
  StonFi multi-hop:    400_000_000  (0.40 TON)
  DeDust native swap:  250_000_000  (0.25 TON)
  DeDust jetton swap:  350_000_000  (0.35 TON)
  Minimum any swap:    150_000_000  (0.15 TON)
  Maximum any swap:  1_000_000_000  (1.00 TON)
"""

import logging
import threading
import time
from collections import defaultdict, deque
from dataclasses import dataclass, field
from typing import Deque, Dict, Optional, Tuple

logger = logging.getLogger("ton_executor")

# Constants

# Absolute bounds (nanotons)
MIN_FORWARD: int = 150_000_000        # 0.15 TON -- below this almost always fails
MAX_FORWARD: int = 1_000_000_000      # 1.00 TON -- above this is wasteful

# Step sizes for adaptive adjustment (nanotons)
INCREASE_STEP: int = 50_000_000       # +0.05 TON on gas failure
DECREASE_STEP: int = 10_000_000       # -0.01 TON on success

# Exit code that means "out of gas" on TON
EXIT_CODE_OUT_OF_GAS: int = 11

# Sliding window for success rate tracking
WINDOW_SIZE: int = 50

# DEX type constants (match .fc contracts)
DEX_STONFI: int = 1
DEX_DEDUST: int = 2


@dataclass
class _SwapStats:
    """Tracks success/failure history for a (dex_type, swap_type) pair."""
    current_forward: int
    history: Deque[Tuple[int, bool, int]] = field(
        default_factory=lambda: deque(maxlen=WINDOW_SIZE)
    )
    total_successes: int = 0
    total_failures: int = 0
    last_updated: float = 0.0

    @property
    def success_rate(self) -> float:
        """Compute success rate from recent history window."""
        if not self.history:
            return 0.0
        successes = sum(1 for _, ok, _ in self.history if ok)
        return successes / len(self.history)

    @property
    def total_attempts(self) -> int:
        return self.total_successes + self.total_failures


class ForwardOptimizer:
    """
    Optimizes forward_ton_amount for TON swap transactions.

    Tracks success/failure per (dex_type, swap_type) combination and
    adaptively adjusts forward amounts:
      - On gas failure (exit_code=11): increase by 50M nanotons
      - On success: decrease by 10M nanotons (conservative)
      - Brain ML override takes priority if provided

    Thread-safe via internal lock.
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()

        # Default forward amounts per (dex_type, swap_type) -- nanotons
        # Key: (dex_type, swap_type)
        self._defaults: Dict[Tuple[int, int], int] = {
            # StonFi (dex=1)
            (DEX_STONFI, 0): 250_000_000,   # StonFi TON->Jetton single
            (DEX_STONFI, 1): 250_000_000,   # StonFi Jetton->TON single
            (DEX_STONFI, 2): 350_000_000,   # StonFi Jetton->Jetton single
            # DeDust (dex=2)
            (DEX_DEDUST, 0): 250_000_000,   # DeDust native swap
            (DEX_DEDUST, 1): 350_000_000,   # DeDust Jetton->TON
            (DEX_DEDUST, 2): 350_000_000,   # DeDust Jetton->Jetton
        }

        # Multi-hop defaults (used by multi_hop_executor)
        self._multi_hop_defaults: Dict[Tuple[int, int], int] = {
            (DEX_STONFI, 0): 400_000_000,
            (DEX_STONFI, 1): 400_000_000,
            (DEX_STONFI, 2): 400_000_000,
            (DEX_DEDUST, 0): 400_000_000,
            (DEX_DEDUST, 1): 400_000_000,
            (DEX_DEDUST, 2): 400_000_000,
        }

        # Live stats per (dex_type, swap_type)
        self._stats: Dict[Tuple[int, int], _SwapStats] = {}

        logger.info(
            "ForwardOptimizer initialized",
            extra={
                "min_forward": MIN_FORWARD,
                "max_forward": MAX_FORWARD,
                "increase_step": INCREASE_STEP,
                "decrease_step": DECREASE_STEP,
            },
        )

    # Public API

    def get_optimal_forward(
        self,
        dex_type: int,
        swap_type: int,
        pool_address: Optional[str] = None,
        is_multi_hop: bool = False,
        brain_override: Optional[int] = None,
    ) -> int:
        """
        Get the optimal forward_ton_amount for a swap.

        Priority:
          1. brain_override (if provided and within bounds)
          2. Learned value from transaction history
          3. Default for (dex_type, swap_type) combination

        Args:
            dex_type: 1=StonFi, 2=DeDust.
            swap_type: 0=TON->Jetton, 1=Jetton->TON, 2=Jetton->Jetton.
            pool_address: Optional pool address (reserved for per-pool learning).
            is_multi_hop: If True, use higher multi-hop defaults.
            brain_override: If brain ML provides a forward amount, use it.

        Returns:
            Optimal forward_ton_amount in nanotons, clamped to [MIN, MAX].
        """
        # Brain ML override takes priority
        if brain_override is not None:
            clamped = self._clamp(brain_override)
            logger.debug(
                "Using brain override for forward amount",
                extra={
                    "dex_type": dex_type,
                    "swap_type": swap_type,
                    "brain_raw": brain_override,
                    "clamped": clamped,
                },
            )
            return clamped

        key = (dex_type, swap_type)

        with self._lock:
            # Check if we have learned stats
            stats = self._stats.get(key)
            if stats is not None and stats.total_attempts >= 5:
                # Use learned value
                result = self._clamp(stats.current_forward)
                logger.debug(
                    "Using learned forward amount",
                    extra={
                        "dex_type": dex_type,
                        "swap_type": swap_type,
                        "forward": result,
                        "success_rate": f"{stats.success_rate:.2%}",
                        "total_attempts": stats.total_attempts,
                    },
                )
                return result

        # Use default
        if is_multi_hop:
            default_val = self._multi_hop_defaults.get(key, 400_000_000)
        else:
            default_val = self._defaults.get(key, 300_000_000)

        return self._clamp(default_val)

    def learn_from_result(
        self,
        dex_type: int,
        swap_type: int,
        forward_used: int,
        success: bool,
        exit_code: int,
        pool_address: Optional[str] = None,
    ) -> None:
        """
        Learn from a transaction result to improve future forward amounts.

        Adaptive strategy:
          - If exit_code == 11 (out of gas): increase by INCREASE_STEP
          - If success: decrease by DECREASE_STEP (slowly optimize down)
          - Other failures: no change (might be slippage, not gas)

        Args:
            dex_type: 1=StonFi, 2=DeDust.
            swap_type: 0=TON->Jetton, 1=Jetton->TON, 2=Jetton->Jetton.
            forward_used: The forward_ton_amount that was actually used.
            success: Whether the transaction succeeded.
            exit_code: TON VM exit code (0=success, 11=out of gas, etc).
            pool_address: Optional pool address for per-pool tracking.
        """
        key = (dex_type, swap_type)
        now = time.monotonic()

        with self._lock:
            stats = self._stats.get(key)
            if stats is None:
                # Initialize from defaults
                default_val = self._defaults.get(key, 300_000_000)
                stats = _SwapStats(current_forward=default_val, last_updated=now)
                self._stats[key] = stats

            # Record in history
            stats.history.append((forward_used, success, exit_code))
            stats.last_updated = now

            if success:
                stats.total_successes += 1
                # Slowly decrease (conservative optimization)
                new_forward = stats.current_forward - DECREASE_STEP
                stats.current_forward = self._clamp(new_forward)

                logger.debug(
                    "Forward optimizer: success, decreasing",
                    extra={
                        "dex_type": dex_type,
                        "swap_type": swap_type,
                        "forward_used": forward_used,
                        "new_forward": stats.current_forward,
                        "success_rate": f"{stats.success_rate:.2%}",
                    },
                )
            else:
                stats.total_failures += 1

                if exit_code == EXIT_CODE_OUT_OF_GAS:
                    # Out of gas -- must increase
                    new_forward = stats.current_forward + INCREASE_STEP
                    stats.current_forward = self._clamp(new_forward)

                    logger.warning(
                        "Forward optimizer: out of gas (exit_code=11), increasing",
                        extra={
                            "dex_type": dex_type,
                            "swap_type": swap_type,
                            "forward_used": forward_used,
                            "new_forward": stats.current_forward,
                        },
                    )
                else:
                    # Other failure (slippage, deadline, etc) -- don't change forward
                    logger.debug(
                        "Forward optimizer: non-gas failure, no adjustment",
                        extra={
                            "dex_type": dex_type,
                            "swap_type": swap_type,
                            "exit_code": exit_code,
                            "forward_used": forward_used,
                        },
                    )

    def get_stats(self) -> Dict[str, Dict]:
        """
        Get current optimizer statistics for all tracked (dex, swap_type) pairs.

        Returns:
            Dict mapping "dex_type:swap_type" to stats dict.
        """
        result = {}

        with self._lock:
            for (dex_type, swap_type), stats in self._stats.items():
                key_str = f"{dex_type}:{swap_type}"
                result[key_str] = {
                    "current_forward": stats.current_forward,
                    "success_rate": round(stats.success_rate, 4),
                    "total_successes": stats.total_successes,
                    "total_failures": stats.total_failures,
                    "total_attempts": stats.total_attempts,
                    "last_updated": stats.last_updated,
                }

        return result

    def reset(self) -> None:
        """Reset all learned statistics (use after contract upgrade)."""
        with self._lock:
            self._stats.clear()
            logger.info("ForwardOptimizer: all learned stats reset")

    # Internal

    @staticmethod
    def _clamp(value: int) -> int:
        """Clamp forward amount to valid range."""
        return max(MIN_FORWARD, min(MAX_FORWARD, value))
