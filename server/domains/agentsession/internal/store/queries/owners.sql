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
SELECT
    s.id,
    s.turn_clock,
    s.turn_open,
    s.created_at,
    s.updated_at,
    s.actor_id,
    s.conversation_id,
    s.next_await_timeout_at,
    s.title,
    s.archived_at,
    s.session_type,
    p.conversation_id AS parent_conversation_id,
    r.conversation_id AS root_conversation_id
FROM public.agent_sessions AS s
LEFT JOIN public.agent_sessions AS p
  ON p.tenant_id = s.tenant_id AND p.id = s.parent_session_id
LEFT JOIN public.agent_sessions AS r
  ON r.tenant_id = s.tenant_id AND r.id = s.root_session_id
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.actor_id = sqlc.arg(owner_id)::uuid
  AND s.conversation_id IS NOT NULL
  AND (sqlc.arg(include_archived)::bool OR s.archived_at IS NULL)
  AND (
      (sqlc.narg(parent_session_id)::uuid IS NULL AND s.parent_session_id IS NULL)
      OR (sqlc.narg(parent_session_id)::uuid IS NOT NULL AND s.parent_session_id = sqlc.narg(parent_session_id)::uuid)
  )
ORDER BY s.updated_at DESC, s.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListOwnedConversationsOlder :many
SELECT
    s.id,
    s.turn_clock,
    s.turn_open,
    s.created_at,
    s.updated_at,
    s.actor_id,
    s.conversation_id,
    s.next_await_timeout_at,
    s.title,
    s.archived_at,
    s.session_type,
    p.conversation_id AS parent_conversation_id,
    r.conversation_id AS root_conversation_id
FROM public.agent_sessions AS s
LEFT JOIN public.agent_sessions AS p
  ON p.tenant_id = s.tenant_id AND p.id = s.parent_session_id
LEFT JOIN public.agent_sessions AS r
  ON r.tenant_id = s.tenant_id AND r.id = s.root_session_id
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.actor_id = sqlc.arg(owner_id)::uuid
  AND s.conversation_id IS NOT NULL
  AND (sqlc.arg(include_archived)::bool OR s.archived_at IS NULL)
  AND (
      (sqlc.narg(parent_session_id)::uuid IS NULL AND s.parent_session_id IS NULL)
      OR (sqlc.narg(parent_session_id)::uuid IS NOT NULL AND s.parent_session_id = sqlc.narg(parent_session_id)::uuid)
  )
  AND (s.updated_at, s.id) < (sqlc.arg(cursor_time)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY s.updated_at DESC, s.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListOwnedConversationsNewer :many
SELECT
    s.id,
    s.turn_clock,
    s.turn_open,
    s.created_at,
    s.updated_at,
    s.actor_id,
    s.conversation_id,
    s.next_await_timeout_at,
    s.title,
    s.archived_at,
    s.session_type,
    p.conversation_id AS parent_conversation_id,
    r.conversation_id AS root_conversation_id
FROM public.agent_sessions AS s
LEFT JOIN public.agent_sessions AS p
  ON p.tenant_id = s.tenant_id AND p.id = s.parent_session_id
LEFT JOIN public.agent_sessions AS r
  ON r.tenant_id = s.tenant_id AND r.id = s.root_session_id
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.actor_id = sqlc.arg(owner_id)::uuid
  AND s.conversation_id IS NOT NULL
  AND (sqlc.arg(include_archived)::bool OR s.archived_at IS NULL)
  AND (
      (sqlc.narg(parent_session_id)::uuid IS NULL AND s.parent_session_id IS NULL)
      OR (sqlc.narg(parent_session_id)::uuid IS NOT NULL AND s.parent_session_id = sqlc.narg(parent_session_id)::uuid)
  )
  AND (s.updated_at, s.id) > (sqlc.arg(cursor_time)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY s.updated_at ASC, s.id ASC
LIMIT sqlc.arg(row_limit)::int;

-- name: GetConversationPreviews :many
SELECT s.id, COALESCE((
    SELECT left(CASE WHEN c.payload ->> 'type' = 'IndexEvent.Steer.Schedule'
        THEN c.payload ->> 'message'
        ELSE jsonb_path_query_first(c.payload, '$.parts[*] ? (@.type == "text").text') #>> '{}'
    END, 160)
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = s.tenant_id AND c.agent_session_id = s.id
      AND c.commit_type IN ('IndexEvent.Steer', 'IndexEvent.Steer.UserMessage', 'IndexEvent.Steer.Schedule', 'IndexEvent.Steer.ImEvent')
      AND c.payload ->> 'type' IN ('IndexEvent.Steer.UserMessage', 'IndexEvent.Steer.Schedule', 'IndexEvent.Steer.ImEvent')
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
-- A repeated name still matches the row but keeps its place in the directory.
UPDATE public.agent_sessions
SET title = sqlc.arg(title)::text,
    updated_at = CASE WHEN title = sqlc.arg(title)::text THEN updated_at ELSE sqlc.arg(now)::timestamptz END
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id = sqlc.arg(conversation_id)::uuid;

-- name: SetConversationArchived :execrows
-- A repeated state still matches the row but keeps the original times.
UPDATE public.agent_sessions
SET archived_at = CASE WHEN sqlc.arg(archived)::bool THEN COALESCE(archived_at, sqlc.arg(now)::timestamptz) END,
    updated_at = CASE WHEN (archived_at IS NOT NULL) = sqlc.arg(archived)::bool THEN updated_at ELSE sqlc.arg(now)::timestamptz END
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND conversation_id = sqlc.arg(conversation_id)::uuid;

-- name: DeleteIdleOwnedConversation :execrows
DELETE FROM public.agent_sessions AS s
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id)
  AND s.actor_id = sqlc.arg(owner_id)::uuid
  AND s.conversation_id = sqlc.arg(conversation_id)::uuid
  AND NOT s.turn_open
  AND NOT EXISTS (
      SELECT 1
      FROM public.agent_sessions AS ch
      WHERE ch.tenant_id = s.tenant_id
        AND ch.parent_session_id = s.id
        AND ch.turn_open
  );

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

-- name: GetSessionHierarchy :one
SELECT
    s.id,
    s.actor_id,
    s.conversation_id,
    s.session_type,
    s.title,
    s.parent_session_id,
    s.root_session_id,
    p.conversation_id AS parent_conversation_id,
    r.conversation_id AS root_conversation_id
FROM public.agent_sessions AS s
LEFT JOIN public.agent_sessions AS p
  ON p.tenant_id = s.tenant_id AND p.id = s.parent_session_id
LEFT JOIN public.agent_sessions AS r
  ON r.tenant_id = s.tenant_id AND r.id = s.root_session_id
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id);

-- migrationlint:allow-unbounded-list bounded by caller-supplied session_ids page slice
-- name: GetSessionChildCounts :many
SELECT
    parent_session_id::uuid AS parent_session_id,
    count(*)::int AS child_count,
    count(*) FILTER (WHERE turn_open)::int AS active_child_count
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND actor_id = sqlc.arg(owner_id)::uuid
  AND parent_session_id = ANY(sqlc.arg(parent_session_ids)::uuid[])
  AND (
      sqlc.arg(include_archived)::boolean
      OR archived_at IS NULL
  )
GROUP BY parent_session_id;

-- migrationlint:allow-unbounded-list bounded by caller-supplied session_ids page slice
-- name: GetConversationStatusSummaries :many
SELECT
    s.id,
    COALESCE((
        SELECT CASE
            WHEN c.commit_type = 'Completed.Success' THEN 'success'
            WHEN c.commit_type = 'Completed.Failure' THEN COALESCE(c.payload ->> 'kind', 'failed') || ':' || COALESCE(c.payload ->> 'abort_reason', '')
            ELSE ''
        END
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = s.tenant_id
          AND c.agent_session_id = s.id
          AND c.commit_type IN ('Completed.Success', 'Completed.Failure')
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ), '')::text AS latest_outcome,
    COALESCE((
        SELECT EXISTS (
            SELECT 1
            FROM jsonb_array_elements(c.payload -> 'entries') AS e
            WHERE e ->> 'status' = 'pending'
        )
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = s.tenant_id
          AND c.agent_session_id = s.id
          AND c.commit_type = 'Snapshot.AskUser'
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ), false)::boolean AS has_pending_ask
FROM public.agent_sessions AS s
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.actor_id = sqlc.arg(owner_id)::uuid
  AND s.conversation_id IS NOT NULL
  AND s.id = ANY(sqlc.arg(session_ids)::uuid[]);

-- name: IsSessionAncestor :one
WITH RECURSIVE ancestors AS (
    SELECT s0.parent_session_id
    FROM public.agent_sessions AS s0
    WHERE s0.tenant_id = sqlc.arg(tenant_id)::uuid
      AND s0.id = sqlc.arg(descendant_id)::uuid
    UNION
    SELECT s.parent_session_id
    FROM public.agent_sessions AS s
    JOIN ancestors AS a
      ON s.tenant_id = sqlc.arg(tenant_id)::uuid
     AND s.id = a.parent_session_id
    WHERE s.parent_session_id IS NOT NULL
)
SELECT EXISTS (
    SELECT 1
    FROM ancestors
    WHERE parent_session_id = sqlc.arg(candidate_ancestor_id)::uuid
) AS is_ancestor
-- A root has one NULL parent row. A missing origin has no rows at all.
WHERE EXISTS (SELECT 1 FROM ancestors);

-- name: CreateSubagentSessionWithSettings :one
WITH created AS (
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
        session_type,
        parent_session_id,
        root_session_id,
        commit_seq,
        created_at,
        updated_at
    )
    SELECT
        sqlc.arg(id)::uuid,
        sqlc.arg(tenant_id)::uuid,
        0,
        1,
        false,
        '',
        sqlc.arg(actor_id)::uuid,
        sqlc.arg(conversation_id)::uuid,
        sqlc.arg(title)::text,
        'subagent',
        sqlc.arg(parent_session_id)::uuid,
        sqlc.arg(root_session_id)::uuid,
        1,
        sqlc.arg(now)::timestamptz,
        sqlc.arg(now)::timestamptz
    FROM public.agent_sessions AS parent
    JOIN public.agent_sessions AS root
      ON root.tenant_id = parent.tenant_id
     AND root.actor_id = parent.actor_id
     AND root.id = COALESCE(parent.root_session_id, parent.id)
     AND root.session_type = 'root'
    WHERE parent.tenant_id = sqlc.arg(tenant_id)::uuid
      AND parent.actor_id = sqlc.arg(actor_id)::uuid
      AND parent.id = sqlc.arg(parent_session_id)::uuid
      AND root.id = sqlc.arg(root_session_id)::uuid
    RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, pending_dispatch_source, lease_token_hash, actor_id, conversation_id, commit_seq, next_await_timeout_at, system_origin_turn_clock, completion_seq, completion_reset_pending, ask_clock, title, archived_at, session_type, parent_session_id, root_session_id
),
inserted_settings AS (
    INSERT INTO public.agent_session_commits (
        id,
        tenant_id,
        agent_session_id,
        commit_index,
        part_index,
        commit_type,
        payload,
        source_event_id,
        created_at
    )
    SELECT
        sqlc.arg(commit_id)::uuid,
        c.tenant_id,
        c.id,
        1::bigint,
        0::int,
        'Snapshot.LlmSettings',
        sqlc.arg(settings_payload)::text::jsonb,
        NULLIF(sqlc.arg(source_event_id)::text, ''),
        sqlc.arg(now)::timestamptz
    FROM created AS c
)
SELECT id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, pending_dispatch_source, lease_token_hash, actor_id, conversation_id, commit_seq, next_await_timeout_at, system_origin_turn_clock, completion_seq, completion_reset_pending, ask_clock, title, archived_at, session_type, parent_session_id, root_session_id
FROM created;

-- name: ListDirectChildSessions :many
SELECT s.id, s.revert_clock, s.conversation_id, s.title, ask.payload AS ask_snapshot
FROM public.agent_sessions AS s
JOIN LATERAL (
    SELECT c.payload
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = s.tenant_id AND c.agent_session_id = s.id
      AND c.commit_type = 'Snapshot.AskUser'
    ORDER BY c.commit_index DESC, c.part_index DESC
    LIMIT 1
) AS ask ON ask.payload -> 'entries' @> '[{"status":"pending"}]'::jsonb
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.actor_id = sqlc.arg(owner_id)::uuid
  AND s.parent_session_id = sqlc.arg(parent_session_id)::uuid
  AND s.conversation_id IS NOT NULL
ORDER BY s.updated_at DESC, s.id DESC
LIMIT sqlc.arg(row_limit)::int;

