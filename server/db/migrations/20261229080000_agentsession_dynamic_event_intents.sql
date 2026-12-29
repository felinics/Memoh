-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.agent_session_dynamic_event_intents (
    tenant_id UUID NOT NULL
        CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    event_id TEXT COLLATE "C" NOT NULL
        CHECK (
            octet_length(event_id) BETWEEN 1 AND 256
            AND event_id !~ '[[:cntrl:]]'
            AND event_id COLLATE "pg_unicode_fast" !~ '^[[:space:]]|[[:space:]]$'
        ),
    event_kind TEXT NOT NULL
        CHECK (event_kind IN ('ask_answered', 'terminal_exited')),
    owner_session_id UUID
        CHECK (owner_session_id IS NULL OR owner_session_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    notify_owner BOOLEAN NOT NULL DEFAULT FALSE,
    event_published BOOLEAN NOT NULL DEFAULT FALSE,
    workspace_id TEXT COLLATE "C"
        CHECK (workspace_id IS NULL OR octet_length(workspace_id) BETWEEN 1 AND 64),
    execution_id TEXT COLLATE "C"
        CHECK (execution_id IS NULL OR octet_length(execution_id) BETWEEN 1 AND 64),
    payload JSONB NOT NULL
        CHECK (jsonb_typeof(payload) <> 'null'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, event_id),
    CONSTRAINT chk_agent_session_dynamic_event_intents_owner CHECK (
        NOT notify_owner OR owner_session_id IS NOT NULL
    ),
    CONSTRAINT chk_agent_session_dynamic_event_intents_shape CHECK (
        (event_kind = 'terminal_exited' AND workspace_id IS NOT NULL AND execution_id IS NOT NULL)
        OR (event_kind = 'ask_answered' AND workspace_id IS NULL AND execution_id IS NULL)
    )
);

CREATE INDEX idx_agent_session_dynamic_event_intents_created
    ON public.agent_session_dynamic_event_intents (created_at ASC, tenant_id ASC, event_id ASC);

ALTER TABLE public.agent_session_dynamic_event_intents ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_dynamic_event_intents FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_session_dynamic_event_intents_select ON public.agent_session_dynamic_event_intents
    FOR SELECT
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_dynamic_event_intents_insert ON public.agent_session_dynamic_event_intents
    FOR INSERT
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_dynamic_event_intents_update ON public.agent_session_dynamic_event_intents
    FOR UPDATE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_dynamic_event_intents_delete ON public.agent_session_dynamic_event_intents
    FOR DELETE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

REVOKE ALL ON TABLE public.agent_session_dynamic_event_intents FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.agent_session_dynamic_event_intents TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.agent_session_dynamic_event_intents TO role_worker;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            tenant_id,
            event_id,
            event_kind,
            owner_session_id,
            notify_owner,
            event_published,
            created_at,
            updated_at
        ) ON public.agent_session_dynamic_event_intents TO role_admin_ro;

        CREATE POLICY agent_session_dynamic_event_intents_admin_read ON public.agent_session_dynamic_event_intents
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            tenant_id,
            event_id,
            event_kind,
            owner_session_id,
            notify_owner,
            event_published,
            created_at,
            updated_at
        ) ON public.agent_session_dynamic_event_intents TO role_system_ro;

        CREATE POLICY agent_session_dynamic_event_intents_system_read ON public.agent_session_dynamic_event_intents
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.agent_session_dynamic_event_intents;
