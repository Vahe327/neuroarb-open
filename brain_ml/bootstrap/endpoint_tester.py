"""Test RPC endpoints for availability and latency."""
import asyncio
import logging
import time
from dataclasses import dataclass
from typing import Dict, List, Optional

logger = logging.getLogger("brain_ml.bootstrap")


@dataclass
class EndpointTestResult:
    chain: str
    url: str
    status: str  # active, dead, unreachable
    latency_ms: float = 0.0
    block_number: int = 0
    error: str = ""


class EndpointTester:
    """Tests RPC endpoints for all chains."""

    async def test_all(self, world) -> List[EndpointTestResult]:
        """Test all endpoints in the world model."""
        results = []
        tasks = []

        for chain_name, chain_info in world.chains.items():
            chain_type = chain_info.get("type", "evm")
            rpcs = chain_info.get("rpcs", [])
            for rpc_url in rpcs:
                if chain_type == "evm":
                    tasks.append(self._test_evm(chain_name, rpc_url))
                elif chain_type == "ton":
                    tasks.append(self._test_generic(chain_name, rpc_url))
                elif chain_type == "solana":
                    tasks.append(self._test_generic(chain_name, rpc_url))

        if tasks:
            # Limit concurrency
            sem = asyncio.Semaphore(10)

            async def bounded(coro):
                async with sem:
                    return await coro

            done = await asyncio.gather(*[bounded(t) for t in tasks], return_exceptions=True)
            for r in done:
                if isinstance(r, EndpointTestResult):
                    results.append(r)
                elif isinstance(r, Exception):
                    logger.debug("Endpoint test error: %s", r)

        return results

    async def _test_evm(self, chain: str, url: str) -> EndpointTestResult:
        """Test EVM RPC endpoint."""
        try:
            from web3 import AsyncWeb3, AsyncHTTPProvider
        except ImportError:
            return EndpointTestResult(
                chain=chain, url=url, status="skipped",
                error="web3 not installed"
            )

        try:
            start = time.monotonic()
            w3 = AsyncWeb3(AsyncHTTPProvider(url))
            block = await asyncio.wait_for(w3.eth.get_block_number(), timeout=10.0)
            latency = (time.monotonic() - start) * 1000

            return EndpointTestResult(
                chain=chain, url=url, status="active",
                latency_ms=latency, block_number=block,
            )
        except asyncio.TimeoutError:
            return EndpointTestResult(chain=chain, url=url, status="unreachable", error="timeout")
        except Exception as e:
            return EndpointTestResult(chain=chain, url=url, status="dead", error=str(e))

    async def _test_generic(self, chain: str, url: str) -> EndpointTestResult:
        """Test generic HTTP endpoint with a simple request."""
        try:
            import aiohttp
        except ImportError:
            return EndpointTestResult(
                chain=chain, url=url, status="skipped",
                error="aiohttp not installed"
            )

        try:
            start = time.monotonic()
            async with aiohttp.ClientSession() as session:
                async with session.get(url, timeout=aiohttp.ClientTimeout(total=10)) as resp:
                    latency = (time.monotonic() - start) * 1000
                    if resp.status < 500:
                        return EndpointTestResult(
                            chain=chain, url=url, status="active",
                            latency_ms=latency,
                        )
                    return EndpointTestResult(
                        chain=chain, url=url, status="dead",
                        error=f"HTTP {resp.status}",
                    )
        except asyncio.TimeoutError:
            return EndpointTestResult(chain=chain, url=url, status="unreachable", error="timeout")
        except Exception as e:
            return EndpointTestResult(chain=chain, url=url, status="dead", error=str(e))
