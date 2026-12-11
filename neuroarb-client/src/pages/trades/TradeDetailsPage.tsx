import { useParams, Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { useTrade } from '@/lib/hooks/useTrades';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Badge } from '@/components/ui/Badge';
import { Skeleton } from '@/components/ui/Skeleton';
import { ErrorState } from '@/components/ui/EmptyState';
import { ChainBadge } from '@/components/common/ChainIcon';
import { TokenPair } from '@/components/common/TokenIcon';
import { ProfitDisplay } from '@/components/common/PriceDisplay';
import { TxHash } from '@/components/common/TxHash';
import { SafetyScoreBar } from '@/components/common/SafetyBadge';
import { formatCurrency, formatDateTime, formatDurationMs, formatNumber, formatPercent } from '@/lib/utils/format';
import { ArrowLeft, CheckCircle, XCircle, Clock, ArrowRight, Zap, Brain } from 'lucide-react';
import type { TradeStatus } from '@/types';

function DetailRow({ label, value, className }: { label: string; value: React.ReactNode; className?: string }) {
  return (
    <div className={`flex items-center justify-between py-3 border-b border-border/50 ${className}`}>
      <span className="text-gray-500 text-sm">{label}</span>
      <span className="text-white font-medium">{value}</span>
    </div>
  );
}

export function TradeDetailsPage() {
  const { t } = useTranslation('trades');
  const { id } = useParams<{ id: string }>();
  const { trade, isLoading, isError } = useTrade(id || '');

  const statusConfig: Record<TradeStatus, { icon: typeof CheckCircle; color: 'success' | 'error' | 'warning'; label: string }> = {
    pending: { icon: Clock, color: 'warning', label: t('statuses.pending') },
    success: { icon: CheckCircle, color: 'success', label: t('statuses.success') },
    failed: { icon: XCircle, color: 'error', label: t('statuses.failed') },
    reverted: { icon: XCircle, color: 'error', label: t('statuses.reverted') },
  };

  if (isLoading) {
    return (
      <div className="space-y-6">
        <div className="flex items-center gap-4">
          <Skeleton className="w-10 h-10" />
          <Skeleton className="h-8 w-48" />
        </div>
        <Skeleton className="h-96 w-full" />
      </div>
    );
  }

  if (isError || !trade) {
    return (
      <ErrorState
        title={t('details.notFound')}
        description={t('details.notFoundDesc')}
      />
    );
  }

  const status = statusConfig[trade.status];
  const StatusIcon = status.icon;

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex items-center gap-4">
        <Link
          to="/trades"
          className="p-2 rounded-lg hover:bg-white/5 transition-colors"
        >
          <ArrowLeft className="h-5 w-5 text-gray-400" />
        </Link>
        <div className="flex-1">
          <div className="flex items-center gap-3">
            <TokenPair tokens={trade.tokens.slice(0, 2)} addresses={trade.tokenAddresses?.slice(0, 2)} chain={trade.chain} size="lg" />
            <div>
              <h1 className="text-xl font-bold text-white flex items-center gap-2">
                {trade.tokens.map((token, i) => (
                  <span key={i} className="flex items-center gap-2">
                    {token}
                    {i < trade.tokens.length - 1 && <ArrowRight className="h-4 w-4 text-accent-primary" />}
                  </span>
                ))}
              </h1>
              <div className="flex items-center gap-2 mt-1">
                <ChainBadge chain={trade.chain} />
                <Badge variant={status.color} icon={<StatusIcon className="h-3 w-3" />}>
                  {status.label}
                </Badge>
              </div>
            </div>
          </div>
        </div>
        <div className="text-right">
          <p className="text-sm text-gray-500">{t('details.profitLoss')}</p>
          <ProfitDisplay value={trade.profitUsd} size="lg" />
        </div>
      </div>

      <div className="grid grid-cols-1 lg:grid-cols-2 gap-6">
        {/* Trade details */}
        <Card>
          <CardHeader>
            <CardTitle>{t('details.title')}</CardTitle>
          </CardHeader>
          <div className="space-y-0">
            <DetailRow label={t('table.type')} value={trade.type.replace('_', ' ')} />
            <DetailRow label={t('table.dex')} value={trade.dexes.join(' → ')} />
            <DetailRow
              label={t('table.amountIn')}
              value={`${formatNumber(trade.amountIn, { maximumFractionDigits: 6 })} ${trade.tokens[0]}`}
            />
            <DetailRow
              label={t('table.amountOut')}
              value={`${formatNumber(trade.amountOut, { maximumFractionDigits: 6 })} ${trade.tokens[trade.tokens.length - 1]}`}
            />
            <DetailRow
              label={t('details.expected')}
              value={`${formatNumber(trade.expectedOut, { maximumFractionDigits: 6 })} ${trade.tokens[trade.tokens.length - 1]}`}
            />
            <DetailRow label={t('details.slippage')} value={formatPercent(trade.slippage)} />
            <DetailRow label={t('details.gasCost')} value={formatCurrency(trade.gasCostUsd)} />
            <DetailRow label={t('details.netProfit')} value={<ProfitDisplay value={trade.profitUsd} />} />
          </div>
        </Card>

        {/* Execution details */}
        <Card>
          <CardHeader>
            <CardTitle>{t('details.execution')}</CardTitle>
          </CardHeader>
          <div className="space-y-0">
            <DetailRow label={t('table.status')} value={
              <Badge variant={status.color} icon={<StatusIcon className="h-3 w-3" />}>
                {status.label}
              </Badge>
            } />
            <DetailRow label={t('details.time')} value={formatDateTime(trade.timestamp)} />
            <DetailRow
              label={t('details.executionTime')}
              value={
                <span className="flex items-center gap-1">
                  <Zap className="h-3 w-3 text-warning" />
                  {formatDurationMs(trade.executionTimeMs)}
                </span>
              }
            />
            {trade.txHash && (
              <DetailRow
                label={t('details.transaction')}
                value={<TxHash hash={trade.txHash} chain={trade.chain} />}
              />
            )}
            {trade.errorMessage && (
              <DetailRow
                label={t('details.error')}
                value={<span className="text-error text-sm">{trade.errorMessage}</span>}
              />
            )}
          </div>
        </Card>

        {/* AI Analysis */}
        <Card className="lg:col-span-2">
          <CardHeader>
            <CardTitle className="flex items-center gap-2">
              <Brain className="h-5 w-5 text-accent-secondary" />
              {t('details.aiAnalysis')}
            </CardTitle>
          </CardHeader>
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-6">
            <div>
              <p className="text-sm text-gray-500 mb-2">{t('details.aiConfidence')}</p>
              <div className="flex items-center gap-3">
                <div className="flex-1 h-2 bg-bg-tertiary rounded-full overflow-hidden">
                  <div
                    className="h-full rounded-full bg-gradient-to-r from-accent-primary to-accent-secondary"
                    style={{ width: `${trade.aiConfidence}%` }}
                  />
                </div>
                <span className="font-mono text-white">{trade.aiConfidence}%</span>
              </div>
            </div>
            <div>
              <SafetyScoreBar score={100 - trade.aiRiskScore} />
            </div>
          </div>
        </Card>
      </div>
    </div>
  );
}
