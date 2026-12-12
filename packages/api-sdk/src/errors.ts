import { fromBinary } from "@bufbuild/protobuf";
import { Code, ConnectError, type Interceptor } from "@connectrpc/connect";
import { ErrorDetailSchema, type ErrorDetail } from "./gen/memoh/common/v1/errors_pb.js";

export type ApiErrorKind =
  | "internal"
  | "invalid_input"
  | "unauthenticated"
  | "permission_denied"
  | "not_found"
  | "conflict"
  | "failed_precondition"
  | "rate_limited"
  | "resource_exhausted"
  | "soft_locked"
  | "dependency"
  | "canceled"
  | "timeout"
  | "network";

export interface FieldViolation {
  readonly field: string;
  readonly code: string;
  readonly description: string;
  readonly params: Readonly<Record<string, string>>;
}

export interface ApiError {
  readonly name: "MemohApiError";
  readonly code: string;
  readonly kind: ApiErrorKind;
  readonly status: number;
  readonly message: string;
  readonly retryable: boolean;
  readonly retryAfterMs: number | null;
  readonly requestId: string | null;
  readonly traceId: string | null;
  readonly fieldViolations: readonly FieldViolation[];
  readonly metadata: Readonly<Record<string, string>>;
  readonly cause: unknown;
}

const VALID_KINDS = new Set<ApiErrorKind>([
  "internal",
  "invalid_input",
  "unauthenticated",
  "permission_denied",
  "not_found",
  "conflict",
  "failed_precondition",
  "rate_limited",
  "resource_exhausted",
  "soft_locked",
  "dependency",
  "canceled",
  "timeout",
  "network",
]);

export class MemohApiError extends Error implements ApiError {
  override readonly name = "MemohApiError" as const;
  readonly code: string;
  readonly kind: ApiErrorKind;
  readonly status: number;
  readonly retryable: boolean;
  readonly retryAfterMs: number | null;
  readonly requestId: string | null;
  readonly traceId: string | null;
  readonly fieldViolations: readonly FieldViolation[];
  readonly metadata: Readonly<Record<string, string>>;
  override readonly cause: unknown;

  constructor(init: Omit<ApiError, "name">) {
    super(init.message, { cause: init.cause });
    Object.setPrototypeOf(this, MemohApiError.prototype);
    this.code = init.code;
    this.kind = init.kind;
    this.status = init.status;
    this.retryable = init.retryable;
    this.retryAfterMs = init.retryAfterMs;
    this.requestId = init.requestId;
    this.traceId = init.traceId;
    this.fieldViolations = Object.freeze(
      init.fieldViolations.map((v) =>
        Object.freeze({
          field: v.field,
          code: v.code,
          description: v.description,
          params: Object.freeze({ ...v.params }),
        }),
      ),
    );
    this.metadata = Object.freeze({ ...init.metadata });
    this.cause = init.cause;
  }
}

export function isApiError(err: unknown): err is MemohApiError {
  if (err instanceof MemohApiError) {
    return true;
  }
  return (
    typeof err === "object" &&
    err !== null &&
    (err as { name?: unknown }).name === "MemohApiError" &&
    typeof (err as { code?: unknown }).code === "string" &&
    typeof (err as { kind?: unknown }).kind === "string"
  );
}

export function isApiErrorCode(err: unknown, code: string): boolean {
  return isApiError(err) && err.code === code;
}

export interface ParseApiErrorInit {
  status?: number;
  headers?: Headers;
  body?: unknown;
}

export function parseApiError(err: unknown, init?: ParseApiErrorInit): MemohApiError {
  if (isApiError(err)) {
    return err;
  }
  if (err instanceof Error && isApiError(err.cause)) {
    return err.cause;
  }

  const headers = init?.headers;

  if (err instanceof ConnectError) {
    return fromConnectError(err, init?.status, headers);
  }

  if (init?.body !== undefined && isRecord(init.body)) {
    return fromHttpPayload(init.body, err, init.status, headers);
  }

  if (isRecord(err) && (typeof err.code === "string" || typeof err.status === "number")) {
    return fromHttpPayload(err, err, init?.status, headers);
  }

  if (isAbortError(err)) {
    const msg = err instanceof Error && nonEmpty(err.message) ? err.message : "request canceled";
    return new MemohApiError({
      code: "client.canceled",
      kind: "canceled",
      status: 0,
      message: msg,
      retryable: false,
      retryAfterMs: null,
      requestId: headerValue(headers, "x-request-id"),
      traceId: headerValue(headers, "x-trace-id"),
      fieldViolations: [],
      metadata: {},
      cause: err,
    });
  }

  if (err instanceof TypeError) {
    return new MemohApiError({
      code: "client.network_error",
      kind: "network",
      status: 0,
      message: nonEmpty(err.message) ?? "network request failed",
      retryable: true,
      retryAfterMs: null,
      requestId: headerValue(headers, "x-request-id"),
      traceId: headerValue(headers, "x-trace-id"),
      fieldViolations: [],
      metadata: {},
      cause: err,
    });
  }

  if (typeof init?.status === "number" && init.status >= 400) {
    return fromStatusOnly(init.status, headers, err);
  }

  const msg = err instanceof Error ? nonEmpty(err.message) ?? "internal server error" : nonEmptyString(err) ?? "internal server error";
  return new MemohApiError({
    code: "internal_error",
    kind: "internal",
    status: 500,
    message: msg,
    retryable: false,
    retryAfterMs: null,
    requestId: headerValue(headers, "x-request-id"),
    traceId: headerValue(headers, "x-trace-id"),
    fieldViolations: [],
    metadata: {},
    cause: err,
  });
}

export async function parseHttpResponseError(response: Response): Promise<MemohApiError> {
  let body: unknown;
  try {
    const text = await response.text();
    if (text.trim().length > 0) {
      body = JSON.parse(text) as unknown;
    }
  } catch {
    body = undefined;
  }

  const fallbackErr = new Error(nonEmpty(response.statusText) ?? `HTTP ${response.status}`);
  return parseApiError(fallbackErr, {
    status: response.status,
    headers: response.headers,
    body,
  });
}

export const apiErrorInterceptor: Interceptor = (next) => async (req) => {
  try {
    return await next(req);
  } catch (err) {
    throw parseApiError(err);
  }
};

function fromConnectError(err: ConnectError, statusOverride?: number, headers?: Headers): MemohApiError {
  const detail = err.findDetails(ErrorDetailSchema)[0];
  if (!detail && !(statusOverride && statusOverride > 0) && hasNetworkTypeErrorCause(err)) {
    return new MemohApiError({
      code: "client.network_error",
      kind: "network",
      status: 0,
      message: nonEmpty(err.rawMessage) ?? nonEmpty(err.message) ?? "network request failed",
      retryable: true,
      retryAfterMs: null,
      requestId: headerValue(err.metadata, "x-request-id") ?? headerValue(headers, "x-request-id"),
      traceId: headerValue(err.metadata, "x-trace-id") ?? headerValue(headers, "x-trace-id"),
      fieldViolations: [],
      metadata: {},
      cause: err,
    });
  }

  const headerRetryAfterMs =
    parseRetryAfterHeader(err.metadata.get("retry-after")) ?? parseRetryAfterHeader(headers?.get("retry-after"));
  const retryAfterMs =
    detail && detail.retryAfterMs > 0n ? Number(detail.retryAfterMs) : headerRetryAfterMs;

  const kind = resolveKind(
    detail?.kind,
    kindFromConnectCode(err.code, retryAfterMs !== null && retryAfterMs > 0),
  );
  const status =
    detail && detail.httpStatus > 0
      ? detail.httpStatus
      : statusOverride && statusOverride > 0
        ? statusOverride
        : httpStatusForKind(kind);

  const code = nonEmpty(detail?.code) ?? connectCodeToFallbackCode(err.code);
  const message = nonEmpty(err.rawMessage) ?? nonEmpty(err.message) ?? "request failed";
  const requestId =
    nonEmpty(detail?.requestId) ??
    headerValue(err.metadata, "x-request-id") ??
    headerValue(headers, "x-request-id");
  const traceId =
    nonEmpty(detail?.traceId) ??
    headerValue(err.metadata, "x-trace-id") ??
    headerValue(headers, "x-trace-id");

  const violations: FieldViolation[] = (detail?.fieldViolations ?? []).map((v) => ({
    field: v.field,
    code: v.code,
    description: v.description,
    params: v.params ? { ...v.params } : {},
  }));

  return new MemohApiError({
    code,
    kind,
    status,
    message,
    retryable: Boolean(detail?.retryable) || (retryAfterMs !== null && retryAfterMs > 0),
    retryAfterMs,
    requestId,
    traceId,
    fieldViolations: violations,
    metadata: detail?.metadata ? { ...detail.metadata } : {},
    cause: err,
  });
}

const PROBLEM_INSTANCE_PREFIX = "tag:memoh.ai,2026:request/";

function requestIdFromProblemInstance(instance: unknown): string | null {
  const s = nonEmptyString(instance);
  if (!s || !s.startsWith(PROBLEM_INSTANCE_PREFIX)) {
    return null;
  }
  return nonEmpty(s.slice(PROBLEM_INSTANCE_PREFIX.length));
}

function fromHttpPayload(
  payload: Record<string, unknown>,
  cause: unknown,
  statusOverride?: number,
  headers?: Headers,
): MemohApiError {
  const embeddedDetail = extractEmbeddedConnectDetail(payload);
  if (embeddedDetail) {
    const headerRetryAfterMs = parseRetryAfterHeader(headers?.get("retry-after"));
    const retryAfterMs =
      embeddedDetail.retryAfterMs > 0n ? Number(embeddedDetail.retryAfterMs) : headerRetryAfterMs;
    const rawKind = nonEmpty(embeddedDetail.kind) ?? undefined;
    const kind = resolveKind(rawKind, kindFromConnectName(nonEmptyString(payload.code), retryAfterMs !== null));
    const status =
      embeddedDetail.httpStatus > 0
        ? embeddedDetail.httpStatus
        : statusOverride ?? httpStatusForKind(kind);
    return new MemohApiError({
      code: nonEmpty(embeddedDetail.code) ?? nonEmptyString(payload.code) ?? "internal_error",
      kind,
      status,
      message: nonEmptyString(payload.message) ?? nonEmptyString(payload.detail) ?? "request failed",
      retryable: embeddedDetail.retryable || (retryAfterMs !== null && retryAfterMs > 0),
      retryAfterMs,
      requestId: nonEmpty(embeddedDetail.requestId) ?? headerValue(headers, "x-request-id"),
      traceId: nonEmpty(embeddedDetail.traceId) ?? headerValue(headers, "x-trace-id"),
      fieldViolations: embeddedDetail.fieldViolations.map((v) => ({
        field: v.field,
        code: v.code,
        description: v.description,
        params: v.params ? { ...v.params } : {},
      })),
      metadata: { ...embeddedDetail.metadata },
      cause,
    });
  }

  const rawStatus =
    typeof payload.status === "number" && payload.status > 0 ? payload.status : statusOverride ?? 500;
  const retryAfterMs =
    typeof payload.retry_after_ms === "number" && payload.retry_after_ms > 0
      ? payload.retry_after_ms
      : parseRetryAfterHeader(headers?.get("retry-after"));
  const kind = resolveKind(
    nonEmptyString(payload.kind),
    kindFromHTTPStatus(rawStatus, retryAfterMs !== null && retryAfterMs > 0),
  );
  const code =
    nonEmptyString(payload.code) ?? defaultCodeForKind(kind);
  const message =
    nonEmptyString(payload.detail) ??
    nonEmptyString(payload.message) ??
    nonEmptyString(payload.title) ??
    "request failed";

  const fieldViolations = normalizeFieldViolations(payload.field_violations);
  const metadata = normalizeStringMap(payload.metadata);

  return new MemohApiError({
    code,
    kind,
    status: rawStatus,
    message,
    retryable: Boolean(payload.retryable) || (retryAfterMs !== null && retryAfterMs > 0),
    retryAfterMs,
    requestId:
      nonEmptyString(payload.request_id) ??
      requestIdFromProblemInstance(payload.instance) ??
      headerValue(headers, "x-request-id"),
    traceId: nonEmptyString(payload.trace_id) ?? headerValue(headers, "x-trace-id"),
    fieldViolations,
    metadata,
    cause,
  });
}

function fromStatusOnly(status: number, headers: Headers | undefined, cause: unknown): MemohApiError {
  const retryAfterMs = parseRetryAfterHeader(headers?.get("retry-after"));
  const kind = kindFromHTTPStatus(status, retryAfterMs !== null && retryAfterMs > 0);
  const msg = cause instanceof Error ? nonEmpty(cause.message) ?? `HTTP ${status}` : `HTTP ${status}`;
  return new MemohApiError({
    code: defaultCodeForKind(kind),
    kind,
    status,
    message: msg,
    retryable: retryAfterMs !== null && retryAfterMs > 0,
    retryAfterMs,
    requestId: headerValue(headers, "x-request-id"),
    traceId: headerValue(headers, "x-trace-id"),
    fieldViolations: [],
    metadata: {},
    cause,
  });
}

function extractEmbeddedConnectDetail(payload: Record<string, unknown>): ErrorDetail | null {
  if (!Array.isArray(payload.details)) {
    return null;
  }
  for (const item of payload.details) {
    if (!isRecord(item)) {
      continue;
    }
    if (item.type !== ErrorDetailSchema.typeName || typeof item.value !== "string") {
      continue;
    }
    try {
      const bytes = decodeBase64(item.value);
      return fromBinary(ErrorDetailSchema, bytes);
    } catch {
      return null;
    }
  }
  return null;
}

function decodeBase64(value: string): Uint8Array {
  const normalized = value.replace(/-/g, "+").replace(/_/g, "/");
  const padded = normalized.padEnd(normalized.length + ((4 - (normalized.length % 4)) % 4), "=");
  const binary = globalThis.atob(padded);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i);
  }
  return out;
}

function parseRetryAfterHeader(raw: string | null | undefined): number | null {
  if (!raw) {
    return null;
  }
  const trimmed = raw.trim();
  if (trimmed === "") {
    return null;
  }
  if (/^\d+$/.test(trimmed)) {
    const secs = Number.parseInt(trimmed, 10);
    return secs > 0 ? secs * 1000 : null;
  }
  const dateMs = Date.parse(trimmed);
  if (!Number.isNaN(dateMs)) {
    const diff = dateMs - Date.now();
    return diff > 0 ? diff : null;
  }
  return null;
}

function resolveKind(candidate: string | undefined, fallback: ApiErrorKind): ApiErrorKind {
  if (candidate && VALID_KINDS.has(candidate as ApiErrorKind)) {
    return candidate as ApiErrorKind;
  }
  return fallback;
}

function kindFromConnectCode(code: Code, hasRetryAfter: boolean): ApiErrorKind {
  switch (code) {
    case Code.InvalidArgument:
      return "invalid_input";
    case Code.Unauthenticated:
      return "unauthenticated";
    case Code.PermissionDenied:
      return "permission_denied";
    case Code.NotFound:
    case Code.Unimplemented:
      return "not_found";
    case Code.AlreadyExists:
      return "conflict";
    case Code.FailedPrecondition:
      return "failed_precondition";
    case Code.ResourceExhausted:
      return hasRetryAfter ? "rate_limited" : "resource_exhausted";
    case Code.Unavailable:
      return "dependency";
    case Code.Canceled:
      return "canceled";
    case Code.DeadlineExceeded:
      return "timeout";
    default:
      return "internal";
  }
}

function kindFromConnectName(code: string | undefined, hasRetryAfter: boolean): ApiErrorKind {
  switch (code) {
    case "invalid_argument":
      return "invalid_input";
    case "unauthenticated":
      return "unauthenticated";
    case "permission_denied":
      return "permission_denied";
    case "not_found":
    case "unimplemented":
      return "not_found";
    case "already_exists":
      return "conflict";
    case "failed_precondition":
      return "failed_precondition";
    case "resource_exhausted":
      return hasRetryAfter ? "rate_limited" : "resource_exhausted";
    case "unavailable":
      return "dependency";
    case "canceled":
      return "canceled";
    case "deadline_exceeded":
      return "timeout";
    default:
      return "internal";
  }
}

function kindFromHTTPStatus(status: number, hasRetryAfter: boolean): ApiErrorKind {
  switch (status) {
    case 400:
    case 405:
    case 415:
    case 422:
    case 505:
      return "invalid_input";
    case 401:
      return "unauthenticated";
    case 402:
      return "soft_locked";
    case 403:
      return "permission_denied";
    case 404:
      return "not_found";
    case 409:
      return "conflict";
    case 408:
    case 504:
      return "timeout";
    case 413:
      return "resource_exhausted";
    case 429:
      return hasRetryAfter ? "rate_limited" : "resource_exhausted";
    case 499:
      return "canceled";
    case 502:
    case 503:
      return "dependency";
    default:
      return "internal";
  }
}

function httpStatusForKind(kind: ApiErrorKind): number {
  switch (kind) {
    case "invalid_input":
      return 400;
    case "unauthenticated":
      return 401;
    case "soft_locked":
      return 402;
    case "permission_denied":
      return 403;
    case "not_found":
      return 404;
    case "conflict":
    case "failed_precondition":
      return 409;
    case "rate_limited":
    case "resource_exhausted":
      return 429;
    case "dependency":
      return 503;
    case "canceled":
      return 499;
    case "timeout":
      return 504;
    case "network":
      return 0;
    default:
      return 500;
  }
}

function defaultCodeForKind(kind: ApiErrorKind): string {
  return kind === "internal" ? "internal_error" : kind;
}

function connectCodeToFallbackCode(code: Code): string {
  switch (code) {
    case Code.InvalidArgument:
      return "rpc.invalid_argument";
    case Code.Unauthenticated:
      return "rpc.unauthenticated";
    case Code.PermissionDenied:
      return "rpc.permission_denied";
    case Code.NotFound:
      return "rpc.not_found";
    case Code.AlreadyExists:
      return "rpc.already_exists";
    case Code.FailedPrecondition:
      return "rpc.failed_precondition";
    case Code.ResourceExhausted:
      return "rpc.resource_exhausted";
    case Code.Unavailable:
      return "rpc.unavailable";
    case Code.Canceled:
      return "rpc.canceled";
    case Code.DeadlineExceeded:
      return "rpc.deadline_exceeded";
    default:
      return "internal_error";
  }
}

function normalizeFieldViolations(raw: unknown): FieldViolation[] {
  if (!Array.isArray(raw)) {
    return [];
  }
  const out: FieldViolation[] = [];
  for (const item of raw) {
    if (!isRecord(item)) {
      continue;
    }
    out.push({
      field: typeof item.field === "string" ? item.field : "",
      code: typeof item.code === "string" ? item.code : "",
      description: typeof item.description === "string" ? item.description : "",
      params: normalizeStringMap(item.params),
    });
  }
  return out;
}

function normalizeStringMap(raw: unknown): Record<string, string> {
  if (!isRecord(raw)) {
    return {};
  }
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(raw)) {
    if (v !== undefined && v !== null) {
      out[k] = typeof v === "string" ? v : String(v);
    }
  }
  return out;
}

function headerValue(headers: Headers | undefined, key: string): string | null {
  return nonEmpty(headers?.get(key));
}

function nonEmpty(value: string | null | undefined): string | null {
  if (!value) {
    return null;
  }
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : null;
}

function nonEmptyString(value: unknown): string | undefined {
  if (typeof value !== "string") {
    return undefined;
  }
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null;
}

function isAbortError(err: unknown): boolean {
  return (
    (typeof DOMException !== "undefined" && err instanceof DOMException && err.name === "AbortError") ||
    (err instanceof Error && err.name === "AbortError")
  );
}

function hasNetworkTypeErrorCause(err: unknown): boolean {
  const seen = new Set<unknown>();
  let current: unknown = err;
  while (current instanceof Error && !seen.has(current)) {
    seen.add(current);
    const cause = (current as { cause?: unknown }).cause;
    if (cause instanceof TypeError) {
      return true;
    }
    current = cause;
  }
  return false;
}
