import { cva, type VariantProps } from 'class-variance-authority';
import { cn } from '@/lib/utils/cn';

const badgeVariants = cva(
  'inline-flex items-center font-semibold transition-colors',
  {
    variants: {
      variant: {
        default: 'bg-bg-elevated text-gray-300 border border-border',
        success: 'bg-success/15 text-success border border-success/30',
        error: 'bg-error/15 text-error border border-error/30',
        warning: 'bg-warning/15 text-warning border border-warning/30',
        info: 'bg-accent-primary/15 text-accent-primary border border-accent-primary/30',
        purple: 'bg-accent-secondary/15 text-accent-secondary border border-accent-secondary/30',
      },
      size: {
        sm: 'text-xs px-2 py-0.5 rounded-md gap-1',
        md: 'text-xs px-2.5 py-1 rounded-lg gap-1.5',
        lg: 'text-sm px-3 py-1.5 rounded-lg gap-2',
      },
    },
    defaultVariants: {
      variant: 'default',
      size: 'md',
    },
  }
);

export interface BadgeProps
  extends React.HTMLAttributes<HTMLSpanElement>,
    VariantProps<typeof badgeVariants> {
  dot?: boolean;
  pulse?: boolean;
  icon?: React.ReactNode;
}

export function Badge({
  className,
  variant,
  size,
  dot,
  pulse,
  icon,
  children,
  ...props
}: BadgeProps) {
  return (
    <span className={cn(badgeVariants({ variant, size }), className)} {...props}>
      {dot && (
        <span
          className={cn(
            'w-1.5 h-1.5 rounded-full bg-current',
            pulse && 'animate-pulse'
          )}
        />
      )}
      {icon && <span className="shrink-0">{icon}</span>}
      {children}
    </span>
  );
}

export function StatusBadge({
  status,
  children,
  ...props
}: {
  status: 'online' | 'offline' | 'connecting' | 'pending' | 'success' | 'error';
  children?: React.ReactNode;
} & Omit<BadgeProps, 'variant' | 'dot' | 'pulse'>) {
  const config = {
    online: { variant: 'success' as const, pulse: true },
    offline: { variant: 'error' as const, pulse: false },
    connecting: { variant: 'warning' as const, pulse: true },
    pending: { variant: 'warning' as const, pulse: true },
    success: { variant: 'success' as const, pulse: false },
    error: { variant: 'error' as const, pulse: false },
  };

  const { variant, pulse } = config[status];

  return (
    <Badge variant={variant} dot pulse={pulse} {...props}>
      {children || status.charAt(0).toUpperCase() + status.slice(1)}
    </Badge>
  );
}
