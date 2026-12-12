-- name: SetActorID :exec
SELECT set_config('app.actor_id', sqlc.arg(actor_id)::text, true);

-- name: LockTeamOwner :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:team_owner:' || sqlc.arg(owner_id)::text, 0));

-- name: LockTeamLifecycle :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:team_lifecycle:' || sqlc.arg(team_id)::text, 0));

-- name: LockInstanceBootstrap :exec
SELECT pg_advisory_xact_lock(hashtextextended('memoh:iam:instance_bootstrap', 0));

-- name: GetInstanceState :one
SELECT singleton, default_team_id, initialized_at
FROM public.iam_instance_state
WHERE singleton = TRUE;

-- name: InsertInstanceState :one
INSERT INTO public.iam_instance_state (singleton, default_team_id, initialized_at)
VALUES (TRUE, sqlc.arg(default_team_id)::uuid, sqlc.arg(initialized_at)::timestamptz)
RETURNING singleton, default_team_id, initialized_at;

-- name: SetAPIKeySHA256 :exec
SELECT set_config('app.api_key_sha256', encode(sqlc.arg(token_sha256)::bytea, 'hex'), true);

-- name: SetInviteTokenSHA256 :exec
SELECT set_config('app.invite_token_sha256', encode(sqlc.arg(token_sha256)::bytea, 'hex'), true);

-- name: InsertUser :one
INSERT INTO public.iam_users (id, email, email_normalized, display_name, status, locale, created_at)
VALUES (sqlc.arg(id), sqlc.arg(email), lower(btrim(sqlc.arg(email)::text)), sqlc.arg(display_name),
        coalesce(nullif(sqlc.arg(status)::text, ''), 'ACTIVE'),
        coalesce(nullif(sqlc.arg(locale)::text, ''), 'en-US'), sqlc.arg(created_at))
RETURNING *;

-- name: UpdateUserProfile :one
UPDATE public.iam_users
SET display_name = $2,
    locale = $3,
    updated_at = $4
WHERE id = $1 AND status = 'ACTIVE'
RETURNING id, email, email_normalized, display_name, status, locale, last_team_id, credentials_revoked_at, created_at, updated_at;

-- name: UpdateUserLastTeamID :exec
UPDATE public.iam_users
SET last_team_id = sqlc.narg(last_team_id)::uuid
WHERE id = sqlc.arg(id)::uuid
  AND status = 'ACTIVE'
  AND last_team_id IS DISTINCT FROM sqlc.narg(last_team_id)::uuid;

-- name: ClearUserLastTeamIfNotMember :exec
UPDATE public.iam_users AS u
SET last_team_id = NULL
WHERE u.id = sqlc.arg(user_id)::uuid
  AND u.id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND u.last_team_id = sqlc.arg(team_id)::uuid
  AND NOT EXISTS (
      SELECT 1 FROM public.iam_team_members AS m
      WHERE m.team_id = sqlc.arg(team_id)::uuid
        AND m.user_id = u.id
  );

-- name: UpdateUserStatus :one
UPDATE public.iam_users
SET status = sqlc.arg(status),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
RETURNING id, email, email_normalized, display_name, status, locale, last_team_id, credentials_revoked_at, created_at, updated_at;

-- name: GetUserByID :one
SELECT id, email, email_normalized, display_name, status, locale, last_team_id, credentials_revoked_at, created_at, updated_at FROM public.iam_users WHERE id = $1;

-- name: ListUsersByIDs :many
-- migrationlint:allow-unbounded-list batch hydration bounded by caller-provided ID array
SELECT id, email, email_normalized, display_name, status, locale, last_team_id, credentials_revoked_at, created_at, updated_at FROM public.iam_users WHERE id = ANY(sqlc.arg(ids)::uuid[]);

-- name: SearchTeamsDirectory :many
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at FROM public.iam_teams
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
SELECT id, email, email_normalized, display_name, status, locale, last_team_id, credentials_revoked_at, created_at, updated_at FROM public.iam_users WHERE email_normalized = $1;

-- name: ListUsersByNormalizedEmails :many
-- migrationlint:allow-unbounded-list batch hydration bounded by caller-provided email array
SELECT id, email, email_normalized, display_name, status, locale, last_team_id, credentials_revoked_at, created_at, updated_at FROM public.iam_users WHERE email_normalized = ANY(sqlc.arg(emails)::text[]);

-- name: HasActiveUserByNormalizedEmail :one
SELECT EXISTS (
    SELECT 1
    FROM public.iam_users
    WHERE email_normalized = sqlc.arg(email_normalized)
      AND status = 'ACTIVE'
);

-- name: ListTeamsBySlugs :many
-- migrationlint:allow-unbounded-list batch hydration bounded by caller-provided slug array
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at FROM public.iam_teams
WHERE status <> 'DELETED'
  AND slug = ANY(sqlc.arg(slugs)::text[])
ORDER BY created_at DESC, id DESC;

-- name: InsertTeam :one
INSERT INTO public.iam_teams (id, slug, display_name, created_by, created_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetTeamByID :one
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at FROM public.iam_teams
WHERE id = $1;

-- name: GetTeamWithMemberRole :one
SELECT t.id, t.slug, t.display_name, t.status, t.suspended_at, t.delete_after,
       t.created_by, t.created_at, t.updated_at,
       coalesce(m.role, '')::text AS member_role
FROM public.iam_teams AS t
LEFT JOIN public.iam_team_members AS m
       ON m.team_id = t.id AND m.user_id = sqlc.arg(user_id)::uuid
WHERE t.id = sqlc.arg(team_id)::uuid;

-- name: GetTeamForUpdate :one
-- FOR NO KEY UPDATE serializes all team mutations while remaining compatible with FOR KEY SHARE
-- acquired by referencing foreign keys (such as public.iam_users.last_team_id), preventing AB-BA deadlocks.
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at FROM public.iam_teams
WHERE id = $1
FOR NO KEY UPDATE;

-- name: UpdateTeamStatus :one
UPDATE public.iam_teams
SET status = sqlc.arg(status), delete_after = sqlc.narg(delete_after), updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: UpdateTeamSuspension :one
UPDATE public.iam_teams
SET suspended_at = sqlc.narg(suspended_at)::timestamptz,
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE id = sqlc.arg(id)
  AND status <> 'DELETED'
RETURNING *;

-- name: UpdateTeamProfile :one
UPDATE public.iam_teams
SET display_name = sqlc.arg(display_name),
    slug = sqlc.arg(slug),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: InsertTeamMember :one
WITH inserted AS (
    INSERT INTO public.iam_team_members (team_id, user_id, role, joined_at)
    VALUES ($1, $2, $3, $4)
    RETURNING team_id, user_id, role, joined_at
)
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.status AS user_status
FROM inserted AS m
JOIN public.iam_users AS u ON u.id = m.user_id;

-- name: UpsertTeamMember :one
INSERT INTO public.iam_team_members (team_id, user_id, role, joined_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (team_id, user_id) DO UPDATE SET role = EXCLUDED.role
RETURNING *;

-- name: GetTeamMember :one
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.status AS user_status
FROM public.iam_team_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.team_id = $1 AND m.user_id = $2;

-- name: ListTeamMembers :many
-- migrationlint:allow-unbounded-list internal single-team aggregate member hydration
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.status AS user_status
FROM public.iam_team_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.team_id = $1
ORDER BY m.joined_at ASC, m.user_id ASC;

-- name: ListTeamMembersPaginatedFirst :many
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.status AS user_status
FROM public.iam_team_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.team_id = sqlc.arg(team_id)
  AND (COALESCE(cardinality(sqlc.arg(roles)::text[]), 0) = 0 OR m.role = ANY(sqlc.arg(roles)::text[]))
  AND (
    sqlc.arg(query_like)::text = ''
    OR u.email_normalized LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(u.display_name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
ORDER BY m.joined_at ASC, m.user_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListTeamMembersPaginatedAscSeek :many
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.status AS user_status
FROM public.iam_team_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.team_id = sqlc.arg(team_id)
  AND (COALESCE(cardinality(sqlc.arg(roles)::text[]), 0) = 0 OR m.role = ANY(sqlc.arg(roles)::text[]))
  AND (
    sqlc.arg(query_like)::text = ''
    OR u.email_normalized LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(u.display_name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (m.joined_at, m.user_id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_user_id)::uuid)
ORDER BY m.joined_at ASC, m.user_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListTeamMembersPaginatedDescSeek :many
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.status AS user_status
FROM public.iam_team_members AS m
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.team_id = sqlc.arg(team_id)
  AND (COALESCE(cardinality(sqlc.arg(roles)::text[]), 0) = 0 OR m.role = ANY(sqlc.arg(roles)::text[]))
  AND (
    sqlc.arg(query_like)::text = ''
    OR u.email_normalized LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
    OR lower(u.display_name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (m.joined_at, m.user_id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_user_id)::uuid)
ORDER BY m.joined_at DESC, m.user_id DESC
LIMIT sqlc.arg(page_limit);

-- name: GetUserTeamMembership :one
SELECT sqlc.embed(m), sqlc.embed(t),
       u.email AS user_email, u.display_name AS user_display_name, u.status AS user_status
FROM public.iam_team_members AS m
JOIN public.iam_teams AS t ON t.id = m.team_id
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.user_id = sqlc.arg(user_id)
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND m.team_id = sqlc.arg(team_id);

-- name: ListUserMembershipsFirst :many
SELECT sqlc.embed(m), sqlc.embed(t),
       u.email AS user_email, u.display_name AS user_display_name, u.status AS user_status
FROM public.iam_team_members AS m
JOIN public.iam_teams AS t ON t.id = m.team_id
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.user_id = sqlc.arg(user_id)
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND (COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0 OR t.status = ANY(sqlc.arg(statuses)::text[]))
  AND (
    NOT sqlc.arg(visible_only)::bool
    OR t.status = 'ACTIVE'
    OR (t.status = 'PENDING_DELETION' AND t.suspended_at IS NULL AND m.role = 'OWNER')
  )
ORDER BY m.joined_at ASC, m.team_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListUserMembershipsAscSeek :many
SELECT sqlc.embed(m), sqlc.embed(t),
       u.email AS user_email, u.display_name AS user_display_name, u.status AS user_status
FROM public.iam_team_members AS m
JOIN public.iam_teams AS t ON t.id = m.team_id
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.user_id = sqlc.arg(user_id)
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND (COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0 OR t.status = ANY(sqlc.arg(statuses)::text[]))
  AND (
    NOT sqlc.arg(visible_only)::bool
    OR t.status = 'ACTIVE'
    OR (t.status = 'PENDING_DELETION' AND t.suspended_at IS NULL AND m.role = 'OWNER')
  )
  AND (m.joined_at, m.team_id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY m.joined_at ASC, m.team_id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListUserMembershipsDescSeek :many
SELECT sqlc.embed(m), sqlc.embed(t),
       u.email AS user_email, u.display_name AS user_display_name, u.status AS user_status
FROM public.iam_team_members AS m
JOIN public.iam_teams AS t ON t.id = m.team_id
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.user_id = sqlc.arg(user_id)
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND (COALESCE(cardinality(sqlc.arg(statuses)::text[]), 0) = 0 OR t.status = ANY(sqlc.arg(statuses)::text[]))
  AND (
    NOT sqlc.arg(visible_only)::bool
    OR t.status = 'ACTIVE'
    OR (t.status = 'PENDING_DELETION' AND t.suspended_at IS NULL AND m.role = 'OWNER')
  )
  AND (m.joined_at, m.team_id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY m.joined_at DESC, m.team_id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListOwnedActiveTeamIDsInTx :many
-- migrationlint:allow-unbounded-list internal actor-scoped ownership guard inside advisory lock tx
SELECT m.team_id
FROM public.iam_team_members AS m
JOIN public.iam_teams AS t ON t.id = m.team_id
WHERE m.user_id = sqlc.arg(user_id)
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND m.role = ANY(sqlc.arg(owner_roles)::text[])
  AND t.status <> 'DELETED'
ORDER BY m.joined_at ASC, m.team_id ASC;

-- name: CountTeamMembersByRole :one
SELECT count(*) FROM public.iam_team_members
WHERE team_id = $1 AND role = $2;

-- name: UpdateTeamMemberRole :one
WITH updated AS (
    UPDATE public.iam_team_members SET role = sqlc.arg(role)
    WHERE team_id = sqlc.arg(team_id) AND user_id = sqlc.arg(user_id)
    RETURNING team_id, user_id, role, joined_at
)
SELECT m.team_id, m.user_id, m.role, joined_at,
       u.email, u.display_name, u.status AS user_status
FROM updated AS m
JOIN public.iam_users AS u ON u.id = m.user_id;

-- name: DeleteTeamMember :one
DELETE FROM public.iam_team_members
WHERE team_id = $1 AND user_id = $2
RETURNING *;

-- name: ListExpiredPendingDeletionTeamsFirst :many
SELECT id, delete_after
FROM public.iam_teams
WHERE status = 'PENDING_DELETION'
  AND delete_after IS NOT NULL
  AND delete_after <= sqlc.arg(now_at)::timestamptz
ORDER BY delete_after ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: ListExpiredPendingDeletionTeamsSeek :many
SELECT id, delete_after
FROM public.iam_teams
WHERE status = 'PENDING_DELETION'
  AND delete_after IS NOT NULL
  AND delete_after <= sqlc.arg(now_at)::timestamptz
  AND (delete_after, id) > (sqlc.arg(cursor_delete_after)::timestamptz, sqlc.arg(cursor_team_id)::uuid)
ORDER BY delete_after ASC, id ASC
LIMIT sqlc.arg(page_limit);
