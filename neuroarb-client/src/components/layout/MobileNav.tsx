import { NavLink } from 'react-router-dom';
import { cn } from '@/lib/utils/cn';
import {
  LayoutDashboard,
  Wallet,
  ArrowLeftRight,
  Sparkles,
  BarChart3,
} from 'lucide-react';

const navItems = [
  { path: '/dashboard', label: 'Home', icon: LayoutDashboard },
  { path: '/balances', label: 'Wallet', icon: Wallet },
  { path: '/trades', label: 'Trades', icon: ArrowLeftRight },
  { path: '/opportunities', label: 'Opps', icon: Sparkles },
  { path: '/analytics', label: 'Stats', icon: BarChart3 },
];

export function MobileNav() {
  return (
    <nav className="fixed bottom-0 left-0 right-0 bg-bg-primary/95 backdrop-blur-xl border-t border-border z-50 md:hidden">
      <div className="flex items-center justify-around py-2">
        {navItems.map((item) => (
          <NavLink
            key={item.path}
            to={item.path}
            className={({ isActive }) =>
              cn(
                'flex flex-col items-center gap-1 px-3 py-2 rounded-xl transition-colors',
                isActive
                  ? 'text-accent-primary'
                  : 'text-gray-500 hover:text-white'
              )
            }
          >
            <item.icon className="h-5 w-5" />
            <span className="text-xs">{item.label}</span>
          </NavLink>
        ))}
      </div>
    </nav>
  );
}
