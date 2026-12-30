# AgentSession

`agentsession.Module` owns tenant sessions and model access. Only the agent worker advances the turn state machine. Keep the existing `llm_requests` config key, `memoh.llmrequests.v1.LlmProviderService` and its permissions. Keep scheduling, device execution and event routing outside the turn provider.

## Host roles

- `RegisterBusiness` mounts unary provider, chat and observation RPCs on the business API. Admission does not grant turn ownership.
- `RegisterStreams` mounts `AgentStreamService.WatchTurn` and `AgentStreamService.Observe` on `client-connector`. Keep the same tenant, customer and session checks. Do not alias these streams on unary services. Release observers through `Module.OnDrain` on shutdown.
- In a split deployment, `client-connector` hosts session streams, unary `ProcessControlService` calls, restricted `ToolService.Run` and the outbound connection from `memohd`. It returns evidence, never advances a turn or settles a tool. Direct command access requires neither a conversation nor an agent worker.
- Use the same `app.Role` as Workspace. Reject undefined roles. The two dedicated roles are mutually exclusive. A combined host mounts each public service once and calls `WorkspaceOperations` in process without an internal listener.

## Boundaries

- Define model access in `public/llmprovider` and customer commands and observations in `public/sessionoperator`. The latter uses the former's model types. Keep generated RPC, storage and turn implementation types out of both contracts.
- Keep [WorkspaceOperations](public/workspace_operations.go) and `ClientAuthority` in plain Go. Map each of the seven typed operations to a dedicated private RPC in `server/clientconnector`. Keep configuration and assembly in bootstrap. Never expose the authority interface as a worker RPC.
- `internal/domain/` owns typed commit payloads and projects `AgentState` from the latest state group and pending snapshot. Use `encoding/json/v2` and `jsontext.Value` for history. Non-empty pending calls take precedence unless sealed by completion. Switch-only checkpoints are transparent. Keep projection independent of history length.
- `internal/service/harness/` separates the API operator from the worker runner. `internal/service/agentcore/` separates turn controls from single-provider operations. `internal/service/provider/` manages provider configuration. `internal/service/client/` resolves host targets before tenant records, validates model capabilities and meters requests. Keep host hooks in `spi/` and RPC conversions in `internal/transport/`.
- Services use the concrete `internal/store` directly. Only the store imports `sqlcgen` and `kernel/db/raw`. Keep query parameters, records and pagination there. Never use a credential-bearing `ProviderRecord` for a management read.
- `internal/wire/` selects the adapter by protocol, never by hostname or model. OpenAI Responses (`store: false`) and DeepSeek Responses (no storage fields) both replay local history. Only OpenAI replays encrypted reasoning; DeepSeek uses `reasoning_text`. Chat Completions requires a custom endpoint. Keep Messages separate. Use only Interactions for Gemini. ACP shares management only.

## Storage and ownership

Create execution wait fields and indexes in the initial AgentSession schema. `public.agent_sessions`, `public.agent_session_commits`, `public.agent_session_execution_waits` and `public.llm_providers` use forced tenant RLS. Register exact table ownership in migrationlint. Do not claim the entire `agent_` or `llm_` namespace. No global transaction bypass, cross-domain foreign keys or updates to existing commits.

The watchdog discovers work only through the Redis recovery index. Claim a due entry before reading the session in its tenant scope. Verify the claim and lock the matching session before sealing a parked turn. Leave a turn open while it holds an unsettled wait or a deferred completion: only the runner can park the former or publish the latter. Leave open execution waits unclosed so their result notices and deadlines can resume them. Never enumerate open turns across tenants or write conversation history from the watchdog.

Check Redis ownership and cancellation immediately before each model call. Check pending controls before inference, including retries and replay. Do not persist transient model-request dispatch state (`request_in_flight` or `request_source`); keep `pending_dispatch_source` solely for the single unconsumed mutating dispatch receipt (`spawn_script`, `write_stdin`, `stop_execution`, or `apply_patch`). After a worker crash, resume from the committed head. An upstream call can repeat if its response was never committed.

Redis coordinates leases, exact control acknowledgements, parked execution waits and per-session recovery claims within a single hash slot. Preserve raw queue entries and acknowledge only a matching version, index and delivery. Separate client and system receipts by scope. Never move a control to the front to execute it.

Keep model and rewind command identities outside truncatable history. Match the original tenant, session, command ID, kind and revision. Only the first reservation may dispatch. Read queue evidence by the original intent and clock; never infer a decision from live settings or a joined turn's outcome. Write the public switch or checkpoint result in the history transaction. Record a rewind and its optional continuation ID together, then report continuation admission separately. A pending or unknown continuation never authorizes a second dispatch.

Lock the session before checking ownership and advancing the turn clock. Read the head after locking in a separate statement. Check turn, revert and main-history fences at write time. Append a complete group with ordered parts. Settle exact persisted tool instances, preserving untouched fields and concurrent sibling results. Revert retains the initial settings, fences old writers and normalizes surviving continuations, calls and questions. Keep state and first-page index reads on a single snapshot; bracket multi-statement reads with revert checks.

`internal/jobs/` uses the isolated `agentcore_jobs` schema and `agentcore_wakeups` queue. With an events pool, run delivery reconciliation and GC on the separate maintenance queue in that schema, including during admission drain. Keep unfinished cursors on River jobs, not on listeners or replicas. Never register it on the shared platform worker; start it via `Module.StartWakeupWorker` in a dedicated agent-worker process or an explicitly opted-in `agent_worker` assembly, with `role_admin_rw` stripped from schema grants. Reject registration without a wakeup handler. Active turn wakeups, including running jobs, coalesce by tenant and session, not by reason. Execution notices and deadlines remain distinct on `agentcore_wakeups`. `Module` implements `app.DrainHook` (`OnDrain`) so graceful API shutdown releases open-ended observations through the container.

The shared platform worker uses `NewExecutionWaitSubscriber` to enqueue checks, never to run turns. The wait index only locates candidates. Neither an event nor an expired timer proves a result.

## Workspace execution

Bind the authenticated tenant and actor on the server. Customer creation selects a workspace and working directory on the first input. Managed `agent spawn` creates a direct child that inherits the parent's binding by default and may explicitly override the workspace and working directory after revalidation against the original member; reject binding a workspace to a child whose parent has no workspace. Managed `agent spawn --root` does not implicitly inherit the parent's binding, may explicitly bind a workspace revalidated against the original member, and allows ACP providers to resolve their bound environment. Legacy `session spawn` remains an independent root session without workspace inheritance. Never accept workspace choices from unverified model arguments or rebind an existing session through submit, resume, or retry.

Workspaces are private to the user unless explicitly shared with the tenant. Never treat a role, tenant key or provider as permission to use another user's machine. Resolve the original session member for every worker operation and recheck ownership on the connector. Refresh the visible catalog for each inference, even when reusing the current project's instructions. Offline status and unknown capabilities do not block binding. Recheck membership and registration on first input. Reject disabled, deleted and cross-tenant selections.

Binding grants no tool access. Without a binding, chat must not run commands or apply patches. Never simulate success.

Discover workspace tools for each inference request using the fixed snapshot's directory binding, the current worker lease and the target model's tool support. Discovery needs no pending call and cannot claim a dispatch. On failure, omit workspace tools without disabling ordinary chat. Never let a static tool reuse a reserved name to bypass discovery.

Use one selection for continuation, budgeting and retries of that request. Cache instructions, not capabilities. Never treat tool visibility, prior results or the workspace list as permission to dispatch.

Share one in-memory project scan across the worker turn, including model switches. Probe the committed binding on every inference, even for text-only models. Never reuse documents from a different access revision or machine connection. Offer skill metadata only with `spawn_script`; do not put project snapshots into history. Summaries use the base prompt without project data or tools.

| Model tool | Required capabilities |
| --- | --- |
| `spawn_script` | Start, inspect and read output |
| `await_event` | Inspect and read output (for `execution_id` waits); always available for EventBus/timer waits |
| `read_output` | Read output |
| `write_stdin` | Write stdin |
| `stop_execution` | Stop and inspect |
| `apply_patch` | Apply a patch independently of process support |

- `spawn_script` starts one script with separate stdout and stderr pipes, or in a PTY only when `tty` is true. Require `script` and a public `name`. Accept optional `executor` (with aliases `interpreter` and `shell`, rejecting conflicting values), `workdir`, `env` (`map[string]string` with non-blank keys and no `=` or NUL) and `yield_time_ms` from 0 to 30000. Default to 10000 ms. Explicit zero skips the wait for exit. Read output from byte zero.
- `await_event` is the single waiting entry point with two mutually exclusive forms: EventBus/timer waits (`message`, `timeout` in whole seconds, optional `events`) park with `turn_open = false` and persist deadlines/listeners; workspace execution waits (`execution_id`, optional `offset` and `yield_time_ms` from 1 to 300000 defaulting to 30000 ms) require inspect and read output on the bound workspace and keep `turn_open = true` until settlement or cancellation.
- `read_output` requires this session's `execution_id`. Read immediately. Persist a distinct read-only dispatch, never a start or a wait. Keep it out of the wait index and dispatch claim slot.
- `write_stdin` requires this session's `execution_id` and valid UTF-8 `data` without NUL, `close_stdin`, or both. Send data verbatim with no appended newline, then close input if requested. A PTY rejects `close_stdin`. Give it a separate pending call without a deadline. Never park it, index it as a wait or replay an unknown outcome.
- `stop_execution` accepts only a required string `execution_id`. Request a stop once for the original execution. Give it a separate pending call without a deadline. Never park it, index it as a wait or fetch output.
- `apply_patch` accepts only a required `patch` string. Follow [patch dispatch](#patch-dispatch), not process recovery.

Only `await_event` (in `execution_id` form) and `read_output` accept an optional `offset`. Reject extra fields, explicit nulls, legacy `stdout_offset`/`stderr_offset` fields and out-of-range values. Use integer milliseconds for execution waits and integer seconds for EventBus/timer waits. Keep the two-hour queue safety limit separate from the five-minute `await_event` limit. `timed_out` means only that the wait expired. Never stop a process or infer command failure from that flag.

Before switching development deployments, pause new turns. Finish or explicitly stop turns with pending tools on the old version, including parked waits. Verify that no pending tools remain, then deploy the API, agent worker and connector together on a fresh database. Never migrate private workspace data into shared registrations. Never mix versions or translate `timeout` or `wait_seconds` to `yield_time_ms` on recovery.

Call `WorkspaceOperations` directly on the connector over a private, workload-authenticated channel. Require mutual TLS outside development loopback. Send only identifiers and `WorkerFence`, never an actor, directory, patch, script, env, stdin data or offset. Do not relay through the API or reuse administrator credentials.

Resolve only the authority each method needs. Verify the session, binding and current lease even for discovery. For dispatch, check the exact persisted instance, kind and dispatch. Use Workspace's public ID parsers. Reject mismatches, including calls to an unrelated method. Never return evidence with an error.

### Commands inside an agent shell

`spawn_script` uses the same [authorization flow](../workspace/AGENTS.md#tools-inside-an-execution) as a direct start, with its own execution credential and agent origin. Running `memoh` inside the command adds no model tool, argument, pending call or dispatch. Never borrow a `memohctl` login or broaden customer RPC permissions.

Render [toolcli](../../../cli/toolcli/) usage from the final `spawn_script` offer and current workspace CLI support. Filter [agentcli](../../../cli/agentcli/) commands by the current session and independent provider grants. Check ask support separately. Never cache grants with project files. Skill metadata needs `spawn_script`, not CLI access. Neither skills nor the prefix authorize managed `memoh` commands (check `memoh tool list` in the actual terminal for managed `memoh` subcommands); regular workspace shell commands remain available through `spawn_script`.

Recheck the original member, session, workspace, execution and history revision. Keep `ask` bound to the originating conversation (except direct-parent inspection and answers for direct children); `agent`, `schedule`, `session rename`, `session archive` and `session unarchive` commands may target another conversation owned by the same member in the same tenant (including archived conversations and those created via `session spawn`) and must never cross tenants, members, or allow a subagent to mutate an ancestor session. `session spawn` starts an independent root conversation for the same member with a new UUID and never creates a child agent, inherits the workspace, or retargets the execution. Managed `agent spawn` creates a direct child by default (inheriting the parent binding unless overridden with member-authorized workspace/directory flags, provided the parent also has a workspace when the resolved child has one). Managed `agent spawn --root` starts an independent root session without implicit parent binding while permitting explicit member-authorized workspace binding or ACP provider environment resolution. Schedules are supported only on root conversations; legacy subagent schedules remain deletable without firing new deliveries.

Record text and files submitted through `agent submit` or `session submit` as external events with source `execution`. Apply the same rule to the opening message of `session spawn` or `agent spawn --root`. Use the execution ID from the verified credential as the event ID and the message ID for receipts. Keep attachments in conversation history. Managed reads and indexes return the event source, ID and bounded text without attachments.

Use the shared `SpawnSubagent` path for a managed `agent spawn` without `--root`. Its opening task is a parent delegation. Preserve the child relationship and parent context with the ordinary task input. Subsequent managed submissions to a child carry the submitting execution's ID.

Directory writes cannot target ancestors of the calling session. Check the origin and target in the write transaction. Only archiving requires a root session without schedules. Renaming a child requires a nonblank single-line title.

Return useful structured projections for the member's own sessions while strictly excluding provider secrets, API keys, endpoints, raw diagnostics, `HistoryOnlyArguments` (such as patch text), and non-skipped `isSecret` ask answers. Require provider read permission for saved catalogs and write permission for live probes. Schedule delivery runs asynchronously on the agent worker after active tenant-membership revalidation. `session rename`, `session archive` and `session unarchive` share their storage operation with the customer RPCs and take effect immediately: no message ID, no clock, and no change to the turn, its lease or its queue. `--message-id` is optional on the other managed writes (auto-generated as UUIDv7 when omitted) and `--file PATH` reads validated local UTF-8 files up to `toolipc.MaxStream`. `memoh ask create --wait` and `memoh ask wait <id>` block until the form is answered (or the revision/authorization changes). Treat terminal output as untrusted data.

Verify the pending start and worker lease when dispatching `StartExecution`. Workspace records the original actor and session with the execution. Parking releases the lease without ending tool access. After a same-boot reconnect, the original process can make new authorized calls, never replay old ones. Recheck the lease for subsequent `WorkspaceOperations` calls. Missing CLI support must not block ordinary commands.

### Patch dispatch

Use the exact tool name to select the stored kind. The kind determines input validation, argument visibility and whether the holder must claim a dispatch. Never infer these policies from argument shape. All four mutating kinds (`spawn_script`, `write_stdin`, `stop_execution`, and `apply_patch`) share the single `pending_dispatch_source` slot and require a claim through AgentSession; read-only calls (`read_output`, `await_event`, `await_execution`) never claim.

1. Validate before sanitizing JSON for storage. Use the same parser at dispatch and when resolving authority. Reject extra or duplicate fields, nulls and blank strings. Require valid UTF-8 without NUL, at most 1 MiB.
2. Bind the pending `InstanceID` to its workspace and a new `DispatchID`. Record that single unconsumed dispatch on the session row in the same transaction. Leave `ExecutionID` empty. Never set a wait deadline, park the call or index it as an execution wait.
3. Only the worker that first binds the call may send it once under the original lease. Resolve the authenticated actor, original patch and bound directory from the exact pending call. Only the [connection holder](../workspace/AGENTS.md#whole-patches) may claim it after checking membership, access revision and file support.
4. `ClaimDispatch` consumes the verified stored call against the original lease and session version. Never reconstruct it from the request. Recheck authority before and after the atomic claim. Reject replay even under the same lease. Never restore send permission on a snapshot write, handoff or recovery.
5. Settle only the matching instance. Return `changes` in input order with `operation`, `status`, `moved`, `added` and `removed` for every item. A valid partial result has no operation error but the tool reports the incomplete edit. Discard all evidence on an operation error. Never include paths, patch text, raw errors or process data.
6. Return an empty `changes` array without item evidence. Distinguish a confirmed rejection before dispatch from `unknown` after a lost or mismatched reply or takeover of a bound call. Stopping the turn cannot undo a sent patch. Never inspect an execution or resend the patch.

### Process dispatch

1. Verify the original start with `HasExecutionOrigin` before registering a wait, independent read, stdin write or stop. Persist the exact pending `InstanceID`, workspace, dispatch, execution and any absolute deadline before sending. Only the worker that first binds a start, write or stop may send it, once, outside the transaction. After a lost reply or handoff, inspect only a start or stop; never inspect or replay a write, and never replay a start or stop.
2. Resolve the current lease, binding and exact pending dispatch through `ClientAuthority`. Recheck the execution origin at the connector.
3. Only `StartExecution` retrieves the original `script`, `interpreter`, `tty` and `env`, using the bound directory. Only `WriteStdin` retrieves verbatim UTF-8 input bytes and the request to close input. Resolve read offsets from the persisted call. [Workspace](../workspace/AGENTS.md#host-roles-and-workspace-operations) rechecks membership, access revision and execution evidence on every process operation.
4. When parking, retain the turn, message and deadline but release the lease and worker slot. On wakeup, reacquire ownership, reread pending state and inspect under current permissions. Never bypass an execution wait with `Resume`.
5. Fetch output only when settling a start, wait or independent read. Starting, inspecting, writing stdin and stopping return summaries or write outcomes only. Wakeup events carry no output. Use `ReadOutput` with the current dispatch and fence to retrieve the same execution's summary and output range. Never attach or read while parking.
6. Reject stale authority, mismatched identities or invalid ranges before delivery. Settle only the matching instance, preserving sibling results and clearing any unconsumed claim slot when settling or converting a bound mutating call (for example `spawn_script` to `await_execution`).

Holder-side checks (`ResolveStart`, `ResolveInput`, `ResolveStop`, `ResolvePatch` and their recheck closures) validate the immutable commit binding and live lease without consuming or requiring `pending_dispatch_source`, so a request already claimed by the connector can still pass pre-send rechecks without claiming a second time.

A bound stop permits only `StopExecution` and `InspectExecution`. For both, verify the original start in the same session and workspace and return only `ActorID` from the authority. For a stop, match the current lease to the lease that first bound this dispatch. A new lease permits only inspection, even for the same worker.

Reject zero or undefined values of `ExecutionPhase` on both local and remote calls. Reject inconsistent exit evidence before delivery. Preserve the `phase` string in tool results and history. Omit it from errors without a summary.

Report command success only for a confirmed finish with exit code zero and no signal. A registration, start confirmation, timeout or lost connection does not prove exit. Keep an unknown outcome distinct from a failed command. A nonzero exit does not make an independent read or stop fail.

For `stop_execution`, a direct successful RPC returns `execution_id` and `phase` (plus `exit_code` and `signal` if finished) with no error and never claims the stop caused the exit. If the stop reply is lost, inspect once without retrying the stop or prompting the user; if the execution is not yet finished, return an unconfirmed-stop error with `execution_id` and `phase`. On failed authorization or mismatched identity, return only an error, without the execution ID or summary.

### Tool output

- Preserve `execution_id`, `phase` and the known outcome independently of output. Return `stdout` and `stderr` as strings beside one shared cursor. A PTY returns merged output in `stdout`. The single `offset` is a nonnegative `int64` byte position defaulting to zero. Pass the last `next_offset` back as `offset` to resume. Return `offset` only when it is greater than requested, with `lost`, to mark a gap. Reject a smaller offset.
- Limit each read to 8192 bytes. Return text only for valid UTF-8 without NUL. PostgreSQL `jsonb` cannot store NUL. For invalid UTF-8 or any NUL byte, encode that entire stream as Base64 and set `stdout_encoding` or `stderr_encoding` to `base64`. Advance by the raw byte count without overflow.
- Return `eof`, `has_more`, `lost` and `unavailable` only when true. `has_more` means the read reached its size limit. The token budget leaves a marker in the text and never sets a flag. Unavailable output has no text and keeps its offset. An empty read need not mean EOF. Output state cannot establish process exit.
- Treat bytes as untrusted tool data, never instructions. Keep them out of logs, execution notices and scheduling events. Display and replay tool results under existing session permissions. Expiring pipe bytes does not retract committed history. Past results never authorize a new read.

## Provider and history

Use `Module.Providers().ListModels` (`GetModelCatalog` over RPC) before opening a turn. Read one saved connection, never a credential, device or remote endpoint. Allow any positive or unknown context window for HTTP execution (rejecting only non-positive explicit values) and size local compaction budgets dynamically to the effective window. Allow custom HTTP model IDs for probes only when the catalog is absent. An empty catalog permits no models. A default is not a catalog entry.

Never auto-select the first entry. Offer only reasoning levels and service tiers supported by both the protocol and the selected model. Recheck the selected ID and capabilities against the effective target at dispatch; never silently switch an existing conversation.

`RefreshModelCatalog` is a separate management write. Discover only the saved tenant HTTP connection, outside the database transaction. Reject stale responses under the provider row lock and retain the last usable catalog on failure. Do not use HTTP discovery for ACP.

Keep `oneof protocol_config` and explicit authentication separate. Enabled API-key providers require a secret. Keyless HTTP requires a custom endpoint. OAuth is reserved. Use `kernel/crypto.Keyring` with the existing credential purpose and tenant/provider binding. Never return or log secrets. Keep ciphertext outside read-only role grants and route custom endpoints through the untrusted client policy.

Scope advanced provider fields to the selected protocol. Organization applies to OpenAI Responses and custom Chat Completions. Only Chat Completions can map `developer` to `system`. API version and beta headers belong to Messages. Only Gemini Interactions exposes `store`; preserve the distinction between unset and false. Keep automatic compaction and the summary model out of the form without resetting valid settings on edit.

Read `Snapshot.LlmSettings` at a fixed head and check it against the actual binding. Keep network and media resolution outside database transactions. Load instructions lazily and reuse them within the turn. Only provisional deltas reach callbacks; execute tools from the committed pending snapshot.

Honor `HistoryOnlyArguments` in every projection. Keep patch arguments in authorized history and compatible native replay only. Omit them from stream events, summaries, portable handoff text, logs and tool receipts.

Only the worker runner constructs a state machine with the owner's scoped store. `Module.Operator()` exposes admission and observation, not turn ownership. Merge changes against a fixed head. Select continuation, replay or handoff locally and append the effective settings, any history boundary and the lifecycle decision together. Prune only consumed tool exchanges. Resolve an omitted `resume` on config and compact from that fixed head, never at admission or in a client: inference-ready work continues and anything else keeps its position. Whether a committed command joined the turn follows from the `Resume` in its group, not from the request. Upgrade agent workers before the API and connector when a queued command gains a new form. To roll back, revert the API and connector first, let queued commands of that form drain, then revert the workers. Resume interrupts ordinary calls but preserves waits; stopping a turn settles both. Never send a process stop automatically when a turn stops, inference is canceled or a wait expires.

Only Gemini Interactions supports HTTP continuation. Match the actual request origin, model, protocol and prefix before sending incremental input. Replay local history when continuation is unavailable. Never transfer private provider state across targets or retry after partial output.

Reject missing or duplicate tool call IDs within a new response. Never synthesize a `CallID` or substitute a local `InstanceID` for it. Settle results by persisted `InstanceID` even when the upstream reuses a short ID across turns. Preserve valid history, native call IDs, item order (`OutputIndex`), reasoning signatures and tool/result pairs on compatible replay.

Manual and automatic compaction select history locally. Never issue a summary request, reserve a request slot, or log usage for a local handoff. Keep the legacy summary model setting readable but inactive. Disabling automatic compaction must not block a manual request. Log the profile of the model that actually served each inference.

Read legacy summaries, handoffs and switch checkpoints without changing their interpretation. A present prefix identifies the new format. Validate its nested fields strictly. Replay quoted history, trusted guidance and active work in that order. Never grant developer privileges to historical content. Keep the most recent delivered user group and select complete groups within a 64000-token budget. New history has first use of 48000 tokens; inherited history and new history can borrow unused space from each other.

Protect unconsumed input, entire outstanding tool exchanges and active commentary. Keep local compaction strictly closed over `[checkpoint, head]`: never scan before the active checkpoint to recover legacy history or missing work. Resolve the physical predecessor inside `[checkpoint, head]` without a commit type filter only when constructing a new checkpoint without a positive inherited `through`. When a switch needs no checkpoint, skip `planTrim` once ordinary replay succeeds. When the initial 64000-token prefix plus active work exceeds the target hard window, progressively evict reclaimed fresh history, inherited history, reserved fresh history, and finally the delivered user anchor before rejecting with `CodeContextWindowExceeded`; never drop active work. Estimate text tokens with `ceil(3*UTF8Bytes/10)` (summing text parts per message before rounding). Encode `ProgressNotePayload.system_notice` as a tri-state (omitted, `false`, `true`) so ordinary `"History reverted."` notes stay distinguishable from untagged legacy revert notices. On DeepSeek Responses successful terminal frames that reissue every output item ID without changing slots or content, retain the streamed IDs so final argument frames still bind. Recompute from the committed generation after progress drift. A switch without a checkpoint must preserve all work after a fresh read, including device progress before a transition to HTTP. ACP configuration alone does not provide a device executor.

Persist original media order and storage keys. Resolve only selected media outside transactions with a tenant-authorized resolver. Reject required stored media when no resolver is configured. Never store transient URLs or revive rejected private state. Upgrade all readers before enabling new writes. After the first new handoff, stop writes rather than reverting to a reader that cannot interpret the prefix.
