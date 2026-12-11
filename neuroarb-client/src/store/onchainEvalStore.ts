import { create } from 'zustand';
import type { OnchainEvalEvent } from '@/types';

const MAX_ROUTES = 500;
const MAX_HISTORY = 10;

interface OnchainEvalState {
  /** Latest eval result per route key (chain:ROUTE) */
  latestByRoute: Record<string, OnchainEvalEvent>;
  /** Last N evals per route key for timeline dots */
  historyByRoute: Record<string, OnchainEvalEvent[]>;

  /** Add a new eval event from WS */
  addEval: (evt: OnchainEvalEvent) => void;

  /** Build correlation key from opportunity (chain + tokens[]) */
  oppToEvalKey: (chain: string, tokens: string[]) => string;

  /** Get latest eval for an opportunity */
  getLatest: (chain: string, tokens: string[]) => OnchainEvalEvent | undefined;

  /** Get eval history for an opportunity */
  getHistory: (chain: string, tokens: string[]) => OnchainEvalEvent[];
}

/** Normalize route separators: Rust uses "→", Go uses "->". Standardize to "->" */
function normalizeRoute(route: string): string {
  return route.replace(/→/g, '->');
}

/** Build route key matching backend format: "bsc:WBNB->USDT->WBNB" */
function buildEvalKey(chain: string, route: string): string {
  return `${chain}:${normalizeRoute(route)}`;
}

/** Convert opportunity tokens array to route key */
function oppTokensToKey(chain: string, tokens: string[]): string {
  return `${chain}:${tokens.join('->')}`;
}

export const useOnchainEvalStore = create<OnchainEvalState>((set, get) => ({
  latestByRoute: {},
  historyByRoute: {},

  addEval: (evt) => {
    const key = buildEvalKey(evt.chain, evt.route);

    set((state) => {
      const newLatest = { ...state.latestByRoute, [key]: evt };
      const prevHistory = state.historyByRoute[key] ?? [];
      const newHistory = {
        ...state.historyByRoute,
        [key]: [...prevHistory.slice(-(MAX_HISTORY - 1)), evt],
      };

      // GC: if too many routes, remove oldest entries
      const keys = Object.keys(newLatest);
      if (keys.length > MAX_ROUTES) {
        const toRemove = keys.slice(0, keys.length - MAX_ROUTES);
        for (const k of toRemove) {
          delete newLatest[k];
          delete newHistory[k];
        }
      }

      return { latestByRoute: newLatest, historyByRoute: newHistory };
    });
  },

  oppToEvalKey: (chain, tokens) => oppTokensToKey(chain, tokens),

  getLatest: (chain, tokens) => {
    const key = oppTokensToKey(chain, tokens);
    return get().latestByRoute[key];
  },

  getHistory: (chain, tokens) => {
    const key = oppTokensToKey(chain, tokens);
    return get().historyByRoute[key] ?? [];
  },
}));
