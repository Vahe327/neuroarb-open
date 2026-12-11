import { create } from 'zustand';
import { persist } from 'zustand/middleware';
import Decimal from 'decimal.js';
import type { ChainBalance, BalanceUpdate, Chain } from '@/types';

interface BalanceState {
  balances: Partial<Record<Chain, ChainBalance | null>>;
  totalUsd: string;
  isLoading: boolean;
  hasError: boolean;

  setBalances: (balances: ChainBalance[]) => void;
  updateBalance: (update: BalanceUpdate) => void;
  setLoading: (loading: boolean) => void;
  setError: (error: boolean) => void;
  getBalance: (chain: Chain) => ChainBalance | null | undefined;
}

export const useBalanceStore = create<BalanceState>()(
  persist(
    (set, get) => ({
  balances: {},
  totalUsd: '0',
  isLoading: false, // Start with false - useBalances hook will set this
  hasError: false,

  setBalances: (balances) => {
    const prev = get().balances;
    const balanceMap: Partial<Record<Chain, ChainBalance | null>> = {};

    let total = new Decimal(0);
    balances.forEach((b) => {
      const newUsd = new Decimal(b.totalUsd || '0');
      const oldEntry = prev[b.chain];
      const oldUsd = oldEntry ? new Decimal(oldEntry.totalUsd || '0') : new Decimal(0);

      // If new data has $0 but old had real USD value, keep old (price fetch failed)
      if (newUsd.isZero() && oldUsd.gt(0) && oldEntry) {
        // Keep old USD values but update token amounts from new data
        const merged: ChainBalance = {
          ...oldEntry,
          tokens: b.tokens.map((newT) => {
            const oldT = oldEntry.tokens.find((t) => t.token === newT.token);
            return {
              ...newT,
              balanceUsd: newT.balanceUsd !== '0.00' && newT.balanceUsd !== '0' ? newT.balanceUsd : (oldT?.balanceUsd || '0'),
              price: newT.price !== '0' ? newT.price : (oldT?.price || '0'),
            };
          }),
          gasBalance: b.gasBalance,
        };
        balanceMap[b.chain] = merged;
        total = total.plus(oldUsd);
      } else {
        balanceMap[b.chain] = b;
        total = total.plus(newUsd);
      }
    });

    set({ balances: balanceMap, totalUsd: total.toString(), isLoading: false });
  },

  updateBalance: (update) => {
    set((state) => {
      const chainBalance = state.balances[update.chain];
      if (!chainBalance) return state;

      const updatedTokens = chainBalance.tokens.map((t) =>
        t.token === update.token
          ? { ...t, balance: update.balance, balanceUsd: update.balanceUsd }
          : t
      );

      const newTotalUsd = updatedTokens.reduce(
        (sum, t) => sum.plus(new Decimal(t.balanceUsd || '0')),
        new Decimal(0)
      ).toString();

      const newChainBalance: ChainBalance = {
        ...chainBalance,
        tokens: updatedTokens,
        totalUsd: newTotalUsd,
      };

      const newBalances = {
        ...state.balances,
        [update.chain]: newChainBalance,
      };

      const newTotalAllChains = Object.values(newBalances).reduce(
        (sum, b) => sum.plus(new Decimal(b?.totalUsd ?? '0')),
        new Decimal(0)
      ).toString();

      return {
        balances: newBalances,
        totalUsd: newTotalAllChains,
      };
    });
  },

  setLoading: (loading) => set({ isLoading: loading }),

  setError: (error) => set({ hasError: error, isLoading: false }),

  getBalance: (chain) => get().balances[chain],
    }),
    {
      name: 'neuroarb-balances',
      partialize: (state) => ({
        balances: state.balances,
        totalUsd: state.totalUsd,
      }),
    }
  )
);
