import { apiClient } from './client';
import type {
  AllSettings,
  TradingSettings,
  RiskSettings,
  SecuritySettings,
  AISettings,
  NotificationSettings,
  TokenListItem,
  Chain,
} from '@/types';

export const settingsApi = {
  get: () => apiClient.get<{ settings: AllSettings }>('/settings'),

  update: (settings: Partial<AllSettings>) =>
    apiClient.put<{ settings: AllSettings }>('/settings', settings),

  updateTrading: (settings: Partial<TradingSettings>) =>
    apiClient.put<{ settings: TradingSettings }>('/settings/trading', settings),

  updateRisk: (settings: Partial<RiskSettings>) =>
    apiClient.put<{ settings: RiskSettings }>('/settings/risk', settings),

  updateSecurity: (settings: Partial<SecuritySettings>) =>
    apiClient.put<{ settings: SecuritySettings }>('/settings/security', settings),

  updateAI: (settings: Partial<AISettings>) =>
    apiClient.put<{ settings: AISettings }>('/settings/ai', settings),

  updateNotifications: (settings: Partial<NotificationSettings>) =>
    apiClient.put<{ settings: NotificationSettings }>('/settings/notifications', settings),

  getWhitelist: () => apiClient.get<{ tokens: TokenListItem[] }>('/tokens/whitelist'),

  addToWhitelist: (chain: Chain, address: string) =>
    apiClient.post<{ token: TokenListItem }>('/tokens/whitelist', { chain, address }),

  removeFromWhitelist: (chain: Chain, address: string) =>
    apiClient.delete(`/tokens/whitelist/${chain}/${address}`),

  getBlacklist: () => apiClient.get<{ tokens: TokenListItem[] }>('/tokens/blacklist'),

  addToBlacklist: (chain: Chain, address: string) =>
    apiClient.post<{ token: TokenListItem }>('/tokens/blacklist', { chain, address }),

  removeFromBlacklist: (chain: Chain, address: string) =>
    apiClient.delete(`/tokens/blacklist/${chain}/${address}`),
};
