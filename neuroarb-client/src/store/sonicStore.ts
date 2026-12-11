import { create } from 'zustand';

// Types matching Rust bot's actual WS protocol

/** Token balance on contract */
export interface SonicTokenBalance {
  symbol: string;
  balance: string;
}

/** Bot status extracted from execution_monitor.wallet */
export interface SonicBotStatus {
  running: boolean;
  paused: boolean;
  wallet: string;
  contract: string;
  balanceS: string;
  balanceWS: string;
  contractBalanceS: string;
  contractTokens: SonicTokenBalance[];
  poolCount: number;
  tokenCount: number;
  routeCount: number;
  version: string;
  startedAt: number;
}

/** Pipeline stats extracted from execution_monitor.chains.sonic */
export interface SonicPipelineStats {
  blockNum: number;
  enabled: boolean;
  totalScans: number;
  scanDurationMs: number;
  routesTotal: number;
  poolsActive: number;
  poolsTotal: number;
  totalOppsFound: number;
  totalExecuted: number;
  totalReverts: number;
  totalProfit: string;
  // Timing
  scanMs: number;
  routeMs: number;
  simMs: number;
  execMs: number;
  // Mempool
  mempoolPending: number;
  mempoolMatched: number;
  mempoolScanned: number;
  // Blacklist
  blacklistTemp: number;
  blacklistPerm: number;
}

/** Opportunity from Rust bot (type="opportunity") */
export interface SonicOpportunity {
  id: string;
  route: string; // route label like "wS->USDC->WETH->wS"
  flashToken: string;
  flashAmount: string;
  profitUsd: string;
  gasCostUsd: string;
  netProfitUsd: string;
  blockNumber: number;
  timestamp: number;
  status: 'found' | 'simulated' | 'executed' | 'rejected' | 'reverted';
  reason?: string;
  // From onchain_eval
  simProfitUsd?: string;
  flashSource?: string;
  pipeline?: string;
  simDurationMs?: number;
}

/** Execution result from Rust bot (type="trade_update") */
export interface SonicExecution {
  id: string;
  txHash: string;
  route: string;
  profitUsd: string;
  gasCostUsd: string;
  netProfitUsd: string;
  status: 'pending' | 'confirmed' | 'reverted';
  blockNumber: number;
  timestamp: number;
  error?: string;
}

/** On-chain event from chain_event WS messages */
export interface SonicChainEvent {
  id: string;
  event: string; // Sync, V3Swap, Mint, Burn, wS_Deposit, wS_Withdrawal
  pool: string;
  poolIndex?: number;
  block: number;
  timestamp: number;
  // Sync specific
  reserve0?: string;
  reserve1?: string;
  // V3Swap specific
  sqrtPriceX96?: string;
  liquidity?: string;
  tick?: number;
  // wS Deposit/Withdrawal
  amount?: string;
  amountUsd?: string;
}

/** Recent event from execution_monitor.chains.sonic.recent_events */
export interface SonicRecentEvent {
  kind: string;
  route?: string;
  profit_usd?: string;
  reason?: string;
  tx_hash?: string;
  block?: number;
  time: string;
}

// Store

const MAX_OPPORTUNITIES = 200;
const MAX_EXECUTIONS = 100;
const MAX_EVENTS = 50;
const MAX_CHAIN_EVENTS = 200;

interface SonicState {
  wsConnected: boolean;
  pipelineStats: SonicPipelineStats | null;
  botStatus: SonicBotStatus | null;
  opportunities: SonicOpportunity[];
  executions: SonicExecution[];
  recentEvents: SonicRecentEvent[];
  chainEvents: SonicChainEvent[];
  chainEventsPerSec: number;
  lastUpdate: number;

  setWsConnected: (connected: boolean) => void;
  setPipelineStats: (stats: SonicPipelineStats) => void;
  setBotStatus: (status: SonicBotStatus) => void;
  addOpportunity: (opp: SonicOpportunity) => void;
  updateOpportunity: (route: string, update: Partial<SonicOpportunity>) => void;
  addExecution: (exec: SonicExecution) => void;
  setRecentEvents: (events: SonicRecentEvent[]) => void;
  addChainEvent: (event: SonicChainEvent) => void;
  clearChainEvents: () => void;
}

export const useSonicStore = create<SonicState>((set) => ({
  wsConnected: false,
  pipelineStats: null,
  botStatus: null,
  opportunities: [],
  executions: [],
  recentEvents: [],
  chainEvents: [],
  chainEventsPerSec: 0,
  lastUpdate: 0,

  setWsConnected: (connected) => set({ wsConnected: connected }),

  setPipelineStats: (stats) => set({ pipelineStats: stats, lastUpdate: Date.now() }),

  setBotStatus: (status) => set({ botStatus: status, lastUpdate: Date.now() }),

  addOpportunity: (opp) =>
    set((state) => {
      const next = [opp, ...state.opportunities];
      if (next.length > MAX_OPPORTUNITIES) next.length = MAX_OPPORTUNITIES;
      return { opportunities: next, lastUpdate: Date.now() };
    }),

  updateOpportunity: (route, update) =>
    set((state) => {
      // Find latest matching opportunity by route label
      const idx = state.opportunities.findIndex((o) => o.route === route);
      if (idx === -1) return state;
      const updated = [...state.opportunities];
      updated[idx] = { ...updated[idx], ...update };
      return { opportunities: updated, lastUpdate: Date.now() };
    }),

  addExecution: (exec) =>
    set((state) => {
      // Deduplicate by txHash — update existing if same TX (sent→confirmed)
      const existingIdx = state.executions.findIndex((e) => e.txHash === exec.txHash);
      if (existingIdx >= 0) {
        const updated = [...state.executions];
        updated[existingIdx] = { ...updated[existingIdx], ...exec };
        return { executions: updated, lastUpdate: Date.now() };
      }
      const next = [exec, ...state.executions];
      if (next.length > MAX_EXECUTIONS) next.length = MAX_EXECUTIONS;
      return { executions: next, lastUpdate: Date.now() };
    }),

  setRecentEvents: (events) =>
    set({
      recentEvents: events.slice(0, MAX_EVENTS),
      lastUpdate: Date.now(),
    }),

  addChainEvent: (event) =>
    set((state) => {
      const next = [event, ...state.chainEvents];
      if (next.length > MAX_CHAIN_EVENTS) next.length = MAX_CHAIN_EVENTS;
      // Compute events/sec: count events in the last 1 second
      const now = Date.now();
      const recentCount = next.filter((e) => now - e.timestamp < 1000).length;
      return { chainEvents: next, chainEventsPerSec: recentCount, lastUpdate: now };
    }),

  clearChainEvents: () =>
    set({ chainEvents: [], chainEventsPerSec: 0, lastUpdate: Date.now() }),
}));
