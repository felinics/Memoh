-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Grant tenant-scoped API and client-connector processes least-privilege DML on
-- public.pending_events under the existing FORCE RLS tenant isolation policies.
-- role_app_tenant must never receive role_system_ro membership.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.pending_events TO role_app_tenant;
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
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        REVOKE SELECT, INSERT, UPDATE, DELETE ON public.pending_events FROM role_app_tenant;
    END IF;
END
$$;
-- +goose StatementEnd
