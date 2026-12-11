import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { useSystemStatus } from '@/lib/hooks/useControl';
import { useAppStore } from '@/store/appStore';
import { chains, getSupportedChains } from '@/config/chains';
import { Card } from '@/components/ui/Card';
import { Badge } from '@/components/ui/Badge';
import { Skeleton } from '@/components/ui/Skeleton';
import { StatusIndicator } from '@/components/common/StatusIndicator';
import { TimeAgo } from '@/components/common/TimeAgo';
import { formatDuration } from '@/lib/utils/format';
import { Activity, Clock, Zap } from 'lucide-react';
import type { Chain } from '@/types';

export function SystemStatus() {
  const { t } = useTranslation('dashboard');
  const { t: tc } = useTranslation();
  const { status, isLoading } = useSystemStatus();
  const wsConnected = useAppStore((s) => s.wsConnected);

  // Only show skeleton if loading AND no cached status
  if (isLoading && !status) {
    return (
      <Card padding="sm">
        <div className="flex flex-wrap items-center justify-between gap-4">
          <div className="flex items-center gap-6">
            {Array.from({ length: 3 }).map((_, i) => (
              <div key={i} className="flex items-center gap-2">
                <Skeleton className="w-2 h-2 rounded-full" />
                <Skeleton className="h-4 w-16" />
              </div>
            ))}
          </div>
          <div className="flex items-center gap-4">
            <Skeleton className="h-4 w-24" />
            <Skeleton className="h-4 w-32" />
          </div>
        </div>
      </Card>
    );
  }

  const isRunning = status?.running && !status?.paused;
  const uptime = status?.uptime ?? 0;
  const chainList = getSupportedChains() as Chain[];

  return (
    <Card padding="sm">
      <div className="flex flex-wrap items-center justify-between gap-4">
        {/* Chain statuses */}
        <div className="flex items-center gap-x-6 gap-y-2 flex-wrap">
          {chainList.map((chain) => {
            const config = chains[chain];
            const chainStatus = status?.chains[chain];
            const isConnected = chainStatus?.connected ?? false;

            return (
              <div key={chain} className="flex items-center gap-2">
                <StatusIndicator
                  status={isConnected ? 'online' : 'offline'}
                  size="sm"
                />
                <span
                  className="text-sm font-medium"
                  style={{ color: isConnected ? config.color : '#6B7280' }}
                >
                  {config.name}
                </span>
              </div>
            );
          })}
        </div>

        {/* System info */}
        <div className="flex items-center gap-4 flex-wrap">
          {/* Mode */}
          <Badge
            variant={isRunning ? 'success' : status?.paused ? 'warning' : 'error'}
            size="sm"
            dot
            pulse={isRunning}
          >
            {isRunning ? t('systemStatus.auto') : status?.paused ? tc('status.paused') : tc('status.stopped')}
          </Badge>

          {/* WebSocket */}
          <div className="flex items-center gap-1.5 text-sm text-gray-500">
            <Zap
              className={cn(
                'h-3.5 w-3.5',
                wsConnected ? 'text-success' : 'text-error'
              )}
            />
            <span>{wsConnected ? 'Live' : tc('status.disconnected')}</span>
          </div>

          {/* Uptime */}
          <div className="flex items-center gap-1.5 text-sm text-gray-500">
            <Clock className="h-3.5 w-3.5" />
            <span>{t('systemStatus.uptime')}: {formatDuration(uptime)}</span>
          </div>

          {/* Last trade */}
          {status?.lastTradeAt && (
            <div className="flex items-center gap-1.5 text-sm text-gray-500">
              <Activity className="h-3.5 w-3.5" />
              <span>{t('systemStatus.lastTrade')}:</span>
              <TimeAgo date={status.lastTradeAt} className="text-gray-400" />
            </div>
          )}
        </div>
      </div>
    </Card>
  );
}
