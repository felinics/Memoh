-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Global like the parent session: grant and ticket resolution precede tenant scoping.
CREATE TABLE public.iam_native_session_pending_confirmations (
    session_id UUID PRIMARY KEY REFERENCES public.iam_sessions(id) ON DELETE CASCADE,
    user_id UUID NOT NULL,
    link_tenant_id UUID NOT NULL,
    enrollment_id UUID NOT NULL UNIQUE,
    workspace_id UUID NOT NULL,
    workspace_credential_id UUID NOT NULL,
    confirm_expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX idx_iam_native_pending_confirm_expires
    ON public.iam_native_session_pending_confirmations (confirm_expires_at, session_id);
REVOKE ALL ON public.iam_native_session_pending_confirmations FROM PUBLIC;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        REVOKE ALL ON public.iam_native_session_pending_confirmations FROM role_app_tenant;
        GRANT SELECT, INSERT, DELETE ON public.iam_native_session_pending_confirmations TO role_app_tenant;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        REVOKE ALL ON public.iam_native_session_pending_confirmations FROM role_worker;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        REVOKE ALL ON public.iam_native_session_pending_confirmations FROM role_admin_rw;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        REVOKE ALL ON public.iam_native_session_pending_confirmations FROM role_admin_ro;
        GRANT SELECT (session_id, link_tenant_id, enrollment_id, confirm_expires_at, created_at)
            ON public.iam_native_session_pending_confirmations TO role_admin_ro;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        REVOKE ALL ON public.iam_native_session_pending_confirmations FROM role_system_ro;
        GRANT SELECT (session_id, user_id, link_tenant_id, enrollment_id, confirm_expires_at, created_at)
            ON public.iam_native_session_pending_confirmations TO role_system_ro;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

DROP TABLE IF EXISTS public.iam_native_session_pending_confirmations;
