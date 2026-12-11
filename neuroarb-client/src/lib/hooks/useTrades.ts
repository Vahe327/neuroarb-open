import { useQuery } from '@tanstack/react-query';
import { tradesApi } from '@/lib/api/trades';
import type { TradeFilters, Chain } from '@/types';

export function useTrades(filters?: TradeFilters) {
  const query = useQuery({
    queryKey: ['trades', filters],
    queryFn: () => tradesApi.getAll(filters),
    staleTime: 10000,
    retry: 1,
    placeholderData: { items: [], total: 0, page: 1, pageSize: 20, totalPages: 0 },
  });

  return {
    trades: query.data?.items || [],
    total: query.data?.total || 0,
    page: query.data?.page || 1,
    pageSize: query.data?.pageSize || 20,
    totalPages: query.data?.totalPages || 0,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    refetch: query.refetch,
  };
}

export function useTrade(id: string) {
  const query = useQuery({
    queryKey: ['trades', id],
    queryFn: () => tradesApi.getById(id),
    enabled: !!id,
    staleTime: 30000,
  });

  return {
    trade: query.data?.trade,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
  };
}

export function useRecentTrades(limit: number = 10) {
  const query = useQuery({
    queryKey: ['trades', 'recent', limit],
    queryFn: () => tradesApi.getRecent(limit),
    staleTime: 5000,
    refetchInterval: (query) => {
      if (query.state.error) return false;
      return 10000;
    },
    retry: 1,
    placeholderData: { trades: [] },
  });

  return {
    trades: query.data?.trades || [],
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    refetch: query.refetch,
  };
}

export function useTradeStats(chain?: Chain, days: number = 30) {
  const query = useQuery({
    queryKey: ['trades', 'stats', chain, days],
    queryFn: () => tradesApi.getStats(chain, days),
    staleTime: 60000,
    retry: 1,
    placeholderData: (prev) => prev ?? { stats: {
      totalTrades: 0, profitableTrades: 0, totalVolumeUsd: '0',
      grossProfitUsd: '0', gasCostsUsd: '0', netProfitUsd: '0',
      winRate: '0', avgProfitPerTrade: '0', avgExecutionTime: '0',
    } },
  });

  return {
    stats: query.data?.stats,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
  };
}
