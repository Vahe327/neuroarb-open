import { apiClient } from './client';
import type { Opportunity, OpportunityFilters, PaginatedResponse } from '@/types';

function normalizeHTTPOpportunity(opp: Record<string, unknown>): Opportunity {
  return {
    ...opp,
    spreadPercent: String(opp.spreadPercent ?? '0'),
    liquidityUsd: String(opp.liquidityUsd ?? '0'),
    estimatedProfitUsd: String(opp.estimatedProfitUsd ?? '0'),
    gasCostUsd: String(opp.gasCostUsd ?? '0'),
    netProfitUsd: String(opp.netProfitUsd ?? '0'),
    tradeAmountUsd: opp.tradeAmountUsd != null ? String(opp.tradeAmountUsd) : undefined,
    estimatedProfitPct: opp.estimatedProfitPct != null ? String(opp.estimatedProfitPct) : undefined,
    liquidityImpact: opp.liquidityImpact != null ? String(opp.liquidityImpact) : undefined,
  } as Opportunity;
}

function normalizeOpportunityList(opps: Record<string, unknown>[]): Opportunity[] {
  return opps.map(normalizeHTTPOpportunity);
}

export const opportunitiesApi = {
  getCurrent: async () => {
    const data = await apiClient.get<{ opportunities: Record<string, unknown>[] }>('/opportunities');
    return {
      opportunities: normalizeOpportunityList(data.opportunities || []),
    };
  },

  getHistory: async (filters?: OpportunityFilters) => {
    const params = new URLSearchParams();
    if (filters) {
      Object.entries(filters).forEach(([key, value]) => {
        if (value !== undefined && value !== null && value !== '') {
          params.append(key, String(value));
        }
      });
    }
    const queryString = params.toString();
    const data = await apiClient.get<PaginatedResponse<Record<string, unknown>>>(
      `/opportunities/history${queryString ? `?${queryString}` : ''}`
    );
    return {
      ...data,
      items: normalizeOpportunityList(data.items || []),
    } as PaginatedResponse<Opportunity>;
  },

  getById: async (id: string) => {
    const data = await apiClient.get<{ opportunity: Record<string, unknown> }>(`/opportunities/${id}`);
    return {
      opportunity: data.opportunity ? normalizeHTTPOpportunity(data.opportunity) : undefined,
    };
  },
};
