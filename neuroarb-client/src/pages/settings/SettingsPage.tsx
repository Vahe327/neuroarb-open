import { useState, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import { useSettings, useUpdateSettings } from '@/lib/hooks/useSettings';
import { useSettingsStore } from '@/store/settingsStore';
import { Card } from '@/components/ui/Card';
import { Tabs } from '@/components/ui/Tabs';
import { Button } from '@/components/ui/Button';
import { Input } from '@/components/ui/Input';
import { Select } from '@/components/ui/Select';
import { Switch } from '@/components/ui/Switch';
import { Slider } from '@/components/ui/Slider';
import { Badge } from '@/components/ui/Badge';
import { chains, getChainsByCategory, chainCategoryLabels } from '@/config/chains';
import type { ChainCategory } from '@/config/chains';
import Decimal from 'decimal.js';
import { formatPercent, formatNumber } from '@/lib/utils/format';
import {
  Shield,
  Brain,
  Bell,
  Coins,
  Zap,
  AlertTriangle,
  Lock,
  Eye,
  EyeOff,
  Save,
  Plus,
  Trash2,
  Key,
  RefreshCw,
} from 'lucide-react';
import type { Chain, Settings } from '@/types';

function TradingSettings({ settings }: { settings: Settings }) {
  const { t } = useTranslation('settings');
  const { mutate: updateSettings, isPending } = useUpdateSettings();
  const { draft, updateDraft, resetDraft } = useSettingsStore();

  // Get values from store draft (persists across tab switches)
  // Financial values stored as strings; convert to number only for UI components
  const autoTrading = draft?.autoTrading ?? settings.autoTrading;
  const minSpread = draft?.minSpread ?? settings.minSpreadPercent;
  const maxSlippage = draft?.maxSlippage ?? settings.maxSlippagePercent;
  const gasMultiplier = draft?.gasMultiplier ?? settings.gasMultiplier;
  const minProfit = draft?.minProfit ?? '5';
  const minLiquidity = draft?.minLiquidity ?? '1000';

  const handleSave = () => {
    updateSettings(
      {
        trading: {
          mode: autoTrading ? 'auto' : 'alert',
          minSpreadPercent: minSpread,
          maxSlippagePercent: maxSlippage,
          baseAssets: {} as Record<Chain, string>,
          minLiquidityUsd: minLiquidity,
          minProfitUsd: minProfit,
          gasMultiplier: gasMultiplier,
        },
      },
      {
        onSuccess: () => {
          // Reset draft after successful save
          resetDraft(settings);
        },
      }
    );
  };

  return (
    <div className="space-y-6">
      {/* Auto Trading Toggle */}
      <div className="flex items-center justify-between p-4 rounded-xl bg-bg-tertiary border border-border">
        <div className="flex items-center gap-3">
          <div className="w-10 h-10 rounded-xl bg-accent-primary/15 flex items-center justify-center">
            <Zap className="h-5 w-5 text-accent-primary" />
          </div>
          <div>
            <p className="font-medium text-white">{t('trading.modes.auto')}</p>
            <p className="text-sm text-gray-500">{t('trading.modeDescriptions.auto')}</p>
          </div>
        </div>
        <Switch
          checked={autoTrading}
          onChange={(val) => updateDraft({ autoTrading: val })}
        />
      </div>

      {/* Min Spread */}
      <div className="space-y-3">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium text-gray-400">{t('trading.minSpread')}</label>
          <span className="text-sm font-mono text-accent-primary">{formatPercent(minSpread)}</span>
        </div>
        <Slider
          value={new Decimal(minSpread || '0.1').toNumber()}
          onChange={(val) => updateDraft({ minSpread: String(val) })}
          min={0.1}
          max={10}
          step={0.1}
          showValue={false}
        />
      </div>

      {/* Max Slippage */}
      <div className="space-y-3">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium text-gray-400">{t('trading.maxSlippage')}</label>
          <span className="text-sm font-mono text-warning">{formatPercent(maxSlippage)}</span>
        </div>
        <Slider
          value={new Decimal(maxSlippage || '0.1').toNumber()}
          onChange={(val) => updateDraft({ maxSlippage: String(val) })}
          min={0.1}
          max={90}
          step={0.5}
          showValue={false}
        />
      </div>

      {/* Gas Multiplier */}
      <div className="space-y-3">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium text-gray-400">{t('trading.gasMultiplier')}</label>
          <span className="text-sm font-mono text-white">{new Decimal(gasMultiplier || '1').toFixed(1)}x</span>
        </div>
        <Slider
          value={new Decimal(gasMultiplier || '1').toNumber()}
          onChange={(val) => updateDraft({ gasMultiplier: String(val) })}
          min={1}
          max={3}
          step={0.1}
          showValue={false}
        />
      </div>

      {/* Min Profit */}
      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium text-gray-400">{t('trading.minProfit')}</label>
          <span className="text-sm font-mono text-success">${minProfit}</span>
        </div>
        <Input
          type="number"
          value={minProfit}
          onChange={(e) => updateDraft({ minProfit: e.target.value })}
          leftIcon={<span className="text-gray-500">$</span>}
        />
        <p className="text-xs text-gray-500">{t('trading.minProfitDesc')}</p>
      </div>

      {/* Min Liquidity */}
      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium text-gray-400">{t('trading.minLiquidity')}</label>
          <span className="text-sm font-mono text-accent-primary">${formatNumber(minLiquidity)}</span>
        </div>
        <Input
          type="number"
          value={minLiquidity}
          onChange={(e) => updateDraft({ minLiquidity: e.target.value })}
          leftIcon={<span className="text-gray-500">$</span>}
        />
        <p className="text-xs text-gray-500">{t('trading.minLiquidityDesc')}</p>
      </div>

      {/* Submit */}
      <Button
        onClick={handleSave}
        isLoading={isPending}
        leftIcon={<Save className="h-4 w-4" />}
        className="w-full"
      >
        {t('save')}
      </Button>
    </div>
  );
}

function RiskSettings({ settings }: { settings: Settings }) {
  const { t } = useTranslation('settings');
  const { mutate: updateSettings, isPending } = useUpdateSettings();
  const { draft, updateDraft, resetDraft } = useSettingsStore();

  // Get values from store draft
  // Financial values stored as strings; convert to number only for UI components
  const maxPositionSize = draft?.maxPositionSize ?? settings.maxPositionSizeUsd;
  const maxDailyLoss = draft?.maxDailyLoss ?? settings.maxDailyLossUsd;
  const stopLossEnabled = draft?.stopLossEnabled ?? settings.stopLossEnabled;
  const stopLossPercent = draft?.stopLossPercent ?? settings.stopLossPercent;
  const takeProfitEnabled = draft?.takeProfitEnabled ?? settings.takeProfitEnabled;
  const takeProfitPercent = draft?.takeProfitPercent ?? settings.takeProfitPercent;

  const handleSave = () => {
    updateSettings(
      {
        risk: {
          maxTradeUsd: maxPositionSize,
          maxTradePercent: '10',
          dailyLossLimitUsd: maxDailyLoss,
          maxConsecutiveLosses: 3,
          cooldownAfterLossSeconds: 300,
          stopLossEnabled: stopLossEnabled,
          stopLossPercent: stopLossPercent,
          takeProfitEnabled: takeProfitEnabled,
          takeProfitPercent: takeProfitPercent,
        },
      },
      {
        onSuccess: () => {
          resetDraft(settings);
        },
      }
    );
  };

  return (
    <div className="space-y-6">
      {/* Warning Banner */}
      <div className="flex items-start gap-3 p-4 rounded-xl bg-warning/10 border border-warning/30">
        <AlertTriangle className="h-5 w-5 text-warning shrink-0 mt-0.5" />
        <div>
          <p className="font-medium text-warning">{t('risk.title')}</p>
          <p className="text-sm text-gray-400 mt-1">
            {t('risk.description')}
          </p>
        </div>
      </div>

      {/* Max Position Size */}
      <div className="space-y-2">
        <label className="text-sm font-medium text-gray-400">{t('risk.maxTradeUsd')}</label>
        <Input
          type="number"
          value={maxPositionSize}
          onChange={(e) => updateDraft({ maxPositionSize: e.target.value })}
          leftIcon={<span className="text-gray-500">$</span>}
        />
      </div>

      {/* Max Daily Loss */}
      <div className="space-y-2">
        <label className="text-sm font-medium text-gray-400">{t('risk.dailyLossLimit')}</label>
        <Input
          type="number"
          value={maxDailyLoss}
          onChange={(e) => updateDraft({ maxDailyLoss: e.target.value })}
          leftIcon={<span className="text-gray-500">$</span>}
        />
      </div>

      {/* Stop Loss */}
      <div className="p-4 rounded-xl bg-bg-tertiary border border-border space-y-4">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-3">
            <div className="w-8 h-8 rounded-lg bg-error/15 flex items-center justify-center">
              <Shield className="h-4 w-4 text-error" />
            </div>
            <div>
              <p className="font-medium text-white">{t('risk.stopLoss')}</p>
            </div>
          </div>
          <Switch checked={stopLossEnabled} onChange={(val) => updateDraft({ stopLossEnabled: val })} />
        </div>
        {stopLossEnabled && (
          <div className="space-y-2">
            <div className="flex items-center justify-between">
              <span className="text-sm text-gray-400">{t('risk.closeAt')}</span>
              <span className="text-sm font-mono text-error">-{formatPercent(stopLossPercent)}</span>
            </div>
            <Slider
              value={new Decimal(stopLossPercent || '1').toNumber()}
              onChange={(val) => updateDraft({ stopLossPercent: String(val) })}
              min={1}
              max={50}
              step={1}
              showValue={false}
            />
          </div>
        )}
      </div>

      {/* Take Profit */}
      <div className="p-4 rounded-xl bg-bg-tertiary border border-border space-y-4">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-3">
            <div className="w-8 h-8 rounded-lg bg-success/15 flex items-center justify-center">
              <Zap className="h-4 w-4 text-success" />
            </div>
            <div>
              <p className="font-medium text-white">{t('risk.takeProfit')}</p>
            </div>
          </div>
          <Switch checked={takeProfitEnabled} onChange={(val) => updateDraft({ takeProfitEnabled: val })} />
        </div>
        {takeProfitEnabled && (
          <div className="space-y-2">
            <div className="flex items-center justify-between">
              <span className="text-sm text-gray-400">{t('risk.closeAt')}</span>
              <span className="text-sm font-mono text-success">+{formatPercent(takeProfitPercent)}</span>
            </div>
            <Slider
              value={new Decimal(takeProfitPercent || '1').toNumber()}
              onChange={(val) => updateDraft({ takeProfitPercent: String(val) })}
              min={1}
              max={100}
              step={1}
              showValue={false}
            />
          </div>
        )}
      </div>

      {/* Submit */}
      <Button
        onClick={handleSave}
        isLoading={isPending}
        leftIcon={<Save className="h-4 w-4" />}
        className="w-full"
      >
        {t('save')}
      </Button>
    </div>
  );
}

function SecuritySettings() {
  const { t } = useTranslation('settings');
  const [showApiKey, setShowApiKey] = useState(false);
  const [isGenerating, setIsGenerating] = useState(false);

  const handleGenerateApiKey = async () => {
    setIsGenerating(true);
    await new Promise((resolve) => setTimeout(resolve, 1000));
    setIsGenerating(false);
  };

  return (
    <div className="space-y-6">
      {/* 2FA Section */}
      <div className="p-4 rounded-xl bg-bg-tertiary border border-border">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-3">
            <div className="w-10 h-10 rounded-xl bg-accent-secondary/15 flex items-center justify-center">
              <Lock className="h-5 w-5 text-accent-secondary" />
            </div>
            <div>
              <p className="font-medium text-white">{t('security.twoFa')}</p>
            </div>
          </div>
          <Badge variant="success">{t('security.active')}</Badge>
        </div>
      </div>

      {/* API Keys */}
      <div className="space-y-4">
        <div className="flex items-center justify-between">
          <h3 className="font-medium text-white">{t('sections.api')}</h3>
          <Button
            size="sm"
            leftIcon={<Plus className="h-4 w-4" />}
            onClick={handleGenerateApiKey}
            isLoading={isGenerating}
          >
            {t('security.createKey')}
          </Button>
        </div>

        <div className="p-4 rounded-xl bg-bg-tertiary border border-border space-y-3">
          <div className="flex items-center justify-between">
            <div className="flex items-center gap-2">
              <Key className="h-4 w-4 text-gray-500" />
              <span className="text-sm text-gray-400">{t('security.primaryApiKey')}</span>
            </div>
            <div className="flex items-center gap-2">
              <Badge variant="success" size="sm">Active</Badge>
              <button
                onClick={() => setShowApiKey(!showApiKey)}
                className="p-1 text-gray-500 hover:text-white transition-colors"
              >
                {showApiKey ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
              </button>
            </div>
          </div>
          <div className="flex items-center gap-2">
            <code className="flex-1 px-3 py-2 rounded-lg bg-bg-primary font-mono text-sm text-white">
              {showApiKey ? 'sk_live_xxxxxxxxxxxxxxxxxxxxxxxx' : '••••••••••••••••••••••••'}
            </code>
            <Button variant="ghost" size="sm" className="text-error hover:text-error">
              <Trash2 className="h-4 w-4" />
            </Button>
          </div>
        </div>
      </div>
    </div>
  );
}

function AISettingsPanel({ settings }: { settings: Settings }) {
  const { t } = useTranslation('settings');
  const { mutate: updateSettings, isPending } = useUpdateSettings();
  const { draft, updateDraft, resetDraft } = useSettingsStore();

  // Get values from store draft
  const aiEnabled = draft?.aiEnabled ?? settings.aiEnabled;
  const confidence = draft?.confidence ?? settings.aiConfidenceThreshold;
  const useMarketSentiment = draft?.useMarketSentiment ?? settings.useMarketSentiment;
  const usePricePredictor = draft?.usePricePredictor ?? settings.usePricePredictor;
  const useRiskAnalyzer = draft?.useRiskAnalyzer ?? settings.useRiskAnalyzer;
  const modelVersion = draft?.modelVersion ?? settings.aiModelVersion;

  const handleSave = () => {
    updateSettings(
      {
        ai: {
          mode: 'moderate',
          enableTriangular: true,
          allowNewTokens: useMarketSentiment,
          enabled: aiEnabled,
          confidenceThreshold: confidence,
          useMarketSentiment: useMarketSentiment,
          usePricePredictor: usePricePredictor,
          useRiskAnalyzer: useRiskAnalyzer,
          modelVersion: modelVersion,
        },
      },
      {
        onSuccess: () => {
          resetDraft(settings);
        },
      }
    );
  };

  return (
    <div className="space-y-6">
      {/* AI Toggle */}
      <div className="flex items-center justify-between p-4 rounded-xl bg-gradient-to-r from-accent-secondary/10 to-accent-primary/10 border border-accent-secondary/30">
        <div className="flex items-center gap-3">
          <div className="w-10 h-10 rounded-xl bg-accent-secondary/15 flex items-center justify-center">
            <Brain className="h-5 w-5 text-accent-secondary" />
          </div>
          <div>
            <p className="font-medium text-white">{t('ai.title')}</p>
          </div>
        </div>
        <Switch checked={aiEnabled} onChange={(val) => updateDraft({ aiEnabled: val })} />
      </div>

      {aiEnabled && (
        <>
          {/* Confidence Threshold */}
          <div className="space-y-3">
            <div className="flex items-center justify-between">
              <label className="text-sm font-medium text-gray-400">{t('ai.confidenceThreshold')}</label>
              <span className="text-sm font-mono text-accent-secondary">{confidence}%</span>
            </div>
            <Slider
              value={confidence}
              onChange={(val) => updateDraft({ confidence: val })}
              min={50}
              max={99}
              step={1}
              showValue={false}
            />
          </div>

          {/* AI Features */}
          <div className="space-y-3">
            <label className="text-sm font-medium text-gray-400">{t('ai.features')}</label>

            <div className="space-y-2">
              <div className="flex items-center justify-between p-3 rounded-lg bg-bg-tertiary">
                <div>
                  <p className="text-sm text-white">{t('ai.marketSentiment')}</p>
                </div>
                <Switch checked={useMarketSentiment} onChange={(val) => updateDraft({ useMarketSentiment: val })} />
              </div>
              <div className="flex items-center justify-between p-3 rounded-lg bg-bg-tertiary">
                <div>
                  <p className="text-sm text-white">{t('ai.pricePrediction')}</p>
                </div>
                <Switch checked={usePricePredictor} onChange={(val) => updateDraft({ usePricePredictor: val })} />
              </div>
              <div className="flex items-center justify-between p-3 rounded-lg bg-bg-tertiary">
                <div>
                  <p className="text-sm text-white">{t('ai.riskAnalysis')}</p>
                </div>
                <Switch checked={useRiskAnalyzer} onChange={(val) => updateDraft({ useRiskAnalyzer: val })} />
              </div>
            </div>
          </div>

          {/* Model Version */}
          <div className="space-y-2">
            <label className="text-sm font-medium text-gray-400">{t('ai.mode')}</label>
            <Select
              options={[
                { value: 'v2.0-stable', label: 'v2.0 Stable' },
                { value: 'v2.1-beta', label: 'v2.1 Beta' },
                { value: 'v1.9-legacy', label: 'v1.9 Legacy' },
              ]}
              value={modelVersion}
              onChange={(val) => updateDraft({ modelVersion: val })}
            />
          </div>
        </>
      )}

      {/* Submit */}
      <Button
        onClick={handleSave}
        isLoading={isPending}
        leftIcon={<Save className="h-4 w-4" />}
        className="w-full"
      >
        {t('save')}
      </Button>
    </div>
  );
}

function NotificationSettingsPanel({ settings }: { settings: Settings }) {
  const { t } = useTranslation('settings');
  const { mutate: updateSettings, isPending } = useUpdateSettings();
  const { draft, updateDraft, resetDraft } = useSettingsStore();

  // Get values from store draft
  const emailEnabled = draft?.emailEnabled ?? settings.emailNotifications;
  const telegramEnabled = draft?.telegramEnabled ?? settings.telegramNotifications;
  const telegramChatId = draft?.telegramChatId ?? settings.telegramChatId ?? '';
  const notifyOnTrade = draft?.notifyOnTrade ?? settings.notifyOnTrade;
  const notifyOnProfit = draft?.notifyOnProfit ?? settings.notifyOnProfit;
  const notifyOnLoss = draft?.notifyOnLoss ?? settings.notifyOnLoss;
  const notifyOnError = draft?.notifyOnError ?? settings.notifyOnError;
  const minProfit = draft?.minProfitToNotify ?? settings.minProfitToNotify;

  const handleSave = () => {
    updateSettings(
      {
        notifications: {
          telegramEnabled,
          telegramChatId,
          notifyOnTrade,
          notifyOnProfit,
          notifyOnLoss,
          notifyOnError,
          dailyReportTime: '09:00',
          emailEnabled: emailEnabled,
          minProfitToNotify: Number(minProfit) || 10,
        },
      },
      {
        onSuccess: () => {
          resetDraft(settings);
        },
      }
    );
  };

  return (
    <div className="space-y-6">
      {/* Email Notifications */}
      <div className="p-4 rounded-xl bg-bg-tertiary border border-border space-y-4">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-3">
            <div className="w-8 h-8 rounded-lg bg-accent-primary/15 flex items-center justify-center">
              <Bell className="h-4 w-4 text-accent-primary" />
            </div>
            <div>
              <p className="font-medium text-white">Email</p>
            </div>
          </div>
          <Switch checked={emailEnabled} onChange={(val) => updateDraft({ emailEnabled: val })} />
        </div>
      </div>

      {/* Telegram Notifications */}
      <div className="p-4 rounded-xl bg-bg-tertiary border border-border space-y-4">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-3">
            <div className="w-8 h-8 rounded-lg bg-blue-500/15 flex items-center justify-center">
              <svg className="h-4 w-4 text-blue-500" viewBox="0 0 24 24" fill="currentColor">
                <path d="M12 2C6.48 2 2 6.48 2 12s4.48 10 10 10 10-4.48 10-10S17.52 2 12 2zm4.64 6.8c-.15 1.58-.8 5.42-1.13 7.19-.14.75-.42 1-.68 1.03-.58.05-1.02-.38-1.58-.75-.88-.58-1.38-.94-2.23-1.5-.99-.65-.35-1.01.22-1.59.15-.15 2.71-2.48 2.76-2.69a.2.2 0 00-.05-.18c-.06-.05-.14-.03-.21-.02-.09.02-1.49.95-4.22 2.79-.4.27-.76.41-1.08.4-.36-.01-1.04-.2-1.55-.37-.63-.2-1.12-.31-1.08-.66.02-.18.27-.36.74-.55 2.92-1.27 4.86-2.11 5.83-2.51 2.78-1.16 3.35-1.36 3.73-1.36.08 0 .27.02.39.12.1.08.13.19.14.27-.01.06.01.24 0 .38z" />
              </svg>
            </div>
            <div>
              <p className="font-medium text-white">{t('notifications.telegram')}</p>
            </div>
          </div>
          <Switch checked={telegramEnabled} onChange={(val) => updateDraft({ telegramEnabled: val })} />
        </div>
        {telegramEnabled && (
          <Input
            placeholder={t('notifications.telegramChatIdPlaceholder')}
            value={telegramChatId}
            onChange={(e) => updateDraft({ telegramChatId: e.target.value })}
          />
        )}
      </div>

      {/* Notification Types */}
      <div className="space-y-3">
        <label className="text-sm font-medium text-gray-400">{t('notifications.title')}</label>
        <div className="space-y-2">
          <div className="flex items-center justify-between p-3 rounded-lg bg-bg-tertiary">
            <p className="text-sm text-white">{t('notifications.notifyOnTrade')}</p>
            <Switch checked={notifyOnTrade} onChange={(val) => updateDraft({ notifyOnTrade: val })} />
          </div>
          <div className="flex items-center justify-between p-3 rounded-lg bg-bg-tertiary">
            <p className="text-sm text-white">{t('notifications.notifyOnProfit')}</p>
            <Switch checked={notifyOnProfit} onChange={(val) => updateDraft({ notifyOnProfit: val })} />
          </div>
          <div className="flex items-center justify-between p-3 rounded-lg bg-bg-tertiary">
            <p className="text-sm text-white">{t('notifications.notifyOnLoss')}</p>
            <Switch checked={notifyOnLoss} onChange={(val) => updateDraft({ notifyOnLoss: val })} />
          </div>
          <div className="flex items-center justify-between p-3 rounded-lg bg-bg-tertiary">
            <p className="text-sm text-white">{t('notifications.notifyOnError')}</p>
            <Switch checked={notifyOnError} onChange={(val) => updateDraft({ notifyOnError: val })} />
          </div>
        </div>
      </div>

      {/* Min Profit to Notify */}
      <div className="space-y-2">
        <label className="text-sm font-medium text-gray-400">{t('notifications.minProfitToNotify')}</label>
        <Input
          type="number"
          leftIcon={<span className="text-gray-500">$</span>}
          value={minProfit}
          onChange={(e) => updateDraft({ minProfitToNotify: e.target.value })}
        />
      </div>

      {/* Submit */}
      <Button
        onClick={handleSave}
        isLoading={isPending}
        leftIcon={<Save className="h-4 w-4" />}
        className="w-full"
      >
        {t('save')}
      </Button>
    </div>
  );
}

function ChainSettings({ settings }: { settings: Settings }) {
  const { t } = useTranslation('settings');
  const { mutate: updateSettings, isPending } = useUpdateSettings();
  const { draft, updateDraft, resetDraft } = useSettingsStore();

  // Get enabled chains from store draft
  const enabledChains = draft?.enabledChains ?? settings.enabledChains;
  const chainsByCategory = getChainsByCategory();

  // Category display order
  const categoryOrder: ChainCategory[] = [
    'non_evm', 'major_l1', 'optimistic_rollups', 'op_stack', 'zk_rollups', 'other_l2',
  ];

  const handleToggleChain = (chain: Chain) => {
    const newChains = enabledChains.includes(chain)
      ? enabledChains.filter((c) => c !== chain)
      : [...enabledChains, chain];
    updateDraft({ enabledChains: newChains });
  };

  const handleToggleCategory = (category: ChainCategory) => {
    const categoryChains = chainsByCategory[category].map(c => c.id);
    const allEnabled = categoryChains.every(c => enabledChains.includes(c));

    let newChains: Chain[];
    if (allEnabled) {
      // Disable all in category
      newChains = enabledChains.filter(c => !categoryChains.includes(c));
    } else {
      // Enable all in category
      const toAdd = categoryChains.filter(c => !enabledChains.includes(c));
      newChains = [...enabledChains, ...toAdd];
    }
    updateDraft({ enabledChains: newChains });
  };

  const handleSave = () => {
    // Build baseAssets from enabled chains
    const baseAssets: Record<string, string> = {};
    enabledChains.forEach((chain) => {
      const cfg = chains[chain];
      if (cfg?.nativeToken === 'ETH' || chain === 'solana') {
        baseAssets[chain] = 'USDC';
      } else {
        baseAssets[chain] = 'USDT';
      }
    });

    updateSettings(
      {
        trading: {
          mode: draft?.autoTrading ? 'auto' : 'alert',
          baseAssets: baseAssets as Partial<Record<Chain, string>>,
          minSpreadPercent: draft?.minSpread ?? settings.minSpreadPercent,
          minLiquidityUsd: draft?.minLiquidity ?? '1000',
          maxSlippagePercent: draft?.maxSlippage ?? settings.maxSlippagePercent,
          minProfitUsd: draft?.minProfit ?? '5',
          gasMultiplier: draft?.gasMultiplier ?? settings.gasMultiplier,
        },
      },
      {
        onSuccess: () => {
          resetDraft(settings);
        },
      }
    );
  };

  const hasChanges = JSON.stringify([...enabledChains].sort()) !== JSON.stringify([...settings.enabledChains].sort());

  const enabledCount = enabledChains.length;
  const totalCount = Object.keys(chains).length;

  return (
    <div className="space-y-6">
      {/* Summary */}
      <div className="flex items-center justify-between px-1">
        <span className="text-sm text-gray-400">
          {enabledCount} / {totalCount} chains enabled
        </span>
        <span className="text-xs text-gray-500">
          {enabledChains.filter(c => chains[c]?.dexCount > 0).length} with active DEXes
        </span>
      </div>

      {/* Grouped chains */}
      {categoryOrder.map((category) => {
        const categoryChains = chainsByCategory[category];
        if (categoryChains.length === 0) return null;

        const allEnabled = categoryChains.every(c => enabledChains.includes(c.id));
        const someEnabled = categoryChains.some(c => enabledChains.includes(c.id));
        const categoryDexCount = categoryChains.reduce((sum, c) => sum + c.dexCount, 0);

        return (
          <div key={category} className="space-y-2">
            {/* Category header */}
            <div className="flex items-center justify-between px-1">
              <button
                onClick={() => handleToggleCategory(category)}
                className="flex items-center gap-2 text-sm font-medium text-gray-300 hover:text-white transition-colors"
              >
                <div
                  className={`w-4 h-4 rounded border flex items-center justify-center transition-colors ${
                    allEnabled
                      ? 'border-accent-primary bg-accent-primary'
                      : someEnabled
                        ? 'border-accent-primary/50 bg-accent-primary/30'
                        : 'border-gray-600'
                  }`}
                >
                  {(allEnabled || someEnabled) && (
                    <svg className="w-2.5 h-2.5 text-white" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                      <path strokeLinecap="round" strokeLinejoin="round" strokeWidth={3}
                        d={allEnabled ? 'M5 13l4 4L19 7' : 'M5 12h14'} />
                    </svg>
                  )}
                </div>
                {chainCategoryLabels[category]}
              </button>
              <span className="text-xs text-gray-500">
                {categoryChains.length} chains, {categoryDexCount} DEXes
              </span>
            </div>

            {/* Chain cards in category */}
            <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-2">
              {categoryChains.map((config) => {
                const isEnabled = enabledChains.includes(config.id);
                const hasDex = config.dexCount > 0;

                return (
                  <button
                    key={config.id}
                    onClick={() => handleToggleChain(config.id)}
                    className={`p-3 rounded-xl border transition-all duration-200 text-left ${
                      isEnabled
                        ? 'border-accent-primary/50 bg-accent-primary/10'
                        : 'border-border bg-bg-tertiary hover:border-border-hover'
                    }`}
                  >
                    <div className="flex items-center gap-3">
                      <div
                        className="w-8 h-8 rounded-lg flex items-center justify-center flex-shrink-0"
                        style={{ backgroundColor: `${config.color}20` }}
                      >
                        <img
                          src={config.icon}
                          alt={config.name}
                          className="w-5 h-5"
                          onError={(e) => {
                            const el = e.target as HTMLImageElement;
                            el.style.display = 'none';
                          }}
                        />
                      </div>
                      <div className="flex-1 min-w-0">
                        <div className="flex items-center gap-1.5">
                          <p className="font-medium text-white text-sm truncate">{config.name}</p>
                          {hasDex && (
                            <span className="text-[10px] px-1.5 py-0.5 rounded bg-green-500/20 text-green-400 flex-shrink-0">
                              {config.dexCount} DEX
                            </span>
                          )}
                        </div>
                        <p className="text-xs text-gray-500">{config.nativeToken}</p>
                      </div>
                      <div
                        className={`w-4 h-4 rounded-full border-2 flex items-center justify-center transition-colors flex-shrink-0 ${
                          isEnabled ? 'border-accent-primary bg-accent-primary' : 'border-gray-600'
                        }`}
                      >
                        {isEnabled && (
                          <svg className="w-2.5 h-2.5 text-white" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                            <path strokeLinecap="round" strokeLinejoin="round" strokeWidth={3} d="M5 13l4 4L19 7" />
                          </svg>
                        )}
                      </div>
                    </div>
                  </button>
                );
              })}
            </div>
          </div>
        );
      })}

      <Button
        onClick={handleSave}
        disabled={!hasChanges}
        isLoading={isPending}
        leftIcon={<Save className="h-4 w-4" />}
        className="w-full"
      >
        {t('save')}
      </Button>
    </div>
  );
}

export function SettingsPage() {
  const { t } = useTranslation('settings');
  const { settings, isLoading, isUsingDefaults } = useSettings();
  const { initFromSettings, draft } = useSettingsStore();

  // Initialize store with settings when they load
  useEffect(() => {
    if (settings && !draft) {
      initFromSettings(settings);
    }
  }, [settings, draft, initFromSettings]);

  const tabs = [
    {
      key: 'trading',
      label: t('sections.trading'),
      icon: <Zap className="h-4 w-4" />,
      content: <TradingSettings settings={settings} />,
    },
    {
      key: 'risk',
      label: t('sections.risk'),
      icon: <Shield className="h-4 w-4" />,
      content: <RiskSettings settings={settings} />,
    },
    {
      key: 'security',
      label: t('sections.security'),
      icon: <Lock className="h-4 w-4" />,
      content: <SecuritySettings />,
    },
    {
      key: 'ai',
      label: t('sections.ai'),
      icon: <Brain className="h-4 w-4" />,
      content: <AISettingsPanel settings={settings} />,
    },
    {
      key: 'notifications',
      label: t('sections.notifications'),
      icon: <Bell className="h-4 w-4" />,
      content: <NotificationSettingsPanel settings={settings} />,
    },
    {
      key: 'chains',
      label: t('sections.tokens'),
      icon: <Coins className="h-4 w-4" />,
      content: <ChainSettings settings={settings} />,
    },
  ];

  return (
    <div className="space-y-6">
      {/* Header */}
      <div>
        <h1 className="text-xl sm:text-2xl font-bold text-white flex items-center gap-2">
          {t('title')}
          {isLoading && <RefreshCw className="h-4 w-4 text-gray-500 animate-spin" />}
        </h1>
        <p className="text-gray-500 mt-1">{t('subtitle')}</p>
      </div>

      {isUsingDefaults && (
        <div className="flex items-start gap-3 p-4 rounded-xl bg-warning/10 border border-warning/30">
          <AlertTriangle className="h-5 w-5 text-warning shrink-0 mt-0.5" />
          <div>
            <p className="font-medium text-warning">{t('usingDefaults')}</p>
            <p className="text-sm text-gray-400 mt-1">
              {t('usingDefaultsDesc')}
            </p>
          </div>
        </div>
      )}

      <Card className="p-6">
        <Tabs items={tabs} />
      </Card>
    </div>
  );
}
