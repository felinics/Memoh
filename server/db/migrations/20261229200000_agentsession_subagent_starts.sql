-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.agent_session_subagent_starts (
    tenant_id UUID NOT NULL
        CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    parent_session_id UUID NOT NULL
        CHECK (parent_session_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    request_id UUID NOT NULL
        CHECK (request_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    child_session_id UUID NOT NULL
        CHECK (child_session_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    child_conversation_id UUID NOT NULL
        CHECK (child_conversation_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    intent_digest BYTEA NOT NULL,
    opening_text TEXT,
    state TEXT NOT NULL,
    failure_code TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    settled_at TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, parent_session_id, request_id),
    CONSTRAINT uq_agent_session_subagent_starts_child
        UNIQUE (tenant_id, child_session_id),
    CONSTRAINT chk_agent_session_subagent_starts_distinct
        CHECK (parent_session_id <> child_session_id),
    CONSTRAINT chk_agent_session_subagent_starts_digest_len
        CHECK (octet_length(intent_digest) = 32),
    CONSTRAINT chk_agent_session_subagent_starts_state
        CHECK (state IN ('pending', 'started', 'failed')),
    CONSTRAINT chk_agent_session_subagent_starts_opening_text
        CHECK (
            (state = 'pending' AND opening_text IS NOT NULL AND btrim(opening_text) <> '')
            OR (state IN ('started', 'failed') AND opening_text IS NULL)
        ),
    CONSTRAINT chk_agent_session_subagent_starts_failure_code
        CHECK (
            (state = 'failed' AND failure_code IS NOT NULL AND btrim(failure_code) <> '')
            OR (state IN ('pending', 'started') AND failure_code IS NULL)
        ),
    CONSTRAINT chk_agent_session_subagent_starts_settled_at
        CHECK (
            (state = 'pending' AND settled_at IS NULL)
            OR (state IN ('started', 'failed') AND settled_at IS NOT NULL)
        ),
    CONSTRAINT fk_agent_session_subagent_starts_parent
        FOREIGN KEY (tenant_id, parent_session_id)
        REFERENCES public.agent_sessions (tenant_id, id)
        ON DELETE CASCADE,
    CONSTRAINT fk_agent_session_subagent_starts_child
        FOREIGN KEY (tenant_id, child_session_id)
        REFERENCES public.agent_sessions (tenant_id, id)
        ON DELETE CASCADE
);

ALTER TABLE public.agent_session_subagent_starts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_subagent_starts FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_session_subagent_starts_select ON public.agent_session_subagent_starts
    FOR SELECT
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_subagent_starts_insert ON public.agent_session_subagent_starts
    FOR INSERT
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

REVOKE ALL ON TABLE public.agent_session_subagent_starts FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT ON public.agent_session_subagent_starts TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT ON public.agent_session_subagent_starts TO role_worker;
        GRANT UPDATE (state, opening_text, failure_code, settled_at)
            ON public.agent_session_subagent_starts TO role_worker;

        CREATE POLICY agent_session_subagent_starts_worker_update ON public.agent_session_subagent_starts
            FOR UPDATE TO role_worker
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            tenant_id,
            parent_session_id,
            request_id,
            child_session_id,
            child_conversation_id,
            state,
            failure_code,
            created_at,
            settled_at
        ) ON public.agent_session_subagent_starts TO role_admin_ro;

        CREATE POLICY agent_session_subagent_starts_admin_read ON public.agent_session_subagent_starts
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            tenant_id,
            parent_session_id,
            request_id,
            child_session_id,
            child_conversation_id,
            state,
            failure_code,
            created_at,
            settled_at
        ) ON public.agent_session_subagent_starts TO role_system_ro;

        CREATE POLICY agent_session_subagent_starts_system_read ON public.agent_session_subagent_starts
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.agent_session_subagent_starts;
