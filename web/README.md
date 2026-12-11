# Memoh Web SDK Workspace

The `web/` workspace hosts only the generated TypeScript ConnectRPC contract SDK ([`@memoh/api-sdk`](packages/api-sdk/README.md)).

## API contract

- [`packages/api-sdk`](packages/api-sdk/README.md) (`@memoh/api-sdk`) is generated deterministically from [`api/proto/`](../api/proto/) with `buf generate` (`@bufbuild/protobuf`, `@connectrpc/connect-web`, `@connectrpc/connect-query`).
- Read the `.proto` comments as the single source of truth for RPC contracts. Do not hand-edit `src/gen` or write raw `fetch` calls for RPCs; use the generated descriptors, Connect clients, or Connect-Query hooks. Run `pnpm --dir web run generate` from the repository root to regenerate the SDK after changing proto files.
- Protobuf `int64` fields map to TypeScript `bigint`. Never cast these wire fields through `Number()`; doing so can lose precision.

## Browser sessions

Browser sessions use `HttpOnly; SameSite=Lax` cookies (`__Host-memoh_sid` in secure deployments, `memoh_sid` in local development). `Sec-Fetch-Site` checks protect cookie-authenticated requests at the edge.
