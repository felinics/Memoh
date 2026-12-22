import { apiRetryDelay, shouldRetryApiError, type ListMyTenantsResponse } from '@memoh/api-sdk';
import { MutationCache, QueryCache, QueryClient, onlineManager } from '@tanstack/react-query';
import { setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { isTenantAccessRevokedError, isUnauthenticatedError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { resetLoginLocaleState } from '#shared/auth/loginLocale';
import { PORTAL_ROUTE_PATHS, TENANT_INVITE_PATH_PREFIX, ossPortalHref } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { clearPendingConditionalPasskeyUpgrade } from '#shared/session/conditionalPasskeyUpgrade';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { broadcastPortalSessionEnded } from '#shared/session/sessionSync';
import { getActiveTenantId, setActiveTenantId } from '#shared/session/tenantStore';

const PUBLIC_AUTH_PREFIXES = [
  PORTAL_ROUTE_PATHS.login,
  '/signup',
  TENANT_INVITE_PATH_PREFIX,
  PORTAL_ROUTE_PATHS.settingsEmailChange,
] as const;

let onlineManagerSynced = false;

const INVALID_PUBLIC_PREFIX_RE = /(?:\/\/|\.\.|[?#])/;

function matchesPublicPathPrefix(pathname: string, prefix: string): boolean {
  const trimmed = prefix.trim();
  if (!trimmed || /^\/+$/.test(trimmed) || !trimmed.startsWith('/') || INVALID_PUBLIC_PREFIX_RE.test(trimmed)) {
    return false;
  }
  const normalizedPathname = pathname.toLowerCase();
  const normalizedPrefix = trimmed.toLowerCase();
  if (normalizedPrefix.endsWith('/')) {
    return normalizedPathname.startsWith(normalizedPrefix);
  }
  return normalizedPathname === normalizedPrefix || normalizedPathname.startsWith(`${normalizedPrefix}/`);
}

export function isPublicAuthPath(pathname: string, extraPublicPathPrefixes?: readonly string[]): boolean {
  if (PUBLIC_AUTH_PREFIXES.some((prefix) => matchesPublicPathPrefix(pathname, prefix))) {
    return true;
  }
  if (!extraPublicPathPrefixes || extraPublicPathPrefixes.length === 0) {
    return false;
  }
  return extraPublicPathPrefixes.some((prefix) => matchesPublicPathPrefix(pathname, prefix));
}

function ensureOnlineManagerSync(): void {
  if (onlineManagerSynced || typeof window === 'undefined') {
    return;
  }
  onlineManagerSynced = true;

  if (typeof navigator !== 'undefined' && typeof navigator.onLine === 'boolean') {
    onlineManager.setOnline(navigator.onLine);
  }

  onlineManager.setEventListener((setOnline) => {
    const onOnline = () => setOnline(true);
    const onOffline = () => setOnline(false);
    window.addEventListener('online', onOnline);
    window.addEventListener('offline', onOffline);
    return () => {
      window.removeEventListener('online', onOnline);
      window.removeEventListener('offline', onOffline);
    };
  });
}

export interface CreatePortalQueryClientOptions {
  /** Optional navigation override for tests; defaults to window.location.replace. */
  readonly onUnauthenticatedNavigate?: (loginUrl: string) => void;
  /** Optional hook invoked after core cache clear when a session expires (401). */
  readonly onUnauthenticated?: () => void;
  /** Optional host-defined public route prefixes (or getter) exempt from 401 login redirects. */
  readonly extraPublicPathPrefixes?: readonly string[] | (() => readonly string[] | undefined);
}

function resolveExtraPublicPathPrefixes(
  extraPublicPathPrefixes: CreatePortalQueryClientOptions['extraPublicPathPrefixes'],
): readonly string[] | undefined {
  return typeof extraPublicPathPrefixes === 'function' ? extraPublicPathPrefixes() : extraPublicPathPrefixes;
}

export function createPortalQueryClient(options: CreatePortalQueryClientOptions = {}): QueryClient {
  ensureOnlineManagerSync();

  let redirecting = false;
  let lastRevokedTenantId: string | null = null;
  let lastRevokedAt = 0;
  let client: QueryClient;

  function handleTenantAccessRevoked(error: unknown) {
    if (!isTenantAccessRevokedError(error)) return;
    const activeTenantId = getActiveTenantId();
    if (!activeTenantId) return;
    const tenants = client.getQueryData<ListMyTenantsResponse>(portalQueryKeys.myTenants)?.items;
    const activeMembership = tenants?.find((entry) => entry.tenant?.id === activeTenantId);
    if (activeMembership?.tenant?.status?.toUpperCase() === 'PENDING_DELETION') {
      return;
    }
    const now = Date.now();
    if (lastRevokedTenantId === activeTenantId && now - lastRevokedAt < 5000) {
      return;
    }
    lastRevokedTenantId = activeTenantId;
    lastRevokedAt = now;
    void client.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
  }

  function handleUnauthenticated(error: unknown) {
    if (!isUnauthenticatedError(error)) return;
    if (typeof window === 'undefined') return;
    const { pathname, search, hash } = window.location;
    if (isPublicAuthPath(pathname, resolveExtraPublicPathPrefixes(options.extraPublicPathPrefixes))) return;
    if (redirecting) return;

    redirecting = true;
    lastRevokedTenantId = null;
    lastRevokedAt = 0;
    setActiveTenantId(null);
    clearPendingMfaChallenge();
    clearPendingConditionalPasskeyUpgrade();
    resetLoginLocaleState('unauthenticated');
    setErrorTrackingPrincipal(null);
    void client.cancelQueries();
    client.clear();
    broadcastPortalSessionEnded('unauthenticated');
    options.onUnauthenticated?.();

    const safeReturnTo = sanitizeReturnTo(`${pathname}${search}${hash}`);
    const loginUrl = ossPortalHref.login(safeReturnTo !== '/' ? { return_to: safeReturnTo } : undefined);

    if (options.onUnauthenticatedNavigate) {
      options.onUnauthenticatedNavigate(loginUrl);
    } else {
      window.location.replace(loginUrl);
    }

    window.setTimeout(() => {
      redirecting = false;
    }, 1000);
  }

  client = new QueryClient({
    queryCache: new QueryCache({
      onError(error) {
        handleUnauthenticated(error);
        handleTenantAccessRevoked(error);
      },
    }),
    mutationCache: new MutationCache({
      onError(error) {
        handleUnauthenticated(error);
      },
    }),
    defaultOptions: {
      queries: {
        networkMode: 'online',
        staleTime: 30_000,
        refetchOnWindowFocus: false,
        refetchOnReconnect: true,
        retry: (failureCount, error) => shouldRetryApiError(failureCount, error),
        retryDelay: (attempt, error) => apiRetryDelay(attempt, error),
      },
      mutations: {
        // Mutations are user-initiated writes with no automatic retry. Pausing them while the browser
        // reports offline would leave buttons spinning with no feedback and then silently replay a
        // possibly non-idempotent write on reconnect, so they always fire and surface the network
        // error immediately for an explicit retry. Queries keep the pause-and-replay behavior above.
        networkMode: 'always',
        retry: false,
      },
    },
  });

  return client;
}
