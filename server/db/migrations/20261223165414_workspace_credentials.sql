-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.ws_workspace_credentials (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    token_prefix TEXT NOT NULL CHECK (btrim(token_prefix) <> ''),
    token_sha256 BYTEA NOT NULL CHECK (octet_length(token_sha256) = 32),
    environment TEXT NOT NULL CHECK (environment ~ '^[a-z][a-z0-9_-]{1,31}$'),
    created_by_actor_id UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at TIMESTAMPTZ,
    CONSTRAINT uq_ws_workspace_credentials_token UNIQUE (token_sha256),
    CONSTRAINT fk_ws_workspace_credentials_workspace FOREIGN KEY (tenant_id, workspace_id)
        REFERENCES public.ws_workspaces (tenant_id, id)
);

-- A Workspace has at most one credential that is not revoked.
CREATE UNIQUE INDEX uq_ws_workspace_credentials_active
    ON public.ws_workspace_credentials (tenant_id, workspace_id) WHERE revoked_at IS NULL;

ALTER TABLE public.ws_workspace_credentials ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_credentials FORCE ROW LEVEL SECURITY;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE (revoked_at) ON public.ws_workspace_credentials TO role_app_tenant;
        -- Authentication knows only the token digest, so without a tenant scope
        -- the single row matching the supplied digest is visible.
        CREATE POLICY ws_workspace_credentials_read ON public.ws_workspace_credentials FOR SELECT TO role_app_tenant
            USING (
                CASE
                    WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                    ELSE token_sha256 = (SELECT decode(NULLIF(current_setting('app.workspace_credential_sha256', true), ''), 'hex'))
                END
            );
        CREATE POLICY ws_workspace_credentials_insert ON public.ws_workspace_credentials FOR INSERT TO role_app_tenant
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY ws_workspace_credentials_update ON public.ws_workspace_credentials FOR UPDATE TO role_app_tenant
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (id, tenant_id, workspace_id, token_prefix, environment, created_by_actor_id, created_at, revoked_at)
            ON public.ws_workspace_credentials TO role_system_ro;
        CREATE POLICY ws_workspace_credentials_system_read ON public.ws_workspace_credentials FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.ws_workspace_credentials;
