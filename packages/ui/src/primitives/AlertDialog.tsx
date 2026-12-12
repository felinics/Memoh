import { AlertDialog as BaseAlertDialog } from '@base-ui/react/alert-dialog';
import type { ReactNode } from 'react';
import { Button } from './Button';
import { useUiLabels } from './ui-labels';

export interface AlertDialogProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  readonly title: ReactNode;
  readonly description?: ReactNode;
  readonly confirmLabel?: string;
  readonly cancelLabel?: string;
  readonly tone?: 'danger' | 'primary';
  readonly loading?: boolean;
  readonly onConfirm: () => void | Promise<void>;
}

export function AlertDialog({
  open,
  onOpenChange,
  title,
  description,
  confirmLabel,
  cancelLabel,
  tone = 'danger',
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
        <BaseAlertDialog.Backdrop className="fixed inset-0 z-50 bg-scrim transition-opacity duration-150 data-[starting-style]:opacity-0 data-[ending-style]:opacity-0" />
        <BaseAlertDialog.Popup className="surface-neutral-scope fixed top-1/2 left-1/2 z-50 w-[calc(100vw-2rem)] max-w-[400px] -translate-x-1/2 -translate-y-1/2 rounded-[var(--radius-dialog)] border border-card-border bg-dialog p-5 text-ink outline-none transition-all duration-150 data-[starting-style]:scale-96 data-[starting-style]:opacity-0 data-[ending-style]:scale-96 data-[ending-style]:opacity-0">
          <BaseAlertDialog.Title className="text-[16px] font-semibold tracking-[-0.2px] text-ink">
            {title}
          </BaseAlertDialog.Title>
          {description && (
            <BaseAlertDialog.Description className="mt-1.5 text-[13.5px] leading-relaxed text-ink-2">
              {description}
            </BaseAlertDialog.Description>
          )}
          <div className="mt-5 flex justify-end gap-2">
            <Button
              variant="secondary"
              size="sm"
              onClick={() => {
                if (!loading) onOpenChange(false);
              }}
              disabled={loading}
            >
              {resolvedCancelLabel}
            </Button>
            <Button
              variant={tone === 'danger' ? 'danger' : 'primary'}
              size="sm"
              loading={loading}
              onClick={() => {
                if (!loading) void onConfirm();
              }}
            >
              {resolvedConfirmLabel}
            </Button>
          </div>
        </BaseAlertDialog.Popup>
      </BaseAlertDialog.Portal>
    </BaseAlertDialog.Root>
  );
}
