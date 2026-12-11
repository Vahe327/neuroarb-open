"""
NEUROARB Brain ML V2 -- Short-Term Memory

Wrapper around FeatureStore that provides a memory-semantics interface.
Acts as the brain's "working memory" -- fast, RAM-only, volatile.
Data lost on restart is by design: the system recovers in minutes from
the live swap stream.

Thread-safe: delegates all locking to the underlying FeatureStore.
"""

import logging
from typing import List

from brain_ml.collectors.swap_normalizer import NormalizedSwap
from brain_ml.features.feature_store import FeatureStore

logger = logging.getLogger("brain_ml")

# Approximate bytes per NormalizedSwap held in the FeatureStore.
# NormalizedSwap (slots=True, ~20 fields) ~200 bytes
# + feature vector (np.ndarray float32 * 20) ~80 bytes
# + index overhead (global-id lists, dict entries) ~120 bytes
# + deque slot pointer ~100 bytes
_APPROX_BYTES_PER_SWAP: int = 500


class ShortTermMemory:
    """
    Working-memory facade over FeatureStore.

    Provides human-readable method names (add, get_recent, get_by_pool,
    etc.) and a memory-usage estimator.  All state lives in RAM; nothing
    is persisted to disk.
    """

    def __init__(self, feature_store: FeatureStore) -> None:
        if feature_store is None:
            raise ValueError("feature_store must not be None")
        self.store: FeatureStore = feature_store
        logger.info(
            "ShortTermMemory initialized (capacity=%d swaps, ~%.1f MB budget)",
            self.store._max_size,
            self.store._max_size * _APPROX_BYTES_PER_SWAP / (1024 * 1024),
        )

    # Write

    def add(self, swap: NormalizedSwap) -> None:
        """Remember a new swap event (delegates to FeatureStore.add_swap)."""
        self.store.add_swap(swap)

    # Read

    def get_recent(self, n: int = 100) -> List[NormalizedSwap]:
        """Return the *n* most recent swaps (newest last)."""
        return self.store.get_recent(n)

    def get_all(self) -> List[NormalizedSwap]:
        """Return every swap currently held in memory."""
        return self.store.get_recent(self.store.size)

    def get_by_pool(self, pool_address: str) -> List[NormalizedSwap]:
        """Return all remembered swaps for a specific pool."""
        return self.store.get_by_pool(pool_address)

    def get_by_chain(self, chain: str) -> List[NormalizedSwap]:
        """Return all remembered swaps for a specific chain."""
        return self.store.get_by_chain(chain)

    # Introspection

    @property
    def size(self) -> int:
        """Number of swaps currently in short-term memory."""
        return self.store.size

    def memory_usage_bytes(self) -> int:
        """
        Estimated RAM consumption in bytes.

        This is an approximation: ~500 bytes per swap including the
        NormalizedSwap dataclass, feature vector, and index overhead.
        """
        return self.store.size * _APPROX_BYTES_PER_SWAP

    def get_stats(self) -> dict:
        """Summary statistics for monitoring."""
        usage = self.memory_usage_bytes()
        return {
            "size": self.size,
            "capacity": self.store._max_size,
            "memory_bytes": usage,
            "memory_mb": round(usage / (1024 * 1024), 2),
            "fill_pct": round(self.size / max(self.store._max_size, 1) * 100, 1),
        }
