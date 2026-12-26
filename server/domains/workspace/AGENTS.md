# Workspace Domain (`server/domains/workspace`)

Owns tenant-scoped execution environment registrations (`ws_workspaces`), daemon credentials (`ws_workspace_credentials`), team access overrides (`ws_workspace_grants`), daemon runtime state (`ws_workspace_runtime`, `ws_daemon_instances`, `ws_installation`), and process execution records (`ws_terminals`).

## Package Boundaries

- `public/`: Pure Go execution contract (`API`, `Workspace`, `FileSystem`, `VersionedFiles`, `Command`, `Process`, `ProcessRef`, error codes, and thin CloudEvents). Consumers persist `ProcessRef` and stream `Offsets` without seeing terminal IDs, boot sequences, or daemon credentials.
- `public/patch/`: Versioned text patch preflight and sequential application operating strictly over `public.VersionedFiles` without a separate remote protocol.
- `spi/`: Same-transaction composition-root contracts (`TenantReader`, `MemberRemovalHook`) bridging IAM membership checks and member-removal cleanup through bootstrap without cross-domain `spi/` imports or exposing `db.Tx` from the domain root.
- `internal/domain/`: Pure registration, credential, process, result, viewer, and run-binding aggregates with zero database or transport imports.
- `internal/store/`: Exclusive PostgreSQL 18 / `sqlc` persistence boundary for all `public.ws_*` tables, scoped credential-digest lookup (`app.workspace_credential_sha256`), and retention queries.
- `internal/linkhub/`: Pure in-memory daemon connection route registry, contiguous output prefix cache, reconciliation loop, and outbound `Daemon`/`ViewerLink`/`FileSystem` adapters with zero ConnectRPC, Protobuf, or broker imports.
- `internal/transport/` & `internal/transport/link/`: ConnectRPC customer handlers (`WorkspaceService`, `ProcessService`) and WebSocket daemon link handler (`LinkService`), owning all Protobuf wire mappings.
- Protobuf contracts:
  - Customer API (`api/proto/memoh/workspace/v1/`): `WorkspaceService` and `ProcessService` (`PLANE_CUSTOMER`, exported in `@memoh/api-sdk`).
  - Daemon link protocol (`api/proto/memoh/workspace/link/v1/`): `LinkService` (`PLANE_CUSTOMER`, requiring `workspace:connect`, physically excluded from the Web SDK); consumed by the standalone user-machine daemon in `daemon/memohd/`.

## Core Invariants

- **Ownership & Access Isolation**: Personal workspaces belong strictly to the signed-in owner within the same tenant; never share them or allow tenant owners/admins to override access. Team workspaces require both action (`workspace:{read,write,execute,manage}`) and resource scope (`workspace:team` or an explicit `ws_workspace_grants` row). Positive grants never confer management, only the tenant owner can restrict an administrator, and personal tokens or tenant API keys never inherit member grants and must stay within the holder's or issuer's current team limits.
- **Four-Table Lock Order & Member Departure**: Acquire locks in strict order: `iam_tenants` (via `spi.TenantReader.LockMembersTx` or IAM `RemoveMemberTx`), `ws_workspaces` (`FOR NO KEY UPDATE`), `ws_workspace_credentials`, then `ws_workspace_runtime` / `ws_terminals`. Re-read dependent rows after waiting on a lock. Member removal revokes personal credentials and deletes received team grants in the same IAM transaction without transferring personal ownership.
- **Credential & Run Identity**: Never grant `workspace:connect` to any tenant role. Take the target workspace solely from the authenticated daemon credential and lock it with `LockCredential` before writing daemon state or creating a terminal. Refuse replaced daemon instances permanently (`CodeSuperseded`), bind opened handles to the active run, and reject stale runs or revoked credentials before performing new effects.
- **Single-Start Marker & Cancellation Tombstones**: Keep argv, working directories, and environment overrides in request memory only (never persist or log them). Commit `spawn_may_have_been_sent` before writing a start command and never clear it; never queue offline starts or retry an uncertain start automatically. Record `kill_requested` before contacting the daemon; record `canceled` in the same transaction only when both the send marker and unresolved evidence are absent.
- **Reconciliation & Unresolved Evidence**: Reconcile only after the latest valid connection activates its route. Persist `unresolved_reported_at` for pending or quarantined events even on incomplete `Hello` snapshots so those terminals are never declared `lost`. Only a complete snapshot on the latest connection may mark unreported earlier-run terminals `lost` in a single conditional update.
- **Retention & Six-Role Hygiene**: `role_system_ro` and `role_admin_ro` hold column-level `SELECT` on `ws_workspace_credentials` excluding `token_sha256`. `role_worker` may delete only finished `ws_terminals` rows older than 720 hours within tenant scope and must never write outcomes, request kills, or alter access.
