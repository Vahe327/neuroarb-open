import { useEffect, useRef } from 'react';
import { config } from '@/config';
import { sonicWsClient } from '@/lib/websocket/sonicClient';
import { useSonicStore } from '@/store/sonicStore';
import type {
  SonicPipelineStats,
  SonicBotStatus,
  SonicOpportunity,
  SonicExecution,
  SonicRecentEvent,
  SonicChainEvent,
} from '@/store/sonicStore';

/**
 * Maps Rust bot's execution_monitor message to frontend pipeline stats + bot status.
 *
 * Rust bot sends:
 * {
 *   "chains": { "sonic": { chain stats... } },
 *   "wallet": { address, balance_s, balance_ws, contract, contract_balance_s, started_at },
 *   "timestamp": "..."
 * }
 */
function parseExecutionMonitor(data: unknown): {
  pipeline: SonicPipelineStats;
  bot: SonicBotStatus;
  events: SonicRecentEvent[];
} | null {
  if (!data || typeof data !== 'object') return null;
  const obj = data as Record<string, unknown>;

  // Extract chain stats
  const chains = obj.chains as Record<string, unknown> | undefined;
  if (!chains) return null;
  const sonic = chains.sonic as Record<string, unknown> | undefined;
  if (!sonic) return null;

  const timing = (sonic.timing || {}) as Record<string, number>;
  const mempool = (sonic.mempool || {}) as Record<string, number>;
  const blacklist = (sonic.blacklist || {}) as Record<string, number>;

  const pipeline: SonicPipelineStats = {
    blockNum: Number(sonic.block_num ?? 0),
    enabled: Boolean(sonic.enabled),
    totalScans: Number(sonic.total_scans ?? 0),
    scanDurationMs: Number(sonic.scan_duration_ms ?? 0),
    routesTotal: Number(sonic.routes_total ?? 0),
    poolsActive: Number(sonic.pools_active ?? 0),
    poolsTotal: Number(sonic.pools_total ?? 0),
    totalOppsFound: Number(sonic.total_opps_found ?? 0),
    totalExecuted: Number(sonic.total_executed ?? 0),
    totalReverts: Number(sonic.total_reverts ?? 0),
    totalProfit: String(sonic.total_profit ?? '0'),
    scanMs: Number(timing.scan_ms ?? 0),
    routeMs: Number(timing.route_ms ?? 0),
    simMs: Number(timing.sim_ms ?? 0),
    execMs: Number(timing.exec_ms ?? 0),
    mempoolPending: Number(mempool.total_pending ?? 0),
    mempoolMatched: Number(mempool.total_matched ?? 0),
    mempoolScanned: Number(mempool.total_scanned ?? 0),
    blacklistTemp: Number(blacklist.temp_count ?? 0),
    blacklistPerm: Number(blacklist.perm_count ?? 0),
  };

  // Extract wallet info
  const wallet = (obj.wallet || {}) as Record<string, unknown>;

  // Parse contract token balances
  const rawTokens = (wallet.contract_tokens || []) as { symbol: string; balance: string }[];
  const contractTokens = rawTokens.map((t) => ({
    symbol: String(t.symbol ?? ''),
    balance: String(t.balance ?? '0'),
  }));

  const bot: SonicBotStatus = {
    running: Boolean(sonic.enabled),
    paused: !Boolean(sonic.enabled),
    wallet: String(wallet.address ?? ''),
    contract: String(wallet.contract ?? ''),
    balanceS: String(wallet.balance_s ?? '0'),
    balanceWS: String(wallet.balance_ws ?? '0'),
    contractBalanceS: String(wallet.contract_balance_s ?? '0'),
    contractTokens,
    poolCount: Number(sonic.pools_total ?? 0),
    tokenCount: 0,
    routeCount: Number(sonic.routes_total ?? 0),
    version: '0.1.0',
    startedAt: Number(wallet.started_at ?? 0),
  };

  // Extract recent events
  const rawEvents = (sonic.recent_events || []) as Record<string, unknown>[];
  const events: SonicRecentEvent[] = rawEvents.map((e) => ({
    kind: String(e.kind ?? e.type ?? ''),
    route: e.route != null ? String(e.route) : undefined,
    profit_usd: e.profit_usd != null ? String(e.profit_usd) : undefined,
    reason: e.reason != null ? String(e.reason) : undefined,
    tx_hash: e.tx_hash != null ? String(e.tx_hash) : undefined,
    block: e.block != null ? Number(e.block) : undefined,
    time: String(e.time ?? e.timestamp ?? ''),
  }));

  return { pipeline, bot, events };
}

/**
 * Maps Rust bot's opportunity message to frontend SonicOpportunity.
 */
function parseOpportunity(data: unknown): SonicOpportunity | null {
  if (!data || typeof data !== 'object') return null;
  const obj = data as Record<string, unknown>;
  return {
    id: String(obj.id ?? ''),
    route: String(obj.route ?? ''),
    flashToken: String(obj.flash_token ?? ''),
    flashAmount: String(obj.flash_amount ?? '0'),
    profitUsd: String(obj.profit_usd ?? '0'),
    gasCostUsd: String(obj.gas_cost_usd ?? '0'),
    netProfitUsd: String(obj.net_profit_usd ?? '0'),
    blockNumber: Number(obj.block_number ?? 0),
    timestamp: Date.now(),
    status: 'found',
  };
}

/**
 * Maps Rust bot's onchain_eval message to opportunity update.
 */
function parseOnchainEval(data: unknown): {
  route: string;
  update: Partial<SonicOpportunity>;
} | null {
  if (!data || typeof data !== 'object') return null;
  const obj = data as Record<string, unknown>;
  const status = String(obj.status ?? '');
  return {
    route: String(obj.route ?? ''),
    update: {
      status: status as SonicOpportunity['status'],
      reason: obj.reason != null ? String(obj.reason) : undefined,
      simProfitUsd: obj.simProfitUsd != null ? String(obj.simProfitUsd) : undefined,
      gasCostUsd: obj.gasCostUsd != null ? String(obj.gasCostUsd) : undefined,
      netProfitUsd: obj.netProfitUsd != null ? String(obj.netProfitUsd) : undefined,
      flashSource: obj.flashSource != null ? String(obj.flashSource) : undefined,
      pipeline: obj.pipeline != null ? String(obj.pipeline) : undefined,
      simDurationMs: obj.simDurationMs != null ? Number(obj.simDurationMs) : undefined,
    },
  };
}

/**
 * Maps Rust bot's chain_event message to frontend SonicChainEvent.
 */
function parseChainEvent(data: unknown): SonicChainEvent | null {
  if (!data || typeof data !== 'object') return null;
  const obj = data as Record<string, unknown>;
  const event = String(obj.event ?? '');
  if (!event) return null;
  return {
    id: `${obj.block ?? 0}-${obj.pool ?? ''}-${event}-${Date.now()}`,
    event,
    pool: String(obj.pool ?? ''),
    poolIndex: obj.pool_index != null ? Number(obj.pool_index) : undefined,
    block: Number(obj.block ?? 0),
    timestamp: Date.now(),
    reserve0: obj.reserve0 != null ? String(obj.reserve0) : undefined,
    reserve1: obj.reserve1 != null ? String(obj.reserve1) : undefined,
    sqrtPriceX96: obj.sqrtPriceX96 != null ? String(obj.sqrtPriceX96) : undefined,
    liquidity: obj.liquidity != null ? String(obj.liquidity) : undefined,
    tick: obj.tick != null ? Number(obj.tick) : undefined,
    amount: obj.amount != null ? String(obj.amount) : undefined,
    amountUsd: obj.amount_usd != null ? String(obj.amount_usd) : undefined,
  };
}

/**
 * Maps Rust bot's trade_update message OR on-chain trade to frontend SonicExecution.
 * Supports both WebSocket trade_update format and /api/trades on-chain format.
 */
function parseTradeUpdate(data: unknown): SonicExecution | null {
  if (!data || typeof data !== 'object') return null;
  const obj = data as Record<string, unknown>;
  // Skip "sent" status — wait for confirmed/reverted
  const status = String(obj.status ?? 'pending');
  if (status === 'sent') return null;

  // On-chain format has `timestamp` as unix seconds, `gas_cost_s` as native gas cost
  // WebSocket format has `actual_profit_usd`, `gas_cost_usd`
  const isOnchain = obj.gas_cost_s != null;

  return {
    id: String(obj.tx_hash ?? obj.id ?? ''),
    txHash: String(obj.tx_hash ?? ''),
    route: String(obj.route ?? ''),
    profitUsd: String(obj.actual_profit_usd ?? obj.profit_usd ?? '0'),
    gasCostUsd: isOnchain ? String(obj.gas_cost_s ?? '0') : String(obj.gas_cost_usd ?? '0'),
    netProfitUsd: String(obj.actual_profit_usd ?? obj.net_profit_usd ?? '0'),
    status: status as SonicExecution['status'],
    blockNumber: Number(obj.block_number ?? 0),
    timestamp: isOnchain
      ? Number(obj.timestamp ?? 0) * 1000  // unix seconds → milliseconds
      : Date.now(),
    error: obj.error != null && String(obj.error) !== '' ? String(obj.error) : undefined,
  };
}

/**
 * Hook that manages the Sonic WebSocket connection.
 * Connects on mount, disconnects on unmount.
 * Only used on the Sonic page.
 */
export function useSonicWebSocket() {
  const setWsConnectedRef = useRef(useSonicStore.getState().setWsConnected);
  const setPipelineStatsRef = useRef(useSonicStore.getState().setPipelineStats);
  const setBotStatusRef = useRef(useSonicStore.getState().setBotStatus);
  const addOpportunityRef = useRef(useSonicStore.getState().addOpportunity);
  const updateOpportunityRef = useRef(useSonicStore.getState().updateOpportunity);
  const addExecutionRef = useRef(useSonicStore.getState().addExecution);
  const setRecentEventsRef = useRef(useSonicStore.getState().setRecentEvents);
  const addChainEventRef = useRef(useSonicStore.getState().addChainEvent);

  useEffect(() => {
    return useSonicStore.subscribe((state) => {
      setWsConnectedRef.current = state.setWsConnected;
      setPipelineStatsRef.current = state.setPipelineStats;
      setBotStatusRef.current = state.setBotStatus;
      addOpportunityRef.current = state.addOpportunity;
      updateOpportunityRef.current = state.updateOpportunity;
      addExecutionRef.current = state.addExecution;
      setRecentEventsRef.current = state.setRecentEvents;
      addChainEventRef.current = state.addChainEvent;
    });
  }, []);

  // Fetch historical data on mount (persists across page reloads)
  useEffect(() => {
    const sonicApiBase = config.sonicWsUrl.replace('/ws', '').replace('ws://', 'http://').replace('wss://', 'https://');

    // Fetch trade history from on-chain data (blockchain transactions)
    fetch(`${sonicApiBase}/api/trades?limit=100`)
      .then((r) => r.json())
      .then((data: { trades?: unknown[]; summary?: { total: number; confirmed: number; reverted: number } }) => {
        if (data.trades && Array.isArray(data.trades)) {
          for (const raw of data.trades) {
            const exec = parseTradeUpdate(raw);
            if (exec) {
              addExecutionRef.current(exec);
            }
          }
        }
        // Store summary in pipeline stats if we have it
        if (data.summary) {
          const currentStats = useSonicStore.getState().pipelineStats;
          if (currentStats) {
            setPipelineStatsRef.current({
              ...currentStats,
              totalExecuted: data.summary.confirmed + data.summary.reverted,
              totalReverts: data.summary.reverted,
            });
          }
        }
      })
      .catch(() => { /* Sonic API not available */ });

    // Fetch current stats
    fetch(`${sonicApiBase}/api/stats`)
      .then((r) => r.json())
      .then((data: Record<string, unknown>) => {
        if (data.chain === 'sonic') {
          setPipelineStatsRef.current({
            blockNum: Number(data.block ?? 0),
            enabled: true,
            totalScans: Number(data.total_scans ?? 0),
            scanDurationMs: Number(data.scan_duration_ms ?? 0),
            routesTotal: Number(data.routes_precomputed ?? 0),
            poolsActive: 0,
            poolsTotal: Number(data.pools_monitored ?? 0),
            totalOppsFound: Number(data.total_opps ?? 0),
            totalExecuted: Number(data.total_executed ?? 0),
            totalReverts: Number(data.total_reverts ?? 0),
            totalProfit: String(data.total_profit_usd ?? '0'),
            scanMs: Number(data.scan_duration_ms ?? 0),
            routeMs: 0,
            simMs: 0,
            execMs: 0,
            mempoolPending: Number(data.mempool_txs_seen ?? 0),
            mempoolMatched: 0,
            mempoolScanned: Number(data.mempool_triggers ?? 0),
            blacklistTemp: 0,
            blacklistPerm: 0,
          });
        }
      })
      .catch(() => { /* Sonic API not available */ });
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    const unsubscribers = [
      sonicWsClient.onConnect(() => {
        setWsConnectedRef.current(true);
      }),
      sonicWsClient.onDisconnect(() => {
        setWsConnectedRef.current(false);
      }),

      // execution_monitor → pipeline stats + bot status + recent events
      sonicWsClient.subscribe('execution_monitor', (data) => {
        const parsed = parseExecutionMonitor(data);
        if (parsed) {
          setPipelineStatsRef.current(parsed.pipeline);
          setBotStatusRef.current(parsed.bot);
          if (parsed.events.length > 0) {
            setRecentEventsRef.current(parsed.events);
          }
        }
      }),

      // opportunity → new opportunity detected
      sonicWsClient.subscribe('opportunity', (data) => {
        const opp = parseOpportunity(data);
        if (opp) {
          addOpportunityRef.current(opp);
        }
      }),

      // onchain_eval → update existing opportunity status
      sonicWsClient.subscribe('onchain_eval', (data) => {
        const eval_ = parseOnchainEval(data);
        if (eval_) {
          updateOpportunityRef.current(eval_.route, eval_.update);
        }
      }),

      // trade_update → execution result
      sonicWsClient.subscribe('trade_update', (data) => {
        const exec = parseTradeUpdate(data);
        if (exec) {
          addExecutionRef.current(exec);
        }
      }),

      // chain_event → on-chain events (Sync, V3Swap, Mint, Burn, wS_Deposit, wS_Withdrawal)
      sonicWsClient.subscribe('chain_event', (data) => {
        const event = parseChainEvent(data);
        if (event) {
          addChainEventRef.current(event);
        }
      }),
    ];

    sonicWsClient.connect();

    return () => {
      unsubscribers.forEach((unsub) => unsub());
      sonicWsClient.disconnect();
    };
  }, []);

  return {
    isConnected: sonicWsClient.isConnected,
    connectionState: sonicWsClient.connectionState,
    reconnectAttempts: sonicWsClient.reconnectAttemptsCount,
    forceReconnect: () => sonicWsClient.forceReconnect(),
  };
}
