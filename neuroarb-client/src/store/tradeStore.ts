import { create } from 'zustand';
import { persist } from 'zustand/middleware';
import type { Trade, ExecutionLoopStats } from '@/types';

interface TradeState {
  /** Live trades received via WebSocket (newest first, max 100) */
  liveTrades: Trade[];
  /** Real-time execution loop stats from WS */
  executionLoopStats: ExecutionLoopStats | null;

  addLiveTrade: (trade: Trade) => void;
  setExecutionLoopStats: (stats: ExecutionLoopStats) => void;
  clearLiveTrades: () => void;
}

const MAX_LIVE_TRADES = 100;

export const useTradeStore = create<TradeState>()(
  persist(
    (set) => ({
      liveTrades: [],
      executionLoopStats: null,

      addLiveTrade: (trade) => {
        set((state) => {
          // Deduplicate by ID
          const exists = state.liveTrades.some((t) => t.id === trade.id);
          if (exists) {
            // Update existing trade (e.g. status change)
            return {
              liveTrades: state.liveTrades.map((t) =>
                t.id === trade.id ? trade : t
              ),
            };
          }
          // Add new trade at the beginning, trim to max
          const updated = [trade, ...state.liveTrades].slice(0, MAX_LIVE_TRADES);
          return { liveTrades: updated };
        });
      },

      setExecutionLoopStats: (stats) => {
        set({ executionLoopStats: stats });
      },

      clearLiveTrades: () => set({ liveTrades: [] }),
    }),
    {
      name: 'neuroarb-trades',
      partialize: (state) => ({
        liveTrades: state.liveTrades,
        executionLoopStats: state.executionLoopStats,
      }),
      merge: (persisted, current) => {
        const p = persisted as Partial<TradeState> | undefined;
        if (!p) return current;
        // Filter out corrupt trades missing required fields
        const liveTrades = Array.isArray(p.liveTrades)
          ? p.liveTrades.filter((t) => t && t.id && Array.isArray(t.tokens) && Array.isArray(t.dexes))
          : [];
        return { ...current, liveTrades, executionLoopStats: p.executionLoopStats ?? null };
      },
    }
  )
);
