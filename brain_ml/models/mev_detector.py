"""
NEUROARB Brain ML -- MEV Detector (#9)
Detects front-running / sandwich / MEV risk for pending transactions.

MEV (Maximal Extractable Value) protection is critical for arbitrage:
- Sandwich attacks: attacker front-runs + back-runs our swap -> we get worse price
- Front-running: attacker copies our trade before us -> steals our profit
- Just-In-Time (JIT) liquidity: MEV bot provides liquidity then removes it

This model predicts:
- mev_risk_score: probability of active MEV on this pool/block (0=safe, 1=active)
- safe_gas_multiplier: how much to multiply base gas to outbid attackers
- wait_blocks: how many blocks to wait before submitting

Actions:
- risk > 0.8  -> SKIP (too dangerous, use private RPC or commit-reveal)
- risk > 0.5  -> COMMIT_REVEAL (use commit-reveal pattern)
- risk > 0.3  -> WAIT_1_BLOCK (delay submission by 1 block)
- risk <= 0.3 -> PROCEED (safe to send directly)

Trains on: actual front-run outcomes, slippage anomalies, mempool patterns.
~3000 parameters, CPU-only.
"""

import logging
from dataclasses import dataclass
from typing import Optional

import numpy as np
import torch

from brain_ml.models.base import BaseModel

logger = logging.getLogger("brain_ml")

# Dimensionality
MEV_FEATURE_DIM = 8
MEV_OUTPUT_DIM = 3  # risk_score, gas_multiplier, wait_blocks


@dataclass
class MevPrediction:
    """Result of MEV risk prediction."""
    risk_score: float       # 0.0 = safe, 1.0 = active MEV
    action: str             # "proceed", "wait_1_block", "commit_reveal", "skip"
    safe_gas_multiplier: float  # e.g. 1.0 = normal, 1.5 = 50% higher gas
    wait_blocks: int        # 0 = send now, 1+ = delay


class MevDetectorModel(BaseModel):
    """
    MEV front-running risk detector.

    Input: 8 features describing mempool/block state
    Output: 3 values (risk_score, gas_multiplier, wait_blocks)

    Features:
        0. mempool_pending_count (normalized /100)
        1. mempool_gas_max_normalized (gas/500 gwei)
        2. known_mev_bots_active (0.0 or 1.0)
        3. sandwich_pattern_detected (0.0 or 1.0)
        4. same_pair_txs_in_block (normalized /10)
        5. block_builder_mev_rate (0-1)
        6. time_since_last_mev (normalized /60 sec)
        7. pool_mev_victim_rate (0-1)
    """

    def __init__(self, buffer_capacity: int = 10000, **kwargs):
        super().__init__(
            name="mev_detector",
            input_dim=MEV_FEATURE_DIM,
            output_dim=MEV_OUTPUT_DIM,
            hidden_sizes=[64, 32],
            learning_rate=0.001,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )

    def predict_mev_risk(self, features_dict: dict) -> MevPrediction:
        """
        Predict MEV risk from feature dictionary.

        Args:
            features_dict: dict with keys matching extract_mev_features params.

        Returns:
            MevPrediction with risk_score, action, gas_multiplier, wait_blocks.
        """
        features = self.extract_mev_features(
            mempool_pending_count=features_dict.get("mempool_pending_count", 0),
            mempool_gas_max_gwei=features_dict.get("mempool_gas_max_gwei", 0.0),
            known_mev_bots_active=features_dict.get("known_mev_bots_active", False),
            sandwich_pattern_detected=features_dict.get("sandwich_pattern_detected", False),
            same_pair_txs_in_block=features_dict.get("same_pair_txs_in_block", 0),
            block_builder_mev_rate=features_dict.get("block_builder_mev_rate", 0.0),
            time_since_last_mev_sec=features_dict.get("time_since_last_mev_sec", 60.0),
            pool_mev_victim_rate=features_dict.get("pool_mev_victim_rate", 0.0),
        )

        if features.shape[0] != MEV_FEATURE_DIM:
            logger.warning(
                "mev_detector: expected %d features, got %d",
                MEV_FEATURE_DIM, features.shape[0],
            )
            return MevPrediction(
                risk_score=0.5,
                action="wait_1_block",
                safe_gas_multiplier=1.2,
                wait_blocks=1,
            )

        raw = self.predict(features)

        # output[0] -> sigmoid -> risk_score (0=safe, 1=active MEV)
        risk_score = float(torch.sigmoid(torch.tensor(raw[0])).item())

        # output[1] -> relu + 1.0 -> safe_gas_multiplier (always >= 1.0)
        safe_gas_multiplier = float(torch.relu(torch.tensor(raw[1])).item()) + 1.0
        # Clamp multiplier to reasonable range [1.0, 3.0]
        safe_gas_multiplier = min(max(safe_gas_multiplier, 1.0), 3.0)

        # output[2] -> relu -> wait_blocks (rounded to int)
        wait_blocks_raw = float(torch.relu(torch.tensor(raw[2])).item())
        wait_blocks = min(int(round(wait_blocks_raw)), 5)  # max 5 blocks

        # Determine action based on risk_score
        if risk_score > 0.8:
            action = "skip"
        elif risk_score > 0.5:
            action = "commit_reveal"
        elif risk_score > 0.3:
            action = "wait_1_block"
        else:
            action = "proceed"

        return MevPrediction(
            risk_score=risk_score,
            action=action,
            safe_gas_multiplier=safe_gas_multiplier,
            wait_blocks=wait_blocks,
        )

    def learn_from_outcome(
        self,
        features: np.ndarray,
        was_frontrun: bool,
        actual_slippage_bps: float,
    ) -> None:
        """
        Learn from actual transaction outcome.

        Args:
            features: np.ndarray[8] -- mempool features at time of submission
            was_frontrun: True if transaction was front-run or sandwiched
            actual_slippage_bps: actual slippage in basis points
        """
        if features.shape[0] != MEV_FEATURE_DIM:
            logger.warning(
                "mev_detector: learn expected %d features, got %d",
                MEV_FEATURE_DIM, features.shape[0],
            )
            return

        # Target construction:
        # [0] risk_score: 1.0 if frontrun, scaled by slippage otherwise
        if was_frontrun:
            target_risk = 1.0
        else:
            # Higher slippage = higher risk, even without confirmed frontrun
            target_risk = min(actual_slippage_bps / 500.0, 1.0)

        # [1] gas_multiplier: if frontrun, we needed higher gas (1.5+)
        if was_frontrun:
            target_gas_mult = 0.5  # raw value -> relu + 1.0 = 1.5
        else:
            target_gas_mult = 0.0  # raw value -> relu + 1.0 = 1.0

        # [2] wait_blocks: if frontrun, suggest waiting 1-2 blocks
        if was_frontrun:
            target_wait = 1.0
        else:
            target_wait = 0.0

        target = np.array([target_risk, target_gas_mult, target_wait], dtype=np.float32)

        # Frontrun events are more valuable training data
        weight = 2.0 if was_frontrun else 1.0
        category = "frontrun" if was_frontrun else "safe"

        self.add_experience(
            features=features,
            target=target,
            weight=weight,
            category=category,
        )

        logger.debug(
            "mev_detector: learned outcome was_frontrun=%s slippage_bps=%.1f",
            was_frontrun, actual_slippage_bps,
        )

    @staticmethod
    def extract_mev_features(
        mempool_pending_count: int,
        mempool_gas_max_gwei: float,
        known_mev_bots_active: bool,
        sandwich_pattern_detected: bool,
        same_pair_txs_in_block: int,
        block_builder_mev_rate: float,
        time_since_last_mev_sec: float,
        pool_mev_victim_rate: float,
    ) -> np.ndarray:
        """
        Build normalized feature vector for MEV risk prediction.

        Args:
            mempool_pending_count: number of pending TXs targeting same pool
            mempool_gas_max_gwei: max gas price in pending TXs (gwei)
            known_mev_bots_active: any known MEV bot address in pending TXs
            sandwich_pattern_detected: buy+sell pattern from same address
            same_pair_txs_in_block: count of TXs targeting same pair in block
            block_builder_mev_rate: historical MEV extraction rate of builder (0-1)
            time_since_last_mev_sec: seconds since last MEV event on this pool
            pool_mev_victim_rate: historical victim rate for this pool (0-1)

        Returns:
            np.ndarray[8] -- normalized features
        """
        features = np.array([
            min(mempool_pending_count / 100.0, 10.0),         # 0: pending count
            min(mempool_gas_max_gwei / 500.0, 10.0),          # 1: max gas
            float(known_mev_bots_active),                      # 2: MEV bot flag
            float(sandwich_pattern_detected),                   # 3: sandwich flag
            min(same_pair_txs_in_block / 10.0, 10.0),         # 4: same-pair TXs
            max(0.0, min(block_builder_mev_rate, 1.0)),        # 5: builder MEV rate
            min(time_since_last_mev_sec / 60.0, 10.0),        # 6: time since MEV
            max(0.0, min(pool_mev_victim_rate, 1.0)),          # 7: victim rate
        ], dtype=np.float32)

        return features

    def get_stats(self) -> dict:
        """Extended model statistics."""
        stats = super().get_stats()
        stats["type"] = "mev_detector"
        stats["input_dim"] = MEV_FEATURE_DIM
        stats["output_dim"] = MEV_OUTPUT_DIM
        stats["description"] = "Detects front-running and MEV risk for pending transactions"
        return stats
