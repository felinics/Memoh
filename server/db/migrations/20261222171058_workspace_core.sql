-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.ws_workspaces (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    name TEXT NOT NULL CHECK (btrim(name) <> ''),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_ws_workspaces_tenant_id UNIQUE (tenant_id, id)
);

CREATE TABLE public.ws_terminals (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    credential_id UUID NOT NULL,
    process_ref TEXT NOT NULL CHECK (octet_length(process_ref) BETWEEN 1 AND 2048),
    boot_sequence BIGINT NOT NULL CHECK (boot_sequence > 0),
    spawn_may_have_been_sent BOOLEAN NOT NULL DEFAULT false,
    kill_requested BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    result TEXT CHECK (result IN ('exit', 'start_failed', 'kill', 'timeout', 'died', 'lost', 'canceled')),
    exit_code INTEGER,
    signal TEXT,
    failure_reason TEXT,
    stdout_offset BIGINT CHECK (stdout_offset IS NULL OR stdout_offset >= 0),
    stderr_offset BIGINT CHECK (stderr_offset IS NULL OR stderr_offset >= 0),
    output_may_be_incomplete BOOLEAN NOT NULL DEFAULT false,
    finished_at TIMESTAMPTZ,
    access_revoked_at TIMESTAMPTZ,
    CONSTRAINT chk_ws_access_revoked_without_result CHECK (
        access_revoked_at IS NULL OR (result IS NULL AND kill_requested)
    ),
    CONSTRAINT fk_ws_terminals_workspace FOREIGN KEY (tenant_id, workspace_id)
        REFERENCES public.ws_workspaces (tenant_id, id),
    CONSTRAINT chk_ws_terminals_result_fields CHECK (
        (result IS NULL AND exit_code IS NULL AND signal IS NULL AND failure_reason IS NULL
            AND stdout_offset IS NULL AND stderr_offset IS NULL
            AND NOT output_may_be_incomplete AND finished_at IS NULL)
        OR (result IS NOT NULL AND finished_at IS NOT NULL)
    ),
    CONSTRAINT chk_ws_terminals_offset_results CHECK (
        result NOT IN ('start_failed', 'lost')
        OR (stdout_offset IS NULL AND stderr_offset IS NULL)
    ),
    CONSTRAINT chk_ws_terminals_start_failure_reason CHECK (
        result IS DISTINCT FROM 'start_failed'
        OR (failure_reason IS NOT NULL AND btrim(failure_reason) <> '')
    )
);

ALTER TABLE public.ws_workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_workspaces FORCE ROW LEVEL SECURITY;
ALTER TABLE public.ws_terminals ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.ws_terminals FORCE ROW LEVEL SECURITY;

CREATE POLICY ws_workspaces_tenant_isolation ON public.ws_workspaces
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
CREATE POLICY ws_terminals_tenant_isolation ON public.ws_terminals
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE ON public.ws_workspaces, public.ws_terminals TO role_app_tenant;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT ON public.ws_workspaces, public.ws_terminals TO role_system_ro;
        CREATE POLICY ws_workspaces_system_read ON public.ws_workspaces FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY ws_terminals_system_read ON public.ws_terminals FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.ws_terminals;
DROP TABLE IF EXISTS public.ws_workspaces;
