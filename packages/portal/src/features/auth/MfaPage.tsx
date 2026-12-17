import { zodResolver } from '@hookform/resolvers/zod';
import { AuthOutcome } from '@memoh/api-sdk';
import { Button, FieldStack, Input, InputOTP } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { Fingerprint } from 'lucide-react';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { prepareAuthenticatedSession } from '#shared/auth/teamLifecycle';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';
import { clearPendingMfaChallenge, getPendingMfaChallenge } from '#shared/session/mfaSession';
import { AuthShell, prefersReducedMotion } from './AuthShell';

const EXIT_DURATION_MS = 175;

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
  const returnTo = sanitizeReturnTo(searchParams.get('return_to') ?? pending?.returnTo);

  const queryMethods = (searchParams.get('methods') ?? '')
    .split(',')
    .map((item) => item.trim().toLowerCase())
    .filter(Boolean);
  const methods = queryMethods.length > 0 ? queryMethods : (pending?.methods ?? []);

  const canUsePasskey = supportsWebAuthn() && (methods.length === 0 || methods.includes('passkey'));
  const canUseTotp = methods.length === 0 || methods.includes('totp') || methods.includes('recovery_code');

  const [useRecovery, setUseRecovery] = useState(false);
  const [activeAction, setActiveAction] = useState<'code' | 'passkey' | null>(null);
  const [exiting, setExiting] = useState(false);
  const busy = activeAction !== null || exiting;
  const exitTimerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);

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

  async function completeAuthenticated(activeTeamId: string | undefined, userId: string | undefined) {
    clearPendingMfaChallenge();
    prepareAuthenticatedSession(queryClient, {
      activeTeamId,
      userId,
      onResetSession: lifecycle.onLoggedOut,
    });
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
        await completeAuthenticated(resp.activeTeamId, resp.user?.id);
        return;
      }
      toast.error(m.common_unknownError());
    } catch (error) {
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
    await submitMfaCode(values.code, useRecovery);
  }

  async function handlePasskeyMfa() {
    if (busy) return;
    setActiveAction('passkey');
    try {
      const beginResp = await authClient.beginPasskeyMFAChallenge({ mfaTicket });
      const assertionJson = await performPasskeyAssertion(beginResp.optionsJson);
      const finishResp = await authClient.finishPasskeyMFAChallenge({
        mfaTicket,
        challengeId: beginResp.challengeId,
        assertionJson,
      });
      if (finishResp.outcome === AuthOutcome.AUTHENTICATED) {
        await completeAuthenticated(finishResp.activeTeamId, finishResp.user?.id);
        return;
      }
      toast.error(m.common_unknownError());
    } catch (error) {
      toast.error(formatError(error, m.common_unknownError()));
    } finally {
      setActiveAction(null);
    }
  }

  return (
    <AuthShell headline={m.auth_mfaTitle()} subtitle={m.auth_mfaSubtitle()} exiting={exiting}>
      <div className="flex w-full flex-col gap-3">
        {canUsePasskey && (
          <Button
            type="button"
            variant={canUseTotp ? 'secondary' : 'primary'}
            size="md"
            data-sentry-unmask=""
            loading={activeAction === 'passkey'}
            leadingIcon={<Fingerprint size={18} aria-hidden="true" />}
            disabled={busy}
            onClick={() => void handlePasskeyMfa()}
            className={canUseTotp ? 'login-oauth-btn w-full gap-2.5' : 'login-primary-btn w-full gap-2.5'}
          >
            {canUseTotp ? (
              <span className="login-oauth-label">{m.auth_mfaPasskeyButton()}</span>
            ) : (
              m.auth_mfaPasskeyButton()
            )}
          </Button>
        )}

        {canUsePasskey && canUseTotp && (
          <div className="my-0.5 flex items-center gap-3">
            <span className="login-divider h-px flex-1" />
            <span data-sentry-unmask="" className="text-[12px] font-medium text-ink-3 opacity-75">
              {m.common_or()}
            </span>
            <span className="login-divider h-px flex-1" />
          </div>
        )}

        {canUseTotp && (
          <form
            data-sentry-block=""
            className="flex w-full flex-col gap-3"
            noValidate
            onSubmit={(event) => void handleSubmit(onSubmitCode)(event)}
          >
            {useRecovery ? (
              <FieldStack error={errors.code?.message}>
                <Input
                  type="text"
                  autoFocus={!canUsePasskey}
                  autoComplete="one-time-code"
                  autoCapitalize="none"
                  autoCorrect="off"
                  spellCheck={false}
                  enterKeyHint="go"
                  placeholder={m.auth_mfaCodePlaceholder()}
                  aria-label={m.auth_mfaCodeLabel()}
                  aria-invalid={Boolean(errors.code)}
                  disabled={busy}
                  className="login-input text-center font-mono tracking-widest"
                  {...register('code')}
                />
              </FieldStack>
            ) : (
              <FieldStack error={errors.code?.message}>
                <div className="w-full">
                  <Controller
                    control={control}
                    name="code"
                    render={({ field }) => (
                      <InputOTP
                        maxLength={6}
                        value={field.value}
                        onValueChange={field.onChange}
                        aria-label={m.auth_mfaCodeLabel()}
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
              disabled={busy || (useRecovery ? !watchedCode.trim() : watchedCode.trim().length < 6)}
              className="login-primary-btn mt-1 w-full"
            >
              {m.auth_mfaVerify()}
            </Button>
          </form>
        )}

        <div className="mt-1 flex items-center justify-between text-[13px]">
          {canUseTotp ? (
            <button
              type="button"
              data-sentry-unmask=""
              disabled={busy}
              className="login-quiet-btn cursor-pointer"
              onClick={() => {
                setUseRecovery((prev) => !prev);
                reset({ code: '' });
              }}
            >
              {useRecovery ? m.auth_mfaTotpToggle() : m.auth_mfaRecoveryToggle()}
            </button>
          ) : (
            <span />
          )}
          <button
            type="button"
            data-sentry-unmask=""
            disabled={busy}
            className="login-quiet-btn cursor-pointer"
            onClick={() => {
              clearPendingMfaChallenge();
              void navigate({ to: '/login', replace: true });
            }}
          >
            {m.common_back()}
          </button>
        </div>
      </div>
    </AuthShell>
  );
}
