import { create } from 'zustand';
import { persist } from 'zustand/middleware';
import type {
  LiquidationStats,
  LiquidationDetectedDTO,
  LiquidationOpportunityDTO,
  LiquidationResultDTO,
  LiquidationWithdrawalDTO,
  BorrowerSnapshotDTO,
} from '@/types';

const MAX_EVENTS = 100;
const STALE_TTL_MS = 30 * 60 * 1000; // 30 minutes

/** Filter out events older than TTL */
function filterStale<T>(items: T[], getTime: (item: T) => string): T[] {
  const cutoff = Date.now() - STALE_TTL_MS;
  return items.filter((item) => {
    const ts = new Date(getTime(item)).getTime();
    return !isNaN(ts) && ts > cutoff;
  });
}

interface LiquidationState {
  /** Latest stats snapshot from WS (every 5s) */
  stats: LiquidationStats | null;
  /** Recent detection events (ring buffer, newest first) — ALL evaluated positions */
  detected: LiquidationDetectedDTO[];
  /** Recent opportunities (ring buffer, newest first) */
  opportunities: LiquidationOpportunityDTO[];
  /** Recent execution results (ring buffer, newest first) */
  results: LiquidationResultDTO[];
  /** Recent withdrawals */
  withdrawals: LiquidationWithdrawalDTO[];
  /** Borrower positions snapshot (per chain, updated every 10s) */
  borrowerSnapshot: BorrowerSnapshotDTO | null;
  /** Timestamp of last WS update */
  lastUpdate: number;

  setStats: (stats: LiquidationStats) => void;
  addDetected: (d: LiquidationDetectedDTO) => void;
  addOpportunity: (opp: LiquidationOpportunityDTO) => void;
  addResult: (result: LiquidationResultDTO) => void;
  addWithdrawal: (w: LiquidationWithdrawalDTO) => void;
  setBorrowerSnapshot: (snap: BorrowerSnapshotDTO) => void;
  clearAll: () => void;
}

export const useLiquidationStore = create<LiquidationState>()(
  persist(
    (set) => ({
      stats: null,
      detected: [],
      opportunities: [],
      results: [],
      withdrawals: [],
      borrowerSnapshot: null,
      lastUpdate: 0,

      setStats: (stats) => {
        set({ stats, lastUpdate: Date.now() });
      },

      addDetected: (d) => {
        set((state) => ({
          detected: [d, ...state.detected].slice(0, MAX_EVENTS),
          lastUpdate: Date.now(),
        }));
      },

      addOpportunity: (opp) => {
        set((state) => ({
          opportunities: [opp, ...state.opportunities].slice(0, MAX_EVENTS),
          lastUpdate: Date.now(),
        }));
      },

      addResult: (result) => {
        set((state) => ({
          results: [result, ...state.results].slice(0, MAX_EVENTS),
          lastUpdate: Date.now(),
        }));
      },

      addWithdrawal: (w) => {
        set((state) => ({
          withdrawals: [w, ...state.withdrawals].slice(0, 50),
          lastUpdate: Date.now(),
        }));
      },

      setBorrowerSnapshot: (snap) => {
        set({ borrowerSnapshot: snap, lastUpdate: Date.now() });
      },

      clearAll: () => {
        set({
          stats: null,
          detected: [],
          opportunities: [],
          results: [],
          withdrawals: [],
          borrowerSnapshot: null,
          lastUpdate: 0,
        });
      },
    }),
    {
      name: 'neuroarb-liquidation',
      partialize: (state) => ({
        stats: state.stats,
        detected: state.detected,
        opportunities: state.opportunities,
        results: state.results,
        withdrawals: state.withdrawals,
        lastUpdate: state.lastUpdate,
      }),
      onRehydrateStorage: () => (state) => {
        if (!state) return;
        // Evict stale events older than 30 minutes on page load
        state.detected = filterStale(state.detected, (d) => d.detected_at);
        state.opportunities = filterStale(state.opportunities, (o) => o.detected_at);
        state.results = filterStale(state.results, (r) => r.executed_at);
        // Withdrawals don't have timestamps, clear them on reload
        state.withdrawals = [];
      },
    }
  )
);
