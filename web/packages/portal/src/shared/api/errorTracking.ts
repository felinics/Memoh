import type {
  CaptureErrorContext,
  ErrorTracker,
  ErrorTrackerBreadcrumb,
  ErrorTrackerOptions,
  ErrorTrackerPrincipal,
  GlobalErrorHandlerTarget,
  SiteMetaErrorTrackingSource,
} from '@memoh/api-sdk';

let activeTracker: ErrorTracker | null = null;
let uninstallGlobal: (() => void) | null = null;
let pendingPrincipal: ErrorTrackerPrincipal | null = null;
let initialized = false;

/**
 * Zero-cost synchronous proxy that stays Noop when SiteMeta.errorTracking has no DSN,
 * lazily importing @memoh/api-sdk/error-tracking only when configured so the initial
 * entry bundle never pulls in the browser error-tracking runtime.
 */
export const portalErrorTracker: ErrorTracker = {
  get enabled(): boolean {
    return activeTracker?.enabled ?? false;
  },

  setPrincipal(principal: ErrorTrackerPrincipal | null): void {
    setErrorTrackingPrincipal(principal);
  },

  addBreadcrumb(breadcrumb: ErrorTrackerBreadcrumb): void {
    activeTracker?.addBreadcrumb(breadcrumb);
  },

  captureException(error: unknown, context?: CaptureErrorContext): string | undefined {
    if (!activeTracker?.enabled) return undefined;
    return activeTracker.captureException(error, context);
  },

  installGlobalHandlers(target?: GlobalErrorHandlerTarget): () => void {
    return activeTracker ? activeTracker.installGlobalHandlers(target) : () => {};
  },

  flush(timeoutMs?: number): Promise<boolean> {
    return activeTracker ? activeTracker.flush(timeoutMs) : Promise.resolve(true);
  },

  close(timeoutMs?: number): Promise<boolean> {
    return activeTracker ? activeTracker.close(timeoutMs) : Promise.resolve(true);
  },
};

export async function initErrorTracking(
  siteMeta: SiteMetaErrorTrackingSource | undefined,
  options?: ErrorTrackerOptions,
): Promise<void> {
  if (initialized) return;
  const dsn = siteMeta?.errorTracking?.dsn?.trim();
  if (!dsn) return;
  initialized = true;
  try {
    const { initErrorTrackerFromSiteMeta } = await import('@memoh/api-sdk/error-tracking');
    const tracker = initErrorTrackerFromSiteMeta(siteMeta, options);
    if (!tracker.enabled) {
      initialized = false;
      return;
    }
    activeTracker = tracker;
    if (pendingPrincipal) {
      tracker.setPrincipal(pendingPrincipal);
    }
    uninstallGlobal = tracker.installGlobalHandlers();
  } catch {
    initialized = false;
  }
}

export function setErrorTrackingPrincipal(principal: ErrorTrackerPrincipal | null): void {
  pendingPrincipal = principal;
  activeTracker?.setPrincipal(principal);
}

export function teardownErrorTracking(): void {
  uninstallGlobal?.();
  uninstallGlobal = null;
  activeTracker = null;
  pendingPrincipal = null;
  initialized = false;
}
