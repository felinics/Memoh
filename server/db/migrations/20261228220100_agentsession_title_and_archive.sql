-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_sessions
    ADD COLUMN title TEXT NOT NULL DEFAULT ''
        CHECK (char_length(title) <= 200),
    ADD COLUMN archived_at TIMESTAMPTZ;

CREATE POLICY agent_sessions_delete ON public.agent_sessions
    FOR DELETE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT DELETE ON public.agent_sessions TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (title, archived_at) ON public.agent_sessions TO role_admin_ro;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (title, archived_at) ON public.agent_sessions TO role_system_ro;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP POLICY IF EXISTS agent_sessions_delete ON public.agent_sessions;

ALTER TABLE public.agent_sessions
    DROP COLUMN IF EXISTS archived_at,
    DROP COLUMN IF EXISTS title;
