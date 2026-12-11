import { useQuery } from '@tanstack/react-query';
import { useEffect } from 'react';
import { scannerApi } from '@/lib/api/scanner';
import { useAppStore } from '@/store/appStore';
import type { ScannerStatus } from '@/types';

export function useScannerStatus() {
  const wsStatus = useAppStore((s) => s.scannerStatus);
  const setScannerStatus = useAppStore((s) => s.setScannerStatus);

  // Fetch initial status via REST API
  const query = useQuery({
    queryKey: ['scanner', 'status'],
    queryFn: () => scannerApi.getStatus(),
    staleTime: 5000,
    refetchInterval: (query) => {
      if (query.state.error) return false;
      return 10000;
    },
    retry: 1,
    placeholderData: (prev) => prev ?? ({
      running: false,
      discovery: { phase: 'idle', common_pairs: 0, total_pools: 0, chain_progress: {}, started_at: '', last_update: '' },
      stats: {
        pools_monitored: 0, tokens_monitored: 0, price_updates: 0, reserves_updates: 0,
        gas_updates: 0, block_updates: 0, swap_events: 0, sync_events: 0,
        errors: 0, last_update_time: '', average_latency_ms: 0, active_connections: 0,
      },
      active_chains: [],
      dexes_by_chain: {},
    } satisfies ScannerStatus),
  });

  // Update store when query data changes
  useEffect(() => {
    if (query.data) {
      setScannerStatus(query.data);
    }
  }, [query.data, setScannerStatus]);

  // Prefer WebSocket data if available
  const status: ScannerStatus | null = wsStatus || query.data || null;

  return {
    status,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    refetch: query.refetch,
  };
}
