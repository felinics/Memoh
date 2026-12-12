-- name: CreateParallelProject :one
INSERT INTO parallel_projects (owner_id, request_id, plan_hash, title, goal)
VALUES (@owner_id, @request_id, @plan_hash, @title, @goal)
ON CONFLICT (team_id, owner_id, request_id) DO NOTHING
RETURNING *;

-- name: GetParallelProjectByRequest :one
SELECT * FROM parallel_projects
WHERE team_id = public.memoh_current_team_id()
  AND owner_id = @owner_id AND request_id = @request_id;

-- name: CreateParallelProjectTask :exec
INSERT INTO parallel_project_tasks (project_id, position, session_id, title, instruction, filename)
VALUES (@project_id, @position, @session_id, @title, @instruction, @filename);

-- name: GetParallelProject :one
SELECT * FROM parallel_projects
WHERE team_id = public.memoh_current_team_id()
  AND owner_id = @owner_id AND id = @id;

-- name: ListParallelProjects :many
SELECT p.id, p.title, p.created_at, p.archived,
       (SELECT count(*)::int FROM parallel_project_tasks t
         WHERE t.team_id = p.team_id AND t.project_id = p.id) AS task_count
FROM parallel_projects p
WHERE p.team_id = public.memoh_current_team_id() AND p.owner_id = @owner_id
  AND p.archived = @archived
  AND (sqlc.narg(before_id)::uuid IS NULL OR (p.created_at, p.id) < (
    SELECT c.created_at, c.id FROM parallel_projects c
    WHERE c.team_id = p.team_id AND c.owner_id = p.owner_id AND c.id = sqlc.narg(before_id)::uuid
  ))
ORDER BY p.created_at DESC, p.id DESC
LIMIT sqlc.arg(page_size);

-- name: ListParallelProjectTasks :many
-- Never replace a deleted or reconfigured chat with an empty, runnable slot.
SELECT t.position, t.title, t.instruction, t.filename, s.id AS session_id,
       s.bot_id, s.bot_agent_id, s.runtime_type, s.next_turn_position
FROM parallel_project_tasks t
JOIN parallel_projects p ON p.team_id = t.team_id AND p.id = t.project_id
LEFT JOIN bot_sessions s ON s.team_id = t.team_id AND s.id = t.session_id
    AND s.created_by_user_id = p.owner_id AND s.deleted_at IS NULL
    AND s.session_mode = 'chat' AND s.visibility = 'user'
WHERE t.team_id = public.memoh_current_team_id()
  AND t.project_id = @project_id AND p.owner_id = @owner_id
ORDER BY t.position;

-- name: ArchiveParallelProject :execrows
UPDATE parallel_projects SET archived = @archived
WHERE team_id = public.memoh_current_team_id()
  AND owner_id = @owner_id AND id = @id;

-- name: GetParallelProjectReply :one
-- Offer only the newest visible row in this run. A tool or system row at
-- the tail is not a final answer. Bound stored JSON before projecting it.
WITH last_row AS (
  SELECT m.id, m.turn_id, m.role, m.content, m.metadata, m.display_text
  FROM bot_history_messages m
  WHERE m.team_id = public.memoh_current_team_id()
    AND m.bot_id = @bot_id AND m.session_id = @session_id AND m.run_id = @run_id
    AND m.turn_visible = true
    AND m.turn_id IS NOT NULL AND m.turn_position IS NOT NULL AND m.turn_message_seq IS NOT NULL
  ORDER BY m.turn_position DESC, m.turn_message_seq DESC, m.created_at DESC, m.id DESC
  LIMIT 1
)
SELECT id, turn_id, content, metadata, display_text
FROM last_row
WHERE role = 'assistant'
  AND octet_length(content::text) <= 2097152
  AND octet_length(metadata::text) <= 2097152
  AND octet_length(coalesce(display_text, '')) <= 2097152;
