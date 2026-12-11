"""Safe YAML config parser."""
import logging
from typing import Any, Dict

logger = logging.getLogger("brain_ml.bootstrap")

def parse_yaml(path: str) -> Dict[str, Any]:
    """Parse YAML file safely."""
    try:
        import yaml
    except ImportError:
        logger.warning("PyYAML not installed, skipping %s", path)
        return {}

    try:
        with open(path, "r") as f:
            data = yaml.safe_load(f)
        return data if isinstance(data, dict) else {}
    except Exception as e:
        logger.warning("Failed to parse %s: %s", path, e)
        return {}

def parse_chain_config(data: dict) -> dict:
    """Extract chains section from config."""
    return data.get("chains", {})

def parse_limits(data: dict) -> dict:
    """Extract limits tuning params."""
    return data

def parse_trading_config(data: dict) -> dict:
    """Extract trading config."""
    return data.get("trading", {})
