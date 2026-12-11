import { z } from 'zod';

export const loginSchema = z.object({
  email: z.string().email('Invalid email address'),
  password: z.string().min(8, 'Password must be at least 8 characters'),
});

export const registerSchema = z
  .object({
    email: z.string().email('Invalid email address'),
    password: z
      .string()
      .min(8, 'Password must be at least 8 characters')
      .regex(/[A-Z]/, 'Password must contain at least one uppercase letter')
      .regex(/[a-z]/, 'Password must contain at least one lowercase letter')
      .regex(/[0-9]/, 'Password must contain at least one number'),
    confirmPassword: z.string(),
  })
  .refine((data) => data.password === data.confirmPassword, {
    message: 'Passwords do not match',
    path: ['confirmPassword'],
  });

export const forgotPasswordSchema = z.object({
  email: z.string().email('Invalid email address'),
});

// All 41 supported chains (must match Chain type in models.ts)
const supportedChains = [
  // Non-EVM
  'ton', 'solana',
  // Tier 1 - Major L1
  'ethereum', 'bsc', 'polygon', 'avalanche', 'fantom', 'sonic',
  'gnosis', 'celo', 'flare', 'kaia',
  // Tier 2 - Optimistic Rollups
  'arbitrum', 'arbitrum_nova', 'optimism', 'base', 'blast', 'mantle',
  // Tier 3 - OP Stack
  'mode', 'zora', 'worldchain', 'fraxtal', 'ink', 'lisk',
  'soneium', 'unichain', 'cyber', 'redstone',
  // Tier 4 - ZK Rollups
  'zksync', 'linea', 'scroll', 'polygon_zkevm', 'abstract',
  'immutable_zkevm', 'morph',
  // Tier 5 - Other L2/L3
  'gravity', 'hemi', 'xai', 'b3', 'sei', 'peaq',
] as const;

export const tradingSettingsSchema = z.object({
  mode: z.enum(['auto', 'alert', 'dry_run']),
  baseAssets: z.record(z.string(), z.string().min(1, 'Required')),
  minSpreadPercent: z.number().min(0.1).max(100),
  minLiquidityUsd: z.number().min(100).max(10000000),
  maxSlippagePercent: z.number()
    .min(0.1, 'Slippage must be at least 0.1%')
    .max(50, 'Slippage cannot exceed 50%')
    .refine(
      (val) => val <= 5 || val > 5,
      // Note: warning is handled at the UI level, not in schema
    ),
  minProfitUsd: z.number().min(0.1).max(10000),
});

// Slippage warning threshold (for UI display, not schema rejection)
export const SLIPPAGE_WARNING_THRESHOLD = 5;

export const riskSettingsSchema = z.object({
  maxTradeUsd: z.number().min(10).max(1000000),
  maxTradePercent: z.number().min(1).max(100),
  dailyLossLimitUsd: z.number().min(10).max(100000),
  maxConsecutiveLosses: z.number().min(1).max(100),
  cooldownAfterLossSeconds: z.number().min(0).max(86400),
});

export const securitySettingsSchema = z.object({
  honeypotCheck: z.boolean(),
  minSafetyScore: z.number().min(0).max(100),
  simulationRequired: z.boolean(),
  whitelistOnly: z.boolean(),
});

export const aiSettingsSchema = z.object({
  mode: z.enum(['conservative', 'moderate', 'aggressive']),
  enableTriangular: z.boolean(),
  allowNewTokens: z.boolean(),
});

export const notificationSettingsSchema = z.object({
  telegramEnabled: z.boolean(),
  notifyOnTrade: z.boolean(),
  notifyOnError: z.boolean(),
  dailyReportTime: z.string().regex(/^([01]\d|2[0-3]):([0-5]\d)$/, 'Invalid time format'),
});

export const addTokenSchema = z.object({
  chain: z.enum(supportedChains),
  address: z.string().min(10, 'Invalid token address'),
});

export type LoginFormData = z.infer<typeof loginSchema>;
export type RegisterFormData = z.infer<typeof registerSchema>;
export type ForgotPasswordFormData = z.infer<typeof forgotPasswordSchema>;
export type TradingSettingsFormData = z.infer<typeof tradingSettingsSchema>;
export type RiskSettingsFormData = z.infer<typeof riskSettingsSchema>;
export type SecuritySettingsFormData = z.infer<typeof securitySettingsSchema>;
export type AISettingsFormData = z.infer<typeof aiSettingsSchema>;
export type NotificationSettingsFormData = z.infer<typeof notificationSettingsSchema>;
export type AddTokenFormData = z.infer<typeof addTokenSchema>;
