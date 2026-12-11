import { cn } from '@/lib/utils/cn';
import { chains, getChainConfig } from '@/config/chains';
import type { Chain } from '@/types';

interface ChainIconProps {
  chain: Chain;
  size?: 'sm' | 'md' | 'lg';
  showName?: boolean;
  showGlow?: boolean;
  className?: string;
}

const sizeClasses = {
  sm: 'w-5 h-5',
  md: 'w-6 h-6',
  lg: 'w-8 h-8',
};

const textSizeClasses = {
  sm: 'text-xs',
  md: 'text-sm',
  lg: 'text-base',
};

export function ChainIcon({
  chain,
  size = 'md',
  showName = false,
  showGlow = false,
  className,
}: ChainIconProps) {
  const config = getChainConfig(chain);
  if (!config) return null;

  return (
    <div className={cn('flex items-center gap-2', className)}>
      <div
        className={cn(
          'rounded-full flex items-center justify-center',
          sizeClasses[size],
          showGlow && config.glowClass
        )}
        style={{ backgroundColor: `${config.color}20` }}
      >
        <span
          className="font-bold"
          style={{
            color: config.color,
            fontSize: size === 'sm' ? '8px' : size === 'md' ? '10px' : '12px',
          }}
        >
          {config.name.charAt(0)}
        </span>
      </div>
      {showName && (
        <span className={cn('font-medium text-white', textSizeClasses[size])}>
          {config.name}
        </span>
      )}
    </div>
  );
}

export function ChainBadge({ chain, className }: { chain: Chain; className?: string }) {
  const config = getChainConfig(chain);
  if (!config) return null;

  return (
    <div
      className={cn(
        'inline-flex items-center gap-1.5 px-2 py-1 rounded-lg text-xs font-medium',
        className
      )}
      style={{
        backgroundColor: `${config.color}15`,
        color: config.color,
        border: `1px solid ${config.color}30`,
      }}
    >
      <div
        className="w-2 h-2 rounded-full"
        style={{ backgroundColor: config.color }}
      />
      {config.name}
    </div>
  );
}

export function AllChainsSelect({
  value,
  onChange,
  includeAll = true,
}: {
  value: Chain | 'all';
  onChange: (value: Chain | 'all') => void;
  includeAll?: boolean;
}) {
  return (
    <div className="flex flex-wrap gap-2 relative z-10">
      {includeAll && (
        <button
          type="button"
          onClick={() => onChange('all')}
          className={cn(
            'px-3 py-1.5 rounded-lg text-sm font-medium transition-all cursor-pointer select-none',
            value === 'all'
              ? 'bg-accent-primary/15 text-accent-primary border border-accent-primary/30'
              : 'text-gray-400 hover:text-white hover:bg-white/5'
          )}
        >
          All
        </button>
      )}
      {Object.values(chains).map((config) => (
        <button
          type="button"
          key={config.id}
          onClick={() => onChange(config.id as Chain)}
          className={cn(
            'px-3 py-1.5 rounded-lg text-sm font-medium transition-all flex items-center gap-1.5 cursor-pointer select-none',
            value === config.id
              ? 'border'
              : 'text-gray-400 hover:text-white hover:bg-white/5'
          )}
          style={
            value === config.id
              ? {
                  backgroundColor: `${config.color}15`,
                  color: config.color,
                  borderColor: `${config.color}30`,
                }
              : undefined
          }
        >
          <div
            className="w-2 h-2 rounded-full pointer-events-none"
            style={{ backgroundColor: config.color }}
          />
          {config.name}
        </button>
      ))}
    </div>
  );
}
