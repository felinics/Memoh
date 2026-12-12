import { Dialog as BaseDialog } from '@base-ui/react/dialog';
import { Menu, X } from 'lucide-react';
import { useEffect, useRef, useState, type ReactNode } from 'react';
import { cn } from '../primitives/cn';
import { IconButton } from '../primitives/IconButton';
import { useUiLabels } from '../primitives/ui-labels';

export interface ModalShellProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  readonly title?: ReactNode;
  readonly ariaTitle?: string;
  readonly sidebar?: ReactNode;
  readonly sidebarWidth?: number;
  readonly closeLabel?: string;
  readonly menuLabel?: string;
  readonly scrollResetKey?: string;
  readonly className?: string;
  readonly children: ReactNode;
}

export function ModalShell({
  open,
  onOpenChange,
  title,
  ariaTitle,
  sidebar,
  sidebarWidth = 228,
  closeLabel,
  menuLabel,
  scrollResetKey,
  className,
  children,
}: ModalShellProps) {
  const labels = useUiLabels();
  const resolvedCloseLabel = closeLabel ?? labels.close;
  const resolvedMenuLabel = menuLabel ?? labels.navigation;
  const resolvedAriaTitle = ariaTitle || (typeof title === 'string' && title.length > 0 ? title : labels.settings);

  const [mobileNavKey, setMobileNavKey] = useState<string | null>(null);
  const contentRef = useRef<HTMLDivElement>(null);
  const sidebarBodyRef = useRef<HTMLDivElement>(null);
  const currentKey = `${scrollResetKey ?? ''}:${open ? '1' : '0'}`;
  const mobileNavOpen = mobileNavKey === currentKey;

  useEffect(() => {
    if (currentKey && contentRef.current) {
      contentRef.current.scrollTop = 0;
    }
  }, [currentKey]);

  useEffect(() => {
    const node = sidebarBodyRef.current;
    if (!node || !mobileNavOpen) return undefined;
    const handleNavActivation = (event: MouseEvent) => {
      if (event.target instanceof Element && event.target.closest('button, a, [role="menuitem"], [role="tab"]')) {
        setMobileNavKey(null);
      }
    };
    node.addEventListener('click', handleNavActivation);
    return () => node.removeEventListener('click', handleNavActivation);
  }, [mobileNavOpen]);

  return (
    <BaseDialog.Root open={open} onOpenChange={onOpenChange}>
      <BaseDialog.Portal>
        <BaseDialog.Backdrop className="fixed inset-0 z-50 bg-scrim transition-opacity duration-150 data-[starting-style]:opacity-0 data-[ending-style]:pointer-events-none data-[ending-style]:opacity-0" />
        <BaseDialog.Viewport
          onPointerDown={(event) => {
            if (open && event.button === 0 && event.target === event.currentTarget) {
              onOpenChange(false);
            }
          }}
          className="fixed inset-0 z-50 flex items-center justify-center overflow-hidden p-2 sm:p-4"
        >
          <BaseDialog.Popup
            className={cn(
              'surface-neutral-scope relative flex h-[calc(100dvh-16px)] w-full flex-row overflow-hidden rounded-[var(--radius-modal)] border border-menu-border bg-modal text-ink shadow-[var(--modal-shadow)] outline-none transition-[transform,opacity] duration-150 data-[starting-style]:scale-97 data-[starting-style]:opacity-0 data-[ending-style]:pointer-events-none data-[ending-style]:scale-97 data-[ending-style]:opacity-0 sm:h-[min(800px,calc(100dvh-40px))] md:w-[min(1080px,calc(100vw-32px))]',
              className,
            )}
          >
            {sidebar && mobileNavOpen && (
              <div
                aria-hidden="true"
                onClick={() => setMobileNavKey(null)}
                className="absolute inset-0 z-30 bg-scrim md:hidden"
              />
            )}

            {sidebar && (
              <nav
                aria-label={resolvedAriaTitle}
                data-mobile-open={mobileNavOpen ? 'true' : 'false'}
                style={{ width: sidebarWidth }}
                className={cn(
                  'flex h-full shrink-0 flex-col border-r border-line text-sidebar-ink max-md:absolute max-md:inset-y-0 max-md:left-0 max-md:z-40 max-md:max-w-[calc(100%-48px)] max-md:bg-modal max-md:shadow-[var(--modal-shadow)] max-md:transition-transform max-md:duration-200',
                  mobileNavOpen ? 'max-md:translate-x-0' : 'max-md:pointer-events-none max-md:-translate-x-full',
                )}
              >
                <div className="flex shrink-0 items-center justify-between gap-2 border-b border-line px-3 py-2.5 md:hidden">
                  <span className="min-w-0 truncate text-[13.5px] font-medium text-ink">{resolvedAriaTitle}</span>
                  <IconButton label={resolvedCloseLabel} size="sm" onClick={() => setMobileNavKey(null)}>
                    <X size={15} strokeWidth={1.65} aria-hidden="true" />
                  </IconButton>
                </div>
                <div ref={sidebarBodyRef} className="flex min-h-0 flex-1 flex-col">
                  {sidebar}
                </div>
              </nav>
            )}

            <div className="flex min-h-0 min-w-0 flex-1 flex-col">
              <div className="shrink-0 px-4 pt-4 pb-2.5 sm:px-8 sm:pt-6 sm:pb-3">
                <div className="mx-auto flex min-h-8 w-full max-w-[760px] items-center justify-between gap-3">
                  <div className="flex min-w-0 flex-1 items-center gap-2">
                    {sidebar && (
                      <IconButton
                        label={resolvedMenuLabel}
                        size="sm"
                        onClick={() => setMobileNavKey((prev) => (prev === currentKey ? null : currentKey))}
                        className="md:hidden"
                      >
                        <Menu size={16} strokeWidth={1.75} aria-hidden="true" />
                      </IconButton>
                    )}
                    {title ? (
                      <BaseDialog.Title className="min-w-0 flex-1 truncate text-[18px] leading-snug font-semibold tracking-[-0.26px] text-ink">
                        {title}
                      </BaseDialog.Title>
                    ) : (
                      <BaseDialog.Title className="sr-only">{resolvedAriaTitle}</BaseDialog.Title>
                    )}
                  </div>
                  <BaseDialog.Close
                    render={
                      <IconButton label={resolvedCloseLabel} size="sm" className="shrink-0">
                        <X size={16} strokeWidth={1.65} aria-hidden="true" />
                      </IconButton>
                    }
                  />
                </div>
              </div>

              <div ref={contentRef} className="min-h-0 min-w-0 flex-1 overflow-y-auto px-4 pt-1 pb-8 sm:px-8">
                <div className="mx-auto flex w-full max-w-[760px] flex-col gap-5">{children}</div>
              </div>
            </div>
          </BaseDialog.Popup>
        </BaseDialog.Viewport>
      </BaseDialog.Portal>
    </BaseDialog.Root>
  );
}
