import { create } from 'zustand';
import { persist } from 'zustand/middleware';
import type { ExecutionMonitorData, MonitorCycleTiming } from '@/types';

interface MonitorState {
  /** Latest execution monitor data from WebSocket */
  data: ExecutionMonitorData | null;
  /** Timestamp of last WS update */
  lastUpdate: number;
  /** Timing history for sparklines (last 60 values per chain) */
  timingHistory: Record<string, MonitorCycleTiming[]>;

  setMonitorData: (data: ExecutionMonitorData) => void;
  clearMonitorData: () => void;
}

const MAX_TIMING_HISTORY = 60;

export const useMonitorStore = create<MonitorState>()(
  persist(
    (set) => ({
      data: null,
      lastUpdate: 0,
      timingHistory: {},

      setMonitorData: (data) => {
        set((state) => {
          const newHistory = { ...state.timingHistory };
          for (const [chain, stats] of Object.entries(data.chains)) {
            if (stats.timing) {
              const prev = newHistory[chain] || [];
              newHistory[chain] = [...prev.slice(-(MAX_TIMING_HISTORY - 1)), stats.timing];
            }
          }
          return {
            data,
            lastUpdate: Date.now(),
            timingHistory: newHistory,
          };
        });
      },

      clearMonitorData: () => {
        set({ data: null, lastUpdate: 0, timingHistory: {} });
      },
    }),
    {
      name: 'neuroarb-monitor',
      partialize: (state) => ({
        data: state.data,
        lastUpdate: state.lastUpdate,
        timingHistory: state.timingHistory,
      }),
    }
  )
);
