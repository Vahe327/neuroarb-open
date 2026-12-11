import { useParams, Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { useChainBalance } from '@/lib/hooks/useBalances';
import { chains, getExplorerAddressUrl } from '@/config/chains';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Table } from '@/components/ui/Table';
import { Skeleton } from '@/components/ui/Skeleton';
import { ErrorState, EmptyState } from '@/components/ui/EmptyState';
import { TokenIcon } from '@/components/common/TokenIcon';
import { PercentChange } from '@/components/common/PercentChange';
import { AddressDisplay } from '@/components/common/AddressDisplay';
import { formatCurrency, formatNumber } from '@/lib/utils/format';
import { ArrowLeft, ExternalLink, Wallet } from 'lucide-react';
import type { Chain, TokenBalance } from '@/types';

export function ChainBalancePage() {
  const { t } = useTranslation('balances');
  const { chain } = useParams<{ chain: Chain }>();
  const { balance, isLoading, isError, refetch } = useChainBalance(chain as Chain);

  const config = chain ? chains[chain] : undefined;

  if (!config) {
    return (
      <ErrorState
        title={t('chain.invalidChain')}
        description={t('chain.invalidChainDesc')}
      />
    );
  }

  if (isError) {
    return (
      <ErrorState
        title={t('chain.failedToLoad')}
        description={t('chain.failedToLoadDesc')}
        onRetry={refetch}
      />
    );
  }

  const columns = [
    {
      key: 'token',
      header: t('token.token'),
      render: (item: TokenBalance) => (
        <div className="flex items-center gap-3">
          <TokenIcon symbol={item.symbol} chain={chain} address={item.token} size="sm" />
          <div>
            <p className="font-medium text-white">{item.symbol}</p>
            <p className="text-xs text-gray-500 truncate max-w-[120px]">
              {item.token}
            </p>
          </div>
        </div>
      ),
    },
    {
      key: 'balance',
      header: t('token.balance'),
      align: 'right' as const,
      render: (item: TokenBalance) => (
        <span className="font-mono text-white">
          {formatNumber(item.balance, { maximumFractionDigits: 6 })}
        </span>
      ),
    },
    {
      key: 'price',
      header: t('token.price'),
      align: 'right' as const,
      render: (item: TokenBalance) => (
        <span className="font-mono text-gray-400">
          {formatCurrency(item.price, { minimumFractionDigits: 2, maximumFractionDigits: 6 })}
        </span>
      ),
    },
    {
      key: 'change',
      header: t('token.change24h'),
      align: 'right' as const,
      render: (item: TokenBalance) => (
        <PercentChange value={item.change24h} showIcon showBackground />
      ),
    },
    {
      key: 'value',
      header: t('token.value'),
      align: 'right' as const,
      render: (item: TokenBalance) => (
        <span className="font-mono font-semibold text-white">
          {formatCurrency(item.balanceUsd)}
        </span>
      ),
    },
  ];

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex items-center gap-4">
        <Link
          to="/balances"
          className="p-2 rounded-lg hover:bg-white/5 transition-colors"
        >
          <ArrowLeft className="h-5 w-5 text-gray-400" />
        </Link>
        <div className="flex items-center gap-3 flex-1">
          <div
            className="w-12 h-12 rounded-xl flex items-center justify-center font-bold text-lg"
            style={{ backgroundColor: `${config.color}15`, color: config.color }}
          >
            {config.name.charAt(0)}
          </div>
          <div>
            <h1 className="text-xl sm:text-2xl font-bold text-white">{config.name}</h1>
            <p className="text-gray-500 text-sm">{t('tokenBalances')}</p>
          </div>
        </div>
        {balance && (
          <div className="text-right">
            <p className="text-sm text-gray-500">{t('totalValue')}</p>
            <p className="text-xl sm:text-2xl font-bold text-white font-mono">
              {formatCurrency(balance.totalUsd)}
            </p>
          </div>
        )}
      </div>

      {/* Wallet info */}
      {balance && (
        <Card padding="sm">
          <div className="flex flex-wrap items-center justify-between gap-4">
            <div className="flex items-center gap-2">
              <Wallet className="h-4 w-4 text-gray-500" />
              <span className="text-sm text-gray-500">{t('chain.wallet')}:</span>
              <AddressDisplay
                address={balance.walletAddress || ''}
                chain={chain as Chain}
                truncateChars={8}
              />
              {balance.walletAddress && (
                <a
                  href={getExplorerAddressUrl(chain as Chain, balance.walletAddress)}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="p-1 rounded hover:bg-white/10 transition-colors"
                >
                  <ExternalLink className="h-3.5 w-3.5 text-gray-500 hover:text-accent-primary" />
                </a>
              )}
            </div>
            <div className="flex items-center gap-2">
              <span className="text-sm text-gray-500">{t('chain.gas')}:</span>
              <span className="font-mono text-white">
                {formatNumber(balance.gasBalance, { maximumFractionDigits: 4 })} {config.nativeToken}
              </span>
              <span className="text-gray-500">
                ({formatCurrency(balance.gasBalanceUsd)})
              </span>
            </div>
          </div>
        </Card>
      )}

      {/* Tokens table */}
      <Card>
        <CardHeader>
          <CardTitle>{t('chain.tokens')}</CardTitle>
        </CardHeader>
        {isLoading ? (
          <div className="space-y-4 p-4">
            {Array.from({ length: 5 }).map((_, i) => (
              <div key={i} className="flex items-center gap-4">
                <Skeleton className="w-8 h-8 rounded-full" />
                <div className="flex-1">
                  <Skeleton className="h-4 w-24 mb-1" />
                  <Skeleton className="h-3 w-32" />
                </div>
                <Skeleton className="h-4 w-20" />
              </div>
            ))}
          </div>
        ) : balance?.tokens.length === 0 ? (
          <EmptyState
            icon={<Wallet className="h-12 w-12" />}
            title={t('empty.title')}
            description={t('chain.noTokens')}
          />
        ) : (
          <Table
            columns={columns}
            data={balance?.tokens || []}
            keyExtractor={(item) => item.token}
          />
        )}
      </Card>
    </div>
  );
}
