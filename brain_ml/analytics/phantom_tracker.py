"""
NEUROARB Brain ML — Phantom Opportunity Tracker

Tracks arbitrage opportunities over time and classifies them as
phantom (unrealizable) or real based on multiple heuristic signals:

1. Duration: if nobody arbitraged it in 5+ minutes, it's suspicious
2. Detection count: re-detected 10+ times without price change
3. Spread stability: spread doesn't change over time = no real trading
4. Pool activity: cross-references with observed swap feed
5. Liquidity: < $1000 = almost certainly phantom
6. Spread magnitude: > 20% spread that persists = too good to be true

Thread-safe, memory-bounded, with automatic eviction of old entries.
"""

import logging
import threading
import time
from dataclasses import dataclass, field
from typing import Dict, List, Optional, Tuple

logger = logging.getLogger("brain_ml.phantom_tracker")

# Constants
_DEFAULT_MAX_TRACKING = 100_000
_DEFAULT_MAX_PHANTOMS = 10_000
_EVICTION_STALE_SEC = 3600  # evict tracking entries older than 1h
_POOL_ACTIVITY_TTL_SEC = 600  # pool activity records expire after 10 min


@dataclass
class OpportunityTrack:
    """Live tracking state for a single opportunity."""

    key: str
    chain: str
    tokens: List[str]
    dexes: List[str]
    first_seen: float  # epoch seconds
    last_seen: float
    detection_count: int = 1
    spread_history: List[float] = field(default_factory=list)  # spread_pct snapshots
    liquidity_history: List[float] = field(default_factory=list)
    estimated_profit_history: List[float] = field(default_factory=list)
    duration_ms: int = 0
    last_liquidity_usd: float = 0.0
    last_spread_pct: float = 0.0
    last_estimated_profit_usd: float = 0.0

    @property
    def age_sec(self) -> float:
        return self.last_seen - self.first_seen

    @property
    def spread_std(self) -> float:
        """Standard deviation of spread snapshots — low = static = phantom signal."""
        if len(self.spread_history) < 2:
            return 0.0
        mean = sum(self.spread_history) / len(self.spread_history)
        variance = sum((s - mean) ** 2 for s in self.spread_history) / len(self.spread_history)
        return variance ** 0.5

    @property
    def avg_spread(self) -> float:
        if not self.spread_history:
            return 0.0
        return sum(self.spread_history) / len(self.spread_history)


@dataclass
class PhantomInfo:
    """Confirmed phantom opportunity."""

    key: str
    chain: str
    tokens: List[str]
    dexes: List[str]
    avg_spread_pct: float
    detection_count: int
    duration_sec: float
    reason: str
    phantom_probability: float
    first_seen_ms: int
    last_seen_ms: int
    classified_at: float  # epoch seconds


@dataclass
class PoolActivity:
    """Observed real swap activity for a pool."""

    pool_address: str
    chain: str
    swap_count: int = 0
    last_swap_time: float = 0.0
    first_swap_time: float = 0.0


class PhantomTracker:
    """
    Stateful tracker that classifies arbitrage opportunities as phantom or real.

    Fed from two data streams:
    - on_opportunity_detected / on_opportunity_expired: from Go detector
    - on_swap_observed: from scanner swap feed (real on-chain activity)

    Thread-safe via a single lock (hot path is O(1) dict lookup).
    Memory-bounded: max_tracking + max_phantoms with LRU-style eviction.
    """

    def __init__(
        self,
        max_tracking: int = _DEFAULT_MAX_TRACKING,
        max_phantoms: int = _DEFAULT_MAX_PHANTOMS,
        phantom_score_threshold: float = 0.5,
    ):
        self._lock = threading.Lock()

        # key -> OpportunityTrack (live tracking)
        self._tracking: Dict[str, OpportunityTrack] = {}

        # key -> PhantomInfo (confirmed phantoms)
        self._confirmed_phantoms: Dict[str, PhantomInfo] = {}

        # pool_address -> PoolActivity (real swap observations)
        self._pool_activity: Dict[str, PoolActivity] = {}

        # Limits
        self._max_tracking = max_tracking
        self._max_phantoms = max_phantoms

        # Classification threshold: score >= this → phantom
        # Default 0.5 (conservative).
        self._phantom_score_threshold = phantom_score_threshold

        # Per-chain phantom counters (chain -> count)
        self._chain_phantom_counts: Dict[str, int] = {}

        # Stats
        self._total_classified = 0
        self._total_phantoms_found = 0
        self._total_real_found = 0

        logger.info(
            "PhantomTracker initialized: max_tracking=%d, max_phantoms=%d, threshold=%.2f",
            max_tracking, max_phantoms, phantom_score_threshold,
        )

    # OPPORTUNITY TRACKING

    def on_opportunity_detected(
        self,
        key: str,
        chain: str,
        tokens: List[str],
        dexes: List[str],
        spread_pct: float,
        liquidity_usd: float,
        estimated_profit_usd: float,
        duration_ms: int,
        detection_count: int,
    ) -> None:
        """Track or update an opportunity on each detection event."""
        now = time.time()

        with self._lock:
            if key in self._tracking:
                # Update existing tracking
                track = self._tracking[key]
                track.last_seen = now
                track.detection_count = max(track.detection_count + 1, detection_count)
                track.duration_ms = duration_ms
                track.last_spread_pct = spread_pct
                track.last_liquidity_usd = liquidity_usd
                track.last_estimated_profit_usd = estimated_profit_usd

                # Keep bounded spread/liquidity history (max 50 snapshots)
                if len(track.spread_history) < 50:
                    track.spread_history.append(spread_pct)
                else:
                    # Shift: drop oldest, append newest
                    track.spread_history.pop(0)
                    track.spread_history.append(spread_pct)

                if len(track.liquidity_history) < 50:
                    track.liquidity_history.append(liquidity_usd)
                else:
                    track.liquidity_history.pop(0)
                    track.liquidity_history.append(liquidity_usd)

                if len(track.estimated_profit_history) < 50:
                    track.estimated_profit_history.append(estimated_profit_usd)
                else:
                    track.estimated_profit_history.pop(0)
                    track.estimated_profit_history.append(estimated_profit_usd)
            else:
                # New tracking entry
                self._tracking[key] = OpportunityTrack(
                    key=key,
                    chain=chain,
                    tokens=list(tokens) if tokens else [],
                    dexes=list(dexes) if dexes else [],
                    first_seen=now,
                    last_seen=now,
                    detection_count=max(1, detection_count),
                    spread_history=[spread_pct],
                    liquidity_history=[liquidity_usd],
                    estimated_profit_history=[estimated_profit_usd],
                    duration_ms=duration_ms,
                    last_liquidity_usd=liquidity_usd,
                    last_spread_pct=spread_pct,
                    last_estimated_profit_usd=estimated_profit_usd,
                )

            # Evict old entries if over limit
            if len(self._tracking) > self._max_tracking:
                self._evict_stale_tracking_locked()

    def on_opportunity_expired(
        self,
        key: str,
        chain: str,
        tokens: List[str],
        dexes: List[str],
        spread_pct: float,
        liquidity_usd: float,
        estimated_profit_usd: float,
        duration_ms: int,
        detection_count: int,
    ) -> Tuple[bool, float, str]:
        """
        Classify an expired opportunity as phantom or real.

        Returns (is_phantom, probability, reason).
        """
        now = time.time()

        with self._lock:
            # Get tracking data (may not exist if tracker started after opportunity)
            track = self._tracking.pop(key, None)

            # Build effective values — prefer tracked data over passed args
            if track is not None:
                eff_detection_count = max(track.detection_count, detection_count)
                eff_duration_ms = max(
                    duration_ms,
                    int((track.last_seen - track.first_seen) * 1000),
                )
                eff_spread_std = track.spread_std
                eff_avg_spread = track.avg_spread if track.avg_spread > 0 else spread_pct
                eff_liquidity = track.last_liquidity_usd if track.last_liquidity_usd > 0 else liquidity_usd
                first_seen_ms = int(track.first_seen * 1000)
                last_seen_ms = int(track.last_seen * 1000)
            else:
                eff_detection_count = max(1, detection_count)
                eff_duration_ms = duration_ms
                eff_spread_std = 0.0
                eff_avg_spread = spread_pct
                eff_liquidity = liquidity_usd
                first_seen_ms = int((now - duration_ms / 1000.0) * 1000)
                last_seen_ms = int(now * 1000)

            # Classify
            is_phantom, prob, reason = self._classify_locked(
                key=key,
                chain=chain,
                tokens=tokens,
                dexes=dexes,
                spread_pct=eff_avg_spread,
                liquidity_usd=eff_liquidity,
                duration_ms=eff_duration_ms,
                detection_count=eff_detection_count,
                spread_std=eff_spread_std,
            )

            self._total_classified += 1

            if is_phantom:
                self._total_phantoms_found += 1
                # Record confirmed phantom
                info = PhantomInfo(
                    key=key,
                    chain=chain,
                    tokens=list(tokens) if tokens else [],
                    dexes=list(dexes) if dexes else [],
                    avg_spread_pct=eff_avg_spread,
                    detection_count=eff_detection_count,
                    duration_sec=eff_duration_ms / 1000.0,
                    reason=reason,
                    phantom_probability=prob,
                    first_seen_ms=first_seen_ms,
                    last_seen_ms=last_seen_ms,
                    classified_at=now,
                )
                self._confirmed_phantoms[key] = info

                # Update per-chain counter
                self._chain_phantom_counts[chain] = (
                    self._chain_phantom_counts.get(chain, 0) + 1
                )

                # Evict old phantoms if over limit
                if len(self._confirmed_phantoms) > self._max_phantoms:
                    self._evict_old_phantoms_locked()

                logger.debug(
                    "Phantom classified: key=%s chain=%s prob=%.2f reason=%s",
                    key, chain, prob, reason,
                )
            else:
                self._total_real_found += 1

        return is_phantom, prob, reason

    # POOL ACTIVITY FROM SWAP FEED

    def on_swap_observed(self, chain: str, pool_address: str, timestamp: float) -> None:
        """
        Record real swap activity from the scanner feed.

        Used to cross-reference: if a pool has real swaps,
        opportunities on that pool are more likely real.
        """
        if not pool_address:
            return

        with self._lock:
            if pool_address in self._pool_activity:
                pa = self._pool_activity[pool_address]
                pa.swap_count += 1
                pa.last_swap_time = max(pa.last_swap_time, timestamp)
            else:
                self._pool_activity[pool_address] = PoolActivity(
                    pool_address=pool_address,
                    chain=chain,
                    swap_count=1,
                    last_swap_time=timestamp,
                    first_swap_time=timestamp,
                )

            # Bounded: evict old pool activity entries
            if len(self._pool_activity) > self._max_tracking:
                self._evict_old_pool_activity_locked()

    # CLASSIFICATION ENGINE

    def _classify_locked(
        self,
        key: str,
        chain: str,
        tokens: List[str],
        dexes: List[str],
        spread_pct: float,
        liquidity_usd: float,
        duration_ms: int,
        detection_count: int,
        spread_std: float,
    ) -> Tuple[bool, float, str]:
        """
        Multi-signal phantom classification.

        Scores 0.0 (definitely real) to 1.0 (definitely phantom).
        Threshold: >= self._phantom_score_threshold (default 0.5) is phantom.

        Must be called with self._lock held.
        """
        phantom_score = 0.0
        reasons: List[str] = []

        # Signal 1: Duration
        # If nobody arbitraged it in 5+ minutes, it's suspicious
        if duration_ms > 600_000:  # > 10 min
            phantom_score += 0.5
            reasons.append(f"long-lived ({duration_ms / 1000:.0f}s)")
        elif duration_ms > 300_000:  # > 5 min
            phantom_score += 0.3
            reasons.append(f"lived {duration_ms / 1000:.0f}s")

        # Signal 2: Re-detection count
        # Many re-detections without price change = phantom
        if detection_count > 20:
            phantom_score += 0.4
            reasons.append(f"re-detected {detection_count}x")
        elif detection_count > 10:
            phantom_score += 0.3
            reasons.append(f"re-detected {detection_count}x")
        elif detection_count > 5:
            phantom_score += 0.15

        # Signal 3: Spread magnitude
        # Very high spread that persists = too good to be true
        if spread_pct > 50.0:
            phantom_score += 0.3
            reasons.append(f"extreme spread {spread_pct:.1f}%")
        elif spread_pct > 20.0:
            phantom_score += 0.2
            reasons.append(f"high spread {spread_pct:.1f}%")
        elif spread_pct > 10.0:
            phantom_score += 0.1

        # Signal 4: Liquidity
        # Low liquidity = can't execute without massive slippage
        if 0 < liquidity_usd < 1000:
            phantom_score += 0.3
            reasons.append(f"very low liquidity ${liquidity_usd:.0f}")
        elif 0 < liquidity_usd < 5000:
            phantom_score += 0.15
            reasons.append(f"low liquidity ${liquidity_usd:.0f}")

        # Signal 5: Spread stability
        # If spread never changes across re-detections, the pool is dead
        if detection_count >= 3 and spread_std < 0.01:
            phantom_score += 0.2
            reasons.append("spread never changes")

        # Signal 6: Pool activity cross-reference
        # Check if any involved tokens/dex pools have real swap activity
        has_pool_activity = self._check_pool_activity_locked(chain, tokens, dexes)
        if not has_pool_activity and duration_ms > 120_000:
            # No real swaps observed in any related pool for 2+ minutes
            phantom_score += 0.15
            reasons.append("no pool activity observed")
        elif has_pool_activity:
            # Real activity: reduce phantom score
            phantom_score = max(0.0, phantom_score - 0.15)

        # Signal 7: Combo signals
        # High spread + low liquidity = classic phantom
        if spread_pct > 10.0 and 0 < liquidity_usd < 5000:
            phantom_score += 0.1

        # Long-lived + high detection + static spread = strong phantom
        if duration_ms > 300_000 and detection_count > 5 and spread_std < 0.05:
            phantom_score += 0.1

        # Clamp to [0, 1]
        phantom_score = min(1.0, max(0.0, phantom_score))

        # Build reason string
        if phantom_score >= self._phantom_score_threshold:
            reason = "; ".join(reasons) if reasons else "multiple weak signals"
        else:
            reason = "likely real opportunity"

        is_phantom = phantom_score >= self._phantom_score_threshold
        return is_phantom, phantom_score, reason

    def _check_pool_activity_locked(
        self, chain: str, tokens: List[str], dexes: List[str],
    ) -> bool:
        """
        Check if any pool related to this opportunity has recent swap activity.

        Uses token addresses as proxy keys since we don't always have the
        exact pool address for the opportunity.
        Must be called with self._lock held.
        """
        if not self._pool_activity:
            return False

        now = time.time()
        cutoff = now - _POOL_ACTIVITY_TTL_SEC

        # Check by chain: any recent activity on this chain is a weak signal
        for pa in self._pool_activity.values():
            if pa.chain == chain and pa.last_swap_time > cutoff and pa.swap_count >= 2:
                return True

        return False

    # QUERY API

    def classify(self, key: str) -> Tuple[bool, float, str]:
        """
        Classify a currently-tracked opportunity as phantom/real.

        Returns (is_phantom, probability, reason).
        If not tracked, returns (False, 0.0, "not tracked").
        """
        with self._lock:
            track = self._tracking.get(key)
            if track is None:
                # Check if already confirmed phantom
                phantom = self._confirmed_phantoms.get(key)
                if phantom is not None:
                    return True, phantom.phantom_probability, phantom.reason
                return False, 0.0, "not tracked"

            return self._classify_locked(
                key=key,
                chain=track.chain,
                tokens=track.tokens,
                dexes=track.dexes,
                spread_pct=track.avg_spread,
                liquidity_usd=track.last_liquidity_usd,
                duration_ms=track.duration_ms,
                detection_count=track.detection_count,
                spread_std=track.spread_std,
            )

    def get_phantom_list(self, limit: int = 50) -> List[dict]:
        """
        Return confirmed phantom list for the API (gRPC PhantomListResponse).

        Returns most recent phantoms first, up to `limit`.
        """
        with self._lock:
            phantoms = sorted(
                self._confirmed_phantoms.values(),
                key=lambda p: p.classified_at,
                reverse=True,
            )[:limit]

            return [
                {
                    "key": p.key,
                    "chain": p.chain,
                    "tokens": ",".join(p.tokens) if p.tokens else "",
                    "dexes": ",".join(p.dexes) if p.dexes else "",
                    "avg_spread_pct": p.avg_spread_pct,
                    "detection_count": p.detection_count,
                    "duration_sec": p.duration_sec,
                    "reason": p.reason,
                    "first_seen_ms": p.first_seen_ms,
                    "last_seen_ms": p.last_seen_ms,
                    "phantom_probability": p.phantom_probability,
                }
                for p in phantoms
            ]

    def get_chain_phantom_count(self, chain: str) -> int:
        """Return total phantom count for a specific chain."""
        with self._lock:
            return self._chain_phantom_counts.get(chain, 0)

    def get_stats(self) -> dict:
        """Return tracker statistics."""
        with self._lock:
            return {
                "tracking_count": len(self._tracking),
                "confirmed_phantom_count": len(self._confirmed_phantoms),
                "pool_activity_entries": len(self._pool_activity),
                "total_classified": self._total_classified,
                "total_phantoms_found": self._total_phantoms_found,
                "total_real_found": self._total_real_found,
                "chain_phantom_counts": dict(self._chain_phantom_counts),
            }

    # EVICTION / CLEANUP

    def _evict_stale_tracking_locked(self) -> None:
        """Remove tracking entries older than _EVICTION_STALE_SEC. Must hold lock."""
        now = time.time()
        cutoff = now - _EVICTION_STALE_SEC
        stale_keys = [
            k for k, v in self._tracking.items()
            if v.last_seen < cutoff
        ]
        for k in stale_keys:
            del self._tracking[k]

        # If still over limit, remove oldest
        if len(self._tracking) > self._max_tracking:
            sorted_items = sorted(
                self._tracking.items(), key=lambda kv: kv[1].last_seen,
            )
            remove_count = len(self._tracking) - self._max_tracking + 1000
            for k, _ in sorted_items[:remove_count]:
                del self._tracking[k]

        logger.debug(
            "Evicted %d stale tracking entries, remaining=%d",
            len(stale_keys), len(self._tracking),
        )

    def _evict_old_phantoms_locked(self) -> None:
        """Remove oldest phantoms when over limit. Must hold lock."""
        sorted_items = sorted(
            self._confirmed_phantoms.items(),
            key=lambda kv: kv[1].classified_at,
        )
        remove_count = len(self._confirmed_phantoms) - self._max_phantoms + 500
        for k, phantom in sorted_items[:remove_count]:
            # Decrement chain counter
            chain = phantom.chain
            if chain in self._chain_phantom_counts:
                self._chain_phantom_counts[chain] = max(
                    0, self._chain_phantom_counts[chain] - 1,
                )
            del self._confirmed_phantoms[k]

    def _evict_old_pool_activity_locked(self) -> None:
        """Remove stale pool activity entries. Must hold lock."""
        now = time.time()
        cutoff = now - _POOL_ACTIVITY_TTL_SEC
        stale_keys = [
            k for k, v in self._pool_activity.items()
            if v.last_swap_time < cutoff
        ]
        for k in stale_keys:
            del self._pool_activity[k]

        # If still over limit, remove oldest
        if len(self._pool_activity) > self._max_tracking:
            sorted_items = sorted(
                self._pool_activity.items(),
                key=lambda kv: kv[1].last_swap_time,
            )
            remove_count = len(self._pool_activity) - self._max_tracking + 1000
            for k, _ in sorted_items[:remove_count]:
                del self._pool_activity[k]
