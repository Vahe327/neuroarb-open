"""
NEUROARB Contract Executor
Bridges Python brain_ml to smart contracts on EVM/TON/Solana chains.

Provides:
- ExecutorConfig -- chain configs, contract addresses, user limits
- RouteOptimizer -- optimal flash/trade amount calculation
- RiskManager   -- pre-trade risk checks and circuit breaker
- ProfitCalculator -- net profit computation per chain
- TradeLogger   -- dual logging (file + gRPC to brain)
- RetryManager  -- exponential backoff retry with circuit breaker
"""

from contract_executor.config import (
    ExecutorConfig,
    ChainConfig,
    ChainType,
    FlashSource,
    FLASH_SOURCE_PRIORITY,
    BALANCER_VAULT,
    RouterConfig,
    UserLimits,
)
from contract_executor.common.route_optimizer import (
    RouteOptimizer,
    OpportunityInfo,
    BrainPrediction,
    OptimizedRoute,
)
from contract_executor.common.risk_manager import (
    RiskManager,
    TradeOpportunity,
    BrainDecision,
)
from contract_executor.common.profit_calculator import (
    ProfitCalculator,
    Route,
    SwapStep,
)
from contract_executor.common.trade_logger import (
    TradeLogger,
    TradeRecord,
)
from contract_executor.common.retry_manager import (
    RetryManager,
    CircuitBreaker,
)

__all__ = [
    # Config
    "ExecutorConfig",
    "ChainConfig",
    "ChainType",
    "FlashSource",
    "FLASH_SOURCE_PRIORITY",
    "BALANCER_VAULT",
    "RouterConfig",
    "UserLimits",
    # Route optimization
    "RouteOptimizer",
    "OpportunityInfo",
    "BrainPrediction",
    "OptimizedRoute",
    # Risk management
    "RiskManager",
    "TradeOpportunity",
    "BrainDecision",
    # Profit calculation
    "ProfitCalculator",
    "Route",
    "SwapStep",
    # Trade logging
    "TradeLogger",
    "TradeRecord",
    # Retry and circuit breaker
    "RetryManager",
    "CircuitBreaker",
]
