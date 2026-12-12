import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, useNavigate, useParams } from 'react-router';
import { toast } from 'sonner';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { teamClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useMeQuery } from '#shared/auth/useAuth';
import { useI18n } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { setActiveTeamId } from '#shared/session/teamStore';
import { Badge, Button, CalloutBanner, DotMatrixBg, Spinner, SurfaceCard } from '#shared/ui';

export function InvitePage() {
  const { token = '' } = useParams();
  const { m, locale } = useI18n();
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const inspectQuery = useQuery({
    queryKey: ['team', 'invitation', 'inspect', token],
    queryFn: () => teamClient.inspectTeamInvitation({ token }),
    enabled: Boolean(token),
    retry: false,
  });

  const meQuery = useMeQuery();
  const isSignedIn = Boolean(meQuery.data?.user?.id);

  const acceptMutation = useMutation({
    mutationFn: () => teamClient.acceptTeamInvitation({ token }),
    async onSuccess(resp) {
      const teamId = resp.membership?.team?.id;
      if (teamId) {
        setActiveTeamId(teamId);
      }
      await queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.auth.inviteAccepted);
      await navigate('/', { replace: true });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const declineMutation = useMutation({
    mutationFn: () => teamClient.declineTeamInvitation({ token }),
    async onSuccess() {
      toast.success(m.auth.inviteDeclined);
      await navigate('/', { replace: true });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const invite = inspectQuery.data;
  const invitePath = `/teams/invites/${encodeURIComponent(token)}`;
  const loginHref = `/login?return_to=${encodeURIComponent(invitePath)}&invite_token=${encodeURIComponent(token)}`;

  return (
    <main className="relative flex min-h-dvh w-full flex-col items-center justify-center overflow-hidden bg-page px-4 py-10 text-ink">
      <DotMatrixBg className="absolute inset-0" />
      <SurfaceCard className="relative z-10 w-full max-w-[420px] p-6">
        <div className="mb-5 flex items-center gap-3">
          <img src={memohLogoUrl} alt="" aria-hidden="true" className="size-9" />
          <div>
            <h1 className="text-[17px] font-medium text-ink">{m.auth.invitePageTitle}</h1>
            {invite?.teamSlug && <p className="text-[12.5px] text-ink-3">@{invite.teamSlug}</p>}
          </div>
        </div>

        {inspectQuery.isPending ? (
          <div className="flex items-center justify-center gap-2 py-8 text-[13.5px] text-ink-3">
            <Spinner />
            <span>{m.common.loading}</span>
          </div>
        ) : inspectQuery.isError || !invite ? (
          <div className="flex flex-col gap-4">
            <CalloutBanner tone="danger">
              {formatErrorMessage(inspectQuery.error, m.auth.invitePageInvalid)}
            </CalloutBanner>
            <Link to="/login" className="text-center text-[13px] text-accent hover:underline">
              {m.auth.switchToLogin}
            </Link>
          </div>
        ) : (
          <div className="flex flex-col gap-4">
            <div className="rounded-[var(--radius-control)] border border-line bg-inset p-3.5 text-[13.5px]">
              <div className="flex items-center justify-between gap-2">
                <span className="font-medium text-ink">{invite.teamName || invite.teamSlug}</span>
                <Badge tone="accent">{invite.role}</Badge>
              </div>
              <div className="mt-2 flex flex-col gap-1 text-[12.5px] text-ink-2">
                <span>{invite.maskedEmail}</span>
                <span>
                  {invite.status} · {formatDateTime(invite.expiresAt, locale)}
                </span>
              </div>
            </div>

            {isSignedIn ? (
              <div className="flex items-center gap-2.5">
                <Button
                  variant="primary"
                  className="flex-1"
                  loading={acceptMutation.isPending}
                  disabled={declineMutation.isPending}
                  onClick={() => acceptMutation.mutate()}
                >
                  {m.auth.inviteAccept}
                </Button>
                <Button
                  variant="secondary"
                  loading={declineMutation.isPending}
                  disabled={acceptMutation.isPending}
                  onClick={() => declineMutation.mutate()}
                >
                  {m.auth.inviteDecline}
                </Button>
              </div>
            ) : (
              <div className="flex flex-col gap-3">
                <p className="text-[13px] text-ink-2">{m.auth.inviteSignInFirst}</p>
                <Button variant="primary" className="w-full" onClick={() => void navigate(loginHref)}>
                  {m.auth.signIn}
                </Button>
              </div>
            )}
          </div>
        )}
      </SurfaceCard>
    </main>
  );
}
