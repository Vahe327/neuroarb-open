import { useState } from 'react';
import { Zap, Wifi, WifiOff, RefreshCw, TrendingUp, Fuel, Target } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { Button } from '@/components/ui/Button';
import Decimal from 'decimal.js';
import { useSonicWebSocket } from '@/lib/hooks/useSonicWebSocket';
import { useSonicStore } from '@/store/sonicStore';
import { SonicParticleBackground } from './components/SonicParticleBackground';
import { SonicPipelineFlow } from './components/SonicPipelineFlow';
import { SonicStatusCard } from './components/SonicStatusCard';
import { SonicOpportunitiesTable } from './components/SonicOpportunitiesTable';
import { SonicExecutionsTable } from './components/SonicExecutionsTable';
import { SonicMempoolFeed } from './components/SonicMempoolFeed';
import { SonicEventsTable } from './components/SonicEventsTable';

type TabMode = 'overview' | 'opportunities' | 'executions' | 'mempool' | 'events';

/** Glowing stat card with glassmorphism */
function GlowStat({
  icon,
  label,
  value,
  subValue,
  color,
}: {
  icon: React.ReactNode;
  label: string;
  value: string;
  subValue?: string;
  color: 'cyan' | 'green' | 'red' | 'purple';
}) {
  const colorMap = {
    cyan: 'from-cyan-500/20 to-cyan-500/5 border-cyan-500/20 shadow-glow-sm',
    green: 'from-emerald-500/20 to-emerald-500/5 border-emerald-500/20 shadow-glow-green',
    red: 'from-red-500/20 to-red-500/5 border-red-500/20',
    purple: 'from-purple-500/20 to-purple-500/5 border-purple-500/20 shadow-glow-purple',
  };
  const textColor = {
    cyan: 'text-cyan-400',
    green: 'text-emerald-400',
    red: 'text-red-400',
    purple: 'text-purple-400',
  };

  return (
    <div className={cn(
      'relative rounded-2xl p-4 sm:p-5',
      'bg-gradient-to-br border backdrop-blur-xl',
      'transition-all duration-500 hover:scale-[1.02]',
      colorMap[color]
    )}>
      <div className="flex items-center gap-2 mb-2">
        {icon}
        <span className="text-xs text-gray-400 font-medium">{label}</span>
      </div>
      <p className={cn('text-xl sm:text-2xl font-bold font-mono', textColor[color])}>
        {value}
      </p>
      {subValue && (
        <p className="text-[10px] text-gray-500 mt-1 font-mono">{subValue}</p>
      )}
    </div>
  );
}

export function SonicPage() {
  const { t } = useTranslation('sonic');
  const [tab, setTab] = useState<TabMode>('overview');
  const { connectionState, forceReconnect } = useSonicWebSocket();
  const pipelineStats = useSonicStore((s) => s.pipelineStats);

  const isConnected = connectionState === 'connected';
  const isReconnecting = connectionState === 'reconnecting' || connectionState === 'connecting';

  const totalProfit = pipelineStats?.totalProfit
    ? new Decimal(pipelineStats.totalProfit).toFixed(4)
    : '0.0000';
  const totalExecuted = pipelineStats?.totalExecuted ?? 0;
  const totalReverts = pipelineStats?.totalReverts ?? 0;
  const successRate = totalExecuted > 0
    ? (((totalExecuted - totalReverts) / totalExecuted) * 100).toFixed(1)
    : '0.0';

  const tabs: { key: TabMode; label: string }[] = [
    { key: 'overview', label: t('tabs.overview') },
    { key: 'opportunities', label: t('tabs.opportunities') },
    { key: 'executions', label: t('tabs.executions') },
    { key: 'mempool', label: t('tabs.mempool') },
    { key: 'events', label: t('tabs.events') },
  ];

  return (
    <div className="relative min-h-[calc(100vh-6rem)]">
      {/* Particle background */}
      <SonicParticleBackground />

      {/* Content (above particles) */}
      <div className="relative z-10 space-y-6">

        {/* Hero header */}
        <div className="relative overflow-hidden rounded-2xl p-6 sm:p-8">
          {/* Gradient background */}
          <div className="absolute inset-0 bg-gradient-to-r from-purple-900/30 via-bg-primary/80 to-cyan-900/30 rounded-2xl" />
          <div className="absolute top-0 left-0 w-full h-[1px] bg-gradient-to-r from-transparent via-purple-500/50 to-transparent" />
          <div className="absolute bottom-0 left-0 w-full h-[1px] bg-gradient-to-r from-transparent via-cyan-500/50 to-transparent" />

          <div className="relative flex flex-col sm:flex-row items-start sm:items-center justify-between gap-4">
            <div className="flex items-center gap-4">
              {/* Animated logo */}
              <div className="relative">
                <div className="w-12 h-12 sm:w-14 sm:h-14 rounded-2xl bg-gradient-to-br from-purple-500 to-cyan-500 flex items-center justify-center animate-glow-pulse">
                  <Zap className="h-6 w-6 sm:h-7 sm:w-7 text-white" />
                </div>
                {/* Outer glow ring */}
                <div className="absolute -inset-1 rounded-2xl bg-gradient-to-br from-purple-500 to-cyan-500 opacity-20 blur-md animate-pulse-slow" />
              </div>
              <div>
                <h1 className="text-xl sm:text-3xl font-bold text-white font-display tracking-tight">
                  {t('title')}
                </h1>
                <p className="text-xs sm:text-sm text-gray-400 mt-0.5">{t('subtitle')}</p>
              </div>
            </div>

            <div className="flex items-center gap-4">
              {/* Connection badge */}
              <div className={cn(
                'flex items-center gap-2 px-3 py-1.5 rounded-full border backdrop-blur-md',
                isConnected
                  ? 'border-emerald-500/30 bg-emerald-500/10'
                  : isReconnecting
                    ? 'border-yellow-500/30 bg-yellow-500/10'
                    : 'border-red-500/30 bg-red-500/10'
              )}>
                {isConnected ? (
                  <Wifi className="h-3.5 w-3.5 text-emerald-400" />
                ) : (
                  <WifiOff className="h-3.5 w-3.5 text-red-400" />
                )}
                <span className={cn(
                  'text-xs font-medium',
                  isConnected ? 'text-emerald-400' : isReconnecting ? 'text-yellow-400' : 'text-red-400'
                )}>
                  {isConnected
                    ? t('connection.connected')
                    : isReconnecting
                      ? t('connection.reconnecting')
                      : t('connection.disconnected')}
                </span>
                {isConnected && (
                  <div className="w-1.5 h-1.5 rounded-full bg-emerald-400 animate-pulse" />
                )}
              </div>

              {!isConnected && (
                <Button variant="ghost" size="sm" onClick={forceReconnect}>
                  <RefreshCw className={cn('h-4 w-4 mr-1', isReconnecting && 'animate-spin')} />
                  {t('connection.reconnect')}
                </Button>
              )}
            </div>
          </div>
        </div>

        {/* Tabs with glow effect */}
        <div className="flex gap-1 p-1 rounded-xl bg-white/[0.02] border border-white/[0.06] backdrop-blur-md w-fit">
          {tabs.map(({ key, label }) => (
            <button
              key={key}
              onClick={() => setTab(key)}
              className={cn(
                'px-4 py-2 rounded-lg text-sm font-medium transition-all duration-300',
                tab === key
                  ? 'bg-gradient-to-r from-purple-500/20 to-cyan-500/20 text-white border border-purple-500/20 shadow-glow-sm'
                  : 'text-gray-500 hover:text-white hover:bg-white/[0.05]'
              )}
            >
              {label}
            </button>
          ))}
        </div>

        {/* Content */}
        {tab === 'overview' && (
          <div className="space-y-6 animate-fade-in">
            {/* Glowing stat cards */}
            <div className="grid grid-cols-1 sm:grid-cols-3 gap-4">
              <GlowStat
                icon={<TrendingUp className="h-4 w-4 text-emerald-400" />}
                label={t('pipeline.totalProfit')}
                value={`$${totalProfit}`}
                subValue={`${totalExecuted - totalReverts} ${t('pipeline.executionsSuccess').toLowerCase()}`}
                color="green"
              />
              <GlowStat
                icon={<Fuel className="h-4 w-4 text-cyan-400" />}
                label={t('pipeline.cycleTime')}
                value={`${pipelineStats?.scanDurationMs ?? 0}ms`}
                subValue={`${pipelineStats?.totalScans ?? 0} ${t('pipeline.scan').toLowerCase()}s`}
                color="cyan"
              />
              <GlowStat
                icon={<Target className="h-4 w-4 text-purple-400" />}
                label={t('pipeline.successRate')}
                value={`${successRate}%`}
                subValue={`${pipelineStats?.totalOppsFound ?? 0} ${t('pipeline.candidatesFound').toLowerCase()}`}
                color="purple"
              />
            </div>

            {/* Bot status */}
            <SonicStatusCard />

            {/* Animated pipeline flow */}
            <SonicPipelineFlow />

            {/* Data tables */}
            <div className="grid grid-cols-1 xl:grid-cols-2 gap-6">
              <SonicOpportunitiesTable />
              <SonicExecutionsTable />
            </div>
          </div>
        )}

        {tab === 'opportunities' && (
          <div className="animate-fade-in">
            <SonicOpportunitiesTable />
          </div>
        )}
        {tab === 'executions' && (
          <div className="animate-fade-in">
            <SonicExecutionsTable />
          </div>
        )}
        {tab === 'mempool' && (
          <div className="animate-fade-in">
            <SonicMempoolFeed />
          </div>
        )}
        {tab === 'events' && (
          <div className="animate-fade-in">
            <SonicEventsTable />
          </div>
        )}
      </div>
    </div>
  );
}
