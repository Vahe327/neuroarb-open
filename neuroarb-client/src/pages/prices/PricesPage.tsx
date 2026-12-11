import { useState, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import { cn } from '@/lib/utils/cn';
import { usePrices } from '@/lib/hooks/usePrices';
import { chains } from '@/config/chains';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Input } from '@/components/ui/Input';
import { Badge } from '@/components/ui/Badge';
import { ChainBadge, AllChainsSelect } from '@/components/common/ChainIcon';
import { TimeAgo } from '@/components/common/TimeAgo';
import { formatCurrency, formatNumber } from '@/lib/utils/format';
import {
  TrendingUp,
  Search,
  Droplets,
  Activity,
  RefreshCw,
  ArrowUpDown,
} from 'lucide-react';
import type { Chain, PriceInfo } from '@/types';

interface PriceRowProps {
  price: PriceInfo;
  index: number;
}

function PriceRow({ price, index }: PriceRowProps) {
  const chainConfig = chains[price.chain];

  return (
    <tr
      className={cn(
        'border-b border-border/30 hover:bg-white/[0.02] transition-colors',
        'opacity-0 animate-fade-in'
      )}
      style={{ animationDelay: `${index * 20}ms`, animationFillMode: 'forwards' }}
    >
      <td className="py-3 px-4">
        <div className="flex items-center gap-2">
          <span className="font-medium text-white">
            {price.tokenIn}/{price.tokenOut}
          </span>
        </div>
      </td>
      <td className="py-3 px-4">
        <ChainBadge chain={price.chain} />
      </td>
      <td className="py-3 px-4">
        <Badge
          variant="default"
          size="sm"
          style={{
            borderColor: `${chainConfig?.color}50`,
            color: chainConfig?.color,
          }}
        >
          {price.dex}
        </Badge>
      </td>
      <td className="py-3 px-4 text-right">
        <span className="font-mono text-white">
          {formatNumber(price.price, { maximumFractionDigits: 8 })}
        </span>
      </td>
      <td className="py-3 px-4 text-right">
        <span className="font-mono text-accent-primary">
          {formatCurrency(price.liquidityUsd, { compact: true })}
        </span>
      </td>
      <td className="py-3 px-4 text-right text-gray-500 text-sm">
        <TimeAgo date={price.updatedAt} />
      </td>
    </tr>
  );
}

export function PricesPage() {
  const { t } = useTranslation('prices');
  const { t: tc } = useTranslation('common');
  const [chain, setChain] = useState<Chain | 'all'>('all');
  const [search, setSearch] = useState('');
  const [sortBy, setSortBy] = useState<'liquidity' | 'price'>('liquidity');
  const [sortDesc, setSortDesc] = useState(true);

  const { flatPrices, isLoading, isError, refetch } = usePrices(
    chain !== 'all' ? { chain } : undefined
  );

  // Filter and sort prices
  const filteredPrices = useMemo(() => {
    let result = [...flatPrices];

    // Filter by search
    if (search) {
      const searchLower = search.toLowerCase();
      result = result.filter(
        (p) =>
          p.tokenIn.toLowerCase().includes(searchLower) ||
          p.tokenOut.toLowerCase().includes(searchLower) ||
          p.dex.toLowerCase().includes(searchLower)
      );
    }

    result.sort((a, b) => {
      const aVal = new Decimal(sortBy === 'liquidity' ? a.liquidityUsd || '0' : a.price || '0');
      const bVal = new Decimal(sortBy === 'liquidity' ? b.liquidityUsd || '0' : b.price || '0');
      return sortDesc ? bVal.minus(aVal).toNumber() : aVal.minus(bVal).toNumber();
    });

    return result;
  }, [flatPrices, search, sortBy, sortDesc]);

  const stats = useMemo(() => {
    const totalLiquidity = flatPrices.reduce(
      (sum, p) => sum.plus(new Decimal(p.liquidityUsd || '0')),
      new Decimal(0)
    ).toString();
    const uniqueDexes = new Set(flatPrices.map((p) => p.dex)).size;
    return {
      totalPairs: flatPrices.length,
      totalLiquidity,
      activeDexes: uniqueDexes,
    };
  }, [flatPrices]);

  const handleSort = (field: 'liquidity' | 'price') => {
    if (sortBy === field) {
      setSortDesc(!sortDesc);
    } else {
      setSortBy(field);
      setSortDesc(true);
    }
  };

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-xl sm:text-2xl font-bold text-white flex items-center gap-2">
            {t('title')}
            {isLoading
              ? <RefreshCw className="h-4 w-4 text-gray-500 animate-spin" />
              : <span className="w-2 h-2 bg-success rounded-full animate-pulse" />
            }
          </h1>
          <p className="text-gray-500 mt-1">{t('subtitle')}</p>
        </div>
        <button
          onClick={() => refetch()}
          className="p-2 rounded-lg hover:bg-white/5 transition-colors text-gray-400 hover:text-white"
        >
          <RefreshCw className="h-5 w-5" />
        </button>
      </div>

      {/* Stats */}
      <div className="grid grid-cols-1 sm:grid-cols-3 gap-4">
        <Card padding="sm" className="flex items-center gap-3">
          <div className="w-10 h-10 rounded-lg bg-accent-primary/10 flex items-center justify-center">
            <Activity className="h-5 w-5 text-accent-primary" />
          </div>
          <div>
            <p className="text-xs text-gray-500">{t('stats.totalPairs')}</p>
            <p className="text-lg font-bold text-white">{stats.totalPairs}</p>
          </div>
        </Card>
        <Card padding="sm" className="flex items-center gap-3">
          <div className="w-10 h-10 rounded-lg bg-success/10 flex items-center justify-center">
            <Droplets className="h-5 w-5 text-success" />
          </div>
          <div>
            <p className="text-xs text-gray-500">{t('stats.totalLiquidity')}</p>
            <p className="text-lg font-bold text-white">
              {formatCurrency(stats.totalLiquidity, { compact: true })}
            </p>
          </div>
        </Card>
        <Card padding="sm" className="flex items-center gap-3">
          <div className="w-10 h-10 rounded-lg bg-accent-secondary/10 flex items-center justify-center">
            <TrendingUp className="h-5 w-5 text-accent-secondary" />
          </div>
          <div>
            <p className="text-xs text-gray-500">{t('stats.activeDexes')}</p>
            <p className="text-lg font-bold text-white">{stats.activeDexes}</p>
          </div>
        </Card>
      </div>

      {/* Filters */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <Search className="h-4 w-4 text-accent-primary" />
            {tc('filter')}
          </CardTitle>
        </CardHeader>
        <div className="flex flex-wrap items-center gap-4 px-4 pb-4">
          <div className="flex-1 min-w-[200px]">
            <Input
              placeholder={t('filters.search')}
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              leftIcon={<Search className="h-4 w-4" />}
            />
          </div>
          <AllChainsSelect value={chain} onChange={setChain} />
        </div>
      </Card>

      {/* Error banner */}
      {isError && (
        <div className="bg-error/10 border border-error/30 rounded-lg px-4 py-3 flex items-center justify-between">
          <p className="text-sm text-error">{t('empty.description')}</p>
          <button onClick={() => refetch()} className="text-sm text-error hover:text-white underline">
            {tc('refresh')}
          </button>
        </div>
      )}

      {/* Prices table — always show structure */}
      <Card>
        <div className="overflow-x-auto">
          <table className="w-full">
            <thead>
              <tr className="border-b border-border/50 text-left text-sm text-gray-500">
                <th className="py-3 px-4 font-medium">{t('table.pair')}</th>
                <th className="py-3 px-4 font-medium">{t('table.chain')}</th>
                <th className="py-3 px-4 font-medium">{t('table.dex')}</th>
                <th
                  className="py-3 px-4 font-medium text-right cursor-pointer hover:text-white transition-colors"
                  onClick={() => handleSort('price')}
                >
                  <span className="inline-flex items-center gap-1">
                    {t('table.price')}
                    <ArrowUpDown className="h-3 w-3" />
                  </span>
                </th>
                <th
                  className="py-3 px-4 font-medium text-right cursor-pointer hover:text-white transition-colors"
                  onClick={() => handleSort('liquidity')}
                >
                  <span className="inline-flex items-center gap-1">
                    {t('table.liquidity')}
                    <ArrowUpDown className="h-3 w-3" />
                  </span>
                </th>
                <th className="py-3 px-4 font-medium text-right">{t('table.updated')}</th>
              </tr>
            </thead>
            <tbody>
              {filteredPrices.length === 0 ? (
                <tr>
                  <td colSpan={6} className="py-12 text-center text-gray-600 text-sm">
                    <TrendingUp className="h-10 w-10 mx-auto mb-3 opacity-30" />
                    {isLoading
                      ? t('empty.loading', 'Loading prices...')
                      : t('empty.title', 'No price data available')
                    }
                  </td>
                </tr>
              ) : (
                filteredPrices.slice(0, 200).map((price, index) => (
                  <PriceRow
                    key={`${price.chain}-${price.dex}-${price.tokenIn}-${price.tokenOut}`}
                    price={price}
                    index={index}
                  />
                ))
              )}
            </tbody>
          </table>
          {filteredPrices.length > 200 && (
            <div className="py-3 px-4 text-center text-sm text-gray-500 border-t border-border/30">
              Showing 200 of {filteredPrices.length} pairs
            </div>
          )}
        </div>
      </Card>
    </div>
  );
}
