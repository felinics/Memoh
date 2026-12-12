import type { GetMeResponse, GetSiteMetaResponse, ListMyTeamsResponse } from '@memoh/api-sdk';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useSyncExternalStore } from 'react';
import { initErrorTracking, setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { initLocale } from '#shared/i18n';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { subscribePortalSessionEnded } from '#shared/session/sessionSync';
import { clearPendingSignupReturnTo } from '#shared/session/signupSession';
import { setActiveTeamId, useActiveTeamId } from '#shared/session/teamStore';
import { initThemeMode } from '#shared/theme/colorMode';
import { isPublicAuthPath } from './queryClient';

export interface PortalRuntimeSyncProps {
  /** Optional navigation override for tests when a sibling tab ends the session. */
  readonly onSessionEndedNavigate?: (loginUrl: string) => void;
}

function usePassiveQuerySnapshot<T>(queryClient: QueryClient, getSnapshot: () => T): T {
  const subscribe = useCallback(
    (onStoreChange: () => void) =>
      queryClient.getQueryCache().subscribe((event) => {
        if (event.type === 'updated' || event.type === 'removed') {
          onStoreChange();
        }
      }),
    [queryClient],
  );
  return useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
}

/**
 * Single mounted runtime coordinator inside PortalProviders.
 * Synchronizes theme/locale bootstrapping, lazy error tracking setup, principal & tenant identity,
 * cross-tab session logout propagation, and active-team reconciliation without issuing eager RPCs
 * or retaining stale observer snapshots after cache resets.
 */
export function PortalRuntimeSync({ onSessionEndedNavigate }: PortalRuntimeSyncProps = {}) {
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();
  const getSiteMeta = useCallback(
    () => queryClient.getQueryData<GetSiteMetaResponse>(portalQueryKeys.siteMeta),
    [queryClient],
  );
  const getMe = useCallback(() => queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me), [queryClient]);
  const getMyTeams = useCallback(
    () => queryClient.getQueryData<ListMyTeamsResponse>(portalQueryKeys.myTeams),
    [queryClient],
  );
  const siteMeta = usePassiveQuerySnapshot(queryClient, getSiteMeta);
  const me = usePassiveQuerySnapshot(queryClient, getMe);
  const myTeams = usePassiveQuerySnapshot(queryClient, getMyTeams);
  const activeTeamId = useActiveTeamId();

  useEffect(() => {
    initThemeMode();
    initLocale();
  }, []);

  useEffect(() => {
    if (siteMeta) {
      void initErrorTracking(siteMeta);
    }
  }, [siteMeta]);

  const userId = me?.user?.id;
  useEffect(() => {
    if (userId) {
      setErrorTrackingPrincipal({
        actorId: userId,
        teamId: activeTeamId ?? undefined,
        plane: 'customer',
      });
    } else {
      setErrorTrackingPrincipal(null);
    }
  }, [activeTeamId, userId]);

  useEffect(() => {
    return subscribePortalSessionEnded(() => {
      if (typeof window === 'undefined') return;
      const { pathname } = window.location;
      if (isPublicAuthPath(pathname)) return;

      setActiveTeamId(null);
      clearPendingMfaChallenge();
      clearPendingSignupReturnTo();
      setErrorTrackingPrincipal(null);
      queryClient.clear();
      lifecycle.onLoggedOut?.();

      if (onSessionEndedNavigate) {
        onSessionEndedNavigate('/login');
      } else {
        window.location.assign('/login');
      }
    });
  }, [lifecycle, onSessionEndedNavigate, queryClient]);

  const teamItems = myTeams?.items;
  useEffect(() => {
    if (!teamItems || teamItems.length === 0) return;
    const valid = activeTeamId && teamItems.some((entry) => entry.team?.id === activeTeamId);
    if (!valid) {
      const firstId = teamItems[0]?.team?.id;
      if (firstId) {
        setActiveTeamId(firstId);
      }
    }
  }, [activeTeamId, teamItems]);

  return null;
}
