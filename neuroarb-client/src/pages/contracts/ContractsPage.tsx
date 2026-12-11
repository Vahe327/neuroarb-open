import { useState, useEffect, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { useQuery } from '@tanstack/react-query';
import Decimal from 'decimal.js';
import { contractsApi, type ContractInfo } from '@/lib/api/contracts';
import { fetchContractBalanceRPC, type ContractBalance } from '@/lib/rpc/balances';
import { chains, getExplorerAddressUrl } from '@/config/chains';
import { Card } from '@/components/ui/Card';
import { Skeleton } from '@/components/ui/Skeleton';
import { ChainIcon } from '@/components/common/TokenIcon';
import { formatCurrency, formatNumber } from '@/lib/utils/format';
import {
  ScrollText,
  ExternalLink,
  Copy,
  Check,
  Zap,
  Droplets,
  Fuel,
  Coins,
  ChevronDown,
} from 'lucide-react';
import type { Chain, TokenBalance } from '@/types';

function CopyButton({ text }: { text: string }) {
  const { t } = useTranslation('contracts');
  const [copied, setCopied] = useState(false);

  const handleCopy = useCallback(async () => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch { /* ignore */ }
  }, [text]);

  return (
    <button
      onClick={(e) => { e.preventDefault(); e.stopPropagation(); handleCopy(); }}
      className="p-1.5 rounded-lg hover:bg-gray-700/50 transition-colors"
      title={copied ? t('card.copied') : t('card.copyAddress')}
    >
      {copied ? (
        <Check className="w-3.5 h-3.5 text-green-400" />
      ) : (
        <Copy className="w-3.5 h-3.5 text-gray-400" />
      )}
    </button>
  );
}

function TokenRow({ token }: { token: TokenBalance }) {
  const isNative = token.token === '0x0000000000000000000000000000000000000000';
  const balUsd = new Decimal(token.balanceUsd || '0');

  return (
    <div className="flex items-center gap-3 py-2.5 border-b border-gray-800/30 last:border-0">
      <div className="w-8 h-8 rounded-full bg-gray-800/80 flex items-center justify-center">
        {isNative ? (
          <Fuel className="w-4 h-4 text-yellow-400" />
        ) : (
          <Coins className="w-4 h-4 text-blue-400" />
        )}
      </div>
      <div className="flex-1 min-w-0">
        <p className="text-sm font-medium text-white">{token.symbol}</p>
        <p className="text-xs text-gray-500">
          {formatNumber(token.balance, { maximumFractionDigits: 6 })}
        </p>
      </div>
      <div className="text-right">
        <p className="text-sm font-mono text-white">{formatCurrency(token.balanceUsd)}</p>
        {!balUsd.isZero() && Number(token.price) > 0 && (
          <p className="text-xs text-gray-500">
            @${formatNumber(token.price, { maximumFractionDigits: 2 })}
          </p>
        )}
      </div>
    </div>
  );
}

function ContractCard({
  contract,
  balance,
  isLoadingBalance,
}: {
  contract: ContractInfo;
  balance: ContractBalance | null;
  isLoadingBalance: boolean;
}) {
  const { t } = useTranslation('contracts');
  const explorerUrl = getExplorerAddressUrl(contract.chain, contract.address);
  const isArbitrage = contract.type === 'arbitrage';

  const totalUsd = balance ? new Decimal(balance.totalUsd || '0') : new Decimal(0);
  const tokens = balance?.tokens.filter((tk) => new Decimal(tk.balance || '0').gt(0)) || [];

  return (
    <Card hover="glow" className="overflow-hidden">
      <div className="p-4 sm:p-5">
        {/* Header: name + type badge */}
        <div className="flex items-center justify-between mb-4">
          <div className="min-w-0 flex-1">
            <h3 className="font-bold text-white text-base sm:text-lg truncate">{contract.name}</h3>
            <a
              href={explorerUrl}
              target="_blank"
              rel="noopener noreferrer"
              className="text-[11px] sm:text-xs text-gray-400 hover:text-white transition-colors font-mono inline-flex items-center gap-1 mt-0.5 truncate max-w-full"
            >
              <span className="truncate">{contract.address}</span>
              <ExternalLink className="w-3 h-3 shrink-0" />
            </a>
          </div>
          <span
            className={`text-[10px] sm:text-xs px-2 sm:px-3 py-1 sm:py-1.5 rounded-full font-medium flex items-center gap-1 sm:gap-1.5 shrink-0 ${
              isArbitrage
                ? 'bg-purple-500/15 text-purple-400 border border-purple-500/25'
                : 'bg-amber-500/15 text-amber-400 border border-amber-500/25'
            }`}
          >
            {isArbitrage ? <Zap className="w-3.5 h-3.5" /> : <Droplets className="w-3.5 h-3.5" />}
            {t(`types.${contract.type}`)}
          </span>
        </div>

        {/* Balance */}
        <div className="flex items-center gap-3 bg-gray-900/40 rounded-xl px-4 py-3 mb-4">
          <div className="flex-1">
            <p className="text-xs text-gray-500 mb-0.5">{t('card.balance')}</p>
            {isLoadingBalance ? (
              <Skeleton className="h-7 w-24" />
            ) : (
              <p className="text-lg sm:text-xl font-bold text-white font-mono">
                {formatCurrency(totalUsd.toString())}
              </p>
            )}
          </div>
          <div className="flex gap-1">
            <CopyButton text={contract.address} />
            <a
              href={explorerUrl}
              target="_blank"
              rel="noopener noreferrer"
              className="p-1.5 rounded-lg hover:bg-gray-700/50 transition-colors"
              title={t('card.viewOnExplorer')}
            >
              <ExternalLink className="w-3.5 h-3.5 text-gray-400" />
            </a>
          </div>
        </div>

        {/* Token list */}
        {isLoadingBalance ? (
          <div className="space-y-3">
            {[1, 2].map((i) => (
              <div key={i} className="flex items-center gap-3">
                <Skeleton className="w-8 h-8 rounded-full" />
                <div className="flex-1">
                  <Skeleton className="h-4 w-12 mb-1" />
                  <Skeleton className="h-3 w-20" />
                </div>
                <Skeleton className="h-4 w-16" />
              </div>
            ))}
          </div>
        ) : tokens.length > 0 ? (
          <div>
            <div className="flex items-center gap-2 mb-1">
              <Coins className="w-3.5 h-3.5 text-gray-500" />
              <span className="text-xs font-medium text-gray-500">{t('card.tokens')}</span>
            </div>
            {tokens.map((token) => (
              <TokenRow key={token.token} token={token} />
            ))}
          </div>
        ) : (
          <p className="text-sm text-gray-600 text-center py-3">{t('card.noTokens')}</p>
        )}
      </div>
    </Card>
  );
}

export function ContractsPage() {
  const { t } = useTranslation('contracts');
  const [selectedChain, setSelectedChain] = useState<string>('all');
  const [dropdownOpen, setDropdownOpen] = useState(false);
  const [balances, setBalances] = useState<Record<string, ContractBalance | null>>({});
  const [loadingBalances, setLoadingBalances] = useState(true);

  // Fetch contracts from backend
  const contractsQuery = useQuery({
    queryKey: ['contracts'],
    queryFn: async () => {
      const resp = await contractsApi.getAll();
      if (resp && 'contracts' in resp) return resp;
      return { contracts: [] };
    },
    staleTime: 5 * 60 * 1000,
    retry: 3,
    retryDelay: 2000,
  });

  const contracts = contractsQuery.data?.contracts || [];

  // Get unique active chains from contracts
  const activeChains = Array.from(new Set(contracts.map((c) => c.chain)));

  const filtered = selectedChain === 'all'
    ? contracts
    : contracts.filter((c) => c.chain === selectedChain);

  // Fetch balances from RPC
  useEffect(() => {
    if (contracts.length === 0) return;

    let cancelled = false;
    setLoadingBalances(true);

    const unique = new Map<string, { chain: Chain; address: string }>();
    for (const c of contracts) {
      const key = `${c.chain}:${c.address}`;
      if (!unique.has(key)) {
        unique.set(key, { chain: c.chain as Chain, address: c.address });
      }
    }

    Promise.all(
      Array.from(unique.values()).map(async ({ chain, address }) => {
        const bal = await fetchContractBalanceRPC(chain, address);
        return { key: `${chain}:${address}`, bal };
      })
    ).then((results) => {
      if (cancelled) return;
      const map: Record<string, ContractBalance | null> = {};
      for (const { key, bal } of results) {
        map[key] = bal;
      }
      setBalances(map);
      setLoadingBalances(false);
    });

    return () => { cancelled = true; };
  }, [contracts]);

  // Stats per chain
  const chainStats = activeChains.map((ch) => {
    const chainContracts = contracts.filter((c) => c.chain === ch);
    const totalUsd = chainContracts.reduce((sum, c) => {
      const bal = balances[`${c.chain}:${c.address}`];
      return sum.add(new Decimal(bal?.totalUsd || '0'));
    }, new Decimal(0));
    return { chain: ch, count: chainContracts.length, totalUsd };
  });

  const grandTotal = chainStats.reduce((s, c) => s.add(c.totalUsd), new Decimal(0));

  // Chain selector label
  const selectedLabel = selectedChain === 'all'
    ? t('filter.all')
    : chains[selectedChain]?.name || selectedChain;

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-col lg:flex-row items-start lg:items-center justify-between gap-4">
        <div className="flex items-center gap-3 sm:gap-4">
          <div className="w-10 h-10 sm:w-14 sm:h-14 rounded-xl sm:rounded-2xl bg-gradient-to-br from-purple-500/20 to-amber-500/20 flex items-center justify-center shrink-0">
            <ScrollText className="h-5 w-5 sm:h-7 sm:w-7 text-purple-400" />
          </div>
          <div>
            <h1 className="text-xl sm:text-2xl font-bold text-white">{t('title')}</h1>
            <p className="text-gray-500 mt-0.5">{t('subtitle')}</p>
          </div>
        </div>

        <div className="flex gap-2 sm:gap-3">
          <Card padding="sm" className="text-center px-3 sm:px-5">
            <p className="text-[10px] sm:text-xs text-gray-500 mb-1">{t('totalContracts')}</p>
            <p className="text-lg sm:text-2xl font-bold text-white font-mono">{contracts.length}</p>
          </Card>
          <Card padding="sm" className="text-center px-3 sm:px-5">
            <p className="text-[10px] sm:text-xs text-gray-500 mb-1">{t('totalBalance')}</p>
            <p className="text-lg sm:text-2xl font-bold text-white font-mono">
              {loadingBalances && grandTotal.isZero() ? (
                <Skeleton className="h-8 w-24 inline-block" />
              ) : (
                formatCurrency(grandTotal.toString())
              )}
            </p>
          </Card>
        </div>
      </div>

      {/* Chain selector + chain summary */}
      <div className="flex flex-col sm:flex-row gap-4">
        {/* Dropdown */}
        <div className="relative">
          <button
            onClick={() => setDropdownOpen(!dropdownOpen)}
            className="flex items-center gap-3 px-4 py-3 rounded-xl bg-gray-800/70 border border-gray-700/50 hover:border-gray-600 transition-colors min-w-[200px]"
          >
            {selectedChain !== 'all' && chains[selectedChain] && (
              <ChainIcon chain={selectedChain as Chain} size="sm" />
            )}
            <span className="text-white font-medium flex-1 text-left">{selectedLabel}</span>
            <ChevronDown className={`w-4 h-4 text-gray-400 transition-transform ${dropdownOpen ? 'rotate-180' : ''}`} />
          </button>

          {dropdownOpen && (
            <div className="absolute z-50 mt-2 w-full bg-gray-800 border border-gray-700 rounded-xl shadow-xl overflow-hidden">
              <button
                onClick={() => { setSelectedChain('all'); setDropdownOpen(false); }}
                className={`w-full flex items-center gap-3 px-4 py-3 hover:bg-gray-700/50 transition-colors ${
                  selectedChain === 'all' ? 'bg-accent-primary/10 text-accent-primary' : 'text-white'
                }`}
              >
                <span className="font-medium">{t('filter.all')}</span>
                <span className="text-xs text-gray-500 ml-auto">{contracts.length}</span>
              </button>
              {activeChains.map((ch) => {
                const config = chains[ch];
                const stat = chainStats.find((s) => s.chain === ch);
                return (
                  <button
                    key={ch}
                    onClick={() => { setSelectedChain(ch); setDropdownOpen(false); }}
                    className={`w-full flex items-center gap-3 px-4 py-3 hover:bg-gray-700/50 transition-colors ${
                      selectedChain === ch ? 'bg-accent-primary/10 text-accent-primary' : 'text-white'
                    }`}
                  >
                    <ChainIcon chain={ch as Chain} size="sm" />
                    <span className="font-medium">{config?.name || ch}</span>
                    <span className="text-xs text-gray-500 ml-auto">
                      {stat?.count || 0} · {formatCurrency(stat?.totalUsd.toString() || '0')}
                    </span>
                  </button>
                );
              })}
            </div>
          )}
        </div>

        {/* Chain summary chips */}
        <div className="flex flex-wrap gap-2">
          {chainStats.map(({ chain: ch, count, totalUsd: usd }) => {
            const config = chains[ch];
            return (
              <button
                key={ch}
                onClick={() => setSelectedChain(selectedChain === ch ? 'all' : ch)}
                className={`flex items-center gap-2 px-3 py-2 rounded-xl border transition-all ${
                  selectedChain === ch
                    ? 'border-accent-primary/40 bg-accent-primary/10'
                    : 'border-gray-700/50 bg-gray-800/30 hover:bg-gray-800/60'
                }`}
              >
                <ChainIcon chain={ch as Chain} size="sm" />
                <span className="text-sm font-medium text-white">{config?.name || ch}</span>
                <span className="text-xs text-gray-400">{count}</span>
                {!loadingBalances && (
                  <span className="text-xs font-mono text-gray-400">{formatCurrency(usd.toString())}</span>
                )}
              </button>
            );
          })}
        </div>
      </div>

      {/* Contract cards */}
      {contractsQuery.isLoading ? (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-6">
          {[1, 2, 3].map((i) => (
            <Card key={i} className="p-5">
              <Skeleton className="h-6 w-32 mb-2" />
              <Skeleton className="h-4 w-48 mb-4" />
              <Skeleton className="h-8 w-24 mb-4" />
              <div className="space-y-3">
                {[1, 2].map((j) => (
                  <div key={j} className="flex gap-3">
                    <Skeleton className="w-8 h-8 rounded-full" />
                    <div className="flex-1">
                      <Skeleton className="h-4 w-12 mb-1" />
                      <Skeleton className="h-3 w-20" />
                    </div>
                  </div>
                ))}
              </div>
            </Card>
          ))}
        </div>
      ) : filtered.length > 0 ? (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-6">
          {filtered.map((contract) => {
            const balKey = `${contract.chain}:${contract.address}`;
            return (
              <ContractCard
                key={`${contract.chain}-${contract.type}-${contract.address}`}
                contract={contract}
                balance={balances[balKey] || null}
                isLoadingBalance={loadingBalances}
              />
            );
          })}
        </div>
      ) : (
        <Card className="p-12 text-center">
          <ScrollText className="w-16 h-16 mx-auto mb-4 text-gray-600" />
          <h3 className="text-lg font-bold text-white mb-2">{t('empty.title')}</h3>
          <p className="text-gray-500">{t('empty.description')}</p>
        </Card>
      )}
    </div>
  );
}
