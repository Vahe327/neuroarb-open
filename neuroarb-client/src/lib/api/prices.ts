import { apiClient } from './client';
import type { Chain, PricesByChain } from '@/types';

export interface PricesFilters {
  chain?: Chain;
  dex?: string;
}

// Backend PriceState format: chain → pair → dex → {value, timestamp, source, dex}
interface BackendPriceState {
  value: string;
  timestamp: string;
  source: string;
  dex: string;
}
type BackendPricesResponse = Record<string, Record<string, Record<string, BackendPriceState>>>;

// Transform backend format → frontend PricesByChain format
// Backend:  chain → pair_key → dex → {value, timestamp}
// Frontend: chain → dex → pair_display → PriceInfo
function transformPrices(raw: BackendPricesResponse): PricesByChain {
  const result: PricesByChain = {};

  for (const [chain, pairs] of Object.entries(raw)) {
    if (!result[chain]) result[chain] = {};

    for (const [pairKey, dexes] of Object.entries(pairs)) {
      // pairKey is "addr1_addr2" — split into tokenIn/tokenOut
      const parts = pairKey.split('_');
      const tokenIn = parts[0] || pairKey;
      const tokenOut = parts[1] || '';
      const displayPair = `${tokenIn}/${tokenOut}`;

      for (const [dex, priceState] of Object.entries(dexes)) {
        if (!result[chain][dex]) result[chain][dex] = {};

        result[chain][dex][displayPair] = {
          chain: chain as Chain,
          dex,
          tokenIn,
          tokenOut,
          price: priceState.value || '0',
          liquidityUsd: '0', // State prices don't carry liquidity — reserves are separate
          updatedAt: priceState.timestamp || new Date().toISOString(),
        };
      }
    }
  }

  return result;
}

export const pricesApi = {
  // Get all prices across all chains and DEXes
  getAll: async (filters?: PricesFilters): Promise<{ prices: PricesByChain }> => {
    const params = new URLSearchParams();
    if (filters?.chain) params.append('chain', filters.chain);
    if (filters?.dex) params.append('dex', filters.dex);
    const query = params.toString();

    const raw = await apiClient.get<BackendPricesResponse>(`/prices${query ? `?${query}` : ''}`);

    // Backend may return already-wrapped or unwrapped format
    // If it has the "prices" key, use it; otherwise transform raw
    if (raw && typeof raw === 'object' && 'prices' in raw) {
      return raw as unknown as { prices: PricesByChain };
    }

    return { prices: transformPrices(raw || {}) };
  },

  // Get prices for a specific chain
  getByChain: async (chain: Chain, dex?: string): Promise<{ prices: PricesByChain }> => {
    const params = new URLSearchParams();
    params.append('chain', chain);
    if (dex) params.append('dex', dex);

    const raw = await apiClient.get<BackendPricesResponse>(`/prices?${params.toString()}`);

    if (raw && typeof raw === 'object' && 'prices' in raw) {
      return raw as unknown as { prices: PricesByChain };
    }

    return { prices: transformPrices(raw || {}) };
  },
};
