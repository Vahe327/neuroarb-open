import { cn } from '@/lib/utils/cn';
import { Shield, ShieldAlert, ShieldCheck, ShieldX } from 'lucide-react';
import { Tooltip } from '@/components/ui/Tooltip';

interface SafetyBadgeProps {
  score: number;
  showLabel?: boolean;
  showProgress?: boolean;
  size?: 'sm' | 'md' | 'lg';
  className?: string;
}

function getSafetyLevel(score: number): {
  level: 'high' | 'medium' | 'low' | 'danger';
  label: string;
  color: string;
  Icon: typeof Shield;
} {
  if (score >= 80) {
    return { level: 'high', label: 'High Safety', color: '#00FFA3', Icon: ShieldCheck };
  }
  if (score >= 60) {
    return { level: 'medium', label: 'Medium Safety', color: '#FFB800', Icon: Shield };
  }
  if (score >= 40) {
    return { level: 'low', label: 'Low Safety', color: '#FF9500', Icon: ShieldAlert };
  }
  return { level: 'danger', label: 'Dangerous', color: '#FF3B5C', Icon: ShieldX };
}

const sizeClasses = {
  sm: 'text-xs',
  md: 'text-sm',
  lg: 'text-base',
};

const iconSizes = {
  sm: 'h-3.5 w-3.5',
  md: 'h-4 w-4',
  lg: 'h-5 w-5',
};

export function SafetyBadge({
  score,
  showLabel = false,
  showProgress = false,
  size = 'md',
  className,
}: SafetyBadgeProps) {
  const { level, label, color, Icon } = getSafetyLevel(score);

  const content = (
    <div
      className={cn(
        'inline-flex items-center gap-1.5 font-medium',
        sizeClasses[size],
        className
      )}
      style={{ color }}
      data-safety-level={level}
    >
      <Icon className={iconSizes[size]} />
      {showLabel && <span>{label}</span>}
      <span className="font-mono">{score}</span>
      {showProgress && (
        <div className="w-12 h-1.5 bg-bg-tertiary rounded-full overflow-hidden">
          <div
            className="h-full rounded-full transition-all duration-300"
            style={{ width: `${score}%`, backgroundColor: color }}
          />
        </div>
      )}
    </div>
  );

  if (!showLabel) {
    return <Tooltip content={label}>{content}</Tooltip>;
  }

  return content;
}

export function SafetyScoreBar({
  score,
  className,
}: {
  score: number;
  className?: string;
}) {
  const { color, label } = getSafetyLevel(score);

  return (
    <div className={cn('w-full', className)}>
      <div className="flex items-center justify-between mb-1.5">
        <span className="text-xs text-gray-500">Safety Score</span>
        <span className="text-xs font-medium" style={{ color }}>
          {score}/100 · {label}
        </span>
      </div>
      <div className="h-2 bg-bg-tertiary rounded-full overflow-hidden">
        <div
          className="h-full rounded-full transition-all duration-500"
          style={{
            width: `${score}%`,
            background: `linear-gradient(90deg, ${color}80, ${color})`,
            boxShadow: `0 0 10px ${color}50`,
          }}
        />
      </div>
    </div>
  );
}
