-- name: InsertWorkspace :one
INSERT INTO public.ws_workspaces (id, tenant_id, name, created_at, owner_user_id, provider)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, tenant_id, name, created_at, owner_user_id, provider, lifecycle, access_revision;

-- name: GetWorkspace :one
SELECT id, tenant_id, name, created_at, owner_user_id, provider, lifecycle, access_revision
FROM public.ws_workspaces
WHERE tenant_id = $1 AND id = $2 AND lifecycle <> 'deleted';

-- name: LockRegistration :one
SELECT id, tenant_id, name, created_at, owner_user_id, provider, lifecycle, access_revision
FROM public.ws_workspaces
WHERE tenant_id = $1 AND id = $2 AND lifecycle <> 'deleted'
FOR NO KEY UPDATE;

-- Merge the viewer's own workspaces with one team scope. Give the
-- inactive branch a zero limit. Seek individual grants in workspace order
-- and look up just one team registration per grant before paging.
-- name: ListWorkspacesFirst :many
(SELECT w.* FROM public.ws_workspaces AS w
WHERE w.tenant_id = $1 AND w.lifecycle <> 'deleted'
  AND w.owner_user_id = sqlc.narg(viewer)::uuid
ORDER BY w.id DESC LIMIT sqlc.arg(page_limit)::int)
UNION ALL
(SELECT w.* FROM public.ws_workspaces AS w
WHERE w.tenant_id = $1 AND w.lifecycle <> 'deleted'
  AND w.owner_user_id IS NULL
  AND NOT COALESCE((
      SELECT true FROM public.ws_workspace_grants AS g
      WHERE g.tenant_id = $1 AND g.workspace_id = w.id AND g.user_id = sqlc.narg(team_subject)::uuid AND g.restrict_team AND g.denied
  ), false)
ORDER BY w.id DESC LIMIT CASE WHEN sqlc.arg(team)::boolean THEN sqlc.arg(page_limit)::int ELSE 0 END)
UNION ALL
(SELECT g.workspace_id AS id, r.tenant_id, r.name, r.created_at, r.owner_user_id, r.provider, r.lifecycle, r.access_revision
FROM public.ws_workspace_grants AS g
CROSS JOIN LATERAL (
    SELECT w.* FROM public.ws_workspaces AS w
    WHERE w.tenant_id = g.tenant_id AND w.id = g.workspace_id
      AND w.owner_user_id IS NULL AND w.lifecycle <> 'deleted'
    LIMIT 1
) AS r
WHERE g.tenant_id = $1 AND g.user_id = sqlc.narg(viewer)::uuid AND NOT g.denied
ORDER BY g.workspace_id DESC LIMIT CASE WHEN NOT sqlc.arg(team)::boolean THEN sqlc.arg(page_limit)::int ELSE 0 END)
ORDER BY id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListWorkspacesDescSeek :many
(SELECT w.* FROM public.ws_workspaces AS w
WHERE w.tenant_id = $1 AND w.lifecycle <> 'deleted' AND w.id < $2
  AND w.owner_user_id = sqlc.narg(viewer)::uuid
ORDER BY w.id DESC LIMIT sqlc.arg(page_limit)::int)
UNION ALL
(SELECT w.* FROM public.ws_workspaces AS w
WHERE w.tenant_id = $1 AND w.lifecycle <> 'deleted' AND w.id < $2
  AND w.owner_user_id IS NULL
  AND NOT COALESCE((
      SELECT true FROM public.ws_workspace_grants AS g
      WHERE g.tenant_id = $1 AND g.workspace_id = w.id AND g.user_id = sqlc.narg(team_subject)::uuid AND g.restrict_team AND g.denied
  ), false)
ORDER BY w.id DESC LIMIT CASE WHEN sqlc.arg(team)::boolean THEN sqlc.arg(page_limit)::int ELSE 0 END)
UNION ALL
(SELECT g.workspace_id AS id, r.tenant_id, r.name, r.created_at, r.owner_user_id, r.provider, r.lifecycle, r.access_revision
FROM public.ws_workspace_grants AS g
CROSS JOIN LATERAL (
    SELECT w.* FROM public.ws_workspaces AS w
    WHERE w.tenant_id = g.tenant_id AND w.id = g.workspace_id
      AND w.owner_user_id IS NULL AND w.lifecycle <> 'deleted' AND w.id < $2
    LIMIT 1
) AS r
WHERE g.tenant_id = $1 AND g.user_id = sqlc.narg(viewer)::uuid AND NOT g.denied AND g.workspace_id < $2
ORDER BY g.workspace_id DESC LIMIT CASE WHEN NOT sqlc.arg(team)::boolean THEN sqlc.arg(page_limit)::int ELSE 0 END)
ORDER BY id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListWorkspacesAscSeek :many
(SELECT w.* FROM public.ws_workspaces AS w
WHERE w.tenant_id = $1 AND w.lifecycle <> 'deleted' AND w.id > $2
  AND w.owner_user_id = sqlc.narg(viewer)::uuid
ORDER BY w.id ASC LIMIT sqlc.arg(page_limit)::int)
UNION ALL
(SELECT w.* FROM public.ws_workspaces AS w
WHERE w.tenant_id = $1 AND w.lifecycle <> 'deleted' AND w.id > $2
  AND w.owner_user_id IS NULL
  AND NOT COALESCE((
      SELECT true FROM public.ws_workspace_grants AS g
      WHERE g.tenant_id = $1 AND g.workspace_id = w.id AND g.user_id = sqlc.narg(team_subject)::uuid AND g.restrict_team AND g.denied
  ), false)
ORDER BY w.id ASC LIMIT CASE WHEN sqlc.arg(team)::boolean THEN sqlc.arg(page_limit)::int ELSE 0 END)
UNION ALL
(SELECT g.workspace_id AS id, r.tenant_id, r.name, r.created_at, r.owner_user_id, r.provider, r.lifecycle, r.access_revision
FROM public.ws_workspace_grants AS g
CROSS JOIN LATERAL (
    SELECT w.* FROM public.ws_workspaces AS w
    WHERE w.tenant_id = g.tenant_id AND w.id = g.workspace_id
      AND w.owner_user_id IS NULL AND w.lifecycle <> 'deleted' AND w.id > $2
    LIMIT 1
) AS r
WHERE g.tenant_id = $1 AND g.user_id = sqlc.narg(viewer)::uuid AND NOT g.denied AND g.workspace_id > $2
ORDER BY g.workspace_id ASC LIMIT CASE WHEN NOT sqlc.arg(team)::boolean THEN sqlc.arg(page_limit)::int ELSE 0 END)
ORDER BY id ASC
LIMIT sqlc.arg(page_limit);

-- name: UpdateRegistration :one
UPDATE public.ws_workspaces
SET name = sqlc.arg(name), lifecycle = sqlc.arg(lifecycle), access_revision = sqlc.arg(access_revision)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND lifecycle <> 'deleted'
RETURNING id, tenant_id, name, created_at, owner_user_id, provider, lifecycle, access_revision;

-- name: DeleteWorkspaceGrants :exec
DELETE FROM public.ws_workspace_grants WHERE tenant_id = $1 AND workspace_id = $2;

-- name: WorkspaceGrant :one
SELECT can_write, can_execute, denied, restrict_team FROM public.ws_workspace_grants
WHERE tenant_id = $1 AND user_id = $2 AND workspace_id = $3;

-- name: SetWorkspaceGrant :exec
INSERT INTO public.ws_workspace_grants (tenant_id, user_id, workspace_id, can_write, can_execute, denied, restrict_team)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (tenant_id, user_id, workspace_id) DO UPDATE
SET can_write = EXCLUDED.can_write, can_execute = EXCLUDED.can_execute, denied = EXCLUDED.denied, restrict_team = EXCLUDED.restrict_team;

-- name: DeleteWorkspaceGrant :exec
DELETE FROM public.ws_workspace_grants WHERE tenant_id = $1 AND user_id = $2 AND workspace_id = $3;

-- name: InsertTerminal :one
INSERT INTO public.ws_terminals (
    id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, pty_rows, pty_cols
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols;

-- name: GetTerminal :one
SELECT id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols
FROM public.ws_terminals
WHERE tenant_id = $1 AND id = $2;

-- name: CheckOutputSource :one
-- Completed processes keep their result when the credential is revoked.
SELECT 1::int AS allowed
FROM public.ws_terminals AS t
JOIN public.ws_workspace_credentials AS c
    ON c.tenant_id = t.tenant_id AND c.workspace_id = t.workspace_id AND c.id = t.credential_id
WHERE t.tenant_id = sqlc.arg(tenant_id) AND t.workspace_id = sqlc.arg(workspace_id)
  AND t.id = sqlc.arg(terminal_id) AND t.credential_id = sqlc.arg(credential_id)
  AND t.access_revoked_at IS NULL AND c.revoked_at IS NULL;

-- name: FinalizeTerminal :one
UPDATE public.ws_terminals
SET result = $3, exit_code = $4, signal = $5, failure_reason = $6,
    stdout_offset = $7, stderr_offset = $8, output_may_be_incomplete = $9,
    finished_at = $10, final_event_id = $12
WHERE tenant_id = $1 AND id = $2 AND workspace_id = $11 AND result IS NULL AND access_revoked_at IS NULL
RETURNING id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols;

-- name: FinalizeUnsentSpawn :one
-- The caller holds the terminal lock. Workers do not write daemon event fields.
UPDATE public.ws_terminals
SET result = @result, failure_reason = @failure_reason, finished_at = @finished_at
WHERE tenant_id = @tenant_id AND id = @id AND workspace_id = @workspace_id
    AND result IS NULL AND access_revoked_at IS NULL AND NOT spawn_may_have_been_sent
RETURNING id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols;

-- name: MarkTerminalsUnresolved :exec
UPDATE public.ws_terminals
SET unresolved_reported_at = @reported_at
WHERE tenant_id = @tenant_id AND workspace_id = @workspace_id AND id = ANY(@terminal_ids::uuid[])
    AND result IS NULL AND access_revoked_at IS NULL AND unresolved_reported_at IS NULL;

-- name: LockTerminal :one
SELECT id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols
FROM public.ws_terminals
WHERE tenant_id = $1 AND id = $2
FOR UPDATE;

-- name: MarkSpawnSent :one
UPDATE public.ws_terminals
SET spawn_may_have_been_sent = true
WHERE tenant_id = $1 AND id = $2 AND boot_sequence = $3 AND result IS NULL AND access_revoked_at IS NULL AND NOT spawn_may_have_been_sent
    AND NOT kill_requested AND unresolved_reported_at IS NULL
RETURNING id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols;

-- name: RequestKill :one
UPDATE public.ws_terminals
SET kill_requested = true
WHERE tenant_id = $1 AND id = $2 AND result IS NULL AND access_revoked_at IS NULL
RETURNING id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols;

-- name: LoseUnreportedTerminals :many
UPDATE public.ws_terminals
SET result = 'lost', finished_at = @finished_at
WHERE tenant_id = @tenant_id AND workspace_id = @workspace_id AND result IS NULL AND access_revoked_at IS NULL
    AND boot_sequence < @boot_sequence AND spawn_may_have_been_sent
    AND unresolved_reported_at IS NULL AND id <> ALL(@reported_ids::uuid[])
RETURNING id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols;

-- name: ListTerminalsToKill :many
SELECT id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols
FROM public.ws_terminals
WHERE tenant_id = @tenant_id AND workspace_id = @workspace_id AND result IS NULL
    AND (access_revoked_at IS NULL OR boot_sequence = @start_sequence OR id = ANY(@live_ids::uuid[]))
    AND kill_requested AND spawn_may_have_been_sent AND id > @after_id
ORDER BY id
LIMIT @page_size;

-- name: ListFinishedAmong :many
-- migrationlint:allow-unbounded-list returns at most one row per given ID
SELECT id, tenant_id, workspace_id, credential_id, process_ref, boot_sequence,
    spawn_may_have_been_sent, kill_requested, created_at, result, exit_code,
    signal, failure_reason, stdout_offset, stderr_offset,
    output_may_be_incomplete, finished_at, access_revoked_at, final_event_id, unresolved_reported_at,
    pty_rows, pty_cols
FROM public.ws_terminals
WHERE tenant_id = @tenant_id AND workspace_id = @workspace_id AND id = ANY(@terminal_ids::uuid[])
    AND result IS NOT NULL;

-- name: ListTerminalsFinishedBefore :many
SELECT tenant_id, id
FROM public.ws_terminals
WHERE result IS NOT NULL AND finished_at < @cutoff
ORDER BY finished_at
LIMIT @page_size;

-- name: DeleteTerminalsFinishedBefore :execrows
DELETE FROM public.ws_terminals d
WHERE d.tenant_id = @tenant_id AND d.id IN (
    SELECT t.id
    FROM public.ws_terminals t
    WHERE t.tenant_id = @tenant_id AND t.id = ANY(@ids::uuid[]) AND t.result IS NOT NULL AND t.finished_at < @cutoff
    LIMIT @batch_size
);
