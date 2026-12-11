import { apiClient } from './client';
import type { Chain } from '@/types';

export interface ContractInfo {
  chain: Chain;
  type: 'arbitrage' | 'liquidation';
  name: string;
  address: string;
}

export const contractsApi = {
  getAll: () => apiClient.get<{ contracts: ContractInfo[] }>('/contracts'),
};
