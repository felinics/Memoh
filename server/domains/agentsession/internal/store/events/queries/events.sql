-- name: GetStatementTimestamp :one
SELECT statement_timestamp()::timestamptz;

-- Interleave inserts and conflict locks in the same order, even if GC
-- concurrently removes a key. A first publication inserts the occurrence
-- directly, without an intermediate pending row or a second index write.
-- name: EnsurePendingEvents :many
INSERT INTO public.pending_events (tenant_id, event_id, completion_seq, deadline, payload, occurred_at, created_at, updated_at)
SELECT
    sqlc.arg(tenant_id)::uuid, u.event_id,
    CASE WHEN u.event_id LIKE 'session:%:complete' THEN 0 END,
    CASE WHEN u.event_id NOT LIKE 'session:%:complete' THEN sqlc.narg(deadline)::timestamptz END,
    sqlc.narg(payload)::jsonb,
    CASE WHEN sqlc.narg(payload)::jsonb IS NOT NULL THEN sqlc.narg(now)::timestamptz END,
    COALESCE(sqlc.narg(now)::timestamptz, statement_timestamp()),
    COALESCE(sqlc.narg(now)::timestamptz, statement_timestamp())
FROM unnest(sqlc.arg(event_ids)::text[]) AS u(event_id)
ORDER BY u.event_id COLLATE "C"
ON CONFLICT (tenant_id, event_id) DO UPDATE SET updated_at = EXCLUDED.updated_at WHERE FALSE
RETURNING event_id;

-- name: LockPendingEventsByIDs :many
SELECT tenant_id, event_id, payload, occurred_at, deadline, completion_seq, completion_source_id,
       listeners, frozen_payloads, created_at, updated_at
FROM public.pending_events
WHERE tenant_id = sqlc.arg(tenant_id)
  AND event_id = ANY(sqlc.arg(event_ids)::text[])
ORDER BY event_id COLLATE "C"
FOR UPDATE;

-- name: GetPendingEvent :one
SELECT tenant_id, event_id, payload, occurred_at, deadline, completion_seq, completion_source_id,
       listeners, frozen_payloads, created_at, updated_at
FROM public.pending_events
WHERE tenant_id = sqlc.arg(tenant_id) AND event_id = sqlc.arg(event_id);

-- name: DeleteEmptyEventPlaceholders :exec
DELETE FROM public.pending_events
WHERE tenant_id = sqlc.arg(tenant_id) AND event_id = ANY(sqlc.arg(event_ids)::text[])
  AND occurred_at IS NULL AND (completion_seq IS NULL OR completion_seq = 0) AND listeners = '{}';

-- name: MarkEventOccurred :one
UPDATE public.pending_events
SET payload = sqlc.arg(payload)::jsonb,
    occurred_at = sqlc.arg(now)::timestamptz,
    deadline = sqlc.arg(deadline)::timestamptz,
    completion_seq = sqlc.narg(completion_seq),
    completion_source_id = sqlc.narg(completion_source_id),
    listeners = sqlc.arg(listeners),
    updated_at = sqlc.arg(now)
WHERE tenant_id = sqlc.arg(tenant_id) AND event_id = sqlc.arg(event_id)
RETURNING tenant_id, event_id, payload, occurred_at, deadline, completion_seq, completion_source_id,
          listeners, frozen_payloads, created_at, updated_at;

-- Reset advances the watermark; GC leaves it unchanged. Keep one copy of
-- the displaced result only when a listener still references its sequence.
-- name: RetireCompletions :execrows
UPDATE public.pending_events AS e
SET frozen_payloads = CASE WHEN e.payload IS NOT NULL AND EXISTS (
        SELECT 1 FROM jsonb_each(e.listeners) AS l
        WHERE l.value->>'completion_seq' = e.completion_seq::text
    ) THEN e.frozen_payloads || jsonb_build_object(e.completion_seq::text,
        jsonb_build_object('source_id', e.completion_source_id, 'payload', e.payload))
    ELSE e.frozen_payloads END,
    completion_seq = COALESCE(sqlc.narg(reset_seq)::bigint, e.completion_seq),
    payload = NULL, occurred_at = NULL, completion_source_id = NULL, deadline = NULL,
    updated_at = sqlc.arg(now)
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.event_id = ANY(sqlc.arg(event_ids)::text[])
  AND e.completion_seq IS NOT NULL;

-- Only locked events with changed listeners are written. A new ordinary
-- deadline starts or extends a pending wait. Only deletion can retire a pin.
-- name: SaveEventListeners :execrows
UPDATE public.pending_events AS e
SET listeners = changes.listeners,
    frozen_payloads = CASE WHEN changes.drop_seq IS NULL THEN e.frozen_payloads
                           ELSE e.frozen_payloads - changes.drop_seq END,
    deadline = COALESCE(changes.pending_deadline, e.deadline),
    payload = CASE WHEN changes.pending_deadline IS NULL THEN e.payload END,
    occurred_at = CASE WHEN changes.pending_deadline IS NULL THEN e.occurred_at END,
    updated_at = COALESCE(sqlc.narg(now)::timestamptz, statement_timestamp())
FROM jsonb_to_recordset(sqlc.arg(changes)::jsonb) AS changes(
    event_id text, listeners jsonb, pending_deadline timestamptz, drop_seq text
)
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.event_id = changes.event_id;

-- name: CountPendingEventListeners :one
SELECT count(*)::bigint AS pending_count
FROM public.pending_events AS e
CROSS JOIN LATERAL jsonb_object_keys(e.listeners) AS listener;

-- migrationlint:allow-unbounded-list bounded by caller-supplied parallel target key arrays
-- name: ListExistingEventListenersByTargets :many
WITH req AS (
    SELECT unnest(sqlc.arg(tenant_ids)::uuid[]) AS tenant_id,
           unnest(sqlc.arg(event_ids)::text[]) AS event_id,
           unnest(sqlc.arg(listener_keys)::text[]) AS listener_key,
           generate_subscripts(sqlc.arg(tenant_ids)::uuid[], 1) AS ord
)
SELECT req.ord::int AS ordinal
FROM req JOIN public.pending_events AS e ON e.tenant_id = req.tenant_id AND e.event_id = req.event_id
WHERE e.listeners ? req.listener_key;

-- name: ListAppliedCompletionWatermarksFirst :many
SELECT tenant_id, event_id, completion_seq::bigint AS applied_seq
FROM public.pending_events
WHERE completion_seq > 0
ORDER BY tenant_id, event_id
LIMIT sqlc.arg(page_limit);

-- name: ListAppliedCompletionWatermarksAfter :many
SELECT tenant_id, event_id, completion_seq::bigint AS applied_seq
FROM public.pending_events
WHERE completion_seq > 0
  AND (tenant_id, event_id) > (sqlc.arg(after_tenant_id)::uuid, sqlc.arg(after_event_id)::text)
ORDER BY tenant_id, event_id
LIMIT sqlc.arg(page_limit);

-- migrationlint:allow-unbounded-list bounded by caller-supplied parallel tenant/event batch arrays
-- name: ListCompletionWatermarksByTargets :many
WITH req AS (
    SELECT unnest(sqlc.arg(tenant_ids)::uuid[]) AS tenant_id,
           unnest(sqlc.arg(event_ids)::text[]) AS event_id
)
SELECT e.tenant_id, e.event_id, e.completion_seq
FROM req JOIN public.pending_events AS e ON e.tenant_id = req.tenant_id AND e.event_id = req.event_id
WHERE e.completion_seq IS NOT NULL;
