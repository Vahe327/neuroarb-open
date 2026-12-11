import type { Chain, Trade, SystemStatus, Opportunity, BrainStatus } from './models';

export type WSMessageType =
  | 'price_update'
  | 'balance_update'
  | 'opportunity'
  | 'trade_update'
  | 'system_status'
  | 'scanner_status'
  | 'brain_status'
  | 'brain_ml_stats'
  | 'execution_loop_stats'
  | 'alert'
  | 'pong'
  | 'subscribed'
  | 'log_entry'
  | 'log_entry_batch'
  | 'logs_subscribed'
  | 'execution_monitor'
  | 'liquidation_stats'
  | 'liquidation_detected'
  | 'liquidation_opportunity'
  | 'liquidation_result'
  | 'liquidation_withdrawal'
  | 'liquidation_borrowers'
  | 'onchain_eval';

export interface WSMessage<T = unknown> {
  type: WSMessageType;
  data: T;
  time?: string;  // backend sends "time" not "timestamp"
}

export interface PriceUpdate {
  chain: Chain;
  pair: string;
  dex: string;
  price: string;
  change24h: string;
}

export interface BalanceUpdate {
  chain: Chain;
  token: string;
  balance: string;
  balanceUsd: string;
}

// Backend sends ExecutionResult directly (not wrapped in {trade: ...})
// We keep this type for cases where the frontend wraps it
export interface TradeUpdate {
  trade: Trade;
}

// Backend sends status directly (not wrapped in {status: ...})
export interface SystemStatusUpdate {
  status: SystemStatus;
}

// Backend sends wsOpportunityDTO directly
// Fields like spreadPercent, liquidityUsd come as numbers from Go float64 JSON
export interface WSOpportunityDTO {
  id: string;
  chain: Chain;
  type: string;
  tokens: string[];
  tokenAddresses: string[];
  dexes: string[];
  spreadPercent: number;
  liquidityUsd: number;
  estimatedProfitUsd: number;
  gasCostUsd: number;
  netProfitUsd: number;
  safetyScore: number;
  timestamp: string;
  expiresAt: string;
  tradeAmountUsd: number;
  path: WSTradeLegDTO[];
  liquidityImpact?: string;
  estimatedProfitPct?: string;
}

export interface WSTradeLegDTO {
  index: number;
  dex: string;
  tokenIn: string;
  tokenOut: string;
  tokenInSymbol: string;
  tokenOutSymbol: string;
  price: string;
  poolFee: number;
  priceImpact?: string;
}

export interface OpportunityUpdate {
  opportunity: Opportunity;
}

export interface AlertMessage {
  level: 'info' | 'warning' | 'error';
  title: string;
  message: string;
}

// Brain status WS update (sent directly, not wrapped)
export interface BrainStatusUpdate {
  brainStatus: BrainStatus;
}

// Structured log entry from backend
export interface LogEntry {
  timestamp: string;
  level: 'debug' | 'info' | 'warn' | 'error';
  message: string;
  caller: string;
  fields: Record<string, unknown>;
}
