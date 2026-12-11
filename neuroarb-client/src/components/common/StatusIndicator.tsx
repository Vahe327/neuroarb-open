import { cn } from '@/lib/utils/cn';
import { Tooltip } from '@/components/ui/Tooltip';

type Status = 'online' | 'offline' | 'connecting' | 'warning' | 'error';

interface StatusIndicatorProps {
  status: Status;
  label?: string;
  showLabel?: boolean;
  pulse?: boolean;
  size?: 'sm' | 'md' | 'lg';
  className?: string;
}

const statusConfig: Record<
  Status,
  { color: string; label: string; pulse: boolean }
> = {
  online: { color: '#00FFA3', label: 'Online', pulse: true },
  offline: { color: '#FF3B5C', label: 'Offline', pulse: false },
  connecting: { color: '#FFB800', label: 'Connecting', pulse: true },
  warning: { color: '#FFB800', label: 'Warning', pulse: false },
  error: { color: '#FF3B5C', label: 'Error', pulse: true },
};

const sizeClasses = {
  sm: 'w-2 h-2',
  md: 'w-2.5 h-2.5',
  lg: 'w-3 h-3',
};

const textSizes = {
  sm: 'text-xs',
  md: 'text-sm',
  lg: 'text-base',
};

export function StatusIndicator({
  status,
  label,
  showLabel = false,
  pulse,
  size = 'md',
  className,
}: StatusIndicatorProps) {
  const config = statusConfig[status];
  const shouldPulse = pulse ?? config.pulse;
  const displayLabel = label || config.label;

  const dot = (
    <span
      className={cn(
        'rounded-full inline-block',
        sizeClasses[size],
        shouldPulse && 'animate-pulse'
      )}
      style={{
        backgroundColor: config.color,
        boxShadow: shouldPulse ? `0 0 8px ${config.color}` : undefined,
      }}
    />
  );

  if (showLabel) {
    return (
      <div className={cn('flex items-center gap-2', className)}>
        {dot}
        <span className={cn('text-gray-300', textSizes[size])}>{displayLabel}</span>
      </div>
    );
  }

  return (
    <Tooltip content={displayLabel}>
      <span className={cn('inline-flex', className)}>{dot}</span>
    </Tooltip>
  );
}

interface ConnectionStatusProps {
  isConnected: boolean;
  isConnecting?: boolean;
  label?: string;
  className?: string;
}

export function ConnectionStatus({
  isConnected,
  isConnecting,
  label,
  className,
}: ConnectionStatusProps) {
  let status: Status = 'offline';
  if (isConnecting) status = 'connecting';
  else if (isConnected) status = 'online';

  return (
    <StatusIndicator
      status={status}
      label={label}
      showLabel={!!label}
      className={className}
    />
  );
}
