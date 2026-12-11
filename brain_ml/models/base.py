
import logging
import math
import os
import time
import threading
from typing import List, Optional, Tuple

import numpy as np
import torch
import torch.nn as nn

from brain_ml.utils.replay_buffer import ReplayBuffer, Experience

logger = logging.getLogger("brain_ml")


class BaseMLP(nn.Module):

    def __init__(
        self,
        input_dim: int,
        output_dim: int,
        hidden_sizes: Optional[List[int]] = None,
        dropout: float = 0.1,
    ):
        super().__init__()
        if hidden_sizes is None:
            hidden_sizes = [64, 32, 16]

        layers = []
        prev_dim = input_dim
        for h in hidden_sizes:
            layers.append(nn.Linear(prev_dim, h))
            layers.append(nn.LayerNorm(h))
            layers.append(nn.ReLU())
            if dropout > 0:
                layers.append(nn.Dropout(dropout))
            prev_dim = h

        layers.append(nn.Linear(prev_dim, output_dim))
        self.network = nn.Sequential(*layers)

        for m in self.modules():
            if isinstance(m, nn.Linear):
                nn.init.xavier_uniform_(m.weight)
                if m.bias is not None:
                    nn.init.zeros_(m.bias)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        return self.network(x)

    def parameter_count(self) -> int:
        return sum(p.numel() for p in self.parameters())


class BaseModel:

    def __init__(
        self,
        name: str,
        input_dim: int,
        output_dim: int,
        hidden_sizes: Optional[List[int]] = None,
        learning_rate: float = 0.001,
        weight_decay: float = 1e-5,
        dropout: float = 0.1,
        batch_size: int = 32,
        buffer_capacity: int = 10000,
    ):
        self.name = name
        self.input_dim = input_dim
        self.output_dim = output_dim
        self.batch_size = batch_size

        self.model = BaseMLP(input_dim, output_dim, hidden_sizes, dropout)
        self.optimizer = torch.optim.Adam(
            self.model.parameters(),
            lr=learning_rate,
            weight_decay=weight_decay,
        )
        self.buffer = ReplayBuffer(capacity=buffer_capacity)

        self._lock = threading.Lock()
        self._train_count = 0
        self._predict_count = 0
        self._last_loss = 0.0
        self._last_train_time = 0.0
        self._accuracy = 0.0
        self._created_at = time.time()

    def add_experience(self, features: np.ndarray, target: np.ndarray,
                       weight: float = 1.0, category: str = "") -> None:
        feat = features.astype(np.float32)
        tgt = target.astype(np.float32)

        if not np.all(np.isfinite(tgt)):
            logger.debug("%s: skipped experience with non-finite target", self.name)
            return

        if not np.all(np.isfinite(feat)):
            feat = np.nan_to_num(feat, nan=0.0)

        if not math.isfinite(weight) or weight <= 0:
            weight = 1.0

        exp = Experience(
            features=feat,
            target=tgt,
            weight=weight,
            category=category,
        )
        self.buffer.add(exp)

    def train_step(self, epochs: int = 1, recency_bias: float = 0.5) -> Optional[float]:
        with self._lock:
            if self.has_nan_weights():
                logger.warning("%s: NaN weights detected before train, repairing", self.name)
                self.repair_weights()

            batch = self.buffer.sample_recent(self.batch_size, recency_bias)
            if batch is None:
                return None

            features, targets, weights = batch

            features = torch.nan_to_num(features)
            targets = torch.nan_to_num(targets)
            weights = torch.nan_to_num(weights)

            if targets.dim() > 1:
                finite_mask = torch.isfinite(targets).all(dim=1)
            else:
                finite_mask = torch.isfinite(targets)
            if not finite_mask.any():
                return None
            if not finite_mask.all():
                features = features[finite_mask]
                targets = targets[finite_mask]
                weights = weights[finite_mask]

            self.model.train()

            total_loss = 0.0
            valid_epochs = 0
            for _ in range(epochs):
                self.optimizer.zero_grad()
                output = self.model(features)
                loss = self._weighted_loss(output, targets, weights)

                if not torch.isfinite(loss):
                    logger.warning("%s: non-finite loss detected, skipping epoch", self.name)
                    self.optimizer.zero_grad()
                    continue

                loss.backward()

                torch.nn.utils.clip_grad_norm_(self.model.parameters(), max_norm=1.0)

                self.optimizer.step()
                total_loss += loss.item()
                valid_epochs += 1

            if valid_epochs == 0:
                return None

            avg_loss = total_loss / valid_epochs
            self._last_loss = avg_loss
            self._train_count += 1
            self._last_train_time = time.time()

            batch_acc = self._compute_accuracy(output.detach(), targets)
            if math.isfinite(batch_acc):
                if self._train_count <= 1:
                    self._accuracy = batch_acc
                else:
                    # Exponential moving average (alpha=0.1)
                    self._accuracy = self._accuracy * 0.9 + batch_acc * 0.1

            return avg_loss

    def _compute_accuracy(self, output: torch.Tensor, target: torch.Tensor) -> float:
        with torch.no_grad():
            if self.output_dim == 1:
                pred = output.squeeze(-1)
                tgt = target.squeeze(-1)
            else:
                pred = output[:, 0]
                tgt = target[:, 0]

            finite = torch.isfinite(pred) & torch.isfinite(tgt)
            if not finite.any():
                return 0.0
            pred = pred[finite]
            tgt = tgt[finite]

            tgt_min = tgt.min().item()
            tgt_max = tgt.max().item()

            if tgt_min >= -0.1 and tgt_max <= 1.1:
                # Classification-like targets [0, 1]: threshold accuracy
                correct = ((pred > 0.5) == (tgt > 0.5)).float()
                return correct.mean().item()
            else:
                tol = torch.clamp(tgt.abs() * 0.2, min=0.5)
                within = ((pred - tgt).abs() < tol).float()
                return within.mean().item()

    def _weighted_loss(self, output: torch.Tensor, target: torch.Tensor,
                       weights: torch.Tensor) -> torch.Tensor:
        output = torch.nan_to_num(output)
        mse = (output - target) ** 2
        if mse.dim() > 1:
            mse = mse.mean(dim=1)
        weighted = mse * weights
        return weighted.mean()

    @torch.no_grad()
    def predict(self, features: np.ndarray) -> np.ndarray:
        with self._lock:
            self.model.eval()
            x = torch.from_numpy(features.astype(np.float32)).unsqueeze(0)
            x = torch.nan_to_num(x)
            output = self.model(x)
            output = torch.nan_to_num(output)
            self._predict_count += 1
            return output.squeeze(0).numpy()

    @torch.no_grad()
    def predict_batch(self, features_batch: np.ndarray) -> np.ndarray:
        with self._lock:
            self.model.eval()
            x = torch.from_numpy(features_batch.astype(np.float32))
            x = torch.nan_to_num(x)
            output = self.model(x)
            output = torch.nan_to_num(output)
            self._predict_count += len(features_batch)
            return output.numpy()

    def save(self, path: str) -> int:
        with self._lock:
            os.makedirs(os.path.dirname(path) if os.path.dirname(path) else ".", exist_ok=True)
            state = {
                "model": self.model.state_dict(),
                "optimizer": self.optimizer.state_dict(),
                "train_count": self._train_count,
                "predict_count": self._predict_count,
                "last_loss": self._last_loss,
                "accuracy": self._accuracy,
                "name": self.name,
                "input_dim": self.input_dim,
                "output_dim": self.output_dim,
            }
            torch.save(state, path)
            return os.path.getsize(path)

    def load(self, path: str) -> bool:
        if not os.path.exists(path):
            return False

        with self._lock:
            try:
                state = torch.load(path, weights_only=False, map_location="cpu")
                self.model.load_state_dict(state["model"])
                self.optimizer.load_state_dict(state["optimizer"])
                self._train_count = state.get("train_count", 0)
                self._predict_count = state.get("predict_count", 0)
                self._last_loss = state.get("last_loss", 0.0)
                self._accuracy = state.get("accuracy", 0.0)
                logger.info(f"Model {self.name} loaded from {path} "
                           f"(trained {self._train_count} times)")
                return True
            except Exception as e:
                logger.error(f"Failed to load model {self.name}: {e}")
                return False

    def has_nan_weights(self) -> bool:
        for p in self.model.parameters():
            if torch.isnan(p).any():
                return True
        return False

    def repair_weights(self) -> bool:
        if not self.has_nan_weights():
            return False

        logger.warning("%s: NaN detected in weights, re-initializing model", self.name)
        for m in self.model.modules():
            if isinstance(m, nn.Linear):
                nn.init.xavier_uniform_(m.weight)
                if m.bias is not None:
                    nn.init.zeros_(m.bias)
        self.optimizer = torch.optim.Adam(
            self.model.parameters(),
            lr=self.optimizer.defaults["lr"],
            weight_decay=self.optimizer.defaults.get("weight_decay", 1e-5),
        )
        self._accuracy = 0.0
        self._last_loss = 0.0
        return True

    def get_stats(self) -> dict:
        accuracy = self._accuracy if math.isfinite(self._accuracy) else 0.0
        last_loss = self._last_loss if math.isfinite(self._last_loss) else 0.0

        return {
            "name": self.name,
            "type": "mlp",
            "parameters": self.model.parameter_count(),
            "train_count": self._train_count,
            "predict_count": self._predict_count,
            "last_loss": last_loss,
            "accuracy": accuracy,
            "buffer_size": self.buffer.size,
            "buffer_capacity": self.buffer.capacity,
            "last_trained": self._last_train_time,
            "uptime_sec": time.time() - self._created_at,
        }
