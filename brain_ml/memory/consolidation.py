"""
NEUROARB Brain ML V2 -- Memory Consolidation

Transfers knowledge from short-term (RAM) to mid-term (PostgreSQL)
to long-term (ClickHouse), analogous to sleep consolidation in
biological brains: compress, aggregate, and archive.

PostgreSQL and ClickHouse are OPTIONAL.  When unavailable the system
logs aggregates and continues normally -- knowledge still lives in
model weights.

Thread-safe.  All timers managed via a single daemon thread.
"""

import logging
import math
import os
import threading
import time
from collections import defaultdict
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml")

# Optional DB drivers

try:
    import psycopg2
    HAS_POSTGRES = True
except ImportError:
    HAS_POSTGRES = False

try:
    from clickhouse_driver import Client as CHClient
    HAS_CLICKHOUSE = True
except ImportError:
    HAS_CLICKHOUSE = False


class MemoryConsolidation:
    """
    Background consolidation engine.

    Timers
    ------
    * Hourly  -- aggregate swaps by (pool, chain, dex, hour) into
      PostgreSQL ``swap_stats_hourly`` and ``pool_health_hourly``.
    * Daily   -- roll PostgreSQL hourly rows into ClickHouse
      ``pool_patterns_daily`` and prune old PG rows.
    * Weekly  -- save model checkpoints and rotate old ones.
    """

    def __init__(
        self,
        short_term,  # ShortTermMemory instance
        postgres_url: Optional[str] = None,
        clickhouse_url: Optional[str] = None,
    ) -> None:
        self.short_term = short_term
        self.postgres_url: Optional[str] = postgres_url
        self.clickhouse_url: Optional[str] = clickhouse_url

        self.hourly_buffer: list = []
        self.last_hourly: float = time.time()
        self.last_daily: float = time.time()
        self.last_weekly: float = time.time()

        self._lock = threading.Lock()
        self._running = False
        self._thread: Optional[threading.Thread] = None

        self.stats: Dict[str, int] = {
            "hourly_runs": 0,
            "daily_runs": 0,
            "weekly_runs": 0,
            "hourly_pools_processed": 0,
            "hourly_swaps_processed": 0,
            "daily_patterns_archived": 0,
        }

        pg_status = "available" if (HAS_POSTGRES and postgres_url) else "unavailable"
        ch_status = "available" if (HAS_CLICKHOUSE and clickhouse_url) else "unavailable"
        logger.info(
            "MemoryConsolidation initialized (postgres=%s, clickhouse=%s)",
            pg_status, ch_status,
        )

    #  HOURLY CONSOLIDATION

    def hourly_consolidation(self) -> None:
        """
        Aggregate all swaps in short-term memory by
        (pool_address, chain, dex, hour_bucket) and push to PostgreSQL.
        """
        start = time.time()

        swaps = self.short_term.get_all()
        if not swaps:
            logger.debug("Hourly consolidation: no swaps to process")
            self.last_hourly = time.time()
            return

        # Group by (pool, chain, dex, hour_bucket)
        groups: Dict[tuple, list] = defaultdict(list)
        for swap in swaps:
            hour_bucket = int(swap.timestamp // 3600) * 3600
            key = (swap.pool_address, swap.chain, swap.dex, hour_bucket)
            groups[key].append(swap)

        pool_count = 0
        swap_count = len(swaps)
        rows: List[dict] = []
        health_rows: List[dict] = []

        for (pool_address, chain, dex, hour_bucket), group in groups.items():
            pool_count += 1
            n = len(group)

            total_volume = sum(s.amount_in_usd for s in group)
            avg_slippage = sum(abs(s.slippage_bps) for s in group) / n
            avg_gas = sum(s.gas_cost_usd for s in group) / n
            tx_hashes = set(s.tx_hash for s in group if s.tx_hash)
            bot_count = sum(1 for s in group if s.is_bot)
            amounts = [s.amount_in_usd for s in group]
            max_single = max(amounts) if amounts else 0.0
            avg_swap = total_volume / n if n > 0 else 0.0
            failed = sum(1 for s in group if not s.success)

            row = {
                "pool_address": pool_address,
                "chain": chain,
                "dex": dex,
                "hour_bucket": hour_bucket,
                "swap_count": n,
                "total_volume_usd": total_volume,
                "avg_slippage_bps": avg_slippage,
                "avg_gas_usd": avg_gas,
                "unique_traders": len(tx_hashes),
                "bot_ratio": bot_count / n if n > 0 else 0.0,
                "max_single_swap_usd": max_single,
                "avg_swap_usd": avg_swap,
            }
            rows.append(row)

            # Pool health
            reserves = [s.pool_reserves_usd for s in group if s.pool_reserves_usd > 0]
            avg_reserves = sum(reserves) / len(reserves) if reserves else 0.0
            liquidity_change = 0.0
            if len(reserves) >= 2:
                first_half = sum(reserves[: len(reserves) // 2]) / max(len(reserves) // 2, 1)
                second_half = sum(reserves[len(reserves) // 2:]) / max(len(reserves) - len(reserves) // 2, 1)
                if first_half > 0:
                    liquidity_change = (second_half - first_half) / first_half * 100.0

            # Health score: simple heuristic [0, 1]
            health = 1.0
            if avg_slippage > 100:
                health -= 0.3
            if bot_count / n > 0.5 if n > 0 else False:
                health -= 0.2
            if failed / n > 0.1 if n > 0 else False:
                health -= 0.3
            health = max(0.0, min(1.0, health))

            health_rows.append({
                "pool_address": pool_address,
                "chain": chain,
                "hour_bucket": hour_bucket,
                "health_score": health,
                "reserves_usd": avg_reserves,
                "liquidity_change_pct": liquidity_change,
                "failed_tx_count": failed,
            })

        # Persist to PostgreSQL if available
        if HAS_POSTGRES and self.postgres_url:
            self._write_hourly_postgres(rows, health_rows)
        else:
            logger.info(
                "Hourly consolidation (no PG): %d pools, %d swaps, "
                "total_volume=$%.2f",
                pool_count,
                swap_count,
                sum(r["total_volume_usd"] for r in rows),
            )

        elapsed = time.time() - start
        with self._lock:
            self.stats["hourly_runs"] += 1
            self.stats["hourly_pools_processed"] += pool_count
            self.stats["hourly_swaps_processed"] += swap_count
        self.last_hourly = time.time()

        logger.info(
            "Hourly consolidation: %d pools, %d swap records in %.1fms",
            pool_count, swap_count, elapsed * 1000,
        )

    def _write_hourly_postgres(self, rows: List[dict], health_rows: List[dict]) -> None:
        """INSERT aggregated rows into PostgreSQL."""
        conn = None
        try:
            conn = psycopg2.connect(self.postgres_url)
            cur = conn.cursor()

            for r in rows:
                cur.execute(
                    """INSERT INTO swap_stats_hourly
                       (pool_address, chain, dex, hour_bucket,
                        swap_count, total_volume_usd, avg_slippage_bps,
                        avg_gas_usd, unique_traders, bot_ratio,
                        max_single_swap_usd, avg_swap_usd)
                       VALUES (%s,%s,%s,to_timestamp(%s),%s,%s,%s,%s,%s,%s,%s,%s)
                       ON CONFLICT (pool_address, hour_bucket) DO UPDATE SET
                        swap_count = EXCLUDED.swap_count,
                        total_volume_usd = EXCLUDED.total_volume_usd,
                        avg_slippage_bps = EXCLUDED.avg_slippage_bps,
                        avg_gas_usd = EXCLUDED.avg_gas_usd,
                        unique_traders = EXCLUDED.unique_traders,
                        bot_ratio = EXCLUDED.bot_ratio,
                        max_single_swap_usd = EXCLUDED.max_single_swap_usd,
                        avg_swap_usd = EXCLUDED.avg_swap_usd
                    """,
                    (
                        r["pool_address"], r["chain"], r["dex"], r["hour_bucket"],
                        r["swap_count"], r["total_volume_usd"], r["avg_slippage_bps"],
                        r["avg_gas_usd"], r["unique_traders"], r["bot_ratio"],
                        r["max_single_swap_usd"], r["avg_swap_usd"],
                    ),
                )

            for h in health_rows:
                cur.execute(
                    """INSERT INTO pool_health_hourly
                       (pool_address, chain, hour_bucket,
                        health_score, reserves_usd, liquidity_change_pct,
                        failed_tx_count)
                       VALUES (%s,%s,to_timestamp(%s),%s,%s,%s,%s)
                       ON CONFLICT (pool_address, hour_bucket) DO UPDATE SET
                        health_score = EXCLUDED.health_score,
                        reserves_usd = EXCLUDED.reserves_usd,
                        liquidity_change_pct = EXCLUDED.liquidity_change_pct,
                        failed_tx_count = EXCLUDED.failed_tx_count
                    """,
                    (
                        h["pool_address"], h["chain"], h["hour_bucket"],
                        h["health_score"], h["reserves_usd"],
                        h["liquidity_change_pct"], h["failed_tx_count"],
                    ),
                )

            conn.commit()
            logger.debug("Wrote %d swap_stats + %d pool_health rows to PG",
                         len(rows), len(health_rows))

        except Exception as e:
            logger.error("PostgreSQL hourly write failed: %s", e)
            if conn:
                try:
                    conn.rollback()
                except Exception:
                    pass
        finally:
            if conn:
                try:
                    conn.close()
                except Exception:
                    pass

    #  DAILY CONSOLIDATION

    def daily_consolidation(self) -> None:
        """
        Aggregate yesterday's PostgreSQL hourly stats into ClickHouse
        daily patterns, then prune old PG rows (> 7 days).
        """
        if not (HAS_POSTGRES and self.postgres_url):
            logger.info("Daily consolidation skipped: PostgreSQL unavailable")
            self.last_daily = time.time()
            return

        if not (HAS_CLICKHOUSE and self.clickhouse_url):
            logger.info("Daily consolidation skipped: ClickHouse unavailable")
            self.last_daily = time.time()
            return

        start = time.time()
        yesterday_start = int((time.time() // 86400) - 1) * 86400
        yesterday_end = yesterday_start + 86400
        patterns_count = 0

        conn = None
        ch_client = None
        try:
            conn = psycopg2.connect(self.postgres_url)
            cur = conn.cursor()

            # Fetch yesterday's hourly stats grouped by pool
            cur.execute(
                """SELECT pool_address, chain, dex,
                          EXTRACT(HOUR FROM hour_bucket) as hour,
                          swap_count, total_volume_usd, bot_ratio
                   FROM swap_stats_hourly
                   WHERE hour_bucket >= to_timestamp(%s)
                     AND hour_bucket < to_timestamp(%s)
                   ORDER BY pool_address, hour
                """,
                (yesterday_start, yesterday_end),
            )
            rows = cur.fetchall()

            if not rows:
                logger.info("Daily consolidation: no hourly data for yesterday")
                self.last_daily = time.time()
                return

            # Group by pool
            pool_data: Dict[str, list] = defaultdict(list)
            pool_meta: Dict[str, tuple] = {}
            for pool_addr, chain, dex, hour, sc, vol, br in rows:
                pool_data[pool_addr].append({
                    "hour": int(hour),
                    "swap_count": sc,
                    "volume_usd": float(vol),
                    "bot_ratio": float(br),
                })
                pool_meta[pool_addr] = (chain, dex)

            # Compute daily patterns
            ch_client = CHClient.from_url(self.clickhouse_url)
            ch_rows = []

            for pool_addr, hourly_entries in pool_data.items():
                chain, dex = pool_meta[pool_addr]

                volumes = {e["hour"]: e["volume_usd"] for e in hourly_entries}
                counts = {e["hour"]: e["swap_count"] for e in hourly_entries}
                bot_ratios = [e["bot_ratio"] for e in hourly_entries]

                peak_hour = max(volumes, key=volumes.get) if volumes else 0
                dead_hours = [h for h in range(24) if h not in volumes]
                total_volume = sum(volumes.values())
                total_swaps = sum(counts.values())
                avg_bot_ratio = sum(bot_ratios) / len(bot_ratios) if bot_ratios else 0.0

                ch_rows.append({
                    "date": yesterday_start,
                    "pool_address": pool_addr,
                    "chain": chain,
                    "dex": dex,
                    "peak_hour": peak_hour,
                    "dead_hours_count": len(dead_hours),
                    "total_volume_usd": total_volume,
                    "total_swaps": total_swaps,
                    "avg_bot_ratio": avg_bot_ratio,
                })
                patterns_count += 1

            # Insert into ClickHouse
            if ch_rows:
                ch_client.execute(
                    """INSERT INTO pool_patterns_daily
                       (date, pool_address, chain, dex, peak_hour,
                        dead_hours_count, total_volume_usd, total_swaps,
                        avg_bot_ratio)
                       VALUES""",
                    [
                        (
                            r["date"], r["pool_address"], r["chain"], r["dex"],
                            r["peak_hour"], r["dead_hours_count"],
                            r["total_volume_usd"], r["total_swaps"],
                            r["avg_bot_ratio"],
                        )
                        for r in ch_rows
                    ],
                )

            # Prune PostgreSQL rows older than 7 days
            cutoff = time.time() - 7 * 86400
            cur.execute(
                "DELETE FROM swap_stats_hourly WHERE hour_bucket < to_timestamp(%s)",
                (cutoff,),
            )
            cur.execute(
                "DELETE FROM pool_health_hourly WHERE hour_bucket < to_timestamp(%s)",
                (cutoff,),
            )
            conn.commit()

        except Exception as e:
            logger.error("Daily consolidation failed: %s", e)
            if conn:
                try:
                    conn.rollback()
                except Exception:
                    pass
        finally:
            if conn:
                try:
                    conn.close()
                except Exception:
                    pass

        elapsed = time.time() - start
        with self._lock:
            self.stats["daily_runs"] += 1
            self.stats["daily_patterns_archived"] += patterns_count
        self.last_daily = time.time()

        logger.info(
            "Daily consolidation: %d pool patterns archived in %.1fms",
            patterns_count, elapsed * 1000,
        )

    #  WEEKLY CHECKPOINT

    def weekly_checkpoint(self, models: dict, checkpoint_dir: str) -> None:
        """
        Save model state_dicts as weekly checkpoints.
        Keep only the last 4 weekly checkpoints.
        """
        try:
            import torch
        except ImportError:
            logger.warning("Weekly checkpoint skipped: torch not available")
            return

        os.makedirs(checkpoint_dir, exist_ok=True)
        timestamp = int(time.time())
        saved = 0

        for name, model in models.items():
            try:
                path = os.path.join(
                    checkpoint_dir, f"{name}_weekly_{timestamp}.pt"
                )
                if hasattr(model, "state_dict"):
                    torch.save(model.state_dict(), path)
                elif hasattr(model, "net") and hasattr(model.net, "state_dict"):
                    torch.save(model.net.state_dict(), path)
                else:
                    logger.warning("Model %s has no state_dict, skipping", name)
                    continue
                saved += 1
            except Exception as e:
                logger.error("Failed to save checkpoint for %s: %s", name, e)

        # Rotate: keep only last 4 checkpoints per model
        for name in models:
            pattern_prefix = f"{name}_weekly_"
            try:
                existing = sorted(
                    f for f in os.listdir(checkpoint_dir)
                    if f.startswith(pattern_prefix) and f.endswith(".pt")
                )
                while len(existing) > 4:
                    old = existing.pop(0)
                    old_path = os.path.join(checkpoint_dir, old)
                    os.remove(old_path)
                    logger.debug("Removed old checkpoint: %s", old_path)
            except Exception as e:
                logger.error("Failed to rotate checkpoints for %s: %s", name, e)

        with self._lock:
            self.stats["weekly_runs"] += 1
        self.last_weekly = time.time()

        logger.info("Weekly checkpoint: %d models saved to %s", saved, checkpoint_dir)

    #  BACKGROUND LOOP

    def start(self) -> None:
        """Start the background consolidation loop."""
        if self._running:
            logger.warning("MemoryConsolidation already running")
            return
        self._running = True
        self._thread = threading.Thread(
            target=self._run_loop, daemon=True, name="brain-consolidation"
        )
        self._thread.start()
        logger.info("MemoryConsolidation background loop started")

    def stop(self) -> None:
        """Signal the background loop to stop."""
        self._running = False
        if self._thread and self._thread.is_alive():
            self._thread.join(timeout=10.0)
        logger.info("MemoryConsolidation stopped")

    def _run_loop(self) -> None:
        """Background thread: periodically run consolidation passes."""
        logger.info("Consolidation loop running")
        while self._running:
            try:
                now = time.time()

                if now - self.last_hourly >= 3600:
                    self.hourly_consolidation()

                if now - self.last_daily >= 86400:
                    self.daily_consolidation()

            except Exception as e:
                logger.error("Consolidation loop error: %s", e)

            # Sleep 60 seconds between checks, but wake up if stopped
            for _ in range(60):
                if not self._running:
                    break
                time.sleep(1.0)

        logger.info("Consolidation loop exited")

    #  STATS

    def get_stats(self) -> dict:
        """Return consolidation statistics."""
        with self._lock:
            stats_copy = dict(self.stats)
        stats_copy["last_hourly_ago_sec"] = round(time.time() - self.last_hourly, 1)
        stats_copy["last_daily_ago_sec"] = round(time.time() - self.last_daily, 1)
        stats_copy["last_weekly_ago_sec"] = round(time.time() - self.last_weekly, 1)
        stats_copy["postgres_available"] = bool(HAS_POSTGRES and self.postgres_url)
        stats_copy["clickhouse_available"] = bool(HAS_CLICKHOUSE and self.clickhouse_url)
        stats_copy["running"] = self._running
        return stats_copy
