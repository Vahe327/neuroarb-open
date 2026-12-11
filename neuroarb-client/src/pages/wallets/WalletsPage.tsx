import { useState, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import {
  Wallet,
  Copy,
  Check,
  ExternalLink,
  Shield,
  RefreshCw,
  Lock,
} from 'lucide-react';
import {
  Card,
  CardHeader,
  CardTitle,
  CardContent,
  Badge,
} from '@/components/ui';
import { Tabs } from '@/components/ui/Tabs';
import {
  useWallets,
  useWithdrawals,
} from '@/lib/hooks/useWallets';
import { chains as chainConfigs, getExplorerAddressUrl, getExplorerTxUrl } from '@/config/chains';
import type { WalletInfo } from '@/lib/api/wallets';

export function WalletsPage() {
  const { t } = useTranslation('wallets');
  const [activeTabIndex, setActiveTabIndex] = useState(0);

  const tabs = [
    { key: 'overview', label: t('tabs.overview'), content: <WalletOverview /> },
    { key: 'deposit', label: t('tabs.deposit'), content: <DepositTab /> },
    { key: 'withdraw', label: t('tabs.withdraw'), content: <WithdrawTab /> },
  ];

  return (
    <div className="space-y-6">
      {/* Header */}
      <div>
        <h1 className="text-xl sm:text-2xl font-bold text-white flex items-center gap-2">
          {t('title')}
        </h1>
        <p className="text-gray-400 mt-1">{t('subtitle')}</p>
      </div>

      {/* Tabs */}
      <Tabs
        items={tabs}
        defaultIndex={activeTabIndex}
        onChange={setActiveTabIndex}
      />
    </div>
  );
}

// Overview Tab
function WalletOverview() {
  const { t } = useTranslation('wallets');
  const { data, isLoading } = useWallets();
  const wallets = data?.wallets ?? [];

  const totalUsd = wallets.reduce(
    (sum, w) => sum.plus(new Decimal(w.balanceUsd || '0')),
    new Decimal(0)
  );
  const createdCount = wallets.filter((w) => w.isCreated).length;

  return (
    <div className="space-y-6">
      {/* Stats */}
      <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
        <Card padding="sm" className="flex items-center gap-3">
          <div className="w-10 h-10 rounded-lg bg-accent-primary/10 flex items-center justify-center">
            <Wallet className="h-5 w-5 text-accent-primary" />
          </div>
          <div>
            <p className="text-xs text-gray-500">{t('overview.totalBalance')}</p>
            <p className="text-lg font-bold text-white font-mono">
              ${totalUsd.toFixed(2)}
              {isLoading && <RefreshCw className="inline h-3 w-3 ml-2 text-gray-500 animate-spin" />}
            </p>
          </div>
        </Card>
        <Card padding="sm" className="flex items-center gap-3">
          <div className="w-10 h-10 rounded-lg bg-success/10 flex items-center justify-center">
            <Shield className="h-5 w-5 text-success" />
          </div>
          <div>
            <p className="text-xs text-gray-500">{t('overview.walletsCreated')}</p>
            <p className="text-lg font-bold text-white">
              {createdCount} / {wallets.length || '—'}
            </p>
          </div>
        </Card>
        <Card padding="sm" className="flex items-center gap-3">
          <div className="w-10 h-10 rounded-lg bg-accent-secondary/10 flex items-center justify-center">
            <ExternalLink className="h-5 w-5 text-accent-secondary" />
          </div>
          <div>
            <p className="text-xs text-gray-500">{t('overview.chains')}</p>
            <div className="flex flex-wrap gap-1.5 mt-1">
              {wallets.slice(0, 8).map((w) => {
                const cfg = chainConfigs[w.chain];
                return (
                  <span
                    key={w.chain}
                    className="inline-flex items-center gap-1 px-1.5 py-0.5 rounded text-[10px] font-medium border"
                    style={{
                      borderColor: `${cfg?.color || '#666'}40`,
                      color: cfg?.color || '#999',
                      backgroundColor: `${cfg?.color || '#666'}10`,
                    }}
                  >
                    {w.isCreated && <span className="w-1.5 h-1.5 rounded-full bg-success" />}
                    {cfg?.symbol || w.chain}
                  </span>
                );
              })}
              {wallets.length > 8 && (
                <span className="text-[10px] text-gray-500 self-center">+{wallets.length - 8}</span>
              )}
            </div>
          </div>
        </Card>
      </div>

      {/* Wallet Cards */}
      {wallets.length === 0 ? (
        <div className="py-12 text-center text-gray-600 text-sm">
          <Wallet className="h-10 w-10 mx-auto mb-3 opacity-30" />
          {isLoading ? t('empty.description') : t('empty.title')}
        </div>
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
          {wallets.map((wallet) => (
            <WalletCard key={wallet.chain} wallet={wallet} />
          ))}
        </div>
      )}

      {/* Withdrawal History */}
      <WithdrawalHistory />
    </div>
  );
}

// Wallet Card
function WalletCard({ wallet }: { wallet: WalletInfo }) {
  const { t } = useTranslation('wallets');
  const [copied, setCopied] = useState(false);

  const cfg = chainConfigs[wallet.chain];
  const chainColor = cfg?.color || '#666';

  const handleCopy = useCallback(() => {
    if (wallet.address) {
      navigator.clipboard.writeText(wallet.address);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    }
  }, [wallet.address]);

  const explorerUrl = getExplorerAddressUrl(wallet.chain, wallet.address);

  return (
    <Card className="overflow-hidden group hover:border-border/60 transition-all">
      {/* Colored top bar with chain info */}
      <div
        className="px-4 py-3 flex items-center justify-between"
        style={{ backgroundColor: `${chainColor}10` }}
      >
        <div className="flex items-center gap-2">
          <div
            className="w-8 h-8 rounded-lg flex items-center justify-center text-xs font-bold"
            style={{ backgroundColor: `${chainColor}25`, color: chainColor }}
          >
            {cfg?.symbol?.slice(0, 3) || '?'}
          </div>
          <div>
            <p className="text-sm font-semibold text-white">{cfg?.name || wallet.chain}</p>
            <p className="text-[10px] text-gray-500">{cfg?.nativeToken || ''}</p>
          </div>
        </div>
        <Badge
          variant={wallet.isCreated ? 'success' : 'default'}
          size="sm"
        >
          {wallet.isCreated ? t('wallet.active') : t('wallet.notCreated')}
        </Badge>
      </div>

      <CardContent className="space-y-3 pt-3">
        {wallet.isCreated ? (
          <>
            {/* Balance */}
            <div className="flex items-baseline justify-between">
              <div>
                <p className="text-xs text-gray-500 mb-0.5">{t('wallet.balance')}</p>
                <p className="text-xl font-bold text-white font-mono">
                  ${new Decimal(wallet.balanceUsd || '0').toFixed(2)}
                </p>
              </div>
              <p className="text-xs text-gray-500 font-mono">{wallet.balance}</p>
            </div>

            {/* Address */}
            <div>
              <p className="text-xs text-gray-500 mb-1">{t('wallet.address')}</p>
              <div className="flex items-center gap-1.5">
                <code className="text-xs text-gray-300 truncate flex-1 bg-bg-secondary px-2 py-1.5 rounded font-mono">
                  {wallet.address}
                </code>
                <button
                  onClick={handleCopy}
                  className="text-gray-400 hover:text-white transition-colors shrink-0 p-1"
                >
                  {copied ? <Check className="h-3.5 w-3.5 text-green-400" /> : <Copy className="h-3.5 w-3.5" />}
                </button>
                <a
                  href={explorerUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="text-gray-400 hover:text-accent-primary transition-colors shrink-0 p-1"
                >
                  <ExternalLink className="h-3.5 w-3.5" />
                </a>
              </div>
            </div>
          </>
        ) : (
          <p className="text-sm text-gray-500 py-4 text-center">
            {t('wallet.notCreated')}
          </p>
        )}
      </CardContent>
    </Card>
  );
}

// Deposit Tab (deactivated)
function DepositTab() {
  return (
    <div className="max-w-2xl mx-auto">
      <Card>
        <CardContent className="py-16 text-center">
          <Lock className="h-12 w-12 text-gray-600 mx-auto mb-4" />
          <p className="text-lg font-semibold text-gray-400 mb-2">Deposit is temporarily unavailable</p>
          <p className="text-sm text-gray-500">This feature is in development. Fund wallets directly and check them in a block explorer.</p>
        </CardContent>
      </Card>
    </div>
  );
}

// Withdraw Tab (deactivated)
function WithdrawTab() {
  return (
    <div className="max-w-2xl mx-auto">
      <Card>
        <CardContent className="py-16 text-center">
          <Lock className="h-12 w-12 text-gray-600 mx-auto mb-4" />
          <p className="text-lg font-semibold text-gray-400 mb-2">Withdrawal is temporarily unavailable</p>
          <p className="text-sm text-gray-500">This feature is in development.</p>
        </CardContent>
      </Card>
    </div>
  );
}

// Withdrawal History
function WithdrawalHistory() {
  const { t } = useTranslation('wallets');
  const { data } = useWithdrawals();
  const withdrawals = data?.withdrawals ?? [];

  if (withdrawals.length === 0) {
    return null;
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('history.title')}</CardTitle>
      </CardHeader>
      <CardContent>
        <div className="overflow-x-auto">
          <table className="w-full text-sm">
            <thead>
              <tr className="border-b border-border text-gray-400">
                <th className="text-left py-2 px-3">{t('wallet.chain')}</th>
                <th className="text-left py-2 px-3">{t('history.token')}</th>
                <th className="text-right py-2 px-3">{t('history.amount')}</th>
                <th className="text-left py-2 px-3">{t('history.to')}</th>
                <th className="text-left py-2 px-3">{t('history.txHash')}</th>
                <th className="text-center py-2 px-3">{t('history.status')}</th>
              </tr>
            </thead>
            <tbody>
              {withdrawals.map((w, i) => {
                const cfg = chainConfigs[w.chain];
                return (
                  <tr key={i} className="border-b border-border/50 hover:bg-white/[0.02]">
                    <td className="py-2 px-3">
                      <Badge
                        variant="default"
                        size="sm"
                        style={{
                          borderColor: `${cfg?.color || '#666'}40`,
                          color: cfg?.color || '#999',
                        }}
                      >
                        {t(`chain.${w.chain}`, cfg?.name || w.chain)}
                      </Badge>
                    </td>
                    <td className="py-2 px-3 text-white">{w.token}</td>
                    <td className="py-2 px-3 text-right text-white">{w.amount}</td>
                    <td className="py-2 px-3">
                      <code className="text-xs text-gray-400">
                        {w.toAddress.slice(0, 8)}...{w.toAddress.slice(-6)}
                      </code>
                    </td>
                    <td className="py-2 px-3">
                      <a
                        href={getExplorerTxUrl(w.chain, w.txHash)}
                        target="_blank"
                        rel="noopener noreferrer"
                        className="text-xs text-accent-primary hover:underline"
                      >
                        {w.txHash.slice(0, 10)}...
                      </a>
                    </td>
                    <td className="py-2 px-3 text-center">
                      <Badge variant={w.status === 'success' ? 'success' : w.status === 'failed' ? 'error' : 'warning'}>
                        {w.status}
                      </Badge>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </CardContent>
    </Card>
  );
}
