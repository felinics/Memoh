-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT DELETE ON public.agent_session_schedule_deliveries TO role_worker;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (tenant_id, agent_session_id, schedule_id, fire_seq, due_at)
            ON public.agent_session_schedule_deliveries TO role_system_ro;
        CREATE POLICY agent_session_schedule_deliveries_scan ON public.agent_session_schedule_deliveries
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        DROP POLICY IF EXISTS agent_session_schedule_deliveries_scan ON public.agent_session_schedule_deliveries;
        REVOKE SELECT ON public.agent_session_schedule_deliveries FROM role_system_ro;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        REVOKE DELETE ON public.agent_session_schedule_deliveries FROM role_worker;
    END IF;
END
$$;
-- +goose StatementEnd
