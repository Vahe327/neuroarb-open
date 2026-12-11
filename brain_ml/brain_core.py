
import gc
import logging
import os
import threading
import time
from typing import Dict, List, Optional

import numpy as np
import psutil
import torch

from brain_ml.config import BrainConfig
from brain_ml.models.chain_evaluator import ChainEvaluator
from brain_ml.models.phantom_detector import PhantomDetector
from brain_ml.models.profit_predictor import ProfitPredictor
from brain_ml.models.risk_assessor import RiskAssessor
from brain_ml.models.timing_model import TimingModel
from brain_ml.utils.features import safe_float, opportunity_features, risk_features
from brain_ml.analytics.phantom_tracker import PhantomTracker

# V2 Models (graceful: None if module not yet created)
try:
    from brain_ml.models.signal_filter import SignalFilterModel
except ImportError:
    SignalFilterModel = None

try:
    from brain_ml.models.slippage_predictor import SlippagePredictorModel
except ImportError:
    SlippagePredictorModel = None

try:
    from brain_ml.models.pool_health import PoolHealthModel
except ImportError:
    PoolHealthModel = None

try:
    from brain_ml.models.timing_predictor import TimingPredictorModel
except ImportError:
    TimingPredictorModel = None

try:
    from brain_ml.models.profit_estimator import ProfitEstimatorModel
except ImportError:
    ProfitEstimatorModel = None

try:
    from brain_ml.models.gas_optimizer import GasOptimizerModel
except ImportError:
    GasOptimizerModel = None

try:
    from brain_ml.models.route_encoder import RouteEncoderModel
except ImportError:
    RouteEncoderModel = None

try:
    from brain_ml.models.bot_detector import BotDetectorModel
except ImportError:
    BotDetectorModel = None

try:
    from brain_ml.models.mev_detector import MevDetectorModel
except ImportError:
    MevDetectorModel = None

# V2 Feature pipeline
try:
    from brain_ml.features.feature_store import FeatureStore
except ImportError:
    FeatureStore = None

try:
    from brain_ml.features.swap_features import extract_swap_features as _extract_swap_features
except ImportError:
    _extract_swap_features = None

try:
    from brain_ml.features.pool_features import PoolFeatureAggregator
except ImportError:
    PoolFeatureAggregator = None

try:
    from brain_ml.features.temporal_features import TemporalFeatureBuffer
except ImportError:
    TemporalFeatureBuffer = None

# V2 Collectors
try:
    from brain_ml.collectors.swap_normalizer import normalize_from_dict as _normalize_swap
except ImportError:
    _normalize_swap = None

# V2 Training
try:
    from brain_ml.training.online_trainer import OnlineTrainer
except ImportError:
    OnlineTrainer = None

try:
    from brain_ml.training.batch_trainer import BatchTrainer
except ImportError:
    BatchTrainer = None

try:
    from brain_ml.training.curriculum import CurriculumSchedule
except ImportError:
    CurriculumSchedule = None

# V2 Cognition
try:
    from brain_ml.cognition.opinion_system import OpinionSystem
except ImportError:
    OpinionSystem = None

try:
    from brain_ml.cognition.hypothesis_engine import HypothesisEngine
except ImportError:
    HypothesisEngine = None

try:
    from brain_ml.cognition.what_if_simulator import WhatIfSimulator
except ImportError:
    WhatIfSimulator = None

try:
    from brain_ml.cognition.meta_learner import MetaLearner
except ImportError:
    MetaLearner = None

try:
    from brain_ml.cognition.curiosity_engine import CuriosityEngine
except ImportError:
    CuriosityEngine = None

# V2 Ensemble
try:
    from brain_ml.ensemble import BrainEnsembleV2
except ImportError:
    BrainEnsembleV2 = None

logger = logging.getLogger("brain_ml")


class BrainCore:

    def __init__(self, config: Optional[BrainConfig] = None, world_model=None):
        self.config = config or BrainConfig.from_env()
        self.world = world_model

        os.makedirs(self.config.models_dir, exist_ok=True)
        os.makedirs(self.config.data_dir, exist_ok=True)

        self.chain_evaluator = ChainEvaluator(
            buffer_capacity=self.config.opportunity_buffer,
        )
        self.phantom_detector = PhantomDetector(
            buffer_capacity=self.config.opportunity_buffer,
            batch_size=8,  # lower: gets data only from expired opportunities (~10-30/cycle)
        )
        self.profit_predictor = ProfitPredictor(
            buffer_capacity=self.config.trade_buffer,
            batch_size=8,  # lower: gets proxy data from opportunities
        )
        self.risk_assessor = RiskAssessor(
            buffer_capacity=self.config.trade_buffer,
            batch_size=8,  # lower: gets proxy data from opportunities
        )
        self.timing_model = TimingModel(
            buffer_capacity=self.config.simulation_buffer,
        )

        self._models = {
            "chain_evaluator": self.chain_evaluator,
            "phantom_detector": self.phantom_detector,
            "profit_predictor": self.profit_predictor,
            "risk_assessor": self.risk_assessor,
            "timing_model": self.timing_model,
        }

        # V2 Models (8 new)
        self._v2_models: Dict[str, object] = {}
        _v2_buf = self.config.opportunity_buffer

        if SignalFilterModel is not None:
            self.signal_filter = SignalFilterModel(buffer_capacity=_v2_buf)
            self._v2_models["signal_filter"] = self.signal_filter
        else:
            self.signal_filter = None

        if SlippagePredictorModel is not None:
            self.slippage_predictor = SlippagePredictorModel(buffer_capacity=_v2_buf)
            self._v2_models["slippage_predictor"] = self.slippage_predictor
        else:
            self.slippage_predictor = None

        if PoolHealthModel is not None:
            self.pool_health_model = PoolHealthModel(buffer_capacity=_v2_buf)
            self._v2_models["pool_health"] = self.pool_health_model
        else:
            self.pool_health_model = None

        if TimingPredictorModel is not None:
            self.timing_predictor = TimingPredictorModel()
            self._v2_models["timing_predictor"] = self.timing_predictor
        else:
            self.timing_predictor = None

        if ProfitEstimatorModel is not None:
            self.profit_estimator = ProfitEstimatorModel(buffer_capacity=_v2_buf)
            self._v2_models["profit_estimator"] = self.profit_estimator
        else:
            self.profit_estimator = None

        if GasOptimizerModel is not None:
            self.gas_optimizer = GasOptimizerModel(buffer_capacity=_v2_buf)
            self._v2_models["gas_optimizer"] = self.gas_optimizer
        else:
            self.gas_optimizer = None

        if RouteEncoderModel is not None:
            self.route_encoder = RouteEncoderModel(buffer_capacity=5000)
            self._v2_models["route_encoder"] = self.route_encoder
        else:
            self.route_encoder = None

        if BotDetectorModel is not None:
            self.bot_detector = BotDetectorModel(buffer_capacity=_v2_buf)
            self._v2_models["bot_detector"] = self.bot_detector
        else:
            self.bot_detector = None

        if MevDetectorModel is not None:
            self.mev_detector = MevDetectorModel(buffer_capacity=_v2_buf)
            self._v2_models["mev_detector"] = self.mev_detector
        else:
            self.mev_detector = None

        # V2 Feature pipeline
        self.feature_store = FeatureStore(max_size=50_000) if FeatureStore else None
        self.pool_aggregator = PoolFeatureAggregator() if PoolFeatureAggregator else None
        self.temporal_buffer = TemporalFeatureBuffer() if TemporalFeatureBuffer else None

        # V2 Training system
        _all_models = {**self._models, **self._v2_models}
        self.online_trainer = (
            OnlineTrainer(models=_all_models, feature_store=self.feature_store)
            if OnlineTrainer else None
        )
        self.batch_trainer = (
            BatchTrainer(models=_all_models, feature_store=self.feature_store)
            if BatchTrainer and self.feature_store else None
        )
        self.curriculum = CurriculumSchedule() if CurriculumSchedule else None

        # V2 Cognition
        self.opinion_system = OpinionSystem() if OpinionSystem else None
        self.hypothesis_engine = HypothesisEngine() if HypothesisEngine else None
        self.what_if_simulator = (
            WhatIfSimulator(feature_store=self.feature_store)
            if WhatIfSimulator else None
        )
        self.meta_learner = MetaLearner() if MetaLearner else None
        self.curiosity_engine = CuriosityEngine() if CuriosityEngine else None

        # V2 Ensemble
        self.ensemble_v2 = (
            BrainEnsembleV2(
                models=_all_models,
                opinion_system=self.opinion_system,
            )
            if BrainEnsembleV2 else None
        )

        self._lock = threading.Lock()
        self._total_training_samples = 0
        self._total_predictions = 0
        self._started_at = time.time()
        self._last_train_time = 0.0
        self._train_durations: List[float] = []
        self._status = "initializing"

        self._process = psutil.Process()
        self._process.cpu_percent(interval=None)  # prime

        self._stop_event = threading.Event()
        self._train_thread: Optional[threading.Thread] = None
        self._save_thread: Optional[threading.Thread] = None
        self._gc_thread: Optional[threading.Thread] = None
        self._cognitive_thread: Optional[threading.Thread] = None
        self._batch_train_thread: Optional[threading.Thread] = None

        self._chain_stats: Dict[str, dict] = {}
        self._chain_lock = threading.Lock()

        # Phantom opportunity tracker (stateful, multi-signal classification)
        self.phantom_tracker = PhantomTracker(
            max_tracking=100_000,
            max_phantoms=10_000,
            phantom_score_threshold=self.config.phantom_score_threshold,
        )

        # Phantom diversity tracker
        # Tracks correlation between heuristic labels and ML predictions
        # to detect circular reinforcement. Ring buffer of last N comparisons.
        self._phantom_diversity_lock = threading.Lock()
        _PDV_BUFFER = 200  # compare last 200 samples
        self._phantom_heuristic_labels = np.zeros(_PDV_BUFFER, dtype=np.float32)
        self._phantom_ml_predictions = np.zeros(_PDV_BUFFER, dtype=np.float32)
        self._phantom_diversity_idx = 0
        self._phantom_diversity_count = 0  # total samples seen
        self._phantom_diversity_warned = False  # avoid log spam

        # MetaLearner pending decisions (key → decision_data)
        self._pending_decisions: Dict[str, dict] = {}

        self._load_all_models()

        # Log V2 initialization summary
        _v2_count = len(self._v2_models)
        _cog_count = sum(1 for c in [
            self.opinion_system, self.hypothesis_engine,
            self.what_if_simulator, self.meta_learner, self.curiosity_engine,
        ] if c is not None)
        # Initialize opinions from WorldModel
        if world_model and self.opinion_system:
            try:
                for dex_id in (world_model.dexes or {}):
                    self.opinion_system.init_neutral("dex", dex_id)
                for chain_name, chain_tokens in (world_model.tokens or {}).items():
                    for tok in chain_tokens:
                        addr = tok.get("address", "") if isinstance(tok, dict) else ""
                        if addr:
                            self.opinion_system.init_neutral("token", f"{chain_name}:{addr}")
                logger.info(
                    "Initialized opinions: %d DEXes, %d tokens from WorldModel",
                    len(world_model.dexes or {}),
                    sum(len(v) for v in (world_model.tokens or {}).values()),
                )
            except Exception as e:
                logger.warning("Failed to init opinions from WorldModel: %s", e)

        if world_model:
            logger.info(
                "Brain initialized with %d chains, %d DEXes, %d token lists",
                len(world_model.chains or {}),
                len(world_model.dexes or {}),
                len(world_model.tokens or {}),
            )

        logger.info(
            "Brain ML V2 initialized with %d new models, "
            "FeatureStore=%s, Cognition=%d/5, Ensemble=%s",
            _v2_count,
            "ON" if self.feature_store else "OFF",
            _cog_count,
            "ON" if self.ensemble_v2 else "OFF",
        )


    def start(self) -> None:
        logger.info("Brain ML starting...")
        self._stop_event.clear()

        self._train_thread = threading.Thread(
            target=self._training_loop, daemon=True, name="brain-train"
        )
        self._save_thread = threading.Thread(
            target=self._autosave_loop, daemon=True, name="brain-save"
        )
        self._gc_thread = threading.Thread(
            target=self._gc_loop, daemon=True, name="brain-gc"
        )

        self._cognitive_thread = threading.Thread(
            target=self._cognitive_loop, daemon=True, name="brain-cognition"
        )
        self._batch_train_thread = threading.Thread(
            target=self._batch_training_loop, daemon=True, name="brain-batch"
        )

        self._train_thread.start()
        self._save_thread.start()
        self._gc_thread.start()
        self._cognitive_thread.start()
        self._batch_train_thread.start()

        self._status = "ready"
        _total = len(self._models) + len(self._v2_models)
        logger.info("Brain ML started with %d models (%d V1 + %d V2), "
                    "max %d threads",
                    _total, len(self._models), len(self._v2_models),
                    self.config.max_threads)

    def stop(self) -> None:
        logger.info("Brain ML stopping...")
        self._status = "stopping"
        self._stop_event.set()

        for t in [
            self._train_thread, self._save_thread, self._gc_thread,
            self._cognitive_thread, self._batch_train_thread,
        ]:
            if t and t.is_alive():
                t.join(timeout=10.0)

        self._save_all_models()
        self._status = "stopped"
        logger.info("Brain ML stopped")


    def train_on_opportunity(
        self,
        key: str,
        chain: str,
        opp_type: str,
        tokens: List[str],
        dexes: List[str],
        spread_pct: float,
        estimated_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        timestamp_ms: int,
        duration_ms: int = 0,
        detection_count: int = 1,
        is_expired: bool = False,
    ) -> dict:
        hour_utc = (timestamp_ms // 3600000) % 24

        # PhantomTracker: track every detection / classify on expiry
        if is_expired:
            # Classify via PhantomTracker (multi-signal)
            pt_is_phantom, pt_prob, pt_reason = self.phantom_tracker.on_opportunity_expired(
                key=key, chain=chain, tokens=tokens, dexes=dexes,
                spread_pct=spread_pct, liquidity_usd=liquidity_usd,
                estimated_profit_usd=estimated_profit_usd,
                duration_ms=duration_ms, detection_count=detection_count,
            )
            # Diversity check before feeding ML phantom detector
            # The heuristic PhantomTracker and the ML PhantomDetector both use
            # similar signals (duration, detection_count, liquidity, spread).
            # If we always feed heuristic labels into ML training, the model
            # just learns to replicate the heuristics (circular reinforcement).
            # Track the correlation between heuristic labels and ML predictions. Above 95%,
            # inject label noise or skip samples so the model learns beyond the heuristics.
            # the model to learn beyond the heuristics.
            should_train_phantom = True
            inject_noise = False

            ml_pred = self.phantom_detector.is_phantom(
                chain=chain, opp_type=opp_type, spread_pct=spread_pct,
                estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
                gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
                detection_count=detection_count, duration_ms=duration_ms,
                tokens=tokens, dexes=dexes,
            )
            ml_phantom_prob = ml_pred[1]  # probability from ML model

            with self._phantom_diversity_lock:
                buf_size = len(self._phantom_heuristic_labels)
                idx = self._phantom_diversity_idx % buf_size
                self._phantom_heuristic_labels[idx] = pt_prob
                self._phantom_ml_predictions[idx] = ml_phantom_prob
                self._phantom_diversity_idx += 1
                self._phantom_diversity_count += 1

                # Check correlation after we have enough samples
                n_filled = min(self._phantom_diversity_count, buf_size)
                if n_filled >= 100:
                    h = self._phantom_heuristic_labels[:n_filled]
                    m = self._phantom_ml_predictions[:n_filled]
                    h_std = np.std(h)
                    m_std = np.std(m)

                    if h_std > 1e-6 and m_std > 1e-6:
                        correlation = float(np.corrcoef(h, m)[0, 1])
                    else:
                        # If either has zero variance, they are trivially correlated
                        correlation = 1.0

                    if correlation > 0.95:
                        if not self._phantom_diversity_warned:
                            logger.warning(
                                "PHANTOM CIRCULAR REINFORCEMENT DETECTED: "
                                "ML phantom detector predictions correlate %.3f with "
                                "heuristic labels (>0.95). Adding noise to training "
                                "data to break circular pattern. "
                                "(n_samples=%d)",
                                correlation, n_filled,
                            )
                            self._phantom_diversity_warned = True

                        # Break circularity: skip 50% of samples randomly,
                        # and inject noise into labels of the remaining ones
                        if np.random.random() < 0.5:
                            should_train_phantom = False
                        else:
                            inject_noise = True
                    else:
                        # Correlation is healthy, reset warning flag
                        self._phantom_diversity_warned = False

            if should_train_phantom:
                if inject_noise:
                    # Add noise to the features that will generate a noisier label
                    # Perturb detection_count and duration_ms by +/- 30%
                    noise_factor = 0.7 + np.random.random() * 0.6  # [0.7, 1.3]
                    noisy_detection_count = max(1, int(detection_count * noise_factor))
                    noisy_duration_ms = max(0, int(duration_ms * noise_factor))
                    self.phantom_detector.learn_from_expiry(
                        chain=chain, opp_type=opp_type, spread_pct=spread_pct,
                        estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
                        gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
                        detection_count=noisy_detection_count, duration_ms=noisy_duration_ms,
                        tokens=tokens, dexes=dexes,
                    )
                else:
                    self.phantom_detector.learn_from_expiry(
                        chain=chain, opp_type=opp_type, spread_pct=spread_pct,
                        estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
                        gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
                        detection_count=detection_count, duration_ms=duration_ms,
                        tokens=tokens, dexes=dexes,
                    )

            is_real = not pt_is_phantom
        else:
            # Track live opportunity (not expired yet)
            self.phantom_tracker.on_opportunity_detected(
                key=key, chain=chain, tokens=tokens, dexes=dexes,
                spread_pct=spread_pct, liquidity_usd=liquidity_usd,
                estimated_profit_usd=estimated_profit_usd,
                duration_ms=duration_ms, detection_count=detection_count,
            )
            # For non-expired: use PhantomTracker's live classification
            pt_is_phantom, pt_prob, _ = self.phantom_tracker.classify(key)
            is_real = not pt_is_phantom

        # Timing model learns when opportunities appear
        self.timing_model.learn_from_opportunity(
            chain=chain, hour_utc=hour_utc, is_real=is_real,
            spread_pct=spread_pct,
        )

        # Train profit_predictor with estimated values as proxy
        # (will be corrected when real trades happen)
        self.profit_predictor.add_experience(
            features=opportunity_features(
                chain=chain, opp_type=opp_type, spread_pct=spread_pct,
                estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
                gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
                detection_count=detection_count, duration_ms=duration_ms,
                tokens=tokens, dexes=dexes,
            ),
            target=np.array([
                np.log1p(max(estimated_profit_usd * 0.5, 0.0)),  # conservative estimate
                0.3,  # low confidence (no real trade data)
                np.log1p(max(estimated_profit_usd * 0.2, 0.0)),  # pessimistic
                np.log1p(max(estimated_profit_usd * 0.8, 0.0)),  # optimistic
            ], dtype=np.float32),
            weight=0.3,  # low weight since it's estimated
            category="opportunity_proxy",
        )

        # Train risk_assessor with heuristic risk scores
        risk_score = 0.5  # default medium risk
        if spread_pct > 50:
            risk_score = 0.8  # high spread = likely phantom = high risk
        elif spread_pct > 20:
            risk_score = 0.6
        elif liquidity_usd > 100_000 and spread_pct < 5:
            risk_score = 0.3  # good liquidity, moderate spread
        if gas_price_gwei > 100:
            risk_score = min(risk_score + 0.1, 1.0)

        self.risk_assessor.add_experience(
            features=risk_features(
                chain=chain, opp_type=opp_type,
                amount_usd=estimated_profit_usd * 10,
                spread_pct=spread_pct, liquidity_usd=liquidity_usd,
                gas_price_gwei=gas_price_gwei,
            ),
            target=np.array([risk_score, 0.5], dtype=np.float32),  # risk_score, max_safe_amount_norm
            weight=0.3,
            category="opportunity_proxy",
        )

        self._update_chain_stats(chain, opp_type, spread_pct,
                                 estimated_profit_usd, duration_ms,
                                 is_real, hour_utc)

        self._total_training_samples += 1

        return {
            "accepted": True,
            "buffer_size": self.phantom_detector.buffer.size,
            "total_trained": self._total_training_samples,
        }

    def train_on_trade_result(
        self,
        opportunity_key: str,
        chain: str,
        opp_type: str,
        tokens: List[str],
        dexes: List[str],
        success: bool,
        expected_profit_usd: float,
        actual_profit_usd: float,
        expected_slippage: float,
        actual_slippage: float,
        gas_used: float,
        gas_price_gwei: float,
        execution_time_ms: int,
        failure_reason: str = "",
        timestamp_ms: int = 0,
        spread_pct: float = 0.0,
        liquidity_usd: float = 0.0,
        pool_reserve_usd: float = 0.0,
        honeypot_result: str = "",
    ) -> dict:
        hour_utc = (timestamp_ms // 3600000) % 24 if timestamp_ms else int(time.time() / 3600) % 24

        # Derive effective success signals from honeypot classification
        # honeypot_passed = token is legitimate (positive signal for phantom_detector/risk_assessor)
        honeypot_passed = honeypot_result in (
            "honeypot_passed_but_revert",
            "honeypot_passed_and_executed",
        )

        # For phantom_detector and risk_assessor: use honeypot_passed as partial positive
        # when the trade itself failed (token was clean but trade unprofitable)
        phantom_success = success
        risk_success = success
        phantom_profit = actual_profit_usd
        risk_profit = actual_profit_usd
        if honeypot_passed and not success:
            # Token passed honeypot → not a phantom. Treat as partial positive (weight 0.5)
            phantom_success = True
            phantom_profit = abs(expected_profit_usd) * 0.5  # partial credit
            risk_success = True
            risk_profit = 0.0  # neutral profit for risk: safe but not profitable

        # Profit predictor — only uses real trade success/failure
        self.profit_predictor.learn_from_trade(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=expected_profit_usd,
            actual_profit_usd=actual_profit_usd,
            liquidity_usd=liquidity_usd, gas_price_gwei=gas_price_gwei,
            hour_utc=hour_utc, detection_count=1, duration_ms=0,
            tokens=tokens, dexes=dexes, success=success,
        )

        # Phantom detector — uses honeypot classification as positive signal
        self.phantom_detector.learn_from_trade(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=expected_profit_usd,
            liquidity_usd=liquidity_usd, gas_price_gwei=gas_price_gwei,
            hour_utc=hour_utc, detection_count=1, duration_ms=0,
            tokens=tokens, dexes=dexes,
            success=phantom_success, actual_profit_usd=phantom_profit,
        )

        # Risk assessor — uses honeypot classification as positive signal
        self.risk_assessor.learn_from_trade(
            chain=chain, opp_type=opp_type, amount_usd=abs(expected_profit_usd) * 10,
            spread_pct=spread_pct, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei,
            success=risk_success, actual_profit_usd=risk_profit,
        )

        # Timing model — uses real success only
        self.timing_model.learn_from_trade(
            chain=chain, hour_utc=hour_utc,
            success=success, profit_usd=actual_profit_usd,
        )

        # Chain stats
        self._record_trade_result(chain, success, actual_profit_usd)

        # V2 Model Training from Trade Results
        if self._v2_models:
            try:
                # GasOptimizer: 15-dim from REAL trade data
                if "gas_optimizer" in self._v2_models and GasOptimizerModel is not None:
                    model = self._v2_models["gas_optimizer"]
                    actual_gas_usd = safe_float(gas_used) * safe_float(gas_price_gwei) * 1e-9
                    gas_feats = GasOptimizerModel.extract_gas_features(
                        base_fee_gwei=safe_float(gas_price_gwei),
                        median_gas_usd=actual_gas_usd,
                        block_fullness_pct=0.0,  # unavailable from trade data
                        spread_pct=safe_float(spread_pct),
                        pool_reserve_usd=safe_float(pool_reserve_usd),
                        chain_id=hash(chain) % 100,
                        hour_utc=hour_utc,
                        pending_tx_count=0,  # unavailable
                        trade_amount_usd=abs(safe_float(expected_profit_usd)) * 10,
                        expected_profit_usd=safe_float(expected_profit_usd),
                        gas_price_percentile=0.0,  # unavailable
                        recent_gas_trend=0.0,  # unavailable
                        is_priority_opp=abs(safe_float(expected_profit_usd)) > 20,
                        competitor_count=0,  # unavailable
                        block_time_sec=0.0,  # unavailable
                    )
                    median_gas_usd = actual_gas_usd if actual_gas_usd > 0 else 1.0
                    model.learn_from_trade(
                        features=gas_feats,
                        actual_gas_paid=actual_gas_usd,
                        actual_profit=safe_float(expected_profit_usd),
                        median_gas=median_gas_usd,
                    )

                # ProfitEstimator: 30-dim from REAL trade outcome
                if "profit_estimator" in self._v2_models and ProfitEstimatorModel is not None:
                    model = self._v2_models["profit_estimator"]
                    actual_gas_usd = safe_float(gas_used) * safe_float(gas_price_gwei) * 1e-9
                    opp_feats = np.array([
                        safe_float(expected_profit_usd) / 50.0,
                        safe_float(actual_profit_usd) / 50.0,
                        safe_float(gas_price_gwei) / 100.0,
                        safe_float(gas_used) / 1e6,
                        safe_float(expected_slippage) / 100.0,
                        safe_float(actual_slippage) / 100.0,
                        float(execution_time_ms) / 10000.0,
                        float(hour_utc) / 24.0,
                        1.0 if success else 0.0,
                        float(len(tokens)) / 5.0,
                        float(len(dexes)) / 5.0,
                        0.0, 0.0, 0.0, 0.0,
                    ], dtype=np.float32)
                    # Get real model predictions for health/timing
                    real_health = 0.0
                    real_timing = 0.0
                    if self.pool_health_model:
                        try:
                            _ph = self.pool_health_model.predict(opp_feats[:self.pool_health_model.input_dim])
                            real_health = float(_ph[0]) if _ph is not None else 0.0
                        except Exception:
                            pass
                    combined = ProfitEstimatorModel.build_combined_features(
                        opp_features=opp_feats,
                        slippage_pred_bps=safe_float(actual_slippage),
                        health_score=real_health,
                        timing_confidence=real_timing,
                        gas_cost_usd=actual_gas_usd,
                        spread_pct=safe_float(spread_pct),
                        chain_id=hash(chain) % 100,
                        dex_id=hash(tuple(dexes)) % 50 if dexes else 0,
                        hour_utc=hour_utc,
                    )
                    model.learn_from_trade(
                        features=combined,
                        actual_profit_usd=safe_float(actual_profit_usd),
                    )

                # RouteEncoder: contrastive learning with 10-dim DEX features
                if "route_encoder" in self._v2_models and len(dexes) >= 2:
                    model = self._v2_models["route_encoder"]
                    for i in range(len(dexes) - 1):
                        dex_a_feats = np.array([
                            float(hash(dexes[i]) % 1000) / 1000.0,
                            safe_float(gas_price_gwei) / 100.0,
                            1.0 if success else 0.0,
                            safe_float(actual_slippage) / 100.0,
                            safe_float(expected_profit_usd) / 50.0,
                            float(len(tokens)) / 5.0,
                            float(hour_utc) / 24.0,
                            float(hash(chain) % 100) / 100.0,
                            float(execution_time_ms) / 10000.0,
                            safe_float(actual_profit_usd) / 50.0,
                        ], dtype=np.float32)
                        dex_b_feats = np.array([
                            float(hash(dexes[i + 1]) % 1000) / 1000.0,
                            safe_float(gas_price_gwei) / 100.0,
                            1.0 if success else 0.0,
                            safe_float(actual_slippage) / 100.0,
                            safe_float(expected_profit_usd) / 50.0,
                            float(len(tokens)) / 5.0,
                            float(hour_utc) / 24.0,
                            float(hash(chain) % 100) / 100.0,
                            float(execution_time_ms) / 10000.0,
                            safe_float(actual_profit_usd) / 50.0,
                        ], dtype=np.float32)
                        similarity = 1.0 if success else 0.3
                        model.learn_from_similarity(
                            dex_a_features=dex_a_feats,
                            dex_b_features=dex_b_feats,
                            similarity=similarity,
                        )

                # SlippagePredictor: 15-dim via extract_slippage_features()
                if "slippage_predictor" in self._v2_models and SlippagePredictorModel is not None:
                    model = self._v2_models["slippage_predictor"]
                    trade_amount = abs(safe_float(expected_profit_usd)) * 10
                    # Use real pool reserve data from trade result (passed via gRPC)
                    reserve_usd = safe_float(pool_reserve_usd)
                    # Estimate per-side reserves (split 50/50 for AMM pools)
                    half_reserve = reserve_usd / 2.0 if reserve_usd > 0 else 0.0
                    # Derive volume estimate from gas activity and profit
                    estimated_volume = reserve_usd * 0.1 if reserve_usd > 0 else 0.0
                    # Calculate amount-to-reserve ratio (key feature for slippage)
                    amt_to_reserve = (trade_amount / reserve_usd) if reserve_usd > 0 else 0.0
                    # Detect stablecoin pairs from token names (USDT, USDC, DAI, etc.)
                    stable_tokens = {"usdt", "usdc", "dai", "busd", "frax", "tusd", "usdce"}
                    is_stable = False
                    if tokens and len(tokens) >= 2:
                        t0 = tokens[0].lower().split(":")[-1] if ":" in tokens[0] else tokens[0].lower()
                        t1 = tokens[1].lower().split(":")[-1] if ":" in tokens[1] else tokens[1].lower()
                        is_stable = any(s in t0 for s in stable_tokens) and any(s in t1 for s in stable_tokens)
                    slip_feats = SlippagePredictorModel.extract_slippage_features(
                        amount_usd=trade_amount,
                        pool_reserve_a=half_reserve,
                        pool_reserve_b=half_reserve,
                        volume_24h_usd=estimated_volume,
                        swap_count_1h=max(1, int(safe_float(gas_used) / 100000)),
                        chain_id=hash(chain) % 100,
                        dex_id=hash(tuple(dexes)) % 50 if dexes else 0,
                        hour_utc=hour_utc,
                        is_stablecoin_pair=is_stable,
                        pool_age_days=30.0 if reserve_usd > 10000 else 1.0,
                        fee_bps=30.0,
                        amount_to_reserve_ratio=amt_to_reserve,
                        recent_large_swap=trade_amount > 1000,
                        block_fullness_pct=50.0,
                        pending_tx_count=0,
                    )
                    model.learn_from_swap(
                        features=slip_feats,
                        actual_slippage_bps=safe_float(actual_slippage),
                    )

            except Exception as e:
                logger.debug("V2 model training from trade error: %s", e)

        # Cognition: feed trade result to all cognitive systems

        # WhatIfSimulator: report completed trade for alternative analysis
        if self.what_if_simulator:
            try:
                self.what_if_simulator.on_trade_completed({
                    "opportunity_key": opportunity_key,
                    "chain": chain, "tokens": tokens, "dexes": dexes,
                    "success": success,
                    "expected_profit_usd": expected_profit_usd,
                    "actual_profit_usd": actual_profit_usd,
                    "expected_slippage": expected_slippage,
                    "actual_slippage": actual_slippage,
                    "gas_used": gas_used,
                    "gas_price_gwei": gas_price_gwei,
                    "execution_time_ms": execution_time_ms,
                })
            except Exception as e:
                logger.debug("WhatIfSimulator trade error: %s", e)

        # OpinionSystem: update pool/DEX opinions with trade outcome
        if self.opinion_system and tokens:
            try:
                pool_key = f"{chain}:{tokens[0]}:{tokens[-1]}" if len(tokens) >= 2 else ""
                if pool_key:
                    self.opinion_system.update_opinion("pool", pool_key, {
                        "event_type": "trade_result",
                        "profit_usd": actual_profit_usd,
                        "success": success,
                        "slippage_pct": actual_slippage,
                        "gas_gwei": gas_price_gwei,
                        "latency_ms": execution_time_ms,
                    })
                for dex_name in dexes[:2]:
                    self.opinion_system.update_opinion("dex", f"{chain}:{dex_name}", {
                        "event_type": "trade_result",
                        "profit_usd": actual_profit_usd,
                        "success": success,
                        "slippage_pct": actual_slippage,
                        "gas_gwei": gas_price_gwei,
                    })
            except Exception as e:
                logger.debug("OpinionSystem trade update error: %s", e)

        # MetaLearner: complete pending decision with actual outcome
        if self.meta_learner:
            try:
                pending = getattr(self, "_pending_decisions", {})
                decision_data = pending.pop(opportunity_key, None)
                if decision_data is not None:
                    self.meta_learner.record_decision(
                        decision=decision_data,
                        actual_outcome={
                            "actual_profit": actual_profit_usd,
                            "success": success,
                        },
                    )
            except Exception as e:
                logger.debug("MetaLearner outcome error: %s", e)

        # CuriosityEngine: detect anomalies from trade results
        if self.curiosity_engine:
            try:
                # Unusually high slippage → pool anomaly
                if actual_slippage > 200:
                    pool_key = f"{chain}:{tokens[0]}:{tokens[-1]}" if len(tokens) >= 2 else ""
                    if pool_key:
                        self.curiosity_engine.on_pool_anomaly(pool_key, "high_slippage_trade")
                # Model degradation: expected profit vs actual mismatch
                if abs(expected_profit_usd - actual_profit_usd) > expected_profit_usd * 3:
                    self.curiosity_engine.on_model_degradation("profit_predictor")
            except Exception as e:
                logger.debug("CuriosityEngine trade error: %s", e)

        self._total_training_samples += 1

        return {
            "accepted": True,
            "buffer_size": self.profit_predictor.buffer.size,
            "total_trained": self._total_training_samples,
        }

    def train_on_simulation(
        self,
        opportunity_key: str,
        chain: str,
        tokens: List[str],
        dexes: List[str],
        would_succeed: bool,
        simulated_profit_usd: float,
        simulated_slippage: float,
        simulated_gas: float,
        error_message: str = "",
        timestamp_ms: int = 0,
    ) -> dict:
        hour_utc = (timestamp_ms // 3600000) % 24 if timestamp_ms else int(time.time() / 3600) % 24

        self.profit_predictor.learn_from_simulation(
            chain=chain, opp_type="two_leg", spread_pct=0.0,
            estimated_profit_usd=abs(simulated_profit_usd),
            simulated_profit_usd=simulated_profit_usd,
            liquidity_usd=0.0, gas_price_gwei=0.0,
            hour_utc=hour_utc, detection_count=1, duration_ms=0,
            tokens=tokens, dexes=dexes, sim_success=would_succeed,
        )

        self.phantom_detector.learn_from_simulation(
            chain=chain, opp_type="two_leg", spread_pct=0.0,
            estimated_profit_usd=abs(simulated_profit_usd),
            liquidity_usd=0.0, gas_price_gwei=0.0,
            hour_utc=hour_utc, detection_count=1, duration_ms=0,
            tokens=tokens, dexes=dexes,
            sim_success=would_succeed, sim_profit_usd=simulated_profit_usd,
        )

        self._total_training_samples += 1

        return {
            "accepted": True,
            "buffer_size": self.phantom_detector.buffer.size,
            "total_trained": self._total_training_samples,
        }


    def evaluate_opportunity(
        self,
        key: str,
        chain: str,
        opp_type: str,
        tokens: List[str],
        dexes: List[str],
        spread_pct: float,
        estimated_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        hour_utc: int,
        detection_count: int = 1,
        duration_ms: int = 0,
    ) -> dict:
        self._total_predictions += 1

        # 1. Phantom check
        is_phantom, phantom_prob, phantom_reason = self.phantom_detector.is_phantom(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
            detection_count=detection_count, duration_ms=duration_ms,
            tokens=tokens, dexes=dexes,
        )

        if is_phantom:
            return {
                "should_execute": False,
                "confidence": str(phantom_prob),
                "predicted_profit_usd": "0",
                "risk_score": "1.0",
                "phantom_score": str(phantom_prob),
                "chain_quality": "0",
                "timing_score": "0",
                "reason": f"Phantom opportunity: {phantom_reason}",
                "factors": [
                    {"name": "phantom", "value": str(phantom_prob), "weight": "1.0", "contribution": "block"},
                ],
            }

        # 2. Profit prediction
        profit_pred = self.profit_predictor.predict_profit(
            chain=chain, opp_type=opp_type, spread_pct=spread_pct,
            estimated_profit_usd=estimated_profit_usd, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei, hour_utc=hour_utc,
            detection_count=detection_count, duration_ms=duration_ms,
            tokens=tokens, dexes=dexes,
        )

        # 3. Risk assessment
        risk_result = self.risk_assessor.assess_risk(
            chain=chain, opp_type=opp_type,
            amount_usd=estimated_profit_usd * 10,
            spread_pct=spread_pct, liquidity_usd=liquidity_usd,
            gas_price_gwei=gas_price_gwei,
        )

        # 4. Chain quality (use PhantomTracker for accurate phantom counts)
        chain_stats = self._get_chain_stats(chain)
        eval_phantom_count = max(
            chain_stats.get("phantom_opps", 0),
            self.phantom_tracker.get_chain_phantom_count(chain),
        )
        chain_quality = self.chain_evaluator.evaluate_chain(
            chain=chain,
            total_opportunities=chain_stats.get("total_opps", 0),
            real_opportunities=chain_stats.get("real_opps", 0),
            phantom_opportunities=eval_phantom_count,
            total_trades=chain_stats.get("total_trades", 0),
            successful_trades=chain_stats.get("successful_trades", 0),
            total_profit_usd=chain_stats.get("total_profit", 0.0),
            avg_spread_pct=chain_stats.get("avg_spread", 0.0),
            avg_duration_sec=chain_stats.get("avg_duration", 0.0),
            hourly_distribution=chain_stats.get("hourly", None),
        )

        # 5. Timing quality
        timing = self.timing_model.get_hour_quality(chain, hour_utc)

        # 6. OpinionSystem — pool trust veto (only for KNOWN pools with bad history)
        opinion_penalty = 0.0
        if self.opinion_system and tokens:
            try:
                pool_key = f"{chain}:{tokens[0]}:{tokens[-1]}" if len(tokens) >= 2 else ""
                if pool_key:
                    pool_opinion = self.opinion_system.get_opinion("pool", pool_key)
                    # Only penalize if we KNOW this pool (knowledge > 0.1) AND it's bad
                    if pool_opinion.knowledge > 0.1:
                        can_trade, opinion_reason = self.opinion_system.should_trade_in_pool(pool_key)
                        if not can_trade:
                            opinion_penalty = 0.15
                # Also check DEX opinion (only known DEXes)
                for dex_name in dexes[:2]:
                    dex_opinion = self.opinion_system.get_opinion("dex", f"{chain}:{dex_name}")
                    if dex_opinion.knowledge > 0.1 and dex_opinion.trust < 0.3:
                        opinion_penalty = max(opinion_penalty, 0.1)
            except Exception:
                pass

        # 7. HypothesisEngine — boost from confirmed hypotheses
        hypothesis_bonus = 0.0
        if self.hypothesis_engine:
            try:
                confirmed = self.hypothesis_engine.get_confirmed()
                for h in confirmed[-10:]:
                    desc_lower = h.description.lower() if hasattr(h, "description") else ""
                    chain_lower = chain.lower()
                    pair_str = "/".join(tokens[:2]) if len(tokens) >= 2 else ""
                    if chain_lower in desc_lower or pair_str.lower() in desc_lower:
                        hypothesis_bonus = min(0.05, hypothesis_bonus + 0.02)
            except Exception:
                pass

        v2_signal_score = None
        v2_slippage_bps = None
        v2_health_score = None
        v2_profit_usd = None
        v2_gas_multiplier = None

        try:
            if "signal_filter" in self._v2_models and self._v2_models["signal_filter"].buffer.size > 0:
                model = self._v2_models["signal_filter"]
                sf_feats = self._build_signal_features(
                    chain, spread_pct, estimated_profit_usd, liquidity_usd,
                    gas_price_gwei, hour_utc, detection_count, duration_ms,
                )
                if hasattr(model, "predict_signal"):
                    v2_signal_score = model.predict_signal(sf_feats)
                else:
                    raw = model.predict(sf_feats)
                    v2_signal_score = float(np.clip(raw[0], 0.0, 1.0))

            if "slippage_predictor" in self._v2_models and SlippagePredictorModel is not None:
                model = self._v2_models["slippage_predictor"]
                if model.buffer.size > 0 and hasattr(SlippagePredictorModel, "extract_slippage_features"):
                    slip_feats = SlippagePredictorModel.extract_slippage_features(
                        amount_usd=estimated_profit_usd * 10,
                        pool_reserve_a=liquidity_usd / 2,
                        pool_reserve_b=liquidity_usd / 2,
                        volume_24h_usd=0.0,
                        swap_count_1h=0,
                        chain_id=hash(chain) % 100,
                        dex_id=hash(tuple(dexes)) % 50 if dexes else 0,
                        hour_utc=hour_utc,
                        is_stablecoin_pair=False,
                        pool_age_days=0.0,
                        fee_bps=30.0,
                        amount_to_reserve_ratio=min(estimated_profit_usd * 10 / max(liquidity_usd, 1), 1.0),
                        recent_large_swap=False,
                        block_fullness_pct=0.0,
                        pending_tx_count=0,
                    )
                    v2_slippage_bps = model.predict_slippage(slip_feats)

            if "pool_health" in self._v2_models:
                model = self._v2_models["pool_health"]
                if model.buffer.size > 0 and hasattr(model, "predict_health"):
                    ph_feats = np.zeros(model.input_dim, dtype=np.float32)
                    ph_feats[0] = min(spread_pct / 50.0, 1.0)
                    ph_feats[1] = np.log1p(liquidity_usd) / 25.0
                    ph_feats[2] = np.log1p(liquidity_usd) / 25.0
                    ph_feats[3] = min(gas_price_gwei / 200.0, 1.0)
                    ph_feats[4] = float(hash(chain) % 100) / 100.0
                    ph_feats[5] = float(hour_utc) / 24.0
                    ph_feats[6] = min(detection_count / 50.0, 1.0)
                    ph_feats[7] = min(duration_ms / 600000.0, 1.0)
                    health, category, _ = model.predict_health(ph_feats)
                    v2_health_score = health

            if "gas_optimizer" in self._v2_models and GasOptimizerModel is not None:
                model = self._v2_models["gas_optimizer"]
                if model.buffer.size > 0 and hasattr(GasOptimizerModel, "extract_gas_features"):
                    gas_feats = GasOptimizerModel.extract_gas_features(
                        base_fee_gwei=gas_price_gwei,
                        median_gas_usd=gas_price_gwei * 21000 * 1e-9,
                        block_fullness_pct=0.0,
                        spread_pct=spread_pct,
                        pool_reserve_usd=liquidity_usd,
                        chain_id=hash(chain) % 100,
                        hour_utc=hour_utc,
                        pending_tx_count=0,
                        trade_amount_usd=estimated_profit_usd * 10,
                        expected_profit_usd=estimated_profit_usd,
                        gas_price_percentile=0.0,
                        recent_gas_trend=0.0,
                        is_priority_opp=estimated_profit_usd > 20,
                        competitor_count=0,
                        block_time_sec=0.0,
                    )
                    v2_gas_multiplier, v2_gas_net = model.predict_optimal_fee(gas_feats)

            if "profit_estimator" in self._v2_models and ProfitEstimatorModel is not None:
                model = self._v2_models["profit_estimator"]
                if model.buffer.size > 0 and hasattr(ProfitEstimatorModel, "build_combined_features"):
                    opp_feats = np.zeros(15, dtype=np.float32)
                    opp_feats[0] = min(spread_pct / 10.0, 1.0)
                    opp_feats[1] = np.log1p(estimated_profit_usd) / 10.0
                    opp_feats[2] = np.log1p(liquidity_usd) / 25.0
                    opp_feats[3] = min(gas_price_gwei / 200.0, 1.0)
                    opp_feats[4] = float(hour_utc) / 24.0
                    combined_feats = ProfitEstimatorModel.build_combined_features(
                        opp_features=opp_feats,
                        slippage_pred_bps=v2_slippage_bps if v2_slippage_bps is not None else 50.0,
                        health_score=v2_health_score if v2_health_score is not None else 0.5,
                        timing_confidence=timing["quality"],
                        gas_cost_usd=gas_price_gwei * 21000 * 1e-9,
                        spread_pct=spread_pct,
                        liquidity_usd=liquidity_usd,
                        chain_id=hash(chain) % 100,
                        dex_id=hash(tuple(dexes)) % 50 if dexes else 0,
                        hour_utc=hour_utc,
                    )
                    v2_profit_usd = model.predict_profit(combined_feats)
        except Exception as e:
            logger.debug("V2 prediction error (graceful skip): %s", e)

        factors = []

        has_v2 = any(v is not None for v in [v2_signal_score, v2_slippage_bps, v2_health_score, v2_profit_usd])
        if has_v2:
            w_profit = 0.22
            w_risk = 0.18
            w_phantom = 0.15
            w_chain = 0.10
            w_timing = 0.05
            w_v2 = 0.30
        else:
            w_profit = 0.30
            w_risk = 0.25
            w_phantom = 0.20
            w_chain = 0.15
            w_timing = 0.10

        # Profit score (higher = better)
        profit_score = profit_pred["confidence"]
        if profit_pred["predicted_profit_usd"] > 0:
            profit_score = min(1.0, profit_score + 0.2)
        factors.append({
            "name": "profit",
            "value": f"${profit_pred['predicted_profit_usd']:.2f}",
            "weight": str(w_profit),
            "contribution": str(profit_score * w_profit),
        })

        # Risk score (lower = better, invert)
        risk_inv = 1.0 - risk_result["risk_score"]
        factors.append({
            "name": "risk",
            "value": risk_result["risk_level"],
            "weight": str(w_risk),
            "contribution": str(risk_inv * w_risk),
        })

        # Phantom score (lower = better, invert)
        phantom_inv = 1.0 - phantom_prob
        factors.append({
            "name": "phantom",
            "value": str(phantom_prob),
            "weight": str(w_phantom),
            "contribution": str(phantom_inv * w_phantom),
        })

        # Chain quality
        factors.append({
            "name": "chain_quality",
            "value": str(chain_quality),
            "weight": str(w_chain),
            "contribution": str(chain_quality * w_chain),
        })

        # Timing
        timing_score = timing["quality"]
        factors.append({
            "name": "timing",
            "value": str(timing_score),
            "weight": str(w_timing),
            "contribution": str(timing_score * w_timing),
        })

        v2_total = 0.0
        v2_count = 0
        if has_v2:
            if v2_signal_score is not None:
                v2_total += v2_signal_score
                v2_count += 1
                factors.append({
                    "name": "v2_signal",
                    "value": f"{v2_signal_score:.2f}",
                    "weight": "v2",
                    "contribution": f"{v2_signal_score:.3f}",
                })
            if v2_health_score is not None:
                v2_total += v2_health_score
                v2_count += 1
                factors.append({
                    "name": "v2_health",
                    "value": f"{v2_health_score:.2f}",
                    "weight": "v2",
                    "contribution": f"{v2_health_score:.3f}",
                })
            if v2_slippage_bps is not None:
                slip_score = max(0.0, 1.0 - v2_slippage_bps / 200.0)
                v2_total += slip_score
                v2_count += 1
                factors.append({
                    "name": "v2_slippage",
                    "value": f"{v2_slippage_bps:.0f}bps",
                    "weight": "v2",
                    "contribution": f"{slip_score:.3f}",
                })
            if v2_profit_usd is not None:
                profit_norm = max(0.0, min(1.0, (v2_profit_usd + 50.0) / 100.0))
                v2_total += profit_norm
                v2_count += 1
                factors.append({
                    "name": "v2_profit_est",
                    "value": f"${v2_profit_usd:.2f}",
                    "weight": "v2",
                    "contribution": f"{profit_norm:.3f}",
                })
            if v2_gas_multiplier is not None:
                gas_score = max(0.0, 1.0 - (v2_gas_multiplier - 0.5) / 2.5)
                v2_total += gas_score
                v2_count += 1
                factors.append({
                    "name": "v2_gas",
                    "value": f"x{v2_gas_multiplier:.2f}",
                    "weight": "v2",
                    "contribution": f"{gas_score:.3f}",
                })

        v2_avg = v2_total / max(v2_count, 1) if has_v2 else 0.0

        combined = (
            profit_score * w_profit +
            risk_inv * w_risk +
            phantom_inv * w_phantom +
            chain_quality * w_chain +
            timing_score * w_timing +
            (v2_avg * w_v2 if has_v2 else 0.0)
            - opinion_penalty
            + hypothesis_bonus
        )
        combined = max(0.0, min(1.0, combined))

        should_execute = combined > 0.5 and risk_result["risk_score"] < 0.7 and phantom_prob < 0.5

        if should_execute:
            reason = f"Approved: combined score {combined:.2f}, profit ${profit_pred['predicted_profit_usd']:.2f}"
        else:
            reasons = []
            if combined <= 0.5:
                reasons.append(f"low combined score ({combined:.2f})")
            if risk_result["risk_score"] >= 0.7:
                reasons.append(f"high risk ({risk_result['risk_level']})")
            if phantom_prob >= 0.5:
                reasons.append(f"possible phantom ({phantom_prob:.2f})")
            if opinion_penalty > 0:
                reasons.append(f"opinion veto (penalty={opinion_penalty:.2f})")
            reason = "Rejected: " + ", ".join(reasons)

        # WhatIfSimulator: track skipped opportunities for regret analysis
        if not should_execute and self.what_if_simulator:
            try:
                self.what_if_simulator.on_opportunity_skipped(
                    opportunity={
                        "key": key, "chain": chain, "opp_type": opp_type,
                        "tokens": tokens, "dexes": dexes,
                        "spread_pct": spread_pct,
                        "estimated_profit_usd": estimated_profit_usd,
                        "liquidity_usd": liquidity_usd,
                        "gas_price_gwei": gas_price_gwei,
                    },
                    decision={
                        "should_execute": False, "confidence": combined,
                        "reason": reason,
                    },
                )
            except Exception as e:
                logger.debug("WhatIfSimulator skip error: %s", e)

        # MetaLearner: store pending decision (outcome comes in train_on_trade_result)
        # Note: record_decision needs both decision+outcome, so we store pending here
        if self.meta_learner and should_execute:
            try:
                if not hasattr(self, "_pending_decisions"):
                    self._pending_decisions = {}
                self._pending_decisions[key] = {
                    "predicted_profit": profit_pred["predicted_profit_usd"],
                    "confidence": combined,
                    "model_scores": {
                        "profit": profit_score,
                        "risk": risk_inv,
                        "phantom": phantom_inv,
                        "chain": chain_quality,
                        "timing": timing_score,
                    },
                    "timestamp": time.time(),
                }
                # Evict old pending decisions (> 5 min)
                now = time.time()
                stale = [k for k, v in self._pending_decisions.items()
                         if now - v.get("timestamp", 0) > 300]
                for k in stale:
                    del self._pending_decisions[k]
            except Exception as e:
                logger.debug("MetaLearner pending store error: %s", e)

        return {
            "should_execute": should_execute,
            "confidence": str(combined),
            "predicted_profit_usd": str(profit_pred["predicted_profit_usd"]),
            "risk_score": str(risk_result["risk_score"]),
            "phantom_score": str(phantom_prob),
            "chain_quality": str(chain_quality),
            "timing_score": str(timing_score),
            "reason": reason,
            "factors": factors,
        }

    def get_chain_ranking(self) -> List[dict]:
        with self._chain_lock:
            chains = list(self._chain_stats.keys())

        results = []
        for chain in chains:
            stats = self._get_chain_stats(chain)
            # Use PhantomTracker count if it has more data than _chain_stats
            tracker_phantom_count = self.phantom_tracker.get_chain_phantom_count(chain)
            effective_phantom_opps = max(stats.get("phantom_opps", 0), tracker_phantom_count)
            quality = self.chain_evaluator.evaluate_chain(
                chain=chain,
                total_opportunities=stats.get("total_opps", 0),
                real_opportunities=stats.get("real_opps", 0),
                phantom_opportunities=effective_phantom_opps,
                total_trades=stats.get("total_trades", 0),
                successful_trades=stats.get("successful_trades", 0),
                total_profit_usd=stats.get("total_profit", 0.0),
                avg_spread_pct=stats.get("avg_spread", 0.0),
                avg_duration_sec=stats.get("avg_duration", 0.0),
                hourly_distribution=stats.get("hourly", None),
            )

            self.chain_evaluator.learn_chain_performance(
                chain=chain,
                total_opportunities=stats.get("total_opps", 0),
                real_opportunities=stats.get("real_opps", 0),
                phantom_opportunities=effective_phantom_opps,
                total_trades=stats.get("total_trades", 0),
                successful_trades=stats.get("successful_trades", 0),
                total_profit_usd=stats.get("total_profit", 0.0),
                avg_spread_pct=stats.get("avg_spread", 0.0),
                avg_duration_sec=stats.get("avg_duration", 0.0),
                hourly_distribution=stats.get("hourly", None),
            )

            results.append({
                "chain": chain,
                "quality_score": quality,
                "total_opportunities": stats.get("total_opps", 0),
                "real_opportunities": stats.get("real_opps", 0),
                "phantom_opportunities": effective_phantom_opps,
                "total_trades": stats.get("total_trades", 0),
                "successful_trades": stats.get("successful_trades", 0),
                "total_profit_usd": stats.get("total_profit", 0.0),
                "avg_spread_pct": stats.get("avg_spread", 0.0),
                "avg_duration_sec": stats.get("avg_duration", 0.0),
                "success_rate": stats.get("successful_trades", 0) / max(stats.get("total_trades", 1), 1),
                "is_enabled": quality > 0.2,
                "disabled_reason": "low quality score" if quality <= 0.2 else "",
            })

        results.sort(key=lambda x: x["quality_score"], reverse=True)
        return results

    def get_recommendations(self) -> List[dict]:
        ranking = self.get_chain_ranking()
        recs = []

        for chain_data in ranking:
            quality = chain_data["quality_score"]
            chain = chain_data["chain"]

            if quality < 0.2:
                recs.append({
                    "type": "disable_chain",
                    "target": chain,
                    "reason": f"Very low quality score ({quality:.2f}). "
                              f"{chain_data['phantom_opportunities']} phantom vs "
                              f"{chain_data['real_opportunities']} real opportunities.",
                    "confidence": str(min(1.0 - quality, 0.95)),
                    "impact": f"Stop wasting RPC calls on {chain}",
                })
            elif quality > 0.7 and not chain_data.get("is_enabled", True):
                recs.append({
                    "type": "enable_chain",
                    "target": chain,
                    "reason": f"High quality score ({quality:.2f}), "
                              f"success rate {chain_data['success_rate']:.0%}",
                    "confidence": str(quality),
                    "impact": f"More opportunities from {chain}",
                })

        return recs

    def get_model_stats(self) -> dict:
        avg_pred_ms = 0.0
        if self._train_durations:
            avg_pred_ms = sum(self._train_durations) / len(self._train_durations) * 1000

        # V1 model stats
        v1_stats = []
        v1_buf_size = 0
        v1_buf_cap = 0
        for m in self._models.values():
            v1_stats.append(m.get_stats())
            v1_buf_size += m.buffer.size
            v1_buf_cap += m.buffer.capacity

        # V2 model stats
        v2_stats = []
        v2_buf_size = 0
        v2_buf_cap = 0
        for name, m in self._v2_models.items():
            if hasattr(m, "get_stats"):
                v2_stats.append(m.get_stats())
            if hasattr(m, "buffer"):
                v2_buf_size += m.buffer.size
                v2_buf_cap += m.buffer.capacity

        # PhantomTracker stats
        pt_stats = self.phantom_tracker.get_stats()

        cpu_pct = self._process.cpu_percent(interval=None)
        mem_mb = self._process.memory_info().rss / 1024 / 1024

        return {
            "total_training_samples": self._total_training_samples,
            "total_predictions": self._total_predictions,
            "uptime_sec": time.time() - self._started_at,
            "replay_buffer_size": v1_buf_size + v2_buf_size,
            "replay_buffer_capacity": v1_buf_cap + v2_buf_cap,
            "models": v1_stats + v2_stats,
            "v1_models_count": len(self._models),
            "v2_models_count": len(self._v2_models),
            "cpu_usage_pct": cpu_pct,
            "memory_mb": mem_mb,
            "last_train_ms": self._last_train_time * 1000,
            "avg_prediction_ms": avg_pred_ms,
            "status": self._status,
            "phantom_tracker": pt_stats,
        }

    # V2 METHODS

    def feed_swap_data(self, swaps: list) -> dict:
        """
        Process incoming swap data from Go scanner.

        Each swap is a raw dict from the gRPC/HTTP bridge.
        Normalizes, stores in FeatureStore, and feeds cognition subsystems.
        """
        processed = 0

        for swap_raw in swaps:
            try:
                # Normalize
                normalized = _normalize_swap(swap_raw) if _normalize_swap else None
                if normalized is None:
                    continue

                # Store in FeatureStore
                if self.feature_store:
                    self.feature_store.add_swap(normalized)
                    processed += 1

                # Feed PhantomTracker with real pool activity
                try:
                    _pt_chain = getattr(normalized, "chain", "") or swap_raw.get("chain", "")
                    _pt_pool = getattr(normalized, "pool_address", "") or swap_raw.get("pool", swap_raw.get("pool_address", ""))
                    if _pt_chain and _pt_pool:
                        self.phantom_tracker.on_swap_observed(
                            chain=_pt_chain,
                            pool_address=_pt_pool,
                            timestamp=time.time(),
                        )
                except Exception:
                    pass  # best-effort, never block swap processing

                # Update native price tracker from swap
                try:
                    from brain_ml.collectors.swap_normalizer import update_native_price
                    update_native_price(normalized)
                except Exception:
                    pass

                # Feed pool aggregator
                if self.pool_aggregator and hasattr(normalized, "pool_address") and normalized.pool_address:
                    try:
                        self.pool_aggregator.update(normalized)
                    except Exception:
                        pass  # best-effort

                # Feed temporal buffer
                if self.temporal_buffer:
                    try:
                        self.temporal_buffer.add(normalized)
                    except Exception:
                        pass

                # Generate hypothesis from observation
                if self.hypothesis_engine:
                    spread_bps = swap_raw.get("spread_bps", 0)
                    self.hypothesis_engine.generate_from_observation({
                        "type": "spread_detected" if spread_bps > 10 else "swap",
                        "chain": swap_raw.get("chain", ""),
                        "pair": swap_raw.get("pair", ""),
                        "dex": swap_raw.get("dex", ""),
                        "spread_bps": spread_bps,
                        "amount_usd": swap_raw.get("amount_usd", 0),
                        "hour": int(time.time() / 3600) % 24,
                    })

                # Update opinion system
                if self.opinion_system:
                    pool_addr = swap_raw.get("pool", swap_raw.get("pool_address", ""))
                    if pool_addr:
                        self.opinion_system.update_opinion(
                            obj_type="pool",
                            address=pool_addr,
                            event={
                                "event_type": "swap",
                                "amount_usd": swap_raw.get("amount_usd", 0),
                                "spread_bps": swap_raw.get("spread_bps", 0),
                                "success": True,
                            },
                        )

                # V2 Model Training from Swap Data
                if self._v2_models:
                    try:
                        # Extract 20-dim features for SignalFilter
                        features_20 = None
                        if _extract_swap_features and normalized:
                            features_20 = _extract_swap_features(normalized)

                        spread_bps_val = swap_raw.get("spread_bps", 0)

                        # SignalFilter (20-dim): use model's learn_from_swap()
                        if features_20 is not None and "signal_filter" in self._v2_models:
                            was_real = spread_bps_val > 10  # > 0.1% spread
                            model = self._v2_models["signal_filter"]
                            if hasattr(model, "learn_from_swap"):
                                model.learn_from_swap(features_20, was_real=was_real)
                            else:
                                model.add_experience(features_20, np.array([float(was_real)]))

                        # SlippagePredictor (15-dim): use model's learn_from_swap()
                        if "slippage_predictor" in self._v2_models:
                            model = self._v2_models["slippage_predictor"]
                            slippage_bps = safe_float(getattr(normalized, "slippage_bps", 0.0))
                            if hasattr(model, "learn_from_swap"):
                                # Build 15-dim features from available swap data
                                slip_feats = np.zeros(15, dtype=np.float32)
                                slip_feats[0] = safe_float(getattr(normalized, "amount_in_usd", 0.0))
                                slip_feats[1] = safe_float(getattr(normalized, "pool_reserves_usd", 0.0))
                                slip_feats[2] = safe_float(getattr(normalized, "pool_reserves_usd", 0.0))
                                slip_feats[3] = safe_float(getattr(normalized, "pool_volume_1h", 0.0))
                                slip_feats[4] = safe_float(getattr(normalized, "pool_swap_count_1h", 0.0))
                                slip_feats[5] = safe_float(getattr(normalized, "chain_id", 0))
                                slip_feats[6] = safe_float(getattr(normalized, "dex_id", 0))
                                slip_feats[7] = float(int(time.time() / 3600) % 24)
                                slip_feats[8] = 1.0 if getattr(normalized, "is_stablecoin_pair", False) else 0.0
                                # [9-14] defaults to 0.0 (pool_age, fee_bps, ratio, etc.)
                                model.learn_from_swap(slip_feats, slippage_bps)

                        # PoolHealth (25-dim): use get_pool_features() + learn_from_pool_stats()
                        if "pool_health" in self._v2_models and self.pool_aggregator:
                            pool_addr_v2 = getattr(normalized, "pool", "") or swap_raw.get("pool_address", "")
                            if pool_addr_v2:
                                try:
                                    pool_feats = self.pool_aggregator.get_pool_features(pool_addr_v2)
                                    if pool_feats is not None:
                                        model = self._v2_models["pool_health"]
                                        if hasattr(model, "learn_from_pool_stats"):
                                            model.learn_from_pool_stats(pool_feats, health_score=1.0, category=0)
                                        else:
                                            target = np.zeros(5, dtype=np.float32)
                                            target[0] = 1.0  # healthy
                                            model.add_experience(pool_feats, target)
                                except Exception:
                                    pass

                        # BotDetector (12-dim): use model's learn_from_classification()
                        if "bot_detector" in self._v2_models:
                            model = self._v2_models["bot_detector"]
                            is_bot_val = bool(getattr(normalized, "is_bot", False))
                            if hasattr(model, "learn_from_classification"):
                                # Build 12-dim features from available swap data
                                bot_feats = np.zeros(12, dtype=np.float32)
                                amount = safe_float(getattr(normalized, "amount_in_usd", 0.0))
                                bot_feats[0] = 1.0 if (amount > 0 and amount == int(amount)) else 0.0  # is_round
                                bot_feats[1] = safe_float(getattr(normalized, "gas_price_percentile", 0.5))
                                bot_feats[2] = min(1.0, safe_float(getattr(normalized, "reaction_time_ms", 1000)) / 5000.0)
                                bot_feats[3] = 1.0 if getattr(normalized, "is_contract", False) else 0.0
                                bot_feats[4] = min(1.0, safe_float(getattr(normalized, "daily_tx_count", 0)) / 1000.0)
                                # [5-11] defaults to 0.0
                                model.learn_from_classification(bot_feats, is_bot_val)
                            elif features_20 is not None:
                                # Fallback: truncate 20-dim to 12-dim
                                model.add_experience(features_20[:12], np.array([float(is_bot_val)]))

                        # Shared real data from this swap
                        _s_chain = normalized.chain
                        _s_dex = normalized.dex
                        _s_amount = normalized.amount_in_usd
                        _s_gas = normalized.gas_cost_usd
                        _s_slip = normalized.slippage_bps
                        _s_reserves = normalized.pool_reserves_usd
                        _s_volume = normalized.pool_volume_1h
                        _s_swaps_1h = normalized.pool_swap_count_1h
                        _s_price = normalized.effective_price
                        _s_success = normalized.success
                        _s_is_bot = normalized.is_bot
                        _s_gas_gwei = safe_float(swap_raw.get("gas_price_gwei", 0.0))
                        _s_spread = safe_float(swap_raw.get("spread_bps", 0))
                        _s_hour = int(normalized.timestamp / 3600) % 24

                        # Get real pool stats from feature_store
                        _pool_stats = None
                        _pool_addr = normalized.pool_address
                        if self.feature_store and _pool_addr:
                            try:
                                _pool_stats = self.feature_store.get_pool_stats(_pool_addr)
                            except Exception:
                                pass

                        # Get real predictions from already-trained models
                        _real_health = 0.0
                        if self.pool_health_model and features_20 is not None:
                            try:
                                _ph = self.pool_health_model.predict(features_20[:self.pool_health_model.input_dim])
                                _real_health = float(_ph[0]) if _ph is not None else 0.0
                            except Exception:
                                pass

                        _real_timing_conf = 0.0
                        if self.timing_predictor and self.temporal_buffer:
                            try:
                                recent = self.temporal_buffer.get_recent_sequence(20)
                                if recent is not None and len(recent) >= 5:
                                    tp = self.timing_predictor.predict_timing(recent)
                                    _real_timing_conf = tp.get("confidence", 0.0)
                            except Exception:
                                pass

                        # GasOptimizer (15-dim): REAL swap gas data
                        if "gas_optimizer" in self._v2_models and GasOptimizerModel is not None:
                            model = self._v2_models["gas_optimizer"]
                            _ps_swaps = _pool_stats["swap_count_1h"] if _pool_stats else _s_swaps_1h
                            gas_feats = GasOptimizerModel.extract_gas_features(
                                base_fee_gwei=_s_gas_gwei,
                                median_gas_usd=_s_gas,
                                block_fullness_pct=0.0,  # not available from swap data
                                spread_pct=_s_spread / 100.0,
                                pool_reserve_usd=_s_reserves,
                                chain_id=hash(_s_chain) % 100,
                                hour_utc=_s_hour,
                                pending_tx_count=0,  # mempool data not available yet
                                trade_amount_usd=_s_amount,
                                expected_profit_usd=_s_spread * _s_amount / 10000.0,
                                gas_price_percentile=0.0,  # not available
                                recent_gas_trend=0.0,  # not available
                                is_priority_opp=_s_spread > 50,  # real: high spread = priority
                                competitor_count=int(_ps_swaps / 60) if _ps_swaps > 0 else 0,
                                block_time_sec=0.0,  # not available
                            )
                            # Real target: actual gas multiplier=1 (observed), net from real data
                            net_real = _s_amount * _s_spread / 10000.0 - abs(_s_slip) / 10000.0 * _s_amount - _s_gas
                            model.add_experience(
                                features=gas_feats,
                                target=np.array([1.0, net_real], dtype=np.float32),
                                weight=0.5,
                                category="real_swap",
                            )

                        # RouteEncoder (10-dim): REAL DEX characteristics
                        if "route_encoder" in self._v2_models and RouteEncoderModel is not None:
                            model = self._v2_models["route_encoder"]
                            _ps_vol = _pool_stats["volume_1h"] if _pool_stats else _s_volume
                            _ps_avg_slip = _pool_stats["avg_slippage"] if _pool_stats else abs(_s_slip)
                            dex_feats = np.array([
                                float(hash(_s_dex) % 1000) / 1000.0,
                                min(_s_gas / 10.0, 1.0),
                                1.0 if _s_success else 0.0,
                                min(abs(_s_slip) / 100.0, 1.0),
                                min(_s_amount / 10000.0, 1.0),
                                min(_s_reserves / 1e7, 1.0) if _s_reserves > 0 else 0.0,
                                float(_s_hour) / 24.0,
                                float(hash(_s_chain) % 100) / 100.0,
                                min(_ps_avg_slip / 100.0, 1.0),
                                min(_ps_vol / 1e6, 1.0) if _ps_vol > 0 else 0.0,
                            ], dtype=np.float32)
                            route_target = np.zeros(model.output_dim, dtype=np.float32)
                            route_target[0] = 1.0 if _s_success else 0.0
                            model.add_experience(
                                features=dex_feats,
                                target=route_target,
                                weight=0.5,
                                category="real_swap",
                            )

                        # MevDetector (8-dim): REAL slippage/gas anomaly data
                        if "mev_detector" in self._v2_models and MevDetectorModel is not None:
                            model = self._v2_models["mev_detector"]
                            abs_slip = abs(_s_slip)
                            _ps_swaps_1h = _pool_stats["swap_count_1h"] if _pool_stats else _s_swaps_1h
                            mev_feats = MevDetectorModel.extract_mev_features(
                                mempool_pending_count=0,  # mempool not available yet
                                mempool_gas_max_gwei=_s_gas_gwei,
                                known_mev_bots_active=_s_is_bot,
                                sandwich_pattern_detected=(abs_slip > 100 and _s_gas > 2.0),
                                same_pair_txs_in_block=int(_ps_swaps_1h / 60) if _ps_swaps_1h > 0 else 0,
                                block_builder_mev_rate=0.0,  # not available
                                time_since_last_mev_sec=0.0,  # not tracked yet
                                pool_mev_victim_rate=0.0,  # not tracked yet
                            )
                            # Real MEV signal from actual on-chain evidence
                            mev_signal = 0.0
                            if abs_slip > 200:
                                mev_signal = min(abs_slip / 500.0, 1.0)
                            if _s_is_bot:
                                mev_signal = max(mev_signal, 0.8)
                            if abs_slip > 50 and _s_gas > 5.0:
                                mev_signal = max(mev_signal, 0.6)
                            gas_mult_target = max(0.0, mev_signal * 0.5)
                            wait_target = 1.0 if mev_signal > 0.5 else 0.0
                            model.add_experience(
                                features=mev_feats,
                                target=np.array([mev_signal, gas_mult_target, wait_target], dtype=np.float32),
                                weight=0.5,
                                category="real_swap",
                            )

                        # ProfitEstimator (30-dim): REAL swap economics
                        if "profit_estimator" in self._v2_models and ProfitEstimatorModel is not None:
                            model = self._v2_models["profit_estimator"]
                            opp_feats = np.zeros(15, dtype=np.float32)
                            opp_feats[0] = min(_s_amount / 10000.0, 1.0)
                            opp_feats[1] = _s_spread / 100.0
                            opp_feats[2] = min(_s_gas / 10.0, 1.0)
                            opp_feats[3] = min(abs(_s_slip) / 100.0, 1.0)
                            opp_feats[4] = min(_s_reserves / 1e7, 1.0) if _s_reserves > 0 else 0.0
                            opp_feats[5] = min(_s_volume / 1e6, 1.0) if _s_volume > 0 else 0.0
                            opp_feats[6] = 1.0 if _s_success else 0.0
                            opp_feats[7] = min(_s_swaps_1h / 500.0, 1.0) if _s_swaps_1h > 0 else 0.0
                            opp_feats[8] = min(_s_gas_gwei / 100.0, 1.0) if _s_gas_gwei > 0 else 0.0
                            opp_feats[9] = min(abs(_s_price) / 100000.0, 1.0) if _s_price > 0 else 0.0
                            combined = ProfitEstimatorModel.build_combined_features(
                                opp_features=opp_feats,
                                slippage_pred_bps=_s_slip,
                                health_score=_real_health,
                                timing_confidence=_real_timing_conf,
                                gas_cost_usd=_s_gas,
                                spread_pct=_s_spread / 100.0,
                                liquidity_usd=_s_reserves,
                                volume_24h_usd=_s_volume * 24.0 if _s_volume > 0 else 0.0,
                                chain_id=hash(_s_chain) % 100,
                                dex_id=hash(_s_dex) % 50,
                                hour_utc=_s_hour,
                            )
                            # Real PnL from actual swap economics
                            real_pnl = _s_amount * _s_spread / 10000.0 - _s_amount * abs(_s_slip) / 10000.0 - _s_gas
                            model.add_experience(
                                features=combined,
                                target=np.array([real_pnl], dtype=np.float32),
                                weight=0.5,
                                category="real_swap",
                            )

                    except Exception as e:
                        logger.debug("V2 model training from swap error: %s", e)

                # PhantomDetector: proxy training from observed swaps
                try:
                    amount = safe_float(getattr(normalized, "amount_in_usd", 0.0))
                    spread_bps_pd = safe_float(swap_raw.get("spread_bps", 0))
                    chain_val = getattr(normalized, "chain", "")
                    hour_val = int(time.time() / 3600) % 24
                    reserves = safe_float(getattr(normalized, "pool_reserves_usd", 0.0))
                    # Real swap in pool with decent liquidity and reasonable spread = real
                    # High spread + low reserves = phantom pattern
                    is_real_swap = reserves > 5000 and spread_bps_pd < 500  # < 5% spread
                    target_val = 0.0 if is_real_swap else 0.8  # phantom if low liq or extreme spread
                    self.phantom_detector.add_experience(
                        features=opportunity_features(
                            chain=chain_val, opp_type="observed_swap",
                            spread_pct=spread_bps_pd / 100.0,
                            estimated_profit_usd=amount * spread_bps_pd / 10000.0,
                            liquidity_usd=reserves,
                            gas_price_gwei=safe_float(getattr(normalized, "gas_price_gwei", 10.0)),
                            hour_utc=hour_val,
                            detection_count=1, duration_ms=0,
                            tokens=[], dexes=[],
                        ),
                        target=np.array([target_val], dtype=np.float32),
                        weight=0.2,
                        category="swap_proxy",
                    )
                except Exception:
                    pass

                # CuriosityEngine: detect anomalies from swap data
                if self.curiosity_engine:
                    try:
                        pool_addr = swap_raw.get("pool", swap_raw.get("pool_address", ""))
                        spread_bps_c = swap_raw.get("spread_bps", 0)
                        # Anomalous spread (> 500 bps = 5%)
                        if spread_bps_c > 500 and pool_addr:
                            self.curiosity_engine.on_pool_anomaly(
                                pool_addr, f"extreme_spread_{spread_bps_c}bps",
                            )
                        # Bot detection trigger
                        is_bot_c = bool(getattr(normalized, "is_bot", False))
                        if is_bot_c:
                            sender = swap_raw.get("sender", "")
                            chain_c = swap_raw.get("chain", "")
                            if sender and chain_c:
                                self.curiosity_engine.on_profitable_bot_detected(sender, chain_c)
                    except Exception:
                        pass

            except Exception as e:
                logger.debug("feed_swap_data: skip bad swap: %s", e)

        return {
            "processed": processed,
            "feature_store_size": self.feature_store.size if self.feature_store else 0,
        }

    def evaluate_opportunity_v2(self, opportunity: dict, user_limits: Optional[dict] = None) -> dict:
        """
        V2 evaluation using 10-step ensemble pipeline.

        Falls back to V1 evaluate_opportunity() if EnsembleV2 is not available.

        Args:
            opportunity: dict with keys expected by BrainEnsembleV2.decide().
            user_limits: dict with trading limits (max_slippage_bps, etc.).

        Returns:
            Decision dict from the ensemble pipeline.
        """
        if self.ensemble_v2:
            limits = user_limits or {
                "max_slippage_bps": 300,
                "min_profit_usd": 5.0,
                "max_gas_usd": 50.0,
                "max_position_usd": 10000.0,
                "allowed_chains": [],
                "allowed_dexes": [],
            }
            try:
                result = self.ensemble_v2.decide(opportunity, limits)
                self._total_predictions += 1
                return result
            except Exception as e:
                logger.error("EnsembleV2 failed, falling back to V1: %s", e)

        # Fallback to V1
        return self.evaluate_opportunity(
            key=opportunity.get("key", ""),
            chain=opportunity.get("chain", ""),
            opp_type=opportunity.get("opp_type", "two_leg"),
            tokens=opportunity.get("tokens", []),
            dexes=opportunity.get("dexes", []),
            spread_pct=opportunity.get("spread_bps", 0) / 100.0,
            estimated_profit_usd=opportunity.get("amount_usd", 0),
            liquidity_usd=opportunity.get("reserves_from_usd", 0),
            gas_price_gwei=opportunity.get("gas_price_gwei", 0),
            hour_utc=int(time.time() / 3600) % 24,
            detection_count=opportunity.get("detection_count", 1),
            duration_ms=opportunity.get("duration_ms", 0),
        )

    def get_v2_stats(self) -> dict:
        """Get V2 subsystem statistics."""
        stats: Dict[str, object] = {}

        # Feature store
        if self.feature_store:
            stats["feature_store_size"] = self.feature_store.size
            stats["pools_tracked"] = (
                self.pool_aggregator._pools.__len__()
                if self.pool_aggregator and hasattr(self.pool_aggregator, "_pools")
                else 0
            )

        # Cognition
        if self.hypothesis_engine and hasattr(self.hypothesis_engine, "get_stats"):
            stats["hypotheses"] = self.hypothesis_engine.get_stats()

        if self.opinion_system and hasattr(self.opinion_system, "get_stats"):
            op_stats = self.opinion_system.get_stats()
            stats["opinions_count"] = op_stats.get("total_entities", 0)

        if self.what_if_simulator and hasattr(self.what_if_simulator, "get_stats"):
            stats["what_if"] = self.what_if_simulator.get_stats()

        if self.meta_learner and hasattr(self.meta_learner, "get_stats"):
            stats["meta_learner"] = self.meta_learner.get_stats()

        if self.curiosity_engine and hasattr(self.curiosity_engine, "get_stats"):
            stats["curiosity"] = self.curiosity_engine.get_stats()

        if self.ensemble_v2 and hasattr(self.ensemble_v2, "get_stats"):
            stats["ensemble_pipeline"] = self.ensemble_v2.get_stats()

        # Training
        if self.curriculum and hasattr(self.curriculum, "get_difficulty"):
            stats["curriculum_difficulty"] = self.curriculum.get_difficulty()

        stats["v2_models_count"] = len(self._v2_models)
        stats["total_models"] = len(self._models) + len(self._v2_models)

        return stats


    def _training_loop(self) -> None:
        logger.info("Training loop started")
        while not self._stop_event.is_set():
            try:
                start = time.time()
                total_loss = 0.0
                trained = 0

                # V1 models
                for name, model in self._models.items():
                    if model.buffer.size >= self.config.min_samples_to_train:
                        loss = model.train_step(
                            epochs=self.config.epochs_per_train,
                            recency_bias=0.5,
                        )
                        if loss is not None:
                            total_loss += loss
                            trained += 1
                    time.sleep(0.001)

                # V2 models (same training interface via BaseModel)
                for name, model in self._v2_models.items():
                    if hasattr(model, "buffer") and hasattr(model, "train_step"):
                        if model.buffer.size >= self.config.min_samples_to_train:
                            try:
                                loss = model.train_step(
                                    epochs=self.config.epochs_per_train,
                                    recency_bias=0.5,
                                )
                                if loss is not None:
                                    total_loss += loss
                                    trained += 1
                            except Exception as e:
                                logger.debug("V2 train_step %s error: %s", name, e)
                    time.sleep(0.001)

                elapsed = time.time() - start
                self._last_train_time = elapsed

                self._train_durations.append(elapsed)
                if len(self._train_durations) > 100:
                    self._train_durations = self._train_durations[-100:]

                if trained > 0:
                    logger.debug(f"Training step: {trained} models, "
                                f"avg_loss={total_loss/trained:.4f}, "
                                f"time={elapsed*1000:.1f}ms")

                if self._total_training_samples % 100 == 0:
                    self.get_chain_ranking()

            except Exception as e:
                logger.error(f"Training loop error: {e}")

            self._stop_event.wait(timeout=self.config.train_interval_sec)

        logger.info("Training loop stopped")

    def _autosave_loop(self) -> None:
        logger.info("Autosave loop started")
        while not self._stop_event.is_set():
            self._stop_event.wait(timeout=self.config.autosave_interval_sec)
            if not self._stop_event.is_set():
                try:
                    self._save_all_models()
                except Exception as e:
                    logger.error(f"Autosave error: {e}")

        logger.info("Autosave loop stopped")

    def _gc_loop(self) -> None:
        logger.info("GC loop started")
        while not self._stop_event.is_set():
            self._stop_event.wait(timeout=self.config.gc_interval_sec)
            if not self._stop_event.is_set():
                gc.collect()
                if torch.cuda.is_available():
                    torch.cuda.empty_cache()

        logger.info("GC loop stopped")

    def _cognitive_loop(self) -> None:
        """Run cognitive processes every 10 seconds."""
        logger.info("Cognitive loop started")
        while not self._stop_event.is_set():
            try:
                # 1. WhatIfSimulator: process queue + feed results to models
                if self.what_if_simulator:
                    try:
                        results = self.what_if_simulator.process_queue()
                        if results:
                            logger.debug("WhatIf: processed %d simulations", len(results))
                            # Feed learning signals back to models
                            for sim_result in results:
                                try:
                                    signal = getattr(sim_result, "learning_signal", "")
                                    value = getattr(sim_result, "learning_value", 0.0)
                                    sim_profit = getattr(sim_result, "simulated_profit", 0.0)
                                    actual_profit = getattr(sim_result, "actual_profit", 0.0)
                                    sim_type = getattr(sim_result, "type", "")

                                    # Use regret signals to train profit predictor
                                    if sim_type == "REGRET" and value > 0.3:
                                        if "missed_profit" in signal:
                                            # We skipped a profitable opportunity
                                            self.profit_predictor.learn_from_simulation(
                                                chain="unknown", opp_type="two_leg",
                                                spread_pct=0.0,
                                                estimated_profit_usd=abs(sim_profit),
                                                simulated_profit_usd=sim_profit,
                                                liquidity_usd=0.0, gas_price_gwei=0.0,
                                                hour_utc=int(time.time() / 3600) % 24,
                                                detection_count=1, duration_ms=0,
                                                tokens=[], dexes=[], sim_success=sim_profit > 0,
                                            )
                                    # Use alternative signals for risk assessor
                                    if sim_type == "ALTERNATIVE" and value > 0.3:
                                        variant = getattr(sim_result, "variant", "")
                                        improvement = getattr(sim_result, "improvement", 0.0)
                                        if improvement > 1.0:
                                            logger.info(
                                                "WhatIf: variant=%s would improve by $%.2f",
                                                variant, improvement,
                                            )
                                except Exception:
                                    pass
                    except Exception as e:
                        logger.debug("WhatIf error: %s", e)

                # 2. MetaLearner: evaluate + apply adaptive LRs to models
                if self.meta_learner:
                    try:
                        self.meta_learner.evaluate_and_adapt()
                        # Apply adaptive learning rates to V2 models
                        _all_models = {**self._models, **self._v2_models}
                        for model_key, new_lr in self.meta_learner.adaptive_lr.items():
                            # Map MetaLearner keys to actual model names
                            model_map = {
                                "signal_filter": "signal_filter",
                                "slippage": "slippage_predictor",
                                "pool_health": "pool_health",
                                "timing": "timing_predictor",
                                "profit": "profit_estimator",
                                "gas": "gas_optimizer",
                                "bot": "bot_detector",
                                "route": "route_encoder",
                            }
                            actual_name = model_map.get(model_key, model_key)
                            model = _all_models.get(actual_name)
                            if model and hasattr(model, "_optimizer"):
                                for param_group in model._optimizer.param_groups:
                                    if abs(param_group["lr"] - new_lr) > 1e-8:
                                        param_group["lr"] = new_lr
                        # Auto-checkpoint on degradation
                        if (self.meta_learner._last_accuracy < 0.3
                                and self.meta_learner._total_rollbacks > 0):
                            self.meta_learner.restore_checkpoint(_all_models)
                            logger.warning("MetaLearner: auto-restored from checkpoint")
                    except Exception as e:
                        logger.debug("MetaLearner error: %s", e)

                # 3. HypothesisEngine: test + use confirmed for learning
                if self.hypothesis_engine and self.feature_store:
                    try:
                        active = self.hypothesis_engine.get_active()[:5]
                        recent = self.feature_store.get_recent(100)
                        observations = [
                            {
                                "type": "swap",
                                "spread_bps": getattr(s, "spread_bps", 0),
                                "chain": getattr(s, "chain", ""),
                                "dex": getattr(s, "dex", ""),
                                "pair": getattr(s, "pair", ""),
                                "amount_usd": getattr(s, "amount_usd", 0),
                                "hour": getattr(s, "hour", 0),
                            }
                            for s in recent[-20:]
                        ]
                        for h in active:
                            result = self.hypothesis_engine.test_hypothesis(h, observations)
                            # If hypothesis just confirmed, feed to OpinionSystem
                            if (result and hasattr(result, "new_status")
                                    and result.new_status == "CONFIRMED"
                                    and self.opinion_system):
                                desc = h.description.lower() if hasattr(h, "description") else ""
                                h_type = h.type if hasattr(h, "type") else ""
                                if "profitable" in desc and hasattr(h, "chain"):
                                    self.opinion_system.update_opinion(
                                        "dex", getattr(h, "dex", "unknown"), {
                                            "event_type": "hypothesis_confirmed",
                                            "profit_usd": 1.0,
                                            "success": True,
                                        },
                                    )
                    except Exception as e:
                        logger.debug("Hypothesis testing error: %s", e)

                # 4. CuriosityEngine: pick + investigate tasks
                if self.curiosity_engine:
                    try:
                        task = self.curiosity_engine.get_next_task()
                        if task:
                            self._investigate_curiosity_task(task)
                    except Exception as e:
                        logger.debug("Curiosity error: %s", e)

                # 5. CuriosityEngine: feed idle event if nothing happening
                if self.curiosity_engine and self._total_training_samples > 0:
                    try:
                        if time.time() - self._last_train_time > 120:
                            self.curiosity_engine.on_idle()
                    except Exception:
                        pass

                # 6. Periodic MetaLearner checkpoint
                if self.meta_learner and self._total_training_samples % 500 == 0:
                    try:
                        _all_models = {**self._models, **self._v2_models}
                        self.meta_learner.save_checkpoint(_all_models)
                    except Exception:
                        pass

            except Exception as e:
                logger.error("Cognitive loop error: %s", e)

            self._stop_event.wait(timeout=10.0)

        logger.info("Cognitive loop stopped")

    def _investigate_curiosity_task(self, task) -> None:
        """Execute a curiosity task — investigate unknown entities."""
        task_type = getattr(task, "type", "")
        target = getattr(task, "target", "")
        chain = getattr(task, "chain", "")

        try:
            if task_type == "anomaly" and self.pool_aggregator:
                # Investigate pool anomaly: get features and check health
                pool_feats = self.pool_aggregator.get_pool_features(target)
                if pool_feats is not None and "pool_health" in self._v2_models:
                    model = self._v2_models["pool_health"]
                    if hasattr(model, "predict_health"):
                        health = model.predict_health(pool_feats)
                        if health < 0.3:
                            logger.warning(
                                "Curiosity: pool %s unhealthy (score=%.2f)",
                                target, health,
                            )
                            if self.opinion_system:
                                self.opinion_system.update_opinion("pool", target, {
                                    "event_type": "curiosity_investigation",
                                    "success": False,
                                    "profit_usd": -1.0,
                                })

            elif task_type == "retrain":
                # Retrain degraded model
                model = self._v2_models.get(target) or self._models.get(target)
                if model and hasattr(model, "train_step"):
                    model.train_step(epochs=3)
                    logger.info("Curiosity: retrained model %s (3 epochs)", target)

            elif task_type == "competitor" and "bot_detector" in self._v2_models:
                logger.info("Curiosity: noted competitor bot %s on %s", target, chain)

            elif task_type == "dex":
                logger.info("Curiosity: noted new DEX %s on %s", target, chain)
                if self.opinion_system:
                    self.opinion_system.init_neutral("dex", f"{chain}:{target}")

            elif task_type == "explore":
                logger.debug("Curiosity: idle exploration task")

        except Exception as e:
            logger.debug("Curiosity task investigation error: %s", e)

    def _batch_training_loop(self) -> None:
        """Batch training every 10 minutes using BatchTrainer."""
        logger.info("Batch training loop started")
        while not self._stop_event.is_set():
            self._stop_event.wait(timeout=600.0)  # 10 min
            if self._stop_event.is_set():
                break
            try:
                if (self.batch_trainer
                        and self.feature_store
                        and self.feature_store.size > 50):
                    stats = self.batch_trainer.train_batch()
                    if stats:
                        logger.info("Batch training completed: %s", stats)

                # TimingPredictor (LSTM): train from temporal buffer
                if ("timing_predictor" in self._v2_models
                        and self.temporal_buffer
                        and hasattr(self.temporal_buffer, "_buffers")):
                    try:
                        tp_model = self._v2_models["timing_predictor"]
                        trained = 0
                        # Iterate over pools with enough data
                        with self.temporal_buffer._lock:
                            pool_addrs = [
                                addr for addr, buf in self.temporal_buffer._buffers.items()
                                if len(buf) >= 10
                            ]
                        for pool_addr in pool_addrs:
                            if trained >= 100:
                                break
                            seq = self.temporal_buffer.get_sequence(pool_addr, seq_len=20)
                            # Heuristic label: compare last 2 spread values
                            if seq[-1][3] > seq[-2][3] * 1.01:
                                direction = 0  # EXPAND
                            elif seq[-1][3] < seq[-2][3] * 0.99:
                                direction = 2  # CONTRACT
                            else:
                                direction = 1  # STABLE
                            # Wait time heuristic: based on spread velocity
                            wait_ms = max(0.0, 1000.0 * abs(seq[-1][3] - seq[-2][3]))
                            tp_model.learn_from_sequence(
                                sequence=seq,
                                actual_direction=direction,
                                actual_wait_ms=wait_ms,
                            )
                            trained += 1
                        if trained > 0:
                            logger.info("TimingPredictor: fed %d sequences from temporal buffer", trained)
                    except Exception as e:
                        logger.debug("TimingPredictor batch training error: %s", e)

            except Exception as e:
                logger.error("Batch training error: %s", e)

        logger.info("Batch training loop stopped")

    # CHAIN STATS (IN-MEMORY AGGREGATION)

    def _update_chain_stats(
        self, chain: str, opp_type: str, spread_pct: float,
        profit_usd: float, duration_ms: int, is_real: bool, hour_utc: int,
    ) -> None:
        with self._chain_lock:
            if chain not in self._chain_stats:
                self._chain_stats[chain] = {
                    "total_opps": 0,
                    "real_opps": 0,
                    "phantom_opps": 0,
                    "total_trades": 0,
                    "successful_trades": 0,
                    "total_profit": 0.0,
                    "spread_sum": 0.0,
                    "duration_sum": 0.0,
                    "hourly": [0] * 24,
                }

            stats = self._chain_stats[chain]
            stats["total_opps"] += 1
            if is_real:
                stats["real_opps"] += 1
            else:
                stats["phantom_opps"] += 1
            stats["spread_sum"] += abs(spread_pct)
            stats["duration_sum"] += duration_ms / 1000.0
            if 0 <= hour_utc < 24:
                stats["hourly"][hour_utc] += 1

            total = stats["total_opps"]
            stats["avg_spread"] = stats["spread_sum"] / total
            stats["avg_duration"] = stats["duration_sum"] / total

    def _record_trade_result(self, chain: str, success: bool, profit_usd: float) -> None:
        with self._chain_lock:
            if chain not in self._chain_stats:
                self._chain_stats[chain] = {
                    "total_opps": 0, "real_opps": 0, "phantom_opps": 0,
                    "total_trades": 0, "successful_trades": 0, "total_profit": 0.0,
                    "spread_sum": 0.0, "duration_sum": 0.0, "hourly": [0] * 24,
                    "avg_spread": 0.0, "avg_duration": 0.0,
                }
            stats = self._chain_stats[chain]
            stats["total_trades"] += 1
            if success:
                stats["successful_trades"] += 1
            stats["total_profit"] += profit_usd

    def _build_signal_features(
        self,
        chain: str,
        spread_pct: float,
        estimated_profit_usd: float,
        liquidity_usd: float,
        gas_price_gwei: float,
        hour_utc: int,
        detection_count: int,
        duration_ms: int,
    ) -> np.ndarray:
        import math
        chain_hash = hash(chain) % 1000 / 1000.0
        hour_sin = math.sin(2.0 * math.pi * hour_utc / 24.0)
        hour_cos = math.cos(2.0 * math.pi * hour_utc / 24.0)
        return np.array([
            chain_hash,
            min(abs(estimated_profit_usd) / 1000.0, 1.0),
            min(abs(estimated_profit_usd) / 1000.0, 1.0),  # actual ~= expected pre-trade
            min(spread_pct / 100.0, 1.0),
            min(spread_pct / 100.0, 1.0),
            0.0,  # gas_used (unknown pre-trade)
            min(gas_price_gwei / 200.0, 1.0),
            0.0,  # exec_time (unknown pre-trade)
            0.5,  # success (uncertain)
            hour_sin,
            hour_cos,
            0.4,  # n_tokens norm
            0.4,  # n_dexes norm
            min(abs(spread_pct / max(estimated_profit_usd, 0.01)), 5.0) / 5.0,
            0.0,  # slippage_diff (unknown)
            0.0,  # gas_cost_est (unknown)
            np.log1p(liquidity_usd) / 25.0,
            0.0,
            min(detection_count / 50.0, 1.0),
            min(duration_ms / 600000.0, 1.0),
        ], dtype=np.float32)

    def _get_chain_stats(self, chain: str) -> dict:
        with self._chain_lock:
            return dict(self._chain_stats.get(chain, {
                "total_opps": 0, "real_opps": 0, "phantom_opps": 0,
                "total_trades": 0, "successful_trades": 0, "total_profit": 0.0,
                "avg_spread": 0.0, "avg_duration": 0.0, "hourly": [0] * 24,
            }))

    # PERSISTENCE

    def _save_all_models(self) -> int:
        total_size = 0

        # V1 models
        for name, model in self._models.items():
            path = os.path.join(self.config.models_dir, f"{name}.pt")
            try:
                size = model.save(path)
                total_size += size
            except Exception as e:
                logger.error(f"Failed to save {name}: {e}")

        # V2 models
        for name, model in self._v2_models.items():
            path = os.path.join(self.config.models_dir, f"v2_{name}.pt")
            if hasattr(model, "save"):
                try:
                    size = model.save(path)
                    total_size += size if size else 0
                except Exception as e:
                    logger.error("Failed to save V2 %s: %s", name, e)

        # V2 cognition state
        if self.opinion_system and hasattr(self.opinion_system, "save_opinions"):
            try:
                path = os.path.join(self.config.models_dir, "opinions.npz")
                self.opinion_system.save_opinions(path)
            except Exception as e:
                logger.debug("Failed to save opinions: %s", e)

        if self.meta_learner and hasattr(self.meta_learner, "save_checkpoint"):
            try:
                self.meta_learner.save_checkpoint({**self._models, **self._v2_models})
            except Exception as e:
                logger.debug("Failed to save meta_learner checkpoint: %s", e)

        size_mb = total_size / 1024 / 1024
        _total_count = len(self._models) + len(self._v2_models)
        logger.info("Models saved: %.2f MB total (%d models)", size_mb, _total_count)

        if size_mb > self.config.max_model_size_mb:
            logger.warning(f"Total model size {size_mb:.2f}MB exceeds limit "
                          f"{self.config.max_model_size_mb}MB")

        return total_size

    def _load_all_models(self) -> int:
        loaded = 0

        # V1 models
        for name, model in self._models.items():
            path = os.path.join(self.config.models_dir, f"{name}.pt")
            if model.load(path):
                loaded += 1

        # V2 models
        v2_loaded = 0
        for name, model in self._v2_models.items():
            path = os.path.join(self.config.models_dir, f"v2_{name}.pt")
            if hasattr(model, "load"):
                try:
                    if model.load(path):
                        v2_loaded += 1
                except Exception as e:
                    logger.debug("V2 load %s: %s", name, e)

        # V2 cognition state
        if self.opinion_system and hasattr(self.opinion_system, "load_opinions"):
            try:
                path = os.path.join(self.config.models_dir, "opinions.npz")
                if os.path.exists(path):
                    self.opinion_system.load_opinions(path)
            except Exception as e:
                logger.debug("Failed to load opinions: %s", e)

        if self.meta_learner and hasattr(self.meta_learner, "restore_checkpoint"):
            try:
                self.meta_learner.restore_checkpoint({**self._models, **self._v2_models})
            except Exception as e:
                logger.debug("Failed to restore meta_learner checkpoint: %s", e)

        total = loaded + v2_loaded
        if total > 0:
            _all_count = len(self._models) + len(self._v2_models)
            logger.info("Loaded %d/%d models from disk (V1=%d, V2=%d)",
                        total, _all_count, loaded, v2_loaded)
        else:
            logger.info("No saved models found, starting fresh")

        return total
