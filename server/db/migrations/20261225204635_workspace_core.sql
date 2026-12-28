-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.ws_workspaces (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    name TEXT NOT NULL CHECK (btrim(name) <> '' AND char_length(name) <= 120),
    registered_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    lifecycle TEXT NOT NULL DEFAULT 'registered',
    access_revision BIGINT NOT NULL DEFAULT 0,
    CONSTRAINT uq_ws_workspaces_tenant_id UNIQUE (tenant_id, id),
    CONSTRAINT chk_ws_workspaces_lifecycle CHECK (
        lifecycle IN ('registered', 'disabled', 'deleted') AND access_revision >= 0
    )
);

-- Cover the tenant page in both directions without scanning deleted registrations.
CREATE INDEX idx_ws_workspaces_page
    ON public.ws_workspaces (tenant_id, id)
    INCLUDE (registered_at, lifecycle, access_revision, name)
    WHERE lifecycle <> 'deleted';

CREATE TABLE public.ws_workspace_runtime (
    tenant_id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    current_instance_id TEXT,
    epoch_counter BIGINT NOT NULL DEFAULT 0 CHECK (epoch_counter >= 0),
    connection_generation BIGINT NOT NULL DEFAULT 0 CHECK (connection_generation >= 0),
    CONSTRAINT pk_ws_workspace_runtime PRIMARY KEY (tenant_id, workspace_id),
    CONSTRAINT fk_ws_workspace_runtime_workspace FOREIGN KEY (tenant_id, workspace_id)
        REFERENCES public.ws_workspaces (tenant_id, id)
);

CREATE TABLE public.ws_daemon_instances (
    tenant_id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    instance_id TEXT NOT NULL CHECK (btrim(instance_id) <> '' AND char_length(instance_id) <= 256),
    boot_sequence BIGINT NOT NULL CHECK (boot_sequence > 0),
    CONSTRAINT pk_ws_daemon_instances PRIMARY KEY (tenant_id, workspace_id, instance_id),
    CONSTRAINT uq_ws_daemon_instances_boot UNIQUE (tenant_id, workspace_id, boot_sequence),
    CONSTRAINT fk_ws_daemon_instances_workspace FOREIGN KEY (tenant_id, workspace_id)
        REFERENCES public.ws_workspaces (tenant_id, id)
);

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
    CONSTRAINT chk_ws_workspace_credentials_id CHECK (id <> '00000000-0000-0000-0000-000000000000'::uuid),
    CONSTRAINT uq_ws_workspace_credentials_token UNIQUE (token_sha256),
    CONSTRAINT fk_ws_workspace_credentials_workspace FOREIGN KEY (tenant_id, workspace_id)
        REFERENCES public.ws_workspaces (tenant_id, id)
);

-- A workspace has at most one active (unrevoked) daemon credential.
CREATE UNIQUE INDEX uq_ws_workspace_credentials_active
    ON public.ws_workspace_credentials (tenant_id, workspace_id) WHERE revoked_at IS NULL;

-- The installation ID binds each daemon state directory to one server database.
CREATE TABLE public.ws_installation (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    installation_id UUID NOT NULL DEFAULT gen_random_uuid()
);
INSERT INTO public.ws_installation DEFAULT VALUES;

REVOKE ALL ON TABLE
    public.ws_workspaces,
    public.ws_workspace_runtime,
    public.ws_daemon_instances,
    public.ws_workspace_credentials,
    public.ws_installation
FROM PUBLIC;

ALTER TABLE public.ws_workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspaces FORCE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_runtime ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_runtime FORCE ROW LEVEL SECURITY;
ALTER TABLE public.ws_daemon_instances ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_daemon_instances FORCE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_credentials ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_credentials FORCE ROW LEVEL SECURITY;
ALTER TABLE public.ws_installation ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_installation FORCE ROW LEVEL SECURITY;

CREATE POLICY ws_workspaces_tenant_isolation ON public.ws_workspaces
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY ws_workspace_runtime_tenant_isolation ON public.ws_workspace_runtime
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY ws_daemon_instances_tenant_isolation ON public.ws_daemon_instances
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY ws_installation_read ON public.ws_installation
    FOR SELECT USING (true);

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE ON
            public.ws_workspaces,
            public.ws_workspace_runtime,
            public.ws_daemon_instances
        TO role_app_tenant;
        GRANT SELECT, INSERT, UPDATE (revoked_at) ON public.ws_workspace_credentials TO role_app_tenant;
        GRANT SELECT ON public.ws_installation TO role_app_tenant;

        -- Authentication knows only the token digest, so without a tenant scope
        -- only the single row matching the supplied digest is visible.
        CREATE POLICY ws_workspace_credentials_read ON public.ws_workspace_credentials
            FOR SELECT TO role_app_tenant
            USING (
                CASE
                    WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                    ELSE token_sha256 = (SELECT decode(NULLIF(current_setting('app.workspace_credential_sha256', true), ''), 'hex'))
                END
            );
        CREATE POLICY ws_workspace_credentials_insert ON public.ws_workspace_credentials
            FOR INSERT TO role_app_tenant
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY ws_active_machine_credential ON public.ws_workspace_credentials
            AS RESTRICTIVE FOR INSERT TO role_app_tenant
            WITH CHECK (EXISTS (
                SELECT 1 FROM public.ws_workspaces AS w
                WHERE w.tenant_id = ws_workspace_credentials.tenant_id
                  AND w.id = ws_workspace_credentials.workspace_id
                  AND w.lifecycle = 'registered'
                FOR SHARE
            ));
        CREATE POLICY ws_workspace_credentials_update ON public.ws_workspace_credentials
            FOR UPDATE TO role_app_tenant
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT ON
            public.ws_workspaces,
            public.ws_workspace_runtime,
            public.ws_daemon_instances,
            public.ws_installation
        TO role_admin_ro;
        GRANT SELECT (
            id,
            tenant_id,
            workspace_id,
            token_prefix,
            environment,
            created_by_actor_id,
            created_at,
            revoked_at
        ) ON public.ws_workspace_credentials TO role_admin_ro;

        CREATE POLICY ws_workspaces_admin_read ON public.ws_workspaces
            FOR SELECT TO role_admin_ro USING (true);
        CREATE POLICY ws_workspace_runtime_admin_read ON public.ws_workspace_runtime
            FOR SELECT TO role_admin_ro USING (true);
        CREATE POLICY ws_daemon_instances_admin_read ON public.ws_daemon_instances
            FOR SELECT TO role_admin_ro USING (true);
        CREATE POLICY ws_workspace_credentials_admin_read ON public.ws_workspace_credentials
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT ON
            public.ws_workspaces,
            public.ws_workspace_runtime,
            public.ws_daemon_instances,
            public.ws_installation
        TO role_system_ro;
        GRANT SELECT (
            id,
            tenant_id,
            workspace_id,
            token_prefix,
            environment,
            created_by_actor_id,
            created_at,
            revoked_at
        ) ON public.ws_workspace_credentials TO role_system_ro;

        CREATE POLICY ws_workspaces_system_read ON public.ws_workspaces
            FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY ws_workspace_runtime_system_read ON public.ws_workspace_runtime
            FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY ws_daemon_instances_system_read ON public.ws_daemon_instances
            FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY ws_workspace_credentials_system_read ON public.ws_workspace_credentials
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- For round trips on an isolated empty database only.
DROP TABLE IF EXISTS public.ws_installation;
DROP TABLE IF EXISTS public.ws_workspace_credentials;
DROP TABLE IF EXISTS public.ws_daemon_instances;
DROP TABLE IF EXISTS public.ws_workspace_runtime;
DROP TABLE IF EXISTS public.ws_workspaces;
