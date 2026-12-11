"""
NEUROARB Brain ML V2 -- Memory Optimizer

Two classes:

1. KnowledgeCompressor -- enforces the 18 MB total RAM budget for
   all brain_ml components.  Periodically measures each component and
   compresses those that exceed their individual cap or when the total
   budget is breached.

2. ForgettingCurve -- Ebbinghaus-style exponential decay that weights
   older observations lower than fresh ones.  Certain facts (honeypots,
   critical failures) are marked as permanent and never decay.

Thread-safe.  All floats (ML code, not financial path).
"""

import logging
import math
import sys
import threading
import time
from dataclasses import dataclass, field
from typing import Callable, Dict, Optional, Set

logger = logging.getLogger("brain_ml")


#  KNOWLEDGE COMPRESSOR

@dataclass
class ComponentInfo:
    """Metadata about a registered memory component."""
    component: object
    max_bytes: int
    current_bytes: int = 0
    compressions: int = 0


class KnowledgeCompressor:
    """
    Enforces a global RAM budget (default 18 MB) across all brain_ml
    components.

    Each component is registered with a name and a maximum byte
    allowance.  On each ``check_and_compress()`` call (intended to
    run every ~60 seconds), the compressor measures actual usage and
    triggers targeted or emergency compression as needed.
    """

    BUDGET_MB: int = 18

    def __init__(self, budget_mb: int = 18) -> None:
        self.budget_bytes: int = budget_mb * 1024 * 1024
        self._lock = threading.Lock()
        self.components: Dict[str, ComponentInfo] = {}

        logger.info(
            "KnowledgeCompressor initialized (budget=%d MB, %d bytes)",
            budget_mb, self.budget_bytes,
        )

    # Registration

    def register_component(
        self,
        name: str,
        component: object,
        max_bytes: int,
    ) -> None:
        """
        Register a named component with its individual byte limit.

        Typical allocations:
            feature_store   10 MB
            replay_buffer    5 MB
            opinions       200 KB
            hypothesis_engine 50 KB
            temporal_buffers  2 MB
            models         500 KB
        """
        with self._lock:
            self.components[name] = ComponentInfo(
                component=component,
                max_bytes=max_bytes,
            )
        logger.debug(
            "Registered component '%s' (limit=%d bytes, %.1f KB)",
            name, max_bytes, max_bytes / 1024,
        )

    # Core loop entry-point

    def check_and_compress(self) -> None:
        """
        Measure every component, compress those over their individual
        limit, and if the total exceeds the global budget run an
        emergency compression pass.
        """
        with self._lock:
            total = 0
            over_budget: list = []

            for name, info in self.components.items():
                size = self._measure_size(info.component)
                info.current_bytes = size
                total += size

                if size > info.max_bytes:
                    over_budget.append(name)

            # Per-component compression
            for name in over_budget:
                info = self.components[name]
                logger.info(
                    "Component '%s' over limit: %d / %d bytes (%.0f%%)",
                    name, info.current_bytes, info.max_bytes,
                    info.current_bytes / max(info.max_bytes, 1) * 100,
                )
                self._compress_component(name, info)

            # Global budget check
            if total > self.budget_bytes:
                excess = total - self.budget_bytes
                logger.warning(
                    "EMERGENCY: memory budget exceeded by %d bytes "
                    "(total=%d, budget=%d), compressing all",
                    excess, total, self.budget_bytes,
                )
                self._emergency_compress(excess)

    # Measurement

    @staticmethod
    def _measure_size(component: object) -> int:
        """
        Estimate the memory footprint of a component.

        Prefers component-specific methods (``memory_usage_bytes()``,
        ``memory_usage()``) and falls back to ``sys.getsizeof``.
        """
        if hasattr(component, "memory_usage_bytes"):
            try:
                return int(component.memory_usage_bytes())
            except Exception:
                pass

        if hasattr(component, "memory_usage"):
            try:
                return int(component.memory_usage())
            except Exception:
                pass

        # Fallback: rough sys.getsizeof (does not recurse)
        try:
            return sys.getsizeof(component)
        except Exception:
            return 0

    # Per-component compression strategies

    def _compress_component(self, name: str, info: ComponentInfo) -> None:
        """Apply a component-specific shrink strategy."""
        comp = info.component
        info.compressions += 1

        try:
            if name == "feature_store":
                # Shrink deque to 70% of current size
                if hasattr(comp, "_swaps") and hasattr(comp, "_lock"):
                    with comp._lock:
                        current = len(comp._swaps)
                        target = int(current * 0.7)
                        while len(comp._swaps) > target:
                            comp._swaps.popleft()
                            if comp._features:
                                comp._features.popleft()
                            comp._base_id += 1
                    logger.info("Compressed feature_store: %d -> %d swaps", current, target)

            elif name == "replay_buffer":
                # Evict lowest-priority 30% (oldest items)
                if hasattr(comp, "_buffer") and hasattr(comp, "_lock"):
                    with comp._lock:
                        current = len(comp._buffer)
                        evict = int(current * 0.3)
                        for _ in range(evict):
                            if comp._buffer:
                                comp._buffer.popleft()
                    logger.info("Compressed replay_buffer: evicted %d items", evict)

            elif name == "temporal_buffers":
                # Remove pools with fewer than 5 snapshots
                if hasattr(comp, "cleanup_dead_pools"):
                    removed = comp.cleanup_dead_pools(min_swaps=5)
                    logger.info("Compressed temporal_buffers: removed %d pools", removed)

            elif name == "opinions":
                # Remove entities not seen recently (heuristic: evict oldest 30%)
                if hasattr(comp, "_stores") and hasattr(comp, "_lock"):
                    removed = 0
                    with comp._lock:
                        for store in comp._stores.values():
                            target_size = int(len(store) * 0.7)
                            while len(store) > target_size:
                                evict_key = next(iter(store))
                                del store[evict_key]
                                removed += 1
                    logger.info("Compressed opinions: removed %d entities", removed)

            else:
                # Generic: try clear or similar
                if hasattr(comp, "clear"):
                    comp.clear()
                    logger.info("Compressed '%s' via clear()", name)
                else:
                    logger.warning("No compression strategy for component '%s'", name)

        except Exception as e:
            logger.error("Failed to compress component '%s': %s", name, e)

    def _emergency_compress(self, excess_bytes: int) -> None:
        """Compress ALL components by ~30% to recover memory."""
        for name, info in self.components.items():
            if info.current_bytes > 0:
                self._compress_component(name, info)

    # Reporting

    def get_memory_report(self) -> dict:
        """
        Return a per-component breakdown of memory usage.

        Each entry contains current_bytes, max_bytes, usage_pct,
        and compressions count.
        """
        with self._lock:
            total = 0
            report: Dict[str, dict] = {}
            for name, info in self.components.items():
                size = self._measure_size(info.component)
                info.current_bytes = size
                total += size
                report[name] = {
                    "current_bytes": size,
                    "max_bytes": info.max_bytes,
                    "usage_pct": round(size / max(info.max_bytes, 1) * 100, 1),
                    "compressions": info.compressions,
                }

            report["_total"] = {
                "current_bytes": total,
                "max_bytes": self.budget_bytes,
                "usage_pct": round(total / max(self.budget_bytes, 1) * 100, 1),
            }

        return report


#  FORGETTING CURVE

class ForgettingCurve:
    """
    Ebbinghaus-style exponential decay for weighting observations.

    importance = exp(-decay_rate * age_hours)

    Certain events are marked permanent (honeypots, critical failures,
    confirmed hypotheses) and always return importance = 1.0.
    """

    # Event types that receive slower forgetting (own trades are more valuable)
    _SLOW_DECAY_TYPES: frozenset = frozenset({"own_trade", "own_swap"})

    # Event types that are never forgotten
    _PERMANENT_TYPES: frozenset = frozenset({
        "honeypot",
        "critical_fail",
        "confirmed_hypothesis",
    })

    def __init__(self, decay_rate: float = 0.1) -> None:
        if decay_rate <= 0:
            raise ValueError("decay_rate must be positive")
        self.decay_rate: float = decay_rate
        self._lock = threading.Lock()
        self._permanent_memory: Set[str] = set()
        self._permanent_reasons: Dict[str, str] = {}

        logger.info(
            "ForgettingCurve initialized (decay_rate=%.4f, half_life=%.1f hours)",
            decay_rate, math.log(2) / decay_rate,
        )

    # Core API

    def importance_weight(self, age_hours: float, event_type: str) -> float:
        """
        Compute an importance weight in [0, 1] for an observation.

        Parameters
        ----------
        age_hours : float
            How old the observation is, in hours.
        event_type : str
            Category of the event (e.g. "foreign_swap", "own_trade",
            "honeypot").

        Returns
        -------
        float in [0.0, 1.0].
        """
        if age_hours < 0:
            age_hours = 0.0

        # Permanent events never decay
        if event_type in self._PERMANENT_TYPES:
            return 1.0

        # Own trades decay slower (half the rate)
        if event_type in self._SLOW_DECAY_TYPES:
            return math.exp(-self.decay_rate * 0.5 * age_hours)

        # Standard decay
        return math.exp(-self.decay_rate * age_hours)

    def mark_permanent(self, fact_hash: str, reason: str) -> None:
        """
        Mark a fact as permanently remembered (never forgotten).

        Use this for honeypot detections, critical contract failures,
        and confirmed hypotheses that should persist indefinitely.
        """
        with self._lock:
            self._permanent_memory.add(fact_hash)
            self._permanent_reasons[fact_hash] = reason
        logger.info("Permanently remembering: %s (hash=%s)", reason, fact_hash[:16])

    def is_permanent(self, fact_hash: str) -> bool:
        """Check if a fact has been marked permanent."""
        with self._lock:
            return fact_hash in self._permanent_memory

    def should_forget(
        self,
        age_hours: float,
        event_type: str,
        threshold: float = 0.1,
    ) -> bool:
        """
        Determine whether an observation is old enough to discard.

        Returns True when the importance weight drops below *threshold*
        (default 0.1 = 10% residual importance).
        """
        weight = self.importance_weight(age_hours, event_type)
        return weight < threshold

    # Stats

    def get_stats(self) -> dict:
        """Return summary statistics."""
        with self._lock:
            permanent_count = len(self._permanent_memory)
        return {
            "decay_rate": self.decay_rate,
            "half_life_hours": round(math.log(2) / self.decay_rate, 2),
            "permanent_count": permanent_count,
        }
