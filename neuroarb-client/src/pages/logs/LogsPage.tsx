import { useEffect, useRef, useMemo, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { useLogs } from '@/lib/hooks/useLogs';
import { useLogStore } from '@/store/logStore';
import { Card } from '@/components/ui/Card';
import { Badge } from '@/components/ui/Badge';
import {
  Terminal,
  AlertTriangle,
  AlertCircle,
  Info,
  Bug,
  Search,
  Trash2,
  ArrowDownToLine,
  Pause,
  Download,
  BarChart3,
  Zap,
  XCircle,
  TrendingUp,
} from 'lucide-react';
import type { LogEntry } from '@/types';
import type { StatFilterKey } from '@/store/logStore';
import { isOpportunityEntry, isTradeEntry, isFailureEntry } from '@/store/logStore';

// Constants

const LEVEL_PRIORITY: Record<string, number> = {
  debug: 0,
  info: 1,
  warn: 2,
  error: 3,
};

const LEVEL_COLORS: Record<string, string> = {
  debug: 'text-gray-500',
  info: 'text-cyan-400',
  warn: 'text-yellow-400',
  error: 'text-red-400',
};

const LEVEL_BG: Record<string, string> = {
  debug: 'bg-gray-500/10',
  info: 'bg-cyan-400/10',
  warn: 'bg-yellow-400/10',
  error: 'bg-red-400/10',
};

const LEVEL_ICONS: Record<string, typeof Bug> = {
  debug: Bug,
  info: Info,
  warn: AlertTriangle,
  error: AlertCircle,
};

// LogLine

function LogLine({ entry }: { entry: LogEntry }) {
  const Icon = LEVEL_ICONS[entry.level] || Info;
  const colorClass = LEVEL_COLORS[entry.level] || 'text-gray-400';

  const time = entry.timestamp
    ? new Date(entry.timestamp).toLocaleTimeString('en-US', {
        hour12: false,
        hour: '2-digit',
        minute: '2-digit',
        second: '2-digit',
      })
    : '';

  // milliseconds portion
  const ms = entry.timestamp
    ? String(new Date(entry.timestamp).getMilliseconds()).padStart(3, '0')
    : '000';

  const fieldsStr = Object.entries(entry.fields || {})
    .map(([k, v]) => {
      const val = typeof v === 'object' ? JSON.stringify(v) : String(v);
      return `${k}=${val}`;
    })
    .join(' ');

  return (
    <div className="flex items-start gap-2 px-4 py-[3px] hover:bg-white/[0.03] group font-mono text-[11px] leading-[18px] select-text">
      {/* Timestamp */}
      <span className="text-gray-600 shrink-0 select-all tabular-nums">
        {time}.{ms}
      </span>

      {/* Level icon */}
      <Icon className={cn('h-3 w-3 mt-[3px] shrink-0', colorClass)} />

      {/* Level label */}
      <span
        className={cn(
          'font-bold uppercase shrink-0 w-[38px] text-center rounded px-1',
          colorClass,
          LEVEL_BG[entry.level]
        )}
      >
        {entry.level === 'warn' ? 'WARN' : entry.level.toUpperCase()}
      </span>

      {/* Caller */}
      <span className="text-gray-600 shrink-0 truncate max-w-[180px]" title={entry.caller}>
        [{entry.caller}]
      </span>

      {/* Message */}
      <span className="text-gray-200 break-all flex-1">{entry.message}</span>

      {/* Fields */}
      {fieldsStr && (
        <span className="text-gray-600 break-all shrink-0 max-w-[40%] truncate" title={fieldsStr}>
          {fieldsStr}
        </span>
      )}
    </div>
  );
}

// LogsStats

function LogsStats() {
  const { t } = useTranslation('logs');
  const stats = useLogStore((s) => s.stats);
  const activeStatFilter = useLogStore((s) => s.activeStatFilter);
  const setActiveStatFilter = useLogStore((s) => s.setActiveStatFilter);

  const items: { label: string; value: number; icon: typeof BarChart3; color: string; filterKey: StatFilterKey }[] = [
    { label: t('stats.total'), value: stats.total, icon: BarChart3, color: '#00D4FF', filterKey: null },
    { label: t('stats.errors'), value: stats.errors, icon: XCircle, color: '#EF4444', filterKey: 'errors' },
    { label: t('stats.warnings'), value: stats.warnings, icon: AlertTriangle, color: '#F59E0B', filterKey: 'warnings' },
    { label: t('stats.opportunities'), value: stats.opportunitiesDetected, icon: TrendingUp, color: '#34D399', filterKey: 'opportunities' },
    { label: t('stats.trades'), value: stats.tradesExecuted, icon: Zap, color: '#A78BFA', filterKey: 'trades' },
    { label: t('stats.failures'), value: stats.failures, icon: AlertCircle, color: '#F87171', filterKey: 'failures' },
  ];

  return (
    <div className="grid grid-cols-3 lg:grid-cols-6 gap-2">
      {items.map((item) => {
        const isActive = item.filterKey !== null && activeStatFilter === item.filterKey;
        return (
          <button
            key={item.label}
            onClick={() => item.filterKey && setActiveStatFilter(item.filterKey)}
            className={cn(
              'flex items-center gap-2 p-2.5 rounded-xl border bg-bg-card/60 backdrop-blur text-left transition-all duration-200',
              isActive
                ? 'ring-2 ring-offset-1 ring-offset-transparent scale-[1.02]'
                : item.filterKey
                  ? 'border-border hover:border-gray-600 cursor-pointer'
                  : 'border-border cursor-default'
            )}
            style={isActive ? { borderColor: item.color, boxShadow: `0 0 12px ${item.color}30` } : undefined}
          >
            <div
              className="w-8 h-8 rounded-lg flex items-center justify-center shrink-0"
              style={{ backgroundColor: `${item.color}${isActive ? '30' : '15'}`, color: item.color }}
            >
              <item.icon className="h-4 w-4" />
            </div>
            <div className="min-w-0">
              <p className="text-sm font-bold text-white tabular-nums">{item.value.toLocaleString()}</p>
              <p className="text-[10px] text-gray-500 truncate">{item.label}</p>
            </div>
          </button>
        );
      })}
    </div>
  );
}

// LogsToolbar

function LogsToolbar({ onDownload }: { onDownload: () => void }) {
  const { t } = useTranslation('logs');
  const filterLevel = useLogStore((s) => s.filterLevel);
  const setFilterLevel = useLogStore((s) => s.setFilterLevel);
  const searchText = useLogStore((s) => s.searchText);
  const setSearchText = useLogStore((s) => s.setSearchText);
  const autoScroll = useLogStore((s) => s.autoScroll);
  const setAutoScroll = useLogStore((s) => s.setAutoScroll);
  const clearLogs = useLogStore((s) => s.clearLogs);

  const levels = ['debug', 'info', 'warn', 'error'] as const;
  const levelLabels: Record<string, string> = {
    debug: t('levels.debug'),
    info: t('levels.info'),
    warn: t('levels.warn'),
    error: t('levels.error'),
  };

  return (
    <div className="flex flex-col sm:flex-row items-stretch sm:items-center gap-3">
      {/* Level filter buttons */}
      <div className="flex gap-1">
        {levels.map((level) => (
          <button
            key={level}
            onClick={() => setFilterLevel(level)}
            className={cn(
              'px-3 py-1.5 rounded-lg text-xs font-semibold transition-all duration-200 border',
              filterLevel === level
                ? cn(
                    LEVEL_COLORS[level],
                    LEVEL_BG[level],
                    'border-current'
                  )
                : 'border-border text-gray-500 hover:text-gray-300 hover:border-gray-600'
            )}
          >
            {levelLabels[level]}
          </button>
        ))}
      </div>

      {/* Search */}
      <div className="flex-1 relative">
        <Search className="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-gray-600" />
        <input
          type="text"
          value={searchText}
          onChange={(e) => setSearchText(e.target.value)}
          placeholder={t('searchPlaceholder')}
          className="w-full pl-9 pr-3 py-1.5 bg-bg-card border border-border rounded-lg text-sm text-white placeholder-gray-600 focus:outline-none focus:border-accent-primary/50 transition-colors"
        />
      </div>

      {/* Actions */}
      <div className="flex gap-1.5">
        <button
          onClick={() => setAutoScroll(!autoScroll)}
          className={cn(
            'p-2 rounded-lg border transition-all duration-200',
            autoScroll
              ? 'border-accent-primary/50 text-accent-primary bg-accent-primary/10'
              : 'border-border text-gray-500 hover:text-gray-300 hover:border-gray-600'
          )}
          title={autoScroll ? t('autoScrollOn') : t('autoScrollOff')}
        >
          {autoScroll ? (
            <ArrowDownToLine className="h-4 w-4" />
          ) : (
            <Pause className="h-4 w-4" />
          )}
        </button>
        <button
          onClick={onDownload}
          className="p-2 rounded-lg border border-border text-gray-500 hover:text-accent-primary hover:border-accent-primary/50 transition-all duration-200"
          title={t('downloadLogs', 'Download logs')}
        >
          <Download className="h-4 w-4" />
        </button>
        <button
          onClick={clearLogs}
          className="p-2 rounded-lg border border-border text-gray-500 hover:text-red-400 hover:border-red-400/50 transition-all duration-200"
          title={t('clearLogs')}
        >
          <Trash2 className="h-4 w-4" />
        </button>
      </div>
    </div>
  );
}

// LogsPage

export function LogsPage() {
  const { t } = useTranslation('logs');

  // Activate log subscription on mount, deactivate on unmount
  useLogs();

  const entries = useLogStore((s) => s.entries);
  const filterLevel = useLogStore((s) => s.filterLevel);
  const searchText = useLogStore((s) => s.searchText);
  const autoScroll = useLogStore((s) => s.autoScroll);
  const isSubscribed = useLogStore((s) => s.isSubscribed);
  const activeStatFilter = useLogStore((s) => s.activeStatFilter);

  const terminalRef = useRef<HTMLDivElement>(null);
  const setAutoScroll = useLogStore((s) => s.setAutoScroll);
  const frozenRef = useRef<LogEntry[] | null>(null);
  const isUserScrolling = useRef(false);

  // Auto-pause when user scrolls away from top, re-enable when scrolled back
  const handleTerminalScroll = useCallback(() => {
    const el = terminalRef.current;
    if (!el) return;
    if (el.scrollTop <= 5) {
      // User scrolled back to top → unfreeze
      if (!autoScroll) {
        isUserScrolling.current = false;
        frozenRef.current = null;
        setAutoScroll(true);
      }
    } else {
      // User scrolled away → freeze the list
      if (autoScroll) {
        isUserScrolling.current = true;
        setAutoScroll(false);
      }
    }
  }, [autoScroll, setAutoScroll]);

  // Filter entries by level, search text, and active stat filter
  const filteredEntries = useMemo(() => {
    const minPriority = LEVEL_PRIORITY[filterLevel] ?? 0;
    const search = searchText.toLowerCase();
    return entries.filter((e) => {
      if ((LEVEL_PRIORITY[e.level] ?? 0) < minPriority) return false;

      if (activeStatFilter) {
        const msg = e.message.toLowerCase();
        switch (activeStatFilter) {
          case 'errors':
            if (e.level !== 'error') return false;
            break;
          case 'warnings':
            if (e.level !== 'warn') return false;
            break;
          case 'opportunities':
            if (!isOpportunityEntry(msg)) return false;
            break;
          case 'trades':
            if (!isTradeEntry(msg)) return false;
            break;
          case 'failures':
            if (!isFailureEntry(msg, e.level)) return false;
            break;
        }
      }

      if (
        search &&
        !e.message.toLowerCase().includes(search) &&
        !e.caller.toLowerCase().includes(search) &&
        !JSON.stringify(e.fields).toLowerCase().includes(search)
      ) {
        return false;
      }
      return true;
    });
  }, [entries, filterLevel, searchText, activeStatFilter]);

  // Freeze displayed entries when user is scrolling/reading
  // So new incoming logs don't shift the viewport
  const displayEntries = useMemo(() => {
    if (autoScroll) {
      frozenRef.current = null;
      return filteredEntries;
    }
    // First time pausing — snapshot current entries
    if (!frozenRef.current) {
      frozenRef.current = filteredEntries;
    }
    return frozenRef.current;
  }, [filteredEntries, autoScroll]);

  // How many new entries arrived while paused
  const pendingCount = autoScroll ? 0 : Math.max(0, filteredEntries.length - (frozenRef.current?.length ?? filteredEntries.length));

  // Download filtered logs as .txt (always uses live filtered, not frozen)
  const handleDownloadLogs = useCallback(() => {
    const lines = filteredEntries.map((e) => {
      const ts = e.timestamp
        ? new Date(e.timestamp).toISOString()
        : '';
      const fields = Object.entries(e.fields || {})
        .map(([k, v]) => `${k}=${typeof v === 'object' ? JSON.stringify(v) : v}`)
        .join(' ');
      return `${ts} ${e.level.toUpperCase().padEnd(5)} [${e.caller}] ${e.message}${fields ? ' ' + fields : ''}`;
    });
    const blob = new Blob([lines.join('\n')], { type: 'text/plain' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `neuroarb-logs-${new Date().toISOString().slice(0, 19).replace(/:/g, '-')}.txt`;
    a.click();
    URL.revokeObjectURL(url);
  }, [filteredEntries]);

  // Auto-scroll: newest entries are at the top, scroll to top
  useEffect(() => {
    if (autoScroll && terminalRef.current) {
      terminalRef.current.scrollTop = 0;
    }
  }, [filteredEntries.length, autoScroll]);

  return (
    <div className="space-y-4 min-w-0">
      {/* Header */}
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-xl sm:text-2xl font-bold text-white flex items-center gap-2.5">
            <div className="w-9 h-9 rounded-xl bg-accent-primary/15 flex items-center justify-center">
              <Terminal className="h-5 w-5 text-accent-primary" />
            </div>
            {t('title')}
            {isSubscribed && (
              <span className="w-2 h-2 bg-green-400 rounded-full animate-pulse" />
            )}
          </h1>
          <p className="text-xs sm:text-sm text-gray-500 mt-1 ml-[46px]">{t('subtitle')}</p>
        </div>
        <Badge
          variant={isSubscribed ? 'success' : 'warning'}
          size="sm"
          dot
          pulse={isSubscribed}
        >
          {isSubscribed ? t('streaming') : t('connecting')}
        </Badge>
      </div>

      {/* Stats */}
      <LogsStats />

      {/* Toolbar */}
      <LogsToolbar onDownload={handleDownloadLogs} />

      {/* Terminal */}
      <Card padding="none" className="overflow-hidden border-accent-primary/20">
        {/* Terminal header bar */}
        <div className="flex items-center gap-2 px-4 py-2.5 bg-[#0d0d14] border-b border-border/50">
          <div className="flex gap-1.5">
            <div className="w-3 h-3 rounded-full bg-[#ff5f57]" />
            <div className="w-3 h-3 rounded-full bg-[#febc2e]" />
            <div className="w-3 h-3 rounded-full bg-[#28c840]" />
          </div>
          <span className="text-[11px] text-gray-500 font-mono ml-2">
            neuroarb@server ~ {displayEntries.length} {t('lines')}
            {activeStatFilter && (
              <span className="text-yellow-400/70 ml-2">
                [filter: {activeStatFilter}]
              </span>
            )}
            {pendingCount > 0 && (
              <span className="text-cyan-400/70 ml-2">
                [+{pendingCount} new]
              </span>
            )}
          </span>
          <div className="flex-1" />
          {isSubscribed && (
            <div className="flex items-center gap-1.5">
              <span className="w-1.5 h-1.5 bg-green-400 rounded-full animate-pulse" />
              <span className="text-[10px] text-green-400/70 font-mono">LIVE</span>
            </div>
          )}
        </div>

        {/* Terminal body */}
        <div
          ref={terminalRef}
          onScroll={handleTerminalScroll}
          className="h-[60vh] overflow-y-auto bg-[#08080d] scrollbar-thin"
        >
          {displayEntries.length === 0 ? (
            <div className="flex flex-col items-center justify-center h-full text-gray-600 gap-3">
              <Terminal className="h-10 w-10 text-gray-700" />
              <p className="text-sm">{t('noLogs')}</p>
              <div className="flex items-center gap-2 text-xs text-gray-700 font-mono">
                <span className="w-2 h-2 bg-gray-700 rounded-full animate-pulse" />
                waiting for log stream...
              </div>
            </div>
          ) : (
            <div className="py-1">
              {displayEntries.map((entry, idx) => (
                <LogLine key={`${entry.timestamp}-${idx}`} entry={entry} />
              ))}
            </div>
          )}
        </div>
      </Card>
    </div>
  );
}
