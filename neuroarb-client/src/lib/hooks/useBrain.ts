import { useQuery } from '@tanstack/react-query';
import { brainApi } from '@/lib/api/brain';

/**
 * Hook to get brain status for dashboard
 */
export function useBrainStatus() {
  const query = useQuery({
    queryKey: ['brain', 'status'],
    queryFn: () => brainApi.getStatus(),
    staleTime: 5000,
    refetchInterval: 10000, // Refresh every 10 seconds
    retry: 1,
  });

  return {
    status: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    refetch: query.refetch,
  };
}

/**
 * Hook to get detailed brain statistics
 */
export function useBrainDetailedStats() {
  const query = useQuery({
    queryKey: ['brain', 'detailed'],
    queryFn: () => brainApi.getDetailedStats(),
    staleTime: 10000,
    refetchInterval: 30000, // Refresh every 30 seconds
    retry: 1,
  });

  return {
    stats: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    refetch: query.refetch,
  };
}

/**
 * Hook to get hypotheses statistics
 */
export function useHypotheses() {
  const query = useQuery({
    queryKey: ['brain', 'hypotheses'],
    queryFn: () => brainApi.getHypotheses(),
    staleTime: 10000,
    refetchInterval: 30000,
    retry: 1,
  });

  return {
    hypotheses: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    refetch: query.refetch,
  };
}

/**
 * Hook to get prediction statistics
 */
export function usePredictions() {
  const query = useQuery({
    queryKey: ['brain', 'predictions'],
    queryFn: () => brainApi.getPredictions(),
    staleTime: 10000,
    refetchInterval: 30000,
    retry: 1,
  });

  return {
    predictions: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    refetch: query.refetch,
  };
}

/**
 * Hook to get shard statistics
 */
export function useShards() {
  const query = useQuery({
    queryKey: ['brain', 'shards'],
    queryFn: () => brainApi.getShards(),
    staleTime: 10000,
    refetchInterval: 30000,
    retry: 1,
  });

  return {
    shards: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    refetch: query.refetch,
  };
}

/**
 * Hook to get decision statistics
 */
export function useDecisions() {
  const query = useQuery({
    queryKey: ['brain', 'decisions'],
    queryFn: () => brainApi.getDecisions(),
    staleTime: 5000,
    refetchInterval: 15000,
    retry: 1,
  });

  return {
    decisions: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    refetch: query.refetch,
  };
}

// Brain ML (Python Neural Network) hooks

/**
 * Hook to get ML model statistics (API fallback for WS)
 */
export function useMLStats() {
  const query = useQuery({
    queryKey: ['brain', 'ml', 'stats'],
    queryFn: () => brainApi.getMLStats(),
    staleTime: 5000,
    refetchInterval: 15000,
    retry: 1,
  });

  return {
    stats: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    refetch: query.refetch,
  };
}

/**
 * Hook to get ML chain ranking
 */
export function useMLChains() {
  const query = useQuery({
    queryKey: ['brain', 'ml', 'chains'],
    queryFn: () => brainApi.getMLChains(),
    staleTime: 10000,
    refetchInterval: 30000,
    retry: 1,
  });

  return {
    chains: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    refetch: query.refetch,
  };
}

/**
 * Hook to get ML recommendations
 */
export function useMLRecommendations() {
  const query = useQuery({
    queryKey: ['brain', 'ml', 'recommendations'],
    queryFn: () => brainApi.getMLRecommendations(),
    staleTime: 10000,
    refetchInterval: 30000,
    retry: 1,
  });

  return {
    recommendations: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    refetch: query.refetch,
  };
}
