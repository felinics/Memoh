import {
  BrowserClient,
  Scope,
  defaultStackParser,
  makeFetchTransport,
} from "@sentry/browser";
import { MemohApiError } from "./errors.js";
import {
  createNoopErrorTracker,
  scrubErrorEvent,
  type CaptureErrorContext,
  type ErrorTracker,
  type ErrorTrackerBreadcrumb,
  type ErrorTrackerOptions,
  type ErrorTrackerPrincipal,
  type ErrorTrackerTransportFactory,
  type ErrorTrackingInitConfig,
  type GlobalErrorHandlerTarget,
  type SiteMetaErrorTrackingSource,
} from "./error-tracking-core.js";

export * from "./error-tracking-core.js";

const trackerScopes = /* @__PURE__ */ new WeakMap<ErrorTracker, Scope>();

export function createErrorTracker(
  config?: ErrorTrackingInitConfig | null,
  options?: ErrorTrackerOptions,
): ErrorTracker {
  const dsn = nonEmpty(config?.dsn);
  if (!dsn) {
    return createNoopErrorTracker();
  }

  const pathRedactors = options?.pathRedactors ? [...options.pathRedactors] : undefined;

  const clientOptions: ConstructorParameters<typeof BrowserClient>[0] = {
    dsn,
    environment: nonEmpty(config?.environment) ?? nonEmpty(options?.environment),
    release: nonEmpty(config?.release) ?? nonEmpty(options?.release),
    sampleRate: resolveSampleRate(config?.sampleRate, options?.sampleRate),
    dataCollection: {
      userInfo: false,
      cookies: false,
      httpHeaders: false,
      httpBodies: [],
      urlQueryParams: false,
      stackFrameVariables: false,
    },
    attachStacktrace: true,
    integrations: [],
    stackParser: defaultStackParser,
    transport: resolveTransportFactory(options?.transport),
    transportOptions: options?.transportOptions,
    beforeSend(event, hint) {
      const scrubbed = scrubErrorEvent(event, { pathRedactors });
      if (!scrubbed) {
        return null;
      }
      return options?.beforeSend ? options.beforeSend(scrubbed, hint) : scrubbed;
    },
  };

  let client: BrowserClient;
  try {
    client = new BrowserClient(clientOptions);
  } catch {
    return createNoopErrorTracker();
  }

  const scope = new Scope();
  scope.setClient(client);
  client.init();
  const capturedErrors = new WeakSet<object>();

  const tracker: ErrorTracker = {
    enabled: true,

    setPrincipal(principal: ErrorTrackerPrincipal | null): void {
      if (principal === null) {
        scope.setUser(null);
        scope.setTag("tenant.id", undefined);
        scope.setTag("auth.plane", undefined);
        return;
      }

      const actorId = nonEmpty(principal.actorId);
      scope.setUser(actorId ? { id: actorId } : null);
      scope.setTag("tenant.id", nonEmpty(principal.teamId));
      scope.setTag("auth.plane", nonEmpty(principal.plane));
    },

    addBreadcrumb(breadcrumb: ErrorTrackerBreadcrumb): void {
      scope.addBreadcrumb({
        timestamp: Date.now() / 1000,
        ...breadcrumb,
      });
    },

    captureException(error: unknown, context?: CaptureErrorContext): string | undefined {
      if (typeof error === "object" && error !== null) {
        if (capturedErrors.has(error)) {
          return undefined;
        }
        capturedErrors.add(error);
      }
      return scope.captureException(error, {
        mechanism: context?.mechanism,
        captureContext: (captureScope) => {
          if (context?.level) {
            captureScope.setLevel(context.level);
          }
          if (context?.tags) {
            captureScope.setTags({ ...context.tags });
          }
          if (context?.contexts) {
            for (const [key, value] of Object.entries(context.contexts)) {
              captureScope.setContext(key, value);
            }
          }
          if (context?.fingerprint) {
            captureScope.setFingerprint([...context.fingerprint]);
          }
          if (context?.extra) {
            captureScope.setExtras({ ...context.extra });
          }
          return captureScope;
        },
      });
    },

    installGlobalHandlers(target?: GlobalErrorHandlerTarget): () => void {
      const resolvedTarget = target ?? resolveDefaultEventTarget();
      if (!resolvedTarget) {
        return noop;
      }

      let active = true;

      const onError = (event: unknown): void => {
        const extracted = extractGlobalErrorEvent(event);
        if (extracted === undefined) {
          return;
        }
        tracker.captureException(extracted, {
          mechanism: { type: "onerror", handled: false },
        });
      };

      const onUnhandledRejection = (event: unknown): void => {
        const reason = extractUnhandledRejectionReason(event);
        if (isNonFatalApiError(reason)) {
          return;
        }
        tracker.captureException(reason, {
          mechanism: { type: "onunhandledrejection", handled: false },
        });
      };

      resolvedTarget.addEventListener("error", onError);
      resolvedTarget.addEventListener("unhandledrejection", onUnhandledRejection);

      return () => {
        if (!active) {
          return;
        }
        active = false;
        resolvedTarget.removeEventListener("error", onError);
        resolvedTarget.removeEventListener("unhandledrejection", onUnhandledRejection);
      };
    },

    async flush(timeoutMs?: number): Promise<boolean> {
      return Boolean(await client.flush(timeoutMs));
    },

    async close(timeoutMs?: number): Promise<boolean> {
      return Boolean(await client.close(timeoutMs));
    },
  };

  trackerScopes.set(tracker, scope);
  return tracker;
}

export function initErrorTrackerFromSiteMeta(
  meta: SiteMetaErrorTrackingSource | null | undefined,
  options?: ErrorTrackerOptions,
): ErrorTracker {
  const tracker = createErrorTracker(meta?.errorTracking ?? null, options);
  if (!tracker.enabled) {
    return tracker;
  }

  const scope = trackerScopes.get(tracker);
  if (scope) {
    const edition = nonEmpty(meta?.edition);
    const cellId = nonEmpty(meta?.cellId);
    if (edition) {
      scope.setTag("edition", edition);
    }
    if (cellId) {
      scope.setTag("cell_id", cellId);
    }
  }
  return tracker;
}

function noop(): void {}

function isNonFatalApiError(err: unknown): boolean {
  if (!(err instanceof MemohApiError)) {
    return false;
  }
  if (err.kind === "canceled" || err.kind === "network") {
    return true;
  }
  return err.status < 500;
}

function resolveSampleRate(configRate: number | undefined, optionRate: number | undefined): number {
  const candidate = optionRate ?? configRate;
  if (typeof candidate !== "number" || !Number.isFinite(candidate) || candidate <= 0) {
    return 1.0;
  }
  return candidate > 1 ? 1.0 : candidate;
}

function resolveTransportFactory(
  transport: ErrorTrackerOptions["transport"],
): ErrorTrackerTransportFactory {
  if (typeof transport === "function") {
    return transport;
  }
  if (transport && typeof transport === "object") {
    return () => transport;
  }
  return makeFetchTransport;
}

function resolveDefaultEventTarget(): GlobalErrorHandlerTarget | undefined {
  if (typeof globalThis === "undefined") {
    return undefined;
  }
  const candidate = globalThis as unknown as Partial<GlobalErrorHandlerTarget>;
  if (
    typeof candidate.addEventListener === "function" &&
    typeof candidate.removeEventListener === "function"
  ) {
    return candidate as GlobalErrorHandlerTarget;
  }
  return undefined;
}

function extractGlobalErrorEvent(event: unknown): unknown {
  if (typeof event === "object" && event !== null) {
    const record = event as { error?: unknown; message?: unknown };
    if (record.error !== undefined) {
      return record.error;
    }
    if (typeof record.message === "string" && record.message.trim().length > 0) {
      return new Error(record.message);
    }
  }
  return event;
}

function extractUnhandledRejectionReason(event: unknown): unknown {
  if (typeof event === "object" && event !== null && "reason" in event) {
    return (event as { reason?: unknown }).reason;
  }
  return event;
}

function nonEmpty(value: string | null | undefined): string | undefined {
  if (!value) {
    return undefined;
  }
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}
