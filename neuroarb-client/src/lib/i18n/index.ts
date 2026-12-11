import i18n from 'i18next';
import { initReactI18next } from 'react-i18next';
import { LANGUAGE_STORAGE_KEY } from './types';

// English
import enCommon from './locales/en/common.json';
import enDashboard from './locales/en/dashboard.json';
import enTrades from './locales/en/trades.json';
import enOpportunities from './locales/en/opportunities.json';
import enBalances from './locales/en/balances.json';
import enPrices from './locales/en/prices.json';
import enWallets from './locales/en/wallets.json';
import enAnalytics from './locales/en/analytics.json';
import enSettings from './locales/en/settings.json';
import enAuth from './locales/en/auth.json';
import enBrain from './locales/en/brain.json';
import enExecutions from './locales/en/executions.json';
import enLogs from './locales/en/logs.json';
import enLiquidations from './locales/en/liquidations.json';
import enMonitor from './locales/en/monitor.json';
import enContracts from './locales/en/contracts.json';
import enSonic from './locales/en/sonic.json';

// Russian
import ruCommon from './locales/ru/common.json';
import ruDashboard from './locales/ru/dashboard.json';
import ruTrades from './locales/ru/trades.json';
import ruOpportunities from './locales/ru/opportunities.json';
import ruBalances from './locales/ru/balances.json';
import ruPrices from './locales/ru/prices.json';
import ruWallets from './locales/ru/wallets.json';
import ruAnalytics from './locales/ru/analytics.json';
import ruSettings from './locales/ru/settings.json';
import ruAuth from './locales/ru/auth.json';
import ruBrain from './locales/ru/brain.json';
import ruExecutions from './locales/ru/executions.json';
import ruLogs from './locales/ru/logs.json';
import ruLiquidations from './locales/ru/liquidations.json';
import ruMonitor from './locales/ru/monitor.json';
import ruContracts from './locales/ru/contracts.json';
import ruSonic from './locales/ru/sonic.json';

export const defaultNS = 'common';

export const resources = {
  en: {
    common: enCommon,
    dashboard: enDashboard,
    trades: enTrades,
    opportunities: enOpportunities,
    balances: enBalances,
    prices: enPrices,
    wallets: enWallets,
    analytics: enAnalytics,
    settings: enSettings,
    auth: enAuth,
    brain: enBrain,
    executions: enExecutions,
    logs: enLogs,
    liquidations: enLiquidations,
    monitor: enMonitor,
    contracts: enContracts,
    sonic: enSonic,
  },
  ru: {
    common: ruCommon,
    dashboard: ruDashboard,
    trades: ruTrades,
    opportunities: ruOpportunities,
    balances: ruBalances,
    prices: ruPrices,
    wallets: ruWallets,
    analytics: ruAnalytics,
    settings: ruSettings,
    auth: ruAuth,
    brain: ruBrain,
    executions: ruExecutions,
    logs: ruLogs,
    liquidations: ruLiquidations,
    monitor: ruMonitor,
    contracts: ruContracts,
    sonic: ruSonic,
  },
} as const;

// Get saved language or use English by default
const getSavedLanguage = (): string => {
  if (typeof window !== 'undefined') {
    return localStorage.getItem(LANGUAGE_STORAGE_KEY) || 'en';
  }
  return 'en';
};

i18n.use(initReactI18next).init({
  resources,
  lng: getSavedLanguage(),
  fallbackLng: 'en',
  defaultNS,
  ns: ['common', 'dashboard', 'trades', 'opportunities', 'balances', 'prices', 'wallets', 'analytics', 'settings', 'auth', 'brain', 'executions', 'logs', 'liquidations', 'monitor', 'contracts', 'sonic'],

  interpolation: {
    escapeValue: false, // React already escapes
  },

  react: {
    useSuspense: false,
  },
});

export default i18n;
