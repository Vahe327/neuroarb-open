"""
NEUROARB Contract Executor -- Trade Logger
Logs executed and skipped trades to:
1. Local JSON file (for audit / replay)
2. Brain ML via gRPC (for online learning)

Uses Python logging for structured output.
"""

import json
import logging
import os
import threading
import time
from dataclasses import asdict, dataclass, field
from typing import Dict, List, Optional

logger = logging.getLogger("contract_executor")


@dataclass
class TradeRecord:
    """Complete record of a trade attempt."""
    # Identity
    opportunity_key: str
    chain: str
    trade_type: str             # "direct" | "triangular" | "cross_chain"
    tokens: List[str] = field(default_factory=list)
    dexes: List[str] = field(default_factory=list)

    # Decision
    brain_should_execute: bool = False
    brain_confidence: float = 0.0
    brain_risk_score: float = 0.0
    brain_predicted_profit_usd: float = 0.0

    # Execution
    executed: bool = False
    success: bool = False
    tx_hash: str = ""
    block_number: int = 0

    # Financial
    amount_usd: float = 0.0
    expected_profit_usd: float = 0.0
    actual_profit_usd: float = 0.0
    gas_cost_usd: float = 0.0
    flash_source: str = ""      # "balancer" | "univ2_flash" | "own_funds"
    flash_fee_usd: float = 0.0

    # Slippage
    expected_slippage_bps: int = 0
    actual_slippage_bps: int = 0

    # Timing
    timestamp_ms: int = 0
    execution_time_ms: int = 0
    opportunity_age_ms: int = 0  # how old was the opportunity when executed

    # Failure
    failure_reason: str = ""
    skip_reason: str = ""       # if trade was skipped (not executed)

    # Route details
    route_source: str = ""      # "formula" | "brain"
    spread_pct: float = 0.0
    liquidity_usd: float = 0.0


class TradeLogger:
    """
    Dual-destination trade logger: local JSON file + brain gRPC.

    Thread-safe. Creates log directory on first write.
    """

    def __init__(
        self,
        log_dir: str = "logs/trades",
        brain_grpc_address: str = "unix:///tmp/neuroarb_brain.sock",
        brain_grpc_timeout_sec: float = 5.0,
        enable_grpc: bool = True,
    ):
        self._log_dir = log_dir
        self._brain_grpc_address = brain_grpc_address
        self._brain_grpc_timeout_sec = brain_grpc_timeout_sec
        self._enable_grpc = enable_grpc

        self._lock = threading.Lock()
        self._file_initialized = False
        self._grpc_channel = None
        self._grpc_stub = None

        # Counters for monitoring
        self._total_logged = 0
        self._total_skipped = 0
        self._grpc_errors = 0

    def log_trade(
        self,
        opportunity_key: str,
        brain_decision: Optional[dict],
        result: dict,
    ) -> None:
        """
        Log an executed trade (success or failure).

        Args:
            opportunity_key: Unique key for the opportunity.
            brain_decision: Dict with brain ML decision fields, or None.
            result: Dict with execution result fields (success, tx_hash,
                    actual_profit_usd, gas_cost_usd, etc.).
        """
        record = TradeRecord(
            opportunity_key=opportunity_key,
            chain=result.get("chain", ""),
            trade_type=result.get("trade_type", "direct"),
            tokens=result.get("tokens", []),
            dexes=result.get("dexes", []),
            executed=True,
            success=result.get("success", False),
            tx_hash=result.get("tx_hash", ""),
            block_number=result.get("block_number", 0),
            amount_usd=result.get("amount_usd", 0.0),
            expected_profit_usd=result.get("expected_profit_usd", 0.0),
            actual_profit_usd=result.get("actual_profit_usd", 0.0),
            gas_cost_usd=result.get("gas_cost_usd", 0.0),
            flash_source=result.get("flash_source", ""),
            flash_fee_usd=result.get("flash_fee_usd", 0.0),
            expected_slippage_bps=result.get("expected_slippage_bps", 0),
            actual_slippage_bps=result.get("actual_slippage_bps", 0),
            timestamp_ms=int(time.time() * 1000),
            execution_time_ms=result.get("execution_time_ms", 0),
            opportunity_age_ms=result.get("opportunity_age_ms", 0),
            failure_reason=result.get("failure_reason", ""),
            route_source=result.get("route_source", ""),
            spread_pct=result.get("spread_pct", 0.0),
            liquidity_usd=result.get("liquidity_usd", 0.0),
        )

        if brain_decision is not None:
            record.brain_should_execute = brain_decision.get("should_execute", False)
            record.brain_confidence = brain_decision.get("confidence", 0.0)
            record.brain_risk_score = brain_decision.get("risk_score", 0.0)
            record.brain_predicted_profit_usd = brain_decision.get("predicted_profit_usd", 0.0)

        self._write_to_file(record)
        self._send_to_brain_trade(record)

        with self._lock:
            self._total_logged += 1

        log_extra = {
            "opportunity_key": record.opportunity_key,
            "chain": record.chain,
            "success": record.success,
            "actual_profit_usd": round(record.actual_profit_usd, 4),
            "gas_cost_usd": round(record.gas_cost_usd, 4),
            "execution_time_ms": record.execution_time_ms,
        }

        if record.success:
            logger.info("Trade executed successfully", extra=log_extra)
        else:
            log_extra["failure_reason"] = record.failure_reason
            logger.warning("Trade execution failed", extra=log_extra)

    def log_skip(
        self,
        opportunity_key: str,
        brain_decision: Optional[dict],
        reason: str,
        opportunity_info: Optional[dict] = None,
    ) -> None:
        """
        Log a skipped opportunity (not executed due to risk/profit checks).

        Args:
            opportunity_key: Unique key for the opportunity.
            brain_decision: Dict with brain ML decision fields, or None.
            reason: Why the trade was skipped.
            opportunity_info: Additional opportunity data for context.
        """
        info = opportunity_info or {}

        record = TradeRecord(
            opportunity_key=opportunity_key,
            chain=info.get("chain", ""),
            trade_type=info.get("trade_type", "direct"),
            tokens=info.get("tokens", []),
            dexes=info.get("dexes", []),
            executed=False,
            success=False,
            amount_usd=info.get("amount_usd", 0.0),
            expected_profit_usd=info.get("expected_profit_usd", 0.0),
            gas_cost_usd=info.get("gas_cost_usd", 0.0),
            timestamp_ms=int(time.time() * 1000),
            skip_reason=reason,
            spread_pct=info.get("spread_pct", 0.0),
            liquidity_usd=info.get("liquidity_usd", 0.0),
        )

        if brain_decision is not None:
            record.brain_should_execute = brain_decision.get("should_execute", False)
            record.brain_confidence = brain_decision.get("confidence", 0.0)
            record.brain_risk_score = brain_decision.get("risk_score", 0.0)
            record.brain_predicted_profit_usd = brain_decision.get("predicted_profit_usd", 0.0)

        self._write_to_file(record)

        with self._lock:
            self._total_skipped += 1

        logger.debug(
            "Opportunity skipped",
            extra={
                "opportunity_key": opportunity_key,
                "chain": record.chain,
                "reason": reason,
                "expected_profit_usd": round(record.expected_profit_usd, 4),
            },
        )

    def get_stats(self) -> dict:
        """Return logging statistics for monitoring."""
        with self._lock:
            return {
                "total_logged": self._total_logged,
                "total_skipped": self._total_skipped,
                "grpc_errors": self._grpc_errors,
                "log_dir": self._log_dir,
            }

    # File output

    def _write_to_file(self, record: TradeRecord) -> None:
        """Append trade record as JSON line to daily log file."""
        try:
            self._ensure_log_dir()
            day_str = time.strftime("%Y-%m-%d", time.gmtime())
            file_path = os.path.join(self._log_dir, f"trades_{day_str}.jsonl")

            record_dict = asdict(record)
            line = json.dumps(record_dict, ensure_ascii=False, default=str)

            with self._lock:
                with open(file_path, "a", encoding="utf-8") as f:
                    f.write(line + "\n")

        except OSError as exc:
            logger.error(
                "Failed to write trade log to file",
                extra={"error": str(exc), "log_dir": self._log_dir},
            )

    def _ensure_log_dir(self) -> None:
        """Create log directory if it does not exist."""
        if self._file_initialized:
            return
        try:
            os.makedirs(self._log_dir, exist_ok=True)
            self._file_initialized = True
        except OSError as exc:
            logger.error(
                "Failed to create trade log directory",
                extra={"error": str(exc), "path": self._log_dir},
            )

    # gRPC to Brain ML

    def _get_grpc_stub(self):
        """
        Lazily connect to Brain ML gRPC.
        Returns (stub, brain_pb2) or (None, None) on failure.
        """
        if not self._enable_grpc:
            return None, None

        if self._grpc_stub is not None:
            return self._grpc_stub, self._brain_pb2

        try:
            import grpc as grpc_lib
            # Import proto modules -- they live in brain_ml/proto/
            import sys
            proto_dir = os.path.join(
                os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__)))),
                "brain_ml",
                "proto",
            )
            if proto_dir not in sys.path:
                sys.path.insert(0, proto_dir)

            import brain_pb2
            import brain_pb2_grpc

            if self._brain_grpc_address.startswith("unix://"):
                target = self._brain_grpc_address
            else:
                target = self._brain_grpc_address

            channel = grpc_lib.insecure_channel(target)
            stub = brain_pb2_grpc.BrainMLStub(channel)

            self._grpc_channel = channel
            self._grpc_stub = stub
            self._brain_pb2 = brain_pb2
            logger.info(
                "Connected to Brain ML gRPC",
                extra={"address": self._brain_grpc_address},
            )
            return stub, brain_pb2

        except ImportError as exc:
            logger.warning(
                "gRPC dependencies not available, brain logging disabled",
                extra={"error": str(exc)},
            )
            self._enable_grpc = False
            return None, None
        except Exception as exc:
            logger.error(
                "Failed to connect to Brain ML gRPC",
                extra={"address": self._brain_grpc_address, "error": str(exc)},
            )
            return None, None

    def _send_to_brain_trade(self, record: TradeRecord) -> None:
        """Send trade result to Brain ML for online learning."""
        stub, pb2 = self._get_grpc_stub()
        if stub is None or pb2 is None:
            return

        try:
            event = pb2.TradeResultEvent(
                opportunity_key=record.opportunity_key,
                chain=record.chain,
                type=record.trade_type,
                tokens=record.tokens,
                dexes=record.dexes,
                success=record.success,
                expected_profit_usd=str(record.expected_profit_usd),
                actual_profit_usd=str(record.actual_profit_usd),
                expected_slippage=str(record.expected_slippage_bps / 10000.0),
                actual_slippage=str(record.actual_slippage_bps / 10000.0),
                gas_used=str(record.gas_cost_usd),
                gas_price_gwei="0",
                execution_time_ms=record.execution_time_ms,
                failure_reason=record.failure_reason,
                timestamp_ms=record.timestamp_ms,
            )

            stub.TrainOnTradeResult(event, timeout=self._brain_grpc_timeout_sec)

            logger.debug(
                "Trade result sent to Brain ML",
                extra={"opportunity_key": record.opportunity_key},
            )

        except Exception as exc:
            with self._lock:
                self._grpc_errors += 1
            logger.warning(
                "Failed to send trade result to Brain ML",
                extra={
                    "error": str(exc),
                    "opportunity_key": record.opportunity_key,
                    "grpc_errors_total": self._grpc_errors,
                },
            )
            # Reset stub so it reconnects on next attempt
            self._grpc_stub = None
            self._grpc_channel = None

    def close(self) -> None:
        """Close gRPC channel cleanly."""
        if self._grpc_channel is not None:
            try:
                self._grpc_channel.close()
            except Exception as exc:
                logger.debug("Error closing gRPC channel", extra={"error": str(exc)})
            self._grpc_channel = None
            self._grpc_stub = None
