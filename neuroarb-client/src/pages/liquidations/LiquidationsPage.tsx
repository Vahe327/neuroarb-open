import { useMemo, useState } from 'react';
import Decimal from 'decimal.js';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { useLiquidationStore } from '@/store/liquidationStore';
import { Modal } from '@/components/ui/Modal';
import {
  Shield,
  Activity,
  Zap,
  DollarSign,
  AlertTriangle,
  CheckCircle,
  XCircle,
  Clock,
  ArrowDownRight,
  Users,
  Layers,
  Trash2,
  ExternalLink,
  Copy,
} from 'lucide-react';
import type {
  LiquidationDetectedDTO,
  LiquidationOpportunityDTO,
  LiquidationResultDTO,
  LiquidationWithdrawalDTO,
  BorrowerPositionDTO,
} from '@/types';

// Stats Cards

function StatsCards() {
  const { t } = useTranslation('liquidations');
  const stats = useLiquidationStore((s) => s.stats);

  const cards = useMemo(() => {
    if (!stats) {
      return [
        { label: t('stats.totalScans'), value: '—', icon: Activity, color: 'text-accent-primary' },
        { label: t('stats.detected'), value: '—', icon: Zap, color: 'text-yellow-400' },
        { label: t('stats.executed'), value: '—', icon: CheckCircle, color: 'text-green-400' },
        { label: t('stats.reverts'), value: '—', icon: XCircle, color: 'text-red-400' },
        { label: t('stats.totalProfit'), value: '—', icon: DollarSign, color: 'text-emerald-400' },
        { label: t('stats.queue'), value: '—', icon: Layers, color: 'text-purple-400' },
      ];
    }
    return [
      { label: t('stats.totalScans'), value: stats.total_scans.toLocaleString(), icon: Activity, color: 'text-accent-primary' },
      { label: t('stats.detected'), value: stats.total_detected.toLocaleString(), icon: Zap, color: 'text-yellow-400' },
      { label: t('stats.executed'), value: stats.total_executed.toLocaleString(), icon: CheckCircle, color: 'text-green-400' },
      { label: t('stats.reverts'), value: stats.total_reverts.toLocaleString(), icon: XCircle, color: 'text-red-400' },
      { label: t('stats.totalProfit'), value: `$${stats.total_profit_usd}`, icon: DollarSign, color: 'text-emerald-400' },
      { label: t('stats.queue'), value: String(stats.queue_depth), icon: Layers, color: 'text-purple-400' },
    ];
  }, [stats, t]);

  return (
    <div className="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-6 gap-3">
      {cards.map((card) => (
        <div key={card.label} className="card p-4">
          <div className="flex items-center gap-2 mb-2">
            <card.icon className={cn('h-4 w-4', card.color)} />
            <span className="text-xs text-gray-500">{card.label}</span>
          </div>
          <div className="text-lg font-bold text-white number-mono">{card.value}</div>
        </div>
      ))}
    </div>
  );
}

// Chain Status

function ChainStatusPanel() {
  const { t } = useTranslation('liquidations');
  const stats = useLiquidationStore((s) => s.stats);

  const chains = [
    {
      name: 'BSC',
      borrowers: stats?.bsc_borrowers ?? 0,
      color: 'from-yellow-500/20 to-yellow-600/5',
      borderColor: 'border-yellow-500/30',
      textColor: 'text-yellow-400',
    },
    {
      name: 'Avalanche',
      borrowers: stats?.avax_borrowers ?? 0,
      color: 'from-red-500/20 to-red-600/5',
      borderColor: 'border-red-500/30',
      textColor: 'text-red-400',
    },
    {
      name: 'Sonic',
      borrowers: stats?.sonic_borrowers ?? 0,
      color: 'from-indigo-500/20 to-indigo-600/5',
      borderColor: 'border-indigo-500/30',
      textColor: 'text-indigo-400',
    },
  ];

  return (
    <div className="card p-4">
      <div className="flex items-center gap-2 mb-3">
        <Users className="h-4 w-4 text-accent-primary" />
        <h3 className="text-sm font-semibold text-white">{t('chainStatus.title')}</h3>
        {stats?.circuit_breaker_open && (
          <span className="ml-auto badge-error text-xs px-2 py-0.5 rounded-full">
            {t('chainStatus.cbOpen')}
          </span>
        )}
      </div>
      <div className="grid grid-cols-3 gap-3">
        {chains.map((chain) => (
          <div
            key={chain.name}
            className={cn(
              'rounded-lg border p-3 bg-gradient-to-br',
              chain.color,
              chain.borderColor
            )}
          >
            <div className={cn('text-xs font-medium', chain.textColor)}>{chain.name}</div>
            <div className="text-xl font-bold text-white number-mono mt-1">
              {chain.borrowers.toLocaleString()}
            </div>
            <div className="text-xs text-gray-500">{t('chainStatus.borrowersTracked')}</div>
          </div>
        ))}
      </div>
    </div>
  );
}

// Live Feed (opportunities + results mixed, sorted by time)

type FeedItem =
  | { type: 'detected'; data: LiquidationDetectedDTO; time: string }
  | { type: 'opp'; data: LiquidationOpportunityDTO; time: string }
  | { type: 'result'; data: LiquidationResultDTO; time: string }
  | { type: 'withdrawal'; data: LiquidationWithdrawalDTO; time: string };

function LiveFeed() {
  const { t } = useTranslation('liquidations');
  const detected = useLiquidationStore((s) => s.detected);
  const opportunities = useLiquidationStore((s) => s.opportunities);
  const results = useLiquidationStore((s) => s.results);
  const withdrawals = useLiquidationStore((s) => s.withdrawals);
  const clearAll = useLiquidationStore((s) => s.clearAll);
  const [selectedItem, setSelectedItem] = useState<FeedItem | null>(null);

  const feed: FeedItem[] = useMemo(() => {
    const items: FeedItem[] = [
      ...detected.map((d): FeedItem => ({ type: 'detected', data: d, time: d.detected_at })),
      ...opportunities.map((o): FeedItem => ({ type: 'opp', data: o, time: o.detected_at })),
      ...results.map((r): FeedItem => ({ type: 'result', data: r, time: r.executed_at })),
      ...withdrawals.map((w): FeedItem => ({ type: 'withdrawal', data: w, time: new Date().toISOString() })),
    ];
    items.sort((a, b) => b.time.localeCompare(a.time));
    return items.slice(0, 50);
  }, [detected, opportunities, results, withdrawals]);

  return (
    <div className="card p-4">
      <div className="flex items-center gap-2 mb-3">
        <Activity className="h-4 w-4 text-accent-primary" />
        <h3 className="text-sm font-semibold text-white">{t('liveFeed.title')}</h3>
        <span className="ml-auto text-xs text-gray-500">{t('liveFeed.events', { count: feed.length })}</span>
        {feed.length > 0 && (
          <button
            onClick={clearAll}
            className="text-xs text-gray-500 hover:text-red-400 transition-colors flex items-center gap-1"
            title={t('liveFeed.clear')}
          >
            <Trash2 className="h-3 w-3" />
          </button>
        )}
      </div>
      <div className="space-y-1.5 max-h-[400px] overflow-y-auto scrollbar-thin">
        {feed.length === 0 && (
          <div className="text-center text-gray-600 py-8 text-sm">
            {t('liveFeed.waiting')}
          </div>
        )}
        {feed.map((item, idx) => (
          <FeedEntry key={`${item.type}-${idx}`} item={item} onClick={() => setSelectedItem(item)} />
        ))}
      </div>

      {/* Detail Modal */}
      <FeedDetailModal item={selectedItem} onClose={() => setSelectedItem(null)} />
    </div>
  );
}

function FeedEntry({ item, onClick }: { item: FeedItem; onClick: () => void }) {
  const { t } = useTranslation('liquidations');

  if (item.type === 'detected') {
    const d = item.data;
    const statusKey = `status.${d.status}` as const;
    const label = t(statusKey, { defaultValue: d.status.toUpperCase() });
    const colorMap: Record<string, string> = {
      queued: 'text-green-400',
      not_profitable: 'text-gray-500',
      eval_error: 'text-orange-400',
      no_flash: 'text-red-400',
      no_collateral: 'text-red-400',
      no_route: 'text-orange-400',
      sizing_fail: 'text-orange-400',
    };
    const color = colorMap[d.status] ?? 'text-gray-500';
    const isQueued = d.status === 'queued';
    return (
      <div
        onClick={onClick}
        className={cn(
          'flex items-center gap-2 px-2 py-1.5 rounded-lg border cursor-pointer hover:bg-white/[0.04] transition-colors',
          isQueued ? 'bg-green-500/5 border-green-500/10' : 'bg-white/[0.02] border-border/30',
        )}
      >
        <Activity className={cn('h-3.5 w-3.5 shrink-0', isQueued ? 'text-green-400' : 'text-gray-600')} />
        <div className="flex-1 min-w-0">
          <div className="flex items-center gap-1.5 text-xs">
            <span className={cn('font-medium', color)}>{label}</span>
            <ChainBadge chain={d.chain} />
            <span className="text-gray-400">{d.protocol}</span>
            <span className="text-gray-500 truncate">{d.borrower.slice(0, 8)}...</span>
          </div>
          <div className="flex items-center gap-2 text-xs mt-0.5">
            <span className="text-gray-600">HF {d.health_factor}</span>
          </div>
        </div>
        <TimeAgo time={d.detected_at} />
      </div>
    );
  }

  if (item.type === 'opp') {
    const o = item.data;
    return (
      <div onClick={onClick} className="flex items-center gap-2 px-2 py-1.5 rounded-lg bg-yellow-500/5 border border-yellow-500/10 cursor-pointer hover:bg-yellow-500/10 transition-colors">
        <Zap className="h-3.5 w-3.5 text-yellow-400 shrink-0" />
        <div className="flex-1 min-w-0">
          <div className="flex items-center gap-1.5 text-xs">
            <span className="text-yellow-400 font-medium">{t('status.opp')}</span>
            <ChainBadge chain={o.chain} />
            <span className="text-gray-400">{o.protocol}</span>
            <span className="text-gray-500 truncate">{o.borrower.slice(0, 8)}...</span>
          </div>
          <div className="flex items-center gap-2 text-xs mt-0.5">
            <span className="text-gray-400">
              {o.debt_symbol} → {o.coll_symbol}
            </span>
            <span className="text-emerald-400 font-medium number-mono">
              +${o.net_profit_usd}
            </span>
            <span className="text-gray-600">HF {o.health_factor}</span>
          </div>
        </div>
        <TimeAgo time={o.detected_at} />
      </div>
    );
  }

  if (item.type === 'result') {
    const r = item.data;
    return (
      <div
        onClick={onClick}
        className={cn(
          'flex items-center gap-2 px-2 py-1.5 rounded-lg border cursor-pointer transition-colors',
          r.success
            ? 'bg-emerald-500/5 border-emerald-500/10 hover:bg-emerald-500/10'
            : 'bg-red-500/5 border-red-500/10 hover:bg-red-500/10'
        )}
      >
        {r.success ? (
          <CheckCircle className="h-3.5 w-3.5 text-emerald-400 shrink-0" />
        ) : (
          <XCircle className="h-3.5 w-3.5 text-red-400 shrink-0" />
        )}
        <div className="flex-1 min-w-0">
          <div className="flex items-center gap-1.5 text-xs">
            <span className={r.success ? 'text-emerald-400 font-medium' : 'text-red-400 font-medium'}>
              {r.success ? t('status.success') : t('status.revert')}
            </span>
            <ChainBadge chain={r.chain} />
            <span className="text-gray-400">{r.protocol}</span>
          </div>
          <div className="flex items-center gap-2 text-xs mt-0.5">
            {r.success ? (
              <span className="text-emerald-400 font-medium number-mono">
                +${r.profit_actual}
              </span>
            ) : (
              <span className="text-red-400 truncate">{r.error || t('status.reverted')}</span>
            )}
            {r.tx_hash && r.tx_hash !== '0x0000000000000000000000000000000000000000000000000000000000000000' && (
              <a
                href={getTxUrl(r.chain, r.tx_hash)}
                target="_blank"
                rel="noopener noreferrer"
                className="text-accent-primary hover:underline"
                onClick={(e) => e.stopPropagation()}
              >
                tx
              </a>
            )}
          </div>
        </div>
        <TimeAgo time={r.executed_at} />
      </div>
    );
  }

  if (item.type === 'withdrawal') {
    const w = item.data;
    return (
      <div onClick={onClick} className="flex items-center gap-2 px-2 py-1.5 rounded-lg bg-purple-500/5 border border-purple-500/10 cursor-pointer hover:bg-purple-500/10 transition-colors">
        <ArrowDownRight className="h-3.5 w-3.5 text-purple-400 shrink-0" />
        <div className="flex-1 min-w-0">
          <div className="flex items-center gap-1.5 text-xs">
            <span className="text-purple-400 font-medium">{t('status.withdraw')}</span>
            <ChainBadge chain={w.chain} />
          </div>
          <div className="text-xs text-gray-400 mt-0.5">
            {w.amount} {w.token}
          </div>
        </div>
      </div>
    );
  }

  return null;
}

// Feed Detail Modal

function copyAddr(text: string) {
  navigator.clipboard.writeText(text).catch(() => {});
}

function FeedDetailModal({ item, onClose }: { item: FeedItem | null; onClose: () => void }) {
  if (!item) return null;

  return (
    <Modal isOpen={!!item} onClose={onClose} size="lg">
      {item.type === 'detected' && <DetectedDetail data={item.data} />}
      {item.type === 'opp' && <OppDetail data={item.data} />}
      {item.type === 'result' && <ResultDetail data={item.data} />}
      {item.type === 'withdrawal' && <WithdrawalDetail data={item.data} />}
    </Modal>
  );
}

function DetailRow({ label, value, color, mono }: { label: string; value: string; color?: string; mono?: boolean }) {
  return (
    <div className="flex items-center justify-between py-1.5 border-b border-border/30 last:border-0">
      <span className="text-xs text-gray-500">{label}</span>
      <span className={cn('text-xs font-medium', color ?? 'text-white', mono && 'font-mono')}>{value}</span>
    </div>
  );
}

function DetectedDetail({ data: d }: { data: LiquidationDetectedDTO }) {
  const statusLabels: Record<string, { label: string; color: string }> = {
    queued:          { label: 'Queued', color: 'text-green-400' },
    not_profitable:  { label: 'Not profitable', color: 'text-gray-400' },
    eval_error:      { label: 'Valuation error', color: 'text-orange-400' },
    no_flash:        { label: 'No flash loan', color: 'text-red-400' },
    no_collateral:   { label: 'No collateral', color: 'text-red-400' },
    no_route:        { label: 'No DEX route', color: 'text-orange-400' },
    sizing_fail:     { label: 'Low liquidity', color: 'text-orange-400' },
  };
  const statusInfo = statusLabels[d.status] ?? { label: d.status, color: 'text-gray-400' };
  const hf = parseFloat(d.health_factor);
  const hfColor = hf < 1.05 ? 'text-red-400' : hf < 1.5 ? 'text-yellow-400' : 'text-green-400';

  return (
    <div className="space-y-4">
      {/* Header */}
      <div className="flex items-center gap-3">
        <Activity className="h-5 w-5 text-accent-primary" />
        <h3 className="text-lg font-bold text-white">Position detected</h3>
        <ChainBadge chain={d.chain} />
      </div>

      {/* Status badge */}
      <div className={cn(
        'px-3 py-2 rounded-lg border',
        d.status === 'queued' ? 'bg-green-500/10 border-green-500/20' : 'bg-red-500/5 border-red-500/10'
      )}>
        <span className={cn('text-sm font-bold', statusInfo.color)}>{statusInfo.label}</span>
        {d.reason && (
          <p className="text-xs text-gray-400 mt-1">{d.reason}</p>
        )}
      </div>

      {/* Details */}
      <div className="bg-bg-tertiary rounded-xl p-3">
        <DetailRow label="Protocol" value={d.protocol} />
        <div className="flex items-center justify-between py-1.5 border-b border-border/30">
          <span className="text-xs text-gray-500">Borrower</span>
          <div className="flex items-center gap-1.5">
            <span className="text-xs font-mono text-white">{d.borrower.slice(0, 10)}...{d.borrower.slice(-6)}</span>
            <button onClick={() => copyAddr(d.borrower)} className="p-0.5 hover:bg-white/10 rounded">
              <Copy className="h-3 w-3 text-gray-500" />
            </button>
          </div>
        </div>
        <DetailRow label="Health Factor" value={d.health_factor} color={hfColor} mono />
        {d.total_debt_usd && <DetailRow label="Debt" value={`$${d.total_debt_usd}`} color="text-red-400" mono />}
        {d.total_coll_usd && <DetailRow label="Collateral" value={`$${d.total_coll_usd}`} color="text-green-400" mono />}
        <DetailRow label="Time" value={formatTime(d.detected_at)} />
      </div>
    </div>
  );
}

function OppDetail({ data: o }: { data: LiquidationOpportunityDTO }) {
  const hf = parseFloat(o.health_factor);
  const hfColor = hf < 1.05 ? 'text-red-400' : hf < 1.5 ? 'text-yellow-400' : 'text-green-400';
  const netProfit = parseFloat(o.net_profit_usd || '0');

  return (
    <div className="space-y-4">
      <div className="flex items-center gap-3">
        <Zap className="h-5 w-5 text-yellow-400" />
        <h3 className="text-lg font-bold text-white">Liquidation opportunity</h3>
        <ChainBadge chain={o.chain} />
      </div>

      {/* Profit highlight */}
      <div className="bg-emerald-500/10 border border-emerald-500/20 rounded-lg px-4 py-3 text-center">
        <p className="text-[10px] text-gray-500 mb-0.5">Net profit</p>
        <p className={cn('text-2xl font-bold number-mono', netProfit > 0 ? 'text-emerald-400' : 'text-red-400')}>
          ${o.net_profit_usd}
        </p>
      </div>

      {/* Stats grid */}
      <div className="grid grid-cols-2 gap-2">
        <div className="bg-bg-tertiary rounded-lg p-2.5 text-center">
          <p className="text-[10px] text-gray-500 mb-0.5">Debt repayment</p>
          <p className="text-sm font-bold text-white number-mono">${o.repay_usd}</p>
          <p className="text-[10px] text-gray-600">{o.debt_symbol}</p>
        </div>
        <div className="bg-bg-tertiary rounded-lg p-2.5 text-center">
          <p className="text-[10px] text-gray-500 mb-0.5">Collateral</p>
          <p className="text-sm font-bold text-white number-mono">${o.coll_usd}</p>
          <p className="text-[10px] text-gray-600">{o.coll_symbol}</p>
        </div>
        <div className="bg-bg-tertiary rounded-lg p-2.5 text-center">
          <p className="text-[10px] text-gray-500 mb-0.5">Flash fee</p>
          <p className="text-sm font-bold text-orange-400 number-mono">${o.flash_fee_usd}</p>
        </div>
        <div className="bg-bg-tertiary rounded-lg p-2.5 text-center">
          <p className="text-[10px] text-gray-500 mb-0.5">Gas</p>
          <p className="text-sm font-bold text-gray-400 number-mono">${o.gas_cost_usd}</p>
        </div>
      </div>

      <div className="bg-bg-tertiary rounded-xl p-3">
        <DetailRow label="Protocol" value={o.protocol} />
        <div className="flex items-center justify-between py-1.5 border-b border-border/30">
          <span className="text-xs text-gray-500">Borrower</span>
          <div className="flex items-center gap-1.5">
            <span className="text-xs font-mono text-white">{o.borrower.slice(0, 10)}...{o.borrower.slice(-6)}</span>
            <button onClick={() => copyAddr(o.borrower)} className="p-0.5 hover:bg-white/10 rounded">
              <Copy className="h-3 w-3 text-gray-500" />
            </button>
          </div>
        </div>
        <DetailRow label="Health Factor" value={o.health_factor} color={hfColor} mono />
        <DetailRow label="Flash source" value={o.flash_source} />
        <DetailRow label="Block" value={`#${o.block_number}`} mono />
        <DetailRow label="Time" value={formatTime(o.detected_at)} />
      </div>
    </div>
  );
}

function ResultDetail({ data: r }: { data: LiquidationResultDTO }) {
  const isSuccess = r.success;
  const hasRealTx = r.tx_hash && r.tx_hash !== '0x0000000000000000000000000000000000000000000000000000000000000000';

  return (
    <div className="space-y-4">
      <div className="flex items-center gap-3">
        {isSuccess ? (
          <CheckCircle className="h-5 w-5 text-emerald-400" />
        ) : (
          <XCircle className="h-5 w-5 text-red-400" />
        )}
        <h3 className="text-lg font-bold text-white">
          {isSuccess ? 'Successful liquidation' : 'Liquidation reverted'}
        </h3>
        <ChainBadge chain={r.chain} />
      </div>

      {/* Status + error */}
      {!isSuccess && r.error && (
        <div className="bg-red-500/10 border border-red-500/20 rounded-lg px-3 py-2">
          <p className="text-xs text-red-400 font-bold mb-1">Revert reason:</p>
          <p className="text-xs text-red-300 font-mono break-all">{r.error}</p>
        </div>
      )}

      {isSuccess && (
        <div className="bg-emerald-500/10 border border-emerald-500/20 rounded-lg px-4 py-3 text-center">
          <p className="text-[10px] text-gray-500 mb-0.5">Actual profit</p>
          <p className="text-2xl font-bold text-emerald-400 number-mono">+${r.profit_actual}</p>
        </div>
      )}

      {/* Profit comparison */}
      <div className="grid grid-cols-2 gap-2">
        <div className="bg-bg-tertiary rounded-lg p-2.5 text-center">
          <p className="text-[10px] text-gray-500 mb-0.5">Expected</p>
          <p className="text-sm font-bold text-gray-300 number-mono">${r.profit_expected}</p>
        </div>
        <div className="bg-bg-tertiary rounded-lg p-2.5 text-center">
          <p className="text-[10px] text-gray-500 mb-0.5">Actual</p>
          <p className={cn('text-sm font-bold number-mono', isSuccess ? 'text-emerald-400' : 'text-red-400')}>
            {isSuccess ? `+$${r.profit_actual}` : '—'}
          </p>
        </div>
      </div>

      <div className="bg-bg-tertiary rounded-xl p-3">
        <DetailRow label="Protocol" value={r.protocol} />
        <div className="flex items-center justify-between py-1.5 border-b border-border/30">
          <span className="text-xs text-gray-500">Borrower</span>
          <div className="flex items-center gap-1.5">
            <span className="text-xs font-mono text-white">{r.borrower.slice(0, 10)}...{r.borrower.slice(-6)}</span>
            <button onClick={() => copyAddr(r.borrower)} className="p-0.5 hover:bg-white/10 rounded">
              <Copy className="h-3 w-3 text-gray-500" />
            </button>
          </div>
        </div>
        <DetailRow label="Gas used" value={r.gas_used > 0 ? r.gas_used.toLocaleString() : '—'} mono />
        <DetailRow label="Block" value={`#${r.block_number}`} mono />
        {hasRealTx && (
          <div className="flex items-center justify-between py-1.5 border-b border-border/30">
            <span className="text-xs text-gray-500">TX hash</span>
            <div className="flex items-center gap-1.5">
              <span className="text-xs font-mono text-accent-primary">{r.tx_hash.slice(0, 10)}...{r.tx_hash.slice(-6)}</span>
              <a
                href={getTxUrl(r.chain, r.tx_hash)}
                target="_blank"
                rel="noopener noreferrer"
                className="p-0.5 hover:bg-white/10 rounded"
              >
                <ExternalLink className="h-3 w-3 text-accent-primary" />
              </a>
              <button onClick={() => copyAddr(r.tx_hash)} className="p-0.5 hover:bg-white/10 rounded">
                <Copy className="h-3 w-3 text-gray-500" />
              </button>
            </div>
          </div>
        )}
        <DetailRow label="Time" value={formatTime(r.executed_at)} />
      </div>
    </div>
  );
}

function WithdrawalDetail({ data: w }: { data: LiquidationWithdrawalDTO }) {
  const hasRealTx = w.tx_hash && w.tx_hash !== '0x0000000000000000000000000000000000000000000000000000000000000000';

  return (
    <div className="space-y-4">
      <div className="flex items-center gap-3">
        <ArrowDownRight className="h-5 w-5 text-purple-400" />
        <h3 className="text-lg font-bold text-white">Withdraw funds</h3>
        <ChainBadge chain={w.chain} />
      </div>

      <div className="bg-purple-500/10 border border-purple-500/20 rounded-lg px-4 py-3 text-center">
        <p className="text-2xl font-bold text-purple-400 number-mono">{w.amount} {w.token}</p>
      </div>

      <div className="bg-bg-tertiary rounded-xl p-3">
        <DetailRow label="Contract" value={`${w.contract.slice(0, 10)}...${w.contract.slice(-6)}`} mono />
        {hasRealTx && (
          <div className="flex items-center justify-between py-1.5 border-b border-border/30">
            <span className="text-xs text-gray-500">TX hash</span>
            <div className="flex items-center gap-1.5">
              <span className="text-xs font-mono text-accent-primary">{w.tx_hash.slice(0, 10)}...{w.tx_hash.slice(-6)}</span>
              <a
                href={getTxUrl(w.chain, w.tx_hash)}
                target="_blank"
                rel="noopener noreferrer"
                className="p-0.5 hover:bg-white/10 rounded"
              >
                <ExternalLink className="h-3 w-3 text-accent-primary" />
              </a>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

// History Table (execution results)

function HistoryTable() {
  const { t } = useTranslation('liquidations');
  const results = useLiquidationStore((s) => s.results);

  return (
    <div className="card p-4">
      <div className="flex items-center gap-2 mb-3">
        <Clock className="h-4 w-4 text-accent-primary" />
        <h3 className="text-sm font-semibold text-white">{t('history.title')}</h3>
        <span className="ml-auto text-xs text-gray-500">{t('history.total', { count: results.length })}</span>
      </div>
      <div className="overflow-x-auto">
        <table className="w-full text-xs">
          <thead>
            <tr className="text-gray-500 border-b border-border">
              <th className="text-left py-2 px-2">{t('history.time')}</th>
              <th className="text-left py-2 px-2">{t('history.chain')}</th>
              <th className="text-left py-2 px-2">{t('history.protocol')}</th>
              <th className="text-left py-2 px-2">{t('history.borrower')}</th>
              <th className="text-right py-2 px-2">{t('history.expected')}</th>
              <th className="text-right py-2 px-2">{t('history.actual')}</th>
              <th className="text-right py-2 px-2">{t('history.gas')}</th>
              <th className="text-left py-2 px-2">{t('history.status')}</th>
              <th className="text-left py-2 px-2">{t('history.tx')}</th>
            </tr>
          </thead>
          <tbody>
            {results.length === 0 && (
              <tr>
                <td colSpan={9} className="text-center text-gray-600 py-8">
                  {t('history.noExecutions')}
                </td>
              </tr>
            )}
            {results.map((r, idx) => (
              <tr key={`${r.opportunity_id}-${idx}`} className="border-b border-border/50 hover:bg-white/[0.02]">
                <td className="py-1.5 px-2 text-gray-400 whitespace-nowrap">
                  {formatTime(r.executed_at)}
                </td>
                <td className="py-1.5 px-2">
                  <ChainBadge chain={r.chain} />
                </td>
                <td className="py-1.5 px-2 text-gray-300">{r.protocol}</td>
                <td className="py-1.5 px-2 text-gray-400 font-mono">{r.borrower.slice(0, 8)}...</td>
                <td className="py-1.5 px-2 text-right text-gray-400 number-mono">${r.profit_expected}</td>
                <td className={cn(
                  'py-1.5 px-2 text-right number-mono font-medium',
                  r.success ? 'text-emerald-400' : 'text-red-400'
                )}>
                  {r.success ? `+$${r.profit_actual}` : '—'}
                </td>
                <td className="py-1.5 px-2 text-right text-gray-500 number-mono">
                  {r.gas_used > 0 ? r.gas_used.toLocaleString() : '—'}
                </td>
                <td className="py-1.5 px-2">
                  {r.success ? (
                    <span className="text-emerald-400">{t('history.ok')}</span>
                  ) : (
                    <span className="text-red-400" title={r.error}>{t('history.fail')}</span>
                  )}
                </td>
                <td className="py-1.5 px-2">
                  {r.tx_hash && r.tx_hash !== '0x0000000000000000000000000000000000000000000000000000000000000000' ? (
                    <a
                      href={getTxUrl(r.chain, r.tx_hash)}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="text-accent-primary hover:underline font-mono"
                    >
                      {r.tx_hash.slice(0, 8)}...
                    </a>
                  ) : (
                    <span className="text-gray-600">—</span>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}

// Profit Summary

function ProfitSummary() {
  const { t } = useTranslation('liquidations');
  const results = useLiquidationStore((s) => s.results);

  const summary = useMemo(() => {
    let totalProfit = new Decimal(0);
    let successCount = 0;
    let failCount = 0;

    for (const r of results) {
      if (r.success) {
        totalProfit = totalProfit.add(new Decimal(r.profit_actual || '0'));
        successCount++;
      } else {
        failCount++;
      }
    }

    const winRate = successCount + failCount > 0
      ? ((successCount / (successCount + failCount)) * 100).toFixed(1)
      : '0.0';

    return { totalProfit: totalProfit.toFixed(2), successCount, failCount, winRate };
  }, [results]);

  return (
    <div className="card p-4">
      <div className="flex items-center gap-2 mb-3">
        <DollarSign className="h-4 w-4 text-emerald-400" />
        <h3 className="text-sm font-semibold text-white">{t('summary.title')}</h3>
      </div>
      <div className="grid grid-cols-2 gap-3">
        <div>
          <div className="text-xs text-gray-500">{t('summary.profit')}</div>
          <div className="text-lg font-bold text-emerald-400 number-mono">${summary.totalProfit}</div>
        </div>
        <div>
          <div className="text-xs text-gray-500">{t('summary.winRate')}</div>
          <div className="text-lg font-bold text-white number-mono">{summary.winRate}%</div>
        </div>
        <div>
          <div className="text-xs text-gray-500">{t('summary.success')}</div>
          <div className="text-lg font-bold text-emerald-400 number-mono">{summary.successCount}</div>
        </div>
        <div>
          <div className="text-xs text-gray-500">{t('summary.failed')}</div>
          <div className="text-lg font-bold text-red-400 number-mono">{summary.failCount}</div>
        </div>
      </div>
    </div>
  );
}

// Borrower Dashboard

type BorrowerChainTab = 'bsc' | 'avalanche' | 'sonic';

function BorrowerRow({ borrower }: { borrower: BorrowerPositionDTO }) {
  const { t } = useTranslation('liquidations');
  const isHot = borrower.tier === 'HOT';
  const isWarm = borrower.tier === 'WARM';
  const isPending = borrower.health_factor === 'pending';
  const isDust = borrower.health_factor === '999.0000';
  const isCompound = ['venus_core', 'benqi', 'banker_joe'].includes(borrower.protocol);

  const hf = parseFloat(borrower.health_factor);
  const hfColor = isPending
    ? 'text-gray-500'
    : isDust
      ? 'text-gray-600'
      : hf < 1.05 ? 'text-red-400' : hf < 1.5 ? 'text-yellow-400' : 'text-green-400';

  const hfDisplay = isPending ? '...' : isDust ? 'N/A' : borrower.health_factor;

  // For Compound forks: show shortfall/liquidity when debt/coll are $0
  const hasShortfall = borrower.shortfall && parseFloat(borrower.shortfall) > 0;
  const hasLiquidity = borrower.liquidity && parseFloat(borrower.liquidity) > 0;
  const showCompoundFields = isCompound && borrower.total_debt_usd === '0.00' && borrower.total_coll_usd === '0.00' && (hasShortfall || hasLiquidity);

  return (
    <div className={cn(
      'flex items-center gap-2 sm:gap-3 px-2 sm:px-3 py-2 rounded-lg border transition-all',
      isHot
        ? 'bg-red-500/5 border-red-500/20 animate-pulse'
        : isWarm
          ? 'bg-yellow-500/5 border-yellow-500/10'
          : isPending
            ? 'bg-white/[0.01] border-border/20 opacity-50'
            : 'bg-white/[0.02] border-border/30',
    )}>
      <div className="w-16 sm:w-24 shrink-0">
        <span className="text-[10px] sm:text-xs font-mono text-gray-400">{borrower.address.slice(0, 8)}...</span>
      </div>
      <span className="text-[9px] sm:text-[10px] px-1 sm:px-1.5 py-0.5 rounded bg-gray-500/20 text-gray-400 font-medium shrink-0 hidden sm:inline">
        {borrower.protocol}
      </span>
      <div className="w-12 sm:w-16 text-right shrink-0">
        <span className={cn('text-[10px] sm:text-xs font-bold number-mono', hfColor)}>
          {hfDisplay}
        </span>
      </div>
      {showCompoundFields ? (
        <>
          <div className="flex-1 text-right">
            <div className="text-[10px] text-gray-500">{t('borrowers.shortfall')}</div>
            <div className="text-xs font-medium text-red-400 number-mono">
              {hasShortfall ? `$${borrower.shortfall}` : '—'}
            </div>
          </div>
          <div className="flex-1 text-right">
            <div className="text-[10px] text-gray-500">{t('borrowers.buffer')}</div>
            <div className="text-xs font-medium text-green-400 number-mono">
              {hasLiquidity ? `$${borrower.liquidity}` : '—'}
            </div>
          </div>
        </>
      ) : (
        <>
          <div className="flex-1 text-right">
            <div className="text-[10px] text-gray-500">{t('borrowers.debt')}</div>
            <div className="text-xs font-medium text-red-400 number-mono">${borrower.total_debt_usd}</div>
          </div>
          <div className="flex-1 text-right">
            <div className="text-[10px] text-gray-500">{t('borrowers.coll')}</div>
            <div className="text-xs font-medium text-green-400 number-mono">${borrower.total_coll_usd}</div>
          </div>
        </>
      )}
      <div className={cn(
        'text-[10px] px-1.5 py-0.5 rounded font-bold shrink-0',
        isHot ? 'bg-red-500/20 text-red-400' :
        isWarm ? 'bg-yellow-500/20 text-yellow-400' :
        isPending ? 'bg-blue-500/20 text-blue-400' :
        'bg-gray-500/20 text-gray-500'
      )}>
        {isPending ? 'WAIT' : borrower.tier}
      </div>
    </div>
  );
}

function BorrowerDashboard() {
  const { t } = useTranslation('liquidations');
  const snapshot = useLiquidationStore((s) => s.borrowerSnapshot);
  const [chainTab, setChainTab] = useState<BorrowerChainTab>('bsc');
  const [showDust, setShowDust] = useState(false);

  const allBorrowers = snapshot?.[chainTab] ?? [];

  // Separate active (real positions) from dust/empty (HF=999, $0 debt)
  const isDust = (b: BorrowerPositionDTO) =>
    b.health_factor === '999.0000' || (b.total_debt_usd === '0.00' && b.total_coll_usd === '0.00' && b.health_factor !== 'pending');

  const activeBorrowers = allBorrowers.filter((b) => !isDust(b));
  const dustCount = allBorrowers.length - activeBorrowers.length;

  // Sort: HOT first, then WARM, then COLD, then pending; within tier — by Health Factor ascending (closest to liquidation first)
  const tierOrder = (tier: string) =>
    tier === 'HOT' ? 0 : tier === 'WARM' ? 1 : tier === 'COLD' ? 2 : 3;

  const parseHF = (hf: string) => {
    if (hf === 'pending') return Infinity;
    if (hf === '999.0000') return 999;
    const v = parseFloat(hf);
    return isNaN(v) ? Infinity : v;
  };

  const sorted = [...(showDust ? allBorrowers : activeBorrowers)].sort((a, b) => {
    const ta = tierOrder(a.tier);
    const tb = tierOrder(b.tier);
    if (ta !== tb) return ta - tb;
    return parseHF(a.health_factor) - parseHF(b.health_factor);
  });

  const tabLabels: Record<BorrowerChainTab, string> = {
    bsc: 'BSC',
    avalanche: 'AVAX',
    sonic: 'SONIC',
  };

  const countActive = (arr?: BorrowerPositionDTO[]) =>
    arr?.filter((b) => !isDust(b)).length ?? 0;

  const countByTier = (tier: string, arr?: BorrowerPositionDTO[]) =>
    arr?.filter((b) => b.tier === tier && !isDust(b)).length ?? 0;

  const totalHot =
    countByTier('HOT', snapshot?.bsc) +
    countByTier('HOT', snapshot?.avalanche) +
    countByTier('HOT', snapshot?.sonic);

  const tabActive: Record<BorrowerChainTab, number> = {
    bsc: countActive(snapshot?.bsc),
    avalanche: countActive(snapshot?.avalanche),
    sonic: countActive(snapshot?.sonic),
  };

  const tabTotal: Record<BorrowerChainTab, number> = {
    bsc: snapshot?.bsc_total ?? 0,
    avalanche: snapshot?.avalanche_total ?? 0,
    sonic: snapshot?.sonic_total ?? 0,
  };

  return (
    <div className="card p-4">
      <div className="flex items-center gap-2 mb-3">
        <Users className="h-4 w-4 text-accent-primary" />
        <h3 className="text-sm font-semibold text-white">{t('borrowers.title')}</h3>
        {totalHot > 0 && (
          <span className="text-[10px] px-1.5 py-0.5 rounded bg-red-500/20 text-red-400 font-bold animate-pulse">
            {totalHot} HOT
          </span>
        )}
        <span className="ml-auto text-xs text-gray-500">
          {tabActive[chainTab]} {t('borrowers.active')} / {tabTotal[chainTab]}
        </span>
      </div>

      <div className="flex gap-1 mb-3">
        {(['bsc', 'avalanche', 'sonic'] as BorrowerChainTab[]).map((ch) => (
          <button
            key={ch}
            onClick={() => setChainTab(ch)}
            className={cn(
              'px-3 py-1 rounded-lg text-xs font-medium transition-all',
              chainTab === ch
                ? 'bg-accent-primary/20 text-accent-primary'
                : 'text-gray-400 hover:text-white hover:bg-white/5'
            )}
          >
            {tabLabels[ch]}
            <span className="ml-1 text-[10px] opacity-60">({tabActive[ch]}/{tabTotal[ch]})</span>
          </button>
        ))}
      </div>

      <div className="max-h-[500px] overflow-y-auto scrollbar-thin space-y-1">
        {sorted.length === 0 && (
          <div className="text-center text-gray-600 py-8 text-sm">
            {t('borrowers.none')}
          </div>
        )}
        {sorted.map((b) => (
          <BorrowerRow key={b.address} borrower={b} />
        ))}
      </div>

      {dustCount > 0 && (
        <button
          onClick={() => setShowDust(!showDust)}
          className="w-full mt-2 py-1.5 text-[11px] text-gray-500 hover:text-gray-300 transition-colors"
        >
          {showDust
            ? `${t('borrowers.hideDust')} (${dustCount})`
            : `${t('borrowers.showDust')} (${dustCount})`}
        </button>
      )}
    </div>
  );
}

// Helpers

function ChainBadge({ chain }: { chain: string }) {
  const colorMap: Record<string, string> = {
    bsc: 'bg-yellow-500/20 text-yellow-400',
    avalanche: 'bg-red-500/20 text-red-400',
    sonic: 'bg-indigo-500/20 text-indigo-400',
  };
  const labelMap: Record<string, string> = {
    avalanche: 'AVAX',
    sonic: 'SONIC',
  };
  const color = colorMap[chain] ?? 'bg-gray-500/20 text-gray-400';
  return (
    <span className={cn('text-[10px] px-1.5 py-0.5 rounded font-medium uppercase', color)}>
      {labelMap[chain] ?? chain.toUpperCase()}
    </span>
  );
}

function TimeAgo({ time }: { time: string }) {
  const now = Date.now();
  const then = new Date(time).getTime();
  const diffS = Math.floor((now - then) / 1000);
  let label: string;
  if (diffS < 60) label = `${diffS}s`;
  else if (diffS < 3600) label = `${Math.floor(diffS / 60)}m`;
  else label = `${Math.floor(diffS / 3600)}h`;

  return <span className="text-[10px] text-gray-600 shrink-0">{label}</span>;
}

function formatTime(iso: string): string {
  try {
    const d = new Date(iso);
    return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
  } catch {
    return iso;
  }
}

function getTxUrl(chain: string, hash: string): string {
  if (chain === 'bsc') return `https://bscscan.com/tx/${hash}`;
  if (chain === 'avalanche') return `https://snowtrace.io/tx/${hash}`;
  if (chain === 'sonic') return `https://sonicscan.org/tx/${hash}`;
  return `#${hash}`;
}

// Main Page

export function LiquidationsPage() {
  const { t } = useTranslation('liquidations');
  const stats = useLiquidationStore((s) => s.stats);

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-col sm:flex-row items-start sm:items-center gap-3">
        <div className="flex items-center gap-3">
          <Shield className="h-5 w-5 sm:h-6 sm:w-6 text-accent-primary shrink-0" />
          <div>
            <h1 className="text-lg sm:text-2xl font-bold text-white">{t('title')}</h1>
            <p className="text-gray-500 mt-0.5 text-xs sm:text-sm">
              {t('subtitle')}
            </p>
          </div>
        </div>
        {stats?.circuit_breaker_open && (
          <div className="flex items-center gap-1.5 px-3 py-1.5 rounded-lg bg-red-500/10 border border-red-500/30">
            <AlertTriangle className="h-4 w-4 text-red-400" />
            <span className="text-red-400 text-xs sm:text-sm font-medium">{t('circuitBreakerOpen')}</span>
          </div>
        )}
      </div>

      {/* Stats Cards */}
      <StatsCards />

      {/* Chain Status + Profit Summary */}
      <div className="grid grid-cols-1 lg:grid-cols-3 gap-6">
        <div className="lg:col-span-2">
          <LiveFeed />
        </div>
        <div className="space-y-6">
          <ChainStatusPanel />
          <ProfitSummary />
        </div>
      </div>

      {/* Borrower Dashboard */}
      <BorrowerDashboard />

      {/* History Table */}
      <HistoryTable />
    </div>
  );
}
