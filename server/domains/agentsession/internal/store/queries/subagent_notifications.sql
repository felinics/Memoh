-- name: InsertSubagentNotification :execrows
INSERT INTO public.agent_session_subagent_notifications (
    tenant_id,
    parent_session_id,
    child_session_id,
    source_event_id,
    kind,
    payload,
    created_at
)
VALUES (
    sqlc.arg(tenant_id),
    sqlc.arg(parent_session_id)::uuid,
    sqlc.arg(child_session_id)::uuid,
    sqlc.arg(source_event_id)::text,
    sqlc.arg(kind)::text,
    sqlc.arg(payload)::jsonb,
    sqlc.arg(now)::timestamptz
)
ON CONFLICT (tenant_id, parent_session_id, source_event_id) DO NOTHING;

-- name: GetSubagentNotification :one
SELECT
    tenant_id,
    parent_session_id,
    child_session_id,
    source_event_id,
    kind,
    payload,
    created_at
FROM public.agent_session_subagent_notifications
WHERE tenant_id = sqlc.arg(tenant_id)
  AND parent_session_id = sqlc.arg(parent_session_id)::uuid
  AND source_event_id = sqlc.arg(source_event_id)::text;

-- name: DeleteSubagentNotification :execrows
DELETE FROM public.agent_session_subagent_notifications
WHERE tenant_id = sqlc.arg(tenant_id)
  AND parent_session_id = sqlc.arg(parent_session_id)::uuid
  AND source_event_id = sqlc.arg(source_event_id)::text;

-- name: ListPendingSubagentNotificationsFirst :many
SELECT
    tenant_id,
    parent_session_id,
    child_session_id,
    source_event_id,
    kind,
    created_at
FROM public.agent_session_subagent_notifications
WHERE created_at <= sqlc.arg(cutoff)::timestamptz
ORDER BY created_at ASC, tenant_id ASC, parent_session_id ASC, source_event_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListPendingSubagentNotificationsAfter :many
SELECT
    tenant_id,
    parent_session_id,
    child_session_id,
    source_event_id,
    kind,
    created_at
FROM public.agent_session_subagent_notifications
WHERE created_at <= sqlc.arg(cutoff)::timestamptz
  AND (created_at, tenant_id, parent_session_id, source_event_id) > (
      sqlc.arg(after_created_at)::timestamptz,
      sqlc.arg(after_tenant_id)::uuid,
      sqlc.arg(after_parent_session_id)::uuid,
      sqlc.arg(after_source_event_id)::text
  )
ORDER BY created_at ASC, tenant_id ASC, parent_session_id ASC, source_event_id ASC
LIMIT sqlc.arg(page_limit);

-- name: HasPendingSubagentNotifications :one
SELECT EXISTS (
    SELECT 1
    FROM public.agent_session_subagent_notifications
) AS has_pending;
