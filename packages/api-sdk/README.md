# `@memoh/api-sdk`

Unified TypeScript contract SDK generated from the repository-root `api/proto/` definitions using **Buf v2**, **`@bufbuild/protobuf` v2**, **`@bufbuild/protoc-gen-es` v2**, **`@connectrpc/connect-web` v2**, and **`@connectrpc/connect-query` v2**.

## Code Generation

From `packages/api-sdk` (or via `pnpm run generate` at repository root):

```bash
pnpm install
pnpm run generate
```

`@bufbuild/protoc-gen-es` v2 emits both message schemas (`*Schema`) and Connect v2 service descriptors (`*Service`) into `src/gen/**`. Do not hand-edit `src/gen` or write raw `fetch` calls for RPCs; use generated descriptors, Connect clients, or Connect-Query hooks.

## Transport & Client Usage

```ts
import {
  SiteService,
  TenantService,
  apiErrorInterceptor,
  createClient,
  createConnectTransport,
  createErrorTrackingInterceptor,
  createLazyErrorTracker,
} from "@memoh/api-sdk";

// 1. Create a zero-cost lazy error tracker proxy (Noop until a non-empty DSN is discovered).
// Pass `loadReplay` only when you want opt-in Session Replay on non-zero server sample rates.
const errorTrackerController = createLazyErrorTracker(
  () => import("@memoh/api-sdk/error-tracking"),
  {
    app: "web",
    loadReplay: () => import("@memoh/api-sdk/error-tracking-replay"),
  },
);

// 2. Attach RPC error tracking + normalization to your app transport.
const transport = createConnectTransport({
  baseUrl: "https://api.example.com",
  fetch: (input, init) => fetch(input, { ...init, credentials: "include" }),
  interceptors: [
    createErrorTrackingInterceptor(errorTrackerController.tracker),
    apiErrorInterceptor,
  ],
});

// 3. Bootstrap public site metadata and activate browser error tracking on demand.
const siteClient = createClient(SiteService, transport);
const siteMeta = await siteClient.getSiteMeta({});
await errorTrackerController.init(siteMeta);

const tenantClient = createClient(TenantService, transport);
```

Consumers using `@connectrpc/connect-query` can pass the same `transport` to `TransportProvider`, `createQueryOptions`, `useQuery`, and `useMutation`. If you prefer eager initialization without dynamic imports, import `createErrorTracker` or `initErrorTracker` directly from `@memoh/api-sdk/error-tracking`.

### Session streams

Use `AgentChatService` for commands and `AgentObservationService` for unary conversation queries. Create a separate `createClient(AgentStreamService, transport)` on the same customer origin. Use `watchTurn` for turn output and `observe` for conversation state. Do not retry either stream on a unary service.

Only the first chat input can specify `workspaceId` and an optional `workingDirectory`. Use the user's selection, never a model-supplied target. A binding does not grant execution rights. You can open a terminal without starting a chat.

### Workspace terminals

Use `WorkspaceService` for registrations, `WorkspacePairingService` for one-time enrollment, and `WorkspaceNativeBindingService` for native session bindings.
All active team members share the team's workspaces. Workspace requests require `workspace:use`. A token or API key must also include this scope for methods that accept it.

Check `workspace.lifecycle` and `workspace.environment?.availability` separately. You can select any registered workspace for chat, even when it is offline.

Use `createClient(ProcessControlService, transport)` for unary terminal operations (`SpawnProcess`, `GetProcess`, `KillProcess`, `SendInput`, `ReadOutput`). In split deployments, route this entire service to the connector. Match the SDK to the server release. Never retry on another route.

Keep `workspaceId` and `executionId` (`execution_id` on the wire) for one command attempt. Treat the `exec_` TypeID as opaque. Never substitute a Link reference or system PID. IDs grant no access and are not retry keys.

Use `ExecutionService.ListExecutions` and `GetExecution` to inspect recent projections and known results. Summaries omit the command text, environment, working directory, input, output, and historical logs.

Set `displayName` only for a short, public label. Everyone on the team can see it. Omit sensitive data. The server never derives a name from the script.

The server records an initiator for every execution. Summaries include `initiatorId` for commands started from a user session, but omit it for personal access tokens and tenant API keys. Never substitute the token owner or key issuer.

Each `SpawnProcessRequest` runs a single `script`. By default it gets separate standard input, output and error pipes. Set `tty: true` to run it inside a PTY at the fixed initial 24x80 size, which merges stdout and stderr. A daemon without support for the requested mode rejects the start with `workspace.protocol_unsupported`; the server never switches modes. Disable retries and keep `OperationOutcome` separate from `ProcessOutcomeKind` and `ExecutionPhase`.

| Start response or error | Client action |
| --- | --- |
| `OperationOutcome.OK` | Check `process.workspaceId` and retain `process.executionId`. A confirmed start does not mean the program is still running. |
| `workspace.start_failed` RPC error | Report a launch failure. Do not expect `OperationOutcome.FAILED` in a successful start response. Report other explicit rejections, such as denied access, separately. |
| `OperationOutcome.UNKNOWN`, `workspace.outcome_unknown` or a lost reply | Never retry the start. Keep any valid `process.executionId` for the original workspace and check `GetProcess`. Without an ID, verify the command's effects. |

`ProcessOutcomeKind.LOST` means the result is unknown, not that the process exited. A verified late result from the original run can correct it.

`Process.canInput` is true only while the execution is active and writable by the original initiator. Reading output or requesting a stop does not grant input access. `ProcessOutcome.stdoutOffset` is the optional final byte length of the output across all streams.

`SendInput` writes `data` once. Set `closeStdin: true` to send end of file after `data`, or without data. A PTY keeps its input open and reports `OperationOutcome.FAILED`; send its end-of-file character instead. Never resend input or a close after an unknown outcome.

Read output with `ReadOutput` using `byteOffset` and `maxBytes`. `ReadOutputResponse.byteOffset` reports the actual starting offset of `data`; a value greater than the requested `byteOffset` indicates a gap and must not be treated as contiguous output. All streams share this offset in arrival order. `segments` split `data` into runs with a `stream` (`OutputStream.STDOUT`, `STDERR` or `TERMINAL` for PTY output) and a `length`; the lengths sum to the size of `data`. Copy each run to its stream and continue from `nextByteOffset`.

`ToolService.Run` (`POST /memoh.workspace.v1.ToolService/Run`) is a restricted connector and combined-host endpoint invoked directly by running terminals with `Bearer wt_<rawURLBase64>`. Disable redirects and automatic retries. Ordinary customer credentials and workspace native bindings must never hold `workspace:tool`.

## Subpath Entrypoints by Plane

- `@memoh/api-sdk` (default `"."`): Customer services, including [session streams](#session-streams) and [workspace terminals](#workspace-terminals), error normalization, stale-chunk reload recovery, and error-tracking helpers (`SAFE_UI_QUERY_KEYS`, `createLazyErrorTracker`, `createErrorTrackingInterceptor`, `createReactRootErrorHandlers`, `resolveSafeSentryTunnel`, `scrubErrorEvent`, `scrubBreadcrumb`, `scrubReplayEvent`, `scrubReplayRecordingEvent`). Never re-exports internal services such as Workspace Operations, the daemon link protocol (`memoh.workspace.link.v1`), inter-server forwarding, browser Sentry runtime, or Session Replay into default bundles.
- `@memoh/api-sdk/errors`: Zero-runtime-SDK error normalization (`MemohApiError`, `parseApiError`, `parseHttpResponseError`, `partitionFieldViolations`, retry helpers).
- `@memoh/api-sdk/internal`: Internal H2C service descriptors (`AuthzService` under `memoh.iam.authz.v1`) for trusted server/BFF TypeScript consumers (`:19090`).
- `@memoh/api-sdk/build-options`: Zero-dependency Vite build helpers (`MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS`, `MEMOH_SENTRY_BUNDLE_DEFINES`, `createMemohSentryBundleDefines`) safe to import directly inside `vite.config.ts`.
- `@memoh/api-sdk/error-tracking`: Lazy-loaded standard bound browser Sentry runtime (`createErrorTracker`, `initErrorTracker`, plus re-exports of core helpers). Never imports or bundles Session Replay.
- `@memoh/api-sdk/error-tracking-replay`: Optional secondary lazy subpath for privacy-locked Session Replay (`createReplayIntegration`, `attachReplayIntegration`, `MEMOH_REPLAY_PRIVACY_DEFAULTS`, `MEMOH_REPLAY_BLOCK_SELECTORS`, `MEMOH_REPLAY_UNMASK_SELECTORS`, `MEMOH_REPLAY_UNBLOCK_SELECTORS`). Never re-exported from `"."` or `./error-tracking`.

## Error Tracking & React 19 Integration

`@memoh/api-sdk/error-tracking` initializes a standard bound `@sentry/browser` client targeting Sentry SaaS (or any Sentry-compatible receiver) with `defaultIntegrations: false` and an explicit, CORS-safe integration set:

- **Zero-cost lazy activation & pre-init buffering**: `createLazyErrorTracker(loadRuntime, options?)` remains a `Noop` proxy when no DSN is configured, keeping initial entry chunks free of Sentry code. Exceptions and breadcrumbs recorded before `init()` finishes are stored in a bounded pre-init buffer (up to 20 deduplicated exceptions and 30 breadcrumbs by default), replayed in order on activation, and discarded on an empty DSN or `teardown()`.
- **Curated browser integrations**: Explicitly enables `eventFiltersIntegration`, `functionToStringIntegration`, `browserApiErrorsIntegration`, `breadcrumbsIntegration({ dom: false, history: true, fetch: false, xhr: false })`, `consoleIntegration`, `linkedErrorsIntegration`, `dedupeIntegration`, `httpContextIntegration`, `cultureContextIntegration`, and `browserSessionIntegration`. DOM breadcrumbs are disabled to keep user content out of event metadata. Navigation and structured ConnectRPC breadcrumbs remain available.
- **No cross-origin header injection**: Excludes all tracing integrations (`BrowserTracing`, `FetchTracing`, `XhrTracing`) and locks `tracePropagationTargets: []`, so outgoing `fetch()` requests never attach `sentry-trace` or `baggage` headers and never trigger extra CORS preflights.
- **Zero-PII scrubbing & safe UI query allowlist**: Disables `dataCollection` for `userInfo`, `cookies`, `httpHeaders`, `httpBodies`, and `stackFrameVariables`, while scoping `urlQueryParams` to `{ allow: [...SAFE_UI_QUERY_KEYS] }`. `scrubErrorEvent` in `beforeSend`, `scrubBreadcrumb` in `beforeBreadcrumb`, `scrubReplayEvent` in a `replay_event` event processor, and `scrubReplayRecordingEvent` strip user email/IP/username, cookies, headers, request bodies, `Bearer ...` tokens, URL fragments on `request.url` and replay metadata, unsafe URL fragments in breadcrumbs and text (keeping only safe `#settings` hash routes and `pathRedactors`-redacted markers), sensitive tags, recursive nested `extra` payloads, and breadcrumb `data` (including navigation URLs and console arguments), while propagating optional `pathRedactors: RegExp[]`, `app` tagging, and `cellId` tagging. Query and fragment `key=value` parameters preserve values only when the lowercased key is in `SAFE_UI_QUERY_KEYS` (`tab`, `subtab`, `view`, `mode`, `range`, `window`, `period`, `status`, `kind`, `severity`, `type`, `provider`, `sort`, `order`, `dir`, `page`, `page_size`, `limit`, `locale`, `lang`, `step`, `section`, `filter`, `category`, `plane`) AND the value matches `/^[a-zA-Z0-9._:-]{1,40}$/`; bare query tokens, unsafe key names, and all other keys or values are redacted to `[REDACTED]`.
- **Release precedence & clean teardown**: Resolves the frontend release in order: explicit `options.release` > build-time `__SENTRY_RELEASE__` > backend `errorTracking.release`. Calling `close()` stops Replay if attached, flushes and closes the client, and resets global scopes cleanly.
- **Optional tunnel routing**: `ErrorTrackingConfig.tunnel` (populated from `SENTRY_CLIENT_TUNNEL` or `telemetry.client_sentry_tunnel`) and explicit `options.tunnel` (which takes precedence) allow routing error, session, and replay envelopes through a same-origin relative path (for example `/_/t`) or an `https://` tunnel URL without code changes. `resolveSafeSentryTunnel()` accepts only clean single-slash relative paths or `https://` URLs without userinfo, query strings, fragments, whitespace, control characters, or backslashes; empty or unsafe values safely fall back to direct DSN ingest.
- **Filtered global handlers & RPC noise filtering**: Omits Sentry's default `GlobalHandlers` in favor of custom filtered `installGlobalHandlers()`, ignoring 4xx/canceled/network `MemohApiError` rejections as well as bare `"Script error."` and `{ error: null }` events without a message. `createErrorTrackingInterceptor(tracker)` records sanitized `"rpc"` breadcrumbs on all calls, ignores `4xx`, `canceled` (`AbortError` / `499`), and `network` (`status === 0`) errors, and captures server `5xx` errors with OTel `trace_id`, `request.id`, and deterministic `["memoh-rpc-5xx", procedure, code]` fingerprints.
- **React 19 root error handlers**: Wire `createReactRootErrorHandlers(errorTracker)` into `createRoot` / `hydrateRoot` (class error boundaries can implement `ErrorBoundaryMetadataCarrier` to attach `boundary` and `feature` tags without double-capturing in `componentDidCatch`):

```ts
import { createRoot } from "react-dom/client";
import { createReactRootErrorHandlers } from "@memoh/api-sdk";

const errorTracker = errorTrackerController.tracker;

const root = createRoot(document.getElementById("root")!, {
  ...createReactRootErrorHandlers(errorTracker),
});

// Optional: attach authenticated principal IDs only (no email/username)
errorTrackerController.setPrincipal({
  actorId: "usr_01j8examp1eaccnt0000000001",
  tenantId: "tnt_01j8examp1etennt00000001",
  plane: "customer",
});
```

## Optional Session Replay (Off by Default)

Session Replay is opt-in and isolated in `@memoh/api-sdk/error-tracking-replay` so applications that do not need it incur zero bundle or runtime cost:

- **Zero-by-default server control**: `SiteService.GetSiteMeta().error_tracking` advertises optional `replaySessionSampleRate` and `replayOnErrorSampleRate` (configured via `SENTRY_CLIENT_REPLAY_SESSION_SAMPLE_RATE` and `SENTRY_CLIENT_REPLAY_ON_ERROR_SAMPLE_RATE`, both defaulting to `0` = off).
- **Double-gated lazy loading**: `createLazyErrorTracker` invokes `loadReplay` only when the caller explicitly provides `loadReplay` AND at least one replay sample rate is `> 0`. When both rates are `0` (or `loadReplay` is omitted), the Replay chunk is never downloaded or mounted.
- **Hard-locked privacy baseline with explicit chrome allowlist**: `createReplayIntegration` and `attachReplayIntegration` enforce non-overridable fail-closed defaults (`MEMOH_REPLAY_PRIVACY_DEFAULTS`): `maskAllText: true`, `maskAllInputs: true`, `blockAllMedia: true`, `networkDetailAllowUrls: []`, and `networkCaptureBodies: false`. Sensitive views (secrets, recovery codes, MFA setup) are blocked via `MEMOH_REPLAY_BLOCK_SELECTORS` (`[".sentry-block", "[data-sentry-block]"]`, with optional `extraBlockSelectors`). Static UI chrome and vector icons can opt into readability via `MEMOH_REPLAY_UNMASK_SELECTORS` (`[".sentry-unmask", "[data-sentry-unmask]"]`, with optional `extraUnmaskSelectors`) and `MEMOH_REPLAY_UNBLOCK_SELECTORS` (`[".sentry-unblock", "[data-sentry-unblock]", "svg.lucide"]`, with optional `extraUnblockSelectors`). Form controls (`input`, `textarea`, `select`, `option`, `[contenteditable]`) stay permanently masked even inside `[data-sentry-unmask]`, nested `[data-sentry-mask]` re-masks dynamic values, and `[data-sentry-block]` blocks its entire subtree including nested icons. Recording pipelines further enforce `beforeAddRecordingEvent` (`scrubReplayRecordingEvent`), `beforeBreadcrumb` (`scrubBreadcrumb`), `replay_event` URL/fragment scrubbing (`scrubReplayEvent`), and rrweb `Meta` `href` scrubbing with `SAFE_UI_QUERY_KEYS` and the active client's `pathRedactors`.

## Vite Hidden SourceMap & Release Build Configuration

For Vite app builds, emit hidden source maps (`dist/**/*.map` without `//# sourceMappingURL=` comments in served `.js` files) and use `createMemohSentryBundleDefines` to strip debug/tracing code and inject an independent frontend build release (`__SENTRY_RELEASE__`). Upload `.map` artifacts with Debug IDs to Sentry SaaS (or your compatible receiver) during release builds, and delete `dist/**/*.map` before publishing static assets:

```ts
import { defineConfig, loadEnv } from "vite";
import {
  MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS,
  createMemohSentryBundleDefines,
} from "@memoh/api-sdk/build-options";

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), "");
  return {
    define: {
      ...createMemohSentryBundleDefines({
        release: env.SENTRY_RELEASE || env.VITE_APP_RELEASE,
      }),
    },
    build: {
      ...MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS, // { sourcemap: "hidden" }
    },
  };
});
```

`MEMOH_SENTRY_BUNDLE_DEFINES` remains available when you do not pass a build-time release override (frontend events then fall back to `GetSiteMeta().error_tracking.release`).

## Wire & Session Contracts

- **Integer precision (`int64 -> bigint`)**: Protobuf `int64` fields decode to TypeScript `bigint`. Never coerce them with `Number()`.
- **Structured domain errors (`MemohApiError`)**: Every backend `*apperr.Error` maps to `ConnectError` carrying binary `memoh.common.v1.ErrorDetail` (`ErrorDetailSchema`), while HTTP edge endpoints emit an isomorphic RFC 9457 + RFC 4151 `Content-Type: application/problem+json` response (without `; charset=utf-8`) setting `type: "tag:memoh.ai,2026:error/<code>"`, `instance: "tag:memoh.ai,2026:request/<request_id>"` (alongside the `request_id` extension member), and a stable `apperr.Kind`-mapped `title` (for example `"Invalid Input"` or `"Rate Limited"`). `apiErrorInterceptor`, `parseApiError()`, and `parseHttpResponseError()` normalize RPC errors, Connect JSON error responses, and RFC 9457 JSON payloads into `MemohApiError` (`code`, `kind`, `status`, `retryable`, `retryAfterMs`, `requestId`, `traceId`, `metadata`, `fieldViolations`) without string matching:
  - **Field-level violations (`FieldViolation.params`)**: Each entry in `fieldViolations` exposes `{ field, code, description, params }`, where `field` is the dot-separated `snake_case` request path, `code` is a stable validation code (such as `required`, `min_length`, or `must_be_after`), `description` is a safe diagnostic fallback message, and `params` (`Readonly<Record<string, string>>`) carries low-sensitivity constraint parameters (for example `{ min: "4" }` or `{ target: "starts_at" }`) for localized UI rendering without echoing raw user input.
  - **Automatic `err.cause` unwrapping**: Because `@connectrpc/connect` may re-wrap errors thrown by transport interceptors (`apiErrorInterceptor`) in a new `ConnectError` whose `cause` is the already-normalized `MemohApiError`, `parseApiError(err)`, `extractApiError(err)`, and `isApiErrorCode(err, code)` check `err instanceof Error && isApiError(err.cause)` (and raw `ConnectError` details) and automatically unwrap the original `MemohApiError`, preserving `code`, `fieldViolations` (including `params`), `requestId` (`req_` TypeID), and `traceId`.
- **Session cookies & CSRF**: Browser sessions use `HttpOnly; SameSite=Lax` cookies (`__Host-memoh_sid` in TLS deployments, `memoh_sid` in local development), protected at the HTTP edge by `Sec-Fetch-Site` validation.
