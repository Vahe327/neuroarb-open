import { Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { useRecentTrades } from '@/lib/hooks/useTrades';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Badge } from '@/components/ui/Badge';
import { Skeleton } from '@/components/ui/Skeleton';
import { EmptyState } from '@/components/ui/EmptyState';
import { ChainBadge } from '@/components/common/ChainIcon';
import { TokenPair } from '@/components/common/TokenIcon';
import { ProfitDisplay } from '@/components/common/PriceDisplay';
import { TimeAgo } from '@/components/common/TimeAgo';
import { ArrowRight, CheckCircle, XCircle, Clock, ArrowRightLeft } from 'lucide-react';
import type { Trade, TradeStatus } from '@/types';

const statusConfig: Record<TradeStatus, { icon: typeof CheckCircle; color: 'success' | 'warning' | 'error' }> = {
  pending: { icon: Clock, color: 'warning' },
  success: { icon: CheckCircle, color: 'success' },
  failed: { icon: XCircle, color: 'error' },
  reverted: { icon: XCircle, color: 'error' },
};

function TradeItem({ trade, index }: { trade: Trade; index: number }) {
  const { t } = useTranslation('trades');
  const status = statusConfig[trade.status];
  const StatusIcon = status.icon;

  return (
    <Link
      to={`/trades/${trade.id}`}
      className={cn(
        'flex items-center gap-4 p-3 rounded-xl',
        'hover:bg-bg-card-hover transition-all duration-200',
        'opacity-0 animate-slide-up'
      )}
      style={{ animationDelay: `${index * 50}ms`, animationFillMode: 'forwards' }}
    >
      <div className="flex items-center gap-3 flex-1 min-w-0">
        <TokenPair tokens={trade.tokens.slice(0, 2)} addresses={trade.tokenAddresses?.slice(0, 2)} chain={trade.chain} size="sm" />
        <div className="flex-1 min-w-0">
          <div className="flex items-center gap-2">
            <span className="font-medium text-white text-sm truncate">
              {trade.tokens.join(' → ')}
            </span>
          </div>
          <div className="flex items-center gap-2 mt-0.5">
            <ChainBadge chain={trade.chain} className="scale-90 origin-left" />
            <TimeAgo date={trade.timestamp} className="text-xs" />
          </div>
        </div>
      </div>

      <div className="flex items-center gap-3">
        <ProfitDisplay value={trade.profitUsd} size="sm" />
        <Badge variant={status.color} size="sm" icon={<StatusIcon className="h-3 w-3" />}>
          {t(`statuses.${trade.status}`)}
        </Badge>
      </div>
    </Link>
  );
}

export function RecentTrades() {
  const { t } = useTranslation('dashboard');
  const { t: tc } = useTranslation();
  const { trades, isLoading, isError, refetch } = useRecentTrades(5);

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('recentTrades.title')}</CardTitle>
        <Link
          to="/trades"
          className="text-sm text-accent-primary hover:underline flex items-center gap-1"
        >
          {tc('viewAll')}
          <ArrowRight className="h-3 w-3" />
        </Link>
      </CardHeader>

      {isLoading && trades.length === 0 ? (
        <div className="space-y-3">
          {Array.from({ length: 5 }).map((_, i) => (
            <div key={i} className="flex items-center gap-4 p-3">
              <Skeleton className="w-8 h-8 rounded-full" />
              <div className="flex-1">
                <Skeleton className="h-4 w-32 mb-2" />
                <Skeleton className="h-3 w-24" />
              </div>
              <Skeleton className="h-6 w-16" />
            </div>
          ))}
        </div>
      ) : isError ? (
        <EmptyState
          title={tc('error')}
          description={t('recentTrades.noTrades')}
          action={{ label: tc('refresh'), onClick: refetch }}
        />
      ) : trades.length === 0 ? (
        <EmptyState
          icon={<ArrowRightLeft className="h-12 w-12" />}
          title={t('recentTrades.noTrades')}
          description={t('recentTrades.noTrades')}
        />
      ) : (
        <div className="space-y-1">
          {trades.map((trade, index) => (
            <TradeItem key={trade.id} trade={trade} index={index} />
          ))}
        </div>
      )}
    </Card>
  );
}
