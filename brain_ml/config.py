
import os
from dataclasses import dataclass, field
from typing import Dict

MAX_THREADS = int(os.environ.get("BRAIN_ML_THREADS", "2"))
os.environ["OMP_NUM_THREADS"] = str(MAX_THREADS)
os.environ["MKL_NUM_THREADS"] = str(MAX_THREADS)
os.environ["OPENBLAS_NUM_THREADS"] = str(MAX_THREADS)

import torch
torch.set_num_threads(MAX_THREADS)
torch.set_num_interop_threads(1)


@dataclass
class ModelConfig:
    hidden_sizes: list = field(default_factory=lambda: [64, 32, 16])
    learning_rate: float = 0.001
    weight_decay: float = 1e-5
    dropout: float = 0.1
    batch_size: int = 32
    max_replay_buffer: int = 10000
    train_interval_sec: float = 30.0
    min_samples_to_train: int = 50
    save_interval_sec: float = 300.0


@dataclass
class BrainConfig:

    grpc_socket: str = "/tmp/neuroarb_brain.sock"
    grpc_port: int = 50051

    data_dir: str = "data/brain_ml"
    models_dir: str = "data/brain_ml/models"
    logs_dir: str = "logs"

    # CPU Limits
    max_threads: int = MAX_THREADS
    max_cpu_percent: float = 50.0
    gc_interval_sec: float = 60.0

    # Replay Buffer
    # Reduced from 4.8M total → ~500K total to save 3-4 GB RAM
    # Ring buffer auto-evicts old data, 500K is more than enough for training
    max_replay_buffer: int = 50000
    opportunity_buffer: int = 50000
    trade_buffer: int = 20000
    simulation_buffer: int = 20000

    train_interval_sec: float = 30.0
    min_samples_to_train: int = 16  # lower threshold for faster learning
    batch_size: int = 32
    epochs_per_train: int = 3
    max_train_time_sec: float = 30.0  # 14 models need time

    chain_evaluator: ModelConfig = field(default_factory=lambda: ModelConfig(
        hidden_sizes=[64, 32, 16],
        learning_rate=0.001,
    ))
    phantom_detector: ModelConfig = field(default_factory=lambda: ModelConfig(
        hidden_sizes=[64, 32, 16],
        learning_rate=0.001,
    ))
    profit_predictor: ModelConfig = field(default_factory=lambda: ModelConfig(
        hidden_sizes=[64, 32, 16],
        learning_rate=0.0005,
    ))
    risk_assessor: ModelConfig = field(default_factory=lambda: ModelConfig(
        hidden_sizes=[64, 32, 16],
        learning_rate=0.001,
    ))
    timing_model: ModelConfig = field(default_factory=lambda: ModelConfig(
        hidden_sizes=[32, 16],
        learning_rate=0.001,
        max_replay_buffer=5000,
    ))

    # Phantom Detection
    phantom_min_detections: int = 10
    phantom_max_spread_variance: float = 0.01  # ±1%
    phantom_min_duration_sec: float = 300.0
    phantom_min_spread_pct: float = 10.0
    phantom_score_threshold: float = 0.5  # score >= this → classified as phantom

    # Chain Auto-Disable
    chain_no_opp_warn_min: int = 30
    chain_no_opp_disable_min: int = 120
    chain_max_consecutive_failures: int = 5
    chain_probe_interval_min: int = 30
    chain_eval_interval_sec: float = 300.0

    autosave_interval_sec: float = 300.0
    max_model_size_mb: float = 20.0

    version: str = "1.0.0"

    @classmethod
    def from_env(cls) -> "BrainConfig":
        config = cls()
        config.grpc_socket = os.environ.get("BRAIN_ML_SOCKET", config.grpc_socket)
        config.grpc_port = int(os.environ.get("BRAIN_ML_PORT", config.grpc_port))
        config.data_dir = os.environ.get("BRAIN_ML_DATA_DIR", config.data_dir)
        config.models_dir = os.environ.get("BRAIN_ML_MODELS_DIR", config.models_dir)
        config.max_threads = int(os.environ.get("BRAIN_ML_THREADS", config.max_threads))
        config.max_replay_buffer = int(os.environ.get("BRAIN_ML_BUFFER", config.max_replay_buffer))
        config.train_interval_sec = float(os.environ.get("BRAIN_ML_TRAIN_INTERVAL", config.train_interval_sec))
        return config
