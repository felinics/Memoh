import {
  Button,
  CalloutBanner,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  InputOTP,
  SecretInput,
  Spinner,
} from '@memoh/ui';
import { KeyRound } from 'lucide-react';
import { useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { StepUpCanceledError, isStepUpRequiredError } from '#shared/api/errors';
import { StepUpContext, type StepUpContextValue } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';

interface ActiveStepUp {
  readonly methods: readonly string[];
  readonly challengeId: string;
}

export function StepUpProvider({ children }: { readonly children: ReactNode }) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const formatErrorRef = useRef(formatError);
  useEffect(() => {
    formatErrorRef.current = formatError;
  }, [formatError]);

  const [open, setOpen] = useState(false);
  const [loadingOptions, setLoadingOptions] = useState(false);
  const [activeAction, setActiveAction] = useState<'passkey' | 'form' | null>(null);
  const [active, setActive] = useState<ActiveStepUp | null>(null);
  const [proofInput, setProofInput] = useState('');
  const inFlightRef = useRef(false);
  const resolverRef = useRef<((verified: boolean) => void) | null>(null);

  const busy = activeAction !== null;

  function settle(verified: boolean) {
    inFlightRef.current = false;
    setOpen(false);
    setActive(null);
    setProofInput('');
    const resolve = resolverRef.current;
    resolverRef.current = null;
    resolve?.(verified);
  }

  const [contextValue] = useState<StepUpContextValue>(() => {
    const requestStepUp = async (): Promise<boolean> => {
      if (inFlightRef.current || resolverRef.current) {
        return false;
      }
      inFlightRef.current = true;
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
        inFlightRef.current = false;
        setOpen(false);
        toast.error(formatErrorRef.current(error));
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
          throw new StepUpCanceledError();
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
    if (busy) return;
    setActiveAction('passkey');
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
      toast.error(formatError(error, m.common_unknownError()));
    } finally {
      setActiveAction(null);
    }
  }

  async function submitProof(value: string) {
    const trimmed = value.trim();
    if (!formMethod || !trimmed || busy) return;
    setActiveAction('form');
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
      toast.error(formatError(error, m.common_unknownError()));
    } finally {
      setActiveAction(null);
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
          if (!next && !busy && !loadingOptions) {
            settle(false);
          }
        }}
        title={<span data-sentry-unmask="">{m.stepUp_title()}</span>}
        description={<span data-sentry-unmask="">{m.stepUp_subtitle()}</span>}
        mobilePresentation="sheet"
        closeLabel={m.common_close()}
        loading={busy || loadingOptions}
      >
        {loadingOptions ? (
          <DialogBody>
            <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
              <Spinner />
              <span data-sentry-unmask="">{m.common_loading()}</span>
            </div>
          </DialogBody>
        ) : formMethod ? (
          <form
            data-sentry-block=""
            className="flex min-h-0 flex-1 flex-col"
            onSubmit={(event) => void handleFormVerify(event)}
          >
            <DialogBody className="flex flex-col gap-3.5">
              {hasPasskey && (
                <>
                  <Button
                    type="button"
                    variant="secondary"
                    size="md"
                    data-sentry-unmask=""
                    loading={activeAction === 'passkey'}
                    disabled={busy}
                    onClick={() => void handlePasskeyVerify()}
                    className="w-full"
                  >
                    <KeyRound size={15} />
                    {m.stepUp_passkeyButton()}
                  </Button>
                  <div className="flex items-center gap-3 text-[12px] text-ink-3">
                    <span className="h-px flex-1 bg-line" />
                    <span data-sentry-unmask="">{m.common_or()}</span>
                    <span className="h-px flex-1 bg-line" />
                  </div>
                </>
              )}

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
                    disabled={busy}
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
                      disabled={busy}
                    />
                  </div>
                </FieldStack>
              )}
            </DialogBody>
            <DialogFooter>
              <Button variant="secondary" size="sm" onClick={() => settle(false)} disabled={busy}>
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={activeAction === 'form'}
                disabled={busy || (formMethod === 'password' ? !proofInput.trim() : proofInput.trim().length < 6)}
              >
                {m.stepUp_verify()}
              </Button>
            </DialogFooter>
          </form>
        ) : (
          <DialogBody className="flex flex-col gap-3">
            {hasPasskey && (
              <Button
                type="button"
                variant="primary"
                size="md"
                data-sentry-unmask=""
                loading={activeAction === 'passkey'}
                disabled={busy}
                onClick={() => void handlePasskeyVerify()}
                className="w-full"
              >
                <KeyRound size={15} />
                {m.stepUp_passkeyButton()}
              </Button>
            )}
          </DialogBody>
        )}
      </Dialog>
    </StepUpContext.Provider>
  );
}
