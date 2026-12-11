import { apiClient } from './client';
import type { ScannerStatus } from '@/types';

export const scannerApi = {
  getStatus: () => apiClient.get<ScannerStatus>('/scanner/status'),
};
