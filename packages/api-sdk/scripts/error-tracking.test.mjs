import assert from "node:assert/strict";
import test from "node:test";
import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  ErrorDetailSchema,
  ErrorTrackingConfigSchema,
  GetSiteMetaResponseSchema,
  MEMOH_SENTRY_BUNDLE_DEFINES,
  MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS,
  MemohApiError,
  SiteService,
  apiErrorInterceptor,
  createErrorTracker,
  createErrorTrackingInterceptor,
  createLazyErrorTracker,
  createNoopErrorTracker,
  createReactRootErrorHandlers,
  initErrorTrackerFromSiteMeta,
  scrubErrorEvent,
} from "../node_modules/.cache/api-sdk-test/index.js";
import * as buildOptionsSubpath from "../src/build-options.js";

const TEST_DSN = "https://publickey@sentry.example.invalid/42";
const VALID_TRACE_ID = "0123456789abcdef0123456789abcdef";

function createMockTransport() {
  const envelopes = [];
  const events = [];
  const transport = {
    async send(envelope) {
      envelopes.push(envelope);
      const [, items] = envelope;
      for (const [itemHeader, payload] of items) {
        if (itemHeader?.type === "event") {
          events.push(payload);
        }
      }
      return { statusCode: 200 };
    },
    async flush() {
      return true;
    },
  };
  return { transport, envelopes, events };
}

function makeMockRpcRequest(overrides = {}) {
  return {
    stream: false,
    service: SiteService,
    method: SiteService.method.getSiteMeta,
    requestMethod: "POST",
    url: "https://api.example.invalid/memoh.site.v1.SiteService/GetSiteMeta",
    signal: new AbortController().signal,
    header: new Headers(),
    contextValues: {},
    message: {},
    ...overrides,
  };
}

test("empty or missing SiteMeta.errorTracking returns Noop tracker with 0 transport calls", async () => {
  const mock = createMockTransport();

  const noopFromMissing = initErrorTrackerFromSiteMeta(
    create(GetSiteMetaResponseSchema, {
      edition: "oss",
      cellId: "cell-oss",
    }),
    { transport: mock.transport },
  );
  assert.equal(noopFromMissing.enabled, false);

  const noopFromWhitespace = createErrorTracker(
    { dsn: "   ", environment: "dev" },
    { transport: mock.transport },
  );
  assert.equal(noopFromWhitespace.enabled, false);

  noopFromMissing.setPrincipal({ actorId: "actor-1", teamId: "team-1", plane: "customer" });
  noopFromMissing.addBreadcrumb({ category: "ui", message: "clicked" });
  const eventId = noopFromMissing.captureException(new Error("boom"));
  assert.equal(eventId, undefined);
  const uninstall = noopFromMissing.installGlobalHandlers();
  uninstall();

  const interceptor = createErrorTrackingInterceptor(noopFromMissing);
  const passthrough = interceptor(async () => ({
    stream: false,
    service: SiteService,
    method: SiteService.method.getSiteMeta,
    header: new Headers(),
    trailer: new Headers(),
    message: {},
  }));
  await passthrough(makeMockRpcRequest());

  assert.equal(await noopFromMissing.flush(100), true);
  assert.equal(await noopFromMissing.close(100), true);
  assert.equal(mock.events.length, 0);
  assert.equal(mock.envelopes.length, 0);
});

test("initErrorTrackerFromSiteMeta supports standalone OSS without cellId and stamps optional cellId, principal UUIDs, and custom pathRedactors", async () => {
  const standaloneMock = createMockTransport();
  const standaloneTracker = initErrorTrackerFromSiteMeta(
    {
      edition: "oss",
      errorTracking: {
        dsn: TEST_DSN,
        environment: "self-hosted",
        release: "v2.0.0",
        sampleRate: 1.0,
      },
    },
    { transport: standaloneMock.transport },
  );
  assert.equal(standaloneTracker.enabled, true);
  standaloneTracker.captureException(new Error("standalone oss error"));
  await standaloneTracker.flush(1000);
  assert.equal(standaloneMock.events.length, 1);
  assert.equal(standaloneMock.events[0].tags?.edition, "oss");
  assert.equal("cell_id" in (standaloneMock.events[0].tags ?? {}), false);
  await standaloneTracker.close(1000);

  const mock = createMockTransport();
  const meta = create(GetSiteMetaResponseSchema, {
    edition: "cloud",
    cellId: "cell-us-west-1",
    errorTracking: create(ErrorTrackingConfigSchema, {
      dsn: TEST_DSN,
      environment: "staging",
      release: "v2.1.0",
      sampleRate: 1.0,
    }),
  });

  const tracker = initErrorTrackerFromSiteMeta(meta, {
    transport: mock.transport,
    pathRedactors: [/\/hook-secret\/[^/?#\s"'<>]+/g],
  });
  assert.equal(tracker.enabled, true);

  tracker.setPrincipal({
    actorId: "0195a1b2-0000-7000-8000-000000000001",
    teamId: "0195a1b3-0000-7000-8000-000000000002",
    plane: "customer",
  });

  tracker.captureException(
    new Error(
      "request failed for https://hooks.example.invalid/hook-secret/123456:SECRET_TOKEN/deliver?token=abc&user=bob with Bearer top-secret-jwt",
    ),
    {
      tags: {
        safe_tag: "ok",
        api_token: "should-be-redacted",
      },
    },
  );

  await tracker.flush(1000);
  assert.equal(mock.events.length, 1);

  const event = mock.events[0];
  assert.equal(event.environment, "staging");
  assert.equal(event.release, "v2.1.0");
  assert.equal(event.tags?.edition, "cloud");
  assert.equal(event.tags?.cell_id, "cell-us-west-1");
  assert.equal(event.tags?.["tenant.id"], "0195a1b3-0000-7000-8000-000000000002");
  assert.equal(event.tags?.["auth.plane"], "customer");
  assert.equal(event.tags?.safe_tag, "ok");
  assert.equal(event.tags?.api_token, "[REDACTED]");

  assert.deepEqual(event.user, { id: "0195a1b2-0000-7000-8000-000000000001" });

  const exValue = event.exception?.values?.[0]?.value ?? "";
  assert.ok(!exValue.includes("123456:SECRET_TOKEN"), `path secret leaked: ${exValue}`);
  assert.ok(!exValue.includes("=abc"), `query token leaked: ${exValue}`);
  assert.ok(!exValue.includes("=bob"), `query user leaked: ${exValue}`);
  assert.ok(!exValue.includes("top-secret-jwt"), `bearer token leaked: ${exValue}`);
  assert.ok(exValue.includes("https://hooks.example.invalid[REDACTED]/deliver"));
  assert.ok(exValue.includes("?token=[REDACTED]&user=[REDACTED]"));
  assert.ok(exValue.includes("Bearer [REDACTED]"));

  tracker.setPrincipal(null);
  tracker.captureException(new Error("after logout"));
  await tracker.flush(1000);
  assert.equal(mock.events.length, 2);
  assert.equal(mock.events[1].user, undefined);
  assert.equal(mock.events[1].tags?.["tenant.id"], undefined);
  assert.equal(mock.events[1].tags?.["auth.plane"], undefined);

  await tracker.close(1000);
});

test("scrubErrorEvent strips user PII, request cookies/headers/data/query values, and applies pluggable pathRedactors", () => {
  const defaultScrubbed = scrubErrorEvent({
    type: undefined,
    message: "failed GET /webhooks/tok-123/updates?token=secret123 Bearer abc.def.ghi",
    user: {
      id: "0195a1b2-0000-7000-8000-000000000001",
      email: "user@example.com",
      ip_address: "203.0.113.10",
      username: "alice",
    },
    request: {
      url: "https://app.example.com/webhooks/tok-555/callback?code=oauth123&state=xyz",
      query_string: "code=oauth123&state=xyz",
      cookies: { __Host_memoh_sid: "secret-cookie" },
      headers: { authorization: "Bearer raw-header-secret" },
      data: { password: "hunter2" },
    },
    exception: {
      values: [{ type: "Error", value: "GET https://x.test/webhooks/tok-1?secret=foo Bearer tok" }],
    },
  });

  assert.deepEqual(defaultScrubbed.user, { id: "0195a1b2-0000-7000-8000-000000000001" });
  assert.equal(defaultScrubbed.request?.cookies, undefined);
  assert.equal(defaultScrubbed.request?.headers, undefined);
  assert.equal(defaultScrubbed.request?.data, undefined);
  assert.equal(
    defaultScrubbed.request?.url,
    "https://app.example.com/webhooks/tok-555/callback?code=[REDACTED]&state=[REDACTED]",
  );
  assert.equal(defaultScrubbed.request?.query_string, "code=[REDACTED]&state=[REDACTED]");
  assert.equal(
    defaultScrubbed.message,
    "failed GET /webhooks/tok-123/updates?token=[REDACTED] Bearer [REDACTED]",
  );
  assert.equal(
    defaultScrubbed.exception?.values?.[0]?.value,
    "GET https://x.test/webhooks/tok-1?secret=[REDACTED] Bearer [REDACTED]",
  );

  const customScrubbed = scrubErrorEvent(
    {
      type: undefined,
      message: "failed GET /webhooks/tok-999/updates?token=secret123 Bearer abc.def.ghi",
      request: {
        url: "https://app.example.com/webhooks/tok-555/callback?code=oauth123",
      },
      exception: {
        values: [{ type: "Error", value: "GET https://x.test/webhooks/tok-1?secret=foo" }],
      },
    },
    { pathRedactors: [/\/webhooks\/[^/?#\s"'<>]+/] },
  );
  assert.equal(
    customScrubbed.message,
    "failed GET [REDACTED]/updates?token=[REDACTED] Bearer [REDACTED]",
  );
  assert.equal(
    customScrubbed.request?.url,
    "https://app.example.com[REDACTED]/callback?code=[REDACTED]",
  );
  assert.equal(
    customScrubbed.exception?.values?.[0]?.value,
    "GET https://x.test[REDACTED]?secret=[REDACTED]",
  );
});

test("createErrorTrackingInterceptor ignores 4xx/canceled/network errors and captures 5xx with OTel trace context", async () => {
  const mock = createMockTransport();
  const tracker = initErrorTrackerFromSiteMeta(
    create(GetSiteMetaResponseSchema, {
      edition: "oss",
      cellId: "cell-1",
      errorTracking: create(ErrorTrackingConfigSchema, { dsn: TEST_DSN }),
    }),
    { transport: mock.transport },
  );

  const trackingInterceptor = createErrorTrackingInterceptor(tracker);

  const runWithInterceptors = async (req, handler) => {
    const chain = trackingInterceptor(apiErrorInterceptor(handler));
    return await chain(req);
  };

  // 1. Successful RPC records breadcrumb with x-request-id and x-trace-id and injects zero tracing headers
  const okReq = makeMockRpcRequest();
  await runWithInterceptors(okReq, async (req) => {
    assert.equal(req.header.get("sentry-trace"), null);
    assert.equal(req.header.get("baggage"), null);
    return {
      stream: false,
      service: SiteService,
      method: SiteService.method.getSiteMeta,
      header: new Headers({
        "x-request-id": "req-ok-1",
        "x-trace-id": VALID_TRACE_ID,
      }),
      trailer: new Headers(),
      message: {},
    };
  });

  // 2. Ignored statuses & client errors: 400, 401, 403, 404, 429, 499, AbortError, wrapped ConnectError(TypeError)
  const ignoredCases = [
    new MemohApiError({
      code: "bad_input",
      kind: "invalid_input",
      status: 400,
      message: "bad input",
      retryable: false,
      retryAfterMs: null,
      requestId: "req-400",
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: null,
    }),
    new ConnectError("unauthenticated", Code.Unauthenticated),
    new ConnectError("forbidden", Code.PermissionDenied),
    new ConnectError("not found", Code.NotFound),
    new ConnectError("rate limited", Code.ResourceExhausted, new Headers({ "retry-after": "5" })),
    new ConnectError("canceled", Code.Canceled),
    new DOMException("aborted", "AbortError"),
    new ConnectError("fetch failed", Code.Unknown, undefined, undefined, new TypeError("Failed to fetch")),
  ];

  for (const err of ignoredCases) {
    await assert.rejects(async () => {
      await runWithInterceptors(makeMockRpcRequest(), async () => {
        throw err;
      });
    });
  }

  await tracker.flush(1000);
  assert.equal(mock.events.length, 0, "expected zero events for 200/4xx/canceled/network");

  // 3. Genuine 500 error with ErrorDetail + OTel traceId
  const detail500 = create(ErrorDetailSchema, {
    code: "site.store_failed",
    kind: "internal",
    httpStatus: 500,
    requestId: "req-500-1",
    traceId: VALID_TRACE_ID,
  });
  const ce500 = new ConnectError("internal failure", Code.Internal, undefined, [
    { desc: ErrorDetailSchema, value: detail500 },
  ]);

  await assert.rejects(
    async () => {
      await runWithInterceptors(makeMockRpcRequest(), async () => {
        throw ce500;
      });
    },
    (thrown) => thrown instanceof MemohApiError && thrown.status === 500,
  );

  await tracker.flush(1000);
  assert.equal(mock.events.length, 1);

  const event500 = mock.events[0];
  assert.equal(event500.level, "error");
  assert.deepEqual(event500.contexts?.trace, {
    trace_id: VALID_TRACE_ID,
    op: "rpc.client",
    description: "/memoh.site.v1.SiteService/GetSiteMeta",
  });
  assert.equal(event500.tags?.["apperr.code"], "site.store_failed");
  assert.equal(event500.tags?.["apperr.kind"], "internal");
  assert.equal(event500.tags?.["rpc.procedure"], "/memoh.site.v1.SiteService/GetSiteMeta");
  assert.equal(event500.tags?.["http.status_code"], 500);
  assert.equal(event500.tags?.["request.id"], "req-500-1");
  assert.equal(event500.tags?.trace_id, VALID_TRACE_ID);
  assert.deepEqual(event500.fingerprint, [
    "memoh-rpc-5xx",
    "/memoh.site.v1.SiteService/GetSiteMeta",
    "site.store_failed",
  ]);
  assert.equal(event500.exception?.values?.[0]?.mechanism?.handled, true);

  const rpcBreadcrumbs = (event500.breadcrumbs ?? []).filter((b) => b.category === "rpc");
  assert.equal(rpcBreadcrumbs.length, 10);
  assert.deepEqual(rpcBreadcrumbs[0]?.data, {
    procedure: "/memoh.site.v1.SiteService/GetSiteMeta",
    status: 200,
    code: "ok",
    request_id: "req-ok-1",
    trace_id: VALID_TRACE_ID,
  });
  assert.equal(rpcBreadcrumbs[8]?.data?.code, "client.network_error");
  assert.equal(rpcBreadcrumbs[8]?.data?.status, 0);

  await tracker.close(1000);
});

test("createReactRootErrorHandlers captures uncaught/caught with componentStack and breadcrumbs recoverable", async () => {
  const mock = createMockTransport();
  const tracker = createErrorTracker({ dsn: TEST_DSN }, { transport: mock.transport });
  const handlers = createReactRootErrorHandlers(tracker);

  handlers.onRecoverableError(new Error("hydration mismatch"), {
    componentStack: "\n    at App\n    at Root",
  });
  await tracker.flush(1000);
  assert.equal(mock.events.length, 0);

  handlers.onCaughtError(new Error("boundary caught"), {
    componentStack: "\n    at Widget\n    at ErrorBoundary",
  });
  handlers.onUncaughtError(new Error("uncaught render crash"), {
    componentStack: "\n    at CrashPage",
  });

  await tracker.flush(1000);
  assert.equal(mock.events.length, 2);

  const caughtEvent = mock.events[0];
  assert.equal(caughtEvent.exception?.values?.[0]?.mechanism?.handled, true);
  assert.deepEqual(caughtEvent.contexts?.react, {
    componentStack: "\n    at Widget\n    at ErrorBoundary",
  });
  const recoverableCrumb = (caughtEvent.breadcrumbs ?? []).find(
    (b) => b.category === "react.recoverable",
  );
  assert.equal(recoverableCrumb?.message, "hydration mismatch");

  const uncaughtEvent = mock.events[1];
  assert.equal(uncaughtEvent.exception?.values?.[0]?.mechanism?.handled, false);
  assert.deepEqual(uncaughtEvent.contexts?.react, {
    componentStack: "\n    at CrashPage",
  });

  await tracker.close(1000);
});

test("installGlobalHandlers registers, captures unhandled rejections, ignores non-fatal MemohApiError, and unregisters cleanly", async () => {
  const mock = createMockTransport();
  const tracker = createErrorTracker({ dsn: TEST_DSN }, { transport: mock.transport });

  const listeners = new Map();
  const fakeTarget = {
    addEventListener(type, fn) {
      listeners.set(type, fn);
    },
    removeEventListener(type, fn) {
      if (listeners.get(type) === fn) {
        listeners.delete(type);
      }
    },
  };

  const uninstall = tracker.installGlobalHandlers(fakeTarget);
  assert.equal(listeners.has("error"), true);
  assert.equal(listeners.has("unhandledrejection"), true);

  listeners.get("unhandledrejection")({
    reason: new MemohApiError({
      code: "not_found",
      kind: "not_found",
      status: 404,
      message: "missing",
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: null,
    }),
  });
  await tracker.flush(1000);
  assert.equal(mock.events.length, 0);

  listeners.get("error")({ error: new Error("window error") });
  listeners.get("unhandledrejection")({ reason: new Error("promise crash") });
  await tracker.flush(1000);
  assert.equal(mock.events.length, 2);
  assert.equal(mock.events[0].exception?.values?.[0]?.mechanism?.handled, false);
  assert.equal(mock.events[1].exception?.values?.[0]?.mechanism?.handled, false);

  // Deduplicates a 5xx MemohApiError already captured by captureException/interceptor when re-thrown to unhandledrejection.
  const fatal5xx = new MemohApiError({
    code: "internal.boom",
    kind: "internal",
    status: 500,
    message: "server failure",
    retryable: false,
    retryAfterMs: null,
    requestId: "req-dup-500",
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: null,
  });
  tracker.captureException(fatal5xx);
  listeners.get("unhandledrejection")({ reason: fatal5xx });
  listeners.get("error")({ error: fatal5xx });
  await tracker.flush(1000);
  assert.equal(mock.events.length, 3);

  uninstall();
  assert.equal(listeners.size, 0);
  await tracker.close(1000);
});

test("Vite hidden sourcemap & Sentry bundle define presets match specification and load cleanly from leaf subpath", () => {
  assert.deepEqual(MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS, { sourcemap: "hidden" });
  assert.deepEqual(MEMOH_SENTRY_BUNDLE_DEFINES, {
    __SENTRY_DEBUG__: "false",
    __SENTRY_TRACING__: "false",
  });
  assert.equal(buildOptionsSubpath.MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS.sourcemap, "hidden");
  assert.deepEqual(buildOptionsSubpath.MEMOH_SENTRY_BUNDLE_DEFINES, MEMOH_SENTRY_BUNDLE_DEFINES);

  const noopTracker = createNoopErrorTracker();
  assert.equal(noopTracker.enabled, false);
  assert.equal(noopTracker.captureException(new Error("ignored")), undefined);
});

test("createReactRootErrorHandlers reads boundary metadata from React 19 errorBoundary and scrubs extra payloads", async () => {
  const mock = createMockTransport();
  const tracker = createErrorTracker({ dsn: TEST_DSN }, { transport: mock.transport });
  const handlers = createReactRootErrorHandlers(tracker);

  const boundaryInstance = {
    getErrorTrackingMetadata: () => ({
      boundary: "section",
      feature: "account",
      tags: { region: "settings" },
    }),
  };

  handlers.onCaughtError(new Error("section exploded"), {
    componentStack: "\n    at AccountSection\n    at SectionErrorBoundary",
    errorBoundary: boundaryInstance,
  });

  tracker.captureException(new Error("extra leak check"), {
    extra: {
      secret_token: "raw-secret",
      nested: {
        url: "https://example.test/cb?code=123456 Bearer super-secret",
        password: "hidden",
      },
    },
  });

  await tracker.flush(1000);
  assert.equal(mock.events.length, 2);
  assert.equal(mock.events[0].tags?.boundary, "section");
  assert.equal(mock.events[0].tags?.feature, "account");
  assert.equal(mock.events[0].tags?.region, "settings");
  assert.equal(mock.events[0].contexts?.react?.componentStack, "\n    at AccountSection\n    at SectionErrorBoundary");

  const scrubbedExtra = mock.events[1].extra;
  assert.equal(scrubbedExtra?.secret_token, "[REDACTED]");
  assert.equal(scrubbedExtra?.nested?.password, "[REDACTED]");
  assert.equal(scrubbedExtra?.nested?.url, "https://example.test/cb?code=[REDACTED] Bearer [REDACTED]");

  await tracker.close(1000);
});

test("scrubErrorEvent scrubs shared extra refs, breaks cycles, and truncates deep extra subtrees without leaking secrets", () => {
  const shared = {
    password: "shared-secret",
    url: "https://example.test/cb?code=12345",
    safe: "ok",
  };
  const cyclic = {
    password: "cycle-secret",
    safe: "alive",
  };
  cyclic.self = cyclic;

  const extra = {
    first: shared,
    second: shared,
    list: [shared, shared],
    cyclic,
    deep: {
      l1: {
        l2: {
          l3: {
            l4: {
              l5: {
                leaf: "Bearer leaf-jwt",
                tooDeepObject: { password: "deep-secret", note: "Bearer deep-jwt" },
                tooDeepArray: [{ token: "arr-secret" }],
              },
            },
          },
        },
      },
    },
  };
  extra.rootSelf = extra;

  const scrubbed = scrubErrorEvent({
    type: undefined,
    extra,
  });

  assert.deepEqual(scrubbed.extra?.first, {
    password: "[REDACTED]",
    url: "https://example.test/cb?code=[REDACTED]",
    safe: "ok",
  });
  assert.deepEqual(scrubbed.extra?.second, {
    password: "[REDACTED]",
    url: "https://example.test/cb?code=[REDACTED]",
    safe: "ok",
  });
  assert.deepEqual(scrubbed.extra?.list, [
    {
      password: "[REDACTED]",
      url: "https://example.test/cb?code=[REDACTED]",
      safe: "ok",
    },
    {
      password: "[REDACTED]",
      url: "https://example.test/cb?code=[REDACTED]",
      safe: "ok",
    },
  ]);
  assert.equal(shared.password, "shared-secret");

  assert.deepEqual(scrubbed.extra?.cyclic, {
    password: "[REDACTED]",
    safe: "alive",
    self: "[Circular]",
  });
  assert.equal(scrubbed.extra?.rootSelf, "[Circular]");

  const l5 = scrubbed.extra?.deep?.l1?.l2?.l3?.l4?.l5;
  assert.equal(l5?.leaf, "Bearer [REDACTED]");
  assert.equal(l5?.tooDeepObject, "[Truncated]");
  assert.equal(l5?.tooDeepArray, "[Truncated]");

  const serialized = JSON.stringify(scrubbed);
  for (const leaked of [
    "shared-secret",
    "cycle-secret",
    "deep-secret",
    "deep-jwt",
    "arr-secret",
    "leaf-jwt",
    "12345",
  ]) {
    assert.ok(!serialized.includes(leaked), `unexpected secret leaked: ${leaked}`);
  }
});

test("createLazyErrorTracker replays pending principal, merges default redactors, and guards teardown races", async () => {
  const mock = createMockTransport();
  let resolveLoader;
  const loaderPromise = new Promise((resolve) => {
    resolveLoader = resolve;
  });

  const controller = createLazyErrorTracker(() => loaderPromise, {
    pathRedactors: [/\/secret-seg\/[^/?#\s"'<>]+/g],
    transport: mock.transport,
  });

  controller.setPrincipal({ actorId: "user_1", teamId: "team_9", plane: "customer" });
  const initPromise = controller.initFromSiteMeta({
    edition: "cloud",
    cellId: "cell-1",
    errorTracking: { dsn: TEST_DSN, environment: "test", release: "v2", sampleRate: 1 },
  });

  // Teardown while loader is still pending should cancel activation cleanly.
  controller.teardown();
  resolveLoader({ initErrorTrackerFromSiteMeta });
  await initPromise;
  assert.equal(controller.tracker.enabled, false);

  // Fresh init succeeds and applies both pending principal and default pathRedactors.
  controller.setPrincipal({ actorId: "user_2", teamId: "team_42", plane: "customer" });
  await controller.initFromSiteMeta({
    edition: "cloud",
    cellId: "cell-1",
    errorTracking: { dsn: TEST_DSN, environment: "test", release: "v2", sampleRate: 1 },
  });
  assert.equal(controller.tracker.enabled, true);

  controller.tracker.captureException(new Error("failed at https://api.test/secret-seg/top-secret/run"));
  await controller.tracker.flush(1000);
  assert.equal(mock.events.length, 1);
  assert.equal(mock.events[0].user?.id, "user_2");
  assert.equal(mock.events[0].tags?.["tenant.id"], "team_42");
  assert.equal(mock.events[0].exception?.values?.[0]?.value, "failed at https://api.test[REDACTED]/run");

  await controller.tracker.close(1000);
  controller.teardown();
});
