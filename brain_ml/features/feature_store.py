"""
NEUROARB Brain ML V2 -- Feature Store

In-memory ring-buffer that holds the last N normalized swaps together
with their precomputed feature vectors.  Provides fast O(1) append,
O(1) random access, and indexed lookup by pool / chain.

Thread-safe: every mutation acquires a single Lock so callers from
the gRPC server thread-pool do not race.
"""

import logging
import threading
import time
from collections import deque
from typing import Deque, Dict, List, Optional

import numpy as np

from brain_ml.collectors.swap_normalizer import NormalizedSwap
from brain_ml.features.swap_features import extract_swap_features

logger = logging.getLogger("brain_ml")

# How far back (in seconds) the rolling 1h window extends.
_ONE_HOUR_SEC: float = 3600.0


class FeatureStore:
    """
    Fixed-capacity ring-buffer of (NormalizedSwap, feature_vector) pairs.

    Indexes
    -------
    * ``by_pool[pool_address]``  -- list of integer positions (into
      ``self._swaps``) that belong to that pool.
    * ``by_chain[chain]``        -- same, keyed by chain name.

    When the deque rotates out old items the indexes are **not** pruned
    eagerly (that would be O(n) per insert).  Instead, stale entries are
    silently skipped at query time and the indexes are compacted lazily
    after every ``_COMPACT_EVERY`` inserts.
    """

    _COMPACT_EVERY: int = 500  # compact indexes every N inserts

    def __init__(self, max_size: int = 10_000) -> None:
        if max_size < 1:
            raise ValueError("max_size must be >= 1")

        self._max_size: int = max_size
        self._lock: threading.Lock = threading.Lock()

        # Core storage -- deques auto-evict from the left when full.
        self._swaps: Deque[NormalizedSwap] = deque(maxlen=max_size)
        self._features: Deque[np.ndarray] = deque(maxlen=max_size)

        # Monotonic insertion counter: the *global* id of the last
        # element pushed.  Position inside the deque is
        # ``global_id - self._base_id``.
        self._next_id: int = 0
        self._base_id: int = 0  # global id of deque[0]

        # Secondary indexes: key -> list[global_id]
        self._by_pool: Dict[str, List[int]] = {}
        self._by_chain: Dict[str, List[int]] = {}

        self._inserts_since_compact: int = 0

    #  PUBLIC API

    @property
    def size(self) -> int:
        """Current number of stored swaps (lock-free read)."""
        return len(self._swaps)

    def add_swap(self, swap: NormalizedSwap) -> np.ndarray:
        """
        Append a swap, compute its feature vector, and update indexes.

        Returns the computed feature vector (shape ``(20,)``).
        """
        fv = extract_swap_features(swap)

        with self._lock:
            gid = self._next_id
            self._next_id += 1

            self._swaps.append(swap)
            self._features.append(fv)

            # If the deque evicted an item, bump the base.
            self._base_id = self._next_id - len(self._swaps)

            # Update indexes.
            if swap.pool_address:
                self._by_pool.setdefault(swap.pool_address, []).append(gid)
            if swap.chain:
                self._by_chain.setdefault(swap.chain, []).append(gid)

            # Lazy compaction.
            self._inserts_since_compact += 1
            if self._inserts_since_compact >= self._COMPACT_EVERY:
                self._compact_indexes()
                self._inserts_since_compact = 0

        return fv

    def get_recent(self, n: int = 100) -> List[NormalizedSwap]:
        """Return the last *n* swaps (most recent last)."""
        with self._lock:
            if n >= len(self._swaps):
                return list(self._swaps)
            # Slice the last n items from the deque.
            start = len(self._swaps) - n
            return [self._swaps[i] for i in range(start, len(self._swaps))]

    # Alias for BatchTrainer compatibility
    get_recent_swaps = get_recent

    def swap_to_features(self, swap: NormalizedSwap) -> np.ndarray:
        """Convert a swap to its feature vector (shape ``(20,)``)."""
        return extract_swap_features(swap)

    def get_by_pool(self, pool_address: str) -> List[NormalizedSwap]:
        """Return all stored swaps for a given pool address."""
        with self._lock:
            return self._resolve_ids(
                self._by_pool.get(pool_address, [])
            )

    def get_by_chain(self, chain: str) -> List[NormalizedSwap]:
        """Return all stored swaps for a given chain."""
        with self._lock:
            return self._resolve_ids(
                self._by_chain.get(chain, [])
            )

    def get_pool_stats(self, pool_address: str) -> Dict[str, float]:
        """
        Compute rolling 1-hour statistics for a pool.

        Returns
        -------
        dict with keys:
            swap_count_1h   -- number of swaps in the last hour
            volume_1h       -- total amount_in_usd over the last hour
            unique_traders  -- distinct tx_hash signers (approx via tx_hash)
            avg_slippage    -- mean absolute slippage in bps
        """
        now = time.time()
        cutoff = now - _ONE_HOUR_SEC

        swap_count: int = 0
        volume: float = 0.0
        slippage_sum: float = 0.0
        traders: set = set()

        with self._lock:
            gids = self._by_pool.get(pool_address, [])
            for gid in gids:
                idx = gid - self._base_id
                if idx < 0 or idx >= len(self._swaps):
                    continue
                swap = self._swaps[idx]
                if swap.timestamp < cutoff:
                    continue
                swap_count += 1
                volume += swap.amount_in_usd
                slippage_sum += abs(swap.slippage_bps)
                if swap.tx_hash:
                    traders.add(swap.tx_hash)

        avg_slip = slippage_sum / swap_count if swap_count > 0 else 0.0
        return {
            "swap_count_1h": float(swap_count),
            "volume_1h": volume,
            "unique_traders": float(len(traders)),
            "avg_slippage": avg_slip,
        }

    #  INTERNALS (must be called under self._lock)

    def _resolve_ids(self, gids: List[int]) -> List[NormalizedSwap]:
        """Map global-ids to swap objects, skipping stale entries."""
        result: List[NormalizedSwap] = []
        for gid in gids:
            idx = gid - self._base_id
            if 0 <= idx < len(self._swaps):
                result.append(self._swaps[idx])
        return result

    def _compact_indexes(self) -> None:
        """Remove stale global-ids from secondary indexes."""
        min_valid = self._base_id
        max_valid = self._base_id + len(self._swaps) - 1

        for idx_dict in (self._by_pool, self._by_chain):
            dead_keys: List[str] = []
            for key, gids in idx_dict.items():
                pruned = [g for g in gids if min_valid <= g <= max_valid]
                if pruned:
                    idx_dict[key] = pruned
                else:
                    dead_keys.append(key)
            for k in dead_keys:
                del idx_dict[k]
