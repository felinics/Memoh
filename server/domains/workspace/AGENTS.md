# Domain Golden Path (`server/domains/workspace`)

Use `NAME=<domain> mise run domain:new` to scaffold a new domain starting from this flat, progressive Go-idiomatic layout.

## Progressive Unidirectional DAG & Directory Layout

Every domain follows one acyclic dependency graph:

`{transport, jobs} -> service[/<feature>] -> store -> domain -> public`

`internal/transport/` and `internal/jobs/` may also import pure value objects from `internal/domain/`, and must never import `internal/store/`. Start flat and split subpackages only as complexity requires:

```text
server/domains/workspace/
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

## Execution and file access

- `Module.API().Open` is the execution entry point for session tools. Consumers persist the returned process reference and output cursors. Never pass terminal IDs, input IDs, boot sequences, or transport credentials to this API. If startup is uncertain, use the process reference on the error when available. Attaching still requires authorization.
- Registrations and member grants are independent of the execution provider. Machine credentials, terminal records and the daemon protocol belong to the user machine backend. Keep their RPCs separate from the execution contract. A failed wait or a missing result cannot justify starting another process.
- A provider may decline an operation it cannot deliver. Never silently ignore requested execution options or substitute filesystem access on the server. Patch application consumes file operations.

## Features in This Domain

Workspace and terminal state share one store and one transaction boundary, so they live in one domain as separate features:

- `internal/service/registry/`: Workspace records.
- `internal/service/credential/`: issue, authentication, and revocation of Workspace credentials (`mc_wk_`).
- `internal/service/connection/`: boot and epoch assignment of accepted daemon connections, and reconciliation with the daemon's Hello.
- `internal/link/`: the daemon connection, including handshake, single-process routing, and final-event acknowledgement. It stays outside `internal/service/` because it depends on ConnectRPC and Protobuf. Its contract is `api/proto/memoh/workspace/link/v1/link.proto`.
- `internal/service/process/`: one process lifecycle for pipes and PTYs, including spawn, input, output, result lookup and attachment. Terminal records belong to the user machine adapter.
- `internal/service/filesystem/`: authorized, bounded file operations on the same machine. `public/patch` applies versioned edits without a dedicated remote protocol.
- `internal/jobs/`: remove finished process records past retention. Never enqueue or recover startup commands.
- `internal/service/shared/`: transactions, the feature-flag check, and dependencies common to these features.

### Credential and Ownership Rules

- A tenant is an isolation boundary, not consent to share a machine. Default to the signed-in user; never take the owner from a request. Only the signed-in owner with active membership in that tenant can use or manage a personal workspace. Never share it or convert it to team ownership. Tenant owners and administrators have no override.
- Check both the action and resource scope. A session may use a team workspace through `workspace:team` or an explicit member grant. A team override replaces an administrator’s default rights, never granting management. Only the tenant owner can limit an administrator. Personal tokens and tenant keys do not inherit grants and must respect the holder’s or issuer’s team limits. Filter before paging and recheck grants on retained handles and output, not just at discovery.
- Ownership never selects an execution provider. Do not issue daemon credentials, report local routes or dispatch machine operations for managed registrations.
- Serialize management writes in tenant, registration, credential and process order. Disable and delete invalidate opened handles, including offline ones. Disable pauses user operations without disconnecting the daemon or stopping processes. Enable keeps valid credentials but cannot restore revoked ones. Keep confirmed results and do not equate a stop request with a confirmed exit.
- Serialize personal registration, team grants and credential issuance with membership removal. Remove received team grants and revoke personal credentials in the membership transaction. Never transfer ownership on departure.
- Only Workspace credentials may open the daemon link. Never grant `workspace:connect` to a role.
- Take the Workspace from the connection's credential. Check every identifier in a link message against it before writing or acknowledging anything.
- Answer each final event and output chunk individually; an error in one message must not end the connection, except a message without the ID its answer needs. `EventAck` means this event with this content is the stored result, because the daemon deletes the event on it. Reject only what can never succeed, use one reason for missing terminals and terminals of other Workspaces, and answer every unknown error with `EventRetry`.
- Record each identifiable pending or quarantined event of the Workspace's own unfinished terminals when activating the Hello, even for an incomplete snapshot. Record permanent rejections too. The marker (`unresolved_reported_at`) survives reconnects and excludes the terminal from loss detection without acknowledging the event.
- A transaction that writes on behalf of a daemon or creates a terminal must first call `LockCredential` with the credential of the connection, so that it is ordered against revocation.

### Daemon Instance Rules

- Each side ends a connection that brings no message for 30 seconds. Count only the wait for a message, not the time spent handling one.
- The transaction that assigns a start sequence also makes the instance the current one. Refuse an instance that was replaced; never make it current again.
- A connection becomes a route only at a later `(start sequence, epoch)` than any seen before, even while the Workspace has no route.
- `superseded` makes a daemon terminate every terminal and exit. Send it only when a newer instance exists, never to the earlier connection of the same instance.

### Reconciliation Rules

- Reconcile only after the connection has the route. A kill requested earlier is then found by reconciliation, and a later one finds the route.
- Only a complete snapshot of the latest connection that sent its Hello may declare a terminal lost. A later handshake alone does not stop the reconciliation of the route. Anything the daemon left out, or the server could not read, makes the snapshot incomplete.
- Declare terminals lost in one conditional update: bound to an earlier run, spawn possibly sent, not in the snapshot, no undelivered result recorded, and no result yet. Never select them first and update them later.
- Tell the daemon to end the terminals it still runs although they have a result or a kill request.

### Connection and access evidence

- Lock the credential before the runtime and existing process records. After waiting for a lock, read dependent rows in a later statement.
- The latest accepted Hello fixes the connection generation. A later handshake alone is not evidence that a process ended. Never infer an exit from a missed heartbeat.
- Check the original process and its credential on every incoming output chunk, including cache backfill after exit. Authorize delivery before advancing the caller’s cursor. Reject a chunk checked after revocation commits. A previously authorized append may still finish; never hold a database lock across cache I/O.
- Revocation requests termination and records loss of access. An offline process may continue running. Preserve existing outcomes, and never acknowledge a late result from a replacement credential as the original event.
- Opening a connected workspace binds its run across directory views, files and commands. Accept a new epoch on the same run. Reject a change of run or credential before attempting new effects.

### Spawn Delivery Rules

- Never dispatch a PTY request to a machine without PTY support. A retained record keeps its original input mode and initial dimensions.

- Only the request that creates a terminal may attempt to start it. If the daemon is offline before creation, leave no terminal or task. Generate the ID inside the adapter. Reject collisions without disclosing the original reference or sending a second command.
- Keep arguments, working directories, and environment overrides in request memory only. Never persist them, even encrypted, or include them in logs, errors, or metrics.
- Local dispatch and the connection holder share one PostgreSQL send marker. Lock the credential, check the current daemon run, and lock the terminal. Reject mismatched ownership or run, a kill request, a result, an unresolved report, or an earlier send. Commit `spawn_may_have_been_sent` before sending. Never clear it, even after a crash before the send.
- Forward only the initial attempt in isolated tests. Seal the command and input mode in memory, binding the tenant, Workspace, terminal, initial size, exact connection and short expiry. Check the exact holder, local connection, credential, current run, and epoch. Reject expired requests. Never switch connections or fall back to a second send. Leave production forwarding disabled.
- Never retry startup on failure, disconnection, or an unknown outcome. Reconnection, heartbeats, and maintenance cannot launch an old command or rebind it to another run. `workspace.outcome_unknown` means startup could not be confirmed. There is no pending delivery.
- Only the original call with positive evidence that the command was never written may settle a connection failure as `start_failed`. A timeout alone is insufficient. Never replace an outstanding report or a result.
- Only the caller observes the immediate start reply. The first final event may arrive before it. Store that result independently and notify by the same opaque process reference. Preserve pending and quarantined events, output recovery, and daemon tombstones. Only acknowledge a matching committed result.
- Commit a kill request before asking the daemon. If the send marker and outstanding evidence are both absent, record `canceled` in that transaction. Otherwise, keep the request for reconciliation and never infer cancellation from a missing reply.
- `canceled` means the command never started. A daemon reports it only for a terminal bound to its own run, so a kill carries the boot sequence the terminal is bound to.
- Send a write again only under its `write_id`. Report `failed` only when the daemon confirms that the input was not applied. An attempt sent without a conclusive reply, or a terminal bound to an earlier run, is `unknown`.
- Test maintenance with the independent worker pool. The worker can only delete old finished records within tenant scope. It cannot write outcomes, request termination, or change access.

### Retention Rules

- Delete only terminals that finished more than 30 days ago. Query the original ID while the record exists. Never reuse an expired ID. A late event gets `TERMINAL_UNAVAILABLE` only while the ID remains absent. The old daemon may still retain a tombstone, output or a pending event.
- `lost` reports an unavailable outcome. The command may still be running. Leave decisions about effects and compensation to the caller. Never turn this outcome or a failed lookup into a new command.

`linktest/` starts an in-process link server backed by PostgreSQL for this domain's and `memohd`'s integration tests. Tables use the `ws_` prefix. `workspace.enabled` gates access. Only the standalone server initializes this flag from an explicit tenant list; other hosts own their release rules. `workspace:read` authorizes opening and reading files. Require `workspace:write` for file changes and `workspace:execute` for all process operations including output. `workspace:manage` covers registration and credential management. The user machine's `workspace.process_result_available.v1` is only a notification. Recheck the original process through its authorized reference.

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
  - Domain root (`server/domains/workspace/*.go`) exported types, fields, functions, and methods must never reference `internal/` packages, and neither `public/` nor exported `Module` methods may accept or return `server/kernel/db` handles.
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
  - Customer plane: `api/proto/memoh/workspace/v1/` (`package memoh.workspace.v1;`, `WorkspaceService` and `ProcessService`, `option (memoh.common.v1.service_auth) = {plane: PLANE_CUSTOMER};`)
  - Cluster-internal S2S plane (when needed): `api/proto-internal/memoh/<domain>/<capability>/v1/` (`package memoh.<domain>.<capability>.v1;`, `PLANE_INTERNAL`)
- Hard package naming rules: NEVER use cross-language reserved keywords (`internal`, `private`, `public`, `protected`, `default`, `class`, `interface`, `enum`, `std`) as Protobuf package segments, and ZERO `buf:lint:ignore RPC_REQUEST_STANDARD_NAME` or `buf:lint:ignore RPC_RESPONSE_STANDARD_NAME` suppressions are permitted.
- Annotate every RPC with 4-axis `(memoh.common.v1.method_auth)` (`auth`, `scope`, `allow_machine`, `permission`) and verify `ValidateAllAnnotated()` on plane-bound `rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)`.
- Mirror 1 Service 1 File inside `internal/transport/` (`workspace.go` and `process.go`, plus shared constructor/mappers in `rpc.go`), reading verified `TenantID`/`ActorID` solely from `authctx.RequireTenant(ctx)`.

## Keyset Pagination & Filtering (`server/kernel/pagination`)

- All unbounded list RPCs use AEAD+AAD opaque bidirectional keyset cursors (`page_size`, `page_token` -> `next_page_token`, `prev_page_token`) and zero `OFFSET`.
- Validate page sizes with `pagination.ValidatePageSize` (rejecting negative values with `pagination.invalid_page_size` on field `page_size`), escape search queries with `pagination.EscapeLike` alongside SQL `ESCAPE '\'`, bind procedure/principal/sort/filter AAD with `pagination.BindScope` + `pagination.NewFilterHasher`, open/seal cursors with `*pagination.Sealer`, query `pageSize + 1` rows via cursor-free `First` and strict `Seek` SQL queries (zero `OR` predicates, zero `ORDER BY CASE`), and finalize bidirectional pages with `pagination.FinalizePageWithFallback`.

## Guarded Background Jobs (`server/kernel/jobs`) & Event Subscribers

- Never import `github.com/riverqueue/river` in domain code. Define pure JSON `JobArgs` in `internal/service/` (or `internal/service/shared/` for multi-subpackage domains) without any `TraceParent` fields (`server/kernel/jobs` propagates W3C trace metadata automatically).
- Register typed queues via `reg.DefineQueue(...)` and workers via `jobs.RegisterTask`, `jobs.RegisterFanoutScanner`, `jobs.RegisterPeriodicCleanup`, or `jobs.RegisterPeriodicTicker`.
- Register async CloudEvents consumers via `Module.RegisterEventSubscribers` (`events.Subscriber`); `server/kernel/events` owns `sys_event_inbox` idempotency automatically.

## Standard Lifecycle, Logging & Seeding

- Construct every module with `New(cfg Config, deps Dependencies) *Module` using canonical `Dependencies` field names (`Pool`, `SystemReader`, `Events`, `Jobs`, `Flags`, `MeterProvider`, `TracerProvider`, `Logger`, `Now`) and implement the relevant `server/kernel/app` interfaces (`RegisterPublic`, `RegisterWorkers`, `RegisterEventSubscribers`, `SiteFeatures`, `RolePermissions`, and optional `RunBackground`/`Close` when owning background loops or closable resources).
- Use typed `slog` attributes (`slog.String`, `slog.Int64`) with static `snake_case` messages; default nil loggers to `slog.New(slog.DiscardHandler)` and never call `slog.Default()`.
- Keep deterministic local development fixtures in the standalone `server/cmd/seed` binary (zero build tags).
- Document every `Config` field with `json:"..."` and `doc:"..."` tags.
