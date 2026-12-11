"""
NEUROARB Brain ML — What-If Simulator
Analyze missed opportunities and alternative decisions after the fact.

Two simulation modes:
  REGRET  — "What if we had traded that skipped opportunity?"
  ALTERNATIVE — "What if we used different size/gas/timing?"

Results feed back into the learning loop as learning signals.
Thread-safe. All buffers bounded. No Decimal (ML code uses float).
"""

import collections
import logging
import threading
import time
from dataclasses import dataclass, field
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml")

# Constants

TASK_REGRET = "REGRET"
TASK_ALTERNATIVE = "ALTERNATIVE"
MAX_PROCESS_PER_CYCLE = 10
SIZE_VARIANTS = (0.5, 0.75, 1.5, 2.0)


# Dataclasses

@dataclass
class SimulationTask:
    """A queued simulation to run."""
    type: str                       # REGRET or ALTERNATIVE
    data: dict                      # opportunity or trade_result
    reason: str = ""                # why skipped / what to test
    created_at: float = field(default_factory=time.time)


@dataclass
class SimulationResult:
    """Result of a what-if simulation."""
    type: str                       # REGRET or ALTERNATIVE
    actual_profit: float            # what actually happened (0 for skips)
    simulated_profit: float         # what could have happened
    improvement: float              # simulated - actual
    learning_signal: str            # human-readable insight
    learning_value: float           # 0-1: how useful this signal is for learning
    variant: str = ""               # e.g., "size_1.5x" for alternatives
    timestamp: float = field(default_factory=time.time)


# WhatIfSimulator

class WhatIfSimulator:
    """
    Simulates alternative decisions for missed opportunities and completed trades.
    Produces learning signals that can feed back into model training.
    """

    def __init__(self, feature_store=None):
        self._lock = threading.Lock()

        self.feature_store = feature_store

        # Bounded queues
        self.simulation_queue: collections.deque = collections.deque(maxlen=100)
        self.results_buffer: collections.deque = collections.deque(maxlen=1000)

        # Aggregate stats
        self.stats: Dict[str, float] = {
            "regret_total": 0.0,
            "alternatives_tested": 0,
            "regret_tasks_queued": 0,
            "alternative_tasks_queued": 0,
            "simulations_run": 0,
            "total_missed_profit": 0.0,
            "worst_miss": 0.0,
            "best_alternative_improvement": 0.0,
        }

        self._created_at = time.time()

        logger.info("WhatIfSimulator initialized (queue_maxlen=100, results_maxlen=1000)")

    # Event handlers

    def on_opportunity_skipped(self, opportunity: dict, decision: dict) -> None:
        """
        Called when the brain decides NOT to trade an opportunity.
        Queues a REGRET simulation to evaluate the decision.

        opportunity: spread_bps, pair, chain, dex_a, dex_b, amount_usd, ...
        decision: skip_reason, confidence, model_scores
        """
        task = SimulationTask(
            type=TASK_REGRET,
            data={
                "opportunity": opportunity,
                "decision": decision,
                "skip_reason": decision.get("skip_reason", "unknown"),
            },
            reason=decision.get("skip_reason", "unknown"),
        )

        with self._lock:
            self.simulation_queue.append(task)
            self.stats["regret_tasks_queued"] += 1

        logger.debug("Queued REGRET simulation: pair=%s reason=%s",
                      opportunity.get("pair", "?"), task.reason)

    def on_trade_completed(self, trade_result: dict) -> None:
        """
        Called after a trade completes (success or fail).
        Queues an ALTERNATIVE simulation to check if different parameters
        would have been better.

        trade_result: actual_profit_usd, size_usd, gas_gwei, latency_ms,
                      pair, chain, success, slippage_pct
        """
        task = SimulationTask(
            type=TASK_ALTERNATIVE,
            data={"trade_result": trade_result},
            reason="explore_alternatives",
        )

        with self._lock:
            self.simulation_queue.append(task)
            self.stats["alternative_tasks_queued"] += 1

        logger.debug("Queued ALTERNATIVE simulation: pair=%s profit=%.2f",
                      trade_result.get("pair", "?"),
                      trade_result.get("actual_profit_usd", 0.0))

    # Processing

    def process_queue(self) -> List[SimulationResult]:
        """
        Process up to MAX_PROCESS_PER_CYCLE items from the simulation queue.
        Returns list of SimulationResult with learning signals.
        """
        tasks_to_process: List[SimulationTask] = []

        with self._lock:
            for _ in range(min(MAX_PROCESS_PER_CYCLE, len(self.simulation_queue))):
                tasks_to_process.append(self.simulation_queue.popleft())

        results: List[SimulationResult] = []
        for task in tasks_to_process:
            if task.type == TASK_REGRET:
                result = self._simulate_regret(task)
                results.append(result)
            elif task.type == TASK_ALTERNATIVE:
                alt_results = self._simulate_alternatives(task)
                results.extend(alt_results)

        # Store results
        with self._lock:
            for r in results:
                self.results_buffer.append(r)
                self.stats["simulations_run"] += 1

        return results

    def _simulate_regret(self, task: SimulationTask) -> SimulationResult:
        """
        Simulate: what if we had taken this skipped opportunity?
        Uses spread_bps and amount to estimate potential profit.
        """
        opp = task.data.get("opportunity", {})
        spread_bps = opp.get("spread_bps", 0.0)
        amount_usd = opp.get("amount_usd", 0.0)
        estimated_gas_usd = opp.get("estimated_gas_usd", 2.0)
        estimated_slippage_pct = opp.get("estimated_slippage_pct", 0.5)

        # Gross profit from spread
        gross_profit = amount_usd * (spread_bps / 10000.0)

        # Deduct estimated costs
        slippage_cost = amount_usd * (estimated_slippage_pct / 100.0)
        simulated_profit = gross_profit - estimated_gas_usd - slippage_cost

        # Check if someone else took it (heuristic: if spread was > 30bps,
        # likely a real opportunity that a competitor captured)
        was_real = spread_bps > 30

        # Learning value: higher if we missed real profit
        learning_value = 0.0
        learning_signal = ""
        if simulated_profit > 0 and was_real:
            learning_value = min(simulated_profit / 50.0, 1.0)
            learning_signal = (
                f"Missed ${simulated_profit:.2f} profit on {opp.get('pair', '?')} "
                f"(spread={spread_bps:.0f}bps, reason={task.reason})"
            )
        elif simulated_profit <= 0:
            learning_value = 0.1
            learning_signal = (
                f"Correctly skipped {opp.get('pair', '?')} "
                f"(would have lost ${abs(simulated_profit):.2f})"
            )
        else:
            learning_value = 0.3
            learning_signal = (
                f"Uncertain skip on {opp.get('pair', '?')} "
                f"(simulated=${simulated_profit:.2f} but spread may be phantom)"
            )

        # Update stats
        with self._lock:
            if simulated_profit > 0:
                self.stats["total_missed_profit"] += simulated_profit
                self.stats["regret_total"] += simulated_profit
                if simulated_profit > self.stats["worst_miss"]:
                    self.stats["worst_miss"] = simulated_profit

        return SimulationResult(
            type=TASK_REGRET,
            actual_profit=0.0,
            simulated_profit=simulated_profit,
            improvement=simulated_profit,
            learning_signal=learning_signal,
            learning_value=learning_value,
        )

    def _simulate_alternatives(self, task: SimulationTask) -> List[SimulationResult]:
        """
        Simulate: what if we had used different trade sizes?
        Tests SIZE_VARIANTS (0.5x, 0.75x, 1.5x, 2.0x) of the actual size.
        """
        trade = task.data.get("trade_result", {})
        actual_profit = trade.get("actual_profit_usd", 0.0)
        actual_size = trade.get("size_usd", 100.0)
        actual_gas = trade.get("gas_usd", 2.0)
        actual_slippage_pct = trade.get("slippage_pct", 0.5)
        spread_bps = trade.get("spread_bps", 0.0)

        results: List[SimulationResult] = []

        for multiplier in SIZE_VARIANTS:
            sim_size = actual_size * multiplier
            # Slippage scales non-linearly with size (quadratic approximation)
            sim_slippage_pct = actual_slippage_pct * (multiplier ** 1.5)
            sim_gross = sim_size * (spread_bps / 10000.0)
            sim_slippage_cost = sim_size * (sim_slippage_pct / 100.0)
            # Gas stays roughly the same
            sim_profit = sim_gross - actual_gas - sim_slippage_cost

            improvement = sim_profit - actual_profit

            # Learning signal
            if improvement > 0:
                learning_signal = (
                    f"Size {multiplier}x would have earned ${sim_profit:.2f} "
                    f"(+${improvement:.2f} vs actual)"
                )
                learning_value = min(abs(improvement) / 20.0, 1.0)
            else:
                learning_signal = (
                    f"Size {multiplier}x would have earned ${sim_profit:.2f} "
                    f"(${improvement:.2f} vs actual)"
                )
                learning_value = min(abs(improvement) / 50.0, 0.5)

            results.append(SimulationResult(
                type=TASK_ALTERNATIVE,
                actual_profit=actual_profit,
                simulated_profit=sim_profit,
                improvement=improvement,
                learning_signal=learning_signal,
                learning_value=learning_value,
                variant=f"size_{multiplier}x",
            ))

        # Track best improvement
        with self._lock:
            self.stats["alternatives_tested"] += len(results)
            best = max(results, key=lambda r: r.improvement)
            if best.improvement > self.stats["best_alternative_improvement"]:
                self.stats["best_alternative_improvement"] = best.improvement

        return results

    # Summary

    def get_regret_summary(self) -> dict:
        """Summarize regret analysis from all REGRET simulations."""
        with self._lock:
            regret_results = [r for r in self.results_buffer if r.type == TASK_REGRET]

        if not regret_results:
            return {
                "total_missed_profit": 0.0,
                "avg_missed_per_skip": 0.0,
                "worst_miss": 0.0,
                "count": 0,
                "profitable_misses": 0,
            }

        profitable = [r for r in regret_results if r.simulated_profit > 0]
        total_missed = sum(r.simulated_profit for r in profitable)
        worst = max((r.simulated_profit for r in regret_results), default=0.0)

        return {
            "total_missed_profit": total_missed,
            "avg_missed_per_skip": total_missed / max(len(profitable), 1),
            "worst_miss": worst,
            "count": len(regret_results),
            "profitable_misses": len(profitable),
        }

    def get_stats(self) -> dict:
        """Return full simulator statistics."""
        with self._lock:
            return {
                **self.stats,
                "queue_size": len(self.simulation_queue),
                "results_count": len(self.results_buffer),
                "uptime_sec": time.time() - self._created_at,
            }
