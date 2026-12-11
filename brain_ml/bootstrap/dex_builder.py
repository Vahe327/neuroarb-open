"""Build DEX info from chain configs."""
import logging
from dataclasses import dataclass, field
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml.bootstrap")


@dataclass
class DexInfo:
    name: str
    chain: str
    contracts: Dict[str, str] = field(default_factory=dict)  # router/factory/vault addresses
    dex_type: str = "uniswap_v2"  # uniswap_v2, uniswap_v3, solidly, etc.
    fee_bps: int = 30


def build_dexes(configs: dict) -> Dict[str, DexInfo]:
    """Extract all DEX configs from chains."""
    chains = configs.get("chains", {})
    result = {}

    for chain_name, chain_cfg in chains.items():
        if not isinstance(chain_cfg, dict):
            continue
        # Support both "dex" (singular, used in config.yaml) and "dexes" (plural)
        dexes_cfg = chain_cfg.get("dexes", chain_cfg.get("dex", {}))
        if isinstance(dexes_cfg, dict):
            for dex_name, dex_cfg in dexes_cfg.items():
                if not isinstance(dex_cfg, dict):
                    continue
                dex_id = f"{chain_name}:{dex_name}"
                contracts = {}
                # Support various naming: router, router_v2, router_v3, factory_v2, etc.
                for key, val in dex_cfg.items():
                    if isinstance(val, str) and _looks_like_address(val):
                        # Normalize key: router_v2 → router, factory_v3 → factory
                        base_key = key.split("_")[0] if "_" in key else key
                        if base_key in ("router", "factory", "quoter", "vault"):
                            contracts[key] = val

                result[dex_id] = DexInfo(
                    name=dex_name,
                    chain=chain_name,
                    contracts=contracts,
                    dex_type=dex_cfg.get("type", "uniswap_v2"),
                    fee_bps=int(dex_cfg.get("fee_bps", dex_cfg.get("fee", 30))),
                )

    return result


def _looks_like_address(value: str) -> bool:
    """Check if value looks like a blockchain address."""
    if not value:
        return False
    # EVM: 0x + 40 hex chars
    if value.startswith("0x") and len(value) == 42:
        return True
    # TON: EQ... (66 chars base64)
    if value.startswith("EQ") and len(value) >= 48:
        return True
    # Solana: base58, 32-44 chars
    if len(value) >= 32 and len(value) <= 44 and value.isalnum():
        return True
    return False
