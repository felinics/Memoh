-- name: InsertSubagentStart :execrows
INSERT INTO public.agent_session_subagent_starts (
    tenant_id,
    parent_session_id,
    request_id,
    child_session_id,
    child_conversation_id,
    intent_digest,
    opening_text,
    state,
    created_at
)
VALUES (
    sqlc.arg(tenant_id),
    sqlc.arg(parent_session_id)::uuid,
    sqlc.arg(request_id)::uuid,
    sqlc.arg(child_session_id)::uuid,
    sqlc.arg(child_conversation_id)::uuid,
    sqlc.arg(intent_digest)::bytea,
    sqlc.arg(opening_text)::text,
    'pending',
    sqlc.arg(now)::timestamptz
)
ON CONFLICT (tenant_id, parent_session_id, request_id) DO NOTHING;

-- name: GetSubagentStartByRequest :one
SELECT
    tenant_id,
    parent_session_id,
    request_id,
    child_session_id,
    child_conversation_id,
    intent_digest,
    opening_text,
    state,
    failure_code,
    created_at,
    settled_at
FROM public.agent_session_subagent_starts
WHERE tenant_id = sqlc.arg(tenant_id)
  AND parent_session_id = sqlc.arg(parent_session_id)::uuid
  AND request_id = sqlc.arg(request_id)::uuid;

-- name: GetSubagentStartByChild :one
SELECT
    tenant_id,
    parent_session_id,
    request_id,
    child_session_id,
    child_conversation_id,
    intent_digest,
    opening_text,
    state,
    failure_code,
    created_at,
    settled_at
FROM public.agent_session_subagent_starts
WHERE tenant_id = sqlc.arg(tenant_id)
  AND child_session_id = sqlc.arg(child_session_id)::uuid;

-- name: GetSubagentStartByChildForUpdate :one
SELECT
    tenant_id,
    parent_session_id,
    request_id,
    child_session_id,
    child_conversation_id,
    intent_digest,
    opening_text,
    state,
    failure_code,
    created_at,
    settled_at
FROM public.agent_session_subagent_starts
WHERE tenant_id = sqlc.arg(tenant_id)
  AND child_session_id = sqlc.arg(child_session_id)::uuid
FOR UPDATE;

-- name: SettleSubagentStartStarted :execrows
UPDATE public.agent_session_subagent_starts
SET state = 'started',
    opening_text = NULL,
    failure_code = NULL,
    settled_at = sqlc.arg(settled_at)::timestamptz
WHERE tenant_id = sqlc.arg(tenant_id)
  AND child_session_id = sqlc.arg(child_session_id)::uuid
  AND request_id = sqlc.arg(request_id)::uuid
  AND state = 'pending';

-- name: SettleSubagentStartFailed :execrows
UPDATE public.agent_session_subagent_starts
SET state = 'failed',
    opening_text = NULL,
    failure_code = sqlc.arg(failure_code)::text,
    settled_at = sqlc.arg(settled_at)::timestamptz
WHERE tenant_id = sqlc.arg(tenant_id)
  AND child_session_id = sqlc.arg(child_session_id)::uuid
  AND state = 'pending';
