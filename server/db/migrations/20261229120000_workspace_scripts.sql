-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.ws_workspace_scripts (
    tenant_id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    name TEXT NOT NULL CHECK (
        btrim(name) <> ''
        AND char_length(name) <= 64
        AND name ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$'
    ),
    base_executor TEXT NOT NULL CHECK (
        btrim(base_executor) <> ''
        AND char_length(base_executor) <= 64
    ),
    script TEXT NOT NULL CHECK (
        btrim(script) <> ''
        AND octet_length(script) <= 262144
    ),
    description TEXT NOT NULL DEFAULT '' CHECK (char_length(description) <= 500),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_ws_workspace_scripts PRIMARY KEY (tenant_id, workspace_id, name),
    CONSTRAINT fk_ws_workspace_scripts_workspace FOREIGN KEY (tenant_id, workspace_id)
        REFERENCES public.ws_workspaces (tenant_id, id) ON DELETE CASCADE
);

REVOKE ALL ON TABLE public.ws_workspace_scripts FROM PUBLIC;

ALTER TABLE public.ws_workspace_scripts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_scripts FORCE ROW LEVEL SECURITY;

CREATE POLICY ws_workspace_scripts_tenant_isolation ON public.ws_workspace_scripts
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.ws_workspace_scripts TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT ON public.ws_workspace_scripts TO role_admin_ro;

        CREATE POLICY ws_workspace_scripts_admin_read ON public.ws_workspace_scripts
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT ON public.ws_workspace_scripts TO role_system_ro;

        CREATE POLICY ws_workspace_scripts_system_read ON public.ws_workspace_scripts
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.ws_workspace_scripts;
