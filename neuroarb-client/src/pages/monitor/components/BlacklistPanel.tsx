import { ShieldX } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import type { MonitorBlacklistStats } from '@/types';

interface Props {
  blacklist: MonitorBlacklistStats;
}

export function BlacklistPanel({ blacklist }: Props) {
  const { t } = useTranslation('monitor');

  return (
    <div className="bg-bg-secondary/50 border border-border rounded-xl p-4">
      <div className="flex items-center gap-2 mb-3">
        <ShieldX className="h-4 w-4 text-red-400" />
        <h3 className="text-sm font-medium text-white">{t('blacklist.title')}</h3>
      </div>

      <div className="grid grid-cols-3 gap-3">
        <div>
          <div className="text-lg font-bold text-yellow-400">{blacklist.temp_count}</div>
          <div className="text-[10px] text-gray-500">{t('blacklist.temp')}</div>
        </div>
        <div>
          <div className="text-lg font-bold text-red-400">{blacklist.perm_count}</div>
          <div className="text-[10px] text-gray-500">{t('blacklist.permanent')}</div>
        </div>
        <div>
          <div className="text-lg font-bold text-orange-400">{blacklist.deactivated_pools}</div>
          <div className="text-[10px] text-gray-500">{t('blacklist.poolsOff')}</div>
        </div>
      </div>
    </div>
  );
}
