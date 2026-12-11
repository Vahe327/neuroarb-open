import { cn } from '@/lib/utils/cn';
import { formatAddress } from '@/lib/utils/format';
import { getExplorerAddressUrl } from '@/config/chains';
import { ExternalLink } from 'lucide-react';
import { CopyButton } from './CopyButton';
import { Tooltip } from '@/components/ui/Tooltip';
import type { Chain } from '@/types';

interface AddressDisplayProps {
  address: string;
  chain?: Chain;
  truncate?: boolean;
  truncateChars?: number;
  showCopy?: boolean;
  showLink?: boolean;
  className?: string;
}

export function AddressDisplay({
  address,
  chain,
  truncate = true,
  truncateChars = 6,
  showCopy = true,
  showLink = true,
  className,
}: AddressDisplayProps) {
  const explorerUrl = chain ? getExplorerAddressUrl(chain, address) : null;
  const displayAddress = truncate ? formatAddress(address, truncateChars) : address;

  return (
    <div className={cn('inline-flex items-center gap-2', className)}>
      <Tooltip content={address}>
        <span className="font-mono text-sm text-gray-400 hover:text-white transition-colors">
          {displayAddress}
        </span>
      </Tooltip>
      {showCopy && <CopyButton text={address} size="sm" />}
      {showLink && explorerUrl && (
        <a
          href={explorerUrl}
          target="_blank"
          rel="noopener noreferrer"
          className="text-gray-500 hover:text-accent-primary transition-colors"
          aria-label="View on explorer"
        >
          <ExternalLink className="h-3.5 w-3.5" />
        </a>
      )}
    </div>
  );
}
