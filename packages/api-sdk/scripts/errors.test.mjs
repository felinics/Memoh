import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { create, toBinary } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  AccountService,
  COMMON_ERROR_CODES,
  ErrorDetailSchema,
  FieldViolationSchema,
  MemohApiError,
  VIOLATION_CODES,
  apiErrorInterceptor,
  apiRetryDelay,
  createClient,
  createConnectTransport,
  extractApiError,
  installChunkReloadHandler,
  isApiError,
  isApiErrorCode,
  isChunkLoadError,
  isInvalidPageTokenError,
  parseApiError,
  parseHttpResponseError,
  partitionFieldViolations,
  shouldRetryApiError,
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
  assert.equal(extractApiError(doubleWrapped), innerApiErr);
  assert.equal(isApiErrorCode(doubleWrapped, "item.invalid_input"), true);
  assert.equal(isApiErrorCode(doubleWrapped, "other.code"), false);

  // Raw ConnectError carrying ErrorDetail matches extractApiError/isApiErrorCode directly; plain non-API errors do not.
  const rawStepUpDetail = create(ErrorDetailSchema, {
    code: "iam.step_up_required",
    kind: "permission_denied",
    httpStatus: 403,
  });
  const rawStepUpCe = new ConnectError("recent verification is required", Code.PermissionDenied, undefined, [
    { desc: ErrorDetailSchema, value: rawStepUpDetail },
  ]);
  assert.equal(extractApiError(rawStepUpCe)?.code, "iam.step_up_required");
  assert.equal(isApiErrorCode(rawStepUpCe, "iam.step_up_required"), true);
  assert.equal(extractApiError(new Error("boom")), null);
  assert.equal(extractApiError(null), null);
  assert.equal(extractApiError(undefined), null);
  assert.equal(isApiErrorCode(new Error("boom"), "internal_error"), false);
  assert.equal(isApiErrorCode(null, "internal_error"), false);
  assert.equal(isApiErrorCode(undefined, "internal_error"), false);
});

test("createConnectTransport with apiErrorInterceptor preserves error code through isApiErrorCode, extractApiError, and parseApiError", async () => {
  const detail = create(ErrorDetailSchema, {
    code: "iam.step_up_required",
    kind: "permission_denied",
    httpStatus: 403,
    requestId: "req_stepup_1",
    traceId: "trace_stepup_1",
  });
  const encodedDetail = Buffer.from(toBinary(ErrorDetailSchema, detail)).toString("base64").replace(/=+$/, "");

  const transport = createConnectTransport({
    baseUrl: "http://localhost",
    interceptors: [apiErrorInterceptor],
    fetch: async () =>
      new Response(
        JSON.stringify({
          code: "permission_denied",
          message: "recent verification is required",
          details: [{ type: ErrorDetailSchema.typeName, value: encodedDetail }],
        }),
        {
          status: 403,
          headers: { "Content-Type": "application/json" },
        },
      ),
  });

  const client = createClient(AccountService, transport);
  await assert.rejects(
    async () => client.beginTOTPEnrollment({}),
    (thrown) => {
      assert.equal(isApiErrorCode(thrown, "iam.step_up_required"), true);
      assert.equal(isApiErrorCode(thrown, "iam.other"), false);
      const extracted = extractApiError(thrown);
      assert.ok(extracted);
      assert.equal(extracted.code, "iam.step_up_required");
      const parsed = parseApiError(thrown);
      assert.equal(parsed, extracted);
      assert.equal(parsed.code, "iam.step_up_required");
      assert.equal(parsed.kind, "permission_denied");
      assert.equal(parsed.status, 403);
      assert.equal(parsed.message, "recent verification is required");
      assert.equal(parsed.requestId, "req_stepup_1");
      assert.equal(parsed.traceId, "trace_stepup_1");
      return true;
    },
  );
});

test("partitionFieldViolations groups exact, aliased, nested, array, and unmatched violations", () => {
  const err = new MemohApiError({
    code: "iam.invalid_input",
    kind: "invalid_input",
    status: 400,
    message: "invalid input",
    retryable: false,
    retryAfterMs: null,
    requestId: "req_part",
    traceId: null,
    fieldViolations: [
      { field: "email", code: "invalid_format", description: "bad email", params: {} },
      { field: "display_name", code: "min_length", description: "too short", params: { min: "2" } },
      { field: "locales.zh-CN.title", code: "required", description: "required", params: {} },
      { field: "items[0].amount", code: "min_value", description: "positive", params: { min: "1" } },
      { field: "unknown_root", code: "unknown_field", description: "unknown", params: {} },
    ],
    metadata: {},
    cause: null,
  });

  const partitioned = partitionFieldViolations(err, {
    fields: ["email", "displayName", "locales", "items"],
    aliases: { display_name: "displayName" },
  });

  assert.equal(partitioned.hasViolations, true);
  assert.equal(partitioned.allMatched, false);
  assert.equal(partitioned.byField.email?.[0]?.exact, true);
  assert.equal(partitioned.byField.displayName?.[0]?.exact, true);
  assert.equal(partitioned.byField.locales?.[0]?.exact, false);
  assert.equal(partitioned.byField.items?.[0]?.exact, false);
  assert.deepEqual(partitioned.handledFields, ["email", "display_name", "locales.zh-CN.title", "items[0].amount"]);
  assert.equal(partitioned.unmatched.length, 1);
  assert.equal(partitioned.unmatched[0]?.field, "unknown_root");
});

test("shouldRetryApiError and apiRetryDelay respect retryable flag and Retry-After thresholds", () => {
  const mkErr = (overrides) =>
    new MemohApiError({
      code: "test.err",
      kind: "internal",
      status: 500,
      message: "boom",
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: null,
      ...overrides,
    });

  assert.equal(shouldRetryApiError(0, mkErr({ kind: "invalid_input", status: 400, retryable: false })), false);
  assert.equal(shouldRetryApiError(0, mkErr({ kind: "unauthenticated", status: 401, retryable: true })), false);
  assert.equal(shouldRetryApiError(0, mkErr({ kind: "canceled", status: 499, retryable: true })), false);
  assert.equal(shouldRetryApiError(0, mkErr({ kind: "network", status: 0, retryable: true })), true);
  assert.equal(shouldRetryApiError(2, mkErr({ kind: "network", status: 0, retryable: true })), false);
  assert.equal(
    shouldRetryApiError(0, mkErr({ kind: "rate_limited", status: 429, retryable: true, retryAfterMs: 60_000 })),
    false,
  );
  assert.equal(
    shouldRetryApiError(0, mkErr({ kind: "rate_limited", status: 429, retryable: true, retryAfterMs: 3_000 })),
    true,
  );
  assert.equal(
    apiRetryDelay(0, mkErr({ kind: "rate_limited", status: 429, retryable: true, retryAfterMs: 3_500 })),
    3_500,
  );
  assert.equal(apiRetryDelay(1, mkErr({ kind: "network", status: 0, retryable: true })), 2_000);
  assert.equal(
    isInvalidPageTokenError(mkErr({ code: COMMON_ERROR_CODES.invalidPageToken, kind: "invalid_input", status: 400 })),
    true,
  );
});

const OSS_ROOT = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..");
const APPERR_DIR = join(OSS_ROOT, "server", "kernel", "apperr");

// Rate-limit field violation token used by wire contracts and client formatters beyond core apperr.Violation* constants.
const SUPPLEMENTAL_SDK_VIOLATION_CODES = new Set(["throttled"]);

function stripGoComments(src) {
  let out = "";
  let i = 0;
  while (i < src.length) {
    const ch = src[i];
    const next = src[i + 1];
    if (ch === '"' || ch === "'") {
      const quote = ch;
      out += ch;
      i += 1;
      while (i < src.length) {
        const c = src[i] ?? "";
        out += c;
        if (c === "\\" && i + 1 < src.length) {
          out += src[i + 1] ?? "";
          i += 2;
          continue;
        }
        i += 1;
        if (c === quote) break;
      }
      continue;
    }
    if (ch === "`") {
      out += ch;
      i += 1;
      while (i < src.length) {
        const c = src[i] ?? "";
        out += c;
        i += 1;
        if (c === "`") break;
      }
      continue;
    }
    if (ch === "/" && next === "/") {
      i += 2;
      while (i < src.length && src[i] !== "\n") i += 1;
      continue;
    }
    if (ch === "/" && next === "*") {
      i += 2;
      while (i < src.length && !(src[i] === "*" && src[i + 1] === "/")) i += 1;
      i += 2;
      out += " ";
      continue;
    }
    out += ch ?? "";
    i += 1;
  }
  return out;
}

function findMatchingParen(src, openIdx) {
  let depth = 0;
  let i = openIdx;
  while (i < src.length) {
    const ch = src[i];
    if (ch === '"' || ch === "'") {
      const quote = ch;
      i += 1;
      while (i < src.length) {
        if (src[i] === "\\") {
          i += 2;
          continue;
        }
        if (src[i] === quote) {
          i += 1;
          break;
        }
        i += 1;
      }
      continue;
    }
    if (ch === "`") {
      i += 1;
      while (i < src.length && src[i] !== "`") i += 1;
      i += 1;
      continue;
    }
    if (ch === "(") depth += 1;
    else if (ch === ")") {
      depth -= 1;
      if (depth === 0) return i;
    }
    i += 1;
  }
  return -1;
}

function parseGoViolationConstsFromSource(src, label) {
  const cleaned = stripGoComments(src);
  const codes = new Set();
  const unresolved = [];

  const inspectLine = (rawLine) => {
    const line = rawLine.trim();
    if (!line) return;
    const decl = line.match(/^(?:const\s+)?(Violation[A-Z]\w*)(?:\s+[A-Za-z0-9_.*]+)?\s*=\s*(.+)$/);
    if (!decl) return;
    const [, ident, rawRhs] = decl;
    const rhs = rawRhs.trim();
    const lit = rhs.match(/^"([^"]+)"$/);
    if (lit?.[1]) {
      codes.add(lit[1]);
    } else {
      unresolved.push(`${label}: non-literal Violation constant ${ident} = ${rhs}`);
    }
  };

  for (const m of cleaned.matchAll(/(?:^|\n)\s*const\s*\(/g)) {
    const openParen = cleaned.indexOf("(", m.index);
    const closeParen = findMatchingParen(cleaned, openParen);
    if (closeParen < 0) {
      unresolved.push(`${label}: unterminated const block`);
      continue;
    }
    for (const line of cleaned.slice(openParen + 1, closeParen).split("\n")) {
      inspectLine(line);
    }
  }

  for (const m of cleaned.matchAll(/^\s*const\s+(Violation[A-Z]\w*[^\n]*)$/gm)) {
    inspectLine(`const ${m[1]}`);
  }

  return { codes, unresolved };
}

test("VIOLATION_CODES maintains strict bidirectional parity with Go apperr Violation* constants", () => {
  const goFiles = readdirSync(APPERR_DIR, { withFileTypes: true })
    .filter((entry) => entry.isFile() && entry.name.endsWith(".go") && !entry.name.endsWith("_test.go"))
    .map((entry) => entry.name)
    .sort();
  assert.ok(goFiles.length > 0, "expected Go source files in server/kernel/apperr");

  const goCodes = new Set();
  const unresolved = [];
  for (const fileName of goFiles) {
    const parsed = parseGoViolationConstsFromSource(readFileSync(join(APPERR_DIR, fileName), "utf8"), fileName);
    for (const code of parsed.codes) goCodes.add(code);
    unresolved.push(...parsed.unresolved);
  }

  assert.deepEqual(unresolved, []);
  assert.ok(goCodes.size > 0, "expected Violation* constants in server/kernel/apperr");
  assert.equal(new Set(VIOLATION_CODES).size, VIOLATION_CODES.length, "VIOLATION_CODES must not contain duplicates");

  const redundantSupplemental = [...SUPPLEMENTAL_SDK_VIOLATION_CODES].filter((code) => goCodes.has(code)).sort();
  assert.deepEqual(redundantSupplemental, []);

  const expected = new Set([...goCodes, ...SUPPLEMENTAL_SDK_VIOLATION_CODES]);
  const actual = new Set(VIOLATION_CODES);
  const missingFromSdk = [...expected].filter((code) => !actual.has(code)).sort();
  const ghostInSdk = [...actual].filter((code) => !expected.has(code)).sort();
  assert.deepEqual({ missingFromSdk, ghostInSdk }, { missingFromSdk: [], ghostInSdk: [] });

  // Verify parser ignores comments and surfaces non-literal Violation* expressions.
  const fixture = parseGoViolationConstsFromSource(
    `
      const (
        // ViolationCommented = "commented_out"
        /* ViolationBlock = "block_commented" */
        ViolationAlpha = "alpha"
        ViolationDynamic = dynamicToken
      )
      const ViolationBeta string = "beta"
    `,
    "fixture.go",
  );
  assert.deepEqual([...fixture.codes].sort(), ["alpha", "beta"]);
  assert.deepEqual(fixture.unresolved, ["fixture.go: non-literal Violation constant ViolationDynamic = dynamicToken"]);
});

test("isChunkLoadError and installChunkReloadHandler detect stale chunks and guard reload cooldown", () => {
  assert.equal(isChunkLoadError(new TypeError("Failed to fetch dynamically imported module: /assets/Foo.js")), true);
  assert.equal(isChunkLoadError(new Error("Importing a module script failed.")), true);
  assert.equal(isChunkLoadError(new Error("normal runtime error")), false);

  const listeners = new Map();
  const store = new Map();
  let reloads = 0;
  let prevented = 0;
  let now = 1_000;

  const uninstall = installChunkReloadHandler({
    target: {
      addEventListener(type, fn) {
        listeners.set(type, fn);
      },
      removeEventListener(type, fn) {
        if (listeners.get(type) === fn) listeners.delete(type);
      },
    },
    storage: {
      getItem: (k) => store.get(k) ?? null,
      setItem: (k, v) => {
        store.set(k, v);
      },
    },
    cooldownMs: 10_000,
    now: () => now,
    reload: () => {
      reloads += 1;
    },
  });

  const fire = () =>
    listeners.get("vite:preloadError")?.({
      preventDefault() {
        prevented += 1;
      },
    });

  fire();
  assert.equal(reloads, 1);
  assert.equal(prevented, 1);

  // Within cooldown window: do not loop reloads.
  now = 5_000;
  fire();
  assert.equal(reloads, 1);

  // After cooldown window: allows a fresh reload.
  now = 15_000;
  fire();
  assert.equal(reloads, 2);

  uninstall();
  assert.equal(listeners.size, 0);
});

test("installChunkReloadHandler does not reload when the guard timestamp cannot be persisted", () => {
  const scenarios = [
    {
      name: "setItem throws",
      storage: {
        getItem: () => null,
        setItem: () => {
          throw new Error("QuotaExceededError");
        },
      },
    },
    {
      name: "setItem silently drops the value",
      storage: {
        getItem: () => null,
        setItem: () => {},
      },
    },
    { name: "storage unavailable", storage: null },
  ];

  for (const scenario of scenarios) {
    let listener;
    let reloads = 0;
    let prevented = 0;
    const uninstall = installChunkReloadHandler({
      target: {
        addEventListener(_type, fn) {
          listener = fn;
        },
        removeEventListener() {},
      },
      storage: scenario.storage,
      now: () => 1_000,
      reload: () => {
        reloads += 1;
      },
    });

    for (let i = 0; i < 3; i += 1) {
      listener({
        preventDefault() {
          prevented += 1;
        },
      });
    }

    assert.equal(reloads, 0, `${scenario.name}: reload must not run without a durable guard`);
    assert.equal(prevented, 0, `${scenario.name}: the error must propagate to the route error prompt`);
    uninstall();
  }
});
