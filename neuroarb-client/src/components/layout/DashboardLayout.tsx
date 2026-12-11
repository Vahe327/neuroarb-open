import { Outlet } from 'react-router-dom';
import { cn } from '@/lib/utils/cn';
import { useAppStore } from '@/store/appStore';
import { useIsMobile } from '@/lib/hooks/useMediaQuery';
import { useWebSocket } from '@/lib/hooks/useWebSocket';
import { useCleanup } from '@/lib/hooks/useCleanup';
import { Sidebar } from './Sidebar';
import { Header } from './Header';

export function DashboardLayout() {
  const sidebarCollapsed = useAppStore((s) => s.sidebarCollapsed);
  const isMobile = useIsMobile();

  useWebSocket();
  useCleanup(); // Clean up expired opportunities periodically

  return (
    <div className="min-h-screen bg-bg-primary">
      <Sidebar />

      <div
        className={cn(
          'min-h-screen transition-all duration-300',
          !isMobile && (sidebarCollapsed ? 'ml-20' : 'ml-64')
        )}
      >
        <Header />

        <main className="p-4 lg:p-6 bg-mesh min-h-[calc(100vh-4rem)] overflow-x-hidden">
          <Outlet />
        </main>
      </div>
    </div>
  );
}
