
import threading
import time
from collections import deque
from dataclasses import dataclass, field
from typing import List, Optional, Tuple

import numpy as np
import torch


@dataclass
class Experience:
    features: np.ndarray
    target: np.ndarray
    weight: float = 1.0
    timestamp: float = field(default_factory=time.time)
    category: str = ""


class ReplayBuffer:

    def __init__(self, capacity: int = 10000):
        self._capacity = capacity
        self._buffer: deque = deque(maxlen=capacity)
        self._lock = threading.Lock()
        self._total_added = 0

    @property
    def size(self) -> int:
        with self._lock:
            return len(self._buffer)

    @property
    def capacity(self) -> int:
        return self._capacity

    @property
    def total_added(self) -> int:
        return self._total_added

    def add(self, experience: Experience) -> None:
        with self._lock:
            self._buffer.append(experience)
            self._total_added += 1

    def add_batch(self, experiences: List[Experience]) -> None:
        with self._lock:
            for exp in experiences:
                self._buffer.append(exp)
                self._total_added += 1

    def sample(self, batch_size: int) -> Optional[Tuple[torch.Tensor, torch.Tensor, torch.Tensor]]:
        with self._lock:
            n = len(self._buffer)
            if n < batch_size:
                return None

            indices = np.random.choice(n, size=batch_size, replace=False)
            samples = [self._buffer[i] for i in indices]

        features = np.stack([s.features for s in samples])
        targets = np.stack([s.target for s in samples])
        weights = np.array([s.weight for s in samples], dtype=np.float32)

        return (
            torch.from_numpy(features).float(),
            torch.from_numpy(targets).float(),
            torch.from_numpy(weights).float(),
        )

    def sample_recent(self, batch_size: int, recency_bias: float = 0.7) -> Optional[Tuple[torch.Tensor, torch.Tensor, torch.Tensor]]:
        with self._lock:
            n = len(self._buffer)
            if n < batch_size:
                return None

            positions = np.arange(n, dtype=np.float64)
            weights = np.exp(recency_bias * positions / n)
            weights /= weights.sum()

            indices = np.random.choice(n, size=batch_size, replace=False, p=weights)
            samples = [self._buffer[i] for i in indices]

        features = np.stack([s.features for s in samples])
        targets = np.stack([s.target for s in samples])
        sample_weights = np.array([s.weight for s in samples], dtype=np.float32)

        return (
            torch.from_numpy(features).float(),
            torch.from_numpy(targets).float(),
            torch.from_numpy(sample_weights).float(),
        )

    def get_stats(self) -> dict:
        with self._lock:
            n = len(self._buffer)
            if n == 0:
                return {
                    "size": 0,
                    "capacity": self._capacity,
                    "total_added": self._total_added,
                    "fill_pct": 0.0,
                }

            ages = [time.time() - s.timestamp for s in self._buffer]
            categories = {}
            for s in self._buffer:
                categories[s.category] = categories.get(s.category, 0) + 1

            return {
                "size": n,
                "capacity": self._capacity,
                "total_added": self._total_added,
                "fill_pct": n / self._capacity * 100,
                "oldest_sec": max(ages),
                "newest_sec": min(ages),
                "avg_age_sec": sum(ages) / len(ages),
                "categories": categories,
            }

    def clear(self) -> None:
        with self._lock:
            self._buffer.clear()


#  PRIORITIZED REPLAY BUFFER

import logging

logger = logging.getLogger("brain_ml")


class PrioritizedReplayBuffer:
    """
    Replay buffer where each experience has a numeric *priority*.
    Sampling probability is proportional to priority, so high-impact
    experiences (large reward / large error) are replayed more often.

    Thread-safe via ``threading.Lock``.

    When the buffer is full the lowest-priority entry is evicted.

    Parameters
    ----------
    capacity : int
        Maximum number of experiences stored.
    """

    def __init__(self, capacity: int = 10_000):
        self._capacity = capacity
        self._lock = threading.Lock()

        # Parallel lists — same index everywhere.
        self._experiences: List[dict] = []
        self._priorities: np.ndarray = np.empty(0, dtype=np.float64)

        self._total_added = 0

    # Properties

    @property
    def size(self) -> int:
        with self._lock:
            return len(self._experiences)

    @property
    def capacity(self) -> int:
        return self._capacity

    @property
    def total_added(self) -> int:
        return self._total_added

    # Core API

    def add(self, experience: dict, priority: float = None) -> None:
        """
        Add an experience with the given priority.

        Parameters
        ----------
        experience : dict
            Arbitrary experience dictionary.
        priority : float or None
            Sampling priority.  Defaults to
            ``abs(experience.get('reward', 0)) + 0.01`` so that
            every entry has a nonzero chance of being sampled.
        """
        if priority is None:
            priority = abs(float(experience.get("reward", 0.0))) + 0.01
        priority = max(priority, 1e-8)  # never zero

        with self._lock:
            if len(self._experiences) >= self._capacity:
                # Evict the lowest-priority entry
                min_idx = int(np.argmin(self._priorities))
                self._experiences[min_idx] = experience
                self._priorities[min_idx] = priority
            else:
                self._experiences.append(experience)
                self._priorities = np.append(self._priorities, priority)

            self._total_added += 1

    def sample(self, batch_size: int = 64) -> List[dict]:
        """
        Sample a batch with probability proportional to priority.

        Returns up to *batch_size* experiences.  If the buffer
        contains fewer entries than *batch_size* all entries are
        returned.
        """
        with self._lock:
            n = len(self._experiences)
            if n == 0:
                return []

            actual_size = min(batch_size, n)

            # Normalize priorities into a probability distribution
            probs = self._priorities[:n].copy()
            total = probs.sum()
            if total <= 0:
                probs = np.ones(n, dtype=np.float64) / n
            else:
                probs /= total

            indices = np.random.choice(
                n, size=actual_size, replace=False, p=probs,
            )
            return [self._experiences[i] for i in indices]

    def update_priority(self, index: int, new_priority: float) -> None:
        """Update the priority of the entry at *index*."""
        new_priority = max(new_priority, 1e-8)
        with self._lock:
            if 0 <= index < len(self._experiences):
                self._priorities[index] = new_priority

    def get_highest_priority(self, n: int = 10) -> List[dict]:
        """Return the *n* experiences with the highest priorities."""
        with self._lock:
            if len(self._experiences) == 0:
                return []
            actual_n = min(n, len(self._experiences))
            top_indices = np.argsort(self._priorities[:len(self._experiences)])[
                -actual_n:
            ][::-1]
            return [self._experiences[i] for i in top_indices]

    def get_stats(self) -> dict:
        """Buffer statistics."""
        with self._lock:
            n = len(self._experiences)
            if n == 0:
                return {
                    "size": 0,
                    "capacity": self._capacity,
                    "total_added": self._total_added,
                    "fill_pct": 0.0,
                }
            prios = self._priorities[:n]
            return {
                "size": n,
                "capacity": self._capacity,
                "total_added": self._total_added,
                "fill_pct": n / self._capacity * 100,
                "priority_min": float(prios.min()),
                "priority_max": float(prios.max()),
                "priority_mean": float(prios.mean()),
            }

    def clear(self) -> None:
        """Clear the buffer."""
        with self._lock:
            self._experiences.clear()
            self._priorities = np.empty(0, dtype=np.float64)
