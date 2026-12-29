-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_sessions
    ADD COLUMN session_type TEXT NOT NULL DEFAULT 'root',
    ADD COLUMN parent_session_id UUID,
    ADD COLUMN root_session_id UUID;

ALTER TABLE public.agent_sessions
    ADD CONSTRAINT chk_agent_sessions_session_type
        CHECK (session_type IN ('root', 'subagent')) NOT VALID,
    ADD CONSTRAINT chk_agent_sessions_hierarchy
        CHECK (
            (session_type = 'root' AND parent_session_id IS NULL AND (root_session_id IS NULL OR root_session_id = id))
            OR (
                session_type = 'subagent'
                AND parent_session_id IS NOT NULL
                AND root_session_id IS NOT NULL
                AND parent_session_id <> id
                AND root_session_id <> id
            )
        ) NOT VALID,
    ADD CONSTRAINT fk_agent_sessions_parent
        FOREIGN KEY (tenant_id, parent_session_id)
        REFERENCES public.agent_sessions (tenant_id, id)
        ON DELETE CASCADE NOT VALID,
    ADD CONSTRAINT fk_agent_sessions_root
        FOREIGN KEY (tenant_id, root_session_id)
        REFERENCES public.agent_sessions (tenant_id, id)
        ON DELETE CASCADE NOT VALID;

CREATE TABLE public.agent_session_subagent_notifications (
    tenant_id UUID NOT NULL
        CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    parent_session_id UUID NOT NULL
        CHECK (parent_session_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    child_session_id UUID NOT NULL
        CHECK (child_session_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    source_event_id TEXT COLLATE "C" NOT NULL
        CHECK (
            octet_length(source_event_id) BETWEEN 1 AND 256
            AND source_event_id !~ '[[:cntrl:]]'
            AND source_event_id COLLATE "pg_unicode_fast" !~ '^[[:space:]]|[[:space:]]$'
        ),
    kind TEXT NOT NULL
        CHECK (kind IN ('created', 'completed', 'ask')),
    payload JSONB NOT NULL
        CHECK (jsonb_typeof(payload) = 'object'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, parent_session_id, source_event_id),
    CONSTRAINT chk_agent_session_subagent_notifications_distinct
        CHECK (parent_session_id <> child_session_id),
    CONSTRAINT fk_agent_session_subagent_notifications_parent
        FOREIGN KEY (tenant_id, parent_session_id)
        REFERENCES public.agent_sessions (tenant_id, id)
        ON DELETE CASCADE,
    CONSTRAINT fk_agent_session_subagent_notifications_child
        FOREIGN KEY (tenant_id, child_session_id)
        REFERENCES public.agent_sessions (tenant_id, id)
        ON DELETE CASCADE
);

CREATE INDEX idx_agent_session_subagent_notifications_created
    ON public.agent_session_subagent_notifications (created_at ASC, tenant_id ASC, parent_session_id ASC, source_event_id ASC);

CREATE INDEX idx_agent_session_subagent_notifications_child
    ON public.agent_session_subagent_notifications (tenant_id, child_session_id);

ALTER TABLE public.agent_session_subagent_notifications ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_subagent_notifications FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_session_subagent_notifications_select ON public.agent_session_subagent_notifications
    FOR SELECT
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_subagent_notifications_insert ON public.agent_session_subagent_notifications
    FOR INSERT
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_subagent_notifications_delete ON public.agent_session_subagent_notifications
    FOR DELETE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

REVOKE ALL ON TABLE public.agent_session_subagent_notifications FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, DELETE ON public.agent_session_subagent_notifications TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, INSERT, DELETE ON public.agent_session_subagent_notifications TO role_worker;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            session_type,
            parent_session_id,
            root_session_id
        ) ON public.agent_sessions TO role_admin_ro;

        GRANT SELECT (
            tenant_id,
            parent_session_id,
            child_session_id,
            source_event_id,
            kind,
            created_at
        ) ON public.agent_session_subagent_notifications TO role_admin_ro;

        CREATE POLICY agent_session_subagent_notifications_admin_read ON public.agent_session_subagent_notifications
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            session_type,
            parent_session_id,
            root_session_id
        ) ON public.agent_sessions TO role_system_ro;

        GRANT SELECT (
            tenant_id,
            parent_session_id,
            child_session_id,
            source_event_id,
            kind,
            created_at
        ) ON public.agent_session_subagent_notifications TO role_system_ro;

        CREATE POLICY agent_session_subagent_notifications_system_read ON public.agent_session_subagent_notifications
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.agent_session_subagent_notifications;

ALTER TABLE public.agent_sessions
    DROP CONSTRAINT IF EXISTS fk_agent_sessions_root,
    DROP CONSTRAINT IF EXISTS fk_agent_sessions_parent,
    DROP CONSTRAINT IF EXISTS chk_agent_sessions_hierarchy,
    DROP CONSTRAINT IF EXISTS chk_agent_sessions_session_type,
    DROP COLUMN IF EXISTS root_session_id,
    DROP COLUMN IF EXISTS parent_session_id,
    DROP COLUMN IF EXISTS session_type;
