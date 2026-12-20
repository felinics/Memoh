-- name: InsertInboxItem :one
INSERT INTO public.notif_inbox_items (
    created_at,
    id,
    recipient_user_id,
    scope_tenant_id,
    category,
    severity,
    locale,
    title,
    body,
    template_id,
    template_params,
    action_path,
    read_at,
    dedup_key
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
ON CONFLICT (recipient_user_id, dedup_key) WHERE dedup_key IS NOT NULL DO NOTHING
RETURNING
    created_at,
    id,
    recipient_user_id,
    scope_tenant_id,
    category,
    severity,
    locale,
    title,
    body,
    template_id,
    template_params,
    action_path,
    read_at,
    dedup_key;

-- name: GetInboxItemByDedupKey :one
SELECT
    created_at,
    id,
    recipient_user_id,
    scope_tenant_id,
    category,
    severity,
    locale,
    title,
    body,
    template_id,
    template_params,
    action_path,
    read_at,
    dedup_key
FROM public.notif_inbox_items
WHERE recipient_user_id = $1
  AND dedup_key = $2;

-- name: CountUnreadInboxItems :one
SELECT count(*)
FROM public.notif_inbox_items
WHERE recipient_user_id = sqlc.arg(recipient_user_id)
  AND read_at IS NULL
  AND (sqlc.narg(scope_tenant_id)::uuid IS NULL OR scope_tenant_id = sqlc.narg(scope_tenant_id)::uuid);

-- name: ListInboxItemsFirst :many
SELECT
    created_at,
    id,
    recipient_user_id,
    scope_tenant_id,
    category,
    severity,
    locale,
    title,
    body,
    template_id,
    template_params,
    action_path,
    read_at,
    dedup_key
FROM public.notif_inbox_items
WHERE recipient_user_id = sqlc.arg(recipient_user_id)
  AND (
    sqlc.arg(read_state)::text IN ('', 'ALL')
    OR (sqlc.arg(read_state)::text = 'READ' AND read_at IS NOT NULL)
    OR (sqlc.arg(read_state)::text = 'UNREAD' AND read_at IS NULL)
  )
  AND (sqlc.narg(scope_tenant_id)::uuid IS NULL OR scope_tenant_id = sqlc.narg(scope_tenant_id)::uuid)
  AND (COALESCE(cardinality(sqlc.arg(categories)::text[]), 0) = 0 OR category = ANY(sqlc.arg(categories)::text[]))
  AND (COALESCE(cardinality(sqlc.arg(severities)::text[]), 0) = 0 OR severity = ANY(sqlc.arg(severities)::text[]))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListInboxItemsDescSeek :many
SELECT
    created_at,
    id,
    recipient_user_id,
    scope_tenant_id,
    category,
    severity,
    locale,
    title,
    body,
    template_id,
    template_params,
    action_path,
    read_at,
    dedup_key
FROM public.notif_inbox_items
WHERE recipient_user_id = sqlc.arg(recipient_user_id)
  AND (
    sqlc.arg(read_state)::text IN ('', 'ALL')
    OR (sqlc.arg(read_state)::text = 'READ' AND read_at IS NOT NULL)
    OR (sqlc.arg(read_state)::text = 'UNREAD' AND read_at IS NULL)
  )
  AND (sqlc.narg(scope_tenant_id)::uuid IS NULL OR scope_tenant_id = sqlc.narg(scope_tenant_id)::uuid)
  AND (COALESCE(cardinality(sqlc.arg(categories)::text[]), 0) = 0 OR category = ANY(sqlc.arg(categories)::text[]))
  AND (COALESCE(cardinality(sqlc.arg(severities)::text[]), 0) = 0 OR severity = ANY(sqlc.arg(severities)::text[]))
  AND (created_at, id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListInboxItemsAscSeek :many
SELECT
    created_at,
    id,
    recipient_user_id,
    scope_tenant_id,
    category,
    severity,
    locale,
    title,
    body,
    template_id,
    template_params,
    action_path,
    read_at,
    dedup_key
FROM public.notif_inbox_items
WHERE recipient_user_id = sqlc.arg(recipient_user_id)
  AND (
    sqlc.arg(read_state)::text IN ('', 'ALL')
    OR (sqlc.arg(read_state)::text = 'READ' AND read_at IS NOT NULL)
    OR (sqlc.arg(read_state)::text = 'UNREAD' AND read_at IS NULL)
  )
  AND (sqlc.narg(scope_tenant_id)::uuid IS NULL OR scope_tenant_id = sqlc.narg(scope_tenant_id)::uuid)
  AND (COALESCE(cardinality(sqlc.arg(categories)::text[]), 0) = 0 OR category = ANY(sqlc.arg(categories)::text[]))
  AND (COALESCE(cardinality(sqlc.arg(severities)::text[]), 0) = 0 OR severity = ANY(sqlc.arg(severities)::text[]))
  AND (created_at, id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at ASC, id ASC
LIMIT sqlc.arg(page_limit);

-- name: MarkInboxItemRead :one
UPDATE public.notif_inbox_items
SET read_at = COALESCE(read_at, $3)
WHERE recipient_user_id = $1
  AND id = $2
RETURNING
    created_at,
    id,
    recipient_user_id,
    scope_tenant_id,
    category,
    severity,
    locale,
    title,
    body,
    template_id,
    template_params,
    action_path,
    read_at,
    dedup_key;

-- name: MarkAllInboxRead :execrows
UPDATE public.notif_inbox_items
SET read_at = sqlc.arg(read_at)
WHERE recipient_user_id = sqlc.arg(recipient_user_id)
  AND read_at IS NULL
  AND (sqlc.narg(scope_tenant_id)::uuid IS NULL OR scope_tenant_id = sqlc.narg(scope_tenant_id)::uuid);

-- name: DeleteInboxItem :execrows
DELETE FROM public.notif_inbox_items
WHERE recipient_user_id = $1
  AND id = $2;

-- name: EraseUserInbox :exec
DELETE FROM public.notif_inbox_items
WHERE recipient_user_id = $1;

-- name: PurgeAgedInboxItems :execrows
DELETE FROM public.notif_inbox_items
WHERE id IN (
    SELECT id
    FROM public.notif_inbox_items
    WHERE created_at < sqlc.arg(before)::timestamptz
    ORDER BY created_at ASC
    LIMIT sqlc.arg(batch_limit)::int
);

-- name: DeleteTenantInboxItems :execrows
DELETE FROM public.notif_inbox_items
WHERE id IN (
    SELECT id
    FROM public.notif_inbox_items
    WHERE scope_tenant_id = sqlc.arg(scope_tenant_id)::uuid
    LIMIT sqlc.arg(batch_limit)::int
);

-- name: ListUserPreferencesForScopes :many
-- migrationlint:allow-unbounded-list bounded by static notification categories and channels per user scope
SELECT id, user_id, scope_tenant_id, category, channel, enabled, updated_at
FROM public.notif_preferences
WHERE user_id = sqlc.arg(user_id)
  AND (
    scope_tenant_id IS NULL
    OR (sqlc.narg(scope_tenant_id)::uuid IS NOT NULL AND scope_tenant_id = sqlc.narg(scope_tenant_id)::uuid)
  )
ORDER BY category ASC, channel ASC, (scope_tenant_id IS NOT NULL) ASC;

-- name: ListScopePreferences :many
-- migrationlint:allow-unbounded-list bounded by static notification categories and channels per user scope
SELECT id, user_id, scope_tenant_id, category, channel, enabled, updated_at
FROM public.notif_preferences
WHERE user_id = sqlc.arg(user_id)
  AND scope_tenant_id IS NOT DISTINCT FROM sqlc.narg(scope_tenant_id)::uuid
ORDER BY category ASC, channel ASC;

-- name: GetEffectiveChannelPreference :one
SELECT id, user_id, scope_tenant_id, category, channel, enabled, updated_at
FROM public.notif_preferences
WHERE user_id = sqlc.arg(user_id)
  AND category = sqlc.arg(category)
  AND channel = sqlc.arg(channel)
  AND (
    scope_tenant_id IS NULL
    OR (sqlc.narg(scope_tenant_id)::uuid IS NOT NULL AND scope_tenant_id = sqlc.narg(scope_tenant_id)::uuid)
  )
ORDER BY (scope_tenant_id IS NOT NULL) DESC
LIMIT 1;

-- name: UpsertChannelPreference :one
INSERT INTO public.notif_preferences (
    id,
    user_id,
    scope_tenant_id,
    category,
    channel,
    enabled,
    updated_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (user_id, scope_tenant_id, category, channel) DO UPDATE
SET enabled = EXCLUDED.enabled,
    updated_at = EXCLUDED.updated_at
RETURNING id, user_id, scope_tenant_id, category, channel, enabled, updated_at;

-- name: DeleteChannelPreference :execrows
DELETE FROM public.notif_preferences
WHERE user_id = sqlc.arg(user_id)
  AND scope_tenant_id IS NOT DISTINCT FROM sqlc.narg(scope_tenant_id)::uuid
  AND category = sqlc.arg(category)
  AND channel = sqlc.arg(channel);

-- name: DeleteCategoryScopePreferences :execrows
DELETE FROM public.notif_preferences
WHERE user_id = sqlc.arg(user_id)
  AND scope_tenant_id IS NOT DISTINCT FROM sqlc.narg(scope_tenant_id)::uuid
  AND category = sqlc.arg(category);

-- name: DeleteScopePreferences :execrows
DELETE FROM public.notif_preferences
WHERE user_id = sqlc.arg(user_id)
  AND scope_tenant_id IS NOT DISTINCT FROM sqlc.narg(scope_tenant_id)::uuid;

-- name: EraseUserPreferences :exec
DELETE FROM public.notif_preferences
WHERE user_id = $1;

-- name: DeleteTenantPreferences :execrows
DELETE FROM public.notif_preferences
WHERE id IN (
    SELECT id
    FROM public.notif_preferences
    WHERE scope_tenant_id = sqlc.arg(scope_tenant_id)::uuid
    LIMIT sqlc.arg(batch_limit)::int
);
