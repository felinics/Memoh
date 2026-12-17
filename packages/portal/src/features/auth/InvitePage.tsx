import { Badge, Button, CalloutBanner, Skeleton, SurfaceCard } from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, useNavigate, useParams } from '@tanstack/react-router';
import { CalendarClock, Mail, Users } from 'lucide-react';
import { toast } from 'sonner';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { teamClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTransientLoadError, isUnauthenticatedError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { formatInvitationStatusLabel, formatTeamRoleLabel } from '#shared/auth/labels';
import { upsertMyTeamsCache } from '#shared/auth/teamLifecycle';
import { useMeQuery, useSiteMetaQuery, useSwitchTeam } from '#shared/auth/useAuth';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { useSystemThemeFollow } from '#shared/theme/colorMode';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

export function InvitePage() {
  useSystemThemeFollow();
  const params = useParams({ strict: false });
  const token = typeof params.token === 'string' ? params.token : '';
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const switchTeam = useSwitchTeam();

  const inspectQuery = useQuery({
    queryKey: ['team', 'invitation', 'inspect', token],
    queryFn: () => teamClient.inspectTeamInvitation({ token }),
    enabled: Boolean(token),
    retry: false,
  });

  const meQuery = useMeQuery();
  useSiteMetaQuery();
  // Only a confirmed 401 means "signed out"; network and server failures must not masquerade as a
  // missing session, otherwise a signed-in invitee is pushed into a pointless login round-trip.
  const sessionRejected = meQuery.isError && isUnauthenticatedError(meQuery.error);
  const isSignedIn = Boolean(meQuery.data?.user?.id) && !sessionRejected;
  const profileLoadFailed = !isSignedIn && meQuery.isError && !sessionRejected;

  function handleActionError(error: unknown) {
    if (isUnauthenticatedError(error)) {
      // The session ended while the page was open; re-resolve it so the sign-in prompt replaces the actions.
      void meQuery.refetch();
      return;
    }
    toast.error(formatError(error, m.common_unknownError()));
  }

  const acceptMutation = useMutation({
    mutationFn: () => teamClient.acceptTeamInvitation({ token }),
    async onSuccess(resp) {
      const membership = resp.membership;
      const teamId = membership?.team?.id;
      if (membership && teamId) {
        await queryClient.cancelQueries({ queryKey: portalQueryKeys.myTeams });
        upsertMyTeamsCache(queryClient, membership);
        switchTeam(teamId);
      }
      await queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.auth_inviteAccepted());
      await navigate({ to: '/', replace: true });
    },
    onError: handleActionError,
  });

  const declineMutation = useMutation({
    mutationFn: () => teamClient.declineTeamInvitation({ token }),
    async onSuccess() {
      toast.success(m.auth_inviteDeclined());
      await navigate({ to: '/', replace: true });
    },
    onError: handleActionError,
  });

  const invite = inspectQuery.data;
  const invitePath = `/teams/invites/${encodeURIComponent(token)}`;
  const loginHref = `/login?return_to=${encodeURIComponent(invitePath)}&invite_token=${encodeURIComponent(token)}`;

  return (
    <main className="relative flex min-h-dvh w-full flex-col items-center justify-center overflow-y-auto bg-surface px-4 py-10 text-ink dark:bg-page">
      <SurfaceCard className="relative z-10 w-full max-w-[420px] rounded-[var(--radius-card)] p-6">
        <div className="mb-6 flex items-center gap-3">
          <img
            src={memohLogoUrl}
            alt=""
            aria-hidden="true"
            data-sentry-unblock=""
            className="size-9 shrink-0 select-none"
          />
          <div className="min-w-0">
            <h1 data-sentry-unmask="" className="text-[19px] leading-tight font-medium tracking-[-0.02em] text-ink">
              {m.auth_invitePageTitle()}
            </h1>
            {invite?.teamSlug && <p className="mt-0.5 truncate text-[12.5px] text-ink-3">@{invite.teamSlug}</p>}
          </div>
        </div>

        {inspectQuery.isPending ? (
          <div className="flex flex-col gap-3 py-2">
            <Skeleton className="h-24 w-full" />
            <Skeleton className="h-9 w-full" />
          </div>
        ) : inspectQuery.isError || !invite ? (
          <div className="flex flex-col gap-4">
            {inspectQuery.isError ? (
              <QueryErrorState
                error={inspectQuery.error}
                fallback={m.auth_invitePageInvalid()}
                onRetry={isTransientLoadError(inspectQuery.error) ? () => void inspectQuery.refetch() : undefined}
                retrying={inspectQuery.isFetching}
              />
            ) : (
              <CalloutBanner tone="danger">
                <span data-sentry-unmask="">{m.auth_invitePageInvalid()}</span>
              </CalloutBanner>
            )}
            <Link to="/login" className="text-center text-[13px] text-accent hover:underline">
              <span data-sentry-unmask="">{m.auth_switchToLogin()}</span>
            </Link>
          </div>
        ) : (
          <div className="flex flex-col gap-4">
            <div className="flex flex-col gap-2.5 rounded-[var(--radius-control)] border border-line bg-inset p-3.5 text-[13.5px]">
              <div className="flex items-center justify-between gap-2">
                <span className="inline-flex min-w-0 items-center gap-2 font-medium text-ink">
                  <Users size={15} className="shrink-0 text-ink-3" aria-hidden="true" />
                  <span className="truncate">{invite.teamName || invite.teamSlug}</span>
                </span>
                <Badge tone="accent">{formatTeamRoleLabel(invite.role, m)}</Badge>
              </div>
              <div className="flex flex-col gap-1.5 text-[12.5px] text-ink-2">
                {invite.maskedEmail && (
                  <span className="inline-flex items-center gap-1.5">
                    <Mail size={13} className="shrink-0 text-ink-3" aria-hidden="true" />
                    <span className="truncate">{invite.maskedEmail}</span>
                  </span>
                )}
                <span className="inline-flex items-center gap-1.5 text-ink-3">
                  <CalendarClock size={13} className="shrink-0" aria-hidden="true" />
                  <span>
                    {formatInvitationStatusLabel(invite.status, m)} · {formatDateTime(invite.expiresAt, locale)}
                  </span>
                </span>
              </div>
            </div>

            {meQuery.isPending ? (
              <Skeleton className="h-9 w-full" />
            ) : profileLoadFailed ? (
              <QueryErrorState
                compact
                error={meQuery.error}
                fallback={m.common_unknownError()}
                onRetry={() => void meQuery.refetch()}
                retrying={meQuery.isFetching}
              />
            ) : isSignedIn ? (
              <div className="flex items-center gap-2.5">
                <Button
                  variant="primary"
                  data-sentry-unmask=""
                  className="flex-1"
                  loading={acceptMutation.isPending}
                  disabled={declineMutation.isPending}
                  onClick={() => acceptMutation.mutate()}
                >
                  {m.auth_inviteAccept()}
                </Button>
                <Button
                  variant="secondary"
                  data-sentry-unmask=""
                  loading={declineMutation.isPending}
                  disabled={acceptMutation.isPending}
                  onClick={() => declineMutation.mutate()}
                >
                  {m.auth_inviteDecline()}
                </Button>
              </div>
            ) : (
              <div className="flex flex-col gap-3">
                <p data-sentry-unmask="" className="text-[13px] leading-relaxed text-ink-2">
                  {m.auth_inviteSignInFirst()}
                </p>
                <Button
                  variant="primary"
                  data-sentry-unmask=""
                  className="w-full"
                  onClick={() => void navigate({ href: loginHref })}
                >
                  {m.auth_signIn()}
                </Button>
              </div>
            )}
          </div>
        )}
      </SurfaceCard>
    </main>
  );
}
