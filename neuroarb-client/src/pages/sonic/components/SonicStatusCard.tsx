import { useTranslation } from 'react-i18next';
import { Zap, Wallet, Database, Clock, FileCode2 } from 'lucide-react';
import { cn } from '@/lib/utils/cn';
import { useSonicStore } from '@/store/sonicStore';
import Decimal from 'decimal.js';

function formatUptime(seconds: number): string {
  const d = Math.floor(seconds / 86400);
  const h = Math.floor((seconds % 86400) / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  if (d > 0) return `${d}d ${h}h`;
  if (h > 0) return `${h}h ${m}m`;
  return `${m}m`;
}

function shortenAddress(addr: string): string {
  if (!addr || addr.length < 10) return addr || '—';
  return `${addr.slice(0, 6)}...${addr.slice(-4)}`;
}

function formatBalance(raw: string): string {
  if (!raw || raw === '0' || raw === '') return '0.0000';
  try {
    const d = new Decimal(raw);
    if (d.lt('0.0001') && d.gt(0)) return d.toSignificantDigits(4).toString();
    return d.toFixed(4);
  } catch {
    return raw;
  }
}

interface InfoCellProps {
  icon: React.ReactNode;
  label: string;
  value: string;
  mono?: boolean;
}

function InfoCell({ icon, label, value, mono }: InfoCellProps) {
  return (
    <div className="flex items-center gap-3 px-4 py-3 rounded-xl bg-white/[0.02] border border-white/[0.04]">
      <div className="w-8 h-8 rounded-lg bg-white/[0.05] flex items-center justify-center shrink-0">
        {icon}
      </div>
      <div className="min-w-0">
        <p className="text-[10px] text-gray-500 uppercase tracking-wider">{label}</p>
        <p className={cn('text-sm text-white truncate', mono && 'font-mono')}>{value}</p>
      </div>
    </div>
  );
}

// Token symbol color mapping for visual distinction
const tokenColors: Record<string, string> = {
  wS: 'text-purple-400',
  S: 'text-purple-400',
  stS: 'text-purple-300',
  wOS: 'text-purple-200',
  USDC: 'text-blue-400',
  USDT: 'text-green-400',
  scUSD: 'text-emerald-400',
  WETH: 'text-blue-300',
  WBTC: 'text-orange-400',
  scETH: 'text-blue-200',
  BEETS: 'text-orange-300',
  SHADOW: 'text-gray-300',
};

export function SonicStatusCard() {
  const { t } = useTranslation('sonic');
  const botStatus = useSonicStore((s) => s.botStatus);
  const pipelineStats = useSonicStore((s) => s.pipelineStats);

  const isRunning = botStatus?.running ?? false;
  const isPaused = botStatus?.paused ?? false;

  const statusLabel = !botStatus
    ? t('status.stopped')
    : isPaused
      ? t('status.paused')
      : isRunning
        ? t('status.running')
        : t('status.stopped');

  const statusColor = !botStatus
    ? 'text-gray-500 border-gray-500/20 bg-gray-500/5'
    : isPaused
      ? 'text-yellow-400 border-yellow-500/20 bg-yellow-500/5'
      : isRunning
        ? 'text-emerald-400 border-emerald-500/20 bg-emerald-500/5'
        : 'text-red-400 border-red-500/20 bg-red-500/5';

  const statusDot = !botStatus
    ? 'bg-gray-500'
    : isPaused
      ? 'bg-yellow-400'
      : isRunning
        ? 'bg-emerald-500'
        : 'bg-red-500';

  const uptimeSecs = botStatus?.startedAt
    ? Math.floor(Date.now() / 1000) - botStatus.startedAt
    : 0;

  const contractTokens = botStatus?.contractTokens ?? [];

  return (
    <div className={cn(
      'relative rounded-2xl p-5',
      'bg-gradient-to-br from-white/[0.03] to-white/[0.01]',
      'border border-white/[0.06] backdrop-blur-xl',
    )}>
      <div className="flex items-center justify-between mb-4">
        <div className="flex items-center gap-2">
          <Zap className="h-4 w-4 text-purple-400" />
          <h3 className="text-sm font-semibold text-white/80">{t('status.title')}</h3>
        </div>
        <div className={cn(
          'flex items-center gap-2 px-3 py-1 rounded-full border text-xs font-medium',
          statusColor
        )}>
          <div className={cn('w-2 h-2 rounded-full', statusDot, isRunning && !isPaused && 'animate-pulse')} />
          {statusLabel}
        </div>
      </div>

      {/* Wallet info */}
      <div className="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-5 gap-2 mb-4">
        <InfoCell
          icon={<Wallet className="h-4 w-4 text-cyan-400" />}
          label={t('status.wallet')}
          value={shortenAddress(botStatus?.wallet ?? '')}
          mono
        />
        <InfoCell
          icon={<span className="text-xs font-bold text-purple-400">S</span>}
          label={t('status.balanceS')}
          value={formatBalance(botStatus?.balanceS ?? '0')}
          mono
        />
        <InfoCell
          icon={<span className="text-xs font-bold text-cyan-400">wS</span>}
          label={t('status.balanceWS')}
          value={formatBalance(botStatus?.balanceWS ?? '0')}
          mono
        />
        <InfoCell
          icon={<Database className="h-4 w-4 text-yellow-400" />}
          label={t('status.pools')}
          value={`${(pipelineStats?.poolsActive ?? 0).toLocaleString()} / ${(pipelineStats?.poolsTotal ?? 0).toLocaleString()}`}
        />
        <InfoCell
          icon={<Clock className="h-4 w-4 text-emerald-400" />}
          label={t('status.uptime')}
          value={uptimeSecs > 0 ? formatUptime(uptimeSecs) : '—'}
        />
      </div>

      {/* Contract balances */}
      <div className={cn(
        'rounded-xl p-4',
        'bg-gradient-to-br from-white/[0.02] to-white/[0.005]',
        'border border-white/[0.04]',
      )}>
        <div className="flex items-center gap-2 mb-3">
          <FileCode2 className="h-4 w-4 text-orange-400" />
          <span className="text-xs font-semibold text-white/70">
            Contract {shortenAddress(botStatus?.contract ?? '')}
          </span>
        </div>

        {/* Native S on contract */}
        <div className="grid grid-cols-2 sm:grid-cols-4 lg:grid-cols-6 gap-2">
          <div className="flex items-center gap-2 px-3 py-2 rounded-lg bg-white/[0.02]">
            <span className="text-[10px] text-purple-400 font-bold w-10">S</span>
            <span className="text-xs text-white font-mono">{formatBalance(botStatus?.contractBalanceS ?? '0')}</span>
          </div>

          {/* All ERC20 tokens on contract */}
          {contractTokens.map((tok) => (
            <div key={tok.symbol} className="flex items-center gap-2 px-3 py-2 rounded-lg bg-white/[0.02]">
              <span className={cn('text-[10px] font-bold w-10 truncate', tokenColors[tok.symbol] || 'text-gray-400')}>
                {tok.symbol}
              </span>
              <span className="text-xs text-white font-mono">{formatBalance(tok.balance)}</span>
            </div>
          ))}

          {contractTokens.length === 0 && !botStatus?.contractBalanceS && (
            <div className="col-span-full text-center text-xs text-gray-600 py-2">—</div>
          )}
        </div>
      </div>
    </div>
  );
}
