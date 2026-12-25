-- name: InsertCredential :one
INSERT INTO public.ws_workspace_credentials (
    id, tenant_id, workspace_id, token_prefix, token_sha256, environment, created_by_actor_id, created_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at;

-- name: GetCredentialByDigest :one
SELECT id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at
FROM public.ws_workspace_credentials
WHERE token_sha256 = $1;

-- name: GetCredential :one
SELECT id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at
FROM public.ws_workspace_credentials
WHERE tenant_id = $1 AND id = $2;

-- name: ListActiveRoutes :many
SELECT workspace_id, id FROM public.ws_workspace_credentials
WHERE tenant_id = $1 AND workspace_id = ANY(sqlc.arg(workspace_ids)::uuid[]) AND revoked_at IS NULL
LIMIT cardinality(sqlc.arg(workspace_ids)::uuid[]);

-- name: GetActiveCredential :one
SELECT id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at
FROM public.ws_workspace_credentials
WHERE tenant_id = $1 AND workspace_id = $2 AND revoked_at IS NULL;

-- name: ShareLockCredential :one
SELECT workspace_id
FROM public.ws_workspace_credentials
WHERE tenant_id = $1 AND id = $2 AND revoked_at IS NULL
FOR SHARE;

-- name: RevokeCredential :one
UPDATE public.ws_workspace_credentials
SET revoked_at = $3
WHERE tenant_id = $1 AND id = $2 AND revoked_at IS NULL
RETURNING id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at;

-- name: RevokeProcessAccess :execrows
UPDATE public.ws_terminals
SET access_revoked_at = $3, kill_requested = true
WHERE tenant_id = $1 AND workspace_id = $2 AND result IS NULL AND access_revoked_at IS NULL;

-- name: RevokePersonalCredentials :many
UPDATE public.ws_workspace_credentials AS c
SET revoked_at = sqlc.arg(revoked_at)
FROM public.ws_workspaces AS w
WHERE c.tenant_id = sqlc.arg(tenant_id) AND c.revoked_at IS NULL
  AND w.tenant_id = c.tenant_id AND w.id = c.workspace_id
  AND w.owner_user_id = sqlc.arg(owner_id)::uuid
RETURNING c.workspace_id;

-- name: DeleteReceivedGrants :exec
DELETE FROM public.ws_workspace_grants WHERE tenant_id = $1 AND user_id = $2;
