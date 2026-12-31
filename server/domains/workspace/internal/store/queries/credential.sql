-- name: InsertCredential :one
INSERT INTO public.ws_workspace_credentials (
    id, tenant_id, workspace_id, token_prefix, token_sha256, environment, created_by_actor_id, created_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at, native_session_id;

-- name: InsertNativeBindingCredential :one
INSERT INTO public.ws_workspace_credentials (
    id, tenant_id, workspace_id, token_prefix, token_sha256, environment, created_by_actor_id, created_at, native_session_id
)
VALUES ($1, $2, $3, $4, NULL, $5, $6, $7, $8)
RETURNING id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at, native_session_id;

-- name: GetCredentialByDigest :one
SELECT id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at, native_session_id
FROM public.ws_workspace_credentials
WHERE token_sha256 = $1;

-- name: GetCredential :one
SELECT id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at, native_session_id
FROM public.ws_workspace_credentials
WHERE tenant_id = $1 AND id = $2;

-- name: GetActiveCredential :one
SELECT id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at, native_session_id
FROM public.ws_workspace_credentials
WHERE tenant_id = $1 AND workspace_id = $2 AND revoked_at IS NULL;

-- name: GetActiveCredentialByNativeSession :one
SELECT id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at, native_session_id
FROM public.ws_workspace_credentials
WHERE tenant_id = $1
  AND native_session_id IS NOT NULL
  AND native_session_id = $2
  AND revoked_at IS NULL;

-- name: ShareLockCredential :one
SELECT workspace_id, native_session_id, created_by_actor_id
FROM public.ws_workspace_credentials
WHERE tenant_id = $1 AND id = $2 AND revoked_at IS NULL
FOR SHARE;

-- name: RevokeCredential :one
UPDATE public.ws_workspace_credentials
SET revoked_at = $3
WHERE tenant_id = $1 AND id = $2 AND revoked_at IS NULL
RETURNING id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at, native_session_id;

-- name: RevokeActiveCredentialByNativeSession :one
UPDATE public.ws_workspace_credentials AS c
SET revoked_at = $3
FROM public.ws_workspaces AS w
WHERE c.tenant_id = $1
  AND c.native_session_id IS NOT NULL
  AND c.native_session_id = $2
  AND c.revoked_at IS NULL
  AND w.tenant_id = c.tenant_id
  AND w.id = c.workspace_id
RETURNING c.id, c.tenant_id, c.workspace_id, c.token_prefix, c.environment, c.created_by_actor_id, c.created_at, c.revoked_at, c.native_session_id;

-- Return active credentials paired with the current daemon instance and last
-- accepted Hello generation. Never compare epoch_counter here.
-- name: ListActiveSources :many
SELECT w.id AS workspace_id,
       c.id AS credential_id,
       di.boot_sequence,
       rt.connection_generation
FROM public.ws_workspaces AS w
JOIN public.ws_workspace_credentials AS c
    ON c.tenant_id = w.tenant_id AND c.workspace_id = w.id
   AND c.revoked_at IS NULL AND c.id <> '00000000-0000-0000-0000-000000000000'::uuid
JOIN public.ws_workspace_runtime AS rt
    ON rt.tenant_id = w.tenant_id AND rt.workspace_id = w.id
   AND rt.current_instance_id IS NOT NULL AND rt.connection_generation > 0
JOIN public.ws_daemon_instances AS di
    ON di.tenant_id = rt.tenant_id AND di.workspace_id = rt.workspace_id
   AND di.instance_id = rt.current_instance_id
WHERE w.tenant_id = sqlc.arg(tenant_id)
  AND w.id = ANY(sqlc.arg(workspace_ids)::uuid[])
  AND w.lifecycle = 'registered'
LIMIT cardinality(sqlc.arg(workspace_ids)::uuid[]);
