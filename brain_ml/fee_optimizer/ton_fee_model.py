"""
NEUROARB Brain ML -- TON Fee Optimizer

TON has NO gas market -- gas is fixed by validators.
But forward_ton_amount matters for multi-hop swaps:
  - Too low  -> tx fails (not enough gas for all message hops)
  - Too high -> overpayment (excess may not always return on v1 contracts)
  - Optimal: minimum forward_amount with >99% success rate

Learns from real transaction outcomes to find the sweet spot per pool.
"""

import logging
import threading
import time
from collections import defaultdict, deque
from typing import Dict, List, Optional, Tuple

import numpy as np
import torch
import torch.nn as nn

logger = logging.getLogger("brain_ml")

# Forward amount bounds in nanotons
DEFAULT_FORWARD: int = 300_000_000      # 0.3 TON
MIN_SAFE_FORWARD: int = 100_000_000     # 0.1 TON
MAX_FORWARD: int = 500_000_000          # 0.5 TON
SAFETY_MARGIN: float = 0.10            # 10% safety margin
RECALC_THRESHOLD: int = 100            # recalc every N observations
SLIDING_WINDOW: int = 50
TARGET_SUCCESS_RATE: float = 0.99

# Feature dimension for the forward predictor
FORWARD_FEATURE_DIM: int = 10

# DEX encoding map
DEX_MAP: Dict[str, int] = {
    "dedust": 0, "stonfi": 1, "stonfi_v2": 2, "megaton": 3,
}

# Swap type encoding map
SWAP_TYPE_MAP: Dict[str, int] = {
    "single": 0, "multi_hop": 1, "jetton_jetton": 2,
    "ton_jetton": 3, "jetton_ton": 4,
}


class _ForwardPredictor(nn.Module):
    """Small MLP that predicts optimal forward_ton_amount."""

    def __init__(self):
        super().__init__()
        self.network = nn.Sequential(
            nn.Linear(FORWARD_FEATURE_DIM, 32),
            nn.ReLU(),
            nn.Linear(32, 16),
            nn.ReLU(),
            nn.Linear(16, 1),
            nn.ReLU(),  # forward_amount is always positive
        )
        for m in self.modules():
            if isinstance(m, nn.Linear):
                nn.init.xavier_uniform_(m.weight)
                if m.bias is not None:
                    nn.init.zeros_(m.bias)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        return self.network(x)


class TonFeeModel:
    """
    Optimizes TON forward_ton_amount for swap transactions.

    Collects success/failure data per (dex, swap_type, pool) and
    uses both heuristic sliding-window analysis and a small neural
    network to predict optimal forward amounts.
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()

        # Neural predictor
        self._model = _ForwardPredictor()
        self._optimizer = torch.optim.Adam(self._model.parameters(), lr=0.001)

        # Statistics per (dex, swap_type)
        # Values: {successful_forwards: list, failed_forwards: list, gas_costs: list}
        self._fee_stats: Dict[Tuple[str, str], Dict[str, deque]] = defaultdict(
            lambda: {
                "successful_forwards": deque(maxlen=500),
                "failed_forwards": deque(maxlen=500),
                "gas_costs": deque(maxlen=500),
            }
        )

        # Optimal forward per pool address (nanotons)
        self._optimal_forward: Dict[str, int] = {}

        # Observation counter per pool for recalc trigger
        self._obs_count: Dict[str, int] = defaultdict(int)

        # Training buffer (bounded)
        self._train_buffer: deque = deque(maxlen=5000)

        self._created_at = time.time()
        self._predict_count: int = 0
        self._learn_count: int = 0

        logger.info("TonFeeModel initialized (default_forward=%d nanoton)", DEFAULT_FORWARD)

    def predict_optimal_forward(
        self,
        dex: str,
        swap_type: str,
        token_pair: Tuple[str, str],
        amount: float,
    ) -> int:
        """
        Predict optimal forward_ton_amount in nanotons.

        Args:
            dex: DEX name (dedust, stonfi, etc.)
            swap_type: Type of swap (single, multi_hop, etc.)
            token_pair: (token_a_address, token_b_address)
            amount: Swap amount in TON (or USD equivalent)

        Returns:
            Optimal forward_ton_amount in nanotons
        """
        features = self._build_features(dex, swap_type, token_pair, amount)

        with self._lock:
            self._predict_count += 1

            # Check if we have a heuristic optimal for this pool
            pool_key = f"{dex}:{token_pair[0]}:{token_pair[1]}"
            heuristic_val = self._optimal_forward.get(pool_key)

            # Neural prediction
            self._model.eval()
            with torch.no_grad():
                x = torch.from_numpy(features).unsqueeze(0)
                raw = self._model(x).item()

            # Scale: model outputs normalized value, scale to nanotons
            nn_prediction = int(raw * MAX_FORWARD)

        # Combine heuristic and neural prediction
        if heuristic_val is not None:
            # Weighted average: 70% heuristic (more reliable), 30% neural
            prediction = int(0.7 * heuristic_val + 0.3 * nn_prediction)
        else:
            prediction = nn_prediction if nn_prediction > MIN_SAFE_FORWARD else DEFAULT_FORWARD

        # Add safety margin
        prediction = int(prediction * (1.0 + SAFETY_MARGIN))

        # Clamp to safe range
        prediction = max(MIN_SAFE_FORWARD, min(prediction, MAX_FORWARD))

        logger.debug(
            "TonFeeModel: predict forward=%d nanoton for dex=%s type=%s amount=%.2f",
            prediction, dex, swap_type, amount,
        )
        return prediction

    def learn_from_tx(self, tx_data: dict) -> None:
        """
        Learn from a completed TON transaction.

        tx_data keys:
            dex: str, swap_type: str, forward_amount: int (nanotons),
            success: bool, actual_gas: int (nanotons), pool_address: str
        """
        dex = tx_data.get("dex", "unknown")
        swap_type = tx_data.get("swap_type", "single")
        forward_amount = tx_data.get("forward_amount", 0)
        success = tx_data.get("success", False)
        actual_gas = tx_data.get("actual_gas", 0)
        pool_address = tx_data.get("pool_address", "")

        if forward_amount <= 0:
            logger.warning("TonFeeModel: learn_from_tx with forward_amount=%d, skipping", forward_amount)
            return

        key = (dex, swap_type)

        with self._lock:
            self._learn_count += 1
            stats = self._fee_stats[key]

            if success:
                stats["successful_forwards"].append(forward_amount)
                if actual_gas > 0:
                    stats["gas_costs"].append(actual_gas)
            else:
                stats["failed_forwards"].append(forward_amount)

            # Add to neural training buffer
            features = self._build_features(
                dex, swap_type, ("", ""), forward_amount / 1e9,
            )
            target = 1.0 if success else 0.0
            self._train_buffer.append((features, forward_amount, target))

            # Track observations per pool
            if pool_address:
                self._obs_count[pool_address] += 1
                if self._obs_count[pool_address] % RECALC_THRESHOLD == 0:
                    pool_key = f"{dex}:{pool_address}"
                    self._recalc_optimal(pool_key, stats)

        logger.debug(
            "TonFeeModel: learned tx dex=%s success=%s forward=%d gas=%d",
            dex, success, forward_amount, actual_gas,
        )

    def _recalc_optimal(self, pool: str, stats: Dict[str, deque]) -> None:
        """
        Recalculate optimal forward amount for a pool using sliding window.
        Must be called with self._lock held.

        Algorithm: sort all observed forwards by amount, slide a window of
        SLIDING_WINDOW observations, find minimum amount with >=99% success.
        """
        successes = list(stats["successful_forwards"])
        failures = list(stats["failed_forwards"])

        if len(successes) < SLIDING_WINDOW:
            return

        # Build sorted list of (forward_amount, success_bool)
        observations: List[Tuple[int, bool]] = []
        for fwd in successes:
            observations.append((fwd, True))
        for fwd in failures:
            observations.append((fwd, False))

        observations.sort(key=lambda x: x[0])

        if len(observations) < SLIDING_WINDOW:
            return

        best_forward: Optional[int] = None

        for i in range(len(observations) - SLIDING_WINDOW + 1):
            window = observations[i:i + SLIDING_WINDOW]
            success_count = sum(1 for _, s in window if s)
            success_rate = success_count / len(window)

            if success_rate >= TARGET_SUCCESS_RATE:
                # The minimum forward in this window that achieves target
                min_successful = min(fwd for fwd, s in window if s)
                if best_forward is None or min_successful < best_forward:
                    best_forward = min_successful
                break  # First window that meets threshold (lowest amounts)

        if best_forward is not None:
            # Add safety margin
            optimal = int(best_forward * (1.0 + SAFETY_MARGIN))
            optimal = max(MIN_SAFE_FORWARD, min(optimal, MAX_FORWARD))
            self._optimal_forward[pool] = optimal

            logger.info(
                "TonFeeModel: recalculated optimal for %s = %d nanoton "
                "(from %d observations)",
                pool, optimal, len(observations),
            )

    def train_step(self) -> Optional[float]:
        """
        Train the neural forward predictor on accumulated data.
        Returns loss or None if insufficient data.
        """
        with self._lock:
            if len(self._train_buffer) < 32:
                return None

            # Sample batch
            indices = np.random.choice(len(self._train_buffer), size=min(32, len(self._train_buffer)), replace=False)
            batch = [self._train_buffer[i] for i in indices]

        features = np.stack([b[0] for b in batch])
        # Target: normalized forward amount for successful txs
        targets = np.array(
            [b[1] / MAX_FORWARD if b[2] > 0.5 else 0.0 for b in batch],
            dtype=np.float32,
        )

        with self._lock:
            self._model.train()
            x = torch.from_numpy(features)
            y = torch.from_numpy(targets).unsqueeze(1)

            self._optimizer.zero_grad()
            pred = self._model(x)
            loss = nn.functional.mse_loss(pred, y)
            loss.backward()
            torch.nn.utils.clip_grad_norm_(self._model.parameters(), max_norm=1.0)
            self._optimizer.step()

            loss_val = loss.item()

        logger.debug("TonFeeModel: train_step loss=%.6f", loss_val)
        return loss_val

    def _build_features(
        self,
        dex: str,
        swap_type: str,
        token_pair: Tuple[str, str],
        amount: float,
    ) -> np.ndarray:
        """Build 10-dimensional feature vector."""
        dex_encoded = DEX_MAP.get(dex.lower(), len(DEX_MAP)) / max(len(DEX_MAP), 1)
        swap_encoded = SWAP_TYPE_MAP.get(swap_type.lower(), len(SWAP_TYPE_MAP)) / max(len(SWAP_TYPE_MAP), 1)

        # Number of hops estimate
        num_hops = 2.0 if swap_type in ("multi_hop", "jetton_jetton") else 1.0

        # Amount in log scale
        amount_log = float(np.log1p(max(amount, 0.0)))

        # Token pair hash features (2 dims)
        pair_str = f"{token_pair[0]}:{token_pair[1]}"
        pair_hash = hash(pair_str) & 0xFFFFFFFF
        pair_f1 = (pair_hash & 0xFFFF) / 65535.0
        pair_f2 = ((pair_hash >> 16) & 0xFFFF) / 65535.0

        # Historical success rate for this dex/type
        key = (dex, swap_type)
        with self._lock:
            stats = self._fee_stats.get(key)
        if stats is not None:
            total = len(stats["successful_forwards"]) + len(stats["failed_forwards"])
            success_rate = len(stats["successful_forwards"]) / max(total, 1)
            avg_gas = float(np.mean(list(stats["gas_costs"]))) / 1e9 if stats["gas_costs"] else 0.0
        else:
            success_rate = 0.5
            avg_gas = 0.0

        features = np.array([
            dex_encoded,                        # 0: dex
            swap_encoded,                       # 1: swap type
            num_hops / 3.0,                     # 2: num hops normalized
            min(amount_log / 10.0, 1.0),        # 3: amount log normalized
            pair_f1,                            # 4: token pair hash 1
            pair_f2,                            # 5: token pair hash 2
            success_rate,                       # 6: historical success rate
            min(avg_gas / 0.5, 1.0),            # 7: avg gas cost (TON) norm
            min(len(self._optimal_forward) / 100.0, 1.0),  # 8: known pools density
            float(time.time() % 86400) / 86400.0,           # 9: time of day
        ], dtype=np.float32)

        return features

    def get_stats(self) -> dict:
        """Return model statistics."""
        with self._lock:
            known_pools = len(self._optimal_forward)
            optimal_values = list(self._optimal_forward.values())
            avg_optimal = float(np.mean(optimal_values)) if optimal_values else float(DEFAULT_FORWARD)

            total_success = sum(
                len(s["successful_forwards"]) for s in self._fee_stats.values()
            )
            total_fail = sum(
                len(s["failed_forwards"]) for s in self._fee_stats.values()
            )

            return {
                "name": "ton_fee_model",
                "known_pools": known_pools,
                "avg_optimal_nanoton": avg_optimal,
                "default_forward_nanoton": DEFAULT_FORWARD,
                "total_successful_txs": total_success,
                "total_failed_txs": total_fail,
                "overall_success_rate": total_success / max(total_success + total_fail, 1),
                "train_buffer_size": len(self._train_buffer),
                "predict_count": self._predict_count,
                "learn_count": self._learn_count,
                "dex_types_tracked": len(self._fee_stats),
                "uptime_sec": time.time() - self._created_at,
            }
