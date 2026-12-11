import { useTranslation } from 'react-i18next';
import { Search, Filter, Cpu, Send, CheckCircle, XCircle } from 'lucide-react';
import { cn } from '@/lib/utils/cn';
import { useSonicStore } from '@/store/sonicStore';

interface FlowNodeProps {
  icon: React.ReactNode;
  label: string;
  value: number;
  gradient: string;
  glowColor: string;
  isActive: boolean;
}

function FlowNode({ icon, label, value, gradient, glowColor, isActive }: FlowNodeProps) {
  return (
    <div className="flex flex-col items-center gap-2 relative">
      {/* Glow ring */}
      <div className={cn(
        'absolute -inset-2 rounded-2xl opacity-0 blur-xl transition-opacity duration-1000',
        isActive && 'opacity-30',
        glowColor
      )} />

      {/* Node */}
      <div className={cn(
        'relative w-16 h-16 sm:w-20 sm:h-20 rounded-2xl flex items-center justify-center',
        'border border-white/10 backdrop-blur-md',
        'transition-all duration-500',
        gradient,
        isActive && 'shadow-glow-sm scale-105'
      )}>
        {icon}
      </div>
      <span className="text-xs text-gray-400 font-medium">{label}</span>
      <span className={cn(
        'text-lg sm:text-xl font-bold font-mono transition-colors duration-300',
        isActive ? 'text-white' : 'text-gray-600'
      )}>
        {value.toLocaleString()}
      </span>
    </div>
  );
}

/**
 * Animated flowing connector between pipeline stages.
 * Shows dots moving left-to-right when data is flowing.
 */
function FlowConnector({ active, ratio }: { active: boolean; ratio: number }) {
  return (
    <div className="flex-1 flex items-center justify-center relative mx-1 sm:mx-2 self-start mt-7 sm:mt-9">
      {/* Line */}
      <div className="w-full h-[2px] bg-white/5 rounded-full overflow-hidden">
        <div
          className={cn(
            'h-full rounded-full transition-all duration-700',
            active
              ? 'bg-gradient-to-r from-cyan-500/80 to-purple-500/80'
              : 'bg-white/10'
          )}
          style={{ width: `${Math.min(ratio * 100, 100)}%` }}
        />
      </div>

      {/* Animated flowing dots */}
      {active && (
        <>
          <div className="absolute w-2 h-2 rounded-full bg-cyan-400 shadow-glow-sm animate-flow-dot" />
          <div className="absolute w-1.5 h-1.5 rounded-full bg-purple-400 shadow-glow-purple animate-flow-dot-delayed" />
        </>
      )}
    </div>
  );
}

export function SonicPipelineFlow() {
  const { t } = useTranslation('sonic');
  const stats = useSonicStore((s) => s.pipelineStats);

  const scanned = stats?.poolsActive ?? 0;
  const found = stats?.totalOppsFound ?? 0;
  const simulated = stats?.totalExecuted ?? 0; // simulated that passed
  const sent = stats?.totalExecuted ?? 0;
  const success = (stats?.totalExecuted ?? 0) - (stats?.totalReverts ?? 0);
  const failed = stats?.totalReverts ?? 0;

  const isActive = (stats?.totalScans ?? 0) > 0;

  return (
    <div className={cn(
      'relative rounded-2xl p-5 sm:p-6',
      'bg-gradient-to-br from-white/[0.03] to-white/[0.01]',
      'border border-white/[0.06] backdrop-blur-xl',
      'overflow-hidden'
    )}>
      {/* Background glow */}
      <div className="absolute top-0 left-1/4 w-1/2 h-1 bg-gradient-to-r from-transparent via-cyan-500/30 to-transparent rounded-full" />

      <div className="flex items-center justify-between mb-6">
        <h3 className="text-sm font-semibold text-white/80">{t('pipeline.title')}</h3>
        {stats && (
          <div className="flex items-center gap-2">
            <div className={cn(
              'w-2 h-2 rounded-full',
              isActive ? 'bg-emerald-400 animate-pulse' : 'bg-gray-600'
            )} />
            <span className="text-xs text-gray-500 font-mono">{stats.scanDurationMs}ms</span>
          </div>
        )}
      </div>

      {/* Flow visualization */}
      <div className="flex items-start justify-between">
        <FlowNode
          icon={<Search className="h-6 w-6 sm:h-7 sm:w-7 text-blue-400" />}
          label={t('pipeline.scan')}
          value={scanned}
          gradient="bg-blue-500/10"
          glowColor="bg-blue-500"
          isActive={scanned > 0}
        />
        <FlowConnector active={found > 0} ratio={found > 0 && scanned > 0 ? found / scanned : 0} />

        <FlowNode
          icon={<Filter className="h-6 w-6 sm:h-7 sm:w-7 text-yellow-400" />}
          label={t('pipeline.filter')}
          value={found}
          gradient="bg-yellow-500/10"
          glowColor="bg-yellow-500"
          isActive={found > 0}
        />
        <FlowConnector active={simulated > 0} ratio={simulated > 0 && found > 0 ? simulated / found : 0} />

        <FlowNode
          icon={<Cpu className="h-6 w-6 sm:h-7 sm:w-7 text-purple-400" />}
          label={t('pipeline.simulate')}
          value={simulated}
          gradient="bg-purple-500/10"
          glowColor="bg-purple-500"
          isActive={simulated > 0}
        />
        <FlowConnector active={sent > 0} ratio={sent > 0 && simulated > 0 ? sent / simulated : 0} />

        <FlowNode
          icon={<Send className="h-6 w-6 sm:h-7 sm:w-7 text-cyan-400" />}
          label={t('pipeline.execute')}
          value={sent}
          gradient="bg-cyan-500/10"
          glowColor="bg-cyan-500"
          isActive={sent > 0}
        />
      </div>

      {/* Result badges */}
      <div className="flex items-center justify-center gap-6 mt-6 pt-4 border-t border-white/[0.04]">
        <div className="flex items-center gap-2">
          <CheckCircle className="h-4 w-4 text-emerald-400" />
          <span className="text-sm font-mono text-emerald-400">{success}</span>
          <span className="text-xs text-gray-500">{t('pipeline.executionsSuccess')}</span>
        </div>
        <div className="flex items-center gap-2">
          <XCircle className="h-4 w-4 text-red-400" />
          <span className="text-sm font-mono text-red-400">{failed}</span>
          <span className="text-xs text-gray-500">{t('pipeline.executionsFailed')}</span>
        </div>
      </div>
    </div>
  );
}
