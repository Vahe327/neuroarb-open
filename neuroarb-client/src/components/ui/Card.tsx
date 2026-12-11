import { forwardRef, type HTMLAttributes } from 'react';
import { cva, type VariantProps } from 'class-variance-authority';
import { cn } from '@/lib/utils/cn';

const cardVariants = cva(
  [
    'rounded-2xl border transition-all duration-300',
    'bg-gradient-to-b from-bg-card/80 to-bg-card/95',
    'backdrop-blur-xl',
  ].join(' '),
  {
    variants: {
      variant: {
        default: 'border-border hover:border-accent-primary/30 hover:shadow-card-hover',
        bordered: 'border-border',
        glow: [
          'border-accent-primary/20',
          'shadow-[0_0_0_1px_rgba(0,212,255,0.1),0_0_20px_rgba(0,212,255,0.1),0_0_40px_rgba(0,212,255,0.05)]',
        ].join(' '),
        gradient: 'border-0 p-[1px] bg-gradient-to-br from-accent-primary via-accent-secondary to-neon-pink',
        stats: [
          'border-border relative overflow-hidden',
          'before:absolute before:top-0 before:left-0 before:right-0 before:h-[3px]',
          'before:bg-gradient-to-r before:from-accent-primary before:via-accent-secondary before:to-neon-pink',
          'after:absolute after:top-[-50%] after:right-[-50%] after:w-full after:h-full',
          'after:bg-[radial-gradient(circle,rgba(0,212,255,0.08)_0%,transparent_70%)]',
          'after:pointer-events-none',
        ].join(' '),
      },
      padding: {
        none: 'p-0',
        sm: 'p-4',
        md: 'p-5',
        lg: 'p-6',
      },
      hover: {
        none: '',
        lift: 'hover:-translate-y-1',
        glow: 'hover:shadow-card-hover hover:border-accent-primary/30',
      },
    },
    defaultVariants: {
      variant: 'default',
      padding: 'md',
      hover: 'none',
    },
  }
);

export interface CardProps
  extends HTMLAttributes<HTMLDivElement>,
    VariantProps<typeof cardVariants> {}

export const Card = forwardRef<HTMLDivElement, CardProps>(
  ({ className, variant, padding, hover, children, ...props }, ref) => {
    if (variant === 'gradient') {
      return (
        <div
          ref={ref}
          className={cn(cardVariants({ variant, padding: 'none', hover }), className)}
          {...props}
        >
          <div className={cn('rounded-2xl bg-bg-card h-full', padding && `p-${padding === 'sm' ? '4' : padding === 'md' ? '5' : padding === 'lg' ? '6' : '0'}`)}>
            {children}
          </div>
        </div>
      );
    }

    return (
      <div
        ref={ref}
        className={cn(cardVariants({ variant, padding, hover }), className)}
        {...props}
      >
        {children}
      </div>
    );
  }
);

Card.displayName = 'Card';

export function CardHeader({
  className,
  children,
  ...props
}: HTMLAttributes<HTMLDivElement>) {
  return (
    <div
      className={cn('flex items-center justify-between mb-4', className)}
      {...props}
    >
      {children}
    </div>
  );
}

export function CardTitle({
  className,
  children,
  ...props
}: HTMLAttributes<HTMLHeadingElement>) {
  return (
    <h3
      className={cn('text-lg font-semibold text-white', className)}
      {...props}
    >
      {children}
    </h3>
  );
}

export function CardDescription({
  className,
  children,
  ...props
}: HTMLAttributes<HTMLParagraphElement>) {
  return (
    <p className={cn('text-sm text-gray-500', className)} {...props}>
      {children}
    </p>
  );
}

export function CardContent({
  className,
  children,
  ...props
}: HTMLAttributes<HTMLDivElement>) {
  return (
    <div className={cn('', className)} {...props}>
      {children}
    </div>
  );
}

export function CardFooter({
  className,
  children,
  ...props
}: HTMLAttributes<HTMLDivElement>) {
  return (
    <div
      className={cn('flex items-center mt-4 pt-4 border-t border-border', className)}
      {...props}
    >
      {children}
    </div>
  );
}
