import { Tab } from '@headlessui/react';
import { cn } from '@/lib/utils/cn';
import type { ReactNode } from 'react';

// Legacy API (items-based)
interface TabItem {
  key: string;
  label: string;
  icon?: ReactNode;
  badge?: string | number;
  disabled?: boolean;
  content: ReactNode;
}

interface TabsProps {
  items?: TabItem[];
  defaultIndex?: number;
  onChange?: (index: number) => void;
  variant?: 'default' | 'pills';
  className?: string;
  children?: ReactNode;
}

export function Tabs({
  items,
  defaultIndex = 0,
  onChange,
  variant = 'default',
  className,
  children,
}: TabsProps) {
  // If children are provided, use composition API
  if (children) {
    return (
      <Tab.Group defaultIndex={defaultIndex} onChange={onChange}>
        <div className={className}>{children}</div>
      </Tab.Group>
    );
  }

  // Legacy items-based API
  if (!items) return null;

  return (
    <Tab.Group defaultIndex={defaultIndex} onChange={onChange}>
      <Tab.List
        className={cn(
          'flex',
          variant === 'default' && 'border-b border-border gap-1',
          variant === 'pills' && 'bg-bg-secondary rounded-xl p-1 gap-1',
          className
        )}
      >
        {items.map((item) => (
          <Tab
            key={item.key}
            disabled={item.disabled}
            className={({ selected }) =>
              cn(
                'flex items-center gap-2 px-4 py-2.5 text-sm font-medium transition-all duration-200',
                'focus:outline-none focus-visible:ring-2 focus-visible:ring-accent-primary focus-visible:ring-offset-2 focus-visible:ring-offset-bg-primary',
                item.disabled && 'opacity-50 cursor-not-allowed',
                variant === 'default' && [
                  'border-b-2 -mb-px',
                  selected
                    ? 'border-accent-primary text-accent-primary'
                    : 'border-transparent text-gray-400 hover:text-white hover:border-gray-600',
                ],
                variant === 'pills' && [
                  'rounded-lg',
                  selected
                    ? 'bg-accent-primary/15 text-accent-primary border border-accent-primary/30'
                    : 'text-gray-400 hover:text-white hover:bg-white/5',
                ]
              )
            }
          >
            {item.icon && <span className="shrink-0">{item.icon}</span>}
            {item.label}
            {item.badge !== undefined && (
              <span
                className={cn(
                  'ml-1 px-1.5 py-0.5 text-xs rounded-full',
                  'bg-accent-primary/20 text-accent-primary'
                )}
              >
                {item.badge}
              </span>
            )}
          </Tab>
        ))}
      </Tab.List>
      <Tab.Panels className="mt-4">
        {items.map((item) => (
          <Tab.Panel
            key={item.key}
            className={cn(
              'focus:outline-none',
              'animate-fade-in'
            )}
          >
            {item.content}
          </Tab.Panel>
        ))}
      </Tab.Panels>
    </Tab.Group>
  );
}

// Composition API components
export function TabsList({
  children,
  className,
}: {
  children: ReactNode;
  className?: string;
}) {
  return (
    <Tab.List
      className={cn(
        'flex gap-1',
        className
      )}
    >
      {children}
    </Tab.List>
  );
}

export function TabsTrigger({
  children,
  value: _value,
  className,
  disabled,
}: {
  children: ReactNode;
  value: string;
  className?: string;
  disabled?: boolean;
}) {
  return (
    <Tab
      disabled={disabled}
      className={({ selected }) =>
        cn(
          'flex items-center gap-2 px-4 py-2.5 text-sm font-medium transition-all duration-200',
          'focus:outline-none focus-visible:ring-2 focus-visible:ring-accent-primary',
          'border-b-2 -mb-px',
          selected
            ? 'border-accent-primary text-accent-primary'
            : 'border-transparent text-gray-400 hover:text-white hover:border-gray-600',
          disabled && 'opacity-50 cursor-not-allowed',
          className
        )
      }
    >
      {children}
    </Tab>
  );
}

export function TabsContent({
  children,
  value: _value,
  className,
}: {
  children: ReactNode;
  value: string;
  className?: string;
}) {
  return (
    <Tab.Panel
      className={cn(
        'focus:outline-none',
        'animate-fade-in',
        className
      )}
    >
      {children}
    </Tab.Panel>
  );
}

// Re-export for convenience
export { Tab };
