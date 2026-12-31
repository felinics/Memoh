-- name: CreateProvider :one
INSERT INTO public.llm_providers (
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
    auth_mode,
    secret_ciphertext,
    secret_hint,
    enabled,
    created_at,
    updated_at
)
VALUES (
    sqlc.arg(id),
    sqlc.arg(tenant_id),
    sqlc.arg(owner_scope),
    sqlc.narg(owner_user_id),
    sqlc.arg(display_name),
    sqlc.arg(protocol),
    sqlc.arg(config_json),
    sqlc.arg(models_json),
    COALESCE(sqlc.narg(model_reference_json)::jsonb, '{}'::jsonb),
    COALESCE(sqlc.narg(extra_model_ids_json)::jsonb, '[]'::jsonb),
    COALESCE(sqlc.narg(model_overrides_json)::jsonb, '[]'::jsonb),
    sqlc.arg(auth_mode),
    sqlc.narg(secret_ciphertext),
    sqlc.arg(secret_hint),
    sqlc.arg(enabled),
    sqlc.arg(created_at),
    sqlc.arg(updated_at)
)
RETURNING
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
    auth_mode,
    secret_hint,
    enabled,
    created_at,
    updated_at;

-- name: GetProvider :one
SELECT
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
    auth_mode,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = $1
  AND id = $2;

-- name: LockProviderVersion :one
SELECT enabled, updated_at
FROM public.llm_providers
WHERE tenant_id = $1
  AND id = $2
FOR UPDATE;

-- name: GetProviderForResolution :one
SELECT
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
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
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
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
SET display_name = sqlc.arg(display_name),
    config_json = sqlc.arg(config_json),
    models_json = sqlc.arg(models_json),
    model_reference_json = COALESCE(sqlc.narg(model_reference_json)::jsonb, '{}'::jsonb),
    extra_model_ids_json = COALESCE(sqlc.narg(extra_model_ids_json)::jsonb, '[]'::jsonb),
    model_overrides_json = COALESCE(sqlc.narg(model_overrides_json)::jsonb, '[]'::jsonb),
    auth_mode = sqlc.arg(auth_mode),
    secret_ciphertext = sqlc.narg(secret_ciphertext),
    secret_hint = sqlc.arg(secret_hint),
    enabled = sqlc.arg(enabled),
    updated_at = sqlc.arg(updated_at)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
RETURNING
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
    auth_mode,
    secret_hint,
    enabled,
    created_at,
    updated_at;

-- name: TransferProviderScope :one
UPDATE public.llm_providers
SET owner_scope = $3,
    owner_user_id = $4,
    updated_at = $5
WHERE tenant_id = $1
  AND id = $2
RETURNING
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
    auth_mode,
    secret_hint,
    enabled,
    created_at,
    updated_at;

-- name: DeleteProvider :execrows
DELETE FROM public.llm_providers
WHERE tenant_id = $1
  AND id = $2;

-- name: HasActiveSessionUsingProvider :one
SELECT EXISTS (
    SELECT 1
    FROM public.agent_sessions AS s
    CROSS JOIN LATERAL (
        SELECT c.payload
        FROM public.agent_session_commits AS c
        WHERE c.tenant_id = s.tenant_id
          AND c.agent_session_id = s.id
          AND c.commit_type = 'Snapshot.LlmSettings'
        ORDER BY c.commit_index DESC, c.part_index DESC
        LIMIT 1
    ) AS ls
    WHERE s.tenant_id = sqlc.arg(tenant_id)
      AND s.turn_open = true
      AND ls.payload ->> 'provider_id' = sqlc.arg(provider_id)::text
      AND (sqlc.narg(exclude_actor_id)::uuid IS NULL OR s.actor_id <> sqlc.narg(exclude_actor_id)::uuid)
) AS in_use;

-- name: SumProviderUsage :one
SELECT
    count(*)::bigint AS request_count,
    COALESCE(sum((c.payload ->> 'input_tokens')::bigint), 0)::bigint AS input_tokens,
    COALESCE(sum((c.payload ->> 'output_tokens')::bigint), 0)::bigint AS output_tokens,
    COALESCE(sum((c.payload ->> 'cached_tokens')::bigint), 0)::bigint AS cached_tokens,
    COALESCE(sum((c.payload ->> 'cache_creation_tokens')::bigint), 0)::bigint AS cache_creation_tokens,
    COALESCE(sum((c.payload ->> 'reasoning_tokens')::bigint), 0)::bigint AS reasoning_tokens,
    COALESCE(sum((c.payload ->> 'total_tokens')::bigint), 0)::bigint AS total_tokens,
    COALESCE(max(c.created_at), '0001-01-01T00:00:00Z'::timestamptz)::timestamptz AS last_used_at
FROM public.agent_session_commits AS c
JOIN public.agent_sessions AS s
  ON s.tenant_id = c.tenant_id
 AND s.id = c.agent_session_id
WHERE c.tenant_id = sqlc.arg(tenant_id)
  AND c.commit_type = 'Log.ProviderRequest'
  AND c.payload ->> 'provider_id' = sqlc.arg(provider_id)::text
  AND (sqlc.narg(owner_user_id)::uuid IS NULL OR s.actor_id = sqlc.narg(owner_user_id)::uuid);

-- name: ListProvidersFirst :many
SELECT
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
    auth_mode,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.arg(protocol)::text = '' OR protocol = sqlc.arg(protocol)::text)
  AND (sqlc.arg(owner_scope)::text = '' OR owner_scope = sqlc.arg(owner_scope)::text)
  AND (sqlc.narg(enabled)::boolean IS NULL OR enabled = sqlc.narg(enabled)::boolean)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListProvidersDescSeek :many
SELECT
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
    auth_mode,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.arg(protocol)::text = '' OR protocol = sqlc.arg(protocol)::text)
  AND (sqlc.arg(owner_scope)::text = '' OR owner_scope = sqlc.arg(owner_scope)::text)
  AND (sqlc.narg(enabled)::boolean IS NULL OR enabled = sqlc.narg(enabled)::boolean)
  AND (created_at, id) < (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: ListProvidersAscSeek :many
SELECT
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    display_name,
    protocol,
    config_json,
    models_json,
    model_reference_json,
    extra_model_ids_json,
    model_overrides_json,
    auth_mode,
    secret_hint,
    enabled,
    created_at,
    updated_at
FROM public.llm_providers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (sqlc.arg(protocol)::text = '' OR protocol = sqlc.arg(protocol)::text)
  AND (sqlc.arg(owner_scope)::text = '' OR owner_scope = sqlc.arg(owner_scope)::text)
  AND (sqlc.narg(enabled)::boolean IS NULL OR enabled = sqlc.narg(enabled)::boolean)
  AND (created_at, id) > (sqlc.arg(cursor_ts)::timestamptz, sqlc.arg(cursor_id)::uuid)
ORDER BY created_at ASC, id ASC
LIMIT sqlc.arg(page_limit);
