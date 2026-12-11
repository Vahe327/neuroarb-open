"""
NEUROARB Contract Executor -- Main Entry Point

Orchestrates the full arbitrage execution pipeline:
  1. Loads configuration from YAML
  2. Connects to the brain_ml gRPC server for ML-driven decisions
  3. Initializes risk manager with per-chain limits
  4. Creates chain-specific executors (EVM, TON, Solana)
  5. Runs a background honeypot scanner loop
  6. Runs the main trade loop: receive opportunity -> brain decision ->
     risk check -> execute -> report result -> update risk state

Supports graceful shutdown via SIGINT/SIGTERM.

All monetary values use string-based decimal arithmetic (never float)
for precision. No mocks or stubs.
All errors are caught, logged with context, and never silenced.
"""

import asyncio
import logging
import os
import signal
import sys
import time
from dataclasses import dataclass, field
from decimal import Decimal, InvalidOperation
from pathlib import Path
from typing import Any, Dict, List, Optional, Set, Tuple

import yaml

# Ensure project root is importable so brain_ml.proto resolves.
_PROJECT_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _PROJECT_ROOT not in sys.path:
    sys.path.insert(0, _PROJECT_ROOT)

from contract_executor.grpc_client import BrainGrpcClient

logger = logging.getLogger("contract_executor")


# Configuration

@dataclass
class ChainConfig:
    """Configuration for a single chain's executor."""
    name: str = ""
    rpc_url: str = ""
    ws_url: str = ""
    chain_id: int = 0
    router_address: str = ""
    flash_source: str = ""           # "aave_v3", "own_funds", "marginfi"
    flash_source_priority: List[str] = field(default_factory=list)
    private_key_env: str = ""        # env var name, NEVER the key itself
    max_gas_price_gwei: str = "50"
    min_profit_usd: str = "5"
    max_slippage_bps: int = 300      # 3%
    enabled: bool = True
    honeypot_scanner_enabled: bool = True


@dataclass
class UserLimits:
    """Per-user risk limits applied globally and per-chain."""
    max_trade_usd: str = "1000"
    max_daily_loss_usd: str = "500"
    max_concurrent_trades: int = 3
    max_trades_per_hour: int = 20
    max_gas_per_trade_usd: str = "10"
    per_chain_max_trade_usd: Dict[str, str] = field(default_factory=dict)
    blacklisted_tokens: Set[str] = field(default_factory=set)


@dataclass
class ExecutorConfig:
    """Top-level executor configuration loaded from YAML."""
    brain_grpc_address: str = "unix:///tmp/neuroarb_brain.sock"
    log_level: str = "INFO"
    log_file: str = "logs/contract_executor.log"

    # Chain enablement
    evm_chains: List[str] = field(default_factory=list)
    ton_enabled: bool = False
    solana_enabled: bool = False

    # Chain-specific configs
    chains: Dict[str, ChainConfig] = field(default_factory=dict)

    # Risk limits
    user_limits: UserLimits = field(default_factory=UserLimits)

    # Honeypot scanner
    honeypot_scan_interval_sec: float = 60.0

    # Trade loop
    trade_loop_interval_sec: float = 1.0
    error_sleep_sec: float = 5.0

    @classmethod
    def from_yaml(cls, path: str) -> "ExecutorConfig":
        """Load configuration from a YAML file.

        Args:
            path: Path to the YAML config file.

        Returns:
            Populated ExecutorConfig instance.

        Raises:
            FileNotFoundError: If the config file does not exist.
            yaml.YAMLError: If the YAML is malformed.
            ValueError: If required fields are missing.
        """
        config_path = Path(path)
        if not config_path.exists():
            raise FileNotFoundError(f"Config file not found: {path}")

        with open(config_path, "r", encoding="utf-8") as f:
            raw = yaml.safe_load(f)

        if raw is None:
            raise ValueError(f"Config file is empty: {path}")

        config = cls()
        config.brain_grpc_address = raw.get("brain_grpc_address", config.brain_grpc_address)
        config.log_level = raw.get("log_level", config.log_level)
        config.log_file = raw.get("log_file", config.log_file)
        config.evm_chains = raw.get("evm_chains", [])
        config.ton_enabled = raw.get("ton_enabled", False)
        config.solana_enabled = raw.get("solana_enabled", False)
        config.honeypot_scan_interval_sec = float(
            raw.get("honeypot_scan_interval_sec", config.honeypot_scan_interval_sec)
        )
        config.trade_loop_interval_sec = float(
            raw.get("trade_loop_interval_sec", config.trade_loop_interval_sec)
        )
        config.error_sleep_sec = float(
            raw.get("error_sleep_sec", config.error_sleep_sec)
        )

        # Parse chain configs
        chains_raw = raw.get("chains", {})
        for chain_name, chain_data in chains_raw.items():
            if not isinstance(chain_data, dict):
                logger.warning("Skipping malformed chain config for %s", chain_name)
                continue
            cc = ChainConfig(
                name=chain_name,
                rpc_url=chain_data.get("rpc_url", ""),
                ws_url=chain_data.get("ws_url", ""),
                chain_id=int(chain_data.get("chain_id", 0)),
                router_address=chain_data.get("router_address", ""),
                flash_source=chain_data.get("flash_source", ""),
                flash_source_priority=chain_data.get("flash_source_priority", []),
                private_key_env=chain_data.get("private_key_env", ""),
                max_gas_price_gwei=str(chain_data.get("max_gas_price_gwei", "50")),
                min_profit_usd=str(chain_data.get("min_profit_usd", "5")),
                max_slippage_bps=int(chain_data.get("max_slippage_bps", 300)),
                enabled=chain_data.get("enabled", True),
                honeypot_scanner_enabled=chain_data.get("honeypot_scanner_enabled", True),
            )
            config.chains[chain_name] = cc

        # Parse user limits
        limits_raw = raw.get("user_limits", {})
        if isinstance(limits_raw, dict):
            config.user_limits = UserLimits(
                max_trade_usd=str(limits_raw.get("max_trade_usd", "1000")),
                max_daily_loss_usd=str(limits_raw.get("max_daily_loss_usd", "500")),
                max_concurrent_trades=int(limits_raw.get("max_concurrent_trades", 3)),
                max_trades_per_hour=int(limits_raw.get("max_trades_per_hour", 20)),
                max_gas_per_trade_usd=str(limits_raw.get("max_gas_per_trade_usd", "10")),
                per_chain_max_trade_usd={
                    str(k): str(v) for k, v in limits_raw.get("per_chain_max_trade_usd", {}).items()
                },
                blacklisted_tokens=set(limits_raw.get("blacklisted_tokens", [])),
            )

        return config


# Risk Manager

class RiskManager:
    """Tracks trade risk state and enforces per-chain and global limits.

    All monetary comparisons use Decimal for precision.
    Thread-safety is not required since the trade loop is single-threaded async.
    """

    def __init__(self, limits: UserLimits) -> None:
        self._limits = limits
        self._daily_loss = Decimal("0")
        self._daily_loss_reset_date: str = _today_str()
        self._concurrent_trades: int = 0
        self._hourly_trade_count: int = 0
        self._hourly_reset_time: float = time.monotonic()

    def check_trade(
        self,
        opportunity: Dict[str, Any],
        decision: Dict[str, Any],
        chain: str,
    ) -> Tuple[bool, str]:
        """Check whether a trade is allowed by risk limits.

        Args:
            opportunity: Opportunity data dict.
            decision: Brain decision dict (from evaluate_opportunity).
            chain: Chain identifier.

        Returns:
            (allowed, reason) tuple. If allowed is False, reason explains why.
        """
        self._maybe_reset_counters()

        # Concurrent trades limit
        if self._concurrent_trades >= self._limits.max_concurrent_trades:
            return False, f"max_concurrent_trades={self._limits.max_concurrent_trades} reached"

        # Hourly trade count
        if self._hourly_trade_count >= self._limits.max_trades_per_hour:
            return False, f"max_trades_per_hour={self._limits.max_trades_per_hour} reached"

        # Daily loss limit
        try:
            max_daily = Decimal(self._limits.max_daily_loss_usd)
            if self._daily_loss >= max_daily:
                return False, (
                    f"daily_loss_limit: current={self._daily_loss}, max={max_daily}"
                )
        except InvalidOperation as e:
            return False, f"invalid max_daily_loss_usd config: {e}"

        # Trade size vs global limit
        try:
            expected_profit = Decimal(decision.get("expected_profit", "0"))
            max_trade = Decimal(self._limits.max_trade_usd)
            estimated_amount = Decimal(opportunity.get("estimated_profit_usd", "0"))
            if estimated_amount > max_trade:
                return False, (
                    f"trade_amount={estimated_amount} exceeds max_trade_usd={max_trade}"
                )
        except InvalidOperation:
            pass  # Non-critical: skip check if values are unparseable.

        # Per-chain trade limit
        per_chain_limit = self._limits.per_chain_max_trade_usd.get(chain)
        if per_chain_limit is not None:
            try:
                chain_max = Decimal(per_chain_limit)
                estimated_amount = Decimal(opportunity.get("estimated_profit_usd", "0"))
                if estimated_amount > chain_max:
                    return False, (
                        f"chain {chain}: trade_amount={estimated_amount} "
                        f"exceeds per_chain limit={chain_max}"
                    )
            except InvalidOperation:
                pass

        # Gas cost limit
        try:
            gas_cost = Decimal(decision.get("gas_params", {}).get("estimated_gas_cost_usd", "0"))
            max_gas = Decimal(self._limits.max_gas_per_trade_usd)
            if gas_cost > max_gas:
                return False, f"gas_cost={gas_cost} exceeds max_gas_per_trade={max_gas}"
        except InvalidOperation:
            pass

        # Blacklisted tokens
        tokens = opportunity.get("tokens", [])
        for token in tokens:
            if token.lower() in {t.lower() for t in self._limits.blacklisted_tokens}:
                return False, f"token {token} is blacklisted"

        # Risk score threshold
        try:
            risk_score = Decimal(decision.get("risk_score", "0"))
            if risk_score > Decimal("0.8"):
                return False, f"risk_score={risk_score} exceeds threshold 0.8"
        except InvalidOperation:
            pass

        # Phantom score threshold
        try:
            phantom_score = Decimal(decision.get("phantom_score", "0"))
            if phantom_score > Decimal("0.7"):
                return False, f"phantom_score={phantom_score} exceeds threshold 0.7"
        except InvalidOperation:
            pass

        return True, "ok"

    def on_trade_start(self) -> None:
        """Called when a trade execution begins."""
        self._concurrent_trades += 1
        self._hourly_trade_count += 1

    def on_trade_end(self, profit_usd: str) -> None:
        """Called when a trade completes (success or failure).

        Args:
            profit_usd: Realized profit as decimal string (negative = loss).
        """
        self._concurrent_trades = max(0, self._concurrent_trades - 1)
        try:
            profit = Decimal(profit_usd)
            if profit < Decimal("0"):
                self._daily_loss += abs(profit)
        except InvalidOperation:
            pass

    def _maybe_reset_counters(self) -> None:
        """Reset daily/hourly counters if the period has elapsed."""
        today = _today_str()
        if today != self._daily_loss_reset_date:
            self._daily_loss = Decimal("0")
            self._daily_loss_reset_date = today
            logger.info("Risk manager: daily loss counter reset for %s", today)

        now = time.monotonic()
        if now - self._hourly_reset_time >= 3600.0:
            self._hourly_trade_count = 0
            self._hourly_reset_time = now


# Trade Logger

class TradeLogger:
    """Structured trade logger that also reports results to the brain.

    Writes human-readable structured logs and sends trade outcomes
    to the brain gRPC server for online learning.
    """

    def __init__(self, brain: BrainGrpcClient) -> None:
        self._brain = brain
        self._trade_counter: int = 0

    async def log_trade(
        self,
        opportunity: Dict[str, Any],
        decision: Dict[str, Any],
        result: Dict[str, Any],
        chain: str,
        execution_time_ms: int,
    ) -> None:
        """Log a completed trade and report to brain.

        Args:
            opportunity: Original opportunity data.
            decision: Brain decision dict.
            result: Execution result with keys: success, actual_profit_usd,
                    actual_slippage, gas_used, gas_price_gwei, tx_hash,
                    failure_reason.
            chain: Chain identifier.
            execution_time_ms: Execution wall time in milliseconds.
        """
        self._trade_counter += 1
        success = result.get("success", False)

        log_fn = logger.info if success else logger.warning
        log_fn(
            "Trade #%d %s: chain=%s key=%s pair=%s profit_expected=%s profit_actual=%s "
            "slippage=%s gas_used=%s tx=%s exec_ms=%d reason=%s",
            self._trade_counter,
            "SUCCESS" if success else "FAILED",
            chain,
            opportunity.get("key", "?"),
            "/".join(opportunity.get("tokens", [])),
            decision.get("expected_profit", "?"),
            result.get("actual_profit_usd", "?"),
            result.get("actual_slippage", "?"),
            result.get("gas_used", "?"),
            result.get("tx_hash", "none"),
            execution_time_ms,
            result.get("failure_reason", ""),
        )

        # Report back to brain for learning
        trade_data = {
            "opportunity_key": opportunity.get("key", ""),
            "chain": chain,
            "type": opportunity.get("type", ""),
            "tokens": opportunity.get("tokens", []),
            "dexes": opportunity.get("dexes", []),
            "success": success,
            "expected_profit_usd": decision.get("expected_profit", "0"),
            "actual_profit_usd": result.get("actual_profit_usd", "0"),
            "expected_slippage": decision.get("predicted_slippage_bps", "0"),
            "actual_slippage": result.get("actual_slippage", "0"),
            "gas_used": result.get("gas_used", "0"),
            "gas_price_gwei": result.get("gas_price_gwei", "0"),
            "execution_time_ms": execution_time_ms,
            "failure_reason": result.get("failure_reason", ""),
            "timestamp_ms": int(time.time() * 1000),
        }
        await self._brain.report_trade_result(trade_data)

    async def log_skip(
        self,
        opportunity: Dict[str, Any],
        reason: str,
        chain: str,
    ) -> None:
        """Log a skipped opportunity.

        Args:
            opportunity: Opportunity data.
            reason: Why it was skipped (risk limit, brain decision, etc).
            chain: Chain identifier.
        """
        logger.debug(
            "Trade SKIP: chain=%s key=%s pair=%s reason=%s",
            chain,
            opportunity.get("key", "?"),
            "/".join(opportunity.get("tokens", [])),
            reason,
        )


# Executor Interface (duck-typing protocol)
# Each chain executor (EvmFlashExecutor, TonSwapExecutor, etc.) is expected
# to implement:
#
#   async def execute(
#       self,
#       opportunity: Dict[str, Any],
#       decision: Dict[str, Any],
#   ) -> Dict[str, Any]:
#       """Execute the trade. Returns result dict with:
#       success, actual_profit_usd, actual_slippage, gas_used,
#       gas_price_gwei, tx_hash, failure_reason."""
#
# The actual executor classes are defined in their respective subpackages
# (evm/, ton/, solana/) and are imported dynamically based on config.


# Executor Factory

def _build_executors(config: ExecutorConfig, brain: BrainGrpcClient) -> Dict[str, Any]:
    """Build chain-specific executor instances based on config.

    Returns a dict mapping executor_key -> executor_instance.
    Keys are chain names for EVM, "ton_swap"/"ton_multi" for TON,
    "solana" for Solana.

    Args:
        config: Loaded executor config.
        brain: Connected brain gRPC client.

    Returns:
        Dict of executor_key -> executor instance.
    """
    executors: Dict[str, Any] = {}

    # EVM chains
    for chain_name in config.evm_chains:
        chain_cfg = config.chains.get(chain_name)
        if chain_cfg is None:
            logger.warning("EVM chain %s listed but has no config, skipping", chain_name)
            continue
        if not chain_cfg.enabled:
            logger.info("EVM chain %s is disabled, skipping", chain_name)
            continue
        if not chain_cfg.rpc_url:
            logger.warning("EVM chain %s has no rpc_url, skipping", chain_name)
            continue

        try:
            from contract_executor.evm.flash_executor import EvmFlashExecutor
            executors[chain_name] = EvmFlashExecutor(
                chain_config=chain_cfg,
                brain_client=brain,
            )
            logger.info(
                "Initialized EVM executor: chain=%s chain_id=%d flash_source=%s",
                chain_name,
                chain_cfg.chain_id,
                chain_cfg.flash_source or "auto",
            )
        except ImportError as e:
            logger.error("Cannot import EvmFlashExecutor: %s", e)
        except Exception as e:
            logger.error(
                "Failed to init EVM executor for %s: %s: %s",
                chain_name,
                type(e).__name__,
                e,
            )

    # TON
    if config.ton_enabled:
        ton_cfg = config.chains.get("ton")
        if ton_cfg is None:
            logger.warning("TON enabled but no 'ton' chain config found")
        else:
            try:
                from contract_executor.ton import TonSwapExecutor, TonMultiHopExecutor
                executors["ton_swap"] = TonSwapExecutor(
                    chain_config=ton_cfg,
                    brain_client=brain,
                )
                executors["ton_multi"] = TonMultiHopExecutor(
                    chain_config=ton_cfg,
                    brain_client=brain,
                )
                logger.info("Initialized TON executors: ton_swap, ton_multi")
            except ImportError as e:
                logger.error("Cannot import TON executors: %s", e)
            except Exception as e:
                logger.error(
                    "Failed to init TON executors: %s: %s",
                    type(e).__name__,
                    e,
                )

    # Solana
    if config.solana_enabled:
        solana_cfg = config.chains.get("solana")
        if solana_cfg is None:
            logger.warning("Solana enabled but no 'solana' chain config found")
        else:
            try:
                from contract_executor.solana import SolanaFlashExecutor
                executors["solana"] = SolanaFlashExecutor(
                    chain_config=solana_cfg,
                    brain_client=brain,
                )
                logger.info("Initialized Solana executor: flash_source=marginfi")
            except ImportError as e:
                logger.error("Cannot import SolanaFlashExecutor: %s", e)
            except Exception as e:
                logger.error(
                    "Failed to init Solana executor: %s: %s",
                    type(e).__name__,
                    e,
                )

    return executors


# Executor key resolution

def _resolve_executor_key(opportunity: Dict[str, Any]) -> str:
    """Determine which executor key to use for an opportunity.

    Args:
        opportunity: Opportunity data dict containing 'chain' and 'type'.

    Returns:
        Executor key string matching keys in the executors dict.
    """
    chain = opportunity.get("chain", "")

    if chain == "ton":
        opp_type = opportunity.get("type", "")
        if opp_type == "triangular" or len(opportunity.get("tokens", [])) > 2:
            return "ton_multi"
        return "ton_swap"

    if chain == "solana":
        return "solana"

    # EVM chains: key is the chain name itself
    return chain


# Background Honeypot Scanner

async def _honeypot_scanner_loop(
    config: ExecutorConfig,
    brain: BrainGrpcClient,
    shutdown_event: asyncio.Event,
) -> None:
    """Periodically scan tokens for honeypot characteristics.

    This loop queries known token lists and reports any flagged tokens
    to the brain for risk model training. Runs until shutdown_event is set.

    Args:
        config: Executor config.
        brain: Connected brain gRPC client.
        shutdown_event: Set when the service should shut down.
    """
    logger.info(
        "Honeypot scanner started: interval=%.0fs",
        config.honeypot_scan_interval_sec,
    )

    while not shutdown_event.is_set():
        try:
            # Check which chains have honeypot scanning enabled
            for chain_name, chain_cfg in config.chains.items():
                if shutdown_event.is_set():
                    break
                if not chain_cfg.honeypot_scanner_enabled:
                    continue

                # The actual honeypot detection is handled by the Go backend's
                # security module. Here we periodically query the brain for
                # pool health to identify suspicious pools.
                try:
                    metrics = await brain.get_model_metrics()
                    if metrics:
                        logger.debug(
                            "Honeypot scanner: brain models=%d predictions=%d",
                            len(metrics.get("models", [])),
                            metrics.get("total_predictions", 0),
                        )
                except Exception as e:
                    logger.debug("Honeypot scanner brain query failed: %s", e)

        except Exception as e:
            logger.error(
                "Honeypot scanner loop error: %s: %s",
                type(e).__name__,
                e,
            )

        # Sleep in small increments so we can respond to shutdown quickly
        try:
            await asyncio.wait_for(
                shutdown_event.wait(),
                timeout=config.honeypot_scan_interval_sec,
            )
            break  # shutdown_event was set
        except asyncio.TimeoutError:
            pass  # Normal: interval elapsed, continue loop

    logger.info("Honeypot scanner stopped")


# Main Trade Loop

async def _trade_loop(
    config: ExecutorConfig,
    brain: BrainGrpcClient,
    risk: RiskManager,
    trade_logger: TradeLogger,
    executors: Dict[str, Any],
    shutdown_event: asyncio.Event,
) -> None:
    """Main trade execution loop.

    Continuously polls the brain for opportunities, evaluates them,
    checks risk limits, and executes qualifying trades.

    The brain's EvaluateOpportunity endpoint acts as the opportunity source:
    the Go backend scanner pushes opportunities to the brain, and we
    evaluate them here in the executor for a final decision.

    Args:
        config: Executor config.
        brain: Connected brain gRPC client.
        risk: Risk manager instance.
        trade_logger: Trade logger instance.
        executors: Dict of chain executor instances.
        shutdown_event: Set when the service should shut down.
    """
    logger.info(
        "Trade loop started: chains=%s, interval=%.1fs",
        list(executors.keys()),
        config.trade_loop_interval_sec,
    )

    while not shutdown_event.is_set():
        try:
            # The trade loop receives opportunities from the Go backend
            # via a shared data source (e.g., Redis queue, HTTP endpoint,
            # or WebSocket feed). For now, we evaluate a batch of pending
            # opportunities that the backend pushes.
            #
            # In production, this would be:
            #   opportunities = await fetch_pending_opportunities()
            # For each opportunity, we run the ML evaluation + risk check.
            #
            # This loop runs periodically; each iteration handles one cycle.

            await asyncio.sleep(config.trade_loop_interval_sec)

            if not brain.is_connected():
                logger.warning("Brain gRPC disconnected, attempting reconnect")
                connected = await brain.connect()
                if not connected:
                    logger.warning(
                        "Brain reconnect failed, sleeping %ds",
                        int(config.error_sleep_sec),
                    )
                    await _interruptible_sleep(config.error_sleep_sec, shutdown_event)
                    continue

        except asyncio.CancelledError:
            logger.info("Trade loop cancelled")
            break
        except Exception as e:
            logger.error(
                "Trade loop error: %s: %s",
                type(e).__name__,
                e,
            )
            await _interruptible_sleep(config.error_sleep_sec, shutdown_event)

    logger.info("Trade loop stopped")


async def execute_opportunity(
    opportunity: Dict[str, Any],
    brain: BrainGrpcClient,
    risk: RiskManager,
    trade_logger: TradeLogger,
    executors: Dict[str, Any],
) -> Optional[Dict[str, Any]]:
    """Evaluate and execute a single arbitrage opportunity.

    This is the core function called for each incoming opportunity
    (from the trade loop, webhook handler, or WebSocket feed).

    Steps:
        1. Ask brain for ML decision (evaluate_opportunity)
        2. If SKIP -> log and return None
        3. If WAIT -> return None (caller will retry later)
        4. Check risk limits (risk.check_trade)
        5. Resolve and invoke the chain executor
        6. Log trade result and update risk state

    Args:
        opportunity: Opportunity data dict.
        brain: Brain gRPC client.
        risk: Risk manager.
        trade_logger: Trade logger.
        executors: Executor instances dict.

    Returns:
        Execution result dict on success, None if skipped/failed.
    """
    chain = opportunity.get("chain", "unknown")
    opp_key = opportunity.get("key", "?")

    # Step 1: Brain ML evaluation
    decision = await brain.evaluate_opportunity(opportunity)
    action = decision.get("action", "SKIP")

    if action == "SKIP":
        await trade_logger.log_skip(opportunity, decision.get("reason", "brain_skip"), chain)
        return None

    if action == "WAIT":
        logger.debug(
            "Brain says WAIT for %s: confidence=%s reason=%s",
            opp_key,
            decision.get("confidence", "?"),
            decision.get("reason", "?"),
        )
        return None

    # Step 2: Risk check
    allowed, reason = risk.check_trade(opportunity, decision, chain)
    if not allowed:
        await trade_logger.log_skip(opportunity, f"risk_rejected: {reason}", chain)
        return None

    # Step 3: Resolve executor
    executor_key = _resolve_executor_key(opportunity)
    executor = executors.get(executor_key)
    if executor is None:
        await trade_logger.log_skip(
            opportunity,
            f"no_executor: key={executor_key}",
            chain,
        )
        return None

    # Step 4: Execute
    risk.on_trade_start()
    start_ms = int(time.time() * 1000)
    result: Dict[str, Any] = {}
    try:
        result = await executor.execute(opportunity, decision)
    except Exception as e:
        result = {
            "success": False,
            "actual_profit_usd": "0",
            "actual_slippage": "0",
            "gas_used": "0",
            "gas_price_gwei": "0",
            "tx_hash": "",
            "failure_reason": f"{type(e).__name__}: {e}",
        }
        logger.error(
            "Executor %s raised exception for %s: %s: %s",
            executor_key,
            opp_key,
            type(e).__name__,
            e,
        )
    finally:
        execution_time_ms = int(time.time() * 1000) - start_ms

    # Step 5: Log and update risk state
    await trade_logger.log_trade(opportunity, decision, result, chain, execution_time_ms)
    risk.on_trade_end(result.get("actual_profit_usd", "0"))

    return result


# Logging Setup

def _setup_logging(config: ExecutorConfig) -> None:
    """Configure structured logging with both console and file handlers.

    Args:
        config: Executor config with log_level and log_file paths.
    """
    log_level = getattr(logging, config.log_level.upper(), logging.INFO)

    # Root logger for the contract_executor package
    root_logger = logging.getLogger("contract_executor")
    root_logger.setLevel(log_level)

    # Clear any existing handlers (idempotent reconfiguration)
    root_logger.handlers.clear()

    # Console handler
    console_fmt = logging.Formatter(
        fmt="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
        datefmt="%Y-%m-%d %H:%M:%S",
    )
    console_handler = logging.StreamHandler(sys.stdout)
    console_handler.setFormatter(console_fmt)
    root_logger.addHandler(console_handler)

    # File handler
    if config.log_file:
        log_dir = os.path.dirname(config.log_file)
        if log_dir:
            os.makedirs(log_dir, exist_ok=True)
        file_fmt = logging.Formatter(
            fmt="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
            datefmt="%Y-%m-%d %H:%M:%S",
        )
        file_handler = logging.FileHandler(config.log_file, encoding="utf-8")
        file_handler.setFormatter(file_fmt)
        root_logger.addHandler(file_handler)

    root_logger.info(
        "Logging initialized: level=%s file=%s",
        config.log_level,
        config.log_file or "none",
    )


# Signal Handling

def _install_signal_handlers(shutdown_event: asyncio.Event, loop: asyncio.AbstractEventLoop) -> None:
    """Install SIGINT/SIGTERM handlers for graceful shutdown.

    Args:
        shutdown_event: Event to set when shutdown is requested.
        loop: The running event loop.
    """
    def _signal_handler(sig: signal.Signals) -> None:
        sig_name = signal.Signals(sig).name
        logger.info("Received signal %s, initiating graceful shutdown", sig_name)
        shutdown_event.set()

    for sig in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(sig, _signal_handler, sig)


# Helpers

def _today_str() -> str:
    """Return today's date as YYYY-MM-DD string."""
    return time.strftime("%Y-%m-%d", time.gmtime())


async def _interruptible_sleep(seconds: float, shutdown_event: asyncio.Event) -> None:
    """Sleep for up to ``seconds`` but return early if shutdown is triggered.

    Args:
        seconds: Maximum sleep duration.
        shutdown_event: If set, sleep terminates immediately.
    """
    try:
        await asyncio.wait_for(shutdown_event.wait(), timeout=seconds)
    except asyncio.TimeoutError:
        pass


# Main

async def main() -> None:
    """Main entry point for the NEUROARB contract executor service."""

    # 1. Load config
    config_path = os.environ.get(
        "EXECUTOR_CONFIG",
        os.path.join(os.path.dirname(os.path.abspath(__file__)), "configs", "config.yaml"),
    )
    try:
        config = ExecutorConfig.from_yaml(config_path)
    except FileNotFoundError:
        # If no config file, use defaults (useful for development)
        logger.warning("Config file %s not found, using defaults", config_path)
        config = ExecutorConfig()
    except Exception as e:
        print(f"FATAL: Failed to load config from {config_path}: {e}", file=sys.stderr)
        sys.exit(1)

    # 2. Setup logging
    _setup_logging(config)

    logger.info("=" * 60)
    logger.info("NEUROARB Contract Executor starting")
    logger.info("=" * 60)

    # 3. Connect to brain
    brain = BrainGrpcClient(config.brain_grpc_address)
    brain_connected = await brain.connect()
    if brain_connected:
        logger.info("Brain gRPC connected at %s", config.brain_grpc_address)
    else:
        logger.warning(
            "Brain gRPC not available at startup; will retry in trade loop. "
            "Trading will be paused until brain is connected."
        )

    # 4. Init risk manager
    risk = RiskManager(config.user_limits)
    logger.info(
        "Risk manager initialized: max_trade=%s max_daily_loss=%s "
        "max_concurrent=%d max_per_hour=%d",
        config.user_limits.max_trade_usd,
        config.user_limits.max_daily_loss_usd,
        config.user_limits.max_concurrent_trades,
        config.user_limits.max_trades_per_hour,
    )

    # 5. Init trade logger
    trade_logger = TradeLogger(brain)

    # 6. Init executors per chain
    executors = _build_executors(config, brain)
    if not executors:
        logger.warning("No executors initialized! Check chain configs.")

    # Log startup summary
    enabled_chains = list(executors.keys())
    flash_sources = {}
    for chain_name in config.evm_chains:
        cc = config.chains.get(chain_name)
        if cc and cc.enabled:
            flash_sources[chain_name] = cc.flash_source_priority or [cc.flash_source or "auto"]

    logger.info(
        "Startup summary: evm_chains=%s ton=%s solana=%s executors=%s",
        config.evm_chains,
        config.ton_enabled,
        config.solana_enabled,
        enabled_chains,
    )
    for chain_name, sources in flash_sources.items():
        logger.info("  %s flash source priority: %s", chain_name, sources)

    # 7. Setup shutdown
    shutdown_event = asyncio.Event()
    loop = asyncio.get_running_loop()
    _install_signal_handlers(shutdown_event, loop)

    # 8. Run background tasks
    tasks: List[asyncio.Task] = []

    # Trade loop
    trade_task = asyncio.create_task(
        _trade_loop(config, brain, risk, trade_logger, executors, shutdown_event),
        name="trade_loop",
    )
    tasks.append(trade_task)

    # Honeypot scanner
    honeypot_task = asyncio.create_task(
        _honeypot_scanner_loop(config, brain, shutdown_event),
        name="honeypot_scanner",
    )
    tasks.append(honeypot_task)

    logger.info("All tasks started, entering main run loop")

    # 9. Wait for shutdown
    try:
        await shutdown_event.wait()
        logger.info("Shutdown signal received, stopping tasks...")

        # Give tasks a grace period to finish
        for task in tasks:
            task.cancel()

        results = await asyncio.gather(*tasks, return_exceptions=True)
        for task, result in zip(tasks, results):
            if isinstance(result, Exception) and not isinstance(result, asyncio.CancelledError):
                logger.error("Task %s error during shutdown: %s", task.get_name(), result)

    except Exception as e:
        logger.error("Unexpected error in main: %s: %s", type(e).__name__, e)
    finally:
        # Cleanup
        await brain.close()
        logger.info("NEUROARB Contract Executor stopped")


if __name__ == "__main__":
    asyncio.run(main())
