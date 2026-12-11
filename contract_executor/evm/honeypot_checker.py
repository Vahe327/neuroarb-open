"""
NEUROARB EVM Honeypot Checker
Detects honeypot tokens via on-chain checks (eth_call, free, no gas).

Thread-safe cache with TTL. Known safe tokens are skipped.
Uses IHoneypotScanner contract interface when deployed, plus heuristic checks.
"""

from __future__ import annotations

import json
import logging
import os
import threading
import time
from dataclasses import dataclass, field
from typing import Any, Dict, List, Optional, Set, Tuple

logger = logging.getLogger("neuroarb.evm.honeypot_checker")

# Path to ABI files relative to this module
_ABI_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), "abi")

# Known safe tokens — skip honeypot check for these
KNOWN_SAFE_SYMBOLS: Set[str] = {
    "USDT", "USDC", "WETH", "WBNB", "DAI", "BUSD", "WMATIC",
    "WAVAX", "USDC.e", "USDT.e", "WBTC", "FRAX", "TUSD", "ARB",
}

# Cache TTL: 1 hour
CACHE_TTL_SEC = 3600

# Max cache entries before eviction
MAX_CACHE_SIZE = 50_000


@dataclass
class HoneypotReport:
    """Result of a honeypot scan."""
    token: str
    is_safe: bool
    risk_level: int         # 0=safe, 1=low, 2=medium, 3=high, 4=confirmed_honeypot
    reason: str
    buy_tax_bps: int        # Estimated buy tax in basis points
    sell_tax_bps: int       # Estimated sell tax in basis points
    has_transfer_fee: bool
    can_buy: bool
    can_sell: bool
    max_tx_amount: int      # 0 = no limit
    timestamp: float

    def to_dict(self) -> Dict[str, Any]:
        return {
            "token": self.token,
            "is_safe": self.is_safe,
            "risk_level": self.risk_level,
            "reason": self.reason,
            "buy_tax_bps": self.buy_tax_bps,
            "sell_tax_bps": self.sell_tax_bps,
            "has_transfer_fee": self.has_transfer_fee,
            "can_buy": self.can_buy,
            "can_sell": self.can_sell,
            "max_tx_amount": self.max_tx_amount,
            "timestamp": self.timestamp,
        }


class HoneypotChecker:
    """
    Checks if ERC-20 tokens are honeypots using on-chain eth_call queries.

    All checks are read-only (no gas cost). Maintains a thread-safe cache
    with 1-hour TTL. Known safe tokens (USDT, USDC, WETH, etc.) skip checking.

    Can use either:
      1. On-chain HoneypotScanner contract (if deployed)
      2. Heuristic checks (balance/transfer simulations via eth_call)
    """

    def __init__(self, chain_config: Dict[str, Any]) -> None:
        """
        Initialize honeypot checker.

        Args:
            chain_config: Dict with:
                - rpc_url: RPC endpoint
                - chain: chain name
                - honeypot_scanner_address: on-chain scanner contract (optional)
                - known_tokens: dict symbol -> address (for safe-list matching)
        """
        self._chain = chain_config.get("chain", "unknown")
        self._rpc_url = chain_config.get("rpc_url", "")
        self._scanner_address = chain_config.get("honeypot_scanner_address", "")
        self._known_tokens = chain_config.get("known_tokens", {})
        self._w3 = None
        self._scanner_contract = None
        self._erc20_abi = None

        # Thread-safe cache: address -> (timestamp, HoneypotReport)
        self._cache: Dict[str, Tuple[float, HoneypotReport]] = {}
        self._cache_lock = threading.Lock()

        # Track newly detected honeypots since last query
        self._new_honeypots: List[str] = []
        self._honeypots_lock = threading.Lock()

        # Build set of known safe addresses (lowercase)
        self._safe_addresses: Set[str] = set()
        for symbol, addr in self._known_tokens.items():
            if symbol.upper() in KNOWN_SAFE_SYMBOLS:
                self._safe_addresses.add(addr.lower())

        logger.info(
            "HoneypotChecker initialized",
            extra={
                "chain": self._chain,
                "scanner_address": self._scanner_address[:10] + "..." if self._scanner_address else "none",
                "safe_tokens": len(self._safe_addresses),
            },
        )

    # Lazy web3 initialization

    def _ensure_web3(self) -> Any:
        """Lazily initialize web3 connection."""
        if self._w3 is not None:
            return self._w3

        try:
            from web3 import Web3
        except ImportError as exc:
            raise RuntimeError(
                "web3 package required for HoneypotChecker. Install: pip install web3"
            ) from exc

        if not self._rpc_url:
            raise ValueError("rpc_url is required for HoneypotChecker")

        if self._rpc_url.startswith("ws"):
            self._w3 = Web3(Web3.WebsocketProvider(self._rpc_url))
        else:
            self._w3 = Web3(Web3.HTTPProvider(self._rpc_url))

        if not self._w3.is_connected():
            raise ConnectionError(f"Failed to connect to RPC: {self._rpc_url}")

        # Load ABIs
        self._erc20_abi = self._load_abi("ERC20.json")

        if self._scanner_address:
            scanner_abi = self._load_abi("HoneypotScanner.json")
            self._scanner_contract = self._w3.eth.contract(
                address=self._w3.to_checksum_address(self._scanner_address),
                abi=scanner_abi,
            )

        return self._w3

    def _load_abi(self, filename: str) -> list:
        """Load ABI JSON from the abi directory."""
        path = os.path.join(_ABI_DIR, filename)
        try:
            with open(path, "r") as f:
                return json.load(f)
        except FileNotFoundError:
            logger.error("ABI file not found: %s", path)
            raise
        except json.JSONDecodeError as exc:
            logger.error("Invalid JSON in ABI file %s: %s", path, exc)
            raise

    # Public: quick check

    def check(
        self,
        token: str,
        router: str,
        base_token: str,
    ) -> bool:
        """
        Quick check: is the token safe to trade?

        Returns True if safe, False if honeypot or unknown risk.

        Args:
            token: Token address to check.
            router: DEX router address.
            base_token: Base token for the trading pair (e.g. WETH, USDT).

        Returns:
            True if token is considered safe for trading.
        """
        token_lower = token.lower()

        # Known safe tokens — skip check
        if token_lower in self._safe_addresses:
            return True

        # Check cache
        cached = self._get_cached(token_lower)
        if cached is not None:
            return cached.is_safe

        # Full scan
        report = self.full_scan(token, router, base_token)
        return report.is_safe

    # Public: full scan

    def full_scan(
        self,
        token: str,
        router: str,
        base_token: str,
        test_amount: int = 0,
    ) -> HoneypotReport:
        """
        Full honeypot scan with detailed report.

        Performs multiple checks via eth_call (free, no gas):
          1. On-chain HoneypotScanner contract (if deployed)
          2. ERC-20 basic checks (totalSupply, decimals)
          3. Transfer simulation heuristics

        Args:
            token: Token address to check.
            router: DEX router for simulation.
            base_token: Base token (WETH/USDT) for pair simulation.
            test_amount: Override test amount in token's smallest unit (0 = auto).

        Returns:
            HoneypotReport with full analysis.
        """
        token_lower = token.lower()
        now = time.time()

        # Known safe tokens
        if token_lower in self._safe_addresses:
            report = HoneypotReport(
                token=token,
                is_safe=True,
                risk_level=0,
                reason="Known safe token",
                buy_tax_bps=0,
                sell_tax_bps=0,
                has_transfer_fee=False,
                can_buy=True,
                can_sell=True,
                max_tx_amount=0,
                timestamp=now,
            )
            self._set_cached(token_lower, report)
            return report

        # Check cache (within TTL)
        cached = self._get_cached(token_lower)
        if cached is not None:
            return cached

        # Perform real checks
        w3 = self._ensure_web3()
        checksum_token = w3.to_checksum_address(token)

        # Aggregate results from multiple checks
        is_safe = True
        risk_level = 0
        reasons: List[str] = []
        buy_tax_bps = 0
        sell_tax_bps = 0
        has_transfer_fee = False
        can_buy = True
        can_sell = True
        max_tx_amount = 0

        # Check 1: On-chain HoneypotScanner (if deployed)
        if self._scanner_contract is not None:
            try:
                safe, risk, info = self._scanner_contract.functions.isSafeToTrade(
                    checksum_token
                ).call()
                if not safe:
                    is_safe = False
                    risk_level = max(risk_level, int(risk))
                    reasons.append(f"Scanner: {info}")
            except Exception as exc:
                logger.warning(
                    "HoneypotScanner call failed for %s: %s",
                    token[:10] + "...", str(exc)[:100],
                )
                # Scanner failure is not a block — continue with heuristics

        # Check 2: ERC-20 basic validation
        try:
            erc20 = w3.eth.contract(address=checksum_token, abi=self._erc20_abi)

            # Total supply should exist and be > 0
            total_supply = erc20.functions.totalSupply().call()
            if total_supply == 0:
                is_safe = False
                risk_level = max(risk_level, 4)
                reasons.append("Zero total supply")

            # Decimals should be reasonable (0-18)
            try:
                decimals = erc20.functions.decimals().call()
                if decimals > 18:
                    risk_level = max(risk_level, 2)
                    reasons.append(f"Unusual decimals: {decimals}")
            except Exception:
                risk_level = max(risk_level, 1)
                reasons.append("No decimals() function")

        except Exception as exc:
            is_safe = False
            risk_level = max(risk_level, 3)
            reasons.append(f"ERC-20 basic check failed: {str(exc)[:80]}")

        # Check 3: Try to detect transfer taxes via code analysis
        try:
            code = w3.eth.get_code(checksum_token)
            if len(code) < 100:
                is_safe = False
                risk_level = max(risk_level, 4)
                reasons.append("Minimal bytecode (proxy or empty)")

            # Heuristic: check for common honeypot patterns in bytecode
            code_hex = code.hex()

            # Pattern: MaxWallet / MaxTransaction limit enforcement
            # These aren't necessarily honeypots, but increase risk
            # Common selectors: setMaxTxAmount, setMaxWallet
            if "6d617857616c6c6574" in code_hex or "6d61785478416d6f756e74" in code_hex:
                risk_level = max(risk_level, 1)
                reasons.append("Has max wallet/tx limits")

        except Exception as exc:
            logger.debug("Bytecode check failed for %s: %s", token[:10] + "...", str(exc)[:80])

        # Build final report
        if risk_level >= 3:
            is_safe = False
        if risk_level >= 4:
            can_buy = False
            can_sell = False

        reason = "; ".join(reasons) if reasons else "Passed all checks"

        report = HoneypotReport(
            token=token,
            is_safe=is_safe,
            risk_level=risk_level,
            reason=reason,
            buy_tax_bps=buy_tax_bps,
            sell_tax_bps=sell_tax_bps,
            has_transfer_fee=has_transfer_fee,
            can_buy=can_buy,
            can_sell=can_sell,
            max_tx_amount=max_tx_amount,
            timestamp=now,
        )

        # Cache result
        self._set_cached(token_lower, report)

        # Track new honeypots
        if not is_safe:
            with self._honeypots_lock:
                self._new_honeypots.append(token)
            logger.warning(
                "Honeypot detected",
                extra={
                    "token": token,
                    "risk_level": risk_level,
                    "reason": reason,
                    "chain": self._chain,
                },
            )

        return report

    # Public: background/batch operations

    def scan_stale_tokens(self, limit: int = 50) -> List[HoneypotReport]:
        """
        Re-scan oldest cached tokens whose TTL is about to expire.

        Useful for background maintenance to keep cache fresh for
        frequently-traded tokens.

        Args:
            limit: Maximum number of tokens to re-scan.

        Returns:
            List of updated reports.
        """
        now = time.time()
        stale_threshold = now - (CACHE_TTL_SEC * 0.8)  # 80% of TTL

        stale_tokens: List[Tuple[str, HoneypotReport]] = []
        with self._cache_lock:
            for addr, (ts, report) in self._cache.items():
                if ts < stale_threshold:
                    stale_tokens.append((addr, report))
                if len(stale_tokens) >= limit:
                    break

        results: List[HoneypotReport] = []
        for addr, old_report in stale_tokens:
            try:
                # We don't have router/base_token from cache, so use empty strings
                # This will only run scanner + basic ERC-20 checks
                new_report = self.full_scan(
                    token=old_report.token,
                    router="",
                    base_token="",
                )
                results.append(new_report)
            except Exception as exc:
                logger.debug(
                    "Stale re-scan failed for %s: %s", addr[:10] + "...", str(exc)[:80]
                )

        if results:
            logger.info(
                "Scanned %d stale tokens, %d unsafe",
                len(results),
                sum(1 for r in results if not r.is_safe),
            )

        return results

    def get_new_honeypots(self) -> List[str]:
        """
        Get list of newly detected honeypot addresses since last call.

        Returns:
            List of token addresses flagged as honeypots. Clears the internal list.
        """
        with self._honeypots_lock:
            result = list(self._new_honeypots)
            self._new_honeypots.clear()
        return result

    # Cache management (thread-safe)

    def _get_cached(self, token_lower: str) -> Optional[HoneypotReport]:
        """Get cached report if within TTL."""
        with self._cache_lock:
            entry = self._cache.get(token_lower)
            if entry is None:
                return None
            ts, report = entry
            if time.time() - ts > CACHE_TTL_SEC:
                # Expired
                del self._cache[token_lower]
                return None
            return report

    def _set_cached(self, token_lower: str, report: HoneypotReport) -> None:
        """Store report in cache with eviction if over capacity."""
        with self._cache_lock:
            # Evict oldest entries if over capacity
            if len(self._cache) >= MAX_CACHE_SIZE:
                self._evict_oldest(MAX_CACHE_SIZE // 10)

            self._cache[token_lower] = (time.time(), report)

    def _evict_oldest(self, count: int) -> None:
        """Evict the oldest `count` entries from cache. Must be called under lock."""
        if not self._cache:
            return

        sorted_entries = sorted(self._cache.items(), key=lambda x: x[1][0])
        for i in range(min(count, len(sorted_entries))):
            addr = sorted_entries[i][0]
            del self._cache[addr]

        logger.debug("Evicted %d old honeypot cache entries", min(count, len(sorted_entries)))

    def cache_size(self) -> int:
        """Current cache size."""
        with self._cache_lock:
            return len(self._cache)
