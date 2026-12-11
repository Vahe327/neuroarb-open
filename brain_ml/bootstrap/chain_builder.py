"""Build chain info from config data."""
import logging
from dataclasses import dataclass, field
from typing import Dict, List, Optional, Any

logger = logging.getLogger("brain_ml.bootstrap")


@dataclass
class ChainInfo:
    name: str
    chain_type: str  # evm, ton, solana, tron
    chain_id: Optional[int] = None
    enabled: bool = True
    rpcs: List[str] = field(default_factory=list)
    dexes: List[str] = field(default_factory=list)
    tokens_count: int = 0


def build_chains(configs: dict) -> Dict[str, dict]:
    """Build chain info from config.yaml data."""
    chains_raw = configs.get("chains", {})
    result = {}

    for name, cfg in chains_raw.items():
        if not isinstance(cfg, dict):
            continue

        chain_type = _detect_chain_type(name, cfg)
        rpcs = []
        if isinstance(cfg.get("rpcs"), list):
            rpcs = [r for r in cfg["rpcs"] if isinstance(r, str)]
        elif isinstance(cfg.get("rpc"), dict):
            # rpc: { primary: "...", backup: [...] }
            rpc_cfg = cfg["rpc"]
            if isinstance(rpc_cfg.get("primary"), str):
                rpcs.append(rpc_cfg["primary"])
            if isinstance(rpc_cfg.get("backup"), list):
                rpcs.extend(r for r in rpc_cfg["backup"] if isinstance(r, str))
        elif isinstance(cfg.get("rpc"), str):
            rpcs = [cfg["rpc"]]

        dex_names = []
        # Support both "dex" (singular, used in config.yaml) and "dexes" (plural)
        dexes_cfg = cfg.get("dexes", cfg.get("dex", {}))
        if isinstance(dexes_cfg, dict):
            dex_names = list(dexes_cfg.keys())
        elif isinstance(dexes_cfg, list):
            dex_names = [d.get("name", str(i)) for i, d in enumerate(dexes_cfg) if isinstance(d, dict)]

        result[name] = {
            "name": name,
            "type": chain_type,
            "chain_id": cfg.get("chain_id"),
            "enabled": cfg.get("enabled", True),
            "rpcs_count": len(rpcs),
            "rpcs": rpcs,
            "dexes": dex_names,
            "dex_count": len(dex_names),
        }

    return result


def _detect_chain_type(name: str, cfg: dict) -> str:
    """Detect chain type from name and config."""
    name_lower = name.lower()
    if name_lower in ("ton", "toncoin"):
        return "ton"
    if name_lower in ("solana", "sol"):
        return "solana"
    if name_lower in ("tron", "trx"):
        return "tron"
    if cfg.get("chain_id") is not None:
        return "evm"
    # Default to EVM for unknown chains
    return "evm"
