-- Example sqlc queries for the template domain.
-- Register this directory in server/sqlc.yaml after adding a centralized DDL migration
-- in server/db/migrations/ for template_items (with FORCE ROW LEVEL SECURITY on tenant_id),
-- then run `mise run sqlc:gen` to produce internal/store/sqlcgen/.

-- name: InsertItem :one
INSERT INTO public.template_items (id, tenant_id, name, created_by, created_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, tenant_id, name, created_by, created_at;

-- name: CountItems :one
SELECT count(*)::bigint
FROM public.template_items
WHERE tenant_id = $1;

-- name: ListItemsFirst :many
SELECT id, tenant_id, name, created_by, created_at
FROM public.template_items
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListItemsDescSeek :many
SELECT id, tenant_id, name, created_by, created_at
FROM public.template_items
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListItemsAscSeek :many
SELECT id, tenant_id, name, created_by, created_at
FROM public.template_items
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at ASC, id ASC
LIMIT sqlc.arg(page_limit);
