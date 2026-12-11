import { apiClient } from './client';
import type { Chain } from '@/types';

export interface WalletInfo {
  chain: Chain;
  address: string;
  isCreated: boolean;
  balance: string;
  balanceUsd: string; // Backend may send as number or string
}

function normalizeWallet(w: Record<string, unknown>): WalletInfo {
  return {
    ...w,
    balance: String(w.balance ?? '0'),
    balanceUsd: String(w.balanceUsd ?? w.balance_usd ?? '0'),
  } as WalletInfo;
}

function normalizeWallets(wallets: Record<string, unknown>[]): WalletInfo[] {
  return wallets.map(normalizeWallet);
}

export interface WalletCreateRequest {
  chain: Chain;
}

export interface WalletImportRequest {
  chain: Chain;
  privateKey: string;
}

export interface WithdrawRequest {
  chain: Chain;
  token: string;
  amount: string;
  toAddress: string;
}

export interface WithdrawResponse {
  txHash: string;
  chain: Chain;
  token: string;
  amount: string;
  toAddress: string;
  status: string;
}

export const walletsApi = {
  // Get all wallets
  getAll: async () => {
    const data = await apiClient.get<{ wallets: Record<string, unknown>[] }>('/wallets');
    return { wallets: normalizeWallets(data.wallets || []) };
  },

  // Get wallet for specific chain
  getByChain: async (chain: Chain) => {
    const data = await apiClient.get<{ wallet: Record<string, unknown> }>(`/wallets/${chain}`);
    return { wallet: data.wallet ? normalizeWallet(data.wallet) : undefined };
  },

  // Create new wallet for chain
  create: async (data: WalletCreateRequest) => {
    const result = await apiClient.post<{ wallet: Record<string, unknown> }>('/wallets/create', data);
    return { wallet: result.wallet ? normalizeWallet(result.wallet) : undefined };
  },

  // Import existing wallet
  import: async (data: WalletImportRequest) => {
    const result = await apiClient.post<{ wallet: Record<string, unknown> }>('/wallets/import', data);
    return { wallet: result.wallet ? normalizeWallet(result.wallet) : undefined };
  },

  // Get deposit address (same as wallet address)
  getDepositAddress: (chain: Chain) =>
    apiClient.get<{ address: string; chain: Chain }>(`/wallets/${chain}/deposit`),

  // Withdraw tokens
  withdraw: (data: WithdrawRequest) =>
    apiClient.post<WithdrawResponse>('/wallets/withdraw', data),

  // Get withdrawal history
  getWithdrawals: (chain?: Chain) =>
    apiClient.get<{ withdrawals: WithdrawResponse[] }>(
      `/wallets/withdrawals${chain ? `?chain=${chain}` : ''}`
    ),
};
