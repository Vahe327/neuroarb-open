"""
NEUROARB EVM Contract Executor
Production execution layer for SafeFlashArbitrage.sol.

Modules:
  - EvmFlashExecutor: Main executor orchestrating all components
  - EvmRouteBuilder: Builds ArbitrageRoute structs from opportunities
  - HoneypotChecker: On-chain honeypot detection (free eth_call)
  - GasManager: EIP-1559 gas pricing and estimation
  - EvmSimulator: Route simulation via contract's preflight/simulate
  - EvmBalanceTracker: Contract balance tracking and profit withdrawal

Data types:
  - ArbitrageRoute, SwapStep: Dataclasses matching Solidity structs
  - FlashSource, DexType: Enums matching Solidity enums
  - TradeResult: Execution result
  - SimulationResult: Simulation result
  - HoneypotReport: Honeypot scan result

Usage:
    from contract_executor.evm import (
        EvmFlashExecutor, EvmRouteBuilder,
        HoneypotChecker, GasManager,
        EvmSimulator, EvmBalanceTracker,
    )

    chain_config = {
        "chain": "arbitrum",
        "rpc_url": "https://arb1.arbitrum.io/rpc",
        "dex_routers": {"uniswap_v3": "0x...", "sushiswap": "0x..."},
        "known_tokens": {"WETH": "0x...", "USDT": "0x..."},
    }

    builder = EvmRouteBuilder(chain_config)
    route = builder.build_simple_arb(opportunity, brain_decision)

    executor = EvmFlashExecutor(chain_config, contract_addr, private_key)
    result = executor.execute_opportunity(route, brain_decision)
"""

from .flash_executor import EvmFlashExecutor, TradeResult, CircuitBreaker
from .route_builder import (
    EvmRouteBuilder,
    ArbitrageRoute,
    SwapStep,
    FlashSource,
    DexType,
)
from .honeypot_checker import HoneypotChecker, HoneypotReport
from .gas_manager import GasManager
from .simulator import EvmSimulator, SimulationResult
from .balance_tracker import EvmBalanceTracker

__all__ = [
    # Main executor
    "EvmFlashExecutor",
    "TradeResult",
    "CircuitBreaker",
    # Route building
    "EvmRouteBuilder",
    "ArbitrageRoute",
    "SwapStep",
    "FlashSource",
    "DexType",
    # Honeypot detection
    "HoneypotChecker",
    "HoneypotReport",
    # Gas management
    "GasManager",
    # Simulation
    "EvmSimulator",
    "SimulationResult",
    # Balance tracking
    "EvmBalanceTracker",
]
