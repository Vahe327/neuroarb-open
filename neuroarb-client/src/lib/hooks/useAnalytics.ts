import { useQuery } from '@tanstack/react-query';
import { analyticsApi } from '@/lib/api/analytics';
import { useAuthStore } from '@/store/authStore';
import type { Chain } from '@/types';

export function useDailyStats(days: number = 30, chain?: Chain) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);
  const query = useQuery({
    queryKey: ['analytics', 'daily', days, chain],
    queryFn: () => analyticsApi.getDailyStats(days, chain),
    enabled: isAuthenticated && !!token,
    staleTime: 5 * 60 * 1000,
    placeholderData: { stats: [] },
  });

  return {
    stats: query.data?.stats || [],
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
  };
}

export function usePnL(period: 'day' | 'week' | 'month' | 'year' = 'month') {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);
  const query = useQuery({
    queryKey: ['analytics', 'pnl', period],
    queryFn: () => analyticsApi.getPnL(period),
    enabled: isAuthenticated && !!token,
    staleTime: 60000,
    refetchInterval: 60000,
    placeholderData: { pnl: [] },
  });

  return {
    pnl: query.data?.pnl || [],
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
  };
}

export function useTokenStats(days: number = 30) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);
  const query = useQuery({
    queryKey: ['analytics', 'tokens', days],
    queryFn: () => analyticsApi.getTokenStats(days),
    enabled: isAuthenticated && !!token,
    staleTime: 5 * 60 * 1000,
    placeholderData: { tokens: [] },
  });

  return {
    tokens: query.data?.tokens || [],
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
  };
}

export function useChainStats(days: number = 30) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);
  const query = useQuery({
    queryKey: ['analytics', 'chains', days],
    queryFn: () => analyticsApi.getChainStats(days),
    enabled: isAuthenticated && !!token,
    staleTime: 5 * 60 * 1000,
    placeholderData: { chains: [] },
  });

  return {
    chains: query.data?.chains || [],
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
  };
}

export function useAnalyticsSummary(days: number = 30) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);
  const query = useQuery({
    queryKey: ['analytics', 'summary', days],
    queryFn: () => analyticsApi.getSummary(days),
    enabled: isAuthenticated && !!token,
    staleTime: 60000,
    refetchInterval: 60000,
  });

  return {
    summary: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
  };
}
