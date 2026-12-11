"""
NEUROARB Contract Executor -- Retry Manager
Async retry with exponential backoff + jitter and circuit breaker.

Thread-safe. Used for RPC calls, contract interactions, and gRPC calls.
"""

import asyncio
import logging
import random
import threading
import time
from typing import Any, Callable, Optional, TypeVar

logger = logging.getLogger("contract_executor")

T = TypeVar("T")


class CircuitBreaker:
    """
    Circuit breaker pattern -- prevents cascading failures.

    States:
    - CLOSED: normal operation, calls go through.
    - OPEN: too many failures, calls are rejected immediately.
    - HALF_OPEN: after pause, one probe call is allowed to test recovery.

    Thread-safe.
    """

    STATE_CLOSED = "closed"
    STATE_OPEN = "open"
    STATE_HALF_OPEN = "half_open"

    def __init__(
        self,
        name: str,
        max_failures: int = 5,
        pause_seconds: float = 60.0,
    ):
        """
        Args:
            name: Identifier for this breaker (for logging).
            max_failures: Consecutive failures before opening.
            pause_seconds: How long to stay open before half-open probe.
        """
        self._name = name
        self._max_failures = max_failures
        self._pause_seconds = pause_seconds

        self._lock = threading.Lock()
        self._failures = 0
        self._last_failure_time = 0.0
        self._state = self.STATE_CLOSED

    @property
    def state(self) -> str:
        """Current circuit breaker state."""
        with self._lock:
            self._update_state_locked()
            return self._state

    @property
    def is_open(self) -> bool:
        """Whether the circuit is open (rejecting calls)."""
        return self.state == self.STATE_OPEN

    def record_success(self) -> None:
        """Record a successful call -- resets failure counter."""
        with self._lock:
            if self._state == self.STATE_HALF_OPEN:
                logger.info(
                    "Circuit breaker recovered to closed",
                    extra={"breaker_name": self._name},
                )
            self._failures = 0
            self._state = self.STATE_CLOSED

    def record_failure(self) -> None:
        """Record a failed call -- may trip the breaker."""
        with self._lock:
            self._failures += 1
            self._last_failure_time = time.time()

            if self._failures >= self._max_failures:
                if self._state != self.STATE_OPEN:
                    logger.warning(
                        "Circuit breaker opened",
                        extra={
                            "breaker_name": self._name,
                            "failures": self._failures,
                            "pause_sec": self._pause_seconds,
                        },
                    )
                self._state = self.STATE_OPEN

    def allow_request(self) -> bool:
        """
        Check whether a request should be allowed.

        Returns True if the call can proceed (CLOSED or HALF_OPEN probe).
        Returns False if the circuit is OPEN.
        """
        with self._lock:
            self._update_state_locked()

            if self._state == self.STATE_CLOSED:
                return True
            elif self._state == self.STATE_HALF_OPEN:
                # Allow one probe request
                return True
            else:
                return False

    def reset(self) -> None:
        """Manually reset the circuit breaker to closed state."""
        with self._lock:
            self._failures = 0
            self._state = self.STATE_CLOSED
            logger.info("Circuit breaker manually reset", extra={"breaker_name": self._name})

    def get_stats(self) -> dict:
        """Return current state for monitoring."""
        with self._lock:
            self._update_state_locked()
            return {
                "breaker_name": self._name,
                "state": self._state,
                "failures": self._failures,
                "max_failures": self._max_failures,
                "pause_seconds": self._pause_seconds,
                "last_failure_time": self._last_failure_time,
            }

    def _update_state_locked(self) -> None:
        """Transition from OPEN to HALF_OPEN if pause has elapsed. Must hold lock."""
        if self._state == self.STATE_OPEN:
            elapsed = time.time() - self._last_failure_time
            if elapsed >= self._pause_seconds:
                self._state = self.STATE_HALF_OPEN
                logger.info(
                    "Circuit breaker entering half-open state",
                    extra={"breaker_name": self._name, "elapsed_sec": round(elapsed, 1)},
                )


class RetryManager:
    """
    Async retry with exponential backoff, jitter, and optional circuit breaker.

    Usage:
        rm = RetryManager()

        result = await rm.retry_async(
            some_async_function,
            max_attempts=3,
            base_delay=0.1,
        )
    """

    def __init__(
        self,
        circuit_breaker: Optional[CircuitBreaker] = None,
    ):
        """
        Args:
            circuit_breaker: Optional circuit breaker to integrate with.
                If provided, calls are rejected when breaker is open,
                and successes/failures are reported to it.
        """
        self._cb = circuit_breaker
        self._lock = threading.Lock()
        self._total_retries = 0
        self._total_successes = 0
        self._total_failures = 0

    async def retry_async(
        self,
        func: Callable,
        *args: Any,
        max_attempts: int = 3,
        base_delay: float = 0.1,
        max_delay: float = 5.0,
        retryable_exceptions: tuple = (Exception,),
        **kwargs: Any,
    ) -> Any:
        """
        Retry an async function with exponential backoff + jitter.

        Args:
            func: Async callable to retry.
            *args: Positional arguments for func.
            max_attempts: Maximum number of attempts (1 = no retry).
            base_delay: Initial delay in seconds before first retry.
            max_delay: Maximum delay between retries.
            retryable_exceptions: Exception types that trigger a retry.
            **kwargs: Keyword arguments for func.

        Returns:
            Result of func() on success.

        Raises:
            The last exception if all attempts fail.
            RuntimeError if circuit breaker is open.
        """
        if max_attempts < 1:
            raise ValueError("max_attempts must be >= 1")

        # Circuit breaker check
        if self._cb is not None and not self._cb.allow_request():
            raise RuntimeError(
                f"Circuit breaker '{self._cb._name}' is open, "
                f"request rejected"
            )

        last_exception: Optional[Exception] = None

        for attempt in range(max_attempts):
            try:
                result = await func(*args, **kwargs)

                # Success
                if self._cb is not None:
                    self._cb.record_success()

                with self._lock:
                    self._total_successes += 1

                return result

            except retryable_exceptions as exc:
                last_exception = exc
                is_last = attempt == max_attempts - 1

                with self._lock:
                    self._total_retries += 1

                if is_last:
                    # Final attempt failed
                    if self._cb is not None:
                        self._cb.record_failure()
                    with self._lock:
                        self._total_failures += 1

                    logger.warning(
                        "All retry attempts exhausted",
                        extra={
                            "func": _func_name(func),
                            "attempts": max_attempts,
                            "last_error": str(exc),
                        },
                    )
                    raise

                # Calculate delay with exponential backoff + jitter
                delay = _backoff_delay(attempt, base_delay, max_delay)

                logger.debug(
                    "Retrying after error",
                    extra={
                        "func": _func_name(func),
                        "attempt": attempt + 1,
                        "max_attempts": max_attempts,
                        "delay_sec": round(delay, 3),
                        "error": str(exc),
                    },
                )

                await asyncio.sleep(delay)

        # Should not reach here, but just in case
        if last_exception is not None:
            raise last_exception
        raise RuntimeError("retry_async: unexpected state, no result and no exception")

    def retry_sync(
        self,
        func: Callable,
        *args: Any,
        max_attempts: int = 3,
        base_delay: float = 0.1,
        max_delay: float = 5.0,
        retryable_exceptions: tuple = (Exception,),
        **kwargs: Any,
    ) -> Any:
        """
        Synchronous retry with exponential backoff + jitter.

        Same logic as retry_async but uses time.sleep instead of asyncio.sleep.
        """
        if max_attempts < 1:
            raise ValueError("max_attempts must be >= 1")

        if self._cb is not None and not self._cb.allow_request():
            raise RuntimeError(
                f"Circuit breaker '{self._cb._name}' is open, "
                f"request rejected"
            )

        last_exception: Optional[Exception] = None

        for attempt in range(max_attempts):
            try:
                result = func(*args, **kwargs)

                if self._cb is not None:
                    self._cb.record_success()
                with self._lock:
                    self._total_successes += 1

                return result

            except retryable_exceptions as exc:
                last_exception = exc
                is_last = attempt == max_attempts - 1

                with self._lock:
                    self._total_retries += 1

                if is_last:
                    if self._cb is not None:
                        self._cb.record_failure()
                    with self._lock:
                        self._total_failures += 1

                    logger.warning(
                        "All sync retry attempts exhausted",
                        extra={
                            "func": _func_name(func),
                            "attempts": max_attempts,
                            "last_error": str(exc),
                        },
                    )
                    raise

                delay = _backoff_delay(attempt, base_delay, max_delay)

                logger.debug(
                    "Retrying sync after error",
                    extra={
                        "func": _func_name(func),
                        "attempt": attempt + 1,
                        "max_attempts": max_attempts,
                        "delay_sec": round(delay, 3),
                        "error": str(exc),
                    },
                )

                time.sleep(delay)

        if last_exception is not None:
            raise last_exception
        raise RuntimeError("retry_sync: unexpected state, no result and no exception")

    def get_stats(self) -> dict:
        """Return retry statistics for monitoring."""
        with self._lock:
            stats = {
                "total_retries": self._total_retries,
                "total_successes": self._total_successes,
                "total_failures": self._total_failures,
            }
        if self._cb is not None:
            stats["circuit_breaker"] = self._cb.get_stats()
        return stats


def _backoff_delay(attempt: int, base_delay: float, max_delay: float) -> float:
    """
    Compute exponential backoff delay with full jitter.

    delay = min(base * 2^attempt, max_delay) * random(0.5, 1.0)
    """
    exponential = base_delay * (2 ** attempt)
    capped = min(exponential, max_delay)
    # Full jitter: random between 50% and 100% of the computed delay
    jitter = random.uniform(0.5, 1.0)
    return capped * jitter


def _func_name(func: Callable) -> str:
    """Get a readable name for a callable."""
    name = getattr(func, "__qualname__", None) or getattr(func, "__name__", None)
    if name is not None:
        return name
    return repr(func)
