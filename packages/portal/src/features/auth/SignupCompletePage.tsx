import { AuthOutcome, SignupWorkspaceMode, parseApiError, type PendingSignup } from '@memoh/api-sdk';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Check } from 'lucide-react';
import { useId, useState, type FormEvent } from 'react';
import { useNavigate, useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { authClient } from '#shared/api/clients';
import {
  formatErrorMessage,
  isEmailTakenError,
  isLegalAcceptanceRequiredError,
  isSignupAdmissionError,
  isSignupTicketInvalidError,
  isTransientLoadError,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { useI18n } from '#shared/i18n';
import { clearPendingSignupReturnTo, getPendingSignupReturnTo } from '#shared/session/signupSession';
import { setActiveTeamId } from '#shared/session/teamStore';
import { Button, CalloutBanner, Input, Spinner } from '#shared/ui';
import { AuthShell } from './AuthShell';
import { LegalConsentField } from './LegalConsentField';
import { toAcceptedAgreements } from './legalDocuments';

interface TerminalNoticeState {
  readonly tone: 'warning' | 'danger';
  readonly text: string;
}

interface SignupCompleteFormProps {
  readonly pending: PendingSignup;
  readonly fallbackReturnTo: string;
  readonly loginBackHref: string;
  readonly onRefetchPending: () => Promise<unknown>;
  readonly onTerminalError: (notice: TerminalNoticeState) => void;
}

function SignupCompleteForm({
  pending,
  fallbackReturnTo,
  loginBackHref,
  onRefetchPending,
  onTerminalError,
}: SignupCompleteFormProps) {
  const { m, locale } = useI18n();
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const displayNameId = useId();
  const teamNameId = useId();

  const [displayName, setDisplayName] = useState(pending.suggestedDisplayName || '');
  const [teamDisplayName, setTeamDisplayName] = useState(pending.suggestedTeamName || '');
  const [agreed, setAgreed] = useState(false);
  const [formNotice, setFormNotice] = useState<TerminalNoticeState | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [canceling, setCanceling] = useState(false);

  const isBootstrap = pending.workspaceMode === SignupWorkspaceMode.BOOTSTRAP_INSTANCE;
  const isJoinInvited = pending.workspaceMode === SignupWorkspaceMode.JOIN_INVITED_TEAM;
  const canEditTeamName =
    pending.workspaceMode === SignupWorkspaceMode.CREATE_PERSONAL ||
    pending.workspaceMode === SignupWorkspaceMode.BOOTSTRAP_INSTANCE;
  const requiredDocuments = pending.requiredLegalDocuments;
  const hasRequiredDocuments = requiredDocuments.length > 0;
  const invitedTeamName = pending.invitedTeamName.trim();
  const busy = submitting || canceling;

  const subtitle =
    isJoinInvited && invitedTeamName
      ? m.auth.signupCompleteJoinTeamSubtitle.replace('{team}', invitedTeamName)
      : hasRequiredDocuments
        ? m.auth.signupCompleteSubtitle
        : m.auth.signupCompleteConfirmSubtitle;

  async function handleSubmit(event: FormEvent) {
    event.preventDefault();
    if (busy || (hasRequiredDocuments && !agreed)) return;
    setSubmitting(true);
    setFormNotice(null);
    try {
      const resp = await authClient.completeSignup({
        displayName: displayName.trim(),
        teamDisplayName: canEditTeamName ? teamDisplayName.trim() : '',
        locale,
        acceptedAgreements: [...toAcceptedAgreements(requiredDocuments)],
      });

      switch (resp.outcome) {
        case AuthOutcome.AUTHENTICATED: {
          clearPendingSignupReturnTo();
          queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
          if (resp.activeTeamId) {
            setActiveTeamId(resp.activeTeamId);
          }
          await queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
          await queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
          if (isBootstrap) {
            await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
          }
          const destination = sanitizeReturnTo(resp.returnTo || pending.returnTo || fallbackReturnTo);
          await navigate(destination, { replace: true });
          return;
        }
        case AuthOutcome.INVITE_REQUIRED:
          clearPendingSignupReturnTo();
          queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
          await navigate('/login?outcome=INVITE_REQUIRED', { replace: true });
          return;
        case AuthOutcome.WAITLIST_REQUIRED:
          clearPendingSignupReturnTo();
          queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
          await navigate('/login?outcome=WAITLIST_REQUIRED', { replace: true });
          return;
        default:
          toast.error(m.common.unknownError);
      }
    } catch (error) {
      if (isLegalAcceptanceRequiredError(error)) {
        setAgreed(false);
        setFormNotice({ tone: 'warning', text: m.auth.signupAgreementsUpdatedNotice });
        void onRefetchPending();
        return;
      }
      if (isSignupTicketInvalidError(error)) {
        onTerminalError({ tone: 'warning', text: m.auth.signupExpiredNotice });
        return;
      }
      if (isEmailTakenError(error)) {
        onTerminalError({ tone: 'danger', text: m.auth.signupEmailExistsNotice });
        return;
      }
      if (isSignupAdmissionError(error)) {
        onTerminalError({
          tone: 'danger',
          text: formatErrorMessage(error, m.auth.signupAdmissionFailedNotice),
        });
        return;
      }
      if (parseApiError(error).kind === 'invalid_input') {
        setFormNotice({ tone: 'danger', text: formatErrorMessage(error, m.common.unknownError) });
        return;
      }
      toast.error(formatErrorMessage(error, m.common.unknownError));
    } finally {
      setSubmitting(false);
    }
  }

  async function handleCancel() {
    if (busy) return;
    setCanceling(true);
    try {
      await authClient.cancelPendingSignup({});
    } catch (error) {
      if (!isSignupTicketInvalidError(error)) {
        toast.error(formatErrorMessage(error, m.common.unknownError));
      }
    } finally {
      clearPendingSignupReturnTo();
      queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
      setCanceling(false);
      await navigate(loginBackHref, { replace: true });
    }
  }

  return (
    <AuthShell
      headline={m.auth.signupCompleteTitle}
      subtitle={subtitle}
      noticeText={formNotice?.text}
      noticeTone={formNotice?.tone ?? 'warning'}
    >
      <form className="flex w-full flex-col gap-3" onSubmit={(event) => void handleSubmit(event)}>
        <div className="flex w-full flex-col gap-1.5">
          <span className="text-[12.5px] font-medium text-ink-2">{m.auth.emailLabel}</span>
          <div
            aria-label={m.auth.emailLabel}
            className="login-readonly-row flex h-9 w-full items-center justify-between gap-2 px-3"
          >
            <span className="min-w-0 truncate select-text text-[13.5px] font-medium text-ink">{pending.email}</span>
            <span className="inline-flex shrink-0 items-center gap-1 text-[12px] text-ink-3">
              <Check size={13} aria-hidden="true" />
              {m.auth.signupVerifiedEmailBadge}
            </span>
          </div>
        </div>

        {isJoinInvited && invitedTeamName && (
          <div className="flex items-center justify-between gap-2 rounded-[var(--radius-md)] border border-line bg-inset/70 px-3 py-2 text-[12.5px]">
            <span className="shrink-0 text-ink-3">{m.auth.signupJoiningTeamLabel}</span>
            <span className="min-w-0 truncate font-medium text-ink">
              {invitedTeamName}
              {pending.invitedRole ? ` · ${pending.invitedRole}` : ''}
            </span>
          </div>
        )}

        <div className="flex w-full flex-col gap-1.5">
          <label htmlFor={displayNameId} className="text-[12.5px] font-medium text-ink-2">
            {m.auth.displayNameLabel}
          </label>
          <Input
            id={displayNameId}
            type="text"
            autoComplete="name"
            autoFocus
            placeholder={m.auth.displayNamePlaceholder}
            value={displayName}
            onChange={(event) => setDisplayName(event.target.value)}
            disabled={busy}
            className="login-input"
          />
        </div>

        {canEditTeamName && (
          <div className="flex w-full flex-col gap-1.5">
            <label htmlFor={teamNameId} className="text-[12.5px] font-medium text-ink-2">
              {m.auth.teamNameLabel}
            </label>
            <Input
              id={teamNameId}
              type="text"
              placeholder={m.auth.teamNamePlaceholder}
              value={teamDisplayName}
              onChange={(event) => setTeamDisplayName(event.target.value)}
              disabled={busy}
              className="login-input"
            />
          </div>
        )}

        <LegalConsentField documents={requiredDocuments} checked={agreed} onCheckedChange={setAgreed} disabled={busy} />

        <Button
          type="submit"
          variant="primary"
          size="md"
          loading={submitting}
          disabled={busy || (hasRequiredDocuments && !agreed)}
          className="login-primary-btn mt-1 h-[38px] w-full rounded-[var(--radius-md)]"
        >
          {m.auth.signupCompleteSubmit}
        </Button>

        <button
          type="button"
          disabled={busy}
          onClick={() => void handleCancel()}
          className="login-quiet-btn mt-0.5 inline-flex cursor-pointer items-center justify-center gap-1.5 text-[13px]"
        >
          {canceling && <Spinner className="size-3" />}
          {m.auth.signupCancel}
        </button>
      </form>
    </AuthShell>
  );
}

/**
 * Explicit pre-signup confirmation and legal consent completion route (/signup/complete).
 * Consumes the server-managed HttpOnly signup ticket cookie without ever storing tickets in JS state or URLs.
 */
export function SignupCompletePage() {
  const { m } = useI18n();
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const queryClient = useQueryClient();

  const fallbackReturnTo = sanitizeReturnTo(searchParams.get('return_to') ?? getPendingSignupReturnTo());
  const loginBackHref =
    fallbackReturnTo && fallbackReturnTo !== '/'
      ? `/login?return_to=${encodeURIComponent(fallbackReturnTo)}`
      : '/login';

  const [terminalNotice, setTerminalNotice] = useState<TerminalNoticeState | null>(null);

  const pendingQuery = useQuery({
    queryKey: portalQueryKeys.pendingSignup,
    queryFn: () => authClient.getPendingSignup({}),
    retry: false,
    staleTime: 0,
    gcTime: 0,
    refetchOnWindowFocus: false,
  });

  function navigateBackToLogin() {
    clearPendingSignupReturnTo();
    queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
    void navigate(loginBackHref, { replace: true });
  }

  if (terminalNotice) {
    return (
      <AuthShell headline={m.auth.signupCompleteTitle} subtitle={m.auth.signupCompleteConfirmSubtitle}>
        <div className="flex w-full flex-col gap-3">
          <CalloutBanner tone={terminalNotice.tone}>{terminalNotice.text}</CalloutBanner>
          <Button
            variant="primary"
            size="md"
            onClick={navigateBackToLogin}
            className="login-primary-btn h-[38px] w-full rounded-[var(--radius-md)]"
          >
            {m.auth.backToLogin}
          </Button>
        </div>
      </AuthShell>
    );
  }

  if (pendingQuery.isPending) {
    return (
      <AuthShell headline={m.auth.signupCompleteTitle} subtitle={m.auth.signupCompleteConfirmSubtitle}>
        <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
          <Spinner />
          <span>{m.common.loading}</span>
        </div>
      </AuthShell>
    );
  }

  if (pendingQuery.isError) {
    const expired = isSignupTicketInvalidError(pendingQuery.error);
    const transient = !expired && isTransientLoadError(pendingQuery.error);

    if (transient) {
      return (
        <AuthShell headline={m.auth.signupCompleteTitle} subtitle={m.auth.signupCompleteConfirmSubtitle}>
          <div className="flex w-full flex-col gap-3">
            <CalloutBanner tone="danger">{m.auth.signupLoadError}</CalloutBanner>
            <Button
              variant="secondary"
              size="md"
              onClick={() => void pendingQuery.refetch()}
              className="h-[38px] w-full rounded-[var(--radius-md)]"
            >
              {m.common.retry}
            </Button>
            <button
              type="button"
              onClick={navigateBackToLogin}
              className="login-quiet-btn mt-0.5 cursor-pointer text-[13px]"
            >
              {m.auth.backToLogin}
            </button>
          </div>
        </AuthShell>
      );
    }

    return (
      <AuthShell headline={m.auth.signupCompleteTitle} subtitle={m.auth.signupCompleteConfirmSubtitle}>
        <div className="flex w-full flex-col gap-3">
          <CalloutBanner tone={expired ? 'warning' : 'danger'}>
            {expired ? m.auth.signupExpiredNotice : formatErrorMessage(pendingQuery.error, m.auth.signupExpiredNotice)}
          </CalloutBanner>
          <Button
            variant="primary"
            size="md"
            onClick={navigateBackToLogin}
            className="login-primary-btn h-[38px] w-full rounded-[var(--radius-md)]"
          >
            {m.auth.backToLogin}
          </Button>
        </div>
      </AuthShell>
    );
  }

  const pending = pendingQuery.data?.pendingSignup;
  if (!pending) {
    return (
      <AuthShell headline={m.auth.signupCompleteTitle} subtitle={m.auth.signupCompleteConfirmSubtitle}>
        <div className="flex w-full flex-col gap-3">
          <CalloutBanner tone="warning">{m.auth.signupExpiredNotice}</CalloutBanner>
          <Button
            variant="primary"
            size="md"
            onClick={navigateBackToLogin}
            className="login-primary-btn h-[38px] w-full rounded-[var(--radius-md)]"
          >
            {m.auth.backToLogin}
          </Button>
        </div>
      </AuthShell>
    );
  }

  const hydrationKey = `${pending.email}:${pending.workspaceMode}:${pending.expiresAt?.seconds?.toString() ?? ''}`;

  return (
    <SignupCompleteForm
      key={hydrationKey}
      pending={pending}
      fallbackReturnTo={fallbackReturnTo}
      loginBackHref={loginBackHref}
      onRefetchPending={() => pendingQuery.refetch()}
      onTerminalError={(notice) => {
        clearPendingSignupReturnTo();
        queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
        setTerminalNotice(notice);
      }}
    />
  );
}
