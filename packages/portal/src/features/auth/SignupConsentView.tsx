import { AuthOutcome, SignupTenantMode, parseApiError, type PendingSignup } from '@memoh/api-sdk';
import { Button, CalloutBanner, Select, Spinner } from '@memoh/ui';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { ArrowUpRight, Check, Mail } from 'lucide-react';
import { useEffect, useRef, useState, type ReactNode } from 'react';
import { toast } from 'sonner';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import {
  INITIAL_SETUP_ALREADY_DONE_CODE,
  TENANT_INVITATION_NOT_FOUND_CODE,
  TENANT_INVITE_SIGNUP_DISABLED_CODE,
  isEmailTakenError,
  isLegalAcceptanceRequiredError,
  isSignupAdmissionError,
  isSignupTicketInvalidError,
  isTransientLoadError,
  isUserCanceledError,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { formatTenantRoleLabel } from '#shared/auth/labels';
import {
  clearPendingOAuthMethod,
  consumePendingOAuthMethod,
  formatOAuthAuthMethod,
  recordLastAuthMethod,
} from '#shared/auth/lastAuthMethod';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { reconcileSignInLocale } from '#shared/auth/loginLocale';
import { prepareAuthenticatedSession } from '#shared/auth/tenantLifecycle';
import { TENANT_INVITE_PATH_PREFIX, ossPortalHref } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { SUPPORTED_LOCALES, markPreLoginLocaleOverride, normalizeLocale, useLocale, useMessages } from '#shared/i18n';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { AuthShell, prefersReducedMotion } from './AuthShell';
import {
  isSafeLegalDocumentUrl,
  resolveLegalDocumentLabel,
  toAcceptedAgreements,
  type LegalDocumentDescriptor,
} from './legalDocuments';
import { useCrossTabLoginSync } from './useCrossTabLoginSync';

const EXIT_DURATION_MS = 175;

const TENANT_INVITE_ERROR_CODES: ReadonlySet<string> = new Set([
  TENANT_INVITATION_NOT_FOUND_CODE,
  TENANT_INVITE_SIGNUP_DISABLED_CODE,
]);

export interface SignupNotice {
  readonly tone: 'warning' | 'danger';
  readonly text: string;
}

function resolvePostSignupDestination(
  serverReturnTo: string | undefined,
  pendingReturnTo: string | undefined,
  fallbackReturnTo: string,
): string {
  const serverSafe = sanitizeReturnTo(serverReturnTo);
  if (serverSafe !== '/') {
    return serverSafe;
  }
  const pendingSafe = sanitizeReturnTo(pendingReturnTo);
  if (pendingSafe !== '/') {
    return pendingSafe;
  }
  return sanitizeReturnTo(fallbackReturnTo);
}

/**
 * Compact identity subtitle placed directly beneath the heading so the email and invited tenant
 * stay clear without rendering a vestigial read-only input box or redundant multi-line subtitle.
 */
export function SignupIdentitySubtitle({
  email,
  verified = false,
  joiningTenantName,
  joiningTenantRole,
}: {
  readonly email?: string;
  readonly verified?: boolean;
  readonly joiningTenantName?: string;
  readonly joiningTenantRole?: string;
}) {
  const m = useMessages();
  if (!email && !joiningTenantName) {
    return null;
  }

  return (
    <div className="flex max-w-full flex-col items-center gap-1.5">
      {email && (
        <div className="login-identity-pill inline-flex max-w-full items-center gap-2 px-3.5 py-1.5 text-[14px] font-medium text-ink">
          {verified ? (
            <Check size={14} strokeWidth={2.4} aria-hidden="true" className="shrink-0 text-status-ok" />
          ) : (
            <Mail size={14} strokeWidth={1.85} aria-hidden="true" className="shrink-0 text-ink-3" />
          )}
          <span className="min-w-0 truncate select-text">{email}</span>
        </div>
      )}
      {joiningTenantName && (
        <div className="inline-flex max-w-full items-center justify-center gap-x-2 text-[12.5px] text-ink-3">
          <span data-sentry-unmask="" className="shrink-0">
            {m.auth_signupJoiningTenantLabel()}
          </span>
          <span className="truncate font-medium text-ink-2">
            {joiningTenantName}
            {joiningTenantRole ? ` (${formatTenantRoleLabel(joiningTenantRole, m)})` : ''}
          </span>
        </div>
      )}
    </div>
  );
}

/**
 * Renders server-provided legal documents as crisp monochrome rows aligned with .login-scope surfaces.
 * Unsafe URLs degrade to plain text rows while valid URLs open in a new tab with external-link affordance.
 */
function LegalDocumentList({ documents }: { readonly documents: readonly LegalDocumentDescriptor[] }) {
  const m = useMessages();

  if (documents.length === 0) {
    return null;
  }

  const localizedLegalDocTypes: Readonly<Record<string, string>> = {
    terms_of_service: m.auth_legalDocTypes_terms_of_service(),
    acceptable_use_policy: m.auth_legalDocTypes_acceptable_use_policy(),
    privacy_policy: m.auth_legalDocTypes_privacy_policy(),
    data_processing_addendum: m.auth_legalDocTypes_data_processing_addendum(),
    cookie_policy: m.auth_legalDocTypes_cookie_policy(),
  };

  return (
    <div className="flex w-full flex-col gap-2">
      <p data-sentry-unmask="" className="px-0.5 text-[12px] leading-snug text-ink-3">
        {m.auth_signupConsentListLead()}
      </p>
      <div className="login-doc-list flex w-full flex-col">
        {documents.map((doc) => {
          const label = resolveLegalDocumentLabel(doc.type, localizedLegalDocTypes);
          const safeUrl = isSafeLegalDocumentUrl(doc.url) ? doc.url.trim() : null;
          return safeUrl ? (
            <a
              key={`${doc.type}:${doc.version}`}
              href={safeUrl}
              target="_blank"
              rel="noopener noreferrer"
              data-sentry-unmask=""
              className="login-doc-row flex h-10 w-full items-center justify-between gap-3 px-3.5 text-[13.5px] font-medium text-ink outline-none"
            >
              <span className="min-w-0 truncate">{label}</span>
              <ArrowUpRight
                size={14}
                strokeWidth={1.75}
                aria-hidden="true"
                className="login-doc-arrow shrink-0 text-ink-3"
              />
            </a>
          ) : (
            <div
              key={`${doc.type}:${doc.version}`}
              data-sentry-unmask=""
              className="login-doc-row flex h-10 w-full items-center justify-between gap-3 px-3.5 text-[13.5px] font-medium text-ink"
            >
              <span className="min-w-0 truncate">{label}</span>
            </div>
          );
        })}
      </div>
    </div>
  );
}

export interface SignupConsentActionsProps {
  readonly documents: readonly LegalDocumentDescriptor[];
  readonly notice?: SignupNotice | null;
  readonly primaryLabel: string;
  readonly cancelLabel: string;
  readonly submitting?: boolean;
  readonly canceling?: boolean;
  readonly refreshing?: boolean;
  readonly primaryDisabled?: boolean;
  readonly onConfirm: () => void;
  readonly onCancel: () => void;
}

export function SignupConsentActions({
  documents,
  notice = null,
  primaryLabel,
  cancelLabel,
  submitting = false,
  canceling = false,
  refreshing = false,
  primaryDisabled = false,
  onConfirm,
  onCancel,
}: SignupConsentActionsProps) {
  const busy = submitting || canceling;

  return (
    <div className="flex w-full flex-col gap-3.5">
      {notice && (
        <CalloutBanner tone={notice.tone}>
          <span data-sentry-unmask="">{notice.text}</span>
        </CalloutBanner>
      )}

      <LegalDocumentList documents={documents} />

      <div className="flex w-full flex-col items-center gap-2.5">
        <Button
          type="button"
          variant="primary"
          size="md"
          data-sentry-unmask=""
          loading={submitting || refreshing}
          disabled={busy || refreshing || primaryDisabled}
          onClick={onConfirm}
          className="login-primary-btn w-full"
        >
          {primaryLabel}
        </Button>

        <button
          type="button"
          data-sentry-unmask=""
          disabled={busy}
          onClick={onCancel}
          className="login-quiet-btn inline-flex cursor-pointer items-center justify-center gap-1.5 text-[13px]"
        >
          {canceling && <Spinner className="size-3" />}
          {cancelLabel}
        </button>
      </div>
    </div>
  );
}

export interface PendingSignupDismissOptions {
  readonly stripInviteReturnTo?: boolean;
}

export interface PendingSignupFlowProps {
  readonly fallbackReturnTo: string;
  readonly cancelLabel: string;
  readonly dismissLabel: string;
  readonly onDismiss: (options?: PendingSignupDismissOptions) => void;
}

/**
 * Unified server-driven pre-signup confirmation flow backed by the HttpOnly signup ticket cookie.
 * Renders directly in AuthShell for verified identity signups (Email OTP, Magic Link, OAuth, Google One Tap) on /signup/complete.
 */
export function PendingSignupFlow({ fallbackReturnTo, cancelLabel, dismissLabel, onDismiss }: PendingSignupFlowProps) {
  const m = useMessages();
  const { locale, setLocale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();

  const [terminalNotice, setTerminalNotice] = useState<SignupNotice | null>(null);
  const [stripInviteOnDismiss, setStripInviteOnDismiss] = useState(false);
  const [formNotice, setFormNotice] = useState<SignupNotice | null>(null);
  const [agreementsRefreshFailed, setAgreementsRefreshFailed] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [canceling, setCanceling] = useState(false);
  const [exiting, setExiting] = useState(false);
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

  const pendingQuery = useQuery({
    queryKey: portalQueryKeys.pendingSignup,
    queryFn: () => authClient.getPendingSignup({}),
    retry: false,
    staleTime: 0,
    gcTime: 0,
    refetchOnWindowFocus: false,
  });

  const pending: PendingSignup | undefined = pendingQuery.data?.pendingSignup;
  const isBootstrap = pending?.tenantMode === SignupTenantMode.BOOTSTRAP_INSTANCE;
  const isJoinInvited = pending?.tenantMode === SignupTenantMode.JOIN_INVITED_TENANT;
  const requiredDocuments = pending?.requiredLegalDocuments ?? [];
  const hasRequiredDocuments = requiredDocuments.length > 0;
  const invitedTenantName = pending?.invitedTenantName.trim() ?? '';
  const busy = submitting || canceling || exiting;
  const crossTabReturnTo = resolvePostSignupDestination(undefined, pending?.returnTo, fallbackReturnTo);

  useCrossTabLoginSync({
    returnTo: crossTabReturnTo,
    enabled: !exiting,
  });

  function dismissFlow() {
    queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
    onDismiss({ stripInviteReturnTo: stripInviteOnDismiss });
  }

  function refreshPendingSignupAgreements() {
    setAgreementsRefreshFailed(false);
    void pendingQuery.refetch().then((res) => {
      if (mountedRef.current) {
        setAgreementsRefreshFailed(res.isError);
      }
    });
  }

  async function finishAuthenticated(
    destination: string,
    activeTenantId: string | undefined,
    user: { readonly id?: string; readonly locale?: string } | undefined,
  ) {
    const pendingOAuth = consumePendingOAuthMethod();
    if (pendingOAuth) {
      recordLastAuthMethod(pendingOAuth);
    } else if (pending?.authMethod === 'OAUTH' && pending.oauthProvider) {
      const formatted = formatOAuthAuthMethod(pending.oauthProvider);
      if (formatted) {
        recordLastAuthMethod(formatted);
      }
    }
    queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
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
    if (isBootstrap) {
      await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
    }
    if (prefersReducedMotion()) {
      await navigate({ href: destination, replace: true });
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
    await navigate({ href: destination, replace: true });
  }

  async function handleConfirm() {
    if (!pending || busy || pendingQuery.isFetching || agreementsRefreshFailed || pendingQuery.isError) return;
    setSubmitting(true);
    setFormNotice(null);
    try {
      const resp = await authClient.completeSignup({
        displayName: '',
        tenantDisplayName: '',
        locale,
        acceptedAgreements: [...toAcceptedAgreements(requiredDocuments)],
      });

      const rawReturnDest = resolvePostSignupDestination(resp.returnTo, pending.returnTo, fallbackReturnTo);
      const safeNonInviteReturnTo = rawReturnDest.startsWith(TENANT_INVITE_PATH_PREFIX) ? '/' : rawReturnDest;

      switch (resp.outcome) {
        case AuthOutcome.AUTHENTICATED: {
          await finishAuthenticated(rawReturnDest, resp.activeTenantId, resp.user);
          return;
        }
        case AuthOutcome.INVITE_REQUIRED:
          queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
          await navigate({
            href: ossPortalHref.login({
              outcome: 'INVITE_REQUIRED',
              return_to: safeNonInviteReturnTo !== '/' ? safeNonInviteReturnTo : undefined,
            }),
            replace: true,
          });
          return;
        default: {
          const outcomeName = AuthOutcome[resp.outcome];
          if (typeof outcomeName === 'string' && resp.outcome !== AuthOutcome.UNSPECIFIED) {
            queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
            await navigate({
              href: ossPortalHref.login({
                outcome: outcomeName,
                return_to: safeNonInviteReturnTo !== '/' ? safeNonInviteReturnTo : undefined,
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
      if (isLegalAcceptanceRequiredError(error)) {
        setFormNotice({ tone: 'warning', text: m.auth_signupAgreementsUpdatedNotice() });
        refreshPendingSignupAgreements();
        return;
      }
      if (isSignupTicketInvalidError(error)) {
        queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
        setTerminalNotice({ tone: 'warning', text: m.auth_signupExpiredNotice() });
        return;
      }
      if (isEmailTakenError(error)) {
        queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
        setTerminalNotice({ tone: 'danger', text: m.auth_signupEmailExistsNotice() });
        return;
      }
      const parsed = parseApiError(error);
      if (parsed.code === INITIAL_SETUP_ALREADY_DONE_CODE) {
        void queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
        queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
        setTerminalNotice({
          tone: 'danger',
          text: formatError(error, m.auth_signupAdmissionFailedNotice()),
        });
        return;
      }
      if (isSignupAdmissionError(error)) {
        if (TENANT_INVITE_ERROR_CODES.has(parsed.code)) {
          setStripInviteOnDismiss(true);
        }
        queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
        setTerminalNotice({
          tone: 'danger',
          text: formatError(error, m.auth_signupAdmissionFailedNotice()),
        });
        return;
      }
      if (parsed.kind === 'invalid_input') {
        setFormNotice({ tone: 'danger', text: formatError(error, m.common_unknownError()) });
        return;
      }
      toast.error(formatError(error, m.common_unknownError()));
    } finally {
      setSubmitting(false);
    }
  }

  async function handleCancelPending() {
    if (busy) return;
    setCanceling(true);
    try {
      await authClient.cancelPendingSignup({});
    } catch (error) {
      if (!isSignupTicketInvalidError(error)) {
        toast.error(formatError(error, m.common_unknownError()));
      }
    } finally {
      clearPendingOAuthMethod();
      queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
      setCanceling(false);
      onDismiss();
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

  let description: ReactNode;
  let unmaskDescription = false;
  let content: ReactNode;
  let flowKey: string;

  if (terminalNotice) {
    flowKey = 'terminal';
    content = (
      <div className="flex w-full flex-col gap-3">
        <CalloutBanner tone={terminalNotice.tone}>
          <span data-sentry-unmask="">{terminalNotice.text}</span>
        </CalloutBanner>
        <Button
          type="button"
          variant="primary"
          size="md"
          data-sentry-unmask=""
          onClick={dismissFlow}
          className="login-primary-btn w-full"
        >
          {dismissLabel}
        </Button>
      </div>
    );
  } else if (pendingQuery.isPending) {
    flowKey = 'loading';
    content = (
      <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
        <Spinner />
        <span data-sentry-unmask="">{m.common_loading()}</span>
      </div>
    );
  } else if (pendingQuery.isError && (!pending || isSignupTicketInvalidError(pendingQuery.error))) {
    flowKey = 'error';
    const expired = isSignupTicketInvalidError(pendingQuery.error);
    const transient = !expired && isTransientLoadError(pendingQuery.error);
    content = transient ? (
      <div className="flex w-full flex-col gap-3">
        <CalloutBanner tone="danger">
          <span data-sentry-unmask="">{m.auth_signupLoadError()}</span>
        </CalloutBanner>
        <Button
          type="button"
          variant="secondary"
          size="md"
          data-sentry-unmask=""
          loading={pendingQuery.isFetching}
          onClick={() => void pendingQuery.refetch()}
          className="login-oauth-btn w-full"
        >
          <span className="login-oauth-label">{m.common_retry()}</span>
        </Button>
        <button
          type="button"
          data-sentry-unmask=""
          disabled={pendingQuery.isFetching}
          onClick={dismissFlow}
          className="login-quiet-btn mt-0.5 cursor-pointer self-center text-[13px]"
        >
          {dismissLabel}
        </button>
      </div>
    ) : (
      <div className="flex w-full flex-col gap-3">
        <CalloutBanner tone={expired ? 'warning' : 'danger'}>
          <span data-sentry-unmask="">
            {expired ? m.auth_signupExpiredNotice() : formatError(pendingQuery.error, m.auth_signupExpiredNotice())}
          </span>
        </CalloutBanner>
        <Button
          type="button"
          variant="primary"
          size="md"
          data-sentry-unmask=""
          onClick={dismissFlow}
          className="login-primary-btn w-full"
        >
          {dismissLabel}
        </Button>
      </div>
    );
  } else if (!pending) {
    flowKey = 'empty';
    content = (
      <div className="flex w-full flex-col gap-3">
        <CalloutBanner tone="warning">
          <span data-sentry-unmask="">{m.auth_signupExpiredNotice()}</span>
        </CalloutBanner>
        <Button
          type="button"
          variant="primary"
          size="md"
          data-sentry-unmask=""
          onClick={dismissFlow}
          className="login-primary-btn w-full"
        >
          {dismissLabel}
        </Button>
      </div>
    );
  } else {
    flowKey = 'confirm';
    const hasIdentity = Boolean(pending.email || (isJoinInvited && invitedTenantName));
    description = hasIdentity ? (
      <SignupIdentitySubtitle
        email={pending.email}
        verified
        joiningTenantName={isJoinInvited && invitedTenantName ? invitedTenantName : undefined}
        joiningTenantRole={isJoinInvited && invitedTenantName ? pending.invitedRole : undefined}
      />
    ) : undefined;
    unmaskDescription = false;
    const primaryLabel = hasRequiredDocuments ? m.auth_signupConsentAgreeSubmit() : m.auth_signupCompleteSubmit();
    content = (
      <div className="flex w-full flex-col gap-3">
        {(agreementsRefreshFailed || pendingQuery.isError) && !pendingQuery.isFetching && (
          <InlineRefreshErrorBanner
            error={pendingQuery.error}
            fallback={m.auth_signupLoadError()}
            onRetry={refreshPendingSignupAgreements}
            retrying={pendingQuery.isFetching}
            className="w-full"
          />
        )}
        <SignupConsentActions
          documents={requiredDocuments}
          notice={formNotice}
          primaryLabel={primaryLabel}
          cancelLabel={cancelLabel}
          submitting={submitting}
          canceling={canceling}
          refreshing={pendingQuery.isFetching}
          primaryDisabled={agreementsRefreshFailed || pendingQuery.isError}
          onConfirm={() => void handleConfirm()}
          onCancel={() => void handleCancelPending()}
        />
      </div>
    );
  }

  return (
    <AuthShell
      headline={m.auth_signupCompleteTitle()}
      subtitle={description}
      unmaskSubtitle={unmaskDescription}
      flowKey={flowKey}
      topRight={languageSwitcher}
      exiting={exiting}
      busy={pendingQuery.isPending}
    >
      {content}
    </AuthShell>
  );
}
