import { create } from 'zustand';
import { persist } from 'zustand/middleware';
import Decimal from 'decimal.js';
import type { Opportunity } from '@/types';

function generateOpportunityKey(opp: Opportunity): string {
  const sortedTokens = [...(opp.tokens || [])].sort().join('-');
  const sortedDexes = [...(opp.dexes || [])].sort().join('-');
  return `${opp.chain}:${sortedTokens}:${sortedDexes}:${opp.type}`;
}

function isExpired(opp: Opportunity): boolean {
  if (!opp.expiresAt) return false;
  return new Date(opp.expiresAt).getTime() <= Date.now();
}

function sortByProfit(opps: Opportunity[]): Opportunity[] {
  return opps.sort((a, b) =>
    new Decimal(b.netProfitUsd || '0').minus(new Decimal(a.netProfitUsd || '0')).toNumber()
  );
}

function mergeOpp(existing: Opportunity, incoming: Opportunity): Opportunity {
  return {
    ...incoming,
    id: incoming.id || existing.id,
  };
}

interface OpportunityState {
  opportunities: Opportunity[];
  maxOpportunities: number;

  addOpportunity: (opp: Opportunity) => void;
  setOpportunities: (opportunities: Opportunity[]) => void;
  mergeOpportunities: (opportunities: Opportunity[], isInitialLoad: boolean) => void;
  removeOpportunity: (id: string) => void;
  clearExpired: () => void;
  clearAll: () => void;
}

export const useOpportunityStore = create<OpportunityState>()(
  persist(
    (set) => ({
      opportunities: [],
      maxOpportunities: 100,

      addOpportunity: (opp) => {
        set((state) => {
          if (isExpired(opp)) return state;

          const oppKey = generateOpportunityKey(opp);
          const existingIndex = state.opportunities.findIndex(
            (o) => o.id === opp.id || generateOpportunityKey(o) === oppKey
          );

          let updated: Opportunity[];
          if (existingIndex >= 0) {
            updated = [...state.opportunities];
            updated[existingIndex] = mergeOpp(updated[existingIndex], opp);
          } else {
            const fresh = state.opportunities.filter((o) => !isExpired(o));
            updated = [opp, ...fresh];
          }

          return { opportunities: sortByProfit(updated).slice(0, state.maxOpportunities) };
        });
      },

      setOpportunities: (opportunities) => {
        set((state) => {
          const fresh = opportunities.filter((o) => !isExpired(o));
          const uniqueMap = new Map<string, Opportunity>();
          for (const opp of fresh) {
            uniqueMap.set(generateOpportunityKey(opp), opp);
          }
          const merged = sortByProfit(Array.from(uniqueMap.values()));
          return { opportunities: merged.slice(0, state.maxOpportunities) };
        });
      },

      mergeOpportunities: (incoming, isInitialLoad) => {
        set((state) => {
          if (isInitialLoad && state.opportunities.length === 0) {
            const fresh = incoming.filter((o) => !isExpired(o));
            const uniqueMap = new Map<string, Opportunity>();
            for (const opp of fresh) {
              uniqueMap.set(generateOpportunityKey(opp), opp);
            }
            return { opportunities: sortByProfit(Array.from(uniqueMap.values())).slice(0, state.maxOpportunities) };
          }

          const incomingByKey = new Map<string, Opportunity>();
          for (const opp of incoming) {
            if (!isExpired(opp)) {
              incomingByKey.set(generateOpportunityKey(opp), opp);
            }
          }

          const resultMap = new Map<string, Opportunity>();

          for (const [key, opp] of incomingByKey) {
            resultMap.set(key, opp);
          }

          for (const opp of state.opportunities) {
            const key = generateOpportunityKey(opp);
            if (!resultMap.has(key) && !isExpired(opp)) {
              resultMap.set(key, opp);
            }
          }

          for (const existingOpp of state.opportunities) {
            const key = generateOpportunityKey(existingOpp);
            const httpOpp = incomingByKey.get(key);
            if (httpOpp) {
              const existingTime = new Date(existingOpp.timestamp).getTime();
              const httpTime = new Date(httpOpp.timestamp).getTime();
              if (existingTime > httpTime) {
                resultMap.set(key, existingOpp);
              }
            }
          }

          const merged = sortByProfit(Array.from(resultMap.values()));
          return { opportunities: merged.slice(0, state.maxOpportunities) };
        });
      },

      removeOpportunity: (id) => {
        set((state) => ({
          opportunities: state.opportunities.filter((o) => o.id !== id),
        }));
      },

      clearExpired: () => {
        set((state) => {
          const fresh = state.opportunities.filter((o) => !isExpired(o));
          if (fresh.length === state.opportunities.length) return state;
          return { opportunities: fresh };
        });
      },

      clearAll: () => set({ opportunities: [] }),
    }),
    {
      name: 'neuroarb-opportunities',
      partialize: (state) => ({
        opportunities: state.opportunities,
      }),
    }
  )
);
