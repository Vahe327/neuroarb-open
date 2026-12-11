import { createPublicClient, http, formatUnits, type PublicClient, type Chain as ViemChain } from 'viem';
import { bsc, avalanche } from 'viem/chains';
import Decimal from 'decimal.js';
import type { Chain, ChainBalance, TokenBalance } from '@/types';

// Sonic chain definition (not in viem yet)
const sonic: ViemChain = {
  id: 146,
  name: 'Sonic',
  nativeCurrency: { name: 'Sonic', symbol: 'S', decimals: 18 },
  rpcUrls: {
    default: { http: ['https://rpc.soniclabs.com'] },
  },
  blockExplorers: {
    default: { name: 'SonicScan', url: 'https://sonicscan.org' },
  },
};

// Public RPCs for client-side balance queries
const RPC_URLS: Partial<Record<Chain, string>> = {
  bsc: 'https://bsc-dataseed1.binance.org',
  avalanche: 'https://api.avax.network/ext/bc/C/rpc',
  sonic: 'https://rpc.soniclabs.com',
};

const VIEM_CHAINS: Partial<Record<Chain, ViemChain>> = {
  bsc,
  avalanche,
  sonic,
};

// ERC20 tokens to track per chain
interface TokenDef {
  address: `0x${string}`;
  symbol: string;
  decimals: number;
}

const TRACKED_TOKENS: Partial<Record<Chain, TokenDef[]>> = {
  bsc: [
    { address: '0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c', symbol: 'WBNB', decimals: 18 },
    { address: '0x55d398326f99059fF775485246999027B3197955', symbol: 'USDT', decimals: 18 },
    { address: '0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d', symbol: 'USDC', decimals: 18 },
  ],
  avalanche: [
    { address: '0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7', symbol: 'WAVAX', decimals: 18 },
    { address: '0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7', symbol: 'USDT', decimals: 6 },
    { address: '0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E', symbol: 'USDC', decimals: 6 },
  ],
  sonic: [
    { address: '0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38', symbol: 'wS', decimals: 18 },
    { address: '0x29219dd400f2Bf60E5a23d13Be72B486D4038894', symbol: 'USDC.e', decimals: 6 },
  ],
};

// CoinGecko IDs for native tokens
const NATIVE_COINGECKO_IDS: Partial<Record<Chain, string>> = {
  bsc: 'binancecoin',
  avalanche: 'avalanche-2',
  sonic: 'sonic-3',
};

// ERC20 balanceOf ABI
const erc20Abi = [
  {
    inputs: [{ name: 'account', type: 'address' }],
    name: 'balanceOf',
    outputs: [{ name: '', type: 'uint256' }],
    stateMutability: 'view',
    type: 'function',
  },
] as const;

// Persistent price cache — survives page reloads and CoinGecko rate limits
const PRICE_STORAGE_KEY = 'neuroarb-prices';
const PRICE_CACHE_TTL = 120_000; // 2 min — avoid CoinGecko rate limit (free = ~30 req/min)

function loadCachedPrices(): { prices: Record<string, number>; ts: number } {
  try {
    const raw = localStorage.getItem(PRICE_STORAGE_KEY);
    if (raw) {
      const parsed = JSON.parse(raw);
      if (parsed.prices && typeof parsed.ts === 'number') return parsed;
    }
  } catch { /* ignore */ }
  return { prices: {}, ts: 0 };
}

let priceCache = loadCachedPrices();

// Always add stablecoins
function withStablecoins(prices: Record<string, number>): Record<string, number> {
  return { ...prices, USDT: 1, USDC: 1, 'USDC.e': 1 };
}

async function fetchPrices(): Promise<Record<string, number>> {
  // Use cache if fresh enough
  if (Date.now() - priceCache.ts < PRICE_CACHE_TTL && Object.keys(priceCache.prices).length > 0) {
    return withStablecoins(priceCache.prices);
  }

  try {
    const ids = Object.values(NATIVE_COINGECKO_IDS).join(',');
    const resp = await fetch(
      `https://api.coingecko.com/api/v3/simple/price?ids=${ids}&vs_currencies=usd`,
      { signal: AbortSignal.timeout(5000) }
    );
    if (!resp.ok) return withStablecoins(priceCache.prices);

    const data = await resp.json();
    const prices: Record<string, number> = {};
    for (const [chain, cgId] of Object.entries(NATIVE_COINGECKO_IDS)) {
      if (data[cgId]?.usd) {
        prices[chain] = data[cgId].usd;
      }
    }

    // Only update cache if we got at least one price (CoinGecko sometimes returns {})
    if (Object.keys(prices).length > 0) {
      priceCache = { prices, ts: Date.now() };
      try {
        localStorage.setItem(PRICE_STORAGE_KEY, JSON.stringify(priceCache));
      } catch { /* quota exceeded — ignore */ }
    }

    return withStablecoins(priceCache.prices);
  } catch {
    // Network error / timeout — use cached (could be from previous session)
    return withStablecoins(priceCache.prices);
  }
}

// Create viem client per chain (cached)
const clients: Partial<Record<Chain, PublicClient>> = {};

function getClient(chain: Chain): PublicClient | null {
  if (clients[chain]) return clients[chain]!;

  const viemChain = VIEM_CHAINS[chain];
  const rpcUrl = RPC_URLS[chain];
  if (!viemChain || !rpcUrl) return null;

  const client = createPublicClient({
    chain: viemChain,
    transport: http(rpcUrl, { timeout: 10_000 }),
  });
  clients[chain] = client;
  return client;
}

export async function fetchChainBalanceRPC(
  chain: Chain,
  walletAddress: string
): Promise<ChainBalance | null> {
  const client = getClient(chain);
  if (!client || !walletAddress) return null;

  const addr = walletAddress as `0x${string}`;
  const prices = await fetchPrices();
  const nativePrice = prices[chain] || 0;
  const trackedTokens = TRACKED_TOKENS[chain] || [];

  // Batch: native balance + all ERC20 balances
  const [nativeBalance, ...tokenBalances] = await Promise.all([
    client.getBalance({ address: addr }).catch(() => 0n),
    ...trackedTokens.map((t) =>
      client
        .readContract({
          address: t.address,
          abi: erc20Abi,
          functionName: 'balanceOf',
          args: [addr],
        })
        .catch(() => 0n)
    ),
  ]);

  const tokens: TokenBalance[] = [];
  let totalUsd = new Decimal(0);

  // Native token
  const nativeHuman = formatUnits(nativeBalance as bigint, 18);
  const nativeUsd = new Decimal(nativeHuman).mul(nativePrice);
  totalUsd = totalUsd.add(nativeUsd);

  const nativeSymbol =
    chain === 'bsc' ? 'BNB' : chain === 'avalanche' ? 'AVAX' : chain === 'sonic' ? 'S' : '';

  tokens.push({
    token: '0x0000000000000000000000000000000000000000',
    symbol: nativeSymbol,
    balance: nativeHuman,
    balanceUsd: nativeUsd.toFixed(2),
    decimals: 18,
    price: String(nativePrice),
    change24h: '0',
  });

  // ERC20 tokens
  for (let i = 0; i < trackedTokens.length; i++) {
    const def = trackedTokens[i];
    const rawBal = (tokenBalances[i] as bigint) || 0n;
    const human = formatUnits(rawBal, def.decimals);

    // Skip zero balances
    if (rawBal === 0n) continue;

    let tokenPrice = 0;
    if (def.symbol === 'USDT' || def.symbol === 'USDC' || def.symbol === 'USDC.e') {
      tokenPrice = 1;
    } else if (def.symbol === 'WBNB') {
      tokenPrice = prices['bsc'] || 0;
    } else if (def.symbol === 'WAVAX') {
      tokenPrice = prices['avalanche'] || 0;
    } else if (def.symbol === 'wS') {
      tokenPrice = prices['sonic'] || 0;
    }

    const usd = new Decimal(human).mul(tokenPrice);
    totalUsd = totalUsd.add(usd);

    tokens.push({
      token: def.address,
      symbol: def.symbol,
      balance: human,
      balanceUsd: usd.toFixed(2),
      decimals: def.decimals,
      price: String(tokenPrice),
      change24h: '0',
    });
  }

  return {
    chain,
    walletAddress,
    tokens,
    totalUsd: totalUsd.toFixed(2),
    gasBalance: nativeHuman,
    gasBalanceUsd: nativeUsd.toFixed(2),
  };
}

// Fetch balances for all chains that have wallets
export async function fetchAllBalancesRPC(
  wallets: Record<string, string> // chain -> address
): Promise<ChainBalance[]> {
  const results = await Promise.all(
    Object.entries(wallets)
      .filter(([chain]) => RPC_URLS[chain as Chain])
      .map(([chain, addr]) => fetchChainBalanceRPC(chain as Chain, addr))
  );
  return results.filter((r): r is ChainBalance => r !== null);
}

// Fetch balance for a single contract address (for Contracts page)
export interface ContractBalance {
  chain: Chain;
  address: string;
  nativeBalance: string;
  nativeBalanceUsd: string;
  nativeSymbol: string;
  tokens: TokenBalance[];
  totalUsd: string;
}

export async function fetchContractBalanceRPC(
  chain: Chain,
  address: string
): Promise<ContractBalance | null> {
  const result = await fetchChainBalanceRPC(chain, address);
  if (!result) return null;

  const nativeToken = result.tokens.find(
    (t) => t.token === '0x0000000000000000000000000000000000000000'
  );

  return {
    chain,
    address,
    nativeBalance: nativeToken?.balance || '0',
    nativeBalanceUsd: nativeToken?.balanceUsd || '0',
    nativeSymbol: nativeToken?.symbol || '',
    tokens: result.tokens,
    totalUsd: result.totalUsd,
  };
}
