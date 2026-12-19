-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        GRANT UPDATE (role) ON public.iam_team_members TO role_admin_rw;
        GRANT SELECT (id, user_id, status), UPDATE (status) ON public.iam_email_change_requests TO role_admin_rw;
        GRANT SELECT (email_normalized, consumed_at, expires_at), UPDATE (expires_at) ON public.iam_otp_challenges TO role_admin_rw;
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
        REVOKE UPDATE (role) ON public.iam_team_members FROM role_admin_rw;
        REVOKE SELECT (id, user_id, status), UPDATE (status) ON public.iam_email_change_requests FROM role_admin_rw;
        REVOKE SELECT (email_normalized, consumed_at, expires_at), UPDATE (expires_at) ON public.iam_otp_challenges FROM role_admin_rw;
    END IF;
END
$$;
-- +goose StatementEnd
