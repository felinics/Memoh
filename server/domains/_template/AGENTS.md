# Domain Golden Path (`server/domains/_template`)

Use `NAME=<domain> mise run domain:new` to scaffold a new domain starting from this flat, progressive Go-idiomatic layout.

## Progressive Unidirectional DAG & Directory Layout

Every domain follows one acyclic dependency graph:

`{transport, jobs} -> service[/<feature>] -> store -> domain -> public`

`internal/transport/` and `internal/jobs/` may also import pure value objects from `internal/domain/`, and must never import `internal/store/`. Start flat and split subpackages only as complexity requires:

```text
server/domains/_template/
├── config.go                 # Single source of domain Config + DefaultConfig() + Validate()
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
    ├── domain/               # [Optional] Pure aggregates, invariants, and shared value objects (zero DB/HTTP/OTel/SDK)
    ├── store/                # Exclusive PostgreSQL/sqlc persistence boundary (only package allowed to import server/kernel/db/raw)
    ├── service/              # Flat use-case orchestration (package service) wired directly to *store.Store and otel/metric
    ├── jobs/                 # Guarded async workers via server/kernel/jobs facade (imports internal/service; zero raw river or store)
    ├── transport/            # 1 Service 1 File ConnectRPC handlers (<domain>.go, rpc.go; zero store imports)
    └── integration/          # Single-domain PostgreSQL 18 integration tests (*_test.go only; one package-wide ManagedCluster)
```

### Progressive Scaling by Domain Size (Tier 1 / Tier 2 / Tier 3)

- **Tier 1 (Small / single workflow)**: Keep a flat `internal/service/` split by file, use `go.opentelemetry.io/otel/metric` directly in `internal/service/`, and omit `internal/domain/` or `internal/metrics/` when unnecessary.
- **Tier 2 (Medium)**: Keep a flat `internal/service/` by default; split into `internal/service/<feature>/` subpackages when distinct trust surfaces or compile-time privilege narrowing justify physical separation. Add an optional `internal/metrics/` package injecting concrete `*metrics.Recorder` once instrument count grows.
- **Tier 3 (Large / multi-aggregate)**: Split cohesive sub-capabilities into `internal/service/<feature>/` with cross-subpackage helpers and `*JobArgs` in `internal/service/shared/`; optionally add `internal/metrics/` (concrete `*metrics.Recorder`) and `internal/wiring/` (permitted to import exact `internal/store`, never `sqlcgen` or `server/kernel/db/raw`).

### Acyclic Placement of Shared DTOs & `*JobArgs`

- **Shared pure scan/filter value objects (`store ∩ jobs` or `store ∩ transport`)**: `internal/domain/` (zero `server/kernel/db`, `server/kernel/jobs`, or framework dependencies).
- **`*JobArgs` and queue constants**: `internal/service/` (flat domains) or `internal/service/shared/` (multi-subpackage domains); never create an `internal/ports/` or `internal/jobargs/` directory.
- **Pure persistence row/cursor/query DTOs**: `internal/store/` (must expose neutral Go and domain types only).
- **RPC `*Input` / `*Result` orchestration models**: colocated in the owning `internal/service[/<feature>]/` package.

## Service-to-Store Wiring & Architecture Guardrails (Enforced by `policy`)

- **Direct `*store.Store` by Default**: Never create centralized `internal/ports/` mirror packages. Inject concrete `*store.Store` directly into `internal/service/` (and optional `internal/wiring/`).
- **Consumer-Local Narrow Interfaces (1–6 Methods) for Only Three Boundaries**:
  1. **External I/O & multi-driver adapters** (e.g., OIDC, WebAuthn, object storage, external mailers, webhook verifiers, Redis locks/PubSub): keeps vendor SDKs and `server/kernel/httpkit` out of `internal/service/`.
  2. **Compile-time privilege narrowing**: a low-trust entrypoint declares only the minimal 1–3 store methods it is allowed to call.
  3. **Deterministic concurrency race barriers**: inject concrete `*store.Store` by default, exposing an optional 1-method locker hook only where tests need a deterministic pause point.
  - `internal/transport/` and `internal/jobs/` may also declare minimal consumer interfaces over `internal/service/` (`Service`, `SyncHandler`) for isolated protocol and worker-registration unit tests.
- **Store API Purity (`rule6_store_api_leak`) & Direction Locks**:
  - `server/kernel/db/raw` may only be imported by `internal/store/` (and approved kernel packages).
  - `internal/store/sqlcgen` may never be imported outside `internal/store/`.
  - Exported `internal/store/` declarations must never expose `pgx/v5`, `pgconn`, `pgtype`, `server/kernel/db/raw`, or `*/sqlcgen` types directly or transitively.
  - Non-test `internal/store/` files must never reverse-import `internal/service`, `internal/transport`, `internal/jobs`, `server/kernel/httpkit`, ConnectRPC, Protobuf, or River.
- **Service, Transport, Jobs & Root Isolation**:
  - `internal/service/**` may import exact own `internal/store`, `internal/domain`, optional `internal/metrics`, and `go.opentelemetry.io/otel/{metric,trace}`, and must never import `internal/store/sqlcgen`, `internal/transport`, `pgx/v5`, `river`, ConnectRPC, Protobuf, `server/kernel/db/raw`, `server/kernel/httpkit`, or external protocol drivers.
  - `internal/transport/` and `internal/jobs/` must never import `internal/store`, `pgx/v5`, or `server/kernel/db/raw`.
  - Domain root (`server/domains/_template/*.go`) exported types, fields, functions, and methods must never reference `internal/` packages, and neither `public/` nor exported `Module` methods may accept or return `server/kernel/db` handles.
  - `internal/integration/` may contain only `*_test.go` files and must not import `server/kernel/db/raw` or `server/bootstrap`.

## Two-Tier Domain Testing (Zero Fake In-Memory DBs)

Never hand-write in-memory repository fakes (`fake*Repo`) to simulate SQL, constraints, lock order, or Row-Level Security:

- **Layer 1 (Zero Docker, millisecond unit tests via `mise run test:fast`)**:
  - Test pure aggregates, state transitions, quota/math rules, normalization, and validation in `internal/domain/*_test.go`.
  - Keep `internal/service/*_test.go` scoped to pure pre-DB guards (validation, feature flags, nil-dependency checks) and `*JobArgs` JSON/queue contracts.
  - Keep `internal/transport/*_test.go` scoped to ConnectRPC auth planes, tenant/actor scope enforcement, and Protobuf mapping with a minimal local service stub.
  - Keep `internal/store/*_test.go` scoped to pure error-translation unit checks (`translateError`).
- **Layer 2 (Single `ManagedCluster` Real PostgreSQL 18 in `internal/integration/`)**:
  - Place all transactional service orchestration, `FORCE ROW LEVEL SECURITY`, 6-role privilege, constraint/trigger, and lock-ordering tests in the domain's single `internal/integration/` package.
  - Maintain one package-wide `dbtest.NewManagedCluster(...)` driven by `TestMain` (`os.Exit(cluster.RunMain(m))`), enable `t.Parallel()`, gate every test with `dbtest.RequirePostgres(t)`, and clone isolated databases via `cluster.NewDatabase(t).OpenRolePools(t)`.
  - Never call `dbtest.OpenCluster` per test and never write raw `if testing.Short() { t.Skip(...) }` under `server/domains/**`.

## Protobuf Package Naming & 4-Axis Authorization Contract

- Split Protobuf contracts by physical plane using `memoh.*` packages (enforced by `policy.CheckProtoSources` / `rule_proto_package_naming`):
  - Customer plane: `api/proto/memoh/template/v1/template.proto` (`package memoh.template.v1;`, `TemplateService`, `option (memoh.common.v1.service_auth) = {plane: PLANE_CUSTOMER};`)
  - Cluster-internal S2S plane (when needed): `api/proto-internal/memoh/<domain>/<capability>/v1/` (`package memoh.<domain>.<capability>.v1;`, `PLANE_INTERNAL`)
- Hard package naming rules: NEVER use cross-language reserved keywords (`internal`, `private`, `public`, `protected`, `default`, `class`, `interface`, `enum`, `std`) as Protobuf package segments, and ZERO `buf:lint:ignore RPC_REQUEST_STANDARD_NAME` or `buf:lint:ignore RPC_RESPONSE_STANDARD_NAME` suppressions are permitted.
- Annotate every RPC with 4-axis `(memoh.common.v1.method_auth)` (`auth`, `scope`, `allow_machine`, `permission`) and verify `ValidateAllAnnotated()` on plane-bound `rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)`.
- Mirror 1 Service 1 File inside `internal/transport/` (`template.go`, plus shared constructor/mappers in `rpc.go`), reading verified `TenantID`/`ActorID` solely from `authctx.RequireTenant(ctx)`.

## Keyset Pagination & Filtering (`server/kernel/pagination`)

- All unbounded list RPCs use AEAD+AAD opaque bidirectional keyset cursors (`page_size`, `page_token` -> `next_page_token`, `prev_page_token`) and zero `OFFSET`.
- Validate page sizes, resolve allowlisted sort axes, bind procedure/principal/sort/filter AAD, and open cursors before database reads via `pagination.PrepareList` (backed by `pagination.ValidatePageSize`, `pagination.SortSpec`, `pagination.BindScope`, `pagination.NewFilterHasher`, and `*pagination.Sealer`), escape search queries with `pagination.EscapeLike` alongside SQL `ESCAPE '\'`, query `pageSize + 1` rows via cursor-free `First` and strict `Seek` SQL queries (zero `OR` predicates, zero `ORDER BY CASE`), and execute + finalize bidirectional pages with Page 1 fallback via `pagination.FetchPage`.

## Guarded Background Jobs (`server/kernel/jobs`) & Event Subscribers

- Never import `github.com/riverqueue/river` in domain code. Define pure JSON `JobArgs` in `internal/service/` (or `internal/service/shared/` for multi-subpackage domains) without any `TraceParent` fields (`server/kernel/jobs` propagates W3C trace metadata automatically).
- Register typed queues via `reg.DefineQueue(...)` and workers via `jobs.RegisterTask`, `jobs.RegisterFanoutScanner`, `jobs.RegisterPeriodicCleanup`, or `jobs.RegisterPeriodicTicker`.
- Register async CloudEvents consumers via `Module.RegisterEventSubscribers` (`events.Subscriber`); `server/kernel/events` owns `sys_event_inbox` idempotency automatically.

## Standard Lifecycle, Logging & Seeding

- Construct every module with `New(cfg Config, deps Dependencies) *Module` using canonical `Dependencies` field names (`Pool`, `SystemReader`, `Events`, `Jobs`, `Flags`, `MeterProvider`, `TracerProvider`, `Logger`, `Now`) and implement the relevant `server/kernel/app` interfaces (`RegisterPublic`, `RegisterWorkers`, `RegisterEventSubscribers`, `SiteFeatures`, `RolePermissions`, and optional `RunBackground`/`Close` when owning background loops or closable resources).
- Use typed `slog` attributes (`slog.String`, `slog.Int64`) with static `snake_case` messages; default nil loggers to `slog.New(slog.DiscardHandler)` and never call `slog.Default()`.
- Keep deterministic local development fixtures in the standalone `server/cmd/seed` binary (zero build tags).
- Document every `Config` field with `json:"..."` and `doc:"..."` tags.
