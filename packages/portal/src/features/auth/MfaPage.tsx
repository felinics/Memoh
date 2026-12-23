import { zodResolver } from '@hookform/resolvers/zod';
import { AuthOutcome, parseApiError, type VerifyMFAChallengeResponse } from '@memoh/api-sdk';
import { Button, CalloutBanner, FieldStack, Input, InputOTP } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { Fingerprint } from 'lucide-react';
import { useEffect, useMemo, useRef, useState, type MouseEvent } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { MFA_EXPIRED_CODE, isWebAuthnCanceledError } from '#shared/api/errors';
import { FEATURE_IAM_PASSKEY, hasSiteFeature } from '#shared/auth/capabilities';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { reconcileSignInLocale } from '#shared/auth/loginLocale';
import { prepareAuthenticatedSession } from '#shared/auth/tenantLifecycle';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { ossPortalHref } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';
import { clearPendingMfaChallenge, getPendingMfaChallenge } from '#shared/session/mfaSession';
import { AuthShell, prefersReducedMotion, type AuthFlowDirection } from './AuthShell';
import { useCrossTabLoginSync } from './useCrossTabLoginSync';

const EXIT_DURATION_MS = 175;
const MAX_MFA_ATTEMPTS = 5;

/**
 * Codes meaning the MFA ticket itself is unusable (expired, exhausted, revoked, or its user changed state),
 * so retrying on this page cannot succeed and the user must sign in again.
 */
const EXPIRED_MFA_TICKET_CODES: ReadonlySet<string> = new Set([
  MFA_EXPIRED_CODE,
  'iam.invalid_credentials',
  'iam.totp_not_enabled',
  'iam.user_inactive',
  'auth.unauthenticated',
  'auth.invalid_token',
]);

/** Minimum recovery code characters (excluding separators) before submitting, so typos do not burn attempts. */
const MIN_RECOVERY_CODE_CHARS = 8;
const RECOVERY_CODE_SEPARATORS = /[\s\u2010-\u2015\u2212\uFE58\uFE63\uFF0D-]+/gu;

/**
 * Normalizes a pasted recovery code: folds full-width characters, drops whitespace (including tabs and
 * non-breaking spaces) and ASCII or Unicode dashes, and uppercases the result.
 */
function normalizeRecoveryCode(raw: string): string {
  return raw.normalize('NFKC').replace(RECOVERY_CODE_SEPARATORS, '').toUpperCase();
}

function resolveMfaSubtitle(
  m: PortalMessages,
  flags: { readonly passkey: boolean; readonly totp: boolean; readonly recovery: boolean },
): string | undefined {
  const { passkey, totp, recovery } = flags;
  if (passkey && totp && recovery) return m.auth_mfaSubtitle();
  if (passkey && totp) return m.auth_mfaSubtitlePasskeyTotp();
  if (passkey && recovery) return m.auth_mfaSubtitlePasskeyRecovery();
  if (totp && recovery) return m.auth_mfaSubtitleTotpRecovery();
  if (passkey) return m.auth_mfaSubtitlePasskey();
  if (totp) return m.auth_mfaSubtitleTotp();
  if (recovery) return m.auth_mfaSubtitleRecovery();
  return undefined;
}

/** Remaining recovery codes at or below this count escalate the post-recovery reminder to a warning. */
const LOW_RECOVERY_CODES_THRESHOLD = 2;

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
  const siteMetaQuery = useSiteMetaQuery();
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
  const mfaHelpHref = ossPortalHref.loginHelp({
    topic: 'mfa',
    return_to: returnTo !== '/' ? returnTo : undefined,
  });

  const queryMethods = (searchParams.get('methods') ?? '')
    .split(',')
    .map((item) => item.trim().toLowerCase())
    .filter(Boolean);
  const methods = queryMethods.length > 0 ? queryMethods : (pending?.methods ?? []);

  const hasExplicitMethods = methods.length > 0;
  const supportsPasskeyMethod = !hasExplicitMethods || methods.includes('passkey');
  // Until site metadata loads, trust the advertised methods; once loaded, honor the instance passkey feature flag.
  const passkeyFeatureEnabled =
    !siteMetaQuery.data || hasSiteFeature(siteMetaQuery.data.capabilities, FEATURE_IAM_PASSKEY);
  const canUsePasskey = supportsWebAuthn() && passkeyFeatureEnabled && supportsPasskeyMethod;
  const canUseTotp = !hasExplicitMethods || methods.includes('totp');
  const canUseRecovery = !hasExplicitMethods || methods.includes('recovery_code');

  const [useRecovery, setUseRecovery] = useState(false);
  const [activeAction, setActiveAction] = useState<'code' | 'passkey' | null>(null);
  const [exiting, setExiting] = useState(false);
  const busy = activeAction !== null || exiting;
  const exitTimerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);
  const invalidAttemptsRef = useRef(0);
  const codeContainerRef = useRef<HTMLDivElement | null>(null);
  const [codeFocusTick, setCodeFocusTick] = useState(0);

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

  useCrossTabLoginSync({
    returnTo,
    enabled: !exiting,
  });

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
  const recoveryCodeComplete = normalizeRecoveryCode(watchedCode).length >= MIN_RECOVERY_CODE_CHARS;

  useEffect(() => {
    if (!showCodeForm || busy) return;
    if (showPasskeyButton && codeFocusTick === 0) return;
    codeContainerRef.current?.querySelector('input')?.focus();
  }, [showCodeForm, showPasskeyButton, codeFocusTick, busy]);

  function remindAboutRecoveryCodes(result: VerifyMFAChallengeResponse) {
    if (!result.usedRecoveryCode) return;
    const remaining = result.recoveryCodesRemaining;
    const action = {
      label: m.auth_recoveryCodesReminderAction(),
      onClick: () => {
        void navigate({ href: ossPortalHref.settings('account', { focus: 'account.security.mfa' }) });
      },
    };
    if (remaining === 0) {
      toast.warning(m.auth_recoveryCodesExhaustedReminder(), { duration: 15_000, action });
      return;
    }
    if (remaining <= LOW_RECOVERY_CODES_THRESHOLD) {
      const message =
        remaining === 1
          ? m.auth_recoveryCodesLowReminderOne()
          : m.auth_recoveryCodesLowReminder({ count: String(remaining) });
      toast.warning(message, { duration: 15_000, action });
      return;
    }
    toast.info(m.auth_recoveryCodeUsedReminder({ count: String(remaining) }), { duration: 10_000, action });
  }

  async function completeAuthenticated(
    activeTenantId: string | undefined,
    user: { readonly id?: string; readonly locale?: string } | undefined,
  ) {
    clearPendingMfaChallenge();
    prepareAuthenticatedSession(queryClient, {
      activeTenantId,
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
    const trimmed = recoveryMode ? normalizeRecoveryCode(rawCode) : rawCode.trim();
    if (!trimmed || busy) return;
    setActiveAction('code');
    try {
      const resp = await authClient.verifyMFAChallenge({
        mfaTicket,
        totpCode: recoveryMode ? '' : trimmed,
        recoveryCode: recoveryMode ? trimmed : '',
      });
      if (resp.outcome === AuthOutcome.AUTHENTICATED) {
        remindAboutRecoveryCodes(resp);
        await completeAuthenticated(resp.activeTenantId, resp.user);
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
        setError(
          'code',
          { type: 'server', message: recoveryMode ? m.auth_mfaRecoveryInvalid() : m.auth_mfaTotpInvalid() },
          { shouldFocus: false },
        );
        setCodeFocusTick((prev) => prev + 1);
        return;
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
    if (effectiveRecoveryMode && normalizeRecoveryCode(values.code).length < MIN_RECOVERY_CODE_CHARS) {
      setError('code', { type: 'validate', message: m.auth_mfaRecoveryIncomplete() }, { shouldFocus: true });
      return;
    }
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
        await completeAuthenticated(finishResp.activeTenantId, finishResp.user);
        return;
      }
      toast.error(m.common_unknownError());
    } catch (error) {
      if (isWebAuthnCanceledError(error)) {
        return;
      }
      const apiErr = parseApiError(error);
      if (EXPIRED_MFA_TICKET_CODES.has(apiErr.code) || (phase === 'begin' && apiErr.code === 'iam.mfa_invalid')) {
        await redirectMfaExpired();
        return;
      }
      if (phase === 'finish' && (apiErr.code === 'iam.mfa_invalid' || apiErr.code === 'iam.passkey_invalid')) {
        invalidAttemptsRef.current += 1;
        if (invalidAttemptsRef.current >= MAX_MFA_ATTEMPTS) {
          await redirectMfaExpired();
          return;
        }
        toast.error(m.auth_mfaPasskeyInvalid());
        return;
      }
      toast.error(formatError(error, m.common_unknownError()));
    } finally {
      setActiveAction(null);
    }
  }

  const subtitle = noAvailableMethod
    ? undefined
    : effectiveRecoveryMode && !showPasskeyButton
      ? m.auth_mfaSubtitleRecovery()
      : resolveMfaSubtitle(m, { passkey: canUsePasskey, totp: canUseTotp, recovery: canUseRecovery });

  return (
    <AuthShell
      headline={m.auth_mfaTitle()}
      subtitle={subtitle}
      flowKey={flowKey}
      flowDirection={flowTrack.direction}
      exiting={exiting}
    >
      <div className="flex w-full flex-col gap-3">
        {noAvailableMethod && (
          <CalloutBanner tone="warning">
            <span data-sentry-unmask="">
              {!passkeyFeatureEnabled ? m.auth_mfaPasskeyDisabledNotice() : m.auth_mfaUnavailableNotice()}
            </span>
          </CalloutBanner>
        )}

        {showPasskeyButton && (
          <div className="flex w-full flex-col gap-1.5">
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
            <p data-sentry-unmask="" className="text-center text-[12px] leading-relaxed text-ink-3">
              {m.auth_mfaPasskeyCrossDeviceHint()}
            </p>
          </div>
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
            <div ref={codeContainerRef} className="contents">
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
            </div>
            <Button
              type="submit"
              variant="primary"
              size="md"
              loading={activeAction === 'code'}
              disabled={busy || (effectiveRecoveryMode ? !recoveryCodeComplete : watchedCode.trim().length < 6)}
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
                setCodeFocusTick((prev) => prev + 1);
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

        <div className="flex items-center justify-center text-[13px]">
          <a
            href={mfaHelpHref}
            data-sentry-unmask=""
            aria-disabled={busy || undefined}
            tabIndex={busy ? -1 : undefined}
            onClick={(event: MouseEvent<HTMLAnchorElement>) => {
              if (busy) {
                event.preventDefault();
                return;
              }
              if (
                !event.defaultPrevented &&
                event.button === 0 &&
                !event.metaKey &&
                !event.ctrlKey &&
                !event.shiftKey &&
                !event.altKey
              ) {
                event.preventDefault();
                void navigate({ href: mfaHelpHref });
              }
            }}
            className="login-quiet-btn inline-flex items-center justify-center"
          >
            {m.auth_troubleSigningIn()}
          </a>
        </div>
      </div>
    </AuthShell>
  );
}
