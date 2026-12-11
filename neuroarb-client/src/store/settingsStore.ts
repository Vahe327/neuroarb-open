import { create } from 'zustand';
import type { Settings, Chain } from '@/types';

interface SettingsDraft {
  // Trading — financial values stored as strings for decimal precision
  autoTrading: boolean;
  minSpread: string;
  maxSlippage: string;
  gasMultiplier: string;
  minProfit: string;
  minLiquidity: string;

  // Risk — financial values stored as strings for decimal precision
  maxPositionSize: string;
  maxDailyLoss: string;
  stopLossEnabled: boolean;
  stopLossPercent: string;
  takeProfitEnabled: boolean;
  takeProfitPercent: string;

  // AI
  aiEnabled: boolean;
  confidence: number;
  useMarketSentiment: boolean;
  usePricePredictor: boolean;
  useRiskAnalyzer: boolean;
  modelVersion: string;

  // Notifications
  emailEnabled: boolean;
  telegramEnabled: boolean;
  telegramChatId: string;
  notifyOnTrade: boolean;
  notifyOnProfit: boolean;
  notifyOnLoss: boolean;
  notifyOnError: boolean;
  minProfitToNotify: string;

  // Chains
  enabledChains: Chain[];
}

interface SettingsStore {
  // Draft state (local changes before save)
  draft: SettingsDraft | null;
  isDirty: boolean;

  // Actions
  initFromSettings: (settings: Settings) => void;
  updateDraft: (updates: Partial<SettingsDraft>) => void;
  resetDraft: (settings: Settings) => void;
  clearDraft: () => void;
}

const createDraftFromSettings = (settings: Settings): SettingsDraft => ({
  // Trading — store as strings for decimal precision
  autoTrading: settings.autoTrading,
  minSpread: String(settings.minSpreadPercent),
  maxSlippage: String(settings.maxSlippagePercent),
  gasMultiplier: String(settings.gasMultiplier),
  minProfit: '5', // Default, not in Settings type yet
  minLiquidity: '1000', // Default

  // Risk — store as strings for decimal precision
  maxPositionSize: String(settings.maxPositionSizeUsd),
  maxDailyLoss: String(settings.maxDailyLossUsd),
  stopLossEnabled: settings.stopLossEnabled,
  stopLossPercent: String(settings.stopLossPercent),
  takeProfitEnabled: settings.takeProfitEnabled,
  takeProfitPercent: String(settings.takeProfitPercent),

  // AI
  aiEnabled: settings.aiEnabled,
  confidence: settings.aiConfidenceThreshold,
  useMarketSentiment: settings.useMarketSentiment,
  usePricePredictor: settings.usePricePredictor,
  useRiskAnalyzer: settings.useRiskAnalyzer,
  modelVersion: settings.aiModelVersion,

  // Notifications
  emailEnabled: settings.emailNotifications,
  telegramEnabled: settings.telegramNotifications,
  telegramChatId: settings.telegramChatId || '',
  notifyOnTrade: settings.notifyOnTrade,
  notifyOnProfit: settings.notifyOnProfit,
  notifyOnLoss: settings.notifyOnLoss,
  notifyOnError: settings.notifyOnError,
  minProfitToNotify: String(settings.minProfitToNotify),

  // Chains
  enabledChains: settings.enabledChains,
});

export const useSettingsStore = create<SettingsStore>((set, get) => ({
  draft: null,
  isDirty: false,

  initFromSettings: (settings: Settings) => {
    // Only initialize if no draft exists
    if (get().draft === null) {
      set({
        draft: createDraftFromSettings(settings),
        isDirty: false,
      });
    }
  },

  updateDraft: (updates: Partial<SettingsDraft>) => {
    const currentDraft = get().draft;
    if (currentDraft) {
      set({
        draft: { ...currentDraft, ...updates },
        isDirty: true,
      });
    }
  },

  resetDraft: (settings: Settings) => {
    set({
      draft: createDraftFromSettings(settings),
      isDirty: false,
    });
  },

  clearDraft: () => {
    set({
      draft: null,
      isDirty: false,
    });
  },
}));
