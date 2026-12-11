"""
NEUROARB Contract Executor -- Brain gRPC Client

Async gRPC client connecting to the brain_ml Python server.
Primary transport: Unix socket for minimal latency.
Fallback transport: TCP localhost:50051.

Circuit breaker pattern: after 5 consecutive failures, enters a
10-second cooldown period during which all calls return graceful
defaults (neutral scores, empty dicts) instead of hammering the server.

All monetary values are passed as strings to preserve decimal precision.
"""

import asyncio
import logging
import os
import sys
import time
from dataclasses import dataclass, field
from decimal import Decimal
from typing import Any, Dict, List, Optional, Tuple

import grpc
import grpc.aio

# Import generated protobuf stubs from the brain_ml package.
# The stubs live at brain_ml/proto/ relative to the neuroarb project root.
# We add that root to sys.path so the import `brain_ml.proto.*` resolves.
_PROJECT_ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
if _PROJECT_ROOT not in sys.path:
    sys.path.insert(0, _PROJECT_ROOT)

from brain_ml.proto import brain_pb2, brain_pb2_grpc  # noqa: E402

logger = logging.getLogger("contract_executor.grpc_client")

# Constants
DEFAULT_UNIX_ADDRESS = "unix:///tmp/neuroarb_brain.sock"
DEFAULT_TCP_ADDRESS = "localhost:50051"

RPC_TIMEOUT_SEC: float = 5.0
CIRCUIT_BREAKER_THRESHOLD: int = 5
CIRCUIT_BREAKER_COOLDOWN_SEC: float = 10.0

# Channel options tuned for low-latency same-host communication.
_CHANNEL_OPTIONS = [
    ("grpc.keepalive_time_ms", 10_000),
    ("grpc.keepalive_timeout_ms", 5_000),
    ("grpc.keepalive_permit_without_calls", 1),
    ("grpc.max_send_message_length", 16 * 1024 * 1024),
    ("grpc.max_receive_message_length", 16 * 1024 * 1024),
]


@dataclass
class _CircuitBreaker:
    """Lightweight circuit breaker tracking consecutive gRPC failures."""

    threshold: int = CIRCUIT_BREAKER_THRESHOLD
    cooldown_sec: float = CIRCUIT_BREAKER_COOLDOWN_SEC
    consecutive_failures: int = 0
    last_failure_time: float = 0.0
    is_open: bool = False

    def record_success(self) -> None:
        """Reset failure counter on a successful call."""
        self.consecutive_failures = 0
        if self.is_open:
            self.is_open = False
            logger.info("Circuit breaker closed: brain gRPC recovered")

    def record_failure(self) -> None:
        """Increment failure counter; open breaker if threshold exceeded."""
        self.consecutive_failures += 1
        self.last_failure_time = time.monotonic()
        if self.consecutive_failures >= self.threshold and not self.is_open:
            self.is_open = True
            logger.warning(
                "Circuit breaker OPEN: %d consecutive brain gRPC failures, "
                "cooldown %.1fs",
                self.consecutive_failures,
                self.cooldown_sec,
            )

    def allow_request(self) -> bool:
        """Return True if a request is allowed (breaker closed or cooldown elapsed)."""
        if not self.is_open:
            return True
        elapsed = time.monotonic() - self.last_failure_time
        if elapsed >= self.cooldown_sec:
            logger.info(
                "Circuit breaker half-open: attempting reconnect after %.1fs cooldown",
                elapsed,
            )
            return True
        return False


class BrainGrpcClient:
    """Async gRPC client for the brain_ml neural network server.

    Connects to the brain over a Unix domain socket (primary) or TCP (fallback).
    All public methods are async and handle connection errors gracefully via
    a circuit breaker pattern.

    Usage::

        client = BrainGrpcClient()
        connected = await client.connect()
        if connected:
            decision = await client.evaluate_opportunity({...})
        await client.close()
    """

    def __init__(self, address: str = DEFAULT_UNIX_ADDRESS) -> None:
        self._primary_address: str = address
        self._fallback_address: str = f"dns:///{DEFAULT_TCP_ADDRESS}"
        self._channel: Optional[grpc.aio.Channel] = None
        self._stub: Optional[brain_pb2_grpc.BrainMLStub] = None
        self._connected: bool = False
        self._breaker = _CircuitBreaker()
        self._active_address: Optional[str] = None

    # Connection lifecycle

    async def connect(self) -> bool:
        """Establish a gRPC channel to the brain server.

        Tries the primary address first (Unix socket). If that fails,
        falls back to TCP on localhost:50051.

        Returns:
            True if connection and health check succeeded, False otherwise.
        """
        # Try primary (Unix socket)
        ok = await self._try_connect(self._primary_address)
        if ok:
            return True

        # Try fallback (TCP)
        logger.warning(
            "Primary brain address %s unreachable, trying TCP fallback %s",
            self._primary_address,
            self._fallback_address,
        )
        ok = await self._try_connect(self._fallback_address)
        if ok:
            return True

        logger.error("Failed to connect to brain gRPC on both primary and fallback")
        return False

    async def _try_connect(self, address: str) -> bool:
        """Attempt connection to a single address and verify with HealthCheck."""
        try:
            await self._close_channel()

            channel = grpc.aio.insecure_channel(address, options=_CHANNEL_OPTIONS)
            stub = brain_pb2_grpc.BrainMLStub(channel)

            # Verify the server is alive with a health check.
            resp = await stub.HealthCheck(
                brain_pb2.HealthRequest(),
                timeout=RPC_TIMEOUT_SEC,
            )
            if resp.healthy:
                self._channel = channel
                self._stub = stub
                self._connected = True
                self._active_address = address
                self._breaker.record_success()
                logger.info(
                    "Connected to brain gRPC at %s (version=%s, models=%d, status=%s)",
                    address,
                    resp.version,
                    resp.models_loaded,
                    resp.status,
                )
                return True
            else:
                logger.warning(
                    "Brain gRPC at %s responded but is unhealthy: status=%s",
                    address,
                    resp.status,
                )
                await channel.close()
                return False

        except grpc.aio.AioRpcError as e:
            logger.warning(
                "Brain gRPC connection to %s failed: code=%s detail=%s",
                address,
                e.code(),
                e.details(),
            )
            return False
        except Exception as e:
            logger.warning(
                "Brain gRPC connection to %s failed: %s: %s",
                address,
                type(e).__name__,
                e,
            )
            return False

    async def close(self) -> None:
        """Gracefully close the gRPC channel."""
        await self._close_channel()
        logger.info("Brain gRPC client closed")

    async def _close_channel(self) -> None:
        """Close the underlying channel if it exists."""
        if self._channel is not None:
            try:
                await self._channel.close()
            except Exception:
                pass
            self._channel = None
            self._stub = None
            self._connected = False
            self._active_address = None

    def is_connected(self) -> bool:
        """Return True if the client believes it has an active connection."""
        return self._connected and self._stub is not None

    # Internal RPC helper

    async def _call(self, method_name: str, request: Any, timeout: float = RPC_TIMEOUT_SEC) -> Any:
        """Execute a gRPC unary call with circuit breaker and auto-reconnect.

        Args:
            method_name: Name of the gRPC stub method (e.g. ``"EvaluateOpportunity"``).
            request: Protobuf request message.
            timeout: Per-call timeout in seconds.

        Returns:
            The protobuf response.

        Raises:
            ConnectionError: If circuit breaker is open or channel is dead.
            grpc.aio.AioRpcError: On gRPC transport errors after reconnect attempt.
        """
        if not self._breaker.allow_request():
            raise ConnectionError(
                f"Circuit breaker open: {self._breaker.consecutive_failures} "
                f"consecutive failures, cooldown {self._breaker.cooldown_sec}s"
            )

        if not self.is_connected():
            reconnected = await self.connect()
            if not reconnected:
                self._breaker.record_failure()
                raise ConnectionError("Cannot reconnect to brain gRPC")

        try:
            method = getattr(self._stub, method_name)
            response = await method(request, timeout=timeout)
            self._breaker.record_success()
            return response
        except grpc.aio.AioRpcError as e:
            self._breaker.record_failure()
            self._connected = False
            logger.error(
                "Brain gRPC %s failed: code=%s detail=%s",
                method_name,
                e.code(),
                e.details(),
            )
            raise
        except Exception as e:
            self._breaker.record_failure()
            self._connected = False
            logger.error(
                "Brain gRPC %s unexpected error: %s: %s",
                method_name,
                type(e).__name__,
                e,
            )
            raise

    # Public API: Evaluate Opportunity

    async def evaluate_opportunity(self, opportunity_data: Dict[str, Any]) -> Dict[str, Any]:
        """Ask the brain to evaluate an arbitrage opportunity.

        Args:
            opportunity_data: Dict with keys matching EvaluateRequest fields:
                key, chain, type, tokens (list), dexes (list),
                spread_pct, estimated_profit_usd, liquidity_usd,
                gas_price_gwei, hour_utc, detection_count, duration_ms.

        Returns:
            Dict with decision fields:
                action ("EXECUTE" | "SKIP" | "WAIT"),
                confidence (str, 0.0-1.0),
                predicted_slippage_bps (str),
                expected_profit (str),
                gas_params (dict with fee_optimized_gwei, estimated_gas_cost_usd),
                risk_score (str), phantom_score (str), chain_quality (str),
                timing_score (str), reason (str), factors (list of dicts).
        """
        try:
            request = brain_pb2.EvaluateRequest(
                key=str(opportunity_data.get("key", "")),
                chain=str(opportunity_data.get("chain", "")),
                type=str(opportunity_data.get("type", "")),
                tokens=list(opportunity_data.get("tokens", [])),
                dexes=list(opportunity_data.get("dexes", [])),
                spread_pct=str(opportunity_data.get("spread_pct", "0")),
                estimated_profit_usd=str(opportunity_data.get("estimated_profit_usd", "0")),
                liquidity_usd=str(opportunity_data.get("liquidity_usd", "0")),
                gas_price_gwei=str(opportunity_data.get("gas_price_gwei", "0")),
                hour_utc=int(opportunity_data.get("hour_utc", 0)),
                detection_count=int(opportunity_data.get("detection_count", 0)),
                duration_ms=int(opportunity_data.get("duration_ms", 0)),
            )

            # Use V2 endpoint for richer response (slippage, gas params).
            resp = await self._call("EvaluateOpportunityV2", request)

            # Determine action from the V2 response.
            action = "SKIP"
            if resp.should_execute:
                action = "EXECUTE"
            elif _safe_float(resp.confidence) > 0.3:
                action = "WAIT"

            factors = []
            for f in resp.factors:
                factors.append({
                    "name": f.name,
                    "value": f.value,
                    "weight": f.weight,
                    "contribution": f.contribution,
                })

            return {
                "action": action,
                "confidence": resp.confidence,
                "predicted_slippage_bps": resp.slippage_predicted_bps,
                "expected_profit": resp.net_profit_usd or resp.predicted_profit_usd,
                "gas_params": {
                    "fee_optimized_gwei": resp.fee_optimized_gwei,
                    "estimated_gas_cost_usd": "0",
                },
                "risk_score": resp.risk_score,
                "phantom_score": resp.phantom_score,
                "chain_quality": resp.chain_quality,
                "timing_score": resp.timing_score,
                "reason": resp.reason,
                "factors": factors,
                "signal_quality": resp.signal_quality,
                "pool_health_score": resp.pool_health_score,
                "bot_competition": resp.bot_competition,
                "pipeline_steps_passed": resp.pipeline_steps_passed,
                "pipeline_steps_total": resp.pipeline_steps_total,
            }

        except (ConnectionError, grpc.aio.AioRpcError) as e:
            logger.warning("evaluate_opportunity degraded: %s", e)
            return _neutral_decision(str(e))
        except Exception as e:
            logger.error("evaluate_opportunity unexpected error: %s: %s", type(e).__name__, e)
            return _neutral_decision(str(e))

    # Public API: Report Trade Result

    async def report_trade_result(self, trade_data: Dict[str, Any]) -> bool:
        """Report a trade result back to the brain for learning.

        Args:
            trade_data: Dict with keys matching TradeResultEvent fields:
                opportunity_key, chain, type, tokens, dexes, success,
                expected_profit_usd, actual_profit_usd, expected_slippage,
                actual_slippage, gas_used, gas_price_gwei,
                execution_time_ms, failure_reason, timestamp_ms.

        Returns:
            True if the brain accepted the training data.
        """
        try:
            request = brain_pb2.TradeResultEvent(
                opportunity_key=str(trade_data.get("opportunity_key", "")),
                chain=str(trade_data.get("chain", "")),
                type=str(trade_data.get("type", "")),
                tokens=list(trade_data.get("tokens", [])),
                dexes=list(trade_data.get("dexes", [])),
                success=bool(trade_data.get("success", False)),
                expected_profit_usd=str(trade_data.get("expected_profit_usd", "0")),
                actual_profit_usd=str(trade_data.get("actual_profit_usd", "0")),
                expected_slippage=str(trade_data.get("expected_slippage", "0")),
                actual_slippage=str(trade_data.get("actual_slippage", "0")),
                gas_used=str(trade_data.get("gas_used", "0")),
                gas_price_gwei=str(trade_data.get("gas_price_gwei", "0")),
                execution_time_ms=int(trade_data.get("execution_time_ms", 0)),
                failure_reason=str(trade_data.get("failure_reason", "")),
                timestamp_ms=int(trade_data.get("timestamp_ms", 0)),
            )

            resp = await self._call("TrainOnTradeResult", request)
            return resp.accepted

        except (ConnectionError, grpc.aio.AioRpcError) as e:
            logger.warning("report_trade_result failed: %s", e)
            return False
        except Exception as e:
            logger.error("report_trade_result unexpected error: %s: %s", type(e).__name__, e)
            return False

    # Public API: Feed Swap Data

    async def feed_swap_data(self, swap_data: Dict[str, Any]) -> bool:
        """Feed raw on-chain swap data to the brain for feature extraction.

        Args:
            swap_data: Dict with keys matching SwapData fields. A single
                swap entry (not a batch). The method wraps it into a
                FeedSwapRequest automatically.

        Returns:
            True if the brain processed the data successfully.
        """
        try:
            swap = brain_pb2.SwapData(
                chain=str(swap_data.get("chain", "")),
                pool_address=str(swap_data.get("pool_address", "")),
                dex=str(swap_data.get("dex", "")),
                token_a=str(swap_data.get("token_a", "")),
                token_b=str(swap_data.get("token_b", "")),
                amount_a=str(swap_data.get("amount_a", "0")),
                amount_b=str(swap_data.get("amount_b", "0")),
                reserve_a=str(swap_data.get("reserve_a", "0")),
                reserve_b=str(swap_data.get("reserve_b", "0")),
                price=str(swap_data.get("price", "0")),
                sender=str(swap_data.get("sender", "")),
                tx_hash=str(swap_data.get("tx_hash", "")),
                block_number=int(swap_data.get("block_number", 0)),
                timestamp_ms=int(swap_data.get("timestamp_ms", 0)),
                gas_price_gwei=str(swap_data.get("gas_price_gwei", "0")),
                gas_used=str(swap_data.get("gas_used", "0")),
                spread_bps=str(swap_data.get("spread_bps", "0")),
                pair=str(swap_data.get("pair", "")),
            )

            request = brain_pb2.FeedSwapRequest(swaps=[swap])
            resp = await self._call("FeedSwapData", request)
            return resp.processed > 0

        except (ConnectionError, grpc.aio.AioRpcError) as e:
            logger.warning("feed_swap_data failed: %s", e)
            return False
        except Exception as e:
            logger.error("feed_swap_data unexpected error: %s: %s", type(e).__name__, e)
            return False

    # Public API: Report Honeypot

    async def report_honeypot(
        self,
        chain: str,
        token: str,
        risk_score: int,
        reason: str,
    ) -> bool:
        """Report a detected honeypot token to the brain for risk training.

        Uses TrainOnSimulation with a synthetic failure event encoding
        the honeypot information, since there is no dedicated honeypot RPC.

        Args:
            chain: Chain identifier (e.g. "bsc", "arbitrum").
            token: Token contract address.
            risk_score: Honeypot risk score 0-100.
            reason: Human-readable reason for honeypot classification.

        Returns:
            True if the brain accepted the report.
        """
        try:
            # Encode honeypot data as a simulation event with would_succeed=False.
            request = brain_pb2.SimulationEvent(
                opportunity_key=f"honeypot:{chain}:{token}",
                chain=chain,
                tokens=[token],
                dexes=[],
                would_succeed=False,
                simulated_profit_usd="0",
                simulated_slippage="100",
                simulated_gas="0",
                error_message=f"honeypot_detected: score={risk_score}, reason={reason}",
                timestamp_ms=int(time.time() * 1000),
            )

            resp = await self._call("TrainOnSimulation", request)
            return resp.accepted

        except (ConnectionError, grpc.aio.AioRpcError) as e:
            logger.warning("report_honeypot failed: %s", e)
            return False
        except Exception as e:
            logger.error("report_honeypot unexpected error: %s: %s", type(e).__name__, e)
            return False

    # Public API: Get Model Metrics

    async def get_model_metrics(self) -> Dict[str, Any]:
        """Retrieve model statistics and performance metrics from the brain.

        Returns:
            Dict with keys: total_training_samples, total_predictions,
            uptime_sec, replay_buffer_size, replay_buffer_capacity,
            models (list of model dicts), cpu_usage_pct, memory_mb,
            last_train_ms, avg_prediction_ms.
            Returns empty dict on failure.
        """
        try:
            request = brain_pb2.ModelStatsRequest()
            resp = await self._call("GetModelStats", request)

            models = []
            for m in resp.models:
                models.append({
                    "name": m.name,
                    "type": m.type,
                    "parameters": m.parameters,
                    "accuracy": m.accuracy,
                    "loss": m.loss,
                    "train_count": m.train_count,
                    "predict_count": m.predict_count,
                    "last_trained": m.last_trained,
                })

            return {
                "total_training_samples": resp.total_training_samples,
                "total_predictions": resp.total_predictions,
                "uptime_sec": resp.uptime_sec,
                "replay_buffer_size": resp.replay_buffer_size,
                "replay_buffer_capacity": resp.replay_buffer_capacity,
                "models": models,
                "cpu_usage_pct": resp.cpu_usage_pct,
                "memory_mb": resp.memory_mb,
                "last_train_ms": resp.last_train_ms,
                "avg_prediction_ms": resp.avg_prediction_ms,
            }

        except (ConnectionError, grpc.aio.AioRpcError) as e:
            logger.warning("get_model_metrics failed: %s", e)
            return {}
        except Exception as e:
            logger.error("get_model_metrics unexpected error: %s: %s", type(e).__name__, e)
            return {}

    # Public API: Get Optimal Flash Amount

    async def get_optimal_flash_amount(
        self,
        chain: str,
        spread_bps: str,
        liquidity_buy: str,
        liquidity_sell: str,
    ) -> Tuple[str, str, str]:
        """Ask the brain for the optimal flash loan amount for an arb trade.

        Uses PredictProfit with the spread and liquidity parameters to
        derive optimal sizing.

        Args:
            chain: Chain identifier.
            spread_bps: Spread in basis points (decimal string).
            liquidity_buy: Buy-side liquidity in USD (decimal string).
            liquidity_sell: Sell-side liquidity in USD (decimal string).

        Returns:
            Tuple of (amount, source, expected_profit) as decimal strings.
            On failure returns ("0", "none", "0").
        """
        try:
            # Convert BPS to percent for the PredictProfit RPC.
            spread_pct_val = Decimal(spread_bps) / Decimal("100")
            avg_liquidity = (Decimal(liquidity_buy) + Decimal(liquidity_sell)) / Decimal("2")

            request = brain_pb2.ProfitRequest(
                chain=chain,
                type="two_leg",
                spread_pct=str(spread_pct_val),
                liquidity_usd=str(avg_liquidity),
                gas_price_gwei="0",
                hour_utc=0,
            )

            resp = await self._call("PredictProfit", request)
            predicted_profit = resp.predicted_profit_usd or "0"
            confidence = _safe_float(resp.confidence)

            # Derive optimal amount: use a fraction of the smaller liquidity
            # pool scaled by confidence. Cap at 10% of liquidity to avoid
            # excessive slippage.
            min_liq = min(Decimal(liquidity_buy), Decimal(liquidity_sell))
            if min_liq <= 0:
                return ("0", "none", "0")

            # Optimal fraction: 2-10% of liquidity depending on spread.
            spread_dec = Decimal(spread_bps)
            if spread_dec > Decimal("100"):
                fraction = Decimal("0.10")
            elif spread_dec > Decimal("50"):
                fraction = Decimal("0.05")
            else:
                fraction = Decimal("0.02")

            optimal_amount = min_liq * fraction * Decimal(str(confidence))
            source = "flash_loan" if chain not in ("ton",) else "own_funds"

            return (str(optimal_amount), source, predicted_profit)

        except (ConnectionError, grpc.aio.AioRpcError) as e:
            logger.warning("get_optimal_flash_amount failed: %s", e)
            return ("0", "none", "0")
        except Exception as e:
            logger.error(
                "get_optimal_flash_amount unexpected error: %s: %s",
                type(e).__name__,
                e,
            )
            return ("0", "none", "0")

    # Public API: Get Forward Amount (TON-specific)

    async def get_forward_amount(
        self,
        dex: str,
        pool: str,
        swap_type: str,
    ) -> Tuple[str, str]:
        """Ask the brain for the optimal forward_ton_amount for TON swaps.

        Uses GetFeeOptimization to estimate the best gas/fee parameters,
        then translates into a forward_ton_amount recommendation.

        Args:
            dex: DEX name (e.g. "stonfi", "dedust").
            pool: Pool address.
            swap_type: Swap type ("jetton_to_jetton", "ton_to_jetton", etc.).

        Returns:
            Tuple of (amount_nano as string, success_rate as string "0.0-1.0").
            On failure returns ("0", "0").
        """
        try:
            request = brain_pb2.FeeOptRequest(
                chain="ton",
                base_fee_gwei="0",
                congestion_level=swap_type,
                gross_profit_usd="0",
            )

            resp = await self._call("GetFeeOptimization", request)

            # Map fee multiplier to forward_ton_amount in nanotons.
            # Base forward amounts per DEX:
            # StonFi: 0.3 TON = 300_000_000 nano
            # DeDust: 0.25 TON = 250_000_000 nano
            base_nano = Decimal("300000000") if dex == "stonfi" else Decimal("250000000")
            multiplier = Decimal(resp.fee_multiplier) if resp.fee_multiplier else Decimal("1")

            # Clamp multiplier to [0.8, 2.0] range for safety.
            multiplier = max(Decimal("0.8"), min(Decimal("2.0"), multiplier))
            amount_nano = base_nano * multiplier

            # Derive success rate from is_profitable flag and net profit.
            success_rate = "0.85" if resp.is_profitable else "0.50"

            return (str(int(amount_nano)), success_rate)

        except (ConnectionError, grpc.aio.AioRpcError) as e:
            logger.warning("get_forward_amount failed: %s", e)
            return ("0", "0")
        except Exception as e:
            logger.error(
                "get_forward_amount unexpected error: %s: %s",
                type(e).__name__,
                e,
            )
            return ("0", "0")


# Module-level helpers

def _safe_float(value: str) -> float:
    """Parse a string to float, returning 0.0 on failure."""
    try:
        return float(value)
    except (ValueError, TypeError):
        return 0.0


def _neutral_decision(reason: str) -> Dict[str, Any]:
    """Return a neutral/degraded decision when the brain is unreachable.

    The executor should treat this as "SKIP" -- never auto-execute when
    the brain is down, to avoid trading blind.
    """
    return {
        "action": "SKIP",
        "confidence": "0.0",
        "predicted_slippage_bps": "0",
        "expected_profit": "0",
        "gas_params": {
            "fee_optimized_gwei": "0",
            "estimated_gas_cost_usd": "0",
        },
        "risk_score": "1.0",
        "phantom_score": "0.5",
        "chain_quality": "0.5",
        "timing_score": "0.5",
        "reason": f"brain_unavailable: {reason}",
        "factors": [],
        "signal_quality": "0",
        "pool_health_score": "0",
        "bot_competition": "0",
        "pipeline_steps_passed": 0,
        "pipeline_steps_total": 0,
    }
