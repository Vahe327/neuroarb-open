import { useEffect, useCallback, useRef } from 'react';
import Decimal from 'decimal.js';
import { wsClient } from '@/lib/websocket/client';
import { useAuthStore } from '@/store/authStore';
import { usePriceStore } from '@/store/priceStore';
import { useBalanceStore } from '@/store/balanceStore';
import { useOpportunityStore } from '@/store/opportunityStore';
import { useNotificationStore } from '@/store/notificationStore';
import { useAppStore } from '@/store/appStore';
import { useBrainStore } from '@/store/brainStore';
import { useTradeStore } from '@/store/tradeStore';
import { useMonitorStore } from '@/store/monitorStore';
import { useLiquidationStore } from '@/store/liquidationStore';
import { useOnchainEvalStore } from '@/store/onchainEvalStore';
import type {
  PriceUpdate,
  BalanceUpdate,
  Opportunity,
  AlertMessage,
  SystemStatus,
  ScannerStatus,
  BrainStatus,
  BrainMLStats,
  ExecutionLoopStats,
  ExecutionMonitorData,
  WSOpportunityDTO,
  Trade,
  ExecutionLeg,
  OnchainEvalEvent,
  LiquidationStats,
  LiquidationDetectedDTO,
  LiquidationOpportunityDTO,
  LiquidationResultDTO,
  LiquidationWithdrawalDTO,
  BorrowerSnapshotDTO,
} from '@/types';

function normalizeWSOpportunity(dto: WSOpportunityDTO): Opportunity {
  return {
    id: dto.id,
    chain: dto.chain,
    type: dto.type as Opportunity['type'],
    tokens: dto.tokens,
    tokenAddresses: dto.tokenAddresses,
    dexes: dto.dexes,
    path: dto.path?.map((leg) => ({
      index: leg.index,
      dex: leg.dex,
      tokenIn: leg.tokenIn,
      tokenOut: leg.tokenOut,
      tokenInSymbol: leg.tokenInSymbol,
      tokenOutSymbol: leg.tokenOutSymbol,
      price: leg.price,
      poolFee: leg.poolFee,
      priceImpact: leg.priceImpact,
    })),
    spreadPercent: String(dto.spreadPercent),
    liquidityUsd: String(dto.liquidityUsd),
    estimatedProfitUsd: String(dto.estimatedProfitUsd),
    gasCostUsd: String(dto.gasCostUsd),
    netProfitUsd: String(dto.netProfitUsd),
    safetyScore: dto.safetyScore,
    timestamp: dto.timestamp,
    expiresAt: dto.expiresAt,
    tradeAmountUsd: dto.tradeAmountUsd ? String(dto.tradeAmountUsd) : undefined,
    liquidityImpact: dto.liquidityImpact,
    estimatedProfitPct: dto.estimatedProfitPct,
  };
}

/**
 * Checks if data looks like a wrapped object { status: ... } or the status itself.
 * Backend sends system_status data directly (not wrapped), but we handle both
 * for forward compatibility.
 */
function extractSystemStatus(data: unknown): SystemStatus | null {
  if (!data || typeof data !== 'object') return null;
  const obj = data as Record<string, unknown>;

  // Backend sends status directly with 'running', 'paused', etc.
  if ('running' in obj || 'isRunning' in obj || 'paused' in obj) {
    return data as SystemStatus;
  }

  // Handle wrapped format { status: {...} } for forward compatibility
  if ('status' in obj && typeof obj.status === 'object' && obj.status !== null) {
    return obj.status as SystemStatus;
  }

  return null;
}

/**
 * Normalizes execution legs from backend (snake_case) to frontend (camelCase).
 * Handles both formats for forward compatibility.
 */
function normalizeLegs(rawLegs: unknown): ExecutionLeg[] | undefined {
  if (!Array.isArray(rawLegs) || rawLegs.length === 0) return undefined;
  return rawLegs.map((leg: Record<string, unknown>) => ({
    index: Number(leg.index ?? 0),
    dex: String(leg.dex ?? ''),
    pool: leg.pool != null ? String(leg.pool) : undefined,
    tokenIn: String(leg.token_in ?? leg.tokenIn ?? ''),
    tokenOut: String(leg.token_out ?? leg.tokenOut ?? ''),
    amountIn: leg.amount_in != null || leg.amountIn != null
      ? String(leg.amount_in ?? leg.amountIn ?? '0')
      : undefined,
    amountOut: leg.amount_out != null || leg.amountOut != null
      ? String(leg.amount_out ?? leg.amountOut ?? '0')
      : undefined,
    slippage: leg.slippage != null ? String(leg.slippage) : undefined,
    gasUsed: leg.gas_used != null || leg.gasUsed != null
      ? Number(leg.gas_used ?? leg.gasUsed ?? 0)
      : undefined,
    txHash: leg.tx_hash != null || leg.txHash != null
      ? String(leg.tx_hash ?? leg.txHash ?? '')
      : undefined,
    status: String(leg.status ?? 'unknown'),
    error: leg.error != null ? String(leg.error) : undefined,
  }));
}

function normalizeTradeUpdate(data: Record<string, unknown>): Trade {
  // If data already has camelCase fields (e.g. txHash), it's already normalized
  const isAlreadyCamelCase = 'txHash' in data && 'profitUsd' in data;
  if (isAlreadyCamelCase) {
    return data as unknown as Trade;
  }

  // Extract nested opportunity data if present
  const opp = (data.opportunity ?? {}) as Record<string, unknown>;

  // Map snake_case ExecutionResult to camelCase Trade
  return {
    id: String(data.id ?? ''),
    chain: (data.chain ?? opp.chain ?? 'unknown') as Trade['chain'],
    type: (data.type ?? opp.type ?? 'direct') as Trade['type'],
    tokens: (data.tokens ?? opp.tokens ?? []) as string[],
    tokenAddresses: (data.token_addresses ?? opp.token_addresses) as string[] | undefined,
    dexes: (data.dexes ?? opp.dexes ?? []) as string[],
    amountIn: String(data.amount_in ?? data.amountIn ?? '0'),
    amountOut: String(data.amount_out ?? data.amountOut ?? '0'),
    expectedOut: String(data.expected_out ?? data.expectedOut ?? '0'),
    profitUsd: String(data.actual_profit_usd ?? data.profitUsd ?? data.profit_usd ?? '0'),
    gasCostUsd: String(data.gas_cost_usd ?? data.gasCostUsd ?? '0'),
    slippage: String(data.actual_slippage ?? data.slippage ?? '0'),
    status: (data.status ?? 'pending') as Trade['status'],
    txHash: String(data.tx_hash ?? data.txHash ?? ''),
    timestamp: String(data.timestamp ?? data.executed_at ?? new Date().toISOString()),
    // execution_time is in nanoseconds from Go, convert to milliseconds
    executionTimeMs: (() => {
      const execTime = data.execution_time ?? data.executionTimeMs ?? data.execution_time_ms ?? 0;
      const ms = Number(execTime);
      // If value is > 1_000_000, it's likely nanoseconds from Go's time.Duration
      return ms > 1_000_000 ? Math.round(ms / 1_000_000) : ms;
    })(),
    aiConfidence: Number(data.ai_confidence ?? data.aiConfidence ?? 0),
    aiRiskScore: Number(data.ai_risk_score ?? data.aiRiskScore ?? 0),
    errorMessage: data.error_message != null ? String(data.error_message) : (data.errorMessage as string | undefined),
    // Execution tracking fields
    executionMode: (data.execution_mode ?? data.executionMode ?? undefined) as Trade['executionMode'],
    contractAddress: data.contract_address != null || data.contractAddress != null
      ? String(data.contract_address ?? data.contractAddress ?? '')
      : undefined,
    flashLoanSource: (data.flash_loan_source ?? data.flashLoanSource ?? undefined) as Trade['flashLoanSource'],
    gasPrice: data.gas_price != null || data.gasPrice != null
      ? String(data.gas_price ?? data.gasPrice ?? '0')
      : undefined,
    blockNumber: data.block_number != null || data.blockNumber != null
      ? Number(data.block_number ?? data.blockNumber ?? 0)
      : undefined,
    legs: normalizeLegs(data.legs),
    strategyType: (data.strategy_type ?? data.strategyType ?? undefined) as Trade['strategyType'],
    txHashes: (data.tx_hashes ?? data.txHashes ?? undefined) as string[] | undefined,
  };
}

/**
 * Extracts trade data from WS message.
 * Backend sends ExecutionResult directly, but we handle wrapped format too.
 */
function extractTrade(data: unknown): Trade | null {
  if (!data || typeof data !== 'object') return null;
  const obj = data as Record<string, unknown>;

  // Wrapped format { trade: {...} }
  if ('trade' in obj && typeof obj.trade === 'object' && obj.trade !== null) {
    return normalizeTradeUpdate(obj.trade as Record<string, unknown>);
  }

  // Direct format (ExecutionResult has 'id', 'status', 'tx_hash'/'txHash' etc.)
  if ('id' in obj && 'status' in obj) {
    return normalizeTradeUpdate(obj);
  }

  return null;
}

/**
 * Extracts opportunity data from WS message.
 * Backend sends wsOpportunityDTO directly (with number fields).
 */
function extractOpportunity(data: unknown): Opportunity | null {
  if (!data || typeof data !== 'object') return null;
  const obj = data as Record<string, unknown>;

  // Wrapped format { opportunity: {...} }
  if ('opportunity' in obj && typeof obj.opportunity === 'object' && obj.opportunity !== null) {
    const inner = obj.opportunity as Record<string, unknown>;
    // Check if it needs normalization (number fields)
    if (typeof inner.spreadPercent === 'number') {
      return normalizeWSOpportunity(inner as unknown as WSOpportunityDTO);
    }
    return inner as unknown as Opportunity;
  }

  // Direct format (wsOpportunityDTO has 'id', 'chain', 'dexes', etc.)
  if ('id' in obj && 'chain' in obj && 'dexes' in obj) {
    // Check if fields are numbers (WS DTO) vs strings (already normalized)
    if (typeof obj.spreadPercent === 'number') {
      return normalizeWSOpportunity(obj as unknown as WSOpportunityDTO);
    }
    return obj as unknown as Opportunity;
  }

  return null;
}

export function useWebSocket() {
  const { token, isAuthenticated } = useAuthStore();

  // Use refs for store functions to avoid stale closures in WS callbacks.
  // Initialize from store, then keep synced via useEffect.
  const updatePriceRef = useRef(usePriceStore.getState().updatePrice);
  const updateBalanceRef = useRef(useBalanceStore.getState().updateBalance);
  const addOpportunityRef = useRef(useOpportunityStore.getState().addOpportunity);
  const addNotificationRef = useRef(useNotificationStore.getState().addNotification);
  const setSystemStatusRef = useRef(useAppStore.getState().setSystemStatus);
  const setScannerStatusRef = useRef(useAppStore.getState().setScannerStatus);
  const setWsConnectedRef = useRef(useAppStore.getState().setWsConnected);
  const setBrainStatusRef = useRef(useBrainStore.getState().setBrainStatus);
  const setMLStatsRef = useRef(useBrainStore.getState().setMLStats);
  const addLiveTradeRef = useRef(useTradeStore.getState().addLiveTrade);
  const setExecLoopStatsRef = useRef(useTradeStore.getState().setExecutionLoopStats);
  const setMonitorDataRef = useRef(useMonitorStore.getState().setMonitorData);
  const setLiqStatsRef = useRef(useLiquidationStore.getState().setStats);
  const addLiqDetectedRef = useRef(useLiquidationStore.getState().addDetected);
  const addLiqOppRef = useRef(useLiquidationStore.getState().addOpportunity);
  const addLiqResultRef = useRef(useLiquidationStore.getState().addResult);
  const addLiqWithdrawalRef = useRef(useLiquidationStore.getState().addWithdrawal);
  const setBorrowerSnapRef = useRef(useLiquidationStore.getState().setBorrowerSnapshot);
  const addOnchainEvalRef = useRef(useOnchainEvalStore.getState().addEval);

  // Keep refs synced with latest store function references
  useEffect(() => {
    return usePriceStore.subscribe((state) => { updatePriceRef.current = state.updatePrice; });
  }, []);
  useEffect(() => {
    return useBalanceStore.subscribe((state) => { updateBalanceRef.current = state.updateBalance; });
  }, []);
  useEffect(() => {
    return useOpportunityStore.subscribe((state) => { addOpportunityRef.current = state.addOpportunity; });
  }, []);
  useEffect(() => {
    return useNotificationStore.subscribe((state) => { addNotificationRef.current = state.addNotification; });
  }, []);
  useEffect(() => {
    return useAppStore.subscribe((state) => {
      setSystemStatusRef.current = state.setSystemStatus;
      setScannerStatusRef.current = state.setScannerStatus;
      setWsConnectedRef.current = state.setWsConnected;
    });
  }, []);
  useEffect(() => {
    return useBrainStore.subscribe((state) => {
      setBrainStatusRef.current = state.setBrainStatus;
      setMLStatsRef.current = state.setMLStats;
    });
  }, []);
  useEffect(() => {
    return useTradeStore.subscribe((state) => {
      addLiveTradeRef.current = state.addLiveTrade;
      setExecLoopStatsRef.current = state.setExecutionLoopStats;
    });
  }, []);
  useEffect(() => {
    return useMonitorStore.subscribe((state) => {
      setMonitorDataRef.current = state.setMonitorData;
    });
  }, []);
  useEffect(() => {
    return useLiquidationStore.subscribe((state) => {
      setLiqStatsRef.current = state.setStats;
      addLiqDetectedRef.current = state.addDetected;
      addLiqOppRef.current = state.addOpportunity;
      addLiqResultRef.current = state.addResult;
      addLiqWithdrawalRef.current = state.addWithdrawal;
      setBorrowerSnapRef.current = state.setBorrowerSnapshot;
    });
  }, []);
  useEffect(() => {
    return useOnchainEvalStore.subscribe((state) => {
      addOnchainEvalRef.current = state.addEval;
    });
  }, []);

  const currentToken = useRef<string | null>(null);

  // Register token refresher once so WS client can get fresh tokens on reconnect
  useEffect(() => {
    wsClient.setTokenRefresher(async () => {
      const authState = useAuthStore.getState();
      const success = await authState.refreshAccessToken();
      if (success) {
        return useAuthStore.getState().token;
      }
      return null;
    });
  }, []);

  // Effect for connection management
  useEffect(() => {
    if (!isAuthenticated || !token) {
      if (currentToken.current) {
        wsClient.disconnect();
        currentToken.current = null;
      }
      return;
    }

    // Always keep the WS client's token in sync
    wsClient.updateToken(token);

    // Connect if token changed OR if WS is not connected (e.g. after backend restart)
    if (currentToken.current !== token || !wsClient.isConnected) {
      currentToken.current = token;
      wsClient.connect(token);
    }

    // Cleanup only on unmount or logout
    return () => {
      // Don't disconnect on every re-render, only on actual unmount/logout
    };
  }, [isAuthenticated, token]);

  // Separate effect for subscriptions - runs once on mount
  // Empty deps array to prevent memory leaks from re-subscribing
  useEffect(() => {
    const unsubscribers = [
      wsClient.onConnect(() => {
        setWsConnectedRef.current(true);
      }),
      wsClient.onDisconnect(() => {
        setWsConnectedRef.current(false);
      }),
      wsClient.subscribe('price_update', (data) => {
        updatePriceRef.current(data as PriceUpdate);
      }),
      wsClient.subscribe('balance_update', (data) => {
        updateBalanceRef.current(data as BalanceUpdate);
      }),
      wsClient.subscribe('opportunity', (data) => {
        // Backend sends wsOpportunityDTO directly with number fields.
        // Normalize to frontend Opportunity type with string fields.
        const opp = extractOpportunity(data);
        if (opp) {
          addOpportunityRef.current(opp);
        }
      }),
      wsClient.subscribe('trade_update', (data) => {
        // Backend sends ExecutionResult directly, NOT wrapped in {trade: ...}
        const trade = extractTrade(data);
        if (trade) {
          // Store trade in live trade store for real-time dashboard
          addLiveTradeRef.current(trade);

          const profitFormatted = new Decimal(trade.profitUsd || '0').toFixed(2);
          const tokens = trade.tokens || [];
          const chain = trade.chain || 'unknown';
          addNotificationRef.current({
            type: trade.status === 'success' ? 'success' : 'error',
            title: trade.status === 'success' ? 'Trade Executed' : 'Trade Failed',
            message: `${tokens.join(' -> ')} on ${chain.toUpperCase()}${
              trade.status === 'success' ? ` +$${profitFormatted}` : ''
            }${trade.errorMessage ? `: ${trade.errorMessage}` : ''}`,
          });
        }
      }),
      wsClient.subscribe('execution_loop_stats', (data) => {
        if (data && typeof data === 'object') {
          setExecLoopStatsRef.current(data as ExecutionLoopStats);
        }
      }),
      wsClient.subscribe('system_status', (data) => {
        // Backend sends status directly, NOT wrapped in {status: ...}
        const status = extractSystemStatus(data);
        if (status) {
          setSystemStatusRef.current(status);
        }
      }),
      wsClient.subscribe('alert', (data) => {
        const alert = data as AlertMessage;
        addNotificationRef.current({
          type: alert.level,
          title: alert.title,
          message: alert.message,
        });
      }),
      wsClient.subscribe('scanner_status', (data) => {
        setScannerStatusRef.current(data as ScannerStatus);
      }),
      wsClient.subscribe('brain_status', (data) => {
        // Brain status can be sent directly or wrapped
        if (data && typeof data === 'object') {
          const obj = data as Record<string, unknown>;
          if ('brainStatus' in obj && typeof obj.brainStatus === 'object') {
            setBrainStatusRef.current(obj.brainStatus as BrainStatus);
          } else if ('isRunning' in obj || 'maturityStage' in obj) {
            setBrainStatusRef.current(data as BrainStatus);
          }
        }
      }),
      wsClient.subscribe('brain_ml_stats', (data) => {
        // Brain ML stats from Python neural network service
        if (data && typeof data === 'object') {
          const obj = data as Record<string, unknown>;
          // Accept if it has ML-specific fields
          if ('totalTrainingSamples' in obj || 'models' in obj || 'clientConnected' in obj) {
            setMLStatsRef.current(data as BrainMLStats);
          }
        }
      }),
      wsClient.subscribe('execution_monitor', (data) => {
        if (data && typeof data === 'object') {
          setMonitorDataRef.current(data as ExecutionMonitorData);
        }
      }),
      // Liquidation dashboard subscriptions
      wsClient.subscribe('liquidation_detected', (data) => {
        if (data && typeof data === 'object') {
          addLiqDetectedRef.current(data as LiquidationDetectedDTO);
        }
      }),
      wsClient.subscribe('liquidation_stats', (data) => {
        if (data && typeof data === 'object') {
          setLiqStatsRef.current(data as LiquidationStats);
        }
      }),
      wsClient.subscribe('liquidation_opportunity', (data) => {
        if (data && typeof data === 'object') {
          addLiqOppRef.current(data as LiquidationOpportunityDTO);
        }
      }),
      wsClient.subscribe('liquidation_result', (data) => {
        if (data && typeof data === 'object') {
          addLiqResultRef.current(data as LiquidationResultDTO);
        }
      }),
      wsClient.subscribe('liquidation_withdrawal', (data) => {
        if (data && typeof data === 'object') {
          addLiqWithdrawalRef.current(data as LiquidationWithdrawalDTO);
        }
      }),
      // Borrower positions snapshot (every 10s)
      wsClient.subscribe('liquidation_borrowers', (data) => {
        if (data && typeof data === 'object') {
          setBorrowerSnapRef.current(data as BorrowerSnapshotDTO);
        }
      }),
      // On-chain evaluation events (sim_pass, sim_fail, exec_revert, etc.)
      wsClient.subscribe('onchain_eval', (data) => {
        if (data && typeof data === 'object') {
          addOnchainEvalRef.current(data as OnchainEvalEvent);
        }
      }),
    ];

    // Cleanup subscriptions on unmount
    return () => {
      unsubscribers.forEach((unsub) => unsub());
      wsClient.disconnect();
      currentToken.current = null;
    };
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const sendMessage = useCallback((type: string, data: unknown) => {
    wsClient.send(type, data);
  }, []);

  const forceReconnect = useCallback(() => {
    wsClient.forceReconnect();
  }, []);

  return {
    isConnected: wsClient.isConnected,
    connectionState: wsClient.connectionState,
    reconnectAttempts: wsClient.reconnectAttemptsCount,
    sendMessage,
    forceReconnect,
  };
}
