import { config } from '@/config';

export function Footer() {
  return (
    <footer className="py-4 px-6 border-t border-border">
      <div className="flex items-center justify-between text-sm text-gray-500">
        <p>&copy; {new Date().getFullYear()} {config.appName}. All rights reserved.</p>
        <p>v{config.version}</p>
      </div>
    </footer>
  );
}
