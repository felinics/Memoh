import { Button, CalloutBanner, Dialog, FieldStack, InputOTP, SecretInput, Spinner } from '@memoh/ui';
import { KeyRound } from 'lucide-react';
import { useRef, useState, type FormEvent, type ReactNode } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage, isStepUpRequiredError } from '#shared/api/errors';
import { StepUpContext, type StepUpContextValue } from '#shared/auth/stepUpContext';
import { getMessages, useMessages } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';

interface ActiveStepUp {
  readonly methods: readonly string[];
  readonly challengeId: string;
}

export function StepUpProvider({ children }: { readonly children: ReactNode }) {
  const m = useMessages();
  const [open, setOpen] = useState(false);
  const [loadingOptions, setLoadingOptions] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [active, setActive] = useState<ActiveStepUp | null>(null);
  const [proofInput, setProofInput] = useState('');
  const resolverRef = useRef<((verified: boolean) => void) | null>(null);

  function settle(verified: boolean) {
    setOpen(false);
    setActive(null);
    setProofInput('');
    const resolve = resolverRef.current;
    resolverRef.current = null;
    resolve?.(verified);
  }

  const [contextValue] = useState<StepUpContextValue>(() => {
    const requestStepUp = async (): Promise<boolean> => {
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
        toast.error(formatErrorMessage(error, getMessages().common_unknownError()));
        return false;
      } finally {
        setLoadingOptions(false);
      }

      return new Promise<boolean>((resolve) => {
        resolverRef.current = resolve;
      });
    };

    const runWithStepUp = async <T,>(action: () => Promise<T>): Promise<T> => {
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
    };

    return { requestStepUp, runWithStepUp };
  });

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
      toast.success(m.stepUp_verified());
      settle(true);
    } catch (error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    } finally {
      setSubmitting(false);
    }
  }

  async function submitProof(value: string) {
    const trimmed = value.trim();
    if (!formMethod || !trimmed || submitting) return;
    setSubmitting(true);
    try {
      await accountClient.verifyStepUp({
        challengeId: formMethod === 'email_otp' ? (active?.challengeId ?? '') : '',
        totpCode: formMethod === 'totp' ? trimmed : '',
        password: formMethod === 'password' ? value : '',
        otpCode: formMethod === 'email_otp' ? trimmed : '',
      });
      toast.success(m.stepUp_verified());
      settle(true);
    } catch (error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    } finally {
      setSubmitting(false);
    }
  }

  async function handleFormVerify(event: FormEvent) {
    event.preventDefault();
    await submitProof(proofInput);
  }

  return (
    <StepUpContext.Provider value={contextValue}>
      {children}
      <Dialog
        open={open}
        onOpenChange={(next) => {
          if (!next) settle(false);
        }}
        title={m.stepUp_title()}
        description={m.stepUp_subtitle()}
        closeLabel={m.common_close()}
      >
        {loadingOptions ? (
          <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
            <Spinner />
            <span>{m.common_loading()}</span>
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
                {m.stepUp_passkeyButton()}
              </Button>
            )}

            {hasPasskey && formMethod && (
              <div className="flex items-center gap-3 text-[12px] text-ink-3">
                <span className="h-px flex-1 bg-line" />
                <span>{m.common_or()}</span>
                <span className="h-px flex-1 bg-line" />
              </div>
            )}

            {formMethod && (
              <form className="flex flex-col gap-3.5" onSubmit={(event) => void handleFormVerify(event)}>
                {formMethod === 'email_otp' && <CalloutBanner tone="info">{m.stepUp_emailOtpNotice()}</CalloutBanner>}
                {formMethod === 'password' ? (
                  <FieldStack label={m.stepUp_passwordLabel()}>
                    <SecretInput
                      autoComplete="current-password"
                      autoFocus={!hasPasskey}
                      required
                      aria-label={m.stepUp_passwordLabel()}
                      placeholder={m.stepUp_passwordPlaceholder()}
                      value={proofInput}
                      onChange={(event) => setProofInput(event.target.value)}
                      disabled={submitting}
                    />
                  </FieldStack>
                ) : (
                  <FieldStack label={formMethod === 'totp' ? m.stepUp_totpLabel() : m.stepUp_emailOtpLabel()}>
                    <div className="flex justify-center pt-0.5">
                      <InputOTP
                        maxLength={6}
                        separatorAfter={3}
                        value={proofInput}
                        onValueChange={setProofInput}
                        aria-label={formMethod === 'totp' ? m.stepUp_totpLabel() : m.stepUp_emailOtpLabel()}
                        disabled={submitting}
                      />
                    </div>
                  </FieldStack>
                )}
                <div className="flex justify-end gap-2 pt-1">
                  <Button variant="secondary" size="sm" onClick={() => settle(false)} disabled={submitting}>
                    {m.common_cancel()}
                  </Button>
                  <Button
                    type="submit"
                    variant="primary"
                    size="sm"
                    loading={submitting}
                    disabled={formMethod === 'password' ? !proofInput.trim() : proofInput.trim().length < 6}
                  >
                    {m.stepUp_verify()}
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
