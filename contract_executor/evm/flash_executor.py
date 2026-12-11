"""
NEUROARB EVM Flash Executor
Main executor that orchestrates honeypot checks, simulation, gas management,
transaction building, signing, sending, and result parsing.

Production execution flow:
  1. Honeypot check all tokens in route
  2. Simulate route via eth_call (free)
  3. Build EIP-1559 transaction
  4. Estimate gas with 20% buffer
  5. Sign with private key
  6. Send (optionally via private RPC / Flashbots)
  7. Wait for receipt with timeout
  8. Parse TradeExecuted event for profit

Includes: nonce management, circuit breaker (5 fails = 10 min pause),
private RPC support, and structured logging.
"""

from __future__ import annotations

import json
import logging
import os
import threading
import time
from dataclasses import dataclass, field
from typing import Any, Dict, List, Optional

from ..txgate import ensure_open
from .route_builder import ArbitrageRoute, FlashSource
from .simulator import EvmSimulator, SimulationResult
from .honeypot_checker import HoneypotChecker
from .gas_manager import GasManager

logger = logging.getLogger("neuroarb.evm.flash_executor")

# Path to ABI files
_ABI_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), "abi")

# Transaction confirmation timeout
TX_TIMEOUT_SEC = 60

# Gas estimate buffer: 120%
GAS_BUFFER_NUM = 12
GAS_BUFFER_DEN = 10

# Circuit breaker settings
CIRCUIT_BREAKER_THRESHOLD = 5      # Consecutive failures to trigger
CIRCUIT_BREAKER_COOLDOWN_SEC = 600  # 10 minutes

# Private RPC endpoints for MEV protection per chain
PRIVATE_RPC: Dict[str, str] = {
    "ethereum": "https://relay.flashbots.net",
    "arbitrum": "https://relay.flashbots.net",  # Flashbots on Arbitrum
    # BSC, Polygon, etc. — send direct (no Flashbots equivalent widely available)
    # "bsc": direct
    # "polygon": direct
}


@dataclass
class TradeResult:
    """Result of an arbitrage trade execution."""
    success: bool
    profit_wei: int              # Profit in flash token units (wei)
    gas_cost_wei: int            # Gas cost in native token (wei)
    tx_hash: str                 # Transaction hash
    block_number: int            # Block where tx was included
    reason: str                  # "OK" or failure reason
    execution_time_ms: int       # Total execution time in milliseconds
    flash_source: str            # Flash source used (name)
    simulation_profit: int       # What simulation predicted

    def to_dict(self) -> Dict[str, Any]:
        return {
            "success": self.success,
            "profit_wei": str(self.profit_wei),
            "gas_cost_wei": str(self.gas_cost_wei),
            "tx_hash": self.tx_hash,
            "block_number": self.block_number,
            "reason": self.reason,
            "execution_time_ms": self.execution_time_ms,
            "flash_source": self.flash_source,
            "simulation_profit": str(self.simulation_profit),
        }


class CircuitBreaker:
    """
    Circuit breaker: opens after N consecutive failures, pauses for cooldown.

    Prevents burning gas on repeated failures when something is wrong
    (e.g. contract paused, RPC issues, chain congestion).
    """

    def __init__(
        self,
        threshold: int = CIRCUIT_BREAKER_THRESHOLD,
        cooldown_sec: int = CIRCUIT_BREAKER_COOLDOWN_SEC,
    ) -> None:
        self._threshold = threshold
        self._cooldown_sec = cooldown_sec
        self._consecutive_failures = 0
        self._opened_at: Optional[float] = None
        self._lock = threading.Lock()
        self._total_trips = 0

    def is_open(self) -> bool:
        """Check if circuit breaker is currently open (blocking execution)."""
        with self._lock:
            if self._opened_at is None:
                return False
            elapsed = time.time() - self._opened_at
            if elapsed >= self._cooldown_sec:
                # Cooldown expired, close the circuit
                self._opened_at = None
                self._consecutive_failures = 0
                logger.info("Circuit breaker closed after %.0f sec cooldown", elapsed)
                return False
            return True

    def record_success(self) -> None:
        """Record a successful execution. Resets failure counter."""
        with self._lock:
            self._consecutive_failures = 0
            self._opened_at = None

    def record_failure(self) -> None:
        """Record a failed execution. May trip the circuit breaker."""
        with self._lock:
            self._consecutive_failures += 1
            if self._consecutive_failures >= self._threshold and self._opened_at is None:
                self._opened_at = time.time()
                self._total_trips += 1
                logger.warning(
                    "Circuit breaker OPENED after %d consecutive failures (trip #%d, "
                    "cooldown %d sec)",
                    self._consecutive_failures,
                    self._total_trips,
                    self._cooldown_sec,
                )

    @property
    def consecutive_failures(self) -> int:
        with self._lock:
            return self._consecutive_failures

    @property
    def total_trips(self) -> int:
        with self._lock:
            return self._total_trips


class EvmFlashExecutor:
    """
    Main EVM arbitrage executor using SafeFlashArbitrage contract.

    Orchestrates:
      - HoneypotChecker: validates token safety
      - EvmSimulator: simulates route profit via eth_call
      - GasManager: EIP-1559 gas pricing
      - Transaction building, signing, and sending
      - Receipt parsing and profit extraction
      - Nonce management
      - Circuit breaker for failure protection

    Supports private RPC (Flashbots) for MEV protection.
    """

    def __init__(
        self,
        chain_config: Dict[str, Any],
        contract_address: str,
        private_key: str,
    ) -> None:
        """
        Initialize flash executor.

        Args:
            chain_config: Dict with:
                - rpc_url: Primary RPC endpoint
                - chain: chain name (e.g. "arbitrum", "bsc")
                - use_private_rpc: bool, send via Flashbots (optional, default False)
                - honeypot_scanner_address: on-chain scanner (optional)
                - known_tokens: dict symbol -> address (optional)
                - max_gas_price: max gas price cap in wei (optional)
            contract_address: Deployed SafeFlashArbitrage contract address.
            private_key: Private key for signing transactions. NEVER log this.
        """
        self._chain = chain_config.get("chain", "unknown")
        self._rpc_url = chain_config.get("rpc_url", "")
        self._contract_address = contract_address
        self._private_key = private_key  # NEVER log
        self._use_private_rpc = chain_config.get("use_private_rpc", False)

        # Sub-components
        self._simulator = EvmSimulator(chain_config, contract_address)
        self._honeypot_checker = HoneypotChecker(chain_config)
        self._gas_manager = GasManager(chain_config)
        self._circuit_breaker = CircuitBreaker()

        # Lazy web3
        self._w3 = None
        self._w3_private = None  # Separate web3 for private RPC
        self._contract = None
        self._account = None

        # Nonce management
        self._nonce: Optional[int] = None
        self._nonce_lock = threading.Lock()

        # Stats
        self._total_executed = 0
        self._total_success = 0
        self._total_profit_wei = 0
        self._stats_lock = threading.Lock()

        logger.info(
            "EvmFlashExecutor initialized",
            extra={
                "chain": self._chain,
                "contract": contract_address[:10] + "...",
                "use_private_rpc": self._use_private_rpc,
            },
        )

    # Lazy web3 initialization

    def _ensure_web3(self) -> Any:
        """Lazily initialize web3, contract, and account."""
        if self._w3 is not None:
            return self._w3

        try:
            from web3 import Web3
        except ImportError as exc:
            raise RuntimeError(
                "web3 package required for EvmFlashExecutor. Install: pip install web3"
            ) from exc

        try:
            from eth_account import Account
        except ImportError as exc:
            raise RuntimeError(
                "eth-account package required. Install: pip install eth-account"
            ) from exc

        if not self._rpc_url:
            raise ValueError("rpc_url is required for EvmFlashExecutor")

        # Primary RPC
        if self._rpc_url.startswith("ws"):
            self._w3 = Web3(Web3.WebsocketProvider(self._rpc_url))
        else:
            self._w3 = Web3(Web3.HTTPProvider(self._rpc_url))

        if not self._w3.is_connected():
            raise ConnectionError(f"Failed to connect to primary RPC: {self._rpc_url}")

        # Private RPC for MEV protection
        if self._use_private_rpc:
            private_url = PRIVATE_RPC.get(self._chain.lower())
            if private_url:
                self._w3_private = Web3(Web3.HTTPProvider(private_url))
                logger.info(
                    "Private RPC enabled",
                    extra={"chain": self._chain, "url": private_url[:30] + "..."},
                )

        # Load contract ABI
        abi_path = os.path.join(_ABI_DIR, "SafeFlashArbitrage.json")
        try:
            with open(abi_path, "r") as f:
                abi = json.load(f)
        except (FileNotFoundError, json.JSONDecodeError) as exc:
            raise RuntimeError(f"Failed to load contract ABI: {exc}") from exc

        self._contract = self._w3.eth.contract(
            address=self._w3.to_checksum_address(self._contract_address),
            abi=abi,
        )

        # Account (NEVER log the private key)
        self._account = Account.from_key(self._private_key)

        return self._w3

    # Nonce management

    def _get_nonce(self) -> int:
        """Get the next nonce, refreshing from chain if needed."""
        with self._nonce_lock:
            if self._nonce is None:
                w3 = self._ensure_web3()
                self._nonce = w3.eth.get_transaction_count(self._account.address, "pending")
            return self._nonce

    def _increment_nonce(self) -> None:
        """Increment nonce after successful send."""
        with self._nonce_lock:
            if self._nonce is not None:
                self._nonce += 1

    def _reset_nonce(self) -> None:
        """Reset nonce to force re-fetch from chain."""
        with self._nonce_lock:
            self._nonce = None

    # Public: execute opportunity

    def execute_opportunity(
        self,
        route: ArbitrageRoute,
        brain_decision: Optional[Dict[str, Any]] = None,
    ) -> TradeResult:
        """
        Execute an arbitrage opportunity through the SafeFlashArbitrage contract.

        Full flow:
          1. Circuit breaker check
          2. Honeypot check all tokens in route
          3. Simulate route (free eth_call)
          4. Check gas price acceptability
          5. Build EIP-1559 transaction
          6. Estimate gas (with 20% buffer)
          7. Sign transaction
          8. Send (via private RPC if configured)
          9. Wait for receipt (60s timeout)
          10. Parse TradeExecuted event for actual profit

        Args:
            route: ArbitrageRoute to execute.
            brain_decision: Optional brain ML decision with:
                - gas_multiplier: priority fee adjustment (float)
                - skip_honeypot: force skip honeypot check (bool)

        Returns:
            TradeResult with execution details.
        """
        start_time = time.monotonic()
        brain = brain_decision or {}
        simulation_profit = 0

        # Step 1: Circuit breaker
        if self._circuit_breaker.is_open():
            return self._fail_result(
                reason="Circuit breaker open — pausing execution",
                start_time=start_time,
                simulation_profit=0,
                flash_source=route.flash_source.name,
            )

        try:
            w3 = self._ensure_web3()
        except Exception as exc:
            self._circuit_breaker.record_failure()
            return self._fail_result(
                reason=f"Web3 init failed: {str(exc)[:100]}",
                start_time=start_time,
                simulation_profit=0,
                flash_source=route.flash_source.name,
            )

        # Step 2: Honeypot check
        if not brain.get("skip_honeypot", False):
            for step in route.steps:
                # Check tokenOut of each step (tokenIn is already trusted in circular routes)
                if not self._honeypot_checker.check(
                    token=step.token_out,
                    router=step.router,
                    base_token=route.flash_token,
                ):
                    return self._fail_result(
                        reason=f"Honeypot detected: {step.token_out[:10]}...",
                        start_time=start_time,
                        simulation_profit=0,
                        flash_source=route.flash_source.name,
                    )

        # Step 3: Simulate
        sim_result = self._simulator.simulate(route)
        simulation_profit = sim_result.expected_profit

        if not sim_result.would_succeed:
            return self._fail_result(
                reason=f"Simulation failed: {sim_result.reason}",
                start_time=start_time,
                simulation_profit=simulation_profit,
                flash_source=route.flash_source.name,
            )

        # Step 4: Gas price check
        if not self._gas_manager.is_gas_price_acceptable():
            return self._fail_result(
                reason="Gas price exceeds maximum",
                start_time=start_time,
                simulation_profit=simulation_profit,
                flash_source=route.flash_source.name,
            )

        # Step 5: Build transaction
        route_tuple = route.to_tuple()
        gas_multiplier = brain.get("gas_multiplier", 1.0)

        try:
            max_fee = self._gas_manager.get_max_fee()
            priority_fee = self._gas_manager.get_priority_fee(brain_multiplier=gas_multiplier)
            nonce = self._get_nonce()

            tx = self._contract.functions.execute(route_tuple).build_transaction({
                "from": self._account.address,
                "nonce": nonce,
                "maxFeePerGas": max_fee,
                "maxPriorityFeePerGas": priority_fee,
                "chainId": w3.eth.chain_id,
            })
        except Exception as exc:
            self._circuit_breaker.record_failure()
            return self._fail_result(
                reason=f"TX build failed: {str(exc)[:100]}",
                start_time=start_time,
                simulation_profit=simulation_profit,
                flash_source=route.flash_source.name,
            )

        # Step 6: Estimate gas
        try:
            gas_estimate = self._gas_manager.estimate_gas({
                "from": tx["from"],
                "to": tx["to"],
                "data": tx["data"],
                "maxFeePerGas": tx["maxFeePerGas"],
                "maxPriorityFeePerGas": tx["maxPriorityFeePerGas"],
            })
            tx["gas"] = gas_estimate
        except Exception as exc:
            self._circuit_breaker.record_failure()
            return self._fail_result(
                reason=f"Gas estimation failed (tx would revert): {str(exc)[:100]}",
                start_time=start_time,
                simulation_profit=simulation_profit,
                flash_source=route.flash_source.name,
            )

        # Step 7: Sign transaction
        try:
            ensure_open()
            signed_tx = w3.eth.account.sign_transaction(tx, self._private_key)
        except Exception as exc:
            self._circuit_breaker.record_failure()
            return self._fail_result(
                reason=f"Signing failed: {str(exc)[:100]}",
                start_time=start_time,
                simulation_profit=simulation_profit,
                flash_source=route.flash_source.name,
            )

        # Step 8: Send transaction
        try:
            send_w3 = self._w3_private if self._w3_private else w3
            ensure_open()
            tx_hash = send_w3.eth.send_raw_transaction(signed_tx.raw_transaction)
            tx_hash_hex = tx_hash.hex()
            self._increment_nonce()
        except Exception as exc:
            self._reset_nonce()  # Nonce may be stale
            self._circuit_breaker.record_failure()
            return self._fail_result(
                reason=f"Send failed: {str(exc)[:100]}",
                start_time=start_time,
                simulation_profit=simulation_profit,
                flash_source=route.flash_source.name,
            )

        logger.info(
            "Transaction sent",
            extra={
                "chain": self._chain,
                "tx_hash": tx_hash_hex,
                "gas": tx["gas"],
                "max_fee_gwei": tx["maxFeePerGas"] / 1e9,
                "nonce": nonce,
            },
        )

        # Step 9: Wait for receipt
        try:
            receipt = w3.eth.wait_for_transaction_receipt(tx_hash, timeout=TX_TIMEOUT_SEC)
        except Exception as exc:
            # TX might still be pending — don't increment failure count
            return self._fail_result(
                reason=f"Receipt timeout ({TX_TIMEOUT_SEC}s): {str(exc)[:100]}",
                start_time=start_time,
                simulation_profit=simulation_profit,
                flash_source=route.flash_source.name,
                tx_hash=tx_hash_hex,
            )

        # Step 10: Parse result
        elapsed_ms = int((time.monotonic() - start_time) * 1000)

        if receipt["status"] == 0:
            # Transaction reverted on-chain
            self._circuit_breaker.record_failure()
            gas_cost = receipt["gasUsed"] * receipt.get("effectiveGasPrice", max_fee)

            with self._stats_lock:
                self._total_executed += 1

            logger.warning(
                "Trade reverted on-chain",
                extra={
                    "chain": self._chain,
                    "tx_hash": tx_hash_hex,
                    "gas_used": receipt["gasUsed"],
                    "gas_cost_wei": str(gas_cost),
                    "block": receipt["blockNumber"],
                },
            )

            return TradeResult(
                success=False,
                profit_wei=0,
                gas_cost_wei=gas_cost,
                tx_hash=tx_hash_hex,
                block_number=receipt["blockNumber"],
                reason="Transaction reverted on-chain",
                execution_time_ms=elapsed_ms,
                flash_source=route.flash_source.name,
                simulation_profit=simulation_profit,
            )

        # Success! Parse profit from TradeExecuted event
        profit_wei = self._parse_profit_from_receipt(receipt)
        gas_cost = receipt["gasUsed"] * receipt.get("effectiveGasPrice", max_fee)

        self._circuit_breaker.record_success()

        with self._stats_lock:
            self._total_executed += 1
            self._total_success += 1
            self._total_profit_wei += profit_wei

        logger.info(
            "Trade executed successfully",
            extra={
                "chain": self._chain,
                "tx_hash": tx_hash_hex,
                "profit_wei": str(profit_wei),
                "gas_cost_wei": str(gas_cost),
                "gas_used": receipt["gasUsed"],
                "block": receipt["blockNumber"],
                "flash_source": route.flash_source.name,
                "elapsed_ms": elapsed_ms,
            },
        )

        return TradeResult(
            success=True,
            profit_wei=profit_wei,
            gas_cost_wei=gas_cost,
            tx_hash=tx_hash_hex,
            block_number=receipt["blockNumber"],
            reason="OK",
            execution_time_ms=elapsed_ms,
            flash_source=route.flash_source.name,
            simulation_profit=simulation_profit,
        )

    # Receipt parsing

    def _parse_profit_from_receipt(self, receipt: Dict[str, Any]) -> int:
        """
        Parse profit from TradeExecuted event in transaction receipt.

        TradeExecuted event signature:
          TradeExecuted(uint256 indexed id, FlashSource source, uint256 flashAmount,
                        uint256 profit, uint8 hops, uint256 gasUsed)

        Args:
            receipt: Transaction receipt from w3.eth.wait_for_transaction_receipt.

        Returns:
            Profit in wei extracted from event, or 0 if event not found.
        """
        try:
            # Parse TradeExecuted events from receipt
            events = self._contract.events.TradeExecuted().process_receipt(receipt)
            if events:
                # Use the first TradeExecuted event
                return events[0]["args"]["profit"]
        except Exception as exc:
            logger.warning(
                "Failed to parse TradeExecuted event: %s", str(exc)[:100]
            )

        # Fallback: try to decode manually from logs
        # TradeExecuted topic0 = keccak256("TradeExecuted(uint256,uint8,uint256,uint256,uint8,uint256)")
        try:
            for log in receipt.get("logs", []):
                if log["address"].lower() == self._contract_address.lower():
                    # Decode non-indexed args: source, flashAmount, profit, hops, gasUsed
                    # profit is the 3rd non-indexed arg (offset 64 bytes = index 2)
                    if len(log["data"]) >= 130:  # 0x + at least 3 * 64 hex chars
                        data_hex = log["data"]
                        if data_hex.startswith("0x"):
                            data_hex = data_hex[2:]
                        # profit is at offset 2 * 32 = 64 bytes = 128 hex chars
                        profit_hex = data_hex[128:192]
                        if profit_hex:
                            return int(profit_hex, 16)
        except Exception as exc:
            logger.debug("Manual log parsing failed: %s", str(exc)[:80])

        return 0

    # Helpers

    def _fail_result(
        self,
        reason: str,
        start_time: float,
        simulation_profit: int,
        flash_source: str,
        tx_hash: str = "",
    ) -> TradeResult:
        """Create a failure TradeResult."""
        elapsed_ms = int((time.monotonic() - start_time) * 1000)

        logger.debug(
            "Execution failed",
            extra={
                "chain": self._chain,
                "reason": reason[:100],
                "elapsed_ms": elapsed_ms,
            },
        )

        return TradeResult(
            success=False,
            profit_wei=0,
            gas_cost_wei=0,
            tx_hash=tx_hash,
            block_number=0,
            reason=reason,
            execution_time_ms=elapsed_ms,
            flash_source=flash_source,
            simulation_profit=simulation_profit,
        )

    # Stats

    def get_stats(self) -> Dict[str, Any]:
        """Get executor statistics."""
        with self._stats_lock:
            return {
                "chain": self._chain,
                "total_executed": self._total_executed,
                "total_success": self._total_success,
                "total_profit_wei": str(self._total_profit_wei),
                "success_rate": (
                    self._total_success / self._total_executed
                    if self._total_executed > 0 else 0
                ),
                "circuit_breaker_open": self._circuit_breaker.is_open(),
                "circuit_breaker_trips": self._circuit_breaker.total_trips,
                "consecutive_failures": self._circuit_breaker.consecutive_failures,
            }

    @property
    def circuit_breaker(self) -> CircuitBreaker:
        """Access the circuit breaker for external monitoring."""
        return self._circuit_breaker

    @property
    def honeypot_checker(self) -> HoneypotChecker:
        """Access the honeypot checker for external operations."""
        return self._honeypot_checker

    @property
    def gas_manager(self) -> GasManager:
        """Access the gas manager for external queries."""
        return self._gas_manager

    @property
    def simulator(self) -> EvmSimulator:
        """Access the simulator for external simulations."""
        return self._simulator
