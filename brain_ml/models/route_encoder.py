
import logging
from typing import Dict, Optional

import numpy as np
import torch

from brain_ml.models.base import BaseModel, BaseMLP

logger = logging.getLogger("brain_ml")

ROUTE_FEATURE_DIM = 10

EMBEDDING_DIM = 16


class RouteEncoderModel(BaseModel):

    def __init__(self, buffer_capacity: int = 5000, **kwargs):
        super().__init__(
            name="route_encoder",
            input_dim=ROUTE_FEATURE_DIM,
            output_dim=EMBEDDING_DIM,
            hidden_sizes=[32],
            learning_rate=0.0005,
            buffer_capacity=buffer_capacity,
            **kwargs,
        )
        self._embedding_cache: Dict[str, np.ndarray] = {}
        self._cache_max_size = 500

    def _weighted_loss(
        self,
        output: torch.Tensor,
        target: torch.Tensor,
        weights: torch.Tensor,
    ) -> torch.Tensor:
        output = torch.nan_to_num(output)
        mse = (output - target) ** 2
        if mse.dim() > 1:
            mse = mse.mean(dim=1)
        weighted = mse * weights
        return weighted.mean()

    def learn_from_similarity(
        self,
        dex_a_features: np.ndarray,
        dex_b_features: np.ndarray,
        similarity: float,
    ) -> None:
        if dex_a_features.shape[0] != ROUTE_FEATURE_DIM:
            logger.warning(
                "route_encoder: dex_a expected %d features, got %d",
                ROUTE_FEATURE_DIM, dex_a_features.shape[0],
            )
            return
        if dex_b_features.shape[0] != ROUTE_FEATURE_DIM:
            logger.warning(
                "route_encoder: dex_b expected %d features, got %d",
                ROUTE_FEATURE_DIM, dex_b_features.shape[0],
            )
            return

        similarity = max(0.0, min(1.0, similarity))

        emb_b = self._raw_encode(dex_b_features)

        if similarity > 0.7:
            target_emb = emb_b
            weight = 1.0 + similarity
        elif similarity < 0.3:
            target_emb = -emb_b
            weight = 1.0 + (1.0 - similarity)
        else:
            target_emb = emb_b * (2.0 * similarity - 1.0)
            weight = 0.5

        self.add_experience(
            features=dex_a_features,
            target=target_emb,
            weight=weight,
            category="contrastive",
        )

        logger.debug(
            "route_encoder: learned pair similarity=%.2f, weight=%.1f",
            similarity, weight,
        )

    def encode(self, dex_features: np.ndarray) -> np.ndarray:
        if dex_features.shape[0] != ROUTE_FEATURE_DIM:
            logger.warning(
                "route_encoder: encode expected %d features, got %d",
                ROUTE_FEATURE_DIM, dex_features.shape[0],
            )
            return np.zeros(EMBEDDING_DIM, dtype=np.float32)

        raw = self.predict(dex_features)
        embedding = np.tanh(raw)
        return embedding

    def encode_cached(self, dex_id: str, dex_features: np.ndarray) -> np.ndarray:
        if dex_id in self._embedding_cache:
            return self._embedding_cache[dex_id]

        embedding = self.encode(dex_features)

        if len(self._embedding_cache) >= self._cache_max_size:
            first_key = next(iter(self._embedding_cache))
            del self._embedding_cache[first_key]

        self._embedding_cache[dex_id] = embedding
        return embedding

    def invalidate_cache(self, dex_id: Optional[str] = None) -> None:
        if dex_id is None:
            self._embedding_cache.clear()
            logger.debug("route_encoder: cache cleared")
        elif dex_id in self._embedding_cache:
            del self._embedding_cache[dex_id]
            logger.debug("route_encoder: cache invalidated for %s", dex_id)

    def _raw_encode(self, features: np.ndarray) -> np.ndarray:
        raw = self.predict(features)
        return raw

    @staticmethod
    def cosine_similarity(emb_a: np.ndarray, emb_b: np.ndarray) -> float:
        norm_a = np.linalg.norm(emb_a)
        norm_b = np.linalg.norm(emb_b)
        if norm_a < 1e-8 or norm_b < 1e-8:
            return 0.0
        return float(np.dot(emb_a, emb_b) / (norm_a * norm_b))

    def get_stats(self) -> dict:
        stats = super().get_stats()
        stats["type"] = "route_encoder"
        stats["input_dim"] = ROUTE_FEATURE_DIM
        stats["embedding_dim"] = EMBEDDING_DIM
        stats["cache_size"] = len(self._embedding_cache)
        stats["cache_max_size"] = self._cache_max_size
        stats["description"] = "DEX protocol embedding encoder (contrastive learning)"
        return stats
