"""
NEUROARB Brain ML — Hypothesis Engine
Generate, test, and track hypotheses derived from market observations.

Hypothesis lifecycle: BORN → TESTING → CONFIRMED / REJECTED.
Supports temporal, causal, relational, structural, competitive, and fee
hypothesis types. Bounded buffers prevent unbounded growth.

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

HYPOTHESIS_TYPES = ("TEMPORAL", "CAUSAL", "RELATIONAL", "STRUCTURAL", "COMPETITIVE", "FEE")
STATUS_BORN = "BORN"
STATUS_TESTING = "TESTING"
STATUS_CONFIRMED = "CONFIRMED"
STATUS_REJECTED = "REJECTED"

DEFAULT_MIN_SAMPLES = 30
DEFAULT_CONFIRM_THRESHOLD = 0.65
DEFAULT_REJECT_THRESHOLD = 0.35


# Dataclasses

@dataclass
class Hypothesis:
    """A testable hypothesis about market behavior."""
    type: str                                  # one of HYPOTHESIS_TYPES
    claim: str                                 # unique hash key
    description: str                           # human-readable
    status: str = STATUS_BORN                  # BORN, TESTING, CONFIRMED, REJECTED
    confidence: float = 0.5                    # 0-1
    samples_seen: int = 0
    min_samples: int = DEFAULT_MIN_SAMPLES
    created_at: float = field(default_factory=time.time)
    test_results: List[bool] = field(default_factory=list)

    def success_rate(self) -> float:
        if not self.test_results:
            return 0.0
        return sum(self.test_results) / len(self.test_results)


@dataclass
class TestResult:
    """Result of testing a hypothesis against observations."""
    hypothesis_claim: str
    old_status: str
    new_status: str
    success_rate: float
    samples_tested: int
    confidence: float


# HypothesisEngine

class HypothesisEngine:
    """
    Generate hypotheses from market observations, test them against data,
    and maintain confirmed/rejected lists with bounded memory.
    """

    def __init__(
        self,
        max_active: int = 50,
        max_confirmed: int = 100,
        confirm_threshold: float = DEFAULT_CONFIRM_THRESHOLD,
        reject_threshold: float = DEFAULT_REJECT_THRESHOLD,
    ):
        self._lock = threading.Lock()

        self.max_active = max_active
        self.max_confirmed = max_confirmed
        self.confirm_threshold = confirm_threshold
        self.reject_threshold = reject_threshold

        self.active_hypotheses: List[Hypothesis] = []
        self.confirmed: List[Hypothesis] = []
        self.rejected_hashes: set = set()

        self._generated_count = 0
        self._confirmed_count = 0
        self._rejected_count = 0
        self._created_at = time.time()

        logger.info("HypothesisEngine initialized (max_active=%d, confirm=%.2f, reject=%.2f)",
                     max_active, confirm_threshold, reject_threshold)

    # Generation

    def generate_from_observation(self, observation: dict) -> Optional[Hypothesis]:
        """
        Generate a hypothesis from a market observation.

        observation fields:
            type: str (spread_detected, large_swap, pool_anomaly)
            chain: str
            pair: str
            dex: str
            spread_bps: float
            amount_usd: float
            timestamp: float
            hour: int (0-23)
        """
        obs_type = observation.get("type", "")
        chain = observation.get("chain", "unknown")
        pair = observation.get("pair", "unknown")
        dex = observation.get("dex", "unknown")
        spread_bps = observation.get("spread_bps", 0.0)
        amount_usd = observation.get("amount_usd", 0.0)
        hour = observation.get("hour", 0)

        hypothesis = None

        if obs_type == "spread_detected" and spread_bps > 20:
            # TEMPORAL: "At hour X, spread on pair Y > Z bps"
            claim_raw = f"TEMPORAL:hour={hour}:pair={pair}:spread>{int(spread_bps)}"
            claim = self._hash_claim(claim_raw)
            hypothesis = Hypothesis(
                type="TEMPORAL",
                claim=claim,
                description=f"At hour {hour}, spread on {pair} exceeds {int(spread_bps)} bps",
            )

        elif obs_type == "large_swap" and amount_usd > 5000:
            # CAUSAL: "After large swap >$5K in pool, spread widens"
            claim_raw = f"CAUSAL:large_swap:dex={dex}:pair={pair}:amt>{int(amount_usd)}"
            claim = self._hash_claim(claim_raw)
            hypothesis = Hypothesis(
                type="CAUSAL",
                claim=claim,
                description=f"After large swap >${int(amount_usd)} on {dex}/{pair}, spread widens",
            )

        elif obs_type == "pool_anomaly":
            # STRUCTURAL: "Pool on DEX X shows anomalous behavior"
            claim_raw = f"STRUCTURAL:anomaly:dex={dex}:chain={chain}:pair={pair}"
            claim = self._hash_claim(claim_raw)
            hypothesis = Hypothesis(
                type="STRUCTURAL",
                claim=claim,
                description=f"Pool {pair} on {dex}/{chain} shows structural anomaly",
            )

        elif obs_type == "spread_detected" and spread_bps > 10:
            # RELATIONAL: pair has recurring spread across DEXes
            claim_raw = f"RELATIONAL:recurring_spread:pair={pair}:chain={chain}"
            claim = self._hash_claim(claim_raw)
            hypothesis = Hypothesis(
                type="RELATIONAL",
                claim=claim,
                description=f"Pair {pair} on {chain} has recurring arbitrage spread",
            )

        if hypothesis is None:
            return None

        with self._lock:
            # Skip if already rejected
            if hypothesis.claim in self.rejected_hashes:
                return None

            # Skip if already active
            for h in self.active_hypotheses:
                if h.claim == hypothesis.claim:
                    return None

            # Skip if already confirmed
            for h in self.confirmed:
                if h.claim == hypothesis.claim:
                    return None

            # Evict oldest if at max_active
            if len(self.active_hypotheses) >= self.max_active:
                # Remove the oldest hypothesis
                oldest = min(self.active_hypotheses, key=lambda h: h.created_at)
                self.active_hypotheses.remove(oldest)
                logger.debug("Evicted oldest hypothesis: %s", oldest.description)

            self.active_hypotheses.append(hypothesis)
            self._generated_count += 1

        logger.debug("Generated hypothesis [%s]: %s", hypothesis.type, hypothesis.description)
        return hypothesis

    # Testing

    def test_hypothesis(self, hypothesis: Hypothesis, observations: List[dict]) -> TestResult:
        """
        Test a hypothesis against a list of observations.
        Updates hypothesis status based on success rate vs thresholds.
        """
        old_status = hypothesis.status
        matches = 0
        total_relevant = 0

        for obs in observations:
            is_relevant, is_supporting = self._check_observation(hypothesis, obs)
            if is_relevant:
                total_relevant += 1
                if is_supporting:
                    matches += 1

        # Record results
        with self._lock:
            for _ in range(total_relevant):
                hypothesis.test_results.append(True)
                hypothesis.samples_seen += 1
            remaining = len(observations) - total_relevant
            # Non-relevant observations are not counted as failures,
            # but we limit test_results length
            if len(hypothesis.test_results) > 200:
                hypothesis.test_results = hypothesis.test_results[-200:]

            success_rate = hypothesis.success_rate()
            hypothesis.confidence = success_rate

            # Status transition
            if hypothesis.status == STATUS_BORN:
                hypothesis.status = STATUS_TESTING

            if hypothesis.samples_seen >= hypothesis.min_samples:
                if success_rate >= self.confirm_threshold:
                    hypothesis.status = STATUS_CONFIRMED
                    self._promote_to_confirmed(hypothesis)
                elif success_rate <= self.reject_threshold:
                    hypothesis.status = STATUS_REJECTED
                    self._promote_to_rejected(hypothesis)

        return TestResult(
            hypothesis_claim=hypothesis.claim,
            old_status=old_status,
            new_status=hypothesis.status,
            success_rate=success_rate,
            samples_tested=total_relevant,
            confidence=hypothesis.confidence,
        )

    def _check_observation(self, hypothesis: Hypothesis, obs: dict) -> tuple:
        """
        Check if observation is relevant and supporting.
        Returns (is_relevant: bool, is_supporting: bool).
        """
        h_type = hypothesis.type

        if h_type == "TEMPORAL":
            # Check if observation matches hour and pair pattern
            if "hour" in obs and "pair" in obs and "spread_bps" in obs:
                desc = hypothesis.description.lower()
                obs_pair = obs.get("pair", "").lower()
                if obs_pair and obs_pair in desc:
                    is_relevant = True
                    is_supporting = obs.get("spread_bps", 0) > 10
                    return is_relevant, is_supporting
            return False, False

        elif h_type == "CAUSAL":
            # Check if large swap was followed by spread widening
            if obs.get("type") == "spread_detected" and obs.get("amount_usd", 0) > 1000:
                return True, obs.get("spread_bps", 0) > 15
            return False, False

        elif h_type == "STRUCTURAL":
            if obs.get("type") == "pool_anomaly":
                desc = hypothesis.description.lower()
                obs_dex = obs.get("dex", "").lower()
                if obs_dex and obs_dex in desc:
                    return True, True
            return False, False

        elif h_type == "RELATIONAL":
            if "pair" in obs and "spread_bps" in obs:
                desc = hypothesis.description.lower()
                obs_pair = obs.get("pair", "").lower()
                if obs_pair and obs_pair in desc:
                    return True, obs.get("spread_bps", 0) > 5
            return False, False

        return False, False

    def _promote_to_confirmed(self, hypothesis: Hypothesis) -> None:
        """Move hypothesis from active to confirmed (must hold lock)."""
        if hypothesis in self.active_hypotheses:
            self.active_hypotheses.remove(hypothesis)
        # Evict oldest confirmed if over limit
        if len(self.confirmed) >= self.max_confirmed:
            self.confirmed.pop(0)
        self.confirmed.append(hypothesis)
        self._confirmed_count += 1
        logger.info("Hypothesis CONFIRMED (rate=%.2f): %s",
                     hypothesis.success_rate(), hypothesis.description)

    def _promote_to_rejected(self, hypothesis: Hypothesis) -> None:
        """Move hypothesis from active to rejected (must hold lock)."""
        if hypothesis in self.active_hypotheses:
            self.active_hypotheses.remove(hypothesis)
        self.rejected_hashes.add(hypothesis.claim)
        # Limit rejected set size
        if len(self.rejected_hashes) > 10_000:
            # Remove arbitrary entries to stay bounded
            excess = len(self.rejected_hashes) - 8_000
            for _ in range(excess):
                self.rejected_hashes.pop()
        self._rejected_count += 1
        logger.info("Hypothesis REJECTED (rate=%.2f): %s",
                     hypothesis.success_rate(), hypothesis.description)

    # Accessors

    def get_active(self) -> List[Hypothesis]:
        """Return list of currently active hypotheses."""
        with self._lock:
            return list(self.active_hypotheses)

    def get_confirmed(self) -> List[Hypothesis]:
        """Return list of confirmed hypotheses."""
        with self._lock:
            return list(self.confirmed)

    def get_stats(self) -> dict:
        """Return summary statistics."""
        with self._lock:
            active_by_type = {}
            for h in self.active_hypotheses:
                active_by_type[h.type] = active_by_type.get(h.type, 0) + 1

            confirmed_by_type = {}
            for h in self.confirmed:
                confirmed_by_type[h.type] = confirmed_by_type.get(h.type, 0) + 1

        return {
            "active_count": len(self.active_hypotheses),
            "confirmed_count": len(self.confirmed),
            "rejected_count": len(self.rejected_hashes),
            "generated_total": self._generated_count,
            "confirmed_total": self._confirmed_count,
            "rejected_total": self._rejected_count,
            "active_by_type": active_by_type,
            "confirmed_by_type": confirmed_by_type,
            "uptime_sec": time.time() - self._created_at,
        }

    # Helpers

    @staticmethod
    def _hash_claim(raw: str) -> str:
        """Create a stable hash for a claim string."""
        return hashlib.sha256(raw.encode()).hexdigest()[:16]
