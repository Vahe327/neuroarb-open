import { cn } from '@/lib/utils/cn';
import Decimal from 'decimal.js';
import { formatCurrency, formatNumber } from '@/lib/utils/format';

interface PriceDisplayProps {
  value: number | string;
  currency?: boolean;
  compact?: boolean;
  size?: 'sm' | 'md' | 'lg' | 'xl';
  className?: string;
}

const sizeClasses = {
  sm: 'text-sm',
  md: 'text-base',
  lg: 'text-xl',
  xl: 'text-3xl',
};

export function PriceDisplay({
  value,
  currency = true,
  compact = false,
  size = 'md',
  className,
}: PriceDisplayProps) {
  const formatted = currency
    ? formatCurrency(value, { compact })
    : formatNumber(value, { compact });

  return (
    <span className={cn('font-mono font-semibold tabular-nums', sizeClasses[size], className)}>
      {formatted}
    </span>
  );
}

interface ProfitDisplayProps {
  value: number | string;
  showSign?: boolean;
  size?: 'sm' | 'md' | 'lg';
  className?: string;
}

export function ProfitDisplay({
  value,
  showSign = true,
  size = 'md',
  className,
}: ProfitDisplayProps) {
  const decValue = new Decimal(value || '0');
  const isPositive = decValue.gt(0);
  const isNegative = decValue.lt(0);

  const sign = showSign && isPositive ? '+' : '';
  const formatted = formatCurrency(decValue.abs().toString());

  return (
    <span
      className={cn(
        'font-mono font-semibold tabular-nums',
        sizeClasses[size],
        isPositive && 'text-success',
        isNegative && 'text-error',
        !isPositive && !isNegative && 'text-gray-400',
        className
      )}
    >
      {isNegative && '-'}
      {sign}
      {formatted}
    </span>
  );
}

interface BalanceDisplayProps {
  amount: string | number;
  symbol: string;
  usdValue?: number | string;
  size?: 'sm' | 'md' | 'lg';
  className?: string;
}

export function BalanceDisplay({
  amount,
  symbol,
  usdValue,
  size = 'md',
  className,
}: BalanceDisplayProps) {
  const formattedAmount = formatNumber(amount, { maximumFractionDigits: 6 });

  return (
    <div className={cn('flex flex-col', className)}>
      <span className={cn('font-mono font-semibold tabular-nums text-white', sizeClasses[size])}>
        {formattedAmount} <span className="text-gray-500">{symbol}</span>
      </span>
      {usdValue !== undefined && (
        <span className="text-sm text-gray-500">
          {formatCurrency(usdValue)}
        </span>
      )}
    </div>
  );
}
