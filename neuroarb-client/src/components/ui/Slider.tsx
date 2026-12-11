import { useState, useCallback, useRef, useEffect } from 'react';
import { cn } from '@/lib/utils/cn';

interface SliderProps {
  value: number | number[];
  onChange?: (value: number) => void;
  onValueChange?: (value: number[]) => void; // Radix-style API
  min?: number;
  max?: number;
  step?: number;
  label?: string;
  showValue?: boolean;
  formatValue?: (value: number) => string;
  disabled?: boolean;
  className?: string;
}

export function Slider({
  value: valueProp,
  onChange,
  onValueChange,
  min = 0,
  max = 100,
  step = 1,
  label,
  showValue = true,
  formatValue = (v) => String(v),
  disabled,
  className,
}: SliderProps) {
  const [isDragging, setIsDragging] = useState(false);
  const trackRef = useRef<HTMLDivElement>(null);

  // Support both single value and array value
  const value = Array.isArray(valueProp) ? valueProp[0] : valueProp;
  const percentage = ((value - min) / (max - min)) * 100;

  const handleValueChange = (newValue: number) => {
    if (onChange) {
      onChange(newValue);
    }
    if (onValueChange) {
      onValueChange([newValue]);
    }
  };

  const getValueFromPosition = useCallback(
    (clientX: number) => {
      if (!trackRef.current) return value;

      const rect = trackRef.current.getBoundingClientRect();
      const percent = Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
      const rawValue = min + percent * (max - min);
      const steppedValue = Math.round(rawValue / step) * step;
      return Math.max(min, Math.min(max, steppedValue));
    },
    [min, max, step, value]
  );

  const handleMouseDown = useCallback(
    (e: React.MouseEvent) => {
      if (disabled) return;
      setIsDragging(true);
      handleValueChange(getValueFromPosition(e.clientX));
    },
    [disabled, handleValueChange, getValueFromPosition]
  );

  useEffect(() => {
    if (!isDragging) return;

    const handleMouseMove = (e: MouseEvent) => {
      handleValueChange(getValueFromPosition(e.clientX));
    };

    const handleMouseUp = () => {
      setIsDragging(false);
    };

    document.addEventListener('mousemove', handleMouseMove);
    document.addEventListener('mouseup', handleMouseUp);

    return () => {
      document.removeEventListener('mousemove', handleMouseMove);
      document.removeEventListener('mouseup', handleMouseUp);
    };
  }, [isDragging, handleValueChange, getValueFromPosition]);

  return (
    <div className={cn('w-full', className)}>
      {(label || showValue) && (
        <div className="flex items-center justify-between mb-2">
          {label && <span className="text-sm font-medium text-gray-400">{label}</span>}
          {showValue && (
            <span className="text-sm font-mono text-accent-primary">
              {formatValue(value)}
            </span>
          )}
        </div>
      )}
      <div
        ref={trackRef}
        onMouseDown={handleMouseDown}
        className={cn(
          'relative h-2 rounded-full bg-bg-tertiary cursor-pointer',
          disabled && 'opacity-50 cursor-not-allowed'
        )}
      >
        <div
          className="absolute h-full rounded-full bg-gradient-to-r from-accent-primary to-accent-secondary"
          style={{ width: `${percentage}%` }}
        />
        <div
          className={cn(
            'absolute top-1/2 -translate-y-1/2 -translate-x-1/2',
            'w-4 h-4 rounded-full bg-white border-2 border-accent-primary',
            'transition-transform duration-150',
            isDragging && 'scale-125 shadow-glow-sm',
            !disabled && 'hover:scale-110'
          )}
          style={{ left: `${percentage}%` }}
        />
      </div>
    </div>
  );
}
