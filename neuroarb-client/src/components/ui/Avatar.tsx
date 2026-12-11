import { cn } from '@/lib/utils/cn';

interface AvatarProps {
  src?: string;
  alt?: string;
  name?: string;
  size?: 'sm' | 'md' | 'lg' | 'xl';
  className?: string;
}

const sizeClasses = {
  sm: 'h-8 w-8 text-xs',
  md: 'h-10 w-10 text-sm',
  lg: 'h-12 w-12 text-base',
  xl: 'h-16 w-16 text-lg',
};

function getInitials(name: string): string {
  const parts = name.split(' ').filter(Boolean);
  if (parts.length === 0) return '?';
  if (parts.length === 1) return parts[0].charAt(0).toUpperCase();
  return (parts[0].charAt(0) + parts[parts.length - 1].charAt(0)).toUpperCase();
}

function stringToColor(str: string): string {
  let hash = 0;
  for (let i = 0; i < str.length; i++) {
    hash = str.charCodeAt(i) + ((hash << 5) - hash);
  }

  const colors = [
    'from-accent-primary to-accent-secondary',
    'from-success to-accent-primary',
    'from-accent-secondary to-neon-pink',
    'from-neon-pink to-neon-orange',
    'from-warning to-neon-orange',
  ];

  return colors[Math.abs(hash) % colors.length];
}

export function Avatar({ src, alt, name, size = 'md', className }: AvatarProps) {
  if (src) {
    return (
      <img
        src={src}
        alt={alt || name || 'Avatar'}
        className={cn(
          'rounded-full object-cover ring-2 ring-border',
          sizeClasses[size],
          className
        )}
      />
    );
  }

  const initials = name ? getInitials(name) : '?';
  const gradientClass = name ? stringToColor(name) : 'from-gray-600 to-gray-700';

  return (
    <div
      className={cn(
        'rounded-full flex items-center justify-center font-semibold text-white',
        'bg-gradient-to-br',
        gradientClass,
        sizeClasses[size],
        className
      )}
      role="img"
      aria-label={name || 'User avatar'}
    >
      {initials}
    </div>
  );
}
