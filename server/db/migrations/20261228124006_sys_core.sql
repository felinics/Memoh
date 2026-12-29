-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Dynamic timers are tenant data, not entries in the worker's operations catalog.
CREATE TABLE public.sys_dynamic_schedules (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    topic TEXT COLLATE "C" NOT NULL CHECK (topic <> '' AND topic = btrim(topic)),
    scope_id UUID NOT NULL,
    directory_id UUID,
    payload BYTEA NOT NULL DEFAULT ''::bytea,
    cron TEXT NOT NULL CHECK (cron = '' OR starts_with(cron, 'CRON_TZ=')),
    once_at TIMESTAMPTZ,
    trigger_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL,
    fire_seq BIGINT NOT NULL DEFAULT 0 CHECK (fire_seq >= 0),
    CHECK ((cron = '') = (once_at IS NOT NULL)),
    CHECK (trigger_at IS NULL OR once_at IS NULL OR trigger_at >= once_at)
);

CREATE INDEX idx_sys_dynamic_schedules_list
    ON public.sys_dynamic_schedules (tenant_id, topic, scope_id, trigger_at, id) WHERE trigger_at IS NOT NULL;
CREATE INDEX idx_sys_dynamic_schedules_paused
    ON public.sys_dynamic_schedules (tenant_id, topic, scope_id, id) WHERE trigger_at IS NULL;
CREATE INDEX idx_sys_dynamic_schedules_directory
    ON public.sys_dynamic_schedules (tenant_id, topic, directory_id, trigger_at, id)
    WHERE directory_id IS NOT NULL AND trigger_at IS NOT NULL;
CREATE INDEX idx_sys_dynamic_schedules_directory_paused
    ON public.sys_dynamic_schedules (tenant_id, topic, directory_id, id)
    WHERE directory_id IS NOT NULL AND trigger_at IS NULL;
CREATE INDEX idx_sys_dynamic_schedules_due
    ON public.sys_dynamic_schedules (tenant_id, topic, trigger_at, id) WHERE trigger_at IS NOT NULL;
CREATE INDEX idx_sys_dynamic_schedules_scan
    ON public.sys_dynamic_schedules (topic, trigger_at, id) WHERE trigger_at IS NOT NULL;

-- A resource normally belongs to one tenant. Independent selectivity estimates
-- can make an ordered, bounded resource page look like a handful of random rows.
CREATE STATISTICS public.sys_dynamic_schedules_scope_stats (dependencies)
    ON tenant_id, scope_id FROM public.sys_dynamic_schedules;
CREATE STATISTICS public.sys_dynamic_schedules_directory_stats (dependencies)
    ON tenant_id, directory_id FROM public.sys_dynamic_schedules;

ALTER TABLE public.sys_dynamic_schedules ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.sys_dynamic_schedules FORCE ROW LEVEL SECURITY;
CREATE POLICY sys_dynamic_schedules_tenant ON public.sys_dynamic_schedules
    USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
    WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.sys_dynamic_schedules TO role_app_tenant;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.sys_dynamic_schedules TO role_worker;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (id, tenant_id, topic, scope_id, trigger_at)
            ON public.sys_dynamic_schedules TO role_system_ro;
        CREATE POLICY sys_dynamic_schedules_scan ON public.sys_dynamic_schedules
            FOR SELECT TO role_system_ro USING (true);
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.sys_dynamic_schedules;
