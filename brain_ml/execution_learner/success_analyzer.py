"""
NEUROARB Brain ML -- Success Analyzer

Analyzes why transactions succeeded or failed, extracting learning
signals that feed back into other models.

TON failures: exit codes (0=success, 11=out_of_gas, etc.)
EVM failures: revert reason strings (INSUFFICIENT_OUTPUT_AMOUNT, etc.)

Key outputs:
  - FailureAnalysis: why it failed, is it recoverable, is pool suspect
  - SuccessAnalysis: how optimal was execution (slippage, gas, speed)
  - Failure pattern mining: detect systematic issues
"""

import logging
import threading
import time
from collections import defaultdict, deque
from dataclasses import dataclass, field
from typing import Dict, List, Optional, Tuple

logger = logging.getLogger("brain_ml")

# TON Exit Codes
TON_EXIT_CODES: Dict[int, Tuple[str, bool, bool]] = {
    # code: (reason, recoverable, pool_suspect)
    0:   ("success", True, False),
    1:   ("alt_success", True, False),
    2:   ("stack_underflow", False, True),
    3:   ("stack_overflow", False, True),
    4:   ("integer_overflow", False, True),
    5:   ("range_check_error", False, True),
    6:   ("invalid_opcode", False, True),
    7:   ("type_check_error", False, True),
    8:   ("cell_overflow", False, True),
    9:   ("cell_underflow", False, True),
    10:  ("dictionary_error", False, True),
    11:  ("out_of_gas", True, False),      # recoverable: increase forward_amount
    13:  ("out_of_gas_implicit", True, False),
    -14: ("out_of_gas_ext", True, False),   # external message out of gas
    32:  ("action_list_invalid", False, True),
    34:  ("action_not_found", False, True),
    37:  ("not_enough_ton", True, False),   # recoverable: increase amount
    50:  ("not_enough_balance", True, False),
}

# EVM Revert Reasons
EVM_REVERT_MAP: Dict[str, Tuple[str, bool, bool]] = {
    # partial match: (reason, recoverable, pool_suspect)
    "INSUFFICIENT_OUTPUT_AMOUNT": ("slippage_exceeded", True, False),
    "EXCESSIVE_INPUT_AMOUNT": ("slippage_exceeded", True, False),
    "EXPIRED": ("deadline_expired", True, False),
    "TRANSFER_FAILED": ("honeypot_or_tax", False, True),
    "TransferHelper": ("transfer_helper_failed", False, True),
    "ds-math-sub-underflow": ("math_underflow", False, True),
    "INSUFFICIENT_LIQUIDITY": ("low_liquidity", True, False),
    "INSUFFICIENT_A_AMOUNT": ("slippage_exceeded", True, False),
    "INSUFFICIENT_B_AMOUNT": ("slippage_exceeded", True, False),
    "K": ("invariant_violation", False, True),
    "LOCKED": ("reentrancy_locked", True, False),
    "execution reverted": ("generic_revert", False, False),
    "out of gas": ("out_of_gas", True, False),
    "nonce too low": ("nonce_error", True, False),
    "replacement transaction": ("nonce_error", True, False),
    "insufficient funds": ("insufficient_balance", True, False),
}

MAX_PATTERN_ENTRIES: int = 1000
MAX_UNKNOWN_CODES: int = 500


@dataclass
class FailureAnalysis:
    """Analysis of a failed transaction."""
    reason: str                     # human-readable reason
    exit_code: Optional[int]        # TON exit code or None for EVM
    revert_string: str = ""         # EVM revert reason string
    recoverable: bool = False       # can we retry with different params?
    pool_suspect: bool = False      # is the pool itself the problem?
    learning_signal: Dict[str, float] = field(default_factory=dict)
    recommendation: str = ""        # what to do next


@dataclass
class SuccessAnalysis:
    """Analysis of a successful transaction."""
    actual_slippage_bps: float      # actual slippage in basis points
    gas_efficiency: float           # actual_gas / estimated_gas (1.0 = perfect)
    speed_rank: float               # how fast relative to block (0=first, 1=last)
    profit_ratio: float             # actual/expected profit ratio
    optimal: bool                   # was execution near-optimal?


class SuccessAnalyzer:
    """
    Analyzes transaction outcomes to extract learning signals.

    For failures: identifies the cause, whether it's recoverable,
    and whether the pool should be flagged.

    For successes: evaluates execution quality (slippage, gas, speed).
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()

        # Failure pattern tracking: reason -> count
        self._failure_patterns: Dict[str, int] = defaultdict(int)

        # Unknown exit codes for pattern mining: code -> count
        self._unknown_codes: Dict[int, int] = defaultdict(int)

        # Unknown revert strings for pattern mining: string -> count
        self._unknown_reverts: Dict[str, int] = defaultdict(int)

        # Recent failure/success history (bounded)
        self._recent_failures: deque = deque(maxlen=MAX_PATTERN_ENTRIES)
        self._recent_successes: deque = deque(maxlen=MAX_PATTERN_ENTRIES)

        # Per-pool failure tracking: pool -> deque of (reason, timestamp)
        self._pool_failures: Dict[str, deque] = defaultdict(
            lambda: deque(maxlen=50)
        )

        # Stats
        self._failure_count: int = 0
        self._success_count: int = 0
        self._created_at = time.time()

        logger.info("SuccessAnalyzer initialized")

    def analyze_failure(self, tx_data: dict) -> FailureAnalysis:
        """
        Analyze why a transaction failed.

        tx_data keys:
            chain: str ("ton" or EVM chain name)
            exit_code: int (TON only)
            revert_reason: str (EVM only)
            pool_address: str
            forward_amount: int (TON only, nanotons)
            gas_price: float (EVM only, gwei)
            gas_used: int
            estimated_gas: int
            dex: str
            swap_type: str
        """
        chain = tx_data.get("chain", "unknown")
        pool = tx_data.get("pool_address", "")

        if chain.lower() == "ton":
            analysis = self._analyze_ton_failure(tx_data)
        else:
            analysis = self._analyze_evm_failure(tx_data)

        with self._lock:
            self._failure_count += 1
            self._failure_patterns[analysis.reason] += 1
            self._recent_failures.append({
                "reason": analysis.reason,
                "chain": chain,
                "pool": pool,
                "timestamp": time.time(),
                "recoverable": analysis.recoverable,
            })
            if pool:
                self._pool_failures[pool].append((analysis.reason, time.time()))

        logger.info(
            "SuccessAnalyzer: FAILURE chain=%s reason=%s recoverable=%s pool_suspect=%s pool=%s",
            chain, analysis.reason, analysis.recoverable,
            analysis.pool_suspect, pool[:16] if pool else "?",
        )
        return analysis

    def analyze_success(self, tx_data: dict) -> SuccessAnalysis:
        """
        Analyze a successful transaction for quality metrics.

        tx_data keys:
            expected_amount_out: float, actual_amount_out: float,
            estimated_gas: int, actual_gas: int,
            tx_index_in_block: int, block_tx_count: int,
            expected_profit_usd: float, actual_profit_usd: float
        """
        expected_out = tx_data.get("expected_amount_out", 0.0)
        actual_out = tx_data.get("actual_amount_out", 0.0)
        estimated_gas = tx_data.get("estimated_gas", 1)
        actual_gas = tx_data.get("actual_gas", 1)
        tx_index = tx_data.get("tx_index_in_block", 0)
        block_tx_count = tx_data.get("block_tx_count", 1)
        expected_profit = tx_data.get("expected_profit_usd", 0.0)
        actual_profit = tx_data.get("actual_profit_usd", 0.0)

        # Slippage calculation
        if expected_out > 0:
            slippage_ratio = (expected_out - actual_out) / expected_out
            actual_slippage_bps = slippage_ratio * 10000.0
        else:
            actual_slippage_bps = 0.0

        # Gas efficiency
        gas_efficiency = actual_gas / max(estimated_gas, 1)

        # Speed rank (0 = first in block, 1 = last)
        speed_rank = tx_index / max(block_tx_count - 1, 1)

        # Profit ratio
        profit_ratio = actual_profit / max(expected_profit, 0.01) if expected_profit > 0 else 0.0

        # Was it near-optimal?
        optimal = (
            actual_slippage_bps < 50.0           # less than 0.5% slippage
            and gas_efficiency < 1.3              # gas within 30% of estimate
            and profit_ratio > 0.7                # got >70% of expected profit
        )

        analysis = SuccessAnalysis(
            actual_slippage_bps=actual_slippage_bps,
            gas_efficiency=gas_efficiency,
            speed_rank=speed_rank,
            profit_ratio=profit_ratio,
            optimal=optimal,
        )

        with self._lock:
            self._success_count += 1
            self._recent_successes.append({
                "slippage_bps": actual_slippage_bps,
                "gas_efficiency": gas_efficiency,
                "speed_rank": speed_rank,
                "profit_ratio": profit_ratio,
                "optimal": optimal,
                "timestamp": time.time(),
            })

        logger.debug(
            "SuccessAnalyzer: SUCCESS slippage=%.1f bps gas_eff=%.2f speed=%.2f profit_ratio=%.2f optimal=%s",
            actual_slippage_bps, gas_efficiency, speed_rank, profit_ratio, optimal,
        )
        return analysis

    def _analyze_ton_failure(self, tx_data: dict) -> FailureAnalysis:
        """Analyze TON-specific failure."""
        exit_code = tx_data.get("exit_code", -1)
        forward_amount = tx_data.get("forward_amount", 0)

        known = TON_EXIT_CODES.get(exit_code)
        if known is not None:
            reason, recoverable, pool_suspect = known
        else:
            reason = f"unknown_ton_code_{exit_code}"
            recoverable = False
            pool_suspect = False
            with self._lock:
                if len(self._unknown_codes) < MAX_UNKNOWN_CODES:
                    self._unknown_codes[exit_code] += 1

        # Build learning signal
        learning_signal: Dict[str, float] = {}

        if exit_code in (11, 13, -14):
            # Out of gas: need to increase forward_amount
            learning_signal["increase_forward"] = 1.0
            learning_signal["forward_amount_used"] = float(forward_amount)
            recommendation = "Increase forward_ton_amount by 20-50%"
        elif exit_code in (37, 50):
            # Not enough balance
            learning_signal["insufficient_balance"] = 1.0
            recommendation = "Check balance before sending"
        elif pool_suspect:
            learning_signal["pool_dangerous"] = 1.0
            recommendation = "Flag pool as suspicious, reduce health score"
        else:
            recommendation = "Record and monitor"

        return FailureAnalysis(
            reason=reason,
            exit_code=exit_code,
            revert_string="",
            recoverable=recoverable,
            pool_suspect=pool_suspect,
            learning_signal=learning_signal,
            recommendation=recommendation,
        )

    def _analyze_evm_failure(self, tx_data: dict) -> FailureAnalysis:
        """Analyze EVM-specific failure."""
        revert_reason = tx_data.get("revert_reason", "")
        gas_used = tx_data.get("gas_used", 0)
        estimated_gas = tx_data.get("estimated_gas", 0)

        reason = "unknown_evm_revert"
        recoverable = False
        pool_suspect = False

        # Match against known revert patterns
        for pattern, (mapped_reason, rec, suspect) in EVM_REVERT_MAP.items():
            if pattern.lower() in revert_reason.lower():
                reason = mapped_reason
                recoverable = rec
                pool_suspect = suspect
                break
        else:
            if revert_reason:
                with self._lock:
                    if len(self._unknown_reverts) < MAX_UNKNOWN_CODES:
                        self._unknown_reverts[revert_reason] += 1

        # Build learning signal
        learning_signal: Dict[str, float] = {}

        if reason == "slippage_exceeded":
            learning_signal["increase_slippage_tolerance"] = 1.0
            recommendation = "Increase slippage tolerance or reduce trade size"
        elif reason == "deadline_expired":
            learning_signal["increase_deadline"] = 1.0
            recommendation = "Increase deadline or speed up submission"
        elif reason == "honeypot_or_tax":
            learning_signal["pool_dangerous"] = 1.0
            pool_suspect = True
            recommendation = "Flag token as honeypot, blacklist pool"
        elif reason == "out_of_gas":
            learning_signal["increase_gas_limit"] = 1.0
            if gas_used > 0 and estimated_gas > 0:
                learning_signal["gas_ratio"] = gas_used / estimated_gas
            recommendation = "Increase gas limit estimate"
        elif reason == "low_liquidity":
            learning_signal["low_liquidity"] = 1.0
            recommendation = "Reduce trade size or skip pool"
        elif reason == "nonce_error":
            learning_signal["nonce_management"] = 1.0
            recommendation = "Fix nonce tracking, possible concurrent tx issue"
        else:
            recommendation = "Record and monitor"

        return FailureAnalysis(
            reason=reason,
            exit_code=None,
            revert_string=revert_reason,
            recoverable=recoverable,
            pool_suspect=pool_suspect,
            learning_signal=learning_signal,
            recommendation=recommendation,
        )

    def get_failure_patterns(self) -> dict:
        """Get aggregated failure patterns and their frequencies."""
        with self._lock:
            total = sum(self._failure_patterns.values())
            if total == 0:
                return {"total_failures": 0, "patterns": {}}

            patterns = {
                reason: {
                    "count": count,
                    "pct": count / total * 100.0,
                }
                for reason, count in sorted(
                    self._failure_patterns.items(),
                    key=lambda x: x[1],
                    reverse=True,
                )
            }

            return {
                "total_failures": total,
                "unique_reasons": len(self._failure_patterns),
                "patterns": patterns,
            }

    def get_pool_failure_rate(self, pool_address: str, window_sec: float = 3600.0) -> float:
        """Get recent failure rate for a specific pool."""
        if not pool_address:
            return 0.0

        now = time.time()
        cutoff = now - window_sec

        with self._lock:
            entries = self._pool_failures.get(pool_address)
            if not entries:
                return 0.0

            recent = [e for e in entries if e[1] >= cutoff]
            if not recent:
                return 0.0

            # Failure rate = failures / total observed (failures only tracked here)
            # We return count as proxy; caller should compare with success count
            return float(len(recent))

    def get_stats(self) -> dict:
        """Return analyzer statistics."""
        with self._lock:
            avg_slippage = 0.0
            avg_gas_eff = 0.0
            optimal_rate = 0.0
            if self._recent_successes:
                slippages = [s["slippage_bps"] for s in self._recent_successes]
                gas_effs = [s["gas_efficiency"] for s in self._recent_successes]
                optimals = [1 if s["optimal"] else 0 for s in self._recent_successes]
                avg_slippage = sum(slippages) / len(slippages)
                avg_gas_eff = sum(gas_effs) / len(gas_effs)
                optimal_rate = sum(optimals) / len(optimals)

            return {
                "name": "success_analyzer",
                "total_failures": self._failure_count,
                "total_successes": self._success_count,
                "success_rate": (
                    self._success_count
                    / max(self._success_count + self._failure_count, 1)
                ),
                "unique_failure_reasons": len(self._failure_patterns),
                "unknown_ton_codes": len(self._unknown_codes),
                "unknown_evm_reverts": len(self._unknown_reverts),
                "avg_slippage_bps": avg_slippage,
                "avg_gas_efficiency": avg_gas_eff,
                "optimal_execution_rate": optimal_rate,
                "tracked_pools": len(self._pool_failures),
                "uptime_sec": time.time() - self._created_at,
            }
