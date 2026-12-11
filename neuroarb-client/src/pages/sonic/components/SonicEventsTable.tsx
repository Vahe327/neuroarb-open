import { useState, useRef, useEffect, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import { Activity, Pause, Play, Trash2 } from 'lucide-react';
import { cn } from '@/lib/utils/cn';
import { useSonicStore } from '@/store/sonicStore';

function shortenAddress(addr: string): string {
  if (!addr || addr.length < 12) return addr || '';
  return `${addr.slice(0, 8)}...${addr.slice(-6)}`;
}

/** Format raw wei-like numbers to human-readable values.
 *  Reserves (uint112) are in wei (18 decimals typically).
 *  V3 Liquidity (uint128) is a unitless value — just format with K/M/B. */
function formatBigNumber(value: string, isWei = false): string {
  if (!value) return '';
  const num = Number(value);
  if (isNaN(num)) return value;
  // Convert from wei (18 decimals) to human-readable
  const display = isWei ? num / 1e18 : num;
  if (display >= 1_000_000_000) return `${(display / 1_000_000_000).toFixed(2)}B`;
  if (display >= 1_000_000) return `${(display / 1_000_000).toFixed(2)}M`;
  if (display >= 1_000) return `${(display / 1_000).toFixed(2)}K`;
  if (display >= 1) return display.toFixed(2);
  if (display >= 0.0001) return display.toFixed(6);
  if (display >= 0.0000001) return display.toFixed(10);
  return display.toExponential(2);
}


const eventBadgeColors: Record<string, { bg: string; text: string; dot: string }> = {
  Sync: { bg: 'bg-blue-500/15', text: 'text-blue-400', dot: 'bg-blue-400' },
  V3Swap: { bg: 'bg-purple-500/15', text: 'text-purple-400', dot: 'bg-purple-400' },
  Mint: { bg: 'bg-emerald-500/15', text: 'text-emerald-400', dot: 'bg-emerald-400' },
  Burn: { bg: 'bg-red-500/15', text: 'text-red-400', dot: 'bg-red-400' },
  wS_Deposit: { bg: 'bg-orange-500/15', text: 'text-orange-400', dot: 'bg-orange-400' },
  wS_Withdrawal: { bg: 'bg-yellow-500/15', text: 'text-yellow-400', dot: 'bg-yellow-400' },
};

const eventTranslationKeys: Record<string, string> = {
  Sync: 'events.sync',
  V3Swap: 'events.v3swap',
  Mint: 'events.mint',
  Burn: 'events.burn',
  wS_Deposit: 'events.deposit',
  wS_Withdrawal: 'events.withdrawal',
};

export function SonicEventsTable() {
  const { t } = useTranslation('sonic');
  const chainEvents = useSonicStore((s) => s.chainEvents);
  const eventsPerSec = useSonicStore((s) => s.chainEventsPerSec);
  const clearChainEvents = useSonicStore((s) => s.clearChainEvents);
  const [paused, setPaused] = useState(false);
  const scrollRef = useRef<HTMLDivElement>(null);
  const pausedEventsRef = useRef(chainEvents);

  // When not paused, always show latest events
  // When paused, freeze the display
  useEffect(() => {
    if (!paused) {
      pausedEventsRef.current = chainEvents;
    }
  }, [chainEvents, paused]);

  const displayEvents = paused ? pausedEventsRef.current : chainEvents;

  // Auto-scroll to top when new events arrive (newest first)
  useEffect(() => {
    if (!paused && scrollRef.current) {
      scrollRef.current.scrollTop = 0;
    }
  }, [chainEvents, paused]);

  // Event type breakdown
  const breakdown = useMemo(() => {
    const counts: Record<string, number> = {};
    for (const ev of chainEvents) {
      counts[ev.event] = (counts[ev.event] || 0) + 1;
    }
    return counts;
  }, [chainEvents]);

  return (
    <div className={cn(
      'relative rounded-2xl p-4 sm:p-5',
      'bg-gradient-to-br from-white/[0.03] to-white/[0.01]',
      'border border-white/[0.06] backdrop-blur-xl',
      'overflow-hidden'
    )}>
      <div className="absolute top-0 left-0 w-full h-[1px] bg-gradient-to-r from-transparent via-blue-500/30 to-transparent" />

      {/* Header */}
      <div className="flex items-center gap-2 mb-4">
        <Activity className="h-4 w-4 text-blue-400" />
        <div>
          <h3 className="text-sm font-semibold text-white/80">{t('events.title')}</h3>
          <p className="text-[10px] text-gray-500">{t('events.subtitle')}</p>
        </div>
        <div className="flex items-center gap-3 ml-auto">
          <div className="flex items-center gap-3 text-[10px] text-gray-500 font-mono">
            <span>{t('events.total')}: {chainEvents.length.toLocaleString()}</span>
            <span>{t('events.rate')}: {eventsPerSec}</span>
          </div>
          <button
            onClick={() => setPaused(!paused)}
            className={cn(
              'flex items-center gap-1.5 px-2.5 py-1 rounded-lg text-[10px] font-medium transition-all duration-300',
              'border backdrop-blur-md',
              paused
                ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-400'
                : 'border-yellow-500/30 bg-yellow-500/10 text-yellow-400'
            )}
          >
            {paused ? <Play className="h-3 w-3" /> : <Pause className="h-3 w-3" />}
            {paused ? t('events.resume') : t('events.pause')}
          </button>
          <button
            onClick={clearChainEvents}
            className={cn(
              'flex items-center gap-1.5 px-2.5 py-1 rounded-lg text-[10px] font-medium transition-all duration-300',
              'border border-red-500/20 bg-red-500/10 text-red-400 hover:bg-red-500/20'
            )}
          >
            <Trash2 className="h-3 w-3" />
          </button>
        </div>
      </div>

      {/* Event type breakdown badges */}
      {Object.keys(breakdown).length > 0 && (
        <div className="flex flex-wrap gap-2 mb-4">
          {Object.entries(breakdown).map(([eventType, count]) => {
            const colors = eventBadgeColors[eventType] || eventBadgeColors.Sync;
            const translationKey = eventTranslationKeys[eventType];
            return (
              <div
                key={eventType}
                className={cn(
                  'flex items-center gap-1.5 px-2.5 py-1 rounded-lg',
                  colors.bg, 'border border-white/[0.06]'
                )}
              >
                <div className={cn('w-1.5 h-1.5 rounded-full', colors.dot)} />
                <span className={cn('text-[10px] font-medium', colors.text)}>
                  {translationKey ? t(translationKey) : eventType}
                </span>
                <span className="text-[10px] text-gray-500 font-mono">{count}</span>
              </div>
            );
          })}
        </div>
      )}

      {/* Event feed */}
      {displayEvents.length === 0 ? (
        <div className="flex flex-col items-center justify-center py-12 text-gray-600">
          <Activity className="h-8 w-8 mb-3 opacity-30" />
          <p className="text-sm">{t('events.noEvents')}</p>
        </div>
      ) : (
        <div ref={scrollRef} className="space-y-1 max-h-[600px] overflow-y-auto scrollbar-thin">
          {displayEvents.map((ev, i) => {
            const colors = eventBadgeColors[ev.event] || eventBadgeColors.Sync;
            const translationKey = eventTranslationKeys[ev.event];
            return (
              <div
                key={ev.id}
                className={cn(
                  'flex items-center gap-3 px-3 py-2.5 rounded-xl',
                  'bg-white/[0.015] hover:bg-white/[0.04]',
                  'border border-transparent hover:border-white/[0.06]',
                  'transition-all duration-300',
                  i === 0 && !paused && 'animate-slide-in-right'
                )}
              >
                {/* Status dot */}
                <div className="relative shrink-0">
                  <div className={cn('w-2 h-2 rounded-full', colors.dot)} />
                  {i === 0 && !paused && (
                    <div className={cn('absolute -inset-1 rounded-full animate-ping', colors.dot, 'opacity-30')} />
                  )}
                </div>

                {/* Event badge */}
                <div className={cn(
                  'shrink-0 px-2 py-0.5 rounded-md text-[10px] font-semibold',
                  colors.bg, colors.text
                )}>
                  {translationKey ? t(translationKey) : ev.event}
                </div>

                {/* Pool + details */}
                <div className="flex-1 min-w-0">
                  <div className="flex items-center gap-2">
                    <span className="text-xs text-white/60 font-mono">
                      {shortenAddress(ev.pool)}
                    </span>
                    {ev.poolIndex != null && (
                      <span className="text-[10px] text-gray-600 font-mono">#{ev.poolIndex}</span>
                    )}
                  </div>
                  <div className="flex items-center gap-2 text-[10px] text-gray-600 mt-0.5">
                    {/* Sync details */}
                    {ev.event === 'Sync' && ev.reserve0 && (
                      <span><span className="text-gray-500">TVL:</span> <span className="text-blue-400/70">{ev.reserve0}</span></span>
                    )}
                    {/* V3Swap details */}
                    {ev.event === 'V3Swap' && (
                      <>
                        {ev.tick != null && (
                          <span><span className="text-gray-500">{t('events.tick')}:</span> <span className="text-purple-400/70">{ev.tick.toLocaleString()}</span></span>
                        )}
                        {ev.liquidity && (
                          <span><span className="text-gray-500">TVL:</span> <span className="text-purple-400/70">{ev.liquidity}</span></span>
                        )}
                      </>
                    )}
                    {/* wS Deposit/Withdrawal */}
                    {(ev.event === 'wS_Deposit' || ev.event === 'wS_Withdrawal') && (
                      <>
                        {ev.amount && (
                          <span><span className="text-gray-500">{t('events.amount')}:</span> <span className="text-orange-400/70">{formatBigNumber(ev.amount)}</span></span>
                        )}
                        {ev.amountUsd && (
                          <span className="text-emerald-400/70">${formatBigNumber(ev.amountUsd)}</span>
                        )}
                      </>
                    )}
                  </div>
                </div>

                {/* Block number */}
                <span className="text-[10px] text-gray-600 font-mono shrink-0">
                  #{ev.block.toLocaleString()}
                </span>

                {/* Time */}
                <span className="text-[10px] text-gray-600 shrink-0">
                  {new Date(ev.timestamp).toLocaleTimeString()}
                </span>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
