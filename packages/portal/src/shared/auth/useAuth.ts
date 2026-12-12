import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { accountClient, authClient, notificationClient, siteClient, teamClient } from '#shared/api/clients';
import { setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { broadcastPortalSessionEnded } from '#shared/session/sessionSync';
import { clearPendingSignupReturnTo } from '#shared/session/signupSession';
import { setActiveTeamId, useActiveTeamId } from '#shared/session/teamStore';

export { portalQueryKeys as authQueryKeys };

export function useSiteMetaQuery(options?: { readonly enabled?: boolean }) {
  return useQuery({
    queryKey: portalQueryKeys.siteMeta,
    queryFn: () => siteClient.getSiteMeta({}),
    enabled: options?.enabled ?? true,
    staleTime: 5 * 60_000,
  });
}

export function useMeQuery(options?: { readonly enabled?: boolean }) {
  return useQuery({
    queryKey: portalQueryKeys.me,
    queryFn: () => accountClient.getMe({}),
    enabled: options?.enabled ?? true,
    retry: false,
  });
}

export function useMyTeamsQuery(options?: { readonly enabled?: boolean }) {
  return useQuery({
    queryKey: portalQueryKeys.myTeams,
    queryFn: () => teamClient.listMyTeams({ pageSize: 100 }),
    enabled: options?.enabled ?? true,
  });
}

export function useCurrentTeamQuery() {
  const activeTeamId = useActiveTeamId();
  return useQuery({
    queryKey: portalQueryKeys.currentTeam(activeTeamId),
    queryFn: () => teamClient.getCurrentTeam({}),
    enabled: Boolean(activeTeamId),
  });
}

export function useUnreadCountQuery(options?: { readonly enabled?: boolean }) {
  return useQuery({
    queryKey: portalQueryKeys.unreadCount,
    queryFn: () => notificationClient.getUnreadCount({}),
    enabled: options?.enabled ?? true,
    refetchInterval: 60_000,
  });
}

export function usePortalAccess() {
  const siteMetaQuery = useSiteMetaQuery();
  const teamsQuery = useMyTeamsQuery();
  const activeTeamId = useActiveTeamId();

  const capabilities = siteMetaQuery.data?.capabilities;
  const teams = teamsQuery.data?.items ?? [];
  const activeMembership = teams.find((item) => item.team?.id === activeTeamId) ?? teams[0];
  const currentRole = activeMembership?.member?.role;

  return {
    capabilities,
    teams,
    activeTeamId,
    activeMembership,
    currentRole,
    isPending: siteMetaQuery.isPending || teamsQuery.isPending,
  };
}

export interface UseSwitchTeamOptions {
  readonly onTeamChanged?: (teamId: string) => void;
}

export function useSwitchTeam(options?: UseSwitchTeamOptions) {
  const qc = useQueryClient();
  const lifecycle = usePortalLifecycle();
  return (nextTeamId: string) => {
    setActiveTeamId(nextTeamId);
    void qc.invalidateQueries({
      predicate(query) {
        const root = query.queryKey[0];
        return root !== 'site' && root !== 'account';
      },
    });
    lifecycle.onTeamChanged?.(nextTeamId);
    options?.onTeamChanged?.(nextTeamId);
  };
}

export interface UseLogoutMutationOptions {
  readonly onLoggedOut?: () => void;
}

export function useLogoutMutation(options?: UseLogoutMutationOptions) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const lifecycle = usePortalLifecycle();

  return useMutation({
    mutationFn: () => authClient.logout({}),
    async onSettled() {
      setActiveTeamId(null);
      clearPendingMfaChallenge();
      clearPendingSignupReturnTo();
      setErrorTrackingPrincipal(null);
      qc.clear();
      broadcastPortalSessionEnded('logout');
      lifecycle.onLoggedOut?.();
      options?.onLoggedOut?.();
      await navigate({ to: '/login', replace: true });
    },
  });
}
