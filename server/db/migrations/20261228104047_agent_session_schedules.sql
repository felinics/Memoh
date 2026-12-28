-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.agent_session_schedules (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    agent_session_id UUID NOT NULL,
    description TEXT NOT NULL CHECK (btrim(description) <> ''),
    message TEXT NOT NULL CHECK (btrim(message) <> ''),
    FOREIGN KEY (tenant_id, agent_session_id)
        REFERENCES public.agent_sessions (tenant_id, id) ON DELETE CASCADE
);

CREATE INDEX idx_agent_session_schedules_target
    ON public.agent_session_schedules (tenant_id, agent_session_id);

-- A successful request remains replayable even after a one-shot has fired.
CREATE TABLE public.agent_session_schedule_receipts (
    tenant_id UUID NOT NULL,
    agent_session_id UUID NOT NULL,
    request_id UUID NOT NULL,
    intent_digest BYTEA NOT NULL,
    result JSONB NOT NULL,
    PRIMARY KEY (tenant_id, agent_session_id, request_id),
    FOREIGN KEY (tenant_id, agent_session_id)
        REFERENCES public.agent_sessions (tenant_id, id) ON DELETE CASCADE
);

-- An occurrence outlives its definition. Never cascade from the schedule.
CREATE TABLE public.agent_session_schedule_deliveries (
    tenant_id UUID NOT NULL,
    agent_session_id UUID NOT NULL,
    schedule_id UUID NOT NULL,
    fire_seq BIGINT NOT NULL CHECK (fire_seq > 0),
    target_revert_clock BIGINT NOT NULL CHECK (target_revert_clock >= 0),
    due_at TIMESTAMPTZ NOT NULL,
    description TEXT NOT NULL,
    message TEXT NOT NULL,
    PRIMARY KEY (tenant_id, agent_session_id, schedule_id, fire_seq),
    FOREIGN KEY (tenant_id, agent_session_id)
        REFERENCES public.agent_sessions (tenant_id, id) ON DELETE CASCADE
);

ALTER TABLE public.agent_session_schedules ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_schedules FORCE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_schedule_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_schedule_receipts FORCE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_schedule_deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_schedule_deliveries FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_session_schedules_tenant ON public.agent_session_schedules
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
CREATE POLICY agent_session_schedule_receipts_tenant ON public.agent_session_schedule_receipts
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
CREATE POLICY agent_session_schedule_deliveries_tenant ON public.agent_session_schedule_deliveries
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.agent_session_schedules TO role_app_tenant;
        GRANT SELECT, INSERT ON public.agent_session_schedule_receipts TO role_app_tenant;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, UPDATE, DELETE ON public.agent_session_schedules TO role_worker;
        GRANT SELECT, INSERT ON public.agent_session_schedule_deliveries TO role_worker;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.agent_session_schedule_deliveries;
DROP TABLE IF EXISTS public.agent_session_schedule_receipts;
DROP TABLE IF EXISTS public.agent_session_schedules;
