-- name: InsertWorkspace :one
INSERT INTO public.ws_workspaces (id, tenant_id, name, registered_at, owner_scope, owner_user_id, registration_attempt_id)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id, registration_attempt_id;

-- name: GetWorkspace :one
SELECT id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id, registration_attempt_id
FROM public.ws_workspaces
WHERE tenant_id = $1 AND id = $2 AND lifecycle <> 'deleted';

-- name: GetWorkspaceByRegistrationAttempt :one
SELECT id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id, registration_attempt_id
FROM public.ws_workspaces
WHERE tenant_id = $1 AND registration_attempt_id = $2 AND lifecycle <> 'deleted';

-- name: LockRegistration :one
SELECT id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id, registration_attempt_id
FROM public.ws_workspaces
WHERE tenant_id = $1 AND id = $2 AND lifecycle <> 'deleted'
FOR NO KEY UPDATE;

-- name: LockPortalRegistrations :many
SELECT id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id, registration_attempt_id
FROM public.ws_workspaces
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(ids)::uuid[]) AND lifecycle <> 'deleted'
ORDER BY id LIMIT 2
FOR NO KEY UPDATE;

-- Only an unchanged, never-confirmed registration created for this new session can be retired.
-- name: DeleteUnconfirmedWorkspace :execrows
UPDATE public.ws_workspaces AS w
SET lifecycle = 'deleted', access_revision = w.access_revision + 1
FROM public.ws_workspace_portal_approvals AS a
WHERE w.tenant_id = sqlc.arg(tenant_id) AND w.id = sqlc.arg(workspace_id)
  AND w.lifecycle = 'registered' AND w.access_revision = 0
  AND a.tenant_id = w.tenant_id AND a.reserved_workspace_id = w.id AND a.attempt_id = w.registration_attempt_id
  AND a.enrollment_id = sqlc.arg(enrollment_id) AND a.native_session_id = sqlc.arg(native_session_id)::uuid
  AND a.session_mode = 'new_session' AND a.state IN ('CLAIMED_BOUND', 'CONFIRM_EXPIRED')
  AND a.completed_at IS NULL;

-- Keep page projections covered by both scope indexes. Load enrollment metadata only on recheck.
-- name: ListWorkspacesFirst :many
(
    SELECT u.id, u.tenant_id, u.name, u.registered_at, u.lifecycle, u.access_revision, u.owner_scope, u.owner_user_id
    FROM public.ws_workspaces AS u
    WHERE u.tenant_id = sqlc.arg(tenant_id)
      AND u.owner_scope = 'user'
      AND u.owner_user_id = sqlc.arg(owner_user_id)
      AND u.lifecycle <> 'deleted'
    ORDER BY u.id DESC
    LIMIT sqlc.arg(page_limit)::int
)
UNION ALL
(
    SELECT t.id, t.tenant_id, t.name, t.registered_at, t.lifecycle, t.access_revision, t.owner_scope, t.owner_user_id
    FROM public.ws_workspaces AS t
    WHERE t.tenant_id = sqlc.arg(tenant_id)
      AND t.owner_scope = 'tenant'
      AND t.lifecycle <> 'deleted'
    ORDER BY t.id DESC
    LIMIT sqlc.arg(page_limit)::int
)
ORDER BY id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListWorkspacesDescSeek :many
(
    SELECT u.id, u.tenant_id, u.name, u.registered_at, u.lifecycle, u.access_revision, u.owner_scope, u.owner_user_id
    FROM public.ws_workspaces AS u
    WHERE u.tenant_id = sqlc.arg(tenant_id)
      AND u.owner_scope = 'user'
      AND u.owner_user_id = sqlc.arg(owner_user_id)
      AND u.lifecycle <> 'deleted'
      AND u.id < sqlc.arg(cursor_id)
    ORDER BY u.id DESC
    LIMIT sqlc.arg(page_limit)::int
)
UNION ALL
(
    SELECT t.id, t.tenant_id, t.name, t.registered_at, t.lifecycle, t.access_revision, t.owner_scope, t.owner_user_id
    FROM public.ws_workspaces AS t
    WHERE t.tenant_id = sqlc.arg(tenant_id)
      AND t.owner_scope = 'tenant'
      AND t.lifecycle <> 'deleted'
      AND t.id < sqlc.arg(cursor_id)
    ORDER BY t.id DESC
    LIMIT sqlc.arg(page_limit)::int
)
ORDER BY id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListWorkspacesAscSeek :many
(
    SELECT u.id, u.tenant_id, u.name, u.registered_at, u.lifecycle, u.access_revision, u.owner_scope, u.owner_user_id
    FROM public.ws_workspaces AS u
    WHERE u.tenant_id = sqlc.arg(tenant_id)
      AND u.owner_scope = 'user'
      AND u.owner_user_id = sqlc.arg(owner_user_id)
      AND u.lifecycle <> 'deleted'
      AND u.id > sqlc.arg(cursor_id)
    ORDER BY u.id ASC
    LIMIT sqlc.arg(page_limit)::int
)
UNION ALL
(
    SELECT t.id, t.tenant_id, t.name, t.registered_at, t.lifecycle, t.access_revision, t.owner_scope, t.owner_user_id
    FROM public.ws_workspaces AS t
    WHERE t.tenant_id = sqlc.arg(tenant_id)
      AND t.owner_scope = 'tenant'
      AND t.lifecycle <> 'deleted'
      AND t.id > sqlc.arg(cursor_id)
    ORDER BY t.id ASC
    LIMIT sqlc.arg(page_limit)::int
)
ORDER BY id ASC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListTenantWorkspacesFirst :many
SELECT id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id
FROM public.ws_workspaces
WHERE tenant_id = sqlc.arg(tenant_id)
  AND owner_scope = 'tenant'
  AND lifecycle <> 'deleted'
ORDER BY id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListTenantWorkspacesDescSeek :many
SELECT id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id
FROM public.ws_workspaces
WHERE tenant_id = sqlc.arg(tenant_id)
  AND owner_scope = 'tenant'
  AND lifecycle <> 'deleted'
  AND id < sqlc.arg(cursor_id)
ORDER BY id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListTenantWorkspacesAscSeek :many
SELECT id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id
FROM public.ws_workspaces
WHERE tenant_id = sqlc.arg(tenant_id)
  AND owner_scope = 'tenant'
  AND lifecycle <> 'deleted'
  AND id > sqlc.arg(cursor_id)
ORDER BY id ASC
LIMIT sqlc.arg(page_limit)::int;

-- name: UpdateRegistration :one
UPDATE public.ws_workspaces
SET name = sqlc.arg(name),
    lifecycle = sqlc.arg(lifecycle),
    access_revision = sqlc.arg(access_revision),
    owner_scope = sqlc.arg(owner_scope),
    owner_user_id = sqlc.arg(owner_user_id)
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND lifecycle <> 'deleted'
RETURNING id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id, registration_attempt_id;

-- Recheck only the registrations selected before route discovery.
-- name: RecheckWorkspacePage :many
SELECT id, tenant_id, name, registered_at, lifecycle, access_revision, owner_scope, owner_user_id, registration_attempt_id
FROM public.ws_workspaces
WHERE tenant_id = sqlc.arg(tenant_id) AND id = ANY(sqlc.arg(workspace_ids)::uuid[])
  AND lifecycle <> 'deleted'
LIMIT cardinality(sqlc.arg(workspace_ids)::uuid[]);
