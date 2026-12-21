import type { GetMeResponse, GetSiteMetaResponse } from '@memoh/api-sdk';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useSyncExternalStore } from 'react';
import { initErrorTracking, setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { reconcileSignInLocale, resetLoginLocaleState } from '#shared/auth/loginLocale';
import { ossPortalHref } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import {
  cancelPendingPortalLocaleRetry,
  getActiveLocale,
  initLocale,
  isPortalLocaleLoaded,
  syncPortalLocale,
} from '#shared/i18n';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { subscribePortalSessionEnded } from '#shared/session/sessionSync';
import { removeUserLastTenantId, setActiveTenantId, useActiveTenantId } from '#shared/session/tenantStore';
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
 * and cross-tab session logout propagation without issuing eager RPCs.
 */
export function PortalRuntimeSync({ onSessionEndedNavigate }: PortalRuntimeSyncProps = {}) {
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();
  const getSiteMeta = useCallback(
    () => queryClient.getQueryData<GetSiteMetaResponse>(portalQueryKeys.siteMeta),
    [queryClient],
  );
  const getMe = useCallback(() => queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me), [queryClient]);
  const siteMeta = usePassiveQuerySnapshot(queryClient, getSiteMeta);
  const me = usePassiveQuerySnapshot(queryClient, getMe);
  const activeTenantId = useActiveTenantId();

  useEffect(() => {
    initThemeMode();
    initLocale();
    if (typeof window === 'undefined') {
      return () => {
        cancelPendingPortalLocaleRetry();
      };
    }
    const handlePageShow = (event: PageTransitionEvent) => {
      if (event.persisted || !isPortalLocaleLoaded(getActiveLocale())) {
        syncPortalLocale();
      }
    };
    window.addEventListener('pageshow', handlePageShow);
    return () => {
      window.removeEventListener('pageshow', handlePageShow);
      cancelPendingPortalLocaleRetry();
    };
  }, []);

  useEffect(() => {
    if (siteMeta) {
      void initErrorTracking(siteMeta);
    }
  }, [siteMeta]);

  const meUser = me?.user;
  const userId = meUser?.id ?? null;
  const userLocale = meUser?.locale ?? '';
  useEffect(() => {
    if (userId) {
      setErrorTrackingPrincipal({
        actorId: userId,
        tenantId: activeTenantId ?? undefined,
        plane: 'customer',
      });
    } else {
      setErrorTrackingPrincipal(null);
    }
  }, [activeTenantId, userId]);

  useEffect(() => {
    if (!userId) return undefined;
    let active = true;
    void reconcileSignInLocale({ id: userId, locale: userLocale })
      .then((updated) => {
        if (!active || !updated) return;
        queryClient.setQueryData<GetMeResponse>(portalQueryKeys.me, (prev) =>
          prev ? { ...prev, user: updated } : prev,
        );
      })
      .catch(() => {
        // Keep the per-tab locale guard active so stale GetMe responses do not revert the UI.
      });
    return () => {
      active = false;
    };
  }, [queryClient, userId, userLocale]);

  useEffect(() => {
    return subscribePortalSessionEnded((event) => {
      if (typeof window === 'undefined') return;
      const { pathname, search, hash } = window.location;
      if (isPublicAuthPath(pathname)) return;

      const currentUserId = queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id;
      if (event.reason === 'account_deleted' && currentUserId) {
        removeUserLastTenantId(currentUserId);
      }
      setActiveTenantId(null);
      clearPendingMfaChallenge();
      resetLoginLocaleState(event.reason);
      setErrorTrackingPrincipal(null);
      queryClient.clear();
      lifecycle.onLoggedOut?.();

      const safeReturnTo = sanitizeReturnTo(`${pathname}${search}${hash}`);
      const loginUrl = ossPortalHref.login(safeReturnTo !== '/' ? { return_to: safeReturnTo } : undefined);

      if (onSessionEndedNavigate) {
        onSessionEndedNavigate(loginUrl);
      } else {
        window.location.replace(loginUrl);
      }
    });
  }, [lifecycle, onSessionEndedNavigate, queryClient]);

  return null;
}
