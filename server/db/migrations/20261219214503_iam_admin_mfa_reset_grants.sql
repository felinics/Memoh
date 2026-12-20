-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        GRANT SELECT (user_id), DELETE ON public.iam_totp_factors TO role_admin_rw;
        GRANT SELECT (user_id), DELETE ON public.iam_passkey_credentials TO role_admin_rw;
        GRANT SELECT (user_id, used_at), DELETE ON public.iam_recovery_codes TO role_admin_rw;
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
        REVOKE SELECT (user_id), DELETE ON public.iam_totp_factors FROM role_admin_rw;
        REVOKE SELECT (user_id), DELETE ON public.iam_passkey_credentials FROM role_admin_rw;
        REVOKE SELECT (user_id, used_at), DELETE ON public.iam_recovery_codes FROM role_admin_rw;
    END IF;
END
$$;
-- +goose StatementEnd
