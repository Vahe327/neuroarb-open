import { Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { useBalances } from '@/lib/hooks/useBalances';
import { chains, getSupportedChains } from '@/config/chains';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Skeleton } from '@/components/ui/Skeleton';
import { formatCurrency } from '@/lib/utils/format';
import { ArrowRight, ExternalLink } from 'lucide-react';
import type { Chain } from '@/types';

function ChainBalanceCard({
  chain,
  balance,
  isLoading,
  index,
}: {
  chain: Chain;
  balance: string;
  isLoading: boolean;
  index: number;
}) {
  const config = chains[chain];
  if (!config) return null;

  if (isLoading) {
    return (
      <div className="p-4 rounded-xl border border-border bg-bg-card">
        <Skeleton className="h-4 w-16 mb-3" />
        <Skeleton className="h-8 w-24" />
      </div>
    );
  }

  return (
    <Link
      to={`/balances/${chain}`}
      className={cn(
        'p-4 rounded-xl border border-border bg-bg-card',
        'hover:border-opacity-50 hover:shadow-lg',
        'transition-all duration-300 group',
        'opacity-0 animate-slide-up'
      )}
      style={{
        borderColor: `${config.color}30`,
        animationDelay: `${index * 100}ms`,
        animationFillMode: 'forwards',
      }}
    >
      <div className="flex items-center justify-between mb-3">
        <div className="flex items-center gap-2">
          <div
            className="w-8 h-8 rounded-lg flex items-center justify-center text-sm font-bold"
            style={{ backgroundColor: `${config.color}15`, color: config.color }}
          >
            {config.name.charAt(0)}
          </div>
          <span className="font-medium text-white">{config.name}</span>
        </div>
        <ExternalLink
          className="h-4 w-4 text-gray-500 opacity-0 group-hover:opacity-100 transition-opacity"
        />
      </div>
      <p className="number-md text-white">{formatCurrency(balance)}</p>
    </Link>
  );
}

export function ChainBalances() {
  const { t } = useTranslation('dashboard');
  const { balances, isLoading } = useBalances();

  const chainList = getSupportedChains() as Chain[];

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('chainBalances.title')}</CardTitle>
        <Link
          to="/balances"
          className="text-sm text-accent-primary hover:underline flex items-center gap-1"
        >
          {t('chainBalances.chains')}
          <ArrowRight className="h-3 w-3" />
        </Link>
      </CardHeader>

      <div className="grid grid-cols-2 gap-3">
        {chainList.map((chain, index) => (
          <ChainBalanceCard
            key={chain}
            chain={chain}
            balance={balances[chain]?.totalUsd ?? '0'}
            isLoading={isLoading}
            index={index}
          />
        ))}
      </div>
    </Card>
  );
}
