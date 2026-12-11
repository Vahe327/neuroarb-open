export type Chain =
  // Non-EVM
  | 'ton' | 'solana'
  // Tier 1 — Major L1
  | 'ethereum' | 'bsc' | 'polygon' | 'avalanche' | 'fantom' | 'sonic'
  | 'gnosis' | 'celo' | 'flare' | 'kaia'
  // Tier 2 — Optimistic Rollups
  | 'arbitrum' | 'arbitrum_nova' | 'optimism' | 'base' | 'blast' | 'mantle'
  // Tier 3 — OP Stack
  | 'mode' | 'zora' | 'worldchain' | 'fraxtal' | 'ink' | 'lisk'
  | 'soneium' | 'unichain' | 'cyber' | 'redstone'
  // Tier 4 — ZK Rollups
  | 'zksync' | 'linea' | 'scroll' | 'polygon_zkevm' | 'abstract'
  | 'immutable_zkevm' | 'morph'
  // Tier 5 — Other L2/L3
  | 'gravity' | 'hemi' | 'xai' | 'b3' | 'sei' | 'peaq';
export type TradeStatus = 'pending' | 'success' | 'failed' | 'reverted';
export type OpportunityType = 'direct' | 'triangular' | 'multi_hop';
export type DecisionAction = 'EXECUTE' | 'SKIP' | 'WAIT';
export type TradingMode = 'auto' | 'alert' | 'dry_run';
export type AIMode = 'conservative' | 'moderate' | 'aggressive';

export interface TokenBalance {
  token: string;
  symbol: string;
  balance: string;
  balanceUsd: string; // Backend sends decimal.Decimal as string
  decimals: number;
  price: string; // Backend sends decimal.Decimal as string
  change24h: string; // Backend sends decimal.Decimal as string
}

export interface ChainBalance {
  chain: Chain;
  walletAddress: string; // Real wallet address for explorer links
  totalUsd: string; // Backend sends decimal.Decimal as string
  tokens: TokenBalance[];
  gasBalance: string;
  gasBalanceUsd: string; // Backend sends decimal.Decimal as string
}

export type ExecutionMode = 'direct' | 'contract' | 'onchain';
export type FlashLoanSource =
  | 'balancer' | 'uniswap_v2' | 'uniswap_v3' | 'own_funds'
  | 'pancakeswap_v3' | 'pancakeswap_v2' | 'dodo_v2' | 'biswap' | 'thena' | 'aave_v3'
  | 'traderjoe_v2';
export type StrategyType = 'arbitrage' | 'backrun' | 'sandwich';

export interface Trade {
  id: string;
  chain: Chain;
  type: OpportunityType;
  tokens: string[];
  tokenAddresses?: string[];
  dexes: string[];
  amountIn: string;
  amountOut: string;
  expectedOut: string;
  profitUsd: string; // Backend sends decimal.Decimal as string
  gasCostUsd: string; // Backend sends decimal.Decimal as string
  slippage: string; // Backend sends decimal.Decimal as string
  status: TradeStatus;
  txHash: string;
  timestamp: string;
  executionTimeMs: number;
  aiConfidence: number;
  aiRiskScore: number;
  errorMessage?: string;
  // Execution tracking
  executionMode?: ExecutionMode;
  contractAddress?: string;
  flashLoanSource?: FlashLoanSource;
  gasPrice?: string;       // wei as string
  blockNumber?: number;
  legs?: ExecutionLeg[];
  // Strategy & multi-tx
  strategyType?: StrategyType;
  txHashes?: string[];     // For multi-tx strategies (sandwich: frontrun + backrun)
}

// Per-leg execution details for multi-hop swaps
export interface ExecutionLeg {
  index: number;
  dex: string;
  pool?: string;           // Pool contract address
  tokenIn: string;
  tokenOut: string;
  amountIn?: string;
  amountOut?: string;
  slippage?: string;
  gasUsed?: number;
  txHash?: string;
  status: string;
  error?: string;
}

export interface TradeLeg {
  index: number;
  dex: string;
  tokenIn: string;
  tokenOut: string;
  tokenInSymbol: string;
  tokenOutSymbol: string;
  price: string;
  poolFee: number;       // basis points
  priceImpact?: string;
}

export interface Opportunity {
  id: string;
  chain: Chain;
  type: OpportunityType;
  tokens: string[];
  tokenAddresses?: string[];
  dexes: string[];
  path?: TradeLeg[];
  spreadPercent: string; // Backend sends decimal.Decimal as string
  liquidityUsd: string; // Backend sends decimal.Decimal as string
  estimatedProfitUsd: string; // Backend sends decimal.Decimal as string
  estimatedProfitPct?: string;
  gasCostUsd: string; // Backend sends decimal.Decimal as string
  netProfitUsd: string; // Backend sends decimal.Decimal as string
  liquidityImpact?: string;
  safetyScore: number;
  timestamp: string;
  expiresAt: string;
  tradeAmountUsd?: string; // Optional - may not be sent by backend
  durationSec?: number;
  lastSeenAt?: string;
  closedAt?: string;
}

export interface DailyStats {
  date: string;
  chain: Chain;
  totalTrades: number;
  profitableTrades: number;
  totalVolumeUsd: string; // Backend sends decimal.Decimal as string
  grossProfitUsd: string; // Backend sends decimal.Decimal as string
  gasCostsUsd: string; // Backend sends decimal.Decimal as string
  netProfitUsd: string; // Backend sends decimal.Decimal as string
  winRate: string; // Backend sends decimal.Decimal as string
}

export interface PnLData {
  timestamp: string;
  equity: string; // Backend sends decimal.Decimal as string
  dailyPnl: string; // Backend sends decimal.Decimal as string
  cumulativePnl: string; // Backend sends decimal.Decimal as string
}

export interface BalanceHistoryPoint {
  timestamp: string;
  totalUsd: string; // Backend sends decimal.Decimal as string
}

export interface TokenStats {
  token: string;
  symbol: string;
  trades: number;
  volumeUsd: string; // Backend sends decimal.Decimal as string
  profitUsd: string; // Backend sends decimal.Decimal as string
  winRate: string; // Backend sends decimal.Decimal as string
}

export interface ChainStats {
  chain: Chain;
  trades: number;
  volumeUsd: string; // Backend sends decimal.Decimal as string
  profitUsd: string; // Backend sends decimal.Decimal as string
  winRate: string; // Backend sends decimal.Decimal as string
  avgExecutionTime: string; // Backend sends decimal.Decimal as string
}

export interface TradeStats {
  totalTrades: number;
  profitableTrades: number;
  totalVolumeUsd: string; // Backend sends decimal.Decimal as string
  grossProfitUsd: string; // Backend sends decimal.Decimal as string
  gasCostsUsd: string; // Backend sends decimal.Decimal as string
  netProfitUsd: string; // Backend sends decimal.Decimal as string
  winRate: string; // Backend sends decimal.Decimal as string
  avgProfitPerTrade: string; // Backend sends decimal.Decimal as string
  avgExecutionTime: string; // Backend sends decimal.Decimal as string
}

// Backend sends decimal.Decimal as strings for financial fields
export interface TradingSettings {
  mode: TradingMode;
  baseAssets: Partial<Record<Chain, string>>;
  minSpreadPercent: number | string;
  minLiquidityUsd: number | string;
  maxSlippagePercent: number | string;
  minProfitUsd: number | string;
  gasMultiplier?: number | string;
  maxGasCostUsd?: number | string;
  maxPriceImpactPct?: number | string;
}

// Backend sends decimal.Decimal as strings for financial fields
export interface RiskSettings {
  maxTradeUsd: number | string;
  maxTradePercent: number | string;
  dailyLossLimitUsd: number | string;
  maxConsecutiveLosses: number;
  cooldownAfterLossSeconds: number;
  stopLossEnabled?: boolean;
  stopLossPercent?: number | string;
  takeProfitEnabled?: boolean;
  takeProfitPercent?: number | string;
  maxTradesPerDay?: number;
}

export interface SecuritySettings {
  honeypotCheck: boolean;
  minSafetyScore: number;
  simulationRequired: boolean;
  whitelistOnly: boolean;
}

export interface AISettings {
  mode: AIMode;
  enableTriangular: boolean;
  allowNewTokens: boolean;
  enabled?: boolean;
  confidenceThreshold?: number;
  minConfidence?: number;
  maxRiskScore?: number;
  useMarketSentiment?: boolean;
  usePricePredictor?: boolean;
  useRiskAnalyzer?: boolean;
  modelVersion?: string;
}

export interface NotificationSettings {
  telegramEnabled: boolean;
  telegramChatId?: string;
  notifyOnTrade: boolean;
  notifyOnProfit?: boolean;
  notifyOnLoss?: boolean;
  notifyOnError: boolean;
  dailyReportTime: string;
  emailEnabled?: boolean;
  minProfitToNotify?: number;
}

export interface AllSettings {
  trading: TradingSettings;
  risk: RiskSettings;
  security: SecuritySettings;
  ai: AISettings;
  notifications: NotificationSettings;
}

export interface SystemStatus {
  running: boolean;
  isRunning: boolean; // alias
  paused: boolean;
  uptime: number;
  lastTradeAt: string | null;
  chains: Partial<Record<Chain, ChainStatus>>;
  wsConnected: boolean;
  apiLatencyMs: number;
  activeWorkers: number;
  queueSize: number;
  lastUpdated: string;
}

export interface ChainStatus {
  connected: boolean;
  lastBlock: number;
  gasPrice: string;
  walletAddress: string;
}

// Scanner status types (snake_case to match Go API response)
export interface ScannerStatus {
  running: boolean;
  stats: ScannerStats;
  discovery: DiscoveryStatus;
  active_chains: string[];
  dexes_by_chain: Record<string, string[]>;
}

export interface ScannerStats {
  price_updates: number;
  reserves_updates: number;
  gas_updates: number;
  block_updates: number;
  swap_events: number;
  sync_events: number;
  errors: number;
  last_update_time: string;
  average_latency_ms: number;
  pools_monitored: number;
  tokens_monitored: number;
  active_connections: number;
}

export interface DiscoveryStatus {
  phase: 'idle' | 'discovering' | 'scanning' | 'complete';
  current_chain?: string;
  current_dex?: string;
  chain_progress: Record<string, ChainDiscovery>;
  total_pools: number;
  common_pairs: number;
  started_at: string;
  last_update: string;
  message?: string;
}

export interface ChainDiscovery {
  chain: string;
  dexes: Record<string, DEXDiscovery>;
  total_pools: number;
  common_pairs: number;
  status: 'pending' | 'discovering' | 'complete' | 'error' | 'yellowstone';
  error?: string;
}

export interface DEXDiscovery {
  dex: string;
  pools_found: number;
  honeypot_pools: number;
  active_pools: number;
  status: 'pending' | 'discovering' | 'complete' | 'error';
  error?: string;
  top_pairs?: string[];
}

export interface User {
  id: string;
  email: string;
  createdAt: string;
}

export interface TokenListItem {
  chain: Chain;
  address: string;
  symbol: string;
  name: string;
  addedAt: string;
}

// Price data from backend
export interface PriceInfo {
  chain: Chain;
  dex: string;
  tokenIn: string;
  tokenOut: string;
  price: string; // Backend sends decimal.Decimal as string
  liquidityUsd: string; // Backend sends decimal.Decimal as string
  updatedAt: string;
}

export interface PricesByChain {
  [chain: string]: {
    [dex: string]: {
      [pair: string]: PriceInfo;
    };
  };
}

// Flat settings interface used by SettingsPage
// Financial values stored as strings for decimal precision
export interface Settings {
  // Trading — financial values as strings (backend sends decimal.Decimal as string)
  autoTrading: boolean;
  maxConcurrentTrades: number;
  minSpreadPercent: string;
  maxSlippagePercent: string;
  gasMultiplier: string;
  preferredDexes: string[];

  // Risk — financial values as strings
  maxPositionSizeUsd: string;
  maxDailyLossUsd: string;
  maxTradesPerDay: number;
  stopLossEnabled: boolean;
  stopLossPercent: string;
  takeProfitEnabled: boolean;
  takeProfitPercent: string;

  // AI
  aiEnabled: boolean;
  aiConfidenceThreshold: number;
  useMarketSentiment: boolean;
  usePricePredictor: boolean;
  useRiskAnalyzer: boolean;
  aiModelVersion: string;

  // Notifications
  emailNotifications: boolean;
  telegramNotifications: boolean;
  telegramChatId?: string;
  notifyOnTrade: boolean;
  notifyOnProfit: boolean;
  notifyOnLoss: boolean;
  notifyOnError: boolean;
  minProfitToNotify: string;

  // Chains
  enabledChains: Chain[];
}

// Brain (Neural Network) types
export type MaturityStage = 'embryo' | 'infant' | 'child' | 'teen' | 'adult' | 'master';

export interface BrainStatus {
  // Core status
  isRunning: boolean;
  maturityStage: MaturityStage;
  ageHours: number;
  birthTime: string;
  simulationOnly: boolean;
  autoTradeEnabled: boolean;

  // Node statistics
  totalNodes: number;
  activeNodes: number;
  healthyNodes: number;
  dyingNodes: number;

  // Connection statistics
  totalConnections: number;

  // Trade statistics
  totalTrades: number;
  successfulTrades: number;
  failedTrades: number;
  successRate: number;
  totalProfit: string;  // decimal string
  totalLoss: string;    // decimal string
  netProfit: string;    // decimal string

  // Simulation statistics
  simulationCount: number;
  simProfitIfReal: string;  // decimal string

  // Maturity limits
  maxTradeUsd: string;  // decimal string
  maturityDescription: string;

  // Last update
  lastUpdate: string;
}

export interface BrainDetailedStats {
  brain: Record<string, unknown>;
  nodes: Record<string, unknown>;
  connections: Record<string, unknown>;
  plasticity: Record<string, unknown>;
  neurogenesis: Record<string, unknown>;
  apoptosis: Record<string, unknown>;
  trades: Record<string, unknown>;
  simulations: Record<string, unknown>;
  decision?: Record<string, unknown>;
  topology?: Record<string, unknown>;
}

export interface HypothesesStats {
  totalHypotheses: number;
  activeHypotheses: number;
  confirmedHypotheses: number;
  rejectedHypotheses: number;
  curiosityLevel: number;
}

export interface PredictionStats {
  totalPredictions: number;
  correctPredictions: number;
  accuracy: number;
  avgConfidence: number;
  patterns: string[];
}

export interface ShardStats {
  activeShards: number;
  totalNodes: number;
  crossChainPaths: number;
  bridges: number;
  shards: Record<string, {
    chain: string;
    nodeCount: number;
    healthScore: number;
    totalTrades: number;
  }>;
}

export interface DecisionStats {
  totalDecisions: number;
  executeDecisions: number;
  skipDecisions: number;
  avgConfidence: number;
  avgBrainScore: number;
  dailyLimit: number;
  dailyUsed: number;
}

// Brain ML (Python Neural Network) types

export interface BrainMLModel {
  name: string;
  type: string;
  parameters: number;
  accuracy: string;
  loss: string;
  trainCount: number;
  predictCount: number;
}

export interface BrainMLStats {
  totalTrainingSamples: number;
  totalPredictions: number;
  uptimeSec: string;
  replayBufferSize: number;
  replayBufferCapacity: number;
  models: BrainMLModel[];
  cpuUsagePct: string;
  memoryMb: string;
  lastTrainMs: number;
  avgPredictionMs: string;
  clientConnected: boolean;
  clientHealthy: boolean;
  totalCalls: number;
  totalErrors: number;
  avgLatencyMs: number;
  // V2 additions:
  featureStoreSize?: number;
  poolsTracked?: number;
  v2ModelsCount?: number;
  totalModelsCount?: number;
  activeHypotheses?: number;
  confirmedHypotheses?: number;
  rejectedHypotheses?: number;
  opinionsCount?: number;
  totalMissedProfit?: string;
  worstMiss?: string;
  whatIfQueueSize?: number;
  curiosityTasksActive?: number;
  metaLearnerStatus?: string;
  memoryUsageMb?: string;
}

export interface BrainMLChain {
  chain: string;
  totalOpportunities: number;
  realOpportunities: number;
  phantomOpportunities: number;
  totalTrades: number;
  successfulTrades: number;
  totalProfitUsd: string; // decimal string
  qualityScore: string;   // decimal string
  successRate: string;     // decimal string
  isEnabled: boolean;
  disabledReason?: string;
}

export interface BrainMLRecommendation {
  type: string;
  target: string;
  reason: string;
  confidence: string;
  impact: string;
}

export interface BrainMLHealth {
  connected: boolean;
  healthy: boolean;
  status: string;
}

// Execution loop real-time stats (from WS "execution_loop_stats")
export interface ExecutionLoopStats {
  total_processed: number;
  total_executed: number;
  total_skipped: number;
  total_success: number;
  total_reverts: number;
  total_profit_usd: string; // decimal string
  daily_gas_spent_usd: string;  // decimal string
  queue_length: number;
  trading_mode: TradingMode;
}

// Execution Monitor types (real-time pipeline data via WS)

export interface ExecutionMonitorData {
  chains: Record<string, ChainMonitorStats>;
  timestamp: string;
}

export interface ChainMonitorStats {
  chain: string;
  enabled: boolean;
  block_num: number;
  timestamp: string;

  total_scans: number;
  scan_duration_ms: number;

  routes_total: number;
  pools_active: number;
  pools_total: number;

  rejections: Record<string, number>;

  total_opps_found: number;
  total_executed: number;
  total_reverts: number;
  total_profit: string;

  timing?: MonitorCycleTiming;
  mempool?: MonitorMempoolStats;
  blacklist: MonitorBlacklistStats;
  recent_events: MonitorEvent[];
}

export interface MonitorCycleTiming {
  block_to_scan_ms: number;
  scan_ms: number;
  route_ms: number;
  sim_ms: number;
  exec_ms: number;
  total_ms: number;
}

export interface MonitorMempoolStats {
  total_pending: number;
  total_matched: number;
  total_scanned: number;
}

export interface MonitorBlacklistStats {
  temp_count: number;
  perm_count: number;
  deactivated_pools: number;
}

export interface MonitorEvent {
  time: string;
  type: 'opp_found' | 'sim_pass' | 'sim_fail' | 'exec_revert' | 'blacklisted' | 'tx_sent';
  chain: string;
  route?: string;
  profit_usd?: string;
  reason?: string;
  block_num?: number;

  // Extended fields for richer UI display
  opp_count?: number;
  pipeline?: string;
  flash_source?: string;
  flash_token?: string;
  flash_amount_ui?: string;
  gas_cost_usd?: string;
  sim_profit_usd?: string;
  net_profit_usd?: string;
  tx_hash?: string;
  hops?: number;
  dex_list?: string;
}

// Liquidation Dashboard types

export type LiquidationProtocol = 'venus' | 'aave_v3' | 'benqi' | 'aave_v3_bsc_fork' | 'aave_v3_bsc' | 'banker_joe' | 'aave_v3_sonic';
export type LiquidationFlashSource = 'aave_v3' | 'aave_v2' | 'dex_v2' | 'pcs_v3' | 'balancer';

/** Stats snapshot — broadcast every 5s via WS "liquidation_stats" */
export interface LiquidationStats {
  total_scans: number;
  total_detected: number;
  total_executed: number;
  total_reverts: number;
  total_profit_usd: string;
  bsc_borrowers: number;
  avax_borrowers: number;
  sonic_borrowers: number;
  circuit_breaker_open: boolean;
  queue_depth: number;
}

/** Lightweight detection event — pushed via WS "liquidation_detected" for ALL evaluated positions */
export interface LiquidationDetectedDTO {
  chain: 'bsc' | 'avalanche' | 'sonic';
  protocol: string;
  borrower: string;
  health_factor: string;
  total_debt_usd?: string;
  total_coll_usd?: string;
  status: 'not_profitable' | 'eval_error' | 'no_flash' | 'no_collateral' | 'no_route' | 'sizing_fail' | 'queued';
  reason?: string;
  detected_at: string;
}

/** Opportunity DTO — pushed via WS "liquidation_opportunity" */
export interface LiquidationOpportunityDTO {
  id: string;
  borrower: string;
  protocol: LiquidationProtocol;
  chain: 'bsc' | 'avalanche' | 'sonic';
  debt_symbol: string;
  coll_symbol: string;
  repay_usd: string;
  coll_usd: string;
  flash_fee_usd: string;
  gas_cost_usd: string;
  net_profit_usd: string;
  health_factor: string;
  flash_source: LiquidationFlashSource;
  block_number: number;
  detected_at: string;
}

/** Result DTO — pushed via WS "liquidation_result" */
export interface LiquidationResultDTO {
  opportunity_id: string;
  borrower: string;
  protocol: LiquidationProtocol;
  chain: 'bsc' | 'avalanche' | 'sonic';
  tx_hash: string;
  block_number: number;
  gas_used: number;
  success: boolean;
  profit_actual: string;
  profit_expected: string;
  error?: string;
  executed_at: string;
}

/** Withdrawal event — pushed via WS "liquidation_withdrawal" */
export interface LiquidationWithdrawalDTO {
  chain: 'bsc' | 'avalanche' | 'sonic';
  token: string;
  amount: string;
  tx_hash: string;
  contract: string;
}

/** Single borrower position for dashboard display */
export interface BorrowerPositionDTO {
  address: string;
  protocol: string;
  chain: 'bsc' | 'avalanche' | 'sonic';
  health_factor: string;
  total_debt_usd: string;
  total_coll_usd: string;
  shortfall?: string;
  liquidity?: string;
  tier: 'COLD' | 'WARM' | 'HOT';
  last_scanned: string;
}

/** Per-chain borrower snapshot — broadcast every 10s via WS "liquidation_borrowers" */
export interface BorrowerSnapshotDTO {
  bsc: BorrowerPositionDTO[];
  avalanche: BorrowerPositionDTO[];
  sonic: BorrowerPositionDTO[];
  bsc_total: number;
  avalanche_total: number;
  sonic_total: number;
}

/** On-chain evaluation event — pushed via WS "onchain_eval" */
export type OnchainEvalStatus = 'sim_pass' | 'sim_fail' | 'exec_revert' | 'tx_sent' | 'phantom' | 'cooldown';
export type OnchainEvalPipeline = 'block_scan' | 'event_scan' | 'detector' | 'mempool';

export interface OnchainEvalEvent {
  time: string;
  chain: string;
  route: string;
  routeAddresses?: string;
  status: OnchainEvalStatus;
  reason?: string;
  blockNum: number;
  graphProfitUsd?: string;
  simProfitUsd?: string;
  gasCostUsd?: string;
  netProfitUsd?: string;
  minProfitUsd?: string;
  flashSource?: string;
  flashToken?: string;
  flashAmountUsd?: string;
  pipeline: OnchainEvalPipeline;
  simDurationMs?: number;
}
