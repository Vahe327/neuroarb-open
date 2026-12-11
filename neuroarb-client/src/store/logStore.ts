import { create } from 'zustand';
import type { LogEntry } from '@/types';

const MAX_LOG_ENTRIES = 1000;

export interface LogStats {
  total: number;
  errors: number;
  warnings: number;
  infos: number;
  debugs: number;
  opportunitiesDetected: number;
  tradesExecuted: number;
  failures: number;
}

export type StatFilterKey = 'errors' | 'warnings' | 'opportunities' | 'trades' | 'failures' | null;

interface LogState {
  entries: LogEntry[];
  stats: LogStats;
  isSubscribed: boolean;
  filterLevel: LogEntry['level'];
  searchText: string;
  autoScroll: boolean;
  /** When set, only show logs matching this stat category */
  activeStatFilter: StatFilterKey;

  addEntry: (entry: LogEntry) => void;
  addEntries: (entries: LogEntry[]) => void;
  setSubscribed: (subscribed: boolean) => void;
  setFilterLevel: (level: LogEntry['level']) => void;
  setSearchText: (text: string) => void;
  setAutoScroll: (enabled: boolean) => void;
  setActiveStatFilter: (filter: StatFilterKey) => void;
  clearLogs: () => void;
}

const initialStats: LogStats = {
  total: 0,
  errors: 0,
  warnings: 0,
  infos: 0,
  debugs: 0,
  opportunitiesDetected: 0,
  tradesExecuted: 0,
  failures: 0,
};

/** Shared keyword matchers — used by both stats and UI filter to stay in sync */
export function isOpportunityEntry(msg: string): boolean {
  return msg.includes('opportunity') && (msg.includes('broadcast') || msg.includes('detected') || msg.includes('found') || msg.includes('filter'));
}

export function isTradeEntry(msg: string): boolean {
  return msg.includes('trade') && (msg.includes('executed') || msg.includes('execution') || msg.includes('success') || msg.includes('update'));
}

export function isFailureEntry(msg: string, level: string): boolean {
  return msg.includes('fail') || msg.includes('revert') || level === 'error';
}

/**
 * Compute stats from the current entries buffer.
 * This ensures stats always reflect exactly what's in the buffer —
 * no mismatch when old entries are evicted from the ring buffer.
 */
function computeStats(entries: LogEntry[]): LogStats {
  const stats: LogStats = { ...initialStats };
  for (const entry of entries) {
    stats.total++;
    switch (entry.level) {
      case 'error':
        stats.errors++;
        break;
      case 'warn':
        stats.warnings++;
        break;
      case 'info':
        stats.infos++;
        break;
      case 'debug':
        stats.debugs++;
        break;
    }

    const msg = entry.message.toLowerCase();
    if (isOpportunityEntry(msg)) {
      stats.opportunitiesDetected++;
    }
    if (isTradeEntry(msg)) {
      stats.tradesExecuted++;
    }
    if (isFailureEntry(msg, entry.level)) {
      stats.failures++;
    }
  }
  return stats;
}

export const useLogStore = create<LogState>((set) => ({
  entries: [],
  stats: { ...initialStats },
  isSubscribed: false,
  filterLevel: 'debug',
  searchText: '',
  autoScroll: true,
  activeStatFilter: null,

  addEntry: (entry) => {
    set((state) => {
      const entries = [entry, ...state.entries].slice(0, MAX_LOG_ENTRIES);
      return { entries, stats: computeStats(entries) };
    });
  },

  addEntries: (newEntries) => {
    set((state) => {
      const reversed = [...newEntries].reverse();
      const entries = [...reversed, ...state.entries].slice(0, MAX_LOG_ENTRIES);
      return { entries, stats: computeStats(entries) };
    });
  },

  setSubscribed: (subscribed) => set({ isSubscribed: subscribed }),
  setFilterLevel: (level) => set({ filterLevel: level }),
  setSearchText: (text) => set({ searchText: text }),
  setAutoScroll: (enabled) => set({ autoScroll: enabled }),
  setActiveStatFilter: (filter) =>
    set((state) => ({
      activeStatFilter: state.activeStatFilter === filter ? null : filter,
    })),
  clearLogs: () => set({ entries: [], stats: { ...initialStats }, activeStatFilter: null }),
}));
