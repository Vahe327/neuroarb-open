"""World model - structured representation of the entire trading environment."""
import logging
from typing import Dict, List, Optional, Any

logger = logging.getLogger("brain_ml.bootstrap")


class WorldModel:
    """
    Structured map of all chains, DEXes, tokens, and infrastructure.
    Built from ProjectScanResult at startup.
    Updated as the brain discovers new data.
    """

    def __init__(self):
        self.chains: Dict[str, dict] = {}
        self.dexes: Dict[str, dict] = {}
        self.tokens: Dict[str, List[dict]] = {}  # chain -> tokens
        self.infrastructure: Dict[str, Any] = {}
        self.api_keys: List[str] = []
        self.trading_config: Dict[str, Any] = {}
        self.limits: Dict[str, Any] = {}
        self.event_signatures: List[str] = []
        self.solana_programs: List[str] = []
        self.dependencies: List[str] = []

    @classmethod
    def build_from_scan(cls, scan_result) -> "WorldModel":
        """Construct WorldModel from ProjectScanResult."""
        from brain_ml.bootstrap.dex_builder import build_dexes
        from brain_ml.bootstrap.config_parser import parse_trading_config

        world = cls()
        world.chains = scan_result.chains
        world.tokens = scan_result.token_lists
        world.api_keys = scan_result.env_keys
        world.event_signatures = scan_result.event_signatures
        world.solana_programs = scan_result.solana_programs
        world.dependencies = scan_result.dependencies
        world.limits = scan_result.limits
        world.trading_config = parse_trading_config(scan_result.configs)

        # Build DEXes from config
        dexes = build_dexes(scan_result.configs)
        world.dexes = {k: {
            "name": v.name,
            "chain": v.chain,
            "contracts": v.contracts,
            "type": v.dex_type,
            "fee_bps": v.fee_bps,
        } for k, v in dexes.items()}

        return world

    def summary(self) -> str:
        """Human-readable summary."""
        lines = [
            "=" * 60,
            "WORLD MODEL SUMMARY",
            "=" * 60,
            f"Chains:       {len(self.chains)}",
        ]

        for name, info in self.chains.items():
            chain_type = info.get("type", "?")
            dex_count = info.get("dex_count", 0)
            enabled = "ON" if info.get("enabled", True) else "OFF"
            lines.append(f"  - {name} ({chain_type}) [{enabled}] {dex_count} DEXes")

        lines.append(f"DEXes:        {len(self.dexes)}")

        total_tokens = sum(len(v) for v in self.tokens.values())
        lines.append(f"Tokens:       {total_tokens} across {len(self.tokens)} chains")

        lines.append(f"API keys:     {len(self.api_keys)} detected")
        lines.append(f"Go deps:      {len(self.dependencies)}")
        lines.append(f"Event sigs:   {len(self.event_signatures)}")
        lines.append(f"Solana progs: {len(self.solana_programs)}")

        if self.trading_config:
            cfg_keys = ", ".join(self.trading_config.keys())
            lines.append(f"Trading cfg:  {cfg_keys}")

        lines.append("=" * 60)
        return "\n".join(lines)

    def to_dict(self) -> dict:
        """Serializable representation."""
        return {
            "chains": self.chains,
            "dexes": self.dexes,
            "tokens_count": {k: len(v) for k, v in self.tokens.items()},
            "api_keys_count": len(self.api_keys),
            "trading_config": self.trading_config,
            "limits": self.limits,
        }

    def get_active_chains(self) -> Dict[str, dict]:
        """Return only enabled chains."""
        return {k: v for k, v in self.chains.items() if v.get("enabled", True)}

    def get_dexes_for_chain(self, chain: str) -> Dict[str, dict]:
        """Return DEXes for a specific chain."""
        return {k: v for k, v in self.dexes.items() if v.get("chain") == chain}

    def get_tokens_for_chain(self, chain: str) -> List[dict]:
        """Return tokens for a specific chain."""
        return self.tokens.get(chain, [])
