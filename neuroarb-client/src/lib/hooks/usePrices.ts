import { useQuery } from '@tanstack/react-query';
import { useMemo, useCallback } from 'react';
import Decimal from 'decimal.js';
import { pricesApi, type PricesFilters } from '@/lib/api/prices';
import { usePriceStore } from '@/store/priceStore';
import type { Chain, PriceInfo } from '@/types';

export function usePrices(filters?: PricesFilters) {
  // Store for WebSocket updates
  const wsUpdates = usePriceStore((s) => s.prices);

  // API query for initial data and periodic refresh
  const query = useQuery({
    queryKey: ['prices', filters],
    queryFn: () => pricesApi.getAll(filters),
    staleTime: 30000, // 30 seconds - increased since WS provides real-time updates
    refetchInterval: (query) => {
      if (query.state.error) return false;
      return 60000; // Refresh full data every 60s as backup
    },
    retry: 1,
    placeholderData: { prices: {} },
  });

  // Create a unique key for a price entry
  const getPriceKey = useCallback((chain: string, dex: string, pair: string): string => {
    return `${chain}:${dex}:${pair}`;
  }, []);

  const flatPrices = useMemo(() => {
    const priceMap = new Map<string, PriceInfo>();

    // First, populate with API data
    if (query.data?.prices) {
      Object.entries(query.data.prices).forEach(([chain, dexes]) => {
        Object.entries(dexes).forEach(([dex, pairs]) => {
          Object.entries(pairs).forEach(([pair, priceInfo]) => {
            const key = getPriceKey(chain, dex, pair);
            priceMap.set(key, priceInfo);
          });
        });
      });
    }

    // Then, apply WebSocket updates (more recent)
    Object.entries(wsUpdates).forEach(([chain, pairs]) => {
      Object.entries(pairs).forEach(([pair, dexes]) => {
        Object.entries(dexes).forEach(([dex, wsUpdate]) => {
          const key = getPriceKey(chain, dex, pair);
          const existing = priceMap.get(key);

          if (existing) {
            priceMap.set(key, {
              ...existing,
              price: wsUpdate.price,
              updatedAt: new Date().toISOString(),
            });
          } else if (wsUpdate.price) {
            // WebSocket-only entry (no API data yet)
            // Parse pair to get tokenIn/tokenOut
            const [tokenIn, tokenOut] = pair.split('/');
            priceMap.set(key, {
              chain: chain as Chain,
              dex,
              tokenIn: tokenIn || pair,
              tokenOut: tokenOut || '',
              price: wsUpdate.price,
              liquidityUsd: '0', // Unknown until API fetch
              updatedAt: new Date().toISOString(),
            });
          }
        });
      });
    });

    // Apply filters if specified
    let result = Array.from(priceMap.values());

    if (filters?.chain) {
      result = result.filter(p => p.chain === filters.chain);
    }
    if (filters?.dex) {
      result = result.filter(p => p.dex === filters.dex);
    }

    result.sort((a, b) => {
      const aLiq = new Decimal(a.liquidityUsd || '0');
      const bLiq = new Decimal(b.liquidityUsd || '0');
      return bLiq.minus(aLiq).toNumber();
    });

    return result;
  }, [query.data, wsUpdates, filters, getPriceKey]);

  // Build prices object from flat array for backward compatibility
  const prices = useMemo(() => {
    const result: Record<string, Record<string, Record<string, PriceInfo>>> = {};

    flatPrices.forEach(price => {
      if (!result[price.chain]) {
        result[price.chain] = {};
      }
      if (!result[price.chain][price.dex]) {
        result[price.chain][price.dex] = {};
      }
      const pair = `${price.tokenIn}/${price.tokenOut}`;
      result[price.chain][price.dex][pair] = price;
    });

    return result;
  }, [flatPrices]);

  return {
    prices,
    flatPrices,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    refetch: query.refetch,
    // Additional metadata
    lastApiUpdate: query.dataUpdatedAt,
    wsUpdatesCount: Object.keys(wsUpdates).reduce((sum, chain) =>
      sum + Object.keys(wsUpdates[chain as Chain] || {}).length, 0
    ),
  };
}

export function usePricesByChain(chain: Chain, dex?: string) {
  return usePrices({ chain, dex });
}

/**
 * Hook to get a single price with real-time updates
 * Useful for displaying individual price widgets
 */
export function usePrice(chain: Chain, pair: string, dex: string) {
  const wsPrice = usePriceStore((s) => s.getPrice(chain, pair, dex));

  const query = useQuery({
    queryKey: ['price', chain, pair, dex],
    queryFn: async () => {
      const result = await pricesApi.getByChain(chain, dex);
      const chainPrices = result.prices?.[chain]?.[dex];
      if (chainPrices) {
        return Object.values(chainPrices).find(
          p => `${p.tokenIn}/${p.tokenOut}` === pair
        ) || null;
      }
      return null;
    },
    staleTime: 30000,
    refetchInterval: 60000,
    retry: 1,
  });

  // Merge WS update with API data
  const price = useMemo(() => {
    if (!query.data && !wsPrice) return null;

    if (query.data && wsPrice) {
      // Merge: API data + WS price
      return {
        ...query.data,
        price: wsPrice.price,
        updatedAt: new Date().toISOString(),
      };
    }

    return query.data || null;
  }, [query.data, wsPrice]);

  return {
    price,
    isLoading: query.isLoading,
    isError: query.isError,
    refetch: query.refetch,
  };
}
