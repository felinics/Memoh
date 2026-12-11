# Memoh Open-Source Web Workspace

The `web/` workspace hosts the pure open-source TypeScript packages and customer web portal for Memoh 2.0:

- [`packages/api-sdk`](packages/api-sdk/README.md) (`@memoh/api-sdk`): deterministic ConnectRPC TypeScript SDK generated from [`api/proto/`](../api/proto/) with `buf generate`.
- [`packages/portal`](packages/portal/package.json) (`@memoh/portal`): shared design tokens, UI primitives, customer IAM/team/notification flows, and plugin extension slots.
- [`apps/web`](apps/web/package.json) (`@memoh/web`): thin open-source customer portal host app powered by Vite 8, React 19, and Tailwind CSS 4.

## Local development

```sh
pnpm --dir web install
pnpm --dir web --filter @memoh/web run dev
```

By default the Vite dev server listens on `http://localhost:3000` (or `DEV_WEB_PORT` from `.worktree.env`) and proxies `/memoh.*` and `/auth/*` requests to `http://localhost:18080` (`DEV_PUBLIC_PORT` or `PUBLIC_API_ORIGIN`). See [`docs/self-hosting.md`](../docs/self-hosting.md) for deployment details.

## Verification

```sh
pnpm --dir web run typecheck
pnpm --dir web run build
node web/packages/portal/scripts/check-architecture.mjs
node web/apps/web/scripts/check-architecture.mjs --bundle
pnpm --dir web test
```

## API contract

- Read the `.proto` comments as the single source of truth for RPC contracts. Do not hand-edit `packages/api-sdk/src/gen` or write raw `fetch` calls for RPCs; use generated descriptors, Connect clients, or Connect-Query hooks.
- Run `pnpm --dir web run generate` to regenerate `@memoh/api-sdk` after changing proto definitions.
- Protobuf `int64` fields map to TypeScript `bigint`. Never narrow wire `bigint` values through `Number()`.

## Browser sessions

Browser sessions use `HttpOnly; SameSite=Lax` cookies (`__Host-memoh_sid` in secure deployments, `memoh_sid` in local development). `Sec-Fetch-Site` checks protect cookie-authenticated requests at the edge.
