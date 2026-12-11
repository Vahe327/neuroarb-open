import { useState, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import { cn } from '@/lib/utils/cn';
import { useOpportunities } from '@/lib/hooks/useOpportunities';
import { useScannerStatus } from '@/lib/hooks/useScannerStatus';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Modal } from '@/components/ui/Modal';
import { Skeleton } from '@/components/ui/Skeleton';
import { EmptyState } from '@/components/ui/EmptyState';
import { ChainBadge } from '@/components/common/ChainIcon';
import { TokenIcon } from '@/components/common/TokenIcon';
import { ProfitDisplay } from '@/components/common/PriceDisplay';
import { TimeAgo } from '@/components/common/TimeAgo';
import { ChainFilterPanel, DEXFilterPanel } from '@/components/filters';
import { formatCurrency, formatPercent, formatNumber, getTokenSymbol } from '@/lib/utils/format';
import {
  Sparkles, ArrowRight, Clock, Activity,
  ShieldCheck, Shield, ShieldAlert,
  TrendingUp, Droplets, Fuel, ArrowRightLeft,
  Copy, Info, Zap,
} from 'lucide-react';
import { getAllChains } from '@/config/chains';
import { useOnchainEvalStore } from '@/store/onchainEvalStore';
import type { Chain, Opportunity, ScannerStatus } from '@/types';

// Helpers

function generateOppKey(opp: Opportunity): string {
  const sortedTokens = [...(opp.tokens || [])].sort().join('-');
  const sortedDexes = [...(opp.dexes || [])].sort().join('-');
  return `${opp.chain}:${sortedTokens}:${sortedDexes}:${opp.type}`;
}

function getOpportunityTier(spread: number | string) {
  const s = new Decimal(spread || '0').toNumber();
  if (s >= 3) return { color: '#FF006E', label: 'HOT', glow: 'shadow-[0_0_20px_rgba(255,0,110,0.3)]' };
  if (s >= 2) return { color: '#7B61FF', label: 'PREMIUM', glow: 'shadow-[0_0_15px_rgba(123,97,255,0.2)]' };
  return { color: '#00D4FF', label: 'STANDARD', glow: '' };
}

function getSafetyInfo(score: number) {
  if (score >= 80) return { icon: ShieldCheck, color: '#00FFA3', label: 'Safe' };
  if (score >= 60) return { icon: Shield, color: '#FFB800', label: 'Medium' };
  if (score >= 40) return { icon: ShieldAlert, color: '#FF9500', label: 'Risk' };
  return { icon: ShieldAlert, color: '#FF3B5C', label: 'Dangerous' };
}

function getTypeLabel(type: string) {
  switch (type) {
    case 'direct': case 'two_leg': return { label: 'Direct', color: '#00D4FF' };
    case 'triangular': return { label: 'Triangular', color: '#7B61FF' };
    case 'cross_dex': return { label: 'Cross-DEX', color: '#FF006E' };
    case 'multi_hop': return { label: 'Multi-hop', color: '#FFB800' };
    default: return { label: type, color: '#666' };
  }
}

function copyToClipboard(text: string) {
  navigator.clipboard.writeText(text).catch(() => {});
}

// Scanner Status Card

function ScannerStatusCard({ status }: { status: ScannerStatus }) {
  const { t } = useTranslation('opportunities');

  return (
    <Card className="mb-6">
      <CardHeader>
        <CardTitle className="flex items-center gap-2">
          <Activity className="h-5 w-5 text-accent-primary" />
          {t('scanner.title')}
          {status.running && (
            <span className="w-2 h-2 bg-success rounded-full animate-pulse ml-2" />
          )}
        </CardTitle>
      </CardHeader>
      <div className="px-4 pb-4">
        <div className="grid grid-cols-2 sm:grid-cols-3 md:grid-cols-5 gap-3">
          <div className="text-center p-3 bg-bg-tertiary rounded-xl">
            <p className="text-lg font-bold text-accent-primary font-mono">
              {status.discovery.common_pairs.toLocaleString()}
            </p>
            <p className="text-[10px] text-gray-500 mt-0.5">{t('scanner.arbitragePairs')}</p>
          </div>
          <div className="text-center p-3 bg-bg-tertiary rounded-xl">
            <p className="text-lg font-bold text-white font-mono">
              {formatNumber(status.stats.pools_monitored)}
            </p>
            <p className="text-[10px] text-gray-500 mt-0.5">{t('scanner.pools')}</p>
          </div>
          <div className="text-center p-3 bg-bg-tertiary rounded-xl">
            <p className="text-lg font-bold text-white font-mono">
              {formatNumber(status.stats.price_updates)}
            </p>
            <p className="text-[10px] text-gray-500 mt-0.5">{t('scanner.priceUpdates')}</p>
          </div>
          <div className="text-center p-3 bg-bg-tertiary rounded-xl">
            <p className="text-lg font-bold text-white font-mono">
              {status.stats.average_latency_ms}ms
            </p>
            <p className="text-[10px] text-gray-500 mt-0.5">{t('scanner.latency')}</p>
          </div>
          <div className="text-center p-3 bg-bg-tertiary rounded-xl">
            <p className="text-lg font-bold text-white font-mono">
              {status.active_chains?.length || 0}
            </p>
            <p className="text-[10px] text-gray-500 mt-0.5">{t('scanner.chains')}</p>
          </div>
        </div>
      </div>
    </Card>
  );
}

// On-Chain Eval Helpers

const evalStatusConfig: Record<string, { color: string; label: string; bg: string }> = {
  detected:          { color: '#00BFFF', label: 'FOUND',         bg: 'rgba(0,191,255,0.10)' },
  sim_pass:          { color: '#00FFA3', label: 'SIM OK',          bg: 'rgba(0,255,163,0.10)' },
  sim_fail:          { color: '#FF9500', label: 'SIM FAILED',      bg: 'rgba(255,149,0,0.10)' },
  exec_revert:       { color: '#FF3B5C', label: 'REVERT',          bg: 'rgba(255,59,92,0.10)' },
  tx_sent:           { color: '#00D4FF', label: 'TX SENT',    bg: 'rgba(0,212,255,0.10)' },
  phantom:           { color: '#7B61FF', label: 'PHANTOM',          bg: 'rgba(123,97,255,0.10)' },
  cooldown:          { color: '#666',    label: 'COOLDOWN',         bg: 'rgba(102,102,102,0.10)' },
  blacklisted_token: { color: '#FF6B35', label: 'TOKEN BLACKLISTED',  bg: 'rgba(255,107,53,0.10)' },
  dry_run:           { color: '#8B8B8B', label: 'DRY-RUN',         bg: 'rgba(139,139,139,0.10)' },
  below_min_profit:  { color: '#FFD700', label: 'LOW PROFIT',    bg: 'rgba(255,215,0,0.10)' },
  no_profit:         { color: '#FF4444', label: 'NO PROFIT',     bg: 'rgba(255,68,68,0.10)' },
};

function getEvalStatusInfo(status: string) {
  return evalStatusConfig[status] ?? { color: '#444', label: 'NOT EVALUATED', bg: 'rgba(68,68,68,0.10)' };
}

/** Small colored dot indicating on-chain eval status on the opportunity card */
function OnchainDot({ chain, tokens }: { chain: string; tokens: string[] }) {
  const latest = useOnchainEvalStore((s) => s.getLatest(chain, tokens));
  if (!latest) return null;
  const info = getEvalStatusInfo(latest.status);
  return (
    <span
      className="w-2 h-2 rounded-full flex-shrink-0"
      style={{ backgroundColor: info.color }}
      title={`On-chain: ${info.label}`}
    />
  );
}

/** On-chain evaluation section inside the opportunity detail modal */
function OnchainStatusSection({ chain, tokens }: { chain: string; tokens: string[] }) {
  const latest = useOnchainEvalStore((s) => s.getLatest(chain, tokens));
  const history = useOnchainEvalStore((s) => s.getHistory(chain, tokens));

  if (!latest) {
    return (
      <div className="bg-bg-tertiary rounded-xl p-4">
        <p className="text-sm font-semibold text-white mb-2 flex items-center gap-2">
          <Zap className="h-4 w-4 text-gray-500" />
          On-Chain status
        </p>
        <p className="text-xs text-gray-500">Not evaluated by the on-chain executor</p>
      </div>
    );
  }

  const info = getEvalStatusInfo(latest.status);
  const pipelineLabels: Record<string, string> = {
    block_scan: 'Block scan',
    event_scan: 'Event scan',
    detector: 'Detector',
    mempool: 'Mempool',
  };

  return (
    <div className="bg-bg-tertiary rounded-xl p-4">
      <p className="text-sm font-semibold text-white mb-3 flex items-center gap-2">
        <Zap className="h-4 w-4 text-accent-primary" />
        On-Chain status
      </p>

      {/* Status badge */}
      <div className="flex items-center gap-3 mb-3">
        <span
          className="text-xs font-bold px-2.5 py-1 rounded-lg"
          style={{ backgroundColor: info.bg, color: info.color }}
        >
          {info.label}
        </span>
        <span className="text-[10px] text-gray-500">
          Block #{latest.blockNum}
        </span>
        <span className="text-[10px] text-gray-500">
          {pipelineLabels[latest.pipeline] ?? latest.pipeline}
        </span>
        {latest.simDurationMs ? (
          <span className="text-[10px] text-gray-500">{latest.simDurationMs}ms</span>
        ) : null}
      </div>

      {/* Failure reason */}
      {latest.reason && (latest.status === 'sim_fail' || latest.status === 'exec_revert' || latest.status === 'phantom') && (
        <div className="bg-[#FF3B5C10] border border-[#FF3B5C30] rounded-lg px-3 py-2 mb-3">
          <p className="text-xs text-[#FF3B5C] font-mono break-all">{latest.reason}</p>
        </div>
      )}

      {/* Profit comparison grid */}
      <div className="grid grid-cols-2 sm:grid-cols-4 gap-2 mb-3">
        {latest.graphProfitUsd && (
          <div className="bg-white/[0.03] rounded-lg px-2.5 py-2">
            <p className="text-[10px] text-gray-500 mb-0.5">Go estimate</p>
            <p className="font-mono text-xs text-white">${latest.graphProfitUsd}</p>
          </div>
        )}
        {latest.simProfitUsd && (
          <div className="bg-white/[0.03] rounded-lg px-2.5 py-2">
            <p className="text-[10px] text-gray-500 mb-0.5">eth_call</p>
            <p className="font-mono text-xs text-white">${latest.simProfitUsd}</p>
          </div>
        )}
        {latest.gasCostUsd && (
          <div className="bg-white/[0.03] rounded-lg px-2.5 py-2">
            <p className="text-[10px] text-gray-500 mb-0.5">Gas</p>
            <p className="font-mono text-xs text-gray-400">${latest.gasCostUsd}</p>
          </div>
        )}
        {latest.netProfitUsd && (
          <div className="bg-white/[0.03] rounded-lg px-2.5 py-2">
            <p className="text-[10px] text-gray-500 mb-0.5">Net</p>
            <p className={cn(
              'font-mono text-xs font-bold',
              parseFloat(latest.netProfitUsd) > 0 ? 'text-success' : 'text-[#FF3B5C]'
            )}>
              ${latest.netProfitUsd}
            </p>
          </div>
        )}
      </div>

      {/* Min profit + flash loan info */}
      <div className="flex flex-wrap gap-3 text-[10px] text-gray-500 mb-3">
        {latest.minProfitUsd && (
          <span>Min. profit: <span className="text-gray-400 font-mono">${latest.minProfitUsd}</span></span>
        )}
        {latest.flashSource && (
          <span>Flash: <span className="text-gray-400">{latest.flashSource}</span></span>
        )}
        {latest.flashToken && (
          <span>Token: <span className="text-gray-400">{latest.flashToken}</span></span>
        )}
        {latest.flashAmountUsd && (
          <span>Amount: <span className="text-gray-400 font-mono">${latest.flashAmountUsd}</span></span>
        )}
      </div>

      {/* Timeline dots (last 10 evaluations) */}
      {history.length > 1 && (
        <div className="flex items-center gap-1">
          <span className="text-[10px] text-gray-600 mr-1">History:</span>
          {history.map((evt, i) => {
            const dotInfo = getEvalStatusInfo(evt.status);
            return (
              <span
                key={i}
                className="w-2.5 h-2.5 rounded-full"
                style={{ backgroundColor: dotInfo.color }}
                title={`${dotInfo.label} — block #${evt.blockNum}${evt.reason ? ': ' + evt.reason : ''}`}
              />
            );
          })}
        </div>
      )}
    </div>
  );
}

// Opportunity Card

function OpportunityCard({
  opportunity,
  index,
  onClick,
}: {
  opportunity: Opportunity;
  index: number;
  onClick: () => void;
}) {
  const tier = getOpportunityTier(opportunity.spreadPercent);
  const safety = getSafetyInfo(opportunity.safetyScore);
  const SafetyIcon = safety.icon;
  const typeInfo = getTypeLabel(opportunity.type);

  const timeLeft = new Date(opportunity.expiresAt).getTime() - Date.now();
  const isExpiringSoon = timeLeft > 0 && timeLeft < 60000;

  // Token symbols (backend now sends resolved symbols in tokens[])
  const symbols = (opportunity.tokens ?? []).map(t => getTokenSymbol(t));
  const addresses = opportunity.tokenAddresses ?? opportunity.tokens ?? [];

  return (
    <div
      className={cn(
        'opacity-0 animate-slide-up cursor-pointer group',
        'rounded-2xl border border-white/[0.06] bg-white/[0.02]',
        'hover:border-white/[0.12] hover:bg-white/[0.04]',
        'transition-all duration-300',
        tier.glow,
      )}
      style={{ animationDelay: `${index * 40}ms`, animationFillMode: 'forwards' }}
      onClick={onClick}
    >
      {/* Top color accent */}
      <div
        className="h-[2px] rounded-t-2xl"
        style={{ background: `linear-gradient(90deg, ${tier.color}00, ${tier.color}, ${tier.color}00)` }}
      />

      <div className="p-4">
        {/* Row 1: Tokens + Spread */}
        <div className="flex items-center justify-between mb-3">
          <div className="flex items-center gap-3 min-w-0 flex-1">
            {/* Token icons stacked */}
            <div className="flex items-center flex-shrink-0">
              {symbols.slice(0, 4).map((sym, i) => (
                <div
                  key={i}
                  className={cn('relative', i > 0 && '-ml-2')}
                  style={{ zIndex: 10 - i }}
                >
                  <TokenIcon
                    symbol={sym}
                    chain={opportunity.chain}
                    address={addresses[i]}
                    size="sm"
                    className="ring-2 ring-[#0D0F14]"
                  />
                </div>
              ))}
            </div>

            {/* Token path */}
            <div className="min-w-0">
              <div className="flex items-center gap-1 flex-wrap">
                {symbols.map((sym, i) => (
                  <span key={i} className="flex items-center gap-0.5">
                    <span className="font-semibold text-white text-[13px]">{sym}</span>
                    {i < symbols.length - 1 && (
                      <ArrowRight className="h-3 w-3 text-gray-600 flex-shrink-0" />
                    )}
                  </span>
                ))}
              </div>
              <div className="flex items-center gap-1.5 mt-0.5">
                <ChainBadge chain={opportunity.chain} className="scale-[0.8] origin-left" />
                <span className="text-[11px] text-gray-500 truncate">
                  {opportunity.dexes?.join(' → ')}
                </span>
              </div>
            </div>
          </div>

          {/* Spread */}
          <div className="text-right flex-shrink-0 ml-2">
            <p
              className="text-xl font-bold font-mono leading-none"
              style={{ color: tier.color }}
            >
              {formatPercent(opportunity.spreadPercent)}
            </p>
            <p className="text-[10px] text-gray-600 mt-0.5">spread</p>
          </div>
        </div>

        {/* Row 2: Stats grid */}
        <div className="grid grid-cols-2 sm:grid-cols-4 gap-2 mb-3">
          <div className="bg-white/[0.03] rounded-lg px-2 py-1.5">
            <p className="text-[10px] text-gray-500 mb-0.5 flex items-center gap-1">
              <TrendingUp className="h-2.5 w-2.5" />
              Profit
            </p>
            <ProfitDisplay value={opportunity.netProfitUsd} size="sm" />
          </div>
          <div className="bg-white/[0.03] rounded-lg px-2 py-1.5">
            <p className="text-[10px] text-gray-500 mb-0.5 flex items-center gap-1">
              <ArrowRightLeft className="h-2.5 w-2.5" />
              Amount
            </p>
            <p className="font-mono text-accent-primary text-xs">
              {formatCurrency(opportunity.tradeAmountUsd || '0', { compact: true })}
            </p>
          </div>
          <div className="bg-white/[0.03] rounded-lg px-2 py-1.5">
            <p className="text-[10px] text-gray-500 mb-0.5 flex items-center gap-1">
              <Droplets className="h-2.5 w-2.5" />
              Liq.
            </p>
            <p className="font-mono text-white text-xs">
              {formatCurrency(opportunity.liquidityUsd, { compact: true })}
            </p>
          </div>
          <div className="bg-white/[0.03] rounded-lg px-2 py-1.5">
            <p className="text-[10px] text-gray-500 mb-0.5 flex items-center gap-1">
              <Fuel className="h-2.5 w-2.5" />
              Gas
            </p>
            <p className="font-mono text-gray-400 text-xs">
              {formatCurrency(opportunity.gasCostUsd)}
            </p>
          </div>
        </div>

        {/* Row 3: Footer */}
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-3">
            {/* Safety badge */}
            <div
              className="flex items-center gap-1 text-[11px] font-medium px-1.5 py-0.5 rounded-md"
              style={{ backgroundColor: `${safety.color}12`, color: safety.color }}
            >
              <SafetyIcon className="h-3 w-3" />
              <span>{opportunity.safetyScore}</span>
            </div>

            {/* On-chain eval dot */}
            <OnchainDot chain={opportunity.chain} tokens={opportunity.tokens ?? []} />

            {/* Type badge */}
            <span
              className="text-[10px] font-medium px-1.5 py-0.5 rounded-md"
              style={{ backgroundColor: `${typeInfo.color}12`, color: typeInfo.color }}
            >
              {typeInfo.label}
            </span>

            {/* Tier badge */}
            <span
              className="text-[10px] font-bold px-1.5 py-0.5 rounded-md"
              style={{ backgroundColor: `${tier.color}12`, color: tier.color }}
            >
              {tier.label}
            </span>
          </div>

          <div className="flex items-center gap-1.5 text-[11px] text-gray-500">
            <Clock className="h-3 w-3" />
            {isExpiringSoon ? (
              <span className="text-warning">Expiring!</span>
            ) : (
              <TimeAgo date={opportunity.timestamp} />
            )}
          </div>
        </div>
      </div>
    </div>
  );
}

// Opportunity Detail Modal

function OpportunityDetailModal({
  opportunity,
  isOpen,
  onClose,
}: {
  opportunity: Opportunity | null;
  isOpen: boolean;
  onClose: () => void;
}) {
  if (!opportunity) return null;

  const tier = getOpportunityTier(opportunity.spreadPercent);
  const safety = getSafetyInfo(opportunity.safetyScore);
  const SafetyIcon = safety.icon;
  const typeInfo = getTypeLabel(opportunity.type);
  const symbols = (opportunity.tokens ?? []).map(t => getTokenSymbol(t));
  const addresses = opportunity.tokenAddresses ?? opportunity.tokens ?? [];
  const path = opportunity.path ?? [];
  const gasCost = new Decimal(opportunity.gasCostUsd || '0');

  return (
    <Modal isOpen={isOpen} onClose={onClose} size="xl">
      <div className="space-y-5">
        {/* Header: Token route + spread */}
        <div className="flex items-center justify-between gap-3">
          <div className="flex items-center gap-2 sm:gap-4 min-w-0">
            <div className="flex items-center flex-shrink-0">
              {symbols.slice(0, 5).map((sym, i) => (
                <div
                  key={i}
                  className={cn('relative', i > 0 && '-ml-3')}
                  style={{ zIndex: 10 - i }}
                >
                  <TokenIcon
                    symbol={sym}
                    chain={opportunity.chain}
                    address={addresses[i]}
                    size="lg"
                    className="ring-2 ring-[#1A1D24]"
                  />
                </div>
              ))}
            </div>
            <div className="min-w-0">
              <div className="flex items-center gap-1 sm:gap-1.5 flex-wrap">
                {symbols.map((sym, i) => (
                  <span key={i} className="flex items-center gap-0.5 sm:gap-1">
                    <span className="font-bold text-white text-sm sm:text-lg">{sym}</span>
                    {i < symbols.length - 1 && (
                      <ArrowRight className="h-3 w-3 sm:h-4 sm:w-4 text-gray-500 flex-shrink-0" />
                    )}
                  </span>
                ))}
              </div>
              <div className="flex items-center gap-2 mt-1 flex-wrap">
                <ChainBadge chain={opportunity.chain} />
                <span
                  className="text-[10px] sm:text-xs font-medium px-1.5 sm:px-2 py-0.5 rounded-md"
                  style={{ backgroundColor: `${typeInfo.color}15`, color: typeInfo.color }}
                >
                  {typeInfo.label}
                </span>
              </div>
            </div>
          </div>
          <div className="text-right flex-shrink-0">
            <p className="text-2xl sm:text-3xl font-bold font-mono" style={{ color: tier.color }}>
              {formatPercent(opportunity.spreadPercent)}
            </p>
            <span
              className="text-[10px] sm:text-xs font-bold px-1.5 sm:px-2 py-0.5 rounded-md"
              style={{ backgroundColor: `${tier.color}15`, color: tier.color }}
            >
              {tier.label}
            </span>
          </div>
        </div>

        {/* Summary stats row */}
        <div className="grid grid-cols-2 sm:grid-cols-4 gap-3">
          <div className="bg-bg-tertiary rounded-xl p-3 text-center">
            <ProfitDisplay value={opportunity.netProfitUsd} size="lg" />
            <p className="text-[10px] text-gray-500 mt-1">Net profit</p>
          </div>
          <div className="bg-bg-tertiary rounded-xl p-3 text-center">
            <p className="font-mono text-accent-primary text-lg font-bold">
              {formatCurrency(opportunity.tradeAmountUsd || '0', { compact: true })}
            </p>
            <p className="text-[10px] text-gray-500 mt-1">Trade amount</p>
          </div>
          <div className="bg-bg-tertiary rounded-xl p-3 text-center">
            <p className="font-mono text-white text-lg font-bold">
              {formatCurrency(opportunity.liquidityUsd, { compact: true })}
            </p>
            <p className="text-[10px] text-gray-500 mt-1">Liquidity</p>
          </div>
          <div className="bg-bg-tertiary rounded-xl p-3 text-center">
            <p className="font-mono text-gray-300 text-lg font-bold">
              {formatCurrency(gasCost.toString())}
            </p>
            <p className="text-[10px] text-gray-500 mt-1">Gas</p>
          </div>
        </div>

        {/* PER-DEX COMPARISON — main focus*/}
        <div className="bg-bg-tertiary rounded-xl p-4">
          <p className="text-sm font-semibold text-white mb-4 flex items-center gap-2">
            <ArrowRightLeft className="h-4 w-4 text-accent-primary" />
            Prices on exchanges
          </p>

          {path.length > 0 ? (
            <div className="space-y-4">
              {path.map((leg, i) => {
                const inSym = leg.tokenInSymbol || getTokenSymbol(leg.tokenIn);
                const outSym = leg.tokenOutSymbol || getTokenSymbol(leg.tokenOut);
                const feePercent = leg.poolFee > 0 ? (leg.poolFee / 100).toFixed(2) : null;
                const priceVal = leg.price && leg.price !== '0' ? new Decimal(leg.price) : null;

                return (
                  <div
                    key={i}
                    className="rounded-xl border border-white/[0.06] bg-white/[0.02] overflow-hidden"
                  >
                    {/* DEX header */}
                    <div className="flex items-center justify-between px-3 sm:px-4 py-2.5 bg-white/[0.03] gap-2">
                      <div className="flex items-center gap-2 min-w-0">
                        <div className="w-6 h-6 sm:w-7 sm:h-7 rounded-lg bg-accent-primary/15 text-accent-primary flex items-center justify-center text-xs font-bold flex-shrink-0">
                          {i + 1}
                        </div>
                        <span className="text-sm font-semibold text-accent-primary truncate">{leg.dex}</span>
                      </div>
                      {feePercent && (
                        <span className="text-[10px] sm:text-xs text-gray-400 font-mono bg-white/[0.05] px-1.5 sm:px-2 py-0.5 rounded flex-shrink-0">
                          {feePercent}%
                        </span>
                      )}
                    </div>

                    {/* DEX details */}
                    <div className="px-3 sm:px-4 py-3">
                      {/* Token pair + price */}
                      <div className="flex items-center mb-2 min-w-0">
                        <div className="flex items-center gap-1.5 sm:gap-2 flex-wrap">
                          <TokenIcon symbol={inSym} chain={opportunity.chain} address={leg.tokenIn} size="sm" />
                          <span className="text-xs sm:text-sm font-medium text-white">{inSym}</span>
                          <ArrowRight className="h-3 w-3 sm:h-3.5 sm:w-3.5 text-gray-500 flex-shrink-0" />
                          <TokenIcon symbol={outSym} chain={opportunity.chain} address={leg.tokenOut} size="sm" />
                          <span className="text-xs sm:text-sm font-medium text-white">{outSym}</span>
                        </div>
                      </div>

                      {/* Price row */}
                      {priceVal && (
                        <div className="grid grid-cols-1 sm:grid-cols-2 gap-2 sm:gap-3 mt-3">
                          <div className="bg-white/[0.03] rounded-lg p-2 sm:p-2.5">
                            <p className="text-[10px] text-gray-500 mb-1">Price</p>
                            <p className="text-sm font-mono text-white font-bold truncate">
                              {priceVal.toFixed(priceVal.lt(1) ? 8 : 4)}
                            </p>
                            <p className="text-[10px] text-gray-600 mt-0.5 truncate">
                              1 {inSym} = {priceVal.toFixed(priceVal.lt(1) ? 6 : 2)} {outSym}
                            </p>
                          </div>
                          {feePercent && (
                            <div className="bg-white/[0.03] rounded-lg p-2 sm:p-2.5">
                              <p className="text-[10px] text-gray-500 mb-1">Pool fee</p>
                              <p className="text-sm font-mono text-warning font-bold">{feePercent}%</p>
                              <p className="text-[10px] text-gray-600 mt-0.5">
                                {leg.poolFee} bps
                              </p>
                            </div>
                          )}
                        </div>
                      )}

                      {leg.priceImpact && (
                        <div className="mt-2 flex items-center justify-between text-xs">
                          <span className="text-gray-500">Price impact</span>
                          <span className="font-mono text-warning">
                            {formatPercent(leg.priceImpact)}
                          </span>
                        </div>
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          ) : (
            /* Fallback: DEX list when no path legs */
            <div className="space-y-3">
              {(opportunity.dexes ?? []).map((dex, i) => (
                <div
                  key={i}
                  className="rounded-xl border border-white/[0.06] bg-white/[0.02] p-3 sm:p-4"
                >
                  <div className="flex items-center justify-between gap-2">
                    <div className="flex items-center gap-2 sm:gap-3 min-w-0">
                      <div className="w-6 h-6 sm:w-7 sm:h-7 rounded-lg bg-accent-primary/15 text-accent-primary flex items-center justify-center text-xs font-bold flex-shrink-0">
                        {i + 1}
                      </div>
                      <span className="text-sm font-semibold text-accent-primary truncate">{dex}</span>
                    </div>
                    <div className="flex items-center gap-1.5 sm:gap-2 flex-shrink-0">
                      {symbols[i] && (
                        <>
                          <TokenIcon symbol={symbols[i]} chain={opportunity.chain} address={addresses[i]} size="xs" />
                          <span className="text-xs sm:text-sm text-white">{symbols[i]}</span>
                          <ArrowRight className="h-3 w-3 text-gray-600 flex-shrink-0" />
                          <TokenIcon symbol={symbols[i + 1] || symbols[0]} chain={opportunity.chain} address={addresses[i + 1] || addresses[0]} size="xs" />
                          <span className="text-xs sm:text-sm text-white">{symbols[i + 1] || symbols[0]}</span>
                        </>
                      )}
                    </div>
                  </div>
                </div>
              ))}
            </div>
          )}
        </div>

        {/* Token addresses */}
        {addresses.length > 0 && (addresses[0]?.startsWith('0x') || addresses[0]?.startsWith('EQ')) && (
          <div className="bg-bg-tertiary rounded-xl p-4">
            <p className="text-sm font-medium text-white mb-3 flex items-center gap-2">
              <Info className="h-4 w-4 text-gray-400" />
              Token addresses
            </p>
            <div className="space-y-2">
              {symbols.map((sym, i) => (
                <div key={i} className="flex items-center justify-between gap-2">
                  <div className="flex items-center gap-2 flex-shrink-0">
                    <TokenIcon symbol={sym} chain={opportunity.chain} address={addresses[i]} size="xs" />
                    <span className="text-xs sm:text-sm text-white font-medium">{sym}</span>
                  </div>
                  <div className="flex items-center gap-1.5 min-w-0">
                    <span className="text-[10px] sm:text-xs text-gray-500 font-mono truncate">
                      {addresses[i]?.slice(0, 6)}...{addresses[i]?.slice(-4)}
                    </span>
                    <button
                      onClick={(e) => { e.stopPropagation(); copyToClipboard(addresses[i] || ''); }}
                      className="p-1 hover:bg-white/10 rounded transition-colors flex-shrink-0"
                    >
                      <Copy className="h-3 w-3 text-gray-500" />
                    </button>
                  </div>
                </div>
              ))}
            </div>
          </div>
        )}

        {/* On-Chain Evaluation Status */}
        <OnchainStatusSection chain={opportunity.chain} tokens={opportunity.tokens ?? []} />

        {/* Footer: Safety + Timing */}
        <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
          <div className="bg-bg-tertiary rounded-xl p-3">
            <div className="flex items-center gap-2">
              <SafetyIcon className="h-4 w-4" style={{ color: safety.color }} />
              <span className="text-lg font-bold font-mono" style={{ color: safety.color }}>
                {opportunity.safetyScore}
              </span>
              <span className="text-xs" style={{ color: safety.color }}>{safety.label}</span>
            </div>
            <div className="mt-1.5 h-1 bg-white/5 rounded-full overflow-hidden">
              <div
                className="h-full rounded-full"
                style={{
                  width: `${opportunity.safetyScore}%`,
                  background: `linear-gradient(90deg, ${safety.color}80, ${safety.color})`,
                }}
              />
            </div>
          </div>
          <div className="bg-bg-tertiary rounded-xl p-3">
            <p className="text-[10px] text-gray-500 mb-1">Detected</p>
            <TimeAgo date={opportunity.timestamp} />
          </div>
          <div className="bg-bg-tertiary rounded-xl p-3">
            <p className="text-[10px] text-gray-500 mb-1">Expires</p>
            <TimeAgo date={opportunity.expiresAt} />
          </div>
        </div>
      </div>
    </Modal>
  );
}

// Main Page

export function OpportunitiesPage() {
  const { t } = useTranslation('opportunities');
  const { t: tc } = useTranslation('common');
  const [selectedChains, setSelectedChains] = useState<Chain[]>(() => getAllChains() as Chain[]);
  const [selectedOppKey, setSelectedOppKey] = useState<string | null>(null);
  const { opportunities, isLoading, isError, refetch } = useOpportunities();
  const { status: scannerStatus } = useScannerStatus();

  const handleChainsChange = useCallback((chains: Chain[]) => {
    setSelectedChains(chains);
  }, []);

  // Filter by selected chains and sort by net profit (highest first)
  const filteredOpportunities = (selectedChains.length === Object.keys(getAllChains()).length
    ? opportunities
    : opportunities.filter((o) => selectedChains.includes(o.chain))
  ).sort((a, b) => new Decimal(b.netProfitUsd || '0').minus(new Decimal(a.netProfitUsd || '0')).toNumber());

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-xl sm:text-2xl font-bold text-white flex items-center gap-2">
            {t('title')}
            {filteredOpportunities.length > 0 && (
              <span className="w-2 h-2 bg-success rounded-full animate-pulse" />
            )}
          </h1>
          <p className="text-gray-500 mt-1">{t('subtitle')}</p>
        </div>
        <div className="text-sm text-gray-500">
          {filteredOpportunities.length} {t('live').toLowerCase()}
        </div>
      </div>

      {/* Scanner Status */}
      {scannerStatus && <ScannerStatusCard status={scannerStatus} />}

      {/* Collapsible Filters */}
      <div className="space-y-3">
        <ChainFilterPanel
          selectedChains={selectedChains}
          onChainsChange={handleChainsChange}
          scannerStatus={scannerStatus}
        />
        <DEXFilterPanel scannerStatus={scannerStatus} />
      </div>

      {/* Opportunities grid */}
      {isLoading && opportunities.length === 0 ? (
        <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-5">
          {Array.from({ length: 6 }).map((_, i) => (
            <div key={i} className="rounded-2xl border border-white/[0.06] bg-white/[0.02] p-4">
              <div className="flex items-center gap-3 mb-3">
                <div className="flex -space-x-2">
                  <Skeleton className="w-6 h-6 rounded-full" />
                  <Skeleton className="w-6 h-6 rounded-full" />
                </div>
                <div className="flex-1">
                  <Skeleton className="h-4 w-32 mb-1" />
                  <Skeleton className="h-3 w-24" />
                </div>
                <Skeleton className="h-6 w-16" />
              </div>
              <div className="grid grid-cols-4 gap-2 mb-3">
                {Array.from({ length: 4 }).map((_, j) => (
                  <Skeleton key={j} className="h-12 rounded-lg" />
                ))}
              </div>
              <Skeleton className="h-5 w-full" />
            </div>
          ))}
        </div>
      ) : isError ? (
        <EmptyState
          title={tc('error')}
          description={t('empty.description')}
          action={{ label: tc('refresh'), onClick: refetch }}
        />
      ) : filteredOpportunities.length === 0 ? (
        <EmptyState
          icon={<Sparkles className="h-12 w-12" />}
          title={t('empty.title')}
          description={t('empty.description')}
        />
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-5">
          {filteredOpportunities.map((opp, index) => (
            <OpportunityCard
              key={generateOppKey(opp)}
              opportunity={opp}
              index={index}
              onClick={() => setSelectedOppKey(generateOppKey(opp))}
            />
          ))}
        </div>
      )}

      {/* Detail Modal — always shows the latest version of the selected opportunity */}
      <OpportunityDetailModal
        opportunity={selectedOppKey ? opportunities.find((o) => generateOppKey(o) === selectedOppKey) ?? null : null}
        isOpen={!!selectedOppKey}
        onClose={() => setSelectedOppKey(null)}
      />
    </div>
  );
}
