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
  TeamService,
  apiErrorInterceptor,
  createClient,
  createConnectTransport,
  createErrorTrackingInterceptor,
  initErrorTrackerFromSiteMeta,
} from "@memoh/api-sdk";

// 1. Bootstrap public site metadata first (no error-tracking headers injected).
const bootstrapTransport = createConnectTransport({
  baseUrl: "https://api.example.com",
  fetch: (input, init) => fetch(input, { ...init, credentials: "include" }),
  interceptors: [apiErrorInterceptor],
});
const siteClient = createClient(SiteService, bootstrapTransport);
const siteMeta = await siteClient.getSiteMeta({});

// 2. Initialize isolated Sentry-protocol error tracker (zero-cost Noop if DSN is empty).
const errorTracker = initErrorTrackerFromSiteMeta(siteMeta);

// 3. Attach RPC error tracking + normalization to your app transport.
const transport = createConnectTransport({
  baseUrl: "https://api.example.com",
  fetch: (input, init) => fetch(input, { ...init, credentials: "include" }),
  interceptors: [createErrorTrackingInterceptor(errorTracker), apiErrorInterceptor],
});

const teamClient = createClient(TeamService, transport);
```

Consumers using `@connectrpc/connect-query` can pass the same `transport` to `TransportProvider`, `createQueryOptions`, `useQuery`, and `useMutation`.

## Subpath Entrypoints by Plane

- `@memoh/api-sdk` (default `"."`): Customer/public services (`SiteService`, `AuthService`, `AccountService`, `TeamService`, `CredentialService`, `NotificationService` under `memoh.*.v1`) plus error normalization and error-tracking helpers. Never re-exports internal H2C services into customer browser bundles.
- `@memoh/api-sdk/internal`: Internal H2C service descriptors (`AuthzService` under `memoh.iam.authz.v1`) for trusted server/BFF TypeScript consumers (`:19090`).
- `@memoh/api-sdk/build-options`: Zero-dependency Vite build constants (`MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS`, `MEMOH_SENTRY_BUNDLE_DEFINES`) safe to import directly inside `vite.config.ts`.

## Error Tracking & React 19 Integration

`@memoh/api-sdk/error-tracking` (also re-exported from `@memoh/api-sdk`) wraps an isolated `BrowserClient` + `Scope` with `integrations: []`:

- **No cross-origin header injection**: Does not attach `sentry-trace` or `baggage` headers to outgoing `fetch()` requests, avoiding CORS preflight failures.
- **Zero-PII scrubbing & pluggable redactors**: Disables default PII collection (`userInfo`, `cookies`, `httpHeaders`, `httpBodies`, `urlQueryParams`), strips user email/IP/username, request cookies/headers/bodies, `Bearer ...` tokens, and URL query parameter values in `beforeSend`, and accepts optional `pathRedactors: RegExp[]` for deployment-specific path scrubbing (with optional `cellId` tagging for multi-cell deployments).
- **Noise filtering**: `createErrorTrackingInterceptor(tracker)` records sanitized `"rpc"` breadcrumbs on all calls, ignores `4xx`, `canceled` (`AbortError` / `499`), and `network` (`status === 0`) errors, and captures server `5xx` errors with OTel `trace_id`, `request.id`, and deterministic `["memoh-rpc-5xx", procedure, code]` fingerprints.
- **React 19 root error handlers**: Wire `createReactRootErrorHandlers(errorTracker)` into `createRoot` / `hydrateRoot`:

```ts
import { createRoot } from "react-dom/client";
import { createReactRootErrorHandlers } from "@memoh/api-sdk";

const root = createRoot(document.getElementById("root")!, {
  ...createReactRootErrorHandlers(errorTracker),
});

// Optional: attach authenticated principal UUIDs only (no email/username)
errorTracker.setPrincipal({
  actorId: "0195a1b2-...",
  teamId: "0195a1b3-...",
  plane: "customer",
});

// Optional: opt in to window error / unhandledrejection listeners
const uninstallGlobalHandlers = errorTracker.installGlobalHandlers();
```

## Vite Hidden SourceMap Build Configuration

For Vite app builds, emit hidden source maps (`dist/**/*.map` without `//# sourceMappingURL=` comments in served `.js` files), upload them to your Sentry-compatible backend during release builds, and delete `.map` artifacts before publishing static assets:

```ts
import { defineConfig } from "vite";
import {
  MEMOH_SENTRY_BUNDLE_DEFINES,
  MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS,
} from "@memoh/api-sdk/build-options";

export default defineConfig({
  define: {
    ...MEMOH_SENTRY_BUNDLE_DEFINES,
  },
  build: {
    ...MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS, // { sourcemap: "hidden" }
  },
});
```

## Wire & Session Contracts

- **Integer precision (`int64 -> bigint`)**: Protobuf `int64` fields decode to TypeScript `bigint`. Never coerce them with `Number()`.
- **Structured domain errors (`MemohApiError`)**: Every backend `*apperr.Error` maps to `ConnectError` carrying binary `memoh.common.v1.ErrorDetail` (`ErrorDetailSchema`), while HTTP edge endpoints emit an isomorphic RFC 9457 + RFC 4151 `Content-Type: application/problem+json` response (without `; charset=utf-8`) setting `type: "tag:memoh.ai,2026:error/<code>"`, `instance: "tag:memoh.ai,2026:request/<request_id>"` (alongside the `request_id` extension member), and a stable `apperr.Kind`-mapped `title` (for example `"Invalid Input"` or `"Rate Limited"`). `apiErrorInterceptor`, `parseApiError()`, and `parseHttpResponseError()` normalize RPC errors, Connect JSON error responses, and RFC 9457 JSON payloads into `MemohApiError` (`code`, `kind`, `status`, `retryable`, `retryAfterMs`, `requestId`, `traceId`, `metadata`, `fieldViolations`) without string matching:
  - **Field-level violations (`FieldViolation.params`)**: Each entry in `fieldViolations` exposes `{ field, code, description, params }`, where `field` is the dot-separated `snake_case` request path, `code` is a stable validation code (such as `required`, `min_length`, or `must_be_after`), `description` is a safe diagnostic fallback message, and `params` (`Readonly<Record<string, string>>`) carries low-sensitivity constraint parameters (for example `{ min: "4" }` or `{ target: "starts_at" }`) for localized UI rendering without echoing raw user input.
  - **Automatic `err.cause` unwrapping**: Because `@connectrpc/connect` may re-wrap errors thrown by transport interceptors (`apiErrorInterceptor`) in a new `ConnectError` whose `cause` is the already-normalized `MemohApiError`, `parseApiError(err)`, `extractApiError(err)`, and `isApiErrorCode(err, code)` check `err instanceof Error && isApiError(err.cause)` (and raw `ConnectError` details) and automatically unwrap the original `MemohApiError`, preserving `code`, `fieldViolations` (including `params`), `requestId` (`req_` TypeID), and `traceId`.
- **Session cookies & CSRF**: Browser sessions use `HttpOnly; SameSite=Lax` cookies (`__Host-memoh_sid` in TLS deployments, `memoh_sid` in local development), protected at the HTTP edge by `Sec-Fetch-Site` validation.
