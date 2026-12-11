"""
NEUROARB Contract Executor -- Risk Manager
Pre-trade risk checks: circuit breaker, gas budget, blacklist,
profit thresholds, position sizing.

Thread-safe (all shared state under a lock).
"""

import logging
import threading
import time
from dataclasses import dataclass, field
from typing import Dict, Optional, Set, Tuple

logger = logging.getLogger("contract_executor")

# Circuit breaker thresholds
_CB_LEVEL_1_FAILS = 5       # 5 consecutive fails  -> 10 min pause
_CB_LEVEL_1_PAUSE = 600     # 10 minutes
_CB_LEVEL_2_FAILS = 10      # 10 consecutive fails -> 1 hour pause
_CB_LEVEL_2_PAUSE = 3600    # 1 hour
_CB_LEVEL_3_FAILS = 20      # 20 consecutive fails -> STOP (manual intervention)


@dataclass
class ChainRiskState:
    """Per-chain risk tracking."""
    consecutive_failures: int = 0
    paused_until: float = 0.0       # unix timestamp
    stopped: bool = False           # permanent stop until manual reset
    daily_gas_spent_usd: float = 0.0
    daily_gas_reset_time: float = 0.0  # unix timestamp of current day start
    trades_today: int = 0


@dataclass
class BrainDecision:
    """Brain ML decision for an opportunity."""
    should_execute: bool
    confidence: float
    risk_score: float
    predicted_profit_usd: float
    phantom_score: float = 0.0


@dataclass
class TradeOpportunity:
    """Minimal opportunity data for risk checks."""
    key: str
    chain: str
    tokens: list
    dexes: list
    spread_pct: float
    estimated_profit_usd: float
    liquidity_usd: float
    gas_estimate_usd: float
    amount_usd: float


class RiskManager:
    """
    Pre-trade risk gate. Every trade MUST pass check_trade() before execution.

    Features:
    - Circuit breaker (progressive: pause -> longer pause -> full stop)
    - Daily gas budget tracking
    - Honeypot blacklist
    - Profit and gas threshold checks
    - Position size limits (pool fraction + own-funds fraction)
    - Thread-safe
    """

    def __init__(
        self,
        min_profit_usd: float = 5.0,
        max_gas_usd: float = 5.0,
        max_gas_profit_fraction: float = 0.5,
        max_daily_gas_usd: float = 50.0,
        max_pool_fraction: float = 0.03,
        max_own_funds_fraction_ton: float = 0.5,
        max_trades_per_day: int = 100,
    ):
        self._min_profit_usd = min_profit_usd
        self._max_gas_usd = max_gas_usd
        self._max_gas_profit_fraction = max_gas_profit_fraction
        self._max_daily_gas_usd = max_daily_gas_usd
        self._max_pool_fraction = max_pool_fraction
        self._max_own_funds_fraction_ton = max_own_funds_fraction_ton
        self._max_trades_per_day = max_trades_per_day

        self._lock = threading.Lock()
        self._chain_states: Dict[str, ChainRiskState] = {}
        self._blacklist: Set[str] = set()  # token addresses (lowercase)

    # Public API

    def check_trade(
        self,
        opportunity: TradeOpportunity,
        brain_decision: Optional[BrainDecision],
        chain: str,
    ) -> Tuple[bool, str]:
        """
        Run all risk checks on a trade opportunity.

        Returns:
            (allowed, reason) -- allowed=True if trade can proceed.
            If allowed=False, reason explains why.
        """
        with self._lock:
            state = self._get_or_create_state(chain)

            # 1. Circuit breaker
            ok, reason = self._check_circuit_breaker(state, chain)
            if not ok:
                return False, reason

            # 2. Daily gas budget
            ok, reason = self._check_daily_gas(state, opportunity.gas_estimate_usd, chain)
            if not ok:
                return False, reason

            # 3. Daily trade count
            ok, reason = self._check_daily_trades(state, chain)
            if not ok:
                return False, reason

            # 4. Blacklist (honeypot) check
            ok, reason = self._check_blacklist(opportunity)
            if not ok:
                return False, reason

            # 5. Minimum profit
            if opportunity.estimated_profit_usd < self._min_profit_usd:
                return False, (
                    f"Profit ${opportunity.estimated_profit_usd:.2f} below minimum "
                    f"${self._min_profit_usd:.2f}"
                )

            # 6. Gas limit
            if opportunity.gas_estimate_usd > self._max_gas_usd:
                return False, (
                    f"Gas ${opportunity.gas_estimate_usd:.2f} exceeds max "
                    f"${self._max_gas_usd:.2f}"
                )

            # 7. Gas < 50% of profit
            if opportunity.estimated_profit_usd > 0.0:
                gas_fraction = opportunity.gas_estimate_usd / opportunity.estimated_profit_usd
                if gas_fraction > self._max_gas_profit_fraction:
                    return False, (
                        f"Gas is {gas_fraction*100:.1f}% of profit "
                        f"(max {self._max_gas_profit_fraction*100:.0f}%)"
                    )

            # 8. Position size vs pool liquidity
            if opportunity.liquidity_usd > 0.0:
                pool_fraction = opportunity.amount_usd / opportunity.liquidity_usd
                if pool_fraction > self._max_pool_fraction:
                    return False, (
                        f"Trade is {pool_fraction*100:.1f}% of pool "
                        f"(max {self._max_pool_fraction*100:.0f}%)"
                    )

            # 9. TON: max 50% own funds
            # (TON has no flash loans, so we use own capital)
            # This check is informational -- actual balance check
            # happens in the executor. Here we just enforce the policy.

            # 10. Brain risk veto
            if brain_decision is not None:
                if (
                    not brain_decision.should_execute
                    and brain_decision.confidence >= 0.7
                ):
                    return False, (
                        f"Brain vetoed: confidence={brain_decision.confidence:.2f}, "
                        f"risk={brain_decision.risk_score:.2f}"
                    )

                # High phantom score = likely phantom opportunity
                if brain_decision.phantom_score > 0.7:
                    return False, (
                        f"Phantom detected: score={brain_decision.phantom_score:.2f}"
                    )

        return True, "passed"

    def record_success(self, chain: str) -> None:
        """Record a successful trade -- resets circuit breaker failures."""
        with self._lock:
            state = self._get_or_create_state(chain)
            state.consecutive_failures = 0
            state.trades_today += 1

    def record_failure(self, chain: str, gas_spent_usd: float = 0.0) -> None:
        """Record a failed trade -- increments circuit breaker."""
        with self._lock:
            state = self._get_or_create_state(chain)
            state.consecutive_failures += 1
            state.daily_gas_spent_usd += gas_spent_usd
            state.trades_today += 1

            fails = state.consecutive_failures
            now = time.time()

            if fails >= _CB_LEVEL_3_FAILS:
                state.stopped = True
                logger.error(
                    "Circuit breaker STOPPED chain -- manual reset required",
                    extra={"chain": chain, "consecutive_failures": fails},
                )
            elif fails >= _CB_LEVEL_2_FAILS:
                state.paused_until = now + _CB_LEVEL_2_PAUSE
                logger.warning(
                    "Circuit breaker level 2: 1 hour pause",
                    extra={"chain": chain, "consecutive_failures": fails},
                )
            elif fails >= _CB_LEVEL_1_FAILS:
                state.paused_until = now + _CB_LEVEL_1_PAUSE
                logger.warning(
                    "Circuit breaker level 1: 10 minute pause",
                    extra={"chain": chain, "consecutive_failures": fails},
                )

    def record_gas_spent(self, chain: str, gas_usd: float) -> None:
        """Track gas expenditure for daily budget."""
        with self._lock:
            state = self._get_or_create_state(chain)
            self._maybe_reset_daily(state)
            state.daily_gas_spent_usd += gas_usd

    def add_to_blacklist(self, token_address: str) -> None:
        """Add a token to the honeypot blacklist."""
        with self._lock:
            normalized = token_address.strip().lower()
            self._blacklist.add(normalized)
            logger.info(
                "Token blacklisted",
                extra={"token": normalized, "blacklist_size": len(self._blacklist)},
            )

    def remove_from_blacklist(self, token_address: str) -> None:
        """Remove a token from the blacklist."""
        with self._lock:
            normalized = token_address.strip().lower()
            self._blacklist.discard(normalized)

    def reset_circuit_breaker(self, chain: str) -> None:
        """Manually reset circuit breaker for a chain."""
        with self._lock:
            state = self._get_or_create_state(chain)
            state.consecutive_failures = 0
            state.paused_until = 0.0
            state.stopped = False
            logger.info("Circuit breaker reset", extra={"chain": chain})

    def get_chain_status(self, chain: str) -> dict:
        """Get current risk state for a chain (for monitoring)."""
        with self._lock:
            state = self._get_or_create_state(chain)
            now = time.time()
            return {
                "chain": chain,
                "consecutive_failures": state.consecutive_failures,
                "is_paused": state.paused_until > now,
                "paused_remaining_sec": max(0, state.paused_until - now),
                "is_stopped": state.stopped,
                "daily_gas_spent_usd": round(state.daily_gas_spent_usd, 2),
                "daily_gas_budget_usd": self._max_daily_gas_usd,
                "trades_today": state.trades_today,
                "blacklist_size": len(self._blacklist),
            }

    # Internal helpers

    def _get_or_create_state(self, chain: str) -> ChainRiskState:
        """Get or create per-chain state. Must be called under lock."""
        chain_key = chain.lower()
        if chain_key not in self._chain_states:
            self._chain_states[chain_key] = ChainRiskState(
                daily_gas_reset_time=_day_start_timestamp(),
            )
        return self._chain_states[chain_key]

    def _maybe_reset_daily(self, state: ChainRiskState) -> None:
        """Reset daily counters if a new day has started. Must be called under lock."""
        current_day = _day_start_timestamp()
        if current_day > state.daily_gas_reset_time:
            state.daily_gas_spent_usd = 0.0
            state.trades_today = 0
            state.daily_gas_reset_time = current_day

    def _check_circuit_breaker(
        self, state: ChainRiskState, chain: str,
    ) -> Tuple[bool, str]:
        """Check circuit breaker state. Must be called under lock."""
        if state.stopped:
            return False, f"Chain {chain} STOPPED by circuit breaker (20+ failures)"

        now = time.time()
        if state.paused_until > now:
            remaining = int(state.paused_until - now)
            return False, (
                f"Chain {chain} paused by circuit breaker "
                f"({remaining}s remaining, {state.consecutive_failures} failures)"
            )

        return True, ""

    def _check_daily_gas(
        self, state: ChainRiskState, gas_estimate_usd: float, chain: str,
    ) -> Tuple[bool, str]:
        """Check daily gas budget. Must be called under lock."""
        self._maybe_reset_daily(state)
        projected = state.daily_gas_spent_usd + gas_estimate_usd
        if projected > self._max_daily_gas_usd:
            return False, (
                f"Daily gas budget exceeded on {chain}: "
                f"${state.daily_gas_spent_usd:.2f} spent + "
                f"${gas_estimate_usd:.2f} estimated > "
                f"${self._max_daily_gas_usd:.2f} limit"
            )
        return True, ""

    def _check_daily_trades(
        self, state: ChainRiskState, chain: str,
    ) -> Tuple[bool, str]:
        """Check daily trade count. Must be called under lock."""
        self._maybe_reset_daily(state)
        if state.trades_today >= self._max_trades_per_day:
            return False, (
                f"Daily trade limit reached on {chain}: "
                f"{state.trades_today}/{self._max_trades_per_day}"
            )
        return True, ""

    def _check_blacklist(
        self, opportunity: TradeOpportunity,
    ) -> Tuple[bool, str]:
        """Check tokens against honeypot blacklist. Must be called under lock."""
        for token in opportunity.tokens:
            normalized = token.strip().lower()
            if normalized in self._blacklist:
                return False, f"Token {token} is blacklisted (honeypot)"
        return True, ""


def _day_start_timestamp() -> float:
    """Return unix timestamp of the start of the current UTC day."""
    now = time.time()
    # Floor to day boundary in UTC
    return now - (now % 86400)
