import { create } from 'zustand';
import type { PriceUpdate, Chain } from '@/types';

// Maximum age for a price update before it is considered stale (in ms)
const MAX_PRICE_AGE_MS = 30_000; // 30 seconds

interface PriceEntry extends PriceUpdate {
  /** Timestamp (ms) when this price was last updated in the store */
  _receivedAt: number;
}

interface PriceState {
  prices: Partial<Record<Chain, Record<string, Record<string, PriceEntry>>>>;

  updatePrice: (update: PriceUpdate) => void;
  getPrice: (chain: Chain, pair: string, dex: string) => PriceUpdate | null;
  getPricesForPair: (chain: Chain, pair: string) => Record<string, PriceUpdate>;
  clearPrices: () => void;
  /** Returns true if the price is older than MAX_PRICE_AGE_MS */
  isPriceStale: (chain: Chain, pair: string, dex: string) => boolean;
  /** Remove all prices older than MAX_PRICE_AGE_MS */
  evictStalePrices: () => void;
}

const initialPrices: Partial<Record<Chain, Record<string, Record<string, PriceEntry>>>> = {};

export const usePriceStore = create<PriceState>((set, get) => ({
  prices: { ...initialPrices },

  updatePrice: (update) => {
    set((state) => {
      const chainPrices = { ...(state.prices[update.chain] ?? {}) };
      if (!chainPrices[update.pair]) {
        chainPrices[update.pair] = {};
      }
      chainPrices[update.pair] = {
        ...chainPrices[update.pair],
        [update.dex]: { ...update, _receivedAt: Date.now() },
      };

      return {
        prices: {
          ...state.prices,
          [update.chain]: chainPrices,
        },
      };
    });
  },

  getPrice: (chain, pair, dex) => {
    const entry = get().prices[chain]?.[pair]?.[dex] ?? null;
    if (!entry) return null;
    // Return null for stale prices
    if (Date.now() - entry._receivedAt > MAX_PRICE_AGE_MS) return null;
    return entry;
  },

  getPricesForPair: (chain, pair) => {
    const dexPrices = get().prices[chain]?.[pair] ?? {};
    const now = Date.now();
    // Filter out stale prices
    const fresh: Record<string, PriceUpdate> = {};
    for (const [dex, entry] of Object.entries(dexPrices)) {
      if (now - entry._receivedAt <= MAX_PRICE_AGE_MS) {
        fresh[dex] = entry;
      }
    }
    return fresh;
  },

  isPriceStale: (chain, pair, dex) => {
    const entry = get().prices[chain]?.[pair]?.[dex];
    if (!entry) return true;
    return Date.now() - entry._receivedAt > MAX_PRICE_AGE_MS;
  },

  evictStalePrices: () => {
    set((state) => {
      const now = Date.now();
      let changed = false;
      const newPrices: Partial<Record<Chain, Record<string, Record<string, PriceEntry>>>> = {};

      for (const [chain, pairs] of Object.entries(state.prices)) {
        const newPairs: Record<string, Record<string, PriceEntry>> = {};
        for (const [pair, dexes] of Object.entries(pairs)) {
          const newDexes: Record<string, PriceEntry> = {};
          for (const [dex, entry] of Object.entries(dexes)) {
            if (now - entry._receivedAt <= MAX_PRICE_AGE_MS) {
              newDexes[dex] = entry;
            } else {
              changed = true;
            }
          }
          if (Object.keys(newDexes).length > 0) {
            newPairs[pair] = newDexes;
          }
        }
        if (Object.keys(newPairs).length > 0) {
          newPrices[chain as Chain] = newPairs;
        }
      }

      // Only update state if something actually changed
      if (!changed) return state;
      return { prices: newPrices };
    });
  },

  clearPrices: () => {
    set({ prices: { ...initialPrices } });
  },
}));
