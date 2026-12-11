export const TRADING_MODES = {
  auto: { label: 'Auto', description: 'Fully automated trading' },
  alert: { label: 'Alert Only', description: 'Only send notifications, no trading' },
  dry_run: { label: 'Dry Run', description: 'Simulate trades without execution' },
} as const;

export const AI_MODES = {
  conservative: { label: 'Conservative', description: 'Lower risk, fewer trades' },
  moderate: { label: 'Moderate', description: 'Balanced risk/reward' },
  aggressive: { label: 'Aggressive', description: 'Higher risk, more trades' },
} as const;

export const OPPORTUNITY_TYPES = {
  direct: { label: 'Direct', description: 'Simple A→B arbitrage' },
  triangular: { label: 'Triangular', description: 'A→B→C→A arbitrage' },
  multi_hop: { label: 'Multi-hop', description: 'Complex multi-step arbitrage' },
} as const;

export const TRADE_STATUSES = {
  pending: { label: 'Pending', color: 'warning' },
  success: { label: 'Success', color: 'success' },
  failed: { label: 'Failed', color: 'error' },
  reverted: { label: 'Reverted', color: 'error' },
} as const;

export const CHART_COLORS = [
  '#00D4FF',
  '#7B61FF',
  '#00FFA3',
  '#FF006E',
  '#FFB800',
  '#FF9500',
] as const;

export const REFRESH_INTERVALS = {
  prices: 1000,
  balances: 5000,
  trades: 10000,
  opportunities: 2000,
  status: 3000,
} as const;

export const PAGINATION_DEFAULTS = {
  page: 1,
  pageSize: 20,
} as const;
