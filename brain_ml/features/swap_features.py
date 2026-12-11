"""
NEUROARB Brain ML V2 -- Swap-Level Feature Extraction

Converts a single NormalizedSwap into a fixed-size numpy feature vector
(20 floats, dtype=float32) suitable for MLP / tabular models.

All features are normalized to roughly [0, 1] so models converge fast
without a separate StandardScaler step.
"""

import logging
import math
from typing import Dict

import numpy as np

from brain_ml.collectors.swap_normalizer import NormalizedSwap

logger = logging.getLogger("brain_ml")

#  CHAIN / DEX MAPPINGS  (reuse the canonical list from utils/features.py)

CHAIN_MAP: Dict[str, int] = {
    "ethereum": 0, "bsc": 1, "polygon": 2, "arbitrum": 3,
    "optimism": 4, "base": 5, "avalanche": 6, "fantom": 7,
    "gnosis": 8, "celo": 9, "moonbeam": 10, "moonriver": 11,
    "harmony": 12, "cronos": 13, "aurora": 14, "metis": 15,
    "boba": 16, "zksync": 17, "linea": 18, "scroll": 19,
    "mantle": 20, "blast": 21, "manta": 22, "mode": 23,
    "lisk": 24, "kaia": 25, "sei": 26, "sonic": 27,
    "berachain": 28, "unichain": 29, "corn": 30, "ink": 31,
    "soneium": 32, "abstract": 33, "worldchain": 34,
    "apechain": 35, "hyperliquid": 36, "ton": 37, "solana": 38,
}
NUM_CHAINS: int = 39

DEX_MAP: Dict[str, int] = {
    "uniswap_v2": 0, "uniswap_v3": 1, "sushiswap": 2,
    "pancakeswap": 3, "pancakeswap_v3": 4, "quickswap": 5,
    "camelot": 6, "trader_joe": 7, "velodrome": 8,
    "aerodrome": 9, "baseswap": 10, "spookyswap": 11,
    "spiritswap": 12, "curve": 13, "balancer": 14,
    "syncswap": 15, "mute": 16, "dedust": 17,
    "ston_fi": 18, "raydium": 19, "orca": 20,
}
NUM_DEXES: int = 21

#  CONSTANTS

FEATURE_DIM: int = 20          # total feature vector length
_LOG_BASE: float = 10.0
_SLIPPAGE_CAP_BPS: float = 500.0
_GAS_CAP_USD: float = 200.0
_RESERVES_LOG_MAX: float = 8.0  # log10(1e8) = $100M -> 1.0
_VOLUME_LOG_MAX: float = 7.0    # log10(1e7) = $10M  -> 1.0
_SWAP_COUNT_CAP: float = 1000.0


#  HELPERS

def _log_norm(value: float, max_log: float = 8.0) -> float:
    """Log-scale normalize: log10(1+x) / max_log, clamped to [0, 1]."""
    if value <= 0.0:
        return 0.0
    return min(math.log10(1.0 + value) / max_log, 1.0)


def _clamp01(value: float) -> float:
    """Clamp a value into [0, 1]."""
    if value < 0.0:
        return 0.0
    if value > 1.0:
        return 1.0
    return value


#  PUBLIC API

def extract_swap_features(swap: NormalizedSwap) -> np.ndarray:
    """
    Compute a fixed-size feature vector from a single normalized swap.

    Returns
    -------
    np.ndarray of shape (20,) and dtype float32.

    Feature layout (index : name):
        0  : amount_in_usd           (log-scaled)
        1  : slippage_bps            (norm, cap 500 bps)
        2  : gas_cost_usd            (norm, cap $200)
        3  : effective_price          (log-scaled)
        4  : pool_reserves_usd       (log-scaled)
        5  : amount_to_reserves_ratio
        6  : pool_volume_1h          (log-scaled)
        7  : pool_swap_count_1h      (norm, cap 1000)
        8  : hour_sin                (cyclical UTC hour)
        9  : hour_cos
        10 : day_of_week_sin         (cyclical day 0-6)
        11 : day_of_week_cos
        12 : chain_id                (normalized 0-1)
        13 : dex_id                  (normalized 0-1)
        14 : is_bot                  (0.0 or 1.0)
        15 : price_impact_estimated  (amount / reserves, clamped)
        16 : success                 (0.0 or 1.0)
        17 : _pad0                   (reserved)
        18 : _pad1                   (reserved)
        19 : _pad2                   (reserved)
    """
    features = np.zeros(FEATURE_DIM, dtype=np.float32)

    # 0 - amount_in_usd (log scale, max ~$100M)
    features[0] = _log_norm(swap.amount_in_usd, _RESERVES_LOG_MAX)

    # 1 - slippage (normalized, capped at 500 bps)
    features[1] = _clamp01(abs(swap.slippage_bps) / _SLIPPAGE_CAP_BPS)

    # 2 - gas cost (normalized, capped at $200)
    features[2] = _clamp01(swap.gas_cost_usd / _GAS_CAP_USD)

    # 3 - effective price (log scale; symmetrical around 1.0)
    if swap.effective_price > 0.0:
        features[3] = _clamp01(
            math.log10(1.0 + swap.effective_price) / _RESERVES_LOG_MAX
        )

    # 4 - pool reserves (log scale)
    features[4] = _log_norm(swap.pool_reserves_usd, _RESERVES_LOG_MAX)

    # 5 - amount-to-reserves ratio
    reserves = max(swap.pool_reserves_usd, 1.0)
    features[5] = _clamp01(swap.amount_in_usd / reserves)

    # 6 - pool 1h volume (log scale)
    features[6] = _log_norm(swap.pool_volume_1h, _VOLUME_LOG_MAX)

    # 7 - pool 1h swap count (normalized, cap 1000)
    features[7] = _clamp01(float(swap.pool_swap_count_1h) / _SWAP_COUNT_CAP)

    # 8, 9 - cyclical hour encoding (UTC)
    import datetime as _dt
    try:
        dt = _dt.datetime.utcfromtimestamp(swap.timestamp)
        hour_frac = dt.hour + dt.minute / 60.0
        day_of_week = dt.weekday()  # Monday=0 .. Sunday=6
    except (OSError, ValueError, OverflowError):
        hour_frac = 0.0
        day_of_week = 0

    hour_rad = 2.0 * math.pi * hour_frac / 24.0
    features[8] = math.sin(hour_rad)
    features[9] = math.cos(hour_rad)

    # 10, 11 - cyclical day-of-week encoding
    dow_rad = 2.0 * math.pi * day_of_week / 7.0
    features[10] = math.sin(dow_rad)
    features[11] = math.cos(dow_rad)

    # 12 - chain id (normalized 0-1)
    chain_idx = CHAIN_MAP.get(swap.chain.lower(), -1)
    if chain_idx >= 0:
        features[12] = chain_idx / max(NUM_CHAINS - 1, 1)

    # 13 - dex id (normalized 0-1)
    dex_idx = DEX_MAP.get(swap.dex.lower(), -1)
    if dex_idx >= 0:
        features[13] = dex_idx / max(NUM_DEXES - 1, 1)

    # 14 - is_bot flag
    features[14] = 1.0 if swap.is_bot else 0.0

    # 15 - price impact estimated (amount / reserves, clamped to [0, 1])
    features[15] = _clamp01(swap.amount_in_usd / reserves)

    # 16 - success flag
    features[16] = 1.0 if swap.success else 0.0

    # 17-19 - padding (reserved for future features)
    # Already zero-initialized.

    return features
