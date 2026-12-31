-- name: SetActorID :exec
SELECT set_config('app.actor_id', sqlc.arg(actor_id)::text, true);

-- name: LockTenantOwner :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:tenant_owner:' || sqlc.arg(owner_id)::text, 0));

-- name: LockTenantLifecycle :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:tenant_lifecycle:' || sqlc.arg(tenant_id)::text, 0));

-- name: LockInstanceBootstrap :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:iam:instance_bootstrap', 0));

-- name: GetInstanceState :one
SELECT singleton, default_tenant_id, initialized_at
FROM public.iam_instance_state
WHERE singleton = TRUE;

-- name: InsertInstanceState :one
INSERT INTO public.iam_instance_state (singleton, default_tenant_id, initialized_at)
VALUES (TRUE, sqlc.arg(default_tenant_id)::uuid, sqlc.arg(initialized_at)::timestamptz)
RETURNING singleton, default_tenant_id, initialized_at;

-- name: SetAPIKeySHA256 :exec
SELECT set_config('app.api_key_sha256', encode(sqlc.arg(token_sha256)::bytea, 'hex'), true);

-- name: SetInviteTokenSHA256 :exec
SELECT set_config('app.invite_token_sha256', encode(sqlc.arg(token_sha256)::bytea, 'hex'), true);

-- name: InsertUser :one
INSERT INTO public.iam_users (id, email, email_normalized, display_name, handle, avatar_object_key, status, locale, created_at)
VALUES (sqlc.arg(id), sqlc.arg(email), lower(btrim(sqlc.arg(email)::text)), sqlc.arg(display_name),
        nullif(sqlc.arg(handle)::text, ''),
        sqlc.arg(avatar_object_key),
        coalesce(nullif(sqlc.arg(status)::text, ''), 'ACTIVE'),
        coalesce(nullif(sqlc.arg(locale)::text, ''), 'en-US'), sqlc.arg(created_at))
RETURNING *;

-- name: UpdateUserProfile :one
UPDATE public.iam_users
SET display_name = sqlc.arg(display_name),
    locale = sqlc.arg(locale),
    handle = CASE WHEN sqlc.arg(set_handle)::boolean THEN sqlc.arg(handle)::text ELSE handle END,
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND status = 'ACTIVE'
RETURNING id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, created_at, updated_at, avatar_object_key, require_login_mfa;

-- name: UpdateUserAvatar :one
UPDATE public.iam_users
SET avatar_object_key = sqlc.arg(avatar_object_key),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND status = 'ACTIVE'
RETURNING id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, created_at, updated_at, avatar_object_key, require_login_mfa;

-- name: UpdateUserStatus :one
UPDATE public.iam_users
SET status = sqlc.arg(status),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
RETURNING id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, created_at, updated_at, avatar_object_key, require_login_mfa;

-- name: GetUserByID :one
SELECT id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, created_at, updated_at, avatar_object_key, require_login_mfa FROM public.iam_users WHERE id = $1;

-- name: ListUsersByIDs :many
-- migrationlint:allow-unbounded-list batch hydration bounded by caller-provided ID array
SELECT id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, created_at, updated_at, avatar_object_key, require_login_mfa FROM public.iam_users WHERE id = ANY(sqlc.arg(ids)::uuid[]);

-- name: SearchTenantsDirectory :many
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at, avatar_object_key FROM public.iam_tenants
WHERE status <> 'DELETED'
  AND (sqlc.narg(query_id)::uuid IS NULL OR id = sqlc.narg(query_id)::uuid)
  AND (
    sqlc.arg(query_like)::text = ''
    OR slug LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(display_name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: GetUserByNormalizedEmail :one
SELECT id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, created_at, updated_at, avatar_object_key, require_login_mfa FROM public.iam_users WHERE email_normalized = $1;

-- name: ListUsersByNormalizedEmails :many
-- migrationlint:allow-unbounded-list batch hydration bounded by caller-provided email array
SELECT id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, created_at, updated_at, avatar_object_key, require_login_mfa FROM public.iam_users WHERE email_normalized = ANY(sqlc.arg(emails)::text[]);

-- name: HasActiveUserByNormalizedEmail :one
SELECT EXISTS (
    SELECT 1
    FROM public.iam_users
    WHERE email_normalized = sqlc.arg(email_normalized)
      AND status = 'ACTIVE'
);

-- name: ListTenantsBySlugs :many
-- migrationlint:allow-unbounded-list batch hydration bounded by caller-provided slug array
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at, avatar_object_key FROM public.iam_tenants
WHERE status <> 'DELETED'
  AND slug = ANY(sqlc.arg(slugs)::text[])
ORDER BY created_at DESC, id DESC;

-- name: InsertTenant :one
INSERT INTO public.iam_tenants (id, slug, display_name, avatar_object_key, created_by, created_at)
VALUES (sqlc.arg(id), sqlc.arg(slug), sqlc.arg(display_name), sqlc.arg(avatar_object_key), sqlc.arg(created_by), sqlc.arg(created_at))
RETURNING *;

-- name: GetTenantByID :one
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at, avatar_object_key FROM public.iam_tenants
WHERE id = $1;

-- name: GetTenantWithMemberRole :one
SELECT t.id, t.slug, t.display_name, t.avatar_object_key, t.status, t.suspended_at, t.delete_after,
       t.created_by, t.created_at, t.updated_at,
       coalesce(m.role, '')::text AS member_role
FROM public.iam_tenants AS t
LEFT JOIN public.iam_tenant_members AS m
       ON m.tenant_id = t.id AND m.user_id = sqlc.arg(user_id)::uuid
WHERE t.id = sqlc.arg(tenant_id)::uuid;

-- name: GetTenantForUpdate :one
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at, avatar_object_key FROM public.iam_tenants
WHERE id = $1
FOR UPDATE;

-- name: UpdateTenantStatus :one
UPDATE public.iam_tenants
SET status = sqlc.arg(status),
    delete_after = sqlc.narg(delete_after),
    avatar_object_key = CASE WHEN sqlc.arg(status)::text = 'DELETED' THEN '' ELSE avatar_object_key END,
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: UpdateTenantSuspension :one
UPDATE public.iam_tenants
SET suspended_at = sqlc.narg(suspended_at)::timestamptz,
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE id = sqlc.arg(id)
  AND status <> 'DELETED'
RETURNING *;

-- name: UpdateTenantProfile :one
UPDATE public.iam_tenants
SET display_name = sqlc.arg(display_name),
    slug = sqlc.arg(slug),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: UpdateTenantAvatar :one
UPDATE public.iam_tenants
SET avatar_object_key = sqlc.arg(avatar_object_key),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND status = 'ACTIVE'
RETURNING *;

-- name: InsertTenantMember :one
WITH inserted AS (
    INSERT INTO public.iam_tenant_members (tenant_id, user_id, role, joined_at)
    VALUES ($1, $2, $3, $4)
    RETURNING tenant_id, user_id, role, joined_at
)
SELECT m.tenant_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.handle, u.avatar_object_key, u.status AS user_status
FROM inserted AS m
JOIN public.iam_users AS u ON u.id = m.user_id;

-- name: UpsertTenantMember :one
INSERT INTO public.iam_tenant_members (tenant_id, user_id, role, joined_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant_id, user_id) DO UPDATE SET role = EXCLUDED.role
RETURNING *;

-- name: GetTenantMember :one
SELECT m.tenant_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.handle, u.avatar_object_key, u.status AS user_status
FROM public.iam_tenant_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.tenant_id = $1 AND m.user_id = $2;

-- name: ListActiveTenantMemberIDs :many
-- migrationlint:allow-unbounded-list membership filter bounded by caller-provided ID array
SELECT m.user_id
FROM public.iam_tenant_members AS m
JOIN public.iam_tenants AS t ON t.id = m.tenant_id
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.tenant_id = sqlc.arg(tenant_id)
  AND m.user_id = ANY(sqlc.arg(user_ids)::uuid[])
  AND t.status = 'ACTIVE'
  AND u.status = 'ACTIVE';

-- name: ListTenantMembers :many
-- migrationlint:allow-unbounded-list internal single-tenant aggregate member hydration
SELECT m.tenant_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.handle, u.avatar_object_key, u.status AS user_status
FROM public.iam_tenant_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.tenant_id = $1
ORDER BY m.joined_at ASC, m.user_id ASC;

-- name: ListTenantMembersPaginatedFirst :many
SELECT m.tenant_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.handle, u.avatar_object_key, u.status AS user_status
FROM public.iam_tenant_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.tenant_id = sqlc.arg(tenant_id)
  AND (COALESCE(cardinality(sqlc.arg(roles)::text[]), 0) = 0 OR m.role = ANY(sqlc.arg(roles)::text[]))
  AND (
    sqlc.arg(query_like)::text = ''
    OR u.email_normalized LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(u.display_name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR (
      sqlc.arg(handle_like)::text <> ''
      AND u.handle IS NOT NULL
      AND u.handle LIKE '%' || lower(sqlc.arg(handle_like)::text) || '%' ESCAPE '\'
    )
  )
ORDER BY m.joined_at ASC, m.user_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListTenantMembersPaginatedAscSeek :many
SELECT m.tenant_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.handle, u.avatar_object_key, u.status AS user_status
FROM public.iam_tenant_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.tenant_id = sqlc.arg(tenant_id)
  AND (COALESCE(cardinality(sqlc.arg(roles)::text[]), 0) = 0 OR m.role = ANY(sqlc.arg(roles)::text[]))
  AND (
    sqlc.arg(query_like)::text = ''
    OR u.email_normalized LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(u.display_name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR (
      sqlc.arg(handle_like)::text <> ''
      AND u.handle IS NOT NULL
      AND u.handle LIKE '%' || lower(sqlc.arg(handle_like)::text) || '%' ESCAPE '\'
    )
  )
  AND (m.joined_at, m.user_id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_user_id)::uuid)
ORDER BY m.joined_at ASC, m.user_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListTenantMembersPaginatedDescSeek :many
SELECT m.tenant_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.handle, u.avatar_object_key, u.status AS user_status
FROM public.iam_tenant_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.tenant_id = sqlc.arg(tenant_id)
  AND (COALESCE(cardinality(sqlc.arg(roles)::text[]), 0) = 0 OR m.role = ANY(sqlc.arg(roles)::text[]))
  AND (
    sqlc.arg(query_like)::text = ''
    OR u.email_normalized LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(u.display_name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR (
      sqlc.arg(handle_like)::text <> ''
      AND u.handle IS NOT NULL
      AND u.handle LIKE '%' || lower(sqlc.arg(handle_like)::text) || '%' ESCAPE '\'
    )
  )
  AND (m.joined_at, m.user_id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_user_id)::uuid)
ORDER BY m.joined_at DESC, m.user_id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListUserMembershipsFirst :many
SELECT sqlc.embed(m), sqlc.embed(t),
       u.email AS user_email, u.display_name AS user_display_name, u.handle AS user_handle, u.avatar_object_key AS user_avatar_object_key, u.status AS user_status
FROM public.iam_tenant_members AS m
JOIN public.iam_tenants AS t ON t.id = m.tenant_id
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.user_id = sqlc.arg(user_id)
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND (COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0 OR t.status = ANY(sqlc.arg(statuses)::text[]))
  AND (
    NOT sqlc.arg(visible_only)::bool
    OR t.status = 'ACTIVE'
    OR (t.status = 'PENDING_DELETION' AND t.suspended_at IS NULL AND m.role = 'OWNER')
  )
ORDER BY m.joined_at ASC, m.tenant_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListUserMembershipsAscSeek :many
SELECT sqlc.embed(m), sqlc.embed(t),
       u.email AS user_email, u.display_name AS user_display_name, u.handle AS user_handle, u.avatar_object_key AS user_avatar_object_key, u.status AS user_status
FROM public.iam_tenant_members AS m
JOIN public.iam_tenants AS t ON t.id = m.tenant_id
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.user_id = sqlc.arg(user_id)
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND (COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0 OR t.status = ANY(sqlc.arg(statuses)::text[]))
  AND (
    NOT sqlc.arg(visible_only)::bool
    OR t.status = 'ACTIVE'
    OR (t.status = 'PENDING_DELETION' AND t.suspended_at IS NULL AND m.role = 'OWNER')
  )
  AND (m.joined_at, m.tenant_id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY m.joined_at ASC, m.tenant_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListUserMembershipsDescSeek :many
SELECT sqlc.embed(m), sqlc.embed(t),
       u.email AS user_email, u.display_name AS user_display_name, u.handle AS user_handle, u.avatar_object_key AS user_avatar_object_key, u.status AS user_status
FROM public.iam_tenant_members AS m
JOIN public.iam_tenants AS t ON t.id = m.tenant_id
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.user_id = sqlc.arg(user_id)
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND (COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0 OR t.status = ANY(sqlc.arg(statuses)::text[]))
  AND (
    NOT sqlc.arg(visible_only)::bool
    OR t.status = 'ACTIVE'
    OR (t.status = 'PENDING_DELETION' AND t.suspended_at IS NULL AND m.role = 'OWNER')
  )
  AND (m.joined_at, m.tenant_id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY m.joined_at DESC, m.tenant_id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListOwnedActiveTenantIDsInTx :many
-- migrationlint:allow-unbounded-list internal actor-scoped ownership guard inside advisory lock tx
SELECT m.tenant_id
FROM public.iam_tenant_members AS m
JOIN public.iam_tenants AS t ON t.id = m.tenant_id
WHERE m.user_id = sqlc.arg(user_id)
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND m.role = ANY(sqlc.arg(owner_roles)::text[])
  AND t.status <> 'DELETED'
ORDER BY m.joined_at ASC, m.tenant_id ASC;

-- name: CountTenantMembersByRole :one
SELECT count(*) FROM public.iam_tenant_members
WHERE tenant_id = $1 AND role = $2;

-- name: UpdateTenantMemberRole :one
WITH updated AS (
    UPDATE public.iam_tenant_members SET role = sqlc.arg(role)
    WHERE tenant_id = sqlc.arg(tenant_id) AND user_id = sqlc.arg(user_id)
    RETURNING tenant_id, user_id, role, joined_at
)
SELECT m.tenant_id, m.user_id, m.role, joined_at,
       u.email, u.display_name, u.handle, u.avatar_object_key, u.status AS user_status
FROM updated AS m
JOIN public.iam_users AS u ON u.id = m.user_id;

-- name: DeleteTenantMember :one
DELETE FROM public.iam_tenant_members
WHERE tenant_id = $1 AND user_id = $2
RETURNING *;

-- name: ListExpiredPendingDeletionTenantsFirst :many
SELECT id, delete_after
FROM public.iam_tenants
WHERE status = 'PENDING_DELETION'
  AND delete_after IS NOT NULL
  AND delete_after <= sqlc.arg(now_at)::timestamptz
ORDER BY delete_after ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListExpiredPendingDeletionTenantsSeek :many
SELECT id, delete_after
FROM public.iam_tenants
WHERE status = 'PENDING_DELETION'
  AND delete_after IS NOT NULL
  AND delete_after <= sqlc.arg(now_at)::timestamptz
  AND (delete_after, id) > (sqlc.arg(cursor_delete_after)::timestamptz, sqlc.arg(cursor_tenant_id)::uuid)
ORDER BY delete_after ASC, id ASC
LIMIT sqlc.arg(page_limit);
