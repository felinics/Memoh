import { useRouter, type AnyRouter } from '@tanstack/react-router';
import { useCallback, useMemo, useSyncExternalStore } from 'react';

const SENTINEL_ORIGIN = 'http://memoh.local';
const LOCATION_CHANGE_EVENT = 'memoh:deeplink-location';
const noop = () => undefined;

export interface OptionalPortalLocation {
  readonly hasRouter: boolean;
  readonly pathname: string;
  readonly searchStr: string;
  readonly hash: string;
  readonly href: string;
  readonly navigateHref: (href: string, options?: { readonly replace?: boolean }) => void;
}

function readWindowHref(): string {
  if (typeof window === 'undefined') return '/';
  return `${window.location.pathname}${window.location.search}${window.location.hash}`;
}

/**
 * Updates specific query parameters on a relative href while preserving pathname,
 * untouched query params, and hash fragment.
 */
export function buildHrefWithUpdatedSearch(
  currentHref: string,
  updates: Readonly<Record<string, string | null | undefined>>,
  options?: { readonly clearHash?: boolean },
): string {
  const parsed = new URL(currentHref || '/', SENTINEL_ORIGIN);
  for (const [key, value] of Object.entries(updates)) {
    const trimmed = value?.trim();
    if (!trimmed) {
      parsed.searchParams.delete(key);
    } else {
      parsed.searchParams.set(key, trimmed);
    }
  }
  const search = parsed.searchParams.toString();
  const hash = options?.clearHash ? '' : parsed.hash;
  return `${parsed.pathname}${search ? `?${search}` : ''}${hash}`;
}

/**
 * Reads and updates the current portal location via TanStack Router when mounted inside a
 * RouterProvider, and gracefully falls back to window.location in standalone component renders.
 */
export function useOptionalPortalLocation(): OptionalPortalLocation {
  const router = useRouter({ warn: false }) as AnyRouter | undefined;

  const subscribe = useCallback(
    (onStoreChange: () => void) => {
      if (router) {
        const unsubResolved = router.subscribe('onResolved', onStoreChange);
        const unsubRendered = router.subscribe('onRendered', onStoreChange);
        const unsubHistory = router.history.subscribe(onStoreChange);
        return () => {
          unsubResolved();
          unsubRendered();
          unsubHistory();
        };
      }
      if (typeof window === 'undefined') return noop;
      window.addEventListener('popstate', onStoreChange);
      window.addEventListener('hashchange', onStoreChange);
      window.addEventListener(LOCATION_CHANGE_EVENT, onStoreChange);
      return () => {
        window.removeEventListener('popstate', onStoreChange);
        window.removeEventListener('hashchange', onStoreChange);
        window.removeEventListener(LOCATION_CHANGE_EVENT, onStoreChange);
      };
    },
    [router],
  );

  const getSnapshot = useCallback(() => {
    if (router) {
      return router.state.location.href;
    }
    return readWindowHref();
  }, [router]);

  const href = useSyncExternalStore(subscribe, getSnapshot, () => '/');

  const parsed = useMemo(() => {
    try {
      const url = new URL(href || '/', SENTINEL_ORIGIN);
      return {
        pathname: url.pathname,
        searchStr: url.search,
        hash: url.hash.replace(/^#/, ''),
      };
    } catch {
      return { pathname: '/', searchStr: '', hash: '' };
    }
  }, [href]);

  const navigateHref = useCallback(
    (nextHref: string, options?: { readonly replace?: boolean }) => {
      const replace = options?.replace ?? false;
      if (router) {
        void router.navigate({ href: nextHref, replace });
        return;
      }
      if (typeof window === 'undefined') return;
      try {
        if (replace) {
          window.history.replaceState(window.history.state, '', nextHref);
        } else {
          window.history.pushState(window.history.state, '', nextHref);
        }
        window.dispatchEvent(new Event(LOCATION_CHANGE_EVENT));
      } catch {
        // Ignore history restrictions in synthetic test environments.
      }
    },
    [router],
  );

  const hasRouter = Boolean(router);
  return useMemo(
    () => ({
      hasRouter,
      pathname: parsed.pathname,
      searchStr: parsed.searchStr,
      hash: parsed.hash,
      href,
      navigateHref,
    }),
    [hasRouter, href, navigateHref, parsed.hash, parsed.pathname, parsed.searchStr],
  );
}
