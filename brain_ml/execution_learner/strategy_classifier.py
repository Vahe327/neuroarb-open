"""
NEUROARB Brain ML -- Strategy Classifier

Classifies trading strategies of detected bots based on their
transaction patterns. Understanding competitor strategies helps:
  - Avoid pools dominated by sandwich bots
  - Identify backrun opportunities
  - Assess competition intensity per pool

Strategy classification rules:
  - SANDWICH: paired txs before/after victim in same block
  - TRIANGULAR_ARB: flashloan + >2 hop routes
  - TWO_LEG_ARB: two swaps, same tokens, different pools
  - JIT_LIQUIDITY: add+remove LP in same or adjacent blocks
  - BACKRUN: trade immediately after large swap
  - LIQUIDATION: interacts with lending protocol liquidation
"""

import logging
import threading
import time
from dataclasses import dataclass, field
from enum import Enum
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml")


class Strategy(Enum):
    """Known bot trading strategies."""
    TWO_LEG_ARB = "two_leg_arb"
    TRIANGULAR_ARB = "triangular_arb"
    SANDWICH = "sandwich"
    LIQUIDATION = "liquidation"
    BACKRUN = "backrun"
    JIT_LIQUIDITY = "jit_liquidity"
    UNKNOWN = "unknown"


@dataclass
class StrategyProfile:
    """Classification result for a bot's strategy."""
    strategy: Strategy
    confidence: float               # 0.0 to 1.0
    details: Dict[str, float] = field(default_factory=dict)
    # Per-strategy scores for multi-strategy bots
    strategy_scores: Dict[str, float] = field(default_factory=dict)


class StrategyClassifier:
    """
    Classifies bot trading strategies from transaction patterns.

    Uses rule-based heuristics on recent transaction history:
    - Block position patterns (front/back)
    - Token flow patterns (A->B->A, A->B->C->A)
    - Flashloan usage
    - LP add/remove patterns
    - Timing relative to large swaps
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()

        # Cache of recent classifications: address -> StrategyProfile
        self._cache: Dict[str, StrategyProfile] = {}
        self._cache_max: int = 5000

        self._classify_count: int = 0
        self._strategy_counts: Dict[str, int] = {s.value: 0 for s in Strategy}
        self._created_at = time.time()

        logger.info("StrategyClassifier initialized")

    def classify(self, bot_address: str, recent_txs: list) -> StrategyProfile:
        """
        Classify a bot's trading strategy from recent transactions.

        Args:
            bot_address: the bot's address
            recent_txs: list of dicts, each with:
                block_number: int, tx_index: int, timestamp: float,
                token_in: str, token_out: str, amount_in: float,
                pool_address: str, uses_flashloan: bool,
                is_lp_add: bool, is_lp_remove: bool,
                gas_price: float, same_block_with: list[str] (other addresses)

        Returns:
            StrategyProfile with best-matching strategy
        """
        self._classify_count += 1

        if not recent_txs:
            return StrategyProfile(strategy=Strategy.UNKNOWN, confidence=0.0)

        # Compute indicators
        scores: Dict[str, float] = {}

        scores[Strategy.SANDWICH.value] = self._score_sandwich(recent_txs)
        scores[Strategy.TRIANGULAR_ARB.value] = self._score_triangular(recent_txs)
        scores[Strategy.TWO_LEG_ARB.value] = self._score_two_leg(recent_txs)
        scores[Strategy.JIT_LIQUIDITY.value] = self._score_jit(recent_txs)
        scores[Strategy.BACKRUN.value] = self._score_backrun(recent_txs)
        scores[Strategy.LIQUIDATION.value] = self._score_liquidation(recent_txs)

        # Pick highest score
        best_strategy_val = max(scores, key=lambda k: scores[k])
        best_score = scores[best_strategy_val]

        if best_score < 0.2:
            best_strategy = Strategy.UNKNOWN
            confidence = 0.0
        else:
            best_strategy = Strategy(best_strategy_val)
            confidence = min(best_score, 1.0)

        profile = StrategyProfile(
            strategy=best_strategy,
            confidence=confidence,
            details={
                "tx_count": len(recent_txs),
                "unique_pools": len(set(tx.get("pool_address", "") for tx in recent_txs)),
                "unique_tokens": len(set(
                    tx.get("token_in", "") for tx in recent_txs
                ) | set(
                    tx.get("token_out", "") for tx in recent_txs
                )),
            },
            strategy_scores=scores,
        )

        # Cache and stats
        with self._lock:
            self._strategy_counts[best_strategy.value] = (
                self._strategy_counts.get(best_strategy.value, 0) + 1
            )
            if len(self._cache) < self._cache_max:
                self._cache[bot_address] = profile

        logger.debug(
            "StrategyClassifier: address=%s strategy=%s confidence=%.2f txs=%d",
            bot_address[:16] if bot_address else "?",
            best_strategy.value, confidence, len(recent_txs),
        )
        return profile

    def _score_sandwich(self, txs: list) -> float:
        """
        Score for SANDWICH strategy.
        Key signal: >30% of txs are paired (front+back) in same block.
        """
        if len(txs) < 4:
            return 0.0

        same_block_pairs = 0
        total_blocks = set()

        for tx in txs:
            block = tx.get("block_number", 0)
            total_blocks.add(block)
            same_with = tx.get("same_block_with", [])
            if len(same_with) > 0:
                same_block_pairs += 1

        pair_ratio = same_block_pairs / len(txs) if txs else 0.0

        # Sandwich bots have high same-block pairing rate
        if pair_ratio > 0.5:
            return 0.9
        elif pair_ratio > 0.3:
            return 0.7
        elif pair_ratio > 0.15:
            return 0.4
        return 0.1

    def _score_triangular(self, txs: list) -> float:
        """
        Score for TRIANGULAR_ARB strategy.
        Key signals: flashloan usage + multi-hop routes (>2 distinct tokens).
        """
        if len(txs) < 3:
            return 0.0

        flashloan_count = sum(1 for tx in txs if tx.get("uses_flashloan", False))
        flashloan_ratio = flashloan_count / len(txs)

        # Count average hops per "session" (same block txs)
        blocks: Dict[int, list] = {}
        for tx in txs:
            block = tx.get("block_number", 0)
            if block not in blocks:
                blocks[block] = []
            blocks[block].append(tx)

        avg_hops = 0.0
        hop_counts = []
        for block_txs in blocks.values():
            tokens = set()
            for tx in block_txs:
                tokens.add(tx.get("token_in", ""))
                tokens.add(tx.get("token_out", ""))
            tokens.discard("")
            hop_counts.append(len(tokens))
        if hop_counts:
            avg_hops = sum(hop_counts) / len(hop_counts)

        score = 0.0
        if flashloan_ratio > 0.3 and avg_hops > 2:
            score = 0.9
        elif flashloan_ratio > 0.1 and avg_hops > 2:
            score = 0.7
        elif avg_hops > 3:
            score = 0.5
        elif flashloan_ratio > 0.1:
            score = 0.3

        return score

    def _score_two_leg(self, txs: list) -> float:
        """
        Score for TWO_LEG_ARB strategy.
        Key signal: pairs of swaps with same tokens but different pools.
        """
        if len(txs) < 2:
            return 0.0

        # Group by block
        blocks: Dict[int, list] = {}
        for tx in txs:
            block = tx.get("block_number", 0)
            if block not in blocks:
                blocks[block] = []
            blocks[block].append(tx)

        two_leg_blocks = 0
        for block_txs in blocks.values():
            if len(block_txs) < 2:
                continue
            # Check: any pair with same tokens, different pools?
            for i in range(len(block_txs)):
                for j in range(i + 1, len(block_txs)):
                    ti = block_txs[i]
                    tj = block_txs[j]
                    tokens_i = {ti.get("token_in", ""), ti.get("token_out", "")}
                    tokens_j = {tj.get("token_in", ""), tj.get("token_out", "")}
                    pools_differ = ti.get("pool_address", "") != tj.get("pool_address", "")
                    if tokens_i == tokens_j and pools_differ:
                        two_leg_blocks += 1
                        break
                else:
                    continue
                break

        ratio = two_leg_blocks / max(len(blocks), 1)
        if ratio > 0.5:
            return 0.9
        elif ratio > 0.3:
            return 0.7
        elif ratio > 0.1:
            return 0.4
        return 0.1

    def _score_jit(self, txs: list) -> float:
        """
        Score for JIT_LIQUIDITY strategy.
        Key signal: LP add + LP remove in same or adjacent blocks.
        """
        if len(txs) < 2:
            return 0.0

        lp_adds = [tx for tx in txs if tx.get("is_lp_add", False)]
        lp_removes = [tx for tx in txs if tx.get("is_lp_remove", False)]

        if not lp_adds or not lp_removes:
            return 0.0

        # Check for adjacent add/remove
        jit_pairs = 0
        for add_tx in lp_adds:
            add_block = add_tx.get("block_number", 0)
            for rem_tx in lp_removes:
                rem_block = rem_tx.get("block_number", 0)
                if 0 <= rem_block - add_block <= 2:  # same or next 2 blocks
                    jit_pairs += 1
                    break

        if jit_pairs == 0:
            return 0.0

        ratio = jit_pairs / max(len(lp_adds), 1)
        if ratio > 0.5:
            return 0.9
        elif ratio > 0.2:
            return 0.6
        return 0.3

    def _score_backrun(self, txs: list) -> float:
        """
        Score for BACKRUN strategy.
        Key signal: tx positioned right after a large swap in the same block.
        """
        if len(txs) < 2:
            return 0.0

        backrun_count = 0
        for tx in txs:
            same_with = tx.get("same_block_with", [])
            tx_index = tx.get("tx_index", 0)
            # If this tx follows others in same block (positioned after them)
            if same_with and tx_index > 0:
                backrun_count += 1

        ratio = backrun_count / len(txs) if txs else 0.0
        if ratio > 0.4:
            return 0.7
        elif ratio > 0.2:
            return 0.5
        elif ratio > 0.1:
            return 0.3
        return 0.1

    def _score_liquidation(self, txs: list) -> float:
        """
        Score for LIQUIDATION strategy.
        Key signals: high gas price (competing for liquidation), single
        large swaps (collateral dump), and repetitive pool targeting
        consistent with liquidation bots.
        """
        if len(txs) < 2:
            return 0.0

        # Liquidation bots typically: high gas, single large swaps,
        # hit same pool repeatedly, don't pair txs in same block
        high_gas_count = sum(
            1 for tx in txs
            if tx.get("gas_price", 0.0) > 100.0  # high gas indicates competition
        )
        high_gas_ratio = high_gas_count / len(txs)

        # Single tx per block (no pairing like sandwich)
        blocks: Dict[int, int] = {}
        for tx in txs:
            block = tx.get("block_number", 0)
            blocks[block] = blocks.get(block, 0) + 1
        single_tx_blocks = sum(1 for c in blocks.values() if c == 1)
        single_ratio = single_tx_blocks / max(len(blocks), 1)

        # No flashloans (liquidation bots use their own funds or flashloans
        # but less commonly than arb bots)
        no_flashloan_ratio = sum(
            1 for tx in txs if not tx.get("uses_flashloan", False)
        ) / len(txs)

        score = 0.0
        if high_gas_ratio > 0.5 and single_ratio > 0.7 and no_flashloan_ratio > 0.5:
            score = 0.6
        elif high_gas_ratio > 0.3 and single_ratio > 0.5:
            score = 0.4
        elif high_gas_ratio > 0.2:
            score = 0.2

        return score

    def get_cached_strategy(self, address: str) -> Optional[StrategyProfile]:
        """Get cached strategy classification for an address."""
        with self._lock:
            return self._cache.get(address)

    def get_stats(self) -> dict:
        """Return classifier statistics."""
        with self._lock:
            return {
                "name": "strategy_classifier",
                "classify_count": self._classify_count,
                "cache_size": len(self._cache),
                "strategy_distribution": dict(self._strategy_counts),
                "uptime_sec": time.time() - self._created_at,
            }
