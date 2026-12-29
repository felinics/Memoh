-- name: InsertWorkspace :one
INSERT INTO public.ws_workspaces (id, tenant_id, name, registered_at)
VALUES ($1, $2, $3, $4)
RETURNING ws_workspaces.*;

-- name: GetWorkspace :one
SELECT ws_workspaces.*
FROM public.ws_workspaces
WHERE tenant_id = $1 AND id = $2 AND lifecycle <> 'deleted';

-- name: LockRegistration :one
SELECT ws_workspaces.*
FROM public.ws_workspaces
WHERE tenant_id = $1 AND id = $2 AND lifecycle <> 'deleted'
FOR NO KEY UPDATE;

-- name: ListWorkspacesFirst :many
SELECT ws_workspaces.*
FROM public.ws_workspaces
WHERE tenant_id = $1 AND lifecycle <> 'deleted'
ORDER BY id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListWorkspacesDescSeek :many
SELECT ws_workspaces.*
FROM public.ws_workspaces
WHERE tenant_id = $1 AND lifecycle <> 'deleted' AND id < $2
ORDER BY id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListWorkspacesAscSeek :many
SELECT ws_workspaces.*
FROM public.ws_workspaces
WHERE tenant_id = $1 AND lifecycle <> 'deleted' AND id > $2
ORDER BY id ASC
LIMIT sqlc.arg(page_limit)::int;

-- name: UpdateRegistration :one
UPDATE public.ws_workspaces
SET name = sqlc.arg(name), lifecycle = sqlc.arg(lifecycle), access_revision = sqlc.arg(access_revision)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND lifecycle <> 'deleted'
RETURNING ws_workspaces.*;

-- Recheck only the registrations selected before route discovery.
-- name: RecheckWorkspacePage :many
SELECT ws_workspaces.*
FROM public.ws_workspaces
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(workspace_ids)::uuid[])
  AND lifecycle <> 'deleted'
LIMIT cardinality(sqlc.arg(workspace_ids)::uuid[]);
