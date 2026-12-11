import type { ChainMonitorStats } from '@/types';
import { StatsOverviewCards } from './StatsOverviewCards';
import { TimingWaterfall } from './TimingWaterfall';
import { GraphHealthPanel } from './GraphHealthPanel';
import { MempoolPanel } from './MempoolPanel';
import { BlacklistPanel } from './BlacklistPanel';
import { ExecutionTimeline } from './ExecutionTimeline';

interface Props {
  chain: string;
  stats: ChainMonitorStats;
}

const chainColors: Record<string, string> = {
  bsc: '#F0B90B',
  avalanche: '#E84142',
  sonic: '#5B6EF5',
};

export function ChainMonitorView({ chain, stats }: Props) {
  const color = chainColors[chain] || '#00D4FF';

  return (
    <div className="space-y-4">
      {/* Chain header */}
      <div className="flex items-center gap-2 flex-wrap">
        <div
          className="w-3 h-3 rounded-full shrink-0"
          style={{ backgroundColor: color }}
        />
        <h2 className="text-base sm:text-lg font-semibold text-white uppercase">{chain}</h2>
        <span className="text-xs text-gray-500">#{stats.block_num.toLocaleString()}</span>
      </div>

      {/* Stats overview */}
      <StatsOverviewCards stats={stats} />

      {/* Timing + Graph row */}
      <div className="grid grid-cols-1 lg:grid-cols-2 gap-4">
        <TimingWaterfall timing={stats.timing} chain={chain} />
        <GraphHealthPanel stats={stats} />
      </div>

      {/* Mempool + Blacklist row */}
      <div className="grid grid-cols-1 lg:grid-cols-2 gap-4">
        {stats.mempool && <MempoolPanel mempool={stats.mempool} />}
        <BlacklistPanel blacklist={stats.blacklist} />
      </div>

      {/* Timeline */}
      <ExecutionTimeline events={stats.recent_events} chain={chain} />
    </div>
  );
}
