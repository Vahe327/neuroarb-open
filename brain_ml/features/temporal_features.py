"""
NEUROARB Brain ML V2 -- Temporal Feature Buffer

Maintains per-pool sequences of feature vectors for time-series models
(LSTM / Transformer).  Each pool gets a bounded deque; the buffer
returns zero-padded fixed-length sequences on demand.

Thread-safe: every mutation goes through a single Lock.
"""

import logging
import threading
from collections import deque
from typing import Deque, Dict, List

import numpy as np

logger = logging.getLogger("brain_ml")


class TemporalFeatureBuffer:
    """
    Per-pool ring-buffer of feature vectors.

    Parameters
    ----------
    window_size : int
        Maximum number of feature snapshots to retain per pool.
    feature_dim : int
        Expected length of each feature vector.
    """

    def __init__(
        self,
        window_size: int = 100,
        feature_dim: int = 15,
    ) -> None:
        if window_size < 1:
            raise ValueError("window_size must be >= 1")
        if feature_dim < 1:
            raise ValueError("feature_dim must be >= 1")

        self._window_size: int = window_size
        self._feature_dim: int = feature_dim
        self._lock: threading.Lock = threading.Lock()

        # pool_address -> deque of np.ndarray vectors
        self._buffers: Dict[str, Deque[np.ndarray]] = {}

    #  INGEST

    def add(self, pool_address: str, features: np.ndarray) -> None:
        """
        Append a feature vector for *pool_address*.

        If *features* is longer than ``feature_dim`` it is truncated;
        if shorter it is zero-padded on the right.  This way callers
        can safely pass vectors of varying provenance.
        """
        vec = self._normalize_vector(features)

        with self._lock:
            buf = self._buffers.get(pool_address)
            if buf is None:
                buf = deque(maxlen=self._window_size)
                self._buffers[pool_address] = buf
            buf.append(vec)

    #  QUERY

    def get_sequence(
        self,
        pool_address: str,
        seq_len: int = 20,
    ) -> np.ndarray:
        """
        Return a fixed-shape array ``[seq_len, feature_dim]`` for the
        given pool.

        If the pool has fewer than *seq_len* snapshots the array is
        **left-padded** with zeros (oldest = index 0).  If the pool is
        unknown the entire array is zeros.

        Parameters
        ----------
        pool_address : str
        seq_len : int
            Desired sequence length.  Must be >= 1.

        Returns
        -------
        np.ndarray of shape ``(seq_len, feature_dim)`` and dtype float32.
        """
        if seq_len < 1:
            seq_len = 1

        result = np.zeros(
            (seq_len, self._feature_dim), dtype=np.float32
        )

        with self._lock:
            buf = self._buffers.get(pool_address)
            if buf is None or len(buf) == 0:
                return result

            available = min(len(buf), seq_len)
            # Copy the *last* ``available`` items into the tail of result
            # so that the most recent item is at result[-1].
            start_buf = len(buf) - available
            start_res = seq_len - available
            for i in range(available):
                result[start_res + i] = buf[start_buf + i]

        return result

    #  HOUSEKEEPING

    @property
    def pool_count(self) -> int:
        """Number of pools currently tracked."""
        return len(self._buffers)

    def cleanup_dead_pools(self, min_swaps: int = 5) -> int:
        """
        Remove pools with fewer than *min_swaps* recorded snapshots.

        Useful for periodic memory reclamation: pools that received
        only one or two observations are unlikely to produce meaningful
        temporal patterns.

        Returns the number of pools removed.
        """
        removed = 0
        with self._lock:
            dead: List[str] = [
                addr
                for addr, buf in self._buffers.items()
                if len(buf) < min_swaps
            ]
            for addr in dead:
                del self._buffers[addr]
                removed += 1

        if removed > 0:
            logger.debug(
                "temporal_features: removed %d pools with < %d snapshots",
                removed, min_swaps,
            )
        return removed

    #  INTERNALS

    def _normalize_vector(self, features: np.ndarray) -> np.ndarray:
        """
        Ensure *features* is a 1-D float32 array of exactly
        ``self._feature_dim`` elements.
        """
        flat = np.asarray(features, dtype=np.float32).ravel()

        if flat.shape[0] == self._feature_dim:
            return flat

        vec = np.zeros(self._feature_dim, dtype=np.float32)
        copy_len = min(flat.shape[0], self._feature_dim)
        vec[:copy_len] = flat[:copy_len]
        return vec
