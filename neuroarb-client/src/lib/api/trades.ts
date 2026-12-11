import { apiClient } from './client';
import type { Trade, TradeFilters, PaginatedResponse, Chain, TradeStats } from '@/types';

export const tradesApi = {
  getAll: (filters?: TradeFilters) => {
    const params = new URLSearchParams();
    if (filters) {
      Object.entries(filters).forEach(([key, value]) => {
        if (value !== undefined && value !== null && value !== '') {
          params.append(key, String(value));
        }
      });
    }
    const queryString = params.toString();
    return apiClient.get<PaginatedResponse<Trade>>(`/trades${queryString ? `?${queryString}` : ''}`);
  },

  getById: (id: string) => apiClient.get<{ trade: Trade }>(`/trades/${id}`),

  getRecent: (limit: number = 10) =>
    apiClient.get<{ trades: Trade[] }>(`/trades/recent?limit=${limit}`),

  getStats: (chain?: Chain, days: number = 30) => {
    const params = new URLSearchParams({ days: String(days) });
    if (chain) params.append('chain', chain);
    return apiClient.get<{ stats: TradeStats }>(`/trades/stats?${params.toString()}`);
  },
};
