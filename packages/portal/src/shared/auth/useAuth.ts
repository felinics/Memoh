import type { GetMeResponse, GetSiteMetaResponse } from '@memoh/api-sdk';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate, useRouter } from '@tanstack/react-router';
import { accountClient, authClient, notificationClient, siteClient, teamClient } from '#shared/api/clients';
import { setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { resetPortalTeamQueries } from '#shared/auth/teamLifecycle';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { broadcastPortalSessionEnded } from '#shared/session/sessionSync';
import { clearPendingSignupReturnTo } from '#shared/session/signupSession';
import {
  getActiveTeamId,
  getActiveTeamUserId,
  selectDefaultTeamId,
  setActiveTeamId,
  stripExplicitTeamIdFromLocation,
  useActiveTeamId,
} from '#shared/session/teamStore';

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

export function useCurrentTeamQuery(options?: { readonly enabled?: boolean }) {
  const activeTeamId = useActiveTeamId();
  return useQuery({
    queryKey: portalQueryKeys.currentTeam(activeTeamId),
    queryFn: () => teamClient.getCurrentTeam({}),
    enabled: Boolean(activeTeamId) && (options?.enabled ?? true),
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
  const activeMembership =
    teams.find((item) => item.team?.id === activeTeamId) ??
    (() => {
      const fallbackId = selectDefaultTeamId(teams);
      return fallbackId ? teams.find((item) => item.team?.id === fallbackId) : undefined;
    })();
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
  const router = useRouter({ warn: false }) as
    | { navigate?: (opts: { href: string; replace?: boolean }) => Promise<void> }
    | undefined;
  return (nextTeamId: string) => {
    const normalized = nextTeamId.trim();
    if (!normalized) return;

    const prevTeamId = getActiveTeamId();
    const userId = qc.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id ?? getActiveTeamUserId();
    const capabilities = qc.getQueryData<GetSiteMetaResponse>(portalQueryKeys.siteMeta)?.capabilities;
    const multiTenant = Boolean(capabilities && isMultiTenantDeployment(capabilities));

    setActiveTeamId(normalized, {
      userId,
      persistPreference: multiTenant,
    });
    stripExplicitTeamIdFromLocation(
      router?.navigate
        ? (nextHref) => {
            void router.navigate?.({ href: nextHref, replace: true });
          }
        : undefined,
    );

    if (prevTeamId !== normalized) {
      resetPortalTeamQueries(qc);
      lifecycle.onTeamChanged?.(normalized);
      options?.onTeamChanged?.(normalized);
    }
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
