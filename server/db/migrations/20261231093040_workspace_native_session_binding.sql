-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

ALTER TABLE public.ws_workspace_credentials
    ADD COLUMN native_session_id UUID;

-- Native-session workspace bindings omit static machine token digests (enforced mutually exclusive
-- by chk_ws_workspace_credentials_kind); existing readers never select token_sha256 directly and
-- digest lookups match WHERE token_sha256 = $1 (which ignores NULL rows safely).
-- squawk-ignore ban-drop-not-null
ALTER TABLE public.ws_workspace_credentials ALTER COLUMN token_sha256 DROP NOT NULL;

-- Legacy static machine credentials (token_sha256 set, native_session_id null) and native-session
-- bindings (native_session_id set, token_sha256 null) are strictly mutually exclusive.
ALTER TABLE public.ws_workspace_credentials
    ADD CONSTRAINT chk_ws_workspace_credentials_kind CHECK (
        (native_session_id IS NULL AND token_sha256 IS NOT NULL)
        OR (
            native_session_id IS NOT NULL
            AND native_session_id <> '00000000-0000-0000-0000-000000000000'::uuid
            AND token_sha256 IS NULL
        )
    ) NOT VALID;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        GRANT SELECT (native_session_id) ON public.ws_workspace_credentials TO role_admin_ro;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        GRANT SELECT (native_session_id) ON public.ws_workspace_credentials TO role_system_ro;
    END IF;

    -- Allow administrative IAM moderation transactions (such as user suspension and forced session
    -- revocation under role_admin_rw) to revoke exact native-session bindings inside the same
    -- tenant-scoped transaction while continuing to withhold token_sha256 digests.
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        GRANT SELECT (
            id,
            tenant_id,
            workspace_id,
            token_prefix,
            environment,
            created_by_actor_id,
            created_at,
            revoked_at,
            native_session_id
        ), UPDATE (revoked_at) ON public.ws_workspace_credentials TO role_admin_rw;
        GRANT SELECT (id, tenant_id, lifecycle) ON public.ws_workspaces TO role_admin_rw;

        CREATE POLICY ws_workspace_credentials_admin_rw_read ON public.ws_workspace_credentials
            FOR SELECT TO role_admin_rw
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY ws_workspace_credentials_admin_rw_update ON public.ws_workspace_credentials
            FOR UPDATE TO role_admin_rw
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid))
            WITH CHECK (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
        CREATE POLICY ws_workspaces_admin_rw_read ON public.ws_workspaces
            FOR SELECT TO role_admin_rw
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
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
        DROP POLICY IF EXISTS ws_workspaces_admin_rw_read ON public.ws_workspaces;
        DROP POLICY IF EXISTS ws_workspace_credentials_admin_rw_update ON public.ws_workspace_credentials;
        DROP POLICY IF EXISTS ws_workspace_credentials_admin_rw_read ON public.ws_workspace_credentials;
        REVOKE SELECT ON public.ws_workspaces FROM role_admin_rw;
        REVOKE SELECT, UPDATE ON public.ws_workspace_credentials FROM role_admin_rw;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        REVOKE SELECT (native_session_id) ON public.ws_workspace_credentials FROM role_admin_ro;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        REVOKE SELECT (native_session_id) ON public.ws_workspace_credentials FROM role_system_ro;
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE public.ws_workspace_credentials
    DROP CONSTRAINT IF EXISTS chk_ws_workspace_credentials_kind;

ALTER TABLE public.ws_workspace_credentials
    ALTER COLUMN token_sha256 SET NOT NULL;

ALTER TABLE public.ws_workspace_credentials
    DROP COLUMN IF EXISTS native_session_id;
