-- name: CreateMcpServer :one
INSERT INTO public.agent_mcp_servers (
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    name,
    description,
    transport,
    config_json,
    secret_ciphertext,
    header_names,
    enabled,
    status,
    last_error,
    server_instructions,
    tools_json,
    tools_synced_at,
    created_at,
    updated_at
)
VALUES (
    sqlc.arg(id),
    sqlc.arg(tenant_id),
    sqlc.arg(owner_scope),
    sqlc.narg(owner_user_id),
    sqlc.arg(name),
    sqlc.arg(description),
    sqlc.arg(transport),
    sqlc.arg(config_json),
    sqlc.narg(secret_ciphertext),
    sqlc.arg(header_names),
    sqlc.arg(enabled),
    sqlc.arg(status),
    sqlc.arg(last_error),
    sqlc.arg(server_instructions),
    sqlc.arg(tools_json),
    sqlc.narg(tools_synced_at),
    sqlc.arg(created_at),
    sqlc.arg(updated_at)
)
RETURNING
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    name,
    description,
    transport,
    config_json,
    header_names,
    enabled,
    status,
    last_error,
    server_instructions,
    tools_json,
    tools_synced_at,
    created_at,
    updated_at;

-- name: ListVisibleMcpServers :many
SELECT
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    name,
    description,
    transport,
    config_json,
    header_names,
    enabled,
    status,
    last_error,
    server_instructions,
    jsonb_array_length(tools_json)::int AS tool_count,
    tools_synced_at,
    created_at,
    updated_at
FROM public.agent_mcp_servers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND (
      owner_scope = 'tenant'
      OR (owner_scope = 'user' AND owner_user_id = sqlc.narg(actor_user_id)::uuid)
  )
ORDER BY name ASC, owner_scope ASC, id ASC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListMcpPromptIndex :many
SELECT name, left(description, 80)::text AS description, owner_scope, transport, status,
       jsonb_array_length(tools_json)::int AS tool_count
FROM public.agent_mcp_servers
WHERE tenant_id = sqlc.arg(tenant_id) AND enabled
  AND (owner_scope = 'tenant' OR owner_user_id = sqlc.arg(actor_user_id)::uuid)
ORDER BY name, owner_scope, id
LIMIT 16;

-- name: GetMcpServerByID :one
SELECT
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    name,
    description,
    transport,
    config_json,
    secret_ciphertext,
    header_names,
    enabled,
    status,
    last_error,
    server_instructions,
    tools_json,
    tools_synced_at,
    created_at,
    updated_at
FROM public.agent_mcp_servers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);

-- name: GetMcpServerForUpdate :one
SELECT
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    name,
    description,
    transport,
    config_json,
    secret_ciphertext,
    header_names,
    enabled,
    status,
    last_error,
    server_instructions,
    tools_json,
    tools_synced_at,
    created_at,
    updated_at
FROM public.agent_mcp_servers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
FOR UPDATE;

-- name: FindVisibleMcpServersByName :many
SELECT
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    name,
    description,
    transport,
    config_json,
    secret_ciphertext,
    header_names,
    enabled,
    status,
    last_error,
    server_instructions,
    tools_json,
    tools_synced_at,
    created_at,
    updated_at
FROM public.agent_mcp_servers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND lower(name) = lower(sqlc.arg(name)::text)
  AND (
      owner_scope = 'tenant'
      OR (owner_scope = 'user' AND owner_user_id = sqlc.narg(actor_user_id)::uuid)
  )
ORDER BY owner_scope DESC, id ASC
LIMIT 2;

-- name: UpdateMcpServer :one
UPDATE public.agent_mcp_servers
SET name = sqlc.arg(name),
    description = sqlc.arg(description),
    transport = sqlc.arg(transport),
    config_json = sqlc.arg(config_json),
    secret_ciphertext = sqlc.narg(secret_ciphertext),
    header_names = sqlc.arg(header_names),
    enabled = sqlc.arg(enabled),
    status = sqlc.arg(status),
    last_error = sqlc.arg(last_error),
    server_instructions = sqlc.arg(server_instructions),
    tools_json = sqlc.arg(tools_json),
    tools_synced_at = sqlc.narg(tools_synced_at),
    updated_at = sqlc.arg(updated_at)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
RETURNING
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    name,
    description,
    transport,
    config_json,
    header_names,
    enabled,
    status,
    last_error,
    server_instructions,
    tools_json,
    tools_synced_at,
    created_at,
    updated_at;

-- name: UpdateMcpServerRuntimeState :one
UPDATE public.agent_mcp_servers
SET status = sqlc.arg(status),
    last_error = sqlc.arg(last_error),
    server_instructions = sqlc.arg(server_instructions),
    tools_json = sqlc.arg(tools_json),
    tools_synced_at = sqlc.narg(tools_synced_at),
    updated_at = sqlc.arg(updated_at)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
RETURNING
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    name,
    description,
    transport,
    config_json,
    header_names,
    enabled,
    status,
    last_error,
    server_instructions,
    tools_json,
    tools_synced_at,
    created_at,
    updated_at;

-- name: TransferMcpServerScope :one
UPDATE public.agent_mcp_servers
SET owner_scope = sqlc.arg(owner_scope),
    owner_user_id = sqlc.narg(owner_user_id),
    updated_at = sqlc.arg(updated_at)
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id)
RETURNING
    id,
    tenant_id,
    owner_scope,
    owner_user_id,
    name,
    description,
    transport,
    config_json,
    header_names,
    enabled,
    status,
    last_error,
    server_instructions,
    tools_json,
    tools_synced_at,
    created_at,
    updated_at;

-- name: DeleteMcpServer :execrows
DELETE FROM public.agent_mcp_servers
WHERE tenant_id = sqlc.arg(tenant_id)
  AND id = sqlc.arg(id);
