import type { Interceptor, StreamResponse } from "@connectrpc/connect";
import type {
  BrowserOptions,
  Breadcrumb,
  ErrorEvent,
  EventHint,
  SeverityLevel,
  makeFetchTransport,
} from "@sentry/browser";
import { MemohApiError, parseApiError } from "./errors.js";
import type { ErrorTrackingConfig } from "./gen/memoh/site/v1/site_pb.js";

export {
  MEMOH_SENTRY_BUNDLE_DEFINES,
  MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS,
} from "./build-options.js";

const REDACTED = "[REDACTED]";
const TRACE_ID_HEX_PATTERN = /^[0-9a-f]{32}$/i;
const ALL_ZERO_TRACE_ID = /^0{32}$/;
const BEARER_PATTERN = /Bearer\s+[^\s"'<>]+/gi;
const QUERY_IN_TEXT_PATTERN = /\?[^\s"'<>#]+/g;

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

export type ErrorTrackingInitConfig = Partial<
  Pick<ErrorTrackingConfig, "dsn" | "environment" | "release" | "sampleRate">
>;

export type ErrorTrackerTransportFactory = NonNullable<BrowserOptions["transport"]>;
export type ErrorTrackerTransport = ReturnType<ErrorTrackerTransportFactory>;
export type ErrorTrackerTransportOptions = Parameters<typeof makeFetchTransport>[0];
export type ErrorTrackerBreadcrumb = Breadcrumb;
export type ErrorTrackerSeverityLevel = SeverityLevel;

export interface ScrubErrorEventOptions {
  readonly pathRedactors?: readonly RegExp[];
}

export interface SiteMetaErrorTrackingSource {
  readonly edition?: string | null;
  readonly cellId?: string | null;
  readonly errorTracking?: ErrorTrackingInitConfig | null;
}

export interface ErrorTrackerOptions {
  readonly environment?: string;
  readonly release?: string;
  readonly sampleRate?: number;
  readonly transport?: ErrorTrackerTransport | ErrorTrackerTransportFactory;
  readonly transportOptions?: Partial<ErrorTrackerTransportOptions>;
  readonly pathRedactors?: readonly RegExp[];
  readonly beforeSend?: (event: ErrorEvent, hint: EventHint) => ErrorEvent | PromiseLike<ErrorEvent | null> | null;
}

export interface ErrorTrackerPrincipal {
  readonly actorId: string;
  readonly teamId?: string;
  readonly plane?: string;
}

export interface ErrorExceptionMechanism {
  readonly type?: string;
  readonly handled?: boolean;
}

export interface CaptureErrorContext {
  readonly level?: SeverityLevel;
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
  readonly initErrorTrackerFromSiteMeta: (
    meta: SiteMetaErrorTrackingSource | null | undefined,
    options?: ErrorTrackerOptions,
  ) => ErrorTracker;
}

export interface LazyErrorTrackerController {
  readonly tracker: ErrorTracker;
  initFromSiteMeta(
    siteMeta: SiteMetaErrorTrackingSource | null | undefined,
    options?: ErrorTrackerOptions,
  ): Promise<void>;
  setPrincipal(principal: ErrorTrackerPrincipal | null): void;
  teardown(): void;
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
 * SiteMeta.errorTracking provides a non-empty DSN, lazily loading the browser
 * tracking runtime on demand so entry bundles stay completely free of it.
 */
export function createLazyErrorTracker(
  loadRuntime: () => Promise<ErrorTrackingRuntimeModule>,
  defaultOptions?: ErrorTrackerOptions,
): LazyErrorTrackerController {
  let activeTracker: ErrorTracker | null = null;
  let uninstallGlobal: (() => void) | null = null;
  let pendingPrincipal: ErrorTrackerPrincipal | null = null;
  let initialized = false;
  let epoch = 0;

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
      activeTracker?.addBreadcrumb(breadcrumb);
    },

    captureException(error: unknown, context?: CaptureErrorContext): string | undefined {
      if (!activeTracker?.enabled) {
        return undefined;
      }
      return activeTracker.captureException(error, context);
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

  async function initFromSiteMeta(
    siteMeta: SiteMetaErrorTrackingSource | null | undefined,
    options?: ErrorTrackerOptions,
  ): Promise<void> {
    if (initialized) {
      return;
    }
    const dsn = nonEmpty(siteMeta?.errorTracking?.dsn);
    if (!dsn) {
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
        ...(defaultOptions?.pathRedactors ?? []),
        ...(options?.pathRedactors ?? []),
      ];
      const mergedOptions: ErrorTrackerOptions = {
        ...defaultOptions,
        ...options,
        ...(mergedRedactors.length > 0 ? { pathRedactors: mergedRedactors } : {}),
      };
      const nextTracker = runtime.initErrorTrackerFromSiteMeta(siteMeta, mergedOptions);
      if (callEpoch !== epoch) {
        void nextTracker.close(0);
        return;
      }
      if (!nextTracker.enabled) {
        initialized = false;
        return;
      }
      activeTracker = nextTracker;
      if (pendingPrincipal) {
        nextTracker.setPrincipal(pendingPrincipal);
      }
      uninstallGlobal = nextTracker.installGlobalHandlers();
    } catch {
      if (callEpoch === epoch) {
        initialized = false;
      }
    }
  }

  function teardown(): void {
    epoch += 1;
    uninstallGlobal?.();
    uninstallGlobal = null;
    activeTracker = null;
    pendingPrincipal = null;
    initialized = false;
  }

  return {
    tracker,
    initFromSiteMeta,
    setPrincipal,
    teardown,
  };
}

export function createErrorTrackingInterceptor(tracker: ErrorTracker): Interceptor {
  return (next) => async (req) => {
    if (!tracker.enabled) {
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

export function scrubErrorEvent(
  event: ErrorEvent,
  options?: ScrubErrorEventOptions,
): ErrorEvent {
  const pathRedactors = options?.pathRedactors;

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
      event.request.url = scrubUrlAndSecrets(event.request.url, pathRedactors);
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
    for (const crumb of event.breadcrumbs) {
      if (typeof crumb.message === "string") {
        crumb.message = scrubText(crumb.message, pathRedactors);
      }
      if (crumb.data) {
        let nextData: Record<string, unknown> | undefined;
        if (typeof crumb.data.url === "string") {
          nextData = { ...crumb.data, url: scrubUrlAndSecrets(crumb.data.url, pathRedactors) };
        }
        if (typeof crumb.data.componentStack === "string") {
          nextData = {
            ...(nextData ?? crumb.data),
            componentStack: scrubText(crumb.data.componentStack, pathRedactors),
          };
        }
        if (nextData) {
          crumb.data = nextData;
        }
      }
    }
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

  return event;
}

function noop(): void {}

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
  level: SeverityLevel,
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
  } else if (typeof carrier.errorTrackingMetadata === "object" && carrier.errorTrackingMetadata !== null) {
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

function scrubUrlAndSecrets(raw: string, pathRedactors?: readonly RegExp[]): string {
  return scrubText(raw, pathRedactors);
}

function scrubText(raw: string, pathRedactors?: readonly RegExp[]): string {
  if (raw === "") {
    return "";
  }
  let out = raw.replace(BEARER_PATTERN, `Bearer ${REDACTED}`);
  if (pathRedactors && pathRedactors.length > 0) {
    for (const pattern of pathRedactors) {
      out = applyPathRedactor(out, pattern);
    }
  }
  return out.replace(QUERY_IN_TEXT_PATTERN, (match) => redactQuerySegment(match));
}

function applyPathRedactor(raw: string, pattern: RegExp): string {
  const flags = pattern.flags.includes("g") ? pattern.flags : `${pattern.flags}g`;
  return raw.replace(new RegExp(pattern.source, flags), REDACTED);
}

function scrubQueryParams(
  params: NonNullable<NonNullable<ErrorEvent["request"]>["query_string"]>,
  pathRedactors?: readonly RegExp[],
): NonNullable<NonNullable<ErrorEvent["request"]>["query_string"]> {
  if (typeof params === "string") {
    return redactQuerySegment(scrubText(params, pathRedactors));
  }
  if (Array.isArray(params)) {
    return params.map(([key]): [string, string] => [key, REDACTED]);
  }
  const out: Record<string, string> = {};
  for (const key of Object.keys(params)) {
    out[key] = REDACTED;
  }
  return out;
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
        return part;
      }
      const key = part.slice(0, eqIdx);
      return `${key}=${REDACTED}`;
    })
    .join("&");
  return hasLeadingQuestion ? `?${redacted}` : redacted;
}

function isSensitiveTagKey(key: string): boolean {
  const lower = key.trim().toLowerCase();
  return SENSITIVE_TAG_TERMS.some((term) => lower.includes(term));
}

function isValidOtelTraceId(value: string): boolean {
  return TRACE_ID_HEX_PATTERN.test(value) && !ALL_ZERO_TRACE_ID.test(value);
}

function nonEmpty(value: string | null | undefined): string | undefined {
  if (!value) {
    return undefined;
  }
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}
