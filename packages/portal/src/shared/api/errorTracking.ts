import {
  createLazyErrorTracker,
  type ErrorTracker,
  type ErrorTrackerOptions,
  type ErrorTrackerPrincipal,
  type SiteMetaErrorTrackingSource,
} from '@memoh/api-sdk';

const errorTrackerController = createLazyErrorTracker(() => import('@memoh/api-sdk/error-tracking'));

/**
 * Zero-cost synchronous proxy that stays Noop when SiteMeta.errorTracking has no DSN,
 * lazily importing @memoh/api-sdk/error-tracking only when configured so the initial
 * entry bundle never pulls in the browser error-tracking runtime.
 */
export const portalErrorTracker: ErrorTracker = errorTrackerController.tracker;

export function initErrorTracking(
  siteMeta: SiteMetaErrorTrackingSource | undefined,
  options?: ErrorTrackerOptions,
): Promise<void> {
  return errorTrackerController.initFromSiteMeta(siteMeta, options);
}

export function setErrorTrackingPrincipal(principal: ErrorTrackerPrincipal | null): void {
  errorTrackerController.setPrincipal(principal);
}

export function teardownErrorTracking(): void {
  errorTrackerController.teardown();
}
