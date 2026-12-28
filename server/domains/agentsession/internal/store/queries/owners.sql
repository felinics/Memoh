-- name: SetConversationOwner :execrows
UPDATE public.agent_sessions
SET actor_id = sqlc.arg(owner_id)::uuid,
    conversation_id = sqlc.arg(conversation_id)::uuid
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND ((actor_id IS NULL AND conversation_id IS NULL)
       OR (actor_id = sqlc.arg(owner_id)::uuid AND conversation_id = sqlc.arg(conversation_id)::uuid));

-- name: ListOwnedConversationsFirst :many
SELECT id, turn_clock, turn_open, created_at, updated_at, actor_id, conversation_id, next_await_timeout_at
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id IS NOT NULL
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListOwnedConversationsOlder :many
SELECT id, turn_clock, turn_open, created_at, updated_at, actor_id, conversation_id, next_await_timeout_at
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id IS NOT NULL
  AND (updated_at, id) < (sqlc.arg(cursor_time)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListOwnedConversationsNewer :many
SELECT id, turn_clock, turn_open, created_at, updated_at, actor_id, conversation_id, next_await_timeout_at
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id IS NOT NULL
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
