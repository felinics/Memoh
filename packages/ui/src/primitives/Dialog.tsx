import { Dialog as BaseDialog } from '@base-ui/react/dialog';
import { X } from 'lucide-react';
import type { ReactNode } from 'react';
import { cn } from './cn';
import { IconButton } from './IconButton';
import { useUiLabels } from './ui-labels';

export const DialogRoot = BaseDialog.Root;
export const DialogPortal = BaseDialog.Portal;
export const DialogBackdrop = BaseDialog.Backdrop;
export const DialogPopup = BaseDialog.Popup;
export const DialogTitle = BaseDialog.Title;
export const DialogDescription = BaseDialog.Description;
export const DialogClose = BaseDialog.Close;

export interface DialogProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  readonly title: ReactNode;
  readonly description?: ReactNode;
  readonly maxWidthClassName?: string;
  readonly closeLabel?: string;
  readonly loading?: boolean;
  readonly children: ReactNode;
}

export function Dialog({
  open,
  onOpenChange,
  title,
  description,
  maxWidthClassName = 'max-w-[460px]',
  closeLabel,
  loading = false,
  children,
}: DialogProps) {
  const labels = useUiLabels();
  const resolvedCloseLabel = closeLabel ?? labels.close;

  const handleOpenChange: NonNullable<BaseDialog.Root.Props['onOpenChange']> = (nextOpen, eventDetails) => {
    if (!nextOpen && loading) {
      eventDetails.cancel();
      return;
    }
    onOpenChange(nextOpen);
  };

  return (
    <BaseDialog.Root open={open} onOpenChange={handleOpenChange} disablePointerDismissal={loading}>
      <BaseDialog.Portal>
        <BaseDialog.Backdrop className="fixed inset-0 z-50 bg-scrim transition-opacity duration-150 data-[starting-style]:opacity-0 data-[ending-style]:opacity-0" />
        <BaseDialog.Popup
          className={cn(
            'surface-neutral-scope fixed top-1/2 left-1/2 z-50 w-[calc(100vw-2rem)] -translate-x-1/2 -translate-y-1/2 rounded-[var(--radius-dialog)] border border-card-border bg-dialog p-5 text-ink outline-none transition-all duration-150 data-[starting-style]:scale-96 data-[starting-style]:opacity-0 data-[ending-style]:scale-96 data-[ending-style]:opacity-0',
            maxWidthClassName,
          )}
        >
          <div className="mb-4 flex items-start justify-between gap-3">
            <div className="min-w-0">
              <BaseDialog.Title className="text-[16px] font-semibold tracking-[-0.2px] text-ink">
                {title}
              </BaseDialog.Title>
              {description && (
                <BaseDialog.Description className="mt-1 text-[13px] leading-relaxed text-ink-2">
                  {description}
                </BaseDialog.Description>
              )}
            </div>
            <IconButton
              label={resolvedCloseLabel}
              size="sm"
              disabled={loading}
              onClick={() => {
                if (!loading) onOpenChange(false);
              }}
            >
              <X className="size-4" aria-hidden="true" />
            </IconButton>
          </div>
          {children}
        </BaseDialog.Popup>
      </BaseDialog.Portal>
    </BaseDialog.Root>
  );
}
