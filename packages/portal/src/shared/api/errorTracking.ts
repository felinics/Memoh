import {
  createLazyErrorTracker,
  type ErrorTracker,
  type ErrorTrackerOptions,
  type ErrorTrackerPrincipal,
  type ErrorTrackingSource,
} from '@memoh/api-sdk';

/** Matches the opaque token segment in /teams/invites/<token> while preserving the route prefix. */
export const TENANT_INVITE_TOKEN_PATH_REDACTOR = /(?<=\/teams\/invites\/)[^/?#\s"'<>]+/g;

/** Matches the secret portion of mc_ecc_<token> email-change cancellation tokens (including URL fragments). */
export const EMAIL_CHANGE_CANCEL_TOKEN_REDACTOR = /(?<=\bmc_ecc_)[^\s"'<>]+/g;

/** Matches the secret portion of workspace enrollment codes, machine credentials, PATs, and tenant keys. */
export const WORKSPACE_SECRET_TOKEN_REDACTOR = /(?<=\bmc_(?:enr|wk|pat|tk)_)[^\s"'<>]+/g;

export const PORTAL_PATH_REDACTORS: readonly RegExp[] = Object.freeze([
  TENANT_INVITE_TOKEN_PATH_REDACTOR,
  EMAIL_CHANGE_CANCEL_TOKEN_REDACTOR,
  WORKSPACE_SECRET_TOKEN_REDACTOR,
]);

const errorTrackerController = createLazyErrorTracker(() => import('@memoh/api-sdk/error-tracking'), {
  app: 'web',
  pathRedactors: PORTAL_PATH_REDACTORS,
  loadReplay: () => import('@memoh/api-sdk/error-tracking-replay'),
});

/**
 * Zero-cost synchronous proxy that stays Noop when SiteMeta.errorTracking has no DSN,
 * lazily importing @memoh/api-sdk/error-tracking only when configured and the separate
 * @memoh/api-sdk/error-tracking-replay subpath only when replay sample rates are > 0,
 * so the initial entry bundle never pulls in error-tracking or replay runtimes.
 */
export const portalErrorTracker: ErrorTracker = errorTrackerController.tracker;

export function initErrorTracking(
  source: ErrorTrackingSource | undefined,
  options?: ErrorTrackerOptions,
): Promise<void> {
  return errorTrackerController.init(source, options);
}

export function setErrorTrackingPrincipal(principal: ErrorTrackerPrincipal | null): void {
  errorTrackerController.setPrincipal(principal);
}

export function teardownErrorTracking(): void {
  errorTrackerController.teardown();
}
