import { Fragment, useRef, useState, useEffect, type ReactNode } from 'react';
import { createPortal } from 'react-dom';
import { Menu, Transition } from '@headlessui/react';
import { cn } from '@/lib/utils/cn';

interface DropdownItem {
  label: string;
  icon?: ReactNode;
  onClick?: () => void;
  disabled?: boolean;
  danger?: boolean;
  separator?: boolean;
}

interface DropdownProps {
  trigger: ReactNode;
  items: DropdownItem[];
  align?: 'left' | 'right';
  className?: string;
}

// Portal wrapper for dropdown menu
function MenuPortal({
  children,
  triggerRef,
  isOpen,
  align,
}: {
  children: React.ReactNode;
  triggerRef: React.RefObject<HTMLDivElement>;
  isOpen: boolean;
  align: 'left' | 'right';
}) {
  const [position, setPosition] = useState({ top: 0, left: 0 });

  useEffect(() => {
    if (isOpen && triggerRef.current) {
      const rect = triggerRef.current.getBoundingClientRect();
      setPosition({
        top: rect.bottom + window.scrollY + 8,
        left: align === 'right'
          ? rect.right + window.scrollX - 224 // 224px = w-56
          : rect.left + window.scrollX,
      });
    }
  }, [isOpen, triggerRef, align]);

  if (typeof document === 'undefined') return null;

  return createPortal(
    <div
      style={{
        position: 'absolute',
        top: position.top,
        left: position.left,
        zIndex: 9999,
      }}
    >
      {children}
    </div>,
    document.body
  );
}

export function Dropdown({ trigger, items, align = 'right', className }: DropdownProps) {
  const triggerRef = useRef<HTMLDivElement>(null);
  const [isOpen, setIsOpen] = useState(false);

  return (
    <Menu as="div" className={cn('relative inline-block text-left', className)}>
      {({ open }) => {
        // Sync open state for portal positioning
        if (open !== isOpen) {
          setTimeout(() => setIsOpen(open), 0);
        }

        return (
          <>
            <div ref={triggerRef}>
              <Menu.Button as={Fragment}>{trigger}</Menu.Button>
            </div>

            <MenuPortal triggerRef={triggerRef} isOpen={open} align={align}>
              <Transition
                as={Fragment}
                show={open}
                enter="transition ease-out duration-100"
                enterFrom="transform opacity-0 scale-95"
                enterTo="transform opacity-100 scale-100"
                leave="transition ease-in duration-75"
                leaveFrom="transform opacity-100 scale-100"
                leaveTo="transform opacity-0 scale-95"
              >
                <Menu.Items
                  static
                  className={cn(
                    'w-56 origin-top-right',
                    'rounded-xl border border-border bg-bg-elevated',
                    'shadow-lg shadow-black/50',
                    'focus:outline-none',
                    'py-1'
                  )}
                >
                  {items.map((item, index) =>
                    item.separator ? (
                      <div key={index} className="my-1 h-px bg-border" />
                    ) : (
                      <Menu.Item key={index} disabled={item.disabled}>
                        {({ active }) => (
                          <button
                            onClick={item.onClick}
                            disabled={item.disabled}
                            className={cn(
                              'flex w-full items-center gap-3 px-4 py-2.5 text-sm',
                              'transition-colors duration-150',
                              active && 'bg-accent-primary/10',
                              item.danger
                                ? 'text-error hover:text-error'
                                : 'text-gray-300 hover:text-white',
                              item.disabled && 'opacity-50 cursor-not-allowed'
                            )}
                          >
                            {item.icon && <span className="shrink-0">{item.icon}</span>}
                            {item.label}
                          </button>
                        )}
                      </Menu.Item>
                    )
                  )}
                </Menu.Items>
              </Transition>
            </MenuPortal>
          </>
        );
      }}
    </Menu>
  );
}
