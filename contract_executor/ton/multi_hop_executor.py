"""
NEUROARB Contract Executor -- TON Multi-Hop (Triangle) Arbitrage Executor

Executes multi-hop arbitrage routes via the multi_hop.fc contract.

Contract: multi_hop.fc
  Opcode: 0xaa01bb02 (start_route)
  Opcode: 0xcc03dd04 (abort_route)
  Max hops: 4
  Supported DEXes: StonFi V2 (type=1), DeDust (type=2)

How multi-hop works on TON:
  1. Go/Python bot sends start_route with full step chain to the contract
  2. Contract executes FIRST swap (sends message to DEX)
  3. DEX returns jettons via transfer_notification -> contract auto-continues
  4. Each step result triggers the next step (on-chain state machine)
  5. After final step, contract records the trade

This is NOT atomic between swaps (1-2 blocks = 5-10 sec between each hop).
The contract is the orchestrator -- once started, it runs autonomously.

Risk: price can move between hops. Mitigated by:
  - min_out per step (slippage protection)
  - Deadline check (abort if too old)
  - Manual abort_route from brain/owner if stuck

All amounts in nanotons (1 TON = 1_000_000_000 nanotons).
"""

import asyncio
import logging
import time
from typing import Any, Dict, List, Optional, Tuple

from contract_executor.txgate import ensure_open
from contract_executor.ton.boc_builder import BocBuilder
from contract_executor.ton.forward_optimizer import ForwardOptimizer
from contract_executor.ton.swap_executor import TradeResult

logger = logging.getLogger("ton_executor")

# Lazy imports for pytoniq
_LiteBalancer = None
_Address = None
_WalletV4R2 = None


def _ensure_pytoniq() -> None:
    """Lazily import pytoniq types."""
    global _LiteBalancer, _Address, _WalletV4R2
    if _LiteBalancer is None:
        from pytoniq import LiteBalancer, WalletV4R2  # type: ignore[import]
        from pytoniq_core import Address  # type: ignore[import]
        _LiteBalancer = LiteBalancer
        _Address = Address
        _WalletV4R2 = WalletV4R2


# Constants

# Max route duration (seconds)
MAX_ROUTE_TIMEOUT: int = 300  # 5 minutes

# Poll interval when monitoring route progress
ROUTE_POLL_INTERVAL: float = 5.0  # seconds

# If stuck on same step for this long, consider abort
STEP_STUCK_TIMEOUT: float = 60.0  # seconds

# Default deadline offset
DEFAULT_DEADLINE_OFFSET: int = 300  # 5 minutes

# Max allowed hops (must match multi_hop.fc: throw_if(error::too_many_hops, total_steps > 4))
MAX_HOPS: int = 4


class TonMultiHopExecutor:
    """
    Executes triangle/multi-hop arbitrage via the multi_hop.fc contract.

    Lifecycle:
      1. Check no active route (contract can only run one at a time)
      2. Build linked list of steps with optimized forward amounts
      3. Send start_route to the contract
      4. Monitor route progress via get_route_state()
      5. Detect completion, timeout, or stuck state
      6. Abort if necessary

    Thread-safe: async operations only, no shared mutable state.
    """

    def __init__(self, config: Dict[str, Any]) -> None:
        """
        Initialize the multi-hop executor.

        Args:
            config: Configuration dict with keys:
                - contract_address: str -- multi_hop.fc deployed address
                - wallet_address: str -- our wallet address (owner/brain)
                - wallet_key: bytes -- private key for signing
                - network: str -- "mainnet" or "testnet"
                - max_slippage_bps: int -- per-step slippage in basis points (default 200)
                - deadline_offset: int -- seconds until deadline (default 300)
                - max_route_timeout: int -- max monitoring time (default 300)
        """
        self._contract_address: str = config["contract_address"]
        self._wallet_address: str = config["wallet_address"]
        self._wallet_key: bytes = config["wallet_key"]
        self._network: str = config.get("network", "mainnet")
        self._max_slippage_bps: int = config.get("max_slippage_bps", 200)
        self._deadline_offset: int = config.get("deadline_offset", DEFAULT_DEADLINE_OFFSET)
        self._max_route_timeout: int = config.get("max_route_timeout", MAX_ROUTE_TIMEOUT)

        # Forward amount optimizer (shared instance would be ideal)
        self._forward_optimizer = ForwardOptimizer()

        # Lazy-initialized LiteBalancer
        self._client: Optional[Any] = None
        self._client_lock = asyncio.Lock()
        self._connected: bool = False

        logger.info(
            "TonMultiHopExecutor initialized",
            extra={
                "contract": self._contract_address,
                "wallet": self._wallet_address,
                "network": self._network,
                "max_slippage_bps": self._max_slippage_bps,
                "max_route_timeout": self._max_route_timeout,
            },
        )

    # Connection

    async def connect(self) -> None:
        """Lazily initialize pytoniq LiteBalancer."""
        if self._client is not None:
            return

        async with self._client_lock:
            if self._client is not None:
                return

            _ensure_pytoniq()
            is_testnet = self._network == "testnet"

            client = _LiteBalancer.from_mainnet_config(
                trust_level=1
            ) if not is_testnet else _LiteBalancer.from_testnet_config(
                trust_level=1
            )
            await client.start_up()
            self._client = client
            self._connected = True

            logger.info(
                "TonMultiHopExecutor: LiteBalancer connected",
                extra={"network": self._network},
            )

    async def close(self) -> None:
        """Close the LiteBalancer connection."""
        if self._client is not None:
            try:
                await self._client.close_all()
            except Exception as exc:
                logger.warning(
                    "Error closing LiteBalancer for multi-hop",
                    extra={"error": str(exc)},
                )
            finally:
                self._client = None
                self._connected = False

    # Main: Execute Triangle Arbitrage

    async def execute_triangle(
        self,
        opportunity: Dict[str, Any],
        brain_decision: Optional[Dict[str, Any]] = None,
    ) -> TradeResult:
        """
        Execute a multi-hop (triangle) arbitrage route.

        Full flow:
          1. Check brain veto
          2. Check no active route on contract
          3. Get contract seqno
          4. Build step chain with optimized forwards and slippage
          5. Send start_route transaction
          6. Monitor route progress until completion/timeout/stuck
          7. Return TradeResult

        Args:
            opportunity: Dict with route parameters:
                - start_amount: int (nanotons/nanojettons for first step)
                - min_profit: int (minimum acceptable profit in nanotons)
                - steps: list of step dicts, each with:
                    - dex_type: int (1=StonFi, 2=DeDust)
                    - swap_type: int (0/1/2)
                    - expected_out: int (expected output for this step)
                    - router_or_vault: str
                    - token_wallet: str
                    - pool_address: str (optional)
            brain_decision: Optional brain ML decision with:
                - should_execute: bool
                - confidence: float
                - forward_overrides: list[int] (per-step forward overrides)
                - slippage_override_bps: int

        Returns:
            TradeResult with outcome info.
        """
        start_time = time.monotonic()

        # Check brain veto
        if brain_decision is not None:
            should_execute = brain_decision.get("should_execute", True)
            if not should_execute:
                confidence = brain_decision.get("confidence", 0.0)
                logger.info(
                    "Brain vetoed multi-hop execution",
                    extra={"confidence": confidence},
                )
                return TradeResult(
                    success=False,
                    reason=f"Brain vetoed execution (confidence={confidence:.2f})",
                    execution_time_ms=self._elapsed_ms(start_time),
                )

        # Ensure connected
        await self.connect()

        start_amount: int = opportunity["start_amount"]
        min_profit: int = opportunity["min_profit"]
        steps_data: List[Dict[str, Any]] = opportunity["steps"]
        total_steps = len(steps_data)

        logger.info(
            "Executing triangle arbitrage",
            extra={
                "total_steps": total_steps,
                "start_amount": start_amount,
                "min_profit": min_profit,
            },
        )

        # Validate
        if total_steps < 2 or total_steps > MAX_HOPS:
            return TradeResult(
                success=False,
                reason=f"Invalid step count: {total_steps} (must be 2-{MAX_HOPS})",
                execution_time_ms=self._elapsed_ms(start_time),
            )

        # Step 1: Check no active route
        try:
            active = await self.has_active_route()
            if active:
                logger.warning("Cannot start route: active route already exists")
                return TradeResult(
                    success=False,
                    reason="Contract has an active route (only one at a time)",
                    execution_time_ms=self._elapsed_ms(start_time),
                )
        except Exception as exc:
            logger.error("Failed to check active route", extra={"error": str(exc)})
            return TradeResult(
                success=False,
                reason=f"Failed to check active route: {exc}",
                execution_time_ms=self._elapsed_ms(start_time),
            )

        # Step 2: Get seqno
        try:
            seqno = await self._get_seqno()
        except Exception as exc:
            logger.error("Failed to get seqno", extra={"error": str(exc)})
            return TradeResult(
                success=False,
                reason=f"Failed to get seqno: {exc}",
                execution_time_ms=self._elapsed_ms(start_time),
            )

        # Step 3: Build steps chain
        try:
            steps_for_boc = self.build_steps_chain(
                route=steps_data,
                brain_decision=brain_decision,
            )
        except Exception as exc:
            logger.error("Failed to build steps chain", extra={"error": str(exc)})
            return TradeResult(
                success=False,
                reason=f"Failed to build steps chain: {exc}",
                execution_time_ms=self._elapsed_ms(start_time),
            )

        # Step 4: Build BOC
        deadline = int(time.time()) + self._deadline_offset

        try:
            boc_bytes = BocBuilder.encode_route_body(
                seqno=seqno,
                total_steps=total_steps,
                start_amount=start_amount,
                min_profit=min_profit,
                deadline=deadline,
                steps=steps_for_boc,
            )
        except Exception as exc:
            logger.error("Failed to build route BOC", extra={"error": str(exc)})
            return TradeResult(
                success=False,
                reason=f"Failed to build BOC: {exc}",
                execution_time_ms=self._elapsed_ms(start_time),
            )

        # Step 5: Calculate value
        total_value = BocBuilder.compute_route_value(
            steps=steps_for_boc,
            start_amount=start_amount,
        )

        # Step 6: Send transaction
        try:
            tx_hash = await self._send_to_contract(boc_bytes, total_value)
        except Exception as exc:
            logger.error("Failed to send route transaction", extra={"error": str(exc)})
            return TradeResult(
                success=False,
                reason=f"Failed to send transaction: {exc}",
                execution_time_ms=self._elapsed_ms(start_time),
            )

        logger.info(
            "Route transaction sent, monitoring progress",
            extra={
                "tx_hash": tx_hash,
                "total_steps": total_steps,
                "seqno": seqno,
                "deadline": deadline,
            },
        )

        # Step 7: Monitor route
        result = await self.monitor_route(
            timeout=self._max_route_timeout,
            poll_interval=ROUTE_POLL_INTERVAL,
        )

        result.tx_hash = tx_hash
        result.amount_in = start_amount
        result.execution_time_ms = self._elapsed_ms(start_time)

        if result.success:
            logger.info(
                "Triangle arbitrage completed",
                extra={
                    "tx_hash": tx_hash,
                    "profit_nano": result.profit_nano,
                    "execution_ms": result.execution_time_ms,
                    "total_steps": total_steps,
                },
            )
        else:
            logger.warning(
                "Triangle arbitrage failed",
                extra={
                    "tx_hash": tx_hash,
                    "reason": result.reason,
                    "execution_ms": result.execution_time_ms,
                },
            )

        return result

    # Build Steps Chain

    def build_steps_chain(
        self,
        route: List[Dict[str, Any]],
        brain_decision: Optional[Dict[str, Any]] = None,
    ) -> List[Dict[str, Any]]:
        """
        Build the list of step dicts for BOC encoding, with optimized
        forward_ton_amount and min_out per step.

        Args:
            route: List of raw step dicts from opportunity.
            brain_decision: Optional brain overrides.

        Returns:
            List of step dicts ready for BocBuilder.encode_route_body().
        """
        slippage_bps = self._max_slippage_bps
        if brain_decision is not None:
            slippage_bps = brain_decision.get("slippage_override_bps", slippage_bps)

        forward_overrides: Optional[List[int]] = None
        if brain_decision is not None:
            forward_overrides = brain_decision.get("forward_overrides")

        result: List[Dict[str, Any]] = []

        for i, step in enumerate(route):
            dex_type = step["dex_type"]
            swap_type = step["swap_type"]
            expected_out = step["expected_out"]
            router_or_vault = step["router_or_vault"]
            token_wallet = step["token_wallet"]
            pool_address = step.get("pool_address", "")

            # Calculate min_out with slippage (integer arithmetic)
            min_out = expected_out * (10000 - slippage_bps) // 10000
            if min_out < 0:
                min_out = 0

            # Get optimal forward amount
            brain_fwd = None
            if forward_overrides is not None and i < len(forward_overrides):
                brain_fwd = forward_overrides[i]

            forward_amount = self._forward_optimizer.get_optimal_forward(
                dex_type=dex_type,
                swap_type=swap_type,
                pool_address=pool_address,
                is_multi_hop=True,
                brain_override=brain_fwd,
            )

            result.append({
                "dex_type": dex_type,
                "swap_type": swap_type,
                "min_out": min_out,
                "forward_amount": forward_amount,
                "router_or_vault": router_or_vault,
                "token_wallet": token_wallet,
            })

        return result

    # Monitor Route Progress

    async def monitor_route(
        self,
        timeout: int = MAX_ROUTE_TIMEOUT,
        poll_interval: float = ROUTE_POLL_INTERVAL,
    ) -> TradeResult:
        """
        Monitor the active route until completion, timeout, or stuck.

        Polls get_route_state() to track:
          - current_step progression
          - Timeout detection
          - Stuck detection (same step for > STEP_STUCK_TIMEOUT)

        If stuck for > STEP_STUCK_TIMEOUT, automatically sends abort.

        Args:
            timeout: Maximum seconds to monitor.
            poll_interval: Seconds between polls.

        Returns:
            TradeResult with outcome.
        """
        start = time.monotonic()
        last_step = -1
        last_step_time = start

        while time.monotonic() - start < timeout:
            await asyncio.sleep(poll_interval)

            try:
                route_state = await self.get_route_state()
                route_id, current_step, total_steps, current_amount = route_state

                # Route completed (no active route anymore)
                if route_id == 0 and current_step == 0 and total_steps == 0:
                    active = await self.has_active_route()
                    if not active:
                        return TradeResult(
                            success=True,
                            reason="Route completed (all steps executed)",
                            amount_out=current_amount,
                        )

                # Check step progression
                if current_step != last_step:
                    logger.info(
                        "Route progress",
                        extra={
                            "route_id": route_id,
                            "current_step": current_step,
                            "total_steps": total_steps,
                            "current_amount": current_amount,
                        },
                    )
                    last_step = current_step
                    last_step_time = time.monotonic()

                # Stuck detection
                stuck_duration = time.monotonic() - last_step_time
                if stuck_duration > STEP_STUCK_TIMEOUT and current_step > 0:
                    logger.warning(
                        "Route stuck on same step, aborting",
                        extra={
                            "current_step": current_step,
                            "stuck_seconds": stuck_duration,
                        },
                    )
                    await self.abort_route()
                    return TradeResult(
                        success=False,
                        reason=f"Route stuck on step {current_step}/{total_steps} "
                               f"for {stuck_duration:.0f}s, aborted",
                        exit_code=-3,
                    )

                # Final step completed check
                if current_step >= total_steps:
                    return TradeResult(
                        success=True,
                        reason=f"Route completed ({total_steps} steps)",
                        amount_out=current_amount,
                    )

            except Exception as exc:
                logger.warning(
                    "Error polling route state",
                    extra={"error": str(exc), "elapsed": time.monotonic() - start},
                )
                # Continue polling -- transient errors expected

        # Timeout -- attempt abort
        logger.warning(
            "Route monitoring timed out, attempting abort",
            extra={"timeout": timeout},
        )
        try:
            await self.abort_route()
        except Exception as exc:
            logger.error("Failed to abort timed-out route", extra={"error": str(exc)})

        return TradeResult(
            success=False,
            reason=f"Route timed out after {timeout}s",
            exit_code=-2,
        )

    # Abort Route

    async def abort_route(self) -> None:
        """
        Send abort_route to the contract to cancel an active route.

        The contract clears the active route state.
        Any tokens/TON already on the contract remain there
        and can be withdrawn manually via withdraw/withdraw_jetton.

        Raises:
            ConnectionError: If sending fails.
        """
        await self.connect()

        logger.warning("Sending abort_route to contract")

        try:
            boc_bytes = BocBuilder.encode_abort_route_body()
            # abort_route needs minimal TON (just for gas)
            value = 50_000_000  # 0.05 TON for processing
            await self._send_to_contract(boc_bytes, value)

            logger.info("abort_route sent successfully")
        except Exception as exc:
            logger.error("Failed to send abort_route", extra={"error": str(exc)})
            raise ConnectionError(f"Failed to abort route: {exc}") from exc

    # Contract Get-Methods

    async def has_active_route(self) -> bool:
        """
        Check if the contract has an active route in progress.

        Calls has_active_route() get-method.

        Returns:
            True if there is an active route.
        """
        await self.connect()
        _ensure_pytoniq()

        try:
            contract_addr = _Address(self._contract_address)
            result = await self._client.run_get_method(
                address=contract_addr,
                method="has_active_route",
                stack=[],
            )

            if not result or len(result) == 0:
                return False

            # Returns -1 (true) or 0 (false) in TVM convention
            return int(result[0]) != 0

        except Exception as exc:
            logger.error("Failed to check active route", extra={"error": str(exc)})
            raise ConnectionError(f"Failed to check active route: {exc}") from exc

    async def get_route_state(self) -> Tuple[int, int, int, int]:
        """
        Get the current route state from the contract.

        Calls get_route_state() get-method.

        Returns:
            Tuple of (route_id, current_step, total_steps, current_amount).
            All zeros if no active route.
        """
        await self.connect()
        _ensure_pytoniq()

        try:
            contract_addr = _Address(self._contract_address)
            result = await self._client.run_get_method(
                address=contract_addr,
                method="get_route_state",
                stack=[],
            )

            if not result or len(result) < 4:
                return (0, 0, 0, 0)

            return (
                int(result[0]),  # route_id
                int(result[1]),  # current_step
                int(result[2]),  # total_steps
                int(result[3]),  # current_amount
            )

        except Exception as exc:
            logger.error("Failed to get route state", extra={"error": str(exc)})
            raise ConnectionError(f"Failed to get route state: {exc}") from exc

    async def get_stats(self) -> Dict[str, int]:
        """
        Get contract statistics via get_stats() get-method.

        Returns:
            Dict with keys: trades, profit, seqno.
        """
        await self.connect()
        _ensure_pytoniq()

        try:
            contract_addr = _Address(self._contract_address)
            result = await self._client.run_get_method(
                address=contract_addr,
                method="get_stats",
                stack=[],
            )

            if not result or len(result) < 3:
                raise ValueError("get_stats returned insufficient data")

            return {
                "trades": int(result[0]),
                "profit": int(result[1]),
                "seqno": int(result[2]),
            }
        except Exception as exc:
            raise ConnectionError(f"Failed to get stats: {exc}") from exc

    # Internal: Get Seqno

    async def _get_seqno(self) -> int:
        """Get contract seqno."""
        _ensure_pytoniq()

        try:
            contract_addr = _Address(self._contract_address)
            result = await self._client.run_get_method(
                address=contract_addr,
                method="get_seqno",
                stack=[],
            )

            if not result or len(result) == 0:
                raise ValueError("get_seqno returned empty result")

            return int(result[0])
        except ValueError:
            raise
        except Exception as exc:
            raise ConnectionError(f"Failed to get seqno: {exc}") from exc

    # Internal: Send Transaction

    async def _send_to_contract(self, body_boc: bytes, value: int) -> str:
        """Send an internal message to the contract via our wallet."""
        _ensure_pytoniq()

        try:
            from pytoniq_core import Cell  # type: ignore[import]

            contract_addr = _Address(self._contract_address)
            body_cell = Cell.from_boc(body_boc)
            if isinstance(body_cell, list):
                body_cell = body_cell[0]

            wallet = await _WalletV4R2.from_private_key(
                provider=self._client,
                private_key=self._wallet_key,
            )

            ensure_open()
            tx_hash = await wallet.transfer(
                destination=contract_addr,
                amount=value,
                body=body_cell,
            )

            tx_hash_hex = tx_hash.hex() if isinstance(tx_hash, bytes) else str(tx_hash)
            return tx_hash_hex

        except Exception as exc:
            raise ConnectionError(f"Failed to send to contract: {exc}") from exc

    # Utility

    @staticmethod
    def _elapsed_ms(start: float) -> int:
        """Calculate elapsed milliseconds since start."""
        return int((time.monotonic() - start) * 1000)

    @property
    def forward_optimizer(self) -> ForwardOptimizer:
        """Access the forward optimizer (for stats/debugging)."""
        return self._forward_optimizer
