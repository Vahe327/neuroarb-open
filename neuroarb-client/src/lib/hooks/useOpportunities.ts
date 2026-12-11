import { useQuery } from '@tanstack/react-query';
import { useEffect, useRef } from 'react';
import { opportunitiesApi } from '@/lib/api/opportunities';
import { useOpportunityStore } from '@/store/opportunityStore';
import type { OpportunityFilters } from '@/types';

/**
 * Primary data source: WebSocket (real-time via addOpportunity in useWebSocket).
 * HTTP: initial load + infrequent safety-net sync every 60s.
 */
export function useOpportunities() {
  const opportunities = useOpportunityStore((s) => s.opportunities);
  const mergeOpportunities = useOpportunityStore((s) => s.mergeOpportunities);
  const clearExpired = useOpportunityStore((s) => s.clearExpired);
  const initialLoaded = useRef(false);

  // HTTP: initial load + backup sync every 15s (WS is primary)
  const query = useQuery({
    queryKey: ['opportunities', 'current'],
    queryFn: () => opportunitiesApi.getCurrent(),
    staleTime: 10000,
    refetchInterval: (query) => {
      if (query.state.error) return false;
      return 15000; // Backup sync every 15s (WS is primary)
    },
    retry: 1,
    placeholderData: (prev) => prev ?? { opportunities: [] },
  });

  useEffect(() => {
    if (query.data?.opportunities) {
      // First load — set directly; subsequent — merge conservatively
      mergeOpportunities(query.data.opportunities, !initialLoaded.current);
      initialLoaded.current = true;
    }
  }, [query.data, mergeOpportunities]);

  useEffect(() => {
    const interval = setInterval(() => {
      clearExpired();
    }, 5000);

    return () => clearInterval(interval);
  }, [clearExpired]);

  return {
    opportunities,
    isLoading: query.isLoading && !initialLoaded.current,
    isError: query.isError && !initialLoaded.current,
    error: query.error,
    refetch: query.refetch,
  };
}

export function useOpportunityHistory(filters?: OpportunityFilters) {
  const query = useQuery({
    queryKey: ['opportunities', 'history', filters],
    queryFn: () => opportunitiesApi.getHistory(filters),
    staleTime: 30000,
  });

  return {
    opportunities: query.data?.items || [],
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

export function useOpportunity(id: string) {
  const query = useQuery({
    queryKey: ['opportunities', id],
    queryFn: () => opportunitiesApi.getById(id),
    enabled: !!id,
    staleTime: 5000,
  });

  return {
    opportunity: query.data?.opportunity,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
  };
}
