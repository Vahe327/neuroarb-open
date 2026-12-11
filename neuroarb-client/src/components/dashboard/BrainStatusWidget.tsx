import { useTranslation } from 'react-i18next';
import { useNavigate } from 'react-router-dom';
import Decimal from 'decimal.js';
import { cn } from '@/lib/utils/cn';
import { useBrainStatus } from '@/lib/hooks/useBrain';
import { useBrainStore } from '@/store/brainStore';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Badge } from '@/components/ui/Badge';
import { Skeleton } from '@/components/ui/Skeleton';
import { formatCurrency, formatPercent, formatNumber } from '@/lib/utils/format';
import { Brain, Activity, TrendingUp, ChevronRight, Cpu, Wifi, WifiOff } from 'lucide-react';
import type { MaturityStage, BrainStatus } from '@/types';

const maturityColors: Record<MaturityStage, string> = {
  embryo: '#9CA3AF',
  infant: '#60A5FA',
  child: '#34D399',
  teen: '#FBBF24',
  adult: '#F472B6',
  master: '#A78BFA',
};

/**
 * Compact Brain status widget for the Dashboard page.
 * Combines real-time WS data (from brainStore) with API polling (from useBrainStatus).
 * WS data takes priority when available and recent (< 30s).
 * Now also shows Brain ML (Python neural network) status.
 */
export function BrainStatusWidget() {
  const { t } = useTranslation('brain');
  const { t: td } = useTranslation('dashboard');
  const navigate = useNavigate();

  const { status: apiStatus, isLoading, isError } = useBrainStatus();
  const wsStatus = useBrainStore((s) => s.brainStatus);
  const lastWsUpdate = useBrainStore((s) => s.lastWsUpdate);
  const mlStats = useBrainStore((s) => s.mlStats);
  const lastMlUpdate = useBrainStore((s) => s.lastMlUpdate);

  // Use WS data if recent (< 30 seconds), otherwise fall back to API
  const wsIsRecent = lastWsUpdate > 0 && (Date.now() - lastWsUpdate) < 30_000;
  const mlIsRecent = lastMlUpdate > 0 && (Date.now() - lastMlUpdate) < 30_000;
  const status: BrainStatus | null = wsIsRecent && wsStatus ? wsStatus : apiStatus ?? null;

  if (isLoading && !status) {
    return (
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <Brain className="h-5 w-5 text-accent-primary" />
            <Skeleton className="h-5 w-32" />
          </CardTitle>
        </CardHeader>
        <div className="px-5 pb-5 space-y-3">
          <Skeleton className="h-8 w-full" />
          <Skeleton className="h-4 w-3/4" />
          <Skeleton className="h-4 w-1/2" />
        </div>
      </Card>
    );
  }

  if (isError && !status) {
    return (
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <Brain className="h-5 w-5 text-gray-500" />
            {t('title')}
          </CardTitle>
        </CardHeader>
        <div className="px-5 pb-5 text-center text-gray-500 text-sm py-4">
          {t('unavailableDesc')}
        </div>
      </Card>
    );
  }

  if (!status) return null;

  const stage = status.maturityStage as MaturityStage;
  const color = maturityColors[stage] || maturityColors.embryo;
  const netProfit = new Decimal(status.netProfit || '0');
  const isProfitable = netProfit.isPositive();

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2">
          <Brain className="h-5 w-5 text-accent-primary" />
          {t('title')}
          {status.isRunning && (
            <span className="w-2 h-2 bg-success rounded-full animate-pulse" />
          )}
          {wsIsRecent && (
            <span className="text-[10px] font-normal text-gray-500 ml-1">LIVE</span>
          )}
        </CardTitle>
        <button
          onClick={() => navigate('/brain')}
          className="text-gray-500 hover:text-white transition-colors flex items-center gap-1 text-sm"
        >
          {td('recentTrades.viewAll', 'Details')}
          <ChevronRight className="h-4 w-4" />
        </button>
      </CardHeader>

      <div className="px-5 pb-5 space-y-4">
        {/* Maturity + Running status */}
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-2">
            <div
              className="w-8 h-8 rounded-lg flex items-center justify-center"
              style={{ backgroundColor: `${color}20`, color }}
            >
              <Brain className="h-4 w-4" />
            </div>
            <div>
              <Badge
                variant="default"
                size="sm"
                style={{ backgroundColor: `${color}20`, color, borderColor: color }}
              >
                {t(`maturity.${stage}`, stage)}
              </Badge>
            </div>
          </div>
          <Badge
            variant={status.isRunning ? 'success' : 'warning'}
            size="sm"
            dot
            pulse={status.isRunning}
          >
            {status.simulationOnly ? t('mode.simulationMode') : t('mode.liveMode')}
          </Badge>
        </div>

        {/* Key metrics */}
        <div className="grid grid-cols-3 gap-3">
          <div className="text-center p-2 bg-bg-tertiary rounded-lg">
            <div className="flex items-center justify-center gap-1 mb-1">
              <Activity className="h-3 w-3 text-accent-primary" />
            </div>
            <p className="text-sm font-bold text-white">
              {formatNumber(status.totalNodes)}
            </p>
            <p className="text-[10px] text-gray-500">{t('stats.totalNodes')}</p>
          </div>

          <div className="text-center p-2 bg-bg-tertiary rounded-lg">
            <div className="flex items-center justify-center gap-1 mb-1">
              <TrendingUp className="h-3 w-3 text-success" />
            </div>
            <p className={cn(
              'text-sm font-bold',
              status.successRate >= 0.7 ? 'text-success' : status.successRate >= 0.5 ? 'text-warning' : 'text-error'
            )}>
              {formatPercent(status.successRate * 100)}
            </p>
            <p className="text-[10px] text-gray-500">{t('trading.successRate')}</p>
          </div>

          <div className="text-center p-2 bg-bg-tertiary rounded-lg">
            <div className="flex items-center justify-center gap-1 mb-1">
              <TrendingUp className={cn('h-3 w-3', isProfitable ? 'text-success' : 'text-error')} />
            </div>
            <p className={cn('text-sm font-bold', isProfitable ? 'text-success' : 'text-error')}>
              {formatCurrency(status.netProfit)}
            </p>
            <p className="text-[10px] text-gray-500">{t('trading.netProfit')}</p>
          </div>
        </div>

        {/* Trade counts */}
        <div className="flex items-center justify-between text-xs text-gray-500 pt-1 border-t border-border/50">
          <span>
            {t('trading.totalTrades')}: {formatNumber(status.totalTrades)}
          </span>
          <span>
            <span className="text-success">{status.successfulTrades}</span>
            {' / '}
            <span className="text-error">{status.failedTrades}</span>
          </span>
        </div>

        {/* ML Neural Brain Status */}
        {mlIsRecent && mlStats && (
          <div className="pt-2 border-t border-border/50 space-y-2">
            <div className="flex items-center justify-between">
              <div className="flex items-center gap-1.5">
                <Cpu className="h-3.5 w-3.5 text-accent-secondary" />
                <span className="text-xs font-medium text-gray-400">{t('ml.title')}</span>
              </div>
              {mlStats.clientConnected ? (
                <div className="flex items-center gap-1">
                  <Wifi className="h-3 w-3 text-success" />
                  <span className="text-[10px] text-success">{t('ml.connected')}</span>
                </div>
              ) : (
                <div className="flex items-center gap-1">
                  <WifiOff className="h-3 w-3 text-error" />
                  <span className="text-[10px] text-error">{t('ml.disconnected')}</span>
                </div>
              )}
            </div>

            <div className="grid grid-cols-3 gap-2">
              <div className="text-center p-1.5 bg-bg-tertiary rounded">
                <p className="text-xs font-bold text-white">
                  {formatNumber(mlStats.totalTrainingSamples)}
                </p>
                <p className="text-[9px] text-gray-500">{t('ml.trained')}</p>
              </div>
              <div className="text-center p-1.5 bg-bg-tertiary rounded">
                <p className="text-xs font-bold text-white">
                  {formatNumber(mlStats.totalPredictions)}
                </p>
                <p className="text-[9px] text-gray-500">{t('ml.predicted')}</p>
              </div>
              <div className="text-center p-1.5 bg-bg-tertiary rounded">
                <p className="text-xs font-bold text-white">
                  {mlStats.models?.length || 0}
                </p>
                <p className="text-[9px] text-gray-500">{t('ml.models')}</p>
              </div>
            </div>

            {/* V2 Cognition mini-stats */}
            {(mlStats.activeHypotheses != null && mlStats.activeHypotheses > 0 ||
              mlStats.featureStoreSize != null && mlStats.featureStoreSize > 0) && (
              <div className="grid grid-cols-3 gap-2 mt-1">
                {mlStats.featureStoreSize != null && (
                  <div className="text-center p-1.5 bg-bg-tertiary rounded">
                    <p className="text-xs font-bold text-white">
                      {formatNumber(mlStats.featureStoreSize)}
                    </p>
                    <p className="text-[9px] text-gray-500">{t('ml.featureStore')}</p>
                  </div>
                )}
                {mlStats.activeHypotheses != null && (
                  <div className="text-center p-1.5 bg-bg-tertiary rounded">
                    <p className="text-xs font-bold text-white">
                      {mlStats.activeHypotheses}
                    </p>
                    <p className="text-[9px] text-gray-500">{t('ml.hypotheses')}</p>
                  </div>
                )}
                {mlStats.opinionsCount != null && (
                  <div className="text-center p-1.5 bg-bg-tertiary rounded">
                    <p className="text-xs font-bold text-white">
                      {mlStats.opinionsCount}
                    </p>
                    <p className="text-[9px] text-gray-500">{t('ml.opinions')}</p>
                  </div>
                )}
              </div>
            )}
          </div>
        )}
      </div>
    </Card>
  );
}
