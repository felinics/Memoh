-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

CREATE TABLE public.sys_periodic_schedules (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('fanout', 'cleanup', 'ticker')),
    queue TEXT NOT NULL CHECK (queue <> ''),
    schedule_spec TEXT NOT NULL CHECK (schedule_spec <> ''),
    missed_run_policy TEXT NOT NULL DEFAULT 'skip' CHECK (missed_run_policy IN ('skip', 'catch_up')),
    next_run_at TIMESTAMPTZ NOT NULL,
    paused_at TIMESTAMPTZ,
    trigger_requested_at TIMESTAMPTZ,
    last_enqueued_at TIMESTAMPTZ,
    last_logical_run_at TIMESTAMPTZ,
    last_enqueued_job_id BIGINT,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_sys_periodic_schedules_due
    ON public.sys_periodic_schedules (next_run_at ASC, id ASC)
    WHERE paused_at IS NULL;

CREATE INDEX idx_sys_periodic_schedules_triggered
    ON public.sys_periodic_schedules (trigger_requested_at ASC, id ASC)
    WHERE trigger_requested_at IS NOT NULL;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.sys_periodic_schedules TO role_worker;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT,
            UPDATE (
                kind,
                queue,
                schedule_spec,
                missed_run_policy,
                next_run_at,
                trigger_requested_at,
                last_enqueued_at,
                last_logical_run_at,
                last_enqueued_job_id,
                updated_at
            )
            ON public.sys_periodic_schedules TO role_app_tenant;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        GRANT SELECT, UPDATE (paused_at, trigger_requested_at, updated_at)
            ON public.sys_periodic_schedules TO role_admin_rw;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT ON public.sys_periodic_schedules TO role_admin_ro;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT ON public.sys_periodic_schedules TO role_system_ro;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP INDEX IF EXISTS public.idx_sys_periodic_schedules_triggered;
DROP INDEX IF EXISTS public.idx_sys_periodic_schedules_due;
DROP TABLE IF EXISTS public.sys_periodic_schedules;
