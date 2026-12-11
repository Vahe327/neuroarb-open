"""
NEUROARB Contract Executor -- Configuration
Loads chain configs, contract addresses, user limits from YAML + env vars.
Private keys are NEVER stored in config -- always from environment variables.
"""

import logging
import os
from dataclasses import dataclass, field
from enum import Enum
from typing import Dict, List, Optional

logger = logging.getLogger("contract_executor")

# Default config path
_DEFAULT_CONFIG_PATH = os.path.join(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
    "configs",
    "config.yaml",
)


class ChainType(str, Enum):
    """Supported blockchain types."""
    EVM = "evm"
    TON = "ton"
    SOLANA = "solana"


class FlashSource(str, Enum):
    """
    Flash loan source priority.
    Balancer = 0% fee (ALWAYS preferred).
    UniV2 Flash = 0.3% fee (fallback).
    Own funds = last resort (no fee but capital risk).
    NEVER use Aave (variable fee, complex).
    """
    BALANCER = "balancer"
    UNIV2_FLASH = "univ2_flash"
    OWN_FUNDS = "own_funds"


# Flash source priority: lower index = higher priority
FLASH_SOURCE_PRIORITY: List[FlashSource] = [
    FlashSource.BALANCER,      # 0% fee
    FlashSource.UNIV2_FLASH,   # 0.3% fee
    FlashSource.OWN_FUNDS,     # no fee but uses own capital
]

# Well-known contract addresses
# Balancer Vault -- same address on all EVM chains that support it
BALANCER_VAULT = "0xBA12222222228d8Ba445958a75a0704d566BF2C8"


@dataclass
class RouterConfig:
    """A single DEX router with optional factory/quoter."""
    name: str
    router_address: str
    factory_address: str = ""
    quoter_address: str = ""
    fee_bps: int = 30  # 0.3% default


@dataclass
class ChainConfig:
    """Configuration for one blockchain."""
    name: str
    chain_id: int
    type: ChainType
    rpc_http: str
    rpc_wss: str = ""
    flash_arb_address: str = ""
    honeypot_scanner_address: str = ""
    routers: Dict[str, RouterConfig] = field(default_factory=dict)
    enabled: bool = True
    native_token: str = ""
    native_decimals: int = 18
    block_time_ms: int = 2000

    @property
    def has_flash_loans(self) -> bool:
        """Whether this chain supports Balancer flash loans."""
        return self.type == ChainType.EVM and any(
            r.name.lower() == "balancer" for r in self.routers.values()
        )


@dataclass
class UserLimits:
    """User-configurable trading limits."""
    max_slippage_bps: int = 300           # 3%
    min_profit_usd: float = 5.0           # minimum $5 profit
    max_gas_usd: float = 5.0              # max gas cost
    max_trade_usd: float = 500.0          # max single trade size
    max_daily_gas_usd: float = 50.0       # daily gas budget
    allowed_chains: List[str] = field(default_factory=list)
    allowed_dexes: List[str] = field(default_factory=list)


@dataclass
class ExecutorConfig:
    """
    Master configuration for the contract executor.
    Loads from YAML (configs/config.yaml) with env var overrides.
    """
    chains: Dict[str, ChainConfig] = field(default_factory=dict)
    limits: UserLimits = field(default_factory=UserLimits)
    brain_grpc_address: str = "unix:///tmp/neuroarb_brain.sock"
    brain_grpc_timeout_sec: float = 5.0
    trade_log_dir: str = "logs/trades"
    dry_run: bool = True

    @classmethod
    def load(cls, config_path: Optional[str] = None) -> "ExecutorConfig":
        """
        Load configuration from YAML file + environment overrides.
        Falls back to built-in defaults if YAML is unavailable.
        """
        cfg = cls()

        yaml_data = _load_yaml(config_path or _DEFAULT_CONFIG_PATH)
        if yaml_data is not None:
            cfg = _apply_yaml(cfg, yaml_data)
        else:
            logger.warning(
                "Config file not found, using built-in defaults",
                extra={"path": config_path or _DEFAULT_CONFIG_PATH},
            )
            cfg = _apply_builtin_defaults(cfg)

        cfg = _apply_env_overrides(cfg)

        chain_count = len([c for c in cfg.chains.values() if c.enabled])
        logger.info(
            "Executor config loaded",
            extra={
                "chains_total": len(cfg.chains),
                "chains_enabled": chain_count,
                "dry_run": cfg.dry_run,
                "brain_grpc": cfg.brain_grpc_address,
            },
        )
        return cfg

    def get_chain(self, name: str) -> Optional[ChainConfig]:
        """Get chain config by name (case-insensitive)."""
        return self.chains.get(name.lower())

    def get_enabled_chains(self) -> Dict[str, ChainConfig]:
        """Return only enabled chains."""
        return {k: v for k, v in self.chains.items() if v.enabled}

    def get_flash_source_for_chain(self, chain_name: str) -> FlashSource:
        """
        Determine best flash loan source for a chain.
        Priority: Balancer (0%) > UniV2 Flash > Own funds.
        """
        chain = self.get_chain(chain_name)
        if chain is None:
            return FlashSource.OWN_FUNDS

        if chain.type != ChainType.EVM:
            # TON/Solana do not support flash loans
            return FlashSource.OWN_FUNDS

        if chain.has_flash_loans:
            return FlashSource.BALANCER

        # Check if any UniV2-style router is available for flash swap
        for router in chain.routers.values():
            if router.factory_address and router.factory_address != "0x" + "0" * 40:
                return FlashSource.UNIV2_FLASH

        return FlashSource.OWN_FUNDS


# YAML loading

def _load_yaml(path: str) -> Optional[dict]:
    """Load YAML config file. Returns None if unavailable."""
    try:
        import yaml  # optional dependency at module level
    except ImportError:
        logger.error("PyYAML not installed, cannot load config from YAML")
        return None

    if not os.path.isfile(path):
        return None

    try:
        with open(path, "r", encoding="utf-8") as f:
            data = yaml.safe_load(f)
        if not isinstance(data, dict):
            logger.error("Config YAML root is not a dict", extra={"path": path})
            return None
        return data
    except yaml.YAMLError as exc:
        logger.error("Failed to parse YAML config", extra={"path": path, "error": str(exc)})
        return None
    except OSError as exc:
        logger.error("Failed to read config file", extra={"path": path, "error": str(exc)})
        return None


def _apply_yaml(cfg: ExecutorConfig, data: dict) -> ExecutorConfig:
    """Populate ExecutorConfig from parsed YAML data."""
    # Trading mode
    trading = data.get("trading", {})
    cfg.dry_run = trading.get("mode", "dry_run") == "dry_run"

    # User limits from trading section
    cfg.limits.max_slippage_bps = int(float(trading.get("max_slippage_pct", 3.0)) * 100)
    cfg.limits.min_profit_usd = float(trading.get("min_profit_usd", 5.0))
    cfg.limits.max_gas_usd = float(trading.get("max_gas_cost_usd", 5.0))
    cfg.limits.max_trade_usd = float(trading.get("max_position_usd", 500.0))

    risk = data.get("risk", {})
    cfg.limits.max_daily_gas_usd = float(risk.get("max_daily_loss_usd", 50.0))

    # Brain gRPC address
    cfg.brain_grpc_address = os.environ.get(
        "BRAIN_GRPC_ADDRESS",
        "unix:///tmp/neuroarb_brain.sock",
    )

    # Log dir
    cfg.trade_log_dir = os.environ.get("EXECUTOR_TRADE_LOG_DIR", "logs/trades")

    # Chains
    chains_data = data.get("chains", {})
    cfg.chains = {}

    for chain_name, chain_data in chains_data.items():
        if not isinstance(chain_data, dict):
            continue
        chain_cfg = _parse_chain(chain_name, chain_data)
        if chain_cfg is not None:
            cfg.chains[chain_name.lower()] = chain_cfg

    return cfg


def _parse_chain(name: str, data: dict) -> Optional[ChainConfig]:
    """Parse a single chain section from YAML."""
    name_lower = name.lower()

    # Determine chain type
    if name_lower == "ton":
        chain_type = ChainType.TON
    elif name_lower == "solana":
        chain_type = ChainType.SOLANA
    else:
        chain_type = ChainType.EVM

    # RPC endpoints
    rpc_data = data.get("rpc", {})
    if isinstance(rpc_data, dict):
        rpc_http = rpc_data.get("primary", "")
        rpc_wss = rpc_data.get("ws_primary", "")
    else:
        rpc_http = ""
        rpc_wss = ""

    # For TON, use liteserver info (not standard RPC)
    if chain_type == ChainType.TON:
        liteservers = data.get("liteservers", [])
        if liteservers and isinstance(liteservers, list):
            rpc_http = liteservers[0].get("host", "") if isinstance(liteservers[0], dict) else ""

    chain_id = int(data.get("chain_id", 0))
    enabled = data.get("enabled", False)

    # Native token info
    native_map = {
        "ton": ("TON", 9),
        "solana": ("SOL", 9),
        "bsc": ("BNB", 18),
        "arbitrum": ("ETH", 18),
        "base": ("ETH", 18),
        "polygon": ("MATIC", 18),
        "optimism": ("ETH", 18),
        "scroll": ("ETH", 18),
        "linea": ("ETH", 18),
        "mantle": ("MNT", 18),
        "blast": ("ETH", 18),
    }
    native_token, native_decimals = native_map.get(name_lower, ("ETH", 18))

    # Block time
    block_time_map = {
        "arbitrum": 250,
        "bsc": 3000,
        "polygon": 2000,
        "base": 2000,
        "optimism": 2000,
        "solana": 400,
        "ton": 5000,
    }
    block_time_ms = block_time_map.get(name_lower, 2000)

    # Parse routers / DEXes
    routers: Dict[str, RouterConfig] = {}
    dex_data = data.get("dex", {})
    if isinstance(dex_data, dict):
        for dex_name, dex_cfg in dex_data.items():
            if not isinstance(dex_cfg, dict):
                continue
            router = _parse_router(dex_name, dex_cfg)
            if router is not None:
                routers[dex_name.lower()] = router

    cfg = ChainConfig(
        name=name_lower,
        chain_id=chain_id,
        type=chain_type,
        rpc_http=rpc_http,
        rpc_wss=rpc_wss,
        routers=routers,
        enabled=enabled,
        native_token=native_token,
        native_decimals=native_decimals,
        block_time_ms=block_time_ms,
    )

    # Flash arb / honeypot scanner from env (never in YAML for security)
    env_prefix = f"EXECUTOR_{name_lower.upper()}"
    cfg.flash_arb_address = os.environ.get(f"{env_prefix}_FLASH_ARB_ADDRESS", "")
    cfg.honeypot_scanner_address = os.environ.get(f"{env_prefix}_HONEYPOT_SCANNER_ADDRESS", "")

    return cfg


def _parse_router(name: str, data: dict) -> Optional[RouterConfig]:
    """Parse a DEX router config from YAML."""
    # Try different key patterns used in config.yaml
    router_addr = (
        data.get("router_v2")
        or data.get("router_v3")
        or data.get("router")
        or data.get("router_address")
        or ""
    )
    factory_addr = (
        data.get("factory_v2")
        or data.get("factory_v3")
        or data.get("factory")
        or data.get("factory_address")
        or ""
    )
    quoter_addr = data.get("quoter_v3", "") or data.get("quoter", "")
    fee_bps = int(data.get("fee", 30))

    return RouterConfig(
        name=name,
        router_address=router_addr,
        factory_address=factory_addr,
        quoter_address=quoter_addr,
        fee_bps=fee_bps,
    )


# Built-in defaults (when YAML is missing)

def _apply_builtin_defaults(cfg: ExecutorConfig) -> ExecutorConfig:
    """
    Hard-coded chain configs as fallback.
    Router addresses from well-known deployments.
    """
    # Arbitrum
    arb_routers = {
        "uniswap": RouterConfig(
            name="uniswap",
            router_address="0xE592427A0AEce92De3Edee1F18E0157C05861564",
            factory_address="0x1F98431c8aD98523631AE4a59f267346ea31F984",
            quoter_address="0xb27308f9F90D607463bb33eA1BeBb41C27CE5AB6",
            fee_bps=30,
        ),
        "sushiswap": RouterConfig(
            name="sushiswap",
            router_address="0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506",
            factory_address="0xc35DADB65012eC5796536bD9864eD8773aBc74C4",
            fee_bps=30,
        ),
        "camelot": RouterConfig(
            name="camelot",
            router_address="0xc873fEcbd354f5A56E00E710B90EF4201db2448d",
            factory_address="0x6EcCab422D763aC031210895C81787E87B43A652",
            fee_bps=30,
        ),
        "balancer": RouterConfig(
            name="balancer",
            router_address=BALANCER_VAULT,
            factory_address="",
            fee_bps=0,
        ),
        "traderjoe": RouterConfig(
            name="traderjoe",
            router_address="0xbeE5c10Cf6E4F68f831E11C1D9E59B43560B3642",
            factory_address="0x1886D09C9Ade0c5DB822D85D21678Db67B6c2982",
            fee_bps=30,
        ),
        "ramses": RouterConfig(
            name="ramses",
            router_address="0xAAA87963EFeB6f7E0a2711F397663105Acb1805e",
            factory_address="0xAAA20D08e59F6561f242b08513D36266C5A29415",
            fee_bps=30,
        ),
        "chronos": RouterConfig(
            name="chronos",
            router_address="0xE708aA9E887980750C040a6A2Cb901c37Aa34f3b",
            factory_address="0xCe9240869391928253Ed9cc9Bcb8cb98CB5B0722",
            fee_bps=30,
        ),
    }
    cfg.chains["arbitrum"] = ChainConfig(
        name="arbitrum",
        chain_id=42161,
        type=ChainType.EVM,
        rpc_http=os.environ.get("ARBITRUM_RPC_HTTP", "https://arb1.arbitrum.io/rpc"),
        rpc_wss=os.environ.get("ARBITRUM_RPC_WSS", ""),
        routers=arb_routers,
        native_token="ETH",
        native_decimals=18,
        block_time_ms=250,
    )

    # BSC
    bsc_routers = {
        "pancakeswap": RouterConfig(
            name="pancakeswap",
            router_address="0x10ED43C718714eb63d5aA57B78B54704E256024E",
            factory_address="0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73",
            fee_bps=25,
        ),
        "biswap": RouterConfig(
            name="biswap",
            router_address="0x3a6d8cA21D1CF76F653A67577FA0D27453350dD8",
            factory_address="0x858E3312ed3A876947EA49d572A7C42DE08af7EE",
            fee_bps=10,
        ),
        "apeswap": RouterConfig(
            name="apeswap",
            router_address="0xcF0feBd3f17CEf5b47b0cD257aCf6025c5BFf3b7",
            factory_address="0x0841BD0B734E4F5853f0dD8d7Ea041c241fb0Da6",
            fee_bps=20,
        ),
        "babyswap": RouterConfig(
            name="babyswap",
            router_address="0x325E343f1dE602396E256B67eFd1F61C3A6B38Bd",
            factory_address="0x86407bEa2078ea5f5EB5A52B2caA963bC1F889Da",
            fee_bps=30,
        ),
    }
    cfg.chains["bsc"] = ChainConfig(
        name="bsc",
        chain_id=56,
        type=ChainType.EVM,
        rpc_http=os.environ.get("BSC_RPC_HTTP", "https://bsc-dataseed1.binance.org"),
        rpc_wss=os.environ.get("BSC_RPC_WSS", ""),
        routers=bsc_routers,
        native_token="BNB",
        native_decimals=18,
        block_time_ms=3000,
    )

    # Base
    base_routers = {
        "baseswap": RouterConfig(
            name="baseswap",
            router_address="0x327Df1E6de05895d2ab08513aaDD9313Fe505d86",
            factory_address="0xFDa619b6d20975be80A10332cD39b9a4b0FAa8BB",
            fee_bps=30,
        ),
        "sushiswap": RouterConfig(
            name="sushiswap",
            router_address="0x6BDED42c6DA8FBf0d2bA55B2fa120C5e0c8D7891",
            factory_address="0x71524B4f93c58fcbF659783fCee636fSb8f0622859",
            fee_bps=30,
        ),
        "aerodrome": RouterConfig(
            name="aerodrome",
            router_address="0xcF77a3Ba9A5CA399B7c97c74d54e5b1Beb874E43",
            factory_address="0x420DD381b31aEf6683db6B902084cB0FFECe40Da",
            fee_bps=30,
        ),
        "balancer": RouterConfig(
            name="balancer",
            router_address=BALANCER_VAULT,
            factory_address="",
            fee_bps=0,
        ),
    }
    cfg.chains["base"] = ChainConfig(
        name="base",
        chain_id=8453,
        type=ChainType.EVM,
        rpc_http=os.environ.get("BASE_RPC_HTTP", "https://mainnet.base.org"),
        rpc_wss=os.environ.get("BASE_RPC_WSS", ""),
        routers=base_routers,
        native_token="ETH",
        native_decimals=18,
        block_time_ms=2000,
    )

    # Polygon
    polygon_routers = {
        "quickswap": RouterConfig(
            name="quickswap",
            router_address="0xa5E0829CaCEd8fFDD4De3c43696c57F7D7A678ff",
            factory_address="0x5757371414417b8C6CAad45bAeF941aBc7d3Ab32",
            fee_bps=30,
        ),
        "sushiswap": RouterConfig(
            name="sushiswap",
            router_address="0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506",
            factory_address="0xc35DADB65012eC5796536bD9864eD8773aBc74C4",
            fee_bps=30,
        ),
        "balancer": RouterConfig(
            name="balancer",
            router_address=BALANCER_VAULT,
            factory_address="",
            fee_bps=0,
        ),
    }
    cfg.chains["polygon"] = ChainConfig(
        name="polygon",
        chain_id=137,
        type=ChainType.EVM,
        rpc_http=os.environ.get("POLYGON_RPC_HTTP", "https://polygon-rpc.com"),
        rpc_wss=os.environ.get("POLYGON_RPC_WSS", ""),
        routers=polygon_routers,
        native_token="MATIC",
        native_decimals=18,
        block_time_ms=2000,
    )

    # TON
    ton_routers = {
        "stonfi": RouterConfig(
            name="stonfi",
            router_address="EQB3ncyBUTjZUA5EnFKR5_EnOMI9V1tTEAAPaiU71gc4TiUt",
            factory_address="EQB3ncyBUTjZUA5EnFKR5_EnOMI9V1tTEAAPaiU71gc4TiUt",
            fee_bps=30,
        ),
        "dedust": RouterConfig(
            name="dedust",
            router_address="EQDa4VOnTYlLvDJ0gZjNYm5PXfSmmtL6Vs6A_CZEtXCNICq_",
            factory_address="EQBfBWT7X2BHg9tXAxzhz2aKiNTU1tpt5NsiK0uSDW_YAJ67",
            fee_bps=30,
        ),
    }
    cfg.chains["ton"] = ChainConfig(
        name="ton",
        chain_id=0,
        type=ChainType.TON,
        rpc_http=os.environ.get("TON_RPC_HTTP", ""),
        routers=ton_routers,
        native_token="TON",
        native_decimals=9,
        block_time_ms=5000,
    )

    # Solana
    sol_routers = {
        "raydium": RouterConfig(
            name="raydium",
            router_address="675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8",
            fee_bps=25,
        ),
        "orca": RouterConfig(
            name="orca",
            router_address="whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc",
            fee_bps=30,
        ),
    }
    cfg.chains["solana"] = ChainConfig(
        name="solana",
        chain_id=0,
        type=ChainType.SOLANA,
        rpc_http=os.environ.get("SOLANA_RPC_HTTP", "https://api.mainnet-beta.solana.com"),
        rpc_wss=os.environ.get("SOLANA_RPC_WSS", ""),
        routers=sol_routers,
        native_token="SOL",
        native_decimals=9,
        block_time_ms=400,
    )

    return cfg


# Environment overrides

def _apply_env_overrides(cfg: ExecutorConfig) -> ExecutorConfig:
    """Apply environment variable overrides on top of config."""

    # Brain gRPC
    val = os.environ.get("BRAIN_GRPC_ADDRESS")
    if val:
        cfg.brain_grpc_address = val

    val = os.environ.get("BRAIN_GRPC_TIMEOUT_SEC")
    if val:
        try:
            cfg.brain_grpc_timeout_sec = float(val)
        except ValueError:
            logger.warning("Invalid BRAIN_GRPC_TIMEOUT_SEC", extra={"value": val})

    # Dry run
    val = os.environ.get("EXECUTOR_DRY_RUN")
    if val is not None:
        cfg.dry_run = val.lower() in ("1", "true", "yes")

    # Trade log dir
    val = os.environ.get("EXECUTOR_TRADE_LOG_DIR")
    if val:
        cfg.trade_log_dir = val

    # Limits
    val = os.environ.get("EXECUTOR_MAX_SLIPPAGE_BPS")
    if val:
        try:
            cfg.limits.max_slippage_bps = int(val)
        except ValueError:
            logger.warning("Invalid EXECUTOR_MAX_SLIPPAGE_BPS", extra={"value": val})

    val = os.environ.get("EXECUTOR_MIN_PROFIT_USD")
    if val:
        try:
            cfg.limits.min_profit_usd = float(val)
        except ValueError:
            logger.warning("Invalid EXECUTOR_MIN_PROFIT_USD", extra={"value": val})

    val = os.environ.get("EXECUTOR_MAX_GAS_USD")
    if val:
        try:
            cfg.limits.max_gas_usd = float(val)
        except ValueError:
            logger.warning("Invalid EXECUTOR_MAX_GAS_USD", extra={"value": val})

    val = os.environ.get("EXECUTOR_MAX_TRADE_USD")
    if val:
        try:
            cfg.limits.max_trade_usd = float(val)
        except ValueError:
            logger.warning("Invalid EXECUTOR_MAX_TRADE_USD", extra={"value": val})

    val = os.environ.get("EXECUTOR_MAX_DAILY_GAS_USD")
    if val:
        try:
            cfg.limits.max_daily_gas_usd = float(val)
        except ValueError:
            logger.warning("Invalid EXECUTOR_MAX_DAILY_GAS_USD", extra={"value": val})

    val = os.environ.get("EXECUTOR_ALLOWED_CHAINS")
    if val:
        cfg.limits.allowed_chains = [c.strip().lower() for c in val.split(",") if c.strip()]

    val = os.environ.get("EXECUTOR_ALLOWED_DEXES")
    if val:
        cfg.limits.allowed_dexes = [d.strip().lower() for d in val.split(",") if d.strip()]

    # Per-chain RPC overrides: EXECUTOR_{CHAIN}_RPC_HTTP, EXECUTOR_{CHAIN}_RPC_WSS
    for chain_name, chain_cfg in cfg.chains.items():
        env_prefix = f"EXECUTOR_{chain_name.upper()}"
        rpc_http = os.environ.get(f"{env_prefix}_RPC_HTTP")
        if rpc_http:
            chain_cfg.rpc_http = rpc_http
        rpc_wss = os.environ.get(f"{env_prefix}_RPC_WSS")
        if rpc_wss:
            chain_cfg.rpc_wss = rpc_wss

    return cfg
