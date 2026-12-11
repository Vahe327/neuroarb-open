"""
NEUROARB Brain ML — Opinion System
Form and maintain opinions about pools, DEXes, routes, and tokens.

Each entity is represented by a 16-dimensional embedding that encodes
trust, profitability, predictability, risk, knowledge, reliability,
speed, and competition signals. Opinions are updated via EMA blending
of a learned neural update with the current embedding.

Thread-safe. All buffers bounded. No Decimal (ML code uses float).
"""

import hashlib
import logging
import os
import sys
import threading
import time
from dataclasses import dataclass, field
from typing import Dict, Optional, Tuple

import numpy as np
import torch
import torch.nn as nn

logger = logging.getLogger("brain_ml")

EMBEDDING_DIM = 16

# Opinion dataclass

VALID_OBJ_TYPES = ("pool", "dex", "route", "token")

EVENT_TYPES = (
    "trade_success",
    "trade_fail",
    "high_slippage",
    "honeypot_detected",
    "competitor_seen",
    "fast_execution",
    "slow_execution",
    "high_profit",
    "low_profit",
    "gas_spike",
)


@dataclass
class Opinion:
    """Decoded opinion about an entity."""
    trust: float = 0.5            # 0-1: how much we trust this entity
    profitability: float = 0.0    # -1 to 1: historical profitability signal
    predictability: float = 0.5   # 0-1: how predictable the entity behaves
    risk: float = 0.5             # 0-1: risk level
    knowledge: float = 0.0        # 0-1: how much data we have
    reliability: float = 0.5      # 0-1: uptime / success rate
    speed: float = 0.5            # 0-1: execution speed quality
    competition: float = 0.5      # 0-1: how competitive this entity is


# Opinion Updater Network

class _OpinionUpdater(nn.Module):
    """
    Small neural net: takes concat(old_embedding[16], event_features[10]) → new_embedding[16].
    Uses Tanh to keep outputs in [-1, 1].
    """

    def __init__(self):
        super().__init__()
        self.network = nn.Sequential(
            nn.Linear(EMBEDDING_DIM + 10, 32),
            nn.Tanh(),
            nn.Linear(32, EMBEDDING_DIM),
            nn.Tanh(),
        )
        # Xavier init
        for m in self.modules():
            if isinstance(m, nn.Linear):
                nn.init.xavier_uniform_(m.weight)
                if m.bias is not None:
                    nn.init.zeros_(m.bias)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        return self.network(x)


# OpinionSystem

class OpinionSystem:
    """
    Maintains 16-dim opinion embeddings for pools, DEXes, routes, and tokens.
    Updates via EMA blending of neural-net-produced deltas.
    """

    def __init__(self, ema_alpha: float = 0.05):
        self._lock = threading.Lock()

        # Entity opinions: obj_type → {address → 16-float ndarray}
        self.pool_opinions: Dict[str, np.ndarray] = {}
        self.dex_opinions: Dict[str, np.ndarray] = {}
        self.route_opinions: Dict[str, np.ndarray] = {}
        self.token_opinions: Dict[str, np.ndarray] = {}

        self._stores = {
            "pool": self.pool_opinions,
            "dex": self.dex_opinions,
            "route": self.route_opinions,
            "token": self.token_opinions,
        }

        # Neural updater
        self.opinion_updater = _OpinionUpdater()
        self.opinion_updater.eval()  # inference mode by default

        # EMA blending: 5% new, 95% old
        self.ema_alpha = ema_alpha

        # Limits to prevent unbounded growth
        self._max_per_store = 50_000

        self._update_count = 0
        self._created_at = time.time()

        logger.info("OpinionSystem initialized (embedding_dim=%d, ema_alpha=%.3f)",
                     EMBEDDING_DIM, self.ema_alpha)

    # Init

    def init_neutral(self, obj_type: str, address: str) -> None:
        """Initialize a neutral opinion for an entity (zeros embedding)."""
        if obj_type not in VALID_OBJ_TYPES:
            return
        with self._lock:
            store = self._stores[obj_type]
            if address not in store and len(store) < self._max_per_store:
                store[address] = np.zeros(EMBEDDING_DIM, dtype=np.float32)

    # Read

    def get_opinion(self, obj_type: str, address: str) -> Opinion:
        """
        Get decoded opinion for an entity.
        New/unknown entities receive a neutral opinion (zeros embedding → defaults).
        """
        if obj_type not in VALID_OBJ_TYPES:
            logger.warning("Unknown obj_type=%s, defaulting to neutral opinion", obj_type)
            return Opinion()

        with self._lock:
            store = self._stores[obj_type]
            embedding = store.get(address)

        if embedding is None:
            return Opinion(knowledge=0.0)

        return self._decode_embedding(embedding)

    def _decode_embedding(self, emb: np.ndarray) -> Opinion:
        """Decode 16-float embedding into Opinion fields."""
        # Dimensions 0-7 map to opinion fields
        # Use sigmoid for [0,1] fields, tanh for [-1,1] fields
        def sigmoid(x: float) -> float:
            return 1.0 / (1.0 + np.exp(-np.clip(x, -10, 10)))

        def tanh(x: float) -> float:
            return float(np.tanh(np.clip(x, -10, 10)))

        return Opinion(
            trust=sigmoid(emb[0]),
            profitability=tanh(emb[1]),
            predictability=sigmoid(emb[2]),
            risk=sigmoid(emb[3]),
            knowledge=sigmoid(emb[4]),
            reliability=sigmoid(emb[5]),
            speed=sigmoid(emb[6]),
            competition=sigmoid(emb[7]),
        )

    # Write

    def update_opinion(self, obj_type: str, address: str, event: dict) -> None:
        """
        Update opinion embedding based on an observed event.

        event dict should contain:
            type: str — one of EVENT_TYPES
            Optional additional fields: profit_usd, slippage_pct, gas_gwei,
            latency_ms, amount_usd, spread_bps, timestamp
        """
        if obj_type not in VALID_OBJ_TYPES:
            logger.warning("update_opinion: unknown obj_type=%s", obj_type)
            return

        event_features = self._encode_event(event)

        with self._lock:
            store = self._stores[obj_type]

            # Get or create embedding
            old_emb = store.get(address)
            if old_emb is None:
                old_emb = np.zeros(EMBEDDING_DIM, dtype=np.float32)

            # Compute new embedding via neural updater
            new_emb = self._compute_update(old_emb, event_features)

            # EMA blend
            blended = (1.0 - self.ema_alpha) * old_emb + self.ema_alpha * new_emb
            blended = np.clip(blended, -1.0, 1.0).astype(np.float32)

            # Evict oldest if store is full (simple: remove a random key)
            if address not in store and len(store) >= self._max_per_store:
                evict_key = next(iter(store))
                del store[evict_key]

            store[address] = blended
            self._update_count += 1

    def _encode_event(self, event: dict) -> np.ndarray:
        """Encode event dict into 10-dim feature vector."""
        features = np.zeros(10, dtype=np.float32)

        event_type = event.get("type", "")

        # One-hot-ish encoding for event type in first 6 dims
        type_map = {
            "trade_success": 0,
            "trade_fail": 1,
            "high_slippage": 2,
            "honeypot_detected": 3,
            "competitor_seen": 4,
            "fast_execution": 5,
        }
        idx = type_map.get(event_type, -1)
        if idx >= 0:
            features[idx] = 1.0

        # Continuous features in dims 6-9
        features[6] = np.clip(event.get("profit_usd", 0.0) / 100.0, -1.0, 1.0)
        features[7] = np.clip(event.get("slippage_pct", 0.0) / 10.0, 0.0, 1.0)
        features[8] = np.clip(event.get("gas_gwei", 0.0) / 500.0, 0.0, 1.0)
        features[9] = np.clip(event.get("latency_ms", 0.0) / 5000.0, 0.0, 1.0)

        return features

    @torch.no_grad()
    def _compute_update(self, old_emb: np.ndarray, event_features: np.ndarray) -> np.ndarray:
        """Run neural updater: concat(old_emb, event) → new_emb."""
        combined = np.concatenate([old_emb, event_features])
        x = torch.from_numpy(combined).unsqueeze(0)
        out = self.opinion_updater(x)
        return out.squeeze(0).numpy()

    # Decision helpers

    def should_trade_in_pool(self, pool_address: str) -> Tuple[bool, str]:
        """
        Decide whether to trade in a pool based on opinion.
        Returns (should_trade, reason).
        """
        opinion = self.get_opinion("pool", pool_address)

        if opinion.trust < 0.2:
            return False, "don't trust pool (trust={:.2f})".format(opinion.trust)

        if opinion.risk > 0.8:
            return False, "too risky (risk={:.2f})".format(opinion.risk)

        if opinion.knowledge < 0.1:
            return False, "not enough data, observing (knowledge={:.2f})".format(opinion.knowledge)

        if opinion.competition > 0.9:
            return False, "too many competitors (competition={:.2f})".format(opinion.competition)

        return True, "ok"

    # Persistence

    def save_opinions(self, path: str) -> None:
        """Save all opinion embeddings to disk as numpy arrays."""
        with self._lock:
            data = {}
            for obj_type, store in self._stores.items():
                if store:
                    addresses = list(store.keys())
                    embeddings = np.array([store[a] for a in addresses], dtype=np.float32)
                    data[f"{obj_type}_addresses"] = addresses
                    data[f"{obj_type}_embeddings"] = embeddings

            # Also save updater weights
            updater_state = {}
            for k, v in self.opinion_updater.state_dict().items():
                updater_state[f"updater_{k}"] = v.cpu().numpy()
            data.update(updater_state)

        os.makedirs(os.path.dirname(path) if os.path.dirname(path) else ".", exist_ok=True)
        np.savez_compressed(path, **data)
        logger.info("Opinions saved to %s (%d total entities)", path, self._total_entities())

    def load_opinions(self, path: str) -> bool:
        """Load opinion embeddings from disk."""
        if not os.path.exists(path) and not os.path.exists(path + ".npz"):
            logger.warning("Opinion file not found: %s", path)
            return False

        try:
            load_path = path if os.path.exists(path) else path + ".npz"
            data = np.load(load_path, allow_pickle=True)

            with self._lock:
                for obj_type in VALID_OBJ_TYPES:
                    addr_key = f"{obj_type}_addresses"
                    emb_key = f"{obj_type}_embeddings"
                    if addr_key in data and emb_key in data:
                        addresses = data[addr_key]
                        embeddings = data[emb_key]
                        store = self._stores[obj_type]
                        store.clear()
                        for i, addr in enumerate(addresses):
                            store[str(addr)] = embeddings[i].astype(np.float32)

                # Restore updater weights
                state_dict = {}
                for k in data.files:
                    if k.startswith("updater_"):
                        param_name = k[len("updater_"):]
                        state_dict[param_name] = torch.from_numpy(data[k].copy())
                if state_dict:
                    self.opinion_updater.load_state_dict(state_dict)

            logger.info("Opinions loaded from %s (%d total entities)", load_path, self._total_entities())
            return True

        except Exception as e:
            logger.error("Failed to load opinions from %s: %s", path, e)
            return False

    # Stats

    def _total_entities(self) -> int:
        return sum(len(s) for s in self._stores.values())

    def memory_usage(self) -> int:
        """Estimated memory usage in bytes."""
        total = 0
        with self._lock:
            for store in self._stores.values():
                # Each embedding: 16 * 4 bytes + dict overhead (~100 bytes per entry)
                total += len(store) * (EMBEDDING_DIM * 4 + 100)
        # Updater params
        total += sum(p.numel() * 4 for p in self.opinion_updater.parameters())
        return total

    def get_stats(self) -> dict:
        """Return summary statistics."""
        with self._lock:
            counts = {k: len(v) for k, v in self._stores.items()}
        return {
            "entity_counts": counts,
            "total_entities": sum(counts.values()),
            "update_count": self._update_count,
            "memory_bytes": self.memory_usage(),
            "ema_alpha": self.ema_alpha,
            "uptime_sec": time.time() - self._created_at,
        }
