-- name: FindExecutionWaits :many
-- Seek the newest matching position per session using scalar keys. Check
-- the pending head before fetching a payload, but keep stale candidates
-- in the page so an entirely historical window still advances the cursor.
WITH candidates AS MATERIALIZED (
    SELECT DISTINCT ON (w.agent_session_id) w.agent_session_id, w.commit_index, w.part_index
    FROM public.agent_session_execution_waits AS w
    WHERE w.tenant_id = sqlc.arg(tenant_id)
      AND w.workspace_id = sqlc.arg(workspace_id)::text
      AND w.execution_id = sqlc.arg(execution_id)::text
      AND w.agent_session_id > sqlc.arg(after_session_id)::uuid
    ORDER BY w.agent_session_id, w.commit_index DESC, w.part_index DESC
    LIMIT sqlc.arg(row_limit)::int
)
SELECT c.agent_session_id,
       COALESCE(jsonb_path_query_array(
           p.payload,
           '$.calls[*] ? ((@.kind == "await_execution" || @.kind == "await_event") && @.workspace_id == $workspace && @.execution_id == $execution).instance_id',
           jsonb_build_object('workspace', sqlc.arg(workspace_id)::text, 'execution', sqlc.arg(execution_id)::text)
       ), '[]'::jsonb)::jsonb AS instances,
       s.turn_open
FROM candidates AS c
JOIN public.agent_sessions AS s
  ON s.tenant_id = sqlc.arg(tenant_id) AND s.id = c.agent_session_id
CROSS JOIN LATERAL (
    SELECT h.commit_index, h.part_index
    FROM public.agent_session_commits AS h
    WHERE h.tenant_id = s.tenant_id AND h.agent_session_id = s.id
      AND h.commit_type = 'Snapshot.PendingTools'
    ORDER BY h.commit_index DESC, h.part_index DESC
    LIMIT 1
) AS head
LEFT JOIN public.agent_session_commits AS p
  ON s.turn_open AND (c.commit_index, c.part_index) = (head.commit_index, head.part_index)
 AND p.tenant_id = s.tenant_id AND p.agent_session_id = s.id
 AND p.commit_index = head.commit_index AND p.part_index = head.part_index
ORDER BY c.agent_session_id
LIMIT sqlc.arg(row_limit)::int;

-- name: FindExecutionOwner :one
-- Locate the originating session that reserved this server-allocated execution ID.
SELECT c.agent_session_id, c.commit_index, c.payload
FROM public.agent_session_commits AS c
WHERE c.tenant_id = sqlc.arg(tenant_id)
  AND c.source_event_id = sqlc.arg(source_event_id)::text
  AND starts_with(c.source_event_id, 'execution:')
  AND c.commit_type = 'Snapshot.PendingTools'
LIMIT 1;

-- name: FindExecutionOwnerWithActor :one
-- Locate the originating session and owning actor for an execution ID regardless of workspace.
SELECT c.agent_session_id, c.commit_index, c.payload, s.actor_id
FROM public.agent_session_commits AS c
JOIN public.agent_sessions AS s
  ON s.tenant_id = c.tenant_id AND s.id = c.agent_session_id
WHERE c.tenant_id = sqlc.arg(tenant_id)
  AND c.source_event_id = sqlc.arg(source_event_id)::text
  AND starts_with(c.source_event_id, 'execution:')
  AND c.commit_type = 'Snapshot.PendingTools'
LIMIT 1;

-- name: ListCompletedToolsAfter :many
-- Read completed tools after a reserved execution start to determine whether the
-- session has already absorbed a terminal execution phase.
SELECT commit_index, part_index, payload
FROM public.agent_session_commits
WHERE tenant_id = sqlc.arg(tenant_id)
  AND agent_session_id = sqlc.arg(agent_session_id)
  AND commit_type = 'Work.CompletedTool'
  AND commit_index > sqlc.arg(after_commit_index)::bigint
  AND commit_index <= sqlc.arg(up_to_commit_index)::bigint
ORDER BY commit_index ASC, part_index ASC
LIMIT sqlc.arg(row_limit)::int;
