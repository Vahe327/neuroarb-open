import { Scan, Target, Zap, Clock } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import type { ChainMonitorStats } from '@/types';

interface Props {
  stats: ChainMonitorStats;
}

export function StatsOverviewCards({ stats }: Props) {
  const { t } = useTranslation('monitor');

  const cards = [
    {
      label: t('statsCards.scans'),
      value: stats.total_scans.toLocaleString(),
      sub: t('statsCards.msLast', { ms: stats.scan_duration_ms }),
      icon: Scan,
      color: '#00D4FF',
    },
    {
      label: t('statsCards.opportunities'),
      value: stats.total_opps_found.toLocaleString(),
      sub: t('statsCards.executed', { count: stats.total_executed }),
      icon: Target,
      color: '#00FFA3',
    },
    {
      label: t('statsCards.reverts'),
      value: stats.total_reverts.toLocaleString(),
      sub: stats.total_executed > 0
        ? t('statsCards.revertRate', { rate: ((stats.total_reverts / Math.max(stats.total_executed, 1)) * 100).toFixed(0) })
        : t('statsCards.noExecutions'),
      icon: Zap,
      color: '#FF3B5C',
    },
    {
      label: t('statsCards.cycleTime'),
      value: stats.timing ? `${stats.timing.total_ms}ms` : '—',
      sub: stats.timing
        ? t('statsCards.scanRoute', { scan: stats.timing.scan_ms, route: stats.timing.route_ms })
        : t('statsCards.noTimingData'),
      icon: Clock,
      color: '#7B61FF',
    },
  ];

  return (
    <div className="grid grid-cols-2 lg:grid-cols-4 gap-3">
      {cards.map((card) => (
        <div
          key={card.label}
          className="bg-bg-secondary/50 border border-border rounded-xl p-4"
        >
          <div className="flex items-center gap-2 mb-2">
            <card.icon className="h-4 w-4" style={{ color: card.color }} />
            <span className="text-xs text-gray-400">{card.label}</span>
          </div>
          <div className="text-xl font-bold text-white">{card.value}</div>
          <div className="text-xs text-gray-500 mt-1">{card.sub}</div>
        </div>
      ))}
    </div>
  );
}
