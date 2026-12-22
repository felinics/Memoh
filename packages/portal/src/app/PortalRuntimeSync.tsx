import type { GetMeResponse, GetSiteMetaResponse } from '@memoh/api-sdk';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useLayoutEffect, useRef, useSyncExternalStore } from 'react';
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
import {
  PORTAL_LOGOUT_STORAGE_KEY,
  subscribePortalSessionEnded,
  type PortalSessionEndedEvent,
  type PortalSessionEndedReason,
} from '#shared/session/sessionSync';
import { removeUserLastTenantId, setActiveTenantId, useActiveTenantId } from '#shared/session/tenantStore';
import { initThemeMode } from '#shared/theme/colorMode';
import { isPublicAuthPath } from './queryClient';

export interface PortalRuntimeSyncProps {
  /** Optional navigation override for tests when a sibling tab ends the session. */
  readonly onSessionEndedNavigate?: (loginUrl: string) => void;
  /** Optional host-defined public route prefixes exempt from cross-tab session-ended redirects and bfcache revalidation. */
  readonly extraPublicPathPrefixes?: readonly string[];
}

function isValidSessionEndedReason(value: unknown): value is PortalSessionEndedReason {
  return value === 'logout' || value === 'unauthenticated' || value === 'account_deleted';
}

function readRawLogoutStorage(): string | null {
  if (typeof window === 'undefined') return null;
  try {
    return window.localStorage.getItem(PORTAL_LOGOUT_STORAGE_KEY);
  } catch {
    return null;
  }
}

function parseStoredSessionEnded(raw: string | null): PortalSessionEndedEvent | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;
  if (/^\d+$/.test(trimmed)) {
    const at = Number.parseInt(trimmed, 10);
    return Number.isFinite(at) ? { reason: 'logout', at } : null;
  }
  try {
    const parsed: unknown = JSON.parse(trimmed);
    if (typeof parsed !== 'object' || parsed === null) return null;
    if (Reflect.get(parsed, 'type') !== 'session_ended') return null;
    const reason = Reflect.get(parsed, 'reason');
    const at = Reflect.get(parsed, 'at');
    return {
      reason: isValidSessionEndedReason(reason) ? reason : 'logout',
      at: typeof at === 'number' && Number.isFinite(at) ? at : Date.now(),
    };
  } catch {
    return null;
  }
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
 * bfcache session revalidation, and cross-tab session logout propagation without issuing eager RPCs.
 */
export function PortalRuntimeSync({ onSessionEndedNavigate, extraPublicPathPrefixes }: PortalRuntimeSyncProps = {}) {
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
  const sessionBaselineRef = useRef<{ readonly at: number; readonly raw: string | null }>({
    at: Date.now(),
    raw: readRawLogoutStorage(),
  });
  const extraPublicPathPrefixesRef = useRef(extraPublicPathPrefixes);
  useLayoutEffect(() => {
    extraPublicPathPrefixesRef.current = extraPublicPathPrefixes;
  }, [extraPublicPathPrefixes]);

  const terminateLocalSession = useCallback(
    (event: PortalSessionEndedEvent) => {
      if (typeof window === 'undefined') return;
      const { pathname, search, hash } = window.location;
      if (isPublicAuthPath(pathname, extraPublicPathPrefixesRef.current)) return;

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
    },
    [lifecycle, onSessionEndedNavigate, queryClient],
  );

  useEffect(() => {
    initThemeMode();
    initLocale();
    return () => {
      cancelPendingPortalLocaleRetry();
    };
  }, []);

  useEffect(() => {
    if (typeof window === 'undefined') {
      return undefined;
    }
    const handlePageShow = (event: PageTransitionEvent) => {
      if (event.persisted || !isPortalLocaleLoaded(getActiveLocale())) {
        syncPortalLocale();
      }
      if (!event.persisted || isPublicAuthPath(window.location.pathname, extraPublicPathPrefixesRef.current)) {
        return;
      }
      // Pages frozen in bfcache miss storage and BroadcastChannel logout events; check the stored
      // logout marker immediately and always revalidate GetMe to catch server-side session revocations.
      const latestRaw = readRawLogoutStorage();
      if (latestRaw !== sessionBaselineRef.current.raw) {
        const latestEnded = parseStoredSessionEnded(latestRaw);
        if (latestEnded && latestEnded.at >= sessionBaselineRef.current.at) {
          terminateLocalSession(latestEnded);
          return;
        }
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
    };
    window.addEventListener('pageshow', handlePageShow);
    return () => {
      window.removeEventListener('pageshow', handlePageShow);
    };
  }, [queryClient, terminateLocalSession]);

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
      sessionBaselineRef.current = {
        at: Date.now(),
        raw: readRawLogoutStorage(),
      };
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
    return subscribePortalSessionEnded(terminateLocalSession);
  }, [terminateLocalSession]);

  return null;
}
