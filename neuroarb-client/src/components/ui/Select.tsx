import { Fragment, useRef, useState, useEffect } from 'react';
import { createPortal } from 'react-dom';
import { Listbox, Transition } from '@headlessui/react';
import { Check, ChevronDown } from 'lucide-react';
import { cn } from '@/lib/utils/cn';

export interface SelectOption {
  value: string;
  label: string;
  description?: string;
  disabled?: boolean;
}

interface SelectProps {
  label?: string;
  options: SelectOption[];
  value: string;
  onChange: (value: string) => void;
  placeholder?: string;
  error?: string;
  disabled?: boolean;
  className?: string;
}

// Portal wrapper for dropdown options
function OptionsPortal({
  children,
  buttonRef,
  isOpen,
}: {
  children: React.ReactNode;
  buttonRef: React.RefObject<HTMLButtonElement>;
  isOpen: boolean;
}) {
  const [position, setPosition] = useState({ top: 0, left: 0, width: 0 });

  useEffect(() => {
    if (isOpen && buttonRef.current) {
      const rect = buttonRef.current.getBoundingClientRect();
      setPosition({
        top: rect.bottom + window.scrollY + 8,
        left: rect.left + window.scrollX,
        width: rect.width,
      });
    }
  }, [isOpen, buttonRef]);

  if (typeof document === 'undefined') return null;

  return createPortal(
    <div
      style={{
        position: 'absolute',
        top: position.top,
        left: position.left,
        width: position.width,
        zIndex: 9999,
      }}
    >
      {children}
    </div>,
    document.body
  );
}

export function Select({
  label,
  options,
  value,
  onChange,
  placeholder = 'Select...',
  error,
  disabled,
  className,
}: SelectProps) {
  const selectedOption = options.find((opt) => opt.value === value);
  const buttonRef = useRef<HTMLButtonElement>(null);
  const [isOpen, setIsOpen] = useState(false);

  return (
    <div className={cn('w-full', className)}>
      {label && (
        <label className="block text-sm font-medium text-gray-400 mb-2">
          {label}
        </label>
      )}
      <Listbox value={value} onChange={onChange} disabled={disabled}>
        {({ open }) => {
          // Sync open state for portal positioning
          if (open !== isOpen) {
            setTimeout(() => setIsOpen(open), 0);
          }

          return (
            <div className="relative">
              <Listbox.Button
                ref={buttonRef}
                className={cn(
                  'relative w-full h-10 px-4 pr-10 text-left rounded-xl border bg-bg-secondary text-white',
                  'transition-all duration-300 cursor-pointer',
                  'focus:outline-none focus:border-accent-primary',
                  'focus:shadow-[0_0_0_3px_rgba(0,212,255,0.15),0_0_20px_rgba(0,212,255,0.1)]',
                  'disabled:opacity-50 disabled:cursor-not-allowed',
                  error ? 'border-error' : 'border-border'
                )}
              >
                <span className={cn('block truncate', !selectedOption && 'text-gray-500')}>
                  {selectedOption?.label || placeholder}
                </span>
                <span className="pointer-events-none absolute inset-y-0 right-0 flex items-center pr-3">
                  <ChevronDown className="h-4 w-4 text-gray-500" aria-hidden="true" />
                </span>
              </Listbox.Button>

              <OptionsPortal buttonRef={buttonRef} isOpen={open}>
                <Transition
                  as={Fragment}
                  show={open}
                  leave="transition ease-in duration-100"
                  leaveFrom="opacity-100"
                  leaveTo="opacity-0"
                >
                  <Listbox.Options
                    static
                    className={cn(
                      'w-full overflow-auto rounded-xl border border-border',
                      'bg-bg-elevated shadow-lg shadow-black/50',
                      'max-h-60 py-1',
                      'focus:outline-none'
                    )}
                  >
                    {options.map((option) => (
                      <Listbox.Option
                        key={option.value}
                        value={option.value}
                        disabled={option.disabled}
                        className={({ active, selected }) =>
                          cn(
                            'relative cursor-pointer select-none py-2.5 px-4 pr-10',
                            active && 'bg-accent-primary/10',
                            selected && 'bg-accent-primary/15',
                            option.disabled && 'opacity-50 cursor-not-allowed'
                          )
                        }
                      >
                        {({ selected }) => (
                          <>
                            <div className="flex flex-col">
                              <span
                                className={cn(
                                  'block truncate',
                                  selected ? 'text-accent-primary font-medium' : 'text-white'
                                )}
                              >
                                {option.label}
                              </span>
                              {option.description && (
                                <span className="text-xs text-gray-500 mt-0.5">
                                  {option.description}
                                </span>
                              )}
                            </div>
                            {selected && (
                              <span className="absolute inset-y-0 right-0 flex items-center pr-3 text-accent-primary">
                                <Check className="h-4 w-4" aria-hidden="true" />
                              </span>
                            )}
                          </>
                        )}
                      </Listbox.Option>
                    ))}
                  </Listbox.Options>
                </Transition>
              </OptionsPortal>
            </div>
          );
        }}
      </Listbox>
      {error && <p className="mt-1.5 text-sm text-error">{error}</p>}
    </div>
  );
}
