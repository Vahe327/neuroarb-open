import { useState, useMemo } from 'react';
import Decimal from 'decimal.js';
import {
  AreaChart,
  Area,
  XAxis,
  YAxis,
  Tooltip,
  ResponsiveContainer,
} from 'recharts';
import { usePnL } from '@/lib/hooks/useAnalytics';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Button } from '@/components/ui/Button';
import { Skeleton } from '@/components/ui/Skeleton';
import { formatCurrency, formatDate } from '@/lib/utils/format';
import { cn } from '@/lib/utils/cn';

type Period = 'day' | 'week' | 'month' | 'year';

const periodOptions: { value: Period; label: string }[] = [
  { value: 'day', label: '24h' },
  { value: 'week', label: '7d' },
  { value: 'month', label: '30d' },
  { value: 'year', label: '1y' },
];

function CustomTooltip({
  active,
  payload,
  label,
}: {
  active?: boolean;
  payload?: Array<{ value: number; name: string }>;
  label?: string;
}) {
  if (!active || !payload?.length) return null;

  return (
    <div className="bg-bg-elevated border border-border rounded-lg p-3 shadow-lg">
      <p className="text-xs text-gray-500 mb-1">{label}</p>
      <p className="text-lg font-semibold text-white font-mono">
        {formatCurrency(payload[0].value)}
      </p>
    </div>
  );
}

export function PnLChart() {
  const [period, setPeriod] = useState<Period>('month');
  const { pnl, isLoading } = usePnL(period);

  const chartData = useMemo(() => {
    if (!pnl.length) return [];

    // Convert string values to numbers at the chart boundary only.
    // Data stays as string (Decimal) everywhere else; recharts requires number.
    return pnl.map((item) => ({
      date: formatDate(item.timestamp, period === 'day' ? 'HH:mm' : 'MMM d'),
      equity: new Decimal(item.equity || '0').toNumber(),
      pnl: new Decimal(item.cumulativePnl || '0').toNumber(),
    }));
  }, [pnl, period]);

  const isPositive = chartData.length > 0 && chartData[chartData.length - 1].pnl >= 0;
  const gradientColor = isPositive ? '#00FFA3' : '#FF3B5C';

  return (
    <Card className="h-full">
      <CardHeader>
        <CardTitle>P&L Performance</CardTitle>
        <div className="flex gap-1">
          {periodOptions.map((opt) => (
            <Button
              key={opt.value}
              variant={period === opt.value ? 'primary' : 'ghost'}
              size="sm"
              onClick={() => setPeriod(opt.value)}
              className={cn(
                period === opt.value
                  ? 'bg-accent-primary/15 text-accent-primary border border-accent-primary/30'
                  : ''
              )}
            >
              {opt.label}
            </Button>
          ))}
        </div>
      </CardHeader>

      {isLoading ? (
        <Skeleton className="h-64 w-full" />
      ) : chartData.length === 0 ? (
        <div className="h-64 flex items-center justify-center text-gray-500">
          No data available
        </div>
      ) : (
        <div className="h-64">
          <ResponsiveContainer width="100%" height="100%">
            <AreaChart data={chartData} margin={{ top: 10, right: 10, left: 0, bottom: 0 }}>
              <defs>
                <linearGradient id="pnlGradient" x1="0" y1="0" x2="0" y2="1">
                  <stop offset="5%" stopColor={gradientColor} stopOpacity={0.3} />
                  <stop offset="95%" stopColor={gradientColor} stopOpacity={0} />
                </linearGradient>
              </defs>
              <XAxis
                dataKey="date"
                axisLine={false}
                tickLine={false}
                tick={{ fill: '#6B7280', fontSize: 12 }}
                dy={10}
              />
              <YAxis
                axisLine={false}
                tickLine={false}
                tick={{ fill: '#6B7280', fontSize: 12 }}
                tickFormatter={(value) => formatCurrency(value, { compact: true })}
                dx={-10}
              />
              <Tooltip content={<CustomTooltip />} />
              <Area
                type="monotone"
                dataKey="equity"
                stroke={gradientColor}
                strokeWidth={2}
                fill="url(#pnlGradient)"
                dot={false}
                activeDot={{
                  r: 6,
                  fill: gradientColor,
                  stroke: '#0D1117',
                  strokeWidth: 2,
                }}
              />
            </AreaChart>
          </ResponsiveContainer>
        </div>
      )}
    </Card>
  );
}
