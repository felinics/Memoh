import type { Interceptor, Transport } from '@connectrpc/connect';
import {
  apiErrorInterceptor,
  createConnectTransport,
  createErrorTrackingInterceptor,
  parseApiError,
  ProcessControlService,
  WorkspacePairingService,
} from '@memoh/api-sdk';
import {
  CAPTCHA_PROVIDER_HEADER,
  CAPTCHA_TOKEN_HEADER,
  isAbortLikeError,
  isCaptchaCanceledError,
  portalCaptchaRuntime,
  type CaptchaRuntime,
} from '#shared/captcha';
import { getActiveLocale } from '#shared/i18n';
import { getActiveTenantId } from '#shared/session/tenantStore';
import { CAPTCHA_CHALLENGE_REQUIRED_CODE, CAPTCHA_PROVIDER_UNAVAILABLE_CODE } from './errors';
import { portalErrorTracker } from './errorTracking';

export const TENANT_ID_HEADER = 'X-Memoh-Tenant-ID';
export const ACCEPT_LANGUAGE_HEADER = 'Accept-Language';

const SITE_META_PROCEDURE = '/memoh.site.v1.SiteService/GetSiteMeta';
const CREATE_CONNECT_TOKEN_PROCEDURE = `/${WorkspacePairingService.typeName}/CreateConnectToken`;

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

export const portalHeadersInterceptor: Interceptor = (next) => {
  const withLocale = localeHeaderInterceptor(next);
  return async (req) => {
    const tenantId = getActiveTenantId();
    if (tenantId && !req.header.has(TENANT_ID_HEADER)) {
      req.header.set(TENANT_ID_HEADER, tenantId);
    }
    return withLocale(req);
  };
};

/**
 * Transparently attaches captcha proof headers for unary customer-plane RPCs advertised in
 * GetSiteMeta.captcha.protectedProcedures, handles cold-cache reactive replay on
 * captcha.challenge_required, and fails over across backup providers on captcha.provider_unavailable.
 * Acts as a zero-overhead passthrough when no host captcha adapters are registered.
 */
export function createCaptchaInterceptor(runtime: CaptchaRuntime = portalCaptchaRuntime): Interceptor {
  return (next) => async (req) => {
    if (req.stream) {
      return next(req);
    }

    const procedure = `/${req.service.typeName}/${req.method.name}`;
    if (procedure === SITE_META_PROCEDURE) {
      return next(req);
    }

    if (!runtime.hasAdapters()) {
      return next(req);
    }

    if (req.header.has(CAPTCHA_TOKEN_HEADER)) {
      return next(req);
    }

    const triedProviders = new Set<string>();
    let currentAction = runtime.getProtectedAction(procedure);
    let usedToken = false;
    let reactiveReplayed = false;

    const sendWithProof = async (targetAction: string) => {
      const proof = await runtime.acquireProof({
        action: targetAction,
        signal: req.signal,
        triedProviders,
      });
      req.header.set(CAPTCHA_PROVIDER_HEADER, proof.provider);
      req.header.set(CAPTCHA_TOKEN_HEADER, proof.token);
      return next(req);
    };

    const executeAttempt = async (
      attempt: () => Promise<Awaited<ReturnType<typeof next>>>,
    ): Promise<Awaited<ReturnType<typeof next>>> => {
      try {
        return await attempt();
      } catch (error) {
        if (req.signal?.aborted || isAbortLikeError(error) || isCaptchaCanceledError(error)) {
          throw error;
        }
        // A challenge may be answered before dispatch, but a process operation must never be replayed.
        if (req.service.typeName === ProcessControlService.typeName) throw error;
        // Never replay one-time enrollment token issuance after dispatch to avoid minting duplicate live codes.
        if (procedure === CREATE_CONNECT_TOKEN_PROCEDURE) throw error;

        const apiErr = parseApiError(error);

        // Cold-cache or dynamic policy fallback when no token was attached on the initial attempt.
        if (!usedToken && !reactiveReplayed && apiErr.code === CAPTCHA_CHALLENGE_REQUIRED_CODE) {
          reactiveReplayed = true;
          let resolvedAction = apiErr.metadata.action?.trim() || currentAction || '';
          if (runtime.getProviders().length === 0 || !resolvedAction) {
            await runtime.refreshConfig(req.signal);
            if (!resolvedAction) {
              resolvedAction = runtime.getProtectedAction(procedure) ?? '';
            }
          }
          if (!resolvedAction || runtime.getProviders().length === 0) {
            throw error;
          }
          currentAction = resolvedAction;
          usedToken = true;
          return executeAttempt(() => sendWithProof(resolvedAction));
        }

        // Server-side failover to the next untried matching provider on provider outage.
        if (usedToken && currentAction && apiErr.code === CAPTCHA_PROVIDER_UNAVAILABLE_CODE) {
          void runtime.refreshConfig().catch(() => undefined);
          if (runtime.hasUntriedMatchingProvider(triedProviders)) {
            const retryAction = currentAction;
            return executeAttempt(() => sendWithProof(retryAction));
          }
        }

        throw error;
      }
    };

    if (currentAction && runtime.getProviders().length > 0) {
      usedToken = true;
      const proactiveAction = currentAction;
      return executeAttempt(() => sendWithProof(proactiveAction));
    }

    return executeAttempt(() => next(req));
  };
}

/**
 * Same-origin customer-plane transport; browser automatically includes the HttpOnly SameSite=Lax session cookie.
 */
export function createPortalTransport(options?: { readonly captchaRuntime?: CaptchaRuntime }): Transport {
  return createConnectTransport({
    baseUrl: typeof window !== 'undefined' ? window.location.origin : 'http://localhost',
    interceptors: [
      portalHeadersInterceptor,
      createErrorTrackingInterceptor(portalErrorTracker),
      createCaptchaInterceptor(options?.captchaRuntime ?? portalCaptchaRuntime),
      apiErrorInterceptor,
    ],
  });
}

export const portalTransport = createPortalTransport();
