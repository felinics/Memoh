import { MutationCache, QueryCache, QueryClient } from '@tanstack/react-query';
import { setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { isUnauthenticatedError } from '#shared/api/errors';
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { clearPendingSignupReturnTo } from '#shared/session/signupSession';
import { setActiveTeamId } from '#shared/session/teamStore';

const PUBLIC_AUTH_PREFIXES = ['/login', '/signup', '/teams/invites/', '/settings/email-change'] as const;

function isPublicAuthPath(pathname: string): boolean {
  return PUBLIC_AUTH_PREFIXES.some((prefix) => {
    if (prefix.endsWith('/')) {
      return pathname.startsWith(prefix);
    }
    return pathname === prefix || pathname.startsWith(`${prefix}/`);
  });
}

export interface CreatePortalQueryClientOptions {
  /** Optional navigation override for tests; defaults to window.location.assign. */
  readonly onUnauthenticatedNavigate?: (loginUrl: string) => void;
  /** Optional hook invoked after core cache clear when a session expires (401). */
  readonly onUnauthenticated?: () => void;
}

export function createPortalQueryClient(options: CreatePortalQueryClientOptions = {}): QueryClient {
  let redirecting = false;
  let client: QueryClient;

  function handleUnauthenticated(error: unknown) {
    if (!isUnauthenticatedError(error)) return;
    if (typeof window === 'undefined') return;
    const { pathname, search, hash } = window.location;
    if (isPublicAuthPath(pathname)) return;
    if (redirecting) return;

    redirecting = true;
    setActiveTeamId(null);
    clearPendingMfaChallenge();
    clearPendingSignupReturnTo();
    setErrorTrackingPrincipal(null);
    client.clear();
    options.onUnauthenticated?.();

    const safeReturnTo = sanitizeReturnTo(`${pathname}${search}${hash}`);
    const loginUrl =
      safeReturnTo && safeReturnTo !== '/' ? `/login?return_to=${encodeURIComponent(safeReturnTo)}` : '/login';

    if (options.onUnauthenticatedNavigate) {
      options.onUnauthenticatedNavigate(loginUrl);
    } else {
      window.location.assign(loginUrl);
    }

    window.setTimeout(() => {
      redirecting = false;
    }, 1000);
  }

  client = new QueryClient({
    queryCache: new QueryCache({
      onError(error) {
        handleUnauthenticated(error);
      },
    }),
    mutationCache: new MutationCache({
      onError(error) {
        handleUnauthenticated(error);
      },
    }),
    defaultOptions: {
      queries: {
        staleTime: 30_000,
        refetchOnWindowFocus: false,
        retry(failureCount, error) {
          if (isUnauthenticatedError(error)) {
            return false;
          }
          return failureCount < 1;
        },
      },
      mutations: {
        retry: false,
      },
    },
  });

  return client;
}
