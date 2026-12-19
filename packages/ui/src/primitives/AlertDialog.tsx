import { AlertDialog as BaseAlertDialog } from '@base-ui/react/alert-dialog';
import type { ReactNode } from 'react';
import { Button, type ButtonProps } from './Button';
import { returnFocusOnKeyboard } from './focus';
import { useUiLabels } from './ui-labels';

export interface AlertDialogProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  readonly title: ReactNode;
  readonly description?: ReactNode;
  readonly detail?: ReactNode;
  readonly confirmLabel?: string;
  readonly cancelLabel?: string;
  readonly tone?: 'danger' | 'primary';
  readonly cancelVariant?: ButtonProps['variant'];
  readonly size?: 'sm' | 'md';
  readonly loading?: boolean;
  readonly onConfirm: () => void | Promise<void>;
}

export function AlertDialog({
  open,
  onOpenChange,
  title,
  description,
  detail,
  confirmLabel,
  cancelLabel,
  tone = 'danger',
  cancelVariant = 'ghost',
  size = 'md',
  loading = false,
  onConfirm,
}: AlertDialogProps) {
  const labels = useUiLabels();
  const resolvedCancelLabel = cancelLabel ?? labels.cancel;
  const resolvedConfirmLabel = confirmLabel ?? labels.confirm;

  const handleOpenChange: NonNullable<BaseAlertDialog.Root.Props['onOpenChange']> = (nextOpen, eventDetails) => {
    if (!nextOpen && loading) {
      eventDetails.cancel();
      return;
    }
    onOpenChange(nextOpen);
  };

  return (
    <BaseAlertDialog.Root open={open} onOpenChange={handleOpenChange}>
      <BaseAlertDialog.Portal>
        <BaseAlertDialog.Backdrop forceRender className="ui-dialog-backdrop fixed inset-0 z-50 bg-scrim" />
        <BaseAlertDialog.Viewport className="fixed inset-x-0 top-[var(--app-viewport-top,0px)] bottom-0 z-50 flex items-center justify-center overflow-y-auto px-4 py-[calc(1rem_+_var(--desktop-modal-inset-y,0px))] max-md:h-[var(--app-viewport-height,100dvh)]">
          <BaseAlertDialog.Popup
            finalFocus={returnFocusOnKeyboard}
            data-mobile-presentation="center"
            className="surface-neutral-scope ui-dialog-popup w-full max-w-[440px] rounded-dialog border border-menu-border bg-dialog p-5 text-ink shadow-[var(--dialog-shadow)] outline-none data-[nested]:border-line-strong max-md:max-w-[360px] max-md:rounded-[20px] max-md:p-5"
          >
            <div className="flex flex-col gap-1.5">
              <BaseAlertDialog.Title className="text-[15.5px] leading-snug font-medium break-words text-ink max-md:text-[16px] max-md:font-semibold">
                {title}
              </BaseAlertDialog.Title>
              {description && (
                <BaseAlertDialog.Description className="text-[13.5px] leading-relaxed break-words text-ink-2">
                  {description}
                </BaseAlertDialog.Description>
              )}
              {detail && <p className="mt-1 truncate text-[13px] font-medium text-ink">{detail}</p>}
            </div>
            <div className="mt-5 flex items-center justify-end gap-2 max-md:mt-4 max-md:gap-2 max-md:[&>button]:h-10 max-md:[&>button]:flex-1">
              <Button
                variant={cancelVariant}
                size={size}
                onClick={() => {
                  if (!loading) onOpenChange(false);
                }}
                disabled={loading}
              >
                {resolvedCancelLabel}
              </Button>
              <Button
                variant={tone === 'danger' ? 'danger' : 'primary'}
                size={size}
                loading={loading}
                onClick={() => {
                  if (!loading) void onConfirm();
                }}
              >
                {resolvedConfirmLabel}
              </Button>
            </div>
          </BaseAlertDialog.Popup>
        </BaseAlertDialog.Viewport>
      </BaseAlertDialog.Portal>
    </BaseAlertDialog.Root>
  );
}
