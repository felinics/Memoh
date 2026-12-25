-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.agent_sessions (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
        CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    revert_clock BIGINT NOT NULL DEFAULT 0 CHECK (revert_clock >= 0),
    turn_clock BIGINT NOT NULL DEFAULT 0 CHECK (turn_clock >= 0),
    turn_open BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    request_in_flight BOOLEAN NOT NULL DEFAULT false,
    request_source TEXT NOT NULL DEFAULT '',
    lease_token_hash TEXT NOT NULL DEFAULT '',
    actor_id UUID,
    conversation_id UUID,
    CONSTRAINT uq_agent_sessions_tenant_id UNIQUE (tenant_id, id),
    CONSTRAINT chk_agent_sessions_turn_open CHECK (NOT turn_open OR turn_clock > 0),
    CONSTRAINT chk_agent_sessions_owner_pair CHECK ((actor_id IS NULL) = (conversation_id IS NULL))
);

CREATE INDEX idx_agent_sessions_owner_updated
    ON public.agent_sessions (tenant_id, actor_id, updated_at DESC, id DESC)
    WHERE actor_id IS NOT NULL AND conversation_id IS NOT NULL;

ALTER TABLE public.agent_sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_sessions FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_sessions_select ON public.agent_sessions
    FOR SELECT
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_sessions_insert ON public.agent_sessions
    FOR INSERT
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_sessions_update ON public.agent_sessions
    FOR UPDATE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE TABLE public.agent_session_commits (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL
        CHECK (tenant_id <> '00000000-0000-0000-0000-000000000000'::uuid),
    agent_session_id UUID NOT NULL,
    commit_index BIGINT NOT NULL CHECK (commit_index > 0),
    part_index INT NOT NULL DEFAULT 0 CHECK (part_index >= 0),
    commit_type TEXT NOT NULL CHECK (commit_type IN (
        'IndexEvent.Steer', 'IndexEvent.NoSteer',
        'AssistantMessage.Commentary', 'AssistantMessage.Final',
        'CompactionPoint', 'Continuation',
        'Completed.Success', 'Completed.Failure', 'Resume',
        'Work.CompletedTool', 'Work.Event', 'Work.Reasoning', 'Work.Unknown',
        'Snapshot.LlmSettings', 'Snapshot.PendingTools', 'Snapshot.AskUser',
        'Log.ProviderRequest', 'Log.Other'
    )),
    payload JSONB NOT NULL,
    source_event_id TEXT COLLATE "C"
        CHECK (source_event_id IS NULL OR btrim(source_event_id) <> ''),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_agent_session_commits_payload_type CHECK ((
        jsonb_typeof(payload) = 'object'
        AND jsonb_typeof(payload -> 'type') = 'string'
        AND (
            payload ->> 'type' = commit_type
            OR starts_with(payload ->> 'type', commit_type || '.')
        )
    ) IS TRUE),
    CONSTRAINT chk_agent_session_commits_pending_shape CHECK (
        commit_type <> 'Snapshot.PendingTools'
        OR (jsonb_typeof(payload -> 'calls') = 'array') IS TRUE
    ),
    CONSTRAINT chk_agent_session_commits_ask_shape CHECK (
        commit_type <> 'Snapshot.AskUser'
        OR (jsonb_typeof(payload -> 'entries') = 'array') IS TRUE
    ),
    CONSTRAINT fk_agent_session_commits_session
        FOREIGN KEY (tenant_id, agent_session_id)
        REFERENCES public.agent_sessions (tenant_id, id)
        ON DELETE CASCADE
);

CREATE UNIQUE INDEX uq_agent_session_commits_tenant_session_commit
    ON public.agent_session_commits (tenant_id, agent_session_id, commit_index, part_index)
    INCLUDE (commit_type);

CREATE INDEX idx_agent_session_commits_tenant_session_type_commit
    ON public.agent_session_commits (tenant_id, agent_session_id, commit_type, commit_index, part_index);

-- Keep tool arguments and results out of the index. A completed call is a
-- singleton for the same JSON path that reads a pending snapshot's array.
CREATE INDEX idx_agent_session_commits_tool_instances
    ON public.agent_session_commits USING gin (jsonb_path_query_array(
        CASE commit_type WHEN 'Work.CompletedTool' THEN payload -> 'call' ELSE payload -> 'calls' END,
        '$[*].instance_id'
    ))
    WHERE commit_type IN ('Work.CompletedTool', 'Snapshot.PendingTools');

CREATE UNIQUE INDEX uq_agent_session_commits_source_event
    ON public.agent_session_commits (tenant_id, agent_session_id, source_event_id)
    WHERE source_event_id IS NOT NULL;

CREATE UNIQUE INDEX uq_agent_session_commits_one_lifecycle_decision
    ON public.agent_session_commits (tenant_id, agent_session_id, commit_index)
    WHERE commit_type IN ('Completed.Success', 'Completed.Failure', 'Resume');

ALTER TABLE public.agent_session_commits ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_commits FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_session_commits_select ON public.agent_session_commits
    FOR SELECT
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_commits_insert ON public.agent_session_commits
    FOR INSERT
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

CREATE POLICY agent_session_commits_delete ON public.agent_session_commits
    FOR DELETE
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

REVOKE ALL ON TABLE public.agent_sessions, public.agent_session_commits FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE ON public.agent_sessions TO role_app_tenant;
        GRANT SELECT, INSERT, DELETE ON public.agent_session_commits TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, INSERT, UPDATE ON public.agent_sessions TO role_worker;
        GRANT SELECT, INSERT, DELETE ON public.agent_session_commits TO role_worker;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (
            id,
            tenant_id,
            revert_clock,
            turn_clock,
            turn_open,
            created_at,
            updated_at,
            request_in_flight,
            request_source,
            actor_id,
            conversation_id
        ) ON public.agent_sessions TO role_admin_ro;
        GRANT SELECT (
            id,
            tenant_id,
            agent_session_id,
            commit_index,
            part_index,
            commit_type,
            source_event_id,
            created_at
        ) ON public.agent_session_commits TO role_admin_ro;

        CREATE POLICY agent_sessions_admin_read ON public.agent_sessions
            FOR SELECT TO role_admin_ro USING (true);
        CREATE POLICY agent_session_commits_admin_read ON public.agent_session_commits
            FOR SELECT TO role_admin_ro USING (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (
            id,
            tenant_id,
            revert_clock,
            turn_clock,
            turn_open,
            created_at,
            updated_at,
            request_in_flight,
            request_source,
            actor_id,
            conversation_id
        ) ON public.agent_sessions TO role_system_ro;
        GRANT SELECT (
            id,
            tenant_id,
            agent_session_id,
            commit_index,
            part_index,
            commit_type,
            source_event_id,
            created_at
        ) ON public.agent_session_commits TO role_system_ro;

        CREATE POLICY agent_sessions_system_read ON public.agent_sessions
            FOR SELECT TO role_system_ro USING (true);
        CREATE POLICY agent_session_commits_system_read ON public.agent_session_commits
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.agent_session_commits;
DROP TABLE IF EXISTS public.agent_sessions;
