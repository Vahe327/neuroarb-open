import { apiClient } from './client';
import type { ChainBalance, Chain, BalanceHistoryPoint } from '@/types';

export const balancesApi = {
  // Backend returns { chains: [...] }, not { balances: [...] }
  getAll: () => apiClient.get<{ chains: ChainBalance[] }>('/balances'),

  // Backend returns ChainBalance directly, not wrapped
  getByChain: (chain: Chain) => apiClient.get<ChainBalance>(`/balances/${chain}`),

  getHistory: (chain: Chain, days: number = 30) =>
    apiClient.get<{ history: BalanceHistoryPoint[] }>(`/balances/history?chain=${chain}&days=${days}`),

  getTotalHistory: (days: number = 30) =>
    apiClient.get<{ history: BalanceHistoryPoint[] }>(`/balances/history?days=${days}`),
};
