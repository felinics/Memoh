# Domain Golden Path (`server/domains/_template`)

Use `NAME=<domain> mise run domain:new` to scaffold a new domain following this uniform 6-axis orthogonal layout.

## Uniform 6-Axis Orthogonal Directory Layout

Every domain follows the exact same structure (zero small-domain exemptions):

```text
server/domains/_template/
├── config.go                 # Axis 1: Single source of domain Config + DefaultConfig() + Validate()
├── config_test.go            # Mandatory config validation unit tests
├── module.go                 # Thin assembler: New(cfg Config, deps Dependencies) *Module implementing server/kernel/app interfaces
├── module_test.go            # Mandatory ValidateAllAnnotated(), plane isolation, and auth tests
├── public/                   # Pure Go cross-domain contract (100% GoDoc coverage)
│   ├── ids.go                # Strongly-typed typeid.ID aliases + New/Parse/FromUUID helpers
│   ├── api.go                # Narrow synchronous API interface and immutable DTOs
│   ├── errors.go             # Stable <domain>.* error codes and safe constructors
│   ├── events.go             # Versioned CloudEvents (.v1) constants and thin payload structs
│   └── permissions.go        # authctx.Permission constants and default role sets
└── internal/
    ├── domain/               # Axis 2: Pure aggregates, invariants, and value validation (zero DB/HTTP/OTel/SDK)
    ├── ports/                # Axis 3: Repo interfaces, internal DTOs, and pure JSON JobArgs (zero river/pgx/otel/httpkit)
    ├── metrics/              # Axis 4: Synchronous OTel counters and histograms (zero DB polling or write logic)
    ├── store/                # Axis 5: Exclusive PostgreSQL/sqlc persistence boundary (only package allowed to import server/kernel/db/raw)
    ├── service/<aggregate>/  # Axis 6: Named use-case orchestration subpackage (zero non-test .go files in internal/service/ root!)
    ├── jobs/                 # Guarded async workers via server/kernel/jobs facade (ZERO raw github.com/riverqueue/river imports)
    └── transport/            # 1 Service 1 File ConnectRPC handlers (<domain>.go, rpc.go)
```

## Non-Negotiable Architecture Guardrails (Rules A–G, Enforced by `policy`)

- **Rule A (No Service Root Dumping)**: Never place non-test `.go` files directly in `internal/service/`. Every use-case package lives in a named subpackage (`internal/service/item/`).
- **Rule B (No Config Inversion)**: Never place `config.go` inside `internal/service/**`. The domain root `config.go` is the sole configuration source of truth.
- **Rule C (`internal/ports/` Purity)**: Never import `internal/store`, `internal/transport`, `internal/service`, `internal/jobs`, `internal/metrics`, `pgx/v5`, `river`, `connectrpc`, `protobuf`, `otel/metric`, or `server/kernel/httpkit`.
- **Rule D (`internal/metrics/` Isolation)**: Never import `internal/store`, `internal/transport`, `internal/service`, `internal/jobs`, `connectrpc`, `protobuf`, `pgx/v5`, `server/kernel/db/raw`, or `server/kernel/httpkit`.
- **Rule E (`internal/service/**` Zero Leaks)**: Never import `internal/store`, `internal/transport`, `pgx/v5`, `river`, `connectrpc`, `protobuf`, `server/kernel/db/raw`, `server/kernel/httpkit`, `go.opentelemetry.io/otel/metric`, or concrete external vendor packages.
- **Rule F (No Pseudo-Splits or God Objects)**: Inject only the narrow ports each subpackage actually requires; never wrap a giant core struct in pass-through facades.
- **Rule G (Zero Internal Exports at Domain Root)**: Exported types, fields, functions, methods, and constants in `server/domains/_template/*.go` must never reference any `internal/` package.

## Protobuf Package Naming & 4-Axis Authorization Contract

- Split Protobuf contracts by physical plane using `memoh.*` packages (enforced by `policy.CheckProtoSources` / `rule_proto_package_naming`):
  - Customer plane: `api/proto/memoh/template/v1/template.proto` (`package memoh.template.v1;`, `TemplateService`, `option (memoh.common.v1.service_auth) = {plane: PLANE_CUSTOMER};`)
  - Cluster-internal S2S plane (when needed): `api/proto-internal/memoh/<domain>/<capability>/v1/` (`package memoh.<domain>.<capability>.v1;`, `PLANE_INTERNAL`)
- Hard package naming rules: NEVER use cross-language reserved keywords (`internal`, `private`, `public`, `protected`, `default`, `class`, `interface`, `enum`, `std`) as Protobuf package segments, and ZERO `buf:lint:ignore RPC_REQUEST_STANDARD_NAME` or `buf:lint:ignore RPC_RESPONSE_STANDARD_NAME` suppressions are permitted.
- Annotate every RPC with 4-axis `(memoh.common.v1.method_auth)` (`auth`, `scope`, `allow_machine`, `permission`) and verify `ValidateAllAnnotated()` on plane-bound `rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)`.
- Mirror 1 Service 1 File inside `internal/transport/` (`template.go`, plus shared constructor/mappers in `rpc.go`), reading verified `TenantID`/`ActorID` solely from `authctx.RequireTenant(ctx)`.

## Keyset Pagination & Filtering (`server/kernel/pagination`)

- All unbounded list RPCs use AEAD+AAD opaque bidirectional keyset cursors (`page_size`, `page_token` -> `next_page_token`, `prev_page_token`) and zero `OFFSET`.
- Validate page sizes with `pagination.ValidatePageSize` (rejecting negative values with `pagination.invalid_page_size` on field `page_size`), escape search queries with `pagination.EscapeLike` alongside SQL `ESCAPE '\'`, bind procedure/principal/sort/filter AAD with `pagination.BindScope` + `pagination.NewFilterHasher`, open/seal cursors with `*pagination.Sealer`, query `pageSize + 1` rows via cursor-free `First` and strict `Seek` SQL queries (zero `OR` predicates, zero `ORDER BY CASE`), and finalize bidirectional pages with `pagination.FinalizePageWithFallback`.

## Guarded Background Jobs (`server/kernel/jobs`) & Event Subscribers

- Never import `github.com/riverqueue/river` in domain code. Define pure JSON `JobArgs` in `internal/ports/` without any `TraceParent` fields (`server/kernel/jobs` propagates W3C trace metadata automatically).
- Register typed queues via `reg.DefineQueue(...)` and workers via `jobs.RegisterTask`, `jobs.RegisterFanoutScanner`, `jobs.RegisterPeriodicCleanup`, or `jobs.RegisterPeriodicTicker`.
- Register async CloudEvents consumers via `Module.RegisterEventSubscribers` (`events.Subscriber`); `server/kernel/events` owns `sys_event_inbox` idempotency automatically.

## Standard Lifecycle, Logging & Seeding

- Construct every module with `New(cfg Config, deps Dependencies) *Module` using canonical `Dependencies` field names (`Pool`, `SystemReader`, `Events`, `Jobs`, `Flags`, `MeterProvider`, `TracerProvider`, `Logger`, `Now`) and implement the relevant `server/kernel/app` interfaces (`RegisterPublic`, `RegisterWorkers`, `RegisterEventSubscribers`, `SiteFeatures`, `RolePermissions`, and optional `RunBackground`/`Close` when owning background loops or closable resources).
- Use typed `slog` attributes (`slog.String`, `slog.Int64`) with static `snake_case` messages; default nil loggers to `slog.New(slog.DiscardHandler)` and never call `slog.Default()`.
- Keep deterministic local development fixtures in the standalone `server/cmd/seed` binary (zero build tags).
- Document every `Config` field with `json:"..."` and `doc:"..."` tags.
