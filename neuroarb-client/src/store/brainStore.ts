import { create } from 'zustand';
import { persist } from 'zustand/middleware';
import type { BrainStatus, BrainMLStats } from '@/types';

interface BrainState {
  /** Brain status from WebSocket real-time updates */
  brainStatus: BrainStatus | null;
  /** Timestamp of last WS update */
  lastWsUpdate: number;

  /** Brain ML (Python neural network) stats from WebSocket */
  mlStats: BrainMLStats | null;
  /** Timestamp of last ML stats WS update */
  lastMlUpdate: number;

  setBrainStatus: (status: BrainStatus) => void;
  setMLStats: (stats: BrainMLStats) => void;
  clearBrainStatus: () => void;
}

export const useBrainStore = create<BrainState>()(
  persist(
    (set) => ({
      brainStatus: null,
      lastWsUpdate: 0,
      mlStats: null,
      lastMlUpdate: 0,

      setBrainStatus: (status) => {
        set({
          brainStatus: status,
          lastWsUpdate: Date.now(),
        });
      },

      setMLStats: (stats) => {
        set({
          mlStats: stats,
          lastMlUpdate: Date.now(),
        });
      },

      clearBrainStatus: () => {
        set({
          brainStatus: null,
          lastWsUpdate: 0,
          mlStats: null,
          lastMlUpdate: 0,
        });
      },
    }),
    {
      name: 'neuroarb-brain',
      partialize: (state) => ({
        brainStatus: state.brainStatus,
        lastWsUpdate: state.lastWsUpdate,
        mlStats: state.mlStats,
        lastMlUpdate: state.lastMlUpdate,
      }),
    }
  )
);
