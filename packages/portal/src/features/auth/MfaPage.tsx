import { zodResolver } from '@hookform/resolvers/zod';
import { AuthOutcome, parseApiError } from '@memoh/api-sdk';
import { Button, CalloutBanner, FieldStack, Input, InputOTP } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { Fingerprint } from 'lucide-react';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { MFA_EXPIRED_CODE } from '#shared/api/errors';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { reconcileSignInLocale } from '#shared/auth/loginLocale';
import { prepareAuthenticatedSession } from '#shared/auth/teamLifecycle';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { ossPortalHref } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { useMessages } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';
import { clearPendingMfaChallenge, getPendingMfaChallenge } from '#shared/session/mfaSession';
import { AuthShell, prefersReducedMotion, type AuthFlowDirection } from './AuthShell';

const EXIT_DURATION_MS = 175;
const MAX_MFA_ATTEMPTS = 5;

const EXPIRED_MFA_TICKET_CODES: ReadonlySet<string> = new Set([
  'iam.invalid_credentials',
  'iam.totp_not_enabled',
  'iam.mfa_ticket_expired',
  'iam.mfa_ticket_invalid',
  MFA_EXPIRED_CODE,
  'iam.user_inactive',
  'auth.unauthenticated',
  'auth.invalid_token',
]);

function createMfaCodeSchema(requiredMessage: string) {
  return z.object({
    code: z.string().trim().min(1, requiredMessage),
  });
}

type MfaCodeFormValues = z.infer<ReturnType<typeof createMfaCodeSchema>>;

/**
 * Second-factor verification route (/login/mfa).
 * Supports both in-memory MFA tickets handed off by password/OTP RPCs and cookie-bound MFA tickets
 * set by OAuth/OIDC callbacks (sending an empty mfaTicket lets the backend resolve the HttpOnly cookie).
 */
export function MfaPage() {
  useSiteMetaQuery();
  const m = useMessages();
  const { formatError, applyFormError } = usePortalErrorFormatter();
  const location = useLocation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();

  const searchParams = new URLSearchParams(location.searchStr);
  const pending = getPendingMfaChallenge();
  const mfaTicket = pending?.ticket ?? '';
  const returnTo = sanitizeReturnTo(searchParams.get('return_to')?.trim() || pending?.returnTo);

  const queryMethods = (searchParams.get('methods') ?? '')
    .split(',')
    .map((item) => item.trim().toLowerCase())
    .filter(Boolean);
  const methods = queryMethods.length > 0 ? queryMethods : (pending?.methods ?? []);

  const hasExplicitMethods = methods.length > 0;
  const supportsPasskeyMethod = !hasExplicitMethods || methods.includes('passkey');
  const canUsePasskey = supportsWebAuthn() && supportsPasskeyMethod;
  const canUseTotp = !hasExplicitMethods || methods.includes('totp');
  const canUseRecovery = !hasExplicitMethods || methods.includes('recovery_code');

  const [useRecovery, setUseRecovery] = useState(false);
  const [activeAction, setActiveAction] = useState<'code' | 'passkey' | null>(null);
  const [exiting, setExiting] = useState(false);
  const busy = activeAction !== null || exiting;
  const exitTimerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);
  const invalidAttemptsRef = useRef(0);

  const effectiveRecoveryMode = canUseRecovery && (useRecovery || (!canUseTotp && !canUsePasskey));
  const showPasskeyButton = canUsePasskey && (canUseTotp || !effectiveRecoveryMode);
  const showCodeForm = canUseTotp || effectiveRecoveryMode;
  const showDivider = showPasskeyButton && showCodeForm;
  const canToggleMode = canUseRecovery && (canUseTotp || canUsePasskey);
  const noAvailableMethod = !showPasskeyButton && !showCodeForm;

  const flowKey = effectiveRecoveryMode ? 'mfa-recovery' : canUseTotp ? 'mfa-totp' : 'mfa-passkey';
  const [flowTrack, setFlowTrack] = useState<{ readonly key: string; readonly direction: AuthFlowDirection }>({
    key: flowKey,
    direction: 'initial',
  });
  if (flowTrack.key !== flowKey) {
    setFlowTrack({
      key: flowKey,
      direction: flowKey === 'mfa-recovery' ? 'forward' : 'back',
    });
  }

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (exitTimerRef.current !== null) {
        window.clearTimeout(exitTimerRef.current);
        exitTimerRef.current = null;
      }
    };
  }, []);

  const requiredMessage = m.error_violation_required();
  const mfaCodeSchema = useMemo(() => createMfaCodeSchema(requiredMessage), [requiredMessage]);

  const {
    control,
    register,
    handleSubmit,
    reset,
    setError,
    formState: { errors },
  } = useForm<MfaCodeFormValues>({
    resolver: zodResolver(mfaCodeSchema),
    defaultValues: { code: '' },
  });

  const watchedCode = useWatch({ control, name: 'code' }) ?? '';

  async function completeAuthenticated(
    activeTeamId: string | undefined,
    user: { readonly id?: string; readonly locale?: string } | undefined,
  ) {
    clearPendingMfaChallenge();
    prepareAuthenticatedSession(queryClient, {
      activeTeamId,
      userId: user?.id,
      onResetSession: lifecycle.onLoggedOut,
    });
    if (user?.id) {
      try {
        await reconcileSignInLocale({ id: user.id, locale: user.locale ?? '' });
      } catch {
        // Keep the per-tab locale guard active so stale GetMe responses do not revert the UI.
      }
    }
    if (prefersReducedMotion()) {
      await navigate({ href: returnTo, replace: true });
      return;
    }
    setExiting(true);
    await new Promise<void>((resolve) => {
      exitTimerRef.current = window.setTimeout(() => {
        exitTimerRef.current = null;
        resolve();
      }, EXIT_DURATION_MS);
    });
    if (!mountedRef.current) return;
    await navigate({ href: returnTo, replace: true });
  }

  async function redirectMfaExpired() {
    clearPendingMfaChallenge();
    await navigate({
      href: ossPortalHref.login({
        error: MFA_EXPIRED_CODE,
        return_to: returnTo !== '/' ? returnTo : undefined,
      }),
      replace: true,
    });
  }

  async function submitMfaCode(rawCode: string, recoveryMode: boolean) {
    const trimmed = rawCode.trim();
    if (!trimmed || busy) return;
    setActiveAction('code');
    try {
      const resp = await authClient.verifyMFAChallenge({
        mfaTicket,
        totpCode: recoveryMode ? '' : trimmed,
        recoveryCode: recoveryMode ? trimmed : '',
      });
      if (resp.outcome === AuthOutcome.AUTHENTICATED) {
        await completeAuthenticated(resp.activeTeamId, resp.user);
        return;
      }
      toast.error(m.common_unknownError());
    } catch (error) {
      const apiErr = parseApiError(error);
      if (EXPIRED_MFA_TICKET_CODES.has(apiErr.code)) {
        await redirectMfaExpired();
        return;
      }
      if (apiErr.code === 'iam.mfa_invalid') {
        invalidAttemptsRef.current += 1;
        if (invalidAttemptsRef.current >= MAX_MFA_ATTEMPTS) {
          await redirectMfaExpired();
          return;
        }
        reset({ code: '' });
      }
      const result = applyFormError(error, {
        fields: ['code'] as const,
        aliases: { totp_code: 'code', recovery_code: 'code' },
        setError,
        fieldLabels: {
          code: m.auth_mfaCodeLabel(),
          totp_code: m.auth_mfaCodeLabel(),
          recovery_code: m.auth_mfaCodeLabel(),
        },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    } finally {
      setActiveAction(null);
    }
  }

  async function onSubmitCode(values: MfaCodeFormValues) {
    await submitMfaCode(values.code, effectiveRecoveryMode);
  }

  async function handlePasskeyMfa() {
    if (busy) return;
    setActiveAction('passkey');
    let phase: 'begin' | 'assert' | 'finish' = 'begin';
    try {
      const beginResp = await authClient.beginPasskeyMFAChallenge({ mfaTicket });
      phase = 'assert';
      const assertionJson = await performPasskeyAssertion(beginResp.optionsJson);
      phase = 'finish';
      const finishResp = await authClient.finishPasskeyMFAChallenge({
        mfaTicket,
        challengeId: beginResp.challengeId,
        assertionJson,
      });
      if (finishResp.outcome === AuthOutcome.AUTHENTICATED) {
        await completeAuthenticated(finishResp.activeTeamId, finishResp.user);
        return;
      }
      toast.error(m.common_unknownError());
    } catch (error) {
      const apiErr = parseApiError(error);
      if (EXPIRED_MFA_TICKET_CODES.has(apiErr.code) || (phase === 'begin' && apiErr.code === 'iam.mfa_invalid')) {
        await redirectMfaExpired();
        return;
      }
      if (phase === 'finish' && apiErr.code === 'iam.mfa_invalid') {
        invalidAttemptsRef.current += 1;
        if (invalidAttemptsRef.current >= MAX_MFA_ATTEMPTS) {
          await redirectMfaExpired();
          return;
        }
      }
      toast.error(formatError(error, m.common_unknownError()));
    } finally {
      setActiveAction(null);
    }
  }

  return (
    <AuthShell
      headline={m.auth_mfaTitle()}
      subtitle={m.auth_mfaSubtitle()}
      flowKey={flowKey}
      flowDirection={flowTrack.direction}
      exiting={exiting}
    >
      <div className="flex w-full flex-col gap-3">
        {noAvailableMethod && (
          <CalloutBanner tone="warning">
            <span data-sentry-unmask="">{m.auth_mfaUnavailableNotice()}</span>
          </CalloutBanner>
        )}

        {showPasskeyButton && (
          <Button
            type="button"
            variant={showCodeForm ? 'secondary' : 'primary'}
            size="md"
            data-sentry-unmask=""
            loading={activeAction === 'passkey'}
            leadingIcon={<Fingerprint size={18} aria-hidden="true" />}
            disabled={busy}
            onClick={() => void handlePasskeyMfa()}
            className={showCodeForm ? 'login-oauth-btn w-full gap-2.5' : 'login-primary-btn w-full gap-2.5'}
          >
            {showCodeForm ? (
              <span className="login-oauth-label">{m.auth_mfaPasskeyButton()}</span>
            ) : (
              m.auth_mfaPasskeyButton()
            )}
          </Button>
        )}

        {showDivider && (
          <div className="my-0.5 flex items-center gap-3">
            <span className="login-divider h-px flex-1" />
            <span data-sentry-unmask="" className="text-[12px] font-medium text-ink-3 opacity-75">
              {m.common_or()}
            </span>
            <span className="login-divider h-px flex-1" />
          </div>
        )}

        {showCodeForm && (
          <form
            data-sentry-block=""
            className="flex w-full flex-col gap-3"
            noValidate
            onSubmit={(event) => void handleSubmit(onSubmitCode)(event)}
          >
            {effectiveRecoveryMode ? (
              <FieldStack error={errors.code?.message}>
                <Input
                  type="text"
                  autoFocus={!showPasskeyButton}
                  autoComplete="one-time-code"
                  autoCapitalize="none"
                  autoCorrect="off"
                  spellCheck={false}
                  enterKeyHint="go"
                  placeholder={m.auth_mfaRecoveryPlaceholder()}
                  aria-label={m.auth_mfaCodeLabel()}
                  aria-invalid={Boolean(errors.code)}
                  disabled={busy}
                  className="login-input text-center font-mono tracking-widest"
                  {...register('code')}
                />
              </FieldStack>
            ) : (
              <FieldStack error={errors.code?.message}>
                <div className="flex w-full justify-center">
                  <Controller
                    control={control}
                    name="code"
                    render={({ field }) => (
                      <InputOTP
                        maxLength={6}
                        separatorAfter={3}
                        value={field.value}
                        onValueChange={field.onChange}
                        onComplete={(completed) => {
                          if (busy) return;
                          void submitMfaCode(completed, false);
                        }}
                        aria-label={m.auth_mfaCodeLabel()}
                        invalid={Boolean(errors.code)}
                        aria-invalid={Boolean(errors.code)}
                        disabled={busy}
                      />
                    )}
                  />
                </div>
              </FieldStack>
            )}
            <Button
              type="submit"
              variant="primary"
              size="md"
              loading={activeAction === 'code'}
              disabled={busy || (effectiveRecoveryMode ? !watchedCode.trim() : watchedCode.trim().length < 6)}
              className="login-primary-btn mt-1 w-full"
            >
              {m.auth_mfaVerify()}
            </Button>
          </form>
        )}

        <div
          className={
            canToggleMode
              ? 'mt-1 flex items-center justify-between text-[13px]'
              : 'mt-1 flex items-center justify-center text-[13px]'
          }
        >
          <button
            type="button"
            data-sentry-unmask=""
            disabled={busy}
            className={
              canToggleMode
                ? 'login-quiet-btn inline-flex cursor-pointer items-center justify-start'
                : 'login-quiet-btn inline-flex cursor-pointer items-center justify-center'
            }
            onClick={() => {
              clearPendingMfaChallenge();
              void navigate({
                href: ossPortalHref.login(returnTo !== '/' ? { return_to: returnTo } : undefined),
                replace: true,
              });
            }}
          >
            {m.common_back()}
          </button>
          {canToggleMode && (
            <button
              type="button"
              data-sentry-unmask=""
              disabled={busy}
              className="login-quiet-btn inline-flex cursor-pointer items-center justify-end"
              onClick={() => {
                setUseRecovery((prev) => !prev);
                reset({ code: '' });
              }}
            >
              {useRecovery
                ? canUseTotp
                  ? m.auth_mfaTotpToggle()
                  : m.auth_mfaPasskeyToggle()
                : m.auth_mfaRecoveryToggle()}
            </button>
          )}
        </div>
      </div>
    </AuthShell>
  );
}
