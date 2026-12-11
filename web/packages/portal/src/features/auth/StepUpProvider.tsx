import { KeyRound } from 'lucide-react';
import { useCallback, useMemo, useRef, useState, type FormEvent, type ReactNode } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage, isStepUpRequiredError } from '#shared/api/errors';
import { StepUpContext } from '#shared/auth/stepUpContext';
import { useI18n } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';
import { Button, CalloutBanner, Dialog, Input, Spinner } from '#shared/ui';

interface ActiveStepUp {
  readonly methods: readonly string[];
  readonly challengeId: string;
}

export function StepUpProvider({ children }: { readonly children: ReactNode }) {
  const { m } = useI18n();
  const [open, setOpen] = useState(false);
  const [loadingOptions, setLoadingOptions] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [active, setActive] = useState<ActiveStepUp | null>(null);
  const [proofInput, setProofInput] = useState('');
  const resolverRef = useRef<((verified: boolean) => void) | null>(null);

  const settle = useCallback((verified: boolean) => {
    setOpen(false);
    setActive(null);
    setProofInput('');
    const resolve = resolverRef.current;
    resolverRef.current = null;
    resolve?.(verified);
  }, []);

  const requestStepUp = useCallback(async (): Promise<boolean> => {
    if (resolverRef.current) {
      return false;
    }
    setOpen(true);
    setLoadingOptions(true);
    setProofInput('');
    try {
      const resp = await accountClient.beginStepUp({});
      setActive({
        methods: resp.methods,
        challengeId: resp.challengeId,
      });
    } catch (error) {
      setOpen(false);
      toast.error(formatErrorMessage(error, m.common.unknownError));
      return false;
    } finally {
      setLoadingOptions(false);
    }

    return new Promise<boolean>((resolve) => {
      resolverRef.current = resolve;
    });
  }, [m.common.unknownError]);

  const runWithStepUp = useCallback(
    async <T,>(action: () => Promise<T>): Promise<T> => {
      try {
        return await action();
      } catch (error) {
        if (!isStepUpRequiredError(error)) {
          throw error;
        }
        const verified = await requestStepUp();
        if (!verified) {
          throw error;
        }
        return action();
      }
    },
    [requestStepUp],
  );

  const methods = active?.methods ?? [];
  const hasPasskey = supportsWebAuthn() && methods.includes('passkey');
  const hasTotp = methods.includes('totp');
  const hasPassword = methods.includes('password');
  const hasEmailOtp = methods.includes('email_otp');
  const formMethod = hasTotp ? 'totp' : hasPassword ? 'password' : hasEmailOtp ? 'email_otp' : null;

  async function handlePasskeyVerify() {
    if (submitting) return;
    setSubmitting(true);
    try {
      const beginResp = await accountClient.beginPasskeyStepUp({});
      const assertionJson = await performPasskeyAssertion(beginResp.optionsJson);
      await accountClient.finishPasskeyStepUp({
        challengeId: beginResp.challengeId,
        assertionJson,
      });
      toast.success(m.stepUp.verified);
      settle(true);
    } catch (error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    } finally {
      setSubmitting(false);
    }
  }

  async function handleFormVerify(event: FormEvent) {
    event.preventDefault();
    if (!formMethod || !proofInput.trim() || submitting) return;
    setSubmitting(true);
    try {
      await accountClient.verifyStepUp({
        challengeId: formMethod === 'email_otp' ? (active?.challengeId ?? '') : '',
        totpCode: formMethod === 'totp' ? proofInput.trim() : '',
        password: formMethod === 'password' ? proofInput : '',
        otpCode: formMethod === 'email_otp' ? proofInput.trim() : '',
      });
      toast.success(m.stepUp.verified);
      settle(true);
    } catch (error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    } finally {
      setSubmitting(false);
    }
  }

  const contextValue = useMemo(() => ({ requestStepUp, runWithStepUp }), [requestStepUp, runWithStepUp]);

  return (
    <StepUpContext.Provider value={contextValue}>
      {children}
      <Dialog
        open={open}
        onOpenChange={(next) => {
          if (!next) settle(false);
        }}
        title={m.stepUp.title}
        description={m.stepUp.subtitle}
        closeLabel={m.common.close}
      >
        {loadingOptions ? (
          <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
            <Spinner />
            <span>{m.common.loading}</span>
          </div>
        ) : (
          <div className="flex flex-col gap-3">
            {hasPasskey && (
              <Button
                type="button"
                variant={formMethod ? 'secondary' : 'primary'}
                size="md"
                loading={submitting}
                disabled={submitting}
                onClick={() => void handlePasskeyVerify()}
                className="w-full"
              >
                <KeyRound size={15} />
                {m.stepUp.passkeyButton}
              </Button>
            )}

            {hasPasskey && formMethod && (
              <div className="flex items-center gap-3 text-[12px] text-ink-3">
                <span className="h-px flex-1 bg-line" />
                <span>{m.common.or}</span>
                <span className="h-px flex-1 bg-line" />
              </div>
            )}

            {formMethod && (
              <form className="flex flex-col gap-3" onSubmit={(event) => void handleFormVerify(event)}>
                {formMethod === 'email_otp' && <CalloutBanner tone="info">{m.stepUp.emailOtpNotice}</CalloutBanner>}
                <Input
                  type={formMethod === 'password' ? 'password' : 'text'}
                  inputMode={formMethod === 'password' ? undefined : 'numeric'}
                  autoComplete={formMethod === 'password' ? 'current-password' : 'one-time-code'}
                  autoFocus={!hasPasskey}
                  required
                  aria-label={
                    formMethod === 'totp'
                      ? m.stepUp.totpLabel
                      : formMethod === 'password'
                        ? m.stepUp.passwordLabel
                        : m.stepUp.emailOtpLabel
                  }
                  placeholder={
                    formMethod === 'totp'
                      ? m.stepUp.totpPlaceholder
                      : formMethod === 'password'
                        ? m.stepUp.passwordPlaceholder
                        : m.stepUp.emailOtpPlaceholder
                  }
                  value={proofInput}
                  onChange={(event) => setProofInput(event.target.value)}
                  disabled={submitting}
                />
                <div className="flex justify-end gap-2 pt-1">
                  <Button variant="secondary" size="sm" onClick={() => settle(false)} disabled={submitting}>
                    {m.common.cancel}
                  </Button>
                  <Button type="submit" variant="primary" size="sm" loading={submitting} disabled={!proofInput.trim()}>
                    {m.stepUp.verify}
                  </Button>
                </div>
              </form>
            )}
          </div>
        )}
      </Dialog>
    </StepUpContext.Provider>
  );
}
