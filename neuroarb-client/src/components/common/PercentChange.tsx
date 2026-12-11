import { cn } from '@/lib/utils/cn';
import Decimal from 'decimal.js';
import { TrendingUp, TrendingDown, Minus } from 'lucide-react';
import { formatPercent } from '@/lib/utils/format';

interface PercentChangeProps {
  value: number | string;
  showIcon?: boolean;
  showBackground?: boolean;
  size?: 'sm' | 'md' | 'lg';
  className?: string;
}

const sizeClasses = {
  sm: 'text-xs',
  md: 'text-sm',
  lg: 'text-base',
};

const iconSizes = {
  sm: 'h-3 w-3',
  md: 'h-3.5 w-3.5',
  lg: 'h-4 w-4',
};

export function PercentChange({
  value,
  showIcon = true,
  showBackground = false,
  size = 'md',
  className,
}: PercentChangeProps) {
  const decValue = new Decimal(value || '0');
  const isPositive = decValue.gt(0);
  const isNegative = decValue.lt(0);
  const isZero = decValue.isZero();

  const sign = isPositive ? '+' : '';
  const formatted = formatPercent(value, { minimumFractionDigits: 2, maximumFractionDigits: 2 });

  const Icon = isPositive ? TrendingUp : isNegative ? TrendingDown : Minus;

  return (
    <span
      className={cn(
        'inline-flex items-center gap-1 font-medium',
        sizeClasses[size],
        isPositive && 'text-success',
        isNegative && 'text-error',
        isZero && 'text-gray-500',
        showBackground && [
          'px-2 py-0.5 rounded-md',
          isPositive && 'bg-success/15',
          isNegative && 'bg-error/15',
          isZero && 'bg-gray-500/15',
        ],
        className
      )}
    >
      {showIcon && <Icon className={iconSizes[size]} />}
      {sign}
      {formatted}
    </span>
  );
}

interface ChangeIndicatorProps {
  value: number | string;
  label?: string;
  showBackground?: boolean;
  className?: string;
}

export function ChangeIndicator({
  value,
  label,
  showBackground = true,
  className,
}: ChangeIndicatorProps) {
  const decValue = new Decimal(value || '0');
  const isPositive = decValue.gt(0);
  const isNegative = decValue.lt(0);

  return (
    <div
      className={cn(
        'flex items-center gap-2',
        showBackground && [
          'px-2.5 py-1.5 rounded-lg',
          isPositive && 'bg-success/10',
          isNegative && 'bg-error/10',
          !isPositive && !isNegative && 'bg-gray-500/10',
        ],
        className
      )}
    >
      <PercentChange value={value} size="sm" showIcon showBackground={false} />
      {label && <span className="text-xs text-gray-500">{label}</span>}
    </div>
  );
}
