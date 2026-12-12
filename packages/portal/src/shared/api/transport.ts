import type { Interceptor, Transport } from '@connectrpc/connect';
import { apiErrorInterceptor, createConnectTransport, createErrorTrackingInterceptor } from '@memoh/api-sdk';
import { getActiveTeamId } from '#shared/session/teamStore';
import { portalErrorTracker } from './errorTracking';

export const TEAM_ID_HEADER = 'X-Memoh-Team-ID';

/**
 * Automatically attaches X-Memoh-Team-ID to customer-plane RPC requests when an active team is selected.
 */
const teamHeaderInterceptor: Interceptor = (next) => async (req) => {
  const teamId = getActiveTeamId();
  if (teamId && !req.header.has(TEAM_ID_HEADER)) {
    req.header.set(TEAM_ID_HEADER, teamId);
  }
  return next(req);
};

/**
 * Same-origin customer-plane transport; browser automatically includes the HttpOnly SameSite=Lax session cookie.
 */
export function createPortalTransport(): Transport {
  return createConnectTransport({
    baseUrl: typeof window !== 'undefined' ? window.location.origin : 'http://localhost',
    interceptors: [teamHeaderInterceptor, createErrorTrackingInterceptor(portalErrorTracker), apiErrorInterceptor],
  });
}

export const portalTransport = createPortalTransport();
