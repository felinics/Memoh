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
  sidebarWidth = 224,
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
  const currentKey = `${scrollResetKey ?? ''}:${open ? '1' : '0'}`;
  const mobileNavOpen = mobileNavKey === currentKey;

  useEffect(() => {
    if (currentKey && contentRef.current) {
      contentRef.current.scrollTop = 0;
    }
  }, [currentKey]);

  return (
    <BaseDialog.Root open={open} onOpenChange={onOpenChange}>
      <BaseDialog.Portal>
        <BaseDialog.Backdrop className="fixed inset-0 z-50 bg-scrim transition-opacity duration-150 data-[starting-style]:opacity-0 data-[ending-style]:opacity-0" />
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
              'surface-neutral-scope relative flex h-[calc(100dvh-16px)] w-full flex-row overflow-hidden rounded-[var(--radius-modal)] border border-menu-border bg-modal text-ink shadow-[var(--modal-shadow)] outline-none transition-[transform,opacity] duration-150 data-[starting-style]:scale-97 data-[starting-style]:opacity-0 data-[ending-style]:scale-97 data-[ending-style]:opacity-0 sm:h-[min(780px,calc(100dvh-48px))] md:w-[min(980px,calc(100vw-32px))]',
              className,
            )}
          >
            <BaseDialog.Close
              render={
                <IconButton label={resolvedCloseLabel} size="sm" className="absolute top-3 right-3 z-20">
                  <X size={16} strokeWidth={1.65} aria-hidden="true" />
                </IconButton>
              }
            />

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
                {sidebar}
              </nav>
            )}

            <div ref={contentRef} className="min-h-0 min-w-0 flex-1 overflow-y-auto px-4 pt-5 pb-8 sm:px-7 sm:pt-8">
              <div className="mx-auto flex w-full max-w-[640px] flex-col gap-5">
                {title ? (
                  <div className="flex h-8 shrink-0 items-center gap-2 pr-8 md:pr-0">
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
                    <BaseDialog.Title className="min-w-0 flex-1 truncate text-[17px] leading-snug font-medium text-ink">
                      {title}
                    </BaseDialog.Title>
                  </div>
                ) : (
                  <BaseDialog.Title className="sr-only">{resolvedAriaTitle}</BaseDialog.Title>
                )}
                {children}
              </div>
            </div>
          </BaseDialog.Popup>
        </BaseDialog.Viewport>
      </BaseDialog.Portal>
    </BaseDialog.Root>
  );
}
