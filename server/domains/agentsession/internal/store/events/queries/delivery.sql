-- Seek inclusively on the event and exclusively within its listener set.
-- An exhausted event still contributes a position, so pages containing only
-- post-cutoff registrations can advance without an unbounded event scan.
-- name: ListEventListeners :many
SELECT e.tenant_id, e.event_id, e.created_at,
       COALESCE(l.k, '')::text AS listener_key, COALESCE(l.v, '{}')::jsonb AS entry
FROM (
    SELECT tenant_id, event_id, created_at, listeners
    FROM public.pending_events
    WHERE listeners <> '{}' AND created_at <= sqlc.arg(cutoff)::timestamptz
      AND (created_at, tenant_id, event_id) >= (
          sqlc.arg(after_created_at)::timestamptz, sqlc.arg(after_tenant_id)::uuid, sqlc.arg(after_event_id)::text
      )
    ORDER BY created_at, tenant_id, event_id
    LIMIT sqlc.arg(page_limit)
) AS e
LEFT JOIN LATERAL (
    SELECT k COLLATE "C" AS k, v
    FROM jsonb_each(e.listeners) AS item(k, v)
    WHERE (e.created_at, e.tenant_id, e.event_id, k COLLATE "C") > (
              sqlc.arg(after_created_at)::timestamptz, sqlc.arg(after_tenant_id)::uuid,
              sqlc.arg(after_event_id)::text, sqlc.arg(after_key)::text
          )
      AND (v->>'created_at')::timestamptz <= sqlc.arg(cutoff)::timestamptz
    ORDER BY k COLLATE "C"
    LIMIT sqlc.arg(page_limit)
) AS l ON true
ORDER BY e.created_at, e.tenant_id, e.event_id, l.k COLLATE "C"
LIMIT sqlc.arg(page_limit);

-- A listener's source is private to its tenant, including after reset or GC.
-- name: GetListenerCompletionSource :one
SELECT COALESCE(CASE WHEN e.completion_seq::text = e.listeners -> sqlc.arg(listener_key)::text ->> 'completion_seq'
                         THEN e.completion_source_id END,
                e.frozen_payloads -> (e.listeners -> sqlc.arg(listener_key)::text ->> 'completion_seq') ->> 'source_id', '')::text AS source_id
FROM public.pending_events AS e
WHERE e.tenant_id = sqlc.arg(tenant_id) AND e.event_id = sqlc.arg(event_id);

-- name: LockEventListeners :many
SELECT event_id, listeners, occurred_at, completion_seq
FROM public.pending_events
WHERE tenant_id = sqlc.arg(tenant_id) AND event_id = ANY(sqlc.arg(event_ids)::text[])
ORDER BY event_id COLLATE "C"
FOR UPDATE;

-- name: ListExpiredEventsFirst :many
SELECT tenant_id, event_id, deadline
FROM public.pending_events
WHERE deadline IS NOT NULL AND deadline <= sqlc.arg(now)
  AND (completion_seq IS NOT NULL OR listeners = '{}')
ORDER BY deadline, tenant_id, event_id
LIMIT sqlc.arg(page_limit);

-- name: ListExpiredEventsAfter :many
SELECT tenant_id, event_id, deadline
FROM public.pending_events
WHERE deadline IS NOT NULL AND deadline <= sqlc.arg(now)
  AND (deadline, tenant_id, event_id) > (
      sqlc.arg(after_deadline)::timestamptz, sqlc.arg(after_tenant_id)::uuid, sqlc.arg(after_event_id)::text
  )
  AND (completion_seq IS NOT NULL OR listeners = '{}')
ORDER BY deadline, tenant_id, event_id
LIMIT sqlc.arg(page_limit);

-- name: LockExpiredEventsByIDsForGC :many
SELECT event_id, completion_seq
FROM public.pending_events
WHERE tenant_id = sqlc.arg(tenant_id) AND event_id = ANY(sqlc.arg(event_ids)::text[])
  AND deadline <= sqlc.arg(now)
  AND (completion_seq IS NOT NULL OR listeners = '{}')
ORDER BY event_id COLLATE "C"
FOR UPDATE SKIP LOCKED;

-- name: DeleteExpiredNormalEventsByIDs :execrows
WITH doomed AS (
    SELECT src.tenant_id, src.event_id FROM public.pending_events AS src
    WHERE src.tenant_id = sqlc.arg(tenant_id) AND src.event_id = ANY(sqlc.arg(event_ids)::text[])
      AND src.completion_seq IS NULL AND src.listeners = '{}'
    ORDER BY src.event_id COLLATE "C"
    LIMIT cardinality(sqlc.arg(event_ids)::text[])
)
DELETE FROM public.pending_events AS e USING doomed AS d
WHERE e.tenant_id = d.tenant_id AND e.event_id = d.event_id;
