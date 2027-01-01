# Workspace Domain (`server/domains/workspace`)

Memoh tracks one `Execution` per command attempt in Redis when terminals are enabled, even when no process starts. PostgreSQL stores only durable registrations, native session bindings, runtime fencing, daemon instances, and the installation ID. The connected `memohd` supervises the actual `Process`. File operations never create executions.

Only trusted server code allocates an `ExecutionID` (`exec_<base32>`). Never reuse it within its anti-collision window. Use the same public type and parser across AgentSession, Workspace, forwarding, Link, and `memohd`. Reject other prefixes and bare UUIDs on the wire. Match live reports, results, input, and output by `execution_id`. Do not introduce a second identifier.

User machines use `memohd` and [Link v8](../../../api/proto/memoh/workspace/link/v1/) (`PROTOCOL_VERSION_TERMINAL`) for commands and project files. Never run user commands or access project files through the server's filesystem.

## Package boundaries

- `public/`: Open a workspace through `Module.API().Open`. Use `Workspace.Command(script)` with optional interpreter, TTY, directory, environment, streams, timeout, and display name. `Process` exposes `SendInput`, `CloseInput`, `Kill`, `Wait`, `Output`, `ExecutionID`, `Detach`, and a single `Offset() int64`. Resume with `Attach(ctx, id, offset)` or inspect with `ProcessResult(ctx, id)` through `ProcessResultReader`. Failures never permit replay.
- `public/filesystem.go`: Require a nonempty `FileRange.Revision` only for successful range reads. Never combine ranges with different revisions. Keep directory cursors and workspace access checks independent. Reject conditional mutations instead of ignoring their conditions.
- `public/patch/`: Use one Go engine for [whole patches](#whole-patches). Check declared capabilities before reading files. Preflight the entire patch and recheck contents and permissions before each change, including edits after a move. This is not atomic compare-and-swap. Identical replacements can pass. Use exclusive creates and moves, delete nonrecursively, and report partial results without retrying.
- `spi/`: Host connections, forwarding, and narrow process interfaces. Use `TenantReader` to check current membership in the caller's transaction. Never expose a database transaction from the domain root.
- `internal/domain/`: Pure registration, access, execution, run, and summary rules.
- `internal/store/`: Exclusive PostgreSQL and `sqlc` boundary for registrations, credentials, runtime state, daemon instances, and installation identity. Holds no execution history, retention jobs, or dispatch confirmation tables.
- `internal/terminals/`: Redis short-lived terminal metadata, single-claim dispatch, 60 s liveness deadlines, 10 min recent projections, 24 h anti-collision records, and pending completion notifications (bucketed hash tags, Lua scripts, Redis `TIME`, SHA-256 tool credential digests). No in-memory fallback or hot switch.
- `internal/service/`: Keep discovery and Redis execution summaries in `registry`, authentication in `credential`, and one-time device enrollment in `pairing`. Recheck file access and target identity in `filesystem`.
- `internal/service/clientops/`: Resolve session authority, manage request lifetime, and check starts, stops, writes, and patches on the holder. Inject process and file services separately. Keep transport and tool settlement out.
- `internal/service/process/`: Register attempts, authorize terminal operations, manage tool credentials, and claim each start at most once on the connection holder. Never resolve session intents or dispatch patches here.
- `internal/service/connection/`: Assign runs and connection epochs, validate handshakes, and track active connections.
- `internal/connections/`: `connections.Registry` tracks only local connections, negotiated capabilities, and the current connection per workspace. Keep wire protocols and brokers out.
- `internal/routing/`: `routing.Table` tracks holder location, connection generation, and TTL across replicas. A route grants no access.
- `internal/revocation/`: `revocation.Notifier` prompts holders to recheck bindings in PostgreSQL. A notification never proves revocation.
- `internal/daemon/`: `daemon.Client` selects a target via `resolve` (prefer local, then shared routes only when forwarding is enabled) and pins it via `bound` without retargeting.
- `internal/transport/`: Map the [customer contract](../../../api/proto/memoh/workspace/v1/) to authorized operations. Keep registration, native session bindings, and restricted `ToolService.Run` separate. Expose neither daemon messages nor peer forwarding through the Web SDK.
- `internal/transport/link/`: Handle Link v8 handshakes, streams, heartbeats, and wire mappings. `Forwarder` sends only to the designated holder with `v3` sealed payloads. Keep the [daemon](../../../daemon/) independent of server internals.
- `internal/jobs/`: Run the bounded 5 s Redis terminal watchdog per connector and combined host (`Sweep` + `PublishTx` + `Ack`), independent of AgentSession.
- `internal/integration/`: Exercise membership, route changes, locks, RLS, and delivery against PostgreSQL and Redis. Keep daemon test peers outside the domain.

## Host roles and workspace operations

- Use the same host role as AgentSession. Reject undefined roles. In split deployments, mount Workspace resources, `WorkspaceNativeBindingService`, `WorkspacePairingService`, and `ExecutionService` (reading recent Redis projections) on the business API. Never accept streams there.
- Mount `ProcessControlService` (`SpawnProcess`, `GetProcess`, `KillProcess`, `SendInput`, `ReadOutput`) and restricted `ToolService.Run` on `client-connector`. The connector also hosts session streams and daemon Link v8. A combined host mounts each public service once.
- Only the agent worker advances AgentSession state. It calls `WorkspaceOperations` directly on a private, workload-authenticated connector endpoint. A combined host calls `Module.WorkspaceOperations(authority)` in process without a network endpoint. Never relay operations through the business API.
- Map the typed Go methods (`InspectWorkspace`, `StartExecution`, `InspectExecution`, `ReadOutput`, `WriteStdin`, `StopExecution`, `ApplyPatch`) to the private [WorkspaceOperationsService](../../../api/proto-internal/memoh/workspace/operations/v1/). Accept only identifiers and `WorkerFence`. Resolve the authenticated actor, binding, and lease through AgentSession. Recheck membership and the original lease before delivery.
- Discover capabilities from the current binding without a pending call. Check membership and registration, then evaluate file writes and execution independently against the target. Never take authority from a page snapshot or require a new start to inspect an existing execution.
- Match the stored kind, instance, and dispatch to the method. Process operations require the matching execution. Patches require file support and no execution. Never accept caller-supplied tool arguments.
- `StartExecution` reads the original script, interpreter, TTY choice, env, display name, and bound directory. `ReadOutput` reads a single `offset` from the persisted call and returns bytes in arrival order with stream segments, actual `Offset`/`NextOffset` and loss semantics. `WriteStdin` resolves raw UTF-8 `data` and `close_stdin`, consumes a one-time write ticket via `authority.ClaimDispatch`, and rechecks before write and delivery. Returns `outcome` in `ok` / `failed` / `unknown`.
- `StopExecution` attempts one stop for the original execution after verifying the original initiator and consuming its one-time eligibility. Never retry on a lost reply or treat a stop as proof of exit. Never compete with `apply_patch` for a single shared dispatch slot.
- Never call AgentSession or Redis inside a PostgreSQL transaction. Never hold database locks across network calls. Release preflight locks before rechecking `WorkerFence`. Recheck session, lease, source, and access before delivery. Lease loss blocks delivery but cannot undo a committed request.

## Tools inside an execution

- In a managed terminal, route `memoh` through `toolclient.RunRoot` only. Never consult a login profile or run local management commands there. Negotiate `cli_v3` on Link v8. On supported systems, prepend the temporary managed entry to the execution's `PATH` even without a grant. Never fall back to an installed binary or a login. Missing tool support must not disable ordinary commands.
- `memoh tool list` returns `list` and `help` for direct starts. For agent starts, verify the member's chat access, original session, workspace, execution, and history revision. Intersect the installed services and client features with those grants. Negotiate `ask` separately from the managed command catalog. Keep the launcher root names in sync with the catalog, without linking the command parser into the launcher. Check provider read and probe permissions independently. List a group only if at least one operation is available; filter help by operation.
- Generate a fresh 32-byte random tool credential per eligible start. Store only its SHA-256 digest in Redis. Deliver the raw token to `memohd` memory inside `SpawnSpec.tool_credential` over Link v8 (and sealed `v3` forwarding when remote). Never place it in environment variables, logs, summaries, or process output.
- Inject only the local IPC socket locator and `execution_id` into the terminal subprocess environment; neither grants authority. `memohd` verifies the OS kernel PeerPID and execution ownership on IPC, then returns the trusted server base URL, public `workspace_id` and `tenant_id` TypeIDs, and the opaque `wt_<rawURLBase64>` bearer credential. Report `unavailable` without IPC and `denied` when authority fails.
- The CLI invokes `POST /memoh.workspace.v1.ToolService/Run` directly over HTTPS (HTTP only on dev loopback) with `Bearer wt_<rawURLBase64>`. Disable redirects and automatic retries. Business tool calls never proxy through `memohd`.
- `ToolService` is mounted only on connector and combined hosts behind a restricted `workspace:tool` entry. Ordinary customer credentials and Link tickets must never hold `workspace:tool`. Revalidate the original execution operator, IAM session/PAT/tenant key or Agent origin, access revision, binding, boot, and connection before running and delivering.
- Invalidate the tool credential immediately on stop, exit, liveness timeout, access revision change, credential rotation, or boot change. Never replay an operation if delivery fails.
- Use [toolcli](../../../cli/toolcli/) for discovery and asks, and [agentcli](../../../cli/agentcli/) for the shared command grammar and permissions. Pass the verified execution to [AgentSession](../agentsession/AGENTS.md#commands-inside-an-agent-shell), not a synthetic login. Return only projections safe for all terminal viewers, including in errors.

## Project context

Resolve context reads from the session binding, never a worker-supplied path. Keep the same member, access revision and connection throughout a scan. Restrict local and forwarded file calls to the scanner's read operations. Recheck the original lease and target before delivery. Never claim a dispatch or synthesize a customer login for discovery.

## Whole patches

- Require `files_v3` for all file requests on Link v8. Never downgrade. Send each patch in one request to the selected `memohd`. Apply it locally under the file root. Never split it into remote file calls or start a shell.
- Use the native request for `patch.Apply` on `workspace.Files()` with the caller's current identity and directory chain. Run the engine directly on a generic `FileSystem`. Never grant ordinary file calls the authority of an agent dispatch.
- For `apply_patch`, resolve the actor, bound directory, and original patch from AgentSession. Require current membership and file support, not process support. Never synthesize a login or accept this authority for a different operation.
- For local and forwarded agent patches, the holder rechecks session version, original lease, dispatch, request, membership, access revision, source, and connection under the send lock. Only then consume the dispatch once through AgentSession. Never consume it on a probe or read-only recheck.
- Recheck the target and session authority after claiming. Never restore a consumed dispatch, even if the send fails.
- `memohd` pins the project directory before queuing and verifies its identity before each local file operation. Treat a missing or replaced directory as a conflict.
- Return a verified partial patch result with no operation error, including a move followed by a failed edit. Keep the underlying file error category for Go file callers, not in the agent result.

## Tenant membership and lock order

- Default to `user`: only the active owner with `workspace:use` may discover or use it. Return not found to every other member, including admins and owners of the tenant. A PAT acts for its holder. Tenant keys may use only `tenant` workspaces, never the issuer's private resources.
- `tenant` grants use to active members with `workspace:use`. Creation, script changes, registration management and credential access also require `workspace:manage` (OWNER/ADMIN) at ingress and in live IAM. Enrollment redemption rechecks the issuer. Redemption must assert the scope bound to the token. Never infer sharing from an installation or an administrator role.
- `TransferWorkspaceScope` requires both permissions and a session or PAT. Only the private owner may share; privatization assigns the caller. Increment the access revision on every change, not on a no-op. Never carry another member's catalog forward.
- Require tenant authentication and `workspace:use` for registration management, receipt recovery and ordinary binding. Anonymous pairing is limited to `RedeemWorkspaceEnrollment`, `RedeemPortalEnrollment`, `GetPortalEnrollmentProgress` and `CancelPortalEnrollmentByProof`. Reject identified callers, Authorization and cookies. Use `no-store` on enrollment responses. Never allow machine tokens for receipt recovery or binding operations.
- Intersect personal token scopes with the holder's current permissions and tenant key scopes with the issuer's. Recheck membership on every page, operation, and delivery. Revoke affected bindings in the same transaction as a scope change, membership removal or loss of management rights. Preserve personal bindings on management-only demotion. Disconnect exact revoked bindings only after commit.
- Select only a visible `registered` workspace in the current tenant for chat. Offline status and unknown capabilities never block selection. Recheck membership and registration on first input.
- Observe only the visible page. Prefer local connections, batch remaining route snapshots, and verify active sources together via `ListActiveSources` against `ws_workspace_runtime.connection_generation` (never `epoch_counter`). Batch IAM session and membership checks on the same reader. Skip registrations deleted between page selection and recheck.
- Lock membership, registration (`FOR NO KEY UPDATE`), credential (`LockDaemon` / `LockSource`), and runtime in that order. `Allocate` resolves the credential's workspace, locks the registration `FOR NO KEY UPDATE`, then locks the credential via `LockDaemon`. Read dependencies again after waiting.
- Bind the caller and access revision at open. `Open()` and online observations verify `(credential, boot, accepted_epoch)` against `connection_generation`. A new connection on the same run can serve new requests, never redirect in-flight work.
- Require the original initiator to write stdin (`Process.can_input` / `Capabilities.can_write_stdin`). Other authorized members can read output and request a stop without gaining input control.
- Start every execution with a single `script` and an optional executor. Default to POSIX `/bin/sh -c` or Windows native `cmd.exe /D /S /C`, or reject explicitly. No argv concatenation, dynamic resize, or controller leases.
- Use separate pipes by default and a fixed 24x80 PTY only for `tty: true`. Never switch modes on failure. Pipes label stdout and stderr and accept an explicit end of input. A PTY merges output and rejects closing input.

## Connection identity

- `memohd` connects outbound with a short-lived native `LINK` ticket. Verify the exact binding, registered workspace, parent session, link tenant and creator's current authority. Require the private owner with `workspace:use` or a shared workspace manager. Never grant `workspace:connect` to a role.
- Bind only the authenticated native session. Compare the confirmed scope, context generation, explicit access revision (including zero) and binding ID under lock. Empty means unbound. A session move must also identify the prior workspace and binding. Never infer the link tenant from the active team or expose another session ID.
- Enforce authorization before WebSocket upgrade. Require Link v8 (`PROTOCOL_VERSION_TERMINAL`) for both `GetIdentity` and handshake. Reject incompatible peers before `Hello`. Negotiate only shared capabilities (`exec_v1`, `pty`, `files_v3`, `cli_v3`). Require `exec_v1` for every start and also `pty` for a TTY. Reject before the claim when either is missing.
- Authenticate incoming reports with `LockDaemon`, which locks the original credential. `LockSource` checks outgoing operations, not daemon identity.
- Never reactivate a superseded instance. Accept only newer boot and epoch pairs.
- Use the Workspace AEAD keyring only for cross-node forwarding with `v3` sealing. Bind each request to its target and each reply to its request. Forward only to a configured, authenticated holder. Never forward a second time or retry an uncertain mutation.
- On revocation or deletion, revoke credentials in PostgreSQL independently of Redis (no cross-store commit). Reverify against PostgreSQL; never rely solely on Redis or notifications.

## Single dispatch, Redis metadata, and watchdog

- Keep scripts, directories, and environment overrides in request memory only. Never log or persist them. Reject execution ID collisions (including 24 h Redis anti-collision keys) without disclosing existing executions.
- Terminals require Redis when enabled; no in-memory fallback or hot switch. An OSS host without terminals and Agent still starts, though no-Redis deployment paths need standalone verification.
- Redis stores only short-lived metadata, recent lists (10 min default after end), single-claim dispatch markers, 60 s liveness deadlines, SHA-256 tool digests, and pending completion notifications (15 s claim lease).
- Liveness renewals accept only the matching principal, credential, boot, accepted connection, and live IDs (max 512 per heartbeat, full coverage before each 10 s rotation). Heartbeats and `Hello` carry `live_execution_ids`; never truncate above the 512 concurrent cap per machine.
- Commit each start claim in Redis before writing `SpawnCommand` to Link. Never clear a claim, queue offline work, or retry an uncertain start.
- First completion or liveness timeout writes a unique stable notification `EventID` in Redis and queues it in `pending`. The bounded 5 s watchdog sweeps Redis (`TIME`) and publishes `workspace.process_result_available.v1` via PostgreSQL `PublishTx` (reusing `sys_event_inbox` for deduplication) before calling Redis `Ack`. A notification is not an exit code.
- A late valid `FinalEvent` from the original run may correct a retained `lost` record in place without renewing retention, emitting a second notification, or rebuilding expired entries.
- If Redis loses data, refuse old operations and never reconstruct or replay missing records.

## Daemon memory and output

- Keep a 1 MiB circular byte tail buffer per active execution addressed by absolute byte offset. Pipe streams share that offset in arrival order. Segment lengths must add up to the returned data.
- Start a 10-minute retention timer when output drain finishes, capped at 10,000,000 bytes and 1024 finished entries total. Evict oldest finished entries first without blocking process output.
- Send `FinalEvent` at most once after exit and tail drain finish. Do not keep an event queue, retry rejected events, or persist executions, output, quarantined events, or replay records across daemon restarts.
- Keep process supervision, identity, the exclusive state directory lock and authenticated installation binding. Refuse to adopt an unbound directory containing data other than the daemon lock and profile. Tell the operator to preserve it and use a fresh directory. Never clear or migrate it automatically.
- `ReadOutput` uses `byte_offset` and `max_bytes`. Return the actual slice start in `byte_offset`; a value greater than requested signals an explicit gap.
- On an online minimum release raise (`release.Required`), `memohd` stops accepting new work and drains in-flight requests and running processes without force-killing before restarting.

## Storage and retention

- Enforce `FORCE ROW LEVEL SECURITY` on workspace tables. Grant no direct access to `role_worker`. Administrative session revocation uses only tenant-scoped metadata and `UPDATE (revoked_at)` on bindings. Keep registration attempts immutable and unique per tenant.
- Store only token digests and prefixes. Scope global token and poll lookups to transaction-local `app.workspace_enrollment_sha256` and `app.portal_approval_poll_sha256` respectively. Withhold digests from read-only roles. Check deadlines after locking with `clock_timestamp()`. Exclude active approvals from receipt pruning.
- Keep `token_sha256` inaccessible to `role_system_ro` and `role_admin_ro`.
- Never migrate existing development databases or run `Down` in production. Test `Up -> Down -> Up` only on an isolated empty database. Goose skips versions already applied.

## One-line device connection & always-on client file capability

- Keep `connectcommand` secret-free. Verify immutable HTTPS installer metadata and pinned SHA-256 before issuance. Agent `workspace_connect` checks membership and `workspace:use` but never issues codes. Compose a POSIX pipe only on explicit copy after checking identity, intent and eligibility. Use hidden input on Windows. Keep secrets out of arguments, URLs, environment variables, files, free text, logs and telemetry.
- Route by prefix without fallback. For `mc_enr_*` retain the 15-minute window. Require an active same-origin native session and explicit terminal confirmation in setup. Check `expected_tenant_id` when supplied before spending the code. Register on redemption and bind separately.
- For `mc_penr_*` hash the token with the `memoh-portal-enrollment-v1:` prefix. Bind portal actions to the original actor, live browser session, tenant and current permissions. Reissue invalidates the previous unused code for that session and tenant. Cap unused codes at five per user and tenant. Block legacy browser issuance both when enabled and when paused.
- Rate-limit redemption by IP and tenant. Recheck the browser session before consuming the 30-minute code. Reserve an ID only, allow ten minutes for approval and two minutes from first approval for claim. Register and bind only inside the IAM claim transaction. Never replay issuance, decisions, cancellation or uncertain exchanges.
- Recover lost redemption replies with the attempt ID and independent poll proof, never the PKCE verifier. The read-only fingerprint helps visual comparison, not device authentication. Hide expired device details immediately and clear hostname, device name and working directory atomically on every terminal transition. Sweep at least every 30 seconds.
- Keep the old service running during approval. Require the exact Link heartbeat acknowledgement and server confirmation before reporting success. Expire unconfirmed approvals after five minutes without revoking reused sessions.
- `memoh setup` checks the account, project and service before spending the code. Allow a home directory as the project root. Open and pin the root before advertising `files_v3` or recording update readiness. This does not sandbox commands. Keep private state, service files and legacy credential paths inaccessible to file operations and patches. Never read or enumerate legacy secrets.
- Serialize setup and updates. Keep only non-secret targets in `registration.json`; never activate a staged replacement during normal startup. Refuse unsafe services, active updates and pending rollback before prompting. Confirm replacement through the controlling terminal outside locks and revalidate state after reacquiring them. Recheck the saved target under the workspace lock before dialing. Never silently enable a legacy `no_files: true` registration. Keep stopping, unregistering, local unpairing and remote revocation distinct.
- Workspace management lives exclusively at `/settings/workspaces`. Remove top-level terminal navigation and standalone pages. Reuse terminal and execution history inside workspace detail; leaving, switching, navigating back, or changing identity unmounts, disconnects, and clears screen state without stopping processes or replaying commands.
