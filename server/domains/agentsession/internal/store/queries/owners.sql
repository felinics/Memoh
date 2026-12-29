-- name: SetConversationOwner :execrows
UPDATE public.agent_sessions
SET actor_id = sqlc.arg(owner_id)::uuid,
    conversation_id = sqlc.arg(conversation_id)::uuid
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND ((actor_id IS NULL AND conversation_id IS NULL)
       OR (actor_id = sqlc.arg(owner_id)::uuid AND conversation_id = sqlc.arg(conversation_id)::uuid));

-- name: GetSessionOwner :one
SELECT actor_id
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

-- name: ListOwnedConversationsFirst :many
SELECT id, turn_clock, turn_open, created_at, updated_at, actor_id, conversation_id, next_await_timeout_at, title, archived_at
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id IS NOT NULL
  AND (sqlc.arg(include_archived)::bool OR archived_at IS NULL)
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListOwnedConversationsOlder :many
SELECT id, turn_clock, turn_open, created_at, updated_at, actor_id, conversation_id, next_await_timeout_at, title, archived_at
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id IS NOT NULL
  AND (sqlc.arg(include_archived)::bool OR archived_at IS NULL)
  AND (updated_at, id) < (sqlc.arg(cursor_time)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListOwnedConversationsNewer :many
SELECT id, turn_clock, turn_open, created_at, updated_at, actor_id, conversation_id, next_await_timeout_at, title, archived_at
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id IS NOT NULL
  AND (sqlc.arg(include_archived)::bool OR archived_at IS NULL)
  AND (updated_at, id) > (sqlc.arg(cursor_time)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY updated_at ASC, id ASC
LIMIT sqlc.arg(row_limit)::int;

-- name: GetConversationPreviews :many
SELECT s.id, COALESCE((
    SELECT left(CASE WHEN c.payload ->> 'type' = 'IndexEvent.Steer.Schedule'
        THEN c.payload ->> 'message'
        ELSE jsonb_path_query_first(c.payload, '$.parts[*] ? (@.type == "text").text') #>> '{}'
    END, 160)
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = s.tenant_id AND c.agent_session_id = s.id
      AND c.commit_type IN ('IndexEvent.Steer', 'IndexEvent.Steer.UserMessage', 'IndexEvent.Steer.Schedule')
      AND c.payload ->> 'type' IN ('IndexEvent.Steer.UserMessage', 'IndexEvent.Steer.Schedule')
    ORDER BY c.commit_index, c.part_index
    LIMIT 1
), '')::text AS preview
FROM public.agent_sessions AS s
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.actor_id = sqlc.arg(owner_id)::uuid
  AND s.conversation_id IS NOT NULL
  AND s.id = ANY(sqlc.arg(session_ids)::uuid[]);

-- name: SumConversationUsage :one
SELECT count(*)::bigint AS request_count,
       COALESCE(sum((payload ->> 'input_tokens')::bigint), 0)::bigint AS input_tokens,
       COALESCE(sum((payload ->> 'output_tokens')::bigint), 0)::bigint AS output_tokens,
       COALESCE(sum((payload ->> 'cached_tokens')::bigint), 0)::bigint AS cached_tokens,
       COALESCE(sum((payload ->> 'cache_creation_tokens')::bigint), 0)::bigint AS cache_creation_tokens,
       COALESCE(sum((payload ->> 'reasoning_tokens')::bigint), 0)::bigint AS reasoning_tokens,
       COALESCE(sum((payload ->> 'total_tokens')::bigint), 0)::bigint AS total_tokens
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_type = 'Log.ProviderRequest'
  AND commit_index > sqlc.arg(after_commit_index)
  AND commit_index <= sqlc.arg(up_to_commit_index);

-- name: RenameOwnedConversation :execrows
UPDATE public.agent_sessions
SET title = sqlc.arg(title)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id = sqlc.arg(conversation_id)::uuid;

-- name: SetConversationArchived :execrows
UPDATE public.agent_sessions
SET archived_at = sqlc.narg(archived_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id = sqlc.arg(conversation_id)::uuid;

-- name: DeleteIdleOwnedConversation :execrows
DELETE FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id = sqlc.arg(conversation_id)::uuid
  AND NOT turn_open;

-- name: GetOwnedConversationForFork :one
SELECT id, title, turn_open, turn_clock, revert_clock, ask_clock
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id = sqlc.arg(conversation_id)::uuid
FOR UPDATE;

-- name: CreateForkedSession :exec
INSERT INTO public.agent_sessions (
    id,
    tenant_id,
    revert_clock,
    turn_clock,
    turn_open,
    lease_token_hash,
    actor_id,
    conversation_id,
    title,
    ask_clock,
    commit_seq,
    created_at,
    updated_at
)
VALUES (
    sqlc.arg(id),
    sqlc.arg(tenant_id),
    0,
    1,
    false,
    '',
    sqlc.arg(owner_id)::uuid,
    sqlc.arg(conversation_id)::uuid,
    sqlc.arg(title)::text,
    sqlc.arg(ask_clock),
    sqlc.arg(commit_seq),
    sqlc.arg(now)::timestamptz,
    sqlc.arg(now)::timestamptz
);

-- name: CopyCommitsPrefixForFork :execrows
INSERT INTO public.agent_session_commits (
    id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
)
SELECT
    gen_random_uuid(), c.tenant_id, sqlc.arg(target_session_id)::uuid, c.commit_index, c.part_index, c.commit_type,
    CASE c.commit_type
        WHEN 'Snapshot.AskUser' THEN jsonb_set(c.payload, '{entries}', COALESCE((
            SELECT jsonb_agg(entry ORDER BY pos)
            FROM jsonb_array_elements(c.payload -> 'entries') WITH ORDINALITY AS e(entry, pos)
            WHERE jsonb_typeof(entry -> 'answer') = 'object'
        ), '[]'::jsonb))
        WHEN 'Continuation' THEN CASE
            WHEN c.payload ->> 'type' = 'Continuation.Invalid' THEN c.payload
            ELSE jsonb_build_object('type', 'Continuation.Invalid', 'reason', 'fork')
        END
        ELSE c.payload
    END,
    NULL,
    c.created_at
FROM public.agent_session_commits AS c
WHERE c.tenant_id = sqlc.arg(tenant_id)
  AND c.agent_session_id = sqlc.arg(source_session_id)::uuid
  AND c.commit_index >= 1
  AND c.commit_index <= sqlc.arg(target_commit_index)::bigint
ORDER BY c.commit_index ASC, c.part_index ASC;
-- name: GetSessionActor :one
SELECT actor_id
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

