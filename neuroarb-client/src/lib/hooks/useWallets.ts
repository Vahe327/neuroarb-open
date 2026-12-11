import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query';
import { walletsApi } from '@/lib/api/wallets';
import { useAuthStore } from '@/store/authStore';
import type { Chain } from '@/types';
import type { WalletCreateRequest, WalletImportRequest, WithdrawRequest } from '@/lib/api/wallets';

export function useWallets() {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);
  return useQuery({
    queryKey: ['wallets'],
    queryFn: () => walletsApi.getAll(),
    enabled: isAuthenticated && !!token,
    refetchInterval: 60_000,
    refetchOnWindowFocus: false,
    staleTime: 30_000,
  });
}

export function useWalletByChain(chain: Chain) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);
  return useQuery({
    queryKey: ['wallets', chain],
    queryFn: () => walletsApi.getByChain(chain),
    enabled: isAuthenticated && !!token,
  });
}

export function useCreateWallet() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (data: WalletCreateRequest) => walletsApi.create(data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['wallets'] });
    },
  });
}

export function useImportWallet() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (data: WalletImportRequest) => walletsApi.import(data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['wallets'] });
    },
  });
}

export function useWithdraw() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (data: WithdrawRequest) => walletsApi.withdraw(data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['wallets'] });
      queryClient.invalidateQueries({ queryKey: ['balances'] });
    },
  });
}

export function useWithdrawals(chain?: Chain) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const token = useAuthStore((s) => s.token);
  return useQuery({
    queryKey: ['withdrawals', chain],
    queryFn: () => walletsApi.getWithdrawals(chain),
    enabled: isAuthenticated && !!token,
  });
}
