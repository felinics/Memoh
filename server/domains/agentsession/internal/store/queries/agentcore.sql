-- name: LockSessionCreation :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:agent_session_create:' || sqlc.arg(session_id)::text, 0));

-- name: CreateSession :one
INSERT INTO public.agent_sessions (
    id,
    tenant_id,
    revert_clock,
    turn_clock,
    turn_open,
    created_at,
    updated_at
)
VALUES (
    sqlc.arg(id),
    sqlc.arg(tenant_id),
    0,
    0,
    false,
    sqlc.arg(now),
    sqlc.arg(now)
)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, request_in_flight, request_source, lease_token_hash, actor_id, conversation_id;

-- name: GetSessionBaseline :one
SELECT revert_clock, turn_clock, turn_open, request_in_flight, lease_token_hash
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
    s.created_at,
    s.updated_at,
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
          AND c.commit_type NOT IN ('IndexEvent.NoSteer', 'Snapshot.AskUser', 'Log.ProviderRequest', 'Log.Other')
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

-- name: GetRequestStatus :one
SELECT request_in_flight, request_source
FROM public.agent_sessions
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

-- name: SetRequestInFlight :exec
UPDATE public.agent_sessions
SET request_in_flight = sqlc.arg(request_in_flight),
    request_source = CASE WHEN sqlc.arg(request_in_flight)::boolean THEN sqlc.arg(request_source)::text ELSE '' END
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

-- name: AdvanceTurn :one
UPDATE public.agent_sessions AS s
SET turn_clock = s.turn_clock + 1,
    turn_open = true,
    lease_token_hash = sqlc.arg(lease_token_hash),
    updated_at = sqlc.arg(now)
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, request_in_flight, request_source, lease_token_hash, actor_id, conversation_id;

-- name: ClaimSessionLease :one
UPDATE public.agent_sessions AS s
SET lease_token_hash = sqlc.arg(lease_token_hash),
    updated_at = sqlc.arg(now)
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, request_in_flight, request_source, lease_token_hash, actor_id, conversation_id;

-- name: StopTurn :one
UPDATE public.agent_sessions AS s
SET turn_open = false,
    request_in_flight = false,
    request_source = '',
    lease_token_hash = '',
    updated_at = sqlc.arg(now)
WHERE s.tenant_id = sqlc.arg(tenant_id)
  AND s.id = sqlc.arg(id)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, request_in_flight, request_source, lease_token_hash, actor_id, conversation_id;

-- name: LockSessionForWrite :one
SELECT
    s.id,
    s.tenant_id,
    s.revert_clock,
    s.turn_clock,
    s.turn_open,
    s.created_at,
    s.updated_at,
    s.request_in_flight,
    s.request_source,
    s.lease_token_hash,
    s.actor_id,
    s.conversation_id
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
          AND c.commit_type NOT IN ('IndexEvent.NoSteer', 'Snapshot.AskUser', 'Log.ProviderRequest', 'Log.Other')
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ), 0)::bigint AS main_track_commit_index;

-- name: RecordSessionCommit :exec
UPDATE public.agent_sessions
SET updated_at = sqlc.arg(now),
    request_in_flight = request_in_flight AND NOT sqlc.arg(settle_request)::boolean,
    request_source = CASE WHEN sqlc.arg(settle_request)::boolean THEN '' ELSE request_source END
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

-- name: InsertCommitGroup :many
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
FROM batch AS b
ORDER BY b.part_index ASC
RETURNING id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at;

-- name: DeleteCommitsAfter :exec
DELETE FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_index > sqlc.arg(target_commit_index);

-- name: BumpRevertClock :one
UPDATE public.agent_sessions
SET revert_clock = revert_clock + 1,
    updated_at = sqlc.arg(now)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
RETURNING id, tenant_id, revert_clock, turn_clock, turn_open, created_at, updated_at, request_in_flight, request_source, lease_token_hash, actor_id, conversation_id;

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

-- migrationlint:allow-unbounded-list outer join hydrates all atomic part_index rows for the group_limit-bounded commit_index CTE
-- name: ListCommitGroupsAscAll :many
WITH selected_groups AS (
    SELECT DISTINCT c.commit_index
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_index > sqlc.arg(after_commit_index)
      AND (sqlc.narg(up_to_commit_index)::bigint IS NULL OR c.commit_index <= sqlc.narg(up_to_commit_index)::bigint)
    ORDER BY c.commit_index ASC
    LIMIT sqlc.narg(group_limit)::int
)
SELECT c.id, c.tenant_id, c.agent_session_id, c.commit_index, c.part_index, c.commit_type, c.payload, c.source_event_id, c.created_at
FROM public.agent_session_commits AS c
JOIN selected_groups AS sg ON sg.commit_index = c.commit_index
WHERE c.tenant_id = sqlc.arg(tenant_id)
  AND c.agent_session_id = sqlc.arg(agent_session_id)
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
      AND (sqlc.narg(up_to_commit_index)::bigint IS NULL OR c.commit_index <= sqlc.narg(up_to_commit_index)::bigint)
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

-- migrationlint:allow-unbounded-list outer join hydrates all atomic part_index rows for the group_limit-bounded commit_index CTE
-- name: ListCommitGroupsDescAll :many
WITH selected_groups AS (
    SELECT DISTINCT c.commit_index
    FROM public.agent_session_commits AS c
    WHERE c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
      AND c.commit_index > sqlc.arg(after_commit_index)
      AND (sqlc.narg(up_to_commit_index)::bigint IS NULL OR c.commit_index <= sqlc.narg(up_to_commit_index)::bigint)
    ORDER BY c.commit_index DESC
    LIMIT sqlc.narg(group_limit)::int
)
SELECT c.id, c.tenant_id, c.agent_session_id, c.commit_index, c.part_index, c.commit_type, c.payload, c.source_event_id, c.created_at
FROM public.agent_session_commits AS c
JOIN selected_groups AS sg ON sg.commit_index = c.commit_index
WHERE c.tenant_id = sqlc.arg(tenant_id)
  AND c.agent_session_id = sqlc.arg(agent_session_id)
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
      AND (sqlc.narg(up_to_commit_index)::bigint IS NULL OR c.commit_index <= sqlc.narg(up_to_commit_index)::bigint)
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

-- name: CountCommitsInRangeAll :one
SELECT COUNT(*)::bigint
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_index > sqlc.arg(after_commit_index)
  AND (sqlc.narg(up_to_commit_index)::bigint IS NULL OR commit_index <= sqlc.narg(up_to_commit_index)::bigint);

-- name: CountCommitsInRangeByTypes :one
SELECT COUNT(*)::bigint
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_type = ANY(sqlc.arg(commit_types)::text[])
  AND commit_index > sqlc.arg(after_commit_index)
  AND (sqlc.narg(up_to_commit_index)::bigint IS NULL OR commit_index <= sqlc.narg(up_to_commit_index)::bigint);

-- name: GetLatestCommitByType :one
SELECT id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload, source_event_id, created_at
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_type = sqlc.arg(commit_type)
  AND (sqlc.narg(up_to_commit_index)::bigint IS NULL OR commit_index <= sqlc.narg(up_to_commit_index)::bigint)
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
WITH session_exists AS (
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
latest_state_idx AS (
    SELECT MAX(per_type.commit_index)::bigint AS commit_index
    FROM session_exists AS se
    CROSS JOIN unnest(sqlc.arg(state_commit_types)::text[]) AS t(commit_type)
    CROSS JOIN LATERAL (
        SELECT c.commit_index
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = se.tenant_id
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
),
latest_state_group AS (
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
    JOIN latest_state_idx AS l ON l.commit_index = c.commit_index
    WHERE c.tenant_id = sqlc.arg(tenant_id)
      AND c.agent_session_id = sqlc.arg(agent_session_id)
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
              c.commit_type <> 'IndexEvent.NoSteer'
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
        COUNT(*) FILTER (WHERE s.commit_type = 'IndexEvent.NoSteer')::bigint AS trailing_progress_note_count,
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
                  w.commit_type = 'IndexEvent.NoSteer'
                  AND w.payload ->> 'type' = 'IndexEvent.NoSteer.ProgressNote'
                  AND COALESCE(w.payload ->> 'system_notice', 'false') <> 'true'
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
    COALESCE(pw.first_commit_index, 0::bigint)::bigint AS preceding_first_commit_index,
    COALESCE(pw.first_part_index, -1::int)::int AS preceding_first_part_index,
    COALESCE(pw.first_created_at, to_timestamp(0))::timestamptz AS preceding_first_created_at,
    COALESCE(pw.last_commit_index, 0::bigint)::bigint AS preceding_last_commit_index,
    COALESCE(pw.last_part_index, -1::int)::int AS preceding_last_part_index,
    COALESCE(pw.last_created_at, to_timestamp(0))::timestamptz AS preceding_last_created_at,
    tw.trailing_work_count,
    tw.trailing_progress_note_count,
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
        COUNT(*) FILTER (WHERE s.commit_type = 'IndexEvent.NoSteer')::bigint AS progress_note_count,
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
                  w.commit_type = 'IndexEvent.NoSteer'
                  AND w.payload ->> 'type' = 'IndexEvent.NoSteer.ProgressNote'
                  AND COALESCE(w.payload ->> 'system_notice', 'false') <> 'true'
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
              c.commit_type <> 'IndexEvent.NoSteer'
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
        COUNT(*) FILTER (WHERE s.commit_type = 'IndexEvent.NoSteer')::bigint AS progress_note_count,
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
                  w.commit_type = 'IndexEvent.NoSteer'
                  AND w.payload ->> 'type' = 'IndexEvent.NoSteer.ProgressNote'
                  AND COALESCE(w.payload ->> 'system_notice', 'false') <> 'true'
              )
          )
    ) AS s
) AS pw ON true
ORDER BY o.commit_index ASC, o.part_index ASC
LIMIT sqlc.arg(page_limit_plus_one);
