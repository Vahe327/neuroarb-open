import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query';
import { settingsApi } from '@/lib/api/settings';
import type {
  AllSettings,
  Settings,
  TradingSettings,
  RiskSettings,
  SecuritySettings,
  AISettings,
  NotificationSettings,
  Chain,
} from '@/types';
import toast from 'react-hot-toast';

// Default settings for when API is unavailable
// Financial values as strings for decimal precision
const defaultSettings: Settings = {
  // Trading
  autoTrading: false,
  maxConcurrentTrades: 5,
  minSpreadPercent: '0.5',
  maxSlippagePercent: '1.0',
  gasMultiplier: '1.2',
  preferredDexes: [],

  // Risk
  maxPositionSizeUsd: '500',
  maxDailyLossUsd: '100',
  maxTradesPerDay: 100,
  stopLossEnabled: true,
  stopLossPercent: '10',
  takeProfitEnabled: true,
  takeProfitPercent: '20',

  // AI
  aiEnabled: true,
  aiConfidenceThreshold: 75,
  useMarketSentiment: true,
  usePricePredictor: true,
  useRiskAnalyzer: true,
  aiModelVersion: 'v2.0-stable',

  // Notifications
  emailNotifications: false,
  telegramNotifications: false,
  telegramChatId: '',
  notifyOnTrade: true,
  notifyOnProfit: true,
  notifyOnLoss: true,
  notifyOnError: true,
  minProfitToNotify: '10',

  // Chains
  enabledChains: ['ton', 'bsc', 'arbitrum', 'solana'] as Chain[],
};

// Transform API settings to flat Settings object
// Backend sends decimal.Decimal as strings — keep them as strings
// to avoid precision loss from Number() conversion.
// The Settings type uses string for financial fields.
function transformToFlatSettings(allSettings: AllSettings): Settings {
  const { trading, risk, ai, notifications } = allSettings;

  return {
    // Trading — keep string values for decimal precision
    autoTrading: trading.mode === 'auto',
    maxConcurrentTrades: 5,
    minSpreadPercent: String(trading.minSpreadPercent ?? '0.5'),
    maxSlippagePercent: String(trading.maxSlippagePercent ?? '1.0'),
    gasMultiplier: String(trading.gasMultiplier ?? '1.2'),
    preferredDexes: [],

    // Risk — keep string values for decimal precision
    maxPositionSizeUsd: String(risk.maxTradeUsd ?? '500'),
    maxDailyLossUsd: String(risk.dailyLossLimitUsd ?? '100'),
    maxTradesPerDay: Number(risk.maxTradesPerDay) || 100,
    stopLossEnabled: risk.stopLossEnabled ?? false,
    stopLossPercent: String(risk.stopLossPercent ?? '10'),
    takeProfitEnabled: risk.takeProfitEnabled ?? false,
    takeProfitPercent: String(risk.takeProfitPercent ?? '20'),

    // AI
    aiEnabled: ai.enabled ?? true,
    aiConfidenceThreshold: Number(ai.confidenceThreshold) || 75,
    useMarketSentiment: ai.useMarketSentiment ?? true,
    usePricePredictor: ai.usePricePredictor ?? true,
    useRiskAnalyzer: ai.useRiskAnalyzer ?? true,
    aiModelVersion: ai.modelVersion ?? 'v2.0-stable',

    // Notifications
    emailNotifications: notifications.emailEnabled ?? false,
    telegramNotifications: notifications.telegramEnabled,
    telegramChatId: notifications.telegramChatId ?? '',
    notifyOnTrade: notifications.notifyOnTrade,
    notifyOnProfit: notifications.notifyOnProfit ?? true,
    notifyOnLoss: notifications.notifyOnLoss ?? true,
    notifyOnError: notifications.notifyOnError,
    minProfitToNotify: String(notifications.minProfitToNotify ?? '10'),

    // Chains
    enabledChains: Object.keys(trading.baseAssets || {}) as Chain[],
  };
}

export function useSettings() {
  const query = useQuery({
    queryKey: ['settings'],
    queryFn: () => settingsApi.get(),
    staleTime: 5 * 60 * 1000,
    retry: 1, // Only retry once
  });

  // Use API settings if available, otherwise defaults immediately (no loading delay)
  const settings = query.data?.settings
    ? transformToFlatSettings(query.data.settings)
    : defaultSettings;

  return {
    settings,
    allSettings: query.data?.settings,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    refetch: query.refetch,
    isUsingDefaults: !query.data?.settings && !!settings,
  };
}

export function useUpdateSettings() {
  const queryClient = useQueryClient();

  const mutation = useMutation({
    mutationFn: (settings: Partial<AllSettings>) => settingsApi.update(settings),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['settings'] });
      toast.success('Settings updated');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to update settings');
    },
  });

  return mutation;
}

export function useUpdateTradingSettings() {
  const queryClient = useQueryClient();

  const mutation = useMutation({
    mutationFn: (settings: Partial<TradingSettings>) => settingsApi.updateTrading(settings),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['settings'] });
      toast.success('Trading settings updated');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to update trading settings');
    },
  });

  return mutation;
}

export function useUpdateRiskSettings() {
  const queryClient = useQueryClient();

  const mutation = useMutation({
    mutationFn: (settings: Partial<RiskSettings>) => settingsApi.updateRisk(settings),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['settings'] });
      toast.success('Risk settings updated');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to update risk settings');
    },
  });

  return mutation;
}

export function useUpdateSecuritySettings() {
  const queryClient = useQueryClient();

  const mutation = useMutation({
    mutationFn: (settings: Partial<SecuritySettings>) => settingsApi.updateSecurity(settings),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['settings'] });
      toast.success('Security settings updated');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to update security settings');
    },
  });

  return mutation;
}

export function useUpdateAISettings() {
  const queryClient = useQueryClient();

  const mutation = useMutation({
    mutationFn: (settings: Partial<AISettings>) => settingsApi.updateAI(settings),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['settings'] });
      toast.success('AI settings updated');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to update AI settings');
    },
  });

  return mutation;
}

export function useUpdateNotificationSettings() {
  const queryClient = useQueryClient();

  const mutation = useMutation({
    mutationFn: (settings: Partial<NotificationSettings>) =>
      settingsApi.updateNotifications(settings),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['settings'] });
      toast.success('Notification settings updated');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to update notification settings');
    },
  });

  return mutation;
}

export function useTokenWhitelist() {
  const queryClient = useQueryClient();

  const query = useQuery({
    queryKey: ['tokens', 'whitelist'],
    queryFn: () => settingsApi.getWhitelist(),
    staleTime: 5 * 60 * 1000,
  });

  const addMutation = useMutation({
    mutationFn: ({ chain, address }: { chain: Chain; address: string }) =>
      settingsApi.addToWhitelist(chain, address),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['tokens', 'whitelist'] });
      toast.success('Token added to whitelist');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to add token');
    },
  });

  const removeMutation = useMutation({
    mutationFn: ({ chain, address }: { chain: Chain; address: string }) =>
      settingsApi.removeFromWhitelist(chain, address),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['tokens', 'whitelist'] });
      toast.success('Token removed from whitelist');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to remove token');
    },
  });

  return {
    tokens: query.data?.tokens || [],
    isLoading: query.isLoading,
    addToken: addMutation.mutate,
    isAdding: addMutation.isPending,
    removeToken: removeMutation.mutate,
    isRemoving: removeMutation.isPending,
  };
}

export function useTokenBlacklist() {
  const queryClient = useQueryClient();

  const query = useQuery({
    queryKey: ['tokens', 'blacklist'],
    queryFn: () => settingsApi.getBlacklist(),
    staleTime: 5 * 60 * 1000,
  });

  const addMutation = useMutation({
    mutationFn: ({ chain, address }: { chain: Chain; address: string }) =>
      settingsApi.addToBlacklist(chain, address),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['tokens', 'blacklist'] });
      toast.success('Token added to blacklist');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to add token');
    },
  });

  const removeMutation = useMutation({
    mutationFn: ({ chain, address }: { chain: Chain; address: string }) =>
      settingsApi.removeFromBlacklist(chain, address),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['tokens', 'blacklist'] });
      toast.success('Token removed from blacklist');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to remove token');
    },
  });

  return {
    tokens: query.data?.tokens || [],
    isLoading: query.isLoading,
    addToken: addMutation.mutate,
    isAdding: addMutation.isPending,
    removeToken: removeMutation.mutate,
    isRemoving: removeMutation.isPending,
  };
}
