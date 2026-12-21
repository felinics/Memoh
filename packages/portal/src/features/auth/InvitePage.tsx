import { isApiErrorCode } from '@memoh/api-sdk';
import { Badge, Button, CalloutBanner, Skeleton } from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, useNavigate, useParams } from '@tanstack/react-router';
import { CalendarClock, Mail, Users } from 'lucide-react';
import { useState } from 'react';
import { toast } from 'sonner';
import { tenantClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { TENANT_INVITATION_NOT_FOUND_CODE, isTransientLoadError, isUnauthenticatedError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { formatInvitationStatusLabel, formatTenantRoleLabel } from '#shared/auth/labels';
import { upsertMyTenantsCache } from '#shared/auth/tenantLifecycle';
import { useLogoutMutation, useMeQuery, useSiteMetaQuery, useSwitchTenant } from '#shared/auth/useAuth';
import { ossPortalHref } from '#shared/deeplink/catalog';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { useSystemThemeFollow } from '#shared/theme/colorMode';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { AuthFullscreenLayout } from './AuthFullscreenLayout';

export function InvitePage() {
  useSystemThemeFollow();
  const params = useParams({ strict: false });
  const token = typeof params.token === 'string' ? params.token : '';
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const switchTenant = useSwitchTenant();
  const [mismatchNoticeToken, setMismatchNoticeToken] = useState<string | null>(null);
  const actionNotice = mismatchNoticeToken === token ? m.auth_inviteAccountMismatchNotice() : null;

  const inspectQuery = useQuery({
    queryKey: ['tenant', 'invitation', 'inspect', token],
    queryFn: () => tenantClient.inspectTenantInvitation({ token }),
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
      setMismatchNoticeToken(null);
      void meQuery.refetch();
      return;
    }
    if (isApiErrorCode(error, TENANT_INVITATION_NOT_FOUND_CODE)) {
      setMismatchNoticeToken(token);
      void inspectQuery.refetch();
      return;
    }
    toast.error(formatError(error, m.common_unknownError()));
  }

  const acceptMutation = useMutation({
    mutationFn: () => {
      setMismatchNoticeToken(null);
      return tenantClient.acceptTenantInvitation({ token });
    },
    async onSuccess(resp) {
      const membership = resp.membership;
      const tenantId = membership?.tenant?.id;
      if (membership && tenantId) {
        await queryClient.cancelQueries({ queryKey: portalQueryKeys.myTenants });
        upsertMyTenantsCache(queryClient, membership);
        switchTenant(tenantId);
      }
      await queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      toast.success(m.auth_inviteAccepted());
      await navigate({ to: '/', replace: true });
    },
    onError: handleActionError,
  });

  const declineMutation = useMutation({
    mutationFn: () => {
      setMismatchNoticeToken(null);
      return tenantClient.declineTenantInvitation({ token });
    },
    async onSuccess() {
      toast.success(m.auth_inviteDeclined());
      await navigate({ to: '/', replace: true });
    },
    onError: handleActionError,
  });

  const invite = inspectQuery.data;
  const normalizedInviteStatus = invite?.status.trim().toUpperCase() ?? '';
  const isPendingInvite = normalizedInviteStatus === 'PENDING';
  const invitePath = ossPortalHref.tenantInvite(token);
  const loginHref = ossPortalHref.login({ return_to: invitePath, invite_token: token });
  const logoutMutation = useLogoutMutation({ redirectTo: loginHref });

  const nonPendingBanner =
    normalizedInviteStatus === 'ACCEPTED'
      ? { tone: 'info' as const, text: m.auth_inviteAlreadyAccepted() }
      : normalizedInviteStatus === 'EXPIRED'
        ? { tone: 'warning' as const, text: m.auth_inviteExpiredNotice() }
        : { tone: 'warning' as const, text: m.auth_inviteUnavailableNotice() };

  return (
    <AuthFullscreenLayout
      title={m.auth_invitePageTitle()}
      subtitle={invite?.tenantSlug ? `@${invite.tenantSlug}` : undefined}
      unmaskSubtitle={false}
    >
      {inspectQuery.isPending ? (
        <div className="flex flex-col gap-3 py-2">
          <Skeleton className="h-24 w-full" />
          <Skeleton className="h-11 w-full rounded-full" />
        </div>
      ) : inspectQuery.isError || !invite ? (
        <div className="flex flex-1 flex-col gap-4 md:flex-none">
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
          <Link to={isSignedIn ? '/' : '/login'} className="text-center text-[13px] text-accent hover:underline">
            <span data-sentry-unmask="">{isSignedIn ? m.error_goHome() : m.auth_switchToLogin()}</span>
          </Link>
        </div>
      ) : (
        <div className="flex flex-1 flex-col gap-4 md:flex-none">
          <div className="flex flex-col gap-2.5 rounded-[var(--radius-control)] border border-line bg-inset p-3.5 text-[13.5px]">
            <div className="flex items-center justify-between gap-2">
              <span className="inline-flex min-w-0 items-center gap-2 font-medium text-ink">
                <Users size={15} className="shrink-0 text-ink-3" aria-hidden="true" />
                <span className="truncate">{invite.tenantName || invite.tenantSlug}</span>
              </span>
              <Badge tone="accent">{formatTenantRoleLabel(invite.role, m)}</Badge>
            </div>
            <div className="flex flex-col gap-1.5 text-[12.5px] text-ink-2">
              {invite.maskedEmail && (
                <span className="inline-flex items-center gap-1.5">
                  <Mail size={13} className="shrink-0 text-ink-3" aria-hidden="true" />
                  <span className="truncate">{invite.maskedEmail}</span>
                </span>
              )}
              <span className="inline-flex flex-wrap items-center gap-x-2 gap-y-0.5 text-ink-3">
                <CalendarClock size={13} className="shrink-0" aria-hidden="true" />
                <span>{formatInvitationStatusLabel(invite.status, m)}</span>
                <span>{formatDateTime(invite.expiresAt, locale)}</span>
              </span>
            </div>
          </div>

          {!isPendingInvite ? (
            <div className="flex flex-1 flex-col gap-3 md:flex-none">
              <CalloutBanner tone={nonPendingBanner.tone}>
                <span data-sentry-unmask="">{nonPendingBanner.text}</span>
              </CalloutBanner>
              {meQuery.isPending ? (
                <Skeleton className="h-11 w-full rounded-full" />
              ) : profileLoadFailed ? (
                <QueryErrorState
                  compact
                  error={meQuery.error}
                  fallback={m.common_unknownError()}
                  onRetry={() => void meQuery.refetch()}
                  retrying={meQuery.isFetching}
                />
              ) : (
                <div className="flex flex-col gap-2 max-md:mt-auto max-md:pt-6">
                  <Button
                    variant="primary"
                    size="lg"
                    data-sentry-unmask=""
                    className="w-full"
                    onClick={() => void navigate({ to: isSignedIn ? '/' : '/login', replace: isSignedIn })}
                  >
                    {isSignedIn ? m.error_goHome() : m.auth_signIn()}
                  </Button>
                </div>
              )}
            </div>
          ) : meQuery.isPending ? (
            <Skeleton className="h-11 w-full rounded-full" />
          ) : profileLoadFailed ? (
            <QueryErrorState
              compact
              error={meQuery.error}
              fallback={m.common_unknownError()}
              onRetry={() => void meQuery.refetch()}
              retrying={meQuery.isFetching}
            />
          ) : isSignedIn ? (
            <div className="flex flex-col gap-2 max-md:mt-auto max-md:pt-6">
              {actionNotice && (
                <CalloutBanner tone="danger" className="mb-1">
                  <span data-sentry-unmask="">{actionNotice}</span>
                </CalloutBanner>
              )}
              <Button
                variant="primary"
                size="lg"
                data-sentry-unmask=""
                className="w-full"
                loading={acceptMutation.isPending}
                disabled={declineMutation.isPending || logoutMutation.isPending}
                onClick={() => acceptMutation.mutate()}
              >
                {m.auth_inviteAccept()}
              </Button>
              <Button
                variant="secondary"
                size="lg"
                data-sentry-unmask=""
                className="w-full"
                loading={declineMutation.isPending}
                disabled={acceptMutation.isPending || logoutMutation.isPending}
                onClick={() => declineMutation.mutate()}
              >
                {m.auth_inviteDecline()}
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                data-sentry-unmask=""
                className="w-full text-ink-2 hover:text-ink"
                loading={logoutMutation.isPending}
                disabled={acceptMutation.isPending || declineMutation.isPending}
                onClick={() => {
                  void logoutMutation.mutateAsync().catch(() => undefined);
                }}
              >
                {m.auth_inviteSwitchAccount()}
              </Button>
            </div>
          ) : (
            <div className="flex flex-1 flex-col gap-3 md:flex-none">
              <p data-sentry-unmask="" className="text-[13.5px] leading-relaxed text-ink-2">
                {m.auth_inviteSignInFirst()}
              </p>
              <div className="flex flex-col gap-2 max-md:mt-auto max-md:pt-6">
                <Button
                  variant="primary"
                  size="lg"
                  data-sentry-unmask=""
                  className="w-full"
                  onClick={() => void navigate({ href: loginHref })}
                >
                  {m.auth_signIn()}
                </Button>
              </div>
            </div>
          )}
        </div>
      )}
    </AuthFullscreenLayout>
  );
}
