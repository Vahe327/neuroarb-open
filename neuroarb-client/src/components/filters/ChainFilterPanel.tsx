import { useMemo, useCallback } from 'react';
import { cn } from '@/lib/utils/cn';
import { chains, getChainsByCategory, chainCategoryLabels, type ChainCategory } from '@/config/chains';
import { CollapsiblePanel } from './CollapsiblePanel';
import { Globe, Check } from 'lucide-react';
import type { Chain, ScannerStatus } from '@/types';

interface ChainFilterPanelProps {
  selectedChains: Chain[];
  onChainsChange: (chains: Chain[]) => void;
  scannerStatus?: ScannerStatus | null;
}

const categoryOrder: ChainCategory[] = [
  'non_evm', 'major_l1', 'optimistic_rollups', 'op_stack', 'zk_rollups', 'other_l2',
];

export function ChainFilterPanel({ selectedChains, onChainsChange, scannerStatus }: ChainFilterPanelProps) {
  const grouped = useMemo(() => getChainsByCategory(), []);
  const activeChains = scannerStatus?.active_chains || [];

  const toggleChain = useCallback((chainId: Chain) => {
    if (selectedChains.includes(chainId)) {
      onChainsChange(selectedChains.filter(c => c !== chainId));
    } else {
      onChainsChange([...selectedChains, chainId]);
    }
  }, [selectedChains, onChainsChange]);

  const toggleCategory = useCallback((category: ChainCategory) => {
    const categoryChainIds = grouped[category].map(c => c.id);
    const allSelected = categoryChainIds.every(id => selectedChains.includes(id));
    if (allSelected) {
      onChainsChange(selectedChains.filter(c => !categoryChainIds.includes(c)));
    } else {
      const newChains = new Set([...selectedChains, ...categoryChainIds]);
      onChainsChange(Array.from(newChains) as Chain[]);
    }
  }, [grouped, selectedChains, onChainsChange]);

  const selectAll = useCallback(() => {
    onChainsChange(Object.keys(chains) as Chain[]);
  }, [onChainsChange]);

  const selectNone = useCallback(() => {
    onChainsChange([]);
  }, [onChainsChange]);

  const selectedCount = selectedChains.length;
  const totalCount = Object.keys(chains).length;

  return (
    <CollapsiblePanel
      title="Blockchains"
      icon={<Globe className="h-4 w-4" />}
      badge={`${selectedCount}/${totalCount}`}
      defaultOpen={false}
    >
      <div className="mt-4 space-y-4">
        {/* Quick actions */}
        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={selectAll}
            className="px-3 py-1 text-xs font-medium rounded-lg bg-accent-primary/10 text-accent-primary hover:bg-accent-primary/20 transition-colors cursor-pointer"
          >
            Select all
          </button>
          <button
            type="button"
            onClick={selectNone}
            className="px-3 py-1 text-xs font-medium rounded-lg bg-white/5 text-gray-400 hover:bg-white/10 transition-colors cursor-pointer"
          >
            Reset
          </button>
        </div>

        {/* Categories with chains */}
        {categoryOrder.map(category => {
          const chainsInCategory = grouped[category];
          if (chainsInCategory.length === 0) return null;

          const allCategorySelected = chainsInCategory.every(c => selectedChains.includes(c.id));
          const someCategorySelected = chainsInCategory.some(c => selectedChains.includes(c.id));

          return (
            <div key={category}>
              {/* Category header with toggle all */}
              <button
                type="button"
                onClick={() => toggleCategory(category)}
                className="flex items-center gap-2 mb-2 cursor-pointer group"
              >
                <div
                  className={cn(
                    'w-4 h-4 rounded border flex items-center justify-center transition-all',
                    allCategorySelected
                      ? 'bg-accent-primary border-accent-primary'
                      : someCategorySelected
                        ? 'border-accent-primary/50 bg-accent-primary/20'
                        : 'border-gray-600 bg-transparent'
                  )}
                >
                  {allCategorySelected && <Check className="h-3 w-3 text-white" />}
                  {!allCategorySelected && someCategorySelected && (
                    <div className="w-2 h-0.5 bg-accent-primary rounded" />
                  )}
                </div>
                <span className="text-xs font-semibold text-gray-400 uppercase tracking-wider group-hover:text-gray-300 transition-colors">
                  {chainCategoryLabels[category]}
                </span>
                <span className="text-xs text-gray-600">
                  ({chainsInCategory.filter(c => selectedChains.includes(c.id)).length}/{chainsInCategory.length})
                </span>
              </button>

              {/* Chains grid — 2 columns */}
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-1.5">
                {chainsInCategory.map(chainCfg => {
                  const isSelected = selectedChains.includes(chainCfg.id);
                  const isActive = activeChains.includes(chainCfg.id);

                  return (
                    <button
                      key={chainCfg.id}
                      type="button"
                      onClick={() => toggleChain(chainCfg.id)}
                      className={cn(
                        'flex items-center gap-2.5 px-3 py-2 rounded-xl text-left transition-all cursor-pointer group/item',
                        isSelected
                          ? 'bg-white/[0.06] border border-white/10'
                          : 'hover:bg-white/[0.03] border border-transparent'
                      )}
                    >
                      {/* Checkbox */}
                      <div
                        className={cn(
                          'w-4 h-4 rounded border flex-shrink-0 flex items-center justify-center transition-all',
                          isSelected
                            ? 'border-transparent'
                            : 'border-gray-600 group-hover/item:border-gray-400'
                        )}
                        style={isSelected ? { backgroundColor: chainCfg.color, borderColor: chainCfg.color } : undefined}
                      >
                        {isSelected && <Check className="h-3 w-3 text-white" />}
                      </div>

                      {/* Chain icon circle */}
                      <div
                        className="w-6 h-6 rounded-full flex items-center justify-center flex-shrink-0"
                        style={{ backgroundColor: `${chainCfg.color}20` }}
                      >
                        <span
                          className="font-bold text-[8px]"
                          style={{ color: chainCfg.color }}
                        >
                          {chainCfg.name.charAt(0)}
                        </span>
                      </div>

                      {/* Chain name + DEX count */}
                      <div className="flex-1 min-w-0">
                        <span className={cn(
                          'text-sm font-medium block truncate',
                          isSelected ? 'text-white' : 'text-gray-400'
                        )}>
                          {chainCfg.name}
                        </span>
                      </div>

                      {/* DEX count + status dot */}
                      <div className="flex items-center gap-1.5 flex-shrink-0">
                        {chainCfg.dexCount > 0 && (
                          <span className="text-xs text-gray-500">
                            {chainCfg.dexCount} DEX
                          </span>
                        )}
                        {isActive && (
                          <div className="w-1.5 h-1.5 rounded-full bg-success animate-pulse" />
                        )}
                      </div>
                    </button>
                  );
                })}
              </div>
            </div>
          );
        })}
      </div>
    </CollapsiblePanel>
  );
}
