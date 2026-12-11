import { apiClient } from './client';
import type {
  BrainStatus,
  BrainDetailedStats,
  HypothesesStats,
  PredictionStats,
  ShardStats,
  DecisionStats,
  MaturityStage,
  BrainMLStats,
  BrainMLChain,
  BrainMLRecommendation,
  BrainMLHealth,
} from '@/types';

// Raw response structure from backend /brain/stats
interface BrainStatsRawResponse {
  brain: {
    age_hours: number;
    auto_trade: boolean;
    is_running: boolean;
    maturity_stage: string;
    simulation_only: boolean;
  };
  nodes: {
    active_nodes: number;
    by_chain: Record<string, number>;
    by_type: Record<string, number>;
    dying_nodes: number;
    healthy_nodes: number;
    net_profit: string;
    total_loss: string;
    total_nodes: number;
    total_profit: string;
  };
  connections: {
    total_connections: number;
    positive_weight: number;
    negative_weight: number;
    strong_connections: number;
    weak_connections: number;
    total_activations: number;
    total_ltp: number;
    total_ltd: number;
  };
  plasticity: {
    config: Record<string, unknown>;
    failure_learning: number;
    success_learning: number;
    success_rate: number;
    total_learning_events: number;
    last_learning_time: string;
  };
  neurogenesis: {
    config: Record<string, unknown>;
    total_births: number;
    pool_node_births: number;
    path_node_births: number;
    pending_births: number;
    last_birth_time: string;
  };
  apoptosis: {
    config: Record<string, unknown>;
    total_deaths: number;
    life_force_deaths: number;
    confidence_deaths: number;
    disconnection_deaths: number;
    honeypot_deaths: number;
    pending_deaths: number;
    protected_nodes_count: number;
    last_death_time: string;
  };
  trades: {
    failed: number;
    net_profit: string;
    success_rate: number;
    successful: number;
    total: number;
    total_loss: string;
    total_profit: string;
  };
  simulations: {
    count: number;
    profit_if_real: string;
  };
  decision?: {
    daily_reset_time: string;
    decisions_today: number;
    last_decision: string;
    losses_today: string;
    profitable_today: number;
    success_rate: number;
  };
  topology?: {
    cache_size: number;
    cycles_detected: number;
    edge_count: number;
    last_rebuild: string;
    paths_found: number;
    paths_from_cache: number;
    pool_count: number;
    unique_tokens: number;
  };
}

// Maturity stage descriptions
const maturityDescriptions: Record<string, { maxTrade: string; description: string }> = {
  embryo: { maxTrade: '0', description: 'Learning only' },
  infant: { maxTrade: '10', description: 'Max $10 trades' },
  child: { maxTrade: '50', description: 'Max $50 trades' },
  teen: { maxTrade: '200', description: 'Max $200 trades' },
  adult: { maxTrade: '1000', description: 'Max $1000 trades' },
  master: { maxTrade: '10000', description: 'Unlimited trades' },
};

// Transform raw backend response to BrainStatus
function transformBrainStats(raw: BrainStatsRawResponse): BrainStatus {
  const stage = raw.brain.maturity_stage as MaturityStage;
  const maturityInfo = maturityDescriptions[stage] || maturityDescriptions.embryo;

  return {
    // Core status
    isRunning: raw.brain.is_running,
    maturityStage: stage,
    ageHours: raw.brain.age_hours,
    birthTime: '', // Not provided by backend
    simulationOnly: raw.brain.simulation_only,
    autoTradeEnabled: raw.brain.auto_trade,

    // Node statistics
    totalNodes: raw.nodes.total_nodes,
    activeNodes: raw.nodes.active_nodes,
    healthyNodes: raw.nodes.healthy_nodes,
    dyingNodes: raw.nodes.dying_nodes,

    // Connection statistics
    totalConnections: raw.connections.total_connections,

    // Trade statistics
    totalTrades: raw.trades.total,
    successfulTrades: raw.trades.successful,
    failedTrades: raw.trades.failed,
    successRate: raw.trades.success_rate,
    totalProfit: raw.trades.total_profit,
    totalLoss: raw.trades.total_loss,
    netProfit: raw.trades.net_profit,

    // Simulation statistics
    simulationCount: raw.simulations.count,
    simProfitIfReal: raw.simulations.profit_if_real,

    // Maturity limits
    maxTradeUsd: maturityInfo.maxTrade,
    maturityDescription: maturityInfo.description,

    // Last update
    lastUpdate: raw.topology?.last_rebuild || new Date().toISOString(),
  };
}

export const brainApi = {
  /**
   * Get brain status summary for dashboard
   */
  getStatus: async (): Promise<BrainStatus> => {
    const raw = await apiClient.get<BrainStatsRawResponse>('/brain/stats');
    return transformBrainStats(raw);
  },

  /**
   * Get comprehensive brain statistics
   */
  getDetailedStats: () => {
    return apiClient.get<BrainDetailedStats>('/brain/stats');
  },

  /**
   * Get top performing nodes
   */
  getTopNodes: (chain?: string) => {
    const params = chain ? `?chain=${chain}` : '';
    return apiClient.get<Record<string, unknown>>(`/brain/nodes${params}`);
  },

  /**
   * Get hypotheses engine statistics
   */
  getHypotheses: () => {
    return apiClient.get<HypothesesStats>('/brain/hypotheses');
  },

  /**
   * Get prediction engine statistics
   */
  getPredictions: () => {
    return apiClient.get<PredictionStats>('/brain/predictions');
  },

  /**
   * Get multi-chain shard statistics
   */
  getShards: () => {
    return apiClient.get<ShardStats>('/brain/shards');
  },

  /**
   * Get decision engine statistics
   */
  getDecisions: () => {
    return apiClient.get<DecisionStats>('/brain/decisions');
  },

  // Brain ML (Python Neural Network)

  /**
   * Get ML model statistics
   */
  getMLStats: () => {
    return apiClient.get<BrainMLStats>('/brain/ml/stats');
  },

  /**
   * Get ML chain ranking
   */
  getMLChains: async (): Promise<BrainMLChain[]> => {
    const resp = await apiClient.get<{ count: number; chains: BrainMLChain[] }>('/brain/ml/chains');
    return resp.chains || [];
  },

  /**
   * Get ML recommendations
   */
  getMLRecommendations: async (): Promise<BrainMLRecommendation[]> => {
    const resp = await apiClient.get<{ count: number; recommendations: BrainMLRecommendation[] }>('/brain/ml/recommendations');
    return resp.recommendations || [];
  },

  /**
   * Get ML health status
   */
  getMLHealth: () => {
    return apiClient.get<BrainMLHealth>('/brain/ml/health');
  },
};
