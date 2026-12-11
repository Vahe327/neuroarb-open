import { useState, useCallback } from 'react';
import { Copy, Check } from 'lucide-react';
import { cn } from '@/lib/utils/cn';
import { Tooltip } from '@/components/ui/Tooltip';
import { logger } from '@/lib/logger';

interface CopyButtonProps {
  text: string;
  size?: 'sm' | 'md';
  className?: string;
}

const sizeClasses = {
  sm: 'h-3.5 w-3.5',
  md: 'h-4 w-4',
};

export function CopyButton({ text, size = 'sm', className }: CopyButtonProps) {
  const [copied, setCopied] = useState(false);

  const handleCopy = useCallback(async () => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch (error) {
      logger.error('Failed to copy:', error);
    }
  }, [text]);

  return (
    <Tooltip content={copied ? 'Copied!' : 'Copy'}>
      <button
        onClick={handleCopy}
        className={cn(
          'text-gray-500 hover:text-accent-primary transition-colors',
          className
        )}
        aria-label="Copy to clipboard"
      >
        {copied ? (
          <Check className={cn(sizeClasses[size], 'text-success')} />
        ) : (
          <Copy className={sizeClasses[size]} />
        )}
      </button>
    </Tooltip>
  );
}
