"""Build token info from token list files."""
import json
import logging
from dataclasses import dataclass
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml.bootstrap")


@dataclass
class TokenInfo:
    address: str
    symbol: str
    name: str = ""
    decimals: int = 18
    chain: str = ""


def build_tokens_from_file(filepath: str) -> List[dict]:
    """Parse token list JSON file. Handles multiple formats."""
    try:
        with open(filepath, "r") as f:
            data = json.load(f)
    except Exception as e:
        logger.warning("Failed to parse token file %s: %s", filepath, e)
        return []

    return _parse_token_data(data)


def _parse_token_data(data) -> List[dict]:
    """Parse token data from various formats."""
    tokens = []

    if isinstance(data, list):
        # Direct array of tokens
        for item in data:
            tok = _extract_token(item)
            if tok:
                tokens.append(tok)
    elif isinstance(data, dict):
        # {tokens: [...]} format
        if "tokens" in data and isinstance(data["tokens"], list):
            for item in data["tokens"]:
                tok = _extract_token(item)
                if tok:
                    tokens.append(tok)
        else:
            # Try individual token
            tok = _extract_token(data)
            if tok:
                tokens.append(tok)

    return tokens


def _extract_token(item) -> Optional[dict]:
    """Extract token info from a dict."""
    if not isinstance(item, dict):
        return None

    address = item.get("address", item.get("addr", ""))
    symbol = item.get("symbol", item.get("ticker", ""))

    if not address:
        return None

    return {
        "address": address,
        "symbol": symbol,
        "name": item.get("name", ""),
        "decimals": int(item.get("decimals", 18)),
    }
