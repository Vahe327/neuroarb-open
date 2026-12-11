"""
NEUROARB Brain ML — Curiosity Engine
Prioritize what the brain should investigate next.

Maintains a priority queue of investigation tasks. Higher priority (lower
number) tasks are dequeued first. Explored targets are tracked to avoid
redundant investigation. All buffers are bounded.

Task priorities:
  1 (highest): unknown contracts, pool anomalies
  2: competitor bots, new DEXes
  3: model retraining
  4 (lowest): general exploration / idle tasks

Thread-safe. No Decimal (ML code uses float).
"""

import hashlib
import logging
import threading
import time
from dataclasses import dataclass, field
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml")

# Constants

PRIORITY_CRITICAL = 1
PRIORITY_HIGH = 2
PRIORITY_MEDIUM = 3
PRIORITY_LOW = 4

MAX_QUEUE_SIZE = 100
MAX_EXPLORED_SIZE = 50_000


# Dataclasses

@dataclass
class CuriosityTask:
    """A task for the brain to investigate."""
    type: str                       # contract, anomaly, competitor, dex, retrain, explore
    target: str                     # address or model name
    chain: str                      # blockchain name
    reason: str                     # why we should investigate
    priority: int                   # 1=highest, 4=lowest
    created_at: float = field(default_factory=time.time)

    def task_hash(self) -> str:
        """Unique hash for deduplication."""
        raw = f"{self.type}:{self.target}:{self.chain}"
        return hashlib.sha256(raw.encode()).hexdigest()[:16]


# CuriosityEngine

class CuriosityEngine:
    """
    Maintains a priority queue of investigation tasks for the brain.
    Deduplicates via explored set. Bounded memory.
    """

    def __init__(self, cpu_budget_pct: float = 0.2):
        self._lock = threading.Lock()

        self.cpu_budget_pct = cpu_budget_pct
        self.max_queue_size = MAX_QUEUE_SIZE

        # Priority queue: sorted list, lowest priority number first
        self.task_queue: List[CuriosityTask] = []

        # Explored targets: don't re-investigate
        self.explored: set = set()

        # Stats
        self._total_queued = 0
        self._total_completed = 0
        self._total_duplicates_skipped = 0
        self._created_at = time.time()

        logger.info("CuriosityEngine initialized (cpu_budget=%.0f%%, max_queue=%d)",
                     cpu_budget_pct * 100, MAX_QUEUE_SIZE)

    # Event handlers (queue tasks)

    def on_new_contract_detected(self, address: str, chain: str) -> Optional[CuriosityTask]:
        """Unknown contract seen on-chain. Priority 1."""
        return self._enqueue(CuriosityTask(
            type="contract",
            target=address,
            chain=chain,
            reason="investigate unknown contract",
            priority=PRIORITY_CRITICAL,
        ))

    def on_pool_anomaly(self, pool_address: str, anomaly_type: str) -> Optional[CuriosityTask]:
        """Pool showing anomalous behavior. Priority 1."""
        return self._enqueue(CuriosityTask(
            type="anomaly",
            target=pool_address,
            chain="",
            reason=f"investigate anomaly: {anomaly_type}",
            priority=PRIORITY_CRITICAL,
        ))

    def on_profitable_bot_detected(self, bot_address: str, chain: str = "") -> Optional[CuriosityTask]:
        """A competitor bot was observed making profit. Priority 2."""
        return self._enqueue(CuriosityTask(
            type="competitor",
            target=bot_address,
            chain=chain,
            reason="study competitor bot",
            priority=PRIORITY_HIGH,
        ))

    def on_new_dex_found(self, dex_address: str, chain: str) -> Optional[CuriosityTask]:
        """New DEX discovered on a chain. Priority 2."""
        return self._enqueue(CuriosityTask(
            type="dex",
            target=dex_address,
            chain=chain,
            reason="study new DEX",
            priority=PRIORITY_HIGH,
        ))

    def on_model_degradation(self, model_name: str) -> Optional[CuriosityTask]:
        """A model is underperforming. Priority 3."""
        return self._enqueue(CuriosityTask(
            type="retrain",
            target=model_name,
            chain="",
            reason=f"retrain degraded model: {model_name}",
            priority=PRIORITY_MEDIUM,
        ))

    def on_idle(self) -> Optional[CuriosityTask]:
        """System is idle, explore something. Priority 4."""
        return self._enqueue(CuriosityTask(
            type="explore",
            target="general",
            chain="",
            reason="general exploration during idle time",
            priority=PRIORITY_LOW,
        ))

    # Core queue management

    def _enqueue(self, task: CuriosityTask) -> Optional[CuriosityTask]:
        """Add task to priority queue if not already explored or queued."""
        task_hash = task.task_hash()

        with self._lock:
            # Skip if already explored
            if task_hash in self.explored:
                self._total_duplicates_skipped += 1
                return None

            # Skip if already in queue
            for existing in self.task_queue:
                if existing.task_hash() == task_hash:
                    self._total_duplicates_skipped += 1
                    return None

            # Evict lowest-priority tasks if queue is full
            if len(self.task_queue) >= self.max_queue_size:
                # Remove the lowest priority (highest number) and oldest task
                if self.task_queue:
                    worst = max(self.task_queue, key=lambda t: (t.priority, t.created_at))
                    # Only evict if new task has higher priority
                    if task.priority < worst.priority:
                        self.task_queue.remove(worst)
                    else:
                        # Queue full with equal or higher priority tasks
                        self._total_duplicates_skipped += 1
                        return None

            # Insert and maintain sorted order (by priority, then created_at)
            self.task_queue.append(task)
            self.task_queue.sort(key=lambda t: (t.priority, t.created_at))
            self._total_queued += 1

        logger.debug("Curiosity task queued [P%d]: %s (%s on %s)",
                      task.priority, task.reason, task.target[:16], task.chain or "n/a")
        return task

    def get_next_task(self) -> Optional[CuriosityTask]:
        """
        Pop the highest-priority task that hasn't been explored yet.
        Marks it as explored so it won't be re-investigated.
        """
        with self._lock:
            while self.task_queue:
                task = self.task_queue.pop(0)
                task_hash = task.task_hash()

                # Double-check not explored (could have been explored
                # between enqueue and dequeue)
                if task_hash in self.explored:
                    continue

                # Mark as explored
                self.explored.add(task_hash)
                self._total_completed += 1

                # Bound explored set
                if len(self.explored) > MAX_EXPLORED_SIZE:
                    # Remove half the oldest entries (arbitrary eviction)
                    excess = len(self.explored) - (MAX_EXPLORED_SIZE // 2)
                    for _ in range(excess):
                        self.explored.pop()

                logger.debug("Curiosity task dequeued [P%d]: %s",
                              task.priority, task.reason)
                return task

        return None

    # Stats

    def get_stats(self) -> dict:
        """Return curiosity engine statistics."""
        with self._lock:
            tasks_by_priority: Dict[int, int] = {}
            for task in self.task_queue:
                tasks_by_priority[task.priority] = tasks_by_priority.get(task.priority, 0) + 1

        return {
            "queue_size": len(self.task_queue),
            "explored_count": len(self.explored),
            "total_queued": self._total_queued,
            "total_completed": self._total_completed,
            "total_duplicates_skipped": self._total_duplicates_skipped,
            "tasks_by_priority": tasks_by_priority,
            "cpu_budget_pct": self.cpu_budget_pct,
            "uptime_sec": time.time() - self._created_at,
        }
