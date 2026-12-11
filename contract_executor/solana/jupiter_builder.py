"""
NEUROARB Jupiter V6 Swap Builder

Integrates with Jupiter V6 Aggregator API to find optimal swap routes
and build Solana instructions for each swap hop.

Jupiter aggregates all major Solana DEXes (Raydium, Orca, Meteora, etc.)
and finds the best route automatically.

Rate limit: max 10 requests/sec to Jupiter API.
Retry: exponential backoff on 429/500 errors.
"""

from __future__ import annotations

import asyncio
import logging
import time
from dataclasses import dataclass, field
from typing import Any, Optional

logger = logging.getLogger("neuroarb.solana.jupiter_builder")

#  Constants

DEFAULT_JUPITER_API_URL = "https://quote-api.jup.ag/v6"
MAX_REQUESTS_PER_SEC = 10
MAX_RETRIES = 3
INITIAL_BACKOFF_SEC = 0.5
MAX_BACKOFF_SEC = 5.0
REQUEST_TIMEOUT_SEC = 10.0
MAX_SLIPPAGE_BPS = 300  # 3% max slippage guard


#  Data types

@dataclass(frozen=True)
class QuoteResponse:
    """Parsed Jupiter quote response."""
    input_mint: str
    output_mint: str
    in_amount: int
    out_amount: int
    other_amount_threshold: int
    swap_mode: str
    slippage_bps: int
    price_impact_pct: float
    route_plan: list[dict[str, Any]]
    raw: dict[str, Any]  # full raw API response for swap instructions


@dataclass(frozen=True)
class RouteInfo:
    """Best route information from Jupiter."""
    input_mint: str
    output_mint: str
    in_amount: int
    out_amount: int
    price_impact_pct: float
    route_plan: list[dict[str, Any]]
    market_infos: list[dict[str, Any]]


#  Rate limiter (token bucket)

class _TokenBucketRateLimiter:
    """Simple async token bucket rate limiter."""

    def __init__(self, rate: float, burst: int = 1) -> None:
        self._rate = rate          # tokens per second
        self._burst = burst
        self._tokens = float(burst)
        self._last_refill = time.monotonic()
        self._lock = asyncio.Lock()

    async def acquire(self) -> None:
        """Wait until a token is available."""
        async with self._lock:
            while True:
                now = time.monotonic()
                elapsed = now - self._last_refill
                self._tokens = min(
                    float(self._burst),
                    self._tokens + elapsed * self._rate,
                )
                self._last_refill = now

                if self._tokens >= 1.0:
                    self._tokens -= 1.0
                    return

                # Need to wait for refill
                wait_time = (1.0 - self._tokens) / self._rate
                # Release lock while sleeping
                self._lock.release()
                try:
                    await asyncio.sleep(wait_time)
                finally:
                    await self._lock.acquire()


#  JupiterBuilder

class JupiterBuilder:
    """
    Builds swap instructions using Jupiter V6 Aggregator API.

    Usage:
        jupiter = JupiterBuilder()
        quote = await jupiter.get_quote(input_mint, output_mint, amount, slippage_bps=50)
        instructions = await jupiter.get_swap_instructions(quote, user_pubkey)

    All amounts are in the token's smallest unit (lamports for SOL, etc.).
    """

    def __init__(
        self,
        jupiter_api_url: str = DEFAULT_JUPITER_API_URL,
        max_requests_per_sec: int = MAX_REQUESTS_PER_SEC,
    ) -> None:
        """
        Initialize JupiterBuilder.

        Args:
            jupiter_api_url: Base URL of Jupiter V6 API.
            max_requests_per_sec: Rate limit for API requests.
        """
        self._api_url = jupiter_api_url.rstrip("/")
        self._session: Any = None  # aiohttp.ClientSession (lazy)
        self._rate_limiter = _TokenBucketRateLimiter(
            rate=float(max_requests_per_sec),
            burst=max_requests_per_sec,
        )

        logger.info(
            "JupiterBuilder initialized",
            extra={
                "api_url": self._api_url,
                "rate_limit": max_requests_per_sec,
            },
        )

    #  Lazy session

    def _ensure_session(self) -> Any:
        """Create aiohttp session lazily."""
        if self._session is None or self._session.closed:
            import aiohttp

            timeout = aiohttp.ClientTimeout(total=REQUEST_TIMEOUT_SEC)
            self._session = aiohttp.ClientSession(
                timeout=timeout,
                headers={
                    "Accept": "application/json",
                    "Content-Type": "application/json",
                },
            )
        return self._session

    #  HTTP helpers with retry and rate limiting

    async def _get_with_retry(
        self,
        url: str,
        params: Optional[dict[str, Any]] = None,
    ) -> dict[str, Any]:
        """
        GET request with rate limiting and exponential backoff retry.

        Args:
            url: Full URL.
            params: Query parameters.

        Returns:
            Parsed JSON response dict.

        Raises:
            RuntimeError: After all retries exhausted.
        """
        session = self._ensure_session()
        last_error: Optional[Exception] = None
        backoff = INITIAL_BACKOFF_SEC

        for attempt in range(1, MAX_RETRIES + 1):
            await self._rate_limiter.acquire()

            try:
                async with session.get(url, params=params) as resp:
                    if resp.status == 200:
                        return await resp.json()

                    body = await resp.text()

                    if resp.status == 429:
                        # Rate limited -- backoff and retry
                        logger.warning(
                            "Jupiter rate limited (429)",
                            extra={
                                "attempt": attempt,
                                "backoff_sec": backoff,
                                "url": url,
                            },
                        )
                        await asyncio.sleep(backoff)
                        backoff = min(backoff * 2, MAX_BACKOFF_SEC)
                        continue

                    if resp.status >= 500:
                        # Server error -- retry with backoff
                        logger.warning(
                            "Jupiter server error",
                            extra={
                                "status": resp.status,
                                "attempt": attempt,
                                "backoff_sec": backoff,
                                "body": body[:200],
                            },
                        )
                        await asyncio.sleep(backoff)
                        backoff = min(backoff * 2, MAX_BACKOFF_SEC)
                        continue

                    # Client error (4xx except 429) -- do not retry
                    raise RuntimeError(
                        f"Jupiter API error {resp.status}: {body[:300]}"
                    )

            except asyncio.TimeoutError:
                last_error = RuntimeError(f"Jupiter request timeout after {REQUEST_TIMEOUT_SEC}s")
                logger.warning(
                    "Jupiter request timeout",
                    extra={"attempt": attempt, "url": url},
                )
                await asyncio.sleep(backoff)
                backoff = min(backoff * 2, MAX_BACKOFF_SEC)

            except RuntimeError:
                raise

            except Exception as exc:
                last_error = exc
                logger.warning(
                    "Jupiter request error",
                    extra={
                        "attempt": attempt,
                        "error": str(exc),
                        "url": url,
                    },
                )
                await asyncio.sleep(backoff)
                backoff = min(backoff * 2, MAX_BACKOFF_SEC)

        raise RuntimeError(
            f"Jupiter API failed after {MAX_RETRIES} attempts: {last_error}"
        )

    async def _post_with_retry(
        self,
        url: str,
        json_body: dict[str, Any],
    ) -> dict[str, Any]:
        """
        POST request with rate limiting and exponential backoff retry.

        Args:
            url: Full URL.
            json_body: JSON request body.

        Returns:
            Parsed JSON response dict.

        Raises:
            RuntimeError: After all retries exhausted.
        """
        session = self._ensure_session()
        last_error: Optional[Exception] = None
        backoff = INITIAL_BACKOFF_SEC

        for attempt in range(1, MAX_RETRIES + 1):
            await self._rate_limiter.acquire()

            try:
                async with session.post(url, json=json_body) as resp:
                    if resp.status == 200:
                        return await resp.json()

                    body = await resp.text()

                    if resp.status == 429:
                        logger.warning(
                            "Jupiter rate limited (429) on POST",
                            extra={
                                "attempt": attempt,
                                "backoff_sec": backoff,
                            },
                        )
                        await asyncio.sleep(backoff)
                        backoff = min(backoff * 2, MAX_BACKOFF_SEC)
                        continue

                    if resp.status >= 500:
                        logger.warning(
                            "Jupiter server error on POST",
                            extra={
                                "status": resp.status,
                                "attempt": attempt,
                                "body": body[:200],
                            },
                        )
                        await asyncio.sleep(backoff)
                        backoff = min(backoff * 2, MAX_BACKOFF_SEC)
                        continue

                    raise RuntimeError(
                        f"Jupiter API POST error {resp.status}: {body[:300]}"
                    )

            except asyncio.TimeoutError:
                last_error = RuntimeError(f"Jupiter POST timeout after {REQUEST_TIMEOUT_SEC}s")
                logger.warning(
                    "Jupiter POST timeout",
                    extra={"attempt": attempt},
                )
                await asyncio.sleep(backoff)
                backoff = min(backoff * 2, MAX_BACKOFF_SEC)

            except RuntimeError:
                raise

            except Exception as exc:
                last_error = exc
                logger.warning(
                    "Jupiter POST error",
                    extra={"attempt": attempt, "error": str(exc)},
                )
                await asyncio.sleep(backoff)
                backoff = min(backoff * 2, MAX_BACKOFF_SEC)

        raise RuntimeError(
            f"Jupiter API POST failed after {MAX_RETRIES} attempts: {last_error}"
        )

    #  Public API

    async def get_quote(
        self,
        input_mint: str,
        output_mint: str,
        amount: int,
        slippage_bps: int = 50,
    ) -> Optional[QuoteResponse]:
        """
        Get a swap quote from Jupiter V6.

        Args:
            input_mint: Input token mint address.
            output_mint: Output token mint address.
            amount: Input amount in smallest unit.
            slippage_bps: Slippage tolerance in basis points (50 = 0.5%).

        Returns:
            QuoteResponse with route info, or None if no route found.
        """
        if amount <= 0:
            logger.error(
                "Invalid quote amount",
                extra={"amount": amount, "input_mint": input_mint[:12]},
            )
            return None

        clamped_slippage = max(10, min(slippage_bps, MAX_SLIPPAGE_BPS))
        if clamped_slippage != slippage_bps:
            logger.warning(
                "Slippage clamped",
                extra={
                    "requested": slippage_bps,
                    "clamped": clamped_slippage,
                },
            )

        params = {
            "inputMint": input_mint,
            "outputMint": output_mint,
            "amount": str(amount),
            "slippageBps": str(clamped_slippage),
            "onlyDirectRoutes": "false",
            "asLegacyTransaction": "false",
        }

        try:
            data = await self._get_with_retry(
                f"{self._api_url}/quote",
                params=params,
            )
        except RuntimeError as exc:
            logger.error(
                "Jupiter quote failed",
                extra={
                    "input_mint": input_mint[:12],
                    "output_mint": output_mint[:12],
                    "amount": amount,
                    "error": str(exc),
                },
            )
            return None

        if not data or "outAmount" not in data:
            logger.warning(
                "Jupiter returned empty quote",
                extra={
                    "input_mint": input_mint[:12],
                    "output_mint": output_mint[:12],
                    "amount": amount,
                },
            )
            return None

        price_impact_raw = data.get("priceImpactPct", "0")
        try:
            price_impact = float(price_impact_raw)
        except (ValueError, TypeError):
            price_impact = 0.0

        quote = QuoteResponse(
            input_mint=data.get("inputMint", input_mint),
            output_mint=data.get("outputMint", output_mint),
            in_amount=int(data.get("inAmount", amount)),
            out_amount=int(data.get("outAmount", 0)),
            other_amount_threshold=int(data.get("otherAmountThreshold", 0)),
            swap_mode=data.get("swapMode", "ExactIn"),
            slippage_bps=clamped_slippage,
            price_impact_pct=price_impact,
            route_plan=data.get("routePlan", []),
            raw=data,
        )

        logger.info(
            "Jupiter quote received",
            extra={
                "input_mint": input_mint[:12],
                "output_mint": output_mint[:12],
                "in_amount": quote.in_amount,
                "out_amount": quote.out_amount,
                "price_impact_pct": quote.price_impact_pct,
                "route_steps": len(quote.route_plan),
            },
        )

        return quote

    async def get_swap_instructions(
        self,
        quote: QuoteResponse,
        user_pubkey: str,
    ) -> list[Any]:
        """
        Get Solana instructions for a Jupiter swap from a quote.

        Uses the Jupiter /swap-instructions endpoint to get pre-built
        instructions that can be included in our atomic transaction.

        Args:
            quote: A QuoteResponse from get_quote().
            user_pubkey: The user's wallet pubkey (signer).

        Returns:
            List of solders.instruction.Instruction objects.

        Raises:
            RuntimeError: If the API call fails or returns invalid data.
        """
        body = {
            "quoteResponse": quote.raw,
            "userPublicKey": user_pubkey,
            "wrapAndUnwrapSol": True,
            "useSharedAccounts": True,
            "asLegacyTransaction": False,
            "useTokenLedger": False,
            "dynamicComputeUnitLimit": True,
            "skipUserAccountsRpcCalls": False,
        }

        data = await self._post_with_retry(
            f"{self._api_url}/swap-instructions",
            json_body=body,
        )

        if "error" in data:
            raise RuntimeError(
                f"Jupiter swap-instructions error: {data['error']}"
            )

        instructions: list[Any] = []

        # Parse setup instructions (token account creation, etc.)
        setup_ixs = data.get("setupInstructions", [])
        for ix_data in setup_ixs:
            ix = self._parse_instruction(ix_data)
            if ix is not None:
                instructions.append(ix)

        # Parse the main swap instruction
        swap_ix_data = data.get("swapInstruction")
        if swap_ix_data is None:
            raise RuntimeError("Jupiter returned no swapInstruction")
        swap_ix = self._parse_instruction(swap_ix_data)
        if swap_ix is None:
            raise RuntimeError("Failed to parse Jupiter swapInstruction")
        instructions.append(swap_ix)

        # Parse cleanup instructions (close wrapped SOL accounts, etc.)
        cleanup_ixs = data.get("cleanupInstruction")
        if cleanup_ixs is not None:
            # Can be a single instruction or absent
            if isinstance(cleanup_ixs, dict):
                ix = self._parse_instruction(cleanup_ixs)
                if ix is not None:
                    instructions.append(ix)

        logger.info(
            "Jupiter swap instructions built",
            extra={
                "input_mint": quote.input_mint[:12],
                "output_mint": quote.output_mint[:12],
                "num_instructions": len(instructions),
                "setup_count": len(setup_ixs),
            },
        )

        return instructions

    async def get_best_route(
        self,
        input_mint: str,
        output_mint: str,
        amount: int,
    ) -> Optional[RouteInfo]:
        """
        Get the best swap route info (without building instructions).

        Useful for price discovery and route analysis.

        Args:
            input_mint: Input token mint.
            output_mint: Output token mint.
            amount: Input amount in smallest units.

        Returns:
            RouteInfo with route details, or None if no route.
        """
        quote = await self.get_quote(
            input_mint=input_mint,
            output_mint=output_mint,
            amount=amount,
            slippage_bps=50,
        )

        if quote is None:
            return None

        return RouteInfo(
            input_mint=quote.input_mint,
            output_mint=quote.output_mint,
            in_amount=quote.in_amount,
            out_amount=quote.out_amount,
            price_impact_pct=quote.price_impact_pct,
            route_plan=quote.route_plan,
            market_infos=[
                step.get("swapInfo", {})
                for step in quote.route_plan
            ],
        )

    #  Internal: instruction parsing

    @staticmethod
    def _parse_instruction(ix_data: dict[str, Any]) -> Any:
        """
        Parse a Jupiter instruction JSON into a solders Instruction.

        Jupiter returns instructions in the format:
        {
            "programId": "...",
            "accounts": [{"pubkey": "...", "isSigner": bool, "isWritable": bool}],
            "data": "base64-encoded"
        }

        Args:
            ix_data: Raw instruction dict from Jupiter API.

        Returns:
            solders.instruction.Instruction or None on parse error.
        """
        try:
            from solders.pubkey import Pubkey  # type: ignore[import-untyped]
            from solders.instruction import Instruction, AccountMeta  # type: ignore[import-untyped]
            import base64

            program_id = Pubkey.from_string(ix_data["programId"])

            accounts = []
            for acc in ix_data.get("accounts", []):
                accounts.append(
                    AccountMeta(
                        pubkey=Pubkey.from_string(acc["pubkey"]),
                        is_signer=acc.get("isSigner", False),
                        is_writable=acc.get("isWritable", False),
                    )
                )

            data_b64 = ix_data.get("data", "")
            data_bytes = base64.b64decode(data_b64) if data_b64 else b""

            return Instruction(
                program_id=program_id,
                accounts=accounts,
                data=data_bytes,
            )

        except Exception as exc:
            logger.error(
                "Failed to parse Jupiter instruction",
                extra={
                    "program_id": ix_data.get("programId", "unknown"),
                    "error": str(exc),
                },
            )
            return None

    #  Cleanup

    async def close(self) -> None:
        """Close the aiohttp session."""
        if self._session is not None and not self._session.closed:
            await self._session.close()
            self._session = None
            logger.info("JupiterBuilder session closed")
