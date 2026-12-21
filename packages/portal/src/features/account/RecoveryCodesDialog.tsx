import { Button, CalloutBanner, Checkbox, CopyButton, Dialog, DialogBody, DialogFooter } from '@memoh/ui';
import { Download } from 'lucide-react';
import { useId, useState } from 'react';
import { useMessages } from '#shared/i18n';

function downloadRecoveryCodesFile(codes: readonly string[]): void {
  if (typeof document === 'undefined' || codes.length === 0) return;
  const content = [
    'Memoh Two-Factor Authentication Recovery Codes',
    '==============================================',
    '',
    ...codes,
    '',
  ].join('\n');
  const blob = new Blob([content], { type: 'text/plain;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = 'memoh-recovery-codes.txt';
  document.body.appendChild(link);
  link.click();
  link.remove();
  URL.revokeObjectURL(url);
}

export interface RecoveryCodesDialogProps {
  readonly codes: readonly string[] | null;
  readonly onClose: () => void;
}

/**
 * Non-dismissible recovery codes display dialog requiring explicit user acknowledgement
 * before closing so initial or regenerated one-time codes are never lost accidentally.
 */
export function RecoveryCodesDialog({ codes, onClose }: RecoveryCodesDialogProps) {
  const m = useMessages();
  const savedConfirmId = useId();
  const [savedConfirmed, setSavedConfirmed] = useState(false);

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && !savedConfirmed) {
      return;
    }
    if (!nextOpen) {
      setSavedConfirmed(false);
      onClose();
    }
  }

  return (
    <Dialog
      open={codes !== null}
      onOpenChange={handleOpenChange}
      title={<span data-sentry-unmask="">{m.account_recoveryCodesTitle()}</span>}
      mobilePresentation="sheet"
      dismissible={false}
    >
      {codes && (
        <>
          <DialogBody className="flex flex-col gap-3.5">
            <CalloutBanner tone="warning">
              <span data-sentry-unmask="">{m.account_recoveryCodesNotice()}</span>
            </CalloutBanner>
            <div
              data-sentry-block=""
              className="grid grid-cols-1 gap-2 rounded-[var(--radius-control)] border border-line bg-inset p-3.5 font-mono text-[12.5px] select-text sm:grid-cols-2"
            >
              {codes.map((code) => (
                <span key={code} className="break-all">
                  {code}
                </span>
              ))}
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <CopyButton value={codes.join('\n')} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
              <Button
                type="button"
                variant="secondary"
                size="sm"
                data-sentry-unmask=""
                onClick={() => downloadRecoveryCodesFile(codes)}
              >
                <Download size={13} aria-hidden="true" />
                {m.account_totpDownloadCodes()}
              </Button>
            </div>
            <div className="flex items-center gap-2 pt-0.5">
              <Checkbox id={savedConfirmId} checked={savedConfirmed} onCheckedChange={setSavedConfirmed} />
              <label
                htmlFor={savedConfirmId}
                data-sentry-unmask=""
                className="cursor-pointer text-[12.5px] text-ink-2 select-none"
              >
                {m.account_totpSavedConfirm()}
              </label>
            </div>
          </DialogBody>
          <DialogFooter>
            <Button
              variant="primary"
              size="sm"
              data-sentry-unmask=""
              disabled={!savedConfirmed}
              onClick={() => handleOpenChange(false)}
            >
              {m.common_close()}
            </Button>
          </DialogFooter>
        </>
      )}
    </Dialog>
  );
}
