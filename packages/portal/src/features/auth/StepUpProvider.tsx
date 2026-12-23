import { parseApiError } from '@memoh/api-sdk';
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
import { useQueryClient } from '@tanstack/react-query';
import { Fingerprint } from 'lucide-react';
import { useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import {
  StepUpCanceledError,
  isStepUpRequiredError,
  isUnauthenticatedError,
  isWebAuthnCanceledError,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_PASSKEY, hasSiteFeature } from '#shared/auth/capabilities';
import { StepUpContext, type StepUpContextValue } from '#shared/auth/stepUpContext';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';

const EMAIL_OTP_RESEND_COOLDOWN_SECONDS = 60;

type StepUpFormMethod = 'totp' | 'password' | 'email_otp';

interface ActiveStepUp {
  readonly methods: readonly string[];
  readonly challengeId: string;
}

interface PendingStepUp {
  readonly resolve: (verified: boolean) => void;
  readonly reject: (error: unknown) => void;
}

/**
 * Requests a fresh Step-Up email verification code and returns its challenge ID.
 * Used both when switching from password to email code and when resending an expired code.
 */
async function requestEmailOtpChallenge(): Promise<string> {
  const resp = await accountClient.beginStepUp({ preferredMethod: 'email_otp' });
  return resp.challengeId;
}

/**
 * Picks context-appropriate copy for a rejected Step-Up proof so authenticator codes never suggest
 * requesting a new emailed code and password failures never mention an email address.
 */
function stepUpProofErrorMessage(method: StepUpFormMethod, error: unknown, m: PortalMessages): string | null {
  const { code } = parseApiError(error);
  if (method === 'totp' && (code === 'iam.otp_invalid' || code === 'iam.mfa_invalid')) {
    return m.stepUp_totpInvalid();
  }
  if (method === 'password' && code === 'iam.invalid_credentials') {
    return m.stepUp_passwordInvalid();
  }
  return null;
}

export function StepUpProvider({ children }: { readonly children: ReactNode }) {
  const m = useMessages();
  const queryClient = useQueryClient();
  const { formatError } = usePortalErrorFormatter();
  const formatErrorRef = useRef(formatError);
  useEffect(() => {
    formatErrorRef.current = formatError;
  }, [formatError]);

  const [open, setOpen] = useState(false);
  const [loadingOptions, setLoadingOptions] = useState(false);
  const [activeAction, setActiveAction] = useState<'passkey' | 'form' | 'email_code' | null>(null);
  const [active, setActive] = useState<ActiveStepUp | null>(null);
  const [proofInput, setProofInput] = useState('');
  const [preferEmailOtp, setPreferEmailOtp] = useState(false);
  const [emailChallengeId, setEmailChallengeId] = useState('');
  const [resendCooldown, setResendCooldown] = useState(0);
  const [otpFocusTick, setOtpFocusTick] = useState(0);
  const inFlightRef = useRef(false);
  const pendingRef = useRef<PendingStepUp | null>(null);
  const otpContainerRef = useRef<HTMLDivElement | null>(null);

  const siteMetaQuery = useSiteMetaQuery({ enabled: open });

  const busy = activeAction !== null;

  function resetDialogState() {
    inFlightRef.current = false;
    setOpen(false);
    setActive(null);
    setProofInput('');
    setPreferEmailOtp(false);
    setEmailChallengeId('');
    setResendCooldown(0);
    setOtpFocusTick(0);
  }

  function settle(verified: boolean) {
    resetDialogState();
    const pending = pendingRef.current;
    pendingRef.current = null;
    pending?.resolve(verified);
  }

  /**
   * Closes the dialog and rejects the pending Step-Up with a session-expiry error so the caller's mutation
   * surfaces it to the global unauthenticated handler (cache reset and redirect to sign-in).
   */
  function failWithSessionExpiry(error: unknown) {
    resetDialogState();
    const pending = pendingRef.current;
    pendingRef.current = null;
    pending?.reject(error);
  }

  const [contextValue] = useState<StepUpContextValue>(() => {
    const requestStepUp = async (): Promise<boolean> => {
      if (inFlightRef.current || pendingRef.current) {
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
        setEmailChallengeId(resp.challengeId);
        if (resp.challengeId) {
          setResendCooldown(EMAIL_OTP_RESEND_COOLDOWN_SECONDS);
        }
      } catch (error) {
        inFlightRef.current = false;
        setOpen(false);
        if (isUnauthenticatedError(error)) {
          throw error;
        }
        toast.error(formatErrorRef.current(error));
        return false;
      } finally {
        setLoadingOptions(false);
      }

      return new Promise<boolean>((resolve, reject) => {
        pendingRef.current = { resolve, reject };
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

  useEffect(() => {
    if (resendCooldown <= 0) return undefined;
    const id = window.setInterval(() => {
      setResendCooldown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearInterval(id);
  }, [resendCooldown]);

  const methods = active?.methods ?? [];
  const advertisesPasskey = methods.includes('passkey');
  // Until site metadata loads, trust the server-advertised methods; once loaded, honor the instance feature flag.
  const passkeyFeatureEnabled =
    !siteMetaQuery.data || hasSiteFeature(siteMetaQuery.data.capabilities, FEATURE_IAM_PASSKEY);
  const hasPasskey = advertisesPasskey && supportsWebAuthn() && passkeyFeatureEnabled;
  const hasTotp = methods.includes('totp');
  const hasPassword = methods.includes('password');
  const hasEmailOtp = methods.includes('email_otp');
  const canSwitchPasswordAndEmail = !hasTotp && hasPassword && hasEmailOtp;
  const formMethod: StepUpFormMethod | null = hasTotp
    ? 'totp'
    : canSwitchPasswordAndEmail
      ? preferEmailOtp
        ? 'email_otp'
        : 'password'
      : hasPassword
        ? 'password'
        : hasEmailOtp
          ? 'email_otp'
          : null;
  const passkeyIsSoleMethod = hasPasskey && formMethod === null;
  const usesOtpInput = formMethod === 'totp' || formMethod === 'email_otp';

  useEffect(() => {
    if (!open || loadingOptions || busy || !usesOtpInput) return;
    if (hasPasskey && otpFocusTick === 0) return;
    otpContainerRef.current?.querySelector('input')?.focus();
  }, [open, loadingOptions, busy, usesOtpInput, hasPasskey, otpFocusTick]);

  function handleStepUpFailure(error: unknown, fallbackMessage?: string | null) {
    if (isUnauthenticatedError(error)) {
      failWithSessionExpiry(error);
      return;
    }
    toast.error(fallbackMessage ?? formatError(error, m.common_unknownError()));
  }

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
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      settle(true);
    } catch (error) {
      if (!isWebAuthnCanceledError(error)) {
        handleStepUpFailure(error);
      }
    } finally {
      setActiveAction(null);
    }
  }

  async function sendEmailCode(kind: 'switch' | 'resend') {
    if (busy) return;
    setActiveAction('email_code');
    try {
      const challengeId = await requestEmailOtpChallenge();
      setEmailChallengeId(challengeId);
      setResendCooldown(EMAIL_OTP_RESEND_COOLDOWN_SECONDS);
      setProofInput('');
      setOtpFocusTick((prev) => prev + 1);
      if (kind === 'switch') {
        setPreferEmailOtp(true);
      } else {
        toast.success(m.stepUp_codeResent());
      }
    } catch (error) {
      handleStepUpFailure(error);
    } finally {
      setActiveAction(null);
    }
  }

  function switchToEmailOtp() {
    if (emailChallengeId) {
      setPreferEmailOtp(true);
      setProofInput('');
      setOtpFocusTick((prev) => prev + 1);
      return;
    }
    void sendEmailCode('switch');
  }

  function switchToPassword() {
    setPreferEmailOtp(false);
    setProofInput('');
  }

  async function submitProof(value: string) {
    const trimmed = value.trim();
    if (!formMethod || !trimmed || busy) return;
    setActiveAction('form');
    try {
      await accountClient.verifyStepUp({
        challengeId: formMethod === 'email_otp' ? emailChallengeId : '',
        totpCode: formMethod === 'totp' ? trimmed : '',
        password: formMethod === 'password' ? value : '',
        otpCode: formMethod === 'email_otp' ? trimmed : '',
      });
      toast.success(m.stepUp_verified());
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      settle(true);
    } catch (error) {
      if (formMethod !== 'password') {
        setProofInput('');
        setOtpFocusTick((prev) => prev + 1);
      }
      handleStepUpFailure(error, stepUpProofErrorMessage(formMethod, error, m));
    } finally {
      setActiveAction(null);
    }
  }

  async function handleFormVerify(event: FormEvent) {
    event.preventDefault();
    await submitProof(proofInput);
  }

  const passkeyButton = (variant: 'primary' | 'secondary') => (
    <Button
      type="button"
      variant={variant}
      size="md"
      data-sentry-unmask=""
      loading={activeAction === 'passkey'}
      disabled={busy}
      onClick={() => void handlePasskeyVerify()}
      className="w-full"
    >
      <Fingerprint size={15} aria-hidden="true" />
      {m.stepUp_passkeyButton()}
    </Button>
  );

  const cancelButton = (
    <Button variant="secondary" size="sm" onClick={() => settle(false)} disabled={busy}>
      {m.common_cancel()}
    </Button>
  );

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
                  <div className="flex flex-col gap-1.5">
                    {passkeyButton('secondary')}
                    <p data-sentry-unmask="" className="text-[12px] leading-relaxed text-ink-3">
                      {m.stepUp_passkeyCrossDeviceHint()}
                    </p>
                  </div>
                  <div className="flex items-center gap-3 text-[12px] text-ink-3">
                    <span className="h-px flex-1 bg-line" />
                    <span data-sentry-unmask="">{m.common_or()}</span>
                    <span className="h-px flex-1 bg-line" />
                  </div>
                </>
              )}

              {formMethod === 'email_otp' && (
                <CalloutBanner tone="info">
                  <span data-sentry-unmask="">{m.stepUp_emailOtpNotice()}</span>
                </CalloutBanner>
              )}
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
                  <div ref={otpContainerRef} className="flex justify-center pt-0.5">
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

              {(formMethod === 'email_otp' || canSwitchPasswordAndEmail) && (
                <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 text-[13px]">
                  {canSwitchPasswordAndEmail ? (
                    <button
                      type="button"
                      data-sentry-unmask=""
                      disabled={busy}
                      className="cursor-pointer text-ink-2 underline-offset-2 hover:underline disabled:cursor-not-allowed disabled:opacity-60"
                      onClick={() => (formMethod === 'email_otp' ? switchToPassword() : switchToEmailOtp())}
                    >
                      {formMethod === 'email_otp' ? m.stepUp_usePassword() : m.stepUp_useEmailOtp()}
                    </button>
                  ) : (
                    <span />
                  )}
                  {formMethod === 'email_otp' && (
                    <button
                      type="button"
                      data-sentry-unmask=""
                      disabled={busy || resendCooldown > 0}
                      className="cursor-pointer text-ink-2 underline-offset-2 hover:underline disabled:cursor-not-allowed disabled:opacity-60"
                      onClick={() => void sendEmailCode('resend')}
                    >
                      {resendCooldown > 0
                        ? m.stepUp_resendCodeCountdown({ seconds: String(resendCooldown) })
                        : m.stepUp_resendCode()}
                    </button>
                  )}
                </div>
              )}
            </DialogBody>
            <DialogFooter>
              {cancelButton}
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={activeAction === 'form'}
                disabled={
                  busy ||
                  (formMethod === 'email_otp' && !emailChallengeId) ||
                  (formMethod === 'password' ? !proofInput.trim() : proofInput.trim().length < 6)
                }
              >
                {m.stepUp_verify()}
              </Button>
            </DialogFooter>
          </form>
        ) : (
          <>
            <DialogBody className="flex flex-col gap-3">
              {hasPasskey ? (
                <>
                  <div className="flex flex-col gap-1.5">
                    {passkeyButton('primary')}
                    <p data-sentry-unmask="" className="text-[12px] leading-relaxed text-ink-3">
                      {m.stepUp_passkeyCrossDeviceHint()}
                    </p>
                  </div>
                  {passkeyIsSoleMethod && (
                    <p data-sentry-unmask="" className="text-[12.5px] leading-relaxed text-ink-3">
                      {m.stepUp_passkeyRecoveryHint()}
                    </p>
                  )}
                </>
              ) : (
                <CalloutBanner tone="warning">
                  <span data-sentry-unmask="">
                    {advertisesPasskey ? m.stepUp_passkeyUnavailableNotice() : m.stepUp_noMethodsNotice()}
                  </span>
                </CalloutBanner>
              )}
            </DialogBody>
            <DialogFooter>{cancelButton}</DialogFooter>
          </>
        )}
      </Dialog>
    </StepUpContext.Provider>
  );
}
