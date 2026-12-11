import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import {
  AreaChart,
  Area,
  PieChart,
  Pie,
  Cell,
  XAxis,
  YAxis,
  Tooltip,
  ResponsiveContainer,
  Legend,
} from 'recharts';
import { usePnL, useChainStats, useAnalyticsSummary } from '@/lib/hooks/useAnalytics';
import { chains } from '@/config/chains';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { ProfitDisplay } from '@/components/common/PriceDisplay';
import { PercentChange } from '@/components/common/PercentChange';
import { formatCurrency, formatPercent, formatDate, formatNumber } from '@/lib/utils/format';
import {
  TrendingUp,
  TrendingDown,
  Target,
  BarChart3,
  PieChart as PieChartIcon,
  RefreshCw,
  BarChart2,
} from 'lucide-react';
import type { Chain } from '@/types';

const CHART_COLORS = ['#00D4FF', '#7B61FF', '#00FFA3', '#FF006E', '#FFB800'];

function SummaryCard({
  label,
  value,
  subValue,
  icon,
  iconColor,
}: {
  label: string;
  value: React.ReactNode;
  subValue?: React.ReactNode;
  icon: React.ReactNode;
  iconColor: string;
}) {
  return (
    <Card padding="md">
      <div className="flex items-center justify-between mb-3">
        <span className="text-sm text-gray-500">{label}</span>
        <div
          className="w-8 h-8 rounded-lg flex items-center justify-center"
          style={{ backgroundColor: `${iconColor}15`, color: iconColor }}
        >
          {icon}
        </div>
      </div>
      <div className="text-xl sm:text-2xl font-bold text-white font-mono mb-1">{value}</div>
      {subValue && <div className="text-sm text-gray-500">{subValue}</div>}
    </Card>
  );
}

function EmptyChart({ message }: { message: string }) {
  return (
    <div className="h-64 flex flex-col items-center justify-center text-gray-600">
      <BarChart2 className="h-12 w-12 mb-3 opacity-30" />
      <p className="text-sm">{message}</p>
    </div>
  );
}

export function AnalyticsPage() {
  const { t } = useTranslation('analytics');
  const [period, setPeriod] = useState<'week' | 'month' | 'year'>('month');
  const { pnl, isLoading: pnlLoading } = usePnL(period);
  const { chains: chainStats, isLoading: chainStatsLoading } = useChainStats(30);
  const { summary, isLoading: summaryLoading } = useAnalyticsSummary(30);

  const isLoading = pnlLoading || chainStatsLoading || summaryLoading;

  // Convert string values to numbers at the chart boundary only.
  // Data stays as string (Decimal) everywhere else; recharts requires number.
  const pnlChartData = pnl.map((item) => ({
    date: formatDate(item.timestamp, period === 'week' ? 'EEE' : 'MMM d'),
    pnl: new Decimal(item.cumulativePnl || '0').toNumber(),
    daily: new Decimal(item.dailyPnl || '0').toNumber(),
  }));

  const chainPieData = chainStats.map((stat, index) => ({
    name: chains[stat.chain as Chain]?.name || stat.chain,
    value: new Decimal(stat.volumeUsd || '0').toNumber(),
    color: CHART_COLORS[index % CHART_COLORS.length],
  }));

  const totalProfit = String(summary?.totalProfitUsd ?? '0');
  const totalTrades = summary?.totalTrades ?? 0;
  const winRate = String(summary?.winRate ?? '0');
  const totalVolume = String(summary?.totalVolumeUsd ?? '0');

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-xl sm:text-2xl font-bold text-white flex items-center gap-2">
            {t('title')}
            {isLoading && <RefreshCw className="h-4 w-4 text-gray-500 animate-spin" />}
          </h1>
          <p className="text-gray-500 mt-1">{t('subtitle')}</p>
        </div>
      </div>

      {/* Summary cards — always visible */}
      <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
        <SummaryCard
          label={t('overview.totalPnL')}
          value={<ProfitDisplay value={totalProfit} size="lg" />}
          subValue={summary?.bestDay && `${t('overview.bestDay')}: ${formatCurrency(summary.bestDay.profitUsd)}`}
          icon={new Decimal(totalProfit).gte(0) ? <TrendingUp className="h-4 w-4" /> : <TrendingDown className="h-4 w-4" />}
          iconColor={new Decimal(totalProfit).gte(0) ? '#00FFA3' : '#FF3B5C'}
        />
        <SummaryCard
          label={t('overview.totalTrades')}
          value={formatNumber(totalTrades)}
          subValue={totalTrades > 0 ? `${formatNumber(totalTrades / 30, { maximumFractionDigits: 1 })} avg/day` : undefined}
          icon={<BarChart3 className="h-4 w-4" />}
          iconColor="#00D4FF"
        />
        <SummaryCard
          label={t('overview.winRate')}
          value={formatPercent(winRate)}
          icon={<Target className="h-4 w-4" />}
          iconColor="#7B61FF"
        />
        <SummaryCard
          label={t('charts.volumeOverTime')}
          value={formatCurrency(totalVolume, { compact: true })}
          icon={<PieChartIcon className="h-4 w-4" />}
          iconColor="#FF006E"
        />
      </div>

      {/* Charts */}
      <div className="grid grid-cols-1 lg:grid-cols-3 gap-6">
        {/* P&L Chart */}
        <Card className="lg:col-span-2">
          <CardHeader>
            <CardTitle>{t('charts.pnlOverTime')}</CardTitle>
            <div className="flex gap-1">
              {(['week', 'month', 'year'] as const).map((p) => (
                <button
                  key={p}
                  onClick={() => setPeriod(p)}
                  className={`px-3 py-1 text-sm rounded-lg transition-colors ${
                    period === p
                      ? 'bg-accent-primary/15 text-accent-primary border border-accent-primary/30'
                      : 'text-gray-500 hover:text-white'
                  }`}
                >
                  {p === 'week' ? '7d' : p === 'month' ? '30d' : '1y'}
                </button>
              ))}
            </div>
          </CardHeader>
          {pnlChartData.length === 0 ? (
            <EmptyChart message={t('noData', 'No trade data yet — analytics will appear after first trades')} />
          ) : (
            <div className="h-64">
              <ResponsiveContainer width="100%" height="100%">
                <AreaChart data={pnlChartData}>
                  <defs>
                    <linearGradient id="pnlGradient" x1="0" y1="0" x2="0" y2="1">
                      <stop offset="5%" stopColor="#00D4FF" stopOpacity={0.3} />
                      <stop offset="95%" stopColor="#00D4FF" stopOpacity={0} />
                    </linearGradient>
                  </defs>
                  <XAxis dataKey="date" axisLine={false} tickLine={false} tick={{ fill: '#6B7280', fontSize: 12 }} />
                  <YAxis axisLine={false} tickLine={false} tick={{ fill: '#6B7280', fontSize: 12 }} tickFormatter={(v) => formatCurrency(v, { compact: true })} />
                  <Tooltip
                    contentStyle={{ backgroundColor: '#0D1117', border: '1px solid #21262D', borderRadius: '8px' }}
                    labelStyle={{ color: '#8B949E' }}
                    formatter={(value: number) => [formatCurrency(value), 'P&L']}
                  />
                  <Area type="monotone" dataKey="pnl" stroke="#00D4FF" strokeWidth={2} fill="url(#pnlGradient)" />
                </AreaChart>
              </ResponsiveContainer>
            </div>
          )}
        </Card>

        {/* Chain distribution */}
        <Card>
          <CardHeader>
            <CardTitle>{t('charts.tradesByChain')}</CardTitle>
          </CardHeader>
          {chainPieData.length === 0 ? (
            <EmptyChart message={t('noChainData', 'No chain activity yet')} />
          ) : (
            <div className="h-64">
              <ResponsiveContainer width="100%" height="100%">
                <PieChart>
                  <Pie
                    data={chainPieData}
                    cx="50%"
                    cy="50%"
                    innerRadius={60}
                    outerRadius={80}
                    paddingAngle={5}
                    dataKey="value"
                  >
                    {chainPieData.map((entry, index) => (
                      <Cell key={`cell-${index}`} fill={entry.color} />
                    ))}
                  </Pie>
                  <Tooltip
                    contentStyle={{ backgroundColor: '#0D1117', border: '1px solid #21262D', borderRadius: '8px' }}
                    formatter={(value: number) => formatCurrency(value, { compact: true })}
                  />
                  <Legend
                    verticalAlign="bottom"
                    formatter={(value) => <span className="text-gray-400 text-sm">{value}</span>}
                  />
                </PieChart>
              </ResponsiveContainer>
            </div>
          )}
        </Card>
      </div>

      {/* Chain stats table */}
      <Card>
        <CardHeader>
          <CardTitle>{t('breakdown.byChain')}</CardTitle>
        </CardHeader>
        {chainStats.length === 0 ? (
          <div className="px-4 pb-6 text-center text-gray-600 text-sm">
            {t('noChainData', 'No chain activity yet — data appears after first trades')}
          </div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full">
              <thead>
                <tr className="border-b border-border">
                  <th className="text-left py-3 px-4 text-xs font-medium text-gray-500 uppercase">{t('breakdown.byChain')}</th>
                  <th className="text-right py-3 px-4 text-xs font-medium text-gray-500 uppercase">{t('overview.totalTrades')}</th>
                  <th className="text-right py-3 px-4 text-xs font-medium text-gray-500 uppercase">{t('charts.volumeOverTime')}</th>
                  <th className="text-right py-3 px-4 text-xs font-medium text-gray-500 uppercase">{t('overview.totalPnL')}</th>
                  <th className="text-right py-3 px-4 text-xs font-medium text-gray-500 uppercase">{t('overview.winRate')}</th>
                </tr>
              </thead>
              <tbody>
                {chainStats.map((stat) => {
                  const config = chains[stat.chain as Chain];
                  return (
                    <tr key={stat.chain} className="border-b border-border/50">
                      <td className="py-3 px-4">
                        <div className="flex items-center gap-2">
                          <div
                            className="w-3 h-3 rounded-full"
                            style={{ backgroundColor: config?.color }}
                          />
                          <span className="font-medium text-white">{config?.name || stat.chain}</span>
                        </div>
                      </td>
                      <td className="py-3 px-4 text-right font-mono text-white">{formatNumber(stat.trades)}</td>
                      <td className="py-3 px-4 text-right font-mono text-white">{formatCurrency(stat.volumeUsd, { compact: true })}</td>
                      <td className="py-3 px-4 text-right"><ProfitDisplay value={stat.profitUsd} /></td>
                      <td className="py-3 px-4 text-right"><PercentChange value={new Decimal(stat.winRate || '0').minus(50).toString()} showIcon={false} /></td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </Card>
    </div>
  );
}
