import { Network, GitBranch } from 'lucide-react';
import { BarChart, Bar, XAxis, YAxis, Tooltip, ResponsiveContainer, Cell } from 'recharts';
import { useTranslation } from 'react-i18next';
import type { ChainMonitorStats } from '@/types';

interface Props {
  stats: ChainMonitorStats;
}

const rejectionColors: Record<string, string> = {
  missing_pool: '#FF3B5C',
  inactive: '#FF006E',
  dead_reserves: '#FF6B6B',
  v3_stale: '#FFB800',
  no_token_price: '#FF8C00',
  flash_zero: '#9CA3AF',
  quick_check: '#6B7280',
  ternary: '#A78BFA',
  flash_fee: '#F472B6',
  gas_cost: '#FBBF24',
  min_profit: '#7B61FF',
  passed: '#00FFA3',
};

export function GraphHealthPanel({ stats }: Props) {
  const { t } = useTranslation('monitor');
  const rejections = stats.rejections || {};

  // Sort by count desc, exclude "passed"
  const rejData = Object.entries(rejections)
    .filter(([key]) => key !== 'passed')
    .sort((a, b) => b[1] - a[1])
    .slice(0, 8)
    .map(([key, value]) => ({
      name: key.replace(/_/g, ' '),
      value,
      color: rejectionColors[key] || '#6B7280',
    }));

  const passed = rejections['passed'] || 0;

  return (
    <div className="bg-bg-secondary/50 border border-border rounded-xl p-4">
      <h3 className="text-sm font-medium text-white mb-3">{t('graph.title')}</h3>

      {/* Pool / Route counts */}
      <div className="grid grid-cols-2 gap-3 mb-4">
        <div className="flex items-center gap-2">
          <GitBranch className="h-4 w-4 text-purple-400" />
          <div>
            <div className="text-sm font-bold text-white">{stats.routes_total.toLocaleString()}</div>
            <div className="text-[10px] text-gray-500">{t('graph.routes')}</div>
          </div>
        </div>
        <div className="flex items-center gap-2">
          <Network className="h-4 w-4 text-cyan-400" />
          <div>
            <div className="text-sm font-bold text-white">
              {stats.pools_active.toLocaleString()}/{stats.pools_total.toLocaleString()}
            </div>
            <div className="text-[10px] text-gray-500">{t('graph.poolsActiveTotal')}</div>
          </div>
        </div>
      </div>

      {/* Passed count */}
      <div className="flex items-center justify-between mb-2">
        <span className="text-xs text-gray-400">{t('graph.passedEvaluation')}</span>
        <span className="text-xs font-medium text-emerald-400">{passed.toLocaleString()}</span>
      </div>

      {/* Rejection breakdown */}
      {rejData.length > 0 && (
        <div className="h-32">
          <ResponsiveContainer width="100%" height="100%">
            <BarChart data={rejData} layout="vertical" margin={{ left: 60, right: 5, top: 0, bottom: 0 }}>
              <XAxis type="number" hide />
              <YAxis type="category" dataKey="name" tick={{ fill: '#9CA3AF', fontSize: 9 }} width={55} />
              <Tooltip
                contentStyle={{
                  background: '#1a1a2e',
                  border: '1px solid #333',
                  borderRadius: '8px',
                  fontSize: '11px',
                }}
                formatter={(value: number) => [value.toLocaleString(), t('graph.rejected')]}
              />
              <Bar dataKey="value" radius={[0, 4, 4, 0]} barSize={12}>
                {rejData.map((entry, i) => (
                  <Cell key={i} fill={entry.color} />
                ))}
              </Bar>
            </BarChart>
          </ResponsiveContainer>
        </div>
      )}
    </div>
  );
}
