import { useTranslation } from 'react-i18next';
import { Radio } from 'lucide-react';
import { cn } from '@/lib/utils/cn';
import { useSonicStore } from '@/store/sonicStore';

function shortenHash(hash: string): string {
  if (!hash || hash.length < 12) return hash || '';
  return `${hash.slice(0, 8)}...${hash.slice(-6)}`;
}

const kindColors: Record<string, string> = {
  opp_found: 'text-blue-400',
  sim_pass: 'text-emerald-400',
  sim_fail: 'text-orange-400',
  executed: 'text-cyan-400',
  reverted: 'text-red-400',
  tx_sent: 'text-yellow-400',
  phantom: 'text-gray-400',
  blacklisted: 'text-red-400',
  mempool_trigger: 'text-purple-400',
};

export function SonicMempoolFeed() {
  const { t } = useTranslation('sonic');
  const events = useSonicStore((s) => s.recentEvents);
  const pipelineStats = useSonicStore((s) => s.pipelineStats);

  return (
    <div className={cn(
      'relative rounded-2xl p-4 sm:p-5',
      'bg-gradient-to-br from-white/[0.03] to-white/[0.01]',
      'border border-white/[0.06] backdrop-blur-xl',
      'overflow-hidden'
    )}>
      <div className="absolute top-0 left-0 w-full h-[1px] bg-gradient-to-r from-transparent via-emerald-500/30 to-transparent" />

      <div className="flex items-center gap-2 mb-4">
        <Radio className="h-4 w-4 text-emerald-400" />
        <h3 className="text-sm font-semibold text-white/80">{t('mempool.title')}</h3>
        {pipelineStats && (
          <div className="flex items-center gap-3 ml-auto text-[10px] text-gray-500 font-mono">
            <span>pending: {pipelineStats.mempoolPending.toLocaleString()}</span>
            <span>matched: {pipelineStats.mempoolMatched.toLocaleString()}</span>
            <span>scanned: {pipelineStats.mempoolScanned.toLocaleString()}</span>
          </div>
        )}
      </div>

      {events.length === 0 ? (
        <div className="flex flex-col items-center justify-center py-12 text-gray-600">
          <Radio className="h-8 w-8 mb-3 opacity-30" />
          <p className="text-sm">{t('mempool.noEvents')}</p>
        </div>
      ) : (
        <div className="space-y-1 max-h-[600px] overflow-y-auto scrollbar-thin">
          {events.map((ev, i) => {
            const color = kindColors[ev.kind] || 'text-gray-400';
            return (
              <div
                key={`${ev.time}-${i}`}
                className={cn(
                  'flex items-center gap-3 px-3 py-2.5 rounded-xl',
                  'bg-white/[0.015] hover:bg-white/[0.04]',
                  'border border-transparent hover:border-white/[0.06]',
                  'transition-all duration-300',
                  i === 0 && 'animate-slide-in-right'
                )}
              >
                <div className="relative shrink-0">
                  <div className={cn('w-2 h-2 rounded-full', color.replace('text-', 'bg-'))} />
                  {i === 0 && (
                    <div className={cn('absolute -inset-1 rounded-full animate-ping', color.replace('text-', 'bg-'), 'opacity-30')} />
                  )}
                </div>

                <div className="flex-1 min-w-0">
                  <div className="flex items-center gap-2">
                    <span className={cn('text-xs font-semibold', color)}>{ev.kind}</span>
                    {ev.route && (
                      <span className="text-xs text-white/60 font-mono truncate">{ev.route}</span>
                    )}
                  </div>
                  <div className="flex items-center gap-2 text-[10px] text-gray-600 mt-0.5">
                    {ev.profit_usd && <span className="text-emerald-400/70">${ev.profit_usd}</span>}
                    {ev.reason && <span className="truncate">{ev.reason}</span>}
                    {ev.tx_hash && (
                      <a
                        href={`https://sonicscan.org/tx/${ev.tx_hash}`}
                        target="_blank"
                        rel="noopener noreferrer"
                        className="text-cyan-400/50 hover:text-cyan-400 font-mono"
                      >
                        {shortenHash(ev.tx_hash)}
                      </a>
                    )}
                    {ev.block && <span className="font-mono">#{ev.block.toLocaleString()}</span>}
                  </div>
                </div>

                <span className="text-[10px] text-gray-600 shrink-0">
                  {ev.time ? new Date(ev.time).toLocaleTimeString() : ''}
                </span>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
