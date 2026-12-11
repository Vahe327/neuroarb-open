import { useTranslation } from 'react-i18next';
import { Sparkles } from 'lucide-react';
import { cn } from '@/lib/utils/cn';
import { useSonicStore } from '@/store/sonicStore';
import type { SonicOpportunity } from '@/store/sonicStore';
import Decimal from 'decimal.js';

const statusConfig: Record<string, { color: string; bg: string; glow?: string }> = {
  found: { color: 'text-blue-400', bg: 'bg-blue-400/10', glow: 'shadow-[0_0_6px_rgba(59,130,246,0.3)]' },
  simulated: { color: 'text-purple-400', bg: 'bg-purple-400/10', glow: 'shadow-[0_0_6px_rgba(168,85,247,0.3)]' },
  executed: { color: 'text-emerald-400', bg: 'bg-emerald-400/10', glow: 'shadow-[0_0_6px_rgba(52,211,153,0.3)]' },
  rejected: { color: 'text-gray-400', bg: 'bg-gray-400/10' },
  reverted: { color: 'text-red-400', bg: 'bg-red-400/10' },
};

function timeAgo(ts: number): string {
  const diff = (Date.now() - ts) / 1000;
  if (diff < 5) return 'now';
  if (diff < 60) return `${Math.floor(diff)}s`;
  if (diff < 3600) return `${Math.floor(diff / 60)}m`;
  return `${Math.floor(diff / 3600)}h`;
}

export function SonicOpportunitiesTable() {
  const { t } = useTranslation('sonic');
  const opportunities = useSonicStore((s) => s.opportunities);

  return (
    <div className={cn(
      'relative rounded-2xl p-4 sm:p-5',
      'bg-gradient-to-br from-white/[0.03] to-white/[0.01]',
      'border border-white/[0.06] backdrop-blur-xl',
      'overflow-hidden'
    )}>
      <div className="absolute top-0 left-0 w-full h-[1px] bg-gradient-to-r from-transparent via-purple-500/30 to-transparent" />

      <div className="flex items-center gap-2 mb-4">
        <Sparkles className="h-4 w-4 text-purple-400" />
        <h3 className="text-sm font-semibold text-white/80">{t('opportunities.title')}</h3>
        <span className="text-xs text-gray-600 font-mono ml-auto">{opportunities.length}</span>
      </div>

      {opportunities.length === 0 ? (
        <div className="flex flex-col items-center justify-center py-12 text-gray-600">
          <Sparkles className="h-8 w-8 mb-3 opacity-30" />
          <p className="text-sm">{t('opportunities.noOpportunities')}</p>
        </div>
      ) : (
        <div className="space-y-1.5 max-h-[500px] overflow-y-auto scrollbar-thin">
          {opportunities.slice(0, 50).map((opp: SonicOpportunity, idx: number) => {
            const cfg = statusConfig[opp.status] || statusConfig.rejected;
            return (
              <div
                key={opp.id || `${opp.route}-${idx}`}
                className={cn(
                  'flex items-center gap-3 px-3 py-2.5 rounded-xl',
                  'bg-white/[0.015] hover:bg-white/[0.04] border border-transparent hover:border-white/[0.06]',
                  'transition-all duration-300',
                  idx === 0 && 'animate-slide-in-right'
                )}
              >
                {/* Status dot */}
                <div className={cn('w-2 h-2 rounded-full shrink-0', cfg.color.replace('text-', 'bg-'))} />

                {/* Route */}
                <div className="flex-1 min-w-0">
                  <span className="text-xs text-white font-mono block truncate">{opp.route}</span>
                  {opp.flashSource && (
                    <span className="text-[10px] text-gray-600 block">{opp.flashSource} {opp.pipeline && `· ${opp.pipeline}`}</span>
                  )}
                </div>

                {/* Profit */}
                <div className="text-right shrink-0">
                  <span className="text-xs font-mono text-cyan-400 block">
                    ${new Decimal(opp.profitUsd || '0').toFixed(4)}
                  </span>
                  {opp.simProfitUsd && (
                    <span className={cn(
                      'text-[10px] font-mono block',
                      new Decimal(opp.simProfitUsd).gt(0) ? 'text-emerald-400' : 'text-red-400'
                    )}>
                      sim: ${new Decimal(opp.simProfitUsd).toFixed(4)}
                    </span>
                  )}
                </div>

                {/* Status badge */}
                <span className={cn(
                  'inline-flex items-center px-2 py-0.5 rounded-full text-[10px] font-medium shrink-0',
                  cfg.color, cfg.bg, cfg.glow
                )}>
                  {opp.status}
                </span>

                {/* Time */}
                <span className="text-[10px] text-gray-600 shrink-0 w-8 text-right">
                  {timeAgo(opp.timestamp)}
                </span>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
