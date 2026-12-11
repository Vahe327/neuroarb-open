"""
NEUROARB Brain ML -- Bot Detector Logic

Heuristic rules for detecting MEV bots and arbitrage competitors.
Provides a bot probability score (0=human, 1=bot) based on
observable on-chain signals:
  - Round amounts (bots rarely trade 1.000000 ETH)
  - High gas price percentile (bots overpay for priority)
  - Fast reaction time (sub-block response to price changes)
  - Contract sender (bots use contracts, humans use EOAs)
  - High daily tx count (bots trade hundreds of times per day)
  - Same-block bundling (multiple txs in one block)

Also tracks known bot addresses and their profiles over time.
"""

import logging
import threading
import time
from collections import defaultdict, deque
from dataclasses import dataclass, field
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml")

# Heuristic weights (sum = 1.0)
WEIGHT_ROUND_AMOUNT: float = 0.10
WEIGHT_HIGH_GAS: float = 0.20
WEIGHT_FAST_REACTION: float = 0.20
WEIGHT_CONTRACT_SENDER: float = 0.25
WEIGHT_HIGH_TX_COUNT: float = 0.15
WEIGHT_SAME_BLOCK: float = 0.10

# Thresholds
GAS_PERCENTILE_THRESHOLD: float = 90.0
REACTION_BLOCK_THRESHOLD: int = 2
DAILY_TX_BOT_THRESHOLD: int = 50
BOT_SCORE_THRESHOLD: float = 0.6
MAX_TRACKED_BOTS: int = 10000
POOL_ACTIVITY_WINDOW: float = 3600.0  # 1 hour


@dataclass
class BotProfile:
    """Profile of a tracked bot address."""
    address: str
    chain: str
    strategy: str = "unknown"
    first_seen: float = field(default_factory=time.time)
    last_seen: float = field(default_factory=time.time)
    tx_count: int = 0
    win_rate: float = 0.0
    total_profit_usd: float = 0.0
    pools_active: int = 0
    avg_gas_percentile: float = 0.0

    # Recent pools this bot has traded in (bounded)
    recent_pools: deque = field(default_factory=lambda: deque(maxlen=100))


class BotDetectorLogic:
    """
    Heuristic-based bot detection for on-chain swap activity.

    Provides bot probability scores and maintains a registry of
    known bot addresses with their trading profiles.
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()

        # Known bots: address -> BotProfile
        self._known_bots: Dict[str, BotProfile] = {}

        # Per-address daily tx counter: address -> deque of timestamps
        self._address_activity: Dict[str, deque] = defaultdict(
            lambda: deque(maxlen=200)
        )

        # Per-pool recent traders: pool -> deque of (address, timestamp)
        self._pool_traders: Dict[str, deque] = defaultdict(
            lambda: deque(maxlen=500)
        )

        # Stats
        self._classify_count: int = 0
        self._bot_detected_count: int = 0
        self._created_at = time.time()

        logger.info("BotDetectorLogic initialized")

    def classify_heuristic(self, swap_data: dict) -> float:
        """
        Classify a swap as human (0.0) or bot (1.0) using heuristic rules.

        swap_data keys:
            amount: float -- swap amount
            gas_price_percentile: float -- percentile of gas price in block (0-100)
            blocks_since_price_change: int -- reaction time in blocks
            is_contract_sender: bool -- True if sender is a contract
            sender_address: str -- the sender address
            daily_tx_count: int -- sender's daily tx count (if known)
            same_block_tx_count: int -- sender's txs in same block
            pool_address: str -- the pool being traded

        Returns:
            float in [0, 1]: probability of being a bot
        """
        self._classify_count += 1

        score = 0.0
        total_weight = 0.0

        # Check 1: Round amount
        amount = swap_data.get("amount", 0.0)
        if amount > 0:
            # Round amounts like 1.0, 10.0, 100.0, 0.5, etc.
            is_round = self._is_round_amount(amount)
            if is_round:
                score += WEIGHT_ROUND_AMOUNT
            total_weight += WEIGHT_ROUND_AMOUNT

        # Check 2: Gas price percentile
        gas_pct = swap_data.get("gas_price_percentile", 50.0)
        if gas_pct > GAS_PERCENTILE_THRESHOLD:
            score += WEIGHT_HIGH_GAS
        total_weight += WEIGHT_HIGH_GAS

        # Check 3: Reaction time
        blocks_since = swap_data.get("blocks_since_price_change", 10)
        if blocks_since <= REACTION_BLOCK_THRESHOLD:
            score += WEIGHT_FAST_REACTION
        total_weight += WEIGHT_FAST_REACTION

        # Check 4: Contract sender
        is_contract = swap_data.get("is_contract_sender", False)
        if is_contract:
            score += WEIGHT_CONTRACT_SENDER
        total_weight += WEIGHT_CONTRACT_SENDER

        # Check 5: High daily tx count
        daily_count = swap_data.get("daily_tx_count", 0)
        sender = swap_data.get("sender_address", "")
        if daily_count <= 0 and sender:
            # Estimate from our tracking
            daily_count = self._estimate_daily_tx(sender)
        if daily_count > DAILY_TX_BOT_THRESHOLD:
            score += WEIGHT_HIGH_TX_COUNT
        total_weight += WEIGHT_HIGH_TX_COUNT

        # Check 6: Same block bundling
        same_block = swap_data.get("same_block_tx_count", 0)
        if same_block > 1:
            score += WEIGHT_SAME_BLOCK
        total_weight += WEIGHT_SAME_BLOCK

        # Normalize
        bot_score = score / total_weight if total_weight > 0 else 0.0
        bot_score = max(0.0, min(1.0, bot_score))

        if bot_score >= BOT_SCORE_THRESHOLD:
            with self._lock:
                self._bot_detected_count += 1

        logger.debug(
            "BotDetector: address=%s score=%.3f (gas_pct=%.0f react=%d contract=%s daily=%d)",
            sender[:10] if sender else "?", bot_score, gas_pct, blocks_since,
            is_contract, daily_count,
        )
        return bot_score

    def track_address(self, address: str, swap_data: dict) -> None:
        """
        Update tracking for an address based on observed swap.

        swap_data keys:
            chain: str, pool_address: str, gas_price_percentile: float,
            profit_usd: float (optional), success: bool (optional)
        """
        if not address:
            return

        chain = swap_data.get("chain", "unknown")
        pool = swap_data.get("pool_address", "")
        gas_pct = swap_data.get("gas_price_percentile", 50.0)
        profit = swap_data.get("profit_usd", 0.0)
        success = swap_data.get("success", True)

        now = time.time()

        with self._lock:
            # Track address activity
            self._address_activity[address].append(now)

            # Track pool activity
            if pool:
                self._pool_traders[pool].append((address, now))

            # Update or create bot profile
            daily_count = self._estimate_daily_tx_locked(address)

            if address in self._known_bots:
                bot = self._known_bots[address]
                bot.last_seen = now
                bot.tx_count += 1
                bot.total_profit_usd += profit
                bot.avg_gas_percentile = (
                    bot.avg_gas_percentile * 0.95 + gas_pct * 0.05
                )
                if success:
                    total = bot.tx_count
                    bot.win_rate = (bot.win_rate * (total - 1) + 1.0) / total
                else:
                    total = bot.tx_count
                    bot.win_rate = (bot.win_rate * (total - 1)) / total
                if pool:
                    bot.recent_pools.append(pool)
                    bot.pools_active = len(set(bot.recent_pools))
            elif daily_count > DAILY_TX_BOT_THRESHOLD or swap_data.get("is_contract_sender", False):
                # New likely bot
                if len(self._known_bots) < MAX_TRACKED_BOTS:
                    bot = BotProfile(
                        address=address,
                        chain=chain,
                        tx_count=1,
                        win_rate=1.0 if success else 0.0,
                        total_profit_usd=profit,
                        avg_gas_percentile=gas_pct,
                    )
                    if pool:
                        bot.recent_pools.append(pool)
                        bot.pools_active = 1
                    self._known_bots[address] = bot

                    logger.info(
                        "BotDetector: new bot tracked address=%s chain=%s daily_tx=%d",
                        address[:16], chain, daily_count,
                    )

    def get_active_bots_in_pool(self, pool_address: str) -> int:
        """
        Count distinct bot addresses that traded in a pool recently (1h window).
        """
        if not pool_address:
            return 0

        now = time.time()
        cutoff = now - POOL_ACTIVITY_WINDOW

        with self._lock:
            traders = self._pool_traders.get(pool_address)
            if not traders:
                return 0

            recent_addresses = set()
            for addr, ts in traders:
                if ts >= cutoff and addr in self._known_bots:
                    recent_addresses.add(addr)

            return len(recent_addresses)

    def get_bot_profile(self, address: str) -> Optional[BotProfile]:
        """Get profile for a known bot address."""
        with self._lock:
            return self._known_bots.get(address)

    def _is_round_amount(self, amount: float) -> bool:
        """Check if amount is suspiciously round (human-like amounts)."""
        if amount <= 0:
            return False
        # Check: is the amount a "clean" number?
        # Bots actually tend to use exact calculated amounts, not round ones.
        # Humans trade round amounts. So "round" = human indicator (negative signal).
        # BUT: some bot strategies use exact round amounts for consistent sizing.
        # We check for amounts that are exact powers/multiples
        # (e.g., 1.0, 0.5, 10.0, 100.0, 0.1)
        remainder = amount % 0.1
        return remainder < 1e-8 or (0.1 - remainder) < 1e-8

    def _estimate_daily_tx(self, address: str) -> int:
        """Estimate daily tx count from tracked activity (non-locked)."""
        with self._lock:
            return self._estimate_daily_tx_locked(address)

    def _estimate_daily_tx_locked(self, address: str) -> int:
        """Estimate daily tx count (must hold self._lock)."""
        activity = self._address_activity.get(address)
        if not activity:
            return 0
        now = time.time()
        day_ago = now - 86400.0
        count = sum(1 for ts in activity if ts >= day_ago)
        return count

    def get_stats(self) -> dict:
        """Return detector statistics."""
        with self._lock:
            return {
                "name": "bot_detector_logic",
                "known_bots": len(self._known_bots),
                "tracked_addresses": len(self._address_activity),
                "tracked_pools": len(self._pool_traders),
                "classify_count": self._classify_count,
                "bot_detected_count": self._bot_detected_count,
                "bot_detection_rate": (
                    self._bot_detected_count / max(self._classify_count, 1)
                ),
                "uptime_sec": time.time() - self._created_at,
            }
