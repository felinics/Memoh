-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.ws_workspaces
    ADD COLUMN registration_attempt_id UUID;

ALTER TABLE public.ws_workspaces
    ADD CONSTRAINT chk_ws_workspaces_registration_attempt CHECK (
        registration_attempt_id IS NULL
        OR registration_attempt_id <> '00000000-0000-0000-0000-000000000000'::uuid
    ) NOT VALID;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        REVOKE UPDATE ON public.ws_workspaces FROM role_app_tenant;
        GRANT UPDATE (name, lifecycle, access_revision, owner_scope, owner_user_id)
            ON public.ws_workspaces TO role_app_tenant;
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE public.ws_workspace_credentials
    ALTER COLUMN token_prefix SET DEFAULT 'native_session';

-- Reject active static writes from older servers without scanning historical rows.
ALTER TABLE public.ws_workspace_credentials
    ADD CONSTRAINT chk_ws_workspace_credentials_no_new_static
    CHECK (native_session_id IS NOT NULL OR revoked_at IS NOT NULL) NOT VALID;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.ws_workspace_credentials
    DROP CONSTRAINT IF EXISTS chk_ws_workspace_credentials_no_new_static;

ALTER TABLE public.ws_workspace_credentials
    ALTER COLUMN token_prefix DROP DEFAULT;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        REVOKE UPDATE (name, lifecycle, access_revision, owner_scope, owner_user_id)
            ON public.ws_workspaces FROM role_app_tenant;
        GRANT UPDATE ON public.ws_workspaces TO role_app_tenant;
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE public.ws_workspaces
    DROP CONSTRAINT IF EXISTS chk_ws_workspaces_registration_attempt;

ALTER TABLE public.ws_workspaces
    DROP COLUMN IF EXISTS registration_attempt_id;
