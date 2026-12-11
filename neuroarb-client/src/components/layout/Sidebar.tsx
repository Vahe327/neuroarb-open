import { NavLink } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { useAppStore } from '@/store/appStore';
import { useIsMobile } from '@/lib/hooks/useMediaQuery';
import {
  LayoutDashboard,
  Wallet,
  ArrowLeftRight,
  Sparkles,
  BarChart3,
  Settings,
  X,
  ChevronLeft,
  CreditCard,
  Brain,
  Activity,
  Terminal,
  Shield,
  ScrollText,
  Zap,
} from 'lucide-react';
import { Button } from '@/components/ui/Button';
import { LanguageSwitcherCompact } from '@/components/common/LanguageSwitcher';

const navItems = [
  { path: '/dashboard', labelKey: 'nav.dashboard', icon: LayoutDashboard },
  { path: '/balances', labelKey: 'nav.balances', icon: Wallet },
  { path: '/wallets', labelKey: 'nav.wallets', icon: CreditCard },
  { path: '/trades', labelKey: 'nav.trades', icon: ArrowLeftRight },
  // { path: '/executions', labelKey: 'nav.executions', icon: FileCode2 },
  { path: '/opportunities', labelKey: 'nav.opportunities', icon: Sparkles },
  // { path: '/prices', labelKey: 'nav.prices', icon: TrendingUp },
  { path: '/analytics', labelKey: 'nav.analytics', icon: BarChart3 },
  { path: '/brain', labelKey: 'nav.brain', icon: Brain },
  { path: '/monitor', labelKey: 'nav.monitor', icon: Activity },
  { path: '/liquidations', labelKey: 'nav.liquidations', icon: Shield },
  { path: '/sonic', labelKey: 'nav.sonic', icon: Zap },
  { path: '/contracts', labelKey: 'nav.contracts', icon: ScrollText },
  { path: '/logs', labelKey: 'nav.logs', icon: Terminal },
  { path: '/settings', labelKey: 'nav.settings', icon: Settings },
];

export function Sidebar() {
  const { t } = useTranslation();
  const isMobile = useIsMobile();
  const sidebarCollapsed = useAppStore((s) => s.sidebarCollapsed);
  const mobileSidebarOpen = useAppStore((s) => s.mobileSidebarOpen);
  const toggleSidebar = useAppStore((s) => s.toggleSidebar);
  const setMobileSidebarOpen = useAppStore((s) => s.setMobileSidebarOpen);

  const isOpen = isMobile ? mobileSidebarOpen : true;
  const isCollapsed = !isMobile && sidebarCollapsed;

  if (isMobile && !isOpen) return null;

  return (
    <>
      {isMobile && isOpen && (
        <div
          className="fixed inset-0 bg-black/60 backdrop-blur-sm z-40"
          onClick={() => setMobileSidebarOpen(false)}
        />
      )}

      <aside
        className={cn(
          'fixed left-0 top-0 h-screen bg-bg-primary/95 backdrop-blur-xl border-r border-border flex flex-col z-50',
          'transition-all duration-300',
          isCollapsed ? 'w-20' : 'w-64',
          isMobile && 'shadow-xl shadow-black/50'
        )}
      >
        {/* Logo */}
        <div className="flex items-center justify-between p-5 border-b border-border">
          {!isCollapsed && (
            <div className="flex items-center gap-3">
              <div className="w-10 h-10 rounded-xl bg-gradient-to-br from-accent-primary to-accent-secondary flex items-center justify-center">
                <span className="text-white font-bold text-lg">N</span>
              </div>
              <div>
                <h1 className="font-bold text-white text-lg">{t('appName')}</h1>
                <p className="text-xs text-gray-500">AI Trading</p>
              </div>
            </div>
          )}
          {isCollapsed && (
            <div className="w-10 h-10 rounded-xl bg-gradient-to-br from-accent-primary to-accent-secondary flex items-center justify-center mx-auto">
              <span className="text-white font-bold text-lg">N</span>
            </div>
          )}
          {isMobile && (
            <Button
              variant="ghost"
              size="icon-sm"
              onClick={() => setMobileSidebarOpen(false)}
            >
              <X className="h-5 w-5" />
            </Button>
          )}
        </div>

        {/* Navigation */}
        <nav className="flex-1 py-4 px-3 overflow-y-auto scrollbar-thin">
          <ul className="space-y-1">
            {navItems.map((item) => (
              <li key={item.path}>
                <NavLink
                  to={item.path}
                  onClick={() => isMobile && setMobileSidebarOpen(false)}
                  className={({ isActive }) =>
                    cn(
                      'sidebar-item',
                      isActive && 'active',
                      isCollapsed && 'justify-center px-3'
                    )
                  }
                >
                  <item.icon className="h-5 w-5 shrink-0" />
                  {!isCollapsed && <span>{t(item.labelKey)}</span>}
                </NavLink>
              </li>
            ))}
          </ul>
        </nav>

        {/* Language Switcher & Collapse button (desktop only) */}
        {!isMobile && (
          <div className="p-3 border-t border-border space-y-2">
            {isCollapsed ? (
              <div className="flex justify-center">
                <LanguageSwitcherCompact />
              </div>
            ) : null}
            <button
              onClick={toggleSidebar}
              className={cn(
                'w-full flex items-center justify-center gap-2 px-3 py-2 rounded-xl',
                'text-gray-500 hover:text-white hover:bg-white/5',
                'transition-colors duration-200'
              )}
            >
              <ChevronLeft
                className={cn(
                  'h-5 w-5 transition-transform duration-300',
                  isCollapsed && 'rotate-180'
                )}
              />
              {!isCollapsed && <span className="text-sm">{t('nav.collapse', 'Collapse')}</span>}
            </button>
          </div>
        )}
      </aside>
    </>
  );
}
