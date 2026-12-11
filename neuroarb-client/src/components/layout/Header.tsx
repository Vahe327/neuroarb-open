import { useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils/cn';
import { useAuth } from '@/lib/hooks/useAuth';
import { useAppStore } from '@/store/appStore';
import { useNotificationStore } from '@/store/notificationStore';
import { useIsMobile } from '@/lib/hooks/useMediaQuery';
import {
  Menu,
  Bell,
  LogOut,
  User,
  Settings,
  ChevronDown,
} from 'lucide-react';
import { Button } from '@/components/ui/Button';
import { Avatar } from '@/components/ui/Avatar';
import { Badge } from '@/components/ui/Badge';
import { Dropdown } from '@/components/ui/Dropdown';
import { Modal } from '@/components/ui/Modal';
import { ConnectionStatus } from '@/components/common/StatusIndicator';
import { LanguageSwitcher } from '@/components/common/LanguageSwitcher';

export function Header() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const isMobile = useIsMobile();
  const { user, logout } = useAuth();
  const setMobileSidebarOpen = useAppStore((s) => s.setMobileSidebarOpen);
  const wsConnected = useAppStore((s) => s.wsConnected);
  const unreadCount = useNotificationStore((s) => s.unreadCount);
  const notifications = useNotificationStore((s) => s.notifications);
  const markAllAsRead = useNotificationStore((s) => s.markAllAsRead);

  const [showNotifications, setShowNotifications] = useState(false);

  return (
    <header className="h-16 bg-bg-primary/80 backdrop-blur-xl border-b border-border flex items-center justify-between px-4 lg:px-6 sticky top-0 z-40">
      {/* Left side */}
      <div className="flex items-center gap-4">
        {isMobile && (
          <Button
            variant="ghost"
            size="icon"
            onClick={() => setMobileSidebarOpen(true)}
          >
            <Menu className="h-5 w-5" />
          </Button>
        )}
        <div className="hidden sm:block">
          <ConnectionStatus
            isConnected={wsConnected}
            label={wsConnected ? t('status.connected') : t('status.disconnected')}
          />
        </div>
      </div>

      {/* Right side */}
      <div className="flex items-center gap-3">
        {/* Language Switcher */}
        <LanguageSwitcher />

        {/* Notifications */}
        <div className="relative">
          <Button
            variant="ghost"
            size="icon"
            onClick={() => setShowNotifications(true)}
            className="relative"
          >
            <Bell className="h-5 w-5" />
            {unreadCount > 0 && (
              <span className="absolute -top-1 -right-1 w-5 h-5 bg-error rounded-full text-xs font-bold text-white flex items-center justify-center">
                {unreadCount > 9 ? '9+' : unreadCount}
              </span>
            )}
          </Button>
        </div>

        {/* User menu */}
        <Dropdown
          trigger={
            <button className="flex items-center gap-2 p-1.5 rounded-xl hover:bg-white/5 transition-colors">
              <Avatar name={user?.email} size="sm" />
              <ChevronDown className="h-4 w-4 text-gray-500 hidden sm:block" />
            </button>
          }
          items={[
            {
              label: user?.email || 'User',
              icon: <User className="h-4 w-4" />,
              disabled: true,
            },
            { separator: true, label: '' },
            {
              label: t('nav.settings'),
              icon: <Settings className="h-4 w-4" />,
              onClick: () => navigate('/settings'),
            },
            { separator: true, label: '' },
            {
              label: t('auth:logout'),
              icon: <LogOut className="h-4 w-4" />,
              onClick: logout,
              danger: true,
            },
          ]}
        />
      </div>

      {/* Notifications Modal */}
      <Modal
        isOpen={showNotifications}
        onClose={() => setShowNotifications(false)}
        title={t('nav.notifications', 'Notifications')}
        size="md"
      >
        <div className="space-y-3 max-h-96 overflow-y-auto">
          {notifications.length === 0 ? (
            <p className="text-center text-gray-500 py-8">{t('noData')}</p>
          ) : (
            <>
              <div className="flex justify-end mb-2">
                <button
                  onClick={markAllAsRead}
                  className="text-sm text-accent-primary hover:underline"
                >
                  {t('notifications.markAllRead', 'Mark all as read')}
                </button>
              </div>
              {notifications.slice(0, 20).map((notif) => (
                <div
                  key={notif.id}
                  className={cn(
                    'p-3 rounded-xl border',
                    notif.read
                      ? 'bg-bg-secondary border-border'
                      : 'bg-bg-card border-accent-primary/30'
                  )}
                >
                  <div className="flex items-start gap-3">
                    <Badge variant={notif.type} size="sm">
                      {notif.type}
                    </Badge>
                    <div className="flex-1 min-w-0">
                      <p className="font-medium text-white text-sm">{notif.title}</p>
                      <p className="text-xs text-gray-500 mt-0.5">{notif.message}</p>
                    </div>
                  </div>
                </div>
              ))}
            </>
          )}
        </div>
      </Modal>

    </header>
  );
}
