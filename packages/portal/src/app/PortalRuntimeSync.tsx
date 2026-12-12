import type { GetMeResponse, GetSiteMetaResponse, ListMyTeamsResponse } from '@memoh/api-sdk';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useSyncExternalStore } from 'react';
import { initErrorTracking, setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { cancelPendingLastTeamSync, resetPortalTeamQueries } from '#shared/auth/teamLifecycle';
import { initLocale } from '#shared/i18n';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { subscribePortalSessionEnded } from '#shared/session/sessionSync';
import { clearPendingSignupReturnTo } from '#shared/session/signupSession';
import {
  getActiveTeamId,
  getActiveTeamUserId,
  getConsumedExplicitHref,
  markExplicitTeamHrefConsumed,
  readExplicitTeamIdFromSearch,
  readTabTeamRecord,
  readUserLastTeamId,
  removeUserLastTeamId,
  resolveTargetTeamId,
  setActiveTeamId,
  useActiveTeamId,
  useActiveTeamUserId,
} from '#shared/session/teamStore';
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
 * cross-tab session logout propagation, and passive active-team reconciliation without issuing
 * eager RPCs or retaining stale observer snapshots after cache resets.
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
  const activeTeamUserId = useActiveTeamUserId();

  useEffect(() => {
    initThemeMode();
    initLocale();
  }, []);

  useEffect(() => {
    if (siteMeta) {
      void initErrorTracking(siteMeta);
    }
  }, [siteMeta]);

  const userId = me?.user?.id ?? null;
  const serverLastTeamId = me?.user?.lastTeamId ?? null;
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
    return subscribePortalSessionEnded((event) => {
      if (typeof window === 'undefined') return;
      const { pathname } = window.location;
      if (isPublicAuthPath(pathname)) return;

      const currentUserId = queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id;
      cancelPendingLastTeamSync();
      if (event.reason === 'account_deleted' && currentUserId) {
        removeUserLastTeamId(currentUserId);
      }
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
  const capabilities = siteMeta?.capabilities;
  const multiTenant = capabilities ? isMultiTenantDeployment(capabilities) : false;
  useEffect(() => {
    if (!teamItems || !userId || !capabilities) return;

    // Read live store state to avoid duplicate transitions when AuthGuard already reconciled in the same commit.
    const liveTeamId = getActiveTeamId();
    const liveOwnerId = getActiveTeamUserId();
    const locationHref = typeof window !== 'undefined' ? `${window.location.pathname}${window.location.search}` : '';
    const rawExplicit = typeof window !== 'undefined' ? readExplicitTeamIdFromSearch(window.location.search) : null;
    const explicitKey = rawExplicit ? locationHref : null;
    const explicitTeamId = explicitKey && getConsumedExplicitHref() !== explicitKey ? rawExplicit : null;

    const resolvedTeamId = resolveTargetTeamId({
      userId,
      teams: teamItems,
      multiTenant,
      currentActiveTeamId: liveTeamId,
      currentOwnerUserId: liveOwnerId,
      explicitTeamId,
      serverLastTeamId,
      tabRecord: readTabTeamRecord(),
      localLastTeamId: readUserLastTeamId(userId),
    });

    const teamChanged = liveTeamId !== resolvedTeamId;
    const ownerNeedsBind = resolvedTeamId !== null && Boolean(userId) && liveOwnerId !== userId;
    if (!teamChanged && !ownerNeedsBind) {
      if (explicitKey && getConsumedExplicitHref() !== explicitKey) {
        markExplicitTeamHrefConsumed(explicitKey);
      }
      return;
    }

    const appliedExplicit = Boolean(explicitTeamId && resolvedTeamId === explicitTeamId);
    setActiveTeamId(resolvedTeamId, {
      userId: userId ?? liveOwnerId,
      persistPreference: Boolean(resolvedTeamId && multiTenant && !appliedExplicit),
      ...(explicitKey ? { consumedExplicitHref: explicitKey } : {}),
    });

    if (teamChanged && liveTeamId !== null) {
      resetPortalTeamQueries(queryClient);
      lifecycle.onTeamChanged?.(resolvedTeamId ?? '');
    }
  }, [
    activeTeamId,
    activeTeamUserId,
    capabilities,
    lifecycle,
    multiTenant,
    queryClient,
    serverLastTeamId,
    teamItems,
    userId,
  ]);

  return null;
}
