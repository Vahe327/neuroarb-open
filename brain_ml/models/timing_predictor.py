
import logging
import math
import os
import time
import threading
from typing import Dict, Optional, Tuple

import numpy as np
import torch
import torch.nn as nn

logger = logging.getLogger("brain_ml")

SEQUENCE_LENGTH = 20
SEQUENCE_FEATURE_DIM = 15

DIRECTION_EXPAND = 0
DIRECTION_STABLE = 1
DIRECTION_CONTRACT = 2

DIRECTION_NAMES = {
    DIRECTION_EXPAND: "expand",
    DIRECTION_STABLE: "stable",
    DIRECTION_CONTRACT: "contract",
}


class TimingLSTM(nn.Module):

    def __init__(self):
        super().__init__()
        self.lstm = nn.LSTM(
            input_size=SEQUENCE_FEATURE_DIM,
            hidden_size=64,
            num_layers=2,
            batch_first=True,
            dropout=0.2,
        )

        self.direction_head = nn.Sequential(
            nn.Linear(64, 3),
        )
        self.wait_head = nn.Sequential(
            nn.Linear(64, 1),
            nn.ReLU(),
        )
        self.confidence_head = nn.Sequential(
            nn.Linear(64, 1),
            nn.Sigmoid(),
        )

        for module in [self.direction_head, self.wait_head, self.confidence_head]:
            for m in module.modules():
                if isinstance(m, nn.Linear):
                    nn.init.xavier_uniform_(m.weight)
                    if m.bias is not None:
                        nn.init.zeros_(m.bias)

    def forward(
        self,
        x: torch.Tensor,
    ) -> Tuple[torch.Tensor, torch.Tensor, torch.Tensor]:
        lstm_out, _ = self.lstm(x)  # [batch, seq_len, 64]
        last_hidden = lstm_out[:, -1, :]  # [batch, 64]

        direction_logits = self.direction_head(last_hidden)  # [batch, 3]
        wait_ms = self.wait_head(last_hidden)                # [batch, 1]
        confidence = self.confidence_head(last_hidden)        # [batch, 1]

        return direction_logits, wait_ms, confidence

    def parameter_count(self) -> int:
        return sum(p.numel() for p in self.parameters())


class TimingPredictorModel:

    def __init__(
        self,
        learning_rate: float = 0.0005,
        buffer_capacity: int = 5000,
    ):
        self.name = "timing_predictor"
        self.input_dim = SEQUENCE_FEATURE_DIM
        self._model = TimingLSTM()
        self._optimizer = torch.optim.Adam(
            self._model.parameters(),
            lr=learning_rate,
            weight_decay=1e-5,
        )

        self._direction_loss = nn.CrossEntropyLoss(reduction="none")
        self._wait_loss = nn.HuberLoss(delta=500.0, reduction="none")

        self._sequences: list = []
        self._targets: list = []
        self._buffer_capacity = buffer_capacity
        self._buffer_idx = 0

        self._lock = threading.RLock()

        self._train_count = 0
        self._predict_count = 0
        self._last_loss = 0.0
        self._accuracy = 0.0
        self._last_train_time = 0.0
        self._created_at = time.time()

        # BatchTrainer compatibility: expose a buffer-like object with .size
        self.buffer = self._BufferCompat(self)

    class _BufferCompat:
        """Shim so BatchTrainer / stats can read ``model.buffer.size`` and ``.capacity``."""
        __slots__ = ("_owner",)

        def __init__(self, owner: "TimingPredictorModel"):
            self._owner = owner

        @property
        def size(self) -> int:
            return len(self._owner._sequences)

        @property
        def capacity(self) -> int:
            return self._owner._buffer_capacity

    def add_experience(
        self,
        features: np.ndarray,
        target: np.ndarray,
        weight: float = 1.0,
        category: str = "",
    ) -> None:
        """BatchTrainer compat: accumulate single-step features into sequences."""
        if not np.all(np.isfinite(target)):
            return
        feat = np.nan_to_num(features.astype(np.float32))
        # Accumulate features; when we have SEQUENCE_LENGTH, form a sequence
        with self._lock:
            # Store as a 1-row entry; _pending_features collects until seq_len reached
            if not hasattr(self, "_pending_features"):
                self._pending_features: list = []
            self._pending_features.append(feat[:SEQUENCE_FEATURE_DIM])

            if len(self._pending_features) >= SEQUENCE_LENGTH:
                seq = np.stack(self._pending_features[-SEQUENCE_LENGTH:], axis=0)
                self._pending_features = self._pending_features[-SEQUENCE_LENGTH:]
                # Derive direction from target: >0.5 → expand(0), else contract(2)
                direction = DIRECTION_EXPAND if float(target[0]) > 0.5 else DIRECTION_CONTRACT
                self.learn_from_sequence(seq, direction, 0.0)

    def train_step(self, epochs: int = 1, recency_bias: float = 0.5) -> Optional[float]:
        """BatchTrainer compat: run training step on accumulated sequences."""
        with self._lock:
            if len(self._sequences) < 16:
                return None
            total_loss = 0.0
            for _ in range(epochs):
                loss = self._train_step()
                total_loss += loss
            return total_loss / max(epochs, 1)

    def learn_from_sequence(
        self,
        sequence: np.ndarray,
        actual_direction: int,
        actual_wait_ms: float,
    ) -> Optional[float]:
        if sequence.ndim != 2 or sequence.shape[1] != SEQUENCE_FEATURE_DIM:
            logger.warning(
                "timing_predictor: expected shape (N, %d), got %s",
                SEQUENCE_FEATURE_DIM, sequence.shape,
            )
            return None

        if actual_direction not in DIRECTION_NAMES:
            logger.warning("timing_predictor: invalid direction %d", actual_direction)
            return None

        padded = self._pad_sequence(sequence)

        with self._lock:
            target = {
                "direction": actual_direction,
                "wait_ms": max(0.0, actual_wait_ms),
            }

            if len(self._sequences) < self._buffer_capacity:
                self._sequences.append(padded)
                self._targets.append(target)
            else:
                idx = self._buffer_idx % self._buffer_capacity
                self._sequences[idx] = padded
                self._targets[idx] = target
            self._buffer_idx += 1

            if len(self._sequences) < 16:
                return None

            return self._train_step()

    def _train_step(self, batch_size: int = 16) -> float:
        n = len(self._sequences)
        indices = np.random.choice(n, size=min(batch_size, n), replace=False)

        seq_batch = np.stack([self._sequences[i] for i in indices])
        dir_batch = np.array([self._targets[i]["direction"] for i in indices], dtype=np.int64)
        wait_batch = np.array(
            [self._targets[i]["wait_ms"] for i in indices], dtype=np.float32,
        ).reshape(-1, 1)

        seq_t = torch.nan_to_num(torch.from_numpy(seq_batch).float())
        dir_t = torch.from_numpy(dir_batch)
        wait_t = torch.nan_to_num(torch.from_numpy(wait_batch))

        # Forward
        self._model.train()
        self._optimizer.zero_grad()

        direction_logits, wait_pred, confidence = self._model(seq_t)

        direction_logits = torch.nan_to_num(direction_logits)
        wait_pred = torch.nan_to_num(wait_pred)

        # Loss: direction (CE) + wait (Huber) + confidence (entropy regularization)
        dir_loss = self._direction_loss(direction_logits, dir_t).mean()
        wait_loss_val = self._wait_loss(wait_pred, wait_t).mean()

        total_loss = dir_loss + 0.01 * wait_loss_val

        if not torch.isfinite(total_loss):
            logger.warning("timing_predictor: non-finite loss, skipping step")
            self._optimizer.zero_grad()
            return self._last_loss

        total_loss.backward()
        torch.nn.utils.clip_grad_norm_(self._model.parameters(), max_norm=1.0)
        self._optimizer.step()

        loss_val = total_loss.item()
        self._last_loss = loss_val
        self._train_count += 1
        self._last_train_time = time.time()

        # Compute direction accuracy
        with torch.no_grad():
            pred_dirs = direction_logits.argmax(dim=1)
            batch_acc = (pred_dirs == dir_t).float().mean().item()
            if math.isfinite(batch_acc):
                if self._train_count <= 1:
                    self._accuracy = batch_acc
                else:
                    self._accuracy = self._accuracy * 0.9 + batch_acc * 0.1

        logger.debug(
            "timing_predictor: train step %d, loss=%.4f (dir=%.4f, wait=%.4f), acc=%.2f%%",
            self._train_count, loss_val, dir_loss.item(), wait_loss_val.item(),
            self._accuracy * 100,
        )

        return loss_val

    @torch.no_grad()
    def predict_timing(self, sequence: np.ndarray) -> Dict:
        with self._lock:
            if sequence.ndim != 2 or sequence.shape[1] != SEQUENCE_FEATURE_DIM:
                logger.warning(
                    "timing_predictor: predict expected shape (N, %d), got %s",
                    SEQUENCE_FEATURE_DIM, sequence.shape,
                )
                return {
                    "direction": "stable",
                    "wait_ms": 0,
                    "confidence": 0.0,
                    "direction_probs": {"expand": 0.33, "stable": 0.34, "contract": 0.33},
                }

            padded = self._pad_sequence(sequence)
            seq_t = torch.nan_to_num(torch.from_numpy(padded).float().unsqueeze(0))

            self._model.eval()
            direction_logits, wait_pred, confidence = self._model(seq_t)

            direction_logits = torch.nan_to_num(direction_logits)
            wait_pred = torch.nan_to_num(wait_pred)
            confidence = torch.nan_to_num(confidence)

            self._predict_count += 1

        direction_probs = torch.softmax(direction_logits[0], dim=0).numpy()
        direction_idx = int(np.argmax(direction_probs))
        direction_name = DIRECTION_NAMES.get(direction_idx, "stable")

        wait_ms = max(0, int(wait_pred[0, 0].item()))
        conf = float(confidence[0, 0].item())

        probs_dict = {
            DIRECTION_NAMES[i]: float(direction_probs[i])
            for i in range(3)
        }

        return {
            "direction": direction_name,
            "wait_ms": wait_ms,
            "confidence": conf,
            "direction_probs": probs_dict,
        }

    def _pad_sequence(self, sequence: np.ndarray) -> np.ndarray:
        seq_len = sequence.shape[0]
        if seq_len == SEQUENCE_LENGTH:
            return sequence.astype(np.float32)
        elif seq_len > SEQUENCE_LENGTH:
            return sequence[-SEQUENCE_LENGTH:].astype(np.float32)
        else:
            padded = np.zeros((SEQUENCE_LENGTH, SEQUENCE_FEATURE_DIM), dtype=np.float32)
            padded[SEQUENCE_LENGTH - seq_len:] = sequence
            return padded

    def save(self, path: str) -> int:
        with self._lock:
            os.makedirs(
                os.path.dirname(path) if os.path.dirname(path) else ".",
                exist_ok=True,
            )
            state = {
                "model": self._model.state_dict(),
                "optimizer": self._optimizer.state_dict(),
                "train_count": self._train_count,
                "predict_count": self._predict_count,
                "last_loss": self._last_loss,
                "name": self.name,
            }
            torch.save(state, path)
            return os.path.getsize(path)

    def load(self, path: str) -> bool:
        if not os.path.exists(path):
            return False

        with self._lock:
            try:
                state = torch.load(path, weights_only=False, map_location="cpu")
                self._model.load_state_dict(state["model"])
                self._optimizer.load_state_dict(state["optimizer"])
                self._train_count = state.get("train_count", 0)
                self._predict_count = state.get("predict_count", 0)
                self._last_loss = state.get("last_loss", 0.0)
                logger.info(
                    "Model %s loaded from %s (trained %d times)",
                    self.name, path, self._train_count,
                )
                return True
            except Exception as e:
                logger.error("Failed to load model %s: %s", self.name, e)
                return False

    def get_stats(self) -> dict:
        accuracy = self._accuracy if math.isfinite(self._accuracy) else 0.0
        last_loss = self._last_loss if math.isfinite(self._last_loss) else 0.0
        return {
            "name": self.name,
            "type": "lstm",
            "parameters": self._model.parameter_count(),
            "train_count": self._train_count,
            "predict_count": self._predict_count,
            "last_loss": last_loss,
            "accuracy": accuracy,
            "buffer_size": len(self._sequences),
            "buffer_capacity": self._buffer_capacity,
            "last_trained": self._last_train_time,
            "uptime_sec": time.time() - self._created_at,
            "sequence_length": SEQUENCE_LENGTH,
            "feature_dim": SEQUENCE_FEATURE_DIM,
            "description": "LSTM timing predictor: direction, wait_ms, confidence",
        }
