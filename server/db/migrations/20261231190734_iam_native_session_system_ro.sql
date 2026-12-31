-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- System route checks need session metadata, never root grant digests.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (id, user_id, session_source, revoked_at, expires_at, link_tenant_id)
            ON public.iam_sessions TO role_system_ro;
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
        REVOKE SELECT (id, user_id, session_source, revoked_at, expires_at, link_tenant_id)
            ON public.iam_sessions FROM role_system_ro;
    END IF;
END
$$;
-- +goose StatementEnd
