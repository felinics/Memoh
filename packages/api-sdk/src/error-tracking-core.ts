import type { Interceptor, StreamResponse } from "@connectrpc/connect";
import { type MemohApiError, parseApiError } from "./errors.js";

export {
  MEMOH_SENTRY_BUNDLE_DEFINES,
  MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS,
  createMemohSentryBundleDefines,
  type MemohSentryBundleDefineOptions,
  type MemohSentryBundleDefines,
} from "./build-options.js";

const REDACTED = "[REDACTED]";
const TRACE_ID_HEX_PATTERN = /^[0-9a-f]{32}$/i;
const ALL_ZERO_TRACE_ID = /^0{32}$/;
const BEARER_PATTERN = /Bearer\s+[^\s"'<>]+/gi;
const QUERY_IN_TEXT_PATTERN = /\?[^\s"'<>#]+/g;
const URL_FRAGMENT_IN_TEXT_PATTERN = /((?:https?:\/\/|\/|\?)[^\s"'<>#]*)#([^\s"'<>]+)/g;
const FRAGMENT_PARAMS_IN_TEXT_PATTERN = /#[^\s"'<>?]*=[^\s"'<>?]*/g;

export const SAFE_UI_QUERY_KEYS = Object.freeze([
  "tab",
  "subtab",
  "view",
  "mode",
  "range",
  "window",
  "period",
  "status",
  "kind",
  "severity",
  "type",
  "provider",
  "sort",
  "order",
  "dir",
  "page",
  "page_size",
  "limit",
  "locale",
  "lang",
  "step",
  "section",
  "filter",
  "category",
  "plane",
] as const);

const SAFE_UI_QUERY_KEY_SET: ReadonlySet<string> = new Set(SAFE_UI_QUERY_KEYS);
const SAFE_UI_QUERY_VALUE_PATTERN = /^[a-zA-Z0-9._:-]{1,40}$/;
const SAFE_QUERY_KEY_PATTERN = /^[a-zA-Z0-9_-]{1,40}$/;
const SAFE_HASH_ROUTE_PATTERN = /^\/?settings(?:\/[a-z0-9-]{1,32})?$/i;
const REDACTED_FRAGMENT_PATTERN = /^[a-z0-9_-]{1,12}\[REDACTED\]$/;
const MALFORMED_PERCENT_ESCAPE_PATTERN = /%(?![0-9a-fA-F]{2})/;
const VALID_TUNNEL_HOST_LABEL_PATTERN = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$/;
const TUNNEL_DIGITS_ONLY_PATTERN = /^[0-9]+$/;
const MAX_TUNNEL_HOST_LENGTH = 253;
const MIN_TUNNEL_PORT = 1;
const MAX_TUNNEL_PORT = 65535;

const DEFAULT_MAX_BUFFERED_EXCEPTIONS = 20;
const DEFAULT_MAX_BUFFERED_BREADCRUMBS = 30;

const URL_DATA_KEYS = new Set(["url", "from", "to"]);
const SPAN_URL_DATA_KEYS = new Set(["url", "from", "to", "name", "previous"]);

const SENSITIVE_TAG_TERMS = [
  "password",
  "secret",
  "token",
  "cookie",
  "authorization",
  "email",
  "otp",
  "totp",
  "credential",
  "dsn",
  "api_key",
  "private_key",
] as const;

const bufferingTrackers = /* @__PURE__ */ new WeakSet<ErrorTracker>();

export interface ErrorTrackingInitConfig {
  readonly dsn?: string;
  readonly environment?: string;
  readonly release?: string;
  readonly sampleRate?: number;
  readonly replaySessionSampleRate?: number;
  readonly replayOnErrorSampleRate?: number;
  readonly tunnel?: string;
}

export type ErrorTrackerSeverityLevel = "fatal" | "error" | "warning" | "log" | "info" | "debug";

export interface ErrorTrackerBreadcrumb {
  type?: string;
  level?: ErrorTrackerSeverityLevel;
  event_id?: string;
  category?: string;
  message?: string;
  data?: Record<string, unknown>;
  timestamp?: number;
}

export type ErrorTrackerQueryParams =
  | string
  | Record<string, string>
  | Array<[string, string]>;

export interface ErrorTrackerEventRequest {
  url?: string;
  query_string?: ErrorTrackerQueryParams;
  cookies?: unknown;
  headers?: unknown;
  data?: unknown;
  env?: unknown;
}

export interface ErrorTrackerEvent {
  type?: string;
  user?: { id?: string | number };
  request?: ErrorTrackerEventRequest;
  message?: string;
  logentry?: { message?: string };
  exception?: { values?: Array<{ value?: string }> };
  breadcrumbs?: ErrorTrackerBreadcrumb[];
  contexts?: Record<string, Record<string, unknown> | undefined>;
  tags?: Record<string, string | number | boolean | bigint | symbol | null | undefined>;
  extra?: Record<string, unknown>;
}

export interface ErrorTrackerEventHint {
  originalException?: unknown;
  syntheticException?: Error | null;
}

export interface ErrorTrackerTransportOptions {
  url?: string;
  headers?: Record<string, string>;
  fetchOptions?: RequestInit;
}

export interface ErrorTrackerTransportResponse {
  statusCode?: number;
  headers?: Record<string, string | null>;
}

export type ErrorTrackerEnvelopeItemHeader = Readonly<Record<string, unknown>> & {
  readonly type?: string;
};

export type ErrorTrackerEnvelopeItem = readonly [ErrorTrackerEnvelopeItemHeader, unknown];

export type ErrorTrackerEnvelope = readonly [
  Readonly<Record<string, unknown>>,
  readonly ErrorTrackerEnvelopeItem[],
];

export interface ErrorTrackerTransport {
  send(envelope: ErrorTrackerEnvelope): PromiseLike<ErrorTrackerTransportResponse>;
  flush(timeout?: number): PromiseLike<boolean>;
}

export type ErrorTrackerTransportFactory = (
  options: ErrorTrackerTransportOptions,
) => ErrorTrackerTransport;

export interface ScrubErrorEventOptions {
  readonly pathRedactors?: readonly RegExp[];
}

export interface ErrorTrackingSource {
  readonly edition?: string | null;
  readonly cellId?: string | null;
  readonly errorTracking?: ErrorTrackingInitConfig | null;
}

export interface ErrorTrackerOptions {
  readonly app?: string;
  readonly environment?: string;
  readonly release?: string;
  readonly sampleRate?: number;
  readonly replaySessionSampleRate?: number;
  readonly replayOnErrorSampleRate?: number;
  readonly tunnel?: string;
  readonly transport?: ErrorTrackerTransport | ErrorTrackerTransportFactory;
  readonly transportOptions?: Partial<ErrorTrackerTransportOptions>;
  readonly pathRedactors?: readonly RegExp[];
  readonly beforeSend?: (
    event: ErrorTrackerEvent,
    hint: ErrorTrackerEventHint,
  ) => ErrorTrackerEvent | PromiseLike<ErrorTrackerEvent | null> | null;
}

export interface ErrorTrackingReplayOptions {
  readonly extraBlockSelectors?: readonly string[];
  readonly extraUnmaskSelectors?: readonly string[];
  readonly extraUnblockSelectors?: readonly string[];
  readonly mask?: readonly string[];
  readonly ignore?: readonly string[];
  readonly stickySession?: boolean;
  readonly pathRedactors?: readonly RegExp[];
}

export interface AttachReplayIntegrationOptions extends ErrorTrackingReplayOptions {
  readonly replaySessionSampleRate?: number;
  readonly replayOnErrorSampleRate?: number;
}

export interface ErrorTrackingReplayModule {
  readonly attachReplayIntegration: (options?: AttachReplayIntegrationOptions) => boolean;
}

export interface LazyErrorTrackerOptions extends ErrorTrackerOptions {
  readonly loadReplay?: () => Promise<ErrorTrackingReplayModule>;
  readonly replayOptions?: ErrorTrackingReplayOptions;
  readonly maxBufferedExceptions?: number;
  readonly maxBufferedBreadcrumbs?: number;
}

export interface ErrorTrackerPrincipal {
  readonly actorId: string;
  readonly tenantId?: string;
  readonly plane?: string;
}

export interface ErrorExceptionMechanism {
  readonly type?: string;
  readonly handled?: boolean;
}

export interface CaptureErrorContext {
  readonly level?: ErrorTrackerSeverityLevel;
  readonly tags?: Readonly<Record<string, string | number | boolean>>;
  readonly contexts?: Readonly<Record<string, Record<string, unknown>>>;
  readonly fingerprint?: readonly string[];
  readonly mechanism?: ErrorExceptionMechanism;
  readonly extra?: Readonly<Record<string, unknown>>;
}

export interface GlobalErrorHandlerTarget {
  addEventListener(type: string, listener: (event: unknown) => void): void;
  removeEventListener(type: string, listener: (event: unknown) => void): void;
}

export interface ErrorBoundaryMetadata {
  readonly boundary?: string;
  readonly feature?: string;
  readonly tags?: Readonly<Record<string, string | number | boolean>>;
}

export interface ErrorBoundaryMetadataCarrier {
  readonly getErrorTrackingMetadata?: () => ErrorBoundaryMetadata | undefined;
  readonly errorTrackingMetadata?: ErrorBoundaryMetadata;
}

export interface ReactErrorInfo {
  readonly componentStack?: string;
  readonly errorBoundary?: unknown;
}

export interface ReactRootErrorHandlers {
  onUncaughtError(error: unknown, errorInfo?: ReactErrorInfo): void;
  onCaughtError(error: unknown, errorInfo?: ReactErrorInfo): void;
  onRecoverableError(error: unknown, errorInfo?: ReactErrorInfo): void;
}

export interface ErrorTracker {
  readonly enabled: boolean;
  setPrincipal(principal: ErrorTrackerPrincipal | null): void;
  addBreadcrumb(breadcrumb: ErrorTrackerBreadcrumb): void;
  captureException(error: unknown, context?: CaptureErrorContext): string | undefined;
  installGlobalHandlers(target?: GlobalErrorHandlerTarget): () => void;
  flush(timeoutMs?: number): Promise<boolean>;
  close(timeoutMs?: number): Promise<boolean>;
}

export interface ErrorTrackingRuntimeModule {
  readonly initErrorTracker: (
    source: ErrorTrackingSource | null | undefined,
    options?: ErrorTrackerOptions,
  ) => ErrorTracker;
}

export interface LazyErrorTrackerController {
  readonly tracker: ErrorTracker;
  init(
    source: ErrorTrackingSource | null | undefined,
    options?: ErrorTrackerOptions,
  ): Promise<void>;
  setPrincipal(principal: ErrorTrackerPrincipal | null): void;
  teardown(): void;
}

export interface ReplayRecordingEventLike {
  readonly type: number;
  readonly timestamp?: number;
  data?: unknown;
}

interface BufferedExceptionEntry {
  readonly error: unknown;
  readonly context?: CaptureErrorContext;
}

export function resolveReplaySampleRate(
  configRate: number | undefined,
  optionRate: number | undefined,
): number {
  const candidate = optionRate ?? configRate;
  if (typeof candidate !== "number" || !Number.isFinite(candidate) || candidate <= 0) {
    return 0;
  }
  return candidate > 1 ? 1 : candidate;
}

/**
 * Validates and normalizes an optional Sentry tunnel endpoint.
 * Accepts either a clean same-origin relative path starting with a single "/"
 * or an absolute https:// URL without userinfo, query string, fragment,
 * whitespace, control characters, or backslashes; rejects unsafe values as undefined.
 */
export function resolveSafeSentryTunnel(raw: string | null | undefined): string | undefined {
  if (typeof raw !== "string") {
    return undefined;
  }
  const trimmed = raw.trim();
  if (trimmed.length === 0) {
    return undefined;
  }
  if (hasWhitespaceOrControl(trimmed)) {
    return undefined;
  }
  if (trimmed.includes("?") || trimmed.includes("#") || trimmed.includes("\\")) {
    return undefined;
  }
  if (MALFORMED_PERCENT_ESCAPE_PATTERN.test(trimmed)) {
    return undefined;
  }
  if (trimmed.startsWith("/")) {
    if (trimmed.startsWith("//") || trimmed.includes("://")) {
      return undefined;
    }
    return trimmed;
  }
  if (!/^https:\/\/[^/]/i.test(trimmed)) {
    return undefined;
  }
  const afterScheme = trimmed.slice("https://".length);
  const slashIdx = afterScheme.indexOf("/");
  const authority = slashIdx >= 0 ? afterScheme.slice(0, slashIdx) : afterScheme;
  if (authority.includes("@") || !hasValidTunnelAuthority(authority)) {
    return undefined;
  }
  try {
    const parsed = new URL(trimmed);
    if (
      parsed.protocol !== "https:" ||
      parsed.hostname.length === 0 ||
      parsed.username.length > 0 ||
      parsed.password.length > 0 ||
      parsed.search.length > 0 ||
      parsed.hash.length > 0
    ) {
      return undefined;
    }
    return trimmed;
  } catch {
    return undefined;
  }
}

export function createNoopErrorTracker(): ErrorTracker {
  return {
    enabled: false,
    setPrincipal: noop,
    addBreadcrumb: noop,
    captureException: () => undefined,
    installGlobalHandlers: () => noop,
    flush: () => Promise.resolve(true),
    close: () => Promise.resolve(true),
  };
}

/**
 * Creates a zero-cost synchronous ErrorTracker proxy that stays Noop until
 * the bootstrap source provides a non-empty DSN, lazily loading the browser
 * tracking runtime (and optional replay module when replay rates are enabled)
 * on demand so entry bundles stay completely free of them.
 */
export function createLazyErrorTracker(
  loadRuntime: () => Promise<ErrorTrackingRuntimeModule>,
  defaultOptions?: LazyErrorTrackerOptions,
): LazyErrorTrackerController {
  const {
    loadReplay,
    replayOptions,
    maxBufferedExceptions: rawMaxExceptions,
    maxBufferedBreadcrumbs: rawMaxBreadcrumbs,
    ...defaultTrackerOptions
  } = defaultOptions ?? {};

  const maxBufferedExceptions = normalizeBufferLimit(
    rawMaxExceptions,
    DEFAULT_MAX_BUFFERED_EXCEPTIONS,
  );
  const maxBufferedBreadcrumbs = normalizeBufferLimit(
    rawMaxBreadcrumbs,
    DEFAULT_MAX_BUFFERED_BREADCRUMBS,
  );

  let activeTracker: ErrorTracker | null = null;
  let uninstallGlobal: (() => void) | null = null;
  let pendingPrincipal: ErrorTrackerPrincipal | null = null;
  let initialized = false;
  let buffering = true;
  let epoch = 0;

  const bufferedExceptions: BufferedExceptionEntry[] = [];
  let bufferedErrorObjects = new WeakSet<object>();
  const bufferedBreadcrumbs: ErrorTrackerBreadcrumb[] = [];

  function clearBuffers(): void {
    bufferedExceptions.length = 0;
    bufferedErrorObjects = new WeakSet<object>();
    bufferedBreadcrumbs.length = 0;
  }

  function setPrincipal(principal: ErrorTrackerPrincipal | null): void {
    pendingPrincipal = principal;
    activeTracker?.setPrincipal(principal);
  }

  const tracker: ErrorTracker = {
    get enabled(): boolean {
      return activeTracker?.enabled ?? false;
    },

    setPrincipal(principal: ErrorTrackerPrincipal | null): void {
      setPrincipal(principal);
    },

    addBreadcrumb(breadcrumb: ErrorTrackerBreadcrumb): void {
      if (activeTracker) {
        activeTracker.addBreadcrumb(breadcrumb);
        return;
      }
      if (!buffering || maxBufferedBreadcrumbs === 0) {
        return;
      }
      bufferedBreadcrumbs.push({
        timestamp: Date.now() / 1000,
        ...breadcrumb,
      });
      if (bufferedBreadcrumbs.length > maxBufferedBreadcrumbs) {
        bufferedBreadcrumbs.shift();
      }
    },

    captureException(error: unknown, context?: CaptureErrorContext): string | undefined {
      if (activeTracker?.enabled) {
        return activeTracker.captureException(error, context);
      }
      if (!buffering || maxBufferedExceptions === 0) {
        return undefined;
      }
      if (typeof error === "object" && error !== null) {
        if (bufferedErrorObjects.has(error)) {
          return undefined;
        }
        bufferedErrorObjects.add(error);
      }
      if (bufferedExceptions.length < maxBufferedExceptions) {
        bufferedExceptions.push({ error, context });
      }
      return undefined;
    },

    installGlobalHandlers(target?: GlobalErrorHandlerTarget): () => void {
      return activeTracker ? activeTracker.installGlobalHandlers(target) : noop;
    },

    flush(timeoutMs?: number): Promise<boolean> {
      return activeTracker ? activeTracker.flush(timeoutMs) : Promise.resolve(true);
    },

    close(timeoutMs?: number): Promise<boolean> {
      return activeTracker ? activeTracker.close(timeoutMs) : Promise.resolve(true);
    },
  };

  function setBuffering(next: boolean): void {
    buffering = next;
    if (next) {
      bufferingTrackers.add(tracker);
    } else {
      bufferingTrackers.delete(tracker);
    }
  }

  setBuffering(true);

  async function init(
    source: ErrorTrackingSource | null | undefined,
    options?: ErrorTrackerOptions,
  ): Promise<void> {
    if (initialized) {
      return;
    }
    const dsn = nonEmpty(source?.errorTracking?.dsn);
    if (!dsn) {
      setBuffering(false);
      clearBuffers();
      return;
    }
    initialized = true;
    const callEpoch = epoch;
    try {
      const runtime = await loadRuntime();
      if (callEpoch !== epoch) {
        return;
      }
      const mergedRedactors = [
        ...(defaultTrackerOptions.pathRedactors ?? []),
        ...(options?.pathRedactors ?? []),
      ];
      const mergedOptions: ErrorTrackerOptions = {
        ...defaultTrackerOptions,
        ...options,
        ...(mergedRedactors.length > 0 ? { pathRedactors: mergedRedactors } : {}),
      };
      const nextTracker = runtime.initErrorTracker(source, mergedOptions);
      if (callEpoch !== epoch) {
        void nextTracker.close(0);
        return;
      }
      if (!nextTracker.enabled) {
        initialized = false;
        setBuffering(false);
        clearBuffers();
        return;
      }
      activeTracker = nextTracker;
      setBuffering(false);
      if (pendingPrincipal) {
        nextTracker.setPrincipal(pendingPrincipal);
      }

      const crumbsToFlush = bufferedBreadcrumbs.splice(0, bufferedBreadcrumbs.length);
      for (const crumb of crumbsToFlush) {
        nextTracker.addBreadcrumb(crumb);
      }

      const exceptionsToFlush = bufferedExceptions.splice(0, bufferedExceptions.length);
      bufferedErrorObjects = new WeakSet<object>();
      for (const entry of exceptionsToFlush) {
        nextTracker.captureException(entry.error, entry.context);
      }

      uninstallGlobal = nextTracker.installGlobalHandlers();

      const replaySessionSampleRate = resolveReplaySampleRate(
        source?.errorTracking?.replaySessionSampleRate,
        mergedOptions.replaySessionSampleRate,
      );
      const replayOnErrorSampleRate = resolveReplaySampleRate(
        source?.errorTracking?.replayOnErrorSampleRate,
        mergedOptions.replayOnErrorSampleRate,
      );
      if (loadReplay && (replaySessionSampleRate > 0 || replayOnErrorSampleRate > 0)) {
        try {
          const replayModule = await loadReplay();
          if (callEpoch === epoch && activeTracker === nextTracker && nextTracker.enabled) {
            const combinedReplayRedactors = [
              ...mergedRedactors,
              ...(replayOptions?.pathRedactors ?? []),
            ];
            replayModule.attachReplayIntegration({
              ...replayOptions,
              ...(combinedReplayRedactors.length > 0
                ? { pathRedactors: combinedReplayRedactors }
                : {}),
              replaySessionSampleRate,
              replayOnErrorSampleRate,
            });
          }
        } catch {
          // Optional replay loading must never disrupt active error tracking.
        }
      }
    } catch {
      if (callEpoch === epoch) {
        initialized = false;
        setBuffering(false);
        clearBuffers();
      }
    }
  }

  function teardown(): void {
    epoch += 1;
    uninstallGlobal?.();
    uninstallGlobal = null;
    const prevTracker = activeTracker;
    activeTracker = null;
    pendingPrincipal = null;
    initialized = false;
    clearBuffers();
    setBuffering(true);
    if (prevTracker) {
      void prevTracker.close(0);
    }
  }

  return {
    tracker,
    init,
    setPrincipal,
    teardown,
  };
}

export function createErrorTrackingInterceptor(tracker: ErrorTracker): Interceptor {
  return (next) => async (req) => {
    if (!tracker.enabled && !bufferingTrackers.has(tracker)) {
      return await next(req);
    }

    const procedure = resolveProcedureName(req);

    try {
      const res = await next(req);
      const requestId = nonEmpty(res.header?.get("x-request-id"));
      const traceId = nonEmpty(res.header?.get("x-trace-id"));
      recordRpcBreadcrumb(tracker, procedure, 200, "ok", requestId, traceId, "info");

      if (res.stream) {
        return wrapStreamResponse(res, tracker, procedure);
      }
      return res;
    } catch (err) {
      handleRpcError(tracker, procedure, err);
      throw err;
    }
  };
}

export function createReactRootErrorHandlers(tracker: ErrorTracker): ReactRootErrorHandlers {
  return {
    onUncaughtError(error: unknown, errorInfo?: ReactErrorInfo): void {
      tracker.captureException(error, {
        mechanism: { type: "react.uncaught_error", handled: false },
        contexts: buildReactContext(errorInfo),
      });
    },

    onCaughtError(error: unknown, errorInfo?: ReactErrorInfo): void {
      const boundaryTags = extractBoundaryTags(errorInfo?.errorBoundary);
      tracker.captureException(error, {
        mechanism: { type: "react.caught_error", handled: true },
        contexts: buildReactContext(errorInfo),
        ...(boundaryTags ? { tags: boundaryTags } : {}),
      });
    },

    onRecoverableError(error: unknown, errorInfo?: ReactErrorInfo): void {
      const message =
        error instanceof Error
          ? nonEmpty(error.message) ?? "recoverable react error"
          : typeof error === "string"
            ? nonEmpty(error) ?? "recoverable react error"
            : "recoverable react error";

      const data: Record<string, string> = {};
      if (typeof errorInfo?.componentStack === "string" && errorInfo.componentStack.length > 0) {
        data.componentStack = errorInfo.componentStack;
      }

      tracker.addBreadcrumb({
        type: "default",
        category: "react.recoverable",
        level: "warning",
        message,
        ...(Object.keys(data).length > 0 ? { data } : {}),
      });
    },
  };
}

export function scrubBreadcrumb<T extends ErrorTrackerBreadcrumb>(
  breadcrumb: T,
  options?: ScrubErrorEventOptions,
): T {
  const pathRedactors = options?.pathRedactors;
  const next: T = { ...breadcrumb };
  if (typeof next.message === "string") {
    next.message = scrubText(next.message, pathRedactors);
  }
  if (next.data && typeof next.data === "object") {
    next.data = scrubDataRecord(next.data, pathRedactors, URL_DATA_KEYS, scrubBreadcrumbUrl);
  }
  return next;
}

export function scrubErrorEvent<T extends ErrorTrackerEvent>(
  event: T,
  options?: ScrubErrorEventOptions,
): T {
  scrubCommonEventFields(event, options?.pathRedactors);
  return event;
}

export function scrubReplayEvent<T extends ErrorTrackerEvent>(
  event: T,
  options?: ScrubErrorEventOptions,
): T {
  const pathRedactors = options?.pathRedactors;
  scrubCommonEventFields(event, pathRedactors);
  const record = event as { urls?: unknown };
  if (Array.isArray(record.urls)) {
    record.urls = record.urls.map((entry) =>
      typeof entry === "string" ? scrubUrl(entry, pathRedactors) : String(entry),
    );
  }
  return event;
}

export function scrubReplayRecordingEvent<T extends ReplayRecordingEventLike>(
  event: T,
  options?: ScrubErrorEventOptions,
): T {
  const pathRedactors = options?.pathRedactors;
  if (!event || typeof event !== "object" || !event.data || typeof event.data !== "object") {
    return event;
  }

  // rrweb Meta event (type === 4) captures raw location.href directly.
  if (event.type === 4) {
    const meta = event.data as Record<string, unknown>;
    if (typeof meta.href === "string") {
      return {
        ...event,
        data: {
          ...meta,
          href: scrubUrl(meta.href, pathRedactors),
        },
      };
    }
    return event;
  }

  // Custom Replay frame events (type === 5): breadcrumb, performanceSpan, options, etc.
  if (event.type !== 5) {
    return event;
  }

  const customData = event.data as { tag?: unknown; payload?: unknown };
  const tag = customData.tag;
  if (tag === "options") {
    return event;
  }

  const payload = customData.payload;
  if (!payload || typeof payload !== "object") {
    return event;
  }

  if (tag === "breadcrumb") {
    const frame = payload as Record<string, unknown>;
    const nextFrame: Record<string, unknown> = { ...frame };
    if (typeof nextFrame.message === "string") {
      nextFrame.message = scrubText(nextFrame.message, pathRedactors);
    }
    if (nextFrame.data && typeof nextFrame.data === "object") {
      nextFrame.data = scrubDataRecord(
        nextFrame.data as Record<string, unknown>,
        pathRedactors,
        URL_DATA_KEYS,
      );
    }
    return {
      ...event,
      data: {
        ...customData,
        payload: nextFrame,
      },
    };
  }

  if (tag === "performanceSpan") {
    const span = payload as Record<string, unknown>;
    const nextSpan: Record<string, unknown> = { ...span };
    if (typeof nextSpan.description === "string") {
      nextSpan.description = scrubUrl(nextSpan.description, pathRedactors);
    }
    if (nextSpan.data && typeof nextSpan.data === "object") {
      nextSpan.data = scrubDataRecord(
        nextSpan.data as Record<string, unknown>,
        pathRedactors,
        SPAN_URL_DATA_KEYS,
      );
    }
    return {
      ...event,
      data: {
        ...customData,
        payload: nextSpan,
      },
    };
  }

  return {
    ...event,
    data: {
      ...customData,
      payload: scrubDataRecord(payload as Record<string, unknown>, pathRedactors, URL_DATA_KEYS),
    },
  };
}

function scrubCommonEventFields(
  event: ErrorTrackerEvent,
  pathRedactors: readonly RegExp[] | undefined,
): void {
  if (event.user) {
    const rawId = event.user.id;
    const id =
      typeof rawId === "string"
        ? nonEmpty(rawId)
        : typeof rawId === "number"
          ? String(rawId)
          : undefined;
    if (id) {
      event.user = { id };
    } else {
      delete event.user;
    }
  }

  if (event.request) {
    delete event.request.cookies;
    delete event.request.headers;
    delete event.request.data;
    delete event.request.env;
    if (typeof event.request.url === "string") {
      event.request.url = scrubUrl(event.request.url, pathRedactors);
    }
    if (event.request.query_string !== undefined) {
      event.request.query_string = scrubQueryParams(event.request.query_string, pathRedactors);
    }
  }

  if (typeof event.message === "string") {
    event.message = scrubText(event.message, pathRedactors);
  }
  if (typeof event.logentry?.message === "string") {
    event.logentry.message = scrubText(event.logentry.message, pathRedactors);
  }
  if (Array.isArray(event.exception?.values)) {
    for (const ex of event.exception.values) {
      if (typeof ex.value === "string") {
        ex.value = scrubText(ex.value, pathRedactors);
      }
    }
  }

  if (Array.isArray(event.breadcrumbs)) {
    event.breadcrumbs = event.breadcrumbs.map((crumb) => scrubBreadcrumb(crumb, { pathRedactors }));
  }

  const reactCtx = event.contexts?.react;
  if (reactCtx && typeof reactCtx.componentStack === "string") {
    event.contexts = {
      ...event.contexts,
      react: {
        ...reactCtx,
        componentStack: scrubText(reactCtx.componentStack, pathRedactors),
      },
    };
  }

  if (event.tags) {
    for (const [key, value] of Object.entries(event.tags)) {
      if (value === undefined) {
        delete event.tags[key];
      } else if (isSensitiveTagKey(key)) {
        event.tags[key] = REDACTED;
      } else if (typeof value === "string") {
        event.tags[key] = scrubText(value, pathRedactors);
      }
    }
  }

  if (event.extra) {
    const active = new WeakSet<object>();
    active.add(event.extra);
    for (const [key, value] of Object.entries(event.extra)) {
      if (value === undefined) {
        delete event.extra[key];
      } else if (isSensitiveTagKey(key)) {
        event.extra[key] = REDACTED;
      } else {
        event.extra[key] = scrubExtraValue(value, pathRedactors, active, 0);
      }
    }
  }
}

function scrubDataRecord(
  record: Record<string, unknown>,
  pathRedactors: readonly RegExp[] | undefined,
  urlKeys: ReadonlySet<string>,
  urlScrubber: (raw: string, redactors?: readonly RegExp[]) => string = scrubUrl,
): Record<string, unknown> {
  const active = new WeakSet<object>();
  active.add(record);
  const nextData: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(record)) {
    if (value === undefined) {
      continue;
    }
    if (isSensitiveTagKey(key)) {
      nextData[key] = REDACTED;
    } else if (typeof value === "string" && urlKeys.has(key)) {
      nextData[key] = urlScrubber(value, pathRedactors);
    } else {
      nextData[key] = scrubExtraValue(value, pathRedactors, active, 0);
    }
  }
  return nextData;
}

function noop(): void {}

function normalizeBufferLimit(raw: number | undefined, fallback: number): number {
  if (typeof raw !== "number" || !Number.isFinite(raw)) {
    return fallback;
  }
  const floored = Math.floor(raw);
  return floored < 0 ? 0 : floored;
}

function wrapStreamResponse<T extends StreamResponse>(
  res: T,
  tracker: ErrorTracker,
  procedure: string,
): T {
  async function* guardedMessages<M>(source: AsyncIterable<M>): AsyncGenerator<M, void, undefined> {
    try {
      for await (const item of source) {
        yield item;
      }
    } catch (err) {
      handleRpcError(tracker, procedure, err);
      throw err;
    }
  }

  return {
    ...res,
    message: guardedMessages(res.message),
  };
}

function handleRpcError(tracker: ErrorTracker, procedure: string, err: unknown): void {
  if (isCaptchaCanceledErrorLike(err)) {
    recordRpcBreadcrumb(tracker, procedure, 0, "client.canceled", null, null, "info");
    return;
  }

  const clientCaptchaErr = extractClientCaptchaError(err);
  if (clientCaptchaErr) {
    const code =
      clientCaptchaErr.kind === "load"
        ? "captcha.client_load_failed"
        : "captcha.client_execution_failed";
    recordRpcBreadcrumb(tracker, procedure, 0, code, null, null, "warning");
    const tags: Record<string, string | number> = {
      "apperr.code": code,
      "apperr.kind": "dependency",
      "rpc.procedure": procedure,
    };
    if (clientCaptchaErr.provider) {
      tags["captcha.provider"] = clientCaptchaErr.provider;
    }
    tracker.captureException(err, {
      level: "warning",
      tags,
      fingerprint: ["memoh-rpc-captcha-client", procedure, code],
      mechanism: { type: "memoh.rpc_client", handled: true },
    });
    return;
  }

  const apiErr = parseApiError(err);
  recordRpcBreadcrumb(
    tracker,
    procedure,
    apiErr.status,
    apiErr.code,
    apiErr.requestId,
    apiErr.traceId,
    apiErr.status >= 500 ? "error" : "warning",
  );

  if (!shouldCaptureApiError(apiErr)) {
    return;
  }

  const tags: Record<string, string | number> = {
    "apperr.code": apiErr.code,
    "apperr.kind": apiErr.kind,
    "rpc.procedure": procedure,
    "http.status_code": apiErr.status,
  };
  if (apiErr.requestId) {
    tags["request.id"] = apiErr.requestId;
  }
  if (apiErr.traceId) {
    tags.trace_id = apiErr.traceId;
  }

  const contexts: Record<string, Record<string, unknown>> = {};
  if (apiErr.traceId && isValidOtelTraceId(apiErr.traceId)) {
    contexts.trace = {
      trace_id: apiErr.traceId.toLowerCase(),
      op: "rpc.client",
      description: procedure,
    };
  }

  tracker.captureException(apiErr, {
    level: "error",
    tags,
    contexts: Object.keys(contexts).length > 0 ? contexts : undefined,
    fingerprint: ["memoh-rpc-5xx", procedure, apiErr.code],
    mechanism: { type: "memoh.rpc_client", handled: true },
  });
}

function isCaptchaCanceledErrorLike(err: unknown): boolean {
  return (
    typeof err === "object" &&
    err !== null &&
    (err as { readonly name?: unknown }).name === "CaptchaCanceledError"
  );
}

function extractClientCaptchaError(
  err: unknown,
): { readonly kind: "load" | "execution"; readonly provider: string | null } | null {
  if (typeof err !== "object" || err === null) {
    return null;
  }
  const candidate = err as { readonly name?: unknown; readonly provider?: unknown };
  if (candidate.name !== "CaptchaLoadError" && candidate.name !== "CaptchaExecutionError") {
    return null;
  }
  const provider = typeof candidate.provider === "string" ? (nonEmpty(candidate.provider) ?? null) : null;
  return {
    kind: candidate.name === "CaptchaLoadError" ? "load" : "execution",
    provider,
  };
}

function shouldCaptureApiError(apiErr: MemohApiError): boolean {
  if (apiErr.kind === "canceled" || apiErr.kind === "network") {
    return false;
  }
  return apiErr.status >= 500;
}

function recordRpcBreadcrumb(
  tracker: ErrorTracker,
  procedure: string,
  status: number,
  code: string,
  requestId: string | null | undefined,
  traceId: string | null | undefined,
  level: ErrorTrackerSeverityLevel,
): void {
  const data: Record<string, string | number> = {
    procedure,
    status,
    code,
  };
  if (requestId) {
    data.request_id = requestId;
  }
  if (traceId) {
    data.trace_id = traceId;
  }

  tracker.addBreadcrumb({
    type: "http",
    category: "rpc",
    level,
    data,
  });
}

function resolveProcedureName(req: {
  readonly service?: { readonly typeName?: string };
  readonly method?: { readonly name?: string };
  readonly url?: string;
}): string {
  const serviceName = nonEmpty(req.service?.typeName);
  const methodName = nonEmpty(req.method?.name);
  if (serviceName && methodName) {
    return `/${serviceName}/${methodName}`;
  }
  if (typeof req.url === "string" && req.url.length > 0) {
    try {
      const pathname = new URL(req.url, "http://localhost").pathname;
      if (pathname.length > 0) {
        return scrubText(pathname);
      }
    } catch {
      return "unknown";
    }
  }
  return "unknown";
}

function buildReactContext(errorInfo?: ReactErrorInfo): Record<string, Record<string, unknown>> {
  return {
    react: {
      componentStack: typeof errorInfo?.componentStack === "string" ? errorInfo.componentStack : "",
    },
  };
}

function extractBoundaryTags(
  errorBoundary: unknown,
): Record<string, string | number | boolean> | undefined {
  if (typeof errorBoundary !== "object" || errorBoundary === null) {
    return undefined;
  }
  const carrier = errorBoundary as ErrorBoundaryMetadataCarrier;
  let meta: ErrorBoundaryMetadata | undefined;
  if (typeof carrier.getErrorTrackingMetadata === "function") {
    try {
      meta = carrier.getErrorTrackingMetadata();
    } catch {
      meta = undefined;
    }
  } else if (
    typeof carrier.errorTrackingMetadata === "object" &&
    carrier.errorTrackingMetadata !== null
  ) {
    meta = carrier.errorTrackingMetadata;
  }
  if (!meta) {
    return undefined;
  }
  const tags: Record<string, string | number | boolean> = {};
  if (meta.tags) {
    for (const [key, value] of Object.entries(meta.tags)) {
      tags[key] = value;
    }
  }
  const boundary = nonEmpty(meta.boundary);
  if (boundary) {
    tags.boundary = boundary;
  }
  const feature = nonEmpty(meta.feature);
  if (feature) {
    tags.feature = feature;
  }
  return Object.keys(tags).length > 0 ? tags : undefined;
}

const MAX_EXTRA_SCRUB_DEPTH = 6;
const CIRCULAR_PLACEHOLDER = "[Circular]";
const TRUNCATED_PLACEHOLDER = "[Truncated]";

function scrubExtraValue(
  value: unknown,
  pathRedactors: readonly RegExp[] | undefined,
  active: WeakSet<object>,
  depth: number,
): unknown {
  if (typeof value === "string") {
    return scrubText(value, pathRedactors);
  }
  if (typeof value !== "object" || value === null) {
    return value;
  }
  if (active.has(value)) {
    return CIRCULAR_PLACEHOLDER;
  }
  if (depth >= MAX_EXTRA_SCRUB_DEPTH) {
    return TRUNCATED_PLACEHOLDER;
  }
  active.add(value);
  try {
    if (Array.isArray(value)) {
      return value.map((item) => scrubExtraValue(item, pathRedactors, active, depth + 1));
    }
    const out: Record<string, unknown> = {};
    for (const [key, entry] of Object.entries(value as Record<string, unknown>)) {
      if (entry === undefined) {
        continue;
      }
      if (isSensitiveTagKey(key)) {
        out[key] = REDACTED;
      } else {
        out[key] = scrubExtraValue(entry, pathRedactors, active, depth + 1);
      }
    }
    return out;
  } finally {
    active.delete(value);
  }
}

function scrubUrl(raw: string, pathRedactors?: readonly RegExp[]): string {
  const hashIdx = raw.indexOf("#");
  const withoutFragment = hashIdx >= 0 ? raw.slice(0, hashIdx) : raw;
  return scrubText(withoutFragment, pathRedactors);
}

function scrubBreadcrumbUrl(raw: string, pathRedactors?: readonly RegExp[]): string {
  const hasPathRedactors = Boolean(pathRedactors && pathRedactors.length > 0);
  const scrubbed = scrubText(raw, pathRedactors);
  const hashIdx = scrubbed.indexOf("#");
  if (hashIdx < 0) {
    return scrubbed;
  }
  return `${scrubbed.slice(0, hashIdx)}${scrubUrlFragment(scrubbed.slice(hashIdx + 1), hasPathRedactors)}`;
}

function scrubText(raw: string, pathRedactors?: readonly RegExp[]): string {
  if (raw === "") {
    return "";
  }
  const hasPathRedactors = Boolean(pathRedactors && pathRedactors.length > 0);
  let out = raw.replace(BEARER_PATTERN, `Bearer ${REDACTED}`);
  if (pathRedactors && pathRedactors.length > 0) {
    for (const pattern of pathRedactors) {
      out = applyPathRedactor(out, pattern);
    }
  }
  out = out.replace(
    URL_FRAGMENT_IN_TEXT_PATTERN,
    (_match, prefix: string, fragment: string) =>
      `${prefix}${scrubUrlFragment(fragment, hasPathRedactors)}`,
  );
  out = out.replace(
    FRAGMENT_PARAMS_IN_TEXT_PATTERN,
    (match) => `#${redactQuerySegment(match.slice(1))}`,
  );
  return out.replace(QUERY_IN_TEXT_PATTERN, (match) => redactQuerySegment(match));
}

function scrubUrlFragment(fragment: string, hasPathRedactors: boolean): string {
  if (fragment === "") {
    return "";
  }
  const qIdx = fragment.indexOf("?");
  const fragBase = qIdx >= 0 ? fragment.slice(0, qIdx) : fragment;
  const fragQuery = qIdx >= 0 ? redactQuerySegment(fragment.slice(qIdx)) : "";
  if (fragBase.includes("=")) {
    return `#${redactQuerySegment(fragBase)}${fragQuery}`;
  }
  if (SAFE_HASH_ROUTE_PATTERN.test(fragBase)) {
    return `#${fragBase}${fragQuery}`;
  }
  if (
    fragBase === REDACTED ||
    (hasPathRedactors && REDACTED_FRAGMENT_PATTERN.test(fragBase))
  ) {
    return `#${fragBase}${fragQuery}`;
  }
  return "";
}

function applyPathRedactor(raw: string, pattern: RegExp): string {
  const flags = pattern.flags.includes("g") ? pattern.flags : `${pattern.flags}g`;
  return raw.replace(new RegExp(pattern.source, flags), REDACTED);
}

function scrubQueryParams(
  params: ErrorTrackerQueryParams,
  pathRedactors?: readonly RegExp[],
): ErrorTrackerQueryParams {
  if (typeof params === "string") {
    return redactQuerySegment(scrubText(params, pathRedactors));
  }
  if (Array.isArray(params)) {
    return params.map(([key, value]): [string, string] => {
      const scrubbedValue = scrubQueryParamValue(key, value, pathRedactors);
      return [scrubQueryParamKey(key, scrubbedValue), scrubbedValue];
    });
  }
  const out: Record<string, string> = {};
  for (const [key, value] of Object.entries(params)) {
    const scrubbedValue = scrubQueryParamValue(key, value, pathRedactors);
    out[scrubQueryParamKey(key, scrubbedValue)] = scrubbedValue;
  }
  return out;
}

function scrubQueryParamKey(key: string, scrubbedValue: string): string {
  if (scrubbedValue !== REDACTED || key === REDACTED || SAFE_QUERY_KEY_PATTERN.test(key)) {
    return key;
  }
  return REDACTED;
}

function scrubQueryParamValue(
  key: string,
  value: unknown,
  pathRedactors?: readonly RegExp[],
): string {
  if (typeof value !== "string") {
    return REDACTED;
  }
  const scrubbed = scrubText(value, pathRedactors);
  return isSafeUiQueryParam(key, scrubbed) ? scrubbed : REDACTED;
}

function redactQuerySegment(query: string): string {
  if (query === "") {
    return "";
  }
  const hasLeadingQuestion = query.startsWith("?");
  const raw = hasLeadingQuestion ? query.slice(1) : query;
  const redacted = raw
    .split("&")
    .map((part) => {
      if (part === "") {
        return "";
      }
      const eqIdx = part.indexOf("=");
      if (eqIdx < 0) {
        if (part === REDACTED || SAFE_UI_QUERY_KEY_SET.has(part.toLowerCase())) {
          return part;
        }
        return REDACTED;
      }
      const key = part.slice(0, eqIdx);
      const value = part.slice(eqIdx + 1);
      if (isSafeUiQueryParam(key, value)) {
        return part;
      }
      const safeKey = key === REDACTED || SAFE_QUERY_KEY_PATTERN.test(key) ? key : REDACTED;
      return `${safeKey}=${REDACTED}`;
    })
    .join("&");
  return hasLeadingQuestion ? `?${redacted}` : redacted;
}

function isSafeUiQueryParam(key: string, value: string): boolean {
  return SAFE_UI_QUERY_KEY_SET.has(key.toLowerCase()) && SAFE_UI_QUERY_VALUE_PATTERN.test(value);
}

function isSensitiveTagKey(key: string): boolean {
  const lower = key.trim().toLowerCase();
  return SENSITIVE_TAG_TERMS.some((term) => lower.includes(term));
}

function isValidOtelTraceId(value: string): boolean {
  return TRACE_ID_HEX_PATTERN.test(value) && !ALL_ZERO_TRACE_ID.test(value);
}

function hasValidTunnelAuthority(authority: string): boolean {
  let host = authority;
  let portStr: string | undefined;
  if (authority.startsWith("[")) {
    const closeIdx = authority.indexOf("]");
    if (closeIdx < 0) {
      return false;
    }
    host = authority.slice(0, closeIdx + 1);
    const rest = authority.slice(closeIdx + 1);
    if (rest.length > 0) {
      if (!rest.startsWith(":")) {
        return false;
      }
      portStr = rest.slice(1);
    }
  } else {
    const colonIdx = authority.indexOf(":");
    if (colonIdx >= 0) {
      if (authority.indexOf(":", colonIdx + 1) >= 0) {
        return false;
      }
      host = authority.slice(0, colonIdx);
      portStr = authority.slice(colonIdx + 1);
    }
  }
  if (portStr !== undefined) {
    if (!TUNNEL_DIGITS_ONLY_PATTERN.test(portStr)) {
      return false;
    }
    const port = Number(portStr);
    if (!Number.isInteger(port) || port < MIN_TUNNEL_PORT || port > MAX_TUNNEL_PORT) {
      return false;
    }
  }
  if (host.startsWith("[")) {
    return host.length > 2;
  }
  if (host.length === 0 || host.length > MAX_TUNNEL_HOST_LENGTH) {
    return false;
  }
  return host.split(".").every((label) => VALID_TUNNEL_HOST_LABEL_PATTERN.test(label));
}

function hasWhitespaceOrControl(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x20 || (code >= 0x7f && code <= 0x9f)) {
      return true;
    }
  }
  return /\s/.test(value);
}

function nonEmpty(value: string | null | undefined): string | undefined {
  if (!value) {
    return undefined;
  }
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}
