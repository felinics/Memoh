-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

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
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_ws_daemon_instances PRIMARY KEY (tenant_id, workspace_id, instance_id),
    CONSTRAINT uq_ws_daemon_instances_boot UNIQUE (tenant_id, workspace_id, boot_sequence),
    CONSTRAINT fk_ws_daemon_instances_workspace FOREIGN KEY (tenant_id, workspace_id)
        REFERENCES public.ws_workspaces (tenant_id, id)
);

ALTER TABLE public.ws_workspace_runtime ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspace_runtime FORCE ROW LEVEL SECURITY;
ALTER TABLE public.ws_daemon_instances ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_daemon_instances FORCE ROW LEVEL SECURITY;

CREATE POLICY ws_workspace_runtime_tenant_isolation ON public.ws_workspace_runtime
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
CREATE POLICY ws_daemon_instances_tenant_isolation ON public.ws_daemon_instances
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE ON public.ws_workspace_runtime, public.ws_daemon_instances TO role_app_tenant;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT ON public.ws_workspace_runtime, public.ws_daemon_instances TO role_system_ro;
        CREATE POLICY ws_workspace_runtime_system_read ON public.ws_workspace_runtime FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY ws_daemon_instances_system_read ON public.ws_daemon_instances FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.ws_daemon_instances;
DROP TABLE IF EXISTS public.ws_workspace_runtime;
