
import hashlib
import math
from typing import Dict, List, Optional

import numpy as np


CHAIN_MAP: Dict[str, int] = {
    "ethereum": 0, "bsc": 1, "polygon": 2, "arbitrum": 3,
    "optimism": 4, "base": 5, "avalanche": 6, "fantom": 7,
    "gnosis": 8, "celo": 9, "moonbeam": 10, "moonriver": 11,
    "harmony": 12, "cronos": 13, "aurora": 14, "metis": 15,
    "boba": 16, "zkSync": 17, "zksync": 17, "linea": 18,
    "scroll": 19, "mantle": 20, "blast": 21, "manta": 22,
    "mode": 23, "lisk": 24, "kaia": 25, "sei": 26,
    "sonic": 27, "berachain": 28, "unichain": 29, "corn": 30,
    "ink": 31, "soneium": 32, "abstract": 33, "worldchain": 34,
    "apechain": 35, "hyperliquid": 36, "ton": 37, "solana": 38,
}
NUM_CHAINS = 39

TYPE_MAP: Dict[str, int] = {
    "two_leg": 0,
    "triangular": 1,
    "cross_chain": 2,
}
NUM_TYPES = 3


def encode_chain(chain: str) -> np.ndarray:
    vec = np.zeros(NUM_CHAINS, dtype=np.float32)
    idx = CHAIN_MAP.get(chain.lower(), -1)
    if idx >= 0:
        vec[idx] = 1.0
    return vec


def encode_chain_id(chain: str) -> int:
    return CHAIN_MAP.get(chain.lower(), -1)


def encode_type(opp_type: str) -> np.ndarray:
    vec = np.zeros(NUM_TYPES, dtype=np.float32)
    idx = TYPE_MAP.get(opp_type, -1)
    if idx >= 0:
        vec[idx] = 1.0
    return vec


def safe_float(value: str, default: float = 0.0) -> float:
    if not value:
        return default
    try:
        v = float(value)
        if math.isnan(v) or math.isinf(v):
            return default
        return v
    except (ValueError, TypeError):
        return default


def log_scale(value: float, base: float = 10.0) -> float:
    if value <= 0:
        return 0.0
    return math.log(1.0 + value) / math.log(base)


def normalize_spread(spread_pct: float) -> float:
    return min(abs(spread_pct) / 50.0, 1.0)


def normalize_gas(gas_gwei: float) -> float:
    return min(gas_gwei / 200.0, 1.0)


def normalize_duration(duration_ms: int) -> float:
    return min(duration_ms / 600000.0, 1.0)


def normalize_liquidity(liquidity_usd: float) -> float:
    return min(log_scale(liquidity_usd) / 8.0, 1.0)  # 10^8 = $100M → 1.0


def hour_features(hour_utc: int) -> np.ndarray:
    rad = 2.0 * math.pi * hour_utc / 24.0
    return np.array([math.sin(rad), math.cos(rad)], dtype=np.float32)


def token_hash_feature(tokens: List[str], dim: int = 8) -> np.ndarray:
    vec = np.zeros(dim, dtype=np.float32)
    for token in tokens:
        h = hashlib.md5(token.lower().encode()).digest()
        for i in range(dim):
            vec[i] += float(h[i % len(h)]) / 255.0
    norm = np.linalg.norm(vec)
    if norm > 0:
        vec /= norm
    return vec


def dex_count_feature(dexes: List[str]) -> float:
    return min(len(dexes) / 5.0, 1.0)



def opportunity_features(
    chain: str,
    opp_type: str,
    spread_pct: float,
    estimated_profit_usd: float,
    liquidity_usd: float,
    gas_price_gwei: float,
    hour_utc: int,
    detection_count: int,
    duration_ms: int,
    tokens: Optional[List[str]] = None,
    dexes: Optional[List[str]] = None,
) -> np.ndarray:
    parts = [
        encode_chain(chain),                                    # 39
        encode_type(opp_type),                                  # 3
        token_hash_feature(tokens or [], dim=8),                # 8
        np.array([
            normalize_spread(spread_pct),                       # 1
            log_scale(estimated_profit_usd),                    # 1
            normalize_liquidity(liquidity_usd),                 # 1
            normalize_gas(gas_price_gwei),                      # 1
            *hour_features(hour_utc),                           # 2
            min(detection_count / 50.0, 1.0),                   # 1
            normalize_duration(duration_ms),                    # 1
            dex_count_feature(dexes or []),                     # 1
        ], dtype=np.float32),
    ]
    return np.concatenate(parts)


OPPORTUNITY_FEATURE_DIM = NUM_CHAINS + NUM_TYPES + 8 + 9  # 59


def chain_features(
    chain: str,
    total_opportunities: int,
    real_opportunities: int,
    phantom_opportunities: int,
    total_trades: int,
    successful_trades: int,
    total_profit_usd: float,
    avg_spread_pct: float,
    avg_duration_sec: float,
    hourly_distribution: Optional[List[int]] = None,
) -> np.ndarray:
    total = max(total_opportunities, 1)
    trades = max(total_trades, 1)

    hourly = np.zeros(24, dtype=np.float32)
    if hourly_distribution:
        h_max = max(max(hourly_distribution), 1)
        for i, v in enumerate(hourly_distribution[:24]):
            hourly[i] = v / h_max

    parts = [
        encode_chain(chain),                                    # 39
        np.array([
            real_opportunities / total,                         # real ratio
            phantom_opportunities / total,                      # phantom ratio
            min(log_scale(float(total_opportunities)), 1.0),    # total log
            successful_trades / trades,                         # success rate
            min(log_scale(total_profit_usd), 1.0),              # profit log
            normalize_spread(avg_spread_pct),                   # avg spread
            min(avg_duration_sec / 600.0, 1.0),                 # avg duration
            min(total_trades / 1000.0, 1.0),                    # trade density
            min(total_profit_usd / max(float(total_trades), 1.0) / 100.0, 1.0),  # profit per trade
        ], dtype=np.float32),                                   # 9
        hourly,                                                 # 24
    ]
    return np.concatenate(parts)


CHAIN_FEATURE_DIM = NUM_CHAINS + 9 + 24  # 72


def risk_features(
    chain: str,
    opp_type: str,
    amount_usd: float,
    spread_pct: float,
    liquidity_usd: float,
    gas_price_gwei: float,
    safety_scores: Optional[List[int]] = None,
    has_honeypot: bool = False,
    buy_tax: float = 0.0,
    sell_tax: float = 0.0,
) -> np.ndarray:
    scores = safety_scores or [100]
    min_safety = min(scores) / 100.0
    avg_safety = sum(scores) / len(scores) / 100.0

    parts = [
        encode_chain(chain),                                    # 39
        encode_type(opp_type),                                  # 3
        np.array([
            min(amount_usd / 10000.0, 1.0),                    # amount norm
            normalize_spread(spread_pct),                       # spread
            normalize_liquidity(liquidity_usd),                 # liquidity
            normalize_gas(gas_price_gwei),                      # gas
            min_safety,                                         # min safety
            avg_safety,                                         # avg safety
            1.0 if has_honeypot else 0.0,                       # honeypot flag
            min(buy_tax / 30.0, 1.0),                           # buy tax
            min(sell_tax / 30.0, 1.0),                          # sell tax
        ], dtype=np.float32),                                   # 9
    ]
    return np.concatenate(parts)


RISK_FEATURE_DIM = NUM_CHAINS + NUM_TYPES + 9  # 51


def timing_features(hour_utc: int, chain: str) -> np.ndarray:
    parts = [
        encode_chain(chain),       # 39
        hour_features(hour_utc),   # 2
    ]
    return np.concatenate(parts)


TIMING_FEATURE_DIM = NUM_CHAINS + 2  # 41
