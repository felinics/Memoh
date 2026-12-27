import {
  addBreadcrumb as addSentryBreadcrumb,
  breadcrumbsIntegration,
  browserApiErrorsIntegration,
  browserSessionIntegration,
  consoleIntegration,
  cultureContextIntegration,
  dedupeIntegration,
  defaultStackParser,
  eventFiltersIntegration,
  functionToStringIntegration,
  getClient,
  getCurrentScope,
  getIsolationScope,
  httpContextIntegration,
  init,
  linkedErrorsIntegration,
  makeFetchTransport,
  type BrowserOptions,
  type Scope,
} from "@sentry/browser";
import { MemohApiError } from "./errors.js";
import {
  SAFE_UI_QUERY_KEYS,
  createNoopErrorTracker,
  resolveReplaySampleRate,
  resolveSafeSentryTunnel,
  scrubBreadcrumb,
  scrubErrorEvent,
  scrubReplayEvent,
  type CaptureErrorContext,
  type ErrorTracker,
  type ErrorTrackerBreadcrumb,
  type ErrorTrackerOptions,
  type ErrorTrackerPrincipal,
  type ErrorTrackingInitConfig,
  type ErrorTrackingSource,
  type GlobalErrorHandlerTarget,
} from "./error-tracking-core.js";
import { registerClientPathRedactors } from "./error-tracking-redactors.js";

export {
  MEMOH_SENTRY_BUNDLE_DEFINES,
  MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS,
  SAFE_UI_QUERY_KEYS,
  createErrorTrackingInterceptor,
  createLazyErrorTracker,
  createMemohSentryBundleDefines,
  createNoopErrorTracker,
  createReactRootErrorHandlers,
  resolveReplaySampleRate,
  resolveSafeSentryTunnel,
  scrubBreadcrumb,
  scrubErrorEvent,
  scrubReplayEvent,
  scrubReplayRecordingEvent,
  type AttachReplayIntegrationOptions,
  type CaptureErrorContext,
  type ErrorBoundaryMetadata,
  type ErrorBoundaryMetadataCarrier,
  type ErrorExceptionMechanism,
  type ErrorTracker,
  type ErrorTrackerBreadcrumb,
  type ErrorTrackerEnvelope,
  type ErrorTrackerEnvelopeItem,
  type ErrorTrackerEnvelopeItemHeader,
  type ErrorTrackerEvent,
  type ErrorTrackerEventHint,
  type ErrorTrackerEventRequest,
  type ErrorTrackerOptions,
  type ErrorTrackerPrincipal,
  type ErrorTrackerQueryParams,
  type ErrorTrackerSeverityLevel,
  type ErrorTrackerTransport,
  type ErrorTrackerTransportFactory,
  type ErrorTrackerTransportOptions,
  type ErrorTrackerTransportResponse,
  type ErrorTrackingInitConfig,
  type ErrorTrackingReplayModule,
  type ErrorTrackingReplayOptions,
  type ErrorTrackingRuntimeModule,
  type ErrorTrackingSource,
  type GlobalErrorHandlerTarget,
  type LazyErrorTrackerController,
  type LazyErrorTrackerOptions,
  type MemohSentryBundleDefineOptions,
  type MemohSentryBundleDefines,
  type ReactErrorInfo,
  type ReactRootErrorHandlers,
  type ReplayRecordingEventLike,
  type ScrubErrorEventOptions,
} from "./error-tracking-core.js";

declare const __SENTRY_RELEASE__: string | undefined;

interface StoppableIntegration {
  stop?: (options?: { flush?: boolean }) => Promise<void> | void;
}

type BoundClient = NonNullable<ReturnType<typeof getClient>>;

const SCRIPT_ERROR_PATTERN = /^Script error\.?$/i;

const closingClients = /* @__PURE__ */ new WeakSet<BoundClient>();
const trackerScopes = /* @__PURE__ */ new WeakMap<ErrorTracker, Scope>();

export function createErrorTracker(
  config?: ErrorTrackingInitConfig | null,
  options?: ErrorTrackerOptions,
): ErrorTracker {
  const dsn = nonEmpty(config?.dsn);
  if (!dsn) {
    return createNoopErrorTracker();
  }

  const existingClient = getClient();
  if (!existingClient || closingClients.has(existingClient)) {
    getCurrentScope().setClient(undefined);
    resetScope(getCurrentScope());
    resetScope(getIsolationScope());
  }

  const pathRedactors = options?.pathRedactors ? [...options.pathRedactors] : undefined;
  const replaysSessionSampleRate = resolveReplaySampleRate(
    config?.replaySessionSampleRate,
    options?.replaySessionSampleRate,
  );
  const replaysOnErrorSampleRate = resolveReplaySampleRate(
    config?.replayOnErrorSampleRate,
    options?.replayOnErrorSampleRate,
  );
  const hasReplayRates = replaysSessionSampleRate > 0 || replaysOnErrorSampleRate > 0;
  const tunnel =
    resolveSafeSentryTunnel(options?.tunnel) ?? resolveSafeSentryTunnel(config?.tunnel);

  const initOptions: BrowserOptions = {
    dsn,
    ...(tunnel ? { tunnel } : {}),
    environment: nonEmpty(config?.environment) ?? nonEmpty(options?.environment),
    release: resolveRelease(config?.release, options?.release),
    sampleRate: resolveSampleRate(config?.sampleRate, options?.sampleRate),
    ...(hasReplayRates ? { replaysSessionSampleRate, replaysOnErrorSampleRate } : {}),
    tracePropagationTargets: [],
    dataCollection: {
      userInfo: false,
      cookies: false,
      httpHeaders: false,
      httpBodies: [],
      urlQueryParams: { allow: [...SAFE_UI_QUERY_KEYS] },
      stackFrameVariables: false,
    },
    attachStacktrace: true,
    defaultIntegrations: false,
    integrations: [
      eventFiltersIntegration(),
      functionToStringIntegration(),
      browserApiErrorsIntegration(),
      breadcrumbsIntegration({
        dom: false,
        history: true,
        fetch: false,
        xhr: false,
      }),
      consoleIntegration(),
      linkedErrorsIntegration(),
      dedupeIntegration(),
      httpContextIntegration(),
      cultureContextIntegration(),
      browserSessionIntegration(),
    ],
    stackParser: defaultStackParser,
    transport: resolveTransportFactory(options?.transport),
    transportOptions: options?.transportOptions as BrowserOptions["transportOptions"],
    beforeBreadcrumb(breadcrumb) {
      return scrubBreadcrumb(breadcrumb, { pathRedactors });
    },
    beforeSend(event, hint) {
      const scrubbed = scrubErrorEvent(event, { pathRedactors });
      if (!scrubbed) {
        return null;
      }
      if (!options?.beforeSend) {
        return scrubbed;
      }
      return options.beforeSend(scrubbed, hint) as ReturnType<
        NonNullable<BrowserOptions["beforeSend"]>
      >;
    },
  };

  let client: BoundClient | undefined;
  try {
    client = init(initOptions);
  } catch {
    return createNoopErrorTracker();
  }

  if (!client || !client.getDsn() || !client.getTransport()) {
    if (client && getCurrentScope().getClient() === client) {
      getCurrentScope().setClient(undefined);
    }
    return createNoopErrorTracker();
  }

  registerClientPathRedactors(client, pathRedactors);
  client.addEventProcessor((event) => {
    if (event.type === "replay_event") {
      return scrubReplayEvent(event, { pathRedactors });
    }
    return event;
  });

  const currentScope = getCurrentScope();
  const isolationScope = getIsolationScope();
  const app = nonEmpty(options?.app);
  if (app) {
    isolationScope.setTag("app", app);
  }

  const capturedErrors = new WeakSet<object>();
  let closed = false;

  const isActive = (): boolean => !closed && currentScope.getClient() === client;

  const tracker: ErrorTracker = {
    get enabled(): boolean {
      return isActive();
    },

    setPrincipal(principal: ErrorTrackerPrincipal | null): void {
      if (!isActive()) {
        return;
      }
      if (principal === null) {
        isolationScope.setUser(null);
        unsetScopeTag(isolationScope, "tenant.id");
        unsetScopeTag(isolationScope, "auth.plane");
        return;
      }

      const actorId = nonEmpty(principal.actorId);
      isolationScope.setUser(actorId ? { id: actorId } : null);
      setOrUnsetScopeTag(isolationScope, "tenant.id", nonEmpty(principal.tenantId));
      setOrUnsetScopeTag(isolationScope, "auth.plane", nonEmpty(principal.plane));
    },

    addBreadcrumb(breadcrumb: ErrorTrackerBreadcrumb): void {
      if (!isActive()) {
        return;
      }
      addSentryBreadcrumb({
        timestamp: Date.now() / 1000,
        ...breadcrumb,
      });
    },

    captureException(error: unknown, context?: CaptureErrorContext): string | undefined {
      if (!isActive()) {
        return undefined;
      }
      if (typeof error === "object" && error !== null) {
        if (capturedErrors.has(error)) {
          return undefined;
        }
        capturedErrors.add(error);
      }
      return currentScope.captureException(error, {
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
      if (closed) {
        return true;
      }
      closed = true;
      closingClients.add(client);

      let replayStopPromise: Promise<void> | undefined;
      const replay = client.getIntegrationByName("Replay") as StoppableIntegration | undefined;
      if (replay) {
        if (typeof replay.stop === "function") {
          try {
            const maybePromise = replay.stop({ flush: false });
            if (maybePromise) {
              replayStopPromise = Promise.resolve(maybePromise).catch(() => {
                // Ignore replay shutdown errors so client close always completes.
              });
            }
          } catch {
            // Ignore synchronous replay shutdown errors so client close always completes.
          }
        }
        // Reset replay module singleton guard so subsequent browser-mode re-init succeeds.
        try {
          (replay as Record<string, unknown>)["_isInitialized"] = false;
        } catch {
          // Ignore if integration does not expose mutable initialization state.
        }
      }

      // Start flushing queued envelopes before detaching so synchronous teardown()
      // immediately clears the bound client and scopes without racing re-init.
      const closePromise = client.close(timeoutMs);
      if (getCurrentScope().getClient() === client) {
        getCurrentScope().setClient(undefined);
        resetScope(getCurrentScope());
        resetScope(getIsolationScope());
      }

      if (replayStopPromise) {
        await replayStopPromise;
      }
      return Boolean(await closePromise);
    },
  };

  trackerScopes.set(tracker, isolationScope);
  return tracker;
}

export function initErrorTracker(
  source: ErrorTrackingSource | null | undefined,
  options?: ErrorTrackerOptions,
): ErrorTracker {
  const tracker = createErrorTracker(source?.errorTracking ?? null, options);
  if (!tracker.enabled) {
    return tracker;
  }

  const scope = trackerScopes.get(tracker);
  if (scope) {
    const edition = nonEmpty(source?.edition);
    const cellId = nonEmpty(source?.cellId);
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

function resolveRelease(
  configRelease: string | undefined,
  optionRelease: string | undefined,
): string | undefined {
  return nonEmpty(optionRelease) ?? resolveCompileTimeRelease() ?? nonEmpty(configRelease);
}

function resolveCompileTimeRelease(): string | undefined {
  try {
    return typeof __SENTRY_RELEASE__ === "string" ? nonEmpty(__SENTRY_RELEASE__) : undefined;
  } catch {
    return undefined;
  }
}

function setOrUnsetScopeTag(scope: Scope, key: string, value: string | undefined): void {
  if (value === undefined) {
    unsetScopeTag(scope, key);
    return;
  }
  scope.setTag(key, value);
}

function unsetScopeTag(scope: Scope, key: string): void {
  scope.setTag(key, undefined);
  delete scope.getScopeData().tags[key];
}

function resetScope(scope: Scope): void {
  const data = scope.getScopeData();
  for (const key of Object.keys(data.tags)) {
    delete data.tags[key];
  }
  for (const key of Object.keys(data.extra)) {
    delete data.extra[key];
  }
  for (const key of Object.keys(data.contexts)) {
    scope.setContext(key, null);
  }
  for (const key of Object.keys(data.attributes)) {
    scope.removeAttribute(key);
  }
  scope.setUser({});
  scope.setSession(undefined);
  scope.setFingerprint([]);
  scope.setTransactionName(undefined);
  scope.clearBreadcrumbs();
  scope.clearAttachments();
}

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
): NonNullable<BrowserOptions["transport"]> {
  if (typeof transport === "function") {
    return transport as unknown as NonNullable<BrowserOptions["transport"]>;
  }
  if (transport && typeof transport === "object") {
    return (() => transport) as unknown as NonNullable<BrowserOptions["transport"]>;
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
  if (event == null) {
    return undefined;
  }
  if (event instanceof Error) {
    return event;
  }
  if (typeof event === "object") {
    const record = event as { error?: unknown; message?: unknown };
    if (record.error != null) {
      return record.error;
    }
    if (typeof record.message === "string") {
      const message = record.message.trim();
      if (message.length === 0 || SCRIPT_ERROR_PATTERN.test(message)) {
        return undefined;
      }
      return new Error(message);
    }
    if ("error" in record || "message" in record) {
      return undefined;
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
