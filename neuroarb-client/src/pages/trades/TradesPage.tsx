import { useState, useMemo } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { useTrades } from '@/lib/hooks/useTrades';
import { useTradeStore } from '@/store/tradeStore';
import Decimal from 'decimal.js';
import { Card, CardHeader, CardTitle, CardContent } from '@/components/ui/Card';
import { Table, Pagination } from '@/components/ui/Table';
import { Badge } from '@/components/ui/Badge';
import { Select } from '@/components/ui/Select';
import { EmptyState } from '@/components/ui/EmptyState';
import { AllChainsSelect, ChainBadge } from '@/components/common/ChainIcon';
import { TokenPair } from '@/components/common/TokenIcon';
import { ProfitDisplay } from '@/components/common/PriceDisplay';
import { TimeAgo } from '@/components/common/TimeAgo';
import { TxHash } from '@/components/common/TxHash';
import { formatCurrency, formatNumber, formatPercent, formatDurationMs } from '@/lib/utils/format';
import {
  CheckCircle, XCircle, Clock, ArrowRightLeft, ExternalLink,
  Activity, Zap, TrendingUp, Flame, CheckCircle2, XOctagon,
  ChevronDown, ChevronUp,
} from 'lucide-react';
import type { Chain, Trade, TradeStatus, TradingMode } from '@/types';

const statusConfig: Record<string, { icon: typeof CheckCircle; color: 'success' | 'error' | 'warning' }> = {
  pending: { icon: Clock, color: 'warning' },
  success: { icon: CheckCircle, color: 'success' },
  failed: { icon: XCircle, color: 'error' },
  reverted: { icon: XCircle, color: 'error' },
};

const defaultStatusConfig = { icon: Clock, color: 'warning' as const };

const LIVE_TRADES_DISPLAY_LIMIT = 10;

const tradingModeBadge: Record<TradingMode, { variant: 'success' | 'warning' | 'info'; label: string }> = {
  auto: { variant: 'success', label: 'mode.auto' },
  dry_run: { variant: 'warning', label: 'mode.dryRun' },
  alert: { variant: 'info', label: 'mode.alert' },
};

export function TradesPage() {
  const { t } = useTranslation('trades');
  const { t: tc } = useTranslation('common');
  const navigate = useNavigate();

  const { liveTrades, executionLoopStats } = useTradeStore();
  const [expandedId, setExpandedId] = useState<string | null>(null);

  const statusOptions = [
    { value: '', label: t('filters.allStatuses') },
    { value: 'success', label: t('statuses.success') },
    { value: 'failed', label: t('statuses.failed') },
    { value: 'pending', label: t('statuses.pending') },
    { value: 'reverted', label: t('statuses.reverted') },
  ];

  const [chain, setChain] = useState<Chain | 'all'>('all');
  const [status, setStatus] = useState('');
  const [page, setPage] = useState(1);

  const { trades, total, pageSize, totalPages, isLoading, isError, refetch } = useTrades({
    chain: chain === 'all' ? undefined : chain,
    status: status as TradeStatus || undefined,
    page,
    pageSize: 20,
  });

  const successRate = useMemo(() => {
    if (!executionLoopStats || executionLoopStats.total_executed === 0) return null;
    const rate = new Decimal(executionLoopStats.total_success)
      .div(new Decimal(executionLoopStats.total_executed))
      .mul(100);
    return rate;
  }, [executionLoopStats]);

  // Live trades shown in the live section (max LIVE_TRADES_DISPLAY_LIMIT)
  const displayedLiveTrades = useMemo(
    () => liveTrades.slice(0, LIVE_TRADES_DISPLAY_LIMIT),
    [liveTrades],
  );

  // IDs of live trades currently displayed, for deduplication
  const liveTradeIds = useMemo(
    () => new Set(displayedLiveTrades.map((t) => t.id)),
    [displayedLiveTrades],
  );

  // Filter out live trades from paginated API trades to avoid duplicates
  const deduplicatedTrades = useMemo(
    () => trades.filter((trade) => !liveTradeIds.has(trade.id)),
    [trades, liveTradeIds],
  );

  const columns = [
    {
      key: 'tokens',
      header: t('table.pair'),
      render: (trade: Trade) => {
        const tokens = trade.tokens || [];
        const dexes = trade.dexes || [];
        return (
          <Link to={`/trades/${trade.id}`} className="flex items-center gap-3 hover:opacity-80">
            <TokenPair tokens={tokens.slice(0, 2)} addresses={trade.tokenAddresses?.slice(0, 2)} chain={trade.chain} size="sm" />
            <div>
              <p className="font-medium text-white text-sm">{tokens.join(' \u2192 ')}</p>
              <p className="text-xs text-gray-500">{dexes.join(' \u2192 ')}</p>
            </div>
          </Link>
        );
      },
    },
    {
      key: 'chain',
      header: t('table.chain'),
      render: (trade: Trade) => <ChainBadge chain={trade.chain} />,
    },
    {
      key: 'profit',
      header: t('table.profit'),
      align: 'right' as const,
      render: (trade: Trade) => <ProfitDisplay value={trade.profitUsd} />,
    },
    {
      key: 'status',
      header: t('table.status'),
      align: 'center' as const,
      render: (trade: Trade) => {
        const config = statusConfig[trade.status] || defaultStatusConfig;
        const Icon = config.icon;
        return (
          <Badge variant={config.color} size="sm" icon={<Icon className="h-3 w-3" />}>
            {t(`statuses.${trade.status}`, trade.status)}
          </Badge>
        );
      },
    },
    {
      key: 'time',
      header: t('table.time'),
      align: 'right' as const,
      render: (trade: Trade) => (
        <div className="text-right">
          <TimeAgo date={trade.timestamp} className="text-sm" />
          <p className="text-xs text-gray-500">{formatDurationMs(trade.executionTimeMs)}</p>
        </div>
      ),
    },
    {
      key: 'tx',
      header: t('table.txHash'),
      align: 'right' as const,
      render: (trade: Trade) => (
        trade.txHash ? (
          <TxHash hash={trade.txHash} chain={trade.chain} showCopy={false} />
        ) : (
          <span className="text-gray-500">-</span>
        )
      ),
    },
  ];

  // Toggle expanded live trade details
  const toggleExpanded = (id: string) => {
    setExpandedId((prev) => (prev === id ? null : id));
  };

  return (
    <div className="space-y-6">
      {/* Header with trading mode badge */}
      <div className="flex items-start justify-between">
        <div>
          <h1 className="text-xl sm:text-2xl font-bold text-white">{t('title')}</h1>
          <p className="text-gray-500 mt-1">{t('subtitle')}</p>
        </div>
        {executionLoopStats && (
          <Badge
            variant={tradingModeBadge[executionLoopStats.trading_mode]?.variant ?? 'default'}
            size="lg"
          >
            {t(tradingModeBadge[executionLoopStats.trading_mode]?.label ?? 'mode.auto')}
          </Badge>
        )}
      </div>

      {/* Execution Stats Bar */}
      <div className="grid grid-cols-2 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-7 gap-3">
        {/* Processed */}
        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <Activity className="h-4 w-4 text-accent-primary shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('execStats.processed')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {executionLoopStats ? formatNumber(executionLoopStats.total_processed) : '-'}
              </p>
            </div>
          </div>
        </Card>

        {/* Executed */}
        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <Zap className="h-4 w-4 text-warning shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('execStats.executed')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {executionLoopStats ? formatNumber(executionLoopStats.total_executed) : '-'}
              </p>
            </div>
          </div>
        </Card>

        {/* Skipped */}
        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <XOctagon className="h-4 w-4 text-gray-400 shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('execStats.skipped')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {executionLoopStats ? formatNumber(executionLoopStats.total_skipped) : '-'}
              </p>
            </div>
          </div>
        </Card>

        {/* Success Rate */}
        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <CheckCircle2 className="h-4 w-4 text-success shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('execStats.successRate')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {successRate !== null ? formatPercent(successRate.toString(), { maximumFractionDigits: 1 }) : '-'}
              </p>
            </div>
          </div>
        </Card>

        {/* Reverts */}
        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <XOctagon className="h-4 w-4 text-error shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('execStats.reverts')}</p>
              <p className="text-sm font-semibold text-error tabular-nums">
                {executionLoopStats ? formatNumber(executionLoopStats.total_reverts) : '-'}
              </p>
            </div>
          </div>
        </Card>

        {/* Total Profit */}
        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <TrendingUp className={`h-4 w-4 shrink-0 ${
              executionLoopStats && new Decimal(executionLoopStats.total_profit_usd || '0').gte(0)
                ? 'text-success'
                : 'text-error'
            }`} />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('execStats.profit')}</p>
              <p className={`text-sm font-semibold tabular-nums ${
                executionLoopStats && new Decimal(executionLoopStats.total_profit_usd || '0').gte(0)
                  ? 'text-success'
                  : 'text-error'
              }`}>
                {executionLoopStats ? formatCurrency(executionLoopStats.total_profit_usd) : '-'}
              </p>
            </div>
          </div>
        </Card>

        {/* Gas / Day */}
        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <Flame className="h-4 w-4 text-orange-400 shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('execStats.gasPerDay')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {executionLoopStats ? formatCurrency(executionLoopStats.daily_gas_spent_usd) : '-'}
              </p>
            </div>
          </div>
        </Card>
      </div>

      {/* Live Trades Section */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            {displayedLiveTrades.length > 0 && (
              <span className="relative flex h-2.5 w-2.5">
                <span className="animate-ping absolute inline-flex h-full w-full rounded-full bg-success opacity-75" />
                <span className="relative inline-flex rounded-full h-2.5 w-2.5 bg-success" />
              </span>
            )}
            {t('liveSection.title')}
          </CardTitle>
          {displayedLiveTrades.length > 0 && (
            <span className="text-sm text-gray-500">{displayedLiveTrades.length} / {liveTrades.length}</span>
          )}
        </CardHeader>
        <CardContent>
          {displayedLiveTrades.length === 0 ? (
            <p className="text-sm text-gray-500 text-center py-4">{t('liveSection.noLiveTrades')}</p>
          ) : (
            <div className="space-y-1">
              {displayedLiveTrades.map((trade) => {
                const sConfig = statusConfig[trade.status] || defaultStatusConfig;
                const StatusIcon = sConfig.icon;
                const isExpanded = expandedId === trade.id;

                return (
                  <div key={trade.id} className="rounded-lg border border-border bg-bg-elevated/50">
                    {/* Compact row */}
                    <button
                      type="button"
                      onClick={() => toggleExpanded(trade.id)}
                      className="w-full flex items-center gap-3 px-3 py-2.5 text-left hover:bg-bg-elevated/80 transition-colors rounded-lg"
                    >
                      <ChainBadge chain={trade.chain} />
                      <span className="text-sm text-white font-medium truncate flex-1">
                        {(trade.tokens || []).join(' \u2192 ')}
                      </span>
                      <ProfitDisplay value={trade.profitUsd} size="sm" />
                      <Badge variant={sConfig.color} size="sm" icon={<StatusIcon className="h-3 w-3" />}>
                        {t(`statuses.${trade.status}`)}
                      </Badge>
                      <TimeAgo date={trade.timestamp} className="text-xs text-gray-500 whitespace-nowrap" />
                      {isExpanded ? (
                        <ChevronUp className="h-4 w-4 text-gray-500 shrink-0" />
                      ) : (
                        <ChevronDown className="h-4 w-4 text-gray-500 shrink-0" />
                      )}
                    </button>

                    {/* Expanded details */}
                    {isExpanded && (
                      <div className="px-4 pb-3 pt-1 border-t border-border grid grid-cols-2 sm:grid-cols-4 gap-3 text-xs">
                        <div>
                          <span className="text-gray-500">{t('liveSection.amountIn')}</span>
                          <p className="text-white font-mono mt-0.5">{formatCurrency(trade.amountIn)}</p>
                        </div>
                        <div>
                          <span className="text-gray-500">{t('liveSection.amountOut')}</span>
                          <p className="text-white font-mono mt-0.5">{formatCurrency(trade.amountOut)}</p>
                        </div>
                        <div>
                          <span className="text-gray-500">{t('liveSection.slippage')}</span>
                          <p className="text-white font-mono mt-0.5">{formatPercent(trade.slippage)}</p>
                        </div>
                        <div>
                          <span className="text-gray-500">{t('liveSection.gas')}</span>
                          <p className="text-white font-mono mt-0.5">{formatCurrency(trade.gasCostUsd)}</p>
                        </div>
                        <div>
                          <span className="text-gray-500">{t('liveSection.execTime')}</span>
                          <p className="text-white font-mono mt-0.5">{formatDurationMs(trade.executionTimeMs)}</p>
                        </div>
                        <div>
                          <span className="text-gray-500">{t('liveSection.aiConfidence')}</span>
                          <p className="text-white font-mono mt-0.5">
                            {formatPercent(new Decimal(trade.aiConfidence).mul(100).toString(), { maximumFractionDigits: 1 })}
                          </p>
                        </div>
                        <div className="col-span-2">
                          <span className="text-gray-500">{t('liveSection.txHash')}</span>
                          <div className="mt-0.5">
                            {trade.txHash ? (
                              <TxHash hash={trade.txHash} chain={trade.chain} showCopy />
                            ) : (
                              <span className="text-gray-500">-</span>
                            )}
                          </div>
                        </div>
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </CardContent>
      </Card>

      {/* Filters */}
      <Card padding="sm">
        <div className="flex flex-wrap items-center gap-4">
          <AllChainsSelect value={chain} onChange={setChain} />
          <Select
            options={statusOptions}
            value={status}
            onChange={setStatus}
            placeholder={t('filters.allStatuses')}
            className="w-40"
          />
        </div>
      </Card>

      {/* Trades table (paginated, deduplicated against live trades) */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            {t('title')}
            <ExternalLink className="h-4 w-4 text-gray-500" />
          </CardTitle>
          <span className="text-sm text-gray-500">{total} {t('stats.totalTrades').toLowerCase()}</span>
        </CardHeader>

        {isError ? (
          <EmptyState
            title={tc('error')}
            description={t('empty.description')}
            action={{ label: tc('refresh'), onClick: refetch }}
          />
        ) : deduplicatedTrades.length === 0 && !isLoading ? (
          <EmptyState
            icon={<ArrowRightLeft className="h-12 w-12" />}
            title={t('empty.title')}
            description={t('empty.description')}
          />
        ) : (
          <>
            <Table
              columns={columns}
              data={deduplicatedTrades}
              keyExtractor={(trade) => trade.id}
              isLoading={isLoading}
              onRowClick={(trade) => navigate(`/trades/${trade.id}`)}
            />
            {totalPages > 1 && (
              <Pagination
                page={page}
                pageSize={pageSize}
                total={total}
                totalPages={totalPages}
                onPageChange={setPage}
              />
            )}
          </>
        )}
      </Card>
    </div>
  );
}
