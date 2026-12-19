import { AuthOutcome, SignupTeamMode, parseApiError, type PendingSignup } from '@memoh/api-sdk';
import {
  Button,
  CalloutBanner,
  DialogBackdrop,
  DialogDescription,
  DialogPopup,
  DialogPortal,
  DialogRoot,
  DialogTitle,
  Spinner,
} from '@memoh/ui';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { ArrowUpRight, Check, Mail } from 'lucide-react';
import { useState, type ReactNode } from 'react';
import { toast } from 'sonner';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import {
  isEmailTakenError,
  isLegalAcceptanceRequiredError,
  isSignupAdmissionError,
  isSignupTicketInvalidError,
  isTransientLoadError,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { formatTeamRoleLabel } from '#shared/auth/labels';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { prepareAuthenticatedSession } from '#shared/auth/teamLifecycle';
import { useLocale, useMessages } from '#shared/i18n';
import { AuthShell } from './AuthShell';
import {
  isSafeLegalDocumentUrl,
  resolveLegalDocumentLabel,
  toAcceptedAgreements,
  type LegalDocumentDescriptor,
} from './legalDocuments';

export interface SignupDialogNotice {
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
 * Compact identity subtitle placed directly beneath the heading so the email and invited team
 * stay clear without rendering a vestigial read-only input box or redundant multi-line subtitle.
 */
function SignupIdentitySubtitle({
  email,
  verified = false,
  joiningTeamName,
  joiningTeamRole,
}: {
  readonly email?: string;
  readonly verified?: boolean;
  readonly joiningTeamName?: string;
  readonly joiningTeamRole?: string;
}) {
  const m = useMessages();
  if (!email && !joiningTeamName) {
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
      {joiningTeamName && (
        <div className="inline-flex max-w-full items-center justify-center gap-x-2 text-[12.5px] text-ink-3">
          <span data-sentry-unmask="" className="shrink-0">
            {m.auth_signupJoiningTeamLabel()}
          </span>
          <span className="truncate font-medium text-ink-2">
            {joiningTeamName}
            {joiningTeamRole ? ` (${formatTeamRoleLabel(joiningTeamRole, m)})` : ''}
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

interface LoginConsentDialogShellProps {
  readonly open: boolean;
  readonly loading: boolean;
  readonly title: string;
  readonly description?: ReactNode;
  readonly unmaskDescription?: boolean;
  readonly onRequestClose: () => void;
  readonly children: ReactNode;
}

/**
 * Monochrome modal dialog shell styled directly in .login-scope so inline auth consent matches
 * the cardless login canvas rather than generic settings dialogs.
 */
function LoginConsentDialogShell({
  open,
  loading,
  title,
  description,
  unmaskDescription = true,
  onRequestClose,
  children,
}: LoginConsentDialogShellProps) {
  return (
    <DialogRoot
      open={open}
      onOpenChange={(nextOpen, eventDetails) => {
        if (!nextOpen) {
          if (loading) {
            eventDetails.cancel();
            return;
          }
          onRequestClose();
        }
      }}
      disablePointerDismissal={loading}
    >
      <DialogPortal>
        <DialogBackdrop className="fixed inset-0 z-50 bg-scrim backdrop-blur-[4px] transition-opacity duration-150 data-[starting-style]:opacity-0 data-[ending-style]:opacity-0" />
        <DialogPopup className="login-scope login-dialog-popup fixed top-1/2 left-1/2 z-50 flex w-[calc(100vw-2rem)] max-w-[23rem] -translate-x-1/2 -translate-y-1/2 flex-col items-center gap-4 p-6 text-ink outline-none transition-all duration-150 data-[starting-style]:scale-96 data-[starting-style]:opacity-0 data-[ending-style]:scale-96 data-[ending-style]:opacity-0">
          <div className="flex w-full flex-col items-center gap-1.5 text-center">
            <DialogTitle className="text-[19px] leading-snug font-semibold tracking-[-0.3px] text-ink">
              <span data-sentry-unmask="">{title}</span>
            </DialogTitle>
            {description && (
              <DialogDescription
                render={<div />}
                data-sentry-unmask={unmaskDescription ? '' : undefined}
                className="flex w-full justify-center pt-1 text-[13px] leading-relaxed text-ink-3"
              >
                {description}
              </DialogDescription>
            )}
          </div>
          <div className="flex w-full flex-col gap-3">{children}</div>
        </DialogPopup>
      </DialogPortal>
    </DialogRoot>
  );
}

interface SignupConsentActionsProps {
  readonly documents: readonly LegalDocumentDescriptor[];
  readonly notice?: SignupDialogNotice | null;
  readonly primaryLabel: string;
  readonly cancelLabel: string;
  readonly submitting?: boolean;
  readonly canceling?: boolean;
  readonly onConfirm: () => void;
  readonly onCancel: () => void;
}

function SignupConsentActions({
  documents,
  notice = null,
  primaryLabel,
  cancelLabel,
  submitting = false,
  canceling = false,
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
          loading={submitting}
          disabled={busy}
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

export interface SignupConsentDialogProps extends SignupConsentActionsProps {
  readonly open: boolean;
  readonly title: string;
  readonly email?: string;
  readonly showVerifiedBadge?: boolean;
  readonly joiningTeamName?: string;
  readonly joiningTeamRole?: string;
}

/**
 * Dedicated login-styled modal dialog for pre-signup legal consent and account confirmation.
 */
export function SignupConsentDialog({
  open,
  title,
  email,
  showVerifiedBadge = false,
  joiningTeamName,
  joiningTeamRole,
  submitting = false,
  canceling = false,
  onCancel,
  ...bodyProps
}: SignupConsentDialogProps) {
  const busy = submitting || canceling;
  const hasIdentity = Boolean(email || joiningTeamName);

  return (
    <LoginConsentDialogShell
      open={open}
      loading={busy}
      title={title}
      description={
        hasIdentity ? (
          <SignupIdentitySubtitle
            email={email}
            verified={showVerifiedBadge}
            joiningTeamName={joiningTeamName}
            joiningTeamRole={joiningTeamRole}
          />
        ) : undefined
      }
      unmaskDescription={false}
      onRequestClose={onCancel}
    >
      <SignupConsentActions submitting={submitting} canceling={canceling} onCancel={onCancel} {...bodyProps} />
    </LoginConsentDialogShell>
  );
}

export interface PendingSignupFlowProps {
  readonly presentation: 'dialog' | 'page';
  readonly open?: boolean;
  readonly fallbackReturnTo: string;
  readonly cancelLabel: string;
  readonly dismissLabel: string;
  readonly onDismiss: () => void;
  readonly onNonAuthOutcome?: (outcome: AuthOutcome) => void | Promise<void>;
}

/**
 * Shared server-driven pre-signup confirmation controller backed by the HttpOnly signup ticket cookie.
 * Renders as a login-styled modal dialog inline on /login (OTP) or inside AuthShell on /signup/complete (OAuth).
 */
export function PendingSignupFlow({
  presentation,
  open = true,
  fallbackReturnTo,
  cancelLabel,
  dismissLabel,
  onDismiss,
  onNonAuthOutcome,
}: PendingSignupFlowProps) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();

  const [terminalNotice, setTerminalNotice] = useState<SignupDialogNotice | null>(null);
  const [formNotice, setFormNotice] = useState<SignupDialogNotice | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [canceling, setCanceling] = useState(false);

  const active = presentation === 'page' || open;
  const pendingQuery = useQuery({
    queryKey: portalQueryKeys.pendingSignup,
    queryFn: () => authClient.getPendingSignup({}),
    enabled: active,
    retry: false,
    staleTime: 0,
    gcTime: 0,
    refetchOnWindowFocus: false,
  });

  if (!active) {
    return null;
  }

  const pending: PendingSignup | undefined = pendingQuery.data?.pendingSignup;
  const isBootstrap = pending?.teamMode === SignupTeamMode.BOOTSTRAP_INSTANCE;
  const isJoinInvited = pending?.teamMode === SignupTeamMode.JOIN_INVITED_TEAM;
  const requiredDocuments = pending?.requiredLegalDocuments ?? [];
  const hasRequiredDocuments = requiredDocuments.length > 0;
  const invitedTeamName = pending?.invitedTeamName.trim() ?? '';
  const busy = submitting || canceling;

  function dismissFlow() {
    queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
    onDismiss();
  }

  async function handleConfirm() {
    if (!pending || busy) return;
    setSubmitting(true);
    setFormNotice(null);
    try {
      const resp = await authClient.completeSignup({
        displayName: '',
        teamDisplayName: '',
        locale,
        acceptedAgreements: [...toAcceptedAgreements(requiredDocuments)],
      });

      switch (resp.outcome) {
        case AuthOutcome.AUTHENTICATED: {
          queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
          prepareAuthenticatedSession(queryClient, {
            activeTeamId: resp.activeTeamId,
            userId: resp.user?.id,
            onResetSession: lifecycle.onLoggedOut,
          });
          if (isBootstrap) {
            await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
          }
          const destination = resolvePostSignupDestination(resp.returnTo, pending.returnTo, fallbackReturnTo);
          await navigate({ href: destination, replace: true });
          return;
        }
        case AuthOutcome.INVITE_REQUIRED:
          queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
          if (onNonAuthOutcome) {
            await onNonAuthOutcome(resp.outcome);
          } else {
            await navigate({ href: '/login?outcome=INVITE_REQUIRED', replace: true });
          }
          return;
        default: {
          const outcomeName = AuthOutcome[resp.outcome];
          if (typeof outcomeName === 'string' && resp.outcome !== AuthOutcome.UNSPECIFIED) {
            queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
            if (onNonAuthOutcome) {
              await onNonAuthOutcome(resp.outcome);
            } else {
              await navigate({ href: `/login?outcome=${encodeURIComponent(outcomeName)}`, replace: true });
            }
            return;
          }
          toast.error(m.common_unknownError());
        }
      }
    } catch (error) {
      if (isLegalAcceptanceRequiredError(error)) {
        setFormNotice({ tone: 'warning', text: m.auth_signupAgreementsUpdatedNotice() });
        void pendingQuery.refetch();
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
      if (isSignupAdmissionError(error)) {
        queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
        setTerminalNotice({
          tone: 'danger',
          text: formatError(error, m.auth_signupAdmissionFailedNotice()),
        });
        return;
      }
      if (parseApiError(error).kind === 'invalid_input') {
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
      queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
      setCanceling(false);
      onDismiss();
    }
  }

  const isActivePending = !terminalNotice && !pendingQuery.isPending && !pendingQuery.isError && Boolean(pending);
  const dialogLoading =
    busy || (!terminalNotice && (pendingQuery.isPending || (pendingQuery.isError && pendingQuery.isFetching)));

  let description: ReactNode;
  let unmaskDescription = false;
  let content: ReactNode;

  if (terminalNotice) {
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
    content = (
      <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
        <Spinner />
        <span data-sentry-unmask="">{m.common_loading()}</span>
      </div>
    );
  } else if (pendingQuery.isError) {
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
    const hasIdentity = Boolean(pending.email || (isJoinInvited && invitedTeamName));
    description = hasIdentity ? (
      <SignupIdentitySubtitle
        email={pending.email}
        verified
        joiningTeamName={isJoinInvited && invitedTeamName ? invitedTeamName : undefined}
        joiningTeamRole={isJoinInvited && invitedTeamName ? pending.invitedRole : undefined}
      />
    ) : undefined;
    unmaskDescription = false;
    const primaryLabel = hasRequiredDocuments ? m.auth_signupConsentAgreeSubmit() : m.auth_signupCompleteSubmit();
    content = (
      <SignupConsentActions
        documents={requiredDocuments}
        notice={formNotice}
        primaryLabel={primaryLabel}
        cancelLabel={cancelLabel}
        submitting={submitting}
        canceling={canceling}
        onConfirm={() => void handleConfirm()}
        onCancel={() => void handleCancelPending()}
      />
    );
  }

  if (presentation === 'page') {
    return (
      <AuthShell headline={m.auth_signupCompleteTitle()} subtitle={description} unmaskSubtitle={unmaskDescription}>
        {content}
      </AuthShell>
    );
  }

  return (
    <LoginConsentDialogShell
      open={open}
      loading={dialogLoading}
      title={m.auth_signupCompleteTitle()}
      description={description}
      unmaskDescription={unmaskDescription}
      onRequestClose={() => {
        if (isActivePending) {
          void handleCancelPending();
        } else {
          dismissFlow();
        }
      }}
    >
      {content}
    </LoginConsentDialogShell>
  );
}

export type PendingSignupDialogProps = Omit<PendingSignupFlowProps, 'presentation' | 'open'> & {
  readonly open: boolean;
};

export function PendingSignupDialog(props: PendingSignupDialogProps) {
  return <PendingSignupFlow presentation="dialog" {...props} />;
}
