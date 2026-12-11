import { useMemo } from 'react';
import { cn } from '@/lib/utils/cn';
import { getChainConfig } from '@/config/chains';
import { CollapsiblePanel } from './CollapsiblePanel';
import { Building2, CheckCircle, XCircle, Loader2, AlertTriangle, ArrowLeftRight } from 'lucide-react';
import type { ScannerStatus, DEXDiscovery, ChainDiscovery } from '@/types';

interface DEXFilterPanelProps {
  scannerStatus: ScannerStatus | null;
}

interface ChainGroup {
  chain: string;
  chainName: string;
  chainColor: string;
  totalPools: number;
  commonPairs: number;
  status: string;
  dexes: {
    name: string;
    poolsFound: number;
    honeypotPools: number;
    activePools: number;
    status: string;
    error?: string;
  }[];
}

function getStatusIcon(status: string) {
  switch (status) {
    case 'complete':
    case 'scanning':
    case 'yellowstone':
      return <CheckCircle className="h-3.5 w-3.5 text-success" />;
    case 'discovering':
      return <Loader2 className="h-3.5 w-3.5 text-warning animate-spin" />;
    case 'error':
      return <XCircle className="h-3.5 w-3.5 text-error" />;
    default:
      return <AlertTriangle className="h-3.5 w-3.5 text-gray-500" />;
  }
}

function getDexStatusDot(status: string) {
  switch (status) {
    case 'complete':
      return 'bg-success';
    case 'discovering':
      return 'bg-warning animate-pulse';
    case 'error':
      return 'bg-error';
    default:
      return 'bg-gray-600';
  }
}

export function DEXFilterPanel({ scannerStatus }: DEXFilterPanelProps) {
  const chainGroups = useMemo((): ChainGroup[] => {
    if (!scannerStatus?.discovery?.chain_progress) return [];

    const groups: ChainGroup[] = [];

    Object.entries(scannerStatus.discovery.chain_progress).forEach(([chain, cd]: [string, ChainDiscovery]) => {
      const config = getChainConfig(chain);

      const dexes = Object.entries(cd.dexes || {}).map(([name, dd]: [string, DEXDiscovery]) => ({
        name,
        poolsFound: dd.pools_found || 0,
        honeypotPools: dd.honeypot_pools || 0,
        activePools: dd.active_pools || 0,
        status: dd.status || 'idle',
        error: dd.error,
      }));

      dexes.sort((a, b) => {
        if (a.status === 'complete' && b.status !== 'complete') return -1;
        if (a.status !== 'complete' && b.status === 'complete') return 1;
        return b.poolsFound - a.poolsFound;
      });

      groups.push({
        chain,
        chainName: config?.name || chain,
        chainColor: config?.color || '#666',
        totalPools: cd.total_pools || 0,
        commonPairs: cd.common_pairs || 0,
        status: cd.status || 'idle',
        dexes,
      });
    });

    groups.sort((a, b) => b.totalPools - a.totalPools);

    return groups;
  }, [scannerStatus]);

  const totalPools = chainGroups.reduce((s, g) => s + g.totalPools, 0);
  const totalHoneypots = chainGroups.reduce((s, g) => s + g.dexes.reduce((ds, d) => ds + d.honeypotPools, 0), 0);
  const totalActive = chainGroups.reduce((s, g) => s + g.dexes.reduce((ds, d) => ds + d.activePools, 0), 0);
  const totalArbPairs = scannerStatus?.discovery?.common_pairs || 0;
  const totalDexes = chainGroups.reduce((s, g) => s + g.dexes.length, 0);
  const workingDexes = chainGroups.reduce((s, g) => s + g.dexes.filter(d => d.status === 'complete').length, 0);

  return (
    <CollapsiblePanel
      title="Exchanges (DEX)"
      icon={<Building2 className="h-4 w-4" />}
      badge={`${workingDexes}/${totalDexes}`}
      defaultOpen={false}
    >
      <div className="mt-4 space-y-4">
        <div className="grid grid-cols-2 sm:grid-cols-4 gap-3">
          <div className="text-center p-2.5 bg-bg-tertiary rounded-xl">
            <p className="text-lg font-bold text-white font-mono">{totalPools.toLocaleString()}</p>
            <p className="text-[10px] text-gray-500 mt-0.5">Pools</p>
          </div>
          <div className="text-center p-2.5 bg-bg-tertiary rounded-xl">
            <p className="text-lg font-bold text-success font-mono">{(totalActive > 0 ? totalActive : totalPools).toLocaleString()}</p>
            <p className="text-[10px] text-gray-500 mt-0.5">Active</p>
          </div>
          <div className="text-center p-2.5 bg-bg-tertiary rounded-xl">
            <p className={cn('text-lg font-bold font-mono', totalHoneypots > 0 ? 'text-red-400' : 'text-gray-600')}>{totalHoneypots.toLocaleString()}</p>
            <p className="text-[10px] text-gray-500 mt-0.5">Honeypots</p>
          </div>
          <div className="text-center p-2.5 bg-bg-tertiary rounded-xl">
            <p className="text-lg font-bold text-accent-primary font-mono">{totalArbPairs.toLocaleString()}</p>
            <p className="text-[10px] text-gray-500 mt-0.5">Arb. pairs</p>
          </div>
        </div>

        {chainGroups.length === 0 ? (
          <p className="text-sm text-gray-500 py-4 text-center">
            Scanner is not running. Exchanges will appear after start.
          </p>
        ) : (
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-3 max-h-[600px] overflow-y-auto custom-scrollbar">
            {chainGroups.map(group => (
              <div
                key={group.chain}
                className="rounded-xl border border-white/[0.06] bg-white/[0.02] overflow-hidden"
              >
                <div
                  className="flex items-center justify-between px-3 py-2.5"
                  style={{ borderBottom: `1px solid ${group.chainColor}20` }}
                >
                  <div className="flex items-center gap-2">
                    {getStatusIcon(group.status)}
                    <div
                      className="w-5 h-5 rounded-full flex items-center justify-center"
                      style={{ backgroundColor: `${group.chainColor}25` }}
                    >
                      <span className="font-bold text-[7px]" style={{ color: group.chainColor }}>
                        {group.chainName.charAt(0)}
                      </span>
                    </div>
                    <span className="text-sm font-semibold text-white">{group.chainName}</span>
                  </div>
                  <div className="flex items-center gap-2">
                    <span className="text-xs text-gray-500 font-mono">{group.totalPools}</span>
                    {group.commonPairs > 0 && (
                      <span className="inline-flex items-center gap-0.5 text-[10px] text-accent-primary font-medium px-1.5 py-0.5 rounded-md bg-accent-primary/10">
                        <ArrowLeftRight className="h-2.5 w-2.5" />
                        {group.commonPairs}
                      </span>
                    )}
                  </div>
                </div>

                <div className="px-2 py-1.5 space-y-0.5">
                  {group.dexes.map(dex => (
                    <div
                      key={dex.name}
                      className="flex items-center justify-between px-2 py-1.5 rounded-lg hover:bg-white/[0.03] transition-colors"
                    >
                      <div className="flex items-center gap-2 min-w-0 flex-1">
                        <div className={cn('w-1.5 h-1.5 rounded-full flex-shrink-0', getDexStatusDot(dex.status))} />
                        <span className="text-xs text-gray-300 truncate">{dex.name}</span>
                      </div>
                      <div className="flex items-center gap-2 flex-shrink-0">
                        {dex.error ? (
                          <span
                            className="text-[10px] text-error truncate max-w-[80px]"
                            title={dex.error}
                          >
                            {dex.error.length > 15 ? dex.error.slice(0, 15) + '…' : dex.error}
                          </span>
                        ) : (
                          <div className="flex items-center gap-1.5">
                            {dex.honeypotPools > 0 && (
                              <span
                                className={cn(
                                  'text-[10px] font-mono px-1 py-0.5 rounded',
                                  dex.honeypotPools / dex.poolsFound > 0.5
                                    ? 'text-red-400 bg-red-500/10'
                                    : 'text-yellow-400 bg-yellow-500/10'
                                )}
                                title={`Honeypots: ${dex.honeypotPools} of ${dex.poolsFound}`}
                              >
                                -{dex.honeypotPools}
                              </span>
                            )}
                            <span className={cn(
                              'text-xs font-mono',
                              dex.activePools > 0 ? 'text-white' : dex.poolsFound > 0 ? 'text-gray-600' : 'text-gray-600'
                            )}>
                              {dex.activePools > 0 ? dex.activePools : dex.poolsFound}
                            </span>
                          </div>
                        )}
                      </div>
                    </div>
                  ))}
                </div>
              </div>
            ))}
          </div>
        )}
      </div>
    </CollapsiblePanel>
  );
}
