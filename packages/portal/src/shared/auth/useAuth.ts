import type { GetMeResponse, GetSiteMetaResponse } from '@memoh/api-sdk';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate, useRouter } from '@tanstack/react-router';
import { toast } from 'sonner';
import { accountClient, authClient, notificationClient, siteClient, teamClient } from '#shared/api/clients';
import { setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { describePortalError, isUnauthenticatedError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { resetLoginLocaleState } from '#shared/auth/loginLocale';
import { resetPortalTeamQueries } from '#shared/auth/teamLifecycle';
import { getMessages } from '#shared/i18n';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { broadcastPortalSessionEnded } from '#shared/session/sessionSync';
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
  /** Optional redirect destination after confirmed logout; defaults to '/login'. Pass null to skip navigation. */
  readonly redirectTo?: string | null;
}

export function useLogoutMutation(options?: UseLogoutMutationOptions) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const lifecycle = usePortalLifecycle();

  return useMutation({
    networkMode: 'always',
    retry: false,
    async mutationFn() {
      try {
        await authClient.logout({});
      } catch (error) {
        // A 401/unauthenticated response confirms the server session is already gone.
        if (isUnauthenticatedError(error)) {
          return;
        }
        throw error;
      }
    },
    async onSuccess() {
      setActiveTeamId(null);
      clearPendingMfaChallenge();
      resetLoginLocaleState('logout');
      setErrorTrackingPrincipal(null);
      qc.clear();
      broadcastPortalSessionEnded('logout');
      lifecycle.onLoggedOut?.();
      options?.onLoggedOut?.();
      if (options?.redirectTo !== null) {
        if (options?.redirectTo) {
          await navigate({ href: options.redirectTo, replace: true });
        } else {
          await navigate({ to: '/login', replace: true });
        }
      }
    },
    onError(error) {
      const m = getMessages();
      const described = describePortalError(error);
      const message =
        described.showReferenceId && described.requestId
          ? `${m.auth_logoutFailed()}${m.error_referenceIdSuffix({ id: described.requestId })}`
          : m.auth_logoutFailed();
      toast.error(message);
    },
  });
}
