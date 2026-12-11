import { useState, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import { useTradeStore } from '@/store/tradeStore';
import { useTrades } from '@/lib/hooks/useTrades';
import { Card, CardHeader, CardTitle, CardContent } from '@/components/ui/Card';
import { Badge } from '@/components/ui/Badge';
import { Select } from '@/components/ui/Select';
import { EmptyState } from '@/components/ui/EmptyState';
import { ChainBadge } from '@/components/common/ChainIcon';
import { ProfitDisplay } from '@/components/common/PriceDisplay';
import { TimeAgo } from '@/components/common/TimeAgo';
import { TxHash } from '@/components/common/TxHash';
import { AddressDisplay } from '@/components/common/AddressDisplay';
import { formatCurrency, formatDurationMs, formatNumber, getTokenSymbol } from '@/lib/utils/format';
import { chains } from '@/config/chains';
import {
  Activity,
  FileCode2,
  Zap,
  Bot,
  TrendingUp,
  Flame,
  CheckCircle2,
  Clock,
  ChevronDown,
  ChevronUp,
  CheckCircle,
  XCircle,
  Layers,
  Crosshair,
  Sandwich,
  ArrowRightLeft,
} from 'lucide-react';
import type { Trade, TradeStatus, ExecutionMode, StrategyType } from '@/types';

// Status badge configuration
const statusConfig: Record<TradeStatus, { icon: typeof CheckCircle; variant: 'success' | 'error' | 'warning' }> = {
  pending: { icon: Clock, variant: 'warning' },
  success: { icon: CheckCircle, variant: 'success' },
  failed: { icon: XCircle, variant: 'error' },
  reverted: { icon: XCircle, variant: 'error' },
};

// Mode badge configuration
const modeVariant: Record<string, 'default' | 'info' | 'success'> = {
  direct: 'default',
  contract: 'info',
  onchain: 'success',
};

// Strategy badge configuration
const strategyConfig: Record<string, { icon: typeof Crosshair; variant: 'default' | 'info' | 'purple' | 'warning' }> = {
  arbitrage: { icon: ArrowRightLeft, variant: 'info' },
  backrun: { icon: Crosshair, variant: 'purple' },
  sandwich: { icon: Sandwich, variant: 'warning' },
};

function formatGasPriceGwei(weiStr: string | undefined): string {
  if (!weiStr || weiStr === '0') return '-';
  try {
    const gwei = new Decimal(weiStr).div(new Decimal('1000000000'));
    return `${gwei.toFixed(2)} Gwei`;
  } catch {
    return '-';
  }
}

export function ExecutionsPage() {
  const { t } = useTranslation('executions');

  const { liveTrades, executionLoopStats } = useTradeStore();

  // Filters
  const [chainFilter, setChainFilter] = useState<string>('');
  const [modeFilter, setModeFilter] = useState<string>('');
  const [statusFilter, setStatusFilter] = useState<string>('');
  const [strategyFilter, setStrategyFilter] = useState<string>('');
  const [expandedId, setExpandedId] = useState<string | null>(null);

  // Also fetch historical trades from REST API
  const { trades: apiTrades } = useTrades({ pageSize: 50 });

  // Merge live + API trades, deduplicate by ID, live takes priority
  const allTrades = useMemo(() => {
    const tradeMap = new Map<string, Trade>();
    // API trades first (lower priority)
    for (const trade of apiTrades) {
      tradeMap.set(trade.id, trade);
    }
    // Live trades override
    for (const trade of liveTrades) {
      tradeMap.set(trade.id, trade);
    }
    // Sort by timestamp descending
    return Array.from(tradeMap.values()).sort((a, b) => {
      const tA = new Date(a.timestamp).getTime();
      const tB = new Date(b.timestamp).getTime();
      return tB - tA;
    });
  }, [liveTrades, apiTrades]);

  // Apply filters
  const filteredTrades = useMemo(() => {
    return allTrades.filter((trade) => {
      if (chainFilter && trade.chain !== chainFilter) return false;
      if (modeFilter && (trade.executionMode ?? 'direct') !== modeFilter) return false;
      if (statusFilter && trade.status !== statusFilter) return false;
      if (strategyFilter && (trade.strategyType ?? 'arbitrage') !== strategyFilter) return false;
      return true;
    });
  }, [allTrades, chainFilter, modeFilter, statusFilter, strategyFilter]);

  const stats = useMemo(() => {
    let contractCalls = 0;
    let directSwaps = 0;
    let onchainBots = 0;
    let successCount = 0;
    let totalExecTimeMs = 0;
    let tradeCount = 0;

    for (const trade of allTrades) {
      const mode = trade.executionMode ?? 'direct';
      if (mode === 'contract') contractCalls++;
      else if (mode === 'onchain') onchainBots++;
      else directSwaps++;

      if (trade.status === 'success') successCount++;
      totalExecTimeMs += trade.executionTimeMs;
      tradeCount++;
    }

    // Use execution loop stats for profit/gas when available (more accurate)
    const totalProfit = executionLoopStats
      ? executionLoopStats.total_profit_usd
      : allTrades.reduce(
          (sum, t) => sum.plus(new Decimal(t.profitUsd || '0')),
          new Decimal('0'),
        ).toString();

    const totalGas = executionLoopStats
      ? executionLoopStats.daily_gas_spent_usd
      : allTrades.reduce(
          (sum, t) => sum.plus(new Decimal(t.gasCostUsd || '0')),
          new Decimal('0'),
        ).toString();

    const successRate = tradeCount > 0
      ? new Decimal(successCount).div(new Decimal(tradeCount)).mul(100)
      : new Decimal('0');

    const avgExecTime = tradeCount > 0
      ? Math.round(totalExecTimeMs / tradeCount)
      : 0;

    return {
      total: executionLoopStats ? executionLoopStats.total_executed : tradeCount,
      contractCalls,
      directSwaps,
      onchainBots,
      totalProfit,
      totalGas,
      successRate,
      avgExecTime,
    };
  }, [allTrades, executionLoopStats]);

  // Filter options
  const chainOptions = [
    { value: '', label: t('filters.allChains') },
    ...Object.values(chains)
      .filter((c) => c.dexCount > 0)
      .map((c) => ({ value: c.id, label: c.name })),
  ];

  const modeOptions = [
    { value: '', label: t('filters.allModes') },
    { value: 'direct', label: t('mode.direct') },
    { value: 'contract', label: t('mode.contract') },
    { value: 'onchain', label: t('mode.onchain') },
  ];

  const statusOptions = [
    { value: '', label: t('filters.allStatuses') },
    { value: 'success', label: t('statuses.success') },
    { value: 'failed', label: t('statuses.failed') },
    { value: 'pending', label: t('statuses.pending') },
    { value: 'reverted', label: t('statuses.reverted') },
  ];

  const strategyOptions = [
    { value: '', label: t('filters.allStrategies') },
    { value: 'arbitrage', label: t('strategy.arbitrage') },
    { value: 'backrun', label: t('strategy.backrun') },
    { value: 'sandwich', label: t('strategy.sandwich') },
  ];

  const toggleExpanded = (id: string) => {
    setExpandedId((prev) => (prev === id ? null : id));
  };

  return (
    <div className="space-y-6">
      {/* Header */}
      <div>
        <h1 className="text-xl sm:text-2xl font-bold text-white">{t('title')}</h1>
        <p className="text-gray-500 mt-1">{t('subtitle')}</p>
      </div>

      {/* Stats Cards */}
      <div className="grid grid-cols-2 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-8 gap-3">
        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <Activity className="h-4 w-4 text-accent-primary shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('stats.totalExecutions')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {formatNumber(stats.total)}
              </p>
            </div>
          </div>
        </Card>

        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <FileCode2 className="h-4 w-4 text-accent-primary shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('stats.contractCalls')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {formatNumber(stats.contractCalls)}
              </p>
            </div>
          </div>
        </Card>

        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <Zap className="h-4 w-4 text-warning shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('stats.directSwaps')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {formatNumber(stats.directSwaps)}
              </p>
            </div>
          </div>
        </Card>

        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <Bot className="h-4 w-4 text-success shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('stats.onchainBots')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {formatNumber(stats.onchainBots)}
              </p>
            </div>
          </div>
        </Card>

        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <TrendingUp className={`h-4 w-4 shrink-0 ${
              new Decimal(stats.totalProfit || '0').gte(0) ? 'text-success' : 'text-error'
            }`} />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('stats.totalProfit')}</p>
              <p className={`text-sm font-semibold tabular-nums ${
                new Decimal(stats.totalProfit || '0').gte(0) ? 'text-success' : 'text-error'
              }`}>
                {formatCurrency(stats.totalProfit)}
              </p>
            </div>
          </div>
        </Card>

        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <Flame className="h-4 w-4 text-orange-400 shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('stats.totalGas')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {formatCurrency(stats.totalGas)}
              </p>
            </div>
          </div>
        </Card>

        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <CheckCircle2 className="h-4 w-4 text-success shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('stats.successRate')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {stats.successRate.toFixed(1)}%
              </p>
            </div>
          </div>
        </Card>

        <Card padding="sm" className="!bg-bg-elevated">
          <div className="flex items-center gap-2">
            <Clock className="h-4 w-4 text-gray-400 shrink-0" />
            <div className="min-w-0">
              <p className="text-[11px] text-gray-500 truncate">{t('stats.avgExecTime')}</p>
              <p className="text-sm font-semibold text-white tabular-nums">
                {stats.avgExecTime > 0 ? formatDurationMs(stats.avgExecTime) : '-'}
              </p>
            </div>
          </div>
        </Card>
      </div>

      {/* Filters */}
      <Card padding="sm">
        <div className="flex flex-wrap items-center gap-3">
          <Select
            options={chainOptions}
            value={chainFilter}
            onChange={setChainFilter}
            placeholder={t('filters.allChains')}
            className="w-44"
          />
          <Select
            options={modeOptions}
            value={modeFilter}
            onChange={setModeFilter}
            placeholder={t('filters.allModes')}
            className="w-44"
          />
          <Select
            options={statusOptions}
            value={statusFilter}
            onChange={setStatusFilter}
            placeholder={t('filters.allStatuses')}
            className="w-44"
          />
          <Select
            options={strategyOptions}
            value={strategyFilter}
            onChange={setStrategyFilter}
            placeholder={t('filters.allStrategies')}
            className="w-44"
          />
        </div>
      </Card>

      {/* Execution List */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <Layers className="h-5 w-5 text-accent-primary" />
            {t('title')}
          </CardTitle>
          <span className="text-sm text-gray-500">
            {filteredTrades.length} / {allTrades.length}
          </span>
        </CardHeader>
        <CardContent>
          {filteredTrades.length === 0 ? (
            <EmptyState
              icon={<FileCode2 className="h-12 w-12" />}
              title={t('noExecutions')}
            />
          ) : (
            <div className="space-y-1">
              {filteredTrades.map((trade) => (
                <ExecutionRow
                  key={trade.id}
                  trade={trade}
                  isExpanded={expandedId === trade.id}
                  onToggle={() => toggleExpanded(trade.id)}
                  t={t}
                />
              ))}
            </div>
          )}
        </CardContent>
      </Card>
    </div>
  );
}

// Execution Row Component

interface ExecutionRowProps {
  trade: Trade;
  isExpanded: boolean;
  onToggle: () => void;
  t: (key: string) => string;
}

function ExecutionRow({ trade, isExpanded, onToggle, t }: ExecutionRowProps) {
  const sConfig = statusConfig[trade.status];
  const StatusIcon = sConfig.icon;
  const mode: ExecutionMode = trade.executionMode ?? 'direct';
  const strategy: StrategyType = trade.strategyType ?? 'arbitrage';
  const sConf = strategyConfig[strategy] ?? strategyConfig.arbitrage;
  const StrategyIcon = sConf.icon;

  // Determine route type from token count
  const routeType = trade.tokens.length <= 2 ? 'direct' : trade.tokens.length === 3 ? 'triangular' : 'multi_hop';

  return (
    <div className="rounded-lg border border-border bg-bg-elevated/50">
      {/* Compact row */}
      <button
        type="button"
        onClick={onToggle}
        className="w-full flex items-center gap-3 px-3 py-2.5 text-left hover:bg-bg-elevated/80 transition-colors rounded-lg"
      >
        {/* Chain */}
        <ChainBadge chain={trade.chain} />

        {/* Mode badge */}
        <Badge variant={modeVariant[mode] ?? 'default'} size="sm">
          {t(`mode.${mode}`)}
        </Badge>

        {/* Strategy badge */}
        <Badge variant={sConf.variant} size="sm" icon={<StrategyIcon className="h-3 w-3" />}>
          {t(`strategy.${strategy}`)}
        </Badge>

        {/* Route type badge */}
        <Badge variant="default" size="sm" className="hidden lg:inline-flex">
          {t(`routeType.${routeType}`)}
        </Badge>

        {/* Pair */}
        <span className="text-sm text-white font-medium truncate flex-1">
          {trade.tokens.join(' -> ')}
        </span>

        {/* Tx hash (compact) */}
        {trade.txHash ? (
          <span className="hidden sm:inline-flex">
            <TxHash hash={trade.txHash} chain={trade.chain} showCopy={false} />
          </span>
        ) : null}

        {/* Profit */}
        <ProfitDisplay value={trade.profitUsd} size="sm" />

        {/* Status */}
        <Badge variant={sConfig.variant} size="sm" icon={<StatusIcon className="h-3 w-3" />}>
          {t(`statuses.${trade.status}`)}
        </Badge>

        {/* Time */}
        <TimeAgo date={trade.timestamp} className="text-xs text-gray-500 whitespace-nowrap hidden md:inline" />

        {/* Expand chevron */}
        {isExpanded ? (
          <ChevronUp className="h-4 w-4 text-gray-500 shrink-0" />
        ) : (
          <ChevronDown className="h-4 w-4 text-gray-500 shrink-0" />
        )}
      </button>

      {/* Expanded details */}
      {isExpanded && (
        <div className="px-4 pb-3 pt-1 border-t border-border space-y-4">
          {/* Row 1: Core execution info */}
          <div className="grid grid-cols-2 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-7 gap-3 text-xs">
            <div>
              <span className="text-gray-500">{t('table.time')}</span>
              <div className="mt-0.5">
                <TimeAgo date={trade.timestamp} className="text-white text-xs" />
              </div>
            </div>
            <div>
              <span className="text-gray-500">{t('table.mode')}</span>
              <div className="mt-0.5">
                <Badge variant={modeVariant[mode] ?? 'default'} size="sm">
                  {t(`mode.${mode}`)}
                </Badge>
              </div>
            </div>
            <div>
              <span className="text-gray-500">{t('table.strategy')}</span>
              <div className="mt-0.5">
                <Badge variant={sConf.variant} size="sm" icon={<StrategyIcon className="h-3 w-3" />}>
                  {t(`strategy.${strategy}`)}
                </Badge>
              </div>
            </div>
            <div>
              <span className="text-gray-500">{t('table.profit')}</span>
              <div className="mt-0.5">
                <ProfitDisplay value={trade.profitUsd} size="sm" />
              </div>
            </div>
            <div>
              <span className="text-gray-500">{t('table.gasCost')}</span>
              <p className="text-white font-mono mt-0.5">{formatCurrency(trade.gasCostUsd)}</p>
            </div>
            <div>
              <span className="text-gray-500">{t('table.gasPrice')}</span>
              <p className="text-white font-mono mt-0.5">{formatGasPriceGwei(trade.gasPrice)}</p>
            </div>
            <div>
              <span className="text-gray-500">{t('table.executionTime')}</span>
              <p className="text-white font-mono mt-0.5">{formatDurationMs(trade.executionTimeMs)}</p>
            </div>
          </div>

          {/* Row 2: Contract / Flash Loan / Block / Route Type */}
          <div className="grid grid-cols-2 sm:grid-cols-4 gap-3 text-xs">
            <div>
              <span className="text-gray-500">{t('table.txHash')}</span>
              <div className="mt-0.5 space-y-1">
                {trade.txHash ? (
                  <TxHash hash={trade.txHash} chain={trade.chain} showCopy />
                ) : (
                  <span className="text-gray-500">-</span>
                )}
                {/* Show extra TX hashes for multi-tx strategies (sandwich) */}
                {trade.txHashes && trade.txHashes.length > 1 && trade.txHashes.map((h, i) => (
                  h !== trade.txHash ? (
                    <div key={h} className="flex items-center gap-1">
                      <span className="text-gray-600 text-[10px]">tx{i + 1}:</span>
                      <TxHash hash={h} chain={trade.chain} showCopy={false} />
                    </div>
                  ) : null
                ))}
              </div>
            </div>
            <div>
              <span className="text-gray-500">{t('table.contract')}</span>
              <div className="mt-0.5">
                {trade.contractAddress ? (
                  <AddressDisplay address={trade.contractAddress} chain={trade.chain} showCopy={false} />
                ) : (
                  <span className="text-gray-500">-</span>
                )}
              </div>
            </div>
            <div>
              <span className="text-gray-500">{t('table.flashLoan')}</span>
              <div className="mt-0.5">
                {trade.flashLoanSource ? (
                  <Badge variant="purple" size="sm">
                    {t(`flashSource.${trade.flashLoanSource}`)}
                  </Badge>
                ) : (
                  <span className="text-gray-500">-</span>
                )}
              </div>
            </div>
            <div>
              <span className="text-gray-500">{t('table.block')}</span>
              <p className="text-white font-mono mt-0.5">
                {trade.blockNumber ? formatNumber(trade.blockNumber) : '-'}
              </p>
            </div>
          </div>

          {/* Row 3: Legs detail */}
          {trade.legs && trade.legs.length > 0 && (
            <div>
              <p className="text-xs text-gray-500 mb-2 font-medium">{t('legs.title')}</p>
              <div className="overflow-x-auto">
              <div className="rounded-lg border border-border overflow-hidden">
                <table className="w-full text-xs">
                  <thead>
                    <tr className="bg-bg-secondary/50 text-gray-500">
                      <th className="px-3 py-2 text-left">#</th>
                      <th className="px-3 py-2 text-left">{t('legs.dex')}</th>
                      <th className="px-3 py-2 text-left">{t('legs.pool')}</th>
                      <th className="px-3 py-2 text-left">{t('legs.tokenIn')}</th>
                      <th className="px-3 py-2 text-left">{t('legs.tokenOut')}</th>
                      <th className="px-3 py-2 text-right">{t('legs.slippage')}</th>
                      <th className="px-3 py-2 text-center">{t('legs.status')}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {trade.legs.map((leg) => (
                      <tr key={leg.index} className="border-t border-border hover:bg-bg-elevated/50">
                        <td className="px-3 py-2 text-gray-400">{leg.index + 1}</td>
                        <td className="px-3 py-2 text-white font-medium">{leg.dex}</td>
                        <td className="px-3 py-2">
                          {leg.pool ? (
                            <AddressDisplay
                              address={leg.pool}
                              chain={trade.chain}
                              showCopy={false}
                              truncateChars={4}
                            />
                          ) : (
                            <span className="text-gray-500">-</span>
                          )}
                        </td>
                        <td className="px-3 py-2 text-white">
                          {getTokenSymbol(leg.tokenIn)}
                        </td>
                        <td className="px-3 py-2 text-white">
                          {getTokenSymbol(leg.tokenOut)}
                        </td>
                        <td className="px-3 py-2 text-right text-gray-400 font-mono">
                          {leg.slippage ? `${new Decimal(leg.slippage).toFixed(2)}%` : '-'}
                        </td>
                        <td className="px-3 py-2 text-center">
                          <LegStatusBadge status={leg.status} />
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
              </div>
            </div>
          )}

          {/* Error message if present */}
          {trade.errorMessage && (
            <div className="rounded-lg bg-error/10 border border-error/20 px-3 py-2 text-xs text-error">
              {trade.errorMessage}
            </div>
          )}
        </div>
      )}
    </div>
  );
}

// Leg Status Badge helper

function LegStatusBadge({ status }: { status: string }) {
  const normalized = status.toLowerCase();
  if (normalized === 'success' || normalized === 'completed') {
    return <Badge variant="success" size="sm">{status}</Badge>;
  }
  if (normalized === 'failed' || normalized === 'error' || normalized === 'reverted') {
    return <Badge variant="error" size="sm">{status}</Badge>;
  }
  if (normalized === 'pending' || normalized === 'waiting') {
    return <Badge variant="warning" size="sm">{status}</Badge>;
  }
  return <Badge variant="default" size="sm">{status}</Badge>;
}
