-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.agent_sessions
    ADD COLUMN IF NOT EXISTS next_await_timeout_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS system_origin_turn_clock BIGINT,
    ADD COLUMN IF NOT EXISTS completion_seq BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS completion_reset_pending BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE public.agent_sessions
    ADD CONSTRAINT chk_agent_sessions_system_origin_turn_clock
        CHECK (system_origin_turn_clock IS NULL OR system_origin_turn_clock >= 0) NOT VALID,
    ADD CONSTRAINT chk_agent_sessions_completion_seq
        CHECK (completion_seq >= 0) NOT VALID;

CREATE TABLE public.agent_session_completion_intents (
    tenant_id UUID NOT NULL
        CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    session_id UUID NOT NULL
        CHECK (session_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    seq BIGINT NOT NULL
        CHECK (seq > 0),
    operation TEXT NOT NULL
        CHECK (operation IN ('reset', 'complete')),
    source_event_id TEXT COLLATE "C"
        CHECK (
            source_event_id IS NULL
            OR (btrim(source_event_id) <> '' AND source_event_id = btrim(source_event_id))
        ),
    immutable_result JSONB
        CHECK (immutable_result IS NULL OR jsonb_typeof(immutable_result) <> 'null'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, session_id, seq),
    CONSTRAINT chk_agent_session_completion_intents_op_shape CHECK (
        (operation = 'reset' AND source_event_id IS NULL AND immutable_result IS NULL)
        OR (operation = 'complete' AND source_event_id IS NOT NULL AND immutable_result IS NOT NULL)
    ),
    CONSTRAINT fk_agent_session_completion_intents_session
        FOREIGN KEY (tenant_id, session_id)
        REFERENCES public.agent_sessions (tenant_id, id)
        ON DELETE CASCADE
);

CREATE INDEX idx_agent_session_completion_intents_created
    ON public.agent_session_completion_intents (created_at ASC, tenant_id ASC, session_id ASC, seq ASC);

ALTER TABLE public.agent_session_completion_intents ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_completion_intents FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_session_completion_intents_select ON public.agent_session_completion_intents
    FOR SELECT
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_completion_intents_insert ON public.agent_session_completion_intents
    FOR INSERT
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_completion_intents_delete ON public.agent_session_completion_intents
    FOR DELETE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

REVOKE ALL ON TABLE public.agent_session_completion_intents FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, DELETE ON public.agent_session_completion_intents TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, INSERT, DELETE ON public.agent_session_completion_intents TO role_worker;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            next_await_timeout_at,
            system_origin_turn_clock,
            completion_seq,
            completion_reset_pending
        ) ON public.agent_sessions TO role_admin_ro;
        GRANT SELECT (
            tenant_id,
            session_id,
            seq,
            operation,
            created_at
        ) ON public.agent_session_completion_intents TO role_admin_ro;

        CREATE POLICY agent_session_completion_intents_admin_read ON public.agent_session_completion_intents
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            next_await_timeout_at,
            system_origin_turn_clock,
            completion_seq,
            completion_reset_pending
        ) ON public.agent_sessions TO role_system_ro;
        GRANT SELECT (
            tenant_id,
            session_id,
            seq,
            operation,
            created_at
        ) ON public.agent_session_completion_intents TO role_system_ro;

        CREATE POLICY agent_session_completion_intents_system_read ON public.agent_session_completion_intents
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.agent_session_completion_intents;

ALTER TABLE public.agent_sessions
    DROP CONSTRAINT IF EXISTS chk_agent_sessions_completion_seq,
    DROP CONSTRAINT IF EXISTS chk_agent_sessions_system_origin_turn_clock,
    DROP COLUMN IF EXISTS completion_reset_pending,
    DROP COLUMN IF EXISTS completion_seq,
    DROP COLUMN IF EXISTS system_origin_turn_clock,
    DROP COLUMN IF EXISTS next_await_timeout_at;
