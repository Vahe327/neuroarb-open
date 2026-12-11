"""
NEUROARB Brain ML V2 -- Curriculum Schedule

Implements a simple-to-complex training schedule so the models
start by learning from easy, high-signal examples and gradually
include harder, subtler patterns.

Timeline
--------
Day 1-3  : difficulty 0.0-0.3  — only obvious signals (spread >5%, liq >$10K)
Day 4-7  : difficulty 0.3-0.6  — medium signals
Day 8-14 : difficulty 0.6-0.8  — include subtle signals
Day 15+  : difficulty 0.8-1.0  — full difficulty (all data)
"""

import logging
import time

logger = logging.getLogger("brain_ml")

# Difficulty ramp breakpoints (day, difficulty)
_RAMP = [
    (0,  0.00),
    (3,  0.30),
    (7,  0.60),
    (14, 0.80),
    (21, 1.00),
]

_STAGE_NAMES = {
    0.0: "warmup",
    0.3: "basic",
    0.6: "intermediate",
    0.8: "advanced",
    1.0: "full",
}


def _stage_name(difficulty: float) -> str:
    """Human-readable stage for the given difficulty."""
    for threshold in sorted(_STAGE_NAMES.keys(), reverse=True):
        if difficulty >= threshold:
            return _STAGE_NAMES[threshold]
    return "warmup"


class CurriculumSchedule:
    """
    Manages a training difficulty ramp based on wall-clock time
    since first deployment.

    Parameters
    ----------
    start_time : float or None
        Unix timestamp of deployment start.  Defaults to now.
    """

    def __init__(self, start_time: float = None):
        self._start_time = start_time if start_time is not None else time.time()
        self._stage = _stage_name(self.get_difficulty())
        logger.info(
            "CurriculumSchedule initialized: stage=%s, difficulty=%.2f",
            self._stage,
            self.get_difficulty(),
        )

    #  PUBLIC API

    def get_difficulty(self) -> float:
        """
        Current difficulty level in ``[0.0, 1.0]``.

        Linearly interpolated between the breakpoints in ``_RAMP``.
        """
        elapsed_days = (time.time() - self._start_time) / 86400.0
        if elapsed_days <= 0:
            return 0.0

        # Find the two surrounding breakpoints and interpolate
        prev_day, prev_diff = _RAMP[0]
        for day, diff in _RAMP[1:]:
            if elapsed_days <= day:
                span = day - prev_day
                if span <= 0:
                    return diff
                t = (elapsed_days - prev_day) / span
                return prev_diff + t * (diff - prev_diff)
            prev_day, prev_diff = day, diff

        # Past the last breakpoint — clamp at 1.0
        return 1.0

    def should_train_on(self, spread_pct: float, liquidity_usd: float) -> bool:
        """
        Decide whether this data point is within the current
        curriculum window.

        At low difficulty only obvious data passes through; at full
        difficulty everything is accepted.

        Parameters
        ----------
        spread_pct : float
            Absolute spread in percent.
        liquidity_usd : float
            Pool liquidity in USD.
        """
        difficulty = self.get_difficulty()

        # Minimum spread and liquidity thresholds that relax with difficulty
        # difficulty 0.0 → spread_min=5.0%, liq_min=$10K
        # difficulty 1.0 → spread_min=0.5%, liq_min=$1K
        spread_min = 5.0 - 4.5 * difficulty     # 5.0 → 0.5
        liq_min = 10_000.0 - 9_000.0 * difficulty  # 10000 → 1000

        return abs(spread_pct) >= spread_min and liquidity_usd >= liq_min

    def get_sample_weight(self, spread_pct: float) -> float:
        """
        Return a sample weight for training.

        Early on, larger spreads receive much higher weight so the
        model locks onto clear signals first.  At full difficulty
        all weights converge to 1.0.

        Parameters
        ----------
        spread_pct : float
            Absolute spread in percent.
        """
        difficulty = self.get_difficulty()

        if difficulty >= 0.95:
            return 1.0

        # At low difficulty, big spreads get up to 3x weight
        spread_abs = abs(spread_pct)
        bonus_factor = 1.0 - difficulty  # 1.0 at start, 0.0 at end
        if spread_abs >= 5.0:
            bonus = 2.0 * bonus_factor
        elif spread_abs >= 2.0:
            bonus = 1.0 * bonus_factor
        else:
            bonus = 0.0

        return 1.0 + bonus

    #  INTROSPECTION

    def get_stage(self) -> str:
        """Return the human-readable stage name."""
        return _stage_name(self.get_difficulty())

    def get_stats(self) -> dict:
        """Return curriculum state for monitoring."""
        difficulty = self.get_difficulty()
        elapsed_days = (time.time() - self._start_time) / 86400.0
        return {
            "difficulty": difficulty,
            "stage": _stage_name(difficulty),
            "elapsed_days": elapsed_days,
            "start_time": self._start_time,
            "spread_min_pct": 5.0 - 4.5 * difficulty,
            "liquidity_min_usd": 10_000.0 - 9_000.0 * difficulty,
        }
