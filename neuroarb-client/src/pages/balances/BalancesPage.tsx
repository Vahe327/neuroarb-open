import { Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import { useBalances } from '@/lib/hooks/useBalances';
import { chains } from '@/config/chains';
import { isNativeToken } from '@/config/tokens';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Skeleton } from '@/components/ui/Skeleton';
import { TokenIcon, ChainIcon, NativeTokenIcon } from '@/components/common/TokenIcon';
import { PercentChange } from '@/components/common/PercentChange';
import { formatCurrency, formatNumber } from '@/lib/utils/format';
import { ExternalLink, Wallet, Fuel, Coins, TrendingUp, TrendingDown } from 'lucide-react';
import type { Chain, ChainBalance, TokenBalance } from '@/types';

// Separate native token from other tokens
function separateTokens(tokens: TokenBalance[], chain: Chain): {
  nativeToken: TokenBalance | null;
  otherTokens: TokenBalance[];
} {
  let nativeToken: TokenBalance | null = null;
  const otherTokens: TokenBalance[] = [];

  for (const token of tokens) {
    if (isNativeToken(token.symbol, chain)) {
      // Keep the one with highest balance as native
      if (!nativeToken || new Decimal(token.balanceUsd || '0').gt(new Decimal(nativeToken.balanceUsd || '0'))) {
        if (nativeToken) otherTokens.push(nativeToken);
        nativeToken = token;
      } else {
        otherTokens.push(token);
      }
    } else {
      otherTokens.push(token);
    }
  }

  return { nativeToken, otherTokens };
}

function NativeTokenSection({
  token,
  chain,
  gasBalance,
  gasBalanceUsd,
}: {
  token: TokenBalance | null;
  chain: Chain;
  gasBalance: string;
  gasBalanceUsd: string;
}) {
  const { t } = useTranslation('balances');
  const config = chains[chain];

  // If no native token from tokens array, use gas balance
  const displayBalance = token?.balance || gasBalance || '0';
  const displayBalanceUsd = token?.balanceUsd || gasBalanceUsd || '0';
  const displaySymbol = token?.symbol || config.nativeToken;
  const change24h = token?.change24h || '0';

  return (
    <div
      className="rounded-xl p-4 mb-4"
      style={{
        background: `linear-gradient(135deg, ${config.color}15 0%, ${config.color}05 100%)`,
        border: `1px solid ${config.color}30`,
      }}
    >
      <div className="flex items-center justify-between">
        <div className="flex items-center gap-3">
          <div className="relative">
            <NativeTokenIcon chain={chain} size="lg" />
            <div
              className="absolute -bottom-1 -right-1 w-5 h-5 rounded-full flex items-center justify-center"
              style={{ backgroundColor: config.color }}
            >
              <Fuel className="w-3 h-3 text-white" />
            </div>
          </div>
          <div>
            <div className="flex items-center gap-2">
              <span className="font-semibold text-white text-lg">{displaySymbol}</span>
              <span
                className="text-xs px-2 py-0.5 rounded-full"
                style={{ backgroundColor: `${config.color}30`, color: config.color }}
              >
                {t('chain.native')}
              </span>
            </div>
            <p className="text-sm text-gray-400">
              {formatNumber(displayBalance, { maximumFractionDigits: 6 })} {displaySymbol}
            </p>
          </div>
        </div>
        <div className="text-right">
          <p className="text-xl font-bold font-mono text-white">
            {formatCurrency(displayBalanceUsd)}
          </p>
          {!new Decimal(change24h).isZero() && (
            <PercentChange value={change24h} size="sm" />
          )}
        </div>
      </div>
    </div>
  );
}

function TokenRow({ token, chain }: { token: TokenBalance; chain: Chain }) {
  const change24h = new Decimal(token.change24h || '0');
  const isPositive = change24h.gt(0);
  const isNegative = change24h.lt(0);

  return (
    <div className="flex items-center gap-3 py-3 border-b border-gray-800/50 last:border-0 hover:bg-gray-800/30 -mx-2 px-2 rounded-lg transition-colors">
      <TokenIcon
        symbol={token.symbol}
        chain={chain}
        address={token.token}
        size="md"
        showChainBadge={false}
      />
      <div className="flex-1 min-w-0">
        <div className="flex items-center gap-2">
          <p className="font-medium text-white truncate">{token.symbol}</p>
          {isPositive && <TrendingUp className="w-3 h-3 text-green-500" />}
          {isNegative && <TrendingDown className="w-3 h-3 text-red-500" />}
        </div>
        <p className="text-xs text-gray-500 truncate">
          {formatNumber(token.balance, { maximumFractionDigits: 4 })} {token.symbol}
        </p>
      </div>
      <div className="text-right">
        <p className="font-mono text-white font-medium">
          {formatCurrency(token.balanceUsd)}
        </p>
        {!change24h.isZero() && (
          <PercentChange value={token.change24h} size="sm" />
        )}
      </div>
    </div>
  );
}

function ChainBalanceCard({
  chain,
  chainBalance,
  isLoading,
}: {
  chain: Chain;
  chainBalance: ChainBalance | null;
  isLoading: boolean;
}) {
  const { t } = useTranslation('balances');
  const config = chains[chain];

  // Show skeleton only while actually loading
  if (isLoading) {
    return (
      <Card className="overflow-hidden">
        <div className="p-5">
          <div className="flex items-center gap-3 mb-4">
            <Skeleton className="w-12 h-12 rounded-xl" />
            <div>
              <Skeleton className="h-5 w-24 mb-1" />
              <Skeleton className="h-3 w-16" />
            </div>
          </div>
          <Skeleton className="h-8 w-32 mb-4" />
          <div className="rounded-xl bg-gray-800/30 p-4 mb-4">
            <div className="flex items-center gap-3">
              <Skeleton className="w-10 h-10 rounded-full" />
              <div className="flex-1">
                <Skeleton className="h-4 w-16 mb-1" />
                <Skeleton className="h-3 w-24" />
              </div>
              <Skeleton className="h-6 w-20" />
            </div>
          </div>
          <div className="space-y-3">
            {Array.from({ length: 3 }).map((_, i) => (
              <div key={i} className="flex items-center gap-3">
                <Skeleton className="w-8 h-8 rounded-full" />
                <div className="flex-1">
                  <Skeleton className="h-4 w-16 mb-1" />
                  <Skeleton className="h-3 w-24" />
                </div>
                <Skeleton className="h-4 w-20" />
              </div>
            ))}
          </div>
        </div>
      </Card>
    );
  }

  // Show empty state if no data (not loading anymore)
  if (!chainBalance) {
    return (
      <Card className="overflow-hidden">
        <div
          className="p-5"
          style={{
            background: `linear-gradient(180deg, ${config.color}10 0%, transparent 100%)`,
          }}
        >
          <div className="flex items-center gap-3 mb-4">
            <ChainIcon chain={chain} size="lg" />
            <div>
              <h3 className="font-bold text-white text-lg">{config.name}</h3>
              <p className="text-xs text-gray-500">{config.symbol}</p>
            </div>
          </div>
          <div className="text-2xl font-bold text-white font-mono mb-4">
            {formatCurrency('0')}
          </div>
          <div className="text-center py-8 text-gray-500">
            <Wallet className="w-12 h-12 mx-auto mb-3 opacity-30" />
            <p className="text-sm">{t('chain.noWallet')}</p>
            <p className="text-xs mt-1 text-gray-600">{t('chain.addWallet')}</p>
          </div>
        </div>
      </Card>
    );
  }

  const { nativeToken, otherTokens } = separateTokens(chainBalance.tokens, chainBalance.chain);
  const totalUsd = new Decimal(chainBalance.totalUsd || '0');

  return (
    <Card hover="glow" className="overflow-hidden">
      <Link to={`/balances/${chainBalance.chain}`} className="block">
        {/* Header with chain info */}
        <div
          className="p-5 pb-4"
          style={{
            background: `linear-gradient(180deg, ${config.color}10 0%, transparent 100%)`,
          }}
        >
          <div className="flex items-center justify-between mb-4">
            <div className="flex items-center gap-3">
              <ChainIcon chain={chainBalance.chain} size="lg" />
              <div>
                <h3 className="font-bold text-white text-lg">{config.name}</h3>
                <p className="text-xs text-gray-500">
                  {chainBalance.tokens.length} {t('chain.tokens').toLowerCase()}
                </p>
              </div>
            </div>
            <ExternalLink className="h-4 w-4 text-gray-500" />
          </div>

          {/* Total balance */}
          <div className="flex items-baseline gap-2">
            <span className="text-2xl sm:text-3xl font-bold text-white font-mono">
              {formatCurrency(chainBalance.totalUsd)}
            </span>
            {totalUsd.gt(0) && (
              <span className="text-xs text-gray-500">{t('chain.total')}</span>
            )}
          </div>
        </div>

        {/* Native token section */}
        <div className="px-5">
          <NativeTokenSection
            token={nativeToken}
            chain={chainBalance.chain}
            gasBalance={chainBalance.gasBalance}
            gasBalanceUsd={chainBalance.gasBalanceUsd}
          />
        </div>

        {/* Other tokens */}
        {otherTokens.length > 0 && (
          <div className="px-5 pb-5">
            <div className="flex items-center gap-2 mb-2">
              <Coins className="w-4 h-4 text-gray-500" />
              <span className="text-sm font-medium text-gray-400">
                {t('chain.tokens')}
              </span>
            </div>
            <div className="space-y-0">
              {otherTokens.slice(0, 4).map((token) => (
                <TokenRow key={token.token} token={token} chain={chainBalance.chain} />
              ))}
              {otherTokens.length > 4 && (
                <p className="text-xs text-gray-500 text-center pt-3">
                  +{otherTokens.length - 4} {t('chain.more')}
                </p>
              )}
            </div>
          </div>
        )}

        {/* Empty state */}
        {otherTokens.length === 0 && !nativeToken && (
          <div className="px-5 pb-5">
            <p className="text-sm text-gray-500 text-center py-4">
              {t('chain.noTokens')}
            </p>
          </div>
        )}
      </Link>
    </Card>
  );
}

export function BalancesPage() {
  const { t } = useTranslation('balances');
  const { balances, totalUsd, isLoading } = useBalances();

  // Derive chain list from actual backend data — only chains with real wallets
  const chainList: Chain[] = (Object.keys(balances) as Chain[]).filter(
    (ch) => balances[ch] != null
  );
  const totalDecimal = new Decimal(totalUsd || '0');

  // Calculate chain percentages
  const chainPercentages: Record<string, string> = {};
  if (!totalDecimal.isZero()) {
    for (const chain of chainList) {
      const chainBalance = balances[chain];
      if (chainBalance) {
        const chainUsd = new Decimal(chainBalance.totalUsd || '0');
        const pct = chainUsd.div(totalDecimal).mul(100);
        chainPercentages[chain] = pct.toFixed(1);
      }
    }
  }

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-col lg:flex-row items-start lg:items-center justify-between gap-4">
        <div className="flex items-center gap-4">
          <div className="w-14 h-14 rounded-2xl bg-gradient-to-br from-accent-primary/20 to-accent-secondary/20 flex items-center justify-center">
            <Wallet className="h-7 w-7 text-accent-primary" />
          </div>
          <div>
            <h1 className="text-xl sm:text-2xl font-bold text-white">{t('title')}</h1>
            <p className="text-gray-500 mt-0.5">{t('subtitle')}</p>
          </div>
        </div>

        {/* Total balance card */}
        <Card padding="lg" className="w-full lg:w-auto">
          <div className="flex items-center gap-6">
            <div>
              <CardHeader className="p-0 pb-1">
                <CardTitle className="text-sm text-gray-500 font-normal">{t('total')}</CardTitle>
              </CardHeader>
              <div className="text-2xl sm:text-3xl font-bold text-white font-mono">
                {isLoading && totalDecimal.isZero() ? (
                  <Skeleton className="h-9 w-40" />
                ) : (
                  formatCurrency(totalUsd)
                )}
              </div>
            </div>

            {/* Mini distribution bar */}
            {!totalDecimal.isZero() && (
              <div className="hidden sm:block">
                <div className="flex gap-0.5 h-8 w-32 rounded-lg overflow-hidden">
                  {chainList.map((chain) => {
                    const pctDec = new Decimal(chainPercentages[chain] || '0');
                    if (pctDec.lt(1)) return null;
                    const pctStr = pctDec.toFixed(1);
                    return (
                      <div
                        key={chain}
                        style={{
                          width: `${pctStr}%`,
                          backgroundColor: chains[chain].color,
                        }}
                        title={`${chains[chain].name}: ${pctStr}%`}
                      />
                    );
                  })}
                </div>
                <div className="flex justify-between mt-1">
                  {chainList.map((chain) => {
                    const pct = chainPercentages[chain];
                    if (!pct || new Decimal(pct).lt(5)) return null;
                    return (
                      <span
                        key={chain}
                        className="text-[10px]"
                        style={{ color: chains[chain].color }}
                      >
                        {chains[chain].symbol}
                      </span>
                    );
                  })}
                </div>
              </div>
            )}
          </div>
        </Card>
      </div>

      {/* Chain balances grid */}
      <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-4 gap-6">
        {chainList.map((chain) => (
          <ChainBalanceCard
            key={chain}
            chain={chain}
            chainBalance={balances[chain] ?? null}
            isLoading={isLoading}
          />
        ))}
      </div>
    </div>
  );
}
