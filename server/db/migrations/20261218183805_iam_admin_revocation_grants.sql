-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        GRANT SELECT (id, user_id, token_sha256, revoked_at),
            UPDATE (revoked_at)
            ON public.iam_personal_access_tokens TO role_admin_rw;
        GRANT SELECT (id, approved_by_user_id, status),
            UPDATE (status)
            ON public.iam_device_authorizations TO role_admin_rw;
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
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        REVOKE SELECT (id, user_id, token_sha256, revoked_at),
            UPDATE (revoked_at)
            ON public.iam_personal_access_tokens FROM role_admin_rw;
        REVOKE SELECT (id, approved_by_user_id, status),
            UPDATE (status)
            ON public.iam_device_authorizations FROM role_admin_rw;
    END IF;
END
$$;
-- +goose StatementEnd
