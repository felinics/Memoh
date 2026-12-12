import { zodResolver } from '@hookform/resolvers/zod';
import { AuthOutcome, SignupWorkspaceMode, parseApiError, type PendingSignup } from '@memoh/api-sdk';
import { Button, CalloutBanner, FieldError, FieldStack, Input, Spinner } from '@memoh/ui';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { Check } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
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
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { prepareAuthenticatedSession } from '#shared/auth/teamLifecycle';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useLocale, useMessages } from '#shared/i18n';
import { clearPendingSignupReturnTo, getPendingSignupReturnTo } from '#shared/session/signupSession';
import { AuthShell } from './AuthShell';
import { LegalConsentField } from './LegalConsentField';
import { toAcceptedAgreements } from './legalDocuments';

interface TerminalNoticeState {
  readonly tone: 'warning' | 'danger';
  readonly text: string;
}

function createSignupCompleteSchema(maxLengthError: string) {
  return z.object({
    displayName: z.string().trim().max(120, maxLengthError),
    teamDisplayName: z.string().trim().max(120, maxLengthError),
    agreed: z.boolean(),
  });
}

type SignupCompleteFormValues = z.infer<ReturnType<typeof createSignupCompleteSchema>>;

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
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError, applyFormError } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();

  const displayNameId = useId();
  const teamNameId = useId();

  const [formNotice, setFormNotice] = useState<TerminalNoticeState | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [canceling, setCanceling] = useState(false);

  const maxLengthError = m.error_violation_max_length_max({ max: '120' });
  const signupCompleteSchema = useMemo(() => createSignupCompleteSchema(maxLengthError), [maxLengthError]);

  const {
    control,
    register,
    handleSubmit,
    setError,
    setValue,
    formState: { errors },
  } = useForm<SignupCompleteFormValues>({
    resolver: zodResolver(signupCompleteSchema),
    defaultValues: {
      displayName: pending.suggestedDisplayName || '',
      teamDisplayName: pending.suggestedTeamName || '',
      agreed: false,
    },
  });

  const agreed = useWatch({ control, name: 'agreed' }) ?? false;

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
      ? m.auth_signupCompleteJoinTeamSubtitle({ team: invitedTeamName })
      : hasRequiredDocuments
        ? m.auth_signupCompleteSubtitle()
        : m.auth_signupCompleteConfirmSubtitle();

  async function onSubmit(values: SignupCompleteFormValues) {
    if (busy || (hasRequiredDocuments && !values.agreed)) return;
    setSubmitting(true);
    setFormNotice(null);
    try {
      const resp = await authClient.completeSignup({
        displayName: values.displayName,
        teamDisplayName: canEditTeamName ? values.teamDisplayName : '',
        locale,
        acceptedAgreements: [...toAcceptedAgreements(requiredDocuments)],
      });

      switch (resp.outcome) {
        case AuthOutcome.AUTHENTICATED: {
          clearPendingSignupReturnTo();
          prepareAuthenticatedSession(queryClient, {
            activeTeamId: resp.activeTeamId,
            userId: resp.user?.id,
            onResetSession: lifecycle.onLoggedOut,
          });
          if (isBootstrap) {
            await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
          }
          const destination = sanitizeReturnTo(resp.returnTo || pending.returnTo || fallbackReturnTo);
          await navigate({ href: destination, replace: true });
          return;
        }
        case AuthOutcome.INVITE_REQUIRED:
          clearPendingSignupReturnTo();
          queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
          await navigate({ href: '/login?outcome=INVITE_REQUIRED', replace: true });
          return;
        default: {
          const outcomeName = AuthOutcome[resp.outcome];
          if (typeof outcomeName === 'string' && resp.outcome !== AuthOutcome.UNSPECIFIED) {
            clearPendingSignupReturnTo();
            queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
            await navigate({ href: `/login?outcome=${encodeURIComponent(outcomeName)}`, replace: true });
            return;
          }
          toast.error(m.common_unknownError());
        }
      }
    } catch (error) {
      if (isLegalAcceptanceRequiredError(error)) {
        setValue('agreed', false);
        setFormNotice({ tone: 'warning', text: m.auth_signupAgreementsUpdatedNotice() });
        void onRefetchPending();
        return;
      }
      if (isSignupTicketInvalidError(error)) {
        onTerminalError({ tone: 'warning', text: m.auth_signupExpiredNotice() });
        return;
      }
      if (isEmailTakenError(error)) {
        onTerminalError({ tone: 'danger', text: m.auth_signupEmailExistsNotice() });
        return;
      }
      if (isSignupAdmissionError(error)) {
        onTerminalError({
          tone: 'danger',
          text: formatError(error, m.auth_signupAdmissionFailedNotice()),
        });
        return;
      }
      if (parseApiError(error).kind === 'invalid_input') {
        const result = applyFormError(error, {
          fields: ['displayName', 'teamDisplayName'] as const,
          aliases: { display_name: 'displayName', team_display_name: 'teamDisplayName' },
          setError,
          fieldLabels: {
            display_name: m.auth_displayNameLabel(),
            team_display_name: m.auth_teamNameLabel(),
          },
          fallback: m.common_unknownError(),
        });
        if (result.summary) {
          setFormNotice({ tone: 'danger', text: result.summary });
        }
        return;
      }
      toast.error(formatError(error, m.common_unknownError()));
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
        toast.error(formatError(error, m.common_unknownError()));
      }
    } finally {
      clearPendingSignupReturnTo();
      queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
      setCanceling(false);
      await navigate({ href: loginBackHref, replace: true });
    }
  }

  return (
    <AuthShell
      headline={m.auth_signupCompleteTitle()}
      subtitle={subtitle}
      unmaskSubtitle={!(isJoinInvited && Boolean(invitedTeamName))}
      noticeText={formNotice?.text}
      noticeTone={formNotice?.tone ?? 'warning'}
    >
      <form className="flex w-full flex-col gap-3" noValidate onSubmit={(event) => void handleSubmit(onSubmit)(event)}>
        <div className="flex w-full flex-col gap-1.5">
          <span data-sentry-unmask="" className="text-[12.5px] font-medium text-ink-2">
            {m.auth_emailLabel()}
          </span>
          <div
            aria-label={m.auth_emailLabel()}
            className="login-readonly-row flex h-9 w-full items-center justify-between gap-2 px-3"
          >
            <span className="min-w-0 truncate select-text text-[13.5px] font-medium text-ink">{pending.email}</span>
            <span data-sentry-unmask="" className="inline-flex shrink-0 items-center gap-1 text-[12px] text-ink-3">
              <Check size={13} aria-hidden="true" />
              {m.auth_signupVerifiedEmailBadge()}
            </span>
          </div>
        </div>

        {isJoinInvited && invitedTeamName && (
          <div className="login-readonly-row flex items-center justify-between gap-2 px-3 py-2 text-[12.5px]">
            <span data-sentry-unmask="" className="shrink-0 text-ink-3">
              {m.auth_signupJoiningTeamLabel()}
            </span>
            <span className="min-w-0 truncate font-medium text-ink">
              {invitedTeamName}
              {pending.invitedRole ? ` · ${formatTeamRoleLabel(pending.invitedRole, m)}` : ''}
            </span>
          </div>
        )}

        <FieldStack
          label={<span data-sentry-unmask="">{m.auth_displayNameLabel()}</span>}
          htmlFor={displayNameId}
          error={errors.displayName?.message}
        >
          <Input
            id={displayNameId}
            type="text"
            autoComplete="name"
            autoFocus
            placeholder={m.auth_displayNamePlaceholder()}
            aria-invalid={Boolean(errors.displayName)}
            disabled={busy}
            className="login-input"
            {...register('displayName')}
          />
        </FieldStack>

        {canEditTeamName && (
          <FieldStack
            label={<span data-sentry-unmask="">{m.auth_teamNameLabel()}</span>}
            htmlFor={teamNameId}
            error={errors.teamDisplayName?.message}
          >
            <Input
              id={teamNameId}
              type="text"
              placeholder={m.auth_teamNamePlaceholder()}
              aria-invalid={Boolean(errors.teamDisplayName)}
              disabled={busy}
              className="login-input"
              {...register('teamDisplayName')}
            />
          </FieldStack>
        )}

        <Controller
          control={control}
          name="agreed"
          render={({ field }) => (
            <LegalConsentField
              documents={requiredDocuments}
              checked={field.value}
              onCheckedChange={field.onChange}
              disabled={busy}
            />
          )}
        />
        <FieldError message={errors.agreed?.message} />

        <Button
          type="submit"
          variant="primary"
          size="md"
          data-sentry-unmask=""
          loading={submitting}
          disabled={busy || (hasRequiredDocuments && !agreed)}
          className="login-primary-btn mt-1 h-[38px] w-full rounded-[var(--radius-md)]"
        >
          {m.auth_signupCompleteSubmit()}
        </Button>

        <button
          type="button"
          data-sentry-unmask=""
          disabled={busy}
          onClick={() => void handleCancel()}
          className="login-quiet-btn mt-0.5 inline-flex cursor-pointer items-center justify-center gap-1.5 text-[13px]"
        >
          {canceling && <Spinner className="size-3" />}
          {m.auth_signupCancel()}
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
  useSiteMetaQuery();
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const location = useLocation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const searchParams = new URLSearchParams(location.searchStr);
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
    void navigate({ href: loginBackHref, replace: true });
  }

  if (terminalNotice) {
    return (
      <AuthShell headline={m.auth_signupCompleteTitle()} subtitle={m.auth_signupCompleteConfirmSubtitle()}>
        <div className="flex w-full flex-col gap-3">
          <CalloutBanner tone={terminalNotice.tone}>
            <span data-sentry-unmask="">{terminalNotice.text}</span>
          </CalloutBanner>
          <Button
            variant="primary"
            size="md"
            data-sentry-unmask=""
            onClick={navigateBackToLogin}
            className="login-primary-btn h-[38px] w-full rounded-[var(--radius-md)]"
          >
            {m.auth_backToLogin()}
          </Button>
        </div>
      </AuthShell>
    );
  }

  if (pendingQuery.isPending) {
    return (
      <AuthShell headline={m.auth_signupCompleteTitle()} subtitle={m.auth_signupCompleteConfirmSubtitle()}>
        <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
          <Spinner />
          <span data-sentry-unmask="">{m.common_loading()}</span>
        </div>
      </AuthShell>
    );
  }

  if (pendingQuery.isError) {
    const expired = isSignupTicketInvalidError(pendingQuery.error);
    const transient = !expired && isTransientLoadError(pendingQuery.error);

    if (transient) {
      return (
        <AuthShell headline={m.auth_signupCompleteTitle()} subtitle={m.auth_signupCompleteConfirmSubtitle()}>
          <div className="flex w-full flex-col gap-3">
            <CalloutBanner tone="danger">
              <span data-sentry-unmask="">{m.auth_signupLoadError()}</span>
            </CalloutBanner>
            <Button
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
              onClick={navigateBackToLogin}
              className="login-quiet-btn mt-0.5 cursor-pointer text-[13px] disabled:pointer-events-none disabled:opacity-45"
            >
              {m.auth_backToLogin()}
            </button>
          </div>
        </AuthShell>
      );
    }

    return (
      <AuthShell headline={m.auth_signupCompleteTitle()} subtitle={m.auth_signupCompleteConfirmSubtitle()}>
        <div className="flex w-full flex-col gap-3">
          <CalloutBanner tone={expired ? 'warning' : 'danger'}>
            <span data-sentry-unmask="">
              {expired ? m.auth_signupExpiredNotice() : formatError(pendingQuery.error, m.auth_signupExpiredNotice())}
            </span>
          </CalloutBanner>
          <Button
            variant="primary"
            size="md"
            data-sentry-unmask=""
            onClick={navigateBackToLogin}
            className="login-primary-btn h-[38px] w-full rounded-[var(--radius-md)]"
          >
            {m.auth_backToLogin()}
          </Button>
        </div>
      </AuthShell>
    );
  }

  const pending = pendingQuery.data?.pendingSignup;
  if (!pending) {
    return (
      <AuthShell headline={m.auth_signupCompleteTitle()} subtitle={m.auth_signupCompleteConfirmSubtitle()}>
        <div className="flex w-full flex-col gap-3">
          <CalloutBanner tone="warning">
            <span data-sentry-unmask="">{m.auth_signupExpiredNotice()}</span>
          </CalloutBanner>
          <Button
            variant="primary"
            size="md"
            data-sentry-unmask=""
            onClick={navigateBackToLogin}
            className="login-primary-btn h-[38px] w-full rounded-[var(--radius-md)]"
          >
            {m.auth_backToLogin()}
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
