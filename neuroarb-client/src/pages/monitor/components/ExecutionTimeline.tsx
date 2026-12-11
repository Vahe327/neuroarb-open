import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { Modal } from '@/components/ui/Modal';
import { useOnchainEvalStore } from '@/store/onchainEvalStore';
import type { MonitorEvent, OnchainEvalEvent } from '@/types';
import { Zap, AlertTriangle, CheckCircle, XCircle, Activity, ExternalLink, Copy } from 'lucide-react';

/** Format USD with enough decimals for small values (e.g. 0.001234 → "$0.001234") */
function fmtUsd(v: string | number): string {
  const n = typeof v === 'string' ? parseFloat(v) : v;
  if (isNaN(n) || n === 0) return '$0';
  const abs = Math.abs(n);
  // >= $1 → 2 decimals; >= $0.01 → 4; otherwise 6
  const digits = abs >= 1 ? 2 : abs >= 0.01 ? 4 : 6;
  return '$' + n.toFixed(digits);
}

interface Props {
  events: MonitorEvent[];
  chain: string;
}

const eventColors: Record<string, string> = {
  opp_found: '#00D4FF',
  sim_pass: '#00FFA3',
  sim_fail: '#FFB800',
  exec_revert: '#FF3B5C',
  blacklisted: '#FF006E',
  tx_sent: '#7B61FF',
};

function formatTime(iso: string): string {
  try {
    const d = new Date(iso);
    return d.toLocaleTimeString('en-US', { hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit' });
  } catch {
    return iso.slice(11, 19);
  }
}

export function ExecutionTimeline({ events, chain }: Props) {
  const { t } = useTranslation('monitor');
  const [selectedEvt, setSelectedEvt] = useState<MonitorEvent | null>(null);

  // Show newest first
  const sorted = [...(events || [])].reverse();

  return (
    <div className="bg-bg-secondary/50 border border-border rounded-xl p-4">
      <div className="flex items-center justify-between mb-3">
        <h3 className="text-sm font-medium text-white">{t('timeline.title')}</h3>
        <span className="text-[10px] text-gray-500">{t('timeline.events', { count: sorted.length })}</span>
      </div>

      <div className="overflow-y-auto max-h-[400px] space-y-1 scrollbar-thin">
        {sorted.length === 0 && (
          <div className="text-center py-6 text-gray-500 text-sm">{t('timeline.noEvents')}</div>
        )}
        {sorted.map((evt, i) => {
          const color = eventColors[evt.type] || '#6B7280';
          const label = t(`timeline.labels.${evt.type}`, { defaultValue: evt.type });
          return (
            <div
              key={`${evt.time}-${i}`}
              onClick={() => setSelectedEvt(evt)}
              className="flex items-start gap-3 py-1.5 px-2 rounded-lg hover:bg-white/5 transition-colors cursor-pointer"
            >
              {/* Type badge */}
              <span
                className="text-[9px] sm:text-[10px] font-bold px-1.5 sm:px-2 py-0.5 rounded-md shrink-0 mt-0.5"
                style={{ backgroundColor: color + '20', color }}
              >
                {label}
              </span>

              {/* Content */}
              <div className="flex-1 min-w-0">
                {evt.route && (
                  <div className="text-[11px] sm:text-xs text-white truncate">{evt.route}</div>
                )}
                <div className="flex items-center gap-1.5 sm:gap-2 text-[9px] sm:text-[10px] text-gray-500 flex-wrap">
                  <span>{formatTime(evt.time)}</span>
                  {evt.block_num ? <span>#{evt.block_num.toLocaleString()}</span> : null}
                  {evt.profit_usd && (
                    <span className="text-emerald-400">{fmtUsd(evt.profit_usd)}</span>
                  )}
                  {evt.pipeline && (
                    <span className="text-gray-600 hidden sm:inline">{pipelineLabels[evt.pipeline] ?? evt.pipeline}</span>
                  )}
                  {evt.reason && (
                    <span className="text-yellow-400 truncate max-w-[120px] sm:max-w-[200px]">{evt.reason}</span>
                  )}
                </div>
              </div>
            </div>
          );
        })}
      </div>

      {/* Detail Modal */}
      <EventDetailModal
        event={selectedEvt}
        chain={chain}
        onClose={() => setSelectedEvt(null)}
      />
    </div>
  );
}

// Event Detail Modal

const evalStatusConfig: Record<string, { color: string; label: string; bg: string }> = {
  sim_pass:    { color: '#00FFA3', label: 'SIM OK',       bg: 'rgba(0,255,163,0.10)' },
  sim_fail:    { color: '#FF9500', label: 'SIM FAILED',   bg: 'rgba(255,149,0,0.10)' },
  exec_revert: { color: '#FF3B5C', label: 'REVERT',       bg: 'rgba(255,59,92,0.10)' },
  tx_sent:     { color: '#00D4FF', label: 'TX SENT', bg: 'rgba(0,212,255,0.10)' },
  phantom:     { color: '#7B61FF', label: 'PHANTOM',       bg: 'rgba(123,97,255,0.10)' },
  cooldown:    { color: '#666',    label: 'COOLDOWN',      bg: 'rgba(102,102,102,0.10)' },
};

const eventTypeLabels: Record<string, { label: string; color: string }> = {
  opp_found:    { label: 'Opportunity found', color: '#00D4FF' },
  sim_pass:     { label: 'Simulation passed', color: '#00FFA3' },
  sim_fail:     { label: 'Simulation failed', color: '#FFB800' },
  exec_revert:  { label: 'Execution reverted', color: '#FF3B5C' },
  blacklisted:  { label: 'Blacklist', color: '#FF006E' },
  tx_sent:      { label: 'TX sent', color: '#7B61FF' },
};

const pipelineLabels: Record<string, string> = {
  block_scan: 'Block scan',
  event_scan: 'Event scan',
  detector: 'Detector',
  mempool: 'Mempool',
};

function getExplorerUrl(chain: string, txHash: string): string {
  switch (chain) {
    case 'bsc': return `https://bscscan.com/tx/${txHash}`;
    case 'avalanche': return `https://snowtrace.io/tx/${txHash}`;
    case 'sonic': return `https://sonicscan.org/tx/${txHash}`;
    default: return `https://bscscan.com/tx/${txHash}`;
  }
}

function EventDetailModal({ event, chain, onClose }: {
  event: MonitorEvent | null;
  chain: string;
  onClose: () => void;
}) {
  // Try to find matching OnchainEvalEvent by route
  const routeTokens = event?.route?.split('->').map((s) => s.trim()) ?? [];
  const evalEvent = useOnchainEvalStore((s) =>
    routeTokens.length > 0 ? s.getLatest(chain, routeTokens) : undefined
  );
  const evalHistory = useOnchainEvalStore((s) =>
    routeTokens.length > 0 ? s.getHistory(chain, routeTokens) : []
  );

  if (!event) return null;

  const typeInfo = eventTypeLabels[event.type] ?? { label: event.type, color: '#6B7280' };

  return (
    <Modal isOpen={!!event} onClose={onClose} size="lg">
      <div className="space-y-4">
        {/* Header */}
        <div className="flex items-center gap-3">
          <EventIcon type={event.type} />
          <h3 className="text-lg font-bold text-white">{typeInfo.label}</h3>
          <span className="text-xs px-2 py-0.5 rounded bg-white/10 text-gray-300 uppercase">{chain}</span>
          {event.pipeline && (
            <span className="text-[10px] px-2 py-0.5 rounded bg-accent-primary/10 text-accent-primary">
              {pipelineLabels[event.pipeline] ?? event.pipeline}
            </span>
          )}
        </div>

        {/* Event basic info */}
        <div className="bg-bg-tertiary rounded-xl p-3 space-y-0">
          {event.route && (
            <DetailRow label="Route" value={event.route} mono />
          )}
          <DetailRow label="Event type" value={typeInfo.label} color={typeInfo.color} />
          <DetailRow label="Time" value={formatTime(event.time)} />
          {event.block_num ? <DetailRow label="Block" value={`#${event.block_num.toLocaleString()}`} mono /> : null}
          {event.hops ? <DetailRow label="Hops" value={`${event.hops}`} /> : null}
          {event.opp_count ? <DetailRow label="Total opportunities" value={`${event.opp_count}`} /> : null}
          {event.profit_usd && <DetailRow label="Profit (Go estimate)" value={fmtUsd(event.profit_usd)} color="#00FFA3" mono />}
        </div>

        {/* Profit comparison grid from MonitorEvent (sim data) */}
        {(event.sim_profit_usd || event.gas_cost_usd || event.net_profit_usd) && (
          <div className="bg-bg-tertiary rounded-xl p-3">
            <p className="text-xs text-gray-500 mb-2 font-semibold">On-chain simulation (eth_call)</p>
            <div className="grid grid-cols-2 sm:grid-cols-4 gap-2">
              {event.profit_usd && (
                <ProfitCell label="Go estimate" value={fmtUsd(event.profit_usd)} />
              )}
              {event.sim_profit_usd && (
                <ProfitCell label="eth_call sim" value={fmtUsd(event.sim_profit_usd!)} />
              )}
              {event.gas_cost_usd && (
                <ProfitCell label="Gas" value={fmtUsd(event.gas_cost_usd!)} color="text-gray-400" />
              )}
              {event.net_profit_usd && (
                <ProfitCell
                  label="Net"
                  value={fmtUsd(event.net_profit_usd!)}
                  color={parseFloat(event.net_profit_usd) > 0 ? 'text-emerald-400' : 'text-red-400'}
                  bold
                />
              )}
            </div>
          </div>
        )}

        {/* Flash / DEX info */}
        {(event.flash_source || event.flash_token || event.dex_list) && (
          <div className="flex flex-wrap gap-x-4 gap-y-1 text-[10px] text-gray-500 px-1">
            {event.flash_source && (
              <span>Flash: <span className="text-gray-400">{event.flash_source}</span></span>
            )}
            {event.flash_token && (
              <span>Token: <span className="text-gray-400">{event.flash_token}</span></span>
            )}
            {event.flash_amount_ui && (
              <span>Amount: <span className="text-gray-400 font-mono">{event.flash_amount_ui}</span></span>
            )}
            {event.dex_list && (
              <span>DEX: <span className="text-gray-400">{event.dex_list}</span></span>
            )}
          </div>
        )}

        {/* Reason if present (MonitorEvent.reason) */}
        {event.reason && (
          <div className={cn(
            'rounded-lg px-3 py-2',
            event.type === 'exec_revert' ? 'bg-[#FF3B5C10] border border-[#FF3B5C30]' :
            event.type === 'blacklisted' ? 'bg-[#FF006E10] border border-[#FF006E30]' :
            'bg-[#FFB80010] border border-[#FFB80030]'
          )}>
            <p className={cn(
              'text-xs font-bold mb-0.5',
              event.type === 'exec_revert' ? 'text-[#FF3B5C]' :
              event.type === 'blacklisted' ? 'text-[#FF006E]' :
              'text-[#FFB800]'
            )}>
              {event.type === 'exec_revert' ? 'Revert reason:' :
               event.type === 'blacklisted' ? 'Block reason:' :
               event.type === 'sim_fail' ? 'Simulation failure reason:' :
               'Reason:'}
            </p>
            <p className={cn(
              'text-xs font-mono break-all',
              event.type === 'exec_revert' ? 'text-[#FF3B5C]' :
              event.type === 'blacklisted' ? 'text-[#FF006E]' :
              'text-[#FFB800]'
            )}>
              {event.reason}
            </p>
          </div>
        )}

        {/* TX Hash link */}
        {event.tx_hash && (
          <div className="flex items-center gap-2 px-1">
            <span className="text-xs text-gray-500">TX:</span>
            <span className="text-xs text-accent-primary font-mono truncate">{event.tx_hash}</span>
            <button
              onClick={() => navigator.clipboard.writeText(event.tx_hash!)}
              className="text-gray-500 hover:text-white transition-colors"
            >
              <Copy className="h-3.5 w-3.5" />
            </button>
            <a
              href={getExplorerUrl(chain, event.tx_hash)}
              target="_blank"
              rel="noopener noreferrer"
              className="text-gray-500 hover:text-white transition-colors"
            >
              <ExternalLink className="h-3.5 w-3.5" />
            </a>
          </div>
        )}

        {/* On-Chain Evaluation Details (from OnchainEvalEvent store) */}
        {evalEvent ? (
          <OnchainEvalSection eval={evalEvent} history={evalHistory} />
        ) : (
          <div className="bg-bg-tertiary rounded-xl p-4">
            <div className="flex items-center gap-2 mb-2">
              <Zap className="h-4 w-4 text-gray-500" />
              <span className="text-sm font-semibold text-white">On-Chain estimate (from store)</span>
            </div>
            <p className="text-xs text-gray-500">
              No on-chain evaluation for this route yet. It appears once the on-chain executor processes the route.
            </p>
          </div>
        )}
      </div>
    </Modal>
  );
}

function OnchainEvalSection({ eval: evt, history }: { eval: OnchainEvalEvent; history: OnchainEvalEvent[] }) {
  const info = evalStatusConfig[evt.status] ?? { color: '#444', label: evt.status, bg: 'rgba(68,68,68,0.10)' };

  return (
    <div className="bg-bg-tertiary rounded-xl p-4 space-y-3">
      <div className="flex items-center gap-2">
        <Zap className="h-4 w-4 text-accent-primary" />
        <span className="text-sm font-semibold text-white">On-Chain estimate (from store)</span>
      </div>

      {/* Status badge row */}
      <div className="flex items-center gap-3 flex-wrap">
        <span
          className="text-xs font-bold px-2.5 py-1 rounded-lg"
          style={{ backgroundColor: info.bg, color: info.color }}
        >
          {info.label}
        </span>
        <span className="text-[10px] text-gray-500">Block #{evt.blockNum}</span>
        <span className="text-[10px] text-gray-500">{pipelineLabels[evt.pipeline] ?? evt.pipeline}</span>
        {evt.simDurationMs ? (
          <span className="text-[10px] text-gray-500">{evt.simDurationMs}ms</span>
        ) : null}
      </div>

      {/* Failure reason */}
      {evt.reason && (evt.status === 'sim_fail' || evt.status === 'exec_revert' || evt.status === 'phantom') && (
        <div className="bg-[#FF3B5C10] border border-[#FF3B5C30] rounded-lg px-3 py-2">
          <p className="text-xs text-[#FF3B5C] font-bold mb-0.5">On-chain failure reason:</p>
          <p className="text-xs text-[#FF3B5C] font-mono break-all">{evt.reason}</p>
        </div>
      )}

      {/* Profit comparison grid */}
      <div className="grid grid-cols-2 sm:grid-cols-4 gap-2">
        {evt.graphProfitUsd && (
          <ProfitCell label="Go estimate" value={fmtUsd(evt.graphProfitUsd!)} />
        )}
        {evt.simProfitUsd && (
          <ProfitCell label="eth_call sim" value={fmtUsd(evt.simProfitUsd!)} />
        )}
        {evt.gasCostUsd && (
          <ProfitCell label="Gas" value={fmtUsd(evt.gasCostUsd!)} color="text-gray-400" />
        )}
        {evt.netProfitUsd && (
          <ProfitCell
            label="Net"
            value={fmtUsd(evt.netProfitUsd!)}
            color={parseFloat(evt.netProfitUsd) > 0 ? 'text-emerald-400' : 'text-red-400'}
            bold
          />
        )}
      </div>

      {/* Min profit + flash loan info */}
      <div className="flex flex-wrap gap-x-4 gap-y-1 text-[10px] text-gray-500">
        {evt.minProfitUsd && (
          <span>Min. profit: <span className="text-gray-400 font-mono">{fmtUsd(evt.minProfitUsd!)}</span></span>
        )}
        {evt.flashSource && (
          <span>Flash: <span className="text-gray-400">{evt.flashSource}</span></span>
        )}
        {evt.flashToken && (
          <span>Token: <span className="text-gray-400">{evt.flashToken}</span></span>
        )}
        {evt.flashAmountUsd && (
          <span>Flash amount: <span className="text-gray-400 font-mono">{fmtUsd(evt.flashAmountUsd!)}</span></span>
        )}
      </div>

      {/* Timeline dots (last 10 evaluations) */}
      {history.length > 1 && (
        <div className="flex items-center gap-1 pt-1">
          <span className="text-[10px] text-gray-600 mr-1">History ({history.length}):</span>
          {history.map((h, i) => {
            const dotInfo = evalStatusConfig[h.status] ?? { color: '#444', label: h.status, bg: '' };
            return (
              <span
                key={i}
                className="w-2.5 h-2.5 rounded-full"
                style={{ backgroundColor: dotInfo.color }}
                title={`${dotInfo.label} — block #${h.blockNum}${h.reason ? ': ' + h.reason : ''}`}
              />
            );
          })}
        </div>
      )}
    </div>
  );
}

// Tiny helpers

function DetailRow({ label, value, color, mono }: { label: string; value: string; color?: string; mono?: boolean }) {
  return (
    <div className="flex items-center justify-between py-1.5 border-b border-border/30 last:border-0">
      <span className="text-xs text-gray-500">{label}</span>
      <span className={cn('text-xs font-medium', color ?? 'text-white', mono && 'font-mono')}>{value}</span>
    </div>
  );
}

function ProfitCell({ label, value, color, bold }: { label: string; value: string; color?: string; bold?: boolean }) {
  return (
    <div className="bg-white/[0.03] rounded-lg px-2.5 py-2">
      <p className="text-[10px] text-gray-500 mb-0.5">{label}</p>
      <p className={cn('font-mono text-xs', color ?? 'text-white', bold && 'font-bold')}>{value}</p>
    </div>
  );
}

function EventIcon({ type }: { type: string }) {
  switch (type) {
    case 'sim_pass': return <CheckCircle className="h-5 w-5 text-green-400" />;
    case 'sim_fail': return <AlertTriangle className="h-5 w-5 text-yellow-400" />;
    case 'exec_revert': return <XCircle className="h-5 w-5 text-red-400" />;
    case 'tx_sent': return <Zap className="h-5 w-5 text-purple-400" />;
    case 'blacklisted': return <XCircle className="h-5 w-5 text-pink-400" />;
    default: return <Activity className="h-5 w-5 text-accent-primary" />;
  }
}
