import { useTranslation } from 'react-i18next';
import {
  StatsCards,
  PnLChart,
  RecentTrades,
  ActiveOpportunities,
  ChainBalances,
  SystemStatus,
  BrainStatusWidget,
} from '@/components/dashboard';

export function DashboardPage() {
  const { t } = useTranslation('dashboard');

  return (
    <div className="space-y-6">
      {/* Page header */}
      <div>
        <h1 className="text-xl sm:text-2xl font-bold text-white">{t('title')}</h1>
        <p className="text-gray-500 mt-1">{t('welcome')}</p>
      </div>

      {/* Stats cards */}
      <StatsCards />

      {/* Charts and balances */}
      <div className="grid grid-cols-1 lg:grid-cols-3 gap-6">
        <div className="lg:col-span-2">
          <PnLChart />
        </div>
        <div className="space-y-6">
          <ChainBalances />
          <BrainStatusWidget />
        </div>
      </div>

      {/* Opportunities and trades */}
      <div className="grid grid-cols-1 lg:grid-cols-2 gap-6">
        <ActiveOpportunities />
        <RecentTrades />
      </div>

      {/* System status */}
      <SystemStatus />
    </div>
  );
}
