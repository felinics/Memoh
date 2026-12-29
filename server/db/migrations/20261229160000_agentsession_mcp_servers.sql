-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.agent_mcp_servers (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
        CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    owner_scope TEXT NOT NULL
        CHECK (owner_scope IN ('user', 'tenant')),
    owner_user_id UUID,
    name TEXT NOT NULL
        CHECK (
            btrim(name) <> ''
            AND char_length(name) <= 64
            AND name ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$'
        ),
    description TEXT NOT NULL DEFAULT ''
        CHECK (char_length(description) <= 500),
    transport TEXT NOT NULL
        CHECK (transport IN ('streamable_http', 'stdio')),
    config_json JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(config_json) = 'object'),
    secret_ciphertext BYTEA,
    header_names TEXT[] NOT NULL DEFAULT '{}'::text[],
    enabled BOOLEAN NOT NULL DEFAULT true,
    status TEXT NOT NULL DEFAULT 'idle'
        CHECK (status IN ('idle', 'healthy', 'failed', 'disabled')),
    last_error TEXT NOT NULL DEFAULT ''
        CHECK (char_length(last_error) <= 512),
    server_instructions TEXT NOT NULL DEFAULT ''
        CHECK (char_length(server_instructions) <= 4096),
    tools_json JSONB NOT NULL DEFAULT '[]'::jsonb
        CHECK (jsonb_typeof(tools_json) = 'array'),
    tools_synced_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT agent_mcp_servers_owner_check CHECK (
        (owner_scope = 'user' AND owner_user_id IS NOT NULL AND owner_user_id <> '00000000-0000-0000-0000-000000000000'::uuid)
        OR (owner_scope = 'tenant' AND owner_user_id IS NULL)
    ),

    CONSTRAINT agent_mcp_servers_transport_shape CHECK (
        (
            transport = 'streamable_http'
            AND COALESCE(jsonb_typeof(config_json -> 'url') = 'string', false)
            AND COALESCE(btrim(config_json ->> 'url'), '') <> ''
        )
        OR (
            transport = 'stdio'
            AND COALESCE(jsonb_typeof(config_json -> 'workspace_id') = 'string', false)
            AND COALESCE(btrim(config_json ->> 'workspace_id'), '') <> ''
            AND COALESCE(jsonb_typeof(config_json -> 'command') = 'string', false)
            AND COALESCE(btrim(config_json ->> 'command'), '') <> ''
            AND (NOT (config_json ? 'args') OR jsonb_typeof(config_json -> 'args') = 'array')
        )
    ),

    CONSTRAINT agent_mcp_servers_secret_shape CHECK (
        secret_ciphertext IS NULL OR octet_length(secret_ciphertext) > 0
    )
);

CREATE UNIQUE INDEX uq_agent_mcp_servers_tenant_name
    ON public.agent_mcp_servers (tenant_id, lower(name))
    WHERE owner_scope = 'tenant';

CREATE UNIQUE INDEX uq_agent_mcp_servers_user_name
    ON public.agent_mcp_servers (tenant_id, owner_user_id, lower(name))
    WHERE owner_scope = 'user';

CREATE INDEX idx_agent_mcp_servers_directory
    ON public.agent_mcp_servers (tenant_id, name, owner_scope, id);

REVOKE ALL ON TABLE public.agent_mcp_servers FROM PUBLIC;

ALTER TABLE public.agent_mcp_servers ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_mcp_servers FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_mcp_servers_tenant_isolation ON public.agent_mcp_servers
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.agent_mcp_servers TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT (
            id,
            tenant_id,
            owner_scope,
            owner_user_id,
            name,
            description,
            transport,
            enabled,
            status,
            tools_json
        ) ON public.agent_mcp_servers TO role_worker;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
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
            updated_at
        ) ON public.agent_mcp_servers TO role_admin_ro;

        CREATE POLICY agent_mcp_servers_admin_read ON public.agent_mcp_servers
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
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
            updated_at
        ) ON public.agent_mcp_servers TO role_system_ro;

        CREATE POLICY agent_mcp_servers_system_read ON public.agent_mcp_servers
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.agent_mcp_servers;
