import { useQuery } from '@tanstack/react-query';
import { balancesApi } from '@/lib/api/balances';
import { walletsApi } from '@/lib/api/wallets';
import { fetchAllBalancesRPC } from '@/lib/rpc/balances';
import { useBalanceStore } from '@/store/balanceStore';
import { useAuthStore } from '@/store/authStore';
import { useEffect } from 'react';
import type { Chain } from '@/types';

export function useBalances() {
  const setBalances = useBalanceStore((s) => s.setBalances);
  const setError = useBalanceStore((s) => s.setError);
  const balances = useBalanceStore((s) => s.balances);
  const totalUsd = useBalanceStore((s) => s.totalUsd);
  const hasError = useBalanceStore((s) => s.hasError);
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);

  const query = useQuery({
    queryKey: ['balances-rpc'],
    queryFn: async () => {
      // Step 1: Get wallet addresses from backend
      const { wallets } = await walletsApi.getAll();
      const walletMap: Record<string, string> = {};
      for (const w of wallets) {
        if (w.address && w.isCreated) {
          walletMap[w.chain] = w.address;
        }
      }

      // Step 2: Fetch balances directly from blockchain RPC
      const chainBalances = await fetchAllBalancesRPC(walletMap);
      return { chains: chainBalances };
    },
    enabled: isAuthenticated && !!token,
    staleTime: 30_000,
    refetchInterval: 60_000,
    retry: 2,
    retryDelay: 3000,
  });

  useEffect(() => {
    if (query.isError) {
      setError(true);
    } else if (query.isSuccess && query.data?.chains && query.data.chains.length > 0) {
      setBalances(query.data.chains);
    }
  }, [query.data, query.isError, query.isSuccess, setBalances, setError]);

  const hasStoreData = Object.keys(balances).length > 0;

  return {
    balances,
    totalUsd,
    isLoading: query.isLoading && !hasStoreData,
    isError: query.isError || hasError,
    error: query.error,
    refetch: query.refetch,
  };
}

export function useChainBalance(chain: Chain) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);

  const query = useQuery({
    queryKey: ['balances', chain],
    queryFn: () => balancesApi.getByChain(chain),
    enabled: isAuthenticated && !!token,
    staleTime: 30000,
    refetchInterval: 60000,
  });

  return {
    balance: query.data,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    refetch: query.refetch,
  };
}

export function useBalanceHistory(chain: Chain, days: number = 30) {
  const query = useQuery({
    queryKey: ['balances', chain, 'history', days],
    queryFn: () => balancesApi.getHistory(chain, days),
    staleTime: 5 * 60 * 1000,
  });

  return {
    history: query.data?.history || [],
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
  };
}
