-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- The command identity survives truncation of its original commit group.
CREATE TABLE public.agent_session_control_receipts (
    tenant_id UUID NOT NULL,
    agent_session_id UUID NOT NULL,
    command_id UUID NOT NULL,
    intent_digest BYTEA NOT NULL,
    revert_clock BIGINT NOT NULL CHECK (revert_clock >= 0),
    turn_clock BIGINT NOT NULL CHECK (turn_clock >= 0),
    kind TEXT NOT NULL,
    result JSONB NOT NULL,
    PRIMARY KEY (tenant_id, agent_session_id, command_id),
    FOREIGN KEY (tenant_id, agent_session_id)
        REFERENCES public.agent_sessions (tenant_id, id) ON DELETE CASCADE
);

ALTER TABLE public.agent_session_control_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_session_control_receipts FORCE ROW LEVEL SECURITY;
CREATE POLICY agent_session_control_receipts_tenant ON public.agent_session_control_receipts
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE (result) ON public.agent_session_control_receipts TO role_app_tenant;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, UPDATE (result) ON public.agent_session_control_receipts TO role_worker;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.agent_session_control_receipts;
