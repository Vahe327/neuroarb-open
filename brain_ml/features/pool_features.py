"""
NEUROARB Brain ML V2 -- Pool-Level Feature Aggregator

Maintains per-pool rolling statistics (1-hour sliding window) and
produces a 25-dimensional feature vector for the PoolHealth model.

Thread-safe: every mutation goes through a single Lock.
"""

import logging
import math
import threading
import time
from collections import deque
from dataclasses import dataclass, field
from typing import Deque, Dict, List

import numpy as np

from brain_ml.collectors.swap_normalizer import NormalizedSwap

logger = logging.getLogger("brain_ml")

#  CONSTANTS

POOL_FEATURE_DIM: int = 25
_ONE_HOUR_SEC: float = 3600.0
_MAX_EVENTS_PER_POOL: int = 2000  # hard cap to bound memory


#  PER-POOL ACCUMULATOR

@dataclass
class _PoolAccumulator:
    """Rolling stats for a single pool.  Not exposed publicly."""

    # Raw event log (bounded deque).
    timestamps: Deque[float] = field(
        default_factory=lambda: deque(maxlen=_MAX_EVENTS_PER_POOL)
    )
    volumes_usd: Deque[float] = field(
        default_factory=lambda: deque(maxlen=_MAX_EVENTS_PER_POOL)
    )
    slippages_bps: Deque[float] = field(
        default_factory=lambda: deque(maxlen=_MAX_EVENTS_PER_POOL)
    )
    tx_hashes: Deque[str] = field(
        default_factory=lambda: deque(maxlen=_MAX_EVENTS_PER_POOL)
    )
    successes: Deque[bool] = field(
        default_factory=lambda: deque(maxlen=_MAX_EVENTS_PER_POOL)
    )
    is_bots: Deque[bool] = field(
        default_factory=lambda: deque(maxlen=_MAX_EVENTS_PER_POOL)
    )
    # Direction: True = buy (token_in is base), False = sell.
    is_buys: Deque[bool] = field(
        default_factory=lambda: deque(maxlen=_MAX_EVENTS_PER_POOL)
    )

    # Latest known reserves snapshot.
    last_reserves_usd: float = 0.0
    prev_reserves_usd: float = 0.0
    last_swap_time: float = 0.0


#  PUBLIC CLASS

class PoolFeatureAggregator:
    """
    Tracks per-pool swap statistics over a 1-hour sliding window and
    produces a fixed-size feature vector (25 floats) for the PoolHealth
    model.
    """

    def __init__(self) -> None:
        self._lock: threading.Lock = threading.Lock()
        self._pools: Dict[str, _PoolAccumulator] = {}

    #  INGEST

    def update(self, swap: NormalizedSwap) -> None:
        """
        Update rolling stats for the pool referenced by *swap*.

        Call this for every incoming swap event (own or observed).
        """
        pool = swap.pool_address
        if not pool:
            return

        with self._lock:
            acc = self._pools.get(pool)
            if acc is None:
                acc = _PoolAccumulator()
                self._pools[pool] = acc

            acc.timestamps.append(swap.timestamp)
            acc.volumes_usd.append(swap.amount_in_usd)
            acc.slippages_bps.append(abs(swap.slippage_bps))
            acc.tx_hashes.append(swap.tx_hash)
            acc.successes.append(swap.success)
            acc.is_bots.append(swap.is_bot)

            # Simple buy/sell heuristic: compare token addresses
            # lexicographically -- lower address is the "base" token.
            is_buy = swap.token_in.lower() < swap.token_out.lower()
            acc.is_buys.append(is_buy)

            acc.prev_reserves_usd = acc.last_reserves_usd
            acc.last_reserves_usd = swap.pool_reserves_usd
            acc.last_swap_time = swap.timestamp

    #  FEATURE EXTRACTION

    def get_pool_features(self, pool_address: str) -> np.ndarray:
        """
        Build a 25-d feature vector for the given pool.

        Feature layout:
            0  : swap_count_1h          (log-scaled, cap 1000)
            1  : volume_1h              (log-scaled, cap $10M)
            2  : unique_traders_1h      (log-scaled, cap 500)
            3  : avg_slippage_1h        (norm, cap 500 bps)
            4  : max_slippage_1h        (norm, cap 500 bps)
            5  : std_slippage_1h        (norm, cap 200 bps)
            6  : buy_sell_ratio         (0=all sell, 0.5=even, 1=all buy)
            7  : failed_tx_ratio        (0-1)
            8  : bot_ratio              (0-1)
            9  : liquidity_usd          (log-scaled)
            10 : liquidity_change_pct   (signed, clamped [-1,1])
            11 : time_since_last_swap   (norm, cap 3600s)
            12 : avg_volume_per_swap    (log-scaled)
            13 : median_slippage_1h     (norm, cap 500 bps)
            14 : swap_frequency_per_min (norm, cap 100)
            15 : large_swap_ratio       (swaps >1% reserves)
            16 : volume_concentration   (Herfindahl, 0-1)
            17 : success_rate           (0-1)
            18 : avg_volume_usd         (log-scaled)
            19 : min_slippage_1h        (norm, cap 500 bps)
            20 : reserves_log           (raw log10)
            21 : volume_to_reserves     (ratio, clamped 0-1)
            22-24 : padding             (reserved)

        Returns np.ndarray of shape (25,), dtype float32.
        """
        features = np.zeros(POOL_FEATURE_DIM, dtype=np.float32)

        with self._lock:
            acc = self._pools.get(pool_address)
            if acc is None:
                return features  # all zeros -- unknown pool

            now = time.time()
            cutoff = now - _ONE_HOUR_SEC

            # Filter to 1-hour window.
            idxs = [
                i for i, ts in enumerate(acc.timestamps)
                if ts >= cutoff
            ]

            if not idxs:
                # Pool exists but no recent activity.
                features[9] = _log_norm(acc.last_reserves_usd, 8.0)
                features[11] = _clamp(
                    (now - acc.last_swap_time) / _ONE_HOUR_SEC
                ) if acc.last_swap_time > 0 else 1.0
                return features

            count = len(idxs)
            volumes = [acc.volumes_usd[i] for i in idxs]
            slips = [acc.slippages_bps[i] for i in idxs]
            txs = {acc.tx_hashes[i] for i in idxs if acc.tx_hashes[i]}
            successes = [acc.successes[i] for i in idxs]
            bots = [acc.is_bots[i] for i in idxs]
            buys = [acc.is_buys[i] for i in idxs]

            total_vol = sum(volumes)
            n_buys = sum(1 for b in buys if b)
            n_fails = sum(1 for s in successes if not s)
            n_bots = sum(1 for b in bots if b)
            reserves = max(acc.last_reserves_usd, 1.0)

        # Compute all features outside the lock to minimise hold time.

        # 0 - swap count (log, cap 1000)
        features[0] = _log_norm(float(count), 3.0)  # log10(1001)~3

        # 1 - volume (log, cap ~$10M)
        features[1] = _log_norm(total_vol, 7.0)

        # 2 - unique traders (log, cap 500)
        features[2] = _log_norm(float(len(txs)), 2.7)  # log10(501)~2.7

        # 3 - avg slippage (norm, cap 500 bps)
        avg_slip = sum(slips) / count
        features[3] = _clamp(avg_slip / 500.0)

        # 4 - max slippage
        features[4] = _clamp(max(slips) / 500.0)

        # 5 - std slippage (norm, cap 200 bps)
        if count > 1:
            mean_s = avg_slip
            var_s = sum((s - mean_s) ** 2 for s in slips) / count
            features[5] = _clamp(math.sqrt(var_s) / 200.0)

        # 6 - buy/sell ratio (0.5 = balanced)
        features[6] = n_buys / count

        # 7 - failed tx ratio
        features[7] = n_fails / count

        # 8 - bot ratio
        features[8] = n_bots / count

        # 9 - liquidity (log)
        features[9] = _log_norm(reserves, 8.0)

        # 10 - liquidity change pct (clamped [-1, 1] -> mapped to [0, 1])
        prev = acc.prev_reserves_usd if acc.prev_reserves_usd > 0 else reserves
        liq_change = (reserves - prev) / max(prev, 1.0)
        features[10] = _clamp((liq_change + 1.0) / 2.0)  # map [-1,1]->[0,1]

        # 11 - time since last swap (norm, cap 1 hour)
        features[11] = _clamp(
            (time.time() - acc.last_swap_time) / _ONE_HOUR_SEC
        ) if acc.last_swap_time > 0.0 else 1.0

        # 12 - avg volume per swap (log)
        features[12] = _log_norm(total_vol / count, 6.0)

        # 13 - median slippage (norm, cap 500 bps)
        sorted_slips = sorted(slips)
        median_slip = sorted_slips[count // 2]
        features[13] = _clamp(median_slip / 500.0)

        # 14 - swap frequency (swaps per minute, cap 100)
        time_span = max(
            acc.timestamps[-1] - acc.timestamps[idxs[0]],
            1.0,
        )
        freq_per_min = count / (time_span / 60.0)
        features[14] = _clamp(freq_per_min / 100.0)

        # 15 - large swap ratio (swaps > 1% of reserves)
        threshold = reserves * 0.01
        n_large = sum(1 for v in volumes if v > threshold)
        features[15] = n_large / count

        # 16 - volume concentration (Herfindahl-like index)
        if total_vol > 0:
            shares = [(v / total_vol) ** 2 for v in volumes]
            hhi = sum(shares)
            features[16] = _clamp(hhi)

        # 17 - success rate
        n_ok = sum(1 for s in successes if s)
        features[17] = n_ok / count

        # 18 - avg volume usd (log)
        features[18] = _log_norm(total_vol / count, 6.0)

        # 19 - min slippage (norm, cap 500 bps)
        features[19] = _clamp(min(slips) / 500.0)

        # 20 - reserves raw log10
        features[20] = _log_norm(reserves, 10.0)  # wider range

        # 21 - volume to reserves ratio (clamped 0-1)
        features[21] = _clamp(total_vol / reserves)

        # 22-24 - padding (reserved)

        return features

    #  HOUSEKEEPING

    @property
    def pool_count(self) -> int:
        """Number of tracked pools."""
        return len(self._pools)

    def evict_stale_pools(self, max_age_sec: float = 7200.0) -> int:
        """
        Remove pools whose last swap is older than *max_age_sec*.

        Returns the number of pools removed.
        """
        now = time.time()
        cutoff = now - max_age_sec
        removed = 0

        with self._lock:
            dead: List[str] = [
                addr for addr, acc in self._pools.items()
                if acc.last_swap_time < cutoff
            ]
            for addr in dead:
                del self._pools[addr]
                removed += 1

        if removed > 0:
            logger.debug(
                "pool_features: evicted %d stale pools (age > %ds)",
                removed, int(max_age_sec),
            )
        return removed


#  MODULE-LEVEL HELPERS

def _log_norm(value: float, max_log: float) -> float:
    """log10(1+x) / max_log, clamped to [0, 1]."""
    if value <= 0.0:
        return 0.0
    return min(math.log10(1.0 + value) / max_log, 1.0)


def _clamp(v: float, lo: float = 0.0, hi: float = 1.0) -> float:
    """Clamp *v* into [lo, hi]."""
    if v < lo:
        return lo
    if v > hi:
        return hi
    return v
