import { apiClient } from './client';
import type { DailyStats, PnLData, Chain, TokenStats, ChainStats } from '@/types';

export const analyticsApi = {
  getDailyStats: (days: number = 30, chain?: Chain) => {
    const params = new URLSearchParams({ days: String(days) });
    if (chain) params.append('chain', chain);
    return apiClient.get<{ stats: DailyStats[] }>(`/analytics/daily?${params.toString()}`);
  },

  getPnL: (period: 'day' | 'week' | 'month' | 'year' = 'month') =>
    apiClient.get<{ pnl: PnLData[] }>(`/analytics/pnl?period=${period}`),

  getTokenStats: (days: number = 30) =>
    apiClient.get<{ tokens: TokenStats[] }>(`/analytics/tokens?days=${days}`),

  getChainStats: (days: number = 30) =>
    apiClient.get<{ chains: ChainStats[] }>(`/analytics/chains?days=${days}`),

  getSummary: (days: number = 30) =>
    apiClient.get<{
      totalProfitUsd: number | string;
      totalVolumeUsd: number | string;
      totalTrades: number;
      winRate: number | string;
      bestDay: { date: string; profitUsd: number | string } | null;
      worstDay: { date: string; profitUsd: number | string } | null;
    }>(`/analytics/summary?days=${days}`),
};
