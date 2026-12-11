"""Scans the Go project to discover configuration and code patterns."""
import os
import re
import logging
from dataclasses import dataclass, field
from typing import Dict, List, Optional, Any

logger = logging.getLogger("brain_ml.bootstrap")


@dataclass
class ProjectScanResult:
    configs: Dict[str, Any] = field(default_factory=dict)      # parsed config.yaml
    limits: Dict[str, Any] = field(default_factory=dict)       # parsed limits.yaml
    token_lists: Dict[str, List[dict]] = field(default_factory=dict)  # chain -> tokens
    env_keys: List[str] = field(default_factory=list)          # available env key names
    dependencies: List[str] = field(default_factory=list)      # go.mod deps
    event_signatures: List[str] = field(default_factory=list)  # 0x+64hex from Go code
    solana_programs: List[str] = field(default_factory=list)    # program IDs
    chains: Dict[str, dict] = field(default_factory=dict)      # extracted chain configs


class ProjectScanner:
    def __init__(self, project_root: str):
        self.root = os.path.abspath(project_root)

    def scan(self) -> ProjectScanResult:
        result = ProjectScanResult()
        result.configs = self._scan_configs()
        result.limits = self._scan_limits()
        result.token_lists = self._scan_token_lists()
        result.env_keys = self._scan_env()
        result.dependencies = self._scan_dependencies()
        sigs, progs = self._scan_go_code()
        result.event_signatures = sigs
        result.solana_programs = progs
        result.chains = self._extract_chains(result.configs)
        return result

    def _scan_configs(self) -> dict:
        from brain_ml.bootstrap.config_parser import parse_yaml
        path = os.path.join(self.root, "configs", "config.yaml")
        if os.path.exists(path):
            return parse_yaml(path)
        return {}

    def _scan_limits(self) -> dict:
        from brain_ml.bootstrap.config_parser import parse_yaml
        path = os.path.join(self.root, "configs", "limits.yaml")
        if os.path.exists(path):
            return parse_yaml(path)
        return {}

    def _scan_token_lists(self) -> Dict[str, List[dict]]:
        from brain_ml.bootstrap.token_builder import build_tokens_from_file
        tokens_dir = os.path.join(self.root, "configs", "tokens")
        result = {}
        if os.path.isdir(tokens_dir):
            for fname in os.listdir(tokens_dir):
                if fname.endswith(".json"):
                    chain = fname.replace(".json", "")
                    fpath = os.path.join(tokens_dir, fname)
                    tokens = build_tokens_from_file(fpath)
                    if tokens:
                        result[chain] = tokens
        return result

    def _scan_env(self) -> List[str]:
        env_path = os.path.join(self.root, ".env")
        keys = []
        if os.path.exists(env_path):
            try:
                with open(env_path, "r") as f:
                    for line in f:
                        line = line.strip()
                        if line and not line.startswith("#") and "=" in line:
                            key = line.split("=", 1)[0].strip()
                            keys.append(key)
            except Exception as e:
                logger.warning("Failed to scan .env: %s", e)
        return keys

    def _scan_dependencies(self) -> List[str]:
        gomod = os.path.join(self.root, "go.mod")
        deps = []
        if os.path.exists(gomod):
            try:
                with open(gomod, "r") as f:
                    in_require = False
                    for line in f:
                        line = line.strip()
                        if line.startswith("require ("):
                            in_require = True
                            continue
                        if in_require and line == ")":
                            in_require = False
                            continue
                        if in_require and line:
                            parts = line.split()
                            if parts:
                                deps.append(parts[0])
            except Exception as e:
                logger.warning("Failed to scan go.mod: %s", e)
        return deps

    def _scan_go_code(self) -> tuple:
        """Find event signatures and Solana program IDs in Go source."""
        event_sigs = set()
        program_ids = set()
        internal_dir = os.path.join(self.root, "internal")
        if not os.path.isdir(internal_dir):
            return [], []

        sig_pattern = re.compile(r'0x[a-fA-F0-9]{64}')
        prog_pattern = re.compile(r'[1-9A-HJ-NP-Za-km-z]{32,44}')  # base58

        for dirpath, _, filenames in os.walk(internal_dir):
            for fname in filenames:
                if not fname.endswith(".go"):
                    continue
                fpath = os.path.join(dirpath, fname)
                try:
                    with open(fpath, "r", errors="ignore") as f:
                        content = f.read()
                    for m in sig_pattern.finditer(content):
                        event_sigs.add(m.group())
                    # Only look for program IDs in scanner/solana related files
                    if "solana" in fname.lower() or "yellowstone" in fname.lower():
                        for m in prog_pattern.finditer(content):
                            val = m.group()
                            if len(val) >= 32 and not val.startswith("0x"):
                                program_ids.add(val)
                except Exception:
                    pass

        return sorted(event_sigs), sorted(program_ids)

    def _extract_chains(self, configs: dict) -> Dict[str, dict]:
        from brain_ml.bootstrap.chain_builder import build_chains
        return build_chains(configs)
