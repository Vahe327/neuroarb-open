import { forwardRef, type ButtonHTMLAttributes } from 'react';
import { cva, type VariantProps } from 'class-variance-authority';
import { cn } from '@/lib/utils/cn';
import { Loader2 } from 'lucide-react';

const buttonVariants = cva(
  'inline-flex items-center justify-center font-semibold transition-all duration-300 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-offset-2 focus-visible:ring-offset-bg-primary disabled:pointer-events-none disabled:opacity-50',
  {
    variants: {
      variant: {
        primary: [
          'relative overflow-hidden text-white rounded-xl',
          'bg-gradient-to-r from-accent-primary to-accent-secondary',
          'hover:shadow-glow-md hover:-translate-y-0.5',
          'active:translate-y-0',
          'focus-visible:ring-accent-primary',
        ].join(' '),
        secondary: [
          'bg-bg-elevated text-white rounded-xl border border-border',
          'hover:bg-bg-card-hover hover:border-accent-primary/50',
          'focus-visible:ring-accent-primary',
        ].join(' '),
        outline: [
          'bg-transparent text-gray-400 rounded-xl border border-border',
          'hover:bg-accent-primary/10 hover:text-accent-primary hover:border-accent-primary',
          'focus-visible:ring-accent-primary',
        ].join(' '),
        ghost: [
          'bg-transparent text-gray-400 rounded-xl',
          'hover:bg-white/5 hover:text-white',
          'focus-visible:ring-white/20',
        ].join(' '),
        danger: [
          'relative overflow-hidden text-white rounded-xl',
          'bg-gradient-to-r from-error to-neon-pink',
          'hover:shadow-glow-pink hover:-translate-y-0.5',
          'active:translate-y-0',
          'focus-visible:ring-error',
        ].join(' '),
        success: [
          'relative overflow-hidden text-white rounded-xl',
          'bg-gradient-to-r from-success to-accent-primary',
          'hover:shadow-glow-green hover:-translate-y-0.5',
          'active:translate-y-0',
          'focus-visible:ring-success',
        ].join(' '),
      },
      size: {
        sm: 'h-8 px-3 text-sm gap-1.5',
        md: 'h-10 px-4 text-sm gap-2',
        lg: 'h-12 px-6 text-base gap-2',
        icon: 'h-10 w-10',
        'icon-sm': 'h-8 w-8',
        'icon-lg': 'h-12 w-12',
      },
    },
    defaultVariants: {
      variant: 'primary',
      size: 'md',
    },
  }
);

export interface ButtonProps
  extends ButtonHTMLAttributes<HTMLButtonElement>,
    VariantProps<typeof buttonVariants> {
  isLoading?: boolean;
  loading?: boolean; // alias for isLoading
  leftIcon?: React.ReactNode;
  rightIcon?: React.ReactNode;
}

export const Button = forwardRef<HTMLButtonElement, ButtonProps>(
  (
    {
      className,
      variant,
      size,
      isLoading,
      loading,
      leftIcon,
      rightIcon,
      children,
      disabled,
      ...props
    },
    ref
  ) => {
    const isLoadingState = isLoading || loading;
    return (
      <button
        ref={ref}
        className={cn(buttonVariants({ variant, size }), className)}
        disabled={disabled || isLoadingState}
        {...props}
      >
        {isLoadingState ? (
          <Loader2 className="h-4 w-4 animate-spin" />
        ) : leftIcon ? (
          <span className="shrink-0">{leftIcon}</span>
        ) : null}
        {children}
        {rightIcon && !isLoadingState && <span className="shrink-0">{rightIcon}</span>}
      </button>
    );
  }
);

Button.displayName = 'Button';
