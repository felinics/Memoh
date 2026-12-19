import type { Interceptor, Transport } from '@connectrpc/connect';
import { apiErrorInterceptor, createConnectTransport, createErrorTrackingInterceptor } from '@memoh/api-sdk';
import { getActiveLocale } from '#shared/i18n';
import { getActiveTeamId } from '#shared/session/teamStore';
import { portalErrorTracker } from './errorTracking';

export const TEAM_ID_HEADER = 'X-Memoh-Team-ID';
export const ACCEPT_LANGUAGE_HEADER = 'Accept-Language';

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
 * Automatically attaches the active portal UI locale as Accept-Language so server-localized endpoints
 * (such as inbox render-at-read) stay aligned with the UI language instead of falling back to the
 * browser's default OS header.
 */
export const localeHeaderInterceptor: Interceptor = (next) => async (req) => {
  const locale = getActiveLocale();
  if (locale && !req.header.has(ACCEPT_LANGUAGE_HEADER)) {
    req.header.set(ACCEPT_LANGUAGE_HEADER, locale);
  }
  return next(req);
};

/**
 * Same-origin customer-plane transport; browser automatically includes the HttpOnly SameSite=Lax session cookie.
 */
export function createPortalTransport(): Transport {
  return createConnectTransport({
    baseUrl: typeof window !== 'undefined' ? window.location.origin : 'http://localhost',
    interceptors: [
      teamHeaderInterceptor,
      localeHeaderInterceptor,
      createErrorTrackingInterceptor(portalErrorTracker),
      apiErrorInterceptor,
    ],
  });
}

export const portalTransport = createPortalTransport();
