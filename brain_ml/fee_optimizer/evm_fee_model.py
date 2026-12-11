"""
NEUROARB Brain ML -- EVM Fee Optimizer

EVM chains have a gas market: higher priority_fee -> earlier block inclusion.
This model optimizes the priority fee to maximize expected value (EV):
    EV = inclusion_probability * max(net_profit, 0)

For each opportunity, it evaluates a range of priority fees and picks
the one that maximizes EV given the predicted base fee and inclusion
probability at each fee level.
"""

import logging
import threading
import time
from collections import deque
from dataclasses import dataclass
from typing import Dict, List, Optional

import numpy as np
import torch
import torch.nn as nn

logger = logging.getLogger("brain_ml")

# Feature dimensions
BASE_FEE_FEATURE_DIM: int = 10
PRIORITY_FEATURE_DIM: int = 15
INCLUSION_FEATURE_DIM: int = 10

# Chain-specific priority fee ranges (gwei)
CHAIN_FEE_RANGES: Dict[str, List[float]] = {
    "arbitrum": [0.0, 0.01, 0.05, 0.1, 0.5, 1.0],
    "optimism": [0.0, 0.001, 0.01, 0.05, 0.1, 0.5],
    "base": [0.0, 0.001, 0.01, 0.05, 0.1, 0.5],
    "bsc": [3.0, 4.0, 5.0, 6.0, 7.0, 8.0, 10.0],
    "polygon": [25.0, 30.0, 35.0, 40.0, 50.0, 75.0, 100.0],
    "avalanche": [25.0, 30.0, 35.0, 40.0, 50.0, 75.0],
    "ethereum": [0.5, 1.0, 1.5, 2.0, 3.0, 5.0, 10.0],
    "sonic": [0.0, 0.01, 0.1, 0.5, 1.0],
    "linea": [0.0, 0.01, 0.05, 0.1, 0.5],
    "scroll": [0.0, 0.01, 0.05, 0.1, 0.5],
    "blast": [0.0, 0.01, 0.05, 0.1, 0.5],
}

# Default fee range for unknown chains
DEFAULT_FEE_RANGE: List[float] = [0.0, 0.1, 0.5, 1.0, 2.0, 5.0]

# Default gas units for swap types
DEFAULT_GAS_UNITS: Dict[str, int] = {
    "two_leg": 250_000,
    "triangular": 450_000,
    "cross_chain": 350_000,
}


@dataclass
class FeeDecision:
    """Result of fee optimization for an opportunity."""
    chain: str
    base_fee: float                 # predicted base fee (gwei)
    priority_fee: float             # recommended priority fee (gwei)
    total_gas_price: float          # base + priority (gwei)
    estimated_gas_cost_usd: float   # total cost in USD
    inclusion_probability: float    # P(included in next block)
    expected_value: float           # EV = P(inclusion) * max(net_profit, 0)
    profitable: bool                # is EV > 0?
    recommendation: str             # human-readable recommendation


class _BaseFeePredictor(nn.Module):
    """Predicts next block's base fee from recent block stats."""

    def __init__(self):
        super().__init__()
        self.network = nn.Sequential(
            nn.Linear(BASE_FEE_FEATURE_DIM, 32),
            nn.ReLU(),
            nn.Linear(32, 1),
        )
        for m in self.modules():
            if isinstance(m, nn.Linear):
                nn.init.xavier_uniform_(m.weight)
                if m.bias is not None:
                    nn.init.zeros_(m.bias)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        return self.network(x)


class _PriorityPredictor(nn.Module):
    """Predicts optimal priority fee given opportunity context."""

    def __init__(self):
        super().__init__()
        self.network = nn.Sequential(
            nn.Linear(PRIORITY_FEATURE_DIM, 64),
            nn.ReLU(),
            nn.Linear(64, 32),
            nn.ReLU(),
            nn.Linear(32, 1),
            nn.ReLU(),  # priority fee is non-negative
        )
        for m in self.modules():
            if isinstance(m, nn.Linear):
                nn.init.xavier_uniform_(m.weight)
                if m.bias is not None:
                    nn.init.zeros_(m.bias)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        return self.network(x)


class _InclusionPredictor(nn.Module):
    """Predicts probability of block inclusion at a given gas price."""

    def __init__(self):
        super().__init__()
        self.network = nn.Sequential(
            nn.Linear(INCLUSION_FEATURE_DIM, 32),
            nn.ReLU(),
            nn.Linear(32, 1),
            nn.Sigmoid(),
        )
        for m in self.modules():
            if isinstance(m, nn.Linear):
                nn.init.xavier_uniform_(m.weight)
                if m.bias is not None:
                    nn.init.zeros_(m.bias)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        return self.network(x)


class EvmFeeModel:
    """
    Optimizes EVM gas price (priority fee) for maximum net profit.

    Three sub-models:
    1. base_fee_predictor: predicts next block base fee
    2. priority_predictor: suggests optimal priority fee
    3. inclusion_probability: P(tx included | gas_price)
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()

        self._base_fee_predictor = _BaseFeePredictor()
        self._priority_predictor = _PriorityPredictor()
        self._inclusion_predictor = _InclusionPredictor()

        self._base_fee_optimizer = torch.optim.Adam(
            self._base_fee_predictor.parameters(), lr=0.001,
        )
        self._priority_optimizer = torch.optim.Adam(
            self._priority_predictor.parameters(), lr=0.001,
        )
        self._inclusion_optimizer = torch.optim.Adam(
            self._inclusion_predictor.parameters(), lr=0.001,
        )

        # Recent block gas statistics per chain
        self._block_gas_stats: Dict[str, deque] = {}

        # Training buffers (bounded)
        self._base_fee_buffer: deque = deque(maxlen=5000)
        self._inclusion_buffer: deque = deque(maxlen=5000)

        self._created_at = time.time()
        self._predict_count: int = 0
        self._learn_count: int = 0

        logger.info("EvmFeeModel initialized")

    def calculate_optimal_fee(
        self,
        chain: str,
        opportunity: dict,
    ) -> FeeDecision:
        """
        Calculate the optimal fee for an arbitrage opportunity.

        opportunity keys:
            gross_profit_usd: float, estimated_gas_units: int,
            native_token_price_usd: float, opp_type: str,
            spread_pct: float, liquidity_usd: float

        Returns:
            FeeDecision with the optimal fee parameters
        """
        gross_profit = opportunity.get("gross_profit_usd", 0.0)
        gas_units = opportunity.get(
            "estimated_gas_units",
            DEFAULT_GAS_UNITS.get(opportunity.get("opp_type", "two_leg"), 250_000),
        )
        native_price = opportunity.get("native_token_price_usd", 1.0)

        # Step 1: Predict base fee
        predicted_base = self._predict_base_fee(chain)

        # Step 2: Evaluate each priority fee level
        fee_range = self.get_fee_range(chain)
        best_ev = -1.0
        best_decision: Optional[FeeDecision] = None

        for priority in fee_range:
            total_gas_price = predicted_base + priority
            # Gas cost: gas_price (gwei) * gas_units * 1e-9 * native_price
            gas_cost_usd = total_gas_price * gas_units * 1e-9 * native_price

            # Predict inclusion probability
            inclusion_prob = self._predict_inclusion(chain, total_gas_price, predicted_base)

            # Net profit
            net_profit = gross_profit - gas_cost_usd

            # Expected value: P(inclusion) * max(net_profit, 0)
            ev = inclusion_prob * max(net_profit, 0.0)

            if ev > best_ev:
                best_ev = ev
                profitable = net_profit > 0.0 and inclusion_prob > 0.3
                if profitable:
                    rec = "EXECUTE"
                elif net_profit > 0.0:
                    rec = "LOW_INCLUSION"
                else:
                    rec = "UNPROFITABLE"

                best_decision = FeeDecision(
                    chain=chain,
                    base_fee=predicted_base,
                    priority_fee=priority,
                    total_gas_price=total_gas_price,
                    estimated_gas_cost_usd=gas_cost_usd,
                    inclusion_probability=inclusion_prob,
                    expected_value=ev,
                    profitable=profitable,
                    recommendation=rec,
                )

        if best_decision is None:
            # Fallback: use median of fee range
            median_priority = fee_range[len(fee_range) // 2] if fee_range else 1.0
            total = predicted_base + median_priority
            gas_cost = total * gas_units * 1e-9 * native_price
            best_decision = FeeDecision(
                chain=chain,
                base_fee=predicted_base,
                priority_fee=median_priority,
                total_gas_price=total,
                estimated_gas_cost_usd=gas_cost,
                inclusion_probability=0.5,
                expected_value=0.0,
                profitable=False,
                recommendation="NO_DATA",
            )

        with self._lock:
            self._predict_count += 1

        logger.debug(
            "EvmFeeModel: chain=%s base=%.2f priority=%.2f EV=%.4f rec=%s",
            chain, best_decision.base_fee, best_decision.priority_fee,
            best_decision.expected_value, best_decision.recommendation,
        )
        return best_decision

    def learn_from_block(self, block_data: dict) -> None:
        """
        Learn from block data to improve base fee and inclusion predictions.

        block_data keys:
            chain: str, base_fee: float (gwei), block_number: int,
            transactions: list[dict] with gas_price (gwei) and included (bool)
        """
        chain = block_data.get("chain", "unknown")
        base_fee = block_data.get("base_fee", 0.0)
        block_number = block_data.get("block_number", 0)
        transactions = block_data.get("transactions", [])

        if base_fee <= 0:
            logger.warning("EvmFeeModel: learn_from_block with base_fee=%.4f, skipping", base_fee)
            return

        with self._lock:
            self._learn_count += 1

            # Update block stats for chain
            if chain not in self._block_gas_stats:
                self._block_gas_stats[chain] = deque(maxlen=100)

            tx_gas_prices = [tx.get("gas_price", 0.0) for tx in transactions if tx.get("gas_price", 0.0) > 0]

            block_stat = {
                "base_fee": base_fee,
                "block_number": block_number,
                "tx_count": len(transactions),
                "min_gas": min(tx_gas_prices) if tx_gas_prices else 0.0,
                "max_gas": max(tx_gas_prices) if tx_gas_prices else 0.0,
                "median_gas": float(np.median(tx_gas_prices)) if tx_gas_prices else 0.0,
                "mean_gas": float(np.mean(tx_gas_prices)) if tx_gas_prices else 0.0,
                "timestamp": time.time(),
            }
            self._block_gas_stats[chain].append(block_stat)

            # Add base fee training data
            base_features = self._build_base_fee_features(chain)
            self._base_fee_buffer.append((base_features, base_fee))

            # Add inclusion training data from transactions
            for tx in transactions:
                gas_price = tx.get("gas_price", 0.0)
                included = tx.get("included", True)
                if gas_price > 0:
                    inc_features = self._build_inclusion_features(chain, gas_price, base_fee)
                    self._inclusion_buffer.append((inc_features, 1.0 if included else 0.0))

        logger.debug(
            "EvmFeeModel: learned block chain=%s num=%d base_fee=%.2f txs=%d",
            chain, block_number, base_fee, len(transactions),
        )

    def train_step(self) -> Optional[float]:
        """
        Train all sub-models. Returns average loss or None if not enough data.
        """
        losses = []

        # Train base fee predictor
        loss = self._train_base_fee()
        if loss is not None:
            losses.append(loss)

        # Train inclusion predictor
        loss = self._train_inclusion()
        if loss is not None:
            losses.append(loss)

        if not losses:
            return None

        avg = float(np.mean(losses))
        logger.debug("EvmFeeModel: train_step avg_loss=%.6f", avg)
        return avg

    def get_fee_range(self, chain: str) -> List[float]:
        """Get the priority fee range to evaluate for a chain."""
        return CHAIN_FEE_RANGES.get(chain.lower(), DEFAULT_FEE_RANGE)

    def _predict_base_fee(self, chain: str) -> float:
        """Predict next block's base fee using recent stats."""
        features = self._build_base_fee_features(chain)

        with self._lock:
            self._base_fee_predictor.eval()
            with torch.no_grad():
                x = torch.from_numpy(features).unsqueeze(0)
                raw = self._base_fee_predictor(x).item()

        # If prediction is unreasonable, use last known base fee
        if raw <= 0:
            with self._lock:
                stats = self._block_gas_stats.get(chain.lower())
                if stats and len(stats) > 0:
                    return stats[-1]["base_fee"]
            return 1.0  # safe default
        return raw

    def _predict_inclusion(self, chain: str, gas_price: float, base_fee: float) -> float:
        """Predict inclusion probability at a given gas price."""
        features = self._build_inclusion_features(chain, gas_price, base_fee)

        with self._lock:
            self._inclusion_predictor.eval()
            with torch.no_grad():
                x = torch.from_numpy(features).unsqueeze(0)
                prob = self._inclusion_predictor(x).item()

        return float(np.clip(prob, 0.01, 0.99))

    def _build_base_fee_features(self, chain: str) -> np.ndarray:
        """Build 10-dim feature vector for base fee prediction."""
        with self._lock:
            stats = self._block_gas_stats.get(chain.lower(), deque())
            stats_list = list(stats)

        if not stats_list:
            return np.zeros(BASE_FEE_FEATURE_DIM, dtype=np.float32)

        recent = stats_list[-min(10, len(stats_list)):]
        base_fees = [s["base_fee"] for s in recent]
        tx_counts = [s["tx_count"] for s in recent]

        features = np.array([
            base_fees[-1] / 100.0,                              # 0: last base fee norm
            float(np.mean(base_fees)) / 100.0,                  # 1: mean base fee
            float(np.std(base_fees)) / 50.0 if len(base_fees) > 1 else 0.0,  # 2: base fee volatility
            float(np.mean(tx_counts)) / 500.0,                  # 3: avg tx count
            (base_fees[-1] - base_fees[0]) / max(abs(base_fees[0]), 0.01) if len(base_fees) > 1 else 0.0,  # 4: base fee trend
            recent[-1].get("median_gas", 0.0) / 100.0,          # 5: last median gas
            recent[-1].get("mean_gas", 0.0) / 100.0,            # 6: last mean gas
            min(len(stats_list) / 100.0, 1.0),                  # 7: data density
            float(hash(chain) & 0xFF) / 255.0,                  # 8: chain hash
            float(time.time() % 86400) / 86400.0,               # 9: time of day
        ], dtype=np.float32)

        return features

    def _build_inclusion_features(self, chain: str, gas_price: float, base_fee: float) -> np.ndarray:
        """Build 10-dim feature vector for inclusion prediction."""
        priority = gas_price - base_fee

        with self._lock:
            stats = self._block_gas_stats.get(chain.lower(), deque())
            stats_list = list(stats)

        if stats_list:
            recent = stats_list[-min(5, len(stats_list)):]
            median_gas = float(np.mean([s.get("median_gas", 0.0) for s in recent]))
            min_gas = float(np.mean([s.get("min_gas", 0.0) for s in recent]))
            avg_tx_count = float(np.mean([s["tx_count"] for s in recent]))
        else:
            median_gas = gas_price
            min_gas = gas_price * 0.8
            avg_tx_count = 100.0

        features = np.array([
            min(gas_price / 100.0, 1.0),                         # 0: gas price norm
            min(max(priority, 0.0) / 50.0, 1.0),                # 1: priority fee norm
            min(base_fee / 100.0, 1.0),                          # 2: base fee norm
            min(gas_price / max(median_gas, 0.01), 2.0) / 2.0,  # 3: price vs median
            min(gas_price / max(min_gas, 0.01), 3.0) / 3.0,     # 4: price vs min
            min(avg_tx_count / 500.0, 1.0),                      # 5: block fullness
            float(hash(chain) & 0xFF) / 255.0,                  # 6: chain hash
            min(len(stats_list) / 100.0, 1.0),                  # 7: data confidence
            1.0 if priority > 0 else 0.0,                       # 8: has priority flag
            float(time.time() % 86400) / 86400.0,               # 9: time of day
        ], dtype=np.float32)

        return features

    def _train_base_fee(self) -> Optional[float]:
        """Train base fee predictor on buffered data."""
        with self._lock:
            if len(self._base_fee_buffer) < 32:
                return None
            indices = np.random.choice(
                len(self._base_fee_buffer),
                size=min(32, len(self._base_fee_buffer)),
                replace=False,
            )
            batch = [self._base_fee_buffer[i] for i in indices]

        features = np.stack([b[0] for b in batch])
        targets = np.array([b[1] for b in batch], dtype=np.float32)

        with self._lock:
            self._base_fee_predictor.train()
            x = torch.from_numpy(features)
            y = torch.from_numpy(targets).unsqueeze(1)

            self._base_fee_optimizer.zero_grad()
            pred = self._base_fee_predictor(x)
            loss = nn.functional.huber_loss(pred, y, delta=10.0)
            loss.backward()
            torch.nn.utils.clip_grad_norm_(self._base_fee_predictor.parameters(), max_norm=1.0)
            self._base_fee_optimizer.step()

            return loss.item()

    def _train_inclusion(self) -> Optional[float]:
        """Train inclusion probability predictor on buffered data."""
        with self._lock:
            if len(self._inclusion_buffer) < 32:
                return None
            indices = np.random.choice(
                len(self._inclusion_buffer),
                size=min(32, len(self._inclusion_buffer)),
                replace=False,
            )
            batch = [self._inclusion_buffer[i] for i in indices]

        features = np.stack([b[0] for b in batch])
        targets = np.array([b[1] for b in batch], dtype=np.float32)

        with self._lock:
            self._inclusion_predictor.train()
            x = torch.from_numpy(features)
            y = torch.from_numpy(targets).unsqueeze(1)

            self._inclusion_optimizer.zero_grad()
            pred = self._inclusion_predictor(x)
            loss = nn.functional.binary_cross_entropy(pred, y)
            loss.backward()
            torch.nn.utils.clip_grad_norm_(self._inclusion_predictor.parameters(), max_norm=1.0)
            self._inclusion_optimizer.step()

            return loss.item()

    def get_stats(self) -> dict:
        """Return model statistics."""
        with self._lock:
            chains_tracked = list(self._block_gas_stats.keys())
            total_blocks = sum(len(s) for s in self._block_gas_stats.values())

            return {
                "name": "evm_fee_model",
                "chains_tracked": chains_tracked,
                "total_blocks_observed": total_blocks,
                "base_fee_buffer_size": len(self._base_fee_buffer),
                "inclusion_buffer_size": len(self._inclusion_buffer),
                "predict_count": self._predict_count,
                "learn_count": self._learn_count,
                "supported_chains": list(CHAIN_FEE_RANGES.keys()),
                "uptime_sec": time.time() - self._created_at,
            }
