-- name: InsertDynamicEventIntent :execrows
INSERT INTO public.agent_session_dynamic_event_intents (
    tenant_id,
    event_id,
    event_kind,
    owner_session_id,
    notify_owner,
    event_published,
    workspace_id,
    execution_id,
    payload,
    created_at,
    updated_at
)
VALUES (
    sqlc.arg(tenant_id),
    sqlc.arg(event_id),
    sqlc.arg(event_kind),
    sqlc.narg(owner_session_id),
    sqlc.arg(notify_owner),
    sqlc.arg(event_published),
    sqlc.narg(workspace_id),
    sqlc.narg(execution_id),
    sqlc.arg(payload)::jsonb,
    sqlc.arg(now),
    sqlc.arg(now)
)
ON CONFLICT (tenant_id, event_id) DO NOTHING;

-- name: GetDynamicEventIntent :one
SELECT
    tenant_id,
    event_id,
    event_kind,
    owner_session_id,
    notify_owner,
    event_published,
    workspace_id,
    execution_id,
    payload,
    created_at,
    updated_at
FROM public.agent_session_dynamic_event_intents
WHERE tenant_id = sqlc.arg(tenant_id)
  AND event_id = sqlc.arg(event_id);

-- name: MarkDynamicEventIntentPublished :execrows
UPDATE public.agent_session_dynamic_event_intents
SET event_published = TRUE,
    updated_at = sqlc.arg(now)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND event_id = sqlc.arg(event_id)
  AND NOT event_published;

-- name: ClearDynamicEventIntentOwnerNotify :execrows
UPDATE public.agent_session_dynamic_event_intents
SET notify_owner = FALSE,
    updated_at = sqlc.arg(now)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND event_id = sqlc.arg(event_id)
  AND notify_owner;

-- name: DeleteSettledDynamicEventIntent :execrows
DELETE FROM public.agent_session_dynamic_event_intents
WHERE tenant_id = sqlc.arg(tenant_id)
  AND event_id = sqlc.arg(event_id)
  AND NOT notify_owner
  AND (event_published OR NOT sqlc.arg(require_event_publish)::boolean);

-- name: DeleteDynamicEventIntent :execrows
DELETE FROM public.agent_session_dynamic_event_intents
WHERE tenant_id = sqlc.arg(tenant_id)
  AND event_id = sqlc.arg(event_id);

-- name: ListPendingDynamicEventIntentsFirst :many
SELECT
    tenant_id,
    event_id,
    event_kind,
    owner_session_id,
    notify_owner,
    event_published,
    created_at
FROM public.agent_session_dynamic_event_intents
WHERE created_at <= sqlc.arg(cutoff)::timestamptz
ORDER BY created_at ASC, tenant_id ASC, event_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListPendingDynamicEventIntentsAfter :many
SELECT
    tenant_id,
    event_id,
    event_kind,
    owner_session_id,
    notify_owner,
    event_published,
    created_at
FROM public.agent_session_dynamic_event_intents
WHERE created_at <= sqlc.arg(cutoff)::timestamptz
  AND (created_at, tenant_id, event_id) > (
      sqlc.arg(after_created_at)::timestamptz,
      sqlc.arg(after_tenant_id)::uuid,
      sqlc.arg(after_event_id)::text
  )
ORDER BY created_at ASC, tenant_id ASC, event_id ASC
LIMIT sqlc.arg(page_limit);

-- name: CountPendingDynamicEventIntents :one
SELECT COUNT(*)::bigint AS pending_count
FROM public.agent_session_dynamic_event_intents;
