-- name: InsertTenantInvitation :one
INSERT INTO public.iam_tenant_invitations (id, tenant_id, email_normalized, role, token_sha256,
                                  invited_by_user_id, status, expires_at, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, 'PENDING', $7, $8, $8)
RETURNING id, tenant_id, email_normalized, role, invited_by_user_id, status, expires_at,
          accepted_by_user_id, accepted_at, created_at, updated_at;

-- name: DiscoverTenantInvitationByHash :one
SELECT id, tenant_id, email_normalized, role, invited_by_user_id, status, expires_at,
       accepted_by_user_id, accepted_at, created_at, updated_at
FROM public.iam_tenant_invitations
WHERE token_sha256 = sqlc.arg(token_sha256)
  AND (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NULL
  AND token_sha256 = (SELECT decode(NULLIF(current_setting('app.invite_token_sha256', true), ''), 'hex'));

-- name: GetTenantInvitationForUpdate :one
SELECT id, tenant_id, email_normalized, role, invited_by_user_id, status, expires_at,
       accepted_by_user_id, accepted_at, created_at, updated_at
FROM public.iam_tenant_invitations
WHERE tenant_id = sqlc.arg(tenant_id) AND token_sha256 = sqlc.arg(token_sha256)
FOR UPDATE;

-- name: RespondTenantInvitation :one
UPDATE public.iam_tenant_invitations AS inv
SET status = CASE WHEN sqlc.arg(accept)::bool THEN 'ACCEPTED' ELSE 'REVOKED' END,
    accepted_by_user_id = CASE WHEN sqlc.arg(accept)::bool THEN u.id ELSE NULL END,
    accepted_at = CASE WHEN sqlc.arg(accept)::bool THEN sqlc.arg(at)::timestamptz ELSE NULL END,
    updated_at = sqlc.arg(at)::timestamptz
FROM public.iam_users AS u
WHERE inv.id = sqlc.arg(id) AND inv.tenant_id = sqlc.arg(tenant_id)
  AND inv.status = 'PENDING' AND inv.expires_at > sqlc.arg(at)::timestamptz
  AND u.id = sqlc.arg(user_id) AND u.status = 'ACTIVE' AND u.email_normalized = inv.email_normalized
RETURNING inv.id, inv.tenant_id, inv.email_normalized, inv.role, inv.invited_by_user_id, inv.status, inv.expires_at,
          inv.accepted_by_user_id, inv.accepted_at, inv.created_at, inv.updated_at;

-- name: RevokeTenantInvitation :one
UPDATE public.iam_tenant_invitations
SET status = 'REVOKED',
    updated_at = now()
WHERE id = sqlc.arg(id) AND tenant_id = sqlc.arg(tenant_id) AND status = 'PENDING'
RETURNING id, tenant_id, email_normalized, role, invited_by_user_id, status, expires_at,
          accepted_by_user_id, accepted_at, created_at, updated_at;

-- name: HasActivePendingTenantInvitation :one
SELECT EXISTS (
    SELECT 1
    FROM public.iam_tenant_invitations
    WHERE tenant_id = sqlc.arg(tenant_id)
      AND email_normalized = lower(btrim(sqlc.arg(email_normalized)::text))
      AND status = 'PENDING'
      AND expires_at > sqlc.arg(now)::timestamptz
);

-- name: GetTenantInvitationByIDForUpdate :one
SELECT id, tenant_id, email_normalized, role, invited_by_user_id, status, expires_at,
       accepted_by_user_id, accepted_at, created_at, updated_at
FROM public.iam_tenant_invitations
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
FOR UPDATE;

-- name: RotatePendingTenantInvitation :one
UPDATE public.iam_tenant_invitations
SET token_sha256 = sqlc.arg(token_sha256),
    expires_at = sqlc.arg(expires_at)::timestamptz,
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE id = sqlc.arg(id)
  AND tenant_id = sqlc.arg(tenant_id)
  AND status = 'PENDING'
  AND expires_at > sqlc.arg(updated_at)::timestamptz
RETURNING id, tenant_id, email_normalized, role, invited_by_user_id, status, expires_at,
          accepted_by_user_id, accepted_at, created_at, updated_at;

-- name: ListTenantInvitationsFirst :many
SELECT id, tenant_id, email_normalized, role, invited_by_user_id, status, expires_at,
       accepted_by_user_id, accepted_at, created_at, updated_at
FROM public.iam_tenant_invitations
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
    COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0
    OR ('EXPIRED' = ANY(sqlc.arg(statuses)::text[]) AND (status = 'EXPIRED' OR (status = 'PENDING' AND expires_at <= sqlc.arg(now)::timestamptz)))
    OR ('PENDING' = ANY(sqlc.arg(statuses)::text[]) AND status = 'PENDING' AND expires_at > sqlc.arg(now)::timestamptz)
    OR (status IN ('ACCEPTED', 'REVOKED') AND status = ANY(sqlc.arg(statuses)::text[]))
  )
  AND (
    sqlc.arg(query_like)::text = ''
    OR email_normalized LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListTenantInvitationsDescSeek :many
SELECT id, tenant_id, email_normalized, role, invited_by_user_id, status, expires_at,
       accepted_by_user_id, accepted_at, created_at, updated_at
FROM public.iam_tenant_invitations
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
    COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0
    OR ('EXPIRED' = ANY(sqlc.arg(statuses)::text[]) AND (status = 'EXPIRED' OR (status = 'PENDING' AND expires_at <= sqlc.arg(now)::timestamptz)))
    OR ('PENDING' = ANY(sqlc.arg(statuses)::text[]) AND status = 'PENDING' AND expires_at > sqlc.arg(now)::timestamptz)
    OR (status IN ('ACCEPTED', 'REVOKED') AND status = ANY(sqlc.arg(statuses)::text[]))
  )
  AND (
    sqlc.arg(query_like)::text = ''
    OR email_normalized LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListTenantInvitationsAscSeek :many
SELECT id, tenant_id, email_normalized, role, invited_by_user_id, status, expires_at,
       accepted_by_user_id, accepted_at, created_at, updated_at
FROM public.iam_tenant_invitations
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
    COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0
    OR ('EXPIRED' = ANY(sqlc.arg(statuses)::text[]) AND (status = 'EXPIRED' OR (status = 'PENDING' AND expires_at <= sqlc.arg(now)::timestamptz)))
    OR ('PENDING' = ANY(sqlc.arg(statuses)::text[]) AND status = 'PENDING' AND expires_at > sqlc.arg(now)::timestamptz)
    OR (status IN ('ACCEPTED', 'REVOKED') AND status = ANY(sqlc.arg(statuses)::text[]))
  )
  AND (
    sqlc.arg(query_like)::text = ''
    OR email_normalized LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: CreateTenantAPIKey :one
INSERT INTO public.iam_tenant_api_keys (id, tenant_id, name, key_prefix, token_sha256, scopes, environment,
                               created_by_user_id, expires_at, created_at)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(name), sqlc.arg(key_prefix), sqlc.arg(token_sha256),
        sqlc.arg(scopes), coalesce(nullif(sqlc.arg(environment)::text, ''), 'live'),
        sqlc.arg(created_by_user_id), sqlc.narg(expires_at), sqlc.arg(created_at))
RETURNING id, tenant_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
          rotated_from_id, last_used_at, revoked_at, created_at;

-- name: ListTenantAPIKeysFirst :many
SELECT id, tenant_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM public.iam_tenant_api_keys
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
    COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0
    OR ('REVOKED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NOT NULL)
    OR ('EXPIRED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL AND (
      (expires_at IS NOT NULL AND expires_at <= sqlc.arg(now)::timestamptz)
      OR (grace_ends_at IS NOT NULL AND grace_ends_at <= sqlc.arg(now)::timestamptz)
    ))
    OR ('ACTIVE' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL
      AND (expires_at IS NULL OR expires_at > sqlc.arg(now)::timestamptz)
      AND (grace_ends_at IS NULL OR grace_ends_at > sqlc.arg(now)::timestamptz))
  )
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(key_prefix) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListTenantAPIKeysDescSeek :many
SELECT id, tenant_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM public.iam_tenant_api_keys
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
    COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0
    OR ('REVOKED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NOT NULL)
    OR ('EXPIRED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL AND (
      (expires_at IS NOT NULL AND expires_at <= sqlc.arg(now)::timestamptz)
      OR (grace_ends_at IS NOT NULL AND grace_ends_at <= sqlc.arg(now)::timestamptz)
    ))
    OR ('ACTIVE' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL
      AND (expires_at IS NULL OR expires_at > sqlc.arg(now)::timestamptz)
      AND (grace_ends_at IS NULL OR grace_ends_at > sqlc.arg(now)::timestamptz))
  )
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(key_prefix) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListTenantAPIKeysAscSeek :many
SELECT id, tenant_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM public.iam_tenant_api_keys
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
    COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0
    OR ('REVOKED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NOT NULL)
    OR ('EXPIRED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL AND (
      (expires_at IS NOT NULL AND expires_at <= sqlc.arg(now)::timestamptz)
      OR (grace_ends_at IS NOT NULL AND grace_ends_at <= sqlc.arg(now)::timestamptz)
    ))
    OR ('ACTIVE' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL
      AND (expires_at IS NULL OR expires_at > sqlc.arg(now)::timestamptz)
      AND (grace_ends_at IS NULL OR grace_ends_at > sqlc.arg(now)::timestamptz))
  )
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(key_prefix) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: GetTenantAPIKeyByHash :one
SELECT id, tenant_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM public.iam_tenant_api_keys
WHERE token_sha256 = sqlc.arg(token_sha256)
  AND (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NULL
  AND token_sha256 = (SELECT decode(NULLIF(current_setting('app.api_key_sha256', true), ''), 'hex'));

-- name: GetTenantAPIKeyForUpdate :one
SELECT id, tenant_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM public.iam_tenant_api_keys
WHERE id = $1 AND tenant_id = $2
FOR UPDATE;

-- name: RotateTenantAPIKey :one
-- The predecessor update serializes rotations and allows exactly one successor.
WITH predecessor AS (
    UPDATE public.iam_tenant_api_keys AS old SET grace_ends_at = sqlc.arg(grace_ends_at)::timestamptz
    WHERE old.id = sqlc.arg(old_id)::uuid AND old.tenant_id = sqlc.arg(tenant_id)::uuid
      AND old.revoked_at IS NULL AND old.grace_ends_at IS NULL
      AND (old.expires_at IS NULL OR old.expires_at > sqlc.arg(at)::timestamptz)
    RETURNING old.id, old.tenant_id, old.name, old.scopes, old.environment, old.expires_at, old.token_sha256
), successor AS (
    INSERT INTO public.iam_tenant_api_keys (id, tenant_id, name, key_prefix, token_sha256, scopes, environment,
                                   created_by_user_id, expires_at, rotated_from_id, created_at)
    SELECT sqlc.arg(new_id)::uuid, p.tenant_id, p.name, sqlc.arg(key_prefix)::text, sqlc.arg(token_sha256)::bytea,
           p.scopes, p.environment, sqlc.arg(created_by_user_id)::uuid, p.expires_at, p.id, sqlc.arg(at)::timestamptz
    FROM predecessor AS p
    RETURNING id, tenant_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
              rotated_from_id, last_used_at, revoked_at, created_at
)
SELECT s.id, s.tenant_id, s.name, s.key_prefix, s.scopes, s.environment, s.created_by_user_id, s.expires_at,
       s.grace_ends_at, s.rotated_from_id, s.last_used_at, s.revoked_at, s.created_at, p.token_sha256 AS old_sha256
FROM successor AS s JOIN predecessor AS p ON p.id = s.rotated_from_id;

-- name: RevokeTenantAPIKey :one
UPDATE public.iam_tenant_api_keys SET revoked_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND tenant_id = sqlc.arg(tenant_id) AND revoked_at IS NULL
RETURNING token_sha256;

-- name: RevokeAllTenantAPIKeys :many
UPDATE public.iam_tenant_api_keys
SET revoked_at = sqlc.arg(revoked_at)::timestamptz
WHERE tenant_id = sqlc.arg(tenant_id)
  AND revoked_at IS NULL
RETURNING token_sha256;

-- name: TouchTenantAPIKey :execrows
UPDATE public.iam_tenant_api_keys SET last_used_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND tenant_id = sqlc.arg(tenant_id) AND revoked_at IS NULL
  AND (expires_at IS NULL OR expires_at > sqlc.arg(at)::timestamptz)
  AND (grace_ends_at IS NULL OR grace_ends_at > sqlc.arg(at)::timestamptz)
  AND (last_used_at IS NULL OR (last_used_at < sqlc.arg(at)::timestamptz AND last_used_at <= sqlc.arg(cutoff)::timestamptz));

-- name: CreatePAT :one
INSERT INTO public.iam_personal_access_tokens (id, user_id, name, token_prefix, token_sha256, scopes, scoped_tenant_id,
                                        environment, expires_at, created_at)
VALUES (sqlc.arg(id), sqlc.arg(user_id), sqlc.arg(name), sqlc.arg(token_prefix), sqlc.arg(token_sha256),
        sqlc.arg(scopes), sqlc.narg(scoped_tenant_id), coalesce(nullif(sqlc.arg(environment)::text, ''), 'live'),
        sqlc.arg(expires_at), sqlc.arg(created_at))
RETURNING id, user_id, name, token_prefix, scopes, scoped_tenant_id, environment, expires_at, grace_ends_at,
          rotated_from_id, last_used_at, revoked_at, created_at;

-- name: ListPATsFirst :many
SELECT id, user_id, name, token_prefix, scopes, scoped_tenant_id, environment, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM public.iam_personal_access_tokens
WHERE user_id = sqlc.arg(user_id)
  AND (
    COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0
    OR ('REVOKED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NOT NULL)
    OR ('EXPIRED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL AND (
      expires_at <= sqlc.arg(now)::timestamptz
      OR (grace_ends_at IS NOT NULL AND grace_ends_at <= sqlc.arg(now)::timestamptz)
    ))
    OR ('ACTIVE' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL
      AND expires_at > sqlc.arg(now)::timestamptz
      AND (grace_ends_at IS NULL OR grace_ends_at > sqlc.arg(now)::timestamptz))
  )
  AND (sqlc.narg(scoped_tenant_id)::uuid IS NULL OR scoped_tenant_id = sqlc.narg(scoped_tenant_id)::uuid)
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(token_prefix) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListPATsDescSeek :many
SELECT id, user_id, name, token_prefix, scopes, scoped_tenant_id, environment, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM public.iam_personal_access_tokens
WHERE user_id = sqlc.arg(user_id)
  AND (
    COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0
    OR ('REVOKED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NOT NULL)
    OR ('EXPIRED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL AND (
      expires_at <= sqlc.arg(now)::timestamptz
      OR (grace_ends_at IS NOT NULL AND grace_ends_at <= sqlc.arg(now)::timestamptz)
    ))
    OR ('ACTIVE' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL
      AND expires_at > sqlc.arg(now)::timestamptz
      AND (grace_ends_at IS NULL OR grace_ends_at > sqlc.arg(now)::timestamptz))
  )
  AND (sqlc.narg(scoped_tenant_id)::uuid IS NULL OR scoped_tenant_id = sqlc.narg(scoped_tenant_id)::uuid)
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(token_prefix) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListPATsAscSeek :many
SELECT id, user_id, name, token_prefix, scopes, scoped_tenant_id, environment, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM public.iam_personal_access_tokens
WHERE user_id = sqlc.arg(user_id)
  AND (
    COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0
    OR ('REVOKED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NOT NULL)
    OR ('EXPIRED' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL AND (
      expires_at <= sqlc.arg(now)::timestamptz
      OR (grace_ends_at IS NOT NULL AND grace_ends_at <= sqlc.arg(now)::timestamptz)
    ))
    OR ('ACTIVE' = ANY(sqlc.arg(statuses)::text[]) AND revoked_at IS NULL
      AND expires_at > sqlc.arg(now)::timestamptz
      AND (grace_ends_at IS NULL OR grace_ends_at > sqlc.arg(now)::timestamptz))
  )
  AND (sqlc.narg(scoped_tenant_id)::uuid IS NULL OR scoped_tenant_id = sqlc.narg(scoped_tenant_id)::uuid)
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(token_prefix) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: ResolvePAT :one
SELECT p.id, p.user_id, p.scopes, p.scoped_tenant_id, p.expires_at, p.grace_ends_at, p.last_used_at, p.revoked_at,
       u.status AS user_status
FROM public.iam_personal_access_tokens AS p
JOIN public.iam_users AS u ON u.id = p.user_id
WHERE p.token_sha256 = $1;

-- name: ResolvePATWithTenant :one
SELECT p.id, p.user_id, p.scopes, p.scoped_tenant_id, p.expires_at, p.grace_ends_at, p.last_used_at, p.revoked_at,
       u.status AS user_status,
       coalesce(t.status, '')::text AS tenant_status,
       t.suspended_at AS tenant_suspended_at,
       coalesce(m.role, '')::text AS tenant_role
FROM public.iam_personal_access_tokens AS p
JOIN public.iam_users AS u ON u.id = p.user_id
LEFT JOIN public.iam_tenants AS t ON t.id = sqlc.arg(tenant_id)
LEFT JOIN public.iam_tenant_members AS m ON m.tenant_id = sqlc.arg(tenant_id) AND m.user_id = p.user_id
WHERE p.token_sha256 = sqlc.arg(token_sha256);

-- name: ResolveTenantAPIKey :one
SELECT k.id, k.tenant_id, k.name, k.key_prefix, k.scopes, k.environment, k.created_by_user_id,
       k.expires_at, k.grace_ends_at, k.rotated_from_id, k.last_used_at, k.revoked_at, k.created_at,
       t.status AS tenant_status,
       t.suspended_at AS tenant_suspended_at
FROM public.iam_tenant_api_keys AS k
JOIN public.iam_tenants AS t ON t.id = k.tenant_id
WHERE k.tenant_id = $1 AND k.token_sha256 = $2;

-- name: ResolveMemberCredential :one
WITH credential AS (
    SELECT k.created_by_user_id AS user_id, k.scopes, k.expires_at, k.grace_ends_at, k.revoked_at
    FROM public.iam_tenant_api_keys AS k
    WHERE sqlc.arg(kind)::text = 'tenant_api_key' AND k.id = sqlc.arg(credential_id)::uuid
      AND k.tenant_id = sqlc.arg(tenant_id)::uuid AND k.environment = sqlc.arg(environment)::text
    UNION ALL
    SELECT p.user_id, p.scopes, p.expires_at, p.grace_ends_at, p.revoked_at
    FROM public.iam_personal_access_tokens AS p
    WHERE sqlc.arg(kind)::text = 'pat' AND p.id = sqlc.arg(credential_id)::uuid
      AND (p.scoped_tenant_id IS NULL OR p.scoped_tenant_id = sqlc.arg(tenant_id)::uuid)
      AND p.environment = sqlc.arg(environment)::text
    UNION ALL
    SELECT s.user_id, NULL::text[], s.expires_at, NULL::timestamptz, s.revoked_at
    FROM public.iam_sessions AS s
    WHERE sqlc.arg(kind)::text = 'session' AND s.id = sqlc.arg(credential_id)::uuid
)
SELECT m.role, c.scopes, c.expires_at, c.grace_ends_at, c.revoked_at
FROM credential AS c
JOIN public.iam_users AS u ON u.id = c.user_id
JOIN public.iam_tenant_members AS m ON m.user_id = c.user_id AND m.tenant_id = sqlc.arg(tenant_id)::uuid
JOIN public.iam_tenants AS t ON t.id = m.tenant_id
WHERE c.user_id = sqlc.arg(member_id)::uuid AND u.status = 'ACTIVE'
  AND t.status = 'ACTIVE' AND t.suspended_at IS NULL;

-- name: GetPATForUpdate :one
SELECT id, user_id, name, token_prefix, scopes, scoped_tenant_id, environment, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM public.iam_personal_access_tokens WHERE id = $1 AND user_id = $2 FOR UPDATE;

-- name: RotatePAT :one
WITH predecessor AS (
    UPDATE public.iam_personal_access_tokens AS old SET grace_ends_at = sqlc.arg(grace_ends_at)::timestamptz
    WHERE old.id = sqlc.arg(old_id)::uuid AND old.user_id = sqlc.arg(user_id)::uuid
      AND old.revoked_at IS NULL AND old.grace_ends_at IS NULL AND old.expires_at > sqlc.arg(at)::timestamptz
    RETURNING old.id, old.user_id, old.name, old.scopes, old.environment, old.scoped_tenant_id, old.expires_at, old.token_sha256
), successor AS (
    INSERT INTO public.iam_personal_access_tokens (id, user_id, name, token_prefix, token_sha256, scopes, scoped_tenant_id,
                                            environment, expires_at, rotated_from_id, created_at)
    SELECT sqlc.arg(new_id)::uuid, p.user_id, p.name, sqlc.arg(token_prefix)::text, sqlc.arg(token_sha256)::bytea,
           p.scopes, p.scoped_tenant_id, p.environment, p.expires_at, p.id, sqlc.arg(at)::timestamptz
    FROM predecessor AS p
    RETURNING id, user_id, name, token_prefix, scopes, scoped_tenant_id, environment, expires_at, grace_ends_at,
              rotated_from_id, last_used_at, revoked_at, created_at
)
SELECT s.id, s.user_id, s.name, s.token_prefix, s.scopes, s.scoped_tenant_id, s.environment, s.expires_at,
       s.grace_ends_at, s.rotated_from_id, s.last_used_at, s.revoked_at, s.created_at, p.token_sha256 AS old_sha256
FROM successor AS s JOIN predecessor AS p ON p.id = s.rotated_from_id;

-- name: RevokePAT :one
UPDATE public.iam_personal_access_tokens SET revoked_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id) AND revoked_at IS NULL
RETURNING token_sha256;

-- name: RevokeAllUserPATs :many
UPDATE public.iam_personal_access_tokens SET revoked_at = sqlc.arg(at)::timestamptz
WHERE user_id = sqlc.arg(user_id) AND revoked_at IS NULL
RETURNING token_sha256;

-- name: TouchPAT :execrows
UPDATE public.iam_personal_access_tokens SET last_used_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id) AND revoked_at IS NULL
  AND expires_at > sqlc.arg(at)::timestamptz AND (grace_ends_at IS NULL OR grace_ends_at > sqlc.arg(at)::timestamptz)
  AND (last_used_at IS NULL OR (last_used_at < sqlc.arg(at)::timestamptz AND last_used_at <= sqlc.arg(cutoff)::timestamptz));
