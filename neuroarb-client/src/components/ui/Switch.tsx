import { Switch as HeadlessSwitch } from '@headlessui/react';
import { cn } from '@/lib/utils/cn';

export interface SwitchProps {
  checked: boolean;
  onChange?: (checked: boolean) => void;
  onCheckedChange?: (checked: boolean) => void; // alias for onChange
  label?: string;
  description?: string;
  disabled?: boolean;
  size?: 'sm' | 'md';
  className?: string;
}

export function Switch({
  checked,
  onChange,
  onCheckedChange,
  label,
  description,
  disabled,
  size = 'md',
  className,
}: SwitchProps) {
  const handleChange = onChange || onCheckedChange || (() => {});
  const sizes = {
    sm: {
      switch: 'h-5 w-9',
      knob: 'h-3.5 w-3.5',
      translate: 'translate-x-4',
    },
    md: {
      switch: 'h-6 w-11',
      knob: 'h-4 w-4',
      translate: 'translate-x-5',
    },
  };

  return (
    <HeadlessSwitch.Group>
      <div className={cn('flex items-center justify-between gap-4', className)}>
        {(label || description) && (
          <div className="flex flex-col">
            {label && (
              <HeadlessSwitch.Label className="text-sm font-medium text-white cursor-pointer">
                {label}
              </HeadlessSwitch.Label>
            )}
            {description && (
              <HeadlessSwitch.Description className="text-xs text-gray-500 mt-0.5">
                {description}
              </HeadlessSwitch.Description>
            )}
          </div>
        )}
        <HeadlessSwitch
          checked={checked}
          onChange={handleChange}
          disabled={disabled}
          className={cn(
            'relative inline-flex shrink-0 cursor-pointer rounded-full border-2 border-transparent',
            'transition-all duration-300 ease-in-out',
            'focus:outline-none focus-visible:ring-2 focus-visible:ring-accent-primary focus-visible:ring-offset-2 focus-visible:ring-offset-bg-primary',
            'disabled:opacity-50 disabled:cursor-not-allowed',
            checked ? 'bg-accent-primary' : 'bg-bg-tertiary',
            checked && 'shadow-glow-sm',
            sizes[size].switch
          )}
        >
          <span
            aria-hidden="true"
            className={cn(
              'pointer-events-none inline-block rounded-full bg-white shadow-lg',
              'transform ring-0 transition-all duration-300 ease-in-out',
              sizes[size].knob,
              checked ? sizes[size].translate : 'translate-x-0.5',
              'mt-0.5 ml-0.5'
            )}
          />
        </HeadlessSwitch>
      </div>
    </HeadlessSwitch.Group>
  );
}
