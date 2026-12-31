-- name: LockSessionCreation :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:agent_session_create:' || sqlc.arg(session_id)::text, 0));

-- name: CreateSession :one
INSERT INTO public.agent_sessions (
    id,
    tenant_id,
    revert_clock,
    turn_clock,
    turn_open,
    lease_token_hash,
    actor_id,
    conversation_id,
    created_at,
    updated_at
)
VALUES (
    sqlc.arg(id),
    sqlc.arg(tenant_id),
    0,
    sqlc.arg(turn_clock),
    sqlc.arg(turn_open),
    sqlc.arg(lease_token_hash),
    sqlc.narg(actor_id),
    sqlc.narg(conversation_id),
    sqlc.arg(now),
    sqlc.arg(now)
)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, pending_dispatch_source, lease_token_hash, actor_id, conversation_id, commit_seq, next_await_timeout_at, system_origin_turn_clock, completion_seq, completion_reset_pending, ask_clock, title, archived_at, session_type, parent_session_id, root_session_id;

-- name: CreateSessionWithInitialCommits :one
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
        commit_seq,
        created_at,
        updated_at
    )
    VALUES (
        sqlc.arg(id),
        sqlc.arg(tenant_id),
        0,
        sqlc.arg(turn_clock),
        sqlc.arg(turn_open),
        sqlc.arg(lease_token_hash),
        sqlc.narg(actor_id),
        sqlc.narg(conversation_id),
        sqlc.arg(title),
        1,
        sqlc.arg(now),
        sqlc.arg(now)
    )
    RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, pending_dispatch_source, lease_token_hash, actor_id, conversation_id, commit_seq, next_await_timeout_at, system_origin_turn_clock, completion_seq, completion_reset_pending, ask_clock, title, archived_at, session_type, parent_session_id, root_session_id
),
batch AS (
    SELECT
        unnest(sqlc.arg(ids)::uuid[]) AS id,
        unnest(sqlc.arg(part_indices)::int[]) AS part_index,
        unnest(sqlc.arg(commit_types)::text[]) AS commit_type,
        unnest(sqlc.arg(payloads)::text[]) AS payload,
        unnest(sqlc.arg(source_event_ids)::text[]) AS source_event_id
),
inserted_commits AS (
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
        b.id,
        c.tenant_id,
        c.id,
        1::bigint,
        b.part_index,
        b.commit_type,
        b.payload::jsonb,
        NULLIF(b.source_event_id, ''),
        sqlc.arg(now)
    FROM created AS c
    CROSS JOIN batch AS b
)
SELECT id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, pending_dispatch_source, lease_token_hash, actor_id, conversation_id, commit_seq, next_await_timeout_at, system_origin_turn_clock, completion_seq, completion_reset_pending, ask_clock, title, archived_at, session_type, parent_session_id, root_session_id
FROM created;

-- name: GetSessionBaseline :one
SELECT revert_clock, turn_clock, turn_open, lease_token_hash, commit_seq, system_origin_turn_clock, completion_seq, completion_reset_pending
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

-- name: GetSession :one
SELECT
    s.id,
    s.tenant_id,
    s.revert_clock,
    s.turn_clock,
    s.turn_open,
    s.commit_seq,
    s.created_at,
    s.updated_at,
    s.next_await_timeout_at,
    s.system_origin_turn_clock,
    s.completion_seq,
    s.completion_reset_pending,
    s.session_type,
    s.parent_session_id,
    s.root_session_id,
    s.title,
    s.conversation_id,
    COALESCE((
        SELECT c.commit_index
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = s.tenant_id
          AND c.agent_session_id = s.id
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ), 0)::bigint AS head_commit_index,
    COALESCE((
        SELECT c.commit_index
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = s.tenant_id
          AND c.agent_session_id = s.id
          AND NOT (c.commit_type = ANY(sqlc.arg(non_main_track_commit_types)::text[]))
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ), 0)::bigint AS main_track_commit_index
FROM public.agent_sessions AS s
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id);

-- name: GetSessionRevertClock :one
SELECT revert_clock
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

-- name: GetManagedAskOwner :one
SELECT actor_id, conversation_id
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

-- name: GetSessionCreationAdmission :one
SELECT
    EXISTS (
        SELECT 1
        FROM public.agent_sessions AS s
        WHERE s.tenant_id = sqlc.arg(tenant_id)
          AND s.id = sqlc.arg(session_id)
    ) AS session_exists,
    p.id AS provider_id,
    p.tenant_id AS provider_tenant_id,
    p.owner_scope AS provider_owner_scope,
    p.owner_user_id AS provider_owner_user_id,
    p.display_name,
    p.protocol,
    p.config_json,
    p.models_json,
    p.model_reference_json,
    p.extra_model_ids_json,
    p.model_overrides_json,
    p.auth_mode,
    p.secret_hint,
    p.enabled,
    p.created_at,
    p.updated_at
FROM (SELECT 1) AS _one
LEFT JOIN public.llm_providers AS p
  ON p.tenant_id = sqlc.arg(tenant_id)
 AND p.id = sqlc.arg(provider_id);

-- name: GetExistingSessionAdmission :one
WITH session_row AS MATERIALIZED (
    SELECT
        s.id,
        s.tenant_id,
        s.revert_clock,
        s.turn_clock,
        s.turn_open,
        s.created_at,
        s.updated_at
    FROM public.agent_sessions AS s
    WHERE s.tenant_id = sqlc.arg(tenant_id)
      AND s.id = sqlc.arg(session_id)
),
latest_settings AS (
    SELECT c.payload
    FROM session_row AS sr
    CROSS JOIN LATERAL (
        SELECT c.payload
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = sr.tenant_id
          AND c.agent_session_id = sr.id
          AND c.commit_type = 'Snapshot.LlmSettings'
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS c
)
SELECT
    sr.id,
    sr.tenant_id,
    sr.revert_clock,
    sr.turn_clock,
    sr.turn_open,
    sr.created_at,
    sr.updated_at,
    EXISTS (
        SELECT 1
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = sr.tenant_id
          AND c.agent_session_id = sr.id
          AND c.source_event_id = ANY(sqlc.arg(source_event_ids)::text[])
    ) AS has_recorded_source_id,
    (SELECT ls.payload FROM latest_settings AS ls) AS settings_payload,
    p.id AS provider_id,
    p.tenant_id AS provider_tenant_id,
    p.owner_scope AS provider_owner_scope,
    p.owner_user_id AS provider_owner_user_id,
    p.display_name,
    p.protocol,
    p.config_json,
    p.models_json,
    p.model_reference_json,
    p.extra_model_ids_json,
    p.model_overrides_json,
    p.auth_mode,
    p.secret_hint,
    p.enabled,
    p.created_at AS provider_created_at,
    p.updated_at AS provider_updated_at
FROM session_row AS sr
LEFT JOIN public.llm_providers AS p
  ON sqlc.arg(override_provider_id)::uuid <> '00000000-0000-0000-0000-000000000000'::uuid
 AND p.tenant_id = sr.tenant_id
 AND p.id = sqlc.arg(override_provider_id)::uuid;

-- name: AdvanceTurn :one
UPDATE public.agent_sessions AS s
SET turn_clock = s.turn_clock + 1,
    turn_open = true,
    pending_dispatch_source = NULL,
    lease_token_hash = sqlc.arg(lease_token_hash),
    commit_seq = s.commit_seq + sqlc.arg(commit_seq_delta)::bigint,
    next_await_timeout_at = CASE
        WHEN sqlc.narg(next_await_timeout_at)::timestamptz IS NULL THEN NULL
        ELSE LEAST(s.next_await_timeout_at, clock_timestamp(), sqlc.narg(next_await_timeout_at)::timestamptz)
    END,
    system_origin_turn_clock = CASE sqlc.arg(turn_open_mode)::text
        WHEN 'system_start' THEN s.turn_clock
        WHEN 'system_takeover' THEN s.system_origin_turn_clock
        ELSE NULL
    END,
    updated_at = sqlc.arg(now)
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, pending_dispatch_source, lease_token_hash, actor_id, conversation_id, commit_seq, next_await_timeout_at, system_origin_turn_clock, completion_seq, completion_reset_pending, ask_clock, title, archived_at, session_type, parent_session_id, root_session_id;

-- name: ClaimSessionLease :one
UPDATE public.agent_sessions AS s
SET pending_dispatch_source = CASE WHEN s.lease_token_hash = sqlc.arg(lease_token_hash) THEN s.pending_dispatch_source END,
    lease_token_hash = sqlc.arg(lease_token_hash)
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, pending_dispatch_source, lease_token_hash, actor_id, conversation_id, commit_seq, next_await_timeout_at, system_origin_turn_clock, completion_seq, completion_reset_pending, ask_clock, title, archived_at, session_type, parent_session_id, root_session_id;

-- name: StopTurn :one
UPDATE public.agent_sessions AS s
SET turn_open = false,
    pending_dispatch_source = NULL,
    lease_token_hash = '',
    commit_seq = s.commit_seq + 1,
    next_await_timeout_at = sqlc.narg(next_await_timeout_at)::timestamptz,
    system_origin_turn_clock = NULL,
    updated_at = sqlc.arg(now)
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, pending_dispatch_source, lease_token_hash, actor_id, conversation_id, commit_seq, next_await_timeout_at, system_origin_turn_clock, completion_seq, completion_reset_pending, ask_clock, title, archived_at, session_type, parent_session_id, root_session_id;

-- name: LockSessionForWrite :one
SELECT
    s.id,
    s.tenant_id,
    s.revert_clock,
    s.turn_clock,
    s.turn_open,
    s.created_at,
    s.updated_at,
    s.pending_dispatch_source,
    s.lease_token_hash,
    s.actor_id,
    s.conversation_id,
    s.commit_seq,
    s.next_await_timeout_at,
    s.system_origin_turn_clock,
    s.completion_seq,
    s.completion_reset_pending,
    s.ask_clock,
    s.title,
    s.archived_at,
    s.session_type,
    s.parent_session_id,
    s.root_session_id
FROM public.agent_sessions AS s
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id)
FOR UPDATE;

-- name: GetHeadCommitIndices :one
SELECT
    COALESCE((
        SELECT c.commit_index
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = sqlc.arg(tenant_id)
          AND c.agent_session_id = sqlc.arg(agent_session_id)
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ), 0)::bigint AS head_commit_index,
    COALESCE((
        SELECT c.commit_index
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = sqlc.arg(tenant_id)
          AND c.agent_session_id = sqlc.arg(agent_session_id)
          AND NOT (c.commit_type = ANY(sqlc.arg(non_main_track_commit_types)::text[]))
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ), 0)::bigint AS main_track_commit_index;

-- name: AdvanceAskClock :one
-- Capture pre-counter history before the first allocation or truncation.
UPDATE public.agent_sessions AS s
SET ask_clock = (CASE WHEN s.ask_clock > 0 THEN s.ask_clock ELSE COALESCE((
    SELECT max((entry ->> 'ask_id')::bigint)
    FROM public.agent_session_commits AS c
    CROSS JOIN LATERAL jsonb_array_elements(c.payload -> 'entries') AS entry
    WHERE c.tenant_id = s.tenant_id AND c.agent_session_id = s.id
      AND c.commit_type = 'Snapshot.AskUser'
), 0) END) + CASE WHEN sqlc.arg(allocate)::boolean THEN 1 ELSE 0 END
WHERE s.tenant_id = sqlc.arg(tenant_id) AND s.id = sqlc.arg(id)
RETURNING s.ask_clock;

-- name: RecordSessionCommit :exec
UPDATE public.agent_sessions
SET commit_seq = commit_seq + 1,
    updated_at = sqlc.arg(now),
    next_await_timeout_at = CASE
        WHEN NOT sqlc.arg(update_next_await_timeout)::boolean THEN next_await_timeout_at
        WHEN sqlc.narg(next_await_timeout_at)::timestamptz IS NULL THEN NULL
        WHEN turn_open THEN LEAST(next_await_timeout_at, clock_timestamp(), sqlc.narg(next_await_timeout_at)::timestamptz)
        ELSE sqlc.narg(next_await_timeout_at)::timestamptz
    END
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

-- name: BumpSessionCommitSeq :exec
UPDATE public.agent_sessions
SET commit_seq = commit_seq + 1
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

-- name: FindInput :one
SELECT id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND source_event_id = sqlc.arg(message_id)::text;

-- migrationlint:allow-unbounded-list bounded by caller-supplied source_event_ids array via unique partial index
-- name: GetCommitsBySourceEventIDs :many
SELECT commit_index, source_event_id
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND source_event_id = ANY(sqlc.arg(source_event_ids)::text[]);

-- name: GetRecordedInputIDs :many
SELECT source_event_id::text AS message_id
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND source_event_id = ANY(sqlc.arg(source_event_ids)::text[])
  AND commit_type IN ('IndexEvent.Steer', 'IndexEvent.Steer.UserMessage', 'IndexEvent.Steer.ImEvent')
  AND payload ->> 'type' IN ('IndexEvent.Steer.UserMessage', 'IndexEvent.Steer.ImEvent');

-- name: HasToolInstanceIDs :one
SELECT EXISTS (
    SELECT 1
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_type IN ('Work.CompletedTool', 'Snapshot.PendingTools')
      AND jsonb_path_query_array(
          CASE c.commit_type WHEN 'Work.CompletedTool' THEN c.payload -> 'call' ELSE c.payload -> 'calls' END,
          '$[*].instance_id'
      ) ?| sqlc.arg(instance_ids)::text[]
);

-- name: InsertCommitGroup :exec
WITH batch AS (
    SELECT
        unnest(sqlc.arg(ids)::uuid[]) AS id,
        unnest(sqlc.arg(part_indices)::int[]) AS part_index,
        unnest(sqlc.arg(commit_types)::text[]) AS commit_type,
        unnest(sqlc.arg(payloads)::text[]) AS payload,
        unnest(sqlc.arg(source_event_ids)::text[]) AS source_event_id
)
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
    b.id,
    sqlc.arg(tenant_id),
    sqlc.arg(agent_session_id),
    sqlc.arg(commit_index),
    b.part_index,
    b.commit_type,
    b.payload::jsonb,
    NULLIF(b.source_event_id, ''),
    sqlc.arg(now)
FROM batch AS b;

-- name: AppendCommitGroupFenced :execrows
WITH updated_session AS (
    UPDATE public.agent_sessions AS s
    SET commit_seq = s.commit_seq + 1,
        system_origin_turn_clock = CASE WHEN sqlc.arg(close_turn)::boolean THEN NULL ELSE s.system_origin_turn_clock END,
        next_await_timeout_at = CASE
            WHEN sqlc.arg(close_turn)::boolean THEN NULL
            WHEN sqlc.arg(update_next_await_timeout)::boolean THEN sqlc.narg(next_await_timeout_at)::timestamptz
            ELSE s.next_await_timeout_at
        END,
        turn_open = CASE WHEN sqlc.arg(close_turn)::boolean THEN false ELSE s.turn_open END,
        pending_dispatch_source = CASE WHEN NOT sqlc.arg(close_turn)::boolean THEN s.pending_dispatch_source END,
        lease_token_hash = CASE
            WHEN sqlc.arg(close_turn)::boolean THEN ''
            ELSE s.lease_token_hash
        END,
        updated_at = CASE
            WHEN sqlc.arg(close_turn)::boolean THEN sqlc.arg(now)
            ELSE s.updated_at
        END
    WHERE s.tenant_id = sqlc.arg(tenant_id)
      AND s.id = sqlc.arg(agent_session_id)
      AND s.revert_clock = sqlc.arg(revert_clock)
      AND s.turn_clock = sqlc.arg(turn_clock)
      AND s.turn_open = true
      AND s.lease_token_hash = sqlc.arg(lease_token_hash)
      AND s.commit_seq = sqlc.arg(expected_commit_seq)
      AND (NOT sqlc.arg(require_initial_completion)::boolean OR s.completion_seq = 0)
      AND (
          NOT sqlc.arg(require_no_open_pending)::boolean
          OR COALESCE((
              SELECT jsonb_array_length(c.payload -> 'calls')
              FROM public.agent_session_commits AS c
              WHERE c.tenant_id = s.tenant_id
                AND c.agent_session_id = s.id
                AND c.commit_type = 'Snapshot.PendingTools'
              ORDER BY c.commit_index DESC, c.part_index DESC
              LIMIT 1
          ), 0) = 0
      )
      AND NOT EXISTS (
          SELECT 1
          FROM public.agent_session_commits AS c
          WHERE cardinality(sqlc.arg(tool_instance_ids)::text[]) > 0
            AND c.tenant_id = sqlc.arg(tenant_id)
            AND c.agent_session_id = sqlc.arg(agent_session_id)
            AND c.commit_type IN ('Work.CompletedTool', 'Snapshot.PendingTools')
            AND jsonb_path_query_array(
                CASE c.commit_type WHEN 'Work.CompletedTool' THEN c.payload -> 'call' ELSE c.payload -> 'calls' END,
                '$[*].instance_id'
            ) ?| sqlc.arg(tool_instance_ids)::text[]
      )
    RETURNING s.tenant_id, s.id
),
batch AS (
    SELECT
        unnest(sqlc.arg(ids)::uuid[]) AS id,
        unnest(sqlc.arg(part_indices)::int[]) AS part_index,
        unnest(sqlc.arg(commit_types)::text[]) AS commit_type,
        unnest(sqlc.arg(payloads)::text[]) AS payload,
        unnest(sqlc.arg(source_event_ids)::text[]) AS source_event_id
)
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
    b.id,
    u.tenant_id,
    u.id,
    sqlc.arg(commit_index)::bigint,
    b.part_index,
    b.commit_type,
    b.payload::jsonb,
    NULLIF(b.source_event_id, ''),
    sqlc.arg(now)
FROM updated_session AS u
CROSS JOIN batch AS b;

-- name: SettlePendingToolsFenced :execrows
WITH updated_session AS (
    UPDATE public.agent_sessions AS s
    SET commit_seq = s.commit_seq + 1
    WHERE s.tenant_id = sqlc.arg(tenant_id)
      AND s.id = sqlc.arg(agent_session_id)
      AND s.revert_clock = sqlc.arg(revert_clock)
      AND s.turn_clock = sqlc.arg(turn_clock)
      AND s.turn_open = true
      AND s.lease_token_hash = sqlc.arg(lease_token_hash)
      AND s.commit_seq = sqlc.arg(expected_commit_seq)
    RETURNING s.tenant_id, s.id
),
batch AS (
    SELECT
        unnest(sqlc.arg(ids)::uuid[]) AS id,
        unnest(sqlc.arg(part_indices)::int[]) AS part_index,
        unnest(sqlc.arg(commit_types)::text[]) AS commit_type,
        unnest(sqlc.arg(payloads)::text[]) AS payload,
        unnest(sqlc.arg(source_event_ids)::text[]) AS source_event_id
)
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
    b.id,
    u.tenant_id,
    u.id,
    sqlc.arg(commit_index)::bigint,
    b.part_index,
    b.commit_type,
    b.payload::jsonb,
    NULLIF(b.source_event_id, ''),
    sqlc.arg(now)
FROM updated_session AS u
CROSS JOIN batch AS b;

-- name: DeleteCommitsAfter :exec
DELETE FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_index > sqlc.arg(target_commit_index);

-- name: BumpRevertClock :one
UPDATE public.agent_sessions
SET revert_clock = revert_clock + 1,
    pending_dispatch_source = NULL,
    commit_seq = commit_seq + 1,
    next_await_timeout_at = NULL,
    system_origin_turn_clock = NULL,
    updated_at = sqlc.arg(now)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, pending_dispatch_source, lease_token_hash, actor_id, conversation_id, commit_seq, next_await_timeout_at, system_origin_turn_clock, completion_seq, completion_reset_pending, ask_clock, title, archived_at, session_type, parent_session_id, root_session_id;

-- name: GetCommitExact :many
SELECT id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_index = sqlc.arg(commit_index)
ORDER BY part_index ASC;

-- name: LastCommitIndexInRange :one
SELECT c.commit_index
FROM public.agent_session_commits AS c
WHERE c.tenant_id = sqlc.arg(tenant_id)
  AND c.agent_session_id = sqlc.arg(agent_session_id)
  AND c.commit_index > sqlc.arg(after_commit_index)
  AND c.commit_index <= sqlc.arg(up_to_commit_index)
  AND (cardinality(sqlc.arg(commit_types)::text[]) = 0 OR c.commit_type = ANY(sqlc.arg(commit_types)::text[]))
ORDER BY c.commit_index DESC
LIMIT 1;

-- migrationlint:allow-unbounded-list caller bounds commit_index span to at most group_limit distinct integer groups
-- name: ListCommitsInRangeAll :many
SELECT id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_index > sqlc.arg(after_commit_index)
  AND commit_index <= sqlc.arg(up_to_commit_index)
ORDER BY commit_index ASC, part_index ASC;

-- migrationlint:allow-unbounded-list single range scan hydrates all atomic part_index rows for the group_limit-bounded commit_index CTE
-- name: ListCommitGroupsAscAll :many
WITH selected_groups AS (
    SELECT DISTINCT c.commit_index
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_index > sqlc.arg(after_commit_index)
      AND c.commit_index <= COALESCE(sqlc.narg(up_to_commit_index)::bigint, 9223372036854775807)
    ORDER BY c.commit_index ASC
    LIMIT sqlc.narg(group_limit)::int
),
bounds AS MATERIALIZED (
    SELECT MAX(commit_index)::bigint AS max_commit_index
    FROM selected_groups
)
SELECT c.id, c.tenant_id, c.agent_session_id, c.commit_index, c.part_index, c.commit_type, c.payload, c.source_event_id, c.created_at
FROM bounds AS b
CROSS JOIN LATERAL (
    SELECT c.*
    FROM public.agent_session_commits AS c
    WHERE b.max_commit_index IS NOT NULL
      AND c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_index > sqlc.arg(after_commit_index)
      AND c.commit_index <= b.max_commit_index
    ORDER BY c.commit_index ASC, c.part_index ASC
) AS c
ORDER BY c.commit_index ASC, c.part_index ASC;

-- migrationlint:allow-unbounded-list outer join hydrates all atomic part_index rows for the group_limit-bounded commit_index CTE
-- name: ListCommitGroupsAscByTypes :many
WITH selected_groups AS (
    SELECT DISTINCT c.commit_index
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_type = ANY(sqlc.arg(commit_types)::text[])
      AND c.commit_index > sqlc.arg(after_commit_index)
      AND c.commit_index <= COALESCE(sqlc.narg(up_to_commit_index)::bigint, 9223372036854775807)
    ORDER BY c.commit_index ASC
    LIMIT sqlc.narg(group_limit)::int
)
SELECT c.id, c.tenant_id, c.agent_session_id, c.commit_index, c.part_index, c.commit_type, c.payload, c.source_event_id, c.created_at
FROM public.agent_session_commits AS c
JOIN selected_groups AS sg ON sg.commit_index = c.commit_index
WHERE c.tenant_id = sqlc.arg(tenant_id)
  AND c.agent_session_id = sqlc.arg(agent_session_id)
  AND c.commit_type = ANY(sqlc.arg(commit_types)::text[])
ORDER BY c.commit_index ASC, c.part_index ASC;

-- migrationlint:allow-unbounded-list single range scan hydrates all atomic part_index rows for the group_limit-bounded commit_index CTE
-- name: ListCommitGroupsDescAll :many
WITH selected_groups AS (
    SELECT DISTINCT c.commit_index
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_index > sqlc.arg(after_commit_index)
      AND c.commit_index <= COALESCE(sqlc.narg(up_to_commit_index)::bigint, 9223372036854775807)
    ORDER BY c.commit_index DESC
    LIMIT sqlc.narg(group_limit)::int
),
bounds AS MATERIALIZED (
    SELECT
        MIN(commit_index)::bigint AS min_commit_index,
        MAX(commit_index)::bigint AS max_commit_index
    FROM selected_groups
)
SELECT c.id, c.tenant_id, c.agent_session_id, c.commit_index, c.part_index, c.commit_type, c.payload, c.source_event_id, c.created_at
FROM bounds AS b
CROSS JOIN LATERAL (
    SELECT c.*
    FROM public.agent_session_commits AS c
    WHERE b.min_commit_index IS NOT NULL
      AND c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_index >= b.min_commit_index
      AND c.commit_index <= b.max_commit_index
    ORDER BY c.commit_index ASC, c.part_index ASC
) AS c
ORDER BY c.commit_index ASC, c.part_index ASC;

-- migrationlint:allow-unbounded-list outer join hydrates all atomic part_index rows for the group_limit-bounded commit_index CTE
-- name: ListCommitGroupsDescByTypes :many
WITH selected_groups AS (
    SELECT DISTINCT c.commit_index
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_type = ANY(sqlc.arg(commit_types)::text[])
      AND c.commit_index > sqlc.arg(after_commit_index)
      AND c.commit_index <= COALESCE(sqlc.narg(up_to_commit_index)::bigint, 9223372036854775807)
    ORDER BY c.commit_index DESC
    LIMIT sqlc.narg(group_limit)::int
)
SELECT c.id, c.tenant_id, c.agent_session_id, c.commit_index, c.part_index, c.commit_type, c.payload, c.source_event_id, c.created_at
FROM public.agent_session_commits AS c
JOIN selected_groups AS sg ON sg.commit_index = c.commit_index
WHERE c.tenant_id = sqlc.arg(tenant_id)
  AND c.agent_session_id = sqlc.arg(agent_session_id)
  AND c.commit_type = ANY(sqlc.arg(commit_types)::text[])
ORDER BY c.commit_index ASC, c.part_index ASC;

-- migrationlint:allow-unbounded-list bounded by caller-supplied 2D commit position span and optional row_limit
-- name: ListCommitsInPosSpanAll :many
SELECT id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND (commit_index, part_index) >= (sqlc.arg(from_commit_index)::bigint, sqlc.arg(from_part_index)::int)
  AND (commit_index, part_index) <= (sqlc.arg(to_commit_index)::bigint, sqlc.arg(to_part_index)::int)
ORDER BY commit_index ASC, part_index ASC
LIMIT sqlc.narg(row_limit)::int;

-- migrationlint:allow-unbounded-list bounded by caller-supplied 2D commit position span and optional row_limit
-- name: ListCommitsInPosSpanByTypes :many
SELECT id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_type = ANY(sqlc.arg(commit_types)::text[])
  AND (commit_index, part_index) >= (sqlc.arg(from_commit_index)::bigint, sqlc.arg(from_part_index)::int)
  AND (commit_index, part_index) <= (sqlc.arg(to_commit_index)::bigint, sqlc.arg(to_part_index)::int)
ORDER BY commit_index ASC, part_index ASC
LIMIT sqlc.narg(row_limit)::int;

-- name: ListChatWorkInPosSpan :many
SELECT id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND (commit_index, part_index) >= (sqlc.arg(from_commit_index)::bigint, sqlc.arg(from_part_index)::int)
  AND (commit_index, part_index) <= (sqlc.arg(to_commit_index)::bigint, sqlc.arg(to_part_index)::int)
  AND commit_type IN (
      'Work.CompletedTool',
      'IndexEvent.NoSteer',
      'IndexEvent.NoSteer.ProgressNote',
      'Work.Reasoning',
      'Work.Event',
      'Work.Event.ExecutionUpdated',
      'Work.Event.DynamicEventObserved',
      'Work.Event.AwaitTimedOut'
  )
  AND CASE
      WHEN commit_type = 'Work.CompletedTool' THEN true
      WHEN commit_type IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote') THEN
          payload ->> 'type' = 'IndexEvent.NoSteer.ProgressNote'
          AND COALESCE(payload ->> 'system_notice', 'false') <> 'true'
      WHEN commit_type = 'Work.Reasoning' THEN
          payload ->> 'type' = 'Work.Reasoning'
          AND jsonb_typeof(payload -> 'visible_text') = 'string'
          AND btrim(payload ->> 'visible_text', E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
      WHEN commit_type IN ('Work.Event', 'Work.Event.ExecutionUpdated', 'Work.Event.DynamicEventObserved', 'Work.Event.AwaitTimedOut') THEN
          payload ->> 'type' IN (
              'Work.Event.ExecutionUpdated',
              'Work.Event.DynamicEventObserved',
              'Work.Event.AwaitTimedOut'
          )
      ELSE false
  END
ORDER BY commit_index ASC, part_index ASC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListChatWorkSegments :many
WITH has_later_progress AS MATERIALIZED (
    SELECT (
        sqlc.arg(before_commit_index)::bigint <> 0
        AND EXISTS (
            SELECT 1
            FROM public.agent_session_commits AS c
            WHERE c.tenant_id = sqlc.arg(tenant_id)
              AND c.agent_session_id = sqlc.arg(agent_session_id)
              AND c.commit_type IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote')
              AND c.commit_index >= GREATEST(sqlc.arg(from_commit_index)::bigint, sqlc.arg(before_commit_index)::bigint)
              AND (c.commit_index, c.part_index) >= (sqlc.arg(from_commit_index)::bigint, sqlc.arg(from_part_index)::int)
              AND (c.commit_index, c.part_index) >= (sqlc.arg(before_commit_index)::bigint, sqlc.arg(before_part_index)::int)
              AND (c.commit_index, c.part_index) <= (sqlc.arg(to_commit_index)::bigint, sqlc.arg(to_part_index)::int)
              AND c.payload ->> 'type' = 'IndexEvent.NoSteer.ProgressNote'
              AND COALESCE(c.payload ->> 'system_notice', 'false') <> 'true'
        )
    )::boolean AS blocked
),
progress_notes AS MATERIALIZED (
    SELECT
        c.commit_index,
        c.part_index
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_type IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote')
      AND (c.commit_index, c.part_index) >= (sqlc.arg(from_commit_index)::bigint, sqlc.arg(from_part_index)::int)
      AND (c.commit_index, c.part_index) <= (sqlc.arg(to_commit_index)::bigint, sqlc.arg(to_part_index)::int)
      AND c.commit_index <= CASE
          WHEN sqlc.arg(before_commit_index)::bigint = 0 THEN sqlc.arg(to_commit_index)::bigint
          ELSE LEAST(sqlc.arg(to_commit_index)::bigint, sqlc.arg(before_commit_index)::bigint)
      END
      AND CASE
          WHEN sqlc.arg(before_commit_index)::bigint = 0 THEN true
          ELSE (c.commit_index, c.part_index) < (sqlc.arg(before_commit_index)::bigint, sqlc.arg(before_part_index)::int)
      END
      AND c.payload ->> 'type' = 'IndexEvent.NoSteer.ProgressNote'
      AND COALESCE(c.payload ->> 'system_notice', 'false') <> 'true'
    ORDER BY c.commit_index DESC, c.part_index DESC
    LIMIT (sqlc.arg(row_limit)::int + 1::bigint)
),
selected_progress AS MATERIALIZED (
    SELECT
        p.commit_index,
        p.part_index,
        ROW_NUMBER() OVER (ORDER BY p.commit_index DESC, p.part_index DESC) AS desc_rn,
        COALESCE(
            LEAD(p.commit_index) OVER (ORDER BY p.commit_index DESC, p.part_index DESC),
            0::bigint
        ) AS prev_commit_index,
        COALESCE(
            LEAD(p.part_index) OVER (ORDER BY p.commit_index DESC, p.part_index DESC),
            -1::int
        ) AS prev_part_index
    FROM progress_notes AS p
),
last_progress AS MATERIALIZED (
    SELECT
        COALESCE((SELECT sp.commit_index FROM selected_progress AS sp WHERE sp.desc_rn = 1), 0::bigint) AS commit_index,
        COALESCE((SELECT sp.part_index FROM selected_progress AS sp WHERE sp.desc_rn = 1), -1::int) AS part_index
),
tail_items AS MATERIALIZED (
    SELECT
        c.commit_index,
        c.part_index
    FROM public.agent_session_commits AS c
    CROSS JOIN has_later_progress AS hlp
    CROSS JOIN last_progress AS lp
    WHERE NOT hlp.blocked
      AND c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND (c.commit_index, c.part_index) >= (sqlc.arg(from_commit_index)::bigint, sqlc.arg(from_part_index)::int)
      AND (c.commit_index, c.part_index) <= (sqlc.arg(to_commit_index)::bigint, sqlc.arg(to_part_index)::int)
      AND c.commit_index <= CASE
          WHEN sqlc.arg(before_commit_index)::bigint = 0 THEN sqlc.arg(to_commit_index)::bigint
          ELSE LEAST(sqlc.arg(to_commit_index)::bigint, sqlc.arg(before_commit_index)::bigint)
      END
      AND (c.commit_index, c.part_index) > (lp.commit_index, lp.part_index)
      AND CASE
          WHEN sqlc.arg(before_commit_index)::bigint = 0 THEN true
          ELSE (c.commit_index, c.part_index) < (sqlc.arg(before_commit_index)::bigint, sqlc.arg(before_part_index)::int)
      END
      AND c.commit_type IN (
          'Work.CompletedTool',
          'Work.Reasoning',
          'Work.Event',
          'Work.Event.ExecutionUpdated',
          'Work.Event.DynamicEventObserved',
          'Work.Event.AwaitTimedOut'
      )
      AND CASE
          WHEN c.commit_type = 'Work.CompletedTool' THEN true
          WHEN c.commit_type = 'Work.Reasoning' THEN
              c.payload ->> 'type' = 'Work.Reasoning'
              AND jsonb_typeof(c.payload -> 'visible_text') = 'string'
              AND btrim(c.payload ->> 'visible_text', E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
          WHEN c.commit_type IN ('Work.Event', 'Work.Event.ExecutionUpdated', 'Work.Event.DynamicEventObserved', 'Work.Event.AwaitTimedOut') THEN
              c.payload ->> 'type' IN (
                  'Work.Event.ExecutionUpdated',
                  'Work.Event.DynamicEventObserved',
                  'Work.Event.AwaitTimedOut'
              )
          ELSE false
      END
    ORDER BY c.commit_index DESC, c.part_index DESC
    LIMIT sqlc.arg(row_limit)::int
),
candidates AS MATERIALIZED (
    SELECT
        ROW_NUMBER() OVER (ORDER BY cand.commit_index DESC, cand.part_index DESC) AS page_row,
        cand.commit_index,
        cand.part_index,
        cand.is_progress,
        cand.prev_commit_index,
        cand.prev_part_index
    FROM (
        SELECT
            t.commit_index,
            t.part_index,
            false AS is_progress,
            0::bigint AS prev_commit_index,
            -1::int AS prev_part_index
        FROM tail_items AS t
        UNION ALL
        SELECT
            sp.commit_index,
            sp.part_index,
            true AS is_progress,
            sp.prev_commit_index,
            sp.prev_part_index
        FROM selected_progress AS sp
        WHERE sp.desc_rn <= sqlc.arg(row_limit)::int
    ) AS cand
    ORDER BY cand.commit_index DESC, cand.part_index DESC
    LIMIT sqlc.arg(row_limit)::int
)
SELECT
    sqlc.embed(c),
    COALESCE(st.work_first_commit, 0::bigint)::bigint AS work_first_commit,
    COALESCE(st.work_first_part, 0::int)::int AS work_first_part,
    COALESCE(st.work_last_commit, 0::bigint)::bigint AS work_last_commit,
    COALESCE(st.work_last_part, 0::int)::int AS work_last_part,
    COALESCE(st.tool_count, 0::bigint)::bigint AS tool_count,
    COALESCE(st.reasoning_count, 0::bigint)::bigint AS reasoning_count,
    COALESCE(st.event_count, 0::bigint)::bigint AS event_count
FROM candidates AS cand
JOIN public.agent_session_commits AS c
  ON c.tenant_id = sqlc.arg(tenant_id)
 AND c.agent_session_id = sqlc.arg(agent_session_id)
 AND c.commit_index = cand.commit_index
 AND c.part_index = cand.part_index
LEFT JOIN LATERAL (
    SELECT
        MAX(s.commit_index) FILTER (WHERE s.rn = 1)::bigint AS work_first_commit,
        MAX(s.part_index) FILTER (WHERE s.rn = 1)::int AS work_first_part,
        MAX(s.commit_index) FILTER (WHERE s.rn = s.total_rows)::bigint AS work_last_commit,
        MAX(s.part_index) FILTER (WHERE s.rn = s.total_rows)::int AS work_last_part,
        COUNT(*) FILTER (WHERE s.commit_type = 'Work.CompletedTool')::bigint AS tool_count,
        COUNT(*) FILTER (WHERE s.commit_type = 'Work.Reasoning')::bigint AS reasoning_count,
        COUNT(*) FILTER (
            WHERE s.commit_type IN (
                'Work.Event',
                'Work.Event.ExecutionUpdated',
                'Work.Event.DynamicEventObserved',
                'Work.Event.AwaitTimedOut'
            )
        )::bigint AS event_count
    FROM (
        SELECT
            w.commit_index,
            w.part_index,
            w.commit_type,
            ROW_NUMBER() OVER (ORDER BY w.commit_index ASC, w.part_index ASC) AS rn,
            COUNT(*) OVER () AS total_rows
        FROM public.agent_session_commits AS w
        WHERE cand.is_progress
          -- The final probe establishes continuation only. Its children may span thousands of rows.
          AND cand.page_row < sqlc.arg(row_limit)::int
          AND w.tenant_id = sqlc.arg(tenant_id)
          AND w.agent_session_id = sqlc.arg(agent_session_id)
          AND (w.commit_index, w.part_index) >= (sqlc.arg(from_commit_index)::bigint, sqlc.arg(from_part_index)::int)
          AND (w.commit_index, w.part_index) > (cand.prev_commit_index, cand.prev_part_index)
          AND (w.commit_index, w.part_index) < (cand.commit_index, cand.part_index)
          AND w.commit_type IN (
              'Work.CompletedTool',
              'Work.Reasoning',
              'Work.Event',
              'Work.Event.ExecutionUpdated',
              'Work.Event.DynamicEventObserved',
              'Work.Event.AwaitTimedOut'
          )
          AND CASE
              WHEN w.commit_type = 'Work.CompletedTool' THEN true
              WHEN w.commit_type = 'Work.Reasoning' THEN
                  w.payload ->> 'type' = 'Work.Reasoning'
                  AND jsonb_typeof(w.payload -> 'visible_text') = 'string'
                  AND btrim(w.payload ->> 'visible_text', E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
              WHEN w.commit_type IN ('Work.Event', 'Work.Event.ExecutionUpdated', 'Work.Event.DynamicEventObserved', 'Work.Event.AwaitTimedOut') THEN
                  w.payload ->> 'type' IN (
                      'Work.Event.ExecutionUpdated',
                      'Work.Event.DynamicEventObserved',
                      'Work.Event.AwaitTimedOut'
                  )
              ELSE false
          END
    ) AS s
) AS st ON true
ORDER BY c.commit_index DESC, c.part_index DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: CountCommitsInRangeAll :one
SELECT COUNT(*)::bigint
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_index > sqlc.arg(after_commit_index)
  AND commit_index <= COALESCE(sqlc.narg(up_to_commit_index)::bigint, 9223372036854775807);

-- name: CountCommitsInRangeByTypes :one
SELECT COUNT(*)::bigint
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_type = ANY(sqlc.arg(commit_types)::text[])
  AND commit_index > sqlc.arg(after_commit_index)
  AND commit_index <= COALESCE(sqlc.narg(up_to_commit_index)::bigint, 9223372036854775807);

-- name: GetLatestCommitByType :one
SELECT id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_type = sqlc.arg(commit_type)
  AND commit_index <= COALESCE(sqlc.narg(up_to_commit_index)::bigint, 9223372036854775807)
ORDER BY commit_index DESC, part_index DESC
LIMIT 1;

-- name: GetLatestContinuationOrCompaction :one
SELECT id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_type IN ('Continuation', 'CompactionPoint')
ORDER BY commit_index DESC, part_index DESC
LIMIT 1;

-- migrationlint:allow-unbounded-list returns session existence sentinel plus latest Snapshot.PendingTools row and one atomic commit_index group
-- name: GetStateSnapshot :many
WITH session_exists AS MATERIALIZED (
    SELECT
        s.id,
        s.tenant_id,
        s.created_at
    FROM public.agent_sessions AS s
    WHERE s.tenant_id = sqlc.arg(tenant_id)
      AND s.id = sqlc.arg(agent_session_id)
),
latest_pending AS (
    SELECT
        c.id,
        c.tenant_id,
        c.agent_session_id,
        c.commit_index,
        c.part_index,
        c.commit_type,
        c.payload,
        c.source_event_id,
        c.created_at
    FROM session_exists AS se
    CROSS JOIN LATERAL (
        SELECT c.*
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = se.tenant_id
          AND c.agent_session_id = se.id
          AND c.commit_type = 'Snapshot.PendingTools'
          AND c.commit_index <= sqlc.arg(up_to_commit_index)::bigint
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS c
),
head_idx AS MATERIALIZED (
    SELECT h.commit_index
    FROM session_exists AS se
    CROSS JOIN LATERAL (
        SELECT c.commit_index
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = se.tenant_id
          AND c.agent_session_id = se.id
          AND c.commit_index <= sqlc.arg(up_to_commit_index)::bigint
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS h
),
head_group AS MATERIALIZED (
    SELECT
        c.id,
        c.tenant_id,
        c.agent_session_id,
        c.commit_index,
        c.part_index,
        c.commit_type,
        c.payload,
        c.source_event_id,
        c.created_at
    FROM session_exists AS se
    JOIN head_idx AS h ON true
    CROSS JOIN LATERAL (
        SELECT c.*
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = se.tenant_id
          AND c.agent_session_id = se.id
          AND c.commit_index = h.commit_index
        ORDER BY c.part_index ASC
    ) AS c
),
head_has_state AS MATERIALIZED (
    SELECT EXISTS (
        SELECT 1
        FROM head_group AS g
        WHERE g.commit_type = ANY(sqlc.arg(state_commit_types)::text[])
          AND NOT (
              g.commit_type = 'CompactionPoint'
              AND COALESCE(g.payload ->> 'type', '') IN (
                  'CompactionPoint.SwitchRepair',
                  'CompactionPoint.SwitchPrune',
                  'CompactionPoint.Handoff'
              )
          )
    ) AS ok
),
fallback_state_idx AS MATERIALIZED (
    SELECT MAX(per_type.commit_index)::bigint AS commit_index
    FROM session_exists AS se
    CROSS JOIN head_has_state AS hhs
    CROSS JOIN unnest(sqlc.arg(state_commit_types)::text[]) AS t(commit_type)
    CROSS JOIN LATERAL (
        SELECT c.commit_index
        FROM public.agent_session_commits AS c
        WHERE NOT hhs.ok
          AND c.tenant_id = se.tenant_id
          AND c.agent_session_id = se.id
          AND c.commit_type = t.commit_type
          AND c.commit_index <= sqlc.arg(up_to_commit_index)::bigint
          AND NOT (
              c.commit_type = 'CompactionPoint'
              AND COALESCE(c.payload ->> 'type', '') IN (
                  'CompactionPoint.SwitchRepair',
                  'CompactionPoint.SwitchPrune',
                  'CompactionPoint.Handoff'
              )
          )
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS per_type
    WHERE NOT hhs.ok
),
latest_state_group AS (
    SELECT
        g.id,
        g.tenant_id,
        g.agent_session_id,
        g.commit_index,
        g.part_index,
        g.commit_type,
        g.payload,
        g.source_event_id,
        g.created_at
    FROM head_group AS g
    WHERE (SELECT ok FROM head_has_state)
    UNION ALL
    SELECT
        c.id,
        c.tenant_id,
        c.agent_session_id,
        c.commit_index,
        c.part_index,
        c.commit_type,
        c.payload,
        c.source_event_id,
        c.created_at
    FROM session_exists AS se
    JOIN fallback_state_idx AS l ON l.commit_index IS NOT NULL
    CROSS JOIN LATERAL (
        SELECT c.*
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = se.tenant_id
          AND c.agent_session_id = se.id
          AND c.commit_index = l.commit_index
        ORDER BY c.part_index ASC
    ) AS c
    WHERE NOT (SELECT ok FROM head_has_state)
)
SELECT
    -1::int AS row_kind,
    se.id,
    se.tenant_id,
    se.id AS agent_session_id,
    0::bigint AS commit_index,
    0::int AS part_index,
    ''::text AS commit_type,
    '{}'::jsonb AS payload,
    NULL::text AS source_event_id,
    se.created_at
FROM session_exists AS se
UNION ALL
SELECT
    0::int AS row_kind,
    lp.id,
    lp.tenant_id,
    lp.agent_session_id,
    lp.commit_index,
    lp.part_index,
    lp.commit_type,
    lp.payload,
    lp.source_event_id,
    lp.created_at
FROM latest_pending AS lp
UNION ALL
SELECT
    1::int AS row_kind,
    g.id,
    g.tenant_id,
    g.agent_session_id,
    g.commit_index,
    g.part_index,
    g.commit_type,
    g.payload,
    g.source_event_id,
    g.created_at
FROM latest_state_group AS g
ORDER BY row_kind ASC, part_index ASC;

-- migrationlint:allow-unbounded-list returns one session sentinel plus bounded single-row anchors and one atomic head/state commit group
-- name: GetTurnSnapshot :many
WITH session_row AS MATERIALIZED (
    SELECT
        s.id,
        s.tenant_id,
        s.revert_clock,
        s.turn_clock,
        s.turn_open,
        s.commit_seq,
        s.created_at,
        s.updated_at,
        s.session_type,
        s.parent_session_id,
        s.root_session_id,
        s.title,
        s.conversation_id,
        p.conversation_id AS parent_conversation_id,
        r.conversation_id AS root_conversation_id
    FROM public.agent_sessions AS s
    LEFT JOIN public.agent_sessions AS p
      ON p.tenant_id = s.tenant_id AND p.id = s.parent_session_id
    LEFT JOIN public.agent_sessions AS r
      ON r.tenant_id = s.tenant_id AND r.id = s.root_session_id
    WHERE s.tenant_id = sqlc.arg(tenant_id)
      AND s.id = sqlc.arg(agent_session_id)
),
head_idx AS MATERIALIZED (
    SELECT h.commit_index
    FROM session_row AS sr
    CROSS JOIN LATERAL (
        SELECT c.commit_index
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = sr.tenant_id
          AND c.agent_session_id = sr.id
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS h
),
head_group AS MATERIALIZED (
    SELECT
        c.id,
        c.tenant_id,
        c.agent_session_id,
        c.commit_index,
        c.part_index,
        c.commit_type,
        c.payload,
        c.source_event_id,
        c.created_at
    FROM session_row AS sr
    JOIN head_idx AS h ON true
    CROSS JOIN LATERAL (
        SELECT c.*
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = sr.tenant_id
          AND c.agent_session_id = sr.id
          AND c.commit_index = h.commit_index
        ORDER BY c.part_index ASC
    ) AS c
),
head_flags AS MATERIALIZED (
    SELECT
        COALESCE((SELECT h.commit_index FROM head_idx AS h), 0)::bigint AS head_commit_index,
        EXISTS (
            SELECT 1
            FROM head_group AS g
            WHERE NOT (g.commit_type = ANY(sqlc.arg(non_main_track_commit_types)::text[]))
        ) AS head_is_main_track,
        EXISTS (
            SELECT 1
            FROM head_group AS g
            WHERE g.commit_type = ANY(sqlc.arg(state_commit_types)::text[])
              AND NOT (
                  g.commit_type = 'CompactionPoint'
                  AND COALESCE(g.payload ->> 'type', '') IN (
                      'CompactionPoint.SwitchRepair',
                      'CompactionPoint.SwitchPrune',
                      'CompactionPoint.Handoff'
                  )
              )
        ) AS head_has_state
),
session_meta AS MATERIALIZED (
    SELECT
        sr.id,
        sr.tenant_id,
        sr.revert_clock,
        sr.turn_clock,
        sr.turn_open,
        sr.commit_seq,
        sr.created_at,
        sr.updated_at,
        sr.session_type,
        sr.parent_session_id,
        sr.root_session_id,
        sr.title,
        sr.conversation_id,
        sr.parent_conversation_id,
        sr.root_conversation_id,
        hf.head_commit_index,
        CASE
            WHEN hf.head_commit_index = 0 THEN 0::bigint
            WHEN hf.head_is_main_track THEN hf.head_commit_index
            ELSE COALESCE((
                SELECT c.commit_index
                FROM public.agent_session_commits AS c
                WHERE c.tenant_id = sr.tenant_id
                  AND c.agent_session_id = sr.id
                  AND c.commit_index < hf.head_commit_index
                  AND NOT (c.commit_type = ANY(sqlc.arg(non_main_track_commit_types)::text[]))
                ORDER BY c.commit_index DESC, c.part_index DESC
                LIMIT 1
            ), 0)::bigint
        END AS main_track_commit_index
    FROM session_row AS sr
    CROSS JOIN head_flags AS hf
),
latest_pending AS (
    SELECT
        c.id,
        c.tenant_id,
        c.agent_session_id,
        c.commit_index,
        c.part_index,
        c.commit_type,
        c.payload,
        c.source_event_id,
        c.created_at
    FROM session_meta AS sm
    CROSS JOIN LATERAL (
        SELECT c.*
        FROM public.agent_session_commits AS c
        WHERE sm.head_commit_index > 0
          AND c.tenant_id = sm.tenant_id
          AND c.agent_session_id = sm.id
          AND c.commit_type = 'Snapshot.PendingTools'
          AND c.commit_index <= sm.head_commit_index
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS c
),
fallback_state_idx AS MATERIALIZED (
    SELECT MAX(per_type.commit_index)::bigint AS commit_index
    FROM session_meta AS sm
    CROSS JOIN head_flags AS hf
    CROSS JOIN unnest(sqlc.arg(state_commit_types)::text[]) AS t(commit_type)
    CROSS JOIN LATERAL (
        SELECT c.commit_index
        FROM public.agent_session_commits AS c
        WHERE NOT hf.head_has_state
          AND sm.head_commit_index > 0
          AND c.tenant_id = sm.tenant_id
          AND c.agent_session_id = sm.id
          AND c.commit_type = t.commit_type
          AND c.commit_index <= sm.head_commit_index
          AND NOT (
              c.commit_type = 'CompactionPoint'
              AND COALESCE(c.payload ->> 'type', '') IN (
                  'CompactionPoint.SwitchRepair',
                  'CompactionPoint.SwitchPrune',
                  'CompactionPoint.Handoff'
              )
          )
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS per_type
    WHERE NOT hf.head_has_state AND sm.head_commit_index > 0
),
latest_settings AS MATERIALIZED (
    SELECT
        c.id,
        c.tenant_id,
        c.agent_session_id,
        c.commit_index,
        c.part_index,
        c.commit_type,
        c.payload,
        c.source_event_id,
        c.created_at
    FROM session_meta AS sm
    CROSS JOIN LATERAL (
        SELECT c.*
        FROM public.agent_session_commits AS c
        WHERE (sqlc.arg(include_settings)::boolean OR sqlc.arg(include_compaction)::boolean)
          AND sm.head_commit_index > 0
          AND c.tenant_id = sm.tenant_id
          AND c.agent_session_id = sm.id
          AND c.commit_type = 'Snapshot.LlmSettings'
          AND c.commit_index <= sm.head_commit_index
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS c
    WHERE (sqlc.arg(include_settings)::boolean OR sqlc.arg(include_compaction)::boolean) AND sm.head_commit_index > 0
),
latest_compaction AS (
    SELECT
        c.id,
        c.tenant_id,
        c.agent_session_id,
        c.commit_index,
        c.part_index,
        c.commit_type,
        c.payload,
        c.source_event_id,
        c.created_at
    FROM session_meta AS sm
    CROSS JOIN LATERAL (
        SELECT c.*
        FROM public.agent_session_commits AS c
        WHERE sqlc.arg(include_compaction)::boolean
          AND sm.head_commit_index > 0
          AND c.tenant_id = sm.tenant_id
          AND c.agent_session_id = sm.id
          AND c.commit_type = 'CompactionPoint'
          AND c.commit_index <= sm.head_commit_index
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS c
    WHERE sqlc.arg(include_compaction)::boolean AND sm.head_commit_index > 0
),
latest_continuation AS (
    SELECT
        c.id,
        c.tenant_id,
        c.agent_session_id,
        c.commit_index,
        c.part_index,
        c.commit_type,
        c.payload,
        c.source_event_id,
        c.created_at
    FROM session_meta AS sm
    JOIN latest_settings AS ls ON (ls.payload ->> 'protocol') IN ('gemini_interactions', 'acp')
    CROSS JOIN LATERAL (
        SELECT c.*
        FROM public.agent_session_commits AS c
        WHERE sqlc.arg(include_compaction)::boolean
          AND sm.head_commit_index > 0
          AND c.tenant_id = sm.tenant_id
          AND c.agent_session_id = sm.id
          AND c.commit_type = 'Continuation'
          AND c.commit_index <= sm.head_commit_index
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS c
    WHERE sqlc.arg(include_compaction)::boolean AND sm.head_commit_index > 0
),
latest_usage AS (
    SELECT
        c.id,
        c.tenant_id,
        c.agent_session_id,
        c.commit_index,
        c.part_index,
        c.commit_type,
        c.payload,
        c.source_event_id,
        c.created_at
    FROM session_meta AS sm
    CROSS JOIN LATERAL (
        SELECT c.*
        FROM public.agent_session_commits AS c
        WHERE sqlc.arg(include_settings)::boolean
          AND sm.head_commit_index > 0
          AND c.tenant_id = sm.tenant_id
          AND c.agent_session_id = sm.id
          AND c.commit_type = 'Log.ProviderRequest'
          AND c.commit_index <= sm.head_commit_index
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS c
    WHERE sqlc.arg(include_settings)::boolean AND sm.head_commit_index > 0
)
SELECT
    -1::int AS row_kind,
    sm.id,
    sm.tenant_id,
    sm.id AS agent_session_id,
    0::bigint AS commit_index,
    0::int AS part_index,
    ''::text AS commit_type,
    jsonb_build_object(
        'session_type', sm.session_type,
        'title', sm.title,
        'conversation_id', sm.conversation_id,
        'parent_session_id', sm.parent_session_id,
        'root_session_id', sm.root_session_id,
        'parent_conversation_id', sm.parent_conversation_id,
        'root_conversation_id', sm.root_conversation_id
    ) AS payload,
    NULL::text AS source_event_id,
    sm.created_at,
    sm.revert_clock,
    sm.turn_clock,
    sm.turn_open,
    sm.updated_at,
    sm.head_commit_index,
    sm.main_track_commit_index,
    sm.commit_seq
FROM session_meta AS sm
UNION ALL
SELECT
    0::int AS row_kind,
    lp.id,
    lp.tenant_id,
    lp.agent_session_id,
    lp.commit_index,
    lp.part_index,
    lp.commit_type,
    lp.payload,
    lp.source_event_id,
    lp.created_at,
    0::bigint AS revert_clock,
    0::bigint AS turn_clock,
    false AS turn_open,
    lp.created_at AS updated_at,
    0::bigint AS head_commit_index,
    0::bigint AS main_track_commit_index,
    0::bigint AS commit_seq
FROM latest_pending AS lp
UNION ALL
SELECT
    1::int AS row_kind,
    g.id,
    g.tenant_id,
    g.agent_session_id,
    g.commit_index,
    g.part_index,
    g.commit_type,
    g.payload,
    g.source_event_id,
    g.created_at,
    0::bigint AS revert_clock,
    0::bigint AS turn_clock,
    false AS turn_open,
    g.created_at AS updated_at,
    0::bigint AS head_commit_index,
    0::bigint AS main_track_commit_index,
    0::bigint AS commit_seq
FROM head_group AS g
WHERE (SELECT head_has_state FROM head_flags)
UNION ALL
SELECT
    1::int AS row_kind,
    c.id,
    c.tenant_id,
    c.agent_session_id,
    c.commit_index,
    c.part_index,
    c.commit_type,
    c.payload,
    c.source_event_id,
    c.created_at,
    0::bigint AS revert_clock,
    0::bigint AS turn_clock,
    false AS turn_open,
    c.created_at AS updated_at,
    0::bigint AS head_commit_index,
    0::bigint AS main_track_commit_index,
    0::bigint AS commit_seq
FROM session_meta AS sm
JOIN fallback_state_idx AS l ON l.commit_index IS NOT NULL
CROSS JOIN LATERAL (
    SELECT c.*
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = sm.tenant_id
      AND c.agent_session_id = sm.id
      AND c.commit_index = l.commit_index
    ORDER BY c.part_index ASC
) AS c
WHERE NOT (SELECT head_has_state FROM head_flags)
UNION ALL
SELECT
    2::int AS row_kind,
    ls.id,
    ls.tenant_id,
    ls.agent_session_id,
    ls.commit_index,
    ls.part_index,
    ls.commit_type,
    ls.payload,
    ls.source_event_id,
    ls.created_at,
    0::bigint AS revert_clock,
    0::bigint AS turn_clock,
    false AS turn_open,
    ls.created_at AS updated_at,
    0::bigint AS head_commit_index,
    0::bigint AS main_track_commit_index,
    0::bigint AS commit_seq
FROM latest_settings AS ls
WHERE sqlc.arg(include_settings)::boolean
UNION ALL
SELECT
    3::int AS row_kind,
    lc.id,
    lc.tenant_id,
    lc.agent_session_id,
    lc.commit_index,
    lc.part_index,
    lc.commit_type,
    lc.payload,
    lc.source_event_id,
    lc.created_at,
    0::bigint AS revert_clock,
    0::bigint AS turn_clock,
    false AS turn_open,
    lc.created_at AS updated_at,
    0::bigint AS head_commit_index,
    0::bigint AS main_track_commit_index,
    0::bigint AS commit_seq
FROM latest_compaction AS lc
UNION ALL
SELECT
    4::int AS row_kind,
    lt.id,
    lt.tenant_id,
    lt.agent_session_id,
    lt.commit_index,
    lt.part_index,
    lt.commit_type,
    lt.payload,
    lt.source_event_id,
    lt.created_at,
    0::bigint AS revert_clock,
    0::bigint AS turn_clock,
    false AS turn_open,
    lt.created_at AS updated_at,
    0::bigint AS head_commit_index,
    0::bigint AS main_track_commit_index,
    0::bigint AS commit_seq
FROM latest_continuation AS lt
UNION ALL
SELECT
    5::int AS row_kind,
    lu.id,
    lu.tenant_id,
    lu.agent_session_id,
    lu.commit_index,
    lu.part_index,
    lu.commit_type,
    lu.payload,
    lu.source_event_id,
    lu.created_at,
    0::bigint AS revert_clock,
    0::bigint AS turn_clock,
    false AS turn_open,
    lu.created_at AS updated_at,
    0::bigint AS head_commit_index,
    0::bigint AS main_track_commit_index,
    0::bigint AS commit_seq
FROM latest_usage AS lu
ORDER BY row_kind ASC, part_index ASC;

-- name: ListTopLevelIndexFirst :many
WITH per_type_top AS (
    SELECT per_type.*
    FROM unnest(sqlc.arg(top_level_commit_types)::text[]) AS t(commit_type)
    CROSS JOIN LATERAL (
        SELECT
            c.id,
            c.tenant_id,
            c.agent_session_id,
            c.commit_index,
            c.part_index,
            c.commit_type,
            c.payload,
            c.source_event_id,
            c.created_at
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = sqlc.arg(tenant_id)
          AND c.agent_session_id = sqlc.arg(agent_session_id)
          AND c.commit_type = t.commit_type
          AND (
              c.commit_type NOT IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote')
              OR c.payload ->> 'type' <> 'IndexEvent.NoSteer.ProgressNote'
              OR COALESCE(c.payload ->> 'system_notice', 'false') = 'true'
          )
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT sqlc.arg(page_limit_plus_one)
    ) AS per_type
),
raw_top AS (
    SELECT
        p.id,
        p.tenant_id,
        p.agent_session_id,
        p.commit_index,
        p.part_index,
        p.commit_type,
        p.payload,
        p.source_event_id,
        p.created_at
    FROM per_type_top AS p
    ORDER BY p.commit_index DESC, p.part_index DESC
    LIMIT sqlc.arg(page_limit_plus_one)
),
ordered_top AS (
    SELECT
        r.id,
        r.tenant_id,
        r.agent_session_id,
        r.commit_index,
        r.part_index,
        r.commit_type,
        r.payload,
        r.source_event_id,
        r.created_at,
        ROW_NUMBER() OVER (ORDER BY r.commit_index DESC, r.part_index DESC) AS desc_rn,
        LAG(r.commit_index, 1, 0::bigint) OVER (ORDER BY r.commit_index ASC, r.part_index ASC) AS prev_commit_index,
        LAG(r.part_index, 1, -1::int) OVER (ORDER BY r.commit_index ASC, r.part_index ASC) AS prev_part_index
    FROM raw_top AS r
),
last_top AS (
    SELECT
        COALESCE(lt.commit_index, 0::bigint) AS last_commit_index,
        COALESCE(lt.part_index, -1::int) AS last_part_index
    FROM (SELECT 1) AS seed
    LEFT JOIN LATERAL (
        SELECT r.commit_index, r.part_index
        FROM raw_top AS r
        ORDER BY r.commit_index DESC, r.part_index DESC
        LIMIT 1
    ) AS lt ON true
),
trailing_work AS (
    SELECT
        COUNT(*) FILTER (WHERE s.commit_type = ANY(sqlc.arg(work_commit_types)::text[]))::bigint AS trailing_work_count,
        COUNT(*) FILTER (WHERE s.commit_type IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote'))::bigint AS trailing_progress_note_count,
        COUNT(*) FILTER (WHERE sqlc.arg(chat_history)::boolean AND s.commit_type = 'Work.Reasoning')::bigint AS trailing_reasoning_count,
        COUNT(*) FILTER (
            WHERE sqlc.arg(chat_history)::boolean
              AND s.commit_type IN (
                  'Work.Event',
                  'Work.Event.ExecutionUpdated',
                  'Work.Event.DynamicEventObserved',
                  'Work.Event.AwaitTimedOut'
              )
        )::bigint AS trailing_event_count,
        MAX(s.commit_index) FILTER (WHERE s.rn = 1)::bigint AS trailing_first_commit_index,
        MAX(s.part_index) FILTER (WHERE s.rn = 1)::int AS trailing_first_part_index,
        MAX(s.created_at) FILTER (WHERE s.rn = 1)::timestamptz AS trailing_first_created_at,
        MAX(s.commit_index) FILTER (WHERE s.rn = s.total_rows)::bigint AS trailing_last_commit_index,
        MAX(s.part_index) FILTER (WHERE s.rn = s.total_rows)::int AS trailing_last_part_index,
        MAX(s.created_at) FILTER (WHERE s.rn = s.total_rows)::timestamptz AS trailing_last_created_at
    FROM (
        SELECT
            w.commit_type,
            w.commit_index,
            w.part_index,
            w.created_at,
            ROW_NUMBER() OVER (ORDER BY w.commit_index ASC, w.part_index ASC) AS rn,
            COUNT(*) OVER () AS total_rows
        FROM public.agent_session_commits AS w
        CROSS JOIN last_top AS lt
        WHERE w.tenant_id = sqlc.arg(tenant_id)
          AND w.agent_session_id = sqlc.arg(agent_session_id)
          AND (w.commit_index, w.part_index) > (lt.last_commit_index, lt.last_part_index)
          AND (
              w.commit_type = ANY(sqlc.arg(work_commit_types)::text[])
              OR (
                  w.commit_type IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote')
                  AND w.payload ->> 'type' = 'IndexEvent.NoSteer.ProgressNote'
                  AND COALESCE(w.payload ->> 'system_notice', 'false') <> 'true'
              )
              OR (
                  sqlc.arg(chat_history)::boolean
                  AND w.commit_type = 'Work.Reasoning'
                  AND w.payload ->> 'type' = 'Work.Reasoning'
                  AND jsonb_typeof(w.payload -> 'visible_text') = 'string'
                  AND btrim(w.payload ->> 'visible_text', E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
              )
              OR (
                  sqlc.arg(chat_history)::boolean
                  AND w.commit_type IN (
                      'Work.Event',
                      'Work.Event.ExecutionUpdated',
                      'Work.Event.DynamicEventObserved',
                      'Work.Event.AwaitTimedOut'
                  )
                  AND w.payload ->> 'type' IN (
                      'Work.Event.ExecutionUpdated',
                      'Work.Event.DynamicEventObserved',
                      'Work.Event.AwaitTimedOut'
                  )
              )
          )
    ) AS s
),
open_pending AS (
    SELECT COALESCE(jsonb_array_length(lp.payload -> 'calls'), 0)::bigint AS open_pending_count
    FROM (SELECT 1) AS seed
    LEFT JOIN LATERAL (
        SELECT c.payload
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = sqlc.arg(tenant_id)
          AND c.agent_session_id = sqlc.arg(agent_session_id)
          AND c.commit_type = 'Snapshot.PendingTools'
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS lp ON true
)
SELECT
    o.id,
    o.tenant_id,
    o.agent_session_id,
    o.commit_index,
    o.part_index,
    o.commit_type,
    o.payload,
    o.source_event_id,
    o.created_at,
    COALESCE(pw.work_count, 0::bigint)::bigint AS preceding_work_count,
    COALESCE(pw.progress_note_count, 0::bigint)::bigint AS preceding_progress_note_count,
    COALESCE(pw.reasoning_count, 0::bigint)::bigint AS preceding_reasoning_count,
    COALESCE(pw.event_count, 0::bigint)::bigint AS preceding_event_count,
    COALESCE(pw.first_commit_index, 0::bigint)::bigint AS preceding_first_commit_index,
    COALESCE(pw.first_part_index, -1::int)::int AS preceding_first_part_index,
    COALESCE(pw.first_created_at, to_timestamp(0))::timestamptz AS preceding_first_created_at,
    COALESCE(pw.last_commit_index, 0::bigint)::bigint AS preceding_last_commit_index,
    COALESCE(pw.last_part_index, -1::int)::int AS preceding_last_part_index,
    COALESCE(pw.last_created_at, to_timestamp(0))::timestamptz AS preceding_last_created_at,
    tw.trailing_work_count,
    tw.trailing_progress_note_count,
    tw.trailing_reasoning_count,
    tw.trailing_event_count,
    COALESCE(tw.trailing_first_commit_index, 0::bigint)::bigint AS trailing_first_commit_index,
    COALESCE(tw.trailing_first_part_index, -1::int)::int AS trailing_first_part_index,
    COALESCE(tw.trailing_first_created_at, to_timestamp(0))::timestamptz AS trailing_first_created_at,
    COALESCE(tw.trailing_last_commit_index, 0::bigint)::bigint AS trailing_last_commit_index,
    COALESCE(tw.trailing_last_part_index, -1::int)::int AS trailing_last_part_index,
    COALESCE(tw.trailing_last_created_at, to_timestamp(0))::timestamptz AS trailing_last_created_at,
    op.open_pending_count
FROM trailing_work AS tw
CROSS JOIN open_pending AS op
LEFT JOIN ordered_top AS o ON true
LEFT JOIN LATERAL (
    SELECT
        COUNT(*) FILTER (WHERE s.commit_type = ANY(sqlc.arg(work_commit_types)::text[]))::bigint AS work_count,
        COUNT(*) FILTER (WHERE s.commit_type IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote'))::bigint AS progress_note_count,
        COUNT(*) FILTER (WHERE sqlc.arg(chat_history)::boolean AND s.commit_type = 'Work.Reasoning')::bigint AS reasoning_count,
        COUNT(*) FILTER (
            WHERE sqlc.arg(chat_history)::boolean
              AND s.commit_type IN (
                  'Work.Event',
                  'Work.Event.ExecutionUpdated',
                  'Work.Event.DynamicEventObserved',
                  'Work.Event.AwaitTimedOut'
              )
        )::bigint AS event_count,
        MAX(s.commit_index) FILTER (WHERE s.rn = 1)::bigint AS first_commit_index,
        MAX(s.part_index) FILTER (WHERE s.rn = 1)::int AS first_part_index,
        MAX(s.created_at) FILTER (WHERE s.rn = 1)::timestamptz AS first_created_at,
        MAX(s.commit_index) FILTER (WHERE s.rn = s.total_rows)::bigint AS last_commit_index,
        MAX(s.part_index) FILTER (WHERE s.rn = s.total_rows)::int AS last_part_index,
        MAX(s.created_at) FILTER (WHERE s.rn = s.total_rows)::timestamptz AS last_created_at
    FROM (
        SELECT
            w.commit_type,
            w.commit_index,
            w.part_index,
            w.created_at,
            ROW_NUMBER() OVER (ORDER BY w.commit_index ASC, w.part_index ASC) AS rn,
            COUNT(*) OVER () AS total_rows
        FROM public.agent_session_commits AS w
        WHERE o.id IS NOT NULL
          AND o.desc_rn <= sqlc.arg(page_limit)::bigint
          AND w.tenant_id = sqlc.arg(tenant_id)
          AND w.agent_session_id = sqlc.arg(agent_session_id)
          AND (w.commit_index, w.part_index) > (o.prev_commit_index, o.prev_part_index)
          AND (w.commit_index, w.part_index) < (o.commit_index, o.part_index)
          AND (
              w.commit_type = ANY(sqlc.arg(work_commit_types)::text[])
              OR (
                  w.commit_type IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote')
                  AND w.payload ->> 'type' = 'IndexEvent.NoSteer.ProgressNote'
                  AND COALESCE(w.payload ->> 'system_notice', 'false') <> 'true'
              )
              OR (
                  sqlc.arg(chat_history)::boolean
                  AND w.commit_type = 'Work.Reasoning'
                  AND w.payload ->> 'type' = 'Work.Reasoning'
                  AND jsonb_typeof(w.payload -> 'visible_text') = 'string'
                  AND btrim(w.payload ->> 'visible_text', E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
              )
              OR (
                  sqlc.arg(chat_history)::boolean
                  AND w.commit_type IN (
                      'Work.Event',
                      'Work.Event.ExecutionUpdated',
                      'Work.Event.DynamicEventObserved',
                      'Work.Event.AwaitTimedOut'
                  )
                  AND w.payload ->> 'type' IN (
                      'Work.Event.ExecutionUpdated',
                      'Work.Event.DynamicEventObserved',
                      'Work.Event.AwaitTimedOut'
                  )
              )
          )
    ) AS s
) AS pw ON true
ORDER BY o.commit_index ASC, o.part_index ASC
LIMIT sqlc.arg(page_limit_plus_one);

-- name: ListTopLevelIndexBefore :many
WITH per_type_top AS (
    SELECT per_type.*
    FROM unnest(sqlc.arg(top_level_commit_types)::text[]) AS t(commit_type)
    CROSS JOIN LATERAL (
        SELECT
            c.id,
            c.tenant_id,
            c.agent_session_id,
            c.commit_index,
            c.part_index,
            c.commit_type,
            c.payload,
            c.source_event_id,
            c.created_at
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = sqlc.arg(tenant_id)
          AND c.agent_session_id = sqlc.arg(agent_session_id)
          AND c.commit_type = t.commit_type
          AND (c.commit_index, c.part_index) < (sqlc.arg(before_commit_index)::bigint, sqlc.arg(before_part_index)::int)
          AND (
              c.commit_type NOT IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote')
              OR c.payload ->> 'type' <> 'IndexEvent.NoSteer.ProgressNote'
              OR COALESCE(c.payload ->> 'system_notice', 'false') = 'true'
          )
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT sqlc.arg(page_limit_plus_one)
    ) AS per_type
),
raw_top AS (
    SELECT
        p.id,
        p.tenant_id,
        p.agent_session_id,
        p.commit_index,
        p.part_index,
        p.commit_type,
        p.payload,
        p.source_event_id,
        p.created_at
    FROM per_type_top AS p
    ORDER BY p.commit_index DESC, p.part_index DESC
    LIMIT sqlc.arg(page_limit_plus_one)
),
ordered_top AS (
    SELECT
        r.id,
        r.tenant_id,
        r.agent_session_id,
        r.commit_index,
        r.part_index,
        r.commit_type,
        r.payload,
        r.source_event_id,
        r.created_at,
        ROW_NUMBER() OVER (ORDER BY r.commit_index DESC, r.part_index DESC) AS desc_rn,
        LAG(r.commit_index, 1, 0::bigint) OVER (ORDER BY r.commit_index ASC, r.part_index ASC) AS prev_commit_index,
        LAG(r.part_index, 1, -1::int) OVER (ORDER BY r.commit_index ASC, r.part_index ASC) AS prev_part_index
    FROM raw_top AS r
)
SELECT
    o.id,
    o.tenant_id,
    o.agent_session_id,
    o.commit_index,
    o.part_index,
    o.commit_type,
    o.payload,
    o.source_event_id,
    o.created_at,
    COALESCE(pw.work_count, 0::bigint)::bigint AS preceding_work_count,
    COALESCE(pw.progress_note_count, 0::bigint)::bigint AS preceding_progress_note_count,
    COALESCE(pw.reasoning_count, 0::bigint)::bigint AS preceding_reasoning_count,
    COALESCE(pw.event_count, 0::bigint)::bigint AS preceding_event_count,
    COALESCE(pw.first_commit_index, 0::bigint)::bigint AS preceding_first_commit_index,
    COALESCE(pw.first_part_index, -1::int)::int AS preceding_first_part_index,
    COALESCE(pw.first_created_at, to_timestamp(0))::timestamptz AS preceding_first_created_at,
    COALESCE(pw.last_commit_index, 0::bigint)::bigint AS preceding_last_commit_index,
    COALESCE(pw.last_part_index, -1::int)::int AS preceding_last_part_index,
    COALESCE(pw.last_created_at, to_timestamp(0))::timestamptz AS preceding_last_created_at
FROM ordered_top AS o
LEFT JOIN LATERAL (
    SELECT
        COUNT(*) FILTER (WHERE s.commit_type = ANY(sqlc.arg(work_commit_types)::text[]))::bigint AS work_count,
        COUNT(*) FILTER (WHERE s.commit_type IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote'))::bigint AS progress_note_count,
        COUNT(*) FILTER (WHERE sqlc.arg(chat_history)::boolean AND s.commit_type = 'Work.Reasoning')::bigint AS reasoning_count,
        COUNT(*) FILTER (
            WHERE sqlc.arg(chat_history)::boolean
              AND s.commit_type IN (
                  'Work.Event',
                  'Work.Event.ExecutionUpdated',
                  'Work.Event.DynamicEventObserved',
                  'Work.Event.AwaitTimedOut'
              )
        )::bigint AS event_count,
        MAX(s.commit_index) FILTER (WHERE s.rn = 1)::bigint AS first_commit_index,
        MAX(s.part_index) FILTER (WHERE s.rn = 1)::int AS first_part_index,
        MAX(s.created_at) FILTER (WHERE s.rn = 1)::timestamptz AS first_created_at,
        MAX(s.commit_index) FILTER (WHERE s.rn = s.total_rows)::bigint AS last_commit_index,
        MAX(s.part_index) FILTER (WHERE s.rn = s.total_rows)::int AS last_part_index,
        MAX(s.created_at) FILTER (WHERE s.rn = s.total_rows)::timestamptz AS last_created_at
    FROM (
        SELECT
            w.commit_type,
            w.commit_index,
            w.part_index,
            w.created_at,
            ROW_NUMBER() OVER (ORDER BY w.commit_index ASC, w.part_index ASC) AS rn,
            COUNT(*) OVER () AS total_rows
        FROM public.agent_session_commits AS w
        WHERE o.desc_rn <= sqlc.arg(page_limit)::bigint
          AND w.tenant_id = sqlc.arg(tenant_id)
          AND w.agent_session_id = sqlc.arg(agent_session_id)
          AND (w.commit_index, w.part_index) > (o.prev_commit_index, o.prev_part_index)
          AND (w.commit_index, w.part_index) < (o.commit_index, o.part_index)
          AND (
              w.commit_type = ANY(sqlc.arg(work_commit_types)::text[])
              OR (
                  w.commit_type IN ('IndexEvent.NoSteer', 'IndexEvent.NoSteer.ProgressNote')
                  AND w.payload ->> 'type' = 'IndexEvent.NoSteer.ProgressNote'
                  AND COALESCE(w.payload ->> 'system_notice', 'false') <> 'true'
              )
              OR (
                  sqlc.arg(chat_history)::boolean
                  AND w.commit_type = 'Work.Reasoning'
                  AND w.payload ->> 'type' = 'Work.Reasoning'
                  AND jsonb_typeof(w.payload -> 'visible_text') = 'string'
                  AND btrim(w.payload ->> 'visible_text', E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
              )
              OR (
                  sqlc.arg(chat_history)::boolean
                  AND w.commit_type IN (
                      'Work.Event',
                      'Work.Event.ExecutionUpdated',
                      'Work.Event.DynamicEventObserved',
                      'Work.Event.AwaitTimedOut'
                  )
                  AND w.payload ->> 'type' IN (
                      'Work.Event.ExecutionUpdated',
                      'Work.Event.DynamicEventObserved',
                      'Work.Event.AwaitTimedOut'
                  )
              )
          )
    ) AS s
) AS pw ON true
ORDER BY o.commit_index ASC, o.part_index ASC
LIMIT sqlc.arg(page_limit_plus_one);

-- name: ListOverdueAwaitSessionsFirst :many
SELECT
    tenant_id,
    id,
    next_await_timeout_at
FROM public.agent_sessions
WHERE next_await_timeout_at IS NOT NULL
  AND next_await_timeout_at <= sqlc.arg(cutoff)::timestamptz
ORDER BY next_await_timeout_at ASC, tenant_id ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListOverdueAwaitSessionsAfter :many
SELECT
    tenant_id,
    id,
    next_await_timeout_at
FROM public.agent_sessions
WHERE next_await_timeout_at IS NOT NULL
  AND next_await_timeout_at <= sqlc.arg(cutoff)::timestamptz
  AND (next_await_timeout_at, tenant_id, id) > (
      sqlc.arg(after_next_await_timeout_at)::timestamptz,
      sqlc.arg(after_tenant_id)::uuid,
      sqlc.arg(after_id)::uuid
  )
ORDER BY next_await_timeout_at ASC, tenant_id ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: IncrementSessionCompletionSeq :one
UPDATE public.agent_sessions
SET completion_seq = completion_seq + 1,
    completion_reset_pending = false,
    updated_at = sqlc.arg(now)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
RETURNING completion_seq;

-- name: MarkSessionCompletionResetPending :exec
UPDATE public.agent_sessions
SET completion_reset_pending = true,
    updated_at = sqlc.arg(now)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND NOT completion_reset_pending;

-- name: ClearSessionCompletionResetPending :exec
UPDATE public.agent_sessions
SET completion_reset_pending = false,
    updated_at = sqlc.arg(now)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
  AND completion_reset_pending;

-- name: InsertCompletionIntent :one
INSERT INTO public.agent_session_completion_intents (
    tenant_id,
    session_id,
    seq,
    operation,
    source_event_id,
    immutable_result,
    created_at
)
VALUES (
    sqlc.arg(tenant_id),
    sqlc.arg(session_id),
    sqlc.arg(seq),
    sqlc.arg(operation),
    sqlc.narg(source_event_id)::text,
    sqlc.narg(immutable_result)::jsonb,
    statement_timestamp()
)
RETURNING tenant_id, session_id, seq, operation, source_event_id, immutable_result, created_at;

-- name: GetEarliestCompletionIntent :one
SELECT
    tenant_id,
    session_id,
    seq,
    operation,
    source_event_id,
    immutable_result,
    created_at
FROM public.agent_session_completion_intents
WHERE tenant_id = sqlc.arg(tenant_id)
  AND session_id = sqlc.arg(session_id)
ORDER BY seq ASC
LIMIT 1;

-- name: AckCompletionIntent :execrows
DELETE FROM public.agent_session_completion_intents
WHERE tenant_id = sqlc.arg(tenant_id)
  AND session_id = sqlc.arg(session_id)
  AND seq = sqlc.arg(seq);

-- name: ListPendingCompletionIntentsFirst :many
SELECT
    tenant_id,
    session_id,
    seq,
    operation,
    created_at
FROM public.agent_session_completion_intents
WHERE created_at <= sqlc.arg(cutoff)::timestamptz
ORDER BY created_at ASC, tenant_id ASC, session_id ASC, seq ASC
LIMIT sqlc.arg(page_limit);

-- name: ListPendingCompletionIntentsAfter :many
SELECT
    tenant_id,
    session_id,
    seq,
    operation,
    created_at
FROM public.agent_session_completion_intents
WHERE created_at <= sqlc.arg(cutoff)::timestamptz
  AND (created_at, tenant_id, session_id, seq) > (
      sqlc.arg(after_created_at)::timestamptz,
      sqlc.arg(after_tenant_id)::uuid,
      sqlc.arg(after_session_id)::uuid,
      sqlc.arg(after_seq)::bigint
  )
ORDER BY created_at ASC, tenant_id ASC, session_id ASC, seq ASC
LIMIT sqlc.arg(page_limit);

-- A table owner subject to FORCE RLS cannot certify an empty cross-tenant scan.
-- name: CanReadAwaitsAsOwner :one
SELECT NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_roles
    WHERE rolname IN ('role_system_ro', 'role_worker', 'role_app_tenant', 'role_migrator', 'role_admin_ro', 'role_admin_rw')
) AND (
    SELECT count(*) = 3 FROM pg_catalog.pg_class
    WHERE oid IN ('public.agent_sessions'::regclass, 'public.agent_session_commits'::regclass,
                  'public.agent_session_completion_intents'::regclass)
      AND relowner = current_user::regrole AND relrowsecurity AND relforcerowsecurity
      AND NOT pg_catalog.row_security_active(oid)
) AS allowed;

-- name: HasPendingCompletionIntents :one
SELECT EXISTS (
    SELECT 1
    FROM public.agent_session_completion_intents
) AS has_pending;

-- name: CountPendingCompletionIntents :one
SELECT COUNT(*)::bigint AS pending_count
FROM public.agent_session_completion_intents;

-- name: GetAheadCompletionWatermark :one
WITH req AS (
    SELECT
        unnest(sqlc.arg(tenant_ids)::uuid[]) AS tenant_id,
        unnest(sqlc.arg(session_ids)::uuid[]) AS session_id,
        unnest(sqlc.arg(applied_seqs)::bigint[]) AS applied_seq
)
SELECT req.tenant_id::uuid AS tenant_id, req.session_id::uuid AS session_id,
       req.applied_seq::bigint AS applied_seq, COALESCE(s.completion_seq, 0)::bigint AS primary_seq
FROM req
LEFT JOIN public.agent_sessions AS s ON s.tenant_id = req.tenant_id AND s.id = req.session_id
WHERE s.id IS NULL OR s.completion_seq < req.applied_seq
LIMIT 1;

-- name: ListAckedCompletionWatermarksFirst :many
SELECT
    s.tenant_id,
    s.id,
    COALESCE((
        SELECT MIN(i.seq) - 1
        FROM public.agent_session_completion_intents AS i
        WHERE i.tenant_id = s.tenant_id
          AND i.session_id = s.id
    ), s.completion_seq)::bigint AS min_acked_seq
FROM public.agent_sessions AS s
WHERE s.completion_seq > 0
ORDER BY s.tenant_id ASC, s.id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListAckedCompletionWatermarksAfter :many
SELECT
    s.tenant_id,
    s.id,
    COALESCE((
        SELECT MIN(i.seq) - 1
        FROM public.agent_session_completion_intents AS i
        WHERE i.tenant_id = s.tenant_id
          AND i.session_id = s.id
    ), s.completion_seq)::bigint AS min_acked_seq
FROM public.agent_sessions AS s
WHERE s.completion_seq > 0
  AND (s.tenant_id, s.id) > (
      sqlc.arg(after_tenant_id)::uuid,
      sqlc.arg(after_id)::uuid
  )
ORDER BY s.tenant_id ASC, s.id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListParkedAwaitSessionsFirst :many
SELECT
    tenant_id,
    id,
    next_await_timeout_at
FROM public.agent_sessions
WHERE next_await_timeout_at IS NOT NULL
ORDER BY next_await_timeout_at ASC, tenant_id ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListParkedAwaitSessionsAfter :many
SELECT
    tenant_id,
    id,
    next_await_timeout_at
FROM public.agent_sessions
WHERE next_await_timeout_at IS NOT NULL
  AND (next_await_timeout_at, tenant_id, id) > (
      sqlc.arg(after_next_await_timeout_at)::timestamptz,
      sqlc.arg(after_tenant_id)::uuid,
      sqlc.arg(after_id)::uuid
  )
ORDER BY next_await_timeout_at ASC, tenant_id ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListOpenTurnSessionsFirst :many
SELECT
    tenant_id,
    id
FROM public.agent_sessions
WHERE turn_open = true
ORDER BY tenant_id ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListOpenTurnSessionsAfter :many
SELECT
    tenant_id,
    id
FROM public.agent_sessions
WHERE turn_open = true
  AND (tenant_id, id) > (
      sqlc.arg(after_tenant_id)::uuid,
      sqlc.arg(after_id)::uuid
  )
ORDER BY tenant_id ASC, id ASC
LIMIT sqlc.arg(page_limit);
