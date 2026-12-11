import { useState, useCallback, useEffect } from 'react';
import { cn } from '@/lib/utils/cn';
import { getTokenSymbol } from '@/lib/utils/format';
import { getTokenLogo, getCDNTokenLogo, getChainLogo } from '@/config/tokens';

interface TokenIconProps {
  symbol: string;
  chain?: string;
  address?: string;
  size?: 'xs' | 'sm' | 'md' | 'lg' | 'xl';
  className?: string;
  showChainBadge?: boolean;
}

const sizeClasses = {
  xs: 'w-5 h-5 text-[8px]',
  sm: 'w-6 h-6 text-[10px]',
  md: 'w-8 h-8 text-xs',
  lg: 'w-10 h-10 text-sm',
  xl: 'w-12 h-12 text-base',
};

const badgeSizeClasses = {
  xs: 'w-2.5 h-2.5 -right-0.5 -bottom-0.5',
  sm: 'w-3 h-3 -right-0.5 -bottom-0.5',
  md: 'w-4 h-4 -right-1 -bottom-1',
  lg: 'w-5 h-5 -right-1 -bottom-1',
  xl: 'w-6 h-6 -right-1.5 -bottom-1.5',
};

function getTokenColor(symbol: string): string {
  const colors: Record<string, string> = {
    BTC: '#F7931A',
    ETH: '#627EEA',
    USDT: '#26A17B',
    USDC: '#2775CA',
    BNB: '#F0B90B',
    TON: '#0088CC',
    SOL: '#00FFA3',
    MATIC: '#8247E5',
    AVAX: '#E84142',
    ARB: '#28A0F0',
    OP: '#FF0420',
    PEPE: '#00A86B',
    DOGE: '#C3A634',
    SHIB: '#FFA409',
    LINK: '#2A5ADA',
    UNI: '#FF007A',
    AAVE: '#B6509E',
    CAKE: '#D1884F',
    DAI: '#F5AC37',
    WETH: '#627EEA',
    WBNB: '#F0B90B',
  };

  const upperSymbol = symbol.toUpperCase();
  if (colors[upperSymbol]) return colors[upperSymbol];

  let hash = 0;
  for (let i = 0; i < symbol.length; i++) {
    hash = symbol.charCodeAt(i) + ((hash << 5) - hash);
  }

  const hue = Math.abs(hash) % 360;
  return `hsl(${hue}, 70%, 50%)`;
}

export function TokenIcon({
  symbol,
  chain,
  address,
  size = 'md',
  className,
  showChainBadge = false,
}: TokenIconProps) {
  const displaySymbol = getTokenSymbol(symbol);
  const color = getTokenColor(displaySymbol);
  // For truncated addresses (e.g. "0xAB..CD", "EQA2..."), show "?" instead of gibberish initials
  const isAddressDisplay = displaySymbol.includes('..') || displaySymbol.startsWith('0x') || displaySymbol.endsWith('...');
  const initials = isAddressDisplay ? '?' : displaySymbol.slice(0, 3).toUpperCase();

  // Compute both URLs: backend (primary) and CDN (fallback)
  const backendUrl = getTokenLogo(displaySymbol, chain, address);
  const cdnUrl = getCDNTokenLogo(displaySymbol, chain, address);
  const chainLogoUrl = chain ? getChainLogo(chain) : null;

  // Image source stage: backend -> cdn -> none (initials)
  const [imageSource, setImageSource] = useState<'backend' | 'cdn' | 'none'>(
    backendUrl ? 'backend' : (cdnUrl ? 'cdn' : 'none')
  );

  // Reset source stage when address/chain changes
  useEffect(() => {
    setImageSource(backendUrl ? 'backend' : (cdnUrl ? 'cdn' : 'none'));
  }, [address, chain, backendUrl, cdnUrl]);

  const handleImageError = useCallback(() => {
    setImageSource(prev => {
      if (prev === 'backend' && cdnUrl) return 'cdn';
      return 'none';
    });
  }, [cdnUrl]);

  // Current URL based on stage
  const currentUrl = imageSource === 'backend' ? backendUrl
    : imageSource === 'cdn' ? cdnUrl
    : null;

  const showImage = currentUrl !== null;

  return (
    <div className={cn('relative', className)}>
      {showImage ? (
        <img
          src={currentUrl!}
          alt={displaySymbol}
          className={cn(
            'rounded-full object-cover',
            sizeClasses[size],
            'bg-gray-800'
          )}
          onError={handleImageError}
          loading="lazy"
        />
      ) : (
        <div
          className={cn(
            'rounded-full flex items-center justify-center font-bold',
            sizeClasses[size]
          )}
          style={{
            backgroundColor: `${color}20`,
            border: `1.5px solid ${color}40`,
            color: color,
          }}
        >
          {initials}
        </div>
      )}

      {/* Chain badge */}
      {showChainBadge && chainLogoUrl && (
        <img
          src={chainLogoUrl}
          alt={chain}
          className={cn(
            'absolute rounded-full bg-gray-900 border border-gray-700 p-0.5',
            badgeSizeClasses[size]
          )}
          loading="lazy"
        />
      )}
    </div>
  );
}

interface NativeTokenIconProps {
  chain: string;
  size?: 'xs' | 'sm' | 'md' | 'lg' | 'xl';
  className?: string;
}

const NATIVE_TOKEN_BY_CHAIN: Record<string, string> = {
  ton: 'TON',
  bsc: 'BNB',
  arbitrum: 'ETH',
  ethereum: 'ETH',
  polygon: 'MATIC',
  avalanche: 'AVAX',
  optimism: 'ETH',
  base: 'ETH',
};

export function NativeTokenIcon({ chain, size = 'md', className }: NativeTokenIconProps) {
  const nativeSymbol = NATIVE_TOKEN_BY_CHAIN[chain.toLowerCase()] || 'ETH';
  return (
    <TokenIcon
      symbol={nativeSymbol}
      chain={chain}
      size={size}
      className={className}
    />
  );
}

export function TokenPair({
  tokens,
  addresses,
  chain,
  size = 'md',
  className,
}: {
  tokens: string[];
  addresses?: string[];
  chain?: string;
  size?: 'xs' | 'sm' | 'md' | 'lg' | 'xl';
  className?: string;
}) {
  const overlap = {
    xs: '-ml-1.5',
    sm: '-ml-2',
    md: '-ml-3',
    lg: '-ml-4',
    xl: '-ml-5',
  };

  return (
    <div className={cn('flex items-center', className)}>
      {tokens.map((token, index) => (
        <div
          key={token}
          className={cn(
            index > 0 && overlap[size],
            'relative',
            index === 0 ? 'z-20' : index === 1 ? 'z-10' : 'z-0'
          )}
        >
          <TokenIcon
            symbol={token}
            chain={chain}
            address={addresses?.[index]}
            size={size}
            className="ring-2 ring-gray-900"
          />
        </div>
      ))}
    </div>
  );
}

// Chain icon component
export function ChainIcon({
  chain,
  size = 'md',
  className,
}: {
  chain: string;
  size?: 'xs' | 'sm' | 'md' | 'lg' | 'xl';
  className?: string;
}) {
  const [imageError, setImageError] = useState(false);
  const chainLogoUrl = getChainLogo(chain);

  const chainColors: Record<string, string> = {
    ton: '#0088CC',
    bsc: '#F0B90B',
    arbitrum: '#28A0F0',
    ethereum: '#627EEA',
    polygon: '#8247E5',
    avalanche: '#E84142',
    optimism: '#FF0420',
    base: '#0052FF',
  };

  const color = chainColors[chain.toLowerCase()] || '#627EEA';
  const initials = chain.slice(0, 3).toUpperCase();

  if (chainLogoUrl && !imageError) {
    return (
      <img
        src={chainLogoUrl}
        alt={chain}
        className={cn('rounded-lg object-contain', sizeClasses[size], className)}
        onError={() => setImageError(true)}
        loading="lazy"
      />
    );
  }

  return (
    <div
      className={cn(
        'rounded-lg flex items-center justify-center font-bold',
        sizeClasses[size],
        className
      )}
      style={{
        backgroundColor: `${color}20`,
        color: color,
      }}
    >
      {initials}
    </div>
  );
}
