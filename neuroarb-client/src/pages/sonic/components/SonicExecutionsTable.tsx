import { useTranslation } from 'react-i18next';
import { FileCode2, ExternalLink } from 'lucide-react';
import { cn } from '@/lib/utils/cn';
import { useSonicStore } from '@/store/sonicStore';
import Decimal from 'decimal.js';

function formatProfit(val: string): string {
  if (!val || val === '0') return '$0';
  try {
    const d = new Decimal(val);
    if (d.abs().lt('0.0001') && !d.isZero()) return `$${d.toSignificantDigits(2).toString()}`;
    return `$${d.toFixed(4)}`;
  } catch {
    return `$${val}`;
  }
}

function formatTime(ts: number): string {
  if (!ts) return '—';
  const d = new Date(ts);
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  const ss = String(d.getSeconds()).padStart(2, '0');
  const now = new Date();
  const isToday = d.toDateString() === now.toDateString();
  if (isToday) return `${hh}:${mm}:${ss}`;
  const dd = String(d.getDate()).padStart(2, '0');
  const mo = String(d.getMonth() + 1).padStart(2, '0');
  return `${dd}.${mo} ${hh}:${mm}`;
}

export function SonicExecutionsTable() {
  const { t } = useTranslation('sonic');
  const executions = useSonicStore((s) => s.executions);

  return (
    <div className={cn(
      'relative rounded-2xl p-4 sm:p-5',
      'bg-gradient-to-br from-white/[0.03] to-white/[0.01]',
      'border border-white/[0.06] backdrop-blur-xl',
      'overflow-hidden'
    )}>
      <div className="absolute top-0 left-0 w-full h-[1px] bg-gradient-to-r from-transparent via-cyan-500/30 to-transparent" />

      <div className="flex items-center gap-2 mb-4">
        <FileCode2 className="h-4 w-4 text-cyan-400" />
        <h3 className="text-sm font-semibold text-white/80">{t('executions.title')}</h3>
        <span className="text-xs text-gray-600 font-mono ml-auto">{executions.length}</span>
      </div>

      {executions.length === 0 ? (
        <div className="flex flex-col items-center justify-center py-12 text-gray-600">
          <FileCode2 className="h-8 w-8 mb-3 opacity-30" />
          <p className="text-sm">{t('executions.noExecutions')}</p>
        </div>
      ) : (
        <div className="space-y-1.5 max-h-[500px] overflow-y-auto scrollbar-thin">
          {executions.map((exec, idx) => {
            const isSuccess = exec.status === 'confirmed';
            const profit = new Decimal(exec.profitUsd || '0');

            return (
              <div
                key={exec.id || `exec-${idx}`}
                className={cn(
                  'flex items-center gap-3 px-3 py-2.5 rounded-xl',
                  'bg-white/[0.015] hover:bg-white/[0.04] border border-transparent hover:border-white/[0.06]',
                  'transition-all duration-300',
                  idx === 0 && 'animate-slide-in-right'
                )}
              >
                <span className={cn(
                  'text-[10px] font-semibold shrink-0 min-w-[70px]',
                  isSuccess ? 'text-emerald-400' :
                  exec.status === 'pending' ? 'text-yellow-400' :
                  'text-red-400'
                )}>
                  {isSuccess ? 'Successful' : exec.status === 'pending' ? 'Pending' : 'Failed'}
                </span>

                <a
                  href={`https://sonicscan.org/tx/${exec.txHash}`}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="flex items-center gap-1 text-cyan-400 hover:text-cyan-300 font-mono text-[10px] shrink-0 transition-colors"
                  title={exec.txHash}
                >
                  {exec.txHash.slice(0, 10)}...{exec.txHash.slice(-8)}
                  <ExternalLink className="h-3 w-3 opacity-50" />
                </a>

                <span className="text-xs text-white/70 font-mono flex-1 min-w-0 truncate">
                  {exec.route}
                </span>

                <span className={cn(
                  'text-xs font-mono font-bold shrink-0',
                  isSuccess && profit.gt(0)
                    ? 'text-emerald-400'
                    : 'text-red-400'
                )}>
                  {isSuccess ? `+${formatProfit(exec.profitUsd)}` : `-${formatProfit(exec.gasCostUsd)}`}
                </span>

                <span className="text-[10px] text-gray-600 font-mono shrink-0">
                  #{exec.blockNumber?.toLocaleString() ?? '—'}
                </span>

                <span className="text-[10px] text-gray-600 font-mono shrink-0 text-right">
                  {formatTime(exec.timestamp)}
                </span>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
