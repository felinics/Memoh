import assert from "node:assert/strict";
import test from "node:test";
import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { getClient, getReplay } from "@sentry/browser";
import {
  ErrorDetailSchema,
  ErrorTrackingConfigSchema,
  GetSiteMetaResponseSchema,
  MEMOH_SENTRY_BUNDLE_DEFINES,
  MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS,
  MemohApiError,
  SAFE_UI_QUERY_KEYS,
  SiteService,
  apiErrorInterceptor,
  createErrorTracker,
  createErrorTrackingInterceptor,
  createLazyErrorTracker,
  createMemohSentryBundleDefines,
  createNoopErrorTracker,
  createReactRootErrorHandlers,
  initErrorTrackerFromSiteMeta,
  resolveSafeSentryTunnel,
  scrubBreadcrumb,
  scrubErrorEvent,
  scrubReplayEvent,
  scrubReplayRecordingEvent,
} from "../node_modules/.cache/api-sdk-test/index.js";
import * as errorTrackingReplaySubpath from "../node_modules/.cache/api-sdk-test/error-tracking-replay.js";
import * as buildOptionsSubpath from "../src/build-options.js";

const TEST_DSN = "https://publickey@sentry.example.invalid/42";
const VALID_TRACE_ID = "0123456789abcdef0123456789abcdef";

function findSnapshotNodeById(node, id) {
  if (!node || typeof node !== "object") {
    return null;
  }
  if (node.attributes?.id === id) {
    return node;
  }
  for (const child of node.childNodes ?? []) {
    const found = findSnapshotNodeById(child, id);
    if (found) {
      return found;
    }
  }
  return null;
}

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
  assert.deepEqual(createMemohSentryBundleDefines(), MEMOH_SENTRY_BUNDLE_DEFINES);
  assert.deepEqual(createMemohSentryBundleDefines({ release: "   " }), MEMOH_SENTRY_BUNDLE_DEFINES);
  assert.equal("__SENTRY_RELEASE__" in createMemohSentryBundleDefines(), false);
  assert.deepEqual(createMemohSentryBundleDefines({ release: "  web@2.1.0+abc  " }), {
    __SENTRY_DEBUG__: "false",
    __SENTRY_TRACING__: "false",
    __SENTRY_RELEASE__: '"web@2.1.0+abc"',
  });
  assert.deepEqual(
    buildOptionsSubpath.createMemohSentryBundleDefines({ release: "web@2.1.0" }),
    createMemohSentryBundleDefines({ release: "web@2.1.0" }),
  );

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

test("bound Sentry browser client installs curated CORS-safe integrations, links Error.cause, filters noise, captures HttpContext, and detaches cleanly on close", async () => {
  const mock = createMockTransport();
  const prevLocation = Object.getOwnPropertyDescriptor(globalThis, "location");
  const prevDocument = Object.getOwnPropertyDescriptor(globalThis, "document");

  const mockLocation = {
    href: "https://app.example.test/settings?token=secret-query-val&tab=security",
  };
  Object.defineProperty(globalThis, "location", {
    configurable: true,
    value: mockLocation,
  });
  Object.defineProperty(globalThis, "document", {
    configurable: true,
    value: {
      location: mockLocation,
      referrer: "https://ref.example.test/login?code=oauth-secret",
    },
  });

  const tracker = createErrorTracker(
    { dsn: TEST_DSN, environment: "production", release: "srv-1.0.0", sampleRate: 1.0 },
    { app: "web", transport: mock.transport },
  );

  try {
    const client = getClient();
    assert.ok(client, "expected bound Sentry client to be active");
    assert.deepEqual(client.getOptions().tracePropagationTargets, []);

    for (const expectedName of [
      "EventFilters",
      "FunctionToString",
      "BrowserApiErrors",
      "Breadcrumbs",
      "Console",
      "LinkedErrors",
      "Dedupe",
      "HttpContext",
      "CultureContext",
      "BrowserSession",
    ]) {
      assert.ok(
        client.getIntegrationByName(expectedName),
        `expected curated integration ${expectedName} to be installed`,
      );
    }
    for (const forbiddenName of [
      "BrowserTracing",
      "FetchTracing",
      "XhrTracing",
      "GlobalHandlers",
      "Replay",
    ]) {
      assert.equal(
        client.getIntegrationByName(forbiddenName),
        undefined,
        `must not install integration ${forbiddenName}`,
      );
    }

    // Console breadcrumbs are captured and scrubbed of secrets before leaving the client.
    console.warn("session refresh failed Bearer top-secret-console-jwt https://api.test/cb?code=abc", {
      password: "console-password",
      safe: "visible",
    });

    // EventFilters drops known browser noise such as ResizeObserver loop notifications.
    tracker.captureException(new Error("ResizeObserver loop completed with undelivered notifications."));
    await tracker.flush(1000);
    assert.equal(mock.events.length, 0);

    // LinkedErrors preserves Error.cause chains, HttpContext captures scrubbed page URL without headers.
    const rootCause = new Error("root database timeout");
    const outerError = new Error("profile render failed", { cause: rootCause });
    tracker.captureException(outerError);
    await tracker.flush(1000);

    assert.equal(mock.events.length, 1);
    const event = mock.events[0];
    assert.equal(event.tags?.app, "web");
    assert.equal(event.request?.headers, undefined);
    assert.equal(event.request?.cookies, undefined);
    assert.equal(
      event.request?.url,
      "https://app.example.test/settings?token=[REDACTED]&tab=security",
      `unexpected request.url: ${event.request?.url}`,
    );
    assert.ok(event.contexts?.culture?.locale, "expected CultureContext locale");

    const exceptionValues = (event.exception?.values ?? []).map((item) => item.value);
    assert.ok(exceptionValues.includes("root database timeout"), `missing root cause in ${JSON.stringify(exceptionValues)}`);
    assert.ok(exceptionValues.includes("profile render failed"), `missing outer error in ${JSON.stringify(exceptionValues)}`);

    const consoleCrumb = (event.breadcrumbs ?? []).find(
      (b) => b.category === "console" && typeof b.message === "string" && b.message.includes("session refresh failed"),
    );
    assert.ok(consoleCrumb, "expected console breadcrumb to be recorded");
    assert.ok(!consoleCrumb.message.includes("top-secret-console-jwt"));
    assert.ok(!consoleCrumb.message.includes("=abc"));
    assert.ok(consoleCrumb.message.includes("Bearer [REDACTED]"));
    const serializedCrumbData = JSON.stringify(consoleCrumb.data);
    assert.ok(!serializedCrumbData.includes("console-password"));
    assert.ok(!serializedCrumbData.includes("top-secret-console-jwt"));
    assert.ok(!serializedCrumbData.includes("=abc"));
    assert.ok(serializedCrumbData.includes("[REDACTED]"));
  } finally {
    await tracker.close(1000);
    if (prevLocation) {
      Object.defineProperty(globalThis, "location", prevLocation);
    } else {
      delete globalThis.location;
    }
    if (prevDocument) {
      Object.defineProperty(globalThis, "document", prevDocument);
    } else {
      delete globalThis.document;
    }
  }

  assert.equal(tracker.enabled, false);
  assert.equal(getClient(), undefined);

  // Subsequent tracker starts with completely clean scopes (no leaked `app` tag or breadcrumbs).
  const nextMock = createMockTransport();
  const nextTracker = createErrorTracker(
    { dsn: TEST_DSN, environment: "staging", release: "srv-2.0.0" },
    { transport: nextMock.transport },
  );
  nextTracker.captureException(new Error("isolated second tracker"));
  await nextTracker.flush(1000);
  assert.equal(nextMock.events.length, 1);
  assert.equal("app" in (nextMock.events[0].tags ?? {}), false);
  assert.equal(
    (nextMock.events[0].breadcrumbs ?? []).some(
      (b) => typeof b.message === "string" && b.message.includes("session refresh failed"),
    ),
    false,
  );
  await nextTracker.close(1000);
  assert.equal(getClient(), undefined);
});

test("release precedence prefers options.release, then compile-time __SENTRY_RELEASE__, then backend config.release", async () => {
  const prevRelease = Object.getOwnPropertyDescriptor(globalThis, "__SENTRY_RELEASE__");
  try {
    // 1. Backend fallback when neither option nor compile-time release is set.
    delete globalThis.__SENTRY_RELEASE__;
    const mock1 = createMockTransport();
    const t1 = createErrorTracker(
      { dsn: TEST_DSN, release: "backend-v2.0.0" },
      { transport: mock1.transport },
    );
    t1.captureException(new Error("release fallback check"));
    await t1.flush(1000);
    assert.equal(mock1.events[0]?.release, "backend-v2.0.0");
    await t1.close(1000);

    // 2. Compile-time __SENTRY_RELEASE__ overrides backend config.release.
    globalThis.__SENTRY_RELEASE__ = "frontend-build-abc123";
    const mock2 = createMockTransport();
    const t2 = createErrorTracker(
      { dsn: TEST_DSN, release: "backend-v2.0.0" },
      { transport: mock2.transport },
    );
    t2.captureException(new Error("compile-time release override check"));
    await t2.flush(1000);
    assert.equal(mock2.events[0]?.release, "frontend-build-abc123");
    await t2.close(1000);

    // 3. Explicit options.release wins over both compile-time __SENTRY_RELEASE__ and backend config.release.
    const mock3 = createMockTransport();
    const t3 = createErrorTracker(
      { dsn: TEST_DSN, release: "backend-v2.0.0" },
      { release: "explicit-web-v3.0.0", transport: mock3.transport },
    );
    t3.captureException(new Error("explicit release override check"));
    await t3.flush(1000);
    assert.equal(mock3.events[0]?.release, "explicit-web-v3.0.0");
    await t3.close(1000);

    // 4. Whitespace-only compile-time __SENTRY_RELEASE__ falls back to backend config.release.
    globalThis.__SENTRY_RELEASE__ = "   ";
    const mock4 = createMockTransport();
    const t4 = createErrorTracker(
      { dsn: TEST_DSN, release: "backend-v2.0.0" },
      { transport: mock4.transport },
    );
    t4.captureException(new Error("whitespace compile-time release fallback check"));
    await t4.flush(1000);
    assert.equal(mock4.events[0]?.release, "backend-v2.0.0");
    await t4.close(1000);
  } finally {
    if (prevRelease) {
      Object.defineProperty(globalThis, "__SENTRY_RELEASE__", prevRelease);
    } else {
      delete globalThis.__SENTRY_RELEASE__;
    }
  }
});

test("installGlobalHandlers handles ErrorEvent with error: null, ignores bare Script error., and falls back to non-empty message", async () => {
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
  try {
    const onError = listeners.get("error");
    onError({ error: null, message: "Script error." });
    onError({ error: null, message: "Script error" });
    onError({ error: undefined, message: "  Script error.  " });
    onError({ error: null, message: "   " });
    onError({ error: null });
    onError(null);
    await tracker.flush(1000);
    assert.equal(mock.events.length, 0, "expected cross-origin Script error. and empty ErrorEvent to be ignored");

    onError({ error: null, message: "Uncaught ReferenceError: widget is not defined" });
    await tracker.flush(1000);
    assert.equal(mock.events.length, 1);
    assert.equal(
      mock.events[0].exception?.values?.[0]?.value,
      "Uncaught ReferenceError: widget is not defined",
    );
    assert.equal(mock.events[0].exception?.values?.[0]?.mechanism?.type, "onerror");
    assert.equal(mock.events[0].exception?.values?.[0]?.mechanism?.handled, false);
  } finally {
    uninstall();
    await tracker.close(1000);
  }
});

test("createLazyErrorTracker buffers bounded pre-init breadcrumbs and deduped exceptions, flushes on activation, and drops on empty DSN or teardown", async () => {
  // 1. Flush buffered breadcrumbs & exceptions on activation (with bounded limits and object dedupe).
  const mock = createMockTransport();
  const controller = createLazyErrorTracker(
    async () => ({ initErrorTrackerFromSiteMeta }),
    { transport: mock.transport },
  );

  for (let i = 1; i <= 35; i += 1) {
    controller.tracker.addBreadcrumb({ category: "boot", message: `step-${i}` });
  }
  const sharedBootErr = new Error("duplicate boot error");
  controller.tracker.captureException(sharedBootErr, { tags: { phase: "boot" } });
  controller.tracker.captureException(sharedBootErr, { tags: { phase: "boot-dup" } });
  for (let i = 2; i <= 25; i += 1) {
    controller.tracker.captureException(new Error(`boot failure ${i}`));
  }

  assert.equal(controller.tracker.enabled, false);
  assert.equal(mock.events.length, 0);

  await controller.initFromSiteMeta({
    edition: "oss",
    errorTracking: { dsn: TEST_DSN, environment: "prod", release: "v2.0.0", sampleRate: 1 },
  });
  await controller.tracker.flush(1000);

  assert.equal(controller.tracker.enabled, true);
  assert.equal(mock.events.length, 20, "expected bounded max 20 buffered exceptions");
  assert.equal(mock.events[0].exception?.values?.[0]?.value, "duplicate boot error");
  assert.equal(mock.events[0].tags?.phase, "boot");
  assert.equal(mock.events[19].exception?.values?.[0]?.value, "boot failure 20");

  const bootCrumbs = (mock.events[0].breadcrumbs ?? []).filter((b) => b.category === "boot");
  assert.equal(bootCrumbs.length, 30, "expected bounded max 30 buffered breadcrumbs");
  assert.equal(bootCrumbs[0]?.message, "step-6");
  assert.equal(bootCrumbs[29]?.message, "step-35");

  await controller.tracker.close(1000);
  controller.teardown();

  // 2. Empty DSN drops pre-init buffers and never calls loadRuntime.
  let runtimeLoads = 0;
  const emptyMock = createMockTransport();
  const disabledController = createLazyErrorTracker(
    async () => {
      runtimeLoads += 1;
      return { initErrorTrackerFromSiteMeta };
    },
    { transport: emptyMock.transport },
  );
  disabledController.tracker.addBreadcrumb({ category: "boot", message: "should-drop" });
  disabledController.tracker.captureException(new Error("should be discarded on empty dsn"));
  await disabledController.initFromSiteMeta({
    edition: "oss",
    errorTracking: { dsn: "", environment: "dev" },
  });
  assert.equal(runtimeLoads, 0);
  assert.equal(disabledController.tracker.enabled, false);

  // Even if initialized later with a real DSN, previously discarded pre-init items must NOT replay.
  await disabledController.initFromSiteMeta({
    edition: "oss",
    errorTracking: { dsn: TEST_DSN, environment: "prod", sampleRate: 1 },
  });
  await disabledController.tracker.flush(1000);
  assert.equal(runtimeLoads, 1);
  assert.equal(emptyMock.events.length, 0);
  await disabledController.tracker.close(1000);
  disabledController.teardown();

  // 3. Teardown before activation discards buffered exceptions and breadcrumbs cleanly.
  const teardownMock = createMockTransport();
  const teardownController = createLazyErrorTracker(
    async () => ({ initErrorTrackerFromSiteMeta }),
    { transport: teardownMock.transport },
  );
  teardownController.tracker.addBreadcrumb({ category: "boot", message: "stale-crumb" });
  teardownController.tracker.captureException(new Error("stale pre-teardown error"));
  teardownController.teardown();

  await teardownController.initFromSiteMeta({
    edition: "oss",
    errorTracking: { dsn: TEST_DSN, environment: "prod", sampleRate: 1 },
  });
  await teardownController.tracker.flush(1000);
  assert.equal(teardownMock.events.length, 0);
  await teardownController.tracker.close(1000);
  teardownController.teardown();
});

test("Replay lazy loader is called ONLY when loadReplay is provided and a replay sample rate > 0, and enforces locked privacy defaults", async () => {
  // 1. Omitted loadReplay never attaches Replay even if rates are non-zero.
  const noLoaderMock = createMockTransport();
  const noLoaderCtrl = createLazyErrorTracker(
    async () => ({ initErrorTrackerFromSiteMeta }),
    { transport: noLoaderMock.transport },
  );
  await noLoaderCtrl.initFromSiteMeta({
    edition: "cloud",
    errorTracking: {
      dsn: TEST_DSN,
      environment: "prod",
      sampleRate: 1,
      replaySessionSampleRate: 0.5,
      replayOnErrorSampleRate: 1.0,
    },
  });
  assert.equal(getClient()?.getIntegrationByName("Replay"), undefined);
  await noLoaderCtrl.tracker.close(1000);
  noLoaderCtrl.teardown();

  // 2. Provided loadReplay is NEVER called when both replay rates are 0 or omitted.
  let replayLoaderCalls = 0;
  const zeroRateMock = createMockTransport();
  const zeroRateCtrl = createLazyErrorTracker(
    async () => ({ initErrorTrackerFromSiteMeta }),
    {
      transport: zeroRateMock.transport,
      loadReplay: async () => {
        replayLoaderCalls += 1;
        return errorTrackingReplaySubpath;
      },
    },
  );
  await zeroRateCtrl.initFromSiteMeta({
    edition: "oss",
    errorTracking: {
      dsn: TEST_DSN,
      environment: "prod",
      sampleRate: 1,
      replaySessionSampleRate: 0,
      replayOnErrorSampleRate: 0,
    },
  });
  assert.equal(replayLoaderCalls, 0);
  assert.equal(getClient()?.getIntegrationByName("Replay"), undefined);
  await zeroRateCtrl.tracker.close(1000);
  zeroRateCtrl.teardown();

  // 3. Provided loadReplay IS called when replayOnErrorSampleRate > 0 and attaches Replay cleanly.
  const activeMock = createMockTransport();
  const activeCtrl = createLazyErrorTracker(
    async () => ({ initErrorTrackerFromSiteMeta }),
    {
      transport: activeMock.transport,
      replayOptions: { extraBlockSelectors: [".mfa-secret"] },
      loadReplay: async () => {
        replayLoaderCalls += 1;
        return errorTrackingReplaySubpath;
      },
    },
  );
  await activeCtrl.initFromSiteMeta({
    edition: "oss",
    errorTracking: {
      dsn: TEST_DSN,
      environment: "prod",
      sampleRate: 1,
      replaySessionSampleRate: 0,
      replayOnErrorSampleRate: 0.25,
    },
  });
  assert.equal(replayLoaderCalls, 1);
  const activeClient = getClient();
  assert.ok(activeClient?.getIntegrationByName("Replay"), "expected Replay integration to be attached");
  assert.equal(activeClient?.getOptions().replaysSessionSampleRate, 0);
  assert.equal(activeClient?.getOptions().replaysOnErrorSampleRate, 0.25);
  await activeCtrl.tracker.close(1000);
  activeCtrl.teardown();
  assert.equal(getClient(), undefined);

  // 4. Teardown race while loadReplay is pending prevents stale Replay attachment.
  let resolveReplay;
  const pendingReplay = new Promise((resolve) => {
    resolveReplay = resolve;
  });
  let attachCalls = 0;
  const raceMock = createMockTransport();
  const raceCtrl = createLazyErrorTracker(
    async () => ({ initErrorTrackerFromSiteMeta }),
    {
      transport: raceMock.transport,
      loadReplay: () => pendingReplay,
    },
  );
  const raceInit = raceCtrl.initFromSiteMeta({
    edition: "oss",
    errorTracking: {
      dsn: TEST_DSN,
      replaySessionSampleRate: 0.1,
    },
  });
  await Promise.resolve();
  raceCtrl.teardown();
  resolveReplay({
    attachReplayIntegration() {
      attachCalls += 1;
      return true;
    },
  });
  await raceInit;
  assert.equal(attachCalls, 0);

  // 5. Privacy defaults and direct attachReplayIntegration guards.
  assert.equal(Object.isFrozen(errorTrackingReplaySubpath.MEMOH_REPLAY_UNMASK_SELECTORS), true);
  assert.equal(Object.isFrozen(errorTrackingReplaySubpath.MEMOH_REPLAY_UNBLOCK_SELECTORS), true);
  assert.deepEqual(errorTrackingReplaySubpath.MEMOH_REPLAY_UNMASK_SELECTORS, [
    ".sentry-unmask",
    "[data-sentry-unmask]",
  ]);
  assert.deepEqual(errorTrackingReplaySubpath.MEMOH_REPLAY_UNBLOCK_SELECTORS, [
    ".sentry-unblock",
    "[data-sentry-unblock]",
    "svg.lucide",
  ]);
  assert.deepEqual(errorTrackingReplaySubpath.MEMOH_REPLAY_PRIVACY_DEFAULTS, {
    maskAllText: true,
    maskAllInputs: true,
    blockAllMedia: true,
    networkDetailAllowUrls: [],
    networkCaptureBodies: false,
    block: [".sentry-block", "[data-sentry-block]"],
    unmask: [".sentry-unmask", "[data-sentry-unmask]"],
    unblock: [".sentry-unblock", "[data-sentry-unblock]", "svg.lucide"],
  });
  assert.equal(errorTrackingReplaySubpath.attachReplayIntegration({ replayOnErrorSampleRate: 1 }), false);

  const replayInst = errorTrackingReplaySubpath.createReplayIntegration({
    extraBlockSelectors: [".secret-box", "[data-sentry-block]"],
    extraUnmaskSelectors: [".static-heading", " [data-sentry-unmask] ", ""],
    extraUnblockSelectors: [".brand-mark", "svg.lucide", "  "],
    mask: [".custom-sensitive", "input"],
  });
  assert.equal(replayInst.name, "Replay");
  assert.equal(replayInst._options?.maskAllText, true);
  assert.equal(replayInst._options?.maskAllInputs, true);
  assert.equal(replayInst._options?.blockAllMedia, true);
  assert.deepEqual(replayInst._options?.networkDetailAllowUrls, []);
  assert.equal(replayInst._options?.networkCaptureBodies, false);
  assert.deepEqual(replayInst._options?.block, [".sentry-block", "[data-sentry-block]", ".secret-box"]);
  assert.deepEqual(replayInst._options?.unmask, [
    ".sentry-unmask",
    "[data-sentry-unmask]",
    ".static-heading",
  ]);
  assert.deepEqual(replayInst._options?.unblock, [
    ".sentry-unblock",
    "[data-sentry-unblock]",
    "svg.lucide",
    ".brand-mark",
  ]);
  assert.deepEqual(replayInst._options?.mask, [
    "input",
    "textarea",
    "select",
    "option",
    "[contenteditable]",
    ".custom-sensitive",
  ]);
});

test("scrubErrorEvent scrubs history and console breadcrumb data without mutating safe RPC fields", () => {
  const scrubbed = scrubErrorEvent(
    {
      type: undefined,
      breadcrumbs: [
        {
          category: "navigation",
          data: {
            from: "/login?token=from-secret",
            to: "/hook-secret/12345:SECRET/done?code=oauth123",
          },
        },
        {
          category: "console",
          message: "Bearer console-jwt ?secret=abc",
          data: {
            logger: "console",
            arguments: ["failed Bearer arg-jwt", { api_token: "raw-tok", ok: "yes" }],
          },
        },
        {
          type: "http",
          category: "rpc",
          data: {
            procedure: "/memoh.site.v1.SiteService/GetSiteMeta",
            status: 200,
            code: "ok",
            request_id: "req-1",
            trace_id: VALID_TRACE_ID,
          },
        },
      ],
    },
    { pathRedactors: [/\/hook-secret\/[^/?#\s"'<>]+/g] },
  );

  assert.deepEqual(scrubbed.breadcrumbs?.[0]?.data, {
    from: "/login?token=[REDACTED]",
    to: "[REDACTED]/done?code=[REDACTED]",
  });
  assert.equal(scrubbed.breadcrumbs?.[1]?.message, "Bearer [REDACTED] ?secret=[REDACTED]");
  assert.deepEqual(scrubbed.breadcrumbs?.[1]?.data, {
    logger: "console",
    arguments: ["failed Bearer [REDACTED]", { api_token: "[REDACTED]", ok: "yes" }],
  });
  assert.deepEqual(scrubbed.breadcrumbs?.[2]?.data, {
    procedure: "/memoh.site.v1.SiteService/GetSiteMeta",
    status: 200,
    code: "ok",
    request_id: "req-1",
    trace_id: VALID_TRACE_ID,
  });
});

test("scrubBreadcrumb, scrubReplayEvent, and scrubReplayRecordingEvent strip URL query values, fragments, path secrets, and sensitive fields", () => {
  const pathRedactors = [
    /(?<=\/teams\/invites\/)[^/?#\s"'<>]+/g,
    /(?<=\bmc_ecc_)[^\s"'<>]+/g,
  ];

  const crumb = scrubBreadcrumb(
    {
      category: "navigation",
      message: "navigated Bearer secret-jwt",
      data: {
        from: "https://app.example.test/teams/invites/mc_tinv_123?token=abc#mc_ecc_frag1",
        to: "/#settings/account?code=xyz",
        password: "hidden",
      },
    },
    { pathRedactors },
  );
  assert.equal(crumb.message, "navigated Bearer [REDACTED]");
  assert.deepEqual(crumb.data, {
    from: "https://app.example.test/teams/invites/[REDACTED]?token=[REDACTED]#mc_ecc_[REDACTED]",
    to: "/#settings/account?code=[REDACTED]",
    password: "[REDACTED]",
  });

  const replayEvt = scrubReplayEvent(
    {
      type: "replay_event",
      urls: [
        "https://app.example.test/teams/invites/mc_tinv_999?token=q1&email=u@test.com#mc_ecc_secret",
        "https://app.example.test/settings?tab=security#section-secret",
      ],
      user: { id: "user-uuid-1", email: "pii@example.test", ip_address: "203.0.113.5" },
      request: {
        url: "https://app.example.test/teams/invites/mc_tinv_999?token=q1#mc_ecc_secret",
        headers: { authorization: "Bearer raw" },
        cookies: { sid: "raw-cookie" },
      },
      tags: { api_token: "raw-tag", safe: "ok" },
      extra: { secret_key: "raw-extra" },
    },
    { pathRedactors },
  );
  assert.deepEqual(replayEvt.urls, [
    "https://app.example.test/teams/invites/[REDACTED]?token=[REDACTED]&email=[REDACTED]",
    "https://app.example.test/settings?tab=security",
  ]);
  assert.deepEqual(replayEvt.user, { id: "user-uuid-1" });
  assert.equal(replayEvt.request?.headers, undefined);
  assert.equal(replayEvt.request?.cookies, undefined);
  assert.equal(
    replayEvt.request?.url,
    "https://app.example.test/teams/invites/[REDACTED]?token=[REDACTED]",
  );
  assert.equal(replayEvt.tags?.api_token, "[REDACTED]");
  assert.equal(replayEvt.tags?.safe, "ok");
  assert.equal(replayEvt.extra?.secret_key, "[REDACTED]");

  const metaEvt = scrubReplayRecordingEvent(
    {
      type: 4,
      timestamp: 1000,
      data: {
        href: "https://app.example.test/teams/invites/mc_tinv_meta?token=metaq#mc_ecc_metafrag",
        width: 1280,
        height: 720,
      },
    },
    { pathRedactors },
  );
  assert.deepEqual(metaEvt.data, {
    href: "https://app.example.test/teams/invites/[REDACTED]?token=[REDACTED]",
    width: 1280,
    height: 720,
  });

  const spanEvt = scrubReplayRecordingEvent(
    {
      type: 5,
      timestamp: 1001,
      data: {
        tag: "performanceSpan",
        payload: {
          op: "navigation.push",
          description: "https://app.example.test/teams/invites/mc_tinv_span?token=spanq#mc_ecc_spanfrag",
          startTimestamp: 1,
          endTimestamp: 2,
          data: {
            previous: "https://app.example.test/callback?code=prevq#raw_arbitrary_frag_999",
            from: "/login?next=secret#hash1",
            to: "/teams/invites/mc_tinv_span?token=spanq#mc_ecc_spanfrag",
            authorization: "Bearer raw-auth",
          },
        },
      },
    },
    { pathRedactors },
  );
  assert.equal(
    spanEvt.data.payload.description,
    "https://app.example.test/teams/invites/[REDACTED]?token=[REDACTED]",
  );
  assert.deepEqual(spanEvt.data.payload.data, {
    previous: "https://app.example.test/callback?code=[REDACTED]",
    from: "/login?next=[REDACTED]",
    to: "/teams/invites/[REDACTED]?token=[REDACTED]",
    authorization: "[REDACTED]",
  });

  const slowClickEvt = scrubReplayRecordingEvent(
    {
      type: 5,
      timestamp: 1002,
      data: {
        tag: "breadcrumb",
        payload: {
          category: "ui.slowClickDetected",
          message: "button.submit",
          data: {
            url: "https://app.example.test/teams/invites/mc_tinv_click?token=clickq#frag",
            timeAfterClickMs: 500,
          },
        },
      },
    },
    { pathRedactors },
  );
  assert.equal(
    slowClickEvt.data.payload.data.url,
    "https://app.example.test/teams/invites/[REDACTED]?token=[REDACTED]",
  );
  assert.equal(slowClickEvt.data.payload.data.timeAfterClickMs, 500);

  const optionsEvt = scrubReplayRecordingEvent(
    {
      type: 5,
      timestamp: 1003,
      data: { tag: "options", payload: { maskAllText: true, maskAllInputs: true } },
    },
    { pathRedactors },
  );
  assert.deepEqual(optionsEvt.data.payload, { maskAllText: true, maskAllInputs: true });
});

test("allowlists safe low-cardinality UI-state query params across all surfaces while redacting unsafe values and keys", () => {
  assert.equal(Object.isFrozen(SAFE_UI_QUERY_KEYS), true);
  assert.deepEqual(SAFE_UI_QUERY_KEYS, [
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
  ]);

  // Every allowlisted key preserves a valid slug/number up to 40 chars.
  const allSafeQuery = SAFE_UI_QUERY_KEYS.map((key, idx) => `${key}=val_${idx}:v1.0-ok`).join("&");
  const allSafeScrubbed = scrubErrorEvent({
    type: undefined,
    request: {
      url: `https://app.example.test/workspace?${allSafeQuery}`,
      query_string: allSafeQuery,
    },
  });
  assert.equal(allSafeScrubbed.request?.url, `https://app.example.test/workspace?${allSafeQuery}`);
  assert.equal(allSafeScrubbed.request?.query_string, allSafeQuery);

  const exact40 = "a".repeat(40);
  const over40 = "a".repeat(41);
  const longToken = "very_long_secret_token_exceeding_forty_characters_12345";

  // Mixed safe UI-state params, unsafe values on safe keys, and non-allowlisted sensitive keys.
  const mixedQuery =
    `tab=security&window=7d&status=active&page=2&TAB=overview&Page_Size=25&locale=en-US` +
    `&section=${exact40}&view=${over40}&filter=${longToken}` +
    `&kind=alice@example.com&mode=alice%40example.com&period=hello%20world&range=https://evil.test/x&step=foo+bar&dir=` +
    `&token=abc&code=123&state=ok&email=u&q=bob&search=bob&query=bob&redirect=/x&return_to=/x` +
    `&cursor=c1&page_token=p1&secret=s1&password=pw&key=k1&signature=sig&chat_id=99&user=bob&custom_param=ok`;

  const expectedQuery =
    `tab=security&window=7d&status=active&page=2&TAB=overview&Page_Size=25&locale=en-US` +
    `&section=${exact40}&view=[REDACTED]&filter=[REDACTED]` +
    `&kind=[REDACTED]&mode=[REDACTED]&period=[REDACTED]&range=[REDACTED]&step=[REDACTED]&dir=[REDACTED]` +
    `&token=[REDACTED]&code=[REDACTED]&state=[REDACTED]&email=[REDACTED]&q=[REDACTED]&search=[REDACTED]&query=[REDACTED]&redirect=[REDACTED]&return_to=[REDACTED]` +
    `&cursor=[REDACTED]&page_token=[REDACTED]&secret=[REDACTED]&password=[REDACTED]&key=[REDACTED]&signature=[REDACTED]&chat_id=[REDACTED]&user=[REDACTED]&custom_param=[REDACTED]`;

  const scrubbedErr = scrubErrorEvent({
    type: undefined,
    message: `failed on /settings?${mixedQuery}`,
    exception: {
      values: [{ type: "Error", value: `GET https://app.example.test/settings?${mixedQuery}` }],
    },
    request: {
      url: `https://app.example.test/settings?${mixedQuery}#raw-fragment-secret`,
      query_string: mixedQuery,
    },
    breadcrumbs: [
      {
        category: "navigation",
        data: {
          from: `/settings?tab=general&token=secret1`,
          to: `/settings?${mixedQuery}`,
        },
      },
    ],
  });

  assert.equal(scrubbedErr.request?.url, `https://app.example.test/settings?${expectedQuery}`);
  assert.equal(scrubbedErr.request?.query_string, expectedQuery);
  assert.equal(scrubbedErr.message, `failed on /settings?${expectedQuery}`);
  assert.equal(
    scrubbedErr.exception?.values?.[0]?.value,
    `GET https://app.example.test/settings?${expectedQuery}`,
  );
  assert.deepEqual(scrubbedErr.breadcrumbs?.[0]?.data, {
    from: "/settings?tab=general&token=[REDACTED]",
    to: `/settings?${expectedQuery}`,
  });

  // query_string as tuple array and plain record preserves safe UI params and respects pathRedactors.
  const tupleScrubbed = scrubErrorEvent(
    {
      type: undefined,
      request: {
        query_string: [
          ["tab", "security"],
          ["WINDOW", "7d"],
          ["status", "alice@example.com"],
          ["filter", longToken],
          ["token", "abc"],
          ["q", "bob"],
          ["section", "secret_seg_99"],
        ],
      },
    },
    { pathRedactors: [/secret_seg_\d+/g] },
  );
  assert.deepEqual(tupleScrubbed.request?.query_string, [
    ["tab", "security"],
    ["WINDOW", "7d"],
    ["status", "[REDACTED]"],
    ["filter", "[REDACTED]"],
    ["token", "[REDACTED]"],
    ["q", "[REDACTED]"],
    ["section", "[REDACTED]"],
  ]);

  const recordScrubbed = scrubErrorEvent(
    {
      type: undefined,
      request: {
        query_string: {
          tab: "members",
          window: "30d",
          status: "alice@example.com",
          page: "2",
          return_to: "/settings",
          chat_id: "99",
          section: "secret_seg_42",
        },
      },
    },
    { pathRedactors: [/secret_seg_\d+/g] },
  );
  assert.deepEqual(recordScrubbed.request?.query_string, {
    tab: "members",
    window: "30d",
    status: "[REDACTED]",
    page: "2",
    return_to: "[REDACTED]",
    chat_id: "[REDACTED]",
    section: "[REDACTED]",
  });

  // Replay event urls and recording Meta/span/breadcrumb events apply the same allowlist.
  const replayEvt = scrubReplayEvent({
    type: "replay_event",
    urls: [`https://app.example.test/settings?tab=security&window=7d&token=abc&status=alice@example.com#frag`],
  });
  assert.deepEqual(replayEvt.urls, [
    "https://app.example.test/settings?tab=security&window=7d&token=[REDACTED]&status=[REDACTED]",
  ]);

  const metaEvt = scrubReplayRecordingEvent({
    type: 4,
    timestamp: 1000,
    data: {
      href: `https://app.example.test/settings?tab=security&page=2&q=bob&view=${longToken}#frag`,
    },
  });
  assert.equal(
    metaEvt.data.href,
    "https://app.example.test/settings?tab=security&page=2&q=[REDACTED]&view=[REDACTED]",
  );

  const spanEvt = scrubReplayRecordingEvent({
    type: 5,
    timestamp: 1001,
    data: {
      tag: "performanceSpan",
      payload: {
        op: "navigation.push",
        description: "https://app.example.test/settings?tab=security&window=7d&code=123#frag",
        data: {
          previous: "https://app.example.test/settings?tab=general&return_to=/x#frag",
          from: "/settings?tab=general&q=bob",
          to: "/settings?tab=security&status=active&token=abc",
        },
      },
    },
  });
  assert.equal(
    spanEvt.data.payload.description,
    "https://app.example.test/settings?tab=security&window=7d&code=[REDACTED]",
  );
  assert.deepEqual(spanEvt.data.payload.data, {
    previous: "https://app.example.test/settings?tab=general&return_to=[REDACTED]",
    from: "/settings?tab=general&q=[REDACTED]",
    to: "/settings?tab=security&status=active&token=[REDACTED]",
  });

  // Fragment key=value params, unsafe bare fragments, bare query tokens, and unsafe query keys.
  const jwt = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0";
  const fragmentScrubbed = scrubErrorEvent({
    type: undefined,
    message: `failed on /cb#tab=alice@example.com&status=${jwt} and #access_token=secret_tok and /settings?tab=security#raw_secret_fragment_999 and Error #404 color #1a2b3c`,
    exception: {
      values: [
        {
          type: "Error",
          value: `GET https://app.example.test/page?alice@example.com&my_secret_token&tab=overview&alice@example.com=[Filtered]&${longToken}=1#raw_secret_fragment_999`,
        },
      ],
    },
    request: {
      url: `https://app.example.test/page?alice@example.com=[Filtered]&tab=security&${longToken}=[Filtered]#tab=alice@example.com`,
      query_string: [
        ["alice@example.com", "[Filtered]"],
        ["tab", "security"],
        [longToken, "1"],
      ],
    },
    breadcrumbs: [
      {
        category: "navigation",
        data: {
          from: `/cb#tab=alice@example.com&status=${jwt}`,
          to: "/settings?tab=security#raw_secret_fragment_999",
          url: "#raw_secret_fragment_999",
        },
      },
      {
        category: "navigation",
        data: {
          from: "/#settings/account?tab=security&code=xyz",
          to: "/#settings/alice@example.com",
          url: "/#settings/account#raw_secret_fragment_999",
        },
      },
      {
        category: "navigation",
        data: {
          from: "/settings/email-change#mc_ecc_secret_cancel_43210",
          to: "/cb#tab=security&access_token=secret_tok",
        },
      },
    ],
  });

  assert.equal(
    fragmentScrubbed.message,
    "failed on /cb#tab=[REDACTED]&status=[REDACTED] and #access_token=[REDACTED] and /settings?tab=security and Error #404 color #1a2b3c",
  );
  assert.equal(
    fragmentScrubbed.exception?.values?.[0]?.value,
    "GET https://app.example.test/page?[REDACTED]&[REDACTED]&tab=overview&[REDACTED]=[REDACTED]&[REDACTED]=[REDACTED]",
  );
  assert.equal(
    fragmentScrubbed.request?.url,
    "https://app.example.test/page?[REDACTED]=[REDACTED]&tab=security&[REDACTED]=[REDACTED]",
  );
  assert.deepEqual(fragmentScrubbed.request?.query_string, [
    ["[REDACTED]", "[REDACTED]"],
    ["tab", "security"],
    ["[REDACTED]", "[REDACTED]"],
  ]);
  assert.deepEqual(fragmentScrubbed.breadcrumbs?.[0]?.data, {
    from: "/cb#tab=[REDACTED]&status=[REDACTED]",
    to: "/settings?tab=security",
    url: "",
  });
  assert.deepEqual(fragmentScrubbed.breadcrumbs?.[1]?.data, {
    from: "/#settings/account?tab=security&code=[REDACTED]",
    to: "/",
    url: "/",
  });
  assert.deepEqual(fragmentScrubbed.breadcrumbs?.[2]?.data, {
    from: "/settings/email-change",
    to: "/cb#tab=security&access_token=[REDACTED]",
  });

  // Bare allowlisted UI key without '=' stays intact while bare non-allowlisted tokens redact.
  const bareQueryScrubbed = scrubErrorEvent({
    type: undefined,
    request: {
      url: "https://app.example.test/items?tab&my_secret_token&alice@example.com",
      query_string: {
        "alice@example.com": "1",
        tab: "security",
      },
    },
  });
  assert.equal(
    bareQueryScrubbed.request?.url,
    "https://app.example.test/items?tab&[REDACTED]&[REDACTED]",
  );
  assert.deepEqual(bareQueryScrubbed.request?.query_string, {
    "[REDACTED]": "[REDACTED]",
    tab: "security",
  });

  const serializedFragments = JSON.stringify(fragmentScrubbed);
  for (const leaked of [
    "alice@example.com",
    jwt,
    "secret_tok",
    "raw_secret_fragment_999",
    "my_secret_token",
    longToken,
    "mc_ecc_secret_cancel_43210",
  ]) {
    assert.ok(!serializedFragments.includes(leaked), `unexpected secret leaked: ${leaked}`);
  }
});

test("createErrorTrackingInterceptor buffers pre-init boot 5xx RPCs and flushes on activation or drops on empty DSN", async () => {
  // 1. Concurrent boot-time RPCs before initFromSiteMeta resolves are buffered and flushed on activation.
  const mock = createMockTransport();
  const controller = createLazyErrorTracker(
    async () => ({ initErrorTrackerFromSiteMeta }),
    { transport: mock.transport },
  );
  const trackingInterceptor = createErrorTrackingInterceptor(controller.tracker);
  const runRpc = async (handler) => trackingInterceptor(apiErrorInterceptor(handler))(makeMockRpcRequest());

  await runRpc(async () => ({
    stream: false,
    service: SiteService,
    method: SiteService.method.getSiteMeta,
    header: new Headers({ "x-request-id": "req-boot-200", "x-trace-id": VALID_TRACE_ID }),
    trailer: new Headers(),
    message: {},
  }));

  const detail500 = create(ErrorDetailSchema, {
    code: "site.boot_failed",
    kind: "internal",
    httpStatus: 500,
    requestId: "req-boot-500",
    traceId: VALID_TRACE_ID,
  });
  const ce500 = new ConnectError("boot internal failure", Code.Internal, undefined, [
    { desc: ErrorDetailSchema, value: detail500 },
  ]);
  await assert.rejects(
    async () => {
      await runRpc(async () => {
        throw ce500;
      });
    },
    (thrown) => thrown instanceof MemohApiError && thrown.status === 500,
  );
  assert.equal(controller.tracker.enabled, false);
  assert.equal(mock.events.length, 0);

  await controller.initFromSiteMeta({
    edition: "oss",
    errorTracking: { dsn: TEST_DSN, environment: "prod", release: "v2.0.0", sampleRate: 1 },
  });
  await controller.tracker.flush(1000);

  assert.equal(mock.events.length, 1);
  assert.equal(mock.events[0].tags?.["apperr.code"], "site.boot_failed");
  assert.equal(mock.events[0].tags?.["request.id"], "req-boot-500");
  assert.equal(mock.events[0].contexts?.trace?.trace_id, VALID_TRACE_ID);
  const rpcCrumbs = (mock.events[0].breadcrumbs ?? []).filter((b) => b.category === "rpc");
  assert.equal(rpcCrumbs.length, 2);
  assert.equal(rpcCrumbs[0]?.data?.request_id, "req-boot-200");
  assert.equal(rpcCrumbs[1]?.data?.request_id, "req-boot-500");

  await controller.tracker.close(1000);
  controller.teardown();

  // 2. Empty DSN drops buffered boot-time 5xx RPCs and stops buffering subsequent RPCs.
  const emptyMock = createMockTransport();
  const emptyCtrl = createLazyErrorTracker(
    async () => ({ initErrorTrackerFromSiteMeta }),
    { transport: emptyMock.transport },
  );
  const emptyInterceptor = createErrorTrackingInterceptor(emptyCtrl.tracker);
  await assert.rejects(async () => {
    await emptyInterceptor(apiErrorInterceptor(async () => {
      throw ce500;
    }))(makeMockRpcRequest());
  });
  await emptyCtrl.initFromSiteMeta({
    edition: "oss",
    errorTracking: { dsn: "", environment: "dev" },
  });
  // Subsequent 5xx RPC after empty DSN must not buffer either.
  await assert.rejects(async () => {
    await emptyInterceptor(apiErrorInterceptor(async () => {
      throw ce500;
    }))(makeMockRpcRequest());
  });
  await emptyCtrl.initFromSiteMeta({
    edition: "oss",
    errorTracking: { dsn: TEST_DSN, environment: "prod", sampleRate: 1 },
  });
  await emptyCtrl.tracker.flush(1000);
  assert.equal(emptyMock.events.length, 0);
  await emptyCtrl.tracker.close(1000);
  emptyCtrl.teardown();
});

test("browser-mode Replay activates buffer->session on error, scrubs replay_event & replay_recording (including Meta, console, rpc, navigation), and supports teardown + re-init", async () => {
  const savedDescriptors = new Map();
  const globalKeys = [
    "window",
    "addEventListener",
    "removeEventListener",
    "document",
    "location",
    "history",
    "MutationObserver",
    "Node",
    "Element",
    "HTMLElement",
    "HTMLFormElement",
    "HTMLInputElement",
    "HTMLTextAreaElement",
    "HTMLSelectElement",
    "HTMLOptionElement",
    "CSSStyleDeclaration",
    "CSSStyleSheet",
    "sessionStorage",
  ];
  for (const key of globalKeys) {
    savedDescriptors.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
  }
  const savedProcessType = Object.getOwnPropertyDescriptor(process, "type");

  const storage = new Map();
  const mockLocation = {
    href: "https://app.example.test/teams/invites/mc_tinv_secret999?tab=security&window=7d&token=qsecret&email=a@b.test#mc_ecc_fragsecret",
    origin: "https://app.example.test",
    pathname: "/teams/invites/mc_tinv_secret999",
    search: "?tab=security&window=7d&token=qsecret&email=a@b.test",
    hash: "#mc_ecc_fragsecret",
  };
  class MockNode {
    static ELEMENT_NODE = 1;
    static TEXT_NODE = 3;
    static DOCUMENT_NODE = 9;
    static DOCUMENT_TYPE_NODE = 10;
    ELEMENT_NODE = 1;
    TEXT_NODE = 3;
    DOCUMENT_NODE = 9;
    DOCUMENT_TYPE_NODE = 10;
    contains() {
      return false;
    }
  }
  class MockElement extends MockNode {
    attachShadow() {
      return null;
    }
  }
  class MockCSSStyleDeclaration {
    setProperty() {}
    removeProperty() {
      return "";
    }
  }
  class MockCSSStyleSheet {
    insertRule() {
      return 0;
    }
    deleteRule() {}
    replace() {
      return Promise.resolve(this);
    }
    replaceSync() {}
  }
  const mockDocEl = Object.assign(new MockElement(), {
    nodeType: 1,
    tagName: "HTML",
    nodeName: "HTML",
    childNodes: [],
    attributes: [],
    getAttribute: () => null,
    hasAttribute: () => false,
    matches: () => false,
  });
  const mockDocument = Object.assign(new MockNode(), {
    nodeType: 9,
    documentElement: mockDocEl,
    childNodes: [mockDocEl],
    head: Object.assign(new MockElement(), {
      nodeType: 1,
      tagName: "HEAD",
      nodeName: "HEAD",
      childNodes: [],
      attributes: [],
    }),
    body: Object.assign(new MockElement(), {
      nodeType: 1,
      tagName: "BODY",
      nodeName: "BODY",
      childNodes: [],
      attributes: [],
    }),
    location: mockLocation,
    visibilityState: "visible",
    compatMode: "CSS1Compat",
    referrer: "https://ref.example.test/?code=refsecret",
    defaultView: globalThis,
    readyState: "complete",
    getSelection: () => null,
    addEventListener: () => {},
    removeEventListener: () => {},
    querySelector: () => null,
    querySelectorAll: () => [],
    getElementsByTagName: () => [],
    createElement: () => ({ setAttribute() {}, style: {} }),
  });
  mockDocEl.ownerDocument = mockDocument;
  const mockHistory = {
    pushState(_state, _title, url) {
      const next = new URL(String(url), mockLocation.origin);
      mockLocation.href = next.href;
      mockLocation.pathname = next.pathname;
      mockLocation.search = next.search;
      mockLocation.hash = next.hash;
    },
    replaceState() {},
  };

  for (const [key, value] of Object.entries({
    window: globalThis,
    addEventListener: () => {},
    removeEventListener: () => {},
    document: mockDocument,
    location: mockLocation,
    history: mockHistory,
    MutationObserver: class {
      observe() {}
      disconnect() {}
      takeRecords() {
        return [];
      }
    },
    Node: MockNode,
    Element: MockElement,
    HTMLElement: class extends MockElement {},
    HTMLFormElement: class extends MockElement {},
    HTMLInputElement: class extends MockElement {},
    HTMLTextAreaElement: class extends MockElement {},
    HTMLSelectElement: class extends MockElement {},
    HTMLOptionElement: class extends MockElement {},
    CSSStyleDeclaration: MockCSSStyleDeclaration,
    CSSStyleSheet: MockCSSStyleSheet,
    sessionStorage: {
      getItem: (k) => storage.get(k) ?? null,
      setItem: (k, v) => storage.set(k, String(v)),
      removeItem: (k) => storage.delete(k),
    },
  })) {
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  Object.defineProperty(process, "type", { configurable: true, value: "renderer" });

  const replayEvents = [];
  const replayRecordings = [];
  const mock = createMockTransport();
  const baseSend = mock.transport.send;
  mock.transport.send = async (envelope) => {
    for (const [itemHeader, payload] of envelope[1]) {
      if (itemHeader?.type === "replay_event") {
        replayEvents.push(payload);
      } else if (itemHeader?.type === "replay_recording") {
        replayRecordings.push(
          typeof payload === "string" ? payload : new TextDecoder().decode(payload),
        );
      }
    }
    return await baseSend(envelope);
  };

  let controller1;
  let controller2;
  try {
    controller1 = createLazyErrorTracker(
      async () => ({ initErrorTrackerFromSiteMeta }),
      {
        app: "web",
        transport: mock.transport,
        pathRedactors: [/(?<=\/teams\/invites\/)[^/?#\s"'<>]+/g],
        loadReplay: async () => errorTrackingReplaySubpath,
      },
    );
    await controller1.initFromSiteMeta({
      edition: "oss",
      errorTracking: {
        dsn: TEST_DSN,
        environment: "prod",
        release: "web@2.1.0",
        sampleRate: 1.0,
        replaySessionSampleRate: 0,
        replayOnErrorSampleRate: 1.0,
      },
    });

    const replay1 = getReplay();
    assert.ok(replay1, "expected browser-mode Replay integration to activate");
    assert.equal(replay1.getRecordingMode(), "buffer");

    // Emit structured rpc breadcrumb (via tracker.addBreadcrumb -> Sentry.addBreadcrumb),
    // console breadcrumb with secrets, and history pushState with query + fragment secrets.
    controller1.tracker.addBreadcrumb({
      type: "http",
      category: "rpc",
      level: "info",
      data: {
        procedure: "/memoh.site.v1.SiteService/GetSiteMeta",
        status: 200,
        code: "ok",
        request_id: "req-replay-rpc-1",
      },
    });
    console.warn("replay console Bearer replay-jwt https://api.test/cb?tab=security&code=console-code", {
      password: "replay-password",
      ok: "yes",
    });
    mockHistory.pushState({}, "", "/callback?code=prevcode#raw_arbitrary_frag_999");
    mockHistory.pushState({}, "", "/settings?tab=security&window=7d&token=navsecret#mc_ecc_navfrag");

    // Backdate simulated session start past minReplayDuration so buffer->session flushes immediately on error.
    const replayContainer = replay1["_replay"];
    if (replayContainer?.session) {
      replayContainer.session.started = Date.now() - 10_000;
    }

    controller1.tracker.captureException(new Error("browser mode replay trigger"));
    await new Promise((resolve) => setTimeout(resolve, 100));
    await controller1.tracker.flush(1000);

    assert.equal(replay1.getRecordingMode(), "session");
    assert.ok(replayEvents.length >= 1, "expected replay_event envelope to be sent");
    assert.ok(replayRecordings.length >= 1, "expected replay_recording envelope to be sent");

    const serializedErrorEvents = JSON.stringify(mock.events);
    const serializedReplayEvents = JSON.stringify(replayEvents);
    const serializedRecordings = replayRecordings.join("\n");
    for (const leaked of [
      "mc_tinv_secret999",
      "qsecret",
      "a@b.test",
      "mc_ecc_fragsecret",
      "prevcode",
      "raw_arbitrary_frag_999",
      "navsecret",
      "mc_ecc_navfrag",
      "replay-jwt",
      "console-code",
      "replay-password",
      "refsecret",
    ]) {
      assert.ok(
        !serializedErrorEvents.includes(leaked),
        `secret leaked in error event: ${leaked}`,
      );
      assert.ok(
        !serializedReplayEvents.includes(leaked),
        `secret leaked in replay_event: ${leaked}`,
      );
      assert.ok(
        !serializedRecordings.includes(leaked),
        `secret leaked in replay_recording: ${leaked}`,
      );
    }

    assert.ok(
      replayEvents[0].urls?.some(
        (u) =>
          u === "https://app.example.test/teams/invites/[REDACTED]" &&
          !u.includes("mc_tinv_secret999") &&
          !u.includes("qsecret") &&
          !u.includes("#"),
      ),
      `expected scrubbed initial URL in replay_event.urls, got ${JSON.stringify(replayEvents[0].urls)}`,
    );
    assert.ok(
      serializedRecordings.includes(
        "https://app.example.test/teams/invites/[REDACTED]?tab=security&window=7d&token=[REDACTED]&email=[REDACTED]",
      ),
      "expected safe UI query params preserved and secrets redacted in replay_recording Meta href",
    );
    assert.ok(
      serializedRecordings.includes("https://api.test/cb?tab=security&code=[REDACTED]"),
      "expected safe UI query param preserved and code redacted in replay_recording console breadcrumb",
    );
    assert.ok(
      serializedRecordings.includes("https://app.example.test/teams/invites/[REDACTED]"),
      "expected scrubbed Meta event href in replay_recording",
    );
    assert.ok(
      serializedRecordings.includes("req-replay-rpc-1"),
      "expected structured rpc breadcrumb to reach replay_recording via Sentry.addBreadcrumb",
    );
    assert.ok(
      serializedRecordings.includes("Bearer [REDACTED]"),
      "expected scrubbed console breadcrumb in replay_recording",
    );

    // Teardown and re-init in browser mode must cleanly re-attach Replay without singleton collision.
    await controller1.tracker.close(1000);
    controller1.teardown();
    assert.equal(getClient(), undefined);
    assert.equal(getReplay(), undefined);

    const mock2 = createMockTransport();
    controller2 = createLazyErrorTracker(
      async () => ({ initErrorTrackerFromSiteMeta }),
      {
        app: "web",
        transport: mock2.transport,
        loadReplay: async () => errorTrackingReplaySubpath,
      },
    );
    await controller2.initFromSiteMeta({
      edition: "oss",
      errorTracking: {
        dsn: TEST_DSN,
        environment: "prod",
        sampleRate: 1.0,
        replaySessionSampleRate: 0,
        replayOnErrorSampleRate: 1.0,
      },
    });
    const replay2 = getReplay();
    assert.ok(replay2, "expected browser-mode Replay re-init to succeed after teardown");
    assert.equal(replay2.getRecordingMode(), "buffer");
    await controller2.tracker.close(1000);
    controller2.teardown();
  } finally {
    await controller1?.tracker.close(0);
    controller1?.teardown();
    await controller2?.tracker.close(0);
    controller2?.teardown();
    for (const [key, desc] of savedDescriptors.entries()) {
      if (desc) {
        Object.defineProperty(globalThis, key, desc);
      } else {
        delete globalThis[key];
      }
    }
    if (savedProcessType) {
      Object.defineProperty(process, "type", savedProcessType);
    } else {
      delete process.type;
    }
  }
});

test("browser-mode Replay DOM snapshot unmasks [data-sentry-unmask] and unblocks svg.lucide / [data-sentry-unblock] while protecting dynamic text, nested [data-sentry-mask], inputs, user media, and [data-sentry-block]", async () => {
  const savedDescriptors = new Map();
  const globalKeys = [
    "window",
    "addEventListener",
    "removeEventListener",
    "document",
    "location",
    "history",
    "MutationObserver",
    "Node",
    "Element",
    "HTMLElement",
    "HTMLFormElement",
    "HTMLInputElement",
    "HTMLTextAreaElement",
    "HTMLSelectElement",
    "HTMLOptionElement",
    "CSSStyleDeclaration",
    "CSSStyleSheet",
    "sessionStorage",
  ];
  for (const key of globalKeys) {
    savedDescriptors.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
  }
  const savedProcessType = Object.getOwnPropertyDescriptor(process, "type");

  const storage = new Map();
  const mockLocation = {
    href: "https://app.example.test/settings?tab=security&window=7d&token=domsecret",
    origin: "https://app.example.test",
    pathname: "/settings",
    search: "?tab=security&window=7d&token=domsecret",
    hash: "",
  };

  class MockNode {
    static ELEMENT_NODE = 1;
    static TEXT_NODE = 3;
    static DOCUMENT_NODE = 9;
    static DOCUMENT_TYPE_NODE = 10;
    ELEMENT_NODE = 1;
    TEXT_NODE = 3;
    DOCUMENT_NODE = 9;
    DOCUMENT_TYPE_NODE = 10;
    contains() {
      return false;
    }
  }
  class MockElement extends MockNode {
    attachShadow() {
      return null;
    }
  }

  function makeEl(tag, attrs = {}, children = []) {
    const classSet = new Set((attrs.class ?? "").split(/\s+/).filter(Boolean));
    const el = Object.assign(new MockElement(), {
      nodeType: 1,
      tagName: tag.toUpperCase(),
      nodeName: tag.toUpperCase(),
      attributes: Object.entries(attrs).map(([name, value]) => ({ name, value: String(value) })),
      childNodes: [],
      parentNode: null,
      parentElement: null,
      ownerDocument: null,
      value: attrs.value ?? "",
      checked: false,
      classList: {
        contains: (c) => classSet.has(c),
        get length() {
          return classSet.size;
        },
      },
      getAttribute(name) {
        const found = this.attributes.find((a) => a.name === name);
        return found ? found.value : null;
      },
      hasAttribute(name) {
        return this.attributes.some((a) => a.name === name);
      },
      getBoundingClientRect() {
        return { width: 32, height: 32 };
      },
      matches(selectorList) {
        return selectorList
          .split(",")
          .map((s) => s.trim())
          .filter(Boolean)
          .some((sel) => {
            if (sel === this.tagName.toLowerCase()) {
              return true;
            }
            if (sel.startsWith(".")) {
              return classSet.has(sel.slice(1));
            }
            if (sel.startsWith("[") && sel.endsWith("]")) {
              const attrSpec = sel.slice(1, -1);
              const eqIdx = attrSpec.indexOf("=");
              if (eqIdx < 0) {
                return this.hasAttribute(attrSpec);
              }
              const attrName = attrSpec.slice(0, eqIdx);
              const expectedVal = attrSpec.slice(eqIdx + 1).replace(/^["']|["']$/g, "");
              return this.getAttribute(attrName) === expectedVal;
            }
            const dotIdx = sel.indexOf(".");
            if (dotIdx > 0) {
              const tagPart = sel.slice(0, dotIdx);
              const classPart = sel.slice(dotIdx + 1);
              return this.tagName.toLowerCase() === tagPart && classSet.has(classPart);
            }
            return false;
          });
      },
    });
    for (const child of children) {
      child.parentNode = el;
      child.parentElement = el;
      el.childNodes.push(child);
    }
    return el;
  }

  function makeText(textContent) {
    return Object.assign(new MockNode(), {
      nodeType: 3,
      textContent,
      parentNode: null,
      parentElement: null,
    });
  }

  const mockBody = makeEl("body", {}, [
    makeEl("section", { "data-sentry-unmask": "" }, [
      makeEl("h1", {}, [makeText("Account Settings")]),
      makeEl("span", { "data-sentry-mask": "" }, [makeText("nested-masked@example.com")]),
      makeEl("input", { id: "nested-input", type: "text", value: "typed-secret@example.com" }),
      makeEl("input", {
        id: "direct-unmask-input",
        type: "text",
        "data-sentry-unmask": "",
        value: "direct-input-secret",
      }),
      makeEl("textarea", { id: "nested-textarea", value: "textarea-secret" }, [
        makeText("textarea-secret"),
      ]),
      makeEl("select", { id: "nested-select" }, [
        makeEl("option", { value: "secret-opt" }, [makeText("Secret Option")]),
      ]),
      makeEl("div", { id: "nested-editable", contenteditable: "true" }, [
        makeText("editable-secret"),
      ]),
    ]),
    makeEl("p", { id: "sibling-dynamic" }, [makeText("sibling-user@example.com")]),
    makeEl("svg", { id: "icon-lucide", class: "lucide lucide-shield", viewBox: "0 0 24 24" }, [
      makeEl("path", { d: "M12 2L2 7" }),
    ]),
    makeEl("img", {
      id: "brand-logo",
      "data-sentry-unblock": "",
      src: "https://app.example.test/brand-logo.png",
    }),
    makeEl("img", {
      id: "user-avatar",
      src: "https://app.example.test/private-avatar.png",
    }),
    makeEl("svg", { id: "user-svg", class: "custom-chart", viewBox: "0 0 100 100" }, [
      makeEl("path", { d: "M9 9L88 88" }),
    ]),
    makeEl("div", { id: "secret-panel", "data-sentry-block": "" }, [
      makeEl("svg", { class: "lucide lucide-key", viewBox: "0 0 24 24" }, [
        makeEl("path", { d: "M4 4L9 9" }),
      ]),
      makeEl("span", { "data-sentry-unmask": "" }, [makeText("RECOVERY-CODE-9999")]),
    ]),
  ]);
  const mockHead = makeEl("head");
  const mockDocEl = makeEl("html", {}, [mockHead, mockBody]);
  const mockDocument = Object.assign(new MockNode(), {
    nodeType: 9,
    documentElement: mockDocEl,
    childNodes: [mockDocEl],
    head: mockHead,
    body: mockBody,
    location: mockLocation,
    visibilityState: "visible",
    compatMode: "CSS1Compat",
    referrer: "",
    defaultView: globalThis,
    readyState: "complete",
    styleSheets: [],
    getSelection: () => null,
    addEventListener: () => {},
    removeEventListener: () => {},
    querySelector: () => null,
    querySelectorAll: () => [],
    getElementsByTagName: () => [],
    createElement: (tag) => {
      if (String(tag).toLowerCase() === "a") {
        return {
          href: "",
          style: {},
          setAttribute(name, val) {
            if (name === "href") {
              this.href = val ? new URL(String(val), mockLocation.href).href : mockLocation.href;
            }
          },
        };
      }
      return { setAttribute() {}, style: {} };
    },
  });
  mockDocEl.ownerDocument = mockDocument;

  for (const [key, value] of Object.entries({
    window: globalThis,
    addEventListener: () => {},
    removeEventListener: () => {},
    document: mockDocument,
    location: mockLocation,
    history: { pushState() {}, replaceState() {} },
    MutationObserver: class {
      observe() {}
      disconnect() {}
      takeRecords() {
        return [];
      }
    },
    Node: MockNode,
    Element: MockElement,
    HTMLElement: class extends MockElement {},
    HTMLFormElement: class extends MockElement {},
    HTMLInputElement: class extends MockElement {},
    HTMLTextAreaElement: class extends MockElement {},
    HTMLSelectElement: class extends MockElement {},
    HTMLOptionElement: class extends MockElement {},
    CSSStyleDeclaration: class {
      setProperty() {}
      removeProperty() {
        return "";
      }
    },
    CSSStyleSheet: class {
      insertRule() {
        return 0;
      }
      deleteRule() {}
      replace() {
        return Promise.resolve(this);
      }
      replaceSync() {}
    },
    sessionStorage: {
      getItem: (k) => storage.get(k) ?? null,
      setItem: (k, v) => storage.set(k, String(v)),
      removeItem: (k) => storage.delete(k),
    },
  })) {
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  Object.defineProperty(process, "type", { configurable: true, value: "renderer" });

  const replayEvents = [];
  const replayRecordings = [];
  const mock = createMockTransport();
  const baseSend = mock.transport.send;
  mock.transport.send = async (envelope) => {
    for (const [itemHeader, payload] of envelope[1]) {
      if (itemHeader?.type === "replay_event") {
        replayEvents.push(payload);
      } else if (itemHeader?.type === "replay_recording") {
        replayRecordings.push(
          typeof payload === "string" ? payload : new TextDecoder().decode(payload),
        );
      }
    }
    return await baseSend(envelope);
  };

  let controller;
  try {
    controller = createLazyErrorTracker(
      async () => ({ initErrorTrackerFromSiteMeta }),
      {
        app: "web",
        transport: mock.transport,
        loadReplay: async () => errorTrackingReplaySubpath,
      },
    );
    await controller.initFromSiteMeta({
      edition: "oss",
      errorTracking: {
        dsn: TEST_DSN,
        environment: "prod",
        sampleRate: 1.0,
        replaySessionSampleRate: 1.0,
        replayOnErrorSampleRate: 0,
      },
    });

    const replay = getReplay();
    assert.ok(replay, "expected Replay integration to activate");
    if (replay["_replay"]?.session) {
      replay["_replay"].session.started = Date.now() - 10_000;
    }
    await replay.flush();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await controller.tracker.flush(1000);

    assert.ok(replayEvents.length >= 1, "expected replay_event payload");
    assert.deepEqual(replayEvents[0].urls, [
      "https://app.example.test/settings?tab=security&window=7d&token=[REDACTED]",
    ]);
    assert.ok(replayRecordings.length >= 1, "expected replay_recording payload");
    const serialized = replayRecordings.join("\n");

    // Parse the FullSnapshot (rrweb type === 2) from the recording payload.
    const frames = [];
    for (const chunk of replayRecordings) {
      for (const line of chunk.split("\n")) {
        const trimmed = line.trim();
        if (trimmed.startsWith("[")) {
          frames.push(...JSON.parse(trimmed));
        }
      }
    }
    const metaFrame = frames.find((f) => f.type === 4);
    assert.equal(
      metaFrame?.data?.href,
      "https://app.example.test/settings?tab=security&window=7d&token=[REDACTED]",
    );

    const snapshotFrame = frames.find((f) => f.type === 2);
    assert.ok(snapshotFrame?.data?.node, "expected rrweb FullSnapshot node tree");
    const rootNode = snapshotFrame.data.node;

    // 1. Static text inside [data-sentry-unmask] is readable, while sibling dynamic text is masked (*).
    assert.ok(serialized.includes("Account Settings"), "expected [data-sentry-unmask] text to be readable");
    const siblingNode = findSnapshotNodeById(rootNode, "sibling-dynamic");
    assert.equal(siblingNode?.childNodes?.[0]?.textContent, "*".repeat("sibling-user@example.com".length));
    assert.ok(!serialized.includes("sibling-user@example.com"), "sibling dynamic text leaked");

    // 2. Text inside [data-sentry-mask] nested under [data-sentry-unmask] remains masked (*).
    assert.ok(
      serialized.includes("*".repeat("nested-masked@example.com".length)),
      "expected nested [data-sentry-mask] text to be masked",
    );
    assert.ok(!serialized.includes("nested-masked@example.com"), "nested [data-sentry-mask] text leaked");

    // 3. Form inputs inside [data-sentry-unmask] (and even directly tagged) remain masked.
    const nestedInput = findSnapshotNodeById(rootNode, "nested-input");
    assert.equal(nestedInput?.attributes?.value, "*".repeat("typed-secret@example.com".length));
    const directUnmaskInput = findSnapshotNodeById(rootNode, "direct-unmask-input");
    assert.equal(directUnmaskInput?.attributes?.value, "*".repeat("direct-input-secret".length));
    const nestedTextarea = findSnapshotNodeById(rootNode, "nested-textarea");
    assert.equal(nestedTextarea?.attributes?.value, "*".repeat("textarea-secret".length));
    assert.equal(nestedTextarea?.childNodes?.[0]?.textContent, "*".repeat("textarea-secret".length));
    const nestedSelect = findSnapshotNodeById(rootNode, "nested-select");
    assert.equal(nestedSelect?.childNodes?.[0]?.attributes?.value, "*".repeat("secret-opt".length));
    assert.equal(nestedSelect?.childNodes?.[0]?.childNodes?.[0]?.textContent, "*".repeat("Secret Option".length));
    const nestedEditable = findSnapshotNodeById(rootNode, "nested-editable");
    assert.equal(nestedEditable?.childNodes?.[0]?.textContent, "*".repeat("editable-secret".length));
    for (const leakedInput of [
      "typed-secret@example.com",
      "direct-input-secret",
      "textarea-secret",
      "secret-opt",
      "Secret Option",
      "editable-secret",
    ]) {
      assert.ok(!serialized.includes(leakedInput), `form input value leaked: ${leakedInput}`);
    }

    // 4. svg.lucide and [data-sentry-unblock] <img> are unblocked, while user media and
    //    svg.lucide nested inside [data-sentry-block] remain blocked.
    const lucideNode = findSnapshotNodeById(rootNode, "icon-lucide");
    assert.ok(lucideNode, "expected svg.lucide to be serialized");
    assert.equal(lucideNode.attributes?.viewBox, "0 0 24 24");
    assert.equal(lucideNode.attributes?.rr_width, undefined);
    assert.equal(lucideNode.childNodes?.[0]?.tagName, "path");
    assert.equal(lucideNode.childNodes?.[0]?.attributes?.d, "M12 2L2 7");

    const brandLogoNode = findSnapshotNodeById(rootNode, "brand-logo");
    assert.ok(brandLogoNode, "expected [data-sentry-unblock] img to be serialized");
    assert.equal(brandLogoNode.attributes?.src, "https://app.example.test/brand-logo.png");
    assert.equal(brandLogoNode.attributes?.rr_width, undefined);

    // Blocked nodes have attributes stripped to { class, rr_width, rr_height } and zero childNodes.
    assert.ok(!serialized.includes("private-avatar.png"), "user media img src leaked");
    assert.ok(!serialized.includes("M9 9L88 88"), "non-lucide svg leaked");
    assert.ok(!serialized.includes("lucide-key"), "svg.lucide inside [data-sentry-block] leaked");
    assert.ok(!serialized.includes("M4 4L9 9"), "path inside [data-sentry-block] leaked");
    assert.ok(!serialized.includes("RECOVERY-CODE-9999"), "unmasked text inside [data-sentry-block] leaked");
    assert.equal(findSnapshotNodeById(rootNode, "user-avatar"), null);
    assert.equal(findSnapshotNodeById(rootNode, "user-svg"), null);
    assert.equal(findSnapshotNodeById(rootNode, "secret-panel"), null);
  } finally {
    await controller?.tracker.close(0);
    controller?.teardown();
    for (const [key, desc] of savedDescriptors.entries()) {
      if (desc) {
        Object.defineProperty(globalThis, key, desc);
      } else {
        delete globalThis[key];
      }
    }
    if (savedProcessType) {
      Object.defineProperty(process, "type", savedProcessType);
    } else {
      delete process.type;
    }
  }
});

test("resolveSafeSentryTunnel accepts clean same-origin paths and https URLs and rejects unsafe values", () => {
  assert.equal(resolveSafeSentryTunnel(undefined), undefined);
  assert.equal(resolveSafeSentryTunnel(null), undefined);
  assert.equal(resolveSafeSentryTunnel(""), undefined);
  assert.equal(resolveSafeSentryTunnel("   \t\n "), undefined);

  assert.equal(resolveSafeSentryTunnel("/"), "/");
  assert.equal(resolveSafeSentryTunnel("/_/t"), "/_/t");
  assert.equal(resolveSafeSentryTunnel("  /_/t  "), "/_/t");
  assert.equal(resolveSafeSentryTunnel("/api/v1/sentry-tunnel"), "/api/v1/sentry-tunnel");
  assert.equal(resolveSafeSentryTunnel("/api/v1%2Ftunnel"), "/api/v1%2Ftunnel");
  assert.equal(
    resolveSafeSentryTunnel("https://tunnel.example.com/envelope"),
    "https://tunnel.example.com/envelope",
  );
  assert.equal(
    resolveSafeSentryTunnel("  https://tunnel.example.com:8443/t  "),
    "https://tunnel.example.com:8443/t",
  );
  assert.equal(
    resolveSafeSentryTunnel("https://tunnel.example.com:65535/t"),
    "https://tunnel.example.com:65535/t",
  );
  assert.equal(
    resolveSafeSentryTunnel("https://127.0.0.1/t"),
    "https://127.0.0.1/t",
  );
  assert.equal(
    resolveSafeSentryTunnel("https://[2001:db8::1]/t"),
    "https://[2001:db8::1]/t",
  );
  assert.equal(
    resolveSafeSentryTunnel("https://[2001:db8::1]:8443/t"),
    "https://[2001:db8::1]:8443/t",
  );
  assert.equal(
    resolveSafeSentryTunnel("https://tunnel.example.com/path/@ok"),
    "https://tunnel.example.com/path/@ok",
  );

  for (const unsafe of [
    "//evil.com/t",
    "///evil.com/t",
    "/\\evil.com/t",
    "/foo://bar",
    "/_/t?a=1",
    "/_/t?",
    "/_/t#frag",
    "/_/t#",
    "/_/t bad",
    "/_/t\x00",
    "/_/t\nfoo",
    "/_/t\u00a0foo",
    "/%ZZ",
    "/%2",
    "/%",
    "tunnel/relative",
    "http://remote.example/t",
    "http://localhost:8080/t",
    "javascript:alert(1)",
    "data:text/plain,abc",
    "https://user:pass@t.example/x",
    "https://user@t.example/x",
    "https://@t.example/x",
    "https:///t",
    "https://:443/t",
    "https://tunnel.example.com:0/t",
    "https://tunnel.example.com:65536/t",
    "https://tunnel.example.com:99999/t",
    "https://tunnel.example.com:/t",
    "https://tunnel.example.com:abc/t",
    "https://evil.com<script>/t",
    'https://evil"com/t',
    "https://evil{com}/t",
    "https://evil|com/t",
    "https://evil%20com/t",
    "https://-bad.example/t",
    "https://foo..bar/t",
    "https://999.999.999.999/t",
    "https://[invalid]/t",
    "https://[2001:db8::1]:99999/t",
    "https://tunnel.example.com/%ZZ",
    "https:t.example/x",
    "https://t.example/x?a=1",
    "https://t.example/x#frag",
    "https://t.example\\x",
    "https://t.example/x y",
    "https://t.example/\x7f",
  ]) {
    assert.equal(resolveSafeSentryTunnel(unsafe), undefined, `expected unsafe tunnel rejected: ${JSON.stringify(unsafe)}`);
  }
});

test("createErrorTracker and initErrorTrackerFromSiteMeta route valid tunnels, put dsn in envelope header, override via options.tunnel, and fall back safely when empty or unsafe", async () => {
  function createCapturingFactory() {
    let capturedOptions;
    const envelopes = [];
    const factory = (transportOptions) => {
      capturedOptions = transportOptions;
      return {
        async send(envelope) {
          envelopes.push(envelope);
          return { statusCode: 200 };
        },
        async flush() {
          return true;
        },
      };
    };
    return {
      factory,
      getOptions: () => capturedOptions,
      envelopes,
    };
  }

  // 1. Valid same-origin relative path routes to /_/t with dsn in envelope header and application/x-sentry-envelope.
  const relCap = createCapturingFactory();
  const relTracker = initErrorTrackerFromSiteMeta(
    create(GetSiteMetaResponseSchema, {
      edition: "oss",
      errorTracking: create(ErrorTrackingConfigSchema, {
        dsn: TEST_DSN,
        environment: "prod",
        release: "v2.0.0",
        sampleRate: 1.0,
        tunnel: "/_/t",
      }),
    }),
    { transport: relCap.factory },
  );
  assert.equal(relTracker.enabled, true);
  assert.equal(relCap.getOptions()?.url, "/_/t");
  assert.equal(relCap.getOptions()?.headers?.["Content-Type"], "application/x-sentry-envelope");
  relTracker.captureException(new Error("relative tunnel boom"));
  await relTracker.flush(1000);
  assert.ok(relCap.envelopes.length >= 1, "expected envelope sent via relative tunnel");
  assert.equal(relCap.envelopes[0][0].dsn, TEST_DSN);
  await relTracker.close(1000);

  // 2. Valid https:// tunnel URL routes to that URL with dsn in envelope header.
  const httpsCap = createCapturingFactory();
  const httpsTracker = createErrorTracker(
    {
      dsn: TEST_DSN,
      environment: "prod",
      sampleRate: 1.0,
      tunnel: "https://tunnel.example.com/envelope",
    },
    { transport: httpsCap.factory },
  );
  assert.equal(httpsTracker.enabled, true);
  assert.equal(httpsCap.getOptions()?.url, "https://tunnel.example.com/envelope");
  httpsTracker.captureException(new Error("https tunnel boom"));
  await httpsTracker.flush(1000);
  assert.ok(httpsCap.envelopes.length >= 1, "expected envelope sent via https tunnel");
  assert.equal(httpsCap.envelopes[0][0].dsn, TEST_DSN);
  await httpsTracker.close(1000);

  // 3. options.tunnel overrides config.tunnel.
  const overrideCap = createCapturingFactory();
  const overrideTracker = initErrorTrackerFromSiteMeta(
    {
      edition: "oss",
      errorTracking: {
        dsn: TEST_DSN,
        environment: "prod",
        sampleRate: 1.0,
        tunnel: "/_/from-meta",
      },
    },
    {
      tunnel: "https://override-tunnel.example.com/ingest",
      transport: overrideCap.factory,
    },
  );
  assert.equal(overrideTracker.enabled, true);
  assert.equal(overrideCap.getOptions()?.url, "https://override-tunnel.example.com/ingest");
  await overrideTracker.close(1000);

  // 4. Empty or omitted tunnel preserves direct DSN ingest.
  const directCap = createCapturingFactory();
  const directTracker = createErrorTracker(
    { dsn: TEST_DSN, environment: "prod", sampleRate: 1.0 },
    { transport: directCap.factory },
  );
  assert.equal(directTracker.enabled, true);
  assert.ok(
    directCap.getOptions()?.url?.startsWith("https://sentry.example.invalid/api/42/envelope/"),
    `expected direct DSN ingest URL, got ${directCap.getOptions()?.url}`,
  );
  assert.equal(directCap.getOptions()?.headers?.["Content-Type"], undefined);
  await directTracker.close(1000);

  // 5. Unsafe tunnel strings are rejected and safely fall back to direct DSN ingest.
  for (const unsafe of [
    "//evil.com/t",
    "http://remote.example/t",
    "javascript:alert(1)",
    "https://user:pass@t.example/x",
    "/_/t?a=1",
    "/_/t#frag",
    "/_/t bad",
  ]) {
    const unsafeCap = createCapturingFactory();
    const unsafeTracker = createErrorTracker(
      { dsn: TEST_DSN, environment: "prod", sampleRate: 1.0, tunnel: unsafe },
      { transport: unsafeCap.factory },
    );
    assert.equal(unsafeTracker.enabled, true);
    assert.ok(
      unsafeCap.getOptions()?.url?.startsWith("https://sentry.example.invalid/api/42/envelope/"),
      `expected direct DSN fallback for unsafe tunnel ${JSON.stringify(unsafe)}, got ${unsafeCap.getOptions()?.url}`,
    );
    await unsafeTracker.close(1000);
  }

  // 6. Default makeFetchTransport routes POST requests to the same-origin tunnel with dsn in the envelope header.
  const savedFetchDesc = Object.getOwnPropertyDescriptor(globalThis, "fetch");
  const fetchCalls = [];
  Object.defineProperty(globalThis, "fetch", {
    configurable: true,
    writable: true,
    value: async (url, init) => {
      fetchCalls.push({ url, init });
      return new Response(null, { status: 200 });
    },
  });
  try {
    const fetchTracker = createErrorTracker({
      dsn: TEST_DSN,
      environment: "prod",
      sampleRate: 1.0,
      tunnel: "/_/t",
    });
    assert.equal(fetchTracker.enabled, true);
    fetchTracker.captureException(new Error("makeFetchTransport tunnel boom"));
    await fetchTracker.flush(1000);
    await fetchTracker.close(1000);

    assert.ok(fetchCalls.length >= 1, "expected default makeFetchTransport to issue fetch");
    const firstCall = fetchCalls[0];
    assert.equal(firstCall.url, "/_/t");
    assert.equal(firstCall.init?.method, "POST");
    assert.equal(firstCall.init?.headers?.["Content-Type"], "application/x-sentry-envelope");
    const rawBody =
      typeof firstCall.init?.body === "string"
        ? firstCall.init.body
        : new TextDecoder().decode(firstCall.init?.body);
    const headerLine = JSON.parse(rawBody.split("\n")[0]);
    assert.equal(headerLine.dsn, TEST_DSN);
  } finally {
    if (savedFetchDesc) {
      Object.defineProperty(globalThis, "fetch", savedFetchDesc);
    } else {
      delete globalThis.fetch;
    }
  }
});
