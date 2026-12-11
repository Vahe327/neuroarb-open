import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import { cn } from '@/lib/utils/cn';
import { useBrainStatus, useDecisions, useMLStats, useMLChains, useMLRecommendations } from '@/lib/hooks/useBrain';
import { useUpdateTradingSettings } from '@/lib/hooks';
import { useBrainStore } from '@/store/brainStore';
import { useTradeStore } from '@/store/tradeStore';
import { useMonitorStore } from '@/store/monitorStore';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Badge } from '@/components/ui/Badge';
import { formatCurrency, formatPercent, formatNumber } from '@/lib/utils/format';
import {
  Brain,
  Activity,
  Zap,
  TrendingUp,
  TrendingDown,
  RefreshCw,
  Clock,
  Target,
  Sparkles,
  Network,
  GitBranch,
  Gauge,
  Cpu,
  Database,
  BarChart3,
  Shield,
  Timer,
  Wifi,
  WifiOff,
  Lightbulb,
  AlertTriangle,
  Power,
  AlertCircle,
  Search,
  CheckCircle2,
  XCircle,
} from 'lucide-react';
import type { MaturityStage, BrainMLModel, BrainStatus, TradingMode } from '@/types';

// Maturity stage configuration with icon mappings
const maturityIcons: Record<MaturityStage, typeof Brain> = {
  embryo: Sparkles,
  infant: Brain,
  child: Brain,
  teen: Zap,
  adult: Target,
  master: Sparkles,
};

const maturityColors: Record<MaturityStage, string> = {
  embryo: '#9CA3AF',
  infant: '#60A5FA',
  child: '#34D399',
  teen: '#FBBF24',
  adult: '#F472B6',
  master: '#A78BFA',
};

// ML model icon colors
const modelColors: Record<string, string> = {
  chain_evaluator: '#60A5FA',
  phantom_detector: '#F87171',
  profit_predictor: '#34D399',
  risk_assessor: '#FBBF24',
  timing_model: '#A78BFA',
  signal_filter: '#F472B6',
  slippage_predictor: '#FB923C',
  pool_health: '#22D3EE',
  timing_predictor: '#818CF8',
  profit_estimator: '#4ADE80',
  gas_optimizer: '#FACC15',
  route_encoder: '#E879F9',
  bot_detector: '#EF4444',
  mev_detector: '#DC2626',
};

const modelIcons: Record<string, typeof Activity> = {
  chain_evaluator: BarChart3,
  phantom_detector: Shield,
  profit_predictor: TrendingUp,
  risk_assessor: AlertTriangle,
  timing_model: Timer,
  signal_filter: Target,
  slippage_predictor: Gauge,
  pool_health: Activity,
  timing_predictor: Clock,
  profit_estimator: TrendingUp,
  gas_optimizer: Zap,
  route_encoder: GitBranch,
  bot_detector: Shield,
  mev_detector: AlertTriangle,
};

function MaturityBadge({ stage }: { stage: MaturityStage }) {
  const { t } = useTranslation('brain');
  const Icon = maturityIcons[stage] || maturityIcons.embryo;
  const color = maturityColors[stage] || maturityColors.embryo;

  const labels: Record<MaturityStage, { label: string; description: string }> = {
    embryo: { label: t('maturity.embryo'), description: t('maturity.embryoDesc') },
    infant: { label: t('maturity.infant'), description: t('maturity.infantDesc') },
    child: { label: t('maturity.child'), description: t('maturity.childDesc') },
    teen: { label: t('maturity.teen'), description: t('maturity.teenDesc') },
    adult: { label: t('maturity.adult'), description: t('maturity.adultDesc') },
    master: { label: t('maturity.master'), description: t('maturity.masterDesc') },
  };

  const config = labels[stage] || labels.embryo;

  return (
    <div className="flex items-center gap-2">
      <div
        className="w-10 h-10 rounded-lg flex items-center justify-center"
        style={{ backgroundColor: `${color}20`, color }}
      >
        <Icon className="h-5 w-5" />
      </div>
      <div>
        <Badge
          variant="default"
          style={{ backgroundColor: `${color}20`, color, borderColor: color }}
        >
          {config.label}
        </Badge>
        <p className="text-xs text-gray-500 mt-0.5">{config.description}</p>
      </div>
    </div>
  );
}

function StatCard({
  icon: Icon,
  label,
  value,
  subValue,
  color = '#00D4FF',
  trend,
}: {
  icon: typeof Activity;
  label: string;
  value: string | number;
  subValue?: string;
  color?: string;
  trend?: 'up' | 'down' | 'neutral';
}) {
  return (
    <Card padding="sm" className="flex items-center gap-3 min-w-0">
      <div
        className="w-10 h-10 rounded-lg flex items-center justify-center shrink-0"
        style={{ backgroundColor: `${color}15`, color }}
      >
        <Icon className="h-5 w-5" />
      </div>
      <div className="flex-1 min-w-0">
        <p className="text-xs text-gray-500 truncate">{label}</p>
        <div className="flex items-center gap-2">
          <p className="text-base sm:text-lg font-bold text-white truncate">{value}</p>
          {trend === 'up' && <TrendingUp className="h-4 w-4 text-success shrink-0" />}
          {trend === 'down' && <TrendingDown className="h-4 w-4 text-error shrink-0" />}
        </div>
        {subValue && <p className="text-[10px] sm:text-xs text-gray-500 truncate">{subValue}</p>}
      </div>
    </Card>
  );
}

function HealthBar({ value, max = 100, label, color }: { value: number; max?: number; label: string; color: string }) {
  const percentage = Math.min((value / max) * 100, 100);

  return (
    <div className="space-y-1">
      <div className="flex justify-between text-xs">
        <span className="text-gray-500">{label}</span>
        <span className="text-white font-medium">{formatNumber(value)}</span>
      </div>
      <div className="h-2 bg-bg-tertiary rounded-full overflow-hidden">
        <div
          className="h-full rounded-full transition-all duration-500"
          style={{ width: `${percentage}%`, backgroundColor: color }}
        />
      </div>
    </div>
  );
}

function BrainVisualization({ stage, isRunning }: { stage: MaturityStage; isRunning: boolean }) {
  const color = maturityColors[stage] || maturityColors.embryo;

  return (
    <div className="relative w-36 h-36 sm:w-48 sm:h-48 mx-auto">
      {/* Pulsing background */}
      <div
        className={cn(
          'absolute inset-0 rounded-full transition-all duration-1000',
          isRunning && 'animate-pulse'
        )}
        style={{ backgroundColor: `${color}10` }}
      />

      {/* Animated rings */}
      <div
        className={cn(
          'absolute inset-4 rounded-full border-2 transition-all duration-500',
          isRunning ? 'opacity-100' : 'opacity-30'
        )}
        style={{ borderColor: `${color}40` }}
      />
      <div
        className={cn(
          'absolute inset-8 rounded-full border-2 transition-all duration-500',
          isRunning ? 'opacity-100' : 'opacity-30'
        )}
        style={{ borderColor: `${color}60` }}
      />

      {/* Center icon */}
      <div
        className="absolute inset-12 rounded-full flex items-center justify-center"
        style={{ backgroundColor: `${color}20` }}
      >
        <Brain
          className={cn('h-12 w-12 transition-all duration-500', isRunning && 'animate-pulse')}
          style={{ color }}
        />
      </div>

      {/* Status indicator */}
      <div
        className={cn(
          'absolute bottom-2 right-2 w-4 h-4 rounded-full',
          isRunning ? 'bg-success animate-pulse' : 'bg-gray-500'
        )}
      />
    </div>
  );
}

function MLModelCard({ model }: { model: BrainMLModel }) {
  const { t } = useTranslation('brain');
  const color = modelColors[model.name] || '#00D4FF';
  const Icon = modelIcons[model.name] || Cpu;
  const displayName = t(`ml.modelNames.${model.name}`, model.name);

  return (
    <div className="p-3 bg-bg-tertiary rounded-lg space-y-2">
      <div className="flex items-center gap-2">
        <div
          className="w-8 h-8 rounded flex items-center justify-center shrink-0"
          style={{ backgroundColor: `${color}15`, color }}
        >
          <Icon className="h-4 w-4" />
        </div>
        <div className="flex-1 min-w-0">
          <p className="text-sm font-medium text-white truncate">{displayName}</p>
          <p className="text-[10px] text-gray-500 truncate">{model.type} | {formatNumber(model.parameters)} {t('ml.parameters')}</p>
        </div>
      </div>
      <div className="grid grid-cols-2 gap-x-2 gap-y-1 text-xs">
        <div className="truncate">
          <span className="text-gray-500">{t('ml.accuracy')}: </span>
          <span className="text-white font-medium">
            {model.accuracy && parseFloat(model.accuracy) > 0.001 ? formatPercent(parseFloat(model.accuracy) * 100) : 'N/A'}
          </span>
        </div>
        <div className="truncate">
          <span className="text-gray-500">{t('ml.loss')}: </span>
          <span className="text-white font-medium">
            {model.loss !== '0' && model.loss !== '' ? parseFloat(model.loss).toFixed(4) : 'N/A'}
          </span>
        </div>
        <div className="truncate">
          <span className="text-gray-500">{t('ml.trained')}: </span>
          <span className="text-success font-medium">{formatNumber(model.trainCount)}</span>
        </div>
        <div className="truncate">
          <span className="text-gray-500">{t('ml.predicted')}: </span>
          <span className="text-accent-primary font-medium">{formatNumber(model.predictCount)}</span>
        </div>
      </div>
    </div>
  );
}

// Default brain status shown while loading
const defaultBrainStatus = {
  isRunning: false,
  maturityStage: 'embryo' as MaturityStage,
  ageHours: 0,
  birthTime: '',
  simulationOnly: true,
  autoTradeEnabled: false,
  totalNodes: 0,
  activeNodes: 0,
  healthyNodes: 0,
  dyingNodes: 0,
  totalConnections: 0,
  totalTrades: 0,
  successfulTrades: 0,
  failedTrades: 0,
  successRate: 0,
  totalProfit: '0',
  totalLoss: '0',
  netProfit: '0',
  simulationCount: 0,
  simProfitIfReal: '0',
  maxTradeUsd: '0',
  maturityDescription: 'Loading...',
  lastUpdate: new Date().toISOString(),
};

function formatUptime(uptimeSec: string): string {
  const sec = parseInt(uptimeSec, 10);
  if (isNaN(sec) || sec <= 0) return '0s';
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = sec % 60;
  if (h > 0) return `${h}h ${m}m`;
  if (m > 0) return `${m}m ${s}s`;
  return `${s}s`;
}

// Trading Mode Control Component
const modeConfig: Record<TradingMode, { label: string; borderColor: string; dotColor: string; bgColor: string }> = {
  dry_run: { label: 'mode.testMode', borderColor: 'border-yellow-500', dotColor: 'bg-yellow-400', bgColor: 'bg-yellow-500/10' },
  auto:    { label: 'mode.autoMode', borderColor: 'border-red-500', dotColor: 'bg-red-500', bgColor: 'bg-red-500/10' },
  alert:   { label: 'mode.alertMode', borderColor: 'border-blue-500', dotColor: 'bg-blue-400', bgColor: 'bg-blue-500/10' },
};


function TradingModeControl({ status, t }: { status: BrainStatus; t: (key: string) => string }) {
  const [showConfirm, setShowConfirm] = useState(false);
  const [pendingMode, setPendingMode] = useState<TradingMode | null>(null);
  const { mutate, isPending } = useUpdateTradingSettings();
  const executionLoopStats = useTradeStore((s) => s.executionLoopStats);

  // Real-time mode from WS, fallback to brain status fields
  const currentMode: TradingMode = executionLoopStats?.trading_mode
    ?? (status.autoTradeEnabled ? 'auto' : status.simulationOnly ? 'dry_run' : 'alert');

  const cfg = modeConfig[currentMode];

  const handleModeSwitch = (nextMode: TradingMode) => {
    if (nextMode === currentMode || isPending) return;
    if (nextMode === 'auto') {
      setPendingMode(nextMode);
      setShowConfirm(true);
    } else {
      mutate({ mode: nextMode });
    }
  };

  const confirmAuto = () => {
    if (pendingMode) {
      mutate({ mode: pendingMode });
    }
    setShowConfirm(false);
    setPendingMode(null);
  };

  const cancelConfirm = () => {
    setShowConfirm(false);
    setPendingMode(null);
  };


  return (
    <>
      <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
        {/* Current Mode Badge */}
        <Card padding="sm" className={cn('flex items-center gap-3 border-2', cfg.borderColor, cfg.bgColor)}>
          <div className="relative">
            <div className={cn('w-4 h-4 rounded-full', cfg.dotColor)} />
            {currentMode === 'auto' && (
              <div className={cn('absolute inset-0 w-4 h-4 rounded-full animate-ping', cfg.dotColor, 'opacity-50')} />
            )}
          </div>
          <div className="flex-1">
            <p className="text-sm font-bold text-white">{t(cfg.label)}</p>
            <p className="text-xs text-gray-400">
              {currentMode === 'auto' && t('mode.realTradesEnabled')}
              {currentMode === 'dry_run' && t('mode.noRealTrades')}
              {currentMode === 'alert' && t('mode.requiresApproval')}
            </p>
          </div>
        </Card>

        {/* Mode Buttons */}
        <Card padding="sm" className="flex flex-col sm:flex-row items-stretch sm:items-center gap-2">
          <div className="flex items-center gap-2 sm:contents">
            <Power className={cn('w-5 h-5 shrink-0', isPending ? 'text-gray-600 animate-spin' : 'text-gray-400')} />
            <span className="text-xs text-gray-400 sm:hidden">{t('mode.lastUpdate')}</span>
          </div>
          <div className="flex gap-2">
            <button
              onClick={() => handleModeSwitch('dry_run')}
              disabled={isPending || currentMode === 'dry_run'}
              className={cn(
                'flex-1 px-2 py-1.5 rounded-lg text-xs font-medium transition-colors border',
                currentMode === 'dry_run'
                  ? 'border-yellow-500 bg-yellow-500/20 text-yellow-300'
                  : 'border-border text-gray-400 hover:border-yellow-500 hover:text-yellow-300',
                isPending && 'opacity-50 cursor-not-allowed'
              )}
            >
              {t('mode.testMode')}
            </button>
            <button
              onClick={() => handleModeSwitch('alert')}
              disabled={isPending || currentMode === 'alert'}
              className={cn(
                'flex-1 px-2 py-1.5 rounded-lg text-xs font-medium transition-colors border',
                currentMode === 'alert'
                  ? 'border-blue-500 bg-blue-500/20 text-blue-300'
                  : 'border-border text-gray-400 hover:border-blue-500 hover:text-blue-300',
                isPending && 'opacity-50 cursor-not-allowed'
              )}
            >
              {t('mode.alertMode')}
            </button>
            <button
              onClick={() => handleModeSwitch('auto')}
              disabled={isPending || currentMode === 'auto'}
              className={cn(
                'flex-1 px-2 py-1.5 rounded-lg text-xs font-medium transition-colors border',
                currentMode === 'auto'
                  ? 'border-red-500 bg-red-500/20 text-red-300'
                  : 'border-border text-gray-400 hover:border-red-500 hover:text-red-300',
                isPending && 'opacity-50 cursor-not-allowed'
              )}
            >
              {t('mode.autoMode')}
            </button>
          </div>
        </Card>

        {/* Last Update */}
        <Card padding="sm" className="flex items-center gap-3">
          <Clock className="w-5 h-5 text-gray-500" />
          <div>
            <p className="text-sm font-medium text-white">{t('mode.lastUpdate')}</p>
            <p className="text-xs text-gray-500">
              {new Date(status.lastUpdate).toLocaleString()}
            </p>
          </div>
        </Card>
      </div>

      {/* Confirmation Modal for Auto Mode */}
      {showConfirm && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-sm">
          <div className="bg-bg-secondary border border-border rounded-xl p-6 max-w-md w-full mx-4 shadow-2xl">
            <div className="flex items-center gap-3 mb-4">
              <div className="p-2 rounded-full bg-red-500/20">
                <AlertCircle className="w-6 h-6 text-red-400" />
              </div>
              <h3 className="text-lg font-bold text-white">{t('mode.confirmTitle')}</h3>
            </div>
            <p className="text-sm text-gray-400 mb-6 leading-relaxed">
              {t('mode.confirmDescription')}
            </p>
            <div className="flex gap-3 justify-end">
              <button
                onClick={cancelConfirm}
                className="px-4 py-2 rounded-lg text-sm font-medium text-gray-300 bg-bg-tertiary border border-border hover:bg-bg-primary transition-colors"
              >
                {t('mode.cancel')}
              </button>
              <button
                onClick={confirmAuto}
                disabled={isPending}
                className={cn(
                  'px-4 py-2 rounded-lg text-sm font-bold transition-colors',
                  'bg-red-600 text-white hover:bg-red-500',
                  isPending && 'opacity-50 cursor-not-allowed'
                )}
              >
                {isPending ? '...' : t('mode.confirmEnable')}
              </button>
            </div>
          </div>
        </div>
      )}
    </>
  );
}

/** Trading Performance card — merges Brain stats with per-chain monitor data */
function TradingPerformanceCard({ status, t }: { status: BrainStatus; t: (key: string) => string }) {
  const monitorData = useMonitorStore((s) => s.data);
  const chains = monitorData?.chains ? Object.entries(monitorData.chains) : [];

  // Aggregate across all chains from execution_monitor
  const monitorTotals = chains.reduce(
    (acc, [, s]) => ({
      found: acc.found + (s.total_opps_found || 0),
      executed: acc.executed + (s.total_executed || 0),
      reverts: acc.reverts + (s.total_reverts || 0),
    }),
    { found: 0, executed: 0, reverts: 0 },
  );

  const totalExecuted = monitorTotals.executed || status.totalTrades;
  const totalSuccess = (monitorTotals.executed - monitorTotals.reverts) || status.successfulTrades;
  const totalFailed = monitorTotals.reverts || status.failedTrades;
  const successRate = totalExecuted > 0 ? (totalSuccess / totalExecuted) : status.successRate;

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2">
          <TrendingUp className="h-5 w-5 text-success" />
          {t('trading.title')}
        </CardTitle>
      </CardHeader>
      <div className="px-4 pb-4 space-y-3 text-sm">
        <div className="flex justify-between items-center gap-2">
          <span className="text-gray-500 truncate">{t('trading.successRate')}</span>
          <span className={cn(
            'text-base sm:text-lg font-bold shrink-0',
            successRate >= 0.7 ? 'text-success' : successRate >= 0.5 ? 'text-warning' : 'text-error'
          )}>
            {formatPercent(successRate * 100)}
          </span>
        </div>
        <div className="flex justify-between gap-2">
          <span className="text-gray-500 truncate">Opportunities found</span>
          <span className="text-accent-primary font-medium shrink-0">{formatNumber(monitorTotals.found)}</span>
        </div>
        <div className="flex justify-between gap-2">
          <span className="text-gray-500 truncate">{t('trading.totalTrades')}</span>
          <span className="text-white shrink-0">{formatNumber(totalExecuted)}</span>
        </div>
        <div className="flex justify-between gap-2">
          <span className="text-gray-500 truncate">{t('trading.successful')}</span>
          <span className="text-success shrink-0">{formatNumber(totalSuccess)}</span>
        </div>
        <div className="flex justify-between gap-2">
          <span className="text-gray-500 truncate">{t('trading.failed')}</span>
          <span className="text-error shrink-0">{formatNumber(totalFailed)}</span>
        </div>

        {/* Per-chain breakdown */}
        {chains.length > 0 && (
          <div className="pt-2 border-t border-border/50 space-y-1.5">
            {chains.map(([chain, s]) => {
              const color = chainColors[chain] || '#00D4FF';
              return (
                <div key={chain} className="flex items-center justify-between gap-2 text-xs">
                  <div className="flex items-center gap-1.5">
                    <div className="w-2 h-2 rounded-full" style={{ backgroundColor: color }} />
                    <span className="text-gray-400 uppercase">{chain}</span>
                  </div>
                  <div className="flex gap-3">
                    <span className="text-accent-primary">{s.total_opps_found || 0} found</span>
                    <span className="text-success">{s.total_executed || 0} exec.</span>
                    <span className="text-error">{s.total_reverts || 0} rev.</span>
                  </div>
                </div>
              );
            })}
          </div>
        )}

        <div className="pt-2 border-t border-border/50">
          <div className="flex justify-between gap-2">
            <span className="text-gray-500 truncate">{t('trading.netProfit')}</span>
            <span className={cn(
              'font-bold shrink-0',
              new Decimal(status.netProfit || '0').isPositive() ? 'text-success' : 'text-error'
            )}>
              {formatCurrency(status.netProfit)}
            </span>
          </div>
        </div>
      </div>
    </Card>
  );
}

const chainColors: Record<string, string> = {
  avalanche: '#E84142',
  sonic: '#A78BFA',
  bsc: '#F0B90B',
};

function ExecutionPipelineSection() {
  const monitorData = useMonitorStore((s) => s.data);
  const lastUpdate = useMonitorStore((s) => s.lastUpdate);

  if (!monitorData || !monitorData.chains || Object.keys(monitorData.chains).length === 0) {
    return null;
  }

  const chains = Object.entries(monitorData.chains);
  const totals = chains.reduce(
    (acc, [, stats]) => ({
      oppsFound: acc.oppsFound + (stats.total_opps_found || 0),
      executed: acc.executed + (stats.total_executed || 0),
      reverts: acc.reverts + (stats.total_reverts || 0),
      routes: acc.routes + (stats.routes_total || 0),
      pools: acc.pools + (stats.pools_active || 0),
    }),
    { oppsFound: 0, executed: 0, reverts: 0, routes: 0, pools: 0 },
  );

  const isRecent = lastUpdate > 0 && (Date.now() - lastUpdate) < 30_000;

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2">
          <Activity className="h-5 w-5 text-accent-primary" />
          Execution pipeline
          {isRecent && <span className="w-2 h-2 bg-success rounded-full animate-pulse" />}
        </CardTitle>
      </CardHeader>
      <div className="px-4 pb-4">
        {/* Summary totals */}
        <div className="grid grid-cols-2 sm:grid-cols-5 gap-3 mb-4">
          <div className="text-center p-2 bg-bg-tertiary rounded-lg">
            <p className="text-lg font-bold text-accent-primary">{formatNumber(totals.oppsFound)}</p>
            <p className="text-[10px] text-gray-500">Found</p>
          </div>
          <div className="text-center p-2 bg-bg-tertiary rounded-lg">
            <p className="text-lg font-bold text-success">{formatNumber(totals.executed)}</p>
            <p className="text-[10px] text-gray-500">Executed</p>
          </div>
          <div className="text-center p-2 bg-bg-tertiary rounded-lg">
            <p className="text-lg font-bold text-error">{formatNumber(totals.reverts)}</p>
            <p className="text-[10px] text-gray-500">Reverts</p>
          </div>
          <div className="text-center p-2 bg-bg-tertiary rounded-lg">
            <p className="text-lg font-bold text-white">{formatNumber(totals.routes)}</p>
            <p className="text-[10px] text-gray-500">Routes</p>
          </div>
          <div className="text-center p-2 bg-bg-tertiary rounded-lg">
            <p className="text-lg font-bold text-white">{formatNumber(totals.pools)}</p>
            <p className="text-[10px] text-gray-500">Pools</p>
          </div>
        </div>

        {/* Per-chain breakdown */}
        <div className="space-y-2">
          {chains.map(([chain, stats]) => {
            const color = chainColors[chain] || '#00D4FF';
            const successRate = stats.total_executed > 0
              ? ((stats.total_executed - stats.total_reverts) / stats.total_executed * 100)
              : 0;

            return (
              <div key={chain} className="p-3 bg-bg-tertiary rounded-lg">
                <div className="flex items-center justify-between mb-2">
                  <div className="flex items-center gap-2">
                    <div
                      className="w-3 h-3 rounded-full"
                      style={{ backgroundColor: color }}
                    />
                    <span className="text-sm font-bold text-white uppercase">{chain}</span>
                    {stats.enabled ? (
                      <Badge variant="success" size="sm">ON</Badge>
                    ) : (
                      <Badge variant="error" size="sm">OFF</Badge>
                    )}
                  </div>
                  <span className="text-xs text-gray-500">
                    Block #{formatNumber(stats.block_num)}
                  </span>
                </div>
                <div className="grid grid-cols-3 sm:grid-cols-6 gap-2 text-xs">
                  <div className="flex items-center gap-1">
                    <Search className="h-3 w-3 text-gray-500" />
                    <span className="text-gray-500">Found:</span>
                    <span className="text-accent-primary font-medium">{formatNumber(stats.total_opps_found)}</span>
                  </div>
                  <div className="flex items-center gap-1">
                    <CheckCircle2 className="h-3 w-3 text-success" />
                    <span className="text-gray-500">Exec.:</span>
                    <span className="text-success font-medium">{formatNumber(stats.total_executed)}</span>
                  </div>
                  <div className="flex items-center gap-1">
                    <XCircle className="h-3 w-3 text-error" />
                    <span className="text-gray-500">Rev.:</span>
                    <span className="text-error font-medium">{formatNumber(stats.total_reverts)}</span>
                  </div>
                  <div>
                    <span className="text-gray-500">Routes: </span>
                    <span className="text-white font-medium">{formatNumber(stats.routes_total)}</span>
                  </div>
                  <div>
                    <span className="text-gray-500">Pools: </span>
                    <span className="text-white font-medium">{formatNumber(stats.pools_active)}/{formatNumber(stats.pools_total)}</span>
                  </div>
                  <div>
                    <span className="text-gray-500">Success: </span>
                    <span className={cn(
                      'font-medium',
                      successRate >= 70 ? 'text-success' : successRate >= 50 ? 'text-warning' : 'text-error'
                    )}>
                      {successRate > 0 ? formatPercent(successRate) : 'N/A'}
                    </span>
                  </div>
                </div>
                {stats.scan_duration_ms > 0 && (
                  <div className="mt-1 text-[10px] text-gray-600">
                    Scan: {stats.scan_duration_ms}ms | Scans: {formatNumber(stats.total_scans)}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </div>
    </Card>
  );
}

export function BrainPage() {
  const { t } = useTranslation('brain');
  const { t: tc } = useTranslation('common');

  const { status: liveStatus, isLoading: statusLoading, isError: statusError, refetch: refetchStatus } = useBrainStatus();
  const { decisions } = useDecisions();

  // Brain status (WS primary, API fallback)
  const brainStatusWs = useBrainStore((s) => s.brainStatus);
  const lastWsUpdate = useBrainStore((s) => s.lastWsUpdate);
  const wsIsRecent = lastWsUpdate > 0 && (Date.now() - lastWsUpdate) < 30_000;

  // ML data (WS primary, API fallback)
  const mlStatsWs = useBrainStore((s) => s.mlStats);
  const lastMlUpdate = useBrainStore((s) => s.lastMlUpdate);
  const mlIsRecent = lastMlUpdate > 0 && (Date.now() - lastMlUpdate) < 30_000;

  const { stats: mlStatsApi } = useMLStats();
  const { chains: mlChains } = useMLChains();
  const { recommendations: mlRecs } = useMLRecommendations();

  // Prefer WS stats if recent
  const mlStats = mlIsRecent && mlStatsWs ? mlStatsWs : mlStatsApi ?? null;

  // Execution monitor data (all chains including Avalanche from Rust)
  const monitorData = useMonitorStore((s) => s.data);

  // Prefer WS brain status if recent, fallback to HTTP polling
  const status = (wsIsRecent && brainStatusWs ? brainStatusWs : liveStatus) || defaultBrainStatus;
  const isLoading = statusLoading;

  // Augment ML chains with chains from monitorStore that ML doesn't know about (e.g. Avalanche/Rust)
  const augmentedChains = (() => {
    const base = mlChains || [];
    const mlChainNames = new Set(base.map((c) => c.chain.toLowerCase()));
    const extra: typeof base = [];
    if (monitorData?.chains) {
      for (const [name, stats] of Object.entries(monitorData.chains)) {
        if (!mlChainNames.has(name.toLowerCase())) {
          const chainExec = stats.total_executed || 0;
          const chainReverts = stats.total_reverts || 0;
          const chainSuccess = chainExec > 0 ? ((chainExec - chainReverts) / chainExec) : 0;
          const chainSuccessful = Math.max(0, chainExec - chainReverts);
          extra.push({
            chain: name,
            qualityScore: String(chainSuccess),
            totalOpportunities: stats.total_opps_found || 0,
            realOpportunities: stats.total_opps_found || 0,
            phantomOpportunities: 0,
            totalTrades: chainExec,
            successfulTrades: chainSuccessful,
            successRate: String(chainSuccess),
            totalProfitUsd: '0',
            isEnabled: stats.enabled ?? true,
            disabledReason: '',
          });
        }
      }
    }
    return [...base, ...extra];
  })();

  // Calculate age string with proper i18n pluralization
  const getAgeString = (hours: number) => {
    if (hours < 24) {
      const h = Math.round(hours);
      return t('age.hours', { count: h });
    }
    const days = Math.floor(hours / 24);
    if (days < 7) {
      return t('age.days', { count: days });
    }
    if (days < 30) {
      const weeks = Math.floor(days / 7);
      return t('age.weeks', { count: weeks });
    }
    const months = Math.floor(days / 30);
    return t('age.months', { count: months });
  };

  return (
    <div className="space-y-6 min-w-0">
      {/* Error banner */}
      {statusError && (
        <div className="bg-error/10 border border-error/30 rounded-lg px-4 py-3 flex items-center justify-between">
          <p className="text-sm text-error">{t('unavailableDesc')}</p>
          <button
            onClick={() => refetchStatus()}
            className="text-sm text-error hover:text-white underline"
          >
            {tc('refresh')}
          </button>
        </div>
      )}

      {/* Header */}
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-xl sm:text-2xl font-bold text-white flex items-center gap-2">
            <Brain className="h-7 w-7 text-accent-primary" />
            {t('title')}
            {status.isRunning && (
              <span className="w-2 h-2 bg-success rounded-full animate-pulse" />
            )}
            {isLoading && (
              <RefreshCw className="h-4 w-4 text-gray-500 animate-spin" />
            )}
          </h1>
          <p className="text-xs sm:text-sm text-gray-500 mt-1">
            {t('subtitle')}
          </p>
        </div>
        <button
          onClick={() => refetchStatus()}
          className="p-2 rounded-lg hover:bg-white/5 transition-colors text-gray-400 hover:text-white"
        >
          <RefreshCw className="h-5 w-5" />
        </button>
      </div>

      {/* Main Status */}
      <div className="grid grid-cols-1 lg:grid-cols-3 gap-6">
        {/* Brain Visualization */}
        <Card className="flex flex-col items-center justify-center py-8">
          <BrainVisualization
            stage={status.maturityStage as MaturityStage}
            isRunning={status.isRunning}
          />
          <div className="mt-6 text-center">
            <MaturityBadge stage={status.maturityStage as MaturityStage} />
            <div className="flex items-center justify-center gap-2 mt-3 text-xs sm:text-sm text-gray-500">
              <Clock className="h-3.5 w-3.5 sm:h-4 sm:w-4" />
              {t('age.label')}: {getAgeString(status.ageHours)}
            </div>
          </div>
        </Card>

        {/* Core Stats */}
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2">
              <Activity className="h-5 w-5 text-accent-primary" />
              {t('stats.coreStatistics')}
            </CardTitle>
          </CardHeader>
          <div className="px-4 pb-4 space-y-4">
            <HealthBar
              value={status.healthyNodes}
              max={status.totalNodes || 1}
              label={t('stats.healthyNodes')}
              color="#34D399"
            />
            <HealthBar
              value={status.activeNodes}
              max={status.totalNodes || 1}
              label={t('stats.activeNodes')}
              color="#60A5FA"
            />
            <HealthBar
              value={status.dyingNodes}
              max={status.totalNodes || 1}
              label={t('stats.dyingNodes')}
              color="#F87171"
            />
            <div className="pt-2 border-t border-border/50">
              <div className="flex justify-between gap-2 text-sm">
                <span className="text-gray-500 truncate">{t('stats.totalConnections')}</span>
                <span className="text-white font-medium shrink-0">{formatNumber(status.totalConnections)}</span>
              </div>
            </div>
          </div>
        </Card>

        {/* Trading Performance — merged from Brain + Monitor (all chains) */}
        <TradingPerformanceCard status={status} t={t} />
      </div>

      {/* Stats Grid */}
      <div className="grid grid-cols-2 md:grid-cols-4 gap-4">
        <StatCard
          icon={Network}
          label={t('stats.totalNodes')}
          value={formatNumber(status.totalNodes)}
          color="#00D4FF"
        />
        <StatCard
          icon={GitBranch}
          label={t('stats.connections')}
          value={formatNumber(status.totalConnections)}
          color="#7B61FF"
        />
        <StatCard
          icon={Sparkles}
          label={t('stats.simulations')}
          value={formatNumber(status.simulationCount)}
          subValue={`${t('stats.wouldProfit')}: ${formatCurrency(status.simProfitIfReal)}`}
          color="#FBBF24"
        />
        <StatCard
          icon={Gauge}
          label={t('stats.maxTrade')}
          value={formatCurrency(status.maxTradeUsd)}
          subValue={status.maturityDescription}
          color="#F472B6"
        />
      </div>

      {/* Trading Mode Control */}
      <TradingModeControl status={status} t={t} />

      {/* EXECUTION PIPELINE PER CHAIN*/}
      <ExecutionPipelineSection />

      {/* Decision Stats (if available) */}
      {decisions && (
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2">
              <Target className="h-5 w-5 text-accent-secondary" />
              {t('decisions.title')}
            </CardTitle>
          </CardHeader>
          <div className="px-4 pb-4">
            <div className="grid grid-cols-2 md:grid-cols-4 gap-3 sm:gap-4">
              <div className="text-center p-2 sm:p-3 bg-bg-tertiary rounded-lg">
                <p className="text-base sm:text-2xl font-bold text-white">
                  {formatNumber(decisions.totalDecisions || 0)}
                </p>
                <p className="text-[10px] sm:text-xs text-gray-500 truncate">{t('decisions.totalDecisions')}</p>
              </div>
              <div className="text-center p-2 sm:p-3 bg-bg-tertiary rounded-lg">
                <p className="text-base sm:text-2xl font-bold text-success">
                  {formatNumber(decisions.executeDecisions || 0)}
                </p>
                <p className="text-[10px] sm:text-xs text-gray-500 truncate">{t('decisions.execute')}</p>
              </div>
              <div className="text-center p-2 sm:p-3 bg-bg-tertiary rounded-lg">
                <p className="text-base sm:text-2xl font-bold text-warning">
                  {formatNumber(decisions.skipDecisions || 0)}
                </p>
                <p className="text-[10px] sm:text-xs text-gray-500 truncate">{t('decisions.skip')}</p>
              </div>
              <div className="text-center p-2 sm:p-3 bg-bg-tertiary rounded-lg">
                <p className="text-base sm:text-2xl font-bold text-accent-primary">
                  {formatPercent((decisions.avgConfidence || 0) * 100)}
                </p>
                <p className="text-[10px] sm:text-xs text-gray-500 truncate">{t('decisions.avgConfidence')}</p>
              </div>
            </div>
          </div>
        </Card>
      )}

      {/* ML NEURAL BRAIN SECTION*/}
      {mlStats && (
        <>
          {/* ML Header */}
          <div className="pt-4 space-y-2">
            <div className="flex items-center gap-3">
              <Cpu className="h-6 w-6 text-accent-secondary shrink-0" />
              <div className="flex-1 min-w-0">
                <h2 className="text-lg sm:text-xl font-bold text-white">{t('ml.title')}</h2>
                <p className="text-xs sm:text-sm text-gray-500">{t('ml.subtitle')}</p>
              </div>
            </div>
            <div className="flex items-center gap-2 flex-wrap">
              {mlStats.clientConnected ? (
                <Badge variant="success" size="sm" dot pulse>
                  <Wifi className="h-3 w-3 mr-1" />
                  {t('ml.connected')}
                </Badge>
              ) : (
                <Badge variant="error" size="sm" dot>
                  <WifiOff className="h-3 w-3 mr-1" />
                  {t('ml.disconnected')}
                </Badge>
              )}
              {mlStats.clientHealthy ? (
                <Badge variant="success" size="sm">{t('ml.healthy')}</Badge>
              ) : (
                <Badge variant="warning" size="sm">{t('ml.unhealthy')}</Badge>
              )}
            </div>
          </div>

          {/* ML Stats Grid */}
          <div className="grid grid-cols-2 md:grid-cols-4 gap-4">
            <StatCard
              icon={Database}
              label={t('ml.trainingSamples')}
              value={formatNumber(mlStats.totalTrainingSamples)}
              subValue={`${t('ml.replayBuffer')}: ${formatNumber(mlStats.replayBufferSize)}/${formatNumber(mlStats.replayBufferCapacity)}`}
              color="#34D399"
            />
            <StatCard
              icon={Target}
              label={t('ml.predictions')}
              value={formatNumber(mlStats.totalPredictions)}
              subValue={`${t('ml.avgPrediction')}: ${mlStats.avgPredictionMs}ms`}
              color="#60A5FA"
            />
            <StatCard
              icon={Cpu}
              label={t('ml.cpuUsage')}
              value={`${mlStats.cpuUsagePct}%`}
              subValue={`${t('ml.memory')}: ${mlStats.memoryMb}MB`}
              color="#FBBF24"
            />
            <StatCard
              icon={Zap}
              label={t('ml.totalCalls')}
              value={formatNumber(mlStats.totalCalls)}
              subValue={`${t('ml.totalErrors')}: ${formatNumber(mlStats.totalErrors)} | ${t('ml.uptime')}: ${formatUptime(mlStats.uptimeSec)}`}
              color="#A78BFA"
            />
          </div>

          {/* ML Models */}
          <Card>
            <CardHeader>
              <CardTitle className="flex items-center gap-2">
                <Brain className="h-5 w-5 text-accent-secondary" />
                {t('ml.models')} ({mlStats.models?.length || 0})
              </CardTitle>
            </CardHeader>
            <div className="px-4 pb-4">
              <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-3">
                {mlStats.models?.map((model) => (
                  <MLModelCard key={model.name} model={model} />
                ))}
              </div>
            </div>
          </Card>

          {/* ML Chain Ranking (augmented with monitor chains like Avalanche) */}
          {augmentedChains && augmentedChains.length > 0 && (
            <Card>
              <CardHeader>
                <CardTitle className="flex items-center gap-2">
                  <BarChart3 className="h-5 w-5 text-accent-primary" />
                  {t('ml.chainRanking')}
                </CardTitle>
              </CardHeader>
              <div className="px-4 pb-4">
                {/* Mobile: card layout */}
                <div className="sm:hidden space-y-3">
                  {augmentedChains.map((chain) => {
                    const quality = parseFloat(chain.qualityScore || '0');
                    const successRate = parseFloat(chain.successRate || '0');
                    return (
                      <div key={chain.chain} className="p-3 bg-bg-tertiary rounded-lg space-y-2">
                        <div className="flex items-center justify-between">
                          <span className="text-sm font-bold text-white uppercase">{chain.chain}</span>
                          {chain.isEnabled ? (
                            <Badge variant="success" size="sm">{t('ml.on')}</Badge>
                          ) : (
                            <Badge variant="error" size="sm" title={chain.disabledReason}>{t('ml.off')}</Badge>
                          )}
                        </div>
                        <div className="grid grid-cols-2 gap-x-4 gap-y-1 text-xs">
                          <div className="flex justify-between">
                            <span className="text-gray-500">{t('ml.quality')}</span>
                            <span className={cn('font-medium', quality >= 0.7 ? 'text-success' : quality >= 0.4 ? 'text-warning' : 'text-error')}>
                              {formatPercent(quality * 100)}
                            </span>
                          </div>
                          <div className="flex justify-between">
                            <span className="text-gray-500">{t('trading.successRate')}</span>
                            <span className={cn(successRate >= 0.7 ? 'text-success' : successRate >= 0.5 ? 'text-warning' : 'text-error')}>
                              {formatPercent(successRate * 100)}
                            </span>
                          </div>
                          <div className="flex justify-between">
                            <span className="text-gray-500">{t('ml.real')}</span>
                            <span className="text-success">{formatNumber(chain.realOpportunities)}</span>
                          </div>
                          <div className="flex justify-between">
                            <span className="text-gray-500">{t('ml.phantom')}</span>
                            <span className="text-error">{formatNumber(chain.phantomOpportunities)}</span>
                          </div>
                          <div className="flex justify-between col-span-2">
                            <span className="text-gray-500">{t('trading.netProfit')}</span>
                            <span className="text-white font-medium">{formatCurrency(chain.totalProfitUsd)}</span>
                          </div>
                        </div>
                      </div>
                    );
                  })}
                </div>

                {/* Desktop: table layout */}
                <div className="hidden sm:block overflow-x-auto">
                  <table className="w-full text-sm">
                    <thead>
                      <tr className="text-left text-gray-500 border-b border-border/50">
                        <th className="pb-2 font-medium">{t('ml.chain')}</th>
                        <th className="pb-2 font-medium text-right">{t('ml.quality')}</th>
                        <th className="pb-2 font-medium text-right">{t('ml.real')}</th>
                        <th className="pb-2 font-medium text-right">{t('ml.phantom')}</th>
                        <th className="pb-2 font-medium text-right">{t('trading.successRate')}</th>
                        <th className="pb-2 font-medium text-right">{t('trading.netProfit')}</th>
                        <th className="pb-2 font-medium text-center">{t('ml.status')}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {augmentedChains.map((chain) => {
                        const quality = parseFloat(chain.qualityScore || '0');
                        const successRate = parseFloat(chain.successRate || '0');
                        return (
                          <tr key={chain.chain} className="border-b border-border/20 hover:bg-white/5">
                            <td className="py-2 font-medium text-white uppercase">{chain.chain}</td>
                            <td className="py-2 text-right">
                              <span className={cn(
                                'font-medium',
                                quality >= 0.7 ? 'text-success' : quality >= 0.4 ? 'text-warning' : 'text-error'
                              )}>
                                {formatPercent(quality * 100)}
                              </span>
                            </td>
                            <td className="py-2 text-right text-success">{formatNumber(chain.realOpportunities)}</td>
                            <td className="py-2 text-right text-error">{formatNumber(chain.phantomOpportunities)}</td>
                            <td className="py-2 text-right">
                              <span className={cn(
                                successRate >= 0.7 ? 'text-success' : successRate >= 0.5 ? 'text-warning' : 'text-error'
                              )}>
                                {formatPercent(successRate * 100)}
                              </span>
                            </td>
                            <td className="py-2 text-right">{formatCurrency(chain.totalProfitUsd)}</td>
                            <td className="py-2 text-center">
                              {chain.isEnabled ? (
                                <Badge variant="success" size="sm">{t('ml.on')}</Badge>
                              ) : (
                                <Badge variant="error" size="sm" title={chain.disabledReason}>{t('ml.off')}</Badge>
                              )}
                            </td>
                          </tr>
                        );
                      })}
                    </tbody>
                  </table>
                </div>
              </div>
            </Card>
          )}

          {/* ML Recommendations */}
          {mlRecs && mlRecs.length > 0 && (
            <Card>
              <CardHeader>
                <CardTitle className="flex items-center gap-2">
                  <Lightbulb className="h-5 w-5 text-warning" />
                  {t('ml.recommendations')}
                </CardTitle>
              </CardHeader>
              <div className="px-4 pb-4 space-y-2">
                {mlRecs.map((rec, idx) => (
                  <div key={idx} className="p-3 bg-bg-tertiary rounded-lg space-y-2">
                    <div className="flex items-start gap-2">
                      <div className={cn(
                        'w-7 h-7 rounded flex items-center justify-center shrink-0',
                        rec.type.includes('disable') ? 'bg-error/15 text-error'
                          : rec.type.includes('enable') ? 'bg-success/15 text-success'
                          : rec.type.includes('avoid') ? 'bg-warning/15 text-warning'
                          : 'bg-accent-primary/15 text-accent-primary'
                      )}>
                        {rec.type.includes('disable') ? <AlertTriangle className="h-3.5 w-3.5" /> :
                         rec.type.includes('enable') ? <TrendingUp className="h-3.5 w-3.5" /> :
                         <Lightbulb className="h-3.5 w-3.5" />}
                      </div>
                      <div className="flex-1 min-w-0 flex items-center gap-2 flex-wrap">
                        <Badge variant="default" size="sm">{rec.type}</Badge>
                        <span className="text-sm font-medium text-white uppercase truncate">{rec.target}</span>
                      </div>
                      <Badge variant="default" size="sm" className="shrink-0">
                        {formatPercent(parseFloat(rec.confidence || '0') * 100)}
                      </Badge>
                    </div>
                    <p className="text-xs text-gray-400 pl-9">{rec.reason}</p>
                    {rec.impact && (
                      <p className="text-xs text-gray-500 pl-9">{rec.impact}</p>
                    )}
                  </div>
                ))}
              </div>
            </Card>
          )}

          {/* Brain ML V2 — Cognitive Architecture */}
          {(mlStats.featureStoreSize ?? 0) > 0 && (
            <Card className="mt-6">
              <CardHeader>
                <CardTitle className="flex items-center gap-2">
                  <Cpu className="h-5 w-5 text-accent-secondary" />
                  {t('ml.v2Title')}
                </CardTitle>
              </CardHeader>
              <div className="px-4 sm:px-5 pb-4 sm:pb-5 space-y-4">
                {/* Feature Store */}
                <div>
                  <h4 className="text-xs sm:text-sm font-medium text-gray-400 mb-2">{t('ml.featureStoreTitle')}</h4>
                  <div className="grid grid-cols-3 gap-2 sm:gap-3">
                    <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                      <p className="text-xs sm:text-sm font-bold text-white">{formatNumber(mlStats.featureStoreSize ?? 0)}</p>
                      <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.swapsStored')}</p>
                    </div>
                    <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                      <p className="text-xs sm:text-sm font-bold text-white">{formatNumber(mlStats.poolsTracked ?? 0)}</p>
                      <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.poolsTracked')}</p>
                    </div>
                    <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                      <p className="text-xs sm:text-sm font-bold text-white">{mlStats.totalModelsCount ?? mlStats.models?.length ?? 0}</p>
                      <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.totalModels')}</p>
                    </div>
                  </div>
                </div>

                {/* Cognition */}
                {(mlStats.activeHypotheses ?? 0) > 0 && (
                  <div>
                    <h4 className="text-xs sm:text-sm font-medium text-gray-400 mb-2">{t('ml.cognitionTitle')}</h4>
                    <div className="grid grid-cols-2 sm:grid-cols-4 gap-2 sm:gap-3">
                      <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                        <p className="text-xs sm:text-sm font-bold text-accent-primary">{mlStats.activeHypotheses ?? 0}</p>
                        <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.activeHyp')}</p>
                      </div>
                      <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                        <p className="text-xs sm:text-sm font-bold text-success">{mlStats.confirmedHypotheses ?? 0}</p>
                        <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.confirmedHyp')}</p>
                      </div>
                      <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                        <p className="text-xs sm:text-sm font-bold text-error">{mlStats.rejectedHypotheses ?? 0}</p>
                        <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.rejectedHyp')}</p>
                      </div>
                      <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                        <p className="text-xs sm:text-sm font-bold text-white">{mlStats.opinionsCount ?? 0}</p>
                        <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.opinions')}</p>
                      </div>
                    </div>
                  </div>
                )}

                {/* Regret Analysis */}
                {mlStats.totalMissedProfit && parseFloat(mlStats.totalMissedProfit) > 0 && (
                  <div>
                    <h4 className="text-xs sm:text-sm font-medium text-gray-400 mb-2">{t('ml.regretTitle')}</h4>
                    <div className="grid grid-cols-3 gap-2 sm:gap-3">
                      <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                        <p className="text-xs sm:text-sm font-bold text-warning truncate">${parseFloat(mlStats.totalMissedProfit).toFixed(2)}</p>
                        <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.totalMissed')}</p>
                      </div>
                      <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                        <p className="text-xs sm:text-sm font-bold text-error truncate">${parseFloat(mlStats.worstMiss ?? '0').toFixed(2)}</p>
                        <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.worstMiss')}</p>
                      </div>
                      <div className="text-center p-2 bg-bg-tertiary rounded-lg">
                        <p className="text-xs sm:text-sm font-bold text-white">{mlStats.whatIfQueueSize ?? 0}</p>
                        <p className="text-[9px] sm:text-[10px] text-gray-500 truncate">{t('ml.whatIfQueue')}</p>
                      </div>
                    </div>
                  </div>
                )}

                {/* Memory Budget */}
                {mlStats.memoryUsageMb && (
                  <div>
                    <h4 className="text-xs sm:text-sm font-medium text-gray-400 mb-2">{t('ml.memoryTitle')}</h4>
                    <div className="flex items-center gap-2 sm:gap-3">
                      <div className="flex-1 bg-bg-tertiary rounded-full h-2.5 sm:h-3 overflow-hidden">
                        <div
                          className="h-full bg-accent-primary rounded-full transition-all"
                          style={{ width: `${Math.min(parseFloat(mlStats.memoryUsageMb) / 10240 * 100, 100)}%` }}
                        />
                      </div>
                      <span className="text-[10px] sm:text-xs text-gray-400 shrink-0">
                        {parseFloat(mlStats.memoryUsageMb).toFixed(1)} / 10 GB
                      </span>
                    </div>
                  </div>
                )}

                {/* Meta-Learner Status */}
                {mlStats.metaLearnerStatus && (
                  <div className="flex items-center justify-between gap-2 text-xs text-gray-500 pt-2 border-t border-border/50">
                    <span className="truncate">{t('ml.metaLearner')}</span>
                    <Badge variant={mlStats.metaLearnerStatus === 'active' ? 'success' : 'default'} size="sm">
                      {mlStats.metaLearnerStatus}
                    </Badge>
                  </div>
                )}
              </div>
            </Card>
          )}
        </>
      )}
    </div>
  );
}
