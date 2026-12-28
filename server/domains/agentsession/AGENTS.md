# AgentSession

`agentsession.Module` owns tenant sessions and model access. Keep the existing `llm_requests` config key, `memoh.llmrequests.v1.LlmProviderService` and its permissions. Turn scheduling, device execution and event routing are outside the turn provider.

## Boundaries

- Define model access in `public/llmprovider` and customer commands and observations in `public/sessionoperator`. The latter uses the former's model types. Keep generated RPC, storage and turn implementation types out of both contracts.
- `internal/domain/` owns typed commit payloads and projects `AgentState` from the latest state group and pending snapshot. Use `encoding/json/v2` and `jsontext.Value` for history. Non-empty pending calls take precedence unless sealed by completion. Switch-only checkpoints are transparent. Keep projection independent of history length.
- `internal/service/harness/` separates the API operator from the worker runner. `internal/service/agentcore/` separates turn controls from single-provider operations. `internal/service/provider/` manages provider configuration. `internal/service/client/` resolves host targets before tenant records, validates model capabilities and meters requests. Keep host hooks in `spi/` and RPC conversions in `internal/transport/`.
- Services use the concrete `internal/store` directly. Only the store imports `sqlcgen` and `kernel/db/raw`. Keep query parameters, records and pagination there. Never use a credential-bearing `ProviderRecord` for a management read.
- `internal/wire/` selects the adapter by protocol, never by hostname or model. OpenAI Responses (`store: false`) and DeepSeek Responses (no storage fields) both replay local history. Only OpenAI replays encrypted reasoning; DeepSeek uses `reasoning_text`. Chat Completions requires a custom endpoint. Keep Messages separate. Use only Interactions for Gemini. ACP shares management only.

## Storage and ownership

`public.agent_sessions`, `public.agent_session_commits` and `public.llm_providers` use forced tenant RLS. Register exact table ownership in migrationlint. Do not claim the entire `agent_` or `llm_` namespace. No cross-domain foreign keys or updates to existing commits.

The watchdog discovers work only through the Redis recovery index. Claim a due entry before reading the session in its tenant scope. Verify the claim and lock the matching session before sealing a parked turn. Never enumerate open turns across tenants or write conversation history from the watchdog.

Check Redis ownership and cancellation immediately before each model call. Check pending controls before inference, including retries and replay. Do not persist transient dispatch state. After a worker crash, resume from the committed head. An upstream call can repeat if its response was never committed.

Redis coordinates leases, exact control acknowledgements and per-session recovery claims within a single hash slot. Preserve raw queue entries and acknowledge only a matching version, index and delivery. Separate client and system receipts by scope. Never move a control to the front to execute it.

Lock the session before checking ownership and advancing the turn clock. Read the head after locking in a separate statement. Check turn, revert and main-history fences at write time. Append a complete group with ordered parts. Settle exact persisted tool instances, preserving untouched fields and concurrent sibling results. Revert retains the initial settings, fences old writers and normalizes surviving continuations, calls and questions. Keep state and first-page index reads on a single snapshot; bracket multi-statement reads with revert checks.

`internal/jobs/` uses the isolated `agentcore_jobs` schema and `agentcore_wakeups` queue. With an events pool, run delivery reconciliation and GC on the separate maintenance queue in that schema, including during admission drain. Keep unfinished cursors on River jobs, not on listeners or replicas. Never register it on the shared platform worker; start it via `Module.StartWakeupWorker` in a dedicated agent-worker process or an explicitly opted-in `agent_worker` assembly, with `role_admin_rw` stripped from schema grants. Reject registration without a wakeup handler. Active turn wakeups, including running jobs, coalesce by tenant and session, not by reason. `Module` implements `app.DrainHook` (`OnDrain`) so graceful API shutdown releases open-ended observations through the container.

## Provider and history

Use `Module.Providers().ListModels` (`GetModelCatalog` over RPC) before opening a turn. Read one saved connection, never a credential, device or remote endpoint. Apply the same catalog to default model selection, probes and chat. Allow custom HTTP model IDs only when the catalog is absent. An empty catalog permits no models. A default is not a catalog entry.

Never auto-select the first entry. Offer only reasoning levels and service tiers supported by both the protocol and the selected model. Recheck the selected ID and capabilities against the effective target at dispatch; never silently switch an existing conversation.

`RefreshModelCatalog` is a separate management write. Discover only the saved tenant HTTP connection, outside the database transaction. Reject stale responses under the provider row lock and retain the last usable catalog on failure. ACP options come from the device, not HTTP discovery.

Keep `oneof protocol_config` and explicit authentication separate. Enabled API-key providers require a secret. Keyless HTTP requires a custom endpoint. OAuth is reserved. Use `kernel/crypto.Keyring` with the existing credential purpose and tenant/provider binding. Never return or log secrets. Keep ciphertext outside read-only role grants and route custom endpoints through the untrusted client policy.

Scope advanced provider fields to the selected protocol. Organization applies to OpenAI Responses and custom Chat Completions. Only Chat Completions can map `developer` to `system`. API version and beta headers belong to Messages. Only Gemini Interactions exposes `store`; preserve the distinction between unset and false. Keep automatic compaction and the summary model out of the form without resetting valid settings on edit.

Read `Snapshot.LlmSettings` at a fixed head and check it against the actual binding. Keep network and media resolution outside database transactions. Load the prefix lazily, reuse it within the turn and include it on each request. Only provisional deltas reach callbacks; execute tools from the committed pending snapshot.

Only the worker runner constructs a state machine with the owner's scoped store. `Module.Operator()` exposes admission and observation, not turn ownership. Merge changes against a fixed head. Select continuation, replay or handoff locally and append the effective settings, any history boundary and the lifecycle decision together. Prune only consumed tool exchanges. Resume interrupts ordinary calls but preserves waits; stop settles both.

Only Gemini Interactions supports HTTP continuation. Match the actual request origin, model, protocol and prefix before sending incremental input. Replay local history when continuation is unavailable. Never transfer private provider state across targets or retry after partial output.

Reject missing or duplicate tool call IDs within a new response. Never synthesize a `CallID` or substitute a local `InstanceID` for it. Settle results by persisted `InstanceID` even when the upstream reuses a short ID across turns. Preserve valid history, native call IDs, item order (`OutputIndex`), reasoning signatures and tool/result pairs on compatible replay.

Manual and automatic compaction use ordinary summary requests without tools, storage or a Continuation. Disabling automatic compaction must not block manual compaction. Preserve unanswered input and progress in order, retaining storage keys instead of resolved URLs. The request log bills the summarizer, not the model that produced the retained tail.
