import { useState, type ReactNode } from 'react';
import { ChevronDown } from 'lucide-react';
import { cn } from '@/lib/utils/cn';

interface CollapsiblePanelProps {
  title: string;
  icon?: ReactNode;
  badge?: string | number;
  defaultOpen?: boolean;
  children: ReactNode;
  className?: string;
}

export function CollapsiblePanel({
  title,
  icon,
  badge,
  defaultOpen = false,
  children,
  className,
}: CollapsiblePanelProps) {
  const [isOpen, setIsOpen] = useState(defaultOpen);

  return (
    <div
      className={cn(
        'rounded-2xl border border-border bg-gradient-to-b from-bg-card/80 to-bg-card/95 backdrop-blur-xl overflow-hidden transition-all duration-300',
        isOpen && 'border-accent-primary/20 shadow-[0_0_20px_rgba(0,212,255,0.05)]',
        className
      )}
    >
      {/* Header — clickable */}
      <button
        type="button"
        onClick={() => setIsOpen(!isOpen)}
        className="w-full flex items-center justify-between px-5 py-4 cursor-pointer select-none group"
      >
        <div className="flex items-center gap-3">
          {icon && (
            <div className="text-accent-primary">{icon}</div>
          )}
          <span className="text-sm font-semibold text-white group-hover:text-accent-primary transition-colors">
            {title}
          </span>
          {badge !== undefined && (
            <span className="px-2 py-0.5 text-xs font-medium rounded-full bg-accent-primary/15 text-accent-primary">
              {badge}
            </span>
          )}
        </div>
        <ChevronDown
          className={cn(
            'h-4 w-4 text-gray-400 transition-transform duration-300',
            isOpen && 'rotate-180'
          )}
        />
      </button>

      {/* Content — animated */}
      <div
        className={cn(
          'transition-all duration-300 ease-in-out',
          isOpen ? 'max-h-[800px] opacity-100' : 'max-h-0 opacity-0'
        )}
      >
        <div className="px-5 pb-5 border-t border-border/30">
          {children}
        </div>
      </div>
    </div>
  );
}
