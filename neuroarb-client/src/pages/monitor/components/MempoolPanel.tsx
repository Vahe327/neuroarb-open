import { Radio } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import type { MonitorMempoolStats } from '@/types';

interface Props {
  mempool: MonitorMempoolStats;
}

export function MempoolPanel({ mempool }: Props) {
  const { t } = useTranslation('monitor');

  return (
    <div className="bg-bg-secondary/50 border border-border rounded-xl p-4">
      <div className="flex items-center gap-2 mb-3">
        <Radio className="h-4 w-4 text-yellow-400" />
        <h3 className="text-sm font-medium text-white">{t('mempool.title')}</h3>
      </div>

      <div className="grid grid-cols-3 gap-3">
        <div>
          <div className="text-lg font-bold text-white">{mempool.total_pending.toLocaleString()}</div>
          <div className="text-[10px] text-gray-500">{t('mempool.pending')}</div>
        </div>
        <div>
          <div className="text-lg font-bold text-white">{mempool.total_scanned.toLocaleString()}</div>
          <div className="text-[10px] text-gray-500">{t('mempool.scanned')}</div>
        </div>
        <div>
          <div className="text-lg font-bold text-cyan-400">{mempool.total_matched.toLocaleString()}</div>
          <div className="text-[10px] text-gray-500">{t('mempool.matched')}</div>
        </div>
      </div>

      {/* Match rate */}
      {mempool.total_scanned > 0 && (
        <div className="mt-3">
          <div className="flex justify-between text-[10px] text-gray-400 mb-1">
            <span>{t('mempool.matchRate')}</span>
            <span>{((mempool.total_matched / mempool.total_scanned) * 100).toFixed(2)}%</span>
          </div>
          <div className="h-1.5 bg-bg-primary rounded-full overflow-hidden">
            <div
              className="h-full bg-cyan-500 rounded-full transition-all"
              style={{ width: `${Math.min((mempool.total_matched / mempool.total_scanned) * 100, 100)}%` }}
            />
          </div>
        </div>
      )}
    </div>
  );
}
