import { parseApiError } from '@memoh/api-sdk';
import { Button, CalloutBanner, Dialog, DialogBody, DialogFooter, FieldStack, Input } from '@memoh/ui';
import { useId, useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { MFA_EXPIRED_CODE } from '#shared/api/errors';
import { useMessages } from '#shared/i18n';
import { isRecoveryCodeComplete, normalizeRecoveryCode } from '#shared/lib/recoveryCode';

export interface RecoveryVerifyDialogProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  /** Server-reported expiry epoch ms for the login recovery window (UI hint; server enforces authoritatively). */
  readonly expiresAtMs: number | null;
  /** Single parent-owned expiry flag derived from loginRecoveryExpiresAt and its timer. */
  readonly windowActive: boolean;
  readonly canAddPasskey: boolean;
  readonly onAddPasskey: () => void;
  readonly onVerified: (recoveryCodesRemaining: number) => void;
  readonly onExpired: () => void;
}

/**
 * Dialog for completing post-login recovery verification with a one-time recovery code when sign-in
 * skipped the MFA screen. Uses local state instead of React Query's mutation cache so plaintext
 * recovery codes are never retained in cache variables and are wiped on expiry, close, or success.
 */
export function RecoveryVerifyDialog({
  open,
  onOpenChange,
  expiresAtMs,
  windowActive,
  canAddPasskey,
  onAddPasskey,
  onVerified,
  onExpired,
}: RecoveryVerifyDialogProps) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const inputId = useId();

  const [code, setCode] = useState('');
  const [error, setError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);

  const isExpired = !windowActive;
  const codeComplete = isRecoveryCodeComplete(code);

  // Wipe any entered recovery code and error immediately when closed or when the recovery window expires.
  if ((!open || isExpired) && (code !== '' || error !== null)) {
    setCode('');
    setError(null);
  }

  function resetAndClose() {
    setCode('');
    setError(null);
    onOpenChange(false);
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && submitting) return;
    if (!nextOpen) {
      resetAndClose();
      return;
    }
    onOpenChange(true);
  }

  async function handleSubmit() {
    if (submitting) return;

    if (isExpired || expiresAtMs === null || Date.now() >= expiresAtMs) {
      setCode('');
      setError(null);
      onExpired();
      return;
    }

    if (!isRecoveryCodeComplete(code)) {
      setError(m.auth_mfaRecoveryIncomplete());
      return;
    }

    const normalized = normalizeRecoveryCode(code);
    setError(null);
    setSubmitting(true);
    try {
      const resp = await accountClient.completeLoginMFAWithRecoveryCode({ recoveryCode: normalized });
      setCode('');
      setError(null);
      onOpenChange(false);
      onVerified(resp.recoveryCodesRemaining);

      const remaining = resp.recoveryCodesRemaining;
      const action = canAddPasskey
        ? {
            label: m.account_addPasskey(),
            onClick: onAddPasskey,
          }
        : undefined;

      if (remaining === 0) {
        toast.warning(m.account_recoveryVerifySuccessExhausted(), { duration: 15_000, action });
      } else if (remaining === 1) {
        toast.warning(m.account_recoveryVerifySuccessLowOne(), { duration: 15_000, action });
      } else if (remaining <= 2) {
        toast.warning(m.account_recoveryVerifySuccessLow({ count: String(remaining) }), {
          duration: 15_000,
          action,
        });
      } else {
        toast.success(m.account_recoveryVerifySuccess({ count: String(remaining) }), {
          duration: 10_000,
          action,
        });
      }
    } catch (err) {
      const apiErr = parseApiError(err);
      if (apiErr.code === MFA_EXPIRED_CODE) {
        setCode('');
        setError(null);
        onExpired();
        return;
      }
      if (apiErr.code === 'iam.mfa_invalid') {
        setError(m.auth_mfaRecoveryInvalid());
        return;
      }
      setError(
        formatError(err, m.common_unknownError(), {
          fieldLabels: { recovery_code: m.account_recoveryVerifyCodeLabel() },
        }),
      );
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={handleOpenChange}
      title={<span data-sentry-unmask="">{m.account_recoveryVerifyDialogTitle()}</span>}
      description={isExpired ? undefined : <span data-sentry-unmask="">{m.account_recoveryVerifyDialogDesc()}</span>}
      mobilePresentation="sheet"
      closeLabel={m.common_close()}
      loading={submitting}
    >
      {isExpired ? (
        <>
          <DialogBody>
            <CalloutBanner tone="warning">
              <span data-sentry-unmask="">{m.account_recoveryVerifyExpiredNotice()}</span>
            </CalloutBanner>
          </DialogBody>
          <DialogFooter>
            <Button variant="primary" size="sm" data-sentry-unmask="" onClick={resetAndClose}>
              {m.common_done()}
            </Button>
          </DialogFooter>
        </>
      ) : (
        <form
          data-sentry-block=""
          className="flex min-h-0 flex-1 flex-col"
          noValidate
          onSubmit={(event) => {
            event.preventDefault();
            void handleSubmit();
          }}
        >
          <DialogBody className="flex flex-col gap-3.5">
            <FieldStack
              label={<span data-sentry-unmask="">{m.account_recoveryVerifyCodeLabel()}</span>}
              htmlFor={inputId}
              error={error ?? undefined}
            >
              <Input
                id={inputId}
                type="text"
                autoFocus
                autoComplete="one-time-code"
                autoCapitalize="none"
                autoCorrect="off"
                spellCheck={false}
                placeholder={m.auth_mfaRecoveryPlaceholder()}
                aria-invalid={Boolean(error)}
                disabled={submitting}
                value={code}
                onChange={(event) => {
                  setCode(event.target.value);
                  if (error) setError(null);
                }}
                className="font-mono tracking-widest"
              />
            </FieldStack>
          </DialogBody>
          <DialogFooter>
            <Button variant="secondary" size="sm" data-sentry-unmask="" disabled={submitting} onClick={resetAndClose}>
              {m.common_cancel()}
            </Button>
            <Button
              type="submit"
              variant="primary"
              size="sm"
              data-sentry-unmask=""
              loading={submitting}
              disabled={submitting || !codeComplete}
            >
              {m.account_recoveryVerifySubmit()}
            </Button>
          </DialogFooter>
        </form>
      )}
    </Dialog>
  );
}
