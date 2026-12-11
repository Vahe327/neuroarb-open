import { useState } from 'react';
import { Activity } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { useMonitorStore } from '@/store/monitorStore';
import { ChainMonitorView } from './components/ChainMonitorView';

type TabMode = 'all' | 'bsc' | 'avalanche' | 'sonic';

export function MonitorPage() {
  const { t } = useTranslation('monitor');
  const [tab, setTab] = useState<TabMode>('all');
  const data = useMonitorStore((s) => s.data);
  const lastUpdate = useMonitorStore((s) => s.lastUpdate);

  const chains = data?.chains || {};
  const hasBsc = !!chains.bsc;
  const hasAvalanche = !!chains.avalanche;
  const hasSonic = !!chains.sonic;
  const isStale = Date.now() - lastUpdate > 10000;

  const tabLabels: Record<TabMode, string> = {
    all: t('tabs.all'),
    bsc: t('tabs.bsc'),
    avalanche: t('tabs.avalanche'),
    sonic: t('tabs.sonic'),
  };

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-col sm:flex-row items-start sm:items-center justify-between gap-3">
        <div className="flex items-center gap-3">
          <div className="w-9 h-9 sm:w-10 sm:h-10 rounded-xl bg-gradient-to-br from-cyan-500 to-purple-600 flex items-center justify-center shrink-0">
            <Activity className="h-4 w-4 sm:h-5 sm:w-5 text-white" />
          </div>
          <div>
            <h1 className="text-lg sm:text-2xl font-bold text-white">{t('title')}</h1>
            <p className="text-xs sm:text-sm text-gray-400">{t('subtitle')}</p>
          </div>
        </div>
        <div className="flex items-center gap-2">
          <div className={cn(
            'w-2.5 h-2.5 rounded-full',
            isStale ? 'bg-red-500' : 'bg-emerald-500',
            !isStale && 'animate-pulse'
          )} />
          <span className="text-xs text-gray-400">
            {lastUpdate ? t('ago', { seconds: ((Date.now() - lastUpdate) / 1000).toFixed(0) }) : t('noData')}
          </span>
        </div>
      </div>

      {/* Tabs */}
      <div className="flex gap-1 bg-bg-secondary/50 rounded-xl p-1 overflow-x-auto">
        {(['all', 'bsc', 'avalanche', 'sonic'] as TabMode[]).map((mode) => (
          <button
            key={mode}
            onClick={() => setTab(mode)}
            className={cn(
              'px-3 sm:px-4 py-2 rounded-lg text-xs sm:text-sm font-medium transition-all whitespace-nowrap',
              tab === mode
                ? 'bg-accent-primary/20 text-accent-primary'
                : 'text-gray-400 hover:text-white hover:bg-white/5'
            )}
          >
            {tabLabels[mode]}
          </button>
        ))}
      </div>

      {/* Content */}
      {!data && (
        <div className="text-center py-20 text-gray-500">
          <Activity className="h-12 w-12 mx-auto mb-4 opacity-30" />
          <p>{t('waiting')}</p>
          <p className="text-xs mt-2">{t('waitingSub')}</p>
        </div>
      )}

      {data && (
        <div className={cn(
          'grid gap-6',
          tab === 'all' ? 'grid-cols-1 xl:grid-cols-2' : 'grid-cols-1'
        )}>
          {(tab === 'all' || tab === 'bsc') && hasBsc && (
            <ChainMonitorView chain="bsc" stats={chains.bsc} />
          )}
          {(tab === 'all' || tab === 'avalanche') && hasAvalanche && (
            <ChainMonitorView chain="avalanche" stats={chains.avalanche} />
          )}
          {(tab === 'all' || tab === 'sonic') && hasSonic && (
            <ChainMonitorView chain="sonic" stats={chains.sonic} />
          )}
          {tab === 'bsc' && !hasBsc && (
            <div className="text-center py-10 text-gray-500">{t('chainInactive.bsc')}</div>
          )}
          {tab === 'avalanche' && !hasAvalanche && (
            <div className="text-center py-10 text-gray-500">{t('chainInactive.avalanche')}</div>
          )}
          {tab === 'sonic' && !hasSonic && (
            <div className="text-center py-10 text-gray-500">{t('chainInactive.sonic')}</div>
          )}
        </div>
      )}
    </div>
  );
}
