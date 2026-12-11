import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect } from 'react';
import { useNavigate } from 'react-router';
import { accountClient, authClient, notificationClient, siteClient, teamClient } from '#shared/api/clients';
import { initErrorTracking, setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { clearPendingSignupReturnTo } from '#shared/session/signupSession';
import { setActiveTeamId, useActiveTeamId } from '#shared/session/teamStore';

export { portalQueryKeys as authQueryKeys };

export function useSiteMetaQuery() {
  const query = useQuery({
    queryKey: portalQueryKeys.siteMeta,
    queryFn: () => siteClient.getSiteMeta({}),
    staleTime: 5 * 60_000,
  });

  useEffect(() => {
    if (query.data) {
      void initErrorTracking(query.data);
    }
  }, [query.data]);

  return query;
}

export function useMeQuery(options?: { readonly enabled?: boolean }) {
  const query = useQuery({
    queryKey: portalQueryKeys.me,
    queryFn: () => accountClient.getMe({}),
    enabled: options?.enabled ?? true,
    retry: false,
  });

  useEffect(() => {
    const userId = query.data?.user?.id;
    if (userId) {
      setErrorTrackingPrincipal({ actorId: userId, plane: 'customer' });
    }
  }, [query.data?.user?.id]);

  return query;
}

export function useMyTeamsQuery(options?: { readonly enabled?: boolean }) {
  const activeTeamId = useActiveTeamId();
  const query = useQuery({
    queryKey: portalQueryKeys.myTeams,
    queryFn: () => teamClient.listMyTeams({ pageSize: 100 }),
    enabled: options?.enabled ?? true,
  });

  useEffect(() => {
    const items = query.data?.items;
    if (!items || items.length === 0) return;
    const valid = activeTeamId && items.some((entry) => entry.team?.id === activeTeamId);
    if (!valid) {
      const firstId = items[0]?.team?.id;
      if (firstId) {
        setActiveTeamId(firstId);
      }
    }
  }, [activeTeamId, query.data?.items]);

  return query;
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

export function useSwitchTeam() {
  const qc = useQueryClient();
  return (nextTeamId: string) => {
    setActiveTeamId(nextTeamId);
    void qc.invalidateQueries({
      predicate(query) {
        const root = query.queryKey[0];
        return root !== 'site' && root !== 'account';
      },
    });
  };
}

export function useLogoutMutation() {
  const qc = useQueryClient();
  const navigate = useNavigate();

  return useMutation({
    mutationFn: () => authClient.logout({}),
    async onSettled() {
      setActiveTeamId(null);
      clearPendingMfaChallenge();
      clearPendingSignupReturnTo();
      setErrorTrackingPrincipal(null);
      qc.clear();
      await navigate('/login', { replace: true });
    },
  });
}
