"""
NEUROARB Brain ML -- Mempool Monitor
Monitors pending transactions for MEV / front-running detection.

Connects to an EVM node via WebSocket and watches pending transactions
targeting known DEX router contracts. Detects:
- Known MEV bot addresses
- Sandwich attack patterns (buy + sell from same address)
- Unusually high gas prices (gas wars)
- Multiple pending swaps targeting the same pool

Thread-safe. Runs in a background thread.
Rate limited to avoid overloading the node.
"""

import logging
import threading
import time
from dataclasses import dataclass, field
from typing import Dict, Optional, Set

logger = logging.getLogger("brain_ml")

# Known Uniswap V2/V3 router method selectors
KNOWN_SWAP_SELECTORS: Dict[str, str] = {
    "0x38ed1739": "swapExactTokensForTokens",
    "0x414bf389": "exactInputSingle",
    "0x7ff36ab5": "swapExactETHForTokens",
    "0x18cbafe5": "swapExactTokensForETH",
    "0x5c11d795": "swapExactTokensForTokensSupportingFeeOnTransferTokens",
    "0xfb3bdb41": "swapETHForExactTokens",
    "0xb6f9de95": "swapExactETHForTokensSupportingFeeOnTransferTokens",
    "0xdb3e2198": "exactOutputSingle",
    "0xc04b8d59": "exactInput",
    "0xf28c0498": "exactOutput",
}


@dataclass
class SwapInfo:
    """Decoded swap information from pending transaction."""
    tx_hash: str
    sender: str
    router: str
    method: str
    gas_price_gwei: float
    value_wei: int
    is_mev_bot: bool


@dataclass
class PendingStats:
    """Aggregated statistics for a pool from pending transactions."""
    pending_count: int = 0
    max_gas_price: float = 0.0
    mev_bot_active: bool = False
    sandwich_detected: bool = False


class MempoolMonitor:
    """
    Monitors pending transactions for MEV risk assessment.

    Usage:
        monitor = MempoolMonitor()
        monitor.start("wss://...", target_pools={"0xPoolAddr"})
        stats = monitor.get_pool_stats("0xPoolAddr")
        monitor.stop()
    """

    def __init__(self, known_mev_bots: Optional[Set[str]] = None):
        """
        Args:
            known_mev_bots: set of known MEV bot addresses (lowercase).
                Initially empty; brain can add dynamically.
        """
        self._known_mev_bots: Set[str] = set()
        if known_mev_bots:
            self._known_mev_bots = {addr.lower() for addr in known_mev_bots}

        # Pool -> PendingStats cache (thread-safe via lock)
        self._stats: Dict[str, PendingStats] = {}
        self._lock = threading.Lock()

        # Target pools to monitor
        self._target_pools: Set[str] = set()

        # Per-sender tracking for sandwich detection
        # sender -> list of (pool, direction, timestamp)
        self._sender_activity: Dict[str, list] = {}
        self._sender_lock = threading.Lock()

        # Background monitoring
        self._stop_event = threading.Event()
        self._monitor_thread: Optional[threading.Thread] = None
        self._web3_url: Optional[str] = None

        # Stats cleanup interval
        self._last_cleanup = time.time()
        self._cleanup_interval_sec = 15.0  # Reset stats every 15 seconds

    def start(self, web3_wss_url: str, target_pools: Optional[Set[str]] = None) -> None:
        """
        Start background mempool monitoring.

        Args:
            web3_wss_url: WebSocket URL for the EVM node
            target_pools: set of pool addresses to monitor (lowercase)
        """
        self._web3_url = web3_wss_url
        if target_pools:
            self._target_pools = {p.lower() for p in target_pools}

        self._stop_event.clear()
        self._monitor_thread = threading.Thread(
            target=self._monitor_loop,
            daemon=True,
            name="mempool-monitor",
        )
        self._monitor_thread.start()
        logger.info(
            "MempoolMonitor started, tracking %d pools, %d known MEV bots",
            len(self._target_pools), len(self._known_mev_bots),
        )

    def stop(self) -> None:
        """Stop background monitoring."""
        self._stop_event.set()
        if self._monitor_thread and self._monitor_thread.is_alive():
            self._monitor_thread.join(timeout=5.0)
        logger.info("MempoolMonitor stopped")

    def add_mev_bot(self, address: str) -> None:
        """Dynamically add a known MEV bot address."""
        self._known_mev_bots.add(address.lower())

    def add_target_pool(self, pool_address: str) -> None:
        """Add a pool to monitor."""
        self._target_pools.add(pool_address.lower())

    def get_pool_stats(self, pool_address: str) -> PendingStats:
        """
        Get current pending transaction stats for a pool.

        Args:
            pool_address: pool contract address

        Returns:
            PendingStats with count, max_gas, MEV bot flag, sandwich flag
        """
        key = pool_address.lower()
        with self._lock:
            stats = self._stats.get(key)
            if stats is None:
                return PendingStats()
            # Return a copy to avoid race conditions
            return PendingStats(
                pending_count=stats.pending_count,
                max_gas_price=stats.max_gas_price,
                mev_bot_active=stats.mev_bot_active,
                sandwich_detected=stats.sandwich_detected,
            )

    def get_all_stats(self) -> Dict[str, PendingStats]:
        """Get stats for all monitored pools."""
        with self._lock:
            return {
                k: PendingStats(
                    pending_count=v.pending_count,
                    max_gas_price=v.max_gas_price,
                    mev_bot_active=v.mev_bot_active,
                    sandwich_detected=v.sandwich_detected,
                )
                for k, v in self._stats.items()
            }

    def decode_swap_calldata(self, tx_input: str) -> Optional[SwapInfo]:
        """
        Attempt to decode swap method from transaction input data.

        Args:
            tx_input: hex-encoded transaction input (calldata)

        Returns:
            SwapInfo if recognized swap selector, None otherwise
        """
        if not tx_input or len(tx_input) < 10:
            return None

        selector = tx_input[:10].lower()
        method_name = KNOWN_SWAP_SELECTORS.get(selector)

        if method_name is None:
            return None

        # Return partial info -- caller fills in tx_hash, sender, etc.
        return SwapInfo(
            tx_hash="",
            sender="",
            router="",
            method=method_name,
            gas_price_gwei=0.0,
            value_wei=0,
            is_mev_bot=False,
        )

    def _monitor_loop(self) -> None:
        """
        Background loop: poll pending transactions.

        Uses web3 eth.filter('pending') subscription.
        Rate limited: checks every 100ms.
        Falls back to polling if subscription fails.
        """
        try:
            from web3 import Web3
        except ImportError:
            logger.warning("MempoolMonitor: web3 not installed, monitor disabled")
            return

        if not self._web3_url:
            logger.warning("MempoolMonitor: no WebSocket URL configured")
            return

        w3: Optional[Web3] = None
        pending_filter = None

        while not self._stop_event.is_set():
            try:
                # Connect if needed
                if w3 is None or not w3.is_connected():
                    try:
                        w3 = Web3(Web3.WebsocketProvider(
                            self._web3_url,
                            websocket_timeout=10,
                        ))
                        if w3.is_connected():
                            pending_filter = w3.eth.filter("pending")
                            logger.info("MempoolMonitor: connected to %s", self._web3_url[:40])
                        else:
                            logger.warning("MempoolMonitor: failed to connect")
                            self._stop_event.wait(timeout=5.0)
                            continue
                    except Exception as e:
                        logger.warning("MempoolMonitor: connection error: %s", e)
                        w3 = None
                        self._stop_event.wait(timeout=5.0)
                        continue

                # Poll for new pending transaction hashes
                if pending_filter is not None:
                    try:
                        new_entries = pending_filter.get_new_entries()
                    except Exception as e:
                        logger.debug("MempoolMonitor: filter error: %s, reconnecting", e)
                        w3 = None
                        pending_filter = None
                        self._stop_event.wait(timeout=2.0)
                        continue

                    for tx_hash in new_entries[:50]:  # Process max 50 per cycle
                        if self._stop_event.is_set():
                            break
                        try:
                            tx = w3.eth.get_transaction(tx_hash)
                            if tx is None:
                                continue
                            self._process_pending_tx(tx)
                        except Exception:
                            # TX may have been mined already
                            pass

                # Periodic cleanup of stale stats
                now = time.time()
                if now - self._last_cleanup > self._cleanup_interval_sec:
                    self._cleanup_stats()
                    self._last_cleanup = now

            except Exception as e:
                logger.debug("MempoolMonitor: loop error: %s", e)
                w3 = None
                pending_filter = None

            # Rate limit: 100ms between polls
            self._stop_event.wait(timeout=0.1)

        logger.info("MempoolMonitor: monitor loop exited")

    def _process_pending_tx(self, tx) -> None:
        """Process a single pending transaction."""
        tx_input = tx.get("input", "")
        if isinstance(tx_input, bytes):
            tx_input = "0x" + tx_input.hex()

        # Check if this is a swap
        swap_info = self.decode_swap_calldata(tx_input)
        if swap_info is None:
            return

        sender = (tx.get("from", "") or "").lower()
        to_addr = (tx.get("to", "") or "").lower()
        gas_price_wei = tx.get("gasPrice", 0) or 0
        gas_price_gwei = gas_price_wei / 1e9

        is_mev_bot = sender in self._known_mev_bots

        # Check if tx targets a monitored pool (to field is usually the router)
        # For simplicity, we track all swap TXs and let the caller filter
        with self._lock:
            # Use the router address as a proxy key, or "global"
            pool_key = to_addr if to_addr in self._target_pools else "global"

            if pool_key not in self._stats:
                self._stats[pool_key] = PendingStats()

            stats = self._stats[pool_key]
            stats.pending_count += 1
            if gas_price_gwei > stats.max_gas_price:
                stats.max_gas_price = gas_price_gwei
            if is_mev_bot:
                stats.mev_bot_active = True

        # Sandwich detection: track sender activity
        self._detect_sandwich(sender, to_addr, swap_info.method)

    def _detect_sandwich(self, sender: str, pool_or_router: str, method: str) -> None:
        """
        Detect sandwich patterns: same sender doing buy then sell rapidly.

        A sandwich is: buy (block N) -> victim tx -> sell (block N or N+1).
        We detect when same sender has 2+ swaps in quick succession on same target.
        """
        now = time.time()

        with self._sender_lock:
            if sender not in self._sender_activity:
                self._sender_activity[sender] = []

            activity = self._sender_activity[sender]

            # Cleanup old activity (> 30 seconds)
            activity[:] = [(p, m, t) for p, m, t in activity if now - t < 30.0]

            # Add current
            activity.append((pool_or_router, method, now))

            # Check for sandwich: 2+ swaps from same sender in < 5 seconds
            recent = [(p, m, t) for p, m, t in activity if now - t < 5.0]
            if len(recent) >= 2:
                # Same sender, multiple swaps in short time -> sandwich pattern
                with self._lock:
                    for key in self._stats:
                        self._stats[key].sandwich_detected = True

            # Evict old senders (prevent memory growth)
            if len(self._sender_activity) > 10000:
                # Keep only active senders
                stale = [s for s, acts in self._sender_activity.items()
                         if not acts or now - acts[-1][2] > 60.0]
                for s in stale[:5000]:
                    del self._sender_activity[s]

    def _cleanup_stats(self) -> None:
        """Reset stats periodically to avoid stale data."""
        with self._lock:
            self._stats.clear()

    def get_stats_summary(self) -> dict:
        """Get summary statistics for logging/monitoring."""
        with self._lock:
            total_pending = sum(s.pending_count for s in self._stats.values())
            pools_with_mev = sum(1 for s in self._stats.values() if s.mev_bot_active)
            pools_with_sandwich = sum(1 for s in self._stats.values() if s.sandwich_detected)

        return {
            "total_pending": total_pending,
            "pools_tracked": len(self._target_pools),
            "pools_with_mev_bot": pools_with_mev,
            "pools_with_sandwich": pools_with_sandwich,
            "known_mev_bots": len(self._known_mev_bots),
            "is_running": self._monitor_thread is not None and self._monitor_thread.is_alive(),
        }
