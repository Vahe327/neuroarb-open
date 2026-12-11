"""
NEUROARB EVM Simulator
Simulates arbitrage routes via eth_call (free, no gas cost).

Uses the contract's preflight() and simulate() view functions plus
local gas estimation to determine if a route would succeed.
"""

from __future__ import annotations

import json
import logging
import os
import time
from dataclasses import dataclass
from typing import Any, Dict, Optional

from .route_builder import ArbitrageRoute, FlashSource

logger = logging.getLogger("neuroarb.evm.simulator")

# Path to ABI files
_ABI_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), "abi")


@dataclass
class SimulationResult:
    """Result of a route simulation."""
    would_succeed: bool
    expected_profit: int      # Profit in wei (flash token units)
    gas_estimate: int         # Estimated gas units
    reason: str               # "OK" or failure reason
    best_source: FlashSource  # Recommended flash source from contract
    simulation_time_ms: int   # How long the simulation took

    def to_dict(self) -> Dict[str, Any]:
        return {
            "would_succeed": self.would_succeed,
            "expected_profit": str(self.expected_profit),
            "gas_estimate": self.gas_estimate,
            "reason": self.reason,
            "best_source": self.best_source.name,
            "simulation_time_ms": self.simulation_time_ms,
        }


class EvmSimulator:
    """
    Simulates arbitrage routes on-chain via eth_call.

    Uses SafeFlashArbitrage.preflight() and simulate() to verify that
    a route would succeed before spending gas on real execution.
    All calls are free (read-only eth_call).
    """

    def __init__(self, chain_config: Dict[str, Any], contract_address: str) -> None:
        """
        Initialize simulator.

        Args:
            chain_config: Dict with:
                - rpc_url: RPC endpoint
                - chain: chain name
            contract_address: Deployed SafeFlashArbitrage contract address.
        """
        self._chain = chain_config.get("chain", "unknown")
        self._rpc_url = chain_config.get("rpc_url", "")
        self._contract_address = contract_address

        self._w3 = None
        self._contract = None

        logger.info(
            "EvmSimulator initialized",
            extra={
                "chain": self._chain,
                "contract": contract_address[:10] + "...",
            },
        )

    # Lazy web3 initialization

    def _ensure_web3(self) -> Any:
        """Lazily initialize web3 and contract instances."""
        if self._w3 is not None:
            return self._w3

        try:
            from web3 import Web3
        except ImportError as exc:
            raise RuntimeError(
                "web3 package required for EvmSimulator. Install: pip install web3"
            ) from exc

        if not self._rpc_url:
            raise ValueError("rpc_url is required for EvmSimulator")

        if self._rpc_url.startswith("ws"):
            self._w3 = Web3(Web3.WebsocketProvider(self._rpc_url))
        else:
            self._w3 = Web3(Web3.HTTPProvider(self._rpc_url))

        if not self._w3.is_connected():
            raise ConnectionError(f"Failed to connect to RPC: {self._rpc_url}")

        # Load contract ABI
        abi_path = os.path.join(_ABI_DIR, "SafeFlashArbitrage.json")
        try:
            with open(abi_path, "r") as f:
                abi = json.load(f)
        except (FileNotFoundError, json.JSONDecodeError) as exc:
            raise RuntimeError(f"Failed to load contract ABI from {abi_path}: {exc}") from exc

        self._contract = self._w3.eth.contract(
            address=self._w3.to_checksum_address(self._contract_address),
            abi=abi,
        )

        return self._w3

    # Public: simulate route

    def simulate(self, route: ArbitrageRoute) -> SimulationResult:
        """
        Simulate an arbitrage route via eth_call.

        Performs two checks:
          1. preflight(route) — validates router approvals, token safety, circularity
          2. simulate(route) — estimates actual profit through DEX quotes

        Both are free eth_call invocations (no gas spent).

        Args:
            route: ArbitrageRoute to simulate.

        Returns:
            SimulationResult with success/failure info and expected profit.
        """
        start_time = time.monotonic()

        try:
            w3 = self._ensure_web3()
        except Exception as exc:
            return SimulationResult(
                would_succeed=False,
                expected_profit=0,
                gas_estimate=0,
                reason=f"Web3 connection failed: {str(exc)[:100]}",
                best_source=FlashSource.NONE,
                simulation_time_ms=int((time.monotonic() - start_time) * 1000),
            )

        route_tuple = route.to_tuple()

        # Step 1: Preflight check
        try:
            safe, reason = self._contract.functions.preflight(route_tuple).call()
            if not safe:
                return SimulationResult(
                    would_succeed=False,
                    expected_profit=0,
                    gas_estimate=0,
                    reason=f"Preflight failed: {reason}",
                    best_source=FlashSource.NONE,
                    simulation_time_ms=int((time.monotonic() - start_time) * 1000),
                )
        except Exception as exc:
            revert_reason = self._parse_revert_reason(exc)
            return SimulationResult(
                would_succeed=False,
                expected_profit=0,
                gas_estimate=0,
                reason=f"Preflight reverted: {revert_reason}",
                best_source=FlashSource.NONE,
                simulation_time_ms=int((time.monotonic() - start_time) * 1000),
            )

        # Step 2: Full simulation
        try:
            would_succeed, expected_profit, best_source_int, info = (
                self._contract.functions.simulate(route_tuple).call()
            )

            try:
                best_source = FlashSource(best_source_int)
            except ValueError:
                best_source = FlashSource.NONE

        except Exception as exc:
            revert_reason = self._parse_revert_reason(exc)
            return SimulationResult(
                would_succeed=False,
                expected_profit=0,
                gas_estimate=0,
                reason=f"Simulation reverted: {revert_reason}",
                best_source=FlashSource.NONE,
                simulation_time_ms=int((time.monotonic() - start_time) * 1000),
            )

        # Step 3: Gas estimation (only if simulation says profitable)
        gas_estimate = 0
        if would_succeed:
            gas_estimate = self._estimate_execution_gas(route_tuple, w3)

        elapsed_ms = int((time.monotonic() - start_time) * 1000)

        result = SimulationResult(
            would_succeed=would_succeed,
            expected_profit=expected_profit,
            gas_estimate=gas_estimate,
            reason=info if info else ("OK" if would_succeed else "Not profitable"),
            best_source=best_source,
            simulation_time_ms=elapsed_ms,
        )

        if would_succeed:
            logger.info(
                "Simulation passed",
                extra={
                    "chain": self._chain,
                    "expected_profit": str(expected_profit),
                    "gas_estimate": gas_estimate,
                    "best_source": best_source.name,
                    "elapsed_ms": elapsed_ms,
                },
            )
        else:
            logger.debug(
                "Simulation failed",
                extra={
                    "chain": self._chain,
                    "reason": result.reason[:100],
                    "elapsed_ms": elapsed_ms,
                },
            )

        return result

    # Gas estimation

    def _estimate_execution_gas(self, route_tuple: tuple, w3: Any) -> int:
        """
        Estimate gas for execute() call via eth_estimateGas.

        This gives a realistic gas estimate for the actual transaction.
        Returns 0 if estimation fails (transaction would revert).
        """
        try:
            # Build the execute() call data
            tx_data = self._contract.functions.execute(route_tuple).build_transaction({
                "from": self._contract.address,  # Simulate as contract itself (authorized)
                "gas": 0,
                "gasPrice": 0,
            })

            estimated = w3.eth.estimate_gas({
                "from": tx_data.get("from", self._contract.address),
                "to": self._contract.address,
                "data": tx_data.get("data", b""),
            })

            return estimated
        except Exception as exc:
            logger.debug(
                "Gas estimation for execute() failed: %s",
                str(exc)[:100],
            )
            return 0

    # Revert reason parsing

    @staticmethod
    def _parse_revert_reason(exc: Exception) -> str:
        """
        Extract human-readable revert reason from an eth_call exception.

        Handles common web3.py exception formats:
          - ContractLogicError: "execution reverted: <reason>"
          - ValueError with 'message' key
          - Raw hex data with Error(string) selector
        """
        exc_str = str(exc)

        # web3.py ContractLogicError format
        if "execution reverted:" in exc_str:
            idx = exc_str.index("execution reverted:")
            return exc_str[idx + len("execution reverted:"):].strip()

        # ValueError with nested message
        if "message" in exc_str:
            # Try to extract from JSON-like structure
            try:
                import ast
                data = ast.literal_eval(exc_str)
                if isinstance(data, dict) and "message" in data:
                    msg = data["message"]
                    if "execution reverted:" in msg:
                        return msg.split("execution reverted:")[-1].strip()
                    return msg
            except Exception:
                pass

        # Error(string) selector: 0x08c379a0
        if "0x08c379a0" in exc_str:
            try:
                hex_idx = exc_str.index("0x08c379a0")
                hex_data = exc_str[hex_idx:]
                # Extract string from ABI-encoded Error(string)
                # Skip selector (4 bytes = 8 hex chars) + offset (32 bytes) + length (32 bytes)
                if len(hex_data) >= 138:  # 0x + 8 + 64 + 64 + at least 2
                    length_hex = hex_data[10 + 64:10 + 128]
                    str_length = int(length_hex, 16)
                    str_hex = hex_data[10 + 128:10 + 128 + str_length * 2]
                    return bytes.fromhex(str_hex).decode("utf-8", errors="replace")
            except Exception:
                pass

        # Fallback: return truncated exception string
        return exc_str[:200] if len(exc_str) > 200 else exc_str
