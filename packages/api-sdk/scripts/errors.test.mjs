import assert from "node:assert/strict";
import test from "node:test";
import { create, toBinary } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  ErrorDetailSchema,
  FieldViolationSchema,
  MemohApiError,
  apiErrorInterceptor,
  isApiError,
  isApiErrorCode,
  parseApiError,
  parseHttpResponseError,
} from "../node_modules/.cache/api-sdk-test/index.js";

test("normalizes ConnectError with rich ErrorDetail fields", () => {
  const detail = create(ErrorDetailSchema, {
    code: "iam.rate_limited",
    kind: "rate_limited",
    httpStatus: 429,
    retryable: true,
    retryAfterMs: 4500n,
    requestId: "req-123",
    traceId: "trace-456",
    fieldViolations: [
      create(FieldViolationSchema, {
        field: "email",
        code: "throttled",
        description: "wait before requesting another code",
        params: { window_seconds: "60" },
      }),
    ],
    metadata: { bucket: "ip" },
  });

  const ce = new ConnectError("too many requests", Code.ResourceExhausted, undefined, [
    { desc: ErrorDetailSchema, value: detail },
  ]);

  const parsed = parseApiError(ce);
  assert.ok(parsed instanceof Error);
  assert.ok(parsed instanceof MemohApiError);
  assert.ok(isApiError(parsed));
  assert.ok(isApiErrorCode(parsed, "iam.rate_limited"));
  assert.equal(parsed.name, "MemohApiError");
  assert.equal(parsed.kind, "rate_limited");
  assert.equal(parsed.status, 429);
  assert.equal(parsed.message, "too many requests");
  assert.equal(parsed.retryable, true);
  assert.equal(parsed.retryAfterMs, 4500);
  assert.equal(parsed.requestId, "req-123");
  assert.equal(parsed.traceId, "trace-456");
  assert.deepEqual(parsed.fieldViolations, [
    {
      field: "email",
      code: "throttled",
      description: "wait before requesting another code",
      params: { window_seconds: "60" },
    },
  ]);
  assert.deepEqual(parsed.metadata, { bucket: "ip" });
  assert.equal(parseApiError(parsed), parsed);
});

test("normalizes ConnectError without ErrorDetail using Connect metadata headers", () => {
  const headers = new Headers({
    "retry-after": "7",
    "x-request-id": "req-hdr",
    "x-trace-id": "trace-hdr",
  });
  const ce = new ConnectError("service busy", Code.Unavailable, headers);
  const parsed = parseApiError(ce);
  assert.equal(parsed.kind, "dependency");
  assert.equal(parsed.status, 503);
  assert.equal(parsed.code, "rpc.unavailable");
  assert.equal(parsed.retryable, true);
  assert.equal(parsed.retryAfterMs, 7000);
  assert.equal(parsed.requestId, "req-hdr");
  assert.equal(parsed.traceId, "trace-hdr");
});

test("normalizes ProblemDetail JSON (402 soft_locked, 403 CSRF, 400 field violations with params, Retry-After)", async () => {
  const problemResp = new Response(
    JSON.stringify({
      type: "tag:memoh.ai,2026:error/http.csrf_rejected",
      title: "Permission Denied",
      status: 403,
      detail: "cross-origin request rejected",
      instance: "tag:memoh.ai,2026:request/req-csrf",
      code: "http.csrf_rejected",
      kind: "permission_denied",
      request_id: "req-csrf",
      trace_id: "trace-csrf",
    }),
    {
      status: 403,
      headers: { "Content-Type": "application/problem+json" },
    },
  );
  const csrfErr = await parseHttpResponseError(problemResp);
  assert.equal(csrfErr.code, "http.csrf_rejected");
  assert.equal(csrfErr.kind, "permission_denied");
  assert.equal(csrfErr.status, 403);
  assert.equal(csrfErr.requestId, "req-csrf");

  const validationResp = new Response(
    JSON.stringify({
      type: "tag:memoh.ai,2026:error/auth.invalid_audit_reason",
      title: "Invalid Input",
      status: 400,
      detail: "reason must be at least 4 characters",
      instance: "tag:memoh.ai,2026:request/req-val",
      code: "auth.invalid_audit_reason",
      kind: "invalid_input",
      field_violations: [
        {
          field: "reason",
          code: "min_length",
          description: "must be at least 4 characters",
          params: { min: "4" },
        },
      ],
    }),
    {
      status: 400,
      headers: { "Content-Type": "application/problem+json" },
    },
  );
  const valErr = await parseHttpResponseError(validationResp);
  assert.equal(valErr.code, "auth.invalid_audit_reason");
  assert.equal(valErr.kind, "invalid_input");
  assert.equal(valErr.requestId, "req-val");
  assert.deepEqual(valErr.fieldViolations, [
    {
      field: "reason",
      code: "min_length",
      description: "must be at least 4 characters",
      params: { min: "4" },
    },
  ]);

  const softResp = new Response(
    JSON.stringify({
      type: "tag:memoh.ai,2026:error/tenant.write_restricted",
      title: "Account Restricted",
      status: 402,
      detail: "tenant is temporarily write restricted",
      code: "tenant.write_restricted",
      kind: "soft_locked",
    }),
    {
      status: 402,
      headers: {
        "Content-Type": "application/problem+json",
        "Retry-After": "12",
        "X-Request-Id": "req-soft",
      },
    },
  );
  const softErr = await parseHttpResponseError(softResp);
  assert.equal(softErr.kind, "soft_locked");
  assert.equal(softErr.status, 402);
  assert.equal(softErr.retryable, true);
  assert.equal(softErr.retryAfterMs, 12000);
  assert.equal(softErr.requestId, "req-soft");
});

test("normalizes Connect unary JSON error response with embedded ErrorDetail", async () => {
  const detail = create(ErrorDetailSchema, {
    code: "http.route_not_found",
    kind: "not_found",
    httpStatus: 404,
    requestId: "req-404",
    traceId: "trace-404",
    fieldViolations: [
      create(FieldViolationSchema, {
        field: "ends_at",
        code: "must_be_after",
        description: "must be after starts_at",
        params: { target: "starts_at" },
      }),
    ],
  });
  const encoded = Buffer.from(toBinary(ErrorDetailSchema, detail)).toString("base64").replace(/=+$/, "");
  assert.equal(ErrorDetailSchema.typeName, "memoh.common.v1.ErrorDetail");
  const resp = new Response(
    JSON.stringify({
      code: "not_found",
      message: "route not found",
      details: [{ type: "memoh.common.v1.ErrorDetail", value: encoded }],
    }),
    { status: 404, headers: { "Content-Type": "application/json" } },
  );

  const parsed = await parseHttpResponseError(resp);
  assert.equal(parsed.code, "http.route_not_found");
  assert.equal(parsed.kind, "not_found");
  assert.equal(parsed.status, 404);
  assert.equal(parsed.requestId, "req-404");
  assert.equal(parsed.traceId, "trace-404");
  assert.deepEqual(parsed.fieldViolations, [
    {
      field: "ends_at",
      code: "must_be_after",
      description: "must be after starts_at",
      params: { target: "starts_at" },
    },
  ]);
});

test("normalizes AbortError, fetch TypeError, and Connect interceptor rejections", async () => {
  const abort = new DOMException("aborted by user", "AbortError");
  const canceled = parseApiError(abort);
  assert.equal(canceled.kind, "canceled");
  assert.equal(canceled.code, "client.canceled");
  assert.equal(canceled.status, 0);
  assert.equal(canceled.retryable, false);

  const netErr = new TypeError("Failed to fetch");
  const network = parseApiError(netErr);
  assert.equal(network.kind, "network");
  assert.equal(network.code, "client.network_error");
  assert.equal(network.status, 0);
  assert.equal(network.retryable, true);

  const wrappedNetErr = new ConnectError(
    "fetch failed",
    Code.Unknown,
    undefined,
    undefined,
    new TypeError("Failed to fetch"),
  );
  const parsedWrappedNet = parseApiError(wrappedNetErr);
  assert.equal(parsedWrappedNet.kind, "network");
  assert.equal(parsedWrappedNet.code, "client.network_error");
  assert.equal(parsedWrappedNet.status, 0);
  assert.equal(parsedWrappedNet.retryable, true);

  const nestedWrappedNetErr = new ConnectError(
    "upstream unreachable",
    Code.Unavailable,
    undefined,
    undefined,
    new Error("transport wrapper", { cause: new TypeError("Load failed") }),
  );
  const parsedNestedNet = parseApiError(nestedWrappedNetErr);
  assert.equal(parsedNestedNet.kind, "network");
  assert.equal(parsedNestedNet.code, "client.network_error");
  assert.equal(parsedNestedNet.status, 0);
  assert.equal(parsedNestedNet.retryable, true);

  const wrappedNext = apiErrorInterceptor(async () => {
    throw new ConnectError("unauthorized", Code.Unauthenticated);
  });
  await assert.rejects(
    async () => wrappedNext({}),
    (thrown) => {
      assert.ok(isApiError(thrown));
      assert.equal(thrown.kind, "unauthenticated");
      assert.equal(thrown.status, 401);
      return true;
    },
  );

  // Connect client run-call wraps non-ConnectError thrown by interceptors into ConnectError(Code.Unknown, cause: MemohApiError).
  const innerApiErr = new MemohApiError({
    code: "item.invalid_input",
    kind: "invalid_input",
    status: 400,
    message: "invalid item",
    retryable: false,
    retryAfterMs: null,
    requestId: "req_01hxyz",
    traceId: "trace-xyz",
    fieldViolations: [{ field: "name", code: "required", description: "name is required", params: {} }],
    metadata: {},
    cause: null,
  });
  const doubleWrapped = new ConnectError(innerApiErr.message, Code.Unknown, undefined, undefined, innerApiErr);
  const unwrapped = parseApiError(doubleWrapped);
  assert.equal(unwrapped, innerApiErr);
  assert.equal(unwrapped.kind, "invalid_input");
  assert.equal(unwrapped.requestId, "req_01hxyz");
  assert.equal(unwrapped.fieldViolations[0]?.field, "name");
});
