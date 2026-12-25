-- name: CreateProvider :one
INSERT INTO public.llm_providers (
    id,
    tenant_id,
    display_name,
    protocol,
    config_json,
    models_json,
    auth_mode,
    secret_ciphertext,
    secret_hint,
    enabled,
    created_at,
    updated_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING
    id,
    tenant_id,
    display_name,
    protocol,
    config_json,
    models_json,
    auth_mode,
    (secret_hint <> '')::boolean AS has_secret,
    secret_hint,
    enabled,
    created_at,
    updated_at;

-- name: GetProvider :one
SELECT
    id,
    tenant_id,
    display_name,
    protocol,
    config_json,
    models_json,
    auth_mode,
    (secret_hint <> '')::boolean AS has_secret,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = $1
  AND id = $2;

-- name: GetProviderForResolution :one
SELECT
    id,
    tenant_id,
    display_name,
    protocol,
    config_json,
    models_json,
    auth_mode,
    secret_ciphertext,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = $1
  AND id = $2;

-- name: GetProviderForUpdate :one
SELECT
    id,
    tenant_id,
    display_name,
    protocol,
    config_json,
    models_json,
    auth_mode,
    secret_ciphertext,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = $1
  AND id = $2
FOR UPDATE;

-- name: UpdateProvider :one
UPDATE public.llm_providers
SET display_name = $3,
    config_json = $4,
    models_json = $5,
    auth_mode = $6,
    secret_ciphertext = $7,
    secret_hint = $8,
    enabled = $9,
    updated_at = $10
WHERE tenant_id = $1
  AND id = $2
RETURNING
    id,
    tenant_id,
    display_name,
    protocol,
    config_json,
    models_json,
    auth_mode,
    (secret_hint <> '')::boolean AS has_secret,
    secret_hint,
    enabled,
    created_at,
    updated_at;

-- name: DeleteProvider :execrows
DELETE FROM public.llm_providers
WHERE tenant_id = $1
  AND id = $2;

-- name: ListProvidersFirst :many
SELECT
    id,
    tenant_id,
    display_name,
    protocol,
    config_json,
    models_json,
    auth_mode,
    (secret_hint <> '')::boolean AS has_secret,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.arg(protocol)::text = '' OR protocol = sqlc.arg(protocol)::text)
  AND (sqlc.narg(enabled)::boolean IS NULL OR enabled = sqlc.narg(enabled)::boolean)
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListProvidersDescSeek :many
SELECT
    id,
    tenant_id,
    display_name,
    protocol,
    config_json,
    models_json,
    auth_mode,
    (secret_hint <> '')::boolean AS has_secret,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.arg(protocol)::text = '' OR protocol = sqlc.arg(protocol)::text)
  AND (sqlc.narg(enabled)::boolean IS NULL OR enabled = sqlc.narg(enabled)::boolean)
  AND (updated_at, id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListProvidersAscSeek :many
SELECT
    id,
    tenant_id,
    display_name,
    protocol,
    config_json,
    models_json,
    auth_mode,
    (secret_hint <> '')::boolean AS has_secret,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.arg(protocol)::text = '' OR protocol = sqlc.arg(protocol)::text)
  AND (sqlc.narg(enabled)::boolean IS NULL OR enabled = sqlc.narg(enabled)::boolean)
  AND (updated_at, id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY updated_at ASC, id ASC
LIMIT sqlc.arg(page_limit);
