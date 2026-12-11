import { apiClient } from './client';
import type { SystemStatus, Chain } from '@/types';

export const controlApi = {
  getStatus: () => apiClient.get<{ status: SystemStatus }>('/status'),

  pause: () => apiClient.post<{ status: SystemStatus }>('/control/pause'),

  resume: () => apiClient.post<{ status: SystemStatus }>('/control/resume'),

  emergencyStop: () => apiClient.post<{ status: SystemStatus }>('/control/emergency-stop'),

  rebalance: (chain?: Chain) =>
    apiClient.post<{ message: string }>('/control/rebalance', chain ? { chain } : undefined),

  restart: () => apiClient.post<{ status: SystemStatus }>('/control/restart'),
};
