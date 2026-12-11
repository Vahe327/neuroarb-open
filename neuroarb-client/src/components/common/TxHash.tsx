import { cn } from '@/lib/utils/cn';
import { formatTxHash } from '@/lib/utils/format';
import { getExplorerTxUrl } from '@/config/chains';
import { ExternalLink } from 'lucide-react';
import { CopyButton } from './CopyButton';
import { Tooltip } from '@/components/ui/Tooltip';
import type { Chain } from '@/types';

interface TxHashProps {
  hash: string;
  chain: Chain;
  truncate?: boolean;
  showCopy?: boolean;
  showLink?: boolean;
  className?: string;
}

export function TxHash({
  hash,
  chain,
  truncate = true,
  showCopy = true,
  showLink = true,
  className,
}: TxHashProps) {
  const explorerUrl = getExplorerTxUrl(chain, hash);
  const displayHash = truncate ? formatTxHash(hash) : hash;

  return (
    <div className={cn('inline-flex items-center gap-2', className)}>
      <Tooltip content={hash}>
        <span className="font-mono text-sm text-gray-400 hover:text-white transition-colors">
          {displayHash}
        </span>
      </Tooltip>
      {showCopy && <CopyButton text={hash} size="sm" />}
      {showLink && (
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
