import { AuthOutcome, isApiErrorCode, parseApiError } from '@memoh/api-sdk';
import { Button, CalloutBanner, Select } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { useLocation, useNavigate, useRouter } from '@tanstack/react-router';
import { useEffect, useRef, useState } from 'react';
import { toast } from 'sonner';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import {
  TENANT_INVITATION_NOT_FOUND_CODE,
  TENANT_INVITE_SIGNUP_DISABLED_CODE,
  isUserCanceledError,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { AUTH_METHOD_EMAIL_OTP } from '#shared/auth/capabilities';
import { recordLastAuthMethod } from '#shared/auth/lastAuthMethod';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { reconcileSignInLocale } from '#shared/auth/loginLocale';
import { prepareAuthenticatedSession } from '#shared/auth/tenantLifecycle';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { TENANT_INVITE_PATH_PREFIX, ossPortalHref } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { SUPPORTED_LOCALES, markPreLoginLocaleOverride, normalizeLocale, useLocale, useMessages } from '#shared/i18n';
import { setPendingMfaChallenge } from '#shared/session/mfaSession';
import { AuthShell, prefersReducedMotion } from './AuthShell';
import { useCrossTabLoginSync } from './useCrossTabLoginSync';

const MAGIC_TOKEN_PREFIX = 'mc_mlk_';
const EXIT_DURATION_MS = 175;

const TERMINAL_MAGIC_LINK_ERROR_CODES: readonly string[] = ['iam.otp_challenge_not_found', 'iam.otp_invalid'];

const TENANT_INVITE_ERROR_CODES: ReadonlySet<string> = new Set([
  TENANT_INVITATION_NOT_FOUND_CODE,
  TENANT_INVITE_SIGNUP_DISABLED_CODE,
]);

interface MagicLinkInviteError {
  readonly code: string;
  readonly text: string;
}

function readMagicTokenFromHash(): string {
  if (typeof window === 'undefined') return '';
  const raw = window.location.hash.replace(/^#/, '').trim();
  return raw.startsWith(MAGIC_TOKEN_PREFIX) && raw.length > MAGIC_TOKEN_PREFIX.length ? raw : '';
}

/**
 * Email magic link confirmation page (/login/magic).
 * Reads the one-time `#mc_mlk_<token>` fragment into memory, scrubs the URL hash immediately,
 * and requires an explicit button click to invoke VerifyEmailMagicLink so email link scanners
 * and browser prefetchers cannot consume the link automatically.
 */
export function MagicLinkPage() {
  const siteMetaQuery = useSiteMetaQuery();
  const m = useMessages();
  const { locale, setLocale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const location = useLocation();
  const navigate = useNavigate();
  const router = useRouter();
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();

  const searchParams = new URLSearchParams(location.searchStr);
  const rawReturnTo = sanitizeReturnTo(searchParams.get('return_to'));
  const rawInviteToken = searchParams.get('invite_token')?.trim() ?? '';
  const signupInviteCode = searchParams.get('signup_invite_code')?.trim() ?? '';

  const [token] = useState<string>(readMagicTokenFromHash);
  const [inviteDismissed, setInviteDismissed] = useState(false);
  const [inviteError, setInviteError] = useState<MagicLinkInviteError | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [exiting, setExiting] = useState(false);
  const [terminalError, setTerminalError] = useState<string | null>(null);
  const [retryableError, setRetryableError] = useState<string | null>(null);
  const exitTimerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);

  const isTenantInviteReturnTo = rawReturnTo.startsWith(TENANT_INVITE_PATH_PREFIX);
  const stripInviteContext = inviteDismissed || inviteError !== null;
  const returnTo = stripInviteContext && isTenantInviteReturnTo ? '/' : rawReturnTo;
  const inviteToken = inviteDismissed ? '' : rawInviteToken;
  const busy = submitting || exiting;

  useEffect(() => {
    mountedRef.current = true;
    if (typeof window !== 'undefined' && window.location.hash) {
      window.history.replaceState(window.history.state, '', `${window.location.pathname}${window.location.search}`);
    }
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

  const cleanNonInviteReturnTo = isTenantInviteReturnTo ? '/' : rawReturnTo;
  const loginBackHref = ossPortalHref.login(returnTo !== '/' ? { return_to: returnTo } : undefined);
  const cleanLoginHref = ossPortalHref.login(
    cleanNonInviteReturnTo !== '/' ? { return_to: cleanNonInviteReturnTo } : undefined,
  );

  function handleContinueWithoutInvite() {
    if (busy) return;
    const hadQueryInviteToken = Boolean(inviteToken);
    setInviteDismissed(true);
    setInviteError(null);
    setRetryableError(null);

    const nextParams = new URLSearchParams(location.searchStr);
    nextParams.delete('invite_token');
    if (isTenantInviteReturnTo) {
      nextParams.delete('return_to');
    }
    const nextQuery = nextParams.toString();
    const nextHref = nextQuery ? `${location.pathname}?${nextQuery}` : location.pathname;
    router.history.replace(nextHref, router.history.location.state);

    // When the unavailable invitation came from server-side challenge state (not URL query),
    // retrying the same magic link would re-apply it, so route directly to a clean /login screen.
    if (!hadQueryInviteToken) {
      void navigate({ href: cleanLoginHref, replace: true });
    }
  }

  async function completeAuthenticated(
    activeTenantId: string | undefined,
    user: { readonly id?: string; readonly locale?: string } | undefined,
  ) {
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
    if (siteMetaQuery.data?.capabilities?.needsInitialSetup) {
      await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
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

  async function handleConfirmSignIn() {
    if (!token || busy || terminalError) return;
    setSubmitting(true);
    setRetryableError(null);
    setInviteError(null);
    try {
      const resp = await authClient.verifyEmailMagicLink({
        magicToken: token,
        tenantInvitationToken: inviteToken,
        signupInviteCode,
        userDisplayName: '',
        tenantDisplayName: '',
      });

      switch (resp.outcome) {
        case AuthOutcome.AUTHENTICATED:
          recordLastAuthMethod(AUTH_METHOD_EMAIL_OTP);
          await completeAuthenticated(resp.activeTenantId, resp.user);
          return;
        case AuthOutcome.MFA_REQUIRED:
          recordLastAuthMethod(AUTH_METHOD_EMAIL_OTP);
          setPendingMfaChallenge({
            ticket: resp.mfaTicket ?? '',
            methods: resp.mfaMethods ?? [],
            returnTo,
          });
          await navigate({
            href: ossPortalHref.loginMfa({
              return_to: returnTo !== '/' ? returnTo : undefined,
              methods: resp.mfaMethods.length > 0 ? resp.mfaMethods.join(',') : undefined,
            }),
            replace: true,
          });
          return;
        case AuthOutcome.SIGNUP_REQUIRED: {
          recordLastAuthMethod(AUTH_METHOD_EMAIL_OTP);
          const signupHref =
            returnTo && returnTo !== '/'
              ? `/signup/complete?return_to=${encodeURIComponent(returnTo)}`
              : '/signup/complete';
          await navigate({ href: signupHref, replace: true });
          return;
        }
        case AuthOutcome.INVITE_REQUIRED:
          await navigate({
            href: ossPortalHref.login({
              outcome: 'INVITE_REQUIRED',
              return_to: returnTo !== '/' ? returnTo : undefined,
            }),
            replace: true,
          });
          return;
        default: {
          const outcomeName = AuthOutcome[resp.outcome];
          if (typeof outcomeName === 'string' && resp.outcome !== AuthOutcome.UNSPECIFIED) {
            await navigate({
              href: ossPortalHref.login({
                outcome: outcomeName,
                return_to: returnTo !== '/' ? returnTo : undefined,
              }),
              replace: true,
            });
            return;
          }
          toast.error(m.common_unknownError());
        }
      }
    } catch (error) {
      if (isUserCanceledError(error)) {
        return;
      }
      if (TERMINAL_MAGIC_LINK_ERROR_CODES.some((code) => isApiErrorCode(error, code))) {
        setTerminalError(formatError(error, m.auth_magicLinkInvalid()));
        return;
      }
      const parsed = parseApiError(error);
      if (TENANT_INVITE_ERROR_CODES.has(parsed.code)) {
        const text =
          parsed.code === TENANT_INVITATION_NOT_FOUND_CODE
            ? m.auth_tenantInviteUnavailableNotice()
            : formatError(error, m.common_unknownError());
        setInviteError({ code: parsed.code, text });
        return;
      }
      setRetryableError(formatError(error, m.common_unknownError()));
    } finally {
      if (mountedRef.current) {
        setSubmitting(false);
      }
    }
  }

  const languageSwitcher = (
    <Select
      variant="quiet"
      aria-label={m.appearance_languageLabel()}
      value={locale}
      disabled={busy}
      data-sentry-unmask=""
      options={SUPPORTED_LOCALES.map((item) => ({ value: item.code, label: item.label }))}
      onValueChange={(value) => {
        const next = normalizeLocale(value);
        if (next === locale) return;
        setLocale(next);
        markPreLoginLocaleOverride(next);
      }}
    />
  );

  const invalidState = !token || terminalError !== null;
  const flowKey = invalidState ? 'magic-invalid' : 'magic-confirm';

  return (
    <AuthShell
      headline={m.auth_magicLinkTitle()}
      subtitle={invalidState ? undefined : m.auth_magicLinkDesc()}
      flowKey={flowKey}
      topRight={languageSwitcher}
      exiting={exiting}
    >
      {invalidState ? (
        <div className="flex w-full flex-col gap-3">
          <CalloutBanner tone="warning">
            <span data-sentry-unmask="">{terminalError ?? m.auth_magicLinkInvalid()}</span>
          </CalloutBanner>
          <Button
            type="button"
            variant="primary"
            size="md"
            data-sentry-unmask=""
            onClick={() => void navigate({ href: loginBackHref, replace: true })}
            className="login-primary-btn w-full"
          >
            {m.auth_backToLogin()}
          </Button>
        </div>
      ) : inviteError ? (
        <div className="flex w-full flex-col items-center gap-3">
          <CalloutBanner tone="danger" className="w-full">
            <span data-sentry-unmask="">{inviteError.text}</span>
          </CalloutBanner>
          <Button
            type="button"
            variant="primary"
            size="md"
            data-sentry-unmask=""
            disabled={busy}
            onClick={handleContinueWithoutInvite}
            className="login-primary-btn w-full"
          >
            {m.auth_continueWithoutInvite()}
          </Button>
          <button
            type="button"
            data-sentry-unmask=""
            disabled={busy}
            onClick={() => void navigate({ href: cleanLoginHref, replace: true })}
            className="login-quiet-btn inline-flex cursor-pointer items-center justify-center text-[13px]"
          >
            {m.auth_backToLogin()}
          </button>
        </div>
      ) : (
        <div className="flex w-full flex-col items-center gap-3">
          {retryableError && (
            <CalloutBanner tone="danger" className="w-full">
              <span data-sentry-unmask="">{retryableError}</span>
            </CalloutBanner>
          )}
          <Button
            type="button"
            variant="primary"
            size="md"
            data-sentry-unmask=""
            loading={submitting}
            disabled={busy}
            onClick={() => void handleConfirmSignIn()}
            className="login-primary-btn w-full"
          >
            {m.auth_magicLinkSubmit()}
          </Button>
          <button
            type="button"
            data-sentry-unmask=""
            disabled={busy}
            onClick={() => void navigate({ href: loginBackHref, replace: true })}
            className="login-quiet-btn inline-flex cursor-pointer items-center justify-center text-[13px]"
          >
            {m.auth_backToLogin()}
          </button>
        </div>
      )}
    </AuthShell>
  );
}
