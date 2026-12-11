import {
  BarChart,
  Bar,
  Tooltip,
  ResponsiveContainer,
  Cell,
} from 'recharts';
import { useTranslation } from 'react-i18next';
import { useMonitorStore } from '@/store/monitorStore';
import type { MonitorCycleTiming } from '@/types';

interface Props {
  timing: MonitorCycleTiming | undefined;
  chain: string;
}

export function TimingWaterfall({ timing, chain }: Props) {
  const { t } = useTranslation('monitor');
  const history = useMonitorStore((s) => s.timingHistory[chain] || []);

  const segments = [
    { key: 'scan_ms', label: t('timing.scan'), color: '#00D4FF' },
    { key: 'route_ms', label: t('timing.route'), color: '#7B61FF' },
    { key: 'sim_ms', label: t('timing.sim'), color: '#00FFA3' },
    { key: 'exec_ms', label: t('timing.exec'), color: '#FFB800' },
  ] as const;

  const barData = timing
    ? segments.map((seg) => ({
        name: seg.label,
        value: (timing as unknown as Record<string, number>)[seg.key] || 0,
        color: seg.color,
      }))
    : [];

  // Sparkline from timing history — show total_ms over time
  const sparkData = history.slice(-30).map((t, i) => ({
    idx: i,
    total: t.total_ms,
  }));

  return (
    <div className="bg-bg-secondary/50 border border-border rounded-xl p-4">
      <div className="flex items-center justify-between mb-3">
        <h3 className="text-sm font-medium text-white">{t('timing.title')}</h3>
        {timing && (
          <span className="text-xs text-gray-400">{t('timing.msTotal', { ms: timing.total_ms })}</span>
        )}
      </div>

      {!timing ? (
        <div className="text-center py-6 text-gray-500 text-sm">{t('timing.noData')}</div>
      ) : (
        <div className="space-y-3">
          {/* Stacked horizontal bar */}
          <div className="h-10 flex rounded-lg overflow-hidden bg-bg-primary/50">
            {barData.map((seg) => {
              const pct = timing.total_ms > 0
                ? (seg.value / timing.total_ms) * 100
                : 0;
              if (pct <= 0) return null;
              return (
                <div
                  key={seg.name}
                  className="flex items-center justify-center text-[10px] font-medium text-white/80 transition-all"
                  style={{
                    width: `${Math.max(pct, 5)}%`,
                    backgroundColor: seg.color + '80',
                    borderRight: '1px solid rgba(0,0,0,0.3)',
                  }}
                  title={`${seg.name}: ${seg.value}ms`}
                >
                  {seg.value > 0 && `${seg.value}`}
                </div>
              );
            })}
          </div>

          {/* Legend */}
          <div className="flex gap-3 flex-wrap">
            {segments.map((seg) => (
              <div key={seg.key} className="flex items-center gap-1">
                <div className="w-2 h-2 rounded-full" style={{ backgroundColor: seg.color }} />
                <span className="text-[10px] text-gray-400">{seg.label}</span>
              </div>
            ))}
          </div>

          {/* Sparkline */}
          {sparkData.length > 2 && (
            <div className="h-16">
              <ResponsiveContainer width="100%" height="100%">
                <BarChart data={sparkData} margin={{ top: 0, right: 0, bottom: 0, left: 0 }}>
                  <Bar dataKey="total" radius={[2, 2, 0, 0]}>
                    {sparkData.map((_, i) => (
                      <Cell
                        key={i}
                        fill={i === sparkData.length - 1 ? '#00D4FF' : '#00D4FF40'}
                      />
                    ))}
                  </Bar>
                  <Tooltip
                    contentStyle={{
                      background: '#1a1a2e',
                      border: '1px solid #333',
                      borderRadius: '8px',
                      fontSize: '11px',
                    }}
                    labelFormatter={() => ''}
                    formatter={(value: number) => [`${value}ms`, t('timing.total')]}
                  />
                </BarChart>
              </ResponsiveContainer>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
