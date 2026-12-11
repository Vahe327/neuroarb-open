import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import { cn } from '@/lib/utils/cn';
import { useBalances } from '@/lib/hooks/useBalances';
import { useTradeStats } from '@/lib/hooks/useTrades';
import { formatCurrency, formatPercent } from '@/lib/utils/format';
import { PercentChange } from '@/components/common/PercentChange';
import { Skeleton } from '@/components/ui/Skeleton';
import { Wallet, TrendingUp, Target, BarChart3 } from 'lucide-react';

interface StatCardProps {
  label: string;
  value: string;
  change?: number | string;
  changeLabel?: string;
  icon: React.ReactNode;
  iconColor: string;
  isLoading?: boolean;
}

function StatCard({
  label,
  value,
  change,
  changeLabel,
  icon,
  iconColor,
  isLoading,
}: StatCardProps) {
  if (isLoading) {
    return (
      <div className="stats-card">
        <Skeleton className="h-3 w-20 mb-3" />
        <Skeleton className="h-8 w-28 mb-2" />
        <Skeleton className="h-4 w-16" />
      </div>
    );
  }

  return (
    <div className="stats-card group">
      <div className="flex items-center justify-between mb-3 relative z-10">
        <span className="label">{label}</span>
        <div
          className={cn(
            'w-10 h-10 rounded-xl flex items-center justify-center',
            'transition-transform duration-300 group-hover:scale-110'
          )}
          style={{ backgroundColor: `${iconColor}15`, color: iconColor }}
        >
          {icon}
        </div>
      </div>
      <p className="number-lg text-white mb-2 relative z-10">{value}</p>
      {change !== undefined && (
        <div className="flex items-center gap-2 relative z-10">
          <PercentChange value={change} size="sm" showIcon showBackground />
          {changeLabel && (
            <span className="text-xs text-gray-500">{changeLabel}</span>
          )}
        </div>
      )}
    </div>
  );
}

export function StatsCards() {
  const { t } = useTranslation('dashboard');
  const { t: tc } = useTranslation();
  const { totalUsd, isLoading: balancesLoading } = useBalances();
  const { stats, isLoading: statsLoading } = useTradeStats(undefined, 1);

  const todayPnlDec = new Decimal(stats?.netProfitUsd ?? '0');
  const totalUsdDec = new Decimal(totalUsd || '0');
  const todayPnlPercent = totalUsdDec.gt(0)
    ? todayPnlDec.div(totalUsdDec).mul(100).toString()
    : '0';
  const winRate = stats?.winRate ?? '0';
  const tradesToday = stats?.totalTrades ?? 0;

  return (
    <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
      <StatCard
        label={t('stats.totalBalance')}
        value={formatCurrency(totalUsd, { compact: totalUsdDec.gte(10000) })}
        icon={<Wallet className="h-5 w-5" />}
        iconColor="#00D4FF"
        isLoading={balancesLoading}
      />
      <StatCard
        label={t('stats.todayPnL')}
        value={`${todayPnlDec.gte(0) ? '+' : ''}${formatCurrency(todayPnlDec.toString())}`}
        change={todayPnlPercent}
        changeLabel={tc('time.today').toLowerCase()}
        icon={<TrendingUp className="h-5 w-5" />}
        iconColor={todayPnlDec.gte(0) ? '#00FFA3' : '#FF3B5C'}
        isLoading={statsLoading}
      />
      <StatCard
        label={t('stats.winRate')}
        value={formatPercent(winRate)}
        icon={<Target className="h-5 w-5" />}
        iconColor="#7B61FF"
        isLoading={statsLoading}
      />
      <StatCard
        label={t('stats.tradesToday')}
        value={String(tradesToday)}
        icon={<BarChart3 className="h-5 w-5" />}
        iconColor="#FF006E"
        isLoading={statsLoading}
      />
    </div>
  );
}
