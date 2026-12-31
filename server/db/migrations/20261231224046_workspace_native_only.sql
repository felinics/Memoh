-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Match the original policy's optional role in single-DSN installations.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        DROP POLICY ws_workspace_credentials_read ON public.ws_workspace_credentials;
        CREATE POLICY ws_workspace_credentials_read ON public.ws_workspace_credentials
            FOR SELECT TO role_app_tenant
            USING (tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid));
    END IF;
END $$;
-- +goose StatementEnd

SET LOCAL app.global_tx = 'on';
CREATE POLICY tmp_ws_static_read ON public.ws_workspace_credentials FOR SELECT TO CURRENT_USER
    USING (native_session_id IS NULL AND (SELECT current_setting('app.global_tx', true) = 'on'));
CREATE POLICY tmp_ws_static_delete ON public.ws_workspace_credentials FOR DELETE TO CURRENT_USER
    USING (native_session_id IS NULL AND revoked_at IS NOT NULL AND (SELECT current_setting('app.global_tx', true) = 'on'));

-- +goose StatementBegin
DO $$
DECLARE
    removed bigint;
BEGIN
    DELETE FROM public.ws_workspace_credentials
    WHERE native_session_id IS NULL AND revoked_at IS NOT NULL;
    GET DIAGNOSTICS removed = ROW_COUNT;
    RAISE NOTICE 'Removed % retired static workspace credentials', removed;
    IF EXISTS (SELECT FROM public.ws_workspace_credentials WHERE native_session_id IS NULL) THEN
        RAISE EXCEPTION 'Static workspace credentials remain';
    END IF;
END $$;
-- +goose StatementEnd

DROP POLICY tmp_ws_static_delete ON public.ws_workspace_credentials;
DROP POLICY tmp_ws_static_read ON public.ws_workspace_credentials;

ALTER TABLE public.ws_workspace_credentials
    ADD CONSTRAINT chk_ws_workspace_credentials_native_session_id
    CHECK (native_session_id IS NOT NULL AND native_session_id <> '00000000-0000-0000-0000-000000000000'::uuid) NOT VALID;

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- The restored write fence still prevents active static credentials.
ALTER TABLE public.ws_workspace_credentials
    DROP CONSTRAINT chk_ws_workspace_credentials_native_session_id;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        DROP POLICY ws_workspace_credentials_read ON public.ws_workspace_credentials;
        CREATE POLICY ws_workspace_credentials_read ON public.ws_workspace_credentials
            FOR SELECT TO role_app_tenant
            USING (CASE WHEN (SELECT NULLIF(current_setting('app.tenant_id', true), '')) IS NOT NULL
                        THEN tenant_id = (SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid)
                        ELSE token_sha256 = (SELECT decode(NULLIF(current_setting('app.workspace_credential_sha256', true), ''), 'hex'))
                   END);
    END IF;
END $$;
-- +goose StatementEnd
