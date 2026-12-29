-- name: ListWorkspaceScripts :many
SELECT tenant_id, workspace_id, name, base_executor, script, description, created_at, updated_at
FROM public.ws_workspace_scripts
WHERE tenant_id = sqlc.arg(tenant_id)
  AND workspace_id = sqlc.arg(workspace_id)
ORDER BY name ASC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListTenantWorkspaceScripts :many
SELECT tenant_id, workspace_id, name, base_executor, script, description, created_at, updated_at
FROM public.ws_workspace_scripts
WHERE tenant_id = sqlc.arg(tenant_id)
  AND workspace_id = ANY(sqlc.arg(workspace_ids)::uuid[])
ORDER BY workspace_id ASC, name ASC
LIMIT sqlc.arg(row_limit)::int;

-- name: GetWorkspaceScript :one
SELECT tenant_id, workspace_id, name, base_executor, script, description, created_at, updated_at
FROM public.ws_workspace_scripts
WHERE tenant_id = sqlc.arg(tenant_id)
  AND workspace_id = sqlc.arg(workspace_id)
  AND name = sqlc.arg(name);

-- name: InsertWorkspaceScript :one
INSERT INTO public.ws_workspace_scripts (
    tenant_id, workspace_id, name, base_executor, script, description, created_at, updated_at
)
VALUES (
    sqlc.arg(tenant_id),
    sqlc.arg(workspace_id),
    sqlc.arg(name),
    sqlc.arg(base_executor),
    sqlc.arg(script),
    sqlc.arg(description),
    sqlc.arg(created_at),
    sqlc.arg(updated_at)
)
RETURNING tenant_id, workspace_id, name, base_executor, script, description, created_at, updated_at;

-- name: UpdateWorkspaceScript :one
UPDATE public.ws_workspace_scripts
SET base_executor = sqlc.arg(base_executor),
    script = sqlc.arg(script),
    description = sqlc.arg(description),
    updated_at = sqlc.arg(updated_at)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND workspace_id = sqlc.arg(workspace_id)
  AND name = sqlc.arg(name)
RETURNING tenant_id, workspace_id, name, base_executor, script, description, created_at, updated_at;

-- name: UpsertWorkspaceScript :one
INSERT INTO public.ws_workspace_scripts (
    tenant_id, workspace_id, name, base_executor, script, description, created_at, updated_at
)
VALUES (
    sqlc.arg(tenant_id),
    sqlc.arg(workspace_id),
    sqlc.arg(name),
    sqlc.arg(base_executor),
    sqlc.arg(script),
    sqlc.arg(description),
    sqlc.arg(created_at),
    sqlc.arg(updated_at)
)
ON CONFLICT (tenant_id, workspace_id, name) DO UPDATE
SET base_executor = EXCLUDED.base_executor,
    script = EXCLUDED.script,
    description = EXCLUDED.description,
    updated_at = EXCLUDED.updated_at
RETURNING tenant_id, workspace_id, name, base_executor, script, description, created_at, updated_at;

-- name: DeleteWorkspaceScript :one
DELETE FROM public.ws_workspace_scripts
WHERE tenant_id = sqlc.arg(tenant_id)
  AND workspace_id = sqlc.arg(workspace_id)
  AND name = sqlc.arg(name)
RETURNING name;
